package browser

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	cdpbrowser "github.com/chromedp/cdproto/browser"
	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/target"
	"github.com/chromedp/chromedp"
	"github.com/chromedp/chromedp/remote"
)

// Mode controls whether the browser engine connects via ExtensionBridge / CDP attach or launches a managed Chromium process.
type Mode string

const (
	ModeAuto    Mode = "auto"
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
	// headed tabs when non-empty (ignored when Headless is true), and names the tab group
	// created by the browser bridge extension.
	PresenceLabel string
	// PresenceColor sets the CSS color of the presence border, indicator dot, and tab group
	// (defaults to "#F59E0B" -> "orange" when PresenceLabel is non-empty and PresenceColor is empty).
	PresenceColor string
	// ExtensionBridge supplies an already-running loopback ExtensionBridge for ModeAuto.
	ExtensionBridge *ExtensionBridge
	// BridgeStateDir optionally specifies a directory where ModeAuto lazily starts an internal
	// ExtensionBridge (writing extension-bridge.json) when ExtensionBridge is nil.
	BridgeStateDir string
	// AttachUserDataDir optionally specifies the Chrome user-data directory probed for
	// DevToolsActivePort in ModeAuto so UserDataDir can remain dedicated to ModeManaged fallback.
	AttachUserDataDir string

	forcePresenceForTest bool
}

// Engine manages a Chromium session (extension-bridged, attached, or managed) and exposes tab, snapshot, and action operations.
type Engine struct {
	cfg Config

	mu                sync.Mutex
	baseCtx           context.Context
	baseCancel        context.CancelFunc
	ownedBridge       *ExtensionBridge
	allocCtx          context.Context
	allocCancel       context.CancelFunc
	browserCtx        context.Context
	browserCancel     context.CancelFunc
	started           bool
	closed            bool
	sessionAttach     bool
	sessionViaExt     bool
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
		cfg:           cfg,
		baseCtx:       baseCtx,
		baseCancel:    baseCancel,
		sessionAttach: effectiveMode(cfg) == ModeAttach,
		tabs:          make(map[string]*tabSession),
	}
}

func effectiveMode(cfg Config) Mode {
	if strings.TrimSpace(string(cfg.Mode)) == "" {
		if cfg.Headless {
			return ModeManaged
		}
		return ModeAuto
	}
	return cfg.Mode
}

func (e *Engine) mode() Mode {
	return effectiveMode(e.cfg)
}

func (e *Engine) isSessionAttach() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.started {
		return e.sessionAttach
	}
	return e.mode() == ModeAttach
}

func (e *Engine) resolveBridgeLocked() *ExtensionBridge {
	if e.cfg.ExtensionBridge != nil {
		return e.cfg.ExtensionBridge
	}
	if e.ownedBridge != nil {
		return e.ownedBridge
	}
	stateDir := strings.TrimSpace(e.cfg.BridgeStateDir)
	if stateDir == "" || e.mode() != ModeAuto {
		return nil
	}
	// If another local daemon (e.g. a running node service) already published a live
	// extension-bridge.json in stateDir, startBrowserSession connects to its peer cdpURL
	// directly instead of overwriting its discovery file.
	if readPeerBridgeCDPURL(stateDir) != "" {
		return nil
	}
	label, color, _ := configPresenceSettings(e.cfg)
	br, err := NewExtensionBridge(ExtensionBridgeConfig{
		StateDir:   stateDir,
		GroupTitle: label,
		GroupColor: color,
	})
	if err != nil {
		return nil
	}
	e.ownedBridge = br
	return br
}

func (e *Engine) shouldUpgradeIdleAutoSessionLocked() bool {
	if !e.started || e.sessionViaExt || len(e.tabs) > 0 || (!e.sessionAttach && e.activeTabID != "") || e.mode() != ModeAuto {
		return false
	}
	br := e.cfg.ExtensionBridge
	if br == nil {
		br = e.ownedBridge
	}
	return br != nil && br.Connected()
}

func (e *Engine) ensureStarted(callerCtx context.Context) (context.Context, error) {
	return e.ensureStartedInternal(callerCtx, true)
}

func (e *Engine) ensureAutoAttachedIfAvailable(callerCtx context.Context) (context.Context, bool, error) {
	browserCtx, err := e.ensureStartedInternal(callerCtx, false)
	if err != nil {
		if callerCtx.Err() != nil {
			return nil, false, callerCtx.Err()
		}
		return nil, false, nil
	}
	if browserCtx == nil {
		return nil, false, nil
	}
	return browserCtx, true, nil
}

func (e *Engine) ensureStartedInternal(callerCtx context.Context, allowManagedFallback bool) (context.Context, error) {
	for {
		if err := callerCtx.Err(); err != nil {
			return nil, err
		}

		e.mu.Lock()
		if e.closed {
			e.mu.Unlock()
			return nil, errors.New("browser: engine is closed")
		}
		if e.started && e.browserCtx != nil && e.browserCtx.Err() == nil && !e.shouldUpgradeIdleAutoSessionLocked() {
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
		var staleBrowserCtx context.Context
		var staleBrowserCancel context.CancelFunc
		var staleAllocCancel context.CancelFunc
		staleAttach := e.sessionAttach
		if e.started {
			for _, ts := range e.tabs {
				staleTabs = append(staleTabs, ts)
			}
			clear(e.tabs)
			e.activeTabID = ""
			e.bootstrapTargetID = ""
			staleBrowserCtx = e.browserCtx
			staleBrowserCancel = e.browserCancel
			staleAllocCancel = e.allocCancel
			e.browserCtx = nil
			e.browserCancel = nil
			e.allocCtx = nil
			e.allocCancel = nil
			e.started = false
			e.sessionAttach = false
			e.sessionViaExt = false
		}

		waitCh := make(chan struct{})
		e.starting = waitCh
		baseCtx := e.baseCtx
		cfg := e.cfg
		bridge := e.resolveBridgeLocked()
		e.mu.Unlock()

		for _, ts := range staleTabs {
			if ts.cancel != nil {
				ts.cancel()
			}
		}
		gracefulCloseManagedBrowser(staleBrowserCtx, staleAttach)
		if staleBrowserCancel != nil {
			staleBrowserCancel()
		}
		if staleAllocCancel != nil {
			staleAllocCancel()
		}

		res, startErr := startBrowserSession(callerCtx, baseCtx, cfg, bridge, allowManagedFallback)

		e.mu.Lock()
		e.starting = nil
		close(waitCh)
		if startErr != nil || res.browserCtx == nil {
			e.mu.Unlock()
			return nil, startErr
		}
		if e.closed {
			e.mu.Unlock()
			if res.browserCancel != nil {
				res.browserCancel()
			}
			if res.allocCancel != nil {
				res.allocCancel()
			}
			return nil, errors.New("browser: engine is closed")
		}
		e.allocCtx = res.allocCtx
		e.allocCancel = res.allocCancel
		e.browserCtx = res.browserCtx
		e.browserCancel = res.browserCancel
		e.bootstrapTargetID = res.bootstrapTargetID
		e.sessionAttach = res.attach
		e.sessionViaExt = res.viaExt
		e.started = true
		e.mu.Unlock()
		return res.browserCtx, nil
	}
}

type startedSession struct {
	allocCtx          context.Context
	allocCancel       context.CancelFunc
	browserCtx        context.Context
	browserCancel     context.CancelFunc
	bootstrapTargetID string
	attach            bool
	viaExt            bool
}

func startBrowserSession(
	callerCtx, baseCtx context.Context,
	cfg Config,
	bridge *ExtensionBridge,
	allowManagedFallback bool,
) (startedSession, error) {
	switch effectiveMode(cfg) {
	case ModeAttach:
		attachCtx, attachCancel := deriveOpContext(baseCtx, callerCtx)
		wsURL, err := resolveAttachEndpoint(attachCtx, cfg)
		attachCancel()
		if err != nil {
			return startedSession{}, err
		}
		return startRemoteSession(callerCtx, baseCtx, wsURL, false)
	case ModeAuto:
		if bridge != nil {
			if label, color, active := configPresenceSettings(cfg); active {
				bridge.SetBranding(label, color)
			} else if strings.TrimSpace(cfg.PresenceLabel) != "" {
				bridge.SetBranding(cfg.PresenceLabel, cfg.PresenceColor)
			}
		}
		if bridge != nil && bridge.waitReadyInGraceWindow(callerCtx) {
			if res, err := startRemoteSession(callerCtx, baseCtx, bridge.CDPWSURL(), true); err == nil {
				return res, nil
			}
			if err := callerCtx.Err(); err != nil {
				return startedSession{}, err
			}
		} else if bridge == nil {
			if peerCDP := readPeerBridgeCDPURL(cfg.BridgeStateDir); peerCDP != "" {
				if res, err := startRemoteSession(callerCtx, baseCtx, peerCDP, true); err == nil {
					return res, nil
				}
				if err := callerCtx.Err(); err != nil {
					return startedSession{}, err
				}
			}
		}

		attachCtx, attachCancel := deriveOpContext(baseCtx, callerCtx)
		endpoints := resolveAutoAttachEndpoints(attachCtx, cfg)
		attachCancel()
		for _, wsURL := range endpoints {
			if res, err := startRemoteSession(callerCtx, baseCtx, wsURL, false); err == nil {
				return res, nil
			}
			if err := callerCtx.Err(); err != nil {
				return startedSession{}, err
			}
		}
		if err := callerCtx.Err(); err != nil {
			return startedSession{}, err
		}
		if !allowManagedFallback {
			return startedSession{}, nil
		}
		return startManagedSession(callerCtx, baseCtx, cfg)
	case ModeManaged:
		return startManagedSession(callerCtx, baseCtx, cfg)
	default:
		return startedSession{}, fmt.Errorf("browser: unsupported mode %q", cfg.Mode)
	}
}

func startRemoteSession(callerCtx, baseCtx context.Context, wsURL string, viaExt bool) (startedSession, error) {
	allocCtx, allocCancel := remote.NewAllocator(baseCtx, wsURL)
	browserCtx, browserCancel := chromedp.NewContext(allocCtx, chromedp.WithDetachOnCancel())

	if err := runInitWithCaller(callerCtx, func() {
		browserCancel()
		allocCancel()
	}, func() error {
		_, err := chromedp.Targets(browserCtx)
		return err
	}); err != nil {
		browserCancel()
		allocCancel()
		return startedSession{}, fmt.Errorf("browser: start session: %w", err)
	}

	return startedSession{
		allocCtx:      allocCtx,
		allocCancel:   allocCancel,
		browserCtx:    browserCtx,
		browserCancel: browserCancel,
		attach:        true,
		viaExt:        viaExt,
	}, nil
}

func startManagedSession(callerCtx, baseCtx context.Context, cfg Config) (startedSession, error) {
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

	allocCtx, allocCancel := chromedp.NewExecAllocator(baseCtx, execOpts...)
	browserCtx, browserCancel := chromedp.NewContext(allocCtx)
	var bootstrapTargetID string

	if err := runInitWithCaller(callerCtx, func() {
		browserCancel()
		allocCancel()
	}, func() error {
		infos, err := chromedp.Targets(browserCtx)
		if err != nil {
			return err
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
		return startedSession{}, fmt.Errorf("browser: start session: %w", err)
	}

	return startedSession{
		allocCtx:          allocCtx,
		allocCancel:       allocCancel,
		browserCtx:        browserCtx,
		browserCancel:     browserCancel,
		bootstrapTargetID: bootstrapTargetID,
		attach:            false,
		viaExt:            false,
	}, nil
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
	attach := e.sessionAttach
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
	e.sessionAttach = false
	e.sessionViaExt = false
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
	attach := e.sessionAttach
	ownedBridge := e.ownedBridge
	e.ownedBridge = nil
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
	if ownedBridge != nil {
		_ = ownedBridge.Close()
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
