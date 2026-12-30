//go:build linux

package desktop

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/duq-ecosystem/cua"
	"github.com/godbus/dbus/v5"
)

type fakeWaylandPortal struct {
	conn   *dbus.Conn
	tmpDir string

	mu                  sync.Mutex
	sessionsCreated     int
	selectSourcesCalled int
	activeSession       dbus.ObjectPath
	failNextMotionOnce  bool
	seenRestoreTokens   []string
	motionStreams       []uint32
	buttons             []int32
	axes                []int32
	keysyms             []int32
}

type fakeScreenshotPortal struct{ p *fakeWaylandPortal }
type fakeScreenCastPortal struct{ p *fakeWaylandPortal }
type fakeRemoteDesktopPortal struct{ p *fakeWaylandPortal }
type fakePortalSession struct{ p *fakeWaylandPortal }

func (s *fakeScreenshotPortal) Screenshot(sender dbus.Sender, _ string, opts map[string]dbus.Variant) (dbus.ObjectPath, *dbus.Error) {
	token, _ := opts["handle_token"].Value().(string)
	reqPath := portalRequestPath(string(sender), token)

	shotPath := filepath.Join(s.p.tmpDir, fmt.Sprintf("shot_%s.png", token))
	img := image.NewRGBA(image.Rect(0, 0, 640, 480))
	for y := range 480 {
		for x := range 640 {
			img.SetRGBA(x, y, color.RGBA{R: 30, G: 60, B: 90, A: 255})
		}
	}
	f, err := os.Create(shotPath)
	if err != nil {
		return "", dbus.MakeFailedError(err)
	}
	_ = png.Encode(f, img)
	_ = f.Close()

	go func() {
		time.Sleep(10 * time.Millisecond)
		_ = s.p.conn.Emit(reqPath, portalIfaceRequest+".Response", uint32(0), map[string]dbus.Variant{
			"uri": dbus.MakeVariant("file://" + shotPath),
		})
	}()
	return reqPath, nil
}

func (r *fakeRemoteDesktopPortal) CreateSession(sender dbus.Sender, opts map[string]dbus.Variant) (dbus.ObjectPath, *dbus.Error) {
	token, _ := opts["handle_token"].Value().(string)
	reqPath := portalRequestPath(string(sender), token)

	r.p.mu.Lock()
	r.p.sessionsCreated++
	n := r.p.sessionsCreated
	sessPath := dbus.ObjectPath(fmt.Sprintf("/org/freedesktop/portal/desktop/session/test/%d", n))
	r.p.activeSession = sessPath
	r.p.mu.Unlock()

	_ = r.p.conn.Export(&fakePortalSession{p: r.p}, sessPath, portalIfaceSession)

	go func() {
		time.Sleep(10 * time.Millisecond)
		_ = r.p.conn.Emit(reqPath, portalIfaceRequest+".Response", uint32(0), map[string]dbus.Variant{
			"session_handle": dbus.MakeVariant(string(sessPath)),
		})
	}()
	return reqPath, nil
}

func (r *fakeRemoteDesktopPortal) SelectDevices(sender dbus.Sender, _ dbus.ObjectPath, opts map[string]dbus.Variant) (dbus.ObjectPath, *dbus.Error) {
	token, _ := opts["handle_token"].Value().(string)
	reqPath := portalRequestPath(string(sender), token)
	if tokVar, ok := opts["restore_token"]; ok {
		if tok, ok := tokVar.Value().(string); ok {
			r.p.mu.Lock()
			r.p.seenRestoreTokens = append(r.p.seenRestoreTokens, tok)
			r.p.mu.Unlock()
		}
	}
	go func() {
		time.Sleep(10 * time.Millisecond)
		_ = r.p.conn.Emit(reqPath, portalIfaceRequest+".Response", uint32(0), map[string]dbus.Variant{})
	}()
	return reqPath, nil
}

func (c *fakeScreenCastPortal) SelectSources(sender dbus.Sender, _ dbus.ObjectPath, opts map[string]dbus.Variant) (dbus.ObjectPath, *dbus.Error) {
	token, _ := opts["handle_token"].Value().(string)
	reqPath := portalRequestPath(string(sender), token)
	c.p.mu.Lock()
	c.p.selectSourcesCalled++
	c.p.mu.Unlock()
	go func() {
		time.Sleep(10 * time.Millisecond)
		_ = c.p.conn.Emit(reqPath, portalIfaceRequest+".Response", uint32(0), map[string]dbus.Variant{})
	}()
	return reqPath, nil
}

func (r *fakeRemoteDesktopPortal) Start(sender dbus.Sender, _ dbus.ObjectPath, _ string, opts map[string]dbus.Variant) (dbus.ObjectPath, *dbus.Error) {
	token, _ := opts["handle_token"].Value().(string)
	reqPath := portalRequestPath(string(sender), token)

	r.p.mu.Lock()
	hasCast := r.p.selectSourcesCalled > 0
	sessNum := r.p.sessionsCreated
	r.p.mu.Unlock()

	results := map[string]dbus.Variant{
		"devices":       dbus.MakeVariant(uint32(3)),
		"restore_token": dbus.MakeVariant(fmt.Sprintf("persisted-tok-%d", sessNum)),
	}
	if hasCast {
		results["streams"] = dbus.MakeVariant([]portalStream{
			{NodeID: 77, Props: map[string]dbus.Variant{"size": dbus.MakeVariant([]int32{640, 480})}},
		})
	}
	go func() {
		time.Sleep(10 * time.Millisecond)
		_ = r.p.conn.Emit(reqPath, portalIfaceRequest+".Response", uint32(0), results)
	}()
	return reqPath, nil
}

func (r *fakeRemoteDesktopPortal) NotifyPointerMotionAbsolute(sess dbus.ObjectPath, _ map[string]dbus.Variant, stream uint32, _, _ float64) *dbus.Error {
	r.p.mu.Lock()
	defer r.p.mu.Unlock()
	if r.p.failNextMotionOnce {
		r.p.failNextMotionOnce = false
		return dbus.NewError("org.freedesktop.DBus.Error.UnknownObject", []any{"session expired"})
	}
	if sess != r.p.activeSession {
		return dbus.NewError("org.freedesktop.DBus.Error.UnknownObject", []any{"stale session"})
	}
	if stream == 0 {
		return dbus.NewError("org.freedesktop.portal.Error.InvalidArgument", []any{"stream node ID cannot be 0"})
	}
	r.p.motionStreams = append(r.p.motionStreams, stream)
	return nil
}

func (r *fakeRemoteDesktopPortal) NotifyPointerButton(sess dbus.ObjectPath, _ map[string]dbus.Variant, button int32, state uint32) *dbus.Error {
	r.p.mu.Lock()
	defer r.p.mu.Unlock()
	if sess != r.p.activeSession {
		return dbus.NewError("org.freedesktop.DBus.Error.UnknownObject", []any{"stale session"})
	}
	if state == 1 {
		r.p.buttons = append(r.p.buttons, button)
	}
	return nil
}

func (r *fakeRemoteDesktopPortal) NotifyPointerAxisDiscrete(sess dbus.ObjectPath, _ map[string]dbus.Variant, _ uint32, steps int32) *dbus.Error {
	r.p.mu.Lock()
	defer r.p.mu.Unlock()
	if sess != r.p.activeSession {
		return dbus.NewError("org.freedesktop.DBus.Error.UnknownObject", []any{"stale session"})
	}
	r.p.axes = append(r.p.axes, steps)
	return nil
}

func (r *fakeRemoteDesktopPortal) NotifyKeyboardKeysym(sess dbus.ObjectPath, _ map[string]dbus.Variant, keysym int32, state uint32) *dbus.Error {
	r.p.mu.Lock()
	defer r.p.mu.Unlock()
	if sess != r.p.activeSession {
		return dbus.NewError("org.freedesktop.DBus.Error.UnknownObject", []any{"stale session"})
	}
	if state == 1 {
		r.p.keysyms = append(r.p.keysyms, keysym)
	}
	return nil
}

func (s *fakePortalSession) Close() *dbus.Error { return nil }

type fakeA11yBus struct{ addr string }

func (b *fakeA11yBus) GetAddress() (string, *dbus.Error) { return b.addr, nil }

type fakeATSPINode struct {
	busName  string
	role     string
	name     string
	ifaces   []string
	states   []uint32
	bounds   atspiExtents
	children []atspiObjRef
	focused  *atomic.Bool
}

func (n *fakeATSPINode) GetInterfaces() ([]string, *dbus.Error) { return n.ifaces, nil }
func (n *fakeATSPINode) GetRoleName() (string, *dbus.Error)     { return n.role, nil }
func (n *fakeATSPINode) GetState() ([]uint32, *dbus.Error)      { return n.states, nil }
func (n *fakeATSPINode) GetChildren() ([]atspiObjRef, *dbus.Error) {
	return n.children, nil
}
func (n *fakeATSPINode) GetExtents(_ uint32) (atspiExtents, *dbus.Error) { return n.bounds, nil }
func (n *fakeATSPINode) GrabFocus() (bool, *dbus.Error) {
	if n.focused != nil {
		n.focused.Store(true)
	}
	return true, nil
}
func (n *fakeATSPINode) Get(_, prop string) (dbus.Variant, *dbus.Error) {
	switch prop {
	case "Name":
		return dbus.MakeVariant(n.name), nil
	case "NActions":
		return dbus.MakeVariant(int32(1)), nil
	case "ChildCount":
		return dbus.MakeVariant(int32(len(n.children))), nil
	default:
		return dbus.MakeVariant(""), nil
	}
}

func startPrivateDBusDaemon(t *testing.T) string {
	t.Helper()
	bin, err := exec.LookPath("dbus-daemon")
	if err != nil {
		t.Skip("dbus-daemon not installed")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(ctx, bin, "--session", "--nofork", "--print-address=1")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		t.Fatalf("StdoutPipe: %v", err)
	}
	if err := cmd.Start(); err != nil {
		cancel()
		t.Fatalf("start dbus-daemon: %v", err)
	}
	t.Cleanup(func() {
		cancel()
		_ = cmd.Wait()
	})
	sc := bufio.NewScanner(stdout)
	if !sc.Scan() {
		t.Fatalf("dbus-daemon printed no address")
	}
	return strings.TrimSpace(sc.Text())
}

func TestWaylandPortalBackendEndToEndOverDBus(t *testing.T) {
	t.Parallel()

	busAddr := startPrivateDBusDaemon(t)
	srvConn, err := dbus.Connect(busAddr)
	if err != nil {
		t.Fatalf("connect srvConn: %v", err)
	}
	t.Cleanup(func() { _ = srvConn.Close() })

	for _, name := range []string{portalDest, "org.a11y.Bus", atspiRegistryDest} {
		reply, rErr := srvConn.RequestName(name, dbus.NameFlagDoNotQueue)
		if rErr != nil || reply != dbus.RequestNameReplyPrimaryOwner {
			t.Fatalf("RequestName(%s) = (%v, %v)", name, reply, rErr)
		}
	}

	portal := &fakeWaylandPortal{conn: srvConn, tmpDir: t.TempDir()}
	_ = srvConn.Export(&fakeScreenshotPortal{p: portal}, portalPath, portalIfaceScreen)
	_ = srvConn.Export(&fakeScreenCastPortal{p: portal}, portalPath, portalIfaceCast)
	_ = srvConn.Export(&fakeRemoteDesktopPortal{p: portal}, portalPath, portalIfaceRemote)
	_ = srvConn.Export(&fakeA11yBus{addr: busAddr}, "/org/a11y/bus", "org.a11y.Bus")

	visWord := uint32((1 << atspiStateBitVisible) | (1 << atspiStateBitShowing) | (1 << atspiStateBitEnabled) | (1 << atspiStateBitActive))
	var winFocused atomic.Bool
	srvName := srvConn.Names()[0]

	rootNode := &fakeATSPINode{
		busName:  srvName,
		role:     "desktop frame",
		name:     "main",
		ifaces:   []string{atspiIfaceAccessible},
		states:   []uint32{visWord},
		children: []atspiObjRef{{Name: srvName, Path: "/org/a11y/atspi/accessible/app1"}},
	}
	appNode := &fakeATSPINode{
		busName:  srvName,
		role:     "application",
		name:     "WaylandEditor",
		ifaces:   []string{atspiIfaceAccessible},
		states:   []uint32{visWord},
		children: []atspiObjRef{{Name: srvName, Path: "/org/a11y/atspi/accessible/win1"}},
	}
	winNode := &fakeATSPINode{
		busName:  srvName,
		role:     "frame",
		name:     "Notes.md",
		ifaces:   []string{atspiIfaceAccessible, atspiIfaceComponent},
		states:   []uint32{visWord},
		bounds:   atspiExtents{X: 0, Y: 0, W: 640, H: 480},
		children: []atspiObjRef{{Name: srvName, Path: "/org/a11y/atspi/accessible/btn1"}},
		focused:  &winFocused,
	}
	btnNode := &fakeATSPINode{
		busName: srvName,
		role:    "push button",
		name:    "Publish",
		ifaces:  []string{atspiIfaceAccessible, atspiIfaceComponent, atspiIfaceAction},
		states:  []uint32{visWord},
		bounds:  atspiExtents{X: 40, Y: 60, W: 120, H: 40},
	}

	for path, node := range map[dbus.ObjectPath]*fakeATSPINode{
		atspiRootPath:                     rootNode,
		"/org/a11y/atspi/accessible/app1": appNode,
		"/org/a11y/atspi/accessible/win1": winNode,
		"/org/a11y/atspi/accessible/btn1": btnNode,
	} {
		_ = srvConn.Export(node, path, atspiIfaceAccessible)
		_ = srvConn.Export(node, path, atspiIfaceComponent)
		_ = srvConn.Export(node, path, "org.freedesktop.DBus.Properties")
	}

	// Create a real Unix socket wayland-0 in XDG_RUNTIME_DIR with WAYLAND_DISPLAY="" and DISPLAY=""
	// to verify runtime Wayland socket auto-discovery for systemd --user units!
	runtimeDir := t.TempDir()
	wlSockPath := filepath.Join(runtimeDir, "wayland-0")
	wlLis, err := net.Listen("unix", wlSockPath)
	if err != nil {
		t.Fatalf("listen wayland-0 unix socket: %v", err)
	}
	t.Cleanup(func() { _ = wlLis.Close() })

	stateDir := t.TempDir()
	env := func(k string) (string, bool) {
		switch k {
		case "XDG_RUNTIME_DIR":
			return runtimeDir, true
		case "XDG_SESSION_TYPE":
			return "wayland", true
		case "DBUS_SESSION_BUS_ADDRESS":
			return busAddr, true
		default:
			return "", false
		}
	}

	drv, err := Open(stateDir, env)
	if err != nil {
		t.Fatalf("Open(Wayland) error = %v", err)
	}
	t.Cleanup(func() { _ = drv.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	// 1. Windows & FocusWindow over AT-SPI2.
	wins, err := drv.Windows(ctx)
	if err != nil || len(wins) != 1 || wins[0].Title != "Notes.md" || wins[0].App != "WaylandEditor" {
		t.Fatalf("Windows() = (%+v, %v)", wins, err)
	}
	if err := drv.FocusWindow(ctx, wins[0].ID); err != nil || !winFocused.Load() {
		t.Fatalf("FocusWindow(%s) = %v, focused=%t", wins[0].ID, err, winFocused.Load())
	}

	// 2. Full & cropped Set-of-Marks Snapshot over org.freedesktop.portal.Screenshot.
	snap, err := drv.Snapshot(ctx, SnapshotOptions{Vision: true, Marks: true})
	if err != nil || len(snap.Elements) != 2 || snap.Elements[1].Name != "Publish" || len(snap.JPEG) == 0 {
		t.Fatalf("Snapshot(Wayland) = (%+v, %v)", snap, err)
	}
	if cfg, jErr := jpeg.DecodeConfig(bytes.NewReader(snap.JPEG)); jErr != nil || cfg.Width != 640 || cfg.Height != 480 {
		t.Fatalf("Snapshot JPEG config = (%+v, %v)", cfg, jErr)
	}
	cropSnap, err := drv.Snapshot(ctx, SnapshotOptions{Vision: true, Crop: &cua.Rect{X: 10, Y: 10, W: 200, H: 150}})
	if err != nil {
		t.Fatalf("Snapshot(crop) error = %v", err)
	}
	if cfg, jErr := jpeg.DecodeConfig(bytes.NewReader(cropSnap.JPEG)); jErr != nil || cfg.Width != 200 || cfg.Height != 150 {
		t.Fatalf("Cropped JPEG config = (%+v, %v)", cfg, jErr)
	}

	// 3. Act batch over org.freedesktop.portal.RemoteDesktop + ScreenCast.SelectSources (streamNodeID = 77).
	res, err := drv.Act(ctx, snap.ID, []cua.Action{
		{Kind: cua.ActClick, Ref: "@e2"},
		{Kind: cua.ActRightClick, X: 100, Y: 120},
		{Kind: cua.ActDrag, X: 50, Y: 50, ToX: 250, ToY: 250},
		{Kind: cua.ActScroll, X: 100, Y: 100, DeltaY: 240, DeltaX: -120},
		{Kind: cua.ActType, Text: "Привет 🚀"},
		{Kind: cua.ActPress, Key: "Ctrl+Shift+T"},
	}, false, cua.Hooks{})
	if err != nil || res.Completed != 6 {
		t.Fatalf("Act(Wayland) = (%+v, %v)", res, err)
	}

	if gotTok := loadWaylandRestoreToken(stateDir); gotTok != "persisted-tok-1" {
		t.Fatalf("saved restore_token = %q, want persisted-tok-1", gotTok)
	}

	// 4. Simulate Wayland portal session expiration and verify transparent self-healing reconnect with saved restore_token!
	portal.mu.Lock()
	portal.failNextMotionOnce = true
	portal.mu.Unlock()

	res2, err := drv.Act(ctx, snap.ID, []cua.Action{{Kind: cua.ActDoubleClick, X: 80, Y: 80}}, false, cua.Hooks{})
	if err != nil || res2.Completed != 1 {
		t.Fatalf("Act(after stale session) = (%+v, %v)", res2, err)
	}

	portal.mu.Lock()
	sessions := portal.sessionsCreated
	casts := portal.selectSourcesCalled
	streams := append([]uint32(nil), portal.motionStreams...)
	tokens := append([]string(nil), portal.seenRestoreTokens...)
	portal.mu.Unlock()

	if sessions != 2 || casts != 2 {
		t.Fatalf("sessions=%d casts=%d, want 2 and 2", sessions, casts)
	}
	if len(tokens) != 1 || tokens[0] != "persisted-tok-1" {
		t.Fatalf("seenRestoreTokens = %v, want [persisted-tok-1]", tokens)
	}
	for i, sID := range streams {
		if sID != 77 {
			t.Fatalf("motionStreams[%d] = %d, want 77", i, sID)
		}
	}
}
