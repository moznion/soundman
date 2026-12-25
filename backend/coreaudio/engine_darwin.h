#ifndef SOUNDMAN_ENGINE_DARWIN_H
#define SOUNDMAN_ENGINE_DARWIN_H

#include <stddef.h>
#include <stdint.h>

typedef struct sm_engine sm_engine;

// sm_info describes the devices an engine runs on.
typedef struct {
	char device_name[256];
	char device_uid[256];
	double sample_rate;
	double original_rate; // the output device's rate before the engine changed it; 0 if unchanged
	uint32_t buffer_frames;
	uint32_t output_channels;
	int bluetooth;
} sm_info;

// Results of sm_check.
enum {
	SM_OK = 0,
	SM_DEVICE_GONE = 1,      // the output device was disconnected
	SM_DEFAULT_CHANGED = 2,  // the default output device changed (only when following it)
	SM_RATE_CHANGED = 3,     // the output device no longer runs at the engine's sample rate
};

// sm_open sets up an engine that taps the audio of all other processes, muting their
// normal output, and plays it through the Go pipeline identified by handle to the
// output device. sm_run starts it. The device is set to sample_rate if possible;
// info->sample_rate is the rate it really runs at.
// buffer_frames is the IO buffer size to request, clamped to the supported range (0:
// system default); info->buffer_frames is the size in effect.
// output_device is a device UID or name; empty or "default" follows the default
// output device. On failure it returns NULL and writes a message to err.
sm_engine *sm_open(const char *output_device, const char *name, double sample_rate, int channels,
                   uint32_t buffer_frames, uintptr_t handle, sm_info *info, char *err, size_t errlen);

// sm_run starts the audio. On failure it returns 0 and writes a message to err; the
// engine still has to be released with sm_stop.
int sm_run(sm_engine *e, char *err, size_t errlen);

// sm_check reports whether the engine is still running on the right device.
int sm_check(sm_engine *e);

// sm_overloads returns how many processing overloads Core Audio has reported to any
// engine since the process started.
int64_t sm_overloads(void);

// sm_discontinuities returns how many times the device's time jumped between two
// callbacks while sound was playing, in any engine since the process started.
int64_t sm_discontinuities(void);

// sm_late returns how many callbacks finished only after their audio was due at the
// output device, in any engine since the process started.
int64_t sm_late(void);

// sm_max_callback_ns returns the longest time a callback took.
int64_t sm_max_callback_ns(void);

// sm_min_margin_ns returns the shortest time between the end of a callback and when its
// audio was due; negative if late, INT64_MAX if unknown.
int64_t sm_min_margin_ns(void);

// sm_callbacks returns how many times Core Audio has asked the engine for audio.
int64_t sm_callbacks(sm_engine *e);

// sm_heard reports whether the engine has captured anything but digital silence.
int sm_heard(sm_engine *e);

// sm_others_playing reports whether any other process has a running audio output,
// which may still be playing silence.
int sm_others_playing(void);

// sm_stop stops the engine, removes the tap (unmuting other processes) and
// restores the output device's sample rate unless something else changed it since.
void sm_stop(sm_engine *e);

#endif
