// Package browser implements managed and attached Chromium automation using CDP.
package browser

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

const remoteDebuggingHelp = "enable remote debugging at chrome://inspect/#remote-debugging or provide a CDP endpoint"

// ReadDevToolsEndpoint reads the active Chrome DevTools WebSocket URL from
// <profileDir>/DevToolsActivePort.
func ReadDevToolsEndpoint(profileDir string) (string, error) {
	dir := strings.TrimSpace(profileDir)
	if dir == "" {
		return "", fmt.Errorf("browser: empty profile directory; %s", remoteDebuggingHelp)
	}

	portFile := filepath.Join(dir, "DevToolsActivePort")
	raw, err := os.ReadFile(portFile)
	if err != nil {
		return "", fmt.Errorf("browser: read %s (%s): %w", portFile, remoteDebuggingHelp, err)
	}

	lines := splitNonEmptyLines(string(raw))
	if len(lines) < 2 {
		return "", fmt.Errorf("browser: malformed %s; %s", portFile, remoteDebuggingHelp)
	}

	port, err := strconv.Atoi(lines[0])
	if err != nil || port < 1 || port > 65535 {
		return "", fmt.Errorf("browser: invalid port %q in %s; %s", lines[0], portFile, remoteDebuggingHelp)
	}

	wsPath := lines[1]
	if !strings.HasPrefix(wsPath, "/") {
		return "", fmt.Errorf("browser: invalid WebSocket path %q in %s; %s", wsPath, portFile, remoteDebuggingHelp)
	}

	return fmt.Sprintf("ws://127.0.0.1:%d%s", port, wsPath), nil
}

func splitNonEmptyLines(s string) []string {
	rawLines := strings.Split(s, "\n")
	lines := make([]string, 0, len(rawLines))
	for _, line := range rawLines {
		trimmed := strings.TrimSpace(strings.TrimSuffix(line, "\r"))
		if trimmed != "" {
			lines = append(lines, trimmed)
		}
	}
	return lines
}

func resolveAttachEndpoint(ctx context.Context, cfg Config) (string, error) {
	ep := strings.TrimSpace(cfg.CDPEndpoint)
	if ep == "" {
		profileDir := strings.TrimSpace(cfg.AttachUserDataDir)
		if profileDir == "" {
			profileDir = strings.TrimSpace(cfg.UserDataDir)
		}
		if profileDir == "" {
			profileDir = defaultChromeUserDataDir()
		}
		return ReadDevToolsEndpoint(profileDir)
	}

	return resolveExplicitCDPEndpoint(ctx, ep)
}

func resolveAutoAttachEndpoints(ctx context.Context, cfg Config) []string {
	var endpoints []string
	if ep := strings.TrimSpace(cfg.CDPEndpoint); ep != "" {
		if wsURL, err := resolveExplicitCDPEndpoint(ctx, ep); err == nil && wsURL != "" {
			endpoints = append(endpoints, wsURL)
		}
	}
	candidates := []string{
		strings.TrimSpace(cfg.AttachUserDataDir),
		strings.TrimSpace(cfg.UserDataDir),
		defaultChromeUserDataDir(),
	}
	seen := make(map[string]struct{}, len(candidates))
	for _, dir := range candidates {
		if dir == "" {
			continue
		}
		if _, dup := seen[dir]; dup {
			continue
		}
		seen[dir] = struct{}{}
		if wsURL, err := ReadDevToolsEndpoint(dir); err == nil && wsURL != "" {
			endpoints = append(endpoints, wsURL)
		}
	}
	return endpoints
}

func resolveExplicitCDPEndpoint(ctx context.Context, ep string) (string, error) {
	parsed, err := url.Parse(ep)
	if err != nil {
		return "", fmt.Errorf("browser: invalid CDP endpoint %q: %w", ep, err)
	}

	switch strings.ToLower(parsed.Scheme) {
	case "ws", "wss":
		return ep, nil
	case "http", "https":
		return fetchWebSocketDebuggerURL(ctx, parsed)
	default:
		return "", fmt.Errorf("browser: unsupported CDP endpoint scheme %q (expected ws, wss, http, or https)", parsed.Scheme)
	}
}

func fetchWebSocketDebuggerURL(ctx context.Context, base *url.URL) (string, error) {
	target := *base
	trimmedPath := strings.TrimRight(target.Path, "/")
	if !strings.HasSuffix(trimmedPath, "/json/version") {
		target.Path = trimmedPath + "/json/version"
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		return "", fmt.Errorf("browser: build version request: %w", err)
	}

	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("browser: query %s: %w", target.String(), err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("browser: %s returned HTTP %d", target.String(), resp.StatusCode)
	}

	var info struct {
		WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&info); err != nil {
		return "", fmt.Errorf("browser: decode %s response: %w", target.String(), err)
	}
	if strings.TrimSpace(info.WebSocketDebuggerURL) == "" {
		return "", errors.New("browser: empty webSocketDebuggerUrl in /json/version response")
	}
	return info.WebSocketDebuggerURL, nil
}

func defaultChromeUserDataDir() string {
	switch runtime.GOOS {
	case "linux":
		if dir, err := os.UserConfigDir(); err == nil && dir != "" {
			return filepath.Join(dir, "google-chrome")
		}
	case "darwin":
		if dir, err := os.UserConfigDir(); err == nil && dir != "" {
			return filepath.Join(dir, "Google", "Chrome")
		}
	case "windows":
		if localAppData := os.Getenv("LOCALAPPDATA"); localAppData != "" {
			return filepath.Join(localAppData, "Google", "Chrome", "User Data")
		}
		if dir, err := os.UserConfigDir(); err == nil && dir != "" {
			return filepath.Join(dir, "Google", "Chrome", "User Data")
		}
	}
	return ""
}
