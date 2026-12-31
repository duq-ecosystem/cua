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
	case browserModeAuto:
		mode = browser.ModeAuto
	case browserModeAttach:
		mode = browser.ModeAttach
	default:
		return nil, nil, fmt.Errorf("unsupported browser mode %q (want %q, %q, or %q)", opts.Mode, browserModeAuto, browserModeManaged, browserModeAttach)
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

func (a *browserEngineAdapter) Act(ctx context.Context, tabID, snapshotID string, steps []cuamcp.BrowserAction, vision bool, hooks cuamcp.BrowserHooks) (cuamcp.BrowserActResult, error) {
	bSteps := make([]browser.Action, len(steps))
	for i, s := range steps {
		bSteps[i] = browser.Action{
			Kind:      browser.ActionKind(s.Kind),
			Ref:       s.Ref,
			X:         s.X,
			Y:         s.Y,
			ToRef:     s.ToRef,
			ToX:       s.ToX,
			ToY:       s.ToY,
			Text:      s.Text,
			Key:       s.Key,
			DeltaX:    s.DeltaX,
			DeltaY:    s.DeltaY,
			TimeoutMs: s.TimeoutMs,
		}
	}
	var bHooks browser.Hooks
	if hooks.OnStep != nil {
		onStep := hooks.OnStep
		bHooks.OnStep = func(index int, act browser.Action, bounds *cua.Rect) {
			onStep(index, cuamcp.BrowserAction{
				Kind:      cuamcp.BrowserActionKind(act.Kind),
				Ref:       act.Ref,
				X:         act.X,
				Y:         act.Y,
				ToRef:     act.ToRef,
				ToX:       act.ToX,
				ToY:       act.ToY,
				Text:      act.Text,
				Key:       act.Key,
				DeltaX:    act.DeltaX,
				DeltaY:    act.DeltaY,
				TimeoutMs: act.TimeoutMs,
			}, bounds)
		}
	}
	bHooks.ShouldInterrupt = hooks.ShouldInterrupt

	res, err := a.eng.Act(ctx, tabID, snapshotID, bSteps, vision, bHooks)
	return cuamcp.BrowserActResult{
		Completed:       res.Completed,
		Interrupted:     res.Interrupted,
		InterruptReason: res.InterruptReason,
		EvalOutput:      res.EvalOutput,
		Snapshot:        res.Snapshot,
	}, err
}
