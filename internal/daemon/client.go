package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"tw-hls-proxy/internal/config"
)

// Client communicates with a running local Tray Daemon over its authenticated loopback API.
type Client struct {
	infoPath string
	httpCli  *http.Client
}

func NewClient(configDir string) *Client {
	return &Client{
		infoPath: filepath.Join(configDir, config.DaemonInfoFileName),
		httpCli: &http.Client{
			Timeout: 35 * time.Second,
			Transport: &http.Transport{
				Proxy: nil, // Never route localhost daemon control through system PAC!
			},
		},
	}
}

func (c *Client) loadInfo() (*Info, error) {
	data, err := os.ReadFile(c.infoPath)
	if err != nil {
		return nil, err
	}
	var info Info
	if err := json.Unmarshal(data, &info); err != nil {
		return nil, err
	}
	if info.ControlAddr == "" || info.Token == "" {
		return nil, errors.New("некорректный daemon.json")
	}
	return &info, nil
}

// Alive reports whether the background Tray Daemon is currently reachable.
func (c *Client) Alive() bool {
	ctx, cancel := context.WithTimeout(context.Background(), 600*time.Millisecond)
	defer cancel()
	_, err := c.Status(ctx)
	return err == nil
}

// EnsureRunning verifies the Tray Daemon is alive or spawns a detached background instance.
func (c *Client) EnsureRunning(exePath string) error {
	if c.Alive() {
		return nil
	}
	// Remove stale daemon.json if previous process died abruptly.
	_ = os.Remove(c.infoPath)

	if err := SpawnDaemon(exePath); err != nil {
		return fmt.Errorf("не удалось запустить фоновый демон трея: %w", err)
	}

	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		if c.Alive() {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return errors.New("фоновый демон трея не ответил вовремя")
}

func (c *Client) Status(ctx context.Context) (*StatusResponse, error) {
	info, err := c.loadInfo()
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+info.ControlAddr+"/api/status", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-Control-Token", info.Token)
	resp, err := c.httpCli.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("daemon status HTTP %d", resp.StatusCode)
	}
	var st StatusResponse
	if err := json.NewDecoder(resp.Body).Decode(&st); err != nil {
		return nil, err
	}
	return &st, nil
}

func (c *Client) postAction(ctx context.Context, path string, payload any) (*ActionResponse, error) {
	info, err := c.loadInfo()
	if err != nil {
		return nil, err
	}
	var body io.Reader
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+info.ControlAddr+path, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-Control-Token", info.Token)
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.httpCli.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var ar ActionResponse
	if err := json.NewDecoder(resp.Body).Decode(&ar); err != nil {
		return nil, fmt.Errorf("ошибка ответа демона (HTTP %d): %w", resp.StatusCode, err)
	}
	return &ar, nil
}

func (c *Client) Start(ctx context.Context) (*ActionResponse, error) {
	return c.postAction(ctx, "/api/start", nil)
}

func (c *Client) Pause(ctx context.Context) (*ActionResponse, error) {
	return c.postAction(ctx, "/api/pause", nil)
}

func (c *Client) SetProfile(ctx context.Context, profile string) (*ActionResponse, error) {
	return c.postAction(ctx, "/api/profile", SetProfileRequest{Profile: profile})
}

func (c *Client) SetMode(ctx context.Context, mode, upstream string) (*ActionResponse, error) {
	return c.postAction(ctx, "/api/mode", SetModeRequest{Mode: mode, Upstream: upstream})
}

func (c *Client) SetSettings(ctx context.Context, req SetSettingsRequest) (*ActionResponse, error) {
	return c.postAction(ctx, "/api/settings", req)
}

func (c *Client) RotateNode(ctx context.Context) (*ActionResponse, error) {
	return c.postAction(ctx, "/api/node/rotate", nil)
}

func (c *Client) SelectNode(ctx context.Context, index int) (*ActionResponse, error) {
	return c.postAction(ctx, "/api/node/select", SelectNodeRequest{Index: index})
}

func (c *Client) RefreshPool(ctx context.Context) (*ActionResponse, error) {
	return c.postAction(ctx, "/api/node/refresh", nil)
}

func (c *Client) EmergencyReset(ctx context.Context) (*ActionResponse, error) {
	return c.postAction(ctx, "/api/reset-proxy", nil)
}

func (c *Client) Shutdown(ctx context.Context) (*ActionResponse, error) {
	return c.postAction(ctx, "/api/shutdown", nil)
}
