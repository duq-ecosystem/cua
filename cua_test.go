package cua

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestSnapshotText(t *testing.T) {
	t.Run("empty snapshot", func(t *testing.T) {
		var s Snapshot
		if got := s.Text(); got != "" {
			t.Fatalf("got %q, want empty string", got)
		}
	})

	t.Run("header combinations", func(t *testing.T) {
		cases := []struct {
			name string
			snap Snapshot
			want string
		}{
			{
				name: "id only",
				snap: Snapshot{ID: "snap-1"},
				want: "snapshot=snap-1",
			},
			{
				name: "title and url without id",
				snap: Snapshot{Title: `Sign "In"`, URL: "https://example.com/login"},
				want: `title="Sign \"In\"" url=https://example.com/login`,
			},
			{
				name: "viewport requires both positive dimensions",
				snap: Snapshot{ID: "s2", Width: 1280, Height: 0},
				want: "snapshot=s2",
			},
			{
				name: "full header",
				snap: Snapshot{
					ID:     "s3",
					Title:  "Dashboard",
					URL:    "https://example.com/app",
					Width:  1280,
					Height: 720,
				},
				want: `snapshot=s3 title="Dashboard" url=https://example.com/app viewport=1280x720`,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				if got := tc.snap.Text(); got != tc.want {
					t.Fatalf("got:\n%s\nwant:\n%s", got, tc.want)
				}
			})
		}
	})

	t.Run("elements formatting", func(t *testing.T) {
		s := Snapshot{
			ID:     "s4",
			Width:  1024,
			Height: 768,
			Elements: []Element{
				{
					Ref:  "e1",
					Role: "button",
				},
				{
					Ref:    "e2",
					Role:   "textbox",
					Name:   "Email",
					Value:  "user@example.com",
					States: []string{"focused", "required"},
					Bounds: Rect{X: 10, Y: 20, W: 200, H: 36},
				},
				{
					Ref:    "e3",
					Role:   "checkbox",
					Name:   "Remember me",
					States: []string{"checked"},
				},
				{
					Ref:    "e4",
					Role:   "generic",
					Bounds: Rect{X: 5, Y: 0, W: 0, H: 0},
				},
			},
		}

		want := strings.Join([]string{
			"snapshot=s4 viewport=1024x768",
			"@e1 [button]",
			`@e2 [textbox] "Email" value="user@example.com" [focused,required] (10,20 200x36)`,
			`@e3 [checkbox] "Remember me" [checked]`,
			"@e4 [generic] (5,0 0x0)",
		}, "\n")

		if got := s.Text(); got != want {
			t.Fatalf("got:\n%s\nwant:\n%s", got, want)
		}
	})

	t.Run("elements without header", func(t *testing.T) {
		s := Snapshot{
			Elements: []Element{
				{Ref: "e1", Role: "link", Name: "Home", Bounds: Rect{X: 1, Y: 2, W: 30, H: 14}},
			},
		}
		want := `@e1 [link] "Home" (1,2 30x14)`
		if got := s.Text(); got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	})
}

func TestActionKindConstantsAndValid(t *testing.T) {
	kinds := map[ActionKind]string{
		ActClick:       "click",
		ActDoubleClick: "double_click",
		ActRightClick:  "right_click",
		ActHover:       "hover",
		ActFill:        "fill",
		ActType:        "type",
		ActPress:       "press",
		ActSelect:      "select",
		ActScroll:      "scroll",
		ActDrag:        "drag",
		ActWait:        "wait",
		ActWaitSettle:  "wait_settle",
	}
	if len(kinds) != 12 {
		t.Fatalf("expected 12 distinct universal ActionKind constants, got %d", len(kinds))
	}
	for k, want := range kinds {
		if string(k) != want {
			t.Fatalf("ActionKind %q != %q", k, want)
		}
		if !k.Valid() {
			t.Fatalf("expected %q to be Valid()", k)
		}
	}
	for _, invalid := range []ActionKind{"", "navigate", "eval_js", "bogus"} {
		if invalid.Valid() {
			t.Fatalf("expected %q to be invalid in universal cua.ActionKind", invalid)
		}
	}
}

func TestJSONSerialization(t *testing.T) {
	orig := ActResult{
		Completed:       2,
		Interrupted:     true,
		InterruptReason: "human takeover requested",
		Snapshot: Snapshot{
			ID:     "snap-42",
			URL:    "https://example.com",
			Title:  "Example",
			Width:  1280,
			Height: 720,
			JPEG:   []byte{0xFF, 0xD8, 0xFF, 0xD9},
			Elements: []Element{
				{
					Ref:    "e1",
					Role:   "button",
					Name:   "Submit",
					Value:  "",
					States: []string{"enabled"},
					Bounds: Rect{X: 100, Y: 200, W: 80, H: 32},
				},
			},
		},
	}

	raw, err := json.Marshal(orig)
	if err != nil {
		t.Fatalf("marshal ActResult: %v", err)
	}

	var decoded ActResult
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal ActResult: %v", err)
	}

	if decoded.Completed != orig.Completed ||
		decoded.Interrupted != orig.Interrupted ||
		decoded.InterruptReason != orig.InterruptReason ||
		decoded.Snapshot.ID != orig.Snapshot.ID ||
		decoded.Snapshot.URL != orig.Snapshot.URL ||
		decoded.Snapshot.Title != orig.Snapshot.Title ||
		decoded.Snapshot.Width != orig.Snapshot.Width ||
		decoded.Snapshot.Height != orig.Snapshot.Height ||
		len(decoded.Snapshot.Elements) != 1 {
		t.Fatalf("round-trip mismatch: got %+v, want %+v", decoded, orig)
	}

	el := decoded.Snapshot.Elements[0]
	if el.Ref != "e1" || el.Role != "button" || el.Name != "Submit" ||
		el.Bounds != (Rect{X: 100, Y: 200, W: 80, H: 32}) ||
		len(el.States) != 1 || el.States[0] != "enabled" {
		t.Fatalf("element round-trip mismatch: got %+v", el)
	}

	act := Action{
		Kind:      ActDrag,
		Ref:       "e1",
		X:         10,
		Y:         20,
		ToX:       300,
		ToY:       400,
		Text:      "hello",
		Key:       "Enter",
		DeltaX:    5,
		DeltaY:    -120,
		TimeoutMs: 1500,
	}
	actBytes, err := json.Marshal(act)
	if err != nil {
		t.Fatalf("marshal Action: %v", err)
	}
	var actDecoded Action
	if err := json.Unmarshal(actBytes, &actDecoded); err != nil {
		t.Fatalf("unmarshal Action: %v", err)
	}
	if actDecoded != act {
		t.Fatalf("Action round-trip mismatch: got %+v, want %+v", actDecoded, act)
	}

	// Verify omitempty drops zero optional fields on minimal Action.
	minBytes, err := json.Marshal(Action{Kind: ActClick, Ref: "e1"})
	if err != nil {
		t.Fatalf("marshal minimal Action: %v", err)
	}
	const wantMin = `{"kind":"click","ref":"e1"}`
	if string(minBytes) != wantMin {
		t.Fatalf("minimal Action JSON = %s, want %s", string(minBytes), wantMin)
	}
}
