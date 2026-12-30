package config

import (
	"testing"

	"github.com/luojiego/winc-wakatime/internal/protocol"
)

func TestStoreUpdatesAndWorkspace(t *testing.T) {
	s := NewStore()
	snap := s.Snapshot()
	if !snap.StatusBar || snap.Debug || snap.PluginUA() != "winc/0.4.0 winc-wakatime/0.1.0" {
		t.Fatalf("unexpected defaults: %+v", snap)
	}

	s.SetWincVersion("0.4.2")
	s.SetAPIKey("  waka_abc  ")
	s.UpdateFromMap(map[string]any{
		"cliPath":   " /usr/local/bin/wakatime-cli ",
		"statusBar": false,
		"debug":     true,
	})

	wsPath := "/Users/dev/projects/my-app/"
	s.UpdateWorkspace(&protocol.Location{Path: &wsPath})

	snap = s.Snapshot()
	if snap.APIKey != "waka_abc" {
		t.Fatalf("expected trimmed APIKey, got %q", snap.APIKey)
	}
	if snap.CLIPath != "/usr/local/bin/wakatime-cli" {
		t.Fatalf("unexpected CLIPath: %q", snap.CLIPath)
	}
	if snap.StatusBar || !snap.Debug {
		t.Fatalf("unexpected flags: statusBar=%v debug=%v", snap.StatusBar, snap.Debug)
	}
	if snap.AlternateProject != "my-app" {
		t.Fatalf("expected AlternateProject my-app, got %q", snap.AlternateProject)
	}
	if snap.PluginUA() != "winc/0.4.2 winc-wakatime/0.1.0" {
		t.Fatalf("unexpected PluginUA: %q", snap.PluginUA())
	}

	// Remote workspace should clear AlternateProject for local-only v1.
	s.UpdateWorkspace(&protocol.Location{Remote: &protocol.RemoteLocation{Host: "prod", Path: "/srv/app"}})
	if got := s.Snapshot().AlternateProject; got != "" {
		t.Fatalf("expected empty AlternateProject for remote workspace, got %q", got)
	}
}
