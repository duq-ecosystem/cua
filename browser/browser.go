package browser

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"unicode"

	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/dom"
	"github.com/chromedp/cdproto/input"
	"github.com/chromedp/cdproto/runtime"
	"github.com/chromedp/cdproto/target"
	"github.com/chromedp/chromedp"
	"github.com/chromedp/chromedp/kb"
	"github.com/chromedp/chromedp/remote"
	"github.com/duq-ecosystem/cua"
)

// Mode controls whether the browser engine launches its own Chromium process or attaches to an existing one.
type Mode string

const (
	ModeManaged Mode = "managed"
	ModeAttach  Mode = "attach"
)

const maxSnapshotsPerTab = 16

// Config configures a browser Engine.
type Config struct {
	Mode        Mode
	BinaryPath  string
	UserDataDir string
	CDPEndpoint string
	Headless    bool
}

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

// Engine manages a Chromium session (managed or attached) and exposes tab, snapshot, and action operations.
type Engine struct {
	cfg Config

	mu            sync.Mutex
	baseCtx       context.Context
	baseCancel    context.CancelFunc
	allocCtx      context.Context
	allocCancel   context.CancelFunc
	browserCtx    context.Context
	browserCancel context.CancelFunc
	started       bool
	closed        bool
	starting      chan struct{}
	activeTabID   string
	tabs          map[string]*tabSession

	snapSeq atomic.Uint64
}

// New creates a new Engine with the supplied configuration.
func New(cfg Config) *Engine {
	baseCtx, baseCancel := context.WithCancel(context.Background())
	return &Engine{
		cfg:        cfg,
		baseCtx:    baseCtx,
		baseCancel: baseCancel,
		tabs:       make(map[string]*tabSession),
	}
}

func (e *Engine) isAttachMode() bool {
	return e.cfg.Mode == ModeAttach
}

func (e *Engine) ensureStarted(callerCtx context.Context) (context.Context, error) {
	for {
		if err := callerCtx.Err(); err != nil {
			return nil, err
		}

		e.mu.Lock()
		if e.closed {
			e.mu.Unlock()
			return nil, errors.New("browser: engine is closed")
		}
		if e.started && e.browserCtx != nil && e.browserCtx.Err() == nil {
			browserCtx := e.browserCtx
			e.mu.Unlock()
			return browserCtx, nil
		}
		if waitCh := e.starting; waitCh != nil {
			baseCtx := e.baseCtx
			e.mu.Unlock()
			select {
			case <-waitCh:
				continue
			case <-callerCtx.Done():
				return nil, callerCtx.Err()
			case <-baseCtx.Done():
				return nil, errors.New("browser: engine is closed")
			}
		}

		var staleTabs []*tabSession
		var staleBrowserCancel context.CancelFunc
		var staleAllocCancel context.CancelFunc
		if e.started {
			for _, ts := range e.tabs {
				staleTabs = append(staleTabs, ts)
			}
			clear(e.tabs)
			e.activeTabID = ""
			staleBrowserCancel = e.browserCancel
			staleAllocCancel = e.allocCancel
			e.browserCtx = nil
			e.browserCancel = nil
			e.allocCtx = nil
			e.allocCancel = nil
			e.started = false
		}

		waitCh := make(chan struct{})
		e.starting = waitCh
		baseCtx := e.baseCtx
		cfg := e.cfg
		attach := e.isAttachMode()
		e.mu.Unlock()

		for _, ts := range staleTabs {
			if ts.cancel != nil {
				ts.cancel()
			}
		}
		if staleBrowserCancel != nil {
			staleBrowserCancel()
		}
		if staleAllocCancel != nil {
			staleAllocCancel()
		}

		allocCtx, allocCancel, browserCtx, browserCancel, startErr := startBrowserSession(callerCtx, baseCtx, cfg, attach)

		e.mu.Lock()
		e.starting = nil
		close(waitCh)
		if startErr != nil {
			e.mu.Unlock()
			return nil, startErr
		}
		if e.closed {
			e.mu.Unlock()
			if browserCancel != nil {
				browserCancel()
			}
			if allocCancel != nil {
				allocCancel()
			}
			return nil, errors.New("browser: engine is closed")
		}
		e.allocCtx = allocCtx
		e.allocCancel = allocCancel
		e.browserCtx = browserCtx
		e.browserCancel = browserCancel
		e.started = true
		e.mu.Unlock()
		return browserCtx, nil
	}
}

func startBrowserSession(callerCtx, baseCtx context.Context, cfg Config, attach bool) (
	allocCtx context.Context,
	allocCancel context.CancelFunc,
	browserCtx context.Context,
	browserCancel context.CancelFunc,
	err error,
) {
	if attach {
		attachCtx, attachCancel := deriveOpContext(baseCtx, callerCtx)
		wsURL, err := resolveAttachEndpoint(attachCtx, cfg)
		attachCancel()
		if err != nil {
			return nil, nil, nil, nil, err
		}
		allocCtx, allocCancel = remote.NewAllocator(baseCtx, wsURL)
		browserCtx, browserCancel = chromedp.NewContext(allocCtx, chromedp.WithDetachOnCancel())
	} else {
		execOpts := make([]chromedp.ExecAllocatorOption, 0, len(chromedp.DefaultExecAllocatorOptions)+6)
		execOpts = append(execOpts, chromedp.DefaultExecAllocatorOptions[:]...)
		if !cfg.Headless {
			execOpts = append(execOpts, chromedp.VisibleWindow)
		}
		execOpts = append(execOpts,
			chromedp.NoSandbox,
			chromedp.DisableGPU,
			chromedp.Flag("disable-dev-shm-usage", true),
			chromedp.WindowSize(defaultViewportW, defaultViewportH),
		)
		if cfg.BinaryPath != "" {
			execOpts = append(execOpts, chromedp.ExecPath(cfg.BinaryPath))
		}
		if cfg.UserDataDir != "" {
			execOpts = append(execOpts, chromedp.UserDataDir(cfg.UserDataDir))
		}
		allocCtx, allocCancel = chromedp.NewExecAllocator(baseCtx, execOpts...)
		browserCtx, browserCancel = chromedp.NewContext(allocCtx)
	}

	if err := runInitWithCaller(callerCtx, func() {
		browserCancel()
		allocCancel()
	}, func() error {
		_, err := chromedp.Targets(browserCtx)
		return err
	}); err != nil {
		browserCancel()
		allocCancel()
		return nil, nil, nil, nil, fmt.Errorf("browser: start session: %w", err)
	}

	return allocCtx, allocCancel, browserCtx, browserCancel, nil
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

// Act executes a sequence of actions on a tab against refs from snapshotID and returns a refreshed Snapshot.
func (e *Engine) Act(ctx context.Context, tabID, snapshotID string, steps []cua.Action, vision bool, hooks cua.Hooks) (cua.ActResult, error) {
	ts, err := e.resolveTab(ctx, tabID)
	if err != nil {
		return cua.ActResult{}, err
	}

	ts.mu.Lock()
	defer ts.mu.Unlock()

	resolvedTabID := ts.id
	snapOpts := SnapshotOptions{TabID: resolvedTabID, Vision: vision, Marks: vision}

	snapID := strings.TrimSpace(snapshotID)
	if snapID == "" {
		snapID = ts.latestSnapID
	}
	snapRefs := ts.snapshots[snapID]

	var evalOut string
	for i, step := range steps {
		if hooks.ShouldInterrupt != nil {
			if reason, stop := hooks.ShouldInterrupt(); stop {
				freshSnap, snapErr := e.captureAndStoreSnapshotLocked(ctx, ts, snapOpts)
				if snapErr != nil {
					return cua.ActResult{
						Completed:       i,
						Interrupted:     true,
						InterruptReason: reason,
						EvalOutput:      evalOut,
					}, snapErr
				}
				return cua.ActResult{
					Completed:       i,
					Interrupted:     true,
					InterruptReason: reason,
					EvalOutput:      evalOut,
					Snapshot:        freshSnap,
				}, nil
			}
		}

		opCtx, cancel := deriveOpContext(ts.ctx, ctx)
		target, err := resolveStepTarget(opCtx, step, snapID, snapRefs)
		if err != nil {
			cancel()
			freshSnap, _ := e.captureAndStoreSnapshotLocked(ctx, ts, snapOpts)
			return cua.ActResult{
				Completed:  i,
				EvalOutput: evalOut,
				Snapshot:   freshSnap,
			}, fmt.Errorf("%w at step %d", err, i)
		}

		if hooks.OnStep != nil {
			hooks.OnStep(i, step, target.boundsPtr())
		}

		stepEval, err := executeActionStep(opCtx, step, target)
		releaseRemoteObject(opCtx, target.objectID)
		cancel()
		if err != nil {
			freshSnap, _ := e.captureAndStoreSnapshotLocked(ctx, ts, snapOpts)
			return cua.ActResult{
				Completed:  i,
				EvalOutput: evalOut,
				Snapshot:   freshSnap,
			}, err
		}
		if step.Kind == cua.ActEvalJS {
			evalOut = stepEval
		}
	}

	freshSnap, err := e.captureAndStoreSnapshotLocked(ctx, ts, snapOpts)
	if err != nil {
		return cua.ActResult{
			Completed:  len(steps),
			EvalOutput: evalOut,
		}, err
	}
	return cua.ActResult{
		Completed:  len(steps),
		EvalOutput: evalOut,
		Snapshot:   freshSnap,
	}, nil
}

type resolvedTarget struct {
	hasRef    bool
	backendID cdp.BackendNodeID
	objectID  runtime.RemoteObjectID
	bounds    cua.Rect
	hasBounds bool
}

func (t resolvedTarget) boundsPtr() *cua.Rect {
	if !t.hasBounds {
		return nil
	}
	r := t.bounds
	return &r
}

func (t resolvedTarget) center(step cua.Action) (float64, float64) {
	if t.hasBounds {
		return float64(t.bounds.X) + float64(t.bounds.W)/2.0,
			float64(t.bounds.Y) + float64(t.bounds.H)/2.0
	}
	return float64(step.X), float64(step.Y)
}

func resolveStepTarget(opCtx context.Context, step cua.Action, snapID string, snapRefs map[string]nodeEntry) (resolvedTarget, error) {
	refKey := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(step.Ref), "@"))
	if refKey == "" {
		return resolvedTarget{}, nil
	}

	entry, ok := snapRefs[refKey]
	if !ok {
		return resolvedTarget{}, fmt.Errorf("browser: unknown ref @%s in snapshot %q", refKey, snapID)
	}

	resNode, err := chromedp.Call(opCtx, dom.ResolveNode, dom.ResolveNodeParams{
		BackendNodeID: entry.backendID,
	})
	if err != nil || resNode.Object == nil || resNode.Object.ObjectID == "" {
		return resolvedTarget{}, fmt.Errorf("browser: stale ref @%s disappeared or detached", refKey)
	}

	const checkConnectedJS = `function() {
  if (!this || !this.isConnected) return false;
  if (this instanceof Element && window.getComputedStyle(this).visibility === 'hidden') return false;
  if (typeof this.scrollIntoView === 'function') {
    this.scrollIntoView({block: 'nearest', inline: 'nearest'});
  }
  return true;
}`
	callRes, err := chromedp.Call(opCtx, runtime.CallFunctionOn, runtime.CallFunctionOnParams{
		ObjectID:            resNode.Object.ObjectID,
		FunctionDeclaration: checkConnectedJS,
		ReturnByValue:       boolPtr(true),
	})
	if err != nil || !remoteBoolTrue(callRes) {
		releaseRemoteObject(opCtx, resNode.Object.ObjectID)
		return resolvedTarget{}, fmt.Errorf("browser: stale ref @%s disappeared or detached", refKey)
	}

	liveBounds, err := queryElementBounds(opCtx, entry.backendID)
	if err != nil || liveBounds.W <= 0 || liveBounds.H <= 0 {
		releaseRemoteObject(opCtx, resNode.Object.ObjectID)
		return resolvedTarget{}, fmt.Errorf("browser: stale ref @%s disappeared or detached", refKey)
	}

	return resolvedTarget{
		hasRef:    true,
		backendID: entry.backendID,
		objectID:  resNode.Object.ObjectID,
		bounds:    liveBounds,
		hasBounds: true,
	}, nil
}

func remoteBoolTrue(res runtime.CallFunctionOnResult) bool {
	if res.ExceptionDetails != nil || res.Result == nil {
		return false
	}
	return strings.TrimSpace(string(res.Result.Value)) == "true"
}

func executeActionStep(opCtx context.Context, step cua.Action, target resolvedTarget) (string, error) {
	switch step.Kind {
	case cua.ActClick:
		cx, cy := target.center(step)
		return "", chromedp.Do(opCtx, chromedp.MouseClickXY(cx, cy, chromedp.ButtonLeft, chromedp.ClickCount(1)))
	case cua.ActDoubleClick:
		cx, cy := target.center(step)
		return "", chromedp.Do(opCtx,
			chromedp.MouseClickXY(cx, cy, chromedp.ButtonLeft, chromedp.ClickCount(1)),
			chromedp.MouseClickXY(cx, cy, chromedp.ButtonLeft, chromedp.ClickCount(2)),
		)
	case cua.ActRightClick:
		cx, cy := target.center(step)
		return "", chromedp.Do(opCtx, chromedp.MouseClickXY(cx, cy, chromedp.ButtonRight, chromedp.ClickCount(1)))
	case cua.ActHover:
		cx, cy := target.center(step)
		return "", chromedp.Do(opCtx, chromedp.MouseEvent(input.DispatchMouseEventTypeMouseMoved, cx, cy))
	case cua.ActFill:
		return "", fillElement(opCtx, target, step.Text)
	case cua.ActType:
		return "", typeText(opCtx, target, step.Text)
	case cua.ActPress:
		return "", pressKey(opCtx, target, step)
	case cua.ActSelect:
		return "", selectOption(opCtx, target, step.Text)
	case cua.ActScroll:
		cx, cy := target.center(step)
		if !target.hasBounds && step.X == 0 && step.Y == 0 {
			if vpW, vpH, err := queryViewport(opCtx); err == nil {
				cx = float64(vpW) / 2.0
				cy = float64(vpH) / 2.0
			}
		}
		return "", dispatchMouseWheel(opCtx, cx, cy, float64(step.DeltaX), float64(step.DeltaY))
	case cua.ActDrag:
		fromX, fromY := target.center(step)
		return "", chromedp.Do(opCtx, chromedp.DragAndDropXY(fromX, fromY, float64(step.ToX), float64(step.ToY)))
	case cua.ActNavigate:
		return "", chromedp.Do(opCtx, chromedp.Navigate(step.Text))
	case cua.ActEvalJS:
		return evalJS(opCtx, step.Text)
	case cua.ActWaitSettle:
		return "", waitSettle(opCtx, step.TimeoutMs)
	default:
		return "", fmt.Errorf("browser: unsupported action kind %q", step.Kind)
	}
}

// mouseWheelParams serializes both deltaX and deltaY even when zero, as Chromium's
// Input.dispatchMouseEvent mouseWheel handler rejects requests where omitzero drops deltaX or deltaY.
type mouseWheelParams struct {
	Type   input.DispatchMouseEventType `json:"type"`
	X      float64                      `json:"x"`
	Y      float64                      `json:"y"`
	DeltaX float64                      `json:"deltaX"`
	DeltaY float64                      `json:"deltaY"`
}

var dispatchMouseWheelCmd = cdp.Command[mouseWheelParams, cdp.Empty]{Method: input.CommandDispatchMouseEvent}

func dispatchMouseWheel(opCtx context.Context, x, y, deltaX, deltaY float64) error {
	if _, err := chromedp.Call(opCtx, dispatchMouseWheelCmd, mouseWheelParams{
		Type:   input.DispatchMouseEventTypeMouseWheel,
		X:      x,
		Y:      y,
		DeltaX: deltaX,
		DeltaY: deltaY,
	}); err != nil {
		return err
	}
	// Chromium commits mouseWheel scrolling asynchronously on the compositor frame;
	// wait for a paint tick so subsequent actions and snapshots observe updated scroll offsets.
	_, _ = chromedp.Call(opCtx, runtime.Evaluate, runtime.EvaluateParams{
		Expression:    `new Promise(function(r) { if (document.hidden) { setTimeout(r, 0); } else { requestAnimationFrame(function() { requestAnimationFrame(r); }); } })`,
		AwaitPromise:  boolPtr(true),
		ReturnByValue: boolPtr(true),
	})
	return opCtx.Err()
}

func releaseRemoteObject(opCtx context.Context, objID runtime.RemoteObjectID) {
	if objID == "" {
		return
	}
	_, _ = chromedp.Call(opCtx, runtime.ReleaseObject, runtime.ReleaseObjectParams{ObjectID: objID})
}

func resolveTargetObjectID(opCtx context.Context, target resolvedTarget) (runtime.RemoteObjectID, error) {
	if target.hasRef && target.objectID != "" {
		return target.objectID, nil
	}
	res, err := chromedp.Call(opCtx, runtime.Evaluate, runtime.EvaluateParams{
		Expression:    "document.activeElement",
		ReturnByValue: boolPtr(false),
	})
	if err != nil {
		return "", err
	}
	if res.ExceptionDetails != nil || res.Result == nil || res.Result.ObjectID == "" {
		return "", errors.New("browser: no active element")
	}
	return res.Result.ObjectID, nil
}

func fillElement(opCtx context.Context, target resolvedTarget, value string) error {
	objID, err := resolveTargetObjectID(opCtx, target)
	if err != nil {
		return err
	}
	if !target.hasRef {
		defer releaseRemoteObject(opCtx, objID)
	}
	const fillJS = `function(val) {
  const el = this;
  if (!el || el === document.body && !el.isContentEditable) {
    throw new Error("no fillable target element");
  }
  if (typeof el.focus === "function") el.focus();
  if (el.isContentEditable) {
    el.textContent = val;
  } else {
    let proto = null;
    if (el.tagName === "TEXTAREA") {
      proto = window.HTMLTextAreaElement && window.HTMLTextAreaElement.prototype;
    } else if (el.tagName === "INPUT") {
      proto = window.HTMLInputElement && window.HTMLInputElement.prototype;
    }
    const desc = proto ? Object.getOwnPropertyDescriptor(proto, "value") : null;
    if (desc && typeof desc.set === "function") {
      desc.set.call(el, val);
    } else {
      el.value = val;
    }
  }
  el.dispatchEvent(new Event("input", { bubbles: true }));
  el.dispatchEvent(new Event("change", { bubbles: true }));
}`
	res, err := chromedp.Call(opCtx, runtime.CallFunctionOn, runtime.CallFunctionOnParams{
		ObjectID:            objID,
		FunctionDeclaration: fillJS,
		Arguments: []*runtime.CallArgument{
			{Value: mustJSONBytes(value)},
		},
		ReturnByValue: boolPtr(true),
	})
	if err != nil {
		return err
	}
	if res.ExceptionDetails != nil {
		return fmt.Errorf("browser: fill failed: %s", formatException(res.ExceptionDetails))
	}
	return nil
}

func selectOption(opCtx context.Context, target resolvedTarget, want string) error {
	objID, err := resolveTargetObjectID(opCtx, target)
	if err != nil {
		return err
	}
	if !target.hasRef {
		defer releaseRemoteObject(opCtx, objID)
	}
	const selectJS = `function(want) {
  const el = this;
  if (!el || el.tagName !== "SELECT") {
    throw new Error("target element is not a <select>");
  }
  const opts = Array.from(el.options || []);
  const match = opts.find(function(o) {
    return o.value === want || o.label === want || (o.textContent || "").trim() === want;
  });
  if (!match) {
    throw new Error("option not found: " + want);
  }
  match.selected = true;
  el.dispatchEvent(new Event("input", { bubbles: true }));
  el.dispatchEvent(new Event("change", { bubbles: true }));
  return match.value;
}`
	res, err := chromedp.Call(opCtx, runtime.CallFunctionOn, runtime.CallFunctionOnParams{
		ObjectID:            objID,
		FunctionDeclaration: selectJS,
		Arguments: []*runtime.CallArgument{
			{Value: mustJSONBytes(want)},
		},
		ReturnByValue: boolPtr(true),
	})
	if err != nil {
		return err
	}
	if res.ExceptionDetails != nil {
		return fmt.Errorf("browser: select failed: %s", formatException(res.ExceptionDetails))
	}
	return nil
}

func focusTargetIfRef(opCtx context.Context, target resolvedTarget) error {
	if !target.hasRef {
		return nil
	}
	_, err := chromedp.Call(opCtx, dom.Focus, dom.FocusParams{BackendNodeID: target.backendID})
	return err
}

func typeText(opCtx context.Context, target resolvedTarget, text string) error {
	if err := focusTargetIfRef(opCtx, target); err != nil {
		return err
	}
	if text == "" {
		return nil
	}

	var mapped strings.Builder
	flushMapped := func() error {
		if mapped.Len() == 0 {
			return nil
		}
		err := chromedp.Do(opCtx, chromedp.KeyEvent(mapped.String()))
		mapped.Reset()
		return err
	}

	for _, r := range text {
		if _, ok := kb.Keys[r]; ok {
			mapped.WriteRune(r)
			continue
		}
		if err := flushMapped(); err != nil {
			return err
		}
		if _, err := chromedp.Call(opCtx, input.InsertText, input.InsertTextParams{Text: string(r)}); err != nil {
			return err
		}
	}
	return flushMapped()
}

var namedKeys = map[string]string{
	"enter":      kb.Enter,
	"return":     kb.Enter,
	"tab":        kb.Tab,
	"escape":     kb.Escape,
	"esc":        kb.Escape,
	"backspace":  kb.Backspace,
	"delete":     kb.Delete,
	"del":        kb.Delete,
	"space":      " ",
	"arrowup":    kb.ArrowUp,
	"up":         kb.ArrowUp,
	"arrowdown":  kb.ArrowDown,
	"down":       kb.ArrowDown,
	"arrowleft":  kb.ArrowLeft,
	"left":       kb.ArrowLeft,
	"arrowright": kb.ArrowRight,
	"right":      kb.ArrowRight,
	"home":       kb.Home,
	"end":        kb.End,
	"pageup":     kb.PageUp,
	"pagedown":   kb.PageDown,
	"insert":     kb.Insert,
	"f1":         kb.F1,
	"f2":         kb.F2,
	"f3":         kb.F3,
	"f4":         kb.F4,
	"f5":         kb.F5,
	"f6":         kb.F6,
	"f7":         kb.F7,
	"f8":         kb.F8,
	"f9":         kb.F9,
	"f10":        kb.F10,
	"f11":        kb.F11,
	"f12":        kb.F12,
}

func pressKey(opCtx context.Context, target resolvedTarget, step cua.Action) error {
	if err := focusTargetIfRef(opCtx, target); err != nil {
		return err
	}
	keySpec := strings.TrimSpace(step.Key)
	if keySpec == "" {
		keySpec = strings.TrimSpace(step.Text)
	}
	if keySpec == "" {
		return errors.New("browser: press action requires key")
	}

	mapped, mods, err := parseKeyChord(keySpec)
	if err != nil {
		return err
	}

	var opts []chromedp.KeyOption
	if mods != kb.ModifierNone {
		opts = append(opts, chromedp.KeyModifiers(mods))
	}
	return chromedp.Do(opCtx, chromedp.KeyEvent(mapped, opts...))
}

func parseKeyChord(spec string) (string, kb.Modifier, error) {
	if spec == "+" {
		return "+", kb.ModifierNone, nil
	}

	var parts []string
	if strings.HasSuffix(spec, "++") {
		prefix := strings.TrimSuffix(spec, "++")
		if prefix != "" {
			parts = strings.Split(prefix, "+")
		}
		parts = append(parts, "+")
	} else {
		parts = strings.Split(spec, "+")
	}

	mods := kb.ModifierNone
	for i := range len(parts) - 1 {
		tok := strings.ToLower(strings.TrimSpace(parts[i]))
		switch tok {
		case "ctrl", "control":
			mods |= kb.ModifierCtrl
		case "alt", "option":
			mods |= kb.ModifierAlt
		case "shift":
			mods |= kb.ModifierShift
		case "meta", "cmd", "command", "super":
			mods |= kb.ModifierMeta
		default:
			return "", kb.ModifierNone, fmt.Errorf("browser: unknown key modifier %q in %q", parts[i], spec)
		}
	}

	rawKey := parts[len(parts)-1]
	if rawKey == "" {
		rawKey = " "
	}
	if mapped, ok := namedKeys[strings.ToLower(strings.TrimSpace(rawKey))]; ok {
		return mapped, mods, nil
	}
	runes := []rune(rawKey)
	if len(runes) == 1 {
		r := runes[0]
		if unicode.IsUpper(r) {
			if mods == kb.ModifierNone {
				mods |= kb.ModifierShift
			} else if mods&kb.ModifierShift == 0 {
				r = unicode.ToLower(r)
			}
		} else if unicode.IsLower(r) && mods&kb.ModifierShift != 0 {
			r = unicode.ToUpper(r)
		}
		return string(r), mods, nil
	}
	return "", kb.ModifierNone, fmt.Errorf("browser: unknown key %q", spec)
}

func evalJS(opCtx context.Context, expr string) (string, error) {
	res, err := chromedp.Call(opCtx, runtime.Evaluate, runtime.EvaluateParams{
		Expression:    expr,
		AwaitPromise:  boolPtr(true),
		ReturnByValue: boolPtr(true),
	})
	if err != nil {
		return "", err
	}
	if res.ExceptionDetails != nil {
		return "", fmt.Errorf("browser: eval_js exception: %s", formatException(res.ExceptionDetails))
	}
	if res.Result == nil || res.Result.Type == runtime.RemoteObjectTypeUndefined {
		return "", nil
	}
	if len(res.Result.Value) > 0 {
		raw := string(res.Result.Value)
		if unquoted, ok := tryUnquoteString(raw); ok {
			return unquoted, nil
		}
		return raw, nil
	}
	return res.Result.Description, nil
}

func tryUnquoteString(raw string) (string, bool) {
	if len(raw) >= 2 && raw[0] == '"' && raw[len(raw)-1] == '"' {
		var s string
		if err := json.Unmarshal([]byte(raw), &s); err == nil {
			return s, true
		}
	}
	return "", false
}

func formatException(ex *runtime.ExceptionDetails) string {
	if ex == nil {
		return "unknown error"
	}
	if ex.Exception != nil && ex.Exception.Description != "" {
		return ex.Exception.Description
	}
	if ex.Text != "" {
		return ex.Text
	}
	return "script exception"
}

// Close shuts down the browser engine, terminating managed processes or detaching cleanly from attached browsers.
func (e *Engine) Close() error {
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return nil
	}
	e.closed = true
	tabs := make([]*tabSession, 0, len(e.tabs))
	for _, ts := range e.tabs {
		tabs = append(tabs, ts)
	}
	clear(e.tabs)
	e.activeTabID = ""
	browserCancel := e.browserCancel
	allocCancel := e.allocCancel
	baseCancel := e.baseCancel
	e.mu.Unlock()

	for _, ts := range tabs {
		if ts.cancel != nil {
			ts.cancel()
		}
	}
	if browserCancel != nil {
		browserCancel()
	}
	if allocCancel != nil {
		allocCancel()
	}
	if baseCancel != nil {
		baseCancel()
	}
	return nil
}

func deriveOpContext(tabCtx, callerCtx context.Context) (context.Context, context.CancelFunc) {
	var opCtx context.Context
	var cancel context.CancelFunc
	if dl, ok := callerCtx.Deadline(); ok {
		opCtx, cancel = context.WithDeadline(tabCtx, dl)
	} else {
		opCtx, cancel = context.WithCancel(tabCtx)
	}
	stop := context.AfterFunc(callerCtx, cancel)
	return opCtx, func() {
		stop()
		cancel()
	}
}

func runInitWithCaller(callerCtx context.Context, cancelInit context.CancelFunc, fn func() error) error {
	if err := callerCtx.Err(); err != nil {
		return err
	}
	stop := context.AfterFunc(callerCtx, cancelInit)
	err := fn()
	if !stop() && callerCtx.Err() != nil {
		return callerCtx.Err()
	}
	return err
}

func boolPtr(v bool) *bool {
	return &v
}

func mustJSONBytes(s string) []byte {
	b, _ := json.Marshal(s)
	return b
}
