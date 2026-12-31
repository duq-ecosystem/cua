// Package cua defines compact accessibility snapshots, Set-of-Marks rendering, and universal batched action contracts for UI automation.
package cua

import (
	"fmt"
	"strings"
)

// Rect is an axis-aligned screen or viewport bounding rectangle in logical pixels.
type Rect struct {
	X int `json:"x"`
	Y int `json:"y"`
	W int `json:"w"`
	H int `json:"h"`
}

// Element is one interactive or semantic node in a pruned UI snapshot.
type Element struct {
	Ref    string   `json:"ref"`
	Role   string   `json:"role"`
	Name   string   `json:"name,omitempty"`
	Value  string   `json:"value,omitempty"`
	States []string `json:"states,omitempty"`
	Bounds Rect     `json:"bounds"`
}

// Snapshot is a point-in-time structural and optional visual representation of a page or window.
type Snapshot struct {
	ID       string    `json:"id"`
	URL      string    `json:"url,omitempty"`
	Title    string    `json:"title,omitempty"`
	Elements []Element `json:"elements"`
	JPEG     []byte    `json:"jpeg,omitempty"`
	Width    int       `json:"width,omitempty"`
	Height   int       `json:"height,omitempty"`
}

// Text formats the snapshot as a compact human- and LLM-readable element index.
func (s Snapshot) Text() string {
	var b strings.Builder
	if s.ID != "" {
		fmt.Fprintf(&b, "snapshot=%s", s.ID)
	}
	if s.Title != "" {
		if b.Len() > 0 {
			b.WriteByte(' ')
		}
		fmt.Fprintf(&b, "title=%q", s.Title)
	}
	if s.URL != "" {
		if b.Len() > 0 {
			b.WriteByte(' ')
		}
		fmt.Fprintf(&b, "url=%s", s.URL)
	}
	if s.Width > 0 && s.Height > 0 {
		if b.Len() > 0 {
			b.WriteByte(' ')
		}
		fmt.Fprintf(&b, "viewport=%dx%d", s.Width, s.Height)
	}
	for _, el := range s.Elements {
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		fmt.Fprintf(&b, "@%s [%s]", el.Ref, el.Role)
		if el.Name != "" {
			fmt.Fprintf(&b, " %q", el.Name)
		}
		if el.Value != "" {
			fmt.Fprintf(&b, " value=%q", el.Value)
		}
		if len(el.States) > 0 {
			fmt.Fprintf(&b, " [%s]", strings.Join(el.States, ","))
		}
		if el.Bounds.W > 0 || el.Bounds.H > 0 || el.Bounds.X != 0 || el.Bounds.Y != 0 {
			fmt.Fprintf(&b, " (%d,%d %dx%d)", el.Bounds.X, el.Bounds.Y, el.Bounds.W, el.Bounds.H)
		}
	}
	return b.String()
}

// ActionKind identifies one universal GUI interaction primitive in an execution batch.
type ActionKind string

const (
	ActClick       ActionKind = "click"
	ActDoubleClick ActionKind = "double_click"
	ActRightClick  ActionKind = "right_click"
	ActHover       ActionKind = "hover"
	ActFill        ActionKind = "fill"
	ActType        ActionKind = "type"
	ActPress       ActionKind = "press"
	ActSelect      ActionKind = "select"
	ActScroll      ActionKind = "scroll"
	ActDrag        ActionKind = "drag"
	ActWait        ActionKind = "wait"
	ActWaitSettle  ActionKind = "wait_settle"
)

// Valid reports whether k is one of the 12 universal GUI action primitives.
func (k ActionKind) Valid() bool {
	switch k {
	case ActClick,
		ActDoubleClick,
		ActRightClick,
		ActHover,
		ActFill,
		ActType,
		ActPress,
		ActSelect,
		ActScroll,
		ActDrag,
		ActWait,
		ActWaitSettle:
		return true
	default:
		return false
	}
}

// Action describes a single universal GUI step inside a batched Act call.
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

// Hooks connects optional step observation, soft-pause signaling, and human-takeover interruption callbacks to an Act batch.
type Hooks struct {
	OnStep          func(index int, act Action, bounds *Rect)
	OnPause         func(paused bool, reason string)
	ShouldInterrupt func() (reason string, stop bool)
}

// ActResult reports the outcome of a batched GUI Act execution along with the refreshed post-action Snapshot.
type ActResult struct {
	Completed       int      `json:"completed"`
	Interrupted     bool     `json:"interrupted,omitempty"`
	InterruptReason string   `json:"interrupt_reason,omitempty"`
	Snapshot        Snapshot `json:"snapshot"`
}
