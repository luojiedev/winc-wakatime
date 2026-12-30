package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/luojiego/winc-wakatime/internal/rpc"
)

func sendFrame(t *testing.T, w io.Writer, msg any) {
	t.Helper()
	b, err := json.Marshal(msg)
	if err != nil {
		t.Fatalf("marshal frame: %v", err)
	}
	if err := rpc.WriteFrame(w, b); err != nil {
		t.Fatalf("write frame: %v", err)
	}
}

func TestBinaryEndToEndProtocolFlow(t *testing.T) {
	tmp := t.TempDir()

	// Build the actual plugin binary into tmp.
	binPath := filepath.Join(tmp, "winc-wakatime")
	buildCmd := exec.Command("go", "build", "-o", binPath, ".")
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("go build failed: %v\n%s", err, out)
	}

	// Create a mock wakatime-cli script that records all invocations to a log file
	// and outputs today's coding time for --today.
	callsFile := filepath.Join(tmp, "cli_calls.log")
	mockCLI := filepath.Join(tmp, "mock-wakatime-cli")
	script := fmt.Sprintf(`#!/bin/sh
echo "$*" >> %q
for arg in "$@"; do
  if [ "$arg" = "--today" ]; then
    echo "1 hr 42 mins"
    exit 0
  fi
done
exit 0
`, callsFile)
	if err := os.WriteFile(mockCLI, []byte(script), 0o755); err != nil {
		t.Fatalf("write mock cli: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, binPath)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatalf("StdinPipe: %v", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("StdoutPipe: %v", err)
	}
	var stderrBuf strings.Builder
	cmd.Stderr = &stderrBuf

	if err := cmd.Start(); err != nil {
		t.Fatalf("start binary: %v", err)
	}

	// Read frames from plugin stdout in background.
	type observed struct {
		watchSelection bool
		setStatusText  string
		openURL        string
	}
	obsCh := make(chan rpc.Message, 32)
	go func() {
		defer close(obsCh)
		r := bufio.NewReader(stdout)
		for {
			body, err := rpc.ReadFrame(r)
			if err != nil {
				return
			}
			var msg rpc.Message
			if err := json.Unmarshal(body, &msg); err != nil {
				return
			}
			obsCh <- msg
		}
	}()

	// 1. Send winc/initialize
	sendFrame(t, stdin, map[string]any{
		"jsonrpc": "2.0",
		"method":  "winc/initialize",
		"params": map[string]any{
			"protocol":    1,
			"wincVersion": "0.4.0",
			"workspace":   map[string]any{"path": "/Users/dev/demo-repo", "remote": nil},
			"settings": map[string]any{
				"cliPath":   mockCLI,
				"statusBar": true,
				"debug":     false,
			},
		},
	})

	// Wait for winc/watchSelection and winc/getSecret, respond to getSecret, and wait for winc/setStatus.
	var obs observed
	deadline := time.After(5 * time.Second)
	for !(obs.watchSelection && obs.setStatusText != "") {
		select {
		case msg, ok := <-obsCh:
			if !ok {
				t.Fatalf("stdout closed prematurely; stderr=%s", stderrBuf.String())
			}
			switch msg.Method {
			case "winc/watchSelection":
				obs.watchSelection = true
			case "winc/getSecret":
				if msg.ID != nil {
					sendFrame(t, stdin, map[string]any{
						"jsonrpc": "2.0",
						"id":      json.RawMessage(*msg.ID),
						"result":  map[string]any{"value": "waka_test_key"},
					})
				}
			case "winc/setStatus":
				var p struct {
					ID   string  `json:"id"`
					Text *string `json:"text"`
				}
				_ = json.Unmarshal(msg.Params, &p)
				if p.ID == "wakatime" && p.Text != nil {
					obs.setStatusText = *p.Text
				}
			}
		case <-deadline:
			t.Fatalf("timed out waiting for init handshake; obs=%+v stderr=%s", obs, stderrBuf.String())
		}
	}

	if obs.setStatusText != "WakaTime: 1 hr 42 mins" {
		t.Fatalf("unexpected status bar text: %q", obs.setStatusText)
	}

	// 2. Send documentOpened + selectionChanged + documentSaved + dashboard action
	sendFrame(t, stdin, map[string]any{
		"jsonrpc": "2.0",
		"method":  "winc/documentOpened",
		"params": map[string]any{
			"document": 10,
			"revision": 1,
			"path":     "/Users/dev/demo-repo/hello.go",
			"remote":   nil,
			"language": "go",
			"text":     "package main\nfunc main() {}\n",
		},
	})
	sendFrame(t, stdin, map[string]any{
		"jsonrpc": "2.0",
		"method":  "winc/selectionChanged",
		"params": map[string]any{
			"document": 10,
			"revision": 1,
			"selections": []map[string]any{
				{"start": map[string]int{"line": 2, "column": 12}, "end": map[string]int{"line": 2, "column": 12}},
			},
		},
	})
	sendFrame(t, stdin, map[string]any{
		"jsonrpc": "2.0",
		"method":  "winc/documentSaved",
		"params": map[string]any{
			"document": 10,
			"revision": 2,
			"path":     "/Users/dev/demo-repo/hello.go",
			"remote":   nil,
			"language": "go",
		},
	})
	sendFrame(t, stdin, map[string]any{
		"jsonrpc": "2.0",
		"method":  "winc/action",
		"params":  map[string]any{"action": "dashboard"},
	})
	sendFrame(t, stdin, map[string]any{
		"jsonrpc": "2.0",
		"method":  "winc/action",
		"params":  map[string]any{"action": "status"},
	})

	// Wait for winc/openUrl
	openDeadline := time.After(3 * time.Second)
	for obs.openURL == "" {
		select {
		case msg, ok := <-obsCh:
			if !ok {
				t.Fatalf("stdout closed before openUrl; stderr=%s", stderrBuf.String())
			}
			if msg.Method == "winc/openUrl" {
				var p struct {
					URL string `json:"url"`
				}
				_ = json.Unmarshal(msg.Params, &p)
				obs.openURL = p.URL
			}
		case <-openDeadline:
			t.Fatalf("timed out waiting for winc/openUrl; stderr=%s", stderrBuf.String())
		}
	}
	if obs.openURL != "https://wakatime.com/dashboard" {
		t.Fatalf("unexpected openUrl: %q", obs.openURL)
	}

	// Give the async heartbeat worker a moment to finish the save heartbeat before exiting.
	time.Sleep(300 * time.Millisecond)

	// 3. Send winc/exit and close stdin -> expect clean exit 0
	sendFrame(t, stdin, map[string]any{"jsonrpc": "2.0", "method": "winc/exit"})
	_ = stdin.Close()

	if err := cmd.Wait(); err != nil {
		t.Fatalf("plugin process exited with error: %v\nstderr=%s", err, stderrBuf.String())
	}

	// Verify recorded mock wakatime-cli invocations
	rawCalls, err := os.ReadFile(callsFile)
	if err != nil {
		t.Fatalf("read cli_calls.log: %v", err)
	}
	calls := string(rawCalls)
	for _, wantSubstr := range []string{
		"--today --output text --plugin winc/0.4.0 winc-wakatime/0.1.0 --key waka_test_key",
		"--sync-offline-activity 1000 --plugin winc/0.4.0 winc-wakatime/0.1.0 --key waka_test_key",
		"--entity /Users/dev/demo-repo/hello.go --plugin winc/0.4.0 winc-wakatime/0.1.0",
		"--write",
		"--lineno 2 --cursorpos 12 --lines-in-file 3 --alternate-project demo-repo",
	} {
		if !strings.Contains(calls, wantSubstr) {
			t.Fatalf("missing expected CLI args %q in calls:\n%s", wantSubstr, calls)
		}
	}
}
