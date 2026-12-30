//go:build linux

package desktop

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/fnv"
	"image"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/duq-ecosystem/cua"
)

const (
	keysymBackSpace = 0xff08
	keysymTab       = 0xff09
	keysymReturn    = 0xff0d
	keysymPause     = 0xff13
	keysymEscape    = 0xff1b
	keysymHome      = 0xff50
	keysymLeft      = 0xff51
	keysymUp        = 0xff52
	keysymRight     = 0xff53
	keysymDown      = 0xff54
	keysymPageUp    = 0xff55
	keysymPageDown  = 0xff56
	keysymEnd       = 0xff57
	keysymPrint     = 0xff61
	keysymInsert    = 0xff63
	keysymMenu      = 0xff67
	keysymKPEnter   = 0xff8d
	keysymF1        = 0xffbe
	keysymShiftL    = 0xffe1
	keysymControlL  = 0xffe3
	keysymCapsLock  = 0xffe5
	keysymAltL      = 0xffe9
	keysymSuperL    = 0xffeb
	keysymDelete    = 0xffff
	keysymSpace     = 0x0020
)

type linuxDisplayBackend interface {
	Windows(ctx context.Context) ([]Window, error)
	FocusWindow(ctx context.Context, id string) error
	CaptureImage(ctx context.Context, crop *cua.Rect, windowID string) (img image.Image, originX, originY int, err error)
	MoveMouse(ctx context.Context, x, y int) error
	ClickMouse(ctx context.Context, x, y int, button mouseButton, count int) error
	DragMouse(ctx context.Context, fromX, fromY, toX, toY int) error
	ScrollMouse(ctx context.Context, x, y int, move bool, deltaX, deltaY int) error
	TypeText(ctx context.Context, text string) error
	PressKey(ctx context.Context, key string) error
	CursorPos() (x, y int, ok bool)
	Close() error
}

type linuxBackend struct {
	display linuxDisplayBackend
	atspi   *atspiClient
}

func openPlatformBackend(stateDir string, env func(string) (string, bool)) (platformBackend, error) {
	if env == nil {
		env = func(string) (string, bool) { return "", false }
	}
	waylandDisplay, _ := env("WAYLAND_DISPLAY")
	waylandDisplay = strings.TrimSpace(waylandDisplay)
	x11Display, _ := env("DISPLAY")
	x11Display = strings.TrimSpace(x11Display)
	if waylandDisplay == "" && x11Display == "" {
		waylandDisplay = discoverWaylandSocket(env)
	}

	if waylandDisplay == "" && x11Display == "" {
		return nil, ErrNoDisplay
	}

	sessionType, _ := env("XDG_SESSION_TYPE")
	sessionType = strings.TrimSpace(sessionType)

	atspi := newATSPIClient(env)
	preferWayland := waylandDisplay != "" && (strings.EqualFold(sessionType, "wayland") || x11Display == "")

	var display linuxDisplayBackend
	var err error

	if preferWayland {
		display, err = openWaylandBackend(stateDir, env, atspi)
		if err != nil && x11Display != "" {
			display, err = openX11Backend(x11Display)
		}
	} else {
		display, err = openX11Backend(x11Display)
		if err != nil && waylandDisplay != "" {
			display, err = openWaylandBackend(stateDir, env, atspi)
		}
	}
	if err != nil {
		_ = atspi.Close()
		return nil, err
	}

	return &linuxBackend{
		display: display,
		atspi:   atspi,
	}, nil
}

func discoverWaylandSocket(env func(string) (string, bool)) string {
	runtimeDir, _ := env("XDG_RUNTIME_DIR")
	runtimeDir = strings.TrimSpace(runtimeDir)
	if runtimeDir == "" {
		return ""
	}
	entries, err := os.ReadDir(runtimeDir)
	if err != nil {
		return ""
	}
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, "wayland-") || strings.HasSuffix(name, ".lock") {
			continue
		}
		info, sErr := entry.Info()
		if sErr == nil && info.Mode()&os.ModeSocket != 0 {
			return name
		}
	}
	return ""
}

func (b *linuxBackend) Windows(ctx context.Context) ([]Window, error) {
	return b.display.Windows(ctx)
}

func (b *linuxBackend) FocusWindow(ctx context.Context, id string) error {
	return b.display.FocusWindow(ctx, id)
}

type linuxLayeredDisplay interface {
	WindowLayers(ctx context.Context) (visibleTopToBottom, excluded []Window, err error)
}

func (b *linuxBackend) Elements(ctx context.Context, windowID string) ([]rawElement, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if b.atspi == nil {
		return nil, nil
	}

	if windowID == "" {
		if ld, ok := b.display.(linuxLayeredDisplay); ok {
			if elems, handled, err := b.unoccludedElements(ctx, ld); err != nil {
				if ctxErr := ctx.Err(); ctxErr != nil {
					return nil, ctxErr
				}
				return nil, nil
			} else if handled {
				return elems, nil
			}
		}
	}

	var targetBounds *cua.Rect
	if windowID != "" && !strings.HasPrefix(windowID, "atspi:") {
		if wins, err := b.display.Windows(ctx); err == nil {
			for _, w := range wins {
				if w.ID == windowID && w.Bounds.W > 0 && w.Bounds.H > 0 {
					bounds := w.Bounds
					targetBounds = &bounds
					matched := false
					if atspiWins, aerr := b.atspi.topLevelWindows(ctx); aerr == nil {
						if matchedID, ok := matchATSPIWindow(w, atspiWins); ok {
							windowID = matchedID
							matched = true
						}
					}
					if !matched && b.atspi.recentlyActivated() {
						if werr := b.atspi.waitActivation(ctx); werr != nil && ctx.Err() != nil {
							return nil, ctx.Err()
						}
						if atspiWins, aerr := b.atspi.topLevelWindows(ctx); aerr == nil {
							if matchedID, ok := matchATSPIWindow(w, atspiWins); ok {
								windowID = matchedID
							}
						}
					}
					break
				}
			}
		}
	}

	elems, err := b.atspi.elements(ctx, windowID, targetBounds)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		// Minimal displays such as Xvfb may run without an AT-SPI2 bus; return
		// an empty element slice so visual snapshots continue to succeed.
		return nil, nil
	}
	return elems, nil
}

func (b *linuxBackend) unoccludedElements(ctx context.Context, ld linuxLayeredDisplay) ([]rawElement, bool, error) {
	visible, excluded, err := ld.WindowLayers(ctx)
	if err != nil || (len(visible) == 0 && len(excluded) == 0) {
		return nil, false, nil
	}
	atspiWins, err := b.atspi.topLevelWindows(ctx)
	if err != nil || len(atspiWins) == 0 {
		return nil, false, nil
	}

	knownX11Bus := make(map[string]bool, len(visible)+len(excluded))
	excludedATSPI := make(map[string]bool, len(excluded))
	for _, ex := range excluded {
		if matchedID, ok := matchExcludedATSPIWindow(ex, atspiWins); ok {
			excludedATSPI[matchedID] = true
			if bus, _, pok := parseATSPIWindowID(matchedID); pok {
				knownX11Bus[bus] = true
			}
		}
	}

	handledATSPI := make(map[string]bool, len(visible))
	occluders := make([]cua.Rect, 0, len(visible))
	var out []rawElement

	for _, w := range visible {
		if err := ctx.Err(); err != nil {
			return nil, true, err
		}
		matchedID, ok := matchATSPIWindow(w, atspiWins)
		if ok {
			handledATSPI[matchedID] = true
			if bus, _, pok := parseATSPIWindowID(matchedID); pok {
				knownX11Bus[bus] = true
			}
			if !rectContainedInAny(w.Bounds, occluders) {
				wBounds := w.Bounds
				wElems, wErr := b.atspi.elements(ctx, matchedID, &wBounds)
				if wErr != nil && ctx.Err() != nil {
					return nil, true, ctx.Err()
				}
				out = appendUnoccludedElements(out, wElems, occluders)
			}
		}
		if w.Bounds.W > 0 && w.Bounds.H > 0 {
			occluders = append(occluders, w.Bounds)
		}
	}

	if len(visible) > 0 && len(handledATSPI) == 0 {
		return nil, false, nil
	}

	for _, aw := range atspiWins {
		if err := ctx.Err(); err != nil {
			return nil, true, err
		}
		if handledATSPI[aw.ID] || excludedATSPI[aw.ID] {
			continue
		}
		if bus, _, pok := parseATSPIWindowID(aw.ID); pok && knownX11Bus[bus] {
			continue
		}
		sElems, sErr := b.atspi.elements(ctx, aw.ID, nil)
		if sErr != nil && ctx.Err() != nil {
			return nil, true, ctx.Err()
		}
		out = appendUnoccludedElements(out, sElems, occluders)
	}

	return out, true, nil
}

func matchExcludedATSPIWindow(ex Window, candidates []Window) (string, bool) {
	if ex.Bounds.W > 0 && ex.Bounds.H > 0 {
		if id, ok := matchATSPIWindow(ex, candidates); ok {
			return id, true
		}
	}
	exTitle := strings.TrimSpace(ex.Title)
	if exTitle == "" {
		return "", false
	}
	for _, cand := range candidates {
		if cand.ID == "" {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(cand.Title), exTitle) {
			return cand.ID, true
		}
	}
	return "", false
}

func appendUnoccludedElements(dst, src []rawElement, occluders []cua.Rect) []rawElement {
	for _, el := range src {
		cx := el.Bounds.X + el.Bounds.W/2
		cy := el.Bounds.Y + el.Bounds.H/2
		if !pointInAnyRect(cx, cy, occluders) {
			dst = append(dst, el)
		}
	}
	return dst
}

func rectContainedInAny(r cua.Rect, containers []cua.Rect) bool {
	if r.W <= 0 || r.H <= 0 {
		return false
	}
	rRight := r.X + r.W
	rBottom := r.Y + r.H
	for _, c := range containers {
		if c.W <= 0 || c.H <= 0 {
			continue
		}
		if r.X >= c.X && r.Y >= c.Y && rRight <= c.X+c.W && rBottom <= c.Y+c.H {
			return true
		}
	}
	return false
}

func pointInAnyRect(x, y int, rects []cua.Rect) bool {
	for _, r := range rects {
		if r.W <= 0 || r.H <= 0 {
			continue
		}
		if x >= r.X && x < r.X+r.W && y >= r.Y && y < r.Y+r.H {
			return true
		}
	}
	return false
}

func (b *linuxBackend) CaptureImage(ctx context.Context, crop *cua.Rect, windowID string) (image.Image, int, int, error) {
	return b.display.CaptureImage(ctx, crop, windowID)
}

func (b *linuxBackend) MoveMouse(ctx context.Context, x, y int) error {
	return b.display.MoveMouse(ctx, x, y)
}

func (b *linuxBackend) ClickMouse(ctx context.Context, x, y int, button mouseButton, count int) error {
	return b.display.ClickMouse(ctx, x, y, button, count)
}

func (b *linuxBackend) DragMouse(ctx context.Context, fromX, fromY, toX, toY int) error {
	return b.display.DragMouse(ctx, fromX, fromY, toX, toY)
}

func (b *linuxBackend) ScrollMouse(ctx context.Context, x, y int, move bool, deltaX, deltaY int) error {
	return b.display.ScrollMouse(ctx, x, y, move, deltaX, deltaY)
}

func (b *linuxBackend) TypeText(ctx context.Context, text string) error {
	return b.display.TypeText(ctx, text)
}

func (b *linuxBackend) PressKey(ctx context.Context, key string) error {
	return b.display.PressKey(ctx, key)
}

func (b *linuxBackend) WaitSettle(ctx context.Context, _ string, timeout time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if timeout <= 0 {
		return nil
	}
	if b.atspi != nil {
		if err := b.atspi.waitSettle(ctx, timeout); err == nil || ctx.Err() != nil {
			return err
		}
	}
	return probeSettle(ctx, timeout, min(80*time.Millisecond, max(time.Millisecond, timeout/4)), b.windowDigest)
}

func (b *linuxBackend) windowDigest(ctx context.Context) (uint64, error) {
	if b.display == nil {
		return 0, errors.New("cua/desktop: no display backend")
	}
	wins, err := b.display.Windows(ctx)
	if err != nil {
		return 0, err
	}
	h := fnv.New64a()
	var buf [8]byte
	for _, w := range wins {
		_, _ = h.Write([]byte(w.ID))
		_, _ = h.Write([]byte{0})
		_, _ = h.Write([]byte(w.Title))
		_, _ = h.Write([]byte{0})
		if w.Focused {
			buf[0] = 1
		} else {
			buf[0] = 0
		}
		_, _ = h.Write(buf[:1])
		binary.LittleEndian.PutUint64(buf[:], uint64(w.Bounds.X))
		_, _ = h.Write(buf[:])
		binary.LittleEndian.PutUint64(buf[:], uint64(w.Bounds.Y))
		_, _ = h.Write(buf[:])
		binary.LittleEndian.PutUint64(buf[:], uint64(w.Bounds.W))
		_, _ = h.Write(buf[:])
		binary.LittleEndian.PutUint64(buf[:], uint64(w.Bounds.H))
		_, _ = h.Write(buf[:])
	}
	return h.Sum64(), nil
}

func matchATSPIWindow(target Window, candidates []Window) (string, bool) {
	targetTitle := strings.TrimSpace(target.Title)
	targetTitleLower := strings.ToLower(targetTitle)
	targetApp := strings.TrimSpace(target.App)

	bestID := ""
	bestScore := 0
	found := false

	for _, cand := range candidates {
		if cand.ID == "" || !rectsIntersect(target.Bounds, cand.Bounds) {
			continue
		}

		candTitle := strings.TrimSpace(cand.Title)
		candApp := strings.TrimSpace(cand.App)

		score := 0
		matchedMeta := false
		if targetTitle != "" && candTitle != "" {
			switch {
			case candTitle == targetTitle:
				score += 1000
				matchedMeta = true
			case strings.EqualFold(candTitle, targetTitle):
				score += 800
				matchedMeta = true
			default:
				candTitleLower := strings.ToLower(candTitle)
				if strings.Contains(candTitleLower, targetTitleLower) || strings.Contains(targetTitleLower, candTitleLower) {
					score += 400
					matchedMeta = true
				}
			}
		}
		if targetApp != "" && candApp != "" && strings.EqualFold(candApp, targetApp) {
			score += 300
			matchedMeta = true
		}

		edgeDiff := absInt(target.Bounds.X-cand.Bounds.X) +
			absInt(target.Bounds.Y-cand.Bounds.Y) +
			absInt(target.Bounds.W-cand.Bounds.W) +
			absInt(target.Bounds.H-cand.Bounds.H)
		if !matchedMeta {
			targetHasMeta := targetTitle != "" || targetApp != ""
			candHasMeta := candTitle != "" || candApp != ""
			if (targetHasMeta && candHasMeta) || edgeDiff > 128 {
				continue
			}
		}

		score -= edgeDiff
		if !found || score > bestScore {
			bestScore = score
			bestID = cand.ID
			found = true
		}
	}

	return bestID, found
}

func absInt(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

func (b *linuxBackend) CursorPos() (int, int, bool) {
	return b.display.CursorPos()
}

func (b *linuxBackend) Close() error {
	var errs []error
	if b.display != nil {
		if err := b.display.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if b.atspi != nil {
		if err := b.atspi.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// runeToKeysym converts a Unicode rune to its X11/XKB keysym value.
func runeToKeysym(r rune) uint32 {
	if r == '\n' || r == '\r' {
		return keysymReturn
	}
	if r == '\t' {
		return keysymTab
	}
	if (r >= 0x0020 && r <= 0x007e) || (r >= 0x00a0 && r <= 0x00ff) {
		return uint32(r)
	}
	return 0x01000000 | uint32(r)
}

// textToKeysyms converts a UTF-8 string into a sequence of X11/XKB keysyms,
// collapsing CRLF sequences into a single Return keysym.
func textToKeysyms(text string) []uint32 {
	syms := make([]uint32, 0, utf8.RuneCountInString(text))
	runes := []rune(text)
	for i := 0; i < len(runes); i++ {
		r := runes[i]
		if r == '\r' && i+1 < len(runes) && runes[i+1] == '\n' {
			i++
		}
		syms = append(syms, runeToKeysym(r))
	}
	return syms
}

// parseKeyChord parses a single key name or modifier chord (e.g. "Ctrl+Shift+T",
// "Alt+F4", "Return", "a") into modifier keysyms and the target keysym.
func parseKeyChord(input string) (modifiers []uint32, target uint32, err error) {
	if input == "" {
		return nil, 0, errors.New("cua/desktop: empty key specification")
	}
	if input == " " {
		return nil, keysymSpace, nil
	}
	if input == "+" {
		return nil, uint32('+'), nil
	}

	parts := splitChord(input)
	if len(parts) == 0 {
		return nil, 0, fmt.Errorf("cua/desktop: invalid key specification %q", input)
	}

	seenMod := make(map[uint32]bool)
	for _, rawMod := range parts[:len(parts)-1] {
		modSym, ok := modifierKeysym(rawMod)
		if !ok {
			return nil, 0, fmt.Errorf("cua/desktop: unknown modifier %q in key %q", rawMod, input)
		}
		if !seenMod[modSym] {
			seenMod[modSym] = true
			modifiers = append(modifiers, modSym)
		}
	}

	keyPart := parts[len(parts)-1]
	if keyPart == "" {
		return nil, 0, fmt.Errorf("cua/desktop: missing target key in %q", input)
	}

	if sym, ok := namedKeysym(keyPart); ok {
		return modifiers, sym, nil
	}

	if utf8.RuneCountInString(keyPart) == 1 {
		r, _ := utf8.DecodeRuneInString(keyPart)
		if len(modifiers) > 0 && r >= 'A' && r <= 'Z' {
			r = r - 'A' + 'a'
		}
		return modifiers, runeToKeysym(r), nil
	}

	return nil, 0, fmt.Errorf("cua/desktop: unknown key %q", keyPart)
}

func splitChord(input string) []string {
	if strings.HasSuffix(input, "++") {
		prefix := strings.TrimSuffix(input, "++")
		var parts []string
		if prefix != "" {
			parts = strings.Split(prefix, "+")
		}
		return append(parts, "+")
	}
	return strings.Split(input, "+")
}

func modifierKeysym(name string) (uint32, bool) {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "ctrl", "control", "control_l":
		return keysymControlL, true
	case "shift", "shift_l":
		return keysymShiftL, true
	case "alt", "alt_l", "meta", "option":
		return keysymAltL, true
	case "super", "super_l", "win", "cmd", "command":
		return keysymSuperL, true
	default:
		return 0, false
	}
}

func namedKeysym(name string) (uint32, bool) {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" && name == " " {
		return keysymSpace, true
	}
	lower := strings.ToLower(trimmed)
	switch lower {
	case "return", "enter":
		return keysymReturn, true
	case "kp_enter":
		return keysymKPEnter, true
	case "backspace":
		return keysymBackSpace, true
	case "tab":
		return keysymTab, true
	case "escape", "esc":
		return keysymEscape, true
	case "space":
		return keysymSpace, true
	case "delete", "del":
		return keysymDelete, true
	case "insert", "ins":
		return keysymInsert, true
	case "home":
		return keysymHome, true
	case "end":
		return keysymEnd, true
	case "pageup", "page_up", "pgup", "prior":
		return keysymPageUp, true
	case "pagedown", "page_down", "pgdn", "next":
		return keysymPageDown, true
	case "arrowleft", "left":
		return keysymLeft, true
	case "arrowup", "up":
		return keysymUp, true
	case "arrowright", "right":
		return keysymRight, true
	case "arrowdown", "down":
		return keysymDown, true
	case "capslock", "caps_lock":
		return keysymCapsLock, true
	case "print", "printscreen":
		return keysymPrint, true
	case "pause":
		return keysymPause, true
	case "menu":
		return keysymMenu, true
	case "plus":
		return uint32('+'), true
	}
	if strings.HasPrefix(lower, "f") && len(lower) >= 2 && len(lower) <= 3 {
		if n, err := strconv.Atoi(lower[1:]); err == nil && n >= 1 && n <= 12 {
			return keysymF1 + uint32(n-1), true
		}
	}
	return 0, false
}

func signedScrollSteps(delta int) int {
	if delta == 0 {
		return 0
	}
	sign := 1
	mag := delta
	if mag < 0 {
		sign = -1
		mag = -mag
	}
	if mag >= 120 {
		mag = (mag + 119) / 120
	}
	if mag > 32 {
		mag = 32
	}
	return sign * mag
}
