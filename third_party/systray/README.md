# Patched systray module

[![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg)](LICENSE)

This is CallMQTT's internal patched copy of
[`github.com/gogpu/systray`](https://github.com/gogpu/systray) v0.3.0.
It supplies tray fixes until they are available upstream; it is not a
separate product.

## Installation

For CallMQTT downloads and setup, see the [project README](../../README.md#installation).
To build from source, install the Go version specified in
[`go.mod`](../../go.mod), then clone the repository:

```sh
git clone https://github.com/crs2007/In-a-Call-Notification.git
cd In-a-Call-Notification
```

## Quick Start

From the repository root on Windows or macOS, build CallMQTT with its tray:

```sh
go build -tags tray ./cmd/callmqtt
```

The root `go.mod` replaces the upstream module with this local copy.

## Local patches

This copy contains three fixes:

- **Windows:** notification icons using `NOTIFYICON_VERSION_4` include
  `NIF_SHOWTIP` when they are added or updated. Without that flag, Windows
  suppresses the standard hover tooltip.
- **Windows:** the tray's callback window is a hidden top-level window, not
  an `HWND_MESSAGE` (message-only) window. Message-only windows never receive
  broadcasts, so the icon was never re-added after explorer.exe restarted
  (`TaskbarCreated`) and the light/dark icon never followed a theme change
  (`WM_SETTINGCHANGE`); the app kept running with no tray icon.
- **macOS** (`internal/platform_darwin.go`): `SetIcon`, `SetTemplateIcon` and
  `SetTooltip` called off the main thread now hand the newest value to the
  main thread (`performSelectorOnMainThread:`, `waitUntilDone:NO`) instead
  of mutating the status item button from the caller's goroutine, which
  AppKit does not allow. Calls on the main thread still apply at once. The
  `NSString`/`NSImage` objects created for the button and for menu item
  updates are released once AppKit holds its own reference; before, every
  tooltip and menu label refresh leaked one string.

Remove the root `replace` directive and this directory after all three fixes
are available in a released upstream version.

## License

This module is available under the [MIT License](LICENSE).
