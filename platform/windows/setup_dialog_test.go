//go:build windows

package windows

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"os"
	"reflect"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	setupTestFindWindow     = user32.NewProc("FindWindowW")
	setupTestGetItem        = user32.NewProc("GetDlgItem")
	setupTestGetWindow      = user32.NewProc("GetWindow")
	setupTestGetClient      = user32.NewProc("GetClientRect")
	setupTestGetRect        = user32.NewProc("GetWindowRect")
	setupTestScreenToClient = user32.NewProc("ScreenToClient")
	setupTestVisible        = user32.NewProc("IsWindowVisible")
	setupTestIsEnabled      = user32.NewProc("IsWindowEnabled")
	setupTestPeekMessage    = user32.NewProc("PeekMessageW")
)

func setupTestDialog(t *testing.T, fields SetupFields, step int) *setupDialog {
	t.Helper()
	runtime.LockOSThread()
	if err := registerSetupClass(); err != nil {
		runtime.UnlockOSThread()
		t.Fatal(err)
	}
	class, _ := windows.UTF16PtrFromString(SetupWindowClass)
	instance, _, _ := procGetModuleHandleW.Call(0)
	hwnd, _, err := procCreateWindowExW.Call(0, uintptr(unsafe.Pointer(class)), 0, wsCaption|wsSysMenu, 0, 0, 800, 660, 0, 0, instance, 0)
	if hwnd == 0 {
		runtime.UnlockOSThread()
		t.Fatalf("create test window: %v", err)
	}
	dialog := &setupDialog{
		hwnd: hwnd, instance: instance, scale: 1, step: step,
		fields: cloneSetupFields(fields), portText: fmt.Sprint(fields.Broker.Port),
		probeResults: make(chan setupProbeResult, 1),
	}
	setupRegistry.Store(hwnd, dialog)
	t.Cleanup(func() {
		dialog.close()
		dialog.releaseIcons()
		setupRegistry.Delete(hwnd)
		var message msgT
		if ret, _, _ := setupTestPeekMessage.Call(uintptr(unsafe.Pointer(&message)), 0, 0x0012, 0x0012, 1); ret != 0 {
			t.Error("setup leaked WM_QUIT into its caller's message loop")
		}
		runtime.UnlockOSThread()
	})
	return dialog
}

func setupTestIcon(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 64, 64))
	for row := 0; row < 64; row++ {
		for column := 0; column < 64; column++ {
			img.SetRGBA(column, row, color.RGBA{R: 34, G: 197, B: 94, A: 255})
		}
	}
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, img); err != nil {
		t.Fatal(err)
	}
	return encoded.Bytes()
}

func TestSetupWindowIcons(t *testing.T) {
	dialog := setupTestDialog(t, SetupFields{}, 0)
	if err := dialog.attachIcons(setupTestIcon(t)); err != nil {
		t.Fatal(err)
	}
	for step := 0; step < 4; step++ {
		dialog.step = step
		dialog.render()
		for _, kind := range []uintptr{0, 1} {
			icon, _, _ := setupSendMessage.Call(dialog.hwnd, 0x007f, kind, 0)
			if icon == 0 {
				t.Fatalf("page %d has no icon of kind %d", step, kind)
			}
		}
	}
	dialog.close()
	dialog.releaseIcons()
	if dialog.smallIcon != 0 || dialog.largeIcon != 0 {
		t.Fatal("window icon handles were not cleared")
	}
}

func TestSetupRejectsInvalidIcon(t *testing.T) {
	dialog := setupTestDialog(t, SetupFields{}, 0)
	if err := dialog.attachIcons([]byte("invalid PNG")); err == nil {
		t.Fatal("invalid icon should fail")
	}
	if dialog.smallIcon != 0 || dialog.largeIcon != 0 {
		t.Fatal("failed icon creation retained handles")
	}
}

func TestSetupFieldsRetainSecretsAndTLS(t *testing.T) {
	initial := SetupFields{
		Broker:               BrokerFields{Host: "broker", Port: 8883, Username: "user", Password: "expanded secret"},
		UsePasswordReference: true, PasswordReference: "${MQTT_PASSWORD}",
		TLS: true, CAFile: "C:\\ca.pem", CertFile: "C:\\cert.pem", KeyFile: "C:\\key.pem",
	}
	dialog := setupTestDialog(t, initial, 0)
	dialog.render()
	if dialog.nativeError != nil {
		t.Fatal(dialog.nativeError)
	}
	dialog.capture()
	if !reflect.DeepEqual(initial, dialog.fields) {
		t.Fatalf("initial fields changed: %+v", dialog.fields)
	}
	setupSendMessage.Call(dialog.controls[SetupIDUsePasswordReference], 0x00f5, 0, 0)
	dialog.capture()
	if dialog.fields.UsePasswordReference || dialog.fields.Broker.Password != initial.Broker.Password || dialog.fields.PasswordReference != initial.PasswordReference {
		t.Fatal("switching password mode lost the literal or reference")
	}
	setText(dialog.controls[idPass], "edited secret")
	setText(dialog.controls[idPort], "not a port")
	dialog.command(SetupIDBack, 0)
	dialog.capture()
	dialog.step = 2
	dialog.render()
	dialog.command(SetupIDBack, 0)
	dialog.command(SetupIDBack, 0)
	if getText(dialog.controls[idPass]) != "edited secret" || getText(dialog.controls[idPort]) != "not a port" {
		t.Fatal("Back/Next reconstruction lost raw text")
	}
	if getText(dialog.controls[SetupIDCAFile]) != initial.CAFile {
		t.Fatal("TLS path lost")
	}
}

func TestSetupNetworkChecklistAndManualEntries(t *testing.T) {
	dialog := setupTestDialog(t, SetupFields{SelectedNetworks: []int{73}}, 1)
	for index := 0; index < 100; index++ {
		dialog.opts.Networks = append(dialog.opts.Networks, SetupNetwork{Label: fmt.Sprintf("Network %d", index)})
	}
	dialog.render()
	if dialog.nativeError != nil {
		t.Fatal(dialog.nativeError)
	}
	dialog.capture()
	if !reflect.DeepEqual(dialog.fields.SelectedNetworks, []int{73}) {
		t.Fatalf("selection: %v", dialog.fields.SelectedNetworks)
	}
	item := setupListItem{state: 0x2000, stateMask: 0xf000}
	setupSendMessage.Call(dialog.controls[SetupIDNetworks], 0x102b, 99, uintptr(unsafe.Pointer(&item)))
	for _, network := range []SetupManualNetwork{{"Home", "10.0.0.0/24"}, {"Office", "192.168.1.0/24"}} {
		setText(dialog.controls[SetupIDManualName], network.Name)
		setText(dialog.controls[SetupIDManualCIDR], network.CIDR)
		dialog.command(SetupIDAddNetwork, 0)
	}
	setupSendMessage.Call(dialog.controls[SetupIDManualNetworks], 0x0186, 0, 0)
	dialog.command(SetupIDRemoveNetwork, 0)
	dialog.capture()
	if !reflect.DeepEqual(dialog.fields.SelectedNetworks, []int{73, 99}) {
		t.Fatalf("stable indices lost: %v", dialog.fields.SelectedNetworks)
	}
	if !reflect.DeepEqual(dialog.fields.ManualNetworks, []SetupManualNetwork{{"Office", "192.168.1.0/24"}}) {
		t.Fatalf("manual entries: %v", dialog.fields.ManualNetworks)
	}
	dialog.fields.SelectedNetworks = nil
	dialog.render()
	dialog.capture()
	if len(dialog.fields.SelectedNetworks) != 0 {
		t.Fatal("candidate networks were selected by default")
	}
	setText(dialog.controls[SetupIDManualCIDR], "raw CIDR for caller validation")
	dialog.command(SetupIDAddNetwork, 0)
	last := dialog.fields.ManualNetworks[len(dialog.fields.ManualNetworks)-1]
	if last.Name != "" || last.CIDR != "raw CIDR for caller validation" {
		t.Fatal("platform applied policy to raw manual fields")
	}
}

func TestSetupConfigPathEllipsisRetainsText(t *testing.T) {
	dialog := setupTestDialog(t, SetupFields{}, 0)
	dialog.opts.ConfigPath = `C:\` + strings.Repeat(`long-directory\`, 20) + "config.yaml"
	dialog.render()
	if dialog.nativeError != nil {
		t.Fatal(dialog.nativeError)
	}
	path := dialog.controls[SetupIDConfigPath]
	styleIndex := int32(-16)
	style, _, _ := user32.NewProc("GetWindowLongW").Call(path, uintptr(styleIndex))
	if style&0xc000 != 0x8000 {
		t.Fatalf("config path lacks SS_PATHELLIPSIS: %#x", style)
	}
	if getText(path) != dialog.opts.ConfigPath {
		t.Fatal("config path text was truncated")
	}
}

func TestSetupRefreshNetworksPreservesDraft(t *testing.T) {
	initial := SetupFields{
		SelectedNetworks: []int{0},
		ManualNetworks:   []SetupManualNetwork{{Name: "Home", CIDR: "10.0.0.0/24"}},
	}
	dialog := setupTestDialog(t, initial, 1)
	dialog.opts.Networks = []SetupNetwork{{Label: "First"}, {Label: "Second"}}
	threadID := windows.GetCurrentThreadId()
	refreshes := 0
	dialog.opts.RefreshNetworks = func() ([]SetupNetwork, error) {
		refreshes++
		if windows.GetCurrentThreadId() != threadID {
			t.Error("refresh callback left dialog OS thread")
		}
		if !reflect.DeepEqual(dialog.fields.SelectedNetworks, []int{1}) || dialog.manualName != "Draft" || dialog.manualCIDR != "192.168.9.0/24" {
			t.Error("refresh callback ran before draft capture")
		}
		if refreshes == 2 {
			return nil, errors.New("Refresh failed")
		}
		return append(dialog.opts.Networks, SetupNetwork{Label: "New", Selected: true}), nil
	}
	dialog.render()
	item := setupListItem{state: 0x1000, stateMask: 0xf000}
	setupSendMessage.Call(dialog.controls[SetupIDNetworks], 0x102b, 0, uintptr(unsafe.Pointer(&item)))
	item.state = 0x2000
	setupSendMessage.Call(dialog.controls[SetupIDNetworks], 0x102b, 1, uintptr(unsafe.Pointer(&item)))
	setText(dialog.controls[SetupIDManualName], "Draft")
	setText(dialog.controls[SetupIDManualCIDR], "192.168.9.0/24")
	dialog.probeOK, dialog.skipTest = true, true
	for refresh := 0; refresh < 2; refresh++ {
		setupTestClick(dialog.hwnd, SetupIDRefreshNetworks)
		if dialog.nativeError != nil {
			t.Fatal(dialog.nativeError)
		}
		dialog.capture()
		if len(dialog.opts.Networks) != 3 || !reflect.DeepEqual(dialog.fields.SelectedNetworks, []int{1}) {
			t.Fatalf("refresh changed choices or selected new candidate: %+v", dialog.fields.SelectedNetworks)
		}
		if !reflect.DeepEqual(dialog.fields.ManualNetworks, initial.ManualNetworks) || dialog.manualName != "Draft" || dialog.manualCIDR != "192.168.9.0/24" {
			t.Fatal("refresh lost manual entries or draft")
		}
		if dialog.probeOK || dialog.skipTest {
			t.Fatal("refresh retained probe approval")
		}
	}
	if refreshes != 2 || getText(dialog.controls[SetupIDError]) != "Refresh failed" {
		t.Fatal("refresh failure did not remain inline")
	}
	dialog.opts.RefreshNetworks = nil
	dialog.render()
	if enabled, _, _ := setupTestIsEnabled.Call(dialog.controls[SetupIDRefreshNetworks]); enabled != 0 {
		t.Fatal("refresh enabled without callback")
	}
}

func TestSetupCallbacksAndFinishGate(t *testing.T) {
	dialog := setupTestDialog(t, SetupFields{}, 3)
	dialog.opts.Review = func(SetupFields) (string, error) { return "Reviewed settings", nil }
	validationErr := errors.New("validation rejected")
	dialog.opts.Validate = func(step int, fields SetupFields) error {
		if step != 3 {
			t.Errorf("step = %d", step)
		}
		return validationErr
	}
	saves := 0
	dialog.opts.Save = func(SetupFields) error {
		saves++
		if saves == 1 {
			return errors.New("save rejected")
		}
		return nil
	}
	dialog.render()
	dialog.next()
	if saves != 0 || dialog.closed {
		t.Fatal("unapproved finish saved or closed")
	}
	setupSendMessage.Call(dialog.controls[SetupIDSkipTest], 0x00f5, 0, 0)
	dialog.next()
	if saves != 0 || getText(dialog.controls[SetupIDError]) != validationErr.Error() {
		t.Fatal("validation failure did not remain inline")
	}
	dialog.opts.Validate = nil
	dialog.next()
	if saves != 1 || dialog.closed || getText(dialog.controls[SetupIDError]) != "save rejected" {
		t.Fatal("save failure closed the wizard")
	}
	dialog.next()
	dialog.next()
	if saves != 2 || !dialog.saved || !dialog.closed {
		t.Fatal("successful save did not close exactly once")
	}
}

func TestSetupStaleProbeAndSnapshot(t *testing.T) {
	initial := SetupFields{SelectedNetworks: []int{0}, ManualNetworks: []SetupManualNetwork{{"Home", "10.0.0.0/24"}}}
	dialog := setupTestDialog(t, initial, 3)
	dialog.render()
	dialog.probeGeneration = setupGeneration.Add(1)
	old := dialog.probeGeneration
	dialog.probeResults <- setupProbeResult{generation: old}
	dialog.invalidate()
	dialog.probeComplete(old)
	if dialog.probeOK || dialog.skipTest {
		t.Fatal("stale success authorized finish")
	}
	clone := cloneSetupFields(initial)
	clone.SelectedNetworks[0] = 17
	clone.ManualNetworks[0].Name = "Changed"
	if initial.SelectedNetworks[0] != 0 || initial.ManualNetworks[0].Name != "Home" {
		t.Fatal("callback snapshot aliases owned slices")
	}
}

func setupTestItem(hwnd uintptr, id int) uintptr {
	item, _, _ := setupTestGetItem.Call(hwnd, uintptr(id))
	return item
}

func setupTestCommand(hwnd uintptr, id int) {
	setupSendMessage.Call(hwnd, wmCommand, uintptr(id), 0)
}

func setupTestClick(hwnd uintptr, id int) {
	setupSendMessage.Call(setupTestItem(hwnd, id), 0x00f5, 0, 0)
}

func setupTestWait(ctx context.Context, check func() bool) error {
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		if check() {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func setupTestDrive(t *testing.T, opts SetupOptions, drive func(context.Context, uintptr) error) (bool, error) {
	t.Helper()
	opts.Title = fmt.Sprintf("CallMQTT Setup Test %s %d %d", t.Name(), os.Getpid(), setupGeneration.Add(1))
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		class, _ := windows.UTF16PtrFromString(SetupWindowClass)
		title, _ := windows.UTF16PtrFromString(opts.Title)
		var hwnd uintptr
		err := setupTestWait(ctx, func() bool {
			hwnd, _, _ = setupTestFindWindow.Call(uintptr(unsafe.Pointer(class)), uintptr(unsafe.Pointer(title)))
			return hwnd != 0 && setupTestItem(hwnd, idOK) != 0
		})
		if err == nil {
			err = drive(ctx, hwnd)
		}
		if err != nil && hwnd != 0 {
			setupPostMessage.Call(hwnd, wmClose, 0, 0)
		}
		done <- err
	}()
	ok, err := ShowSetupDialog(opts)
	if err != nil {
		cancel()
	}
	if driveErr := <-done; driveErr != nil {
		t.Fatalf("native driver: %v (dialog error: %v)", driveErr, err)
	}
	return ok, err
}

func TestSetupNativeWizardFlow(t *testing.T) {
	var saved SetupFields
	saves, probes := 0, 0
	opts := SetupOptions{
		Initial:  SetupFields{Broker: BrokerFields{Host: "localhost", Port: 1883, Password: "untouched secret"}, PasswordReference: "${MQTT_PASSWORD}"},
		Networks: []SetupNetwork{{Label: "Not selected"}, {Label: "Existing", Selected: true}},
		Validate: func(step int, fields SetupFields) error {
			if step == 0 && fields.Broker.Host == "" {
				return errors.New("Host required")
			}
			return nil
		},
		Review: func(fields SetupFields) (string, error) { return "Broker: " + fields.Broker.Host, nil },
		Save: func(fields SetupFields) error {
			saves++
			if saves == 1 {
				return errors.New("Try saving again")
			}
			saved = fields
			return nil
		},
		TestConnection: func(ctx context.Context, fields SetupFields) error {
			deadline, ok := ctx.Deadline()
			if !ok || time.Until(deadline) > 5*time.Second {
				return errors.New("Missing five-second deadline")
			}
			probes++
			if probes == 1 {
				return errors.New("First probe failed")
			}
			return nil
		},
	}
	ok, err := setupTestDrive(t, opts, func(ctx context.Context, hwnd uintptr) error {
		setText(setupTestItem(hwnd, idHost), "")
		setupTestCommand(hwnd, idOK)
		if getText(setupTestItem(hwnd, SetupIDError)) != "Host required" {
			return errors.New("validation error missing")
		}
		setText(setupTestItem(hwnd, idHost), "localhost")
		setupTestCommand(hwnd, idOK)
		if setupTestItem(hwnd, SetupIDNetworks) == 0 {
			return errors.New("network page missing")
		}
		setupTestCommand(hwnd, idOK)
		setupTestClick(hwnd, SetupIDTeams)
		setupTestCommand(hwnd, idOK)
		if getText(setupTestItem(hwnd, SetupIDReview)) != "Broker: localhost" {
			return errors.New("review missing")
		}
		if enabled, _, _ := setupTestIsEnabled.Call(setupTestItem(hwnd, idOK)); enabled != 0 {
			return errors.New("untested Finish enabled")
		}
		setupTestClick(hwnd, SetupIDTestConnection)
		if err := setupTestWait(ctx, func() bool { return getText(setupTestItem(hwnd, SetupIDError)) == "First probe failed" }); err != nil {
			return err
		}
		setupTestClick(hwnd, SetupIDTestConnection)
		if err := setupTestWait(ctx, func() bool { return getText(setupTestItem(hwnd, SetupIDTestStatus)) == "Connection successful" }); err != nil {
			return err
		}
		setupTestCommand(hwnd, SetupIDBack)
		setupTestClick(hwnd, SetupIDZoom)
		setupTestCommand(hwnd, idOK)
		if enabled, _, _ := setupTestIsEnabled.Call(setupTestItem(hwnd, idOK)); enabled != 0 {
			return errors.New("edited options retained successful probe")
		}
		setupTestClick(hwnd, SetupIDSkipTest)
		setupTestCommand(hwnd, idOK)
		if getText(setupTestItem(hwnd, SetupIDError)) != "Try saving again" {
			return errors.New("save error did not stay inline")
		}
		setupTestCommand(hwnd, idOK)
		return nil
	})
	if err != nil || !ok {
		t.Fatalf("ShowSetupDialog = %v, %v", ok, err)
	}
	if saves != 2 || probes != 2 {
		t.Fatalf("saves=%d probes=%d", saves, probes)
	}
	if !saved.Teams || !saved.Zoom || saved.Broker.Password != opts.Initial.Broker.Password || saved.PasswordReference != opts.Initial.PasswordReference || !reflect.DeepEqual(saved.SelectedNetworks, []int{1}) {
		t.Fatalf("saved fields mismatch: %+v", saved)
	}
}

func TestSetupNativeSkipAndPendingProbeBlockFinish(t *testing.T) {
	release := make(chan struct{}, 1)
	defer close(release)
	var saves atomic.Int32
	opts := SetupOptions{
		Initial: SetupFields{Broker: BrokerFields{Port: 1883}},
		Save:    func(SetupFields) error { saves.Add(1); return nil },
		TestConnection: func(ctx context.Context, _ SetupFields) error {
			select {
			case <-release:
				return errors.New("Probe rejected")
			case <-ctx.Done():
				return ctx.Err()
			}
		},
	}
	ok, err := setupTestDrive(t, opts, func(ctx context.Context, hwnd uintptr) error {
		for step := 0; step < 3; step++ {
			setupTestCommand(hwnd, idOK)
		}
		setupTestClick(hwnd, SetupIDSkipTest)
		if enabled, _, _ := setupTestIsEnabled.Call(setupTestItem(hwnd, idOK)); enabled == 0 {
			return errors.New("skip did not enable Finish before probe")
		}
		setupTestClick(hwnd, SetupIDTestConnection)
		for attempt := 0; attempt < 3; attempt++ {
			if enabled, _, _ := setupTestIsEnabled.Call(setupTestItem(hwnd, idOK)); enabled != 0 {
				return errors.New("pending probe left Finish enabled")
			}
			setupTestCommand(hwnd, idOK)
			if saves.Load() != 0 {
				return errors.New("synthetic Finish saved during probe")
			}
			setupTestClick(hwnd, SetupIDSkipTest)
		}
		setupTestClick(hwnd, SetupIDSkipTest)
		release <- struct{}{}
		if err := setupTestWait(ctx, func() bool {
			return getText(setupTestItem(hwnd, SetupIDError)) == "Probe rejected"
		}); err != nil {
			return err
		}
		if enabled, _, _ := setupTestIsEnabled.Call(setupTestItem(hwnd, idOK)); enabled == 0 {
			return errors.New("completed probe did not restore skipped Finish")
		}
		setupTestCommand(hwnd, idOK)
		return nil
	})
	if err != nil || !ok || saves.Load() != 1 {
		t.Fatalf("pending probe finish = %v, %v, saves=%d", ok, err, saves.Load())
	}
}

func TestSetupNativeProbeCancellation(t *testing.T) {
	canceled := make(chan struct{})
	saves := 0
	opts := SetupOptions{
		Initial:        SetupFields{Broker: BrokerFields{Port: 1883}},
		Save:           func(SetupFields) error { saves++; return nil },
		TestConnection: func(ctx context.Context, _ SetupFields) error { <-ctx.Done(); close(canceled); return ctx.Err() },
	}
	ok, err := setupTestDrive(t, opts, func(ctx context.Context, hwnd uintptr) error {
		for index := 0; index < 3; index++ {
			setupTestCommand(hwnd, idOK)
		}
		setupTestClick(hwnd, SetupIDTestConnection)
		setupTestCommand(hwnd, SetupIDBack)
		select {
		case <-canceled:
		case <-ctx.Done():
			return ctx.Err()
		}
		setupTestCommand(hwnd, idOK)
		if enabled, _, _ := setupTestIsEnabled.Call(setupTestItem(hwnd, idOK)); enabled != 0 {
			return errors.New("canceled test authorized save")
		}
		setupTestCommand(hwnd, idCancel)
		return nil
	})
	if ok || err != nil || saves != 0 {
		t.Fatalf("cancel = %v, %v, saves=%d", ok, err, saves)
	}
}

func TestSetupNativeProbeTimeout(t *testing.T) {
	opts := SetupOptions{
		Initial:        SetupFields{Broker: BrokerFields{Port: 1883}},
		TestConnection: func(ctx context.Context, _ SetupFields) error { <-ctx.Done(); return ctx.Err() },
	}
	ok, err := setupTestDrive(t, opts, func(ctx context.Context, hwnd uintptr) error {
		for index := 0; index < 3; index++ {
			setupTestCommand(hwnd, idOK)
		}
		setupTestClick(hwnd, SetupIDTestConnection)
		if err := setupTestWait(ctx, func() bool { return strings.Contains(getText(setupTestItem(hwnd, SetupIDError)), "deadline exceeded") }); err != nil {
			return err
		}
		setupPostMessage.Call(hwnd, wmClose, 0, 0)
		return nil
	})
	if ok || err != nil {
		t.Fatalf("close = %v, %v", ok, err)
	}
}

func TestSetupNativeKeyboard(t *testing.T) {
	saves := 0
	opts := SetupOptions{
		Initial: SetupFields{Broker: BrokerFields{Port: 1883}},
		Save:    func(SetupFields) error { saves++; return nil },
	}
	ok, err := setupTestDrive(t, opts, func(ctx context.Context, hwnd uintptr) error {
		setupPostMessage.Call(setupTestItem(hwnd, idHost), 0x0100, 13, 1)
		if err := setupTestWait(ctx, func() bool { return setupTestItem(hwnd, SetupIDNetworks) != 0 }); err != nil {
			return err
		}
		setupPostMessage.Call(setupTestItem(hwnd, SetupIDNetworks), 0x0100, 27, 1)
		return nil
	})
	if ok || err != nil || saves != 0 {
		t.Fatalf("keyboard cancel = %v, %v, saves=%d", ok, err, saves)
	}
}

func TestBrokerDialogControlsFitWithoutOverlap(t *testing.T) {
	titleText := "In a Call Notification — MQTT Broker Settings"
	title, _ := windows.UTF16PtrFromString(titleText)
	class, _ := windows.UTF16PtrFromString("CallMQTTBrokerDialog")
	done := make(chan error, 1)
	go func() {
		_, _, err := ShowBrokerDialog(BrokerFields{Host: "broker.local", Port: 1883, Username: "user"})
		done <- err
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var hwnd uintptr
	if err := setupTestWait(ctx, func() bool {
		hwnd, _, _ = setupTestFindWindow.Call(uintptr(unsafe.Pointer(class)), uintptr(unsafe.Pointer(title)))
		visible, _, _ := setupTestVisible.Call(hwnd)
		okButton, _, _ := setupTestGetItem.Call(hwnd, idOK)
		cancelButton, _, _ := setupTestGetItem.Call(hwnd, idCancel)
		return hwnd != 0 && visible != 0 && okButton != 0 && cancelButton != 0
	}); err != nil {
		t.Fatal("broker dialog did not open")
	}
	closed := false
	t.Cleanup(func() {
		if !closed {
			setupPostMessage.Call(hwnd, wmCommand, uintptr(idCancel), 0)
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Error("broker dialog did not close")
			}
		}
	})
	var client setupRect
	if ret, _, err := setupTestGetClient.Call(hwnd, uintptr(unsafe.Pointer(&client))); ret == 0 {
		t.Fatalf("get broker dialog client bounds: %v", err)
	}
	var controls []setupRect
	for child, _, _ := setupTestGetWindow.Call(hwnd, 5); child != 0; child, _, _ = setupTestGetWindow.Call(child, 2) {
		visible, _, _ := setupTestVisible.Call(child)
		if visible == 0 {
			continue
		}
		var bounds setupRect
		if ret, _, err := setupTestGetRect.Call(child, uintptr(unsafe.Pointer(&bounds))); ret == 0 {
			t.Fatalf("get broker control bounds: %v", err)
		}
		topLeft, bottomRight := point{x: bounds.left, y: bounds.top}, point{x: bounds.right, y: bounds.bottom}
		if ret, _, err := setupTestScreenToClient.Call(hwnd, uintptr(unsafe.Pointer(&topLeft))); ret == 0 {
			t.Fatalf("map broker control origin: %v", err)
		}
		if ret, _, err := setupTestScreenToClient.Call(hwnd, uintptr(unsafe.Pointer(&bottomRight))); ret == 0 {
			t.Fatalf("map broker control bounds: %v", err)
		}
		bounds = setupRect{left: topLeft.x, top: topLeft.y, right: bottomRight.x, bottom: bottomRight.y}
		if bounds.left < client.left || bounds.top < client.top || bounds.right > client.right || bounds.bottom > client.bottom {
			t.Fatalf("broker control outside client: %+v in %+v", bounds, client)
		}
		for _, other := range controls {
			if bounds.left < other.right && bounds.right > other.left && bounds.top < other.bottom && bounds.bottom > other.top {
				t.Fatalf("broker controls overlap: %+v and %+v", bounds, other)
			}
		}
		controls = append(controls, bounds)
	}
	if len(controls) != 12 {
		t.Fatalf("visible controls = %d, want 12", len(controls))
	}
	setupPostMessage.Call(hwnd, wmCommand, uintptr(idCancel), 0)
	if err := <-done; err != nil {
		t.Fatalf("close broker dialog: %v", err)
	}
	closed = true
}

func TestSetupNativeCloseCancelsProbe(t *testing.T) {
	canceled := make(chan struct{})
	opts := SetupOptions{
		Initial:        SetupFields{Broker: BrokerFields{Port: 1883}},
		Save:           func(SetupFields) error { t.Error("close invoked Save"); return nil },
		TestConnection: func(ctx context.Context, _ SetupFields) error { <-ctx.Done(); close(canceled); return ctx.Err() },
	}
	ok, err := setupTestDrive(t, opts, func(ctx context.Context, hwnd uintptr) error {
		for index := 0; index < 3; index++ {
			setupTestCommand(hwnd, idOK)
		}
		setupTestClick(hwnd, SetupIDTestConnection)
		setupTestCommand(hwnd, idCancel)
		select {
		case <-canceled:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	if ok || err != nil {
		t.Fatalf("close with pending probe = %v, %v", ok, err)
	}
}

func TestSetupReviewErrorPreventsSave(t *testing.T) {
	dialog := setupTestDialog(t, SetupFields{}, 3)
	dialog.opts.Review = func(SetupFields) (string, error) { return "", errors.New("Review rejected") }
	dialog.opts.Save = func(SetupFields) error { t.Error("review failure invoked Save"); return nil }
	dialog.probeOK = true
	dialog.render()
	dialog.next()
	if dialog.closed || getText(dialog.controls[SetupIDError]) != "Review rejected" {
		t.Fatal("review failure did not remain inline")
	}
}

func TestSetupNativeTitleError(t *testing.T) {
	ok, err := ShowSetupDialog(SetupOptions{Title: "invalid\x00title"})
	if ok || err == nil {
		t.Fatalf("invalid title = %v, %v", ok, err)
	}
}
