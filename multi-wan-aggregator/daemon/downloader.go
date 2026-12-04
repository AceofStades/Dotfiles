package main

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type chunkState int

const (
	chunkPending chunkState = iota
	chunkInFlight
	chunkDone
)

type chunkInfo struct {
	Index      int
	Start      int64
	End        int64
	State      chunkState
	OwnerIface string
	StartedAt  time.Time
	BytesRead  int64
	Cancel     context.CancelFunc
	Raced      bool
}

type checkpointMeta struct {
	URL        string `json:"url"`
	FinalURL   string `json:"finalUrl"`
	TotalBytes int64  `json:"totalBytes"`
	ChunkSize  int64  `json:"chunkSize"`
	Done       []bool `json:"done"`
}

type uplinkTracker struct {
	iface       string
	label       string
	bytes       atomic.Int64
	activeSlots atomic.Int32
	mu          sync.Mutex
	lastBytes   int64
	lastSample  time.Time
	rate        float64
	cancel      context.CancelFunc
}

type DownloadJob struct {
	id         string
	req        DownloadRequest
	mgr        *UplinkManager
	dialer     *MultiDialer
	store      *ConfigStore
	limiters   *LimiterRegistry
	onUpdate   func()

	ctx    context.Context
	cancel context.CancelFunc

	mu         sync.Mutex
	finalURL   string
	outputPath string
	filename   string
	state      string
	errMsg     string
	totalBytes int64
	chunked    bool
	chunkSize  int64
	chunks     []*chunkInfo
	doneChunks int
	startedAt  time.Time
	finishedAt time.Time

	downloaded atomic.Int64
	lastTotal  int64
	lastTick   time.Time
	curRate    float64

	trackers   map[string]*uplinkTracker
	file       *os.File
	partPath   string
	metaPath   string
	reqHeaders map[string]string
}

type DownloadManager struct {
	mgr      *UplinkManager
	dialer   *MultiDialer
	store    *ConfigStore
	limiters *LimiterRegistry
	onUpdate func()

	mu      sync.RWMutex
	jobs    map[string]*DownloadJob
	order   []string
}

func NewDownloadManager(mgr *UplinkManager, dialer *MultiDialer, store *ConfigStore, limiters *LimiterRegistry, onUpdate func()) *DownloadManager {
	return &DownloadManager{
		mgr:      mgr,
		dialer:   dialer,
		store:    store,
		limiters: limiters,
		onUpdate: onUpdate,
		jobs:     map[string]*DownloadJob{},
	}
}

func newJobID() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func (dm *DownloadManager) Start(req DownloadRequest) (*DownloadSnapshot, error) {
	if strings.TrimSpace(req.URL) == "" {
		return nil, errors.New("url is required")
	}
	u, err := url.Parse(req.URL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return nil, errors.New("url must be http:// or https://")
	}

	ctx, cancel := context.WithCancel(context.Background())
	job := &DownloadJob{
		id:         newJobID(),
		req:        req,
		mgr:        dm.mgr,
		dialer:     dm.dialer,
		store:      dm.store,
		limiters:   dm.limiters,
		onUpdate:   dm.onUpdate,
		ctx:        ctx,
		cancel:     cancel,
		state:      "probing",
		startedAt:  time.Now(),
		lastTick:   time.Now(),
		trackers:   map[string]*uplinkTracker{},
		reqHeaders: map[string]string{},
	}
	for k, v := range req.Headers {
		job.reqHeaders[k] = v
	}

	dm.mu.Lock()
	dm.jobs[job.id] = job
	dm.order = append([]string{job.id}, dm.order...)
	// Retain at most 30 historical jobs in memory
	if len(dm.order) > 30 {
		for _, oldID := range dm.order[30:] {
			if old, ok := dm.jobs[oldID]; ok && old.IsTerminal() {
				delete(dm.jobs, oldID)
			}
		}
		dm.order = dm.order[:30]
	}
	dm.mu.Unlock()

	go job.run()
	snap := job.Snapshot()
	return &snap, nil
}

func (dm *DownloadManager) Get(id string) (*DownloadSnapshot, bool) {
	dm.mu.RLock()
	job, ok := dm.jobs[id]
	dm.mu.RUnlock()
	if !ok {
		return nil, false
	}
	snap := job.Snapshot()
	return &snap, true
}

func (dm *DownloadManager) Cancel(id string) error {
	dm.mu.RLock()
	job, ok := dm.jobs[id]
	dm.mu.RUnlock()
	if !ok {
		return errors.New("download not found")
	}
	job.Cancel()
	return nil
}

func (dm *DownloadManager) Pause(id string) error {
	dm.mu.RLock()
	job, ok := dm.jobs[id]
	dm.mu.RUnlock()
	if !ok {
		return errors.New("download not found")
	}
	job.Pause()
	return nil
}

func (dm *DownloadManager) Resume(id string) (*DownloadSnapshot, error) {
	dm.mu.RLock()
	job, ok := dm.jobs[id]
	dm.mu.RUnlock()
	if !ok {
		return nil, errors.New("download not found")
	}
	job.mu.Lock()
	if job.state != "paused" && job.state != "failed" {
		job.mu.Unlock()
		snap := job.Snapshot()
		return &snap, nil
	}
	req := job.req
	if req.Output == "" && job.outputPath != "" {
		req.Output = job.outputPath
	}
	job.mu.Unlock()
	return dm.Start(req)
}

func (dm *DownloadManager) HasActive() bool {
	dm.mu.RLock()
	defer dm.mu.RUnlock()
	for _, j := range dm.jobs {
		if !j.IsTerminal() {
			return true
		}
	}
	return false
}

func (dm *DownloadManager) Snapshots() []DownloadSnapshot {
	dm.mu.RLock()
	order := append([]string(nil), dm.order...)
	jobs := make([]*DownloadJob, 0, len(order))
	for _, id := range order {
		if j, ok := dm.jobs[id]; ok {
			jobs = append(jobs, j)
		}
	}
	dm.mu.RUnlock()

	out := make([]DownloadSnapshot, 0, len(jobs))
	for _, j := range jobs {
		out = append(out, j.Snapshot())
	}
	return out
}

func (j *DownloadJob) IsTerminal() bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.state == "completed" || j.state == "failed" || j.state == "cancelled" || j.state == "paused"
}

func (j *DownloadJob) Cancel() {
	j.mu.Lock()
	if j.state == "completed" || j.state == "failed" || j.state == "cancelled" {
		j.mu.Unlock()
		return
	}
	j.state = "cancelled"
	j.finishedAt = time.Now()
	partPath := j.partPath
	metaPath := j.metaPath
	j.mu.Unlock()
	j.cancel()
	if partPath != "" {
		_ = os.Remove(partPath)
	}
	if metaPath != "" {
		_ = os.Remove(metaPath)
	}
	if j.onUpdate != nil {
		j.onUpdate()
	}
}

func (j *DownloadJob) Pause() {
	j.mu.Lock()
	if j.state != "running" && j.state != "probing" {
		j.mu.Unlock()
		return
	}
	j.state = "paused"
	j.finishedAt = time.Now()
	j.mu.Unlock()
	j.cancel()
	if j.onUpdate != nil {
		j.onUpdate()
	}
}

func (j *DownloadJob) Snapshot() DownloadSnapshot {
	j.mu.Lock()
	now := time.Now()
	dl := j.downloaded.Load()
	dt := now.Sub(j.lastTick).Seconds()
	if !j.isTerminalLocked() && dt >= 0.4 {
		if dl >= j.lastTotal {
			inst := float64(dl-j.lastTotal) / dt
			if j.curRate == 0 {
				j.curRate = inst
			} else {
				j.curRate = j.curRate*0.5 + inst*0.5
			}
		}
		j.lastTotal = dl
		j.lastTick = now
	}
	if j.isTerminalLocked() {
		j.curRate = 0
	}

	elapsed := now.Sub(j.startedAt).Seconds()
	if !j.finishedAt.IsZero() {
		elapsed = j.finishedAt.Sub(j.startedAt).Seconds()
	}
	avgRate := 0.0
	if elapsed > 0.05 {
		avgRate = float64(dl) / elapsed
	}

	progress := 0.0
	eta := 0.0
	if j.totalBytes > 0 {
		progress = float64(dl) / float64(j.totalBytes)
		if progress > 1 {
			progress = 1
		}
		rateForETA := j.curRate
		if rateForETA <= 0 {
			rateForETA = avgRate
		}
		if rateForETA > 0 && dl < j.totalBytes && !j.isTerminalLocked() {
			eta = float64(j.totalBytes-dl) / rateForETA
		}
	}

	ups := make([]DownloadUplinkProgress, 0, len(j.trackers))
	for _, tr := range j.trackers {
		tr.mu.Lock()
		curBytes := tr.bytes.Load()
		tdt := now.Sub(tr.lastSample).Seconds()
		if !j.isTerminalLocked() && tdt >= 0.4 {
			if curBytes >= tr.lastBytes {
				inst := float64(curBytes-tr.lastBytes) / tdt
				if tr.rate == 0 {
					tr.rate = inst
				} else {
					tr.rate = tr.rate*0.5 + inst*0.5
				}
			}
			tr.lastBytes = curBytes
			tr.lastSample = now
		}
		if j.isTerminalLocked() {
			tr.rate = 0
		}
		ups = append(ups, DownloadUplinkProgress{
			Interface:   tr.iface,
			Label:       tr.label,
			Bytes:       curBytes,
			BytesPerSec: tr.rate,
			ActiveSlots: int(tr.activeSlots.Load()),
		})
		tr.mu.Unlock()
	}
	sort.Slice(ups, func(i, j int) bool { return ups[i].Bytes > ups[j].Bytes })

	snap := DownloadSnapshot{
		ID:              j.id,
		URL:             j.req.URL,
		FinalURL:        j.finalURL,
		OutputPath:      j.outputPath,
		Filename:        j.filename,
		State:           j.state,
		Error:           j.errMsg,
		TotalBytes:      j.totalBytes,
		DownloadedBytes: dl,
		Progress:        progress,
		BytesPerSec:     j.curRate,
		AvgBytesPerSec:  avgRate,
		ETASeconds:      eta,
		Chunked:         j.chunked,
		TotalChunks:     len(j.chunks),
		DoneChunks:      j.doneChunks,
		StartedAt:       j.startedAt.UnixMilli(),
		Uplinks:         ups,
	}
	if !j.finishedAt.IsZero() {
		snap.FinishedAt = j.finishedAt.UnixMilli()
	}
	j.mu.Unlock()
	return snap
}

func (j *DownloadJob) isTerminalLocked() bool {
	return j.state == "completed" || j.state == "failed" || j.state == "cancelled" || j.state == "paused"
}

func chooseChunkSize(total int64) int64 {
	switch {
	case total < 2*1024*1024:
		return total
	case total < 32*1024*1024:
		return 1 * 1024 * 1024
	case total < 256*1024*1024:
		return 2 * 1024 * 1024
	case total < 2*1024*1024*1024:
		return 4 * 1024 * 1024
	default:
		return 8 * 1024 * 1024
	}
}

func (j *DownloadJob) makeTransportForUplink(u *Uplink, multiTCP bool) *http.Transport {
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, addr string) (net.Conn, error) {
			if u == nil {
				nd := &net.Dialer{Timeout: 8 * time.Second, KeepAlive: 30 * time.Second}
				return nd.DialContext(ctx, "tcp", addr)
			}
			return j.dialer.DialUplink(ctx, u, addr)
		},
		TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS12},
		MaxIdleConnsPerHost:   16,
		MaxConnsPerHost:       16,
		IdleConnTimeout:       60 * time.Second,
		ResponseHeaderTimeout: 15 * time.Second,
		DisableCompression:    true, // Never silently decompress ranges!
	}
	if multiTCP {
		// Use parallel HTTP/1.1 TCP sockets per uplink so high-BDP cellular links
		// aren't bottlenecked by a single HTTP/2 TCP congestion window.
		tr.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
	}
	return tr
}

func (j *DownloadJob) applyHeaders(req *http.Request, targetHost string, origHost string) {
	hasUA := false
	for k, v := range j.reqHeaders {
		lk := strings.ToLower(k)
		if lk == "range" || lk == "host" || lk == "content-length" || lk == "accept-encoding" {
			continue
		}
		// Never leak cookies/auth across different hosts after CDN redirect
		if (lk == "cookie" || lk == "authorization") && origHost != "" && !strings.EqualFold(targetHost, origHost) {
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

type probeResult struct {
	finalURL      string
	totalBytes    int64
	supportsRange bool
	filename      string
}

func (j *DownloadJob) probe(u *Uplink) (*probeResult, error) {
	tr := j.makeTransportForUplink(u, false)
	defer tr.CloseIdleConnections()

	origURL, _ := url.Parse(j.req.URL)
	origHost := ""
	if origURL != nil {
		origHost = origURL.Hostname()
	}

	client := &http.Client{
		Transport: tr,
		Timeout:   20 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("too many redirects")
			}
			j.applyHeaders(req, req.URL.Hostname(), origHost)
			return nil
		},
	}

	// Probe with GET Range: bytes=0-0 (more reliable than HEAD across CDNs, S3, GitHub, Cloudflare!)
	pctx, cancel := context.WithTimeout(j.ctx, 18*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(pctx, http.MethodGet, j.req.URL, nil)
	if err != nil {
		return nil, err
	}
	j.applyHeaders(req, origHost, origHost)
	req.Header.Set("Range", "bytes=0-0")

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()

	if resp.StatusCode == http.StatusRequestedRangeNotSatisfiable || resp.StatusCode == http.StatusMethodNotAllowed {
		// Retry with HEAD for empty files or servers that dislike bytes=0-0
		hreq, _ := http.NewRequestWithContext(pctx, http.MethodHead, j.req.URL, nil)
		j.applyHeaders(hreq, origHost, origHost)
		resp, err = client.Do(hreq)
		if err != nil {
			return nil, err
		}
		_ = resp.Body.Close()
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("server returned HTTP %d", resp.StatusCode)
	}

	res := &probeResult{
		finalURL: resp.Request.URL.String(),
		filename: extractFilename(resp.Header.Get("Content-Disposition"), resp.Request.URL),
	}

	if resp.StatusCode == http.StatusPartialContent {
		if total, ok := parseContentRangeTotal(resp.Header.Get("Content-Range")); ok && total > 0 {
			res.totalBytes = total
			res.supportsRange = true
		}
	} else {
		if cl := resp.ContentLength; cl > 0 {
			res.totalBytes = cl
		}
		if strings.EqualFold(strings.TrimSpace(resp.Header.Get("Accept-Ranges")), "bytes") && res.totalBytes > 0 {
			res.supportsRange = true
		}
	}
	return res, nil
}

func parseContentRangeTotal(header string) (int64, bool) {
	// Format: bytes 0-0/12345
	idx := strings.LastIndex(header, "/")
	if idx < 0 || idx+1 >= len(header) {
		return 0, false
	}
	s := strings.TrimSpace(header[idx+1:])
	if s == "*" {
		return 0, false
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n <= 0 {
		return 0, false
	}
	return n, true
}

func extractFilename(cd string, u *url.URL) string {
	if cd != "" {
		if _, params, err := mime.ParseMediaType(cd); err == nil {
			if fn := strings.TrimSpace(params["filename"]); fn != "" {
				return filepath.Base(fn)
			}
		}
	}
	if u != nil {
		base := filepath.Base(u.Path)
		if base != "" && base != "/" && base != "." {
			if unesc, err := url.PathUnescape(base); err == nil {
				return filepath.Base(unesc)
			}
			return base
		}
	}
	return "download.bin"
}

func resolveOutputPath(req DownloadRequest, probedName, defaultDir string) (string, string) {
	if req.Output != "" {
		out := req.Output
		if strings.HasPrefix(out, "~/") {
			if home, err := os.UserHomeDir(); err == nil {
				out = filepath.Join(home, out[2:])
			}
		}
		if info, err := os.Stat(out); err == nil && info.IsDir() {
			name := req.Filename
			if name == "" {
				name = probedName
			}
			return uniquePath(filepath.Join(out, sanitizeFilename(name))), sanitizeFilename(name)
		}
		return out, filepath.Base(out)
	}
	name := req.Filename
	if name == "" {
		name = probedName
	}
	name = sanitizeFilename(name)
	_ = os.MkdirAll(defaultDir, 0o755)
	full := uniquePath(filepath.Join(defaultDir, name))
	return full, filepath.Base(full)
}

func sanitizeFilename(name string) string {
	name = filepath.Base(strings.TrimSpace(name))
	if name == "" || name == "." || name == "/" {
		return "download.bin"
	}
	return name
}

func uniquePath(path string) string {
	fi, err := os.Stat(path)
	if os.IsNotExist(err) {
		return path
	}
	// If the browser just created a 0-byte placeholder right before cancelling, reuse exact filename
	if err == nil && fi.Size() == 0 && time.Since(fi.ModTime()) < 30*time.Second {
		return path
	}
	// If matching .neko-part exists for resume, keep exact target path
	if _, err := os.Stat(path + ".neko-part"); err == nil {
		return path
	}
	ext := filepath.Ext(path)
	stem := strings.TrimSuffix(path, ext)
	for i := 1; i < 1000; i++ {
		cand := fmt.Sprintf("%s (%d)%s", stem, i, ext)
		if _, err := os.Stat(cand); os.IsNotExist(err) {
			return cand
		}
	}
	return path
}

func (j *DownloadJob) eligibleUplinks(targetHost string) []*Uplink {
	var candidates []*Uplink
	if len(j.req.Uplinks) > 0 {
		for _, iface := range j.req.Uplinks {
			if u := j.mgr.GetUplink(iface); u != nil && u.Healthy() && !u.BudgetExceeded {
				candidates = append(candidates, u)
			}
		}
	} else {
		candidates = j.mgr.ActiveUplinks()
	}
	var usable []*Uplink
	for _, u := range candidates {
		if j.dialer.CanReachHost(j.ctx, u, targetHost) {
			usable = append(usable, u)
		}
	}
	if len(usable) == 0 {
		return candidates
	}
	return usable
}

func (j *DownloadJob) run() {
	defer func() {
		if j.file != nil {
			_ = j.file.Close()
		}
		if j.onUpdate != nil {
			j.onUpdate()
		}
	}()

	parsedOrig, _ := url.Parse(j.req.URL)
	origHost := ""
	if parsedOrig != nil {
		origHost = parsedOrig.Hostname()
	}

	// Probe using the first usable uplink (or OS default if none)
	var probeRes *probeResult
	var probeErr error
	ups := j.eligibleUplinks(origHost)
	if len(ups) == 0 {
		probeRes, probeErr = j.probe(nil)
	} else {
		for _, u := range ups {
			probeRes, probeErr = j.probe(u)
			if probeErr == nil {
				break
			}
		}
	}
	if probeErr != nil {
		j.fail(fmt.Errorf("probe failed: %w", probeErr))
		return
	}

	cfg := j.store.Get()
	outPath, filename := resolveOutputPath(j.req, probeRes.filename, cfg.DefaultDownloadDir)
	if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
		j.fail(err)
		return
	}

	j.mu.Lock()
	j.finalURL = probeRes.finalURL
	j.outputPath = outPath
	j.filename = filename
	j.totalBytes = probeRes.totalBytes
	j.partPath = outPath + ".neko-part"
	j.metaPath = outPath + ".neko-part.json"
	j.state = "running"
	j.mu.Unlock()
	if j.onUpdate != nil {
		j.onUpdate()
	}

	var err error
	if probeRes.supportsRange && probeRes.totalBytes >= 2*1024*1024 {
		err = j.runChunked(probeRes.finalURL, probeRes.totalBytes)
	} else {
		err = j.runSingleStream(probeRes.finalURL, probeRes.totalBytes)
	}

	if err != nil {
		j.mu.Lock()
		st := j.state
		j.mu.Unlock()
		if st == "cancelled" || st == "paused" {
			return
		}
		j.fail(err)
		return
	}

	if err := os.Rename(j.partPath, outPath); err != nil {
		j.fail(err)
		return
	}
	_ = os.Remove(j.metaPath)

	j.mu.Lock()
	j.state = "completed"
	j.finishedAt = time.Now()
	j.mu.Unlock()
	j.store.FlushUsage()
	j.notifyComplete()
}

func (j *DownloadJob) fail(err error) {
	j.mu.Lock()
	if j.state != "cancelled" && j.state != "paused" {
		j.state = "failed"
		j.errMsg = err.Error()
		j.finishedAt = time.Now()
	}
	j.mu.Unlock()
	log.Printf("[download %s] failed: %v", j.id, err)
}

func (j *DownloadJob) runSingleStream(targetURL string, total int64) error {
	f, err := os.OpenFile(j.partPath, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	j.file = f

	parsed, _ := url.Parse(targetURL)
	host := ""
	if parsed != nil {
		host = parsed.Hostname()
	}
	origParsed, _ := url.Parse(j.req.URL)
	origHost := ""
	if origParsed != nil {
		origHost = origParsed.Hostname()
	}

	ups := j.eligibleUplinks(host)
	var chosen *Uplink
	if len(ups) > 0 {
		chosen = ups[0]
	}

	tr := j.makeTransportForUplink(chosen, false)
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr}

	req, err := http.NewRequestWithContext(j.ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return err
	}
	j.applyHeaders(req, host, origHost)

	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	if total <= 0 && resp.ContentLength > 0 {
		j.mu.Lock()
		j.totalBytes = resp.ContentLength
		j.mu.Unlock()
	}

	var tracker *uplinkTracker
	if chosen != nil {
		tracker = j.getOrCreateTracker(chosen)
		tracker.activeSlots.Add(1)
		defer tracker.activeSlots.Add(-1)
	}

	buf := make([]byte, 64*1024)
	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			if chosen != nil && chosen.SpeedLimitMBps > 0 {
				_ = j.limiters.Get(chosen.Interface, chosen.SpeedLimitMBps).Wait(j.ctx, n)
			}
			if _, werr := f.Write(buf[:n]); werr != nil {
				return werr
			}
			j.downloaded.Add(int64(n))
			if chosen != nil {
				tracker.bytes.Add(int64(n))
				j.mgr.RecordBytes(chosen.Interface, int64(n))
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return rerr
		}
	}
	return f.Sync()
}

func (j *DownloadJob) getOrCreateTracker(u *Uplink) *uplinkTracker {
	j.mu.Lock()
	defer j.mu.Unlock()
	tr, ok := j.trackers[u.Interface]
	if !ok {
		tr = &uplinkTracker{
			iface:      u.Interface,
			label:      u.Label,
			lastSample: time.Now(),
		}
		j.trackers[u.Interface] = tr
	}
	return tr
}

func (j *DownloadJob) runChunked(targetURL string, total int64) error {
	chunkSize := chooseChunkSize(total)
	numChunks := int((total + chunkSize - 1) / chunkSize)
	chunks := make([]*chunkInfo, numChunks)
	for i := 0; i < numChunks; i++ {
		start := int64(i) * chunkSize
		end := start + chunkSize - 1
		if end >= total {
			end = total - 1
		}
		chunks[i] = &chunkInfo{Index: i, Start: start, End: end, State: chunkPending}
	}

	// Check if an existing partial file + checkpoint metadata matches for clean resume
	resumedBytes := int64(0)
	resumedDone := 0
	if raw, err := os.ReadFile(j.metaPath); err == nil {
		var meta checkpointMeta
		if json.Unmarshal(raw, &meta) == nil && meta.TotalBytes == total && meta.ChunkSize == chunkSize && len(meta.Done) == numChunks {
			if fi, serr := os.Stat(j.partPath); serr == nil && fi.Size() == total {
				for i, done := range meta.Done {
					if done {
						chunks[i].State = chunkDone
						resumedDone++
						resumedBytes += chunks[i].End - chunks[i].Start + 1
					}
				}
			}
		}
	}

	flags := os.O_CREATE | os.O_RDWR
	if resumedDone == 0 {
		flags |= os.O_TRUNC
	}
	f, err := os.OpenFile(j.partPath, flags, 0o644)
	if err != nil {
		return err
	}
	if resumedDone == 0 {
		if err := f.Truncate(total); err != nil {
			_ = f.Close()
			return err
		}
	}
	j.file = f
	j.downloaded.Store(resumedBytes)

	j.mu.Lock()
	j.chunked = true
	j.chunkSize = chunkSize
	j.chunks = chunks
	j.doneChunks = resumedDone
	j.mu.Unlock()

	if resumedDone == numChunks {
		return f.Sync()
	}

	parsedTarget, _ := url.Parse(targetURL)
	targetHost := ""
	if parsedTarget != nil {
		targetHost = parsedTarget.Hostname()
	}
	parsedOrig, _ := url.Parse(j.req.URL)
	origHost := ""
	if parsedOrig != nil {
		origHost = parsedOrig.Hostname()
	}

	var (
		wg          sync.WaitGroup
		workerMu    sync.Mutex
		activePools = map[string]context.CancelFunc{}
		fallbackErr atomic.Pointer[error]
		doneCh      = make(chan struct{})
		doneOnce    sync.Once
		finishAll   = func() { doneOnce.Do(func() { close(doneCh) }) }
	)

	saveCheckpoint := func() {
		j.mu.Lock()
		doneFlags := make([]bool, len(j.chunks))
		for i, c := range j.chunks {
			doneFlags[i] = c.State == chunkDone
		}
		meta := checkpointMeta{
			URL:        j.req.URL,
			FinalURL:   targetURL,
			TotalBytes: total,
			ChunkSize:  chunkSize,
			Done:       doneFlags,
		}
		j.mu.Unlock()
		if data, err := json.Marshal(meta); err == nil {
			_ = writeFileAtomic(j.metaPath, data, 0o644)
		}
	}

	nextChunk := func(iface string) (*chunkInfo, bool) {
		j.mu.Lock()
		defer j.mu.Unlock()
		// 1. Grab next pending chunk
		for _, c := range j.chunks {
			if c.State == chunkPending {
				c.State = chunkInFlight
				c.OwnerIface = iface
				c.StartedAt = time.Now()
				c.BytesRead = 0
				return c, false
			}
		}
		// 2. Tail-chunk racing: when no pending chunks remain, race the slowest
		// in-flight chunk owned by a different uplink if it has been running >1.5s
		var victim *chunkInfo
		var maxAge time.Duration
		now := time.Now()
		for _, c := range j.chunks {
			if c.State == chunkInFlight && !c.Raced && c.OwnerIface != iface {
				age := now.Sub(c.StartedAt)
				remaining := (c.End - c.Start + 1) - c.BytesRead
				if age > 1500*time.Millisecond && remaining > 256*1024 && age > maxAge {
					maxAge = age
					victim = c
				}
			}
		}
		if victim != nil {
			victim.Raced = true
			return victim, true
		}
		return nil, false
	}

	spawnUplinkPool := func(u *Uplink) {
		workerMu.Lock()
		if _, exists := activePools[u.Interface]; exists {
			workerMu.Unlock()
			return
		}
		poolCtx, poolCancel := context.WithCancel(j.ctx)
		activePools[u.Interface] = poolCancel
		workerMu.Unlock()

		streams := j.store.Get().StreamsPerUplink
		if streams < 1 {
			streams = 4
		}
		if streams > 8 {
			streams = 8
		}
		tr := j.makeTransportForUplink(u, true)
		client := &http.Client{Transport: tr}
		tracker := j.getOrCreateTracker(u)

		for s := 0; s < streams; s++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer func() {
					if tracker.activeSlots.Load() == 0 {
						tr.CloseIdleConnections()
					}
				}()
				consecutiveFails := 0
				for {
					select {
					case <-poolCtx.Done():
						return
					case <-doneCh:
						return
					default:
					}

					// Check daily budget before taking another chunk
					curUplink := j.mgr.GetUplink(u.Interface)
					if curUplink != nil && (curUplink.BudgetExceeded || !curUplink.Enabled) {
						return
					}

					chunk, isRace := nextChunk(u.Interface)
					if chunk == nil {
						// Brief sleep in case an in-flight chunk fails and gets re-queued
						select {
						case <-poolCtx.Done():
							return
						case <-doneCh:
							return
						case <-time.After(200 * time.Millisecond):
						}
						j.mu.Lock()
						allDone := j.doneChunks >= len(j.chunks)
						j.mu.Unlock()
						if allDone {
							finishAll()
							return
						}
						continue
					}

					tracker.activeSlots.Add(1)
					err := j.downloadChunk(poolCtx, client, u, tracker, targetURL, targetHost, origHost, chunk, isRace)
					tracker.activeSlots.Add(-1)

					if err == nil {
						consecutiveFails = 0
						j.mu.Lock()
						allDone := j.doneChunks >= len(j.chunks)
						doneNow := j.doneChunks
						j.mu.Unlock()
						if doneNow%4 == 0 {
							saveCheckpoint()
						}
						if allDone {
							finishAll()
							return
						}
					} else {
						if errors.Is(err, errRangeNotSupported) {
							e := err
							fallbackErr.CompareAndSwap(nil, &e)
							finishAll()
							return
						}
						if !isRace {
							j.mu.Lock()
							if chunk.State == chunkInFlight && chunk.OwnerIface == u.Interface {
								chunk.State = chunkPending
								chunk.OwnerIface = ""
								chunk.Raced = false
								chunk.BytesRead = 0
							}
							j.mu.Unlock()
						} else {
							j.mu.Lock()
							chunk.Raced = false
							j.mu.Unlock()
						}
						consecutiveFails++
						backoff := time.Duration(consecutiveFails) * 400 * time.Millisecond
						if backoff > 3*time.Second {
							backoff = 3 * time.Second
						}
						select {
						case <-poolCtx.Done():
							return
						case <-doneCh:
							return
						case <-time.After(backoff):
						}
						if consecutiveFails >= 8 {
							// Yield this worker if the uplink keeps failing
							return
						}
					}
				}
			}()
		}
	}

	// Sync active uplink worker pools initially AND on live hot-plug events!
	syncPools := func() {
		ups := j.eligibleUplinks(targetHost)
		want := map[string]*Uplink{}
		for _, u := range ups {
			want[u.Interface] = u
		}
		workerMu.Lock()
		for iface, cancelFn := range activePools {
			if _, keep := want[iface]; !keep {
				log.Printf("[download %s] uplink %s removed mid-download; redistributing chunks", j.id, iface)
				cancelFn()
				delete(activePools, iface)
			}
		}
		workerMu.Unlock()
		for _, u := range ups {
			spawnUplinkPool(u)
		}
	}

	subCh, unsub := j.mgr.Subscribe()
	defer unsub()

	syncPools()

	// Hot-plug coordinator goroutine: immediately spawns workers when a new phone is plugged in mid-download!
	coordDone := make(chan struct{})
	go func() {
		defer close(coordDone)
		ticker := time.NewTicker(1 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-j.ctx.Done():
				return
			case <-doneCh:
				return
			case <-subCh:
				syncPools()
			case <-ticker.C:
				if j.onUpdate != nil {
					j.onUpdate()
				}
				j.mu.Lock()
				allDone := j.doneChunks >= len(j.chunks)
				j.mu.Unlock()
				if allDone {
					finishAll()
					return
				}
				// Ensure at least one pool is running if any uplink came back
				workerMu.Lock()
				poolCount := len(activePools)
				workerMu.Unlock()
				if poolCount == 0 {
					syncPools()
				}
			}
		}
	}()

	wg.Wait()
	finishAll()
	<-coordDone

	if j.ctx.Err() != nil {
		saveCheckpoint()
		return j.ctx.Err()
	}
	if fe := fallbackErr.Load(); fe != nil && errors.Is(*fe, errRangeNotSupported) {
		_ = f.Close()
		j.file = nil
		return j.runSingleStream(targetURL, total)
	}

	j.mu.Lock()
	allDone := j.doneChunks >= len(j.chunks)
	j.mu.Unlock()
	if !allDone {
		saveCheckpoint()
		return errors.New("download incomplete: all uplinks exhausted")
	}
	return f.Sync()
}

var errRangeNotSupported = errors.New("server returned 200 instead of 206")

func (j *DownloadJob) downloadChunk(
	parentCtx context.Context,
	client *http.Client,
	u *Uplink,
	tracker *uplinkTracker,
	targetURL, targetHost, origHost string,
	chunk *chunkInfo,
	isRace bool,
) error {
	cctx, cancel := context.WithCancel(parentCtx)
	defer cancel()

	if !isRace {
		j.mu.Lock()
		chunk.Cancel = cancel
		j.mu.Unlock()
	}

	req, err := http.NewRequestWithContext(cctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return err
	}
	j.applyHeaders(req, targetHost, origHost)
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", chunk.Start, chunk.End))

	startTime := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusOK {
		return errRangeNotSupported
	}
	if resp.StatusCode != http.StatusPartialContent {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}

	expected := chunk.End - chunk.Start + 1
	// Stall watchdog: cancel if no bytes received for 10 seconds
	var lastActivity atomic.Int64
	lastActivity.Store(time.Now().UnixNano())
	watchDone := make(chan struct{})
	go func() {
		t := time.NewTicker(2 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-watchDone:
				return
			case <-cctx.Done():
				return
			case <-t.C:
				if time.Since(time.Unix(0, lastActivity.Load())) > 10*time.Second {
					cancel()
					return
				}
			}
		}
	}()
	defer close(watchDone)

	buf := make([]byte, 64*1024)
	var written int64
	// For raced chunks, buffer into memory first if small or write safely only if not yet done
	var raceBuf []byte
	if isRace {
		raceBuf = make([]byte, 0, expected)
	}

	for written < expected {
		// Check if another racer already completed this chunk
		j.mu.Lock()
		alreadyDone := chunk.State == chunkDone
		j.mu.Unlock()
		if alreadyDone {
			return nil
		}

		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			lastActivity.Store(time.Now().UnixNano())
			rem := expected - written
			if int64(n) > rem {
				n = int(rem)
			}
			// Enforce per-uplink speed limit if configured
			if policy := j.store.UplinkPolicy(u.Interface); policy.SpeedLimitMBps > 0 {
				if lerr := j.limiters.Get(u.Interface, policy.SpeedLimitMBps).Wait(cctx, n); lerr != nil {
					return lerr
				}
			}

			if isRace {
				raceBuf = append(raceBuf, buf[:n]...)
			} else {
				if _, werr := j.file.WriteAt(buf[:n], chunk.Start+written); werr != nil {
					return werr
				}
				j.downloaded.Add(int64(n))
			}
			written += int64(n)
			tracker.bytes.Add(int64(n))
			j.mgr.RecordBytes(u.Interface, int64(n))

			if !isRace {
				j.mu.Lock()
				chunk.BytesRead = written
				j.mu.Unlock()
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			// Roll back non-race partial progress only if a race winner hasn't already finalized this chunk
			if !isRace && written > 0 {
				j.mu.Lock()
				alreadyDone := chunk.State == chunkDone
				j.mu.Unlock()
				if !alreadyDone {
					j.downloaded.Add(-written)
				}
			}
			return rerr
		}
	}

	if written != expected {
		if !isRace && written > 0 {
			j.mu.Lock()
			alreadyDone := chunk.State == chunkDone
			j.mu.Unlock()
			if !alreadyDone {
				j.downloaded.Add(-written)
			}
		}
		return fmt.Errorf("short chunk read: got %d, want %d", written, expected)
	}

	elapsed := time.Since(startTime).Seconds()
	if elapsed > 0.05 {
		j.mgr.RecordThroughput(u.Interface, float64(written)/elapsed)
	}

	j.mu.Lock()
	if chunk.State == chunkDone {
		j.mu.Unlock()
		return nil
	}
	if isRace {
		// Winner of tail race! Cancel slow original owner and write full chunk cleanly
		prevRead := chunk.BytesRead
		if chunk.Cancel != nil {
			chunk.Cancel()
		}
		if _, werr := j.file.WriteAt(raceBuf, chunk.Start); werr != nil {
			j.mu.Unlock()
			return werr
		}
		j.downloaded.Add(expected - prevRead)
	}
	chunk.State = chunkDone
	chunk.OwnerIface = u.Interface
	j.doneChunks++
	j.mu.Unlock()
	return nil
}

func (j *DownloadJob) notifyComplete() {
	snap := j.Snapshot()
	var parts []string
	for _, u := range snap.Uplinks {
		if u.Bytes > 0 {
			parts = append(parts, fmt.Sprintf("%s (%s)", u.Label, formatBytesHuman(u.Bytes)))
		}
	}
	body := fmt.Sprintf("%s — %s at %s/s", snap.Filename, formatBytesHuman(snap.TotalBytes), formatBytesHuman(int64(snap.AvgBytesPerSec)))
	if len(parts) > 1 {
		body += "\nPooled: " + strings.Join(parts, " + ")
	}
	_ = exec.Command("notify-send", "-a", "Neko Multi-Link", "-i", "folder-download", "Download Complete", body).Start()
}

func formatBytesHuman(b int64) string {
	switch {
	case b >= 1024*1024*1024:
		return fmt.Sprintf("%.2f GB", float64(b)/(1024*1024*1024))
	case b >= 1024*1024:
		return fmt.Sprintf("%.1f MB", float64(b)/(1024*1024))
	case b >= 1024:
		return fmt.Sprintf("%.1f KB", float64(b)/1024)
	default:
		return fmt.Sprintf("%d B", b)
	}
}
