package browser

import (
	"context"
	"fmt"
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

func TestReadDevToolsEndpoint(t *testing.T) {
	t.Run("empty profile dir", func(t *testing.T) {
		_, err := ReadDevToolsEndpoint("")
		if err == nil || !strings.Contains(err.Error(), "chrome://inspect/#remote-debugging") {
			t.Fatalf("expected actionable remote-debugging error, got %v", err)
		}
	})

	t.Run("missing file", func(t *testing.T) {
		dir := t.TempDir()
		_, err := ReadDevToolsEndpoint(dir)
		if err == nil || !strings.Contains(err.Error(), "chrome://inspect/#remote-debugging") {
			t.Fatalf("expected actionable remote-debugging error, got %v", err)
		}
	})

	cases := []struct {
		name    string
		content string
		want    string
		wantErr bool
	}{
		{
			name:    "empty file",
			content: "",
			wantErr: true,
		},
		{
			name:    "single line only",
			content: "9222\n",
			wantErr: true,
		},
		{
			name:    "non-numeric port",
			content: "abc\n/devtools/browser/123\n",
			wantErr: true,
		},
		{
			name:    "port zero",
			content: "0\n/devtools/browser/123\n",
			wantErr: true,
		},
		{
			name:    "port above 65535",
			content: "70000\n/devtools/browser/123\n",
			wantErr: true,
		},
		{
			name:    "path missing leading slash",
			content: "9222\ndevtools/browser/123\n",
			wantErr: true,
		},
		{
			name:    "valid LF",
			content: "9222\n/devtools/browser/abc-def\n",
			want:    "ws://127.0.0.1:9222/devtools/browser/abc-def",
		},
		{
			name:    "valid CRLF",
			content: "43123\r\n/devtools/browser/xyz\r\n",
			want:    "ws://127.0.0.1:43123/devtools/browser/xyz",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "DevToolsActivePort"), []byte(tc.content), 0o600); err != nil {
				t.Fatalf("write DevToolsActivePort: %v", err)
			}
			got, err := ReadDevToolsEndpoint(dir)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got %q", got)
				}
				if !strings.Contains(err.Error(), "chrome://inspect/#remote-debugging") {
					t.Fatalf("expected actionable error mentioning chrome://inspect/#remote-debugging, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestResolveAttachEndpointHTTP(t *testing.T) {
	const wantWS = "ws://127.0.0.1:9333/devtools/browser/mock-id"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/json/version" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"webSocketDebuggerUrl":%q}`, wantWS)
	}))
	defer srv.Close()

	got, err := resolveAttachEndpoint(context.Background(), Config{
		Mode:        ModeAttach,
		CDPEndpoint: srv.URL,
	})
	if err != nil {
		t.Fatalf("resolveAttachEndpoint: %v", err)
	}
	if got != wantWS {
		t.Fatalf("got %q, want %q", got, wantWS)
	}

	wsDirect := "ws://127.0.0.1:9444/devtools/browser/direct"
	got, err = resolveAttachEndpoint(context.Background(), Config{
		Mode:        ModeAttach,
		CDPEndpoint: wsDirect,
	})
	if err != nil || got != wsDirect {
		t.Fatalf("ws passthrough failed: got (%q, %v), want %q", got, err, wsDirect)
	}

	if _, err := resolveAttachEndpoint(context.Background(), Config{
		Mode:        ModeAttach,
		CDPEndpoint: "ftp://127.0.0.1:9222",
	}); err == nil {
		t.Fatal("expected error for unsupported scheme")
	}
}

func TestModeAttachKeepsExternalBrowserAlive(t *testing.T) {
	chromeBin := findChromeBinary(t)
	profileDir, err := os.MkdirTemp("", "cua-attach-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}

	cmdCtx, cmdCancel := context.WithCancel(context.Background())
	var stderr safeBuffer
	cmd := exec.CommandContext(cmdCtx, chromeBin,
		"--headless",
		"--no-sandbox",
		"--no-first-run",
		"--no-default-browser-check",
		"--disable-gpu",
		"--disable-dev-shm-usage",
		"--disable-background-networking",
		"--disable-extensions",
		"--disable-sync",
		"--password-store=basic",
		"--use-mock-keychain",
		"--remote-debugging-port=0",
		"--user-data-dir="+profileDir,
		"about:blank",
	)
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		cmdCancel()
		_ = os.RemoveAll(profileDir)
		t.Fatalf("start external chrome: %v", err)
	}

	waitCh := make(chan error, 1)
	go func() {
		waitCh <- cmd.Wait()
	}()
	t.Cleanup(func() {
		cmdCancel()
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		select {
		case waitErr := <-waitCh:
			_ = waitErr
		case <-time.After(3 * time.Second):
		}
		_ = os.RemoveAll(profileDir)
	})

	wsURL := waitForDevToolsActivePort(t, profileDir, 15*time.Second, waitCh, &stderr)
	if !strings.HasPrefix(wsURL, "ws://127.0.0.1:") {
		t.Fatalf("unexpected wsURL %q", wsURL)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<!doctype html><html><head><title>Attach Test</title></head><body>
<h1>Attached Page</h1>
<input id="msg" type="text" aria-label="Message" />
<button id="btn" onclick="document.getElementById('out').textContent = document.getElementById('msg').value">Apply</button>
<div id="out" role="status">idle</div>
</body></html>`))
	}))
	defer srv.Close()

	eng := New(Config{
		Mode:        ModeAttach,
		UserDataDir: profileDir,
	})

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	tab, err := eng.OpenTab(ctx, srv.URL)
	if err != nil {
		t.Fatalf("OpenTab: %v", err)
	}

	snap, err := eng.Snapshot(ctx, SnapshotOptions{TabID: tab.ID})
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}

	inputRef := findRefByRoleAndName(t, snap.Elements, "textbox", "Message")
	btnRef := findRefByRoleAndName(t, snap.Elements, "button", "Apply")

	res, err := eng.Act(ctx, tab.ID, snap.ID, []Action{
		{Kind: ActFill, Ref: inputRef, Text: "hello-attach"},
		{Kind: ActClick, Ref: btnRef},
		{Kind: ActEvalJS, Text: `document.getElementById('out').textContent`},
	}, false, Hooks{})
	if err != nil {
		t.Fatalf("Act: %v", err)
	}
	if res.Completed != 3 {
		t.Fatalf("Completed = %d, want 3", res.Completed)
	}
	if res.EvalOutput != "hello-attach" {
		t.Fatalf("EvalOutput = %q, want %q", res.EvalOutput, "hello-attach")
	}

	if err := eng.CloseTab(ctx, tab.ID); err != nil {
		t.Fatalf("eng.CloseTab in ModeAttach: %v", err)
	}

	if err := eng.Close(); err != nil {
		t.Fatalf("eng.Close: %v", err)
	}

	// Verify the external Chrome process is still alive after Engine.Close().
	select {
	case err := <-waitCh:
		t.Fatalf("external Chrome exited after Engine.Close(): %v", err)
	case <-time.After(300 * time.Millisecond):
	}
}

type safeBuffer struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (s *safeBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}

func (s *safeBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}

func waitForDevToolsActivePort(t *testing.T, profileDir string, timeout time.Duration, waitCh chan error, stderr *safeBuffer) string {
	t.Helper()
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()

	for {
		if wsURL, err := ReadDevToolsEndpoint(profileDir); err == nil {
			return wsURL
		}
		select {
		case err := <-waitCh:
			waitCh <- err
			t.Fatalf("external Chrome exited before writing DevToolsActivePort: %v\nstderr:\n%s", err, stderr.String())
		case <-deadline.C:
			t.Fatalf("timed out waiting for DevToolsActivePort in %s\nstderr:\n%s", profileDir, stderr.String())
		case <-ticker.C:
		}
	}
}
