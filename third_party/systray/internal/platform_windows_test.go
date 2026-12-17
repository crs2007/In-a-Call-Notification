//go:build windows

package internal

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"testing"
	"unsafe"
)

func solidPNG(t *testing.T, c color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 16, 16))
	for i := 0; i < len(img.Pix); i += 4 {
		img.Pix[i], img.Pix[i+1], img.Pix[i+2], img.Pix[i+3] = c.R, c.G, c.B, c.A
	}
	var b bytes.Buffer
	if err := png.Encode(&b, img); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// shownTray adds a real icon to the notification area, skipping where there
// is no shell to take one (e.g. a service session).
func shownTray(t *testing.T) *win32Tray {
	t.Helper()
	tr := NewPlatformTray(&Callbacks{}).(*win32Tray)
	if err := tr.Create(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(tr.Destroy)
	if err := tr.SetIcon(solidPNG(t, color.RGBA{R: 239, A: 255})); err != nil {
		t.Fatal(err)
	}
	if err := tr.SetTooltip("MQTT: disconnected"); err != nil {
		t.Fatal(err)
	}
	if err := tr.Show(); err != nil {
		t.Skipf("no notification area to add an icon to: %v", err)
	}
	return tr
}

// shellHasIcon asks the shell directly whether it holds the tray's icon.
func shellHasIcon(tr *win32Tray) bool {
	nid := notifyIconData{cbSize: uint32(unsafe.Sizeof(notifyIconData{})), hWnd: tr.hwnd, uID: tr.uid}
	ret, _, _ := procShellNotifyIconW.Call(nimModify, uintptr(unsafe.Pointer(&nid)))
	return ret != 0
}

func TestTrayUpdatesReachShellAfterShellChanges(t *testing.T) {
	tests := []struct {
		name  string
		event func(t *testing.T, tr *win32Tray)
	}{
		{
			// Sign-in, DPI and display changes broadcast TaskbarCreated without
			// the shell losing the icon, so the re-add's NIM_ADD fails. That
			// must not stop later updates: it froze the icon and tooltip at
			// "disconnected" while the menu went on to show "connected".
			name: "TaskbarCreated while the shell still has the icon",
			event: func(t *testing.T, tr *win32Tray) {
				trayWndProc(tr.hwnd, taskbarCreatedMsg, 0, 0)
			},
		},
		{
			name: "shell dropped the icon without a broadcast",
			event: func(t *testing.T, tr *win32Tray) {
				nid := notifyIconData{cbSize: uint32(unsafe.Sizeof(notifyIconData{})), hWnd: tr.hwnd, uID: tr.uid}
				if ret, _, _ := procShellNotifyIconW.Call(nimDelete, uintptr(unsafe.Pointer(&nid))); ret == 0 {
					t.Fatal("could not remove the icon behind the tray's back")
				}
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			tr := shownTray(t)
			test.event(t, tr)

			if err := tr.SetIcon(solidPNG(t, color.RGBA{G: 197, A: 255})); err != nil {
				t.Fatalf("icon update after the shell change: %v", err)
			}
			if err := tr.SetTooltip("MQTT: connected"); err != nil {
				t.Fatalf("tooltip update after the shell change: %v", err)
			}
			tr.mu.Lock()
			visible, added := tr.visible, tr.added
			tr.mu.Unlock()
			if !visible || !added {
				t.Fatalf("visible=%v added=%v; updates no longer reach the shell", visible, added)
			}
			if !shellHasIcon(tr) {
				t.Fatal("shell does not hold the icon")
			}
		})
	}
}

func TestHideStopsUpdatesFromReAddingIcon(t *testing.T) {
	tr := shownTray(t)
	if err := tr.Hide(); err != nil {
		t.Fatal(err)
	}
	if err := tr.SetTooltip("after hide"); err != nil {
		t.Fatal(err)
	}
	trayWndProc(tr.hwnd, taskbarCreatedMsg, 0, 0)
	if shellHasIcon(tr) {
		t.Fatal("an update after Hide put the icon back")
	}
}
