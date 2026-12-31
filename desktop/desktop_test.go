package desktop

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/duq-ecosystem/cua"
)

type recordedClick struct {
	x, y   int
	button mouseButton
	count  int
}

type recordedDrag struct {
	fromX, fromY, toX, toY int
}

type recordedScroll struct {
	x, y   int
	move   bool
	deltaX int
	deltaY int
}

type fakePlatformBackend struct {
	mu sync.Mutex

	windows    []Window
	windowsErr error
	focusedID  string

	elements    []rawElement
	elementsErr error

	captureImg     image.Image
	captureOriginX int
	captureOriginY int
	captureErr     error

	cursorX       int
	cursorY       int
	cursorOK      bool
	buttonPressed bool

	moves   []image.Point
	clicks  []recordedClick
	drags   []recordedDrag
	scrolls []recordedScroll
	typed   []string
	pressed []string

	onClick     func(b *fakePlatformBackend, x, y int, button mouseButton, count int)
	settleProbe func(context.Context) (uint64, error)
}

func (b *fakePlatformBackend) Windows(_ context.Context) ([]Window, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.windowsErr != nil {
		return nil, b.windowsErr
	}
	out := make([]Window, len(b.windows))
	copy(out, b.windows)
	return out, nil
}

func (b *fakePlatformBackend) FocusWindow(_ context.Context, id string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.focusedID = id
	return nil
}

func (b *fakePlatformBackend) CloseWindow(_ context.Context, id string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	for i, w := range b.windows {
		if w.ID == id {
			b.windows = append(b.windows[:i], b.windows[i+1:]...)
			return nil
		}
	}
	return errors.New("window not found: " + id)
}

func (b *fakePlatformBackend) Elements(_ context.Context, _ string) ([]rawElement, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.elementsErr != nil {
		return nil, b.elementsErr
	}
	out := make([]rawElement, len(b.elements))
	copy(out, b.elements)
	return out, nil
}

func (b *fakePlatformBackend) CaptureImage(_ context.Context, crop *cua.Rect, _ string) (image.Image, int, int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.captureErr != nil {
		return nil, 0, 0, b.captureErr
	}
	if b.captureImg != nil {
		return b.captureImg, b.captureOriginX, b.captureOriginY, nil
	}
	w, h := 800, 600
	ox, oy := b.captureOriginX, b.captureOriginY
	if crop != nil && crop.W > 0 && crop.H > 0 {
		w, h = crop.W, crop.H
		ox, oy = crop.X, crop.Y
	}
	return solidImage(w, h, color.RGBA{R: 32, G: 64, B: 96, A: 255}), ox, oy, nil
}

func (b *fakePlatformBackend) MoveMouse(_ context.Context, x, y int) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.moves = append(b.moves, image.Pt(x, y))
	b.cursorX, b.cursorY, b.cursorOK = x, y, true
	return nil
}

func (b *fakePlatformBackend) ClickMouse(_ context.Context, x, y int, button mouseButton, count int) error {
	b.mu.Lock()
	b.clicks = append(b.clicks, recordedClick{x: x, y: y, button: button, count: count})
	b.cursorX, b.cursorY, b.cursorOK = x, y, true
	cb := b.onClick
	b.mu.Unlock()

	if cb != nil {
		cb(b, x, y, button, count)
	}
	return nil
}

func (b *fakePlatformBackend) DragMouse(_ context.Context, fromX, fromY, toX, toY int) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.drags = append(b.drags, recordedDrag{fromX: fromX, fromY: fromY, toX: toX, toY: toY})
	b.cursorX, b.cursorY, b.cursorOK = toX, toY, true
	return nil
}

func (b *fakePlatformBackend) ScrollMouse(_ context.Context, x, y int, move bool, deltaX, deltaY int) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.scrolls = append(b.scrolls, recordedScroll{x: x, y: y, move: move, deltaX: deltaX, deltaY: deltaY})
	if move {
		b.cursorX, b.cursorY, b.cursorOK = x, y, true
	}
	return nil
}

func (b *fakePlatformBackend) TypeText(_ context.Context, text string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.typed = append(b.typed, text)
	return nil
}

func (b *fakePlatformBackend) PressKey(_ context.Context, key string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.pressed = append(b.pressed, key)
	return nil
}

func (b *fakePlatformBackend) WaitSettle(ctx context.Context, _ string, timeout time.Duration) error {
	b.mu.Lock()
	probe := b.settleProbe
	b.mu.Unlock()
	return probeSettle(ctx, timeout, 0, probe)
}

func (b *fakePlatformBackend) CursorPos() (int, int, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.cursorX, b.cursorY, b.cursorOK
}

func (b *fakePlatformBackend) PointerState() (int, int, bool, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.cursorX, b.cursorY, b.buttonPressed, b.cursorOK
}

func (b *fakePlatformBackend) Close() error {
	return nil
}

func solidImage(w, h int, c color.RGBA) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			img.SetRGBA(x, y, c)
		}
	}
	return img
}

func TestOpenNoDisplay(t *testing.T) {
	t.Parallel()

	drv, err := Open("", func(string) (string, bool) {
		return "", false
	})
	if !errors.Is(err, ErrNoDisplay) {
		t.Fatalf("expected ErrNoDisplay, got drv=%v err=%v", drv, err)
	}
	if drv != nil {
		t.Fatalf("expected nil driver on ErrNoDisplay, got %v", drv)
	}
}

func TestSnapshotElementsCropAndVisionDownscale(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	backend := &fakePlatformBackend{
		windows: []Window{
			{ID: "w1", Title: "Settings", Focused: true, Bounds: cua.Rect{X: 0, Y: 0, W: 2560, H: 1440}},
		},
		elements: []rawElement{
			{Role: "button", Name: "Save", States: []string{"enabled"}, Bounds: cua.Rect{X: 100, Y: 100, W: 80, H: 40}},
			{Role: "textbox", Name: "Search", Bounds: cua.Rect{X: 300, Y: 120, W: 200, H: 36}},
			{Role: "button", Name: "Outside", Bounds: cua.Rect{X: 2000, Y: 1200, W: 100, H: 40}},
		},
		captureImg: solidImage(2560, 1440, color.RGBA{R: 24, G: 48, B: 72, A: 255}),
	}

	drv := newDriver(backend)
	snap, err := drv.Snapshot(ctx, SnapshotOptions{
		Vision: true,
		Marks:  true,
		Crop:   &cua.Rect{X: 0, Y: 0, W: 800, H: 600},
	})
	if err != nil {
		t.Fatalf("Snapshot failed: %v", err)
	}

	if snap.ID != "s1" {
		t.Fatalf("expected snapshot ID s1, got %q", snap.ID)
	}
	if snap.Title != "Settings" {
		t.Fatalf("expected Title Settings, got %q", snap.Title)
	}
	if len(snap.Elements) != 2 {
		t.Fatalf("expected 2 cropped elements, got %d", len(snap.Elements))
	}
	if snap.Elements[0].Ref != "e1" || snap.Elements[1].Ref != "e2" {
		t.Fatalf("unexpected element refs: %+v", snap.Elements)
	}

	text := snap.Text()
	if !strings.Contains(text, "@e1 [button] \"Save\"") || !strings.Contains(text, "@e2 [textbox] \"Search\"") {
		t.Fatalf("unexpected Snapshot.Text():\n%s", text)
	}
	if strings.Contains(text, "Outside") {
		t.Fatalf("cropped-out element appeared in Snapshot.Text():\n%s", text)
	}

	if snap.Width != 1280 || snap.Height != 720 {
		t.Fatalf("expected 1280x720 downscaled dimensions, got %dx%d", snap.Width, snap.Height)
	}
	if len(snap.JPEG) == 0 {
		t.Fatal("expected non-empty JPEG bytes")
	}

	cfg, err := jpeg.DecodeConfig(bytes.NewReader(snap.JPEG))
	if err != nil {
		t.Fatalf("jpeg.DecodeConfig failed: %v", err)
	}
	if cfg.Width != 1280 || cfg.Height != 720 {
		t.Fatalf("decoded JPEG dimensions = %dx%d, want 1280x720", cfg.Width, cfg.Height)
	}
}

func TestSnapshotBestEffortWindowsAndNonZeroOriginRender(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	nonZero := image.NewRGBA(image.Rect(50, 80, 450, 380)) // 400x300
	backend := &fakePlatformBackend{
		windowsErr:     errors.New("wm unavailable"),
		captureImg:     nonZero,
		captureOriginX: 100,
		captureOriginY: 200,
		elements: []rawElement{
			{Role: "button", Name: "OK", Bounds: cua.Rect{X: 120, Y: 220, W: 60, H: 30}},
		},
	}

	drv := newDriver(backend)
	snap, err := drv.Snapshot(ctx, SnapshotOptions{Vision: true, Marks: true})
	if err != nil {
		t.Fatalf("Snapshot should ignore Windows error: %v", err)
	}
	if snap.Title != "" {
		t.Fatalf("expected empty title when Windows errors, got %q", snap.Title)
	}
	if snap.Width != 400 || snap.Height != 300 {
		t.Fatalf("expected no upscale for 400x300 image, got %dx%d", snap.Width, snap.Height)
	}
	if len(snap.JPEG) == 0 {
		t.Fatal("expected non-empty JPEG")
	}
}

func TestSnapshotCacheEviction32(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	backend := &fakePlatformBackend{
		elements: []rawElement{
			{Role: "button", Name: "Ping", Bounds: cua.Rect{X: 10, Y: 10, W: 20, H: 20}},
		},
	}
	drv := newDriver(backend)

	var firstID string
	for i := range maxCachedSnapshots + 1 {
		snap, err := drv.Snapshot(ctx, SnapshotOptions{})
		if err != nil {
			t.Fatalf("Snapshot %d failed: %v", i, err)
		}
		if i == 0 {
			firstID = snap.ID
		}
	}

	res, err := drv.Act(ctx, firstID, []cua.Action{{Kind: cua.ActClick, Ref: "e1"}}, false, cua.Hooks{})
	if err == nil {
		t.Fatalf("expected error for evicted snapshot %s", firstID)
	}
	if res.Completed != 0 || res.Snapshot.ID == "" {
		t.Fatalf("expected Completed=0 and fresh snapshot on evicted ID, got %+v", res)
	}
	if len(backend.clicks) != 0 {
		t.Fatalf("expected no clicks for evicted snapshot, got %+v", backend.clicks)
	}
}

func TestActStaleReferenceMidBatch(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	e2Alive := true
	var mu sync.Mutex

	backend := &fakePlatformBackend{}
	backend.elements = []rawElement{
		{
			Role:   "button",
			Name:   "Open Dialog",
			Bounds: cua.Rect{X: 10, Y: 20, W: 100, H: 40},
		},
		{
			Role:   "button",
			Name:   "Old Action",
			Bounds: cua.Rect{X: 300, Y: 400, W: 80, H: 30},
			Verify: func(context.Context) (cua.Rect, bool) {
				mu.Lock()
				defer mu.Unlock()
				if !e2Alive {
					return cua.Rect{}, false
				}
				return cua.Rect{X: 300, Y: 400, W: 80, H: 30}, true
			},
		},
	}
	backend.onClick = func(b *fakePlatformBackend, x, y int, _ mouseButton, _ int) {
		mu.Lock()
		e2Alive = false
		mu.Unlock()
		b.mu.Lock()
		b.elements = []rawElement{
			{Role: "button", Name: "Confirm", Bounds: cua.Rect{X: 50, Y: 60, W: 90, H: 30}},
		}
		b.mu.Unlock()
	}

	drv := newDriver(backend)
	snap, err := drv.Snapshot(ctx, SnapshotOptions{})
	if err != nil {
		t.Fatalf("Snapshot failed: %v", err)
	}

	res, err := drv.Act(ctx, snap.ID, []cua.Action{
		{Kind: cua.ActClick, Ref: "e1"},
		{Kind: cua.ActClick, Ref: "@e2"},
	}, false, cua.Hooks{})
	if err == nil {
		t.Fatal("expected error for stale @e2")
	}
	if !strings.Contains(err.Error(), "@e2") {
		t.Fatalf("expected error mentioning @e2, got: %v", err)
	}
	if res.Completed != 1 {
		t.Fatalf("expected Completed == 1, got %d", res.Completed)
	}
	if res.Snapshot.ID == "" || len(res.Snapshot.Elements) != 1 || res.Snapshot.Elements[0].Name != "Confirm" {
		t.Fatalf("expected refreshed snapshot with Confirm element, got %+v", res.Snapshot)
	}
	if len(backend.clicks) != 1 {
		t.Fatalf("expected only 1 click (stale @e2 must not click), got %+v", backend.clicks)
	}
}

func TestActLiveVerifyUpdatesCoordinates(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	backend := &fakePlatformBackend{
		elements: []rawElement{
			{
				Role:   "button",
				Name:   "Moving",
				Bounds: cua.Rect{X: 10, Y: 10, W: 20, H: 20},
				Verify: func(context.Context) (cua.Rect, bool) {
					return cua.Rect{X: 200, Y: 300, W: 40, H: 20}, true
				},
			},
		},
	}

	drv := newDriver(backend)
	snap, err := drv.Snapshot(ctx, SnapshotOptions{})
	if err != nil {
		t.Fatalf("Snapshot failed: %v", err)
	}

	res, err := drv.Act(ctx, snap.ID, []cua.Action{{Kind: cua.ActClick, Ref: "@e1"}}, false, cua.Hooks{})
	if err != nil {
		t.Fatalf("Act failed: %v", err)
	}
	if res.Completed != 1 || len(backend.clicks) != 1 {
		t.Fatalf("unexpected result %+v clicks=%+v", res, backend.clicks)
	}
	if backend.clicks[0].x != 220 || backend.clicks[0].y != 310 {
		t.Fatalf("expected click at live center (220,310), got (%d,%d)", backend.clicks[0].x, backend.clicks[0].y)
	}
}

func TestActPhysicalMouseTakeoverMidBatch(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	backend := &fakePlatformBackend{
		cursorX:  10,
		cursorY:  20,
		cursorOK: true,
		onClick: func(b *fakePlatformBackend, _, _ int, _ mouseButton, _ int) {
			// Simulate deliberate physical human mouse takeover immediately after step 0 clicks (100, 200).
			b.mu.Lock()
			b.cursorX = 180
			b.cursorY = 200
			b.cursorOK = true
			b.mu.Unlock()
		},
	}

	drv := newDriverWithConfig(backend, Config{SoftPauseDisabled: true})
	res, err := drv.Act(ctx, "", []cua.Action{
		{Kind: cua.ActClick, X: 100, Y: 200},
		{Kind: cua.ActClick, X: 300, Y: 400},
		{Kind: cua.ActType, Text: "should not run"},
	}, false, cua.Hooks{})
	if err != nil {
		t.Fatalf("expected nil err on physical mouse interrupt, got %v", err)
	}
	if res.Completed != 1 {
		t.Fatalf("expected Completed == 1, got %d", res.Completed)
	}
	if !res.Interrupted || res.InterruptReason != "physical mouse moved" {
		t.Fatalf("expected physical mouse moved interruption, got %+v", res)
	}
	if res.Snapshot.ID == "" {
		t.Fatal("expected populated refreshed Snapshot on interrupt")
	}
	if len(backend.clicks) != 1 || len(backend.typed) != 0 {
		t.Fatalf("expected steps 1 and 2 skipped, clicks=%+v typed=%+v", backend.clicks, backend.typed)
	}
}

func TestActTwoPhasePointerGuard(t *testing.T) {
	t.Parallel()

	t.Run("micro_jitter_within_48px_continues_without_pause", func(t *testing.T) {
		t.Parallel()
		backend := &fakePlatformBackend{
			cursorX:  10,
			cursorY:  20,
			cursorOK: true,
			onClick: func(b *fakePlatformBackend, x, y int, _ mouseButton, _ int) {
				if x == 100 && y == 200 {
					// 30px accidental table vibration (<= 48px threshold) with no click.
					b.mu.Lock()
					b.cursorX = 130
					b.cursorY = 200
					b.mu.Unlock()
				}
			},
		}
		var pauseCalls int
		drv := newDriver(backend)
		res, err := drv.Act(context.Background(), "", []cua.Action{
			{Kind: cua.ActClick, X: 100, Y: 200},
			{Kind: cua.ActClick, X: 300, Y: 400},
		}, false, cua.Hooks{
			OnPause: func(bool, string) { pauseCalls++ },
		})
		if err != nil {
			t.Fatalf("Act failed: %v", err)
		}
		if res.Interrupted || res.Completed != 2 || pauseCalls != 0 {
			t.Fatalf("expected seamless completion with 0 pauses, got res=%+v pauses=%d", res, pauseCalls)
		}
	})

	t.Run("accidental_bump_soft_pauses_and_auto_resumes_when_quiet", func(t *testing.T) {
		t.Parallel()
		backend := &fakePlatformBackend{
			cursorX:  10,
			cursorY:  20,
			cursorOK: true,
			onClick: func(b *fakePlatformBackend, x, y int, _ mouseButton, _ int) {
				if x == 100 && y == 200 {
					// 140px accidental mouse bump without any button press, then hand lets go.
					b.mu.Lock()
					b.cursorX = 240
					b.cursorY = 200
					b.mu.Unlock()
				}
			},
		}
		var events []bool
		var reasons []string
		drv := newDriverWithConfig(backend, Config{
			SoftPauseQuiet: 60 * time.Millisecond,
			MaxSoftPause:   400 * time.Millisecond,
		})
		res, err := drv.Act(context.Background(), "", []cua.Action{
			{Kind: cua.ActClick, X: 100, Y: 200},
			{Kind: cua.ActClick, X: 300, Y: 400},
			{Kind: cua.ActType, Text: "resumed"},
		}, false, cua.Hooks{
			OnPause: func(paused bool, reason string) {
				events = append(events, paused)
				reasons = append(reasons, reason)
			},
		})
		if err != nil {
			t.Fatalf("Act failed: %v", err)
		}
		if res.Interrupted || res.Completed != 3 {
			t.Fatalf("expected auto-resume Completed=3 Interrupted=false, got %+v", res)
		}
		if len(events) != 2 || !events[0] || events[1] || reasons[0] != "physical mouse moved" || reasons[1] != "" {
			t.Fatalf("unexpected OnPause transitions: events=%v reasons=%q", events, reasons)
		}
		if len(backend.clicks) != 2 || len(backend.typed) != 1 || backend.typed[0] != "resumed" {
			t.Fatalf("expected remaining batch executed after auto-resume, clicks=%+v typed=%+v", backend.clicks, backend.typed)
		}
	})

	t.Run("sustained_mouse_motion_escalates_soft_pause_to_hard_takeover", func(t *testing.T) {
		t.Parallel()
		stopMover := make(chan struct{})
		defer close(stopMover)

		backend := &fakePlatformBackend{
			cursorX:  10,
			cursorY:  20,
			cursorOK: true,
		}
		backend.onClick = func(b *fakePlatformBackend, x, y int, _ mouseButton, _ int) {
			if x == 100 && y == 200 {
				b.mu.Lock()
				b.cursorX = 220
				b.cursorY = 200
				b.mu.Unlock()
				go func() {
					tk := time.NewTicker(15 * time.Millisecond)
					defer tk.Stop()
					pos := 220
					for {
						select {
						case <-stopMover:
							return
						case <-tk.C:
							pos += 20
							b.mu.Lock()
							b.cursorX = pos
							b.mu.Unlock()
						}
					}
				}()
			}
		}

		var pausedCount int
		drv := newDriverWithConfig(backend, Config{
			SoftPauseQuiet: 80 * time.Millisecond,
			MaxSoftPause:   140 * time.Millisecond,
		})
		res, err := drv.Act(context.Background(), "", []cua.Action{
			{Kind: cua.ActClick, X: 100, Y: 200},
			{Kind: cua.ActClick, X: 300, Y: 400},
		}, false, cua.Hooks{
			OnPause: func(paused bool, _ string) {
				if paused {
					pausedCount++
				}
			},
		})
		if err != nil {
			t.Fatalf("expected nil err on sustained takeover, got %v", err)
		}
		if !res.Interrupted || res.InterruptReason != "physical mouse moved" || res.Completed != 1 {
			t.Fatalf("expected sustained motion takeover at Completed=1, got %+v", res)
		}
		if pausedCount != 1 {
			t.Fatalf("expected OnPause(true) once before escalation, got %d", pausedCount)
		}
	})

	t.Run("physical_mouse_button_click_triggers_instant_hard_takeover", func(t *testing.T) {
		t.Parallel()
		backend := &fakePlatformBackend{
			cursorX:  100,
			cursorY:  200,
			cursorOK: true,
			onClick: func(b *fakePlatformBackend, _, _ int, _ mouseButton, _ int) {
				b.mu.Lock()
				b.buttonPressed = true
				b.mu.Unlock()
			},
		}
		var pauseCalled bool
		drv := newDriverWithConfig(backend, Config{
			SoftPauseQuiet: 2 * time.Second,
			MaxSoftPause:   5 * time.Second,
		})
		start := time.Now()
		res, err := drv.Act(context.Background(), "", []cua.Action{
			{Kind: cua.ActClick, X: 100, Y: 200},
			{Kind: cua.ActClick, X: 300, Y: 400},
		}, false, cua.Hooks{
			OnPause: func(bool, string) { pauseCalled = true },
		})
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("expected nil err on click takeover, got %v", err)
		}
		if !res.Interrupted || res.InterruptReason != "physical mouse clicked" || res.Completed != 1 {
			t.Fatalf("expected instant click takeover, got %+v", res)
		}
		if pauseCalled || elapsed >= 250*time.Millisecond {
			t.Fatalf("expected immediate click abort without soft pause (pauseCalled=%v elapsed=%v)", pauseCalled, elapsed)
		}
	})
}

func TestActHooksOnStepAndShouldInterrupt(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	backend := &fakePlatformBackend{
		elements: []rawElement{
			{Role: "button", Name: "Next", Bounds: cua.Rect{X: 40, Y: 50, W: 100, H: 30}},
		},
	}

	drv := newDriver(backend)
	snap, err := drv.Snapshot(ctx, SnapshotOptions{})
	if err != nil {
		t.Fatalf("Snapshot failed: %v", err)
	}

	var observed []int
	var observedBounds []*cua.Rect
	stopAfterFirst := false

	hooks := cua.Hooks{
		OnStep: func(index int, _ cua.Action, bounds *cua.Rect) {
			observed = append(observed, index)
			if bounds != nil {
				cp := *bounds
				observedBounds = append(observedBounds, &cp)
			} else {
				observedBounds = append(observedBounds, nil)
			}
			stopAfterFirst = true
		},
		ShouldInterrupt: func() (string, bool) {
			if stopAfterFirst {
				return "user pressed escape", true
			}
			return "", false
		},
	}

	res, err := drv.Act(ctx, snap.ID, []cua.Action{
		{Kind: cua.ActClick, Ref: "e1"},
		{Kind: cua.ActClick, X: 10, Y: 10},
	}, false, hooks)
	if err != nil {
		t.Fatalf("expected nil err on hook interrupt, got %v", err)
	}
	if res.Completed != 1 || !res.Interrupted || res.InterruptReason != "user pressed escape" {
		t.Fatalf("unexpected ActResult: %+v", res)
	}
	if res.Snapshot.ID == "" {
		t.Fatal("expected populated Snapshot on hook interrupt")
	}
	if len(observed) != 1 || observed[0] != 0 || observedBounds[0] == nil || observedBounds[0].X != 40 {
		t.Fatalf("unexpected OnStep observations: indices=%v bounds=%+v", observed, observedBounds)
	}
	if len(backend.clicks) != 1 {
		t.Fatalf("expected only step 0 executed, got %+v", backend.clicks)
	}
}

func TestActAllActionKindsAndUnsupported(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	backend := &fakePlatformBackend{
		elements: []rawElement{
			{Role: "textbox", Name: "Input", Bounds: cua.Rect{X: 100, Y: 100, W: 100, H: 40}},
			{Role: "combobox", Name: "Country", Bounds: cua.Rect{X: 100, Y: 160, W: 100, H: 40}},
		},
	}

	drv := newDriver(backend)
	snap, err := drv.Snapshot(ctx, SnapshotOptions{})
	if err != nil {
		t.Fatalf("Snapshot failed: %v", err)
	}

	steps := []cua.Action{
		{Kind: cua.ActClick, X: 10, Y: 20},
		{Kind: cua.ActDoubleClick, X: 30, Y: 40},
		{Kind: cua.ActRightClick, X: 50, Y: 60},
		{Kind: cua.ActHover, X: 70, Y: 80},
		{Kind: cua.ActDrag, X: 70, Y: 80, ToX: 120, ToY: 140},
		{Kind: cua.ActScroll, X: 120, Y: 140, DeltaX: 1, DeltaY: -3},
		{Kind: cua.ActFill, Ref: "e1", Text: "hello"},
		{Kind: cua.ActType, Text: " world"},
		{Kind: cua.ActPress, Key: "Tab"},
		{Kind: cua.ActSelect, Ref: "e2", Text: "Canada"},
		{Kind: cua.ActWait, TimeoutMs: 10},
		{Kind: cua.ActWaitSettle, TimeoutMs: 1},
	}

	res, err := drv.Act(ctx, snap.ID, steps, true, cua.Hooks{})
	if err != nil {
		t.Fatalf("Act failed: %v", err)
	}
	if res.Completed != len(steps) {
		t.Fatalf("expected Completed=%d, got %d", len(steps), res.Completed)
	}
	if res.Snapshot.ID == "" || len(res.Snapshot.JPEG) == 0 {
		t.Fatalf("expected vision snapshot after batch, got id=%q jpegLen=%d", res.Snapshot.ID, len(res.Snapshot.JPEG))
	}
	if len(backend.clicks) != 5 {
		t.Fatalf("expected 5 clicks (click, dbl, right, fill@e1, select@e2), got %+v", backend.clicks)
	}
	if backend.clicks[1].count != 2 || backend.clicks[2].button != mouseRight {
		t.Fatalf("unexpected click details: %+v", backend.clicks)
	}
	if len(backend.moves) != 1 || backend.moves[0] != image.Pt(70, 80) {
		t.Fatalf("unexpected moves: %+v", backend.moves)
	}
	if len(backend.drags) != 1 || backend.drags[0] != (recordedDrag{70, 80, 120, 140}) {
		t.Fatalf("unexpected drags: %+v", backend.drags)
	}
	if len(backend.scrolls) != 1 || backend.scrolls[0] != (recordedScroll{x: 120, y: 140, move: true, deltaX: 1, deltaY: -3}) {
		t.Fatalf("unexpected scrolls: %+v", backend.scrolls)
	}
	if wantPressed := []string{"Ctrl+a", "BackSpace", "Tab", "Return"}; strings.Join(backend.pressed, ",") != strings.Join(wantPressed, ",") {
		t.Fatalf("pressed=%v, want %v", backend.pressed, wantPressed)
	}
	if wantTyped := []string{"hello", " world", "Canada"}; strings.Join(backend.typed, "|") != strings.Join(wantTyped, "|") {
		t.Fatalf("typed=%v, want %v", backend.typed, wantTyped)
	}

	for _, unsupported := range []cua.ActionKind{"navigate", "eval_js", "bogus"} {
		uRes, uErr := drv.Act(ctx, snap.ID, []cua.Action{{Kind: unsupported}}, false, cua.Hooks{})
		if uErr == nil {
			t.Fatalf("expected error for unknown action %s", unsupported)
		}
		if uRes.Completed != 0 || uRes.Snapshot.ID == "" {
			t.Fatalf("expected Completed=0 and fresh snapshot for %s, got %+v", unsupported, uRes)
		}
	}
}

func TestActWaitSettleRespectsContextCancel(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	drv := newDriver(&fakePlatformBackend{})
	res, err := drv.Act(ctx, "", []cua.Action{{Kind: cua.ActWaitSettle, TimeoutMs: 10000}}, false, cua.Hooks{})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v (res=%+v)", err, res)
	}
}

func TestActScrollUpdatesCursorDriftBaselineBeforeNextStep(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	backend := &fakePlatformBackend{
		cursorX:  10,
		cursorY:  10,
		cursorOK: true,
		elements: []rawElement{
			{Role: "list", Name: "Feed", Bounds: cua.Rect{X: 400, Y: 300, W: 80, H: 40}},
			{Role: "button", Name: "Next", Bounds: cua.Rect{X: 500, Y: 300, W: 80, H: 40}},
		},
	}

	drv := newDriver(backend)
	snap, err := drv.Snapshot(ctx, SnapshotOptions{})
	if err != nil {
		t.Fatalf("Snapshot failed: %v", err)
	}

	res, err := drv.Act(ctx, snap.ID, []cua.Action{
		{Kind: cua.ActScroll, Ref: "e1", DeltaY: 3},
		{Kind: cua.ActClick, Ref: "e2"},
	}, false, cua.Hooks{})
	if err != nil {
		t.Fatalf("Act failed: %v", err)
	}
	if res.Completed != 2 || res.Interrupted {
		t.Fatalf("expected Completed=2 and Interrupted=false, got %+v", res)
	}
	if len(backend.scrolls) != 1 || backend.scrolls[0] != (recordedScroll{x: 440, y: 320, move: true, deltaY: 3}) {
		t.Fatalf("unexpected scroll record: %+v", backend.scrolls)
	}
	if len(backend.clicks) != 1 || backend.clicks[0].x != 540 || backend.clicks[0].y != 320 {
		t.Fatalf("unexpected clicks: %+v", backend.clicks)
	}

	// Scroll without Ref or (X, Y) must pass move == false and leave cursor untouched.
	res2, err := drv.Act(ctx, snap.ID, []cua.Action{
		{Kind: cua.ActScroll, DeltaY: 3},
	}, false, cua.Hooks{})
	if err != nil {
		t.Fatalf("Act scroll without target failed: %v", err)
	}
	if res2.Completed != 1 || res2.Interrupted {
		t.Fatalf("expected Completed=1 and Interrupted=false, got %+v", res2)
	}
	if len(backend.scrolls) != 2 || backend.scrolls[1].move {
		t.Fatalf("expected move == false for untargeted scroll, got %+v", backend.scrolls)
	}
	if cx, cy, ok := drv.CursorPos(); !ok || cx != 540 || cy != 320 {
		t.Fatalf("expected cursor untouched at (540, 320), got (%d, %d, %v)", cx, cy, ok)
	}
}

func TestActWaitSettleReturnsEarlyOnQuiescence(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	var calls atomic.Int32
	backend := &fakePlatformBackend{
		settleProbe: func(context.Context) (uint64, error) {
			switch calls.Add(1) {
			case 1:
				return 1, nil
			case 2:
				return 2, nil
			default:
				return 3, nil
			}
		},
	}

	drv := newDriver(backend)
	start := time.Now()
	res, err := drv.Act(ctx, "", []cua.Action{{Kind: cua.ActWaitSettle, TimeoutMs: 5000}}, false, cua.Hooks{})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("Act failed: %v", err)
	}
	if res.Completed != 1 || res.Interrupted {
		t.Fatalf("expected Completed=1 and Interrupted=false, got %+v", res)
	}
	if elapsed >= time.Second {
		t.Fatalf("expected early quiescence return in < 1s, took %v", elapsed)
	}
	if got := calls.Load(); got < 4 {
		t.Fatalf("expected at least 4 probe samples (2 mutations + stable match), got %d", got)
	}
}

func TestCursorDriftGuardMethodsAndConcurrency(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	cx, cy := 100, 100
	ok := true

	guard := NewCursorDriftGuard(func() (int, int, bool) {
		mu.Lock()
		defer mu.Unlock()
		return cx, cy, ok
	}, 0) // defaults to DefaultDriftThresholdPx (48)

	if reason, stop := guard.ShouldInterrupt(); stop || reason != "" {
		t.Fatalf("expected no interrupt without baseline, got %q %v", reason, stop)
	}

	guard.SeedFromCursor()
	if _, stop := guard.ShouldInterrupt(); stop {
		t.Fatal("expected no interrupt at seeded position")
	}

	mu.Lock()
	cx, cy = 100+DefaultDriftThresholdPx, 100 // exact threshold (48px) should not interrupt
	mu.Unlock()
	if _, stop := guard.ShouldInterrupt(); stop {
		t.Fatal("expected no interrupt at exact threshold distance")
	}

	mu.Lock()
	cx, cy = 100+DefaultDriftThresholdPx+1, 100 // 49px > 48px should interrupt
	mu.Unlock()
	if reason, stop := guard.ShouldInterrupt(); !stop || reason != "physical mouse moved" {
		t.Fatalf("expected interrupt beyond threshold, got %q %v", reason, stop)
	}

	guard.Reset()
	if _, stop := guard.ShouldInterrupt(); stop {
		t.Fatal("expected no interrupt after Reset")
	}

	wrapped := guard.WrapHooks(cua.Hooks{
		ShouldInterrupt: func() (string, bool) {
			return "custom reason", true
		},
	})
	if reason, stop := wrapped.ShouldInterrupt(); !stop || reason != "custom reason" {
		t.Fatalf("expected hook ShouldInterrupt priority, got %q %v", reason, stop)
	}

	// Verify thread safety under -race.
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			for j := range 25 {
				guard.Record(n+j, n+j)
				_, _ = guard.ShouldInterrupt()
				guard.SeedFromCursor()
			}
		}(i)
	}
	wg.Wait()
	_ = time.Millisecond // ensure time import remains clearly tied to WaitSettle/timing tests if needed
}

func TestMarkRendererPluggable(t *testing.T) {
	t.Parallel()

	var capturedElems []cua.Element
	renderer := func(_ image.Image, elems []cua.Element, _, _ int) ([]byte, int, int, error) {
		capturedElems = append([]cua.Element(nil), elems...)
		return []byte{0xff, 0xd8, 0xff, 0xd9}, 111, 222, nil
	}

	drv := newDriverWithConfig(&fakePlatformBackend{
		elements: []rawElement{
			{Role: "button", Name: "A", Bounds: cua.Rect{X: 150, Y: 260, W: 40, H: 20}},
		},
		captureOriginX: 100,
		captureOriginY: 200,
	}, Config{
		MarkRenderer:     renderer,
		DriftThresholdPx: 25,
	})

	snap, err := drv.Snapshot(context.Background(), SnapshotOptions{Vision: true, Marks: true})
	if err != nil {
		t.Fatalf("Snapshot failed: %v", err)
	}
	if snap.Width != 111 || snap.Height != 222 {
		t.Fatalf("unexpected dimensions from custom MarkRenderer: %dx%d", snap.Width, snap.Height)
	}
	if len(capturedElems) != 1 || capturedElems[0].Bounds.X != 50 || capturedElems[0].Bounds.Y != 60 {
		t.Fatalf("expected translated bounds (50,60), got %+v", capturedElems)
	}
	if snap.Elements[0].Bounds.X != 150 || snap.Elements[0].Bounds.Y != 260 {
		t.Fatalf("expected snapshot.Elements to preserve screen bounds, got %+v", snap.Elements[0].Bounds)
	}

	capturedElems = nil
	if _, err := drv.Snapshot(context.Background(), SnapshotOptions{Vision: true, Marks: false}); err != nil {
		t.Fatalf("Snapshot without marks failed: %v", err)
	}
	if capturedElems != nil {
		t.Fatalf("expected nil elements passed to MarkRenderer when Marks=false, got %+v", capturedElems)
	}

	if _, err := OpenWithConfig(Config{
		Env:          func(string) (string, bool) { return "", false },
		MarkRenderer: renderer,
	}); !errors.Is(err, ErrNoDisplay) {
		t.Fatalf("OpenWithConfig without display error = %v, want ErrNoDisplay", err)
	}
}

func TestClampRect(t *testing.T) {
	bounds := cua.Rect{X: -1920, Y: 0, W: 3840, H: 1080}
	got := clampRect(cua.Rect{X: -2000, Y: 100, W: 500, H: 2000}, bounds)
	if got != (cua.Rect{X: -1920, Y: 100, W: 420, H: 980}) {
		t.Fatalf("clampRect = %+v, want {-1920 100 420 980}", got)
	}
	if empty := clampRect(cua.Rect{X: 5000, Y: 0, W: 100, H: 100}, bounds); empty != (cua.Rect{}) {
		t.Fatalf("expected empty rect for out-of-bounds input, got %+v", empty)
	}
}

func TestActWaitFixedDurationAndRealTimeTakeoverInterrupts(t *testing.T) {
	t.Parallel()

	t.Run("wait_holds_full_fixed_duration_unlike_wait_settle", func(t *testing.T) {
		t.Parallel()
		drv := newDriver(&fakePlatformBackend{})
		start := time.Now()
		res, err := drv.Act(context.Background(), "", []cua.Action{
			{Kind: cua.ActWait, TimeoutMs: 90},
		}, false, cua.Hooks{})
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("Act(wait) failed: %v", err)
		}
		if res.Completed != 1 || res.Interrupted {
			t.Fatalf("expected Completed=1 and Interrupted=false, got %+v", res)
		}
		if elapsed < 80*time.Millisecond {
			t.Fatalf("expected fixed wait >= 80ms, returned early in %v", elapsed)
		}
	})

	t.Run("physical_mouse_takeover_interrupts_long_wait_within_poll_window", func(t *testing.T) {
		t.Parallel()
		backend := &fakePlatformBackend{
			cursorX:  100,
			cursorY:  100,
			cursorOK: true,
			elements: []rawElement{
				{Role: "button", Name: "AfterTakeover", Bounds: cua.Rect{X: 10, Y: 10, W: 40, H: 20}},
			},
		}
		drv := newDriverWithConfig(backend, Config{SoftPauseDisabled: true})

		go func() {
			time.Sleep(70 * time.Millisecond)
			backend.mu.Lock()
			backend.cursorX = 180
			backend.cursorY = 180
			backend.mu.Unlock()
		}()

		start := time.Now()
		res, err := drv.Act(context.Background(), "", []cua.Action{
			{Kind: cua.ActClick, X: 100, Y: 100},
			{Kind: cua.ActWait, TimeoutMs: 2500},
			{Kind: cua.ActClick, X: 200, Y: 200},
		}, false, cua.Hooks{})
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("expected nil err on takeover during wait, got %v", err)
		}
		if !res.Interrupted || res.InterruptReason != "physical mouse moved" {
			t.Fatalf("expected physical mouse moved interruption, got %+v", res)
		}
		if res.Completed != 1 {
			t.Fatalf("expected Completed=1 (click completed, wait aborted mid-step), got %d", res.Completed)
		}
		if elapsed >= 750*time.Millisecond {
			t.Fatalf("expected real-time abort during 2.5s wait, took %v", elapsed)
		}
		if res.Snapshot.ID == "" || len(res.Snapshot.Elements) != 1 {
			t.Fatalf("expected fresh snapshot on interrupt, got %+v", res.Snapshot)
		}
		if len(backend.clicks) != 1 {
			t.Fatalf("expected step 2 skipped, got clicks=%+v", backend.clicks)
		}
	})

	t.Run("takeover_interrupts_active_wait_settle_by_canceling_step_context", func(t *testing.T) {
		t.Parallel()
		var seq atomic.Uint64
		var stopRequested atomic.Bool
		backend := &fakePlatformBackend{
			settleProbe: func(context.Context) (uint64, error) {
				// Continuously mutate digest so WaitSettle would otherwise block for full 4s budget.
				return seq.Add(1), nil
			},
		}
		drv := newDriver(backend)

		go func() {
			time.Sleep(70 * time.Millisecond)
			stopRequested.Store(true)
		}()

		start := time.Now()
		res, err := drv.Act(context.Background(), "", []cua.Action{
			{Kind: cua.ActWaitSettle, TimeoutMs: 4000},
		}, false, cua.Hooks{
			ShouldInterrupt: func() (string, bool) {
				if stopRequested.Load() {
					return "operator pressed stop", true
				}
				return "", false
			},
		})
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("expected nil err on takeover during wait_settle, got %v", err)
		}
		if res.Completed != 0 || !res.Interrupted || res.InterruptReason != "operator pressed stop" {
			t.Fatalf("expected Completed=0 Interrupted=true, got %+v", res)
		}
		if elapsed >= 750*time.Millisecond {
			t.Fatalf("expected fast cancellation during 4s wait_settle, took %v", elapsed)
		}
		if res.Snapshot.ID == "" {
			t.Fatal("expected fresh snapshot on wait_settle interrupt")
		}
	})

	t.Run("takeover_during_final_instantaneous_step_reports_interrupted_true", func(t *testing.T) {
		t.Parallel()
		backend := &fakePlatformBackend{
			cursorX:  50,
			cursorY:  50,
			cursorOK: true,
			onClick: func(b *fakePlatformBackend, _, _ int, _ mouseButton, _ int) {
				// Simulate human moving physical mouse right after the final step's click fires.
				b.mu.Lock()
				b.cursorX = 250
				b.cursorY = 250
				b.mu.Unlock()
			},
		}
		drv := newDriverWithConfig(backend, Config{SoftPauseDisabled: true})

		res, err := drv.Act(context.Background(), "", []cua.Action{
			{Kind: cua.ActClick, X: 80, Y: 90},
		}, false, cua.Hooks{})
		if err != nil {
			t.Fatalf("expected nil err on post-final-step takeover, got %v", err)
		}
		if res.Completed != 1 || !res.Interrupted || res.InterruptReason != "physical mouse moved" {
			t.Fatalf("expected Completed=1 Interrupted=true after final step mouse move, got %+v", res)
		}
		if res.Snapshot.ID == "" {
			t.Fatal("expected fresh snapshot after final-step interrupt")
		}
	})
}

func TestDriverCloseWindow(t *testing.T) {
	t.Parallel()
	backend := &fakePlatformBackend{
		windows: []Window{
			{ID: "0x100", Title: "Editor"},
			{ID: "0x200", Title: "Calculator"},
		},
	}
	drv := newDriver(backend)

	if err := drv.CloseWindow(context.Background(), "0x200"); err != nil {
		t.Fatalf("CloseWindow(0x200) error = %v", err)
	}
	wins, err := drv.Windows(context.Background())
	if err != nil || len(wins) != 1 || wins[0].ID != "0x100" {
		t.Fatalf("Windows() after CloseWindow = %+v, err=%v", wins, err)
	}
	if err := drv.CloseWindow(context.Background(), "0x999"); err == nil {
		t.Fatal("expected error closing unknown window")
	}
}

func TestActProjectsVisionWindowOffsetAndDownscaleCoordinates(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// Simulate a maximized 1854x1048 desktop window offset by Ubuntu's 66px dock and GNOME's 32px top bar.
	// RenderMarks downscales 1854x1048 -> 1280x724 (scale = 1280/1854 = 0.6904).
	backend := &fakePlatformBackend{
		windows: []Window{
			{ID: "0x4e00004", Title: "Obsidian", Focused: true, Bounds: cua.Rect{X: 66, Y: 32, W: 1854, H: 1048}},
		},
		captureImg:     solidImage(1854, 1048, color.RGBA{R: 18, G: 22, B: 30, A: 255}),
		captureOriginX: 66,
		captureOriginY: 32,
		elements: []rawElement{
			{Role: "tree item", Name: "Personal", Bounds: cua.Rect{X: 150, Y: 210, W: 180, H: 28}},
			{Role: "tree item", Name: "Coding", Bounds: cua.Rect{X: 150, Y: 320, W: 180, H: 28}},
		},
	}

	drv := newDriver(backend)
	snap, err := drv.Snapshot(ctx, SnapshotOptions{
		WindowID: "0x4e00004",
		Vision:   true,
		Marks:    true,
	})
	if err != nil {
		t.Fatalf("Snapshot(Vision=true) error = %v", err)
	}
	if snap.Width != 1280 || snap.Height != 724 {
		t.Fatalf("Snapshot dimensions = %dx%d, want 1280x724", snap.Width, snap.Height)
	}

	// Screen target (150, 210) appears in the 1280x724 JPEG at ((150-66)*1280/1854, (210-32)*724/1048) = (58, 123).
	var stepRect *cua.Rect
	res, err := drv.Act(ctx, snap.ID, []cua.Action{
		{Kind: cua.ActClick, X: 58, Y: 123},
		{Kind: cua.ActDrag, Ref: "@e1", ToRef: "@e2"},
		{Kind: cua.ActDrag, X: 58, Y: 123, ToX: 58, ToY: 199},
	}, true, cua.Hooks{
		OnStep: func(idx int, _ cua.Action, b *cua.Rect) {
			if idx == 0 && b != nil {
				cp := *b
				stepRect = &cp
			}
		},
	})
	if err != nil {
		t.Fatalf("Act() error = %v", err)
	}
	if res.Completed != 3 || len(backend.clicks) != 1 || len(backend.drags) != 2 {
		t.Fatalf("unexpected Act outcome res=%+v clicks=%+v drags=%+v", res, backend.clicks, backend.drags)
	}
	if got := backend.clicks[0]; got.x != 150 || got.y != 210 {
		t.Fatalf("projected vision click = (%d,%d), want (150,210)", got.x, got.y)
	}
	if stepRect == nil || stepRect.X != 150 || stepRect.Y != 210 {
		t.Fatalf("OnStep projected bounds = %+v, want (150,210)", stepRect)
	}
	if d0 := backend.drags[0]; d0.fromX != 240 || d0.fromY != 224 || d0.toX != 240 || d0.toY != 334 {
		t.Fatalf("ref->to_ref drag = %+v, want (240,224)->(240,334)", d0)
	}
	if d1 := backend.drags[1]; d1.fromX != 150 || d1.fromY != 210 || d1.toX != 150 || d1.toY != 320 {
		t.Fatalf("projected xy->to_xy drag = %+v, want (150,210)->(150,320)", d1)
	}
}
