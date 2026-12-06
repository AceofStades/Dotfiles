# multi-wan-aggregator-usercustomize
"""Auto-configure Neko Multi-Link HTTP/SOCKS5 proxies for all Python processes."""

import os


_NEKO_HTTP_PROXIES = {"", "http://127.0.0.1:17421", "http://127.0.0.1:17424"}
_NEKO_PROXY_KEYS = (
    "HTTP_PROXY",
    "HTTPS_PROXY",
    "ALL_PROXY",
    "http_proxy",
    "https_proxy",
    "all_proxy",
    "NO_PROXY",
    "no_proxy",
)


def _neko_sync_python_proxy():
    if os.environ.get("NEKO_AGGREGATE_NO_PROXY") == "1":
        return
    cur = os.environ.get("HTTP_PROXY") or os.environ.get("http_proxy") or ""
    if cur not in _NEKO_HTTP_PROXIES:
        return

    rt = os.path.join(os.environ.get("XDG_RUNTIME_DIR") or "/tmp", "neko")
    pid_path = os.path.join(rt, "aggregate.pid")
    state_path = os.path.join(rt, "aggregate.json")

    enabled = False
    state = ""
    try:
        with open(pid_path, "r", encoding="utf-8") as pf:
            pid = int(pf.read().strip())
        os.kill(pid, 0)
        with open(state_path, "r", encoding="utf-8") as sf:
            state = sf.read()
        enabled = '"enabled":true,"includeWifi":' in state
    except Exception:
        enabled = False

    if not enabled:
        if cur:
            for k in _NEKO_PROXY_KEYS:
                os.environ.pop(k, None)
        return

    if '"aggregating":true' in state:
        http_p = "http://127.0.0.1:17421"
    else:
        http_p = "http://127.0.0.1:17424"

    for sk in ("ALL_PROXY", "all_proxy"):
        if os.environ.get(sk) in ("socks5h://127.0.0.1:17422", "socks5h://127.0.0.1:17423"):
            os.environ.pop(sk, None)

    no_p = "localhost,127.0.0.1,::1,192.168.0.0/16,10.0.0.0/8,172.16.0.0/12,100.64.0.0/10,.local"
    for k, v in (
        ("HTTP_PROXY", http_p),
        ("HTTPS_PROXY", http_p),
        ("http_proxy", http_p),
        ("https_proxy", http_p),
        ("NO_PROXY", no_p),
        ("no_proxy", no_p),
    ):
        os.environ[k] = v


try:
    _neko_sync_python_proxy()
except Exception:
    pass
