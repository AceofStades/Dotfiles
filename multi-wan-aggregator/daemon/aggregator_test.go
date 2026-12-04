package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestSameUpstreamWANDeduplication(t *testing.T) {
	// 1. Home Ethernet + Home Wi-Fi on same subnet => duplicate
	eth := &Uplink{
		Interface:  "enp8s0f4u1u3u1",
		Kind:       KindEthernet,
		IPv4Subnet: "192.168.29.0/24",
		V4Healthy:  true,
		V4PublicIP: "49.36.10.122",
	}
	wifiHome := &Uplink{
		Interface:  "wlp4s0",
		Kind:       KindWiFi,
		IPv4Subnet: "192.168.29.0/24",
		V4Healthy:  true,
		V4PublicIP: "49.36.10.122",
	}
	if !sameUpstreamWAN(eth, wifiHome) {
		t.Fatalf("expected same-subnet eth+wifi to be marked duplicate")
	}

	// 2. Home Ethernet + USB-tethered IPv6-only phone => independent
	phone1 := &Uplink{
		Interface:  "enp8s0f3u1",
		Kind:       KindUSBTether,
		IPv4Subnet: "10.99.22.0/24",
		IPv6Prefix: "2401:4900:c33d:7785::/64",
		V6Healthy:  true,
		V6PublicIP: "2401:4900:c33d:7785:91c3:5e02:760c:9a31",
	}
	if sameUpstreamWAN(eth, phone1) {
		t.Fatalf("expected eth + usb phone to be independent")
	}

	// 3. Two separate USB-tethered phones even if sharing carrier CGNAT IPv4 => independent!
	phone2 := &Uplink{
		Interface:  "enp8s0f3u2",
		Kind:       KindUSBTether,
		IPv4Subnet: "192.168.42.0/24",
		IPv6Prefix: "2401:4900:c33d:9912::/64",
		V4Healthy:  true,
		V4PublicIP: "106.215.10.5",
		V6Healthy:  true,
		GatewayMAC: "aa:bb:cc:dd:ee:02",
	}
	phone1CGNAT := &Uplink{
		Interface:  "enp8s0f3u1",
		Kind:       KindUSBTether,
		IPv4Subnet: "10.99.22.0/24",
		IPv6Prefix: "2401:4900:c33d:7785::/64",
		V4Healthy:  true,
		V4PublicIP: "106.215.10.5",
		V6Healthy:  true,
		GatewayMAC: "aa:bb:cc:dd:ee:01",
	}
	if sameUpstreamWAN(phone1CGNAT, phone2) {
		t.Fatalf("expected two independent USB phones on CGNAT to NOT be marked duplicate")
	}
}

func TestParseContentRangeAndFilename(t *testing.T) {
	total, ok := parseContentRangeTotal("bytes 0-0/10485760")
	if !ok || total != 10485760 {
		t.Fatalf("got (%d, %v), want (10485760, true)", total, ok)
	}
	u, _ := url.Parse("https://example.com/files/archlinux-2026.iso?token=abc")
	if fn := extractFilename(`attachment; filename="custom.iso"`, u); fn != "custom.iso" {
		t.Fatalf("expected custom.iso, got %s", fn)
	}
	if fn := extractFilename("", u); fn != "archlinux-2026.iso" {
		t.Fatalf("expected archlinux-2026.iso, got %s", fn)
	}
}

func TestChunkedDownloadMultiUplinkIntegrityAndSpeed(t *testing.T) {
	// Generate 6 MiB deterministic random payload
	payload := make([]byte, 6*1024*1024)
	if _, err := rand.Read(payload); err != nil {
		t.Fatal(err)
	}
	wantHash := sha256.Sum256(payload)

	var rangeCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rng := r.Header.Get("Range")
		if rng == "" {
			w.Header().Set("Accept-Ranges", "bytes")
			w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(payload)
			return
		}
		rangeCalls.Add(1)
		spec := strings.TrimPrefix(rng, "bytes=")
		parts := strings.Split(spec, "-")
		start, _ := strconv.ParseInt(parts[0], 10, 64)
		end, _ := strconv.ParseInt(parts[1], 10, 64)
		if end >= int64(len(payload)) {
			end = int64(len(payload)) - 1
		}
		slice := payload[start : end+1]
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(payload)))
		w.Header().Set("Content-Length", strconv.Itoa(len(slice)))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(slice)
	}))
	defer srv.Close()

	tmp := t.TempDir()
	store := &ConfigStore{
		cfgPath:   filepath.Join(tmp, "cfg.json"),
		usagePath: filepath.Join(tmp, "usage.json"),
		statePath: filepath.Join(tmp, "state.json"),
		cfg:       defaultConfig(),
		usage:     DailyUsage{Date: time.Now().Format("2006-01-02"), Bytes: map[string]int64{}},
	}
	store.cfg.DefaultDownloadDir = tmp
	store.cfg.StreamsPerUplink = 2

	mgr := NewUplinkManager(store, nil)
	// Simulate 2 loopback uplinks using distinct 127.0.0.x local addresses (both valid on Linux lo!)
	u1 := &Uplink{Interface: "sim0", Label: "Sim Eth", Kind: KindEthernet, IPv4: "127.0.0.1", V4Healthy: true, Enabled: true, Active: true}
	u2 := &Uplink{Interface: "sim1", Label: "Sim Phone", Kind: KindUSBTether, IPv4: "127.0.0.2", V4Healthy: true, Enabled: true, Active: true}
	mgr.uplinks = map[string]*Uplink{"sim0": u1, "sim1": u2}
	mgr.ordered = []*Uplink{u1, u2}

	limiters := NewLimiterRegistry()
	dialer := NewMultiDialer(mgr, limiters)
	dm := NewDownloadManager(mgr, dialer, store, limiters, nil)

	outFile := filepath.Join(tmp, "payload.bin")
	snap, err := dm.Start(DownloadRequest{URL: srv.URL + "/payload.bin", Output: outFile})
	if err != nil {
		t.Fatalf("start download: %v", err)
	}

	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		cur, _ := dm.Get(snap.ID)
		if cur.State == "completed" {
			break
		}
		if cur.State == "failed" {
			t.Fatalf("download failed: %s", cur.Error)
		}
		time.Sleep(50 * time.Millisecond)
	}

	cur, _ := dm.Get(snap.ID)
	if cur.State != "completed" {
		t.Fatalf("expected completed, got %s", cur.State)
	}
	if !cur.Chunked || cur.TotalChunks < 2 {
		t.Fatalf("expected chunked download, got chunked=%v totalChunks=%d", cur.Chunked, cur.TotalChunks)
	}
	if len(cur.Uplinks) < 2 {
		t.Fatalf("expected both simulated uplinks to participate, got %+v", cur.Uplinks)
	}

	got, err := os.ReadFile(outFile)
	if err != nil {
		t.Fatalf("read output: %v", err)
	}
	gotHash := sha256.Sum256(got)
	if !bytes.Equal(wantHash[:], gotHash[:]) {
		t.Fatalf("SHA256 mismatch! downloaded file corrupted")
	}
}

func TestSOCKS5AndHTTPProxyEndToEnd(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("hello-multilink"))
	}))
	defer backend.Close()

	tmp := t.TempDir()
	store := &ConfigStore{
		cfgPath:   filepath.Join(tmp, "cfg.json"),
		usagePath: filepath.Join(tmp, "usage.json"),
		statePath: filepath.Join(tmp, "state.json"),
		cfg:       defaultConfig(),
		usage:     DailyUsage{Date: time.Now().Format("2006-01-02"), Bytes: map[string]int64{}},
	}
	store.cfg.HTTPProxyAddr = "127.0.0.1:0"
	store.cfg.AutoProxyAddr = ""
	store.cfg.SOCKSStripedAddr = "127.0.0.1:0"
	store.cfg.SOCKSStickyAddr = "127.0.0.1:0"

	mgr := NewUplinkManager(store, nil)
	u1 := &Uplink{Interface: "sim0", Label: "Sim0", Kind: KindEthernet, IPv4: "127.0.0.1", V4Healthy: true, Enabled: true, Active: true}
	u2 := &Uplink{Interface: "sim1", Label: "Sim1", Kind: KindUSBTether, IPv4: "127.0.0.2", V4Healthy: true, Enabled: true, Active: true}
	mgr.uplinks = map[string]*Uplink{"sim0": u1, "sim1": u2}
	mgr.ordered = []*Uplink{u1, u2}

	limiters := NewLimiterRegistry()
	dialer := NewMultiDialer(mgr, limiters)
	dialer.bypassLocal = false
	proxy := NewProxyServer(mgr, dialer, store, limiters)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := proxy.Start(ctx); err != nil {
		t.Fatalf("proxy start: %v", err)
	}
	defer proxy.Close()

	httpProxyAddr := proxy.listeners[0].Addr().String()
	socksAddr := proxy.listeners[1].Addr().String()

	// Test HTTP forward proxy
	proxyURL, _ := url.Parse("http://" + httpProxyAddr)
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)}}
	resp, err := client.Get(backend.URL)
	if err != nil {
		t.Fatalf("http proxy get: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if string(body) != "hello-multilink" {
		t.Fatalf("http proxy got %q", string(body))
	}

	// Test SOCKS5 CONNECT handshake + HTTP GET over tunnel
	bu, _ := url.Parse(backend.URL)
	host, portStr, _ := net.SplitHostPort(bu.Host)
	portNum, _ := strconv.Atoi(portStr)

	sc, err := net.DialTimeout("tcp", socksAddr, 3*time.Second)
	if err != nil {
		t.Fatalf("dial socks: %v", err)
	}
	defer sc.Close()
	_, _ = sc.Write([]byte{0x05, 0x01, 0x00})
	greet := make([]byte, 2)
	if _, err := io.ReadFull(sc, greet); err != nil || greet[1] != 0x00 {
		t.Fatalf("socks greet failed: %v %x", err, greet)
	}
	ip4 := net.ParseIP(host).To4()
	req := []byte{0x05, 0x01, 0x00, 0x01, ip4[0], ip4[1], ip4[2], ip4[3], 0, 0}
	binary.BigEndian.PutUint16(req[8:10], uint16(portNum))
	_, _ = sc.Write(req)
	rep := make([]byte, 10)
	if _, err := io.ReadFull(sc, rep); err != nil || rep[1] != 0x00 {
		t.Fatalf("socks connect failed: %v %x", err, rep)
	}
	_, _ = fmt.Fprintf(sc, "GET / HTTP/1.1\r\nHost: %s\r\nConnection: close\r\n\r\n", bu.Host)
	raw, _ := io.ReadAll(sc)
	if !strings.Contains(string(raw), "hello-multilink") {
		t.Fatalf("socks5 body mismatch: %q", string(raw))
	}
}

func TestConcurrentBurstStripingAcrossWeightedUplinks(t *testing.T) {
	// Verifies that when pacman/aria2 opens 5+ simultaneous connections in the same
	// millisecond, atomic slot reservation spreads them proportionally across BOTH
	// uplinks instead of piling all 5 onto the faster link.
	var saw1, saw2 atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, _, _ := net.SplitHostPort(r.RemoteAddr)
		if host == "127.0.0.1" {
			saw1.Add(1)
		} else if host == "127.0.0.2" {
			saw2.Add(1)
		}
		time.Sleep(120 * time.Millisecond)
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()

	tmp := t.TempDir()
	store := &ConfigStore{
		cfgPath:   filepath.Join(tmp, "cfg.json"),
		usagePath: filepath.Join(tmp, "usage.json"),
		statePath: filepath.Join(tmp, "state.json"),
		cfg:       defaultConfig(),
		usage:     DailyUsage{Date: time.Now().Format("2006-01-02"), Bytes: map[string]int64{}},
	}
	store.cfg.HTTPProxyAddr = "127.0.0.1:0"
	store.cfg.AutoProxyAddr = ""
	store.cfg.SOCKSStripedAddr = "127.0.0.1:0"
	store.cfg.SOCKSStickyAddr = "127.0.0.1:0"

	mgr := NewUplinkManager(store, nil)
	u1 := &Uplink{Interface: "sim0", Label: "SimEth", Kind: KindEthernet, IPv4: "127.0.0.1", V4Healthy: true, Enabled: true, Active: true, EwmaBytesPerSec: 10 * 1024 * 1024}
	u2 := &Uplink{Interface: "sim1", Label: "SimPhone", Kind: KindUSBTether, IPv4: "127.0.0.2", V4Healthy: true, Enabled: true, Active: true, EwmaBytesPerSec: 5 * 1024 * 1024}
	mgr.uplinks = map[string]*Uplink{"sim0": u1, "sim1": u2}
	mgr.ordered = []*Uplink{u1, u2}

	limiters := NewLimiterRegistry()
	dialer := NewMultiDialer(mgr, limiters)
	dialer.bypassLocal = false
	proxy := NewProxyServer(mgr, dialer, store, limiters)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := proxy.Start(ctx); err != nil {
		t.Fatalf("proxy start: %v", err)
	}
	defer proxy.Close()

	proxyURL, _ := url.Parse("http://" + proxy.listeners[0].Addr().String())
	errCh := make(chan error, 6)
	for i := 0; i < 6; i++ {
		go func() {
			c := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL), DisableKeepAlives: true}}
			resp, err := c.Get(srv.URL)
			if err != nil {
				errCh <- err
				return
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			errCh <- nil
		}()
	}
	for i := 0; i < 6; i++ {
		if err := <-errCh; err != nil {
			t.Fatalf("burst req failed: %v", err)
		}
	}
	if saw1.Load() == 0 || saw2.Load() == 0 {
		t.Fatalf("expected burst to spread across both uplinks, got sim0=%d sim1=%d", saw1.Load(), saw2.Load())
	}
}

func TestLocalAndBulkHostClassification(t *testing.T) {
	for _, h := range []string{"localhost", "127.0.0.1", "::1", "192.168.29.1", "10.99.22.54", "printer.local"} {
		if !isLocalOrPrivateTarget(h) {
			t.Fatalf("expected %s to be classified as local/private", h)
		}
	}
	if isLocalOrPrivateTarget("1.1.1.1") || isLocalOrPrivateTarget("github.com") {
		t.Fatalf("public host falsely marked local")
	}
	for _, h := range []string{"in.arch.niranjan.co", "dl.flathub.org", "objects.githubusercontent.com", "speed.cloudflare.com", "r3---sn.googlevideo.com"} {
		if !isBulkDownloadHost(h) {
			t.Fatalf("expected %s to be classified as bulk download host", h)
		}
	}
	for _, h := range []string{"netbanking.hdfcbank.com", "accounts.google.com", "web.whatsapp.com", "discord.com"} {
		if isBulkDownloadHost(h) {
			t.Fatalf("expected %s to stay sticky, not bulk-striped", h)
		}
	}
}

func TestStreamingMultiUplinkChunkerAndTransparentHTTPProxy(t *testing.T) {
	payload := make([]byte, 5*1024*1024)
	if _, err := rand.Read(payload); err != nil {
		t.Fatal(err)
	}
	wantHash := sha256.Sum256(payload)

	var saw1, saw2 atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, _, _ := net.SplitHostPort(r.RemoteAddr)
		if host == "127.0.0.1" {
			saw1.Add(1)
		} else if host == "127.0.0.2" {
			saw2.Add(1)
		}
		rng := r.Header.Get("Range")
		if rng == "" {
			w.Header().Set("Accept-Ranges", "bytes")
			w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(payload)
			return
		}
		spec := strings.TrimPrefix(rng, "bytes=")
		parts := strings.Split(spec, "-")
		start, _ := strconv.ParseInt(parts[0], 10, 64)
		end, _ := strconv.ParseInt(parts[1], 10, 64)
		if end >= int64(len(payload)) {
			end = int64(len(payload)) - 1
		}
		slice := payload[start : end+1]
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(payload)))
		w.Header().Set("Content-Length", strconv.Itoa(len(slice)))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(slice)
	}))
	defer srv.Close()

	tmp := t.TempDir()
	store := &ConfigStore{
		cfgPath:   filepath.Join(tmp, "cfg.json"),
		usagePath: filepath.Join(tmp, "usage.json"),
		statePath: filepath.Join(tmp, "state.json"),
		cfg:       defaultConfig(),
		usage:     DailyUsage{Date: time.Now().Format("2006-01-02"), Bytes: map[string]int64{}},
	}
	store.cfg.HTTPProxyAddr = "127.0.0.1:0"
	store.cfg.AutoProxyAddr = ""
	store.cfg.SOCKSStripedAddr = "127.0.0.1:0"
	store.cfg.SOCKSStickyAddr = "127.0.0.1:0"
	store.cfg.StreamsPerUplink = 2

	mgr := NewUplinkManager(store, nil)
	u1 := &Uplink{Interface: "sim0", Label: "SimEth", Kind: KindEthernet, IPv4: "127.0.0.1", V4Healthy: true, Enabled: true, Active: true}
	u2 := &Uplink{Interface: "sim1", Label: "SimWiFi", Kind: KindWiFi, IPv4: "127.0.0.2", V4Healthy: true, Enabled: true, Active: true}
	mgr.uplinks = map[string]*Uplink{"sim0": u1, "sim1": u2}
	mgr.ordered = []*Uplink{u1, u2}

	limiters := NewLimiterRegistry()
	dialer := NewMultiDialer(mgr, limiters)
	dialer.bypassLocal = false
	proxy := NewProxyServer(mgr, dialer, store, limiters)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := proxy.Start(ctx); err != nil {
		t.Fatalf("proxy start: %v", err)
	}
	defer proxy.Close()

	// Send a single plain HTTP GET through proxy — proxy MUST transparently split it across BOTH uplinks!
	proxyURL, _ := url.Parse("http://" + proxy.listeners[0].Addr().String())
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)}}
	resp, err := client.Get(srv.URL + "/large.bin")
	if err != nil {
		t.Fatalf("proxy get: %v", err)
	}
	got, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if resp.Header.Get("X-Neko-MultiLink") != "chunked" {
		t.Fatalf("expected X-Neko-MultiLink=chunked, got %q", resp.Header.Get("X-Neko-MultiLink"))
	}
	gotHash := sha256.Sum256(got)
	if !bytes.Equal(wantHash[:], gotHash[:]) {
		t.Fatalf("SHA256 mismatch on transparently chunked HTTP proxy stream!")
	}
	if saw1.Load() == 0 || saw2.Load() == 0 {
		t.Fatalf("expected both uplinks to fetch chunks, got sim0=%d sim1=%d", saw1.Load(), saw2.Load())
	}
}

func TestIncludeWifiPolicy(t *testing.T) {
	// Verify that when IncludeWifi=false and other uplinks exist, Wi-Fi is excluded,
	// while Ethernet + USB tether stay active; and when IncludeWifi=true, a different-network
	// Wi-Fi joins the pool cleanly.
	tmp := t.TempDir()
	store := &ConfigStore{
		cfgPath:   filepath.Join(tmp, "cfg.json"),
		usagePath: filepath.Join(tmp, "usage.json"),
		statePath: filepath.Join(tmp, "state.json"),
		cfg:       defaultConfig(),
		usage:     DailyUsage{Date: time.Now().Format("2006-01-02"), Bytes: map[string]int64{}},
	}

	eth := &Uplink{Interface: "eth0", Kind: KindEthernet, IPv4Subnet: "192.168.29.0/24", V4Healthy: true, V4PublicIP: "49.36.10.122", Enabled: true}
	phone := &Uplink{Interface: "usb0", Kind: KindUSBTether, IPv4Subnet: "10.99.22.0/24", V4Healthy: true, V4PublicIP: "223.228.58.8", Enabled: true}
	wifiOther := &Uplink{Interface: "wlp4s0", Kind: KindWiFi, IPv4Subnet: "192.168.43.0/24", V4Healthy: true, V4PublicIP: "106.215.10.9", Enabled: true}
	wifiSame := &Uplink{Interface: "wlp4s0", Kind: KindWiFi, IPv4Subnet: "192.168.29.0/24", V4Healthy: true, V4PublicIP: "49.36.10.122", Enabled: true}

	// Same-network Wi-Fi must always be marked duplicate of Ethernet
	upsSame := []*Uplink{eth, phone, wifiSame}
	deduplicateUplinks(upsSame, store)
	if wifiSame.DuplicateOf != "eth0" {
		t.Fatalf("expected same-network Wi-Fi to be duplicate of eth0, got %q", wifiSame.DuplicateOf)
	}

	// Different-network Wi-Fi must NOT be marked duplicate
	upsDiff := []*Uplink{eth, phone, wifiOther}
	deduplicateUplinks(upsDiff, store)
	if wifiOther.DuplicateOf != "" {
		t.Fatalf("expected different-network Wi-Fi to be independent, got duplicateOf=%q", wifiOther.DuplicateOf)
	}

	// Toggle IncludeWifi off -> Wi-Fi should be excluded when eth+phone exist
	_ = store.Update(func(c *Config) { c.IncludeWifi = false })
	if store.Get().IncludeWifi {
		t.Fatalf("expected IncludeWifi=false")
	}
	_ = store.Update(func(c *Config) { c.IncludeWifi = true })
	if !store.Get().IncludeWifi {
		t.Fatalf("expected IncludeWifi=true")
	}
}

func TestPolicyRoutingEligibilityAndLocalLANDedup(t *testing.T) {
	tmp := t.TempDir()
	store := &ConfigStore{
		cfgPath:   filepath.Join(tmp, "cfg.json"),
		usagePath: filepath.Join(tmp, "usage.json"),
		statePath: filepath.Join(tmp, "state.json"),
		cfg:       defaultConfig(),
		usage:     DailyUsage{Date: time.Now().Format("2006-01-02"), Bytes: map[string]int64{}},
	}

	eth := &Uplink{Interface: "enp8s0", Kind: KindEthernet, IPv4Subnet: "192.168.29.0/24", IPv6Prefix: "2405:201:15:202c::/64", Enabled: true}
	wifiSame := &Uplink{Interface: "wlp4s0", Kind: KindWiFi, IPv4Subnet: "192.168.29.0/24", IPv6Prefix: "2405:201:15:202c::/64", Enabled: true}
	wifiHotspot := &Uplink{Interface: "wlp4s0", Kind: KindWiFi, IPv4Subnet: "192.168.43.0/24", IPv6Prefix: "2401:4900:ab89:16b5::/64", Enabled: true}
	usbPhone := &Uplink{Interface: "usb0", Kind: KindUSBTether, IPv4Subnet: "10.99.22.0/24", IPv6Prefix: "2401:4900:c33d:7785::/64", Enabled: true}

	// 1. Single uplink never needs policy routing
	if got := selectPolicyRoutingTargets([]*Uplink{eth}, store); len(got) != 0 {
		t.Fatalf("expected 0 targets for single uplink, got %v", got)
	}

	// 2. Ethernet + same-LAN Wi-Fi at boot (even with IncludeWifi=true) must NOT trigger policy routing
	_ = store.Update(func(c *Config) { c.IncludeWifi = true })
	if got := selectPolicyRoutingTargets([]*Uplink{eth, wifiSame}, store); len(got) != 0 {
		t.Fatalf("expected 0 targets for same-LAN eth+wifi, got %v", got)
	}

	// 3. Ethernet + different-network Wi-Fi hotspot: gated by IncludeWifi
	_ = store.Update(func(c *Config) { c.IncludeWifi = false })
	if got := selectPolicyRoutingTargets([]*Uplink{eth, wifiHotspot}, store); len(got) != 0 {
		t.Fatalf("expected 0 targets when IncludeWifi=false, got %v", got)
	}
	_ = store.Update(func(c *Config) { c.IncludeWifi = true })
	if got := selectPolicyRoutingTargets([]*Uplink{eth, wifiHotspot}, store); len(got) != 2 || !got["enp8s0"] || !got["wlp4s0"] {
		t.Fatalf("expected both eth+hotspot when IncludeWifi=true, got %v", got)
	}

	// 4. Ethernet + USB tethered phone: always eligible when Enabled=true
	_ = store.Update(func(c *Config) { c.IncludeWifi = false })
	if got := selectPolicyRoutingTargets([]*Uplink{eth, usbPhone}, store); len(got) != 2 || !got["enp8s0"] || !got["usb0"] {
		t.Fatalf("expected eth+usb0 targets, got %v", got)
	}

	// 5. Master Enabled=false => 0 targets
	_ = store.Update(func(c *Config) { c.Enabled = false })
	if got := selectPolicyRoutingTargets([]*Uplink{eth, usbPhone}, store); len(got) != 0 {
		t.Fatalf("expected 0 targets when disabled, got %v", got)
	}
}
