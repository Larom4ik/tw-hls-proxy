package sysproxy

import (
	"path/filepath"
	"testing"
	"time"
)

func TestIsOwnPACURL(t *testing.T) {
	own := []string{
		"http://127.0.0.1:1085/proxy.pac",
		"http://127.0.0.1:1085/proxy.pac?v=1700000000",
		"HTTP://LOCALHOST:1085/proxy.pac",
	}
	for _, u := range own {
		if !IsOwnPACURL(u) {
			t.Errorf("expected IsOwnPACURL(%q) = true", u)
		}
	}

	other := []string{
		"",
		"http://corp.internal/proxy.pac",
		"https://example.com/wpad.dat",
		"http://127.0.0.1:1085/other",
	}
	for _, u := range other {
		if IsOwnPACURL(u) {
			t.Errorf("expected IsOwnPACURL(%q) = false", u)
		}
	}
}

func TestStatePersistenceRoundTrip(t *testing.T) {
	dir := t.TempDir()
	mgr := NewManager(filepath.Join(dir, "state.json"))

	st, err := mgr.LoadState()
	if err != nil || st != nil {
		t.Fatalf("expected nil state when missing, got st=%+v err=%v", st, err)
	}

	want := BackupState{
		Active:                true,
		PACURL:                "http://127.0.0.1:1085/proxy.pac?v=1",
		HadAutoConfigURL:      true,
		PreviousAutoConfigURL: "http://corp.example/wpad.pac",
		UpdatedAt:             time.Now().UTC().Truncate(time.Second),
	}
	if err := mgr.saveState(want); err != nil {
		t.Fatalf("saveState failed: %v", err)
	}

	got, err := mgr.LoadState()
	if err != nil || got == nil {
		t.Fatalf("LoadState failed: st=%+v err=%v", got, err)
	}
	if got.PreviousAutoConfigURL != want.PreviousAutoConfigURL || !got.HadAutoConfigURL || !got.Active {
		t.Fatalf("state mismatch: got=%+v want=%+v", *got, want)
	}

	mgr.removeState()
	st, err = mgr.LoadState()
	if err != nil || st != nil {
		t.Fatalf("expected nil state after remove, got st=%+v err=%v", st, err)
	}
}
