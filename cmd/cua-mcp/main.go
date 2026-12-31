// Command cua-mcp exposes browser and desktop computer-use tools over an MCP stdio server.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync"
	"syscall"

	"github.com/duq-ecosystem/cua"
	"github.com/duq-ecosystem/cua/desktop"
	cuamcp "github.com/duq-ecosystem/cua/mcp"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	browserModeAuto    = "auto"
	browserModeManaged = "managed"
	browserModeAttach  = "attach"
)

type cliConfig struct {
	browser     bool
	desktop     bool
	headless    bool
	browserMode string
	cdpEndpoint string
	userDataDir string
	stateDir    string
	version     bool
}

type desktopOpenFunc func(stateDir string, env func(string) (string, bool)) (desktop.Driver, error)

type serverDeps struct {
	env            func(string) (string, bool)
	openDesktop    desktopOpenFunc
	browserFactory func(browserOptions) (cuamcp.BrowserBackend, func() error, error)
}

func main() {
	if err := runMain(); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "cua-mcp: %v\n", err)
		os.Exit(1)
	}
}

func runMain() error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	return run(ctx, os.Args[1:], os.Stdout, os.Stderr, &sdk.StdioTransport{}, serverDeps{})
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer, transport sdk.Transport, deps serverDeps) error {
	cfg, err := parseFlags(args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			var unused cliConfig
			fs := newFlagSet(&unused, stderr)
			fs.Usage()
			return nil
		}
		return err
	}

	if cfg.version {
		_, err := fmt.Fprintf(stdout, "cua-mcp %s\n", serverVersion())
		return err
	}

	server, cleanup, err := buildServer(cfg, deps)
	if err != nil {
		return err
	}
	defer func() {
		if cerr := cleanup(); cerr != nil && stderr != nil {
			_, _ = fmt.Fprintf(stderr, "cua-mcp: shutdown error: %v\n", cerr)
		}
	}()

	if err := server.Run(ctx, transport); err != nil {
		if ctx.Err() != nil && errors.Is(err, context.Canceled) {
			return nil
		}
		return err
	}
	return nil
}

func newFlagSet(cfg *cliConfig, output io.Writer) *flag.FlagSet {
	fs := flag.NewFlagSet("cua-mcp", flag.ContinueOnError)
	fs.SetOutput(output)
	fs.BoolVar(&cfg.browser, "browser", true, "enable browser MCP tools when a browser backend is linked")
	fs.BoolVar(&cfg.desktop, "desktop", true, "enable desktop screen MCP tools")
	fs.BoolVar(&cfg.headless, "headless", true, "run managed browser in headless mode")
	fs.StringVar(&cfg.browserMode, "browser-mode", browserModeManaged, `browser connection mode ("managed" or "attach")`)
	fs.StringVar(&cfg.cdpEndpoint, "cdp-endpoint", "", "Chrome DevTools Protocol WebSocket or HTTP endpoint for attach mode")
	fs.StringVar(&cfg.userDataDir, "user-data-dir", "", "persistent browser user data directory")
	fs.StringVar(&cfg.stateDir, "state-dir", "", "state directory for desktop backend permissions")
	fs.BoolVar(&cfg.version, "version", false, "print version information and exit")
	return fs
}

func parseFlags(args []string) (cliConfig, error) {
	var cfg cliConfig
	fs := newFlagSet(&cfg, io.Discard)
	if err := fs.Parse(args); err != nil {
		return cliConfig{}, err
	}
	if fs.NArg() > 0 {
		return cliConfig{}, fmt.Errorf("unexpected positional arguments: %v", fs.Args())
	}

	seen := make(map[string]bool)
	fs.Visit(func(f *flag.Flag) {
		seen[f.Name] = true
	})

	if seen["browser"] && !seen["desktop"] && cfg.browser {
		cfg.desktop = false
	}
	if seen["desktop"] && !seen["browser"] && cfg.desktop {
		cfg.browser = false
	}
	if !seen["browser-mode"] && strings.TrimSpace(cfg.cdpEndpoint) != "" {
		cfg.browserMode = browserModeAttach
	}

	switch cfg.browserMode {
	case browserModeAuto, browserModeManaged, browserModeAttach:
	default:
		return cliConfig{}, fmt.Errorf("invalid --browser-mode %q: must be %q, %q, or %q", cfg.browserMode, browserModeAuto, browserModeManaged, browserModeAttach)
	}
	return cfg, nil
}

func serverVersion() string {
	if info, ok := debug.ReadBuildInfo(); ok {
		v := strings.TrimSpace(info.Main.Version)
		if v != "" && v != "(devel)" {
			return v
		}
	}
	return cuamcp.DefaultServerVersion
}

func resolveStateDir(configured string) string {
	if strings.TrimSpace(configured) != "" {
		return configured
	}
	cfgDir, err := os.UserConfigDir()
	if err != nil || cfgDir == "" {
		return ""
	}
	return filepath.Join(cfgDir, "cua")
}

func buildServer(cfg cliConfig, deps serverDeps) (*sdk.Server, func() error, error) {
	mcpCfg := cuamcp.Config{
		Name:    cuamcp.DefaultServerName,
		Version: serverVersion(),
	}

	var closers []func() error
	cleanup := func() error {
		var errs []error
		for i := len(closers) - 1; i >= 0; i-- {
			if err := closers[i](); err != nil {
				errs = append(errs, err)
			}
		}
		return errors.Join(errs...)
	}

	browserFactory := deps.browserFactory
	if browserFactory == nil {
		browserFactory = newBrowserBackend
	}
	if cfg.browser && browserFactory != nil {
		bb, closeBrowser, err := browserFactory(browserOptions{
			Mode:        cfg.browserMode,
			Headless:    cfg.headless,
			CDPEndpoint: cfg.cdpEndpoint,
			UserDataDir: cfg.userDataDir,
		})
		if err != nil {
			_ = cleanup()
			return nil, nil, fmt.Errorf("initialize browser backend: %w", err)
		}
		if bb != nil {
			mcpCfg.Browser = bb
			if closeBrowser != nil {
				closers = append(closers, closeBrowser)
			}
		}
	}

	if cfg.desktop {
		db := newLazyDesktopBackend(cfg.stateDir, deps.env, deps.openDesktop)
		mcpCfg.Desktop = db
		closers = append(closers, db.Close)
	}

	return cuamcp.NewServer(mcpCfg), cleanup, nil
}

// lazyDesktopBackend defers opening desktop.Driver until a screen tool is invoked,
// allowing headless hosts without a graphical display to serve MCP cleanly.
type lazyDesktopBackend struct {
	stateDir string
	env      func(string) (string, bool)
	openFn   desktopOpenFunc

	mu     sync.Mutex
	driver desktop.Driver
	closed bool
}

var _ cuamcp.DesktopBackend = (*lazyDesktopBackend)(nil)

func newLazyDesktopBackend(stateDir string, env func(string) (string, bool), openFn desktopOpenFunc) *lazyDesktopBackend {
	if env == nil {
		env = os.LookupEnv
	}
	if openFn == nil {
		openFn = desktop.Open
	}
	return &lazyDesktopBackend{
		stateDir: resolveStateDir(stateDir),
		env:      env,
		openFn:   openFn,
	}
}

func (b *lazyDesktopBackend) getDriver() (desktop.Driver, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return nil, errors.New("cua/desktop: backend closed")
	}
	if b.driver != nil {
		return b.driver, nil
	}
	drv, err := b.openFn(b.stateDir, b.env)
	if err != nil {
		return nil, err
	}
	b.driver = drv
	return b.driver, nil
}

func (b *lazyDesktopBackend) Windows(ctx context.Context) ([]cuamcp.Window, error) {
	drv, err := b.getDriver()
	if err != nil {
		return nil, err
	}
	wins, err := drv.Windows(ctx)
	if err != nil {
		return nil, err
	}
	return mapWindows(wins), nil
}

func (b *lazyDesktopBackend) FocusWindow(ctx context.Context, id string) error {
	drv, err := b.getDriver()
	if err != nil {
		return err
	}
	return drv.FocusWindow(ctx, id)
}

func (b *lazyDesktopBackend) CloseWindow(ctx context.Context, id string) error {
	drv, err := b.getDriver()
	if err != nil {
		return err
	}
	return drv.CloseWindow(ctx, id)
}

func (b *lazyDesktopBackend) Snapshot(ctx context.Context, opts cuamcp.DesktopSnapshotOptions) (cua.Snapshot, error) {
	drv, err := b.getDriver()
	if err != nil {
		return cua.Snapshot{}, err
	}
	return drv.Snapshot(ctx, mapSnapshotOptions(opts))
}

func (b *lazyDesktopBackend) Act(ctx context.Context, snapshotID string, steps []cua.Action, vision bool, hooks cua.Hooks) (cua.ActResult, error) {
	drv, err := b.getDriver()
	if err != nil {
		return cua.ActResult{}, err
	}
	return drv.Act(ctx, snapshotID, steps, vision, hooks)
}

func (b *lazyDesktopBackend) Close() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.closed = true
	if b.driver == nil {
		return nil
	}
	err := b.driver.Close()
	b.driver = nil
	return err
}

func mapWindows(wins []desktop.Window) []cuamcp.Window {
	out := make([]cuamcp.Window, len(wins))
	for i, w := range wins {
		out[i] = cuamcp.Window{
			ID:      w.ID,
			Title:   w.Title,
			App:     w.App,
			Focused: w.Focused,
			Monitor: w.Monitor,
			Bounds:  w.Bounds,
		}
	}
	return out
}

func mapSnapshotOptions(opts cuamcp.DesktopSnapshotOptions) desktop.SnapshotOptions {
	var crop *cua.Rect
	if opts.Crop != nil {
		c := *opts.Crop
		crop = &c
	}
	return desktop.SnapshotOptions{
		WindowID: opts.WindowID,
		Vision:   opts.Vision,
		Marks:    opts.Marks,
		Crop:     crop,
		MaxEdge:  opts.MaxEdge,
	}
}
