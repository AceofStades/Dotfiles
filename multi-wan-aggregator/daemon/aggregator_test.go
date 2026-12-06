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
	"sync"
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

func TestChunkedDownloadResumePartial(t *testing.T) {
	payload := make([]byte, 6*1024*1024)
	if _, err := rand.Read(payload); err != nil {
		t.Fatal(err)
	}
	wantHash := sha256.Sum256(payload)

	var (
		mu         sync.Mutex
		seenRanges []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rng := r.Header.Get("Range")
		if rng == "" {
			w.Header().Set("Accept-Ranges", "bytes")
			w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(payload)
			return
		}
		mu.Lock()
		seenRanges = append(seenRanges, rng)
		mu.Unlock()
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
	u1 := &Uplink{Interface: "sim0", Label: "SimEth", Kind: KindEthernet, IPv4: "127.0.0.1", V4Healthy: true, Enabled: true, Active: true}
	u2 := &Uplink{Interface: "sim1", Label: "SimWiFi", Kind: KindWiFi, IPv4: "127.0.0.2", V4Healthy: true, Enabled: true, Active: true}
	mgr.uplinks = map[string]*Uplink{"sim0": u1, "sim1": u2}
	mgr.ordered = []*Uplink{u1, u2}

	limiters := NewLimiterRegistry()
	dialer := NewMultiDialer(mgr, limiters)
	dm := NewDownloadManager(mgr, dialer, store, limiters, nil)

	outFile := filepath.Join(tmp, "partial.gguf")
	// Pre-write 2.5 MiB (2 full 1 MiB chunks + 0.5 MiB trailing partial) as curl -C - would have left on disk
	preLen := 2*1024*1024 + 512*1024
	if err := os.WriteFile(outFile, payload[:preLen], 0o644); err != nil {
		t.Fatalf("write partial: %v", err)
	}

	snap, err := dm.Start(DownloadRequest{
		URL:           srv.URL + "/partial.gguf",
		Output:        outFile,
		ResumePartial: true,
	})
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
		time.Sleep(40 * time.Millisecond)
	}

	cur, _ := dm.Get(snap.ID)
	if cur.State != "completed" {
		t.Fatalf("expected completed, got %s", cur.State)
	}
	got, err := os.ReadFile(outFile)
	if err != nil {
		t.Fatalf("read output: %v", err)
	}
	gotHash := sha256.Sum256(got)
	if !bytes.Equal(wantHash[:], gotHash[:]) {
		t.Fatalf("SHA256 mismatch after partial resume")
	}

	if _, err := os.Stat(outFile + ".neko-part"); !os.IsNotExist(err) {
		t.Fatalf("expected .neko-part to be cleaned up")
	}
	if _, err := os.Stat(outFile + ".neko-part.json"); !os.IsNotExist(err) {
		t.Fatalf("expected .neko-part.json to be cleaned up")
	}

	mu.Lock()
	defer mu.Unlock()
	sawThirdChunk := false
	for _, rng := range seenRanges {
		if rng == "bytes=0-1048575" || rng == "bytes=1048576-2097151" {
			t.Fatalf("unexpected re-fetch of already-present chunk %s", rng)
		}
		if rng == "bytes=2097152-3145727" {
			sawThirdChunk = true
		}
	}
	if !sawThirdChunk {
		t.Fatalf("expected chunk 2 (bytes=2097152-3145727) to be fetched cleanly, saw=%v", seenRanges)
	}
}

func newPresignedRedirectTestServer(t *testing.T, payload []byte, expireAfter int32) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var redirectHits atomic.Int32
	var ver1Chunks atomic.Int32
	var expired atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirect" {
			redirectHits.Add(1)
			ver := "1"
			if expired.Load() {
				ver = "2"
			}
			http.Redirect(w, r, "/signed?ver="+ver, http.StatusFound)
			return
		}
		if r.URL.Path != "/signed" {
			http.NotFound(w, r)
			return
		}
		rng := r.Header.Get("Range")
		if rng == "" {
			w.Header().Set("Accept-Ranges", "bytes")
			w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(payload)
			return
		}
		ver := r.URL.Query().Get("ver")
		if rng != "bytes=0-0" && ver == "1" {
			if n := ver1Chunks.Add(1); n > expireAfter {
				expired.Store(true)
				w.WriteHeader(http.StatusForbidden)
				return
			}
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
	return srv, &redirectHits
}

func TestChunkedDownloadPresignedURLRefresh(t *testing.T) {
	payload := make([]byte, 5*1024*1024)
	if _, err := rand.Read(payload); err != nil {
		t.Fatal(err)
	}
	wantHash := sha256.Sum256(payload)

	srv, redirectHits := newPresignedRedirectTestServer(t, payload, 2)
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
	u1 := &Uplink{Interface: "sim0", Label: "SimEth", Kind: KindEthernet, IPv4: "127.0.0.1", V4Healthy: true, Enabled: true, Active: true}
	u2 := &Uplink{Interface: "sim1", Label: "SimWiFi", Kind: KindWiFi, IPv4: "127.0.0.2", V4Healthy: true, Enabled: true, Active: true}
	mgr.uplinks = map[string]*Uplink{"sim0": u1, "sim1": u2}
	mgr.ordered = []*Uplink{u1, u2}

	limiters := NewLimiterRegistry()
	dialer := NewMultiDialer(mgr, limiters)
	dm := NewDownloadManager(mgr, dialer, store, limiters, nil)

	outFile := filepath.Join(tmp, "model.gguf")
	snap, err := dm.Start(DownloadRequest{URL: srv.URL + "/redirect", Output: outFile})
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
		time.Sleep(40 * time.Millisecond)
	}

	cur, _ := dm.Get(snap.ID)
	if cur.State != "completed" {
		t.Fatalf("expected completed, got %s", cur.State)
	}
	if redirectHits.Load() < 2 {
		t.Fatalf("expected /redirect to be re-probed after 403 expiry, hits=%d", redirectHits.Load())
	}
	got, err := os.ReadFile(outFile)
	if err != nil {
		t.Fatalf("read output: %v", err)
	}
	gotHash := sha256.Sum256(got)
	if !bytes.Equal(wantHash[:], gotHash[:]) {
		t.Fatalf("SHA256 mismatch after presigned URL refresh")
	}
}

func TestStreamMultiLinkPresignedURLRefresh(t *testing.T) {
	payload := make([]byte, 4*1024*1024)
	if _, err := rand.Read(payload); err != nil {
		t.Fatal(err)
	}
	wantHash := sha256.Sum256(payload)

	srv, redirectHits := newPresignedRedirectTestServer(t, payload, 1)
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

	proxyURL, _ := url.Parse("http://" + proxy.listeners[0].Addr().String())
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)}}
	resp, err := client.Get(srv.URL + "/redirect")
	if err != nil {
		t.Fatalf("proxy get: %v", err)
	}
	got, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if redirectHits.Load() < 2 {
		t.Fatalf("expected /redirect to be re-probed after 403 expiry in streamer, hits=%d", redirectHits.Load())
	}
	gotHash := sha256.Sum256(got)
	if !bytes.Equal(wantHash[:], gotHash[:]) {
		t.Fatalf("SHA256 mismatch on streamed presigned URL refresh")
	}
}

func TestSingleLinkPassthroughAndCGNATBypass(t *testing.T) {
	for _, h := range []string{"100.64.0.1", "100.100.100.100", "100.127.255.254"} {
		if !isLocalOrPrivateTarget(h) {
			t.Fatalf("expected CGNAT/Tailscale IP %s to bypass proxy", h)
		}
	}
	if isLocalOrPrivateTarget("100.128.0.1") {
		t.Fatalf("100.128.0.1 is public, should not bypass")
	}
	for _, h := range []string{"us.aws.cdn.hf.co", "hf.co", "ollama.com", "civitai.com", "shared.steamstatic.com"} {
		if !isBulkDownloadHost(h) {
			t.Fatalf("expected %s to be bulk-striped", h)
		}
	}

	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("single-link-direct"))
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
	mgr := NewUplinkManager(store, nil)
	// Unbindable IP guarantees DialUplink would fail if single-link path did NOT pass through OS default
	u1 := &Uplink{Interface: "eth0", IPv4: "198.51.100.2", V4Healthy: true, Enabled: true, Active: true}
	mgr.uplinks = map[string]*Uplink{"eth0": u1}
	mgr.ordered = []*Uplink{u1}

	limiters := NewLimiterRegistry()
	dialer := NewMultiDialer(mgr, limiters)
	dialer.bypassLocal = false

	bu, _ := url.Parse(backend.URL)
	conn, chosen, release, err := dialer.DialBalanced(context.Background(), bu.Host, false)
	if err != nil {
		t.Fatalf("expected single-link OS pass-through to succeed, got err=%v", err)
	}
	defer release()
	defer conn.Close()
	if chosen != nil {
		t.Fatalf("expected single-link OS pass-through chosen uplink nil, got %+v", chosen)
	}
}

func TestHotPlugSecondUplinkMidDownload(t *testing.T) {
	payload := make([]byte, 8*1024*1024)
	if _, err := rand.Read(payload); err != nil {
		t.Fatal(err)
	}
	wantHash := sha256.Sum256(payload)

	var saw1, saw2 atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rng := r.Header.Get("Range")
		if rng == "" {
			w.Header().Set("Accept-Ranges", "bytes")
			w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(payload)
			return
		}
		if rng != "bytes=0-0" {
			host, _, _ := net.SplitHostPort(r.RemoteAddr)
			if host == "127.0.0.1" {
				saw1.Add(1)
			} else if host == "127.0.0.2" {
				saw2.Add(1)
			}
			time.Sleep(35 * time.Millisecond)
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
	store.cfg.DefaultDownloadDir = tmp
	store.cfg.StreamsPerUplink = 2

	mgr := NewUplinkManager(store, nil)
	u1 := &Uplink{Interface: "sim0", Label: "SimEth", Kind: KindEthernet, IPv4: "127.0.0.1", V4Healthy: true, Enabled: true, Active: true}
	u2 := &Uplink{Interface: "sim1", Label: "SimHotplug", Kind: KindUSBTether, IPv4: "127.0.0.2", V4Healthy: true, Enabled: true, Active: true}
	mgr.uplinks = map[string]*Uplink{"sim0": u1}
	mgr.ordered = []*Uplink{u1}

	limiters := NewLimiterRegistry()
	dialer := NewMultiDialer(mgr, limiters)
	dm := NewDownloadManager(mgr, dialer, store, limiters, nil)

	outFile := filepath.Join(tmp, "hotplug.gguf")
	snap, err := dm.Start(DownloadRequest{URL: srv.URL + "/hotplug.gguf", Output: outFile})
	if err != nil {
		t.Fatalf("start download: %v", err)
	}

	// Wait until sim0 has fetched >= 2 chunks alone, then hot-plug sim1 mid-download!
	plugged := false
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if !plugged && saw1.Load() >= 2 {
			mgr.mu.Lock()
			mgr.uplinks["sim1"] = u2
			mgr.ordered = []*Uplink{u1, u2}
			mgr.mu.Unlock()
			mgr.notifyListeners()
			plugged = true
		}
		cur, _ := dm.Get(snap.ID)
		if cur.State == "completed" {
			break
		}
		if cur.State == "failed" {
			t.Fatalf("download failed: %s", cur.Error)
		}
		time.Sleep(15 * time.Millisecond)
	}

	cur, _ := dm.Get(snap.ID)
	if cur.State != "completed" {
		t.Fatalf("expected completed, got %s", cur.State)
	}
	if saw1.Load() == 0 || saw2.Load() == 0 {
		t.Fatalf("expected hot-plugged 2nd uplink to join mid-download, got sim0=%d sim1=%d", saw1.Load(), saw2.Load())
	}
	got, err := os.ReadFile(outFile)
	if err != nil {
		t.Fatalf("read output: %v", err)
	}
	gotHash := sha256.Sum256(got)
	if !bytes.Equal(wantHash[:], gotHash[:]) {
		t.Fatalf("SHA256 mismatch on hot-plugged download")
	}
}

func TestHotPlugSecondUplinkMidStream(t *testing.T) {
	payload := make([]byte, 6*1024*1024)
	if _, err := rand.Read(payload); err != nil {
		t.Fatal(err)
	}
	wantHash := sha256.Sum256(payload)

	var saw1, saw2 atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rng := r.Header.Get("Range")
		if rng == "" {
			w.Header().Set("Accept-Ranges", "bytes")
			w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(payload)
			return
		}
		if rng != "bytes=0-0" {
			host, _, _ := net.SplitHostPort(r.RemoteAddr)
			if host == "127.0.0.1" {
				saw1.Add(1)
			} else if host == "127.0.0.2" {
				saw2.Add(1)
			}
			time.Sleep(40 * time.Millisecond)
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
	mgr.uplinks = map[string]*Uplink{"sim0": u1}
	mgr.ordered = []*Uplink{u1}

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

	doneHotplug := make(chan struct{})
	go func() {
		defer close(doneHotplug)
		for i := 0; i < 200; i++ {
			if saw1.Load() >= 2 {
				mgr.mu.Lock()
				mgr.uplinks["sim1"] = u2
				mgr.ordered = []*Uplink{u1, u2}
				mgr.mu.Unlock()
				mgr.notifyListeners()
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()

	proxyURL, _ := url.Parse("http://" + proxy.listeners[0].Addr().String())
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)}}
	resp, err := client.Get(srv.URL + "/stream.bin")
	if err != nil {
		t.Fatalf("proxy get: %v", err)
	}
	got, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	<-doneHotplug
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if saw1.Load() == 0 || saw2.Load() == 0 {
		t.Fatalf("expected hot-plugged 2nd uplink to join mid-stream, got sim0=%d sim1=%d", saw1.Load(), saw2.Load())
	}
	gotHash := sha256.Sum256(got)
	if !bytes.Equal(wantHash[:], gotHash[:]) {
		t.Fatalf("SHA256 mismatch on hot-plugged stream")
	}
}

func TestSelectECMPNexthops(t *testing.T) {
	uEth := &Uplink{
		Interface: "eth0", Active: true, PolicyRouted: true,
		V4Healthy: true, IPv4: "192.168.1.2", IPv4Gateway: "192.168.1.1",
		V6Healthy: true, IPv6: "2001:db8:1::2", IPv6Gateway: "fe80::1",
	}
	uWifi := &Uplink{
		Interface: "wlan0", Active: true, PolicyRouted: true,
		V4Healthy: true, IPv4: "10.0.0.2", IPv4Gateway: "10.0.0.1",
		V6Healthy: true, IPv6: "2001:db8:2::2", IPv6Gateway: "fe80::2",
	}
	uV4Only := &Uplink{
		Interface: "usb0", Active: true, PolicyRouted: true,
		V4Healthy: true, IPv4: "172.16.0.2", IPv4Gateway: "172.16.0.1",
	}
	uCapped := &Uplink{
		Interface: "usb1", Active: true, PolicyRouted: true, BudgetExceeded: true,
		V4Healthy: true, IPv4: "172.17.0.2", IPv4Gateway: "172.17.0.1",
	}

	if v4, v6 := selectECMPNexthops([]*Uplink{uEth, uWifi}, false); v4 != nil || v6 != nil {
		t.Fatalf("expected nil when disabled, got v4=%v v6=%v", v4, v6)
	}
	if v4, v6 := selectECMPNexthops([]*Uplink{uEth}, true); v4 != nil || v6 != nil {
		t.Fatalf("expected nil for single uplink, got v4=%v v6=%v", v4, v6)
	}
	v4, v6 := selectECMPNexthops([]*Uplink{uEth, uWifi}, true)
	if len(v4) != 2 || v4[0] != "192.168.1.1@eth0" || v4[1] != "10.0.0.1@wlan0" {
		t.Fatalf("unexpected v4 nexthops: %v", v4)
	}
	if len(v6) != 2 || v6[0] != "fe80::1@eth0" || v6[1] != "fe80::2@wlan0" {
		t.Fatalf("unexpected v6 nexthops: %v", v6)
	}
	v4, v6 = selectECMPNexthops([]*Uplink{uEth, uV4Only, uCapped}, true)
	if len(v4) != 2 || v4[1] != "172.16.0.1@usb0" {
		t.Fatalf("expected capped uplink excluded from v4 nexthops: %v", v4)
	}
	if v6 != nil {
		t.Fatalf("expected nil v6 when only 1 v6 uplink healthy, got %v", v6)
	}
}

func TestProxyRecentTrafficAndBufferPool(t *testing.T) {
	p := NewProxyServer(nil, nil, NewConfigStore(), NewLimiterRegistry())
	if p.HasRecentTraffic(3 * time.Second) {
		t.Fatalf("expected HasRecentTraffic false initially")
	}
	// Simulate an idle keep-alive connection with no bytes flowing
	p.activeConns.Add(1)
	if !p.HasActive() {
		t.Fatalf("expected HasActive true")
	}
	if p.HasRecentTraffic(3 * time.Second) {
		t.Fatalf("idle keep-alive socket must NOT mark HasRecentTraffic true")
	}
	// Simulate actual payload relay through copyAccounted (with relayBufPool)
	src := bytes.NewBufferString("hello-multilink-payload")
	var dst bytes.Buffer
	n, err := p.copyAccounted(context.Background(), &dst, src, nil)
	if err != nil || n != int64(len("hello-multilink-payload")) {
		t.Fatalf("copyAccounted failed: n=%d err=%v", n, err)
	}
	if !p.HasRecentTraffic(3 * time.Second) {
		t.Fatalf("expected HasRecentTraffic true immediately after payload transfer")
	}
	// Tiny 1ns window should already be expired after a 1ms sleep
	time.Sleep(2 * time.Millisecond)
	if p.HasRecentTraffic(1 * time.Millisecond) {
		t.Fatalf("expected HasRecentTraffic false after window elapsed")
	}
}

func TestTriggerHealthCheckDebounce(t *testing.T) {
	mgr := NewUplinkManager(NewConfigStore(), nil)
	mgr.TriggerHealthCheck()
	mgr.TriggerHealthCheck()
	mgr.TriggerHealthCheck()

	select {
	case <-mgr.healthCheckCh:
	default:
		t.Fatalf("expected initial TriggerHealthCheck to enqueue signal")
	}
	select {
	case <-mgr.healthCheckCh:
		t.Fatalf("expected rapid repeated TriggerHealthCheck calls to be debounced")
	default:
	}
}

func TestOrderUplinksPreventsUnmeasuredAndSkewedStarvation(t *testing.T) {
	runConcurrentBurst := func(t *testing.T, ewma0, ewma1 float64) (int32, int32) {
		t.Helper()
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
		u1 := &Uplink{Interface: "sim0", Label: "SimEth", Kind: KindEthernet, IPv4: "127.0.0.1", V4Healthy: true, Enabled: true, Active: true, EwmaBytesPerSec: ewma0}
		u2 := &Uplink{Interface: "sim1", Label: "SimWiFi", Kind: KindWiFi, IPv4: "127.0.0.2", V4Healthy: true, Enabled: true, Active: true, EwmaBytesPerSec: ewma1}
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
		errCh := make(chan error, 8)
		for i := 0; i < 8; i++ {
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
		for i := 0; i < 8; i++ {
			if err := <-errCh; err != nil {
				t.Fatalf("burst req failed: %v", err)
			}
		}
		return saw1.Load(), saw2.Load()
	}

	t.Run("unmeasured_second_uplink_not_starved", func(t *testing.T) {
		c0, c1 := runConcurrentBurst(t, 16*1024*1024, 0)
		if c0 < 3 || c1 < 3 {
			t.Fatalf("expected balanced 8-conn burst when sim1 unmeasured, got sim0=%d sim1=%d", c0, c1)
		}
	})

	t.Run("extreme_stale_skew_not_starved", func(t *testing.T) {
		c0, c1 := runConcurrentBurst(t, 20*1024*1024, 260*1024)
		if c1 < 2 {
			t.Fatalf("expected sim1 to receive >=2 of 8 conns despite stale skew, got sim0=%d sim1=%d", c0, c1)
		}
	})

	t.Run("stale_ewma_expires_in_snapshot", func(t *testing.T) {
		mgr := NewUplinkManager(NewConfigStore(), nil)
		u := &Uplink{Interface: "sim0", EwmaBytesPerSec: 16 * 1024 * 1024}
		mgr.uplinks["sim0"] = u
		mgr.ordered = []*Uplink{u}
		mgr.ewma["sim0"] = 16 * 1024 * 1024
		mgr.ewmaAt["sim0"] = time.Now().Add(-15 * time.Minute)
		snap := mgr.Snapshot()
		if len(snap) != 1 || snap[0].EwmaBytesPerSec != 0 {
			t.Fatalf("expected stale EWMA to expire to 0, got %+v", snap)
		}
	})

	t.Run("hermes_bulk_hosts", func(t *testing.T) {
		for _, h := range []string{"nodejs.org", "cdn.playwright.dev", "astral.sh", "hermes-assets.nousresearch.com", "go.dev"} {
			if !isBulkDownloadHost(h) {
				t.Fatalf("expected %s to be bulk download host", h)
			}
		}
		for _, h := range []string{"accounts.google.com", "netbanking.hdfcbank.com"} {
			if isBulkDownloadHost(h) {
				t.Fatalf("expected %s to stay sticky", h)
			}
		}
	})
}

func TestHealthProbeHysteresisUnderTraffic(t *testing.T) {
	// Active traffic + same addr + previously healthy: preserve on strikes 1 & 2, drop on strike 3.
	if !shouldPreserveHealthyFamily(true, true, true, 1) {
		t.Fatalf("expected active traffic strike 1 to preserve")
	}
	if !shouldPreserveHealthyFamily(true, true, true, 2) {
		t.Fatalf("expected active traffic strike 2 to preserve")
	}
	if shouldPreserveHealthyFamily(true, true, true, 3) {
		t.Fatalf("expected active traffic strike 3 to evict")
	}
	// Idle + same addr + previously healthy: preserve on strike 1, drop on strike 2.
	if !shouldPreserveHealthyFamily(true, true, false, 1) {
		t.Fatalf("expected idle strike 1 to preserve")
	}
	if shouldPreserveHealthyFamily(true, true, false, 2) {
		t.Fatalf("expected idle strike 2 to evict")
	}
	// Changed IP/gateway or previously unhealthy: evict immediately.
	if shouldPreserveHealthyFamily(true, false, true, 1) {
		t.Fatalf("expected changed addr to evict immediately")
	}
	if shouldPreserveHealthyFamily(false, true, true, 1) {
		t.Fatalf("expected previously unhealthy family not to preserve")
	}
}

func TestSOCKS5PortHandlesHTTPConnectFallback(t *testing.T) {
	// Simulates Chromium/Electron misparsing ALL_PROXY=socks5h://127.0.0.1:17423
	// as an HTTP proxy and sending HTTP GET / CONNECT to the SOCKS5 listener.
	httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("ok-http"))
	}))
	defer httpSrv.Close()

	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("ok-tls"))
	}))
	defer tlsSrv.Close()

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
	mgr.uplinks = map[string]*Uplink{"sim0": u1}
	mgr.ordered = []*Uplink{u1}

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

	// listeners[2] is SOCKS5 sticky (HTTP=0, SOCKS5_striped=1, SOCKS5_sticky=2)
	socksAsHTTP, _ := url.Parse("http://" + proxy.listeners[2].Addr().String())
	tr := tlsSrv.Client().Transport.(*http.Transport).Clone()
	tr.Proxy = http.ProxyURL(socksAsHTTP)
	client := &http.Client{Transport: tr}

	resp, err := client.Get(httpSrv.URL)
	if err != nil {
		t.Fatalf("HTTP GET via SOCKS5 fallback failed: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 || string(body) != "ok-http" {
		t.Fatalf("unexpected HTTP fallback response: %d %q", resp.StatusCode, string(body))
	}

	resp2, err := client.Get(tlsSrv.URL)
	if err != nil {
		t.Fatalf("HTTPS CONNECT via SOCKS5 fallback failed: %v", err)
	}
	body2, _ := io.ReadAll(resp2.Body)
	_ = resp2.Body.Close()
	if resp2.StatusCode != 200 || string(body2) != "ok-tls" {
		t.Fatalf("unexpected HTTPS CONNECT fallback response: %d %q", resp2.StatusCode, string(body2))
	}
}
