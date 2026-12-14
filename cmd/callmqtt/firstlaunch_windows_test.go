//go:build windows

package main

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"github.com/crs2007/callmqtt/internal/config"
	"github.com/crs2007/callmqtt/internal/network"
	platformwindows "github.com/crs2007/callmqtt/platform/windows"
	"golang.org/x/sys/windows"
)

func TestFirstLaunchPackagedGUI(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and launches the tray exe; skipped under -short")
	}
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Skip("go is not on PATH")
	}

	dir := t.TempDir()
	exe := filepath.Join(dir, "callmqtt.exe")
	build := exec.Command(goBin, "build", "-mod=readonly", "-tags", "tray", "-trimpath", "-ldflags", "-s -w -H=windowsgui", "-o", exe, ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build tray exe: %v\n%s", err, out)
	}

	t.Run("cancel", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "AppData", "callmqtt", "config.yaml")
		child := firstLaunchStart(t, exe, path)
		hwnd := child.waitWindow(t, platformwindows.SetupWindowClass, appTitle)
		firstLaunchWaitControl(t, child, hwnd, platformwindows.SetupIDHost)
		if !firstLaunchHasStatic(hwnd, path) {
			t.Fatalf("wizard has no static naming config path %q", path)
		}
		firstLaunchWaitControl(t, child, hwnd, platformwindows.SetupIDCancel)
		for _, kind := range []uintptr{0, 1} {
			if icon := firstLaunchSend(t, hwnd, 0x007f, kind, 0); icon == 0 {
				t.Fatalf("packaged setup window has no icon of kind %d", kind)
			}
		}
		firstLaunchScreenshot(t, hwnd)
		firstLaunchClick(t, child, hwnd, platformwindows.SetupIDCancel)
		child.waitExit(t)
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("cancel wrote config: %v", err)
		}
	})
	t.Run("save and relaunch", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "AppData", "callmqtt", "config.yaml")
		firstLaunchComplete(t, exe, path, false)
		child := firstLaunchStart(t, exe, path)
		tray := child.waitWindow(t, "GoGPUSystrayMsg", "")
		if findFirstLaunchWindow(child.proc.Pid, platformwindows.SetupWindowClass, appTitle) != 0 {
			t.Fatal("valid config reopened setup")
		}
		// Only top-level windows receive TaskbarCreated, the broadcast that
		// lets the icon come back after explorer.exe restarts.
		if parent, _, _ := procGetAncestor.Call(tray, gaParent); parent != firstLaunchDesktop() {
			t.Fatal("tray window is not top-level, so its icon is lost when explorer.exe restarts")
		}
		child.assertAlive(t)
		postMessage(tray, wmClose)
		child.waitExit(t)
	})
	t.Run("repair preserves YAML and password reference", func(t *testing.T) {
		t.Setenv("FIRSTLAUNCH_PASSWORD", "secret-never-save-expanded")
		path := filepath.Join(t.TempDir(), "config.yaml")
		if err := os.WriteFile(path, []byte("mqtt:\n  host: ''\n  password: ${FIRSTLAUNCH_PASSWORD}\nallowed_networks: []\ncustom: {value: keep}\n"), 0600); err != nil {
			t.Fatal(err)
		}
		firstLaunchComplete(t, exe, path, true)
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{"custom: {value: keep}", "${FIRSTLAUNCH_PASSWORD}"} {
			if !strings.Contains(string(raw), want) {
				t.Errorf("repair lost %q", want)
			}
		}
		if strings.Contains(string(raw), os.Getenv("FIRSTLAUNCH_PASSWORD")) {
			t.Fatal("repair saved expanded password")
		}
	})
}

type firstLaunchProcess struct {
	proc   *os.Process
	exited chan struct{}
	state  *os.ProcessState
}

func firstLaunchStart(t *testing.T, exe, path string) *firstLaunchProcess {
	t.Helper()
	child := &firstLaunchProcess{proc: startWithoutStdHandles(t, exe, "--config", path), exited: make(chan struct{})}
	go func() {
		child.state, _ = child.proc.Wait()
		close(child.exited)
	}()
	t.Cleanup(func() {
		select {
		case <-child.exited:
		default:
			_ = child.proc.Kill()
			select {
			case <-child.exited:
			case <-time.After(10 * time.Second):
				t.Error("killed packaged process did not exit")
			}
		}
	})
	return child
}

func (child *firstLaunchProcess) assertAlive(t *testing.T) {
	t.Helper()
	select {
	case <-child.exited:
		t.Fatalf("packaged process exited unexpectedly: %v", child.state)
	default:
	}
}

func (child *firstLaunchProcess) waitExit(t *testing.T) {
	t.Helper()
	select {
	case <-child.exited:
		if child.state == nil || child.state.ExitCode() != 0 {
			t.Fatalf("packaged exit: %v, want 0", child.state)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("packaged process did not exit within 10s")
	}
}

func firstLaunchWait(t *testing.T, child *firstLaunchProcess, what string, ready func() bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		child.assertAlive(t)
		if ready() {
			return
		}
		select {
		case <-child.exited:
			t.Fatalf("process exited waiting for %s: %v", what, child.state)
		case <-time.After(25 * time.Millisecond):
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

func (child *firstLaunchProcess) waitWindow(t *testing.T, class, title string) uintptr {
	t.Helper()
	var hwnd uintptr
	firstLaunchWait(t, child, class, func() bool {
		hwnd = findFirstLaunchWindow(child.proc.Pid, class, title)
		return hwnd != 0
	})
	return hwnd
}

func firstLaunchComplete(t *testing.T, exe, path string, repair bool) {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	infos, err := (network.LocalChecker{}).Current(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	matcher, err := network.NewMatcher([]config.NetworkRule{{Name: "Home", CIDRs: []string{"192.168.222.0/24"}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, approved := matcher.MatchAny(infos); approved {
		t.Skip("fixture subnet is local; cannot guarantee offline, unapproved startup")
	}
	child := firstLaunchStart(t, exe, path)
	hwnd := child.waitWindow(t, platformwindows.SetupWindowClass, appTitle)
	firstLaunchWaitControl(t, child, hwnd, platformwindows.SetupIDHost)
	firstLaunchScreenshot(t, hwnd)
	if repair {
		if firstLaunchText(hwnd, platformwindows.SetupIDPasswordReference) != "${FIRSTLAUNCH_PASSWORD}" ||
			firstLaunchSend(t, firstLaunchControl(hwnd, platformwindows.SetupIDUsePasswordReference), 0x00f0, 0, 0) != 1 {
			t.Fatal("repair did not initialize the password reference")
		}
	}
	firstLaunchSet(t, hwnd, platformwindows.SetupIDHost, "")
	firstLaunchClick(t, child, hwnd, platformwindows.SetupIDNext)
	firstLaunchWait(t, child, "invalid host error", func() bool { return firstLaunchText(hwnd, platformwindows.SetupIDError) != "" })
	if firstLaunchControl(hwnd, platformwindows.SetupIDHost) == 0 || firstLaunchControl(hwnd, platformwindows.SetupIDManualName) != 0 {
		t.Fatal("invalid host advanced beyond broker page")
	}
	firstLaunchSet(t, hwnd, platformwindows.SetupIDHost, "127.0.0.1")
	firstLaunchSet(t, hwnd, platformwindows.SetupIDPort, fmt.Sprint(port))
	firstLaunchClick(t, child, hwnd, platformwindows.SetupIDNext)
	firstLaunchWaitControl(t, child, hwnd, platformwindows.SetupIDManualName)
	firstLaunchScreenshot(t, hwnd)
	firstLaunchClick(t, child, hwnd, platformwindows.SetupIDBack)
	firstLaunchWaitControl(t, child, hwnd, platformwindows.SetupIDHost)
	if firstLaunchText(hwnd, platformwindows.SetupIDHost) != "127.0.0.1" || firstLaunchText(hwnd, platformwindows.SetupIDPort) != fmt.Sprint(port) {
		t.Fatal("Back lost broker fields")
	}
	firstLaunchClick(t, child, hwnd, platformwindows.SetupIDNext)
	firstLaunchWaitControl(t, child, hwnd, platformwindows.SetupIDManualName)
	firstLaunchSet(t, hwnd, platformwindows.SetupIDManualName, "Home")
	firstLaunchSet(t, hwnd, platformwindows.SetupIDManualCIDR, "192.168.222.0/24")
	firstLaunchClick(t, child, hwnd, platformwindows.SetupIDAddNetwork)
	firstLaunchClick(t, child, hwnd, platformwindows.SetupIDNext)
	firstLaunchWaitControl(t, child, hwnd, platformwindows.SetupIDTeams)
	firstLaunchScreenshot(t, hwnd)
	firstLaunchClick(t, child, hwnd, platformwindows.SetupIDNext)
	firstLaunchWaitControl(t, child, hwnd, platformwindows.SetupIDSkipTest)
	firstLaunchClick(t, child, hwnd, platformwindows.SetupIDSkipTest)
	if firstLaunchSend(t, firstLaunchControl(hwnd, platformwindows.SetupIDSkipTest), 0x00f0, 0, 0) != 1 {
		t.Fatal("skip test checkbox was not checked")
	}
	firstLaunchScreenshot(t, hwnd)
	firstLaunchClick(t, child, hwnd, platformwindows.SetupIDNext)
	tray := child.waitWindow(t, "GoGPUSystrayMsg", "")
	if findFirstLaunchWindow(child.proc.Pid, platformwindows.SetupWindowClass, appTitle) != 0 {
		t.Fatal("saved wizard stayed open")
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatalf("saved config is invalid: %v", err)
	}
	if cfg.MQTT.Host != "127.0.0.1" || cfg.MQTT.Port != port || len(cfg.AllowedNetworks) != 1 || cfg.AllowedNetworks[0].Name != "Home" || len(cfg.AllowedNetworks[0].CIDRs) != 1 || cfg.AllowedNetworks[0].CIDRs[0] != "192.168.222.0/24" {
		t.Fatal("saved config did not retain broker and manual network")
	}
	if repair && cfg.MQTT.Password != os.Getenv("FIRSTLAUNCH_PASSWORD") {
		t.Fatal("saved password reference does not resolve")
	}
	child.assertAlive(t)
	postMessage(tray, wmClose)
	child.waitExit(t)
}

func firstLaunchControl(hwnd uintptr, id int) uintptr {
	control, _, _ := firstLaunchGetDlgItem.Call(hwnd, uintptr(id))
	return control
}

func firstLaunchWaitControl(t *testing.T, child *firstLaunchProcess, hwnd uintptr, id int) {
	t.Helper()
	firstLaunchWait(t, child, fmt.Sprintf("control %d", id), func() bool {
		var owner uint32
		procGetWindowThreadProcessId.Call(hwnd, uintptr(unsafe.Pointer(&owner)))
		return int(owner) == child.proc.Pid && firstLaunchControl(hwnd, id) != 0 && firstLaunchControl(hwnd, platformwindows.SetupIDNext) != 0
	})
}

func firstLaunchSend(t *testing.T, hwnd uintptr, msg uint32, word, data uintptr) uintptr {
	t.Helper()
	if hwnd == 0 {
		t.Fatal("missing native control")
	}
	var result uintptr
	ok, _, err := firstLaunchSendTimeout.Call(hwnd, uintptr(msg), word, data, 0x0002, 5000, uintptr(unsafe.Pointer(&result)))
	if ok == 0 {
		t.Fatalf("native message %#x failed: %v", msg, err)
	}
	return result
}

func firstLaunchClick(t *testing.T, child *firstLaunchProcess, hwnd uintptr, id int) {
	t.Helper()
	firstLaunchWaitControl(t, child, hwnd, id)
	if id == platformwindows.SetupIDSkipTest {
		firstLaunchSend(t, firstLaunchControl(hwnd, id), 0x00f5, 0, 0)
	} else {
		firstLaunchSend(t, hwnd, 0x0111, uintptr(id), 0)
	}
}

func firstLaunchSet(t *testing.T, hwnd uintptr, id int, text string) {
	t.Helper()
	value := windows.StringToUTF16Ptr(text)
	firstLaunchSend(t, firstLaunchControl(hwnd, id), 0x000c, 0, uintptr(unsafe.Pointer(value)))
}

func firstLaunchText(hwnd uintptr, id int) string {
	buf := make([]uint16, 4096)
	n, _, _ := procGetDlgItemTextW.Call(hwnd, uintptr(id), uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
	return windows.UTF16ToString(buf[:n])
}

func firstLaunchHasStatic(hwnd uintptr, text string) bool {
	class := windows.StringToUTF16Ptr("STATIC")
	name := windows.StringToUTF16Ptr(text)
	control, _, _ := procFindWindowExW.Call(hwnd, 0, uintptr(unsafe.Pointer(class)), uintptr(unsafe.Pointer(name)))
	return control != 0
}

func firstLaunchScreenshot(t *testing.T, hwnd uintptr) {
	t.Helper()
	path := os.Getenv("CALLMQTT_SETUP_SCREENSHOT")
	if path == "" {
		return
	}
	step := 0
	if _, err := fmt.Sscanf(firstLaunchText(hwnd, platformwindows.SetupIDStep), "STEP %d OF 4", &step); err != nil {
		t.Fatalf("read wizard step for screenshot: %v", err)
	}
	backEnabled, nextEnabled := step > 1, step < 4
	if step == 4 {
		nextEnabled = firstLaunchSend(t, firstLaunchControl(hwnd, platformwindows.SetupIDSkipTest), 0x00f0, 0, 0) == 1
	}
	expectedButtons := fmt.Sprintf("$expectedButtons = @{ 3 = $%t; 1 = $%t; 2 = $true }\n", backEnabled, nextEnabled)
	script := `Add-Type -AssemblyName System.Drawing
Add-Type @'
using System;
using System.Runtime.InteropServices;
public class SetupCapture {
 [StructLayout(LayoutKind.Sequential)] public struct Rect { public int Left, Top, Right, Bottom; }
 [StructLayout(LayoutKind.Sequential)] public struct Point { public int X, Y; }
 [DllImport("user32.dll")] public static extern bool GetWindowRect(IntPtr hwnd, out Rect rect);
 [DllImport("user32.dll")] public static extern bool GetClientRect(IntPtr hwnd, out Rect rect);
 [DllImport("user32.dll")] public static extern bool ClientToScreen(IntPtr hwnd, ref Point point);
 [DllImport("user32.dll")] public static extern IntPtr GetDlgItem(IntPtr hwnd, int id);
 [DllImport("user32.dll")] public static extern bool IsWindowVisible(IntPtr hwnd);
 [DllImport("user32.dll")] public static extern bool IsWindowEnabled(IntPtr hwnd);
 [DllImport("user32.dll")] public static extern IntPtr GetWindow(IntPtr hwnd, uint command);
 [DllImport("user32.dll")] public static extern IntPtr GetForegroundWindow();
 [DllImport("user32.dll")] public static extern uint GetWindowThreadProcessId(IntPtr hwnd, IntPtr pid);
 [DllImport("kernel32.dll")] public static extern uint GetCurrentThreadId();
 [DllImport("user32.dll")] public static extern bool AttachThreadInput(uint from, uint to, bool attach);
 [DllImport("user32.dll")] public static extern bool ShowWindow(IntPtr hwnd, int command);
 [DllImport("user32.dll")] public static extern bool BringWindowToTop(IntPtr hwnd);
 [DllImport("user32.dll")] public static extern bool SetForegroundWindow(IntPtr hwnd);
 [DllImport("user32.dll")] public static extern IntPtr SetThreadDpiAwarenessContext(IntPtr context);
 [DllImport("user32.dll")] public static extern uint GetDpiForWindow(IntPtr hwnd);
 [DllImport("user32.dll")] public static extern bool RedrawWindow(IntPtr hwnd, IntPtr rect, IntPtr region, uint flags);
 [DllImport("dwmapi.dll")] public static extern int DwmFlush();
}
'@
$hwnd = [IntPtr]::new(` + fmt.Sprint(hwnd) + `)
` + expectedButtons + `
[void][SetupCapture]::SetThreadDpiAwarenessContext([IntPtr]::new(-4))
$thread = [SetupCapture]::GetCurrentThreadId()
$foregroundThread = [SetupCapture]::GetWindowThreadProcessId([SetupCapture]::GetForegroundWindow(), [IntPtr]::Zero)
$attached = [SetupCapture]::AttachThreadInput($thread, $foregroundThread, $true)
try {
 [void][SetupCapture]::ShowWindow($hwnd, 5)
 [void][SetupCapture]::BringWindowToTop($hwnd)
 [void][SetupCapture]::SetForegroundWindow($hwnd)
} finally {
 if ($attached) { [void][SetupCapture]::AttachThreadInput($thread, $foregroundThread, $false) }
}
$deadline = [Diagnostics.Stopwatch]::StartNew()
while ([SetupCapture]::GetForegroundWindow() -ne $hwnd) {
 if ($deadline.Elapsed.TotalSeconds -gt 5) { throw 'Setup window did not become foreground' }
 [void][Threading.Thread]::Yield()
}
[void][SetupCapture]::RedrawWindow($hwnd, [IntPtr]::Zero, [IntPtr]::Zero, 0x185)
[void][SetupCapture]::DwmFlush()
$rect = New-Object SetupCapture+Rect
if (-not [SetupCapture]::GetWindowRect($hwnd, [ref]$rect)) { throw 'GetWindowRect failed' }
$client = New-Object SetupCapture+Rect
$origin = New-Object SetupCapture+Point
if (-not [SetupCapture]::GetClientRect($hwnd, [ref]$client) -or
	-not [SetupCapture]::ClientToScreen($hwnd, [ref]$origin)) { throw 'Get client bounds failed' }
$controls = @()
for ($control = [SetupCapture]::GetWindow($hwnd, 5); $control -ne [IntPtr]::Zero; $control = [SetupCapture]::GetWindow($control, 2)) {
 if (-not [SetupCapture]::IsWindowVisible($control)) { continue }
 $bounds = New-Object SetupCapture+Rect
 if (-not [SetupCapture]::GetWindowRect($control, [ref]$bounds)) { throw 'Get control bounds failed' }
 if ($bounds.Left -lt $origin.X -or $bounds.Top -lt $origin.Y -or
	 $bounds.Right -gt ($origin.X + $client.Right) -or $bounds.Bottom -gt ($origin.Y + $client.Bottom)) {
  throw ('Control outside client area: ' + $control)
 }
 $area = [Drawing.Rectangle]::FromLTRB($bounds.Left, $bounds.Top, $bounds.Right, $bounds.Bottom)
 foreach ($other in $controls) {
  if ($area.IntersectsWith($other)) { throw ('Visible controls overlap: ' + $area + ' and ' + $other) }
 }
 $controls += $area
}
$bitmap = New-Object System.Drawing.Bitmap ($rect.Right-$rect.Left), ($rect.Bottom-$rect.Top)
$graphics = [System.Drawing.Graphics]::FromImage($bitmap)
try {
 $graphics.CopyFromScreen($rect.Left, $rect.Top, 0, 0, $bitmap.Size, [Drawing.CopyPixelOperation]::SourceCopy)
 $bitmap.Save($env:CALLMQTT_SETUP_SCREENSHOT, [System.Drawing.Imaging.ImageFormat]::Png)
 foreach ($id in @(3, 1, 2)) {
  $control = [SetupCapture]::GetDlgItem($hwnd, $id)
  if ($control -eq [IntPtr]::Zero -or -not [SetupCapture]::IsWindowVisible($control)) { throw ('Button not visible: ' + $id) }
  $enabled = [SetupCapture]::IsWindowEnabled($control)
	if ($enabled -ne $expectedButtons[$id]) { throw ('Unexpected button enabled state: ' + $id) }
  $bounds = New-Object SetupCapture+Rect
  if (-not [SetupCapture]::GetWindowRect($control, [ref]$bounds)) { throw 'Get button bounds failed' }
  $min = 255
  $max = 0
  for ($pixelY = $bounds.Top + 4; $pixelY -lt $bounds.Bottom - 4; $pixelY++) {
   for ($pixelX = $bounds.Left + 4; $pixelX -lt $bounds.Right - 4; $pixelX++) {
	$color = $bitmap.GetPixel($pixelX - $rect.Left, $pixelY - $rect.Top)
	$min = [Math]::Min($min, $color.R)
	$max = [Math]::Max($max, $color.R)
   }
  }
  if (($max - $min) -lt 40) { throw ('Button has no painted label: ' + $id) }
  Write-Output ('Button={0} Visible=True Enabled={1} Rect={2},{3},{4},{5} PixelContrast={6}' -f $id, $enabled, $bounds.Left, $bounds.Top, $bounds.Right, $bounds.Bottom, ($max - $min))
 }
} finally { $graphics.Dispose(); $bitmap.Dispose() }
Write-Output ('VisibleControls=' + $controls.Count + '; no overlaps; client=' + $client.Right + 'x' + $client.Bottom)
Write-Output ('DPI=' + [SetupCapture]::GetDpiForWindow($hwnd))
`
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "powershell.exe", "-NoProfile", "-NonInteractive", "-Command", script).CombinedOutput()
	if err != nil {
		t.Fatalf("requested screenshot failed: %v: %s", err, out)
	}
	t.Logf("wizard screenshot: %s; %s", path, strings.TrimSpace(string(out)))
}

// startWithoutStdHandles starts exe the way Explorer, the Start menu or a
// login entry does: with no stdin, stdout or stderr. exec.Command would
// quietly hand the child NUL for each instead, and a write to NUL succeeds,
// so the fallback under test would never trigger.
func startWithoutStdHandles(t *testing.T, exe string, args ...string) *os.Process {
	t.Helper()
	pid, handle, err := syscall.StartProcess(exe, append([]string{exe}, args...), &syscall.ProcAttr{
		Files: []uintptr{0, 0, 0},
		Env:   os.Environ(),
	})
	if err != nil {
		t.Fatalf("start %s: %v", exe, err)
	}
	syscall.CloseHandle(syscall.Handle(handle))
	proc, err := os.FindProcess(pid)
	if err != nil {
		t.Fatalf("find process %d: %v", pid, err)
	}
	return proc
}

// waitForDialog polls for a MessageBox (window class #32770) titled appTitle
// owned by pid, failing the test if the process exits or 20s pass first.
func waitForDialog(t *testing.T, pid int, exited <-chan struct{}) uintptr {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		if hwnd := findDialog(pid, appTitle); hwnd != 0 {
			return hwnd
		}
		select {
		case <-exited:
			t.Fatalf("process exited without showing a %q dialog: a missing config made the packaged GUI build fail invisibly", appTitle)
		case <-time.After(100 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			t.Fatalf("no %q dialog appeared within 20s", appTitle)
		}
	}
}

// --- Win32 plumbing, test-only ------------------------------------------

var (
	user32                       = windows.NewLazySystemDLL("user32.dll")
	procFindWindowExW            = user32.NewProc("FindWindowExW")
	procGetWindowThreadProcessId = user32.NewProc("GetWindowThreadProcessId")
	procGetDlgItemTextW          = user32.NewProc("GetDlgItemTextW")
	procPostMessageW             = user32.NewProc("PostMessageW")
	procGetAncestor              = user32.NewProc("GetAncestor")
	procGetDesktopWindow         = user32.NewProc("GetDesktopWindow")
	firstLaunchGetDlgItem        = user32.NewProc("GetDlgItem")
	firstLaunchSendTimeout       = user32.NewProc("SendMessageTimeoutW")
)

const (
	dialogClass  = "#32770" // the class every MessageBox window has
	staticTextID = 0xFFFF   // control id MessageBox gives its text
	wmClose      = 0x0010
	gaParent     = 1
)

func firstLaunchDesktop() uintptr {
	hwnd, _, _ := procGetDesktopWindow.Call()
	return hwnd
}

// findDialog returns the first top-level dialog titled title that belongs to
// pid, or 0. The pid check keeps a developer's own running copy of the app,
// or a second test process, from being mistaken for the one under test.
func findDialog(pid int, title string) uintptr {
	return findFirstLaunchWindow(pid, dialogClass, title)
}

func findFirstLaunchWindow(pid int, className, title string) uintptr {
	class := windows.StringToUTF16Ptr(className)
	var name *uint16
	if title != "" {
		name = windows.StringToUTF16Ptr(title)
	}
	var hwnd uintptr
	for {
		hwnd, _, _ = procFindWindowExW.Call(0, hwnd, uintptr(unsafe.Pointer(class)), uintptr(unsafe.Pointer(name)))
		if hwnd == 0 {
			return 0
		}
		var owner uint32
		procGetWindowThreadProcessId.Call(hwnd, uintptr(unsafe.Pointer(&owner)))
		if int(owner) == pid {
			return hwnd
		}
	}
}

func dialogText(hwnd uintptr) string {
	buf := make([]uint16, 4096)
	n, _, _ := procGetDlgItemTextW.Call(hwnd, staticTextID, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
	return windows.UTF16ToString(buf[:n])
}

func postMessage(hwnd uintptr, msg uint32) {
	procPostMessageW.Call(hwnd, uintptr(msg), 0, 0)
}
