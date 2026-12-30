package tracker

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/luojiego/winc-wakatime/internal/config"
	"github.com/luojiego/winc-wakatime/internal/protocol"
	"github.com/luojiego/winc-wakatime/internal/wakatime"
)

type recordingSender struct {
	mu  sync.Mutex
	hbs []wakatime.Heartbeat
}

func (r *recordingSender) SendHeartbeat(_ context.Context, hb wakatime.Heartbeat) error {
	r.mu.Lock()
	r.hbs = append(r.hbs, hb)
	r.mu.Unlock()
	return nil
}

func (r *recordingSender) list() []wakatime.Heartbeat {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]wakatime.Heartbeat, len(r.hbs))
	copy(out, r.hbs)
	return out
}

func ptrStr(s string) *string { return &s }
func ptrInt64(v int64) *int64 { return &v }

func TestTrackerHeartbeatThrottlingRules(t *testing.T) {
	now := time.Date(2026, 12, 30, 14, 0, 0, 0, time.UTC)
	var clockMu sync.Mutex
	clock := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	store := config.NewStore()
	ws := "/Users/dev/winc-wakatime"
	store.UpdateWorkspace(&protocol.Location{Path: &ws})

	sender := &recordingSender{}
	tr := New(context.Background(), store, sender, nil, WithClock(clock))

	// 1. Open file A -> immediate heartbeat (#1)
	tr.HandleDocumentOpened(protocol.DocumentOpenedParams{
		Document: 1,
		Path:     ptrStr("/Users/dev/winc-wakatime/main.go"),
		Language: "go",
		Text:     "package main\n\nfunc main() {}\n",
	})

	// 2. Edit file A after 30s -> throttled (< 2 min)
	advance(30 * time.Second)
	tr.HandleDocumentChanged(protocol.DocumentChangedParams{
		Document: 1,
		Changes: []protocol.TextChange{
			{Start: protocol.Position{Line: 3, Column: 13}, End: protocol.Position{Line: 3, Column: 13}, Text: "\n\tprintln(\"hi\")\n"},
		},
	})

	// 3. Move cursor after 60s -> still throttled (total 90s < 2 min)
	advance(60 * time.Second)
	tr.HandleSelectionChanged(protocol.SelectionChangedParams{
		Document: ptrInt64(1),
		Selections: []protocol.Selection{
			{Start: protocol.Position{Line: 4, Column: 5}, End: protocol.Position{Line: 4, Column: 5}},
		},
	})

	// 4. Advance past 2 minutes (total 125s) and edit -> triggers heartbeat (#2) with updated line/col/linesInFile!
	advance(35 * time.Second)
	tr.HandleDocumentChanged(protocol.DocumentChangedParams{
		Document: 1,
		Changes: []protocol.TextChange{
			{Start: protocol.Position{Line: 4, Column: 5}, End: protocol.Position{Line: 4, Column: 5}, Text: "x"},
		},
	})

	// 5. Save file A 5s later -> immediate write heartbeat (#3)
	advance(5 * time.Second)
	tr.HandleDocumentSaved(protocol.DocumentSavedParams{
		Document: 1,
		Path:     ptrStr("/Users/dev/winc-wakatime/main.go"),
		Language: "go",
	})

	// 6. Switch active editor to file B 2s later -> immediate heartbeat (#4)
	advance(2 * time.Second)
	tr.HandleActiveEditorChanged(protocol.ActiveEditorChangedParams{
		Document: ptrInt64(2),
		Path:     ptrStr("/Users/dev/winc-wakatime/README.md"),
		Language: "markdown",
	})

	// 7. Untitled / remote SSH documents must be ignored.
	tr.HandleDocumentOpened(protocol.DocumentOpenedParams{
		Document: 3,
		Path:     nil,
		Text:     "scratch",
	})
	tr.HandleDocumentOpened(protocol.DocumentOpenedParams{
		Document: 4,
		Path:     nil,
		Remote:   &protocol.RemoteLocation{Host: "devbox", Path: "/home/dev/app.go"},
		Text:     "remote",
	})

	tr.Close(2 * time.Second)

	hbs := sender.list()
	if len(hbs) != 4 {
		t.Fatalf("expected 4 heartbeats, got %d: %+v", len(hbs), hbs)
	}

	if hbs[0].Entity != "/Users/dev/winc-wakatime/main.go" || hbs[0].IsWrite || hbs[0].LinesInFile != 4 || hbs[0].AlternateProject != "winc-wakatime" {
		t.Fatalf("unexpected heartbeat #1: %+v", hbs[0])
	}
	if hbs[1].Entity != "/Users/dev/winc-wakatime/main.go" || hbs[1].IsWrite || hbs[1].LinesInFile != 6 || hbs[1].LineNo != 4 || hbs[1].CursorPos != 6 {
		t.Fatalf("unexpected heartbeat #2: %+v", hbs[1])
	}
	if hbs[2].Entity != "/Users/dev/winc-wakatime/main.go" || !hbs[2].IsWrite {
		t.Fatalf("unexpected heartbeat #3 (expected write): %+v", hbs[2])
	}
	if hbs[3].Entity != "/Users/dev/winc-wakatime/README.md" || hbs[3].IsWrite {
		t.Fatalf("unexpected heartbeat #4 (expected file switch): %+v", hbs[3])
	}
}

func TestNormalizeLocalPathEdgeCases(t *testing.T) {
	tests := []struct {
		name   string
		raw    string
		want   string
		wantOK bool
	}{
		{name: "native unix path with spaces and CJK", raw: "/Users/me/项目 空间/main.go", want: "/Users/me/项目 空间/main.go", wantOK: true},
		{name: "file URI unix with spaces and CJK", raw: "file:///Users/me/%E9%A1%B9%E7%9B%AE%20%E7%A9%BA%E9%97%B4/main.go", want: "/Users/me/项目 空间/main.go", wantOK: true},
		{name: "file URI windows drive", raw: "file:///C:/Users/me/code/app.go", want: "C:/Users/me/code/app.go", wantOK: true},
		{name: "untitled ignored", raw: "untitled:Untitled-1", want: "", wantOK: false},
		{name: "ssh URI ignored", raw: "ssh://host/home/me/app.go", want: "", wantOK: false},
		{name: "empty ignored", raw: "   ", want: "", wantOK: false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := protocol.NormalizeLocalPath(tc.raw)
			if ok != tc.wantOK {
				t.Fatalf("ok mismatch: got %v, want %v (path=%q)", ok, tc.wantOK, got)
			}
			if got != tc.want {
				t.Fatalf("path mismatch: got %q, want %q", got, tc.want)
			}
		})
	}
}
