package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"
)

type ConfigStore struct {
	mu         sync.RWMutex
	cfgPath    string
	usagePath  string
	statePath  string
	pidPath    string
	envPath    string
	cfg        Config
	usage      DailyUsage
	dirtyUsage bool
}

func defaultDownloadDir() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return "/tmp"
	}
	return filepath.Join(home, "Downloads")
}

func defaultConfig() Config {
	return Config{
		Enabled:            true,
		IncludeWifi:        true,
		AutoIntercept:      true,
		MinInterceptBytes:  2 * 1024 * 1024, // 2 MiB
		StreamsPerUplink:   4,
		DefaultDownloadDir: defaultDownloadDir(),
		APIAddr:            "127.0.0.1:17420",
		HTTPProxyAddr:      "127.0.0.1:17421",
		AutoProxyAddr:      "127.0.0.1:17424",
		SOCKSStripedAddr:   "127.0.0.1:17422",
		SOCKSStickyAddr:    "127.0.0.1:17423",
		SyncSystemProxy:    true,
		Uplinks:            map[string]UplinkConfig{},
	}
}

func runtimeDir() string {
	if xdg := os.Getenv("XDG_RUNTIME_DIR"); xdg != "" {
		return filepath.Join(xdg, "neko")
	}
	return filepath.Join("/tmp", "neko")
}

func configDir() string {
	if xdg := os.Getenv("XDG_CONFIG_HOME"); xdg != "" {
		return filepath.Join(xdg, "neko")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".config", "neko")
}

func stateDataDir() string {
	if xdg := os.Getenv("XDG_STATE_HOME"); xdg != "" {
		return filepath.Join(xdg, "neko")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".local", "state", "neko")
}

func NewConfigStore() *ConfigStore {
	rt := runtimeDir()
	cs := &ConfigStore{
		cfgPath:   filepath.Join(configDir(), "aggregate.json"),
		usagePath: filepath.Join(stateDataDir(), "aggregate-usage.json"),
		statePath: filepath.Join(rt, "aggregate.json"),
		pidPath:   filepath.Join(rt, "aggregate.pid"),
		envPath:   filepath.Join(rt, "aggregate.env"),
		cfg:       defaultConfig(),
		usage: DailyUsage{
			Date:  time.Now().Format("2006-01-02"),
			Bytes: map[string]int64{},
		},
	}
	cs.load()
	return cs
}

func (cs *ConfigStore) load() {
	if data, err := os.ReadFile(cs.cfgPath); err == nil {
		// Detect whether includeWifi was explicitly set in existing config file
		var rawMap map[string]any
		_ = json.Unmarshal(data, &rawMap)
		var loaded Config
		if json.Unmarshal(data, &loaded) == nil {
			def := defaultConfig()
			if _, hasWifi := rawMap["includeWifi"]; !hasWifi {
				loaded.IncludeWifi = def.IncludeWifi
			}
			if loaded.StreamsPerUplink <= 0 {
				loaded.StreamsPerUplink = def.StreamsPerUplink
			}
			if loaded.DefaultDownloadDir == "" {
				loaded.DefaultDownloadDir = def.DefaultDownloadDir
			}
			if loaded.APIAddr == "" {
				loaded.APIAddr = def.APIAddr
			}
			if loaded.HTTPProxyAddr == "" {
				loaded.HTTPProxyAddr = def.HTTPProxyAddr
			}
			if loaded.AutoProxyAddr == "" {
				loaded.AutoProxyAddr = def.AutoProxyAddr
				loaded.SyncSystemProxy = def.SyncSystemProxy
			}
			if loaded.SOCKSStripedAddr == "" {
				loaded.SOCKSStripedAddr = def.SOCKSStripedAddr
			}
			if loaded.SOCKSStickyAddr == "" {
				loaded.SOCKSStickyAddr = def.SOCKSStickyAddr
			}
			if loaded.Uplinks == nil {
				loaded.Uplinks = map[string]UplinkConfig{}
			}
			cs.cfg = loaded
		}
	} else {
		_ = cs.saveLocked()
	}

	if data, err := os.ReadFile(cs.usagePath); err == nil {
		var u DailyUsage
		if json.Unmarshal(data, &u) == nil && u.Date == time.Now().Format("2006-01-02") {
			if u.Bytes == nil {
				u.Bytes = map[string]int64{}
			}
			cs.usage = u
		}
	}
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, perm); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func (cs *ConfigStore) saveLocked() error {
	data, err := json.MarshalIndent(cs.cfg, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(cs.cfgPath, append(data, '\n'), 0o600)
}

func (cs *ConfigStore) Get() Config {
	cs.mu.RLock()
	defer cs.mu.RUnlock()
	cp := cs.cfg
	cp.Uplinks = make(map[string]UplinkConfig, len(cs.cfg.Uplinks))
	for k, v := range cs.cfg.Uplinks {
		cp.Uplinks[k] = v
	}
	return cp
}

func (cs *ConfigStore) Update(fn func(*Config)) error {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	fn(&cs.cfg)
	if cs.cfg.Uplinks == nil {
		cs.cfg.Uplinks = map[string]UplinkConfig{}
	}
	return cs.saveLocked()
}

func (cs *ConfigStore) UplinkEnabled(iface string) bool {
	cs.mu.RLock()
	defer cs.mu.RUnlock()
	if uc, ok := cs.cfg.Uplinks[iface]; ok && uc.Enabled != nil {
		return *uc.Enabled
	}
	return true
}

func (cs *ConfigStore) UplinkPolicy(iface string) UplinkConfig {
	cs.mu.RLock()
	defer cs.mu.RUnlock()
	return cs.cfg.Uplinks[iface]
}

func (cs *ConfigStore) AddUsage(iface string, n int64) int64 {
	if n <= 0 {
		return cs.GetDailyUsage(iface)
	}
	cs.mu.Lock()
	defer cs.mu.Unlock()
	today := time.Now().Format("2006-01-02")
	if cs.usage.Date != today {
		cs.usage = DailyUsage{Date: today, Bytes: map[string]int64{}}
	}
	cs.usage.Bytes[iface] += n
	cs.dirtyUsage = true
	return cs.usage.Bytes[iface]
}

func (cs *ConfigStore) GetDailyUsage(iface string) int64 {
	cs.mu.RLock()
	defer cs.mu.RUnlock()
	if cs.usage.Date != time.Now().Format("2006-01-02") {
		return 0
	}
	return cs.usage.Bytes[iface]
}

func (cs *ConfigStore) FlushUsage() {
	cs.mu.Lock()
	if !cs.dirtyUsage {
		cs.mu.Unlock()
		return
	}
	cp := DailyUsage{
		Date:  cs.usage.Date,
		Bytes: make(map[string]int64, len(cs.usage.Bytes)),
	}
	for k, v := range cs.usage.Bytes {
		cp.Bytes[k] = v
	}
	cs.dirtyUsage = false
	cs.mu.Unlock()

	if data, err := json.MarshalIndent(cp, "", "  "); err == nil {
		_ = writeFileAtomic(cs.usagePath, append(data, '\n'), 0o600)
	}
}

func (cs *ConfigStore) WriteRuntimeState(snap StatusSnapshot) {
	if data, err := json.Marshal(snap); err == nil {
		_ = writeFileAtomic(cs.statePath, data, 0o644)
	}
}

func (cs *ConfigStore) WritePID() {
	if cs.pidPath == "" {
		return
	}
	_ = writeFileAtomic(cs.pidPath, []byte(strconv.Itoa(os.Getpid())+"\n"), 0o644)
}

func (cs *ConfigStore) WriteRuntimeEnv(httpProxy, socksProxy, noProxy, bashEnv string) {
	if cs.envPath == "" {
		return
	}
	content := fmt.Sprintf(
		"export HTTP_PROXY=%q\nexport HTTPS_PROXY=%q\n"+
			"export http_proxy=%q\nexport https_proxy=%q\n"+
			"export NO_PROXY=%q\nexport no_proxy=%q\nexport BASH_ENV=%q\n",
		httpProxy, httpProxy,
		httpProxy, httpProxy,
		noProxy, noProxy, bashEnv,
	)
	if socksProxy != "" {
		content += fmt.Sprintf("export ALL_PROXY=%q\nexport all_proxy=%q\n", socksProxy, socksProxy)
	}
	_ = writeFileAtomic(cs.envPath, []byte(content), 0o644)
}

func (cs *ConfigStore) RemoveRuntimeState() {
	for _, p := range []string{cs.statePath, cs.pidPath, cs.envPath} {
		if p != "" {
			_ = os.Remove(p)
		}
	}
}
