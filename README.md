# In a Call Notification

[![CI](https://img.shields.io/github/actions/workflow/status/crs2007/In-a-Call-Notification/ci.yml?branch=main&label=CI)](https://github.com/crs2007/In-a-Call-Notification/actions/workflows/ci.yml)
[![Latest release](https://img.shields.io/github/v/release/crs2007/In-a-Call-Notification?include_prereleases)](https://github.com/crs2007/In-a-Call-Notification/releases/latest)
[![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg)](LICENSE)

[![Home Assistant](https://img.shields.io/badge/Home_Assistant-MQTT_Discovery-41BDF5?logo=homeassistant&logoColor=white)](#home-assistant-integration)
[![MQTT](https://img.shields.io/badge/MQTT-v5-660066?logo=mqtt&logoColor=white)](https://www.home-assistant.io/integrations/mqtt/)
[![Windows](https://img.shields.io/badge/Windows-10%20%2F%2011-0078D4)](#installation)
[![macOS](https://img.shields.io/badge/macOS-13%2B%20(alpha)-000000?logo=apple&logoColor=white)](#installation)
[![Go](https://img.shields.io/github/go-mod/go-version/crs2007/In-a-Call-Notification?logo=go&logoColor=white)](go.mod)

Detect when you're in a Zoom, Microsoft Teams, Slack or Google Meet call — and
publish that state to your local MQTT broker, so Home Assistant can turn on a
"do not disturb" light for exactly as long as the call lasts.

Runs on Windows 10/11 and macOS 13+.

On Windows, Microsoft Teams detection has been confirmed against a real live
call (see [docs/TASKS.md](docs/TASKS.md), T38); Zoom and Slack are covered by
recorded fixtures but not yet live-confirmed the same way. Google Meet (in a
browser, no extension needed) is the newest Windows detector; see
[Google Meet](#google-meet) for how it works and what it cannot tell apart.
**macOS support is
alpha:** the app, menu-bar icon, MQTT, start-at-login and Zoom detection (fixture-backed,
not yet live-confirmed through Home Assistant) are in place, but Teams, Slack and
Google Meet have no macOS rules yet — they need recordings of real calls on a
Mac — so the macOS build does not report Teams, Slack or Meet calls. The [FAQ](#faq--troubleshooting) explains how you can help.

On Windows, Teams also reports incoming and outgoing call attempts as
`ringing`, with a direction attribute, so Home Assistant can alert you before a
call is answered.
The new ringing event timing still needs live validation; see
[Teams ringing detection](#teams-ringing-detection).

## Table of Contents

- [Why](#why)
- [Privacy](#privacy)
- [What Home Assistant sees](#what-home-assistant-sees)
- [Home Assistant Integration](#home-assistant-integration)
- [Teams ringing detection](#teams-ringing-detection)
- [Installation](#installation)
- [Quick Start](#quick-start)
- [Configuration](#configuration)
- [Google Meet](#google-meet)
- [Contributing](#contributing)
- [FAQ / Troubleshooting](#faq--troubleshooting)
- [License](#license)

## Why

There is no vendor-neutral desktop API that says "the user is currently in a
call". In a Call Notification combines several weak local signals — running
processes, window titles, and which app currently holds the microphone — into a
confidence score, debounces it, and publishes a single reliable `active` /
`inactive` state. For Teams, local call events also distinguish the `ringing`
phase before a call connects.

**A false positive is the worst failure mode.** A light that turns red when
you're merely listening to music, or that stays red after the call ended, makes
the whole signal untrustworthy. The detection is tuned to under-trigger rather
than over-trigger.

## Privacy

Everything runs locally. The agent publishes call state, app, confidence,
call direction when known, and device/network metadata. To share recognized
Windows Teams meeting titles, set `publish_meeting_title: true` under `mqtt`
in `config.yaml`. These titles can contain names and may be retained by the
broker or recorded in Home Assistant history. Teams call IDs are used only to
track local events. Raw log lines, call IDs and conversation content stay on
the machine. It publishes nothing at all while off an allowed network.

**Network matching today is by local subnet (CIDR) only.** The config schema
also accepts `ssids`, `bssids` and `gateways` in `allowed_networks`, but no
current platform implementation populates SSID, BSSID or gateway information —
those fields are planned, not shipped, and a rule that relies on them alone
fails config validation. A subnet is not a unique identity: `192.168.1.0/24`
is a common router default that someone else's home or a coffee shop could
plausibly share. Pick a non-default subnet for your home network (change your
router's LAN range from the factory default) so `allowed_networks` actually
distinguishes "home" from "somewhere with the same default subnet". Stronger
identity — matching a specific SSID or gateway MAC/BSSID — is aspirational,
not implemented; see
[SECURITY.md](SECURITY.md#threat-model--known-limitations) for the full
threat model.

**What leaves your PC.** Only the MQTT messages described in
[What Home Assistant sees](#what-home-assistant-sees), sent to the broker you
configured. Nothing goes to any other server.

**macOS permissions.** The macOS build asks for one permission:

- **Screen Recording**, used only to read the *titles* of open windows
  (macOS withholds window titles from apps that lack it). Nothing is
  recorded, captured or stored, and the agent never takes a screenshot. If you
  decline, the agent keeps running and relies on process names and per-app
  microphone evidence alone, which is less accurate. The first time the app
  is opened from Finder it explains this once and then shows the macOS
  prompt; after that, the menu-bar item **Allow window titles (Screen
  Recording)…** opens the right settings pane. macOS applies a grant only
  after the app is quit and reopened.
- **No Microphone permission is needed.** macOS reports which process is
  capturing audio without the agent opening the microphone, so it cannot hear
  anything.
- **No Accessibility permission** is used.

Per-app microphone attribution needs macOS 14.2 or newer. On macOS 13.x and
14.0–14.1 the agent can only tell that *some* app is using the microphone,
not which one. Camera use is only ever known per device, not per app.

## What Home Assistant sees

The agent publishes one retained JSON message to
`desktop-presence/<device_id>/call` whenever the state changes, and re-asserts
it on a heartbeat:

```json
{
  "device": "my-laptop",
  "state": "active",
  "app": "teams",
  "confidence": 0.92,
  "network": "Home",
  "timestamp": "2026-09-15T09:41:07+03:00"
}
```

With MQTT discovery enabled (the default) that becomes a
`binary_sensor.callmqtt_<device_id>_call` entity in Home Assistant — `on`
while `state` is `active`, with `app`, `confidence` and `network` as
attributes — plus an availability topic so the sensor goes `unavailable`
instead of lying if the machine dies mid-call. A second entity,
`sensor.callmqtt_<device_id>_call_status`, exposes `unknown`, `inactive`,
`ringing` or `active`, with `direction: incoming` or `direction: outgoing` when
known. The existing binary sensor stays `off` during ringing, so existing busy
light automations continue to follow answered calls. An opt-in third entity,
`sensor.callmqtt_<device_id>_meeting_title`, shows the Teams meeting title
or the other party's name; see [Meeting titles](#meeting-titles). What to set up on the Home
Assistant side, and an automation to drive a light from it, are in
[Home Assistant Integration](#home-assistant-integration).

On the desktop side the agent lives in the system tray: the menu shows the
current state, the matched network and the broker connection, and lets you
pause detection, allow the current network, edit broker settings, and enable
start-at-login.

## Home Assistant Integration

[![Home Assistant](https://img.shields.io/badge/Home_Assistant-41BDF5?style=flat-square&logo=homeassistant&logoColor=white)](https://www.home-assistant.io/)
[![Mosquitto](https://img.shields.io/badge/Mosquitto_broker-3C5280?style=flat-square&logo=eclipsemosquitto&logoColor=white)](https://www.home-assistant.io/integrations/mqtt/#broker-configuration)
[![MQTT](https://img.shields.io/badge/MQTT_integration-660066?style=flat-square&logo=mqtt&logoColor=white)](https://www.home-assistant.io/integrations/mqtt/)

The agent talks to Home Assistant only through MQTT, so the whole integration
is: a broker, the MQTT integration, and one automation.

### What you need

1. **An MQTT broker** reachable from both the PC (Windows or Mac) and Home Assistant.
   The easiest is the official **Mosquitto broker** add-on: *Settings →
   Add-ons → Add-on Store → Mosquitto broker → Install → Start*. See
   [Broker configuration](https://www.home-assistant.io/integrations/mqtt/#broker-configuration)
   in the Home Assistant docs. Any other broker works too (standalone
   Mosquitto, EMQX, …) as long as it supports MQTT v5, which the agent
   requires — Mosquitto 1.6+ and the add-on both do.

2. **A Home Assistant user for the agent.** The Mosquitto add-on
   authenticates MQTT clients against Home Assistant users, so create one:
   *Settings → People → Users → Add user*. It does not need to be an
   administrator, and "can only log in from the local network" is fine.
   Its username and password go into `mqtt.username` / `mqtt.password`.

3. **The MQTT integration**: *Settings → Devices & services → Add
   Integration → MQTT*. With the add-on installed, Home Assistant discovers
   the broker and offers the connection automatically. Leave *Enable
   discovery* on and the discovery prefix at its default `homeassistant` —
   it must match `mqtt.discovery.prefix` in the agent config.

4. **The agent**, pointed at the broker: `mqtt.host` is the Home Assistant
   machine's IP (port `1883`), the credentials are the user from step 2, and
   at least one `allowed_networks` rule is set — see
   [Quick Start](#quick-start).

### What appears

Once the agent connects it publishes retained discovery messages to
`homeassistant/binary_sensor/<device_id>/call/config` and
`homeassistant/sensor/<device_id>/call_status/config`, and Home Assistant
creates two entities on the same device (three with
`mqtt.publish_meeting_title: true`):

| | |
| --- | --- |
| Device | **In a Call Notification `<device_id>`** (manufacturer *In a Call Notification*, model *Desktop call presence*) |
| Binary sensor | `binary_sensor.callmqtt_<device_id>_call`, device class `sound` — shown as **Detected** / **Clear** |
| Binary state | `on` while the payload's `state` is `active`, `off` while `inactive` or `ringing`, `unknown` while it is `unknown` (the agent has just started and not decided yet — at most one exit debounce, about 8 s) |
| Status sensor | `sensor.callmqtt_<device_id>_call_status` — `unknown`, `inactive`, `ringing` or `active` |
| Meeting title sensor | Only with `mqtt.publish_meeting_title: true` (discovery topic `homeassistant/sensor/<device_id>/meeting_title/config`): `sensor.callmqtt_<device_id>_meeting_title` — the recognized title during an active call, `unknown` otherwise. Turning the option off removes the entity on the next connect. See [Meeting titles](#meeting-titles). |
| Attributes | `app`, `confidence`, `network`, `device`, `timestamp`, `direction` when known, and `meeting_title` for supported calls when enabled |
| Availability | `online` / `offline` on the availability topic, with an MQTT last-will; the entity also expires to `unavailable` if no state arrives for 1.5 × `poll.heartbeat_seconds` (90 s by default) |

The discovery messages are re-sent on every reconnect, so if you delete either
entity in Home Assistant, restarting the agent brings it back. Set
`mqtt.discovery.enabled: false` if you would rather define the sensors
yourself — for the binary sensor, map `ringing` to `inactive` and keep the
`unknown` → `None` mapping in the `value_template`
(`{{ 'None' if value_json.state == 'unknown' else ('inactive' if value_json.state == 'ringing' else value_json.state) }}`),
or Home Assistant will ignore the agent's startup announcement and a
retained `active` left by a crash mid-call will keep the entity `on` until
the agent decides otherwise.

### Automation template

Paste this via *Settings → Automations & Scenes → Create Automation → Create
new automation → ⋮ → Edit in YAML*, then replace `my_laptop` with your
`device_id` and `light.office_busy` with your light. It uses two triggers so
the light also goes off when the entity becomes `unavailable` (laptop asleep
or dead), not only on a clean `off`:

```yaml
alias: Busy light follows calls
description: Red light while binary_sensor.callmqtt_my_laptop_call is on
mode: restart
triggers:
  - trigger: state
    entity_id: binary_sensor.callmqtt_my_laptop_call
    to: "on"
    id: call_started
  - trigger: state
    entity_id: binary_sensor.callmqtt_my_laptop_call
    to:
      - "off"
      - unavailable
      - unknown
    id: call_ended
actions:
  - choose:
      - conditions:
          - condition: trigger
            id: call_started
        sequence:
          - action: light.turn_on
            target:
              entity_id: light.office_busy
            data:
              color_name: red
              brightness_pct: 100
      - conditions:
          - condition: trigger
            id: call_ended
        sequence:
          - action: light.turn_off
            target:
              entity_id: light.office_busy
```

The attributes are available in templates. For example, add this to the
`call_started` sequence to get a phone notification naming the app:

```yaml
          - action: notify.mobile_app_my_phone
            data:
              title: In a call
              message: >-
                {{ trigger.to_state.attributes.app | title }} call started
                ({{ (trigger.to_state.attributes.confidence * 100) | round }}% confidence)
```

The syntax above needs Home Assistant 2024.10 or newer; on older versions
use `trigger:` / `platform: state` / `service:` instead of `triggers:` /
`trigger: state` / `action:`.

### Alert on ringing

Use the status sensor to flash a light for either incoming or outgoing calls.
Replace `my_laptop` with your device ID and `light.office_alert` with your light:

```yaml
alias: Teams ringing alert
mode: restart
triggers:
  - trigger: state
    entity_id: sensor.callmqtt_my_laptop_call_status
    to: ringing
actions:
  - action: light.turn_on
    target:
      entity_id: light.office_alert
    data:
      flash: short
```

To alert only for incoming calls, add a condition before `actions`:

```yaml
conditions:
  - condition: template
    value_template: "{{ trigger.to_state.attributes.get('direction') == 'incoming' }}"
```

Use a separate light from the persistent busy light if you want each automation
to control its own indicator. An already active call takes priority over another
call ringing, so that a second call cannot turn off the busy indicator.

### Checking it works

- Run `callmqtt --simulate` on the PC (`.\callmqtt.exe --simulate` on Windows)
  — it fakes a call every 30 seconds, so the entity and the automation can be tested without joining a
  meeting.
- In Home Assistant, open the MQTT integration → *Configure* → *Listen to a
  topic* and subscribe to `desktop-presence/#` to see the raw JSON payloads,
  or `homeassistant/binary_sensor/#` to see the discovery config.
- If nothing arrives at all, it is almost always `allowed_networks` — see
  [FAQ / Troubleshooting](#faq--troubleshooting).

## Teams ringing detection

Ringing detection starts automatically when the Teams detector is enabled; no
Teams API token or additional configuration is needed. It reads newly appended
events from the Windows Teams logs under
`%LOCALAPPDATA%\Packages\MSTeams_8wekyb3d8bbwe\LocalCache\Microsoft\MSTeams\Logs\MSTeams_*.log`.
Incoming call events set `state: ringing` and `direction: incoming`; outgoing
call attempts set `state: ringing` and `direction: outgoing`. For outgoing calls,
`ringing` includes dialing and waiting for an answer: it does not prove that the
remote device is audibly ringing.

The watcher starts at the end of existing logs, follows log rotation, tracks
calls separately, and clears calls when Teams exits. Unanswered ringing expires
after two minutes if no end event arrives. Starting or restarting the agent
during ringing does not replay the old incoming/outgoing event, so that attempt
may be missed. If logs are unavailable or cannot be read, the existing window
and microphone detection continues to detect active calls.

These are undocumented Teams log messages. Teams updates can change their
format, and buffering can delay events. Incoming, outgoing, active and ended
markers have been observed locally, but live ringing latency and all answer,
decline and cancellation paths still need validation. Ringing support currently
applies to Teams; Zoom and Slack continue to report active/inactive.

### Meeting titles

With `mqtt.publish_meeting_title: true`, active Windows Teams calls also
publish a `meeting_title`, shown in Home Assistant as the **Meeting title**
sensor and as an attribute on the call entities. CallMQTT reads the Teams
call window, needs Teams to hold the microphone, and drops the
`| Microsoft Teams` suffix:

| Teams call window | `meeting_title` |
| --- | --- |
| `Meeting with Dana Example \| Microsoft Teams` | `Meeting with Dana Example` |
| `Dana Example \| Microsoft Teams` (1:1 call) | `Dana Example` |
| `Weekly planning \| Microsoft Teams` (scheduled meeting) | `Weekly planning` |

A `Meeting with …` window wins over other labels. Teams' main window
(`Chat | … | Microsoft Teams`) and its section windows (`Calendar`, `Meet`
and the like) are never used. If two different labels compete, the title
clears instead of guessing. It also clears when the call ends. Caller names
are not available while a call is still ringing.

## Installation

Windows 10/11 and macOS 13+ (Intel and Apple Silicon). Download the latest
release from the
[releases page](https://github.com/crs2007/In-a-Call-Notification/releases/latest).
Releases ship as these archives, plus a `checksums.txt`:

| Archive | For |
|---|---|
| `callmqtt_<version>_windows_amd64.zip` | Almost every Windows PC: Intel or AMD processors |
| `callmqtt_<version>_windows_arm64.zip` | Windows on ARM (Snapdragon-based laptops, Surface Pro X) |
| `callmqtt_<version>_darwin_universal.zip` | macOS 13+, Intel and Apple Silicon in one app (alpha, see below) |

### Windows

Not sure which Windows archive you need? **Settings → System → About → System
type** says. Extract the archive anywhere; it contains `callmqtt.exe`,
`configs/example.yaml`, this README and the LICENSE. To check the download
against `checksums.txt` from the same release:

```powershell
Get-FileHash .\callmqtt_<version>_windows_amd64.zip -Algorithm SHA256
```

The executables are not code-signed yet, so the first launch may show a
Windows SmartScreen "Windows protected your PC" prompt: click **More info**,
then **Run anyway**. Verifying the checksum first is what makes that a safe
click.

Double-click `callmqtt.exe` to begin. The Windows tray app opens a native setup
wizard before starting detection when the config is missing or incomplete;
a valid existing config starts the tray directly.

### macOS

**Alpha.** The first macOS releases are published as GitHub pre-releases:
the app runs and publishes, and detects Zoom (from the `zoom.us` process plus
per-app microphone use, with or without Screen Recording; the "Zoom Meeting"
window title adds confidence when it is granted). Teams and Slack have no macOS
rules yet (they need recordings of real calls on a Mac), so they are not
reported. A Zoom window that is minimised or hidden while its microphone is live
may be missed. Zoom is fixture-backed, not yet live-confirmed through Home
Assistant. Install it now if you want to help — see the FAQ entry on `--probe`.

1. Download `callmqtt_<version>_darwin_universal.zip`, then check it against
   `checksums.txt` from the same release:

   ```bash
   shasum -a 256 ~/Downloads/callmqtt_<version>_darwin_universal.zip
   grep darwin_universal ~/Downloads/checksums.txt
   ```

2. Unzip it (double-click) and drag **In a Call Notification.app** to
   `/Applications`. The zip also holds `configs/example.yaml`, this README and
   the LICENSE.

3. The app is **not Developer ID signed or notarized** (it is ad-hoc signed
   only), so Gatekeeper blocks the first launch. Either:

   - open **System Settings → Privacy & Security**, scroll to the message about
     "In a Call Notification" and click **Open Anyway** (macOS 15 and later
     removed the older Control-click → Open shortcut); or
   - once you have verified the checksum, clear the quarantine flag:

     ```bash
     xattr -dr com.apple.quarantine "/Applications/In a Call Notification.app"
     ```

4. Open the app once. With no config yet it writes a starter one to
   `~/Library/Application Support/callmqtt/config.yaml`, shows a message
   saying so, and exits. Then follow
   [macOS and manual setup](#macos-and-manual-setup).

The app lives in the menu bar (no Dock icon). It asks for the **Screen
Recording** permission so it can read window titles; see
[Privacy](#privacy) for exactly what that does and does not allow. Because the
app is unsigned, macOS may ask for that permission again after an update.

To run the command-line options from a terminal, call the executable inside the
app:

```bash
"/Applications/In a Call Notification.app/Contents/MacOS/callmqtt" init
```

### Build from source

Go 1.27+. On Windows:

```powershell
go build -tags tray ./cmd/callmqtt    # the tray app that ships in releases
go build ./cmd/callmqtt               # headless console build, useful for debugging
```

On macOS (no cgo needed):

```bash
go build -tags tray -o callmqtt ./cmd/callmqtt   # the menu-bar app
go build -o callmqtt-headless ./cmd/callmqtt     # headless build, useful for debugging

# Build the same universal .app + zip that releases ship (Xcode command line
# tools required; output in dist/macos/):
scripts/package-macos.sh 0.0.0-dev
```

## Quick Start

### Windows setup wizard

Start `callmqtt.exe` by double-clicking it. For a missing or incomplete config,
the Windows tray app guides you through four pages:

1. **Broker:** enter Host, Port, username and password. The password field is
   masked and accepts either a literal password or `${CALLMQTT_MQTT_PASSWORD}`;
   setup checks that a referenced environment variable is available. Prefer
   an environment reference: a literal is stored in the private default user
   AppData config, not encrypted or in a new credential store. Enable TLS if
   needed and use **Browse** for CA, client certificate and key paths. Setup
   checks regular-file availability, not certificate contents at finish.

2. **Networks:** explicitly select the current subnets you trust, or add
   multiple rules using **Name** and **CIDR**, removing any you do not want.
   Detected candidates start unselected unless covered by existing approved
   rules. Subnets are not unique network identities; see [Privacy](#privacy).

3. **Options:** choose the Teams, Zoom, Slack and Google Meet detectors, Home Assistant
   discovery, and **Start At Login**.

4. **Review:** optionally run the asynchronous connection test (five-second
   timeout). It runs only while the current network matches an allowed rule
   and neither publishes messages nor changes broker state. To finish without
   a successful test, tick **Save without a successful connection test**.
   Saving writes the config and immediately starts the tray; **Cancel** exits
   normally without changing the config.

With discovery enabled and the broker reachable on an allowed network,
`binary_sensor.callmqtt_<device_id>_call` appears in Home Assistant. Broker
setup and a ready-made automation are in
[Home Assistant Integration](#home-assistant-integration). To test the
automation without joining a real call, run `.\callmqtt.exe --simulate`;
unlike the wizard's connection test, simulation publishes call states, still
only on allowed networks.

### macOS and manual setup

The setup wizard is Windows tray GUI only, and is triggered by a missing or
incomplete config, not by a valid config that happens to match an old starter
template. On macOS, with a headless build, or if you prefer editing YAML,
start from a starter config instead:

1. Create the starter config. On macOS, open **In a Call Notification** from
   `/Applications` once: with no config yet, it writes one to
   `~/Library/Application Support/callmqtt/config.yaml`, shows a message
   saying so, and exits. From a terminal, `init` writes it on either OS
   (`%APPDATA%\callmqtt\config.yaml` on Windows) and prints the next steps; it
   never runs the wizard:

   ```powershell
   .\callmqtt.exe init
   ```

   On macOS run
   `"/Applications/In a Call Notification.app/Contents/MacOS/callmqtt" init`.

2. Edit that file. The minimum you must change is the broker and the network
   you want to publish from:

   ```yaml
   mqtt:
     host: 192.168.1.10          # your MQTT broker
     username: homeassistant
     password: ${CALLMQTT_MQTT_PASSWORD}  # reads the environment variable; avoids a literal secret

   allowed_networks:
     - name: Home
       cidrs: ["192.168.1.0/24"] # publish only while on this subnet
   ```

   **The broker password on macOS.** An environment variable set in your
   shell profile does not reach an app started from Finder or at login, so on
   macOS keep the password in the Keychain and reference it:

   ```yaml
   mqtt:
     username: homeassistant
     password: "keychain:callmqtt"   # macOS only
   ```

   Create the Keychain item once, with the same name as `mqtt.username` as the
   account (the command prompts for the password, so it never lands in your
   shell history):

   ```bash
   security add-generic-password -U -s callmqtt -a homeassistant -w
   ```

   `keychain:` references work on macOS only. On Windows use
   `${CALLMQTT_MQTT_PASSWORD}` as shown above.

3. Start the agent. With a headless build, run `--validate-config` first to
   check the edited file. A tray icon appears (in the menu bar on macOS); the
   menu shows what it detects and whether it is publishing. Tick **Start at
   login** to keep it running, or run `callmqtt startup enable` (on macOS this
   installs a per-user LaunchAgent,
   `~/Library/LaunchAgents/io.github.crs2007.callmqtt.plist`). On macOS the
   tray checkbox takes effect at your next login, so it never starts a second
   copy next to the one you are using; `startup enable` from a terminal also
   starts it straight away.

   ```powershell
   .\callmqtt.exe
   ```

   On macOS, open the app from `/Applications`.

4. In Home Assistant, `binary_sensor.callmqtt_<device_id>_call` appears under
   the MQTT integration automatically. Broker setup and a ready-made
   automation are in
   [Home Assistant Integration](#home-assistant-integration).

5. To test the automation without joining a real call, run
   `.\callmqtt.exe --simulate` (macOS: `callmqtt --simulate`, using the path to
   the executable inside the app) — it fakes a call every 30 seconds.

## Configuration

Config lives at `%APPDATA%\callmqtt\config.yaml` on Windows and
`~/Library/Application Support/callmqtt/config.yaml` on macOS (override with
`--config`). `configs/example.yaml` in the release archive documents every key; the
important ones and their defaults:

| Key | Default | What it controls |
| --- | --- | --- |
| `app.device_id` | `auto` (from hostname) | Appears in the MQTT topics and the Home Assistant entity id. With `auto`, a hostname containing no ASCII letters or digits (for example Hebrew, Cyrillic or CJK) yields `unknown-host`. If several such machines share one broker, set `app.device_id` explicitly on each so their topics and entities don't collide. |
| `mqtt.host` / `mqtt.port` | — / `1883` | Broker address. `host` is required: a host name or IP only (IPv6 literals allowed), no scheme or port. |
| `mqtt.username` / `mqtt.password` | — | Broker credentials. `password` may be `${ENV_VAR}`, or on macOS only `keychain:callmqtt` (the Keychain item with service `callmqtt` and account = `mqtt.username`; see [macOS and manual setup](#macos-and-manual-setup)). |
| `mqtt.client_id` | `callmqtt-<device_id>-<6 hex>` | MQTT client id. The 6-hex suffix is a random per-install id stored in `install_id` next to the config (`%APPDATA%\callmqtt\install_id` on Windows, `~/Library/Application Support/callmqtt/install_id` on macOS), so machines with duplicate hostnames, or two sessions, don't take over each other's broker session. Topics and the Home Assistant entity use the plain `device_id`, without the suffix. The client id changes once when you upgrade; the old persistent session is left orphaned on the broker, which is harmless. |
| `mqtt.qos` / `mqtt.retain` | `1` / `true` | Publish options for state messages. |
| `mqtt.publish_meeting_title` | `false` | Share recognized Windows Teams meeting titles (or the other party's name in a 1:1 call) as a **Meeting title** sensor and a `meeting_title` attribute during active calls. See [Meeting titles](#meeting-titles) and [Privacy](#privacy). |
| `mqtt.tls.enabled` | `false` | Enable TLS to the broker (`insecure_skip_verify` also available). |
| `mqtt.discovery.enabled` / `.prefix` | `true` / `homeassistant` | Auto-create the Home Assistant `binary_sensor`; the prefix must match the MQTT integration's discovery prefix. See [Home Assistant Integration](#home-assistant-integration). |
| `topics.state` | `desktop-presence/{device_id}/call` | Where the JSON state payload is published. Must be a plain topic name: no `+` or `#` wildcards, no leading `$`. |
| `topics.availability` | `desktop-presence/{device_id}/availability` | `online` / `offline`, with an MQTT last-will. Same topic-name rules as `topics.state`. |
| `allowed_networks` | *(empty — publishes nothing)* | Rules matched by `ssids`, `bssids`, `cidrs` or `gateways`. **Only `cidrs` currently matches anything** — `ssids`/`bssids`/`gateways` are accepted by the schema but not yet implemented on any platform; a rule relying on them alone fails config validation. A CIDR shorter than `/8` (IPv4) or `/32` (IPv6), such as `0.0.0.0/0`, is rejected; one shorter than `/16` or `/48` (e.g. `10.0.0.0/8`) is accepted but logs a warning, and the tray marks the rule "(wide rule)". See [Privacy](#privacy). |
| `detectors.<teams\|zoom\|slack\|meet>.enabled` | `true` | Turn individual app detectors on or off. `meet` is Google Meet in a browser; see [Google Meet](#google-meet). |
| `detection.active_threshold` / `.inactive_threshold` | `0.70` / `0.30` | Confidence needed to enter the `active` state, and the floor it may dip to without leaving it. The hold also requires the app to still hold the microphone or webcam, so a client left open after a call (Teams on its Calendar tab scores 0.60) goes dark as soon as the mic is released. |
| `detection.enter_debounce_seconds` / `.exit_debounce_seconds` | `2` / `8` | Asymmetric on purpose: quick to light up, slow to go dark. |
| `poll.detect_seconds` / `.network_seconds` | `2` / `10` | How often signals and the current network are sampled. |
| `poll.heartbeat_seconds` | `60` | State re-publish interval; Home Assistant expires the entity after 1.5× this. |
| `rules_file` | *(built-in)* | Path to an alternative `rules.yaml` of detection rules. |
| `logging.level` / `logging.file` | `info` / `callmqtt.log` next to the config (`%APPDATA%\callmqtt\callmqtt.log` on Windows, `~/Library/Application Support/callmqtt/callmqtt.log` on macOS) | Log verbosity and destination. |

### Command line

| Command / flag | Purpose |
| --- | --- |
| `callmqtt` | Run the agent (tray icon in the release build). |
| `callmqtt init` | Write a starter config and print where it went. |
| `callmqtt startup enable\|disable\|status` | Manage start-at-login (a registry Run entry on Windows, a per-user LaunchAgent on macOS). A custom `--config` is kept in the login entry; if the install folder or the `.app` is moved, `status` and the tray checkbox show it as not enabled until you enable it again. |
| `--config <path>` | Use a different config file. |
| `--validate-config` | Check the config and exit. |
| `--print-config` | Print the effective config, secrets redacted, and exit. |
| `--once` | Run one detection cycle, print the result, and exit. |
| `--simulate` | Fake a call every 30 s to test a Home Assistant automation. |
| `--debug` | Log each detector's score, confidence and reasons on every poll, to stderr and the log file. Window titles and process names are never logged. |
| `--probe` | Take `--count` snapshots (default 15, 2 s apart) of visible window titles and microphone/camera owners, and write them to `probe-<timestamp>.txt` next to the config (or `--probe-out <file>`). The output contains window titles; review it before sharing. |
| `--version` | Print the version and exit. |

Settings changed from the tray menu (broker, discovery, allowed network) are
saved to `config.yaml` and applied live. Edits you make to the file by hand
take effect on the next start.

## Google Meet

Google Meet runs in a browser tab, so there is no process to watch and no
local API to ask. The `meet` detector needs **no browser extension** and no
extra Windows permission: it combines two signals the agent already reads for
the other apps, both from the OS side of the browser.

Meet detection is **Windows only** for now. The macOS rules declare a `meet`
entry with no patterns, so `detectors.meet.enabled` is valid on both systems,
but nothing scores until Meet calls are recorded on a Mac (see
[FAQ](#faq--troubleshooting) on contributing captures).

| Signal | Where it comes from | What it means for Meet |
| --- | --- | --- |
| Window title (0.25) | `EnumWindows` on the browser's top-level windows (Chrome, Edge, Brave, Firefox, Vivaldi, Opera, and Chrome/Edge "installed app" windows) | A window whose *active tab* is titled `Meet - abc-defg-hij` (or `Meet - <calendar event>`). |
| Microphone (0.50) | The same registry `ConsentStore` used for Teams/Zoom/Slack | The browser currently holds the microphone. |

Together they score 0.75, above the 0.70 threshold. The weights are chosen
around two facts from live captures (`testdata/probe/meet-*.txt`):

- **The light turns on at the "Ready to join?" screen, not at Join.** The
  lobby has the same tab title as the call, holds the microphone for its
  self-view preview, and even keeps an audio output stream open — at the OS
  level it is indistinguishable from being in the meeting. Rather than guess,
  the detector treats reaching the lobby as the start of the call; in practice
  that is well under a minute early.
- **The light goes out when the browser releases the microphone**, about ten
  seconds after you click Leave — not when you close the tab. The post-call
  page keeps the `Meet - …` title, so the title alone is deliberately worth
  less than the 0.30 `inactive_threshold`.

Switching to another tab in the same window mid-call hides the Meet title,
but the mic (0.50) keeps the call active through hysteresis; the mic alone
can never *start* one, so voice typing or a Discord web call does not light
it up.

No `UIAutomation`, accessibility, or screen-recording permission is involved:
window titles and the ConsentStore are readable by a normal user account. If
Windows ever refuses one of them, that signal simply contributes nothing and
the detector reports `inactive` rather than failing.

## Contributing

**Adding support for a new app means editing
[internal/rules/rules.yaml](internal/rules/rules.yaml) (Windows) or
`internal/rules/rules_darwin.yaml` (macOS), not writing Go.**
Detection rules are process names, window-title patterns and signal weights;
the detector engine is generic. A rule needs a recorded `--probe` fixture to
back it.

Development setup is plain Go, and mirrors CI:

```bash
go vet ./...
go build ./...                 # headless build
go build -tags tray ./...      # tray build, as shipped
go test -race ./...
```

Every push to `main` is a release: the Release workflow computes the next
date-based tag, `vYYYY.MM.DD.N` (the date in Israel plus a counter of that
day's releases from 0, e.g. `v2026.12.17.0`; the first one follows `v0.3.1`;
`[skip release]` in the commit subject publishes nothing), pushes the tag, builds
the macOS app on a macOS runner, and GoReleaser publishes the Windows archives
and the macOS archive together with one `checksums.txt`. The app reports the
version without the `v` (`2026.12.17.0`), and that is the version in the
archive names. Open an issue first for anything beyond a rule tweak so the approach
can be agreed before you write code.

## FAQ / Troubleshooting

**The light never turns on, but the tray shows a call.**
Almost always `allowed_networks`. An empty list publishes nothing, and a
CIDR that doesn't match your current subnet does the same. The tray menu shows which network rule (if
any) currently matches; `callmqtt --once` prints `publishing: true|false` and
the reasons. Fix it by allowing the exact subnet you are on (the tray's
"Allow current network"), not by widening an existing CIDR until it matches:
a range like `10.0.0.0/8` also matches hotel, office and hotspot networks.

**Double-clicking `callmqtt.exe` seems to do nothing.**
With a missing or incomplete config, the Windows tray app opens the four-page
setup wizard before detection starts; a valid existing config bypasses it.
If you truly see nothing, SmartScreen may have blocked the launch — see
[Installation](#installation) — or check `%APPDATA%\callmqtt\callmqtt.log`.

**Can I set up offline, or cancel without changing anything?**
Yes. The review connection test is optional, has a five-second timeout, and
only runs on a currently allowed network. It publishes nothing. Select
**Save without a successful connection test** to save offline and start the
tray; normal runtime still publishes only on permitted networks. **Cancel**
exits normally, leaving the config unchanged and creating no reset archive.

**My config is malformed or has an advanced setting error.**
The tray app shows a native recovery screen. Use **Open Config** to repair the
YAML, then **Retry**. **Restore Backup** is offered when a valid `.bak` exists.
For a readable original, confirmed **Reset And Set Up** starts fresh setup;
the original is archived as `.bak-*` only when setup successfully finishes,
never on cancel, and the existing `.bak` is preserved. Access errors do not
offer reset: fix the file or folder permissions and retry. Manual editing and
headless `--validate-config` remain available.

**`--once` / `--validate-config` print nothing (Windows).**
The release binary is a Windows GUI app (no console window), so it cannot
write to the terminal. `init` and startup errors show a message box instead;
for the inspection flags, use the headless build: `go build ./cmd/callmqtt`.
(The macOS executable inside the app prints to the terminal normally.)

**The light stays on after my laptop went to sleep or died.**
Expected for up to 1.5 × `poll.heartbeat_seconds` (90 s by default), after
which Home Assistant marks the entity unavailable. The availability topic's
last-will also flips to `offline` as soon as the broker notices the connection
drop. Lower `heartbeat_seconds` if you need faster recovery.

**The log says "another client is using this client_id".**
The broker sent DISCONNECT 0x8E (session taken over): two clients connected with
the same `mqtt.client_id` and each keeps kicking the other off. Give each
machine a unique `mqtt.client_id`, or a unique `app.device_id` (the default
client id is derived from it). This is most likely when several machines share
the `unknown-host` device id.

**The light stays red after Teams (or Zoom, Slack) crashed, with no call.**
Windows records "microphone in use" in the registry and only clears it when
the app releases the device cleanly; a crash, force-kill or power loss leaves
the entry claiming the mic is still held. The agent detects this: a mic entry
only counts if a running process of that app existed when the capture began,
so a relaunched client is not credited with its predecessor's call. If you do
see it stick, run `callmqtt --once` and check what is listed under
`[microphone]`; starting and ending any call in that app rewrites the entry.

**The log warns that my MQTT password is written in the config.**
Set `mqtt.password: ${CALLMQTT_MQTT_PASSWORD}` and define that environment
variable for your user instead of storing the secret in plain text. On macOS
use `keychain:callmqtt` instead (see
[macOS and manual setup](#macos-and-manual-setup)); an
environment variable does not reach an app started from Finder or at login.

**macOS: the light didn't turn on during a call.**
Expected for Teams and Slack: they have no macOS rules yet, because rules must
come from recordings of real calls on a Mac, so the alpha build reports only
Zoom calls. To help, join a real Teams or Slack call (or a Zoom call that is
missed) and run

```bash
"/Applications/In a Call Notification.app/Contents/MacOS/callmqtt" --probe
```

then open the `probe-<timestamp>.txt` it writes next to the config, redact
anything private (it contains window titles and process names), and attach it
to an issue. If your problem is something else, check in order: the
`allowed_networks` entry above; that **Screen Recording** is granted to the app
(**System Settings → Privacy & Security → Screen & System Audio Recording**,
called **Screen Recording** before macOS 15; quit and reopen the app after
granting it) — without it
window titles are missing and detection relies on process and microphone
evidence only; and that you are on macOS 14.2 or newer, since older versions
cannot say *which* app is using the microphone. Remember that an unsigned
update may ask for Screen Recording again.

**macOS: "In a Call Notification can't be opened" / "cannot verify the developer".**
The app is not notarized. See the Gatekeeper steps in
[Installation](#installation) (**Open Anyway**, or `xattr -dr
com.apple.quarantine`).

**Zoom or Slack calls are not detected (Windows).**
Those detectors are validated against recorded fixtures but have not yet been
confirmed on a live call. While you are in a real call, run
`callmqtt --probe` and open the `probe-<timestamp>.txt` file it writes next to
your config. It lists the process names and window titles on your machine, so
redact anything private, then attach it to an issue — the fix is usually a rule
in `rules.yaml`. `--debug` adds the detectors' scores to the log, which shows
why a call scored too low, but not the titles.

**The light turns on while I'm still on Meet's "Ready to join?" screen.**
Expected — see [Google Meet](#google-meet). The lobby is indistinguishable
from the call at the OS level, so it counts as the start of the call.

**Google Meet is not detected at all.**
Run `go run ./cmd/probe --count 3` during a call and check that a browser
window titled `Meet - …` is listed under `[windows]` and the browser's exe
under `[microphone]`. Whichever is missing is the signal to report in an
issue — a different browser or locale may title the tab differently, and the
fix is usually one line in `rules.yaml`.

## License

MIT — see [LICENSE](LICENSE).
