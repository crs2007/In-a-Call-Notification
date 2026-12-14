package detectors

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/crs2007/callmqtt/internal/model"
)

const (
	teamsRingTTL     = 2 * time.Minute
	teamsActiveGrace = 10 * time.Second
	teamsReadBudget  = 1024 * 1024 // bounded work per detector poll
	teamsMaxLine     = 64 * 1024
)

var (
	teamsTimestamp = regexp.MustCompile(`^\d{4}-\d\d-\d\dT[0-9:.]+(?:Z|[+-]\d\d:\d\d)`)
	teamsMarker    = regexp.MustCompile(`\b(reportIncomingCall|RequestNewOutgoingCall(?:WithOptions)?|reportCallAccepted|NotifyCallAccepted|NotifyCallActive|reportCallEnded|NotifyCallEnded)\b|TeamsCallTracker: Call ended:`)
	teamsCallID    = regexp.MustCompile(`(?i)\bcall(?:id)?["']?\s*[:=]\s*["'{ ]*([a-f0-9]{8}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{12})`)
	teamsTrackerID = regexp.MustCompile(`TeamsCallTracker: Call ended: ([a-fA-F0-9-]{36})\b`)
)

type teamsEvent struct {
	at                  time.Time
	id, kind, direction string
}

// Parse only lifecycle markers, never names, titles, phone numbers or content.
// IDs stay inside the tracker and are never copied into DetectionResult.
func parseTeamsEvent(line string) (teamsEvent, bool) {
	at, err := parseTeamsTimestamp(line)
	if err != nil {
		return teamsEvent{}, false
	}
	marker := teamsMarker.FindString(line)
	if marker == "" {
		return teamsEvent{}, false
	}
	e := teamsEvent{at: at}
	if match := teamsCallID.FindStringSubmatch(line); match != nil {
		e.id = strings.ToLower(match[1])
	} else if match := teamsTrackerID.FindStringSubmatch(line); match != nil {
		e.id = strings.ToLower(match[1])
	}
	switch marker {
	case "reportIncomingCall":
		e.kind, e.direction = "ring", "incoming"
	case "RequestNewOutgoingCall", "RequestNewOutgoingCallWithOptions":
		e.kind, e.direction = "ring", "outgoing"
	case "reportCallAccepted", "NotifyCallAccepted", "NotifyCallActive":
		e.kind = "active"
	default:
		e.kind = "end"
	}
	return e, true
}

func parseTeamsTimestamp(line string) (time.Time, error) {
	stamp := teamsTimestamp.FindString(strings.TrimPrefix(line, "\ufeff"))
	return time.Parse(time.RFC3339Nano, stamp)
}

// Some Teams builds print the UTC clock with the local offset attached. The
// file name still gives the local time of its first entry. Compare that entry
// both ways before overriding the offset for this file.
func teamsPrintsUTC(file *os.File, name string, local *time.Location) (bool, error) {
	const layout = "2006-01-02_15-04-05"
	date, _, _ := strings.Cut(strings.TrimPrefix(name, "MSTeams_"), ".")
	fileClock, err := time.Parse(layout, date)
	if err != nil {
		return false, nil
	}
	var header [64]byte
	n, err := file.ReadAt(header[:], 0)
	if err != nil && err != io.EOF {
		return false, err
	}
	at, err := parseTeamsTimestamp(string(header[:n]))
	if err != nil {
		return false, nil
	}
	labelled := teamsWallClock(at.In(local)).Sub(fileClock).Abs()
	asUTC := teamsWallClock(teamsWallClock(at).In(local)).Sub(fileClock).Abs()
	// File names have second precision and may round across a second boundary.
	return asUTC <= time.Second && labelled > time.Second, nil
}

// teamsWallClock interprets the displayed clock values of at as UTC.
func teamsWallClock(at time.Time) time.Time {
	_, offset := at.Zone()
	return at.Add(time.Duration(offset) * time.Second).UTC()
}

type teamsCall struct {
	state     model.CallState
	direction string
	at        time.Time
	observed  time.Time
}

type teamsCursor struct {
	info         os.FileInfo
	offset       int64
	partial      []byte
	dropping     bool
	clockChecked bool
	printsUTC    bool
}

// teamsLog is owned by one detector and polled synchronously. It keeps no open
// files, starts at EOF, and follows both the old file's final tail and its new
// successor during rotation. No historical log is copied into the repository.
type teamsLog struct {
	dir              string
	started          time.Time
	ready            bool
	files            map[string]*teamsCursor
	calls            map[string]teamsCall
	last             map[string]time.Time
	ended            time.Time
	backgroundActive bool
}

func (l *teamsLog) apply(e teamsEvent) {
	if l.calls == nil {
		l.calls = make(map[string]teamsCall)
	}
	id := e.id
	if id == "" {
		// Some clients omit the outgoing ID until the call is established.
		// An unkeyed end must never clear an unrelated, keyed active call.
		if e.kind == "ring" && e.direction == "outgoing" {
			id = "outgoing"
		}
		if e.kind == "active" && len(l.calls) == 1 {
			for key := range l.calls {
				id = key
			}
		}
		if e.kind == "end" {
			id = "outgoing"
		}
		if id == "" {
			return
		}
	}
	if l.last == nil {
		l.last = make(map[string]time.Time)
	}
	if previous, ok := l.last[id]; ok && !e.at.After(previous) {
		return
	}
	if len(l.last) >= 256 {
		var oldestID string
		var oldest time.Time
		for key, at := range l.last {
			if oldestID == "" || at.Before(oldest) {
				oldestID, oldest = key, at
			}
		}
		delete(l.last, oldestID)
	}
	l.last[id] = e.at
	c, exists := l.calls[id]
	if exists && e.at.Before(c.at) {
		return
	}
	switch e.kind {
	case "ring":
		// Duplicate ring notifications cannot demote an answered call or
		// extend its ringing timeout indefinitely.
		if exists {
			return
		}
		if e.direction == "outgoing" {
			if id == "outgoing" {
				for _, call := range l.calls {
					if call.direction == "outgoing" {
						return
					}
				}
			} else {
				delete(l.calls, "outgoing")
			}
		}
		if len(l.calls) >= 64 {
			return
		}
		l.calls[id] = teamsCall{state: model.StateRinging, direction: e.direction, at: e.at, observed: e.at}
	case "active":
		if !exists {
			if pending, ok := l.calls["outgoing"]; ok {
				c = pending
				delete(l.calls, "outgoing")
			}
		}
		if len(l.calls) >= 64 && !exists {
			return
		}
		c.state, c.at, c.observed = model.StateActive, e.at, e.at
		l.calls[id] = c
	case "end":
		if !exists {
			// A newly assigned outgoing ID can first appear on cancellation.
			if _, ok := l.calls["outgoing"]; !ok {
				return
			}
			id = "outgoing"
		}
		delete(l.calls, id)
		if len(l.calls) == 0 {
			l.ended = e.at
		}
	}
}

func (l *teamsLog) poll(ctx context.Context, now time.Time, running bool, fallback model.DetectionResult) model.DetectionResult {
	for id, at := range l.last {
		if now.Sub(at) > teamsRingTTL {
			delete(l.last, id)
		}
	}
	if err := l.read(ctx, now, running); err != nil {
		l.calls, l.files, l.ready, l.ended = nil, nil, false, time.Time{}
		fallback.Reasons = append(fallback.Reasons, "teams call log unavailable")
		return fallback
	}
	if !running {
		l.calls, l.ended = nil, time.Time{}
		l.backgroundActive = false
		return fallback
	}
	// Sort internal IDs only to make simultaneous calls deterministic.
	ids := make([]string, 0, len(l.calls))
	for id := range l.calls {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	var ringing, active *teamsCall
	for _, id := range ids {
		c := l.calls[id]
		if c.state == model.StateRinging {
			if now.Sub(c.at) >= teamsRingTTL {
				delete(l.calls, id)
				continue
			}
			if ringing == nil {
				copy := c
				ringing = &copy
			}
		} else {
			if fallback.State == model.StateActive {
				c.observed = now
				l.calls[id] = c
			}
			if now.Sub(c.observed) >= teamsActiveGrace {
				delete(l.calls, id)
				continue
			}
			if active == nil {
				copy := c
				active = &copy
			}
		}
	}
	selected := active
	if selected == nil {
		selected = ringing
	}
	if selected != nil {
		// A meeting already detected before this ring still takes priority.
		// Do not infer this from mic use that only began during outgoing dialing.
		if selected.state == model.StateRinging && selected.direction == "incoming" && l.backgroundActive && fallback.State == model.StateActive {
			return fallback
		}
		if fallback.State != model.StateActive {
			l.backgroundActive = false
		}
		return model.DetectionResult{App: "teams", State: selected.state, Direction: selected.direction,
			Confidence: 1, Reasons: []string{"teams call lifecycle event"}, Timestamp: now}
	}
	l.backgroundActive = fallback.State == model.StateActive
	// Briefly veto stale microphone/window evidence after a confirmed end.
	if !l.ended.IsZero() && now.Sub(l.ended) < 4*time.Second {
		return model.DetectionResult{App: "teams", State: model.StateInactive, Confidence: 1,
			Reasons: []string{"teams call ended"}, Timestamp: now}
	}
	return fallback
}

func (l *teamsLog) read(ctx context.Context, now time.Time, running bool) error {
	entries, err := os.ReadDir(l.dir)
	if err != nil {
		return err
	}
	if !l.ready {
		l.started = now
		l.files = make(map[string]*teamsCursor)
	}
	budget := teamsReadBudget
	seen := make(map[string]bool)
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		if entry.IsDir() || !strings.HasPrefix(entry.Name(), "MSTeams_") || !strings.HasSuffix(entry.Name(), ".log") {
			continue
		}
		// Reject symlinks and non-regular files; the reader only needs Teams'
		// own ordinary log files.
		if entry.Type()&os.ModeSymlink != 0 {
			continue
		}
		name := entry.Name()
		file, err := os.Open(filepath.Join(l.dir, name))
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return err
		}
		consumed, err := l.readFile(file, name, now, running, budget)
		file.Close()
		if err != nil {
			return err
		}
		seen[name] = true
		budget -= consumed
	}
	for name := range l.files {
		if !seen[name] {
			delete(l.files, name)
		}
	}
	l.ready = true
	return nil
}

func (l *teamsLog) readFile(file *os.File, name string, now time.Time, running bool, budget int) (int, error) {
	// On Windows, the directory entry can report a stale size while Teams
	// keeps the file open for writing. Use metadata from the read handle.
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return 0, err
	}
	cursor := l.files[name]
	if cursor == nil || !os.SameFile(cursor.info, info) || info.Size() < cursor.offset ||
		(info.Size() == cursor.offset && !info.ModTime().Equal(cursor.info.ModTime())) {
		cursor = &teamsCursor{info: info}
		l.files[name] = cursor
	}
	if !l.ready {
		cursor.offset = info.Size()
		return 0, nil
	}
	count := min(info.Size()-cursor.offset, int64(budget))
	if count <= 0 {
		return 0, nil
	}
	if !cursor.clockChecked {
		cursor.printsUTC, err = teamsPrintsUTC(file, name, now.Location())
		if err != nil {
			return 0, err
		}
		cursor.clockChecked = true
	}
	data, err := io.ReadAll(io.NewSectionReader(file, cursor.offset, count))
	if err != nil {
		return 0, err
	}
	cursor.offset += int64(len(data))
	cursor.info = info
	for _, b := range data {
		if b == '\n' {
			if !cursor.dropping && running {
				l.applyLine(cursor, now)
			}
			cursor.partial, cursor.dropping = cursor.partial[:0], false
		} else if !cursor.dropping {
			if len(cursor.partial) >= teamsMaxLine {
				cursor.partial, cursor.dropping = cursor.partial[:0], true
			} else {
				cursor.partial = append(cursor.partial, b)
			}
		}
	}
	return len(data), nil
}

func (l *teamsLog) applyLine(cursor *teamsCursor, now time.Time) {
	event, ok := parseTeamsEvent(string(cursor.partial))
	if !ok {
		return
	}
	if cursor.printsUTC {
		event.at = teamsWallClock(event.at)
	}
	if !event.at.Before(l.started) && now.Sub(event.at) <= teamsRingTTL && !event.at.After(now.Add(5*time.Second)) {
		l.apply(event)
	}
}
