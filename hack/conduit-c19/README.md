# `hack/conduit-c19` — Criterion 19 Conduit Live Load Driver

Non-shipped validation tooling for Conduit Criterion 19 (v2.17 / v2.22 §6.2). Never compiled into `./cmd/scion` or `./cmd/sciontool`.

## Build

```bash
go build -buildvcs=false -o /tmp/conduit-c19 ./hack/conduit-c19
```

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
  --allow-unevaluated=planned_drain_refuses_new_streams \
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
  --allow-unevaluated=planned_drain_refuses_new_streams \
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
  --allow-unevaluated=rotate_token_mix,planned_drain_refuses_new_streams \
  --message-ids-file=/tmp/c19-deliver-msg-ids.txt \
  --output=/tmp/c19-deliver.json
```
*(Note (`ptone/scion#9944`): `--message-hub-url` / `--broker-hub-url` pin message POSTs and the broker control channel to `hub-a` while PTY, probes, stalled tunnel, and `/logs` remain on `https://lb.internal`; the pin remains valid and harmless after `ptone/scion#9944` lands.)*

## Measurement Semantics & Claim Boundaries

See [BARS.md](BARS.md) for the complete per-bar audit table (every bar across all modes, numerator/denominator, gating error counters, minimum sample and offered-load gates, waivability, and exact `PASS`/`FAIL`/`INCOMPLETE` conditions).

- **Frozen L6 profile enforcement & strict waiver allowlist (`workload` JSON + `profile_deviations`):**
  - Every workload parameter (`profile`, `agents`, `duration_ms`, `deliver_interval_ms`, `extra_submits`, `extra_submit_delay_ms`, `large_body_count`, `large_body_pacing_ms`, `pty_count`, `baseline_samples`, `control_probe_rate`, `rpc_concurrency`, `rpc_pacing_ms`, `broker_rpc_latency_ms`, `effective_max_concurrent_rpcs`, `broker_debounce_ms`, `clock_skew_ms`, `hub_shutdown_grace_ms`, `drain_deadline_ms`, `drain_deadline_tolerance_ms`, `stalled_tunnel`) is echoed in `report.workload`.
  - Any deviation from the selected mode's frozen L6 profile (`L6a`/`L6b`/`L6c` in [BARS.md](BARS.md)) is listed in `workload.profile_deviations` and marks the affected profile bars non-waivable `INCOMPLETE` (never downgrading a `FAIL` to `INCOMPLETE`). In particular, `--hub-shutdown-grace` is pinned to `15s` and `--drain-deadline` must equal `hub_shutdown_grace - 2s` (`13s`).
  - `--allow-unevaluated` is strictly allowlisted to the 3 bars unmeasurable by design: `rotate_token_mix`, `planned_drain_refuses_new_streams`, and `pg_rows_delivered` (the latter ONLY with `--pg-waiver-reason='<external psql verification>'`, echoed in `pg_check.waiver_reason`). Any other bar name is rejected at startup (exit `2`), and `BuildReport` refuses to waive any bar with `waivable: false`. Weakening `--deliver-interval=1h`, `--extra-submits=0`, `--agents=2`, `--large-body-count=1`, `--duration=1s`, `--drain-deadline=2s`, `--drain-deadline-tolerance=1h`, `--clock-skew=5s`, disabling `--stalled-tunnel`, or omitting drain/RSS can **never** produce `PASS`.
- **Relay-hop share (`deliveries_remote`/`deliveries_local`, `large_remote`/`large_local`, `broker_rpcs_remote`/`broker_rpcs_local`):**
  - In `deliver` mode, every HTTP 200 delivery is classified as **remote** when the agent's current `Welcome.relay_instance_id` differs from the broker's current relay, and **local** otherwise (emitting both full-run and pre-drain counts).
  - **Requires `--broker-hub-url` pinned to a single hub** (differing from `--hub-url` LB): because `/deliver` goes to `--broker-hub-url`, the broker's relay ID is only a valid stand-in for the serving hub when `--broker-hub-url` is pinned; if unpinned (`broker_hub_url == hub_url`), the relay-hop floor is marked non-waivable `INCOMPLETE` (`broker_hub_url_not_pinned`).
  - When a planned drain occurs (`--drain-after=25s` inside `--duration=45s`), the deliver relay-hop floor (`>= 25%` of periodic deliveries remote AND `>= 1` 512 KiB delivery remote) is evaluated over the **pre-drain window** while both hubs are active (otherwise over the full run); if not met, `deliver_paste_p99`, `send_to_receipt_max`, `combined_deliver_max`, and `deliver_call_p99_added` are marked non-waivable `INCOMPLETE` with the failing clause(s) disclosed.
  - In `broker-rpc` (L6b) mode, every HTTP 200 `/logs` RPC is classified as **remote** vs **local** via the LB's `X-Cdt-Upstream` response header vs the broker's owning relay (or `--broker-upstream`). The broker-RPC relay-hop floor (`>= 25%` remote, pre-drain when draining; else full run) marks `broker_rpc_errors` and `broker_session_concurrency` non-waivable `INCOMPLETE` if not met.
- **What "control p99" (`control_p99_added`), `deliver_call_p99_added` & `session_stall` measure:**
  - `control_p99_added` (all modes): a live PTY WebSocket open + single echo + clean close on a non-drained candidate agent (selected in order from agents NOT on `--drained-relay-id`, shared with the stalled bulk TCP tunnel, and completely off the broker `/logs` churn path). Baseline and under-load probes always target the exact same non-drained agent (`probe_agent_id`, `stalled_tunnel_agent_id` echoed in JSON); if no non-drained candidate accepts the stalled tunnel, `stalled_tunnel_backpressure` reports `INCOMPLETE` with the reason rather than falling back onto a draining hub.
  - Baseline runs 2 discarded warmup probes followed by `--baseline-samples` (default 30, min 25) recorded probes before opening the stalled tunnel or load loops; under-load probes use **open-loop** absolute-tick scheduling (`loadStart + k*interval` at `--control-probe-rate`, default `4.0`/s). Any ticks whose scheduled time passes while a probe is blocked are recorded as coordinated-omission samples (`doneAt - intendedTick`) and counted in `control_probe_omitted_ticks`, and `load_n` must reach `>= 90%` of expected ticks (non-waivable `INCOMPLETE` below floor unless already `FAIL`).
  - `deliver_call_p99_added` (`deliver` mode): directly measures broker→hub `/deliver` RPC latency (`max(0, p99(load_deliver_call) - robust_baseline_deliver_call_p99) < 100 ms`), running an unloaded baseline of 2 warmup + `--baseline-samples` `interrupt: true` (0 ms debounce) deliveries before load starts, and disclosing load `p50`/`p95`/`p99` plus regular vs 512 KiB breakdown (`deliver_call_regular`, `deliver_call_512k`).
  - Any baseline or non-drain under-load control-probe or PTY echo failure fails both `session_stall` and `control_p99_added`. **Exact drain-window excusal rules** (in `[trigger, trigger + drain_deadline + tolerance]`): (a) errors carrying `X-Cdt-Upstream == --drained-upstream`; (b) HTTP `503` (or transport / post-upgrade WS drop without an HTTP status) for an agent whose session is moving off `--drained-relay-id` (the brief reconnect gap — non-503 HTTP errors such as `500`, `409`, `401`, `429` are NEVER excused even without `X-Cdt-Upstream`); (c) broker-relocation HTTP `502` (`"no HTTP endpoint configured"`) or `503` within `reconnect_after_ms + 3s` of broker GoAway/session loss (reported separately as `broker_relocation_errors`); (d) primary-stream PTY `4503 relay_restart` closes. Surviving-node non-503 errors, errors for surviving-relay agents, header-less PTY replacement re-dial failures, and errors outside the drain/relocation window are NEVER excused.
- **Broker flush deviation (`broker_flush_mode`, `broker_debounce_ms`):**
  - The fake broker mirrors `pkg/agent/msgbuffer.go`'s v2.22 flush logic (`"\n\n"` join, 512 KiB / 64-id sub-flush splitting, per-agent lock, 3-attempt / 500ms pre-paste retry including pre-send connection errors). Deviations from production's fixed 2 s debounce: (1) configurable shorter `--broker-debounce` (default `500ms`) for regular deliveries, and (2) deterministic bounded group coalescing (up to 45 s) for 33-row large bodies so slow `/message` POSTs under 128-way churn cannot split a 512 KiB delivery into sub-threshold flushes. Both `broker_flush_mode` (`mirrored_v2_22_short_debounce_with_large_group_coalesce`) and `broker_debounce_ms` are echoed in the JSON report.
- **Sustained bounded-rate broker-RPC churn (`broker_session_concurrency`, `broker_rpc_rps`):**
  - Worker phases are staggered evenly across one full cycle (`--broker-rpc-latency + --rpc-pacing`). The README commands use `--rpc-concurrency=128 --rpc-pacing=100ms --broker-rpc-latency=5000ms`, which sustains ~120–125 concurrent in-flight broker-session RPCs (`>= 116`) steadily across the run at ~23–25 `/logs` RPS rather than a bursty square wave or ~300 unpaced RPS.
  - A 100 ms steady-state sampler (after ramp-up, excluding broker-relocation windows) gates `broker_session_concurrency` on BOTH high-water `>= 116` AND `>= 70%` of samples `>= 116` (emitting `broker_session_conc_sustained_share`, `p10`, `p50`, and `broker_rpc_rps`). Square-wave ratios such as `3000ms` pacing / `4500ms` latency FAIL.
- **Percentiles:** Nearest-rank (`idx = ceil(p*n) - 1`), so p99 equals the maximum for `n <= 100`.
- **512 KiB paste bar (`deliver_paste_p99`):** Evaluated strictly on 512 KiB deliveries (`deliver_paste_512k`, 33 × 15,000-byte rows + Hub `RenderDeliveryText` envelopes ≈ **498 KiB** / 509,947 bytes, offload disabled), dispatched in per-body goroutines at absolute offsets `loadStart + i * Duration/(count+1)`. Fails if fewer than `--large-body-count` samples are recorded or if observed payload bytes are below 496 KiB. Measures the fake-agent `RecordingTmuxRunner` handler time (including extra submits, not real `tmux`), disclosed in the JSON bar `note`.
- **Offered load (`offered_load`) & broker-session concurrency (`broker_session_concurrency`):**
  - `offered_load` requires `deliver_periodic_attempts >= 90%` of `agents * duration / deliver_interval` (excludes large-body injections; catches closed-loop slowdown / dropped ticks).
  - `broker_session_concurrency` is always evaluated against `conduit.DefaultMaxConcurrentRPCs` (`>= 116`, i.e., `90%` of `128`) so low `--rpc-concurrency` or `--broker-rpc-latency=0` cannot vacuously pass.
  - `http_429_count` counts direct HTTP 429s from `/message`, every `/deliver` attempt (including retried attempts inside the broker flusher, without double-counting), control probes, and broker-session 429s surfaced by Hub `/logs` as HTTP 502. A non-default `--broker-max-concurrent-rpcs` override marks `http_429_count` `INCOMPLETE` (when 429s == 0) with `non_default_max_concurrent_rpcs` disclosed.
- **Postgres row verification (`pg_rows_delivered`) vs `deliver_errors`:**
  - `deliver_errors` verifies broker-observed `/deliver` HTTP outcomes only (and surfaces `flusher_not_reached_exhausted` when 503/`not_reached` retries exhaust).
  - `pg_rows_delivered` verifies 100% of run rows in Postgres (`WHERE recipient_id = ANY($1) AND created >= $2 AND msg LIKE '%' || $3 || '%'` by `run_tag`, requiring `found >= post_attempts` and `delivered == found`) when `--pg-dsn` (`C19_PG_DSN`) is supplied, and reports a per-state breakdown (`pg_check.state_breakdown`: `dispatch_state[:delivery_outcome]`) plus up to 20 non-delivered row IDs (`pg_check.non_delivered_ids`) so stranded `dispatched` vs `partial` rows are immediately diagnosable. Without `--pg-dsn`, `pg_rows_delivered` is `INCOMPLETE` unless waived with `--allow-unevaluated=pg_rows_delivered --pg-waiver-reason='<external psql verification>'`.
- **Rotate-token claim boundary (`rotate_token_mix`):** The Hub exposes no HTTP endpoint invoking `Server.RequestAgentTokenRotation`. `deliver` mode always emits `rotate_token_mix` as unevaluated (`not exercised: no Hub rotation route`), yielding `INCOMPLETE` unless waived with `--allow-unevaluated=rotate_token_mix` (echoed in the JSON report).
- **Hub RSS (`hub_rss_peak`):** Requires `--memory-budget-mb` and either `--hub-rss-pids` or `--hub-rss-cmd`. Never falls back to driver RSS. When `--drain-cmd` is set with `>= 2` PIDs, `--drained-hub-pid` is required; only that explicitly designated PID disappearing (`ENOENT`) after drain trigger is excused and recorded (`exited_after_drain_pid`), while a surviving hub crash fails the bar.
- **Planned drain (`planned_drain_4503` + `planned_drain_refuses_new_streams`):**
  - `planned_drain_4503` evaluates: (1) `>= 1` PTY close with code `4503` and reason `relay_restart`, (2) trigger-to-4503 close timing inside `[--drain-deadline - tolerance, --drain-deadline + tolerance]` (defeating immediate-kill at SIGINT), (3) bounded pre-trigger accepted PTY stream completes OK during the drain window, and (4) `>= 1` agent session re-admitted after drain trigger carrying `>= 1` replacement operation on a re-admitted session or re-dialed PTY stream.
  - `planned_drain_refuses_new_streams` is split out as a separately named bar (always `INCOMPLETE` unless waived via `--allow-unevaluated=planned_drain_refuses_new_streams`; verify via direct-node L2/L3 drain check).
- **Credential safety:** `--user-token`, `--broker-secret`, `--broker-secret-b64`, and `--pg-dsn` register empty defaults and read from environment variables only after flag parsing succeeds, so `-h` and flag parse errors never print secrets.
- **Postgres auditability:** Emits `run_tag` (included on both regular and 512 KiB rows), `counts.message_rows_created`, and mandatory `--message-ids-file` in `deliver` mode (recording each created row ID immediately even on partial failures).

## Output & Exit Code

- Prints a human-readable bar table with verdict `PASS`, `FAIL`, or `INCOMPLETE` to stdout (or JSON with `--json`).
- Unevaluated bars always carry `"evaluated": false, "pass": false`. Any unwaived unevaluated required bar produces verdict `INCOMPLETE` and exits `1`.
- Exits `0` only on verdict `PASS`, `1` on `FAIL` / `INCOMPLETE` / runtime error, `2` on invalid or missing flags.
