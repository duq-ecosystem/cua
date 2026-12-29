package desktop

import (
	"bytes"
	"errors"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"

	"github.com/duq-ecosystem/cua"
)

var (
	markBorderColor = color.RGBA{R: 255, G: 69, B: 0, A: 255}
	markBadgeBG     = color.RGBA{R: 220, G: 38, B: 38, A: 255}
	markBadgeText   = color.RGBA{R: 255, G: 255, B: 255, A: 255}
)

func defaultRenderMarks(src image.Image, elems []cua.Element, maxEdge, quality int) ([]byte, int, int, error) {
	if src == nil {
		return nil, 0, 0, errors.New("cua/desktop: nil source image")
	}
	srcB := src.Bounds()
	srcW := srcB.Dx()
	srcH := srcB.Dy()
	if srcW <= 0 || srcH <= 0 {
		return nil, 0, 0, errors.New("cua/desktop: empty source image")
	}

	if maxEdge <= 0 {
		maxEdge = DefaultMaxEdge
	}
	if quality <= 0 || quality > 100 {
		quality = DefaultJPEGQuality
	}

	dstW, dstH := scaledDimensions(srcW, srcH, maxEdge)
	dst := scaleBilinear(src, dstW, dstH)

	for _, el := range elems {
		drawMark(dst, el, srcW, srcH, dstW, dstH)
	}

	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, dst, &jpeg.Options{Quality: quality}); err != nil {
		return nil, 0, 0, err
	}
	return buf.Bytes(), dstW, dstH, nil
}

func scaledDimensions(srcW, srcH, maxEdge int) (int, int) {
	if srcW <= maxEdge && srcH <= maxEdge {
		return srcW, srcH
	}
	if srcW >= srcH {
		dstW := maxEdge
		dstH := (srcH*maxEdge + srcW/2) / srcW
		if dstH < 1 {
			dstH = 1
		}
		return dstW, dstH
	}
	dstH := maxEdge
	dstW := (srcW*maxEdge + srcH/2) / srcH
	if dstW < 1 {
		dstW = 1
	}
	return dstW, dstH
}

func scaleBilinear(src image.Image, dstW, dstH int) *image.RGBA {
	srcB := src.Bounds()
	srcW := srcB.Dx()
	srcH := srcB.Dy()

	dst := image.NewRGBA(image.Rect(0, 0, dstW, dstH))
	if dstW == srcW && dstH == srcH {
		draw.Draw(dst, dst.Bounds(), src, srcB.Min, draw.Src)
		return dst
	}

	// Normalize to RGBA once for fast direct pixel sampling across any source image type.
	var rgbaSrc *image.RGBA
	if direct, ok := src.(*image.RGBA); ok {
		rgbaSrc = direct
	} else {
		rgbaSrc = image.NewRGBA(srcB)
		draw.Draw(rgbaSrc, srcB, src, srcB.Min, draw.Src)
	}

	const fpShift = 16
	const fpOne = 1 << fpShift

	scaleX := (srcW << fpShift) / dstW
	scaleY := (srcH << fpShift) / dstH
	if dstW > 1 && srcW > 1 {
		scaleX = ((srcW - 1) << fpShift) / (dstW - 1)
	}
	if dstH > 1 && srcH > 1 {
		scaleY = ((srcH - 1) << fpShift) / (dstH - 1)
	}

	for dy := 0; dy < dstH; dy++ {
		syFP := dy * scaleY
		sy0 := syFP >> fpShift
		fy := syFP & (fpOne - 1)
		sy1 := sy0 + 1
		if sy1 >= srcH {
			sy1 = srcH - 1
		}
		iy0 := (srcB.Min.Y + sy0 - rgbaSrc.Rect.Min.Y) * rgbaSrc.Stride
		iy1 := (srcB.Min.Y + sy1 - rgbaSrc.Rect.Min.Y) * rgbaSrc.Stride
		dstRow := dy * dst.Stride

		for dx := 0; dx < dstW; dx++ {
			sxFP := dx * scaleX
			sx0 := sxFP >> fpShift
			fx := sxFP & (fpOne - 1)
			sx1 := sx0 + 1
			if sx1 >= srcW {
				sx1 = srcW - 1
			}

			ox0 := (srcB.Min.X + sx0 - rgbaSrc.Rect.Min.X) * 4
			ox1 := (srcB.Min.X + sx1 - rgbaSrc.Rect.Min.X) * 4

			p00 := rgbaSrc.Pix[iy0+ox0 : iy0+ox0+4]
			p10 := rgbaSrc.Pix[iy0+ox1 : iy0+ox1+4]
			p01 := rgbaSrc.Pix[iy1+ox0 : iy1+ox0+4]
			p11 := rgbaSrc.Pix[iy1+ox1 : iy1+ox1+4]

			invFx := fpOne - fx
			invFy := fpOne - fy

			w00 := (invFx * invFy) >> fpShift
			w10 := (fx * invFy) >> fpShift
			w01 := (invFx * fy) >> fpShift
			w11 := (fx * fy) >> fpShift

			dOff := dstRow + dx*4
			dst.Pix[dOff+0] = uint8((int(p00[0])*w00 + int(p10[0])*w10 + int(p01[0])*w01 + int(p11[0])*w11) >> fpShift)
			dst.Pix[dOff+1] = uint8((int(p00[1])*w00 + int(p10[1])*w10 + int(p01[1])*w01 + int(p11[1])*w11) >> fpShift)
			dst.Pix[dOff+2] = uint8((int(p00[2])*w00 + int(p10[2])*w10 + int(p01[2])*w01 + int(p11[2])*w11) >> fpShift)
			dst.Pix[dOff+3] = uint8((int(p00[3])*w00 + int(p10[3])*w10 + int(p01[3])*w01 + int(p11[3])*w11) >> fpShift)
		}
	}

	return dst
}

func drawMark(dst *image.RGBA, el cua.Element, srcW, srcH, dstW, dstH int) {
	rx := (el.Bounds.X * dstW) / srcW
	ry := (el.Bounds.Y * dstH) / srcH
	rw := (el.Bounds.W * dstW) / srcW
	rh := (el.Bounds.H * dstH) / srcH

	if rw < 2 {
		rw = 2
	}
	if rh < 2 {
		rh = 2
	}

	x0 := clamp(rx, 0, dstW-1)
	y0 := clamp(ry, 0, dstH-1)
	x1 := clamp(rx+rw, 1, dstW)
	y1 := clamp(ry+rh, 1, dstH)
	if x1 <= x0 || y1 <= y0 {
		return
	}

	drawRectBorder(dst, x0, y0, x1, y1, 2, markBorderColor)

	if el.Ref == "" {
		return
	}

	const glyphW = 3
	const glyphH = 5
	const glyphGap = 1
	const padX = 2
	const padY = 2

	labelW := len(el.Ref)*(glyphW+glyphGap) - glyphGap
	if labelW < 0 {
		labelW = 0
	}
	badgeW := labelW + padX*2
	badgeH := glyphH + padY*2

	bx0 := clamp(x0, 0, maxInt(0, dstW-badgeW))
	by0 := clamp(y0, 0, maxInt(0, dstH-badgeH))
	bx1 := clamp(bx0+badgeW, 0, dstW)
	by1 := clamp(by0+badgeH, 0, dstH)

	fillRect(dst, bx0, by0, bx1, by1, markBadgeBG)
	drawBitmapText(dst, bx0+padX, by0+padY, el.Ref, markBadgeText)
}

func drawRectBorder(dst *image.RGBA, x0, y0, x1, y1, thickness int, c color.RGBA) {
	fillRect(dst, x0, y0, x1, minInt(y1, y0+thickness), c)
	fillRect(dst, x0, maxInt(y0, y1-thickness), x1, y1, c)
	fillRect(dst, x0, y0, minInt(x1, x0+thickness), y1, c)
	fillRect(dst, maxInt(x0, x1-thickness), y0, x1, y1, c)
}

func fillRect(dst *image.RGBA, x0, y0, x1, y1 int, c color.RGBA) {
	x0 = clamp(x0, 0, dst.Bounds().Dx())
	y0 = clamp(y0, 0, dst.Bounds().Dy())
	x1 = clamp(x1, 0, dst.Bounds().Dx())
	y1 = clamp(y1, 0, dst.Bounds().Dy())
	for y := y0; y < y1; y++ {
		for x := x0; x < x1; x++ {
			dst.SetRGBA(x, y, c)
		}
	}
}

func drawBitmapText(dst *image.RGBA, x, y int, text string, c color.RGBA) {
	curX := x
	for i := 0; i < len(text); i++ {
		glyph := glyph3x5(text[i])
		for row := 0; row < 5; row++ {
			bits := glyph[row]
			for col := 0; col < 3; col++ {
				if (bits>>(2-col))&1 != 0 {
					px := curX + col
					py := y + row
					if px >= 0 && px < dst.Bounds().Dx() && py >= 0 && py < dst.Bounds().Dy() {
						dst.SetRGBA(px, py, c)
					}
				}
			}
		}
		curX += 4
	}
}

// glyph3x5 returns a 3x5 monochrome bitmap (3 LSBs per row) for compact Set-of-Marks labels.
func glyph3x5(ch byte) [5]uint8 {
	switch ch {
	case '0':
		return [5]uint8{0b111, 0b101, 0b101, 0b101, 0b111}
	case '1':
		return [5]uint8{0b010, 0b110, 0b010, 0b010, 0b111}
	case '2':
		return [5]uint8{0b111, 0b001, 0b111, 0b100, 0b111}
	case '3':
		return [5]uint8{0b111, 0b001, 0b111, 0b001, 0b111}
	case '4':
		return [5]uint8{0b101, 0b101, 0b111, 0b001, 0b001}
	case '5':
		return [5]uint8{0b111, 0b100, 0b111, 0b001, 0b111}
	case '6':
		return [5]uint8{0b111, 0b100, 0b111, 0b101, 0b111}
	case '7':
		return [5]uint8{0b111, 0b001, 0b001, 0b010, 0b010}
	case '8':
		return [5]uint8{0b111, 0b101, 0b111, 0b101, 0b111}
	case '9':
		return [5]uint8{0b111, 0b101, 0b111, 0b001, 0b111}
	case 'e', 'E':
		return [5]uint8{0b111, 0b100, 0b110, 0b100, 0b111}
	default:
		return [5]uint8{0b111, 0b101, 0b101, 0b101, 0b111}
	}
}

func clamp(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
