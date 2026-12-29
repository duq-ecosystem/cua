//go:build linux

package desktop

import (
	"context"
	"errors"
	"image"
	"image/color"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/duq-ecosystem/cua"
	"github.com/godbus/dbus/v5"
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

	t.Run("rotates_8_slot_pool_reuses_mapped_syncs_before_reuse_and_restores", func(t *testing.T) {
		t.Parallel()

		const (
			minKC = xproto.Keycode(8)
			maxKC = xproto.Keycode(21)
			perKC = 4
		)
		// Keycodes 8..10 have ASCII keys; 11..21 (11 keycodes) are unused so pool caps at 8 (11..18).
		keysyms := make([]xproto.Keysym, (int(maxKC)-int(minKC)+1)*perKC)
		keysyms[0*perKC+0] = 'a'
		keysyms[0*perKC+1] = 'A'
		keysyms[1*perKC+0] = 'b'
		keysyms[1*perKC+1] = 'B'
		keysyms[2*perKC+0] = 'c'
		keysyms[2*perKC+1] = 'C'

		km, pool := buildX11Keymap(minKC, maxKC, perKC, keysyms)
		if len(pool.pool) != maxX11ScratchPoolSize {
			t.Fatalf("expected pool size %d, got %d (%v)", maxX11ScratchPoolSize, len(pool.pool), pool.pool)
		}
		// Mutate input slice after build to verify origRows were cloned.
		keysyms[3*perKC] = 0xdeadbeef

		if _, ok := km['a']; !ok {
			t.Fatal("expected 'a' in static keymap")
		}

		type mapOp struct {
			kind  string
			kc    xproto.Keycode
			perKC int
			row   []xproto.Keysym
		}
		var ops []mapOp
		changeFn := func(kc xproto.Keycode, width int, row []xproto.Keysym) {
			ops = append(ops, mapOp{
				kind:  "remap",
				kc:    kc,
				perKC: width,
				row:   append([]xproto.Keysym(nil), row...),
			})
		}
		syncFn := func() {
			ops = append(ops, mapOp{kind: "sync"})
		}

		// "Привет мир 🚀" has 12 runes and 9 unique unmapped runes:
		// П, р, и, в, е, т, ' ', м, 🚀 (with repeats for и, р, ' ').
		syms := textToKeysyms("Привет мир 🚀")
		gotKCs := make([]xproto.Keycode, len(syms))
		for i, rawSym := range syms {
			binding, err := pool.resolve(xproto.Keysym(rawSym), changeFn, syncFn)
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
		// 0 ops for the 3 repeated runes (и, р, ' '),
		// 1 pre-reuse sync + 1 remap + 1 post-remap sync for 🚀 (3 ops) => 19 ops total.
		if len(ops) != 19 {
			t.Fatalf("expected 19 map/sync ops, got %d: %+v", len(ops), ops)
		}
		if ops[16].kind != "sync" || ops[17].kind != "remap" || ops[17].kc != 11 || ops[18].kind != "sync" {
			t.Fatalf("expected pre-reuse sync before overwriting slot 11, got ops[16:19]=%+v", ops[16:])
		}
		wantRocketSym := xproto.Keysym(runeToKeysym('🚀'))
		wantRocketRow := []xproto.Keysym{wantRocketSym, wantRocketSym, 0, 0}
		if ops[17].perKC != perKC || !reflect.DeepEqual(ops[17].row, wantRocketRow) {
			t.Fatalf("unexpected remap row for 🚀: perKC=%d row=%#x, want perKC=%d row=%#x", ops[17].perKC, ops[17].row, perKC, wantRocketRow)
		}

		// Close-time restoration restores all 8 modified keycodes with exact perKC zero rows and 1 trailing sync.
		ops = nil
		pool.restore(changeFn, syncFn)
		if len(ops) != 9 {
			t.Fatalf("expected 8 restores + 1 sync (9 ops), got %d: %+v", len(ops), ops)
		}
		wantZeroRow := make([]xproto.Keysym, perKC)
		for i := range maxX11ScratchPoolSize {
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

	t.Run("falls_back_to_maxKC_and_restores_nonempty_original_row", func(t *testing.T) {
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

		var restoredRow []xproto.Keysym
		var restoredKC xproto.Keycode
		syncCount := 0
		changeFn := func(kc xproto.Keycode, _ int, row []xproto.Keysym) {
			restoredKC = kc
			restoredRow = append([]xproto.Keysym(nil), row...)
		}
		syncFn := func() { syncCount++ }

		binding, err := pool.resolve(xproto.Keysym(runeToKeysym('🚀')), changeFn, syncFn)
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
