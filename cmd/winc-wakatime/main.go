package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/luojiego/winc-wakatime/internal/config"
	"github.com/luojiego/winc-wakatime/internal/protocol"
	"github.com/luojiego/winc-wakatime/internal/rpc"
	"github.com/luojiego/winc-wakatime/internal/tracker"
	"github.com/luojiego/winc-wakatime/internal/wakatime"
)

const (
	statusItemID          = "wakatime"
	dashboardURL          = "https://wakatime.com/dashboard"
	statusRefreshInterval = 1 * time.Minute
	backgroundTickStep    = 30 * time.Second
	offlineSyncIdleDelay  = 2*time.Minute + 5*time.Second
	minPostHeartbeatGap   = 30 * time.Second
	shutdownDrainTimeout  = 2 * time.Second
)

type app struct {
	ctx    context.Context
	cancel context.CancelFunc
	conn   *rpc.Conn
	store  *config.Store
	logger *config.Logger
	client *wakatime.Client
	track  *tracker.Tracker

	cliMissingNotified atomic.Bool

	statusMu         sync.Mutex
	lastStatusQuery  time.Time
	statusRefreshing bool

	syncMu           sync.Mutex
	lastHeartbeatAt  time.Time
	needsOfflineSync bool
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	logger := config.NewLogger(os.Stderr)
	defer logger.Close()

	store := config.NewStore()
	conn := rpc.NewConn(os.Stdin, os.Stdout)
	client := wakatime.NewClient(store, logger)

	a := &app{
		ctx:    runCtx,
		cancel: cancel,
		conn:   conn,
		store:  store,
		logger: logger,
		client: client,
	}

	a.track = tracker.New(runCtx, store, client, logger, tracker.WithOnSent(a.onHeartbeatSent))

	// Background periodic status bar refresher.
	var tickerWG sync.WaitGroup
	tickerWG.Add(1)
	go func() {
		defer tickerWG.Done()
		a.statusLoop()
	}()

	err := conn.Serve(runCtx, a.handleNotification)
	if err != nil && !errors.Is(err, context.Canceled) {
		logger.Error("rpc serve exited with error: %v", err)
	}

	// Graceful shutdown: cancel background tickers, drain in-flight heartbeat up to 2s.
	cancel()
	a.track.Close(shutdownDrainTimeout)
	tickerWG.Wait()
}

func (a *app) handleNotification(method string, raw json.RawMessage) {
	switch method {
	case protocol.MethodInitialize:
		var p protocol.InitializeParams
		if err := json.Unmarshal(raw, &p); err != nil {
			a.logger.Error("failed to decode winc/initialize: %v", err)
			return
		}
		a.store.SetWincVersion(p.HostVersion())
		a.store.UpdateFromMap(p.Settings)
		a.store.UpdateWorkspace(p.Workspace)
		a.logger.SetDebug(a.store.Snapshot().Debug)
		a.logger.Debug("initialized: protocol=%d winc=%s", p.Protocol, p.HostVersion())

		// Enable cursor/selection notifications for accurate --lineno and --cursorpos.
		_ = a.conn.Notify(protocol.MethodWatchSelection, protocol.WatchSelectionParams{Enabled: true})

		// Fetch secret API key asynchronously so we never block the RPC read loop.
		go func() {
			a.refreshSecret()
			if a.store.Snapshot().StatusBar {
				a.refreshStatus(true, false, false)
			}
		}()

	case protocol.MethodSettingsChanged:
		var p protocol.SettingsChangedParams
		if err := json.Unmarshal(raw, &p); err != nil {
			a.logger.Error("failed to decode winc/settingsChanged: %v", err)
			return
		}
		a.store.UpdateFromMap(p.Settings)
		snap := a.store.Snapshot()
		a.logger.SetDebug(snap.Debug)
		a.logger.Debug("settings updated: statusBar=%v debug=%v", snap.StatusBar, snap.Debug)

		go func() {
			a.refreshSecret()
			if snap.StatusBar {
				a.refreshStatus(true, false, false)
			} else {
				a.clearStatusBar()
			}
		}()

	case protocol.MethodWorkspaceChanged:
		var p protocol.WorkspaceChangedParams
		if err := json.Unmarshal(raw, &p); err != nil {
			a.logger.Error("failed to decode winc/workspaceChanged: %v", err)
			return
		}
		a.store.UpdateWorkspace(p.Workspace)
		a.logger.Debug("workspace updated: project=%q", a.store.Snapshot().AlternateProject)

	case protocol.MethodDocumentOpened:
		var p protocol.DocumentOpenedParams
		if err := json.Unmarshal(raw, &p); err != nil {
			a.logger.Error("failed to decode winc/documentOpened: %v", err)
			return
		}
		a.track.HandleDocumentOpened(p)

	case protocol.MethodDocumentChanged:
		var p protocol.DocumentChangedParams
		if err := json.Unmarshal(raw, &p); err != nil {
			a.logger.Error("failed to decode winc/documentChanged: %v", err)
			return
		}
		a.track.HandleDocumentChanged(p)

	case protocol.MethodDocumentClosed:
		var p protocol.DocumentClosedParams
		if err := json.Unmarshal(raw, &p); err != nil {
			a.logger.Error("failed to decode winc/documentClosed: %v", err)
			return
		}
		a.track.HandleDocumentClosed(p)

	case protocol.MethodDocumentSaved:
		var p protocol.DocumentSavedParams
		if err := json.Unmarshal(raw, &p); err != nil {
			a.logger.Error("failed to decode winc/documentSaved: %v", err)
			return
		}
		a.track.HandleDocumentSaved(p)

	case protocol.MethodActiveEditorChanged:
		var p protocol.ActiveEditorChangedParams
		if err := json.Unmarshal(raw, &p); err != nil {
			a.logger.Error("failed to decode winc/activeEditorChanged: %v", err)
			return
		}
		a.track.HandleActiveEditorChanged(p)

	case protocol.MethodSelectionChanged:
		var p protocol.SelectionChangedParams
		if err := json.Unmarshal(raw, &p); err != nil {
			a.logger.Error("failed to decode winc/selectionChanged: %v", err)
			return
		}
		a.track.HandleSelectionChanged(p)

	case protocol.MethodStatusClicked:
		var p protocol.StatusClickedParams
		if err := json.Unmarshal(raw, &p); err != nil {
			return
		}
		if p.ID == statusItemID {
			// Open dashboard within Winc's 5-second user-interaction window, sync offline queue, and refresh status.
			_ = a.conn.Notify(protocol.MethodOpenUrl, protocol.OpenUrlParams{URL: dashboardURL})
			go a.refreshStatus(true, false, true)
		}

	case protocol.MethodAction:
		var p protocol.ActionParams
		if err := json.Unmarshal(raw, &p); err != nil {
			a.logger.Error("failed to decode winc/action: %v", err)
			return
		}
		switch p.Action {
		case "dashboard":
			_ = a.conn.Notify(protocol.MethodOpenUrl, protocol.OpenUrlParams{URL: dashboardURL})
		case "status":
			go a.refreshStatus(true, true, true)
		}

	case protocol.MethodExit:
		a.logger.Debug("received winc/exit")
		a.cancel()
	}
}

func (a *app) refreshSecret() {
	callCtx, cancel := context.WithTimeout(a.ctx, 5*time.Second)
	defer cancel()

	var res protocol.GetSecretResult
	err := a.conn.Call(callCtx, protocol.MethodGetSecret, protocol.GetSecretParams{Key: "apiKey"}, &res)
	if err != nil {
		a.logger.Debug("winc/getSecret apiKey unavailable: %v", err)
		return
	}
	if res.Value != nil {
		a.store.SetAPIKey(*res.Value)
	} else {
		a.store.SetAPIKey("")
	}
}

func (a *app) onHeartbeatSent(err error) {
	if errors.Is(err, wakatime.ErrCLINotFound) {
		a.notifyCLIMissingOnce()
		return
	}
	if err != nil {
		return
	}
	a.cliMissingNotified.Store(false)
	a.syncMu.Lock()
	a.lastHeartbeatAt = time.Now()
	a.needsOfflineSync = true
	a.syncMu.Unlock()

	if a.store.Snapshot().StatusBar {
		go a.refreshStatus(false, false, false)
	}
}

func (a *app) notifyCLIMissingOnce() {
	if a.store.Snapshot().StatusBar {
		text := "WakaTime: CLI missing"
		_ = a.conn.Notify(protocol.MethodSetStatus, protocol.SetStatusParams{
			ID:      statusItemID,
			Text:    &text,
			Tooltip: "wakatime-cli not found. Install it or configure cliPath in WakaTime plugin settings.",
			Align:   "right",
		})
	}
	if a.cliMissingNotified.CompareAndSwap(false, true) {
		_ = a.conn.Notify(protocol.MethodNotify, protocol.NotifyParams{
			Message: "WakaTime: wakatime-cli not found. Install wakatime-cli or set cliPath in plugin settings.",
		})
	}
}

func (a *app) statusLoop() {
	ticker := time.NewTicker(backgroundTickStep)
	defer ticker.Stop()

	var lastPeriodicStatus time.Time
	for {
		select {
		case <-a.ctx.Done():
			return
		case <-ticker.C:
			synced := a.maybeFlushIdleOfflineQueue()
			if a.store.Snapshot().StatusBar {
				if synced {
					a.refreshStatus(true, false, false)
					lastPeriodicStatus = time.Now()
				} else if lastPeriodicStatus.IsZero() || time.Since(lastPeriodicStatus) >= statusRefreshInterval {
					a.refreshStatus(false, false, false)
					lastPeriodicStatus = time.Now()
				}
			}
		}
	}
}

func (a *app) maybeFlushIdleOfflineQueue() bool {
	a.syncMu.Lock()
	shouldSync := a.needsOfflineSync && !a.lastHeartbeatAt.IsZero() && time.Since(a.lastHeartbeatAt) >= offlineSyncIdleDelay
	if shouldSync {
		a.needsOfflineSync = false
	}
	a.syncMu.Unlock()

	if !shouldSync {
		return false
	}
	if err := a.client.SyncOfflineActivity(a.ctx); err != nil {
		if errors.Is(err, wakatime.ErrCLINotFound) {
			a.notifyCLIMissingOnce()
		}
		return false
	}
	return true
}

func (a *app) refreshStatus(force bool, notifyUser bool, syncOfflineFirst bool) {
	a.statusMu.Lock()
	if a.statusRefreshing {
		a.statusMu.Unlock()
		return
	}
	if !force && !a.lastStatusQuery.IsZero() && time.Since(a.lastStatusQuery) < minPostHeartbeatGap {
		a.statusMu.Unlock()
		return
	}
	a.statusRefreshing = true
	a.statusMu.Unlock()

	defer func() {
		a.statusMu.Lock()
		a.statusRefreshing = false
		a.lastStatusQuery = time.Now()
		a.statusMu.Unlock()
	}()

	if syncOfflineFirst {
		a.syncMu.Lock()
		a.needsOfflineSync = false
		a.syncMu.Unlock()
		if err := a.client.SyncOfflineActivity(a.ctx); err != nil && errors.Is(err, wakatime.ErrCLINotFound) {
			a.notifyCLIMissingOnce()
			if notifyUser {
				_ = a.conn.Notify(protocol.MethodNotify, protocol.NotifyParams{
					Message: "WakaTime: wakatime-cli not found. Install it or set cliPath in plugin settings.",
				})
			}
			return
		}
	}

	today, err := a.client.Today(a.ctx)
	if err != nil {
		if errors.Is(err, wakatime.ErrCLINotFound) {
			a.notifyCLIMissingOnce()
			if notifyUser {
				_ = a.conn.Notify(protocol.MethodNotify, protocol.NotifyParams{
					Message: "WakaTime: wakatime-cli not found. Install it or set cliPath in plugin settings.",
				})
			}
			return
		}
		if notifyUser {
			_ = a.conn.Notify(protocol.MethodNotify, protocol.NotifyParams{
				Message: fmt.Sprintf("WakaTime status check failed: %v", err),
			})
		}
		return
	}

	a.cliMissingNotified.Store(false)

	if a.store.Snapshot().StatusBar {
		text := wakatime.FormatStatusText(today)
		tooltip := "Today's WakaTime coding activity (click to open dashboard)"
		if today != "" {
			tooltip = fmt.Sprintf("WakaTime today: %s (click to open dashboard)", today)
		}
		_ = a.conn.Notify(protocol.MethodSetStatus, protocol.SetStatusParams{
			ID:      statusItemID,
			Text:    &text,
			Tooltip: tooltip,
			Align:   "right",
		})
	}

	if notifyUser {
		msg := "WakaTime connected."
		if today != "" {
			msg = fmt.Sprintf("WakaTime connected — Today: %s", today)
		}
		_ = a.conn.Notify(protocol.MethodNotify, protocol.NotifyParams{Message: msg})
	}
}

func (a *app) clearStatusBar() {
	_ = a.conn.Notify(protocol.MethodSetStatus, protocol.SetStatusParams{
		ID:   statusItemID,
		Text: nil,
	})
}
