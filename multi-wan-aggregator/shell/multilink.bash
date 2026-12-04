# Opt-in Bash integration for Multi-WAN Bandwidth Aggregator
# Sourced via ~/.bashrc (or manually): source ~/.local/share/multi-wan-aggregator/shell/multilink.bash

alias dl='neko-dl'
alias net-links='neko-aggregate status'
alias net-speed='neko-aggregate speedtest'
alias net-watch='neko-aggregate watch'
alias net-boost='neko-aggregate run'

_neko_multilink_active() {
  local f="${XDG_RUNTIME_DIR:-/tmp}/neko/aggregate.json"
  [[ -r $f ]] && [[ $(< "$f") == *'"aggregating":true'* ]]
}

# Zero-fork PROMPT_COMMAND hook: automatically routes CLI tools through Multi-Link only
# while 2+ independent uplinks are active, and clears the vars when single-link or paused.
_neko_multilink_sync_env() {
  if _neko_multilink_active; then
    if [[ -z ${HTTP_PROXY:-} || ${_NEKO_MULTILINK_EXPORTED:-0} == 1 ]]; then
      export HTTP_PROXY="http://127.0.0.1:17421"
      export HTTPS_PROXY="http://127.0.0.1:17421"
      export ALL_PROXY="socks5h://127.0.0.1:17422"
      export http_proxy="http://127.0.0.1:17421"
      export https_proxy="http://127.0.0.1:17421"
      export all_proxy="socks5h://127.0.0.1:17422"
      export NO_PROXY="localhost,127.0.0.1,::1,192.168.0.0/16,10.0.0.0/8,172.16.0.0/12,.local"
      export no_proxy="$NO_PROXY"
      _NEKO_MULTILINK_EXPORTED=1
    fi
  elif [[ ${_NEKO_MULTILINK_EXPORTED:-0} == 1 ]]; then
    unset HTTP_PROXY HTTPS_PROXY ALL_PROXY http_proxy https_proxy all_proxy NO_PROXY no_proxy
    _NEKO_MULTILINK_EXPORTED=0
  fi
}

case ";${PROMPT_COMMAND:-};" in
  *";_neko_multilink_sync_env;"*) ;;
  *) PROMPT_COMMAND="_neko_multilink_sync_env${PROMPT_COMMAND:+;$PROMPT_COMMAND}" ;;
esac
_neko_multilink_sync_env

_neko_multilink_helper() {
  local name=$1
  local base="${NEKO_MULTILINK_BIN:-$HOME/.local/bin}"
  if [[ -x "$base/$name" ]]; then
    printf '%s\n' "$base/$name"
    return 0
  fi
  command -v "$name" 2>/dev/null
}

sudo() {
  local helper
  if _neko_multilink_active && helper=$(_neko_multilink_helper neko-aggregate-sudo); then
    "$helper" "$@"
  else
    command sudo "$@"
  fi
}

yay() {
  local helper
  if _neko_multilink_active && helper=$(_neko_multilink_helper neko-aggregate-sudo); then
    command yay --sudo "$helper" "$@"
  else
    command yay "$@"
  fi
}

curl() {
  local helper
  if [[ -t 1 ]] && _neko_multilink_active && helper=$(_neko_multilink_helper neko-curl-wrap); then
    "$helper" "$@"
  else
    command curl "$@"
  fi
}

if ! command -v wget >/dev/null 2>&1; then
  wget() {
    local helper
    if helper=$(_neko_multilink_helper neko-dl); then
      "$helper" "$@"
    else
      echo "wget: command not found" >&2
      return 127
    fi
  }
fi
