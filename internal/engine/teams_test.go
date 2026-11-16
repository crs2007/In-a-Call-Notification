package engine

import (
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
