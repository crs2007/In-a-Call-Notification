package detection

import (
	"testing"
	"time"

	"github.com/crs2007/callmqtt/internal/model"
)

func TestRingingTransitionsDoNotWaitForHeuristicDebounce(t *testing.T) {
	run(t, "ring answered", []step{
		{0, model.StateRinging, model.StateRinging, true},
		{time.Second, model.StateActive, model.StateActive, true},
	})
	run(t, "ring cancelled", []step{
		{0, model.StateRinging, model.StateRinging, true},
		{time.Second, model.StateInactive, model.StateInactive, true},
	})
}

func TestResolveAnsweredCallTakesPriorityOverRinging(t *testing.T) {
	ring := result("teams", model.StateRinging, 1)
	ring.Direction = "incoming"
	got := Resolve([]model.DetectionResult{result("zoom", model.StateActive, 0.85), ring})
	if got.State != model.StateActive || got.App != "zoom" || len(got.Apps) != 1 || got.Direction != "" {
		t.Fatal(got)
	}
	got = Resolve([]model.DetectionResult{result("zoom", model.StateInactive, 0.2), ring})
	if got.State != model.StateRinging || got.App != "teams" || got.Direction != "incoming" {
		t.Fatal(got)
	}
}
