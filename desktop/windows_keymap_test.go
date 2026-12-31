package desktop

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/duq-ecosystem/cua"
)

func TestNormalizeWin32VirtualCoord(t *testing.T) {
	tests := []struct {
		name               string
		x, y               int
		vx, vy, vw, vh     int
		wantX, wantY       int32
		checkMiddleApproxX bool
	}{
		{
			name:  "origin single monitor",
			x:     0,
			y:     0,
			vx:    0,
			vy:    0,
			vw:    1920,
			vh:    1080,
			wantX: 0,
			wantY: 0,
		},
		{
			name:  "bottom right single monitor",
			x:     1919,
			y:     1079,
			vx:    0,
			vy:    0,
			vw:    1920,
			vh:    1080,
			wantX: 65535,
			wantY: 65535,
		},
		{
			name:  "negative multi-monitor top-left",
			x:     -1920,
			y:     -120,
			vx:    -1920,
			vy:    -120,
			vw:    3840,
			vh:    1200,
			wantX: 0,
			wantY: 0,
		},
		{
			name:  "negative multi-monitor bottom-right",
			x:     1919,
			y:     1079,
			vx:    -1920,
			vy:    -120,
			vw:    3840,
			vh:    1200,
			wantX: 65535,
			wantY: 65535,
		},
		{
			name:               "negative multi-monitor primary origin",
			x:                  0,
			y:                  0,
			vx:                 -1920,
			vy:                 0,
			vw:                 3840,
			vh:                 1080,
			wantY:              0,
			checkMiddleApproxX: true,
		},
		{
			name:  "clamps out of bounds",
			x:     5000,
			y:     -500,
			vx:    0,
			vy:    0,
			vw:    1920,
			vh:    1080,
			wantX: 65535,
			wantY: 0,
		},
		{
			name:  "degenerate span",
			x:     100,
			y:     100,
			vx:    0,
			vy:    0,
			vw:    1,
			vh:    0,
			wantX: 0,
			wantY: 0,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gx, gy := normalizeWin32VirtualCoord(tc.x, tc.y, tc.vx, tc.vy, tc.vw, tc.vh)
			if tc.checkMiddleApproxX {
				if gx < 32760 || gx > 32785 {
					t.Fatalf("got x=%d, want near midpoint ~32776", gx)
				}
			} else if gx != tc.wantX {
				t.Fatalf("got x=%d, want %d", gx, tc.wantX)
			}
			if gy != tc.wantY {
				t.Fatalf("got y=%d, want %d", gy, tc.wantY)
			}
		})
	}
}

func TestEncodeUTF16Units(t *testing.T) {
	if got := encodeUTF16Units(""); got != nil {
		t.Fatalf("expected nil for empty string, got %v", got)
	}

	// ASCII + CJK ('世') + supplementary emoji ('🚀' U+1F680 -> 0xD83D, 0xDE80)
	got := encodeUTF16Units("A世🚀")
	want := []uint16{'A', 0x4E16, 0xD83D, 0xDE80}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("encodeUTF16Units mismatch: got %#x, want %#x", got, want)
	}
}

func TestParseWin32KeyChord(t *testing.T) {
	tests := []struct {
		chord string
		want  []uint16
	}{
		{"Ctrl+C", []uint16{winVKControl, 'C'}},
		{"Ctrl+a", []uint16{winVKControl, 'A'}},
		{"Ctrl+Shift+Esc", []uint16{winVKControl, winVKShift, winVKEscape}},
		{"Alt+F4", []uint16{winVKMenu, winVKF1 + 3}},
		{"Return", []uint16{winVKReturn}},
		{"Enter", []uint16{winVKReturn}},
		{"BackSpace", []uint16{winVKBack}},
		{"Tab", []uint16{winVKTab}},
		{"ArrowUp", []uint16{winVKUp}},
		{"PageDown", []uint16{winVKNext}},
		{"Win+d", []uint16{winVKLWin, 'D'}},
		{"F12", []uint16{winVKF1 + 11}},
		{"Ctrl++", []uint16{winVKControl, winVKShift, winVKOEMPlus}},
		{"Ctrl+plus", []uint16{winVKControl, winVKShift, winVKOEMPlus}},
		{"Ctrl+Shift++", []uint16{winVKControl, winVKShift, winVKOEMPlus}},
		{"+", []uint16{winVKShift, winVKOEMPlus}},
		{"plus", []uint16{winVKShift, winVKOEMPlus}},
		{"Option+comma", []uint16{winVKMenu, winVKOEMComma}},
		{"Ctrl+dot", []uint16{winVKControl, winVKOEMPer}},
		{"Ctrl+equals", []uint16{winVKControl, winVKOEMPlus}},
		{"Ctrl+subtract", []uint16{winVKControl, winVKOEMMinus}},
		{"Ctrl+underscore", []uint16{winVKControl, winVKShift, winVKOEMMinus}},
		{"Ctrl+colon", []uint16{winVKControl, winVKShift, winVKOEM1}},
		{"Ctrl+apostrophe", []uint16{winVKControl, winVKOEM7}},
		{"Ctrl+quotedbl", []uint16{winVKControl, winVKShift, winVKOEM7}},
		{"Ctrl+braceleft", []uint16{winVKControl, winVKShift, winVKOEM4}},
		{"Ctrl+braceright", []uint16{winVKControl, winVKShift, winVKOEM6}},
		{"Ctrl+backquote", []uint16{winVKControl, winVKOEM3}},
		{"Ctrl+asciitilde", []uint16{winVKControl, winVKShift, winVKOEM3}},
		{"Ctrl+tilde", []uint16{winVKControl, winVKShift, winVKOEM3}},
		{":", []uint16{winVKShift, winVKOEM1}},
		{"_", []uint16{winVKShift, winVKOEMMinus}},
		{"{", []uint16{winVKShift, winVKOEM4}},
		{"}", []uint16{winVKShift, winVKOEM6}},
		{"~", []uint16{winVKShift, winVKOEM3}},
		{"\"", []uint16{winVKShift, winVKOEM7}},
		{"?", []uint16{winVKShift, winVKOEM2}},
		{"<", []uint16{winVKShift, winVKOEMComma}},
		{">", []uint16{winVKShift, winVKOEMPer}},
		{"|", []uint16{winVKShift, winVKOEM5}},
		{"!", []uint16{winVKShift, '1'}},
		{"@", []uint16{winVKShift, '2'}},
		{"#", []uint16{winVKShift, '3'}},
		{"$", []uint16{winVKShift, '4'}},
		{"%", []uint16{winVKShift, '5'}},
		{"^", []uint16{winVKShift, '6'}},
		{"&", []uint16{winVKShift, '7'}},
		{"*", []uint16{winVKShift, '8'}},
		{"(", []uint16{winVKShift, '9'}},
		{")", []uint16{winVKShift, '0'}},
		{" ", []uint16{winVKSpace}},
		{"5", []uint16{'5'}},
	}

	for _, tc := range tests {
		t.Run(tc.chord, func(t *testing.T) {
			got, err := parseWin32KeyChord(tc.chord)
			if err != nil {
				t.Fatalf("parseWin32KeyChord(%q) unexpected error: %v", tc.chord, err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("parseWin32KeyChord(%q) = %#x, want %#x", tc.chord, got, tc.want)
			}
		})
	}

	invalid := []string{"", "Ctrl+", "+A", "Ctrl+UnknownKey", "F25"}
	for _, chord := range invalid {
		if _, err := parseWin32KeyChord(chord); err == nil {
			t.Fatalf("expected error for invalid chord %q", chord)
		}
	}
}

func TestIsWin32ExtendedVK(t *testing.T) {
	if !isWin32ExtendedVK(winVKUp) || !isWin32ExtendedVK(winVKDelete) || !isWin32ExtendedVK(winVKLWin) {
		t.Fatalf("expected navigation/win keys to be marked extended")
	}
	if isWin32ExtendedVK('A') || isWin32ExtendedVK(winVKReturn) {
		t.Fatalf("did not expect A or Return to be marked extended")
	}
}

func TestUIAControlTypeRole(t *testing.T) {
	expected := map[int32]string{
		50000: "button",
		50002: "checkbox",
		50003: "combobox",
		50004: "textbox",
		50005: "link",
		50007: "listitem",
		50011: "menuitem",
		50013: "radio",
		50015: "slider",
		50016: "spinbutton",
		50019: "tab",
		50020: "text",
		50024: "treeitem",
		50030: "document",
	}
	for id, wantRole := range expected {
		role, keep := uiaControlTypeRole(id)
		if !keep || role != wantRole {
			t.Fatalf("uiaControlTypeRole(%d) = (%q, %v), want (%q, true)", id, role, keep, wantRole)
		}
	}

	for _, pruned := range []int32{50021, 50026, 50032, 50033} {
		if role, keep := uiaControlTypeRole(pruned); keep || role != "" {
			t.Fatalf("expected controlType %d to be pruned, got (%q, %v)", pruned, role, keep)
		}
	}
}

func TestParseWin32HWND(t *testing.T) {
	if got, err := parseWin32HWND("0x1a2b"); err != nil || got != 0x1a2b {
		t.Fatalf("got (%#x, %v), want (0x1a2b, nil)", got, err)
	}
	if got, err := parseWin32HWND("0X00FF"); err != nil || got != 0xff {
		t.Fatalf("got (%#x, %v), want (0xff, nil)", got, err)
	}
	if got, err := parseWin32HWND("12345"); err != nil || got != 12345 {
		t.Fatalf("got (%d, %v), want (12345, nil)", got, err)
	}
	for _, bad := range []string{"", "0", "0x0", "-5", "not-an-hwnd"} {
		if _, err := parseWin32HWND(bad); err == nil {
			t.Fatalf("expected error for invalid HWND %q", bad)
		}
	}
}

func TestFormatSendInputError(t *testing.T) {
	err0 := formatSendInputError(0, 4, errors.New("access is denied"))
	if !strings.Contains(err0.Error(), "UIPI") || !strings.Contains(err0.Error(), "0/4") || !strings.Contains(err0.Error(), "Administrator") {
		t.Fatalf("unexpected zero-inserted error: %v", err0)
	}

	errPartial := formatSendInputError(2, 4, nil)
	if !strings.Contains(errPartial.Error(), "UIPI") || !strings.Contains(errPartial.Error(), "2/4") {
		t.Fatalf("unexpected partial error: %v", errPartial)
	}
}

func TestSwizzleBGRAToRGBA(t *testing.T) {
	src := []byte{0x11, 0x22, 0x33, 0x00, 0xAA, 0xBB, 0xCC, 0x55}
	dst := make([]byte, len(src))
	swizzleBGRAToRGBA(dst, src)
	want := []byte{0x33, 0x22, 0x11, 0xFF, 0xCC, 0xBB, 0xAA, 0xFF}
	if !reflect.DeepEqual(dst, want) {
		t.Fatalf("swizzleBGRAToRGBA mismatch: got %#x, want %#x", dst, want)
	}
}

func TestMatchUIAIdentity(t *testing.T) {
	t.Run("exact runtimeID matches even when moved far", func(t *testing.T) {
		target := uiaElementIdentity{
			runtimeID: []int32{42, 1001, 7},
			role:      "button",
			name:      "Save",
			bounds:    cua.Rect{X: 100, Y: 100, W: 80, H: 30},
		}
		movedBounds := cua.Rect{X: 450, Y: 420, W: 80, H: 30}
		candidates := []uiaElementIdentity{
			{
				runtimeID: []int32{42, 1001, 9},
				role:      "button",
				name:      "Save",
				bounds:    target.bounds,
			},
			{
				runtimeID: []int32{42, 1001, 7},
				role:      "button",
				name:      "Save",
				bounds:    movedBounds,
			},
		}
		got, ok := matchUIAIdentity(target, candidates)
		if !ok || got != movedBounds {
			t.Fatalf("matchUIAIdentity() = (%+v, %v), want (%+v, true)", got, ok, movedBounds)
		}
	})

	t.Run("runtimeID mismatch rejects even with identical role name and coordinates", func(t *testing.T) {
		target := uiaElementIdentity{
			runtimeID:    []int32{42, 1001, 7},
			role:         "button",
			name:         "Submit",
			automationID: "btnSubmit",
			bounds:       cua.Rect{X: 200, Y: 300, W: 100, H: 40},
		}
		candidates := []uiaElementIdentity{
			{
				runtimeID:    []int32{42, 1001, 8},
				role:         "button",
				name:         "Submit",
				automationID: "btnSubmit",
				bounds:       target.bounds,
			},
		}
		if got, ok := matchUIAIdentity(target, candidates); ok {
			t.Fatalf("expected mismatch rejection, got (%+v, true)", got)
		}
	})

	t.Run("empty runtimeID fallback succeeds within 64px and picks closest", func(t *testing.T) {
		target := uiaElementIdentity{
			role:         "button",
			name:         "OK",
			automationID: "okBtn",
			bounds:       cua.Rect{X: 100, Y: 100, W: 40, H: 20},
		}
		farther := cua.Rect{X: 164, Y: 100, W: 40, H: 20} // dx=64, dy=0 -> 64^2 <= 64^2
		closer := cua.Rect{X: 120, Y: 110, W: 40, H: 20}  // dx=20, dy=10
		candidates := []uiaElementIdentity{
			{
				role:         "button",
				name:         "OK",
				automationID: "okBtn",
				bounds:       farther,
			},
			{
				role:         "button",
				name:         "OK",
				automationID: "okBtn",
				bounds:       closer,
			},
		}
		got, ok := matchUIAIdentity(target, candidates)
		if !ok || got != closer {
			t.Fatalf("matchUIAIdentity() = (%+v, %v), want (%+v, true)", got, ok, closer)
		}

		exactBoundary := []uiaElementIdentity{
			{
				role:         "button",
				name:         "OK",
				automationID: "okBtn",
				bounds:       farther,
			},
		}
		if got, ok := matchUIAIdentity(target, exactBoundary); !ok || got != farther {
			t.Fatalf("expected 64px boundary match, got (%+v, %v)", got, ok)
		}
	})

	t.Run("empty runtimeID fallback rejects beyond 64px", func(t *testing.T) {
		target := uiaElementIdentity{
			role:         "button",
			name:         "OK",
			automationID: "okBtn",
			bounds:       cua.Rect{X: 100, Y: 100, W: 40, H: 20},
		}
		candidates := []uiaElementIdentity{
			{
				role:         "button",
				name:         "OK",
				automationID: "okBtn",
				bounds:       cua.Rect{X: 165, Y: 100, W: 40, H: 20}, // dx=65 > 64
			},
			{
				role:         "button",
				name:         "OK",
				automationID: "okBtn",
				bounds:       cua.Rect{X: 146, Y: 146, W: 40, H: 20}, // 46^2 + 46^2 = 4232 > 4096
			},
		}
		if got, ok := matchUIAIdentity(target, candidates); ok {
			t.Fatalf("expected rejection beyond 64px, got (%+v, true)", got)
		}
	})
}

func TestWin32WheelDelta(t *testing.T) {
	tests := []struct {
		name   string
		delta  int
		invert bool
		want   int32
	}{
		{name: "zero vertical", delta: 0, invert: true, want: 0},
		{name: "zero horizontal", delta: 0, invert: false, want: 0},
		{name: "tick 1 vertical", delta: 1, invert: true, want: -120},
		{name: "tick -3 vertical", delta: -3, invert: true, want: 360},
		{name: "pixel 120 vertical", delta: 120, invert: true, want: -120},
		{name: "pixel -240 vertical", delta: -240, invert: true, want: 240},
		{name: "tick 1 horizontal", delta: 1, invert: false, want: 120},
		{name: "tick -3 horizontal", delta: -3, invert: false, want: -360},
		{name: "pixel 120 horizontal", delta: 120, invert: false, want: 120},
		{name: "pixel -240 horizontal", delta: -240, invert: false, want: -240},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := win32WheelDelta(tc.delta, tc.invert); got != tc.want {
				t.Fatalf("win32WheelDelta(%d, %v) = %d, want %d", tc.delta, tc.invert, got, tc.want)
			}
		})
	}
}
