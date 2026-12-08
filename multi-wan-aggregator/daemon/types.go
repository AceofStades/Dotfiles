package main

import "time"

type UplinkKind string

const (
	KindEthernet  UplinkKind = "ethernet"
	KindUSBTether UplinkKind = "usb-tether"
	KindWiFi      UplinkKind = "wifi"
	KindWWAN      UplinkKind = "wwan"
)

type UplinkConfig struct {
	Enabled         *bool   `json:"enabled,omitempty"`
	SpeedLimitMBps  float64 `json:"speedLimitMBps,omitempty"`  // 0 = unlimited
	DailyBudgetGB   float64 `json:"dailyBudgetGB,omitempty"`   // 0 = unlimited
	ForceIndependent bool   `json:"forceIndependent,omitempty"`
}

type Config struct {
	Enabled             bool                    `json:"enabled"`
	IncludeWifi         bool                    `json:"includeWifi"`
	AutoIntercept       bool                    `json:"autoIntercept"`
	MinInterceptBytes   int64                   `json:"minInterceptBytes"`
	StreamsPerUplink    int                     `json:"streamsPerUplink"`
	DefaultDownloadDir  string                  `json:"defaultDownloadDir"`
	APIAddr             string                  `json:"apiAddr"`
	HTTPProxyAddr       string                  `json:"httpProxyAddr"`
	AutoProxyAddr       string                  `json:"autoProxyAddr"`
	SOCKSStripedAddr    string                  `json:"socksStripedAddr"`
	SOCKSStickyAddr     string                  `json:"socksStickyAddr"`
	SyncSystemProxy     bool                    `json:"syncSystemProxy"`
	Uplinks             map[string]UplinkConfig `json:"uplinks"`
}

type DailyUsage struct {
	Date  string           `json:"date"`
	Bytes map[string]int64 `json:"bytes"`
}

type Uplink struct {
	Interface        string     `json:"interface"`
	ConnectionName   string     `json:"connectionName"`
	ConnectionUUID   string     `json:"connectionUuid"`
	Label            string     `json:"label"`
	Kind             UplinkKind `json:"kind"`
	Driver           string     `json:"driver"`
	TableID          int        `json:"tableId"`
	Metric           int        `json:"metric"`
	IPv4             string     `json:"ipv4,omitempty"`
	IPv4Subnet       string     `json:"ipv4Subnet,omitempty"`
	IPv4Gateway      string     `json:"ipv4Gateway,omitempty"`
	IPv6             string     `json:"ipv6,omitempty"`
	IPv6Prefix       string     `json:"ipv6Prefix,omitempty"`
	IPv6Gateway      string     `json:"ipv6Gateway,omitempty"`
	GatewayMAC       string     `json:"gatewayMac,omitempty"`
	PolicyRouted     bool       `json:"policyRouted"`
	V4Healthy        bool       `json:"v4Healthy"`
	V6Healthy        bool       `json:"v6Healthy"`
	V4PublicIP       string     `json:"v4PublicIp,omitempty"`
	V6PublicIP       string     `json:"v6PublicIp,omitempty"`
	V4LatencyMs      float64    `json:"v4LatencyMs,omitempty"`
	V6LatencyMs      float64    `json:"v6LatencyMs,omitempty"`
	Enabled          bool       `json:"enabled"`
	Active           bool       `json:"active"`
	DuplicateOf      string     `json:"duplicateOf,omitempty"`
	StatusReason     string     `json:"statusReason,omitempty"`
	SpeedLimitMBps   float64    `json:"speedLimitMBps,omitempty"`
	DailyBudgetGB    float64    `json:"dailyBudgetGB,omitempty"`
	BudgetExceeded   bool       `json:"budgetExceeded"`
	DailyBytes       int64      `json:"dailyBytes"`
	SessionBytes     int64      `json:"sessionBytes"`
	RxBytesPerSec    float64    `json:"rxBytesPerSec"`
	TxBytesPerSec    float64    `json:"txBytesPerSec"`
	EwmaBytesPerSec  float64    `json:"ewmaBytesPerSec"`
	ActiveConns      int64      `json:"activeConns"`
	LastProbeAt      int64      `json:"lastProbeAt,omitempty"`
}

func (u *Uplink) Healthy() bool {
	return u.V4Healthy || u.V6Healthy
}

func (u *Uplink) FamilyBadge() string {
	switch {
	case u.V4Healthy && u.V6Healthy:
		return "v4+v6"
	case u.V6Healthy:
		return "v6"
	case u.V4Healthy:
		return "v4"
	default:
		return "offline"
	}
}

type DownloadRequest struct {
	URL           string            `json:"url"`
	Output        string            `json:"output,omitempty"`
	Filename      string            `json:"filename,omitempty"`
	Headers       map[string]string `json:"headers,omitempty"`
	Uplinks       []string          `json:"uplinks,omitempty"`
	ResumePartial bool              `json:"resumePartial,omitempty"`
}

type DownloadUplinkProgress struct {
	Interface   string  `json:"interface"`
	Label       string  `json:"label"`
	Bytes       int64   `json:"bytes"`
	BytesPerSec float64 `json:"bytesPerSec"`
	ActiveSlots int     `json:"activeSlots"`
}

type DownloadSnapshot struct {
	ID              string                   `json:"id"`
	URL             string                   `json:"url"`
	FinalURL        string                   `json:"finalUrl,omitempty"`
	OutputPath      string                   `json:"outputPath"`
	Filename        string                   `json:"filename"`
	State           string                   `json:"state"` // probing, running, paused, completed, failed, cancelled
	Error           string                   `json:"error,omitempty"`
	TotalBytes      int64                    `json:"totalBytes"`
	DownloadedBytes int64                    `json:"downloadedBytes"`
	Progress        float64                  `json:"progress"`
	BytesPerSec     float64                  `json:"bytesPerSec"`
	AvgBytesPerSec  float64                  `json:"avgBytesPerSec"`
	ETASeconds      float64                  `json:"etaSeconds"`
	Chunked         bool                     `json:"chunked"`
	TotalChunks     int                      `json:"totalChunks"`
	DoneChunks      int                      `json:"doneChunks"`
	StartedAt       int64                    `json:"startedAt"`
	FinishedAt      int64                    `json:"finishedAt,omitempty"`
	Uplinks         []DownloadUplinkProgress `json:"uplinks"`
}

type SpeedtestLinkResult struct {
	Interface string  `json:"interface"`
	Label     string  `json:"label"`
	Family    string  `json:"family"`
	Mbps      float64 `json:"mbps"`
	Bytes     int64   `json:"bytes"`
	Seconds   float64 `json:"seconds"`
	Error     string  `json:"error,omitempty"`
}

type SpeedtestResult struct {
	StartedAt       int64                 `json:"startedAt"`
	FinishedAt      int64                 `json:"finishedAt"`
	PerUplink       []SpeedtestLinkResult `json:"perUplink"`
	CombinedMbps    float64               `json:"combinedMbps"`
	CombinedBytes   int64                 `json:"combinedBytes"`
	CombinedSeconds float64               `json:"combinedSeconds"`
	SumSingleMbps   float64               `json:"sumSingleMbps"`
	EfficiencyPct   float64               `json:"efficiencyPct"`
}

type StatusSnapshot struct {
	UpdatedAt         int64              `json:"updatedAt"`
	Enabled           bool               `json:"enabled"`
	IncludeWifi       bool               `json:"includeWifi"`
	AutoIntercept     bool               `json:"autoIntercept"`
	MinInterceptBytes int64              `json:"minInterceptBytes"`
	ActiveUplinkCount int                `json:"activeUplinkCount"`
	TotalUplinkCount  int                `json:"totalUplinkCount"`
	Aggregating       bool               `json:"aggregating"`
	CombinedRxRate    float64            `json:"combinedRxRate"`
	CombinedTxRate    float64            `json:"combinedTxRate"`
	APIAddr           string             `json:"apiAddr"`
	HTTPProxyAddr     string             `json:"httpProxyAddr"`
	AutoProxyAddr     string             `json:"autoProxyAddr"`
	SOCKSStripedAddr  string             `json:"socksStripedAddr"`
	SOCKSStickyAddr   string             `json:"socksStickyAddr"`
	Uplinks           []*Uplink          `json:"uplinks"`
	Downloads         []DownloadSnapshot `json:"downloads"`
	LastSpeedtest     *SpeedtestResult   `json:"lastSpeedtest,omitempty"`
}

func nowMillis() int64 {
	return time.Now().UnixMilli()
}
