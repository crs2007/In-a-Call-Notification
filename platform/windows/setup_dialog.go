//go:build windows

package windows

import (
	"context"
	"fmt"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
)

type SetupNetwork struct {
	Label    string
	Selected bool
}

type SetupManualNetwork struct {
	Name string
	CIDR string
}

type SetupFields struct {
	Broker               BrokerFields
	TLS                  bool
	CAFile               string
	CertFile             string
	KeyFile              string
	PasswordReference    string
	UsePasswordReference bool
	SelectedNetworks     []int
	ManualNetworks       []SetupManualNetwork
	Teams                bool
	Zoom                 bool
	Slack                bool
	Meet                 bool
	Discovery            bool
	StartAtLogin         bool
}

type SetupOptions struct {
	Title           string
	ConfigPath      string
	Icon            []byte
	Initial         SetupFields
	Networks        []SetupNetwork
	Validate        func(step int, fields SetupFields) error
	Review          func(fields SetupFields) (string, error)
	Save            func(fields SetupFields) error
	TestConnection  func(context.Context, SetupFields) error
	RefreshNetworks func() ([]SetupNetwork, error)
}

const SetupWindowClass = "CallMQTTSetupWizard"

const (
	SetupIDNext                 = idOK
	SetupIDCancel               = idCancel
	SetupIDBack                 = 3
	SetupIDHost                 = idHost
	SetupIDPort                 = idPort
	SetupIDUsername             = idUser
	SetupIDPassword             = idPass
	SetupIDPasswordReference    = 105
	SetupIDUsePasswordReference = 106
	SetupIDRevealPassword       = 107
	SetupIDTLS                  = 108
	SetupIDCAFile               = 109
	SetupIDCertFile             = 110
	SetupIDKeyFile              = 111
	SetupIDBrowseCA             = 112
	SetupIDBrowseCert           = 113
	SetupIDBrowseKey            = 114
	SetupIDNetworks             = 120
	SetupIDManualName           = 121
	SetupIDManualCIDR           = 122
	SetupIDAddNetwork           = 123
	SetupIDManualNetworks       = 124
	SetupIDRemoveNetwork        = 125
	SetupIDRefreshNetworks      = 126
	SetupIDTeams                = 130
	SetupIDZoom                 = 131
	SetupIDSlack                = 132
	SetupIDDiscovery            = 133
	SetupIDStartAtLogin         = 134
	SetupIDMeet                 = 135
	SetupIDReview               = 140
	SetupIDTestConnection       = 141
	SetupIDSkipTest             = 142
	SetupIDTestStatus           = 143
	SetupIDError                = 150
	SetupIDHeading              = 151
	SetupIDStep                 = 152
	SetupIDDescription          = 153
	SetupIDConfigPath           = 154
	setupTestMessage            = 0x8000 + 71
	setupSendFont               = 0x0030
	setupButtonCheck            = 0x00f0
	setupButtonSetCheck         = 0x00f1
	setupListAdd                = 0x0180
	setupListGetSelection       = 0x0187
	setupListSetSelection       = 0x0185
)

var (
	setupSendMessage        = user32.NewProc("SendMessageW")
	setupPostMessage        = user32.NewProc("PostMessageW")
	setupPostThreadMessage  = user32.NewProc("PostThreadMessageW")
	setupEnableWindow       = user32.NewProc("EnableWindow")
	setupAdjustRect         = user32.NewProc("AdjustWindowRectEx")
	setupDPI                = user32.NewProc("GetDpiForSystem")
	setupSystemParameters   = user32.NewProc("SystemParametersInfoW")
	setupLoadCursor         = user32.NewProc("LoadCursorW")
	setupCreateFont         = windows.NewLazySystemDLL("gdi32.dll").NewProc("CreateFontW")
	setupDeleteObject       = windows.NewLazySystemDLL("gdi32.dll").NewProc("DeleteObject")
	setupOpenFile           = windows.NewLazySystemDLL("comdlg32.dll").NewProc("GetOpenFileNameW")
	setupFileError          = windows.NewLazySystemDLL("comdlg32.dll").NewProc("CommDlgExtendedError")
	setupInitCommonControls = windows.NewLazySystemDLL("comctl32.dll").NewProc("InitCommonControlsEx")
	setupRegistry           sync.Map
	setupClassOnce          sync.Once
	setupClassError         error
	setupCallback           = syscall.NewCallback(setupWndProc)
	setupGeneration         atomic.Uint32
)

type setupRect struct{ left, top, right, bottom int32 }

type setupProbeResult struct {
	generation uint32
	err        error
}

type setupDialog struct {
	opts                             SetupOptions
	fields                           SetupFields
	hwnd, instance, font             uintptr
	headingFont                      uintptr
	smallIcon, largeIcon             uintptr
	controls                         map[int]uintptr
	children                         []uintptr
	scale                            float64
	step                             int
	portText                         string
	manualName, manualCIDR           string
	closed, saved, saving, rendering bool
	gettingMessage                   bool
	threadID                         uint32
	nativeError                      error
	probeCancel                      context.CancelFunc
	probeGeneration                  uint32
	probeResults                     chan setupProbeResult
	probeOK, skipTest                bool
}

func cloneSetupFields(fields SetupFields) SetupFields {
	fields.SelectedNetworks = append([]int(nil), fields.SelectedNetworks...)
	fields.ManualNetworks = append([]SetupManualNetwork(nil), fields.ManualNetworks...)
	return fields
}

func ShowSetupDialog(opts SetupOptions) (bool, error) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	dialog := &setupDialog{
		opts: opts, fields: cloneSetupFields(opts.Initial), scale: 1,
		portText:     strconv.Itoa(opts.Initial.Broker.Port),
		probeResults: make(chan setupProbeResult, 1),
	}
	dialog.opts.Networks = append([]SetupNetwork(nil), opts.Networks...)
	selected := make(map[int]bool)
	for _, index := range dialog.fields.SelectedNetworks {
		selected[index] = true
	}
	for index, network := range opts.Networks {
		if network.Selected {
			selected[index] = true
		}
	}
	dialog.fields.SelectedNetworks = nil
	for index := range opts.Networks {
		if selected[index] {
			dialog.fields.SelectedNetworks = append(dialog.fields.SelectedNetworks, index)
		}
	}
	if err := dialog.show(); err != nil {
		return false, err
	}
	return dialog.saved, dialog.nativeError
}

func registerSetupClass() error {
	setupClassOnce.Do(func() {
		controls := struct{ size, classes uint32 }{8, 1}
		if ret, _, err := setupInitCommonControls.Call(uintptr(unsafe.Pointer(&controls))); ret == 0 {
			setupClassError = fmt.Errorf("initialize setup list controls: %w", err)
			return
		}
		name, _ := windows.UTF16PtrFromString(SetupWindowClass)
		instance, _, _ := procGetModuleHandleW.Call(0)
		cursor, _, _ := setupLoadCursor.Call(0, 32512)
		class := wndClassExW{
			cbSize: uint32(unsafe.Sizeof(wndClassExW{})), lpfnWndProc: setupCallback,
			hInstance: instance, hCursor: cursor, lpszClassName: name,
		}
		ret, _, err := procRegisterClassExW.Call(uintptr(unsafe.Pointer(&class)))
		if ret == 0 && err != windows.ERROR_CLASS_ALREADY_EXISTS {
			setupClassError = fmt.Errorf("register setup class: %w", err)
		}
	})
	return setupClassError
}

func (dialog *setupDialog) show() error {
	if err := registerSetupClass(); err != nil {
		return err
	}
	title := dialog.opts.Title
	if title == "" {
		title = "CallMQTT Setup"
	}
	titlePtr, err := windows.UTF16PtrFromString(title)
	if err != nil {
		return fmt.Errorf("encode setup title: %w", err)
	}
	classPtr, _ := windows.UTF16PtrFromString(SetupWindowClass)
	dialog.instance, _, _ = procGetModuleHandleW.Call(0)
	if setupDPI.Find() == nil {
		dpi, _, _ := setupDPI.Call()
		if dpi != 0 {
			dialog.scale = float64(dpi) / 96
		}
	}
	work := setupRect{right: 1024, bottom: 768}
	setupSystemParameters.Call(0x0030, 0, uintptr(unsafe.Pointer(&work)), 0)
	available := float64(work.right-work.left-40) / 760
	if available < dialog.scale {
		dialog.scale = available
	}
	available = float64(work.bottom-work.top-80) / 620
	if available < dialog.scale {
		dialog.scale = available
	}
	style := uintptr(wsCaption | wsSysMenu)
	rect := setupRect{right: dialog.px(760), bottom: dialog.px(620)}
	if ret, _, err := setupAdjustRect.Call(uintptr(unsafe.Pointer(&rect)), style, 0, 0); ret == 0 {
		return fmt.Errorf("size setup window: %w", err)
	}
	width, height := rect.right-rect.left, rect.bottom-rect.top
	x, y := work.left+(work.right-work.left-width)/2, work.top+(work.bottom-work.top-height)/2
	hwnd, _, err := procCreateWindowExW.Call(0x00010000, uintptr(unsafe.Pointer(classPtr)), uintptr(unsafe.Pointer(titlePtr)), style,
		uintptr(x), uintptr(y), uintptr(width), uintptr(height), 0, 0, dialog.instance, 0)
	if hwnd == 0 {
		return fmt.Errorf("create setup window: %w", err)
	}
	dialog.hwnd = hwnd
	dialog.threadID = windows.GetCurrentThreadId()
	setupRegistry.Store(hwnd, dialog)
	defer func() {
		dialog.cancelProbe()
		if !dialog.closed {
			procDestroyWindow.Call(hwnd)
		}
		setupRegistry.Delete(hwnd)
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
		return fmt.Errorf("create setup font: %w", err)
	}
	headingHeight := -dialog.px(22)
	dialog.headingFont, _, err = setupCreateFont.Call(uintptr(headingHeight), 0, 0, 0, 600, 0, 0, 0, 1, 0, 0, 0, 0, uintptr(unsafe.Pointer(face)))
	if dialog.headingFont == 0 {
		return fmt.Errorf("create setup heading font: %w", err)
	}
	dialog.render()
	if dialog.nativeError != nil {
		return dialog.nativeError
	}
	procShowWindow.Call(hwnd, 5)
	procSetForegroundWindow.Call(hwnd)
	var message msgT
	for !dialog.closed {
		dialog.gettingMessage = true
		ret, _, err := procGetMessageW.Call(uintptr(unsafe.Pointer(&message)), 0, 0, 0)
		dialog.gettingMessage = false
		if int32(ret) == -1 {
			return fmt.Errorf("get setup message: %w", err)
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

func (dialog *setupDialog) px(value int32) int32 { return int32(float64(value)*dialog.scale + 0.5) }

func (dialog *setupDialog) control(class, text string, id int, x, y, width, height int32, style uintptr) uintptr {
	classPtr, _ := windows.UTF16PtrFromString(class)
	textPtr, err := windows.UTF16PtrFromString(text)
	if err != nil {
		dialog.nativeError = fmt.Errorf("encode setup control: %w", err)
		return 0
	}
	hwnd, _, err := procCreateWindowExW.Call(0, uintptr(unsafe.Pointer(classPtr)), uintptr(unsafe.Pointer(textPtr)), uintptr(wsChild|wsVisible)|style,
		uintptr(dialog.px(x)), uintptr(dialog.px(y)), uintptr(dialog.px(width)), uintptr(dialog.px(height)), dialog.hwnd, uintptr(id), dialog.instance, 0)
	if hwnd == 0 {
		dialog.nativeError = fmt.Errorf("create setup control %d: %w", id, err)
		return 0
	}
	dialog.children = append(dialog.children, hwnd)
	if id != 0 {
		dialog.controls[id] = hwnd
	}
	setupSendMessage.Call(hwnd, setupSendFont, dialog.font, 1)
	return hwnd
}

func (dialog *setupDialog) label(text string, x, y, width int32) {
	dialog.control("STATIC", text, 0, x, y, width, 23, 0)
}

func (dialog *setupDialog) pageHeading(step int, title, description string) {
	dialog.control("STATIC", fmt.Sprintf("STEP %d OF 4", step+1), SetupIDStep, 26, 16, 180, 18, 0)
	heading := dialog.control("STATIC", title, SetupIDHeading, 26, 38, 708, 32, 0)
	setupSendMessage.Call(heading, setupSendFont, dialog.headingFont, 1)
	dialog.control("STATIC", description, SetupIDDescription, 26, 76, 708, 22, 0)
	dialog.control("STATIC", dialog.opts.ConfigPath, SetupIDConfigPath, 26, 103, 708, 22, 0x8000)
}

func (dialog *setupDialog) edit(text string, id int, x, y, width int32, style uintptr) {
	dialog.control("EDIT", text, id, x, y, width, 25, uintptr(wsTabStop|wsBorder|esAutoHScroll)|style)
}

func (dialog *setupDialog) button(text string, id int, x, y, width int32) {
	style := uintptr(wsTabStop | themeOwnerDraw)
	if id == idOK {
		style |= bsDefPushButton
	}
	dialog.control("BUTTON", text, id, x, y, width, 32, style)
}

func (dialog *setupDialog) check(text string, id int, x, y, width int32, checked bool) {
	dialog.control("BUTTON", text, id, x, y, width, 26, wsTabStop|3)
	if checked {
		setupSendMessage.Call(dialog.controls[id], setupButtonSetCheck, 1, 0)
	}
}

func (dialog *setupDialog) checked(id int) bool {
	value, _, _ := setupSendMessage.Call(dialog.controls[id], setupButtonCheck, 0, 0)
	return value == 1
}

func (dialog *setupDialog) enable(id int, enabled bool) {
	value := uintptr(0)
	if enabled {
		value = 1
	}
	setupEnableWindow.Call(dialog.controls[id], value)
}

func (dialog *setupDialog) render() {
	dialog.rendering = true
	defer func() { dialog.rendering = false }()
	for _, child := range dialog.children {
		procDestroyWindow.Call(child)
	}
	dialog.children = nil
	dialog.controls = make(map[int]uintptr)
	pages := []struct{ title, description string }{
		{"Connect to your broker", "Choose the MQTT endpoint and credentials used to publish your call status."},
		{"Approve your networks", "Allow publishing only while connected to networks you trust."},
		{"Choose what CallMQTT detects", "Select the meeting apps and integrations you want to monitor."},
		{"Review and finish", "Check your settings, test the broker, then save."},
	}
	dialog.pageHeading(dialog.step, pages[dialog.step].title, pages[dialog.step].description)
	switch dialog.step {
	case 0:
		dialog.renderBroker()
	case 1:
		dialog.renderNetworks()
	case 2:
		dialog.label("MEETING APPS", 26, 147, 400)
		dialog.check("Teams", SetupIDTeams, 26, 177, 400, dialog.fields.Teams)
		dialog.check("Zoom", SetupIDZoom, 26, 211, 400, dialog.fields.Zoom)
		dialog.check("Slack", SetupIDSlack, 26, 245, 400, dialog.fields.Slack)
		dialog.check("Google Meet (browser)", SetupIDMeet, 26, 279, 400, dialog.fields.Meet)
		dialog.label("INTEGRATIONS", 26, 328, 400)
		dialog.check("Home Assistant discovery", SetupIDDiscovery, 26, 358, 500, dialog.fields.Discovery)
		dialog.check("Start at login", SetupIDStartAtLogin, 26, 394, 400, dialog.fields.StartAtLogin)
	case 3:
		dialog.renderReview()
	}
	dialog.control("STATIC", "", SetupIDError, 26, 505, 708, 34, 0)
	dialog.control("STATIC", "", 0, 26, 546, 708, 2, 0x10)
	dialog.button("Back", SetupIDBack, 432, 566, 88)
	next := "Next"
	if dialog.step == 3 {
		next = "Finish"
	}
	dialog.button(next, idOK, 530, 566, 104)
	dialog.button("Cancel", idCancel, 646, 566, 90)
	dialog.enable(SetupIDBack, dialog.step > 0)
	dialog.updateFinish()
	if dialog.nativeError != nil {
		dialog.close()
		return
	}
	if dialog.step == 3 && dialog.opts.Review != nil {
		text, err := dialog.opts.Review(cloneSetupFields(dialog.fields))
		if err != nil {
			dialog.inline(err)
		} else {
			setText(dialog.controls[SetupIDReview], text)
		}
	}
	focus := []int{idHost, SetupIDNetworks, SetupIDTeams, SetupIDTestConnection}[dialog.step]
	if dialog.step == 3 && dialog.opts.TestConnection == nil {
		focus = SetupIDSkipTest
	}
	procSetFocus.Call(dialog.controls[focus])
}

func (dialog *setupDialog) renderBroker() {
	dialog.label("BROKER CONNECTION", 26, 146, 300)
	dialog.label("Host", 26, 174, 76)
	dialog.edit(dialog.fields.Broker.Host, idHost, 110, 170, 450, 0)
	dialog.label("Port", 578, 174, 38)
	dialog.edit(dialog.portText, idPort, 620, 170, 116, 0)
	dialog.label("Username", 26, 214, 76)
	dialog.edit(dialog.fields.Broker.Username, idUser, 110, 210, 626, 0)
	dialog.label("Password", 26, 254, 76)
	dialog.edit(dialog.fields.Broker.Password, idPass, 110, 250, 410, esPassword)
	dialog.edit(dialog.fields.PasswordReference, SetupIDPasswordReference, 110, 250, 410, 0)
	dialog.check("Use environment variable", SetupIDUsePasswordReference, 110, 284, 245, dialog.fields.UsePasswordReference)
	dialog.check("Reveal password", SetupIDRevealPassword, 372, 284, 220, false)
	dialog.check("Use TLS encryption", SetupIDTLS, 26, 322, 220, dialog.fields.TLS)
	dialog.label("TLS CERTIFICATES", 26, 352, 300)
	paths := []struct {
		label, value string
		edit, browse int
		y            int32
	}{
		{"CA file", dialog.fields.CAFile, SetupIDCAFile, SetupIDBrowseCA, 380},
		{"Certificate", dialog.fields.CertFile, SetupIDCertFile, SetupIDBrowseCert, 418},
		{"Key file", dialog.fields.KeyFile, SetupIDKeyFile, SetupIDBrowseKey, 456},
	}
	for _, path := range paths {
		dialog.label(path.label, 26, path.y+3, 76)
		dialog.edit(path.value, path.edit, 110, path.y, 500, 0)
		dialog.button("Browse...", path.browse, 620, path.y-2, 116)
	}
	dialog.passwordMode()
	dialog.tlsMode()
}

func (dialog *setupDialog) passwordMode() {
	reference := dialog.checked(SetupIDUsePasswordReference)
	literalShow, referenceShow := uintptr(5), uintptr(0)
	if reference {
		literalShow, referenceShow = 0, 5
	}
	procShowWindow.Call(dialog.controls[idPass], literalShow)
	procShowWindow.Call(dialog.controls[SetupIDPasswordReference], referenceShow)
	dialog.enable(SetupIDRevealPassword, !reference)
	mask := uintptr('*')
	if dialog.checked(SetupIDRevealPassword) {
		mask = 0
	}
	setupSendMessage.Call(dialog.controls[idPass], 0x00cc, mask, 0)
}

func (dialog *setupDialog) tlsMode() {
	for _, id := range []int{SetupIDCAFile, SetupIDCertFile, SetupIDKeyFile, SetupIDBrowseCA, SetupIDBrowseCert, SetupIDBrowseKey} {
		dialog.enable(id, dialog.checked(SetupIDTLS))
	}
}

func (dialog *setupDialog) renderNetworks() {
	dialog.label("NETWORKS TO APPROVE", 26, 147, 480)
	dialog.button("Refresh", SetupIDRefreshNetworks, 646, 138, 90)
	dialog.enable(SetupIDRefreshNetworks, dialog.opts.RefreshNetworks != nil)
	dialog.control("SysListView32", "", SetupIDNetworks, 26, 174, 708, 140, wsTabStop|wsBorder|0x0001|0x4000)
	setupSendMessage.Call(dialog.controls[SetupIDNetworks], 0x1036, 0, 0x0004|0x0020|0x8000)
	setupSendMessage.Call(dialog.controls[SetupIDNetworks], 0x1001, 0, uintptr(themeSurfaceColor))
	setupSendMessage.Call(dialog.controls[SetupIDNetworks], 0x1024, 0, uintptr(themeTextColor))
	setupSendMessage.Call(dialog.controls[SetupIDNetworks], 0x1026, 0, uintptr(themeSurfaceColor))
	column := setupListColumn{mask: 2, width: dialog.px(678)}
	if ret, _, _ := setupSendMessage.Call(dialog.controls[SetupIDNetworks], 0x1061, 0, uintptr(unsafe.Pointer(&column))); int32(ret) < 0 {
		dialog.nativeError = fmt.Errorf("create network checklist column")
	}
	for index, network := range dialog.opts.Networks {
		text, err := windows.UTF16PtrFromString(network.Label)
		if err != nil {
			dialog.nativeError = fmt.Errorf("encode network label: %w", err)
			return
		}
		item := setupListItem{mask: 1 | 8, item: int32(index), text: text, state: 0x1000, stateMask: 0xf000}
		for _, selected := range dialog.fields.SelectedNetworks {
			if index == selected {
				item.state = 0x2000
			}
		}
		if ret, _, _ := setupSendMessage.Call(dialog.controls[SetupIDNetworks], 0x104d, 0, uintptr(unsafe.Pointer(&item))); int32(ret) < 0 {
			dialog.nativeError = fmt.Errorf("populate network checklist")
		}
		setupSendMessage.Call(dialog.controls[SetupIDNetworks], 0x102b, uintptr(index), uintptr(unsafe.Pointer(&item)))
	}
	dialog.label("Add a network", 26, 330, 300)
	dialog.label("Name", 26, 357, 250)
	dialog.label("CIDR", 300, 357, 300)
	dialog.edit(dialog.manualName, SetupIDManualName, 26, 382, 250, 0)
	dialog.edit(dialog.manualCIDR, SetupIDManualCIDR, 300, 382, 300, 0)
	dialog.button("Add", SetupIDAddNetwork, 620, 380, 116)
	dialog.control("LISTBOX", "", SetupIDManualNetworks, 26, 423, 580, 76, wsTabStop|wsBorder|0x00200000|0x0100)
	for _, network := range dialog.fields.ManualNetworks {
		dialog.listAdd(SetupIDManualNetworks, network.Name+"  "+network.CIDR)
	}
	dialog.button("Remove", SetupIDRemoveNetwork, 620, 423, 116)
}

func (dialog *setupDialog) listAdd(id int, text string) {
	value, err := windows.UTF16PtrFromString(text)
	if err != nil {
		dialog.nativeError = fmt.Errorf("encode network label: %w", err)
		return
	}
	ret, _, _ := setupSendMessage.Call(dialog.controls[id], setupListAdd, 0, uintptr(unsafe.Pointer(value)))
	if int32(ret) < 0 {
		dialog.nativeError = fmt.Errorf("populate network list")
	}
}

func (dialog *setupDialog) renderReview() {
	dialog.label("CONFIGURATION SUMMARY", 26, 147, 400)
	dialog.control("EDIT", "", SetupIDReview, 26, 174, 708, 228, wsTabStop|wsBorder|0x00200000|0x0004|0x0040|0x0800)
	dialog.button("Test connection", SetupIDTestConnection, 26, 414, 170)
	dialog.enable(SetupIDTestConnection, dialog.opts.TestConnection != nil)
	dialog.control("STATIC", "Not tested", SetupIDTestStatus, 212, 418, 522, 28, 0)
	if dialog.probeOK {
		setText(dialog.controls[SetupIDTestStatus], "Connection successful")
	}
	dialog.check("Save without a successful connection test", SetupIDSkipTest, 26, 458, 708, dialog.skipTest)
}

func (dialog *setupDialog) capture() {
	switch dialog.step {
	case 0:
		dialog.fields.Broker.Host = getText(dialog.controls[idHost])
		dialog.portText = getText(dialog.controls[idPort])
		dialog.fields.Broker.Port, _ = strconv.Atoi(dialog.portText)
		dialog.fields.Broker.Username = getText(dialog.controls[idUser])
		dialog.fields.Broker.Password = getText(dialog.controls[idPass])
		dialog.fields.PasswordReference = getText(dialog.controls[SetupIDPasswordReference])
		dialog.fields.UsePasswordReference = dialog.checked(SetupIDUsePasswordReference)
		dialog.fields.TLS = dialog.checked(SetupIDTLS)
		dialog.fields.CAFile = getText(dialog.controls[SetupIDCAFile])
		dialog.fields.CertFile = getText(dialog.controls[SetupIDCertFile])
		dialog.fields.KeyFile = getText(dialog.controls[SetupIDKeyFile])
	case 1:
		dialog.fields.SelectedNetworks = nil
		for index := range dialog.opts.Networks {
			state, _, _ := setupSendMessage.Call(dialog.controls[SetupIDNetworks], 0x102c, uintptr(index), 0xf000)
			if state&0xf000 == 0x2000 {
				dialog.fields.SelectedNetworks = append(dialog.fields.SelectedNetworks, index)
			}
		}
		dialog.manualName = getText(dialog.controls[SetupIDManualName])
		dialog.manualCIDR = getText(dialog.controls[SetupIDManualCIDR])
	case 2:
		dialog.fields.Teams = dialog.checked(SetupIDTeams)
		dialog.fields.Zoom = dialog.checked(SetupIDZoom)
		dialog.fields.Slack = dialog.checked(SetupIDSlack)
		dialog.fields.Meet = dialog.checked(SetupIDMeet)
		dialog.fields.Discovery = dialog.checked(SetupIDDiscovery)
		dialog.fields.StartAtLogin = dialog.checked(SetupIDStartAtLogin)
	case 3:
		dialog.skipTest = dialog.checked(SetupIDSkipTest)
	}
}

func (dialog *setupDialog) inline(err error) {
	text := ""
	if err != nil {
		text = err.Error()
	}
	setText(dialog.controls[SetupIDError], text)
}

func (dialog *setupDialog) next() {
	if dialog.saving || dialog.closed || dialog.probeCancel != nil {
		return
	}
	dialog.capture()
	if dialog.step == 0 {
		if _, err := strconv.Atoi(dialog.portText); err != nil {
			dialog.inline(fmt.Errorf("Port must be a whole number."))
			return
		}
	}
	if dialog.opts.Validate != nil {
		if err := dialog.opts.Validate(dialog.step, cloneSetupFields(dialog.fields)); err != nil {
			dialog.inline(err)
			return
		}
	}
	if dialog.step < 3 {
		dialog.step++
		dialog.render()
		return
	}
	if !dialog.probeOK && !dialog.skipTest {
		return
	}
	if dialog.opts.Review != nil {
		if _, err := dialog.opts.Review(cloneSetupFields(dialog.fields)); err != nil {
			dialog.inline(err)
			return
		}
	}
	if dialog.opts.Save == nil {
		dialog.inline(fmt.Errorf("Save callback is unavailable."))
		return
	}
	dialog.saving = true
	dialog.enable(idOK, false)
	if err := dialog.opts.Save(cloneSetupFields(dialog.fields)); err != nil {
		dialog.saving = false
		dialog.inline(err)
		dialog.updateFinish()
		return
	}
	dialog.saved = true
	dialog.close()
}

func (dialog *setupDialog) updateFinish() {
	dialog.enable(idOK, !dialog.saving && dialog.probeCancel == nil && (dialog.step != 3 || dialog.probeOK || dialog.skipTest))
}

func (dialog *setupDialog) cancelProbe() {
	if dialog.probeCancel != nil {
		dialog.probeCancel()
		dialog.probeCancel = nil
	}
	dialog.probeGeneration = setupGeneration.Add(1)
	dialog.updateFinish()
}

func (dialog *setupDialog) invalidate() {
	dialog.cancelProbe()
	dialog.probeOK, dialog.skipTest = false, false
	dialog.updateFinish()
}

func (dialog *setupDialog) testConnection() {
	if dialog.opts.TestConnection == nil || dialog.probeCancel != nil {
		return
	}
	dialog.capture()
	dialog.probeOK = false
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	dialog.probeCancel = cancel
	dialog.updateFinish()
	dialog.probeGeneration = setupGeneration.Add(1)
	generation, hwnd := dialog.probeGeneration, dialog.hwnd
	fields, callback := cloneSetupFields(dialog.fields), dialog.opts.TestConnection
	results := make(chan setupProbeResult, 1)
	dialog.probeResults = results
	dialog.enable(SetupIDTestConnection, false)
	setText(dialog.controls[SetupIDTestStatus], "Testing connection...")
	go func() {
		completion := make(chan error, 1)
		go func() { completion <- callback(ctx, fields) }()
		var err error
		select {
		case err = <-completion:
		case <-ctx.Done():
			err = ctx.Err()
		}
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		cancel()
		results <- setupProbeResult{generation: generation, err: err}
		setupPostMessage.Call(hwnd, setupTestMessage, uintptr(generation), 0)
	}()
}

func (dialog *setupDialog) probeComplete(generation uint32) {
	if generation != dialog.probeGeneration || dialog.closed || dialog.step != 3 {
		return
	}
	select {
	case result := <-dialog.probeResults:
		if result.generation != generation {
			return
		}
		dialog.cancelProbe()
		dialog.probeOK = result.err == nil
		dialog.enable(SetupIDTestConnection, true)
		if result.err != nil {
			setText(dialog.controls[SetupIDTestStatus], "Connection test failed")
			dialog.inline(result.err)
		} else {
			setText(dialog.controls[SetupIDTestStatus], "Connection successful")
			dialog.inline(nil)
		}
		dialog.updateFinish()
	default:
	}
}

func (dialog *setupDialog) close() {
	if dialog.closed {
		return
	}
	dialog.cancelProbe()
	if ret, _, err := procDestroyWindow.Call(dialog.hwnd); ret == 0 {
		dialog.nativeError = fmt.Errorf("destroy setup window: %w", err)
		dialog.closed = true
	}
}

func (dialog *setupDialog) command(id, notification int) {
	if dialog.rendering || dialog.closed || dialog.saving {
		return
	}
	if notification == 0x0300 || (notification == 0 && id >= SetupIDUsePasswordReference && id <= SetupIDTLS) ||
		(notification == 0 && id >= SetupIDTeams && id <= SetupIDMeet) || (id == SetupIDNetworks && notification == 1) {
		dialog.invalidate()
	}
	if notification != 0 {
		return
	}
	switch id {
	case idOK:
		dialog.next()
	case idCancel:
		dialog.close()
	case SetupIDBack:
		if dialog.step > 0 {
			dialog.capture()
			dialog.cancelProbe()
			dialog.step--
			dialog.render()
		}
	case SetupIDUsePasswordReference, SetupIDRevealPassword:
		dialog.passwordMode()
	case SetupIDTLS:
		dialog.tlsMode()
	case SetupIDBrowseCA, SetupIDBrowseCert, SetupIDBrowseKey:
		target := map[int]int{SetupIDBrowseCA: SetupIDCAFile, SetupIDBrowseCert: SetupIDCertFile, SetupIDBrowseKey: SetupIDKeyFile}[id]
		path, ok, err := setupChooseFile(dialog.hwnd, getText(dialog.controls[target]))
		if err != nil {
			dialog.inline(err)
		} else if ok {
			setText(dialog.controls[target], path)
		}
	case SetupIDAddNetwork:
		dialog.capture()
		dialog.fields.ManualNetworks = append(dialog.fields.ManualNetworks, SetupManualNetwork{Name: dialog.manualName, CIDR: dialog.manualCIDR})
		dialog.manualName, dialog.manualCIDR = "", ""
		dialog.invalidate()
		dialog.render()
	case SetupIDRefreshNetworks:
		if dialog.step != 1 || dialog.opts.RefreshNetworks == nil {
			return
		}
		dialog.capture()
		networks, err := dialog.opts.RefreshNetworks()
		dialog.invalidate()
		if err == nil {
			dialog.opts.Networks = append([]SetupNetwork(nil), networks...)
		}
		dialog.render()
		dialog.inline(err)
	case SetupIDRemoveNetwork:
		index, _, _ := setupSendMessage.Call(dialog.controls[SetupIDManualNetworks], 0x0188, 0, 0)
		if int32(index) < 0 || int(index) >= len(dialog.fields.ManualNetworks) {
			return
		}
		dialog.capture()
		dialog.fields.ManualNetworks = append(dialog.fields.ManualNetworks[:index], dialog.fields.ManualNetworks[index+1:]...)
		dialog.invalidate()
		dialog.render()
	case SetupIDTestConnection:
		dialog.testConnection()
	case SetupIDSkipTest:
		dialog.skipTest = dialog.checked(SetupIDSkipTest)
		dialog.updateFinish()
	}
}

func setupWndProc(hwnd uintptr, message uint32, wparam, lparam uintptr) uintptr {
	if value, ok := setupRegistry.Load(hwnd); ok {
		dialog := value.(*setupDialog)
		if result, handled := themeWindowMessage(hwnd, message, wparam, lparam, 140, int32(dialog.step), 4); handled {
			return result
		}
		switch message {
		case wmCommand:
			dialog.command(int(wparam&0xffff), int((wparam>>16)&0xffff))
			return 0
		case 0x004e:
			header := *(**setupNotification)(unsafe.Pointer(&lparam))
			if !dialog.rendering && header.id == SetupIDNetworks && int32(header.code) == -101 {
				dialog.invalidate()
			}
			return 0
		case 0x0400:
			return 0x534b0000 | idOK
		case wmClose:
			if !dialog.saving {
				dialog.close()
			}
			return 0
		case wmDestroy:
			dialog.closed = true
			dialog.cancelProbe()
			if dialog.gettingMessage {
				setupPostThreadMessage.Call(uintptr(dialog.threadID), 0, 0, 0)
			}
			return 0
		case setupTestMessage:
			dialog.probeComplete(uint32(wparam))
			return 0
		}
	}
	ret, _, _ := procDefWindowProcW.Call(hwnd, uintptr(message), wparam, lparam)
	return ret
}

type setupNotification struct {
	hwnd, id uintptr
	code     uint32
}

type setupListColumn struct {
	mask                               uint32
	format, width                      int32
	text                               *uint16
	textLength, subitem, image, order  int32
	minWidth, defaultWidth, idealWidth uint32
}

type setupListItem struct {
	mask              uint32
	item, subitem     int32
	state, stateMask  uint32
	text              *uint16
	textLength, image int32
	param             uintptr
	indent, groupID   int32
	columns           uint32
	columnIndices     *uint32
	columnFormats     *int32
	group             int32
}

type setupOpenFilename struct {
	size                         uint32
	owner, instance              uintptr
	filter, customFilter         *uint16
	maxCustomFilter, filterIndex uint32
	file                         *uint16
	maxFile                      uint32
	fileTitle                    *uint16
	maxFileTitle                 uint32
	initialDir, title            *uint16
	flags                        uint32
	fileOffset, fileExtension    uint16
	defaultExtension             *uint16
	customData, hook             uintptr
	templateName                 *uint16
	reserved                     uintptr
	reservedSize, flagsEx        uint32
}

func setupChooseFile(owner uintptr, current string) (string, bool, error) {
	buffer := make([]uint16, 32768)
	encoded, err := windows.UTF16FromString(current)
	if err != nil {
		return "", false, err
	}
	copy(buffer[:len(buffer)-1], encoded)
	filter := utf16.Encode([]rune("All files\x00*.*\x00\x00"))
	options := setupOpenFilename{
		size: uint32(unsafe.Sizeof(setupOpenFilename{})), owner: owner,
		filter: &filter[0], file: &buffer[0], maxFile: uint32(len(buffer)), flags: 0x00080000 | 0x00001000 | 0x00000800 | 0x00000008,
	}
	ret, _, _ := setupOpenFile.Call(uintptr(unsafe.Pointer(&options)))
	if ret != 0 {
		return windows.UTF16ToString(buffer), true, nil
	}
	code, _, _ := setupFileError.Call()
	if code != 0 {
		return "", false, fmt.Errorf("open file picker: code %#x", code)
	}
	return "", false, nil
}
