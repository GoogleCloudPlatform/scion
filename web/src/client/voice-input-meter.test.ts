import { beforeAll, describe, expect, it } from 'vitest';
import {
  INPUT_EXACT_ZERO_SUSTAIN_MS,
  INPUT_FRAME_STALE_MS,
  INPUT_QUIET_PEAK,
  INPUT_WARMUP_MS,
  VOICE_INPUT_STATUS_LABELS,
  VoiceInputMeter,
  levelBucket,
  pcm16Peak,
  type VoiceMeterTrack,
} from './voice-input-meter.js';

const FRAME_MS = 20;
const pcm = (value: number, n = 480) => new Uint8Array(new Int16Array(n).fill(value).buffer);

function harness(
  track: VoiceMeterTrack | null = { label: 'Mic', muted: false, readyState: 'live' }
) {
  let t = 1000;
  const meter = new VoiceInputMeter(() => t);
  meter.start(track);
  const advance = (ms: number) => {
    t += ms;
  };
  /** Emit frames of `value` for `ms`, advancing the clock per frame. */
  const run = (ms: number, value: number, sourcePeak?: number) => {
    for (let elapsed = 0; elapsed < ms; elapsed += FRAME_MS) {
      advance(FRAME_MS);
      meter.onFrame(pcm(value), sourcePeak);
    }
  };
  return { meter, advance, run, track };
}

describe('pcm16Peak / levelBucket', () => {
  it('computes the peak as a fraction of full scale, sign-agnostic', () => {
    expect(pcm16Peak(pcm(0))).toBe(0);
    expect(pcm16Peak(pcm(-16384))).toBeCloseTo(0.5, 5);
    expect(pcm16Peak(new Uint8Array(0))).toBe(0);
  });

  it('buckets exact zero apart from quiet nonzero', () => {
    expect(levelBucket(0)).toBe(0);
    expect(levelBucket(INPUT_QUIET_PEAK / 10)).toBe(1);
    expect(levelBucket(0.05)).toBe(2);
    expect(levelBucket(0.2)).toBe(3);
    expect(levelBucket(0.9)).toBe(4);
  });
});

describe('VoiceInputMeter status', () => {
  it('reports no_frames, but only warns after warm-up', () => {
    const { meter, advance } = harness();
    advance(INPUT_WARMUP_MS - 1);
    expect(meter.diagnostics()).toMatchObject({ status: 'warming', warmingUp: true });
    advance(1);
    expect(meter.diagnostics()).toMatchObject({ status: 'no_frames', warmingUp: false });
  });

  it('flags sustained exact zeros only after warm-up', () => {
    const { meter, run } = harness();
    run(INPUT_WARMUP_MS - FRAME_MS, 0);
    expect(meter.diagnostics()?.status).not.toBe('exact_zero');
    expect(meter.diagnostics()?.warmingUp).toBe(true);
    run(FRAME_MS * 2, 0);
    expect(meter.diagnostics()).toMatchObject({ status: 'exact_zero', convertedExactZero: true });
  });

  it('requires the zero run to be sustained, not just any zero frame after warm-up', () => {
    const { meter, run } = harness();
    run(INPUT_WARMUP_MS + 100, 6000);
    run(INPUT_EXACT_ZERO_SUSTAIN_MS, 0);
    // Speech-level peaks are still inside the status window, so no warning yet.
    expect(meter.diagnostics()?.status).toBe('active');
  });

  it('classifies quiet nonzero audio as quiet, never exact_zero', () => {
    const { meter, run } = harness();
    run(INPUT_WARMUP_MS + 500, 3); // ~0.0001 of full scale
    const d = meter.diagnostics()!;
    expect(d.status).toBe('quiet');
    expect(d.convertedExactZero).toBe(false);
    expect(d.bucket).toBe(1);
    expect(VOICE_INPUT_STATUS_LABELS.quiet.toLowerCase()).not.toContain('silent');
    expect(VOICE_INPUT_STATUS_LABELS.exact_zero.toLowerCase()).not.toContain('silent');
  });

  it('reports active for normal signal', () => {
    const { meter, run } = harness();
    run(200, 10000);
    expect(meter.diagnostics()).toMatchObject({ status: 'active', frames: 10 });
  });

  it('reports muted and ended tracks, ended taking priority, even during warm-up', () => {
    const track = { label: 'Mic', muted: true, readyState: 'live' };
    const { meter, run } = harness(track);
    run(100, 10000);
    expect(meter.diagnostics()?.status).toBe('muted');
    track.readyState = 'ended';
    expect(meter.diagnostics()).toMatchObject({ status: 'ended', trackEnded: true });
  });

  it('omits a blank device label', () => {
    expect(harness({ label: '   ' }).meter.diagnostics()?.deviceLabel).toBeNull();
    expect(harness(null).meter.diagnostics()?.deviceLabel).toBeNull();
    expect(harness({ label: ' Studio Mic ' }).meter.diagnostics()?.deviceLabel).toBe('Studio Mic');
  });

  it('recovers: level decays out of the window and warnings clear on new signal', () => {
    const { meter, run } = harness();
    run(INPUT_WARMUP_MS + 600, 0);
    expect(meter.diagnostics()?.status).toBe('exact_zero');
    run(100, 9000);
    expect(meter.diagnostics()?.status).toBe('active');
  });

  it('clears everything immediately on stop and ignores later frames', () => {
    const { meter, run } = harness();
    run(200, 9000);
    meter.stop();
    expect(meter.diagnostics()).toBeNull();
    expect(meter.view()).toBeNull();
    meter.onFrame(pcm(9000));
    expect(meter.diagnostics()).toBeNull();
  });

  it('restarts cleanly after an overlapping stop/start', () => {
    const { meter, run } = harness();
    run(200, 9000);
    meter.stop();
    meter.start({ label: 'Second' });
    expect(meter.diagnostics()).toMatchObject({ frames: 0, deviceLabel: 'Second', bucket: 0 });
  });
});

describe('stalled frames and zeros before the sustain period', () => {
  it('reports no_frames, not exact_zero, when frames stop mid-capture', () => {
    const { meter, run, advance } = harness();
    run(INPUT_WARMUP_MS + 200, 9000);
    expect(meter.diagnostics()?.status).toBe('active');
    advance(INPUT_FRAME_STALE_MS + INPUT_EXACT_ZERO_SUSTAIN_MS + 2000);
    const d = meter.diagnostics()!;
    expect(d.status).toBe('no_frames');
    expect(d.convertedExactZero).toBe(false);
  });

  it('reports no_frames when frames stop after exact zeros too', () => {
    const { meter, run, advance } = harness();
    run(INPUT_WARMUP_MS + 700, 0);
    expect(meter.diagnostics()?.status).toBe('exact_zero');
    advance(INPUT_FRAME_STALE_MS);
    expect(meter.diagnostics()).toMatchObject({ status: 'no_frames', convertedExactZero: false });
  });

  it('never labels zero frames quiet, including during warm-up', () => {
    const { meter, run } = harness();
    run(200, 0);
    const d = meter.diagnostics()!;
    expect(d.status).toBe('warming');
    expect(d.status).not.toBe('quiet');
    expect(d.convertedExactZero).toBe(true);
  });

  it('shows real signal immediately even during warm-up', () => {
    const { meter, run } = harness();
    run(100, 9000);
    expect(meter.diagnostics()).toMatchObject({ status: 'active', warmingUp: true });
  });

  it('announces nothing for warming or warm-up no_frames', async () => {
    const { inputStatusText } = await import('./voice-input-meter.js');
    expect(inputStatusText({ status: 'warming', warmingUp: false })).toBe('');
    expect(inputStatusText({ status: 'no_frames', warmingUp: true })).toBe('');
  });
});

describe('source versus converted levels', () => {
  it('distinguishes a dead source from a conversion drop', () => {
    const dead = harness();
    dead.run(INPUT_WARMUP_MS + 700, 0, 0);
    expect(dead.meter.diagnostics()).toMatchObject({
      sourceExactZero: true,
      convertedExactZero: true,
    });

    const drop = harness();
    drop.run(INPUT_WARMUP_MS + 700, 0, 0.4);
    expect(drop.meter.diagnostics()).toMatchObject({
      status: 'exact_zero',
      sourceExactZero: false,
      convertedExactZero: true,
    });
    expect(drop.meter.diagnostics()?.sourcePeak).toBeCloseTo(0.4, 5);
  });

  it('reports source as unknown when the engine gives none', () => {
    const { meter, run } = harness();
    run(100, 9000);
    expect(meter.diagnostics()).toMatchObject({ sourcePeak: null, sourceExactZero: null });
  });
});

describe('synthetic tone through the capture worklet', () => {
  interface CaptureProcessor {
    port: { onmessage: ((e: MessageEvent) => void) | null; posted: Array<Record<string, unknown>> };
    process(inputs: Float32Array[][]): boolean;
  }
  let CaptureCtor: new (options?: unknown) => CaptureProcessor;

  beforeAll(async () => {
    const g = globalThis as Record<string, unknown>;
    g.sampleRate = 48000;
    g.AudioWorkletProcessor = class {
      port = {
        onmessage: null,
        posted: [] as Array<Record<string, unknown>>,
        postMessage(m: Record<string, unknown>) {
          this.posted.push(m);
        },
      };
    };
    g.registerProcessor = (name: string, ctor: unknown) => {
      if (name === 'scion-voice-capture') CaptureCtor = ctor as typeof CaptureCtor;
    };
    await import('./voice-audio-worklet.js');
  });

  function capture(amplitude: number) {
    const p = new CaptureCtor({
      processorOptions: { targetSampleRateHz: 24000, samplesPerFrame: 480 },
    });
    // 100 render quanta of 128 samples at 48 kHz => ~266 ms => 13 frames of 20 ms.
    let n = 0;
    for (let q = 0; q < 100; q++) {
      const quantum = new Float32Array(128);
      for (let i = 0; i < 128; i++)
        quantum[i] = amplitude * Math.sin((2 * Math.PI * 440 * n++) / 48000);
      p.process([[quantum]]);
    }
    return p.port.posted.filter((m) => m.type === 'pcm') as Array<{
      pcm: ArrayBuffer;
      sourcePeak: number;
    }>;
  }

  it('produces nonzero, comparable source and converted levels for a tone', () => {
    const frames = capture(0.5);
    expect(frames.length).toBeGreaterThan(5);
    const { meter, advance } = harness();
    for (const f of frames) {
      advance(FRAME_MS);
      meter.onFrame(new Uint8Array(f.pcm), f.sourcePeak);
    }
    const d = meter.diagnostics()!;
    expect(d.sourcePeak).toBeGreaterThan(0.45);
    expect(d.convertedPeak).toBeGreaterThan(0.4);
    expect(d.convertedPeak).toBeLessThanOrEqual(d.sourcePeak! + 0.01);
    expect(d.sourceExactZero).toBe(false);
    expect(d.convertedExactZero).toBe(false);
    expect(d.status).toBe('active');
  });

  it('reports a zero source as zero at both observation points', () => {
    const frames = capture(0);
    expect(frames.every((f) => f.sourcePeak === 0)).toBe(true);
    expect(frames.every((f) => pcm16Peak(new Uint8Array(f.pcm)) === 0)).toBe(true);
  });
});

describe('display level smoothing', () => {
  it('rises immediately and falls gradually', async () => {
    const { smoothLevel, levelFraction } = await import('./voice-input-meter.js');
    expect(smoothLevel(0.1, 0.9)).toBe(0.9);
    const fallen = smoothLevel(0.9, 0);
    expect(fallen).toBeGreaterThan(0.5);
    expect(fallen).toBeLessThan(0.9);
    expect(levelFraction(0)).toBe(0);
    expect(levelFraction(0.0001)).toBeGreaterThan(0); // quiet nonzero is never an empty glyph
    expect(levelFraction(1)).toBe(1);
  });
});

describe('mic-glyph drain timing', () => {
  /** Drives meter + smoothing at the refresh cadence, like the controller timer. */
  async function drive() {
    const mod = await import('./voice-input-meter.js');
    const h = harness();
    let shown = 0;
    const tick = () => {
      h.advance(mod.INPUT_METER_REFRESH_MS);
      const v = h.meter.view()!;
      shown = mod.smoothLevel(shown, v.level);
      return { ...v, shown };
    };
    return { ...h, tick, mod };
  }

  it('uses a 50 ms refresh cadence', async () => {
    const { mod } = await drive();
    expect(mod.INPUT_METER_REFRESH_MS).toBe(50);
  });

  it('drains from full scale to zero within 350 ms of speech stopping', async () => {
    const { run, tick, mod } = await drive();
    run(1000, 32767);
    expect(tick().shown).toBe(1);
    // Last loud frame was at most one tick before the first silent tick; frames stay
    // zero from here, so the level window is the only tail before the fall starts.
    run(mod.INPUT_LEVEL_WINDOW_MS, 0);
    let elapsed = 0;
    let last = 1;
    while (last > 0 && elapsed < 1000) {
      const v = tick();
      expect(v.shown).toBeLessThanOrEqual(last);
      last = v.shown;
      elapsed += mod.INPUT_METER_REFRESH_MS;
    }
    expect(last).toBe(0);
    // Fall steps within the 50 ms fill transition cover the remaining visual drain.
    expect(elapsed + mod.INPUT_FILL_TRANSITION_MS).toBeLessThanOrEqual(350);
    expect(elapsed + mod.INPUT_FILL_TRANSITION_MS).toBeGreaterThanOrEqual(250);
  });

  it('keeps quiet nonzero audio as quiet with a lit glyph, never silent', async () => {
    const { run, tick } = await drive();
    run(1000, 200); // peak ~0.006, below INPUT_QUIET_PEAK
    for (let i = 0; i < 10; i++) {
      run(50, 200);
      const v = tick();
      expect(v.status).toBe('quiet');
      expect(v.shown).toBeGreaterThan(0);
    }
  });

  it('still reports no_frames when frames stall mid-capture', async () => {
    const { run, advance, meter } = await drive();
    run(1000, 8000);
    expect(meter.view()?.status).toBe('active');
    advance(600);
    expect(meter.view()?.status).toBe('no_frames');
  });

  it('clears immediately on stop without a lingering tail', async () => {
    const { run, meter } = await drive();
    run(1000, 32767);
    meter.stop();
    expect(meter.view()).toBeNull();
  });
});
