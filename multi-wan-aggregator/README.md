# Multi-WAN Bandwidth Aggregator (`neko-aggregate`)

Standalone, Plexo-style OS-wide Multi-WAN bandwidth aggregator for Arch Linux / NetworkManager setups. Pools multiple independent internet connections (Ethernet, USB-tethered phones, and separate Wi-Fi networks/hotspots) automatically for downloads, package upgrades (`pacman` / `yay`), browser downloads, CLI tools, and multi-connection proxies — without requiring `sudo`, modifying saved NetworkManager profiles, altering DNS, or changing any existing dotfiles.

## What It Does

1. **In-Memory Source Policy Routing (No Root / No Saved Profile Edits)**
   - Automatically discovers all independent physical uplinks (`ethernet`, `rndis_host` / `cdc_ether` / `cdc_ncm` / `ipheth` USB tethers, `wifi`) and monitors hot-plug/unplug live via `nmcli monitor`.
   - Uses PyGObject `libnm` (`Device.reapply_async()`) in [`daemon/nm-policy-route.py`](daemon/nm-policy-route.py) to attach per-uplink routing tables (`201..249`, metric `1201..1249`, `onlink=true`) and rules (`10201..10249`) strictly **in memory** only when 2+ eligible independent uplinks are connected, and clears them cleanly when dropping back to a single link or stopping.
   - Never runs `nmcli connection modify`, never writes ephemeral DHCP IPs/gateways into `/etc/NetworkManager/system-connections/`, and never touches router DHCP/RA DNS or `/etc/resolv.conf`.
2. **Dual-Stack Health & Smart WAN Deduplication**
   - Independently probes IPv4 (`1.1.1.1`) and IPv6 (`[2606:4700:4700::1111]`) per uplink (handles IPv6-only cellular USB tethers cleanly alongside dual-stack fiber).
   - Deduplicates adapters sharing the same LAN subnet or router WAN IP while preserving multiple cellular USB tethers even behind CGNAT.
   - Includes a live **Wi-Fi Mix** toggle (`neko-aggregate wifi on|off|toggle`) to include/exclude Wi-Fi hotspots alongside Ethernet/USB tethering.
3. **Plexo-Style Range-Chunked Download Engine + Streaming Chunker**
   - Adaptive `1–8 MiB` byte-range chunk splitting across parallel TCP streams on every healthy uplink, with mid-download hot-plug pickup, slow-link tail-chunk racing, stall watchdog, per-uplink bandwidth caps and daily data budgets, sparse `.neko-part` resume, and desktop notifications.
   - Exposes `GET /api/stream?url=...` (ordered in-memory sliding-window chunker) used for transparent plain-HTTP proxy chunking and streaming `pacman` / `yay` package downloads (`XferCommand`) under `DownloadUser=alpm`.
4. **OS-Wide Multi-Link Proxies**
   - `127.0.0.1:17421` — Striped HTTP/HTTPS proxy (automatically chunk-splits plain HTTP GETs `>= 2 MiB`).
   - `127.0.0.1:17424` — Smart auto-proxy synced to `gsettings org.gnome.system.proxy` only while 2+ uplinks are active (stripes CDNs/mirrors/GitHub/Flathub/video/files; stays sticky for banking/auth; bypasses LAN/localhost directly).
   - `127.0.0.1:17422` / `17423` — Striped and sticky SOCKS5 proxies (`neko-aggregate run [--sticky] <cmd>`).
5. **Same-LAN ARP-Flux Guard (`neko-network-wired-priority`)**
   - Optional companion service that disconnects Wi-Fi only when it shares a subnet/prefix/gateway with active Ethernet (preventing dual-homed same-LAN IPv4 ARP flux and route flapping) while leaving independent hotspots and USB-tethered phones connected, and reconnects Wi-Fi when wired LAN unplugs.
6. **Optional Browser WebExtension & Shell Integration**
   - [`browser-extension/`](browser-extension/) intercepts large Zen/Firefox browser downloads (with cookies, headers, referer, and save path), adds a right-click context menu entry, and provides a toolbar toggle popup.
   - [`integrations/neko-shell-network-panel.patch`](integrations/neko-shell-network-panel.patch) provides an optional Network Panel UI patch if you use `neko-shell`.

## Dependencies (Arch Linux)

- `go` (build-time only)
- `python`, `python-gobject`, `libnm`, `networkmanager`
- `curl`, `iproute2`
- Optional: `libnotify` (desktop notifications), `wl-clipboard` (for `neko-dl-clipboard`), `zsh` / `bash` (opt-in shell hooks)

## Quick Install

Nothing is installed until you run `install.sh`:

```bash
cd multi-wan-aggregator
./install.sh
```

Options:
- `./install.sh --shell-hook`: Also adds an opt-in source block to `~/.zshrc` and/or `~/.bashrc` (`dl`, `net-links`, `net-speed`, `net-watch`, `net-boost`, zero-fork auto-proxy env when 2+ links are active, and `sudo`/`yay`/`curl` acceleration wrappers).
- `./install.sh --browser-ext`: Installs the WebExtension into any existing Zen/Firefox profile under `~/.config/zen` or `~/.mozilla/firefox`.
- `./install.sh --no-wired-priority`: Installs `neko-aggregate.service` without enabling `neko-wired-priority.service`.
- `./install.sh --prefix /custom/dir`: Install into a custom prefix instead of `~/.local`.

## Usage

```bash
neko-aggregate status                         # Show active links, IPs, speeds, caps
neko-aggregate speedtest                      # Benchmark each link individually vs combined
neko-aggregate watch                          # Live terminal dashboard
neko-aggregate wifi on|off|toggle             # Include/exclude independent Wi-Fi in mix
neko-dl <url> [-o ~/Downloads/]               # Range-chunked multi-link download
neko-dl-clipboard                             # Download http(s) URL from clipboard
neko-aggregate run <command> [args...]        # Run any command via striped proxies
neko-aggregate limit <iface> <rate|off>       # Per-link bandwidth cap (e.g. 5M)
neko-aggregate budget <iface> <size|off>      # Daily data cap per link (e.g. 2GB)
```

## Uninstall

Removes every installed binary, systemd user service, in-memory policy route, desktop proxy setting, and opt-in shell hook block cleanly:

```bash
./multi-wan-aggregator/uninstall.sh
```
