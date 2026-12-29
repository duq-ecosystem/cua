# CUA — Computer-Use Automation for Go & MCP

[![CI](https://github.com/duq-ecosystem/cua/actions/workflows/ci.yaml/badge.svg)](https://github.com/duq-ecosystem/cua/actions/workflows/ci.yaml) [![Go Reference](https://pkg.go.dev/badge/github.com/duq-ecosystem/cua.svg)](https://pkg.go.dev/github.com/duq-ecosystem/cua) [![Go 1.26+](https://img.shields.io/badge/go-1.26%2B-00ADD8?logo=go)](https://github.com/duq-ecosystem/cua/blob/master/go.mod) [![License: Apache-2.0](https://img.shields.io/badge/license-Apache--2.0-blue.svg)](https://github.com/duq-ecosystem/cua/blob/master/LICENSE)

**CUA** is a standalone, pure-Go (`CGO_ENABLED=0`) library and Model Context Protocol (MCP) server for browser and desktop computer-use automation. It replaces brittle pixel-only guessing and bloated raw HTML dumps with compact accessibility trees, deterministic Set-of-Marks visual overlays, and batched, interruptible action execution.

## Key Features

- **Low-token pruned accessibility trees (`@e1..@eN`)**: Extracts only interactive and semantic nodes with roles, names, values, states, and logical pixel bounds—cutting prompt token overhead dramatically compared to raw DOM dumps.
- **Pure-Go Set-of-Marks (`RenderMarks`)**: Draws crisp bounding boxes and `@eN` labels onto screenshots using an embedded 5×7 bitmap font (`CGO_ENABLED=0`), requiring zero external font files or C libraries.
- **Single-round-trip batched actions (`Act`)**: Executes multi-step sequences (`fill`, `click`, `press`, `wait_settle`, etc.) in one call with event-driven DOM/lifecycle settle synchronization.
- **Automatic stale-ref protection**: Detects SPA re-renders or DOM drift against the snapshot ID before acting and returns a fresh post-failure `Snapshot` so agents recover immediately.
- **Human-takeover hooks (`Hooks`)**: Supports `OnStep` telemetry and `ShouldInterrupt` callbacks (including automatic cursor-drift detection on desktop) so a human operator can reclaim control mid-batch.
- **Dual deployment**: Embed directly as a Go SDK (`cua`, `cua/browser`, `cua/desktop`, `cua/mcp`) or run as a standalone single-binary stdio MCP server (`cmd/cua-mcp`).

## Architecture

```mermaid
flowchart TD
    Clients["AI Agents / MCP Clients & Go Host Applications"]
    MCP["cmd/cua-mcp & cua/mcp (MCP Server & Tool Registry)"]
    Core["Core cua (Snapshot, @e1..@eN, RenderMarks Set-of-Marks, batched Act + Hooks)"]
    Browser["cua/browser (CDP Managed & Attach DevToolsActivePort, AXTree pruning, event-driven WaitSettle)"]
    Desktop["cua/desktop (CGO_ENABLED=0 Linux Wayland/X11 AT-SPI2 & XDG Portals, Windows UIAutomation & Win32/DXGI, cursor-drift human takeover)"]

    Clients --> MCP
    Clients --> Core
    MCP --> Core
    Core --> Browser
    Core --> Desktop
```

## Mode 1: Embedded Go SDK

Install the module:

```bash
go get github.com/duq-ecosystem/cua
```

### Packages

| Package | Purpose |
|---|---|
| `github.com/duq-ecosystem/cua` | Core `Snapshot`, `Element`, `Action`, `ActResult`, `Hooks`, and `RenderMarks` Set-of-Marks renderer. |
| `github.com/duq-ecosystem/cua/browser` | Chromium CDP engine (`ModeManaged` & `ModeAttach`), AXTree pruning, and event-driven `WaitSettle`. |
| `github.com/duq-ecosystem/cua/desktop` | Native `CGO_ENABLED=0` Linux (Wayland/X11) and Windows desktop automation with cursor-drift takeover. |
| `github.com/duq-ecosystem/cua/mcp` | Embeddable MCP server registering `browser_*` and `screen_*` tools over any transport. |

### Browser Automation Example

```go
package main

import (
	"context"
	"fmt"
	"log"

	"github.com/duq-ecosystem/cua"
	"github.com/duq-ecosystem/cua/browser"
)

func main() {
	ctx := context.Background()

	eng := browser.New(browser.Config{
		Mode:     browser.ModeManaged,
		Headless: true,
	})
	defer eng.Close()

	// Or attach to an already-running Chrome session via DevToolsActivePort:
	// wsURL, err := browser.ReadDevToolsEndpoint(profileDir)
	// eng := browser.New(browser.Config{Mode: browser.ModeAttach, CDPEndpoint: wsURL})

	tab, err := eng.OpenTab(ctx, "https://example.com")
	if err != nil {
		log.Fatal(err)
	}

	snap, err := eng.Snapshot(ctx, browser.SnapshotOptions{
		TabID:   tab.ID,
		Vision:  true,
		Marks:   true,
		MaxEdge: 1280,
	})
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(snap.Text())

	res, err := eng.Act(ctx, tab.ID, snap.ID, []cua.Action{
		{Kind: cua.ActFill, Ref: "e1", Text: "hello"},
		{Kind: cua.ActClick, Ref: "e2"},
		{Kind: cua.ActWaitSettle, TimeoutMs: 1500},
	}, true, cua.Hooks{
		OnStep: func(index int, act cua.Action, bounds *cua.Rect) {
			log.Printf("step %d: %s ref=%s", index, act.Kind, act.Ref)
		},
		ShouldInterrupt: func() (string, bool) {
			return "", false
		},
	})
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("completed=%d interrupted=%v\n", res.Completed, res.Interrupted)
}
```

### Desktop Automation & Direct `RenderMarks`

The `cua/desktop` package mirrors the same `Snapshot` and batched `Act` contract for native OS windows—listing visible windows, reading native accessibility trees (`AT-SPI2` on Linux, `UIAutomation` on Windows), capturing scaled screenshots with Set-of-Marks overlays, and aborting batches automatically if cursor drift indicates a human operator took over the mouse.

When building custom pipelines, call `cua.RenderMarks` directly to annotate any `image.Image` with `@eN` tags and encode a size-bounded JPEG:

```go
jpegBytes, width, height, err := cua.RenderMarks(img, elems, 1280, 80)
```

## Mode 2: Standalone Single-Binary MCP Server (`cmd/cua-mcp`)

Build and install the zero-CGO binary:

```bash
CGO_ENABLED=0 go install github.com/duq-ecosystem/cua/cmd/cua-mcp@latest
```

### Client Configurations

#### Claude Code (`.mcp.json` or `~/.claude.json`)

```json
{
  "mcpServers": {
    "cua": {
      "command": "cua-mcp",
      "args": ["--browser", "--headless"]
    }
  }
}
```

#### Cursor (`~/.cursor/mcp.json`)

```json
{
  "mcpServers": {
    "cua": {
      "command": "cua-mcp",
      "args": ["--browser", "--desktop"]
    }
  }
}
```

#### Antigravity (`mcp_config.json`)

```json
{
  "mcpServers": {
    "cua": {
      "command": "cua-mcp",
      "args": ["--browser", "--desktop", "--state-dir", "/tmp/cua-state"]
    }
  }
}
```

#### Generic MCP Host (stdio with custom flags)

```json
{
  "mcpServers": {
    "cua": {
      "command": "/usr/local/bin/cua-mcp",
      "args": [
        "--browser",
        "--user-data-dir", "/path/to/chrome-profile",
        "--cdp-endpoint", "ws://127.0.0.1:9222/devtools/browser/...",
        "--state-dir", "/path/to/cua-state"
      ]
    }
  }
}
```

### CLI Flags Reference

| Flag | Description |
|---|---|
| `--browser` | Enable `browser_*` MCP tools. |
| `--desktop` | Enable `screen_*` MCP desktop/screen tools. |
| `--headless` | Run managed Chromium/Chrome in headless mode. |
| `--cdp-endpoint` | Explicit CDP `ws://` or `http://` endpoint for attach mode. |
| `--user-data-dir` | Chrome profile directory for managed mode or `DevToolsActivePort` attach discovery. |
| `--state-dir` | Directory for temporary screenshot artifacts and state. |
| `--version` | Print version information and exit. |

### MCP Tool Reference

| Tool | Purpose | Key Parameters | Return Payload |
|---|---|---|---|
| `browser_tabs` | List, open, focus, or close browser tabs. | `action` (`list`, `open`, `focus`, `close`), `tab_id`, `url` | Active tab list, tab IDs, titles, and URLs. |
| `browser_snapshot` | Capture a pruned AXTree and optional Set-of-Marks image of a tab. | `tab_id`, `vision`, `marks`, `max_edge` | `snapshot_id`, compact `@e1..@eN` element index, and optional JPEG image. |
| `browser_act` | Execute a batch of browser actions against a snapshot. | `tab_id`, `snapshot_id`, `actions[]`, `vision` | `completed` count, interruption state, `eval_output`, and refreshed post-action `Snapshot`. |
| `screen_windows` | Enumerate visible desktop windows and bounds. | Optional filter parameters | List of window IDs, titles, application names, and bounds. |
| `screen_snapshot` | Capture a native accessibility snapshot and optional Set-of-Marks screen image. | `window_id`, `vision`, `marks`, `max_edge` | `snapshot_id`, `@e1..@eN` native UI element tree, and optional JPEG image. |
| `screen_act` | Execute batched mouse/keyboard/window actions on the desktop. | `window_id`, `snapshot_id`, `actions[]`, `vision` | `completed` count, human-takeover interruption status, and refreshed `Snapshot`. |

## Platform Prerequisites

### Chrome / Chromium Attach Mode (Chrome 144+)

To attach `cua` to an existing, logged-in Chrome profile without restarting the browser:
- Open `chrome://inspect/#remote-debugging` in Chrome 144+ and enable remote debugging so Chrome writes `<user-data-dir>/DevToolsActivePort`, then pass `--user-data-dir` (or `browser.ReadDevToolsEndpoint(profileDir)` in Go).
- Alternatively, launch Chrome/Chromium with `--remote-debugging-port=9222` and pass `--cdp-endpoint http://127.0.0.1:9222`.

### Linux Desktop (`CGO_ENABLED=0`)

- **Wayland**: Requires `xdg-desktop-portal` with ScreenCast and RemoteDesktop portals available, plus an active `AT-SPI2` accessibility session bus (`org.a11y.Bus`).
- **X11**: Requires an active `AT-SPI2` accessibility bus for native UI element inspection alongside X11 screen capture and input injection.

### Windows Desktop (`CGO_ENABLED=0`)

- **Windows 10 / 11**: Uses native `UIAutomation` COM APIs and Win32/DXGI capture and input primitives with zero CGO.
- **UIPI (User Interface Privilege Isolation)**: Standard non-elevated processes cannot inject synthetic mouse or keyboard input into windows running with Administrator privileges; run `cua` at the matching privilege level when automating elevated applications.

## License

Licensed under the [Apache License, Version 2.0](LICENSE).
