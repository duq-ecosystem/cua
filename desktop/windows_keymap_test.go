package desktop

import (
	"errors"
	"reflect"
	"strings"
	"testing"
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
		{"Ctrl++", []uint16{winVKControl, winVKOEMPlus}},
		{"+", []uint16{winVKOEMPlus}},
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
