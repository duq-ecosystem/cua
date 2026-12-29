package cua

import (
	"bytes"
	"errors"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"math"
	"strings"
)

const (
	defaultMaxEdge = 1280
	defaultQuality = 80
	boxThickness   = 2
	pillBorder     = 1
)

var (
	pillBorderColor = color.RGBA{R: 0x11, G: 0x18, B: 0x27, A: 0xFF}
	pillTextColor   = color.RGBA{R: 0xFF, G: 0xFF, B: 0xFF, A: 0xFF}

	somPalette = []color.RGBA{
		{R: 0xE1, G: 0x1D, B: 0x48, A: 0xFF}, // crimson
		{R: 0x25, G: 0x63, B: 0xEB, A: 0xFF}, // cobalt
		{R: 0x05, G: 0x96, B: 0x69, A: 0xFF}, // emerald
		{R: 0x7C, G: 0x3A, B: 0xED, A: 0xFF}, // purple
		{R: 0xD9, G: 0x77, B: 0x06, A: 0xFF}, // orange
		{R: 0x0D, G: 0x94, B: 0x88, A: 0xFF}, // teal
	}
)

// RenderMarks downscales src to fit within maxEdge while preserving aspect ratio,
// draws Set-of-Marks bounding boxes and numbered tag pills for elems, and encodes
// the result as JPEG at the requested quality.
func RenderMarks(src image.Image, elems []Element, maxEdge, quality int) (jpegBytes []byte, w, h int, err error) {
	if src == nil {
		return nil, 0, 0, errors.New("cua: nil source image")
	}
	sb := src.Bounds()
	srcW, srcH := sb.Dx(), sb.Dy()
	if srcW <= 0 || srcH <= 0 {
		return nil, 0, 0, errors.New("cua: empty source image")
	}
	if maxEdge <= 0 {
		maxEdge = defaultMaxEdge
	}
	if quality <= 0 {
		quality = defaultQuality
	}
	if quality > 100 {
		quality = 100
	}

	scale, dstW, dstH := fitDimensions(srcW, srcH, maxEdge)
	dst := image.NewRGBA(image.Rect(0, 0, dstW, dstH))
	if dstW == srcW && dstH == srcH {
		draw.Draw(dst, dst.Bounds(), src, sb.Min, draw.Src)
	} else {
		downscaleBilinear(dst, src, sb)
	}

	glyphScale := 1
	if max(dstW, dstH) >= 320 {
		glyphScale = 2
	}

	for i, el := range elems {
		drawElementMark(dst, el, i, scale, glyphScale)
	}

	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, dst, &jpeg.Options{Quality: quality}); err != nil {
		return nil, 0, 0, err
	}
	return buf.Bytes(), dstW, dstH, nil
}

func fitDimensions(srcW, srcH, maxEdge int) (scale float64, dstW, dstH int) {
	scale = 1.0
	dstW, dstH = srcW, srcH
	if srcW <= maxEdge && srcH <= maxEdge {
		return scale, dstW, dstH
	}
	if srcW >= srcH {
		scale = float64(maxEdge) / float64(srcW)
		dstW = maxEdge
		dstH = max(1, int(math.Round(float64(srcH)*scale)))
		return scale, dstW, dstH
	}
	scale = float64(maxEdge) / float64(srcH)
	dstH = maxEdge
	dstW = max(1, int(math.Round(float64(srcW)*scale)))
	return scale, dstW, dstH
}

func makePixelSampler(src image.Image) func(x, y int) (r, g, b, a uint8) {
	switch s := src.(type) {
	case *image.RGBA:
		return func(x, y int) (uint8, uint8, uint8, uint8) {
			off := s.PixOffset(x, y)
			p := s.Pix[off : off+4 : off+4]
			return p[0], p[1], p[2], p[3]
		}
	case *image.NRGBA:
		return func(x, y int) (uint8, uint8, uint8, uint8) {
			off := s.PixOffset(x, y)
			p := s.Pix[off : off+4 : off+4]
			a := p[3]
			if a == 255 {
				return p[0], p[1], p[2], 255
			}
			if a == 0 {
				return 0, 0, 0, 0
			}
			return uint8((uint16(p[0])*uint16(a) + 127) / 255),
				uint8((uint16(p[1])*uint16(a) + 127) / 255),
				uint8((uint16(p[2])*uint16(a) + 127) / 255),
				a
		}
	default:
		return func(x, y int) (uint8, uint8, uint8, uint8) {
			r, g, b, a := s.At(x, y).RGBA()
			return uint8(r >> 8), uint8(g >> 8), uint8(b >> 8), uint8(a >> 8)
		}
	}
}

func downscaleBilinear(dst *image.RGBA, src image.Image, sb image.Rectangle) {
	srcW, srcH := sb.Dx(), sb.Dy()
	dstW, dstH := dst.Bounds().Dx(), dst.Bounds().Dy()
	sample := makePixelSampler(src)

	x0s := make([]int, dstW)
	x1s := make([]int, dstW)
	wxs := make([]float64, dstW)
	xRatio := float64(srcW) / float64(dstW)
	for dx := range dstW {
		fx := clampFloat((float64(dx)+0.5)*xRatio-0.5, 0, float64(srcW-1))
		x0 := int(math.Floor(fx))
		x0s[dx] = sb.Min.X + x0
		x1s[dx] = sb.Min.X + min(x0+1, srcW-1)
		wxs[dx] = fx - float64(x0)
	}

	yRatio := float64(srcH) / float64(dstH)
	for dy := range dstH {
		fy := clampFloat((float64(dy)+0.5)*yRatio-0.5, 0, float64(srcH-1))
		y0Rel := int(math.Floor(fy))
		y0 := sb.Min.Y + y0Rel
		y1 := sb.Min.Y + min(y0Rel+1, srcH-1)
		wy := fy - float64(y0Rel)
		invWy := 1.0 - wy

		row := dst.PixOffset(0, dy)
		for dx := range dstW {
			x0, x1 := x0s[dx], x1s[dx]
			wx := wxs[dx]
			invWx := 1.0 - wx

			w00 := invWx * invWy
			w10 := wx * invWy
			w01 := invWx * wy
			w11 := wx * wy

			r00, g00, b00, a00 := sample(x0, y0)
			r10, g10, b10, a10 := sample(x1, y0)
			r01, g01, b01, a01 := sample(x0, y1)
			r11, g11, b11, a11 := sample(x1, y1)

			p := dst.Pix[row : row+4 : row+4]
			p[0] = clampUint8(float64(r00)*w00 + float64(r10)*w10 + float64(r01)*w01 + float64(r11)*w11)
			p[1] = clampUint8(float64(g00)*w00 + float64(g10)*w10 + float64(g01)*w01 + float64(g11)*w11)
			p[2] = clampUint8(float64(b00)*w00 + float64(b10)*w10 + float64(b01)*w01 + float64(b11)*w11)
			p[3] = clampUint8(float64(a00)*w00 + float64(a10)*w10 + float64(a01)*w01 + float64(a11)*w11)
			row += 4
		}
	}
}

func clampFloat(v, lo, hi float64) float64 {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func clampUint8(v float64) uint8 {
	iv := int(math.Round(v))
	if iv <= 0 {
		return 0
	}
	if iv >= 255 {
		return 255
	}
	return uint8(iv)
}

func drawElementMark(dst *image.RGBA, el Element, index int, scale float64, glyphScale int) {
	label := strings.TrimSpace(strings.TrimPrefix(el.Ref, "@"))
	if label == "" || el.Bounds.W <= 0 || el.Bounds.H <= 0 {
		return
	}

	x0 := int(math.Round(float64(el.Bounds.X) * scale))
	y0 := int(math.Round(float64(el.Bounds.Y) * scale))
	rw := max(1, int(math.Round(float64(el.Bounds.W)*scale)))
	rh := max(1, int(math.Round(float64(el.Bounds.H)*scale)))
	x1 := x0 + rw
	y1 := y0 + rh

	db := dst.Bounds()
	box := image.Rect(x0, y0, x1, y1)
	if !box.Overlaps(db) {
		return
	}

	accent := somPalette[index%len(somPalette)]
	drawBoxBorder(dst, box, boxThickness, accent)

	textW, textH := measureText5x7(label, glyphScale)
	padX := 2 * glyphScale
	padY := glyphScale
	pillW := textW + 2*(padX+pillBorder)
	pillH := textH + 2*(padY+pillBorder)

	dstW, dstH := db.Dx(), db.Dy()
	pillX := max(0, min(x0, dstW-pillW))
	pillY := y0 - pillH
	if y0 < pillH {
		pillY = max(0, min(y0, dstH-pillH))
	}

	pillRect := image.Rect(pillX, pillY, pillX+pillW, pillY+pillH)
	fillRectRGBA(dst, pillRect, pillBorderColor)
	innerRect := image.Rect(pillX+pillBorder, pillY+pillBorder, pillX+pillW-pillBorder, pillY+pillH-pillBorder)
	fillRectRGBA(dst, innerRect, accent)

	textX := pillX + pillBorder + padX
	textY := pillY + pillBorder + padY
	drawText5x7(dst, textX, textY, label, glyphScale, pillTextColor)
}

func drawBoxBorder(dst *image.RGBA, box image.Rectangle, thickness int, c color.RGBA) {
	fillRectRGBA(dst, image.Rect(box.Min.X, box.Min.Y, box.Max.X, min(box.Max.Y, box.Min.Y+thickness)), c)
	fillRectRGBA(dst, image.Rect(box.Min.X, max(box.Min.Y, box.Max.Y-thickness), box.Max.X, box.Max.Y), c)
	fillRectRGBA(dst, image.Rect(box.Min.X, box.Min.Y, min(box.Max.X, box.Min.X+thickness), box.Max.Y), c)
	fillRectRGBA(dst, image.Rect(max(box.Min.X, box.Max.X-thickness), box.Min.Y, box.Max.X, box.Max.Y), c)
}
