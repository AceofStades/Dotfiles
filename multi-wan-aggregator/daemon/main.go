package main

import (
	"context"
	"log"
	"net"
	"os"
	"os/exec"
	"os/signal"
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

func (d *Daemon) syncSystemProxy(aggregating bool) {
	cfg := d.store.Get()
	want := aggregating && cfg.SyncSystemProxy && cfg.AutoProxyAddr != ""

	d.sysProxyMu.Lock()
	if d.sysProxyInited && d.sysProxyOn == want {
		d.sysProxyMu.Unlock()
		return
	}
	d.sysProxyInited = true
	d.sysProxyOn = want
	d.sysProxyMu.Unlock()

	if _, err := exec.LookPath("gsettings"); err != nil {
		return
	}
	if !want {
		_ = exec.Command("gsettings", "set", "org.gnome.system.proxy", "mode", "none").Run()
		log.Printf("[sysproxy] desktop system proxy set to direct (mode=none)")
		return
	}
	host, port, err := net.SplitHostPort(cfg.AutoProxyAddr)
	if err != nil || host == "" || port == "" {
		return
	}
	ignoreHosts := "['localhost', '127.0.0.0/8', '::1', '192.168.0.0/16', '10.0.0.0/8', '172.16.0.0/12', '*.local']"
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
	log.Printf("[sysproxy] desktop system proxy enabled -> %s:%s (auto CDN-striped / browsing-sticky)", host, port)
}

func (d *Daemon) PublishState() {
	d.pubMu.Lock()
	snap := d.BuildStatus()
	d.store.WriteRuntimeState(snap)
	d.pubMu.Unlock()
	go d.syncSystemProxy(snap.Aggregating)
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
