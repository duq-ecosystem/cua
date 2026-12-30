//go:build linux

package desktop

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/duq-ecosystem/cua"
	"github.com/godbus/dbus/v5"
)

const (
	atspiRegistryDest = "org.a11y.atspi.Registry"
	atspiRootPath     = dbus.ObjectPath("/org/a11y/atspi/accessible/root")
	atspiNullPath     = dbus.ObjectPath("/org/a11y/atspi/null")

	atspiIfaceAccessible = "org.a11y.atspi.Accessible"
	atspiIfaceComponent  = "org.a11y.atspi.Component"
	atspiIfaceAction     = "org.a11y.atspi.Action"
	atspiIfaceText       = "org.a11y.atspi.Text"
	atspiIfaceValue      = "org.a11y.atspi.Value"

	atspiStateBitActive    uint = 1
	atspiStateBitChecked   uint = 4
	atspiStateBitEnabled   uint = 8
	atspiStateBitFocused   uint = 12
	atspiStateBitSelected  uint = 23
	atspiStateBitSensitive uint = 24
	atspiStateBitShowing   uint = 25
	atspiStateBitVisible   uint = 30

	maxATSPIDepth = 64
	maxATSPINodes = 2500

	atspiActivationWindow        = 2 * time.Second
	atspiActivationWarmupTimeout = 800 * time.Millisecond
	atspiActivationPollStep      = 100 * time.Millisecond
	atspiActivationQuietWindow   = 50 * time.Millisecond
)

type atspiObjRef struct {
	Name string
	Path dbus.ObjectPath
}

type atspiExtents struct {
	X int32
	Y int32
	W int32
	H int32
}

type atspiNodeInfo struct {
	IsRoot   bool
	Role     string
	Name     string
	Value    string
	NActions int
	States   []uint32
	Bounds   cua.Rect
}

type atspiClient struct {
	env func(string) (string, bool)
	now func() time.Time

	mu          sync.Mutex
	conn        *dbus.Conn
	activatedAt time.Time
}

func newATSPIClient(env func(string) (string, bool)) *atspiClient {
	return &atspiClient{
		env: env,
		now: time.Now,
	}
}

func (c *atspiClient) currentTime() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

func (c *atspiClient) recentlyActivated() bool {
	c.mu.Lock()
	at := c.activatedAt
	c.mu.Unlock()
	if at.IsZero() {
		return false
	}
	d := c.currentTime().Sub(at)
	return d >= 0 && d < atspiActivationWindow
}

func (c *atspiClient) Close() error {
	c.mu.Lock()
	conn := c.conn
	c.conn = nil
	c.mu.Unlock()
	if conn != nil {
		return conn.Close()
	}
	return nil
}

func (c *atspiClient) connection(ctx context.Context) (*dbus.Conn, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.conn != nil && c.conn.Connected() {
		return c.conn, nil
	}
	if c.conn != nil {
		_ = c.conn.Close()
		c.conn = nil
	}

	addr := ""
	if c.env != nil {
		if v, ok := c.env("AT_SPI_BUS_ADDRESS"); ok {
			addr = strings.TrimSpace(v)
		}
	}

	newlyActivated := false
	if addr == "" {
		sessionConn, err := connectSessionDBus(c.env)
		if err != nil {
			return nil, err
		}
		newlyActivated = enableA11yStatus(ctx, sessionConn)
		var resolved string
		callErr := sessionConn.Object("org.a11y.Bus", "/org/a11y/bus").
			CallWithContext(ctx, "org.a11y.Bus.GetAddress", 0).
			Store(&resolved)
		_ = sessionConn.Close()
		if callErr != nil {
			return nil, callErr
		}
		addr = strings.TrimSpace(resolved)
		if addr == "" {
			return nil, errors.New("cua/desktop: empty AT-SPI2 bus address")
		}
	} else if sessionConn, err := connectConfiguredSessionDBus(c.env); err == nil && sessionConn != nil {
		newlyActivated = enableA11yStatus(ctx, sessionConn)
		_ = sessionConn.Close()
	}

	conn, err := dbus.Connect(addr)
	if err != nil {
		return nil, err
	}
	c.conn = conn
	if newlyActivated {
		c.activatedAt = c.currentTime()
	}
	return conn, nil
}

// enableA11yStatus sets both IsEnabled and ScreenReaderEnabled to true on org.a11y.Status
// so Chromium, Chrome, and Electron enable full web-contents AT-SPI2 trees. It reports
// whether ScreenReaderEnabled transitioned from false to true.
func enableA11yStatus(ctx context.Context, sessionConn *dbus.Conn) bool {
	busObj := sessionConn.Object("org.a11y.Bus", "/org/a11y/bus")
	wasScreenReader := false
	var prev dbus.Variant
	if err := busObj.CallWithContext(ctx, "org.freedesktop.DBus.Properties.Get", 0, "org.a11y.Status", "ScreenReaderEnabled").Store(&prev); err == nil {
		wasScreenReader, _ = prev.Value().(bool)
	}
	_ = busObj.CallWithContext(ctx, "org.freedesktop.DBus.Properties.Set", 0, "org.a11y.Status", "IsEnabled", dbus.MakeVariant(true)).Err
	err := busObj.CallWithContext(ctx, "org.freedesktop.DBus.Properties.Set", 0, "org.a11y.Status", "ScreenReaderEnabled", dbus.MakeVariant(true)).Err
	return !wasScreenReader && err == nil
}

func connectConfiguredSessionDBus(env func(string) (string, bool)) (*dbus.Conn, error) {
	if env == nil {
		return nil, nil
	}
	if addr, ok := env("DBUS_SESSION_BUS_ADDRESS"); ok {
		trimmed := strings.TrimSpace(addr)
		if trimmed == "" {
			return nil, nil
		}
		return dbus.Connect(trimmed)
	}
	if runtimeDir, ok := env("XDG_RUNTIME_DIR"); ok && strings.TrimSpace(runtimeDir) != "" {
		busSock := filepath.Join(strings.TrimSpace(runtimeDir), "bus")
		if info, err := os.Stat(busSock); err == nil && info.Mode()&os.ModeSocket != 0 {
			return dbus.Connect("unix:path=" + busSock)
		}
	}
	return nil, nil
}

func connectSessionDBus(env func(string) (string, bool)) (*dbus.Conn, error) {
	if conn, err := connectConfiguredSessionDBus(env); conn != nil || err != nil {
		return conn, err
	}
	if env != nil {
		if addr, ok := env("DBUS_SESSION_BUS_ADDRESS"); ok && strings.TrimSpace(addr) == "" {
			return nil, errors.New("cua/desktop: empty DBUS_SESSION_BUS_ADDRESS")
		}
	}
	return dbus.ConnectSessionBus()
}

func (c *atspiClient) elements(ctx context.Context, windowID string, targetBounds *cua.Rect) ([]rawElement, error) {
	conn, err := c.connection(ctx)
	if err != nil {
		return nil, err
	}
	out, err := c.walkElements(ctx, conn, windowID, targetBounds)
	if err != nil {
		return nil, err
	}
	if len(out) <= 1 && c.recentlyActivated() {
		deadline := c.currentTime().Add(atspiActivationWarmupTimeout)
		for len(out) <= 1 && c.currentTime().Before(deadline) {
			remaining := min(atspiActivationPollStep, time.Until(deadline))
			if remaining <= 0 {
				break
			}
			if werr := c.waitActivationSettle(ctx, conn, remaining); werr != nil && ctx.Err() != nil {
				return nil, ctx.Err()
			}
			var walkErr error
			out, walkErr = c.walkElements(ctx, conn, windowID, targetBounds)
			if walkErr != nil {
				return nil, walkErr
			}
		}
	}
	return out, nil
}

func (c *atspiClient) walkElements(ctx context.Context, conn *dbus.Conn, windowID string, targetBounds *cua.Rect) ([]rawElement, error) {

	startRef := atspiObjRef{Name: atspiRegistryDest, Path: atspiRootPath}
	startIsRoot := true
	if busName, objPath, ok := parseATSPIWindowID(windowID); ok {
		startRef = atspiObjRef{Name: busName, Path: objPath}
		startIsRoot = false
	}

	type walkFrame struct {
		ref    atspiObjRef
		depth  int
		isRoot bool
	}

	stack := []walkFrame{{ref: startRef, depth: 0, isRoot: startIsRoot}}
	visited := make(map[string]struct{})
	var out []rawElement

	for len(stack) > 0 && len(visited) < maxATSPINodes {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		frame := stack[len(stack)-1]
		stack = stack[:len(stack)-1]

		if frame.ref.Name == "" || frame.ref.Path == "" || frame.ref.Path == atspiNullPath {
			continue
		}
		key := frame.ref.Name + "\x00" + string(frame.ref.Path)
		if _, seen := visited[key]; seen {
			continue
		}
		visited[key] = struct{}{}

		var elem rawElement
		var keep, traverse bool

		if frame.isRoot || (startIsRoot && frame.depth == 1) {
			keep, traverse = false, true
		} else {
			info, err := c.readNodeInfo(ctx, conn, frame.ref)
			if err != nil {
				continue
			}
			elem, keep, traverse = pruneATSPINode(info)
			if keep {
				if targetBounds == nil || rectsIntersect(elem.Bounds, *targetBounds) {
					busName := frame.ref.Name
					objPath := frame.ref.Path
					elem.Verify = func(vctx context.Context) (cua.Rect, bool) {
						return c.verifyNode(vctx, busName, objPath)
					}
					out = append(out, elem)
				}
			}
		}

		if !traverse || frame.depth >= maxATSPIDepth {
			continue
		}

		children, err := getATSPIChildren(ctx, conn, frame.ref)
		if err != nil {
			continue
		}
		for i := len(children) - 1; i >= 0; i-- {
			child := children[i]
			if child.Name == "" || child.Path == "" || child.Path == atspiNullPath {
				continue
			}
			stack = append(stack, walkFrame{
				ref:    child,
				depth:  frame.depth + 1,
				isRoot: false,
			})
		}
	}

	return out, nil
}

func (c *atspiClient) topLevelWindows(ctx context.Context) ([]Window, error) {
	conn, err := c.connection(ctx)
	if err != nil {
		return nil, err
	}

	apps, err := getATSPIChildren(ctx, conn, atspiObjRef{Name: atspiRegistryDest, Path: atspiRootPath})
	if err != nil {
		return nil, err
	}

	var wins []Window
	for _, app := range apps {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if app.Name == "" || app.Path == "" || app.Path == atspiNullPath {
			continue
		}
		appName := getATSPIStringProp(ctx, conn, app, atspiIfaceAccessible, "Name")

		children, err := getATSPIChildren(ctx, conn, app)
		if err != nil {
			continue
		}
		for _, child := range children {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if child.Name == "" || child.Path == "" || child.Path == atspiNullPath {
				continue
			}
			role := strings.ToLower(strings.TrimSpace(getATSPIRoleName(ctx, conn, child)))
			title := strings.TrimSpace(getATSPIStringProp(ctx, conn, child, atspiIfaceAccessible, "Name"))
			if !isATSPITopLevelWindowRole(role, title) {
				continue
			}
			states, err := getATSPIStates(ctx, conn, child)
			if err != nil || !hasATSPIState(states, atspiStateBitVisible) || !hasATSPIState(states, atspiStateBitShowing) {
				continue
			}
			bounds, err := getATSPIExtents(ctx, conn, child)
			if err != nil || bounds.W <= 0 || bounds.H <= 0 {
				continue
			}
			focused := hasATSPIState(states, atspiStateBitFocused) || hasATSPIState(states, atspiStateBitActive)
			wins = append(wins, Window{
				ID:      formatATSPIWindowID(child.Name, child.Path),
				Title:   title,
				App:     strings.TrimSpace(appName),
				Focused: focused,
				Bounds:  bounds,
			})
		}
	}

	return wins, nil
}

func (c *atspiClient) focusWindow(ctx context.Context, id string) error {
	conn, err := c.connection(ctx)
	if err != nil {
		return err
	}

	busName, objPath, ok := parseATSPIWindowID(id)
	if !ok {
		wins, werr := c.topLevelWindows(ctx)
		if werr != nil {
			return werr
		}
		for _, w := range wins {
			if w.ID == id || (id != "" && strings.EqualFold(w.Title, id)) {
				busName, objPath, ok = parseATSPIWindowID(w.ID)
				break
			}
		}
		if !ok {
			return fmt.Errorf("cua/desktop: AT-SPI2 window %q not found", id)
		}
	}

	var grabbed bool
	if err := conn.Object(busName, objPath).
		CallWithContext(ctx, atspiIfaceComponent+".GrabFocus", 0).
		Store(&grabbed); err != nil {
		return err
	}
	if !grabbed {
		return fmt.Errorf("cua/desktop: AT-SPI2 GrabFocus refused for window %q", id)
	}
	return nil
}

func (c *atspiClient) waitActivation(ctx context.Context) error {
	conn, err := c.connection(ctx)
	if err != nil {
		return err
	}
	return c.waitActivationSettle(ctx, conn, atspiActivationWarmupTimeout)
}

func (c *atspiClient) waitActivationSettle(ctx context.Context, conn *dbus.Conn, timeout time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if timeout <= 0 {
		return nil
	}

	sigCh := make(chan *dbus.Signal, 32)
	conn.Signal(sigCh)
	defer conn.RemoveSignal(sigCh)

	for _, iface := range []string{"org.a11y.atspi.Event.Object", "org.a11y.atspi.Event.Window"} {
		matchOpts := []dbus.MatchOption{dbus.WithMatchInterface(iface)}
		if err := conn.AddMatchSignalContext(ctx, matchOpts...); err != nil {
			return err
		}
		defer func(opts []dbus.MatchOption) {
			_ = conn.RemoveMatchSignalContext(context.Background(), opts...)
		}(matchOpts)
	}

	quiet := min(atspiActivationQuietWindow, max(time.Millisecond, timeout/4))
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()

	var quietCh <-chan time.Time
	var quietTimer *time.Timer
	defer func() {
		if quietTimer != nil {
			quietTimer.Stop()
		}
	}()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline.C:
			return nil
		case <-quietCh:
			return nil
		case sig, ok := <-sigCh:
			if !ok {
				return errors.New("cua/desktop: AT-SPI2 D-Bus connection closed")
			}
			if sig == nil || !strings.HasPrefix(sig.Name, "org.a11y.atspi.Event.") {
				continue
			}
			if quietTimer == nil {
				quietTimer = time.NewTimer(quiet)
				quietCh = quietTimer.C
			} else {
				if !quietTimer.Stop() {
					select {
					case <-quietTimer.C:
					default:
					}
				}
				quietTimer.Reset(quiet)
			}
		}
	}
}

func (c *atspiClient) waitSettle(ctx context.Context, timeout time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if timeout <= 0 {
		return nil
	}

	conn, err := c.connection(ctx)
	if err != nil {
		return err
	}

	sigCh := make(chan *dbus.Signal, 32)
	conn.Signal(sigCh)
	defer conn.RemoveSignal(sigCh)

	for _, iface := range []string{"org.a11y.atspi.Event.Object", "org.a11y.atspi.Event.Window"} {
		matchOpts := []dbus.MatchOption{dbus.WithMatchInterface(iface)}
		if err := conn.AddMatchSignalContext(ctx, matchOpts...); err != nil {
			return err
		}
		defer func(opts []dbus.MatchOption) {
			_ = conn.RemoveMatchSignalContext(context.Background(), opts...)
		}(matchOpts)
	}

	quiet := min(100*time.Millisecond, max(time.Millisecond, timeout/4))
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	quietTimer := time.NewTimer(quiet)
	defer quietTimer.Stop()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline.C:
			return nil
		case <-quietTimer.C:
			return nil
		case sig, ok := <-sigCh:
			if !ok {
				return errors.New("cua/desktop: AT-SPI2 D-Bus connection closed")
			}
			if sig == nil || !strings.HasPrefix(sig.Name, "org.a11y.atspi.Event.") {
				continue
			}
			if !quietTimer.Stop() {
				select {
				case <-quietTimer.C:
				default:
				}
			}
			quietTimer.Reset(quiet)
		}
	}
}

func (c *atspiClient) verifyNode(ctx context.Context, busName string, objPath dbus.ObjectPath) (cua.Rect, bool) {
	conn, err := c.connection(ctx)
	if err != nil {
		return cua.Rect{}, false
	}
	ref := atspiObjRef{Name: busName, Path: objPath}
	states, err := getATSPIStates(ctx, conn, ref)
	if err != nil {
		return cua.Rect{}, false
	}
	if !hasATSPIState(states, atspiStateBitVisible) || !hasATSPIState(states, atspiStateBitShowing) {
		return cua.Rect{}, false
	}
	bounds, err := getATSPIExtents(ctx, conn, ref)
	if err != nil || bounds.W <= 0 || bounds.H <= 0 {
		return cua.Rect{}, false
	}
	return bounds, true
}

func (c *atspiClient) readNodeInfo(ctx context.Context, conn *dbus.Conn, ref atspiObjRef) (atspiNodeInfo, error) {
	states, err := getATSPIStates(ctx, conn, ref)
	if err != nil {
		return atspiNodeInfo{}, err
	}
	info := atspiNodeInfo{
		States: states,
	}
	// Avoid further D-Bus queries on invisible subtrees.
	if !hasATSPIState(states, atspiStateBitVisible) || !hasATSPIState(states, atspiStateBitShowing) {
		return info, nil
	}

	info.Role = getATSPIRoleName(ctx, conn, ref)
	info.Name = getATSPIStringProp(ctx, conn, ref, atspiIfaceAccessible, "Name")
	// Unnamed layout containers are pruned during traversal; skip Component/Value queries on them.
	if isATSPIContainerRole(info.Role) && strings.TrimSpace(info.Name) == "" {
		return info, nil
	}
	ifaces := getATSPIInterfaces(ctx, conn, ref)
	if atspiSupportsInterface(ifaces, atspiIfaceComponent) {
		if bounds, err := getATSPIExtents(ctx, conn, ref); err == nil {
			info.Bounds = bounds
		}
	}
	info.Value = getATSPIValue(ctx, conn, ref, info.Role, ifaces)
	return info, nil
}

func atspiSupportsInterface(ifaces []string, want string) bool {
	return len(ifaces) == 0 || slices.Contains(ifaces, want)
}

func getATSPIInterfaces(ctx context.Context, conn *dbus.Conn, ref atspiObjRef) []string {
	var ifaces []string
	if err := conn.Object(ref.Name, ref.Path).
		CallWithContext(ctx, atspiIfaceAccessible+".GetInterfaces", 0).
		Store(&ifaces); err != nil {
		return nil
	}
	return ifaces
}

func getATSPIChildren(ctx context.Context, conn *dbus.Conn, ref atspiObjRef) ([]atspiObjRef, error) {
	obj := conn.Object(ref.Name, ref.Path)
	var children []atspiObjRef
	if err := obj.CallWithContext(ctx, atspiIfaceAccessible+".GetChildren", 0).Store(&children); err == nil {
		valid := children[:0]
		for _, ch := range children {
			if ch.Name != "" && ch.Path != "" && ch.Path != atspiNullPath {
				valid = append(valid, ch)
			}
		}
		if len(valid) > 0 || len(children) == 0 {
			return valid, nil
		}
	}

	var countVar dbus.Variant
	if err := obj.CallWithContext(ctx, "org.freedesktop.DBus.Properties.Get", 0, atspiIfaceAccessible, "ChildCount").Store(&countVar); err != nil {
		return nil, err
	}
	count, ok := variantToInt32(countVar)
	if !ok || count <= 0 {
		return nil, nil
	}

	out := make([]atspiObjRef, 0, min(int(count), maxATSPINodes))
	for i := range count {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var child atspiObjRef
		if err := obj.CallWithContext(ctx, atspiIfaceAccessible+".GetChildAtIndex", 0, i).Store(&child); err != nil {
			continue
		}
		out = append(out, child)
	}
	return out, nil
}

func getATSPIStates(ctx context.Context, conn *dbus.Conn, ref atspiObjRef) ([]uint32, error) {
	var states []uint32
	if err := conn.Object(ref.Name, ref.Path).
		CallWithContext(ctx, atspiIfaceAccessible+".GetState", 0).
		Store(&states); err != nil {
		return nil, err
	}
	return states, nil
}

func getATSPIRoleName(ctx context.Context, conn *dbus.Conn, ref atspiObjRef) string {
	var role string
	if err := conn.Object(ref.Name, ref.Path).
		CallWithContext(ctx, atspiIfaceAccessible+".GetRoleName", 0).
		Store(&role); err != nil {
		return ""
	}
	return role
}

func getATSPIExtents(ctx context.Context, conn *dbus.Conn, ref atspiObjRef) (cua.Rect, error) {
	call := conn.Object(ref.Name, ref.Path).
		CallWithContext(ctx, atspiIfaceComponent+".GetExtents", 0, uint32(0))
	if call.Err != nil {
		return cua.Rect{}, call.Err
	}
	if len(call.Body) == 4 {
		var x, y, w, h int32
		if err := call.Store(&x, &y, &w, &h); err != nil {
			return cua.Rect{}, err
		}
		return cua.Rect{X: int(x), Y: int(y), W: int(w), H: int(h)}, nil
	}
	var ext atspiExtents
	if err := call.Store(&ext); err != nil {
		return cua.Rect{}, err
	}
	return cua.Rect{X: int(ext.X), Y: int(ext.Y), W: int(ext.W), H: int(ext.H)}, nil
}

func getATSPIStringProp(ctx context.Context, conn *dbus.Conn, ref atspiObjRef, iface, prop string) string {
	var v dbus.Variant
	if err := conn.Object(ref.Name, ref.Path).
		CallWithContext(ctx, "org.freedesktop.DBus.Properties.Get", 0, iface, prop).
		Store(&v); err != nil {
		return ""
	}
	s, _ := v.Value().(string)
	return s
}

func getATSPIValue(ctx context.Context, conn *dbus.Conn, ref atspiObjRef, rawRole string, ifaces []string) string {
	role := strings.ToLower(strings.TrimSpace(rawRole))
	if isATSPITextRole(role) && atspiSupportsInterface(ifaces, atspiIfaceText) {
		var text string
		if err := conn.Object(ref.Name, ref.Path).
			CallWithContext(ctx, atspiIfaceText+".GetText", 0, int32(0), int32(512)).
			Store(&text); err == nil && text != "" {
			return text
		}
	}
	if isATSPIValueRole(role) && atspiSupportsInterface(ifaces, atspiIfaceValue) {
		var v dbus.Variant
		if err := conn.Object(ref.Name, ref.Path).
			CallWithContext(ctx, "org.freedesktop.DBus.Properties.Get", 0, atspiIfaceValue, "CurrentValue").
			Store(&v); err == nil {
			if f, ok := variantToFloat64(v); ok {
				return strconv.FormatFloat(f, 'f', -1, 64)
			}
		}
	}
	return ""
}

func pruneATSPINode(n atspiNodeInfo) (elem rawElement, keep bool, traverseChildren bool) {
	keep, traverseChildren = shouldKeepATSPINode(n)
	if !keep {
		return rawElement{}, false, traverseChildren
	}
	return rawElement{
		Role:   normalizeATSPIRole(n.Role),
		Name:   strings.TrimSpace(n.Name),
		Value:  n.Value,
		States: decodeATSPIStates(n.States),
		Bounds: n.Bounds,
	}, true, traverseChildren
}

func shouldKeepATSPINode(n atspiNodeInfo) (keep bool, traverseChildren bool) {
	if n.IsRoot {
		return false, true
	}
	if !hasATSPIState(n.States, atspiStateBitVisible) || !hasATSPIState(n.States, atspiStateBitShowing) {
		return false, false
	}
	name := strings.TrimSpace(n.Name)
	if isATSPIContainerRole(n.Role) && name == "" && strings.TrimSpace(n.Value) == "" {
		return false, true
	}
	if n.Bounds.W <= 0 || n.Bounds.H <= 0 {
		return false, true
	}
	return true, true
}

func hasATSPIState(words []uint32, bit uint) bool {
	wordIdx := int(bit / 32)
	if wordIdx >= len(words) {
		return false
	}
	return words[wordIdx]&(1<<(bit%32)) != 0
}

func decodeATSPIStates(words []uint32) []string {
	var states []string
	if hasATSPIState(words, atspiStateBitFocused) {
		states = append(states, "focused")
	}
	if hasATSPIState(words, atspiStateBitChecked) {
		states = append(states, "checked")
	}
	if hasATSPIState(words, atspiStateBitSelected) {
		states = append(states, "selected")
	}
	if !hasATSPIState(words, atspiStateBitEnabled) {
		states = append(states, "disabled")
	}
	return states
}

func isATSPIContainerRole(rawRole string) bool {
	switch strings.ToLower(strings.TrimSpace(rawRole)) {
	case "panel",
		"filler",
		"frame",
		"window",
		"application",
		"scroll pane",
		"viewport",
		"split pane",
		"layered pane",
		"grouping",
		"section",
		"unknown",
		"redundant object":
		return true
	default:
		return false
	}
}

func isATSPITopLevelWindowRole(role, title string) bool {
	switch role {
	case "frame", "window", "dialog", "alert":
		return true
	case "filler":
		// Qt5/Qt6 exposes QMainWindow/QWidget top-level windows under application as titled filler nodes.
		return title != ""
	default:
		return false
	}
}

func isATSPITextRole(role string) bool {
	switch role {
	case "text", "entry", "password text", "spin button", "combo box", "autocomplete", "terminal", "document web", "document frame":
		return true
	default:
		return false
	}
}

func isATSPIValueRole(role string) bool {
	switch role {
	case "slider", "spin button", "progress bar", "scroll bar", "dial", "level bar":
		return true
	default:
		return false
	}
}

func normalizeATSPIRole(rawRole string) string {
	role := strings.ToLower(strings.TrimSpace(rawRole))
	switch role {
	case "push button":
		return "button"
	case "toggle button":
		return "toggle button"
	case "check box":
		return "checkbox"
	case "radio button":
		return "radio"
	case "text", "entry", "password text":
		return "textbox"
	case "combo box":
		return "combobox"
	case "menu item":
		return "menuitem"
	case "check menu item":
		return "menuitemcheckbox"
	case "radio menu item":
		return "menuitemradio"
	case "page tab":
		return "tab"
	case "page tab list":
		return "tablist"
	case "list item":
		return "listitem"
	case "tree item":
		return "treeitem"
	case "table cell":
		return "cell"
	case "":
		return "unknown"
	default:
		return role
	}
}

func formatATSPIWindowID(busName string, objPath dbus.ObjectPath) string {
	return "atspi:" + busName + ":" + string(objPath)
}

func parseATSPIWindowID(id string) (busName string, objPath dbus.ObjectPath, ok bool) {
	if !strings.HasPrefix(id, "atspi:") {
		return "", "", false
	}
	rest := strings.TrimPrefix(id, "atspi:")
	idx := strings.Index(rest, ":/")
	if idx <= 0 || idx+1 >= len(rest) {
		return "", "", false
	}
	busName = rest[:idx]
	pathStr := rest[idx+1:]
	return busName, dbus.ObjectPath(pathStr), true
}

func variantToInt32(v dbus.Variant) (int32, bool) {
	switch n := v.Value().(type) {
	case int32:
		return n, true
	case uint32:
		return int32(n), true
	case int16:
		return int32(n), true
	case uint16:
		return int32(n), true
	case int64:
		return int32(n), true
	default:
		return 0, false
	}
}

func variantToFloat64(v dbus.Variant) (float64, bool) {
	switch n := v.Value().(type) {
	case float64:
		return n, true
	case float32:
		return float64(n), true
	case int32:
		return float64(n), true
	case int64:
		return float64(n), true
	default:
		return 0, false
	}
}
