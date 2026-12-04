# multi-wan-aggregator-usercustomize
"""Auto-configure Neko Multi-Link HTTP/SOCKS5 proxies for all Python processes."""

import os


def _neko_sync_python_proxy():
    if os.environ.get("NEKO_AGGREGATE_NO_PROXY") == "1":
        return
    if os.environ.get("HTTP_PROXY") or os.environ.get("http_proxy"):
        return

    rt = os.path.join(os.environ.get("XDG_RUNTIME_DIR") or "/tmp", "neko")
    pid_path = os.path.join(rt, "aggregate.pid")
    state_path = os.path.join(rt, "aggregate.json")

    with open(pid_path, "r", encoding="utf-8") as pf:
        pid = int(pf.read().strip())
    os.kill(pid, 0)

    with open(state_path, "r", encoding="utf-8") as sf:
        state = sf.read()
    if '"enabled":true,"includeWifi":' not in state:
        return

    if '"aggregating":true' in state:
        http_p = "http://127.0.0.1:17421"
        socks_p = "socks5h://127.0.0.1:17422"
    else:
        http_p = "http://127.0.0.1:17424"
        socks_p = "socks5h://127.0.0.1:17423"

    no_p = "localhost,127.0.0.1,::1,192.168.0.0/16,10.0.0.0/8,172.16.0.0/12,100.64.0.0/10,.local"
    for k, v in (
        ("HTTP_PROXY", http_p),
        ("HTTPS_PROXY", http_p),
        ("ALL_PROXY", socks_p),
        ("http_proxy", http_p),
        ("https_proxy", http_p),
        ("all_proxy", socks_p),
        ("NO_PROXY", no_p),
        ("no_proxy", no_p),
    ):
        os.environ.setdefault(k, v)


try:
    _neko_sync_python_proxy()
except Exception:
    pass
