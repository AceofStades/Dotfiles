# Opt-in Bash integration for Multi-WAN Bandwidth Aggregator
# Sourced via ~/.bashrc (or manually): source ~/.local/share/multi-wan-aggregator/shell/multilink.bash

alias dl='neko-dl'
alias net-links='neko-aggregate status'
alias net-speed='neko-aggregate speedtest'
alias net-watch='neko-aggregate watch'
alias net-boost='neko-aggregate run'

_neko_multilink_helper() {
  local name=$1
  local base="${NEKO_MULTILINK_BIN:-$HOME/.local/bin}"
  if [[ -x "$base/$name" ]]; then
    printf '%s\n' "$base/$name"
    return 0
  fi
  command -v "$name" 2>/dev/null
}

if _neko_benv=$(_neko_multilink_helper neko-bash-env 2>/dev/null); then
  export BASH_ENV="$_neko_benv"
fi
unset _neko_benv

_neko_multilink_enabled() {
  local rt="${XDG_RUNTIME_DIR:-/tmp}/neko"
  local pf="$rt/aggregate.pid"
  local sf="$rt/aggregate.json"
  [[ -r $pf && -r $sf ]] || return 1
  local pid=$(< "$pf")
  [[ $pid =~ ^[0-9]+$ ]] && kill -0 "$pid" 2>/dev/null || return 1
  [[ $(< "$sf") == *'"enabled":true,"includeWifi":'* ]]
}

# Zero-fork PROMPT_COMMAND hook: keeps HTTP/HTTPS/ALL_PROXY synchronized with the
# live neko-aggregated daemon (17421/17422 aggregating, 17424/17423 pass-through,
# unset immediately on pause/stop).
_neko_multilink_sync_env() {
  local rt="${XDG_RUNTIME_DIR:-/tmp}/neko"
  local pf="$rt/aggregate.pid"
  local sf="$rt/aggregate.json"
  local alive=0
  if [[ -r $pf && -r $sf ]]; then
    local pid=$(< "$pf")
    if [[ $pid =~ ^[0-9]+$ ]] && kill -0 "$pid" 2>/dev/null; then
      alive=1
    fi
  fi
  local _cur="${HTTP_PROXY:-${http_proxy:-}}"
  if (( alive == 1 )); then
    local st=$(< "$sf")
    if [[ $st == *'"enabled":true,"includeWifi":'* ]]; then
      if [[ -z $_cur || $_cur == "http://127.0.0.1:17421" || $_cur == "http://127.0.0.1:17424" || ${_NEKO_MULTILINK_EXPORTED:-0} == 1 ]]; then
        if [[ $st == *'"aggregating":true'* ]]; then
          export HTTP_PROXY="http://127.0.0.1:17421"
          export HTTPS_PROXY="http://127.0.0.1:17421"
          export http_proxy="http://127.0.0.1:17421"
          export https_proxy="http://127.0.0.1:17421"
        else
          export HTTP_PROXY="http://127.0.0.1:17424"
          export HTTPS_PROXY="http://127.0.0.1:17424"
          export http_proxy="http://127.0.0.1:17424"
          export https_proxy="http://127.0.0.1:17424"
        fi
        [[ ${ALL_PROXY:-} == "socks5h://127.0.0.1:17422" || ${ALL_PROXY:-} == "socks5h://127.0.0.1:17423" ]] && unset ALL_PROXY
        [[ ${all_proxy:-} == "socks5h://127.0.0.1:17422" || ${all_proxy:-} == "socks5h://127.0.0.1:17423" ]] && unset all_proxy
        export NO_PROXY="localhost,127.0.0.1,::1,192.168.0.0/16,10.0.0.0/8,172.16.0.0/12,100.64.0.0/10,.local"
        export no_proxy="$NO_PROXY"
        _NEKO_MULTILINK_EXPORTED=1
      fi
      return
    fi
  fi
  if [[ ${_NEKO_MULTILINK_EXPORTED:-0} == 1 || $_cur == "http://127.0.0.1:17421" || $_cur == "http://127.0.0.1:17424" ]]; then
    unset HTTP_PROXY HTTPS_PROXY ALL_PROXY http_proxy https_proxy all_proxy NO_PROXY no_proxy
    _NEKO_MULTILINK_EXPORTED=0
  fi
}

case ";${PROMPT_COMMAND:-};" in
  *";_neko_multilink_sync_env;"*) ;;
  *) PROMPT_COMMAND="_neko_multilink_sync_env${PROMPT_COMMAND:+;$PROMPT_COMMAND}" ;;
esac
_neko_multilink_sync_env

sudo() {
  local helper
  if _neko_multilink_enabled && helper=$(_neko_multilink_helper neko-aggregate-sudo); then
    "$helper" "$@"
  else
    command sudo "$@"
  fi
}

yay() {
  local helper
  if _neko_multilink_enabled && helper=$(_neko_multilink_helper neko-aggregate-sudo); then
    command yay --sudo "$helper" "$@"
  else
    command yay "$@"
  fi
}

curl() {
  local helper
  if _neko_multilink_enabled && helper=$(_neko_multilink_helper neko-curl-wrap); then
    "$helper" "$@"
  else
    command curl "$@"
  fi
}

wget() {
  local helper
  if _neko_multilink_enabled && helper=$(_neko_multilink_helper neko-wget-wrap); then
    "$helper" "$@"
  elif command -v /usr/bin/wget >/dev/null 2>&1; then
    command /usr/bin/wget "$@"
  else
    echo "wget: command not found" >&2
    return 127
  fi
}
