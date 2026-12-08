package main

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

type ProxyServer struct {
	mgr      *UplinkManager
	dialer   *MultiDialer
	store    *ConfigStore
	limiters *LimiterRegistry

	activeConns     atomic.Int64
	lastTrafficNano atomic.Int64
	listeners       []net.Listener
	mu              sync.Mutex
}

var relayBufPool = sync.Pool{
	New: func() any {
		b := make([]byte, 32*1024)
		return &b
	},
}

func NewProxyServer(mgr *UplinkManager, dialer *MultiDialer, store *ConfigStore, limiters *LimiterRegistry) *ProxyServer {
	return &ProxyServer{
		mgr:      mgr,
		dialer:   dialer,
		store:    store,
		limiters: limiters,
	}
}

func (p *ProxyServer) HasActive() bool {
	return p.activeConns.Load() > 0
}

// HasRecentTraffic reports whether actual payload bytes flowed through the proxy
// within the given window (ignoring idle keep-alive tunnels).
func (p *ProxyServer) HasRecentTraffic(window time.Duration) bool {
	ts := p.lastTrafficNano.Load()
	if ts == 0 {
		return false
	}
	return time.Since(time.Unix(0, ts)) < window
}

func (p *ProxyServer) Start(ctx context.Context) error {
	cfg := p.store.Get()

	// 1. HTTP / HTTPS CONNECT proxy (striped across all active uplinks — for CLI, pacman, flatpak, downloaders)
	httpLn, err := net.Listen("tcp", cfg.HTTPProxyAddr)
	if err != nil {
		return fmt.Errorf("listen http proxy %s: %w", cfg.HTTPProxyAddr, err)
	}
	p.trackListener(httpLn)
	httpSrv := &http.Server{
		Handler:           http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { p.handleHTTPProxy(w, r, false) }),
		ReadHeaderTimeout: 30 * time.Second,
	}
	go func() {
		<-ctx.Done()
		_ = httpSrv.Close()
	}()
	go func() {
		if err := httpSrv.Serve(httpLn); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("[proxy] http serve error: %v", err)
		}
	}()

	// 2. Smart Desktop HTTP proxy (stripes CDNs/mirrors/downloads/Flathub/video, stays sticky per host for logins/banking)
	if cfg.AutoProxyAddr != "" {
		autoLn, err := net.Listen("tcp", cfg.AutoProxyAddr)
		if err != nil {
			return fmt.Errorf("listen auto proxy %s: %w", cfg.AutoProxyAddr, err)
		}
		p.trackListener(autoLn)
		autoSrv := &http.Server{
			Handler:           http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { p.handleHTTPProxy(w, r, true) }),
			ReadHeaderTimeout: 30 * time.Second,
		}
		go func() {
			<-ctx.Done()
			_ = autoSrv.Close()
		}()
		go func() {
			if err := autoSrv.Serve(autoLn); err != nil && !errors.Is(err, http.ErrServerClosed) {
				log.Printf("[proxy] auto serve error: %v", err)
			}
		}()
	}

	// 3. SOCKS5 striped proxy (for multi-connection downloaders, torrents, CLI tools)
	socksStripedLn, err := net.Listen("tcp", cfg.SOCKSStripedAddr)
	if err != nil {
		return fmt.Errorf("listen socks5 striped %s: %w", cfg.SOCKSStripedAddr, err)
	}
	p.trackListener(socksStripedLn)
	go p.serveSOCKS5(ctx, socksStripedLn, false)

	// 4. SOCKS5 sticky-host proxy (safe for general web browsing across uplinks)
	socksStickyLn, err := net.Listen("tcp", cfg.SOCKSStickyAddr)
	if err != nil {
		return fmt.Errorf("listen socks5 sticky %s: %w", cfg.SOCKSStickyAddr, err)
	}
	p.trackListener(socksStickyLn)
	go p.serveSOCKS5(ctx, socksStickyLn, true)

	log.Printf("[proxy] listening HTTP=%s AUTO=%s SOCKS5(striped)=%s SOCKS5(sticky)=%s",
		cfg.HTTPProxyAddr, cfg.AutoProxyAddr, cfg.SOCKSStripedAddr, cfg.SOCKSStickyAddr)
	return nil
}

func (p *ProxyServer) trackListener(ln net.Listener) {
	p.mu.Lock()
	p.listeners = append(p.listeners, ln)
	p.mu.Unlock()
}

func (p *ProxyServer) Close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, ln := range p.listeners {
		_ = ln.Close()
	}
}

func (p *ProxyServer) handleHTTPProxy(w http.ResponseWriter, r *http.Request, autoMode bool) {
	p.handleHTTPProxyWithDefault(w, r, autoMode, false)
}

func (p *ProxyServer) handleHTTPProxyWithDefault(w http.ResponseWriter, r *http.Request, autoMode, defaultSticky bool) {
	host := r.Host
	if host == "" && r.URL != nil {
		host = r.URL.Host
	}
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	sticky := defaultSticky || r.Header.Get("X-Neko-Mode") == "sticky"
	if autoMode && r.Header.Get("X-Neko-Mode") == "" {
		// In desktop auto-proxy mode, stripe known CDN/download/mirror/package hosts
		// across every uplink while keeping general websites/auth/banking sticky per host.
		sticky = !isBulkDownloadHost(host)
	}
	if r.Method == http.MethodConnect {
		p.handleHTTPConnect(w, r, sticky)
		return
	}
	p.handleHTTPForward(w, r, sticky)
}

func (p *ProxyServer) handleHTTPConnect(w http.ResponseWriter, r *http.Request, sticky bool) {
	target := r.Host
	if _, _, err := net.SplitHostPort(target); err != nil {
		target = net.JoinHostPort(target, "443")
	}

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	upstream, uplink, release, err := p.dialer.DialBalanced(ctx, target, sticky)
	cancel()
	if err != nil {
		http.Error(w, "upstream dial failed: "+err.Error(), http.StatusBadGateway)
		return
	}

	hijacker, ok := w.(http.Hijacker)
	if !ok {
		release()
		_ = upstream.Close()
		http.Error(w, "hijacking unsupported", http.StatusInternalServerError)
		return
	}
	clientConn, _, err := hijacker.Hijack()
	if err != nil {
		release()
		_ = upstream.Close()
		return
	}

	_, _ = clientConn.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n"))
	p.relay(clientConn, upstream, uplink, release)
}

func (p *ProxyServer) handleHTTPForward(w http.ResponseWriter, r *http.Request, sticky bool) {
	if !r.URL.IsAbs() {
		http.Error(w, "expected absolute proxy URL", http.StatusBadRequest)
		return
	}
	hostOnly := r.URL.Hostname()
	// Transparently split plain HTTP GET downloads into parallel chunks across
	// active uplinks whenever non-sticky and enabled (also enables live hot-plug
	// if a second WAN connects mid-download).
	if !sticky && r.Method == http.MethodGet && r.Header.Get("Range") == "" &&
		r.Header.Get("If-None-Match") == "" && r.Header.Get("If-Modified-Since") == "" &&
		(!p.dialer.bypassLocal || !isLocalOrPrivateTarget(hostOnly)) &&
		p.store.Get().Enabled && len(p.mgr.ActiveUplinks()) >= 1 {
		hdrs := map[string]string{}
		for k, vals := range r.Header {
			if len(vals) > 0 {
				hdrs[k] = vals[0]
			}
		}
		p.activeConns.Add(1)
		defer p.activeConns.Add(-1)
		_ = StreamMultiLink(r.Context(), w, r.URL.String(), hdrs, p.mgr, p.dialer, p.store, p.limiters)
		return
	}

	host := r.URL.Host
	if _, _, err := net.SplitHostPort(host); err != nil {
		if r.URL.Scheme == "https" {
			host = net.JoinHostPort(host, "443")
		} else {
			host = net.JoinHostPort(host, "80")
		}
	}

	var chosen *Uplink
	release := func() {}
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, addr string) (net.Conn, error) {
			conn, u, rel, err := p.dialer.DialBalanced(ctx, addr, sticky)
			chosen = u
			release = rel
			return conn, err
		},
		DisableCompression: true,
	}
	defer func() {
		release()
		tr.CloseIdleConnections()
	}()

	outReq := r.Clone(r.Context())
	outReq.RequestURI = ""
	removeHopByHop(outReq.Header)

	p.activeConns.Add(1)
	defer p.activeConns.Add(-1)

	resp, err := tr.RoundTrip(outReq)
	if err != nil {
		http.Error(w, "upstream error: "+err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	removeHopByHop(resp.Header)
	for k, vals := range resp.Header {
		for _, v := range vals {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)

	start := time.Now()
	n, _ := p.copyAccounted(r.Context(), w, resp.Body, chosen)
	if chosen != nil && n > 512*1024 {
		if dt := time.Since(start).Seconds(); dt > 0.05 {
			p.mgr.RecordThroughput(chosen.Interface, float64(n)/dt)
		}
	}
}

func removeHopByHop(h http.Header) {
	for _, k := range []string{
		"Connection", "Proxy-Connection", "Keep-Alive", "Proxy-Authenticate",
		"Proxy-Authorization", "Te", "Trailers", "Transfer-Encoding", "Upgrade", "X-Neko-Mode",
	} {
		h.Del(k)
	}
}

func (p *ProxyServer) serveSOCKS5(ctx context.Context, ln net.Listener, sticky bool) {
	go func() {
		<-ctx.Done()
		_ = ln.Close()
	}()
	for {
		conn, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			continue
		}
		go p.handleSOCKS5Conn(ctx, conn, sticky)
	}
}

type bufferedConn struct {
	net.Conn
	r       *bufio.Reader
	onClose func()
}

func (b *bufferedConn) Read(p []byte) (int, error) {
	return b.r.Read(p)
}

func (b *bufferedConn) Close() error {
	if b.onClose != nil {
		b.onClose()
	}
	return b.Conn.Close()
}

type singleConnListener struct {
	conn net.Conn
	addr net.Addr
	once sync.Once
	done chan struct{}
}

func newSingleConnListener(conn net.Conn) *singleConnListener {
	return &singleConnListener{
		conn: conn,
		addr: conn.LocalAddr(),
		done: make(chan struct{}),
	}
}

func (l *singleConnListener) Accept() (net.Conn, error) {
	var c net.Conn
	l.once.Do(func() {
		c = l.conn
	})
	if c != nil {
		return c, nil
	}
	<-l.done
	return nil, net.ErrClosed
}

func (l *singleConnListener) Close() error {
	select {
	case <-l.done:
	default:
		close(l.done)
	}
	return nil
}

func (l *singleConnListener) Addr() net.Addr {
	return l.addr
}

func (p *ProxyServer) handleSOCKS5Conn(ctx context.Context, conn net.Conn, sticky bool) {
	br := bufio.NewReader(conn)
	_ = conn.SetDeadline(time.Now().Add(15 * time.Second))

	// If a Chromium/Electron client misparses ALL_PROXY=socks5h:// as an HTTP proxy
	// and sends HTTP/CONNECT here, peek the first byte and serve HTTP cleanly instead
	// of closing the socket with ERR_EMPTY_RESPONSE.
	first, err := br.Peek(1)
	if err != nil {
		_ = conn.Close()
		return
	}
	if first[0] != 0x05 {
		_ = conn.SetDeadline(time.Time{})
		var ln *singleConnListener
		bc := &bufferedConn{
			Conn: conn,
			r:    br,
			onClose: func() {
				if ln != nil {
					_ = ln.Close()
				}
			},
		}
		ln = newSingleConnListener(bc)
		srv := &http.Server{
			Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				p.handleHTTPProxyWithDefault(w, r, false, sticky)
			}),
			ReadHeaderTimeout: 30 * time.Second,
		}
		go func() {
			<-ctx.Done()
			_ = srv.Close()
		}()
		_ = srv.Serve(ln)
		_ = conn.Close()
		return
	}

	// Greeting: VER, NMETHODS, METHODS...
	hdr := make([]byte, 2)
	if _, err := io.ReadFull(br, hdr); err != nil || hdr[0] != 0x05 {
		_ = conn.Close()
		return
	}
	methods := make([]byte, hdr[1])
	if _, err := io.ReadFull(br, methods); err != nil {
		_ = conn.Close()
		return
	}
	// Reply: no authentication required (loopback-only listener)
	if _, err := conn.Write([]byte{0x05, 0x00}); err != nil {
		_ = conn.Close()
		return
	}

	// Request: VER, CMD, RSV, ATYP, DST.ADDR, DST.PORT
	reqHdr := make([]byte, 4)
	if _, err := io.ReadFull(br, reqHdr); err != nil || reqHdr[0] != 0x05 {
		_ = conn.Close()
		return
	}
	if reqHdr[1] != 0x01 { // Only CONNECT supported
		_, _ = conn.Write([]byte{0x05, 0x07, 0x00, 0x01, 0, 0, 0, 0, 0, 0})
		_ = conn.Close()
		return
	}

	var host string
	switch reqHdr[3] {
	case 0x01: // IPv4
		addr := make([]byte, 4)
		if _, err := io.ReadFull(br, addr); err != nil {
			_ = conn.Close()
			return
		}
		host = net.IP(addr).String()
	case 0x03: // Domain name
		lenByte, err := br.ReadByte()
		if err != nil {
			_ = conn.Close()
			return
		}
		dom := make([]byte, lenByte)
		if _, err := io.ReadFull(br, dom); err != nil {
			_ = conn.Close()
			return
		}
		host = string(dom)
	case 0x04: // IPv6
		addr := make([]byte, 16)
		if _, err := io.ReadFull(br, addr); err != nil {
			_ = conn.Close()
			return
		}
		host = net.IP(addr).String()
	default:
		_, _ = conn.Write([]byte{0x05, 0x08, 0x00, 0x01, 0, 0, 0, 0, 0, 0})
		_ = conn.Close()
		return
	}

	portBuf := make([]byte, 2)
	if _, err := io.ReadFull(br, portBuf); err != nil {
		_ = conn.Close()
		return
	}
	port := strconv.Itoa(int(binary.BigEndian.Uint16(portBuf)))
	target := net.JoinHostPort(host, port)

	dctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	upstream, uplink, release, err := p.dialer.DialBalanced(dctx, target, sticky)
	cancel()
	if err != nil {
		_, _ = conn.Write([]byte{0x05, 0x04, 0x00, 0x01, 0, 0, 0, 0, 0, 0})
		_ = conn.Close()
		return
	}

	_ = conn.SetDeadline(time.Time{})
	// Reply: succeeded
	if _, err := conn.Write([]byte{0x05, 0x00, 0x00, 0x01, 0, 0, 0, 0, 0, 0}); err != nil {
		release()
		_ = upstream.Close()
		_ = conn.Close()
		return
	}

	// Drain any buffered bytes from br before relaying
	if br.Buffered() > 0 {
		buffered := make([]byte, br.Buffered())
		if n, _ := br.Read(buffered); n > 0 {
			_, _ = upstream.Write(buffered[:n])
		}
	}
	p.relay(conn, upstream, uplink, release)
}

func (p *ProxyServer) relay(clientConn, upstream net.Conn, uplink *Uplink, release func()) {
	p.activeConns.Add(1)
	defer func() {
		p.activeConns.Add(-1)
		if release != nil {
			release()
		}
		_ = clientConn.Close()
		_ = upstream.Close()
	}()

	start := time.Now()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var wg sync.WaitGroup
	var rxTotal atomic.Int64
	wg.Add(2)

	// upstream -> client (download)
	go func() {
		defer wg.Done()
		n, _ := p.copyAccounted(ctx, clientConn, upstream, uplink)
		rxTotal.Store(n)
		if tc, ok := clientConn.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}
	}()

	// client -> upstream (upload)
	go func() {
		defer wg.Done()
		_, _ = p.copyAccounted(ctx, upstream, clientConn, uplink)
		if tc, ok := upstream.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}
	}()

	wg.Wait()
	if uplink != nil && rxTotal.Load() > 512*1024 {
		if dt := time.Since(start).Seconds(); dt > 0.1 {
			p.mgr.RecordThroughput(uplink.Interface, float64(rxTotal.Load())/dt)
		}
	}
}

func (p *ProxyServer) copyAccounted(ctx context.Context, dst io.Writer, src io.Reader, uplink *Uplink) (int64, error) {
	bp := relayBufPool.Get().(*[]byte)
	buf := *bp
	defer relayBufPool.Put(bp)

	var total int64
	for {
		n, rerr := src.Read(buf)
		if n > 0 {
			p.lastTrafficNano.Store(time.Now().UnixNano())
			if uplink != nil {
				if pol := p.store.UplinkPolicy(uplink.Interface); pol.SpeedLimitMBps > 0 {
					if lerr := p.limiters.Get(uplink.Interface, pol.SpeedLimitMBps).Wait(ctx, n); lerr != nil {
						return total, lerr
					}
				}
			}
			wn, werr := dst.Write(buf[:n])
			total += int64(wn)
			if uplink != nil && wn > 0 {
				p.mgr.RecordBytes(uplink.Interface, int64(wn))
			}
			if werr != nil {
				return total, werr
			}
		}
		if rerr == io.EOF {
			return total, nil
		}
		if rerr != nil {
			return total, rerr
		}
	}
}
