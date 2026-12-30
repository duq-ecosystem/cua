package browser

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chromedp/chromedp/kb"
	"github.com/duq-ecosystem/cua"
)

func findChromeBinary(t *testing.T) string {
	t.Helper()
	for _, candidate := range []string{
		"/usr/bin/google-chrome",
		"google-chrome",
		"google-chrome-stable",
		"chrome",
		"chromium",
		"chromium-browser",
	} {
		if path, err := exec.LookPath(candidate); err == nil {
			return path
		}
	}
	if os.Getenv("CI") != "" {
		t.Fatal("CI is set but no Chrome/Chromium binary was found")
	}
	t.Skip("no Chrome/Chromium binary available")
	return ""
}

func newManagedTestEngine(t *testing.T) *Engine {
	t.Helper()
	bin := findChromeBinary(t)
	eng := New(Config{
		Mode:       ModeManaged,
		BinaryPath: bin,
		Headless:   true,
	})
	t.Cleanup(func() {
		_ = eng.Close()
	})
	return eng
}

func findElementByRoleAndName(t *testing.T, elems []cua.Element, role, name string) cua.Element {
	t.Helper()
	for _, el := range elems {
		if el.Role == role && strings.Contains(el.Name, name) {
			return el
		}
	}
	t.Fatalf("element with role=%q name=%q not found in %+v", role, name, elems)
	return cua.Element{}
}

func findRefByRoleAndName(t *testing.T, elems []cua.Element, role, name string) string {
	t.Helper()
	return findElementByRoleAndName(t, elems, role, name).Ref
}

func TestParseKeyChord(t *testing.T) {
	cases := []struct {
		spec     string
		wantKey  string
		wantMods kb.Modifier
	}{
		{spec: "Ctrl+A", wantKey: "a", wantMods: kb.ModifierCtrl},
		{spec: "Ctrl+C", wantKey: "c", wantMods: kb.ModifierCtrl},
		{spec: "Meta+K", wantKey: "k", wantMods: kb.ModifierMeta},
		{spec: "Ctrl+Shift+a", wantKey: "A", wantMods: kb.ModifierCtrl | kb.ModifierShift},
		{spec: "A", wantKey: "A", wantMods: kb.ModifierShift},
		{spec: "a", wantKey: "a", wantMods: kb.ModifierNone},
	}

	for _, tc := range cases {
		t.Run(tc.spec, func(t *testing.T) {
			key, mods, err := parseKeyChord(tc.spec)
			if err != nil {
				t.Fatalf("parseKeyChord(%q): %v", tc.spec, err)
			}
			if key != tc.wantKey || mods != tc.wantMods {
				t.Fatalf("parseKeyChord(%q) = (%q, %v), want (%q, %v)", tc.spec, key, mods, tc.wantKey, tc.wantMods)
			}
		})
	}
}

func TestBrowserActionKindValid(t *testing.T) {
	validKinds := []ActionKind{
		ActClick,
		ActDoubleClick,
		ActRightClick,
		ActHover,
		ActFill,
		ActType,
		ActPress,
		ActSelect,
		ActScroll,
		ActDrag,
		ActNavigate,
		ActEvalJS,
		ActWaitSettle,
	}
	if len(validKinds) != 13 {
		t.Fatalf("expected 13 browser ActionKind values, got %d", len(validKinds))
	}
	for _, k := range validKinds {
		if !k.Valid() {
			t.Fatalf("expected browser ActionKind %q to be Valid()", k)
		}
	}
	for _, invalid := range []ActionKind{"", "bogus"} {
		if invalid.Valid() {
			t.Fatalf("expected %q to be invalid", invalid)
		}
	}
}

func TestActAllActionKinds(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<!doctype html>
<html>
<head><title>Action Kitchen Sink</title></head>
<body style="margin:0;padding:12px;height:2400px;font-family:sans-serif">
  <div style="display:flex;flex-direction:column;gap:8px;max-width:420px">
    <input id="fill-input" type="text" aria-label="Fill Input" />
    <x-input id="custom-input" tabindex="0" role="textbox" aria-label="Custom Input" style="display:block;height:24px;border:1px solid #888"></x-input>
    <input id="type-input" type="text" aria-label="Type Input" />
    <select id="color-select" aria-label="Color Select">
      <option value="red">Red</option>
      <option value="green">Green</option>
      <option value="blue">Blue</option>
    </select>
    <button id="click-btn" type="button">Click Target</button>
    <button id="dbl-btn" type="button">Double Target</button>
    <button id="rclick-btn" type="button">Right Target</button>
    <button id="hover-btn" type="button">Hover Target</button>
    <div id="drag-handle" role="button" tabindex="0" style="width:80px;height:36px;background:#3b82f6;color:#fff;display:flex;align-items:center;justify-content:center">Drag Box</div>
    <button id="async-btn" type="button">Spawn Delayed</button>
    <div id="async-slot"></div>
  </div>
  <script>
    customElements.define('x-input', class extends HTMLElement {
      get value() { return this._val || ''; }
      set value(v) { this._val = v; }
    });
    window.__log = {
      filled: '',
      customFilled: '',
      typed: '',
      pressedEnter: false,
      ctrlACtrl: false,
      ctrlAShift: true,
      selected: '',
      clicked: 0,
      dblClicked: 0,
      rightClicked: 0,
      hovered: 0,
      dragged: false,
      dragStartX: 0,
      dragEndX: 0
    };
    document.getElementById('fill-input').addEventListener('input', e => { window.__log.filled = e.target.value; });
    document.getElementById('custom-input').addEventListener('input', e => { window.__log.customFilled = e.target.value; });
    document.getElementById('type-input').addEventListener('input', e => { window.__log.typed = e.target.value; });
    document.getElementById('type-input').addEventListener('keydown', e => {
      if (e.key === 'Enter') window.__log.pressedEnter = true;
      if (e.key.toLowerCase() === 'a' && e.ctrlKey) {
        window.__log.ctrlACtrl = e.ctrlKey;
        window.__log.ctrlAShift = e.shiftKey;
      }
    });
    document.getElementById('color-select').addEventListener('change', e => { window.__log.selected = e.target.value; });
    document.getElementById('click-btn').addEventListener('click', () => { window.__log.clicked++; });
    document.getElementById('dbl-btn').addEventListener('dblclick', () => { window.__log.dblClicked++; });
    document.getElementById('rclick-btn').addEventListener('contextmenu', e => { e.preventDefault(); window.__log.rightClicked++; });
    document.getElementById('hover-btn').addEventListener('mousemove', () => { window.__log.hovered++; });

    var dragEl = document.getElementById('drag-handle');
    var dragging = false;
    dragEl.addEventListener('mousedown', e => { dragging = true; window.__log.dragStartX = e.clientX; });
    window.addEventListener('mousemove', e => { if (dragging) window.__log.dragEndX = e.clientX; });
    window.addEventListener('mouseup', () => {
      if (dragging && Math.abs(window.__log.dragEndX - window.__log.dragStartX) >= 40) {
        window.__log.dragged = true;
      }
      dragging = false;
    });

    document.getElementById('async-btn').addEventListener('click', () => {
      setTimeout(() => {
        var p = document.createElement('p');
        p.id = 'settled-node';
        p.textContent = 'settled-ok';
        document.getElementById('async-slot').appendChild(p);
      }, 30);
    });
  </script>
</body>
</html>`))
	})
	mux.HandleFunc("/next", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<!doctype html><html><head><title>Second Page</title></head><body><h1>Arrived</h1></body></html>`))
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	eng := newManagedTestEngine(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	tab, err := eng.OpenTab(ctx, srv.URL)
	if err != nil {
		t.Fatalf("OpenTab: %v", err)
	}

	snap, err := eng.Snapshot(ctx, SnapshotOptions{TabID: tab.ID})
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}

	fillRef := findRefByRoleAndName(t, snap.Elements, "textbox", "Fill Input")
	customRef := findRefByRoleAndName(t, snap.Elements, "textbox", "Custom Input")
	typeRef := findRefByRoleAndName(t, snap.Elements, "textbox", "Type Input")
	selectRef := findRefByRoleAndName(t, snap.Elements, "combobox", "Color Select")
	clickRef := findRefByRoleAndName(t, snap.Elements, "button", "Click Target")
	dblRef := findRefByRoleAndName(t, snap.Elements, "button", "Double Target")
	rclickRef := findRefByRoleAndName(t, snap.Elements, "button", "Right Target")
	hoverRef := findRefByRoleAndName(t, snap.Elements, "button", "Hover Target")
	dragEl := findElementByRoleAndName(t, snap.Elements, "button", "Drag Box")
	asyncRef := findRefByRoleAndName(t, snap.Elements, "button", "Spawn Delayed")

	res, err := eng.Act(ctx, tab.ID, snap.ID, []Action{
		{Kind: ActFill, Ref: fillRef, Text: "filled-value"},
		{Kind: ActFill, Ref: customRef, Text: "custom-ok"},
		{Kind: ActType, Ref: typeRef, Text: "typed"},
		{Kind: ActPress, Ref: typeRef, Key: "Enter"},
		{Kind: ActPress, Ref: typeRef, Key: "Ctrl+A"},
		{Kind: ActSelect, Ref: selectRef, Text: "Green"},
		{Kind: ActClick, Ref: "@" + clickRef},
		{Kind: ActDoubleClick, Ref: dblRef},
		{Kind: ActRightClick, Ref: rclickRef},
		{Kind: ActHover, Ref: hoverRef},
		{Kind: ActDrag, Ref: dragEl.Ref, ToX: dragEl.Bounds.X + dragEl.Bounds.W/2 + 120, ToY: dragEl.Bounds.Y + dragEl.Bounds.H/2},
		{Kind: ActClick, Ref: asyncRef},
		{Kind: ActWaitSettle, TimeoutMs: 1000},
		{Kind: ActScroll, DeltaY: 300},
		{Kind: ActEvalJS, Text: `JSON.stringify({log: window.__log, settled: !!document.getElementById('settled-node'), scrollY: window.scrollY})`},
	}, false, Hooks{})
	if err != nil {
		t.Fatalf("Act batch 1 failed: %v", err)
	}
	if res.Completed != 15 {
		t.Fatalf("Completed = %d, want 15", res.Completed)
	}
	for _, want := range []string{
		`"filled":"filled-value"`,
		`"customFilled":"custom-ok"`,
		`"typed":"typed"`,
		`"pressedEnter":true`,
		`"ctrlACtrl":true`,
		`"ctrlAShift":false`,
		`"selected":"green"`,
		`"clicked":1`,
		`"dblClicked":1`,
		`"rightClicked":1`,
		`"dragged":true`,
		`"settled":true`,
	} {
		if !strings.Contains(res.EvalOutput, want) {
			t.Fatalf("EvalOutput missing %s; got %s", want, res.EvalOutput)
		}
	}
	if strings.Contains(res.EvalOutput, `"hovered":0`) {
		t.Fatalf("expected hover event > 0, got %s", res.EvalOutput)
	}
	if strings.Contains(res.EvalOutput, `"scrollY":0`) {
		t.Fatalf("expected scrollY > 0 after ActScroll, got %s", res.EvalOutput)
	}

	// Test ActNavigate in its own step.
	navRes, err := eng.Act(ctx, tab.ID, res.Snapshot.ID, []Action{
		{Kind: ActNavigate, Text: srv.URL + "/next"},
		{Kind: ActWaitSettle, TimeoutMs: 1000},
	}, false, Hooks{})
	if err != nil {
		t.Fatalf("ActNavigate failed: %v", err)
	}
	if navRes.Snapshot.Title != "Second Page" {
		t.Fatalf("after navigate Title = %q, want %q", navRes.Snapshot.Title, "Second Page")
	}
	findRefByRoleAndName(t, navRes.Snapshot.Elements, "heading", "Arrived")
}

func TestActSPAMidBatchStaleRefDetection(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<!doctype html>
<html>
<head><title>SPA Rerender</title></head>
<body>
  <button id="replace" type="button">Replace UI</button>
  <button id="hide-btn" type="button">Hide Next</button>
  <button id="target-hidden" type="button">Soon Hidden</button>
  <div id="container">
    <button id="old" type="button">Old Action</button>
  </div>
  <script>
    document.getElementById('replace').addEventListener('click', function() {
      document.getElementById('container').innerHTML = '<button id="fresh" type="button">Fresh Action</button>';
    });
    document.getElementById('hide-btn').addEventListener('click', function() {
      document.getElementById('target-hidden').style.visibility = 'hidden';
    });
  </script>
</body>
</html>`))
	}))
	defer srv.Close()

	eng := newManagedTestEngine(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	tab, err := eng.OpenTab(ctx, srv.URL)
	if err != nil {
		t.Fatalf("OpenTab: %v", err)
	}

	snap, err := eng.Snapshot(ctx, SnapshotOptions{TabID: tab.ID})
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}

	refReplace := findRefByRoleAndName(t, snap.Elements, "button", "Replace UI")
	refOld := findRefByRoleAndName(t, snap.Elements, "button", "Old Action")

	res, err := eng.Act(ctx, tab.ID, snap.ID, []Action{
		{Kind: ActClick, Ref: refReplace},
		{Kind: ActClick, Ref: refOld},
	}, false, Hooks{})
	if err == nil {
		t.Fatalf("expected stale ref error, got nil (res=%+v)", res)
	}
	if !strings.Contains(err.Error(), refOld) {
		t.Fatalf("expected error to mention stale ref %q, got %v", refOld, err)
	}
	if res.Completed != 1 {
		t.Fatalf("Completed = %d, want 1", res.Completed)
	}
	if res.Snapshot.ID == "" || res.Snapshot.ID == snap.ID {
		t.Fatalf("expected fresh snapshot ID different from %q, got %q", snap.ID, res.Snapshot.ID)
	}
	findRefByRoleAndName(t, res.Snapshot.Elements, "button", "Fresh Action")

	// Also verify mid-batch visibility: hidden triggers stale-ref detection.
	refHide := findRefByRoleAndName(t, res.Snapshot.Elements, "button", "Hide Next")
	refSoonHidden := findRefByRoleAndName(t, res.Snapshot.Elements, "button", "Soon Hidden")
	visRes, visErr := eng.Act(ctx, tab.ID, res.Snapshot.ID, []Action{
		{Kind: ActClick, Ref: refHide},
		{Kind: ActClick, Ref: refSoonHidden},
	}, false, Hooks{})
	if visErr == nil || !strings.Contains(visErr.Error(), refSoonHidden) {
		t.Fatalf("expected stale ref error for visibility:hidden ref %q, got (%+v, %v)", refSoonHidden, visRes, visErr)
	}
	if visRes.Completed != 1 {
		t.Fatalf("Completed = %d, want 1", visRes.Completed)
	}
	if visRes.Snapshot.ID == "" || visRes.Snapshot.ID == res.Snapshot.ID {
		t.Fatalf("expected fresh snapshot after visibility:hidden stale ref, got %q", visRes.Snapshot.ID)
	}

	// Also verify unknown snapshotID fails cleanly with a fresh snapshot.
	unkRes, unkErr := eng.Act(ctx, tab.ID, "s999999", []Action{
		{Kind: ActClick, Ref: "e1"},
	}, false, Hooks{})
	if unkErr == nil || !strings.Contains(unkErr.Error(), "s999999") {
		t.Fatalf("expected unknown snapshot error, got (%+v, %v)", unkRes, unkErr)
	}
	if unkRes.Snapshot.ID == "" {
		t.Fatal("expected fresh snapshot on unknown snapshot error")
	}
}

func TestActHooksOnStepAndInterrupt(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<!doctype html>
<html><body>
  <button id="b1" type="button">First</button>
  <button id="b2" type="button">Second</button>
  <script>
    window.hits = [];
    document.getElementById('b1').onclick = () => window.hits.push('b1');
    document.getElementById('b2').onclick = () => window.hits.push('b2');
  </script>
</body></html>`))
	}))
	defer srv.Close()

	eng := newManagedTestEngine(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	tab, err := eng.OpenTab(ctx, srv.URL)
	if err != nil {
		t.Fatalf("OpenTab: %v", err)
	}
	snap, err := eng.Snapshot(ctx, SnapshotOptions{TabID: tab.ID})
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	b1 := findRefByRoleAndName(t, snap.Elements, "button", "First")
	b2 := findRefByRoleAndName(t, snap.Elements, "button", "Second")

	var checks int
	var stepIndices []int
	var stepBounds []*cua.Rect
	res, err := eng.Act(ctx, tab.ID, snap.ID, []Action{
		{Kind: ActClick, Ref: b1},
		{Kind: ActClick, Ref: b2},
	}, false, Hooks{
		ShouldInterrupt: func() (string, bool) {
			checks++
			if checks == 2 {
				return "manual takeover", true
			}
			return "", false
		},
		OnStep: func(index int, _ Action, bounds *cua.Rect) {
			stepIndices = append(stepIndices, index)
			stepBounds = append(stepBounds, bounds)
		},
	})
	if err != nil {
		t.Fatalf("Act interrupted unexpectedly returned error: %v", err)
	}
	if !res.Interrupted || res.InterruptReason != "manual takeover" {
		t.Fatalf("expected Interrupted=true reason='manual takeover', got %+v", res)
	}
	if res.Completed != 1 {
		t.Fatalf("Completed = %d, want 1", res.Completed)
	}
	if len(stepIndices) != 1 || stepIndices[0] != 0 {
		t.Fatalf("OnStep indices = %v, want [0]", stepIndices)
	}
	if stepBounds[0] == nil || stepBounds[0].W <= 0 || stepBounds[0].H <= 0 {
		t.Fatalf("expected non-nil positive Bounds in OnStep, got %+v", stepBounds[0])
	}
	if res.Snapshot.ID == "" || res.Snapshot.ID == snap.ID {
		t.Fatalf("expected fresh snapshot on interrupt, got %q", res.Snapshot.ID)
	}

	// Verify browser and tab remain usable even after a short-lived caller context expires.
	shortCtx, shortCancel := context.WithTimeout(context.Background(), 1*time.Nanosecond)
	defer shortCancel()
	_, _ = eng.Snapshot(shortCtx, SnapshotOptions{TabID: tab.ID})

	verifyRes, err := eng.Act(ctx, tab.ID, res.Snapshot.ID, []Action{
		{Kind: ActEvalJS, Text: `window.hits.join(',')`},
	}, false, Hooks{})
	if err != nil {
		t.Fatalf("follow-up Act after short callerCtx failed: %v", err)
	}
	if verifyRes.EvalOutput != "b1" {
		t.Fatalf("hits = %q, want %q", verifyRes.EvalOutput, "b1")
	}
}

func TestMultiTabLifecycle(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = fmt.Fprintf(w, `<!doctype html><html><head><title>Tab %s</title></head><body><h1>%s</h1></body></html>`, r.URL.Path, r.URL.Path)
	}))
	defer srv.Close()

	eng := newManagedTestEngine(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	t1, err := eng.OpenTab(ctx, srv.URL+"/one")
	if err != nil {
		t.Fatalf("OpenTab 1: %v", err)
	}
	t2, err := eng.OpenTab(ctx, srv.URL+"/two")
	if err != nil {
		t.Fatalf("OpenTab 2: %v", err)
	}

	tabs, err := eng.Tabs(ctx)
	if err != nil {
		t.Fatalf("Tabs: %v", err)
	}
	if len(tabs) < 2 {
		t.Fatalf("expected at least 2 tabs, got %d (%+v)", len(tabs), tabs)
	}

	if err := eng.ActivateTab(ctx, t1.ID); err != nil {
		t.Fatalf("ActivateTab: %v", err)
	}
	tabs, err = eng.Tabs(ctx)
	if err != nil {
		t.Fatalf("Tabs after activate: %v", err)
	}
	var foundT1Active bool
	for _, tab := range tabs {
		if tab.ID == t1.ID && tab.Active {
			foundT1Active = true
		}
	}
	if !foundT1Active {
		t.Fatalf("expected tab %s to be Active in %+v", t1.ID, tabs)
	}

	// Empty TabID in Snapshot should target the newly activated t1.
	snap, err := eng.Snapshot(ctx, SnapshotOptions{})
	if err != nil {
		t.Fatalf("Snapshot active tab: %v", err)
	}
	if snap.Title != "Tab /one" {
		t.Fatalf("active tab Snapshot Title = %q, want %q", snap.Title, "Tab /one")
	}

	if err := eng.CloseTab(ctx, t2.ID); err != nil {
		t.Fatalf("CloseTab: %v", err)
	}
	tabs, err = eng.Tabs(ctx)
	if err != nil {
		t.Fatalf("Tabs after close: %v", err)
	}
	for _, tab := range tabs {
		if tab.ID == t2.ID {
			t.Fatalf("closed tab %s still present in %+v", t2.ID, tabs)
		}
	}
}

func TestCloseUnblocksBlockedStartupIO(t *testing.T) {
	reqArrived := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-reqArrived:
		default:
			close(reqArrived)
		}
		<-r.Context().Done()
	}))
	defer srv.Close()

	eng := New(Config{
		Mode:        ModeAttach,
		CDPEndpoint: srv.URL,
	})

	tabsErrCh := make(chan error, 1)
	go func() {
		_, err := eng.Tabs(context.Background())
		tabsErrCh <- err
	}()

	select {
	case <-reqArrived:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for /json/version request")
	}

	closeDone := make(chan error, 1)
	go func() {
		closeDone <- eng.Close()
	}()

	select {
	case err := <-closeDone:
		if err != nil {
			t.Fatalf("Close: %v", err)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("Close() blocked during stuck startup I/O")
	}

	select {
	case err := <-tabsErrCh:
		if err == nil {
			t.Fatal("expected Tabs() to unblock with error after Close()")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Tabs() did not unblock after Close()")
	}
}

func TestEngineRecoversAfterBrowserExit(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<!doctype html><html><head><title>Recovered</title></head><body><button type="button">OK</button></body></html>`))
	}))
	defer srv.Close()

	eng := newManagedTestEngine(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if _, err := eng.OpenTab(ctx, srv.URL); err != nil {
		t.Fatalf("initial OpenTab: %v", err)
	}

	// Simulate unexpected browser exit by canceling the active browserCtx.
	eng.mu.Lock()
	bc := eng.browserCancel
	eng.mu.Unlock()
	if bc == nil {
		t.Fatal("expected non-nil browserCancel")
	}
	bc()

	tab2, err := eng.OpenTab(ctx, srv.URL)
	if err != nil {
		t.Fatalf("OpenTab after browser exit failed: %v", err)
	}
	if tab2.Title != "Recovered" {
		t.Fatalf("Title = %q, want %q", tab2.Title, "Recovered")
	}
}

func TestConcurrentRecoveryAndOperations(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<!doctype html><html><head><title>Concurrent</title></head><body><button type="button">Ping</button></body></html>`))
	}))
	defer srv.Close()

	eng := newManagedTestEngine(t)
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	if _, err := eng.OpenTab(ctx, srv.URL); err != nil {
		t.Fatalf("seed OpenTab: %v", err)
	}

	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 8 {
				_, _ = eng.Tabs(ctx)
				_, _ = eng.Snapshot(ctx, SnapshotOptions{})
			}
		}()
	}

	wg.Add(1)
	go func() {
		defer wg.Done()
		for range 4 {
			_, _ = eng.OpenTab(ctx, srv.URL)
		}
	}()

	wg.Add(1)
	go func() {
		defer wg.Done()
		for range 3 {
			time.Sleep(150 * time.Millisecond)
			eng.mu.Lock()
			bc := eng.browserCancel
			eng.mu.Unlock()
			if bc != nil {
				bc()
			}
		}
	}()

	wg.Wait()

	tab, err := eng.OpenTab(ctx, srv.URL)
	if err != nil {
		t.Fatalf("final OpenTab failed: %v", err)
	}
	if tab.Title != "Concurrent" {
		t.Fatalf("final tab Title = %q, want %q", tab.Title, "Concurrent")
	}
	snap, err := eng.Snapshot(ctx, SnapshotOptions{TabID: tab.ID})
	if err != nil {
		t.Fatalf("final Snapshot failed: %v", err)
	}
	findRefByRoleAndName(t, snap.Elements, "button", "Ping")
}
