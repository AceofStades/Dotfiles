#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR=$(cd "$(dirname "$(readlink -f "$0")")" && pwd)
PREFIX="$HOME/.local"
INSTALL_SHELL_HOOK=0
INSTALL_UNIVERSAL=0
INSTALL_BROWSER_EXT=0
INSTALL_ECMP=0
ENABLE_WIRED_PRIORITY=1
START_SERVICES=1

usage() {
  cat <<'EOF'
Usage: install.sh [options]

Builds and installs the standalone Multi-WAN Bandwidth Aggregator into ~/.local
without modifying any existing dotfiles, shells, or root configs unless explicitly requested.

Options:
  --prefix DIR         Install prefix (default: ~/.local)
  --shell-hook         Add opt-in source block to ~/.zshrc and/or ~/.bashrc (if present)
  --universal          Install universal process-wide Multi-WAN shims (curl/wget/sudo/yay/flatpak/git
                       in PREFIX/bin), BASH_ENV environment.d drop-in, and Python usercustomize.py
                       (never overwrites pre-existing non-shim files)
  --browser-ext        Install WebExtension into Zen / Firefox profiles found in ~/.config/zen or ~/.mozilla/firefox
  --with-ecmp          Run one-time sudo install of persistent CAP_NET_ADMIN Kernel L3 ECMP helper
                       (/usr/local/libexec/neko-ecmp-route) for raw non-proxied TCP/UDP ingress+egress
  --no-wired-priority  Do not enable neko-wired-priority.service
  --no-start           Install files without running systemctl --user enable --now
  -h, --help           Show this help text
EOF
}

while (( $# > 0 )); do
  case "$1" in
    --prefix)
      [[ -n ${2:-} ]] || { echo "Error: --prefix requires a directory argument" >&2; exit 2; }
      PREFIX=${2%/}
      shift 2
      ;;
    --shell-hook)
      INSTALL_SHELL_HOOK=1
      shift
      ;;
    --universal)
      INSTALL_UNIVERSAL=1
      shift
      ;;
    --browser-ext)
      INSTALL_BROWSER_EXT=1
      shift
      ;;
    --with-ecmp)
      INSTALL_ECMP=1
      shift
      ;;
    --no-wired-priority)
      ENABLE_WIRED_PRIORITY=0
      shift
      ;;
    --no-start)
      START_SERVICES=0
      shift
      ;;
    -h | --help)
      usage
      exit 0
      ;;
    *)
      echo "Unknown option: $1" >&2
      usage >&2
      exit 2
      ;;
  esac
done

case "$PREFIX" in
  "~/"*) PREFIX="$HOME/${PREFIX#"~/"}" ;;
esac

BIN_DIR="$PREFIX/bin"
SHARE_DIR="$PREFIX/share/multi-wan-aggregator"
LIB_DIR="$PREFIX/lib/multi-wan-aggregator"
SYSTEMD_USER_DIR="${XDG_CONFIG_HOME:-$HOME/.config}/systemd/user"
ENVD_DIR="${XDG_CONFIG_HOME:-$HOME/.config}/environment.d"

check_deps() {
  local missing_pkgs=()
  command -v go >/dev/null 2>&1 || missing_pkgs+=(go)
  command -v python3 >/dev/null 2>&1 || missing_pkgs+=(python)
  command -v curl >/dev/null 2>&1 || missing_pkgs+=(curl)
  command -v ip >/dev/null 2>&1 || missing_pkgs+=(iproute2)
  command -v nmcli >/dev/null 2>&1 || missing_pkgs+=(networkmanager)

  if command -v python3 >/dev/null 2>&1; then
    if ! python3 -c 'import gi; gi.require_version("NM", "1.0"); from gi.repository import NM' >/dev/null 2>&1; then
      missing_pkgs+=(python-gobject libnm)
    fi
  fi

  if (( ${#missing_pkgs[@]} > 0 )); then
    echo "Missing required dependencies: ${missing_pkgs[*]}" >&2
    echo "Install on Arch Linux with:" >&2
    echo "  sudo pacman -S ${missing_pkgs[*]}" >&2
    exit 1
  fi
}

append_shell_hook() {
  local rc_file=$1
  local hook_file=$2
  [[ -f $rc_file ]] || return 0

  python3 - "$rc_file" "$hook_file" <<'PYEOF'
import pathlib, re, sys

rc = pathlib.Path(sys.argv[1])
hook = sys.argv[2]
text = rc.read_text(encoding="utf-8")
start = "# >>> multi-wan-aggregator >>>"
end = "# <<< multi-wan-aggregator <<<"
block = f"{start}\n[[ -r \"{hook}\" ]] && source \"{hook}\"\n{end}"
pattern = re.compile(rf"\n?{re.escape(start)}.*?{re.escape(end)}\n?", re.DOTALL)
cleaned = pattern.sub("\n", text).rstrip("\n")
out = (cleaned + "\n\n" + block + "\n") if cleaned else (block + "\n")
rc.write_text(out, encoding="utf-8")
PYEOF
  echo "Updated shell hook in $rc_file"
}

write_shim_safe() {
  local dest=$1
  local body=$2
  if [[ -e $dest || -L $dest ]]; then
    if [[ ! -f $dest ]] || ! grep -q '^# multi-wan-aggregator-shim$' "$dest" 2>/dev/null; then
      echo "Note: skipping $dest (pre-existing non-shim file left untouched)" >&2
      return 0
    fi
  fi
  printf '%s\n' "$body" > "$dest"
  chmod 0755 "$dest"
}

install_universal() {
  write_shim_safe "$BIN_DIR/curl" "$(cat <<EOF
#!/bin/bash
# multi-wan-aggregator-shim
exec "$BIN_DIR/neko-curl-wrap" "\$@"
EOF
)"
  write_shim_safe "$BIN_DIR/wget" "$(cat <<EOF
#!/bin/bash
# multi-wan-aggregator-shim
exec "$BIN_DIR/neko-wget-wrap" "\$@"
EOF
)"
  write_shim_safe "$BIN_DIR/sudo" "$(cat <<EOF
#!/bin/bash
# multi-wan-aggregator-shim
_rt="\${XDG_RUNTIME_DIR:-/tmp}/neko"
if [[ -r \$_rt/aggregate.pid && -r \$_rt/aggregate.json ]]; then
  _dpid=\$(< "\$_rt/aggregate.pid")
  if [[ \$_dpid =~ ^[0-9]+\$ ]] && kill -0 "\$_dpid" 2>/dev/null; then
    _st=\$(< "\$_rt/aggregate.json")
    if [[ \$_st == *'"enabled":true,"includeWifi":'* ]]; then
      exec "$BIN_DIR/neko-aggregate-sudo" "\$@"
    fi
  fi
fi
exec /usr/bin/sudo "\$@"
EOF
)"
  write_shim_safe "$BIN_DIR/yay" "$(cat <<EOF
#!/bin/bash
# multi-wan-aggregator-shim
source "$BIN_DIR/neko-bash-env" 2>/dev/null || true
_rt="\${XDG_RUNTIME_DIR:-/tmp}/neko"
if (( \$# > 0 )) && [[ -r \$_rt/aggregate.pid && -r \$_rt/aggregate.json ]]; then
  _dpid=\$(< "\$_rt/aggregate.pid")
  if [[ \$_dpid =~ ^[0-9]+\$ ]] && kill -0 "\$_dpid" 2>/dev/null; then
    _st=\$(< "\$_rt/aggregate.json")
    if [[ \$_st == *'"enabled":true,"includeWifi":'* ]]; then
      exec /usr/bin/yay --sudo "$BIN_DIR/neko-aggregate-sudo" "\$@"
    fi
  fi
fi
exec /usr/bin/yay "\$@"
EOF
)"
  write_shim_safe "$BIN_DIR/flatpak" "$(cat <<EOF
#!/bin/bash
# multi-wan-aggregator-shim
_p="\${HTTP_PROXY:-\${http_proxy:-}}"
[[ -n \$_p && \$_p != "http://127.0.0.1:17424" ]] && exec /usr/bin/flatpak "\$@"
unset _p
source "$BIN_DIR/neko-bash-env" 2>/dev/null || true
exec /usr/bin/flatpak "\$@"
EOF
)"
  write_shim_safe "$BIN_DIR/git" "$(cat <<EOF
#!/bin/bash
# multi-wan-aggregator-shim
_p="\${HTTP_PROXY:-\${http_proxy:-}}"
[[ -n \$_p && \$_p != "http://127.0.0.1:17424" ]] && exec /usr/bin/git "\$@"
unset _p
for _arg in "\$@"; do
  case "\$_arg" in
    -*) continue ;;
    status|diff|log|rev-parse|branch|show|add|commit|checkout|switch|symbolic-ref|config|ls-files|describe|tag|stash|check-ignore|rev-list|merge-base|cat-file|for-each-ref|shortlog|blame|grep|init)
      exec /usr/bin/git "\$@"
      ;;
    *) break ;;
  esac
done
source "$BIN_DIR/neko-bash-env" 2>/dev/null || true
exec /usr/bin/git "\$@"
EOF
)"

  mkdir -p "$ENVD_DIR"
  local envd_file="$ENVD_DIR/20-neko-multilink.conf"
  if [[ ! -e $envd_file ]] || grep -q '^# multi-wan-aggregator$' "$envd_file" 2>/dev/null; then
    cat > "$envd_file" <<EOF
# multi-wan-aggregator
BASH_ENV=$BIN_DIR/neko-bash-env
EOF
    chmod 0644 "$envd_file"
  else
    echo "Note: skipping $envd_file (pre-existing file left untouched)" >&2
  fi

  local py_site
  if py_site=$(python3 -c 'import site; print(site.getusersitepackages())' 2>/dev/null) && [[ -n $py_site ]]; then
    mkdir -p "$py_site"
    local uc="$py_site/usercustomize.py"
    if [[ ! -e $uc ]] || grep -q '^# multi-wan-aggregator-usercustomize$' "$uc" 2>/dev/null; then
      install -m 0644 "$ROOT_DIR/python/usercustomize.py" "$uc"
    else
      echo "Note: skipping $uc (pre-existing usercustomize.py left untouched)" >&2
    fi
  fi

  echo "Installed universal process shims, BASH_ENV drop-in, and Python auto-proxy hook"
}

install_browser_ext() {
  local xpi="$ROOT_DIR/browser-extension/neko-multilink.xpi"
  local snippet="$ROOT_DIR/browser-extension/user.js.snippet"
  local installed=0
  local profile_root prof ext_dir userjs

  for profile_root in "$HOME/.config/zen" "$HOME/.mozilla/firefox"; do
    [[ -d $profile_root ]] || continue
    for prof in "$profile_root"/*/; do
      [[ -d $prof ]] || continue
      if [[ -f "${prof}prefs.js" || -f "${prof}compatibility.ini" ]]; then
        ext_dir="${prof}extensions"
        mkdir -p "$ext_dir"
        install -m 0644 "$xpi" "$ext_dir/neko-multilink@local.xpi"
        userjs="${prof}user.js"
        if [[ ! -f $userjs ]] || ! grep -q "xpinstall.signatures.required" "$userjs"; then
          {
            [[ -f $userjs ]] && printf '\n'
            cat "$snippet"
          } >> "$userjs"
        fi
        echo "Installed WebExtension into $prof"
        installed=1
      fi
    done
  done

  if (( installed == 0 )); then
    echo "Note: no Zen or Firefox profiles found under ~/.config/zen or ~/.mozilla/firefox"
  fi
}

check_deps

echo "Building neko-aggregated from $ROOT_DIR/daemon..."
mkdir -p "$BIN_DIR" "$LIB_DIR" "$SHARE_DIR/shell" "$SHARE_DIR/ecmp-helper" "$SHARE_DIR/python" "$SYSTEMD_USER_DIR"
(
  cd "$ROOT_DIR/daemon"
  go build -o "$BIN_DIR/neko-aggregated" .
)
chmod 0755 "$BIN_DIR/neko-aggregated"

install -m 0755 "$ROOT_DIR/daemon/nm-policy-route.py" "$BIN_DIR/nm-policy-route.py"
install -m 0755 "$ROOT_DIR/daemon/nm-policy-route.py" "$LIB_DIR/nm-policy-route.py"
install -m 0644 "$ROOT_DIR/daemon/ecmp-helper/neko-ecmp-route.c" "$SHARE_DIR/ecmp-helper/neko-ecmp-route.c"
install -m 0644 "$ROOT_DIR/python/usercustomize.py" "$SHARE_DIR/python/usercustomize.py"

for script in "$ROOT_DIR"/bin/*; do
  install -m 0755 "$script" "$BIN_DIR/$(basename "$script")"
done

install -m 0644 "$ROOT_DIR/shell/multilink.zsh" "$SHARE_DIR/shell/multilink.zsh"
install -m 0644 "$ROOT_DIR/shell/multilink.bash" "$SHARE_DIR/shell/multilink.bash"

if [[ $BIN_DIR == "$HOME/.local/bin" ]]; then
  install -m 0644 "$ROOT_DIR/systemd/neko-aggregate.service" "$SYSTEMD_USER_DIR/neko-aggregate.service"
  install -m 0644 "$ROOT_DIR/systemd/neko-wired-priority.service" "$SYSTEMD_USER_DIR/neko-wired-priority.service"
else
  sed "s|%h/.local/bin|$BIN_DIR|g" "$ROOT_DIR/systemd/neko-aggregate.service" > "$SYSTEMD_USER_DIR/neko-aggregate.service"
  sed "s|%h/.local/bin|$BIN_DIR|g" "$ROOT_DIR/systemd/neko-wired-priority.service" > "$SYSTEMD_USER_DIR/neko-wired-priority.service"
  chmod 0644 "$SYSTEMD_USER_DIR/neko-aggregate.service" "$SYSTEMD_USER_DIR/neko-wired-priority.service"
fi

if (( INSTALL_SHELL_HOOK == 1 )); then
  append_shell_hook "$HOME/.zshrc" "$SHARE_DIR/shell/multilink.zsh"
  append_shell_hook "$HOME/.bashrc" "$SHARE_DIR/shell/multilink.bash"
fi

if (( INSTALL_UNIVERSAL == 1 )); then
  install_universal
fi

if (( INSTALL_BROWSER_EXT == 1 )); then
  install_browser_ext
fi

if (( START_SERVICES == 1 )); then
  systemctl --user daemon-reload
  systemctl --user enable --now neko-aggregate.service
  if (( ENABLE_WIRED_PRIORITY == 1 )); then
    systemctl --user enable --now neko-wired-priority.service
  fi
fi

if (( INSTALL_ECMP == 1 )); then
  "$BIN_DIR/neko-aggregate-install-ecmp"
fi

echo
echo "Installed Multi-WAN Bandwidth Aggregator to $PREFIX"
case ":$PATH:" in
  *":$BIN_DIR:"*) ;;
  *) echo "Note: add $BIN_DIR ahead of /usr/bin in PATH (export PATH=\"$BIN_DIR:\$PATH\")" ;;
esac
if (( INSTALL_SHELL_HOOK == 0 )); then
  echo "Optional shell integration: rerun with --shell-hook or source \"$SHARE_DIR/shell/multilink.zsh\" (or multilink.bash)"
fi
if (( INSTALL_UNIVERSAL == 0 )); then
  echo "Optional universal process acceleration (non-interactive bash -c, scripts, Python, PATH shims): rerun with --universal"
fi
if (( INSTALL_BROWSER_EXT == 0 )); then
  echo "Optional browser extension: rerun with --browser-ext or load $ROOT_DIR/browser-extension/neko-multilink.xpi"
fi
if (( INSTALL_ECMP == 0 )); then
  echo "Optional reboot-persistent Kernel L3 ECMP for raw non-proxied TCP/UDP: run neko-aggregate-install-ecmp (one-time sudo)"
fi
