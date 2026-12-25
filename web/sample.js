// Synthesizes the built-in sample: a four-bar loop with drums, bass and chords, whose
// wide frequency range and loud kick make the equalizer and compressor easy to hear.

const BEAT = 60 / 100;
const BEATS = 16;
const CHORDS = [
  [57, 60, 64, 67], // Am7
  [53, 57, 60, 64], // Fmaj7
  [48, 55, 60, 64], // C
  [55, 59, 62, 65], // G7
];

const hz = (note) => 440 * 2 ** ((note - 69) / 12);

export async function renderSample(sampleRate) {
  const length = Math.round(BEAT * BEATS * sampleRate);
  // Render the loop twice and keep the second pass, so that notes ringing over the
  // end of the loop are present at its beginning.
  const ctx = new OfflineAudioContext(2, 2 * length, sampleRate);
  for (const pass of [0, 1]) schedule(ctx, pass * BEAT * BEATS);
  const rendered = await ctx.startRendering();
  const loop = new AudioBuffer({ length, numberOfChannels: 2, sampleRate });
  for (const c of [0, 1]) loop.copyToChannel(rendered.getChannelData(c).subarray(length), c);
  return loop;
}

function schedule(ctx, start) {
  const noise = noiseBuffer(ctx);
  for (let beat = 0; beat < BEATS; beat++) {
    const t = start + beat * BEAT;
    const chord = CHORDS[Math.floor(beat / 4)];
    if (beat % 4 === 0) chord.forEach((note, i) => pad(ctx, t, hz(note), i % 2 ? 0.5 : -0.5));
    if (beat % 2 === 0) kick(ctx, t);
    else hit(ctx, noise, t, { freq: 1800, type: "bandpass", gain: 0.5, decay: 0.16 });
    for (const half of [0, 0.5]) {
      hit(ctx, noise, t + half * BEAT, { freq: 8000, type: "highpass", gain: half ? 0.12 : 0.07, decay: 0.05 });
      bass(ctx, t + half * BEAT, hz(chord[0] - 24 + (half && beat % 4 === 3 ? 12 : 0)));
    }
  }
}

function envelope(ctx, t, peak, decay, attack = 0.003) {
  const g = ctx.createGain();
  g.gain.setValueAtTime(0, t);
  g.gain.linearRampToValueAtTime(peak, t + attack);
  g.gain.setTargetAtTime(0, t + attack, decay / 3);
  return g;
}

function kick(ctx, t) {
  const osc = ctx.createOscillator();
  osc.frequency.setValueAtTime(140, t);
  osc.frequency.exponentialRampToValueAtTime(48, t + 0.09);
  osc.connect(envelope(ctx, t, 0.6, 0.3)).connect(ctx.destination);
  osc.start(t);
  osc.stop(t + 0.6);
}

function hit(ctx, buffer, t, { freq, type, gain, decay }) {
  const src = new AudioBufferSourceNode(ctx, { buffer });
  const filter = new BiquadFilterNode(ctx, { type, frequency: freq });
  src.connect(filter).connect(envelope(ctx, t, gain, decay)).connect(ctx.destination);
  src.start(t);
  src.stop(t + 0.5);
}

function bass(ctx, t, frequency) {
  const osc = new OscillatorNode(ctx, { type: "sawtooth", frequency });
  const filter = new BiquadFilterNode(ctx, { type: "lowpass", frequency: 500, Q: 3 });
  osc.connect(filter).connect(envelope(ctx, t, 0.2, 0.28)).connect(ctx.destination);
  osc.start(t);
  osc.stop(t + 0.6);
}

function pad(ctx, t, frequency, pan) {
  const filter = new BiquadFilterNode(ctx, { type: "lowpass", frequency: 2600 });
  const panner = new StereoPannerNode(ctx, { pan });
  filter.connect(envelope(ctx, t, 0.045, 4, 0.08)).connect(panner).connect(ctx.destination);
  for (const detune of [-7, 7]) {
    const osc = new OscillatorNode(ctx, { type: "sawtooth", frequency, detune });
    osc.connect(filter);
    osc.start(t);
    osc.stop(t + 4 * BEAT + 1);
  }
}

function noiseBuffer(ctx) {
  const buffer = ctx.createBuffer(1, ctx.sampleRate / 2, ctx.sampleRate);
  const data = buffer.getChannelData(0);
  for (let i = 0; i < data.length; i++) data[i] = Math.random() * 2 - 1;
  return buffer;
}
