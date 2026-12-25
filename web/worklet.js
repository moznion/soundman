// Runs the soundman engine on the audio thread.
import { Engine } from "./engine.js";

class SoundmanProcessor extends AudioWorkletProcessor {
  constructor({ processorOptions }) {
    super();
    this.port.onmessage = ({ data }) => this.guard(() => this.handle(data));
    Engine.create(processorOptions.wasm, (bytes) => this.port.postMessage({ type: "log", bytes }))
      .then((engine) => {
        const error = engine.start(sampleRate);
        if (error) {
          this.port.postMessage({ type: "error", bytes: error });
          return;
        }
        this.engine = engine;
        this.port.postMessage({ type: "ready" });
      })
      .catch((e) => this.fail(e));
  }

  handle(message) {
    if (!this.engine) return; // the page sends its state after "ready"
    switch (message.type) {
      case "config": {
        const error = this.engine.load(message.yaml);
        if (error) this.port.postMessage({ type: "error", bytes: error });
        break;
      }
      case "bypass":
        this.engine.setBypass(message.bypass);
        break;
    }
  }

  guard(f) {
    try {
      f();
    } catch (e) {
      this.fail(e);
    }
  }

  // After a trap the Go runtime is unusable, so stop calling it.
  fail(e) {
    this.engine = null;
    this.port.postMessage({ type: "error", text: String(e) });
  }

  process([input], [output]) {
    // No channels: nothing is connected. The output is already silent.
    if (this.engine && input.length === 2) this.guard(() => this.engine.process(input, output));
    return true;
  }
}

registerProcessor("soundman", SoundmanProcessor);
