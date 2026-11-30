//go:build windows

package platform

import (
	"context"
	"runtime"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

const (
	wmClose            = 0x0010
	wmDestroy          = 0x0002
	wmPowerBroadcast   = 0x0218
	pbtAPMResumeAuto   = 0x0012
	pbtAPMResumeSusp   = 0x0007
	hwndMessage        = ^uintptr(2) // (HWND)-3
)

var (
	procRegisterClassExW   = modUser32.NewProc("RegisterClassExW")
	procCreateWindowExW    = modUser32.NewProc("CreateWindowExW")
	procDefWindowProcW     = modUser32.NewProc("DefWindowProcW")
	procGetMessageW        = modUser32.NewProc("GetMessageW")
	procTranslateMessage   = modUser32.NewProc("TranslateMessage")
	procDispatchMessageW   = modUser32.NewProc("DispatchMessageW")
	procPostMessageW       = modUser32.NewProc("PostMessageW")
	procPostQuitMessage    = modUser32.NewProc("PostQuitMessage")
	procDestroyWindow      = modUser32.NewProc("DestroyWindow")

	modKernel32Power  = syscall.NewLazyDLL("kernel32.dll")
	procGetModuleHand = modKernel32Power.NewProc("GetModuleHandleW")

	powerWakeMu       sync.Mutex
	powerWakeLastAt   time.Time
	powerWakeCallback func()
	powerWndProcOnce  sync.Once
	powerWndProcPtr   uintptr
)

type wndClassExW struct {
	CbSize        uint32
	Style         uint32
	LpfnWndProc   uintptr
	CbClsExtra    int32
	CbWndExtra    int32
	HInstance     uintptr
	HIcon         uintptr
	HCursor       uintptr
	HbrBackground uintptr
	LpszMenuName  *uint16
	LpszClassName *uint16
	HIconSm       uintptr
}

type winMsg struct {
	Hwnd    uintptr
	Message uint32
	WParam  uintptr
	LParam  uintptr
	Time    uint32
	Pt      struct {
		X, Y int32
	}
}

func getPowerWndProc() uintptr {
	powerWndProcOnce.Do(func() {
		powerWndProcPtr = syscall.NewCallback(func(hwnd uintptr, msg uint32, wParam, lParam uintptr) uintptr {
			switch msg {
			case wmPowerBroadcast:
				if wParam == pbtAPMResumeAuto || wParam == pbtAPMResumeSusp {
					powerWakeMu.Lock()
					cb := powerWakeCallback
					now := time.Now()
					allow := cb != nil && (powerWakeLastAt.IsZero() || now.Sub(powerWakeLastAt) >= 2*time.Second)
					if allow {
						powerWakeLastAt = now
					}
					powerWakeMu.Unlock()
					if allow {
						go cb()
					}
				}
				return 1
			case wmClose:
				_, _, _ = procDestroyWindow.Call(hwnd)
				return 0
			case wmDestroy:
				_, _, _ = procPostQuitMessage.Call(0)
				return 0
			}
			r, _, _ := procDefWindowProcW.Call(hwnd, uintptr(msg), wParam, lParam)
			return r
		})
	})
	return powerWndProcPtr
}

// StartPowerWakeWatcher starts a lightweight message-only Win32 window listening for
// WM_POWERBROADCAST system resume events and invokes onWake when the OS wakes from sleep.
func StartPowerWakeWatcher(ctx context.Context, onWake func()) {
	if ctx == nil || onWake == nil {
		return
	}
	powerWakeMu.Lock()
	powerWakeCallback = onWake
	powerWakeMu.Unlock()

	hwndCh := make(chan uintptr, 1)
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()

		hInst, _, _ := procGetModuleHand.Call(0)
		className, err := syscall.UTF16PtrFromString("CCMonitorPowerWakeWatcher")
		if err != nil {
			hwndCh <- 0
			return
		}
		wcx := wndClassExW{
			CbSize:        uint32(unsafe.Sizeof(wndClassExW{})),
			LpfnWndProc:   getPowerWndProc(),
			HInstance:     hInst,
			LpszClassName: className,
		}
		_, _, _ = procRegisterClassExW.Call(uintptr(unsafe.Pointer(&wcx)))

		hwnd, _, _ := procCreateWindowExW.Call(
			0,
			uintptr(unsafe.Pointer(className)),
			0,
			0,
			0, 0, 0, 0,
			hwndMessage,
			0,
			hInst,
			0,
		)
		hwndCh <- hwnd
		if hwnd == 0 {
			return
		}

		var m winMsg
		for {
			r, _, _ := procGetMessageW.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
			if int32(r) <= 0 {
				break
			}
			_, _, _ = procTranslateMessage.Call(uintptr(unsafe.Pointer(&m)))
			_, _, _ = procDispatchMessageW.Call(uintptr(unsafe.Pointer(&m)))
		}
	}()

	go func() {
		hwnd := <-hwndCh
		if hwnd == 0 {
			return
		}
		<-ctx.Done()
		_, _, _ = procPostMessageW.Call(hwnd, wmClose, 0, 0)
	}()
}
