//go:build linux

package desktop

import (
	"context"
	"errors"
	"fmt"
	"image"
	"image/draw"
	_ "image/jpeg"
	_ "image/png"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/duq-ecosystem/cua"
	"github.com/godbus/dbus/v5"
)

const (
	portalDest           = "org.freedesktop.portal.Desktop"
	portalPath           = dbus.ObjectPath("/org/freedesktop/portal/desktop")
	portalIfaceRequest   = "org.freedesktop.portal.Request"
	portalIfaceSession   = "org.freedesktop.portal.Session"
	portalIfaceScreen    = "org.freedesktop.portal.Screenshot"
	portalIfaceCast      = "org.freedesktop.portal.ScreenCast"
	portalIfaceRemote    = "org.freedesktop.portal.RemoteDesktop"
	restoreTokenFilename = "wayland_restore_token"
)

type portalStream struct {
	NodeID uint32
	Props  map[string]dbus.Variant
}

type linuxWaylandBackend struct {
	stateDir string
	conn     *dbus.Conn
	atspi    *atspiClient
	tokenSeq atomic.Uint64

	sessionMu     sync.Mutex
	sessionHandle dbus.ObjectPath
	streamNodeID  uint32
}

func openWaylandBackend(stateDir string, env func(string) (string, bool), atspi *atspiClient) (*linuxWaylandBackend, error) {
	conn, err := connectSessionDBus(env)
	if err != nil {
		return nil, err
	}

	var hasOwner bool
	if err := conn.BusObject().
		CallWithContext(context.Background(), "org.freedesktop.DBus.NameHasOwner", 0, portalDest).
		Store(&hasOwner); err != nil {
		_ = conn.Close()
		return nil, err
	}
	if !hasOwner {
		_ = conn.Close()
		return nil, errors.New("cua/desktop: org.freedesktop.portal.Desktop is not owned on session D-Bus")
	}

	return &linuxWaylandBackend{
		stateDir: stateDir,
		conn:     conn,
		atspi:    atspi,
	}, nil
}

func (b *linuxWaylandBackend) Close() error {
	b.sessionMu.Lock()
	sess := b.sessionHandle
	b.sessionHandle = ""
	b.streamNodeID = 0
	b.sessionMu.Unlock()

	if sess != "" && b.conn != nil && b.conn.Connected() {
		_ = b.conn.Object(portalDest, sess).Call(portalIfaceSession+".Close", 0).Err
	}
	if b.conn != nil {
		return b.conn.Close()
	}
	return nil
}

func (b *linuxWaylandBackend) Windows(ctx context.Context) ([]Window, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if b.atspi == nil {
		return nil, nil
	}
	wins, err := b.atspi.topLevelWindows(ctx)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, nil
	}
	return wins, nil
}

func (b *linuxWaylandBackend) FocusWindow(ctx context.Context, id string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if b.atspi == nil {
		return errors.New("cua/desktop: Wayland window focus requires AT-SPI2")
	}
	return b.atspi.focusWindow(ctx, id)
}

func (b *linuxWaylandBackend) CloseWindow(ctx context.Context, id string) error {
	if err := b.FocusWindow(ctx, id); err != nil {
		return err
	}
	return b.PressKey(ctx, "Alt+F4")
}

func (b *linuxWaylandBackend) CaptureImage(ctx context.Context, crop *cua.Rect, _ string) (image.Image, int, int, error) {
	if err := ctx.Err(); err != nil {
		return nil, 0, 0, err
	}

	results, err := b.callPortalRequest(ctx, func(token string) (dbus.ObjectPath, error) {
		var reqPath dbus.ObjectPath
		opts := map[string]dbus.Variant{
			"handle_token": dbus.MakeVariant(token),
			"interactive":  dbus.MakeVariant(false),
		}
		err := b.conn.Object(portalDest, portalPath).
			CallWithContext(ctx, portalIfaceScreen+".Screenshot", 0, "", opts).
			Store(&reqPath)
		return reqPath, err
	})
	if err != nil {
		return nil, 0, 0, err
	}

	uriVar, ok := results["uri"]
	if !ok {
		return nil, 0, 0, errors.New("cua/desktop: portal screenshot returned no uri")
	}
	rawURI, _ := uriVar.Value().(string)
	filePath, err := parseFileURI(rawURI)
	if err != nil {
		return nil, 0, 0, err
	}
	defer func() { _ = os.Remove(filePath) }()

	f, err := os.Open(filePath)
	if err != nil {
		return nil, 0, 0, err
	}
	defer func() { _ = f.Close() }()

	decoded, _, err := image.Decode(f)
	if err != nil {
		return nil, 0, 0, err
	}

	rgba := toRGBA(decoded)
	bounds := rgba.Bounds()
	if crop != nil && crop.W > 0 && crop.H > 0 {
		screenRect := cua.Rect{X: bounds.Min.X, Y: bounds.Min.Y, W: bounds.Dx(), H: bounds.Dy()}
		clamped := clampRect(*crop, screenRect)
		if clamped.W <= 0 || clamped.H <= 0 {
			return nil, 0, 0, errors.New("cua/desktop: crop rectangle outside Wayland screenshot bounds")
		}
		cropped := image.NewRGBA(image.Rect(0, 0, clamped.W, clamped.H))
		draw.Draw(cropped, cropped.Bounds(), rgba, image.Pt(clamped.X, clamped.Y), draw.Src)
		return cropped, clamped.X, clamped.Y, nil
	}

	return rgba, 0, 0, nil
}

func (b *linuxWaylandBackend) MoveMouse(ctx context.Context, x, y int) error {
	return b.withSession(ctx, func(sess dbus.ObjectPath, streamID uint32) error {
		return b.conn.Object(portalDest, portalPath).
			CallWithContext(
				ctx,
				portalIfaceRemote+".NotifyPointerMotionAbsolute",
				0,
				sess,
				map[string]dbus.Variant{},
				streamID,
				float64(x),
				float64(y),
			).Err
	})
}

func (b *linuxWaylandBackend) ClickMouse(ctx context.Context, x, y int, button mouseButton, count int) error {
	btnCode, err := linuxEvdevButton(button)
	if err != nil {
		return err
	}
	if count <= 0 {
		count = 1
	}
	return b.withSession(ctx, func(sess dbus.ObjectPath, streamID uint32) error {
		obj := b.conn.Object(portalDest, portalPath)
		if err := obj.CallWithContext(
			ctx,
			portalIfaceRemote+".NotifyPointerMotionAbsolute",
			0,
			sess,
			map[string]dbus.Variant{},
			streamID,
			float64(x),
			float64(y),
		).Err; err != nil {
			return err
		}
		for range count {
			if err := obj.CallWithContext(
				ctx,
				portalIfaceRemote+".NotifyPointerButton",
				0,
				sess,
				map[string]dbus.Variant{},
				btnCode,
				uint32(1),
			).Err; err != nil {
				return err
			}
			if err := obj.CallWithContext(
				ctx,
				portalIfaceRemote+".NotifyPointerButton",
				0,
				sess,
				map[string]dbus.Variant{},
				btnCode,
				uint32(0),
			).Err; err != nil {
				return err
			}
		}
		return nil
	})
}

func (b *linuxWaylandBackend) DragMouse(ctx context.Context, fromX, fromY, toX, toY int) error {
	return b.withSession(ctx, func(sess dbus.ObjectPath, streamID uint32) error {
		obj := b.conn.Object(portalDest, portalPath)
		if err := obj.CallWithContext(
			ctx,
			portalIfaceRemote+".NotifyPointerMotionAbsolute",
			0,
			sess,
			map[string]dbus.Variant{},
			streamID,
			float64(fromX),
			float64(fromY),
		).Err; err != nil {
			return err
		}
		if err := obj.CallWithContext(
			ctx,
			portalIfaceRemote+".NotifyPointerButton",
			0,
			sess,
			map[string]dbus.Variant{},
			int32(0x110),
			uint32(1),
		).Err; err != nil {
			return err
		}
		if err := obj.CallWithContext(
			ctx,
			portalIfaceRemote+".NotifyPointerMotionAbsolute",
			0,
			sess,
			map[string]dbus.Variant{},
			streamID,
			float64(toX),
			float64(toY),
		).Err; err != nil {
			return err
		}
		return obj.CallWithContext(
			ctx,
			portalIfaceRemote+".NotifyPointerButton",
			0,
			sess,
			map[string]dbus.Variant{},
			int32(0x110),
			uint32(0),
		).Err
	})
}

func (b *linuxWaylandBackend) ScrollMouse(ctx context.Context, x, y int, move bool, deltaX, deltaY int) error {
	return b.withSession(ctx, func(sess dbus.ObjectPath, streamID uint32) error {
		obj := b.conn.Object(portalDest, portalPath)
		if move {
			if err := obj.CallWithContext(
				ctx,
				portalIfaceRemote+".NotifyPointerMotionAbsolute",
				0,
				sess,
				map[string]dbus.Variant{},
				streamID,
				float64(x),
				float64(y),
			).Err; err != nil {
				return err
			}
		}
		if steps := signedScrollSteps(deltaY); steps != 0 {
			if err := obj.CallWithContext(
				ctx,
				portalIfaceRemote+".NotifyPointerAxisDiscrete",
				0,
				sess,
				map[string]dbus.Variant{},
				uint32(0),
				int32(steps),
			).Err; err != nil {
				return err
			}
		}
		if steps := signedScrollSteps(deltaX); steps != 0 {
			if err := obj.CallWithContext(
				ctx,
				portalIfaceRemote+".NotifyPointerAxisDiscrete",
				0,
				sess,
				map[string]dbus.Variant{},
				uint32(1),
				int32(steps),
			).Err; err != nil {
				return err
			}
		}
		return nil
	})
}

func (b *linuxWaylandBackend) TypeText(ctx context.Context, text string) error {
	if text == "" {
		return nil
	}
	syms := textToKeysyms(text)
	return b.withSession(ctx, func(sess dbus.ObjectPath, _ uint32) error {
		obj := b.conn.Object(portalDest, portalPath)
		for _, sym := range syms {
			if err := notifyPortalKeysym(ctx, obj, sess, sym, true); err != nil {
				return err
			}
			if err := notifyPortalKeysym(ctx, obj, sess, sym, false); err != nil {
				return err
			}
		}
		return nil
	})
}

func (b *linuxWaylandBackend) PressKey(ctx context.Context, key string) error {
	modSyms, targetSym, err := parseKeyChord(key)
	if err != nil {
		return err
	}
	return b.withSession(ctx, func(sess dbus.ObjectPath, _ uint32) error {
		obj := b.conn.Object(portalDest, portalPath)
		for _, ms := range modSyms {
			if err := notifyPortalKeysym(ctx, obj, sess, ms, true); err != nil {
				return err
			}
		}
		if err := notifyPortalKeysym(ctx, obj, sess, targetSym, true); err != nil {
			return err
		}
		if err := notifyPortalKeysym(ctx, obj, sess, targetSym, false); err != nil {
			return err
		}
		for i := len(modSyms) - 1; i >= 0; i-- {
			if err := notifyPortalKeysym(ctx, obj, sess, modSyms[i], false); err != nil {
				return err
			}
		}
		return nil
	})
}

func (b *linuxWaylandBackend) CursorPos() (int, int, bool) {
	return 0, 0, false
}

func (b *linuxWaylandBackend) PointerState() (int, int, bool, bool) {
	return 0, 0, false, false
}

func (b *linuxWaylandBackend) withSession(ctx context.Context, fn func(dbus.ObjectPath, uint32) error) error {
	sess, streamID, err := b.ensureSession(ctx)
	if err != nil {
		return err
	}
	err = fn(sess, streamID)
	if err == nil || ctx.Err() != nil {
		return err
	}
	b.invalidateSession(sess)
	sess2, streamID2, reopenErr := b.ensureSession(ctx)
	if reopenErr != nil {
		return err
	}
	return fn(sess2, streamID2)
}

func (b *linuxWaylandBackend) invalidateSession(sess dbus.ObjectPath) {
	b.sessionMu.Lock()
	if b.sessionHandle == sess {
		b.sessionHandle = ""
		b.streamNodeID = 0
	}
	b.sessionMu.Unlock()
}

func (b *linuxWaylandBackend) ensureSession(ctx context.Context) (dbus.ObjectPath, uint32, error) {
	if err := ctx.Err(); err != nil {
		return "", 0, err
	}

	b.sessionMu.Lock()
	defer b.sessionMu.Unlock()

	if b.sessionHandle != "" {
		return b.sessionHandle, b.streamNodeID, nil
	}

	obj := b.conn.Object(portalDest, portalPath)

	createResults, err := b.callPortalRequest(ctx, func(token string) (dbus.ObjectPath, error) {
		sessionToken := fmt.Sprintf("cua_sess_%d_%d", os.Getpid(), b.tokenSeq.Add(1))
		var reqPath dbus.ObjectPath
		opts := map[string]dbus.Variant{
			"handle_token":         dbus.MakeVariant(token),
			"session_handle_token": dbus.MakeVariant(sessionToken),
		}
		err := obj.CallWithContext(ctx, portalIfaceRemote+".CreateSession", 0, opts).Store(&reqPath)
		return reqPath, err
	})
	if err != nil {
		return "", 0, err
	}

	sessPath, ok := variantObjectPath(createResults["session_handle"])
	if !ok || sessPath == "" {
		return "", 0, errors.New("cua/desktop: portal RemoteDesktop.CreateSession returned no session_handle")
	}

	closeOnErr := func() {
		_ = b.conn.Object(portalDest, sessPath).Call(portalIfaceSession+".Close", 0).Err
	}

	restoreToken := loadWaylandRestoreToken(b.stateDir)
	if _, err := b.callPortalRequest(ctx, func(token string) (dbus.ObjectPath, error) {
		var reqPath dbus.ObjectPath
		opts := map[string]dbus.Variant{
			"handle_token": dbus.MakeVariant(token),
			"types":        dbus.MakeVariant(uint32(3)),
			"persist_mode": dbus.MakeVariant(uint32(2)),
		}
		if restoreToken != "" {
			opts["restore_token"] = dbus.MakeVariant(restoreToken)
		}
		err := obj.CallWithContext(ctx, portalIfaceRemote+".SelectDevices", 0, sessPath, opts).Store(&reqPath)
		return reqPath, err
	}); err != nil {
		closeOnErr()
		return "", 0, err
	}

	// Attach monitor coordinate stream via ScreenCast.SelectSources so NotifyPointerMotionAbsolute
	// receives a valid PipeWire stream node ID across GNOME Mutter, KDE KWin, and wlroots portals.
	if err := b.selectScreenCastMonitor(ctx, obj, sessPath); err != nil {
		closeOnErr()
		return "", 0, err
	}

	startResults, err := b.callPortalRequest(ctx, func(token string) (dbus.ObjectPath, error) {
		var reqPath dbus.ObjectPath
		opts := map[string]dbus.Variant{
			"handle_token": dbus.MakeVariant(token),
		}
		err := obj.CallWithContext(ctx, portalIfaceRemote+".Start", 0, sessPath, "", opts).Store(&reqPath)
		return reqPath, err
	})
	if err != nil {
		closeOnErr()
		return "", 0, err
	}

	if tokVar, hasTok := startResults["restore_token"]; hasTok {
		if newToken, ok := tokVar.Value().(string); ok && strings.TrimSpace(newToken) != "" {
			_ = saveWaylandRestoreToken(b.stateDir, strings.TrimSpace(newToken))
		}
	}

	streamID := extractPortalStreamID(startResults["streams"])
	b.sessionHandle = sessPath
	b.streamNodeID = streamID
	return sessPath, streamID, nil
}

func (b *linuxWaylandBackend) selectScreenCastMonitor(ctx context.Context, obj dbus.BusObject, sessPath dbus.ObjectPath) error {
	_, err := b.callPortalRequest(ctx, func(token string) (dbus.ObjectPath, error) {
		var reqPath dbus.ObjectPath
		opts := map[string]dbus.Variant{
			"handle_token": dbus.MakeVariant(token),
			"types":        dbus.MakeVariant(uint32(1)),
			"multiple":     dbus.MakeVariant(false),
		}
		err := obj.CallWithContext(ctx, portalIfaceCast+".SelectSources", 0, sessPath, opts).Store(&reqPath)
		return reqPath, err
	})
	if err == nil {
		return nil
	}
	var dbusErr dbus.Error
	if errors.As(err, &dbusErr) && (strings.Contains(dbusErr.Name, "UnknownInterface") || strings.Contains(dbusErr.Name, "UnknownMethod")) {
		return nil
	}
	return err
}

func extractPortalStreamID(streamsVar dbus.Variant) uint32 {
	if streamsVar.Value() == nil {
		return 0
	}
	switch streams := streamsVar.Value().(type) {
	case []portalStream:
		if len(streams) > 0 {
			return streams[0].NodeID
		}
	case [][]any:
		if len(streams) > 0 && len(streams[0]) > 0 {
			if id, ok := streams[0][0].(uint32); ok {
				return id
			}
		}
	case []any:
		if len(streams) > 0 {
			if pair, ok := streams[0].([]any); ok && len(pair) > 0 {
				if id, ok := pair[0].(uint32); ok {
					return id
				}
			}
		}
	}
	return 0
}

func (b *linuxWaylandBackend) callPortalRequest(
	ctx context.Context,
	callFn func(token string) (dbus.ObjectPath, error),
) (map[string]dbus.Variant, error) {
	names := b.conn.Names()
	if len(names) == 0 {
		return nil, errors.New("cua/desktop: D-Bus connection has no unique name")
	}

	token := fmt.Sprintf("cua_%d_%d", os.Getpid(), b.tokenSeq.Add(1))
	expectedPath := portalRequestPath(names[0], token)

	sigCh := make(chan *dbus.Signal, 4)
	b.conn.Signal(sigCh)
	defer b.conn.RemoveSignal(sigCh)

	matchOpts := []dbus.MatchOption{
		dbus.WithMatchObjectPath(expectedPath),
		dbus.WithMatchInterface(portalIfaceRequest),
		dbus.WithMatchMember("Response"),
	}
	if err := b.conn.AddMatchSignalContext(ctx, matchOpts...); err != nil {
		return nil, err
	}
	defer func() {
		_ = b.conn.RemoveMatchSignalContext(context.Background(), matchOpts...)
	}()

	actualPath, err := callFn(token)
	if err != nil {
		return nil, err
	}
	if actualPath != "" && actualPath != expectedPath {
		altOpts := []dbus.MatchOption{
			dbus.WithMatchObjectPath(actualPath),
			dbus.WithMatchInterface(portalIfaceRequest),
			dbus.WithMatchMember("Response"),
		}
		if err := b.conn.AddMatchSignalContext(ctx, altOpts...); err != nil {
			return nil, err
		}
		defer func() {
			_ = b.conn.RemoveMatchSignalContext(context.Background(), altOpts...)
		}()
	}

	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case sig := <-sigCh:
			if sig == nil {
				continue
			}
			if sig.Path != expectedPath && (actualPath == "" || sig.Path != actualPath) {
				continue
			}
			if sig.Name != portalIfaceRequest+".Response" {
				continue
			}
			if len(sig.Body) < 2 {
				return nil, errors.New("cua/desktop: malformed portal Response signal")
			}
			code, ok := sig.Body[0].(uint32)
			if !ok {
				return nil, errors.New("cua/desktop: invalid portal response code type")
			}
			results, _ := sig.Body[1].(map[string]dbus.Variant)
			if code != 0 {
				return nil, fmt.Errorf("cua/desktop: portal request rejected or failed (code=%d)", code)
			}
			return results, nil
		}
	}
}

func notifyPortalKeysym(ctx context.Context, obj dbus.BusObject, sess dbus.ObjectPath, sym uint32, pressed bool) error {
	state := uint32(0)
	if pressed {
		state = 1
	}
	return obj.CallWithContext(
		ctx,
		portalIfaceRemote+".NotifyKeyboardKeysym",
		0,
		sess,
		map[string]dbus.Variant{},
		int32(sym),
		state,
	).Err
}

func linuxEvdevButton(button mouseButton) (int32, error) {
	switch button {
	case mouseLeft:
		return 0x110, nil
	case mouseRight:
		return 0x111, nil
	case mouseMiddle:
		return 0x112, nil
	default:
		return 0, fmt.Errorf("cua/desktop: unsupported mouse button %d", button)
	}
}

func sanitizePortalSender(sender string) string {
	s := strings.TrimPrefix(sender, ":")
	return strings.ReplaceAll(s, ".", "_")
}

func portalRequestPath(sender, token string) dbus.ObjectPath {
	return dbus.ObjectPath(fmt.Sprintf("/org/freedesktop/portal/desktop/request/%s/%s", sanitizePortalSender(sender), token))
}

func parseFileURI(rawURI string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(rawURI))
	if err != nil {
		return "", fmt.Errorf("cua/desktop: invalid portal file URI %q: %w", rawURI, err)
	}
	if u.Scheme != "file" {
		return "", fmt.Errorf("cua/desktop: unsupported screenshot URI scheme %q", u.Scheme)
	}
	if u.Host != "" && u.Host != "localhost" {
		return "", fmt.Errorf("cua/desktop: unexpected non-local file URI host %q", u.Host)
	}
	if u.Path == "" {
		return "", errors.New("cua/desktop: empty file URI path")
	}
	return u.Path, nil
}

func loadWaylandRestoreToken(stateDir string) string {
	if strings.TrimSpace(stateDir) == "" {
		return ""
	}
	data, err := os.ReadFile(filepath.Join(stateDir, restoreTokenFilename))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

func saveWaylandRestoreToken(stateDir, token string) error {
	if strings.TrimSpace(stateDir) == "" || strings.TrimSpace(token) == "" {
		return nil
	}
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(stateDir, restoreTokenFilename+".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.WriteString(strings.TrimSpace(token) + "\n"); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	dst := filepath.Join(stateDir, restoreTokenFilename)
	if err := os.Rename(tmpName, dst); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func variantObjectPath(v dbus.Variant) (dbus.ObjectPath, bool) {
	switch p := v.Value().(type) {
	case dbus.ObjectPath:
		return p, true
	case string:
		return dbus.ObjectPath(p), p != ""
	default:
		return "", false
	}
}

func toRGBA(src image.Image) *image.RGBA {
	if rgba, ok := src.(*image.RGBA); ok {
		return rgba
	}
	b := src.Bounds()
	dst := image.NewRGBA(image.Rect(0, 0, b.Dx(), b.Dy()))
	draw.Draw(dst, dst.Bounds(), src, b.Min, draw.Src)
	return dst
}
