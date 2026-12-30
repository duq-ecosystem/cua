package browser

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"time"

	cdpbrowser "github.com/chromedp/cdproto/browser"
	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/target"
	"github.com/chromedp/chromedp"
	"github.com/chromedp/chromedp/remote"
)

// Mode controls whether the browser engine launches its own Chromium process or attaches to an existing one.
type Mode string

const (
	ModeManaged Mode = "managed"
	ModeAttach  Mode = "attach"
)

// Config configures a browser Engine.
type Config struct {
	Mode        Mode
	BinaryPath  string
	UserDataDir string
	CDPEndpoint string
	Headless    bool
	// PresenceLabel enables a non-interactive visual presence border and corner badge on
	// headed tabs when non-empty (ignored when Headless is true).
	PresenceLabel string
	// PresenceColor sets the CSS color of the presence border and indicator dot
	// (defaults to "#F59E0B" when PresenceLabel is non-empty and PresenceColor is empty).
	PresenceColor string

	forcePresenceForTest bool
}

// Engine manages a Chromium session (managed or attached) and exposes tab, snapshot, and action operations.
type Engine struct {
	cfg Config

	mu                sync.Mutex
	baseCtx           context.Context
	baseCancel        context.CancelFunc
	allocCtx          context.Context
	allocCancel       context.CancelFunc
	browserCtx        context.Context
	browserCancel     context.CancelFunc
	started           bool
	closed            bool
	starting          chan struct{}
	bootstrapTargetID string
	activeTabID       string
	tabs              map[string]*tabSession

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
			e.bootstrapTargetID = ""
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

		allocCtx, allocCancel, browserCtx, browserCancel, bootstrapID, startErr := startBrowserSession(callerCtx, baseCtx, cfg, attach)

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
		e.bootstrapTargetID = bootstrapID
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
	bootstrapTargetID string,
	err error,
) {
	if attach {
		attachCtx, attachCancel := deriveOpContext(baseCtx, callerCtx)
		wsURL, err := resolveAttachEndpoint(attachCtx, cfg)
		attachCancel()
		if err != nil {
			return nil, nil, nil, nil, "", err
		}
		allocCtx, allocCancel = remote.NewAllocator(baseCtx, wsURL)
		browserCtx, browserCancel = chromedp.NewContext(allocCtx, chromedp.WithDetachOnCancel())
	} else {
		execOpts := make([]chromedp.ExecAllocatorOption, 0, len(chromedp.DefaultExecAllocatorOptions)+9)
		execOpts = append(execOpts, chromedp.DefaultExecAllocatorOptions[:]...)
		if !cfg.Headless {
			execOpts = append(execOpts, chromedp.VisibleWindow)
		}
		if shouldDisableChromiumSandbox(cfg.Headless, os.Geteuid()) {
			execOpts = append(execOpts, chromedp.NoSandbox)
		}
		execOpts = append(execOpts,
			chromedp.DisableGPU,
			chromedp.Flag("disable-dev-shm-usage", true),
			chromedp.Flag("force-renderer-accessibility", true),
			chromedp.Flag("hide-crash-restore-bubble", true),
			chromedp.Flag("disable-session-crashed-bubble", true),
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
		infos, err := chromedp.Targets(browserCtx)
		if err != nil {
			return err
		}
		if attach {
			return nil
		}
		for _, info := range infos {
			if info != nil && info.Type == "page" && info.TargetID != "" {
				bootstrapTargetID = string(info.TargetID)
				return nil
			}
		}
		id, err := waitFirstPageTarget(browserCtx)
		if err != nil {
			return err
		}
		bootstrapTargetID = id
		return nil
	}); err != nil {
		browserCancel()
		allocCancel()
		return nil, nil, nil, nil, "", fmt.Errorf("browser: start session: %w", err)
	}

	return allocCtx, allocCancel, browserCtx, browserCancel, bootstrapTargetID, nil
}

func waitFirstPageTarget(browserCtx context.Context) (string, error) {
	ch := make(chan string, 1)
	lctx, lcancel := context.WithCancel(browserCtx)
	defer lcancel()

	if err := chromedp.ListenBrowser(lctx, func(ev any) {
		var info *target.Info
		switch e := ev.(type) {
		case *target.EventTargetCreated:
			info = e.TargetInfo
		case *target.EventTargetInfoChanged:
			info = e.TargetInfo
		default:
			return
		}
		if info != nil && info.Type == "page" && info.TargetID != "" {
			select {
			case ch <- string(info.TargetID):
			default:
			}
		}
	}); err != nil {
		return "", err
	}

	if _, err := chromedp.CallBrowser(lctx, target.SetDiscoverTargets, target.SetDiscoverTargetsParams{
		Discover: true,
	}); err != nil {
		return "", err
	}

	select {
	case <-lctx.Done():
		return "", lctx.Err()
	case id := <-ch:
		return id, nil
	}
}

func shouldDisableChromiumSandbox(headless bool, euid int) bool {
	return headless || euid == 0
}

func gracefulCloseManagedBrowser(browserCtx context.Context, attach bool) {
	if attach || browserCtx == nil || browserCtx.Err() != nil {
		return
	}
	graceCtx, graceCancel := context.WithTimeout(browserCtx, 400*time.Millisecond)
	defer graceCancel()
	if _, err := chromedp.CallBrowser(graceCtx, cdpbrowser.Close, cdp.Empty{}); err == nil {
		select {
		case <-browserCtx.Done():
		case <-graceCtx.Done():
		}
	}
}

func (e *Engine) stopSessionIfCurrent(browserCtx context.Context) {
	e.mu.Lock()
	if e.closed || !e.started || e.browserCtx != browserCtx {
		e.mu.Unlock()
		return
	}
	if browserCtx.Err() == nil && len(e.tabs) > 0 {
		e.mu.Unlock()
		return
	}
	attach := e.isAttachMode()
	tabs := make([]*tabSession, 0, len(e.tabs))
	for _, ts := range e.tabs {
		tabs = append(tabs, ts)
	}
	clear(e.tabs)
	e.activeTabID = ""
	e.bootstrapTargetID = ""
	browserCancel := e.browserCancel
	allocCancel := e.allocCancel
	e.browserCtx = nil
	e.browserCancel = nil
	e.allocCtx = nil
	e.allocCancel = nil
	e.started = false
	e.mu.Unlock()

	for _, ts := range tabs {
		if ts.cancel != nil {
			ts.cancel()
		}
	}
	gracefulCloseManagedBrowser(browserCtx, attach)
	if browserCancel != nil {
		browserCancel()
	}
	if allocCancel != nil {
		allocCancel()
	}
}

// Close shuts down the browser engine, terminating managed processes or detaching cleanly from attached browsers.
func (e *Engine) Close() error {
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return nil
	}
	e.closed = true
	attach := e.isAttachMode()
	tabs := make([]*tabSession, 0, len(e.tabs))
	for _, ts := range e.tabs {
		tabs = append(tabs, ts)
	}
	clear(e.tabs)
	e.activeTabID = ""
	e.bootstrapTargetID = ""
	browserCtx := e.browserCtx
	browserCancel := e.browserCancel
	allocCancel := e.allocCancel
	baseCancel := e.baseCancel
	e.mu.Unlock()

	for _, ts := range tabs {
		if attach {
			e.removeTabPresence(ts)
		}
		if ts.cancel != nil {
			ts.cancel()
		}
	}
	gracefulCloseManagedBrowser(browserCtx, attach)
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
