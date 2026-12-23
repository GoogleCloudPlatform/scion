/**
 * Copyright 2026 Google LLC
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

/**
 * Shared types for the opt-in Voice debug transcript log (`ptone/scion#12597`).
 *
 * Strictly isolated from `#12589` content-free diagnostics. All entries live
 * strictly in volatile JS memory and are never written to web storage.
 */

export type TaggedFieldStatus = 'ok' | 'partial' | 'empty' | 'skipped' | 'unavailable';

export interface TaggedTextField {
  readonly status: TaggedFieldStatus;
  readonly reason?: string | null;
  readonly text?: string | null;
  readonly truncated?: boolean;
}

export type IntendedSpeechSource = 'synthesis_input' | 'caption_only' | 'non_verbal_cue';

export interface IntendedSpeechField extends TaggedTextField {
  readonly source?: IntendedSpeechSource | null;
}

export type VerifyOutcome =
  | 'ok'
  | 'transcript_missing'
  | 'transcript_partial'
  | 'transcript_dense'
  | 'transcript_mismatch'
  | 'skipped'
  | 'unavailable';

export type InvariantOverrideState = 'none' | 'overridden';

export interface ProviderOutputTranscriptField extends TaggedTextField {
  readonly verify_outcome?: VerifyOutcome | null;
  readonly invariant_override?: InvariantOverrideState | null;
  readonly provider_family?: string | null;
}

export interface PlaybackOutcomeField {
  readonly status: TaggedFieldStatus | 'interrupted' | 'failed';
  readonly reason?: string | null;
}

export interface BrowserPlaybackStatusField {
  readonly cue_playback: PlaybackOutcomeField;
  readonly speech_playback: PlaybackOutcomeField;
  readonly playback_ack_received: boolean;
}

export type VoiceDebugEntryKind =
  | 'ordinary_turn'
  | 'direct_clarification'
  | 'recall_turn'
  | 'delayed_reply'
  | 'catchup_offer'
  | 'remainder_offer'
  | 'play_retry'
  | 'reconnect_resume';

export interface VoiceDebugTranscriptEntry {
  readonly entry_id: string;
  readonly log_session_id: string;
  readonly turn_group_key: string;
  readonly attempt_seq: number;
  readonly entry_kind: VoiceDebugEntryKind;
  readonly created_at: string;
  readonly expires_at: string;
  readonly conn_ref?: string | null;
  readonly turn_ref?: string | null;
  readonly reply_ref?: string | null;
  readonly play_ref?: string | null;
  readonly user_input_transcription: TaggedTextField;
  readonly translation: TaggedTextField;
  readonly intended_speech: IntendedSpeechField;
  readonly provider_output_transcript: ProviderOutputTranscriptField;
  readonly browser_playback_status: BrowserPlaybackStatusField;
}

export interface VoiceDebugTranscriptStatus {
  readonly active: boolean;
  readonly log_session_id: string | null;
  readonly started_at: string | null;
  readonly capture_expires_at: string | null;
  readonly expires_at: string | null;
  readonly stopped_at: string | null;
  readonly stop_reason: string | null;
  readonly entry_count: number;
  readonly storage_cap_reached: boolean;
  /** Active provider family reported by Hub (e.g. 'gemini', 'openai', 'simulator'). */
  readonly provider_family?: string | null;
  /** Parameterized server-configured or policy-pending capture cutoff description. */
  readonly capture_window_label?: string | null;
  /** Parameterized server-configured or policy-pending retention cutoff description. */
  readonly retention_window_label?: string | null;
  /** True while privacy policy cutoffs/guarantees are not yet finalized (§7.2). */
  readonly policy_pending?: boolean;
}

export interface VoiceDebugTranscriptEntriesResponse {
  readonly entries: readonly VoiceDebugTranscriptEntry[];
  readonly log_session_id?: string | null;
  readonly expires_at?: string | null;
}

export interface VoiceDebugTranscriptDeleteResponse {
  readonly deleted: boolean;
  readonly deleted_entries: number;
}

export type VoiceDebugTranscriptFieldKey =
  | 'user_input_transcription'
  | 'translation'
  | 'intended_speech'
  | 'provider_output_transcript'
  | 'browser_playback_status';

export interface VoiceDebugTranscriptRedactedEntry {
  readonly entry_id: string;
  readonly log_session_id: string;
  readonly turn_group_key: string;
  readonly attempt_seq: number;
  readonly entry_kind: VoiceDebugEntryKind;
  readonly created_at: string;
  readonly expires_at: string;
  readonly conn_ref?: string | null;
  readonly turn_ref?: string | null;
  readonly reply_ref?: string | null;
  readonly play_ref?: string | null;
  readonly user_input_transcription?: TaggedTextField;
  readonly translation?: TaggedTextField;
  readonly intended_speech?: IntendedSpeechField;
  readonly provider_output_transcript?: ProviderOutputTranscriptField;
  readonly browser_playback_status?: BrowserPlaybackStatusField;
}

export interface VoiceDebugTranscriptExportPayload {
  readonly exported_at: string;
  readonly redacted_fields: readonly VoiceDebugTranscriptFieldKey[];
  readonly notice: string;
  readonly entries: readonly VoiceDebugTranscriptRedactedEntry[];
}

export type VoiceDebugClearedReason = 'deleted' | 'expired' | 'account_teardown' | null;

export type VoiceDebugLifecyclePhase =
  | 'inactive'
  | 'active'
  | 'unmount_pending_stop'
  | 'stopping'
  | 'stop_unconfirmed'
  | 'stop_confirmed';

export interface VoiceDebugTranscriptControllerState {
  readonly lifecycle: VoiceDebugLifecyclePhase;
  readonly pageMounted: boolean;
  readonly status: VoiceDebugTranscriptStatus;
  readonly statusLoaded: boolean;
  readonly entries: readonly VoiceDebugTranscriptEntry[];
  readonly loadingStatus: boolean;
  readonly starting: boolean;
  readonly stopping: boolean;
  readonly loadingEntries: boolean;
  readonly deleting: boolean;
  readonly exporting: boolean;
  /** Derived: true whenever lifecycle is not actively reporting (`lifecycle !== 'active'`). */
  readonly localReportingStopped: boolean;
  /** Derived: true once Hub has confirmed server-side stop (`lifecycle === 'stop_confirmed'`). */
  readonly hubStopConfirmed: boolean;
  /** Derived: persistent warning state when Stop failed or server stayed active (`lifecycle === 'stop_unconfirmed'`). */
  readonly stopUnconfirmed: boolean;
  /** Derived: true while off-page or awaiting/completing unmount stop. */
  readonly offPageFenced: boolean;
  readonly error: string | null;
  readonly clearedReason: VoiceDebugClearedReason;
}

/** Default-off initial status snapshot. */
export const DEFAULT_VOICE_DEBUG_STATUS: VoiceDebugTranscriptStatus = Object.freeze({
  active: false,
  log_session_id: null,
  started_at: null,
  capture_expires_at: null,
  expires_at: null,
  stopped_at: null,
  stop_reason: null,
  entry_count: 0,
  storage_cap_reached: false,
  provider_family: null,
  capture_window_label: null,
  retention_window_label: null,
  policy_pending: true,
});

export const EXPORT_NON_EXPIRY_NOTICE =
  "Exported copies do not expire and leave Scion's retention and deletion control.";
