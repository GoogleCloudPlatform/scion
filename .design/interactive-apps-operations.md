# Interactive Artifact Apps — Operational Limits, Multi-Replica & Rollback Guide

This document records the configured operational limits, multi-replica coordination requirements, mixed-writer safety invariants, and rollback procedure for Interactive Artifact Apps (`hub.artifacts_apps`, `ptone/scion#12158` / `#12160`).

---

## 1. Configured Operational Limits

All limits below are enforced server-side in `pkg/artifacts`, `pkg/hub/artifactapps`, and `pkg/agentcontrol` (and mirrored on the client bridge where applicable).

| Category | Limit | Value | Source Constant / Enforcement Point |
|---|---|---|---|
| **Manifest (`scion-app.json`)** | Maximum manifest size | **64 KiB** (65,536 bytes) | `artifacts.MaxAppManifestBytes` (`pkg/artifacts/app_manifest.go`, `versions.go`) |
| | Actions per manifest | **1–16** unique ASCII identifiers (`[A-Za-z][A-Za-z0-9_]{0,63}`) | `artifacts.MaxAppActions` (`pkg/artifacts/app_manifest.go`) |
| | Fields per input/output map | **1–16** required flat fields | `artifacts.MaxAppFields` (`pkg/artifacts/app_manifest.go`) |
| | Action label length | **1–80** Unicode scalars (no control/format chars) | `artifacts.MaxAppLabelRunes` (`pkg/artifacts/app_manifest.go`) |
| | String field `maxLength` | **1–2,000** Unicode scalars | `artifacts.MaxAppStringLength` (`pkg/artifacts/app_manifest.go`) |
| | Enum field values | **1–32** distinct strings, **≤80** scalars each | `artifacts.MaxAppEnumValues`, `artifacts.MaxAppEnumValueRunes` |
| | Integer field bounds | **[-2147483647, +2147483647]** (inclusive) | `artifacts.MinAppIntValue`, `artifacts.MaxAppIntValue` |
| **Payloads & Envelopes** | Canonical input / output JSON | **16 KiB** (16,384 bytes) each, enforced separately | `artifacts.MaxAppPayloadBytes` (`pkg/artifacts/app_manifest.go`) |
| | HTTP request / response body cap | `POST /requests`: **24 KiB** (`16 KiB + 8 KiB`); `POST /response`: **20 KiB** (`16 KiB + 4 KiB`) | `maxAppReqBodyBytes`, `maxAppRespBodyBytes` (`pkg/artifacts/apps.go`) |
| | Broker & Conduit reference envelope | **4 KiB** (4,096 bytes), strict typed schema | `agentcontrol.MaxAppReferenceRequestBytes` (`pkg/agentcontrol/app_reference.go`) |
| | Iframe `MessageChannel` envelope | **32 KiB** (32,768 bytes), 30 msg/s rate limit, 5s ready timeout | `web/src/components/artifact-app/app-bridge.ts` |
| **Binding & Quotas** | Signed adapter binding TTL | **5 minutes** | `artifacts.AppBindingTTL` (`pkg/artifacts/app_binding.go`) |
| | Max unfinished requests per `(artifact, viewer)` | **5** (states `queued`, `claimed`, `sent`, unexpired) | `artifacts.MaxAppUnfinishedPerViewer` (`pkg/artifacts/store_apps.go`) |
| | Max new requests per `(artifact, viewer)` per minute | **20 / rolling minute** | `artifacts.MaxAppRequestsPerMinutePerViewer` (`pkg/artifacts/store_apps.go`) |
| | Viewer history page size | **20** default, **50** max | `handleAppListRequests` (`pkg/artifacts/apps.go`) |
| | Long-poll wait (`GET /requests/{id}/wait`) | **20 seconds** max, **1** concurrent wait per `(viewer, request)` | `appWaitMaxDuration` (`pkg/artifacts/apps.go`) |
| **Dispatch, Leases & Retries** | Per-target active claimed head | **1** (`ClaimNextAppRequest` serialized per target) | `ClaimNextAppRequest` (`pkg/artifacts/store_apps.go`) |
| | Claim lease TTL | **30 seconds** | `artifacts.AppRequestLeaseTTL` (`pkg/artifacts/store_apps.go`) |
| | Per-attempt network dispatch timeout | **10 seconds** | `defaultDispatchTimeout` (`pkg/hub/artifactapps/dispatcher.go`) |
| | Ambiguous delivery attempts | **3** max under one stable `delivery_id`, backoff **1s** after attempt 1 and **4s** after attempt 2 | `artifacts.AppRequestMaxAmbiguousAttempts`, `appRetryBackoff` |
| | Held / pre-send unavailable deferral | **0 attempts charged**; deferred with backoff | `DeferAppRequestClaim` (`pkg/artifacts/store_apps.go`) |
| **Deadlines & Retention** | End-to-end request deadline | **5 minutes** from admission | `artifacts.AppRequestDeadlineTTL` (`pkg/artifacts/store_apps.go`) |
| | Payload, authority & error scrubbing | **24 hours** after completion (`input_json`, `result_json`, `authority_snapshot`, `error_code` nulled; authorized reads return `410 record_expired`) | `artifacts.AppRequestScrubAfter` (`pkg/artifacts/store_apps.go`) |
| | Receipt & idempotency retention | **7 days** from creation (`DeleteOldAppReceipts`) | `artifacts.AppRequestRetentionAfter` (`pkg/artifacts/store_apps.go`) |
| | Retention & lease-recovery sweep cadence | Every **30 seconds**, bounded batches of **100** rows | `defaultSweepInterval`, `defaultBatchSize` (`pkg/hub/artifactapps/dispatcher.go`) |

---

## 2. Multi-Replica Requirements

When running multiple Hub replicas behind a load balancer:

1. **Shared SQL store (PostgreSQL required for multi-node):**
   - All Hub replicas must share the same PostgreSQL artifact database (`artifact_app_versions` and `artifact_app_requests`).
   - Per-target claim serialization uses PostgreSQL transaction advisory locks (`pg_advisory_xact_lock(appTargetAdvisoryLockKey(targetAgentID))`), enforcing at most one active claimed head per target agent across all replicas.
   - Row-level updates (`MarkAppRequestSent`, `DeferAppRequestClaim`, `FailClaimedAppRequest`, `RecordAppRequestAmbiguousAttempt`, `ReserveAppRequestRelay`, `FetchAppRequestForOwner`, `RespondAppRequest`) use `FOR UPDATE` + compare-and-set on `(state, lease_id, revision)` so a stalled or partitioned replica cannot overwrite a recovered lease or terminal state.
   - Single-node SQLite deployments acquire SQLite write intent (`RESERVED` lock) prior to reads inside write transactions (`AdmitAppRequest`, `ClaimNextAppRequest`, `ReserveAppRequestRelay`, `RecordAppRequestAmbiguousAttempt`, `FetchAppRequestForOwner`, `RespondAppRequest`).
2. **Shared signing key ring:**
   - All Hub replicas must share the same `SecretKeyArtifactAppBindingKey` (distinct from `SecretKeyArtifactViewKey`) so a binding issued by `POST /load` on Replica A verifies on `POST /requests` on Replica B.
3. **Broker route selection & forward-only replica yield:**
   - Only a replica with an immediate control-channel or authenticated direct-HTTP route to the target agent's Runtime Broker dispatches the claim.
   - A forward-only replica yields the claim via `DeliveryDeferred` (`DeferAppRequestClaim`, zero attempts charged) so a connected replica claims and delivers the head on the next eligible tick.
   - Multi-Hub Runtime Brokers enforce consistency between HMAC-authenticated Hub identity (`authenticatingHubConnFromContext`) and `X-Scion-Hub-Connection`, rejecting ambiguous or mismatched Hub connections with `403`.
4. **Stateless HTTP + cross-replica wait:**
   - `GET /requests/{id}/wait?after=R` polls the shared SQL store on `appWaitPollInterval` (in addition to local in-process wakeups), so an owner response processed by Replica B wakes a viewer waiting on Replica A within one poll interval.
5. **Independent background sweepers:**
   - Every Hub replica runs `artifactapps.Dispatcher.Run(ctx)` inside `Server.startArtifactReaper(ctx)`. All four sweep operations (`RecoverExpiredAppLeases`, `SweepExpiredAppRequests`, `ScrubCompletedAppRequests`, `DeleteOldAppReceipts`) are bounded to 100 rows and fenced by revision/state CAS, making concurrent sweeps across replicas safe and idempotent.

---

## 3. Mixed-Writer Refusal & Deployment Ordering

Do **not** enable `hub.artifacts_apps` while any Hub replica in the fleet runs an older binary that lacks interactive-app lifecycle hooks (`invalidateArtifactAppsTx` in `TransferOwner` / `moveArtifact` and `purgeArtifactAppsTx` in `deleteArtifactTx`).

- **Required rollout order:**
  1. Apply the additive SQL migrations creating `artifact_app_versions` and `artifact_app_requests` (no destructive changes to existing tables).
  2. Roll out the new Hub binary (with `hub.artifacts_apps` **default off**), Runtime Broker binary (advertising `artifact_app_reference_v1`), and compatible `sciontool` / agent CLI across **100% of replicas**.
  3. Verify all Hub replicas are running the compatible build before enabling `hub.artifacts_apps`.
- **Why mixed writers are refused:**
  - An older Hub replica performing `TransferOwner` or `moveArtifact` would not disable `artifact_app_versions` or cancel open `artifact_app_requests` in the same transaction, leaving stale declarations callable after ownership or project changes.
  - An older Hub replica performing `deleteArtifactTx` without `purgeArtifactAppsTx` would fail FK constraints or leave orphaned app rows.
- **No implicit activation:** Existing artifacts, shares, and review-only publications remain inert until explicitly published with opt-in app mode (`--app`) by an authorized owning agent.

---

## 4. Step-by-Step Rollback Procedure

Rolling back `hub.artifacts_apps` is safe without losing ordinary HTML viewing or HTML review functionality:

1. **Disable the feature flag across all Hub replicas:**
   - Set `hub.artifacts_apps = false` (experiment override or config).
   - Effect:
     - All `/api/v1/artifacts/{id}/app/*` routes immediately return `404 experiment_disabled` (for authenticated callers; `401` for unauthenticated callers) with `Cache-Control: private, no-store`.
     - `HandleDeliverAppReference` immediately rejects callbacks (`503`).
     - `Dispatcher.DispatchEligibleOnce` becomes a no-op (no new claims or broker dispatches).
     - `Dispatcher.SweepOnce` **continues running** on every replica.
     - Ordinary HTML artifact viewing and HTML review remain unaffected.
2. **Wait for in-flight claims and deadlines to drain:**
   - Wait **≥30 seconds** (`AppRequestLeaseTTL`) for any in-flight claimed leases to expire and be recovered, and up to **5 minutes** (`AppRequestDeadlineTTL`) for all remaining `queued`/`claimed`/`sent` requests to transition to `expired` via `SweepExpiredAppRequests`.
   - Verify no active rows remain:
     ```sql
     SELECT state, COUNT(*) FROM artifact_app_requests
     WHERE state IN ('queued', 'claimed', 'sent')
     GROUP BY state;
     ```
     Expected: 0 rows.
3. **Choose retention vs. binary downgrade path:**
   - **Option A — Keep compatible binaries deployed (flag off):** Leave the current Hub binaries running with `hub.artifacts_apps = false`. The background sweeper will automatically scrub completed/expired request bodies and authority snapshots after **24 hours** and delete receipts after **7 days**. If the flag is later re-enabled, expired requests remain expired (zero automatic client replay), disabled versions remain disabled, and all reads/writes recheck live permissions and deadlines.
   - **Option B — Downgrade Hub binaries to a pre-app build:** Before downgrading any Hub replica to a binary that lacks `invalidateArtifactAppsTx` / `purgeArtifactAppsTx`, purge all app rows (and optionally drop the additive tables if rolling back the schema) so older lifecycle writers cannot encounter FK violations or leave orphaned app rows:
     ```sql
     BEGIN;
     DELETE FROM artifact_app_requests;
     DELETE FROM artifact_app_versions;
     COMMIT;
     ```
     Never downgrade Hub binaries while non-empty `artifact_app_versions` or `artifact_app_requests` rows remain in a shared database.
4. **Post-rollback verification:**
   - Confirm `hub.artifacts_apps` reports disabled on `/api/v1/experiments`.
   - Confirm ordinary HTML artifact viewing and HTML review comments continue to operate normally.
