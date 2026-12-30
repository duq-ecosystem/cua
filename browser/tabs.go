package browser

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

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
	id           string
	mu           sync.Mutex
	ctx          context.Context
	cancel       context.CancelFunc
	latestSnapID string
	snapOrder    []string
	snapshots    map[string]map[string]nodeEntry
}

// Tabs returns all currently open browser page tabs.
func (e *Engine) Tabs(ctx context.Context) ([]Tab, error) {
	browserCtx, err := e.ensureStarted(ctx)
	if err != nil {
		return nil, err
	}

	e.mu.Lock()
	activeID := e.activeTabID
	e.mu.Unlock()

	opCtx, cancel := deriveOpContext(browserCtx, ctx)
	defer cancel()

	infos, err := chromedp.Targets(opCtx)
	if err != nil {
		return nil, fmt.Errorf("browser: list targets: %w", err)
	}

	tabs := make([]Tab, 0, len(infos))
	foundActive := false
	for _, info := range infos {
		if info == nil || info.Type != "page" {
			continue
		}
		id := string(info.TargetID)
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

// OpenTab opens a new browser tab, navigates to rawURL when non-empty, and marks it active.
func (e *Engine) OpenTab(ctx context.Context, rawURL string) (Tab, error) {
	browserCtx, err := e.ensureStarted(ctx)
	if err != nil {
		return Tab{}, err
	}

	attach := e.isAttachMode()

	var ctxOpts []chromedp.ContextOption
	if attach {
		ctxOpts = append(ctxOpts, chromedp.WithDetachOnCancel(), chromedp.WithNewWindow(false))
	}
	tabCtx, tabCancel := chromedp.NewContext(browserCtx, ctxOpts...)

	if err := runInitWithCaller(ctx, tabCancel, func() error {
		return chromedp.Do(tabCtx)
	}); err != nil {
		tabCancel()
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

	if targetURL := strings.TrimSpace(rawURL); targetURL != "" && targetURL != "about:blank" {
		if err := chromedp.Do(opCtx, chromedp.Navigate(targetURL)); err != nil {
			return Tab{}, fmt.Errorf("browser: navigate %q: %w", targetURL, err)
		}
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
	browserCtx, err := e.ensureStarted(ctx)
	if err != nil {
		return err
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
	browserCtx, err := e.ensureStarted(ctx)
	if err != nil {
		return err
	}

	e.mu.Lock()
	attach := e.isAttachMode()
	ts := e.tabs[tabID]
	delete(e.tabs, tabID)
	if e.activeTabID == tabID {
		e.activeTabID = ""
	}
	e.mu.Unlock()

	if ts != nil {
		ts.cancel()
	}

	if ts == nil || attach {
		opCtx, cancel := deriveOpContext(browserCtx, ctx)
		defer cancel()

		if _, err := chromedp.CallBrowser(opCtx, target.CloseTarget, target.CloseTargetParams{
			TargetID: target.ID(tabID),
		}); err != nil {
			return fmt.Errorf("browser: close tab %s: %w", tabID, err)
		}
	}
	return nil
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
	snap, refs, err := captureSnapshot(opCtx, snapID, opts)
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
	attach := e.isAttachMode()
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

	return e.attachExistingTarget(callerCtx, browserCtx, targetID, attach)
}

func (e *Engine) attachExistingTarget(callerCtx, browserCtx context.Context, targetID string, attach bool) (*tabSession, error) {
	e.mu.Lock()
	if ts, ok := e.tabs[targetID]; ok && ts.ctx.Err() == nil {
		if e.activeTabID == "" {
			e.activeTabID = targetID
		}
		e.mu.Unlock()
		return ts, nil
	}
	e.mu.Unlock()

	ctxOpts := []chromedp.ContextOption{chromedp.WithTargetID(target.ID(targetID))}
	if attach {
		ctxOpts = append(ctxOpts, chromedp.WithDetachOnCancel())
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
		e.mu.Unlock()
		tabCancel()
		return existing, nil
	}
	e.tabs[targetID] = ts
	if e.activeTabID == "" {
		e.activeTabID = targetID
	}
	e.mu.Unlock()
	return ts, nil
}
