package main

import (
	"context"
	"log"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

type Daemon struct {
	store     *ConfigStore
	limiters  *LimiterRegistry
	uplinks   *UplinkManager
	dialer    *MultiDialer
	downloads *DownloadManager
	proxy     *ProxyServer
	speedtest *SpeedtestRunner
	api       *APIServer

	pubMu         sync.Mutex
	sysProxyMu    sync.Mutex
	sysProxyOn    bool
	sysProxyInited bool
}

func NewDaemon() *Daemon {
	d := &Daemon{
		store:    NewConfigStore(),
		limiters: NewLimiterRegistry(),
	}
	d.uplinks = NewUplinkManager(d.store, d.PublishState)
	d.dialer = NewMultiDialer(d.uplinks, d.limiters)
	d.downloads = NewDownloadManager(d.uplinks, d.dialer, d.store, d.limiters, d.PublishState)
	d.proxy = NewProxyServer(d.uplinks, d.dialer, d.store, d.limiters)
	d.speedtest = NewSpeedtestRunner(d.uplinks, d.dialer)
	d.api = NewAPIServer(d)
	return d
}

func (d *Daemon) BuildStatus() StatusSnapshot {
	cfg := d.store.Get()
	ups := d.uplinks.Snapshot()
	dls := d.downloads.Snapshots()
	activeCount := 0
	var combinedRx, combinedTx float64
	for _, u := range ups {
		if u.Active && u.Healthy() && !u.BudgetExceeded {
			activeCount++
		}
		if u.Active || u.Healthy() {
			combinedRx += u.RxBytesPerSec
			combinedTx += u.TxBytesPerSec
		}
	}
	return StatusSnapshot{
		UpdatedAt:         nowMillis(),
		Enabled:           cfg.Enabled,
		IncludeWifi:       cfg.IncludeWifi,
		AutoIntercept:     cfg.AutoIntercept,
		MinInterceptBytes: cfg.MinInterceptBytes,
		ActiveUplinkCount: activeCount,
		TotalUplinkCount:  len(ups),
		Aggregating:       cfg.Enabled && activeCount >= 2,
		CombinedRxRate:    combinedRx,
		CombinedTxRate:    combinedTx,
		APIAddr:           cfg.APIAddr,
		HTTPProxyAddr:     cfg.HTTPProxyAddr,
		AutoProxyAddr:     cfg.AutoProxyAddr,
		SOCKSStripedAddr:  cfg.SOCKSStripedAddr,
		SOCKSStickyAddr:   cfg.SOCKSStickyAddr,
		Uplinks:           ups,
		Downloads:         dls,
		LastSpeedtest:     d.speedtest.Last(),
	}
}

func resolveBashEnvPath() string {
	if envPath := os.Getenv("NEKO_BASH_ENV"); envPath != "" && exists(envPath) {
		return envPath
	}
	if exe, err := os.Executable(); err == nil {
		if resolved, err := filepath.EvalSymlinks(exe); err == nil {
			exe = resolved
		}
		cand := filepath.Join(filepath.Dir(exe), "neko-bash-env")
		if exists(cand) {
			return cand
		}
	}
	if home, err := os.UserHomeDir(); err == nil {
		for _, cand := range []string{
			filepath.Join(home, ".local", "bin", "neko-bash-env"),
			filepath.Join(home, ".local", "share", "multi-wan-aggregator", "bin", "neko-bash-env"),
			filepath.Join(home, "neko-shell", "bin", "neko-bash-env"),
		} {
			if exists(cand) {
				return cand
			}
		}
	}
	return ""
}

func (d *Daemon) syncSystemProxy(enable bool) {
	cfg := d.store.Get()
	want := enable && cfg.SyncSystemProxy && cfg.AutoProxyAddr != ""

	d.sysProxyMu.Lock()
	if d.sysProxyInited && d.sysProxyOn == want {
		d.sysProxyMu.Unlock()
		return
	}
	d.sysProxyInited = true
	d.sysProxyOn = want
	d.sysProxyMu.Unlock()

	proxyVars := []string{
		"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY",
		"http_proxy", "https_proxy", "all_proxy",
		"NO_PROXY", "no_proxy",
	}

	if !want {
		if _, err := exec.LookPath("gsettings"); err == nil {
			_ = exec.Command("gsettings", "set", "org.gnome.system.proxy", "mode", "none").Run()
		}
		if _, err := exec.LookPath("systemctl"); err == nil {
			args := append([]string{"--user", "unset-environment"}, proxyVars...)
			_ = exec.Command("systemctl", args...).Run()
		}
		log.Printf("[sysproxy] desktop & user session proxy set to direct (mode=none)")
		return
	}

	host, port, err := net.SplitHostPort(cfg.AutoProxyAddr)
	if err != nil || host == "" || port == "" {
		return
	}
	autoURL := "http://" + net.JoinHostPort(host, port)
	socksURL := ""
	if cfg.SOCKSStickyAddr != "" {
		socksURL = "socks5h://" + cfg.SOCKSStickyAddr
	} else if cfg.SOCKSStripedAddr != "" {
		socksURL = "socks5h://" + cfg.SOCKSStripedAddr
	}
	noProxy := "localhost,127.0.0.1,::1,192.168.0.0/16,10.0.0.0/8,172.16.0.0/12,100.64.0.0/10,.local"
	bashEnv := resolveBashEnvPath()
	d.store.WriteRuntimeEnv(autoURL, socksURL, noProxy, bashEnv)

	if _, err := exec.LookPath("gsettings"); err == nil {
		ignoreHosts := "['localhost', '127.0.0.0/8', '::1', '192.168.0.0/16', '10.0.0.0/8', '172.16.0.0/12', '100.64.0.0/10', '*.local']"
		cmds := [][]string{
			{"gsettings", "set", "org.gnome.system.proxy", "ignore-hosts", ignoreHosts},
			{"gsettings", "set", "org.gnome.system.proxy", "use-same-proxy", "false"},
			{"gsettings", "set", "org.gnome.system.proxy.http", "host", host},
			{"gsettings", "set", "org.gnome.system.proxy.http", "port", port},
			{"gsettings", "set", "org.gnome.system.proxy.https", "host", host},
			{"gsettings", "set", "org.gnome.system.proxy.https", "port", port},
			{"gsettings", "set", "org.gnome.system.proxy.socks", "host", ""},
			{"gsettings", "set", "org.gnome.system.proxy.socks", "port", "0"},
			{"gsettings", "set", "org.gnome.system.proxy", "mode", "manual"},
		}
		for _, c := range cmds {
			_ = exec.Command(c[0], c[1:]...).Run()
		}
	}

	kv := []string{
		"HTTP_PROXY=" + autoURL,
		"HTTPS_PROXY=" + autoURL,
		"http_proxy=" + autoURL,
		"https_proxy=" + autoURL,
		"NO_PROXY=" + noProxy,
		"no_proxy=" + noProxy,
	}
	if bashEnv != "" {
		kv = append(kv, "BASH_ENV="+bashEnv)
	}
	if socksURL != "" {
		kv = append(kv, "ALL_PROXY="+socksURL, "all_proxy="+socksURL)
	}
	if _, err := exec.LookPath("systemctl"); err == nil {
		_ = exec.Command("systemctl", append([]string{"--user", "set-environment"}, kv...)...).Run()
	}
	if _, err := exec.LookPath("dbus-update-activation-environment"); err == nil {
		_ = exec.Command("dbus-update-activation-environment", append([]string{"--systemd"}, kv...)...).Run()
	}
	log.Printf("[sysproxy] desktop & user session proxy enabled -> %s:%s (auto CDN-striped / browsing-sticky)", host, port)
}

func (d *Daemon) PublishState() {
	d.pubMu.Lock()
	snap := d.BuildStatus()
	d.store.WriteRuntimeState(snap)
	d.pubMu.Unlock()
	go d.syncSystemProxy(d.store.Get().Enabled)
}

func (d *Daemon) Run(ctx context.Context) error {
	log.SetFlags(log.LstdFlags | log.Lmsgprefix)
	log.SetPrefix("neko-aggregated: ")

	if err := d.proxy.Start(ctx); err != nil {
		return err
	}
	if err := d.api.Start(ctx); err != nil {
		return err
	}
	d.store.WritePID()

	// Ensure no stale neko-aggregate policy routes remain persisted in saved NM profiles
	d.uplinks.ScrubSavedPolicyRoutes()

	// Initial discovery + policy routing + dual-stack health probe
	if err := d.uplinks.Sync(ctx, true); err != nil {
		log.Printf("initial uplink sync error: %v", err)
	}
	d.uplinks.SampleRates()
	d.PublishState()

	// Event-driven NetworkManager watcher
	go d.uplinks.WatchNM(ctx)

	// Adaptive state publisher: samples every 1s ONLY when downloads, proxy traffic,
	// or UI panel are active; sleeps cleanly at 0% CPU when completely idle.
	go func() {
		ticker := time.NewTicker(1 * time.Second)
		flushTicker := time.NewTicker(15 * time.Second)
		defer ticker.Stop()
		defer flushTicker.Stop()
		idleTicks := 0
		for {
			select {
			case <-ctx.Done():
				d.store.FlushUsage()
				return
			case <-flushTicker.C:
				d.store.FlushUsage()
			case <-ticker.C:
				busy := d.downloads.HasActive() || d.proxy.HasActive() || d.api.UIActive()
				if busy {
					idleTicks = 0
					d.uplinks.SampleRates()
					d.PublishState()
				} else {
					idleTicks++
					// Keep timestamp fresh every 10s when idle so panel FileView never treats it as stale
					if idleTicks%10 == 0 {
						d.uplinks.SampleRates()
						d.PublishState()
					}
				}
			}
		}
	}()

	cfg := d.store.Get()
	log.Printf("ready — API=%s HTTP=%s SOCKS5=%s/%s", cfg.APIAddr, cfg.HTTPProxyAddr, cfg.SOCKSStripedAddr, cfg.SOCKSStickyAddr)

	<-ctx.Done()
	d.syncSystemProxy(false)
	d.uplinks.ClearAllPolicyRoutes()
	d.proxy.Close()
	d.store.FlushUsage()
	d.store.RemoveRuntimeState()
	return nil
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	d := NewDaemon()
	if err := d.Run(ctx); err != nil {
		log.Fatalf("fatal: %v", err)
	}
}
