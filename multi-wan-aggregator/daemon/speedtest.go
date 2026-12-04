package main

import (
	"context"
	"crypto/tls"
	"errors"
	"log"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"
)

type SpeedtestRunner struct {
	mgr    *UplinkManager
	dialer *MultiDialer

	mu      sync.Mutex
	running bool
	last    *SpeedtestResult
}

func NewSpeedtestRunner(mgr *UplinkManager, dialer *MultiDialer) *SpeedtestRunner {
	return &SpeedtestRunner{
		mgr:    mgr,
		dialer: dialer,
	}
}

func (s *SpeedtestRunner) Last() *SpeedtestResult {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.last == nil {
		return nil
	}
	cp := *s.last
	return &cp
}

func (s *SpeedtestRunner) Run(ctx context.Context) (*SpeedtestResult, error) {
	s.mu.Lock()
	if s.running {
		s.mu.Unlock()
		return nil, errors.New("speedtest already running")
	}
	s.running = true
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.running = false
		s.mu.Unlock()
	}()

	// Refresh uplinks so we benchmark live healthy links
	_ = s.mgr.Sync(ctx, true)
	uplinks := s.mgr.ActiveUplinks()
	if len(uplinks) == 0 {
		return nil, errors.New("no active healthy uplinks available")
	}

	res := &SpeedtestResult{
		StartedAt: nowMillis(),
	}

	// Pre-warm DNS for test hosts so DNS resolution doesn't eat into burst timers
	_, _, _ = s.dialer.resolveHost(ctx, "speed.cloudflare.com")
	_, _, _ = s.dialer.resolveHost(ctx, "geo.mirror.pkgbuild.com")

	// 1. Benchmark each uplink individually (5s burst, 4 parallel streams)
	var sumSingle float64
	for _, u := range uplinks {
		lr := s.benchSingleUplink(ctx, u, 5*time.Second, 4)
		res.PerUplink = append(res.PerUplink, lr)
		sumSingle += lr.Mbps
		if lr.Mbps > 0 {
			s.mgr.RecordThroughput(u.Interface, lr.Mbps*1000*1000/8)
		}
	}
	res.SumSingleMbps = sumSingle

	// 2. Benchmark ALL uplinks simultaneously (6s combined burst)
	if len(uplinks) >= 2 {
		bctx, cancel := context.WithTimeout(ctx, 6*time.Second)
		var totalBytes atomic.Int64
		var wg sync.WaitGroup
		start := time.Now()
		for _, u := range uplinks {
			wg.Add(1)
			go func(up *Uplink) {
				defer wg.Done()
				n := s.pullBurst(bctx, up, 4)
				totalBytes.Add(n)
			}(u)
		}
		wg.Wait()
		cancel()
		elapsed := time.Since(start).Seconds()
		bytes := totalBytes.Load()
		mbps := 0.0
		if elapsed > 0.1 {
			mbps = float64(bytes) * 8 / (elapsed * 1_000_000)
		}
		res.CombinedBytes = bytes
		res.CombinedSeconds = elapsed
		res.CombinedMbps = mbps
		if sumSingle > 0 {
			res.EfficiencyPct = (mbps / sumSingle) * 100
		}
	} else if len(res.PerUplink) == 1 {
		res.CombinedMbps = res.PerUplink[0].Mbps
		res.CombinedBytes = res.PerUplink[0].Bytes
		res.CombinedSeconds = res.PerUplink[0].Seconds
		res.EfficiencyPct = 100
	}

	res.FinishedAt = nowMillis()
	s.mu.Lock()
	s.last = res
	s.mu.Unlock()
	return res, nil
}

func (s *SpeedtestRunner) benchSingleUplink(ctx context.Context, u *Uplink, dur time.Duration, streams int) SpeedtestLinkResult {
	bctx, cancel := context.WithTimeout(ctx, dur)
	defer cancel()
	start := time.Now()
	bytes := s.pullBurst(bctx, u, streams)
	elapsed := time.Since(start).Seconds()
	mbps := 0.0
	if elapsed > 0.1 {
		mbps = float64(bytes) * 8 / (elapsed * 1_000_000)
	}
	lr := SpeedtestLinkResult{
		Interface: u.Interface,
		Label:     u.Label,
		Family:    u.FamilyBadge(),
		Mbps:      mbps,
		Bytes:     bytes,
		Seconds:   elapsed,
	}
	if bytes == 0 {
		lr.Error = "no data received"
	}
	return lr
}

func (s *SpeedtestRunner) pullBurst(ctx context.Context, u *Uplink, streams int) int64 {
	tr := &http.Transport{
		DialContext: func(dctx context.Context, _, addr string) (net.Conn, error) {
			return s.dialer.DialUplink(dctx, u, addr)
		},
		TLSClientConfig:     &tls.Config{MinVersion: tls.VersionTLS12},
		TLSNextProto:        map[string]func(string, *tls.Conn) http.RoundTripper{},
		MaxIdleConnsPerHost: streams * 2,
		DisableCompression:  true,
	}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr}

	testURLs := []string{
		"https://speed.cloudflare.com/__down?bytes=25000000",
		"https://geo.mirror.pkgbuild.com/iso/latest/archlinux-bootstrap-x86_64.tar.zst",
	}
	var total atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < streams; i++ {
		wg.Add(1)
		go func(slot int) {
			defer wg.Done()
			buf := make([]byte, 64*1024)
			urlIdx := 0
			for ctx.Err() == nil {
				req, err := http.NewRequestWithContext(ctx, http.MethodGet, testURLs[urlIdx%len(testURLs)], nil)
				if err != nil {
					return
				}
				req.Header.Set("User-Agent", "Mozilla/5.0 (X11; Linux x86_64) neko-aggregate/1.0")
				resp, err := client.Do(req)
				if err != nil {
					if ctx.Err() == nil {
						log.Printf("[speedtest] %s slot %d dial/req error (%s): %v", u.Interface, slot, testURLs[urlIdx%len(testURLs)], err)
						urlIdx++
						time.Sleep(150 * time.Millisecond)
						continue
					}
					return
				}
				if resp.StatusCode < 200 || resp.StatusCode >= 300 {
					_ = resp.Body.Close()
					log.Printf("[speedtest] %s slot %d HTTP %d from %s", u.Interface, slot, resp.StatusCode, testURLs[urlIdx%len(testURLs)])
					urlIdx++
					time.Sleep(150 * time.Millisecond)
					continue
				}
				for {
					n, rerr := resp.Body.Read(buf)
					if n > 0 {
						total.Add(int64(n))
					}
					if rerr != nil {
						break
					}
				}
				_ = resp.Body.Close()
			}
		}(i)
	}
	wg.Wait()
	return total.Load()
}
