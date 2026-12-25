//go:build darwin && cgo

// The engine taps the output of every process except our own with a Core Audio
// process tap (macOS 14.2+), muting their normal playback while tapped. The tap and
// the real output device are combined in a private aggregate device, so a single
// IOProc receives the tapped audio and writes the processed audio on one clock.

#import <CoreAudio/AudioHardwareTapping.h>
#import <CoreAudio/CATapDescription.h>
#import <CoreAudio/CoreAudio.h>
#import <Foundation/Foundation.h>
#include <mach/mach_time.h>
#include <math.h>
#include <pthread.h>
#include <signal.h>
#include <stdatomic.h>
#include <stdlib.h>
#include <string.h>
#include <unistd.h>

#include "_cgo_export.h"
#include "engine_darwin.h"

// Frames handed to Go per call. Larger IO buffers are processed in several chunks.
#define SM_CHUNK 4096

struct sm_engine {
	AudioObjectID output;    // the real output device
	AudioObjectID tap;
	AudioObjectID aggregate;
	AudioDeviceIOProcID proc;
	int follow_default;
	double rate;             // rate the output device runs at
	double aggregate_rate;
	double ns_per_tick;      // of mach_absolute_time
	double restore_rate;     // rate to restore on the output device; 0 if unchanged

	uintptr_t handle;
	int channels;            // pipeline channels
	UInt32 skip_in;          // input channels of the output device itself, ahead of the tap's
	float *in;               // interleaved, SM_CHUNK * channels
	float *out;

	_Atomic int64_t callbacks;
	_Atomic int heard;       // anything but digital silence was captured
	// Only touched by the IOProc:
	UInt32 last_frames;      // size of the previous buffer
	Float64 last_in, last_out; // sample times of the previous buffer; negative if unknown
	int last_audible;        // the previous buffer had sound
};

static _Atomic int64_t overloads;

int64_t sm_overloads(void) { return atomic_load(&overloads); }

static _Atomic int64_t discontinuities;

int64_t sm_discontinuities(void) { return atomic_load(&discontinuities); }

static _Atomic int64_t late, max_callback_ns;
static _Atomic int64_t min_margin_ns = INT64_MAX;

int64_t sm_late(void) { return atomic_load(&late); }

int64_t sm_max_callback_ns(void) { return atomic_load(&max_callback_ns); }

int64_t sm_min_margin_ns(void) { return atomic_load(&min_margin_ns); }

int64_t sm_callbacks(sm_engine *e) { return atomic_load(&e->callbacks); }

int sm_heard(sm_engine *e) { return atomic_load(&e->heard); }

static const AudioObjectPropertyAddress overloadAddr = {
	kAudioDeviceProcessorOverload, kAudioObjectPropertyScopeGlobal, kAudioObjectPropertyElementMain,
};

// onOverload may run on a real-time thread.
static OSStatus onOverload(AudioObjectID dev, UInt32 n, const AudioObjectPropertyAddress *a, void *ctx) {
	(void)dev; (void)n; (void)a; (void)ctx;
	atomic_fetch_add(&overloads, 1);
	return noErr;
}

static void fail(char *err, size_t errlen, const char *what, OSStatus st) {
	if (st == noErr) {
		snprintf(err, errlen, "%s", what);
		return;
	}
	// Many Core Audio errors are four-character codes.
	UInt32 be = CFSwapInt32HostToBig((UInt32)st);
	char cc[5];
	memcpy(cc, &be, 4);
	cc[4] = 0;
	int printable = 1;
	for (int i = 0; i < 4; i++) {
		if (cc[i] < 0x20 || cc[i] > 0x7e) printable = 0;
	}
	if (printable) {
		snprintf(err, errlen, "%s (OSStatus '%s')", what, cc);
	} else {
		snprintf(err, errlen, "%s (OSStatus %d)", what, (int)st);
	}
}

static AudioObjectPropertyAddress addr(AudioObjectPropertySelector sel, AudioObjectPropertyScope scope) {
	AudioObjectPropertyAddress a = {sel, scope, kAudioObjectPropertyElementMain};
	return a;
}

static OSStatus getU32(AudioObjectID obj, AudioObjectPropertySelector sel, AudioObjectPropertyScope scope, UInt32 *v) {
	AudioObjectPropertyAddress a = addr(sel, scope);
	UInt32 size = sizeof(*v);
	return AudioObjectGetPropertyData(obj, &a, 0, NULL, &size, v);
}

static OSStatus getRate(AudioObjectID dev, double *rate) {
	AudioObjectPropertyAddress a = addr(kAudioDevicePropertyNominalSampleRate, kAudioObjectPropertyScopeGlobal);
	Float64 r = 0;
	UInt32 size = sizeof(r);
	OSStatus st = AudioObjectGetPropertyData(dev, &a, 0, NULL, &size, &r);
	*rate = r;
	return st;
}

// isBluetooth reports whether a device is connected over Bluetooth. A headset lowers
// its own rate while its microphone is in use; forcing it back could disrupt a call.
static int isBluetooth(AudioObjectID dev) {
	UInt32 t = 0;
	return getU32(dev, kAudioDevicePropertyTransportType, kAudioObjectPropertyScopeGlobal, &t) == noErr &&
	       (t == kAudioDeviceTransportTypeBluetooth || t == kAudioDeviceTransportTypeBluetoothLE);
}

static OSStatus setRate(AudioObjectID dev, double rate) {
	AudioObjectPropertyAddress a = addr(kAudioDevicePropertyNominalSampleRate, kAudioObjectPropertyScopeGlobal);
	Float64 r = rate;
	OSStatus st = AudioObjectSetPropertyData(dev, &a, 0, NULL, sizeof(r), &r);
	if (st != noErr) return st;
	// The change is asynchronous.
	for (int i = 0; i < 100; i++) {
		double cur = 0;
		if (getRate(dev, &cur) == noErr && cur == rate) return noErr;
		usleep(10000);
	}
	return kAudioHardwareUnsupportedOperationError;
}

// setBufferFrames requests an IO buffer size, clamped to the supported range. Failing
// is not fatal: the device keeps its size, which the caller reads back.
static void setBufferFrames(AudioObjectID dev, UInt32 frames) {
	AudioObjectPropertyAddress a = addr(kAudioDevicePropertyBufferFrameSizeRange, kAudioObjectPropertyScopeGlobal);
	AudioValueRange range;
	UInt32 size = sizeof(range);
	if (AudioObjectGetPropertyData(dev, &a, 0, NULL, &size, &range) == noErr) {
		if (frames < range.mMinimum) frames = (UInt32)range.mMinimum;
		if (frames > range.mMaximum) frames = (UInt32)range.mMaximum;
	}
	a = addr(kAudioDevicePropertyBufferFrameSize, kAudioObjectPropertyScopeGlobal);
	AudioObjectSetPropertyData(dev, &a, 0, NULL, sizeof(frames), &frames);
}

static AudioObjectID defaultOutput(void) {
	AudioObjectID dev = kAudioObjectUnknown;
	AudioObjectPropertyAddress a = addr(kAudioHardwarePropertyDefaultOutputDevice, kAudioObjectPropertyScopeGlobal);
	UInt32 size = sizeof(dev);
	if (AudioObjectGetPropertyData(kAudioObjectSystemObject, &a, 0, NULL, &size, &dev) != noErr) {
		return kAudioObjectUnknown;
	}
	return dev;
}

// copyString returns a string property, or nil. The caller owns the result.
static NSString *copyString(AudioObjectID obj, AudioObjectPropertySelector sel) {
	AudioObjectPropertyAddress a = addr(sel, kAudioObjectPropertyScopeGlobal);
	CFStringRef s = NULL;
	UInt32 size = sizeof(s);
	if (AudioObjectGetPropertyData(obj, &a, 0, NULL, &size, &s) != noErr || s == NULL) return nil;
	return (__bridge_transfer NSString *)s;
}

// channelCount sums the channels of a device's streams in a scope.
static UInt32 channelCount(AudioObjectID dev, AudioObjectPropertyScope scope) {
	AudioObjectPropertyAddress a = addr(kAudioDevicePropertyStreamConfiguration, scope);
	UInt32 size = 0;
	if (AudioObjectGetPropertyDataSize(dev, &a, 0, NULL, &size) != noErr || size == 0) return 0;
	AudioBufferList *bl = malloc(size);
	if (bl == NULL) return 0;
	UInt32 n = 0;
	if (AudioObjectGetPropertyData(dev, &a, 0, NULL, &size, bl) == noErr) {
		for (UInt32 i = 0; i < bl->mNumberBuffers; i++) n += bl->mBuffers[i].mNumberChannels;
	}
	free(bl);
	return n;
}

// checkFloat32 verifies that the IOProc sees every stream in a scope as 32-bit float.
static int checkFloat32(AudioObjectID dev, AudioObjectPropertyScope scope) {
	AudioObjectPropertyAddress a = addr(kAudioDevicePropertyStreams, scope);
	UInt32 size = 0;
	if (AudioObjectGetPropertyDataSize(dev, &a, 0, NULL, &size) != noErr) return 0;
	UInt32 n = size / sizeof(AudioObjectID);
	if (n == 0) return 1;
	AudioObjectID *streams = malloc(size);
	if (streams == NULL) return 0;
	int ok = AudioObjectGetPropertyData(dev, &a, 0, NULL, &size, streams) == noErr;
	for (UInt32 i = 0; ok && i < n; i++) {
		AudioStreamBasicDescription f;
		UInt32 fs = sizeof(f);
		AudioObjectPropertyAddress fa = addr(kAudioStreamPropertyVirtualFormat, kAudioObjectPropertyScopeGlobal);
		ok = AudioObjectGetPropertyData(streams[i], &fa, 0, NULL, &fs, &f) == noErr &&
		     f.mFormatID == kAudioFormatLinearPCM && (f.mFormatFlags & kAudioFormatFlagIsFloat) &&
		     f.mBitsPerChannel == 32;
	}
	free(streams);
	return ok;
}

// findDevice looks up an output device by UID, then by name.
static AudioObjectID findDevice(NSString *want) {
	AudioObjectPropertyAddress a = addr(kAudioHardwarePropertyDevices, kAudioObjectPropertyScopeGlobal);
	UInt32 size = 0;
	if (AudioObjectGetPropertyDataSize(kAudioObjectSystemObject, &a, 0, NULL, &size) != noErr) return kAudioObjectUnknown;
	UInt32 n = size / sizeof(AudioObjectID);
	AudioObjectID *devs = malloc(size);
	if (devs == NULL) return kAudioObjectUnknown;
	AudioObjectID found = kAudioObjectUnknown;
	if (AudioObjectGetPropertyData(kAudioObjectSystemObject, &a, 0, NULL, &size, devs) == noErr) {
		for (int byName = 0; byName < 2 && found == kAudioObjectUnknown; byName++) {
			for (UInt32 i = 0; i < n; i++) {
				if (channelCount(devs[i], kAudioObjectPropertyScopeOutput) == 0) continue;
				NSString *s = copyString(devs[i], byName ? kAudioObjectPropertyName : kAudioDevicePropertyDeviceUID);
				if (s != nil && [s isEqualToString:want]) {
					found = devs[i];
					break;
				}
			}
		}
	}
	free(devs);
	return found;
}

int sm_others_playing(void) {
	AudioObjectPropertyAddress a = addr(kAudioHardwarePropertyProcessObjectList, kAudioObjectPropertyScopeGlobal);
	UInt32 size = 0;
	if (AudioObjectGetPropertyDataSize(kAudioObjectSystemObject, &a, 0, NULL, &size) != noErr || size == 0) return 0;
	AudioObjectID *procs = malloc(size);
	if (procs == NULL) return 0;
	int playing = 0;
	if (AudioObjectGetPropertyData(kAudioObjectSystemObject, &a, 0, NULL, &size, procs) == noErr) {
		for (UInt32 i = 0; !playing && i < size / sizeof(AudioObjectID); i++) {
			UInt32 running = 0, pid = 0;
			playing = getU32(procs[i], kAudioProcessPropertyIsRunningOutput, kAudioObjectPropertyScopeGlobal, &running) == noErr &&
			          running &&
			          getU32(procs[i], kAudioProcessPropertyPID, kAudioObjectPropertyScopeGlobal, &pid) == noErr &&
			          (pid_t)pid != getpid();
		}
	}
	free(procs);
	return playing;
}

// sampleTime returns the sample time of a time stamp, or a negative value if unknown.
static Float64 sampleTime(const AudioTimeStamp *t) {
	return t != NULL && (t->mFlags & kAudioTimeStampSampleTimeValid) ? t->mSampleTime : -1;
}

// jumped reports whether a buffer does not directly follow the previous one.
static int jumped(Float64 last, UInt32 frames, Float64 cur) {
	return last >= 0 && cur >= 0 && fabs(cur - last - frames) > 1;
}

// recordTiming updates the timing statistics at the end of a callback. Only the IOProc
// writes them, so plain loads and stores suffice.
static void recordTiming(const sm_engine *e, uint64_t start, const AudioTimeStamp *due) {
	uint64_t end = mach_absolute_time();
	int64_t took = (int64_t)((double)(end - start) * e->ns_per_tick);
	if (took > atomic_load(&max_callback_ns)) atomic_store(&max_callback_ns, took);
	if (due == NULL || !(due->mFlags & kAudioTimeStampHostTimeValid)) return;
	int64_t margin = (int64_t)((double)(int64_t)(due->mHostTime - end) * e->ns_per_tick);
	if (margin < atomic_load(&min_margin_ns)) atomic_store(&min_margin_ns, margin);
	if (margin < 0) atomic_fetch_add(&late, 1);
}

// blockPreemption keeps Go's preemption signal from interrupting this IO thread. The Go
// runtime sends SIGURG to threads that run Go code, and one that arrives late can hit the
// thread while Core Audio waits for its next cycle; audio we had written was then lost.
// Go unblocks the signal when a thread first enters it, so this has to follow a call into Go.
static void blockPreemption(void) {
	sigset_t s;
	sigemptyset(&s);
	sigaddset(&s, SIGURG);
	pthread_sigmask(SIG_BLOCK, &s, NULL);
}

static OSStatus ioproc(AudioObjectID dev, const AudioTimeStamp *now, const AudioBufferList *in,
                       const AudioTimeStamp *inTime, AudioBufferList *out, const AudioTimeStamp *outTime,
                       void *ctx) {
	(void)dev; (void)now;
	uint64_t start = mach_absolute_time();
	sm_engine *e = ctx;
	if (out == NULL || out->mNumberBuffers == 0 || out->mBuffers[0].mNumberChannels == 0) return noErr;
	UInt32 frames = out->mBuffers[0].mDataByteSize / (sizeof(float) * out->mBuffers[0].mNumberChannels);
	int ch = e->channels;

	// A gap while nothing plays is not audible.
	Float64 inPos = sampleTime(inTime), outPos = sampleTime(outTime);
	if (e->last_audible && (jumped(e->last_in, e->last_frames, inPos) || jumped(e->last_out, e->last_frames, outPos))) {
		atomic_fetch_add(&discontinuities, 1);
	}
	e->last_in = inPos;
	e->last_out = outPos;
	e->last_frames = frames;
	int audible = 0;

	for (UInt32 off = 0; off < frames; off += SM_CHUNK) {
		UInt32 n = frames - off < SM_CHUNK ? frames - off : SM_CHUNK;

		// Gather the tap's channels, which follow the output device's own inputs.
		memset(e->in, 0, sizeof(float) * n * ch);
		UInt32 base = 0;
		for (UInt32 b = 0; in != NULL && b < in->mNumberBuffers; b++) {
			const AudioBuffer *buf = &in->mBuffers[b];
			UInt32 bch = buf->mNumberChannels;
			if (bch == 0 || buf->mData == NULL) continue;
			UInt32 avail = buf->mDataByteSize / (sizeof(float) * bch);
			const float *src = buf->mData;
			for (UInt32 k = 0; k < bch; k++) {
				UInt32 idx = base + k;
				if (idx < e->skip_in || idx - e->skip_in >= (UInt32)ch) continue;
				UInt32 c = idx - e->skip_in;
				for (UInt32 f = 0; f < n && off + f < avail; f++) {
					e->in[f * ch + c] = src[(off + f) * bch + k];
				}
			}
			base += bch;
		}

		for (UInt32 i = 0; !audible && i < n * (UInt32)ch; i++) audible = e->in[i] != 0;

		soundmanProcess(e->handle, e->in, e->out, (int)n);
		blockPreemption();

		// Scatter to the first two output channels; mono is duplicated, stereo is
		// downmixed for a mono device, and further channels are silent.
		base = 0;
		UInt32 total = 0;
		for (UInt32 b = 0; b < out->mNumberBuffers; b++) total += out->mBuffers[b].mNumberChannels;
		for (UInt32 b = 0; b < out->mNumberBuffers; b++) {
			AudioBuffer *buf = &out->mBuffers[b];
			UInt32 bch = buf->mNumberChannels;
			if (bch == 0 || buf->mData == NULL) continue;
			UInt32 avail = buf->mDataByteSize / (sizeof(float) * bch);
			float *dst = buf->mData;
			for (UInt32 k = 0; k < bch; k++) {
				UInt32 idx = base + k;
				for (UInt32 f = 0; f < n && off + f < avail; f++) {
					float v = 0;
					const float *fr = &e->out[f * ch];
					if (idx < 2) {
						if (ch == 1) v = fr[0];
						else if (total == 1) v = 0.5f * (fr[0] + fr[1]);
						else v = fr[idx];
					}
					dst[(off + f) * bch + k] = v;
				}
			}
			base += bch;
		}
	}
	e->last_audible = audible;
	if (audible) atomic_store(&e->heard, 1);
	atomic_fetch_add(&e->callbacks, 1);
	recordTiming(e, start, outTime);
	return noErr;
}

void sm_stop(sm_engine *e) {
	if (e == NULL) return;
	if (e->proc != NULL) {
		AudioDeviceStop(e->aggregate, e->proc);
		AudioDeviceDestroyIOProcID(e->aggregate, e->proc);
	}
	if (e->aggregate != kAudioObjectUnknown) {
		AudioObjectRemovePropertyListener(e->aggregate, &overloadAddr, onOverload, NULL);
		AudioHardwareDestroyAggregateDevice(e->aggregate);
	}
	if (@available(macOS 14.2, *)) {
		if (e->tap != kAudioObjectUnknown) AudioHardwareDestroyProcessTap(e->tap);
	}
	if (e->restore_rate > 0) {
		UInt32 alive = 0;
		double cur = 0;
		// If something else changed the rate meanwhile, leave its choice alone.
		if (getU32(e->output, kAudioDevicePropertyDeviceIsAlive, kAudioObjectPropertyScopeGlobal, &alive) == noErr && alive &&
		    getRate(e->output, &cur) == noErr && cur == e->rate) {
			setRate(e->output, e->restore_rate);
		}
	}
	free(e->in);
	free(e->out);
	free(e);
}

// setup builds the engine; on failure it writes err and returns 0, leaving cleanup to sm_stop.
static int setup(sm_engine *e, const char *output_device, const char *name, double sample_rate, int channels,
                 UInt32 buffer_frames, sm_info *info, char *err, size_t errlen) API_AVAILABLE(macos(14.2)) {
	NSString *want = [NSString stringWithUTF8String:output_device];
	e->follow_default = want.length == 0 || [want isEqualToString:@"default"];
	e->output = e->follow_default ? defaultOutput() : findDevice(want);
	if (e->output == kAudioObjectUnknown) {
		char msg[512];
		if (e->follow_default) snprintf(msg, sizeof(msg), "no default output device");
		else snprintf(msg, sizeof(msg), "output device %s not found", output_device);
		fail(err, errlen, msg, noErr);
		return 0;
	}
	NSString *outUID = copyString(e->output, kAudioDevicePropertyDeviceUID);
	NSString *outName = copyString(e->output, kAudioObjectPropertyName);
	if (outUID == nil) {
		fail(err, errlen, "get output device UID", noErr);
		return 0;
	}

	double rate = 0;
	OSStatus st = getRate(e->output, &rate);
	if (st != noErr) {
		fail(err, errlen, "get output device sample rate", st);
		return 0;
	}
	if (sample_rate > 0 && rate != sample_rate) { // 0: follow the device
		// If the device cannot run at the wanted rate, process at its own.
		if (!isBluetooth(e->output) && setRate(e->output, sample_rate) == noErr) {
			e->restore_rate = rate;
			rate = sample_rate;
		}
	}
	e->rate = rate;

	// Exclude ourselves: tapping our own output would feed it back and mute it.
	AudioObjectID self = kAudioObjectUnknown;
	pid_t pid = getpid();
	AudioObjectPropertyAddress pa = addr(kAudioHardwarePropertyTranslatePIDToProcessObject, kAudioObjectPropertyScopeGlobal);
	UInt32 size = sizeof(self);
	st = AudioObjectGetPropertyData(kAudioObjectSystemObject, &pa, sizeof(pid), &pid, &size, &self);
	if (st != noErr || self == kAudioObjectUnknown) {
		fail(err, errlen, "look up own audio process object", st);
		return 0;
	}

	NSArray<NSNumber *> *exclude = @[ @(self) ];
	CATapDescription *desc = channels == 1 ? [[CATapDescription alloc] initMonoGlobalTapButExcludeProcesses:exclude]
	                                       : [[CATapDescription alloc] initStereoGlobalTapButExcludeProcesses:exclude];
	desc.name = [NSString stringWithFormat:@"%s tap", name];
	desc.privateTap = YES;
	desc.muteBehavior = CATapMutedWhenTapped;
	if ((st = AudioHardwareCreateProcessTap(desc, &e->tap)) != noErr) {
		e->tap = kAudioObjectUnknown;
		fail(err, errlen, "create process tap", st);
		return 0;
	}

	NSDictionary *agg = @{
		@kAudioAggregateDeviceNameKey : [NSString stringWithUTF8String:name],
		@kAudioAggregateDeviceUIDKey : [[NSUUID UUID] UUIDString],
		@kAudioAggregateDeviceMainSubDeviceKey : outUID,
		@kAudioAggregateDeviceIsPrivateKey : @YES,
		@kAudioAggregateDeviceIsStackedKey : @NO,
		@kAudioAggregateDeviceTapAutoStartKey : @YES,
		@kAudioAggregateDeviceSubDeviceListKey : @[ @{@kAudioSubDeviceUIDKey : outUID} ],
		@kAudioAggregateDeviceTapListKey : @[ @{
			@kAudioSubTapUIDKey : desc.UUID.UUIDString,
			@kAudioSubTapDriftCompensationKey : @YES,
		} ],
	};
	if ((st = AudioHardwareCreateAggregateDevice((__bridge CFDictionaryRef)agg, &e->aggregate)) != noErr) {
		e->aggregate = kAudioObjectUnknown;
		fail(err, errlen, "create aggregate device", st);
		return 0;
	}

	e->skip_in = channelCount(e->output, kAudioObjectPropertyScopeInput);
	UInt32 aggIn = channelCount(e->aggregate, kAudioObjectPropertyScopeInput);
	UInt32 aggOut = channelCount(e->aggregate, kAudioObjectPropertyScopeOutput);
	if (aggIn != e->skip_in + (UInt32)channels || aggOut == 0) {
		char msg[256];
		snprintf(msg, sizeof(msg), "unexpected aggregate device layout: %u input channel(s) (want %u), %u output channel(s)",
		         aggIn, e->skip_in + channels, aggOut);
		fail(err, errlen, msg, noErr);
		return 0;
	}
	if (!checkFloat32(e->aggregate, kAudioObjectPropertyScopeInput) ||
	    !checkFloat32(e->aggregate, kAudioObjectPropertyScopeOutput)) {
		fail(err, errlen, "device streams are not 32-bit float", noErr);
		return 0;
	}

	if (buffer_frames > 0) setBufferFrames(e->aggregate, buffer_frames);
	// Only for statistics, so not being able to listen is no reason to fail.
	AudioObjectAddPropertyListener(e->aggregate, &overloadAddr, onOverload, NULL);

	if ((st = AudioDeviceCreateIOProcID(e->aggregate, ioproc, e, &e->proc)) != noErr) {
		e->proc = NULL;
		fail(err, errlen, "create IOProc", st);
		return 0;
	}
	memset(info, 0, sizeof(*info));
	snprintf(info->device_name, sizeof(info->device_name), "%s", outName != nil ? outName.UTF8String : "");
	snprintf(info->device_uid, sizeof(info->device_uid), "%s", outUID.UTF8String);
	if ((st = getRate(e->aggregate, &e->aggregate_rate)) != noErr) {
		fail(err, errlen, "get aggregate device sample rate", st);
		return 0;
	}
	info->sample_rate = e->aggregate_rate;
	getU32(e->aggregate, kAudioDevicePropertyBufferFrameSize, kAudioObjectPropertyScopeGlobal, &info->buffer_frames);
	info->original_rate = e->restore_rate;
	info->output_channels = aggOut;
	info->bluetooth = isBluetooth(e->output);
	return 1;
}

sm_engine *sm_open(const char *output_device, const char *name, double sample_rate, int channels,
                   uint32_t buffer_frames, uintptr_t handle, sm_info *info, char *err, size_t errlen) {
	if (channels != 1 && channels != 2) {
		fail(err, errlen, "channels must be 1 or 2", noErr);
		return NULL;
	}
	if (@available(macOS 14.2, *)) {
		sm_engine *e = calloc(1, sizeof(*e));
		if (e == NULL) {
			fail(err, errlen, "out of memory", noErr);
			return NULL;
		}
		e->handle = handle;
		e->channels = channels;
		mach_timebase_info_data_t tb;
		mach_timebase_info(&tb);
		e->ns_per_tick = (double)tb.numer / tb.denom;
		e->in = calloc((size_t)SM_CHUNK * channels, sizeof(float));
		e->out = calloc((size_t)SM_CHUNK * channels, sizeof(float));
		int ok;
		if (e->in == NULL || e->out == NULL) {
			fail(err, errlen, "out of memory", noErr);
			ok = 0;
		} else {
			@autoreleasepool {
				ok = setup(e, output_device, name, sample_rate, channels, buffer_frames, info, err, errlen);
			}
		}
		if (!ok) {
			sm_stop(e);
			return NULL;
		}
		return e;
	}
	fail(err, errlen, "capturing system audio requires macOS 14.2 or later", noErr);
	return NULL;
}

int sm_run(sm_engine *e, char *err, size_t errlen) {
	OSStatus st = AudioDeviceStart(e->aggregate, e->proc);
	if (st != noErr) fail(err, errlen, "start device", st);
	return st == noErr;
}

int sm_check(sm_engine *e) {
	UInt32 v = 0;
	if (getU32(e->output, kAudioDevicePropertyDeviceIsAlive, kAudioObjectPropertyScopeGlobal, &v) != noErr || !v) {
		return SM_DEVICE_GONE;
	}
	if (e->follow_default && defaultOutput() != e->output) return SM_DEFAULT_CHANGED;
	double rate = 0;
	if (getRate(e->output, &rate) == noErr && rate != e->rate) return SM_RATE_CHANGED;
	if (getRate(e->aggregate, &rate) == noErr && rate != e->aggregate_rate) return SM_RATE_CHANGED;
	return SM_OK;
}
