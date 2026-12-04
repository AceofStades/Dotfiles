package main

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"
)

type APIServer struct {
	daemon     *Daemon
	uiActiveTo atomic.Int64 // unix millis until UI stops requesting 1s sampling
}

func NewAPIServer(d *Daemon) *APIServer {
	return &APIServer{daemon: d}
}

func (a *APIServer) UIActive() bool {
	return time.Now().UnixMilli() < a.uiActiveTo.Load()
}

func (a *APIServer) Start(ctx context.Context) error {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/status", a.handleStatus)
	mux.HandleFunc("/api/toggle", a.handleToggle)
	mux.HandleFunc("/api/wifi", a.handleWifi)
	mux.HandleFunc("/api/config", a.handleConfig)
	mux.HandleFunc("/api/uplink", a.handleUplink)
	mux.HandleFunc("/api/refresh", a.handleRefresh)
	mux.HandleFunc("/api/downloads", a.handleDownloads)
	mux.HandleFunc("/api/downloads/", a.handleDownloadByID)
	mux.HandleFunc("/api/stream", a.handleStream)
	mux.HandleFunc("/api/speedtest", a.handleSpeedtest)
	mux.HandleFunc("/api/ui-heartbeat", a.handleUIHeartbeat)

	handler := corsMiddleware(mux)

	cfg := a.daemon.store.Get()
	tcpLn, err := net.Listen("tcp", cfg.APIAddr)
	if err != nil {
		return err
	}

	sockPath := filepath.Join(runtimeDir(), "aggregate.sock")
	_ = os.MkdirAll(filepath.Dir(sockPath), 0o755)
	_ = os.Remove(sockPath)
	unixLn, err := net.Listen("unix", sockPath)
	if err != nil {
		_ = tcpLn.Close()
		return err
	}
	_ = os.Chmod(sockPath, 0o600)

	srvTCP := &http.Server{Handler: handler, ReadHeaderTimeout: 10 * time.Second}
	srvUnix := &http.Server{Handler: handler, ReadHeaderTimeout: 10 * time.Second}

	go func() {
		<-ctx.Done()
		_ = srvTCP.Close()
		_ = srvUnix.Close()
		_ = os.Remove(sockPath)
	}()
	go func() { _ = srvTCP.Serve(tcpLn) }()
	go func() { _ = srvUnix.Serve(unixLn) }()
	return nil
}

func corsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		if strings.HasPrefix(origin, "moz-extension://") || strings.HasPrefix(origin, "chrome-extension://") || origin == "" {
			if origin != "" {
				w.Header().Set("Access-Control-Allow-Origin", origin)
			}
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
			w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
		}
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, code int, err error) {
	writeJSON(w, code, map[string]string{"error": err.Error()})
}

func (a *APIServer) handleStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, a.daemon.BuildStatus())
}

func (a *APIServer) handleUIHeartbeat(w http.ResponseWriter, r *http.Request) {
	a.uiActiveTo.Store(time.Now().Add(8 * time.Second).UnixMilli())
	a.daemon.PublishState()
	a.daemon.WakePublisher()
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (a *APIServer) handleToggle(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, errors.New("POST required"))
		return
	}
	var body struct {
		Enabled *bool `json:"enabled"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	var next bool
	_ = a.daemon.store.Update(func(c *Config) {
		if body.Enabled != nil {
			c.Enabled = *body.Enabled
		} else {
			c.Enabled = !c.Enabled
		}
		next = c.Enabled
	})
	_ = a.daemon.uplinks.Sync(r.Context(), false)
	a.daemon.PublishState()
	writeJSON(w, http.StatusOK, map[string]any{"enabled": next, "status": a.daemon.BuildStatus()})
}

func (a *APIServer) handleWifi(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, errors.New("POST required"))
		return
	}
	var body struct {
		IncludeWifi *bool `json:"includeWifi"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	var next bool
	_ = a.daemon.store.Update(func(c *Config) {
		if body.IncludeWifi != nil {
			c.IncludeWifi = *body.IncludeWifi
		} else {
			c.IncludeWifi = !c.IncludeWifi
		}
		next = c.IncludeWifi
	})
	_ = a.daemon.uplinks.Sync(r.Context(), false)
	a.daemon.PublishState()
	writeJSON(w, http.StatusOK, map[string]any{"includeWifi": next, "status": a.daemon.BuildStatus()})
}

func (a *APIServer) handleStream(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeError(w, http.StatusMethodNotAllowed, errors.New("GET required"))
		return
	}
	targetURL := strings.TrimSpace(r.URL.Query().Get("url"))
	if targetURL == "" {
		writeError(w, http.StatusBadRequest, errors.New("url query parameter is required"))
		return
	}
	headers := map[string]string{}
	for _, k := range []string{"User-Agent", "Referer", "Cookie", "Authorization"} {
		if v := r.Header.Get(k); v != "" {
			headers[k] = v
		}
	}
	a.daemon.proxy.activeConns.Add(1)
	defer a.daemon.proxy.activeConns.Add(-1)
	_ = StreamMultiLink(r.Context(), w, targetURL, headers, a.daemon.uplinks, a.daemon.dialer, a.daemon.store, a.daemon.limiters)
}

func (a *APIServer) handleConfig(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		writeJSON(w, http.StatusOK, a.daemon.store.Get())
		return
	}
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, errors.New("GET or POST required"))
		return
	}
	var patch struct {
		Enabled            *bool   `json:"enabled"`
		IncludeWifi        *bool   `json:"includeWifi"`
		AutoIntercept      *bool   `json:"autoIntercept"`
		MinInterceptBytes  *int64  `json:"minInterceptBytes"`
		StreamsPerUplink   *int    `json:"streamsPerUplink"`
		DefaultDownloadDir *string `json:"defaultDownloadDir"`
	}
	if err := json.NewDecoder(r.Body).Decode(&patch); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	_ = a.daemon.store.Update(func(c *Config) {
		if patch.Enabled != nil {
			c.Enabled = *patch.Enabled
		}
		if patch.IncludeWifi != nil {
			c.IncludeWifi = *patch.IncludeWifi
		}
		if patch.AutoIntercept != nil {
			c.AutoIntercept = *patch.AutoIntercept
		}
		if patch.MinInterceptBytes != nil && *patch.MinInterceptBytes >= 0 {
			c.MinInterceptBytes = *patch.MinInterceptBytes
		}
		if patch.StreamsPerUplink != nil && *patch.StreamsPerUplink >= 1 && *patch.StreamsPerUplink <= 8 {
			c.StreamsPerUplink = *patch.StreamsPerUplink
		}
		if patch.DefaultDownloadDir != nil && *patch.DefaultDownloadDir != "" {
			c.DefaultDownloadDir = *patch.DefaultDownloadDir
		}
	})
	_ = a.daemon.uplinks.Sync(r.Context(), false)
	a.daemon.PublishState()
	writeJSON(w, http.StatusOK, a.daemon.store.Get())
}

func (a *APIServer) handleUplink(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, errors.New("POST required"))
		return
	}
	var req struct {
		Interface        string   `json:"interface"`
		Enabled          *bool    `json:"enabled"`
		Toggle           bool     `json:"toggle"`
		SpeedLimitMBps   *float64 `json:"speedLimitMBps"`
		DailyBudgetGB    *float64 `json:"dailyBudgetGB"`
		ForceIndependent *bool    `json:"forceIndependent"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if req.Interface == "" {
		writeError(w, http.StatusBadRequest, errors.New("interface is required"))
		return
	}
	_ = a.daemon.store.Update(func(c *Config) {
		uc := c.Uplinks[req.Interface]
		if req.Toggle {
			cur := true
			if uc.Enabled != nil {
				cur = *uc.Enabled
			}
			next := !cur
			uc.Enabled = &next
		} else if req.Enabled != nil {
			v := *req.Enabled
			uc.Enabled = &v
		}
		if req.SpeedLimitMBps != nil && *req.SpeedLimitMBps >= 0 {
			uc.SpeedLimitMBps = *req.SpeedLimitMBps
		}
		if req.DailyBudgetGB != nil && *req.DailyBudgetGB >= 0 {
			uc.DailyBudgetGB = *req.DailyBudgetGB
		}
		if req.ForceIndependent != nil {
			uc.ForceIndependent = *req.ForceIndependent
		}
		c.Uplinks[req.Interface] = uc
	})
	_ = a.daemon.uplinks.Sync(r.Context(), false)
	a.daemon.PublishState()
	writeJSON(w, http.StatusOK, a.daemon.BuildStatus())
}

func (a *APIServer) handleRefresh(w http.ResponseWriter, r *http.Request) {
	if err := a.daemon.uplinks.Sync(r.Context(), true); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	a.daemon.PublishState()
	writeJSON(w, http.StatusOK, a.daemon.BuildStatus())
}

func (a *APIServer) handleDownloads(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, a.daemon.downloads.Snapshots())
	case http.MethodPost:
		var req DownloadRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}
		snap, err := a.daemon.downloads.Start(req)
		if err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}
		a.daemon.PublishState()
		writeJSON(w, http.StatusCreated, snap)
	default:
		writeError(w, http.StatusMethodNotAllowed, errors.New("GET or POST required"))
	}
}

func (a *APIServer) handleDownloadByID(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/api/downloads/")
	parts := strings.Split(strings.Trim(rest, "/"), "/")
	if len(parts) == 0 || parts[0] == "" {
		writeError(w, http.StatusBadRequest, errors.New("download id required"))
		return
	}
	id := parts[0]
	if len(parts) == 1 && r.Method == http.MethodGet {
		snap, ok := a.daemon.downloads.Get(id)
		if !ok {
			writeError(w, http.StatusNotFound, errors.New("download not found"))
			return
		}
		writeJSON(w, http.StatusOK, snap)
		return
	}
	if len(parts) == 1 && r.Method == http.MethodDelete {
		if err := a.daemon.downloads.Cancel(id); err != nil {
			writeError(w, http.StatusNotFound, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"cancelled": true})
		return
	}
	if len(parts) == 2 && r.Method == http.MethodPost {
		switch parts[1] {
		case "cancel":
			if err := a.daemon.downloads.Cancel(id); err != nil {
				writeError(w, http.StatusNotFound, err)
				return
			}
			writeJSON(w, http.StatusOK, map[string]bool{"cancelled": true})
		case "pause":
			if err := a.daemon.downloads.Pause(id); err != nil {
				writeError(w, http.StatusNotFound, err)
				return
			}
			writeJSON(w, http.StatusOK, map[string]bool{"paused": true})
		case "resume":
			snap, err := a.daemon.downloads.Resume(id)
			if err != nil {
				writeError(w, http.StatusBadRequest, err)
				return
			}
			writeJSON(w, http.StatusOK, snap)
		default:
			writeError(w, http.StatusNotFound, errors.New("unknown action"))
		}
		return
	}
	writeError(w, http.StatusMethodNotAllowed, errors.New("unsupported method"))
}

func (a *APIServer) handleSpeedtest(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		writeJSON(w, http.StatusOK, a.daemon.speedtest.Last())
		return
	}
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, errors.New("GET or POST required"))
		return
	}
	res, err := a.daemon.speedtest.Run(r.Context())
	if err != nil {
		writeError(w, http.StatusConflict, err)
		return
	}
	a.daemon.PublishState()
	writeJSON(w, http.StatusOK, res)
}
