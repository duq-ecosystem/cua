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

const (
	maxX11ScratchPoolSize     = 32
	x11ScratchReuseDrainDelay = 35 * time.Millisecond
	x11FocusWaitTimeout       = 400 * time.Millisecond
	x11FocusPollInterval      = 10 * time.Millisecond
	maxX11TreeDepth           = 16
	maxX11KBGroups            = 4

	xkbExtensionName     = "XKEYBOARD"
	xkbReqUseExtension   = 0
	xkbReqGetState       = 4
	xkbReqLatchLockState = 5
	xkbUseCoreKbd        = 0x0100
)

type x11ScratchPool struct {
	perKC    int
	pool     []xproto.Keycode
	origRows map[xproto.Keycode][]xproto.Keysym
	symToKC  map[xproto.Keysym]xproto.Keycode
	kcToSym  map[xproto.Keycode]xproto.Keysym
	modified map[xproto.Keycode]bool
	next     int
}

type ewmhFilterAtoms struct {
	typeDesktop   xproto.Atom
	typeDock      xproto.Atom
	typeTooltip   xproto.Atom
	typeNotify    xproto.Atom
	typeSplash    xproto.Atom
	typeDropdown  xproto.Atom
	typePopupMenu xproto.Atom
	typeCombo     xproto.Atom
	typeDND       xproto.Atom
	typeUtility   xproto.Atom

	stateHidden      xproto.Atom
	stateSkipTaskbar xproto.Atom
	stateSkipPager   xproto.Atom
}

func (a ewmhFilterAtoms) shouldIncludeWindow(mapState byte, winClass uint16, winTypes, winStates []xproto.Atom, isFocused bool) bool {
	if mapState != xproto.MapStateViewable || winClass == xproto.WindowClassInputOnly {
		return false
	}
	if a.stateHidden != 0 && slices.Contains(winStates, a.stateHidden) {
		return false
	}
	for _, t := range winTypes {
		if t == 0 {
			continue
		}
		switch t {
		case a.typeDesktop,
			a.typeDock,
			a.typeTooltip,
			a.typeNotify,
			a.typeSplash,
			a.typeDropdown,
			a.typePopupMenu,
			a.typeCombo,
			a.typeDND:
			return false
		}
	}
	skipTaskbar := a.stateSkipTaskbar != 0 && slices.Contains(winStates, a.stateSkipTaskbar)
	if !isFocused && skipTaskbar {
		isUtility := a.typeUtility != 0 && slices.Contains(winTypes, a.typeUtility)
		skipPager := a.stateSkipPager != 0 && slices.Contains(winStates, a.stateSkipPager)
		if isUtility || skipPager {
			return false
		}
	}
	return true
}

type linuxX11Backend struct {
	conn   *xgb.Conn
	setup  *xproto.SetupInfo
	screen *xproto.ScreenInfo

	atomNetClientList            xproto.Atom
	atomNetClientListStacking    xproto.Atom
	atomNetActiveWindow          xproto.Atom
	atomNetCloseWindow           xproto.Atom
	atomNetSupportingWMCheck     xproto.Atom
	atomWMProtocols              xproto.Atom
	atomWMDeleteWindow           xproto.Atom
	atomNetWMName                xproto.Atom
	atomNetWMPID                 xproto.Atom
	atomGTKFrameExtents          xproto.Atom
	atomUTF8String               xproto.Atom
	atomWMName                   xproto.Atom
	atomWMClass                  xproto.Atom
	atomNetWMWindowType          xproto.Atom
	atomNetWMWindowTypeDesktop   xproto.Atom
	atomNetWMWindowTypeDock      xproto.Atom
	atomNetWMWindowTypeTooltip   xproto.Atom
	atomNetWMWindowTypeNotify    xproto.Atom
	atomNetWMWindowTypeSplash    xproto.Atom
	atomNetWMWindowTypeDropdown  xproto.Atom
	atomNetWMWindowTypePopupMenu xproto.Atom
	atomNetWMWindowTypeCombo     xproto.Atom
	atomNetWMWindowTypeDND       xproto.Atom
	atomNetWMWindowTypeUtility   xproto.Atom
	atomNetWMState               xproto.Atom
	atomNetWMStateHidden         xproto.Atom
	atomNetWMStateSkipTaskbar    xproto.Atom
	atomNetWMStateSkipPager      xproto.Atom

	hasXKB    bool
	xkbOpcode byte

	keyMu     sync.Mutex
	groupMaps []map[xproto.Keysym]keyBinding
	scratch   *x11ScratchPool
}

func openX11Backend(display string) (*linuxX11Backend, error) {
	if strings.TrimSpace(display) == "" {
		return nil, ErrNoDisplay
	}
	conn, err := xgb.NewConnDisplay(display)
	if err != nil {
		return nil, err
	}
	b, err := initX11BackendConn(conn)
	if err != nil {
		conn.Close()
		return nil, err
	}
	return b, nil
}

func initX11BackendConn(conn *xgb.Conn) (*linuxX11Backend, error) {
	if err := xtest.Init(conn); err != nil {
		return nil, fmt.Errorf("cua/desktop: XTEST extension unavailable: %w", err)
	}

	setup := xproto.Setup(conn)
	screen := setup.DefaultScreen(conn)
	if screen == nil {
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
		{"_NET_CLIENT_LIST_STACKING", &b.atomNetClientListStacking},
		{"_NET_ACTIVE_WINDOW", &b.atomNetActiveWindow},
		{"_NET_CLOSE_WINDOW", &b.atomNetCloseWindow},
		{"_NET_SUPPORTING_WM_CHECK", &b.atomNetSupportingWMCheck},
		{"WM_PROTOCOLS", &b.atomWMProtocols},
		{"WM_DELETE_WINDOW", &b.atomWMDeleteWindow},
		{"_NET_WM_NAME", &b.atomNetWMName},
		{"_NET_WM_PID", &b.atomNetWMPID},
		{"_GTK_FRAME_EXTENTS", &b.atomGTKFrameExtents},
		{"UTF8_STRING", &b.atomUTF8String},
		{"WM_NAME", &b.atomWMName},
		{"WM_CLASS", &b.atomWMClass},
		{"_NET_WM_WINDOW_TYPE", &b.atomNetWMWindowType},
		{"_NET_WM_WINDOW_TYPE_DESKTOP", &b.atomNetWMWindowTypeDesktop},
		{"_NET_WM_WINDOW_TYPE_DOCK", &b.atomNetWMWindowTypeDock},
		{"_NET_WM_WINDOW_TYPE_TOOLTIP", &b.atomNetWMWindowTypeTooltip},
		{"_NET_WM_WINDOW_TYPE_NOTIFICATION", &b.atomNetWMWindowTypeNotify},
		{"_NET_WM_WINDOW_TYPE_SPLASH", &b.atomNetWMWindowTypeSplash},
		{"_NET_WM_WINDOW_TYPE_DROPDOWN_MENU", &b.atomNetWMWindowTypeDropdown},
		{"_NET_WM_WINDOW_TYPE_POPUP_MENU", &b.atomNetWMWindowTypePopupMenu},
		{"_NET_WM_WINDOW_TYPE_COMBO", &b.atomNetWMWindowTypeCombo},
		{"_NET_WM_WINDOW_TYPE_DND", &b.atomNetWMWindowTypeDND},
		{"_NET_WM_WINDOW_TYPE_UTILITY", &b.atomNetWMWindowTypeUtility},
		{"_NET_WM_STATE", &b.atomNetWMState},
		{"_NET_WM_STATE_HIDDEN", &b.atomNetWMStateHidden},
		{"_NET_WM_STATE_SKIP_TASKBAR", &b.atomNetWMStateSkipTaskbar},
		{"_NET_WM_STATE_SKIP_PAGER", &b.atomNetWMStateSkipPager},
	}

	cookies := make([]xproto.InternAtomCookie, len(atoms))
	for i, a := range atoms {
		cookies[i] = xproto.InternAtom(conn, false, uint16(len(a.name)), a.name)
	}
	for i, a := range atoms {
		rep, err := cookies[i].Reply()
		if err != nil {
			return nil, fmt.Errorf("cua/desktop: intern atom %s: %w", a.name, err)
		}
		*a.dst = rep.Atom
	}

	b.xkbOpcode, b.hasXKB = initXKBExtension(conn)
	return b, nil
}

func initXKBExtension(conn *xgb.Conn) (byte, bool) {
	rep, err := xproto.QueryExtension(conn, uint16(len(xkbExtensionName)), xkbExtensionName).Reply()
	if err != nil || !rep.Present {
		return 0, false
	}
	req := []byte{
		rep.MajorOpcode,
		xkbReqUseExtension,
		2, 0, // length in 4-byte units
		1, 0, // wantedMajor = 1
		0, 0, // wantedMinor = 0
	}
	cookie := conn.NewCookie(true, true)
	conn.NewRequest(req, cookie)
	buf, err := cookie.Reply()
	if err != nil || len(buf) < 2 || buf[1] == 0 {
		return 0, false
	}
	return rep.MajorOpcode, true
}

func (b *linuxX11Backend) activeXKBGroupLocked() int {
	if !b.hasXKB || b.conn == nil {
		return 0
	}
	req := []byte{
		b.xkbOpcode,
		xkbReqGetState,
		2, 0, // length in 4-byte units
		byte(xkbUseCoreKbd & 0xff), byte(xkbUseCoreKbd >> 8),
		0, 0, // pad
	}
	cookie := b.conn.NewCookie(true, true)
	b.conn.NewRequest(req, cookie)
	buf, err := cookie.Reply()
	if err != nil || len(buf) < 14 {
		return 0
	}
	group := int(buf[12])
	if group < 0 || group >= maxX11KBGroups {
		return 0
	}
	return group
}

func (b *linuxX11Backend) lockXKBGroupLocked(group int) {
	if !b.hasXKB || b.conn == nil || group < 0 || group >= maxX11KBGroups {
		return
	}
	req := []byte{
		b.xkbOpcode,
		xkbReqLatchLockState,
		4, 0, // length in 4-byte units (16 bytes)
		byte(xkbUseCoreKbd & 0xff), byte(xkbUseCoreKbd >> 8),
		0,           // affectModLocks
		0,           // modLocks
		1,           // lockGroup
		byte(group), // groupLock
		0,           // affectModLatches
		0,           // modLatches
		0,           // pad
		0,           // latchGroup
		0, 0,        // groupLatch
	}
	cookie := b.conn.NewCookie(false, false)
	b.conn.NewRequest(req, cookie)
	b.conn.Sync()
}

func (b *linuxX11Backend) ewmhAtoms() ewmhFilterAtoms {
	return ewmhFilterAtoms{
		typeDesktop:      b.atomNetWMWindowTypeDesktop,
		typeDock:         b.atomNetWMWindowTypeDock,
		typeTooltip:      b.atomNetWMWindowTypeTooltip,
		typeNotify:       b.atomNetWMWindowTypeNotify,
		typeSplash:       b.atomNetWMWindowTypeSplash,
		typeDropdown:     b.atomNetWMWindowTypeDropdown,
		typePopupMenu:    b.atomNetWMWindowTypePopupMenu,
		typeCombo:        b.atomNetWMWindowTypeCombo,
		typeDND:          b.atomNetWMWindowTypeDND,
		typeUtility:      b.atomNetWMWindowTypeUtility,
		stateHidden:      b.atomNetWMStateHidden,
		stateSkipTaskbar: b.atomNetWMStateSkipTaskbar,
		stateSkipPager:   b.atomNetWMStateSkipPager,
	}
}

func (b *linuxX11Backend) Close() error {
	b.keyMu.Lock()
	if b.conn != nil && b.scratch != nil {
		b.scratch.restore(
			func(kc xproto.Keycode, perKC int, row []xproto.Keysym) error {
				return xproto.ChangeKeyboardMappingChecked(b.conn, 1, kc, byte(perKC), row).Check()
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
	focusedSet := b.windowAncestors(activeWin)
	winIDs, err := b.clientList()
	if err != nil {
		return nil, err
	}

	filter := b.ewmhAtoms()
	wins := make([]Window, 0, len(winIDs))
	for _, win := range winIDs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		attrs, err := xproto.GetWindowAttributes(b.conn, win).Reply()
		if err != nil {
			continue
		}
		isFocused := win == activeWin || focusedSet[win]
		winTypes := b.getAtomList(win, b.atomNetWMWindowType)
		winStates := b.getAtomList(win, b.atomNetWMState)
		if !filter.shouldIncludeWindow(attrs.MapState, attrs.Class, winTypes, winStates, isFocused) {
			continue
		}
		bounds, rawBounds, ok := b.windowGeometry(win)
		if !ok || bounds.W <= 0 || bounds.H <= 0 {
			continue
		}
		wins = append(wins, Window{
			ID:        fmt.Sprintf("0x%x", uint32(win)),
			Title:     b.windowTitle(win),
			App:       b.windowClass(win),
			Focused:   isFocused,
			Bounds:    bounds,
			RawBounds: rawBounds,
			PID:       b.windowPID(win),
		})
	}
	return wins, nil
}

// WindowLayers partitions X11 top-level client windows into visible application windows
// ordered top-to-bottom in Z-order and excluded windows (desktops, utilities, hidden/unmapped).
func (b *linuxX11Backend) WindowLayers(ctx context.Context) (visibleTopToBottom, excluded []Window, err error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}

	activeWin := b.activeWindow()
	focusedSet := b.windowAncestors(activeWin)
	stackIDs, hasExplicitStack, err := b.clientListStacking()
	if err != nil {
		return nil, nil, err
	}

	filter := b.ewmhAtoms()
	seen := make(map[xproto.Window]bool, len(stackIDs))
	for i := len(stackIDs) - 1; i >= 0; i-- {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		win := stackIDs[i]
		seen[win] = true
		w, included, valid := b.classifyLayerWindow(win, activeWin, focusedSet, filter)
		if !valid {
			continue
		}
		if included {
			visibleTopToBottom = append(visibleTopToBottom, w)
		} else {
			excluded = append(excluded, w)
		}
	}

	if allIDs, cErr := b.clientList(); cErr == nil {
		for _, win := range allIDs {
			if seen[win] {
				continue
			}
			seen[win] = true
			w, included, valid := b.classifyLayerWindow(win, activeWin, focusedSet, filter)
			if valid && !included {
				excluded = append(excluded, w)
			}
		}
	}

	// Withdrawn windows (such as Electron apps closed to system tray) are removed from
	// _NET_CLIENT_LIST by EWMH window managers while remaining unmapped children of root.
	if tree, tErr := xproto.QueryTree(b.conn, b.screen.Root).Reply(); tErr == nil && len(tree.Children) > 0 {
		var unmappedCandidates []xproto.Window
		var attrCookies []xproto.GetWindowAttributesCookie
		for _, win := range tree.Children {
			if win == 0 || seen[win] {
				continue
			}
			seen[win] = true
			unmappedCandidates = append(unmappedCandidates, win)
			attrCookies = append(attrCookies, xproto.GetWindowAttributes(b.conn, win))
		}
		for i, cookie := range attrCookies {
			attrs, aErr := cookie.Reply()
			if aErr != nil || attrs.MapState == xproto.MapStateViewable || attrs.Class == xproto.WindowClassInputOnly {
				continue
			}
			win := unmappedCandidates[i]
			title := b.windowTitle(win)
			if title == "" {
				continue
			}
			bounds, rawBounds, _ := b.windowGeometry(win)
			excluded = append(excluded, Window{
				ID:        fmt.Sprintf("0x%x", uint32(win)),
				Title:     title,
				App:       b.windowClass(win),
				Bounds:    bounds,
				RawBounds: rawBounds,
				PID:       b.windowPID(win),
			})
		}
	}

	if !hasExplicitStack && len(visibleTopToBottom) > 1 {
		for i, w := range visibleTopToBottom {
			if w.Focused && i > 0 {
				copy(visibleTopToBottom[1:i+1], visibleTopToBottom[:i])
				visibleTopToBottom[0] = w
				break
			}
		}
	}
	return visibleTopToBottom, excluded, nil
}

func (b *linuxX11Backend) classifyLayerWindow(
	win, activeWin xproto.Window,
	focusedSet map[xproto.Window]bool,
	filter ewmhFilterAtoms,
) (w Window, included, valid bool) {
	attrs, err := xproto.GetWindowAttributes(b.conn, win).Reply()
	if err != nil {
		return Window{}, false, false
	}
	isFocused := win == activeWin || focusedSet[win]
	winTypes := b.getAtomList(win, b.atomNetWMWindowType)
	winStates := b.getAtomList(win, b.atomNetWMState)
	bounds, rawBounds, hasBounds := b.windowGeometry(win)
	title := b.windowTitle(win)
	app := b.windowClass(win)
	w = Window{
		ID:        fmt.Sprintf("0x%x", uint32(win)),
		Title:     title,
		App:       app,
		Focused:   isFocused,
		Bounds:    bounds,
		RawBounds: rawBounds,
		PID:       b.windowPID(win),
	}
	if filter.shouldIncludeWindow(attrs.MapState, attrs.Class, winTypes, winStates, isFocused) && hasBounds && bounds.W > 0 && bounds.H > 0 {
		return w, true, true
	}
	if title != "" || app != "" || (hasBounds && bounds.W > 0 && bounds.H > 0) {
		return w, false, true
	}
	return Window{}, false, false
}

func (b *linuxX11Backend) clientListStacking() ([]xproto.Window, bool, error) {
	if b.atomNetClientListStacking != 0 {
		if data, ok := b.getProperty(b.screen.Root, b.atomNetClientListStacking, xproto.AtomWindow); ok && len(data) >= 4 {
			wins := make([]xproto.Window, 0, len(data)/4)
			for i := 0; i+4 <= len(data); i += 4 {
				w := xproto.Window(binary.LittleEndian.Uint32(data[i : i+4]))
				if w != 0 {
					wins = append(wins, w)
				}
			}
			if len(wins) > 0 {
				return wins, true, nil
			}
		}
	}
	wins, err := b.clientList()
	return wins, false, err
}

func (b *linuxX11Backend) netActiveWindow() xproto.Window {
	if data, ok := b.getProperty(b.screen.Root, b.atomNetActiveWindow, xproto.AtomWindow); ok && len(data) >= 4 {
		return xproto.Window(binary.LittleEndian.Uint32(data[:4]))
	}
	return 0
}

func (b *linuxX11Backend) inputFocusWindow() xproto.Window {
	if rep, err := xproto.GetInputFocus(b.conn).Reply(); err == nil {
		return rep.Focus
	}
	return 0
}

func (b *linuxX11Backend) activeWindow() xproto.Window {
	if win := b.netActiveWindow(); win != 0 {
		return win
	}
	return b.inputFocusWindow()
}

func (b *linuxX11Backend) windowAncestors(leaf xproto.Window) map[xproto.Window]bool {
	if leaf <= xproto.Window(xproto.InputFocusPointerRoot) {
		return nil
	}
	anc := make(map[xproto.Window]bool, 4)
	cur := leaf
	for range maxX11TreeDepth {
		if cur <= xproto.Window(xproto.InputFocusPointerRoot) || cur == b.screen.Root || anc[cur] {
			break
		}
		anc[cur] = true
		tree, err := xproto.QueryTree(b.conn, cur).Reply()
		if err != nil {
			break
		}
		if tree.Parent == 0 || tree.Parent == tree.Root || tree.Parent == cur {
			break
		}
		cur = tree.Parent
	}
	return anc
}

func (b *linuxX11Backend) windowIsOrDescendsFrom(candidate, ancestor xproto.Window) bool {
	if candidate <= xproto.Window(xproto.InputFocusPointerRoot) || ancestor == 0 {
		return false
	}
	if candidate == ancestor {
		return true
	}
	return b.windowAncestors(candidate)[ancestor]
}

func (b *linuxX11Backend) hasFocusLanded(win xproto.Window) bool {
	if win == 0 {
		return false
	}
	netActive := b.netActiveWindow()
	focus := b.inputFocusWindow()
	if netActive != 0 {
		if !b.windowIsOrDescendsFrom(netActive, win) {
			return false
		}
		if focus <= xproto.Window(xproto.InputFocusPointerRoot) {
			return true
		}
		return b.windowIsOrDescendsFrom(focus, win)
	}
	return b.windowIsOrDescendsFrom(focus, win)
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
	bounds, _, ok := b.windowGeometry(win)
	return bounds, ok
}

func (b *linuxX11Backend) windowGeometry(win xproto.Window) (bounds, rawBounds cua.Rect, ok bool) {
	geom, err := xproto.GetGeometry(b.conn, xproto.Drawable(win)).Reply()
	if err != nil {
		return cua.Rect{}, cua.Rect{}, false
	}
	tc, err := xproto.TranslateCoordinates(b.conn, win, b.screen.Root, 0, 0).Reply()
	if err != nil {
		return cua.Rect{}, cua.Rect{}, false
	}
	rawBounds = cua.Rect{
		X: int(tc.DstX),
		Y: int(tc.DstY),
		W: int(geom.Width),
		H: int(geom.Height),
	}
	bounds = rawBounds
	if b.atomGTKFrameExtents != 0 {
		if data, hasExt := b.getProperty(win, b.atomGTKFrameExtents, xproto.AtomCardinal); hasExt {
			if l, r, t, btm, parsed := parseGTKFrameExtents(data); parsed {
				bounds = applyGTKFrameExtents(rawBounds, l, r, t, btm)
			}
		}
	}
	return bounds, rawBounds, true
}

func parseGTKFrameExtents(data []byte) (left, right, top, bottom int, ok bool) {
	if len(data) < 16 {
		return 0, 0, 0, 0, false
	}
	l := int(int32(binary.LittleEndian.Uint32(data[0:4])))
	r := int(int32(binary.LittleEndian.Uint32(data[4:8])))
	t := int(int32(binary.LittleEndian.Uint32(data[8:12])))
	btm := int(int32(binary.LittleEndian.Uint32(data[12:16])))
	if l < 0 || r < 0 || t < 0 || btm < 0 {
		return 0, 0, 0, 0, false
	}
	return l, r, t, btm, true
}

func applyGTKFrameExtents(raw cua.Rect, left, right, top, bottom int) cua.Rect {
	if raw.W <= 0 || raw.H <= 0 {
		return raw
	}
	if left < 0 || right < 0 || top < 0 || bottom < 0 {
		return raw
	}
	if left+right >= raw.W || top+bottom >= raw.H {
		return raw
	}
	return cua.Rect{
		X: raw.X + left,
		Y: raw.Y + top,
		W: raw.W - left - right,
		H: raw.H - top - bottom,
	}
}

func (b *linuxX11Backend) windowPID(win xproto.Window) int {
	if b.atomNetWMPID == 0 {
		return 0
	}
	data, ok := b.getProperty(win, b.atomNetWMPID, xproto.AtomCardinal)
	if !ok || len(data) < 4 {
		return 0
	}
	pid := binary.LittleEndian.Uint32(data[:4])
	if pid == 0 || pid > 0x7fffffff {
		return 0
	}
	return int(pid)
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

func (b *linuxX11Backend) getAtomList(win xproto.Window, prop xproto.Atom) []xproto.Atom {
	data, ok := b.getProperty(win, prop, xproto.AtomAtom)
	if !ok || len(data) < 4 {
		return nil
	}
	atoms := make([]xproto.Atom, 0, len(data)/4)
	for i := 0; i+4 <= len(data); i += 4 {
		a := xproto.Atom(binary.LittleEndian.Uint32(data[i : i+4]))
		if a != 0 {
			atoms = append(atoms, a)
		}
	}
	return atoms
}

func (b *linuxX11Backend) FocusWindow(ctx context.Context, id string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	win, err := parseX11WindowID(id)
	if err != nil {
		return err
	}
	attrs, err := xproto.GetWindowAttributes(b.conn, win).Reply()
	if err != nil {
		return fmt.Errorf("cua/desktop: X11 window %s unavailable: %w", id, err)
	}

	ev := xproto.ClientMessageEvent{
		Format: 32,
		Window: win,
		Type:   b.atomNetActiveWindow,
		Data:   xproto.ClientMessageDataUnionData32New([]uint32{2, xproto.TimeCurrentTime, 0, 0, 0}),
	}
	_ = xproto.SendEvent(
		b.conn,
		false,
		b.screen.Root,
		xproto.EventMaskSubstructureRedirect|xproto.EventMaskSubstructureNotify,
		string(ev.Bytes()),
	)
	_ = xproto.ConfigureWindow(b.conn, win, xproto.ConfigWindowStackMode, []uint32{xproto.StackModeAbove})
	if attrs.MapState == xproto.MapStateViewable {
		_ = xproto.SetInputFocus(b.conn, xproto.InputFocusPointerRoot, win, xproto.TimeCurrentTime)
	}
	b.conn.Sync()

	return waitFocusLanded(ctx, x11FocusWaitTimeout, x11FocusPollInterval, func() bool {
		return b.hasFocusLanded(win)
	})
}

func (b *linuxX11Backend) CloseWindow(ctx context.Context, id string) error {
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

	switch {
	case b.hasEWMHWindowManager() && b.atomNetCloseWindow != 0:
		ev := xproto.ClientMessageEvent{
			Format: 32,
			Window: win,
			Type:   b.atomNetCloseWindow,
			Data:   xproto.ClientMessageDataUnionData32New([]uint32{xproto.TimeCurrentTime, 2, 0, 0, 0}),
		}
		_ = xproto.SendEvent(
			b.conn,
			false,
			b.screen.Root,
			xproto.EventMaskSubstructureRedirect|xproto.EventMaskSubstructureNotify,
			string(ev.Bytes()),
		)
	case b.supportsWMDeleteWindow(win):
		ev := xproto.ClientMessageEvent{
			Format: 32,
			Window: win,
			Type:   b.atomWMProtocols,
			Data:   xproto.ClientMessageDataUnionData32New([]uint32{uint32(b.atomWMDeleteWindow), xproto.TimeCurrentTime, 0, 0, 0}),
		}
		_ = xproto.SendEvent(b.conn, false, win, xproto.EventMaskNoEvent, string(ev.Bytes()))
	default:
		_ = xproto.DestroyWindow(b.conn, win)
	}
	b.conn.Sync()
	return nil
}

func (b *linuxX11Backend) hasEWMHWindowManager() bool {
	if b.atomNetSupportingWMCheck == 0 {
		return false
	}
	data, ok := b.getProperty(b.screen.Root, b.atomNetSupportingWMCheck, xproto.AtomWindow)
	return ok && len(data) >= 4 && binary.LittleEndian.Uint32(data[:4]) != 0
}

func (b *linuxX11Backend) supportsWMDeleteWindow(win xproto.Window) bool {
	if b.atomWMProtocols == 0 || b.atomWMDeleteWindow == 0 {
		return false
	}
	return slices.Contains(b.getAtomList(win, b.atomWMProtocols), b.atomWMDeleteWindow)
}

func waitFocusLanded(ctx context.Context, timeout, interval time.Duration, landed func() bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if landed == nil || landed() || timeout <= 0 {
		return nil
	}
	if interval <= 0 {
		interval = x11FocusPollInterval
	}
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline.C:
			return nil
		case <-ticker.C:
			if landed() {
				return nil
			}
		}
	}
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

	origGroup := b.activeXKBGroupLocked()
	curGroup := origGroup
	defer func() {
		if curGroup != origGroup && b.conn != nil {
			b.lockXKBGroupLocked(origGroup)
		}
	}()

	for _, sym := range textToKeysyms(text) {
		if err := ctx.Err(); err != nil {
			return err
		}
		xSym := xproto.Keysym(sym)
		var (
			binding keyBinding
			ok      bool
		)
		if curGroup >= 0 && curGroup < len(b.groupMaps) {
			binding, ok = b.groupMaps[curGroup][xSym]
		}
		if !ok && b.hasXKB {
			if targetGroup, otherBinding, found := b.findKeysymInOtherGroupsLocked(xSym, curGroup); found {
				b.lockXKBGroupLocked(targetGroup)
				curGroup = targetGroup
				binding = otherBinding
				ok = true
			}
		}
		if !ok {
			var err error
			binding, err = b.resolveKeysymLocked(ctx, xSym, curGroup, false)
			if err != nil {
				return err
			}
		}
		if err := b.tapKeyLocked(curGroup, nil, binding); err != nil {
			return err
		}
	}
	b.conn.Sync()
	return nil
}

func (b *linuxX11Backend) findKeysymInOtherGroupsLocked(sym xproto.Keysym, skipGroup int) (int, keyBinding, bool) {
	for g, gm := range b.groupMaps {
		if g == skipGroup {
			continue
		}
		if binding, ok := gm[sym]; ok {
			return g, binding, true
		}
	}
	return 0, keyBinding{}, false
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

	group := b.activeXKBGroupLocked()
	modCodes := make([]xproto.Keycode, 0, len(modSyms))
	for _, ms := range modSyms {
		mb, err := b.resolveKeysymLocked(ctx, xproto.Keysym(ms), group, true)
		if err != nil {
			return err
		}
		modCodes = append(modCodes, mb.keycode)
	}

	resolveGroup := group
	if hasAcceleratorModifier(modSyms) && targetSym >= 0x20 && targetSym <= 0x7e {
		resolveGroup = 0
	}
	targetBinding, err := b.resolveKeysymLocked(ctx, xproto.Keysym(targetSym), resolveGroup, len(modSyms) > 0)
	if err != nil {
		return err
	}

	if err := b.tapKeyLocked(group, modCodes, targetBinding); err != nil {
		return err
	}
	b.conn.Sync()
	return nil
}

func hasAcceleratorModifier(modSyms []uint32) bool {
	for _, ms := range modSyms {
		switch ms {
		case keysymControlL, keysymAltL, keysymSuperL:
			return true
		}
	}
	return false
}

const x11PointerButtonsMask = uint16(
	xproto.KeyButMaskButton1 |
		xproto.KeyButMaskButton2 |
		xproto.KeyButMaskButton3 |
		xproto.KeyButMaskButton4 |
		xproto.KeyButMaskButton5,
)

func (b *linuxX11Backend) PointerState() (int, int, bool, bool) {
	conn := b.conn
	if conn == nil || b.screen == nil {
		return 0, 0, false, false
	}
	rep, err := xproto.QueryPointer(conn, b.screen.Root).Reply()
	if err != nil {
		return 0, 0, false, false
	}
	pressed := (rep.Mask & x11PointerButtonsMask) != 0
	return int(rep.RootX), int(rep.RootY), pressed, true
}

func (b *linuxX11Backend) CursorPos() (int, int, bool) {
	x, y, _, ok := b.PointerState()
	return x, y, ok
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
	if b.groupMaps != nil {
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

	groupMaps, scratch := buildX11Keymaps(minKC, maxKC, perKC, rep.Keysyms)
	b.groupMaps = groupMaps
	b.scratch = scratch
	return nil
}

func buildX11Keymap(minKC, maxKC xproto.Keycode, perKC int, keysyms []xproto.Keysym) (map[xproto.Keysym]keyBinding, *x11ScratchPool) {
	groups, pool := buildX11Keymaps(minKC, maxKC, perKC, keysyms)
	if len(groups) == 0 {
		return make(map[xproto.Keysym]keyBinding), pool
	}
	return groups[0], pool
}

func buildX11Keymaps(minKC, maxKC xproto.Keycode, perKC int, keysyms []xproto.Keysym) ([]map[xproto.Keysym]keyBinding, *x11ScratchPool) {
	numGroups := max(1, min(maxX11KBGroups, (perKC+1)/2))
	groups := make([]map[xproto.Keysym]keyBinding, numGroups)
	for g := range numGroups {
		groups[g] = make(map[xproto.Keysym]keyBinding)
	}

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
			// Skip evdev reserved keycode 8 when higher keycodes exist, since XKB evdev
			// assigns no key name to keycode 8 (<ESC> starts at 9).
			if kc == 8 && maxKC > 8 {
				continue
			}
			if len(pool) < maxX11ScratchPoolSize {
				code := xproto.Keycode(kc)
				pool = append(pool, code)
				origRows[code] = append([]xproto.Keysym(nil), row...)
			}
			continue
		}

		for g := range numGroups {
			col0 := g * 2
			col1 := col0 + 1
			if col0 < perKC && row[col0] != 0 {
				registerGroupBinding(groups[g], row[col0], keyBinding{keycode: xproto.Keycode(kc), shift: false})
			}
			if col1 < perKC && row[col1] != 0 {
				registerGroupBinding(groups[g], row[col1], keyBinding{keycode: xproto.Keycode(kc), shift: true})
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

	return groups, &x11ScratchPool{
		perKC:    perKC,
		pool:     pool,
		origRows: origRows,
		symToKC:  make(map[xproto.Keysym]xproto.Keycode, len(pool)),
		kcToSym:  make(map[xproto.Keycode]xproto.Keysym, len(pool)),
		modified: make(map[xproto.Keycode]bool, len(pool)),
	}
}

func registerGroupBinding(groupMap map[xproto.Keysym]keyBinding, sym xproto.Keysym, binding keyBinding) {
	if sym == 0 {
		return
	}
	if _, exists := groupMap[sym]; !exists {
		groupMap[sym] = binding
	}
	if uSym, ok := legacyX11KeysymToUnicode(sym); ok {
		if _, exists := groupMap[uSym]; !exists {
			groupMap[uSym] = binding
		}
	}
}

// legacyX11KeysymToUnicode translates legacy X11 Cyrillic keysyms (0x06a1..0x06ff from X11/keysymdef.h)
// into 0x01000000|rune Unicode keysyms produced by runeToKeysym so static XKB group maps hit directly.
func legacyX11KeysymToUnicode(sym xproto.Keysym) (xproto.Keysym, bool) {
	if sym < 0x06a1 || sym > 0x06ff {
		return 0, false
	}
	table := [0x06ff - 0x06a1 + 1]rune{
		// 0x06a1..0x06af: Serbian/Macedonian/Ukrainian/Belarusian lowercase + XK_Cyrillic_io (0x06a3)
		'\u0452', '\u0453', 'ё', '\u0454', '\u0455', '\u0456', '\u0457', '\u0458',
		'\u0459', '\u045a', '\u045b', '\u045c', '\u0491', '\u045e', '\u045f',
		// 0x06b0: XK_numerosign
		'№',
		// 0x06b1..0x06bf: Serbian/Macedonian/Ukrainian/Belarusian uppercase + XK_Cyrillic_IO (0x06b3)
		'\u0402', '\u0403', 'Ё', '\u0404', '\u0405', '\u0406', '\u0407', '\u0408',
		'\u0409', '\u040a', '\u040b', '\u040c', '\u0490', '\u040e', '\u040f',
		// 0x06c0..0x06df: KOI8-R lowercase XK_Cyrillic_yu..XK_Cyrillic_hardsign
		'ю', 'а', 'б', 'ц', 'д', 'е', 'ф', 'г', 'х', 'и', 'й', 'к', 'л', 'м', 'н', 'о',
		'п', 'я', 'р', 'с', 'т', 'у', 'ж', 'в', 'ь', 'ы', 'з', 'ш', 'э', 'щ', 'ч', 'ъ',
		// 0x06e0..0x06ff: KOI8-R uppercase XK_Cyrillic_YU..XK_Cyrillic_HARDSIGN
		'Ю', 'А', 'Б', 'Ц', 'Д', 'Е', 'Ф', 'Г', 'Х', 'И', 'Й', 'К', 'Л', 'М', 'Н', 'О',
		'П', 'Я', 'Р', 'С', 'Т', 'У', 'Ж', 'В', 'Ь', 'Ы', 'З', 'Ш', 'Э', 'Щ', 'Ч', 'Ъ',
	}
	r := table[sym-0x06a1]
	if r == 0 {
		return 0, false
	}
	return xproto.Keysym(runeToKeysym(r)), true
}

func (p *x11ScratchPool) resolve(
	ctx context.Context,
	sym xproto.Keysym,
	changeFn func(kc xproto.Keycode, perKC int, row []xproto.Keysym) error,
	syncFn func(),
	drainFn func(context.Context) error,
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
		if drainFn != nil {
			if err := drainFn(ctx); err != nil {
				return keyBinding{}, err
			}
		}
		delete(p.symToKC, oldSym)
		delete(p.kcToSym, slot)
	}

	row := make([]xproto.Keysym, p.perKC)
	for i := range row {
		row[i] = sym
	}

	if changeFn != nil {
		if err := changeFn(slot, p.perKC, row); err != nil {
			return keyBinding{}, fmt.Errorf("cua/desktop: ChangeKeyboardMapping keycode %d keysym 0x%x: %w", slot, uint32(sym), err)
		}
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
	changeFn func(kc xproto.Keycode, perKC int, row []xproto.Keysym) error,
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
			_ = changeFn(kc, p.perKC, origRow)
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

func (b *linuxX11Backend) lookupStaticKeysymLocked(sym xproto.Keysym, group int, allowGroup0Fallback bool) (keyBinding, bool) {
	if group >= 0 && group < len(b.groupMaps) {
		if binding, ok := b.groupMaps[group][sym]; ok {
			return binding, true
		}
	}
	if allowGroup0Fallback && group != 0 && len(b.groupMaps) > 0 {
		if binding, ok := b.groupMaps[0][sym]; ok {
			return binding, true
		}
	}
	return keyBinding{}, false
}

func (b *linuxX11Backend) resolveKeysymLocked(ctx context.Context, sym xproto.Keysym, group int, allowGroup0Fallback bool) (keyBinding, error) {
	if sym == 0 {
		return keyBinding{}, errors.New("cua/desktop: zero X11 keysym")
	}
	if binding, ok := b.lookupStaticKeysymLocked(sym, group, allowGroup0Fallback); ok {
		return binding, nil
	}
	return b.scratch.resolve(
		ctx,
		sym,
		func(kc xproto.Keycode, perKC int, row []xproto.Keysym) error {
			return xproto.ChangeKeyboardMappingChecked(b.conn, 1, kc, byte(perKC), row).Check()
		},
		b.conn.Sync,
		func(dctx context.Context) error {
			return waitDurationContext(dctx, x11ScratchReuseDrainDelay)
		},
	)
}

func waitDurationContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func (b *linuxX11Backend) tapKeyLocked(group int, modCodes []xproto.Keycode, binding keyBinding) error {
	pressed := make([]xproto.Keycode, 0, len(modCodes)+1)
	seen := make(map[xproto.Keycode]bool, len(modCodes)+1)
	for _, mc := range modCodes {
		if !seen[mc] {
			seen[mc] = true
			pressed = append(pressed, mc)
		}
	}
	if binding.shift {
		shiftBinding, ok := b.lookupStaticKeysymLocked(xproto.Keysym(keysymShiftL), group, true)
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
