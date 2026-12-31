// Package desktop provides accessibility snapshot capture, Set-of-Marks rendering,
// and guarded batched input execution for desktop GUI automation.
package desktop

import (
	"context"
	"errors"
	"fmt"
	"image"
	"math"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/duq-ecosystem/cua"
)

const (
	// DefaultMaxEdge is the default maximum width or height in pixels when scaling screenshots.
	DefaultMaxEdge = 1280

	// DefaultJPEGQuality is the default JPEG encoding quality for visual snapshots.
	DefaultJPEGQuality = 80

	// DefaultDriftThresholdPx is the default Euclidean pointer drift threshold in pixels.
	// Unclicked drift at or below this threshold is treated as harmless micro-jitter;
	// larger unclicked drift enters a temporary soft pause before auto-resuming or yielding.
	DefaultDriftThresholdPx = 48

	// DefaultSoftPauseQuiet is the quiet settle duration required before an unclicked
	// pointer drift auto-resumes the remaining steps of an Act batch.
	DefaultSoftPauseQuiet = 1500 * time.Millisecond

	// DefaultMaxSoftPause is the maximum duration a soft pause waits while the pointer
	// continues moving before escalating to a hard human-takeover interruption.
	DefaultMaxSoftPause = 4500 * time.Millisecond

	// DefaultSoftPauseSettlePx is the maximum pointer movement in pixels considered
	// stationary while waiting for DefaultSoftPauseQuiet to elapse.
	DefaultSoftPauseSettlePx = 8

	maxCachedSnapshots    = 32
	defaultExplicitWait   = time.Second
	defaultSettleWait     = 150 * time.Millisecond
	maxSettleWait         = 30 * time.Second
	interruptPollInterval = 50 * time.Millisecond
)

// ErrNoDisplay indicates that no active graphical display session is available.
var ErrNoDisplay = errors.New("cua/desktop: no active graphical display")

// MarkRenderFunc encodes a screenshot image into JPEG bytes, optionally downscaling to
// maxEdge and drawing Set-of-Marks overlays for elems.
type MarkRenderFunc func(src image.Image, elems []cua.Element, maxEdge, quality int) (jpegBytes []byte, w, h int, err error)

// Config configures a desktop Driver opened via [OpenWithConfig].
type Config struct {
	// StateDir stores persistent backend permissions such as Wayland restore tokens.
	StateDir string
	// Env looks up environment variables (defaulting to os.LookupEnv when nil).
	Env func(string) (string, bool)
	// MarkRenderer customizes Set-of-Marks JPEG annotation (defaulting to cua.RenderMarks when nil).
	MarkRenderer MarkRenderFunc
	// DriftThresholdPx overrides DefaultDriftThresholdPx when positive.
	DriftThresholdPx int
	// SoftPauseQuiet overrides DefaultSoftPauseQuiet when positive.
	SoftPauseQuiet time.Duration
	// MaxSoftPause overrides DefaultMaxSoftPause when positive.
	MaxSoftPause time.Duration
	// SoftPauseDisabled disables soft-pause auto-resume so drift beyond DriftThresholdPx interrupts immediately.
	SoftPauseDisabled bool
}

// Window describes a top-level graphical window on the desktop.
type Window struct {
	ID             string   `json:"id"`
	Title          string   `json:"title"`
	App            string   `json:"app,omitempty"`
	Focused        bool     `json:"focused,omitempty"`
	Monitor        int      `json:"monitor,omitempty"`
	Bounds         cua.Rect `json:"bounds"`
	RawBounds      cua.Rect `json:"-"`
	PID            int      `json:"-"`
	WindowRelative bool     `json:"-"`
}

// SnapshotOptions configures desktop accessibility and visual capture.
type SnapshotOptions struct {
	WindowID string
	Vision   bool
	Marks    bool
	Crop     *cua.Rect
	MaxEdge  int
}

// Driver captures desktop snapshots and executes batched UI actions.
type Driver interface {
	Windows(ctx context.Context) ([]Window, error)
	FocusWindow(ctx context.Context, id string) error
	CloseWindow(ctx context.Context, id string) error
	Snapshot(ctx context.Context, opts SnapshotOptions) (cua.Snapshot, error)
	Act(ctx context.Context, snapshotID string, steps []cua.Action, vision bool, hooks cua.Hooks) (cua.ActResult, error)
	CursorPos() (x, y int, ok bool)
	Close() error
}

// Open initializes a platform desktop driver using stateDir for any persistent backend
// state and env for environment variable lookups (defaulting to os.LookupEnv if nil).
func Open(stateDir string, env func(string) (string, bool)) (Driver, error) {
	return OpenWithConfig(Config{
		StateDir: stateDir,
		Env:      env,
	})
}

// OpenWithConfig initializes a platform desktop driver with explicit dependency injection.
func OpenWithConfig(cfg Config) (Driver, error) {
	env := cfg.Env
	if env == nil {
		env = os.LookupEnv
	}
	b, err := openPlatformBackend(cfg.StateDir, env)
	if err != nil {
		return nil, err
	}
	return newDriverWithConfig(b, cfg), nil
}

// CursorDriftGuard detects unexpected physical pointer movement and physical mouse
// clicks between automated steps so an action batch pauses or yields cleanly.
type CursorDriftGuard struct {
	mu          sync.Mutex
	pointerFn   func() (int, int, bool, bool)
	thresholdPx int
	lastX       int
	lastY       int
	hasBaseline bool
}

// NewCursorDriftGuard creates a thread-safe CursorDriftGuard sampling pointer position
// via cursorFn. Non-positive thresholdPx values default to DefaultDriftThresholdPx.
func NewCursorDriftGuard(cursorFn func() (int, int, bool), thresholdPx int) *CursorDriftGuard {
	var pointerFn func() (int, int, bool, bool)
	if cursorFn != nil {
		pointerFn = func() (int, int, bool, bool) {
			x, y, ok := cursorFn()
			return x, y, false, ok
		}
	}
	return NewPointerGuard(pointerFn, thresholdPx)
}

// NewPointerGuard creates a thread-safe CursorDriftGuard sampling pointer coordinates
// and physical mouse button state via pointerFn.
func NewPointerGuard(pointerFn func() (int, int, bool, bool), thresholdPx int) *CursorDriftGuard {
	if thresholdPx <= 0 {
		thresholdPx = DefaultDriftThresholdPx
	}
	return &CursorDriftGuard{
		pointerFn:   pointerFn,
		thresholdPx: thresholdPx,
	}
}

// Sample queries the current pointer position and physical button state.
func (g *CursorDriftGuard) Sample() (x, y int, buttonPressed, ok bool) {
	g.mu.Lock()
	fn := g.pointerFn
	g.mu.Unlock()
	if fn == nil {
		return 0, 0, false, false
	}
	return fn()
}

// Record stores (x, y) as the latest expected pointer coordinates.
func (g *CursorDriftGuard) Record(x, y int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.lastX = x
	g.lastY = y
	g.hasBaseline = true
}

// SeedFromCursor samples the current pointer position and records it as the baseline
// when available.
func (g *CursorDriftGuard) SeedFromCursor() {
	cx, cy, _, ok := g.Sample()
	if !ok {
		return
	}
	g.Record(cx, cy)
}

// Reset clears any recorded baseline pointer position.
func (g *CursorDriftGuard) Reset() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.lastX = 0
	g.lastY = 0
	g.hasBaseline = false
}

// CheckState samples the pointer and reports whether a physical button is pressed or
// the pointer drifted beyond the configured Euclidean threshold from the last recorded baseline.
func (g *CursorDriftGuard) CheckState() (x, y int, drifted, buttonPressed, ok bool) {
	g.mu.Lock()
	hasBaseline := g.hasBaseline
	lastX := g.lastX
	lastY := g.lastY
	threshold := g.thresholdPx
	fn := g.pointerFn
	g.mu.Unlock()

	if fn == nil {
		return 0, 0, false, false, false
	}
	cx, cy, pressed, sampleOK := fn()
	if !sampleOK {
		return 0, 0, false, false, false
	}
	if !hasBaseline {
		return cx, cy, false, pressed, true
	}
	dx := cx - lastX
	dy := cy - lastY
	return cx, cy, dx*dx+dy*dy > threshold*threshold, pressed, true
}

// ShouldInterrupt samples the current pointer state and reports whether a physical
// button is pressed or the pointer moved farther than the configured Euclidean threshold.
func (g *CursorDriftGuard) ShouldInterrupt() (reason string, stop bool) {
	_, _, drifted, pressed, ok := g.CheckState()
	if !ok {
		return "", false
	}
	if pressed {
		return "physical mouse clicked", true
	}
	if drifted {
		return "physical mouse moved", true
	}
	return "", false
}

// WrapHooks returns a copy of h that preserves OnStep and OnPause and checks
// h.ShouldInterrupt before checking the guard's ShouldInterrupt.
func (g *CursorDriftGuard) WrapHooks(h cua.Hooks) cua.Hooks {
	return cua.Hooks{
		OnStep:  h.OnStep,
		OnPause: h.OnPause,
		ShouldInterrupt: func() (string, bool) {
			if h.ShouldInterrupt != nil {
				if reason, stop := h.ShouldInterrupt(); stop {
					return reason, true
				}
			}
			return g.ShouldInterrupt()
		},
	}
}

type mouseButton int

const (
	mouseLeft mouseButton = iota + 1
	mouseMiddle
	mouseRight
)

type rawElement struct {
	Role   string
	Name   string
	Value  string
	States []string
	Bounds cua.Rect
	Verify func(ctx context.Context) (cua.Rect, bool)
}

type platformBackend interface {
	Windows(ctx context.Context) ([]Window, error)
	FocusWindow(ctx context.Context, id string) error
	CloseWindow(ctx context.Context, id string) error
	Elements(ctx context.Context, windowID string) ([]rawElement, error)
	CaptureImage(ctx context.Context, crop *cua.Rect, windowID string) (img image.Image, originX, originY int, err error)
	MoveMouse(ctx context.Context, x, y int) error
	ClickMouse(ctx context.Context, x, y int, button mouseButton, count int) error
	DragMouse(ctx context.Context, fromX, fromY, toX, toY int) error
	ScrollMouse(ctx context.Context, x, y int, move bool, deltaX, deltaY int) error
	TypeText(ctx context.Context, text string) error
	PressKey(ctx context.Context, key string) error
	WaitSettle(ctx context.Context, windowID string, timeout time.Duration) error
	CursorPos() (x, y int, ok bool)
	PointerState() (x, y int, buttonPressed, ok bool)
	Close() error
}

type visionFrame struct {
	active  bool
	originX int
	originY int
	srcW    int
	srcH    int
	imgW    int
	imgH    int
}

func (f visionFrame) project(x, y int) (int, int) {
	if !f.active || f.imgW <= 0 || f.imgH <= 0 || f.srcW <= 0 || f.srcH <= 0 {
		return x, y
	}
	sx := f.originX + int(math.Round(float64(x)*float64(f.srcW)/float64(f.imgW)))
	sy := f.originY + int(math.Round(float64(y)*float64(f.srcH)/float64(f.imgH)))
	return sx, sy
}

type cachedSnapshot struct {
	id       string
	windowID string
	elements map[string]rawElement
	frame    visionFrame
}

type driver struct {
	backend           platformBackend
	markRenderer      MarkRenderFunc
	driftThresholdPx  int
	softPauseQuiet    time.Duration
	maxSoftPause      time.Duration
	softPauseDisabled bool

	mu     sync.Mutex
	nextID uint64
	order  []string
	snaps  map[string]*cachedSnapshot
}

func newDriver(b platformBackend) *driver {
	return newDriverWithConfig(b, Config{})
}

func newDriverWithConfig(b platformBackend, cfg Config) *driver {
	renderer := cfg.MarkRenderer
	if renderer == nil {
		renderer = cua.RenderMarks
	}
	threshold := cfg.DriftThresholdPx
	if threshold <= 0 {
		threshold = DefaultDriftThresholdPx
	}
	quiet := cfg.SoftPauseQuiet
	if quiet <= 0 {
		quiet = DefaultSoftPauseQuiet
	}
	maxPause := cfg.MaxSoftPause
	if maxPause <= 0 {
		maxPause = DefaultMaxSoftPause
	}
	return &driver{
		backend:           b,
		markRenderer:      renderer,
		driftThresholdPx:  threshold,
		softPauseQuiet:    quiet,
		maxSoftPause:      maxPause,
		softPauseDisabled: cfg.SoftPauseDisabled,
		snaps:             make(map[string]*cachedSnapshot),
	}
}

func (d *driver) Windows(ctx context.Context) ([]Window, error) {
	return d.backend.Windows(ctx)
}

func (d *driver) FocusWindow(ctx context.Context, id string) error {
	return d.backend.FocusWindow(ctx, id)
}

func (d *driver) CloseWindow(ctx context.Context, id string) error {
	return d.backend.CloseWindow(ctx, id)
}

func (d *driver) CursorPos() (int, int, bool) {
	return d.backend.CursorPos()
}

func (d *driver) PointerState() (int, int, bool, bool) {
	return d.backend.PointerState()
}

func (d *driver) Close() error {
	return d.backend.Close()
}

func (d *driver) Snapshot(ctx context.Context, opts SnapshotOptions) (cua.Snapshot, error) {
	var (
		rawElems []rawElement
		elemErr  error
		img      image.Image
		originX  int
		originY  int
		capErr   error
	)

	if opts.Vision {
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			rawElems, elemErr = d.backend.Elements(ctx, opts.WindowID)
		}()
		go func() {
			defer wg.Done()
			img, originX, originY, capErr = d.backend.CaptureImage(ctx, opts.Crop, opts.WindowID)
		}()
		wg.Wait()
	} else {
		rawElems, elemErr = d.backend.Elements(ctx, opts.WindowID)
	}
	if elemErr != nil {
		return cua.Snapshot{}, elemErr
	}

	hasCrop := opts.Crop != nil && opts.Crop.W > 0 && opts.Crop.H > 0
	var filtered []rawElement
	if hasCrop {
		filtered = make([]rawElement, 0, len(rawElems))
		for _, raw := range rawElems {
			if rectsIntersect(raw.Bounds, *opts.Crop) {
				filtered = append(filtered, raw)
			}
		}
	} else {
		filtered = rawElems
	}

	title := d.bestEffortTitle(ctx, opts.WindowID)

	elems := make([]cua.Element, len(filtered))
	cachedMap := make(map[string]rawElement, len(filtered))
	for i, raw := range filtered {
		ref := fmt.Sprintf("e%d", i+1)
		elems[i] = cua.Element{
			Ref:    ref,
			Role:   raw.Role,
			Name:   raw.Name,
			Value:  raw.Value,
			States: append([]string(nil), raw.States...),
			Bounds: raw.Bounds,
		}
		cachedMap[ref] = raw
	}

	snap := cua.Snapshot{
		Title:    title,
		Elements: elems,
	}

	var frame visionFrame
	if opts.Vision {
		if capErr != nil {
			return cua.Snapshot{}, capErr
		}
		var markElems []cua.Element
		if opts.Marks {
			markElems = make([]cua.Element, len(elems))
			for i, el := range elems {
				el.Bounds.X -= originX
				el.Bounds.Y -= originY
				markElems[i] = el
			}
		}
		maxEdge := opts.MaxEdge
		if maxEdge <= 0 {
			maxEdge = DefaultMaxEdge
		}
		jpegBytes, w, h, err := d.markRenderer(img, markElems, maxEdge, DefaultJPEGQuality)
		if err != nil {
			return cua.Snapshot{}, err
		}
		snap.JPEG = jpegBytes
		snap.Width = w
		snap.Height = h
		sb := img.Bounds()
		frame = visionFrame{
			active:  w > 0 && h > 0 && sb.Dx() > 0 && sb.Dy() > 0,
			originX: originX,
			originY: originY,
			srcW:    sb.Dx(),
			srcH:    sb.Dy(),
			imgW:    w,
			imgH:    h,
		}
	}

	snap.ID = d.storeSnapshot(opts.WindowID, cachedMap, frame)
	return snap, nil
}

func (d *driver) Act(ctx context.Context, snapshotID string, steps []cua.Action, vision bool, hooks cua.Hooks) (cua.ActResult, error) {
	drift := NewPointerGuard(d.PointerState, d.driftThresholdPx)
	drift.SeedFromCursor()
	checkGuard := func() (string, bool) {
		return d.evalPointerGuard(ctx, drift, hooks)
	}

	var snap *cachedSnapshot
	var targetWindowID string
	if snapshotID != "" {
		var ok bool
		snap, ok = d.lookupSnapshot(snapshotID)
		if !ok {
			fresh, snapErr := d.Snapshot(ctx, SnapshotOptions{Vision: vision, Marks: vision})
			err := fmt.Errorf("cua/desktop: unknown snapshot %q", snapshotID)
			if snapErr != nil {
				return cua.ActResult{Completed: 0}, errors.Join(err, snapErr)
			}
			return cua.ActResult{Completed: 0, Snapshot: fresh}, err
		}
		targetWindowID = snap.windowID
	} else {
		snap = d.latestSnapshot()
		if snap != nil {
			targetWindowID = snap.windowID
		}
	}

	freshOpts := SnapshotOptions{
		WindowID: targetWindowID,
		Vision:   vision,
		Marks:    vision,
	}

	for i, step := range steps {
		if err := ctx.Err(); err != nil {
			fresh, _ := d.Snapshot(ctx, freshOpts)
			return cua.ActResult{Completed: i, Snapshot: fresh}, err
		}

		if reason, stop := checkGuard(); stop {
			fresh, snapErr := d.Snapshot(ctx, freshOpts)
			if snapErr != nil {
				return cua.ActResult{
					Completed:       i,
					Interrupted:     true,
					InterruptReason: reason,
				}, snapErr
			}
			return cua.ActResult{
				Completed:       i,
				Interrupted:     true,
				InterruptReason: reason,
				Snapshot:        fresh,
			}, nil
		}
		if err := ctx.Err(); err != nil {
			fresh, _ := d.Snapshot(ctx, freshOpts)
			return cua.ActResult{Completed: i, Snapshot: fresh}, err
		}

		ref := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(step.Ref), "@"))
		var bounds cua.Rect
		var boundsPtr *cua.Rect
		if ref != "" {
			var err error
			bounds, err = resolveSnapshotElement(ctx, snap, ref)
			if err != nil {
				fresh, _ := d.Snapshot(ctx, freshOpts)
				return cua.ActResult{Completed: i, Snapshot: fresh}, err
			}
			b := bounds
			boundsPtr = &b
		}

		hasTarget := ref != "" || step.X != 0 || step.Y != 0
		tx, ty := step.X, step.Y
		if ref != "" {
			tx = bounds.X + bounds.W/2
			ty = bounds.Y + bounds.H/2
		} else if snap != nil && isPositionalStep(step, hasTarget) {
			tx, ty = snap.frame.project(tx, ty)
		}

		toX, toY := step.ToX, step.ToY
		if step.Kind == cua.ActDrag {
			if toRef := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(step.ToRef), "@")); toRef != "" {
				toBounds, err := resolveSnapshotElement(ctx, snap, toRef)
				if err != nil {
					fresh, _ := d.Snapshot(ctx, freshOpts)
					return cua.ActResult{Completed: i, Snapshot: fresh}, err
				}
				toX = toBounds.X + toBounds.W/2
				toY = toBounds.Y + toBounds.H/2
			} else if snap != nil {
				toX, toY = snap.frame.project(toX, toY)
			}
		}

		if boundsPtr == nil && isPositionalStep(step, hasTarget) {
			b := cua.Rect{X: tx, Y: ty, W: 1, H: 1}
			boundsPtr = &b
		}

		if hooks.OnStep != nil {
			hooks.OnStep(i, step, boundsPtr)
		}

		interruptReason, interrupted, err := d.execStep(ctx, targetWindowID, step, tx, ty, toX, toY, hasTarget, drift, checkGuard)
		if err != nil {
			fresh, _ := d.Snapshot(ctx, freshOpts)
			return cua.ActResult{Completed: i, Snapshot: fresh}, err
		}
		if interrupted {
			fresh, snapErr := d.Snapshot(ctx, freshOpts)
			if snapErr != nil {
				return cua.ActResult{
					Completed:       i,
					Interrupted:     true,
					InterruptReason: interruptReason,
				}, snapErr
			}
			return cua.ActResult{
				Completed:       i,
				Interrupted:     true,
				InterruptReason: interruptReason,
				Snapshot:        fresh,
			}, nil
		}
	}

	if len(steps) > 0 {
		if reason, stop := checkGuard(); stop {
			fresh, snapErr := d.Snapshot(ctx, freshOpts)
			if snapErr != nil {
				return cua.ActResult{
					Completed:       len(steps),
					Interrupted:     true,
					InterruptReason: reason,
				}, snapErr
			}
			return cua.ActResult{
				Completed:       len(steps),
				Interrupted:     true,
				InterruptReason: reason,
				Snapshot:        fresh,
			}, nil
		}
		if err := ctx.Err(); err != nil {
			fresh, _ := d.Snapshot(ctx, freshOpts)
			return cua.ActResult{Completed: len(steps), Snapshot: fresh}, err
		}
	}

	fresh, err := d.Snapshot(ctx, freshOpts)
	if err != nil {
		return cua.ActResult{Completed: len(steps)}, err
	}
	return cua.ActResult{
		Completed: len(steps),
		Snapshot:  fresh,
	}, nil
}

func (d *driver) evalPointerGuard(ctx context.Context, drift *CursorDriftGuard, hooks cua.Hooks) (string, bool) {
	if ctx.Err() != nil {
		return "", false
	}
	if hooks.ShouldInterrupt != nil {
		if reason, stop := hooks.ShouldInterrupt(); stop {
			return reason, true
		}
	}
	cx, cy, drifted, pressed, ok := drift.CheckState()
	if !ok {
		return "", false
	}
	if pressed {
		return "physical mouse clicked", true
	}
	if !drifted {
		return "", false
	}
	if d.softPauseDisabled || d.softPauseQuiet <= 0 || d.maxSoftPause <= 0 {
		return "physical mouse moved", true
	}

	if hooks.OnPause != nil {
		hooks.OnPause(true, "physical mouse moved")
	}

	poll := min(interruptPollInterval, max(5*time.Millisecond, d.softPauseQuiet/4))
	ticker := time.NewTicker(poll)
	defer ticker.Stop()

	pauseStart := time.Now()
	quietSince := pauseStart
	anchorX, anchorY := cx, cy
	const settleSq = DefaultSoftPauseSettlePx * DefaultSoftPauseSettlePx

	for {
		select {
		case <-ctx.Done():
			return "", false
		case now := <-ticker.C:
			if hooks.ShouldInterrupt != nil {
				if reason, stop := hooks.ShouldInterrupt(); stop {
					return reason, true
				}
			}
			nx, ny, btnDown, sampleOK := drift.Sample()
			if sampleOK {
				if btnDown {
					return "physical mouse clicked", true
				}
				mdx := nx - anchorX
				mdy := ny - anchorY
				if mdx*mdx+mdy*mdy > settleSq {
					anchorX, anchorY = nx, ny
					quietSince = now
				} else if now.Sub(quietSince) >= d.softPauseQuiet {
					drift.Record(nx, ny)
					if hooks.OnPause != nil {
						hooks.OnPause(false, "")
					}
					return "", false
				}
			}
			if now.Sub(pauseStart) >= d.maxSoftPause {
				return "physical mouse moved", true
			}
		}
	}
}

func resolveSnapshotElement(ctx context.Context, snap *cachedSnapshot, ref string) (cua.Rect, error) {
	if snap == nil {
		return cua.Rect{}, fmt.Errorf("cua/desktop: element @%s not found (no cached snapshot)", ref)
	}
	tracked, ok := snap.elements[ref]
	if !ok {
		return cua.Rect{}, fmt.Errorf("cua/desktop: element @%s not found in snapshot %s", ref, snap.id)
	}
	bounds := tracked.Bounds
	if tracked.Verify != nil {
		liveBounds, alive := tracked.Verify(ctx)
		if !alive {
			return cua.Rect{}, fmt.Errorf("cua/desktop: element @%s is stale or no longer present", ref)
		}
		bounds = liveBounds
	}
	return bounds, nil
}

func (d *driver) execStep(
	ctx context.Context,
	targetWindowID string,
	step cua.Action,
	tx, ty int,
	toX, toY int,
	hasTarget bool,
	drift *CursorDriftGuard,
	shouldInterrupt func() (string, bool),
) (string, bool, error) {
	switch step.Kind {
	case cua.ActClick:
		if err := d.backend.ClickMouse(ctx, tx, ty, mouseLeft, 1); err != nil {
			return "", false, err
		}
		drift.Record(tx, ty)
		return "", false, nil
	case cua.ActDoubleClick:
		if err := d.backend.ClickMouse(ctx, tx, ty, mouseLeft, 2); err != nil {
			return "", false, err
		}
		drift.Record(tx, ty)
		return "", false, nil
	case cua.ActRightClick:
		if err := d.backend.ClickMouse(ctx, tx, ty, mouseRight, 1); err != nil {
			return "", false, err
		}
		drift.Record(tx, ty)
		return "", false, nil
	case cua.ActHover:
		if err := d.backend.MoveMouse(ctx, tx, ty); err != nil {
			return "", false, err
		}
		drift.Record(tx, ty)
		return "", false, nil
	case cua.ActDrag:
		if err := d.backend.DragMouse(ctx, tx, ty, toX, toY); err != nil {
			return "", false, err
		}
		drift.Record(toX, toY)
		return "", false, nil
	case cua.ActScroll:
		if err := d.backend.ScrollMouse(ctx, tx, ty, hasTarget, step.DeltaX, step.DeltaY); err != nil {
			return "", false, err
		}
		if hasTarget {
			drift.Record(tx, ty)
		}
		return "", false, nil
	case cua.ActFill:
		if hasTarget {
			if err := d.backend.ClickMouse(ctx, tx, ty, mouseLeft, 1); err != nil {
				return "", false, err
			}
			drift.Record(tx, ty)
		}
		if err := d.backend.PressKey(ctx, "Ctrl+a"); err != nil {
			return "", false, err
		}
		if err := d.backend.PressKey(ctx, "BackSpace"); err != nil {
			return "", false, err
		}
		if step.Text != "" {
			if err := d.backend.TypeText(ctx, step.Text); err != nil {
				return "", false, err
			}
		}
		return "", false, nil
	case cua.ActType:
		if hasTarget {
			if err := d.backend.ClickMouse(ctx, tx, ty, mouseLeft, 1); err != nil {
				return "", false, err
			}
			drift.Record(tx, ty)
		}
		return "", false, d.backend.TypeText(ctx, step.Text)
	case cua.ActPress:
		if hasTarget {
			if err := d.backend.ClickMouse(ctx, tx, ty, mouseLeft, 1); err != nil {
				return "", false, err
			}
			drift.Record(tx, ty)
		}
		return "", false, d.backend.PressKey(ctx, step.Key)
	case cua.ActSelect:
		if hasTarget {
			if err := d.backend.ClickMouse(ctx, tx, ty, mouseLeft, 1); err != nil {
				return "", false, err
			}
			drift.Record(tx, ty)
		}
		if step.Text != "" {
			if err := d.backend.TypeText(ctx, step.Text); err != nil {
				return "", false, err
			}
			return "", false, d.backend.PressKey(ctx, "Return")
		}
		return "", false, nil
	case cua.ActWait:
		wait := time.Duration(step.TimeoutMs) * time.Millisecond
		if wait <= 0 {
			wait = defaultExplicitWait
		}
		if wait > maxSettleWait {
			wait = maxSettleWait
		}
		return waitFixedInterruptible(ctx, wait, interruptPollInterval, shouldInterrupt)
	case cua.ActWaitSettle:
		wait := time.Duration(step.TimeoutMs) * time.Millisecond
		if wait <= 0 {
			wait = defaultSettleWait
		}
		if wait > maxSettleWait {
			wait = maxSettleWait
		}
		return runInterruptible(ctx, interruptPollInterval, shouldInterrupt, func(stepCtx context.Context) error {
			return d.backend.WaitSettle(stepCtx, targetWindowID, wait)
		})
	default:
		return "", false, fmt.Errorf("cua/desktop: unknown action kind %q", step.Kind)
	}
}

func waitFixedInterruptible(
	ctx context.Context,
	duration, pollInterval time.Duration,
	shouldInterrupt func() (string, bool),
) (string, bool, error) {
	if err := ctx.Err(); err != nil {
		return "", false, err
	}
	if duration <= 0 {
		if shouldInterrupt != nil {
			if r, stop := shouldInterrupt(); stop {
				return r, true, nil
			}
		}
		return "", false, nil
	}
	timer := time.NewTimer(duration)
	defer timer.Stop()

	if shouldInterrupt == nil || pollInterval <= 0 {
		select {
		case <-ctx.Done():
			return "", false, ctx.Err()
		case <-timer.C:
			return "", false, nil
		}
	}

	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return "", false, ctx.Err()
		case <-timer.C:
			if r, stop := shouldInterrupt(); stop {
				return r, true, nil
			}
			return "", false, nil
		case <-ticker.C:
			if r, stop := shouldInterrupt(); stop {
				return r, true, nil
			}
		}
	}
}

func runInterruptible(
	ctx context.Context,
	pollInterval time.Duration,
	shouldInterrupt func() (string, bool),
	fn func(context.Context) error,
) (string, bool, error) {
	if err := ctx.Err(); err != nil {
		return "", false, err
	}
	if shouldInterrupt == nil || pollInterval <= 0 {
		return "", false, fn(ctx)
	}

	stepCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	done := make(chan error, 1)
	go func() {
		done <- fn(stepCtx)
	}()

	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	for {
		select {
		case fnErr := <-done:
			if ctx.Err() != nil {
				return "", false, ctx.Err()
			}
			if fnErr != nil {
				return "", false, fnErr
			}
			if r, stop := shouldInterrupt(); stop {
				return r, true, nil
			}
			return "", false, nil
		case <-ctx.Done():
			cancel()
			fnErr := <-done
			if fnErr != nil {
				return "", false, fnErr
			}
			return "", false, ctx.Err()
		case <-ticker.C:
			if r, stop := shouldInterrupt(); stop {
				cancel()
				if fnErr := <-done; fnErr != nil && ctx.Err() != nil {
					return "", false, ctx.Err()
				}
				return r, true, nil
			}
		}
	}
}

func (d *driver) bestEffortTitle(ctx context.Context, windowID string) string {
	wins, err := d.backend.Windows(ctx)
	if err != nil {
		return ""
	}
	if windowID != "" {
		for _, w := range wins {
			if w.ID == windowID {
				return w.Title
			}
		}
	}
	for _, w := range wins {
		if w.Focused {
			return w.Title
		}
	}
	return ""
}

func (d *driver) storeSnapshot(windowID string, elements map[string]rawElement, frame visionFrame) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.nextID++
	id := fmt.Sprintf("s%d", d.nextID)
	d.snaps[id] = &cachedSnapshot{
		id:       id,
		windowID: windowID,
		elements: elements,
		frame:    frame,
	}
	d.order = append(d.order, id)
	for len(d.order) > maxCachedSnapshots {
		oldest := d.order[0]
		d.order = d.order[1:]
		delete(d.snaps, oldest)
	}
	return id
}

func (d *driver) lookupSnapshot(id string) (*cachedSnapshot, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	snap, ok := d.snaps[id]
	return snap, ok
}

func (d *driver) latestSnapshot() *cachedSnapshot {
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.order) == 0 {
		return nil
	}
	return d.snaps[d.order[len(d.order)-1]]
}

func isPositionalStep(step cua.Action, hasTarget bool) bool {
	switch step.Kind {
	case cua.ActClick, cua.ActDoubleClick, cua.ActRightClick, cua.ActHover, cua.ActDrag:
		return true
	case cua.ActScroll, cua.ActFill, cua.ActType, cua.ActPress, cua.ActSelect:
		return hasTarget
	default:
		return false
	}
}

func rectsIntersect(a, b cua.Rect) bool {
	if b.W <= 0 || b.H <= 0 {
		return false
	}
	if a.W <= 0 || a.H <= 0 {
		return a.X >= b.X && a.X < b.X+b.W && a.Y >= b.Y && a.Y < b.Y+b.H
	}
	return a.X < b.X+b.W && a.X+a.W > b.X && a.Y < b.Y+b.H && a.Y+a.H > b.Y
}

func clampRect(r, bounds cua.Rect) cua.Rect {
	x0 := max(r.X, bounds.X)
	y0 := max(r.Y, bounds.Y)
	x1 := min(r.X+r.W, bounds.X+bounds.W)
	y1 := min(r.Y+r.H, bounds.Y+bounds.H)
	if x1 <= x0 || y1 <= y0 {
		return cua.Rect{}
	}
	return cua.Rect{X: x0, Y: y0, W: x1 - x0, H: y1 - y0}
}

func probeSettle(ctx context.Context, timeout, interval time.Duration, probe func(context.Context) (uint64, error)) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if timeout <= 0 {
		return nil
	}
	if probe == nil {
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			return nil
		}
	}

	stepInterval := interval
	if stepInterval <= 0 || stepInterval > timeout/4 {
		stepInterval = max(time.Millisecond, timeout/4)
		if interval <= 0 && stepInterval > 80*time.Millisecond {
			stepInterval = 80 * time.Millisecond
		}
	}

	prev, prevErr := probe(ctx)

	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	ticker := time.NewTimer(stepInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline.C:
			return nil
		case <-ticker.C:
			cur, curErr := probe(ctx)
			if prevErr == nil && curErr == nil && cur == prev {
				return nil
			}
			prev, prevErr = cur, curErr
			ticker.Reset(stepInterval)
		}
	}
}
