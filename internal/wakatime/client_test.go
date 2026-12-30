package wakatime

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/luojiego/winc-wakatime/internal/config"
)

type fakeRunner struct {
	calls []struct {
		bin  string
		args []string
	}
	stdout string
	stderr string
	err    error
}

func (f *fakeRunner) Run(_ context.Context, binary string, args []string) (string, string, error) {
	cp := make([]string, len(args))
	copy(cp, args)
	f.calls = append(f.calls, struct {
		bin  string
		args []string
	}{bin: binary, args: cp})
	return f.stdout, f.stderr, f.err
}

func TestBuildHeartbeatArgsAndRedact(t *testing.T) {
	ts := time.Unix(1700000000, 500000000)
	hb := Heartbeat{
		Entity:           "/Users/dev/project/main.go",
		IsWrite:          true,
		LineNo:           42,
		CursorPos:        10,
		LinesInFile:      120,
		AlternateProject: "project",
		Time:             ts,
	}

	args := BuildHeartbeatArgs(hb, "winc/0.4.0 winc-wakatime/0.1.0", "waka_super_secret", true)
	want := []string{
		"--entity", "/Users/dev/project/main.go",
		"--plugin", "winc/0.4.0 winc-wakatime/0.1.0",
		"--write",
		"--lineno", "42",
		"--cursorpos", "10",
		"--lines-in-file", "120",
		"--alternate-project", "project",
		"--time", "1700000000.500",
		"--key", "waka_super_secret",
		"--verbose",
	}
	if !reflect.DeepEqual(args, want) {
		t.Fatalf("args mismatch:\ngot:  %v\nwant: %v", args, want)
	}

	redacted := RedactArgs(args)
	joined := strings.Join(redacted, " ")
	if strings.Contains(joined, "waka_super_secret") {
		t.Fatalf("secret leaked in redacted args: %s", joined)
	}
	if !strings.Contains(joined, "--key [REDACTED]") {
		t.Fatalf("expected [REDACTED] placeholder, got: %s", joined)
	}
	// Original slice must not be mutated.
	if args[len(args)-2] != "waka_super_secret" {
		t.Fatalf("RedactArgs mutated original args")
	}
}

func TestSendHeartbeatAndToday(t *testing.T) {
	store := config.NewStore()
	store.SetAPIKey("waka_secret_999")
	store.UpdateFromMap(map[string]any{"debug": true})

	var logBuf bytes.Buffer
	logger := config.NewLogger(&logBuf)
	logger.SetDebug(true)

	runner := &fakeRunner{stdout: "2 hrs 15 mins\n"}
	client := &Client{
		store:   store,
		logger:  logger,
		runner:  runner,
		timeout: 5 * time.Second,
		findCLI: func(string) (string, error) { return "/usr/bin/wakatime-cli", nil },
	}

	if err := client.SendHeartbeat(context.Background(), Heartbeat{
		Entity:  "/tmp/app.go",
		IsWrite: false,
	}); err != nil {
		t.Fatalf("SendHeartbeat failed: %v", err)
	}

	if err := client.SyncOfflineActivity(context.Background()); err != nil {
		t.Fatalf("SyncOfflineActivity failed: %v", err)
	}

	today, err := client.Today(context.Background())
	if err != nil {
		t.Fatalf("Today failed: %v", err)
	}
	if today != "2 hrs 15 mins" {
		t.Fatalf("unexpected today output: %q", today)
	}
	if len(runner.calls) != 3 {
		t.Fatalf("expected 3 runner calls, got %d", len(runner.calls))
	}
	syncArgs := strings.Join(runner.calls[1].args, " ")
	if !strings.Contains(syncArgs, "--sync-offline-activity 1000") {
		t.Fatalf("unexpected sync args: %s", syncArgs)
	}
	if strings.Contains(logBuf.String(), "waka_secret_999") {
		t.Fatalf("API key leaked into debug log: %s", logBuf.String())
	}
	if FormatStatusText(today) != "WakaTime: 2 hrs 15 mins" {
		t.Fatalf("unexpected formatted status: %q", FormatStatusText(today))
	}
}

func TestFindCLICustomPath(t *testing.T) {
	tmp := t.TempDir()
	fakeCLI := filepath.Join(tmp, "wakatime-cli")
	if err := os.WriteFile(fakeCLI, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatalf("write fake cli: %v", err)
	}

	found, err := FindCLI(fakeCLI)
	if err != nil {
		t.Fatalf("FindCLI failed: %v", err)
	}
	if found != fakeCLI {
		t.Fatalf("expected %q, got %q", fakeCLI, found)
	}

	// Missing binary should return ErrCLINotFound when not in PATH or ~/.wakatime.
	t.Setenv("PATH", tmp)
	t.Setenv("HOME", tmp)
	if err := os.Remove(fakeCLI); err != nil {
		t.Fatalf("remove fake cli: %v", err)
	}
	_, err = FindCLI("")
	if !errors.Is(err, ErrCLINotFound) {
		t.Fatalf("expected ErrCLINotFound, got %v", err)
	}
}
