package daemon

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"tw-hls-proxy/internal/config"
)

func TestDaemonControlAPIAuthProfileAndShutdown(t *testing.T) {
	baseDir := t.TempDir()
	ctrl, err := NewController("2.0.0-test", baseDir)
	if err != nil {
		t.Fatalf("NewController failed: %v", err)
	}
	quitCalled := make(chan struct{}, 1)
	ctrl.SetHooks(nil, func() {
		select {
		case quitCalled <- struct{}{}:
		default:
		}
	})

	if err := ctrl.StartControlServer(); err != nil {
		t.Fatalf("StartControlServer failed: %v", err)
	}

	// Verify unauthorized requests are rejected with 401.
	resp, err := http.Get("http://" + ctrl.ControlAddr() + "/api/status")
	if err != nil {
		t.Fatalf("unauthorized GET failed: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 Unauthorized, got %d", resp.StatusCode)
	}

	// Authenticated Client queries status and switches profile.
	cli := NewClient(config.ConfigDir(baseDir))
	if !cli.Alive() {
		t.Fatal("expected daemon client Alive() == true")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	st, err := cli.Status(ctx)
	if err != nil {
		t.Fatalf("Status failed: %v", err)
	}
	if st.Profile != config.ProfileTurbo || !st.Paused {
		t.Fatalf("unexpected initial status: profile=%s paused=%v", st.Profile, st.Paused)
	}

	ar, err := cli.SetProfile(ctx, config.ProfileFull)
	if err != nil || !ar.OK {
		t.Fatalf("SetProfile(full) failed: err=%v ar=%+v", err, ar)
	}
	if ar.Status.Profile != config.ProfileFull || ar.Status.ProfileLabel != "2K / 4K Full" {
		t.Fatalf("unexpected profile after switch: %+v", ar.Status)
	}

	// Shutdown removes daemon.json and triggers quit hook.
	if _, err := cli.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown failed: %v", err)
	}
	select {
	case <-quitCalled:
	case <-time.After(3 * time.Second):
		t.Fatal("expected quit hook to fire on Shutdown")
	}

	infoPath := filepath.Join(config.ConfigDir(baseDir), config.DaemonInfoFileName)
	if _, err := os.Stat(infoPath); !os.IsNotExist(err) {
		t.Fatalf("expected daemon.json to be removed after shutdown, err=%v", err)
	}
}
