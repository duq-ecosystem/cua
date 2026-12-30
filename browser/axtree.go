package browser

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"math"
	"strconv"
	"strings"

	"github.com/chromedp/cdproto/accessibility"
	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/dom"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/chromedp"
	"github.com/duq-ecosystem/cua"
)

const (
	defaultViewportW = 1280
	defaultViewportH = 800
	defaultJPEGQual  = 80
)

type nodeEntry struct {
	backendID cdp.BackendNodeID
	bounds    cua.Rect
}

var alwaysPrunedRoles = map[string]struct{}{
	"":              {},
	"none":          {},
	"presentation":  {},
	"inlinetextbox": {},
	"linebreak":     {},
	"statictext":    {},
	"rootwebarea":   {},
	"webarea":       {},
	"document":      {},
}

var containerRoles = map[string]struct{}{
	"generic":       {},
	"group":         {},
	"section":       {},
	"region":        {},
	"div":           {},
	"span":          {},
	"list":          {},
	"listitem":      {},
	"form":          {},
	"main":          {},
	"navigation":    {},
	"banner":        {},
	"contentinfo":   {},
	"complementary": {},
	"article":       {},
	"row":           {},
	"rowgroup":      {},
}

var semanticTextRoles = map[string]struct{}{
	"heading":      {},
	"img":          {},
	"image":        {},
	"cell":         {},
	"columnheader": {},
	"rowheader":    {},
	"status":       {},
	"alert":        {},
	"dialog":       {},
}

var proseTextRoles = map[string]struct{}{
	"paragraph":  {},
	"pre":        {},
	"code":       {},
	"blockquote": {},
}

const maxProseTextRunes = 1200

func captureSnapshot(opCtx context.Context, snapID string, opts SnapshotOptions, hidePresence bool) (cua.Snapshot, map[string]nodeEntry, error) {
	vpW, vpH, err := queryViewport(opCtx)
	if err != nil {
		return cua.Snapshot{}, nil, err
	}

	pageURL, err := chromedp.Run(opCtx, chromedp.Location())
	if err != nil {
		return cua.Snapshot{}, nil, fmt.Errorf("browser: read page location: %w", err)
	}
	pageTitle, err := chromedp.Run(opCtx, chromedp.Title())
	if err != nil {
		return cua.Snapshot{}, nil, fmt.Errorf("browser: read page title: %w", err)
	}

	axRes, err := chromedp.Call(opCtx, accessibility.GetFullAXTree, accessibility.GetFullAXTreeParams{})
	if err != nil {
		return cua.Snapshot{}, nil, fmt.Errorf("browser: get full AX tree: %w", err)
	}

	elems, refs, err := buildPrunedElements(opCtx, axRes.Nodes, vpW, vpH)
	if err != nil {
		return cua.Snapshot{}, nil, err
	}

	snap := cua.Snapshot{
		ID:       snapID,
		URL:      pageURL,
		Title:    pageTitle,
		Elements: elems,
		Width:    vpW,
		Height:   vpH,
	}

	if opts.Vision {
		if hidePresence {
			setTabPresenceVisible(opCtx, false)
		}
		shotRes, err := chromedp.Call(opCtx, page.CaptureScreenshot, page.CaptureScreenshotParams{
			Format: page.CaptureScreenshotFormatPng,
		})
		if hidePresence {
			setTabPresenceVisible(opCtx, true)
		}
		if err != nil {
			return cua.Snapshot{}, nil, fmt.Errorf("browser: capture screenshot: %w", err)
		}
		img, err := png.Decode(bytes.NewReader(shotRes.Data))
		if err != nil {
			return cua.Snapshot{}, nil, fmt.Errorf("browser: decode screenshot PNG: %w", err)
		}

		var markElems []cua.Element
		if opts.Marks {
			markElems = scaleElementsForImage(filterMarkableElements(elems), img, vpW, vpH)
		}
		jpegBytes, _, _, err := cua.RenderMarks(img, markElems, opts.MaxEdge, defaultJPEGQual)
		if err != nil {
			return cua.Snapshot{}, nil, fmt.Errorf("browser: render marks: %w", err)
		}
		snap.JPEG = jpegBytes
	}

	return snap, refs, nil
}

func filterMarkableElements(elems []cua.Element) []cua.Element {
	if len(elems) == 0 {
		return nil
	}
	out := make([]cua.Element, 0, len(elems))
	for _, el := range elems {
		if _, isProse := proseTextRoles[el.Role]; isProse {
			continue
		}
		out = append(out, el)
	}
	return out
}

func scaleElementsForImage(elems []cua.Element, img image.Image, vpW, vpH int) []cua.Element {
	if len(elems) == 0 || vpW <= 0 || vpH <= 0 {
		return elems
	}
	imgW := img.Bounds().Dx()
	imgH := img.Bounds().Dy()
	if imgW == vpW && imgH == vpH {
		return elems
	}
	sx := float64(imgW) / float64(vpW)
	sy := float64(imgH) / float64(vpH)
	scaled := make([]cua.Element, len(elems))
	for i, el := range elems {
		el.Bounds = cua.Rect{
			X: int(math.Round(float64(el.Bounds.X) * sx)),
			Y: int(math.Round(float64(el.Bounds.Y) * sy)),
			W: max(1, int(math.Round(float64(el.Bounds.W)*sx))),
			H: max(1, int(math.Round(float64(el.Bounds.H)*sy))),
		}
		scaled[i] = el
	}
	return scaled
}

func queryViewport(opCtx context.Context) (int, int, error) {
	metrics, err := chromedp.Call(opCtx, page.GetLayoutMetrics, cdp.Empty{})
	if err != nil {
		if opCtx.Err() != nil {
			return 0, 0, opCtx.Err()
		}
		return defaultViewportW, defaultViewportH, nil
	}
	if vv := metrics.CSSVisualViewport; vv != nil && vv.ClientWidth > 0 && vv.ClientHeight > 0 {
		return int(math.Round(vv.ClientWidth)), int(math.Round(vv.ClientHeight)), nil
	}
	if lv := metrics.CSSLayoutViewport; lv != nil && lv.ClientWidth > 0 && lv.ClientHeight > 0 {
		return int(lv.ClientWidth), int(lv.ClientHeight), nil
	}
	return defaultViewportW, defaultViewportH, nil
}

func buildPrunedElements(opCtx context.Context, nodes []*accessibility.Node, vpW, vpH int) ([]cua.Element, map[string]nodeEntry, error) {
	byID := make(map[accessibility.NodeID]*accessibility.Node, len(nodes))
	for _, n := range nodes {
		if n != nil {
			byID[n.NodeID] = n
		}
	}

	var roots []*accessibility.Node
	for _, n := range nodes {
		if n == nil {
			continue
		}
		if n.ParentID == "" || byID[n.ParentID] == nil {
			roots = append(roots, n)
		}
	}

	elems := make([]cua.Element, 0, 32)
	refs := make(map[string]nodeEntry, 32)
	visited := make(map[accessibility.NodeID]bool, len(nodes))

	var walk func(n *accessibility.Node, inTextControl bool) error
	walk = func(n *accessibility.Node, inTextControl bool) error {
		if n == nil || visited[n.NodeID] {
			return nil
		}
		visited[n.NodeID] = true

		if hidden, ok := axPropBool(n.Properties, accessibility.PropertyNameHidden); ok && hidden {
			return nil
		}

		role := axNodeRole(n)
		emitRole, emitName, keep := classifySnapshotNode(n, role, byID, inTextControl)
		if keep {
			focused, _ := axPropBool(n.Properties, accessibility.PropertyNameFocused)
			bounds, visible, err := resolveVisibleBounds(opCtx, n.BackendDOMNodeID, vpW, vpH, focused)
			if err != nil {
				return err
			}
			if visible {
				ref := fmt.Sprintf("e%d", len(elems)+1)
				elems = append(elems, cua.Element{
					Ref:    ref,
					Role:   emitRole,
					Name:   emitName,
					Value:  axValueString(n.Value),
					States: extractStates(n.Properties),
					Bounds: bounds,
				})
				refs[ref] = nodeEntry{
					backendID: n.BackendDOMNodeID,
					bounds:    bounds,
				}
			}
		}

		childInTextControl := inTextControl || role == "textbox" || role == "searchbox" || role == "spinbutton" || role == "combobox"
		for _, childID := range n.ChildIDs {
			if child := byID[childID]; child != nil {
				if err := walk(child, childInTextControl); err != nil {
					return err
				}
			}
		}
		return nil
	}

	for _, root := range roots {
		if err := walk(root, false); err != nil {
			return nil, nil, err
		}
	}

	return elems, refs, nil
}

func axNodeRole(n *accessibility.Node) string {
	role := strings.ToLower(strings.TrimSpace(axValueString(n.Role)))
	if role == "" {
		role = strings.ToLower(strings.TrimSpace(axValueString(n.ChromeRole)))
	}
	return role
}

func classifySnapshotNode(
	n *accessibility.Node,
	role string,
	byID map[accessibility.NodeID]*accessibility.Node,
	inTextControl bool,
) (emitRole, emitName string, keep bool) {
	if inTextControl {
		if role == "generic" {
			return "", "", false
		}
		if _, isProse := proseTextRoles[role]; isProse {
			return "", "", false
		}
	}
	if _, isProse := proseTextRoles[role]; isProse {
		if n.Ignored || n.BackendDOMNodeID == 0 {
			return "", "", false
		}
		if hidden, ok := axPropBool(n.Properties, accessibility.PropertyNameHidden); ok && hidden {
			return "", "", false
		}
		name := strings.TrimSpace(axValueString(n.Name))
		if name == "" {
			preserveLines := role == "pre" || role == "code"
			name = collectAXProseText(n, byID, preserveLines, maxProseTextRunes)
		}
		if name == "" && strings.TrimSpace(axValueString(n.Value)) == "" {
			return "", "", false
		}
		return role, name, true
	}
	if !inTextControl && role == "generic" && !n.Ignored && n.BackendDOMNodeID != 0 && !hasInteractiveProperty(n.Properties) {
		if rawPre, ok := extractTopLevelPreText(n, byID); ok {
			return "pre", rawPre, true
		}
	}
	if !shouldKeepNode(n) {
		return "", "", false
	}
	return role, strings.TrimSpace(axValueString(n.Name)), true
}

func extractTopLevelPreText(n *accessibility.Node, byID map[accessibility.NodeID]*accessibility.Node) (string, bool) {
	if len(n.ChildIDs) != 1 {
		return "", false
	}
	parent := byID[n.ParentID]
	if parent != nil {
		pRole := axNodeRole(parent)
		if pRole != "" && pRole != "none" && pRole != "rootwebarea" && pRole != "webarea" && pRole != "document" {
			return "", false
		}
	}
	child := byID[n.ChildIDs[0]]
	if child == nil || child.Ignored || axNodeRole(child) != "statictext" {
		return "", false
	}
	if hidden, ok := axPropBool(child.Properties, accessibility.PropertyNameHidden); ok && hidden {
		return "", false
	}
	txt := truncateRunes(strings.TrimSpace(axValueString(child.Name)), maxProseTextRunes)
	return txt, txt != ""
}

func collectAXProseText(
	root *accessibility.Node,
	byID map[accessibility.NodeID]*accessibility.Node,
	preserveLines bool,
	maxRunes int,
) string {
	var b strings.Builder
	var visit func(cur *accessibility.Node)
	visit = func(cur *accessibility.Node) {
		if cur == nil || b.Len() >= maxRunes*4 {
			return
		}
		if hidden, ok := axPropBool(cur.Properties, accessibility.PropertyNameHidden); ok && hidden {
			return
		}
		r := axNodeRole(cur)
		if r == "statictext" && !cur.Ignored {
			b.WriteString(axValueString(cur.Name))
			return
		}
		if r == "linebreak" && !cur.Ignored {
			if preserveLines {
				b.WriteByte('\n')
			} else {
				b.WriteByte(' ')
			}
			return
		}
		for _, cid := range cur.ChildIDs {
			visit(byID[cid])
		}
	}
	for _, cid := range root.ChildIDs {
		visit(byID[cid])
	}
	raw := b.String()
	if preserveLines {
		raw = strings.TrimSpace(raw)
	} else {
		raw = strings.Join(strings.Fields(raw), " ")
	}
	return truncateRunes(raw, maxRunes)
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 || len(s) <= maxRunes {
		return s
	}
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	return string(runes[:maxRunes]) + "…"
}

func shouldKeepNode(n *accessibility.Node) bool {
	if n.Ignored || n.BackendDOMNodeID == 0 {
		return false
	}
	if hidden, ok := axPropBool(n.Properties, accessibility.PropertyNameHidden); ok && hidden {
		return false
	}

	role := axNodeRole(n)
	if _, pruned := alwaysPrunedRoles[role]; pruned {
		return false
	}

	if _, isContainer := containerRoles[role]; isContainer {
		return hasInteractiveProperty(n.Properties)
	}

	if _, isSemantic := semanticTextRoles[role]; isSemantic {
		name := strings.TrimSpace(axValueString(n.Name))
		val := strings.TrimSpace(axValueString(n.Value))
		return name != "" || val != ""
	}

	return true
}

func hasInteractiveProperty(props []*accessibility.Property) bool {
	if focusable, ok := axPropBool(props, accessibility.PropertyNameFocusable); ok && focusable {
		return true
	}
	return false
}

func extractStates(props []*accessibility.Property) []string {
	var states []string
	boolProps := []struct {
		prop  accessibility.PropertyName
		label string
	}{
		{accessibility.PropertyNameFocused, "focused"},
		{accessibility.PropertyNameDisabled, "disabled"},
		{accessibility.PropertyNameReadonly, "readonly"},
		{accessibility.PropertyNameRequired, "required"},
		{accessibility.PropertyNameSelected, "selected"},
		{accessibility.PropertyNameModal, "modal"},
	}
	for _, bp := range boolProps {
		if v, ok := axPropBool(props, bp.prop); ok && v {
			states = append(states, bp.label)
		}
	}

	if checked := strings.ToLower(axPropString(props, accessibility.PropertyNameChecked)); checked == "true" {
		states = append(states, "checked")
	} else if checked == "mixed" {
		states = append(states, "mixed")
	}

	if pressed := strings.ToLower(axPropString(props, accessibility.PropertyNamePressed)); pressed == "true" {
		states = append(states, "pressed")
	} else if pressed == "mixed" {
		states = append(states, "mixed")
	}

	if expanded, ok := axPropBool(props, accessibility.PropertyNameExpanded); ok {
		if expanded {
			states = append(states, "expanded")
		} else {
			states = append(states, "collapsed")
		}
	}

	return states
}

const minOffscreenHackMargin = 4096

func resolveVisibleBounds(opCtx context.Context, backendID cdp.BackendNodeID, vpW, vpH int, focused bool) (cua.Rect, bool, error) {
	quads, err := queryElementQuads(opCtx, backendID)
	if err != nil {
		return cua.Rect{}, false, err
	}
	vis, ok := visibleViewportBoundsFromQuads(quads, vpW, vpH, focused)
	return vis, ok, nil
}

func visibleViewportBoundsFromQuads(quads []dom.Quad, vpW, vpH int, focused bool) (cua.Rect, bool) {
	if vpW <= 0 || vpH <= 0 {
		return cua.Rect{}, false
	}
	maxOffX := max(vpW*2, minOffscreenHackMargin)
	maxOffY := max(vpH*2, minOffscreenHackMargin)
	vp := cua.Rect{X: 0, Y: 0, W: vpW, H: vpH}

	var merged cua.Rect
	hasVisible := false
	for _, q := range quads {
		r, ok := boundingRectFromQuads([]dom.Quad{q})
		if !ok || r.W <= 0 || r.H <= 0 {
			continue
		}
		if r.X < -maxOffX || r.Y < -maxOffY {
			continue
		}
		vis, ok := intersectRect(r, vp)
		if !ok {
			continue
		}
		if !hasVisible {
			merged = vis
			hasVisible = true
		} else {
			merged = unionRect(merged, vis)
		}
	}
	if !hasVisible {
		return cua.Rect{}, false
	}
	if !focused && (merged.W < 2 || merged.H < 2) {
		return cua.Rect{}, false
	}
	return merged, true
}

func visibleViewportBounds(bounds cua.Rect, vpW, vpH int, focused bool) (cua.Rect, bool) {
	if bounds.W <= 0 || bounds.H <= 0 {
		return cua.Rect{}, false
	}
	x1, y1 := float64(bounds.X), float64(bounds.Y)
	x2, y2 := float64(bounds.X+bounds.W), float64(bounds.Y+bounds.H)
	return visibleViewportBoundsFromQuads([]dom.Quad{{x1, y1, x2, y1, x2, y2, x1, y2}}, vpW, vpH, focused)
}

func intersectRect(a, b cua.Rect) (cua.Rect, bool) {
	x1 := max(a.X, b.X)
	y1 := max(a.Y, b.Y)
	x2 := min(a.X+a.W, b.X+b.W)
	y2 := min(a.Y+a.H, b.Y+b.H)
	if x2 <= x1 || y2 <= y1 {
		return cua.Rect{}, false
	}
	return cua.Rect{
		X: x1,
		Y: y1,
		W: x2 - x1,
		H: y2 - y1,
	}, true
}

func unionRect(a, b cua.Rect) cua.Rect {
	x1 := min(a.X, b.X)
	y1 := min(a.Y, b.Y)
	x2 := max(a.X+a.W, b.X+b.W)
	y2 := max(a.Y+a.H, b.Y+b.H)
	return cua.Rect{
		X: x1,
		Y: y1,
		W: x2 - x1,
		H: y2 - y1,
	}
}

func queryElementQuads(opCtx context.Context, backendID cdp.BackendNodeID) ([]dom.Quad, error) {
	quadsRes, err := chromedp.Call(opCtx, dom.GetContentQuads, dom.GetContentQuadsParams{
		BackendNodeID: backendID,
	})
	if err != nil && opCtx.Err() != nil {
		return nil, opCtx.Err()
	}
	if err == nil && len(quadsRes.Quads) > 0 {
		return quadsRes.Quads, nil
	}

	boxRes, boxErr := chromedp.Call(opCtx, dom.GetBoxModel, dom.GetBoxModelParams{
		BackendNodeID: backendID,
	})
	if boxErr != nil && opCtx.Err() != nil {
		return nil, opCtx.Err()
	}
	if boxErr == nil && boxRes.Model != nil && len(boxRes.Model.Border) >= 8 {
		return []dom.Quad{boxRes.Model.Border}, nil
	}

	return nil, nil
}

func boundingRectFromQuads(quads []dom.Quad) (cua.Rect, bool) {
	minX := math.Inf(1)
	minY := math.Inf(1)
	maxX := math.Inf(-1)
	maxY := math.Inf(-1)
	found := false

	for _, q := range quads {
		if len(q) < 8 {
			continue
		}
		for i := 0; i+1 < len(q); i += 2 {
			x, y := q[i], q[i+1]
			if x < minX {
				minX = x
			}
			if y < minY {
				minY = y
			}
			if x > maxX {
				maxX = x
			}
			if y > maxY {
				maxY = y
			}
			found = true
		}
	}
	if !found || math.IsInf(minX, 1) || math.IsInf(maxX, -1) {
		return cua.Rect{}, false
	}

	x := int(math.Round(minX))
	y := int(math.Round(minY))
	w := int(math.Round(maxX - minX))
	h := int(math.Round(maxY - minY))
	return cua.Rect{X: x, Y: y, W: w, H: h}, true
}

func axValueString(v *accessibility.Value) string {
	if v == nil || len(v.Value) == 0 {
		return ""
	}
	raw := []byte(v.Value)
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s
	}
	var b bool
	if err := json.Unmarshal(raw, &b); err == nil {
		return strconv.FormatBool(b)
	}
	var f float64
	if err := json.Unmarshal(raw, &f); err == nil {
		return strconv.FormatFloat(f, 'f', -1, 64)
	}
	return strings.TrimSpace(string(raw))
}

func axPropBool(props []*accessibility.Property, name accessibility.PropertyName) (bool, bool) {
	for _, p := range props {
		if p == nil || p.Name != name || p.Value == nil || len(p.Value.Value) == 0 {
			continue
		}
		raw := []byte(p.Value.Value)
		var b bool
		if err := json.Unmarshal(raw, &b); err == nil {
			return b, true
		}
		var s string
		if err := json.Unmarshal(raw, &s); err == nil {
			switch strings.ToLower(s) {
			case "true":
				return true, true
			case "false":
				return false, true
			}
		}
	}
	return false, false
}

func axPropString(props []*accessibility.Property, name accessibility.PropertyName) string {
	for _, p := range props {
		if p != nil && p.Name == name {
			return axValueString(p.Value)
		}
	}
	return ""
}
