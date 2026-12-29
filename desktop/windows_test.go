//go:build windows

package desktop

import (
	"reflect"
	"runtime"
	"testing"
	"unsafe"
)

func TestWindowsStructLayouts(t *testing.T) {
	is64Bit := runtime.GOARCH == "amd64" || runtime.GOARCH == "arm64"

	wantInputSize := uintptr(28)
	wantMouseOffset := uintptr(4)
	wantMouseSize := uintptr(24)
	wantKeybdSize := uintptr(16)
	wantVariantSize := uintptr(16)
	if is64Bit {
		wantInputSize = 40
		wantMouseOffset = 8
		wantMouseSize = 32
		wantKeybdSize = 24
		wantVariantSize = 24
	}

	if got := unsafe.Sizeof(winInput{}); got != wantInputSize {
		t.Fatalf("sizeof(winInput) = %d, want %d", got, wantInputSize)
	}
	if got := unsafe.Offsetof(winInput{}.mi); got != wantMouseOffset {
		t.Fatalf("offsetof(winInput.mi) = %d, want %d", got, wantMouseOffset)
	}
	if got := unsafe.Sizeof(winMouseInput{}); got != wantMouseSize {
		t.Fatalf("sizeof(winMouseInput) = %d, want %d", got, wantMouseSize)
	}
	if got := unsafe.Sizeof(winKeybdInput{}); got != wantKeybdSize {
		t.Fatalf("sizeof(winKeybdInput) = %d, want %d", got, wantKeybdSize)
	}
	if got := unsafe.Sizeof(bitmapInfoHeader{}); got != 40 {
		t.Fatalf("sizeof(bitmapInfoHeader) = %d, want 40", got)
	}
	if got := unsafe.Sizeof(winVariant{}); got != wantVariantSize {
		t.Fatalf("sizeof(winVariant) = %d, want %d", got, wantVariantSize)
	}
	if got := unsafe.Sizeof(comGUID{}); got != 16 {
		t.Fatalf("sizeof(comGUID) = %d, want 16", got)
	}
	if got := unsafe.Sizeof(winRect{}); got != 16 {
		t.Fatalf("sizeof(winRect) = %d, want 16", got)
	}
}

func TestWindowsKeybdInputUnionAndBGRASwizzle(t *testing.T) {
	in := makeKeybdInput(winVKReturn, 0x1C, keyEventKeyUp)
	if in.inputType != winInputKeyboard {
		t.Fatalf("inputType = %d, want %d", in.inputType, winInputKeyboard)
	}
	ki := (*winKeybdInput)(unsafe.Pointer(&in.mi))
	if ki.wVk != winVKReturn || ki.wScan != 0x1C || ki.dwFlags != keyEventKeyUp {
		t.Fatalf("unexpected winKeybdInput fields: %+v", *ki)
	}

	wheel := makeMouseWheelInput(mouseEventWheel, -winWheelDelta)
	if int32(wheel.mi.mouseData) != -120 {
		t.Fatalf("wheel mouseData = %d, want -120", int32(wheel.mi.mouseData))
	}

	src := []byte{0x01, 0x02, 0x03, 0x00}
	dst := make([]byte, 4)
	swizzleBGRAToRGBA(dst, src)
	if !reflect.DeepEqual(dst, []byte{0x03, 0x02, 0x01, 0xFF}) {
		t.Fatalf("swizzle mismatch: %#x", dst)
	}
}
