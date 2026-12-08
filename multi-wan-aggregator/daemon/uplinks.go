package main

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

type rxTxSample struct {
	rx   uint64
	tx   uint64
	at   time.Time
}

type UplinkManager struct {
	store *ConfigStore

	mu          sync.RWMutex
	uplinks     map[string]*Uplink
	ordered     []*Uplink
	samples          map[string]rxTxSample
	ewma             map[string]float64
	ewmaAt           map[string]time.Time
	lastDataNano     map[string]int64
	probeFails       map[string]int
	sessionUse       map[string]int64
	activeConns      map[string]*atomic.Int64
	listeners        []chan struct{}
	syncMu           sync.Mutex
	ecmpMu           sync.Mutex
	lastECMPSig      string
	ecmpWarned       bool
	healthCheckCh    chan struct{}
	lastHealthTrigNs atomic.Int64
	onChange         func()
}

func NewUplinkManager(store *ConfigStore, onChange func()) *UplinkManager {
	return &UplinkManager{
		store:         store,
		uplinks:       map[string]*Uplink{},
		samples:       map[string]rxTxSample{},
		ewma:          map[string]float64{},
		ewmaAt:        map[string]time.Time{},
		lastDataNano:  map[string]int64{},
		probeFails:    map[string]int{},
		sessionUse:    map[string]int64{},
		activeConns:   map[string]*atomic.Int64{},
		healthCheckCh: make(chan struct{}, 1),
		onChange:      onChange,
	}
}

// TriggerHealthCheck requests a debounced (max once per 10s), zero-fork
// reachability check after a real dial failure for fast reactive failover.
func (m *UplinkManager) TriggerHealthCheck() {
	if m == nil || m.healthCheckCh == nil {
		return
	}
	now := time.Now().UnixNano()
	prev := m.lastHealthTrigNs.Load()
	if prev != 0 && time.Duration(now-prev) < 10*time.Second {
		return
	}
	if !m.lastHealthTrigNs.CompareAndSwap(prev, now) {
		return
	}
	select {
	case m.healthCheckCh <- struct{}{}:
	default:
	}
}

func (m *UplinkManager) Subscribe() (<-chan struct{}, func()) {
	ch := make(chan struct{}, 1)
	m.mu.Lock()
	m.listeners = append(m.listeners, ch)
	m.mu.Unlock()
	return ch, func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		for i, c := range m.listeners {
			if c == ch {
				m.listeners = append(m.listeners[:i], m.listeners[i+1:]...)
				break
			}
		}
	}
}

func (m *UplinkManager) notifyListeners() {
	m.mu.RLock()
	listeners := append([]chan struct{}(nil), m.listeners...)
	m.mu.RUnlock()
	for _, ch := range listeners {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
	if m.onChange != nil {
		m.onChange()
	}
}

func (m *UplinkManager) ConnCounter(iface string) *atomic.Int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	c, ok := m.activeConns[iface]
	if !ok {
		c = &atomic.Int64{}
		m.activeConns[iface] = c
	}
	return c
}

func (m *UplinkManager) RecordBytes(iface string, n int64) {
	if n <= 0 {
		return
	}
	daily := m.store.AddUsage(iface, n)
	nowNs := time.Now().UnixNano()
	m.mu.Lock()
	m.sessionUse[iface] += n
	if m.lastDataNano != nil {
		m.lastDataNano[iface] = nowNs
	}
	u, ok := m.uplinks[iface]
	if ok {
		u.SessionBytes = m.sessionUse[iface]
		u.DailyBytes = daily
		if u.DailyBudgetGB > 0 && float64(daily) >= u.DailyBudgetGB*1024*1024*1024 {
			if !u.BudgetExceeded {
				u.BudgetExceeded = true
				u.Active = false
				u.StatusReason = "Daily data budget reached"
			}
		}
	}
	m.mu.Unlock()
}

func (m *UplinkManager) RecordThroughput(iface string, bytesPerSec float64) {
	if bytesPerSec <= 0 {
		return
	}
	now := time.Now()
	m.mu.Lock()
	defer m.mu.Unlock()
	prev := m.ewma[iface]
	if t, ok := m.ewmaAt[iface]; ok && now.Sub(t) > 10*time.Minute {
		prev = 0
	}
	if prev <= 0 {
		m.ewma[iface] = bytesPerSec
	} else {
		m.ewma[iface] = prev*0.7 + bytesPerSec*0.3
	}
	if m.ewmaAt != nil {
		m.ewmaAt[iface] = now
	}
	if u, ok := m.uplinks[iface]; ok {
		u.EwmaBytesPerSec = m.ewma[iface]
	}
}

func (m *UplinkManager) Snapshot() []*Uplink {
	m.mu.RLock()
	defer m.mu.RUnlock()
	now := time.Now()
	out := make([]*Uplink, 0, len(m.ordered))
	for _, u := range m.ordered {
		cp := *u
		if t, ok := m.ewmaAt[u.Interface]; ok && !t.IsZero() && now.Sub(t) > 10*time.Minute {
			cp.EwmaBytesPerSec = 0
		}
		if c, ok := m.activeConns[u.Interface]; ok {
			cp.ActiveConns = c.Load()
		}
		out = append(out, &cp)
	}
	return out
}

func shouldPreserveHealthyFamily(prevHealthy, sameAddr, activeTraffic bool, consecutiveFails int) bool {
	if !prevHealthy || !sameAddr {
		return false
	}
	if activeTraffic {
		return consecutiveFails < 3
	}
	return consecutiveFails < 2
}

func (m *UplinkManager) isReceivingTrafficLocked(iface string) bool {
	if u, ok := m.uplinks[iface]; ok && u.RxBytesPerSec >= 16*1024 {
		return true
	}
	if ts, ok := m.lastDataNano[iface]; ok && ts > 0 && time.Since(time.Unix(0, ts)) < 10*time.Second {
		return true
	}
	return false
}

func (m *UplinkManager) ActiveUplinks() []*Uplink {
	all := m.Snapshot()
	if !m.store.Get().Enabled {
		// When aggregation is disabled, still return the single primary healthy uplink for CLI downloads
		for _, u := range all {
			if u.Healthy() && u.Enabled && u.DuplicateOf == "" {
				return []*Uplink{u}
			}
		}
		return nil
	}
	var active []*Uplink
	for _, u := range all {
		if u.Active && u.Healthy() && !u.BudgetExceeded {
			active = append(active, u)
		}
	}
	return active
}

func (m *UplinkManager) GetUplink(iface string) *Uplink {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if u, ok := m.uplinks[iface]; ok {
		cp := *u
		return &cp
	}
	return nil
}

func (m *UplinkManager) SampleRates() (float64, float64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	var totalRx, totalTx float64
	for _, u := range m.ordered {
		rx, okRx := readSysUint64(filepath.Join("/sys/class/net", u.Interface, "statistics/rx_bytes"))
		tx, okTx := readSysUint64(filepath.Join("/sys/class/net", u.Interface, "statistics/tx_bytes"))
		if !okRx || !okTx {
			continue
		}
		prev, hasPrev := m.samples[u.Interface]
		m.samples[u.Interface] = rxTxSample{rx: rx, tx: tx, at: now}
		if hasPrev {
			dt := now.Sub(prev.at).Seconds()
			if dt > 0.05 {
				if rx >= prev.rx {
					u.RxBytesPerSec = float64(rx-prev.rx) / dt
				}
				if tx >= prev.tx {
					u.TxBytesPerSec = float64(tx-prev.tx) / dt
				}
			}
		}
		if u.Active || u.Healthy() {
			totalRx += u.RxBytesPerSec
			totalTx += u.TxBytesPerSec
		}
	}
	return totalRx, totalTx
}

func readSysUint64(path string) (uint64, bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	v, err := strconv.ParseUint(strings.TrimSpace(string(b)), 10, 64)
	if err != nil {
		return 0, false
	}
	return v, true
}

func readSysString(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func isVirtualInterface(dev string) bool {
	prefixes := []string{"lo", "docker", "br-", "veth", "virbr", "tailscale", "wg", "tun", "tap", "p2p-"}
	for _, p := range prefixes {
		if dev == p || strings.HasPrefix(dev, p) {
			return true
		}
	}
	return false
}

func detectDriver(dev string) string {
	target, err := filepath.EvalSymlinks(filepath.Join("/sys/class/net", dev, "device", "driver"))
	if err != nil {
		return ""
	}
	return filepath.Base(target)
}

func isUSBTetherDriver(driver string) bool {
	switch driver {
	case "rndis_host", "cdc_ether", "cdc_ncm", "cdc_mbim", "ipheth", "qmi_wwan", "cdc_subset":
		return true
	}
	return false
}

func usbParentAttr(dev, attr string) string {
	devPath, err := filepath.EvalSymlinks(filepath.Join("/sys/class/net", dev, "device"))
	if err != nil {
		return ""
	}
	parent := filepath.Dir(devPath)
	if v := readSysString(filepath.Join(parent, attr)); v != "" {
		return v
	}
	return readSysString(filepath.Join(devPath, attr))
}

func detectFriendlyLabel(dev, nmType, connName, driver string) (string, UplinkKind) {
	if nmType == "wifi" || exists(filepath.Join("/sys/class/net", dev, "wireless")) {
		if connName != "" {
			return connName, KindWiFi
		}
		return "Wi-Fi (" + dev + ")", KindWiFi
	}
	if isUSBTetherDriver(driver) {
		prod := usbParentAttr(dev, "product")
		mfg := usbParentAttr(dev, "manufacturer")
		if prod != "" && !strings.EqualFold(prod, "USB") {
			if mfg != "" && !strings.Contains(strings.ToLower(prod), strings.ToLower(mfg)) {
				return mfg + " " + prod, KindUSBTether
			}
			return prod, KindUSBTether
		}
		if mfg != "" {
			return mfg + " USB Tether", KindUSBTether
		}
		return "USB Phone (" + dev + ")", KindUSBTether
	}
	if nmType == "gsm" || nmType == "cdma" {
		if connName != "" {
			return connName, KindWWAN
		}
		return "Cellular (" + dev + ")", KindWWAN
	}
	prod := usbParentAttr(dev, "product")
	if strings.Contains(strings.ToLower(prod), "lan") || strings.Contains(strings.ToLower(prod), "ethernet") || prod == "" {
		return "Ethernet", KindEthernet
	}
	return prod, KindEthernet
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

type nmActiveConn struct {
	Device string
	Type   string
	Name   string
	UUID   string
}

func discoverNMActive() ([]nmActiveConn, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	// Use colon-escaped nmcli output
	out, err := exec.CommandContext(ctx, "nmcli", "-t", "-f", "DEVICE,TYPE,STATE,CONNECTION", "dev", "status").Output()
	if err != nil {
		return nil, err
	}
	uuidByDev := map[string]string{}
	if actOut, err := exec.CommandContext(ctx, "nmcli", "-t", "-f", "DEVICE,UUID", "connection", "show", "--active").Output(); err == nil {
		for _, line := range strings.Split(strings.TrimSpace(string(actOut)), "\n") {
			parts := splitNMFields(line)
			if len(parts) >= 2 && parts[0] != "" {
				uuidByDev[parts[0]] = parts[1]
			}
		}
	}

	var conns []nmActiveConn
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		parts := splitNMFields(line)
		if len(parts) < 4 {
			continue
		}
		dev, dtype, state, name := parts[0], parts[1], parts[2], parts[3]
		if dev == "" || state != "connected" || isVirtualInterface(dev) {
			continue
		}
		if dtype != "ethernet" && dtype != "wifi" && dtype != "gsm" && dtype != "cdma" {
			continue
		}
		conns = append(conns, nmActiveConn{
			Device: dev,
			Type:   dtype,
			Name:   name,
			UUID:   uuidByDev[dev],
		})
	}
	return conns, nil
}

func splitNMFields(line string) []string {
	var fields []string
	var cur strings.Builder
	escaped := false
	for _, r := range line {
		if escaped {
			cur.WriteRune(r)
			escaped = false
			continue
		}
		if r == '\\' {
			escaped = true
			continue
		}
		if r == ':' {
			fields = append(fields, cur.String())
			cur.Reset()
			continue
		}
		cur.WriteRune(r)
	}
	fields = append(fields, cur.String())
	return fields
}

type ipRouteEntry struct {
	Dst     string `json:"dst"`
	Gateway string `json:"gateway"`
	Dev     string `json:"dev"`
	Metric  int    `json:"metric"`
	PrefSrc string `json:"prefsrc"`
}

type ipRuleEntry struct {
	Priority int    `json:"priority"`
	Src      string `json:"src"`
	SrcLen   int    `json:"srclen"`
	Table    string `json:"table"`
}

type ipNeighEntry struct {
	Dst    string `json:"dst"`
	Dev    string `json:"dev"`
	LLAddr string `json:"lladdr"`
}

func readDefaultRoutes(v6 bool) map[string]ipRouteEntry {
	args := []string{"-j", "-4", "route", "show", "table", "main"}
	if v6 {
		args = []string{"-j", "-6", "route", "show", "table", "main"}
	}
	out, err := exec.Command("ip", args...).Output()
	if err != nil {
		return nil
	}
	var entries []ipRouteEntry
	if json.Unmarshal(out, &entries) != nil {
		return nil
	}
	best := map[string]ipRouteEntry{}
	for _, e := range entries {
		if e.Dst != "default" || e.Dev == "" || e.Gateway == "" {
			continue
		}
		if prev, ok := best[e.Dev]; !ok || e.Metric < prev.Metric {
			best[e.Dev] = e
		}
	}
	return best
}

func readNeighbors() map[string]string {
	out, err := exec.Command("ip", "-j", "neigh", "show").Output()
	if err != nil {
		return nil
	}
	var entries []ipNeighEntry
	if json.Unmarshal(out, &entries) != nil {
		return nil
	}
	res := map[string]string{}
	for _, e := range entries {
		if e.Dev != "" && e.Dst != "" && e.LLAddr != "" {
			res[e.Dev+"|"+e.Dst] = strings.ToLower(e.LLAddr)
		}
	}
	return res
}

func readGlobalAddrs(dev string) (ip4, subnet4, ip6, prefix6 string) {
	iface, err := net.InterfaceByName(dev)
	if err != nil {
		return
	}
	addrs, err := iface.Addrs()
	if err != nil {
		return
	}
	for _, a := range addrs {
		ipNet, ok := a.(*net.IPNet)
		if !ok || ipNet.IP == nil || !ipNet.IP.IsGlobalUnicast() {
			continue
		}
		if v4 := ipNet.IP.To4(); v4 != nil {
			if ip4 == "" {
				ip4 = v4.String()
				ones, _ := ipNet.Mask.Size()
				netIP := v4.Mask(ipNet.Mask)
				subnet4 = fmt.Sprintf("%s/%d", netIP.String(), ones)
			}
		} else {
			if ip6 == "" {
				ip6 = ipNet.IP.String()
				ones, _ := ipNet.Mask.Size()
				netIP := ipNet.IP.Mask(ipNet.Mask)
				prefix6 = fmt.Sprintf("%s/%d", netIP.String(), ones)
			}
		}
	}
	return
}

func assignTableIDs(devs []string) map[string]int {
	sorted := append([]string(nil), devs...)
	sort.Strings(sorted)
	used := map[int]bool{}
	res := map[string]int{}
	for _, dev := range sorted {
		h := fnv.New32a()
		_, _ = h.Write([]byte(dev))
		tid := 201 + int(h.Sum32()%45)
		for used[tid] {
			tid++
			if tid > 249 {
				tid = 201
			}
		}
		used[tid] = true
		res[dev] = tid
	}
	return res
}

func hasKernelPolicyRoute(v6 bool, dev, srcMatch, gw string, tableID int) bool {
	if srcMatch == "" || gw == "" {
		return true
	}
	tableStr := strconv.Itoa(tableID)
	ruleArgs := []string{"-j", "-4", "rule", "show"}
	routeArgs := []string{"-j", "-4", "route", "show", "table", tableStr}
	if v6 {
		ruleArgs = []string{"-j", "-6", "rule", "show"}
		routeArgs = []string{"-j", "-6", "route", "show", "table", tableStr}
	}
	ruleOut, err := exec.Command("ip", ruleArgs...).Output()
	if err != nil {
		return false
	}
	var rules []ipRuleEntry
	if json.Unmarshal(ruleOut, &rules) != nil {
		return false
	}
	wantSrc := srcMatch
	wantLen := 0
	if pfx, err := netip.ParsePrefix(srcMatch); err == nil {
		wantSrc = pfx.Addr().String()
		wantLen = pfx.Bits()
	}
	ruleFound := false
	for _, r := range rules {
		if r.Table != tableStr {
			continue
		}
		if r.Src == wantSrc && (wantLen == 0 || r.SrcLen == 0 || r.SrcLen == wantLen) {
			ruleFound = true
			break
		}
	}
	if !ruleFound {
		return false
	}

	routeOut, err := exec.Command("ip", routeArgs...).Output()
	if err != nil {
		return false
	}
	var routes []ipRouteEntry
	if json.Unmarshal(routeOut, &routes) != nil {
		return false
	}
	for _, r := range routes {
		if r.Dst == "default" && r.Dev == dev && r.Gateway == gw {
			return true
		}
	}
	return false
}

func policyHelperPath() string {
	if envPath := os.Getenv("NEKO_POLICY_HELPER"); envPath != "" && exists(envPath) {
		return envPath
	}
	if exe, err := os.Executable(); err == nil {
		if resolved, err := filepath.EvalSymlinks(exe); err == nil {
			exe = resolved
		}
		cand := filepath.Join(filepath.Dir(exe), "nm-policy-route.py")
		if exists(cand) {
			return cand
		}
	}
	if home, err := os.UserHomeDir(); err == nil {
		for _, cand := range []string{
			filepath.Join(home, ".local", "lib", "multi-wan-aggregator", "nm-policy-route.py"),
			filepath.Join(home, ".local", "share", "multi-wan-aggregator", "nm-policy-route.py"),
			filepath.Join(home, ".local", "bin", "nm-policy-route.py"),
			filepath.Join(home, "neko-shell", "aggregator", "nm-policy-route.py"),
		} {
			if exists(cand) {
				return cand
			}
		}
	}
	return ""
}

func hasAnyNekoPolicyRoute(tableID int) bool {
	if tableID < 201 || tableID > 249 {
		return false
	}
	tableStr := strconv.Itoa(tableID)
	for _, fam := range []string{"-4", "-6"} {
		out, err := exec.Command("ip", "-j", fam, "rule", "show").Output()
		if err != nil {
			continue
		}
		var rules []ipRuleEntry
		if json.Unmarshal(out, &rules) != nil {
			continue
		}
		for _, r := range rules {
			if r.Table == tableStr && r.Priority >= 10201 && r.Priority <= 10249 {
				return true
			}
		}
	}
	return false
}

func ensurePolicyRouting(u *Uplink) bool {
	if u.Interface == "" {
		return false
	}
	v4Needed := u.IPv4 != "" && u.IPv4Gateway != "" && u.IPv4Subnet != ""
	v6Needed := u.IPv6 != "" && u.IPv6Gateway != "" && u.IPv6Prefix != ""
	if !v4Needed && !v6Needed {
		return false
	}

	v4OK := !v4Needed || hasKernelPolicyRoute(false, u.Interface, u.IPv4, u.IPv4Gateway, u.TableID)
	v6OK := !v6Needed || hasKernelPolicyRoute(true, u.Interface, u.IPv6Prefix, u.IPv6Gateway, u.TableID)
	if v4OK && v6OK {
		return true
	}

	helper := policyHelperPath()
	if helper == "" {
		log.Printf("[uplinks] policy helper nm-policy-route.py not found; skipping policy routing on %s", u.Interface)
		return false
	}

	args := []string{helper, "apply", "--iface", u.Interface, "--table", strconv.Itoa(u.TableID)}
	if v4Needed {
		args = append(args, "--v4-ip", u.IPv4, "--v4-subnet", u.IPv4Subnet, "--v4-gw", u.IPv4Gateway)
	}
	if v6Needed {
		args = append(args, "--v6-prefix", u.IPv6Prefix, "--v6-gw", u.IPv6Gateway)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	if out, err := exec.CommandContext(ctx, "python3", args...).CombinedOutput(); err != nil {
		log.Printf("[uplinks] in-memory policy routing apply on %s failed: %v (%s)", u.Interface, err, strings.TrimSpace(string(out)))
		return false
	}
	log.Printf("[uplinks] installed in-memory source policy routing on %s (table %d, v4=%v, v6=%v)", u.Interface, u.TableID, v4Needed, v6Needed)
	// Wait up to 2.5s for NetworkManager to finish committing both IPv4 and IPv6
	// table routes into the kernel before probing reachability.
	deadline := time.Now().Add(2500 * time.Millisecond)
	for time.Now().Before(deadline) {
		ready4 := !v4Needed || hasKernelPolicyRoute(false, u.Interface, u.IPv4, u.IPv4Gateway, u.TableID)
		ready6 := !v6Needed || hasKernelPolicyRoute(true, u.Interface, u.IPv6Prefix, u.IPv6Gateway, u.TableID)
		if ready4 && ready6 {
			return true
		}
		time.Sleep(150 * time.Millisecond)
	}
	return true
}

func clearPolicyRouting(u *Uplink) {
	if u.Interface == "" || !hasAnyNekoPolicyRoute(u.TableID) {
		return
	}
	helper := policyHelperPath()
	if helper == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	if out, err := exec.CommandContext(ctx, "python3", helper, "clear", "--iface", u.Interface).CombinedOutput(); err != nil {
		log.Printf("[uplinks] clear in-memory policy routing on %s failed: %v (%s)", u.Interface, err, strings.TrimSpace(string(out)))
		return
	}
	log.Printf("[uplinks] cleared in-memory source policy routing on %s (table %d)", u.Interface, u.TableID)
}

func (m *UplinkManager) ScrubSavedPolicyRoutes() {
	helper := policyHelperPath()
	if helper == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "python3", helper, "scrub-saved").CombinedOutput()
	if err != nil {
		log.Printf("[uplinks] scrub-saved error: %v (%s)", err, strings.TrimSpace(string(out)))
		return
	}
	if msg := strings.TrimSpace(string(out)); msg != "" {
		log.Printf("[uplinks] %s", msg)
	}
}

func (m *UplinkManager) ClearAllPolicyRoutes() {
	m.ClearECMP()
	for _, u := range m.Snapshot() {
		clearPolicyRouting(u)
	}
}

func sameLocalLAN(a, b *Uplink) bool {
	if a.IPv4Subnet != "" && a.IPv4Subnet == b.IPv4Subnet {
		return true
	}
	if a.IPv6Prefix != "" && a.IPv6Prefix == b.IPv6Prefix {
		return true
	}
	if a.GatewayMAC != "" && a.GatewayMAC == b.GatewayMAC {
		return true
	}
	return false
}

// selectPolicyRoutingTargets returns the set of interfaces that genuinely need
// in-memory per-uplink source policy tables (only when 2+ independent, enabled,
// non-same-LAN uplinks are eligible to aggregate). Single uplinks and same-LAN
// duplicates never trigger Device.Reapply.
func selectPolicyRoutingTargets(discovered []*Uplink, store *ConfigStore) map[string]bool {
	cfg := store.Get()
	if !cfg.Enabled || len(discovered) < 2 {
		return nil
	}
	nonWifiCandidates := 0
	for _, u := range discovered {
		if u.Kind != KindWiFi && u.Enabled && !u.BudgetExceeded {
			nonWifiCandidates++
		}
	}
	var kept []*Uplink
	for _, u := range discovered {
		if !u.Enabled || u.BudgetExceeded {
			continue
		}
		if u.Kind == KindWiFi && !cfg.IncludeWifi && nonWifiCandidates > 0 {
			continue
		}
		dup := false
		if !store.UplinkPolicy(u.Interface).ForceIndependent {
			for _, prev := range kept {
				if sameLocalLAN(prev, u) {
					dup = true
					break
				}
			}
		}
		if dup {
			continue
		}
		kept = append(kept, u)
	}
	if len(kept) < 2 {
		return nil
	}
	targets := make(map[string]bool, len(kept))
	for _, u := range kept {
		targets[u.Interface] = true
	}
	return targets
}

var (
	batteryCacheMu   sync.Mutex
	batteryCacheVal  bool
	batteryCacheTime time.Time
)

// isOnBattery reports true when the system has a Mains AC power supply whose
// online sysfs attribute is "0". Cached for 15s for ~zero overhead.
func isOnBattery() bool {
	batteryCacheMu.Lock()
	if !batteryCacheTime.IsZero() && time.Since(batteryCacheTime) < 15*time.Second {
		val := batteryCacheVal
		batteryCacheMu.Unlock()
		return val
	}
	batteryCacheMu.Unlock()

	onBat := false
	if entries, err := os.ReadDir("/sys/class/power_supply"); err == nil {
		foundMains := false
		mainsOnline := false
		for _, ent := range entries {
			base := filepath.Join("/sys/class/power_supply", ent.Name())
			if readSysString(filepath.Join(base, "type")) == "Mains" {
				foundMains = true
				if readSysString(filepath.Join(base, "online")) == "1" {
					mainsOnline = true
					break
				}
			}
		}
		if foundMains && !mainsOnline {
			onBat = true
		}
	}

	batteryCacheMu.Lock()
	batteryCacheVal = onBat
	batteryCacheTime = time.Now()
	batteryCacheMu.Unlock()
	return onBat
}

// probeFamilyLight performs a zero-TLS, zero-allocation-overhead TCP connect
// liveness check out localIP when the uplink's public IP is already known.
func probeFamilyLight(ctx context.Context, network, localIP string) (ok bool, latencyMs float64) {
	if localIP == "" {
		return false, 0
	}
	ip := net.ParseIP(localIP)
	if ip == nil {
		return false, 0
	}
	dialer := &net.Dialer{
		Timeout:   3500 * time.Millisecond,
		LocalAddr: &net.TCPAddr{IP: ip},
	}
	var endpoints []string
	if network == "tcp6" {
		endpoints = []string{"[2606:4700:4700::1111]:443", "[2606:4700:4700::1001]:443"}
	} else {
		endpoints = []string{"1.1.1.1:443", "1.0.0.1:443"}
	}
	for _, ep := range endpoints {
		start := time.Now()
		conn, err := dialer.DialContext(ctx, network, ep)
		if err != nil {
			continue
		}
		elapsed := float64(time.Since(start).Microseconds()) / 1000.0
		_ = conn.Close()
		return true, elapsed
	}
	return false, 0
}

func probeFamily(ctx context.Context, network, localIP string) (ok bool, publicIP string, latencyMs float64) {
	if localIP == "" {
		return false, "", 0
	}
	ip := net.ParseIP(localIP)
	if ip == nil {
		return false, "", 0
	}
	dialer := &net.Dialer{
		Timeout:   3500 * time.Millisecond,
		LocalAddr: &net.TCPAddr{IP: ip},
	}
	transport := &http.Transport{
		DialContext: func(dctx context.Context, _, addr string) (net.Conn, error) {
			return dialer.DialContext(dctx, network, addr)
		},
		TLSClientConfig:   &tls.Config{MinVersion: tls.VersionTLS12},
		DisableKeepAlives: true,
	}
	defer transport.CloseIdleConnections()

	client := &http.Client{
		Transport: transport,
		Timeout:   4500 * time.Millisecond,
	}

	var endpoints []string
	if network == "tcp6" {
		endpoints = []string{
			"https://[2606:4700:4700::1111]/cdn-cgi/trace",
			"https://[2606:4700:4700::1001]/cdn-cgi/trace",
		}
	} else {
		endpoints = []string{
			"https://1.1.1.1/cdn-cgi/trace",
			"https://1.0.0.1/cdn-cgi/trace",
		}
	}
	for _, ep := range endpoints {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, ep, nil)
		if err != nil {
			continue
		}
		req.Header.Set("User-Agent", "neko-aggregate/1.0")
		start := time.Now()
		resp, err := client.Do(req)
		if err != nil {
			continue
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		if resp.StatusCode != 200 {
			continue
		}
		elapsed := float64(time.Since(start).Microseconds()) / 1000.0
		text := strings.TrimSpace(string(body))
		if strings.Contains(ep, "cdn-cgi/trace") {
			for _, line := range strings.Split(text, "\n") {
				if strings.HasPrefix(line, "ip=") {
					return true, strings.TrimSpace(strings.TrimPrefix(line, "ip=")), elapsed
				}
			}
			return true, "", elapsed
		}
		if net.ParseIP(text) != nil {
			return true, text, elapsed
		}
	}
	return false, "", 0
}

func (m *UplinkManager) Sync(ctx context.Context, forceProbe bool) error {
	m.syncMu.Lock()
	defer m.syncMu.Unlock()

	conns, err := discoverNMActive()
	if err != nil {
		return err
	}
	def4 := readDefaultRoutes(false)
	def6 := readDefaultRoutes(true)
	neighs := readNeighbors()

	devs := make([]string, 0, len(conns))
	for _, c := range conns {
		devs = append(devs, c.Device)
	}
	tids := assignTableIDs(devs)

	m.mu.RLock()
	prevMap := make(map[string]*Uplink, len(m.uplinks))
	activeTrafficMap := make(map[string]bool, len(m.uplinks))
	for k, v := range m.uplinks {
		cp := *v
		prevMap[k] = &cp
		activeTrafficMap[k] = m.isReceivingTrafficLocked(k)
	}
	m.mu.RUnlock()

	discovered := make([]*Uplink, 0, len(conns))
	for _, c := range conns {
		ip4, subnet4, ip6, prefix6 := readGlobalAddrs(c.Device)
		r4, has4 := def4[c.Device]
		r6, has6 := def6[c.Device]
		if !has4 && !has6 {
			continue
		}
		driver := detectDriver(c.Device)
		label, kind := detectFriendlyLabel(c.Device, c.Type, c.Name, driver)
		metric := 99999
		if has4 && r4.Metric < metric {
			metric = r4.Metric
		}
		if has6 && r6.Metric < metric {
			metric = r6.Metric
		}
		gwMAC := ""
		if has4 {
			gwMAC = neighs[c.Device+"|"+r4.Gateway]
		}
		if gwMAC == "" && has6 {
			gwMAC = neighs[c.Device+"|"+r6.Gateway]
		}

		policy := m.store.UplinkPolicy(c.Device)
		enabled := true
		if policy.Enabled != nil {
			enabled = *policy.Enabled
		}
		dailyBytes := m.store.GetDailyUsage(c.Device)

		u := &Uplink{
			Interface:      c.Device,
			ConnectionName: c.Name,
			ConnectionUUID: c.UUID,
			Label:          label,
			Kind:           kind,
			Driver:         driver,
			TableID:        tids[c.Device],
			Metric:         metric,
			IPv4:           ip4,
			IPv4Subnet:     subnet4,
			IPv4Gateway:    r4.Gateway,
			IPv6:           ip6,
			IPv6Prefix:     prefix6,
			IPv6Gateway:    r6.Gateway,
			GatewayMAC:     gwMAC,
			Enabled:        enabled,
			SpeedLimitMBps: policy.SpeedLimitMBps,
			DailyBudgetGB:  policy.DailyBudgetGB,
			DailyBytes:     dailyBytes,
			BudgetExceeded: policy.DailyBudgetGB > 0 && float64(dailyBytes) >= policy.DailyBudgetGB*1024*1024*1024,
		}
		if prev, ok := prevMap[c.Device]; ok {
			u.SessionBytes = prev.SessionBytes
			u.RxBytesPerSec = prev.RxBytesPerSec
			u.TxBytesPerSec = prev.TxBytesPerSec
			u.EwmaBytesPerSec = prev.EwmaBytesPerSec
			// Keep previous probe results if IPs did not change and not forced
			if !forceProbe && prev.IPv4 == u.IPv4 && prev.IPv6 == u.IPv6 && time.Since(time.UnixMilli(prev.LastProbeAt)) < 50*time.Second {
				u.V4Healthy = prev.V4Healthy
				u.V6Healthy = prev.V6Healthy
				u.V4PublicIP = prev.V4PublicIP
				u.V6PublicIP = prev.V6PublicIP
				u.V4LatencyMs = prev.V4LatencyMs
				u.V6LatencyMs = prev.V6LatencyMs
				u.LastProbeAt = prev.LastProbeAt
			}
		}
		discovered = append(discovered, u)
	}

	// Sort deterministically: Ethernet first, then lowest metric, then interface name
	sort.Slice(discovered, func(i, j int) bool {
		if (discovered[i].Kind == KindEthernet) != (discovered[j].Kind == KindEthernet) {
			return discovered[i].Kind == KindEthernet
		}
		if discovered[i].Metric != discovered[j].Metric {
			return discovered[i].Metric < discovered[j].Metric
		}
		return discovered[i].Interface < discovered[j].Interface
	})

	// Only install pure in-memory policy routing when 2+ truly independent,
	// eligible uplinks are active. Single uplinks and same-LAN duplicates stay
	// on stock table main (and any leftover in-memory policy rules are cleared).
	policyTargets := selectPolicyRoutingTargets(discovered, m.store)
	if len(policyTargets) >= 2 {
		for _, u := range discovered {
			if policyTargets[u.Interface] {
				u.PolicyRouted = ensurePolicyRouting(u)
			} else {
				clearPolicyRouting(u)
				u.PolicyRouted = false
			}
		}
	} else {
		for _, u := range discovered {
			clearPolicyRouting(u)
			u.PolicyRouted = true
		}
	}

	// Probe uplinks in parallel if needed
	probed := make(map[string]bool, len(discovered))
	var wg sync.WaitGroup
	for _, u := range discovered {
		if u.LastProbeAt != 0 && !forceProbe {
			continue
		}
		probed[u.Interface] = true
		wg.Add(1)
		go func(up *Uplink) {
			defer wg.Done()
			pctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			var pwg sync.WaitGroup
			if up.IPv4 != "" && up.IPv4Gateway != "" {
				pwg.Add(1)
				go func() {
					defer pwg.Done()
					up.V4Healthy, up.V4PublicIP, up.V4LatencyMs = probeFamily(pctx, "tcp4", up.IPv4)
				}()
			}
			if up.IPv6 != "" && up.IPv6Gateway != "" {
				pwg.Add(1)
				go func() {
					defer pwg.Done()
					up.V6Healthy, up.V6PublicIP, up.V6LatencyMs = probeFamily(pctx, "tcp6", up.IPv6)
				}()
			}
			pwg.Wait()
			up.LastProbeAt = nowMillis()
		}(u)
	}
	wg.Wait()

	// Apply cellular-resilient hysteresis: don't immediately evict an already-healthy
	// uplink with unchanged IP/gateway on a single transient probe miss under load.
	m.mu.Lock()
	if m.probeFails == nil {
		m.probeFails = map[string]int{}
	}
	present := make(map[string]bool, len(discovered))
	for _, u := range discovered {
		present[u.Interface] = true
		if !probed[u.Interface] {
			continue
		}
		prev := prevMap[u.Interface]
		activeTraffic := activeTrafficMap[u.Interface]

		if u.IPv4 != "" && u.IPv4Gateway != "" {
			k4 := u.Interface + "|v4"
			sameV4 := prev != nil && prev.IPv4 == u.IPv4 && prev.IPv4Gateway == u.IPv4Gateway
			if u.V4Healthy {
				m.probeFails[k4] = 0
			} else if prev != nil && prev.V4Healthy && sameV4 {
				m.probeFails[k4]++
				fails := m.probeFails[k4]
				if shouldPreserveHealthyFamily(true, true, activeTraffic, fails) {
					u.V4Healthy = true
					u.V4PublicIP = prev.V4PublicIP
					u.V4LatencyMs = prev.V4LatencyMs
					log.Printf("[uplinks] transient v4 probe miss on %s (strike %d; keeping healthy)", u.Interface, fails)
				}
			} else {
				m.probeFails[k4] = 0
			}
		}
		if u.IPv6 != "" && u.IPv6Gateway != "" {
			k6 := u.Interface + "|v6"
			sameV6 := prev != nil && prev.IPv6 == u.IPv6 && prev.IPv6Gateway == u.IPv6Gateway
			if u.V6Healthy {
				m.probeFails[k6] = 0
			} else if prev != nil && prev.V6Healthy && sameV6 {
				m.probeFails[k6]++
				fails := m.probeFails[k6]
				if shouldPreserveHealthyFamily(true, true, activeTraffic, fails) {
					u.V6Healthy = true
					u.V6PublicIP = prev.V6PublicIP
					u.V6LatencyMs = prev.V6LatencyMs
					log.Printf("[uplinks] transient v6 probe miss on %s (strike %d; keeping healthy)", u.Interface, fails)
				}
			} else {
				m.probeFails[k6] = 0
			}
		}
	}
	for k := range m.probeFails {
		iface := strings.SplitN(k, "|", 2)[0]
		if !present[iface] {
			delete(m.probeFails, k)
		}
	}
	m.mu.Unlock()

	// Deduplicate uplinks that share the exact same upstream WAN/LAN router
	deduplicateUplinks(discovered, m.store)

	// Decide active eligibility
	cfg := m.store.Get()
	// Count non-Wi-Fi healthy independent uplinks so if Wi-Fi is the ONLY link
	// on the device, turning off IncludeWifi still leaves Wi-Fi usable as fallback.
	nonWifiHealthy := 0
	for _, u := range discovered {
		if u.Kind != KindWiFi && u.Healthy() && u.Enabled && u.DuplicateOf == "" && !u.BudgetExceeded {
			nonWifiHealthy++
		}
	}
	for _, u := range discovered {
		switch {
		case !u.Healthy():
			u.Active = false
			u.StatusReason = "No internet reachability"
		case !u.Enabled:
			u.Active = false
			u.StatusReason = "Disabled by user"
		case u.DuplicateOf != "":
			u.Active = false
			u.StatusReason = "Same network as " + u.DuplicateOf
		case u.Kind == KindWiFi && !cfg.IncludeWifi && nonWifiHealthy > 0:
			u.Active = false
			u.StatusReason = "Wi-Fi excluded from mix"
		case u.BudgetExceeded:
			u.Active = false
			u.StatusReason = "Daily data budget reached"
		case !cfg.Enabled:
			u.Active = false
			u.StatusReason = "Aggregation paused"
		default:
			u.Active = true
			u.StatusReason = ""
		}
	}

	changed := uplinksChanged(prevMap, discovered)

	m.mu.Lock()
	m.uplinks = make(map[string]*Uplink, len(discovered))
	for _, u := range discovered {
		if curSess, ok := m.sessionUse[u.Interface]; ok {
			u.SessionBytes = curSess
		}
		if curEwma, ok := m.ewma[u.Interface]; ok {
			u.EwmaBytesPerSec = curEwma
		}
		m.uplinks[u.Interface] = u
	}
	m.ordered = discovered
	m.mu.Unlock()

	m.SyncECMP(discovered)

	if changed || forceProbe {
		m.notifyListeners()
	}
	return nil
}

func deduplicateUplinks(uplinks []*Uplink, store *ConfigStore) {
	for i := 0; i < len(uplinks); i++ {
		u := uplinks[i]
		u.DuplicateOf = ""
		if !u.Healthy() {
			continue
		}
		if store.UplinkPolicy(u.Interface).ForceIndependent {
			continue
		}
		for j := 0; j < i; j++ {
			prev := uplinks[j]
			if !prev.Healthy() || prev.DuplicateOf != "" {
				continue
			}
			if sameUpstreamWAN(prev, u) {
				u.DuplicateOf = prev.Interface
				break
			}
		}
	}
}

func sameUpstreamWAN(a, b *Uplink) bool {
	// Same local IPv4 subnet or same IPv6 /64 prefix or same gateway MAC => same router
	if a.IPv4Subnet != "" && a.IPv4Subnet == b.IPv4Subnet {
		return true
	}
	if a.IPv6Prefix != "" && a.IPv6Prefix == b.IPv6Prefix {
		return true
	}
	if a.GatewayMAC != "" && a.GatewayMAC == b.GatewayMAC {
		return true
	}
	// Same public IPv4 on non-cellular links (e.g. Ethernet + Wi-Fi on same ISP router)
	// Two separate USB-tethered phones on the same mobile carrier may share a CGNAT IPv4
	// while still having two independent cellular modems, so only dedup USB tethers if
	// they ALSO share the same IPv6 prefix or gateway MAC (already checked above).
	if a.V4Healthy && b.V4Healthy && a.V4PublicIP != "" && a.V4PublicIP == b.V4PublicIP {
		if a.Kind == KindUSBTether && b.Kind == KindUSBTether {
			return false
		}
		if a.V6Healthy && b.V6Healthy && a.IPv6Prefix != "" && b.IPv6Prefix != "" && a.IPv6Prefix != b.IPv6Prefix {
			return false
		}
		return true
	}
	return false
}

func uplinksChanged(prev map[string]*Uplink, next []*Uplink) bool {
	if len(prev) != len(next) {
		return true
	}
	for _, u := range next {
		p, ok := prev[u.Interface]
		if !ok {
			return true
		}
		if p.Active != u.Active || p.Enabled != u.Enabled || p.V4Healthy != u.V4Healthy ||
			p.V6Healthy != u.V6Healthy || p.IPv4 != u.IPv4 || p.IPv6 != u.IPv6 ||
			p.DuplicateOf != u.DuplicateOf || p.BudgetExceeded != u.BudgetExceeded {
			return true
		}
	}
	return false
}

// LightweightHealthCheck verifies reachability of currently known uplinks using
// zero subprocess forks (no nmcli/ip spawns) on periodic ticks and lightweight TCP
// dials when public IPs are already cached. Falls back to full Sync() only if an
// interface IP changed, a reactive check sees missing policy routes, or reachability
// flips after hysteresis.
func (m *UplinkManager) LightweightHealthCheck(ctx context.Context, reactive bool) {
	snap := m.Snapshot()
	if len(snap) == 0 {
		return
	}

	m.SampleRates()

	for _, u := range snap {
		cur4, _, cur6, _ := readGlobalAddrs(u.Interface)
		if cur4 != u.IPv4 || cur6 != u.IPv6 {
			_ = m.Sync(ctx, true)
			return
		}
		if reactive && len(snap) >= 2 && u.Active && u.PolicyRouted {
			if (u.V4Healthy && u.IPv4 != "" && u.IPv4Gateway != "" && !hasKernelPolicyRoute(false, u.Interface, u.IPv4, u.IPv4Gateway, u.TableID)) ||
				(u.V6Healthy && u.IPv6 != "" && u.IPv6Gateway != "" && !hasKernelPolicyRoute(true, u.Interface, u.IPv6Prefix, u.IPv6Gateway, u.TableID)) {
				_ = m.Sync(ctx, true)
				return
			}
		}
	}

	type result struct {
		iface   string
		v4OK    bool
		v4Lat   float64
		v6OK    bool
		v6Lat   float64
		v4Check bool
		v6Check bool
	}
	results := make([]result, len(snap))
	var wg sync.WaitGroup
	for i, u := range snap {
		wg.Add(1)
		go func(idx int, up *Uplink) {
			defer wg.Done()
			pctx, cancel := context.WithTimeout(ctx, 8*time.Second)
			defer cancel()
			res := result{iface: up.Interface, v4OK: up.V4Healthy, v4Lat: up.V4LatencyMs, v6OK: up.V6Healthy, v6Lat: up.V6LatencyMs}
			var pwg sync.WaitGroup
			if up.IPv4 != "" && up.IPv4Gateway != "" {
				res.v4Check = true
				pwg.Add(1)
				go func() {
					defer pwg.Done()
					res.v4OK, res.v4Lat = probeFamilyLight(pctx, "tcp4", up.IPv4)
				}()
			}
			if up.IPv6 != "" && up.IPv6Gateway != "" {
				res.v6Check = true
				pwg.Add(1)
				go func() {
					defer pwg.Done()
					res.v6OK, res.v6Lat = probeFamilyLight(pctx, "tcp6", up.IPv6)
				}()
			}
			pwg.Wait()
			results[idx] = res
		}(i, u)
	}
	wg.Wait()

	type retryTarget struct {
		iface   string
		network string
		localIP string
	}
	var retryList []retryTarget

	needFullSync := false
	nowMs := nowMillis()
	m.mu.Lock()
	if m.probeFails == nil {
		m.probeFails = map[string]int{}
	}
	for _, r := range results {
		u, ok := m.uplinks[r.iface]
		if !ok {
			continue
		}
		activeTraffic := m.isReceivingTrafficLocked(r.iface)

		if r.v4Check {
			k4 := r.iface + "|v4"
			if r.v4OK {
				m.probeFails[k4] = 0
				if !u.V4Healthy {
					needFullSync = true
				} else if r.v4Lat > 0 {
					u.V4LatencyMs = r.v4Lat
				}
			} else if u.V4Healthy {
				m.probeFails[k4]++
				fails := m.probeFails[k4]
				if !shouldPreserveHealthyFamily(true, true, activeTraffic, fails) {
					needFullSync = true
				} else if !activeTraffic && fails == 1 && u.IPv4 != "" {
					retryList = append(retryList, retryTarget{iface: r.iface, network: "tcp4", localIP: u.IPv4})
				}
			}
		}

		if r.v6Check {
			k6 := r.iface + "|v6"
			if r.v6OK {
				m.probeFails[k6] = 0
				if !u.V6Healthy {
					needFullSync = true
				} else if r.v6Lat > 0 {
					u.V6LatencyMs = r.v6Lat
				}
			} else if u.V6Healthy {
				m.probeFails[k6]++
				fails := m.probeFails[k6]
				if !shouldPreserveHealthyFamily(true, true, activeTraffic, fails) {
					needFullSync = true
				} else if !activeTraffic && fails == 1 && u.IPv6 != "" {
					retryList = append(retryList, retryTarget{iface: r.iface, network: "tcp6", localIP: u.IPv6})
				}
			}
		}
		u.LastProbeAt = nowMs
	}
	m.mu.Unlock()

	if len(retryList) > 0 && !needFullSync {
		select {
		case <-ctx.Done():
			return
		case <-time.After(1500 * time.Millisecond):
		}
		var rwg sync.WaitGroup
		retryOK := make([]bool, len(retryList))
		retryLat := make([]float64, len(retryList))
		for i, rt := range retryList {
			rwg.Add(1)
			go func(idx int, tgt retryTarget) {
				defer rwg.Done()
				rctx, cancel := context.WithTimeout(ctx, 6*time.Second)
				defer cancel()
				retryOK[idx], retryLat[idx] = probeFamilyLight(rctx, tgt.network, tgt.localIP)
			}(i, rt)
		}
		rwg.Wait()

		m.mu.Lock()
		for i, rt := range retryList {
			fam := "v4"
			if rt.network == "tcp6" {
				fam = "v6"
			}
			key := rt.iface + "|" + fam
			if retryOK[i] {
				m.probeFails[key] = 0
				if u, ok := m.uplinks[rt.iface]; ok && retryLat[i] > 0 {
					if fam == "v6" {
						u.V6LatencyMs = retryLat[i]
					} else {
						u.V4LatencyMs = retryLat[i]
					}
				}
			} else {
				m.probeFails[key]++
				needFullSync = true
			}
		}
		m.mu.Unlock()
	}

	if needFullSync {
		_ = m.Sync(ctx, true)
	}
}

// WatchNM runs an event-driven `nmcli monitor` loop (0% idle CPU) and re-syncs
// uplinks whenever NetworkManager reports interface state or IP changes.
func (m *UplinkManager) WatchNM(ctx context.Context) {
	trigger := make(chan struct{}, 1)
	go func() {
		var debounce *time.Timer
		var debounceCh <-chan time.Time
		for {
			select {
			case <-ctx.Done():
				return
			case <-trigger:
				if debounce == nil {
					debounce = time.NewTimer(600 * time.Millisecond)
					debounceCh = debounce.C
				} else {
					debounce.Reset(600 * time.Millisecond)
				}
			case <-debounceCh:
				debounce = nil
				debounceCh = nil
				if err := m.Sync(ctx, true); err != nil {
					log.Printf("[uplinks] sync error: %v", err)
				}
			}
		}
	}()

	// Adaptive, battery-aware, zero-fork background health monitor:
	// - Single healthy uplink: sleeps quietly (nmcli monitor handles link events at 0% CPU)
	// - Multi-link on AC: lightweight TCP check every 60s (45s while traffic flows)
	// - Multi-link on Battery: lightweight TCP check every 180s (60s while traffic flows)
	// - Reactive dial failure: immediate zero-fork health check via TriggerHealthCheck()
	go func() {
		nextInterval := func() time.Duration {
			snap := m.Snapshot()
			hasActiveTraffic := false
			hasUnhealthyFamily := false
			for _, u := range snap {
				if u.RxBytesPerSec > 4096 || u.TxBytesPerSec > 4096 {
					hasActiveTraffic = true
				}
				if (u.IPv4 != "" && u.IPv4Gateway != "" && !u.V4Healthy) ||
					(u.IPv6 != "" && u.IPv6Gateway != "" && !u.V6Healthy) {
					hasUnhealthyFamily = true
				}
			}
			onBat := isOnBattery()
			if len(snap) < 2 {
				if hasUnhealthyFamily {
					if onBat {
						return 60 * time.Second
					}
					return 30 * time.Second
				}
				return 180 * time.Second
			}
			if onBat {
				if hasActiveTraffic {
					return 60 * time.Second
				}
				return 180 * time.Second
			}
			if hasActiveTraffic {
				return 45 * time.Second
			}
			return 60 * time.Second
		}

		timer := time.NewTimer(nextInterval())
		defer timer.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-m.healthCheckCh:
				m.LightweightHealthCheck(ctx, true)
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				timer.Reset(nextInterval())
			case <-timer.C:
				snap := m.Snapshot()
				needCheck := len(snap) >= 2
				if !needCheck {
					for _, u := range snap {
						cur4, _, cur6, _ := readGlobalAddrs(u.Interface)
						if cur4 != u.IPv4 || cur6 != u.IPv6 ||
							(u.IPv4 != "" && u.IPv4Gateway != "" && !u.V4Healthy) ||
							(u.IPv6 != "" && u.IPv6Gateway != "" && !u.V6Healthy) {
							needCheck = true
							break
						}
					}
				}
				if needCheck {
					m.LightweightHealthCheck(ctx, false)
				}
				timer.Reset(nextInterval())
			}
		}
	}()

	for {
		if ctx.Err() != nil {
			return
		}
		cmd := exec.CommandContext(ctx, "nmcli", "monitor")
		cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGTERM}
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			time.Sleep(2 * time.Second)
			continue
		}
		if err := cmd.Start(); err != nil {
			time.Sleep(2 * time.Second)
			continue
		}
		scanner := bufio.NewScanner(stdout)
		for scanner.Scan() {
			line := scanner.Text()
			if strings.Contains(line, ": connected") ||
				strings.Contains(line, ": disconnected") ||
				strings.Contains(line, ": unavailable") ||
				strings.Contains(line, "using connection") ||
				strings.Contains(line, "primary connection") ||
				strings.Contains(line, "Connectivity is now") ||
				strings.Contains(line, "NetworkManager is running") {
				select {
				case trigger <- struct{}{}:
				default:
				}
			}
		}
		_ = cmd.Wait()
		if ctx.Err() != nil {
			return
		}
		time.Sleep(2 * time.Second)
		select {
		case trigger <- struct{}{}:
		default:
		}
	}
}
