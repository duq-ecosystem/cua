package cua

import (
	"bytes"
	"image"
	"image/color"
	"image/jpeg"
	"testing"
)

func solidRGBA(r image.Rectangle, c color.RGBA) *image.RGBA {
	img := image.NewRGBA(r)
	for y := r.Min.Y; y < r.Max.Y; y++ {
		for x := r.Min.X; x < r.Max.X; x++ {
			img.SetRGBA(x, y, c)
		}
	}
	return img
}

func solidNRGBA(r image.Rectangle, c color.NRGBA) *image.NRGBA {
	img := image.NewNRGBA(r)
	for y := r.Min.Y; y < r.Max.Y; y++ {
		for x := r.Min.X; x < r.Max.X; x++ {
			img.SetNRGBA(x, y, c)
		}
	}
	return img
}

// customImage exercises the generic image.Image fallback sampler in downscaleBilinear.
type customImage struct {
	rect image.Rectangle
	fill func(x, y int) color.RGBA
}

func (c *customImage) ColorModel() color.Model { return color.RGBAModel }
func (c *customImage) Bounds() image.Rectangle { return c.rect }
func (c *customImage) At(x, y int) color.Color { return c.fill(x, y) }

func colorDistSq(a color.Color, b color.RGBA) int {
	ar, ag, ab, _ := a.RGBA()
	dr := int(ar>>8) - int(b.R)
	dg := int(ag>>8) - int(b.G)
	db := int(ab>>8) - int(b.B)
	return dr*dr + dg*dg + db*db
}

func pixelLuma(c color.Color) int {
	r, g, b, _ := c.RGBA()
	return (299*int(r>>8) + 587*int(g>>8) + 114*int(b>>8)) / 1000
}

func TestRenderMarksValidation(t *testing.T) {
	if _, _, _, err := RenderMarks(nil, nil, 0, 0); err == nil {
		t.Fatal("expected error for nil image")
	}

	emptyImages := []image.Image{
		image.NewRGBA(image.Rectangle{}),
		image.NewRGBA(image.Rect(10, 10, 10, 20)),
		image.NewRGBA(image.Rect(10, 10, 20, 10)),
	}
	for i, img := range emptyImages {
		if _, _, _, err := RenderMarks(img, nil, 0, 0); err == nil {
			t.Fatalf("case %d: expected error for empty bounds %v", i, img.Bounds())
		}
	}
}

func TestRenderMarksDimensionsAndDefaults(t *testing.T) {
	t.Run("unmodified when within maxEdge", func(t *testing.T) {
		src := solidRGBA(image.Rect(0, 0, 400, 300), color.RGBA{R: 255, G: 255, B: 255, A: 255})
		jb, w, h, err := RenderMarks(src, nil, 1280, 80)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if w != 400 || h != 300 {
			t.Fatalf("got %dx%d, want 400x300", w, h)
		}
		decoded, err := jpeg.Decode(bytes.NewReader(jb))
		if err != nil {
			t.Fatalf("jpeg decode: %v", err)
		}
		if decoded.Bounds().Dx() != 400 || decoded.Bounds().Dy() != 300 {
			t.Fatalf("decoded %v, want 400x300", decoded.Bounds())
		}
	})

	t.Run("landscape downscale and default maxEdge=1280", func(t *testing.T) {
		src := solidRGBA(image.Rect(0, 0, 2560, 1440), color.RGBA{R: 240, G: 240, B: 240, A: 255})
		jb, w, h, err := RenderMarks(src, nil, 0, 0)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if w != 1280 || h != 720 {
			t.Fatalf("got %dx%d, want 1280x720", w, h)
		}
		decoded, err := jpeg.Decode(bytes.NewReader(jb))
		if err != nil {
			t.Fatalf("jpeg decode: %v", err)
		}
		if decoded.Bounds().Dx() != 1280 || decoded.Bounds().Dy() != 720 {
			t.Fatalf("decoded %v, want 1280x720", decoded.Bounds())
		}
	})

	t.Run("portrait downscale", func(t *testing.T) {
		src := solidNRGBA(image.Rect(0, 0, 900, 1800), color.NRGBA{R: 20, G: 30, B: 40, A: 255})
		jb, w, h, err := RenderMarks(src, nil, 600, 150)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if w != 300 || h != 600 {
			t.Fatalf("got %dx%d, want 300x600", w, h)
		}
		decoded, err := jpeg.Decode(bytes.NewReader(jb))
		if err != nil {
			t.Fatalf("jpeg decode: %v", err)
		}
		if decoded.Bounds().Dx() != 300 || decoded.Bounds().Dy() != 600 {
			t.Fatalf("decoded %v, want 300x600", decoded.Bounds())
		}
	})

	t.Run("quality clamping", func(t *testing.T) {
		// Create a textured image so quality differences change encoded byte length.
		src := image.NewRGBA(image.Rect(0, 0, 320, 240))
		for y := range 240 {
			for x := range 320 {
				src.SetRGBA(x, y, color.RGBA{
					R: uint8((x*7 + y*3) % 256),
					G: uint8((x*5 + y*11) % 256),
					B: uint8((x*13 + y*2) % 256),
					A: 255,
				})
			}
		}
		lowQ, _, _, err := RenderMarks(src, nil, 320, 15)
		if err != nil {
			t.Fatalf("low quality: %v", err)
		}
		defQ, _, _, err := RenderMarks(src, nil, 320, -5)
		if err != nil {
			t.Fatalf("default quality: %v", err)
		}
		maxQ, _, _, err := RenderMarks(src, nil, 320, 250)
		if err != nil {
			t.Fatalf("clamped quality: %v", err)
		}
		if len(lowQ) >= len(defQ) || len(defQ) >= len(maxQ) {
			t.Fatalf("expected byte lengths low(%d) < default(%d) < max(%d)", len(lowQ), len(defQ), len(maxQ))
		}
	})
}

func TestRenderMarksSubImageNonZeroMin(t *testing.T) {
	// Place a distinct blue quadrant in the sub-image's top-left and red in bottom-right.
	full := image.NewRGBA(image.Rect(0, 0, 500, 500))
	subRect := image.Rect(50, 80, 450, 380) // 400x300
	for y := subRect.Min.Y; y < subRect.Max.Y; y++ {
		for x := subRect.Min.X; x < subRect.Max.X; x++ {
			if x < 250 && y < 230 {
				full.SetRGBA(x, y, color.RGBA{R: 20, G: 80, B: 220, A: 255})
			} else {
				full.SetRGBA(x, y, color.RGBA{R: 230, G: 230, B: 230, A: 255})
			}
		}
	}
	sub := full.SubImage(subRect)

	// Downscale 400x300 -> 200x150.
	jb, w, h, err := RenderMarks(sub, nil, 200, 95)
	if err != nil {
		t.Fatalf("RenderMarks subimage: %v", err)
	}
	if w != 200 || h != 150 {
		t.Fatalf("got %dx%d, want 200x150", w, h)
	}
	decoded, err := jpeg.Decode(bytes.NewReader(jb))
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	// Top-left quadrant should be blue, bottom-right should be light gray.
	if d := colorDistSq(decoded.At(25, 20), color.RGBA{R: 20, G: 80, B: 220, A: 255}); d > 300 {
		t.Fatalf("top-left pixel color mismatch, distSq=%d, got=%v", d, decoded.At(25, 20))
	}
	if d := colorDistSq(decoded.At(160, 120), color.RGBA{R: 230, G: 230, B: 230, A: 255}); d > 100 {
		t.Fatalf("bottom-right pixel color mismatch, distSq=%d, got=%v", d, decoded.At(160, 120))
	}

	// Generic image.Image fallback with non-zero Min.
	gen := &customImage{
		rect: image.Rect(40, 60, 440, 360),
		fill: func(x, y int) color.RGBA {
			if x < 240 {
				return color.RGBA{R: 30, G: 190, B: 70, A: 255}
			}
			return color.RGBA{R: 245, G: 245, B: 245, A: 255}
		},
	}
	jbGen, w, h, err := RenderMarks(gen, nil, 200, 95)
	if err != nil {
		t.Fatalf("RenderMarks generic subimage: %v", err)
	}
	if w != 200 || h != 150 {
		t.Fatalf("got %dx%d, want 200x150", w, h)
	}
	decGen, err := jpeg.Decode(bytes.NewReader(jbGen))
	if err != nil {
		t.Fatalf("decode generic: %v", err)
	}
	if d := colorDistSq(decGen.At(30, 75), color.RGBA{R: 30, G: 190, B: 70, A: 255}); d > 300 {
		t.Fatalf("generic left half mismatch, distSq=%d, got=%v", d, decGen.At(30, 75))
	}
}

func TestRenderMarksOverlaysAndEdgeCases(t *testing.T) {
	bg := color.RGBA{R: 245, G: 245, B: 245, A: 255}
	src := solidRGBA(image.Rect(0, 0, 400, 300), bg)

	elems := []Element{
		// Normal element in middle: accent 0 (#E11D48).
		{Ref: "@e1", Role: "button", Bounds: Rect{X: 100, Y: 100, W: 120, H: 60}},
		// Top-edge element Y=0: pill must clamp inside [0, dstH). Accent 1 (#2563EB).
		{Ref: "e2", Role: "link", Bounds: Rect{X: 20, Y: 0, W: 80, H: 40}},
		// Right-edge element: pillX must clamp inside [0, dstW-pillW]. Accent 2 (#059669).
		{Ref: "@e3", Role: "button", Bounds: Rect{X: 390, Y: 200, W: 40, H: 40}},
		// Completely off-screen element: skipped.
		{Ref: "@e4", Role: "button", Bounds: Rect{X: 500, Y: 500, W: 50, H: 50}},
		// Zero-size element: skipped.
		{Ref: "@e5", Role: "button", Bounds: Rect{X: 10, Y: 10, W: 0, H: 20}},
		// Empty/at-only ref: skipped.
		{Ref: "@", Role: "button", Bounds: Rect{X: 10, Y: 10, W: 20, H: 20}},
	}
	snapshotElems := append([]Element(nil), elems...)

	jb, w, h, err := RenderMarks(src, elems, 400, 95)
	if err != nil {
		t.Fatalf("RenderMarks: %v", err)
	}
	if w != 400 || h != 300 {
		t.Fatalf("got %dx%d, want 400x300", w, h)
	}

	// Verify caller slice immutability.
	for i := range elems {
		if elems[i].Ref != snapshotElems[i].Ref || elems[i].Bounds != snapshotElems[i].Bounds {
			t.Fatalf("caller elems[%d] mutated: got %+v, want %+v", i, elems[i], snapshotElems[i])
		}
	}

	decoded, err := jpeg.Decode(bytes.NewReader(jb))
	if err != nil {
		t.Fatalf("decode: %v", err)
	}

	// Element 0: 2px border in somPalette[0] at (150, 100), (150, 101), (150, 158), (150, 159), (100, 130), (219, 130).
	for _, pt := range []image.Point{{150, 100}, {150, 101}, {150, 158}, {150, 159}, {100, 130}, {219, 130}} {
		if d := colorDistSq(decoded.At(pt.X, pt.Y), somPalette[0]); d > 600 {
			t.Fatalf("elem 0 border at %v mismatch: distSq=%d, got=%v", pt, d, decoded.At(pt.X, pt.Y))
		}
	}
	// Interior of element 0 remains background.
	if d := colorDistSq(decoded.At(160, 130), bg); d > 100 {
		t.Fatalf("elem 0 interior mismatch: distSq=%d, got=%v", d, decoded.At(160, 130))
	}
	// Element 0 pill is above y0=100 (glyphScale=2 for 400x300 >= 320, pillH=20, so pillY=80..99).
	// Top border of pill at (105, 80) is dark pillBorderColor (4:2:0 JPEG subsampling bleeds chroma, so verify low luma);
	// interior padding at (102, 85) is somPalette[0], and white glyph stroke at (109, 87) is bright.
	if l := pixelLuma(decoded.At(105, 80)); l >= 90 {
		t.Fatalf("elem 0 pill border at (105,80) expected dark luma < 90, got luma=%d (%v)", l, decoded.At(105, 80))
	}
	if d := colorDistSq(decoded.At(102, 85), somPalette[0]); d > 600 {
		t.Fatalf("elem 0 pill fill at (102,85) mismatch: distSq=%d, got=%v", d, decoded.At(102, 85))
	}
	if l := pixelLuma(decoded.At(109, 87)); l <= 180 {
		t.Fatalf("elem 0 white glyph at (109,87) expected bright luma > 180, got luma=%d (%v)", l, decoded.At(109, 87))
	}

	// Element 1: Y=0 clamps pillY to 0.
	if l := pixelLuma(decoded.At(25, 0)); l >= 90 {
		t.Fatalf("elem 1 clamped pill border at (25,0) expected dark luma < 90, got luma=%d (%v)", l, decoded.At(25, 0))
	}
	if d := colorDistSq(decoded.At(22, 5), somPalette[1]); d > 600 {
		t.Fatalf("elem 1 clamped pill fill at (22,5) mismatch: distSq=%d, got=%v", d, decoded.At(22, 5))
	}

	// Element 2: X=390 with pillW=32 clamps pillX to 400-32=368, pillY=200-20=180.
	if d := colorDistSq(decoded.At(370, 185), somPalette[2]); d > 600 {
		t.Fatalf("elem 2 right-clamped pill fill at (370,185) mismatch: distSq=%d, got=%v", d, decoded.At(370, 185))
	}

	// Skipped element area around (15, 15) must remain background.
	if d := colorDistSq(decoded.At(15, 15), bg); d > 100 {
		t.Fatalf("skipped elem area at (15,15) was modified: distSq=%d, got=%v", d, decoded.At(15, 15))
	}

	// Verify "@e1" and "e1" produce byte-identical JPEG output.
	jbAt, _, _, err := RenderMarks(src, []Element{{Ref: "@e1", Bounds: Rect{X: 50, Y: 50, W: 60, H: 40}}}, 400, 90)
	if err != nil {
		t.Fatalf("RenderMarks @e1: %v", err)
	}
	jbPlain, _, _, err := RenderMarks(src, []Element{{Ref: "e1", Bounds: Rect{X: 50, Y: 50, W: 60, H: 40}}}, 400, 90)
	if err != nil {
		t.Fatalf("RenderMarks e1: %v", err)
	}
	if !bytes.Equal(jbAt, jbPlain) {
		t.Fatal("expected @e1 and e1 to produce identical JPEG output")
	}
}

func TestFont5x7(t *testing.T) {
	t.Run("space empty and printable glyphs non-empty", func(t *testing.T) {
		space := glyphFor(' ')
		for _, row := range space {
			if row != 0 {
				t.Fatalf("space glyph row must be 0, got %#x", row)
			}
		}
		for r := rune(0x21); r <= 0x7E; r++ {
			g := glyphFor(r)
			nonZero := false
			for _, row := range g {
				if row > 0x1F {
					t.Fatalf("glyph %q row %#x exceeds 5 bits", r, row)
				}
				if row != 0 {
					nonZero = true
				}
			}
			if !nonZero {
				t.Fatalf("printable rune %q (%#x) has empty glyph", r, r)
			}
		}
	})

	t.Run("digits lowercase uppercase distinct", func(t *testing.T) {
		groups := []string{
			"0123456789",
			"abcdefghijklmnopqrstuvwxyz",
			"ABCDEFGHIJKLMNOPQRSTUVWXYZ",
		}
		for _, grp := range groups {
			seen := make(map[glyph5x7]rune, len(grp))
			for _, r := range grp {
				g := glyphFor(r)
				if prev, dup := seen[g]; dup {
					t.Fatalf("duplicate glyph bitmap for %q and %q", prev, r)
				}
				seen[g] = r
			}
		}
	})

	t.Run("e and fallback glyph bitmaps", func(t *testing.T) {
		wantE := glyph5x7{0x00, 0x00, 0x0E, 0x11, 0x1F, 0x10, 0x0E}
		if got := glyphFor('e'); got != wantE {
			t.Fatalf("'e' glyph = %v, want %v", got, wantE)
		}
		if got := glyphFor('★'); got != fallbackGlyph {
			t.Fatalf("non-ASCII fallback = %v, want %v", got, fallbackGlyph)
		}
	})

	t.Run("distinct rendered pixels and clipping", func(t *testing.T) {
		fg := color.RGBA{R: 255, G: 255, B: 255, A: 255}
		rendered := make(map[string]rune)
		for _, r := range "0123456789eE" {
			canvas := image.NewRGBA(image.Rect(0, 0, 5, 7))
			drawText5x7(canvas, 0, 0, string(r), 1, fg)
			key := string(canvas.Pix)
			if prev, dup := rendered[key]; dup {
				t.Fatalf("rendered pixels identical for %q and %q", prev, r)
			}
			rendered[key] = r
		}

		// Measure text dimensions at scales 1 and 2.
		if w, h := measureText5x7("", 2); w != 0 || h != 0 {
			t.Fatalf("empty measure = (%d,%d), want (0,0)", w, h)
		}
		if w, h := measureText5x7("e1", 1); w != 11 || h != 7 {
			t.Fatalf("scale 1 measure = (%d,%d), want (11,7)", w, h)
		}
		if w, h := measureText5x7("e1", 2); w != 22 || h != 14 {
			t.Fatalf("scale 2 measure = (%d,%d), want (22,14)", w, h)
		}

		// Out-of-bounds writes must clip cleanly without panicking.
		small := image.NewRGBA(image.Rect(0, 0, 8, 8))
		drawText5x7(small, -3, -2, "e12", 2, fg)
		drawText5x7(small, 6, 5, "@_#.:/", 1, fg)
	})
}
