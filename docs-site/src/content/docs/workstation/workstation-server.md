---
title: Workstation Server Mode
---

The **Workstation Server Mode** runs a standalone, single-tenant Scion Hub directly on your local machine. It is how Scion runs agents on your own machine: every `scion` command there goes through it, and it adds the web dashboard without deploying a full, multi-user infrastructure.

## What is Workstation Server Mode?

Scion always runs agents through a Hub. In a hosted workflow, a central Hub manages state for an entire team. On your own machine, the workstation server is that Hub: it starts a local instance of the Scion Hub API and Web Dashboard, and registers your machine as the default Runtime Broker.

This enables you to:
1.  Run agents from the CLI (`scion start ...`) in any repository on this machine. A repository links itself to this Hub on its first command, without a prompt.
2.  Manage your agents through a visual interface (the Web Dashboard).
3.  Simulate a hosted environment for testing or custom template development.

With no Hub configured, agent commands fail with a pointer to `scion server start`; when this server is configured but not running, they say `Local scion server is not running. Start it with 'scion server start'.` Nothing starts the server for you.

:::note[Single Hub per host and database]
Workstation (non-hosted) mode supports a single Hub instance per compute node and database. Running multiple non-hosted Hub processes on the same host or against the same database is unsupported because their host-derived Hub instance IDs collide and conflate per-Hub state, logs, and metrics. For multi-instance Hub deployments sharing a database, see [HA hosted](/scion/hosted/ha/overview/) and [Database (`server.database`)](/scion/reference/server-config/#database-serverdatabase).
:::

## Starting the Server

To start the workstation server, use the `server start` command. By default, the server runs as a persistent background **daemon**, freeing up your terminal:

```bash
scion server start
```

This command performs several actions simultaneously:
1.  **Starts the Hub**: Binds a local API and Web server (defaulting to port 8080), and, on the first start, adds itself to your list of hubs as `local` (`Registered hub 'local' (http://127.0.0.1:8080); rename with 'scion hub rename'.`) and makes it the current hub, unless another hub is already current or your global settings name another hub in `hub.endpoint`.
2.  **Starts a Broker**: Binds a local broker interface to execute containers.
3.  **Links Them**: Automatically registers the local broker with the local hub.
4.  **Adds the Hub to your hub list** (a background start with the web server on, the default; `--foreground` does not add it): Registers the local Hub as `local` (or `local-2` and so on if that name is taken) in `~/.scion/context.yaml`, and makes it the current Hub when no Hub is current and your global settings name no other Hub (see [Working with several Hubs](/scion/hosted/user/hosted-user/#working-with-several-hubs)). It no longer writes `hub.endpoint` to your global settings.

**Listen addresses.** `--host` sets the listen address of the Hub API and web server only. The Runtime Broker stays on `127.0.0.1` unless `server.broker.host` is set to another address (`0.0.0.0` counts as unset), so exposing the dashboard on your network does not expose the Runtime Broker. If you set `server.broker.host` to a non-loopback address, the Hub no longer sends requests to the Runtime Broker's plain `http://` endpoint there, and reaches the Runtime Broker only over its control channel; the server logs a warning at startup.

To use the local Hub together with remote ones, see [Working with Several Hubs](/scion/hosted/user/multiple-hubs/).

`scion server start` returns only after the started components answer their `/healthz` endpoints (the web port, which also serves the Hub API, and the broker port when the broker starts), so a command run right after it, such as `scion hub link`, can reach the server. If they do not answer within about 30 seconds, the command exits non-zero and says which component did not answer. The server is left running in that case; check the log and `scion server status`. If the server process exits during startup, the command says so at once. `scion server restart` waits the same way.

When the server is up, `scion server start` asks the Hub whether onboarding is complete. If it is not, it prints and opens the [onboarding wizard](/scion/getting-started/onboarding/) (`/onboarding`); otherwise it opens the Web Dashboard. If the Hub's onboarding status cannot be read, Scion opens the wizard only when no global settings file existed before this start.

**Signing in to the Web Dashboard.** The workstation server signs a browser in only from a sign-in link. `scion server start` opens one in your browser and, when its output is a terminal, also prints it (`Sign in: http://127.0.0.1:8080/auth/dev-signin?code=...`); redirected output and logs get only the `scion server open` hint, so they never hold a link. A link works once and only for about two minutes; it sets a session cookie that lasts 24 hours. A browser without that cookie sees the sign-in page instead of the dashboard. To get a new link at any time (another browser, an expired session, a server started with `--foreground` or by your service manager), run:

```bash
scion server open          # opens a new sign-in link in your browser
scion server open --print  # prints it instead (also when stdout is not a terminal)
```

`scion server open` creates the link with the server's development token, so only someone who can read that token can sign in. Opening a sign-in link (directly or from another page, such as a chat app) shows a confirmation page without consuming the link; the link is used only when you press **Continue to sign in**. Because the session cookie is sent only to requests that start on the dashboard itself (`SameSite=Strict`), a regular dashboard link followed from another site shows the sign-in page while your session stays valid for the dashboard's own tabs.

**No image registry yet.** The Runtime Broker needs `image_registry` to pull agent images. A co-located workstation server (with the Hub or Web Dashboard enabled) still starts the Runtime Broker without one so you can set the registry in the onboarding wizard; saving it in the wizard updates the running Runtime Broker immediately without a restart. You can also set it with `scion config set --global image_registry <registry>` or `SCION_IMAGE_REGISTRY` (file or environment changes take effect on the next start). `SCION_MAINTENANCE_IMAGE_REGISTRY` applies only to maintenance builds and does not count. A broker-only workstation server and a hosted server still refuse to start without an `image_registry`.

**Development token.** The CLI reaches this server with its development token, by design. It sends that token only to a Hub on a loopback address (`localhost`, `127.0.0.1` or `::1`). For any other Hub the token is not sent. When the token was set explicitly with `SCION_DEV_TOKEN` or `SCION_DEV_TOKEN_FILE` and would be the CLI's credential for such a Hub, the CLI prints one note on stderr saying so. The default `~/.scion/dev-token` file, which this server writes, is not sent to such a Hub either, and gives no note.

**Harness logins from your home directory.** Agents run by the co-located Runtime Broker can use the harness login files you already have in your home directory (for example a Claude or Codex login). Only files declared by the harness configs built into Scion are copied, and only when they resolve to a regular file inside your home directory. A Hub secret with the same name or target always wins. Turn it off with `use_host_credentials: false`; see [Host credential files on a workstation](/scion/local/agent-credentials/#host-credential-files-on-a-workstation).

**Ambient GCP credentials (off by default).** A workstation Hub does not probe ambient GCP Application Default Credentials (`gcloud` ADC, `GOOGLE_APPLICATION_CREDENTIALS`, or a GCE metadata server) for agent GCP identity features (token generation, service-account minting, or Policy Troubleshooter `actAs` checks) unless you explicitly opt in with `server.hub.gcp_ambient_identity: true` in `settings.yaml` or `SCION_SERVER_HUB_GCPAMBIENTIDENTITY=true`. See [Running a credential-free local or test Hub](/scion/reference/server-config/#running-a-credential-free-local-or-test-hub).

Because it runs as a background daemon, you can manage its lifecycle using:
- `scion server status`: View running status, PID, and log file location. A degraded server (up, but a non-critical check such as the co-located broker is failing) is shown as running with the failing checks named; an unhealthy one (database or workspace storage failing) is shown as unhealthy. A degraded runtime broker is shown on its own line with its failing checks; the Hub API line reflects only the hub's own checks, and the Web Frontend line reflects the combined status. With `--json`, `hubRunning`/`webRunning`/`brokerRunning` are true when the component is up (healthy or degraded), `hubStatus`/`webStatus`/`brokerStatus` hold the status when it is not healthy (`degraded` or `unhealthy`), and `hubHealthReason`/`webHealthReason`/`brokerHealthReason` name the failing checks (for example `colocated_broker: unhealthy: registration failed`). The `*Status` and `*HealthReason` keys are omitted for a component that is healthy or not detected.
- `scion server restart`: Restart the daemon.
- `scion server stop`: Stop the background process. It waits up to 30 seconds for the process to exit. If it is still running after that, the command fails and keeps the PID file so the process can still be found; `scion server stop --force` then stops it.

### Starting at login

To install, inspect, or remove a user-level background service (`systemd --user` on Linux or a `launchd` LaunchAgent on macOS, written with mode `0600`), use the `scripts/workstation-service/scion-service.sh` management script from the repository:

```bash
# Install, enable at login, and start immediately
./scripts/workstation-service/scion-service.sh install

# Check service file and service manager status
./scripts/workstation-service/scion-service.sh status

# Preview the rendered unit or plist without modifying disk
./scripts/workstation-service/scion-service.sh print

# Stop, disable/unload, and remove the service file
./scripts/workstation-service/scion-service.sh uninstall
```

On Linux machines where the service should stay running after you log out, enable user lingering once with `loginctl enable-linger "$USER"`. See `scripts/workstation-service/README.md` for mode, port, `--env-file`, `--log-dir`, and `--arg` options.

If you prefer to generate and install the service file manually without the script, `scion server install` prints a unit or plist to stdout:

```bash
# Linux (systemd user service)
scion server install > ~/.config/systemd/user/scion-server.service
chmod 600 ~/.config/systemd/user/scion-server.service
systemctl --user daemon-reload
systemctl --user enable --now scion-server.service

# macOS (launchd user agent)
scion server install > ~/Library/LaunchAgents/io.scion.server.plist
chmod 600 ~/Library/LaunchAgents/io.scion.server.plist
launchctl bootstrap "gui/$(id -u)" ~/Library/LaunchAgents/io.scion.server.plist
```

### Foreground

If you prefer to run the server interactively, use the `--foreground` flag:

```bash
scion server start --foreground
```

A foreground server does not open a browser: run `scion server open` in another terminal to sign in to the Web Dashboard.

## HTTP Request Logging

HTTP request logging is **off by default** on a workstation server. Both `scion server start` (which spawns the server process with `--foreground` behind the daemon) and `scion server start --foreground` suppress request logs unless an output target is configured, and log a single notice at startup:

```text
HTTP request logging is off; set SCION_SERVER_REQUEST_LOG_PATH=<path> to write JSON request logs to a file
```

To record HTTP requests to a local file, set `SCION_SERVER_REQUEST_LOG_PATH` before starting the server (this setting is environment-variable only; there is no `settings.yaml` key for it):

```bash
SCION_SERVER_REQUEST_LOG_PATH=~/.scion/requests.log scion server start
```

Scion opens the file in append mode (`0644`) and writes one JSON object per completed HTTP request. The file is not automatically rotated.

### What Each Log Line Contains

Each line is a structured JSON log entry (`time`, `level` — `INFO` for `< 400`, `WARN` for `4xx`, `ERROR` for `5xx` — and `msg` as `""`) with:

- **`request_id`**: Generated UUID for the request. The server also echoes this value in the `X-Request-ID` HTTP response header so browser requests and CLI calls can be correlated with server log lines.
- **`httpRequest`**:
  - `requestMethod`: HTTP method (`GET`, `POST`, `DELETE`, etc.).
  - `requestUrl`: Request path and query string (with sensitive paths and parameters redacted).
  - `requestSize`: `Content-Length` in bytes (`-1` if unknown).
  - `status`: HTTP status code.
  - `responseSize`: Response body bytes written.
  - `userAgent`: Client `User-Agent` header.
  - `remoteIp`: Client address (`host:port`).
  - `referer`: `Referer` header (redacted).
  - `latency`: Request duration in seconds (for example `"0.045s"`).
  - `protocol`: HTTP protocol version (for example `"HTTP/1.1"`).
- **Routing and identity fields**:
  - `component`: Which server component handled the request (`hub`, `broker`, or `web`).
  - `project_id`, `agent_id`, `broker_id`: Resource IDs extracted from the route or set by the handler (empty when not applicable).
  - `auth_type`: Authentication mechanism classified for the request (for example `dev`, `session`, `uat`, `agent`, or `jwt`; empty if unauthenticated).
  - Optional fields emitted only when present: `trace_id` (from `X-Cloud-Trace-Context`, `traceparent`, or `X-Trace-ID`), `client` (sanitized `X-Scion-Client` header, capped at 64 characters), `user_id`, `principal_kind`, `credential` (non-secret token metadata), `session_mode`, and `aborted` (`true` if a handler aborted mid-response).

See [HTTP Request Logging](/scion/contributing/logging/#http-request-logging) for example entries, `jq` queries, and Cloud Logging routing.

### Privacy Notes

- **No request or response bodies**: Only byte counts (`requestSize` and `responseSize`) are recorded.
- **No bearer tokens or cookies**: `Authorization` and `Cookie` headers are not logged. Only authentication metadata (`auth_type`, `user_id`, `principal_kind`, and non-secret token decoration) is written.
- **Redacted URLs and referrers**: Credential-bearing query parameters (`sig` and `code`, including dev sign-in links and OAuth callbacks) are replaced with `REDACTED`. Paths that carry capability tokens (`/api/v1/artifacts/...`, `/api/v1/portview/...`, `/api/v1/attachment-deliveries/...`, or paths that remain percent-encoded after decoding) are replaced with redacted placeholders in both `requestUrl` and `referer`.
- **Other metadata**: Non-credential query parameters, `User-Agent`, `remoteIp`, and redacted `Referer` values are logged as received.

## Network Configuration and Bridges

Because the Workstation Server mode involves both a central Hub (running on your host network) and agents (running in isolated containers), network configuration can occasionally require attention, especially depending on your chosen runtime.

### Automatic Bridge (Podman, Docker)

If you are using **Podman** or **Docker** as your container runtime, Scion automatically creates and configures the necessary network bridge. The agents can communicate with the Hub (for API access, status updates, and SSE events) seamlessly via this internal network. No manual intervention is required.

### Apple container (macOS)

On macOS, Scion prefers Podman, then Docker, and uses the Apple `container` runtime only when neither is installed or when you select it. Apple container needs a `sudo` DNS rule that must be re-created after each reboot (or installed as a LaunchDaemon) before agents can reach the Hub; the onboarding wizard's runtime step shows the command. See [Apple Container DNS](/scion/local/apple-container/).

### Manual Configuration

If you are using other runtimes, you may need to ensure that the containers can route traffic back to the host machine's IP address on the port where the Hub is listening (e.g., `8080`).

To set the address agents use to reach the Hub, set `server.broker.container_hub_endpoint` in `settings.yaml` (for example `http://host.containers.internal:8080`). See [Hub Endpoint Resolution](/scion/reference/server-config/#hub-endpoint-resolution).

## Restricted Docker checks

A project administrator can launch one fixed executable on a workstation's embedded Runtime Broker. This alpha experiment covers launch, identity, stop and deletion. It has no task transport, report channel or interactive access. Existing profiles keep their usual behavior.

### Configure the workstation

Use local Hub storage, local project storage and Docker as the workstation broker's primary runtime. The broker refuses auxiliary and forced runtime placement because deadline recovery requires Docker at startup. Use a project with per-agent workspaces, no shared directories and no pre-start hooks.

Supply a reviewed, shell-free image that runs `/check` directly as UID and GID 1000. Load it into the daemon first. Docker must report no inherited environment, labels, volumes or extra arguments. The executable must stay running through the second inspection. A process that exits first fails admission. The operator is responsible for the image contents, including which tools the executable can use. Scion checks the image ID and launch settings.

Sync a harness-config directory containing exactly one regular file, `config.yaml`, to the project. For example, use `harness: pi`. Links, sidecars and extra files are refused. Record its Hub content hash and the local Docker image ID, each in `sha256:<64 lowercase hex digits>` form.

Reserve a dedicated profile in the operator's global `settings.yaml`. Replace both placeholders. If the Hub manages profiles in its database, its profile settings take precedence. Project settings cannot grant or remove the check designation. Ordinary agents cannot use a dedicated profile, even when the experiment is off.

```yaml
profiles:
  check-only:
    runtime: docker
    default_harness_config: check-probe
    docker_check:
      image_id: "sha256:<image ID>"
      harness_config_hash: "sha256:<content hash>"
```

Enable [`broker.docker_check`](/scion/reference/experiments/#server-experiments-with-notes) on the Hub. Confirm the running Hub supports and enables the experiment **before** sending a check. Older versions can ignore unfamiliar fields.

### Launch and verify a check

Send an authenticated `POST /api/v1/projects/{projectId}/agents` to the workstation Hub. Supply a fresh agent name, the embedded broker ID, the synced harness-config name and the pinned image ID. Set `max_duration` from one second to one hour. Operator limits can shorten it. A check is refused if they leave less than one second. Allow enough time for container creation and inspection.

Omit `template` or send `default` as a placeholder. Checks skip template resolution, project defaults and Hub startup hooks. A project with an active pre-start hook cannot launch checks. Checks accept no custom prompts, models, plugins, skills, credentials or telemetry settings. The container user is fixed at `1000:1000`.

```json
{
  "name": "offline-check",
  "runtimeBrokerId": "<embedded broker ID>",
  "profile": "check-only",
  "template": "default",
  "harnessConfig": "check-probe",
  "agentRole": "readonly",
  "dockerCheck": true,
  "config": { "image": "sha256:<image ID>", "max_duration": "2m" }
}
```

The broker verifies the synced harness-config against the operator's hash before it reserves the launch. It checks the resolved files again before starting the agent. It inspects the stopped container before starting it and checks the running container again. The check receives no host mounts, agent home, Hub credential or network access. The root filesystem is read-only. Private `/tmp` has a 32 MiB limit and disallows execution. Limits are half a CPU, 512 MiB of memory with no extra swap and 48 processes.

Use `GET /api/v1/agents/{agentId}` with project administrator access. Compare `effectiveConfig.dockerCheck` fields `runId`, `containerId`, `imageId`, `harnessConfigHash` and `runDeadline` with the expected attempt. A missing or mismatched identity leaves the launch unconfirmed. This record describes the inspected launch. It cannot prove current liveness, delivery or completion. The logs endpoint returns HTTP 501 with `runtime_logs_unsupported`.

Each check is single-use. The Hub refuses start, restart, suspend, restore and reincarnation. It refuses edits, credential resets, scope reissues, delegated access, port forwarding, messages, terminal access and exec. It rejects all agent status reports for checks, including heartbeats and SSH host keys. A create request that collides with a check name returns HTTP 409. A stopped run loses its identity.

Stop the run with `POST /api/v1/agents/{agentId}/stop` or delete it with `DELETE /api/v1/agents/{agentId}`. Deletion only removes the runtime entry. Checks own no workspace, branch or home to harvest or delete. The broker schedules a stop at the deadline and recovers deadlines from Docker labels on startup. A broker outage can delay the stop. Create a fresh check for another attempt.

## Running Many Agents on Linux

With Docker or Podman, every agent runs as your user, so all agents share your user's inotify limits. The kernel default (`fs.inotify.max_user_instances=128`) can run out at around 150 agents. A workstation server does not warn at startup; run `scion doctor` to see the limits and their current use, and see [Scaling a Broker Host: inotify Limits](/scion/hosted/ha/runtime-broker/#scaling-a-broker-host-inotify-limits) for how to raise them.

## Next Steps

While the Workstation Server is a powerful local tool, the concepts it uses—such as API tokens, Hub connections, and the Web Dashboard—are identical to those used in a full team deployment.

To learn more about how to navigate the UI, manage secrets via the Hub, or dispatch remote agents, refer to the [Hub User Guide](/scion/hosted/user/hosted-user/).
