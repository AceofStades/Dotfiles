#!/usr/bin/env bash
set -euo pipefail

PREFIX="$HOME/.local"
USE_SYSTEMCTL=1

usage() {
  cat <<'EOF'
Usage: uninstall.sh [options]

Cleanly stops and removes the Multi-WAN Bandwidth Aggregator without disturbing
existing system configs or saved NetworkManager profiles.

Options:
  --prefix DIR      Install prefix used during install (default: ~/.local)
  --no-systemctl    Skip systemctl --user stop/disable calls
  -h, --help        Show this help text
EOF
}

while (( $# > 0 )); do
  case "$1" in
    --prefix)
      [[ -n ${2:-} ]] || { echo "Error: --prefix requires a directory argument" >&2; exit 2; }
      PREFIX=${2%/}
      shift 2
      ;;
    --no-systemctl)
      USE_SYSTEMCTL=0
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
ENVD_FILE="${XDG_CONFIG_HOME:-$HOME/.config}/environment.d/20-neko-multilink.conf"

if (( USE_SYSTEMCTL == 1 )); then
  if command -v systemctl >/dev/null 2>&1; then
    systemctl --user disable --now neko-aggregate.service >/dev/null 2>&1 || true
    systemctl --user disable --now neko-wired-priority.service >/dev/null 2>&1 || true
    systemctl --user unset-environment \
      HTTP_PROXY HTTPS_PROXY ALL_PROXY http_proxy https_proxy all_proxy NO_PROXY no_proxy BASH_ENV >/dev/null 2>&1 || true
  fi

  if [[ -x "$BIN_DIR/nm-policy-route.py" ]]; then
    "$BIN_DIR/nm-policy-route.py" clear-all >/dev/null 2>&1 || true
  fi

  if [[ -x /usr/local/libexec/neko-ecmp-route ]]; then
    /usr/local/libexec/neko-ecmp-route clear >/dev/null 2>&1 || true
  fi

  if command -v gsettings >/dev/null 2>&1; then
    proxy_mode=$(gsettings get org.gnome.system.proxy mode 2>/dev/null || true)
    proxy_port=$(gsettings get org.gnome.system.proxy.http port 2>/dev/null || true)
    if [[ $proxy_mode == "'manual'" && $proxy_port == "17424" ]]; then
      gsettings set org.gnome.system.proxy mode none >/dev/null 2>&1 || true
    fi
  fi
fi

rm -f \
  "$BIN_DIR/neko-aggregated" \
  "$BIN_DIR/nm-policy-route.py" \
  "$BIN_DIR/neko-aggregate" \
  "$BIN_DIR/neko-aggregate-cleanup" \
  "$BIN_DIR/neko-aggregate-install-ecmp" \
  "$BIN_DIR/neko-aggregate-sudo" \
  "$BIN_DIR/neko-bash-env" \
  "$BIN_DIR/neko-dl" \
  "$BIN_DIR/neko-dl-clipboard" \
  "$BIN_DIR/neko-curl-wrap" \
  "$BIN_DIR/neko-wget-wrap" \
  "$BIN_DIR/neko-network-wired-priority" \
  "$SYSTEMD_USER_DIR/neko-aggregate.service" \
  "$SYSTEMD_USER_DIR/neko-wired-priority.service"

for shim in curl wget sudo yay flatpak git; do
  target="$BIN_DIR/$shim"
  if [[ -f $target ]] && grep -q '^# multi-wan-aggregator-shim$' "$target" 2>/dev/null; then
    rm -f "$target"
  fi
done

if [[ -f $ENVD_FILE ]] && grep -q '^# multi-wan-aggregator$' "$ENVD_FILE" 2>/dev/null; then
  rm -f "$ENVD_FILE"
fi

if py_site=$(python3 -c 'import site; print(site.getusersitepackages())' 2>/dev/null) && [[ -n $py_site ]]; then
  uc="$py_site/usercustomize.py"
  if [[ -f $uc ]] && grep -q '^# multi-wan-aggregator-usercustomize$' "$uc" 2>/dev/null; then
    rm -f "$uc"
  fi
fi

rm -rf "$SHARE_DIR" "$LIB_DIR"

if (( USE_SYSTEMCTL == 1 )) && command -v systemctl >/dev/null 2>&1; then
  systemctl --user daemon-reload >/dev/null 2>&1 || true
fi

remove_shell_hook() {
  local rc_file=$1
  [[ -f $rc_file ]] || return 0
  python3 - "$rc_file" <<'PYEOF'
import pathlib, re, sys

rc = pathlib.Path(sys.argv[1])
text = rc.read_text(encoding="utf-8")
start = "# >>> multi-wan-aggregator >>>"
end = "# <<< multi-wan-aggregator <<<"
pattern = re.compile(rf"\n?{re.escape(start)}.*?{re.escape(end)}\n?", re.DOTALL)
new_text = pattern.sub("\n", text)
if new_text != text:
    rc.write_text(new_text.rstrip("\n") + ("\n" if new_text.strip() else ""), encoding="utf-8")
    print(f"Removed shell hook from {rc}")
PYEOF
}

remove_shell_hook "$HOME/.zshrc"
remove_shell_hook "$HOME/.bashrc"

echo "Uninstalled Multi-WAN Bandwidth Aggregator from $PREFIX"
if [[ -e /usr/local/libexec/neko-ecmp-route ]]; then
  echo "Note: to also remove the optional root-owned Kernel ECMP helper, run:"
  echo "  sudo rm -f /usr/local/libexec/neko-ecmp-route"
fi
