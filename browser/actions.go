package browser

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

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
	ActWait        ActionKind = ActionKind(cua.ActWait)
	ActWaitSettle  ActionKind = ActionKind(cua.ActWaitSettle)
)

// Valid reports whether k is one of the 14 supported browser action primitives.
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
	ToRef     string     `json:"to_ref,omitempty"`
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

const interruptPollInterval = 50 * time.Millisecond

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

	var (
		batchTracker     *settleTracker
		stopBatchTracker context.CancelFunc
	)
	if stepsContainWaitSettle(steps) {
		setupCtx, setupCancel := deriveOpContext(ts.ctx, ctx)
		_ = enableSettleDomains(setupCtx)
		setupCancel()

		listenCtx, listenCancel := deriveOpContext(ts.ctx, ctx)
		t := newSettleTracker()
		if err := chromedp.Listen(listenCtx, t.onEvent); err == nil {
			batchTracker = t
			stopBatchTracker = listenCancel
		} else {
			listenCancel()
		}
	}
	if stopBatchTracker != nil {
		defer stopBatchTracker()
	}

	var evalOut string
	for i, step := range steps {
		if hooks.ShouldInterrupt != nil {
			if reason, stop := hooks.ShouldInterrupt(); stop {
				return e.interruptedActResultLocked(ctx, ts, snapOpts, i, reason, evalOut)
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
		execStep := step
		if step.Kind == ActDrag && strings.TrimSpace(step.ToRef) != "" {
			toTarget, toErr := resolveRefTarget(opCtx, step.ToRef, snapID, snapRefs)
			releaseRemoteObject(opCtx, toTarget.objectID)
			if toErr != nil {
				releaseRemoteObject(opCtx, target.objectID)
				cancel()
				freshSnap, _ := e.captureAndStoreSnapshotLocked(ctx, ts, snapOpts)
				return ActResult{
					Completed:  i,
					EvalOutput: evalOut,
					Snapshot:   freshSnap,
				}, fmt.Errorf("%w at step %d", toErr, i)
			}
			execStep.ToX = toTarget.bounds.X + toTarget.bounds.W/2
			execStep.ToY = toTarget.bounds.Y + toTarget.bounds.H/2
		}

		if hooks.OnStep != nil {
			hooks.OnStep(i, step, target.boundsPtr())
		}

		stepEval, interrupted, reason, err := runActionStep(opCtx, execStep, target, batchTracker, hooks.ShouldInterrupt)
		if err == nil && !interrupted && step.Kind == ActNavigate {
			e.ensureTabPresence(opCtx)
		}
		releaseRemoteObject(opCtx, target.objectID)
		cancel()
		if interrupted {
			return e.interruptedActResultLocked(ctx, ts, snapOpts, i, reason, evalOut)
		}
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

	if hooks.ShouldInterrupt != nil {
		if reason, stop := hooks.ShouldInterrupt(); stop {
			return e.interruptedActResultLocked(ctx, ts, snapOpts, len(steps), reason, evalOut)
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

func (e *Engine) interruptedActResultLocked(
	callerCtx context.Context,
	ts *tabSession,
	snapOpts SnapshotOptions,
	completed int,
	reason string,
	evalOut string,
) (ActResult, error) {
	freshSnap, snapErr := e.captureAndStoreSnapshotLocked(callerCtx, ts, snapOpts)
	if snapErr != nil {
		return ActResult{
			Completed:       completed,
			Interrupted:     true,
			InterruptReason: reason,
			EvalOutput:      evalOut,
		}, snapErr
	}
	return ActResult{
		Completed:       completed,
		Interrupted:     true,
		InterruptReason: reason,
		EvalOutput:      evalOut,
		Snapshot:        freshSnap,
	}, nil
}

func stepsContainWaitSettle(steps []Action) bool {
	for _, s := range steps {
		if s.Kind == ActWaitSettle {
			return true
		}
	}
	return false
}

func runActionStep(
	opCtx context.Context,
	step Action,
	target resolvedTarget,
	tracker *settleTracker,
	shouldInterrupt func() (string, bool),
) (evalOut string, interrupted bool, reason string, err error) {
	if (step.Kind != ActWaitSettle && step.Kind != ActWait) || shouldInterrupt == nil {
		out, execErr := executeActionStep(opCtx, step, target, tracker)
		return out, false, "", execErr
	}

	stepCtx, stepCancel := context.WithCancel(opCtx)
	pollCtx, pollCancel := context.WithCancel(stepCtx)
	pollDone := make(chan struct{})

	var (
		trig       bool
		trigReason string
	)
	go func() {
		defer close(pollDone)
		ticker := time.NewTicker(interruptPollInterval)
		defer ticker.Stop()
		for {
			select {
			case <-pollCtx.Done():
				return
			case <-ticker.C:
				if r, stop := shouldInterrupt(); stop {
					trig = true
					trigReason = r
					stepCancel()
					return
				}
			}
		}
	}()

	out, execErr := executeActionStep(stepCtx, step, target, tracker)
	pollCancel()
	<-pollDone
	stepCancel()

	if trig {
		return out, true, trigReason, nil
	}
	return out, false, "", execErr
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
	return resolveRefTarget(opCtx, step.Ref, snapID, snapRefs)
}

func resolveRefTarget(opCtx context.Context, rawRef, snapID string, snapRefs map[string]nodeEntry) (resolvedTarget, error) {
	refKey := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(rawRef), "@"))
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

	quads, err := queryElementQuads(opCtx, entry.backendID)
	if err != nil || len(quads) == 0 {
		releaseRemoteObject(opCtx, resNode.Object.ObjectID)
		return resolvedTarget{}, fmt.Errorf("browser: stale ref @%s disappeared or detached", refKey)
	}
	liveBounds, ok := boundingRectFromQuads(quads)
	if !ok || liveBounds.W <= 0 || liveBounds.H <= 0 {
		releaseRemoteObject(opCtx, resNode.Object.ObjectID)
		return resolvedTarget{}, fmt.Errorf("browser: stale ref @%s disappeared or detached", refKey)
	}

	vpW, vpH, err := queryViewport(opCtx)
	if err != nil {
		releaseRemoteObject(opCtx, resNode.Object.ObjectID)
		return resolvedTarget{}, err
	}
	if vpW > 0 && vpH > 0 {
		if vis, visOK := visibleViewportBoundsFromQuads(quads, vpW, vpH, true); visOK {
			liveBounds = vis
		} else if vis, visOK := intersectRect(liveBounds, cua.Rect{X: 0, Y: 0, W: vpW, H: vpH}); visOK {
			liveBounds = vis
		}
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

func executeActionStep(opCtx context.Context, step Action, target resolvedTarget, tracker *settleTracker) (string, error) {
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
	case ActionKind(cua.ActWait):
		return "", waitFixedDuration(opCtx, step.TimeoutMs)
	case ActWaitSettle:
		return "", waitSettle(opCtx, step.TimeoutMs, tracker)
	default:
		return "", fmt.Errorf("browser: unsupported action kind %q", step.Kind)
	}
}

func waitFixedDuration(opCtx context.Context, timeoutMs int) error {
	d := time.Duration(timeoutMs) * time.Millisecond
	if d <= 0 {
		d = time.Second
	} else if d > 30*time.Second {
		d = 30 * time.Second
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-opCtx.Done():
		return opCtx.Err()
	case <-t.C:
		return nil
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

const editableTargetHelpersJS = `
  const nonTextInputTypes = {
    hidden: true,
    checkbox: true,
    radio: true,
    button: true,
    submit: true,
    reset: true,
    image: true,
    file: true
  };
  const editableDescendantSelector = [
    'input:not([type="hidden"]):not([type="checkbox"]):not([type="radio"]):not([type="button"]):not([type="submit"]):not([type="reset"]):not([type="image"]):not([type="file"]):not([disabled])',
    'textarea:not([disabled])',
    '[contenteditable="true"]',
    '[contenteditable=""]',
    '[contenteditable="plaintext-only"]',
    '[contenteditable]'
  ].join(', ');
  const isElementVisible = function(node) {
    if (!node || node.nodeType !== 1) return false;
    const w = (node.ownerDocument && node.ownerDocument.defaultView) || window;
    const style = w.getComputedStyle(node);
    return style.display !== "none" && style.visibility !== "hidden";
  };
  const isDirectlyEditable = function(node) {
    if (!node || node.nodeType !== 1) return false;
    if (node.isContentEditable) return true;
    if (node.tagName === "TEXTAREA") return !node.disabled;
    if (node.tagName === "INPUT") {
      const t = (node.getAttribute("type") || node.type || "text").toLowerCase();
      return !node.disabled && !nonTextInputTypes[t];
    }
    return false;
  };
  const collectEditableCandidates = function(root, out) {
    if (!root) return;
    if (root.shadowRoot) {
      collectEditableCandidates(root.shadowRoot, out);
    }
    if (typeof root.querySelectorAll === "function") {
      const matches = root.querySelectorAll(editableDescendantSelector);
      for (let i = 0; i < matches.length; i++) {
        if (isDirectlyEditable(matches[i])) {
          out.push(matches[i]);
        }
      }
      const all = root.querySelectorAll("*");
      for (let i = 0; i < all.length; i++) {
        if (all[i].shadowRoot) {
          collectEditableCandidates(all[i].shadowRoot, out);
        }
      }
    }
  };
  const findEditableDescendant = function(root) {
    if (!root) return null;
    if (root.tagName === "LABEL" && root.control && isDirectlyEditable(root.control)) {
      return root.control;
    }
    const candidates = [];
    collectEditableCandidates(root, candidates);
    for (let i = 0; i < candidates.length; i++) {
      if (isElementVisible(candidates[i])) {
        return candidates[i];
      }
    }
    return candidates.length > 0 ? candidates[0] : null;
  };
  const findCustomValueSetter = function(node) {
    if (!node || typeof node.tagName !== "string" || !node.tagName.includes("-")) {
      return null;
    }
    let proto = Object.getPrototypeOf(node);
    while (proto && proto !== HTMLElement.prototype && proto !== Element.prototype && proto !== Object.prototype) {
      const desc = Object.getOwnPropertyDescriptor(proto, "value");
      if (desc && typeof desc.set === "function") {
        return desc.set;
      }
      proto = Object.getPrototypeOf(proto);
    }
    return null;
  };`

func fillElement(opCtx context.Context, target resolvedTarget, value string) error {
	objID, err := resolveTargetObjectID(opCtx, target)
	if err != nil {
		return err
	}
	if !target.hasRef {
		defer releaseRemoteObject(opCtx, objID)
	}
	const fillJS = "function(val) {" + editableTargetHelpersJS + `
  const el = this;
  if (!el || ((el === document.body || el === document.documentElement) && !el.isContentEditable)) {
    throw new Error("no fillable target element");
  }
  let targetEl = null;
  let customSetter = null;
  if (isDirectlyEditable(el)) {
    targetEl = el;
  } else {
    targetEl = findEditableDescendant(el);
    if (!targetEl) {
      customSetter = findCustomValueSetter(el);
      if (customSetter) {
        targetEl = el;
      }
    }
  }
  if (!targetEl) {
    throw new Error("target element is not editable");
  }

  const doc = targetEl.ownerDocument || document;
  const win = doc.defaultView || window;
  if (typeof targetEl.focus === "function") {
    targetEl.focus();
  }

  if (targetEl.isContentEditable) {
    const prevText = targetEl.textContent || "";
    const prevHTML = targetEl.innerHTML;
    const sel = win.getSelection ? win.getSelection() : null;
    const selectAllContents = function() {
      const range = doc.createRange();
      range.selectNodeContents(targetEl);
      if (sel) {
        sel.removeAllRanges();
        sel.addRange(range);
        if (targetEl.getRootNode && targetEl.getRootNode() !== doc && typeof sel.setBaseAndExtent === "function") {
          sel.setBaseAndExtent(targetEl, 0, targetEl, targetEl.childNodes.length);
        }
      }
      return range;
    };

    selectAllContents();

    if (val === "") {
      const notCanceled = targetEl.dispatchEvent(new win.InputEvent("beforeinput", {
        bubbles: true,
        cancelable: true,
        composed: true,
        inputType: "deleteContentBackward",
        data: null
      }));
      if (notCanceled) {
        doc.execCommand("delete", false, null);
        if ((targetEl.textContent || "") !== "") {
          const range = selectAllContents();
          range.deleteContents();
          targetEl.dispatchEvent(new win.InputEvent("input", {
            bubbles: true,
            composed: true,
            inputType: "deleteContentBackward",
            data: null
          }));
        }
      }
    } else {
      const notCanceled = targetEl.dispatchEvent(new win.InputEvent("beforeinput", {
        bubbles: true,
        cancelable: true,
        composed: true,
        inputType: "insertText",
        data: val
      }));
      if (notCanceled) {
        const ok = doc.execCommand("insertText", false, val);
        const unchanged = prevText !== val && (targetEl.textContent || "") === prevText && targetEl.innerHTML === prevHTML;
        if (!ok || unchanged) {
          const range = selectAllContents();
          range.deleteContents();
          const tn = doc.createTextNode(val);
          range.insertNode(tn);
          range.setStartAfter(tn);
          range.collapse(true);
          if (sel) {
            sel.removeAllRanges();
            sel.addRange(range);
          }
          targetEl.dispatchEvent(new win.InputEvent("input", {
            bubbles: true,
            composed: true,
            inputType: "insertText",
            data: val
          }));
        }
      }
    }
    targetEl.dispatchEvent(new win.Event("change", { bubbles: true }));
    return;
  }

  if (customSetter) {
    customSetter.call(targetEl, val);
  } else {
    let proto = null;
    if (targetEl.tagName === "TEXTAREA") {
      proto = win.HTMLTextAreaElement && win.HTMLTextAreaElement.prototype;
    } else if (targetEl.tagName === "INPUT") {
      proto = win.HTMLInputElement && win.HTMLInputElement.prototype;
    }
    const desc = proto ? Object.getOwnPropertyDescriptor(proto, "value") : null;
    if (desc && typeof desc.set === "function") {
      desc.set.call(targetEl, val);
    } else {
      targetEl.value = val;
    }
  }
  targetEl.dispatchEvent(new win.InputEvent("input", {
    bubbles: true,
    composed: true,
    inputType: "insertText",
    data: val
  }));
  targetEl.dispatchEvent(new win.Event("change", { bubbles: true }));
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
  if (!el || el === document.body || el === document.documentElement) {
    throw new Error("target element is not a <select>");
  }
  const collectSelects = function(root, out) {
    if (!root) return;
    if (root.shadowRoot) {
      collectSelects(root.shadowRoot, out);
    }
    if (typeof root.querySelectorAll === "function") {
      const direct = root.querySelectorAll("select");
      for (let i = 0; i < direct.length; i++) {
        out.push(direct[i]);
      }
      const all = root.querySelectorAll("*");
      for (let i = 0; i < all.length; i++) {
        if (all[i].shadowRoot) {
          collectSelects(all[i].shadowRoot, out);
        }
      }
    }
  };
  let selectEl = null;
  if (el.tagName === "SELECT") {
    selectEl = el;
  } else if (el.tagName === "LABEL" && el.control && el.control.tagName === "SELECT") {
    selectEl = el.control;
  } else {
    const inner = [];
    collectSelects(el, inner);
    if (inner.length === 1) {
      selectEl = inner[0];
    }
  }
  if (!selectEl || selectEl.tagName !== "SELECT") {
    throw new Error("target element is not a <select>");
  }
  const opts = Array.from(selectEl.options || []);
  const match = opts.find(function(o) {
    return o.value === want || o.label === want || (o.textContent || "").trim() === want;
  });
  if (!match) {
    throw new Error("option not found: " + want);
  }
  const doc = selectEl.ownerDocument || document;
  const win = doc.defaultView || window;
  if (typeof selectEl.focus === "function") {
    selectEl.focus();
  }
  match.selected = true;
  const proto = win.HTMLSelectElement && win.HTMLSelectElement.prototype;
  const desc = proto ? Object.getOwnPropertyDescriptor(proto, "value") : null;
  if (desc && typeof desc.set === "function") {
    desc.set.call(selectEl, match.value);
  }
  if (!match.selected) {
    match.selected = true;
  }
  selectEl.dispatchEvent(new win.Event("input", { bubbles: true, composed: true }));
  selectEl.dispatchEvent(new win.Event("change", { bubbles: true }));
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
