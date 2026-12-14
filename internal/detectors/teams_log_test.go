package detectors

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/crs2007/callmqtt/internal/model"
)

const callA = "11111111-1111-4111-8111-111111111111"
const callB = "22222222-2222-4222-8222-222222222222"

func logEvent(at time.Time, marker, id string) string {
	return at.Format(time.RFC3339Nano) + " <INFO> CallCoordinator: " + marker + " for callId: " + id + "\n"
}

func appendLog(t *testing.T, path, data string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(data); err != nil {
		t.Fatal(err)
	}
}

func TestTeamsEventParser(t *testing.T) {
	at := time.Date(2026, 11, 13, 10, 0, 0, 0, time.UTC)
	for _, tc := range []struct{ marker, kind, direction string }{
		{"reportIncomingCall", "ring", "incoming"},
		{"RequestNewOutgoingCall", "ring", "outgoing"},
		{"RequestNewOutgoingCallWithOptions", "ring", "outgoing"},
		{"reportCallAccepted", "active", ""},
		{"NotifyCallAccepted", "active", ""},
		{"NotifyCallActive", "active", ""},
		{"reportCallEnded", "end", ""},
		{"NotifyCallEnded", "end", ""},
	} {
		t.Run(tc.marker, func(t *testing.T) {
			e, ok := parseTeamsEvent(logEvent(at, tc.marker, callA))
			if !ok || e.kind != tc.kind || e.direction != tc.direction || e.id != callA || !e.at.Equal(at) {
				t.Fatalf("parsed %+v, ok=%v", e, ok)
			}
		})
	}
	line := at.Format(time.RFC3339Nano) + " <INFO> TeamsCallTracker: Call ended: " + callA + " (remaining: 0)"
	if e, ok := parseTeamsEvent(line); !ok || e.id != callA || e.kind != "end" {
		t.Fatalf("tracker: %+v %v", e, ok)
	}
	for _, line := range []string{"reportIncomingCall for callId: " + callA, logEvent(at, "unrelated", callA), logEvent(at, "reportIncomingCallFailure", callA)} {
		if _, ok := parseTeamsEvent(line); ok {
			t.Fatalf("accepted invalid lifecycle: %q", line)
		}
	}
}

func newLogHarness(t *testing.T) (*teamsLog, string, time.Time) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "MSTeams_2026-11-13_10-00-00.01.log")
	at := time.Date(2026, 11, 13, 10, 0, 0, 0, time.UTC)
	// Even a recent historical ring must not replay on startup.
	appendLog(t, path, logEvent(at, "reportIncomingCall", callA))
	l := &teamsLog{dir: dir}
	if got := l.poll(context.Background(), at, true, idleTeams(at)); got.State != model.StateInactive {
		t.Fatal("replayed startup ring", got)
	}
	return l, path, at
}

func idleTeams(at time.Time) model.DetectionResult {
	return model.DetectionResult{App: "teams", State: model.StateInactive, Confidence: 0.2, Timestamp: at}
}

func TestTeamsIncomingLifecycleAndDuplicateEnd(t *testing.T) {
	l, path, at := newLogHarness(t)
	appendLog(t, path, logEvent(at.Add(time.Second), "reportIncomingCall", callA))
	got := l.poll(context.Background(), at.Add(2*time.Second), true, idleTeams(at))
	if got.State != model.StateRinging || got.Direction != "incoming" {
		t.Fatal(got)
	}
	appendLog(t, path, logEvent(at.Add(3*time.Second), "reportCallAccepted", callA))
	got = l.poll(context.Background(), at.Add(4*time.Second), true, idleTeams(at))
	if got.State != model.StateActive || got.Direction != "incoming" {
		t.Fatal(got)
	}
	// A second incoming call and its unkeyed duplicate end cannot erase A.
	appendLog(t, path, logEvent(at.Add(5*time.Second), "reportIncomingCall", callB))
	appendLog(t, path, logEvent(at.Add(6*time.Second), "reportCallEnded", callB))
	appendLog(t, path, logEvent(at.Add(6*time.Second), "NotifyCallEnded", ""))
	got = l.poll(context.Background(), at.Add(7*time.Second), true, idleTeams(at))
	if got.State != model.StateActive {
		t.Fatal("second call cleared active call", got)
	}
	appendLog(t, path, logEvent(at.Add(8*time.Second), "reportCallEnded", callA))
	got = l.poll(context.Background(), at.Add(9*time.Second), true, idleTeams(at))
	if got.State != model.StateInactive || got.Direction != "" {
		t.Fatal(got)
	}
	// Older duplicate ringing appended out of order must not resurrect A.
	appendLog(t, path, logEvent(at.Add(5*time.Second), "reportIncomingCall", callA))
	got = l.poll(context.Background(), at.Add(10*time.Second), true, idleTeams(at))
	if got.State != model.StateInactive {
		t.Fatal("resurrected ended call", got)
	}
}

func TestTeamsLogClock(t *testing.T) {
	location := time.FixedZone("local", 2*60*60)
	for _, tc := range []struct {
		name  string
		shift time.Duration
	}{
		{name: "RFC3339"},
		{name: "UTC clock with local offset", shift: -2 * time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			start := time.Date(2026, 11, 19, 9, 12, 50, 0, location)
			dir := t.TempDir()
			path := filepath.Join(dir, "MSTeams_2026-11-19_09-12-50.08.log")
			appendLog(t, path, logEvent(start.Add(tc.shift), "reportIncomingCall", callA))
			l := &teamsLog{dir: dir}
			poll := func(at time.Time) model.DetectionResult {
				return l.poll(context.Background(), at, true, idleTeams(at))
			}
			if got := poll(start.Add(time.Minute)); got.State != model.StateInactive {
				t.Fatal("replayed startup ring", got)
			}
			ring := start.Add(5 * time.Minute)
			appendLog(t, path, logEvent(start.Add(time.Second+tc.shift), "reportIncomingCall", callA))
			appendLog(t, path, logEvent(ring.Add(tc.shift), "reportIncomingCall", callB))
			if got := poll(ring.Add(time.Second)); got.State != model.StateRinging || got.Direction != "incoming" {
				t.Fatal("missed fresh incoming call", got)
			}
			appendLog(t, path, logEvent(ring.Add(2*time.Second+tc.shift), "reportCallAccepted", callB))
			if got := poll(ring.Add(3 * time.Second)); got.State != model.StateActive || got.Direction != "incoming" {
				t.Fatal("missed answer", got)
			}
			appendLog(t, path, logEvent(ring.Add(4*time.Second+tc.shift), "reportCallEnded", callB))
			if got := poll(ring.Add(5 * time.Second)); got.State != model.StateInactive || len(l.calls) != 0 {
				t.Fatal("missed end or replayed stale ring", got)
			}
		})
	}
}

func TestTeamsOutgoingRingingOverridesDialingMicrophone(t *testing.T) {
	for _, marker := range []string{"RequestNewOutgoingCall", "RequestNewOutgoingCallWithOptions"} {
		t.Run(marker, func(t *testing.T) {
			l, path, at := newLogHarness(t)
			appendLog(t, path, logEvent(at.Add(time.Second), marker, ""))
			fallback := idleTeams(at)
			fallback.State = model.StateActive
			got := l.poll(context.Background(), at.Add(2*time.Second), true, fallback)
			if got.State != model.StateRinging || got.Direction != "outgoing" {
				t.Fatal(got)
			}
			appendLog(t, path, logEvent(at.Add(3*time.Second), "NotifyCallActive", callA))
			got = l.poll(context.Background(), at.Add(4*time.Second), true, fallback)
			if got.State != model.StateActive || got.Direction != "outgoing" || len(l.calls) != 1 {
				t.Fatal(got, l.calls)
			}
		})
	}
}

func TestTeamsRotationPartialLinesAndTruncation(t *testing.T) {
	l, path, at := newLogHarness(t)
	line := logEvent(at.Add(time.Second), "reportIncomingCall", callA)
	appendLog(t, path, line[:len(line)/2])
	if got := l.poll(context.Background(), at.Add(2*time.Second), true, idleTeams(at)); got.State != model.StateInactive {
		t.Fatal("partial line fired", got)
	}
	appendLog(t, path, line[len(line)/2:])
	if got := l.poll(context.Background(), at.Add(3*time.Second), true, idleTeams(at)); got.State != model.StateRinging {
		t.Fatal(got)
	}
	// Keep the last end in the old file and the new ring in its successor.
	appendLog(t, path, logEvent(at.Add(4*time.Second), "reportCallEnded", callA))
	rotated := filepath.Join(l.dir, "MSTeams_2026-11-13_10-00-05.02.log")
	appendLog(t, rotated, logEvent(at.Add(5*time.Second), "RequestNewOutgoingCall", callB))
	if got := l.poll(context.Background(), at.Add(6*time.Second), true, idleTeams(at)); got.State != model.StateRinging || got.Direction != "outgoing" {
		t.Fatal(got)
	}
	if err := os.WriteFile(rotated, []byte(logEvent(at.Add(7*time.Second), "reportCallEnded", callB)), 0600); err != nil {
		t.Fatal(err)
	}
	if got := l.poll(context.Background(), at.Add(8*time.Second), true, idleTeams(at)); got.State != model.StateInactive {
		t.Fatal("truncation", got)
	}
}

func TestTeamsReadsRingBeforeWriterCloses(t *testing.T) {
	l, path, at := newLogHarness(t)
	writer, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()

	if _, err := writer.WriteString(logEvent(at.Add(time.Second), "reportIncomingCall", callB)); err != nil {
		t.Fatal(err)
	}
	got := l.poll(context.Background(), at.Add(2*time.Second), true, idleTeams(at))
	if got.State != model.StateRinging || got.Direction != "incoming" {
		t.Fatal("missed incoming call while the log was open", got)
	}
}

func TestTeamsTimeoutExitAndUnavailableLogs(t *testing.T) {
	for _, mode := range []string{"timeout", "exit", "missing"} {
		t.Run(mode, func(t *testing.T) {
			l, path, at := newLogHarness(t)
			appendLog(t, path, logEvent(at.Add(time.Second), "reportIncomingCall", callA))
			l.poll(context.Background(), at.Add(2*time.Second), true, idleTeams(at))
			now, running := at.Add(3*time.Second), true
			switch mode {
			case "timeout":
				now = at.Add(teamsRingTTL + time.Second)
			case "exit":
				running = false
			case "missing":
				l.dir = filepath.Join(l.dir, "missing")
			}
			got := l.poll(context.Background(), now, running, idleTeams(at))
			if got.State != model.StateInactive || len(l.calls) != 0 {
				t.Fatal("stale ringing", got)
			}
		})
	}
}

func TestTeamsBoundsAndIgnoresStaleEvents(t *testing.T) {
	l, path, at := newLogHarness(t)
	appendLog(t, path, strings.Repeat("x", teamsMaxLine+10)+"\n"+logEvent(at.Add(-time.Second), "reportIncomingCall", callA))
	if got := l.poll(context.Background(), at.Add(time.Second), true, idleTeams(at)); got.State != model.StateInactive {
		t.Fatal(got)
	}
	appendLog(t, path, logEvent(at.Add(2*time.Second), "reportIncomingCall", callB))
	if got := l.poll(context.Background(), at.Add(3*time.Second), true, idleTeams(at)); got.State != model.StateRinging {
		t.Fatal(got)
	}
}

func TestTeamsExistingMeetingTakesPriorityOverIncomingRing(t *testing.T) {
	l, path, at := newLogHarness(t)
	meeting := idleTeams(at)
	meeting.State = model.StateActive
	l.poll(context.Background(), at.Add(time.Second), true, meeting)
	appendLog(t, path, logEvent(at.Add(2*time.Second), "reportIncomingCall", callA))
	if got := l.poll(context.Background(), at.Add(3*time.Second), true, meeting); got.State != model.StateActive {
		t.Fatal(got)
	}
}

func TestTeamsOutgoingIDAssignmentDoesNotLeavePhantomRing(t *testing.T) {
	l, path, at := newLogHarness(t)
	appendLog(t, path, logEvent(at.Add(time.Second), "RequestNewOutgoingCall", ""))
	appendLog(t, path, logEvent(at.Add(2*time.Second), "RequestNewOutgoingCallWithOptions", callA))
	appendLog(t, path, logEvent(at.Add(3*time.Second), "RequestNewOutgoingCall", ""))
	if got := l.poll(context.Background(), at.Add(4*time.Second), true, idleTeams(at)); got.State != model.StateRinging || len(l.calls) != 1 {
		t.Fatal(got, l.calls)
	}
	appendLog(t, path, logEvent(at.Add(5*time.Second), "reportCallEnded", callA))
	if got := l.poll(context.Background(), at.Add(6*time.Second), true, idleTeams(at)); got.State != model.StateInactive || len(l.calls) != 0 {
		t.Fatal(got, l.calls)
	}
}

func TestTeamsMissingEndCannotKeepActiveWithoutOtherEvidence(t *testing.T) {
	l, path, at := newLogHarness(t)
	appendLog(t, path, logEvent(at.Add(time.Second), "reportIncomingCall", callA))
	appendLog(t, path, logEvent(at.Add(2*time.Second), "reportCallAccepted", callA))
	if got := l.poll(context.Background(), at.Add(3*time.Second), true, idleTeams(at)); got.State != model.StateActive {
		t.Fatal(got)
	}
	if got := l.poll(context.Background(), at.Add(13*time.Second), true, idleTeams(at)); got.State != model.StateInactive {
		t.Fatal("stale log-only active call", got)
	}
}
