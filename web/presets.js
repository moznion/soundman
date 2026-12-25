// Configurations offered in addition to examples/config.yaml.
export const PRESETS = {
  bass: `# Boost the bass, and keep the peaks below 0 dB
chain:
  - type: lowshelf
    freq: 120
    gain_db: 9
  - type: limiter
    ceiling_db: -1
    release_ms: 80
`,
  telephone: `# Keep only the band that a telephone transmits
chain:
  - type: highpass
    freq: 400
  - type: lowpass
    freq: 3000
  - type: peaking
    freq: 1500
    gain_db: 6
    q: 1
  - type: limiter
    ceiling_db: -3
    release_ms: 50
`,
  night: `# Reduce the difference between loud and quiet parts
chain:
  - type: lowshelf
    freq: 100
    gain_db: -6
  - type: compressor
    threshold_db: -35
    ratio: 6
    attack_ms: 5
    release_ms: 200
    knee_db: 10
    makeup_db: 12
  - type: limiter
    ceiling_db: -3
    release_ms: 100
`,
  empty: `# Add stages here. Types: eq, peaking, lowshelf, highshelf, lowpass,
# highpass, notch, compressor, limiter, gain
chain: []
`,
};
