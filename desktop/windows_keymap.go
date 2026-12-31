package desktop

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf16"

	"github.com/duq-ecosystem/cua"
)

const (
	winVKBack     uint16 = 0x08
	winVKTab      uint16 = 0x09
	winVKReturn   uint16 = 0x0D
	winVKShift    uint16 = 0x10
	winVKControl  uint16 = 0x11
	winVKMenu     uint16 = 0x12 // Alt
	winVKPause    uint16 = 0x13
	winVKCapital  uint16 = 0x14 // CapsLock
	winVKEscape   uint16 = 0x1B
	winVKSpace    uint16 = 0x20
	winVKPrior    uint16 = 0x21 // PageUp
	winVKNext     uint16 = 0x22 // PageDown
	winVKEnd      uint16 = 0x23
	winVKHome     uint16 = 0x24
	winVKLeft     uint16 = 0x25
	winVKUp       uint16 = 0x26
	winVKRight    uint16 = 0x27
	winVKDown     uint16 = 0x28
	winVKSnapshot uint16 = 0x2C // PrintScreen
	winVKInsert   uint16 = 0x2D
	winVKDelete   uint16 = 0x2E
	winVKLWin     uint16 = 0x5B
	winVKRWin     uint16 = 0x5C
	winVKApps     uint16 = 0x5D
	winVKF1       uint16 = 0x70
	winVKNumLock  uint16 = 0x90
	winVKScroll   uint16 = 0x91
	winVKLShift   uint16 = 0xA0
	winVKRShift   uint16 = 0xA1
	winVKLControl uint16 = 0xA2
	winVKRControl uint16 = 0xA3
	winVKLMenu    uint16 = 0xA4
	winVKRMenu    uint16 = 0xA5
	winVKOEM1     uint16 = 0xBA // ;:
	winVKOEMPlus  uint16 = 0xBB // =+
	winVKOEMComma uint16 = 0xBC // ,<
	winVKOEMMinus uint16 = 0xBD // -_
	winVKOEMPer   uint16 = 0xBE // .>
	winVKOEM2     uint16 = 0xBF // /?
	winVKOEM3     uint16 = 0xC0 // `~
	winVKOEM4     uint16 = 0xDB // [{
	winVKOEM5     uint16 = 0xDC // \|
	winVKOEM6     uint16 = 0xDD // ]}
	winVKOEM7     uint16 = 0xDE // '"
)

const (
	uiaControlButton      int32 = 50000
	uiaControlCheckBox    int32 = 50002
	uiaControlComboBox    int32 = 50003
	uiaControlEdit        int32 = 50004
	uiaControlHyperlink   int32 = 50005
	uiaControlListItem    int32 = 50007
	uiaControlMenuItem    int32 = 50011
	uiaControlRadioButton int32 = 50013
	uiaControlSlider      int32 = 50015
	uiaControlSpinner     int32 = 50016
	uiaControlTabItem     int32 = 50019
	uiaControlText        int32 = 50020
	uiaControlTreeItem    int32 = 50024
	uiaControlDocument    int32 = 50030
)

var winNamedKeys = map[string]uint16{
	"ctrl":         winVKControl,
	"control":      winVKControl,
	"lctrl":        winVKLControl,
	"lcontrol":     winVKLControl,
	"rctrl":        winVKRControl,
	"rcontrol":     winVKRControl,
	"shift":        winVKShift,
	"lshift":       winVKLShift,
	"rshift":       winVKRShift,
	"alt":          winVKMenu,
	"option":       winVKMenu,
	"menu":         winVKMenu,
	"lalt":         winVKLMenu,
	"ralt":         winVKRMenu,
	"win":          winVKLWin,
	"lwin":         winVKLWin,
	"rwin":         winVKRWin,
	"meta":         winVKLWin,
	"super":        winVKLWin,
	"cmd":          winVKLWin,
	"command":      winVKLWin,
	"apps":         winVKApps,
	"contextmenu":  winVKApps,
	"enter":        winVKReturn,
	"return":       winVKReturn,
	"kp_enter":     winVKReturn,
	"tab":          winVKTab,
	"backspace":    winVKBack,
	"bs":           winVKBack,
	"escape":       winVKEscape,
	"esc":          winVKEscape,
	"space":        winVKSpace,
	"spacebar":     winVKSpace,
	"delete":       winVKDelete,
	"del":          winVKDelete,
	"insert":       winVKInsert,
	"ins":          winVKInsert,
	"home":         winVKHome,
	"end":          winVKEnd,
	"pageup":       winVKPrior,
	"page_up":      winVKPrior,
	"pgup":         winVKPrior,
	"prior":        winVKPrior,
	"pagedown":     winVKNext,
	"page_down":    winVKNext,
	"pgdn":         winVKNext,
	"next":         winVKNext,
	"left":         winVKLeft,
	"arrowleft":    winVKLeft,
	"arrow_left":   winVKLeft,
	"up":           winVKUp,
	"arrowup":      winVKUp,
	"arrow_up":     winVKUp,
	"right":        winVKRight,
	"arrowright":   winVKRight,
	"arrow_right":  winVKRight,
	"down":         winVKDown,
	"arrowdown":    winVKDown,
	"arrow_down":   winVKDown,
	"capslock":     winVKCapital,
	"caps_lock":    winVKCapital,
	"numlock":      winVKNumLock,
	"num_lock":     winVKNumLock,
	"scrolllock":   winVKScroll,
	"scroll_lock":  winVKScroll,
	"printscreen":  winVKSnapshot,
	"print_screen": winVKSnapshot,
	"prtsc":        winVKSnapshot,
	"snapshot":     winVKSnapshot,
	"pause":        winVKPause,
	"break":        winVKPause,
	"semicolon":    winVKOEM1,
	";":            winVKOEM1,
	"equal":        winVKOEMPlus,
	"equals":       winVKOEMPlus,
	"=":            winVKOEMPlus,
	"comma":        winVKOEMComma,
	",":            winVKOEMComma,
	"minus":        winVKOEMMinus,
	"subtract":     winVKOEMMinus,
	"-":            winVKOEMMinus,
	"period":       winVKOEMPer,
	"dot":          winVKOEMPer,
	".":            winVKOEMPer,
	"slash":        winVKOEM2,
	"/":            winVKOEM2,
	"backquote":    winVKOEM3,
	"grave":        winVKOEM3,
	"`":            winVKOEM3,
	"bracketleft":  winVKOEM4,
	"[":            winVKOEM4,
	"backslash":    winVKOEM5,
	"\\":           winVKOEM5,
	"bracketright": winVKOEM6,
	"]":            winVKOEM6,
	"quote":        winVKOEM7,
	"apostrophe":   winVKOEM7,
	"'":            winVKOEM7,
}

var winShiftedKeys = map[string]uint16{
	"plus":       winVKOEMPlus,
	"+":          winVKOEMPlus,
	"colon":      winVKOEM1,
	":":          winVKOEM1,
	"underscore": winVKOEMMinus,
	"_":          winVKOEMMinus,
	"braceleft":  winVKOEM4,
	"{":          winVKOEM4,
	"braceright": winVKOEM6,
	"}":          winVKOEM6,
	"asciitilde": winVKOEM3,
	"tilde":      winVKOEM3,
	"~":          winVKOEM3,
	"quotedbl":   winVKOEM7,
	"\"":         winVKOEM7,
	"?":          winVKOEM2,
	"<":          winVKOEMComma,
	">":          winVKOEMPer,
	"|":          winVKOEM5,
	"!":          '1',
	"@":          '2',
	"#":          '3',
	"$":          '4',
	"%":          '5',
	"^":          '6',
	"&":          '7',
	"*":          '8',
	"(":          '9',
	")":          '0',
}

// parseWin32KeyChord parses a key or modifier chord (e.g. "Ctrl+C", "Ctrl+Shift+Esc",
// "Return", "ArrowUp") into ordered Win32 Virtual-Key codes.
func parseWin32KeyChord(chord string) ([]uint16, error) {
	trimmed := strings.TrimSpace(chord)
	if trimmed == "" {
		if chord == " " {
			return []uint16{winVKSpace}, nil
		}
		return nil, fmt.Errorf("cua/desktop: empty key chord")
	}

	parts, err := splitKeyChordParts(trimmed)
	if err != nil {
		return nil, err
	}

	vks := make([]uint16, 0, len(parts)+1)
	for _, part := range parts {
		vk, shifted, err := lookupWin32VK(part)
		if err != nil {
			return nil, err
		}
		if shifted && !hasWin32ShiftVK(vks) {
			vks = append(vks, winVKShift)
		}
		vks = append(vks, vk)
	}
	return vks, nil
}

func hasWin32ShiftVK(vks []uint16) bool {
	for _, vk := range vks {
		if vk == winVKShift || vk == winVKLShift || vk == winVKRShift {
			return true
		}
	}
	return false
}

func splitKeyChordParts(chord string) ([]string, error) {
	if chord == "+" {
		return []string{"+"}, nil
	}

	var parts []string
	var cur strings.Builder
	expectNext := false
	for i := range len(chord) {
		if chord[i] == '+' {
			if cur.Len() == 0 {
				// Handle trailing literal '+' in e.g. "Ctrl++".
				if i == len(chord)-1 && expectNext {
					parts = append(parts, "+")
					expectNext = false
					break
				}
				return nil, fmt.Errorf("cua/desktop: invalid key chord %q", chord)
			}
			parts = append(parts, strings.TrimSpace(cur.String()))
			cur.Reset()
			expectNext = true
			continue
		}
		cur.WriteByte(chord[i])
		expectNext = false
	}
	if expectNext {
		return nil, fmt.Errorf("cua/desktop: invalid key chord %q", chord)
	}
	if cur.Len() > 0 {
		parts = append(parts, strings.TrimSpace(cur.String()))
	}
	if len(parts) == 0 {
		return nil, fmt.Errorf("cua/desktop: invalid key chord %q", chord)
	}
	for _, p := range parts {
		if p == "" {
			return nil, fmt.Errorf("cua/desktop: invalid key chord %q", chord)
		}
	}
	return parts, nil
}

func lookupWin32VK(token string) (uint16, bool, error) {
	lower := strings.ToLower(token)
	if vk, ok := winNamedKeys[lower]; ok {
		return vk, false, nil
	}
	if vk, ok := winShiftedKeys[lower]; ok {
		return vk, true, nil
	}

	if strings.HasPrefix(lower, "f") && len(lower) >= 2 && len(lower) <= 3 {
		if n, err := strconv.Atoi(lower[1:]); err == nil && n >= 1 && n <= 24 {
			return winVKF1 + uint16(n-1), false, nil
		}
	}

	runes := []rune(token)
	if len(runes) == 1 {
		r := runes[0]
		if r >= 'a' && r <= 'z' {
			return uint16(unicode.ToUpper(r)), false, nil
		}
		if r >= 'A' && r <= 'Z' {
			return uint16(r), false, nil
		}
		if r >= '0' && r <= '9' {
			return uint16(r), false, nil
		}
	}

	return 0, false, fmt.Errorf("cua/desktop: unknown Win32 key %q", token)
}

func isWin32ExtendedVK(vk uint16) bool {
	switch vk {
	case winVKInsert, winVKDelete, winVKHome, winVKEnd, winVKPrior, winVKNext,
		winVKLeft, winVKUp, winVKRight, winVKDown,
		winVKLWin, winVKRWin, winVKApps, winVKSnapshot,
		winVKRControl, winVKRMenu, winVKNumLock:
		return true
	default:
		return false
	}
}

// encodeUTF16Units converts a UTF-8 string to UTF-16 code units for KEYEVENTF_UNICODE,
// preserving supplementary-plane characters as UTF-16 surrogate pairs.
func encodeUTF16Units(text string) []uint16 {
	if text == "" {
		return nil
	}
	return utf16.Encode([]rune(text))
}

// normalizeWin32VirtualCoord converts virtual-desktop pixel coordinates (x, y)
// within virtual desktop bounds (vx, vy, vw, vh) into Windows SendInput absolute
// coordinates in [0..65535].
func normalizeWin32VirtualCoord(x, y, vx, vy, vw, vh int) (int32, int32) {
	return normalizeAxis65535(x, vx, vw), normalizeAxis65535(y, vy, vh)
}

func normalizeAxis65535(coord, origin, span int) int32 {
	if span <= 1 {
		return 0
	}
	rel := int64(coord - origin)
	if rel <= 0 {
		return 0
	}
	maxRel := int64(span - 1)
	if rel >= maxRel {
		return 65535
	}
	scaled := (rel*65535 + maxRel/2) / maxRel
	if scaled < 0 {
		return 0
	}
	if scaled > 65535 {
		return 65535
	}
	return int32(scaled)
}

// uiaControlTypeRole maps interactive/semantic Windows UIA ControlType IDs to
// compact CUA role names, pruning structural/noise containers.
func uiaControlTypeRole(controlType int32) (string, bool) {
	switch controlType {
	case uiaControlButton:
		return "button", true
	case uiaControlCheckBox:
		return "checkbox", true
	case uiaControlComboBox:
		return "combobox", true
	case uiaControlEdit:
		return "textbox", true
	case uiaControlHyperlink:
		return "link", true
	case uiaControlListItem:
		return "listitem", true
	case uiaControlMenuItem:
		return "menuitem", true
	case uiaControlRadioButton:
		return "radio", true
	case uiaControlSlider:
		return "slider", true
	case uiaControlSpinner:
		return "spinbutton", true
	case uiaControlTabItem:
		return "tab", true
	case uiaControlText:
		return "text", true
	case uiaControlTreeItem:
		return "treeitem", true
	case uiaControlDocument:
		return "document", true
	default:
		return "", false
	}
}

// parseWin32HWND parses a hex ("0x...") or decimal HWND string into a uintptr handle.
func parseWin32HWND(id string) (uintptr, error) {
	s := strings.TrimSpace(id)
	if s == "" {
		return 0, fmt.Errorf("cua/desktop: empty window id")
	}
	var val uint64
	var err error
	if strings.HasPrefix(s, "0x") || strings.HasPrefix(s, "0X") {
		val, err = strconv.ParseUint(s[2:], 16, 64)
	} else {
		val, err = strconv.ParseUint(s, 10, 64)
	}
	if err != nil || val == 0 {
		return 0, fmt.Errorf("cua/desktop: invalid window id %q", id)
	}
	return uintptr(val), nil
}

// formatSendInputError builds a diagnostic error when Windows SendInput inserts
// fewer events than requested, highlighting UIPI blocking by elevated windows.
func formatSendInputError(inserted uint32, total int, errno error) error {
	if inserted == 0 {
		if errno != nil && errno.Error() != "The operation completed successfully." {
			return fmt.Errorf("cua/desktop: SendInput inserted 0/%d events (blocked by Windows UIPI / User Interface Privilege Isolation for an elevated Administrator window, or locked desktop): %w", total, errno)
		}
		return fmt.Errorf("cua/desktop: SendInput inserted 0/%d events (blocked by Windows UIPI / User Interface Privilege Isolation for an elevated Administrator window, or locked desktop)", total)
	}
	if errno != nil && errno.Error() != "The operation completed successfully." {
		return fmt.Errorf("cua/desktop: SendInput inserted %d/%d events (partial injection, possibly blocked by Windows UIPI / User Interface Privilege Isolation for an elevated Administrator window): %w", inserted, total, errno)
	}
	return fmt.Errorf("cua/desktop: SendInput inserted %d/%d events (partial injection, possibly blocked by Windows UIPI / User Interface Privilege Isolation for an elevated Administrator window)", inserted, total)
}

// swizzleBGRAToRGBA converts top-down 32bpp Win32 DIB BGRA pixels to opaque RGBA.
func swizzleBGRAToRGBA(dst, src []byte) {
	n := len(src)
	if len(dst) < n {
		n = len(dst)
	}
	n &^= 3
	for i := 0; i < n; i += 4 {
		dst[i+0] = src[i+2]
		dst[i+1] = src[i+1]
		dst[i+2] = src[i+0]
		dst[i+3] = 0xFF
	}
}

type uiaElementIdentity struct {
	runtimeID    []int32
	role         string
	name         string
	automationID string
	bounds       cua.Rect
}

func matchUIAIdentity(target uiaElementIdentity, candidates []uiaElementIdentity) (cua.Rect, bool) {
	if len(target.runtimeID) > 0 {
		for _, cand := range candidates {
			if slices.Equal(cand.runtimeID, target.runtimeID) {
				return cand.bounds, true
			}
		}
		return cua.Rect{}, false
	}

	const maxDistSq = 64 * 64
	bestIdx := -1
	bestDist := maxDistSq + 1
	cx0 := target.bounds.X + target.bounds.W/2
	cy0 := target.bounds.Y + target.bounds.H/2
	for i, cand := range candidates {
		if cand.role != target.role || cand.name != target.name || cand.automationID != target.automationID {
			continue
		}
		dx := (cand.bounds.X + cand.bounds.W/2) - cx0
		dy := (cand.bounds.Y + cand.bounds.H/2) - cy0
		dist := dx*dx + dy*dy
		if dist <= maxDistSq && (bestIdx < 0 || dist < bestDist) {
			bestDist = dist
			bestIdx = i
		}
	}
	if bestIdx < 0 {
		return cua.Rect{}, false
	}
	return candidates[bestIdx].bounds, true
}

func win32WheelDelta(delta int, invert bool) int32 {
	if delta == 0 {
		return 0
	}
	absDelta := delta
	if absDelta < 0 {
		absDelta = -absDelta
	}
	units := delta
	if absDelta < 120 {
		units = delta * 120
	}
	if invert {
		return int32(-units)
	}
	return int32(units)
}
