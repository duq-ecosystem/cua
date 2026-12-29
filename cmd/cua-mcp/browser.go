package main

import (
	"context"
	"fmt"

	"github.com/duq-ecosystem/cua"
	"github.com/duq-ecosystem/cua/browser"
	cuamcp "github.com/duq-ecosystem/cua/mcp"
)

// browserOptions configures a browser automation backend constructed for cua-mcp.
type browserOptions struct {
	Mode        string
	Headless    bool
	CDPEndpoint string
	UserDataDir string
}

// newBrowserBackend constructs a browser backend backed by cua/browser and its Close hook.
var newBrowserBackend = func(opts browserOptions) (cuamcp.BrowserBackend, func() error, error) {
	var mode browser.Mode
	switch opts.Mode {
	case "", browserModeManaged:
		mode = browser.ModeManaged
	case browserModeAttach:
		mode = browser.ModeAttach
	default:
		return nil, nil, fmt.Errorf("unsupported browser mode %q (want %q or %q)", opts.Mode, browserModeManaged, browserModeAttach)
	}

	eng := browser.New(browser.Config{
		Mode:        mode,
		Headless:    opts.Headless,
		CDPEndpoint: opts.CDPEndpoint,
		UserDataDir: opts.UserDataDir,
	})
	return &browserEngineAdapter{eng: eng}, eng.Close, nil
}

type browserEngineAdapter struct {
	eng *browser.Engine
}

func (a *browserEngineAdapter) Tabs(ctx context.Context) ([]cuamcp.Tab, error) {
	tabs, err := a.eng.Tabs(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]cuamcp.Tab, len(tabs))
	for i, t := range tabs {
		out[i] = cuamcp.Tab{
			ID:     t.ID,
			URL:    t.URL,
			Title:  t.Title,
			Active: t.Active,
		}
	}
	return out, nil
}

func (a *browserEngineAdapter) OpenTab(ctx context.Context, rawURL string) (cuamcp.Tab, error) {
	t, err := a.eng.OpenTab(ctx, rawURL)
	if err != nil {
		return cuamcp.Tab{}, err
	}
	return cuamcp.Tab{
		ID:     t.ID,
		URL:    t.URL,
		Title:  t.Title,
		Active: t.Active,
	}, nil
}

func (a *browserEngineAdapter) ActivateTab(ctx context.Context, tabID string) error {
	return a.eng.ActivateTab(ctx, tabID)
}

func (a *browserEngineAdapter) CloseTab(ctx context.Context, tabID string) error {
	return a.eng.CloseTab(ctx, tabID)
}

func (a *browserEngineAdapter) Snapshot(ctx context.Context, opts cuamcp.BrowserSnapshotOptions) (cua.Snapshot, error) {
	return a.eng.Snapshot(ctx, browser.SnapshotOptions{
		TabID:   opts.TabID,
		Vision:  opts.Vision,
		Marks:   opts.Marks,
		MaxEdge: opts.MaxEdge,
	})
}

func (a *browserEngineAdapter) Act(ctx context.Context, tabID, snapshotID string, steps []cua.Action, vision bool, hooks cua.Hooks) (cua.ActResult, error) {
	return a.eng.Act(ctx, tabID, snapshotID, steps, vision, hooks)
}
