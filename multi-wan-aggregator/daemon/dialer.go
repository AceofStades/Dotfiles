package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"net"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// RateLimiter implements a lightweight thread-safe token bucket per uplink.
type RateLimiter struct {
	mu           sync.Mutex
	bytesPerSec  float64
	tokens       float64
	lastRefill   time.Time
}

func NewRateLimiter(bytesPerSec float64) *RateLimiter {
	return &RateLimiter{
		bytesPerSec: bytesPerSec,
		tokens:      bytesPerSec / 4,
		lastRefill:  time.Now(),
	}
}

func (rl *RateLimiter) SetRate(bytesPerSec float64) {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	rl.bytesPerSec = bytesPerSec
	if rl.tokens > bytesPerSec {
		rl.tokens = bytesPerSec
	}
}

func (rl *RateLimiter) Wait(ctx context.Context, n int) error {
	if n <= 0 {
		return nil
	}
	for {
		rl.mu.Lock()
		rate := rl.bytesPerSec
		if rate <= 0 {
			rl.mu.Unlock()
			return nil
		}
		now := time.Now()
		elapsed := now.Sub(rl.lastRefill).Seconds()
		rl.lastRefill = now
		rl.tokens += elapsed * rate
		maxBurst := rate * 0.5
		if maxBurst < 64*1024 {
			maxBurst = 64 * 1024
		}
		if rl.tokens > maxBurst {
			rl.tokens = maxBurst
		}
		if rl.tokens >= float64(n) {
			rl.tokens -= float64(n)
			rl.mu.Unlock()
			return nil
		}
		deficit := float64(n) - rl.tokens
		rl.tokens = 0
		waitDur := time.Duration(deficit / rate * float64(time.Second))
		rl.mu.Unlock()

		if waitDur < time.Millisecond {
			waitDur = time.Millisecond
		}
		if waitDur > 250*time.Millisecond {
			waitDur = 250 * time.Millisecond
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(waitDur):
		}
	}
}

type LimiterRegistry struct {
	mu       sync.Mutex
	limiters map[string]*RateLimiter
}

func NewLimiterRegistry() *LimiterRegistry {
	return &LimiterRegistry{limiters: map[string]*RateLimiter{}}
}

func (lr *LimiterRegistry) Get(iface string, limitMBps float64) *RateLimiter {
	bps := limitMBps * 1024 * 1024
	lr.mu.Lock()
	defer lr.mu.Unlock()
	rl, ok := lr.limiters[iface]
	if !ok {
		rl = NewRateLimiter(bps)
		lr.limiters[iface] = rl
	} else {
		rl.SetRate(bps)
	}
	return rl
}

type dnsCacheEntry struct {
	v4      []net.IP
	v6      []net.IP
	expires time.Time
}

// MultiDialer handles smart dual-stack dialing pinned to specific uplinks,
// plus weighted striped / sticky-host uplink selection with automatic failover.
type MultiDialer struct {
	mgr         *UplinkManager
	limiters    *LimiterRegistry
	bypassLocal bool

	pickMu    sync.Mutex
	rrCounter atomic.Uint64

	dnsMu    sync.RWMutex
	dnsCache map[string]dnsCacheEntry
}

func NewMultiDialer(mgr *UplinkManager, limiters *LimiterRegistry) *MultiDialer {
	return &MultiDialer{
		mgr:         mgr,
		limiters:    limiters,
		bypassLocal: true,
		dnsCache:    map[string]dnsCacheEntry{},
	}
}

func readResolvNameservers() []string {
	f, err := os.Open("/etc/resolv.conf")
	if err != nil {
		return nil
	}
	defer f.Close()
	var servers []string
	seen := map[string]bool{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[0] == "nameserver" {
			ns := fields[1]
			if !seen[ns] && net.ParseIP(ns) != nil {
				seen[ns] = true
				servers = append(servers, ns)
			}
		}
	}
	return servers
}

func lookupViaNameserver(ctx context.Context, ns, host string) ([]net.IP, []net.IP, error) {
	addr := net.JoinHostPort(ns, "53")
	r := &net.Resolver{
		PreferGo: true,
		Dial: func(dctx context.Context, network, _ string) (net.Conn, error) {
			d := &net.Dialer{Timeout: 2 * time.Second}
			return d.DialContext(dctx, network, addr)
		},
	}
	ips, err := r.LookupIPAddr(ctx, host)
	if err != nil {
		return nil, nil, err
	}
	var v4, v6 []net.IP
	for _, ipa := range ips {
		if a4 := ipa.IP.To4(); a4 != nil {
			v4 = append(v4, a4)
		} else if ipa.IP != nil {
			v6 = append(v6, ipa.IP)
		}
	}
	if len(v4) == 0 && len(v6) == 0 {
		return nil, nil, errors.New("empty dns reply")
	}
	return v4, v6, nil
}

func (d *MultiDialer) resolveHost(ctx context.Context, host string) ([]net.IP, []net.IP, error) {
	if ip := net.ParseIP(host); ip != nil {
		if v4 := ip.To4(); v4 != nil {
			return []net.IP{v4}, nil, nil
		}
		return nil, []net.IP{ip}, nil
	}

	now := time.Now()
	d.dnsMu.RLock()
	if ent, ok := d.dnsCache[host]; ok && now.Before(ent.expires) {
		d.dnsMu.RUnlock()
		return ent.v4, ent.v6, nil
	}
	d.dnsMu.RUnlock()

	rctx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()

	// Query the system's own /etc/resolv.conf nameservers with fast hedging:
	// try the first nameserver immediately, and if it hasn't replied in 400ms,
	// hedge to the remaining nameservers in /etc/resolv.conf (respecting the
	// user's router DHCP/RA DNS without waiting 5s on a packet-dropped UDP query).
	servers := readResolvNameservers()
	var v4, v6 []net.IP
	var err error
	if len(servers) > 0 {
		type res struct {
			v4  []net.IP
			v6  []net.IP
			err error
		}
		ch := make(chan res, len(servers))
		hctx, hcancel := context.WithCancel(rctx)
		go func(ns string) {
			a, b, e := lookupViaNameserver(hctx, ns, host)
			ch <- res{a, b, e}
		}(servers[0])

		launchedRest := false
		launchRest := func() {
			if launchedRest {
				return
			}
			launchedRest = true
			for _, ns := range servers[1:] {
				go func(srv string) {
					a, b, e := lookupViaNameserver(hctx, srv, host)
					ch <- res{a, b, e}
				}(ns)
			}
		}

		timer := time.NewTimer(400 * time.Millisecond)
		remaining := 1
		got := false
		for !got {
			select {
			case r := <-ch:
				remaining--
				if r.err == nil && (len(r.v4) > 0 || len(r.v6) > 0) {
					v4, v6, err = r.v4, r.v6, nil
					got = true
				} else {
					err = r.err
					if !launchedRest && len(servers) > 1 {
						remaining += len(servers) - 1
						launchRest()
					}
					if remaining <= 0 {
						got = true
					}
				}
			case <-timer.C:
				if !launchedRest && len(servers) > 1 {
					remaining += len(servers) - 1
					launchRest()
				}
			case <-rctx.Done():
				err = rctx.Err()
				got = true
			}
		}
		timer.Stop()
		hcancel()
	}

	if err != nil || (len(v4) == 0 && len(v6) == 0) {
		ips, derr := net.DefaultResolver.LookupIPAddr(rctx, host)
		if derr != nil {
			if err != nil {
				return nil, nil, err
			}
			return nil, nil, derr
		}
		v4, v6 = nil, nil
		for _, ipa := range ips {
			if a4 := ipa.IP.To4(); a4 != nil {
				v4 = append(v4, a4)
			} else if ipa.IP != nil {
				v6 = append(v6, ipa.IP)
			}
		}
	}

	d.dnsMu.Lock()
	if len(d.dnsCache) > 1024 {
		d.dnsCache = map[string]dnsCacheEntry{}
	}
	d.dnsCache[host] = dnsCacheEntry{v4: v4, v6: v6, expires: time.Now().Add(60 * time.Second)}
	d.dnsMu.Unlock()

	return v4, v6, nil
}

// DialUplink dials `addr` (host:port) strictly out of the given uplink, automatically
// selecting IPv4 or IPv6 based on both the uplink's healthy families and the target's DNS records.
func (d *MultiDialer) DialUplink(ctx context.Context, u *Uplink, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	v4s, v6s, err := d.resolveHost(ctx, host)
	if err != nil {
		return nil, err
	}

	type attempt struct {
		network string
		localIP string
		remote  net.IP
	}
	var attempts []attempt

	// Prefer the family with lower latency on this uplink if both are healthy & available
	preferV6 := u.V6Healthy && (!u.V4Healthy || (u.V6LatencyMs > 0 && (u.V4LatencyMs == 0 || u.V6LatencyMs <= u.V4LatencyMs)))
	addV6 := func() {
		if u.V6Healthy && u.IPv6 != "" && len(v6s) > 0 {
			for i := 0; i < len(v6s) && i < 2; i++ {
				attempts = append(attempts, attempt{network: "tcp6", localIP: u.IPv6, remote: v6s[i]})
			}
		}
	}
	addV4 := func() {
		if u.V4Healthy && u.IPv4 != "" && len(v4s) > 0 {
			for i := 0; i < len(v4s) && i < 2; i++ {
				attempts = append(attempts, attempt{network: "tcp4", localIP: u.IPv4, remote: v4s[i]})
			}
		}
	}
	if preferV6 {
		addV6()
		addV4()
	} else {
		addV4()
		addV6()
	}

	if len(attempts) == 0 {
		return nil, fmt.Errorf("uplink %s (%s) has no matching IP family for %s", u.Interface, u.FamilyBadge(), host)
	}

	var lastErr error
	for _, a := range attempts {
		localIP := net.ParseIP(a.localIP)
		if localIP == nil {
			continue
		}
		nd := &net.Dialer{
			Timeout:   4 * time.Second,
			KeepAlive: 30 * time.Second,
			LocalAddr: &net.TCPAddr{IP: localIP},
		}
		target := net.JoinHostPort(a.remote.String(), port)
		conn, err := nd.DialContext(ctx, a.network, target)
		if err == nil {
			return conn, nil
		}
		lastErr = err
	}
	if lastErr == nil {
		lastErr = errors.New("dial failed")
	}
	return nil, lastErr
}

// CanReachHost returns true if the uplink has at least one healthy family matching host's DNS records.
func (d *MultiDialer) CanReachHost(ctx context.Context, u *Uplink, host string) bool {
	v4s, v6s, err := d.resolveHost(ctx, host)
	if err != nil {
		return u.Healthy()
	}
	if u.V4Healthy && len(v4s) > 0 {
		return true
	}
	if u.V6Healthy && len(v6s) > 0 {
		return true
	}
	return false
}

// isLocalOrPrivateTarget returns true for loopback, link-local, RFC1918/ULA, or
// CGNAT (100.64.0.0/10, e.g. Tailscale) targets so local servers, routers, and
// mesh peers always dial directly.
func isLocalOrPrivateTarget(host string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	if h == "localhost" || strings.HasSuffix(h, ".local") || strings.HasSuffix(h, ".localhost") {
		return true
	}
	ip := net.ParseIP(h)
	if ip == nil {
		return false
	}
	if v4 := ip.To4(); v4 != nil {
		// CGNAT / Tailscale 100.64.0.0/10
		if v4[0] == 100 && v4[1] >= 64 && v4[1] <= 127 {
			return true
		}
	}
	return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast()
}

// isBulkDownloadHost classifies CDN, mirror, package-registry, game-content,
// model-hub, video, and file-hosting domains that benefit from multi-uplink
// striping in desktop auto-proxy mode, while leaving auth/banking/chat sticky.
func isBulkDownloadHost(host string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	patterns := []string{
		"cdn", "mirror", "mirrors.", "cache.", "artifacts.",
		"download", "dl.", "files.", "file.", "release",
		"storage", "blob", "bucket", "object", "assets", "static", "media",
		"s3.", ".s3-", "amazonaws.com", "r2.", "cloudflarestorage.com",
		"storage.googleapis.com", "blob.core.windows.net",
		"cloudfront.net", "fastly.net", "akamaized.net", "akamaihd.net",
		"akamaitechnologies.com", "edgecastcdn.net", "azureedge.net", "bunnycdn",
		"jsdelivr.net", "unpkg.com",
		"flathub.org", "flatpak", "pkgbuild.com", "archlinux", "aur.archlinux.org",
		"niranjan.co", "albony.in", "nxtgen.com", "cicku.me",
		"kernel.org", "debian.org", "ubuntu.com", "fedoraproject.org",
		"github.com", "githubusercontent.com", "gitlab.com", "sourceforge.net", "archive.org",
		"huggingface.co", "hf.co", "xethub", "ollama.com", "ollama.ai",
		"civitai.com", "modelscope", "kaggle.com",
		"pypi.org", "pythonhosted.org", "npmjs.org", "crates.io", "proxy.golang.org",
		"nodejs.org", "playwright.dev", "nousresearch.com", "astral.sh",
		"rust-lang.org", "rustup.rs", "go.dev", "golang.org",
		"python.org", "anaconda.org", "rubygems.org", "maven.org", "nuget.org", "brew.sh",
		"pkg.dev", "r2.dev",
		"docker.io", "docker.com", "ghcr.io", "gcr.io", "quay.io",
		"steamcontent.com", "steampowered.com", "steamstatic.com", "epicgames.com",
		"rbxcdn.com", "itch.io", "nexusmods.com", "modrinth.com", "curseforge.com",
		"googlevideo.com", "googleusercontent.com", "gvt1.com", "gvt2.com",
		"dl.google.com", "drive.usercontent.google.com", "dropboxusercontent.com",
		"speed.cloudflare.com", "nflxvideo.net", "vimeocdn.com", "ttvnw.net",
		"fbcdn.net", "twimg.com", "discordapp.net", "discord.media",
		"mediafire.com", "mega.nz", "pixeldrain.com", "gofile.io",
		"1fichier.com", "hetzner.com", "digitaloceanspaces.com",
	}
	for _, p := range patterns {
		if strings.Contains(h, p) {
			return true
		}
	}
	return false
}

// DialBalanced dials `addr` across all active independent uplinks using either
// striped weighted load balancing or sticky-per-host consistent selection, with
// transparent failover if the chosen uplink fails. It returns a release callback
// that MUST be called when the connection closes so concurrent burst slots stay
// accurately balanced across every uplink.
func (d *MultiDialer) DialBalanced(ctx context.Context, addr string, sticky bool) (net.Conn, *Uplink, func(), error) {
	noop := func() {}
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, nil, noop, err
	}
	if d.bypassLocal && isLocalOrPrivateTarget(host) {
		nd := &net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}
		conn, err := nd.DialContext(ctx, "tcp", addr)
		return conn, nil, noop, err
	}
	uplinks := d.mgr.ActiveUplinks()
	if len(uplinks) <= 1 {
		// Single uplink or paused: zero-overhead OS default pass-through (main Ethernet / VPN)
		nd := &net.Dialer{Timeout: 8 * time.Second, KeepAlive: 30 * time.Second}
		conn, err := nd.DialContext(ctx, "tcp", addr)
		return conn, nil, noop, err
	}

	v4s, v6s, err := d.resolveHost(ctx, host)
	if err != nil {
		return nil, nil, noop, err
	}

	// Filter to uplinks that can reach at least one resolved address family
	var eligible []*Uplink
	for _, u := range uplinks {
		if (u.V4Healthy && len(v4s) > 0) || (u.V6Healthy && len(v6s) > 0) {
			eligible = append(eligible, u)
		}
	}
	if len(eligible) == 0 {
		eligible = uplinks
	}

	// Atomically order uplinks AND reserve a slot on the first choice so bursty
	// parallel dialers (e.g. pacman ParallelDownloads=5) immediately spread across
	// every active uplink instead of all seeing ActiveConns==0 and piling onto one.
	d.pickMu.Lock()
	for _, u := range eligible {
		u.ActiveConns = d.mgr.ConnCounter(u.Interface).Load()
	}
	ordered := d.orderUplinks(eligible, host, sticky)
	firstCounter := d.mgr.ConnCounter(ordered[0].Interface)
	firstCounter.Add(1)
	d.pickMu.Unlock()

	var lastErr error
	for idx, u := range ordered {
		var counter *atomic.Int64
		if idx == 0 {
			counter = firstCounter
		} else {
			counter = d.mgr.ConnCounter(u.Interface)
			counter.Add(1)
		}
		conn, err := d.DialUplink(ctx, u, addr)
		if err == nil {
			var once sync.Once
			release := func() { once.Do(func() { counter.Add(-1) }) }
			return conn, u, release, nil
		}
		counter.Add(-1)
		lastErr = err
		if len(ordered) >= 2 && idx == 0 {
			// Reactive failover: trigger an immediate debounced health check on dial failure
			// instead of polling aggressively when idle.
			d.mgr.TriggerHealthCheck()
		}
	}
	return nil, nil, noop, fmt.Errorf("all uplinks failed for %s: %w", addr, lastErr)
}

func (d *MultiDialer) orderUplinks(uplinks []*Uplink, host string, sticky bool) []*Uplink {
	if len(uplinks) <= 1 {
		return uplinks
	}
	if sticky {
		// Rendezvous / highest-random-weight hashing keeps host pinned to a consistent
		// uplink while cleanly failing over if that uplink disconnects.
		type scored struct {
			u     *Uplink
			score uint64
		}
		list := make([]scored, len(uplinks))
		for i, u := range uplinks {
			h := fnv.New64a()
			_, _ = h.Write([]byte(host))
			_, _ = h.Write([]byte("|"))
			_, _ = h.Write([]byte(u.Interface))
			list[i] = scored{u: u, score: h.Sum64()}
		}
		sort.Slice(list, func(i, j int) bool { return list[i].score > list[j].score })
		out := make([]*Uplink, len(list))
		for i, s := range list {
			out[i] = s.u
		}
		return out
	}

	// Striped weighted selection: rotate first so equal-score ties alternate cleanly,
	// give unmeasured uplinks optimistic exploration weight (mean of measured links)
	// instead of penalizing them, enforce a 1/6 floor against stale skew, and never
	// stack multiple connections onto a busy link while another healthy link is idle.
	idx := int(d.rrCounter.Add(1)-1) % len(uplinks)
	rotated := make([]*Uplink, 0, len(uplinks))
	rotated = append(rotated, uplinks[idx:]...)
	rotated = append(rotated, uplinks[:idx]...)

	var measuredSum, maxMeasured float64
	measuredCount := 0
	for _, u := range rotated {
		if u.EwmaBytesPerSec > 256*1024 {
			measuredSum += u.EwmaBytesPerSec
			measuredCount++
			if u.EwmaBytesPerSec > maxMeasured {
				maxMeasured = u.EwmaBytesPerSec
			}
		}
	}

	if measuredCount == 0 {
		sort.SliceStable(rotated, func(i, j int) bool {
			return rotated[i].ActiveConns < rotated[j].ActiveConns
		})
		return rotated
	}

	meanMeasured := measuredSum / float64(measuredCount)
	minWeight := maxMeasured / 6.0
	if minWeight < 512*1024 {
		minWeight = 512 * 1024
	}
	effWeight := func(u *Uplink) float64 {
		if u.EwmaBytesPerSec <= 256*1024 {
			return meanMeasured
		}
		if u.EwmaBytesPerSec < minWeight {
			return minWeight
		}
		return u.EwmaBytesPerSec
	}

	sort.SliceStable(rotated, func(i, j int) bool {
		// Zero-starvation rule: always fill an idle healthy uplink before stacking.
		if (rotated[i].ActiveConns == 0) != (rotated[j].ActiveConns == 0) {
			return rotated[i].ActiveConns == 0
		}
		ci := float64(rotated[i].ActiveConns + 1)
		cj := float64(rotated[j].ActiveConns + 1)
		return (effWeight(rotated[i]) / ci) > (effWeight(rotated[j]) / cj)
	})
	return rotated
}
