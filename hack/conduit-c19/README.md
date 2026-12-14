# `hack/conduit-c19` — Criterion 19 Conduit Live Load Driver

Non-shipped validation tooling for Conduit Criterion 19 (v2.17 / v2.22 §6.2). Never compiled into `./cmd/scion` or `./cmd/sciontool`.

## Build

```bash
go build -buildvcs=false \
  -ldflags "-X github.com/GoogleCloudPlatform/scion/hack/conduit-c19/c19driver.BuildCandidateSHA=$(git rev-parse HEAD)" \
  -o /tmp/conduit-c19 ./hack/conduit-c19
```
*(Note: builds with VCS stamping enabled embed `vcs.revision` automatically via `runtime/debug.ReadBuildInfo`; `-buildvcs=false` builds lack `vcs.revision` and report `build_revision_source="unavailable"` unless `-ldflags "-X github.com/GoogleCloudPlatform/scion/hack/conduit-c19/c19driver.BuildCandidateSHA=<sha>"` is passed. In all L6 modes, both `--candidate-sha` / `C19_CANDIDATE_SHA` AND verified binary build info (`vcs` or `ldflags`) are required — `build_revision_source="unavailable"` yields non-waivable `INCOMPLETE`.)*

## Agent & Broker Provisioning

Before running `conduit-c19` against a live HA Hub:

1. **Broker record & proxy trust:** Register a dedicated runtime broker (`--broker-id` / `C19_BROKER_ID`) with an HMAC secret (`C19_BROKER_SECRET_B64`), and set its capability `attach = false` so PTY attaches route over each agent's Conduit session (required for the agent-session control probe and Phase 2 PTY workers). Do **not** connect a second broker process with the same `--broker-id` while `conduit-c19` is running — `conduit-c19` connects both the Conduit session and the control channel for `--broker-id`. When routing broker HMAC requests through a reverse proxy (e.g. Caddy, which sets `X-Forwarded-For`), configure `server.trusted_proxies` on both hubs or HMAC requests will be refused with `403`.
2. **Pre-seeded agents (`--agents-file`):** Seed N=50 agents assigned to `--broker-id`, in `running` phase with a non-empty `run_id`, and expose port `8080` (`127.0.0.1`, `rw`) on **all seeded agents** (so when running `--expect-drain` through a round-robin LB, the driver can select any non-drained candidate agent for the stalled bulk TCP tunnel and agent-session control probe; it never falls back onto a draining hub). Mint an agent JWT for each and write a JSON array:

```json
[
  {
    "agent_id": "agent-uuid-0",
    "slug": "c19-agent-00",
    "project_id": "project-uuid",
    "launch_id": "run-uuid-0",
    "token": "<agent-jwt>"
  }
]
```

**Important for `--expect-drain` runs:** omit `hub_url` (or set it to `--hub-url`, the round-robin LB) so agents on the drained hub re-admit onto the surviving hub rather than re-dialing the drained hub directly. If `hub_url` is omitted per entry, agents use `--hub-url` (or round-robin across `--hub-urls`). If `slug` is omitted, the driver resolves it at startup via `GET /api/v1/agents/{id}`.

3. **User credentials:** Provide a user bearer JWT via `C19_USER_TOKEN` (preferred over `--user-token`). When `--stalled-tunnel` is enabled and `--user-id` / `C19_USER_ID` is omitted, the driver resolves the authenticated user principal ID from `GET /api/v1/auth/me`.

## Modes

### 1. Phase 2 traffic (`--mode=phase2`)
Interactive PTY echo/keepalive sessions + stalled bulk TCP tunnel on agent 0 + baseline vs under-load agent-session control probes + planned drain `4503` (`relay_restart`) observation.

```bash
C19_USER_TOKEN="<user-jwt>" \
/tmp/conduit-c19 \
  --mode=phase2 \
  --hub-url=https://lb.internal \
  --agents-file=/tmp/agents.json \
  --duration=30s \
  --pty-count=8 \
  --hub-rss-pids=1234,5678 \
  --drained-hub-pid=5678 \
  --memory-budget-mb=1024 \
  --drain-after=10s \
  --drain-cmd='docker kill -s INT hub-b' \
  --drain-deadline=13s \
  --drained-upstream=hub-b \
  --drained-relay-id=cdt-hub-b \
  --expect-drain \
  --candidate-sha="$(git rev-parse HEAD)" \
  --output=/tmp/c19-phase2.json
```
*(Note: the Hub's Conduit drain cap is `shutdown_grace - 2s`, e.g. `13s` for `shutdown_grace=15s`. Set `--drained-upstream` to the Caddy `X-Cdt-Upstream` value and `--drained-relay-id` to `server.hub.conduit.instance_id` of the drained hub; if `--drained-relay-id` is omitted, it defaults to `--drained-upstream`.)*

### 2. Broker RPC traffic (`--mode=broker-rpc`)
High-concurrency hub-to-broker RPC churn (`GET /api/v1/agents/{id}/logs?tail=1` routed over the broker's Conduit session) with client concurrency `--rpc-concurrency=128` (default) and optional `--rpc-pacing` for smooth pacing across the window. Pass `--broker-rpc-latency` to hold RPCs inside the fake broker handler so in-flight RPCs overlap on the broker session (reported separately as `counts.max_concurrent_broker_session_rpcs` and evaluated against `conduit.DefaultMaxConcurrentRPCs = 128`).

```bash
C19_USER_TOKEN="<user-jwt>" \
C19_BROKER_ID="<broker-id>" \
C19_BROKER_SECRET_B64="<broker-hmac-secret-b64>" \
/tmp/conduit-c19 \
  --mode=broker-rpc \
  --hub-url=https://lb.internal \
  --broker-hub-url=https://hub-a.internal:8443 \
  --agents-file=/tmp/agents.json \
  --duration=30s \
  --rpc-concurrency=128 \
  --rpc-pacing=100ms \
  --broker-rpc-latency=5000ms \
  --hub-rss-pids=1234,5678 \
  --drained-hub-pid=5678 \
  --memory-budget-mb=1024 \
  --drain-after=10s \
  --drain-cmd='docker kill -s INT hub-b' \
  --drain-deadline=13s \
  --drained-upstream=hub-b \
  --drained-relay-id=cdt-hub-b \
  --expect-drain \
  --candidate-sha="$(git rev-parse HEAD)" \
  --output=/tmp/c19-broker-rpc.json
```
*(Note: `--broker-hub-url` pins the broker Conduit session to the surviving hub `hub-a` for L6b so the verdict does not depend on round-robin LB placement; `/logs` requests, PTY workers, control probes, and the stalled tunnel still traverse `https://lb.internal`. The report always records `broker_initial_relay`, `broker_current_relay`, `broker_relays`, and `broker_reconnects`. Broker-on-drained-hub relocation during a hub drain is covered separately under L2.)*

### 3. `deliver-message` traffic (`--mode=deliver`, v2.22 §6.2)
Exercises the full product delivery path:
- The CLI posts real user messages via `POST /api/v1/agents/{id}/message`. For each 512 KiB delivery, it posts **33 × 15,000-byte rows** (495,000 raw bytes, each tagged with `run_tag`); combined with the Hub's per-row `RenderDeliveryText` envelope, the coalesced `/deliver` payload lands around **498 KiB** (~509,947 bytes, ~97% of 512 KiB; classified when `>= 496 KiB`; actual min/max bytes are recorded in `latencies.deliver_paste_512k_min_bytes` / `max_bytes` and in `deliver_paste_p99.observed`). Large bodies are scheduled at absolute offsets `loadStart + i * Duration/(count+1)` so delivery latency does not overrun the window. **Prerequisite:** `messaging.offload_threshold_runes` must be disabled on the Hub so rows are not offloaded to stubs.
- **Hub pin for message POSTs (`--message-hub-url` / `--broker-hub-url`, `ptone/scion#9944`):** Because `POST /api/v1/agents/{id}/message` currently retries locally and returns `504` when it lands on a Hub node that does not hold the broker's control channel (`ptone/scion#9944`), pass `--message-hub-url` and `--broker-hub-url` pointing at the surviving/broker Hub (e.g. `hub-a`) while keeping `--hub-url` on the round-robin LB so PTY, control probes, stalled tunnel, and `/logs` churn still traverse the LB and cross-node relay hop. The pin remains valid and harmless after `ptone/scion#9944` lands. Any pin differing from `--hub-url` is echoed top-level (`message_hub_url`, `broker_hub_url`, `hub_pin_disclosure`) in the JSON report.
- `--message-ids-file` is **mandatory** in `deliver` mode (flushed in a `defer` even on runtime error). Pass `C19_PG_DSN` (or `--pg-dsn`) so `pg_rows_delivered` queries Postgres directly across all rows for the run (`run_tag` + recipients + window, independent of client HTTP success), or verify externally with `psql`:

```sql
-- Independent of client-side HTTP success (catches 504/failed rows):
SELECT dispatch_state, COUNT(*)
FROM messages
WHERE msg LIKE '%<run_tag>%'
GROUP BY dispatch_state;

-- Optional cross-check against client-recorded IDs file (run from driver host):
CREATE TEMP TABLE c19_ids (id uuid);
\copy c19_ids FROM '/tmp/c19-deliver-msg-ids.txt'
SELECT m.dispatch_state, COUNT(*) FROM c19_ids i LEFT JOIN messages m ON m.id = i.id GROUP BY m.dispatch_state;
```

```bash
C19_USER_TOKEN="<user-jwt>" \
C19_BROKER_ID="<broker-id>" \
C19_BROKER_SECRET_B64="<broker-hmac-secret-b64>" \
C19_PG_DSN="postgres://postgres@pg.internal:5432/scion?sslmode=disable" \
/tmp/conduit-c19 \
  --mode=deliver \
  --hub-url=https://lb.internal \
  --message-hub-url=https://hub-a.internal:8443 \
  --broker-hub-url=https://hub-a.internal:8443 \
  --agents-file=/tmp/agents.json \
  --duration=45s \
  --deliver-interval=2s \
  --large-body-count=10 \
  --rpc-concurrency=128 \
  --rpc-pacing=100ms \
  --broker-rpc-latency=5000ms \
  --clock-skew=0ms \
  --hub-rss-pids=1234,5678 \
  --drained-hub-pid=5678 \
  --memory-budget-mb=1024 \
  --drain-after=25s \
  --drain-cmd='docker kill -s INT hub-b' \
  --drain-deadline=13s \
  --drained-upstream=hub-b \
  --drained-relay-id=cdt-hub-b \
  --expect-drain \
  --allow-unevaluated=rotate_token_mix \
  --candidate-sha="$(git rev-parse HEAD)" \
  --message-ids-file=/tmp/c19-deliver-msg-ids.txt \
  --output=/tmp/c19-deliver.json
```
*(Note (`ptone/scion#9944`): `--message-hub-url` / `--broker-hub-url` pin message POSTs and the broker control channel to `hub-a` while PTY, probes, stalled tunnel, and `/logs` remain on `https://lb.internal`; the pin remains valid and harmless after `ptone/scion#9944` lands.)*

## Measurement Semantics & Claim Boundaries

See [BARS.md](BARS.md) for the complete per-bar audit table (every bar across all modes, numerator/denominator, gating error counters, minimum sample and offered-load gates, waivability, and exact `PASS`/`FAIL`/`INCOMPLETE` conditions).

- **Provenance & candidate SHA (`--candidate-sha` / `report.provenance`):**
  - Every L6 mode requires `--candidate-sha` (or `C19_CANDIDATE_SHA`, 7–40 hex characters), echoed in `report.provenance.candidate_sha` and `report.workload.candidate_sha`, AND verified binary build provenance from `-ldflags "-X github.com/GoogleCloudPlatform/scion/hack/conduit-c19/c19driver.BuildCandidateSHA=<sha>"` (`build_revision_source="ldflags"`) or `runtime/debug.ReadBuildInfo` (`vcs.revision`, `build_revision_source="vcs"`).
  - Any missing/invalid `--candidate-sha`, unavailable build info (`build_revision_source="unavailable"`, e.g. `-buildvcs=false` without `-ldflags`), or mismatch between `--candidate-sha` and the binary's build revision is disclosed in `report.provenance` and marks every load-dependent bar non-waivable `INCOMPLETE`.
- **Bounded drain-window `POST /message` retry (`counts.message_post_drain_retries`):**
  - When a `POST /api/v1/agents/{id}/message` call is refused with HTTP `503` inside the planned drain window by the **verified** `--drained-upstream` **before any PG row exists** (response body carries no `message_id`), the driver retries through `--hub-url` (mirroring a real client behind the LB) with capped backoff (`100ms, 250ms, 500ms, 1s`, honoring `Retry-After` capped at `1s` per attempt) until `--drain-post-retry-budget` (default `12s`, echoed in `workload.drain_post_retry_budget_ms`) is exhausted. The `12s` default outlasts a typical LB `/healthz` detection window (e.g., 5 s interval + 2 s timeout) during the hub's 8 s lame-duck window.
  - Retries are counted separately in `counts.message_post_drain_retries` and disclosed in `deliver_errors` and `pg_rows_delivered`, while `pg_rows_delivered` stays strict: every intended message must end as **exactly one** PG row (`delivered == found == post_attempts`).
  - Refusals outside the drain window, from a non-drained/unverified upstream, carrying a persisted `message_id` (preventing duplicate rows), or after retry budget exhaustion are never excused and always `FAIL`.
- **Frozen L6 profile enforcement & strict waiver allowlist (`workload` JSON + `profile_deviations`):**
  - Every workload and topology parameter (`profile`, `agents`, `duration_ms`, `deliver_interval_ms`, `extra_submits`, `extra_submit_delay_ms`, `large_body_count`, `large_body_pacing_ms`, `pty_count`, `baseline_samples`, `deliver_baseline_concurrency`, `control_probe_rate`, `rpc_concurrency`, `rpc_pacing_ms`, `broker_rpc_latency_ms`, `effective_max_concurrent_rpcs`, `broker_debounce_ms`, `clock_skew_ms`, `hub_shutdown_grace_ms`, `drain_after_ms`, `drain_cmd`, `drain_deadline_ms`, `drain_deadline_tolerance_ms`, `drain_post_retry_budget_ms`, `drained_upstream`, `drained_relay_id`, `broker_upstream`, `upstream_relay_map`, `stalled_tunnel`, `flowing_bulk_tcp`) is echoed in `report.workload`.
  - Any deviation from the selected mode's frozen L6 profile (`L6a`/`L6b`/`L6c` in [BARS.md](BARS.md)) is listed in `workload.profile_deviations` and marks **every load-dependent bar** non-waivable `INCOMPLETE` (never downgrading a `FAIL` to `INCOMPLETE`). In particular, `--hub-shutdown-grace` is pinned to `15s` and `--drain-deadline` must equal `hub_shutdown_grace - 2s` (`13s`).
  - `--allow-unevaluated` is strictly allowlisted to the 2 bars unmeasurable by design: `rotate_token_mix` and `pg_rows_delivered` (the latter ONLY with `--pg-waiver-reason` AND matching numeric counts `--pg-external-found >= post_attempts` and `--pg-external-delivered == --pg-external-found`). Any waived run reports top-level verdict **`PASS_WITH_WAIVERS`** and populates `waived_clauses` (never plain `PASS`). `planned_drain_refuses_new_streams` is now measured directly and cannot be waived.
- **Verified LB-upstream ↔ relay-ID mapping & relay-hop floors (`upstream_relay_map`):**
  - Before load starts, the CLI performs quick authenticated user-principal Conduit handshakes against `--hub-url` to learn the exact `X-Cdt-Upstream -> Welcome.relay_instance_id` map (`workload.upstream_relay_map`), and verifies `--broker-hub-url` resolves to a single relay across consecutive handshakes (defeating LB URL aliases).
  - `--drained-upstream` is cross-validated against `upstream_relay_map`: if it does not map to `--drained-relay-id`, upstream-header excusal is **disabled** (so mislabelling the surviving hub fails on surviving-node errors) and drain bars are marked non-waivable `INCOMPLETE`.
  - In `deliver` mode (L6c), the relay-hop floor requires **`>= 40%`** periodic deliveries remote AND **`>= 4/10`** 512 KiB deliveries remote (pre-drain when draining; else full run), with `--broker-hub-url` verified pinned.
  - In `broker-rpc` mode (L6b), every HTTP 200 `/logs` RPC is classified via `upstream_relay_map` (or explicit `--broker-upstream`); unmapped upstreams or missing `remote > 0 && local > 0` or `< 25%` remote mark `broker_rpc_errors` and `broker_session_concurrency` non-waivable `INCOMPLETE`.
  - In `phase2` mode (L6a), a continuously flowing bulk TCP tunnel (`flowing_bulk_tcp`, `>= 1 MiB`) runs on a non-probe, non-drained agent alongside the stalled tunnel, and the cross-node agent split floor requires `>= 40%` of agents off the majority hub.
- **What "control p99" (`control_p99_added`), `deliver_call_p99_added` & `session_stall` measure:**
  - `control_p99_added` (all modes): a live PTY WebSocket open + single echo + clean close on a non-drained candidate agent (shared with the stalled bulk TCP tunnel, off the broker `/logs` churn path). Baseline runs 2 warmup + `--baseline-samples` (min 25) serially before load; under-load uses **open-loop** absolute-tick scheduling (`loadStart + k*interval` at `--control-probe-rate`, default `4.0`/s). Missed ticks during a stall are recorded as coordinated-omission samples (`doneAt - intendedTick`) in `control_probe_omitted_ticks`; any probe still in flight at `loadDeadline` is recorded at its elapsed lower bound (`loadDeadline - intended`) plus all remaining ticks in the window (and fails `session_stall` if stalled `>= 1s`), defeating stalls in the final ~10% of the window. `load_n` must reach `>= 90%` of expected ticks.
  - `deliver_call_p99_added` (`deliver` mode): directly measures broker→hub `/deliver` RPC latency (`max(0, p99(load_deliver_call) - robust_baseline_deliver_call_p99) < 100 ms`). The unloaded baseline runs **strictly serially** (`deliver_baseline_concurrency == 1`, 2 warmup + `--baseline-samples` `interrupt: true` calls; `OnDeliverTiming` is gated on the load phase so baseline calls do not enter load metrics), and discloses load `p50`/`p95`/`p99` plus regular vs 512 KiB breakdown (`deliver_call_regular`, `deliver_call_512k`).
  - **Exact drain-window excusal rules** (in `[trigger, trigger + drain_deadline + tolerance]`): (a) errors carrying `X-Cdt-Upstream == --drained-upstream` (ONLY when verified against `upstream_relay_map`); (b) HTTP `503` (or transport / post-upgrade WS drop without an HTTP status) for an agent whose session is moving off `--drained-relay-id`; (c) broker-relocation HTTP `502`/`503` ONLY when a planned drain was triggered AND the broker's initial relay was `--drained-relay-id` (unplanned broker session loss or loss on the surviving hub ALWAYS FAILS `broker_rpc_errors`); (d) primary-stream PTY `4503 relay_restart` closes.
- **Broker flush deviation (`broker_flush_mode`, `broker_debounce_ms`):**
  - The fake broker mirrors `pkg/agent/msgbuffer.go`'s v2.22 flush logic (`"\n\n"` join, 512 KiB / 64-id sub-flush splitting, per-agent lock, 3-attempt / 500ms pre-paste retry). Deviations from production's fixed 2 s debounce: configurable `--broker-debounce` (default `500ms`) and bounded 33-row large-body group coalescing (up to 45 s), echoed in the JSON report.
- **Sustained bounded-rate broker-RPC churn (`broker_session_concurrency`, `broker_rpc_rps`):**
  - Worker phases are staggered across one full cycle (`--broker-rpc-latency + --rpc-pacing`). A 100 ms steady-state sampler gates `broker_session_concurrency` on BOTH high-water `>= 116` AND `>= 70%` of samples `>= 116`.
- **Hub RSS (`hub_rss_peak`):** Requires `--memory-budget-mb` (provenance echoed in `memory.budget_source` via `--memory-budget-source`, default `operator_specified`) and either `--hub-rss-pids` (each PID's `/proc/<pid>/comm` is echoed in `pid_details` and verified against `--hub-rss-comm`, default `scion`, else non-waivable `INCOMPLETE`) or `--hub-rss-cmd` (labelled `source: "cmd_attested"`). Never falls back to driver RSS.
- **Planned drain (`planned_drain_4503` + `planned_drain_refuses_new_streams`):**
  - `planned_drain_4503` evaluates: (1) `>= 1` PTY close with code `4503` and reason `relay_restart`, (2) trigger-to-4503 close timing inside `[--drain-deadline - tolerance, --drain-deadline + tolerance]` with frozen `--hub-shutdown-grace=15s` and `--drain-deadline=13s`, (3) bounded pre-trigger accepted PTY stream on `--drained-relay-id` completes OK, and (4) `>= 1` agent session re-admitted carrying `>= 1` agent replacement operation.
  - `planned_drain_refuses_new_streams` is **measured directly**: shortly after `--drain-cmd` fires (after `GoAway` on the pre-trigger accepted-stream agent's session, while that agent's replacement reconnect dial is paused), the driver attempts to open a new PTY stream to that agent through `--hub-url` (with each probe dial context derived from the load-window context `loadCtx`) and verifies the draining relay refuses it (`PASS` if refused by a non-drained HTTP `503` or WS close `4503`, `FAIL` if accepted). HTTP `503` responses from the verified `--drained-upstream` retry every 150 ms up to the 5 s pre-re-admit probe deadline without consuming the 4-attempt budget for other retryable errors, and counts are disclosed in `drain.refuse_new_streams_drained_upstream_dials`, `drain.refuse_new_streams_other_error_attempts`, and `drain.refuse_new_streams_detail`.
- **Credential safety & Postgres auditability:** `--user-token`, `--broker-secret`, `--broker-secret-b64`, and `--pg-dsn` register empty defaults and read env only after flag parsing succeeds. `pg_rows_delivered` queries all run rows by `run_tag` independently of client HTTP success, reporting per-state breakdown (`dispatch_state[:delivery_outcome]`), up to 20 non-delivered row IDs, and `flusher_not_reached_exhausted`.

## Known Limitations (Assessor Checklist)

1. **`control_p99_added` and `deliver_call_p99_added` on 2-CPU cgroup containers are environment-limited:** In a 2-CPU container (`cpu.max = 200000 100000`), both hubs, 50 agents, the LB, and the driver share one process; `cpu.stat throttled_usec` rises heavily during 512 KiB deliver bursts (~48 s throttled in a 51 s deliver run vs ~1.8 s in phase2/broker-rpc). Acceptance latency bars must be evaluated on the 8-vCPU testbed (and any container test run must report `cpu.max` and `cpu.stat` `throttled_usec` delta).
2. **`/deliver` baseline vs load mix:** The unloaded serial `/deliver` baseline targets non-drained agents (local to the broker on hub-a) with small bodies, while load is >= 40% remote and includes 512 KiB calls. This biases toward FAIL (fail-closed); load p99 is dominated by regular calls (~10 of ~1100 are 512 KiB).
3. **Broker relay ID log scraping:** `internal/conduittest/broker.go` (`brokerSessionLogHandler`) learns the broker's Conduit `relay_instance_id` from the runtimebroker `"Conduit session established alongside the control channel"` Info log line. If that log text changes or the slog level rises above Info, the relay ID is empty and classification fails closed (`INCOMPLETE`).
4. **Drain-window excusal (a) accepts any HTTP status from the verified drained upstream:** Within `[trigger, trigger + drain_deadline + tolerance]`, errors carrying `X-Cdt-Upstream == --drained-upstream` (verified against `upstream_relay_map`) are excused regardless of status code and counted in `drain_excused_*`. A drain-path defect on the draining hub returning HTTP 500 instead of 503 would appear only in `drain_excused_*`, not as a FAIL.
5. **Surrogates (all disclosed):**
   - `control_p99_added` measures agent PTY open+echo+close rather than a hub→agent control RPC;
   - `deliver_paste_p99` measures fake-agent `RecordingTmuxRunner` handler time (`ExtraSubmits=2, 300ms`), not real `tmux` subprocess I/O;
   - `/logs?tail=1` stands in for broker list/status RPCs;
   - the fake broker uses `--broker-debounce=500ms` (production: 2 s) and bounded 45 s large-body group coalescing;
   - 512 KiB deliveries are 33 × 15,000-byte rows coalesced into one ≈509,947-byte `/deliver` (faithful to `MaxMessageLength = 16,000`; `messaging.offload_threshold_runes` must be disabled).
6. **Flusher retry/exhaustion fidelity deviations (fail-closed):**
   - When 3 pre-paste retries exhaust on 503/`not_reached`, `c19BrokerFlusher` increments `flusher_not_reached_exhausted` (surfaced in `deliver_errors` and `pg_rows_delivered`) rather than marking rows `failed` or re-queuing; stranded rows fail `pg_rows_delivered` with per-state breakdown.
   - `isRetryablePrePaste` retries `status == 0` transport/timeout errors (30 s client timeout vs production `BrokerDeliverTimeout = 115s`) and treats HTTP `409 in_flight` as a failure (production treats it as success). Both fail closed (`FAIL`, never false `PASS`).
7. **`http_429_count` is near-guaranteed by client concurrency == 128:** Client concurrency matches `DefaultMaxConcurrentRPCs = 128`, so the bar catches slot leaks and hub-side limits rather than over-admission.
8. **Send-to-receipt formula:** `receipt - (not_after_unix_ms - 92s) - clock_skew` (v2.22 §1.2/§6.2; Hub stamps `not_after = sent + 92s`). Lane 2a single-host profile pins `--clock-skew=0ms`.
9. **`ptone/scion#9944`:** No documented invocation depends on the defect. With README pins (`--message-hub-url`/`--broker-hub-url` on hub-a), runs are honest before and after the fix; unpinned runs before the fix produce 504s and failed rows caught by `deliver_errors` and `pg_rows_delivered`.
10. **In-process vs live testbed verification limits:** In-process verification uses a single test PID for RSS (`--hub-rss-comm=<test-binary>`), `DrainConduitForShutdown(15s, true)` + LB pool removal instead of real SIGINT, and an in-process RR proxy emitting `X-Cdt-Upstream`. Live Caddy must emit `X-Cdt-Upstream`; without it, L6b classification fails closed (`INCOMPLETE`).
11. **PTY-worker load-end cancellation sibling:** Interactive PTY echo workers (`makeLivePTYWorker`) still treat a read cancelled by load-window end as clean shutdown rather than a lower-bound stall sample; `control_p99_added` and `session_stall` already account for end-of-window stalls via the open-loop control probe.
12. **Provenance scope (`-buildvcs=false` & hub binaries):** Binaries built with `-buildvcs=false` and without `-ldflags "-X github.com/GoogleCloudPlatform/scion/hack/conduit-c19/c19driver.BuildCandidateSHA=<sha>"` report `provenance.build_revision_source="unavailable"`, which triggers the non-waivable `candidate_sha_unverified` profile deviation (`INCOMPLETE`) so an operator-asserted `--candidate-sha` alone cannot PASS. Note that embedded build info verifies the `conduit-c19` driver binary's source revision against `--candidate-sha`; the identity of the Hub binaries under test remains attested by the run record (binary digests), not measured by `conduit-c19`.
13. **Drain-window `POST /message` retry scope:** Only pre-row HTTP `503` refusals from the verified `--drained-upstream` inside `[trigger, trigger + drain_deadline + tolerance]` are retried through `--hub-url` with capped backoff (`<= 1s` per attempt, honoring `Retry-After`) up to `--drain-post-retry-budget` (default `12s`, echoed in `workload.drain_post_retry_budget_ms` and disclosed in `counts.message_post_drain_retries`). Transport errors or responses carrying a `message_id` are never retried so a persisted row can never be duplicated, and budget exhaustion still fails.
14. **Refusal-probe drained-upstream `503` retries:** During `planned_drain_refuses_new_streams`, HTTP `503` responses attributed to the verified `--drained-upstream` do not consume the 4-attempt budget reserved for other retryable errors; the probe retries every 150 ms up to the 5 s pre-re-admit deadline (while the probed agent's replacement reconnect dial remains paused, with each dial context derived from `loadCtx`) and discloses the counts in `drain.refuse_new_streams_drained_upstream_dials`, `drain.refuse_new_streams_other_error_attempts`, and `drain.refuse_new_streams_detail`. Deadline expiry with only drained-upstream answers still reports non-waivable `INCOMPLETE`, and any unexpected stream open still reports `FAIL`.

## Output & Exit Code

- Prints a human-readable bar table with verdict `PASS`, `PASS_WITH_WAIVERS`, `FAIL`, or `INCOMPLETE` to stdout (or JSON with `--json`).
- Unevaluated bars always carry `"evaluated": false, "pass": false`. Any unwaived unevaluated required bar produces verdict `INCOMPLETE` and exits `1`.
- Exits `0` on `PASS` or `PASS_WITH_WAIVERS`, `1` on `FAIL` / `INCOMPLETE` / runtime error, `2` on invalid or missing flags.
