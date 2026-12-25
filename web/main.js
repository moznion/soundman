import { Engine } from "./engine.js";
import { Monitor } from "./monitor.js";
import { PRESETS } from "./presets.js";
import { renderSample } from "./sample.js";

const APPLY_DELAY_MS = 300;
const DEFAULT_RATE = 48000; // for validation until the audio context exists

const $ = (id) => document.getElementById(id);
const encoder = new TextEncoder();
const decoder = new TextDecoder();

const monitor = new Monitor($("spectrum"), {
  input: { bar: $("input-bar"), text: $("input-peak") },
  output: { bar: $("output-bar"), text: $("output-peak") },
});

let wasm; // ArrayBuffer of soundman.wasm
let validator; // Engine on this thread, only used to validate
let validConfig; // the last valid configuration, UTF-8
let effectsOn = true;
let graph; // promise of the audio graph, created on the first play
let stopSource; // stops the playing source; undefined while stopped
let session = 0; // incremented to cancel a start in progress
let applyTimer;

// --- Audio graph: source -> input (analyser) -> soundman -> output (analyser) -> speakers

async function createGraph() {
  if (!window.AudioWorkletNode) {
    throw new Error("This browser does not support AudioWorklet, or the page is not served over HTTPS.");
  }
  const ctx = new AudioContext({ latencyHint: "playback" });
  try {
    await ctx.audioWorklet.addModule("worklet.js");
    const node = new AudioWorkletNode(ctx, "soundman", {
      channelCount: 2,
      channelCountMode: "explicit",
      outputChannelCount: [2],
      processorOptions: { wasm },
    });
    await new Promise((resolve, reject) => {
      node.port.onmessage = ({ data }) => {
        if (data.type === "ready") resolve();
        else if (data.type === "log") console.error(decoder.decode(data.bytes));
        else if (data.type === "error") {
          const error = new Error(data.text ?? decoder.decode(data.bytes));
          reject(error); // no effect once ready
          fail(error);
        }
      };
      node.onprocessorerror = () => reject(new Error("The audio processor could not be started."));
    });
    const analyser = { fftSize: 8192, smoothingTimeConstant: 0.75, channelCount: 2 };
    const input = new AnalyserNode(ctx, analyser);
    const output = new AnalyserNode(ctx, analyser);
    input.connect(node).connect(output).connect(ctx.destination);
    const g = { ctx, node, input, output };
    sendConfig(g);
    sendBypass(g);
    return g;
  } catch (e) {
    ctx.close();
    throw e;
  }
}

function sendConfig({ node }) {
  if (validConfig) node.port.postMessage({ type: "config", yaml: validConfig });
}

function sendBypass({ node }) {
  node.port.postMessage({ type: "bypass", bypass: !effectsOn });
}

// Sends to the graph if there is one; createGraph sends the latest state by itself.
function notify(send) {
  graph?.then(send, () => {});
}

// --- Sources. Each returns a function that stops it.

const player = $("player");
let playerNode; // an <audio> element can be connected only once
let sampleBuffer;

const sources = {
  async sample({ ctx, input }) {
    sampleBuffer ??= await renderSample(ctx.sampleRate);
    const src = new AudioBufferSourceNode(ctx, { buffer: sampleBuffer, loop: true });
    src.connect(input);
    src.start();
    return () => {
      src.stop();
      src.disconnect();
    };
  },

  async file({ ctx, input }) {
    if (!player.src) throw new Error("Choose an audio file first.");
    playerNode ??= ctx.createMediaElementSource(player);
    playerNode.connect(input);
    const stop = () => {
      player.pause();
      playerNode.disconnect();
    };
    try {
      await player.play();
    } catch (e) {
      stop();
      if (e.name === "NotSupportedError") throw new Error("This browser cannot play the file.");
      throw e;
    }
    return stop;
  },

  async mic({ ctx, input }) {
    let stream;
    try {
      stream = await navigator.mediaDevices.getUserMedia({
        // Voice processing would alter the sound before soundman gets it.
        audio: { echoCancellation: false, noiseSuppression: false, autoGainControl: false },
      });
    } catch (e) {
      throw new Error(`The microphone is not available: ${e.message}`);
    }
    const src = ctx.createMediaStreamSource(stream);
    src.connect(input);
    return () => {
      src.disconnect();
      for (const track of stream.getTracks()) track.stop();
    };
  },
};

// --- Playback

async function play() {
  stop();
  const id = ++session;
  setPlaying(true);
  setStatus("");
  try {
    graph ??= createGraph();
    const g = await graph.catch((e) => {
      graph = undefined; // retry on the next play
      throw e;
    });
    if (id !== session) return;
    await g.ctx.resume();
    if (id !== session) return;
    const stopThis = await sources[selectedSource()](g);
    if (id !== session) {
      stopThis();
      return;
    }
    stopSource = stopThis;
    monitor.attach(g.input, g.output);
    monitor.start();
  } catch (e) {
    if (id === session) fail(e);
  }
}

function stop() {
  session++;
  stopSource?.();
  stopSource = undefined;
  monitor.stop();
  setPlaying(false);
  setStatus("");
}

function fail(error) {
  console.error(error);
  stop();
  setStatus(error.message, true);
}

let playing = false;

function setPlaying(value) {
  playing = value;
  $("play").textContent = value ? "Stop" : "Play";
}

function setStatus(text, isError = false) {
  $("status").textContent = text;
  $("status").classList.toggle("error", isError);
}

const selectedSource = () => document.querySelector("input[name=source]:checked").value;

function updateSourcePanels() {
  $("file-panel").hidden = selectedSource() !== "file";
  $("mic-note").hidden = selectedSource() !== "mic";
}

// --- Configuration

function applyConfig() {
  clearTimeout(applyTimer);
  const yaml = encoder.encode($("config").value);
  const status = $("config-status");
  let error;
  try {
    error = validator.validate(yaml, DEFAULT_RATE);
  } catch (e) {
    error = encoder.encode(`${e}. Reload the page.`);
  }
  status.classList.toggle("error", error !== null);
  $("config").setAttribute("aria-invalid", String(error !== null));
  if (error) {
    status.textContent = decoder.decode(error);
    return;
  }
  status.textContent = "Valid";
  validConfig = yaml;
  notify(sendConfig);
}

async function fetchOk(url) {
  const response = await fetch(url);
  if (!response.ok) throw new Error(`${url}: HTTP ${response.status}`);
  return response;
}

// --- Events

$("play").addEventListener("click", () => (playing ? stop() : play()));

$("effects").addEventListener("click", () => {
  effectsOn = !effectsOn;
  $("effects").setAttribute("aria-pressed", String(effectsOn));
  $("effects").textContent = `Effects: ${effectsOn ? "on" : "off"}`;
  notify(sendBypass);
});

$("source").addEventListener("change", () => {
  updateSourcePanels();
  const wasPlaying = playing;
  stop();
  if (wasPlaying && (selectedSource() !== "file" || player.src)) play();
});

$("file").addEventListener("change", () => {
  const [file] = $("file").files;
  if (!file) return;
  stop();
  if (player.src) URL.revokeObjectURL(player.src);
  player.src = URL.createObjectURL(file);
  player.hidden = false;
  play();
});

// The player's own controls: its audio reaches the speakers only through the graph.
player.addEventListener("play", () => {
  if (!playing) play();
});

$("config").addEventListener("input", () => {
  clearTimeout(applyTimer);
  applyTimer = setTimeout(applyConfig, APPLY_DELAY_MS);
});

// --- Startup

async function init() {
  updateSourcePanels(); // browsers restore the selected source on reload
  monitor.draw();
  const [wasmResponse, exampleResponse] = await Promise.all([fetchOk("soundman.wasm"), fetchOk("example.yaml")]);
  wasm = await wasmResponse.arrayBuffer();
  const presets = { example: await exampleResponse.text(), ...PRESETS };
  validator = await Engine.create(wasm, (bytes) => console.error(decoder.decode(bytes)));

  const loadPreset = () => {
    $("config").value = presets[$("preset").value];
    applyConfig();
  };
  $("preset").addEventListener("change", loadPreset);
  loadPreset();
  $("play").disabled = false;
}

init().catch((e) => {
  console.error(e);
  $("config-status").textContent = "";
  setStatus(`The demo could not be loaded: ${e.message}`, true);
});
