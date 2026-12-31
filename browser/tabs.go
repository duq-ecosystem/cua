package browser

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/chromedp/cdproto"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/cdproto/target"
	"github.com/chromedp/chromedp"
	"github.com/duq-ecosystem/cua"
)

const maxSnapshotsPerTab = 16

// Tab describes an open browser page target.
type Tab struct {
	ID     string `json:"id"`
	URL    string `json:"url"`
	Title  string `json:"title"`
	Active bool   `json:"active"`
}

// SnapshotOptions configures Snapshot capture.
type SnapshotOptions struct {
	TabID   string
	Vision  bool
	Marks   bool
	MaxEdge int
}

type tabSession struct {
	id               string
	mu               sync.Mutex
	ctx              context.Context
	cancel           context.CancelFunc
	presenceScriptID page.ScriptIdentifier
	latestSnapID     string
	snapOrder        []string
	snapshots        map[string]map[string]nodeEntry
}

func (e *Engine) activeBrowserSession(callerCtx context.Context) (context.Context, bool, error) {
	switch e.mode() {
	case ModeAttach:
		browserCtx, err := e.ensureStarted(callerCtx)
		if err != nil {
			return nil, false, err
		}
		return browserCtx, true, nil
	case ModeAuto:
		e.mu.Lock()
		alreadyRunning := e.started && e.browserCtx != nil && e.browserCtx.Err() == nil && !e.shouldUpgradeIdleAutoSessionLocked()
		browserCtx := e.browserCtx
		e.mu.Unlock()
		if alreadyRunning {
			return browserCtx, true, nil
		}
		return e.ensureAutoAttachedIfAvailable(callerCtx)
	}

	for {
		if err := callerCtx.Err(); err != nil {
			return nil, false, err
		}

		e.mu.Lock()
		if e.closed {
			e.mu.Unlock()
			return nil, false, errors.New("browser: engine is closed")
		}
		if waitCh := e.starting; waitCh != nil {
			baseCtx := e.baseCtx
			e.mu.Unlock()
			select {
			case <-waitCh:
				continue
			case <-callerCtx.Done():
				return nil, false, callerCtx.Err()
			case <-baseCtx.Done():
				return nil, false, errors.New("browser: engine is closed")
			}
		}
		if !e.started || e.browserCtx == nil {
			e.mu.Unlock()
			return nil, false, nil
		}
		browserCtx := e.browserCtx
		if browserCtx.Err() != nil {
			e.mu.Unlock()
			e.stopSessionIfCurrent(browserCtx)
			return nil, false, nil
		}
		e.mu.Unlock()
		return browserCtx, true, nil
	}
}

// Tabs returns all currently open browser page tabs.
func (e *Engine) Tabs(ctx context.Context) ([]Tab, error) {
	browserCtx, running, err := e.activeBrowserSession(ctx)
	if err != nil {
		return nil, err
	}
	if !running {
		return []Tab{}, nil
	}

	e.mu.Lock()
	attach := e.sessionAttach
	activeID := e.activeTabID
	unclaimedBootstrapID := ""
	if !attach && e.browserCtx == browserCtx && len(e.tabs) == 0 && e.bootstrapTargetID != "" {
		unclaimedBootstrapID = e.bootstrapTargetID
	}
	e.mu.Unlock()

	opCtx, cancel := deriveOpContext(browserCtx, ctx)
	defer cancel()

	infos, err := chromedp.Targets(opCtx)
	if err != nil {
		if !attach && browserCtx.Err() != nil && ctx.Err() == nil {
			e.stopSessionIfCurrent(browserCtx)
			return []Tab{}, nil
		}
		return nil, fmt.Errorf("browser: list targets: %w", err)
	}

	tabs := make([]Tab, 0, len(infos))
	foundActive := false
	for _, info := range infos {
		if info == nil || info.Type != "page" {
			continue
		}
		id := string(info.TargetID)
		if unclaimedBootstrapID != "" && id == unclaimedBootstrapID {
			continue
		}
		isActive := activeID != "" && id == activeID
		if isActive {
			foundActive = true
		}
		tabs = append(tabs, Tab{
			ID:     id,
			URL:    info.URL,
			Title:  info.Title,
			Active: isActive,
		})
	}
	if !foundActive && len(tabs) > 0 {
		tabs[0].Active = true
	}
	return tabs, nil
}

func createAttachedTabTarget(callerCtx, browserCtx context.Context) (target.ID, error) {
	opCtx, cancel := deriveOpContext(browserCtx, callerCtx)
	defer cancel()

	res, err := chromedp.CallBrowser(opCtx, target.CreateTarget, target.CreateTargetParams{
		URL:       "about:blank",
		NewWindow: boolPtr(false),
	})
	var cerr *cdproto.Error
	if err != nil && errors.As(err, &cerr) && strings.Contains(cerr.Message, "no browser is open") {
		res, err = chromedp.CallBrowser(opCtx, target.CreateTarget, target.CreateTargetParams{
			URL:       "about:blank",
			NewWindow: boolPtr(true),
		})
	}
	if err != nil {
		return "", err
	}
	return res.TargetID, nil
}

// OpenTab opens a new browser tab, navigates to rawURL when non-empty, and marks it active.
func (e *Engine) OpenTab(ctx context.Context, rawURL string) (Tab, error) {
	browserCtx, err := e.ensureStarted(ctx)
	if err != nil {
		return Tab{}, err
	}

	attach := e.isSessionAttach()

	var candidateBootstrapID string
	if !attach {
		e.mu.Lock()
		if !e.closed && e.browserCtx == browserCtx && e.bootstrapTargetID != "" {
			if _, claimed := e.tabs[e.bootstrapTargetID]; !claimed {
				candidateBootstrapID = e.bootstrapTargetID
			}
			e.bootstrapTargetID = ""
		}
		e.mu.Unlock()
	}

	reuseBootstrap := false
	if candidateBootstrapID != "" {
		checkCtx, checkCancel := deriveOpContext(browserCtx, ctx)
		infos, tgtErr := chromedp.Targets(checkCtx)
		checkCancel()
		if tgtErr != nil {
			return Tab{}, fmt.Errorf("browser: open tab: %w", tgtErr)
		}
		for _, info := range infos {
			if info != nil && info.Type == "page" && string(info.TargetID) == candidateBootstrapID {
				u := strings.TrimSpace(info.URL)
				if u == "" || u == "about:blank" {
					reuseBootstrap = true
				}
				break
			}
		}
	}

	ctxOpts := []chromedp.ContextOption{chromedp.WithDetachOnCancel()}
	var createdAttachID target.ID
	if attach {
		createdAttachID, err = createAttachedTabTarget(ctx, browserCtx)
		if err != nil {
			return Tab{}, fmt.Errorf("browser: open tab: %w", err)
		}
		ctxOpts = append(ctxOpts, chromedp.WithTargetID(createdAttachID))
	} else if reuseBootstrap {
		ctxOpts = append(ctxOpts, chromedp.WithTargetID(target.ID(candidateBootstrapID)))
	}
	tabCtx, tabCancel := chromedp.NewContext(browserCtx, ctxOpts...)

	if err := runInitWithCaller(ctx, tabCancel, func() error {
		return chromedp.Do(tabCtx)
	}); err != nil {
		closedID := createdAttachID
		if closedID == "" && !reuseBootstrap {
			if c := chromedp.FromContext(tabCtx); c != nil && c.Target != nil {
				closedID = c.Target.TargetID
			}
		}
		tabCancel()
		if closedID != "" {
			cleanupCtx, cleanupCancel := context.WithTimeout(browserCtx, 500*time.Millisecond)
			_, _ = chromedp.CallBrowser(cleanupCtx, target.CloseTarget, target.CloseTargetParams{TargetID: closedID})
			cleanupCancel()
		}
		return Tab{}, fmt.Errorf("browser: open tab: %w", err)
	}

	c := chromedp.FromContext(tabCtx)
	if c == nil || c.Target == nil {
		tabCancel()
		return Tab{}, errors.New("browser: open tab: missing target")
	}
	tabID := string(c.Target.TargetID)

	ts := &tabSession{
		id:        tabID,
		ctx:       tabCtx,
		cancel:    tabCancel,
		snapshots: make(map[string]map[string]nodeEntry),
	}

	e.mu.Lock()
	if e.closed || e.browserCtx != browserCtx {
		e.mu.Unlock()
		tabCancel()
		return Tab{}, errors.New("browser: session closed or restarted")
	}
	e.tabs[tabID] = ts
	e.activeTabID = tabID
	e.mu.Unlock()

	ts.mu.Lock()
	defer ts.mu.Unlock()

	opCtx, opCancel := deriveOpContext(ts.ctx, ctx)
	defer opCancel()

	if reuseBootstrap {
		if _, err := chromedp.CallBrowser(opCtx, target.ActivateTarget, target.ActivateTargetParams{
			TargetID: target.ID(tabID),
		}); err != nil && opCtx.Err() != nil {
			return Tab{}, fmt.Errorf("browser: activate tab %s: %w", tabID, err)
		}
	}

	e.installTabPresence(opCtx, ts)

	if targetURL := strings.TrimSpace(rawURL); targetURL != "" && targetURL != "about:blank" {
		if err := chromedp.Do(opCtx, chromedp.Navigate(targetURL)); err != nil {
			return Tab{}, fmt.Errorf("browser: navigate %q: %w", targetURL, err)
		}
		e.ensureTabPresence(opCtx)
	}

	curURL, err := chromedp.Run(opCtx, chromedp.Location())
	if err != nil {
		curURL = rawURL
	}
	title, err := chromedp.Run(opCtx, chromedp.Title())
	if err != nil {
		title = ""
	}

	return Tab{
		ID:     tabID,
		URL:    curURL,
		Title:  title,
		Active: true,
	}, nil
}

// ActivateTab brings the specified tab to the foreground and sets it as the engine's active tab.
func (e *Engine) ActivateTab(ctx context.Context, tabID string) error {
	if strings.TrimSpace(tabID) == "" {
		return errors.New("browser: empty tab ID")
	}
	browserCtx, running, err := e.activeBrowserSession(ctx)
	if err != nil {
		return err
	}
	if !running {
		return fmt.Errorf("browser: activate tab %s: tab not found", tabID)
	}

	opCtx, cancel := deriveOpContext(browserCtx, ctx)
	defer cancel()

	if _, err := chromedp.CallBrowser(opCtx, target.ActivateTarget, target.ActivateTargetParams{
		TargetID: target.ID(tabID),
	}); err != nil {
		return fmt.Errorf("browser: activate tab %s: %w", tabID, err)
	}

	e.mu.Lock()
	e.activeTabID = tabID
	e.mu.Unlock()
	return nil
}

// CloseTab closes the specified browser tab.
func (e *Engine) CloseTab(ctx context.Context, tabID string) error {
	if strings.TrimSpace(tabID) == "" {
		return errors.New("browser: empty tab ID")
	}
	browserCtx, running, err := e.activeBrowserSession(ctx)
	if err != nil {
		return err
	}
	if !running {
		return fmt.Errorf("browser: close tab %s: tab not found", tabID)
	}

	e.mu.Lock()
	attach := e.sessionAttach
	ts := e.tabs[tabID]
	delete(e.tabs, tabID)
	if e.activeTabID == tabID {
		e.activeTabID = ""
	}
	if e.bootstrapTargetID == tabID {
		e.bootstrapTargetID = ""
	}
	e.mu.Unlock()

	if attach {
		if ts != nil {
			ts.cancel()
		}
		opCtx, cancel := deriveOpContext(browserCtx, ctx)
		defer cancel()

		if _, err := chromedp.CallBrowser(opCtx, target.CloseTarget, target.CloseTargetParams{
			TargetID: target.ID(tabID),
		}); err != nil {
			return fmt.Errorf("browser: close tab %s: %w", tabID, err)
		}
		waitTargetClosed(opCtx, target.ID(tabID))
		return nil
	}

	if ts != nil {
		ts.cancel()
	}

	if browserCtx.Err() != nil {
		e.stopSessionIfCurrent(browserCtx)
		return ctx.Err()
	}

	opCtx, cancel := deriveOpContext(browserCtx, ctx)
	defer cancel()

	needExplicitClose := ts == nil
	var infos []*target.Info
	if !needExplicitClose {
		var listErr error
		infos, listErr = chromedp.Targets(opCtx)
		if listErr != nil {
			if browserCtx.Err() != nil && ctx.Err() == nil {
				e.stopSessionIfCurrent(browserCtx)
				return nil
			}
			return fmt.Errorf("browser: close tab %s: %w", tabID, listErr)
		}
		needExplicitClose = hasPageTarget(infos, target.ID(tabID))
	}

	if needExplicitClose {
		if _, err := chromedp.CallBrowser(opCtx, target.CloseTarget, target.CloseTargetParams{
			TargetID: target.ID(tabID),
		}); err != nil {
			if browserCtx.Err() != nil && ctx.Err() == nil {
				e.stopSessionIfCurrent(browserCtx)
				return nil
			}
			return fmt.Errorf("browser: close tab %s: %w", tabID, err)
		}
		waitTargetClosed(opCtx, target.ID(tabID))
		var listErr error
		infos, listErr = chromedp.Targets(opCtx)
		if listErr != nil {
			if browserCtx.Err() != nil && ctx.Err() == nil {
				e.stopSessionIfCurrent(browserCtx)
				return nil
			}
			return ctx.Err()
		}
	}

	e.mu.Lock()
	bootstrapID := ""
	if e.browserCtx == browserCtx && e.bootstrapTargetID != "" {
		if _, claimed := e.tabs[e.bootstrapTargetID]; !claimed {
			bootstrapID = e.bootstrapTargetID
		}
	}
	e.mu.Unlock()

	remainingPages := 0
	for _, info := range infos {
		if info == nil || info.Type != "page" {
			continue
		}
		id := string(info.TargetID)
		if id == tabID || (bootstrapID != "" && id == bootstrapID) {
			continue
		}
		remainingPages++
	}
	if remainingPages == 0 {
		e.stopSessionIfCurrent(browserCtx)
	}
	return nil
}

func hasPageTarget(infos []*target.Info, id target.ID) bool {
	for _, info := range infos {
		if info != nil && info.Type == "page" && info.TargetID == id {
			return true
		}
	}
	return false
}

func waitTargetClosed(opCtx context.Context, id target.ID) {
	waitCtx, cancel := context.WithTimeout(opCtx, 500*time.Millisecond)
	defer cancel()

	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()

	for {
		infos, err := chromedp.Targets(waitCtx)
		if err != nil || !hasPageTarget(infos, id) {
			return
		}
		select {
		case <-waitCtx.Done():
			return
		case <-ticker.C:
		}
	}
}

// EndSession removes the in-page presence overlay and detaches active CDP target sessions
// from all currently attached tabs without closing the tabs or starting an idle browser.
func (e *Engine) EndSession(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}
	e.mu.Lock()
	if e.closed || len(e.tabs) == 0 {
		e.mu.Unlock()
		return
	}
	detached := make([]*tabSession, 0, len(e.tabs))
	for _, ts := range e.tabs {
		detached = append(detached, ts)
	}
	e.tabs = make(map[string]*tabSession)
	e.mu.Unlock()

	for _, ts := range detached {
		ts.mu.Lock()
		e.removeTabPresence(ts)
		tabCtx := ts.ctx
		tabCancel := ts.cancel
		ts.mu.Unlock()

		if tabCancel != nil {
			tabCancel()
		}
		if tabCtx != nil {
			done := make(chan struct{})
			go func() {
				_ = chromedp.Cancel(tabCtx)
				close(done)
			}()
			timer := time.NewTimer(500 * time.Millisecond)
			select {
			case <-done:
			case <-ctx.Done():
			case <-timer.C:
			}
			timer.Stop()
		}
	}
}

// Snapshot captures the pruned accessibility tree and optional Set-of-Marks JPEG screenshot for a tab.
func (e *Engine) Snapshot(ctx context.Context, opts SnapshotOptions) (cua.Snapshot, error) {
	ts, err := e.resolveTab(ctx, opts.TabID)
	if err != nil {
		return cua.Snapshot{}, err
	}

	ts.mu.Lock()
	defer ts.mu.Unlock()

	return e.captureAndStoreSnapshotLocked(ctx, ts, opts)
}

func (e *Engine) captureAndStoreSnapshotLocked(callerCtx context.Context, ts *tabSession, opts SnapshotOptions) (cua.Snapshot, error) {
	opCtx, cancel := deriveOpContext(ts.ctx, callerCtx)
	defer cancel()

	snapID := fmt.Sprintf("s%d", e.snapSeq.Add(1))
	snap, refs, err := captureSnapshot(opCtx, snapID, opts, e.presenceActive())
	if err != nil {
		return cua.Snapshot{}, err
	}

	ts.storeSnapshot(snapID, refs)
	return snap, nil
}

func (ts *tabSession) storeSnapshot(snapID string, refs map[string]nodeEntry) {
	ts.latestSnapID = snapID
	ts.snapshots[snapID] = refs
	ts.snapOrder = append(ts.snapOrder, snapID)
	for len(ts.snapOrder) > maxSnapshotsPerTab {
		evict := ts.snapOrder[0]
		ts.snapOrder = ts.snapOrder[1:]
		delete(ts.snapshots, evict)
	}
}

func (e *Engine) resolveTab(callerCtx context.Context, tabID string) (*tabSession, error) {
	browserCtx, err := e.ensureStarted(callerCtx)
	if err != nil {
		return nil, err
	}

	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return nil, errors.New("browser: engine is closed")
	}

	requestedID := strings.TrimSpace(tabID)
	if requestedID != "" {
		if ts, ok := e.tabs[requestedID]; ok {
			if ts.ctx.Err() == nil {
				e.mu.Unlock()
				return ts, nil
			}
			delete(e.tabs, requestedID)
		}
	} else if e.activeTabID != "" {
		if ts, ok := e.tabs[e.activeTabID]; ok {
			if ts.ctx.Err() == nil {
				e.mu.Unlock()
				return ts, nil
			}
			delete(e.tabs, e.activeTabID)
			e.activeTabID = ""
		}
	}
	e.mu.Unlock()

	opCtx, cancel := deriveOpContext(browserCtx, callerCtx)
	defer cancel()

	infos, err := chromedp.Targets(opCtx)
	if err != nil {
		return nil, fmt.Errorf("browser: list targets: %w", err)
	}

	var targetID string
	for _, info := range infos {
		if info == nil || info.Type != "page" {
			continue
		}
		id := string(info.TargetID)
		if requestedID == "" || id == requestedID {
			targetID = id
			break
		}
	}

	if targetID == "" {
		if requestedID != "" {
			return nil, fmt.Errorf("browser: tab %s not found", requestedID)
		}
		tab, err := e.OpenTab(callerCtx, "about:blank")
		if err != nil {
			return nil, err
		}
		e.mu.Lock()
		ts := e.tabs[tab.ID]
		e.mu.Unlock()
		if ts == nil {
			return nil, errors.New("browser: tab closed during creation")
		}
		return ts, nil
	}

	return e.attachExistingTarget(callerCtx, browserCtx, targetID)
}

func (e *Engine) attachExistingTarget(callerCtx, browserCtx context.Context, targetID string) (*tabSession, error) {
	e.mu.Lock()
	if ts, ok := e.tabs[targetID]; ok && ts.ctx.Err() == nil {
		if e.activeTabID == "" {
			e.activeTabID = targetID
		}
		e.mu.Unlock()
		return ts, nil
	}
	e.mu.Unlock()

	ctxOpts := []chromedp.ContextOption{
		chromedp.WithTargetID(target.ID(targetID)),
		chromedp.WithDetachOnCancel(),
	}
	tabCtx, tabCancel := chromedp.NewContext(browserCtx, ctxOpts...)

	if err := runInitWithCaller(callerCtx, tabCancel, func() error {
		return chromedp.Do(tabCtx)
	}); err != nil {
		tabCancel()
		return nil, fmt.Errorf("browser: attach tab %s: %w", targetID, err)
	}

	ts := &tabSession{
		id:        targetID,
		ctx:       tabCtx,
		cancel:    tabCancel,
		snapshots: make(map[string]map[string]nodeEntry),
	}

	e.mu.Lock()
	if e.closed || e.browserCtx != browserCtx {
		e.mu.Unlock()
		tabCancel()
		return nil, errors.New("browser: session closed or restarted")
	}
	if existing, ok := e.tabs[targetID]; ok && existing.ctx.Err() == nil {
		if e.bootstrapTargetID == targetID {
			e.bootstrapTargetID = ""
		}
		e.mu.Unlock()
		tabCancel()
		return existing, nil
	}
	e.tabs[targetID] = ts
	if e.bootstrapTargetID == targetID {
		e.bootstrapTargetID = ""
	}
	if e.activeTabID == "" {
		e.activeTabID = targetID
	}
	e.mu.Unlock()

	ts.mu.Lock()
	initOpCtx, initOpCancel := deriveOpContext(ts.ctx, callerCtx)
	e.installTabPresence(initOpCtx, ts)
	initOpCancel()
	ts.mu.Unlock()

	return ts, nil
}
