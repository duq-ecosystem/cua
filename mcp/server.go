// Package mcp exposes browser and desktop automation capabilities as a Model Context Protocol (MCP) server.
//
// Callers provide decoupled [BrowserBackend] and/or [DesktopBackend] implementations in [Config]
// and pass the resulting [*sdk.Server] to any MCP transport. Tools are registered conditionally
// based on which backends are non-nil, and domain or execution errors are returned as tool
// results with IsError set rather than failing the underlying JSON-RPC transport.
package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/duq-ecosystem/cua"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	// DefaultServerName is the implementation name advertised by NewServer when Config.Name is empty.
	DefaultServerName = "cua-mcp"

	// DefaultServerVersion is the implementation version advertised by NewServer when Config.Version is empty.
	DefaultServerVersion = "0.4.5"
)

// Tab describes a single open browser tab returned by a [BrowserBackend].
type Tab struct {
	// ID is the backend-assigned identifier for the tab.
	ID string `json:"id"`
	// URL is the current location loaded in the tab.
	URL string `json:"url"`
	// Title is the current document title of the tab.
	Title string `json:"title"`
	// Active reports whether this tab is currently selected.
	Active bool `json:"active"`
}

// BrowserSnapshotOptions configures a [BrowserBackend.Snapshot] capture.
type BrowserSnapshotOptions struct {
	// TabID targets a specific tab; when empty, the backend captures the active tab.
	TabID string `json:"tab_id,omitempty"`
	// Vision requests a JPEG screenshot alongside the accessibility element tree.
	Vision bool `json:"vision,omitempty"`
	// Marks controls whether Set-of-Marks element annotations are drawn onto the screenshot.
	Marks bool `json:"marks,omitempty"`
	// MaxEdge bounds the longest pixel dimension of the returned screenshot when positive.
	MaxEdge int `json:"max_edge,omitempty"`
}

// BrowserActionKind identifies one browser interaction primitive (the 12 universal GUI primitives plus navigate and eval_js).
type BrowserActionKind string

const (
	BrowserActClick       BrowserActionKind = BrowserActionKind(cua.ActClick)
	BrowserActDoubleClick BrowserActionKind = BrowserActionKind(cua.ActDoubleClick)
	BrowserActRightClick  BrowserActionKind = BrowserActionKind(cua.ActRightClick)
	BrowserActHover       BrowserActionKind = BrowserActionKind(cua.ActHover)
	BrowserActFill        BrowserActionKind = BrowserActionKind(cua.ActFill)
	BrowserActType        BrowserActionKind = BrowserActionKind(cua.ActType)
	BrowserActPress       BrowserActionKind = BrowserActionKind(cua.ActPress)
	BrowserActSelect      BrowserActionKind = BrowserActionKind(cua.ActSelect)
	BrowserActScroll      BrowserActionKind = BrowserActionKind(cua.ActScroll)
	BrowserActDrag        BrowserActionKind = BrowserActionKind(cua.ActDrag)
	BrowserActNavigate    BrowserActionKind = "navigate"
	BrowserActEvalJS      BrowserActionKind = "eval_js"
	BrowserActWait        BrowserActionKind = BrowserActionKind(cua.ActWait)
	BrowserActWaitSettle  BrowserActionKind = BrowserActionKind(cua.ActWaitSettle)
)

// Valid reports whether k is one of the 14 supported browser action primitives.
func (k BrowserActionKind) Valid() bool {
	if cua.ActionKind(k).Valid() {
		return true
	}
	return k == BrowserActNavigate || k == BrowserActEvalJS
}

// BrowserAction describes one step inside a batched [BrowserBackend.Act] call.
type BrowserAction struct {
	Kind      BrowserActionKind `json:"kind"`
	Ref       string            `json:"ref,omitempty"`
	X         int               `json:"x,omitempty"`
	Y         int               `json:"y,omitempty"`
	ToRef     string            `json:"to_ref,omitempty"`
	ToX       int               `json:"to_x,omitempty"`
	ToY       int               `json:"to_y,omitempty"`
	Text      string            `json:"text,omitempty"`
	Key       string            `json:"key,omitempty"`
	DeltaX    int               `json:"delta_x,omitempty"`
	DeltaY    int               `json:"delta_y,omitempty"`
	TimeoutMs int               `json:"timeout_ms,omitempty"`
}

// BrowserHooks connects optional step observation and human-takeover interruption callbacks to a browser Act batch.
type BrowserHooks struct {
	OnStep          func(index int, act BrowserAction, bounds *cua.Rect)
	ShouldInterrupt func() (reason string, stop bool)
}

// BrowserActResult reports the outcome of a batched [BrowserBackend.Act] execution, including optional eval_js output.
type BrowserActResult struct {
	Completed       int          `json:"completed"`
	Interrupted     bool         `json:"interrupted,omitempty"`
	InterruptReason string       `json:"interrupt_reason,omitempty"`
	EvalOutput      string       `json:"eval_output,omitempty"`
	Snapshot        cua.Snapshot `json:"snapshot"`
}

// BrowserBackend defines the browser automation operations surfaced by the MCP browser tools.
type BrowserBackend interface {
	// Tabs returns all currently open browser tabs.
	Tabs(ctx context.Context) ([]Tab, error)
	// OpenTab opens a new browser tab navigated to rawURL and returns its metadata.
	OpenTab(ctx context.Context, rawURL string) (Tab, error)
	// ActivateTab focuses the browser tab identified by tabID.
	ActivateTab(ctx context.Context, tabID string) error
	// CloseTab closes the browser tab identified by tabID.
	CloseTab(ctx context.Context, tabID string) error
	// Snapshot captures the structural and optional visual state of a browser tab.
	Snapshot(ctx context.Context, opts BrowserSnapshotOptions) (cua.Snapshot, error)
	// Act executes a batch of browser actions against snapshotID and returns the refreshed state.
	Act(ctx context.Context, tabID, snapshotID string, steps []BrowserAction, vision bool, hooks BrowserHooks) (BrowserActResult, error)
}

// Window describes a single graphical desktop window returned by a [DesktopBackend].
type Window struct {
	// ID is the backend-assigned identifier for the window.
	ID string `json:"id"`
	// Title is the window title bar text.
	Title string `json:"title"`
	// App is the owning application or process name, if known.
	App string `json:"app,omitempty"`
	// Focused reports whether this window currently holds input focus.
	Focused bool `json:"focused,omitempty"`
	// Monitor is the zero-based display index hosting the window.
	Monitor int `json:"monitor,omitempty"`
	// Bounds is the window rectangle in logical screen coordinates.
	Bounds cua.Rect `json:"bounds"`
}

// DesktopSnapshotOptions configures a [DesktopBackend.Snapshot] capture.
type DesktopSnapshotOptions struct {
	// WindowID restricts capture to a specific window when supported; empty captures the desktop.
	WindowID string `json:"window_id,omitempty"`
	// Vision requests a JPEG screenshot alongside the accessibility element tree.
	Vision bool `json:"vision,omitempty"`
	// Marks controls whether Set-of-Marks element annotations are drawn onto the screenshot.
	Marks bool `json:"marks,omitempty"`
	// Crop optionally restricts the captured region to a screen rectangle.
	Crop *cua.Rect `json:"crop,omitempty"`
	// MaxEdge bounds the longest pixel dimension of the returned screenshot when positive.
	MaxEdge int `json:"max_edge,omitempty"`
}

// DesktopBackend defines the desktop automation operations surfaced by the MCP screen tools.
type DesktopBackend interface {
	// Windows returns the open graphical windows known to the desktop session.
	Windows(ctx context.Context) ([]Window, error)
	// FocusWindow raises and focuses the window identified by id.
	FocusWindow(ctx context.Context, id string) error
	// CloseWindow requests graceful window closure for the window identified by id.
	CloseWindow(ctx context.Context, id string) error
	// Snapshot captures the structural and optional visual state of the desktop or a window.
	Snapshot(ctx context.Context, opts DesktopSnapshotOptions) (cua.Snapshot, error)
	// Act executes a batch of universal desktop GUI actions against snapshotID and returns the refreshed state.
	Act(ctx context.Context, snapshotID string, steps []cua.Action, vision bool, hooks cua.Hooks) (cua.ActResult, error)
}

// Config configures an MCP server constructed by [NewServer].
type Config struct {
	// Name overrides [DefaultServerName] in the MCP implementation metadata.
	Name string
	// Version overrides [DefaultServerVersion] in the MCP implementation metadata.
	Version string
	// Browser enables the browser_tabs, browser_snapshot, and browser_act tools when non-nil.
	Browser BrowserBackend
	// Desktop enables the screen_windows, screen_snapshot, and screen_act tools when non-nil.
	Desktop DesktopBackend
}

// NewServer constructs an MCP server wired with the browser and/or desktop tools
// corresponding to the non-nil backends in cfg.
func NewServer(cfg Config) *sdk.Server {
	name := cfg.Name
	if name == "" {
		name = DefaultServerName
	}
	version := cfg.Version
	if version == "" {
		version = DefaultServerVersion
	}

	server := sdk.NewServer(&sdk.Implementation{
		Name:    name,
		Version: version,
	}, nil)

	if cfg.Browser != nil {
		registerBrowserTools(server, cfg.Browser)
	}
	if cfg.Desktop != nil {
		registerDesktopTools(server, cfg.Desktop)
	}

	return server
}

func registerBrowserTools(server *sdk.Server, backend BrowserBackend) {
	server.AddTool(&sdk.Tool{
		Name:        "browser_tabs",
		Description: "List, open, activate, or close browser tabs.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"action": map[string]any{
					"type":        "string",
					"enum":        []string{"list", "open", "activate", "focus", "close"},
					"description": "Tab operation to perform (defaults to list, or open when url is provided).",
				},
				"url": map[string]any{
					"type":        "string",
					"description": "URL to open when action is open.",
				},
				"tab_id": map[string]any{
					"type":        "string",
					"description": "Target tab identifier when action is activate, focus, or close.",
				},
			},
			"additionalProperties": false,
		},
	}, handleBrowserTabs(backend))

	server.AddTool(&sdk.Tool{
		Name:        "browser_snapshot",
		Description: "Capture an accessibility snapshot and optional JPEG screenshot of a browser tab.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"tab_id": map[string]any{
					"type":        "string",
					"description": "Optional tab identifier (defaults to the active tab).",
				},
				"vision": map[string]any{
					"type":        "boolean",
					"description": "Include a JPEG screenshot alongside the element index.",
				},
				"marks": map[string]any{
					"type":        "boolean",
					"description": "Draw Set-of-Marks element annotations on the screenshot (defaults to true when vision is true).",
				},
				"max_edge": map[string]any{
					"type":        "integer",
					"minimum":     1,
					"description": "Maximum pixel dimension along the longest edge of the screenshot.",
				},
			},
			"additionalProperties": false,
		},
	}, handleBrowserSnapshot(backend))

	server.AddTool(&sdk.Tool{
		Name:        "browser_act",
		Description: "Execute a batch of browser UI actions and return the refreshed snapshot.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"tab_id": map[string]any{
					"type":        "string",
					"description": "Optional target tab identifier.",
				},
				"snapshot_id": map[string]any{
					"type":        "string",
					"description": "Snapshot identifier that element refs in steps refer to.",
				},
				"steps": map[string]any{
					"type":        "array",
					"minItems":    1,
					"items":       browserActionStepSchema(),
					"description": "Ordered sequence of browser actions to execute.",
				},
				"actions": map[string]any{
					"type":        "array",
					"minItems":    1,
					"items":       browserActionStepSchema(),
					"description": "Alias for steps: ordered sequence of browser actions to execute.",
				},
				"vision": map[string]any{
					"type":        "boolean",
					"description": "Include a post-action JPEG screenshot in the result.",
				},
			},
			"additionalProperties": false,
		},
	}, handleBrowserAct(backend))
}

func registerDesktopTools(server *sdk.Server, backend DesktopBackend) {
	server.AddTool(&sdk.Tool{
		Name:        "screen_windows",
		Description: "List open desktop windows, optionally focusing or closing a window first.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"action": map[string]any{
					"type":        "string",
					"enum":        []string{"list", "focus", "close"},
					"description": "Window operation to perform (defaults to list).",
				},
				"focus_id": map[string]any{
					"type":        "string",
					"description": "Window identifier to focus before listing windows.",
				},
				"close_id": map[string]any{
					"type":        "string",
					"description": "Window identifier to close gracefully before listing windows.",
				},
				"window_id": map[string]any{
					"type":        "string",
					"description": "Alias for focus_id or close_id when action is focus or close.",
				},
			},
			"additionalProperties": false,
		},
	}, handleScreenWindows(backend))

	server.AddTool(&sdk.Tool{
		Name:        "screen_snapshot",
		Description: "Capture an accessibility snapshot and optional JPEG screenshot of the desktop or a window.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"window_id": map[string]any{
					"type":        "string",
					"description": "Optional window identifier to capture.",
				},
				"vision": map[string]any{
					"type":        "boolean",
					"description": "Include a JPEG screenshot alongside the element index.",
				},
				"marks": map[string]any{
					"type":        "boolean",
					"description": "Draw Set-of-Marks element annotations on the screenshot (defaults to true when vision is true).",
				},
				"crop": rectSchema("Optional crop rectangle in logical screen pixels."),
				"max_edge": map[string]any{
					"type":        "integer",
					"minimum":     1,
					"description": "Maximum pixel dimension along the longest edge of the screenshot.",
				},
			},
			"additionalProperties": false,
		},
	}, handleScreenSnapshot(backend))

	server.AddTool(&sdk.Tool{
		Name:        "screen_act",
		Description: "Execute a batch of desktop UI actions and return the refreshed snapshot.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"window_id": map[string]any{
					"type":        "string",
					"description": "Optional window identifier to focus before executing actions.",
				},
				"snapshot_id": map[string]any{
					"type":        "string",
					"description": "Snapshot identifier that element refs in steps refer to.",
				},
				"steps": map[string]any{
					"type":        "array",
					"minItems":    1,
					"items":       desktopActionStepSchema(),
					"description": "Ordered sequence of desktop GUI actions to execute.",
				},
				"actions": map[string]any{
					"type":        "array",
					"minItems":    1,
					"items":       desktopActionStepSchema(),
					"description": "Alias for steps: ordered sequence of desktop GUI actions to execute.",
				},
				"vision": map[string]any{
					"type":        "boolean",
					"description": "Include a post-action JPEG screenshot in the result.",
				},
			},
			"additionalProperties": false,
		},
	}, handleScreenAct(backend))
}

func browserActionStepSchema() map[string]any {
	return actionStepSchemaWithKinds(browserActionKinds())
}

func desktopActionStepSchema() map[string]any {
	return actionStepSchemaWithKinds(screenActionKinds())
}

func browserActionKinds() []string {
	return []string{
		string(BrowserActClick),
		string(BrowserActDoubleClick),
		string(BrowserActRightClick),
		string(BrowserActHover),
		string(BrowserActFill),
		string(BrowserActType),
		string(BrowserActPress),
		string(BrowserActSelect),
		string(BrowserActScroll),
		string(BrowserActDrag),
		string(BrowserActNavigate),
		string(BrowserActEvalJS),
		string(BrowserActWait),
		string(BrowserActWaitSettle),
	}
}

func screenActionKinds() []string {
	return []string{
		string(cua.ActClick),
		string(cua.ActDoubleClick),
		string(cua.ActRightClick),
		string(cua.ActHover),
		string(cua.ActFill),
		string(cua.ActType),
		string(cua.ActPress),
		string(cua.ActSelect),
		string(cua.ActScroll),
		string(cua.ActDrag),
		string(cua.ActWait),
		string(cua.ActWaitSettle),
	}
}

func actionStepSchemaWithKinds(kinds []string) map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"kind": map[string]any{
				"type":        "string",
				"enum":        kinds,
				"description": `Action primitive to execute. Use "wait" for a fixed timed delay of timeout_ms milliseconds, and "wait_settle" for dynamic UI stabilization that returns early once the UI settles (up to timeout_ms).`,
			},
			"ref":     map[string]any{"type": "string"},
			"to_ref":  map[string]any{"type": "string"},
			"x":       map[string]any{"type": "integer"},
			"y":       map[string]any{"type": "integer"},
			"to_x":    map[string]any{"type": "integer"},
			"to_y":    map[string]any{"type": "integer"},
			"text":    map[string]any{"type": "string"},
			"key":     map[string]any{"type": "string"},
			"delta_x": map[string]any{"type": "integer"},
			"delta_y": map[string]any{"type": "integer"},
			"timeout_ms": map[string]any{
				"type":        "integer",
				"description": `Fixed delay in milliseconds for "wait" (defaults to 1000), or maximum stabilization budget in milliseconds for "wait_settle".`,
			},
		},
		"required":             []string{"kind"},
		"additionalProperties": false,
	}
}

func rectSchema(description string) map[string]any {
	return map[string]any{
		"type":        "object",
		"description": description,
		"properties": map[string]any{
			"x": map[string]any{"type": "integer"},
			"y": map[string]any{"type": "integer"},
			"w": map[string]any{"type": "integer"},
			"h": map[string]any{"type": "integer"},
		},
		"required":             []string{"x", "y", "w", "h"},
		"additionalProperties": false,
	}
}

type browserTabsArgs struct {
	Action string `json:"action"`
	URL    string `json:"url"`
	TabID  string `json:"tab_id"`
}

func handleBrowserTabs(backend BrowserBackend) sdk.ToolHandler {
	return func(ctx context.Context, req *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
		var args browserTabsArgs
		if err := decodeArgs(req, &args); err != nil {
			return errorResult(err), nil
		}

		action := strings.TrimSpace(args.Action)
		if action == "" {
			if strings.TrimSpace(args.URL) != "" {
				action = "open"
			} else {
				action = "list"
			}
		}

		switch action {
		case "list":
			tabs, err := backend.Tabs(ctx)
			if err != nil {
				return errorResult(err), nil
			}
			return textResult(formatTabs(tabs)), nil
		case "open":
			if strings.TrimSpace(args.URL) == "" {
				return errorResult(fmt.Errorf("browser_tabs: url is required when action is open")), nil
			}
			tab, err := backend.OpenTab(ctx, args.URL)
			if err != nil {
				return errorResult(err), nil
			}
			return textResult(formatTab(tab)), nil
		case "activate", "focus":
			if strings.TrimSpace(args.TabID) == "" {
				return errorResult(fmt.Errorf("browser_tabs: tab_id is required when action is %s", action)), nil
			}
			if err := backend.ActivateTab(ctx, args.TabID); err != nil {
				return errorResult(err), nil
			}
			return textResult(fmt.Sprintf("activated tab=%s", args.TabID)), nil
		case "close":
			if strings.TrimSpace(args.TabID) == "" {
				return errorResult(fmt.Errorf("browser_tabs: tab_id is required when action is close")), nil
			}
			if err := backend.CloseTab(ctx, args.TabID); err != nil {
				return errorResult(err), nil
			}
			return textResult(fmt.Sprintf("closed tab=%s", args.TabID)), nil
		default:
			return errorResult(fmt.Errorf("browser_tabs: unknown action %q", action)), nil
		}
	}
}

type browserSnapshotArgs struct {
	TabID   string `json:"tab_id"`
	Vision  bool   `json:"vision"`
	Marks   *bool  `json:"marks"`
	MaxEdge int    `json:"max_edge"`
}

func handleBrowserSnapshot(backend BrowserBackend) sdk.ToolHandler {
	return func(ctx context.Context, req *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
		var args browserSnapshotArgs
		if err := decodeArgs(req, &args); err != nil {
			return errorResult(err), nil
		}

		snap, err := backend.Snapshot(ctx, BrowserSnapshotOptions{
			TabID:   args.TabID,
			Vision:  args.Vision,
			Marks:   resolveMarks(args.Vision, args.Marks),
			MaxEdge: args.MaxEdge,
		})
		if err != nil {
			return errorResult(err), nil
		}

		return snapshotResult(snap, args.Vision), nil
	}
}

type browserActArgs struct {
	TabID      string          `json:"tab_id"`
	SnapshotID string          `json:"snapshot_id"`
	Steps      []BrowserAction `json:"steps"`
	Actions    []BrowserAction `json:"actions"`
	Vision     bool            `json:"vision"`
}

func handleBrowserAct(backend BrowserBackend) sdk.ToolHandler {
	return func(ctx context.Context, req *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
		var args browserActArgs
		if err := decodeArgs(req, &args); err != nil {
			return errorResult(err), nil
		}
		steps := args.Steps
		if len(steps) == 0 {
			steps = args.Actions
		}
		if len(steps) == 0 {
			return errorResult(fmt.Errorf("browser_act: steps or actions must contain at least one action")), nil
		}
		for i, s := range steps {
			if !s.Kind.Valid() {
				return errorResult(fmt.Errorf("browser_act: unsupported action kind %q at step %d", s.Kind, i)), nil
			}
		}

		res, err := backend.Act(ctx, args.TabID, args.SnapshotID, steps, args.Vision, BrowserHooks{})
		return formatActToolResult(res.Completed, res.Interrupted, res.InterruptReason, res.EvalOutput, res.Snapshot, args.Vision, err), nil
	}
}

type screenWindowsArgs struct {
	Action   string `json:"action"`
	FocusID  string `json:"focus_id"`
	CloseID  string `json:"close_id"`
	WindowID string `json:"window_id"`
}

func handleScreenWindows(backend DesktopBackend) sdk.ToolHandler {
	return func(ctx context.Context, req *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
		var args screenWindowsArgs
		if err := decodeArgs(req, &args); err != nil {
			return errorResult(err), nil
		}

		action := strings.TrimSpace(args.Action)
		focusID := strings.TrimSpace(args.FocusID)
		closeID := strings.TrimSpace(args.CloseID)
		if focusID == "" && action == "focus" {
			focusID = strings.TrimSpace(args.WindowID)
		}
		if closeID == "" && action == "close" {
			closeID = strings.TrimSpace(args.WindowID)
		}

		switch action {
		case "", "list":
		case "focus":
			if focusID == "" {
				return errorResult(fmt.Errorf("screen_windows: focus_id or window_id is required when action is focus")), nil
			}
		case "close":
			if closeID == "" {
				return errorResult(fmt.Errorf("screen_windows: close_id or window_id is required when action is close")), nil
			}
		default:
			return errorResult(fmt.Errorf("screen_windows: unknown action %q", action)), nil
		}

		if closeID != "" {
			if err := backend.CloseWindow(ctx, closeID); err != nil {
				return errorResult(err), nil
			}
		}
		if focusID != "" {
			if err := backend.FocusWindow(ctx, focusID); err != nil {
				return errorResult(err), nil
			}
		}

		windows, err := backend.Windows(ctx)
		if err != nil {
			return errorResult(err), nil
		}
		return textResult(formatWindows(windows)), nil
	}
}

type screenSnapshotArgs struct {
	WindowID string    `json:"window_id"`
	Vision   bool      `json:"vision"`
	Marks    *bool     `json:"marks"`
	Crop     *cua.Rect `json:"crop"`
	MaxEdge  int       `json:"max_edge"`
}

func handleScreenSnapshot(backend DesktopBackend) sdk.ToolHandler {
	return func(ctx context.Context, req *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
		var args screenSnapshotArgs
		if err := decodeArgs(req, &args); err != nil {
			return errorResult(err), nil
		}

		snap, err := backend.Snapshot(ctx, DesktopSnapshotOptions{
			WindowID: args.WindowID,
			Vision:   args.Vision,
			Marks:    resolveMarks(args.Vision, args.Marks),
			Crop:     args.Crop,
			MaxEdge:  args.MaxEdge,
		})
		if err != nil {
			return errorResult(err), nil
		}

		return snapshotResult(snap, args.Vision), nil
	}
}

type screenActArgs struct {
	WindowID   string       `json:"window_id"`
	SnapshotID string       `json:"snapshot_id"`
	Steps      []cua.Action `json:"steps"`
	Actions    []cua.Action `json:"actions"`
	Vision     bool         `json:"vision"`
}

func handleScreenAct(backend DesktopBackend) sdk.ToolHandler {
	return func(ctx context.Context, req *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
		var args screenActArgs
		if err := decodeArgs(req, &args); err != nil {
			return errorResult(err), nil
		}
		steps := args.Steps
		if len(steps) == 0 {
			steps = args.Actions
		}
		if len(steps) == 0 {
			return errorResult(fmt.Errorf("screen_act: steps or actions must contain at least one action")), nil
		}
		for i, s := range steps {
			if !s.Kind.Valid() {
				return errorResult(fmt.Errorf("screen_act: unsupported desktop action kind %q at step %d", s.Kind, i)), nil
			}
		}
		if wid := strings.TrimSpace(args.WindowID); wid != "" {
			if err := backend.FocusWindow(ctx, wid); err != nil {
				return errorResult(err), nil
			}
		}

		res, err := backend.Act(ctx, args.SnapshotID, steps, args.Vision, cua.Hooks{})
		return formatActToolResult(res.Completed, res.Interrupted, res.InterruptReason, "", res.Snapshot, args.Vision, err), nil
	}
}

func decodeArgs(req *sdk.CallToolRequest, dst any) error {
	if req == nil || req.Params == nil {
		return nil
	}
	raw := bytes.TrimSpace(req.Params.Arguments)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return nil
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		return fmt.Errorf("invalid arguments: %w", err)
	}
	return nil
}

func resolveMarks(vision bool, explicit *bool) bool {
	if explicit != nil {
		return *explicit
	}
	return vision
}

func textResult(text string) *sdk.CallToolResult {
	return &sdk.CallToolResult{
		Content: []sdk.Content{
			&sdk.TextContent{Text: text},
		},
	}
}

func errorResult(err error) *sdk.CallToolResult {
	return &sdk.CallToolResult{
		IsError: true,
		Content: []sdk.Content{
			&sdk.TextContent{Text: err.Error()},
		},
	}
}

func snapshotResult(snap cua.Snapshot, vision bool) *sdk.CallToolResult {
	content := []sdk.Content{
		&sdk.TextContent{Text: snap.Text()},
	}
	if vision && len(snap.JPEG) > 0 {
		content = append(content, &sdk.ImageContent{
			MIMEType: "image/jpeg",
			Data:     snap.JPEG,
		})
	}
	return &sdk.CallToolResult{Content: content}
}

func formatActToolResult(completed int, interrupted bool, interruptReason, evalOutput string, snap cua.Snapshot, vision bool, err error) *sdk.CallToolResult {
	var b strings.Builder
	fmt.Fprintf(&b, "completed=%d", completed)
	if interrupted {
		fmt.Fprintf(&b, " interrupted=true reason=%q", interruptReason)
	}
	if evalOutput != "" {
		fmt.Fprintf(&b, " eval_output=%q", evalOutput)
	}
	if err != nil {
		fmt.Fprintf(&b, " error=%q", err.Error())
	}
	if snap.ID != "" || len(snap.Elements) > 0 {
		if snapText := snap.Text(); snapText != "" {
			b.WriteByte('\n')
			b.WriteString(snapText)
		}
	}

	content := []sdk.Content{
		&sdk.TextContent{Text: b.String()},
	}
	if vision && len(snap.JPEG) > 0 {
		content = append(content, &sdk.ImageContent{
			MIMEType: "image/jpeg",
			Data:     snap.JPEG,
		})
	}
	return &sdk.CallToolResult{
		IsError: err != nil,
		Content: content,
	}
}

func formatTab(t Tab) string {
	return fmt.Sprintf("tab=%s active=%t title=%q url=%s", t.ID, t.Active, t.Title, t.URL)
}

func formatTabs(tabs []Tab) string {
	if len(tabs) == 0 {
		return "no open tabs"
	}
	var b strings.Builder
	for i, t := range tabs {
		if i > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(formatTab(t))
	}
	return b.String()
}

func formatWindows(windows []Window) string {
	if len(windows) == 0 {
		return "no open windows"
	}
	var b strings.Builder
	for i, w := range windows {
		if i > 0 {
			b.WriteByte('\n')
		}
		fmt.Fprintf(
			&b,
			"window=%s focused=%t app=%q title=%q monitor=%d bounds=(%d,%d %dx%d)",
			w.ID, w.Focused, w.App, w.Title, w.Monitor, w.Bounds.X, w.Bounds.Y, w.Bounds.W, w.Bounds.H,
		)
	}
	return b.String()
}
