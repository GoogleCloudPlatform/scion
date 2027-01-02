---
title: Observability
description: Monitoring agents with logs and metrics.
---

Scion provides comprehensive observability for agent containers and system components through the `sciontool` telemetry pipeline and OpenTelemetry log bridging. This guide covers how to monitor agent activity, collect logs, and integrate with cloud-native observability platforms like Google Cloud Logging and Trace.

## Architecture Overview

Scion's observability architecture follows a "forwarder" pattern where `sciontool` acts as a local collector inside each agent container, and system components (Hub and Broker) bridge their logs directly to a central backend.

```
┌─────────────────────────────────────────┐
│           Agent Container               │
│                                         │
│  ┌─────────────┐                       │
│  │   Agent     │ OTLP (localhost:4317) │
│  │  (Claude/   │───────┐               │
│  │   Gemini)   │       │               │
│  └─────────────┘       │               │
│                        ▼               │
│              ┌─────────────────┐       │
│              │   sciontool     │       │
│              │   forwarder     │       │
│              └────────┬────────┘       │
│                       │                │
│                       │ OTLP (Cloud)   │
└───────────────────────┼────────────────┘
                        │
                        ▼
              ┌─────────────────┐
              │  Cloud Backend  │
              │ (Logging/Trace) │
              └─────────────────┘
                        ▲
                        │ OTLP (Cloud)
              ┌─────────┴─────────┐
              │    System Logs    │
              │  (Hub & Broker)   │
              └───────────────────┘
```

## Administrator Setup: Cloud Logging

To centralize logs and traces from all Scion components in Google Cloud, you must configure the OTLP endpoints and project identifiers.

### Connecting Hub and Broker Logs

The Scion Hub and Runtime Broker use structured logging (`slog`) with an OpenTelemetry bridge. To enable log forwarding to Google Cloud:

1.  **Configure Environment Variables**: Set the following on your Hub and Broker server processes:

    ```bash
    # Enable OTel log forwarding to an OTLP collector (for example a local
    # OpenTelemetry Collector that forwards to Google Cloud). For direct
    # Google Cloud Logging without a collector, use SCION_CLOUD_LOGGING=true
    # below — monitoring.googleapis.com does not accept OTLP.
    export SCION_OTEL_LOG_ENABLED=true
    export SCION_OTEL_ENDPOINT="localhost:4317"
    export SCION_OTEL_INSECURE=true

    # Specify your GCP Project ID
    export SCION_GCP_PROJECT_ID="your-project-id"
    ```

2.  **Authentication**: Ensure the service account running the Hub/Broker has the following IAM roles:
    - `roles/logging.logWriter`
    - `roles/cloudtrace.agent`
    - `roles/monitoring.metricWriter`

### Direct Cloud Logging (Alternative)

As an alternative to the OTel pipeline, the Hub and Broker can send logs directly to Google Cloud Logging using the `cloud.google.com/go/logging` client library. This is simpler to set up when you only need log forwarding without traces or metrics:

```bash
# Enable direct Cloud Logging
export SCION_CLOUD_LOGGING=true
export SCION_GCP_PROJECT_ID="your-project-id"

# Optional: customize the log name (default: "scion-server")
export SCION_CLOUD_LOGGING_LOG_ID="scion-hub"

scion server start --enable-hub
```

Both approaches can be used simultaneously — OTel for the full telemetry pipeline and Cloud Logging for direct log delivery.

### Google Cloud Error Reporting Integration

For platform operators running in Google Cloud, Scion's logging handlers (`GCPHandler` and `CloudHandler`) natively integrate with **Google Cloud Error Reporting** to automatically discover, group, and track application errors:

1.  **Service Context Grouping**: The loggers automatically inject a `serviceContext` group containing the system component name (e.g. `scion-hub`, `scion-broker`, or `scion-server`) and its build version on all log entries across all severity levels.
2.  **Automated Error Capture**: On any log entry of severity `ERROR` or higher, the loggers automatically parse the caller's stack frame and inject a `stack_trace` string along with a specific `@type` metadata annotation (set to `type.googleapis.com/google.devtools.clouderrorreporting.v1beta1.ReportedErrorEvent`).
3.  **Preservation of Custom Annotations**: These attributes allow GCP Error Reporting to instantly parse and group log entries. If your application or a custom hook logs a pre-structured error that already specifies a custom `@type` field, Scion preserves your custom annotation instead of overriding it.

This features works transparently with both the standard OTel log-bridging handler and the direct `cloud.google.com/go/logging` client library.

### Configuring Agent Telemetry

Agents use `sciontool` as their init process, which includes an embedded OTLP forwarder. This forwarder must be configured to point to your cloud backend.

#### Via Settings File (Recommended)

The preferred approach is to configure telemetry in `settings.yaml`. Settings at the global level apply to all agents; project-level settings apply to a specific project. Templates cannot set telemetry (a template's `telemetry:` block is ignored), and an individual agent can only turn it on or off; the project's telemetry policy beats both. See the [telemetry ladder](/scion/reference/settings-precedence/#the-telemetry-ladder).

```yaml
# In ~/.scion/settings.yaml (global) or .scion/settings.yaml (project)
telemetry:
  enabled: true
  cloud:
    enabled: true
    # Use GCP-native SDKs for Cloud Monitoring, Cloud Trace, and Cloud Logging.
    # (Do not point endpoint at monitoring.googleapis.com — it does not accept OTLP.)
    provider: gcp
    # Required when exporting to Google Cloud — without it the metrics
    # dashboard has no project to query and stays empty.
    gcp_project_id: "my-gcp-project"
  filter:
    events:
      exclude:
        - "agent.user.prompt"
```

To forward to a generic OTLP collector (such as a local host OpenTelemetry Collector) instead of using GCP-native SDKs, omit `provider: gcp` and set `endpoint` and `protocol: grpc`. See [Local Host OpenTelemetry Collector](/scion/hosted/single-node/metrics/#5-alternative-local-host-opentelemetry-collector) for a complete setup, the [Orchestrator Settings Reference](/scion/reference/orchestrator-settings/#telemetry-configuration-telemetry) for the full field reference, and [Metrics & OpenTelemetry](/scion/hosted/single-node/metrics/#configuration-hierarchy) for how settings merge across scopes.

#### Via Hub Environment Variables

For hosted deployments, environment variables can be set at the Project or Broker level on the Hub. These are automatically injected into every agent container.

```bash
# GCP-native export
SCION_TELEMETRY_CLOUD_PROVIDER="gcp"
SCION_GCP_PROJECT_ID="your-project-id"
SCION_TELEMETRY_ENABLED="true"
```

For a generic OTLP collector instead of GCP-native export, set `SCION_OTEL_ENDPOINT="host.docker.internal:4317"` and `SCION_OTEL_INSECURE="true"` (and omit `SCION_TELEMETRY_CLOUD_PROVIDER`; omit `SCION_OTEL_INSECURE` if the collector terminates TLS).

#### Harness-Specific Configuration

When the `tokenomics.usage_ledger` experiment is active on the Hub, `sciontool` probes `GET /api/v1/agents/{id}/usage/capabilities` at container start and automatically enables **loopback-only native OTel** (`SCION_NATIVE_TELEMETRY_POLICY=metering`) to `127.0.0.1` for harnesses with native usage derivation (`claude`, `codex`, `gemini-cli`, `copilot`, `antigravity`), even when no `telemetry:` block or cloud provider is configured in `settings.yaml`. No cloud export of native harness signals or prompt logging is enabled in this mode (even if `sciontool` has an active cloud exporter for its own spans and analytics), and Hub usage metering continues even if a configured cloud exporter fails to start (surfacing `delivery_state=degraded` in telemetry diagnostics). Explicit `telemetry.enabled: false` (in Hub settings, project policy, or `--disable-telemetry`) still disables both telemetry and usage metering; use `telemetry.cloud.enabled: false` to disable cloud export while keeping Hub metering active.

Each harness integrates with `sciontool`'s telemetry pipeline differently depending on its native telemetry support:

- **OpenTelemetry-native harnesses** (e.g. `opencode`): These harnesses emit OTLP data directly. Point them at the `sciontool` forwarder on localhost:
  - **gRPC (Default)**: `OTEL_EXPORTER_OTLP_ENDPOINT="localhost:4317"`
  - **HTTP**: `OTEL_EXPORTER_OTLP_ENDPOINT="http://localhost:4318"`

- **Claude Code (logs-first route)**: Claude Code emits structured OTLP log records (scope `com.anthropic.claude_code.events`) rather than spans or metrics. The `sciontool` receiver normalizes Claude's event names to the canonical `agent.*` namespace (e.g. `user_prompt` → `agent.user.prompt`) and **unconditionally redacts** all Claude log bodies to protect prompt privacy, regardless of the configured filter policy. When Claude is the active harness and telemetry is enabled, the broker propagates the telemetry backend configuration (`gcp` or `otlp`) via the `SCION_TELEMETRY_CLOUD_PROVIDER` environment variable to `sciontool` to prevent accidental metrics export before credentials are available.

- **Gemini CLI**: The harness provisioner points Gemini CLI's native OTel (logs and metrics) at the local `sciontool` receiver over gRPC on `4317`, so it passes through redaction and identity stamping. Its usage (`gen_ai.api.calls`, `scion.usage.tokens`) is derived from the native `gemini_cli.api_response` and `gemini_cli.api_error` log events — see the usage source description under [Automated Metrics Collection](/scion/hosted/single-node/metrics/#automated-metrics-collection). Session metrics still come from session-file parsing — see [Session Metrics (Gemini)](/scion/hosted/single-node/metrics/#session-metrics-gemini).

- **Copilot, Grok Build, and Antigravity**: The harness provisioner always points the native OTel exporter at the local `sciontool` receiver (Copilot and Antigravity over HTTP/protobuf on `4318`, Grok Build over gRPC on `4317`), never directly at `SCION_OTEL_ENDPOINT`, so their telemetry passes through redaction and identity stamping. Antigravity (`agy >= 1.5.31`) exports uncompressed `http/protobuf` `antigravity.gen_ai.usage` logs and disables trace export (`ANTIGRAVITY_OTEL_TRACES_EXPORTER=none`) in metering/loopback-only mode. `SCION_COPILOT_OTEL_ENDPOINT`, `SCION_GROK_BUILD_OTEL_ENDPOINT`, and `SCION_ANTIGRAVITY_OTEL_ENDPOINT` override the endpoint for local debugging only; they bypass redaction entirely. See [Supported Harnesses](/scion/supported-harnesses/).

:::caution[Reserved telemetry variables]
When a harness provisioner configures native telemetry, the variables that control it are reserved: `CLAUDE_CODE_ENABLE_TELEMETRY`, `GEMINI_TELEMETRY_*`, `COPILOT_OTEL_*`, `GROK_TELEMETRY_*`, `GROK_EXTERNAL_OTEL`, `ANTIGRAVITY_OTEL_*`, and `OTEL_*`. If the runtime environment (for example, Project or Broker env on the Hub) sets any of them to a value other than the one the provisioner generated, the agent fails to start with a `native telemetry policy conflict` error naming the key.
:::

These harness-specific env vars are injected at agent start time via the harness config's `env` map and are separate from the Scion telemetry settings. Scion injects `SCION_HARNESS` into every agent container, and `SCION_MODEL` when the agent's configuration names a model, to enable harness-aware telemetry attribution (see [Native Metrics Pipeline](/scion/hosted/single-node/metrics/#native-metrics-pipeline) for how a missing model is labelled).

## Exporting Logs over OTLP

The hub, the broker and the agents can send their logs to any OTLP log receiver, such as an OpenTelemetry Collector or [Grafana Loki](https://grafana.com/oss/loki/), separately from traces and metrics. The hub and broker send the server log, the message log and the artifact log, and agents send theirs through their telemetry pipeline. This is export only: the Web UI log viewers read from Cloud Logging, or from a log query adapter with the [`hub.log_query_http`](/scion/reference/experiments/) experiment.

### Sending Hub and Broker Logs

Point the log bridge at the receiver with the log-only variables, on every hub and broker process:

```bash
export SCION_OTEL_LOG_ENDPOINT="http://loki:3100/otlp"   # Loki 3.x; /v1/logs is appended
export SCION_OTEL_LOG_PROTOCOL=http                      # Loki accepts OTLP only over HTTP
# Multi-tenant Loki, or Grafana Cloud credentials:
export SCION_OTEL_LOG_HEADERS='{"X-Scope-OrgID":"tenant-a"}'
```

With `SCION_OTEL_LOG_ENDPOINT` set, the bridge reads only the `SCION_OTEL_LOG_*` variables (`ENDPOINT`, `PROTOCOL`, `HEADERS`, `INSECURE`). The shared `SCION_OTEL_*` headers and TLS settings stay with `SCION_OTEL_ENDPOINT`, which Hub metrics also use over gRPC, so a collector credential is never sent to the log destination. An `https://` endpoint uses the system trust store (or the standard `OTEL_EXPORTER_OTLP_LOGS_CERTIFICATE`).

The server log, the message log and the artifact log all go through this bridge. Each record is exported with:

- the component as `service.name` (`scion-hub`, `scion-broker` or `scion-server`) and `scion` as `service.namespace`. Loki indexes them as the `service_name` and `service_namespace` labels;
- `log_name`: the Cloud Logging log the record belongs to (`scion-server`, `scion-messages` or `scion-artifacts`);
- its attributes, such as `agent_id`, `project_id`, `broker_id`, `subsystem`, `hub` (the hub name, as in the Cloud Logging `hub` label), and the message log's `sender`, `recipient` and `msg_type`, as structured metadata.

Loki needs structured metadata enabled for these (`limits_config.allow_structured_metadata`, the default since Loki 3.0). To fan out to several backends, point the endpoint at an OpenTelemetry Collector or Grafana Alloy and add the exporters there.

### Sending Agent Logs

Agents forward their harness's logs through the `sciontool` telemetry pipeline. Give them a log-only destination with `telemetry.cloud.logs`, in the settings at any level (hub, project, template or agent):

```yaml
telemetry:
  cloud:
    logs:
      endpoint: "http://loki:3100/otlp"   # host:port for gRPC, a URL for http
      protocol: http                      # Loki accepts only http
      headers:
        X-Scope-OrgID: "tenant-a"
      # insecure: true                    # plaintext to a host:port endpoint
```

The agent receives it as `SCION_OTEL_LOG_ENDPOINT`, `SCION_OTEL_LOG_PROTOCOL`, `SCION_OTEL_LOG_HEADERS` and `SCION_OTEL_LOG_INSECURE`, the same variables the server reads. The agent's logs go to this destination instead of the cloud destination (`telemetry.cloud.endpoint`, or GCP-native export), which keeps the traces and metrics. Without a usable cloud destination, traces and metrics are not exported, but the logs still are; this includes the `gcp` provider without a project ID, or without credentials when the metadata server is blocked. None of the cloud destination's headers or TLS settings apply to the log destination. On substrate runtimes, the endpoint's host is added to the agent's egress allowlist, as the cloud destination's is.

Every forwarded resource carries `scion` as `service.namespace`, `scion-agents` as `log_name`, the hub name as `hub`, and the agent identity the pipeline stamps (`scion.agent.id`, `scion.project.id`, `scion.broker.id`, ..., which Loki stores as `scion_agent_id`, `scion_project_id`, `scion_broker_id`). The pipeline drops any attribute a harness sends under one of those names, so an agent's record cannot pass for a message or for another agent's or hub's record. This guards the pipeline, not the receiver: a process in the agent container that sends to it directly, with the same headers, can write any record, as a Cloud Logging writer credential could. The headers are visible inside the agent container, as the cloud destination's are. Elsewhere they are treated as secrets, as `telemetry.cloud.headers` is: `GET /api/v1/admin/server-config` shows each value as `********` (a save that sends the placeholder back keeps the stored value only when nothing else in `telemetry.cloud` changes), and agent responses leave them out for callers without `agent.attach`.

## Agent Logs

Agent logs are written to `/home/scion/agent.log` inside the container. The sciontool logging system writes to both stderr and this file.

Each `agent.log` line starts with a UTC RFC 3339 timestamp, followed by `[sciontool] [LEVEL]`, an optional `[TAG]`, and the message, for example `2026-10-02T00:30:15.123456789Z [sciontool] [INFO] [LIMITS_EXCEEDED] Agent stopped: ...`. Per-service `<name>.lifecycle.log` lines use the same timestamp in brackets: `[2026-10-02T00:30:15.123456789Z] message`. Timestamps are always UTC, whatever `TZ` the agent runs with; the agent process itself keeps its own `TZ`.

### Cloud Log Viewer & Hub API

Scion provides a built-in Cloud Log Viewer in the Web UI to stream agent and system diagnostics logs in real time. It is backed by the Hub API:
- `GET /api/v1/agents/:id/logs` (and `GET /api/v1/projects/:projectId/agents/:agentId/logs`) retrieves the persisted `agent.log` from the agent's Runtime Broker.
- `GET /api/v1/agents/:id/cloud-logs` and `GET /api/v1/agents/:id/cloud-logs/stream` (and their project-scoped counterparts), plus `GET /api/v1/admin/diagnostics/logs` and `GET /api/v1/admin/diagnostics/logs/stream` (requires `hub.diagnostics.read`), query and tail Google Cloud Logging. On all six cloud log endpoints, the `severity` query parameter accepts only a Cloud Logging severity name (`DEFAULT`, `DEBUG`, `INFO`, `NOTICE`, `WARNING`, `ERROR`, `CRITICAL`, `ALERT`, or `EMERGENCY`, matched ASCII case-insensitively); any other non-empty value is refused before a filter is built with HTTP `400` (`validation_error`, `details.field: "severity"`).

### Log Ownership and Permissions

The `sciontool` utility ensures that `agent.log` is owned by the `scion` user during initialization, even if `sciontool` is initially run as root. The log file is created with permissive `0666` permissions to ensure multiple processes can contribute to the log stream.

### Log Levels

Scion uses four log levels: **DEBUG** (detailed diagnostics), **INFO** (normal operational events, the default), **WARN** (something an operator should notice) and **ERROR** (failures). The Hub and Broker server log, the CLI's `[DEBUG]` lines on stderr, and `sciontool`'s `agent.log` all read their level from one shared setting, described in [Controlling the Log Level](#controlling-the-log-level).

## Controlling the Log Level

### `SCION_LOG_LEVEL`

`SCION_LOG_LEVEL` sets the level for the server, the CLI and `sciontool`. The value is a comma-separated list:

- The first entry, if it has no `=`, is the **default level**: `debug`, `info`, `warn` (or `warning`) or `error`. Names are case-insensitive. If you leave it out, the default level is `info`.
- Each further entry is a **per-component level**: `<component>=<level>`.

```bash
# Everything at DEBUG
SCION_LOG_LEVEL=debug scion server start --enable-hub

# Only warnings and errors
SCION_LOG_LEVEL=warn scion server start --enable-hub

# INFO overall, DEBUG for auth decisions
SCION_LOG_LEVEL=info,hub.auth=debug scion server start --enable-hub

# CLI: show only the [hubsync] debug lines of a CLI command
SCION_LOG_LEVEL=info,hubsync=debug scion list
```

Component names are the server's [subsystem names](#available-subsystems), such as `hub.auth` or `broker.heartbeat`, and the tags on the CLI's `[DEBUG]` lines, such as `hubsync`. Matching is hierarchical on dots: `hub=debug` applies to `hub.auth` and `hub.maintenance.pull-images` unless a longer key such as `hub.auth=info` is also given. Component keys that match nothing are accepted and have no effect.

Server output written through Go's standard `log` package (for example lines that start with `Warning:`) is logged at INFO level, so `SCION_LOG_LEVEL=warn` or `error` hides it.

If a level name is not valid, Scion prints a warning to stderr once and falls back: an invalid default level becomes `info`, and an invalid component entry is ignored.

Where each part of Scion applies the level:

| Part | Where it applies |
| :--- | :--- |
| Hub and Broker server log | The default level and per-component levels filter the main server log on every sink: stdout, OpenTelemetry and direct Cloud Logging. OpenTelemetry export used to receive DEBUG records even at the default level; it now follows `SCION_LOG_LEVEL` like the other sinks. The HTTP request log and the message log are an access and audit trail: `SCION_LOG_LEVEL` can only make them more verbose (`debug`), so `warn` or `error` never drops their INFO entries. |
| CLI | `[DEBUG]` lines on stderr appear when the default level is `debug`. Tagged lines such as `[hubsync]` also appear when that tag's component level is `debug`. |
| `sciontool` (`agent.log`) | The default level filters DEBUG, INFO and WARN lines. A tag on a line, or a `subsystem` attribute on a structured log record, is matched against the per-component levels. |

The log level only changes logging. It does not enable any HTTP routes; diagnostic endpoints are controlled separately by `scion server start --enable-debug-endpoints`.

### Precedence

When more than one source sets a level, the one with the highest precedence wins:

1. **Flag**: `scion server start --debug` sets the server's default level to `debug` and keeps any per-component levels from the environment. `scion --debug` turns on all of the CLI's `[DEBUG]` output for that command only; it does not change the environment of agents the command starts. `sciontool --log-level <spec>` takes the same syntax as `SCION_LOG_LEVEL` and replaces it completely.
2. **Environment variable**: `SCION_LOG_LEVEL`, or the deprecated `SCION_DEBUG` (see below).
3. **Setting**: the `server.log_level` setting (or `SCION_SERVER_LOGLEVEL`) has the lowest precedence of the explicit sources. The server applies it at startup and again on a file-mode settings reload or admin server-config save, and the change reaches every sink, including direct Cloud Logging. Clearing it reverts to the default. At startup the server logs one `Log level resolved` line with the level and the source that set it (`default` when the setting holds the default value). The line is logged at INFO, or at WARN when the level is `warn`, so it is hidden only at `error`. Its values are `debug`, `info`, `warn` and `error`; see the [server configuration reference](/scion/reference/server-config/).
4. **Default**: `info`.

If both `SCION_LOG_LEVEL` and `SCION_DEBUG` are set, `SCION_LOG_LEVEL` wins.

### `SCION_DEBUG` (deprecated)

`SCION_DEBUG` is deprecated and is planned for removal one release after its deprecation. It still works: any non-empty value means the same as `SCION_LOG_LEVEL=debug`, for the server, the CLI and `sciontool`. The one exception is `scion` commands run inside an agent, which ignore it (see [Debugging an agent](#debugging-an-agent)). When it is used, each process prints this warning to stderr once:

```text
Warning: SCION_DEBUG is deprecated and will be removed in a future release; use SCION_LOG_LEVEL=debug instead.
```

Because `SCION_DEBUG` is now an alias, a Hub or Broker started with `SCION_DEBUG` set in its environment logs at DEBUG level, which it did not do before. The warning is not written to `agent.log`. `sciontool hook` and `sciontool status` run as short-lived subprocesses whose stderr their caller captures, so they never print it.

Switch scripts and environment files from `SCION_DEBUG=1` to `SCION_LOG_LEVEL=debug`.

### Debugging an agent

Agents do not inherit debug settings. A Hub or Broker running with `--debug` (or with a debug level in its own environment) and `scion --debug` on the command line no longer set `SCION_DEBUG` or `SCION_LOG_LEVEL` in the agents they start. Earlier releases set `SCION_DEBUG=1` in every agent in those cases, which made `scion` commands inside agents print debug output. Agents started by an older Hub or Broker may still have `SCION_DEBUG=1` in their environment, so `scion` commands inside an agent (agent CLI mode) ignore `SCION_DEBUG` and print no deprecation warning for it. They still honour `SCION_LOG_LEVEL` and `--debug`. `sciontool` in the agent still treats `SCION_DEBUG` as the deprecated alias.

To debug an agent, set `SCION_LOG_LEVEL` for it explicitly. The value uses the same syntax as above, and `scion` commands and `sciontool` inside the agent apply it.

- **One agent, at start**: pass `--agent-log-level` to `scion start` or `scion resume`. It sets `SCION_LOG_LEVEL` in that agent's environment. An invalid value is rejected before the agent starts.

  ```bash
  scion start my-agent --agent-log-level debug
  scion start my-agent --agent-log-level info,hubsync=debug
  ```

  The value is saved in the agent's applied configuration and kept on later restarts and resumes. To remove or change it, delete and re-create the agent. When the Hub reuses an agent that already exists (for example, resuming a suspended agent), it keeps the stored configuration and does not apply `--agent-log-level`; `scion resume` prints a warning in that case.

- **In agent configuration**: add `SCION_LOG_LEVEL` to the `env` of an inline `--config` file. If you also pass `--agent-log-level`, the flag wins.

You cannot set `SCION_LOG_LEVEL` for many agents at once through the Hub. Names beginning with `SCION_` are [reserved](/scion/hosted/user/secrets/#reserved-names), so `scion hub env set` refuses `SCION_LOG_LEVEL` at every scope, and a template cannot set `SCION_*` keys either. Set it on each agent you want to debug.

## Telemetry Collection

The telemetry pipeline in sciontool collects and forwards OpenTelemetry (OTLP) data from agents. See the [Metrics & OpenTelemetry guide](/scion/hosted/single-node/metrics/) for deep configuration details.

### Telemetry Export Resilience

Trace and log batches make at most four pipeline export attempts, including the first, with exponential backoff while the caller deadline permits. Metrics make one pipeline export call per eligible flush. Calls for the same metric series are spaced at least 15 seconds after the preceding call completes. An unresolved metric snapshot stops after 20 pipeline calls or five minutes from its oldest admission, whichever comes first. An underlying SDK may make additional network calls within one pipeline call; the caller context bounds cooperative work.

An OTLP intake success means the agent's local collector accepted the records. It does not confirm remote delivery. The collector retains at most 16 MiB of encoded payload, 4096 records or metric points, and 512 nonempty request entries across all signals, including pending, in-flight, and retry work. On capacity exhaustion it rejects the new request with HTTP 429 or gRPC `ResourceExhausted` and retry advice; it does not evict healthy admitted work. A permanent oversize request receives HTTP 413 or gRPC `ResourceExhausted` without retry advice. The collector has no disk-backed queue, so a process crash can lose admitted data.

Local delivery diagnostics use span, log-record, or admitted metric-point units. `Delivered` means a whole exporter batch returned success. `Unconfirmed` means admitted data reached a terminal permanent, partial, attempt-limit, age-limit, or shutdown outcome without full delivery confirmation; it is not proof that the backend lost those records. `Dropped` covers proven local discard. `BackendRejected` records the known rejected subset in an OTLP partial-success response. At a quiet point, `Accepted = Delivered + Dropped + Unconfirmed + retained`. `Attempts` counts exporter calls, and `Failed` counts failed batch outcomes. `SDKErrors` separately counts asynchronous Cloud Logging callbacks; one failed batch can produce both a `Failed` outcome and an `SDKErrors` callback without representing two failed batches. A later cumulative metric value may include an earlier unconfirmed baseline, but it cannot retroactively confirm that earlier admission.

The collector writes bounded delivery snapshots to local stderr and `agent.log` at startup, on the first export failure, at most once per minute during continued operation, and on shutdown. These remain visible while the telemetry destination is unavailable and are not sent through that destination. A final `degraded` snapshot with `Unconfirmed` records signals uncertain delivery after a failed drain.

The server admits at most 16 active HTTP and gRPC processing requests together. A gRPC client can queue a 17th call locally on the same connection before the server receives it; use a caller deadline to bound that wait. The server's 15-second intake deadline starts only after it receives a stream. These are local collector limits, not end-to-end delivery or process-memory guarantees.

### Hub Endpoint for Usage Analytics

Configure agents with an `https` hub endpoint. `sciontool` reads the hub's identity from that endpoint to attribute usage analytics, and it holds provisional usage records until the hub's identity is confirmed.

#### Moving an Agent Home Between Hubs

Each agent home keeps its usage outbox under `.scion/analytics-outbox/` (Cloud Logging) and `.scion/analytics-outbox-hub/` (Hub usage ledger), pinned to the hub the agent first reported to (the `hub_id` file).

- **Re-linking to the same hub:** No relocation occurs. The outbox keeps its existing `hub_id`, `producer_epoch`, and sequence counter, and reporting continues uninterrupted.
- **Moving to a different hub:** If `/healthz` reports a hub ID that differs from the pinned `hub_id`, and a second reading at least five minutes later agrees, `sciontool` performs a crash-safe relocation under the outbox lock:
  1. Pending pre-move files (`staging.jsonl`, `finalizing-*`, `ready-*`, and `cursor`) are atomically parked under `relocated/<old_hub_id>/`. Pre-move usage is **never** sent to the new hub.
  2. A new reporting period begins immediately: `hub_id` is re-pinned to the new hub, a fresh `producer_epoch` is minted, `seq` resets to `0`, and new usage flows to the new hub without manual intervention.
  3. The persisted counter `relocated_undelivered` (along with `relocated_hub_count`, the number of distinct prior hubs with parked events) tracks all currently parked events and surfaces in `telemetry.health` and Hub usage heartbeats (`meter_health`). Parked bytes under `relocated/` are tracked separately from active outbox backlog and are not bounded by the active outbox's `retained_bytes` cap.
- **Relinking back to an original hub:** When the home is later linked back to a hub whose ID matches a parked `relocated/<old_hub_id>/` directory, the drainer finalizes and delivers those parked events to that hub with their original `producer_epoch`, `producer_seq`, `hub_id`, and `run_id` (the Hub deduplicates by `event_id`), removes the parked directory, and decrements `relocated_undelivered`. Moving A -> B -> A parks any pending B-period events under `relocated/B/` the same way.
- **Raw trajectory capture across a move:** Unlike usage events, unshipped raw trajectory bytes continue shipping to the **current** hub from each artifact's committed offset (no rebaseline to EOF and no silent drop when `run_id` changes across the move). The shipper preserves `origin_hub_id` (the hub where `state.json` was first created) and sends it on every segment prepare request; the current hub stores the object under its own storage prefix and stamps `origin_hub_id` into the segment row and manifest.

#### Recovering from a legacy `relocated` marker

Homes marked by an older `sciontool` build may still have a regular file named `relocated` inside `.scion/analytics-outbox/` that refuses appends. When a newer `sciontool` confirms that the home is now linked to a **different** hub than the pinned `hub_id`, it automatically parks pending files, clears the legacy marker, and starts a new reporting period as described above. When the confirmed hub is the **same** as the pinned `hub_id` (for example, after a mistaken reading on the same hub), the legacy marker stays in place and appends remain refused until cleared manually:

1. Confirm that the agent's current hub registration is the hub named in the home's `.scion/analytics-outbox/hub_id`.
2. Stop the agent through the hub and confirm no container or pod still has its home mounted.
3. Under the outbox lock (`flock .scion/analytics-outbox/lock bash`), append an audit line to `relocation_history.jsonl`, remove the legacy `relocated` file (never remove a `relocated/` directory holding parked events), and flush the directory (`sync .`).

### What's Collected

| Data Type | Source | Description |
|-----------|--------|-------------|
| Traces | Agent OTLP | Span data for tool calls, API requests |
| Metrics | sciontool | Counters and histograms for tokens, tools, and latency |
| Correlated Logs | sciontool | Log records linked to traces for every hook event |
| Native Logs | Claude Code OTLP | Structured log records (bodies redacted); event names normalized to `agent.*` namespace |
| Hook Events | Harness hooks | Tool calls, prompts, model invocations converted to spans |
| Session Metrics | Gemini session files | Token counts, turn counts, tool statistics |

### Privacy Controls

By default, user prompts (`agent.user.prompt`) are excluded from telemetry to protect privacy. Additionally, sensitive attributes are automatically redacted or hashed.

- **Redacted**: `prompt`, `user.email`, `tool_output`, `tool_input`
- **Hashed**: `session_id`
- **Claude log bodies**: Unconditionally redacted (`[REDACTED]`) regardless of filter configuration. Claude Code emits free-form text in its OTLP log bodies; the receiver enforces redaction even if a custom policy omits `log.body` from its redaction list.

## HTTP Request Logs

HTTP requests to Hub, Broker, and Web servers are logged as a dedicated structured stream, separate from application logs. Request logs use the `google.logging.type.HttpRequest` format and include project/agent IDs, a generated request ID, and trace context from incoming headers.

### Enabling Request Log Output

| Method | Configuration |
|--------|--------------|
| **File** | Set `SCION_SERVER_REQUEST_LOG_PATH=/path/to/requests.log` |
| **Cloud Logging** | Automatic when `SCION_CLOUD_LOGGING=true` — uses log name `scion_request_log` |
| **Stdout** | Default when running in background mode (suppressed in `--foreground` mode) |

### Trace Context Propagation

The middleware generates a UUID `request_id` for every request and captures trace headers (`X-Cloud-Trace-Context`, `traceparent`, `X-Trace-ID`). These IDs are automatically attached to all application logs emitted during the request via `logging.Logger(ctx)`, enabling end-to-end correlation between the request log entry and any downstream application log entries.

### Cloud Logging Queries

Request logs appear under a separate log name from application logs:

```
-- All HTTP request logs
logName="projects/YOUR_PROJECT/logs/scion_request_log"

-- Slow requests (latency > 1s)
logName="projects/YOUR_PROJECT/logs/scion_request_log"
httpRequest.latency > "1s"

-- Failed requests for a specific project
logName="projects/YOUR_PROJECT/logs/scion_request_log"
httpRequest.status >= 400
labels.project_id = "my-project"

-- Correlate a request with its application logs
logName="projects/YOUR_PROJECT/logs/scion-server" OR logName="projects/YOUR_PROJECT/logs/scion_request_log"
jsonPayload.request_id = "YOUR_REQUEST_ID"
```

See the [Local Development Logging guide](/scion/contributing/logging/#http-request-logging) for the full field reference and file output format.

## Artifact Decision Log

The Hub writes one structured entry per artifact decision (publish, versions, grants, share links, moves, expiry, deletion, owner liveness marks and authorization refusals) to a dedicated log, `scion-artifacts`. With `SCION_CLOUD_LOGGING=true` it is a separate Cloud Logging log. Otherwise it goes to stdout. Entries carry the artifact id (from the parsed route, never the raw path), the outcome, a fixed reason code for refusals and failures, and, for decisions made on a request, the route template and the `request_id` of the matching request log line:

```
-- Every decision about one artifact
logName="projects/YOUR_PROJECT/logs/scion-artifacts"
labels.artifact_id = "ARTIFACT_ID"

-- Refusals and the request they answered
logName="projects/YOUR_PROJECT/logs/scion-artifacts" AND labels.outcome = "refused"
```

Reads answered with `404` are logged at `DEBUG` only. Share-link tokens, titles, notes, file contents and credentials are never logged. See [Artifacts: Decision log](/scion/reference/artifacts/#decision-log) for the actions, fields and reason codes.

## Querying Logs by Subsystem

Hub and Broker logs include a `subsystem` attribute that identifies the internal subsystem that produced each log entry. This is separate from the top-level `component` field (which reflects the server mode: `scion-hub`, `scion-broker`, or `scion-server`) and provides finer-grained filtering.

### Available Subsystems

| Subsystem | Description |
|-----------|-------------|
| `hub.agent-lifecycle` | Agent create, start, stop, delete, and state transitions |
| `hub.auth` | Authentication and authorization decisions |
| `hub.control-channel` | WebSocket lifecycle for broker connections |
| `hub.messages` | Message routing from `scion message` to brokers |
| `hub.notifications` | Event-driven notification dispatch and subscription matching |
| `hub.scheduler` | Background recurring and one-shot scheduled tasks |
| `hub.env-secrets` | Environment variable and secret management |
| `hub.templates` | Template CRUD, hydration, and bootstrap |
| `hub.workspace` | Git worktree sync operations |
| `hub.dispatcher` | HTTP agent dispatch to brokers |
| `hub.web` | Web server requests and sessions. At `debug`, every web request is logged; requests that return an error status or are aborted are logged at info and more verbose levels. |
| `broker.agent-lifecycle` | Container provisioning, environment resolution, template hydration |
| `broker.control-channel` | Broker-side WebSocket connection to the hub |
| `broker.messages` | Message injection into agent tmux sessions |
| `broker.heartbeat` | Periodic broker status reports to hub |
| `broker.env-secrets` | Broker-side environment gathering and finalization |

With the complete roll-out of Tier 3 subsystem logging, dotted logging tags now systematically cover all CRUD handlers across these subsystems, providing comprehensive filtering and tracing for all resource-management actions.

In combo server mode (`scion-server`), both `hub.*` and `broker.*` subsystem logs appear in the same stream. The dotted prefix distinguishes them without requiring separate processes.

### Cloud Logging Query Examples

All examples assume your logs are in the `scion-server` log name. Adjust the `logName` filter to match your configuration.

#### Filter by Server Component

```
-- All hub logs (hub-only or combo mode)
logName="projects/YOUR_PROJECT/logs/scion-server"
labels.component="scion-hub"

-- All logs from combo server mode
logName="projects/YOUR_PROJECT/logs/scion-server"
labels.component="scion-server"
```

#### Filter by Subsystem

```
-- All hub subsystem logs
logName="projects/YOUR_PROJECT/logs/scion-server"
jsonPayload.subsystem =~ "^hub\."

-- All broker subsystem logs
logName="projects/YOUR_PROJECT/logs/scion-server"
jsonPayload.subsystem =~ "^broker\."

-- A specific subsystem
logName="projects/YOUR_PROJECT/logs/scion-server"
jsonPayload.subsystem = "hub.notifications"
```

#### Agent Lifecycle Debugging

```
-- All agent lifecycle events across hub and broker
logName="projects/YOUR_PROJECT/logs/scion-server"
jsonPayload.subsystem =~ "\.agent-lifecycle$"

-- Agent lifecycle for a specific agent
logName="projects/YOUR_PROJECT/logs/scion-server"
jsonPayload.subsystem =~ "\.agent-lifecycle$"
jsonPayload.agent_id = "my-agent-id"

-- Only errors in agent lifecycle
logName="projects/YOUR_PROJECT/logs/scion-server"
jsonPayload.subsystem =~ "\.agent-lifecycle$"
severity >= ERROR
```

#### Message Tracing

```
-- All message-related logs (hub routing + broker injection)
logName="projects/YOUR_PROJECT/logs/scion-server"
jsonPayload.subsystem =~ "\.messages$"

-- Messages from a specific sender
logName="projects/YOUR_PROJECT/logs/scion-server"
jsonPayload.subsystem =~ "\.messages$"
jsonPayload.sender = "agent-slug"

-- Messages to a specific recipient in a project
logName="projects/YOUR_PROJECT/logs/scion-server"
jsonPayload.subsystem =~ "\.messages$"
jsonPayload.recipient = "target-agent"
jsonPayload.project_id = "my-project-id"
```

#### Agent Telemetry Logs

Logs that agents export through the `sciontool` telemetry pipeline go to the `scion-agents` log name, not `scion-server`. The exporter turns each OpenTelemetry resource attribute into a log label with the same key. Agent identity is carried only in these resource-attribute labels: there are no top-level `agent_id` or `project_id` labels on agent telemetry log entries. The only extra label is `hub`, which is set from `SCION_HUB_NAME` when present.

The identity labels are stamped by the `sciontool` receiver from the agent's authoritative identity (see [Identity Enforcement](/scion/hosted/single-node/metrics/#identity-enforcement)), so filter on these:

- `labels."scion.project.id"` for the agent's project.
- `labels."scion.agent.id"` for the agent ID.
- `labels."scion.agent.slug"` for the agent slug.

```
-- Agent telemetry logs for a project
logName="projects/YOUR_PROJECT/logs/scion-agents"
labels."scion.project.id" = "my-project-id"

-- Agent telemetry logs for one agent, by slug
logName="projects/YOUR_PROJECT/logs/scion-agents"
labels."scion.agent.slug" = "my-agent-slug"

-- Agent telemetry logs for one agent, by ID
logName="projects/YOUR_PROJECT/logs/scion-agents"
labels."scion.agent.id" = "my-agent-id"
```

#### Auth and Security Auditing

```
-- All authentication and authorization events
logName="projects/YOUR_PROJECT/logs/scion-server"
jsonPayload.subsystem = "hub.auth"

-- Auth failures only
logName="projects/YOUR_PROJECT/logs/scion-server"
jsonPayload.subsystem = "hub.auth"
severity >= WARNING
```

#### Control Channel Monitoring

```
-- All control channel activity (hub + broker sides)
logName="projects/YOUR_PROJECT/logs/scion-server"
jsonPayload.subsystem =~ "\.control-channel$"

-- Control channel errors (connectivity issues)
logName="projects/YOUR_PROJECT/logs/scion-server"
jsonPayload.subsystem =~ "\.control-channel$"
severity >= ERROR
```

#### Operational Noise Reduction

```
-- All hub logs EXCEPT heartbeat noise
logName="projects/YOUR_PROJECT/logs/scion-server"
jsonPayload.subsystem =~ "^hub\."
jsonPayload.subsystem != "broker.heartbeat"

-- Only high-priority subsystems (notifications, auth, agent lifecycle)
logName="projects/YOUR_PROJECT/logs/scion-server"
jsonPayload.subsystem = "hub.notifications" OR
jsonPayload.subsystem = "hub.auth" OR
jsonPayload.subsystem =~ "\.agent-lifecycle$"
```

#### Combining with Time and Severity

```
-- Errors across all subsystems in the last hour
logName="projects/YOUR_PROJECT/logs/scion-server"
jsonPayload.subsystem != ""
severity >= ERROR
timestamp >= "2026-03-03T00:00:00Z"

-- Debug-level broker logs for troubleshooting
logName="projects/YOUR_PROJECT/logs/scion-server"
jsonPayload.subsystem =~ "^broker\."
severity = DEBUG
```

:::tip
Create **saved queries** in the Cloud Logging console for subsystem filters you use frequently. For alerting, use log-based metrics with a filter like `jsonPayload.subsystem = "hub.notifications" AND severity >= ERROR` to trigger alerts on notification dispatch failures.
:::

## Structured Messaging Pipeline

Scion includes a comprehensive structured messaging pipeline that provides reliable delivery of messages to and from agents. This pipeline is fully observable:

- **Hub API Integration**: Messages can be sent and retrieved via the new Hub API, allowing external systems to programmatically interact with agents.
- **Web UI "Messages" Tab**: An interactive interface in the dashboard allows administrators and users to trace message flows in real-time.
- **Multi-Stage Broker Adapter**: Ensures robust delivery of messages to the agent containers, including external notifications. You can monitor message flow health in logs using the `hub.messages` and `broker.messages` subsystems.

## Stalled and Offline Agent Detection

The Hub runs two separate checks on running agents, each every 5 minutes. They set different activity values and have different causes.

- **Offline (no heartbeat)**: An agent whose last heartbeat is more than 2 minutes old is set to the `offline` activity. The process, or its connection to the Hub, is gone. One cause is an agent that cannot refresh its auth token, which stops its heartbeat and other updates. Stop and restart such an agent to give it a new token; an agent that keeps its connection to the Hub refreshes its token on its own. Agents whose activity is `blocked`, `completed` or `limits_exceeded` are not marked offline.
- **Stalled (heartbeat but no activity)**: A `running` agent whose heartbeat is still arriving (within the last 2 minutes) but that has sent no activity events within `server.hub.stalled_threshold` (default `5m`) is set to the `stalled` activity. The process is alive but not making progress. Agents whose activity is `blocked`, `waiting_for_input`, `completed`, `limits_exceeded` or `offline` are excluded. With `server.hub.auto_suspend_stalled` on (default off), the Hub also suspends it; see [Auto-Suspend of Stalled Agents](/scion/local/agent-lifecycle/#auto-suspend-of-stalled-agents).
- **Notifications**: A notification subscription can include the **Stalled** and **Error** triggers. The subscription set up during agent creation with notifications enabled, and a subscription you add from the web UI, include both by default, along with **Completed**, **Waiting on Parent**, **Limits Exceeded**, **Harness Error**, **Quota Exhausted**, **Degenerate Output** and **Halted** (and **Stopped** for agent creation). Routine lifecycle transitions (**Idle**, **Suspended** and **Resumed**) are opt-in via `--triggers` or the web UI. `scion start` sets one up unless you pass `--no-notify`, and so does the web UI's create form when **Notify me on important agent state changes** is checked. A subscription you add with `scion notifications subscribe` starts with only `COMPLETED`, `WAITING_FOR_INPUT` and `LIMITS_EXCEEDED`; pass `--triggers` to include others.
- **Visibility**: The Web UI shows `offline` and `stalled` agents with their own status badges, so they are not lost among active workloads.

## Server Maintenance Logs

Server maintenance operations (like `rebuild-server`, `rebuild-web`, and `pull-images`) emit structured execution logs that are captured in real-time. These logs are accessible via the Web Dashboard's Maintenance Panel, providing immediate visibility into the progress of updates and synchronization tasks. In addition to real-time streaming, historical logs for completed maintenance tasks are archived and associated with their respective run records, allowing administrators to review past operations for duration, completion status, and potential failure points.

## Troubleshooting for Admins

### Logs Not Appearing in GCP

1.  **Verify Provider and Destination**: For Google Cloud, verify `telemetry.cloud.provider: gcp` (`SCION_TELEMETRY_CLOUD_PROVIDER=gcp`) and `gcp_project_id` (`SCION_GCP_PROJECT_ID`) are set so `sciontool` uses the GCP-native SDKs. Sending OTLP directly to `monitoring.googleapis.com:443` fails with `Unimplemented`. If forwarding through a local OpenTelemetry Collector instead, verify `SCION_OTEL_ENDPOINT` points to the collector's reachable gRPC address.
2.  **Check Credentials**: Outside Kubernetes, an agent with no GCP identity configured runs in metadata mode `block`, where ADC gets no token. Such agents need either a service account assigned with `--service-account` (`echo $SCION_METADATA_MODE` inside the agent prints `assign`) or a GCP service account key file. For the key file, verify the `scion-telemetry-gcp-credentials` secret is registered with target `~/.scion/telemetry-gcp-credentials.json`. Inside the agent, check `echo $SCION_OTEL_GCP_CREDENTIALS` — it should point to the file. See [GCP Credentials for Agent Containers](/scion/hosted/single-node/metrics/#4-gcp-credentials-for-agent-containers-non-adc-environments) for setup.
3.  **Check Permissions**: Verify the Workload Identity or Service Account has `roles/logging.logWriter`.
4.  **Inspect Agent Init**: View the agent container logs (stderr) to see if `sciontool` reported a telemetry startup failure:
    ```
    [sciontool] ERROR: Failed to start telemetry: connection refused
    ```
5.  **Network Policy**: If running in Kubernetes, ensure Egress is allowed to GCP APIs.

### Missing Trace Correlation

If you see logs but they aren't linked to traces in the Cloud Trace waterfall:
1.  Ensure the agent is using the `sciontool` gRPC port (4317).
2.  Verify `SCION_OTEL_LOG_ENABLED=true` is set on the system components.

### Common Hub and Broker API Errors

#### 1. `no_runtime_broker` (422 Unprocessable Entity)
* **Symptom:** Dispatched agents or CLI commands like `scion start` fail immediately with a `no_runtime_broker` error code.
* **Observable:** The Hub server logs contain `ErrCodeNoRuntimeBroker` or `no_runtime_broker` error messages.
* **Root Cause:** The Runtime Broker is disconnected, locked up, or saturated (failing to send heartbeats within the expected interval). High load or redundant synchronous workspace sweeps can block heartbeats.
* **Operator Action:** 
  1. Check broker daemon health and restart the broker service if unresponsive.
  2. Wait 30–60 seconds for heartbeats to resume after a restart.
  3. Reduce concurrent agent start operations under high load.

#### 2. Agent Token Verification Failures
* **Symptom:** Agents fail to start or refresh tokens with errors like `failed to verify token: error in cryptographic primitive` or repeat `Token refresh failed … 401` in logs.
* **Observable:** Loop between user `login` and `session_expired` states.
* **Root Cause:** The Hub regenerated its JWT/session signing keys on restart, or there is a multi-replica key mismatch (replicas using different signing keys).
* **Operator Action:** 
  1. Pin the session/JWT signing key securely in the deployment configuration. Ensure `SCION_SERVER_SESSION_SECRET` (or `SharedSigningSecret`) is set consistently across all Hub replicas and survives restarts.
  2. Have users run `scion message <agent> "continue"` to trigger resume, or perform a manual login refresh.

#### 3. Duplicate `sciontool` Processes (Split-Brain Agent)
* **Symptom:** An agent gets stuck in the `starting` phase while its activity says `completed`, or has port conflicts.
* **Observable:** Agent logs show `sciontool init starting as PID <different-pid>` and `Failed to start telemetry: ... address already in use` or similar port conflicts.
* **Root Cause:** A duplicate `sciontool` process was spawned. This typically happens when test runners (like `go test`) or child processes inherit Hub/agent environment variables and invoke a second `sciontool init`.
* **Operator Action:** 
  1. Inspect running processes inside the agent container and terminate the duplicate PID.
  2. Recreate the agent to clean up the telemetry socket and state files.

## Conversation Model Migration: Messaging Divergence Diagnostics Board

During the migration to the new conversation model (Tranche G), Scion Hub runs active dual-routing and dual-read validation. To monitor this process in real-time, administrators can query a read-only diagnostics board endpoint:

`GET /api/v1/admin/messaging/divergence`

### Endpoint Authorization
Access is strictly permission-gated. Callers must possess the `hub.diagnostics.read` permission (which is included in the `hub-admin` curated role set) to query the board.

### Response Schema

The response returns process uptime and real-time divergence counters, along with critical machine-readable caveats explaining the exact context of the values:

```json
{
  "hub_id": "replica-node-1",
  "process_start_time": "2026-08-30T00:00:00Z",
  "process_uptime": "12h30m5s",
  "matches": 14205,
  "mismatches": 12,
  "comparisons": 14217,
  "fallbacks": 5,
  "caveats": {
    "scope": "per_replica_since_boot",
    "scope_detail": "These counters live in process memory and reset when the replica restarts. They reflect only this replica's traffic, identified by hub_id.",
    "not_go_no_go": "This board is NOT the Tranche G go/no-go input. The offline recomputation report is the artifact that answers the go/no-go question.",
    "counter_snapshot": "All counters are read independently via separate atomic loads and may not correspond to a single instant. comparisons is computed as matches + mismatches from those independent reads, so the triple is arithmetically consistent but not a true snapshot. Ratios derived from these values (e.g. mismatch rate, fallback percentage) are approximate."
  }
}
```

### Metrics Definitions

- **matches**: Number of times dual-routing matches (routing-key agreement).
- **mismatches**: Number of times routing-key disagreement is detected.
- **comparisons**: Arithmetic sum of `matches` + `mismatches` (internally consistent but approximate).
- **fallbacks**: Number of read-path fallback attempts to old routing configurations during the switch.

## Hub Authorization & Audit Metrics

When Hub metrics export is enabled, the Hub emits the following authorization audit counter:

- `scion.hub.authz.mutation_audit.dropped` (cumulative `Int64Counter`, unit `{record}`, attribute: `reason` ∈ `{validation, timeout, store_error, shutdown}`): counts best-effort mutation audit records dropped by `recordMutationAudit`, labelled by the bounded drop reason (`validation` for invalid record payloads, `timeout` when the bounded audit write times out, `store_error` on database write errors, and `shutdown` when records are dropped during Hub shutdown).

## Hub Usage OTel Re-Emission

When the `tokenomics.usage_ledger` experiment is enabled and the Hub has at least one constructed metrics export sink (Cloud Monitoring via Hub credentials and/or an operator-configured OTLP gRPC collector via `SCION_OTEL_ENDPOINT` + `SCION_OTEL_HEADERS`), the Hub re-emits canonical usage counters from newly committed `usage_events` rows:

- `gen_ai.api.calls` (cumulative counter, unit `{call}`, labels: `harness`, `model`, `status`, plus attribution labels)
- `scion.usage.tokens` (cumulative counter, unit `{token}`, labels: `harness`, `model`, `token_type` ∈ `{input, output, cache_read, cache_write, reasoning}`, plus attribution labels; `cache_write_1h` is excluded and unknown/NULL fields are not emitted)
- `scion.usage.meter_stale` (observable gauge, unit `{agent}`, label: `project`): count of active running agents whose current run's latest open `meter_health` receipt is older than 3 heartbeat intervals (180s). Every Hub replica computes this gauge from the shared database and reports the same per-project value, so dashboards **must aggregate across `service.instance.id` using `max` (not `sum`)**.
- `scion_hub_budget_state` (observable gauge, unit `{budget}`, labels: `scope_kind`, `limit`, `state`): when both `tokenomics.usage_ledger` and `tokenomics.token_budgets` are enabled, reports the count of open-window `usage_budget_state` rows per `(scope_kind, limit, state)` (`state` ∈ `{ok, warn, exhausted}`). Computed from the shared database with a 30s cache; dashboards **must aggregate across `service.instance.id` using `max` (not `sum`)**.

When `tokenomics.token_budgets` is enabled, each soft (50%, 80%) or hard (100%) threshold crossing also emits a `usage.budget` analytics event to the Hub's configured `scion-analytics` sink (`telemetrycontract.UsageBudgetEvent`), and `suspend_and_pause` exhaustion sweeps record `suspend_reason: "budget_exhausted"` on suspended agents (which never auto-wake on incoming messages and require explicit resume after override, cap raise, or window reset).

## Operational Quotas Rollout and Observability (`tokenomics.operational_quotas`)

[`tokenomics.operational_quotas`](/scion/reference/experiments/) adds nonmonetary weighted operational quotas (`llm_units`, unit `quota_millis`), weekly raw/USD siblings, inherited child billing identity (`quota_agent_origins`), independent overlapping ceilings, and race-safe running-agent interventions (`suspend_and_pause` and `stop_and_pause`). Weighted collection is **forward-only**: missing earlier usage is **never** treated as a measured zero. For day-to-day user and admin workflows, see [Operational Quotas & Budgets](/scion/hosted/user/operational-quotas/).

### Pre-Rollout Deployment Inventory

Before enabling `tokenomics.operational_quotas` on a hosted Hub, complete this deployment inventory:

1. **Hub replica versions (uniform fleet required):** Verify every Hub replica in the pool is running a release that understands the 15 `llm_units` definitions, 8 weekly raw/USD siblings, `quota_interventions`, and `stop_and_pause`. Never enable `tokenomics.operational_quotas` while older Hub replicas remain in the load-balanced pool.
2. **Active raw-token and estimated-USD rules:** Inventory existing `llm_tokens_*` and `llm_cost_usd_*` entitlements and active overrides (`GET /api/v1/admin/limits`, `scion usage budgets`). Enabling `tokenomics.operational_quotas` does **not** convert, rewrite, or alter existing raw-token or estimated-USD definitions or open windows.
3. **Retention configuration:** Confirm database retention preserves every open quota window (including UTC weeks crossing calendar month boundaries); `quota_usage_daily` retains closed rows for at least `max(ledger_retention, 35 days)` and terminal `quota_interventions` rows are swept after 35 days.
4. **Credential run binding:** Confirm agent tokens carry authoritative run binding so child agent creation can record immutable `quota_agent_origins` rows without rejecting stale or mismatched parent runs.
5. **Rollback expectations:** Verify operators understand the safe disablement procedure below and that disabling collection introduces a collection gap (`had_gap: true`) requiring a fresh full observation window upon re-enablement.

### Staged Rollout Runbook

1. **Enable in observation mode first:** Ensure `tokenomics.usage_ledger` and `tokenomics.token_budgets` are enabled, then enable `tokenomics.operational_quotas` (`scion hub experiments enable tokenomics.operational_quotas` or **Admin → Operations Settings → Experiments**). Enabling the experiment **never** stops or suspends existing running work merely because the feature was turned on — all newly seeded definitions default to cap `0` (unlimited).
2. **Configure starter weights and `notify_only` ceilings:** Review or update the Hub-wide weight schedule via `GET` / `PUT /api/v1/admin/quota-weights` (starter schedule: `1.000` input, `5.000` output, `0.050` cache read, `1.250` cache write) and create initial entitlements with `tokenAction: "notify_only"`.
3. **Observe through at least one complete window:** Watch newly configured pools through at least one full window boundary (UTC day, Monday 00:00 UTC week, or calendar month). Until a full boundary completes, pooled rows report `collection_complete: false` (**Collecting usage**). Note that `collection_complete` and `had_gap` are strictly independent of `can_block`: if you attach a blocking cap before a window completes, `can_block` is `true` even while `collection_complete` is `false`. Inspect pacing and per-revision breakdowns with `scion usage budgets --context-project <project>` and `scion usage budgets --explain <limit-name>`.
4. **Measure visibility latency separately from provider lag and intervention grace:**
   - **Healthy-source visibility latency (target p95 ≤ 30s):** Measure from local event availability in `sciontool` (default usage drain interval 10s) through Hub ingest commit to visible state on `GET /api/v1/me/usage/budgets` and `GET /api/v1/agents/{id}/usage/budgets` (`last_receipt_at` vs `as_of`). Track this separately from upstream LLM provider response latency and separately from Track 2 analytics export (a Track 2 outage has no effect on Track 1 quota evaluation).
   - **Action grace and dispatch latency:** Running-agent interventions enforce a mandatory **≥30s notice grace period** (`due_at`) before broker dispatch, plus broker stop/suspend execution time. Measure intervention dispatch latency (`due_at` → confirmed `succeeded` transition) separately from ingest visibility latency.
5. **Graduate to blocking and running-agent actions:** After verifying a complete observation window and healthy visibility latency, move rules from `notify_only` to `pause_new` (default blocking action) first, then opt specific scopes into `suspend_and_pause` (resumable) or `stop_and_pause` (graceful stop, loses in-memory state after grace; see [Agent Lifecycle — Quota Enforcement Actions](/scion/local/agent-lifecycle/#quota-enforcement-actions-and-running-agent-interventions)).

### Safe Disablement and Rollback

To disable operational quotas without touching existing raw-token or estimated-USD controls:

1. Disable `tokenomics.operational_quotas` (`scion hub experiments disable tokenomics.operational_quotas` or **Admin → Operations Settings → Experiments**).
2. **Immediate Hub behavior:**
   - New `quota_interventions` claims stop immediately, and any pending intervention rechecks the experiment gate before dispatch and cancels with `reason: "feature_disabled"` rather than stopping or suspending an agent.
   - `llm_units` definitions, weekly raw/USD siblings, and `/api/v1/admin/quota-weights` are hidden (`404`), and `tokenAction: "stop_and_pause"` is rejected on entitlement writes.
   - All recorded `quota_usage_daily`, `quota_agent_origins`, `quota_weight_revisions`, and `quota_interventions` rows are preserved intact; no automatic data rewrite occurs.
   - Existing daily/monthly raw-token and estimated-USD limits, overrides, and open windows continue enforcing unchanged.
3. **Schema & downgrade note:** Operational quotas ship additive tables and nullable `usage_events` columns (`quota_weight_revision`, `quota_group_ids`) with no destructive column drops or enum rewrites. Keep the experiment off until all replicas are upgraded. Pre-P4 Hub binaries do not recognize the `stop_and_pause` `token_action` value: they treat stored `stop_and_pause` entitlements as non-blocking (fail-open on admission) and default their equal-cap tie-break rank to `pause_new`. Because `stop_and_pause` writes are strictly gated behind the default-off alpha experiment `tokenomics.operational_quotas`, no `DowngradeFloor` bump is required for standard deployments; however, operators who enabled `tokenomics.operational_quotas` **must** convert any `stop_and_pause` entitlements to `suspend_and_pause` or `pause_new` (or disable `tokenomics.operational_quotas`) before downgrading Hub binaries to a pre-P4 release.
4. **Re-enablement after a gap:** Turning `tokenomics.operational_quotas` back on resumes forward-only collection from that point forward. Pools record `had_gap: true` and enter a fresh observation window (**Collecting usage**) until the next complete window boundary.

Each Hub replica carries a distinct `service.instance.id` resource attribute so Cloud Monitoring and OTLP collectors never see duplicate writers on the same time series; dashboards sum `gen_ai.api.calls` and `scion.usage.tokens` across `service.instance.id`. Once suppression is active, `gen_ai.api.calls` and `scion.usage.tokens` series originate from the Hub's `service.instance.id` rather than container resource attributes (operators filtering Cloud Monitoring on container resource labels should filter on `scion_project_id` / `scion_agent_id` instead).

When the Hub has an active metrics sink, the capability probe (`GET /api/v1/agents/{id}/usage/capabilities`) and every ingest/heartbeat response (`POST /api/v1/agents/{id}/usage/events`) advertise `suppress_direct_otel: true` so `sciontool` suppresses duplicate direct container export of those two canonical counters while leaving traces, logs, and non-canonical metrics unchanged. If a Hub replica lacks an active sink (or an older Hub omits the field), `suppress_direct_otel` is `false` and `sciontool` resumes direct export on the next batch or 60s heartbeat.

### `scion.usage.meter_stale` vs Read API `stale_agents`

Operators comparing the `scion.usage.meter_stale` OTel gauge with the `stale_agents` field on the [Token Usage Read APIs](/scion/reference/api/#token-usage-read-apis-tokenomicsusage_ledger) can see different counts because the two signals measure intentionally different scopes:

- **What `scion.usage.meter_stale` measures:** Live running agents whose current run already has an **open `meter_health` row** with `last_receipt_at` older than 180s (3 × 60s heartbeat interval). It queries the database directly per project without consulting `usage.yaml` capabilities, caches results for 30s, and holds a recovered project at `0` for 2 minutes (two 60s export intervals) before pruning it from the gauge snapshot.
- **What Read API `stale_agents` measures:** Non-deleted running agents in the queried scope (`project`, `user`, `me`, `global`, or `agent_id`) that classify as `stale` via **either** trigger: (1) an open `meter_health` row older than 180s, **or** (2) a harness whose `usage.yaml` declares live metering where the run has **no `meter_health` row and no usage events past the 60s startup grace period**. It also respects `usage.yaml` capability (`source: none` harnesses classify as `unmeasured` unless a legacy-only run has a stale open meter) and only evaluates staleness when the requested window includes now (`until >= dbNow - 180s`; historical windows always return `stale_agents: 0`).
- **How to read them together:** `stale_agents` can exceed `scion.usage.meter_stale` when running agents on a live-metered harness never establish their first heartbeat (caught by the 60s startup-grace rule, not by the open-receipt gauge). Conversely, `scion.usage.meter_stale` can briefly lag recovery by up to the 30s cache TTL, can count a stale open meter on a `source: none` harness that the Read API reports as `unmeasured`, and remains non-zero while historical API queries return `stale_agents: 0`. Use `scion.usage.meter_stale` (aggregated across `service.instance.id` with `max`) to alert on active meters that stopped heartbeating, and use Read API `stale_agents` / `measurement_status` to tell whether a specific usage query may be missing live data.

### Operator Notes & Switch-Over Semantics

- **Hub OTLP endpoint scope:** Setting `SCION_OTEL_ENDPOINT` on the Hub exports **all** Hub metric groups (not only usage counters) to that OTLP gRPC collector and enables `suppress_direct_otel: true`. Do not point `SCION_OTEL_ENDPOINT` at a logs-only collector. `SCION_OTEL_PROTOCOL` must be `grpc` (or unset); non-gRPC values are rejected at startup so no broken exporter is constructed and suppression stays off.
- **Uniform fleet configuration:** In multi-replica deployments, all Hub replicas must be uniformly configured with a working metrics sink. During config skew or a rolling upgrade with pre-P2.2 replicas in the pool, any batch stamped `direct_otel_suppressed=true` that lands on a replica without a sink is persisted to the ledger/rollups but not re-emitted (the response then flips the container back to direct export on the next batch/heartbeat).
- **Bounded toggle windows:** Each outbox event records whether direct OTel was suppressed at write time (`direct_otel_suppressed`), so residual WAL replays across restarts or mid-run toggles are neither double-counted nor dropped. At an experiment toggle mid-run (late activation via periodic re-probe or `404` revocation), a bounded window of up to one loopback periodic reader interval (~60s) remains where in-flight metric deltas recorded immediately before the toggle may be stripped on late activation or double-counted on revocation.
- **Reclaiming existing `meter_health` index bloat on PostgreSQL:** Hub startup migrations drop the three retired timestamp indexes on `meter_health` and set `fillfactor = 80` so future per-heartbeat liveness updates use PostgreSQL HOT updates. On PostgreSQL deployments upgraded from earlier releases, run a one-time non-blocking `REINDEX TABLE CONCURRENTLY meter_health;` after upgrading to reclaim historical bloat from the three remaining indexes (`meter_health_pkey`, `meter_health_agent_run_epoch`, `meterhealth_run_id`).

### Cardinality Control (`SCION_HUB_USAGE_OTEL_CARDINALITY` & `SCION_HUB_OTEL_CARDINALITY_LIMIT`)

Because cumulative OTel counters retain every observed attribute set in memory until the Hub process restarts, the Hub sets a MeterProvider-wide per-instrument OTel SDK cardinality limit via `SCION_HUB_OTEL_CARDINALITY_LIMIT` (default `20000`, minimum `2000`, maximum `250000`). Because `go.opentelemetry.io/otel/sdk/metric` applies `WithCardinalityLimit` to **all** instruments on the Hub `MeterProvider` (not only usage counters), values below the SDK default of `2000` are rejected with a warning and fall back to `20000` so other Hub metrics can never be lowered below the SDK default.

At ~200–400 bytes per active cumulative series, `20000` attribute sets on `gen_ai.api.calls` and `scion.usage.tokens` alone uses ~8–16 MiB per replica (~4,000 `(agent, model)` pairs × 5 `token_type`s per replica lifetime), plus memory for any other Hub instruments that grow past the old 2,000 cap. If any instrument reaches the limit, the OTel SDK folds additional attribute sets into `otel.metric.overflow=true` (dropping `scion_project_id` / `scion_agent_id` on usage counters) and the Hub logs a rate-limited warning.

| Variable | Value | Behavior & Sizing |
|---|---|---|
| `SCION_HUB_USAGE_OTEL_CARDINALITY` | `agent` *(default)* | Stamps `scion_project_id`, `scion_agent_id`, `scion_agent_slug`. Preserves parity with per-agent Cloud Monitoring queries and `UniqueAgents`. Each `(agent, model)` creates ~7 cumulative series per replica until restart. Suitable for small-to-medium fleets (up to ~4,000 `(agent, model)` pairs per replica restart under the default 20,000 SDK limit; Cloud Monitoring allows 50k–250k active series per descriptor). |
| `SCION_HUB_USAGE_OTEL_CARDINALITY` | `project` | **Recommended for large fleets.** Stamps `scion_project_id` only, keeping both SDK memory and Cloud Monitoring descriptor cardinality bounded by `(project, model, token_type)` while per-agent views remain available from Hub DB rollups. |
| `SCION_HUB_OTEL_CARDINALITY_LIMIT` | `20000` *(default)* | MeterProvider-wide per-instrument OTel SDK cardinality limit applied to **all** Hub metric instruments (`2000`..`250000`; values below `2000` warn and fall back to `20000`). Raise if an `otel.metric.overflow` warning is logged on an `agent`-mode Hub, or switch to `project` mode. |

## Hub Analytics Export (`tokenomics.analytics_export`)

When the server-only `tokenomics.analytics_export` [experiment](/scion/reference/experiments/) is enabled, a single-leader Hub singleton job exports operational analytics tables to the Hub's configured object storage (`storage.bucket`) for downstream warehouse ingestion (for example BigQuery Data Transfer Service). The Hub writes to object storage only and never holds BigQuery credentials.

### Operational Settings

Analytics export settings are stored in the Hub database under `telemetry.analytics_export` (configured via `PUT /api/v1/admin/server-config`; ignored in `settings.yaml` and environment variables):

| Key | Default | Bounds | Description |
|---|---|---|---|
| `telemetry.analytics_export.tick_interval` | `5m` | `1m`..`24h` | Minimum interval between export ticks per stream at steady state (~12 objects/hour). Bypassed during catch-up when a batch returns full. |
| `telemetry.analytics_export.batch_size` | `5000` | `500`..`50000` | Maximum number of rows written per gzipped NDJSON object; primary throughput knob for high-volume hubs. Smaller batch sizes multiply object counts during catch-up and consume BigQuery DTS's 10,000-file-per-run budget faster. |
| `telemetry.analytics_export.lag_window` | `2m` | `30s`..`1h` | Commit-order safety lag for table-tailed streams (`received_at <= now - lag_window`). Must exceed replica clock skew plus ingest commit latency. |

### Object Layout

Each non-empty batch writes one immutable object using no-overwrite preconditions (`ifGenerationMatch=0` / `DoesNotExist`), `Content-Type: application/x-ndjson`, deterministic gzip compression, and no `Content-Encoding` header (so BigQuery DTS reads raw `.jsonl.gz` directly). Empty ticks write no object.

- **`usage_events`:** `{hub_id}/analytics/v1/usage_events/dt=YYYY-MM-DD/{export_ulid}.jsonl.gz`
- **`lifecycle_events`:** `{hub_id}/analytics/v1/lifecycle_events/dt=YYYY-MM-DD/{export_ulid}.jsonl.gz`

`dt` is the UTC date of the export write (not of the events inside the batch), and `export_ulid` is a 26-character Crockford Base32 ULID minted at write time.
- Each `usage_events` line is a compact `UsageExportRecordV1` JSON object (`schema_version: 1`, all `usage_events` columns except the internal `id`, nullable fields serialized as `null`, timestamps in RFC3339Nano UTC, array columns as `[]`).
- Each `lifecycle_events` line is the serialized `telemetrycontract.LifecycleEvent` JSON payload written verbatim (preserving bytes, field order, and additive transitions such as `activity_changed` without closed-enum filtering).

### `lifecycle_events` Stream Dependencies, No-Sink Mode & Trim Semantics

- **`hub.lifecycle_events` & pinned Hub ID dependencies:** Lifecycle event derivation requires both the `hub.lifecycle_events` experiment and a stable, pinned Hub ID (or the persisted ID file on a single-process SQLite Hub; see [Hub Server](/scion/hosted/single-node/hub-server/)). On any PostgreSQL Hub (single-node or multi-replica) with an unpinned Hub ID, the observer is refused (`disabled_unpinned_hub_id`) and no events are enqueued even in no-sink mode. If `tokenomics.analytics_export` is enabled while `hub.lifecycle_events` is off or the observer is refused, the Hub logs a warning once and records `scion.analytics_export.failures_total{stream="lifecycle_events",stage="dependency_disabled"}` (any previously queued items still drain).
- **Same-transaction dual enqueue & no-sink mode:** When `hub.lifecycle_events`, a pinned Hub ID, and `tokenomics.analytics_export` are all active and a Cloud Logging sink is configured, the lifecycle observer writes both the `agent_lifecycle_outbox` row and a `durable_queue_items` row (`kind = analytics.lifecycle_export`, `dedup_key = event_id`) atomically in the same database transaction. When no Cloud Logging sink is configured, the observer still derives lifecycle events and enqueues them for analytics export while skipping `agent_lifecycle_outbox` writes so undrained outbox rows never accumulate. If `tokenomics.analytics_export` is later turned off while items remain in `durable_queue_items`, no new items are enqueued and remaining items stay queued until export is re-enabled (at which point they export or age-trim at `72h`).
- **Poison isolation & bounded queue trim:** Malformed (non-JSON or envelope-invalid) queue payloads are immediately marked permanently failed so they never block valid events, and are removed during periodic trim passes. Queue growth while object storage is unavailable or failing is bounded by age (`72h`) and row cap (`100,000` rows, largest-project-first eviction), matching other durable queues; every trim drop is logged (without payload/PII) and counted on `scion.analytics_export.dropped_total` by `reason` (`age`, `overflow`, `poison`).

### At-Least-Once Semantics, Throughput & Retention Guard

- **At-least-once delivery:** For `usage_events`, the durable `(received_at, event_id)` export cursor advances only after the object write succeeds. For `lifecycle_events`, leased `durable_queue_items` rows are completed (deleted) only after the object write succeeds and released with exponential backoff on failure. A crash or retry after an object write and before ack can re-export a batch into a new object; downstream consumers must deduplicate both `usage_events` and `lifecycle_events` on `(hub_id, event_id)`.
- **Commit-order safety:** Only `usage_events` rows with `received_at <= now - lag_window` are eligible so concurrent database transactions committing out of `received_at` order cannot be skipped. Keep `lag_window` (minimum `30s`) larger than expected replica clock skew plus DB commit latency.
- **Throughput & catch-up mode:** At steady state (partial or empty batches), each stream writes at most one object per `tick_interval` (~12 objects/hour at the `5m` default). When a batch returns full (`rows == batch_size`), the exporter enters catch-up mode and drains up to 10 consecutive batches per minute without waiting `tick_interval` until a partial or empty batch is observed, then returns to steady-state cadence. Raise `batch_size` (up to `50000`) on high-volume hubs to increase throughput while keeping object counts well below BigQuery DTS's 10,000-file-per-run limit.
- **First enablement & off→on gaps:** When `tokenomics.analytics_export` is enabled for the first time, the `usage_events` cursor starts empty and backfills all retained rows from the oldest retained row forward; `lifecycle_events` captures transitions committed after both `hub.lifecycle_events` and `tokenomics.analytics_export` are enabled. Rows swept by retention or transitions committed while export was off cannot be recovered retroactively.
- **Retention guard:** While `tokenomics.analytics_export` is enabled, the Hub's `usage_events` retention sweeper deletes only rows at or before the committed export cursor (failing closed with `export_cursor_unavailable` if nothing has been exported yet or export is failing). When the experiment is off, retention is unaffected.
- **Rollout order for new columns:** When a Hub release adds fields to the exported `usage_events` record, apply the `scion-analytics` Terraform module (BigQuery raw/curated schema) **before** rolling out the Hubs. The BigQuery transfer uses `ignore_unknown_values`, so fields the table does not yet have are dropped silently until the schema is applied, and those rows are not backfilled.
- **Metrics:** Emits `scion.analytics_export.rows_total`, `scion.analytics_export.objects_total`, `scion.analytics_export.failures_total` (labeled by `stream` and `stage`, including `storage_unavailable`, `config_invalid`, `dependency_disabled`, `poison`, and `trim`), `scion.analytics_export.lag_seconds` (age of the oldest unexported record, updated on both success and failure paths), `scion.analytics_export.queue_depth` (pending items for queue-backed streams), and `scion.analytics_export.dropped_total` (labeled by `stream` and `reason`).

## Cloud Logging `agent.usage` Forwarder (`tokenomics.cloud_logging_usage_forwarder`)

When the server-only `tokenomics.cloud_logging_usage_forwarder` [experiment](/scion/reference/experiments/) is enabled (default off), a single-leader Hub singleton job tails committed `usage_events` rows in `(received_at, event_id)` order and forwards each row as a structured `agent.usage` entry to the Hub's shared Cloud Logging `scion-analytics` log.

- **Prerequisites:** Requires Hub Cloud Logging to be enabled at startup (`SCION_CLOUD_LOGGING=true` / `telemetry.cloud.cloud_logging: true`, with `roles/logging.logWriter`). If the experiment is enabled without a configured Cloud Logging client, the forwarder logs a warning once, records `scion.cloud_logging_usage_forwarder.failures_total{class="config",reason="sink_unavailable"}`, updates `lag_seconds`, and **never** fails or slows usage ingest.
- **What it emits:** Validated `telemetrycontract.UsageEvent` JSON payloads (`event_type: "agent.usage"`, entry label `event_type=agent.usage`, severity `INFO`) carrying `hub_id` and `event_id` for downstream deduplication. Payloads omit `billing_user_id` and raw `session_id`, and respect Cloud Logging's 250 KiB entry size cap (oversized or permanently rejected entries are logged, counted as trimmed, and skipped so a single poison event cannot wedge the forwarder).
- **Provenance fields:** `input_derivation`, `identity_ambiguous`, `source_occurrence`, `source_event_id` and `source_schema_version` are forwarded exactly as recorded when the row was ingested. Rows with stored provenance written before `source_schema_version` was persisted fall back to `"1"`. Rows ingested before provenance columns existed have no recorded provenance; they are forwarded with `source_schema_version: "hub-synthesized-1"` and conservative synthesized values (`identity_ambiguous: true` unless `source_identity` is `request_id`, `source_occurrence: 1`, `input_derivation: "reported"` when `input` is present). Consumers that need exact provenance can filter out `"hub-synthesized-1"`.
- **Fields not stored on `usage_events`:** `source_time`, `interval_start`/`interval_end`, `temporality`, `reasoning_overlaps_output`, `direct_otel_suppressed` and the original envelope producer are not kept in the ledger, so forwarded events omit them (the producer namespace is the `hub_id`). Metric-interval rows therefore lose their interval. The payload validates against the `agent.usage` contract but is not a byte-for-byte copy of the wire event.
- **First enable is forward-only:** With no cursor yet, the first tick starts the cursor at now minus the lag window and forwards only rows received after that point. Rows already in the ledger are not replayed (and are then eligible for retention as far as this forwarder is concerned). Re-enabling later resumes from the stored cursor, subject to the backlog bound below.
- **Throughput and scheduler impact:** The forwarder runs on the Hub's shared recurring-job scheduler, where every job occupies one of a few hub-wide concurrency slots, so each 1-minute tick is capped at **8 seconds** of wall time (including with a large backlog) and then releases its slot. Within a tick, up to 32 writes are in flight at once through the Cloud Logging sink (one synchronous write per entry, so per-entry errors are still classified), in batches of 200 rows, at most 50 batches. The cursor commits only up to the contiguous prefix of rows that were written or permanently skipped, so out-of-order completion or a failure mid-batch causes duplicates, never gaps. Throughput is therefore about `min(10,000, 32 × 8 s ÷ write latency)` rows per minute at the ideal; measured with a fake sink, 8 writes in flight at 40 ms delivered about 150 rows per second (about 75% of the ideal 200). In practice, expect on the order of 5,000 rows/min at 40 ms, 2,000 at 100 ms and 800 at 250 ms. A sustained ingest rate above the throughput figures grows the backlog until the bound below trims it (visible in `trimmed_total` and `lag_seconds`). Non-blocked transient sink errors are retried per row with bounded exponential backoff (up to 3 retries starting at 100 ms, capped at 1 s) within the 8-second tick budget so isolated hiccups do not abort the tick; `failures_total` counts rows that remain failed (not individual recovered retry attempts). Blocked sink errors (such as permission or authentication failures) and `circuit_open` errors (when the Cloud Logging circuit breaker is open) are not retried within the tick and stop immediately; a row whose transient retries are exhausted also stops the batch and tick so the cursor stops before the failed row (rows already written beyond it are re-sent next tick). During a sustained Cloud Logging outage or heavy brownout, progress per tick can still fall below the figures above and the backlog can grow.
- **At-least-once delivery & bounded backlog:** Forwarding runs asynchronously outside the HTTP ingest path using its own durable `(received_at, event_id)` cursor in `hub_settings` and the 2-minute commit-order lag window. The cursor advances only after successful sink emission, so restarts or transient Cloud Logging outages retry without gaps (duplicates are possible; downstream consumers must deduplicate on `(hub_id, event_id)`). To prevent extended outages from wedging database retention, unforwarded backlogs are bounded at 72 hours / 100,000 rows; excess rows are trimmed by advancing the forwarder cursor with visible warning logs and `trimmed_total` metrics.
- **Retention guard applies only while the forwarder can run:** The guard holds `usage_events` retention only when the experiment is on and a forwarder can actually be built (Cloud Logging sink configured and a valid `hub_id`). If the experiment is on but the sink is missing or `hub_id` is invalid, nothing could ever advance the cursor, so the guard is released: retention proceeds by age, and the Hub logs one warning and records `failures_total{class="config"}` once.
- **Relationship to GCS analytics export & retention:** This forwarder is completely independent of `tokenomics.analytics_export` (GCS export). BigQuery warehouse analytics reads the GCS export (via BigQuery Data Transfer Service), not Cloud Logging. When both experiments are enabled, `usage_events` retention uses the **minimum** of both active cursors (failing closed if either active cursor is unavailable); disabling either removes its guard immediately.
- **Cost note:** Every committed `usage_events` row generates one structured Cloud Logging entry (measured ~950 bytes of JSON payload for a typical row; budget about 1 KiB per row, or roughly 1 GiB per million rows, for the payload alone — Cloud Logging bills the whole `LogEntry`, including the log name, resource, labels and timestamps, so the billed size is somewhat larger). On high-volume hubs this adds direct Cloud Logging ingestion volume (billed per GiB ingested) on top of GCS export; keep `tokenomics.cloud_logging_usage_forwarder` off unless you specifically need log-based alerting, SIEM routing, or streaming Cloud Logging queries over `agent.usage`.
- **Metrics:** Emits `scion.cloud_logging_usage_forwarder.forwarded_total`, `scion.cloud_logging_usage_forwarder.failures_total` (labeled by `class` and `reason`), `scion.cloud_logging_usage_forwarder.trimmed_total` (labeled by `reason`: `age`, `max_rows`, `permanent_failure`, `too_large`), and `scion.cloud_logging_usage_forwarder.lag_seconds` (age of the oldest unforwarded `usage_events` row).

## Related Guides

- [Metrics & OpenTelemetry](/scion/hosted/single-node/metrics/) - Detailed telemetry configuration
- [Hub Monitoring Dashboard](/scion/hosted/single-node/hub-monitoring-dashboard/) - Cloud Monitoring dashboard for Hub metrics
- [Hub Server](/scion/hosted/single-node/hub-server/) - Hub integration for hosted mode
- [Runtime Broker](/scion/hosted/ha/runtime-broker/) - Broker setup and configuration
