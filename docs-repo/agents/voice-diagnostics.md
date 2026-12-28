# Voice Mode Content-Free Diagnostics Vocabulary

This reference consolidates all closed-set, content-free Voice Mode diagnostic
reason codes across the Hub (`pkg/hub/voice/`), the wire protocol
(`pkg/voiceproto/`), and the web client (`web/src/client/`).

Every vocabulary listed here obeys three invariants:

1. **Closed set:** values are fixed `snake_case` (or dotted `stage.name`) enum
   tokens; raw error strings, free text, message bodies, summaries, audio bytes,
   and identifiers (`user_id`, `project_id`, `agent_id`, `device_id`,
   `installation_id`, `update_id`) never enter these fields.
2. **Boundary-preserving:** internal-only codes (such as 4401 standing details
   or fail-closed gate counters) are never silently leaked across wire or UI
   boundaries.
3. **No UI projection from aggregate counters:** aggregate counters are for
   internal diagnostics only and must never be used to infer per-card state or
   user-facing copy.

---

## 1. What Is Accessible Today

| Surface | Source | Storage / Scope | Accessible Today? |
|---|---|---|---|
| **Hub structured logs (`connDiagTracker`)** | `pkg/hub/voice/diagnostics.go` | Structured `slog` events per connection / turn / reply | **Yes** — emitted to Hub `slog` in production. |
| **Browser diagnostics store** | `web/src/client/voice-diagnostics.ts` | Tab memory only (ring buffer: max 10 attempts, 40 stages/attempt, < 64 KiB; no `localStorage` / `sessionStorage` / `IndexedDB`) | **Yes** — viewable/copyable in the Voice diagnostics UI. |
| **Opt-in debug transcript** | `pkg/hub/voice/debug_store.go`, `pkg/voiceproto/debug_transcript.go`, `web/src/client/voice-debug-transcript-contract.ts` | Bounded per-user in-memory store while user-started lease is active (`hub.voice_mode` + `hub.voice_debug_transcript`) | **Yes (opt-in only)** — off by default; stops immediately on expiry, cap, disconnect, standing loss, or user stop. |
| **`ProactiveScheduler.GateReasonCounts()`** | `pkg/hub/voice/proactive_gate.go` | Per-scheduler in-memory atomic array (`[gateReasonCount]atomic.Int64`) | **Internal-only** — **zero production callers**, zero `slog` emission, zero metrics export, and zero UI projection (read only by tests). |
| **`ProactiveMetrics.Snapshot()`** | `pkg/hub/voice/proactive_metrics.go` | Mutex-guarded in-memory counters (`DefaultProactiveMetrics()` process-wide, or per-scheduler instance) | **Internal-only** — incremented by production code (`ProactiveService`, `ProactiveScheduler`, `ProactiveHTTPHandler`), but **zero production readers**, zero `slog` emission, zero external export, and zero UI projection (read only by tests). |

> **No production readout consumes these proactive counters today.** Both
> `GateReasonCounts()` and `ProactiveMetrics.Snapshot()` intentionally remain
> in-memory only with zero `slog` emission — connection-scoped log events such
> as `voice.conn.closed` carry `user_id` (and `session_id` when known), so
> attaching proactive counters to them would couple counts to user/session
> identifiers. Dedicated identifier-free runtime aggregation is tracked
> separately in [`ptone/scion#13174`](https://github.com/ptone/scion/issues/13174).

---

## 2. Proactive Lifecycle & Why Aggregate Counts Cannot Explain a Specific Card

A proactive announcement moves through six stages:

1. **Wake & Pre-Candidate Gates (`ProactiveScheduler.evaluateGates`):** runs in
   fixed short-circuit order on every `EvaluateAndSpeak` cycle. The first
   failing gate increments its `ProactiveGateReason` counter once and stops the
   cycle.
2. **Candidate Listing & Rate Preflight (`EvaluateAndSpeak`):** checks for
   eligible updates (`no_candidates`) and runs a read-only rate-budget preflight
   (`rate_budget_unavailable`, `rate_limited`) before synthesis.
3. **Digest Planning & Single-Item Fallback (`tryOfferDigest` → single loop):**
   evaluates candidate-level policy, suppression, and live source-access checks.
   If digest planning does not handle the cycle and execution falls back to the
   single-update loop, an ephemeral per-cycle `(updateID, reason)` dedup set
   ensures each refused candidate is counted once per cycle without persisting
   IDs or issuing extra access reads.
4. **Pre-Cue & Pre-Claim Revalidation (`emitArrivalCue` vs `revalidateError`):**
   `emitArrivalCue` discards the callback error from `EmitProactiveArrivalCue`,
   so a failed pre-cue check does **not** guarantee a `ProactiveGateReason`
   increment. By contrast, pre-claim revalidation failures return
   `revalidateError`, which `recordClaimRefusal` unwraps to record the exact
   `ProactiveGateReason` (never misclassified as `already_claimed`).
5. **Claim, Synthesis & Verification (`ProactiveMetrics`):** claim rejections
   from the store record `ProactiveRefusalReason` (`ErrVoiceProactiveNotClaimable`
   records neutral `not_claimable`; unexpected errors record `claim_error`).
   Explicit `RecordSpeechOutcome` calls record `ProactiveSpeechOutcomeReason`
   (`synth_failed`, `verify_rejected`, `skipped_busy`,
   `interrupted_before_claim`), while claim rejections and post-claim
   interruptions use their own counter families (`claim_refusals`,
   `interruptions`). On explicit manual Play, `manual_plays` increments on HTTP
   Play acceptance (`ProactiveHTTPHandler` → `RecordManualPlay`) **before** any
   proof of playback, while `PlayPendingManual` contributes scheduler gate
   (`refuseGate`) and downstream (`speech_outcomes`, `claim_refusals`,
   `interruptions`) counts, so totals reflect both automatic `EvaluateAndSpeak`
   cycles and manual Play attempts.
6. **Playback & Terminal Ack (`FlushAcks`):** `FlushAcks` drains
   `ProactiveAckEvent` entries (`DrainProactiveAcks`) and records
   `ProactiveAckOutcome` (`completed`, `interrupted`) for each drained event
   **before** matching the active attempt or settling it in the store
   (`settleDigestAttempt` / `settleAttempt`). Store settlement can still fail
   afterward, so a `completed` count does **not** establish that the store saved
   `spoken` state or that audio was audible to the user. Interrupted
   `ProactiveAckEvent` entries can originate either from a client `playback.ack`
   (`status: "interrupted"`, which sets `Reason: "client_interrupted"`) or
   internally inside `Session` (`stopActivePlaybackLocked`, e.g. `page_hidden`
   or `input_start_barge_in`) without a client `playback.ack`; `FlushAcks`
   classifies `ack.Reason` via `RecordInterruptionRaw` (never inferring
   `playback_error` from a client interrupted ack). Browser
   `debug.playback.status` frames are **separate** from this proactive lifecycle
   — they apply only to opt-in debug transcript capture for non-proactive
   playback and are never emitted for `proactive_update`, `proactive_digest`, or
   `receipt` (see §5.1).

### Why aggregate counts cannot explain a specific card

- **No correlation keys:** `GateReasonCounts()` and `ProactiveMetrics` discard
  all `update_id`, `user_id`, `project_id`, `agent_id`, `device_id`,
  `installation_id`, and timestamp data. A non-zero count for `rate_limited`,
  `suppressed`, or `source_access_denied` cannot identify *which* card was
  refused, *when* it happened, or whether a subsequent wake succeeded.
- **Process-wide and multi-cycle aggregation:** `DefaultProactiveMetrics()`
  aggregates across all users in the Hub process, and `GateReasonCounts()`
  aggregates across every wake cycle on a scheduler.
- **Fail-closed conflation:** `GateReasonQuietHours` (`quiet_hours`) is
  recorded for every `IsInQuietHours` refusal — including the fail-closed path
  when a user's timezone is unverified or invalid. Projecting it directly to UI
  copy such as `"Quiet hours active."` would misstate the cause; user-facing
  status requires separate authoritative state.
- **No inference from interrupted acks:** `playback.ack` carries only
  `progress | completed | interrupted` (no `reason` field). An `interrupted`
  ack proves playback stopped before completion, not that browser audio failed;
  `ProactiveMetrics` records `client_interrupted` and never infers
  `playback_error`.

---

## 3. Proactive Gate Vocabulary (`ProactiveGateReason`)

**Source:** `pkg/hub/voice/proactive_gate.go`
**Shape:** closed `^[a-z]+(_[a-z]+)*$` (31 values total: `none` + 30 refusal codes).

### 3.1 Pre-Candidate Eligibility Gates

- **Observation point:** explicit `recordGate` / `refuseGate` calls in
  `ProactiveScheduler.EvaluateAndSpeak` (after `evaluateGates` in fixed
  short-circuit order) and `ProactiveScheduler.PlayPendingManual`, plus
  pre-claim `revalidateError` unwrapped in `recordClaimRefusal`. Failed pre-cue
  checks inside `emitArrivalCue` discard the callback error and do not guarantee
  a gate-counter increment, and a busy `PlayPendingManual` returns early
  (`skipped_busy`) before eligibility checks rather than incrementing a gate
  counter.
- **Counting unit:** **1 per explicit `recordGate` / `refuseGate` call** (not
  every refusal across all paths increments this family, and totals are not
  automatic cycles alone). `none` indicates all pre-candidate gates passed and
  is not incremented as a refusal.

| Code | Go Constant | Meaning |
|---|---|---|
| `none` | `GateReasonNone` | Sentinel: every pre-candidate gate passed. |
| `experiment_off` | `GateReasonExperimentOff` | Proactive voice experiment disabled. |
| `not_connected` | `GateReasonNotConnected` | No active WebSocket connection on session. |
| `proactive_not_granted` | `GateReasonNotGranted` | Session did not negotiate/grant proactive capability. |
| `not_visible` | `GateReasonNotVisible` | Client tab/surface is not visible. |
| `not_audio_ready` | `GateReasonNotAudioReady` | Client audio output is not ready. |
| `away` | `GateReasonAway` | Session presence is not `active`. |
| `readiness_stale` | `GateReasonReadinessStale` | `app.readiness` receipt missing/expired (when required) or last activity older than `leaseTTL`. |
| `foreground_busy` | `GateReasonForegroundBusy` | Foreground turn/playback active or within post-foreground `quietGate`. |
| `lease_not_owner` | `GateReasonLeaseNotOwner` | Lease controller absent/disabled or session does not own an active lease (`leaseGen <= 0`). |
| `lease_degraded` | `GateReasonLeaseDegraded` | Lease controller is in degraded state. |
| `lease_verify_failed` | `GateReasonLeaseVerifyFailed` | `VerifyForSynthesis` failed at gate check. |
| `preferences_unavailable` | `GateReasonPreferencesUnavailable` | Store error or missing proactive preferences record. |
| `account_disabled` | `GateReasonAccountDisabled` | Account-level proactive updates disabled (`!prefs.Enabled`). |
| `cards_only` | `GateReasonCardsOnly` | Account delivery mode is not `spoken_when_eligible`. |
| `quiet_hours` | `GateReasonQuietHours` | `IsInQuietHours` returned true (active window **or** fail-closed unverified/invalid timezone; never project directly to UI copy). |
| `device_unknown` | `GateReasonDeviceUnknown` | Missing `installationID` on scheduler. |
| `device_permission_unavailable` | `GateReasonDevicePermissionUnavailable` | Store error or missing device permission record. |
| `announcements_off` | `GateReasonAnnouncementsOff` | Device permission `AllowAnnouncements == false`. |
| `device_muted` | `GateReasonDeviceMuted` | Device permission `Muted == true`. |

### 3.2 Candidate Listing & Rate-Budget Preflight

- **Observation point:** `ProactiveScheduler.EvaluateAndSpeak` (after
  `evaluateGates` passes, before digest/single speech).
- **Counting unit:** **1 per stopped `EvaluateAndSpeak` cycle**.

| Code | Go Constant | Meaning |
|---|---|---|
| `no_candidates` | `GateReasonNoCandidates` | Zero pending/catch-up candidates available (or none left after empty single-item list with zero digest exclusions). |
| `rate_budget_unavailable` | `GateReasonRateBudgetUnavailable` | Read-only `CheckRateBudget` preflight returned a store error. |
| `rate_limited` | `GateReasonRateLimited` | Read-only `CheckRateBudget` preflight denied the cycle. |

### 3.3 Post-Gate Candidate Exclusions & Digest Suppression

- **Observation point:** `BuildDigestPlan` / `tryOfferDigest`
  (`pkg/hub/voice/proactive_digest.go`) and single-update fallback
  (`pkg/hub/voice/proactive_scheduler.go`), plus pre-claim revalidation.
- **Counting unit:** **1 per refused candidate per cycle** (deduplicated per
  `(updateID, reason)` across digest → single fallback); **1 per suppressed
  digest offer cycle** for `digest_already_offered`.

| Code | Go Constant | Meaning |
|---|---|---|
| `suppressed` | `GateReasonSuppressed` | Candidate's sender agent is in `prefs.MutedAgentIDs`. |
| `category_policy` | `GateReasonCategoryPolicy` | Candidate's category is not in `prefs.AllowedCategories`. |
| `source_access_denied` | `GateReasonSourceAccessDenied` | Live authorization check verified caller no longer has access to the update's source. |
| `source_access_error` | `GateReasonSourceAccessError` | Live authorization check failed transiently/unexpectedly (kept distinct from verified denial). |
| `project_scope_policy` | `GateReasonProjectScopePolicy` | Candidate's project is excluded by proactive project-scope policy. |
| `agent_scope_policy` | `GateReasonAgentScopePolicy` | Candidate's agent is excluded by proactive agent-scope policy. |
| `decision_not_pending` | `GateReasonDecisionNotPending` | Decision-kind candidate is no longer pending. |
| `digest_already_offered` | `GateReasonDigestAlreadyOffered` | Whole digest offer suppressed because the same digest set was already offered. |

---

## 4. Proactive Downstream Metrics (`ProactiveMetrics`)

**Source:** `pkg/hub/voice/proactive_metrics.go`
**Snapshot type:** `ProactiveMetricsSnapshot` (strictly content-free; also holds
scalar counters `hold_time_count`, `hold_time_total_ms`, `hold_time_max_ms`,
`manual_plays`, `digest_offers`, `digest_highlights_read`, `digest_defers`).

### 4.1 Claim & Duplicate-Submission Refusals (`ProactiveRefusalReason`)

- **Observation point:** `ProactiveService` (`duplicate_submission`) and
  `ProactiveScheduler.recordClaimRefusal` / claim handlers.
- **Counting unit:** **1 per rejected submission or claim attempt** (sanitized
  unknown values default to `claim_error`).

| Code | Go Constant | Meaning |
|---|---|---|
| `already_claimed` | `ProactiveRefusalAlreadyClaimed` | Positive evidence that another attempt already claimed the update. |
| `not_claimable` | `ProactiveRefusalNotClaimable` | Store returned `ErrVoiceProactiveNotClaimable` (missing row, closed topic, expiry, revision conflict, or concurrent claim without positive evidence). |
| `rate_limited` | `ProactiveRefusalRateLimited` | Authoritative in-tx rate-budget check rejected the claim. |
| `lease_lost` | `ProactiveRefusalLeaseLost` | Playback lease lost or superseded during claim (`ErrVoicePlaybackLeaseLost`). |
| `duplicate_submission` | `ProactiveRefusalDuplicateSubmission` | Duplicate proactive update submission rejected by `ProactiveService`. |
| `claim_error` | `ProactiveRefusalClaimError` | Unexpected/transient store error during claim (never miscounted as `already_claimed`). |

### 4.2 Downstream Speech Outcomes (`ProactiveSpeechOutcomeReason`)

- **Observation point:** explicit `RecordSpeechOutcome` calls on digest
  (`proactive_digest.go`), automatic single-update (`proactive_scheduler.go`),
  and explicit manual Play (`PlayPendingManual`, including early `skipped_busy`
  when an evaluation is already in progress) paths.
- **Counting unit:** **1 per explicit `RecordSpeechOutcome` call** (out-of-vocabulary
  values ignored). Not every non-spoken attempt increments this family: claim
  rejections record `ProactiveRefusalReason` and post-claim interruptions record
  `ProactiveInterruptReason`.

| Code | Go Constant | Meaning |
|---|---|---|
| `synth_failed` | `ProactiveSpeechOutcomeSynthFailed` | Provider TTS synthesis failed before frames were released. |
| `verify_rejected` | `ProactiveSpeechOutcomeVerifyRejected` | Synthesized audio failed post-synthesis transcript verification. |
| `skipped_busy` | `ProactiveSpeechOutcomeSkippedBusy` | Session became busy with foreground or other playback. |
| `interrupted_before_claim` | `ProactiveSpeechOutcomeInterruptedBeforeClaim` | Speech was cancelled before the store claim committed. |

### 4.3 Terminal Playback Ack Outcomes (`ProactiveAckOutcome`)

- **Observation point:** `ProactiveScheduler.FlushAcks` (`proactive_scheduler.go`),
  recorded for each drained `ProactiveAckEvent` (`DrainProactiveAcks`) **before**
  active-attempt matching and store settlement (`settleDigestAttempt` /
  `settleAttempt`). Interrupted `ProactiveAckEvent`s can originate either from a
  client `playback.ack` (`Reason: "client_interrupted"`) or internally inside
  `Session` (`stopActivePlaybackLocked`, e.g. `page_hidden` or
  `input_start_barge_in`) without a client `playback.ack`; `FlushAcks`
  classifies `ack.Reason` via `RecordInterruptionRaw`.
- **Counting unit:** **1 per drained `ProactiveAckEvent`** (out-of-vocabulary
  values ignored). Because settlement runs afterward and can fail, `completed`
  does not establish saved `spoken` state or audibility.

| Code | Go Constant | Meaning |
|---|---|---|
| `completed` | `ProactiveAckOutcomeCompleted` | Drained `ProactiveAckEvent` carried `completed` status (recorded before store settlement; does not guarantee persisted `spoken` state or audibility). |
| `interrupted` | `ProactiveAckOutcomeInterrupted` | Drained `ProactiveAckEvent` carried `interrupted` status (from a client `playback.ack` or an internal `Session` playback stop; `ack.Reason` is classified separately via `RecordInterruptionRaw`). |

### 4.4 Interruption Reasons (`ProactiveInterruptReason`)

- **Observation point:** `ProactiveScheduler` stop/cancel paths and `FlushAcks`
  via `RecordInterruption` / `RecordInterruptionRaw` (`ClassifyProactiveInterruptReason`).
- **Counting unit:** **1 per interrupted proactive playback** (unknown raw strings collapse to `other` without being stored).

| Code | Go Constant | Meaning |
|---|---|---|
| `barge_in` | `ProactiveInterruptBargeIn` | User barge-in, speech start, PTT, or explicit user stop. |
| `mute` | `ProactiveInterruptMute` | Device or agent muted. |
| `lease_loss` | `ProactiveInterruptLeaseLoss` | Playback lease lost or superseded. |
| `visibility` | `ProactiveInterruptVisibility` | Page hidden, backgrounded, away, or ineligible. |
| `prefs_changed` | `ProactiveInterruptPrefsChanged` | Proactive preferences changed. |
| `topic_closed` | `ProactiveInterruptTopicClosed` | Update topic resolved, superseded, or closed. |
| `client_close` | `ProactiveInterruptClientClose` | Client connection closed. |
| `client_interrupted` | `ProactiveInterruptClientInterrupted` | Client sent an `interrupted` `playback.ack` (never inferred as `playback_error`). |
| `playback_error` | `ProactiveInterruptPlaybackError` | Explicit playback/audio error reported. |
| `other` | `ProactiveInterruptOther` | Any other uncategorized stop reason. |

### 4.5 Hold-Time Latency Buckets (`ProactiveHoldBucket`)

- **Observation point:** `ProactiveMetrics.RecordHoldTime` (duration from
  update `created_at` to speech claim/start; negative durations clamped to 0).
- **Counting unit:** **1 per spoken claim/start**.

| Code | Go Constant | Range |
|---|---|---|
| `lt_1500ms` | `ProactiveHoldUnder1500ms` | `< 1500ms` |
| `1500ms_to_5s` | `ProactiveHold1500msTo5s` | `[1500ms, 5s)` |
| `5s_to_30s` | `ProactiveHold5sTo30s` | `[5s, 30s)` |
| `30s_to_2m` | `ProactiveHold30sTo2m` | `[30s, 2m)` |
| `gte_2m` | `ProactiveHoldOver2m` | `>= 2m` |

---

## 5. Playback, Ack & Opt-In Debug Transcript Vocabulary (`pkg/voiceproto` & Web)

**Sources:** `pkg/voiceproto/debug_transcript.go`, `pkg/hub/voice/debug_store.go`,
`web/src/client/voice-debug-transcript-contract.ts`.

### 5.1 Browser Playback Status Reasons (`DebugPlaybackStatusReason`)

- **Observation point:** Client → Hub `debug.playback.status` WebSocket frame
  (sent only when `debug_transcript_v1` is negotiated and an opt-in debug
  transcript lease is active; never sent for `proactive_update`,
  `proactive_digest`, or `receipt`, and never on `playback.ack`).
- **Counting unit:** **0, 1, or more browser status reports per `playback_id`**
  (a frame is not guaranteed for every playback), merged into
  `TurnCaptureEvent.BrowserPlaybackStatus` by `debugSink.UpdatePlaybackStatus`
  using a specificity-ranked precedence order:
  - Outcome status rank: `""` (0) < `unavailable` (1) < `skipped` (2) <
    `ok` w/ `pending_ack` (3) < `ok` (4) < `partial` (5) < `interrupted` (6) <
    `failed` (7).
  - Within equal status, reason specificity rank: `""` / `pending_ack` (0) <
    `client_cancelled` (1) < `client_interrupted` (2) < other non-browser
    reasons (3) < browser `interrupted` (4) < specific browser causes
    (`audio_context_failed`, `worklet_failed`, `away_while_hidden`, `superseded`)
    (5). Equal-rank ties keep the first recorded reason (so equal-rank merges
    preserve arrival order rather than being strictly commutative).
- **Exact Go ↔ TS parity:** every non-empty `DebugPlaybackStatusReason` in
  `pkg/voiceproto/debug_transcript.go` has a 1:1 match in both
  `DEBUG_PLAYBACK_REASONS` (`web/src/client/voice-debug-transcript-contract.ts`)
  and `DebugReason*` (`pkg/voiceproto/debug_transcript.go`).

| Wire Code | Go Constant (`pkg/voiceproto`) | TS Mirror (`DEBUG_PLAYBACK_REASONS`) | Matching `DebugReason*` |
|---|---|---|---|
| `""` (absent) | `DebugPlaybackReasonNone` | omitted (`reason?: ...`) | — |
| `audio_context_failed` | `DebugPlaybackReasonAudioContextFailed` | `'audio_context_failed'` | `DebugReasonAudioContextFailed` |
| `worklet_failed` | `DebugPlaybackReasonWorkletFailed` | `'worklet_failed'` | `DebugReasonWorkletFailed` |
| `away_while_hidden` | `DebugPlaybackReasonAwayWhileHidden` | `'away_while_hidden'` | `DebugReasonAwayWhileHidden` |
| `interrupted` | `DebugPlaybackReasonInterrupted` | `'interrupted'` | `DebugReasonInterrupted` |
| `superseded` | `DebugPlaybackReasonSuperseded` | `'superseded'` | `DebugReasonSuperseded` |

`playback.ack` remains strictly closed with `status` in
`progress | completed | interrupted` and carries **no** `reason` field.

### 5.2 Per-Turn Debug Transcript Reason Tokens (`DebugReason*`)

- **Observation point:** `TurnCaptureEvent` five-field capture (`TaggedText.Reason`
  and `PlaybackOutcome.Reason`) while an opt-in debug transcript lease is active.
- **Counting unit:** **1 optional reason token per field/outcome on a captured attempt**
  (27 closed tokens total).

| Token | Go Constant (`pkg/voiceproto`) | Domain |
|---|---|---|
| `truncated_max_bytes` | `DebugReasonTruncatedMaxBytes` | `TaggedText` truncated at UTF-8 byte ceiling (`ApplyMaxBytes`). |
| `stream_interrupted` | `DebugReasonStreamInterrupted` | Stream ended before completion. |
| `provider_empty` | `DebugReasonProviderEmpty` | Provider ran and returned empty output transcript. |
| `asr_empty` | `DebugReasonASREmpty` | ASR ran and returned empty input transcription. |
| `text_only_fallback` | `DebugReasonTextOnlyFallback` | Reply fell back to text-only caption. |
| `verify_rejected` | `DebugReasonVerifyRejected` | Synthesized speech rejected by transcript verification. |
| `superseded` | `DebugReasonSuperseded` | Playback superseded by a newer turn/generation (also in `DebugPlaybackStatusReason`). |
| `away_while_hidden` | `DebugReasonAwayWhileHidden` | Browser dropped playback while tab was hidden/away (also in `DebugPlaybackStatusReason`). |
| `not_applicable` | `DebugReasonNotApplicable` | Field does not apply to this entry kind. |
| `not_enabled` | `DebugReasonNotEnabled` | Stage/feature disabled (e.g. v1 default user input transcription). |
| `not_supported` | `DebugReasonNotSupported` | Pipeline not supported (e.g. default translation field). |
| `provider_unsupported` | `DebugReasonProviderUnsupported` | Provider does not expose output-audio transcripts. |
| `disconnected_before_ack` | `DebugReasonDisconnectedBeforeAck` | Session disconnected before `playback.ack` arrived. |
| `non_verbal_cue` | `DebugReasonNonVerbalCue` | Intended speech is a non-verbal cue. |
| `audio_context_failed` | `DebugReasonAudioContextFailed` | Browser `AudioContext` failure (also in `DebugPlaybackStatusReason`). |
| `worklet_failed` | `DebugReasonWorkletFailed` | Browser audio worklet failure (also in `DebugPlaybackStatusReason`). |
| `synthesis_failed` | `DebugReasonSynthesisFailed` | Provider TTS synthesis failed. |
| `local_cue` | `DebugReasonLocalCue` | Cue played locally on the client. |
| `canonical_fallback` | `DebugReasonCanonicalFallback` | Canonical safe receipt text substituted. |
| `transcript_partial` | `DebugReasonTranscriptPartial` | Output transcript verified as partial. |
| `interrupted` | `DebugReasonInterrupted` | Browser-reported interruption via `debug.playback.status` (distinct from `client_interrupted`). |
| `client_interrupted` | `DebugReasonClientInterrupted` | Hub ack-derived interruption from `playback.ack` (`status: "interrupted"`). |
| `client_cancelled` | `DebugReasonClientCancelled` | Client-initiated `session.cancel`. |
| `playback_start_failed` | `DebugReasonPlaybackStartFailed` | Hub/client failed to start playback. |
| `no_cue_emitted` | `DebugReasonNoCueEmitted` | No arrival cue was emitted for the attempt. |
| `pending_ack` | `DebugReasonPendingAck` | Frames sent; awaiting `playback.ack`. |
| `no_audio` | `DebugReasonNoAudio` | No audio frames were produced/sent. |

### 5.3 Debug Transcript Lease Stop Reasons (`DebugTranscriptStopReason`)

- **Observation point:** Hub → Client `debug.transcript.state` WebSocket frames
  (and HTTP debug status endpoint).
- **Counting unit:** **1 stop reason per inactive state transition**.

| WS Wire Code | Go Constant (`pkg/voiceproto`) | TS Mirror (`DEBUG_WS_STOP_REASONS`) | Canonical UI Cause (`DebugStopCause`) |
|---|---|---|---|
| `""` (absent) | `DebugStopReasonNone` | `null` | — |
| `user_stopped` | `DebugStopReasonUserStopped` | `'user_stopped'` | `'user_stop'` |
| `capture_expired` | `DebugStopReasonCaptureExpired` | `'capture_expired'` | `'capture_expired'` |
| `storage_cap_reached` | `DebugStopReasonStorageCapReached` | `'storage_cap_reached'` | `'storage_cap_reached'` |
| `deleted` | `DebugStopReasonDeleted` | `'deleted'` | `'deleted'` |
| `standing_revoked` | `DebugStopReasonStandingRevoked` | `'standing_revoked'` | `'revoked'` (`standingLost: true`) |
| `disconnected` | `DebugStopReasonDisconnected` | `'disconnected'` | `'disconnected'` |
| `account_changed` | `DebugStopReasonAccountChanged` | `'account_changed'` | `'account_changed'` |
| `experiment_disabled` | `DebugStopReasonExperimentDisabled` | `'experiment_disabled'` | `'revoked'` |

HTTP status responses use the separate closed vocabulary
`DEBUG_HTTP_STOP_REASONS`: `user_stop`, `capture_expired`, `revoked` (standing
loss is inferred only from WS `standing_revoked`, never from HTTP `revoked`).

### 5.4 Supporting Debug Transcript Enums (`pkg/voiceproto/debug_transcript.go`)

- **`TaggedStatus` (5):** `ok`, `partial`, `empty`, `skipped`, `unavailable`.
- **`PlaybackOutcomeStatus` (6):** `ok`, `partial`, `interrupted`, `failed`,
  `skipped`, `unavailable` (cue playback permits `ok`, `failed`, `skipped`,
  `unavailable`, matching TS `DEBUG_CUE_STATUSES`; speech playback permits all
  6, matching TS `DEBUG_SPEECH_STATUSES`).
- **`VerifyOutcome` (7):** `ok`, `transcript_missing`, `transcript_partial`,
  `transcript_dense`, `transcript_mismatch`, `skipped`, `unavailable`.
- **`IntendedSpeechSource` (3):** `synthesis_input`, `caption_only`,
  `non_verbal_cue`.
- **`InvariantOverrideState` (2):** `none`, `overridden`.
- **`DebugEntryKind` (8):** `ordinary_turn`, `direct_clarification`,
  `recall_turn`, `delayed_reply`, `catchup_offer`, `remainder_offer`,
  `play_retry`, `reconnect_resume`.

---

## 6. Connection, Turn & Reply Diagnostics (`pkg/hub/voice/diagnostics.go` & `web/src/client/voice-diagnostics.ts`)

These vocabularies drive live Hub structured `slog` telemetry (`connDiagTracker`)
and the browser diagnostics ring buffer (`voice-diagnostics.ts`).

### 6.1 Connection Close Reasons (`CloseReason` → `ExternalCloseReason` / TS `DiagCloseReason`)

- **Observation point:** Pre-upgrade HTTP admission (`LogHTTPRejected`) and
  WebSocket teardown (`RecordClose` — first-close-wins so teardown errors never
  overwrite the root cause).
- **Counting unit:** **1 per connection attempt**.

| Internal Hub Code (`CloseReason`, 35) | External Wire / UI Code (`ExternalCloseReason` & TS `DiagCloseReason`, 21) | Notes |
|---|---|---|
| `resume_missing` | `resume_missing` | WS close code 1008 (policy violation) |
| `provider_unavailable` | `provider_unavailable` | WS close code 1008 (policy violation) |
| `input_rate_limit` | `input_rate_limit` | WS close code 1008 (policy violation) |
| `control_rate_limit` | `control_rate_limit` | WS close code 1008 (policy violation) |
| `duration_limit` | `duration_limit` | WS close code 1008 (policy violation) |
| `size_limit` | `size_limit` | WS close code 1008 (policy violation) |
| `expired`, `revoked`, `verification_unavailable` | `unauthorized` | 4401 internal standing details collapsed so private account standing is never exposed externally |
| `forbidden` | `forbidden` | Standing |
| `experiment_disabled` | `experiment_disabled` | Standing |
| `hello_timeout` | `hello_timeout` | Lifecycle |
| `superseded` | `superseded` | Lifecycle |
| `idle_timeout` | `idle_timeout` | Lifecycle |
| `idle_timeout_in_flight_turn` | `idle_timeout_in_flight_turn` | Lifecycle |
| `client_close` | `client_close` | Lifecycle |
| `config_changed` | `config_changed` | Lifecycle |
| `server_shutdown` | `server_shutdown` | Lifecycle |
| `protocol_error` | `protocol_error` | Protocol / limits |
| `message_too_big` | `message_too_big` | Protocol / limits |
| `internal_error` | `internal_error` | Protocol / limits |
| `client_ws_close`, `transport_eof`, `transport_error` | `network_close` | Transport / peer collapses to `network_close` externally |
| `http_method_not_allowed`, `http_experiment_disabled`, `http_query_rejected`, `http_origin_rejected`, `http_unauthorized`, `http_forbidden`, `http_upgrade_required`, `http_subprotocol_unsupported`, `http_concurrency_limit`, `http_upgrade_failed` | `unknown` (Hub-only pre-upgrade `slog`) | Logged via `LogHTTPRejected` before WebSocket upgrade |
| `unknown` | `unknown` | Default fallback (`SanitizeCloseReason`) |

### 6.2 Lifecycle Stages (`DiagStage`)

- **Observation point:** Connection, turn, reply, and manual-play milestones.
- **Counting unit:** **1 structured `slog` event per stage** (Hub) or **1 ring-buffer entry per stage** (browser, capped at 40 per attempt).
- **Hub `DiagStage` (`pkg/hub/voice/diagnostics.go`, 37):**
  - HTTP / WS (9): `http.admit`, `ws.upgrade`, `ws.hello_read`,
    `ws.hello_validate`, `ws.standing_check`, `ws.session_attach`,
    `ws.ready_sent`, `ws.recoverable_error`, `ws.closed`.
  - Capture / Turn (5): `capture.admitted`, `turn.provider_plan`,
    `turn.grounding_verdict`, `turn.dispatch_outcome`, `turn.complete`.
  - Reply / Playback / Manual Play (22): `reply.wake_received`,
    `reply.catchup_loaded`, `reply.resolved`, `reply.queued_or_held`,
    `reply.card_enqueued`, `reply.card_written`, `reply.presented_written`,
    `reply.cue_synth`, `reply.cue_emitted`, `reply.render`,
    `reply.speech_synth`, `reply.transcript_verify`, `reply.playback_start`,
    `reply.first_frame_sent`, `reply.acknowledged`, `reply.play_action_written`,
    `reply.play_eligibility`, `reply.play_resynth`, `reply.play_verify`,
    `reply.play_playback_start`, `reply.play_terminal`, `reply.speech_feedback`.
  - Fallback (1): `unknown`.
- **Browser `DiagStage` (`web/src/client/voice-diagnostics.ts`, 13):**
  `ws.connect`, `ws.hello_send`, `ws.ready_received`, `ws.recoverable_error`,
  `ws.closed`, `capture.mic_gesture`, `capture.first_frame`, `capture.commit`,
  `reply.browser_card_rendered`, `reply.first_frame_received`,
  `reply.playback_started`, `reply.playback_ended`, `reply.play_action_written`.

### 6.3 Other Connection & Reply Diagnostic Enums

- **`InitiatingSide` (4; matches TS `DiagInitiatingSide`):** `server`,
  `client`, `network`, `unknown`.
- **`DiagOutcome` (Hub, 11):** `ok`, `rejected`, `failed`, `timeout`, `closed`,
  `skipped`, `superseded`, `refused`, `speech_failed`, `disconnected`, `unknown`
  (browser `DiagStageOutcome`, 5: `ok`, `failed`, `skipped`, `interrupted`,
  `unknown`).
- **`DeliveryTrigger` (4):** `catchup`, `live_wake`, `manual_play`, `unknown`.
- **`HoldReason` (8):** `none`, `away`, `user_speaking`, `playback_active`,
  `turn_in_flight`, `synth_active`, `await_selection`, `unknown`.
- **`PlaybackKindDiag` (5):** `cue`, `reply`, `receipt`, `none`, `unknown`
  (browser `DiagPlaybackKind`, 4: `cue`, `reply`, `receipt`, `none`).
- **`PlayRefusalReason` (10):** `none`, `active_input`, `active_playback`,
  `active_synth`, `disconnected`, `not_reconciled`, `standing_denied`,
  `reply_not_found`, `already_completed`, `unknown`.
- **`ReplyAckOutcome` (2):** `ok`, `unknown`.
- **`SpeechFailedReason` (8; exact parity with TS `DiagSpeechFailedReason`):**
  `synthesis_failed`, `transcript_missing`, `transcript_partial`,
  `transcript_dense`, `transcript_mismatch`, `playback_start_failed`,
  `browser_playback_failed`, `unknown`.
