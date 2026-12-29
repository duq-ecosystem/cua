//go:build windows

package desktop

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"unsafe"

	"github.com/duq-ecosystem/cua"
)

var (
	user32DLL   = syscall.NewLazyDLL("user32.dll")
	kernel32DLL = syscall.NewLazyDLL("kernel32.dll")

	procSetProcessDpiAwarenessContext = user32DLL.NewProc("SetProcessDpiAwarenessContext")
	procGetDesktopWindow              = user32DLL.NewProc("GetDesktopWindow")
	procGetSystemMetrics              = user32DLL.NewProc("GetSystemMetrics")
	procEnumWindows                   = user32DLL.NewProc("EnumWindows")
	procEnumDisplayMonitors           = user32DLL.NewProc("EnumDisplayMonitors")
	procMonitorFromWindow             = user32DLL.NewProc("MonitorFromWindow")
	procIsWindowVisible               = user32DLL.NewProc("IsWindowVisible")
	procIsWindow                      = user32DLL.NewProc("IsWindow")
	procIsIconic                      = user32DLL.NewProc("IsIconic")
	procShowWindow                    = user32DLL.NewProc("ShowWindow")
	procBringWindowToTop              = user32DLL.NewProc("BringWindowToTop")
	procSetForegroundWindow           = user32DLL.NewProc("SetForegroundWindow")
	procGetForegroundWindow           = user32DLL.NewProc("GetForegroundWindow")
	procGetWindowTextW                = user32DLL.NewProc("GetWindowTextW")
	procGetWindowRect                 = user32DLL.NewProc("GetWindowRect")
	procGetWindowThreadProcessId      = user32DLL.NewProc("GetWindowThreadProcessId")

	procOpenProcess                = kernel32DLL.NewProc("OpenProcess")
	procQueryFullProcessImageNameW = kernel32DLL.NewProc("QueryFullProcessImageNameW")
	procCloseHandle                = kernel32DLL.NewProc("CloseHandle")
)

const (
	dpiAwarenessContextPerMonitorAwareV2 = ^uintptr(3) // -4

	smXVirtualScreen  = 76
	smYVirtualScreen  = 77
	smCXVirtualScreen = 78
	smCYVirtualScreen = 79

	swRestore               = 9
	monitorDefaultToNearest = 2
	processQueryLimitedInfo = 0x1000
)

type winRect struct {
	left   int32
	top    int32
	right  int32
	bottom int32
}

type winPoint struct {
	x int32
	y int32
}

type windowsBackend struct{}

func openPlatformBackend(_ string, _ func(string) (string, bool)) (platformBackend, error) {
	if procSetProcessDpiAwarenessContext.Find() == nil {
		_, _, _ = procSetProcessDpiAwarenessContext.Call(dpiAwarenessContextPerMonitorAwareV2)
	}
	desktopHWND, _, _ := procGetDesktopWindow.Call()
	cxVirtual := getSystemMetric(smCXVirtualScreen)
	if desktopHWND == 0 || cxVirtual <= 0 {
		return nil, ErrNoDisplay
	}
	return &windowsBackend{}, nil
}

func getSystemMetric(index int32) int {
	r1, _, _ := procGetSystemMetrics.Call(uintptr(index))
	return int(int32(uint32(r1)))
}

func (b *windowsBackend) Close() error {
	return nil
}

type rawWinEntry struct {
	hwnd  uintptr
	title string
	rect  winRect
}

var (
	winEnumSeq    uintptr
	winEnumStates sync.Map // uintptr -> *[]rawWinEntry
	monEnumStates sync.Map // uintptr -> *map[uintptr]int
	winEnumCBOnce sync.Once
	winEnumCBAddr uintptr
	monEnumCBOnce sync.Once
	monEnumCBAddr uintptr
)

func getEnumWindowsCallback() uintptr {
	winEnumCBOnce.Do(func() {
		winEnumCBAddr = syscall.NewCallback(func(hwnd, lParam uintptr) uintptr {
			v, ok := winEnumStates.Load(lParam)
			if !ok {
				return 0
			}
			list := v.(*[]rawWinEntry)

			vis, _, _ := procIsWindowVisible.Call(hwnd)
			if vis == 0 {
				return 1
			}

			var titleBuf [512]uint16
			n, _, _ := procGetWindowTextW.Call(hwnd, uintptr(unsafe.Pointer(&titleBuf[0])), uintptr(len(titleBuf)))
			if n == 0 {
				return 1
			}
			if int(n) > len(titleBuf) {
				n = uintptr(len(titleBuf))
			}
			title := syscall.UTF16ToString(titleBuf[:n])
			if strings.TrimSpace(title) == "" {
				return 1
			}

			var rc winRect
			okRect, _, _ := procGetWindowRect.Call(hwnd, uintptr(unsafe.Pointer(&rc)))
			if okRect == 0 {
				return 1
			}
			if rc.right-rc.left <= 0 || rc.bottom-rc.top <= 0 {
				return 1
			}

			*list = append(*list, rawWinEntry{
				hwnd:  hwnd,
				title: title,
				rect:  rc,
			})
			return 1
		})
	})
	return winEnumCBAddr
}

func getEnumMonitorsCallback() uintptr {
	monEnumCBOnce.Do(func() {
		monEnumCBAddr = syscall.NewCallback(func(hMonitor, _, _, dwData uintptr) uintptr {
			v, ok := monEnumStates.Load(dwData)
			if !ok {
				return 0
			}
			m := v.(*map[uintptr]int)
			if _, exists := (*m)[hMonitor]; !exists {
				(*m)[hMonitor] = len(*m)
			}
			return 1
		})
	})
	return monEnumCBAddr
}

func enumerateMonitorIndices() map[uintptr]int {
	indices := make(map[uintptr]int)
	tok := atomic.AddUintptr(&winEnumSeq, 1)
	monEnumStates.Store(tok, &indices)
	defer monEnumStates.Delete(tok)

	_, _, _ = procEnumDisplayMonitors.Call(0, 0, getEnumMonitorsCallback(), tok)
	return indices
}

func (b *windowsBackend) Windows(ctx context.Context) ([]Window, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	monIndices := enumerateMonitorIndices()
	fgHWND, _, _ := procGetForegroundWindow.Call()

	var raw []rawWinEntry
	tok := atomic.AddUintptr(&winEnumSeq, 1)
	winEnumStates.Store(tok, &raw)
	defer winEnumStates.Delete(tok)

	ok, _, callErr := procEnumWindows.Call(getEnumWindowsCallback(), tok)
	if ok == 0 && len(raw) == 0 {
		return nil, fmt.Errorf("cua/desktop: EnumWindows failed: %w", callErr)
	}

	out := make([]Window, 0, len(raw))
	for _, entry := range raw {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		hMon, _, _ := procMonitorFromWindow.Call(entry.hwnd, monitorDefaultToNearest)
		monIdx := monIndices[hMon]

		out = append(out, Window{
			ID:      fmt.Sprintf("0x%x", entry.hwnd),
			Title:   entry.title,
			App:     queryWindowAppName(entry.hwnd),
			Focused: entry.hwnd == fgHWND && fgHWND != 0,
			Monitor: monIdx,
			Bounds: cua.Rect{
				X: int(entry.rect.left),
				Y: int(entry.rect.top),
				W: int(entry.rect.right - entry.rect.left),
				H: int(entry.rect.bottom - entry.rect.top),
			},
		})
	}
	return out, nil
}

func queryWindowAppName(hwnd uintptr) string {
	var pid uint32
	_, _, _ = procGetWindowThreadProcessId.Call(hwnd, uintptr(unsafe.Pointer(&pid)))
	if pid == 0 {
		return ""
	}
	hProc, _, _ := procOpenProcess.Call(processQueryLimitedInfo, 0, uintptr(pid))
	if hProc == 0 {
		return ""
	}
	defer procCloseHandle.Call(hProc)

	var pathBuf [1024]uint16
	size := uint32(len(pathBuf))
	r1, _, _ := procQueryFullProcessImageNameW.Call(hProc, 0, uintptr(unsafe.Pointer(&pathBuf[0])), uintptr(unsafe.Pointer(&size)))
	if r1 == 0 || size == 0 {
		return ""
	}
	if int(size) > len(pathBuf) {
		size = uint32(len(pathBuf))
	}
	return filepath.Base(syscall.UTF16ToString(pathBuf[:size]))
}

func (b *windowsBackend) FocusWindow(ctx context.Context, id string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	hwnd, err := parseWin32HWND(id)
	if err != nil {
		return err
	}
	valid, _, _ := procIsWindow.Call(hwnd)
	if valid == 0 {
		return fmt.Errorf("cua/desktop: window %q does not exist", id)
	}

	iconic, _, _ := procIsIconic.Call(hwnd)
	if iconic != 0 {
		_, _, _ = procShowWindow.Call(hwnd, swRestore)
	}

	_, _, _ = procBringWindowToTop.Call(hwnd)
	_, _, _ = procSetForegroundWindow.Call(hwnd)

	stillValid, _, _ := procIsWindow.Call(hwnd)
	if stillValid == 0 {
		return fmt.Errorf("cua/desktop: window %q does not exist", id)
	}
	return nil
}
