// Package detectors is the adapter between package platform and the pure
// rule engine in internal/rules: it gathers raw OS signals (visible windows,
// process names, microphone/webcam consent) into a rules.Observation and
// hands it to a compiled rule to score.
//
// Every other package under internal/ (rules, detection, engine, model)
// never imports platform/ — dependencies point inward, and platform code is
// injected as an interface the consumer defines. This package is the
// deliberate, one-place exception: its entire job is turning platform input
// into the model the rest of the tree consumes, the same role internal/mqtt
// plays for output. Nothing downstream of detectors ever needs to know a
// syscall exists.
package detectors

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/crs2007/callmqtt/internal/model"
	"github.com/crs2007/callmqtt/internal/rules"
	"github.com/crs2007/callmqtt/platform"
)

// sharedObserverTTL is how long one platform observation is reused across
// detectors built by the same New call. It only needs to outlast a single
// poll sweep (all detectors' Detect calls happen back to back on one engine
// tick), so it is measured in wall-clock time rather than a tick counter:
// there is no tick counter to key on down here, and time.Since is simpler
// than threading one through model.Detector.
const sharedObserverTTL = 500 * time.Millisecond

// Snapshot is every platform call Detect needs, injected so tests can fake
// "these windows are visible" without EnumWindows, the registry, or any OS
// permission.
type Snapshot struct {
	// Empty disables log detection (including non-Windows/test snapshots).
	TeamsLogDirectory string
	VisibleWindows    func() []platform.WindowInfo
	ProcessNames      func() map[uint32]string
	// AppsUsingMicrophone and AppsUsingWebcam take the same PID->exe-name map
	// ProcessNames just returned, so they can cross-check a ConsentStore
	// entry's owning process is actually still running without taking a
	// second, redundant process snapshot. observe already has that map in
	// hand by the time it calls these.
	AppsUsingMicrophone func(procNames map[uint32]string) []string
	AppsUsingWebcam     func(procNames map[uint32]string) []string
}

// OSSnapshot returns a Snapshot backed by the real adapter for the OS this
// binary was built for (see package platform).
func OSSnapshot() Snapshot {
	s := Snapshot{
		VisibleWindows:      platform.VisibleWindows,
		ProcessNames:        platform.ProcessNames,
		AppsUsingMicrophone: platform.AppsUsingMicrophone,
		AppsUsingWebcam:     platform.AppsUsingWebcam,
	}
	if root := os.Getenv("LOCALAPPDATA"); runtime.GOOS == "windows" && root != "" {
		s.TeamsLogDirectory = filepath.Join(root, "Packages", "MSTeams_8wekyb3d8bbwe", "LocalCache", "Microsoft", "MSTeams", "Logs")
	}
	return s
}

type platformObservation struct {
	rules.Observation
	teamsRunning bool
}

// observe gathers one rules.Observation from the platform, pairing each
// visible window's PID with its owning process name. A window whose process
// can't be named still counts as a window with an empty Proc, which simply
// never matches any rule's ProcessNames.
func (s Snapshot) observe() platformObservation {
	names := s.ProcessNames()
	wins := s.VisibleWindows()

	obs := rules.Observation{
		Windows:  make([]rules.WindowObservation, 0, len(wins)),
		MicInUse: s.AppsUsingMicrophone(names),
		CamInUse: s.AppsUsingWebcam(names),
	}
	for _, w := range wins {
		obs.Windows = append(obs.Windows, rules.WindowObservation{
			Proc:  names[w.PID],
			Title: w.Title,
		})
	}
	running := false
	for _, name := range names {
		if strings.EqualFold(name, "ms-teams.exe") {
			running = true
			break
		}
	}
	return platformObservation{Observation: obs, teamsRunning: running}
}

// sharedObserver caches one rules.Observation across every Detector built by
// the same New call, so a poll with N enabled apps observes the platform
// once instead of N times.
//
// Nothing calls Detect concurrently today, but the mutex is cheap and this
// is exactly the kind of "two calls land on the same tick from two
// goroutines someday" concern platform/windows.enumMu already guards against
// elsewhere in this codebase, so the same defensive habit applies here.
type sharedObserver struct {
	now func() time.Time
	ttl time.Duration

	mu       sync.Mutex
	last     platformObservation
	lastAt   time.Time
	hasCache bool
}

// observe returns the cached Observation if it is younger than ttl,
// otherwise it takes a fresh one via snapshot and caches that instead.
// snapshot is passed in rather than stored so that tests can still swap a
// single Detector's Snapshot between calls (see detectors_test.go's
// hysteresis test) without needing a second observer per Detector.
func (o *sharedObserver) observe(snapshot Snapshot) platformObservation {
	o.mu.Lock()
	defer o.mu.Unlock()

	now := o.now()
	if o.hasCache && now.Sub(o.lastAt) < o.ttl {
		return o.last
	}
	o.last = snapshot.observe()
	o.lastAt = now
	o.hasCache = true
	return o.last
}

// Detector implements model.Detector for exactly one app rule, scoring an
// Observation shared with every other Detector from the same New call. This
// matches how internal/engine consumes detectors: one model.Detector per
// app, so internal/detection can resolve them independently, without each
// one re-observing the platform from scratch.
type Detector struct {
	rule              rules.CompiledRule
	snapshot          Snapshot
	shared            *sharedObserver
	activeThreshold   float64
	inactiveThreshold float64
	now               func() time.Time

	// wasActive carries the previous Detect result across polls: once a
	// rule has crossed activeThreshold it is held active while its
	// confidence stays at or above inactiveThreshold *and* the app still
	// holds the microphone or webcam. The device condition is what tells
	// "the title dipped mid-call" (Meet tab switched away, mic still held)
	// apart from "the call ended and the client is just open" (Teams on
	// its Calendar tab: process + window = 0.60, above the 0.30 floor, mic
	// released). Confidence alone cannot make that distinction - every
	// shipped rule's idle score sits above the floor - which is how the
	// light used to stay red until Teams was closed (issue #2).
	wasActive bool
	teamsLog  *teamsLog
}

// App implements model.Detector.
func (d *Detector) App() string { return d.rule.App }

// Detect implements model.Detector. It never errors: a platform call that
// fails contributes no evidence rather than aborting the poll, exactly as
// the injected Snapshot functions themselves guarantee.
func (d *Detector) Detect(ctx context.Context) model.DetectionResult {
	obs := d.shared.observe(d.snapshot)
	now := d.now()
	result := d.rule.Evaluate(obs.Observation, d.activeThreshold, now)

	if d.wasActive && result.State == model.StateInactive &&
		result.Confidence >= d.inactiveThreshold && result.Signals.DeviceHeld() {
		result.State = model.StateActive
	}
	meetingWindowWithMic := result.Signals.Window && result.Signals.Mic
	if d.teamsLog != nil {
		result = d.teamsLog.poll(ctx, now, obs.teamsRunning, result)
	}
	if d.rule.App == "teams" && result.State == model.StateActive && meetingWindowWithMic {
		result.MeetingTitle = teamsMeetingTitle(obs.Windows)
	}
	d.wasActive = result.State == model.StateActive

	return result
}

// teamsSectionLabels are the labels Teams gives its own section and utility
// windows ("Calendar | Microsoft Teams", the always-open "Meet | Microsoft
// Teams"). They name a place in Teams, never a call, so they are not titles.
var teamsSectionLabels = map[string]bool{
	"activity": true, "apps": true, "approvals": true, "assignments": true,
	"bookings": true, "calendar": true, "calls": true, "chat": true,
	"communities": true, "copilot": true, "files": true, "help": true,
	"lists": true, "loop": true, "meet": true, "microsoft teams": true,
	"notifications": true, "onedrive": true, "people": true, "planner": true,
	"search": true, "settings": true, "shifts": true, "teams": true,
	"updates": true, "viva connections": true, "viva engage": true,
	"viva insights": true, "viva learning": true, "whiteboard": true,
}

// titleCandidate keeps one distinct label and remembers whether a second,
// different one was seen, which makes the title ambiguous.
type titleCandidate struct {
	value     string
	ambiguous bool
}

func (c *titleCandidate) add(label string) {
	if c.value == "" {
		c.value = label
	} else if c.value != label {
		c.ambiguous = true
	}
}

func (c titleCandidate) title() string {
	if c.ambiguous {
		return ""
	}
	return c.value
}

// teamsMeetingTitle recognizes the call window's label in the Windows
// capture. A "Meeting with <name>" window wins. Otherwise a 1:1 call window
// (the other party's name) or a scheduled meeting window (its subject),
// both titled "<label> | Microsoft Teams", is used. The main window adds a
// section ("Chat | <name> | Microsoft Teams") and section windows name a
// part of Teams, so neither counts. Two distinct labels of the same kind
// are ambiguous and yield no title rather than a guess.
func teamsMeetingTitle(windows []rules.WindowObservation) string {
	const prefix = "Meeting with "
	const suffix = " | Microsoft Teams"
	var meeting, call titleCandidate
	for _, window := range windows {
		if !strings.EqualFold(window.Proc, "ms-teams.exe") {
			continue
		}
		candidate, hasSuffix := strings.CutSuffix(window.Title, suffix)
		if !hasSuffix {
			continue
		}
		if name, hasPrefix := strings.CutPrefix(candidate, prefix); hasPrefix {
			if strings.TrimSpace(name) != "" {
				meeting.add(strings.TrimSpace(candidate))
			}
			continue
		}
		candidate = strings.TrimSpace(candidate)
		if candidate == "" || strings.Contains(candidate, " | ") || teamsSectionLabels[strings.ToLower(candidate)] {
			continue
		}
		call.add(candidate)
	}
	if meeting.value != "" {
		return meeting.title()
	}
	return call.title()
}

// New builds one model.Detector per rule in cfg whose app the enabled check
// approves, all reading the same Snapshot of platform signals on every poll.
// Every Detector built by this call shares one sharedObserver, so a poll
// sweep that calls Detect on all of them still observes the platform once
// per tick rather than once per detector.
//
// activeThreshold, inactiveThreshold and now are injected rather than read
// from a package-level clock or config, so the whole chain stays testable in
// microseconds and tunable without touching this package.
func New(cfg *rules.Config, activeThreshold, inactiveThreshold float64, enabled func(app string) bool, snapshot Snapshot, now func() time.Time) []model.Detector {
	shared := &sharedObserver{now: now, ttl: sharedObserverTTL}

	out := make([]model.Detector, 0, len(cfg.Rules))
	for _, r := range cfg.Rules {
		if !enabled(r.App) {
			continue
		}
		d := &Detector{
			rule:              r,
			snapshot:          snapshot,
			shared:            shared,
			activeThreshold:   activeThreshold,
			inactiveThreshold: inactiveThreshold,
			now:               now,
		}
		if r.App == "teams" && snapshot.TeamsLogDirectory != "" {
			d.teamsLog = &teamsLog{dir: snapshot.TeamsLogDirectory}
		}
		out = append(out, d)
	}
	return out
}
