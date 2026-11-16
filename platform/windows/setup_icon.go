//go:build windows

package windows

import (
	"fmt"
	"runtime"
	"unsafe"
)

var (
	setupCreateIcon  = user32.NewProc("CreateIconFromResourceEx")
	setupDestroyIcon = user32.NewProc("DestroyIcon")
)

func (dialog *setupDialog) attachIcons(data []byte) error {
	if len(data) == 0 {
		return nil
	}
	for _, target := range []struct {
		handle        *uintptr
		width, height uintptr
		kind          uintptr
	}{
		{&dialog.smallIcon, 49, 50, 0},
		{&dialog.largeIcon, 11, 12, 1},
	} {
		width, _, _ := procGetSystemMetrics.Call(target.width)
		height, _, _ := procGetSystemMetrics.Call(target.height)
		icon, _, err := setupCreateIcon.Call(uintptr(unsafe.Pointer(&data[0])), uintptr(len(data)), 1, 0x00030000, width, height, 0)
		runtime.KeepAlive(data)
		if icon == 0 {
			dialog.releaseIcons()
			return fmt.Errorf("create setup window icon: %w", err)
		}
		*target.handle = icon
		setupSendMessage.Call(dialog.hwnd, 0x0080, target.kind, icon)
	}
	return nil
}

func (dialog *setupDialog) releaseIcons() {
	for _, handle := range []*uintptr{&dialog.smallIcon, &dialog.largeIcon} {
		if *handle != 0 {
			setupDestroyIcon.Call(*handle)
			*handle = 0
		}
	}
}
