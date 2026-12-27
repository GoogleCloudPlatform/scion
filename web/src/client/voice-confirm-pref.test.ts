import { describe, expect, it } from 'vitest';
import {
  buildConfirmPatch,
  normalizeHubPolicy,
  normalizeSavedConfirmPref,
  resolveEffectiveConfirm,
  VOICE_CONFIRM_OPT_OUT_ACK,
} from './voice-confirm-pref.js';

describe('normalizeSavedConfirmPref', () => {
  it('treats only a literal false as an opt-out; everything else resolves to on', () => {
    expect(normalizeSavedConfirmPref(false)).toBe(false);
    expect(normalizeSavedConfirmPref(true)).toBe(true);
    for (const v of [undefined, null, '', 'false', 0, 'off', {}, []]) {
      expect(normalizeSavedConfirmPref(v)).toBeNull();
    }
  });
});

describe('normalizeHubPolicy', () => {
  it('only an explicit boolean is a verified answer', () => {
    expect(normalizeHubPolicy(true)).toBe(true);
    expect(normalizeHubPolicy(false)).toBe(false);
    for (const v of [undefined, null, 'false', 0, 1, {}]) {
      expect(normalizeHubPolicy(v)).toBeUndefined();
    }
  });
});

describe('resolveEffectiveConfirm', () => {
  it('shows effective off only for saved off plus an explicit false policy', () => {
    expect(resolveEffectiveConfirm(false, false)).toBe('off');
    expect(resolveEffectiveConfirm(false, undefined)).toBe('saved_off_unverified');
    expect(resolveEffectiveConfirm(false, true)).toBe('forced_on_saved_off');
  });

  it('is on for default and saved on whatever the policy answer', () => {
    for (const policy of [true, false, undefined] as const) {
      const forSaved = (s: boolean | null) => resolveEffectiveConfirm(s, policy);
      const expected = policy === true ? 'forced_on' : 'on';
      expect(forSaved(null)).toBe(expected);
      expect(forSaved(true)).toBe(expected);
    }
  });

  it('false to unavailable clears the effective off indication', () => {
    expect(resolveEffectiveConfirm(false, false)).toBe('off');
    expect(resolveEffectiveConfirm(false, normalizeHubPolicy(undefined))).toBe(
      'saved_off_unverified'
    );
  });
});

describe('buildConfirmPatch', () => {
  it('always carries the expected revision and adds the acknowledgment only for off', () => {
    expect(buildConfirmPatch(true, 4)).toEqual({
      preferences: { voiceConfirmBeforeSending: true, voiceConfirmExpectedRevision: 4 },
    });
    expect(buildConfirmPatch(false, 0)).toEqual({
      preferences: {
        voiceConfirmBeforeSending: false,
        voiceConfirmExpectedRevision: 0,
        voiceConfirmOptOutAck: VOICE_CONFIRM_OPT_OUT_ACK,
      },
    });
  });
});
