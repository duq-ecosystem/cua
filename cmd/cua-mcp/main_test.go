package main

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/duq-ecosystem/cua"
	"github.com/duq-ecosystem/cua/desktop"
	cuamcp "github.com/duq-ecosystem/cua/mcp"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

type mockDesktopDriver struct {
	mu           sync.Mutex
	windows      []desktop.Window
	lastFocusID  string
	lastSnapOpts desktop.SnapshotOptions
	snapResult   cua.Snapshot
	lastActSnap  string
	lastActSteps []cua.Action
	lastActVis   bool
	actResult    cua.ActResult
	closeCalls   atomic.Int32
}

func (m *mockDesktopDriver) Windows(_ context.Context) ([]desktop.Window, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.windows), nil
}

func (m *mockDesktopDriver) FocusWindow(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.lastFocusID = id
	return nil
}

func (m *mockDesktopDriver) CloseWindow(_ context.Context, _ string) error {
	return nil
}

func (m *mockDesktopDriver) Snapshot(_ context.Context, opts desktop.SnapshotOptions) (cua.Snapshot, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.lastSnapOpts = opts
	return m.snapResult, nil
}

func (m *mockDesktopDriver) Act(_ context.Context, snapshotID string, steps []cua.Action, vision bool, _ cua.Hooks) (cua.ActResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.lastActSnap = snapshotID
	m.lastActSteps = slices.Clone(steps)
	m.lastActVis = vision
	return m.actResult, nil
}

func (m *mockDesktopDriver) CursorPos() (int, int, bool) {
	return 0, 0, false
}

func (m *mockDesktopDriver) Close() error {
	m.closeCalls.Add(1)
	return nil
}

type mockBrowserBackend struct {
	mu   sync.Mutex
	tabs []cuamcp.Tab
	snap cua.Snapshot
	act  cuamcp.BrowserActResult
}

func (b *mockBrowserBackend) Tabs(_ context.Context) ([]cuamcp.Tab, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.tabs), nil
}

func (b *mockBrowserBackend) OpenTab(_ context.Context, rawURL string) (cuamcp.Tab, error) {
	return cuamcp.Tab{ID: "t-new", URL: rawURL, Title: "New", Active: true}, nil
}

func (b *mockBrowserBackend) ActivateTab(_ context.Context, _ string) error {
	return nil
}

func (b *mockBrowserBackend) CloseTab(_ context.Context, _ string) error {
	return nil
}

func (b *mockBrowserBackend) Snapshot(_ context.Context, _ cuamcp.BrowserSnapshotOptions) (cua.Snapshot, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.snap, nil
}

func (b *mockBrowserBackend) Act(_ context.Context, _, _ string, _ []cuamcp.BrowserAction, _ bool, _ cuamcp.BrowserHooks) (cuamcp.BrowserActResult, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.act, nil
}

func connectInMemory(t *testing.T, server *sdk.Server) *sdk.ClientSession {
	t.Helper()
	ctx := t.Context()
	st, ct := sdk.NewInMemoryTransports()
	ss, err := server.Connect(ctx, st, nil)
	if err != nil {
		t.Fatalf("server.Connect: %v", err)
	}
	t.Cleanup(func() { _ = ss.Close() })

	client := sdk.NewClient(&sdk.Implementation{Name: "test-client", Version: "0.0.1"}, nil)
	cs, err := client.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatalf("client.Connect: %v", err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return cs
}

func listToolNames(t *testing.T, cs *sdk.ClientSession) []string {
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
		t.Fatalf("CallTool(%q): %v", name, err)
	}
	return res
}

func TestParseFlags(t *testing.T) {
	t.Parallel()

	t.Run("defaults", func(t *testing.T) {
		t.Parallel()
		cfg, err := parseFlags(nil)
		if err != nil {
			t.Fatalf("parseFlags(nil): %v", err)
		}
		want := cliConfig{
			browser:     true,
			desktop:     true,
			headless:    true,
			browserMode: "managed",
		}
		if cfg != want {
			t.Fatalf("got %+v, want %+v", cfg, want)
		}
	})

	t.Run("explicit_all", func(t *testing.T) {
		t.Parallel()
		cfg, err := parseFlags([]string{
			"--browser=false",
			"--desktop=false",
			"--headless=false",
			"--browser-mode=attach",
			"--cdp-endpoint=http://127.0.0.1:9222",
			"--user-data-dir=/tmp/cua-profile",
			"--state-dir=/tmp/cua-state",
			"--version",
		})
		if err != nil {
			t.Fatalf("parseFlags explicit: %v", err)
		}
		want := cliConfig{
			browser:     false,
			desktop:     false,
			headless:    false,
			browserMode: "attach",
			cdpEndpoint: "http://127.0.0.1:9222",
			userDataDir: "/tmp/cua-profile",
			stateDir:    "/tmp/cua-state",
			version:     true,
		}
		if cfg != want {
			t.Fatalf("got %+v, want %+v", cfg, want)
		}
	})

	t.Run("invalid_browser_mode", func(t *testing.T) {
		t.Parallel()
		_, err := parseFlags([]string{"--browser-mode=invalid"})
		if err == nil {
			t.Fatal("expected error for invalid --browser-mode")
		}
		if !strings.Contains(err.Error(), "browser-mode") || !strings.Contains(err.Error(), "invalid") {
			t.Fatalf("unexpected error message: %v", err)
		}
	})

	t.Run("domain_selection_and_browser_mode_inference", func(t *testing.T) {
		t.Parallel()

		cases := []struct {
			name string
			args []string
			want cliConfig
		}{
			{
				name: "browser_only",
				args: []string{"--browser"},
				want: cliConfig{
					browser:     true,
					desktop:     false,
					headless:    true,
					browserMode: "managed",
				},
			},
			{
				name: "browser_mode_auto",
				args: []string{"--browser", "--browser-mode=auto", "--headless=false"},
				want: cliConfig{
					browser:     true,
					desktop:     false,
					headless:    false,
					browserMode: "auto",
				},
			},
			{
				name: "desktop_only",
				args: []string{"--desktop"},
				want: cliConfig{
					browser:     false,
					desktop:     true,
					headless:    true,
					browserMode: "managed",
				},
			},
			{
				name: "desktop_false_keeps_browser",
				args: []string{"--desktop=false"},
				want: cliConfig{
					browser:     true,
					desktop:     false,
					headless:    true,
					browserMode: "managed",
				},
			},
			{
				name: "browser_false_keeps_desktop",
				args: []string{"--browser=false"},
				want: cliConfig{
					browser:     false,
					desktop:     true,
					headless:    true,
					browserMode: "managed",
				},
			},
			{
				name: "both_explicit",
				args: []string{"--browser", "--desktop"},
				want: cliConfig{
					browser:     true,
					desktop:     true,
					headless:    true,
					browserMode: "managed",
				},
			},
			{
				name: "cdp_endpoint_infers_attach",
				args: []string{"--cdp-endpoint=ws://127.0.0.1:9222/devtools/browser/123"},
				want: cliConfig{
					browser:     true,
					desktop:     true,
					headless:    true,
					browserMode: "attach",
					cdpEndpoint: "ws://127.0.0.1:9222/devtools/browser/123",
				},
			},
			{
				name: "explicit_managed_overrides_cdp_inference",
				args: []string{"--browser-mode=managed", "--cdp-endpoint=ws://127.0.0.1:9222/devtools/browser/123"},
				want: cliConfig{
					browser:     true,
					desktop:     true,
					headless:    true,
					browserMode: "managed",
					cdpEndpoint: "ws://127.0.0.1:9222/devtools/browser/123",
				},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				cfg, err := parseFlags(tc.args)
				if err != nil {
					t.Fatalf("parseFlags(%v): %v", tc.args, err)
				}
				if cfg != tc.want {
					t.Fatalf("parseFlags(%v) = %+v, want %+v", tc.args, cfg, tc.want)
				}
			})
		}
	})
}

func TestRunVersionFlag(t *testing.T) {
	t.Parallel()

	var stdout, stderr bytes.Buffer
	err := run(t.Context(), []string{"--version"}, &stdout, &stderr, nil, serverDeps{})
	if err != nil {
		t.Fatalf("run(--version): %v", err)
	}
	if stderr.Len() != 0 {
		t.Fatalf("unexpected stderr: %q", stderr.String())
	}
	wantPrefix := "cua-mcp "
	got := stdout.String()
	if !strings.HasPrefix(got, wantPrefix) || !strings.HasSuffix(got, "\n") {
		t.Fatalf("version output = %q, want prefix %q and trailing newline", got, wantPrefix)
	}
	if strings.TrimSpace(strings.TrimPrefix(got, wantPrefix)) == "" {
		t.Fatalf("missing version value in %q", got)
	}
}

func TestBuildServerDisplaylessDesktop(t *testing.T) {
	t.Parallel()

	displaylessEnv := func(key string) (string, bool) {
		switch key {
		case "DISPLAY", "WAYLAND_DISPLAY":
			return "", true
		default:
			return "", false
		}
	}

	cfg, err := parseFlags(nil)
	if err != nil {
		t.Fatalf("parseFlags: %v", err)
	}
	server, cleanup, err := buildServer(cfg, serverDeps{env: displaylessEnv})
	if err != nil {
		t.Fatalf("buildServer: %v", err)
	}
	t.Cleanup(func() {
		if cerr := cleanup(); cerr != nil {
			t.Errorf("cleanup: %v", cerr)
		}
	})

	cs := connectInMemory(t, server)
	gotTools := listToolNames(t, cs)
	wantTools := []string{
		"browser_act", "browser_snapshot", "browser_tabs",
		"screen_act", "screen_snapshot", "screen_windows",
	}
	if !slices.Equal(gotTools, wantTools) {
		t.Fatalf("tools = %v, want %v", gotTools, wantTools)
	}

	res := callTool(t, cs, "screen_windows", map[string]any{})
	if !res.IsError {
		t.Fatal("expected IsError=true on displayless host")
	}
	if len(res.Content) != 1 {
		t.Fatalf("unexpected content length: %d", len(res.Content))
	}
	tc, ok := res.Content[0].(*sdk.TextContent)
	if !ok || !strings.Contains(tc.Text, desktop.ErrNoDisplay.Error()) {
		t.Fatalf("unexpected error content: %#v", res.Content[0])
	}
}

func TestBuildServerMockDesktopDriver(t *testing.T) {
	t.Parallel()

	jpegBytes := []byte{0xff, 0xd8, 0xff, 0xe0, 0x01, 0x02, 0xff, 0xd9}
	mockDrv := &mockDesktopDriver{
		windows: []desktop.Window{
			{
				ID:      "win-1",
				Title:   "Terminal",
				App:     "alacritty",
				Focused: true,
				Monitor: 0,
				Bounds:  cua.Rect{X: 0, Y: 0, W: 1024, H: 768},
			},
		},
		snapResult: cua.Snapshot{
			ID:     "snap-1",
			Title:  "Terminal",
			Width:  400,
			Height: 300,
			JPEG:   jpegBytes,
			Elements: []cua.Element{
				{Ref: "e1", Role: "button", Name: "Run", Bounds: cua.Rect{X: 10, Y: 20, W: 60, H: 24}},
			},
		},
		actResult: cua.ActResult{
			Completed: 1,
			Snapshot: cua.Snapshot{
				ID:       "snap-2",
				Title:    "Terminal",
				Elements: []cua.Element{{Ref: "e2", Role: "textbox", Name: "Prompt"}},
			},
		},
	}

	var openCalls atomic.Int32
	var seenStateDir string
	openFn := func(stateDir string, _ func(string) (string, bool)) (desktop.Driver, error) {
		openCalls.Add(1)
		seenStateDir = stateDir
		return mockDrv, nil
	}

	cfg := cliConfig{
		desktop:  true,
		stateDir: filepath.Join(t.TempDir(), "state"),
	}
	server, cleanup, err := buildServer(cfg, serverDeps{openDesktop: openFn})
	if err != nil {
		t.Fatalf("buildServer: %v", err)
	}

	// Open must be deferred until the first desktop tool invocation.
	if openCalls.Load() != 0 {
		t.Fatalf("expected 0 open calls before tool use, got %d", openCalls.Load())
	}

	cs := connectInMemory(t, server)

	// screen_windows with focus_id
	res := callTool(t, cs, "screen_windows", map[string]any{"focus_id": "win-1"})
	if res.IsError {
		t.Fatalf("screen_windows unexpected error: %v", res.Content)
	}
	if mockDrv.lastFocusID != "win-1" {
		t.Fatalf("FocusWindow got %q, want win-1", mockDrv.lastFocusID)
	}
	winText, ok := res.Content[0].(*sdk.TextContent)
	if !ok || !strings.Contains(winText.Text, `window=win-1 focused=true app="alacritty" title="Terminal"`) {
		t.Fatalf("unexpected screen_windows content: %#v", res.Content[0])
	}

	// screen_snapshot with vision=true and crop
	res = callTool(t, cs, "screen_snapshot", map[string]any{
		"window_id": "win-1",
		"vision":    true,
		"crop":      map[string]any{"x": 10, "y": 20, "w": 400, "h": 300},
		"max_edge":  1000,
	})
	if res.IsError {
		t.Fatalf("screen_snapshot unexpected error: %v", res.Content)
	}
	if mockDrv.lastSnapOpts.Crop == nil || *mockDrv.lastSnapOpts.Crop != (cua.Rect{X: 10, Y: 20, W: 400, H: 300}) {
		t.Fatalf("unexpected crop forwarded: %+v", mockDrv.lastSnapOpts.Crop)
	}
	if !mockDrv.lastSnapOpts.Vision || !mockDrv.lastSnapOpts.Marks || mockDrv.lastSnapOpts.MaxEdge != 1000 {
		t.Fatalf("unexpected snapshot opts: %+v", mockDrv.lastSnapOpts)
	}
	if len(res.Content) != 2 {
		t.Fatalf("expected text + image content, got %d parts", len(res.Content))
	}
	img, ok := res.Content[1].(*sdk.ImageContent)
	if !ok || img.MIMEType != "image/jpeg" || !bytes.Equal(img.Data, jpegBytes) {
		t.Fatalf("unexpected image content: %#v", res.Content[1])
	}

	// screen_act
	res = callTool(t, cs, "screen_act", map[string]any{
		"snapshot_id": "snap-1",
		"steps":       []map[string]any{{"kind": "click", "ref": "e1"}},
	})
	if res.IsError {
		t.Fatalf("screen_act unexpected error: %v", res.Content)
	}
	if mockDrv.lastActSnap != "snap-1" || len(mockDrv.lastActSteps) != 1 || mockDrv.lastActSteps[0].Ref != "e1" {
		t.Fatalf("unexpected act args: snap=%q steps=%+v", mockDrv.lastActSnap, mockDrv.lastActSteps)
	}
	actText, ok := res.Content[0].(*sdk.TextContent)
	if !ok || !strings.Contains(actText.Text, "completed=1") || !strings.Contains(actText.Text, "@e2") {
		t.Fatalf("unexpected screen_act text: %#v", res.Content[0])
	}

	// Lazy Open must have been called exactly once across all calls.
	if openCalls.Load() != 1 {
		t.Fatalf("openCalls = %d, want 1", openCalls.Load())
	}
	if seenStateDir != cfg.stateDir {
		t.Fatalf("stateDir = %q, want %q", seenStateDir, cfg.stateDir)
	}

	// Cleanup must close the cached driver once.
	if err := cleanup(); err != nil {
		t.Fatalf("cleanup: %v", err)
	}
	if mockDrv.closeCalls.Load() != 1 {
		t.Fatalf("driver closeCalls = %d, want 1", mockDrv.closeCalls.Load())
	}
	// Idempotent second close must not re-close driver.
	if err := cleanup(); err != nil {
		t.Fatalf("second cleanup: %v", err)
	}
	if mockDrv.closeCalls.Load() != 1 {
		t.Fatalf("driver closeCalls after second cleanup = %d, want 1", mockDrv.closeCalls.Load())
	}
}

func TestBuildServerInjectedBrowserWithDisplaylessDesktop(t *testing.T) {
	t.Parallel()

	var seenOpts browserOptions
	var browserClosed atomic.Int32
	browser := &mockBrowserBackend{
		tabs: []cuamcp.Tab{
			{ID: "t1", URL: "https://example.com", Title: "Example", Active: true},
		},
		snap: cua.Snapshot{
			ID:       "bs-1",
			Title:    "Example",
			URL:      "https://example.com",
			Elements: []cua.Element{{Ref: "e1", Role: "link", Name: "More"}},
		},
		act: cuamcp.BrowserActResult{
			Completed: 1,
			Snapshot:  cua.Snapshot{ID: "bs-2"},
		},
	}

	cfg, err := parseFlags([]string{
		"--headless=false",
		"--browser-mode=attach",
		"--cdp-endpoint=http://127.0.0.1:9222",
		"--user-data-dir=/tmp/browser-profile",
	})
	if err != nil {
		t.Fatalf("parseFlags: %v", err)
	}

	server, cleanup, err := buildServer(cfg, serverDeps{
		env: func(string) (string, bool) { return "", false },
		browserFactory: func(opts browserOptions) (cuamcp.BrowserBackend, func() error, error) {
			seenOpts = opts
			return browser, func() error {
				browserClosed.Add(1)
				return nil
			}, nil
		},
	})
	if err != nil {
		t.Fatalf("buildServer: %v", err)
	}
	t.Cleanup(func() {
		if cerr := cleanup(); cerr != nil {
			t.Errorf("cleanup: %v", cerr)
		}
		if browserClosed.Load() != 1 {
			t.Errorf("browserClosed = %d, want 1", browserClosed.Load())
		}
	})

	wantOpts := browserOptions{
		Mode:        "attach",
		Headless:    false,
		CDPEndpoint: "http://127.0.0.1:9222",
		UserDataDir: "/tmp/browser-profile",
	}
	if seenOpts != wantOpts {
		t.Fatalf("browserOptions = %+v, want %+v", seenOpts, wantOpts)
	}

	cs := connectInMemory(t, server)
	gotTools := listToolNames(t, cs)
	wantTools := []string{
		"browser_act", "browser_snapshot", "browser_tabs",
		"screen_act", "screen_snapshot", "screen_windows",
	}
	if !slices.Equal(gotTools, wantTools) {
		t.Fatalf("tools = %v, want %v", gotTools, wantTools)
	}

	// Browser tools succeed.
	res := callTool(t, cs, "browser_tabs", map[string]any{})
	if res.IsError {
		t.Fatalf("browser_tabs unexpected error: %v", res.Content)
	}
	tabText, ok := res.Content[0].(*sdk.TextContent)
	if !ok || !strings.Contains(tabText.Text, "tab=t1 active=true") {
		t.Fatalf("unexpected browser_tabs output: %#v", res.Content[0])
	}

	res = callTool(t, cs, "browser_snapshot", map[string]any{})
	if res.IsError {
		t.Fatalf("browser_snapshot unexpected error: %v", res.Content)
	}

	res = callTool(t, cs, "browser_act", map[string]any{
		"snapshot_id": "bs-1",
		"steps":       []map[string]any{{"kind": "click", "ref": "e1"}},
	})
	if res.IsError {
		t.Fatalf("browser_act unexpected error: %v", res.Content)
	}

	// Displayless desktop tools fail cleanly with ErrNoDisplay as IsError=true.
	for _, tc := range []struct {
		tool string
		args any
	}{
		{"screen_windows", map[string]any{}},
		{"screen_snapshot", map[string]any{}},
		{"screen_act", map[string]any{"steps": []map[string]any{{"kind": "click", "x": 1, "y": 2}}}},
	} {
		screenRes := callTool(t, cs, tc.tool, tc.args)
		if !screenRes.IsError {
			t.Fatalf("%s expected IsError=true on displayless host", tc.tool)
		}
		txt, ok := screenRes.Content[0].(*sdk.TextContent)
		if !ok || !strings.Contains(txt.Text, desktop.ErrNoDisplay.Error()) {
			t.Fatalf("%s unexpected error: %#v", tc.tool, screenRes.Content[0])
		}
	}

	// Verify browserFactory error propagation.
	wantErr := errors.New("boom")
	if _, _, err := buildServer(cfg, serverDeps{
		browserFactory: func(browserOptions) (cuamcp.BrowserBackend, func() error, error) {
			return nil, nil, wantErr
		},
	}); !errors.Is(err, wantErr) {
		t.Fatalf("expected browserFactory error %v, got %v", wantErr, err)
	}
}

func TestBuildServerLiveHeadlessBrowserMCP(t *testing.T) {
	t.Parallel()

	hasChrome := false
	for _, candidate := range []string{"/usr/bin/google-chrome", "google-chrome", "google-chrome-stable", "chrome", "chromium", "chromium-browser"} {
		if _, err := exec.LookPath(candidate); err == nil {
			hasChrome = true
			break
		}
	}
	if !hasChrome {
		if os.Getenv("CI") != "" {
			t.Fatal("Chrome binary required in CI for live cua-mcp browser test")
		}
		t.Skip("no local Chrome binary found")
	}

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<!doctype html><html><head><title>MCP Live</title></head><body>` +
			`<button id="btn" onclick="document.getElementById('out').textContent='clicked'">Launch</button>` +
			`<p id="out">idle</p></body></html>`))
	}))
	t.Cleanup(ts.Close)

	cfg, err := parseFlags([]string{"--browser", "--headless", "--user-data-dir=" + filepath.Join(t.TempDir(), "profile")})
	if err != nil {
		t.Fatalf("parseFlags: %v", err)
	}
	server, cleanup, err := buildServer(cfg, serverDeps{})
	if err != nil {
		t.Fatalf("buildServer: %v", err)
	}
	t.Cleanup(func() {
		if cerr := cleanup(); cerr != nil {
			t.Errorf("cleanup: %v", cerr)
		}
	})

	cs := connectInMemory(t, server)
	if got := listToolNames(t, cs); !slices.Equal(got, []string{"browser_act", "browser_snapshot", "browser_tabs"}) {
		t.Fatalf("tools = %v, want browser-only tools", got)
	}

	openRes := callTool(t, cs, "browser_tabs", map[string]any{"action": "open", "url": ts.URL})
	if openRes.IsError {
		t.Fatalf("browser_tabs(open) error: %v", openRes.Content)
	}

	snapRes := callTool(t, cs, "browser_snapshot", map[string]any{"vision": true})
	if snapRes.IsError || len(snapRes.Content) != 2 {
		t.Fatalf("browser_snapshot(vision=true) unexpected result: isError=%v parts=%d", snapRes.IsError, len(snapRes.Content))
	}
	snapTxt, ok := snapRes.Content[0].(*sdk.TextContent)
	if !ok || !strings.Contains(snapTxt.Text, `"Launch"`) {
		t.Fatalf("expected Launch button in snapshot text, got %#v", snapRes.Content[0])
	}
	imgPart, ok := snapRes.Content[1].(*sdk.ImageContent)
	if !ok || imgPart.MIMEType != "image/jpeg" || len(imgPart.Data) < 100 {
		t.Fatalf("expected JPEG ImageContent, got %#v", snapRes.Content[1])
	}

	actRes := callTool(t, cs, "browser_act", map[string]any{
		"actions": []map[string]any{
			{"kind": "click", "ref": "@e1"},
			{"kind": "eval_js", "text": "document.getElementById('out').textContent"},
		},
	})
	if actRes.IsError {
		t.Fatalf("browser_act error: %v", actRes.Content)
	}
	actTxt, ok := actRes.Content[0].(*sdk.TextContent)
	if !ok || !strings.Contains(actTxt.Text, "clicked") {
		t.Fatalf("expected eval_js output 'clicked', got %q", actTxt.Text)
	}
}
