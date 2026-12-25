//go:build linux && cgo && pipewire

// Thin glue over libpipewire. All PipeWire objects live on a pw_thread_loop; the
// functions called from Go take its lock. Audio is handed to Go from the data
// thread through soundmanCapture / soundmanPlayback.

#include <errno.h>
#include <pthread.h>
#include <signal.h>
#include <stdarg.h>
#include <stdatomic.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <time.h>

#include <pipewire/pipewire.h>
#include <pipewire/extensions/metadata.h>
#include <spa/node/io.h>
#include <spa/param/audio/format-utils.h>
#include <spa/pod/iter.h>
#include <spa/utils/result.h>
#include <spa/utils/string.h>

#include "_cgo_export.h"

#define SM_TIMEOUT_NSEC (5 * SPA_NSEC_PER_SEC)

struct sm_node {
	uint32_t id;
	char *name;
	char *description;
	char *media_class;
};

struct sm_link {
	uint32_t id, output_node, input_node;
};

/* sm_timing is the clock of the previous graph cycle; only the data thread uses it. */
struct sm_timing {
	bool valid;
	uint32_t clock_id;
	uint64_t next_position;
	uint64_t xrun;
	bool audible; /* the previous cycle captured sound */
};

struct sm_pw {
	struct pw_thread_loop *loop;
	struct pw_context *context;
	struct pw_core *core;
	struct spa_hook core_listener;
	struct pw_registry *registry;
	struct spa_hook registry_listener;

	struct pw_metadata *metadata; /* the session manager's "default" metadata */
	struct spa_hook metadata_listener;
	uint32_t metadata_id;
	char *default_sink;    /* default.audio.sink (JSON) */
	char *configured_sink; /* default.configured.audio.sink (JSON) */

	struct sm_node *nodes;
	size_t n_nodes, cap_nodes;
	struct sm_link *links;
	size_t n_links, cap_links;

	int synced_seq;

	struct pw_stream *capture, *playback;
	struct spa_hook capture_listener, playback_listener;
	uintptr_t handle;
	uint32_t channels;
	uint32_t output_id;
	/* The graph's clock as seen by each stream; NULL while it is not scheduled. */
	struct spa_io_position *_Atomic capture_position;
	struct spa_io_position *_Atomic playback_position;
	struct sm_timing timing;

	char error[256]; /* first fatal error; empty while healthy */
};

static void fail(struct sm_pw *s, const char *fmt, ...) __attribute__((format(printf, 2, 3)));

static void fail(struct sm_pw *s, const char *fmt, ...)
{
	if (s->error[0] == '\0') {
		va_list ap;
		va_start(ap, fmt);
		vsnprintf(s->error, sizeof(s->error), fmt, ap);
		va_end(ap);
	}
	pw_thread_loop_signal(s->loop, false);
}

static void set_str(char **dst, const char *v)
{
	free(*dst);
	*dst = v ? strdup(v) : NULL;
}

/* --- core --- */

static void on_core_done(void *data, uint32_t id, int seq)
{
	struct sm_pw *s = data;
	if (id == PW_ID_CORE) {
		s->synced_seq = seq;
		pw_thread_loop_signal(s->loop, false);
	}
}

static void on_core_error(void *data, uint32_t id, int seq, int res, const char *message)
{
	struct sm_pw *s = data;
	if (id == PW_ID_CORE)
		fail(s, "PipeWire: %s (%s)", message, spa_strerror(res));
}

static const struct pw_core_events core_events = {
	PW_VERSION_CORE_EVENTS,
	.done = on_core_done,
	.error = on_core_error,
};

/* --- metadata --- */

static int on_metadata_property(void *data, uint32_t subject, const char *key, const char *type,
				const char *value)
{
	struct sm_pw *s = data;
	if (subject != PW_ID_CORE)
		return 0;
	if (key == NULL) {
		set_str(&s->default_sink, NULL);
		set_str(&s->configured_sink, NULL);
	} else if (spa_streq(key, "default.audio.sink")) {
		set_str(&s->default_sink, value);
	} else if (spa_streq(key, "default.configured.audio.sink")) {
		set_str(&s->configured_sink, value);
	}
	pw_thread_loop_signal(s->loop, false);
	return 0;
}

static const struct pw_metadata_events metadata_events = {
	PW_VERSION_METADATA_EVENTS,
	.property = on_metadata_property,
};

static void drop_metadata(struct sm_pw *s)
{
	if (s->metadata == NULL)
		return;
	spa_hook_remove(&s->metadata_listener);
	pw_proxy_destroy((struct pw_proxy *)s->metadata);
	s->metadata = NULL;
	set_str(&s->default_sink, NULL);
	set_str(&s->configured_sink, NULL);
}

/* --- registry --- */

static void add_node(struct sm_pw *s, uint32_t id, const struct spa_dict *props)
{
	const char *name = spa_dict_lookup(props, PW_KEY_NODE_NAME);
	const char *cls = spa_dict_lookup(props, PW_KEY_MEDIA_CLASS);
	const char *desc = spa_dict_lookup(props, PW_KEY_NODE_DESCRIPTION);
	if (name == NULL)
		return;
	if (s->n_nodes == s->cap_nodes) {
		size_t cap = s->cap_nodes ? 2 * s->cap_nodes : 32;
		struct sm_node *n = realloc(s->nodes, cap * sizeof(*n));
		if (n == NULL)
			return;
		s->nodes = n;
		s->cap_nodes = cap;
	}
	s->nodes[s->n_nodes++] = (struct sm_node){id, strdup(name), strdup(desc ? desc : ""), strdup(cls ? cls : "")};
	pw_thread_loop_signal(s->loop, false);
}

static void add_link(struct sm_pw *s, uint32_t id, const struct spa_dict *props)
{
	struct sm_link l = {.id = id};
	if (!spa_atou32(spa_dict_lookup(props, PW_KEY_LINK_OUTPUT_NODE), &l.output_node, 10) ||
	    !spa_atou32(spa_dict_lookup(props, PW_KEY_LINK_INPUT_NODE), &l.input_node, 10))
		return;
	if (s->n_links == s->cap_links) {
		size_t cap = s->cap_links ? 2 * s->cap_links : 32;
		struct sm_link *n = realloc(s->links, cap * sizeof(*n));
		if (n == NULL)
			return;
		s->links = n;
		s->cap_links = cap;
	}
	s->links[s->n_links++] = l;
}

static void on_global(void *data, uint32_t id, uint32_t permissions, const char *type, uint32_t version,
		      const struct spa_dict *props)
{
	struct sm_pw *s = data;
	if (props == NULL)
		return;
	if (spa_streq(type, PW_TYPE_INTERFACE_Node)) {
		add_node(s, id, props);
	} else if (spa_streq(type, PW_TYPE_INTERFACE_Link)) {
		add_link(s, id, props);
	} else if (spa_streq(type, PW_TYPE_INTERFACE_Metadata) && s->metadata == NULL &&
		   spa_streq(spa_dict_lookup(props, PW_KEY_METADATA_NAME), "default")) {
		s->metadata = pw_registry_bind(s->registry, id, type, PW_VERSION_METADATA, 0);
		if (s->metadata == NULL)
			return;
		s->metadata_id = id;
		pw_metadata_add_listener(s->metadata, &s->metadata_listener, &metadata_events, s);
	}
}

static void on_global_remove(void *data, uint32_t id)
{
	struct sm_pw *s = data;
	for (size_t i = 0; i < s->n_nodes; i++) {
		if (s->nodes[i].id != id)
			continue;
		if (id == s->output_id)
			fail(s, "output device %s was removed", s->nodes[i].name);
		free(s->nodes[i].name);
		free(s->nodes[i].description);
		free(s->nodes[i].media_class);
		s->nodes[i] = s->nodes[--s->n_nodes];
		break;
	}
	for (size_t i = 0; i < s->n_links; i++) {
		if (s->links[i].id == id) {
			s->links[i] = s->links[--s->n_links];
			break;
		}
	}
	if (s->metadata && id == s->metadata_id)
		drop_metadata(s);
	pw_thread_loop_signal(s->loop, false);
}

static const struct pw_registry_events registry_events = {
	PW_VERSION_REGISTRY_EVENTS,
	.global = on_global,
	.global_remove = on_global_remove,
};

/* --- waiting --- */

/* wait_until waits on the loop (lock held) until cond holds, an error is recorded or
 * the timeout expires. Returns 0 when cond holds. */
static int wait_until(struct sm_pw *s, bool (*cond)(struct sm_pw *, const void *), const void *arg)
{
	struct timespec abstime;
	pw_thread_loop_get_time(s->loop, &abstime, SM_TIMEOUT_NSEC);
	while (!cond(s, arg)) {
		if (s->error[0])
			return -EIO;
		if (pw_thread_loop_timed_wait_full(s->loop, &abstime) != 0 && !cond(s, arg))
			return -ETIMEDOUT;
	}
	return 0;
}

static bool synced(struct sm_pw *s, const void *seq)
{
	return s->synced_seq == *(const int *)seq;
}

/* roundtrip waits (lock held) until the server has processed all earlier requests
 * and we have received the resulting events. */
static int roundtrip(struct sm_pw *s)
{
	int seq = pw_core_sync(s->core, PW_ID_CORE, 0);
	int res = wait_until(s, synced, &seq);
	if (res == -ETIMEDOUT)
		fail(s, "PipeWire did not respond");
	return res;
}

/* --- streams --- */

static _Atomic int64_t overloads, discontinuities, late;

int64_t sm_overloads(void) { return atomic_load(&overloads); }

int64_t sm_discontinuities(void) { return atomic_load(&discontinuities); }

int64_t sm_late(void) { return atomic_load(&late); }

/* The least time left until the next cycle was due; 0 before the first cycle. */
static _Atomic int64_t min_margin_ns = INT64_MAX;

int64_t sm_min_margin_ns(void)
{
	int64_t m = atomic_load(&min_margin_ns);
	return m == INT64_MAX ? 0 : m;
}

/* check_clock compares the clock of a cycle with that of the previous one. A cycle is
 * not run for a node that has not finished the one before, so the position jumps then. */
static void check_clock(struct sm_pw *s)
{
	struct sm_timing *t = &s->timing;
	const struct spa_io_position *pos = atomic_load(&s->capture_position);
	if (pos == NULL || (pos->clock.flags & SPA_IO_CLOCK_FLAG_FREEWHEEL)) {
		t->valid = false;
		return;
	}
	const struct spa_io_clock *c = &pos->clock;
	uint64_t xrun = 0;
#if PW_CHECK_VERSION(1, 0, 0)
	xrun = c->xrun;
#endif
	if (t->valid && t->clock_id == c->id) { /* another driver has another clock */
		if (xrun > t->xrun)
			atomic_fetch_add(&overloads, 1);
		/* A gap while nothing plays is not audible. */
		if (t->audible && c->position != t->next_position)
			atomic_fetch_add(&discontinuities, 1);
	}
	t->valid = true;
	t->clock_id = c->id;
	t->next_position = c->position + c->duration;
	t->xrun = xrun;
}

/* check_deadline runs at the end of a cycle, which is late once the next one is due. */
static void check_deadline(struct sm_pw *s)
{
	const struct spa_io_position *pos = atomic_load(&s->playback_position);
	if (pos == NULL || (pos->clock.flags & SPA_IO_CLOCK_FLAG_FREEWHEEL) || pos->clock.next_nsec == 0)
		return;
	struct timespec now;
	clock_gettime(CLOCK_MONOTONIC, &now);
	int64_t margin = (int64_t)(pos->clock.next_nsec - (uint64_t)SPA_TIMESPEC_TO_NSEC(&now));
	if (margin < atomic_load(&min_margin_ns)) /* only this thread writes it */
		atomic_store(&min_margin_ns, margin);
	if (margin < 0)
		atomic_fetch_add(&late, 1);
}

static void on_capture_io(void *data, uint32_t id, void *area, uint32_t size)
{
	struct sm_pw *s = data;
	if (id == SPA_IO_Position)
		atomic_store(&s->capture_position, size >= sizeof(struct spa_io_position) ? area : NULL);
}

static void on_playback_io(void *data, uint32_t id, void *area, uint32_t size)
{
	struct sm_pw *s = data;
	if (id == SPA_IO_Position)
		atomic_store(&s->playback_position, size >= sizeof(struct spa_io_position) ? area : NULL);
}

/* block_preemption keeps Go's preemption signal from interrupting the data thread. The Go
 * runtime sends SIGURG to threads that run Go code, and one that arrives late can hit the
 * thread while it waits for its next cycle or runs PipeWire's own code. Go unblocks the
 * signal when a thread first enters it, so this has to follow a call into Go. */
static void block_preemption(void)
{
	sigset_t set;
	sigemptyset(&set);
	sigaddset(&set, SIGURG);
	pthread_sigmask(SIG_BLOCK, &set, NULL);
}

static void on_capture_process(void *data)
{
	struct sm_pw *s = data;
	check_clock(s);
	s->timing.audible = false;
	struct pw_buffer *b = pw_stream_dequeue_buffer(s->capture);
	if (b == NULL)
		return;
	struct spa_data *d = &b->buffer->datas[0];
	if (d->data != NULL && d->chunk != NULL) {
		uint32_t off = SPA_MIN(d->chunk->offset, d->maxsize);
		uint32_t size = SPA_MIN(d->chunk->size, d->maxsize - off);
		s->timing.audible = soundmanCapture(s->handle, SPA_PTROFF(d->data, off, float), (int)(size / sizeof(float)));
		block_preemption();
	}
	pw_stream_queue_buffer(s->capture, b);
}

static void on_playback_process(void *data)
{
	struct sm_pw *s = data;
	struct pw_buffer *b = pw_stream_dequeue_buffer(s->playback);
	if (b == NULL)
		return;
	struct spa_data *d = &b->buffer->datas[0];
	if (d->data != NULL && d->chunk != NULL) {
		uint32_t stride = sizeof(float) * s->channels;
		uint32_t frames = d->maxsize / stride;
		if (b->requested)
			frames = SPA_MIN((uint32_t)b->requested, frames);
		soundmanPlayback(s->handle, d->data, (int)(frames * s->channels));
		block_preemption();
		d->chunk->offset = 0;
		d->chunk->stride = stride;
		d->chunk->size = frames * stride;
	}
	pw_stream_queue_buffer(s->playback, b);
	check_deadline(s);
}

static void stream_state(struct sm_pw *s, const char *what, enum pw_stream_state old,
			 enum pw_stream_state state, const char *error)
{
	if (state == PW_STREAM_STATE_ERROR)
		fail(s, "%s stream: %s", what, error ? error : "error");
	else if (state == PW_STREAM_STATE_UNCONNECTED && old != PW_STREAM_STATE_UNCONNECTED)
		fail(s, "%s stream disconnected by the server", what);
	pw_thread_loop_signal(s->loop, false);
}

static void on_capture_state(void *data, enum pw_stream_state old, enum pw_stream_state state, const char *error)
{
	stream_state(data, "capture", old, state, error);
}

static void on_playback_state(void *data, enum pw_stream_state old, enum pw_stream_state state, const char *error)
{
	stream_state(data, "playback", old, state, error);
}

static const struct pw_stream_events capture_events = {
	PW_VERSION_STREAM_EVENTS,
	.state_changed = on_capture_state,
	.io_changed = on_capture_io,
	.process = on_capture_process,
};

static const struct pw_stream_events playback_events = {
	PW_VERSION_STREAM_EVENTS,
	.state_changed = on_playback_state,
	.io_changed = on_playback_io,
	.process = on_playback_process,
};

static bool stream_ready(struct sm_pw *s, const void *stream)
{
	enum pw_stream_state st = pw_stream_get_state((struct pw_stream *)stream, NULL);
	return st == PW_STREAM_STATE_PAUSED || st == PW_STREAM_STATE_STREAMING;
}

/* connect_stream connects a stream (lock held) and waits until it is a node in the graph. */
static int connect_stream(struct sm_pw *s, struct pw_stream *stream, enum pw_direction dir, uint32_t rate)
{
	uint8_t buf[1024];
	struct spa_pod_builder b = SPA_POD_BUILDER_INIT(buf, sizeof(buf));
	struct spa_audio_info_raw info = {
		.format = SPA_AUDIO_FORMAT_F32,
		.rate = rate,
		.channels = s->channels,
	};
	if (s->channels == 1) {
		info.position[0] = SPA_AUDIO_CHANNEL_MONO;
	} else {
		info.position[0] = SPA_AUDIO_CHANNEL_FL;
		info.position[1] = SPA_AUDIO_CHANNEL_FR;
	}
	const struct spa_pod *params[] = {spa_format_audio_raw_build(&b, SPA_PARAM_EnumFormat, &info)};
	int res = pw_stream_connect(stream, dir, PW_ID_ANY,
				    PW_STREAM_FLAG_AUTOCONNECT | PW_STREAM_FLAG_MAP_BUFFERS | PW_STREAM_FLAG_RT_PROCESS,
				    params, 1);
	if (res < 0) {
		fail(s, "connect stream: %s", spa_strerror(res));
		return res;
	}
	res = wait_until(s, stream_ready, stream);
	if (res == -ETIMEDOUT)
		fail(s, "stream did not become ready");
	return res;
}

static struct pw_properties *stream_props(const char *node_name, const char *group, uint32_t quantum, uint32_t rate)
{
	struct pw_properties *p = pw_properties_new(PW_KEY_MEDIA_TYPE, "Audio", PW_KEY_NODE_NAME, node_name,
						    PW_KEY_NODE_GROUP, group, NULL);
	pw_properties_setf(p, PW_KEY_NODE_LATENCY, "%u/%u", quantum, rate);
	return p;
}

/* --- API used from Go --- */

void sm_init(void)
{
	pw_init(NULL, NULL);
}

struct sm_pw *sm_connect(char *err, size_t errlen)
{
	struct sm_pw *s = calloc(1, sizeof(*s));
	if (s == NULL) {
		snprintf(err, errlen, "out of memory");
		return NULL;
	}
	s->output_id = SPA_ID_INVALID;
	s->metadata_id = SPA_ID_INVALID;
	s->synced_seq = -1;
	s->loop = pw_thread_loop_new("soundman", NULL);
	if (s->loop == NULL)
		goto error_errno;
	s->context = pw_context_new(pw_thread_loop_get_loop(s->loop), NULL, 0);
	if (s->context == NULL)
		goto error_errno;
	if (pw_thread_loop_start(s->loop) < 0)
		goto error_errno;

	pw_thread_loop_lock(s->loop);
	s->core = pw_context_connect(s->context,
				     pw_properties_new(PW_KEY_APP_NAME, "soundman", NULL), 0);
	if (s->core == NULL) {
		snprintf(err, errlen, "connect to PipeWire: %s", strerror(errno));
		pw_thread_loop_unlock(s->loop);
		sm_destroy(s);
		return NULL;
	}
	pw_core_add_listener(s->core, &s->core_listener, &core_events, s);
	s->registry = pw_core_get_registry(s->core, PW_VERSION_REGISTRY, 0);
	pw_registry_add_listener(s->registry, &s->registry_listener, &registry_events, s);
	/* The first roundtrip lists the globals and binds the metadata; the second
	 * delivers its properties. */
	if (roundtrip(s) < 0 || roundtrip(s) < 0) {
		snprintf(err, errlen, "%s", s->error);
		pw_thread_loop_unlock(s->loop);
		sm_destroy(s);
		return NULL;
	}
	pw_thread_loop_unlock(s->loop);
	return s;

error_errno:
	snprintf(err, errlen, "set up PipeWire client: %s", strerror(errno));
	sm_destroy(s);
	return NULL;
}

/* sm_find_node returns the id of the node with the given name, or -1. The media
 * class is copied to cls. */
int64_t sm_find_node(struct sm_pw *s, const char *name, char *cls, size_t clslen)
{
	int64_t id = -1;
	pw_thread_loop_lock(s->loop);
	for (size_t i = 0; i < s->n_nodes; i++) {
		if (spa_streq(s->nodes[i].name, name)) {
			id = s->nodes[i].id;
			snprintf(cls, clslen, "%s", s->nodes[i].media_class);
			break;
		}
	}
	pw_thread_loop_unlock(s->loop);
	return id;
}

/* sm_find_sink returns how many sinks have the given description. The name of the last
 * one is copied to name. */
int64_t sm_find_sink(struct sm_pw *s, const char *description, char *name, size_t len)
{
	int64_t found = 0;
	pw_thread_loop_lock(s->loop);
	for (size_t i = 0; i < s->n_nodes; i++) {
		const struct sm_node *n = &s->nodes[i];
		if (!spa_streq(n->description, description) ||
		    (!spa_strstartswith(n->media_class, "Audio/Sink") && !spa_streq(n->media_class, "Audio/Duplex")))
			continue;
		snprintf(name, len, "%s", n->name);
		found++;
	}
	pw_thread_loop_unlock(s->loop);
	return found;
}

struct rate_query {
	int32_t current;   /* from Format, set while the node is configured */
	int32_t preferred; /* default of the first EnumFormat with a rate */
};

static void on_rate_param(void *data, int seq, uint32_t id, uint32_t index, uint32_t next,
			  const struct spa_pod *param)
{
	struct rate_query *q = data;
	if (param == NULL || !spa_pod_is_object(param))
		return;
	const struct spa_pod_prop *prop = spa_pod_find_prop(param, NULL, SPA_FORMAT_AUDIO_rate);
	if (prop == NULL)
		return;
	/* The rate is a plain value or a choice, whose first value is the default. */
	uint32_t n_vals, choice;
	int32_t rate;
	const struct spa_pod *val = spa_pod_get_values(&prop->value, &n_vals, &choice);
	if (n_vals == 0 || spa_pod_get_int(val, &rate) < 0 || rate <= 0)
		return;
	if (id == SPA_PARAM_Format)
		q->current = rate;
	else if (id == SPA_PARAM_EnumFormat && q->preferred == 0)
		q->preferred = rate;
}

static const struct pw_node_events rate_events = {
	PW_VERSION_NODE_EVENTS,
	.param = on_rate_param,
};

/* sm_node_rate returns the sample rate that a node runs at or, while it has no format,
 * the one it prefers. Returns 0 when unknown and a negative value on errors. */
int sm_node_rate(struct sm_pw *s, uint32_t id)
{
	struct rate_query q = {0, 0};
	struct spa_hook listener;
	int res;
	pw_thread_loop_lock(s->loop);
	struct pw_node *node = pw_registry_bind(s->registry, id, PW_TYPE_INTERFACE_Node, PW_VERSION_NODE, 0);
	if (node == NULL) {
		res = -errno;
	} else {
		spa_zero(listener);
		pw_node_add_listener(node, &listener, &rate_events, &q);
		pw_node_enum_params(node, 0, SPA_PARAM_Format, 0, UINT32_MAX, NULL);
		pw_node_enum_params(node, 0, SPA_PARAM_EnumFormat, 0, UINT32_MAX, NULL);
		res = roundtrip(s);
		spa_hook_remove(&listener);
		pw_proxy_destroy((struct pw_proxy *)node);
		if (res == 0)
			res = q.current ? q.current : q.preferred;
	}
	pw_thread_loop_unlock(s->loop);
	return res;
}

struct running_query {
	struct pw_node *node;
	struct spa_hook listener;
	bool running;
};

static void on_node_info(void *data, const struct pw_node_info *info)
{
	struct running_query *q = data;
	q->running = info->state == PW_NODE_STATE_RUNNING;
}

static const struct pw_node_events info_events = {
	PW_VERSION_NODE_EVENTS,
	.info = on_node_info,
};

/* sm_apps_playing returns 1 if a running node is linked to the virtual sink, else 0.
 * Paused applications stay linked but do not run. */
int sm_apps_playing(struct sm_pw *s)
{
	struct running_query q[32]; /* more than enough to find one that runs */
	size_t n = 0;
	int playing = 0;
	pw_thread_loop_lock(s->loop);
	uint32_t sink = s->capture ? pw_stream_get_node_id(s->capture) : SPA_ID_INVALID;
	for (size_t i = 0; sink != SPA_ID_INVALID && i < s->n_links && n < SPA_N_ELEMENTS(q); i++) {
		if (s->links[i].input_node != sink)
			continue;
		struct pw_node *node = pw_registry_bind(s->registry, s->links[i].output_node,
							PW_TYPE_INTERFACE_Node, PW_VERSION_NODE, 0);
		if (node == NULL)
			continue;
		q[n] = (struct running_query){.node = node};
		pw_node_add_listener(node, &q[n].listener, &info_events, &q[n]);
		n++;
	}
	if (n > 0)
		roundtrip(s);
	for (size_t i = 0; i < n; i++) {
		playing |= q[i].running;
		spa_hook_remove(&q[i].listener);
		pw_proxy_destroy((struct pw_proxy *)q[i].node);
	}
	pw_thread_loop_unlock(s->loop);
	return playing;
}

/* sm_get_default copies default.audio.sink (configured == 0) or
 * default.configured.audio.sink (configured != 0) to out. Returns 1 when set, 0 when
 * unset, -1 when there is no "default" metadata (no session manager). */
int sm_get_default(struct sm_pw *s, int configured, char *out, size_t len)
{
	int res;
	pw_thread_loop_lock(s->loop);
	const char *v = configured ? s->configured_sink : s->default_sink;
	if (s->metadata == NULL) {
		res = -1;
	} else if (v == NULL) {
		res = 0;
	} else {
		snprintf(out, len, "%s", v);
		res = 1;
	}
	pw_thread_loop_unlock(s->loop);
	return res;
}

/* sm_set_configured_default sets (value != NULL) or clears the configured default
 * sink and waits until the server has applied it. */
int sm_set_configured_default(struct sm_pw *s, const char *value)
{
	int res = 0;
	pw_thread_loop_lock(s->loop);
	if (s->metadata == NULL) {
		fail(s, "no \"default\" metadata (is a session manager such as WirePlumber running?)");
		res = -ENOENT;
	} else {
		pw_metadata_set_property(s->metadata, PW_ID_CORE, "default.configured.audio.sink",
					 value ? "Spa:String:JSON" : NULL, value);
		res = roundtrip(s);
	}
	pw_thread_loop_unlock(s->loop);
	return res;
}

/* sm_start_capture creates the virtual sink: an input stream of class Audio/Sink. */
int sm_start_capture(struct sm_pw *s, const char *node_name, const char *group, uint32_t rate,
		     uint32_t channels, uint32_t quantum, uintptr_t handle)
{
	pw_thread_loop_lock(s->loop);
	s->handle = handle;
	s->channels = channels;
	struct pw_properties *p = stream_props(node_name, group, quantum, rate);
	pw_properties_set(p, PW_KEY_MEDIA_CLASS, "Audio/Sink");
	pw_properties_set(p, PW_KEY_NODE_DESCRIPTION, "Soundman");
	pw_properties_set(p, PW_KEY_MEDIA_NAME, "soundman capture");
	/* Without links an idle sink is not scheduled, so capture would stop whenever
	 * applications stop playing while playback keeps pulling: an underrun at the end
	 * of every sound. Keep it running like a null sink's monitor. */
	pw_properties_set(p, "node.always-process", "true");
	s->capture = pw_stream_new(s->core, "soundman capture", p);
	int res;
	if (s->capture == NULL) {
		res = -errno;
		fail(s, "create capture stream: %s", strerror(errno));
	} else {
		pw_stream_add_listener(s->capture, &s->capture_listener, &capture_events, s);
		res = connect_stream(s, s->capture, PW_DIRECTION_INPUT, rate);
	}
	pw_thread_loop_unlock(s->loop);
	return res;
}

/* sm_start_playback plays to the node target (id target_id). The target is explicit
 * and must not be substituted: following the default would feed our output back
 * into the virtual sink. */
int sm_start_playback(struct sm_pw *s, const char *node_name, const char *group, uint32_t rate,
		      uint32_t quantum, const char *target, uint32_t target_id)
{
	pw_thread_loop_lock(s->loop);
	s->output_id = target_id;
	struct pw_properties *p = stream_props(node_name, group, quantum, rate);
	pw_properties_set(p, PW_KEY_MEDIA_CATEGORY, "Playback");
	pw_properties_set(p, PW_KEY_MEDIA_NAME, "soundman output");
	pw_properties_set(p, "target.object", target);
	pw_properties_set(p, "node.dont-fallback", "true");
	pw_properties_set(p, "node.dont-move", "true");
	s->playback = pw_stream_new(s->core, "soundman output", p);
	int res;
	if (s->playback == NULL) {
		res = -errno;
		fail(s, "create playback stream: %s", strerror(errno));
	} else {
		pw_stream_add_listener(s->playback, &s->playback_listener, &playback_events, s);
		res = connect_stream(s, s->playback, PW_DIRECTION_OUTPUT, rate);
	}
	pw_thread_loop_unlock(s->loop);
	return res;
}

/* sm_stop_streams destroys both streams, removing the virtual sink. */
void sm_stop_streams(struct sm_pw *s)
{
	pw_thread_loop_lock(s->loop);
	if (s->playback) {
		spa_hook_remove(&s->playback_listener);
		pw_stream_destroy(s->playback);
		s->playback = NULL;
	}
	if (s->capture) {
		spa_hook_remove(&s->capture_listener);
		pw_stream_destroy(s->capture);
		s->capture = NULL;
	}
	atomic_store(&s->capture_position, NULL);
	atomic_store(&s->playback_position, NULL);
	s->timing = (struct sm_timing){0};
	s->output_id = SPA_ID_INVALID;
	pw_thread_loop_unlock(s->loop);
}

/* sm_error copies the first fatal error to out and returns 1, or returns 0. */
int sm_error(struct sm_pw *s, char *out, size_t len)
{
	pw_thread_loop_lock(s->loop);
	int res = s->error[0] != '\0';
	if (res)
		snprintf(out, len, "%s", s->error);
	pw_thread_loop_unlock(s->loop);
	return res;
}

void sm_destroy(struct sm_pw *s)
{
	if (s->loop) {
		sm_stop_streams(s);
		pw_thread_loop_lock(s->loop);
		drop_metadata(s);
		if (s->registry) {
			spa_hook_remove(&s->registry_listener);
			pw_proxy_destroy((struct pw_proxy *)s->registry);
		}
		if (s->core) {
			spa_hook_remove(&s->core_listener);
			pw_core_disconnect(s->core);
		}
		pw_thread_loop_unlock(s->loop);
		pw_thread_loop_stop(s->loop);
	}
	if (s->context)
		pw_context_destroy(s->context);
	if (s->loop)
		pw_thread_loop_destroy(s->loop);
	for (size_t i = 0; i < s->n_nodes; i++) {
		free(s->nodes[i].name);
		free(s->nodes[i].description);
		free(s->nodes[i].media_class);
	}
	free(s->nodes);
	free(s->links);
	free(s);
}
