//go:build linux

package desktop

import (
	"errors"
	"image"
	"image/color"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/duq-ecosystem/cua"
	"github.com/godbus/dbus/v5"
)

func TestOpenReturnsErrNoDisplayWhenUnsetOrWhitespace(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		env  map[string]string
	}{
		{
			name: "empty_env",
			env:  map[string]string{},
		},
		{
			name: "whitespace_display_and_wayland",
			env: map[string]string{
				"DISPLAY":          "   \t ",
				"WAYLAND_DISPLAY":  "  \n",
				"XDG_SESSION_TYPE": "wayland",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			drv, err := Open(t.TempDir(), func(k string) (string, bool) {
				v, ok := tc.env[k]
				return v, ok
			})
			if !errors.Is(err, ErrNoDisplay) {
				if drv != nil {
					_ = drv.Close()
				}
				t.Fatalf("expected ErrNoDisplay, got drv=%v err=%v", drv, err)
			}
		})
	}
}

func TestATSPINodePruningAndStateDecoding(t *testing.T) {
	t.Parallel()

	mkStates := func(bits ...uint) []uint32 {
		var w uint32
		for _, b := range bits {
			w |= 1 << b
		}
		return []uint32{w}
	}

	t.Run("root_traverses_children_without_emitting", func(t *testing.T) {
		t.Parallel()
		el, keep, traverse := pruneATSPINode(atspiNodeInfo{IsRoot: true})
		if keep || !traverse || el.Role != "" {
			t.Fatalf("unexpected root pruning result: el=%+v keep=%v traverse=%v", el, keep, traverse)
		}
	})

	t.Run("hidden_or_non_showing_skips_subtree", func(t *testing.T) {
		t.Parallel()
		for _, states := range [][]uint32{
			mkStates(atspiStateBitVisible, atspiStateBitEnabled),
			mkStates(atspiStateBitShowing, atspiStateBitEnabled),
			mkStates(atspiStateBitEnabled),
		} {
			_, keep, traverse := pruneATSPINode(atspiNodeInfo{
				Role:     "push button",
				Name:     "Save",
				NActions: 1,
				States:   states,
				Bounds:   cua.Rect{X: 10, Y: 10, W: 80, H: 30},
			})
			if keep || traverse {
				t.Fatalf("expected hidden/non-showing node to skip subtree (states=%v), got keep=%v traverse=%v", states, keep, traverse)
			}
		}
	})

	t.Run("unnamed_layout_containers_pruned_but_children_traversed", func(t *testing.T) {
		t.Parallel()
		containers := []string{
			"panel", "filler", "frame", "window", "application",
			"scroll pane", "viewport", "split pane", "layered pane",
			"grouping", "section", "unknown", "redundant object",
		}
		for _, role := range containers {
			_, keep, traverse := pruneATSPINode(atspiNodeInfo{
				Role:     role,
				Name:     "   ",
				NActions: 0,
				States:   mkStates(atspiStateBitVisible, atspiStateBitShowing, atspiStateBitEnabled),
				Bounds:   cua.Rect{X: 0, Y: 0, W: 400, H: 300},
			})
			if keep || !traverse {
				t.Fatalf("role %q: expected keep=false traverse=true, got keep=%v traverse=%v", role, keep, traverse)
			}
		}
	})

	t.Run("visible_push_button_and_entry_preserved_with_states", func(t *testing.T) {
		t.Parallel()
		btn, keep, traverse := pruneATSPINode(atspiNodeInfo{
			Role:     "push button",
			Name:     "Submit",
			NActions: 1,
			States:   mkStates(atspiStateBitVisible, atspiStateBitShowing, atspiStateBitEnabled, atspiStateBitFocused),
			Bounds:   cua.Rect{X: 20, Y: 30, W: 100, H: 36},
		})
		if !keep || !traverse {
			t.Fatalf("expected push button kept and traversed, got keep=%v traverse=%v", keep, traverse)
		}
		if btn.Role != "button" || btn.Name != "Submit" {
			t.Fatalf("unexpected button element: %+v", btn)
		}
		if !reflect.DeepEqual(btn.States, []string{"focused"}) {
			t.Fatalf("unexpected button states: %v", btn.States)
		}

		entry, keep, traverse := pruneATSPINode(atspiNodeInfo{
			Role:   "entry",
			Name:   "Email",
			Value:  "ada@example.org",
			States: mkStates(atspiStateBitVisible, atspiStateBitShowing, atspiStateBitSelected, atspiStateBitChecked),
			Bounds: cua.Rect{X: 20, Y: 80, W: 240, H: 32},
		})
		if !keep || !traverse {
			t.Fatalf("expected entry kept and traversed, got keep=%v traverse=%v", keep, traverse)
		}
		if entry.Role != "textbox" || entry.Name != "Email" || entry.Value != "ada@example.org" {
			t.Fatalf("unexpected entry element: %+v", entry)
		}
		wantStates := []string{"checked", "selected", "disabled"}
		if !reflect.DeepEqual(entry.States, wantStates) {
			t.Fatalf("expected states %v, got %v", wantStates, entry.States)
		}
	})
}

func TestDecodeX11ZPixmap(t *testing.T) {
	t.Parallel()

	t.Run("32bpp_bgrx_to_rgba", func(t *testing.T) {
		t.Parallel()
		// 2x2 image in BGRX (pad byte 0x00 must become A=255).
		raw := []byte{
			0x10, 0x20, 0x30, 0x00, // (0,0) R=0x30, G=0x20, B=0x10
			0x01, 0x02, 0x03, 0x7f, // (1,0) R=0x03, G=0x02, B=0x01
			0xaa, 0xbb, 0xcc, 0x00, // (0,1) R=0xcc, G=0xbb, B=0xaa
			0xff, 0x80, 0x00, 0x00, // (1,1) R=0x00, G=0x80, B=0xff
		}
		img, err := decodeX11ZPixmap(raw, 2, 2, 32)
		if err != nil {
			t.Fatalf("decodeX11ZPixmap 32bpp failed: %v", err)
		}
		assertPixelRGBA(t, img, 0, 0, color.RGBA{R: 0x30, G: 0x20, B: 0x10, A: 0xff})
		assertPixelRGBA(t, img, 1, 0, color.RGBA{R: 0x03, G: 0x02, B: 0x01, A: 0xff})
		assertPixelRGBA(t, img, 0, 1, color.RGBA{R: 0xcc, G: 0xbb, B: 0xaa, A: 0xff})
		assertPixelRGBA(t, img, 1, 1, color.RGBA{R: 0x00, G: 0x80, B: 0xff, A: 0xff})
	})

	t.Run("24bpp_bgr_tight_and_padded", func(t *testing.T) {
		t.Parallel()
		tight := []byte{
			0x11, 0x22, 0x33, 0x44, 0x55, 0x66,
			0x77, 0x88, 0x99, 0xaa, 0xbb, 0xcc,
		}
		img, err := decodeX11ZPixmap(tight, 2, 2, 24)
		if err != nil {
			t.Fatalf("decodeX11ZPixmap 24bpp tight failed: %v", err)
		}
		assertPixelRGBA(t, img, 0, 0, color.RGBA{R: 0x33, G: 0x22, B: 0x11, A: 0xff})
		assertPixelRGBA(t, img, 1, 1, color.RGBA{R: 0xcc, G: 0xbb, B: 0xaa, A: 0xff})

		// 2x2 at 24bpp padded to 4-byte scanline boundary (8 bytes per row).
		padded := []byte{
			0x11, 0x22, 0x33, 0x44, 0x55, 0x66, 0x00, 0x00,
			0x77, 0x88, 0x99, 0xaa, 0xbb, 0xcc, 0x00, 0x00,
		}
		imgPadded, err := decodeX11ZPixmap(padded, 2, 2, 24)
		if err != nil {
			t.Fatalf("decodeX11ZPixmap 24bpp padded failed: %v", err)
		}
		assertPixelRGBA(t, imgPadded, 0, 1, color.RGBA{R: 0x99, G: 0x88, B: 0x77, A: 0xff})
		assertPixelRGBA(t, imgPadded, 1, 1, color.RGBA{R: 0xcc, G: 0xbb, B: 0xaa, A: 0xff})
	})

	t.Run("validation_errors", func(t *testing.T) {
		t.Parallel()
		if _, err := decodeX11ZPixmap([]byte{1, 2, 3, 4}, 0, 1, 32); err == nil {
			t.Fatal("expected error for zero width")
		}
		if _, err := decodeX11ZPixmap([]byte{1, 2, 3, 4}, 1, 1, 16); err == nil {
			t.Fatal("expected error for unsupported 16bpp")
		}
		if _, err := decodeX11ZPixmap([]byte{1, 2, 3}, 1, 1, 32); err == nil {
			t.Fatal("expected error for truncated buffer")
		}
	})
}

func TestKeysymAndChordParsing(t *testing.T) {
	t.Parallel()

	chordCases := []struct {
		input    string
		wantMods []uint32
		wantSym  uint32
	}{
		{"Ctrl+a", []uint32{keysymControlL}, uint32('a')},
		{"Ctrl+C", []uint32{keysymControlL}, uint32('c')},
		{"Ctrl+Shift+T", []uint32{keysymControlL, keysymShiftL}, uint32('t')},
		{"T", nil, uint32('T')},
		{"Alt+F4", []uint32{keysymAltL}, keysymF1 + 3},
		{"Super+d", []uint32{keysymSuperL}, uint32('d')},
		{"Return", nil, keysymReturn},
		{"Enter", nil, keysymReturn},
		{"BackSpace", nil, keysymBackSpace},
		{"ArrowDown", nil, keysymDown},
		{"Tab", nil, keysymTab},
		{"Escape", nil, keysymEscape},
		{"Delete", nil, keysymDelete},
		{"PageUp", nil, keysymPageUp},
		{"F12", nil, keysymF1 + 11},
		{"Ctrl++", []uint32{keysymControlL}, uint32('+')},
		{"+", nil, uint32('+')},
		{" ", nil, keysymSpace},
	}

	for _, tc := range chordCases {
		mods, sym, err := parseKeyChord(tc.input)
		if err != nil {
			t.Fatalf("parseKeyChord(%q) unexpected error: %v", tc.input, err)
		}
		if !reflect.DeepEqual(mods, tc.wantMods) || sym != tc.wantSym {
			t.Fatalf("parseKeyChord(%q) = (%#x, %#x), want (%#x, %#x)", tc.input, mods, sym, tc.wantMods, tc.wantSym)
		}
	}

	if _, _, err := parseKeyChord(""); err == nil {
		t.Fatal("expected error for empty key")
	}
	if _, _, err := parseKeyChord("Ctrl+"); err == nil {
		t.Fatal("expected error for trailing plus without target key")
	}
	if _, _, err := parseKeyChord("BogusMod+a"); err == nil {
		t.Fatal("expected error for unknown modifier")
	}
	if _, _, err := parseKeyChord("Ctrl+UnknownKeyName"); err == nil {
		t.Fatal("expected error for unknown target key")
	}

	// ASCII & Unicode rune-to-keysym encoding.
	if got := runeToKeysym('A'); got != uint32('A') {
		t.Fatalf("runeToKeysym('A') = %#x, want %#x", got, uint32('A'))
	}
	if got := runeToKeysym('é'); got != uint32('é') {
		t.Fatalf("runeToKeysym('é') = %#x, want %#x", got, uint32('é'))
	}
	if got, want := runeToKeysym('€'), uint32(0x01000000|uint32('€')); got != want {
		t.Fatalf("runeToKeysym('€') = %#x, want %#x", got, want)
	}
	if got, want := runeToKeysym('🚀'), uint32(0x01000000|uint32('🚀')); got != want {
		t.Fatalf("runeToKeysym('🚀') = %#x, want %#x", got, want)
	}
	if got, want := textToKeysyms("a\r\nb\tc"), []uint32{'a', keysymReturn, 'b', keysymTab, 'c'}; !reflect.DeepEqual(got, want) {
		t.Fatalf("textToKeysyms = %#x, want %#x", got, want)
	}
}

func TestWaylandRestoreTokenPortalPathAndFileURI(t *testing.T) {
	t.Parallel()

	t.Run("restore_token_atomic_roundtrip", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		if got := loadWaylandRestoreToken(dir); got != "" {
			t.Fatalf("expected empty token initially, got %q", got)
		}
		if err := saveWaylandRestoreToken(dir, "tok-abc-123"); err != nil {
			t.Fatalf("saveWaylandRestoreToken failed: %v", err)
		}
		if got := loadWaylandRestoreToken(dir); got != "tok-abc-123" {
			t.Fatalf("loaded token = %q, want %q", got, "tok-abc-123")
		}

		// Overwrite atomically and confirm permissions are 0600.
		if err := saveWaylandRestoreToken(dir, "tok-def-456"); err != nil {
			t.Fatalf("overwrite saveWaylandRestoreToken failed: %v", err)
		}
		if got := loadWaylandRestoreToken(dir); got != "tok-def-456" {
			t.Fatalf("reloaded token = %q, want %q", got, "tok-def-456")
		}
		info, err := os.Stat(filepath.Join(dir, restoreTokenFilename))
		if err != nil {
			t.Fatalf("stat restore token file: %v", err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Fatalf("expected 0600 permissions, got %#o", perm)
		}
	})

	t.Run("portal_sender_sanitization_and_request_path", func(t *testing.T) {
		t.Parallel()
		if got := sanitizePortalSender(":1.42"); got != "1_42" {
			t.Fatalf("sanitizePortalSender(:1.42) = %q, want 1_42", got)
		}
		want := dbus.ObjectPath("/org/freedesktop/portal/desktop/request/1_42/cua_1_9")
		if got := portalRequestPath(":1.42", "cua_1_9"); got != want {
			t.Fatalf("portalRequestPath = %q, want %q", got, want)
		}
	})

	t.Run("file_uri_parsing", func(t *testing.T) {
		t.Parallel()
		p, err := parseFileURI("file:///tmp/shot%20one.png")
		if err != nil || p != "/tmp/shot one.png" {
			t.Fatalf("parseFileURI percent-encoded = (%q, %v)", p, err)
		}
		p, err = parseFileURI("file://localhost/tmp/shot.png")
		if err != nil || p != "/tmp/shot.png" {
			t.Fatalf("parseFileURI localhost = (%q, %v)", p, err)
		}
		if _, err := parseFileURI("https://example.com/shot.png"); err == nil {
			t.Fatal("expected error for non-file URI scheme")
		}
		if _, err := parseFileURI("file://remotehost/tmp/shot.png"); err == nil {
			t.Fatal("expected error for non-local host in file URI")
		}
	})
}

func assertPixelRGBA(t *testing.T, img *image.RGBA, x, y int, want color.RGBA) {
	t.Helper()
	got := img.RGBAAt(x, y)
	if got != want {
		t.Fatalf("pixel (%d,%d) = %+v, want %+v", x, y, got, want)
	}
}
