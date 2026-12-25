// Loads soundman.wasm (cmd/soundman-wasm) and wraps its exports.
//
// It runs both on the page, to validate configurations, and in an AudioWorklet, to
// process audio. Worklets lack TextEncoder, TextDecoder, crypto and performance, so
// text goes in and out as UTF-8 bytes.

const ERRNO_BADF = 8;
const ERRNO_NOSYS = 52;

// The part of WASI preview 1 that the Go runtime needs. The module has no files,
// arguments or environment; stdout and stderr (Go panics) go to onOutput.
function wasi(getMemory, onOutput) {
  const view = () => new DataView(getMemory().buffer);
  const twoZeros = (a, b) => {
    view().setUint32(a, 0, true);
    view().setUint32(b, 0, true);
    return 0;
  };
  return {
    args_sizes_get: twoZeros,
    environ_sizes_get: twoZeros,
    args_get: () => 0,
    environ_get: () => 0,
    sched_yield: () => 0,
    fd_prestat_get: () => ERRNO_BADF, // no preopened directories
    clock_time_get(_id, _precision, out) {
      view().setBigUint64(out, BigInt(Date.now()) * 1000000n, true);
      return 0;
    },
    random_get(ptr, len) {
      // Only seeds Go's hash maps, so it need not be cryptographically secure.
      const bytes = new Uint8Array(getMemory().buffer, ptr, len);
      for (let i = 0; i < len; i++) bytes[i] = Math.random() * 256;
      return 0;
    },
    fd_write(_fd, iovs, count, written) {
      const v = view();
      let total = 0;
      for (let i = 0; i < count; i++) {
        const ptr = v.getUint32(iovs + 8 * i, true);
        const len = v.getUint32(iovs + 8 * i + 4, true);
        onOutput(new Uint8Array(v.buffer, ptr, len).slice());
        total += len;
      }
      v.setUint32(written, total, true);
      return 0;
    },
    poll_oneoff(_in, out, _count, nevents) {
      // Used for sleeping. Blocking is impossible here, so report an elapsed timer.
      new Uint8Array(getMemory().buffer, out, 32).fill(0);
      view().setUint32(nevents, 1, true);
      return 0;
    },
    proc_exit(code) {
      throw new Error(`soundman.wasm exited with code ${code}`);
    },
  };
}

export class Engine {
  // wasm: ArrayBuffer of soundman.wasm. onOutput receives stderr output as bytes.
  static async create(wasm, onOutput = () => {}) {
    const module = await WebAssembly.compile(wasm);
    let memory;
    const known = wasi(() => memory, onOutput);
    const imports = {};
    for (const { module: ns, name } of WebAssembly.Module.imports(module)) {
      imports[ns] ??= {};
      imports[ns][name] = known[name] ?? (() => ERRNO_NOSYS);
    }
    const { exports } = await WebAssembly.instantiate(module, imports);
    memory = exports.memory;
    exports._initialize();
    return new Engine(exports);
  }

  constructor(exports) {
    this.exports = exports;
    this.maxFrames = exports.max_frames();
    this.inputPtr = exports.input_ptr();
    this.outputPtr = exports.output_ptr();
    this.refreshViews();
  }

  // Growing the memory detaches existing views.
  refreshViews() {
    const { buffer } = this.exports.memory;
    if (this.buffer === buffer) return;
    this.buffer = buffer;
    this.input = new Float32Array(buffer, this.inputPtr, 2 * this.maxFrames);
    this.output = new Float32Array(buffer, this.outputPtr, 2 * this.maxFrames);
  }

  // The methods below return null on success or the error message as UTF-8 bytes.

  start(sampleRate) {
    return this.#error(this.exports.start(sampleRate));
  }

  validate(yaml, sampleRate) {
    this.#writeText(yaml);
    return this.#error(this.exports.validate(sampleRate));
  }

  load(yaml) {
    this.#writeText(yaml);
    return this.#error(this.exports.load());
  }

  setBypass(bypass) {
    this.exports.set_bypass(bypass ? 1 : 0);
  }

  // Processes one block of a stereo stream. Each argument is [left, right].
  process(input, output) {
    const frames = output[0].length;
    this.refreshViews();
    for (let i = 0; i < frames; i++) {
      this.input[2 * i] = input[0][i];
      this.input[2 * i + 1] = input[1][i];
    }
    this.exports.process(frames);
    this.refreshViews();
    for (let i = 0; i < frames; i++) {
      output[0][i] = this.output[2 * i];
      output[1][i] = this.output[2 * i + 1];
    }
  }

  #writeText(bytes) {
    const ptr = this.exports.text_alloc(bytes.length);
    new Uint8Array(this.exports.memory.buffer, ptr, bytes.length).set(bytes);
  }

  #error(length) {
    if (length === 0) return null;
    return new Uint8Array(this.exports.memory.buffer, this.exports.error_ptr(), length).slice();
  }
}
