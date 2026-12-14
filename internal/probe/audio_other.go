//go:build !windows

package probe

// audioOut is Windows-only capture instrumentation; elsewhere the probe
// prints no [audio-out] section rather than a misleading "0 in use".
func audioOut(map[uint32]string) ([]string, bool) { return nil, false }
