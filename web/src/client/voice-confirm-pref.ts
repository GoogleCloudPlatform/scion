/**
 * Pure helpers for the Profile "Confirm before sending" preference
 * (ptone/scion#12763). No storage, no network, no message content.
 */

/** Fixed acknowledgment value the Hub validates for an opt-out in the same PATCH. */
export const VOICE_CONFIRM_OPT_OUT_ACK = 'voice-confirm-off-v1';

export const VOICE_CONFIRM_OPT_OUT_WARNING =
  'A verified request can send immediately. Someone nearby or a recording could be mistaken for you.';

export const VOICE_CONFIRM_NEARBY_DISCLOSURE =
  'Even with confirmation on, someone nearby or a recording could be mistaken for you.';

export const VOICE_CONFIRM_HUB_REQUIRED_COPY = 'This Hub requires confirmation before sending.';

export const VOICE_CONFIRM_UNVERIFIED_COPY =
  'Saved preference: Off. Couldn’t verify whether this Hub requires confirmation.';

/** Saved preference as stored: absent/null/unknown mean on. */
export type SavedConfirmPref = boolean | null;

/** Hub policy as last verified: undefined means unknown (absent, failed or stale). */
export type HubConfirmPolicy = boolean | undefined;

export type EffectiveConfirmState =
  /** Confirmation applies and the user's saved choice is on (or default). */
  | 'on'
  /** The Hub requires confirmation; the user's saved off is preserved. */
  | 'forced_on_saved_off'
  /** The Hub requires confirmation and the saved choice is on. */
  | 'forced_on'
  /** Saved off and the Hub explicitly reported no restriction. */
  | 'off'
  /** Saved off but the Hub policy could not be verified: never shown as off. */
  | 'saved_off_unverified';

/** Normalizes any stored value; only a literal boolean false is an opt-out. */
export function normalizeSavedConfirmPref(value: unknown): SavedConfirmPref {
  return value === false ? false : value === true ? true : null;
}

/** Only an explicit boolean counts as a verified policy answer. */
export function normalizeHubPolicy(value: unknown): HubConfirmPolicy {
  return typeof value === 'boolean' ? value : undefined;
}

/**
 * Effective display state. Effective off needs both a valid explicit saved
 * off and an explicit `false` policy answer; everything else is on or an
 * unverified saved-off notice. Never promises immediate delivery.
 */
export function resolveEffectiveConfirm(
  saved: SavedConfirmPref,
  hubRequired: HubConfirmPolicy
): EffectiveConfirmState {
  if (hubRequired === true) return saved === false ? 'forced_on_saved_off' : 'forced_on';
  if (saved !== false) return 'on';
  return hubRequired === false ? 'off' : 'saved_off_unverified';
}

/** Body of the self-only preference PATCH. */
export function buildConfirmPatch(
  value: boolean,
  expectedRevision: number
): { preferences: Record<string, unknown> } {
  return {
    preferences: {
      voiceConfirmBeforeSending: value,
      voiceConfirmExpectedRevision: expectedRevision,
      ...(value ? {} : { voiceConfirmOptOutAck: VOICE_CONFIRM_OPT_OUT_ACK }),
    },
  };
}
