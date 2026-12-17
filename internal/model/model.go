// Package model defines the vocabulary shared by every layer of CallMQTT:
// what a detector observes, and what "in a call" resolves to.
//
// It deliberately depends on nothing. Everything else in the project may
// import it; it imports no other package in the project.
package model

import (
	"context"
	"time"
)

// CallState describes the detected call lifecycle.
type CallState string

const (
	// StateUnknown means no detector could form an opinion — typically at
	// startup, or when every signal source failed. It is never published as
	// an active state: when in doubt, the light stays off.
	StateUnknown CallState = "unknown"

	// StateInactive means the user is demonstrably not in a call.
	StateInactive CallState = "inactive"

	// StateRinging includes incoming alerts and outgoing dialing/waiting.
	StateRinging CallState = "ringing"

	// StateActive means the user is in a call.
	StateActive CallState = "active"
)

// Signal is one piece of weak evidence contributing to a confidence score,
// such as "the Teams process is running" or "something holds the microphone".
// No single signal is ever sufficient on its own.
type Signal struct {
	Name   string
	Weight float64
}

// MatchedSignals records which of a rule's signal categories contributed to
// a DetectionResult's Confidence. It is the machine-readable twin of
// Reasons: the detector's hysteresis needs to know whether the app still
// holds a capture device, and matching Reasons strings for that would be
// fragile. Like Reasons, it never carries a window title.
type MatchedSignals struct {
	Process bool
	Window  bool
	Mic     bool
	Cam     bool
}

// DeviceHeld reports whether the app currently holds the microphone or the
// webcam. These are the only signals the OS withdraws when a call ends —
// the process keeps running and its windows keep their titles — so they
// are what "still in the call" has to be judged by.
func (m MatchedSignals) DeviceHeld() bool { return m.Mic || m.Cam }

// DetectionResult is one detector's opinion about one application.
//
// Reasons carries the human-readable signal names that produced Confidence,
// so `callmqtt diagnose` can explain a verdict without re-running detection.
// Reasons contains only signal names. A recognized meeting title travels
// separately so it can be included in MQTT only when enabled.
type DetectionResult struct {
	App          string
	State        CallState
	Direction    string // incoming/outgoing when known; never a caller identity
	MeetingTitle string
	Confidence   float64
	Reasons      []string
	Signals      MatchedSignals
	Timestamp    time.Time
}

// Detector reports whether one application is currently in a call.
//
// Detect never returns an error. A signal source that fails contributes no
// confidence and is noted in Reasons; the agent keeps running with degraded
// detection rather than going dark.
type Detector interface {
	App() string
	Detect(ctx context.Context) DetectionResult
}

// ClampConfidence constrains a summed confidence score to [0, 1].
func ClampConfidence(score float64) float64 {
	if score < 0 {
		return 0
	}
	if score > 1 {
		return 1
	}
	return score
}
