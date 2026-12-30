package tracker

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/luojiego/winc-wakatime/internal/config"
	"github.com/luojiego/winc-wakatime/internal/protocol"
	"github.com/luojiego/winc-wakatime/internal/wakatime"
)

const (
	// DefaultDebounce is WakaTime's official 2-minute throttle interval for same-file non-write events.
	DefaultDebounce = 2 * time.Minute

	// QueueCapacity bounds buffered heartbeat jobs to avoid spawning bursts of subprocesses.
	QueueCapacity = 16
)

// Sender executes heartbeat delivery (typically *wakatime.Client).
type Sender interface {
	SendHeartbeat(ctx context.Context, hb wakatime.Heartbeat) error
}

// docState stores lightweight metadata for an open document without retaining its text body.
type docState struct {
	path        string
	language    string
	linesInFile int
	lineNo      int
	cursorPos   int
}

// Tracker implements WakaTime's heartbeat throttling state machine and async worker queue.
type Tracker struct {
	store    *config.Store
	sender   Sender
	logger   *config.Logger
	debounce time.Duration
	nowFn    func() time.Time
	onSent   func(err error)

	mu                sync.Mutex
	docs              map[int64]*docState
	activeDocID       int64
	hasActiveDoc      bool
	lastFile          string
	lastHeartbeatTime time.Time
	closed            bool

	queue chan wakatime.Heartbeat
	wg    sync.WaitGroup
}

// Option customizes Tracker behavior (primarily for testing).
type Option func(*Tracker)

// WithDebounce overrides the heartbeat debounce duration.
func WithDebounce(d time.Duration) Option {
	return func(t *Tracker) {
		t.debounce = d
	}
}

// WithClock injects a deterministic clock function.
func WithClock(fn func() time.Time) Option {
	return func(t *Tracker) {
		t.nowFn = fn
	}
}

// WithOnSent registers a callback invoked after each heartbeat delivery attempt.
func WithOnSent(fn func(err error)) Option {
	return func(t *Tracker) {
		t.onSent = fn
	}
}

// New creates and starts a Tracker with a background heartbeat worker goroutine.
func New(ctx context.Context, store *config.Store, sender Sender, logger *config.Logger, opts ...Option) *Tracker {
	t := &Tracker{
		store:    store,
		sender:   sender,
		logger:   logger,
		debounce: DefaultDebounce,
		nowFn:    time.Now,
		docs:     make(map[int64]*docState),
		queue:    make(chan wakatime.Heartbeat, QueueCapacity),
	}
	for _, opt := range opts {
		opt(t)
	}

	t.wg.Add(1)
	go t.worker(ctx)
	return t
}

func (t *Tracker) worker(ctx context.Context) {
	defer t.wg.Done()
	for hb := range t.queue {
		if ctx.Err() != nil {
			return
		}
		err := t.sender.SendHeartbeat(ctx, hb)
		if t.onSent != nil {
			t.onSent(err)
		}
	}
}

// Close stops accepting new heartbeats and waits up to drainTimeout for in-flight work.
func (t *Tracker) Close(drainTimeout time.Duration) {
	t.mu.Lock()
	if !t.closed {
		t.closed = true
		close(t.queue)
	}
	t.mu.Unlock()

	done := make(chan struct{})
	go func() {
		t.wg.Wait()
		close(done)
	}()

	if drainTimeout <= 0 {
		<-done
		return
	}
	select {
	case <-done:
	case <-time.After(drainTimeout):
		if t.logger != nil {
			t.logger.Debug("heartbeat worker drain timed out after %v", drainTimeout)
		}
	}
}

// HandleDocumentOpened records document metadata (dropping full text immediately) and checks heartbeat.
func (t *Tracker) HandleDocumentOpened(p protocol.DocumentOpenedParams) {
	localPath, ok := p.Location().LocalPath()
	lines := countLines(p.Text)

	t.mu.Lock()
	if ok {
		ds := t.ensureDocLocked(p.Document)
		ds.path = localPath
		ds.language = p.Language
		ds.linesInFile = lines
		t.maybeEnqueueLocked(localPath, p.Language, ds.lineNo, ds.cursorPos, ds.linesInFile, false)
	} else {
		delete(t.docs, p.Document)
	}
	t.mu.Unlock()
}

// HandleDocumentChanged updates incremental line count and cursor hint, then checks heartbeat.
func (t *Tracker) HandleDocumentChanged(p protocol.DocumentChangedParams) {
	t.mu.Lock()
	defer t.mu.Unlock()

	ds, ok := t.docs[p.Document]
	if !ok || ds.path == "" {
		return
	}

	if p.Text != nil {
		ds.linesInFile = countLines(*p.Text)
	} else if len(p.Changes) > 0 {
		for _, ch := range p.Changes {
			removedLines := ch.End.Line - ch.Start.Line
			if removedLines < 0 {
				removedLines = 0
			}
			addedLines := strings.Count(ch.Text, "\n")
			ds.linesInFile += addedLines - removedLines
			if ds.linesInFile < 1 {
				ds.linesInFile = 1
			}
			// Derive approximate caret position from the edit end.
			if ch.Start.Line > 0 {
				ds.lineNo = ch.Start.Line + addedLines
				if addedLines > 0 {
					lastNL := strings.LastIndexByte(ch.Text, '\n')
					ds.cursorPos = len([]rune(ch.Text[lastNL+1:])) + 1
				} else if ch.Start.Column > 0 {
					ds.cursorPos = ch.Start.Column + len([]rune(ch.Text))
				}
			}
		}
	}

	t.maybeEnqueueLocked(ds.path, ds.language, ds.lineNo, ds.cursorPos, ds.linesInFile, false)
}

// HandleDocumentClosed removes tracked metadata for a closed document.
func (t *Tracker) HandleDocumentClosed(p protocol.DocumentClosedParams) {
	t.mu.Lock()
	delete(t.docs, p.Document)
	if t.hasActiveDoc && t.activeDocID == p.Document {
		t.hasActiveDoc = false
	}
	t.mu.Unlock()
}

// HandleDocumentSaved triggers an immediate write heartbeat.
func (t *Tracker) HandleDocumentSaved(p protocol.DocumentSavedParams) {
	localPath, ok := p.Location().LocalPath()

	t.mu.Lock()
	defer t.mu.Unlock()

	ds := t.docs[p.Document]
	if !ok && ds != nil && ds.path != "" {
		localPath = ds.path
		ok = true
	}
	if !ok {
		return
	}

	lang := p.Language
	var lineNo, cursorPos, linesInFile int
	if ds != nil {
		if lang == "" {
			lang = ds.language
		}
		lineNo = ds.lineNo
		cursorPos = ds.cursorPos
		linesInFile = ds.linesInFile
	}

	t.maybeEnqueueLocked(localPath, lang, lineNo, cursorPos, linesInFile, true)
}

// HandleActiveEditorChanged tracks tab switches (including >16 MiB files not followed via main.documents).
func (t *Tracker) HandleActiveEditorChanged(p protocol.ActiveEditorChangedParams) {
	t.mu.Lock()
	defer t.mu.Unlock()

	if p.Document == nil {
		t.hasActiveDoc = false
		return
	}
	docID := *p.Document
	t.activeDocID = docID
	t.hasActiveDoc = true

	localPath, ok := p.Location().LocalPath()
	if !ok {
		return
	}

	ds := t.ensureDocLocked(docID)
	ds.path = localPath
	if p.Language != "" {
		ds.language = p.Language
	}

	t.maybeEnqueueLocked(localPath, ds.language, ds.lineNo, ds.cursorPos, ds.linesInFile, false)
}

// HandleSelectionChanged updates 1-based cursor line and column and evaluates heartbeat throttling.
func (t *Tracker) HandleSelectionChanged(p protocol.SelectionChangedParams) {
	t.mu.Lock()
	defer t.mu.Unlock()

	if p.Document == nil || len(p.Selections) == 0 {
		return
	}
	docID := *p.Document
	ds, ok := t.docs[docID]
	if !ok || ds.path == "" {
		return
	}

	caret := p.Selections[0].Caret()
	if caret.Line > 0 {
		ds.lineNo = caret.Line
	}
	if caret.Column > 0 {
		ds.cursorPos = caret.Column
	}

	t.maybeEnqueueLocked(ds.path, ds.language, ds.lineNo, ds.cursorPos, ds.linesInFile, false)
}

func (t *Tracker) ensureDocLocked(docID int64) *docState {
	ds, ok := t.docs[docID]
	if !ok {
		ds = &docState{}
		t.docs[docID] = ds
	}
	return ds
}

func (t *Tracker) shouldSendLocked(file string, isWrite bool, now time.Time) bool {
	if file == "" {
		return false
	}
	if isWrite {
		return true
	}
	if file != t.lastFile {
		return true
	}
	if t.lastHeartbeatTime.IsZero() {
		return true
	}
	return now.Sub(t.lastHeartbeatTime) >= t.debounce
}

func (t *Tracker) maybeEnqueueLocked(file, language string, lineNo, cursorPos, linesInFile int, isWrite bool) {
	if t.closed {
		return
	}
	now := t.nowFn()
	if !t.shouldSendLocked(file, isWrite, now) {
		return
	}

	snap := t.store.Snapshot()
	hb := wakatime.Heartbeat{
		Entity:           file,
		IsWrite:          isWrite,
		LineNo:           lineNo,
		CursorPos:        cursorPos,
		LinesInFile:      linesInFile,
		AlternateProject: snap.AlternateProject,
		Language:         language,
		Time:             now,
	}

	select {
	case t.queue <- hb:
		t.lastFile = file
		t.lastHeartbeatTime = now
	default:
		// Drop non-blocking if worker queue is full so the JSON-RPC loop never stalls.
		if t.logger != nil {
			t.logger.Debug("heartbeat queue full; dropping event for %s", file)
		}
	}
}

func countLines(text string) int {
	if text == "" {
		return 0
	}
	return strings.Count(text, "\n") + 1
}
