package browser

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	defaultExtensionGracePeriod = 1500 * time.Millisecond
	bridgeDiscoveryFilename     = "extension-bridge.json"
)

// ExtensionBridgeConfig configures an in-process loopback CDP relay for the MV3 browser bridge extension.
type ExtensionBridgeConfig struct {
	// StateDir optionally specifies a local directory where extension-bridge.json is atomically written
	// (mode 0600) so Native Messaging proxy invocations can discover the loopback WebSocket URL and token.
	StateDir string
	// GroupTitle sets the chrome.tabGroups title for agent-managed tabs (defaults to "CUA" when empty).
	GroupTitle string
	// GroupColor sets the chrome.tabGroups color or CSS hex color (mapped via MapTabGroupColor; defaults to "orange").
	GroupColor string
	// AllowedExtensionID restricts non-empty Origin headers on /cua-extension to chrome-extension://<AllowedExtensionID>
	// (defaults to ExtensionID() when empty).
	AllowedExtensionID string
	// GracePeriod bounds how long ModeAuto waits for the extension to finish connecting right after bridge startup.
	GracePeriod time.Duration
}

type bridgeDiscoveryRecord struct {
	WSURL      string `json:"wsURL"`
	CDPURL     string `json:"cdpURL,omitempty"`
	GroupTitle string `json:"groupTitle"`
	GroupColor string `json:"groupColor"`
	PID        int    `json:"pid"`
}

type pendingCDPCall struct {
	client   *wsConn
	clientID int64
}

type cdpEnvelope struct {
	ID        *int64          `json:"id,omitempty"`
	SessionID string          `json:"sessionId,omitempty"`
	Method    string          `json:"method,omitempty"`
	Params    json.RawMessage `json:"params,omitempty"`
	Result    json.RawMessage `json:"result,omitempty"`
	Error     json.RawMessage `json:"error,omitempty"`
}

// ExtensionBridge hosts an authenticated loopback WebSocket relay connecting chromedp's remote.NewAllocator
// to the Manifest V3 Chrome extension Service Worker over CDP 1.3.
type ExtensionBridge struct {
	extToken     string
	cdpToken     string
	allowedExtID string
	stateFile    string
	startedAt    time.Time
	gracePeriod  time.Duration

	lis    net.Listener
	srv    *http.Server
	extURL string
	cdpURL string

	mu          sync.Mutex
	closed      bool
	groupTitle  string
	groupColor  string
	extConn     *wsConn
	connectedCh chan struct{}
	cdpClients  map[*wsConn]struct{}
	pending     map[int64]pendingCDPCall

	seq atomic.Int64
}

// NewExtensionBridge starts an authenticated loopback ExtensionBridge on 127.0.0.1:0.
func NewExtensionBridge(cfg ExtensionBridgeConfig) (*ExtensionBridge, error) {
	extToken, err := randomHexToken(32)
	if err != nil {
		return nil, err
	}
	cdpToken, err := randomHexToken(32)
	if err != nil {
		return nil, err
	}

	allowedID := strings.TrimSpace(cfg.AllowedExtensionID)
	if allowedID == "" {
		allowedID = ExtensionID()
	}
	groupTitle := strings.TrimSpace(cfg.GroupTitle)
	if groupTitle == "" {
		groupTitle = defaultExtGroupTitle
	}
	groupColor := MapTabGroupColor(cfg.GroupColor)
	grace := cfg.GracePeriod
	if grace <= 0 {
		grace = defaultExtensionGracePeriod
	}

	var lc net.ListenConfig
	lis, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("browser: listen extension bridge: %w", err)
	}
	addr := lis.Addr().String()

	b := &ExtensionBridge{
		extToken:     extToken,
		cdpToken:     cdpToken,
		allowedExtID: allowedID,
		startedAt:    time.Now(),
		gracePeriod:  grace,
		lis:          lis,
		extURL:       "ws://" + addr + "/cua-extension?token=" + extToken,
		cdpURL:       "ws://" + addr + "/cdp/" + cdpToken,
		groupTitle:   groupTitle,
		groupColor:   groupColor,
		connectedCh:  make(chan struct{}),
		cdpClients:   make(map[*wsConn]struct{}),
		pending:      make(map[int64]pendingCDPCall),
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/cua-extension", b.handleExtensionWS)
	mux.HandleFunc("/cdp/", b.handleCDPClientWS)

	b.srv = &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}

	if stateDir := strings.TrimSpace(cfg.StateDir); stateDir != "" {
		b.stateFile = filepath.Join(stateDir, bridgeDiscoveryFilename)
		if err := b.writeDiscoveryFile(groupTitle, groupColor); err != nil {
			_ = lis.Close()
			return nil, err
		}
	}

	go func() {
		_ = b.srv.Serve(lis)
	}()
	return b, nil
}

func randomHexToken(numBytes int) (string, error) {
	buf := make([]byte, numBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("browser: generate bridge token: %w", err)
	}
	return hex.EncodeToString(buf), nil
}

func constantTimeEqual(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

func (b *ExtensionBridge) writeDiscoveryFile(groupTitle, groupColor string) error {
	if b.stateFile == "" {
		return nil
	}
	raw, err := json.MarshalIndent(bridgeDiscoveryRecord{
		WSURL:      b.extURL,
		CDPURL:     b.cdpURL,
		GroupTitle: groupTitle,
		GroupColor: groupColor,
		PID:        os.Getpid(),
	}, "", "  ")
	if err != nil {
		return fmt.Errorf("browser: marshal bridge discovery record: %w", err)
	}
	raw = append(raw, '\n')
	return writeFileAtomic(b.stateFile, raw, 0o600)
}

func readPeerBridgeCDPURL(stateDir string) string {
	trimmed := strings.TrimSpace(stateDir)
	if trimmed == "" {
		return ""
	}
	raw, err := os.ReadFile(filepath.Join(trimmed, bridgeDiscoveryFilename))
	if err != nil {
		return ""
	}
	var rec bridgeDiscoveryRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		return ""
	}
	return strings.TrimSpace(rec.CDPURL)
}

// ExtensionWSURL returns the authenticated loopback WebSocket URL that the Chrome extension connects to.
func (b *ExtensionBridge) ExtensionWSURL() string {
	return b.extURL
}

// CDPWSURL returns the authenticated loopback WebSocket URL for chromedp's remote.NewAllocator.
func (b *ExtensionBridge) CDPWSURL() string {
	return b.cdpURL
}

// Connected reports whether a live Chrome extension Service Worker WebSocket is currently connected.
func (b *ExtensionBridge) Connected() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return !b.closed && b.extConn != nil
}

// WaitConnected waits up to maxWait (or until ctx ends) for a live extension connection.
func (b *ExtensionBridge) WaitConnected(ctx context.Context, maxWait time.Duration) bool {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return false
	}
	if b.extConn != nil {
		b.mu.Unlock()
		return true
	}
	waitCh := b.connectedCh
	b.mu.Unlock()

	if maxWait <= 0 {
		return false
	}
	timer := time.NewTimer(maxWait)
	defer timer.Stop()

	select {
	case <-waitCh:
		return b.Connected()
	case <-timer.C:
		return b.Connected()
	case <-ctx.Done():
		return false
	}
}

func (b *ExtensionBridge) waitReadyInGraceWindow(ctx context.Context) bool {
	if b.Connected() {
		return true
	}
	elapsed := time.Since(b.startedAt)
	if elapsed >= b.gracePeriod {
		return false
	}
	return b.WaitConnected(ctx, b.gracePeriod-elapsed)
}

// SetBranding updates the tab group title and color and pushes Bridge.configure to any connected extension.
func (b *ExtensionBridge) SetBranding(groupTitle, groupColor string) {
	title := strings.TrimSpace(groupTitle)
	color := MapTabGroupColor(groupColor)

	b.mu.Lock()
	if title != "" {
		b.groupTitle = title
	} else {
		title = b.groupTitle
	}
	if strings.TrimSpace(groupColor) != "" {
		b.groupColor = color
	} else {
		color = b.groupColor
	}
	ext := b.extConn
	closed := b.closed
	b.mu.Unlock()

	if !closed {
		_ = b.writeDiscoveryFile(title, color)
		if ext != nil {
			b.sendConfigure(ext, title, color)
		}
	}
}

func (b *ExtensionBridge) sendConfigure(ext *wsConn, groupTitle, groupColor string) {
	id := b.seq.Add(1)
	params, err := json.Marshal(struct {
		GroupTitle string `json:"groupTitle"`
		GroupColor string `json:"groupColor"`
	}{
		GroupTitle: groupTitle,
		GroupColor: groupColor,
	})
	if err != nil {
		return
	}
	raw, err := json.Marshal(cdpEnvelope{
		ID:     &id,
		Method: "Bridge.configure",
		Params: params,
	})
	if err != nil {
		return
	}
	_ = ext.WriteText(raw)
}

func (b *ExtensionBridge) handleExtensionWS(w http.ResponseWriter, r *http.Request) {
	tok := r.URL.Query().Get("token")
	if tok == "" {
		tok = strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	}
	if !constantTimeEqual(tok, b.extToken) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if origin := strings.TrimSpace(r.Header.Get("Origin")); origin != "" {
		wantOrigin := "chrome-extension://" + b.allowedExtID
		if b.allowedExtID != "" && !strings.EqualFold(strings.TrimRight(origin, "/"), wantOrigin) {
			http.Error(w, "forbidden origin", http.StatusForbidden)
			return
		}
	}

	ws, err := acceptWS(w, r)
	if err != nil {
		return
	}

	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		_ = ws.Close()
		return
	}
	prev := b.extConn
	b.extConn = ws
	var staleClients []*wsConn
	if prev != nil {
		clear(b.pending)
		for c := range b.cdpClients {
			staleClients = append(staleClients, c)
		}
		clear(b.cdpClients)
	}
	var title, color string
	b.mu.Unlock()
	if prev != nil {
		_ = prev.Close()
	}
	for _, c := range staleClients {
		_ = c.Close()
	}

	b.mu.Lock()
	title = b.groupTitle
	color = b.groupColor
	b.mu.Unlock()
	b.sendConfigure(ws, title, color)

	b.mu.Lock()
	if !b.closed && b.extConn == ws {
		select {
		case <-b.connectedCh:
		default:
			close(b.connectedCh)
		}
	}
	b.mu.Unlock()

	b.pumpExtension(ws)
}

func (b *ExtensionBridge) pumpExtension(ws *wsConn) {
	defer func() {
		_ = ws.Close()
		var clientsToClose []*wsConn
		b.mu.Lock()
		if b.extConn == ws {
			b.extConn = nil
			if !b.closed {
				b.connectedCh = make(chan struct{})
			}
			clear(b.pending)
			for c := range b.cdpClients {
				clientsToClose = append(clientsToClose, c)
			}
			clear(b.cdpClients)
		}
		b.mu.Unlock()
		for _, c := range clientsToClose {
			_ = c.Close()
		}
	}()

	for {
		raw, err := ws.ReadText()
		if err != nil {
			return
		}

		var env cdpEnvelope
		if err := json.Unmarshal(raw, &env); err != nil {
			continue
		}

		if env.ID != nil {
			b.mu.Lock()
			call, ok := b.pending[*env.ID]
			if ok {
				delete(b.pending, *env.ID)
			}
			b.mu.Unlock()
			if !ok || call.client == nil {
				continue
			}
			idCopy := call.clientID
			env.ID = &idCopy
			out, err := json.Marshal(env)
			if err != nil {
				continue
			}
			_ = call.client.WriteText(out)
			continue
		}

		if env.Method == "" {
			continue
		}
		b.mu.Lock()
		clients := make([]*wsConn, 0, len(b.cdpClients))
		for c := range b.cdpClients {
			clients = append(clients, c)
		}
		b.mu.Unlock()

		for _, c := range clients {
			_ = c.WriteText(raw)
		}
	}
}

func (b *ExtensionBridge) handleCDPClientWS(w http.ResponseWriter, r *http.Request) {
	if strings.TrimSpace(r.Header.Get("Origin")) != "" {
		http.Error(w, "forbidden origin", http.StatusForbidden)
		return
	}
	tok := strings.TrimPrefix(r.URL.Path, "/cdp/")
	if !constantTimeEqual(tok, b.cdpToken) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if !b.Connected() {
		http.Error(w, "browser extension not connected", http.StatusServiceUnavailable)
		return
	}

	ws, err := acceptWS(w, r)
	if err != nil {
		return
	}

	b.mu.Lock()
	if b.closed || b.extConn == nil {
		b.mu.Unlock()
		_ = ws.Close()
		return
	}
	b.cdpClients[ws] = struct{}{}
	b.mu.Unlock()

	b.pumpCDPClient(ws)
}

func (b *ExtensionBridge) pumpCDPClient(client *wsConn) {
	defer func() {
		_ = client.Close()
		b.mu.Lock()
		delete(b.cdpClients, client)
		for id, call := range b.pending {
			if call.client == client {
				delete(b.pending, id)
			}
		}
		b.mu.Unlock()
	}()

	for {
		raw, err := client.ReadText()
		if err != nil {
			return
		}
		var env cdpEnvelope
		if err := json.Unmarshal(raw, &env); err != nil || env.ID == nil || env.Method == "" {
			continue
		}

		bridgeID := b.seq.Add(1)
		origID := *env.ID
		env.ID = &bridgeID
		out, err := json.Marshal(env)
		if err != nil {
			continue
		}

		b.mu.Lock()
		ext := b.extConn
		if b.closed || ext == nil {
			b.mu.Unlock()
			return
		}
		b.pending[bridgeID] = pendingCDPCall{
			client:   client,
			clientID: origID,
		}
		b.mu.Unlock()

		if err := ext.WriteText(out); err != nil {
			b.mu.Lock()
			delete(b.pending, bridgeID)
			b.mu.Unlock()
			return
		}
	}
}

// Close shuts down the loopback ExtensionBridge and removes any discovery state file.
func (b *ExtensionBridge) Close() error {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return nil
	}
	b.closed = true
	ext := b.extConn
	b.extConn = nil
	clients := make([]*wsConn, 0, len(b.cdpClients))
	for c := range b.cdpClients {
		clients = append(clients, c)
	}
	clear(b.cdpClients)
	clear(b.pending)
	select {
	case <-b.connectedCh:
	default:
		close(b.connectedCh)
	}
	b.mu.Unlock()

	if b.stateFile != "" {
		_ = os.Remove(b.stateFile)
	}
	if ext != nil {
		_ = ext.Close()
	}
	for _, c := range clients {
		_ = c.Close()
	}
	if b.srv != nil {
		return b.srv.Close()
	}
	return nil
}
