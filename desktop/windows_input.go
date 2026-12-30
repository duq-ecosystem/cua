//go:build windows

package desktop

import (
	"context"
	"errors"
	"fmt"
	"syscall"
	"unsafe"
)

var (
	procSendInput        = user32DLL.NewProc("SendInput")
	procGetCursorPos     = user32DLL.NewProc("GetCursorPos")
	procGetAsyncKeyState = user32DLL.NewProc("GetAsyncKeyState")
)

const (
	winInputMouse    uint32 = 0
	winInputKeyboard uint32 = 1

	mouseEventMove        uint32 = 0x0001
	mouseEventLeftDown    uint32 = 0x0002
	mouseEventLeftUp      uint32 = 0x0004
	mouseEventRightDown   uint32 = 0x0008
	mouseEventRightUp     uint32 = 0x0010
	mouseEventMiddleDown  uint32 = 0x0020
	mouseEventMiddleUp    uint32 = 0x0040
	mouseEventWheel       uint32 = 0x0800
	mouseEventHWheel      uint32 = 0x01000
	mouseEventVirtualDesk uint32 = 0x4000
	mouseEventAbsolute    uint32 = 0x8000

	keyEventExtendedKey uint32 = 0x0001
	keyEventKeyUp       uint32 = 0x0002
	keyEventUnicode     uint32 = 0x0004

	winWheelDelta = 120
)

type winMouseInput struct {
	dx          int32
	dy          int32
	mouseData   uint32
	dwFlags     uint32
	time        uint32
	dwExtraInfo uintptr
}

type winKeybdInput struct {
	wVk         uint16
	wScan       uint16
	dwFlags     uint32
	time        uint32
	dwExtraInfo uintptr
}

// winInput matches Win32's tagged union INPUT struct layout (40 bytes on 64-bit, 28 bytes on 32-bit).
type winInput struct {
	inputType uint32
	mi        winMouseInput
}

func makeMouseMoveInput(x, y int) (winInput, error) {
	vx, vy, vw, vh := virtualScreenBounds()
	if vw <= 0 || vh <= 0 {
		return winInput{}, ErrNoDisplay
	}
	nx, ny := normalizeWin32VirtualCoord(x, y, vx, vy, vw, vh)
	return winInput{
		inputType: winInputMouse,
		mi: winMouseInput{
			dx:      nx,
			dy:      ny,
			dwFlags: mouseEventMove | mouseEventAbsolute | mouseEventVirtualDesk,
		},
	}, nil
}

func makeMouseButtonInput(flags uint32) winInput {
	return winInput{
		inputType: winInputMouse,
		mi: winMouseInput{
			dwFlags: flags,
		},
	}
}

func makeMouseWheelInput(flags uint32, delta int32) winInput {
	return winInput{
		inputType: winInputMouse,
		mi: winMouseInput{
			mouseData: uint32(delta),
			dwFlags:   flags,
		},
	}
}

func makeKeybdInput(vk, scan uint16, flags uint32) winInput {
	in := winInput{inputType: winInputKeyboard}
	ki := (*winKeybdInput)(unsafe.Pointer(&in.mi))
	ki.wVk = vk
	ki.wScan = scan
	ki.dwFlags = flags
	return in
}

func sendWinInputs(inputs []winInput) error {
	if len(inputs) == 0 {
		return nil
	}
	r1, _, callErr := procSendInput.Call(
		uintptr(len(inputs)),
		uintptr(unsafe.Pointer(&inputs[0])),
		unsafe.Sizeof(winInput{}),
	)
	inserted := uint32(r1)
	if inserted != uint32(len(inputs)) {
		var err error
		var errno syscall.Errno
		if errors.As(callErr, &errno) && errno != 0 {
			err = errno
		}
		return formatSendInputError(inserted, len(inputs), err)
	}
	return nil
}

func (b *windowsBackend) MoveMouse(ctx context.Context, x, y int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	mv, err := makeMouseMoveInput(x, y)
	if err != nil {
		return err
	}
	return sendWinInputs([]winInput{mv})
}

func (b *windowsBackend) ClickMouse(ctx context.Context, x, y int, button mouseButton, count int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if count <= 0 {
		count = 1
	}

	var downFlag, upFlag uint32
	switch button {
	case mouseLeft:
		downFlag, upFlag = mouseEventLeftDown, mouseEventLeftUp
	case mouseMiddle:
		downFlag, upFlag = mouseEventMiddleDown, mouseEventMiddleUp
	case mouseRight:
		downFlag, upFlag = mouseEventRightDown, mouseEventRightUp
	default:
		return fmt.Errorf("cua/desktop: unsupported mouse button %d", button)
	}

	mv, err := makeMouseMoveInput(x, y)
	if err != nil {
		return err
	}
	inputs := make([]winInput, 0, 1+count*2)
	inputs = append(inputs, mv)
	for range count {
		inputs = append(inputs, makeMouseButtonInput(downFlag), makeMouseButtonInput(upFlag))
	}
	return sendWinInputs(inputs)
}

func (b *windowsBackend) DragMouse(ctx context.Context, fromX, fromY, toX, toY int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	mvFrom, err := makeMouseMoveInput(fromX, fromY)
	if err != nil {
		return err
	}
	mvTo, err := makeMouseMoveInput(toX, toY)
	if err != nil {
		return err
	}
	inputs := []winInput{
		mvFrom,
		makeMouseButtonInput(mouseEventLeftDown),
		mvTo,
		makeMouseButtonInput(mouseEventLeftUp),
	}
	return sendWinInputs(inputs)
}

func (b *windowsBackend) ScrollMouse(ctx context.Context, x, y int, move bool, deltaX, deltaY int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	var inputs []winInput
	if move {
		mv, err := makeMouseMoveInput(x, y)
		if err != nil {
			return err
		}
		inputs = append(inputs, mv)
	}
	if deltaY != 0 {
		// Positive DeltaY scrolls down -> negative Win32 WHEEL_DELTA.
		inputs = append(inputs, makeMouseWheelInput(mouseEventWheel, win32WheelDelta(deltaY, true)))
	}
	if deltaX != 0 {
		inputs = append(inputs, makeMouseWheelInput(mouseEventHWheel, win32WheelDelta(deltaX, false)))
	}
	return sendWinInputs(inputs)
}

func (b *windowsBackend) TypeText(ctx context.Context, text string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	units := encodeUTF16Units(text)
	if len(units) == 0 {
		return nil
	}
	inputs := make([]winInput, 0, len(units)*2)
	for _, u := range units {
		inputs = append(
			inputs,
			makeKeybdInput(0, u, keyEventUnicode),
			makeKeybdInput(0, u, keyEventUnicode|keyEventKeyUp),
		)
	}
	return sendWinInputs(inputs)
}

func (b *windowsBackend) PressKey(ctx context.Context, key string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	vks, err := parseWin32KeyChord(key)
	if err != nil {
		return err
	}
	inputs := make([]winInput, 0, len(vks)*2)
	for _, vk := range vks {
		var flags uint32
		if isWin32ExtendedVK(vk) {
			flags |= keyEventExtendedKey
		}
		inputs = append(inputs, makeKeybdInput(vk, 0, flags))
	}
	for i := len(vks) - 1; i >= 0; i-- {
		vk := vks[i]
		flags := keyEventKeyUp
		if isWin32ExtendedVK(vk) {
			flags |= keyEventExtendedKey
		}
		inputs = append(inputs, makeKeybdInput(vk, 0, flags))
	}
	return sendWinInputs(inputs)
}

func (b *windowsBackend) CursorPos() (int, int, bool) {
	var pt winPoint
	ok, _, _ := procGetCursorPos.Call(uintptr(unsafe.Pointer(&pt)))
	if ok == 0 {
		return 0, 0, false
	}
	return int(pt.x), int(pt.y), true
}

func (b *windowsBackend) PointerState() (int, int, bool, bool) {
	x, y, ok := b.CursorPos()
	if !ok {
		return 0, 0, false, false
	}
	pressed := isWin32VKDown(0x01) || isWin32VKDown(0x02) || isWin32VKDown(0x04)
	return x, y, pressed, true
}

func isWin32VKDown(vk uintptr) bool {
	r1, _, _ := procGetAsyncKeyState.Call(vk)
	return (uint16(r1) & 0x8000) != 0
}
