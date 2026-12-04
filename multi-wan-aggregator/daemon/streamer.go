package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type httpStatusErr struct {
	code int
}

func (e *httpStatusErr) Error() string {
	return fmt.Sprintf("upstream HTTP %d", e.code)
}

// StreamMultiLink fetches targetURL and writes the response body to w.
// Whenever 2+ active uplinks can reach the target and the server supports
// HTTP Range requests with Content-Length >= 2 MiB, it transparently splits
// the download into ordered parallel chunks across every active uplink using
// a bounded in-memory sliding window (with live hot-plug & head-of-line racing).
func StreamMultiLink(
	ctx context.Context,
	w http.ResponseWriter,
	targetURL string,
	reqHeaders map[string]string,
	mgr *UplinkManager,
	dialer *MultiDialer,
	store *ConfigStore,
	limiters *LimiterRegistry,
) error {
	parsedOrig, err := url.Parse(targetURL)
	if err != nil || (parsedOrig.Scheme != "http" && parsedOrig.Scheme != "https") {
		http.Error(w, "invalid http(s) url", http.StatusBadRequest)
		return errors.New("invalid url")
	}
	origHost := parsedOrig.Hostname()

	makeTransport := func(u *Uplink, multiTCP bool) *http.Transport {
		tr := &http.Transport{
			DialContext: func(dctx context.Context, _, addr string) (net.Conn, error) {
				if u == nil {
					nd := &net.Dialer{Timeout: 8 * time.Second, KeepAlive: 30 * time.Second}
					return nd.DialContext(dctx, "tcp", addr)
				}
				return dialer.DialUplink(dctx, u, addr)
			},
			TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS12},
			MaxIdleConnsPerHost:   12,
			MaxConnsPerHost:       12,
			IdleConnTimeout:       60 * time.Second,
			ResponseHeaderTimeout: 15 * time.Second,
			DisableCompression:    true,
		}
		if multiTCP {
			tr.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
		}
		return tr
	}

	applyReqHeaders := func(req *http.Request, dstHost string) {
		hasUA := false
		for k, v := range reqHeaders {
			lk := strings.ToLower(k)
			if lk == "range" || lk == "host" || lk == "content-length" || lk == "accept-encoding" || lk == "connection" || lk == "proxy-connection" {
				continue
			}
			if (lk == "cookie" || lk == "authorization") && origHost != "" && !strings.EqualFold(dstHost, origHost) {
				continue
			}
			if lk == "user-agent" {
				hasUA = true
			}
			req.Header.Set(k, v)
		}
		if !hasUA {
			req.Header.Set("User-Agent", "Mozilla/5.0 (X11; Linux x86_64) neko-aggregate/1.0")
		}
	}

	eligibleFor := func(host string) []*Uplink {
		all := mgr.ActiveUplinks()
		var usable []*Uplink
		for _, u := range all {
			if dialer.CanReachHost(ctx, u, host) {
				usable = append(usable, u)
			}
		}
		if len(usable) == 0 {
			return all
		}
		return usable
	}

	probeURL := func(candidates []*Uplink) (fURL string, tot int64, okRange bool, cType, cDisp string, pErr error) {
		if len(candidates) == 0 {
			candidates = []*Uplink{nil}
		}
		for _, u := range candidates {
			tr := makeTransport(u, false)
			client := &http.Client{
				Transport: tr,
				Timeout:   15 * time.Second,
				CheckRedirect: func(req *http.Request, via []*http.Request) error {
					if len(via) >= 10 {
						return errors.New("too many redirects")
					}
					applyReqHeaders(req, req.URL.Hostname())
					return nil
				},
			}
			pctx, pcancel := context.WithTimeout(ctx, 12*time.Second)
			preq, _ := http.NewRequestWithContext(pctx, http.MethodGet, targetURL, nil)
			applyReqHeaders(preq, origHost)
			preq.Header.Set("Range", "bytes=0-0")
			resp, err := client.Do(preq)
			if err != nil {
				pcancel()
				tr.CloseIdleConnections()
				pErr = err
				continue
			}
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()

			if resp.StatusCode == http.StatusRequestedRangeNotSatisfiable || resp.StatusCode == http.StatusMethodNotAllowed {
				hreq, _ := http.NewRequestWithContext(pctx, http.MethodHead, targetURL, nil)
				applyReqHeaders(hreq, origHost)
				resp, err = client.Do(hreq)
				if err != nil {
					pcancel()
					tr.CloseIdleConnections()
					pErr = err
					continue
				}
				_ = resp.Body.Close()
			}
			pcancel()
			tr.CloseIdleConnections()

			if resp.StatusCode < 200 || resp.StatusCode >= 300 {
				pErr = fmt.Errorf("upstream HTTP %d", resp.StatusCode)
				// Preserve status code if upstream rejected request
				if len(candidates) == 1 || resp.StatusCode >= 400 && resp.StatusCode < 500 && resp.StatusCode != http.StatusTooManyRequests {
					return "", 0, false, "", "", &httpStatusErr{code: resp.StatusCode}
				}
				continue
			}

			fURL = resp.Request.URL.String()
			cType = resp.Header.Get("Content-Type")
			cDisp = resp.Header.Get("Content-Disposition")
			if resp.StatusCode == http.StatusPartialContent {
				if parsedTot, ok := parseContentRangeTotal(resp.Header.Get("Content-Range")); ok && parsedTot > 0 {
					tot = parsedTot
					okRange = true
				}
			} else {
				if resp.ContentLength > 0 {
					tot = resp.ContentLength
				}
				if strings.EqualFold(strings.TrimSpace(resp.Header.Get("Accept-Ranges")), "bytes") && tot > 0 {
					okRange = true
				}
			}
			return fURL, tot, okRange, cType, cDisp, nil
		}
		return "", 0, false, "", "", pErr
	}

	// Probe final URL, total size, and Range support using balanced uplink selection
	probeUplinks := eligibleFor(origHost)
	if len(probeUplinks) > 1 {
		// Rotate starting probe uplink across concurrent requests so small probes don't pile on ups[0]
		rot := int(dialer.rrCounter.Add(1)-1) % len(probeUplinks)
		rotated := make([]*Uplink, 0, len(probeUplinks))
		rotated = append(rotated, probeUplinks[rot:]...)
		rotated = append(rotated, probeUplinks[:rot]...)
		probeUplinks = rotated
	}
	finalURL, totalBytes, supportsRange, contentType, contentDisp, probeErr := probeURL(probeUplinks)
	if probeErr != nil {
		var se *httpStatusErr
		if errors.As(probeErr, &se) {
			http.Error(w, fmt.Sprintf("upstream returned HTTP %d", se.code), se.code)
			return probeErr
		}
		http.Error(w, "probe failed: "+probeErr.Error(), http.StatusBadGateway)
		return probeErr
	}

	parsedFinal, _ := url.Parse(finalURL)
	finalHost := origHost
	if parsedFinal != nil {
		finalHost = parsedFinal.Hostname()
	}
	ups := eligibleFor(finalHost)

	// Fast single-stream path for small files or non-Range servers; allow chunked
	// path even on 1 uplink for >= 4 MiB files so a 2nd WAN hot-plugged mid-stream joins immediately.
	minChunkBytes := int64(2 * 1024 * 1024)
	if len(ups) < 2 {
		minChunkBytes = 4 * 1024 * 1024
	}
	if !supportsRange || totalBytes < minChunkBytes || len(ups) < 1 {
		return streamSingle(ctx, w, finalURL, finalHost, dialer, applyReqHeaders, mgr, store, limiters)
	}

	// Chunked sliding-window streaming across ALL active uplinks!
	chunkSize := int64(2 * 1024 * 1024)
	if totalBytes < 32*1024*1024 {
		chunkSize = 1 * 1024 * 1024
	}
	numChunks := int((totalBytes + chunkSize - 1) / chunkSize)
	windowSize := len(ups) * 4
	if windowSize < 8 {
		windowSize = 8
	}
	if windowSize > 16 {
		windowSize = 16
	}

	if contentType != "" {
		w.Header().Set("Content-Type", contentType)
	} else {
		w.Header().Set("Content-Type", "application/octet-stream")
	}
	if contentDisp != "" {
		w.Header().Set("Content-Disposition", contentDisp)
	}
	w.Header().Set("Content-Length", strconv.FormatInt(totalBytes, 10))
	w.Header().Set("Accept-Ranges", "bytes")
	w.Header().Set("X-Neko-MultiLink", "chunked")
	w.Header().Set("X-Neko-Uplinks", strconv.Itoa(len(ups)))
	w.WriteHeader(http.StatusOK)

	type streamChunk struct {
		idx       int
		start     int64
		end       int64
		state     chunkState
		owner     string
		startedAt time.Time
		raced     bool
		cancel    context.CancelFunc
	}

	chunks := make([]*streamChunk, numChunks)
	for i := 0; i < numChunks; i++ {
		st := int64(i) * chunkSize
		en := st + chunkSize - 1
		if en >= totalBytes {
			en = totalBytes - 1
		}
		chunks[i] = &streamChunk{idx: i, start: st, end: en, state: chunkPending}
	}

	sctx, scancel := context.WithCancel(ctx)
	defer scancel()

	type poolEntry struct {
		id     uint64
		cancel context.CancelFunc
	}
	var (
		mu            sync.Mutex
		cond          = sync.NewCond(&mu)
		ready         = map[int][]byte{}
		nextToWrite   = 0
		streamErr     error
		wg            sync.WaitGroup
		poolMu        sync.Mutex
		activePools   = map[string]poolEntry{}
		nextPoolID    atomic.Uint64
		totalWorkers  atomic.Int32
		poolRetries   atomic.Int32
		urlMu         sync.Mutex
		curURL        = finalURL
		curHost       = finalHost
		refreshMu     sync.Mutex
		lastRefreshAt time.Time
		refreshCount  int
		flusher, _    = w.(http.Flusher)
	)

	getCurTarget := func() (string, string) {
		urlMu.Lock()
		u, h := curURL, curHost
		urlMu.Unlock()
		return u, h
	}

	refreshStreamURL := func(staleURL string, preferred *Uplink) bool {
		refreshMu.Lock()
		defer refreshMu.Unlock()

		urlMu.Lock()
		latest := curURL
		lastRef := lastRefreshAt
		refCnt := refreshCount
		urlMu.Unlock()

		if latest != staleURL {
			return true
		}
		if refCnt >= 10 || (!lastRef.IsZero() && time.Since(lastRef) < 5*time.Second) {
			return false
		}

		var candidates []*Uplink
		seen := map[string]bool{}
		if preferred != nil {
			candidates = append(candidates, preferred)
			seen[preferred.Interface] = true
		}
		for _, u := range eligibleFor(origHost) {
			if !seen[u.Interface] {
				candidates = append(candidates, u)
				seen[u.Interface] = true
			}
		}
		newURL, newTotal, _, _, _, perr := probeURL(candidates)
		if perr != nil || newURL == "" {
			return false
		}
		if newTotal > 0 && newTotal != totalBytes {
			return false
		}
		newHost := origHost
		if pu, err := url.Parse(newURL); err == nil && pu.Hostname() != "" {
			newHost = pu.Hostname()
		}

		urlMu.Lock()
		curURL = newURL
		curHost = newHost
		lastRefreshAt = time.Now()
		refreshCount++
		urlMu.Unlock()
		return true
	}

	// Wake cond when context cancels
	go func() {
		<-sctx.Done()
		mu.Lock()
		cond.Broadcast()
		mu.Unlock()
	}()

	nextWork := func(iface string) (*streamChunk, bool) {
		mu.Lock()
		defer mu.Unlock()
		for {
			if sctx.Err() != nil || streamErr != nil || nextToWrite >= numChunks {
				return nil, false
			}
			limit := nextToWrite + windowSize
			if limit > numChunks {
				limit = numChunks
			}
			// 1. Lowest-index pending chunk inside the sliding window
			for i := nextToWrite; i < limit; i++ {
				if chunks[i].state == chunkPending {
					chunks[i].state = chunkInFlight
					chunks[i].owner = iface
					chunks[i].startedAt = time.Now()
					chunks[i].raced = false
					return chunks[i], false
				}
			}
			// 2. Head-of-line & tail chunk racing: if nextToWrite has been in-flight >1.5s
			// on a different uplink, race it on this idle uplink so ordered output never stalls!
			head := chunks[nextToWrite]
			if head.state == chunkInFlight && !head.raced && head.owner != iface && time.Since(head.startedAt) > 1500*time.Millisecond {
				head.raced = true
				return head, true
			}
			// Wait until writer advances window or a chunk finishes/fails
			cond.Wait()
		}
	}

	fetchChunk := func(pctx context.Context, client *http.Client, u *Uplink, ch *streamChunk, isRace bool) ([]byte, error) {
		cctx, ccancel := context.WithCancel(pctx)
		defer ccancel()
		if !isRace {
			mu.Lock()
			ch.cancel = ccancel
			mu.Unlock()
		}
		uStr, hStr := getCurTarget()
		req, err := http.NewRequestWithContext(cctx, http.MethodGet, uStr, nil)
		if err != nil {
			return nil, err
		}
		applyReqHeaders(req, hStr)
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", ch.start, ch.end))

		startAt := time.Now()
		resp, err := client.Do(req)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()

		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusGone {
			if uStr != targetURL && refreshStreamURL(uStr, u) {
				return nil, errURLRefreshed
			}
		}
		if resp.StatusCode != http.StatusPartialContent {
			return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
		}

		expected := ch.end - ch.start + 1
		var lastAct atomic.Int64
		lastAct.Store(time.Now().UnixNano())
		wdDone := make(chan struct{})
		go func() {
			t := time.NewTicker(2 * time.Second)
			defer t.Stop()
			for {
				select {
				case <-wdDone:
					return
				case <-cctx.Done():
					return
				case <-t.C:
					if time.Since(time.Unix(0, lastAct.Load())) > 10*time.Second {
						ccancel()
						return
					}
				}
			}
		}()
		defer close(wdDone)

		data := make([]byte, 0, expected)
		tmp := make([]byte, 64*1024)
		for int64(len(data)) < expected {
			mu.Lock()
			alreadyDone := ch.state == chunkDone
			mu.Unlock()
			if alreadyDone {
				return nil, nil
			}
			n, rerr := resp.Body.Read(tmp)
			if n > 0 {
				lastAct.Store(time.Now().UnixNano())
				rem := int(expected) - len(data)
				if n > rem {
					n = rem
				}
				if pol := store.UplinkPolicy(u.Interface); pol.SpeedLimitMBps > 0 {
					if lerr := limiters.Get(u.Interface, pol.SpeedLimitMBps).Wait(cctx, n); lerr != nil {
						return nil, lerr
					}
				}
				data = append(data, tmp[:n]...)
				mgr.RecordBytes(u.Interface, int64(n))
			}
			if rerr == io.EOF {
				break
			}
			if rerr != nil {
				return nil, rerr
			}
		}
		if int64(len(data)) != expected {
			return nil, fmt.Errorf("short chunk %d: got %d want %d", ch.idx, len(data), expected)
		}
		if dt := time.Since(startAt).Seconds(); dt > 0.05 {
			mgr.RecordThroughput(u.Interface, float64(expected)/dt)
		}
		return data, nil
	}

	var syncPools func()
	spawnPool := func(u *Uplink) {
		poolMu.Lock()
		if _, ok := activePools[u.Interface]; ok {
			poolMu.Unlock()
			return
		}
		pid := nextPoolID.Add(1)
		pctx, pcancel := context.WithCancel(sctx)
		activePools[u.Interface] = poolEntry{id: pid, cancel: pcancel}
		poolMu.Unlock()

		streams := store.Get().StreamsPerUplink
		if streams < 2 {
			streams = 3
		}
		if streams > 6 {
			streams = 6
		}
		tr := makeTransport(u, true)
		client := &http.Client{Transport: tr}
		var activeWorkers atomic.Int32
		activeWorkers.Store(int32(streams))
		totalWorkers.Add(int32(streams))

		for s := 0; s < streams; s++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer func() {
					if activeWorkers.Add(-1) == 0 {
						tr.CloseIdleConnections()
						poolMu.Lock()
						if cur, ok := activePools[u.Interface]; ok && cur.id == pid {
							delete(activePools, u.Interface)
						}
						poolMu.Unlock()
					}
					if totalWorkers.Add(-1) == 0 && sctx.Err() == nil {
						mu.Lock()
						remaining := nextToWrite < numChunks && streamErr == nil
						mu.Unlock()
						if remaining {
							if poolRetries.Add(1) <= 2 {
								syncPools()
							}
							if totalWorkers.Load() == 0 {
								mu.Lock()
								if nextToWrite < numChunks && streamErr == nil {
									streamErr = errors.New("stream incomplete: all uplinks exhausted")
									cond.Broadcast()
								}
								mu.Unlock()
							}
						}
					}
				}()
				fails := 0
				for {
					if pctx.Err() != nil {
						return
					}
					if cur := mgr.GetUplink(u.Interface); cur != nil && (cur.BudgetExceeded || !cur.Enabled) {
						return
					}
					ch, isRace := nextWork(u.Interface)
					if ch == nil {
						return
					}
					data, err := fetchChunk(pctx, client, u, ch, isRace)
					if err == nil {
						fails = 0
						poolRetries.Store(0)
						if data != nil {
							mu.Lock()
							if ch.state != chunkDone {
								if isRace && ch.cancel != nil {
									ch.cancel()
								}
								ch.state = chunkDone
								ready[ch.idx] = data
								cond.Broadcast()
							}
							mu.Unlock()
						}
					} else if errors.Is(err, errURLRefreshed) {
						mu.Lock()
						if !isRace && ch.state == chunkInFlight && ch.owner == u.Interface {
							ch.state = chunkPending
							ch.owner = ""
							ch.raced = false
						} else if isRace {
							ch.raced = false
						}
						cond.Broadcast()
						mu.Unlock()
						select {
						case <-pctx.Done():
							return
						case <-time.After(100 * time.Millisecond):
						}
					} else {
						mu.Lock()
						if !isRace && ch.state == chunkInFlight && ch.owner == u.Interface {
							ch.state = chunkPending
							ch.owner = ""
							ch.raced = false
						} else if isRace {
							ch.raced = false
						}
						cond.Broadcast()
						mu.Unlock()
						fails++
						if fails >= 6 {
							return
						}
						select {
						case <-pctx.Done():
							return
						case <-time.After(time.Duration(fails) * 250 * time.Millisecond):
						}
					}
				}
			}()
		}
	}

	syncPools = func() {
		_, hStr := getCurTarget()
		curUps := eligibleFor(hStr)
		want := map[string]*Uplink{}
		for _, u := range curUps {
			want[u.Interface] = u
		}
		poolMu.Lock()
		for iface, ent := range activePools {
			if _, ok := want[iface]; !ok {
				ent.cancel()
				delete(activePools, iface)
			}
		}
		poolMu.Unlock()
		for _, u := range curUps {
			spawnPool(u)
		}
	}

	subCh, unsub := mgr.Subscribe()
	defer unsub()
	syncPools()

	// Hot-plug watcher + head-of-line race wake ticker + transient pool recovery
	go func() {
		t := time.NewTicker(800 * time.Millisecond)
		defer t.Stop()
		ticks := 0
		for {
			select {
			case <-sctx.Done():
				return
			case <-subCh:
				syncPools()
				mu.Lock()
				cond.Broadcast()
				mu.Unlock()
			case <-t.C:
				ticks++
				if ticks%6 == 0 {
					_, hStr := getCurTarget()
					poolMu.Lock()
					poolCnt := len(activePools)
					poolMu.Unlock()
					if poolCnt < len(eligibleFor(hStr)) {
						syncPools()
					}
				}
				mu.Lock()
				cond.Broadcast()
				mu.Unlock()
			}
		}
	}()

	// Ordered writer loop: streams chunks 0..numChunks-1 directly to client
	var writeErr error
	for {
		mu.Lock()
		for nextToWrite < numChunks && ready[nextToWrite] == nil && sctx.Err() == nil && streamErr == nil {
			cond.Wait()
		}
		if nextToWrite >= numChunks {
			mu.Unlock()
			break
		}
		if sctx.Err() != nil || streamErr != nil {
			writeErr = streamErr
			if writeErr == nil {
				writeErr = sctx.Err()
			}
			mu.Unlock()
			break
		}
		buf := ready[nextToWrite]
		delete(ready, nextToWrite)
		nextToWrite++
		cond.Broadcast()
		mu.Unlock()

		if _, err := w.Write(buf); err != nil {
			writeErr = err
			scancel()
			break
		}
		if flusher != nil {
			flusher.Flush()
		}
	}

	scancel()
	mu.Lock()
	cond.Broadcast()
	mu.Unlock()
	wg.Wait()

	if writeErr != nil {
		log.Printf("[stream] interrupted for %s: %v", finalURL, writeErr)
	}
	return writeErr
}

func streamSingle(
	ctx context.Context,
	w http.ResponseWriter,
	targetURL, host string,
	dialer *MultiDialer,
	applyReqHeaders func(*http.Request, string),
	mgr *UplinkManager,
	store *ConfigStore,
	limiters *LimiterRegistry,
) error {
	var chosen *Uplink
	release := func() {}
	tr := &http.Transport{
		DialContext: func(dctx context.Context, _, addr string) (net.Conn, error) {
			conn, u, rel, err := dialer.DialBalanced(dctx, addr, false)
			chosen = u
			release = rel
			return conn, err
		},
		TLSClientConfig:    &tls.Config{MinVersion: tls.VersionTLS12},
		DisableCompression: true,
	}
	defer func() {
		release()
		tr.CloseIdleConnections()
	}()

	client := &http.Client{Transport: tr}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return err
	}
	applyReqHeaders(req, host)
	resp, err := client.Do(req)
	if err != nil {
		http.Error(w, "stream failed: "+err.Error(), http.StatusBadGateway)
		return err
	}
	defer resp.Body.Close()

	for k, vals := range resp.Header {
		for _, v := range vals {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	buf := make([]byte, 64*1024)
	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			if chosen != nil {
				if pol := store.UplinkPolicy(chosen.Interface); pol.SpeedLimitMBps > 0 {
					_ = limiters.Get(chosen.Interface, pol.SpeedLimitMBps).Wait(ctx, n)
				}
			}
			if _, werr := w.Write(buf[:n]); werr != nil {
				return werr
			}
			if chosen != nil {
				mgr.RecordBytes(chosen.Interface, int64(n))
			}
		}
		if rerr == io.EOF {
			return nil
		}
		if rerr != nil {
			return rerr
		}
	}
}
