package windows

// AudioSession is one process with an active audio playback stream and the
// loudest instantaneous peak (0..1) across its sessions at sample time.
type AudioSession struct {
	Exe  string
	Peak float32
}
