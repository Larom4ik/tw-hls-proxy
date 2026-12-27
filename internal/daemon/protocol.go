package daemon

import (
	"tw-hls-proxy/internal/proxy"
)

// Info is persisted in pool_configs/daemon.json (0600) while the background daemon is running.
type Info struct {
	PID         int    `json:"pid"`
	ControlAddr string `json:"control_addr"`
	Token       string `json:"token"`
	Version     string `json:"version"`
}

// NodeView is a privacy-safe representation of a healthy AutoPool node (zero raw IPs).
type NodeView struct {
	Index     int    `json:"index"`
	Label     string `json:"label"`
	Country   string `json:"country"`
	Protocol  string `json:"protocol"`
	RTTMs     int64  `json:"rtt_ms"`
	Stability int    `json:"stability"`
	Active    bool   `json:"active"`
}

// StatusResponse is returned by GET /api/status and embedded in action responses.
type StatusResponse struct {
	Version        string              `json:"version"`
	PID            int                 `json:"pid"`
	Running        bool                `json:"running"`
	Paused         bool                `json:"paused"`
	Mode           string              `json:"mode"`
	Profile        string              `json:"profile"`
	ProfileLabel   string              `json:"profile_label"`
	ListenAddr     string              `json:"listen_addr"`
	PACURL         string              `json:"pac_url"`
	PACApplied     bool                `json:"pac_applied"`
	UpstreamMasked string              `json:"upstream_masked,omitempty"`
	BackendDesc    string              `json:"backend_desc"`
	ActiveNode     string              `json:"active_node"`
	ActiveRTTMs    int64               `json:"active_rtt_ms"`
	PoolHealthy    int                 `json:"pool_healthy"`
	PoolRefreshing bool                `json:"pool_refreshing"`
	PoolNodes      []NodeView          `json:"pool_nodes,omitempty"`
	Patterns       []string            `json:"patterns,omitempty"`
	Stats          proxy.StatsSnapshot `json:"stats"`
	RecentLogs     []string            `json:"recent_logs,omitempty"`
	LogPath        string              `json:"log_path"`
	ConfigDir      string              `json:"config_dir"`
	LastError      string              `json:"last_error,omitempty"`
}

// ActionResponse is returned by mutating control API endpoints.
type ActionResponse struct {
	OK      bool           `json:"ok"`
	Message string         `json:"message,omitempty"`
	Error   string         `json:"error,omitempty"`
	Status  StatusResponse `json:"status"`
}

// SetProfileRequest switches between "1080p" (1080p Turbo) and "full" (2K / 4K Full).
type SetProfileRequest struct {
	Profile string `json:"profile"`
}

// SetModeRequest updates connection mode ("auto" or "custom") and optional custom upstream URL.
type SetModeRequest struct {
	Mode     string `json:"mode"`
	Upstream string `json:"upstream,omitempty"`
}

// SelectNodeRequest pins a specific AutoPool node index as primary.
type SelectNodeRequest struct {
	Index int `json:"index"`
}

// SetSettingsRequest updates non-whitelist policy or local listen port.
type SetSettingsRequest struct {
	ListenAddr       string `json:"listen_addr,omitempty"`
	NonWhitelistMode string `json:"non_whitelist_mode,omitempty"`
	PACFailOpen      *bool  `json:"pac_fail_open,omitempty"`
}
