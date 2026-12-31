package browser

import (
	"bytes"
	"context"
	"fmt"
	"image/jpeg"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chromedp/chromedp"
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
		{spec: "+", wantKey: "+", wantMods: kb.ModifierNone},
		{spec: "Ctrl++", wantKey: "+", wantMods: kb.ModifierCtrl},
		{spec: "Ctrl+plus", wantKey: "+", wantMods: kb.ModifierCtrl},
		{spec: "Control+comma", wantKey: ",", wantMods: kb.ModifierCtrl},
		{spec: "Ctrl+Shift+period", wantKey: ".", wantMods: kb.ModifierCtrl | kb.ModifierShift},
		{spec: "Ctrl+dot", wantKey: ".", wantMods: kb.ModifierCtrl},
		{spec: "Alt+slash", wantKey: "/", wantMods: kb.ModifierAlt},
		{spec: "Option+backslash", wantKey: "\\", wantMods: kb.ModifierAlt},
		{spec: "Ctrl+semicolon", wantKey: ";", wantMods: kb.ModifierCtrl},
		{spec: "Ctrl+colon", wantKey: ":", wantMods: kb.ModifierCtrl},
		{spec: "Ctrl+apostrophe", wantKey: "'", wantMods: kb.ModifierCtrl},
		{spec: "Ctrl+quote", wantKey: "'", wantMods: kb.ModifierCtrl},
		{spec: "Ctrl+quotedbl", wantKey: "\"", wantMods: kb.ModifierCtrl},
		{spec: "Super+bracketleft", wantKey: "[", wantMods: kb.ModifierMeta},
		{spec: "Command+bracketright", wantKey: "]", wantMods: kb.ModifierMeta},
		{spec: "Ctrl+braceleft", wantKey: "{", wantMods: kb.ModifierCtrl},
		{spec: "Ctrl+braceright", wantKey: "}", wantMods: kb.ModifierCtrl},
		{spec: "Ctrl+minus", wantKey: "-", wantMods: kb.ModifierCtrl},
		{spec: "Ctrl+subtract", wantKey: "-", wantMods: kb.ModifierCtrl},
		{spec: "Ctrl+underscore", wantKey: "_", wantMods: kb.ModifierCtrl},
		{spec: "Ctrl+equal", wantKey: "=", wantMods: kb.ModifierCtrl},
		{spec: "Ctrl+equals", wantKey: "=", wantMods: kb.ModifierCtrl},
		{spec: "Ctrl+grave", wantKey: "`", wantMods: kb.ModifierCtrl},
		{spec: "Ctrl+backquote", wantKey: "`", wantMods: kb.ModifierCtrl},
		{spec: "Ctrl+asciitilde", wantKey: "~", wantMods: kb.ModifierCtrl},
		{spec: "Ctrl+tilde", wantKey: "~", wantMods: kb.ModifierCtrl},
		{spec: " ", wantKey: " ", wantMods: kb.ModifierNone},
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

	for _, bad := range []string{"", "Ctrl+", "Ctrl+Shift+", "+a", "BogusMod+a", "Ctrl+UnknownKey"} {
		if _, _, err := parseKeyChord(bad); err == nil {
			t.Fatalf("expected parseKeyChord(%q) error", bad)
		}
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
		ActWait,
		ActWaitSettle,
	}
	if len(validKinds) != 14 {
		t.Fatalf("expected 14 browser ActionKind values, got %d", len(validKinds))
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
    <div style="display:flex;gap:80px;align-items:center">
      <div id="drag-handle" role="button" tabindex="0" style="width:80px;height:36px;background:#3b82f6;color:#fff;display:flex;align-items:center;justify-content:center">Drag Box</div>
      <div id="drop-zone" role="button" tabindex="0" aria-label="Drop Zone" style="width:80px;height:36px;border:1px dashed #666;display:flex;align-items:center;justify-content:center">Drop Zone</div>
    </div>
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
	dropRef := findRefByRoleAndName(t, snap.Elements, "button", "Drop Zone")
	asyncRef := findRefByRoleAndName(t, snap.Elements, "button", "Spawn Delayed")

	// Verify ActDrag with invalid ToRef fails cleanly and returns a refreshed snapshot.
	if _, err := eng.Act(ctx, tab.ID, snap.ID, []Action{
		{Kind: ActDrag, Ref: dragEl.Ref, ToRef: "@e9999"},
	}, false, Hooks{}); err == nil {
		t.Fatal("expected ActDrag with unknown ToRef to return an error")
	}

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
		{Kind: ActDrag, Ref: dragEl.Ref, ToRef: dropRef},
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

func TestManagedBootstrapTabReuseAndLastTabShutdown(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = fmt.Fprintf(w, `<!doctype html><html><head><title>Page %s</title></head><body><button type="button">Action %s</button></body></html>`, r.URL.Path, r.URL.Path)
	}))
	defer srv.Close()

	eng := newManagedTestEngine(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// (a) First OpenTab reuses the managed bootstrap target so zero stray about:blank tab exists.
	tab1, err := eng.OpenTab(ctx, srv.URL+"/first")
	if err != nil {
		t.Fatalf("first OpenTab: %v", err)
	}
	tabs, err := eng.Tabs(ctx)
	if err != nil {
		t.Fatalf("Tabs after first OpenTab: %v", err)
	}
	if len(tabs) != 1 {
		t.Fatalf("len(Tabs()) = %d, want 1 (tabs=%+v)", len(tabs), tabs)
	}
	if tabs[0].ID != tab1.ID || tabs[0].Title != "Page /first" || !tabs[0].Active {
		t.Fatalf("unexpected single tab state: %+v (want ID=%s Title='Page /first')", tabs[0], tab1.ID)
	}

	eng.mu.Lock()
	firstBrowserCtx := eng.browserCtx
	eng.mu.Unlock()
	if firstBrowserCtx == nil {
		t.Fatal("expected non-nil browserCtx while tab1 is open")
	}
	firstCDP := chromedp.FromContext(firstBrowserCtx)
	if firstCDP == nil || firstCDP.Browser == nil {
		t.Fatal("expected active chromedp Browser on firstBrowserCtx")
	}
	if proc := firstCDP.Browser.Process(); proc != nil {
		if cmdline, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", proc.Pid)); err == nil && len(cmdline) > 0 {
			if !strings.Contains(string(cmdline), "--force-renderer-accessibility") {
				t.Fatalf("expected --force-renderer-accessibility in managed Chromium cmdline, got %q", string(cmdline))
			}
		}
	}

	// (b) Closing the last tab shuts down managed Chromium cleanly without marking Engine closed.
	if err := eng.CloseTab(ctx, tab1.ID); err != nil {
		t.Fatalf("CloseTab(tab1): %v", err)
	}

	select {
	case <-firstCDP.Browser.LostConnection:
	case <-time.After(3 * time.Second):
		t.Fatal("managed Chromium connection remained alive after closing the last tab")
	}

	eng.mu.Lock()
	stillStarted := eng.started
	isClosed := eng.closed
	curBrowserCtx := eng.browserCtx
	eng.mu.Unlock()
	if stillStarted || curBrowserCtx != nil {
		t.Fatalf("expected managed session reset (started=%v browserCtx=%v)", stillStarted, curBrowserCtx)
	}
	if isClosed {
		t.Fatal("expected Engine.closed to remain false after last CloseTab")
	}

	// Subsequent OpenTab seamlessly launches a fresh managed browser with len(Tabs()) == 1.
	tab2, err := eng.OpenTab(ctx, srv.URL+"/second")
	if err != nil {
		t.Fatalf("OpenTab after managed shutdown: %v", err)
	}
	tabs2, err := eng.Tabs(ctx)
	if err != nil {
		t.Fatalf("Tabs after restart: %v", err)
	}
	if len(tabs2) != 1 {
		t.Fatalf("len(Tabs()) after restart = %d, want 1 (tabs=%+v)", len(tabs2), tabs2)
	}
	if tabs2[0].ID != tab2.ID || tabs2[0].Title != "Page /second" {
		t.Fatalf("unexpected restarted tab: %+v", tabs2[0])
	}
	snap2, err := eng.Snapshot(ctx, SnapshotOptions{TabID: tab2.ID})
	if err != nil {
		t.Fatalf("Snapshot on restarted tab: %v", err)
	}
	findRefByRoleAndName(t, snap2.Elements, "button", "Action /second")

	// Close again, then verify resolveTab attaching to bootstrap target clears bootstrapTargetID
	// so a subsequent OpenTab creates a genuinely new tab.
	if err := eng.CloseTab(ctx, tab2.ID); err != nil {
		t.Fatalf("CloseTab(tab2): %v", err)
	}
	if _, err := eng.Snapshot(ctx, SnapshotOptions{}); err != nil {
		t.Fatalf("Snapshot on fresh bootstrap tab: %v", err)
	}
	if _, err := eng.OpenTab(ctx, srv.URL+"/third"); err != nil {
		t.Fatalf("OpenTab after bootstrap Snapshot: %v", err)
	}
	tabs3, err := eng.Tabs(ctx)
	if err != nil {
		t.Fatalf("Tabs after bootstrap Snapshot + OpenTab: %v", err)
	}
	if len(tabs3) != 2 {
		t.Fatalf("len(Tabs()) = %d, want 2 when bootstrap tab was already claimed by Snapshot (tabs=%+v)", len(tabs3), tabs3)
	}
}

func TestActWaitSettleInterruptsPromptlyAndPostFinalStepInterrupt(t *testing.T) {
	releaseSlow := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/slow" {
			select {
			case <-releaseSlow:
			case <-r.Context().Done():
			}
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<!doctype html>
<html>
<head><title>Interruptible Settle</title></head>
<body>
  <button id="btn" type="button">Action</button>
  <button id="after" type="button">After Settle</button>
  <div id="ticker" role="status">0</div>
  <script>
    window.__clicks = [];
    document.getElementById('btn').addEventListener('click', function() {
      window.__clicks.push('btn');
    });
    document.getElementById('after').addEventListener('click', function() {
      window.__clicks.push('after');
    });
    var n = 0;
    setInterval(function() {
      n++;
      document.getElementById('ticker').textContent = String(n);
    }, 15);
    fetch('/slow').catch(function() {});
  </script>
</body>
</html>`))
	}))
	defer srv.Close()
	defer close(releaseSlow)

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

	afterRef := findRefByRoleAndName(t, snap.Elements, "button", "After Settle")

	// (1) ShouldInterrupt triggers on the first 50ms poll inside a 4000ms ActWaitSettle
	// and interrupts the batch well within <150ms.
	var pollCalls atomic.Int32
	start := time.Now()
	res, err := eng.Act(ctx, tab.ID, snap.ID, []Action{
		{Kind: ActWaitSettle, TimeoutMs: 4000},
		{Kind: ActClick, Ref: afterRef},
	}, false, Hooks{
		ShouldInterrupt: func() (string, bool) {
			if pollCalls.Add(1) >= 2 {
				return "takeover during wait_settle", true
			}
			return "", false
		},
	})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("Act(wait_settle interrupt) returned unexpected error: %v", err)
	}
	if !res.Interrupted || res.InterruptReason != "takeover during wait_settle" {
		t.Fatalf("expected Interrupted=true reason='takeover during wait_settle', got %+v", res)
	}
	if res.Completed != 0 {
		t.Fatalf("Completed = %d, want 0", res.Completed)
	}
	if elapsed >= 150*time.Millisecond {
		t.Fatalf("ActWaitSettle interrupt took %v, want < 150ms", elapsed)
	}
	if res.Snapshot.ID == "" {
		t.Fatal("expected refreshed snapshot after interrupted wait_settle")
	}

	// (2) Interrupt occurring during the final step is caught by the post-final-step check.
	btnRef := findRefByRoleAndName(t, res.Snapshot.Elements, "button", "Action")
	var takeoverDuringFinal atomic.Bool
	finalRes, err := eng.Act(ctx, tab.ID, res.Snapshot.ID, []Action{
		{Kind: ActClick, Ref: btnRef},
	}, false, Hooks{
		OnStep: func(index int, _ Action, _ *cua.Rect) {
			if index == 0 {
				takeoverDuringFinal.Store(true)
			}
		},
		ShouldInterrupt: func() (string, bool) {
			if takeoverDuringFinal.Load() {
				return "takeover during final step", true
			}
			return "", false
		},
	})
	if err != nil {
		t.Fatalf("Act(post-final-step interrupt) returned error: %v", err)
	}
	if !finalRes.Interrupted || finalRes.InterruptReason != "takeover during final step" {
		t.Fatalf("expected post-final-step interrupt to be reported, got %+v", finalRes)
	}
	if finalRes.Completed != 1 {
		t.Fatalf("Completed = %d, want 1", finalRes.Completed)
	}

	verifyRes, err := eng.Act(ctx, tab.ID, finalRes.Snapshot.ID, []Action{
		{Kind: ActEvalJS, Text: `window.__clicks.join(',')`},
	}, false, Hooks{})
	if err != nil {
		t.Fatalf("verify clicks Act: %v", err)
	}
	if verifyRes.EvalOutput != "btn" {
		t.Fatalf("clicks = %q, want %q", verifyRes.EvalOutput, "btn")
	}

	// (3) ActWait ("wait") also polls ShouldInterrupt every 50ms and aborts mid-wait < 150ms.
	var waitPolls atomic.Int32
	waitStart := time.Now()
	waitRes, err := eng.Act(ctx, tab.ID, verifyRes.Snapshot.ID, []Action{
		{Kind: ActWait, TimeoutMs: 4000},
	}, false, Hooks{
		ShouldInterrupt: func() (string, bool) {
			if waitPolls.Add(1) >= 2 {
				return "takeover during wait", true
			}
			return "", false
		},
	})
	waitElapsed := time.Since(waitStart)
	if err != nil {
		t.Fatalf("Act(wait interrupt) error: %v", err)
	}
	if !waitRes.Interrupted || waitRes.InterruptReason != "takeover during wait" || waitRes.Completed != 0 {
		t.Fatalf("Act(wait interrupt) = %+v", waitRes)
	}
	if waitElapsed >= 150*time.Millisecond {
		t.Fatalf("ActWait interrupt took %v, want < 150ms", waitElapsed)
	}
}

func TestManagedTabsDoesNotAutoLaunchBeforeOpenOrAfterLastClose(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<!doctype html><html><head><title>Idle Check</title></head><body><h1>Hello</h1></body></html>`))
	}))
	defer srv.Close()

	eng := newManagedTestEngine(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	tabs, err := eng.Tabs(ctx)
	if err != nil {
		t.Fatalf("initial Tabs() error: %v", err)
	}
	if len(tabs) != 0 {
		t.Fatalf("initial Tabs() = %+v, want empty slice", tabs)
	}
	eng.mu.Lock()
	startedBefore := eng.started
	eng.mu.Unlock()
	if startedBefore {
		t.Fatal("Tabs() before OpenTab must not spawn managed Chromium")
	}
	if err := eng.CloseTab(ctx, "nonexistent"); err == nil {
		t.Fatal("expected CloseTab on idle engine to fail without starting Chromium")
	}
	if err := eng.ActivateTab(ctx, "nonexistent"); err == nil {
		t.Fatal("expected ActivateTab on idle engine to fail without starting Chromium")
	}

	tab, err := eng.OpenTab(ctx, srv.URL)
	if err != nil {
		t.Fatalf("OpenTab: %v", err)
	}
	tabs, err = eng.Tabs(ctx)
	if err != nil || len(tabs) != 1 || tabs[0].ID != tab.ID {
		t.Fatalf("Tabs() after OpenTab = (%+v, %v), want 1 tab %q", tabs, err, tab.ID)
	}

	// Simulate CloseTab immediately followed by Tabs() (exact caller sequence after closing last tab).
	if err := eng.CloseTab(ctx, tab.ID); err != nil {
		t.Fatalf("CloseTab(last): %v", err)
	}
	tabsAfterClose, err := eng.Tabs(ctx)
	if err != nil {
		t.Fatalf("Tabs() after CloseTab(last): %v", err)
	}
	if len(tabsAfterClose) != 0 {
		t.Fatalf("Tabs() after CloseTab(last) = %+v, want empty", tabsAfterClose)
	}
	eng.mu.Lock()
	startedAfterClose := eng.started
	eng.mu.Unlock()
	if startedAfterClose {
		t.Fatal("Tabs() after closing last tab must not respawn managed Chromium")
	}

	if shouldDisableChromiumSandbox(false, 1000) {
		t.Fatal("expected visible desktop session for non-root user to keep Chromium OS sandbox enabled")
	}
	if !shouldDisableChromiumSandbox(true, 1000) || !shouldDisableChromiumSandbox(false, 0) {
		t.Fatal("expected headless or root (euid=0) sessions to pass --no-sandbox")
	}
}

func TestActSPAComboboxContentEditableAndControlledSelect(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<!doctype html>
<html>
<head><title>SPA Controls Hardening</title></head>
<body style="margin:0;padding:16px;font-family:sans-serif">
  <div style="display:flex;flex-direction:column;gap:12px;max-width:520px">
    <!-- (a) ARIA combobox wrapper without tabindex wrapping non-text input + controlled text input -->
    <div id="query-combo" role="combobox" aria-expanded="false" aria-haspopup="listbox" aria-label="Search Issues"
         style="display:flex;align-items:center;border:1px solid #888;padding:4px;min-height:28px">
      <span aria-hidden="true" id="tokens-preview">is:issue </span>
      <input type="button" value="clear" aria-hidden="true" />
      <input id="inner-query-input" type="text" value="is:issue " style="flex:1;border:0" />
    </div>

    <!-- Open ShadowRoot combobox wrapper -->
    <x-shadow-combo id="shadow-combo" role="combobox" aria-expanded="false" aria-label="Shadow Query"
                    style="display:block;border:1px solid #888;padding:4px;min-height:28px"></x-shadow-combo>

    <!-- Non-editable interactive chip to verify ActFill rejects non-editable elements -->
    <div id="non-editable-chip" role="button" tabindex="0" aria-label="Static Filter Chip"
         style="display:inline-block;padding:4px 8px;border:1px solid #444">is:public</div>

    <!-- (b1) Rich contenteditable listening strictly to InputEvent.inputType -->
    <div id="ce-strict" contenteditable="true" role="textbox" aria-label="Strict Rich Editor"
         style="min-height:32px;border:1px solid #888;padding:4px"><span class="seed">initial draft</span></div>

    <!-- (b2) Lexical/Slate-style contenteditable intercepting beforeinput with preventDefault -->
    <div id="ce-lexical" contenteditable="true" role="textbox" aria-label="Lexical Rich Editor"
         style="min-height:32px;border:1px solid #888;padding:4px"><p id="lex-fiber" data-fiber="1"><span data-lexical-text="true">seed text</span></p></div>

    <!-- (c1) React-style _valueTracker controlled <select> -->
    <select id="controlled-select" aria-label="Priority Level">
      <option value="p3" selected>Priority Low</option>
      <option value="p2">Priority Medium</option>
      <option value="p1">Priority High</option>
    </select>

    <!-- (c2) Wrapper element around a single controlled <select> -->
    <div id="wrapped-select-box" role="group" tabindex="0" aria-label="Wrapped Assignee Select"
         style="padding:4px;border:1px solid #888">
      <select id="inner-controlled-select" aria-label="Assignee Inner">
        <option value="none" selected>Unassigned</option>
        <option value="alice">Alice</option>
        <option value="bob">Bob</option>
      </select>
    </div>
  </div>

  <script>
    function attachReactValueTracker(el, proto, initialVal, onStateChange) {
      var desc = Object.getOwnPropertyDescriptor(proto, 'value');
      var tracked = String(initialVal);
      Object.defineProperty(el, 'value', {
        configurable: true,
        get: function() { return desc.get.call(this); },
        set: function(v) {
          tracked = String(v);
          desc.set.call(this, v);
        }
      });
      var handler = function(ev) {
        var cur = String(desc.get.call(el));
        if (cur === tracked) {
          return;
        }
        tracked = cur;
        onStateChange(cur, ev);
      };
      el.addEventListener('input', handler);
      el.addEventListener('change', handler);
    }

    window.__spa = {
      comboState: 'is:issue ',
      comboLastInputType: '',
      comboLastData: null,
      comboIsInputEvent: false,
      comboChanges: 0,
      comboSubmissions: [],
      shadowState: '',
      shadowSubmissions: [],
      ceStrictState: 'initial draft',
      ceStrictBeforeInputs: [],
      ceStrictChanges: 0,
      lexicalState: 'seed text',
      lexicalFiberIntact: true,
      priorityState: 'p3',
      assigneeState: 'none'
    };

    var innerInp = document.getElementById('inner-query-input');
    attachReactValueTracker(innerInp, HTMLInputElement.prototype, innerInp.value, function(nextVal, ev) {
      window.__spa.comboState = nextVal;
      if (ev.type === 'input') {
        window.__spa.comboIsInputEvent = (ev instanceof InputEvent);
        window.__spa.comboLastInputType = ev.inputType || '';
        window.__spa.comboLastData = ev.data;
      }
      document.getElementById('tokens-preview').textContent = nextVal;
    });
    innerInp.addEventListener('change', function() { window.__spa.comboChanges++; });
    innerInp.addEventListener('keydown', function(e) {
      if (e.key === 'Enter') {
        window.__spa.comboSubmissions.push(window.__spa.comboState);
      }
    });

    customElements.define('x-shadow-combo', class extends HTMLElement {
      connectedCallback() {
        var root = this.attachShadow({ mode: 'open' });
        var inp = document.createElement('input');
        inp.type = 'search';
        inp.style.width = '100%';
        inp.addEventListener('input', function(e) {
          if (e instanceof InputEvent) {
            window.__spa.shadowState = inp.value;
          }
        });
        inp.addEventListener('keydown', function(e) {
          if (e.key === 'Enter') {
            window.__spa.shadowSubmissions.push(window.__spa.shadowState);
          }
        });
        root.appendChild(inp);
      }
    });

    // Strict contenteditable: ONLY updates state when real InputEvent fires with expected inputType.
    var ceStrict = document.getElementById('ce-strict');
    ceStrict.addEventListener('beforeinput', function(e) {
      window.__spa.ceStrictBeforeInputs.push(e.inputType + ':' + String(e.data));
    });
    ceStrict.addEventListener('input', function(e) {
      if (!(e instanceof InputEvent)) return;
      if (e.inputType === 'insertText' || e.inputType.indexOf('delete') === 0) {
        window.__spa.ceStrictState = ceStrict.textContent;
      }
    });
    ceStrict.addEventListener('change', function() { window.__spa.ceStrictChanges++; });

    // Lexical-style contenteditable: cancels beforeinput and reconciles its own fiber DOM.
    var ceLex = document.getElementById('ce-lexical');
    var lexFiber = document.getElementById('lex-fiber');
    ceLex.addEventListener('beforeinput', function(e) {
      e.preventDefault();
      var sel = window.getSelection();
      var fullSelected = sel && sel.rangeCount > 0 && sel.toString() === window.__spa.lexicalState;
      if (e.inputType === 'insertText') {
        window.__spa.lexicalState = fullSelected ? (e.data || '') : (window.__spa.lexicalState + (e.data || ''));
      } else if (e.inputType && e.inputType.indexOf('delete') === 0) {
        window.__spa.lexicalState = fullSelected ? '' : window.__spa.lexicalState.slice(0, -1);
      }
      var span = lexFiber.querySelector('[data-lexical-text="true"]');
      if (span) {
        span.textContent = window.__spa.lexicalState;
      }
      window.__spa.lexicalFiberIntact = (lexFiber.parentNode === ceLex && !!span);
    });

    // Controlled <select> elements with React _valueTracker.
    var prioSel = document.getElementById('controlled-select');
    attachReactValueTracker(prioSel, HTMLSelectElement.prototype, 'p3', function(nextVal) {
      window.__spa.priorityState = nextVal;
    });

    var assigneeSel = document.getElementById('inner-controlled-select');
    attachReactValueTracker(assigneeSel, HTMLSelectElement.prototype, 'none', function(nextVal) {
      window.__spa.assigneeState = nextVal;
    });
  </script>
</body>
</html>`))
	}))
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

	comboRef := findRefByRoleAndName(t, snap.Elements, "combobox", "Search Issues")
	shadowComboRef := findRefByRoleAndName(t, snap.Elements, "combobox", "Shadow Query")
	chipRef := findRefByRoleAndName(t, snap.Elements, "button", "Static Filter Chip")
	ceStrictRef := findRefByRoleAndName(t, snap.Elements, "textbox", "Strict Rich Editor")
	ceLexRef := findRefByRoleAndName(t, snap.Elements, "textbox", "Lexical Rich Editor")
	prioSelectRef := findRefByRoleAndName(t, snap.Elements, "combobox", "Priority Level")
	wrappedSelectRef := findRefByRoleAndName(t, snap.Elements, "group", "Wrapped Assignee Select")

	// 1. Verify ActFill on a non-editable element fails loudly instead of silently setting div.value.
	if _, err := eng.Act(ctx, tab.ID, snap.ID, []Action{
		{Kind: ActFill, Ref: chipRef, Text: "invalid"},
	}, false, Hooks{}); err == nil || !strings.Contains(err.Error(), "not editable") {
		t.Fatalf("expected non-editable target error on chipRef, got %v", err)
	}

	// 2. Test ARIA combobox wrapper with ActFill + ActPress("Enter"), open ShadowRoot combobox,
	// strict contenteditable (fill, replace, clear), Lexical beforeinput editor (fill, replace, clear),
	// and React _valueTracker controlled <select> (direct + wrapper).
	res1, err := eng.Act(ctx, tab.ID, snap.ID, []Action{
		{Kind: ActFill, Ref: comboRef, Text: "is:issue label:bug"},
		{Kind: ActPress, Ref: comboRef, Key: "Enter"},
		{Kind: ActFill, Ref: shadowComboRef, Text: "shadow:ok"},
		{Kind: ActPress, Ref: shadowComboRef, Key: "Enter"},
		{Kind: ActFill, Ref: ceStrictRef, Text: "first draft"},
		{Kind: ActFill, Ref: ceStrictRef, Text: "replaced clean"},
		{Kind: ActFill, Ref: ceLexRef, Text: "lexical updated"},
		{Kind: ActSelect, Ref: prioSelectRef, Text: "Priority High"},
		{Kind: ActSelect, Ref: wrappedSelectRef, Text: "Alice"},
		{Kind: ActEvalJS, Text: `JSON.stringify(window.__spa)`},
	}, false, Hooks{})
	if err != nil {
		t.Fatalf("Act SPA batch 1 failed: %v", err)
	}
	for _, want := range []string{
		`"comboState":"is:issue label:bug"`,
		`"comboLastInputType":"insertText"`,
		`"comboLastData":"is:issue label:bug"`,
		`"comboIsInputEvent":true`,
		`"comboSubmissions":["is:issue label:bug"]`,
		`"shadowState":"shadow:ok"`,
		`"shadowSubmissions":["shadow:ok"]`,
		`"ceStrictState":"replaced clean"`,
		`"ceStrictBeforeInputs":["insertText:first draft","insertText:replaced clean"]`,
		`"lexicalState":"lexical updated"`,
		`"lexicalFiberIntact":true`,
		`"priorityState":"p1"`,
		`"assigneeState":"alice"`,
	} {
		if !strings.Contains(res1.EvalOutput, want) {
			t.Fatalf("batch 1 EvalOutput missing %s; got %s", want, res1.EvalOutput)
		}
	}

	// 3. Test clearing contenteditable editors with ActFill("") AND ARIA combobox wrapper with ActType + ActPress("Enter").
	res2, err := eng.Act(ctx, tab.ID, res1.Snapshot.ID, []Action{
		{Kind: ActFill, Ref: ceStrictRef, Text: ""},
		{Kind: ActFill, Ref: ceLexRef, Text: ""},
		{Kind: ActFill, Ref: comboRef, Text: ""},
		{Kind: ActType, Ref: comboRef, Text: "author:rsc"},
		{Kind: ActPress, Ref: comboRef, Key: "Enter"},
		{Kind: ActEvalJS, Text: `JSON.stringify(window.__spa)`},
	}, false, Hooks{})
	if err != nil {
		t.Fatalf("Act SPA batch 2 failed: %v", err)
	}
	for _, want := range []string{
		`"ceStrictState":""`,
		`"lexicalState":""`,
		`"lexicalFiberIntact":true`,
		`"comboState":"author:rsc"`,
		`"comboSubmissions":["is:issue label:bug","author:rsc"]`,
	} {
		if !strings.Contains(res2.EvalOutput, want) {
			t.Fatalf("batch 2 EvalOutput missing %s; got %s", want, res2.EvalOutput)
		}
	}
}

func TestActDynamicSPAWorkflowFilterModalAndMultiTab(t *testing.T) {
	var (
		mu       sync.Mutex
		issue42  = "Needs triage"
		ackCount int
	)

	mux := http.NewServeMux()
	mux.HandleFunc("/api/issues", func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(50 * time.Millisecond)
		q := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("q")))
		status := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("status")))
		mu.Lock()
		note := issue42
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		if status == "closed" && strings.Contains(q, "memory leak") {
			_, _ = fmt.Fprintf(w, `[{"id":42,"title":"Issue #42: Worker memory leak","status":"closed","note":%q}]`, note)
			return
		}
		_, _ = fmt.Fprintf(w, `[{"id":10,"title":"Issue #10: Docs typo","status":"open","note":"open item"}]`)
	})
	mux.HandleFunc("/api/save", func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(40 * time.Millisecond)
		note := r.URL.Query().Get("note")
		mu.Lock()
		issue42 = note
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"ok":true,"note":%q}`, note)
	})
	mux.HandleFunc("/api/ack", func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		ackCount++
		c := ackCount
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"acks":%d}`, c)
	})
	mux.HandleFunc("/issue/42", func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		note := issue42
		mu.Unlock()
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = fmt.Fprintf(w, `<!doctype html>
<html>
<head><title>Issue 42 Detail</title></head>
<body>
  <h1>Detail: %s</h1>
  <button id="ack-btn" type="button">Acknowledge</button>
  <h2 id="ack-status">ready</h2>
  <script>
    document.getElementById('ack-btn').addEventListener('click', function() {
      fetch('/api/ack').then(r => r.json()).then(d => {
        document.getElementById('ack-status').textContent = 'acked:' + d.acks;
      });
    });
  </script>
</body>
</html>`, note)
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<!doctype html>
<html>
<head><title>Issues SPA Dashboard</title></head>
<body style="margin:0;padding:16px;font-family:sans-serif">
  <h1>Issues Dashboard</h1>
  <div style="display:flex;gap:8px;align-items:center">
    <div id="filter-combo" role="combobox" aria-expanded="false" aria-label="Filter Issues"
         style="border:1px solid #666;padding:4px;min-width:220px">
      <input id="filter-input" type="text" value="" />
    </div>
    <select id="status-select" aria-label="Status Filter">
      <option value="open" selected>Open</option>
      <option value="closed">Closed</option>
    </select>
  </div>

  <div id="results" style="margin-top:16px">
    <p>Issue #10: Docs typo</p>
  </div>

  <div id="modal-root"></div>

  <script>
    var state = { q: '', status: 'open', items: [] };

    // Attach React-style _valueTracker to status <select>.
    (function() {
      var sel = document.getElementById('status-select');
      var desc = Object.getOwnPropertyDescriptor(HTMLSelectElement.prototype, 'value');
      var tracked = 'open';
      Object.defineProperty(sel, 'value', {
        configurable: true,
        get: function() { return desc.get.call(this); },
        set: function(v) { tracked = String(v); desc.set.call(this, v); }
      });
      sel.addEventListener('change', function() {
        var cur = String(desc.get.call(sel));
        if (cur === tracked) return;
        tracked = cur;
        state.status = cur;
      });
    })();

    var inp = document.getElementById('filter-input');
    inp.addEventListener('input', function(e) {
      if (e instanceof InputEvent) {
        state.q = inp.value;
      }
    });
    inp.addEventListener('keydown', function(e) {
      if (e.key === 'Enter') {
        runSearch();
      }
    });

    function runSearch() {
      var url = '/api/issues?q=' + encodeURIComponent(state.q) + '&status=' + encodeURIComponent(state.status);
      history.pushState(null, '', '/?q=' + encodeURIComponent(state.q) + '&status=' + encodeURIComponent(state.status));
      fetch(url).then(r => r.json()).then(items => {
        state.items = items;
        renderResults();
      });
    }

    function renderResults() {
      var box = document.getElementById('results');
      box.innerHTML = '';
      state.items.forEach(function(item) {
        var row = document.createElement('div');
        var h = document.createElement('h2');
        h.textContent = item.title + ' [' + item.note + ']';
        var btn = document.createElement('button');
        btn.type = 'button';
        btn.textContent = 'Edit Issue #' + item.id;
        btn.addEventListener('click', function() { openModal(item); });
        row.appendChild(h);
        row.appendChild(btn);
        box.appendChild(row);
      });
    }

    function openModal(item) {
      var root = document.getElementById('modal-root');
      root.innerHTML =
        '<div role="dialog" aria-modal="true" aria-label="Edit Issue Modal" style="border:2px solid #111;padding:12px;background:#fff">' +
          '<h3>Editing #' + item.id + '</h3>' +
          '<div id="modal-note" contenteditable="true" role="textbox" aria-label="Resolution Note" style="border:1px solid #888;padding:6px;min-height:28px">' + item.note + '</div>' +
          '<button id="modal-save" type="button">Save Changes</button>' +
        '</div>';
      var noteEl = document.getElementById('modal-note');
      var draftNote = item.note;
      noteEl.addEventListener('input', function(e) {
        if (e instanceof InputEvent) {
          draftNote = noteEl.textContent;
        }
      });
      document.getElementById('modal-save').addEventListener('click', function() {
        fetch('/api/save?note=' + encodeURIComponent(draftNote)).then(r => r.json()).then(res => {
          item.note = res.note;
          root.innerHTML = '';
          renderResults();
        });
      });
    }
  </script>
</body>
</html>`))
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	eng := newManagedTestEngine(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// Step 1: Open SPA dashboard in Tab 1, filter by controlled <select> + ARIA combobox + Enter + WaitSettle.
	tab1, err := eng.OpenTab(ctx, srv.URL)
	if err != nil {
		t.Fatalf("OpenTab 1: %v", err)
	}
	snap1, err := eng.Snapshot(ctx, SnapshotOptions{TabID: tab1.ID})
	if err != nil {
		t.Fatalf("Snapshot 1: %v", err)
	}

	statusRef := findRefByRoleAndName(t, snap1.Elements, "combobox", "Status Filter")
	filterComboRef := findRefByRoleAndName(t, snap1.Elements, "combobox", "Filter Issues")

	filterRes, err := eng.Act(ctx, tab1.ID, snap1.ID, []Action{
		{Kind: ActSelect, Ref: statusRef, Text: "Closed"},
		{Kind: ActFill, Ref: filterComboRef, Text: "memory leak"},
		{Kind: ActPress, Ref: filterComboRef, Key: "Enter"},
		{Kind: ActWaitSettle, TimeoutMs: 3000},
	}, false, Hooks{})
	if err != nil {
		t.Fatalf("filter Act failed: %v", err)
	}
	if !strings.Contains(filterRes.Snapshot.URL, "status=closed") || !strings.Contains(filterRes.Snapshot.URL, "memory") {
		t.Fatalf("expected SPA pushState URL update, got %q", filterRes.Snapshot.URL)
	}
	findRefByRoleAndName(t, filterRes.Snapshot.Elements, "heading", "Issue #42: Worker memory leak [Needs triage]")
	editBtnRef := findRefByRoleAndName(t, filterRes.Snapshot.Elements, "button", "Edit Issue #42")

	// Step 2: Open modal dialog, replace contenteditable note, save, and wait for async settle + modal close.
	openModalRes, err := eng.Act(ctx, tab1.ID, filterRes.Snapshot.ID, []Action{
		{Kind: ActClick, Ref: editBtnRef},
	}, false, Hooks{})
	if err != nil {
		t.Fatalf("open modal Act failed: %v", err)
	}
	noteRef := findRefByRoleAndName(t, openModalRes.Snapshot.Elements, "textbox", "Resolution Note")
	saveRef := findRefByRoleAndName(t, openModalRes.Snapshot.Elements, "button", "Save Changes")

	saveRes, err := eng.Act(ctx, tab1.ID, openModalRes.Snapshot.ID, []Action{
		{Kind: ActFill, Ref: noteRef, Text: "Fixed in pool cleanup"},
		{Kind: ActClick, Ref: saveRef},
		{Kind: ActWaitSettle, TimeoutMs: 3000},
	}, false, Hooks{})
	if err != nil {
		t.Fatalf("save modal Act failed: %v", err)
	}
	findRefByRoleAndName(t, saveRes.Snapshot.Elements, "heading", "Issue #42: Worker memory leak [Fixed in pool cleanup]")
	for _, el := range saveRes.Snapshot.Elements {
		if el.Role == "dialog" || strings.Contains(el.Name, "Save Changes") {
			t.Fatalf("expected modal dialog to be closed after save, found %+v", el)
		}
	}

	// Step 3: Open Tab 2 to verify persisted detail view, acknowledge async, switch back to Tab 1, and close Tab 2.
	tab2, err := eng.OpenTab(ctx, srv.URL+"/issue/42")
	if err != nil {
		t.Fatalf("OpenTab 2: %v", err)
	}
	snap2, err := eng.Snapshot(ctx, SnapshotOptions{TabID: tab2.ID})
	if err != nil {
		t.Fatalf("Snapshot 2: %v", err)
	}
	findRefByRoleAndName(t, snap2.Elements, "heading", "Detail: Fixed in pool cleanup")
	ackRef := findRefByRoleAndName(t, snap2.Elements, "button", "Acknowledge")

	ackRes, err := eng.Act(ctx, tab2.ID, snap2.ID, []Action{
		{Kind: ActClick, Ref: ackRef},
		{Kind: ActWaitSettle, TimeoutMs: 3000},
	}, false, Hooks{})
	if err != nil {
		t.Fatalf("ack Act on Tab 2 failed: %v", err)
	}
	findRefByRoleAndName(t, ackRes.Snapshot.Elements, "heading", "acked:1")

	if err := eng.ActivateTab(ctx, tab1.ID); err != nil {
		t.Fatalf("ActivateTab(tab1): %v", err)
	}
	activeSnap, err := eng.Snapshot(ctx, SnapshotOptions{})
	if err != nil {
		t.Fatalf("Snapshot active tab: %v", err)
	}
	if activeSnap.Title != "Issues SPA Dashboard" {
		t.Fatalf("active tab Title = %q, want %q", activeSnap.Title, "Issues SPA Dashboard")
	}
	if err := eng.CloseTab(ctx, tab2.ID); err != nil {
		t.Fatalf("CloseTab(tab2): %v", err)
	}
}

func TestPresenceOverlayShadowDOMAXTreeAndVisionIsolation(t *testing.T) {
	bin := findChromeBinary(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if r.URL.Path == "/page2" {
			_, _ = w.Write([]byte(`<!doctype html><html><head><title>Second Presence Page</title></head><body style="margin:0;background:#ffffff"><button id="p2-btn" type="button">Continue</button></body></html>`))
			return
		}
		_, _ = w.Write([]byte(`<!doctype html><html><head><title>First Presence Page</title></head><body style="margin:0;background:#ffffff"><button id="top-right-btn" type="button" style="position:fixed;top:6px;right:8px;width:96px;height:28px">Corner Action</button></body></html>`))
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// 1. Default headless mode must NOT mount presence DOM even when PresenceLabel is set.
	headlessEng := New(Config{
		Mode:          ModeManaged,
		BinaryPath:    bin,
		Headless:      true,
		PresenceLabel: "Operator",
	})
	defer func() { _ = headlessEng.Close() }()

	hTab, err := headlessEng.OpenTab(ctx, srv.URL)
	if err != nil {
		t.Fatalf("headless OpenTab: %v", err)
	}
	hCheck, err := headlessEng.Act(ctx, hTab.ID, "", []Action{
		{Kind: ActEvalJS, Text: `String(!!document.getElementById("__cua_presence_host"))`},
	}, false, Hooks{})
	if err != nil {
		t.Fatalf("headless eval_js: %v", err)
	}
	if hCheck.EvalOutput != "false" {
		t.Fatalf("expected no presence host in headless mode, got %q", hCheck.EvalOutput)
	}
	_ = headlessEng.Close()

	// 2. Presence-active engine mounts closed Shadow-DOM overlay, keeps AXTree & Vision screenshot clean,
	//    allows clicking underlying corner buttons, survives navigation, and self-heals on DOM removal.
	eng := New(Config{
		Mode:                 ModeManaged,
		BinaryPath:           bin,
		Headless:             true,
		PresenceLabel:        "AgentSession",
		PresenceColor:        "#FF5500",
		forcePresenceForTest: true,
	})
	defer func() { _ = eng.Close() }()

	tab, err := eng.OpenTab(ctx, srv.URL)
	if err != nil {
		t.Fatalf("OpenTab: %v", err)
	}

	snap, err := eng.Snapshot(ctx, SnapshotOptions{TabID: tab.ID, Vision: true, Marks: false})
	if err != nil {
		t.Fatalf("Snapshot(Vision=true, Marks=false): %v", err)
	}
	if len(snap.Elements) != 1 || snap.Elements[0].Name != "Corner Action" {
		t.Fatalf("expected exactly 1 AXTree element ('Corner Action') with zero presence leakage, got %+v", snap.Elements)
	}

	// Verify vision screenshot hid the #FF5500 3px border during capture (pixel (1,1) on pure white page stays white).
	img, err := jpeg.Decode(bytes.NewReader(snap.JPEG))
	if err != nil {
		t.Fatalf("jpeg.Decode: %v", err)
	}
	r, g, b, _ := img.At(1, 1).RGBA()
	if r>>8 < 240 || g>>8 < 240 || b>>8 < 240 {
		t.Fatalf("expected clean white pixel at (1,1) without presence border bleed, got RGB=(%d,%d,%d)", r>>8, g>>8, b>>8)
	}

	// Verify overlay is immediately restored to display:block, closed shadowRoot is hidden from page JS,
	// clicking the corner button directly underneath the top-right badge succeeds, and MutationObserver self-heals.
	cornerRef := findRefByRoleAndName(t, snap.Elements, "button", "Corner Action")
	res, err := eng.Act(ctx, tab.ID, snap.ID, []Action{
		{Kind: ActEvalJS, Text: `(() => {
			document.getElementById("top-right-btn").onclick = () => { window.__cornerClicked = true; };
			const h = document.getElementById("__cua_presence_host");
			const before = h ? { tag: h.tagName.toLowerCase(), shadowNull: h.shadowRoot === null, display: getComputedStyle(h).display } : null;
			if (h) h.remove();
			return JSON.stringify(before);
		})()`},
		{Kind: ActClick, Ref: cornerRef},
		{Kind: ActEvalJS, Text: `JSON.stringify({ clicked: !!window.__cornerClicked, healed: !!document.getElementById("__cua_presence_host") })`},
	}, false, Hooks{})
	if err != nil {
		t.Fatalf("Act presence verification failed: %v", err)
	}
	if !strings.Contains(res.EvalOutput, `"clicked":true`) || !strings.Contains(res.EvalOutput, `"healed":true`) {
		t.Fatalf("expected corner click and MutationObserver self-heal, got %s", res.EvalOutput)
	}

	// Navigate to /page2 and confirm AddScriptToEvaluateOnNewDocument re-mounts automatically.
	navRes, err := eng.Act(ctx, tab.ID, res.Snapshot.ID, []Action{
		{Kind: ActNavigate, Text: srv.URL + "/page2"},
		{Kind: ActWaitSettle, TimeoutMs: 1000},
		{Kind: ActEvalJS, Text: `(() => {
			const h = document.getElementById("__cua_presence_host");
			return JSON.stringify({ present: !!h, shadowNull: h ? h.shadowRoot === null : false, display: h ? getComputedStyle(h).display : "" });
		})()`},
	}, false, Hooks{})
	if err != nil {
		t.Fatalf("ActNavigate on presence tab failed: %v", err)
	}
	for _, want := range []string{`"present":true`, `"shadowNull":true`, `"display":"block"`} {
		if !strings.Contains(navRes.EvalOutput, want) {
			t.Fatalf("after navigate EvalOutput missing %s; got %s", want, navRes.EvalOutput)
		}
	}
	if len(navRes.Snapshot.Elements) != 1 || navRes.Snapshot.Elements[0].Name != "Continue" {
		t.Fatalf("expected clean AXTree after navigate, got %+v", navRes.Snapshot.Elements)
	}

	// Verify EndSession removes __cua_presence_host and detaches the CDP target session while keeping the tab open,
	// and a subsequent Act/Snapshot re-attaches, resets __cua_presence_disabled=false, and re-mounts self-healing presence.
	if _, err := eng.Act(ctx, tab.ID, navRes.Snapshot.ID, []Action{
		{Kind: ActEvalJS, Text: `(() => {
			window.__presenceRemovedCount = 0;
			window.__disabledAtRemoval = false;
			const obs = new MutationObserver((records) => {
				for (const rec of records) {
					for (const n of rec.removedNodes) {
						if (n && n.id === "__cua_presence_host") {
							window.__presenceRemovedCount++;
							window.__disabledAtRemoval = !!window.__cua_presence_disabled;
						}
					}
				}
			});
			obs.observe(document.documentElement, { childList: true });
			return "ok";
		})()`},
	}, false, Hooks{}); err != nil {
		t.Fatalf("install removal observer failed: %v", err)
	}

	eng.EndSession(ctx)

	tabsAfterEnd, err := eng.Tabs(ctx)
	if err != nil || len(tabsAfterEnd) != 1 || tabsAfterEnd[0].ID != tab.ID || !tabsAfterEnd[0].Active {
		t.Fatalf("Tabs after EndSession = (%+v, %v), want open active tab %s", tabsAfterEnd, err, tab.ID)
	}

	reattachRes, err := eng.Act(ctx, "", "", []Action{
		{Kind: ActEvalJS, Text: `(() => {
			const h = document.getElementById("__cua_presence_host");
			const mountedOnReattach = !!h;
			const disabledFlag = !!window.__cua_presence_disabled;
			if (h) h.remove();
			return JSON.stringify({
				removedOnEnd: window.__presenceRemovedCount,
				disabledAtRemoval: window.__disabledAtRemoval,
				mountedOnReattach,
				disabledFlag
			});
		})()`},
		{Kind: ActWaitSettle, TimeoutMs: 100},
	}, false, Hooks{})
	if err != nil {
		t.Fatalf("Act after EndSession re-attach failed: %v", err)
	}
	for _, want := range []string{`"removedOnEnd":1`, `"disabledAtRemoval":true`, `"mountedOnReattach":true`, `"disabledFlag":false`} {
		if !strings.Contains(reattachRes.EvalOutput, want) {
			t.Fatalf("re-attach presence check missing %s; got %s", want, reattachRes.EvalOutput)
		}
	}
	healedCheck, err := eng.Act(ctx, tab.ID, reattachRes.Snapshot.ID, []Action{
		{Kind: ActEvalJS, Text: `String(!!document.getElementById("__cua_presence_host"))`},
	}, false, Hooks{})
	if err != nil || healedCheck.EvalOutput != "true" {
		t.Fatalf("expected re-attached presence MutationObserver to self-heal, got (%q, %v)", healedCheck.EvalOutput, err)
	}
	eng.EndSession(ctx)
}
