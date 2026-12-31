package browser

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode"

	"github.com/chromedp/cdproto/dom"
	"github.com/chromedp/cdproto/input"
	"github.com/chromedp/cdproto/runtime"
	"github.com/chromedp/chromedp"
	"github.com/chromedp/chromedp/kb"
)

const focusEditableOrSelfJS = "function() {" + editableTargetHelpersJS + `
  const el = this;
  if (!el) return false;
  let focusEl = el;
  if (!isDirectlyEditable(el) && !findCustomValueSetter(el)) {
    const inner = findEditableDescendant(el);
    if (inner) {
      focusEl = inner;
    } else if (el.tagName === "LABEL" && el.control) {
      focusEl = el.control;
    }
  }
  const doc = focusEl.ownerDocument || document;
  const getDeepActive = function(root) {
    let a = root.activeElement;
    while (a && a.shadowRoot && a.shadowRoot.activeElement) {
      a = a.shadowRoot.activeElement;
    }
    return a;
  };
  if (getDeepActive(doc) === focusEl) {
    return true;
  }
  if (typeof focusEl.focus === "function") {
    focusEl.focus({ preventScroll: true });
  }
  return getDeepActive(doc) === focusEl;
}`

func focusTargetIfRef(opCtx context.Context, target resolvedTarget) error {
	if !target.hasRef {
		return nil
	}
	if target.objectID != "" {
		res, err := chromedp.Call(opCtx, runtime.CallFunctionOn, runtime.CallFunctionOnParams{
			ObjectID:            target.objectID,
			FunctionDeclaration: focusEditableOrSelfJS,
			ReturnByValue:       boolPtr(true),
		})
		if err == nil && remoteBoolTrue(res) {
			return nil
		}
	}
	_, err := chromedp.Call(opCtx, dom.Focus, dom.FocusParams{BackendNodeID: target.backendID})
	return err
}

func typeText(opCtx context.Context, target resolvedTarget, text string) error {
	if err := focusTargetIfRef(opCtx, target); err != nil {
		return err
	}
	if text == "" {
		return nil
	}

	var mapped strings.Builder
	flushMapped := func() error {
		if mapped.Len() == 0 {
			return nil
		}
		err := chromedp.Do(opCtx, chromedp.KeyEvent(mapped.String()))
		mapped.Reset()
		return err
	}

	for _, r := range text {
		if _, ok := kb.Keys[r]; ok {
			mapped.WriteRune(r)
			continue
		}
		if err := flushMapped(); err != nil {
			return err
		}
		if _, err := chromedp.Call(opCtx, input.InsertText, input.InsertTextParams{Text: string(r)}); err != nil {
			return err
		}
	}
	return flushMapped()
}

var namedKeys = map[string]string{
	"enter":        kb.Enter,
	"return":       kb.Enter,
	"kp_enter":     kb.Enter,
	"tab":          kb.Tab,
	"escape":       kb.Escape,
	"esc":          kb.Escape,
	"backspace":    kb.Backspace,
	"delete":       kb.Delete,
	"del":          kb.Delete,
	"space":        " ",
	"spacebar":     " ",
	"arrowup":      kb.ArrowUp,
	"up":           kb.ArrowUp,
	"arrowdown":    kb.ArrowDown,
	"down":         kb.ArrowDown,
	"arrowleft":    kb.ArrowLeft,
	"left":         kb.ArrowLeft,
	"arrowright":   kb.ArrowRight,
	"right":        kb.ArrowRight,
	"home":         kb.Home,
	"end":          kb.End,
	"pageup":       kb.PageUp,
	"page_up":      kb.PageUp,
	"pgup":         kb.PageUp,
	"prior":        kb.PageUp,
	"pagedown":     kb.PageDown,
	"page_down":    kb.PageDown,
	"pgdn":         kb.PageDown,
	"next":         kb.PageDown,
	"insert":       kb.Insert,
	"ins":          kb.Insert,
	"f1":           kb.F1,
	"f2":           kb.F2,
	"f3":           kb.F3,
	"f4":           kb.F4,
	"f5":           kb.F5,
	"f6":           kb.F6,
	"f7":           kb.F7,
	"f8":           kb.F8,
	"f9":           kb.F9,
	"f10":          kb.F10,
	"f11":          kb.F11,
	"f12":          kb.F12,
	"plus":         "+",
	"comma":        ",",
	"period":       ".",
	"dot":          ".",
	"slash":        "/",
	"backslash":    "\\",
	"semicolon":    ";",
	"colon":        ":",
	"apostrophe":   "'",
	"quote":        "'",
	"quotedbl":     "\"",
	"bracketleft":  "[",
	"bracketright": "]",
	"braceleft":    "{",
	"braceright":   "}",
	"minus":        "-",
	"subtract":     "-",
	"underscore":   "_",
	"equal":        "=",
	"equals":       "=",
	"grave":        "`",
	"backquote":    "`",
	"asciitilde":   "~",
	"tilde":        "~",
}

func pressKey(opCtx context.Context, target resolvedTarget, step Action) error {
	if err := focusTargetIfRef(opCtx, target); err != nil {
		return err
	}
	keySpec := strings.TrimSpace(step.Key)
	if keySpec == "" {
		keySpec = strings.TrimSpace(step.Text)
	}
	if keySpec == "" {
		return errors.New("browser: press action requires key")
	}

	mapped, mods, err := parseKeyChord(keySpec)
	if err != nil {
		return err
	}

	var opts []chromedp.KeyOption
	if mods != kb.ModifierNone {
		opts = append(opts, chromedp.KeyModifiers(mods))
	}
	return chromedp.Do(opCtx, chromedp.KeyEvent(mapped, opts...))
}

func parseKeyChord(spec string) (string, kb.Modifier, error) {
	if spec == " " {
		return " ", kb.ModifierNone, nil
	}
	if strings.TrimSpace(spec) == "" {
		return "", kb.ModifierNone, errors.New("browser: empty key chord")
	}
	if spec == "+" {
		return "+", kb.ModifierNone, nil
	}

	var parts []string
	if strings.HasSuffix(spec, "++") {
		prefix := strings.TrimSuffix(spec, "++")
		if prefix != "" {
			parts = strings.Split(prefix, "+")
		}
		parts = append(parts, "+")
	} else {
		parts = strings.Split(spec, "+")
	}

	mods := kb.ModifierNone
	for i := range len(parts) - 1 {
		tok := strings.ToLower(strings.TrimSpace(parts[i]))
		switch tok {
		case "ctrl", "control":
			mods |= kb.ModifierCtrl
		case "alt", "option":
			mods |= kb.ModifierAlt
		case "shift":
			mods |= kb.ModifierShift
		case "meta", "cmd", "command", "super":
			mods |= kb.ModifierMeta
		default:
			return "", kb.ModifierNone, fmt.Errorf("browser: unknown key modifier %q in %q", parts[i], spec)
		}
	}

	rawKey := strings.TrimSpace(parts[len(parts)-1])
	if rawKey == "" {
		return "", kb.ModifierNone, fmt.Errorf("browser: missing target key in %q", spec)
	}
	if mapped, ok := namedKeys[strings.ToLower(rawKey)]; ok {
		return mapped, mods, nil
	}
	runes := []rune(rawKey)
	if len(runes) == 1 {
		r := runes[0]
		if unicode.IsUpper(r) {
			if mods == kb.ModifierNone {
				mods |= kb.ModifierShift
			} else if mods&kb.ModifierShift == 0 {
				r = unicode.ToLower(r)
			}
		} else if unicode.IsLower(r) && mods&kb.ModifierShift != 0 {
			r = unicode.ToUpper(r)
		}
		return string(r), mods, nil
	}
	return "", kb.ModifierNone, fmt.Errorf("browser: unknown key %q", spec)
}
