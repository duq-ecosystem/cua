//go:build windows

package desktop

import (
	"context"
	"fmt"
	"runtime"
	"strings"
	"syscall"
	"unsafe"

	"github.com/duq-ecosystem/cua"
)

var (
	ole32DLL    = syscall.NewLazyDLL("ole32.dll")
	oleaut32DLL = syscall.NewLazyDLL("oleaut32.dll")

	procCoInitializeEx   = ole32DLL.NewProc("CoInitializeEx")
	procCoUninitialize   = ole32DLL.NewProc("CoUninitialize")
	procCoCreateInstance = ole32DLL.NewProc("CoCreateInstance")

	procSysStringLen  = oleaut32DLL.NewProc("SysStringLen")
	procSysFreeString = oleaut32DLL.NewProc("SysFreeString")
	procVariantClear  = oleaut32DLL.NewProc("VariantClear")
)

const (
	coinitMultithreaded = 0x0
	clsctxInprocServer  = 0x1

	hrSOK            uint32 = 0x00000000
	hrSFalse         uint32 = 0x00000001
	hrRPCChangedMode uint32 = 0x80010106

	treeScopeDescendants int32 = 4
	treeScopeSubtree     int32 = 7

	uiaPropBoundingRectangle  int32 = 30001
	uiaPropControlType        int32 = 30003
	uiaPropName               int32 = 30005
	uiaPropHasKeyboardFocus   int32 = 30008
	uiaPropIsEnabled          int32 = 30010
	uiaPropAutomationID       int32 = 30011
	uiaPropNativeWindowHandle int32 = 30020
	uiaPropIsOffscreen        int32 = 30022
	uiaPropValueValue         int32 = 30045
	uiaPropToggleState        int32 = 30086

	vtI4   uint16 = 3
	vtBSTR uint16 = 8
)

type comGUID struct {
	Data1 uint32
	Data2 uint16
	Data3 uint16
	Data4 [8]byte
}

var (
	// CLSID_CUIAutomation8 {E22AD333-B25F-460C-83D0-0581107395C9}
	clsidCUIAutomation8 = comGUID{
		Data1: 0xE22AD333,
		Data2: 0xB25F,
		Data3: 0x460C,
		Data4: [8]byte{0x83, 0xD0, 0x05, 0x81, 0x10, 0x73, 0x95, 0xC9},
	}
	// CLSID_CUIAutomation {FF48DBA4-60EF-4201-AA87-54103EEF594E}
	clsidCUIAutomation = comGUID{
		Data1: 0xFF48DBA4,
		Data2: 0x60EF,
		Data3: 0x4201,
		Data4: [8]byte{0xAA, 0x87, 0x54, 0x10, 0x3E, 0xEF, 0x59, 0x4E},
	}
	// IID_IUIAutomation {30CBE57D-D9D0-452A-AB13-7AC5AC4825EE}
	iidIUIAutomation = comGUID{
		Data1: 0x30CBE57D,
		Data2: 0xD9D0,
		Data3: 0x452A,
		Data4: [8]byte{0xAB, 0x13, 0x7A, 0xC5, 0xAC, 0x48, 0x25, 0xEE},
	}
)

type comIface struct {
	vtbl *[128]uintptr
}

func (c *comIface) release() {
	if c != nil {
		_, _, _ = syscall.SyscallN(c.vtbl[2], uintptr(unsafe.Pointer(c)))
	}
}

type winVariant struct {
	vt         uint16
	wReserved1 uint16
	wReserved2 uint16
	wReserved3 uint16
	val        [2]uintptr
}

func hresultSucceeded(hr uintptr) bool {
	return int32(uint32(hr)) >= 0
}

func decodeBSTR(bstr *uint16) string {
	if bstr == nil {
		return ""
	}
	n, _, _ := procSysStringLen.Call(uintptr(unsafe.Pointer(bstr)))
	if n == 0 {
		return ""
	}
	return syscall.UTF16ToString(unsafe.Slice(bstr, int(n)))
}

func readAndFreeBSTR(bstr *uint16) string {
	if bstr == nil {
		return ""
	}
	defer procSysFreeString.Call(uintptr(unsafe.Pointer(bstr)))
	return decodeBSTR(bstr)
}

func readVariantBSTR(v *winVariant) string {
	if v.vt != vtBSTR || v.val[0] == 0 {
		return ""
	}
	bstr := *(*(*uint16))(unsafe.Pointer(&v.val[0]))
	return decodeBSTR(bstr)
}

func clearVariant(v *winVariant) {
	_, _, _ = procVariantClear.Call(uintptr(unsafe.Pointer(v)))
}

func createUIAutomation() (*comIface, error) {
	var uia *comIface
	hr, _, _ := procCoCreateInstance.Call(
		uintptr(unsafe.Pointer(&clsidCUIAutomation8)),
		0,
		clsctxInprocServer,
		uintptr(unsafe.Pointer(&iidIUIAutomation)),
		uintptr(unsafe.Pointer(&uia)),
	)
	if hresultSucceeded(hr) && uia != nil {
		return uia, nil
	}

	hr, _, _ = procCoCreateInstance.Call(
		uintptr(unsafe.Pointer(&clsidCUIAutomation)),
		0,
		clsctxInprocServer,
		uintptr(unsafe.Pointer(&iidIUIAutomation)),
		uintptr(unsafe.Pointer(&uia)),
	)
	if hresultSucceeded(hr) && uia != nil {
		return uia, nil
	}
	return nil, fmt.Errorf("cua/desktop: CoCreateInstance(IUIAutomation) failed: HRESULT 0x%08x", uint32(hr))
}

func (b *windowsBackend) Elements(ctx context.Context, windowID string) ([]rawElement, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	hr, _, _ := procCoInitializeEx.Call(0, coinitMultithreaded)
	code := uint32(hr)
	switch code {
	case hrSOK, hrSFalse:
		defer procCoUninitialize.Call()
	case hrRPCChangedMode:
		// Thread already has a COM apartment; proceed without calling CoUninitialize.
	default:
		if int32(code) < 0 {
			return nil, fmt.Errorf("cua/desktop: CoInitializeEx failed: HRESULT 0x%08x", code)
		}
	}

	uia, err := createUIAutomation()
	if err != nil {
		return nil, err
	}
	defer uia.release()

	var root *comIface
	if windowID != "" {
		hwnd, err := parseWin32HWND(windowID)
		if err != nil {
			return nil, err
		}
		valid, _, _ := procIsWindow.Call(hwnd)
		if valid == 0 {
			return nil, fmt.Errorf("cua/desktop: window %q does not exist", windowID)
		}
		hr, _, _ = syscall.SyscallN(uia.vtbl[6], uintptr(unsafe.Pointer(uia)), hwnd, uintptr(unsafe.Pointer(&root)))
		if !hresultSucceeded(hr) || root == nil {
			return nil, fmt.Errorf("cua/desktop: IUIAutomation.ElementFromHandle(%q) failed: HRESULT 0x%08x", windowID, uint32(hr))
		}
	} else {
		hr, _, _ = syscall.SyscallN(uia.vtbl[5], uintptr(unsafe.Pointer(uia)), uintptr(unsafe.Pointer(&root)))
		if !hresultSucceeded(hr) || root == nil {
			return nil, fmt.Errorf("cua/desktop: IUIAutomation.GetRootElement failed: HRESULT 0x%08x", uint32(hr))
		}
	}
	defer root.release()

	var cond *comIface
	hr, _, _ = syscall.SyscallN(uia.vtbl[18], uintptr(unsafe.Pointer(uia)), uintptr(unsafe.Pointer(&cond)))
	if !hresultSucceeded(hr) || cond == nil {
		return nil, fmt.Errorf("cua/desktop: IUIAutomation.get_ControlViewCondition failed: HRESULT 0x%08x", uint32(hr))
	}
	defer cond.release()

	var cacheReq *comIface
	hr, _, _ = syscall.SyscallN(uia.vtbl[20], uintptr(unsafe.Pointer(uia)), uintptr(unsafe.Pointer(&cacheReq)))
	if !hresultSucceeded(hr) || cacheReq == nil {
		return nil, fmt.Errorf("cua/desktop: IUIAutomation.CreateCacheRequest failed: HRESULT 0x%08x", uint32(hr))
	}
	defer cacheReq.release()

	cacheProps := []int32{
		uiaPropBoundingRectangle,
		uiaPropControlType,
		uiaPropName,
		uiaPropHasKeyboardFocus,
		uiaPropIsEnabled,
		uiaPropAutomationID,
		uiaPropNativeWindowHandle,
		uiaPropIsOffscreen,
		uiaPropValueValue,
		uiaPropToggleState,
	}
	for _, propID := range cacheProps {
		hr, _, _ = syscall.SyscallN(cacheReq.vtbl[3], uintptr(unsafe.Pointer(cacheReq)), uintptr(propID))
		if !hresultSucceeded(hr) {
			return nil, fmt.Errorf("cua/desktop: CacheRequest.AddProperty(%d) failed: HRESULT 0x%08x", propID, uint32(hr))
		}
	}

	var foundArray *comIface
	hr, _, _ = syscall.SyscallN(
		root.vtbl[8],
		uintptr(unsafe.Pointer(root)),
		uintptr(treeScopeDescendants),
		uintptr(unsafe.Pointer(cond)),
		uintptr(unsafe.Pointer(cacheReq)),
		uintptr(unsafe.Pointer(&foundArray)),
	)
	if !hresultSucceeded(hr) {
		return nil, fmt.Errorf("cua/desktop: FindAllBuildCache failed: HRESULT 0x%08x", uint32(hr))
	}
	if foundArray == nil {
		return nil, nil
	}
	defer foundArray.release()

	var length int32
	hr, _, _ = syscall.SyscallN(foundArray.vtbl[3], uintptr(unsafe.Pointer(foundArray)), uintptr(unsafe.Pointer(&length)))
	if !hresultSucceeded(hr) {
		return nil, fmt.Errorf("cua/desktop: ElementArray.get_Length failed: HRESULT 0x%08x", uint32(hr))
	}
	if length <= 0 {
		return nil, nil
	}

	elements := make([]rawElement, 0, length)
	for i := int32(0); i < length; i++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var el *comIface
		hr, _, _ = syscall.SyscallN(
			foundArray.vtbl[4],
			uintptr(unsafe.Pointer(foundArray)),
			uintptr(i),
			uintptr(unsafe.Pointer(&el)),
		)
		if !hresultSucceeded(hr) || el == nil {
			continue
		}
		if raw, ok := b.readUIACachedElement(el, windowID); ok {
			elements = append(elements, raw)
		}
	}
	return elements, nil
}

type uiaElementIdentity struct {
	windowID     string
	nativeHWND   uintptr
	role         string
	name         string
	automationID string
	bounds       cua.Rect
}

func (b *windowsBackend) readUIACachedElement(el *comIface, windowID string) (rawElement, bool) {
	raw, ident, ok := decodeUIACachedElement(el, windowID)
	if !ok {
		return rawElement{}, false
	}
	raw.Verify = func(vctx context.Context) (cua.Rect, bool) {
		return b.verifyUIAElement(vctx, ident)
	}
	return raw, true
}

func (b *windowsBackend) verifyUIAElement(ctx context.Context, ident uiaElementIdentity) (cua.Rect, bool) {
	if ident.nativeHWND != 0 {
		valid, _, _ := procIsWindow.Call(ident.nativeHWND)
		if valid == 0 {
			return cua.Rect{}, false
		}
		vis, _, _ := procIsWindowVisible.Call(ident.nativeHWND)
		if vis == 0 {
			return cua.Rect{}, false
		}
	}
	scopeWin := ident.windowID
	if scopeWin == "" && ident.nativeHWND != 0 {
		scopeWin = fmt.Sprintf("0x%x", ident.nativeHWND)
	}
	live, err := b.queryUIAIdentities(ctx, scopeWin)
	if err != nil {
		return cua.Rect{}, false
	}
	bestIdx := -1
	bestDist := int(^uint(0) >> 1)
	cx0 := ident.bounds.X + ident.bounds.W/2
	cy0 := ident.bounds.Y + ident.bounds.H/2
	for i, cand := range live {
		if cand.role != ident.role || cand.name != ident.name || cand.automationID != ident.automationID {
			continue
		}
		dx := (cand.bounds.X + cand.bounds.W/2) - cx0
		dy := (cand.bounds.Y + cand.bounds.H/2) - cy0
		dist := dx*dx + dy*dy
		if dist < bestDist {
			bestDist = dist
			bestIdx = i
		}
	}
	if bestIdx < 0 {
		return cua.Rect{}, false
	}
	return live[bestIdx].bounds, true
}

func (b *windowsBackend) queryUIAIdentities(ctx context.Context, windowID string) ([]uiaElementIdentity, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	hr, _, _ := procCoInitializeEx.Call(0, coinitMultithreaded)
	code := uint32(hr)
	switch code {
	case hrSOK, hrSFalse:
		defer procCoUninitialize.Call()
	case hrRPCChangedMode:
	default:
		if int32(code) < 0 {
			return nil, fmt.Errorf("cua/desktop: CoInitializeEx failed: HRESULT 0x%08x", code)
		}
	}

	uia, err := createUIAutomation()
	if err != nil {
		return nil, err
	}
	defer uia.release()

	var root *comIface
	if windowID != "" {
		hwnd, err := parseWin32HWND(windowID)
		if err != nil {
			return nil, err
		}
		valid, _, _ := procIsWindow.Call(hwnd)
		if valid == 0 {
			return nil, nil
		}
		hr, _, _ = syscall.SyscallN(uia.vtbl[6], uintptr(unsafe.Pointer(uia)), hwnd, uintptr(unsafe.Pointer(&root)))
		if !hresultSucceeded(hr) || root == nil {
			return nil, nil
		}
	} else {
		hr, _, _ = syscall.SyscallN(uia.vtbl[5], uintptr(unsafe.Pointer(uia)), uintptr(unsafe.Pointer(&root)))
		if !hresultSucceeded(hr) || root == nil {
			return nil, nil
		}
	}
	defer root.release()

	var cond *comIface
	hr, _, _ = syscall.SyscallN(uia.vtbl[18], uintptr(unsafe.Pointer(uia)), uintptr(unsafe.Pointer(&cond)))
	if !hresultSucceeded(hr) || cond == nil {
		return nil, nil
	}
	defer cond.release()

	var cacheReq *comIface
	hr, _, _ = syscall.SyscallN(uia.vtbl[20], uintptr(unsafe.Pointer(uia)), uintptr(unsafe.Pointer(&cacheReq)))
	if !hresultSucceeded(hr) || cacheReq == nil {
		return nil, nil
	}
	defer cacheReq.release()

	for _, propID := range []int32{
		uiaPropBoundingRectangle,
		uiaPropControlType,
		uiaPropName,
		uiaPropIsEnabled,
		uiaPropAutomationID,
		uiaPropNativeWindowHandle,
		uiaPropIsOffscreen,
	} {
		hr, _, _ = syscall.SyscallN(cacheReq.vtbl[3], uintptr(unsafe.Pointer(cacheReq)), uintptr(propID))
		if !hresultSucceeded(hr) {
			return nil, nil
		}
	}

	var foundArray *comIface
	hr, _, _ = syscall.SyscallN(
		root.vtbl[8],
		uintptr(unsafe.Pointer(root)),
		uintptr(treeScopeSubtree),
		uintptr(unsafe.Pointer(cond)),
		uintptr(unsafe.Pointer(cacheReq)),
		uintptr(unsafe.Pointer(&foundArray)),
	)
	if !hresultSucceeded(hr) || foundArray == nil {
		return nil, nil
	}
	defer foundArray.release()

	var length int32
	hr, _, _ = syscall.SyscallN(foundArray.vtbl[3], uintptr(unsafe.Pointer(foundArray)), uintptr(unsafe.Pointer(&length)))
	if !hresultSucceeded(hr) || length <= 0 {
		return nil, nil
	}

	out := make([]uiaElementIdentity, 0, length)
	for i := int32(0); i < length; i++ {
		var el *comIface
		hr, _, _ = syscall.SyscallN(foundArray.vtbl[4], uintptr(unsafe.Pointer(foundArray)), uintptr(i), uintptr(unsafe.Pointer(&el)))
		if !hresultSucceeded(hr) || el == nil {
			continue
		}
		if _, ident, ok := decodeUIACachedElement(el, windowID); ok {
			out = append(out, ident)
		}
	}
	return out, nil
}

func decodeUIACachedElement(el *comIface, windowID string) (rawElement, uiaElementIdentity, bool) {
	defer el.release()

	var ctrlType int32
	hr, _, _ := syscall.SyscallN(el.vtbl[53], uintptr(unsafe.Pointer(el)), uintptr(unsafe.Pointer(&ctrlType)))
	if !hresultSucceeded(hr) {
		return rawElement{}, uiaElementIdentity{}, false
	}
	role, keep := uiaControlTypeRole(ctrlType)
	if !keep {
		return rawElement{}, uiaElementIdentity{}, false
	}

	var isOffscreen int32
	hr, _, _ = syscall.SyscallN(el.vtbl[70], uintptr(unsafe.Pointer(el)), uintptr(unsafe.Pointer(&isOffscreen)))
	if !hresultSucceeded(hr) || isOffscreen != 0 {
		return rawElement{}, uiaElementIdentity{}, false
	}

	var isEnabled int32
	hr, _, _ = syscall.SyscallN(el.vtbl[60], uintptr(unsafe.Pointer(el)), uintptr(unsafe.Pointer(&isEnabled)))
	if !hresultSucceeded(hr) || isEnabled == 0 {
		return rawElement{}, uiaElementIdentity{}, false
	}

	var rc winRect
	hr, _, _ = syscall.SyscallN(el.vtbl[75], uintptr(unsafe.Pointer(el)), uintptr(unsafe.Pointer(&rc)))
	if !hresultSucceeded(hr) {
		return rawElement{}, uiaElementIdentity{}, false
	}
	w := int(rc.right - rc.left)
	h := int(rc.bottom - rc.top)
	if w <= 0 || h <= 0 {
		return rawElement{}, uiaElementIdentity{}, false
	}

	var bstrName *uint16
	hr, _, _ = syscall.SyscallN(el.vtbl[55], uintptr(unsafe.Pointer(el)), uintptr(unsafe.Pointer(&bstrName)))
	var name string
	if hresultSucceeded(hr) {
		name = readAndFreeBSTR(bstrName)
	}
	if ctrlType == uiaControlText && strings.TrimSpace(name) == "" {
		return rawElement{}, uiaElementIdentity{}, false
	}

	var bstrAutoID *uint16
	hr, _, _ = syscall.SyscallN(el.vtbl[61], uintptr(unsafe.Pointer(el)), uintptr(unsafe.Pointer(&bstrAutoID)))
	var autoID string
	if hresultSucceeded(hr) {
		autoID = readAndFreeBSTR(bstrAutoID)
	}

	var nativeHWND uintptr
	_, _, _ = syscall.SyscallN(el.vtbl[68], uintptr(unsafe.Pointer(el)), uintptr(unsafe.Pointer(&nativeHWND)))

	var states []string
	var hasFocus int32
	hr, _, _ = syscall.SyscallN(el.vtbl[58], uintptr(unsafe.Pointer(el)), uintptr(unsafe.Pointer(&hasFocus)))
	if hresultSucceeded(hr) && hasFocus != 0 {
		states = append(states, "focused")
	}

	var valVar winVariant
	hr, _, _ = syscall.SyscallN(
		el.vtbl[12],
		uintptr(unsafe.Pointer(el)),
		uintptr(uiaPropValueValue),
		uintptr(unsafe.Pointer(&valVar)),
	)
	var value string
	if hresultSucceeded(hr) {
		value = readVariantBSTR(&valVar)
		clearVariant(&valVar)
	}

	var togVar winVariant
	hr, _, _ = syscall.SyscallN(
		el.vtbl[12],
		uintptr(unsafe.Pointer(el)),
		uintptr(uiaPropToggleState),
		uintptr(unsafe.Pointer(&togVar)),
	)
	if hresultSucceeded(hr) {
		if togVar.vt == vtI4 {
			switch int32(uint32(togVar.val[0])) {
			case 1:
				states = append(states, "checked")
			case 2:
				states = append(states, "indeterminate")
			}
		}
		clearVariant(&togVar)
	}

	bounds := cua.Rect{
		X: int(rc.left),
		Y: int(rc.top),
		W: w,
		H: h,
	}
	ident := uiaElementIdentity{
		windowID:     windowID,
		nativeHWND:   nativeHWND,
		role:         role,
		name:         name,
		automationID: autoID,
		bounds:       bounds,
	}
	return rawElement{
		Role:   role,
		Name:   name,
		Value:  value,
		States: states,
		Bounds: bounds,
	}, ident, true
}
