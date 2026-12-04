# Multi-WAN Bandwidth Aggregator (`neko-aggregate`)

Standalone, Plexo-style OS-wide Multi-WAN bandwidth aggregator for Arch Linux / NetworkManager setups. Pools multiple independent internet connections (Ethernet, USB-tethered phones, and separate Wi-Fi networks/hotspots) automatically for downloads, package upgrades (`pacman` / `yay`), browser downloads, CLI tools, non-interactive scripts, Python, and raw TCP/UDP ingress+egress — without modifying saved NetworkManager profiles, altering DNS, or changing any existing dotfiles unless explicitly opted in.

## What It Does

1. **In-Memory Source Policy Routing + Optional Reboot-Persistent Kernel L3 ECMP**
   - Automatically discovers all independent physical uplinks (`ethernet`, `rndis_host` / `cdc_ether` / `cdc_ncm` / `ipheth` USB tethers, `wifi`) and monitors hot-plug/unplug live via `nmcli monitor` with 15-second multi-link health re-probing.
   - Uses PyGObject `libnm` (`Device.reapply_async()`) in [`daemon/nm-policy-route.py`](daemon/nm-policy-route.py) to attach per-uplink routing tables (`201..249`, metric `1201..1249`, `onlink=true`) and rules (`10201..10249`) strictly **in memory** only when 2+ eligible independent uplinks are connected, and clears them cleanly on single-link or stop.
   - **Optional Kernel L3 ECMP (`neko-aggregate-install-ecmp`):** A tiny audited C helper ([`daemon/ecmp-helper/neko-ecmp-route.c`](daemon/ecmp-helper/neko-ecmp-route.c)) installed once to `/usr/local/libexec/neko-ecmp-route` with persistent `cap_net_admin=ep` (zero `sudo` on future reboots). Automatically balances raw non-proxied IPv4 & IPv6 ingress/egress across all healthy uplinks via `table 250` (`prio 15000: lookup main suppress_prefixlength 0` preserves LAN/router/VPN routes; `prio 20000: lookup 250`) and clears instantly back to main Ethernet if paused, stopped, or down to 1 WAN.
   - Never runs `nmcli connection modify`, never writes ephemeral DHCP IPs/gateways into `/etc/NetworkManager/system-connections/`, and never touches router DHCP/RA DNS or `/etc/resolv.conf`.
2. **Dual-Stack Health, Smart WAN Deduplication, & Instant Ethernet Failback**
   - Independently probes IPv4 (`1.1.1.1`) and IPv6 (`[2606:4700:4700::1111]`) per uplink (handles IPv6-only cellular USB tethers cleanly alongside dual-stack fiber).
   - Deduplicates adapters sharing the same LAN subnet or router WAN IP while preserving multiple cellular USB tethers even behind CGNAT.
   - Includes a live **Wi-Fi Mix** toggle (`neko-aggregate wifi on|off|toggle`).
   - Single-link / paused proxy requests use stock OS pass-through (`net.Dialer`) with zero overhead, and `ExecStopPost` failsafe cleanup ([`bin/neko-aggregate-cleanup`](bin/neko-aggregate-cleanup)) plus live daemon PID (`kill -0`) checks guarantee immediate fallback to main Ethernet if the daemon is ever paused or stopped.
3. **Plexo-Style Range-Chunked Download Engine + Mid-Download Hot-Plug**
   - Adaptive `1–8 MiB` byte-range chunk splitting across parallel TCP streams on every healthy uplink, with **mid-download hot-plug pickup** (even when started on 1 WAN!), slow-link tail-chunk racing, stall watchdog, worker-pool auto-recovery, per-uplink bandwidth caps & daily data budgets, sparse `.neko-part` resume, and desktop notifications.
   - **Partial-file adoption (`-C` / `--resume-partial`):** Adopt an existing partial file (e.g., interrupted `curl -C -` / `wget -c`) in O(1) without losing completed chunks.
   - **Presigned CDN URL auto-refresh:** Automatically re-probes the original URL on HTTP `401`/`403`/`410` (e.g., HuggingFace 1-hour signed `us.aws.cdn.hf.co` redirects) without aborting multi-hour GGUF/ISO downloads.
   - Exposes `GET /api/stream?url=...` (ordered sliding-window chunker with mid-stream hot-plug and presigned URL refresh) used for transparent plain-HTTP proxy chunking and streaming `pacman` / `yay` package downloads (`XferCommand`) under `DownloadUser=alpm`.
4. **Always-Ready OS-Wide Proxies & Universal Process Coverage**
   - `127.0.0.1:17421` — Striped HTTP/HTTPS proxy (automatically chunk-splits plain HTTP GETs `>= 2 MiB`, `>= 4 MiB` on 1 link for hot-plug).
   - `127.0.0.1:17424` — Smart auto-proxy synced to `gsettings`, `systemctl --user`, and D-Bus activation environment while enabled (stripes CDNs/mirrors/HuggingFace/GitHub/Flathub/Steam/cloud storage; stays sticky for banking/auth; bypasses LAN/localhost/Tailscale `100.64.0.0/10`; zero-overhead OS pass-through on 1 link so already-open apps switch to all WANs automatically when a 2nd link connects).
   - `127.0.0.1:17422` / `17423` — Striped and sticky SOCKS5 proxies (`neko-aggregate run [--sticky] <cmd>`).
   - Optional `--universal` mode adds marker-guarded PATH shims (`curl`, `wget`, `sudo`, `yay`, `flatpak`, `git`), non-interactive `BASH_ENV` hook ([`bin/neko-bash-env`](bin/neko-bash-env)), and Python [`python/usercustomize.py`](python/usercustomize.py) so even non-interactive `bash -c` scripts, AI agents, Makefiles, and Python tools automatically pool all WANs.
5. **Same-LAN ARP-Flux Guard (`neko-network-wired-priority`)**
   - Optional companion service that disconnects Wi-Fi only when it shares a subnet/prefix/gateway with active Ethernet while leaving independent hotspots and USB-tethered phones connected, and reconnects Wi-Fi when wired LAN unplugs.
6. **Optional Browser WebExtension & Shell Integration**
   - [`browser-extension/`](browser-extension/) intercepts Zen/Firefox browser downloads `>= 2 MiB` (including single-link start for mid-download hot-plug), preserving cookies, headers, referer, and save path, with toolbar toggle popup and context menu.
   - [`integrations/neko-shell-network-panel.patch`](integrations/neko-shell-network-panel.patch) provides an optional Network Panel UI patch if you use `neko-shell`.

## Dependencies (Arch Linux)

- `go` (build-time only)
- `python`, `python-gobject`, `libnm`, `networkmanager`
- `curl`, `iproute2`
- Optional: `gcc` + `libcap` (for `--with-ecmp` / `neko-aggregate-install-ecmp`), `libnotify` (desktop notifications), `wl-clipboard` (for `neko-dl-clipboard`), `zsh` / `bash` (opt-in shell hooks)

## Quick Install

Nothing is installed until you run `install.sh`:

```bash
cd multi-wan-aggregator
./install.sh
```

Opt-in flags (all strictly additive; pre-existing files are never overwritten):
- `./install.sh --shell-hook`: Adds an opt-in source block to `~/.zshrc` and/or `~/.bashrc` (`dl`, `net-links`, `net-speed`, `net-watch`, `net-boost`, zero-fork proxy sync, and `sudo`/`yay`/`curl`/`wget` wrappers).
- `./install.sh --universal`: Installs marker-guarded universal shims (`curl`, `wget`, `sudo`, `yay`, `flatpak`, `git` in `PREFIX/bin`), `~/.config/environment.d/20-neko-multilink.conf` (`BASH_ENV`), and Python `usercustomize.py` so non-interactive `bash -c`, scripts, and Python automatically use Multi-WAN.
- `./install.sh --browser-ext`: Installs the WebExtension into any existing Zen/Firefox profile under `~/.config/zen` or `~/.mozilla/firefox`.
- `./install.sh --with-ecmp`: Runs one-time `sudo` setup (`neko-aggregate-install-ecmp`) installing `/usr/local/libexec/neko-ecmp-route` with persistent `cap_net_admin=ep` for automatic reboot-persistent Kernel L3 ECMP across all raw TCP/UDP ingress & egress.
- `./install.sh --no-wired-priority`: Installs `neko-aggregate.service` without enabling `neko-wired-priority.service`.
- `./install.sh --prefix /custom/dir`: Install into a custom prefix instead of `~/.local`.

## Usage

```bash
neko-aggregate status                         # Show active links, IPs, speeds, caps
neko-aggregate speedtest                      # Benchmark each link individually vs combined
neko-aggregate watch                          # Live terminal dashboard
neko-aggregate wifi on|off|toggle             # Include/exclude independent Wi-Fi in mix
neko-dl <url> [-o ~/Downloads/]               # Range-chunked multi-link download
neko-dl -C -o partial.gguf <url>              # Adopt existing partial file & finish across all WANs
neko-dl-clipboard                             # Download http(s) URL from clipboard
neko-aggregate run <command> [args...]        # Run any command via striped proxies
neko-aggregate limit <iface> <rate|off>       # Per-link bandwidth cap (e.g. 5M)
neko-aggregate budget <iface> <size|off>      # Daily data cap per link (e.g. 2GB)
neko-aggregate-install-ecmp                   # One-time setup for Kernel L3 ECMP
```

## Uninstall

Removes every installed binary, systemd user service, in-memory policy route, ECMP table `250`, desktop/session proxy setting, opt-in shell hook block, and marker-tagged `--universal` shim/drop-in cleanly:

```bash
./multi-wan-aggregator/uninstall.sh
```
