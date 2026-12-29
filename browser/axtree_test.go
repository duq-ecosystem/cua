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
