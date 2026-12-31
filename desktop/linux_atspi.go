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
	"sync/atomic"
	"time"

	"github.com/duq-ecosystem/cua"
	"github.com/godbus/dbus/v5"
)

const (
	atspiRegistryDest = "org.a11y.atspi.Registry"
	atspiRootPath     = dbus.ObjectPath("/org/a11y/atspi/accessible/root")
	atspiNullPath     = dbus.ObjectPath("/org/a11y/atspi/null")

	atspiIfaceAccessible  = "org.a11y.atspi.Accessible"
	atspiIfaceApplication = "org.a11y.atspi.Application"
	atspiIfaceComponent   = "org.a11y.atspi.Component"
	atspiIfaceAction      = "org.a11y.atspi.Action"
	atspiIfaceText        = "org.a11y.atspi.Text"
	atspiIfaceValue       = "org.a11y.atspi.Value"

	atspiCoordScreen uint32 = 0
	atspiCoordWindow uint32 = 1

	atspiStateBitActive    uint = 1
	atspiStateBitChecked   uint = 4
	atspiStateBitEnabled   uint = 8
	atspiStateBitFocused   uint = 12
	atspiStateBitSelected  uint = 23
	atspiStateBitSensitive uint = 24
	atspiStateBitShowing   uint = 25
	atspiStateBitVisible   uint = 30

	maxATSPIDepth        = 64
	maxATSPINodes        = 2500
	atspiWalkConcurrency = 16
	atspiAppConcurrency  = 8

	atspiActivationWindow        = 2 * time.Second
	atspiActivationWarmupTimeout = 800 * time.Millisecond
	atspiWebContentsWarmup       = 2500 * time.Millisecond
	atspiActivationPollStep      = 100 * time.Millisecond
	atspiActivationQuietWindow   = 50 * time.Millisecond
	maxProbedRootViewFrames      = 256

	atspiPeerCallTimeout = 1200 * time.Millisecond
	atspiDeadPeerTTL     = 5 * time.Second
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

type atspiCoordTransform struct {
	coordType uint32
	offsetX   int
	offsetY   int
}

func (t atspiCoordTransform) apply(r cua.Rect) cua.Rect {
	if r.W <= 0 || r.H <= 0 {
		return r
	}
	return cua.Rect{
		X: r.X + t.offsetX,
		Y: r.Y + t.offsetY,
		W: r.W,
		H: r.H,
	}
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
	env               func(string) (string, bool)
	now               func() time.Time
	callTimeout       time.Duration
	deadPeerTTL       time.Duration
	webContentsWarmup time.Duration

	mu          sync.Mutex
	conn        *dbus.Conn
	activatedAt time.Time

	deadMu    sync.Mutex
	deadPeers map[string]time.Time
	aliveAt   map[string]time.Time

	probedMu     sync.Mutex
	probedFrames map[string]struct{}
}

func newATSPIClient(env func(string) (string, bool)) *atspiClient {
	return &atspiClient{
		env: env,
		now: time.Now,
	}
}

func (c *atspiClient) effectiveWebContentsWarmup() time.Duration {
	if c.webContentsWarmup > 0 {
		return c.webContentsWarmup
	}
	return atspiWebContentsWarmup
}

func (c *atspiClient) markFrameProbed(ref atspiObjRef) bool {
	if ref.Name == "" || ref.Path == "" || ref.Path == atspiNullPath {
		return false
	}
	key := ref.Name + "\x00" + string(ref.Path)
	c.probedMu.Lock()
	defer c.probedMu.Unlock()
	if _, seen := c.probedFrames[key]; seen {
		return false
	}
	if len(c.probedFrames) >= maxProbedRootViewFrames {
		clear(c.probedFrames)
	}
	if c.probedFrames == nil {
		c.probedFrames = make(map[string]struct{}, 16)
	}
	c.probedFrames[key] = struct{}{}
	return true
}

func (c *atspiClient) effectiveCallTimeout() time.Duration {
	if c.callTimeout > 0 {
		return c.callTimeout
	}
	return atspiPeerCallTimeout
}

func (c *atspiClient) effectiveDeadPeerTTL() time.Duration {
	if c.deadPeerTTL > 0 {
		return c.deadPeerTTL
	}
	return atspiDeadPeerTTL
}

func (c *atspiClient) peerContext(parent context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(parent, c.effectiveCallTimeout())
}

func isUniquePeerBus(busName string) bool {
	return strings.HasPrefix(busName, ":")
}

func (c *atspiClient) isPeerDead(busName string) bool {
	if !isUniquePeerBus(busName) {
		return false
	}
	now := c.currentTime()
	c.deadMu.Lock()
	defer c.deadMu.Unlock()
	if len(c.deadPeers) == 0 {
		return false
	}
	until, ok := c.deadPeers[busName]
	if !ok {
		return false
	}
	if !now.Before(until) {
		delete(c.deadPeers, busName)
		return false
	}
	return true
}

func (c *atspiClient) notePeerAlive(busName string) {
	if !isUniquePeerBus(busName) {
		return
	}
	now := c.currentTime()
	c.deadMu.Lock()
	if c.aliveAt == nil {
		c.aliveAt = make(map[string]time.Time, 16)
	}
	c.aliveAt[busName] = now
	delete(c.deadPeers, busName)
	c.deadMu.Unlock()
}

func (c *atspiClient) markPeerDeadIfTimedOut(parent context.Context, busName string, err error) {
	if !isUniquePeerBus(busName) || err == nil || parent.Err() != nil {
		return
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		return
	}
	now := c.currentTime()
	timeout := c.effectiveCallTimeout()
	until := now.Add(c.effectiveDeadPeerTTL())
	c.deadMu.Lock()
	if last, ok := c.aliveAt[busName]; ok && now.Sub(last) < timeout {
		c.deadMu.Unlock()
		return
	}
	if c.deadPeers == nil {
		c.deadPeers = make(map[string]time.Time, 4)
	}
	c.deadPeers[busName] = until
	c.deadMu.Unlock()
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
		newlyActivated = enableA11yStatus(ctx, sessionConn, c.env)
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
		newlyActivated = enableA11yStatus(ctx, sessionConn, c.env)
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

func isGNOMESession(env func(string) (string, bool)) bool {
	if env == nil {
		return false
	}
	for _, key := range []string{"XDG_CURRENT_DESKTOP", "XDG_SESSION_DESKTOP", "DESKTOP_SESSION"} {
		if v, ok := env(key); ok && strings.Contains(strings.ToLower(v), "gnome") {
			return true
		}
	}
	if v, ok := env("GNOME_DESKTOP_SESSION_ID"); ok && strings.TrimSpace(v) != "" {
		return true
	}
	return false
}

// enableA11yStatus enables IsEnabled on org.a11y.Status, propagates ACCESSIBILITY_ENABLED=1 to the
// session D-Bus and systemd user manager so newly launched Chromium/Electron apps expose AT-SPI2
// trees without starting GNOME Orca, and sets ScreenReaderEnabled on non-GNOME sessions (where
// at-spi-bus-launcher does not alias ScreenReaderEnabled to GNOME's Orca autostart key).
func enableA11yStatus(ctx context.Context, sessionConn *dbus.Conn, env func(string) (string, bool)) bool {
	propagateSessionAccessibilityEnv(ctx, sessionConn)
	busObj := sessionConn.Object("org.a11y.Bus", "/org/a11y/bus")
	wasEnabled := false
	var prevEn dbus.Variant
	if err := busObj.CallWithContext(ctx, "org.freedesktop.DBus.Properties.Get", 0, "org.a11y.Status", "IsEnabled").Store(&prevEn); err == nil {
		wasEnabled, _ = prevEn.Value().(bool)
	}
	enErr := busObj.CallWithContext(ctx, "org.freedesktop.DBus.Properties.Set", 0, "org.a11y.Status", "IsEnabled", dbus.MakeVariant(true)).Err
	if isGNOMESession(env) {
		return !wasEnabled && enErr == nil
	}
	wasScreenReader := false
	var prevSR dbus.Variant
	if err := busObj.CallWithContext(ctx, "org.freedesktop.DBus.Properties.Get", 0, "org.a11y.Status", "ScreenReaderEnabled").Store(&prevSR); err == nil {
		wasScreenReader, _ = prevSR.Value().(bool)
	}
	srErr := busObj.CallWithContext(ctx, "org.freedesktop.DBus.Properties.Set", 0, "org.a11y.Status", "ScreenReaderEnabled", dbus.MakeVariant(true)).Err
	return (!wasEnabled && enErr == nil) || (!wasScreenReader && srErr == nil)
}

func propagateSessionAccessibilityEnv(parent context.Context, sessionConn *dbus.Conn) {
	if sessionConn == nil {
		return
	}
	callCtx, cancel := context.WithTimeout(parent, 300*time.Millisecond)
	defer cancel()
	_ = sessionConn.Object("org.freedesktop.DBus", "/org/freedesktop/DBus").
		CallWithContext(callCtx, "org.freedesktop.DBus.UpdateActivationEnvironment", 0, map[string]string{
			"ACCESSIBILITY_ENABLED": "1",
		}).Err
	_ = sessionConn.Object("org.freedesktop.systemd1", "/org/freedesktop/systemd1").
		CallWithContext(callCtx, "org.freedesktop.systemd1.Manager.SetEnvironment", 0, []string{
			"ACCESSIBILITY_ENABLED=1",
		}).Err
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
	return c.elementsWithTransform(ctx, windowID, targetBounds, atspiCoordTransform{})
}

func (c *atspiClient) elementsWithTransform(
	ctx context.Context,
	windowID string,
	targetBounds *cua.Rect,
	transform atspiCoordTransform,
) ([]rawElement, error) {
	conn, err := c.connection(ctx)
	if err != nil {
		return nil, err
	}
	out, dormantFrames, err := c.walkElements(ctx, conn, windowID, targetBounds, transform)
	if err != nil {
		return nil, err
	}
	if woken := c.wakeChromiumRootViews(ctx, conn, dormantFrames); len(woken) > 0 {
		deadline := c.currentTime().Add(c.effectiveWebContentsWarmup())
		for hasAnyFrameRef(dormantFrames, woken) && c.currentTime().Before(deadline) {
			remaining := min(atspiActivationPollStep, deadline.Sub(c.currentTime()))
			if remaining <= 0 {
				break
			}
			if werr := c.waitActivationSettle(ctx, conn, remaining); werr != nil && ctx.Err() != nil {
				return nil, ctx.Err()
			}
			var walkErr error
			out, dormantFrames, walkErr = c.walkElements(ctx, conn, windowID, targetBounds, transform)
			if walkErr != nil {
				return nil, walkErr
			}
		}
		return out, nil
	}
	if len(out) <= 1 && c.recentlyActivated() {
		deadline := c.currentTime().Add(atspiActivationWarmupTimeout)
		for len(out) <= 1 && c.currentTime().Before(deadline) {
			remaining := min(atspiActivationPollStep, deadline.Sub(c.currentTime()))
			if remaining <= 0 {
				break
			}
			if werr := c.waitActivationSettle(ctx, conn, remaining); werr != nil && ctx.Err() != nil {
				return nil, ctx.Err()
			}
			var walkErr error
			out, _, walkErr = c.walkElements(ctx, conn, windowID, targetBounds, transform)
			if walkErr != nil {
				return nil, walkErr
			}
		}
	}
	return out, nil
}

// wakeChromiumRootViews probes top-level frame nodes that do not yet expose a web document child
// via org.a11y.atspi.Accessible.GetAttributes. In Chromium and Electron AuraLinux (when
// ScreenReaderEnabled is false on GNOME to avoid autostarting Orca), GetAttributes on a RootView
// or BrowserRootView frame triggers AXPlatform::OnPropertiesUsedInWebContent, activating
// AXMode::kWebContents on demand without CLI flags or window focus theft.
func (c *atspiClient) wakeChromiumRootViews(ctx context.Context, conn *dbus.Conn, candidates []atspiObjRef) []atspiObjRef {
	if len(candidates) == 0 {
		return nil
	}
	var woken []atspiObjRef
	for _, ref := range candidates {
		if ctx.Err() != nil || c.isPeerDead(ref.Name) || !c.markFrameProbed(ref) {
			continue
		}
		pCtx, cancel := c.peerContext(ctx)
		var attrs map[string]string
		err := conn.Object(ref.Name, ref.Path).
			CallWithContext(pCtx, atspiIfaceAccessible+".GetAttributes", 0).
			Store(&attrs)
		cancel()
		if err != nil {
			c.markPeerDeadIfTimedOut(ctx, ref.Name, err)
			continue
		}
		c.notePeerAlive(ref.Name)
		if strings.Contains(attrs["class"], "RootView") {
			woken = append(woken, ref)
		}
	}
	return woken
}

func hasAnyFrameRef(candidates, targets []atspiObjRef) bool {
	for _, t := range targets {
		if slices.Contains(candidates, t) {
			return true
		}
	}
	return false
}

type atspiWalkFrame struct {
	ref      atspiObjRef
	depth    int
	skipNode bool
}

type atspiPendingBurst2 struct {
	ref      atspiObjRef
	role     string
	name     string
	states   []uint32
	extCall  *dbus.Call
	textCall *dbus.Call
	valCall  *dbus.Call
	cancel   context.CancelFunc
}

type atspiWalkResult struct {
	role     string
	pending  *atspiPendingBurst2
	children []atspiObjRef
}

type atspiNodeFuture struct {
	ref      atspiObjRef
	key      string
	role     string
	pending  *atspiPendingBurst2
	children []*atspiNodeFuture
}

type atspiQueueItem struct {
	fut      *atspiNodeFuture
	depth    int
	skipNode bool
}

func (c *atspiClient) walkElements(
	ctx context.Context,
	conn *dbus.Conn,
	windowID string,
	targetBounds *cua.Rect,
	transform atspiCoordTransform,
) ([]rawElement, []atspiObjRef, error) {
	startRef := atspiObjRef{Name: atspiRegistryDest, Path: atspiRootPath}
	startIsRoot := true
	if busName, objPath, ok := parseATSPIWindowID(windowID); ok {
		startRef = atspiObjRef{Name: busName, Path: objPath}
		startIsRoot = false
	}
	if startRef.Name == "" || startRef.Path == "" || startRef.Path == atspiNullPath {
		return nil, nil, nil
	}

	var (
		qMu    sync.Mutex
		qCond  = sync.NewCond(&qMu)
		queue  = make([]atspiQueueItem, 0, 128)
		qHead  int
		active int
		memo   = make(map[string]*atspiNodeFuture, 128)
	)

	stopWake := context.AfterFunc(ctx, func() {
		qMu.Lock()
		qCond.Broadcast()
		qMu.Unlock()
	})
	defer stopWake()

	schedule := func(ref atspiObjRef, depth int, skipNode bool) *atspiNodeFuture {
		if ref.Name == "" || ref.Path == "" || ref.Path == atspiNullPath || c.isPeerDead(ref.Name) {
			return nil
		}
		key := ref.Name + "\x00" + string(ref.Path)
		qMu.Lock()
		if existing, ok := memo[key]; ok {
			qMu.Unlock()
			return existing
		}
		if len(memo) >= maxATSPINodes*2 {
			qMu.Unlock()
			return nil
		}
		fut := &atspiNodeFuture{
			ref: ref,
			key: key,
		}
		memo[key] = fut
		queue = append(queue, atspiQueueItem{
			fut:      fut,
			depth:    depth,
			skipNode: skipNode,
		})
		qCond.Signal()
		qMu.Unlock()
		return fut
	}

	rootFut := schedule(startRef, 0, startIsRoot)
	if rootFut == nil {
		return nil, nil, nil
	}

	var wg sync.WaitGroup
	wg.Add(atspiWalkConcurrency)
	for range atspiWalkConcurrency {
		go func() {
			defer wg.Done()
			for {
				qMu.Lock()
				for qHead >= len(queue) && active > 0 && ctx.Err() == nil {
					qCond.Wait()
				}
				if qHead >= len(queue) || ctx.Err() != nil {
					qMu.Unlock()
					return
				}
				item := queue[qHead]
				queue[qHead] = atspiQueueItem{}
				qHead++
				if qHead > 64 && qHead*2 >= len(queue) {
					copy(queue, queue[qHead:])
					queue = queue[:len(queue)-qHead]
					qHead = 0
				}
				active++
				qMu.Unlock()

				res := c.inspectWalkFrame(ctx, conn, atspiWalkFrame{
					ref:      item.fut.ref,
					depth:    item.depth,
					skipNode: item.skipNode,
				}, transform)

				item.fut.role = res.role
				item.fut.pending = res.pending
				if item.depth < maxATSPIDepth && len(res.children) > 0 && ctx.Err() == nil {
					childDepth := item.depth + 1
					childSkip := startIsRoot && childDepth == 1
					childFuts := make([]*atspiNodeFuture, 0, len(res.children))
					for _, ch := range res.children {
						if cf := schedule(ch, childDepth, childSkip); cf != nil {
							childFuts = append(childFuts, cf)
						}
					}
					item.fut.children = childFuts
				}

				qMu.Lock()
				active--
				if (qHead >= len(queue) && active == 0) || ctx.Err() != nil {
					qCond.Broadcast()
				}
				qMu.Unlock()
			}
		}()
	}
	wg.Wait()

	defer func() {
		for _, fut := range memo {
			if fut.pending != nil && fut.pending.cancel != nil {
				fut.pending.cancel()
			}
		}
	}()

	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}

	// Deterministic BFS assembly over the fetched node futures.
	type frameDocState struct {
		ref       atspiObjRef
		hasWebDoc bool
	}
	type bfsEntry struct {
		fut      *atspiNodeFuture
		depth    int
		frameIdx int
	}
	var frames []frameDocState
	visited := make(map[string]struct{}, min(len(memo), maxATSPINodes))
	visited[rootFut.key] = struct{}{}
	bfs := make([]bfsEntry, 0, min(len(memo), maxATSPINodes))
	bfs = append(bfs, bfsEntry{fut: rootFut, depth: 0, frameIdx: -1})

	var out []rawElement
	for head := 0; head < len(bfs); head++ {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		cur := bfs[head]
		frameIdx := cur.frameIdx
		lowerFutRole := strings.ToLower(strings.TrimSpace(cur.fut.role))
		if frameIdx < 0 && lowerFutRole == "frame" {
			frames = append(frames, frameDocState{ref: cur.fut.ref})
			frameIdx = len(frames) - 1
		} else if frameIdx >= 0 && strings.HasPrefix(lowerFutRole, "document ") {
			frames[frameIdx].hasWebDoc = true
		}
		if p := cur.fut.pending; p != nil {
			var bounds cua.Rect
			if rawExt, err := storeATSPIExtents(p.extCall); err == nil {
				c.notePeerAlive(p.ref.Name)
				bounds = transform.apply(rawExt)
			}

			var val string
			if p.textCall != nil {
				if t := storeCallString(p.textCall); t != "" {
					val = t
				}
			}
			if val == "" && p.valCall != nil {
				<-p.valCall.Done
				if p.valCall.Err == nil {
					var v dbus.Variant
					if p.valCall.Store(&v) == nil {
						if f, ok := variantToFloat64(v); ok {
							val = strconv.FormatFloat(f, 'f', -1, 64)
						}
					}
				}
			}
			if p.cancel != nil {
				p.cancel()
				p.cancel = nil
			}

			elem, keep, _ := pruneATSPINode(atspiNodeInfo{
				Role:   p.role,
				Name:   p.name,
				Value:  val,
				States: p.states,
				Bounds: bounds,
			})
			if keep && (targetBounds == nil || rectsIntersect(elem.Bounds, *targetBounds)) {
				busName := p.ref.Name
				objPath := p.ref.Path
				xf := transform
				elem.Verify = func(vctx context.Context) (cua.Rect, bool) {
					return c.verifyNode(vctx, busName, objPath, xf)
				}
				out = append(out, elem)
			}
		}

		if cur.depth >= maxATSPIDepth {
			continue
		}
		for _, childFut := range cur.fut.children {
			if len(visited) >= maxATSPINodes {
				break
			}
			if _, seen := visited[childFut.key]; seen {
				continue
			}
			visited[childFut.key] = struct{}{}
			bfs = append(bfs, bfsEntry{fut: childFut, depth: cur.depth + 1, frameIdx: frameIdx})
		}
	}

	var dormantFrames []atspiObjRef
	for _, f := range frames {
		if !f.hasWebDoc {
			dormantFrames = append(dormantFrames, f.ref)
		}
	}

	return out, dormantFrames, nil
}

func (c *atspiClient) inspectWalkFrame(
	ctx context.Context,
	conn *dbus.Conn,
	frame atspiWalkFrame,
	transform atspiCoordTransform,
) atspiWalkResult {
	if c.isPeerDead(frame.ref.Name) {
		return atspiWalkResult{}
	}
	if frame.skipNode {
		if frame.depth >= maxATSPIDepth {
			return atspiWalkResult{}
		}
		pCtx, cancel := c.peerContext(ctx)
		defer cancel()
		children, err := getATSPIChildren(pCtx, conn, frame.ref)
		if err != nil {
			c.markPeerDeadIfTimedOut(ctx, frame.ref.Name, err)
			return atspiWalkResult{}
		}
		return atspiWalkResult{children: children}
	}

	obj := conn.Object(frame.ref.Name, frame.ref.Path)
	b1Ctx, cancelB1 := c.peerContext(ctx)
	defer cancelB1()

	// Burst 1: pipeline State, RoleName, Name, and Children in a single D-Bus round-trip.
	stateCall := obj.GoWithContext(b1Ctx, atspiIfaceAccessible+".GetState", 0, make(chan *dbus.Call, 1))
	roleCall := obj.GoWithContext(b1Ctx, atspiIfaceAccessible+".GetRoleName", 0, make(chan *dbus.Call, 1))
	nameCall := obj.GoWithContext(b1Ctx, "org.freedesktop.DBus.Properties.Get", 0, make(chan *dbus.Call, 1), atspiIfaceAccessible, "Name")
	var childrenCall *dbus.Call
	if frame.depth < maxATSPIDepth {
		childrenCall = obj.GoWithContext(b1Ctx, atspiIfaceAccessible+".GetChildren", 0, make(chan *dbus.Call, 1))
	}

	<-stateCall.Done
	var states []uint32
	if stateCall.Err != nil || stateCall.Store(&states) != nil {
		if frame.depth <= 1 {
			c.markPeerDeadIfTimedOut(ctx, frame.ref.Name, stateCall.Err)
		}
		return atspiWalkResult{}
	}
	c.notePeerAlive(frame.ref.Name)
	if !hasATSPIState(states, atspiStateBitVisible) || !hasATSPIState(states, atspiStateBitShowing) {
		return atspiWalkResult{}
	}

	role := storeCallString(roleCall)
	name := storeCallVariantString(nameCall)

	resolveChildren := func() []atspiObjRef {
		if childrenCall == nil {
			return nil
		}
		children, err := resolveATSPIChildrenCall(b1Ctx, obj, childrenCall)
		if err != nil {
			c.markPeerDeadIfTimedOut(ctx, frame.ref.Name, err)
			return nil
		}
		return children
	}

	// Unnamed layout containers (including GTK4 "generic") are pruned during traversal:
	// skip Burst 2 completely (0 extra D-Bus calls).
	if isATSPIContainerRole(role) && strings.TrimSpace(name) == "" {
		return atspiWalkResult{role: role, children: resolveChildren()}
	}

	resolvedChildren := resolveChildren()

	// Burst 2: fire Extents and optional Text/Value asynchronously so deeper BFS levels
	// do not stall waiting on Burst 2 replies; results are collected in deterministic BFS order.
	b2Ctx, cancelB2 := c.peerContext(ctx)
	lowerRole := strings.ToLower(strings.TrimSpace(role))
	extCall := obj.GoWithContext(b2Ctx, atspiIfaceComponent+".GetExtents", 0, make(chan *dbus.Call, 1), transform.coordType)
	var textCall, valCall *dbus.Call
	if isATSPITextRole(lowerRole) {
		textCall = obj.GoWithContext(b2Ctx, atspiIfaceText+".GetText", 0, make(chan *dbus.Call, 1), int32(0), int32(512))
	}
	if isATSPIValueRole(lowerRole) {
		valCall = obj.GoWithContext(b2Ctx, "org.freedesktop.DBus.Properties.Get", 0, make(chan *dbus.Call, 1), atspiIfaceValue, "CurrentValue")
	}

	return atspiWalkResult{
		role: role,
		pending: &atspiPendingBurst2{
			ref:      frame.ref,
			role:     role,
			name:     name,
			states:   states,
			extCall:  extCall,
			textCall: textCall,
			valCall:  valCall,
			cancel:   cancelB2,
		},
		children: resolvedChildren,
	}
}

func (c *atspiClient) topLevelWindows(ctx context.Context) ([]Window, error) {
	conn, err := c.connection(ctx)
	if err != nil {
		return nil, err
	}

	rCtx, cancelReg := c.peerContext(ctx)
	apps, err := getATSPIChildren(rCtx, conn, atspiObjRef{Name: atspiRegistryDest, Path: atspiRootPath})
	cancelReg()
	if err != nil || len(apps) == 0 {
		return nil, err
	}

	perApp := make([][]Window, len(apps))
	if len(apps) == 1 {
		perApp[0] = c.inspectAppWindows(ctx, conn, apps[0])
	} else {
		workers := min(len(apps), atspiAppConcurrency)
		var nextIdx atomic.Int64
		var wg sync.WaitGroup
		wg.Add(workers)
		for range workers {
			go func() {
				defer wg.Done()
				for {
					idx := int(nextIdx.Add(1) - 1)
					if idx >= len(apps) || ctx.Err() != nil {
						return
					}
					perApp[idx] = c.inspectAppWindows(ctx, conn, apps[idx])
				}
			}()
		}
		wg.Wait()
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	var wins []Window
	for _, appWins := range perApp {
		wins = append(wins, appWins...)
	}
	return wins, nil
}

func (c *atspiClient) inspectAppWindows(ctx context.Context, conn *dbus.Conn, app atspiObjRef) []Window {
	if app.Name == "" || app.Path == "" || app.Path == atspiNullPath || ctx.Err() != nil || c.isPeerDead(app.Name) {
		return nil
	}

	dbusObj := conn.Object("org.freedesktop.DBus", "/org/freedesktop/DBus")
	appObj := conn.Object(app.Name, app.Path)
	appCtx, cancelApp := c.peerContext(ctx)
	defer cancelApp()

	// Pipeline app-level PID, Name, ToolkitName, Version, and Children in 1 round-trip.
	pidCall := dbusObj.GoWithContext(appCtx, "org.freedesktop.DBus.GetConnectionUnixProcessID", 0, make(chan *dbus.Call, 1), app.Name)
	nameCall := appObj.GoWithContext(appCtx, "org.freedesktop.DBus.Properties.Get", 0, make(chan *dbus.Call, 1), atspiIfaceAccessible, "Name")
	tkNameCall := appObj.GoWithContext(appCtx, "org.freedesktop.DBus.Properties.Get", 0, make(chan *dbus.Call, 1), atspiIfaceApplication, "ToolkitName")
	tkVerCall := appObj.GoWithContext(appCtx, "org.freedesktop.DBus.Properties.Get", 0, make(chan *dbus.Call, 1), atspiIfaceApplication, "Version")
	childrenCall := appObj.GoWithContext(appCtx, atspiIfaceAccessible+".GetChildren", 0, make(chan *dbus.Call, 1))

	var appPID int
	<-pidCall.Done
	if pidCall.Err == nil {
		var rawPID uint32
		if pidCall.Store(&rawPID) == nil && rawPID > 0 && rawPID <= 0x7fffffff {
			appPID = int(rawPID)
		}
	}

	appName := strings.TrimSpace(storeCallVariantString(nameCall))
	if nameCall.Err != nil {
		c.markPeerDeadIfTimedOut(ctx, app.Name, nameCall.Err)
	} else {
		c.notePeerAlive(app.Name)
	}
	toolkitName := strings.TrimSpace(storeCallVariantString(tkNameCall))
	toolkitVer := strings.TrimSpace(storeCallVariantString(tkVerCall))
	isGTK4 := isGTK4Toolkit(toolkitName, toolkitVer)

	children, err := resolveATSPIChildrenCall(appCtx, appObj, childrenCall)
	if err != nil {
		c.markPeerDeadIfTimedOut(ctx, app.Name, err)
		return nil
	}
	if len(children) == 0 {
		return nil
	}

	type childQueries struct {
		ref       atspiObjRef
		roleCall  *dbus.Call
		titleCall *dbus.Call
		stateCall *dbus.Call
		ext0Call  *dbus.Call
		ext1Call  *dbus.Call
	}

	winCtx, cancelWins := c.peerContext(ctx)
	defer cancelWins()

	// Pipeline all top-level window child queries for this app at once.
	queries := make([]childQueries, 0, len(children))
	for _, child := range children {
		if child.Name == "" || child.Path == "" || child.Path == atspiNullPath || c.isPeerDead(child.Name) {
			continue
		}
		cObj := conn.Object(child.Name, child.Path)
		q := childQueries{
			ref:       child,
			roleCall:  cObj.GoWithContext(winCtx, atspiIfaceAccessible+".GetRoleName", 0, make(chan *dbus.Call, 1)),
			titleCall: cObj.GoWithContext(winCtx, "org.freedesktop.DBus.Properties.Get", 0, make(chan *dbus.Call, 1), atspiIfaceAccessible, "Name"),
			stateCall: cObj.GoWithContext(winCtx, atspiIfaceAccessible+".GetState", 0, make(chan *dbus.Call, 1)),
			ext0Call:  cObj.GoWithContext(winCtx, atspiIfaceComponent+".GetExtents", 0, make(chan *dbus.Call, 1), atspiCoordScreen),
		}
		if isGTK4 {
			q.ext1Call = cObj.GoWithContext(winCtx, atspiIfaceComponent+".GetExtents", 0, make(chan *dbus.Call, 1), atspiCoordWindow)
		}
		queries = append(queries, q)
	}

	var wins []Window
	for _, q := range queries {
		if ctx.Err() != nil {
			return nil
		}
		role := strings.ToLower(strings.TrimSpace(storeCallString(q.roleCall)))
		title := strings.TrimSpace(storeCallVariantString(q.titleCall))
		if !isATSPITopLevelWindowRole(role, title) {
			if q.roleCall != nil && q.roleCall.Err != nil {
				c.markPeerDeadIfTimedOut(ctx, q.ref.Name, q.roleCall.Err)
			}
			continue
		}

		<-q.stateCall.Done
		var states []uint32
		if q.stateCall.Err != nil || q.stateCall.Store(&states) != nil {
			c.markPeerDeadIfTimedOut(ctx, q.ref.Name, q.stateCall.Err)
			continue
		}
		if !hasATSPIState(states, atspiStateBitVisible) || !hasATSPIState(states, atspiStateBitShowing) {
			continue
		}

		e0, err0 := storeATSPIExtents(q.ext0Call)
		var bounds cua.Rect
		var winRel bool

		if isGTK4 {
			winRel = true
			if e1, err1 := storeATSPIExtents(q.ext1Call); err1 == nil && e1.W > 0 && e1.H > 0 {
				bounds = e1
			} else if err0 == nil {
				bounds = e0
			}
		} else {
			if err0 != nil {
				c.markPeerDeadIfTimedOut(ctx, q.ref.Name, err0)
				continue
			}
			bounds = e0
			if e0.X == 0 && e0.Y == 0 && !isExplicitScreenCoordToolkit(toolkitName, toolkitVer) {
				winRel = true
				if bounds.W <= 0 || bounds.H <= 0 {
					cObj := conn.Object(q.ref.Name, q.ref.Path)
					ext1Call := cObj.GoWithContext(winCtx, atspiIfaceComponent+".GetExtents", 0, make(chan *dbus.Call, 1), atspiCoordWindow)
					if e1, err1 := storeATSPIExtents(ext1Call); err1 == nil && e1.W > 0 && e1.H > 0 {
						bounds = e1
					}
				}
			}
		}

		if bounds.W <= 0 || bounds.H <= 0 {
			continue
		}
		focused := hasATSPIState(states, atspiStateBitFocused) || hasATSPIState(states, atspiStateBitActive)
		wins = append(wins, Window{
			ID:             formatATSPIWindowID(q.ref.Name, q.ref.Path),
			Title:          title,
			App:            appName,
			Focused:        focused,
			Bounds:         bounds,
			PID:            appPID,
			WindowRelative: winRel,
		})
	}
	return wins
}

func isGTK4Toolkit(toolkitName, version string) bool {
	if !strings.EqualFold(strings.TrimSpace(toolkitName), "GTK") {
		return false
	}
	major := parseMajorVersion(version)
	return major >= 4
}

func isExplicitScreenCoordToolkit(toolkitName, version string) bool {
	tk := strings.ToLower(strings.TrimSpace(toolkitName))
	switch tk {
	case "atk-bridge", "gail", "qt", "chromium", "mozilla", "gecko", "vcl", "clutter":
		return true
	case "gtk":
		major := parseMajorVersion(version)
		return major > 0 && major < 4
	default:
		return false
	}
}

func parseMajorVersion(ver string) int {
	ver = strings.TrimSpace(ver)
	end := 0
	for end < len(ver) && ver[end] >= '0' && ver[end] <= '9' {
		end++
	}
	if end == 0 {
		return 0
	}
	n, err := strconv.Atoi(ver[:end])
	if err != nil {
		return 0
	}
	return n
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

	pCtx, cancel := c.peerContext(ctx)
	defer cancel()
	var grabbed bool
	if err := conn.Object(busName, objPath).
		CallWithContext(pCtx, atspiIfaceComponent+".GrabFocus", 0).
		Store(&grabbed); err != nil {
		c.markPeerDeadIfTimedOut(ctx, busName, err)
		var dbusErr dbus.Error
		if errors.As(err, &dbusErr) && (strings.Contains(dbusErr.Name, "NotSupported") || strings.Contains(dbusErr.Name, "UnmappedGError")) {
			return fmt.Errorf("cua/desktop: AT-SPI2 GrabFocus not supported for window %q: %w", id, err)
		}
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

func (c *atspiClient) verifyNode(
	ctx context.Context,
	busName string,
	objPath dbus.ObjectPath,
	transform atspiCoordTransform,
) (cua.Rect, bool) {
	if c.isPeerDead(busName) {
		return cua.Rect{}, false
	}
	conn, err := c.connection(ctx)
	if err != nil {
		return cua.Rect{}, false
	}
	pCtx, cancel := c.peerContext(ctx)
	defer cancel()
	obj := conn.Object(busName, objPath)
	stateCall := obj.GoWithContext(pCtx, atspiIfaceAccessible+".GetState", 0, make(chan *dbus.Call, 1))
	extCall := obj.GoWithContext(pCtx, atspiIfaceComponent+".GetExtents", 0, make(chan *dbus.Call, 1), transform.coordType)

	<-stateCall.Done
	var states []uint32
	if stateCall.Err != nil || stateCall.Store(&states) != nil {
		c.markPeerDeadIfTimedOut(ctx, busName, stateCall.Err)
		return cua.Rect{}, false
	}
	if !hasATSPIState(states, atspiStateBitVisible) || !hasATSPIState(states, atspiStateBitShowing) {
		return cua.Rect{}, false
	}

	bounds, err := storeATSPIExtents(extCall)
	if err != nil || bounds.W <= 0 || bounds.H <= 0 {
		c.markPeerDeadIfTimedOut(ctx, busName, err)
		return cua.Rect{}, false
	}
	return transform.apply(bounds), true
}

func atspiSupportsInterface(ifaces []string, want string) bool {
	return len(ifaces) == 0 || slices.Contains(ifaces, want)
}

func getATSPIChildren(ctx context.Context, conn *dbus.Conn, ref atspiObjRef) ([]atspiObjRef, error) {
	obj := conn.Object(ref.Name, ref.Path)
	call := obj.GoWithContext(ctx, atspiIfaceAccessible+".GetChildren", 0, make(chan *dbus.Call, 1))
	return resolveATSPIChildrenCall(ctx, obj, call)
}

func resolveATSPIChildrenCall(ctx context.Context, obj dbus.BusObject, call *dbus.Call) ([]atspiObjRef, error) {
	if call != nil {
		<-call.Done
		if call.Err == nil {
			var children []atspiObjRef
			if err := call.Store(&children); err == nil {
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
		} else if errors.Is(call.Err, context.DeadlineExceeded) || errors.Is(call.Err, context.Canceled) {
			return nil, call.Err
		}
	}
	return getATSPIChildrenFallback(ctx, obj)
}

func getATSPIChildrenFallback(ctx context.Context, obj dbus.BusObject) ([]atspiObjRef, error) {
	var countVar dbus.Variant
	if err := obj.CallWithContext(ctx, "org.freedesktop.DBus.Properties.Get", 0, atspiIfaceAccessible, "ChildCount").Store(&countVar); err != nil {
		return nil, err
	}
	count, ok := variantToInt32(countVar)
	if !ok || count <= 0 {
		return nil, nil
	}

	limit := min(int(count), maxATSPINodes)
	calls := make([]*dbus.Call, limit)
	for i := range limit {
		calls[i] = obj.GoWithContext(ctx, atspiIfaceAccessible+".GetChildAtIndex", 0, make(chan *dbus.Call, 1), int32(i))
	}

	out := make([]atspiObjRef, 0, limit)
	for _, c := range calls {
		<-c.Done
		if c.Err != nil {
			continue
		}
		var child atspiObjRef
		if err := c.Store(&child); err == nil && child.Name != "" && child.Path != "" && child.Path != atspiNullPath {
			out = append(out, child)
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func storeCallString(call *dbus.Call) string {
	if call == nil {
		return ""
	}
	<-call.Done
	if call.Err != nil {
		return ""
	}
	var s string
	if call.Store(&s) != nil {
		return ""
	}
	return s
}

func storeCallVariantString(call *dbus.Call) string {
	if call == nil {
		return ""
	}
	<-call.Done
	if call.Err != nil {
		return ""
	}
	var v dbus.Variant
	if call.Store(&v) != nil {
		return ""
	}
	s, _ := v.Value().(string)
	return s
}

func storeATSPIExtents(call *dbus.Call) (cua.Rect, error) {
	if call == nil {
		return cua.Rect{}, errors.New("nil extents call")
	}
	<-call.Done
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
	// Per Freedesktop AtspiStateType and GTK4 (gtkatspicontext.c), sensitive GTK4
	// controls set ATSPI_STATE_SENSITIVE without ATSPI_STATE_ENABLED, whereas disabled
	// controls across GTK3/GTK4/Qt/Chromium clear both ENABLED and SENSITIVE.
	if !hasATSPIState(words, atspiStateBitEnabled) && !hasATSPIState(words, atspiStateBitSensitive) {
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
		"group",
		"landmark",
		"section",
		"generic",
		"none",
		"presentation",
		"row group",
		"unknown",
		"redundant object":
		return true
	default:
		return false
	}
}

func isATSPITopLevelWindowRole(role, title string) bool {
	switch role {
	case "frame", "window", "dialog", "alert", "alert dialog":
		return true
	case "filler", "application":
		// Qt5/Qt6 exposes QMainWindow/QWidget top-level windows under application as titled filler nodes,
		// and GTK4/libadwaita exposes AdwApplicationWindow/GtkApplicationWindow top-level children with role "application".
		return title != ""
	default:
		return false
	}
}

func isATSPITextRole(role string) bool {
	switch role {
	case "text",
		"entry",
		"text box",
		"textbox",
		"search box",
		"searchbox",
		"password text",
		"document text",
		"paragraph",
		"comment",
		"spin button",
		"combo box",
		"autocomplete",
		"terminal",
		"document web",
		"document frame":
		return true
	default:
		return false
	}
}

func isATSPIValueRole(role string) bool {
	switch role {
	case "slider", "spin button", "progress bar", "progressbar", "scroll bar", "scrollbar", "dial", "level bar", "meter":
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
	case "text", "entry", "text box", "password text", "document text":
		return "textbox"
	case "search box":
		return "searchbox"
	case "combo box":
		return "combobox"
	case "menu item":
		return "menuitem"
	case "check menu item", "menu item checkbox":
		return "menuitemcheckbox"
	case "radio menu item", "menu item radio":
		return "menuitemradio"
	case "page tab":
		return "tab"
	case "page tab list", "tab list":
		return "tablist"
	case "tab panel":
		return "tabpanel"
	case "list item":
		return "listitem"
	case "tree item":
		return "treeitem"
	case "table cell", "grid cell":
		return "cell"
	case "alert dialog":
		return "alertdialog"
	case "img":
		return "image"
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
