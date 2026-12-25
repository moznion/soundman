// Package coreaudio runs a pipeline on macOS with Core Audio.
//
// It taps the audio of every other process with a process tap (macOS 14.2+),
// which mutes their normal playback while tapped, and plays the processed audio
// to the real output device. Unlike the PulseAudio backend there is no virtual
// device and the default output device is left alone; the tap is removed when
// the process exits, even on a crash.
//
// The first run asks for the "System Audio Recording" permission for the
// terminal (or other app) that started soundman. Without it the tap delivers
// silence.
package coreaudio

import "log/slog"

// Options configures the backend.
type Options struct {
	// SampleRate is set on the output device while running, if possible. A Bluetooth
	// device keeps its own rate, which drops while its microphone is in use. 0 leaves
	// the rate of any device alone and follows it.
	SampleRate int
	Channels   int
	// BufferFrames is the IO buffer size to request, clamped to what the device
	// supports. 0 keeps the system's default.
	BufferFrames int
	// OutputDevice is the UID or name of the device to play to. Empty or "default"
	// follows the default output device, moving along when it changes.
	OutputDevice string
	// Name labels the tap and the private aggregate device.
	Name string
	// Prepare sets the pipeline up for the rate and buffer size the output device
	// actually runs at. It is called before audio starts to flow, also on each restart.
	// Without it, a device that does not run at SampleRate is an error.
	Prepare func(sampleRate, bufferFrames int) error
	// RecordDir, if set, is where the last minute of captured (in.wav) and played
	// (out.wav) audio is written when Run returns.
	RecordDir string
	Logger    *slog.Logger
}
