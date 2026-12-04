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

if (( USE_SYSTEMCTL == 1 )) && command -v systemctl >/dev/null 2>&1; then
  systemctl --user disable --now neko-aggregate.service >/dev/null 2>&1 || true
  systemctl --user disable --now neko-wired-priority.service >/dev/null 2>&1 || true
fi

if [[ -x "$BIN_DIR/nm-policy-route.py" ]]; then
  "$BIN_DIR/nm-policy-route.py" clear-all >/dev/null 2>&1 || true
fi

if command -v gsettings >/dev/null 2>&1; then
  proxy_mode=$(gsettings get org.gnome.system.proxy mode 2>/dev/null || true)
  proxy_port=$(gsettings get org.gnome.system.proxy.http port 2>/dev/null || true)
  if [[ $proxy_mode == "'manual'" && $proxy_port == "17424" ]]; then
    gsettings set org.gnome.system.proxy mode none >/dev/null 2>&1 || true
  fi
fi

rm -f \
  "$BIN_DIR/neko-aggregated" \
  "$BIN_DIR/nm-policy-route.py" \
  "$BIN_DIR/neko-aggregate" \
  "$BIN_DIR/neko-aggregate-sudo" \
  "$BIN_DIR/neko-dl" \
  "$BIN_DIR/neko-dl-clipboard" \
  "$BIN_DIR/neko-curl-wrap" \
  "$BIN_DIR/neko-network-wired-priority" \
  "$SYSTEMD_USER_DIR/neko-aggregate.service" \
  "$SYSTEMD_USER_DIR/neko-wired-priority.service"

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
