//go:build linux

package desktop

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"io"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/duq-ecosystem/cua"
	"github.com/godbus/dbus/v5"
	"github.com/jezek/xgb"
	"github.com/jezek/xgb/xproto"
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

	// Pin official Freedesktop AtspiStateType enum values.
	if atspiStateBitActive != 1 || atspiStateBitChecked != 4 || atspiStateBitEnabled != 8 ||
		atspiStateBitFocused != 12 || atspiStateBitSelected != 23 || atspiStateBitSensitive != 24 ||
		atspiStateBitShowing != 25 || atspiStateBitVisible != 30 {
		t.Fatalf("AT-SPI2 state bit constants drifted from Freedesktop AtspiStateType spec")
	}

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
			"grouping", "section", "generic", "unknown", "redundant object",
		}
		for _, role := range containers {
			for _, nActions := range []int{0, 2} {
				_, keep, traverse := pruneATSPINode(atspiNodeInfo{
					Role:     role,
					Name:     "   ",
					NActions: nActions,
					States:   mkStates(atspiStateBitVisible, atspiStateBitShowing, atspiStateBitEnabled),
					Bounds:   cua.Rect{X: 0, Y: 0, W: 400, H: 300},
				})
				if keep || !traverse {
					t.Fatalf("role %q (nActions=%d): expected keep=false traverse=true, got keep=%v traverse=%v", role, nActions, keep, traverse)
				}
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
		{"Ctrl+plus", []uint32{keysymControlL}, uint32('+')},
		{"Control+comma", []uint32{keysymControlL}, uint32(',')},
		{"Ctrl+Shift+period", []uint32{keysymControlL, keysymShiftL}, uint32('.')},
		{"Ctrl+dot", []uint32{keysymControlL}, uint32('.')},
		{"Ctrl+slash", []uint32{keysymControlL}, uint32('/')},
		{"Ctrl+backslash", []uint32{keysymControlL}, uint32('\\')},
		{"Ctrl+semicolon", []uint32{keysymControlL}, uint32(';')},
		{"Ctrl+colon", []uint32{keysymControlL}, uint32(':')},
		{"Ctrl+apostrophe", []uint32{keysymControlL}, uint32('\'')},
		{"Ctrl+quote", []uint32{keysymControlL}, uint32('\'')},
		{"Ctrl+quotedbl", []uint32{keysymControlL}, uint32('"')},
		{"Ctrl+bracketleft", []uint32{keysymControlL}, uint32('[')},
		{"Ctrl+bracketright", []uint32{keysymControlL}, uint32(']')},
		{"Ctrl+braceleft", []uint32{keysymControlL}, uint32('{')},
		{"Ctrl+braceright", []uint32{keysymControlL}, uint32('}')},
		{"Ctrl+minus", []uint32{keysymControlL}, uint32('-')},
		{"Ctrl+subtract", []uint32{keysymControlL}, uint32('-')},
		{"Ctrl+underscore", []uint32{keysymControlL}, uint32('_')},
		{"Ctrl+equal", []uint32{keysymControlL}, uint32('=')},
		{"Ctrl+equals", []uint32{keysymControlL}, uint32('=')},
		{"Ctrl+grave", []uint32{keysymControlL}, uint32('`')},
		{"Ctrl+backquote", []uint32{keysymControlL}, uint32('`')},
		{"Ctrl+asciitilde", []uint32{keysymControlL}, uint32('~')},
		{"Ctrl+tilde", []uint32{keysymControlL}, uint32('~')},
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
	if got, want := runeToKeysym('€'), 0x01000000|uint32('€'); got != want {
		t.Fatalf("runeToKeysym('€') = %#x, want %#x", got, want)
	}
	if got, want := runeToKeysym('🚀'), 0x01000000|uint32('🚀'); got != want {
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

func TestX11ScratchKeycodePoolRotationAndRestore(t *testing.T) {
	t.Parallel()

	t.Run("skips_evdev_reserved_keycode_8_indexes_multiple_xkb_groups_rotates_and_restores", func(t *testing.T) {
		t.Parallel()

		const (
			minKC = xproto.Keycode(8)
			maxKC = xproto.Keycode(18)
			perKC = 4
		)
		// Keycode 8 is empty (must be skipped because evdev assigns no XKB key name to 8);
		// Keycodes 9..10 have dual-group bindings (Group 0: a/b, Group 1: Cyrillic ef/yeru);
		// Keycodes 11..18 (8 keycodes) are unused and form the scratch pool.
		keysyms := make([]xproto.Keysym, (int(maxKC)-int(minKC)+1)*perKC)
		keysyms[1*perKC+0] = 'a'
		keysyms[1*perKC+1] = 'A'
		keysyms[1*perKC+2] = 0x06c6 // Cyrillic_ef in Group 1
		keysyms[1*perKC+3] = 0x06e6
		keysyms[2*perKC+0] = 'b'
		keysyms[2*perKC+1] = 'B'
		keysyms[2*perKC+2] = 0x06d9 // Cyrillic_yeru in Group 1
		keysyms[2*perKC+3] = 0x06f9

		groups, pool := buildX11Keymaps(minKC, maxKC, perKC, keysyms)
		if len(pool.pool) != 8 || pool.pool[0] != 11 {
			t.Fatalf("expected pool [11..18] skipping kc=8, got %v", pool.pool)
		}
		// Mutate input slice after build to verify origRows were cloned.
		keysyms[3*perKC] = 0xdeadbeef

		if len(groups) != 2 {
			t.Fatalf("expected 2 XKB group maps for perKC=4, got %d", len(groups))
		}
		if b0, ok := groups[0]['a']; !ok || b0.keycode != 9 || b0.shift {
			t.Fatalf("expected 'a' on kc=9 in group 0, got (%+v, %v)", b0, ok)
		}
		if _, ok := groups[1]['a']; ok {
			t.Fatal("did not expect 'a' in group 1 where kc=9 maps to Cyrillic_ef")
		}
		if b1, ok := groups[1][0x06c6]; !ok || b1.keycode != 9 || b1.shift {
			t.Fatalf("expected Cyrillic_ef on kc=9 in group 1, got (%+v, %v)", b1, ok)
		}

		type mapOp struct {
			kind  string
			kc    xproto.Keycode
			perKC int
			row   []xproto.Keysym
		}
		var ops []mapOp
		changeFn := func(kc xproto.Keycode, width int, row []xproto.Keysym) error {
			ops = append(ops, mapOp{
				kind:  "remap",
				kc:    kc,
				perKC: width,
				row:   append([]xproto.Keysym(nil), row...),
			})
			return nil
		}
		syncFn := func() {
			ops = append(ops, mapOp{kind: "sync"})
		}
		drainFn := func(context.Context) error {
			ops = append(ops, mapOp{kind: "drain"})
			return nil
		}

		// "Привет мир 🚀" has 12 runes and 9 unique unmapped runes:
		// П, р, и, в, е, т, ' ', м, 🚀 (with repeats for и, р, ' ').
		syms := textToKeysyms("Привет мир 🚀")
		gotKCs := make([]xproto.Keycode, len(syms))
		for i, rawSym := range syms {
			binding, err := pool.resolve(context.Background(), xproto.Keysym(rawSym), changeFn, syncFn, drainFn)
			if err != nil {
				t.Fatalf("resolve(%#x) unexpected error: %v", rawSym, err)
			}
			if binding.shift {
				t.Fatalf("expected shift=false for dynamic binding, got %+v", binding)
			}
			gotKCs[i] = binding.keycode
		}

		// First 8 unique runes map to pool[0..7] = 11..18; repeated и(2)->idx8, р(1)->idx9, ' '(6)->idx10
		// must reuse their existing keycodes; 9th unique rune 🚀(idx11) wraps to pool[0] = 11.
		wantKCs := []xproto.Keycode{11, 12, 13, 14, 15, 16, 17, 18, 13, 12, 17, 11}
		if !reflect.DeepEqual(gotKCs, wantKCs) {
			t.Fatalf("resolved keycodes = %v, want %v", gotKCs, wantKCs)
		}

		// Expected ops:
		// 8 initial remaps (each remap + sync = 16 ops),
		// 0 ops for the 3 repeated runes,
		// 1 pre-reuse sync + 1 drain + 1 remap + 1 post-remap sync for 🚀 (4 ops) => 20 ops total.
		if len(ops) != 20 {
			t.Fatalf("expected 20 map/sync/drain ops, got %d: %+v", len(ops), ops)
		}
		if ops[16].kind != "sync" || ops[17].kind != "drain" || ops[18].kind != "remap" || ops[18].kc != 11 || ops[19].kind != "sync" {
			t.Fatalf("expected pre-reuse sync+drain before overwriting slot 11, got ops[16:]=%+v", ops[16:])
		}
		wantRocketSym := xproto.Keysym(runeToKeysym('🚀'))
		wantRocketRow := []xproto.Keysym{wantRocketSym, wantRocketSym, wantRocketSym, wantRocketSym}
		if ops[18].perKC != perKC || !reflect.DeepEqual(ops[18].row, wantRocketRow) {
			t.Fatalf("unexpected remap row for 🚀: perKC=%d row=%#x, want perKC=%d row=%#x", ops[18].perKC, ops[18].row, perKC, wantRocketRow)
		}

		// Close-time restoration restores all 8 modified keycodes with exact perKC zero rows and 1 trailing sync.
		ops = nil
		pool.restore(changeFn, syncFn)
		if len(ops) != 9 {
			t.Fatalf("expected 8 restores + 1 sync (9 ops), got %d: %+v", len(ops), ops)
		}
		wantZeroRow := make([]xproto.Keysym, perKC)
		for i := range 8 {
			wantKC := xproto.Keycode(11 + i)
			if ops[i].kind != "remap" || ops[i].kc != wantKC || ops[i].perKC != perKC || !reflect.DeepEqual(ops[i].row, wantZeroRow) {
				t.Fatalf("restore op[%d] = %+v, want remap kc=%d perKC=%d row=%v", i, ops[i], wantKC, perKC, wantZeroRow)
			}
		}
		if ops[8].kind != "sync" {
			t.Fatalf("expected single trailing sync after restore, got %+v", ops[8])
		}
		if len(pool.modified) != 0 {
			t.Fatalf("expected modified map cleared after restore, got %+v", pool.modified)
		}

		// Second restore must be a complete no-op.
		ops = nil
		pool.restore(changeFn, syncFn)
		if len(ops) != 0 {
			t.Fatalf("expected second restore to be no-op, got %+v", ops)
		}
	})

	t.Run("propagates_ChangeKeyboardMapping_error_and_falls_back_to_maxKC", func(t *testing.T) {
		t.Parallel()

		const (
			minKC = xproto.Keycode(8)
			maxKC = xproto.Keycode(10)
			perKC = 4
		)
		keysyms := []xproto.Keysym{
			'a', 'A', 0, 0,
			'b', 'B', 0, 0,
			0x1111, 0x2222, 0x3333, 0x4444,
		}
		_, pool := buildX11Keymap(minKC, maxKC, perKC, keysyms)
		if !reflect.DeepEqual(pool.pool, []xproto.Keycode{maxKC}) {
			t.Fatalf("expected fallback pool [%d], got %v", maxKC, pool.pool)
		}

		badValErr := errors.New("BadValue")
		if _, err := pool.resolve(context.Background(), xproto.Keysym(runeToKeysym('🚀')), func(xproto.Keycode, int, []xproto.Keysym) error {
			return badValErr
		}, nil, nil); !errors.Is(err, badValErr) {
			t.Fatalf("expected BadValue error propagation, got %v", err)
		}
		if _, cached := pool.symToKC[xproto.Keysym(runeToKeysym('🚀'))]; cached {
			t.Fatal("failed remap must not cache keysym in symToKC")
		}

		var restoredRow []xproto.Keysym
		var restoredKC xproto.Keycode
		syncCount := 0
		changeFn := func(kc xproto.Keycode, _ int, row []xproto.Keysym) error {
			restoredKC = kc
			restoredRow = append([]xproto.Keysym(nil), row...)
			return nil
		}
		syncFn := func() { syncCount++ }

		binding, err := pool.resolve(context.Background(), xproto.Keysym(runeToKeysym('🚀')), changeFn, syncFn, nil)
		if err != nil || binding.keycode != maxKC {
			t.Fatalf("resolve on fallback pool = (%+v, %v), want keycode %d", binding, err, maxKC)
		}

		syncCount = 0
		pool.restore(changeFn, syncFn)
		wantOrig := []xproto.Keysym{0x1111, 0x2222, 0x3333, 0x4444}
		if restoredKC != maxKC || !reflect.DeepEqual(restoredRow, wantOrig) || syncCount != 1 {
			t.Fatalf("fallback restore = (kc=%d, row=%#x, syncs=%d), want (kc=%d, row=%#x, syncs=1)",
				restoredKC, restoredRow, syncCount, maxKC, wantOrig)
		}
	})
}

func TestMatchATSPIWindowDisambiguatesOverlappingWindows(t *testing.T) {
	t.Parallel()

	t.Run("prefers_matching_title_and_app_over_occluded_background_window", func(t *testing.T) {
		t.Parallel()

		target := Window{
			ID:     "0x2a00003",
			Title:  "Inbox - Mozilla Firefox",
			App:    "firefox",
			Bounds: cua.Rect{X: 100, Y: 80, W: 1200, H: 800},
		}
		candidates := []Window{
			{
				ID:     "atspi::1.10:/org/a11y/atspi/accessible/1",
				Title:  "Terminal - bash",
				App:    "gnome-terminal-server",
				Bounds: cua.Rect{X: 100, Y: 80, W: 1200, H: 800}, // exact same coordinates, occluded behind target
			},
			{
				ID:     "atspi::1.22:/org/a11y/atspi/accessible/9",
				Title:  "Inbox - Mozilla Firefox",
				App:    "Firefox",
				Bounds: cua.Rect{X: 108, Y: 88, W: 1184, H: 784}, // CSD frame inset
			},
		}

		got, ok := matchATSPIWindow(target, candidates)
		if !ok || got != "atspi::1.22:/org/a11y/atspi/accessible/9" {
			t.Fatalf("matchATSPIWindow = (%q, %v), want firefox AT-SPI2 window", got, ok)
		}
	})

	t.Run("falls_back_to_tight_geometry_when_title_and_app_empty", func(t *testing.T) {
		t.Parallel()

		target := Window{
			ID:     "0x100",
			Bounds: cua.Rect{X: 50, Y: 60, W: 600, H: 400},
		}
		candidates := []Window{
			{
				ID:     "atspi::1.30:/org/a11y/atspi/accessible/2",
				Bounds: cua.Rect{X: 54, Y: 84, W: 592, H: 372}, // edgeDiff = 4+24+8+28 = 64 <= 128
			},
			{
				ID:     "atspi::1.31:/org/a11y/atspi/accessible/3",
				Bounds: cua.Rect{X: 50, Y: 60, W: 900, H: 700}, // edgeDiff = 600 > 128
			},
		}

		got, ok := matchATSPIWindow(target, candidates)
		if !ok || got != "atspi::1.30:/org/a11y/atspi/accessible/2" {
			t.Fatalf("matchATSPIWindow tight geometry = (%q, %v)", got, ok)
		}
	})

	t.Run("rejects_non_intersecting_or_unrelated_loose_candidates", func(t *testing.T) {
		t.Parallel()

		target := Window{
			ID:     "0x200",
			Title:  "Editor",
			App:    "gedit",
			Bounds: cua.Rect{X: 10, Y: 10, W: 400, H: 300},
		}
		candidates := []Window{
			{
				ID:     "",
				Title:  "Editor",
				App:    "gedit",
				Bounds: cua.Rect{X: 10, Y: 10, W: 400, H: 300},
			},
			{
				ID:     "atspi::1.40:/org/a11y/atspi/accessible/4",
				Title:  "Editor",
				App:    "gedit",
				Bounds: cua.Rect{X: 600, Y: 600, W: 400, H: 300}, // disjoint
			},
			{
				ID:     "atspi::1.41:/org/a11y/atspi/accessible/5",
				Title:  "",
				App:    "",
				Bounds: cua.Rect{X: 10, Y: 10, W: 800, H: 600}, // edgeDiff = 700 > 128, no meta match
			},
		}

		if got, ok := matchATSPIWindow(target, candidates); ok || got != "" {
			t.Fatalf("expected no match, got (%q, %v)", got, ok)
		}

		// Two distinct maximized apps sharing identical bounds must not cross-match when neither title nor app matches.
		maxTarget := Window{
			ID:     "0x400",
			Title:  "Messenger Chat",
			App:    "Messenger",
			Bounds: cua.Rect{X: 0, Y: 0, W: 1920, H: 1080},
		}
		maxOther := []Window{
			{
				ID:     "atspi::1.99:/org/a11y/atspi/accessible/1",
				Title:  "Code Workspace",
				App:    "Editor",
				Bounds: cua.Rect{X: 0, Y: 0, W: 1920, H: 1080},
			},
		}
		if got, ok := matchATSPIWindow(maxTarget, maxOther); ok || got != "" {
			t.Fatalf("expected no cross-match between conflicting maximized apps, got (%q, %v)", got, ok)
		}
		if !isATSPITopLevelWindowRole("filler", "Main Window") || isATSPITopLevelWindowRole("filler", "") {
			t.Fatal("expected titled Qt filler top-level role accepted and untitled filler rejected")
		}
	})
}

func TestLinuxWaitSettleFallbackUsesWindowDigest(t *testing.T) {
	t.Parallel()

	display := &fakePlatformBackend{
		windows: []Window{
			{ID: "0x1", Title: "Alpha", Focused: true, Bounds: cua.Rect{X: 0, Y: 0, W: 800, H: 600}},
		},
	}
	b := &linuxBackend{
		display: display,
		atspi: newATSPIClient(func(k string) (string, bool) {
			if k == "AT_SPI_BUS_ADDRESS" {
				return "unix:path=/nonexistent/atspi-test-bus.sock", true
			}
			return "", false
		}),
	}

	d1, err := b.windowDigest(context.Background())
	if err != nil {
		t.Fatalf("windowDigest failed: %v", err)
	}
	display.windows[0].Title = "Beta"
	d2, err := b.windowDigest(context.Background())
	if err != nil {
		t.Fatalf("windowDigest after change failed: %v", err)
	}
	if d1 == d2 {
		t.Fatal("expected windowDigest to change when window title changes")
	}

	if err := b.WaitSettle(context.Background(), "0x1", 40*time.Millisecond); err != nil {
		t.Fatalf("WaitSettle fallback failed: %v", err)
	}
}

func TestATSPISupportsInterfaceIntrospection(t *testing.T) {
	t.Parallel()

	// Empty GetInterfaces falls back cleanly for minimal D-Bus stubs.
	if !atspiSupportsInterface(nil, atspiIfaceAction) {
		t.Fatal("expected nil interfaces to allow fallback query")
	}
	// Non-empty GetInterfaces gates Action/Value/Text queries so GTK atk-bridge never asserts on non-action containers.
	containerIfaces := []string{atspiIfaceAccessible, atspiIfaceComponent}
	if atspiSupportsInterface(containerIfaces, atspiIfaceAction) {
		t.Fatal("expected container without Action interface to skip NActions query")
	}
	if !atspiSupportsInterface(containerIfaces, atspiIfaceComponent) {
		t.Fatal("expected container with Component interface to allow GetExtents query")
	}
}

func TestX11EWMHWindowFiltering(t *testing.T) {
	t.Parallel()

	const (
		atomNormal       = xproto.Atom(10)
		atomDialog       = xproto.Atom(11)
		atomVendorPrefix = xproto.Atom(12)
		atomDesktop      = xproto.Atom(20)
		atomDock         = xproto.Atom(21)
		atomTooltip      = xproto.Atom(22)
		atomNotify       = xproto.Atom(23)
		atomSplash       = xproto.Atom(24)
		atomDropdown     = xproto.Atom(25)
		atomPopupMenu    = xproto.Atom(26)
		atomCombo        = xproto.Atom(27)
		atomDND          = xproto.Atom(28)
		atomUtility      = xproto.Atom(29)

		stateHidden      = xproto.Atom(40)
		stateSkipTaskbar = xproto.Atom(41)
		stateSkipPager   = xproto.Atom(42)
		stateAbove       = xproto.Atom(43)
	)

	filter := ewmhFilterAtoms{
		typeDesktop:      atomDesktop,
		typeDock:         atomDock,
		typeTooltip:      atomTooltip,
		typeNotify:       atomNotify,
		typeSplash:       atomSplash,
		typeDropdown:     atomDropdown,
		typePopupMenu:    atomPopupMenu,
		typeCombo:        atomCombo,
		typeDND:          atomDND,
		typeUtility:      atomUtility,
		stateHidden:      stateHidden,
		stateSkipTaskbar: stateSkipTaskbar,
		stateSkipPager:   stateSkipPager,
	}

	cases := []struct {
		name     string
		mapState byte
		winClass uint16
		types    []xproto.Atom
		states   []xproto.Atom
		focused  bool
		want     bool
	}{
		{
			name:     "normal_app_window",
			mapState: xproto.MapStateViewable,
			winClass: xproto.WindowClassInputOutput,
			types:    []xproto.Atom{atomNormal},
			want:     true,
		},
		{
			name:     "dialog_window_without_state",
			mapState: xproto.MapStateViewable,
			winClass: xproto.WindowClassInputOutput,
			types:    []xproto.Atom{atomDialog},
			want:     true,
		},
		{
			name:     "vendor_extension_prefix_with_normal_fallback",
			mapState: xproto.MapStateViewable,
			winClass: xproto.WindowClassInputOutput,
			types:    []xproto.Atom{atomVendorPrefix, atomNormal},
			want:     true,
		},
		{
			name:     "unmapped_window_in_net_client_list",
			mapState: xproto.MapStateUnmapped,
			winClass: xproto.WindowClassInputOutput,
			types:    []xproto.Atom{atomNormal},
			want:     false,
		},
		{
			name:     "input_only_helper_window",
			mapState: xproto.MapStateViewable,
			winClass: xproto.WindowClassInputOnly,
			types:    []xproto.Atom{atomNormal},
			want:     false,
		},
		{
			name:     "minimized_hidden_window",
			mapState: xproto.MapStateViewable,
			winClass: xproto.WindowClassInputOutput,
			types:    []xproto.Atom{atomNormal},
			states:   []xproto.Atom{stateHidden},
			focused:  true,
			want:     false,
		},
		{
			name:     "desktop_icons_wallpaper_layer",
			mapState: xproto.MapStateViewable,
			winClass: xproto.WindowClassInputOutput,
			types:    []xproto.Atom{atomDesktop},
			states:   []xproto.Atom{stateSkipTaskbar, stateSkipPager},
			want:     false,
		},
		{
			name:     "dock_panel",
			mapState: xproto.MapStateViewable,
			winClass: xproto.WindowClassInputOutput,
			types:    []xproto.Atom{atomDock},
			focused:  true,
			want:     false,
		},
		{
			name:     "tooltip_notification_splash_menus_combo_dnd_excluded",
			mapState: xproto.MapStateViewable,
			winClass: xproto.WindowClassInputOutput,
			types:    []xproto.Atom{atomTooltip},
			want:     false,
		},
		{
			name:     "notification_excluded",
			mapState: xproto.MapStateViewable,
			winClass: xproto.WindowClassInputOutput,
			types:    []xproto.Atom{atomNotify},
			want:     false,
		},
		{
			name:     "splash_excluded",
			mapState: xproto.MapStateViewable,
			winClass: xproto.WindowClassInputOutput,
			types:    []xproto.Atom{atomSplash},
			want:     false,
		},
		{
			name:     "dropdown_popup_combo_dnd_excluded",
			mapState: xproto.MapStateViewable,
			winClass: xproto.WindowClassInputOutput,
			types:    []xproto.Atom{atomPopupMenu},
			want:     false,
		},
		{
			name:     "utility_with_skip_taskbar_unfocused_excluded",
			mapState: xproto.MapStateViewable,
			winClass: xproto.WindowClassInputOutput,
			types:    []xproto.Atom{atomUtility},
			states:   []xproto.Atom{stateSkipTaskbar},
			focused:  false,
			want:     false,
		},
		{
			name:     "utility_with_skip_taskbar_when_active_included",
			mapState: xproto.MapStateViewable,
			winClass: xproto.WindowClassInputOutput,
			types:    []xproto.Atom{atomUtility},
			states:   []xproto.Atom{stateSkipTaskbar},
			focused:  true,
			want:     true,
		},
		{
			name:     "floating_overlay_with_skip_taskbar_and_skip_pager_unfocused_excluded",
			mapState: xproto.MapStateViewable,
			winClass: xproto.WindowClassInputOutput,
			types:    []xproto.Atom{atomNormal},
			states:   []xproto.Atom{stateSkipTaskbar, stateSkipPager, stateAbove},
			focused:  false,
			want:     false,
		},
		{
			name:     "floating_overlay_when_explicitly_active_included",
			mapState: xproto.MapStateViewable,
			winClass: xproto.WindowClassInputOutput,
			types:    []xproto.Atom{atomNormal},
			states:   []xproto.Atom{stateSkipTaskbar, stateSkipPager, stateAbove},
			focused:  true,
			want:     true,
		},
		{
			name:     "normal_window_with_only_skip_taskbar_included",
			mapState: xproto.MapStateViewable,
			winClass: xproto.WindowClassInputOutput,
			types:    []xproto.Atom{atomNormal},
			states:   []xproto.Atom{stateSkipTaskbar},
			focused:  false,
			want:     true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := filter.shouldIncludeWindow(tc.mapState, tc.winClass, tc.types, tc.states, tc.focused)
			if got != tc.want {
				t.Fatalf("shouldIncludeWindow() = %v, want %v", got, tc.want)
			}
		})
	}
}

type statefulA11yBus struct {
	mu                  sync.Mutex
	addr                string
	isEnabled           bool
	screenReaderEnabled bool
	onScreenReaderTrue  func()
}

func (b *statefulA11yBus) GetAddress() (string, *dbus.Error) {
	return b.addr, nil
}

func (b *statefulA11yBus) Get(iface, prop string) (dbus.Variant, *dbus.Error) {
	if iface != "org.a11y.Status" {
		return dbus.Variant{}, dbus.NewError("org.freedesktop.DBus.Error.UnknownInterface", []any{iface})
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	switch prop {
	case "IsEnabled":
		return dbus.MakeVariant(b.isEnabled), nil
	case "ScreenReaderEnabled":
		return dbus.MakeVariant(b.screenReaderEnabled), nil
	default:
		return dbus.Variant{}, dbus.NewError("org.freedesktop.DBus.Error.UnknownProperty", []any{prop})
	}
}

func (b *statefulA11yBus) Set(iface, prop string, val dbus.Variant) *dbus.Error {
	if iface != "org.a11y.Status" {
		return dbus.NewError("org.freedesktop.DBus.Error.UnknownInterface", []any{iface})
	}
	v, ok := val.Value().(bool)
	if !ok {
		return dbus.NewError("org.freedesktop.DBus.Error.InvalidArgs", []any{prop})
	}
	var cb func()
	b.mu.Lock()
	switch prop {
	case "IsEnabled":
		b.isEnabled = v
	case "ScreenReaderEnabled":
		was := b.screenReaderEnabled
		b.screenReaderEnabled = v
		if !was && v {
			cb = b.onScreenReaderTrue
		}
	default:
		b.mu.Unlock()
		return dbus.NewError("org.freedesktop.DBus.Error.UnknownProperty", []any{prop})
	}
	b.mu.Unlock()
	if cb != nil {
		cb()
	}
	return nil
}

func (b *statefulA11yBus) snapshotStatus() (isEnabled, screenReader bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.isEnabled, b.screenReaderEnabled
}

type dynamicATSPINode struct {
	mu       sync.Mutex
	role     string
	name     string
	ifaces   []string
	states   []uint32
	bounds   atspiExtents
	children []atspiObjRef
}

func (n *dynamicATSPINode) GetInterfaces() ([]string, *dbus.Error) { return n.ifaces, nil }
func (n *dynamicATSPINode) GetRoleName() (string, *dbus.Error)     { return n.role, nil }
func (n *dynamicATSPINode) GetState() ([]uint32, *dbus.Error)      { return n.states, nil }
func (n *dynamicATSPINode) GetExtents(_ uint32) (atspiExtents, *dbus.Error) {
	return n.bounds, nil
}
func (n *dynamicATSPINode) GetChildren() ([]atspiObjRef, *dbus.Error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	out := make([]atspiObjRef, len(n.children))
	copy(out, n.children)
	return out, nil
}
func (n *dynamicATSPINode) Get(_, prop string) (dbus.Variant, *dbus.Error) {
	switch prop {
	case "Name":
		return dbus.MakeVariant(n.name), nil
	case "NActions":
		return dbus.MakeVariant(int32(1)), nil
	case "ChildCount":
		n.mu.Lock()
		c := len(n.children)
		n.mu.Unlock()
		return dbus.MakeVariant(int32(c)), nil
	default:
		return dbus.MakeVariant(""), nil
	}
}

func TestATSPIScreenReaderEnabledActivationAndWarmupOverDBus(t *testing.T) {
	t.Parallel()

	t.Run("enables_ScreenReaderEnabled_and_warms_up_async_chromium_tree_on_first_query", func(t *testing.T) {
		t.Parallel()

		busAddr := startPrivateDBusDaemon(t)
		srvConn, err := dbus.Connect(busAddr)
		if err != nil {
			t.Fatalf("connect srvConn: %v", err)
		}
		t.Cleanup(func() { _ = srvConn.Close() })

		for _, name := range []string{"org.a11y.Bus", atspiRegistryDest} {
			reply, rErr := srvConn.RequestName(name, dbus.NameFlagDoNotQueue)
			if rErr != nil || reply != dbus.RequestNameReplyPrimaryOwner {
				t.Fatalf("RequestName(%s) = (%v, %v)", name, reply, rErr)
			}
		}

		visWord := uint32((1 << atspiStateBitVisible) | (1 << atspiStateBitShowing) | (1 << atspiStateBitEnabled) | (1 << atspiStateBitActive))
		srvName := srvConn.Names()[0]

		// Initially (while ScreenReaderEnabled == false), Chromium only exposes the top-level frame with 0 children.
		frameNode := &dynamicATSPINode{
			role:   "frame",
			name:   "Workspace - Chromium",
			ifaces: []string{atspiIfaceAccessible, atspiIfaceComponent},
			states: []uint32{visWord},
			bounds: atspiExtents{X: 0, Y: 0, W: 1280, H: 800},
		}
		btnNode := &dynamicATSPINode{
			role:   "push button",
			name:   "New Issue",
			ifaces: []string{atspiIfaceAccessible, atspiIfaceComponent, atspiIfaceAction},
			states: []uint32{visWord},
			bounds: atspiExtents{X: 80, Y: 120, W: 140, H: 36},
		}
		linkNode := &dynamicATSPINode{
			role:   "link",
			name:   "Documentation",
			ifaces: []string{atspiIfaceAccessible, atspiIfaceComponent, atspiIfaceAction},
			states: []uint32{visWord},
			bounds: atspiExtents{X: 260, Y: 120, W: 160, H: 36},
		}
		appNode := &dynamicATSPINode{
			role:     "application",
			name:     "Chromium",
			ifaces:   []string{atspiIfaceAccessible},
			states:   []uint32{visWord},
			children: []atspiObjRef{{Name: srvName, Path: "/org/a11y/atspi/accessible/win1"}},
		}
		rootNode := &dynamicATSPINode{
			role:     "desktop frame",
			name:     "main",
			ifaces:   []string{atspiIfaceAccessible},
			states:   []uint32{visWord},
			children: []atspiObjRef{{Name: srvName, Path: "/org/a11y/atspi/accessible/app1"}},
		}

		a11yStatus := &statefulA11yBus{
			addr:                busAddr,
			isEnabled:           true,
			screenReaderEnabled: false,
			onScreenReaderTrue: func() {
				// Simulate Chromium asynchronously populating its AXTree ~60ms after ScreenReaderEnabled flips true.
				go func() {
					time.Sleep(60 * time.Millisecond)
					frameNode.mu.Lock()
					frameNode.children = []atspiObjRef{
						{Name: srvName, Path: "/org/a11y/atspi/accessible/btn1"},
						{Name: srvName, Path: "/org/a11y/atspi/accessible/link1"},
					}
					frameNode.mu.Unlock()
					_ = srvConn.Emit("/org/a11y/atspi/accessible/win1", "org.a11y.atspi.Event.Object.ChildrenChanged", "add", int32(0), int32(0), dbus.MakeVariant(""))
				}()
			},
		}
		_ = srvConn.Export(a11yStatus, "/org/a11y/bus", "org.a11y.Bus")
		_ = srvConn.Export(a11yStatus, "/org/a11y/bus", "org.freedesktop.DBus.Properties")

		for path, node := range map[dbus.ObjectPath]*dynamicATSPINode{
			atspiRootPath:                      rootNode,
			"/org/a11y/atspi/accessible/app1":  appNode,
			"/org/a11y/atspi/accessible/win1":  frameNode,
			"/org/a11y/atspi/accessible/btn1":  btnNode,
			"/org/a11y/atspi/accessible/link1": linkNode,
		} {
			_ = srvConn.Export(node, path, atspiIfaceAccessible)
			_ = srvConn.Export(node, path, atspiIfaceComponent)
			_ = srvConn.Export(node, path, "org.freedesktop.DBus.Properties")
		}

		display := &fakePlatformBackend{
			windows: []Window{
				{ID: "0x4200017", Title: "Workspace - Chromium", App: "Chromium", Focused: true, Bounds: cua.Rect{X: 0, Y: 0, W: 1280, H: 800}},
			},
		}
		lb := &linuxBackend{
			display: display,
			atspi: newATSPIClient(func(k string) (string, bool) {
				if k == "DBUS_SESSION_BUS_ADDRESS" {
					return busAddr, true
				}
				return "", false
			}),
		}
		t.Cleanup(func() { _ = lb.Close() })

		elems, err := lb.Elements(context.Background(), "0x4200017")
		if err != nil {
			t.Fatalf("Elements() unexpected error: %v", err)
		}
		isEn, srEn := a11yStatus.snapshotStatus()
		if !isEn || !srEn {
			t.Fatalf("expected IsEnabled=true and ScreenReaderEnabled=true, got (%v, %v)", isEn, srEn)
		}
		if len(elems) != 3 {
			t.Fatalf("expected initial Elements() after warmup to return frame + 2 web children (3 total), got %d: %+v", len(elems), elems)
		}
		if elems[1].Name != "New Issue" || elems[2].Name != "Documentation" {
			t.Fatalf("unexpected populated elements: %+v", elems)
		}
	})

	t.Run("enables_ScreenReaderEnabled_even_when_AT_SPI_BUS_ADDRESS_set_and_tolerates_missing_session_bus", func(t *testing.T) {
		t.Parallel()

		sessionBusAddr := startPrivateDBusDaemon(t)
		atspiBusAddr := startPrivateDBusDaemon(t)

		sessConn, err := dbus.Connect(sessionBusAddr)
		if err != nil {
			t.Fatalf("connect sessConn: %v", err)
		}
		t.Cleanup(func() { _ = sessConn.Close() })
		if reply, rErr := sessConn.RequestName("org.a11y.Bus", dbus.NameFlagDoNotQueue); rErr != nil || reply != dbus.RequestNameReplyPrimaryOwner {
			t.Fatalf("RequestName(org.a11y.Bus) = (%v, %v)", reply, rErr)
		}
		a11yStatus := &statefulA11yBus{addr: atspiBusAddr, isEnabled: false, screenReaderEnabled: false}
		_ = sessConn.Export(a11yStatus, "/org/a11y/bus", "org.a11y.Bus")
		_ = sessConn.Export(a11yStatus, "/org/a11y/bus", "org.freedesktop.DBus.Properties")

		atspiConn, err := dbus.Connect(atspiBusAddr)
		if err != nil {
			t.Fatalf("connect atspiConn: %v", err)
		}
		t.Cleanup(func() { _ = atspiConn.Close() })
		if reply, rErr := atspiConn.RequestName(atspiRegistryDest, dbus.NameFlagDoNotQueue); rErr != nil || reply != dbus.RequestNameReplyPrimaryOwner {
			t.Fatalf("RequestName(%s) = (%v, %v)", atspiRegistryDest, reply, rErr)
		}
		visWord := uint32((1 << atspiStateBitVisible) | (1 << atspiStateBitShowing) | (1 << atspiStateBitEnabled))
		rootNode := &dynamicATSPINode{
			role:   "desktop frame",
			name:   "root",
			ifaces: []string{atspiIfaceAccessible},
			states: []uint32{visWord},
		}
		_ = atspiConn.Export(rootNode, atspiRootPath, atspiIfaceAccessible)
		_ = atspiConn.Export(rootNode, atspiRootPath, "org.freedesktop.DBus.Properties")

		// 1. AT_SPI_BUS_ADDRESS set WITH session D-Bus reachable -> still sets IsEnabled & ScreenReaderEnabled!
		c1 := newATSPIClient(func(k string) (string, bool) {
			switch k {
			case "AT_SPI_BUS_ADDRESS":
				return atspiBusAddr, true
			case "DBUS_SESSION_BUS_ADDRESS":
				return sessionBusAddr, true
			default:
				return "", false
			}
		})
		t.Cleanup(func() { _ = c1.Close() })
		if _, err := c1.elements(context.Background(), "", nil); err != nil {
			t.Fatalf("c1.elements failed: %v", err)
		}
		if isEn, srEn := a11yStatus.snapshotStatus(); !isEn || !srEn {
			t.Fatalf("expected IsEnabled=true & ScreenReaderEnabled=true when AT_SPI_BUS_ADDRESS set, got (%v, %v)", isEn, srEn)
		}

		// 2. AT_SPI_BUS_ADDRESS set WITHOUT session D-Bus -> pure-bus unit test succeeds without failing!
		c2 := newATSPIClient(func(k string) (string, bool) {
			if k == "AT_SPI_BUS_ADDRESS" {
				return atspiBusAddr, true
			}
			return "", false
		})
		t.Cleanup(func() { _ = c2.Close() })
		if _, err := c2.elements(context.Background(), "", nil); err != nil {
			t.Fatalf("pure-bus c2.elements without session D-Bus failed: %v", err)
		}
	})
}

type fakeX11Win struct {
	mapState        byte
	winClass        uint16
	parent          xproto.Window
	bounds          cua.Rect
	title           string
	wmClass         string
	pid             uint32
	gtkFrameExtents *[4]uint32
	types           []xproto.Atom
	states          []xproto.Atom
}

type fakeX11KeyEvent struct {
	keycode xproto.Keycode
	press   bool
}

type fakeX11WireServer struct {
	mu               sync.Mutex
	root             xproto.Window
	minKC            xproto.Keycode
	maxKC            xproto.Keycode
	perKC            int
	keymap           []xproto.Keysym
	activeXKBGroup   byte
	lockedGroups     []byte
	remapCount       int
	netActiveWin     xproto.Window
	inputFocusWin    xproto.Window
	clientList       []xproto.Window
	windows          map[xproto.Window]*fakeX11Win
	atomsByName      map[string]xproto.Atom
	nextAtom         xproto.Atom
	shiftPressed     bool
	typedKeysyms     []xproto.Keysym
	keyEvents        []fakeX11KeyEvent
	lastActiveSource uint32
	pointerX         int
	pointerY         int
	clickedPoints    []image.Point
	lastGetImageRect cua.Rect
	onActivateReq    func(s *fakeX11WireServer, target xproto.Window)
}

func startFakeX11WireServer(t *testing.T, srv *fakeX11WireServer) *linuxX11Backend {
	t.Helper()

	srvConn, cliConn := net.Pipe()
	done := make(chan struct{})

	go func() {
		defer close(done)
		defer func() { _ = srvConn.Close() }()
		srv.serve(srvConn)
	}()

	conn, err := xgb.NewConnNetWithCookieHex(cliConn, "00112233445566778899aabbccddeeff")
	if err != nil {
		_ = cliConn.Close()
		t.Fatalf("NewConnNetWithCookieHex: %v", err)
	}
	b, err := initX11BackendConn(conn)
	if err != nil {
		conn.Close()
		t.Fatalf("initX11BackendConn: %v", err)
	}
	t.Cleanup(func() {
		_ = b.Close()
		<-done
	})
	return b
}

func (s *fakeX11WireServer) intern(name string) xproto.Atom {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.atomsByName == nil {
		s.atomsByName = make(map[string]xproto.Atom)
		s.nextAtom = 100
	}
	if a, ok := s.atomsByName[name]; ok {
		return a
	}
	s.nextAtom++
	s.atomsByName[name] = s.nextAtom
	return s.nextAtom
}

func (s *fakeX11WireServer) serve(conn net.Conn) {
	var hdr [12]byte
	if _, err := io.ReadFull(conn, hdr[:]); err != nil {
		return
	}
	nameLen := int(binary.LittleEndian.Uint16(hdr[6:8]))
	dataLen := int(binary.LittleEndian.Uint16(hdr[8:10]))
	pad4 := func(n int) int { return (n + 3) & ^3 }
	authBytes := make([]byte, pad4(nameLen)+pad4(dataLen))
	if len(authBytes) > 0 {
		if _, err := io.ReadFull(conn, authBytes); err != nil {
			return
		}
	}

	setup := xproto.SetupInfo{
		Status:               1,
		ProtocolMajorVersion: 11,
		ProtocolMinorVersion: 0,
		ResourceIdBase:       0x02000000,
		ResourceIdMask:       0x001fffff,
		MaximumRequestLength: 65535,
		RootsLen:             1,
		PixmapFormatsLen:     1,
		MinKeycode:           s.minKC,
		MaxKeycode:           s.maxKC,
		PixmapFormats: []xproto.Format{
			{Depth: 24, BitsPerPixel: 32, ScanlinePad: 32},
		},
		Roots: []xproto.ScreenInfo{
			{
				Root:           s.root,
				WidthInPixels:  1920,
				HeightInPixels: 1080,
				RootDepth:      24,
			},
		},
	}
	setupBytes := setup.Bytes()
	binary.LittleEndian.PutUint16(setupBytes[6:8], uint16((len(setupBytes)-8)/4))
	if _, err := conn.Write(setupBytes); err != nil {
		return
	}

	const (
		opGetWindowAttributes   = 3
		opConfigureWindow       = 12
		opGetGeometry           = 14
		opQueryTree             = 15
		opInternAtom            = 16
		opGetProperty           = 20
		opSendEvent             = 25
		opQueryPointer          = 38
		opTranslateCoordinates  = 40
		opSetInputFocus         = 42
		opGetInputFocus         = 43
		opGetImage              = 73
		opQueryExtension        = 98
		opChangeKeyboardMapping = 100
		opGetKeyboardMapping    = 101
		opXTest                 = 132
		opXKB                   = 135
	)

	var seq uint16
	for {
		var reqHdr [4]byte
		if _, err := io.ReadFull(conn, reqHdr[:]); err != nil {
			return
		}
		seq++
		opcode := reqHdr[0]
		data1 := reqHdr[1]
		reqWords := int(binary.LittleEndian.Uint16(reqHdr[2:4]))
		if reqWords == 0 {
			var extLen [4]byte
			if _, err := io.ReadFull(conn, extLen[:]); err != nil {
				return
			}
			reqWords = int(binary.LittleEndian.Uint32(extLen[:])) - 1
		}
		req := make([]byte, reqWords*4)
		copy(req[:4], reqHdr[:])
		if len(req) > 4 {
			if _, err := io.ReadFull(conn, req[4:]); err != nil {
				return
			}
		}

		switch opcode {
		case opQueryExtension:
			nLen := int(binary.LittleEndian.Uint16(req[4:6]))
			extName := string(req[8 : 8+nLen])
			var rep [32]byte
			rep[0] = 1
			binary.LittleEndian.PutUint16(rep[2:4], seq)
			switch extName {
			case "XTEST":
				rep[8] = 1
				rep[9] = opXTest
			case xkbExtensionName:
				rep[8] = 1
				rep[9] = opXKB
			}
			if _, err := conn.Write(rep[:]); err != nil {
				return
			}

		case opXKB:
			if data1 == xkbReqLatchLockState {
				if len(req) >= 16 && req[8] != 0 {
					s.mu.Lock()
					s.activeXKBGroup = req[9]
					s.lockedGroups = append(s.lockedGroups, req[9])
					s.mu.Unlock()
				}
				continue
			}
			var rep [32]byte
			rep[0] = 1
			binary.LittleEndian.PutUint16(rep[2:4], seq)
			switch data1 {
			case xkbReqUseExtension:
				rep[1] = 1 // supported = true
				binary.LittleEndian.PutUint16(rep[8:10], 1)
			case xkbReqGetState:
				rep[1] = 3
				s.mu.Lock()
				rep[12] = s.activeXKBGroup
				s.mu.Unlock()
			}
			if _, err := conn.Write(rep[:]); err != nil {
				return
			}

		case opInternAtom:
			nLen := int(binary.LittleEndian.Uint16(req[4:6]))
			atomName := string(req[8 : 8+nLen])
			atom := s.intern(atomName)
			var rep [32]byte
			rep[0] = 1
			binary.LittleEndian.PutUint16(rep[2:4], seq)
			binary.LittleEndian.PutUint32(rep[8:12], uint32(atom))
			if _, err := conn.Write(rep[:]); err != nil {
				return
			}

		case opGetInputFocus:
			var rep [32]byte
			rep[0] = 1
			rep[1] = xproto.InputFocusPointerRoot
			binary.LittleEndian.PutUint16(rep[2:4], seq)
			s.mu.Lock()
			focus := s.inputFocusWin
			s.mu.Unlock()
			binary.LittleEndian.PutUint32(rep[8:12], uint32(focus))
			if _, err := conn.Write(rep[:]); err != nil {
				return
			}

		case opSetInputFocus:
			win := xproto.Window(binary.LittleEndian.Uint32(req[4:8]))
			s.mu.Lock()
			if s.onActivateReq == nil {
				s.inputFocusWin = win
			}
			s.mu.Unlock()

		case opConfigureWindow:
			// No reply.

		case opSendEvent:
			// ClientMessage is 32 bytes starting at req[12:44].
			if len(req) >= 44 && (req[12]&0x7f) == xproto.ClientMessage {
				targetWin := xproto.Window(binary.LittleEndian.Uint32(req[16:20]))
				msgType := xproto.Atom(binary.LittleEndian.Uint32(req[20:24]))
				source := binary.LittleEndian.Uint32(req[24:28])
				if msgType == s.intern("_NET_ACTIVE_WINDOW") {
					s.mu.Lock()
					s.lastActiveSource = source
					cb := s.onActivateReq
					s.mu.Unlock()
					if cb != nil {
						cb(s, targetWin)
					}
				}
			}

		case opGetWindowAttributes:
			win := xproto.Window(binary.LittleEndian.Uint32(req[4:8]))
			s.mu.Lock()
			wInfo := s.windows[win]
			s.mu.Unlock()
			if wInfo == nil {
				var errPkt [32]byte
				errPkt[0] = 0
				errPkt[1] = 3 // BadWindow
				binary.LittleEndian.PutUint16(errPkt[2:4], seq)
				_, _ = conn.Write(errPkt[:])
				continue
			}
			var rep [44]byte
			rep[0] = 1
			binary.LittleEndian.PutUint16(rep[2:4], seq)
			binary.LittleEndian.PutUint32(rep[4:8], 3)
			binary.LittleEndian.PutUint16(rep[12:14], wInfo.winClass)
			rep[26] = wInfo.mapState
			if _, err := conn.Write(rep[:]); err != nil {
				return
			}

		case opGetGeometry:
			win := xproto.Window(binary.LittleEndian.Uint32(req[4:8]))
			var rep [32]byte
			rep[0] = 1
			rep[1] = 24
			binary.LittleEndian.PutUint16(rep[2:4], seq)
			binary.LittleEndian.PutUint32(rep[8:12], uint32(s.root))
			s.mu.Lock()
			if wInfo := s.windows[win]; wInfo != nil {
				binary.LittleEndian.PutUint16(rep[12:14], uint16(int16(wInfo.bounds.X)))
				binary.LittleEndian.PutUint16(rep[14:16], uint16(int16(wInfo.bounds.Y)))
				binary.LittleEndian.PutUint16(rep[16:18], uint16(wInfo.bounds.W))
				binary.LittleEndian.PutUint16(rep[18:20], uint16(wInfo.bounds.H))
			}
			s.mu.Unlock()
			if _, err := conn.Write(rep[:]); err != nil {
				return
			}

		case opQueryPointer:
			var rep [32]byte
			rep[0] = 1
			rep[1] = 1 // SameScreen
			binary.LittleEndian.PutUint16(rep[2:4], seq)
			binary.LittleEndian.PutUint32(rep[8:12], uint32(s.root))
			s.mu.Lock()
			px, py := s.pointerX, s.pointerY
			s.mu.Unlock()
			binary.LittleEndian.PutUint16(rep[16:18], uint16(int16(px)))
			binary.LittleEndian.PutUint16(rep[18:20], uint16(int16(py)))
			if _, err := conn.Write(rep[:]); err != nil {
				return
			}

		case opGetImage:
			ix := int(int16(binary.LittleEndian.Uint16(req[8:10])))
			iy := int(int16(binary.LittleEndian.Uint16(req[10:12])))
			iw := int(binary.LittleEndian.Uint16(req[12:14]))
			ih := int(binary.LittleEndian.Uint16(req[14:16]))
			s.mu.Lock()
			s.lastGetImageRect = cua.Rect{X: ix, Y: iy, W: iw, H: ih}
			s.mu.Unlock()
			pixBytes := iw * ih * 4
			rep := make([]byte, 32+pixBytes)
			rep[0] = 1
			rep[1] = 24
			binary.LittleEndian.PutUint16(rep[2:4], seq)
			binary.LittleEndian.PutUint32(rep[4:8], uint32(pixBytes/4))
			for off := 32; off+4 <= len(rep); off += 4 {
				rep[off+0] = 0x50
				rep[off+1] = 0x40
				rep[off+2] = 0x30
			}
			if _, err := conn.Write(rep); err != nil {
				return
			}

		case opTranslateCoordinates:
			win := xproto.Window(binary.LittleEndian.Uint32(req[4:8]))
			var rep [32]byte
			rep[0] = 1
			rep[1] = 1 // SameScreen
			binary.LittleEndian.PutUint16(rep[2:4], seq)
			s.mu.Lock()
			if wInfo := s.windows[win]; wInfo != nil {
				binary.LittleEndian.PutUint16(rep[12:14], uint16(int16(wInfo.bounds.X)))
				binary.LittleEndian.PutUint16(rep[14:16], uint16(int16(wInfo.bounds.Y)))
			}
			s.mu.Unlock()
			if _, err := conn.Write(rep[:]); err != nil {
				return
			}

		case opQueryTree:
			win := xproto.Window(binary.LittleEndian.Uint32(req[4:8]))
			var rep [32]byte
			rep[0] = 1
			binary.LittleEndian.PutUint16(rep[2:4], seq)
			binary.LittleEndian.PutUint32(rep[8:12], uint32(s.root))
			parent := s.root
			s.mu.Lock()
			if wInfo := s.windows[win]; wInfo != nil && wInfo.parent != 0 {
				parent = wInfo.parent
			}
			s.mu.Unlock()
			binary.LittleEndian.PutUint32(rep[12:16], uint32(parent))
			if _, err := conn.Write(rep[:]); err != nil {
				return
			}

		case opGetProperty:
			win := xproto.Window(binary.LittleEndian.Uint32(req[4:8]))
			prop := xproto.Atom(binary.LittleEndian.Uint32(req[8:12]))
			format, propType, valBytes := s.readProperty(win, prop)
			padded := pad4(len(valBytes))
			rep := make([]byte, 32+padded)
			rep[0] = 1
			rep[1] = format
			binary.LittleEndian.PutUint16(rep[2:4], seq)
			binary.LittleEndian.PutUint32(rep[4:8], uint32(padded/4))
			binary.LittleEndian.PutUint32(rep[8:12], uint32(propType))
			switch format {
			case 8:
				binary.LittleEndian.PutUint32(rep[16:20], uint32(len(valBytes)))
			case 32:
				binary.LittleEndian.PutUint32(rep[16:20], uint32(len(valBytes)/4))
			}
			copy(rep[32:], valBytes)
			if _, err := conn.Write(rep); err != nil {
				return
			}

		case opGetKeyboardMapping:
			firstKC := int(req[4])
			count := int(req[5])
			s.mu.Lock()
			start := (firstKC - int(s.minKC)) * s.perKC
			end := start + count*s.perKC
			var slice []xproto.Keysym
			if start >= 0 && end <= len(s.keymap) {
				slice = append([]xproto.Keysym(nil), s.keymap[start:end]...)
			}
			perKC := s.perKC
			s.mu.Unlock()

			rep := make([]byte, 32+len(slice)*4)
			rep[0] = 1
			rep[1] = byte(perKC)
			binary.LittleEndian.PutUint16(rep[2:4], seq)
			binary.LittleEndian.PutUint32(rep[4:8], uint32(len(slice)))
			for i, sym := range slice {
				binary.LittleEndian.PutUint32(rep[32+i*4:36+i*4], uint32(sym))
			}
			if _, err := conn.Write(rep); err != nil {
				return
			}

		case opChangeKeyboardMapping:
			keyCodes := int(data1)
			firstKC := int(req[4])
			perKC := int(req[5])
			s.mu.Lock()
			invalid := firstKC < int(s.minKC) || firstKC+keyCodes-1 > int(s.maxKC) || perKC <= 0
			if !invalid {
				for i := range keyCodes * perKC {
					sym := binary.LittleEndian.Uint32(req[8+i*4 : 12+i*4])
					// X11 core protocol rejects keysyms with top 3 bits non-zero (> 0x1fffffff).
					if sym&0xe0000000 != 0 {
						invalid = true
						break
					}
				}
			}
			if invalid {
				s.mu.Unlock()
				var errPkt [32]byte
				errPkt[0] = 0
				errPkt[1] = 2 // BadValue
				binary.LittleEndian.PutUint16(errPkt[2:4], seq)
				_, _ = conn.Write(errPkt[:])
				continue
			}
			for kcIdx := range keyCodes {
				dstBase := (firstKC + kcIdx - int(s.minKC)) * s.perKC
				for col := range s.perKC {
					var sym xproto.Keysym
					if col < perKC {
						off := 8 + (kcIdx*perKC+col)*4
						sym = xproto.Keysym(binary.LittleEndian.Uint32(req[off : off+4]))
					}
					s.keymap[dstBase+col] = sym
				}
			}
			s.remapCount++
			s.mu.Unlock()

		case opXTest:
			if data1 == 2 && len(req) >= 8 { // FakeInput
				evType := req[4]
				kc := int(req[5])
				s.mu.Lock()
				switch evType {
				case xproto.MotionNotify:
					if len(req) >= 28 {
						s.pointerX = int(int16(binary.LittleEndian.Uint16(req[24:26])))
						s.pointerY = int(int16(binary.LittleEndian.Uint16(req[26:28])))
					}
				case xproto.ButtonPress:
					s.clickedPoints = append(s.clickedPoints, image.Pt(s.pointerX, s.pointerY))
				default:
					if evType == xproto.KeyPress || evType == xproto.KeyRelease {
						s.keyEvents = append(s.keyEvents, fakeX11KeyEvent{
							keycode: xproto.Keycode(kc),
							press:   evType == xproto.KeyPress,
						})
					}
					base := (kc - int(s.minKC)) * s.perKC
					if base >= 0 && base+s.perKC <= len(s.keymap) {
						col := int(s.activeXKBGroup) * 2
						if s.shiftPressed {
							col++
						}
						if col >= s.perKC {
							col = 0
						}
						sym := s.keymap[base+col]
						isShiftKey := s.keymap[base] == keysymShiftL
						switch evType {
						case xproto.KeyPress:
							if isShiftKey {
								s.shiftPressed = true
							} else {
								s.typedKeysyms = append(s.typedKeysyms, sym)
							}
						case xproto.KeyRelease:
							if isShiftKey {
								s.shiftPressed = false
							}
						}
					}
				}
				s.mu.Unlock()
			}
		}
	}
}

func (s *fakeX11WireServer) readProperty(win xproto.Window, prop xproto.Atom) (byte, xproto.Atom, []byte) {
	atomClientList := s.intern("_NET_CLIENT_LIST")
	atomClientListStacking := s.intern("_NET_CLIENT_LIST_STACKING")
	atomActiveWin := s.intern("_NET_ACTIVE_WINDOW")
	atomNetWMName := s.intern("_NET_WM_NAME")
	atomNetWMPID := s.intern("_NET_WM_PID")
	atomGTKFrameExtents := s.intern("_GTK_FRAME_EXTENTS")
	atomUTF8 := s.intern("UTF8_STRING")
	atomWMClass := s.intern("WM_CLASS")
	atomWinType := s.intern("_NET_WM_WINDOW_TYPE")
	atomWinState := s.intern("_NET_WM_STATE")

	s.mu.Lock()
	defer s.mu.Unlock()

	if win == s.root {
		switch prop {
		case atomClientList, atomClientListStacking:
			buf := make([]byte, len(s.clientList)*4)
			for i, w := range s.clientList {
				binary.LittleEndian.PutUint32(buf[i*4:], uint32(w))
			}
			return 32, xproto.AtomWindow, buf
		case atomActiveWin:
			if s.netActiveWin == 0 {
				return 0, 0, nil
			}
			var buf [4]byte
			binary.LittleEndian.PutUint32(buf[:], uint32(s.netActiveWin))
			return 32, xproto.AtomWindow, buf[:]
		}
		return 0, 0, nil
	}

	wInfo := s.windows[win]
	if wInfo == nil {
		return 0, 0, nil
	}
	switch prop {
	case atomNetWMName:
		return 8, atomUTF8, []byte(wInfo.title)
	case atomWMClass:
		return 8, xproto.AtomString, []byte(wInfo.wmClass + "\x00" + wInfo.wmClass + "\x00")
	case atomNetWMPID:
		if wInfo.pid == 0 {
			return 0, 0, nil
		}
		var buf [4]byte
		binary.LittleEndian.PutUint32(buf[:], wInfo.pid)
		return 32, xproto.AtomCardinal, buf[:]
	case atomGTKFrameExtents:
		if wInfo.gtkFrameExtents == nil {
			return 0, 0, nil
		}
		var buf [16]byte
		for i, v := range wInfo.gtkFrameExtents {
			binary.LittleEndian.PutUint32(buf[i*4:], v)
		}
		return 32, xproto.AtomCardinal, buf[:]
	case atomWinType:
		buf := make([]byte, len(wInfo.types)*4)
		for i, a := range wInfo.types {
			binary.LittleEndian.PutUint32(buf[i*4:], uint32(a))
		}
		return 32, xproto.AtomAtom, buf
	case atomWinState:
		buf := make([]byte, len(wInfo.states)*4)
		for i, a := range wInfo.states {
			binary.LittleEndian.PutUint32(buf[i*4:], uint32(a))
		}
		return 32, xproto.AtomAtom, buf
	default:
		return 0, 0, nil
	}
}

func TestX11WireProtocolFocusSyncEWMHAndUnicodeEmojiTyping(t *testing.T) {
	t.Parallel()

	const (
		rootWin      = xproto.Window(0x50)
		editorWin    = xproto.Window(0x100)
		browserWin   = xproto.Window(0x200)
		browserChild = xproto.Window(0x201)
		desktopLayer = xproto.Window(0x300)
		overlayHUD   = xproto.Window(0x400)
		unmappedWin  = xproto.Window(0x500)
		minKC        = xproto.Keycode(8)
		maxKC        = xproto.Keycode(40)
		perKC        = 4
	)

	// Dual-group keymap (Group 0 = English, Group 1 = Russian) with activeXKBGroup = 1!
	keymap := make([]xproto.Keysym, (int(maxKC)-int(minKC)+1)*perKC)
	setKey := func(kc int, g0, g0s, g1, g1s xproto.Keysym) {
		base := (kc - int(minKC)) * perKC
		keymap[base+0] = g0
		keymap[base+1] = g0s
		keymap[base+2] = g1
		keymap[base+3] = g1s
	}
	setKey(9, keysymEscape, 0, keysymEscape, 0)
	setKey(10, keysymShiftL, keysymShiftL, keysymShiftL, keysymShiftL)
	setKey(11, keysymControlL, 0, keysymControlL, 0)
	setKey(12, keysymSpace, keysymSpace, keysymSpace, keysymSpace)
	setKey(13, 'h', 'H', 0x06d2, 0x06f2) // 'р' in Group 1!
	setKey(14, 'i', 'I', 0x06db, 0x06fb) // 'ш' in Group 1!

	srv := &fakeX11WireServer{
		root:           rootWin,
		minKC:          minKC,
		maxKC:          maxKC,
		perKC:          perKC,
		keymap:         keymap,
		activeXKBGroup: 1, // Non-Latin Group 1 active!
		netActiveWin:   editorWin,
		inputFocusWin:  editorWin,
		clientList:     []xproto.Window{desktopLayer, editorWin, browserWin, overlayHUD, unmappedWin},
	}

	atomNormal := srv.intern("_NET_WM_WINDOW_TYPE_NORMAL")
	atomDesktop := srv.intern("_NET_WM_WINDOW_TYPE_DESKTOP")
	atomSkipTaskbar := srv.intern("_NET_WM_STATE_SKIP_TASKBAR")
	atomSkipPager := srv.intern("_NET_WM_STATE_SKIP_PAGER")

	srv.windows = map[xproto.Window]*fakeX11Win{
		desktopLayer: {
			mapState: xproto.MapStateViewable,
			winClass: xproto.WindowClassInputOutput,
			bounds:   cua.Rect{X: 0, Y: 0, W: 1920, H: 1080},
			title:    "Desktop Icons 1",
			wmClass:  "Gjs",
			types:    []xproto.Atom{atomDesktop},
			states:   []xproto.Atom{atomSkipTaskbar, atomSkipPager},
		},
		editorWin: {
			mapState: xproto.MapStateViewable,
			winClass: xproto.WindowClassInputOutput,
			bounds:   cua.Rect{X: 0, Y: 0, W: 1920, H: 1080},
			title:    "Code Editor",
			wmClass:  "Editor",
			types:    []xproto.Atom{atomNormal},
		},
		browserWin: {
			mapState: xproto.MapStateViewable,
			winClass: xproto.WindowClassInputOutput,
			bounds:   cua.Rect{X: 40, Y: 40, W: 1400, H: 900},
			title:    "Workspace - Chromium",
			wmClass:  "Chromium",
			types:    []xproto.Atom{atomNormal},
		},
		browserChild: {
			mapState: xproto.MapStateViewable,
			winClass: xproto.WindowClassInputOutput,
			parent:   browserWin,
			bounds:   cua.Rect{X: 40, Y: 80, W: 1400, H: 860},
		},
		overlayHUD: {
			mapState: xproto.MapStateViewable,
			winClass: xproto.WindowClassInputOutput,
			bounds:   cua.Rect{X: 1500, Y: 960, W: 380, H: 80},
			title:    "Status Overlay",
			wmClass:  "Overlay",
			types:    []xproto.Atom{atomNormal},
			states:   []xproto.Atom{atomSkipTaskbar, atomSkipPager},
		},
		unmappedWin: {
			mapState: xproto.MapStateUnmapped,
			winClass: xproto.WindowClassInputOutput,
			bounds:   cua.Rect{X: 10, Y: 10, W: 300, H: 200},
			title:    "Hidden Helper",
			wmClass:  "Helper",
			types:    []xproto.Atom{atomNormal},
		},
	}

	var wmSwitched atomic.Bool
	srv.onActivateReq = func(s *fakeX11WireServer, target xproto.Window) {
		// Simulate asynchronous EWMH WM taking 35ms to activate target and focusing its child subwindow.
		go func() {
			time.Sleep(35 * time.Millisecond)
			s.mu.Lock()
			s.netActiveWin = target
			if target == browserWin {
				s.inputFocusWin = browserChild
			} else {
				s.inputFocusWin = target
			}
			s.mu.Unlock()
			wmSwitched.Store(true)
		}()
	}

	b := startFakeX11WireServer(t, srv)
	ctx := context.Background()

	// 1. EWMH filtering excludes Desktop Icons, skip-taskbar+skip-pager overlay, and unmapped windows.
	winsBefore, err := b.Windows(ctx)
	if err != nil {
		t.Fatalf("Windows() before focus failed: %v", err)
	}
	if len(winsBefore) != 2 || winsBefore[0].ID != "0x100" || !winsBefore[0].Focused || winsBefore[1].ID != "0x200" || winsBefore[1].Focused {
		t.Fatalf("unexpected Windows() before focus: %+v", winsBefore)
	}

	// 2. FocusWindow waits until async WM updates _NET_ACTIVE_WINDOW and input focus lands on child subwindow!
	if err := b.FocusWindow(ctx, "0x200"); err != nil {
		t.Fatalf("FocusWindow(0x200) failed: %v", err)
	}
	if !wmSwitched.Load() {
		t.Fatal("FocusWindow returned before async EWMH window manager completed focus switch")
	}
	srv.mu.Lock()
	gotSource := srv.lastActiveSource
	srv.mu.Unlock()
	if gotSource != 2 {
		t.Fatalf("expected _NET_ACTIVE_WINDOW source indication 2, got %d", gotSource)
	}

	winsAfter, err := b.Windows(ctx)
	if err != nil {
		t.Fatalf("Windows() after focus failed: %v", err)
	}
	if len(winsAfter) != 2 || winsAfter[0].Focused || !winsAfter[1].Focused {
		t.Fatalf("expected 0x200 Focused=true immediately after FocusWindow, got %+v", winsAfter)
	}

	// 3. TypeText with Cyrillic + astral emoji 🚀 (0x0101f680) AND ASCII while activeXKBGroup == 1!
	const wantPhrase = "Привет от кота 🚀 hi"
	if err := b.TypeText(ctx, wantPhrase); err != nil {
		t.Fatalf("TypeText(%q) failed: %v", wantPhrase, err)
	}

	// Verify GetKeyboardMapping round-trip on the X11 connection holds 0x0101f680 across all perKC columns!
	rocketSym := xproto.Keysym(runeToKeysym('🚀'))
	rep, err := xproto.GetKeyboardMapping(b.conn, minKC, byte(maxKC-minKC+1)).Reply()
	if err != nil {
		t.Fatalf("GetKeyboardMapping round-trip failed: %v", err)
	}
	foundRocketCols := 0
	for kc := int(minKC); kc <= int(maxKC); kc++ {
		base := (kc - int(minKC)) * int(rep.KeysymsPerKeycode)
		if rep.Keysyms[base] == rocketSym {
			for col := range int(rep.KeysymsPerKeycode) {
				if rep.Keysyms[base+col] == rocketSym {
					foundRocketCols++
				}
			}
		}
	}
	if foundRocketCols != perKC {
		t.Fatalf("expected 0x0101f680 mapped across all %d XKB columns in GetKeyboardMapping round-trip, got %d", perKC, foundRocketCols)
	}

	// Verify XTest KeyPress events decoded under activeXKBGroup == 1 match every rune of wantPhrase!
	srv.mu.Lock()
	gotSyms := append([]xproto.Keysym(nil), srv.typedKeysyms...)
	srv.mu.Unlock()
	for i, s := range gotSyms {
		if u, ok := legacyX11KeysymToUnicode(s); ok {
			gotSyms[i] = u
		}
	}

	wantRawSyms := textToKeysyms(wantPhrase)
	wantSyms := make([]xproto.Keysym, len(wantRawSyms))
	for i, s := range wantRawSyms {
		wantSyms[i] = xproto.Keysym(s)
	}
	if !reflect.DeepEqual(gotSyms, wantSyms) {
		t.Fatalf("XTest received keysyms under Group 1 = %#x, want %#x", gotSyms, wantSyms)
	}

	// 4. Close() restores all modified scratch keycodes to zero.
	if err := b.Close(); err != nil {
		t.Fatalf("Close() failed: %v", err)
	}
	srv.mu.Lock()
	for kc := 15; kc <= int(maxKC); kc++ {
		base := (kc - int(minKC)) * perKC
		for col := range perKC {
			if srv.keymap[base+col] != 0 {
				srv.mu.Unlock()
				t.Fatalf("scratch keycode %d col %d not restored on Close(): %#x", kc, col, srv.keymap[base+col])
			}
		}
	}
	srv.mu.Unlock()
}

func TestZOrderOcclusionGeometryHelpers(t *testing.T) {
	t.Parallel()

	top := cua.Rect{X: 66, Y: 32, W: 1854, H: 1048}
	floating := cua.Rect{X: 100, Y: 100, W: 600, H: 400}

	if !rectContainedInAny(top, []cua.Rect{top}) {
		t.Fatal("expected identical maximized bounds to be contained")
	}
	if !rectContainedInAny(floating, []cua.Rect{top}) {
		t.Fatal("expected smaller window inside maximized bounds to be contained")
	}
	if rectContainedInAny(top, []cua.Rect{floating}) {
		t.Fatal("expected larger background window not to be fully contained in floating window")
	}

	elems := []rawElement{
		{Name: "CoveredBtn", Bounds: cua.Rect{X: 150, Y: 150, W: 80, H: 30}},
		{Name: "UncoveredStripBtn", Bounds: cua.Rect{X: 900, Y: 150, W: 80, H: 30}},
		{Name: "TopPanelClock", Bounds: cua.Rect{X: 935, Y: 0, W: 116, H: 32}},
	}
	kept := appendUnoccludedElements(nil, elems, []cua.Rect{floating})
	if len(kept) != 2 || kept[0].Name != "UncoveredStripBtn" || kept[1].Name != "TopPanelClock" {
		t.Fatalf("appendUnoccludedElements = %+v, want [UncoveredStripBtn, TopPanelClock]", kept)
	}

	cands := []Window{
		{ID: "atspi::1.17:/org/a11y/atspi/accessible/1", Title: "Desktop Icons 1", App: "gjs", Bounds: cua.Rect{X: 0, Y: 0, W: 1920, H: 1080}},
		{ID: "atspi::1.15:/org/a11y/atspi/accessible/1", Title: "Claude", App: "claude-desktop", Bounds: cua.Rect{X: 50, Y: 22, W: 959, H: 1090}},
	}
	if id, ok := matchExcludedATSPIWindow(Window{Title: "Claude", App: "Claude"}, cands); !ok || id != "atspi::1.15:/org/a11y/atspi/accessible/1" {
		t.Fatalf("matchExcludedATSPIWindow(unmapped by title) = (%q, %v)", id, ok)
	}
}

func TestComputeWindowOriginAndGTK4WindowMatchingUnit(t *testing.T) {
	t.Parallel()

	t.Run("gtk_frame_extents_parsing_and_origin_self_verification", func(t *testing.T) {
		t.Parallel()

		var extBytes [16]byte
		binary.LittleEndian.PutUint32(extBytes[0:4], 26)
		binary.LittleEndian.PutUint32(extBytes[4:8], 26)
		binary.LittleEndian.PutUint32(extBytes[8:12], 26)
		binary.LittleEndian.PutUint32(extBytes[12:16], 26)
		l, r, top, btm, ok := parseGTKFrameExtents(extBytes[:])
		if !ok || l != 26 || r != 26 || top != 26 || btm != 26 {
			t.Fatalf("parseGTKFrameExtents = (%d,%d,%d,%d,%v), want (26,26,26,26,true)", l, r, top, btm, ok)
		}
		if _, _, _, _, bad := parseGTKFrameExtents(extBytes[:12]); bad {
			t.Fatal("expected short _GTK_FRAME_EXTENTS buffer rejected")
		}

		raw := cua.Rect{X: 754, Y: 264, W: 412, H: 572}
		visible := applyGTKFrameExtents(raw, l, r, top, btm)
		wantVisible := cua.Rect{X: 780, Y: 290, W: 360, H: 520}
		if visible != wantVisible {
			t.Fatalf("applyGTKFrameExtents = %+v, want %+v", visible, wantVisible)
		}
		if unchanged := applyGTKFrameExtents(raw, 300, 300, 10, 10); unchanged != raw {
			t.Fatalf("oversized extents should leave raw rect unchanged, got %+v", unchanged)
		}

		x11Win := Window{
			ID:        "0x2a00003",
			Bounds:    wantVisible,
			RawBounds: raw,
		}
		// When GTK4 root widget extents match visible client card (360x520), pick Bounds origin (780, 290).
		if ox, oy := computeWindowOrigin(x11Win, cua.Rect{X: 0, Y: 0, W: 360, H: 520}); ox != 780 || oy != 290 {
			t.Fatalf("computeWindowOrigin(client-card match) = (%d,%d), want (780,290)", ox, oy)
		}
		// When AT-SPI root extents match outer surface (412x572), pick RawBounds origin (754, 264).
		if ox, oy := computeWindowOrigin(x11Win, cua.Rect{X: 0, Y: 0, W: 412, H: 572}); ox != 754 || oy != 264 {
			t.Fatalf("computeWindowOrigin(outer-surface match) = (%d,%d), want (754,264)", ox, oy)
		}
	})

	t.Run("pid_bonus_and_window_relative_disjoint_matching", func(t *testing.T) {
		t.Parallel()

		target := Window{
			ID:        "0x300",
			Title:     "Calculator",
			App:       "org.gnome.Calculator",
			PID:       4242,
			Bounds:    cua.Rect{X: 780, Y: 290, W: 360, H: 520},
			RawBounds: cua.Rect{X: 754, Y: 264, W: 412, H: 572},
		}
		candidates := []Window{
			{
				ID:             "atspi::1.80:/org/a11y/atspi/accessible/1",
				Title:          "Calculator",
				App:            "gnome-calculator",
				PID:            9999, // different process instance
				Bounds:         cua.Rect{X: 0, Y: 0, W: 360, H: 520},
				WindowRelative: true,
			},
			{
				ID:             "atspi::1.81:/org/a11y/atspi/accessible/1",
				Title:          "Calculator",
				App:            "gnome-calculator",
				PID:            4242, // exact PID match (+1200)
				Bounds:         cua.Rect{X: 0, Y: 0, W: 360, H: 520},
				WindowRelative: true,
			},
			{
				ID:             "atspi::1.81:/org/a11y/atspi/accessible/2",
				Title:          "Preferences",
				App:            "gnome-calculator",
				PID:            4242,
				Bounds:         cua.Rect{X: 0, Y: 0, W: 900, H: 700}, // incompatible dimensions
				WindowRelative: true,
			},
		}

		gotID, ok := matchATSPIWindow(target, candidates)
		if !ok || gotID != "atspi::1.81:/org/a11y/atspi/accessible/1" {
			t.Fatalf("matchATSPIWindow(GTK4 PID+WindowRelative) = (%q, %v), want :1.81/1", gotID, ok)
		}

		// Conflicting metadata or incompatible dimensions must not match a disjoint WindowRelative candidate.
		unrelated := Window{
			ID:     "0x301",
			Title:  "Terminal",
			App:    "xterm",
			PID:    7777,
			Bounds: cua.Rect{X: 780, Y: 290, W: 360, H: 520},
		}
		if id, matched := matchATSPIWindow(unrelated, candidates); matched || id != "" {
			t.Fatalf("expected unrelated X11 window not to match GTK4 candidates, got (%q, %v)", id, matched)
		}
		wrongSize := Window{
			ID:     "0x302",
			Title:  "Calculator",
			App:    "org.gnome.Calculator",
			PID:    4242,
			Bounds: cua.Rect{X: 780, Y: 290, W: 1400, H: 900},
		}
		if id, matched := matchATSPIWindow(wrongSize, candidates[:2]); matched || id != "" {
			t.Fatalf("expected incompatible-dimension X11 window not to match 360x520 GTK4 window, got (%q, %v)", id, matched)
		}
	})
}

type gtk4MockNode struct {
	mu           sync.Mutex
	role         string
	name         string
	toolkitName  string
	toolkitVer   string
	textVal      string
	states       []uint32
	screenBounds atspiExtents
	winBounds    atspiExtents
	children     []atspiObjRef
	useFallback  bool
	jitter       time.Duration
	extentsCalls atomic.Int32
}

func (n *gtk4MockNode) maybeJitter() {
	if n.jitter > 0 {
		time.Sleep(n.jitter)
	}
}

func (n *gtk4MockNode) GetRoleName() (string, *dbus.Error) {
	n.maybeJitter()
	return n.role, nil
}

func (n *gtk4MockNode) GetState() ([]uint32, *dbus.Error) {
	n.maybeJitter()
	return n.states, nil
}

func (n *gtk4MockNode) GetChildren() ([]atspiObjRef, *dbus.Error) {
	n.maybeJitter()
	if n.useFallback {
		return nil, dbus.NewError("org.freedesktop.DBus.Error.UnknownMethod", []any{"GetChildren disabled"})
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	out := make([]atspiObjRef, len(n.children))
	copy(out, n.children)
	return out, nil
}

func (n *gtk4MockNode) GetChildAtIndex(index int32) (atspiObjRef, *dbus.Error) {
	n.maybeJitter()
	n.mu.Lock()
	defer n.mu.Unlock()
	if index < 0 || int(index) >= len(n.children) {
		return atspiObjRef{}, dbus.NewError("org.freedesktop.DBus.Error.InvalidArgs", []any{index})
	}
	return n.children[index], nil
}

func (n *gtk4MockNode) GetExtents(coordType uint32) (atspiExtents, *dbus.Error) {
	n.extentsCalls.Add(1)
	n.maybeJitter()
	n.mu.Lock()
	defer n.mu.Unlock()
	if coordType == atspiCoordWindow {
		return n.winBounds, nil
	}
	return n.screenBounds, nil
}

func (n *gtk4MockNode) GrabFocus() (bool, *dbus.Error) {
	return false, dbus.NewError("org.gtk.GDBus.UnmappedGError.Quark._g_2dio_2derror_2dquark.Code0", []any{"NotSupported"})
}

func (n *gtk4MockNode) GetText(_, _ int32) (string, *dbus.Error) {
	n.maybeJitter()
	return n.textVal, nil
}

func (n *gtk4MockNode) Get(iface, prop string) (dbus.Variant, *dbus.Error) {
	n.maybeJitter()
	switch iface {
	case atspiIfaceApplication:
		switch prop {
		case "ToolkitName":
			return dbus.MakeVariant(n.toolkitName), nil
		case "Version":
			return dbus.MakeVariant(n.toolkitVer), nil
		}
	case atspiIfaceAccessible:
		switch prop {
		case "Name":
			return dbus.MakeVariant(n.name), nil
		case "ChildCount":
			n.mu.Lock()
			c := len(n.children)
			n.mu.Unlock()
			return dbus.MakeVariant(int32(c)), nil
		}
	}
	return dbus.Variant{}, dbus.NewError("org.freedesktop.DBus.Error.UnknownProperty", []any{iface + "." + prop})
}

func TestGTK4WindowRelativeCoordinatesAndFrameExtentsEndToEnd(t *testing.T) {
	t.Parallel()

	busAddr := startPrivateDBusDaemon(t)
	srvConn, err := dbus.Connect(busAddr)
	if err != nil {
		t.Fatalf("connect srvConn: %v", err)
	}
	t.Cleanup(func() { _ = srvConn.Close() })

	if reply, rErr := srvConn.RequestName(atspiRegistryDest, dbus.NameFlagDoNotQueue); rErr != nil || reply != dbus.RequestNameReplyPrimaryOwner {
		t.Fatalf("RequestName(%s) = (%v, %v)", atspiRegistryDest, reply, rErr)
	}

	// Authentic GTK4 (gtk/a11y/gtkatspicontext.c) state bitmask: sensitive GTK4 widgets
	// set ATSPI_STATE_SENSITIVE without ATSPI_STATE_ENABLED, while disabled widgets set neither.
	visWord := uint32((1 << atspiStateBitVisible) | (1 << atspiStateBitShowing) | (1 << atspiStateBitSensitive) | (1 << atspiStateBitActive))
	disabledVisWord := uint32((1 << atspiStateBitVisible) | (1 << atspiStateBitShowing))
	hiddenWord := uint32(1 << atspiStateBitSensitive)
	srvName := srvConn.Names()[0]

	// Simulate GTK4 (gtk/a11y/gtkatspicomponent.c & gtkatspicontext.c):
	// GetExtents(0) hardcodes X=0, Y=0 for both the top-level frame and every child widget,
	// while GetExtents(1) returns exact window-relative (wx, wy, w, h); text inputs expose
	// raw D-Bus GetRoleName "text box" / "search box".
	rootNode := &gtk4MockNode{
		role:   "desktop frame",
		name:   "main",
		states: []uint32{visWord},
		children: []atspiObjRef{
			{Name: srvName, Path: "/org/a11y/atspi/accessible/gtk4app"},
		},
	}
	appNode := &gtk4MockNode{
		role:        "application",
		name:        "gnome-calculator",
		toolkitName: "GTK",
		toolkitVer:  "4.14",
		states:      []uint32{visWord},
		children: []atspiObjRef{
			{Name: srvName, Path: "/org/a11y/atspi/accessible/calcwin"},
		},
	}
	calcWin := &gtk4MockNode{
		role:         "application", // GNOME 46 libadwaita AdwApplicationWindow exposes role "application"
		name:         "Calculator",
		states:       []uint32{visWord},
		screenBounds: atspiExtents{X: 0, Y: 0, W: 360, H: 520},
		winBounds:    atspiExtents{X: 0, Y: 0, W: 360, H: 520},
		children: []atspiObjRef{
			{Name: srvName, Path: "/org/a11y/atspi/accessible/outer_box"},
		},
	}
	outerBox := &gtk4MockNode{
		role:         "generic",
		name:         "",
		states:       []uint32{visWord},
		screenBounds: atspiExtents{X: 0, Y: 0, W: 360, H: 520},
		winBounds:    atspiExtents{X: 0, Y: 0, W: 360, H: 520},
		children: []atspiObjRef{
			{Name: srvName, Path: "/org/a11y/atspi/accessible/display"},
			{Name: srvName, Path: "/org/a11y/atspi/accessible/inner_grid"},
			{Name: srvName, Path: "/org/a11y/atspi/accessible/hidden_btn"},
		},
	}
	displayNode := &gtk4MockNode{
		role:         "text box", // GTK4 GTK_ACCESSIBLE_ROLE_TEXT_BOX -> GetRoleName "text box"
		name:         "Result Display",
		textVal:      "6×7=42",
		states:       []uint32{visWord},
		screenBounds: atspiExtents{X: 0, Y: 0, W: 320, H: 64},
		winBounds:    atspiExtents{X: 20, Y: 48, W: 320, H: 64},
	}
	innerGrid := &gtk4MockNode{
		role:         "group", // GTK4/AdwToolbarView unnamed "group" container
		name:         "   ",
		states:       []uint32{visWord},
		screenBounds: atspiExtents{X: 0, Y: 0, W: 320, H: 360},
		winBounds:    atspiExtents{X: 20, Y: 120, W: 320, H: 360},
		children: []atspiObjRef{
			{Name: srvName, Path: "/org/a11y/atspi/accessible/entry_expr"},
			{Name: srvName, Path: "/org/a11y/atspi/accessible/btn_seven"},
			{Name: srvName, Path: "/org/a11y/atspi/accessible/btn_undo_disabled"},
		},
	}
	entryExpr := &gtk4MockNode{
		role:         "search box", // GTK4 GTK_ACCESSIBLE_ROLE_SEARCH_BOX -> GetRoleName "search box"
		name:         "Expression",
		textVal:      "42",
		states:       []uint32{visWord},
		screenBounds: atspiExtents{X: 0, Y: 0, W: 240, H: 36},
		winBounds:    atspiExtents{X: 20, Y: 130, W: 240, H: 36},
	}
	btnSeven := &gtk4MockNode{
		role:         "button",
		name:         "7",
		states:       []uint32{visWord},
		screenBounds: atspiExtents{X: 0, Y: 0, W: 68, H: 52},
		winBounds:    atspiExtents{X: 20, Y: 220, W: 68, H: 52},
	}
	btnUndoDisabled := &gtk4MockNode{
		role:         "button",
		name:         "Undo",
		states:       []uint32{disabledVisWord},
		screenBounds: atspiExtents{X: 0, Y: 0, W: 68, H: 52},
		winBounds:    atspiExtents{X: 180, Y: 220, W: 68, H: 52},
	}
	hiddenBtn := &gtk4MockNode{
		role:         "push button",
		name:         "Hidden Scientific Button",
		states:       []uint32{hiddenWord},
		screenBounds: atspiExtents{X: 0, Y: 0, W: 68, H: 52},
		winBounds:    atspiExtents{X: 100, Y: 220, W: 68, H: 52},
	}

	for path, node := range map[dbus.ObjectPath]*gtk4MockNode{
		atspiRootPath:                                  rootNode,
		"/org/a11y/atspi/accessible/gtk4app":           appNode,
		"/org/a11y/atspi/accessible/calcwin":           calcWin,
		"/org/a11y/atspi/accessible/outer_box":         outerBox,
		"/org/a11y/atspi/accessible/display":           displayNode,
		"/org/a11y/atspi/accessible/inner_grid":        innerGrid,
		"/org/a11y/atspi/accessible/entry_expr":        entryExpr,
		"/org/a11y/atspi/accessible/btn_seven":         btnSeven,
		"/org/a11y/atspi/accessible/btn_undo_disabled": btnUndoDisabled,
		"/org/a11y/atspi/accessible/hidden_btn":        hiddenBtn,
	} {
		_ = srvConn.Export(node, path, atspiIfaceAccessible)
		_ = srvConn.Export(node, path, atspiIfaceApplication)
		_ = srvConn.Export(node, path, atspiIfaceComponent)
		_ = srvConn.Export(node, path, atspiIfaceText)
		_ = srvConn.Export(node, path, "org.freedesktop.DBus.Properties")
	}

	// Fake X11 server where the GTK4 window has raw outer X11 surface (754, 264, 412, 572)
	// and _GTK_FRAME_EXTENTS = (26, 26, 26, 26) => visible card at (780, 290, 360, 520).
	const (
		rootWin = xproto.Window(0x50)
		calcX11 = xproto.Window(0x100)
	)
	x11Srv := &fakeX11WireServer{
		root:          rootWin,
		minKC:         8,
		maxKC:         24,
		perKC:         4,
		keymap:        make([]xproto.Keysym, (24-8+1)*4),
		netActiveWin:  calcX11,
		inputFocusWin: calcX11,
		clientList:    []xproto.Window{calcX11},
		pointerX:      50,
		pointerY:      50,
	}
	atomNormal := x11Srv.intern("_NET_WM_WINDOW_TYPE_NORMAL")
	frameExtents := [4]uint32{26, 26, 26, 26}
	x11Srv.windows = map[xproto.Window]*fakeX11Win{
		calcX11: {
			mapState:        xproto.MapStateViewable,
			winClass:        xproto.WindowClassInputOutput,
			bounds:          cua.Rect{X: 754, Y: 264, W: 412, H: 572},
			title:           "Calculator",
			wmClass:         "org.gnome.Calculator",
			pid:             uint32(os.Getpid()),
			gtkFrameExtents: &frameExtents,
			types:           []xproto.Atom{atomNormal},
		},
	}

	x11Backend := startFakeX11WireServer(t, x11Srv)
	atspi := newATSPIClient(func(k string) (string, bool) {
		if k == "AT_SPI_BUS_ADDRESS" {
			return busAddr, true
		}
		return "", false
	})
	t.Cleanup(func() { _ = atspi.Close() })

	// Direct AT-SPI GrabFocus on GTK4 returns a clear NotSupported error.
	if fErr := atspi.focusWindow(context.Background(), formatATSPIWindowID(srvName, "/org/a11y/atspi/accessible/calcwin")); fErr == nil || !strings.Contains(fErr.Error(), "not supported") {
		t.Fatalf("expected clear NotSupported error from GTK4 AT-SPI GrabFocus, got %v", fErr)
	}

	drv := newDriver(&linuxBackend{
		display: x11Backend,
		atspi:   atspi,
	})
	ctx := context.Background()

	// 1. Windows() exposes visible card Bounds (780,290,360,520) and hides internal fields from JSON.
	wins, err := drv.Windows(ctx)
	if err != nil || len(wins) != 1 {
		t.Fatalf("Windows() = (%+v, %v)", wins, err)
	}
	wantWinBounds := cua.Rect{X: 780, Y: 290, W: 360, H: 520}
	wantRawBounds := cua.Rect{X: 754, Y: 264, W: 412, H: 572}
	if wins[0].Bounds != wantWinBounds || wins[0].RawBounds != wantRawBounds || wins[0].PID != os.Getpid() {
		t.Fatalf("unexpected GTK4 X11 Window metadata: %+v", wins[0])
	}
	rawJSON, err := json.Marshal(wins[0])
	if err != nil {
		t.Fatalf("json.Marshal(Window): %v", err)
	}
	for _, forbidden := range []string{"PID", "pid", "RawBounds", "raw_bounds", "WindowRelative", "window_relative"} {
		if strings.Contains(string(rawJSON), forbidden) {
			t.Fatalf("Window JSON leaked internal field %q: %s", forbidden, string(rawJSON))
		}
	}

	// 2. Full-desktop Snapshot (via WindowLayers) AND window-scoped Snapshot (WindowID="0x100"):
	//    - prunes unnamed "generic" containers & hidden button without calling GetExtents on them;
	//    - translates every GTK4 widget's GetExtents(1) by (780, 290) to exact global screen coordinates;
	//    - crops window screenshot to visible 360x520 client card (without 26px CSD shadow).
	fullSnap, err := drv.Snapshot(ctx, SnapshotOptions{})
	if err != nil {
		t.Fatalf("Snapshot(full) failed: %v", err)
	}
	winSnap, err := drv.Snapshot(ctx, SnapshotOptions{WindowID: "0x100", Vision: true, Marks: true})
	if err != nil {
		t.Fatalf("Snapshot(WindowID=0x100, Vision=true) failed: %v", err)
	}
	if !reflect.DeepEqual(fullSnap.Elements, winSnap.Elements) {
		t.Fatalf("full vs window-scoped elements mismatch:\nfull=%+v\nwin=%+v", fullSnap.Elements, winSnap.Elements)
	}
	if outerBox.extentsCalls.Load() != 0 || innerGrid.extentsCalls.Load() != 0 || hiddenBtn.extentsCalls.Load() != 0 {
		t.Fatalf("expected 0 GetExtents calls on unnamed generic containers and hidden nodes, got outer=%d inner=%d hidden=%d",
			outerBox.extentsCalls.Load(), innerGrid.extentsCalls.Load(), hiddenBtn.extentsCalls.Load())
	}

	x11Srv.mu.Lock()
	gotImgRect := x11Srv.lastGetImageRect
	x11Srv.mu.Unlock()
	if gotImgRect != wantWinBounds {
		t.Fatalf("CaptureImage window crop = %+v, want visible card %+v (excluding 26px shadow)", gotImgRect, wantWinBounds)
	}

	wantByName := map[string]struct {
		role   string
		value  string
		states []string
		bounds cua.Rect
	}{
		"Calculator":     {role: "application", bounds: cua.Rect{X: 780, Y: 290, W: 360, H: 520}},
		"Result Display": {role: "textbox", value: "6×7=42", bounds: cua.Rect{X: 800, Y: 338, W: 320, H: 64}},
		"Expression":     {role: "searchbox", value: "42", bounds: cua.Rect{X: 800, Y: 420, W: 240, H: 36}},
		"7":              {role: "button", bounds: cua.Rect{X: 800, Y: 510, W: 68, H: 52}},
		"Undo":           {role: "button", states: []string{"disabled"}, bounds: cua.Rect{X: 960, Y: 510, W: 68, H: 52}},
	}
	if len(winSnap.Elements) != len(wantByName) {
		t.Fatalf("expected %d kept elements (generic boxes & hidden pruned), got %d: %+v", len(wantByName), len(winSnap.Elements), winSnap.Elements)
	}
	var sevenRef string
	for _, el := range winSnap.Elements {
		want, exists := wantByName[el.Name]
		if !exists {
			t.Fatalf("unexpected element in GTK4 snapshot: %+v", el)
		}
		if el.Role != want.role || el.Value != want.value || el.Bounds != want.bounds || !reflect.DeepEqual(el.States, want.states) {
			t.Fatalf("element %q = %+v, want role=%q value=%q states=%v bounds=%+v", el.Name, el, want.role, want.value, want.states, want.bounds)
		}
		if el.Name == "7" {
			sevenRef = "@" + el.Ref
		}
	}
	if sevenRef == "" {
		t.Fatal("button '7' missing from snapshot")
	}

	// 3. Move button "7" slightly inside the GTK4 window (GetExtents(1) -> (24, 226, 68, 52) while
	//    GetExtents(0) remains hardcoded (0, 0, 68, 52)) and verify elem.Verify + Act click the exact
	//    live global screen coordinate (780+24=804, 290+226=516, center=(838, 542))!
	btnSeven.mu.Lock()
	btnSeven.winBounds = atspiExtents{X: 24, Y: 226, W: 68, H: 52}
	btnSeven.mu.Unlock()

	var stepBounds cua.Rect
	actRes, err := drv.Act(ctx, winSnap.ID, []cua.Action{
		{Kind: cua.ActClick, Ref: sevenRef},
	}, false, cua.Hooks{
		OnStep: func(_ int, _ cua.Action, b *cua.Rect) {
			if b != nil {
				stepBounds = *b
			}
		},
	})
	if err != nil || actRes.Completed != 1 {
		t.Fatalf("Act(click %s) = (%+v, %v)", sevenRef, actRes, err)
	}
	wantLiveBounds := cua.Rect{X: 804, Y: 516, W: 68, H: 52}
	if stepBounds != wantLiveBounds {
		t.Fatalf("elem.Verify live bounds = %+v, want %+v", stepBounds, wantLiveBounds)
	}
	x11Srv.mu.Lock()
	clicks := append([]image.Point(nil), x11Srv.clickedPoints...)
	x11Srv.mu.Unlock()
	if len(clicks) != 1 || clicks[0] != image.Pt(838, 542) {
		t.Fatalf("XTest clicked points = %+v, want [(838,542)]", clicks)
	}
}

func TestConcurrentBFSPipelinedTraversalDeterminism(t *testing.T) {
	t.Parallel()

	busAddr := startPrivateDBusDaemon(t)
	srvConn, err := dbus.Connect(busAddr)
	if err != nil {
		t.Fatalf("connect srvConn: %v", err)
	}
	t.Cleanup(func() { _ = srvConn.Close() })

	if reply, rErr := srvConn.RequestName(atspiRegistryDest, dbus.NameFlagDoNotQueue); rErr != nil || reply != dbus.RequestNameReplyPrimaryOwner {
		t.Fatalf("RequestName(%s) = (%v, %v)", atspiRegistryDest, reply, rErr)
	}

	visWord := uint32((1 << atspiStateBitVisible) | (1 << atspiStateBitShowing) | (1 << atspiStateBitEnabled))
	srvName := srvConn.Names()[0]

	nodes := make(map[dbus.ObjectPath]*gtk4MockNode)
	winPath := dbus.ObjectPath("/org/a11y/atspi/accessible/det_win")
	appPath := dbus.ObjectPath("/org/a11y/atspi/accessible/det_app")

	nodes[atspiRootPath] = &gtk4MockNode{
		role:     "desktop frame",
		name:     "root",
		states:   []uint32{visWord},
		children: []atspiObjRef{{Name: srvName, Path: appPath}},
	}
	nodes[appPath] = &gtk4MockNode{
		role:        "application",
		name:        "DeterminismApp",
		toolkitName: "GTK",
		toolkitVer:  "4.16.0",
		states:      []uint32{visWord},
		children:    []atspiObjRef{{Name: srvName, Path: winPath}},
	}

	// Build a 4-level branching widget tree (6 sections x 4 generic boxes x 3 interactive controls = 97 nodes)
	// with mixed GetChildren and ChildCount+GetChildAtIndex fallback and inverted per-branch jitter so fast
	// later siblings finish ahead of earlier siblings on the D-Bus wire.
	var sectionRefs []atspiObjRef
	for s := range 6 {
		secPath := dbus.ObjectPath(fmt.Sprintf("/org/a11y/atspi/accessible/sec_%d", s))
		sectionRefs = append(sectionRefs, atspiObjRef{Name: srvName, Path: secPath})

		var boxRefs []atspiObjRef
		for b := range 4 {
			boxPath := dbus.ObjectPath(fmt.Sprintf("/org/a11y/atspi/accessible/sec_%d_box_%d", s, b))
			boxRefs = append(boxRefs, atspiObjRef{Name: srvName, Path: boxPath})

			var leafRefs []atspiObjRef
			for k := range 3 {
				leafPath := dbus.ObjectPath(fmt.Sprintf("/org/a11y/atspi/accessible/sec_%d_box_%d_btn_%d", s, b, k))
				leafRefs = append(leafRefs, atspiObjRef{Name: srvName, Path: leafPath})
				nodes[leafPath] = &gtk4MockNode{
					role:      "push button",
					name:      fmt.Sprintf("Btn-%d-%d-%d", s, b, k),
					states:    []uint32{visWord},
					winBounds: atspiExtents{X: int32(10 + k*90), Y: int32(20 + s*60 + b*14), W: 80, H: 12},
					jitter:    time.Duration((5-s)%3) * time.Millisecond,
				}
			}
			nodes[boxPath] = &gtk4MockNode{
				role:        "generic",
				name:        "",
				states:      []uint32{visWord},
				winBounds:   atspiExtents{X: 0, Y: 0, W: 400, H: 50},
				children:    leafRefs,
				useFallback: b%2 == 1, // exercise ChildCount + pipelined GetChildAtIndex fallback too
				jitter:      time.Duration((3-b)%3) * time.Millisecond,
			}
		}

		nodes[secPath] = &gtk4MockNode{
			role:      "panel",
			name:      fmt.Sprintf("Section-%d", s),
			states:    []uint32{visWord},
			winBounds: atspiExtents{X: 0, Y: int32(s * 60), W: 400, H: 58},
			children:  boxRefs,
			jitter:    time.Duration(5-s) * 500 * time.Microsecond,
		}
	}

	nodes[winPath] = &gtk4MockNode{
		role:      "frame",
		name:      "Determinism Window",
		states:    []uint32{visWord},
		winBounds: atspiExtents{X: 0, Y: 0, W: 500, H: 420},
		children:  sectionRefs,
	}

	for path, node := range nodes {
		_ = srvConn.Export(node, path, atspiIfaceAccessible)
		_ = srvConn.Export(node, path, atspiIfaceApplication)
		_ = srvConn.Export(node, path, atspiIfaceComponent)
		_ = srvConn.Export(node, path, "org.freedesktop.DBus.Properties")
	}

	const (
		rootWin = xproto.Window(0x50)
		detWin  = xproto.Window(0x200)
	)
	x11Srv := &fakeX11WireServer{
		root:          rootWin,
		minKC:         8,
		maxKC:         16,
		perKC:         4,
		keymap:        make([]xproto.Keysym, (16-8+1)*4),
		netActiveWin:  detWin,
		inputFocusWin: detWin,
		clientList:    []xproto.Window{detWin},
	}
	atomNormal := x11Srv.intern("_NET_WM_WINDOW_TYPE_NORMAL")
	x11Srv.windows = map[xproto.Window]*fakeX11Win{
		detWin: {
			mapState: xproto.MapStateViewable,
			winClass: xproto.WindowClassInputOutput,
			bounds:   cua.Rect{X: 300, Y: 140, W: 500, H: 420},
			title:    "Determinism Window",
			wmClass:  "DeterminismApp",
			pid:      uint32(os.Getpid()),
			types:    []xproto.Atom{atomNormal},
		},
	}

	x11Backend := startFakeX11WireServer(t, x11Srv)
	atspi := newATSPIClient(func(k string) (string, bool) {
		if k == "AT_SPI_BUS_ADDRESS" {
			return busAddr, true
		}
		return "", false
	})
	t.Cleanup(func() { _ = atspi.Close() })

	drv := newDriver(&linuxBackend{
		display: x11Backend,
		atspi:   atspi,
	})
	ctx := context.Background()

	baseline, err := drv.Snapshot(ctx, SnapshotOptions{})
	if err != nil {
		t.Fatalf("baseline Snapshot failed: %v", err)
	}
	// Expect 1 frame + 6 named sections + (6*4*3 = 72) buttons = 79 elements in strict BFS level order!
	if len(baseline.Elements) != 79 {
		t.Fatalf("expected 79 elements (24 unnamed generic boxes pruned), got %d", len(baseline.Elements))
	}
	if baseline.Elements[0].Name != "Determinism Window" ||
		baseline.Elements[1].Name != "Section-0" ||
		baseline.Elements[6].Name != "Section-5" ||
		baseline.Elements[7].Name != "Btn-0-0-0" ||
		baseline.Elements[78].Name != "Btn-5-3-2" {
		t.Fatalf("unexpected BFS element order: first=%+v sec0=%+v sec5=%+v btn0=%+v last=%+v",
			baseline.Elements[0], baseline.Elements[1], baseline.Elements[6], baseline.Elements[7], baseline.Elements[78])
	}

	// Verify 100% deterministic @e1..@e79 order across repeated sequential and concurrent runs under -race.
	const runs = 10
	texts := make([]string, runs)
	errs := make([]error, runs)
	var wg sync.WaitGroup
	wg.Add(runs)
	for i := range runs {
		go func(idx int) {
			defer wg.Done()
			s, sErr := drv.Snapshot(ctx, SnapshotOptions{})
			if sErr != nil {
				errs[idx] = sErr
				return
			}
			// Strip snapshot=sN header so element lines @e1..@e79 are compared verbatim.
			lines := strings.Split(s.Text(), "\n")
			if len(lines) > 1 {
				texts[idx] = strings.Join(lines[1:], "\n")
			}
		}(i)
	}
	wg.Wait()

	baseLines := strings.Join(strings.Split(baseline.Text(), "\n")[1:], "\n")
	for i := range runs {
		if errs[i] != nil {
			t.Fatalf("concurrent Snapshot[%d] error: %v", i, errs[i])
		}
		if texts[i] != baseLines {
			t.Fatalf("Snapshot[%d] element order drifted from baseline:\ngot:\n%s\nwant:\n%s", i, texts[i], baseLines)
		}
	}
}

type hungATSPINode struct {
	calls   atomic.Int64
	unblock <-chan struct{}
}

func (n *hungATSPINode) GetChildren() ([]atspiObjRef, *dbus.Error) {
	n.calls.Add(1)
	<-n.unblock
	return nil, nil
}

func (n *hungATSPINode) GetState() ([]uint32, *dbus.Error) {
	n.calls.Add(1)
	<-n.unblock
	return nil, nil
}

func (n *hungATSPINode) GetRoleName() (string, *dbus.Error) {
	n.calls.Add(1)
	<-n.unblock
	return "", nil
}

func (n *hungATSPINode) Get(_, _ string) (dbus.Variant, *dbus.Error) {
	n.calls.Add(1)
	<-n.unblock
	return dbus.MakeVariant(""), nil
}

func TestATSPIUnresponsivePeerCircuitBreakerAndGNOMESessionGuard(t *testing.T) {
	t.Parallel()

	t.Run("gnome_session_enables_IsEnabled_without_ScreenReaderEnabled", func(t *testing.T) {
		t.Parallel()

		busAddr := startPrivateDBusDaemon(t)
		srvConn, err := dbus.Connect(busAddr)
		if err != nil {
			t.Fatalf("connect srvConn: %v", err)
		}
		t.Cleanup(func() { _ = srvConn.Close() })

		for _, name := range []string{"org.a11y.Bus", atspiRegistryDest} {
			reply, rErr := srvConn.RequestName(name, dbus.NameFlagDoNotQueue)
			if rErr != nil || reply != dbus.RequestNameReplyPrimaryOwner {
				t.Fatalf("RequestName(%s) = (%v, %v)", name, reply, rErr)
			}
		}

		a11yBus := &statefulA11yBus{addr: busAddr}
		if err := srvConn.Export(a11yBus, "/org/a11y/bus", "org.a11y.Bus"); err != nil {
			t.Fatalf("export org.a11y.Bus: %v", err)
		}
		if err := srvConn.Export(a11yBus, "/org/a11y/bus", "org.freedesktop.DBus.Properties"); err != nil {
			t.Fatalf("export Properties: %v", err)
		}

		rootNode := &dynamicATSPINode{role: "desktop frame", name: "main", ifaces: []string{atspiIfaceAccessible}}
		if err := srvConn.Export(rootNode, atspiRootPath, atspiIfaceAccessible); err != nil {
			t.Fatalf("export root: %v", err)
		}
		if err := srvConn.Export(rootNode, atspiRootPath, "org.freedesktop.DBus.Properties"); err != nil {
			t.Fatalf("export root props: %v", err)
		}

		client := newATSPIClient(func(k string) (string, bool) {
			switch k {
			case "DBUS_SESSION_BUS_ADDRESS":
				return busAddr, true
			case "XDG_CURRENT_DESKTOP":
				return "ubuntu:GNOME", true
			default:
				return "", false
			}
		})
		t.Cleanup(func() { _ = client.Close() })

		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if _, err := client.connection(ctx); err != nil {
			t.Fatalf("client.connection: %v", err)
		}

		isEn, srEn := a11yBus.snapshotStatus()
		if !isEn || srEn {
			t.Fatalf("expected GNOME session to set IsEnabled=true and ScreenReaderEnabled=false, got (%v, %v)", isEn, srEn)
		}
	})

	t.Run("unresponsive_peer_is_bounded_and_circuit_broken_across_windows_and_walk", func(t *testing.T) {
		t.Parallel()

		busAddr := startPrivateDBusDaemon(t)
		regConn, err := dbus.Connect(busAddr)
		if err != nil {
			t.Fatalf("connect regConn: %v", err)
		}
		t.Cleanup(func() { _ = regConn.Close() })

		hungConn, err := dbus.Connect(busAddr)
		if err != nil {
			t.Fatalf("connect hungConn: %v", err)
		}
		t.Cleanup(func() { _ = hungConn.Close() })

		reply, rErr := regConn.RequestName(atspiRegistryDest, dbus.NameFlagDoNotQueue)
		if rErr != nil || reply != dbus.RequestNameReplyPrimaryOwner {
			t.Fatalf("RequestName(%s) = (%v, %v)", atspiRegistryDest, reply, rErr)
		}

		unblock := make(chan struct{})
		t.Cleanup(func() { close(unblock) })
		hungApp := &hungATSPINode{unblock: unblock}
		hungPath := dbus.ObjectPath("/org/a11y/atspi/accessible/root")
		if err := hungConn.Export(hungApp, hungPath, atspiIfaceAccessible); err != nil {
			t.Fatalf("export hung Accessible: %v", err)
		}
		if err := hungConn.Export(hungApp, hungPath, "org.freedesktop.DBus.Properties"); err != nil {
			t.Fatalf("export hung Properties: %v", err)
		}

		visWord := uint32((1 << atspiStateBitVisible) | (1 << atspiStateBitShowing) | (1 << atspiStateBitEnabled) | (1 << atspiStateBitActive))
		regName := regConn.Names()[0]
		hungName := hungConn.Names()[0]

		btnPath := dbus.ObjectPath("/org/a11y/atspi/accessible/btn")
		winPath := dbus.ObjectPath("/org/a11y/atspi/accessible/win")
		appPath := dbus.ObjectPath("/org/a11y/atspi/accessible/app")

		btnNode := &dynamicATSPINode{
			role:   "push button",
			name:   "Calculate",
			ifaces: []string{atspiIfaceAccessible, atspiIfaceComponent},
			states: []uint32{visWord},
			bounds: atspiExtents{X: 20, Y: 40, W: 100, H: 32},
		}
		winNode := &dynamicATSPINode{
			role:     "frame",
			name:     "Calculator",
			ifaces:   []string{atspiIfaceAccessible, atspiIfaceComponent},
			states:   []uint32{visWord},
			bounds:   atspiExtents{X: 10, Y: 10, W: 300, H: 400},
			children: []atspiObjRef{{Name: regName, Path: btnPath}},
		}
		appNode := &dynamicATSPINode{
			role:     "application",
			name:     "gnome-calculator",
			ifaces:   []string{atspiIfaceAccessible, atspiIfaceApplication},
			states:   []uint32{visWord},
			children: []atspiObjRef{{Name: regName, Path: winPath}},
		}
		rootNode := &dynamicATSPINode{
			role:   "desktop frame",
			name:   "main",
			ifaces: []string{atspiIfaceAccessible},
			children: []atspiObjRef{
				{Name: hungName, Path: hungPath},
				{Name: regName, Path: appPath},
			},
		}

		for path, node := range map[dbus.ObjectPath]*dynamicATSPINode{
			atspiRootPath: rootNode,
			appPath:       appNode,
			winPath:       winNode,
			btnPath:       btnNode,
		} {
			if err := regConn.Export(node, path, atspiIfaceAccessible); err != nil {
				t.Fatalf("export %s: %v", path, err)
			}
			if err := regConn.Export(node, path, atspiIfaceComponent); err != nil {
				t.Fatalf("export comp %s: %v", path, err)
			}
			if err := regConn.Export(node, path, "org.freedesktop.DBus.Properties"); err != nil {
				t.Fatalf("export props %s: %v", path, err)
			}
		}

		var nowMu sync.Mutex
		curNow := time.Date(2026, 12, 30, 15, 0, 0, 0, time.UTC)
		client := newATSPIClient(func(k string) (string, bool) {
			if k == "AT_SPI_BUS_ADDRESS" {
				return busAddr, true
			}
			return "", false
		})
		client.callTimeout = 80 * time.Millisecond
		client.deadPeerTTL = 5 * time.Second
		client.now = func() time.Time {
			nowMu.Lock()
			defer nowMu.Unlock()
			return curNow
		}
		t.Cleanup(func() { _ = client.Close() })

		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()

		t0 := time.Now()
		wins, err := client.topLevelWindows(ctx)
		firstDur := time.Since(t0)
		if err != nil {
			t.Fatalf("topLevelWindows: %v", err)
		}
		if len(wins) != 1 || wins[0].Title != "Calculator" {
			t.Fatalf("expected 1 healthy Calculator window despite hung peer, got %+v", wins)
		}
		if firstDur > time.Second {
			t.Fatalf("first topLevelWindows took %v, expected bounded by 80ms callTimeout", firstDur)
		}
		if !client.isPeerDead(hungName) {
			t.Fatalf("expected hung peer %s to be marked unresponsive", hungName)
		}
		callsAfterFirst := hungApp.calls.Load()
		if callsAfterFirst == 0 {
			t.Fatalf("expected hung peer to have been probed at least once")
		}

		// Subsequent full walk skips the circuit-broken hung peer immediately with zero new D-Bus calls.
		elems, err := client.elements(ctx, "", nil)
		if err != nil {
			t.Fatalf("elements: %v", err)
		}
		if len(elems) < 1 {
			t.Fatalf("expected healthy elements despite hung peer, got %d", len(elems))
		}
		if gotCalls := hungApp.calls.Load(); gotCalls != callsAfterFirst {
			t.Fatalf("expected 0 new D-Bus calls to circuit-broken peer, got %d -> %d", callsAfterFirst, gotCalls)
		}

		// Advance past deadPeerTTL -> peer becomes eligible for re-probe if recovered.
		nowMu.Lock()
		curNow = curNow.Add(6 * time.Second)
		nowMu.Unlock()
		if client.isPeerDead(hungName) {
			t.Fatalf("expected dead-peer entry to expire after TTL")
		}
	})
}

type rootViewATSPINode struct {
	dynamicATSPINode
	attrs        map[string]string
	attrCalls    atomic.Int64
	onGetAttrsFn func()
}

func (n *rootViewATSPINode) GetAttributes() (map[string]string, *dbus.Error) {
	n.attrCalls.Add(1)
	if n.onGetAttrsFn != nil {
		n.onGetAttrsFn()
	}
	out := make(map[string]string, len(n.attrs))
	for k, v := range n.attrs {
		out[k] = v
	}
	return out, nil
}

func TestATSPIGetAttributesWakesLazyChromiumRootViewWebContents(t *testing.T) {
	t.Parallel()

	busAddr := startPrivateDBusDaemon(t)
	conn, err := dbus.Connect(busAddr)
	if err != nil {
		t.Fatalf("connect AT-SPI2 bus: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if reply, rErr := conn.RequestName(atspiRegistryDest, dbus.NameFlagDoNotQueue); rErr != nil || reply != dbus.RequestNameReplyPrimaryOwner {
		t.Fatalf("RequestName(%s) = (%v, %v)", atspiRegistryDest, reply, rErr)
	}

	peerConn, err := dbus.Connect(busAddr)
	if err != nil {
		t.Fatalf("connect peerConn: %v", err)
	}
	t.Cleanup(func() { _ = peerConn.Close() })
	peerName := peerConn.Names()[0]

	visWord := uint32((1 << atspiStateBitVisible) | (1 << atspiStateBitShowing) | (1 << atspiStateBitEnabled))

	appPath := dbus.ObjectPath("/org/a11y/atspi/accessible/app")
	electronFramePath := dbus.ObjectPath("/org/a11y/atspi/accessible/1")
	docPath := dbus.ObjectPath("/org/a11y/atspi/accessible/2")
	folderPath := dbus.ObjectPath("/org/a11y/atspi/accessible/3")
	emptyRootViewPath := dbus.ObjectPath("/org/a11y/atspi/accessible/4")

	docNode := &dynamicATSPINode{
		role:     "document web",
		name:     "Obsidian Vault",
		ifaces:   []string{atspiIfaceAccessible, atspiIfaceComponent},
		states:   []uint32{visWord},
		bounds:   atspiExtents{X: 66, Y: 32, W: 1854, H: 1048},
		children: []atspiObjRef{{Name: peerName, Path: folderPath}},
	}
	folderNode := &dynamicATSPINode{
		role:   "tree item",
		name:   "Personal",
		ifaces: []string{atspiIfaceAccessible, atspiIfaceComponent},
		states: []uint32{visWord},
		bounds: atspiExtents{X: 120, Y: 140, W: 180, H: 26},
	}

	var electronFrame *rootViewATSPINode
	electronFrame = &rootViewATSPINode{
		dynamicATSPINode: dynamicATSPINode{
			role:   "frame",
			name:   "Obsidian 1.16.2",
			ifaces: []string{atspiIfaceAccessible, atspiIfaceComponent},
			states: []uint32{visWord},
			bounds: atspiExtents{X: 66, Y: 32, W: 1854, H: 1048},
			// Initially dormant: Chromium returns a null placeholder child until GetAttributes wakes AXMode::kWebContents.
			children: []atspiObjRef{{Name: peerName, Path: atspiNullPath}},
		},
		attrs: map[string]string{"class": "RootView", "explicit-name": "true"},
		onGetAttrsFn: func() {
			go func() {
				time.Sleep(40 * time.Millisecond)
				electronFrame.mu.Lock()
				electronFrame.children = []atspiObjRef{{Name: peerName, Path: docPath}}
				electronFrame.mu.Unlock()
			}()
		},
	}

	emptyRootView := &rootViewATSPINode{
		dynamicATSPINode: dynamicATSPINode{
			role:   "frame",
			name:   "Task Manager",
			ifaces: []string{atspiIfaceAccessible, atspiIfaceComponent},
			states: []uint32{visWord},
			bounds: atspiExtents{X: 100, Y: 100, W: 600, H: 400},
		},
		attrs: map[string]string{"class": "RootView"},
	}

	appNode := &dynamicATSPINode{
		role:   "application",
		name:   "obsidian",
		ifaces: []string{atspiIfaceAccessible},
		states: []uint32{visWord},
		children: []atspiObjRef{
			{Name: peerName, Path: electronFramePath},
			{Name: peerName, Path: emptyRootViewPath},
		},
	}
	rootNode := &dynamicATSPINode{
		role:     "desktop frame",
		name:     "root",
		ifaces:   []string{atspiIfaceAccessible},
		states:   []uint32{visWord},
		children: []atspiObjRef{{Name: peerName, Path: appPath}},
	}

	_ = conn.Export(rootNode, atspiRootPath, atspiIfaceAccessible)
	_ = conn.Export(rootNode, atspiRootPath, "org.freedesktop.DBus.Properties")

	for path, node := range map[dbus.ObjectPath]any{
		appPath:           appNode,
		electronFramePath: electronFrame,
		docPath:           docNode,
		folderPath:        folderNode,
		emptyRootViewPath: emptyRootView,
	} {
		_ = peerConn.Export(node, path, atspiIfaceAccessible)
		_ = peerConn.Export(node, path, atspiIfaceComponent)
		_ = peerConn.Export(node, path, "org.freedesktop.DBus.Properties")
	}

	client := &atspiClient{
		env: func(k string) (string, bool) {
			if k == "AT_SPI_BUS_ADDRESS" {
				return busAddr, true
			}
			return "", false
		},
		now:               time.Now,
		webContentsWarmup: 350 * time.Millisecond,
	}
	t.Cleanup(func() { _ = client.Close() })

	// 1. First window-scoped walk on dormant Electron RootView calls GetAttributes once,
	// wakes AXMode::kWebContents, and returns frame + document web + Personal treeitem!
	winID := formatATSPIWindowID(peerName, electronFramePath)
	elems, err := client.elements(context.Background(), winID, nil)
	if err != nil {
		t.Fatalf("elements(Obsidian): %v", err)
	}
	if len(elems) != 3 || elems[2].Name != "Personal" {
		t.Fatalf("expected [frame, document web, Personal], got %+v", elems)
	}
	if got := electronFrame.attrCalls.Load(); got != 1 {
		t.Fatalf("expected exactly 1 GetAttributes probe on Obsidian frame, got %d", got)
	}

	// 2. Subsequent walk sees hasWebDoc=true -> 0 extra GetAttributes probes.
	elems2, err := client.elements(context.Background(), winID, nil)
	if err != nil || len(elems2) != 3 {
		t.Fatalf("second elements(Obsidian): len=%d err=%v", len(elems2), err)
	}
	if got := electronFrame.attrCalls.Load(); got != 1 {
		t.Fatalf("expected 0 new GetAttributes probes on warm frame, got %d", got)
	}

	// 3. RootView dialog without web contents is probed at most once and memoized on subsequent calls.
	emptyWinID := formatATSPIWindowID(peerName, emptyRootViewPath)
	if _, err := client.elements(context.Background(), emptyWinID, nil); err != nil {
		t.Fatalf("first elements(emptyRootView): %v", err)
	}
	tSecond := time.Now()
	if _, err := client.elements(context.Background(), emptyWinID, nil); err != nil {
		t.Fatalf("second elements(emptyRootView): %v", err)
	}
	if dur := time.Since(tSecond); dur > 100*time.Millisecond {
		t.Fatalf("memoized emptyRootView took %v, expected immediate return without warmup poll", dur)
	}
	if got := emptyRootView.attrCalls.Load(); got != 1 {
		t.Fatalf("expected emptyRootView probed once, got %d", got)
	}
}

func TestX11RussianGroupAcceleratorPunctuationVsTypeText(t *testing.T) {
	t.Parallel()

	const (
		minKC    = xproto.Keycode(8)
		maxKC    = xproto.Keycode(70)
		perKC    = 4
		kcCtrlL  = xproto.Keycode(37)
		kcShiftL = xproto.Keycode(50)
		kcComma  = xproto.Keycode(59)
		kcPeriod = xproto.Keycode(60)
		kcSlash  = xproto.Keycode(61)
		kcAltL   = xproto.Keycode(64)
		kcSuperL = xproto.Keycode(65)
	)
	keymap := make([]xproto.Keysym, (int(maxKC)-int(minKC)+1)*perKC)
	setRow := func(kc xproto.Keycode, g0, g0Shift, g1, g1Shift xproto.Keysym) {
		base := (int(kc) - int(minKC)) * perKC
		keymap[base+0] = g0
		keymap[base+1] = g0Shift
		keymap[base+2] = g1
		keymap[base+3] = g1Shift
	}
	setRow(kcCtrlL, keysymControlL, 0, keysymControlL, 0)
	setRow(kcShiftL, keysymShiftL, 0, keysymShiftL, 0)
	setRow(kcAltL, keysymAltL, 0, keysymAltL, 0)
	setRow(kcSuperL, keysymSuperL, 0, keysymSuperL, 0)
	// Real Ubuntu en+ru (ЙЦУКЕН) punctuation rows:
	// keycode 59 = comma less Cyrillic_be Cyrillic_BE
	// keycode 60 = period greater Cyrillic_yu Cyrillic_YU
	// keycode 61 = slash question period comma
	setRow(kcComma, ',', '<', 0x06c2, 0x06e2)
	setRow(kcPeriod, '.', '>', 0x06c0, 0x06e0)
	setRow(kcSlash, '/', '?', '.', ',')

	srv := &fakeX11WireServer{
		root:           0x1,
		minKC:          minKC,
		maxKC:          maxKC,
		perKC:          perKC,
		keymap:         keymap,
		activeXKBGroup: 1, // Russian layout active!
	}
	b := startFakeX11WireServer(t, srv)
	t.Cleanup(func() { _ = b.Close() })

	takeEvents := func() []fakeX11KeyEvent {
		srv.mu.Lock()
		defer srv.mu.Unlock()
		out := slices.Clone(srv.keyEvents)
		srv.keyEvents = nil
		return out
	}

	ctx := context.Background()

	// 1. Control+comma under active Russian group 1 must press physical Group 0 keycode 59 without Shift_L.
	if err := b.PressKey(ctx, "Control+comma"); err != nil {
		t.Fatalf("PressKey(Control+comma): %v", err)
	}
	wantCtrlComma := []fakeX11KeyEvent{
		{keycode: kcCtrlL, press: true},
		{keycode: kcComma, press: true},
		{keycode: kcComma, press: false},
		{keycode: kcCtrlL, press: false},
	}
	if got := takeEvents(); !slices.Equal(got, wantCtrlComma) {
		t.Fatalf("PressKey(Control+comma) events = %+v, want %+v (no Shift_L / kcSlash)", got, wantCtrlComma)
	}

	// 2. Control+period under active Russian group 1 must press physical Group 0 keycode 60, not keycode 61.
	if err := b.PressKey(ctx, "Control+period"); err != nil {
		t.Fatalf("PressKey(Control+period): %v", err)
	}
	wantCtrlPeriod := []fakeX11KeyEvent{
		{keycode: kcCtrlL, press: true},
		{keycode: kcPeriod, press: true},
		{keycode: kcPeriod, press: false},
		{keycode: kcCtrlL, press: false},
	}
	if got := takeEvents(); !slices.Equal(got, wantCtrlPeriod) {
		t.Fatalf("PressKey(Control+period) events = %+v, want %+v", got, wantCtrlPeriod)
	}

	// 3. Alt+slash and Super+comma also resolve through Group 0 physical keycodes without phantom Shift.
	if err := b.PressKey(ctx, "Alt+slash"); err != nil {
		t.Fatalf("PressKey(Alt+slash): %v", err)
	}
	wantAltSlash := []fakeX11KeyEvent{
		{keycode: kcAltL, press: true},
		{keycode: kcSlash, press: true},
		{keycode: kcSlash, press: false},
		{keycode: kcAltL, press: false},
	}
	if got := takeEvents(); !slices.Equal(got, wantAltSlash) {
		t.Fatalf("PressKey(Alt+slash) events = %+v, want %+v", got, wantAltSlash)
	}
	if err := b.PressKey(ctx, "Super+comma"); err != nil {
		t.Fatalf("PressKey(Super+comma): %v", err)
	}
	wantSuperComma := []fakeX11KeyEvent{
		{keycode: kcSuperL, press: true},
		{keycode: kcComma, press: true},
		{keycode: kcComma, press: false},
		{keycode: kcSuperL, press: false},
	}
	if got := takeEvents(); !slices.Equal(got, wantSuperComma) {
		t.Fatalf("PressKey(Super+comma) events = %+v, want %+v", got, wantSuperComma)
	}

	// 4. TypeText(",") under active Russian group 1 must still type a Russian comma via Shift_L + keycode 61.
	if err := b.TypeText(ctx, ","); err != nil {
		t.Fatalf("TypeText(\",\"): %v", err)
	}
	wantTypeComma := []fakeX11KeyEvent{
		{keycode: kcShiftL, press: true},
		{keycode: kcSlash, press: true},
		{keycode: kcSlash, press: false},
		{keycode: kcShiftL, press: false},
	}
	if got := takeEvents(); !slices.Equal(got, wantTypeComma) {
		t.Fatalf("TypeText(\",\") events = %+v, want %+v", got, wantTypeComma)
	}
}

func TestLegacyX11CyrillicKeysymMappingCoversAll66RussianLetters(t *testing.T) {
	t.Parallel()

	pairs := []struct {
		legacy xproto.Keysym
		r      rune
	}{
		{0x06a3, 'ё'}, {0x06b3, 'Ё'}, {0x06b0, '№'},
		{0x06a4, 'є'}, {0x06a6, 'і'}, {0x06a7, 'ї'}, {0x06ad, 'ґ'}, {0x06ae, 'ў'},
		{0x06b4, 'Є'}, {0x06b6, 'І'}, {0x06b7, 'Ї'}, {0x06bd, 'Ґ'}, {0x06be, 'Ў'},
		{0x06c1, 'а'}, {0x06c2, 'б'}, {0x06d7, 'в'}, {0x06c7, 'г'}, {0x06c4, 'д'}, {0x06c5, 'е'},
		{0x06d6, 'ж'}, {0x06da, 'з'}, {0x06c9, 'и'}, {0x06ca, 'й'}, {0x06cb, 'к'}, {0x06cc, 'л'},
		{0x06cd, 'м'}, {0x06ce, 'н'}, {0x06cf, 'о'}, {0x06d0, 'п'}, {0x06d2, 'р'}, {0x06d3, 'с'},
		{0x06d4, 'т'}, {0x06d5, 'у'}, {0x06c6, 'ф'}, {0x06c8, 'х'}, {0x06c3, 'ц'}, {0x06de, 'ч'},
		{0x06db, 'ш'}, {0x06dd, 'щ'}, {0x06df, 'ъ'}, {0x06d9, 'ы'}, {0x06d8, 'ь'}, {0x06dc, 'э'},
		{0x06c0, 'ю'}, {0x06d1, 'я'},
		{0x06e1, 'А'}, {0x06e2, 'Б'}, {0x06f7, 'В'}, {0x06e7, 'Г'}, {0x06e4, 'Д'}, {0x06e5, 'Е'},
		{0x06f6, 'Ж'}, {0x06fa, 'З'}, {0x06e9, 'И'}, {0x06ea, 'Й'}, {0x06eb, 'К'}, {0x06ec, 'Л'},
		{0x06ed, 'М'}, {0x06ee, 'Н'}, {0x06ef, 'О'}, {0x06f0, 'П'}, {0x06f2, 'Р'}, {0x06f3, 'С'},
		{0x06f4, 'Т'}, {0x06f5, 'У'}, {0x06e6, 'Ф'}, {0x06e8, 'Х'}, {0x06e3, 'Ц'}, {0x06fe, 'Ч'},
		{0x06fb, 'Ш'}, {0x06fd, 'Щ'}, {0x06ff, 'Ъ'}, {0x06f9, 'Ы'}, {0x06f8, 'Ь'}, {0x06fc, 'Э'},
		{0x06e0, 'Ю'}, {0x06f1, 'Я'},
	}
	seenRu := make(map[rune]bool, 66)
	for _, p := range pairs {
		got, ok := legacyX11KeysymToUnicode(p.legacy)
		want := xproto.Keysym(runeToKeysym(p.r))
		if !ok || got != want {
			t.Fatalf("legacyX11KeysymToUnicode(%#04x) = (%#x, %v), want (%#x, true) for %q", p.legacy, got, ok, want, p.r)
		}
		if (p.r >= 'а' && p.r <= 'я') || (p.r >= 'А' && p.r <= 'Я') || p.r == 'ё' || p.r == 'Ё' {
			seenRu[p.r] = true
		}
	}
	if len(seenRu) != 66 {
		t.Fatalf("covered %d Russian letters, want all 66 (а..я + А..Я + ё + Ё)", len(seenRu))
	}
	if _, ok := legacyX11KeysymToUnicode(0x06a0); ok {
		t.Fatal("expected 0x06a0 to return ok=false")
	}
	if _, ok := legacyX11KeysymToUnicode(0x0700); ok {
		t.Fatal("expected 0x0700 to return ok=false")
	}
}

func TestX11BilingualTypeTextSwitchesXKBGroupWithoutScratchRemapAndRestoresGroup(t *testing.T) {
	t.Parallel()

	const (
		minKC    = xproto.Keycode(8)
		maxKC    = xproto.Keycode(140)
		perKC    = 4
		kcShiftL = xproto.Keycode(9)
	)
	keymap := make([]xproto.Keysym, (int(maxKC)-int(minKC)+1)*perKC)
	setRow := func(kc xproto.Keycode, g0, g0Shift, g1, g1Shift xproto.Keysym) {
		base := (int(kc) - int(minKC)) * perKC
		keymap[base+0] = g0
		keymap[base+1] = g0Shift
		keymap[base+2] = g1
		keymap[base+3] = g1Shift
	}
	setRow(kcShiftL, keysymShiftL, 0, keysymShiftL, 0)

	nextKC := xproto.Keycode(10)
	// Group 0: full Latin a..z / A..Z on 26 keys; Group 1: legacy KOI8-R Cyrillic letters on the same physical keys + remaining 7 keys.
	ruLower := []xproto.Keysym{
		0x06c1, 0x06c2, 0x06d7, 0x06c7, 0x06c4, 0x06c5, 0x06a3, 0x06d6, 0x06da, 0x06c9, 0x06ca,
		0x06cb, 0x06cc, 0x06cd, 0x06ce, 0x06cf, 0x06d0, 0x06d2, 0x06d3, 0x06d4, 0x06d5, 0x06c6,
		0x06c8, 0x06c3, 0x06de, 0x06db, 0x06dd, 0x06df, 0x06d9, 0x06d8, 0x06dc, 0x06c0, 0x06d1,
	}
	ruUpper := []xproto.Keysym{
		0x06e1, 0x06e2, 0x06f7, 0x06e7, 0x06e4, 0x06e5, 0x06b3, 0x06f6, 0x06fa, 0x06e9, 0x06ea,
		0x06eb, 0x06ec, 0x06ed, 0x06ee, 0x06ef, 0x06f0, 0x06f2, 0x06f3, 0x06f4, 0x06f5, 0x06e6,
		0x06e8, 0x06e3, 0x06fe, 0x06fb, 0x06fd, 0x06ff, 0x06f9, 0x06f8, 0x06fc, 0x06e0, 0x06f1,
	}
	for i := range 33 {
		var g0, g0s xproto.Keysym
		if i < 26 {
			g0 = xproto.Keysym('a' + i)
			g0s = xproto.Keysym('A' + i)
		} else {
			// Bracket/punctuation physical keys hosting remaining Cyrillic letters on ЙЦУКЕН.
			extras := [][2]xproto.Keysym{
				{'[', '{'}, {']', '}'}, {';', ':'}, {'\'', '"'}, {',', '<'}, {'.', '>'}, {'`', '~'},
			}
			g0 = extras[i-26][0]
			g0s = extras[i-26][1]
		}
		setRow(nextKC, g0, g0s, ruLower[i], ruUpper[i])
		nextKC++
	}
	// Shared digits, space, hyphen/em-dash, equals, parens, slash/Russian punctuation:
	digitShiftG0 := ")!@#$%^&*("
	digitShiftG1 := []xproto.Keysym{')', '!', '"', 0x06b0, ';', '%', ':', '?', '*', '('}
	for d := range 10 {
		ch := xproto.Keysym('0' + d)
		setRow(nextKC, ch, xproto.Keysym(digitShiftG0[d]), ch, digitShiftG1[d])
		nextKC++
	}
	setRow(nextKC, ' ', ' ', ' ', ' ')
	nextKC++
	setRow(nextKC, '-', '_', '-', '_')
	nextKC++
	setRow(nextKC, '=', '+', '=', '+')
	nextKC++
	setRow(nextKC, '/', '?', '.', ',')
	nextKC++
	setRow(nextKC, xproto.Keysym(runeToKeysym('—')), 0, xproto.Keysym(runeToKeysym('—')), 0)

	decodeTypedSym := func(sym xproto.Keysym) rune {
		if uSym, ok := legacyX11KeysymToUnicode(sym); ok {
			sym = uSym
		}
		if sym >= 0x20 && sym <= 0x7e {
			return rune(sym)
		}
		if (sym & 0xff000000) == 0x01000000 {
			return rune(sym & 0x00ffffff)
		}
		return '?'
	}

	srv := &fakeX11WireServer{
		root:           0x1,
		minKC:          minKC,
		maxKC:          maxKC,
		perKC:          perKC,
		keymap:         keymap,
		activeXKBGroup: 1, // Start in Russian layout (group 1)!
	}
	b := startFakeX11WireServer(t, srv)
	t.Cleanup(func() { _ = b.Close() })

	input := "Запусти Obsidian на ноутбуке (vision=false) — 33 буквы ёжик ЭЮЯ!"
	if err := b.TypeText(context.Background(), input); err != nil {
		t.Fatalf("TypeText bilingual: %v", err)
	}

	srv.mu.Lock()
	gotRemaps := srv.remapCount
	gotFinalGroup := srv.activeXKBGroup
	gotLocks := slices.Clone(srv.lockedGroups)
	gotSyms := slices.Clone(srv.typedKeysyms)
	srv.typedKeysyms = nil
	srv.lockedGroups = nil
	srv.mu.Unlock()

	if gotRemaps != 0 {
		t.Fatalf("ChangeKeyboardMapping count = %d, want 0 (pure XKB group switching)", gotRemaps)
	}
	if gotFinalGroup != 1 {
		t.Fatalf("final activeXKBGroup = %d, want 1 (restored Russian layout)", gotFinalGroup)
	}
	if len(gotLocks) < 4 || !slices.Contains(gotLocks, 0) || !slices.Contains(gotLocks, 1) {
		t.Fatalf("lockedGroups = %v, expected 1<->0 X_kbLatchLockState transitions", gotLocks)
	}
	var gotText strings.Builder
	for _, sym := range gotSyms {
		gotText.WriteRune(decodeTypedSym(sym))
	}
	if gotText.String() != input {
		t.Fatalf("typed text = %q, want %q", gotText.String(), input)
	}

	// Ending on a Group 0 (Latin) suffix when started in Group 1 MUST restore activeXKBGroup back to 1 via defer.
	tailInput := "Открой Obsidian"
	if err := b.TypeText(context.Background(), tailInput); err != nil {
		t.Fatalf("TypeText(tail Latin): %v", err)
	}
	srv.mu.Lock()
	tailRemaps := srv.remapCount
	tailFinalGroup := srv.activeXKBGroup
	tailSyms := slices.Clone(srv.typedKeysyms)
	srv.mu.Unlock()
	if tailRemaps != 0 || tailFinalGroup != 1 {
		t.Fatalf("after Latin-ending TypeText: remaps=%d finalGroup=%d, want remaps=0 finalGroup=1", tailRemaps, tailFinalGroup)
	}
	var gotTail strings.Builder
	for _, sym := range tailSyms {
		gotTail.WriteRune(decodeTypedSym(sym))
	}
	if gotTail.String() != tailInput {
		t.Fatalf("typed tail text = %q, want %q", gotTail.String(), tailInput)
	}
}
