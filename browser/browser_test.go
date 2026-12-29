package browser

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/duq-ecosystem/cua"
)

func findChromeBinary(t *testing.T) string {
	t.Helper()
	for _, candidate := range []string{"/usr/bin/google-chrome", "google-chrome", "chromium", "chromium-browser"} {
		if path, err := exec.LookPath(candidate); err == nil {
			return path
		}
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
    window.__log = {
      filled: '',
      typed: '',
      pressedEnter: false,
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
    document.getElementById('type-input').addEventListener('input', e => { window.__log.typed = e.target.value; });
    document.getElementById('type-input').addEventListener('keydown', e => { if (e.key === 'Enter') window.__log.pressedEnter = true; });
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
	typeRef := findRefByRoleAndName(t, snap.Elements, "textbox", "Type Input")
	selectRef := findRefByRoleAndName(t, snap.Elements, "combobox", "Color Select")
	clickRef := findRefByRoleAndName(t, snap.Elements, "button", "Click Target")
	dblRef := findRefByRoleAndName(t, snap.Elements, "button", "Double Target")
	rclickRef := findRefByRoleAndName(t, snap.Elements, "button", "Right Target")
	hoverRef := findRefByRoleAndName(t, snap.Elements, "button", "Hover Target")
	dragEl := findElementByRoleAndName(t, snap.Elements, "button", "Drag Box")
	asyncRef := findRefByRoleAndName(t, snap.Elements, "button", "Spawn Delayed")

	res, err := eng.Act(ctx, tab.ID, snap.ID, []cua.Action{
		{Kind: cua.ActFill, Ref: fillRef, Text: "filled-value"},
		{Kind: cua.ActType, Ref: typeRef, Text: "typed"},
		{Kind: cua.ActPress, Ref: typeRef, Key: "Enter"},
		{Kind: cua.ActSelect, Ref: selectRef, Text: "Green"},
		{Kind: cua.ActClick, Ref: "@" + clickRef},
		{Kind: cua.ActDoubleClick, Ref: dblRef},
		{Kind: cua.ActRightClick, Ref: rclickRef},
		{Kind: cua.ActHover, Ref: hoverRef},
		{Kind: cua.ActDrag, Ref: dragEl.Ref, ToX: dragEl.Bounds.X + dragEl.Bounds.W/2 + 120, ToY: dragEl.Bounds.Y + dragEl.Bounds.H/2},
		{Kind: cua.ActClick, Ref: asyncRef},
		{Kind: cua.ActWaitSettle, TimeoutMs: 1000},
		{Kind: cua.ActScroll, DeltaY: 300},
		{Kind: cua.ActEvalJS, Text: `JSON.stringify({log: window.__log, settled: !!document.getElementById('settled-node'), scrollY: window.scrollY})`},
	}, false, cua.Hooks{})
	if err != nil {
		t.Fatalf("Act batch 1 failed: %v", err)
	}
	if res.Completed != 13 {
		t.Fatalf("Completed = %d, want 13", res.Completed)
	}
	for _, want := range []string{
		`"filled":"filled-value"`,
		`"typed":"typed"`,
		`"pressedEnter":true`,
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
	navRes, err := eng.Act(ctx, tab.ID, res.Snapshot.ID, []cua.Action{
		{Kind: cua.ActNavigate, Text: srv.URL + "/next"},
		{Kind: cua.ActWaitSettle, TimeoutMs: 1000},
	}, false, cua.Hooks{})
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
  <div id="container">
    <button id="old" type="button">Old Action</button>
  </div>
  <script>
    document.getElementById('replace').addEventListener('click', function() {
      document.getElementById('container').innerHTML = '<button id="fresh" type="button">Fresh Action</button>';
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

	res, err := eng.Act(ctx, tab.ID, snap.ID, []cua.Action{
		{Kind: cua.ActClick, Ref: refReplace},
		{Kind: cua.ActClick, Ref: refOld},
	}, false, cua.Hooks{})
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

	// Also verify unknown snapshotID fails cleanly with a fresh snapshot.
	unkRes, unkErr := eng.Act(ctx, tab.ID, "s999999", []cua.Action{
		{Kind: cua.ActClick, Ref: "e1"},
	}, false, cua.Hooks{})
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
	res, err := eng.Act(ctx, tab.ID, snap.ID, []cua.Action{
		{Kind: cua.ActClick, Ref: b1},
		{Kind: cua.ActClick, Ref: b2},
	}, false, cua.Hooks{
		ShouldInterrupt: func() (string, bool) {
			checks++
			if checks == 2 {
				return "manual takeover", true
			}
			return "", false
		},
		OnStep: func(index int, _ cua.Action, bounds *cua.Rect) {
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

	verifyRes, err := eng.Act(ctx, tab.ID, res.Snapshot.ID, []cua.Action{
		{Kind: cua.ActEvalJS, Text: `window.hits.join(',')`},
	}, false, cua.Hooks{})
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
