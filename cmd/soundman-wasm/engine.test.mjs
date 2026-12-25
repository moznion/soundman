// Tests web/engine.js together with the built soundman.wasm. Run with `make web-test`.
import assert from "node:assert/strict";
import { readFile } from "node:fs/promises";
import { test } from "node:test";

import { Engine } from "../../web/engine.js";
import { PRESETS } from "../../web/presets.js";

const web = new URL("../../web/", import.meta.url);
const wasm = await readFile(new URL("soundman.wasm", web));
const encode = (s) => new TextEncoder().encode(s);
const decode = (bytes) => bytes && new TextDecoder().decode(bytes);

test("processes stereo audio and switches the chain", async () => {
  const engine = await Engine.create(wasm);
  assert.equal(engine.start(48000), null);
  const input = [new Float32Array(128).fill(0.5), new Float32Array(128).fill(-0.25)];
  const output = [new Float32Array(128), new Float32Array(128)];
  const run = () => {
    for (let i = 0; i < 100; i++) engine.process(input, output);
    return output.map((c) => c[127]);
  };
  assert.deepEqual(run(), [0.5, -0.25]);
  assert.equal(engine.load(encode("chain: [{type: gain, db: -20}]")), null);
  const [left, right] = run();
  assert.ok(Math.abs(left - 0.05) < 1e-6 && Math.abs(right + 0.025) < 1e-6, `${left}, ${right}`);
  engine.setBypass(true);
  assert.deepEqual(run(), [0.5, -0.25]);
});

test("reports the same errors as the CLI", async () => {
  const engine = await Engine.create(wasm);
  const error = decode(engine.validate(encode("chain:\n  - type: gain\n    dbb: 1\n"), 48000));
  assert.match(error, /^chain\[0\] \(gain\): line 3: unknown key "dbb" \(did you mean "db"\?\)/);
  assert.equal(engine.validate(encode(""), 48000), null);
});

test("accepts every preset", async () => {
  const engine = await Engine.create(wasm);
  const example = await readFile(new URL("example.yaml", web), "utf8");
  for (const [name, yaml] of Object.entries({ example, ...PRESETS })) {
    assert.equal(decode(engine.validate(encode(yaml), 48000)), null, name);
  }
});

test("survives many reloads while processing", async () => {
  const engine = await Engine.create(wasm);
  engine.start(48000);
  const example = await readFile(new URL("example.yaml", web));
  const block = () => [new Float32Array(128).fill(0.1), new Float32Array(128).fill(0.1)];
  const output = block();
  for (let i = 0; i < 2000; i++) {
    assert.equal(engine.load(example), null);
    engine.process(block(), output);
  }
  assert.ok(output[0].every(Number.isFinite));
  assert.ok(engine.exports.memory.buffer.byteLength < 64 << 20);
});
