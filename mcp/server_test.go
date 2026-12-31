package mcp_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/duq-ecosystem/cua"
	cuamcp "github.com/duq-ecosystem/cua/mcp"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

type stubBrowser struct {
	mu           sync.Mutex
	tabs         []cuamcp.Tab
	openResult   cuamcp.Tab
	lastOpenURL  string
	lastActiveID string
	lastCloseID  string
	lastSnapOpts cuamcp.BrowserSnapshotOptions
	snapResult   cua.Snapshot
	snapErr      error
	lastActTabID string
	lastActSnap  string
	lastActSteps []cuamcp.BrowserAction
	lastActVis   bool
	actResult    cuamcp.BrowserActResult
	actErr       error
}

func (b *stubBrowser) Tabs(_ context.Context) ([]cuamcp.Tab, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.tabs), nil
}

func (b *stubBrowser) OpenTab(_ context.Context, rawURL string) (cuamcp.Tab, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.lastOpenURL = rawURL
	return b.openResult, nil
}

func (b *stubBrowser) ActivateTab(_ context.Context, tabID string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.lastActiveID = tabID
	return nil
}

func (b *stubBrowser) CloseTab(_ context.Context, tabID string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.lastCloseID = tabID
	return nil
}

func (b *stubBrowser) Snapshot(_ context.Context, opts cuamcp.BrowserSnapshotOptions) (cua.Snapshot, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.lastSnapOpts = opts
	return b.snapResult, b.snapErr
}

func (b *stubBrowser) Act(_ context.Context, tabID, snapshotID string, steps []cuamcp.BrowserAction, vision bool, _ cuamcp.BrowserHooks) (cuamcp.BrowserActResult, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.lastActTabID = tabID
	b.lastActSnap = snapshotID
	b.lastActSteps = slices.Clone(steps)
	b.lastActVis = vision
	return b.actResult, b.actErr
}

type stubDesktop struct {
	mu           sync.Mutex
	windows      []cuamcp.Window
	winErr       error
	lastFocusID  string
	focusErr     error
	lastSnapOpts cuamcp.DesktopSnapshotOptions
	snapResult   cua.Snapshot
	snapErr      error
	lastActSnap  string
	lastActSteps []cua.Action
	lastActVis   bool
	actResult    cua.ActResult
	actErr       error
	calls        []string
}

func (d *stubDesktop) Windows(_ context.Context) ([]cuamcp.Window, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.windows), d.winErr
}

func (d *stubDesktop) FocusWindow(_ context.Context, id string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.lastFocusID = id
	d.calls = append(d.calls, "focus:"+id)
	return d.focusErr
}

func (d *stubDesktop) CloseWindow(_ context.Context, id string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.calls = append(d.calls, "close:"+id)
	return nil
}

func (d *stubDesktop) Snapshot(_ context.Context, opts cuamcp.DesktopSnapshotOptions) (cua.Snapshot, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.lastSnapOpts = opts
	return d.snapResult, d.snapErr
}

func (d *stubDesktop) Act(_ context.Context, snapshotID string, steps []cua.Action, vision bool, _ cua.Hooks) (cua.ActResult, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.lastActSnap = snapshotID
	d.lastActSteps = slices.Clone(steps)
	d.lastActVis = vision
	d.calls = append(d.calls, "act")
	return d.actResult, d.actErr
}

func connectTestServer(t *testing.T, cfg cuamcp.Config) (*sdk.ClientSession, func()) {
	t.Helper()
	ctx := t.Context()
	server := cuamcp.NewServer(cfg)
	client := sdk.NewClient(&sdk.Implementation{Name: "test-client", Version: "0.0.1"}, nil)
	serverTransport, clientTransport := sdk.NewInMemoryTransports()

	serverSession, err := server.Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatalf("server.Connect: %v", err)
	}
	clientSession, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		_ = serverSession.Close()
		t.Fatalf("client.Connect: %v", err)
	}

	cleanup := func() {
		_ = clientSession.Close()
		_ = serverSession.Close()
	}
	t.Cleanup(cleanup)
	return clientSession, cleanup
}

func toolNames(t *testing.T, cs *sdk.ClientSession) []string {
	t.Helper()
	res, err := cs.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	names := make([]string, 0, len(res.Tools))
	for _, tool := range res.Tools {
		names = append(names, tool.Name)
	}
	slices.Sort(names)
	return names
}

func callTool(t *testing.T, cs *sdk.ClientSession, name string, args any) *sdk.CallToolResult {
	t.Helper()
	res, err := cs.CallTool(t.Context(), &sdk.CallToolParams{
		Name:      name,
		Arguments: args,
	})
	if err != nil {
		t.Fatalf("CallTool(%q): unexpected transport error: %v", name, err)
	}
	return res
}

func extractTextsAndImages(res *sdk.CallToolResult) ([]string, []*sdk.ImageContent) {
	var texts []string
	var images []*sdk.ImageContent
	for _, c := range res.Content {
		switch v := c.(type) {
		case *sdk.TextContent:
			texts = append(texts, v.Text)
		case *sdk.ImageContent:
			images = append(images, v)
		}
	}
	return texts, images
}

func TestConditionalToolRegistration(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		cfg  cuamcp.Config
		want []string
	}{
		{
			name: "browser_only",
			cfg:  cuamcp.Config{Browser: &stubBrowser{}},
			want: []string{"browser_act", "browser_snapshot", "browser_tabs"},
		},
		{
			name: "desktop_only",
			cfg:  cuamcp.Config{Desktop: &stubDesktop{}},
			want: []string{"screen_act", "screen_snapshot", "screen_windows"},
		},
		{
			name: "both_backends",
			cfg:  cuamcp.Config{Browser: &stubBrowser{}, Desktop: &stubDesktop{}},
			want: []string{"browser_act", "browser_snapshot", "browser_tabs", "screen_act", "screen_snapshot", "screen_windows"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cs, _ := connectTestServer(t, tc.cfg)
			got := toolNames(t, cs)
			if !slices.Equal(got, tc.want) {
				t.Fatalf("tools = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestBrowserTabsAndScreenWindows(t *testing.T) {
	t.Parallel()

	browser := &stubBrowser{
		tabs: []cuamcp.Tab{
			{ID: "t1", Active: true, Title: "Home", URL: "https://example.com"},
			{ID: "t2", Active: false, Title: "Docs", URL: "https://example.com/docs"},
		},
		openResult: cuamcp.Tab{ID: "t3", Active: true, Title: "New", URL: "https://example.org"},
	}
	desktop := &stubDesktop{
		windows: []cuamcp.Window{
			{ID: "w1", Title: "Editor", App: "code", Focused: true, Monitor: 0, Bounds: cua.Rect{X: 10, Y: 20, W: 800, H: 600}},
		},
	}

	cs, _ := connectTestServer(t, cuamcp.Config{Browser: browser, Desktop: desktop})

	// browser_tabs list (default)
	res := callTool(t, cs, "browser_tabs", map[string]any{})
	if res.IsError {
		t.Fatalf("browser_tabs list unexpected error: %v", res.Content)
	}
	texts, _ := extractTextsAndImages(res)
	if len(texts) != 1 || !strings.Contains(texts[0], `tab=t1 active=true title="Home" url=https://example.com`) || !strings.Contains(texts[0], "tab=t2") {
		t.Fatalf("unexpected browser_tabs list output: %v", texts)
	}

	// browser_tabs implicit open when url is provided without action
	res = callTool(t, cs, "browser_tabs", map[string]any{"url": "https://example.org"})
	if res.IsError {
		t.Fatalf("browser_tabs open unexpected error: %v", res.Content)
	}
	if browser.lastOpenURL != "https://example.org" {
		t.Fatalf("lastOpenURL = %q, want https://example.org", browser.lastOpenURL)
	}

	// browser_tabs activate
	res = callTool(t, cs, "browser_tabs", map[string]any{"action": "activate", "tab_id": "t2"})
	if res.IsError || browser.lastActiveID != "t2" {
		t.Fatalf("browser_tabs activate failed: isErr=%v activeID=%q", res.IsError, browser.lastActiveID)
	}

	// browser_tabs close
	res = callTool(t, cs, "browser_tabs", map[string]any{"action": "close", "tab_id": "t2"})
	if res.IsError || browser.lastCloseID != "t2" {
		t.Fatalf("browser_tabs close failed: isErr=%v closeID=%q", res.IsError, browser.lastCloseID)
	}

	// screen_windows list
	res = callTool(t, cs, "screen_windows", map[string]any{})
	if res.IsError {
		t.Fatalf("screen_windows list unexpected error: %v", res.Content)
	}
	texts, _ = extractTextsAndImages(res)
	if len(texts) != 1 || !strings.Contains(texts[0], `window=w1 focused=true app="code" title="Editor" monitor=0 bounds=(10,20 800x600)`) {
		t.Fatalf("unexpected screen_windows output: %v", texts)
	}

	// screen_windows focus_id
	res = callTool(t, cs, "screen_windows", map[string]any{"focus_id": "w1"})
	if res.IsError || desktop.lastFocusID != "w1" {
		t.Fatalf("screen_windows focus_id failed: isErr=%v focusID=%q", res.IsError, desktop.lastFocusID)
	}
}

func TestSnapshotsVisionAndMarks(t *testing.T) {
	t.Parallel()

	jpegBytes := []byte{0xff, 0xd8, 0xff, 0xe0, 0x01, 0x02, 0xff, 0xd9}
	snap := cua.Snapshot{
		ID:     "snap-1",
		Title:  "Login",
		URL:    "https://example.com/login",
		Width:  1280,
		Height: 720,
		JPEG:   jpegBytes,
		Elements: []cua.Element{
			{Ref: "e1", Role: "button", Name: "Sign in", Bounds: cua.Rect{X: 100, Y: 200, W: 80, H: 32}},
		},
	}

	browser := &stubBrowser{snapResult: snap}
	desktop := &stubDesktop{snapResult: snap}
	cs, _ := connectTestServer(t, cuamcp.Config{Browser: browser, Desktop: desktop})

	// browser_snapshot vision=false -> TextContent only, zero ImageContent
	res := callTool(t, cs, "browser_snapshot", map[string]any{"tab_id": "t1", "vision": false})
	if res.IsError {
		t.Fatalf("browser_snapshot(vision=false) error: %v", res.Content)
	}
	texts, imgs := extractTextsAndImages(res)
	if len(texts) != 1 || !strings.Contains(texts[0], "@e1") || len(imgs) != 0 {
		t.Fatalf("vision=false got texts=%v images=%d", texts, len(imgs))
	}
	if browser.lastSnapOpts.Marks {
		t.Fatalf("expected Marks=false when vision=false")
	}

	// browser_snapshot vision=true -> TextContent + ImageContent, marks defaults to true
	res = callTool(t, cs, "browser_snapshot", map[string]any{"vision": true, "max_edge": 1024})
	if res.IsError {
		t.Fatalf("browser_snapshot(vision=true) error: %v", res.Content)
	}
	texts, imgs = extractTextsAndImages(res)
	if len(texts) != 1 || !strings.Contains(texts[0], "@e1") {
		t.Fatalf("missing @e1 in text: %v", texts)
	}
	if len(imgs) != 1 || imgs[0].MIMEType != "image/jpeg" || !bytes.Equal(imgs[0].Data, jpegBytes) {
		t.Fatalf("unexpected image content: %+v", imgs)
	}
	if !browser.lastSnapOpts.Marks || browser.lastSnapOpts.MaxEdge != 1024 {
		t.Fatalf("unexpected snap opts: %+v", browser.lastSnapOpts)
	}

	// browser_snapshot vision=true with explicit marks=false
	res = callTool(t, cs, "browser_snapshot", map[string]any{"vision": true, "marks": false})
	if res.IsError || browser.lastSnapOpts.Marks {
		t.Fatalf("expected Marks=false when explicitly disabled, got %+v", browser.lastSnapOpts)
	}

	// screen_snapshot vision=false
	res = callTool(t, cs, "screen_snapshot", map[string]any{"vision": false})
	if res.IsError {
		t.Fatalf("screen_snapshot(vision=false) error: %v", res.Content)
	}
	texts, imgs = extractTextsAndImages(res)
	if len(texts) != 1 || !strings.Contains(texts[0], "@e1") || len(imgs) != 0 {
		t.Fatalf("screen vision=false got texts=%v images=%d", texts, len(imgs))
	}

	// screen_snapshot vision=true with crop and default marks=true
	res = callTool(t, cs, "screen_snapshot", map[string]any{
		"window_id": "w1",
		"vision":    true,
		"crop":      map[string]any{"x": 10, "y": 20, "w": 300, "h": 200},
		"max_edge":  800,
	})
	if res.IsError {
		t.Fatalf("screen_snapshot(vision=true) error: %v", res.Content)
	}
	texts, imgs = extractTextsAndImages(res)
	if len(texts) != 1 || !strings.Contains(texts[0], "@e1") || len(imgs) != 1 || imgs[0].MIMEType != "image/jpeg" || !bytes.Equal(imgs[0].Data, jpegBytes) {
		t.Fatalf("unexpected screen_snapshot result: texts=%v imgs=%+v", texts, imgs)
	}
	if !desktop.lastSnapOpts.Marks || desktop.lastSnapOpts.Crop == nil || *desktop.lastSnapOpts.Crop != (cua.Rect{X: 10, Y: 20, W: 300, H: 200}) {
		t.Fatalf("unexpected desktop snap opts: %+v", desktop.lastSnapOpts)
	}

	// screen_snapshot vision=true with explicit marks=false
	res = callTool(t, cs, "screen_snapshot", map[string]any{"vision": true, "marks": false})
	if res.IsError || desktop.lastSnapOpts.Marks {
		t.Fatalf("expected desktop Marks=false when explicitly false, got %+v", desktop.lastSnapOpts)
	}
}

func TestActHappyPathInterruptionStaleRefAndDisplaylessIsolation(t *testing.T) {
	t.Parallel()

	postJPEG := []byte{0xff, 0xd8, 0xff, 0xd9}
	browser := &stubBrowser{}
	desktop := &stubDesktop{}
	cs, _ := connectTestServer(t, cuamcp.Config{Browser: browser, Desktop: desktop})

	// 1. Happy path with vision=true and EvalOutput
	browser.actResult = cuamcp.BrowserActResult{
		Completed:  2,
		EvalOutput: "Example Title",
		Snapshot: cua.Snapshot{
			ID:       "snap-2",
			JPEG:     postJPEG,
			Elements: []cua.Element{{Ref: "e2", Role: "link", Name: "Next"}},
		},
	}
	res := callTool(t, cs, "browser_act", map[string]any{
		"tab_id":      "t1",
		"snapshot_id": "snap-1",
		"vision":      true,
		"steps": []map[string]any{
			{"kind": "click", "ref": "e1"},
			{"kind": "eval_js", "text": "document.title"},
		},
	})
	if res.IsError {
		t.Fatalf("browser_act happy path returned IsError: %v", res.Content)
	}
	texts, imgs := extractTextsAndImages(res)
	if len(texts) != 1 || !strings.Contains(texts[0], "completed=2") || !strings.Contains(texts[0], `eval_output="Example Title"`) || !strings.Contains(texts[0], "@e2") {
		t.Fatalf("unexpected browser_act text: %v", texts)
	}
	if len(imgs) != 1 || imgs[0].MIMEType != "image/jpeg" || !bytes.Equal(imgs[0].Data, postJPEG) {
		t.Fatalf("expected post-action JPEG ImageContent, got %+v", imgs)
	}

	// 2. Human takeover (Interrupted: true with IsError: false) on both browser_act and screen_act
	desktop.actResult = cua.ActResult{
		Completed:       1,
		Interrupted:     true,
		InterruptReason: "human moved pointer",
		Snapshot:        cua.Snapshot{ID: "snap-int"},
	}
	res = callTool(t, cs, "screen_act", map[string]any{
		"snapshot_id": "snap-1",
		"steps":       []map[string]any{{"kind": "click", "x": 50, "y": 60}},
	})
	if res.IsError {
		t.Fatalf("interrupted screen_act should have IsError=false, got true")
	}
	texts, _ = extractTextsAndImages(res)
	if len(texts) != 1 || !strings.Contains(texts[0], "completed=1") || !strings.Contains(texts[0], `interrupted=true reason="human moved pointer"`) || !strings.Contains(texts[0], "snapshot=snap-int") {
		t.Fatalf("unexpected interrupted text: %v", texts)
	}

	// 3. Mid-batch stale-ref error returning IsError: true WITH refreshed snapshot text
	browser.actResult = cuamcp.BrowserActResult{
		Completed: 1,
		Snapshot: cua.Snapshot{
			ID:       "snap-refreshed",
			Elements: []cua.Element{{Ref: "e9", Role: "button", Name: "Retry"}},
		},
	}
	browser.actErr = errors.New("stale ref @e5")
	res = callTool(t, cs, "browser_act", map[string]any{
		"snapshot_id": "snap-old",
		"steps":       []map[string]any{{"kind": "click", "ref": "e5"}},
	})
	if !res.IsError {
		t.Fatalf("expected IsError=true on stale-ref error")
	}
	texts, _ = extractTextsAndImages(res)
	if len(texts) != 1 || !strings.Contains(texts[0], "completed=1") || !strings.Contains(texts[0], "stale ref @e5") || !strings.Contains(texts[0], "snapshot=snap-refreshed") || !strings.Contains(texts[0], "@e9") {
		t.Fatalf("stale-ref response missing refreshed snapshot: %v", texts)
	}

	// 4. Displayless desktop error surfaced as IsError: true while browser_* still succeeds
	browser.actErr = nil
	browser.actResult = cuamcp.BrowserActResult{Completed: 1, Snapshot: cua.Snapshot{ID: "snap-ok"}}
	desktop.winErr = errors.New("cua/desktop: no active graphical display")
	desktop.snapErr = errors.New("cua/desktop: no active graphical display")
	desktop.actResult = cua.ActResult{}
	desktop.actErr = errors.New("cua/desktop: no active graphical display")

	for _, call := range []struct {
		tool string
		args any
	}{
		{"screen_windows", map[string]any{}},
		{"screen_snapshot", map[string]any{}},
		{"screen_act", map[string]any{"steps": []map[string]any{{"kind": "click", "x": 1, "y": 2}}}},
	} {
		r := callTool(t, cs, call.tool, call.args)
		if !r.IsError {
			t.Fatalf("%s expected IsError=true on displayless backend", call.tool)
		}
		txt, _ := extractTextsAndImages(r)
		if len(txt) != 1 || !strings.Contains(txt[0], "cua/desktop: no active graphical display") {
			t.Fatalf("%s unexpected error text: %v", call.tool, txt)
		}
	}

	okRes := callTool(t, cs, "browser_act", map[string]any{
		"steps": []map[string]any{{"kind": "wait_settle"}},
	})
	if okRes.IsError {
		t.Fatalf("browser_act failed after displayless desktop error: %v", okRes.Content)
	}
}

func TestInvalidAndMissingArguments(t *testing.T) {
	t.Parallel()

	cs, _ := connectTestServer(t, cuamcp.Config{
		Browser: &stubBrowser{},
		Desktop: &stubDesktop{},
	})

	// Missing url for open
	res := callTool(t, cs, "browser_tabs", map[string]any{"action": "open"})
	if !res.IsError {
		t.Fatalf("expected IsError=true for open without url")
	}

	// Missing tab_id for activate / close
	for _, action := range []string{"activate", "close"} {
		res = callTool(t, cs, "browser_tabs", map[string]any{"action": action})
		if !res.IsError {
			t.Fatalf("expected IsError=true for %s without tab_id", action)
		}
	}

	// Empty steps for browser_act and screen_act
	for _, tool := range []string{"browser_act", "screen_act"} {
		res = callTool(t, cs, tool, map[string]any{"steps": []any{}})
		if !res.IsError {
			t.Fatalf("expected IsError=true for %s with empty steps", tool)
		}
	}

	// Invalid JSON arguments delivered via raw wire message
	ctx := t.Context()
	server := cuamcp.NewServer(cuamcp.Config{Browser: &stubBrowser{}})
	st, ct := sdk.NewInMemoryTransports()
	ss, err := server.Connect(ctx, st, nil)
	if err != nil {
		t.Fatalf("server.Connect: %v", err)
	}
	t.Cleanup(func() { _ = ss.Close() })

	// Type mismatch inside Arguments triggers json.Unmarshal failure inside handler.
	client := sdk.NewClient(&sdk.Implementation{Name: "raw-client", Version: "0.0.1"}, nil)
	rawCS, err := client.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatalf("client.Connect: %v", err)
	}
	t.Cleanup(func() { _ = rawCS.Close() })

	res = callTool(t, rawCS, "browser_snapshot", json.RawMessage(`{"vision":"not-a-bool"}`))
	if !res.IsError {
		t.Fatalf("expected IsError=true on malformed/type-mismatched JSON arguments")
	}
}

func TestActionsAliasFocusAliasAndScreenActWindowID(t *testing.T) {
	t.Parallel()

	browser := &stubBrowser{
		actResult: cuamcp.BrowserActResult{Completed: 1, Snapshot: cua.Snapshot{ID: "b-snap-2"}},
	}
	desktop := &stubDesktop{
		actResult: cua.ActResult{Completed: 1, Snapshot: cua.Snapshot{ID: "d-snap-2"}},
	}
	cs, _ := connectTestServer(t, cuamcp.Config{Browser: browser, Desktop: desktop})

	// 1. browser_tabs "action": "focus" alias
	res := callTool(t, cs, "browser_tabs", map[string]any{"action": "focus", "tab_id": "t2"})
	if res.IsError || browser.lastActiveID != "t2" {
		t.Fatalf("browser_tabs focus failed: isErr=%v activeID=%q content=%v", res.IsError, browser.lastActiveID, res.Content)
	}
	res = callTool(t, cs, "browser_tabs", map[string]any{"action": "focus"})
	if !res.IsError {
		t.Fatalf("expected IsError=true for focus without tab_id")
	}

	// 2. browser_act accepts "actions" instead of "steps"
	res = callTool(t, cs, "browser_act", map[string]any{
		"tab_id":      "t1",
		"snapshot_id": "b-snap-1",
		"actions": []map[string]any{
			{"kind": "click", "ref": "e3"},
		},
	})
	if res.IsError {
		t.Fatalf("browser_act with actions returned IsError: %v", res.Content)
	}
	if len(browser.lastActSteps) != 1 || browser.lastActSteps[0].Kind != cuamcp.BrowserActClick || browser.lastActSteps[0].Ref != "e3" {
		t.Fatalf("unexpected browser.lastActSteps: %+v", browser.lastActSteps)
	}

	// 3. screen_act accepts "actions" and focuses "window_id" before calling Act
	res = callTool(t, cs, "screen_act", map[string]any{
		"window_id":   "w2",
		"snapshot_id": "d-snap-1",
		"actions": []map[string]any{
			{"kind": "press", "key": "Enter"},
		},
	})
	if res.IsError {
		t.Fatalf("screen_act with actions and window_id returned IsError: %v", res.Content)
	}
	if len(desktop.lastActSteps) != 1 || desktop.lastActSteps[0].Kind != cua.ActPress || desktop.lastActSteps[0].Key != "Enter" {
		t.Fatalf("unexpected desktop.lastActSteps: %+v", desktop.lastActSteps)
	}
	if !slices.Equal(desktop.calls, []string{"focus:w2", "act"}) {
		t.Fatalf("desktop call order = %v, want [focus:w2 act]", desktop.calls)
	}

	// 4. screen_act propagates FocusWindow error without calling Act
	desktop.calls = nil
	desktop.focusErr = errors.New("window w-missing not found")
	res = callTool(t, cs, "screen_act", map[string]any{
		"window_id": "w-missing",
		"actions":   []map[string]any{{"kind": "click", "x": 10, "y": 20}},
	})
	if !res.IsError {
		t.Fatalf("expected IsError=true when FocusWindow fails")
	}
	texts, _ := extractTextsAndImages(res)
	if len(texts) != 1 || !strings.Contains(texts[0], "window w-missing not found") {
		t.Fatalf("unexpected FocusWindow error text: %v", texts)
	}
	if !slices.Equal(desktop.calls, []string{"focus:w-missing"}) {
		t.Fatalf("desktop calls after FocusWindow error = %v, want [focus:w-missing]", desktop.calls)
	}

	// 5. Missing both steps and actions returns IsError=true
	for _, tool := range []string{"browser_act", "screen_act"} {
		res = callTool(t, cs, tool, map[string]any{})
		if !res.IsError {
			t.Fatalf("expected IsError=true for %s without steps or actions", tool)
		}
	}
}

func TestSegregatedActionSchemasAndScreenActRejectsBrowserOnlyKinds(t *testing.T) {
	t.Parallel()

	browser := &stubBrowser{}
	desktop := &stubDesktop{}
	cs, _ := connectTestServer(t, cuamcp.Config{Browser: browser, Desktop: desktop})

	toolsRes, err := cs.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	var browserActSchemaJSON, screenActSchemaJSON string
	for _, tool := range toolsRes.Tools {
		raw, mErr := json.Marshal(tool.InputSchema)
		if mErr != nil {
			t.Fatalf("marshal %s InputSchema: %v", tool.Name, mErr)
		}
		switch tool.Name {
		case "browser_act":
			browserActSchemaJSON = string(raw)
		case "screen_act":
			screenActSchemaJSON = string(raw)
		}
	}
	if !strings.Contains(browserActSchemaJSON, `"navigate"`) || !strings.Contains(browserActSchemaJSON, `"eval_js"`) {
		t.Fatalf("browser_act schema missing navigate/eval_js: %s", browserActSchemaJSON)
	}
	if strings.Contains(screenActSchemaJSON, `"navigate"`) || strings.Contains(screenActSchemaJSON, `"eval_js"`) {
		t.Fatalf("screen_act schema leaked browser-only actions: %s", screenActSchemaJSON)
	}
	for name, schemaJSON := range map[string]string{
		"browser_act": browserActSchemaJSON,
		"screen_act":  screenActSchemaJSON,
	} {
		if !strings.Contains(schemaJSON, `"to_ref"`) {
			t.Fatalf("%s schema missing to_ref: %s", name, schemaJSON)
		}
		if !strings.Contains(schemaJSON, `"wait"`) || !strings.Contains(schemaJSON, `"wait_settle"`) {
			t.Fatalf("%s schema missing wait/wait_settle: %s", name, schemaJSON)
		}
		if !strings.Contains(schemaJSON, "fixed timed delay") || !strings.Contains(schemaJSON, "dynamic UI stabilization") {
			t.Fatalf("%s schema missing description distinguishing wait vs wait_settle: %s", name, schemaJSON)
		}
	}

	// Verify both browser_act and screen_act accept drag with to_ref under additionalProperties: false.
	browser.actResult = cuamcp.BrowserActResult{Completed: 1, Snapshot: cua.Snapshot{ID: "b-drag"}}
	bDragRes := callTool(t, cs, "browser_act", map[string]any{
		"steps": []map[string]any{{"kind": "drag", "ref": "@e1", "to_ref": "@e2"}},
	})
	if bDragRes.IsError || len(browser.lastActSteps) != 1 || browser.lastActSteps[0].ToRef != "@e2" {
		t.Fatalf("browser_act drag to_ref failed: isErr=%v steps=%+v", bDragRes.IsError, browser.lastActSteps)
	}

	desktop.actResult = cua.ActResult{Completed: 1, Snapshot: cua.Snapshot{ID: "d-drag"}}
	sDragRes := callTool(t, cs, "screen_act", map[string]any{
		"steps": []map[string]any{{"kind": "drag", "ref": "@e1", "to_ref": "@e2"}},
	})
	if sDragRes.IsError || len(desktop.lastActSteps) != 1 || desktop.lastActSteps[0].ToRef != "@e2" {
		t.Fatalf("screen_act drag to_ref failed: isErr=%v steps=%+v", sDragRes.IsError, desktop.lastActSteps)
	}

	// Verify both browser_act and screen_act accept explicit "wait" with timeout_ms.
	browser.actResult = cuamcp.BrowserActResult{Completed: 1, Snapshot: cua.Snapshot{ID: "b-wait"}}
	bWaitRes := callTool(t, cs, "browser_act", map[string]any{
		"steps": []map[string]any{{"kind": "wait", "timeout_ms": 250}},
	})
	if bWaitRes.IsError || len(browser.lastActSteps) != 1 || browser.lastActSteps[0].Kind != cuamcp.BrowserActWait || browser.lastActSteps[0].TimeoutMs != 250 {
		t.Fatalf("browser_act wait failed: isErr=%v steps=%+v", bWaitRes.IsError, browser.lastActSteps)
	}

	desktop.actResult = cua.ActResult{Completed: 1, Snapshot: cua.Snapshot{ID: "d-wait"}}
	sWaitRes := callTool(t, cs, "screen_act", map[string]any{
		"steps": []map[string]any{{"kind": "wait", "timeout_ms": 250}},
	})
	if sWaitRes.IsError || len(desktop.lastActSteps) != 1 || desktop.lastActSteps[0].Kind != cua.ActWait || desktop.lastActSteps[0].TimeoutMs != 250 {
		t.Fatalf("screen_act wait failed: isErr=%v steps=%+v", sWaitRes.IsError, desktop.lastActSteps)
	}
	desktop.calls = nil

	// Verify raw wire call bypassing client schema validation still rejects browser-only kinds before FocusWindow or Act.
	for _, badKind := range []string{"navigate", "eval_js", "bogus"} {
		res := callTool(t, cs, "screen_act", json.RawMessage(`{"window_id":"w1","steps":[{"kind":"`+badKind+`"}]}`))
		if !res.IsError {
			t.Fatalf("expected screen_act to reject kind %q", badKind)
		}
	}
	if len(desktop.calls) != 0 {
		t.Fatalf("expected zero FocusWindow/Act calls on invalid screen_act kinds, got %v", desktop.calls)
	}

	closeRes := callTool(t, cs, "screen_windows", map[string]any{
		"action":    "close",
		"window_id": "0x200",
	})
	if closeRes.IsError || !slices.Equal(desktop.calls, []string{"close:0x200"}) {
		t.Fatalf("screen_windows(action=close) failed: isErr=%v calls=%v", closeRes.IsError, desktop.calls)
	}
}
