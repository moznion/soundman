// Draws the input and output spectrum and the peak levels.

const MIN_HZ = 20;
const MAX_HZ = 20000;
const MIN_DB = -100;
const MAX_DB = -10;
const FREQ_TICKS = [50, 100, 200, 500, 1000, 2000, 5000, 10000];
const DB_TICKS = [-80, -60, -40, -20];
const METER_MIN_DB = -60;
const MARGIN = { left: 36, right: 8, top: 8, bottom: 22 };

export class Monitor {
  // meters: {input, output}, each {bar, text}.
  constructor(canvas, meters) {
    this.canvas = canvas;
    this.meters = meters;
    this.analysers = null;
    this.pointerX = null;
    const point = (x) => {
      this.pointerX = x;
      this.draw();
    };
    canvas.addEventListener("pointermove", (e) => point(e.offsetX));
    canvas.addEventListener("pointerdown", (e) => point(e.offsetX));
    canvas.addEventListener("pointerleave", () => point(null));
    new ResizeObserver(() => this.draw()).observe(canvas);
    matchMedia("(prefers-color-scheme: dark)").addEventListener("change", () => this.draw());
  }

  attach(input, output) {
    this.analysers = { input, output };
    this.bins = new Float32Array(input.frequencyBinCount);
    this.samples = new Float32Array(input.fftSize);
  }

  start() {
    cancelAnimationFrame(this.frame);
    const tick = () => {
      this.draw();
      this.frame = requestAnimationFrame(tick);
    };
    tick();
  }

  stop() {
    cancelAnimationFrame(this.frame);
    this.analysers = null;
    this.draw();
  }

  draw() {
    const { canvas } = this;
    const { clientWidth: width, clientHeight: height } = canvas;
    const scale = devicePixelRatio;
    canvas.width = Math.round(width * scale);
    canvas.height = Math.round(height * scale);
    const g = canvas.getContext("2d");
    g.scale(scale, scale);
    const css = getComputedStyle(canvas);
    const color = (name) => css.getPropertyValue(name);
    const plot = {
      left: MARGIN.left,
      right: width - MARGIN.right,
      top: MARGIN.top,
      bottom: height - MARGIN.bottom,
    };

    this.drawGrid(g, plot, color);
    this.drawMeters();
    if (!this.analysers) return;
    const inputDb = this.trace(g, plot, this.analysers.input);
    g.lineTo(plot.right, plot.bottom);
    g.lineTo(plot.left, plot.bottom);
    g.fillStyle = color("--input");
    g.fill();
    const outputDb = this.trace(g, plot, this.analysers.output);
    g.strokeStyle = color("--output");
    g.lineWidth = 2;
    g.lineJoin = "round";
    g.stroke();
    const x = this.pointerX;
    if (x !== null && x >= plot.left && x <= plot.right) {
      const i = Math.floor(x - plot.left);
      this.drawReadout(g, plot, color, x, inputDb[i], outputDb[i]);
    }
  }

  // Marks the pointed frequency and shows its levels.
  drawReadout(g, plot, color, x, inputDb, outputDb) {
    g.strokeStyle = color("--muted");
    g.lineWidth = 1;
    g.beginPath();
    g.moveTo(x, plot.top);
    g.lineTo(x, plot.bottom);
    g.stroke();
    const hz = xToFreq(x, plot);
    const freq = hz < 1000 ? `${hz.toFixed(0)} Hz` : `${(hz / 1000).toFixed(2)} kHz`;
    const label = `${freq}   In ${inputDb.toFixed(0)} dB   Out ${outputDb.toFixed(0)} dB`;
    g.font = "12px system-ui, sans-serif";
    const width = g.measureText(label).width + 16;
    const left = Math.min(Math.max(x - width / 2, plot.left), plot.right - width);
    g.fillStyle = color("--surface");
    g.fillRect(left, plot.top, width, 24);
    g.strokeStyle = color("--border");
    g.strokeRect(left + 0.5, plot.top + 0.5, width - 1, 23);
    g.fillStyle = color("--text");
    g.textAlign = "left";
    g.fillText(label, left + 8, plot.top + 16);
  }

  drawGrid(g, plot, color) {
    g.font = "11px system-ui, sans-serif";
    g.strokeStyle = color("--grid");
    g.fillStyle = color("--muted");
    g.lineWidth = 1;
    g.beginPath();
    g.textAlign = "center";
    for (const hz of FREQ_TICKS) {
      const x = Math.round(freqToX(hz, plot)) + 0.5;
      g.moveTo(x, plot.top);
      g.lineTo(x, plot.bottom);
      g.fillText(hz < 1000 ? `${hz}` : `${hz / 1000}k`, x, plot.bottom + 15);
    }
    g.textAlign = "right";
    for (const db of DB_TICKS) {
      const y = Math.round(dbToY(db, plot)) + 0.5;
      g.moveTo(plot.left, y);
      g.lineTo(plot.right, y);
      g.fillText(`${db}`, plot.left - 6, y + 4);
    }
    g.stroke();
  }

  // Leaves the spectrum of analyser as the current path. Returns the level per pixel.
  trace(g, plot, analyser) {
    analyser.getFloatFrequencyData(this.bins);
    const binHz = analyser.context.sampleRate / analyser.fftSize;
    const levels = [];
    g.beginPath();
    for (let x = plot.left; x <= plot.right; x++) {
      const from = xToFreq(x, plot) / binHz;
      const to = xToFreq(x + 1, plot) / binHz;
      const db = this.level(from, to);
      levels.push(db);
      const y = dbToY(db, plot);
      if (x === plot.left) g.moveTo(x, y);
      else g.lineTo(x, y);
    }
    return levels;
  }

  // The level between two fractional bins: interpolated where a pixel is narrower than
  // a bin, the maximum where it covers several.
  level(from, to) {
    const { bins } = this;
    const last = bins.length - 1;
    if (from >= last) return MIN_DB;
    if (to - from < 1) {
      const i = Math.floor(from);
      const low = Math.max(bins[i], MIN_DB);
      return low + (Math.max(bins[i + 1], MIN_DB) - low) * (from - i);
    }
    let max = MIN_DB;
    for (let i = Math.floor(from); i <= Math.min(to, last); i++) max = Math.max(max, bins[i]);
    return max;
  }

  drawMeters() {
    for (const [name, { bar, text }] of Object.entries(this.meters)) {
      const db = this.analysers ? this.peak(this.analysers[name]) : -Infinity;
      bar.style.transform = `scaleX(${clamp(1 - db / METER_MIN_DB)})`;
      text.textContent = db > METER_MIN_DB ? `${db.toFixed(1)} dB` : "–";
    }
  }

  peak(analyser) {
    analyser.getFloatTimeDomainData(this.samples);
    let peak = 0;
    for (const v of this.samples) peak = Math.max(peak, Math.abs(v));
    return 20 * Math.log10(peak);
  }
}

const clamp = (v) => Math.min(Math.max(v, 0), 1);

function freqToX(hz, { left, right }) {
  return left + ((right - left) * Math.log(hz / MIN_HZ)) / Math.log(MAX_HZ / MIN_HZ);
}

function xToFreq(x, { left, right }) {
  return MIN_HZ * (MAX_HZ / MIN_HZ) ** ((x - left) / (right - left));
}

function dbToY(db, { top, bottom }) {
  return top + (bottom - top) * clamp((MAX_DB - db) / (MAX_DB - MIN_DB));
}
