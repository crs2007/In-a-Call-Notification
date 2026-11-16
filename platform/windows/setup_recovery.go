//go:build windows

package windows

import (
	"fmt"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

type SetupRecoveryAction int

const (
	SetupRecoveryCancel SetupRecoveryAction = iota
	SetupRecoveryRetry
	SetupRecoveryOpen
	SetupRecoveryReset
	SetupRecoveryBackup
)

const SetupRecoveryWindowClass = "CallMQTTSetupRecovery"

const (
	recoveryIDRetry      = idOK
	recoveryIDCancel     = idCancel
	recoveryIDOpen       = 201
	recoveryIDReset      = 202
	recoveryIDBackup     = 203
	recoveryIDPath       = 204
	recoveryIDProblem    = 205
	recoveryConfirmation = "Original configuration will be archived only after you finish setup. Continue?"
)

var (
	recoveryRegistry     sync.Map
	recoveryClassOnce    sync.Once
	recoveryClassError   error
	recoveryCallback     = syscall.NewCallback(recoveryWndProc)
	recoveryShellExecute = windows.NewLazySystemDLL("shell32.dll").NewProc("ShellExecuteW")
)

type recoveryDialog struct {
	setupDialog
	title, path, problem string
	canReset, canBackup  bool
	confirming           bool
	action               SetupRecoveryAction
}

func ShowSetupRecovery(title, path, problem string, canReset, canBackup bool, icon ...[]byte) (SetupRecoveryAction, error) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	dialog := &recoveryDialog{
		setupDialog: setupDialog{scale: 1, controls: make(map[int]uintptr)},
		title:       title, path: path, problem: problem, canReset: canReset, canBackup: canBackup,
	}
	if dialog.title == "" {
		dialog.title = "CallMQTT Configuration Recovery"
	}
	if len(icon) > 0 {
		dialog.opts.Icon = icon[0]
	}
	if err := dialog.showRecovery(); err != nil {
		return SetupRecoveryCancel, err
	}
	return dialog.action, nil
}

func registerRecoveryClass() error {
	recoveryClassOnce.Do(func() {
		name, _ := windows.UTF16PtrFromString(SetupRecoveryWindowClass)
		instance, _, _ := procGetModuleHandleW.Call(0)
		cursor, _, _ := setupLoadCursor.Call(0, 32512)
		class := wndClassExW{
			cbSize: uint32(unsafe.Sizeof(wndClassExW{})), lpfnWndProc: recoveryCallback,
			hInstance: instance, hCursor: cursor, lpszClassName: name,
		}
		if ret, _, err := procRegisterClassExW.Call(uintptr(unsafe.Pointer(&class))); ret == 0 && err != windows.ERROR_CLASS_ALREADY_EXISTS {
			recoveryClassError = fmt.Errorf("register recovery class: %w", err)
		}
	})
	return recoveryClassError
}

func (dialog *recoveryDialog) showRecovery() error {
	if err := registerRecoveryClass(); err != nil {
		return err
	}
	title, err := windows.UTF16PtrFromString(dialog.title)
	if err != nil {
		return fmt.Errorf("encode recovery title: %w", err)
	}
	class, _ := windows.UTF16PtrFromString(SetupRecoveryWindowClass)
	dialog.instance, _, _ = procGetModuleHandleW.Call(0)
	if setupDPI.Find() == nil {
		if dpi, _, _ := setupDPI.Call(); dpi != 0 {
			dialog.scale = float64(dpi) / 96
		}
	}
	work := setupRect{right: 1024, bottom: 768}
	setupSystemParameters.Call(0x0030, 0, uintptr(unsafe.Pointer(&work)), 0)
	for _, available := range []float64{float64(work.right-work.left-40) / 720, float64(work.bottom-work.top-80) / 460} {
		if available > 0 && available < dialog.scale {
			dialog.scale = available
		}
	}
	style := uintptr(wsCaption | wsSysMenu)
	rect := setupRect{right: dialog.px(720), bottom: dialog.px(460)}
	if ret, _, err := setupAdjustRect.Call(uintptr(unsafe.Pointer(&rect)), style, 0, 0); ret == 0 {
		return fmt.Errorf("size recovery window: %w", err)
	}
	width, height := rect.right-rect.left, rect.bottom-rect.top
	x, y := work.left+(work.right-work.left-width)/2, work.top+(work.bottom-work.top-height)/2
	hwnd, _, err := procCreateWindowExW.Call(0x00010000, uintptr(unsafe.Pointer(class)), uintptr(unsafe.Pointer(title)), style,
		uintptr(x), uintptr(y), uintptr(width), uintptr(height), 0, 0, dialog.instance, 0)
	if hwnd == 0 {
		return fmt.Errorf("create recovery window: %w", err)
	}
	dialog.hwnd = hwnd
	dialog.threadID = windows.GetCurrentThreadId()
	recoveryRegistry.Store(hwnd, dialog)
	defer func() {
		if !dialog.closed {
			dialog.closeRecovery()
		}
		recoveryRegistry.Delete(hwnd)
		if dialog.font != 0 {
			setupDeleteObject.Call(dialog.font)
		}
		if dialog.headingFont != 0 {
			setupDeleteObject.Call(dialog.headingFont)
		}
		dialog.releaseIcons()
	}()
	if err := dialog.attachIcons(dialog.opts.Icon); err != nil {
		return err
	}
	face, _ := windows.UTF16PtrFromString("Segoe UI")
	fontHeight := -dialog.px(16)
	dialog.font, _, err = setupCreateFont.Call(uintptr(fontHeight), 0, 0, 0, 400, 0, 0, 0, 1, 0, 0, 0, 0, uintptr(unsafe.Pointer(face)))
	if dialog.font == 0 {
		return fmt.Errorf("create recovery font: %w", err)
	}
	headingHeight := -dialog.px(22)
	dialog.headingFont, _, err = setupCreateFont.Call(uintptr(headingHeight), 0, 0, 0, 600, 0, 0, 0, 1, 0, 0, 0, 0, uintptr(unsafe.Pointer(face)))
	if dialog.headingFont == 0 {
		return fmt.Errorf("create recovery heading font: %w", err)
	}
	heading := dialog.control("STATIC", "Configuration needs attention", themeTitleID, 26, 22, 668, 32, 0)
	setupSendMessage.Call(heading, setupSendFont, dialog.headingFont, 1)
	dialog.control("STATIC", "Review the details below, then choose how to continue.", themeSubtitleID, 26, 61, 668, 24, 0)
	dialog.label("CONFIGURATION FILE", 26, 105, 400)
	dialog.control("EDIT", recoveryMultiline(dialog.path), recoveryIDPath, 26, 130, 668, 52, wsTabStop|wsBorder|0x00200000|0x0844)
	dialog.label("PROBLEM", 26, 197, 400)
	dialog.control("EDIT", recoveryMultiline(dialog.problem), recoveryIDProblem, 26, 222, 668, 124, wsTabStop|wsBorder|0x00200000|0x0844)
	dialog.button("Open config", recoveryIDOpen, 26, 372, 136)
	dialog.button("Retry", recoveryIDRetry, 174, 372, 100)
	dialog.button("Restore backup", recoveryIDBackup, 286, 372, 150)
	dialog.button("Reset and set up", recoveryIDReset, 26, 418, 180)
	dialog.button("Cancel", recoveryIDCancel, 604, 418, 90)
	dialog.enable(recoveryIDReset, dialog.canReset)
	dialog.enable(recoveryIDBackup, dialog.canBackup)
	if dialog.nativeError != nil {
		return dialog.nativeError
	}
	procShowWindow.Call(hwnd, 5)
	procSetForegroundWindow.Call(hwnd)
	procSetFocus.Call(dialog.controls[recoveryIDRetry])
	var message msgT
	for !dialog.closed {
		dialog.gettingMessage = true
		ret, _, err := procGetMessageW.Call(uintptr(unsafe.Pointer(&message)), 0, 0, 0)
		dialog.gettingMessage = false
		if int32(ret) == -1 {
			return fmt.Errorf("get recovery message: %w", err)
		}
		if ret == 0 {
			procPostQuitMessage.Call(message.wParam)
			break
		}
		if dialog.closed {
			break
		}
		if handled, _, _ := procIsDialogMessageW.Call(hwnd, uintptr(unsafe.Pointer(&message))); handled == 0 {
			procTranslateMessage.Call(uintptr(unsafe.Pointer(&message)))
			procDispatchMessageW.Call(uintptr(unsafe.Pointer(&message)))
		}
	}
	return dialog.nativeError
}

func recoveryMultiline(text string) string {
	return strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\n", "\r\n")
}

func (dialog *recoveryDialog) closeRecovery() {
	if dialog.closed || dialog.confirming {
		return
	}
	if ret, _, err := procDestroyWindow.Call(dialog.hwnd); ret == 0 {
		dialog.nativeError = fmt.Errorf("destroy recovery window: %w", err)
		dialog.closed = true
	}
}

func (dialog *recoveryDialog) recoveryCommand(id int) {
	if dialog.closed || dialog.confirming {
		return
	}
	var action SetupRecoveryAction
	switch id {
	case recoveryIDCancel:
		action = SetupRecoveryCancel
	case recoveryIDRetry:
		action = SetupRecoveryRetry
	case recoveryIDOpen:
		action = SetupRecoveryOpen
	case recoveryIDReset:
		if !dialog.canReset {
			return
		}
		action = SetupRecoveryReset
	case recoveryIDBackup:
		if !dialog.canBackup {
			return
		}
		action = SetupRecoveryBackup
	default:
		return
	}
	if action == SetupRecoveryReset || action == SetupRecoveryBackup {
		text, _ := windows.UTF16PtrFromString(recoveryConfirmation)
		title, _ := windows.UTF16PtrFromString(dialog.title)
		dialog.confirming = true
		ret, _, err := procMessageBoxW.Call(dialog.hwnd, uintptr(unsafe.Pointer(text)), uintptr(unsafe.Pointer(title)), 0x00000104|mbIconWarning)
		dialog.confirming = false
		if ret == 0 {
			dialog.nativeError = fmt.Errorf("confirm recovery action: %w", err)
			dialog.closeRecovery()
			return
		}
		if ret != 6 || dialog.closed {
			return
		}
	}
	dialog.action = action
	dialog.closeRecovery()
}

func recoveryWndProc(hwnd uintptr, message uint32, wparam, lparam uintptr) uintptr {
	if value, ok := recoveryRegistry.Load(hwnd); ok {
		dialog := value.(*recoveryDialog)
		if result, handled := themeWindowMessage(hwnd, message, wparam, lparam, 96, 0, 0); handled {
			return result
		}
		switch message {
		case wmCommand:
			if wparam>>16 == 0 {
				dialog.recoveryCommand(int(wparam & 0xffff))
			}
			return 0
		case 0x0400:
			return 0x534b0000 | recoveryIDRetry
		case wmClose:
			dialog.closeRecovery()
			return 0
		case wmDestroy:
			dialog.closed = true
			if dialog.gettingMessage {
				setupPostThreadMessage.Call(uintptr(dialog.threadID), 0, 0, 0)
			}
			return 0
		}
	}
	ret, _, _ := procDefWindowProcW.Call(hwnd, uintptr(message), wparam, lparam)
	return ret
}

func OpenSetupConfig(path string) error {
	if path == "" {
		return fmt.Errorf("open setup config: %w", windows.ERROR_INVALID_PARAMETER)
	}
	file, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return fmt.Errorf("encode setup config path: %w", err)
	}
	verb, _ := windows.UTF16PtrFromString("open")
	ret, _, _ := recoveryShellExecute.Call(0, uintptr(unsafe.Pointer(verb)), uintptr(unsafe.Pointer(file)), 0, 0, 1)
	if ret > 32 {
		return nil
	}
	return recoveryShellError(ret)
}

func recoveryShellError(code uintptr) error {
	var err error
	switch code {
	case 0, 8:
		err = windows.ERROR_NOT_ENOUGH_MEMORY
	case 2:
		err = windows.ERROR_FILE_NOT_FOUND
	case 3:
		err = windows.ERROR_PATH_NOT_FOUND
	case 5:
		err = windows.ERROR_ACCESS_DENIED
	case 11:
		err = windows.ERROR_BAD_FORMAT
	case 26:
		err = windows.ERROR_SHARING_VIOLATION
	case 27, 31:
		err = windows.ERROR_NO_ASSOCIATION
	case 28:
		err = windows.ERROR_TIMEOUT
	case 29:
		err = windows.ERROR_DDE_FAIL
	case 30:
		err = windows.ERROR_BUSY
	case 32:
		err = windows.ERROR_DLL_NOT_FOUND
	default:
		err = syscall.Errno(code)
	}
	return fmt.Errorf("open setup config (ShellExecuteW code %d): %w", code, err)
}
