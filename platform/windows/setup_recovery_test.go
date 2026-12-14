//go:build windows

package windows

import (
	"context"
	"errors"
	"fmt"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	recoveryTestGetWindow = user32.NewProc("GetWindow")
	recoveryTestIsVisible = user32.NewProc("IsWindowVisible")
	recoveryTestGetStyle  = user32.NewProc("GetWindowLongW")
	recoveryTestFindChild = user32.NewProc("FindWindowExW")
)

func recoveryTestConfirmation(title string) uintptr {
	class, _ := windows.UTF16PtrFromString("#32770")
	caption, _ := windows.UTF16PtrFromString(title)
	hwnd, _, _ := setupTestFindWindow.Call(uintptr(unsafe.Pointer(class)), uintptr(unsafe.Pointer(caption)))
	return hwnd
}

func recoveryTestDrive(t *testing.T, canReset, canBackup bool, drive func(context.Context, uintptr, string) error) SetupRecoveryAction {
	t.Helper()
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	title := fmt.Sprintf("Recovery Test %s %d %d", t.Name(), os.Getpid(), setupGeneration.Add(1))
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	done := make(chan error, 1)
	var shown uintptr
	go func() {
		class, _ := windows.UTF16PtrFromString(SetupRecoveryWindowClass)
		caption, _ := windows.UTF16PtrFromString(title)
		var hwnd uintptr
		err := setupTestWait(ctx, func() bool {
			hwnd, _, _ = setupTestFindWindow.Call(uintptr(unsafe.Pointer(class)), uintptr(unsafe.Pointer(caption)))
			visible, _, _ := recoveryTestIsVisible.Call(hwnd)
			return hwnd != 0 && visible != 0 && setupTestItem(hwnd, recoveryIDCancel) != 0
		})
		if err == nil {
			for _, kind := range []uintptr{0, 1} {
				icon, _, _ := setupSendMessage.Call(hwnd, 0x007f, kind, 0)
				if icon == 0 {
					err = errors.New("recovery window icon missing")
					break
				}
			}
		}
		if err == nil {
			err = drive(ctx, hwnd, title)
		}
		if err != nil && hwnd != 0 {
			if confirmation := recoveryTestConfirmation(title); confirmation != 0 {
				setupSendMessage.Call(confirmation, wmCommand, 7, 0)
			}
			setupPostMessage.Call(hwnd, wmClose, 0, 0)
		}
		shown = hwnd
		done <- err
	}()
	action, err := ShowSetupRecovery(title, `C:\config\callmqtt.yaml`, "yaml: line 12: unexpected value\nAdvanced configuration rejected", canReset, canBackup, setupTestIcon(t))
	if err != nil {
		cancel()
	}
	if driveErr := <-done; driveErr != nil {
		t.Fatalf("native driver: %v (dialog error: %v)", driveErr, err)
	}
	if err != nil {
		t.Fatal(err)
	}
	if _, exists := recoveryRegistry.Load(shown); exists {
		t.Error("recovery instance was not removed")
	}
	if _, exists := setupRegistry.Load(shown); exists {
		t.Error("recovery used the wizard registry")
	}
	var message msgT
	if ret, _, _ := setupTestPeekMessage.Call(uintptr(unsafe.Pointer(&message)), 0, 0x0012, 0x0012, 1); ret != 0 {
		t.Error("recovery leaked WM_QUIT into the caller's message loop")
	}
	return action
}

func TestSetupRecoveryNativeActions(t *testing.T) {
	for _, test := range []struct {
		name string
		id   int
		want SetupRecoveryAction
	}{
		{"Cancel", recoveryIDCancel, SetupRecoveryCancel},
		{"Retry", recoveryIDRetry, SetupRecoveryRetry},
		{"Open", recoveryIDOpen, SetupRecoveryOpen},
		{"Close", 0, SetupRecoveryCancel},
		{"Escape", -1, SetupRecoveryCancel},
	} {
		t.Run(test.name, func(t *testing.T) {
			action := recoveryTestDrive(t, true, true, func(ctx context.Context, hwnd uintptr, title string) error {
				if getText(setupTestItem(hwnd, recoveryIDPath)) != `C:\config\callmqtt.yaml` || getText(setupTestItem(hwnd, recoveryIDProblem)) != "yaml: line 12: unexpected value\r\nAdvanced configuration rejected" {
					return errors.New("path or parse problem missing")
				}
				for _, id := range []int{recoveryIDPath, recoveryIDProblem} {
					styleIndex := int32(-16)
					style, _, _ := recoveryTestGetStyle.Call(setupTestItem(hwnd, id), uintptr(styleIndex))
					if style&0x00200804 != 0x00200804 {
						return errors.New("text control is not read-only multiline with a scrollbar")
					}
				}
				switch test.id {
				case 0:
					setupPostMessage.Call(hwnd, wmClose, 0, 0)
				case -1:
					setupPostMessage.Call(hwnd, 0x0100, 0x1b, 0)
				default:
					setupTestClick(hwnd, test.id)
				}
				return nil
			})
			if action != test.want {
				t.Fatalf("action = %v, want %v", action, test.want)
			}
		})
	}
}

func TestSetupRecoveryNativeDisabledChoices(t *testing.T) {
	action := recoveryTestDrive(t, false, false, func(ctx context.Context, hwnd uintptr, title string) error {
		for _, id := range []int{recoveryIDReset, recoveryIDBackup} {
			if enabled, _, _ := setupTestIsEnabled.Call(setupTestItem(hwnd, id)); enabled != 0 {
				return fmt.Errorf("destructive button %d enabled", id)
			}
			setupTestClick(hwnd, id)
			setupPostMessage.Call(hwnd, wmCommand, uintptr(id), 0)
		}
		setupPostMessage.Call(hwnd, wmCommand, recoveryIDRetry, 0)
		return setupTestWait(ctx, func() bool {
			visible, _, _ := recoveryTestIsVisible.Call(hwnd)
			return visible == 0
		})
	})
	if action != SetupRecoveryRetry {
		t.Fatalf("disabled choices returned action %v", action)
	}
}

func TestSetupRecoveryNativeConfirmation(t *testing.T) {
	for _, test := range []struct {
		name string
		id   int
		want SetupRecoveryAction
	}{
		{"Reset", recoveryIDReset, SetupRecoveryReset},
		{"Backup", recoveryIDBackup, SetupRecoveryBackup},
	} {
		t.Run(test.name, func(t *testing.T) {
			action := recoveryTestDrive(t, test.id == recoveryIDReset, test.id == recoveryIDBackup, func(ctx context.Context, hwnd uintptr, title string) error {
				for _, answer := range []int{7, 6} {
					setupPostMessage.Call(hwnd, wmCommand, uintptr(test.id), 0)
					var confirmation uintptr
					if err := setupTestWait(ctx, func() bool {
						confirmation = recoveryTestConfirmation(title)
						return confirmation != 0 && setupTestItem(confirmation, answer) != 0
					}); err != nil {
						return err
					}
					owner, _, _ := recoveryTestGetWindow.Call(confirmation, 4)
					if owner != hwnd {
						return errors.New("confirmation is not owned by recovery")
					}
					textClass, _ := windows.UTF16PtrFromString("STATIC")
					var observed []string
					if err := setupTestWait(ctx, func() bool {
						observed = nil
						var child uintptr
						for {
							child, _, _ = recoveryTestFindChild.Call(confirmation, child, uintptr(unsafe.Pointer(textClass)), 0)
							if child == 0 {
								return false
							}
							text := getText(child)
							observed = append(observed, text)
							if strings.Join(strings.Fields(text), " ") == recoveryConfirmation {
								return true
							}
						}
					}); err != nil {
						return fmt.Errorf("confirmation warning missing: %q: %w", observed, err)
					}
					setupTestCommand(confirmation, answer)
					if answer == 7 {
						if err := setupTestWait(ctx, func() bool {
							enabled, _, _ := setupTestIsEnabled.Call(hwnd)
							return recoveryTestConfirmation(title) == 0 && enabled != 0
						}); err != nil {
							return err
						}
					}
				}
				return nil
			})
			if action != test.want {
				t.Fatalf("confirmed action = %v, want %v", action, test.want)
			}
		})
	}
}

func TestSetupRecoveryIndependentInstancesWithoutLoop(t *testing.T) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if err := registerRecoveryClass(); err != nil {
		t.Fatal(err)
	}
	class, _ := windows.UTF16PtrFromString(SetupRecoveryWindowClass)
	instance, _, _ := procGetModuleHandleW.Call(0)
	var dialogs []*recoveryDialog
	defer func() {
		for _, dialog := range dialogs {
			dialog.closeRecovery()
			recoveryRegistry.Delete(dialog.hwnd)
		}
	}()
	for index := 0; index < 2; index++ {
		hwnd, _, err := procCreateWindowExW.Call(0, uintptr(unsafe.Pointer(class)), 0, wsCaption|wsSysMenu, 0, 0, 620, 400, 0, 0, instance, 0)
		if hwnd == 0 {
			t.Fatalf("create test recovery: %v", err)
		}
		dialog := &recoveryDialog{setupDialog: setupDialog{hwnd: hwnd, threadID: windows.GetCurrentThreadId()}}
		dialogs = append(dialogs, dialog)
		recoveryRegistry.Store(hwnd, dialog)
	}
	setupTestCommand(dialogs[0].hwnd, recoveryIDRetry)
	if !dialogs[0].closed || dialogs[0].action != SetupRecoveryRetry || dialogs[1].closed {
		t.Fatal("first recovery command affected another instance")
	}
	setupTestCommand(dialogs[1].hwnd, recoveryIDCancel)
	if !dialogs[1].closed || dialogs[1].action != SetupRecoveryCancel {
		t.Fatal("second recovery did not cancel independently")
	}
	for _, dialog := range dialogs {
		if dialog.nativeError != nil {
			t.Fatal(dialog.nativeError)
		}
	}
	var message msgT
	if ret, _, _ := setupTestPeekMessage.Call(uintptr(unsafe.Pointer(&message)), 0, 0x0012, 0x0012, 1); ret != 0 {
		t.Error("closing without a recovery message loop posted WM_QUIT")
	}
}

func TestOpenSetupConfigErrors(t *testing.T) {
	if err := OpenSetupConfig(""); !errors.Is(err, windows.ERROR_INVALID_PARAMETER) {
		t.Fatalf("empty path error = %v", err)
	}
	if err := OpenSetupConfig("invalid\x00path"); err == nil {
		t.Fatal("embedded NUL accepted")
	}
	for _, test := range []struct {
		code uintptr
		want error
	}{
		{0, windows.ERROR_NOT_ENOUGH_MEMORY},
		{2, windows.ERROR_FILE_NOT_FOUND},
		{3, windows.ERROR_PATH_NOT_FOUND},
		{5, windows.ERROR_ACCESS_DENIED},
		{26, windows.ERROR_SHARING_VIOLATION},
		{31, windows.ERROR_NO_ASSOCIATION},
		{32, windows.ERROR_DLL_NOT_FOUND},
	} {
		if err := recoveryShellError(test.code); !errors.Is(err, test.want) {
			t.Errorf("ShellExecute code %d: %v, want %v", test.code, err, test.want)
		}
	}
}
