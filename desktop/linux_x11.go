//go:build linux

package desktop

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/duq-ecosystem/cua"
	"github.com/jezek/xgb"
	"github.com/jezek/xgb/xproto"
	"github.com/jezek/xgb/xtest"
)

type keyBinding struct {
	keycode xproto.Keycode
	shift   bool
}

const maxX11ScratchPoolSize = 8

type x11ScratchPool struct {
	perKC    int
	pool     []xproto.Keycode
	origRows map[xproto.Keycode][]xproto.Keysym
	symToKC  map[xproto.Keysym]xproto.Keycode
	kcToSym  map[xproto.Keycode]xproto.Keysym
	modified map[xproto.Keycode]bool
	next     int
}

type linuxX11Backend struct {
	conn   *xgb.Conn
	setup  *xproto.SetupInfo
	screen *xproto.ScreenInfo

	atomNetClientList   xproto.Atom
	atomNetActiveWindow xproto.Atom
	atomNetWMName       xproto.Atom
	atomUTF8String      xproto.Atom
	atomWMName          xproto.Atom
	atomWMClass         xproto.Atom

	keyMu   sync.Mutex
	keymap  map[xproto.Keysym]keyBinding
	scratch *x11ScratchPool
}

func openX11Backend(display string) (*linuxX11Backend, error) {
	if strings.TrimSpace(display) == "" {
		return nil, ErrNoDisplay
	}
	conn, err := xgb.NewConnDisplay(display)
	if err != nil {
		return nil, err
	}
	if err := xtest.Init(conn); err != nil {
		conn.Close()
		return nil, fmt.Errorf("cua/desktop: XTEST extension unavailable: %w", err)
	}

	setup := xproto.Setup(conn)
	screen := setup.DefaultScreen(conn)
	if screen == nil {
		conn.Close()
		return nil, errors.New("cua/desktop: no X11 default screen")
	}

	b := &linuxX11Backend{
		conn:   conn,
		setup:  setup,
		screen: screen,
	}

	atoms := []struct {
		name string
		dst  *xproto.Atom
	}{
		{"_NET_CLIENT_LIST", &b.atomNetClientList},
		{"_NET_ACTIVE_WINDOW", &b.atomNetActiveWindow},
		{"_NET_WM_NAME", &b.atomNetWMName},
		{"UTF8_STRING", &b.atomUTF8String},
		{"WM_NAME", &b.atomWMName},
		{"WM_CLASS", &b.atomWMClass},
	}
	for _, a := range atoms {
		atom, err := internX11Atom(conn, a.name)
		if err != nil {
			conn.Close()
			return nil, fmt.Errorf("cua/desktop: intern atom %s: %w", a.name, err)
		}
		*a.dst = atom
	}

	return b, nil
}

func internX11Atom(conn *xgb.Conn, name string) (xproto.Atom, error) {
	rep, err := xproto.InternAtom(conn, false, uint16(len(name)), name).Reply()
	if err != nil {
		return 0, err
	}
	return rep.Atom, nil
}

func (b *linuxX11Backend) Close() error {
	b.keyMu.Lock()
	if b.conn != nil && b.scratch != nil {
		b.scratch.restore(
			func(kc xproto.Keycode, perKC int, row []xproto.Keysym) {
				_ = xproto.ChangeKeyboardMapping(b.conn, 1, kc, byte(perKC), row)
			},
			b.conn.Sync,
		)
	}
	conn := b.conn
	b.conn = nil
	b.keyMu.Unlock()

	if conn != nil {
		conn.Close()
	}
	return nil
}

func (b *linuxX11Backend) Windows(ctx context.Context) ([]Window, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	activeWin := b.activeWindow()
	winIDs, err := b.clientList()
	if err != nil {
		return nil, err
	}

	wins := make([]Window, 0, len(winIDs))
	for _, win := range winIDs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		bounds, ok := b.windowBounds(win)
		if !ok || bounds.W <= 0 || bounds.H <= 0 {
			continue
		}
		wins = append(wins, Window{
			ID:      fmt.Sprintf("0x%x", uint32(win)),
			Title:   b.windowTitle(win),
			App:     b.windowClass(win),
			Focused: win == activeWin,
			Bounds:  bounds,
		})
	}
	return wins, nil
}

func (b *linuxX11Backend) activeWindow() xproto.Window {
	if data, ok := b.getProperty(b.screen.Root, b.atomNetActiveWindow, xproto.AtomWindow); ok && len(data) >= 4 {
		win := xproto.Window(binary.LittleEndian.Uint32(data[:4]))
		if win != 0 {
			return win
		}
	}
	if rep, err := xproto.GetInputFocus(b.conn).Reply(); err == nil {
		return rep.Focus
	}
	return 0
}

func (b *linuxX11Backend) clientList() ([]xproto.Window, error) {
	if data, ok := b.getProperty(b.screen.Root, b.atomNetClientList, xproto.AtomWindow); ok && len(data) >= 4 {
		wins := make([]xproto.Window, 0, len(data)/4)
		for i := 0; i+4 <= len(data); i += 4 {
			w := xproto.Window(binary.LittleEndian.Uint32(data[i : i+4]))
			if w != 0 {
				wins = append(wins, w)
			}
		}
		if len(wins) > 0 {
			return wins, nil
		}
	}

	tree, err := xproto.QueryTree(b.conn, b.screen.Root).Reply()
	if err != nil {
		return nil, err
	}
	wins := make([]xproto.Window, 0, len(tree.Children))
	for _, child := range tree.Children {
		attrs, err := xproto.GetWindowAttributes(b.conn, child).Reply()
		if err != nil {
			continue
		}
		if attrs.MapState != xproto.MapStateViewable || attrs.OverrideRedirect || attrs.Class == xproto.WindowClassInputOnly {
			continue
		}
		wins = append(wins, child)
	}
	return wins, nil
}

func (b *linuxX11Backend) windowBounds(win xproto.Window) (cua.Rect, bool) {
	geom, err := xproto.GetGeometry(b.conn, xproto.Drawable(win)).Reply()
	if err != nil {
		return cua.Rect{}, false
	}
	tc, err := xproto.TranslateCoordinates(b.conn, win, b.screen.Root, 0, 0).Reply()
	if err != nil {
		return cua.Rect{}, false
	}
	return cua.Rect{
		X: int(tc.DstX),
		Y: int(tc.DstY),
		W: int(geom.Width),
		H: int(geom.Height),
	}, true
}

func (b *linuxX11Backend) windowTitle(win xproto.Window) string {
	if data, ok := b.getProperty(win, b.atomNetWMName, b.atomUTF8String); ok && len(data) > 0 {
		return strings.TrimRight(string(data), "\x00")
	}
	if data, ok := b.getProperty(win, b.atomWMName, xproto.GetPropertyTypeAny); ok && len(data) > 0 {
		return strings.TrimRight(string(data), "\x00")
	}
	return ""
}

func (b *linuxX11Backend) windowClass(win xproto.Window) string {
	data, ok := b.getProperty(win, b.atomWMClass, xproto.GetPropertyTypeAny)
	if !ok || len(data) == 0 {
		return ""
	}
	parts := strings.Split(strings.TrimRight(string(data), "\x00"), "\x00")
	if len(parts) >= 2 && parts[1] != "" {
		return parts[1]
	}
	if len(parts) >= 1 {
		return parts[0]
	}
	return ""
}

func (b *linuxX11Backend) getProperty(win xproto.Window, prop, typ xproto.Atom) ([]byte, bool) {
	rep, err := xproto.GetProperty(b.conn, false, win, prop, typ, 0, 1024).Reply()
	if err != nil || rep.Format == 0 || len(rep.Value) == 0 {
		return nil, false
	}
	return rep.Value, true
}

func (b *linuxX11Backend) FocusWindow(ctx context.Context, id string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	win, err := parseX11WindowID(id)
	if err != nil {
		return err
	}
	if _, err := xproto.GetWindowAttributes(b.conn, win).Reply(); err != nil {
		return fmt.Errorf("cua/desktop: X11 window %s unavailable: %w", id, err)
	}

	ev := xproto.ClientMessageEvent{
		Format: 32,
		Window: win,
		Type:   b.atomNetActiveWindow,
		Data:   xproto.ClientMessageDataUnionData32New([]uint32{1, xproto.TimeCurrentTime, 0, 0, 0}),
	}
	_ = xproto.SendEvent(
		b.conn,
		false,
		b.screen.Root,
		xproto.EventMaskSubstructureRedirect|xproto.EventMaskSubstructureNotify,
		string(ev.Bytes()),
	)
	_ = xproto.ConfigureWindow(b.conn, win, xproto.ConfigWindowStackMode, []uint32{xproto.StackModeAbove})
	_ = xproto.SetInputFocus(b.conn, xproto.InputFocusPointerRoot, win, xproto.TimeCurrentTime)
	b.conn.Sync()
	return nil
}

func (b *linuxX11Backend) Elements(_ context.Context, _ string) ([]rawElement, error) {
	return nil, nil
}

func (b *linuxX11Backend) CaptureImage(ctx context.Context, crop *cua.Rect, windowID string) (image.Image, int, int, error) {
	if err := ctx.Err(); err != nil {
		return nil, 0, 0, err
	}

	screenRect := cua.Rect{
		X: 0,
		Y: 0,
		W: int(b.screen.WidthInPixels),
		H: int(b.screen.HeightInPixels),
	}

	target := screenRect
	if crop != nil && crop.W > 0 && crop.H > 0 {
		target = clampRect(*crop, screenRect)
	} else if windowID != "" {
		win, err := parseX11WindowID(windowID)
		if err != nil {
			return nil, 0, 0, err
		}
		winRect, ok := b.windowBounds(win)
		if !ok {
			return nil, 0, 0, fmt.Errorf("cua/desktop: failed to query X11 window %s bounds", windowID)
		}
		target = clampRect(winRect, screenRect)
	}

	if target.W <= 0 || target.H <= 0 {
		return nil, 0, 0, errors.New("cua/desktop: capture rectangle outside X11 screen bounds")
	}

	rep, err := xproto.GetImage(
		b.conn,
		xproto.ImageFormatZPixmap,
		xproto.Drawable(b.screen.Root),
		int16(target.X),
		int16(target.Y),
		uint16(target.W),
		uint16(target.H),
		0xffffffff,
	).Reply()
	if err != nil {
		return nil, 0, 0, err
	}

	bpp := b.bitsPerPixel(rep.Depth, len(rep.Data), target.W, target.H)
	img, err := decodeX11ZPixmap(rep.Data, target.W, target.H, bpp)
	if err != nil {
		return nil, 0, 0, err
	}
	return img, target.X, target.Y, nil
}

func (b *linuxX11Backend) bitsPerPixel(depth byte, dataLen, w, h int) int {
	for _, pf := range b.setup.PixmapFormats {
		if pf.Depth == depth && (pf.BitsPerPixel == 24 || pf.BitsPerPixel == 32) {
			return int(pf.BitsPerPixel)
		}
	}
	if w > 0 && h > 0 && dataLen >= w*h*4 {
		return 32
	}
	return 24
}

func decodeX11ZPixmap(data []byte, w, h, bpp int) (*image.RGBA, error) {
	if w <= 0 || h <= 0 {
		return nil, fmt.Errorf("cua/desktop: invalid X11 image dimensions %dx%d", w, h)
	}
	if bpp != 24 && bpp != 32 {
		return nil, fmt.Errorf("cua/desktop: unsupported X11 ZPixmap bpp %d", bpp)
	}

	bytesPerPixel := bpp / 8
	rowBytes := w * bytesPerPixel
	stride := rowBytes
	if bpp == 24 {
		padded := ((rowBytes + 3) / 4) * 4
		if padded != rowBytes && len(data) >= padded*h {
			stride = padded
		}
	}
	if len(data) < stride*(h-1)+rowBytes {
		return nil, fmt.Errorf("cua/desktop: truncated X11 ZPixmap buffer (%d bytes for %dx%d@%dbpp)", len(data), w, h, bpp)
	}

	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		srcRow := y * stride
		dstRow := y * img.Stride
		for x := range w {
			s := srcRow + x*bytesPerPixel
			d := dstRow + x*4
			img.Pix[d+0] = data[s+2] // R
			img.Pix[d+1] = data[s+1] // G
			img.Pix[d+2] = data[s+0] // B
			img.Pix[d+3] = 255       // A
		}
	}
	return img, nil
}

func (b *linuxX11Backend) MoveMouse(ctx context.Context, x, y int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	b.fakeMotion(x, y)
	b.conn.Sync()
	return nil
}

func (b *linuxX11Backend) ClickMouse(ctx context.Context, x, y int, button mouseButton, count int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	btnCode, err := x11MouseButton(button)
	if err != nil {
		return err
	}
	if count <= 0 {
		count = 1
	}

	b.fakeMotion(x, y)
	for range count {
		b.fakeButton(btnCode, true)
		b.fakeButton(btnCode, false)
	}
	b.conn.Sync()
	return nil
}

func (b *linuxX11Backend) DragMouse(ctx context.Context, fromX, fromY, toX, toY int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	b.fakeMotion(fromX, fromY)
	b.fakeButton(1, true)
	b.fakeMotion(toX, toY)
	b.fakeButton(1, false)
	b.conn.Sync()
	return nil
}

func (b *linuxX11Backend) ScrollMouse(ctx context.Context, x, y int, move bool, deltaX, deltaY int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if move {
		b.fakeMotion(x, y)
	}

	if vSteps := signedScrollSteps(deltaY); vSteps != 0 {
		btn := byte(5) // scroll down
		n := vSteps
		if vSteps < 0 {
			btn = 4 // scroll up
			n = -vSteps
		}
		for range n {
			b.fakeButton(btn, true)
			b.fakeButton(btn, false)
		}
	}

	if hSteps := signedScrollSteps(deltaX); hSteps != 0 {
		btn := byte(7) // scroll right
		n := hSteps
		if hSteps < 0 {
			btn = 6 // scroll left
			n = -hSteps
		}
		for range n {
			b.fakeButton(btn, true)
			b.fakeButton(btn, false)
		}
	}

	b.conn.Sync()
	return nil
}

func (b *linuxX11Backend) TypeText(ctx context.Context, text string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if text == "" {
		return nil
	}

	b.keyMu.Lock()
	defer b.keyMu.Unlock()
	if b.conn == nil {
		return errors.New("cua/desktop: X11 connection closed")
	}

	if err := b.ensureKeymapLocked(); err != nil {
		return err
	}

	for _, sym := range textToKeysyms(text) {
		if err := ctx.Err(); err != nil {
			return err
		}
		binding, err := b.resolveKeysymLocked(xproto.Keysym(sym))
		if err != nil {
			return err
		}
		if err := b.tapKeyLocked(nil, binding); err != nil {
			return err
		}
	}
	b.conn.Sync()
	return nil
}

func (b *linuxX11Backend) PressKey(ctx context.Context, key string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	modSyms, targetSym, err := parseKeyChord(key)
	if err != nil {
		return err
	}

	b.keyMu.Lock()
	defer b.keyMu.Unlock()
	if b.conn == nil {
		return errors.New("cua/desktop: X11 connection closed")
	}

	if err := b.ensureKeymapLocked(); err != nil {
		return err
	}

	modCodes := make([]xproto.Keycode, 0, len(modSyms))
	for _, ms := range modSyms {
		mb, err := b.resolveKeysymLocked(xproto.Keysym(ms))
		if err != nil {
			return err
		}
		modCodes = append(modCodes, mb.keycode)
	}

	targetBinding, err := b.resolveKeysymLocked(xproto.Keysym(targetSym))
	if err != nil {
		return err
	}

	if err := b.tapKeyLocked(modCodes, targetBinding); err != nil {
		return err
	}
	b.conn.Sync()
	return nil
}

func (b *linuxX11Backend) WaitSettle(ctx context.Context, _ string, timeout time.Duration) error {
	return probeSettle(ctx, timeout, 0, nil)
}

func (b *linuxX11Backend) CursorPos() (int, int, bool) {
	rep, err := xproto.QueryPointer(b.conn, b.screen.Root).Reply()
	if err != nil {
		return 0, 0, false
	}
	return int(rep.RootX), int(rep.RootY), true
}

func (b *linuxX11Backend) fakeMotion(x, y int) {
	_ = xtest.FakeInput(b.conn, xproto.MotionNotify, 0, xproto.TimeCurrentTime, b.screen.Root, int16(x), int16(y), 0)
}

func (b *linuxX11Backend) fakeButton(button byte, press bool) {
	evType := byte(xproto.ButtonRelease)
	if press {
		evType = xproto.ButtonPress
	}
	_ = xtest.FakeInput(b.conn, evType, button, xproto.TimeCurrentTime, b.screen.Root, 0, 0, 0)
}

func (b *linuxX11Backend) fakeKey(keycode xproto.Keycode, press bool) {
	evType := byte(xproto.KeyRelease)
	if press {
		evType = xproto.KeyPress
	}
	_ = xtest.FakeInput(b.conn, evType, byte(keycode), xproto.TimeCurrentTime, b.screen.Root, 0, 0, 0)
}

func (b *linuxX11Backend) ensureKeymapLocked() error {
	if b.keymap != nil {
		return nil
	}
	minKC := b.setup.MinKeycode
	maxKC := b.setup.MaxKeycode
	if maxKC < minKC {
		return errors.New("cua/desktop: invalid X11 keycode range")
	}
	count := byte(int(maxKC) - int(minKC) + 1)
	rep, err := xproto.GetKeyboardMapping(b.conn, minKC, count).Reply()
	if err != nil {
		return err
	}
	perKC := int(rep.KeysymsPerKeycode)
	if perKC <= 0 {
		return errors.New("cua/desktop: empty X11 keyboard mapping")
	}

	km, scratch := buildX11Keymap(minKC, maxKC, perKC, rep.Keysyms)
	b.keymap = km
	b.scratch = scratch
	return nil
}

func buildX11Keymap(minKC, maxKC xproto.Keycode, perKC int, keysyms []xproto.Keysym) (map[xproto.Keysym]keyBinding, *x11ScratchPool) {
	km := make(map[xproto.Keysym]keyBinding)
	pool := make([]xproto.Keycode, 0, maxX11ScratchPoolSize)
	origRows := make(map[xproto.Keycode][]xproto.Keysym, maxX11ScratchPoolSize)

	for kc := int(minKC); kc <= int(maxKC); kc++ {
		base := (kc - int(minKC)) * perKC
		if base+perKC > len(keysyms) {
			break
		}
		row := keysyms[base : base+perKC]
		empty := true
		for _, s := range row {
			if s != 0 {
				empty = false
				break
			}
		}
		if empty {
			if len(pool) < maxX11ScratchPoolSize {
				code := xproto.Keycode(kc)
				pool = append(pool, code)
				origRows[code] = append([]xproto.Keysym(nil), row...)
			}
			continue
		}
		if row[0] != 0 {
			if _, exists := km[row[0]]; !exists {
				km[row[0]] = keyBinding{keycode: xproto.Keycode(kc), shift: false}
			}
		}
		if perKC > 1 && row[1] != 0 {
			if _, exists := km[row[1]]; !exists {
				km[row[1]] = keyBinding{keycode: xproto.Keycode(kc), shift: true}
			}
		}
	}

	if len(pool) == 0 {
		pool = []xproto.Keycode{maxKC}
		base := (int(maxKC) - int(minKC)) * perKC
		if base >= 0 && base+perKC <= len(keysyms) {
			origRows[maxKC] = append([]xproto.Keysym(nil), keysyms[base:base+perKC]...)
		} else {
			origRows[maxKC] = make([]xproto.Keysym, perKC)
		}
	}

	return km, &x11ScratchPool{
		perKC:    perKC,
		pool:     pool,
		origRows: origRows,
		symToKC:  make(map[xproto.Keysym]xproto.Keycode, len(pool)),
		kcToSym:  make(map[xproto.Keycode]xproto.Keysym, len(pool)),
		modified: make(map[xproto.Keycode]bool, len(pool)),
	}
}

func (p *x11ScratchPool) resolve(
	sym xproto.Keysym,
	changeFn func(kc xproto.Keycode, perKC int, row []xproto.Keysym),
	syncFn func(),
) (keyBinding, error) {
	if p == nil || len(p.pool) == 0 || p.perKC <= 0 {
		return keyBinding{}, fmt.Errorf("cua/desktop: unmapped X11 keysym 0x%x", uint32(sym))
	}
	if kc, ok := p.symToKC[sym]; ok {
		return keyBinding{keycode: kc, shift: false}, nil
	}

	slot := p.pool[p.next%len(p.pool)]
	p.next++

	if oldSym, hadOld := p.kcToSym[slot]; hadOld {
		if syncFn != nil {
			syncFn()
		}
		delete(p.symToKC, oldSym)
	}

	row := make([]xproto.Keysym, p.perKC)
	row[0] = sym
	if p.perKC > 1 {
		row[1] = sym
	}

	if changeFn != nil {
		changeFn(slot, p.perKC, row)
	}
	if syncFn != nil {
		syncFn()
	}

	p.symToKC[sym] = slot
	p.kcToSym[slot] = sym
	p.modified[slot] = true
	return keyBinding{keycode: slot, shift: false}, nil
}

func (p *x11ScratchPool) restore(
	changeFn func(kc xproto.Keycode, perKC int, row []xproto.Keysym),
	syncFn func(),
) {
	if p == nil || len(p.modified) == 0 || p.perKC <= 0 {
		return
	}
	keys := make([]xproto.Keycode, 0, len(p.modified))
	for kc, mod := range p.modified {
		if mod {
			keys = append(keys, kc)
		}
	}
	if len(keys) == 0 {
		return
	}
	slices.Sort(keys)
	for _, kc := range keys {
		origRow, ok := p.origRows[kc]
		if !ok || len(origRow) != p.perKC {
			origRow = make([]xproto.Keysym, p.perKC)
		}
		if changeFn != nil {
			changeFn(kc, p.perKC, origRow)
		}
	}
	if syncFn != nil {
		syncFn()
	}
	clear(p.modified)
	clear(p.symToKC)
	clear(p.kcToSym)
	p.next = 0
}

func (b *linuxX11Backend) resolveKeysymLocked(sym xproto.Keysym) (keyBinding, error) {
	if sym == 0 {
		return keyBinding{}, errors.New("cua/desktop: zero X11 keysym")
	}
	if binding, ok := b.keymap[sym]; ok {
		return binding, nil
	}
	return b.scratch.resolve(
		sym,
		func(kc xproto.Keycode, perKC int, row []xproto.Keysym) {
			_ = xproto.ChangeKeyboardMapping(b.conn, 1, kc, byte(perKC), row)
		},
		b.conn.Sync,
	)
}

func (b *linuxX11Backend) tapKeyLocked(modCodes []xproto.Keycode, binding keyBinding) error {
	pressed := make([]xproto.Keycode, 0, len(modCodes)+1)
	seen := make(map[xproto.Keycode]bool, len(modCodes)+1)
	for _, mc := range modCodes {
		if !seen[mc] {
			seen[mc] = true
			pressed = append(pressed, mc)
		}
	}
	if binding.shift {
		shiftBinding, ok := b.keymap[xproto.Keysym(keysymShiftL)]
		if !ok {
			return errors.New("cua/desktop: Shift_L keycode not found in X11 keymap")
		}
		if !seen[shiftBinding.keycode] {
			seen[shiftBinding.keycode] = true
			pressed = append(pressed, shiftBinding.keycode)
		}
	}

	for _, mc := range pressed {
		b.fakeKey(mc, true)
	}
	b.fakeKey(binding.keycode, true)
	b.fakeKey(binding.keycode, false)
	for i := len(pressed) - 1; i >= 0; i-- {
		b.fakeKey(pressed[i], false)
	}
	return nil
}

func parseX11WindowID(id string) (xproto.Window, error) {
	trimmed := strings.TrimSpace(id)
	if trimmed == "" {
		return 0, errors.New("cua/desktop: empty X11 window ID")
	}
	val, err := strconv.ParseUint(trimmed, 0, 32)
	if err != nil || val == 0 {
		return 0, fmt.Errorf("cua/desktop: invalid X11 window ID %q", id)
	}
	return xproto.Window(val), nil
}

func x11MouseButton(button mouseButton) (byte, error) {
	switch button {
	case mouseLeft:
		return 1, nil
	case mouseMiddle:
		return 2, nil
	case mouseRight:
		return 3, nil
	default:
		return 0, fmt.Errorf("cua/desktop: unsupported mouse button %d", button)
	}
}
