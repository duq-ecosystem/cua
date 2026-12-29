//go:build windows

package desktop

import (
	"context"
	"fmt"
	"image"
	"syscall"
	"unsafe"

	"github.com/duq-ecosystem/cua"
)

var (
	gdi32DLL = syscall.NewLazyDLL("gdi32.dll")

	procGetDC                  = user32DLL.NewProc("GetDC")
	procReleaseDC              = user32DLL.NewProc("ReleaseDC")
	procCreateCompatibleDC     = gdi32DLL.NewProc("CreateCompatibleDC")
	procDeleteDC               = gdi32DLL.NewProc("DeleteDC")
	procCreateCompatibleBitmap = gdi32DLL.NewProc("CreateCompatibleBitmap")
	procSelectObject           = gdi32DLL.NewProc("SelectObject")
	procDeleteObject           = gdi32DLL.NewProc("DeleteObject")
	procBitBlt                 = gdi32DLL.NewProc("BitBlt")
	procGetDIBits              = gdi32DLL.NewProc("GetDIBits")
)

const (
	gdiSrcCopy    = 0x00CC0020
	gdiCaptureBlt = 0x40000000
	gdiBiRGB      = 0
	gdiDibRGB     = 0
)

type bitmapInfoHeader struct {
	biSize          uint32
	biWidth         int32
	biHeight        int32
	biPlanes        uint16
	biBitCount      uint16
	biCompression   uint32
	biSizeImage     uint32
	biXPelsPerMeter int32
	biYPelsPerMeter int32
	biClrUsed       uint32
	biClrImportant  uint32
}

func virtualScreenBounds() (vx, vy, vw, vh int) {
	vx = getSystemMetric(smXVirtualScreen)
	vy = getSystemMetric(smYVirtualScreen)
	vw = getSystemMetric(smCXVirtualScreen)
	vh = getSystemMetric(smCYVirtualScreen)
	return vx, vy, vw, vh
}

func (b *windowsBackend) CaptureImage(ctx context.Context, crop *cua.Rect, windowID string) (image.Image, int, int, error) {
	if err := ctx.Err(); err != nil {
		return nil, 0, 0, err
	}

	vx, vy, vw, vh := virtualScreenBounds()
	if vw <= 0 || vh <= 0 {
		return nil, 0, 0, ErrNoDisplay
	}

	vRect := cua.Rect{X: vx, Y: vy, W: vw, H: vh}

	var rx, ry, rw, rh int
	switch {
	case crop != nil:
		if crop.W <= 0 || crop.H <= 0 {
			return nil, 0, 0, fmt.Errorf("cua/desktop: invalid crop bounds %dx%d", crop.W, crop.H)
		}
		clamped := clampRect(*crop, vRect)
		if clamped.W <= 0 || clamped.H <= 0 {
			return nil, 0, 0, fmt.Errorf("cua/desktop: crop rectangle outside virtual screen bounds")
		}
		rx, ry, rw, rh = clamped.X, clamped.Y, clamped.W, clamped.H
	case windowID != "":
		hwnd, err := parseWin32HWND(windowID)
		if err != nil {
			return nil, 0, 0, err
		}
		valid, _, _ := procIsWindow.Call(hwnd)
		if valid == 0 {
			return nil, 0, 0, fmt.Errorf("cua/desktop: window %q does not exist", windowID)
		}
		var rc winRect
		okRect, _, callErr := procGetWindowRect.Call(hwnd, uintptr(unsafe.Pointer(&rc)))
		if okRect == 0 {
			return nil, 0, 0, fmt.Errorf("cua/desktop: GetWindowRect(%q) failed: %w", windowID, callErr)
		}
		winBounds := cua.Rect{
			X: int(rc.left),
			Y: int(rc.top),
			W: int(rc.right - rc.left),
			H: int(rc.bottom - rc.top),
		}
		if winBounds.W <= 0 || winBounds.H <= 0 {
			return nil, 0, 0, fmt.Errorf("cua/desktop: window %q has empty bounds %dx%d", windowID, winBounds.W, winBounds.H)
		}
		clamped := clampRect(winBounds, vRect)
		if clamped.W <= 0 || clamped.H <= 0 {
			return nil, 0, 0, fmt.Errorf("cua/desktop: window %q is outside virtual screen bounds", windowID)
		}
		rx, ry, rw, rh = clamped.X, clamped.Y, clamped.W, clamped.H
	default:
		rx, ry, rw, rh = vx, vy, vw, vh
	}

	hdcScreen, _, callErr := procGetDC.Call(0)
	if hdcScreen == 0 {
		return nil, 0, 0, fmt.Errorf("cua/desktop: GetDC(0) failed: %w", callErr)
	}
	defer func() { _, _, _ = procReleaseDC.Call(0, hdcScreen) }()

	hdcMem, _, callErr := procCreateCompatibleDC.Call(hdcScreen)
	if hdcMem == 0 {
		return nil, 0, 0, fmt.Errorf("cua/desktop: CreateCompatibleDC failed: %w", callErr)
	}
	defer func() { _, _, _ = procDeleteDC.Call(hdcMem) }()

	hbm, _, callErr := procCreateCompatibleBitmap.Call(hdcScreen, uintptr(rw), uintptr(rh))
	if hbm == 0 {
		return nil, 0, 0, fmt.Errorf("cua/desktop: CreateCompatibleBitmap failed: %w", callErr)
	}
	defer func() { _, _, _ = procDeleteObject.Call(hbm) }()

	oldObj, _, callErr := procSelectObject.Call(hdcMem, hbm)
	if oldObj == 0 {
		return nil, 0, 0, fmt.Errorf("cua/desktop: SelectObject failed: %w", callErr)
	}

	bitOK, _, callErr := procBitBlt.Call(
		hdcMem,
		0,
		0,
		uintptr(rw),
		uintptr(rh),
		hdcScreen,
		uintptr(rx),
		uintptr(ry),
		uintptr(gdiSrcCopy|gdiCaptureBlt),
	)
	// Deselect hbm before GetDIBits as required by Win32 GDI.
	_, _, _ = procSelectObject.Call(hdcMem, oldObj)
	if bitOK == 0 {
		return nil, 0, 0, fmt.Errorf("cua/desktop: BitBlt failed: %w", callErr)
	}

	bmi := bitmapInfoHeader{
		biSize:        uint32(unsafe.Sizeof(bitmapInfoHeader{})),
		biWidth:       int32(rw),
		biHeight:      -int32(rh), // top-down DIB
		biPlanes:      1,
		biBitCount:    32,
		biCompression: gdiBiRGB,
		biSizeImage:   uint32(rw * rh * 4),
	}

	raw := make([]byte, rw*rh*4)
	scanLines, _, callErr := procGetDIBits.Call(
		hdcMem,
		hbm,
		0,
		uintptr(rh),
		uintptr(unsafe.Pointer(&raw[0])),
		uintptr(unsafe.Pointer(&bmi)),
		gdiDibRGB,
	)
	if scanLines == 0 {
		return nil, 0, 0, fmt.Errorf("cua/desktop: GetDIBits failed: %w", callErr)
	}

	img := image.NewRGBA(image.Rect(0, 0, rw, rh))
	swizzleBGRAToRGBA(img.Pix, raw)
	return img, rx, ry, nil
}
