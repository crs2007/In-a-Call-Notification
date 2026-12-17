package engine

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/crs2007/callmqtt/internal/detectors"
	"github.com/crs2007/callmqtt/internal/model"
	"github.com/crs2007/callmqtt/internal/network"
	"github.com/crs2007/callmqtt/internal/rules"
	"github.com/crs2007/callmqtt/platform"
)

func TestTeamsMeetingTitlePublication(t *testing.T) {
	for _, tc := range []struct {
		name    string
		setting string
		shared  string
	}{
		{name: "private by default"},
		{name: "opt in", setting: "  publish_meeting_title: true\n", shared: "Meeting with Example"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarnessWithConfig(t, `
allowed_networks:
  - name: Home
    cidrs: ["192.168.1.0/24"]
mqtt:
  host: 192.168.1.10
`+tc.setting)
			cfg, err := rules.DefaultFor("windows")
			if err != nil {
				t.Fatal(err)
			}
			section := platform.WindowInfo{PID: 1, Title: "Calendar | Microsoft Teams"}
			meeting := platform.WindowInfo{PID: 1, Title: "Meeting with Example | Microsoft Teams"}
			chat := platform.WindowInfo{PID: 1, Title: "Chat | Example | Microsoft Teams"}
			windows := []platform.WindowInfo{section, chat}
			var now time.Time
			snapshot := detectors.Snapshot{
				VisibleWindows:      func() []platform.WindowInfo { return windows },
				ProcessNames:        func() map[uint32]string { return map[uint32]string{1: "ms-teams.exe"} },
				AppsUsingMicrophone: func(map[uint32]string) []string { return []string{"MSTeams_8wekyb3d8bbwe"} },
				AppsUsingWebcam:     func(map[uint32]string) []string { return nil },
			}
			h.engine.detectors = detectors.New(cfg, 0.7, 0.3, func(app string) bool { return app == "teams" }, snapshot, func() time.Time { return now })
			tick := func(seconds int) {
				offset := time.Duration(seconds) * time.Second
				now = h.start.Add(offset)
				h.tick(offset)
			}
			assertPayload := func(wantState, wantTitle string) {
				t.Helper()
				current, ok := h.engine.CurrentPayload()
				if !ok || current.State != wantState || current.MeetingTitle != wantTitle {
					t.Fatalf("reconnect payload = %+v, want state %q and title %q", current, wantState, wantTitle)
				}
				last := h.publisher.sent[len(h.publisher.sent)-1]
				if last.State != wantState || last.MeetingTitle != wantTitle {
					t.Fatalf("published payload = %+v, want state %q and title %q", last, wantState, wantTitle)
				}
				body, err := json.Marshal(last)
				if err != nil {
					t.Fatal(err)
				}
				var fields map[string]any
				if err := json.Unmarshal(body, &fields); err != nil {
					t.Fatal(err)
				}
				if title, present := fields["meeting_title"]; present != (wantTitle != "") || present && title != wantTitle {
					t.Fatalf("published JSON = %s, want meeting title %q", body, wantTitle)
				}
			}

			tick(0)
			tick(2)
			assertPayload("active", "")
			windows = []platform.WindowInfo{meeting, chat}
			tick(4)
			assertPayload("active", tc.shared)
			windows = append(windows, platform.WindowInfo{PID: 1, Title: "Meeting with Someone Else | Microsoft Teams"})
			tick(6)
			assertPayload("active", "")
			windows = []platform.WindowInfo{meeting}
			tick(8)
			assertPayload("active", tc.shared)
			h.checker.infos = []network.Info{hotspot()}
			before := len(h.publisher.sent)
			tick(10)
			if current, _ := h.engine.CurrentPayload(); current.MeetingTitle != "" || len(h.publisher.sent) != before {
				t.Fatal("meeting title reached a publish path off the allowed network")
			}
			h.checker.infos = []network.Info{homeNetwork()}
			tick(20)
			assertPayload("active", tc.shared)
			h.engine.SetPaused(true)
			tick(22)
			assertPayload("active", "") // Clear the title during the exit debounce.
			tick(30)
			assertPayload("inactive", "")
		})
	}
}

// Exercise the real tailer, detector, resolver, debounce, network gate and
// wire payload together, without requiring a live call or MQTT broker.
func TestTeamsLifecyclePublishesRingingAndDirection(t *testing.T) {
	h := newHarness(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "MSTeams_2026-11-13_10-00-00.01.log")
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	now := h.start
	cfg, err := rules.DefaultFor("windows")
	if err != nil {
		t.Fatal(err)
	}
	snapshot := detectors.Snapshot{
		TeamsLogDirectory:   dir,
		VisibleWindows:      func() []platform.WindowInfo { return nil },
		ProcessNames:        func() map[uint32]string { return map[uint32]string{1: "ms-teams.exe"} },
		AppsUsingMicrophone: func(map[uint32]string) []string { return nil },
		AppsUsingWebcam:     func(map[uint32]string) []string { return nil },
	}
	h.engine.detectors = detectors.New(cfg, 0.7, 0.3, func(app string) bool { return app == "teams" }, snapshot, func() time.Time { return now })
	tick := func(seconds int) {
		now = h.start.Add(time.Duration(seconds) * time.Second)
		h.tick(time.Duration(seconds) * time.Second)
	}
	appendEvent := func(seconds int, marker, id string) {
		t.Helper()
		f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		_, err = f.WriteString(h.start.Add(time.Duration(seconds)*time.Second).Format(time.RFC3339Nano) + " <INFO> CallCoordinator: " + marker + " for callId: " + id + "\n")
		if err != nil {
			t.Fatal(err)
		}
	}
	const a = "11111111-1111-4111-8111-111111111111"
	const b = "22222222-2222-4222-8222-222222222222"
	tick(0)
	appendEvent(1, "reportIncomingCall", a)
	tick(2)
	if got := h.publisher.sent[len(h.publisher.sent)-1]; got.State != "ringing" || got.Direction != "incoming" || got.App != "teams" {
		t.Fatal(got)
	}
	appendEvent(3, "RequestNewOutgoingCall", b)
	tick(4)
	before := len(h.publisher.sent)
	appendEvent(5, "reportCallEnded", a)
	tick(6)
	if got := h.publisher.sent[len(h.publisher.sent)-1]; got.Direction != "outgoing" || got.State != "ringing" || len(h.publisher.sent) != before+1 {
		t.Fatal("same-state direction change wasn't published", got)
	}
	appendEvent(7, "reportCallAccepted", b)
	tick(8)
	if got := h.engine.Status(); got.State != model.StateActive || got.Direction != "outgoing" {
		t.Fatal(got)
	}
	appendEvent(9, "reportCallEnded", b)
	tick(10)
	tick(18)
	if got := h.publisher.sent[len(h.publisher.sent)-1]; got.State != "inactive" || got.Direction != "" || got.App != "" {
		t.Fatal(got)
	}
	// Ring events use the same allow-list gate and reconnect publication as
	// answered calls; they must never open a second route around that policy.
	h.checker.infos = []network.Info{hotspot()}
	before = len(h.publisher.sent)
	appendEvent(19, "reportIncomingCall", a)
	tick(20)
	if len(h.publisher.sent) != before || h.engine.Status().Allowed {
		t.Fatal("ringing published off the allowed network")
	}
	h.checker.infos = []network.Info{homeNetwork()}
	tick(30)
	if got := h.publisher.sent[len(h.publisher.sent)-1]; got.State != "ringing" || got.Direction != "incoming" {
		t.Fatal("rejoining did not publish current ringing state", got)
	}
}
