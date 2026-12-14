//go:build windows

package windows

import (
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	themeBodyColor    = 0xEFF7F3
	themeHeaderColor  = 0x3B491C
	themeAccentColor  = 0x77F4D2
	themeTrackColor   = 0x5F6B52
	themeTextColor    = 0x2F3826
	themeMutedColor   = 0x6B7765
	themeSurfaceColor = 0xFFFFFF
	themeBorderColor  = 0xD2DBD0
	themePrimaryColor = 0x527027
	themePressedColor = 0x44591F
	themeErrorColor   = 0x3A3F9F
	themeSuccessColor = 0x4E7626
	themeTitleID      = 0x7ff0
	themeSubtitleID   = 0x7ff1
	themeOwnerDraw    = 0x000b

	wmEraseBkgnd      = 0x0014
	wmPaint           = 0x000f
	wmDrawItem        = 0x002b
	wmCtlColorEdit    = 0x0133
	wmCtlColorListbox = 0x0134
	wmCtlColorButton  = 0x0135
	wmCtlColorStatic  = 0x0138

	todSelected = 0x0001
	todDisabled = 0x0004
	todFocused  = 0x0010
	todHotlight = 0x0040

	dtCenter  = 0x00000001
	dtVCenter = 0x00000004
	dtSingle  = 0x00000020
)

var (
	themeUser32 = windows.NewLazySystemDLL("user32.dll")
	themeGDI32  = windows.NewLazySystemDLL("gdi32.dll")
	themeKernel = windows.NewLazySystemDLL("kernel32.dll")

	themeGetClientRect = themeUser32.NewProc("GetClientRect")
	themeGetDlgCtrlID  = themeUser32.NewProc("GetDlgCtrlID")
	themeFillRect      = themeUser32.NewProc("FillRect")
	themeBeginPaint    = themeUser32.NewProc("BeginPaint")
	themeEndPaint      = themeUser32.NewProc("EndPaint")
	themeSetTextColor  = themeGDI32.NewProc("SetTextColor")
	themeSetBkMode     = themeGDI32.NewProc("SetBkMode")
	themeCreateBrush   = themeGDI32.NewProc("CreateSolidBrush")
	themeCreatePen     = themeGDI32.NewProc("CreatePen")
	themeRoundRect     = themeGDI32.NewProc("RoundRect")
	themeSelectObject  = themeGDI32.NewProc("SelectObject")
	themeDrawText      = themeUser32.NewProc("DrawTextW")
	themeCopyMemory    = themeKernel.NewProc("RtlMoveMemory")
	themeBrushOnce     sync.Once
	themeBrushes       map[uint32]uintptr
)

type themeDrawItem struct {
	controlType uint32
	controlID   uint32
	itemID      uint32
	itemAction  uint32
	itemState   uint32
	window      uintptr
	dc          uintptr
	rect        setupRect
	itemData    uintptr
}

type themePaintStruct struct {
	dc        uintptr
	erase     int32
	paint     setupRect
	restore   int32
	incUpdate int32
	reserved  [32]byte
}

func themeBrush(color uint32) uintptr {
	themeBrushOnce.Do(func() {
		themeBrushes = map[uint32]uintptr{
			themeBodyColor:    themeCreateBrushValue(themeBodyColor),
			themeHeaderColor:  themeCreateBrushValue(themeHeaderColor),
			themeAccentColor:  themeCreateBrushValue(themeAccentColor),
			themeTrackColor:   themeCreateBrushValue(themeTrackColor),
			themeSurfaceColor: themeCreateBrushValue(themeSurfaceColor),
			themeBorderColor:  themeCreateBrushValue(themeBorderColor),
			themePrimaryColor: themeCreateBrushValue(themePrimaryColor),
			themePressedColor: themeCreateBrushValue(themePressedColor),
		}
	})
	return themeBrushes[color]
}

func themeCreateBrushValue(color uint32) uintptr {
	brush, _, _ := themeCreateBrush.Call(uintptr(color))
	return brush
}

func paintThemeBackground(hwnd, dc uintptr, headerHeight, step, stepCount int32) uintptr {
	var client setupRect
	if ret, _, _ := themeGetClientRect.Call(hwnd, uintptr(unsafe.Pointer(&client))); ret == 0 {
		return 0
	}
	body := setupRect{right: client.right, bottom: client.bottom}
	themeFillRect.Call(dc, uintptr(unsafe.Pointer(&body)), themeBrush(themeBodyColor))
	if headerHeight <= 0 {
		return 1
	}
	header := setupRect{right: client.right, bottom: headerHeight}
	themeFillRect.Call(dc, uintptr(unsafe.Pointer(&header)), themeBrush(themeHeaderColor))
	stripe := setupRect{right: client.right, bottom: 5}
	themeFillRect.Call(dc, uintptr(unsafe.Pointer(&stripe)), themeBrush(themeAccentColor))
	if stepCount > 0 {
		left, right := int32(26), client.right-26
		gap := int32(7)
		segmentWidth := (right - left - gap*(stepCount-1)) / stepCount
		for index := int32(0); index < stepCount; index++ {
			segment := setupRect{
				left: left + index*(segmentWidth+gap), top: headerHeight - 10,
				right: left + index*(segmentWidth+gap) + segmentWidth, bottom: headerHeight - 5,
			}
			color := uint32(themeTrackColor)
			if index <= step {
				color = themeAccentColor
			}
			themeFillRect.Call(dc, uintptr(unsafe.Pointer(&segment)), themeBrush(color))
		}
	}
	return 1
}

func paintThemeWindow(hwnd uintptr, headerHeight, step, stepCount int32) uintptr {
	var paint themePaintStruct
	dc, _, _ := themeBeginPaint.Call(hwnd, uintptr(unsafe.Pointer(&paint)))
	if dc == 0 {
		return 0
	}
	paintThemeBackground(hwnd, dc, headerHeight, step, stepCount)
	themeEndPaint.Call(hwnd, uintptr(unsafe.Pointer(&paint)))
	return 0
}

func themeWindowMessage(hwnd uintptr, message uint32, wparam, lparam uintptr, headerHeight, step, stepCount int32) (uintptr, bool) {
	switch message {
	case wmPaint:
		return paintThemeWindow(hwnd, headerHeight, step, stepCount), true
	case wmEraseBkgnd:
		return 1, true
	case wmCtlColorStatic, wmCtlColorEdit, wmCtlColorListbox, wmCtlColorButton:
		id, _, _ := themeGetDlgCtrlID.Call(lparam)
		textColor, background := uint32(themeTextColor), uint32(themeBodyColor)
		switch uint32(id) {
		case themeTitleID, SetupIDHeading:
			textColor, background = themeSurfaceColor, themeHeaderColor
		case themeSubtitleID, SetupIDDescription, SetupIDConfigPath:
			textColor, background = 0xDAE4D5, themeHeaderColor
		case SetupIDStep:
			textColor, background = themeAccentColor, themeHeaderColor
		case SetupIDError:
			textColor = themeErrorColor
		case SetupIDTestStatus:
			textColor = themeSuccessColor
		}
		if message == wmCtlColorEdit || message == wmCtlColorListbox {
			background = themeSurfaceColor
		}
		themeSetTextColor.Call(wparam, uintptr(textColor))
		themeSetBkMode.Call(wparam, 1)
		return themeBrush(background), true
	case wmDrawItem:
		if lparam == 0 {
			return 0, false
		}
		var item themeDrawItem
		themeCopyMemory.Call(uintptr(unsafe.Pointer(&item)), lparam, uintptr(unsafe.Sizeof(item)))
		if drawThemeButton(item) {
			return 1, true
		}
	}
	return 0, false
}

func drawThemeButton(item themeDrawItem) bool {
	if item.window == 0 || item.dc == 0 {
		return false
	}
	textPtr, err := windows.UTF16PtrFromString(getText(item.window))
	if err != nil {
		return false
	}
	background, foreground, border := uint32(themeSurfaceColor), uint32(themeTextColor), uint32(themeBorderColor)
	if item.controlID == uint32(idOK) || item.itemState&todHotlight != 0 {
		background, foreground, border = themePrimaryColor, themeSurfaceColor, themePrimaryColor
	}
	if item.itemState&todSelected != 0 {
		background, border = themePressedColor, themePressedColor
	}
	if item.itemState&todDisabled != 0 {
		background, foreground, border = themeBodyColor, themeMutedColor, themeBorderColor
	}
	brush, _, _ := themeCreateBrush.Call(uintptr(background))
	pen, _, _ := themeCreatePen.Call(0, 1, uintptr(border))
	oldBrush, _, _ := themeSelectObject.Call(item.dc, brush)
	oldPen, _, _ := themeSelectObject.Call(item.dc, pen)
	themeRoundRect.Call(item.dc, uintptr(item.rect.left), uintptr(item.rect.top), uintptr(item.rect.right), uintptr(item.rect.bottom), 8, 8)
	themeSelectObject.Call(item.dc, oldBrush)
	themeSelectObject.Call(item.dc, oldPen)
	setupDeleteObject.Call(brush)
	setupDeleteObject.Call(pen)
	font, _, _ := setupSendMessage.Call(item.window, 0x0031, 0, 0)
	oldFont, _, _ := themeSelectObject.Call(item.dc, font)
	themeSetTextColor.Call(item.dc, uintptr(foreground))
	themeSetBkMode.Call(item.dc, 1)
	textRect := item.rect
	themeDrawText.Call(item.dc, uintptr(unsafe.Pointer(textPtr)), ^uintptr(0), uintptr(unsafe.Pointer(&textRect)), dtCenter|dtVCenter|dtSingle)
	themeSelectObject.Call(item.dc, oldFont)
	if item.itemState&todFocused != 0 {
		focusPen, _, _ := themeCreatePen.Call(0, 1, uintptr(themeAccentColor))
		oldPen, _, _ = themeSelectObject.Call(item.dc, focusPen)
		oldBrush, _, _ = themeSelectObject.Call(item.dc, 5)
		focusRect := item.rect
		focusRect.left += 3
		focusRect.top += 3
		focusRect.right -= 3
		focusRect.bottom -= 3
		themeRoundRect.Call(item.dc, uintptr(focusRect.left), uintptr(focusRect.top), uintptr(focusRect.right), uintptr(focusRect.bottom), 6, 6)
		themeSelectObject.Call(item.dc, oldBrush)
		themeSelectObject.Call(item.dc, oldPen)
		setupDeleteObject.Call(focusPen)
	}
	return true
}
