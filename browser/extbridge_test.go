package browser

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestWriteExtensionAndDeterministicID(t *testing.T) {
	t.Parallel()

	extID := ExtensionID()
	if len(extID) != 32 {
		t.Fatalf("ExtensionID() = %q (len %d), want 32 chars", extID, len(extID))
	}
	for i, ch := range extID {
		if ch < 'a' || ch > 'p' {
			t.Fatalf("ExtensionID()[%d] = %q, want 'a'..'p'", i, ch)
		}
	}

	dirDefault := t.TempDir()
	gotID1, err := WriteExtension(dirDefault)
	if err != nil {
		t.Fatalf("WriteExtension: %v", err)
	}
	if gotID1 != extID {
		t.Fatalf("WriteExtension ID = %q, want %q", gotID1, extID)
	}

	manifestRaw, err := os.ReadFile(filepath.Join(dirDefault, "manifest.json"))
	if err != nil {
		t.Fatalf("read manifest.json: %v", err)
	}
	var manifest struct {
		ManifestVersion int      `json:"manifest_version"`
		Name            string   `json:"name"`
		ShortName       string   `json:"short_name"`
		Key             string   `json:"key"`
		Permissions     []string `json:"permissions"`
		HostPermissions []string `json:"host_permissions"`
		Background      struct {
			ServiceWorker string `json:"service_worker"`
			Type          string `json:"type"`
		} `json:"background"`
	}
	if err := json.Unmarshal(manifestRaw, &manifest); err != nil {
		t.Fatalf("unmarshal manifest.json: %v", err)
	}
	if manifest.ManifestVersion != 3 {
		t.Fatalf("manifest_version = %d, want 3", manifest.ManifestVersion)
	}
	if manifest.Background.ServiceWorker != "service_worker.js" || manifest.Background.Type != "module" {
		t.Fatalf("background = %+v", manifest.Background)
	}
	recomputed, err := computeExtensionIDFromKey(manifest.Key)
	if err != nil || recomputed != extID {
		t.Fatalf("recomputed ID = (%q, %v), want %q", recomputed, err, extID)
	}

	wantPerms := []string{"tabs", "tabGroups", "debugger", "nativeMessaging", "alarms", "storage"}
	for _, wp := range wantPerms {
		found := false
		for _, p := range manifest.Permissions {
			if p == wp {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("missing permission %q in %v", wp, manifest.Permissions)
		}
	}
	if len(manifest.HostPermissions) != 1 || manifest.HostPermissions[0] != "<all_urls>" {
		t.Fatalf("host_permissions = %v, want [<all_urls>]", manifest.HostPermissions)
	}

	for _, size := range []int{16, 32, 48, 128} {
		iconPath := filepath.Join(dirDefault, "icons", fmt.Sprintf("icon-%d.png", size))
		f, err := os.Open(iconPath)
		if err != nil {
			t.Fatalf("open %s: %v", iconPath, err)
		}
		img, decErr := png.Decode(f)
		_ = f.Close()
		if decErr != nil {
			t.Fatalf("decode PNG %s: %v", iconPath, decErr)
		}
		if img.Bounds().Dx() != size || img.Bounds().Dy() != size {
			t.Fatalf("icon-%d.png bounds = %v, want %dx%d", size, img.Bounds(), size, size)
		}
	}

	if swRaw, err := os.ReadFile(filepath.Join(dirDefault, "service_worker.js")); err != nil || !strings.Contains(string(swRaw), "chrome.tabGroups.update") {
		t.Fatalf("service_worker.js missing or incomplete: err=%v", err)
	}

	// Custom branding preserves the exact deterministic ExtensionID.
	dirCustom := t.TempDir()
	gotID2, err := WriteExtensionWithConfig(dirCustom, ExtensionConfig{
		Name:       "Agent Browser Bridge",
		ShortName:  "Agent",
		NativeHost: "com.example.agent_browser",
		GroupTitle: "Agent",
		GroupColor: "#F59E0B",
	})
	if err != nil {
		t.Fatalf("WriteExtensionWithConfig: %v", err)
	}
	if gotID2 != extID {
		t.Fatalf("WriteExtensionWithConfig ID = %q, want %q", gotID2, extID)
	}
	cfgRaw, err := os.ReadFile(filepath.Join(dirCustom, "bridge_config.json"))
	if err != nil {
		t.Fatalf("read bridge_config.json: %v", err)
	}
	var bcfg extensionBridgeFileConfig
	if err := json.Unmarshal(cfgRaw, &bcfg); err != nil {
		t.Fatalf("unmarshal bridge_config.json: %v", err)
	}
	if bcfg.NativeHost != "com.example.agent_browser" || bcfg.GroupTitle != "Agent" || bcfg.GroupColor != "orange" {
		t.Fatalf("bridge_config.json = %+v", bcfg)
	}

	if _, err := WriteExtension(""); err == nil {
		t.Fatal("expected error for empty extension directory")
	}
}

func TestMapTabGroupColor(t *testing.T) {
	t.Parallel()

	cases := []struct {
		in   string
		want string
	}{
		{"#F59E0B", "orange"},
		{"#f97316", "orange"},
		{"orange", "orange"},
		{"  BLUE ", "blue"},
		{"#FACC15", "yellow"},
		{"#22C55E", "green"},
		{"#06B6D4", "cyan"},
		{"#3B82F6", "blue"},
		{"#A855F7", "purple"},
		{"#EC4899", "pink"},
		{"#EF4444", "red"},
		{"#6B7280", "grey"},
		{"#888", "grey"},
		{"", "orange"},
		{"not-a-color", "orange"},
	}
	for _, tc := range cases {
		if got := MapTabGroupColor(tc.in); got != tc.want {
			t.Errorf("MapTabGroupColor(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestNativeMessagingInstallAndStdioLoop(t *testing.T) {
	t.Parallel()

	for _, goos := range []string{"linux", "darwin", "windows"} {
		t.Run(goos, func(t *testing.T) {
			t.Parallel()
			stateDir := t.TempDir()
			cfgDir := t.TempDir()
			paths, err := InstallNativeMessagingHosts(NativeHostOptions{
				HostName:            "com.example.cua_browser",
				Description:         "Browser Bridge Host",
				StateDir:            stateDir,
				CommandPath:         "/opt/app/runner",
				CommandArgs:         []string{"browser-bridge"},
				ExtensionIDs:        []string{ExtensionID()},
				GOOS:                goos,
				ConfigDir:           cfgDir,
				SkipWindowsRegistry: true,
			})
			if err != nil {
				t.Fatalf("InstallNativeMessagingHosts(%s): %v", goos, err)
			}
			wantCount := 4
			if goos == "windows" {
				wantCount = 1
			}
			if len(paths) != wantCount {
				t.Fatalf("len(paths) = %d, want %d: %v", len(paths), wantCount, paths)
			}
			raw, err := os.ReadFile(paths[0])
			if err != nil {
				t.Fatalf("read manifest %s: %v", paths[0], err)
			}
			var m nativeMessagingManifest
			if err := json.Unmarshal(raw, &m); err != nil {
				t.Fatalf("unmarshal manifest: %v", err)
			}
			if m.Name != "com.example.cua_browser" || m.Type != "stdio" || len(m.AllowedOrigins) != 1 ||
				m.AllowedOrigins[0] != "chrome-extension://"+ExtensionID()+"/" {
				t.Fatalf("manifest = %+v", m)
			}
			if _, err := os.Stat(m.Path); err != nil {
				t.Fatalf("launcher %s missing: %v", m.Path, err)
			}
		})
	}

	// Test ServeNativeMessaging before and after ExtensionBridge starts and restarts.
	stateDir := t.TempDir()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	doneCh := make(chan error, 1)
	go func() {
		doneCh <- ServeNativeMessaging(ctx, stateDir, inR, outW)
	}()

	sendAndRead := func(msgType string) nativeMessagingResponse {
		t.Helper()
		reqBytes, _ := json.Marshal(map[string]string{"type": msgType})
		frame := make([]byte, 4+len(reqBytes))
		binary.LittleEndian.PutUint32(frame[:4], uint32(len(reqBytes)))
		copy(frame[4:], reqBytes)
		if _, err := inW.Write(frame); err != nil {
			t.Fatalf("write native frame: %v", err)
		}
		raw, err := readNativeFrame(outR)
		if err != nil {
			t.Fatalf("read native response: %v", err)
		}
		var resp nativeMessagingResponse
		if err := json.Unmarshal(raw, &resp); err != nil {
			t.Fatalf("decode native response: %v", err)
		}
		return resp
	}

	if resp := sendAndRead("hello"); resp.Type != "bridge_offline" {
		t.Fatalf("before bridge start: got %+v, want bridge_offline", resp)
	}

	br1, err := NewExtensionBridge(ExtensionBridgeConfig{
		StateDir:   stateDir,
		GroupTitle: "Agent",
		GroupColor: "#F59E0B",
	})
	if err != nil {
		t.Fatalf("NewExtensionBridge 1: %v", err)
	}
	resp1 := sendAndRead("hello")
	if resp1.Type != "bridge_endpoint" || resp1.WSURL != br1.ExtensionWSURL() || resp1.GroupTitle != "Agent" || resp1.GroupColor != "orange" {
		t.Fatalf("after bridge 1 start: got %+v, want wsURL=%q", resp1, br1.ExtensionWSURL())
	}
	_ = br1.Close()

	if resp := sendAndRead("ping"); resp.Type != "bridge_offline" {
		t.Fatalf("after bridge 1 close: got %+v, want bridge_offline", resp)
	}

	// Simulate daemon restart on a new port/token while the same native host process stays open.
	br2, err := NewExtensionBridge(ExtensionBridgeConfig{
		StateDir:   stateDir,
		GroupTitle: "Agent",
		GroupColor: "#F59E0B",
	})
	if err != nil {
		t.Fatalf("NewExtensionBridge 2: %v", err)
	}
	defer func() { _ = br2.Close() }()

	resp2 := sendAndRead("hello")
	if resp2.Type != "bridge_endpoint" || resp2.WSURL != br2.ExtensionWSURL() || resp2.WSURL == resp1.WSURL {
		t.Fatalf("after bridge 2 restart: got %+v (prev=%q)", resp2, resp1.WSURL)
	}

	_ = inW.Close()
	if err := <-doneCh; err != nil {
		t.Fatalf("ServeNativeMessaging exit error: %v", err)
	}
}

type mockTabState struct {
	id         int
	url        string
	title      string
	active     bool
	groupTitle string
	groupColor string
}

type mockExtensionPeer struct {
	t   *testing.T
	ws  *wsConn
	ctx context.Context

	mu         sync.Mutex
	groupTitle string
	groupColor string
	nextTab    int
	nextSess   int
	tabs       map[int]*mockTabState
	sessions   map[string]int
	evalCount  int
	closedTabs []int
}

func startMockExtensionPeer(t *testing.T, wsURL string) *mockExtensionPeer {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	hdr := http.Header{"Origin": []string{"chrome-extension://" + ExtensionID()}}
	ws, err := dialWS(ctx, wsURL, hdr)
	if err != nil {
		t.Fatalf("dialWS extension: %v", err)
	}
	t.Cleanup(func() { _ = ws.Close() })

	p := &mockExtensionPeer{
		t:          t,
		ws:         ws,
		ctx:        ctx,
		groupTitle: "CUA",
		groupColor: "orange",
		nextTab:    100,
		tabs: map[int]*mockTabState{
			1: {id: 1, url: "https://personal.example/", title: "Personal Tab", active: true},
		},
		sessions: make(map[string]int),
	}
	go p.loop()
	return p
}

func (p *mockExtensionPeer) send(v any) {
	raw, err := json.Marshal(v)
	if err != nil {
		return
	}
	_ = p.ws.WriteText(raw)
}

func (p *mockExtensionPeer) loop() {
	for {
		raw, err := p.ws.ReadText()
		if err != nil {
			return
		}
		var req struct {
			ID        *int64          `json:"id"`
			SessionID string          `json:"sessionId"`
			Method    string          `json:"method"`
			Params    json.RawMessage `json:"params"`
		}
		if err := json.Unmarshal(raw, &req); err != nil || req.Method == "" {
			continue
		}
		res, events := p.handle(req.SessionID, req.Method, req.Params)
		for _, ev := range events {
			p.send(ev)
		}
		if req.ID != nil {
			reply := map[string]any{
				"id":     *req.ID,
				"result": res,
			}
			if req.SessionID != "" {
				reply["sessionId"] = req.SessionID
			}
			p.send(reply)
		}
	}
}

func (p *mockExtensionPeer) handle(sessionID, method string, params json.RawMessage) (any, []map[string]any) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if sessionID == "" {
		switch method {
		case "Bridge.configure":
			var cfg struct {
				GroupTitle string `json:"groupTitle"`
				GroupColor string `json:"groupColor"`
			}
			_ = json.Unmarshal(params, &cfg)
			if cfg.GroupTitle != "" {
				p.groupTitle = cfg.GroupTitle
			}
			if cfg.GroupColor != "" {
				p.groupColor = cfg.GroupColor
			}
			return map[string]any{}, nil
		case "Target.getTargets":
			infos := make([]map[string]any, 0, len(p.tabs))
			for _, tab := range p.tabs {
				if tab.groupTitle == "" {
					continue
				}
				infos = append(infos, map[string]any{
					"targetId": fmt.Sprintf("%d", tab.id),
					"type":     "page",
					"title":    tab.title,
					"url":      tab.url,
					"attached": false,
				})
			}
			return map[string]any{"targetInfos": infos}, nil
		case "Target.setDiscoverTargets":
			return map[string]any{}, nil
		case "Target.createTarget":
			var cp struct {
				URL string `json:"url"`
			}
			_ = json.Unmarshal(params, &cp)
			u := cp.URL
			if u == "" {
				u = "about:blank"
			}
			p.nextTab++
			id := p.nextTab
			for _, t := range p.tabs {
				t.active = false
			}
			p.tabs[id] = &mockTabState{
				id:         id,
				url:        u,
				title:      "New Tab",
				active:     true,
				groupTitle: p.groupTitle,
				groupColor: p.groupColor,
			}
			return map[string]any{"targetId": fmt.Sprintf("%d", id)}, nil
		case "Target.attachToTarget":
			var ap struct {
				TargetID string `json:"targetId"`
			}
			_ = json.Unmarshal(params, &ap)
			var tabID int
			_, _ = fmt.Sscanf(ap.TargetID, "%d", &tabID)
			tab := p.tabs[tabID]
			p.nextSess++
			sid := fmt.Sprintf("mock-sess-%d", p.nextSess)
			p.sessions[sid] = tabID
			ev := map[string]any{
				"method": "Target.attachedToTarget",
				"params": map[string]any{
					"sessionId": sid,
					"targetInfo": map[string]any{
						"targetId": ap.TargetID,
						"type":     "page",
						"title":    tab.title,
						"url":      tab.url,
						"attached": true,
					},
					"waitingForDebugger": false,
				},
			}
			return map[string]any{"sessionId": sid}, []map[string]any{ev}
		case "Target.activateTarget":
			var ap struct {
				TargetID string `json:"targetId"`
			}
			_ = json.Unmarshal(params, &ap)
			for id, t := range p.tabs {
				t.active = fmt.Sprintf("%d", id) == ap.TargetID
			}
			return map[string]any{}, nil
		case "Target.closeTarget":
			var cp struct {
				TargetID string `json:"targetId"`
			}
			_ = json.Unmarshal(params, &cp)
			var tabID int
			_, _ = fmt.Sscanf(cp.TargetID, "%d", &tabID)
			delete(p.tabs, tabID)
			p.closedTabs = append(p.closedTabs, tabID)
			var evs []map[string]any
			for sid, tid := range p.sessions {
				if tid == tabID {
					delete(p.sessions, sid)
					evs = append(evs, map[string]any{
						"method": "Target.detachedFromTarget",
						"params": map[string]any{"sessionId": sid, "targetId": cp.TargetID},
					})
				}
			}
			return map[string]any{"success": true}, evs
		case "Target.detachFromTarget":
			var dp struct {
				SessionID string `json:"sessionId"`
			}
			_ = json.Unmarshal(params, &dp)
			tid := p.sessions[dp.SessionID]
			delete(p.sessions, dp.SessionID)
			ev := map[string]any{
				"method": "Target.detachedFromTarget",
				"params": map[string]any{"sessionId": dp.SessionID, "targetId": fmt.Sprintf("%d", tid)},
			}
			return map[string]any{}, []map[string]any{ev}
		default:
			return map[string]any{}, nil
		}
	}

	tabID := p.sessions[sessionID]
	tab := p.tabs[tabID]
	frameID := fmt.Sprintf("frame-%d", tabID)

	switch method {
	case "Runtime.enable":
		ev := map[string]any{
			"sessionId": sessionID,
			"method":    "Runtime.executionContextCreated",
			"params": map[string]any{
				"context": map[string]any{
					"id":       1,
					"origin":   "https://example.com",
					"name":     "",
					"uniqueId": fmt.Sprintf("uid-%d", tabID),
					"auxData":  map[string]any{"isDefault": true, "type": "default", "frameId": frameID},
				},
			},
		}
		return map[string]any{}, []map[string]any{ev}
	case "Runtime.evaluate":
		var ep struct {
			Expression string `json:"expression"`
		}
		_ = json.Unmarshal(params, &ep)
		p.evalCount++
		switch {
		case ep.Expression == "self":
			return map[string]any{
				"result": map[string]any{"type": "object", "className": "Window"},
			}, nil
		case strings.Contains(ep.Expression, "innerWidth"):
			return map[string]any{
				"result": map[string]any{"type": "object", "value": map[string]any{"w": 1280, "h": 800}},
			}, nil
		case strings.Contains(ep.Expression, "document.location"):
			u := "about:blank"
			if tab != nil {
				u = tab.url
			}
			return map[string]any{
				"result": map[string]any{"type": "string", "value": u},
			}, nil
		case strings.Contains(ep.Expression, "document.title"):
			title := ""
			if tab != nil {
				title = tab.title
			}
			return map[string]any{
				"result": map[string]any{"type": "string", "value": title},
			}, nil
		case ep.Expression == "21 * 2":
			return map[string]any{
				"result": map[string]any{"type": "number", "value": 42, "description": "42"},
			}, nil
		default:
			return map[string]any{
				"result": map[string]any{"type": "undefined"},
			}, nil
		}
	case "Page.enable":
		u := "about:blank"
		if tab != nil {
			u = tab.url
		}
		ev := map[string]any{
			"sessionId": sessionID,
			"method":    "Page.frameNavigated",
			"params": map[string]any{
				"frame": map[string]any{
					"id":                frameID,
					"loaderId":          "loader-0",
					"url":               u,
					"domainAndRegistry": "example.com",
					"securityOrigin":    "https://example.com",
					"mimeType":          "text/html",
				},
			},
		}
		return map[string]any{}, []map[string]any{ev}
	case "Page.getFrameTree":
		u := "about:blank"
		if tab != nil {
			u = tab.url
		}
		return map[string]any{
			"frameTree": map[string]any{
				"frame": map[string]any{
					"id":             frameID,
					"loaderId":       "loader-0",
					"url":            u,
					"securityOrigin": "https://example.com",
					"mimeType":       "text/html",
				},
			},
		}, nil
	case "DOM.getDocument":
		return map[string]any{
			"root": map[string]any{
				"nodeId":        1,
				"backendNodeId": 1,
				"nodeType":      9,
				"nodeName":      "#document",
				"localName":     "",
				"nodeValue":     "",
			},
		}, nil
	case "Page.addScriptToEvaluateOnNewDocument":
		return map[string]any{"identifier": "presence-1"}, nil
	case "Page.navigate":
		var np struct {
			URL string `json:"url"`
		}
		_ = json.Unmarshal(params, &np)
		if tab != nil {
			tab.url = np.URL
			tab.title = "Example Domain"
		}
		loaderID := "loader-nav-1"
		evs := []map[string]any{
			{
				"sessionId": sessionID,
				"method":    "Page.lifecycleEvent",
				"params": map[string]any{
					"frameId":   frameID,
					"loaderId":  loaderID,
					"name":      "init",
					"timestamp": 100.0,
				},
			},
			{
				"sessionId": sessionID,
				"method":    "Page.frameNavigated",
				"params": map[string]any{
					"frame": map[string]any{
						"id":             frameID,
						"loaderId":       loaderID,
						"url":            np.URL,
						"securityOrigin": "https://example.com",
						"mimeType":       "text/html",
					},
				},
			},
			{
				"sessionId": sessionID,
				"method":    "Page.loadEventFired",
				"params":    map[string]any{"timestamp": 101.0},
			},
			{
				"sessionId": sessionID,
				"method":    "Page.frameStoppedLoading",
				"params":    map[string]any{"frameId": frameID},
			},
		}
		return map[string]any{"frameId": frameID, "loaderId": loaderID}, evs
	case "Accessibility.getFullAXTree":
		return map[string]any{
			"nodes": []map[string]any{
				{
					"nodeId":   "ax1",
					"ignored":  false,
					"role":     map[string]any{"type": "role", "value": "RootWebArea"},
					"childIds": []string{"ax2", "ax3"},
				},
				{
					"nodeId":           "ax2",
					"ignored":          false,
					"role":             map[string]any{"type": "role", "value": "heading"},
					"name":             map[string]any{"type": "computedString", "value": "Example Domain"},
					"backendDOMNodeId": 10,
				},
				{
					"nodeId":           "ax3",
					"ignored":          false,
					"role":             map[string]any{"type": "role", "value": "link"},
					"name":             map[string]any{"type": "computedString", "value": "More information..."},
					"backendDOMNodeId": 11,
				},
			},
		}, nil
	case "DOM.getBoxModel":
		return map[string]any{
			"model": map[string]any{
				"content": []float64{20, 40, 220, 40, 220, 80, 20, 80},
				"padding": []float64{20, 40, 220, 40, 220, 80, 20, 80},
				"border":  []float64{20, 40, 220, 40, 220, 80, 20, 80},
				"margin":  []float64{20, 40, 220, 40, 220, 80, 20, 80},
				"width":   200,
				"height":  40,
			},
		}, nil
	default:
		return map[string]any{}, nil
	}
}

func TestExtensionBridgeAuthAndFullCDPRoundTrip(t *testing.T) {
	t.Parallel()

	bridge, err := NewExtensionBridge(ExtensionBridgeConfig{
		GroupTitle:  "InitialGroup",
		GroupColor:  "#3B82F6",
		GracePeriod: 2 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewExtensionBridge: %v", err)
	}
	defer func() { _ = bridge.Close() }()

	// Verify unauthorized token and wrong Origin are rejected.
	badTokURL := strings.Split(bridge.ExtensionWSURL(), "?")[0] + "?token=wrong"
	if _, err := dialWS(context.Background(), badTokURL, nil); err == nil {
		t.Fatal("expected unauthorized error for wrong extension token")
	}
	badOriginHdr := http.Header{"Origin": []string{"https://evil.example"}}
	if _, err := dialWS(context.Background(), bridge.ExtensionWSURL(), badOriginHdr); err == nil {
		t.Fatal("expected forbidden error for evil Origin")
	}

	// Start Engine with empty Mode and Headless=false (which defaults to ModeAuto!),
	// and connect the mock extension slightly after OpenTab starts to exercise the grace window!
	eng := New(Config{
		Headless:        false,
		PresenceLabel:   "AgentTabs",
		PresenceColor:   "#F59E0B",
		ExtensionBridge: bridge,
	})
	defer func() { _ = eng.Close() }()

	var peer *mockExtensionPeer
	var peerReady sync.WaitGroup
	peerReady.Add(1)
	go func() {
		defer peerReady.Done()
		time.Sleep(60 * time.Millisecond)
		peer = startMockExtensionPeer(t, bridge.ExtensionWSURL())
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	tab, err := eng.OpenTab(ctx, "https://example.com")
	peerReady.Wait()
	if err != nil {
		t.Fatalf("OpenTab via ExtensionBridge: %v", err)
	}
	if tab.ID != "101" || tab.URL != "https://example.com" || tab.Title != "Example Domain" {
		t.Fatalf("OpenTab = %+v", tab)
	}

	peer.mu.Lock()
	createdState := peer.tabs[101]
	gotGroupTitle := createdState.groupTitle
	gotGroupColor := createdState.groupColor
	peer.mu.Unlock()
	if gotGroupTitle != "AgentTabs" || gotGroupColor != "orange" {
		t.Fatalf("tab group = (%q, %q), want (\"AgentTabs\", \"orange\")", gotGroupTitle, gotGroupColor)
	}

	snap, err := eng.Snapshot(ctx, SnapshotOptions{TabID: tab.ID})
	if err != nil {
		t.Fatalf("Snapshot via ExtensionBridge: %v", err)
	}
	if len(snap.Elements) != 2 || snap.Elements[0].Name != "Example Domain" || snap.Elements[1].Name != "More information..." {
		t.Fatalf("Snapshot elements = %+v", snap.Elements)
	}

	actRes, err := eng.Act(ctx, tab.ID, snap.ID, []Action{
		{Kind: ActEvalJS, Text: "21 * 2"},
	}, false, Hooks{})
	if err != nil {
		t.Fatalf("Act(eval_js) via ExtensionBridge: %v", err)
	}
	if actRes.Completed != 1 || actRes.EvalOutput != "42" {
		t.Fatalf("Act result = %+v", actRes)
	}

	if err := eng.ActivateTab(ctx, tab.ID); err != nil {
		t.Fatalf("ActivateTab: %v", err)
	}
	tabs, err := eng.Tabs(ctx)
	if err != nil || len(tabs) != 1 || tabs[0].ID != "101" {
		t.Fatalf("Tabs = (%+v, %v), want only agent-managed tab 101 (personal tab hidden)", tabs, err)
	}

	// EndSession on an unopened Engine is a no-op and never launches a browser binary.
	idleEng := New(Config{
		Mode:       ModeManaged,
		BinaryPath: "nonexistent-browser-binary-for-end-session",
		Headless:   true,
	})
	idleEng.EndSession(ctx)
	_ = idleEng.Close()

	// EndSession detaches Target.detachFromTarget (releasing chrome.debugger) while leaving tab 101 open in the group,
	// and subsequent Snapshot/Act transparently re-attaches to the active tab.
	peer.mu.Lock()
	sessionsBeforeEnd := len(peer.sessions)
	peer.mu.Unlock()
	if sessionsBeforeEnd != 1 {
		t.Fatalf("active sessions before EndSession = %d, want 1", sessionsBeforeEnd)
	}
	eng.EndSession(ctx)
	peer.mu.Lock()
	sessionsAfterEnd := len(peer.sessions)
	_, tabStillInGroup := peer.tabs[101]
	peer.mu.Unlock()
	if sessionsAfterEnd != 0 || !tabStillInGroup {
		t.Fatalf("after EndSession: activeSessions=%d (want 0), tabStillInGroup=%v (want true)", sessionsAfterEnd, tabStillInGroup)
	}
	tabsAfterEnd, err := eng.Tabs(ctx)
	if err != nil || len(tabsAfterEnd) != 1 || tabsAfterEnd[0].ID != "101" || !tabsAfterEnd[0].Active {
		t.Fatalf("Tabs after EndSession = (%+v, %v), want active tab 101", tabsAfterEnd, err)
	}
	reSnap, err := eng.Snapshot(ctx, SnapshotOptions{})
	if err != nil || len(reSnap.Elements) != 2 {
		t.Fatalf("Snapshot after EndSession re-attach = (%+v, %v)", reSnap, err)
	}
	peer.mu.Lock()
	sessionsAfterReattach := len(peer.sessions)
	peer.mu.Unlock()
	if sessionsAfterReattach != 1 {
		t.Fatalf("active sessions after re-attach = %d, want 1", sessionsAfterReattach)
	}
	eng.EndSession(ctx)

	// Verify /cdp/ rejects any non-empty Origin header.
	if _, err := dialWS(ctx, bridge.CDPWSURL(), http.Header{"Origin": []string{"https://evil.example"}}); err == nil {
		t.Fatal("expected /cdp/ to reject non-empty Origin header")
	}

	if err := eng.CloseTab(ctx, tab.ID); err != nil {
		t.Fatalf("CloseTab: %v", err)
	}
	peer.mu.Lock()
	_, personalStillOpen := peer.tabs[1]
	_, testTabStillOpen := peer.tabs[101]
	peer.mu.Unlock()
	if !personalStillOpen || testTabStillOpen {
		t.Fatalf("personalStillOpen=%v testTabStillOpen=%v", personalStillOpen, testTabStillOpen)
	}
}

func TestServiceWorkerTabGroupingWithNodeVM(t *testing.T) {
	t.Parallel()
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}

	extDir := t.TempDir()
	if _, err := WriteExtensionWithConfig(extDir, ExtensionConfig{
		Name:       "Agent Browser Bridge",
		ShortName:  "Agent",
		NativeHost: "com.example.agent_browser",
		GroupTitle: "Agent",
		GroupColor: "#F59E0B",
	}); err != nil {
		t.Fatalf("WriteExtensionWithConfig: %v", err)
	}

	bridge, err := NewExtensionBridge(ExtensionBridgeConfig{
		StateDir:   extDir,
		GroupTitle: "Agent",
		GroupColor: "#F59E0B",
	})
	if err != nil {
		t.Fatalf("NewExtensionBridge: %v", err)
	}
	defer func() { _ = bridge.Close() }()

	// Run the actual embedded service_worker.js under Node 22 with mocked chrome.* APIs
	// connected to our real Go ExtensionBridge and real chromedp Engine!
	harnessPath := filepath.Join(t.TempDir(), "run_sw.mjs")
	harnessJS := `
import fs from "node:fs";
import path from "node:path";
import { pathToFileURL } from "node:url";

const [extDir, wsURL, reportFile] = process.argv.slice(2);
const state = {
  windowsCreated: 0,
  tabsCreated: [],
  groupCalls: [],
  groupUpdates: [],
  removedTabs: [],
  tabs: new Map([
    [10, { id: 10, windowId: 1, url: "https://mail.example/", title: "Personal Mail", active: true, groupId: -1 }],
  ]),
  groups: new Map(),
  nextTabId: 200,
  nextGroupId: 50,
  nativeListener: null,
  debuggerEventListeners: [],
};

const writeReport = () => {
  fs.writeFileSync(reportFile, JSON.stringify({
    windowsCreated: state.windowsCreated,
    tabsCreated: state.tabsCreated,
    groupCalls: state.groupCalls,
    groupUpdates: state.groupUpdates,
    removedTabs: state.removedTabs,
    remainingTabIds: Array.from(state.tabs.keys()),
  }));
};

globalThis.chrome = {
  runtime: {
    lastError: null,
    getURL: (rel) => rel,
    onInstalled: { addListener: () => {} },
    onStartup: { addListener: () => {} },
    connectNative: () => ({
      onMessage: { addListener: (fn) => { state.nativeListener = fn; } },
      onDisconnect: { addListener: () => {} },
      postMessage: (msg) => {
        if ((msg.type === "hello" || msg.type === "ping") && state.nativeListener) {
          queueMicrotask(() => state.nativeListener({
            type: "bridge_endpoint",
            wsURL,
            groupTitle: "Agent",
            groupColor: "orange",
          }));
        }
      },
    }),
  },
  storage: {
    session: {
      data: {},
      async get(k) { return { [k]: this.data[k] }; },
      async set(obj) { Object.assign(this.data, obj); },
    },
  },
  alarms: {
    create: () => {},
    onAlarm: { addListener: () => {} },
  },
  windows: {
    async getLastFocused() { return { id: 1, focused: true, type: "normal" }; },
    async getAll() { return [{ id: 1, focused: true, type: "normal" }]; },
    async create() { state.windowsCreated++; return { id: 2, focused: true, type: "normal" }; },
    async update(id) { return { id, focused: true, type: "normal" }; },
  },
  tabs: {
    onRemoved: { addListener: () => {} },
    onUpdated: { addListener: () => {} },
    async query(q) {
      let arr = Array.from(state.tabs.values());
      if (typeof q?.windowId === "number") arr = arr.filter((t) => t.windowId === q.windowId);
      if (typeof q?.groupId === "number") arr = arr.filter((t) => t.groupId === q.groupId);
      return arr;
    },
    async get(id) {
      const t = state.tabs.get(id);
      if (!t) throw new Error("No tab " + id);
      return { ...t };
    },
    async create(opts) {
      const id = ++state.nextTabId;
      for (const t of state.tabs.values()) t.active = false;
      const tab = { id, windowId: opts.windowId, url: opts.url || "about:blank", title: "Blank", active: Boolean(opts.active), groupId: -1 };
      state.tabs.set(id, tab);
      state.tabsCreated.push({ id, windowId: opts.windowId, url: tab.url });
      writeReport();
      return { ...tab };
    },
    async update(id, patch) {
      const t = state.tabs.get(id);
      if (!t) throw new Error("No tab " + id);
      if (patch.active) {
        for (const other of state.tabs.values()) other.active = false;
      }
      Object.assign(t, patch);
      writeReport();
      return { ...t };
    },
    async remove(id) {
      state.tabs.delete(id);
      state.removedTabs.push(id);
      writeReport();
    },
    async group(opts) {
      let gid = opts.groupId;
      if (gid === undefined) {
        gid = ++state.nextGroupId;
        state.groups.set(gid, { id: gid, windowId: opts.createProperties?.windowId ?? 1, title: "", color: "grey", collapsed: false });
      }
      for (const tid of opts.tabIds) {
        const t = state.tabs.get(tid);
        if (t) t.groupId = gid;
      }
      state.groupCalls.push(opts);
      writeReport();
      return gid;
    },
  },
  tabGroups: {
    async get(id) {
      const g = state.groups.get(id);
      if (!g) throw new Error("No group " + id);
      return { ...g };
    },
    async query(q) {
      let arr = Array.from(state.groups.values());
      if (typeof q?.windowId === "number") arr = arr.filter((g) => g.windowId === q.windowId);
      if (typeof q?.title === "string") arr = arr.filter((g) => g.title === q.title);
      return arr;
    },
    async update(id, patch) {
      const g = state.groups.get(id);
      if (!g) throw new Error("No group " + id);
      Object.assign(g, patch);
      state.groupUpdates.push({ id, ...patch });
      writeReport();
      return { ...g };
    },
  },
  debugger: {
    onEvent: { addListener: (fn) => state.debuggerEventListeners.push(fn) },
    onDetach: { addListener: () => {} },
    async attach() {},
    async detach() {},
    async sendCommand(target, method, params) {
      const tabId = target.tabId;
      const tab = state.tabs.get(tabId);
      const frameId = "real-frame-" + tabId;
      const emit = (m, p) => {
        for (const fn of state.debuggerEventListeners) queueMicrotask(() => fn({ tabId }, m, p));
      };
      if (method === "Runtime.enable") {
        emit("Runtime.executionContextCreated", {
          context: { id: 1, origin: "https://example.com", name: "", uniqueId: "u" + tabId, auxData: { isDefault: true, frameId } },
        });
        return {};
      }
      if (method === "Runtime.evaluate") {
        const expr = params?.expression || "";
        if (expr === "self") return { result: { type: "object", className: "Window" } };
        if (expr.includes("innerWidth")) return { result: { type: "object", value: { w: 1280, h: 800 } } };
        if (expr.includes("document.location")) return { result: { type: "string", value: tab?.url || "about:blank" } };
        if (expr.includes("document.title")) return { result: { type: "string", value: tab?.title || "" } };
        return { result: { type: "undefined" } };
      }
      if (method === "Page.getFrameTree") {
        return { frameTree: { frame: { id: frameId, loaderId: "L0", url: tab?.url || "about:blank", securityOrigin: "https://example.com", mimeType: "text/html" } } };
      }
      if (method === "DOM.getDocument") {
        return { root: { nodeId: 1, backendNodeId: 1, nodeType: 9, nodeName: "#document", localName: "", nodeValue: "" } };
      }
      if (method === "Page.addScriptToEvaluateOnNewDocument") return { identifier: "p1" };
      if (method === "Page.navigate") {
        if (tab) { tab.url = params.url; tab.title = "Example Live"; }
        emit("Page.lifecycleEvent", { frameId, loaderId: "L1", name: "init", timestamp: 1 });
        emit("Page.frameNavigated", { frame: { id: frameId, loaderId: "L1", url: params.url, securityOrigin: "https://example.com", mimeType: "text/html" } });
        emit("Page.loadEventFired", { timestamp: 2 });
        emit("Page.frameStoppedLoading", { frameId });
        return { frameId, loaderId: "L1" };
      }
      if (method === "Accessibility.getFullAXTree") {
        return {
          nodes: [
            { nodeId: "1", ignored: false, role: { type: "role", value: "RootWebArea" }, childIds: ["2"] },
            { nodeId: "2", ignored: false, role: { type: "role", value: "heading" }, name: { type: "computedString", value: "Example Live" }, backendDOMNodeId: 7 },
          ],
        };
      }
      if (method === "DOM.getBoxModel") {
        return { model: { content: [10, 10, 110, 10, 110, 40, 10, 40], padding: [10, 10, 110, 10, 110, 40, 10, 40], border: [10, 10, 110, 10, 110, 40, 10, 40], margin: [10, 10, 110, 10, 110, 40, 10, 40], width: 100, height: 30 } };
      }
      return {};
    },
  },
};

globalThis.fetch = async (rel) => ({
  ok: true,
  async json() {
    return JSON.parse(fs.readFileSync(path.join(extDir, rel), "utf8"));
  },
});

await import(pathToFileURL(path.join(extDir, "service_worker.js")).href);
setInterval(() => {}, 1000);
`
	if err := os.WriteFile(harnessPath, []byte(harnessJS), 0o600); err != nil {
		t.Fatalf("write harness: %v", err)
	}
	reportPath := filepath.Join(t.TempDir(), "report.json")

	cmdCtx, cmdCancel := context.WithCancel(context.Background())
	defer cmdCancel()
	cmd := exec.CommandContext(cmdCtx, nodeBin, harnessPath, extDir, bridge.ExtensionWSURL(), reportPath)
	var stderr safeBuffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("start node harness: %v", err)
	}
	t.Cleanup(func() {
		cmdCancel()
		_ = cmd.Wait()
	})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if !bridge.WaitConnected(ctx, 5*time.Second) {
		t.Fatalf("service_worker.js did not connect to ExtensionBridge; stderr:\n%s", stderr.String())
	}

	eng := New(Config{
		Mode:            ModeAuto,
		PresenceLabel:   "Agent",
		PresenceColor:   "#F59E0B",
		ExtensionBridge: bridge,
	})
	defer func() { _ = eng.Close() }()

	// Before any agent tab is opened, Tabs() must return [] (personal tab 10 is strictly isolated),
	// and attempting CloseTab("10") must be rejected without removing personal tab 10!
	initialTabs, err := eng.Tabs(ctx)
	if err != nil || len(initialTabs) != 0 {
		t.Fatalf("initial Tabs() = (%+v, %v), want empty (personal tab must not be exposed)", initialTabs, err)
	}
	if err := eng.CloseTab(ctx, "10"); err == nil {
		t.Fatal("expected CloseTab on personal tab 10 to fail")
	}

	tab, err := eng.OpenTab(ctx, "https://example.com")
	if err != nil {
		t.Fatalf("OpenTab with real service_worker.js: %v\nstderr:\n%s", err, stderr.String())
	}

	// Verify a second Engine using BridgeStateDir reuses the live peer ExtensionBridge without clobbering extension-bridge.json.
	peerEng := New(Config{
		Mode:           ModeAuto,
		BridgeStateDir: extDir,
	})
	peerTabs, err := peerEng.Tabs(ctx)
	if err != nil || len(peerTabs) != 1 || peerTabs[0].ID != tab.ID {
		t.Fatalf("peerEng.Tabs() = (%+v, %v), want [%s]", peerTabs, err, tab.ID)
	}
	_ = peerEng.Close()
	if _, err := os.Stat(filepath.Join(extDir, bridgeDiscoveryFilename)); err != nil {
		t.Fatalf("peerEng.Close() must not delete owner bridge discovery file: %v", err)
	}
	snap, err := eng.Snapshot(ctx, SnapshotOptions{TabID: tab.ID})
	if err != nil {
		t.Fatalf("Snapshot with real service_worker.js: %v", err)
	}
	if len(snap.Elements) != 1 || snap.Elements[0].Name != "Example Live" {
		t.Fatalf("Snapshot elements = %+v", snap.Elements)
	}
	if err := eng.CloseTab(ctx, tab.ID); err != nil {
		t.Fatalf("CloseTab: %v", err)
	}

	reportRaw, err := os.ReadFile(reportPath)
	if err != nil {
		t.Fatalf("read report.json: %v", err)
	}
	var rep struct {
		WindowsCreated int `json:"windowsCreated"`
		GroupUpdates   []struct {
			Title     string `json:"title"`
			Color     string `json:"color"`
			Collapsed bool   `json:"collapsed"`
		} `json:"groupUpdates"`
		RemovedTabs     []int `json:"removedTabs"`
		RemainingTabIDs []int `json:"remainingTabIds"`
	}
	if err := json.Unmarshal(reportRaw, &rep); err != nil {
		t.Fatalf("unmarshal report.json: %v", err)
	}
	if rep.WindowsCreated != 0 {
		t.Fatalf("windowsCreated = %d, want 0 (must reuse existing Chrome window)", rep.WindowsCreated)
	}
	if len(rep.GroupUpdates) == 0 || rep.GroupUpdates[0].Title != "Agent" || rep.GroupUpdates[0].Color != "orange" || rep.GroupUpdates[0].Collapsed {
		t.Fatalf("groupUpdates = %+v, want title=Agent color=orange collapsed=false", rep.GroupUpdates)
	}
	if len(rep.RemainingTabIDs) != 1 || rep.RemainingTabIDs[0] != 10 {
		t.Fatalf("remainingTabIds = %v, want [10] (personal tab untouched)", rep.RemainingTabIDs)
	}
}

func TestModeAutoFallbackTiersAndLargeWSFrames(t *testing.T) {
	t.Parallel()

	// 1. Test large >64KB WebSocket frame (>65535 triggers 64-bit length encoding).
	t.Run("large_ws_frames", func(t *testing.T) {
		t.Parallel()
		largePayload := bytes.Repeat([]byte("A"), 140*1024)
		echoDone := make(chan []byte, 1)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ws, err := acceptWS(w, r)
			if err != nil {
				return
			}
			defer func() { _ = ws.Close() }()
			_ = ws.writeFrame(wsOpPing, []byte("hb"))
			msg, err := ws.ReadText()
			if err != nil {
				return
			}
			echoDone <- msg
			_ = ws.WriteText(msg)
			_, _ = ws.ReadText()
		}))
		defer srv.Close()

		wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
		cli, err := dialWS(context.Background(), wsURL, nil)
		if err != nil {
			t.Fatalf("dialWS: %v", err)
		}
		defer func() { _ = cli.Close() }()

		if err := cli.WriteText(largePayload); err != nil {
			t.Fatalf("WriteText 140KB: %v", err)
		}
		echoed, err := cli.ReadText()
		if err != nil {
			t.Fatalf("ReadText 140KB: %v", err)
		}
		_ = cli.Close()
		gotSrv := <-echoDone
		if !bytes.Equal(gotSrv, largePayload) || !bytes.Equal(echoed, largePayload) {
			t.Fatalf("140KB payload mismatch: srv=%d cli=%d", len(gotSrv), len(echoed))
		}
	})

	// 2. ModeAuto Tier 2 fallback (DevToolsActivePort when no extension is connected) + Tier 3 fallback (stale DevToolsActivePort -> ModeManaged).
	t.Run("mode_auto_tier2_and_tier3_fallback", func(t *testing.T) {
		chromeBin := findChromeBinary(t)

		// Unconnected bridge with short grace period so ModeAuto falls through fast.
		bridge, err := NewExtensionBridge(ExtensionBridgeConfig{
			GracePeriod: 30 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("NewExtensionBridge: %v", err)
		}
		defer func() { _ = bridge.Close() }()

		// Idle Tabs() with neither extension nor DevToolsActivePort does NOT launch managed Chrome.
		staleAttachDir := t.TempDir()
		// Write a stale DevToolsActivePort pointing to a closed port (port 1).
		if err := os.WriteFile(filepath.Join(staleAttachDir, "DevToolsActivePort"), []byte("1\n/devtools/browser/dead\n"), 0o600); err != nil {
			t.Fatalf("write stale DevToolsActivePort: %v", err)
		}
		managedDir := t.TempDir()

		eng := New(Config{
			Mode:              ModeAuto,
			BinaryPath:        chromeBin,
			Headless:          true,
			ExtensionBridge:   bridge,
			AttachUserDataDir: staleAttachDir,
			UserDataDir:       managedDir,
		})
		defer func() { _ = eng.Close() }()

		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()

		idleTabs, err := eng.Tabs(ctx)
		if err != nil || len(idleTabs) != 0 {
			t.Fatalf("idle ModeAuto Tabs() = (%+v, %v), want empty without launching managed Chrome", idleTabs, err)
		}

		// Now OpenTab falls back past unconnected ExtensionBridge AND stale DevToolsActivePort to Tier 3 ModeManaged!
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(`<!doctype html><title>ManagedFallback</title><h1>Fallback OK</h1>`))
		}))
		defer srv.Close()

		tab, err := eng.OpenTab(ctx, srv.URL)
		if err != nil {
			t.Fatalf("ModeAuto fallback to ModeManaged OpenTab: %v", err)
		}
		if tab.Title != "ManagedFallback" {
			t.Fatalf("tab.Title = %q, want ManagedFallback", tab.Title)
		}
		if err := eng.CloseTab(ctx, tab.ID); err != nil {
			t.Fatalf("CloseTab: %v", err)
		}

		// Now connect a mock extension to bridge; ModeAuto automatically upgrades from idle fallback to Tier 1 ExtensionBridge!
		peer := startMockExtensionPeer(t, bridge.ExtensionWSURL())
		if !bridge.WaitConnected(ctx, 2*time.Second) {
			t.Fatal("mock extension did not connect")
		}
		extTab, err := eng.OpenTab(ctx, "https://example.com")
		if err != nil {
			t.Fatalf("OpenTab after extension upgrade: %v", err)
		}
		if extTab.ID != "101" {
			t.Fatalf("expected upgraded OpenTab to run on ExtensionBridge (tab 101), got %q", extTab.ID)
		}
		peer.mu.Lock()
		_, has101 := peer.tabs[101]
		peer.mu.Unlock()
		if !has101 {
			t.Fatal("expected tab 101 in mock extension")
		}
	})
}
