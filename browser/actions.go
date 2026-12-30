package browser

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/dom"
	"github.com/chromedp/cdproto/input"
	"github.com/chromedp/cdproto/runtime"
	"github.com/chromedp/chromedp"
	"github.com/duq-ecosystem/cua"
)

// ActionKind identifies one browser interaction primitive (including browser-only navigate and eval_js).
type ActionKind string

const (
	ActClick       ActionKind = ActionKind(cua.ActClick)
	ActDoubleClick ActionKind = ActionKind(cua.ActDoubleClick)
	ActRightClick  ActionKind = ActionKind(cua.ActRightClick)
	ActHover       ActionKind = ActionKind(cua.ActHover)
	ActFill        ActionKind = ActionKind(cua.ActFill)
	ActType        ActionKind = ActionKind(cua.ActType)
	ActPress       ActionKind = ActionKind(cua.ActPress)
	ActSelect      ActionKind = ActionKind(cua.ActSelect)
	ActScroll      ActionKind = ActionKind(cua.ActScroll)
	ActDrag        ActionKind = ActionKind(cua.ActDrag)
	ActNavigate    ActionKind = "navigate"
	ActEvalJS      ActionKind = "eval_js"
	ActWaitSettle  ActionKind = ActionKind(cua.ActWaitSettle)
)

// Valid reports whether k is one of the 13 supported browser action primitives.
func (k ActionKind) Valid() bool {
	if cua.ActionKind(k).Valid() {
		return true
	}
	return k == ActNavigate || k == ActEvalJS
}

// Action describes a single browser step inside a batched Engine.Act call.
type Action struct {
	Kind      ActionKind `json:"kind"`
	Ref       string     `json:"ref,omitempty"`
	X         int        `json:"x,omitempty"`
	Y         int        `json:"y,omitempty"`
	ToX       int        `json:"to_x,omitempty"`
	ToY       int        `json:"to_y,omitempty"`
	Text      string     `json:"text,omitempty"`
	Key       string     `json:"key,omitempty"`
	DeltaX    int        `json:"delta_x,omitempty"`
	DeltaY    int        `json:"delta_y,omitempty"`
	TimeoutMs int        `json:"timeout_ms,omitempty"`
}

// Hooks connects optional step observation and human-takeover interruption callbacks to a browser Act batch.
type Hooks struct {
	OnStep          func(index int, act Action, bounds *cua.Rect)
	ShouldInterrupt func() (reason string, stop bool)
}

// ActResult reports the outcome of a batched browser Act execution, including any eval_js output and the refreshed Snapshot.
type ActResult struct {
	Completed       int          `json:"completed"`
	Interrupted     bool         `json:"interrupted,omitempty"`
	InterruptReason string       `json:"interrupt_reason,omitempty"`
	EvalOutput      string       `json:"eval_output,omitempty"`
	Snapshot        cua.Snapshot `json:"snapshot"`
}

// Act executes a sequence of browser actions on a tab against refs from snapshotID and returns a refreshed Snapshot.
func (e *Engine) Act(ctx context.Context, tabID, snapshotID string, steps []Action, vision bool, hooks Hooks) (ActResult, error) {
	ts, err := e.resolveTab(ctx, tabID)
	if err != nil {
		return ActResult{}, err
	}

	ts.mu.Lock()
	defer ts.mu.Unlock()

	resolvedTabID := ts.id
	snapOpts := SnapshotOptions{TabID: resolvedTabID, Vision: vision, Marks: vision}

	snapID := strings.TrimSpace(snapshotID)
	if snapID == "" {
		snapID = ts.latestSnapID
	}
	snapRefs := ts.snapshots[snapID]

	var evalOut string
	for i, step := range steps {
		if hooks.ShouldInterrupt != nil {
			if reason, stop := hooks.ShouldInterrupt(); stop {
				freshSnap, snapErr := e.captureAndStoreSnapshotLocked(ctx, ts, snapOpts)
				if snapErr != nil {
					return ActResult{
						Completed:       i,
						Interrupted:     true,
						InterruptReason: reason,
						EvalOutput:      evalOut,
					}, snapErr
				}
				return ActResult{
					Completed:       i,
					Interrupted:     true,
					InterruptReason: reason,
					EvalOutput:      evalOut,
					Snapshot:        freshSnap,
				}, nil
			}
		}

		opCtx, cancel := deriveOpContext(ts.ctx, ctx)
		target, err := resolveStepTarget(opCtx, step, snapID, snapRefs)
		if err != nil {
			cancel()
			freshSnap, _ := e.captureAndStoreSnapshotLocked(ctx, ts, snapOpts)
			return ActResult{
				Completed:  i,
				EvalOutput: evalOut,
				Snapshot:   freshSnap,
			}, fmt.Errorf("%w at step %d", err, i)
		}

		if hooks.OnStep != nil {
			hooks.OnStep(i, step, target.boundsPtr())
		}

		stepEval, err := executeActionStep(opCtx, step, target)
		releaseRemoteObject(opCtx, target.objectID)
		cancel()
		if err != nil {
			freshSnap, _ := e.captureAndStoreSnapshotLocked(ctx, ts, snapOpts)
			return ActResult{
				Completed:  i,
				EvalOutput: evalOut,
				Snapshot:   freshSnap,
			}, err
		}
		if step.Kind == ActEvalJS {
			evalOut = stepEval
		}
	}

	freshSnap, err := e.captureAndStoreSnapshotLocked(ctx, ts, snapOpts)
	if err != nil {
		return ActResult{
			Completed:  len(steps),
			EvalOutput: evalOut,
		}, err
	}
	return ActResult{
		Completed:  len(steps),
		EvalOutput: evalOut,
		Snapshot:   freshSnap,
	}, nil
}

type resolvedTarget struct {
	hasRef    bool
	backendID cdp.BackendNodeID
	objectID  runtime.RemoteObjectID
	bounds    cua.Rect
	hasBounds bool
}

func (t resolvedTarget) boundsPtr() *cua.Rect {
	if !t.hasBounds {
		return nil
	}
	r := t.bounds
	return &r
}

func (t resolvedTarget) center(step Action) (float64, float64) {
	if t.hasBounds {
		return float64(t.bounds.X) + float64(t.bounds.W)/2.0,
			float64(t.bounds.Y) + float64(t.bounds.H)/2.0
	}
	return float64(step.X), float64(step.Y)
}

func resolveStepTarget(opCtx context.Context, step Action, snapID string, snapRefs map[string]nodeEntry) (resolvedTarget, error) {
	refKey := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(step.Ref), "@"))
	if refKey == "" {
		return resolvedTarget{}, nil
	}

	entry, ok := snapRefs[refKey]
	if !ok {
		return resolvedTarget{}, fmt.Errorf("browser: unknown ref @%s in snapshot %q", refKey, snapID)
	}

	resNode, err := chromedp.Call(opCtx, dom.ResolveNode, dom.ResolveNodeParams{
		BackendNodeID: entry.backendID,
	})
	if err != nil || resNode.Object == nil || resNode.Object.ObjectID == "" {
		return resolvedTarget{}, fmt.Errorf("browser: stale ref @%s disappeared or detached", refKey)
	}

	const checkConnectedJS = `function() {
  if (!this || !this.isConnected) return false;
  if (this instanceof Element && window.getComputedStyle(this).visibility === 'hidden') return false;
  if (typeof this.scrollIntoView === 'function') {
    this.scrollIntoView({block: 'nearest', inline: 'nearest'});
  }
  return true;
}`
	callRes, err := chromedp.Call(opCtx, runtime.CallFunctionOn, runtime.CallFunctionOnParams{
		ObjectID:            resNode.Object.ObjectID,
		FunctionDeclaration: checkConnectedJS,
		ReturnByValue:       boolPtr(true),
	})
	if err != nil || !remoteBoolTrue(callRes) {
		releaseRemoteObject(opCtx, resNode.Object.ObjectID)
		return resolvedTarget{}, fmt.Errorf("browser: stale ref @%s disappeared or detached", refKey)
	}

	liveBounds, err := queryElementBounds(opCtx, entry.backendID)
	if err != nil || liveBounds.W <= 0 || liveBounds.H <= 0 {
		releaseRemoteObject(opCtx, resNode.Object.ObjectID)
		return resolvedTarget{}, fmt.Errorf("browser: stale ref @%s disappeared or detached", refKey)
	}

	return resolvedTarget{
		hasRef:    true,
		backendID: entry.backendID,
		objectID:  resNode.Object.ObjectID,
		bounds:    liveBounds,
		hasBounds: true,
	}, nil
}

func remoteBoolTrue(res runtime.CallFunctionOnResult) bool {
	if res.ExceptionDetails != nil || res.Result == nil {
		return false
	}
	return strings.TrimSpace(string(res.Result.Value)) == "true"
}

func executeActionStep(opCtx context.Context, step Action, target resolvedTarget) (string, error) {
	switch step.Kind {
	case ActClick:
		cx, cy := target.center(step)
		return "", chromedp.Do(opCtx, chromedp.MouseClickXY(cx, cy, chromedp.ButtonLeft, chromedp.ClickCount(1)))
	case ActDoubleClick:
		cx, cy := target.center(step)
		return "", chromedp.Do(opCtx,
			chromedp.MouseClickXY(cx, cy, chromedp.ButtonLeft, chromedp.ClickCount(1)),
			chromedp.MouseClickXY(cx, cy, chromedp.ButtonLeft, chromedp.ClickCount(2)),
		)
	case ActRightClick:
		cx, cy := target.center(step)
		return "", chromedp.Do(opCtx, chromedp.MouseClickXY(cx, cy, chromedp.ButtonRight, chromedp.ClickCount(1)))
	case ActHover:
		cx, cy := target.center(step)
		return "", chromedp.Do(opCtx, chromedp.MouseEvent(input.DispatchMouseEventTypeMouseMoved, cx, cy))
	case ActFill:
		return "", fillElement(opCtx, target, step.Text)
	case ActType:
		return "", typeText(opCtx, target, step.Text)
	case ActPress:
		return "", pressKey(opCtx, target, step)
	case ActSelect:
		return "", selectOption(opCtx, target, step.Text)
	case ActScroll:
		cx, cy := target.center(step)
		if !target.hasBounds && step.X == 0 && step.Y == 0 {
			if vpW, vpH, err := queryViewport(opCtx); err == nil {
				cx = float64(vpW) / 2.0
				cy = float64(vpH) / 2.0
			}
		}
		return "", dispatchMouseWheel(opCtx, cx, cy, float64(step.DeltaX), float64(step.DeltaY))
	case ActDrag:
		fromX, fromY := target.center(step)
		return "", chromedp.Do(opCtx, chromedp.DragAndDropXY(fromX, fromY, float64(step.ToX), float64(step.ToY)))
	case ActNavigate:
		return "", chromedp.Do(opCtx, chromedp.Navigate(step.Text))
	case ActEvalJS:
		return evalJS(opCtx, step.Text)
	case ActWaitSettle:
		return "", waitSettle(opCtx, step.TimeoutMs)
	default:
		return "", fmt.Errorf("browser: unsupported action kind %q", step.Kind)
	}
}

// mouseWheelParams serializes both deltaX and deltaY even when zero, as Chromium's
// Input.dispatchMouseEvent mouseWheel handler rejects requests where omitzero drops deltaX or deltaY.
type mouseWheelParams struct {
	Type   input.DispatchMouseEventType `json:"type"`
	X      float64                      `json:"x"`
	Y      float64                      `json:"y"`
	DeltaX float64                      `json:"deltaX"`
	DeltaY float64                      `json:"deltaY"`
}

var dispatchMouseWheelCmd = cdp.Command[mouseWheelParams, cdp.Empty]{Method: input.CommandDispatchMouseEvent}

func dispatchMouseWheel(opCtx context.Context, x, y, deltaX, deltaY float64) error {
	if _, err := chromedp.Call(opCtx, dispatchMouseWheelCmd, mouseWheelParams{
		Type:   input.DispatchMouseEventTypeMouseWheel,
		X:      x,
		Y:      y,
		DeltaX: deltaX,
		DeltaY: deltaY,
	}); err != nil {
		return err
	}
	// Chromium commits mouseWheel scrolling asynchronously on the compositor frame;
	// wait for a paint tick so subsequent actions and snapshots observe updated scroll offsets.
	_, _ = chromedp.Call(opCtx, runtime.Evaluate, runtime.EvaluateParams{
		Expression:    `new Promise(function(r) { if (document.hidden) { setTimeout(r, 0); } else { requestAnimationFrame(function() { requestAnimationFrame(r); }); } })`,
		AwaitPromise:  boolPtr(true),
		ReturnByValue: boolPtr(true),
	})
	return opCtx.Err()
}

func releaseRemoteObject(opCtx context.Context, objID runtime.RemoteObjectID) {
	if objID == "" {
		return
	}
	_, _ = chromedp.Call(opCtx, runtime.ReleaseObject, runtime.ReleaseObjectParams{ObjectID: objID})
}

func resolveTargetObjectID(opCtx context.Context, target resolvedTarget) (runtime.RemoteObjectID, error) {
	if target.hasRef && target.objectID != "" {
		return target.objectID, nil
	}
	res, err := chromedp.Call(opCtx, runtime.Evaluate, runtime.EvaluateParams{
		Expression:    "document.activeElement",
		ReturnByValue: boolPtr(false),
	})
	if err != nil {
		return "", err
	}
	if res.ExceptionDetails != nil || res.Result == nil || res.Result.ObjectID == "" {
		return "", errors.New("browser: no active element")
	}
	return res.Result.ObjectID, nil
}

func fillElement(opCtx context.Context, target resolvedTarget, value string) error {
	objID, err := resolveTargetObjectID(opCtx, target)
	if err != nil {
		return err
	}
	if !target.hasRef {
		defer releaseRemoteObject(opCtx, objID)
	}
	const fillJS = `function(val) {
  const el = this;
  if (!el || el === document.body && !el.isContentEditable) {
    throw new Error("no fillable target element");
  }
  if (typeof el.focus === "function") el.focus();
  if (el.isContentEditable) {
    el.textContent = val;
  } else {
    let proto = null;
    if (el.tagName === "TEXTAREA") {
      proto = window.HTMLTextAreaElement && window.HTMLTextAreaElement.prototype;
    } else if (el.tagName === "INPUT") {
      proto = window.HTMLInputElement && window.HTMLInputElement.prototype;
    }
    const desc = proto ? Object.getOwnPropertyDescriptor(proto, "value") : null;
    if (desc && typeof desc.set === "function") {
      desc.set.call(el, val);
    } else {
      el.value = val;
    }
  }
  el.dispatchEvent(new Event("input", { bubbles: true }));
  el.dispatchEvent(new Event("change", { bubbles: true }));
}`
	res, err := chromedp.Call(opCtx, runtime.CallFunctionOn, runtime.CallFunctionOnParams{
		ObjectID:            objID,
		FunctionDeclaration: fillJS,
		Arguments: []*runtime.CallArgument{
			{Value: mustJSONBytes(value)},
		},
		ReturnByValue: boolPtr(true),
	})
	if err != nil {
		return err
	}
	if res.ExceptionDetails != nil {
		return fmt.Errorf("browser: fill failed: %s", formatException(res.ExceptionDetails))
	}
	return nil
}

func selectOption(opCtx context.Context, target resolvedTarget, want string) error {
	objID, err := resolveTargetObjectID(opCtx, target)
	if err != nil {
		return err
	}
	if !target.hasRef {
		defer releaseRemoteObject(opCtx, objID)
	}
	const selectJS = `function(want) {
  const el = this;
  if (!el || el.tagName !== "SELECT") {
    throw new Error("target element is not a <select>");
  }
  const opts = Array.from(el.options || []);
  const match = opts.find(function(o) {
    return o.value === want || o.label === want || (o.textContent || "").trim() === want;
  });
  if (!match) {
    throw new Error("option not found: " + want);
  }
  match.selected = true;
  el.dispatchEvent(new Event("input", { bubbles: true }));
  el.dispatchEvent(new Event("change", { bubbles: true }));
  return match.value;
}`
	res, err := chromedp.Call(opCtx, runtime.CallFunctionOn, runtime.CallFunctionOnParams{
		ObjectID:            objID,
		FunctionDeclaration: selectJS,
		Arguments: []*runtime.CallArgument{
			{Value: mustJSONBytes(want)},
		},
		ReturnByValue: boolPtr(true),
	})
	if err != nil {
		return err
	}
	if res.ExceptionDetails != nil {
		return fmt.Errorf("browser: select failed: %s", formatException(res.ExceptionDetails))
	}
	return nil
}

func evalJS(opCtx context.Context, expr string) (string, error) {
	res, err := chromedp.Call(opCtx, runtime.Evaluate, runtime.EvaluateParams{
		Expression:    expr,
		AwaitPromise:  boolPtr(true),
		ReturnByValue: boolPtr(true),
	})
	if err != nil {
		return "", err
	}
	if res.ExceptionDetails != nil {
		return "", fmt.Errorf("browser: eval_js exception: %s", formatException(res.ExceptionDetails))
	}
	if res.Result == nil || res.Result.Type == runtime.RemoteObjectTypeUndefined {
		return "", nil
	}
	if len(res.Result.Value) > 0 {
		raw := string(res.Result.Value)
		if unquoted, ok := tryUnquoteString(raw); ok {
			return unquoted, nil
		}
		return raw, nil
	}
	return res.Result.Description, nil
}

func tryUnquoteString(raw string) (string, bool) {
	if len(raw) >= 2 && raw[0] == '"' && raw[len(raw)-1] == '"' {
		var s string
		if err := json.Unmarshal([]byte(raw), &s); err == nil {
			return s, true
		}
	}
	return "", false
}

func formatException(ex *runtime.ExceptionDetails) string {
	if ex == nil {
		return "unknown error"
	}
	if ex.Exception != nil && ex.Exception.Description != "" {
		return ex.Exception.Description
	}
	if ex.Text != "" {
		return ex.Text
	}
	return "script exception"
}
