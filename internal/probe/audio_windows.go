//go:build windows

package probe

import (
	"fmt"

	platformwindows "github.com/crs2007/callmqtt/platform/windows"
)

// audioOut lists processes with an active playback stream and their peak
// level. It is capture instrumentation only; no detection rule scores it.
func audioOut(names map[uint32]string) ([]string, bool) {
	var out []string
	for _, s := range platformwindows.AudioSessions(names) {
		out = append(out, fmt.Sprintf("%s peak=%.3f", s.Exe, s.Peak))
	}
	return out, true
}
