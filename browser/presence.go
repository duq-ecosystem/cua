package browser

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/cdproto/runtime"
	"github.com/chromedp/chromedp"
)

const (
	defaultPresenceColor = "#F59E0B"
	presenceHostID       = "__cua_presence_host"
)

func configPresenceActive(cfg Config) bool {
	if strings.TrimSpace(cfg.PresenceLabel) == "" {
		return false
	}
	return !cfg.Headless || cfg.forcePresenceForTest
}

func configPresenceSettings(cfg Config) (label, color string, active bool) {
	if !configPresenceActive(cfg) {
		return "", "", false
	}
	label = strings.TrimSpace(cfg.PresenceLabel)
	color = strings.TrimSpace(cfg.PresenceColor)
	if color == "" {
		color = defaultPresenceColor
	}
	return label, color, true
}

func (e *Engine) presenceActive() bool {
	return configPresenceActive(e.cfg)
}

func (e *Engine) presenceSettings() (label, color string, active bool) {
	return configPresenceSettings(e.cfg)
}

func (e *Engine) installTabPresence(opCtx context.Context, ts *tabSession) {
	label, color, active := e.presenceSettings()
	if !active || ts == nil {
		return
	}
	script := buildPresenceBootstrapScript(label, color)
	_, _ = chromedp.Call(opCtx, page.Enable, page.EnableParams{})
	if res, err := chromedp.Call(opCtx, page.AddScriptToEvaluateOnNewDocument, page.AddScriptToEvaluateOnNewDocumentParams{
		Source: script,
	}); err == nil {
		ts.presenceScriptID = res.Identifier
	}
	_, _ = chromedp.Call(opCtx, runtime.Evaluate, runtime.EvaluateParams{
		Expression:    script,
		ReturnByValue: boolPtr(true),
	})
}

func (e *Engine) ensureTabPresence(opCtx context.Context) {
	label, color, active := e.presenceSettings()
	if !active {
		return
	}
	_, _ = chromedp.Call(opCtx, runtime.Evaluate, runtime.EvaluateParams{
		Expression:    buildPresenceBootstrapScript(label, color),
		ReturnByValue: boolPtr(true),
	})
}

func (e *Engine) removeTabPresence(ts *tabSession) {
	if !e.presenceActive() || ts == nil || ts.ctx == nil || ts.ctx.Err() != nil {
		return
	}
	cleanCtx, cancel := context.WithTimeout(ts.ctx, 200*time.Millisecond)
	defer cancel()

	if ts.presenceScriptID != "" {
		_, _ = chromedp.Call(cleanCtx, page.RemoveScriptToEvaluateOnNewDocument, page.RemoveScriptToEvaluateOnNewDocumentParams{
			Identifier: ts.presenceScriptID,
		})
	}
	_, _ = chromedp.Call(cleanCtx, runtime.Evaluate, runtime.EvaluateParams{
		Expression:    removePresenceDOMScript,
		ReturnByValue: boolPtr(true),
	})
}

func setTabPresenceVisible(opCtx context.Context, visible bool) {
	display := "none"
	if visible {
		display = "block"
	}
	expr := fmt.Sprintf(
		`(() => { const h = document.getElementById(%q); if (h) h.style.setProperty('display', %q, 'important'); })()`,
		presenceHostID,
		display,
	)
	_, _ = chromedp.Call(opCtx, runtime.Evaluate, runtime.EvaluateParams{
		Expression:    expr,
		ReturnByValue: boolPtr(true),
	})
}

const removePresenceDOMScript = `(() => {
  window.__cua_presence_disabled = true;
  if (window.__cua_presence_obs) {
    try { window.__cua_presence_obs.disconnect(); } catch (_) {}
    window.__cua_presence_obs = null;
  }
  const h = document.getElementById("__cua_presence_host");
  if (h) h.remove();
})()`

func buildPresenceBootstrapScript(label, color string) string {
	labelJSON, _ := json.Marshal(label)
	colorJSON, _ := json.Marshal(color)
	hostIDJSON, _ := json.Marshal(presenceHostID)
	return fmt.Sprintf(`(() => {
  if (window.__cua_presence_disabled) return;
  const HOST_ID = %s;
  const LABEL = %s;
  const COLOR = %s;

  const mount = () => {
    if (window.__cua_presence_disabled) return;
    const root = document.documentElement;
    if (!root) return;
    if (document.getElementById(HOST_ID)) return;

    const host = document.createElement("cua-presence-overlay");
    host.id = HOST_ID;
    host.setAttribute("aria-hidden", "true");
    host.setAttribute("inert", "");
    host.setAttribute("role", "presentation");
    host.style.cssText = "all:initial !important; position:fixed !important; inset:0 !important; width:0 !important; height:0 !important; overflow:visible !important; pointer-events:none !important; user-select:none !important; z-index:2147483647 !important; display:block !important;";

    const shadow = host.attachShadow({ mode: "closed" });
    const style = document.createElement("style");
    style.textContent =
      ".frame{position:fixed;inset:0;pointer-events:none;box-sizing:border-box;border:3px solid " + COLOR + ";box-shadow:inset 0 0 12px " + COLOR + "40;z-index:2147483647;}" +
      ".badge{position:fixed;top:8px;right:12px;display:inline-flex;align-items:center;gap:6px;padding:3px 10px;border-radius:999px;background:rgba(15,17,21,0.88);color:#F9FAFB;border:1px solid " + COLOR + ";box-shadow:0 2px 8px rgba(0,0,0,0.35);font:600 11px/1.2 system-ui,-apple-system,sans-serif;letter-spacing:0.03em;pointer-events:none;user-select:none;z-index:2147483647;}" +
      ".dot{width:7px;height:7px;border-radius:50%%;background:" + COLOR + ";box-shadow:0 0 6px " + COLOR + ";}";

    const frame = document.createElement("div");
    frame.className = "frame";
    const badge = document.createElement("div");
    badge.className = "badge";
    const dot = document.createElement("span");
    dot.className = "dot";
    const txt = document.createElement("span");
    txt.textContent = LABEL;
    badge.appendChild(dot);
    badge.appendChild(txt);
    shadow.appendChild(style);
    shadow.appendChild(frame);
    shadow.appendChild(badge);
    root.appendChild(host);
  };

  mount();
  if (!document.documentElement) {
    window.addEventListener("DOMContentLoaded", mount, { once: true });
  }
  if (!window.__cua_presence_obs) {
    const startObserver = () => {
      if (!document.documentElement || window.__cua_presence_obs) return;
      const obs = new MutationObserver(() => {
        if (!window.__cua_presence_disabled && !document.getElementById(HOST_ID)) {
          mount();
        }
      });
      obs.observe(document.documentElement, { childList: true });
      window.__cua_presence_obs = obs;
    };
    if (document.documentElement) {
      startObserver();
    } else {
      window.addEventListener("DOMContentLoaded", startObserver, { once: true });
    }
  }
})()`, string(hostIDJSON), string(labelJSON), string(colorJSON))
}
