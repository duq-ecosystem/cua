package browser

import (
	"bytes"
	"context"
	"image"
	"image/jpeg"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/chromedp/cdproto/accessibility"
	"github.com/chromedp/cdproto/dom"
	"github.com/duq-ecosystem/cua"
)

func TestAXTreeHelpers(t *testing.T) {
	t.Run("boundingRectFromQuads merges multiple quads", func(t *testing.T) {
		r, ok := boundingRectFromQuads([]dom.Quad{
			{10, 20, 50, 20, 50, 40, 10, 40},
			{40, 30, 90, 30, 90, 70, 40, 70},
		})
		if !ok {
			t.Fatal("expected ok=true")
		}
		if r != (cua.Rect{X: 10, Y: 20, W: 80, H: 50}) {
			t.Fatalf("got %+v, want {10 20 80 50}", r)
		}
	})

	t.Run("axValueString decodes string bool number", func(t *testing.T) {
		if got := axValueString(&accessibility.Value{Value: []byte(`"Submit"`)}); got != "Submit" {
			t.Fatalf("got %q", got)
		}
		if got := axValueString(&accessibility.Value{Value: []byte(`true`)}); got != "true" {
			t.Fatalf("got %q", got)
		}
		if got := axValueString(&accessibility.Value{Value: []byte(`42`)}); got != "42" {
			t.Fatalf("got %q", got)
		}
	})

	t.Run("extractStates", func(t *testing.T) {
		props := []*accessibility.Property{
			{Name: accessibility.PropertyNameFocused, Value: &accessibility.Value{Value: []byte(`true`)}},
			{Name: accessibility.PropertyNameRequired, Value: &accessibility.Value{Value: []byte(`true`)}},
			{Name: accessibility.PropertyNameChecked, Value: &accessibility.Value{Value: []byte(`"mixed"`)}},
			{Name: accessibility.PropertyNameExpanded, Value: &accessibility.Value{Value: []byte(`false`)}},
		}
		got := extractStates(props)
		want := []string{"focused", "required", "mixed", "collapsed"}
		if !slices.Equal(got, want) {
			t.Fatalf("got %v, want %v", got, want)
		}
	})

	t.Run("scaleElementsForImage", func(t *testing.T) {
		elems := []cua.Element{{Ref: "e1", Bounds: cua.Rect{X: 10, Y: 20, W: 50, H: 30}}}
		img := image.NewRGBA(image.Rect(0, 0, 2560, 1600))
		scaled := scaleElementsForImage(elems, img, 1280, 800)
		if scaled[0].Bounds != (cua.Rect{X: 20, Y: 40, W: 100, H: 60}) {
			t.Fatalf("got %+v", scaled[0].Bounds)
		}
	})

	t.Run("visibleViewportBounds prunes offscreen hacks and 1x1 sr-only unless focused", func(t *testing.T) {
		const vpW, vpH = 1280, 800

		// Tall off-screen CSS top:-99999px hack crossing y=0 must be rejected.
		if _, ok := visibleViewportBounds(cua.Rect{X: 321, Y: -99836, W: 10, H: 135742}, vpW, vpH, false); ok {
			t.Fatal("expected tall top:-99836 CSS hack to be rejected")
		}
		if _, ok := visibleViewportBounds(cua.Rect{X: -99999, Y: 40, W: 140000, H: 24}, vpW, vpH, true); ok {
			t.Fatal("expected wide left:-99999 CSS hack to be rejected even when focused")
		}

		// Unfocused 1x1 .sr-only elements must be rejected.
		if _, ok := visibleViewportBounds(cua.Rect{X: 0, Y: 0, W: 1, H: 1}, vpW, vpH, false); ok {
			t.Fatal("expected unfocused 1x1 .sr-only rect to be rejected")
		}
		if _, ok := visibleViewportBounds(cua.Rect{X: 45, Y: 336, W: 1, H: 1}, vpW, vpH, false); ok {
			t.Fatal("expected unfocused 1x1 clipped rect to be rejected")
		}
		// 1px sliver partially entering viewport must be rejected when unfocused.
		if _, ok := visibleViewportBounds(cua.Rect{X: 20, Y: -35, W: 100, H: 36}, vpW, vpH, false); ok {
			t.Fatal("expected unfocused 1px viewport sliver to be rejected")
		}

		// Focused 1x1 skip-link inside viewport is retained.
		gotFocused, ok := visibleViewportBounds(cua.Rect{X: 0, Y: 0, W: 1, H: 1}, vpW, vpH, true)
		if !ok || gotFocused != (cua.Rect{X: 0, Y: 0, W: 1, H: 1}) {
			t.Fatalf("expected focused 1x1 skip-link to remain visible, got (%+v, %v)", gotFocused, ok)
		}

		// Partially visible tall container is clamped strictly to viewport [0..vpW, 0..vpH].
		gotClamped, ok := visibleViewportBounds(cua.Rect{X: -20, Y: -600, W: 220, H: 1000}, vpW, vpH, false)
		if !ok {
			t.Fatal("expected partially visible container to remain visible")
		}
		wantClamped := cua.Rect{X: 0, Y: 0, W: 200, H: 400}
		if gotClamped != wantClamped {
			t.Fatalf("clamped bounds = %+v, want %+v", gotClamped, wantClamped)
		}

		// Multi-quad inline element with off-screen accessible span (-99836) + below-fold caret (+35887) is rejected.
		if _, ok := visibleViewportBoundsFromQuads([]dom.Quad{
			{321, -99836, 396, -99836, 396, -99818, 321, -99818},
			{321, 35887, 331, 35887, 331, 35906, 321, 35906},
		}, vpW, vpH, false); ok {
			t.Fatal("expected multi-quad below-fold link with off-screen span to be rejected")
		}

		// Multi-quad inline element with off-screen accessible span (-99836) + on-screen label (120,200 80x18) keeps tight visible quad.
		gotMulti, ok := visibleViewportBoundsFromQuads([]dom.Quad{
			{321, -99836, 396, -99836, 396, -99818, 321, -99818},
			{120, 200, 200, 200, 200, 218, 120, 218},
		}, vpW, vpH, false)
		if !ok || gotMulti != (cua.Rect{X: 120, Y: 200, W: 80, H: 18}) {
			t.Fatalf("multi-quad on-screen bounds = (%+v, %v), want ({120 200 80 18}, true)", gotMulti, ok)
		}
	})
}

func TestSnapshotPruningAndVision(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<!doctype html>
<html>
<head><title>Form Snapshot</title></head>
<body style="margin:0;padding:16px;font-family:sans-serif">
  <h1>Account Setup</h1>
  <div id="wrap-outer">
    <span id="wrap-inner">
      <label for="email">Email Address</label>
      <input id="email" type="text" required value="user@example.com" />
    </span>
  </div>
  <div>
    <label><input id="agree" type="checkbox" checked /> Agree Terms</label>
  </div>
  <div>
    <select id="plan" aria-label="Plan">
      <option value="free">Free</option>
      <option value="pro" selected>Pro</option>
    </select>
  </div>
  <div>
    <span>
      <button id="save-btn" type="button">Save Profile</button>
    </span>
  </div>
  <button id="hidden-display" style="display:none">Hidden Display</button>
  <button id="hidden-vis" style="visibility:hidden">Hidden Visibility</button>
  <button id="hidden-aria" aria-hidden="true">Hidden Aria</button>
  <button id="offscreen" style="position:absolute;top:5000px;left:10px">Offscreen Action</button>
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
	if snap.ID == "" {
		t.Fatal("expected non-empty snapshot ID")
	}
	if snap.Title != "Form Snapshot" {
		t.Fatalf("Title = %q, want %q", snap.Title, "Form Snapshot")
	}
	if snap.Width <= 0 || snap.Height <= 0 {
		t.Fatalf("invalid viewport %dx%d", snap.Width, snap.Height)
	}
	if len(snap.JPEG) != 0 {
		t.Fatalf("expected empty JPEG when Vision=false, got %d bytes", len(snap.JPEG))
	}

	// Verify sequential refs e1..eN and exclusion of generic wrappers, hidden, and off-screen nodes.
	for i, el := range snap.Elements {
		wantRef := "e" + string(rune('1'+i))
		if i < 9 && el.Ref != wantRef {
			t.Fatalf("element %d ref = %q, want %q", i, el.Ref, wantRef)
		}
		if el.Role == "generic" || el.Role == "statictext" || el.Role == "inlinetextbox" {
			t.Fatalf("pruned role %q leaked into snapshot: %+v", el.Role, el)
		}
		if strings.Contains(el.Name, "Hidden") || strings.Contains(el.Name, "Offscreen") {
			t.Fatalf("hidden/offscreen element leaked into snapshot: %+v", el)
		}
		if el.Bounds.W <= 0 || el.Bounds.H <= 0 {
			t.Fatalf("invalid bounds on %+v", el)
		}
	}

	// Verify expected elements are present with states and values.
	findRefByRoleAndName(t, snap.Elements, "heading", "Account Setup")
	emailEl := findElementByRoleAndName(t, snap.Elements, "textbox", "Email Address")
	if emailEl.Value != "user@example.com" {
		t.Fatalf("email value = %q, want user@example.com", emailEl.Value)
	}
	if !slices.Contains(emailEl.States, "required") {
		t.Fatalf("expected required state on email, got %v", emailEl.States)
	}

	agreeEl := findElementByRoleAndName(t, snap.Elements, "checkbox", "Agree Terms")
	if !slices.Contains(agreeEl.States, "checked") {
		t.Fatalf("expected checked state on checkbox, got %v", agreeEl.States)
	}

	findRefByRoleAndName(t, snap.Elements, "combobox", "Plan")
	findRefByRoleAndName(t, snap.Elements, "button", "Save Profile")

	// Vision + Marks.
	visMarked, err := eng.Snapshot(ctx, SnapshotOptions{
		TabID:   tab.ID,
		Vision:  true,
		Marks:   true,
		MaxEdge: 960,
	})
	if err != nil {
		t.Fatalf("Snapshot(Vision+Marks): %v", err)
	}
	if len(visMarked.JPEG) == 0 {
		t.Fatal("expected non-empty JPEG for Vision=true")
	}
	decodedMarked, err := jpeg.Decode(bytes.NewReader(visMarked.JPEG))
	if err != nil {
		t.Fatalf("decode Vision+Marks JPEG: %v", err)
	}
	if visMarked.Width != snap.Width || visMarked.Height != snap.Height {
		t.Fatalf("Vision snapshot logical viewport %dx%d != baseline %dx%d",
			visMarked.Width, visMarked.Height, snap.Width, snap.Height)
	}
	if max(decodedMarked.Bounds().Dx(), decodedMarked.Bounds().Dy()) > 960 {
		t.Fatalf("expected decoded JPEG MaxEdge <= 960, got %dx%d",
			decodedMarked.Bounds().Dx(), decodedMarked.Bounds().Dy())
	}

	// Vision without Marks.
	visUnmarked, err := eng.Snapshot(ctx, SnapshotOptions{
		TabID:   tab.ID,
		Vision:  true,
		Marks:   false,
		MaxEdge: 960,
	})
	if err != nil {
		t.Fatalf("Snapshot(Vision only): %v", err)
	}
	if _, err := jpeg.Decode(bytes.NewReader(visUnmarked.JPEG)); err != nil {
		t.Fatalf("decode Vision unmarked JPEG: %v", err)
	}
	if bytes.Equal(visMarked.JPEG, visUnmarked.JPEG) {
		t.Fatal("expected marked JPEG to differ from unmarked JPEG")
	}
}

func TestSnapshotPrunesOffscreenHacksAndSROnlyKeepsFocusedSkipLink(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<!doctype html>
<html>
<head>
  <title>Geometric Pruning</title>
  <style>
    .sr-only {
      position: absolute;
      width: 1px;
      height: 1px;
      padding: 0;
      margin: 0;
      overflow: hidden;
      clip: rect(0, 0, 0, 0);
      white-space: nowrap;
      border: 0;
    }
  </style>
</head>
<body style="margin:0;padding:16px;font-family:sans-serif">
  <a id="skip-link" href="#main" class="sr-only" style="top:0;left:0">Skip to main content</a>
  <h2 id="sr-heading" class="sr-only" style="top:12px;left:12px">Navigation Menu</h2>
  <a id="sr-link" href="#hidden" class="sr-only" style="top:40px;left:24px">Screen Reader Utility</a>
  <a id="cite-hack" href="#cite-1" style="position:absolute;left:320px;top:-99999px;width:10px;height:135742px">Jump up to:</a>
  <a id="left-hack" href="#cite-2" style="position:absolute;left:-99999px;top:80px;width:135000px;height:20px">Left Offscreen Hack</a>
  <div style="position:absolute;top:35906px;left:321px">
    <a id="below-fold-cite" href="#cite-3"><span style="position:absolute;top:-99999px">Jump up to: </span>^</a>
  </div>
  <div id="tall-panel" role="button" tabindex="0"
       style="position:absolute;left:400px;top:-600px;width:180px;height:900px;background:#e2e8f0">
    Tall Interactive Region
  </div>
  <main id="main" style="margin-top:48px">
    <h1>Article Heading</h1>
    <button id="primary-btn" type="button">Primary Action</button>
    <a id="onscreen-cite" href="#cite-onscreen"><span style="position:absolute;top:-99999px">Accessible Prefix </span>Visible Citation</a>
  </main>
  <script>
    window.__tallClicks = 0;
    document.getElementById('tall-panel').addEventListener('click', function() {
      window.__tallClicks++;
    });
    document.getElementById('skip-link').focus();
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

	for _, el := range snap.Elements {
		for _, forbidden := range []string{"Navigation Menu", "Screen Reader Utility", "Jump up to:", "Left Offscreen Hack"} {
			if strings.Contains(el.Name, forbidden) {
				t.Fatalf("pruned element %q leaked into snapshot: %+v", forbidden, el)
			}
		}
		if el.Bounds.X < 0 || el.Bounds.Y < 0 ||
			el.Bounds.X+el.Bounds.W > snap.Width || el.Bounds.Y+el.Bounds.H > snap.Height {
			t.Fatalf("element %+v bounds outside viewport %dx%d", el, snap.Width, snap.Height)
		}
	}

	skipEl := findElementByRoleAndName(t, snap.Elements, "link", "Skip to main content")
	if !slices.Contains(skipEl.States, "focused") {
		t.Fatalf("expected skip-link to carry focused state, got %v", skipEl.States)
	}

	findRefByRoleAndName(t, snap.Elements, "heading", "Article Heading")
	findRefByRoleAndName(t, snap.Elements, "button", "Primary Action")
	onscreenCite := findElementByRoleAndName(t, snap.Elements, "link", "Visible Citation")
	if onscreenCite.Bounds.Y <= 0 || onscreenCite.Bounds.H <= 1 || onscreenCite.Bounds.H > 100 {
		t.Fatalf("expected tight on-screen bounds for Visible Citation, got %+v", onscreenCite.Bounds)
	}

	tallEl := findElementByRoleAndName(t, snap.Elements, "button", "Tall Interactive Region")
	if tallEl.Bounds.Y != 0 || tallEl.Bounds.H != 300 {
		t.Fatalf("expected tall element bounds clamped to Y=0 H=300, got %+v", tallEl.Bounds)
	}

	var stepBounds *cua.Rect
	actRes, err := eng.Act(ctx, tab.ID, snap.ID, []Action{
		{Kind: ActClick, Ref: tallEl.Ref},
		{Kind: ActEvalJS, Text: `String(window.__tallClicks)`},
	}, false, Hooks{
		OnStep: func(index int, _ Action, bounds *cua.Rect) {
			if index == 0 {
				stepBounds = bounds
			}
		},
	})
	if err != nil {
		t.Fatalf("Act click on tall element: %v", err)
	}
	if actRes.EvalOutput != "1" {
		t.Fatalf("expected click on viewport-clamped tall element to hit once, got %q", actRes.EvalOutput)
	}
	if stepBounds == nil || stepBounds.Y < 0 || stepBounds.Y+stepBounds.H > snap.Height {
		t.Fatalf("expected OnStep bounds to be clamped inside viewport, got %+v", stepBounds)
	}
}

func TestSnapshotExtractsProseCodeAndJSONPreBlocks(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/json", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_, _ = w.Write([]byte(`{"custname":"Дак Калаш 🚀","size":"medium","ok":true}`))
	})
	mux.HandleFunc("/article", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<!doctype html>
<html>
<head><title>Article Prose</title></head>
<body style="margin:16px">
  <h1>Release Notes</h1>
  <p>First paragraph with <a href="#details">inline link</a> and prose.</p>
  <blockquote>Important architecture quote.</blockquote>
  <pre><code>go get github.com/duq-ecosystem/cua@latest</code></pre>
</body>
</html>`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	eng := newManagedTestEngine(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	// 1. Raw application/json response exposes its <pre> JSON payload directly in vision=false Snapshot.
	jsonTab, err := eng.OpenTab(ctx, srv.URL+"/json")
	if err != nil {
		t.Fatalf("OpenTab(/json): %v", err)
	}
	jsonSnap, err := eng.Snapshot(ctx, SnapshotOptions{TabID: jsonTab.ID})
	if err != nil {
		t.Fatalf("Snapshot(/json): %v", err)
	}
	foundJSON := false
	for _, el := range jsonSnap.Elements {
		if el.Role == "pre" && strings.Contains(el.Name, "Дак Калаш 🚀") && strings.Contains(el.Name, `"size":"medium"`) {
			foundJSON = true
		}
		if el.Role == "generic" || el.Role == "statictext" {
			t.Fatalf("pruned role %q leaked into /json snapshot: %+v", el.Role, el)
		}
	}
	if !foundJSON {
		t.Fatalf("expected /json <pre> payload in snapshot, got: %+v", jsonSnap.Elements)
	}

	// 2. HTML article exposes paragraph, blockquote, code, and interactive link without generic/statictext leaks.
	artTab, err := eng.OpenTab(ctx, srv.URL+"/article")
	if err != nil {
		t.Fatalf("OpenTab(/article): %v", err)
	}
	artSnap, err := eng.Snapshot(ctx, SnapshotOptions{TabID: artTab.ID, Vision: true, Marks: true})
	if err != nil {
		t.Fatalf("Snapshot(/article): %v", err)
	}
	findRefByRoleAndName(t, artSnap.Elements, "heading", "Release Notes")
	findRefByRoleAndName(t, artSnap.Elements, "paragraph", "First paragraph with inline link and prose.")
	findRefByRoleAndName(t, artSnap.Elements, "link", "inline link")
	findRefByRoleAndName(t, artSnap.Elements, "blockquote", "Important architecture quote.")
	findRefByRoleAndName(t, artSnap.Elements, "code", "go get github.com/duq-ecosystem/cua@latest")
}
