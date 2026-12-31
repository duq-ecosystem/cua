package browser

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

const maxNativeMessageBytes = 1 << 20

// NativeHostOptions configures cross-platform Native Messaging host registration across Chromium browsers.
type NativeHostOptions struct {
	HostName     string
	Description  string
	StateDir     string
	CommandPath  string
	CommandArgs  []string
	ExtensionIDs []string
	GOOS         string
	ConfigDir    string
	HomeDir      string
	LocalAppData string
	// SkipWindowsRegistry disables HKCU registry writes in unit tests targeting goos="windows".
	SkipWindowsRegistry bool
}

type nativeMessagingManifest struct {
	Name           string   `json:"name"`
	Description    string   `json:"description"`
	Path           string   `json:"path"`
	Type           string   `json:"type"`
	AllowedOrigins []string `json:"allowed_origins"`
}

type nativeMessagingResponse struct {
	Type       string `json:"type"`
	WSURL      string `json:"wsURL,omitempty"`
	GroupTitle string `json:"groupTitle,omitempty"`
	GroupColor string `json:"groupColor,omitempty"`
}

// InstallNativeMessagingHosts writes the Native Messaging wrapper (when CommandArgs are specified)
// and registers <HostName>.json for Google Chrome, Chromium, Brave, and Microsoft Edge.
func InstallNativeMessagingHosts(opts NativeHostOptions) ([]string, error) {
	hostName := strings.TrimSpace(opts.HostName)
	if hostName == "" {
		hostName = defaultExtNativeHost
	}
	cmdPath := strings.TrimSpace(opts.CommandPath)
	if cmdPath == "" {
		return nil, errors.New("browser: empty native host command path")
	}
	stateDir := strings.TrimSpace(opts.StateDir)
	if stateDir == "" {
		return nil, errors.New("browser: empty native host state directory")
	}
	goos := strings.ToLower(strings.TrimSpace(opts.GOOS))
	if goos == "" {
		return nil, errors.New("browser: empty target OS for native host registration")
	}

	desc := strings.TrimSpace(opts.Description)
	if desc == "" {
		desc = defaultExtName + " Native Host"
	}

	extIDs := opts.ExtensionIDs
	if len(extIDs) == 0 {
		if id := ExtensionID(); id != "" {
			extIDs = []string{id}
		}
	}
	origins := make([]string, 0, len(extIDs))
	for _, rawID := range extIDs {
		id := strings.TrimSpace(rawID)
		if id != "" {
			origins = append(origins, "chrome-extension://"+id+"/")
		}
	}
	if len(origins) == 0 {
		return nil, errors.New("browser: no extension IDs provided for native host registration")
	}

	launcherPath, err := ensureNativeHostLauncher(goos, stateDir, hostName, cmdPath, opts.CommandArgs)
	if err != nil {
		return nil, err
	}

	manifestBytes, err := json.MarshalIndent(nativeMessagingManifest{
		Name:           hostName,
		Description:    desc,
		Path:           launcherPath,
		Type:           "stdio",
		AllowedOrigins: origins,
	}, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("browser: marshal native host manifest: %w", err)
	}
	manifestBytes = append(manifestBytes, '\n')

	dirs := nativeMessagingDirs(goos, stateDir, opts.ConfigDir, opts.HomeDir, opts.LocalAppData)
	if len(dirs) == 0 {
		return nil, errors.New("browser: unable to resolve native messaging host directories")
	}

	written := make([]string, 0, len(dirs))
	for _, d := range dirs {
		dst := filepath.Join(d, hostName+".json")
		if err := writeFileAtomic(dst, manifestBytes, 0o644); err != nil {
			return nil, err
		}
		written = append(written, dst)
	}

	if goos == "windows" && !opts.SkipWindowsRegistry && len(written) > 0 {
		if err := registerWindowsNativeMessagingHost(hostName, written[0]); err != nil {
			return written, err
		}
	}
	return written, nil
}

func ensureNativeHostLauncher(goos, stateDir, hostName, cmdPath string, args []string) (string, error) {
	if len(args) == 0 {
		return cmdPath, nil
	}
	safeName := strings.ReplaceAll(hostName, ".", "-")
	if goos == "windows" {
		wrapperPath := filepath.Join(stateDir, safeName+".cmd")
		quotedArgs := make([]string, len(args))
		for i, a := range args {
			quotedArgs[i] = `"` + strings.ReplaceAll(a, `"`, `""`) + `"`
		}
		script := "@echo off\r\n\"" + cmdPath + "\" " + strings.Join(quotedArgs, " ") + " %*\r\n"
		if err := writeFileAtomic(wrapperPath, []byte(script), 0o755); err != nil {
			return "", err
		}
		return wrapperPath, nil
	}

	wrapperPath := filepath.Join(stateDir, safeName+".sh")
	quoted := make([]string, 0, len(args)+1)
	quoted = append(quoted, shellSingleQuote(cmdPath))
	for _, a := range args {
		quoted = append(quoted, shellSingleQuote(a))
	}
	script := "#!/bin/sh\nexec " + strings.Join(quoted, " ") + " \"$@\"\n"
	if err := writeFileAtomic(wrapperPath, []byte(script), 0o755); err != nil {
		return "", err
	}
	return wrapperPath, nil
}

func shellSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func nativeMessagingDirs(goos, stateDir, configDir, homeDir, localAppData string) []string {
	switch goos {
	case "windows":
		base := strings.TrimSpace(stateDir)
		if base == "" {
			base = strings.TrimSpace(localAppData)
		}
		if base == "" {
			base = strings.TrimSpace(configDir)
		}
		if base == "" {
			return nil
		}
		return []string{filepath.Join(base, "NativeMessagingHosts")}
	case "darwin":
		base := strings.TrimSpace(configDir)
		if base == "" && strings.TrimSpace(homeDir) != "" {
			base = filepath.Join(strings.TrimSpace(homeDir), "Library", "Application Support")
		}
		if base == "" {
			return nil
		}
		return []string{
			filepath.Join(base, "Google", "Chrome", "NativeMessagingHosts"),
			filepath.Join(base, "Chromium", "NativeMessagingHosts"),
			filepath.Join(base, "BraveSoftware", "Brave-Browser", "NativeMessagingHosts"),
			filepath.Join(base, "Microsoft Edge", "NativeMessagingHosts"),
		}
	default:
		base := strings.TrimSpace(configDir)
		if base == "" && strings.TrimSpace(homeDir) != "" {
			base = filepath.Join(strings.TrimSpace(homeDir), ".config")
		}
		if base == "" {
			return nil
		}
		return []string{
			filepath.Join(base, "google-chrome", "NativeMessagingHosts"),
			filepath.Join(base, "chromium", "NativeMessagingHosts"),
			filepath.Join(base, "BraveSoftware", "Brave-Browser", "NativeMessagingHosts"),
			filepath.Join(base, "microsoft-edge", "NativeMessagingHosts"),
		}
	}
}

// ServeNativeMessaging runs the Chrome Native Messaging stdio loop (4-byte little-endian length-prefixed JSON),
// resolving the current ExtensionBridge loopback WebSocket endpoint from <stateDir>/extension-bridge.json on every request.
func ServeNativeMessaging(ctx context.Context, stateDir string, in io.Reader, out io.Writer) error {
	trimmedDir := strings.TrimSpace(stateDir)
	if trimmedDir == "" {
		return errors.New("browser: empty state directory for native messaging")
	}
	discoveryPath := filepath.Join(trimmedDir, bridgeDiscoveryFilename)

	type readResult struct {
		payload []byte
		err     error
	}
	msgCh := make(chan readResult, 1)
	go func() {
		for {
			msg, err := readNativeFrame(in)
			msgCh <- readResult{payload: msg, err: err}
			if err != nil {
				return
			}
		}
	}()

	for {
		select {
		case <-ctx.Done():
			return nil
		case res := <-msgCh:
			if res.err != nil {
				if errors.Is(res.err, io.EOF) {
					return nil
				}
				return res.err
			}
			var req struct {
				Type string `json:"type"`
			}
			if err := json.Unmarshal(res.payload, &req); err != nil {
				continue
			}
			resp := buildNativeBridgeResponse(discoveryPath)
			if err := writeNativeFrame(out, resp); err != nil {
				return err
			}
		}
	}
}

func buildNativeBridgeResponse(discoveryPath string) nativeMessagingResponse {
	raw, err := os.ReadFile(discoveryPath)
	if err != nil {
		return nativeMessagingResponse{Type: "bridge_offline"}
	}
	var rec bridgeDiscoveryRecord
	if err := json.Unmarshal(raw, &rec); err != nil || strings.TrimSpace(rec.WSURL) == "" {
		return nativeMessagingResponse{Type: "bridge_offline"}
	}
	return nativeMessagingResponse{
		Type:       "bridge_endpoint",
		WSURL:      rec.WSURL,
		GroupTitle: rec.GroupTitle,
		GroupColor: rec.GroupColor,
	}
}

func readNativeFrame(r io.Reader) ([]byte, error) {
	var lenBuf [4]byte
	if _, err := io.ReadFull(r, lenBuf[:]); err != nil {
		return nil, err
	}
	n := binary.LittleEndian.Uint32(lenBuf[:])
	if n == 0 || n > maxNativeMessageBytes {
		return nil, fmt.Errorf("browser: invalid native message length %d", n)
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(r, buf); err != nil {
		return nil, err
	}
	return buf, nil
}

func writeNativeFrame(w io.Writer, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if len(raw) > maxNativeMessageBytes {
		return fmt.Errorf("browser: native message response %d exceeds limit", len(raw))
	}
	frame := make([]byte, 4+len(raw))
	binary.LittleEndian.PutUint32(frame[:4], uint32(len(raw)))
	copy(frame[4:], raw)
	_, err = w.Write(frame)
	return err
}
