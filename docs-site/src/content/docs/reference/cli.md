---
title: Scion CLI Reference
---

The Scion CLI is the primary interface for managing agents, projects, and server components.

## Global Flags

These flags are available on all commands:

- `-g, --project <string>`: Project identifier: path, slug (with Hub), or git URL (with Hub). When targeting a Hub project, `--project` takes the project name or ID as shown by `scion whoami`, not the hub subdomain.
- `--global`: Use the global project (equivalent to `--project global`).
- `-p, --profile <name>`: Configuration profile to use.
- `--format <string>`: Output format (`json` or `plain`).
- `--hub <url|name>`: Hub API endpoint URL, or the nickname of a Hub in the hub list (`scion hub list`). Overrides `SCION_HUB_ENDPOINT` and `SCION_HUB_URL`. An unknown nickname is an error that lists the registered names. Under `scion server` and `scion runtime-broker` a nickname is resolved too, but nothing else comes from the hub list there (no current Hub and no current project). Inside agents nicknames are not resolved, so a URL is needed there. See [Working with Several Hubs](/scion/hosted/user/multiple-hubs/).
- `--hub-profile <name>`: Use a target-hub profile (overrides `SCION_HUB_PROFILE`). See `scion hub profile` and [Test identities on another test hub](/scion/hosted/user/test-identity-target-hubs/).
- `-y, --yes`: Answer Yes to every confirmation prompt, including destructive ones whose interactive default is No. Required to confirm when stdin is not a terminal. Sending local environment values on `scion start` or `scion resume` without a terminal also needs `--send-env` (see [Environment values from the local environment](#environment-values-from-the-local-environment)).
- `--non-interactive`: Full non-interactive mode (implies `--yes`, so it also answers Yes to every confirmation; errors on ambiguous prompts).
- `--debug`: Enable verbose debug output for this command. Agents it starts are not affected; use `--agent-log-level` on `scion start` or `scion resume` to debug an agent.
- `--tz <IANA zone>`: Show times in this time zone, for example `America/New_York`. Defaults to the local zone (which honors `TZ`). `Local` and invalid names are rejected.
- `--utc`: Show times in UTC. Takes precedence over `--tz`.

Every command that manages agents goes through a hub. Flags and commands that ran agents without one were removed; the [migration page](/scion/reference/local-mode-removal/) lists them with their replacements. The removed `--no-hub` flag stays hidden for one release and fails with `--no-hub was removed together with local-only mode; scion always uses a hub. See https://googlecloudplatform.github.io/scion/reference/local-mode-removal/`. With no hub configured, commands that need one fail with `No hub selected. Add one with 'scion hub add <name> <url>', start a local hub with 'scion server start', or pick one with 'scion use --hub <name>'.`

**Without a terminal.** When stdin is not a terminal, the CLI never reads prompt answers from it: a yes/no confirmation without `--yes` answers No, and a choice with no safe default fails with an error naming the flag to use. Prompts and auto-confirm notes go to stderr, so `--format json` output on stdout stays parseable. ANSI colour is used only on a terminal and never when `NO_COLOR` is set. To drive the CLI from a coding agent, see [Using the scion CLI from a coding agent](/scion/hosted/user/coding-agent-cli/).

**Behaviour change:** confirmations run without a terminal used to take their default, often Yes. They now answer No. Scripts that relied on this, for example auto-linking a project from cron or CI, must pass `--yes`.

Human-readable times use a 24-hour clock and always include a zone. `--tz` and `--utc` only change human-readable output: JSON output (`--format json`) keeps the API's UTC values.

**Debug output.** `SCION_LOG_LEVEL` controls the CLI's `[DEBUG]` and tagged lines such as `[hubsync]`; see [Controlling the Log Level](/scion/hosted/single-node/observability/#controlling-the-log-level). Inside an agent container (agent CLI mode), the CLI ignores the deprecated `SCION_DEBUG`, which older brokers set in every agent, so use `SCION_LOG_LEVEL=debug` or `--debug` there. Best-effort Hub sync steps that fail without stopping the command are reported as `Warning:` lines on stderr whatever the log level.

**CLI modes.** The CLI runs in `human` mode, with every command available, unless `SCION_CLI_MODE` (or the `cli.mode` setting) selects `agent` mode. Agent containers set `SCION_CLI_MODE=agent`, which limits the CLI to the commands an agent may use. An earlier `assistant` mode has been removed: if `SCION_CLI_MODE` or `cli.mode` is still set to `assistant`, the CLI prints one warning to stderr and runs in `human` mode.

**Project resolution order.** The CLI picks the project in this order:

1. The `-g` / `--project` or `--global` flag.
2. Inside a Hub-connected agent container only: the agent's own project (`SCION_PROJECT_ID`).
3. The project `.scion` directory found from the current directory.
4. The project last selected with [`scion use`](#scion-project) on the effective Hub (the `--hub` flag, `SCION_HUB_ENDPOINT`/`SCION_HUB_URL`, or the current Hub), for commands that need a project, for `scion tunnel`, `ssh`, `ssh-config` and `vscode`, and for `scion hub env` and `scion hub secret` when given a bare `--project`. Not used by `scion config` or inside agent containers.
5. The global project (`~/.scion`).

**Hub resolution order.** The `--hub` flag, then `SCION_HUB_ENDPOINT`, then `SCION_HUB_URL`.
Inside a scion project directory: the project's link entry (from `scion hub link`, or when a
command registers the project on the current Hub). Then the current Hub selected with `scion use`.
While either environment variable is set, link entries and the current Hub are not used. The CLI
does not read `hub.endpoint` from settings files; a project linked before link entries existed is
recorded as a link entry the first time the CLI resolves it (see
[Linked directories](/scion/hosted/user/multiple-hubs/#linked-directories)). Inside a scion
project directory, commands keep targeting that project whatever `scion use` selected. The hub list and
current context live in the per-user file `~/.scion/context.yaml` (mode `0600`); agent
containers never read it. See
[Which hub and project a command targets](/scion/hosted/user/multiple-hubs/#which-hub-and-project-a-command-targets).

A context is Hub-connected when `SCION_HUB_ENDPOINT`, `SCION_HUB_URL` or `SCION_PROJECT_ID` is set
in the environment, as in an agent container. A hub endpoint in a workstation's settings does not
make it a Hub-connected context: there, `--global` uses the local global directory.

An explicit flag wins over `SCION_PROJECT_ID`. This applies to commands that go through the Hub
pre-flight check, and to the `conversation`, `notifications` and `messages` commands.
`SCION_PROJECT` does not select a project; it is used only to detect a send within the same
project.

In a Hub-connected context, `--global` (or `-g global`) targets the Hub's Global project (slug
`global`) when the local global directory is not linked to a Hub project. If the Hub has no Global
project, or you do not have access to it, the command fails with an error that names
`--project <slug|id>` as the alternative.

A `--project` value that is a Hub project slug, name, ID or git URL selects that existing Hub
project; nothing is created or registered for it, and an unknown slug or name fails with
`project '<value>' not found on hub`. A directory of the same name in the current directory takes
precedence over a slug. Outside agent containers, a `--project` path that does not exist is refused
instead of being created. With `--global`, these commands do not link the global project to the Hub
or register this machine's Runtime Broker: `harness-config install`, `sync`, `push`, `update`,
`delete`, `pull`, `show` and `list`, `templates sync` and `push`, and the Hub sync after
`scion build`.

**Commands that need no project.** Commands that act on the Hub connection, a login, this machine's
Runtime Broker, or the server run outside a project without `--global` or `--project`:
`scion use`, `scion login`, `scion hub status`, `scion hub add`, `scion hub list`, `scion hub rename`,
`scion hub remove`, the `scion hub auth` commands,
`scion runtime-broker register`, `deregister`, `start`, `stop`, `restart`, `status`, `hubs`,
`join`, `prewarm` and `convert`, and the `server`, `admin` and `project` commands. Outside a project, the `scion hub`
connection commands read and write the global settings, as with `--global`. The hub list
commands (`add`, `list`, `rename`, `remove`) act on `~/.scion/context.yaml`.
`scion runtime-broker provide` and `withdraw` act on a project and still need one.

:::note[Agents creating agents in other projects]
Inside an agent container, `-g` / `--project` changes which project the CLI addresses, but the Hub
refuses an agent-created agent outside the calling agent's own project. This is intended: an
agent can only start agents in its own project.
:::

The legacy hidden `--grove` flag has been removed from every command; passing it fails with
`unknown flag: --grove`. Use `--project`.

:::caution[`--gcp-project` on GCP commands]
On `scion project service-accounts add` and `scion hub secret migrate`, the GCP project ID is passed
with `--gcp-project`. On those commands `--project` is the global Scion project selector, and using
it for the GCP project ID fails with a hint pointing to `--gcp-project`.
:::

:::tip[Decluttered CLI Help]
To keep subcommand help output clean and readable, global flags are hidden from default subcommand help outputs. You can view the full list of global flags anytime by running:

```bash
scion help global-flags
```
:::

## Agent Lifecycle

### `scion start` (or `run`)

Starts a new agent, starts an agent previously provisioned with `scion create`,
or follows a launch already in flight.

`scion start` does **not** implicitly resume or restart an existing agent in a
`suspended`, `stopped`, or `halted` phase (including an `error` agent whose
remembered resume phase is one of those, or an agent with an active
idle-suspend claim). Instead, the Hub refuses the request with
`409 agent_exists_resumable`, naming the existing phase and hinting to run
[`scion resume <agent-name>`](#scion-resume), delete the agent, or use another
name. Starting an **error**-phase agent without a resumable phase still fails
with a `409 conflict`: use `scion resume --force` or delete it first.

Agents in the `created` or `provisioning` phase (the documented
`scion create` followed by `scion start` flow) or with a launch already in
flight continue to be started or followed. Note that starting an existing
`created` agent hands it the caller's task.

**Usage:** `scion start <agent-name> [task...] [flags]`

- **Arguments:**
    - `<agent-name>`: Unique name for the agent instance.
    - `[task...]`: (Optional) The initial instruction/task for the agent. For longer prompts, markdown files, or piped input, use `--task-file <path|->`. When the target workspace is checkable locally, `scion start` prints a non-blocking warning to stderr if the prompt unambiguously references a file path that does not exist (skipped when targeting a remote workspace or broker whose filesystem differs).
- **Flags:**
    - `-b, --branch <string>`: Target branch for the agent workspace.
    - `-t, --type <string>`: Template to use (default "gemini").
    - `-i, --image <string>`: Override container image. Custom images must include a `sciontool` binary new enough to support the harness's ready strategy (for example, execution containers started with `--harness shell` require a `sciontool` that supports the `idle` ready strategy).
    - `-a, --attach`: Attach to the agent immediately after starting.
    - `--no-auth`: Disable authentication propagation (also sent to the Hub; applies when the agent is created).
    - `-d, --detached`: Run in detached mode (default true).
    - `--config <path>`: Path to inline agent config file (YAML/JSON) for Just-In-Time (JIT) overrides, or `-` for stdin.
    - `--task-file <path>`: Read the task from a file, or `-` for stdin, up to 96 KiB. See [Long tasks and task files](#long-tasks-and-task-files).
    - `--secrets-file <path>`: Path to a YAML/JSON file containing agent-scoped secrets (read client-side, up to 50 secrets, 64 KiB per value; map shorthand `KEY: value` or full `secrets:` list with `value`, `valueFile`, or `fromEnv`). Requires the `hub.agent_secrets` experiment. On an existing agent, upserts the secrets at agent scope (requires `agent.update`) before starting. Warns on Unix if the file is group- or world-readable. See [Create-Time Secrets](/scion/hosted/user/secrets/#create-time-secrets).
    - `--harness-config <string>` (alias `--harness`): Named harness configuration to use.
    - `--model <model>`: Model to use: a model alias (`auto`, `small`, `medium`, `large`, `extra-large`, or `S` / `M` / `L` / `XL`) or an explicit model ID. It beats the model in a `--config` file, the project default, the template and the Hub default. Default: `auto` (uses native automatic routing on harnesses that support it, otherwise falls back to `medium`).
    - `--thinking-level <value>`: Thinking level to inject into the agent config: an integer from 0 to 100, or a case-insensitive shorthand: `low` (25), `medium` (50), `high` (75), `max` (100). The level is stored as an integer; each harness maps it to its own tiers (see [Thinking Level Map](/scion/reference/harness-settings/#thinking-level-map-thinking)).
    - `--harness-auth <string>`: Override auth method for the harness. Universal types: `api-key`, `oauth-token`, `vertex-ai`, `bedrock`, `auth-file` (each harness accepts a subset — see [Harness Authentication](/scion/local/agent-credentials/)).
    - `--broker <string>`: Preferred runtime broker ID, name, slug, or unique prefix for execution. An ambiguous prefix fails with `runtime_broker_ambiguous` (409) and lists the matching brokers; a broker that does not exist fails with `runtime_broker_not_found` (404), and the message lists the brokers you can use.
    - `--agent-log-level <spec>`: Set `SCION_LOG_LEVEL` in the agent's environment, for example `debug` or `info,hubsync=debug` (same syntax as [`SCION_LOG_LEVEL`](/scion/hosted/single-node/observability/#debugging-an-agent)). An invalid value fails before anything starts. Agents never inherit `--debug` or the server's debug setting. The value is saved in the agent's applied config and kept on later restarts (remove it by deleting and re-creating the agent); when `scion resume` reuses an existing agent in place, the flag is not applied and `scion resume` prints a warning.
    - `--message-mode <mode>`: Set the agent's initial message mode (`none`, `owner`, `direct`, `tree`, `project`, or `hub`). Default: the template's mode, else the parent agent's mode, else the Hub's default message mode ([`server.hub.default_message_mode`](/scion/reference/server-config/#hub-settings-serverhub), `project` unless the operator sets it). See [Message Authorization & Modes](/scion/hosted/user/messaging/#message-authorization--modes).
    - `--notify`: Get notified via the browser or system when the spawned agent reaches a terminal state.
    - `--no-wait`: Return as soon as the Hub accepts the launch instead of waiting for the agent to reach `running`. Ignored with `--attach`.
    - `--wait-timeout <duration>`: How long to wait for the agent to start (for example `10m`); must not be negative. The default is the Hub's remaining launch budget plus 30 seconds, or 5 minutes when the Hub does not advertise one. Raise it if the Hub's launch timeout has been raised.
    - `--wait-ready`: After the agent is running, also wait until its harness accepts input (its activity is no longer `initializing`, shown as "starting"). `--wait-timeout`, if set, bounds the whole wait; otherwise the readiness wait is limited to 2 minutes. Prints `Agent '<name>' is ready.` when it is; JSON output adds `"ready": true|false` to `details`. If the agent is not ready in time the command exits with status 3 and the agent is left running. If the agent reports a harness error (`harness_error`: the harness is up but its model calls fail) or leaves the running phase while waiting, the command exits with status 1 and prints the agent's reason. Cannot be combined with `--no-wait`.
    - `--send-env`: Allow sending values from your local environment that the Hub asks for to provision the agent (see [Environment values from the local environment](#environment-values-from-the-local-environment)). Required when no confirmation prompt can be shown.
    - `--skill <uri>`: Skill URI to add to the agent's template skills (repeatable; duplicate skills are validated and removed).
    - `--source-tag <tag|atespace/tag>`: Substrate snapshot tag (`<tag>` or `<atespace>/<tag>`) to fork a fresh agent actor from instead of the default base image. Requires the `hub.substrate_snapshots` [experiment](/scion/reference/experiments/). Overrides `substrate.source_tag` from `--config` or the template.

`start` waits for the agent to reach `running` when the Hub
launches it asynchronously, after a workspace upload, or with `--attach`.
Otherwise (for example when the Hub does not launch asynchronously) it returns
as soon as the Hub answers, as before, possibly while the agent is still
provisioning. A synchronous launch runs on the Hub independently of the CLI
request: if the CLI gives up or you press Ctrl-C mid-dispatch, the Hub keeps
going instead of rolling the agent back (`scion start` and `scion create` send
the initial agent create request and any env-gather submission with a 4-minute
client timeout instead of the standard 30-second client timeout so synchronous
creates can complete). Each dispatch attempt is bounded at
180 seconds, so a slow cold start (for example on Kubernetes) can still fail on
a synchronous launch; [asynchronous agent create](/scion/reference/server-config/#asynchronous-agent-create) and [asynchronous agent start](/scion/reference/server-config/#asynchronous-agent-start) avoid that limit on Runtime Brokers that advertise `asyncLaunch` and `asyncStart` (`scion start` and `scion resume` send `"async": true` on starts of existing agents and wait for the launch). While waiting, each launch step is printed to stderr with a readable label, for example
`my-agent: provisioning (waiting to be scheduled)` (nothing extra under `--format json`). If the
launch fails, the error gives the failure code (with its label, unless the message already says
it), the step and the message, for example `agent 'my-agent' create did not complete
(image_pull_failed) while preparing the container (image pull, volume mounts): ...`. A create, including `scion start` of a new
agent, reports `create did not complete`; a start or resume of an existing agent reports `did not
start`. A launch that ended with an error ends the wait whatever phase the agent reports. If the wait times out, or you press Ctrl-C, only
the wait stops: the launch continues on the Hub, and re-running `scion start
<agent-name>` resumes waiting. When the Hub accepted the launch and the wait
times out, `start` reports the agent as accepted and launching, says why it
stopped following the launch, suggests `scion list` to check on it, and exits
0, so a caller does not retry a launch that is under way (under `--format json`
the result has status `success` and a `launchNote` detail). With `--attach`,
which needs a running agent, a timeout exits 1. Ctrl-C exits with status 130
and SIGTERM with 143; a rejected create, a failed launch or an agent deleted
while launching exits 1. Network errors and Hub answers of 5xx, 408 or 429 are
retried while waiting; any other 4xx (for example 401 or 403) stops the wait at
once with the Hub's error, and the launch continues on the Hub. One exception:
until the agent's status has been read once, a 403 or 404 is retried for up to
5 seconds while the Hub is still launching the agent (an asynchronous launch,
or a start after a workspace upload). If an agent launcher still cannot read
the new agent's status after that, `start` reports that the launch was accepted
and its status is not readable with this credential's scope, and exits 0 like a
timeout (1 with `--attach`); the launch continues on the Hub. When the Hub has
already finished the start and you wait with `--attach`, there is no retry: an
agent launcher's 404 gives the same not-readable report at once, and exits 1.
An agent launcher's 404 after the status was read is retried for 5 seconds (or
until the wait ends, if that is sooner). If it lasts, `start` reports that the
status is no longer readable and that the agent may have been deleted or the
Hub refused the read: the Hub answers an agent with 404 both for an agent that
is gone and for a read it refuses, so a launcher cannot tell the two apart.
This exits 0 when the Hub accepted the launch, and 1 with `--attach` or when
it did not. The agent is reported as deleted only for a user's login: on a 404
after its status was read that persists through the 5-second retry (or until
the wait ends, if that is sooner), or on a 404 before that, after the 5-second
retry while the Hub is still launching the agent, and at once otherwise. If the
agent's create did not complete (for example the image could not be pulled), the
error shows the stored template and task. Delete the agent and create it again
(`scion delete <agent-name>`, then `scion start` with the same template and
task). If soft-delete retention is enabled on the Hub, the name stays reserved
until the agent is deleted with force=true or purged; until then, use a new
name. With `--format json`, `--attach` after a workspace upload attaches without
printing the JSON result.

#### Environment values from the local environment

When the template, Hub and broker do not supply a variable the agent needs, the Hub asks the CLI
for it, and the CLI looks for it in its local environment. In an interactive terminal, `scion start`
and `scion resume` list the keys they found and ask `Send N environment value(s) to use in provisioning this agent?`
before sending them. On an interactive terminal, `--yes` is an explicit answer: it confirms the
send without showing the prompt, and `--send-env` is not needed. When no prompt can be shown (stdin
is not a terminal, `--non-interactive`, `cli.interactive_disabled`, or agent mode), the CLI sends local
environment values only with `--send-env`. Without it, the command fails without sending anything,
names the keys (never their values) and the flag, and removes the agent the Hub provisioned for the request. Whenever
the keys are sent without the text-mode prompt and its list (with `--yes`, with `--format json`, or
with `--send-env` when no prompt can be shown), the CLI names them, never their values, in one line
on stderr: `Sending N environment value(s) to the Hub: KEY_A, KEY_B`. With `--format json`, stdout
carries only the JSON result. To avoid sending local values at all, store them on the Hub with
`scion hub secret set` or `scion hub env set`.

#### Long tasks and task files

`--task-file <path>` on `scion start`, `scion create`, and `scion resume` reads
the task from a local regular file (`-` reads stdin). Use it for long briefs,
markdown prompts with shell special characters, or piped input that are awkward
or too big for a command line or a message:

```bash
# Read a markdown prompt from a local file
scion start my-agent --task-file ./tasks/brief.md
scion create my-agent --task-file ./tasks/brief.md
scion resume my-agent --task-file ./tasks/follow-up.md

# Pipe a prompt from stdin (with an optional inline prefix)
cat review-notes.md | scion start my-agent "Address these review notes:" --task-file -
cat follow-up.md | scion resume my-agent --task-file -
```

Positional `[task...]` arguments on `scion start`, `scion create`, and `scion resume`
are always treated as literal text — `file://` URIs passed on the command line are
not read as files. Use `--task-file <path|->` instead (`--task-file` and `--config`
cannot both read from stdin `-`).

Any `[task...]` arguments come first, followed by a blank line and then the
file. Non-stdin paths must be regular files (directories and FIFOs are
rejected), and the input must be valid UTF-8 text and not empty or whitespace
only. The whole task, arguments included, can be at most 96 KiB (98304 bytes).
The CLI checks this before it contacts the Hub, and anything larger is
rejected. In declarative `--config` files (`scion-agent.yaml`), the `task`
field still accepts `file:///absolute/path`, `file://relative/path` (resolved
relative to the config file), and `file://~/path` URIs, matching `system_prompt`
and `agent_instructions`; the CLI applies the same pre-flight checks (regular
file, UTF-8, non-empty, up to 96 KiB) and resolves the file locally before
sending the task in the create request. The Hub forwards the create request to
the runtime broker as JSON in a control channel message of at most 1 MiB. Even a task made only of characters
that JSON escapes to six bytes, such as `<`, `>` and `&`, fits in that message
with room for the rest of the request. The task goes in the create request like
any other task. The Hub stores it with the agent, so this works for agents a
Hub runs on any runtime, including Kubernetes agents without access to a
storage bucket. It also works when an agent launches another agent: the agent's
CLI reads the file from the agent's own filesystem.

Whenever an agent starts with a task, from arguments, `--task-file` or
`prompt.md`, the full text is written to `~/.scion/task.md` in the agent's home
directory (mode 0644). Each start that has a task replaces that file; a
symbolic link at that path is replaced, never written through, and the start
fails if `~/.scion` is a symbolic link. The task starts the harness inside a
tmux command, and tmux rejects commands larger than about 16 KB. The harness
gets a task inline, as before, when it takes at most 8 KiB (8192 bytes) in that
command once quoted for the shell. Each single quote (`'`) takes 13 bytes
there, so a task with many quotes is passed as a file at a smaller size. A
larger task is replaced by a short task that names `~/.scion/task.md` and its
size and asks the agent to read the whole file.

### `scion create`

Provisions a new agent without starting it. Scion writes the agent's
directory, workspace and `prompt.md`, and the agent stays in phase `created`
with no container. It is not started even when you pass a task. Run
`scion start <agent-name>` to start it.

The output says that the agent is provisioned but not started, and gives the
`scion start` command. If a Hub created the agent record but the runtime broker
could not provision it, the output shows the provisioning warning and says the
agent was not fully provisioned; `scion start` retries provisioning and starts
the agent. With `--format json`, `details.started` is `false`,
`details.provisioned` says whether the agent was provisioned, and
`details.startCommand` holds the start command.

`scion list` and the Web Dashboard's status badges show such an agent
as `created (not started)`, with a hint to start it, so it does not look like a
failed start.

**Usage:** `scion create <agent-name> [task...] [flags]`

- **Arguments:**
    - `<agent-name>`: Unique name for the agent instance.
    - `[task...]`: (Optional) The task, written to `prompt.md` for when the agent starts. For longer prompts, markdown files, or piped input, use `--task-file <path|->`.
- **Flags:**
    - `-t, --type <string>`: Template to use (a single path component, or a template ID).
    - `-i, --image <string>`: Override container image. Custom images must include a `sciontool` binary new enough to support the harness's ready strategy (for example, execution containers started with `--harness shell` require a `sciontool` that supports the `idle` ready strategy).
    - `-b, --branch <string>`: Git branch to use for the agent workspace.
    - `-w, --workspace <string>`: Host path or project-relative subdirectory to mount as `/workspace`.
    - `--config <path>`: Path to inline agent config file (YAML/JSON), or `-` for stdin.
    - `--task-file <path>`: Read the task from a file, or `-` for stdin, up to 96 KiB. See [Long tasks and task files](#long-tasks-and-task-files).
    - `--secrets-file <path>`: Path to a YAML/JSON file containing agent-scoped secrets (read client-side, up to 50 secrets, 64 KiB per value; requires `hub.agent_secrets`). Warns on Unix if the file is group- or world-readable. See [Create-Time Secrets](/scion/hosted/user/secrets/#create-time-secrets).
    - `--harness-config <string>` (alias `--harness`): Named harness configuration to use (a single path component).
    - `--model <model>`: Model to use, as with `scion start`: a model alias (`auto`, `small`, `medium`, `large`, `extra-large`, or `S` / `M` / `L` / `XL`) or an explicit model ID. It beats the model in a `--config` file, the project default, the template and the Hub default. Default: `auto`.
    - `--thinking-level <value>`: Thinking level, as with `scion start`: an integer from 0 to 100, or a case-insensitive shorthand: `low` (25), `medium` (50), `high` (75), `max` (100). It beats the thinking level in a `--config` file, the project default, the template and the Hub default. An invalid or empty value fails before contacting the Hub.
    - `--harness-auth <string>`: Override auth method for the harness (`api-key`, `oauth-token`, `auth-file`, `vertex-ai`, `bedrock`).
    - `--broker <string>`: Preferred runtime broker ID or name.
    - `--label <key=value>`: Label for the agent (repeatable).
    - `--skill <uri>`: Skill URI to add to the agent's template skills (repeatable; duplicate skills are validated and removed).
    - `--role <string>`: Agent role for Hub API access (`none`, `readonly`, `baseline`, `full`).
    - `--message-mode <mode>`: Set the agent's initial message mode (`none`, `owner`, `direct`, `tree`, `project`, or `hub`). See [Message Authorization & Modes](/scion/hosted/user/messaging/#message-authorization--modes).
    - `--service-account <string>`: GCP service account to assign: its id, email or display name. An email matches the project's own account before a hub-wide one; a display name that matches more than one account returns `identity_ambiguous` with the candidates' ids, and you retry with an id.
    - `--upload-template`, `--no-upload`, `--template-scope <scope>`: Template upload behavior.
    - `--source-tag <tag|atespace/tag>`: Substrate snapshot tag (`<tag>` or `<atespace>/<tag>`) to fork a fresh agent actor from instead of the default base image. Requires the `hub.substrate_snapshots` [experiment](/scion/reference/experiments/). Overrides `substrate.source_tag` from `--config` or the template.

### `scion stop`

Stops a running agent. This is a graceful shutdown (`SIGTERM`); the agent's
phase becomes `stopped` and the next `scion resume` runs a fresh session.

Stopping an agent whose Runtime Broker is offline queues the stop: the CLI prints
"stop queued via Hub", and the Runtime Broker applies the stop when it reconnects, unless a newer
start or stop was recorded first. With `--rm`, a queued stop does not remove the agent; run
`scion delete` once the Runtime Broker is back. Any warnings the Hub returns are printed.

**Usage:** `scion stop <agent-name> [flags]`

- **Flags:**
    - `--rm`: Remove the agent after stopping. The command waits for the Hub to
      confirm the removal, as [`scion delete`](#scion-delete-or-rm) does, and prints that removal
      is in progress if the Hub answers `202`. Once the removal is confirmed, the agent's local
      files (agent directory and worktree) are removed too, as with `scion delete`; its git branch
      is kept. If the Hub accepts the removal but cannot confirm it, or the removal fails, local
      files are left in place. If the local cleanup itself fails, the command still succeeds and
      prints a warning suggesting `scion delete --cleanup-only --preserve-branch <agent-name>`.
    - `-a, --all`: Stop all running agents in the current project, at most six at a time. If any agent fails to stop
      (or, with `--rm`, to be removed), the command exits 1. With `--format json` the result
      object (`"status": "partial"`) is still printed on stdout, and no separate error message is added.
    - `--self`: With `--rm`, allow removing the current agent. Inside an agent container, `scion stop --rm` naming the agent the CLI runs in is refused before anything is stopped, and exits 1 with a message that `--self` is required; re-run the same command with `--self` added to go ahead. `--all --rm` skips the current agent, prints a note on stderr that it was skipped and that `--self` includes it, and stops and removes the other agents as usual. With `--format json` the result object lists the skipped agent under `"skipped"`. If the current agent was the only running agent, the command prints "No other running agents to stop (current agent skipped; add --self to include it)" instead of "No running agents found." The current agent is matched by name, slug or agent ID within its own project. A stop without `--rm` does not need `--self`. Outside an agent container `--self` has no effect.

### `scion suspend`

Suspends a running agent, preserving its harness session for a later resume.
Unlike `stop`, suspending sets the agent's phase to `suspended`, and the next
`scion resume` **continues** the prior conversation instead of starting fresh.

Only running agents can be suspended, and the agent's harness must support
session resume (Claude Code and Gemini CLI do; the generic harness does not —
use `stop` instead). See [Agent Lifecycle](/scion/local/agent-lifecycle/).

**Usage:** `scion suspend <agent-name> [flags]`

- **Flags:**
    - `-a, --all`: Suspend all running agents in the current project, at most six at a
      time. Agents whose harness does not support resume are skipped.

### `scion resume`

Resumes an existing agent in place. For a **suspended** agent, the harness
session is continued (Claude Code receives `--continue`, Gemini CLI `--resume`,
etc.). For a **stopped** or **halted** agent, there is no session to continue,
so it is restarted in place with a fresh session. When an existing agent is
reused in place, the Hub applies only the task and `--attach`; other
configuration flags set explicitly on `scion resume` are not applied and the
CLI prints a warning naming them.

A plain `scion resume <agent-name>` (no task) simply **continues** the prior
session — the agent's original creation task is *not* re-injected. When messages
are already queued (held) for the agent, a plain `scion resume` (or in-place
restart of a stopped agent) without an explicit task defers the automatic resume
or restart notice so the queued messages are delivered first. If you pass an
explicit prompt, it is sent as a **new message** on top of the continued
session.

If the agent is already running (for example, because a message woke it from
auto-suspend), `scion resume` succeeds without changing it and prints
`Agent '<name>' is already running.` A task passed this way is not applied and
the CLI prints a warning; send it with [`scion message`](#scion-message-or-msg)
instead. Passing `--force` for a running agent is refused. An agent
in the `error` phase is refused with a message pointing to its logs and to
`scion resume --force`. An agent that is `stopping`, `starting` or `cloning` is
refused with a message naming the transition; wait for it to finish and retry.

**Usage:** `scion resume <agent-name> [task...] [flags]`

- **Arguments:**
    - `<agent-name>`: Name of the existing agent to resume.
    - `[task...]`: (Optional) Follow-up task prompt for the resumed session. For longer prompts, markdown files, or piped input, use `--task-file <path|->`.
- **Flags:**
    - `-a, --attach`: Attach to the agent immediately.
    - `-f, --force`: Force resume an agent in the `error` phase. This attempts an in-place restart of a crashed or interrupted session, preserving the prior harness conversation state instead of starting fresh.
    - `--task-file <path>`: Read the follow-up task from a regular file, or `-` for stdin, up to 96 KiB. Any positional `[task...]` arguments are prepended ahead of the file content. See [Long tasks and task files](#long-tasks-and-task-files).
    - `--no-wait`, `--wait-timeout <duration>`: Same as for [`scion start`](#scion-start-or-run).
    - `--send-env`: Same as for [`scion start`](#scion-start-or-run).
    - `--agent-log-level <spec>`: Same as for [`scion start`](#scion-start-or-run). Resume reuses the existing agent, so the flag is not applied and `scion resume` prints a warning; the value saved when the agent was created stays in effect.

### `scion attach`

Connects to the interactive session of a running agent.

When connecting to a Hub behind Google Identity-Aware Proxy (IAP), `scion attach` automatically attempts to resolve transport-layer authentication (Google OIDC ID tokens) *before* evaluating the application-level access token gate. If transport auth can be successfully established (e.g., using your local Google Cloud SDK identity or GKE Workload Identity), the application token check is bypassed, enabling seamless attachment in proxy-auth/IAP mode.

If the agent is stopped, the attach ends immediately rather than waiting and retrying (see [PTY close codes](/scion/reference/api/#pty-close-codes)).

**Usage:** `scion attach <agent-name>`

- **Key Bindings:**
    - `Ctrl-b`, then `d`: Detach from the session without stopping the agent (the tmux detach key; see [Interactive Sessions with Tmux](/scion/local/tmux/)). The container runtime's default `Ctrl-p Ctrl-q` detach sequence is not used, so `Ctrl-p` reaches the agent. Podman's detach keys are off. Docker's are moved to `Ctrl-\` then `Ctrl-^`: a single `Ctrl-\` is delayed until the next key, and the full sequence ends the attach while the agent keeps running (see [Interactive Sessions with Tmux](/scion/local/tmux/#basic-operations)).
- **Requires a terminal:** `scion attach`, `scion start --attach` and `scion resume --attach` need an interactive terminal on both stdin and stdout. Without one (for example from a script or a coding harness) they fail at once with `attach requires an interactive terminal` and a non-zero exit, before starting anything. Use `scion look` to view a session and `scion message` to send input instead.
- **Not running:** if the Hub reports the agent as not running, `scion attach` names the next step for the agent's phase: `scion resume <agent> --attach` for a stopped or suspended agent, waiting and then resuming for a stopping agent, `scion logs <agent>` and then resuming for an agent in the `error` phase, and `scion start <agent> --attach` for anything else. A managed agent is refused before the phase check, whatever its phase; any other agent gets the Hub preflight (below) once it is running.
- **Preflight:** `scion attach` asks the Hub whether it can reach the agent's terminal (a plain `GET` of the agent's `/pty` endpoint) before the first connection and before each automatic reconnect. The Hub picks the path: the Runtime Broker, or the agent's own session when the broker's runtime has no attach. A refusal (for example `503`) ends the command with the Hub's reason and is not retried; if the Hub cannot be reached before a reconnect, the reconnect is retried after the usual backoff, within the limit of 3 short attempts in a row; when the Hub has no path at all (`runtime_attach_unsupported`), the message says so. `scion start --attach` and `scion resume --attach` use the same preflight.
- **Reconnect:** `scion attach` reconnects by itself, once per close, when the session closes with `4503` (after a random delay of up to 5 seconds) or `4504` or `1011` (after the normal backoff), and the screen redraws. It stops after 3 reconnects in a row whose sessions each ended within a minute, and Ctrl-C during the wait stops it. It does not reconnect after any other close. When the session ends for any other reason than a detach, a reconnect fails, or the CLI stops reconnecting after 3 short sessions in a row, the command exits non-zero with a message that says what happened and what to run next, based on the [PTY close code](/scion/reference/api/#pty-close-codes). For example, a dropped runtime broker (`4503`) whose reconnect also failed suggests running `scion attach` again, and an ended session (`4410`) suggests `scion resume`. `scion start --attach` and `scion resume --attach` use the same attach flow and print the same messages.
- **Hub URL with a path prefix:** a Hub served under a path (for example `https://example.com/scion`) works for attach as it does for other commands.

See [Attaching to a remote agent](/scion/hosted/user/hosted-user/#attaching-to-a-remote-agent) for Hub-mode details such as who can attach.

### `scion message` (or `msg`)

Sends a message to a running agent or user.

**Usage:** `scion message <recipient> <message> [flags]`

- **Recipients:**
    - `<agent-name>`: Send to an agent (default, same as `agent:<name>`).
    - `agent:<name>`: Send to an agent explicitly.
    - `user:<name>`: Send to a user's inbox.
    - `group[a,b,...]`: Send to multiple recipients.
    - `@<agent-name>`: Send to an agent's conversation (preferred).
    - `@<email>`: Send to a user by email (global DM).
    - `conv:<uuid>`: Send to a conversation by ID.
    - `#<thread>`: Send to a named thread.
    - `voice-delegate:<user-id>`: Send a proactive Voice Mode update from an agent to an opted-in user by UUID (requires `hub.voice_mode` and `--proactive-kind`; no prior Voice exchange needed).

- **Arguments:**
    - `<recipient>`: The recipient (see above).
    - `<message>`: The text to send. Pass `-` to read the body from stdin.
- **Flags:**
    - `-i, --interrupt`: Interrupt the harness before sending the message.
    - `-w, --wake`: Resume a suspended agent before delivering the message. Requires the permission to start the agent (`agent.lifecycle`); without it the send fails with `403` and the agent stays suspended. If the agent is still starting (activity `initializing`) when the wake wait ends, the message is delivered and held until its harness is ready, and `--interrupt` is delivered as an ordinary message instead of interrupting. Without `--wake`, a message sent to a suspended agent (other than governance-held, deleted, or reincarnating agents) is durably queued on the Hub and delivered when the agent resumes (returning `409` if the agent's queue is full; `group[...]` sends do not wake agents).
    - `--reply-to <message-id>`: Link this reply to a specific stored message UUID (`message_id` from the incoming envelope or `id` from `scion conversation messages --json`; not a conversation or thread ID). Works in direct conversations, group conversations, agent-to-agent DMs, and Live targets (personal-delegate DMs and `voice-delegate:<user-id>` proactive updates); cannot be used with `group[...]` fan-out. On Live targets, `--reply-to` may also cite an authorized message from another native chat conversation (thread or DM) that both sender and recipient can read, linking the Live reply back to the original chat message without copying its text. The Hub validates the reference and sender read-authorization before storing or delivering, refusing invalid or unauthorized references (`400` / `403`) without storing a row.
    - `--wait[=<duration>]`: Wait for delivery to settle after sending (default `120s`, max `10m`; requires the `hub.message_delivery_status` [experiment](/scion/reference/experiments/)). Pass a custom duration with `=` (e.g. `--wait=2m`, not space-separated `--wait 2m`, which is rejected with a usage error; use `--` before the message if a bare `--wait` message body is itself a duration token). Applies to agent recipients only (refused for `user:`, `@<email>`, and `group[...]` targets, and stops immediately while `accepted` if a `conv:` or `#thread` message resolves to a non-agent recipient). Exits `0` (`delivered`), `2` (`failed`), `3` (`unconfirmed`/`partial`), `4` (timed out while still `accepted`), `5` (`deferred` or `not_applicable` — settled without live delivery), or `1` (error). Use `scion message status <message-id> [--wait[=<duration>]] [--json]` to query or wait on an existing message ID. See [Delivery Status and Waiting](/scion/hosted/user/messaging/#delivery-status-and-waiting).
    - `--body-file <path>`: Read the message body from a file instead of passing it inline. Useful for long messages and scripted workflows. `--body-file -` reads the body from stdin, like a `-` message argument. Mutually exclusive with the inline `<message>` argument.
    - `--attach <path>`: Attach a file as part of this message (repeatable, at most 10). Use `--artifact` instead for work product to review, version or find later. The CLI first asks the Hub where uploads go (`GET /api/v1/chat/attachments`):
        - **Stored as artifacts** (the `hub.attachment_artifacts` experiment on): the files are checked before anything is uploaded. Each must be a readable regular file at any path within the Hub's per-file artifact limit (`max_file_bytes`, `artifacts.max_file_bytes`, 32 MiB by default), no two may have the same file name (compared case-insensitively), and with an agent recipient their total must fit the Hub's delivery limit (`messaging.attachment_delivery_max_bytes`). Markup files (`.html`, `.htm`, `.xhtml`, `.shtml`, `.mhtml`, `.mht`, and `.svg`) are accepted and served strictly as direct downloads (never inline); to render an HTML report in a sandboxed viewer, publish it with `scion artifact publish` and send it with `--artifact`. A Markdown file over 64 KiB prints a hint to publish it as an artifact and is still sent. The files are uploaded in one request, once per recipient for a group send, and the send names them by id. If any file is not stored, nothing is sent. An agent recipient gets the files in `~/.scion/inbox/<message-id>/` before the message text (see [Messaging](/scion/hosted/user/messaging/#attachments-for-agents)).
        - **Otherwise** (the Hub answers `legacy`, for example when `hub.attachment_artifacts` is off or the calling agent's token lacks `project:artifact:read`, or a Hub from before the probe refuses it): file paths must be within allowed roots (`/workspace` or `/scion-volumes`), where relative paths resolve against `/workspace`, and each file must fit the Hub's staged upload limit (`max_file_bytes`, `uploads.max_attachment_size`, 10 MiB by default, when reported by the probe) before files are staged in the shared directory. The CLI prints `Warning: attachments are staged on the local scratchpad instead of uploaded to the hub (<reason>); they may not reach the hub or recipients on another broker` on stderr naming why the Hub upload path was not used (for example `the hub.attachment_artifacts experiment is off on the hub`). A path that is not a regular file (for example a directory), exceeds the per-file size limit, or is outside allowed roots fails the command before staging.
        - **Undelivered attachments (staged files):** When an agent sends the message and the Hub cannot read an attached file (for example, it was staged on a different Runtime Broker's host than the Hub's), the message is still delivered without it, and the command prints `Warning: attachment <path> was not delivered: <reason>` on stderr for each such file. With `--format json`, the warnings are in the result's `attachment_warnings` field instead. Messages sent by a human from the CLI do not report undelivered attachments yet.
    - `--artifact <ref>`: Reference a published artifact, `scion://artifact/<id>` or `scion://artifact/<id>@<seq>` (repeatable, at most 10). The reference is added to the message text, and an agent recipient's message ends with one line per artifact showing how to fetch it (`Artifact: v2 - scion artifact get <ref>`, or `current` for an unpinned reference). The Hub attaches only artifacts the sender can read and prints a warning for the rest; a recipient still needs its own access to read an artifact. See [Artifacts](/scion/reference/artifacts/#artifacts-in-messages).
        - **Constraints:** Cannot be used with `group[...]` recipients.
    - `--decisions <json>`, `--decisions-file <path|->`: Attach an agent-to-user decision prompt (`1` to `10` decision objects, each with `question`, `1` to `10` `choices` — string labels or `{"id", "label", "description"}` objects — and optional `id`, `default`, and `allow_other`; mutually exclusive with each other; pass `-` to `--decisions-file` to read JSON from stdin). Requires agent mode with `SCION_AGENT_NAME` set, the `web.decisions` [experiment](/scion/reference/experiments/) on the Hub, and a user or conversation recipient (`user:<email>`, `@<email>`, `conv:<uuid>`, or `#<thread>`); refused for agent or `group[...]` recipients, and cannot be combined with `--wake` (artifact references via `--artifact` and file attachments via `--attach` are allowed). A decision prompt may omit the `<message>` body (the Hub renders a markdown fallback from the decisions). Hard limits (validated client-side before sending; the Hub remains the authority): `1`–`10` decisions, `1`–`10` choices per decision, decision/choice `id` up to `32` characters, `question` up to `2000` characters, choice `label` up to `100` characters, choice `description` up to `300` characters, `allow_other.placeholder` up to `100` characters, and normalized payload up to `32` KiB. Questions over 200 runes or choice labels over 40 runes print a soft warning on stderr recommending that background context go in the message body, without blocking the send. See [Decisions (Experimental)](/scion/hosted/user/messaging/#decisions-experimental).
    - `--secret-request <KEY>`, `--secret-description <text>`, `--secret-request-file <path|->`: Send an agent-to-human **secret request** asking a human to supply one to ten agent-scoped secrets without pasting values into chat. `--secret-request` is repeatable for multiple keys (`--secret-description` applies only when a single `--secret-request` is given); `--secret-request-file` reads a JSON array of objects (`{"key", "description"?, "type"?, "target"?}`, up to 32 KiB; pass `-` for stdin; `type` defaults to `on_demand` — use `environment` only when a tool must find the value in env at the next restart, or `file` with `target`) and is mutually exclusive with `--secret-request` and `--secret-description`. Requires agent mode (`SCION_AGENT_NAME` set), the `hub.agent_secrets` [experiment](/scion/reference/experiments/), and a user or conversation recipient (`user:<email>`, `@<email>`, `conv:<uuid>`, or `#<thread>`); refused for agent or `group[...]` recipients, and cannot be combined with `--decisions`/`--decisions-file`, `--attach`, `--artifact`, or `--wake`. See [Secret Requests](/scion/hosted/user/secrets/#secret-requests-agent-asks-human-supplies).
    - `--command-request <key>`: Propose a shell command (`--command <cmd>` or `--command-file <path|->`, mutually exclusive) to run in a human approver's execution container, with optional `--description <text>`, `--workdir <abs-path>`, `--timeout <duration>` (default `10m`, max `60m`), `--share-output`, and `--approver <user>`. Requires agent mode (`SCION_AGENT_NAME` set), the `hub.command_requests` [experiment](/scion/reference/experiments/), and a user DM or group conversation/thread recipient; refused for agent or `group[...]` recipients, and cannot be combined with `--decisions`/`--decisions-file`, `--secret-request`/`--secret-request-file`, `--attach`, `--artifact`, or `--wake`. In a 1:1 DM (including `conv:<uuid>` resolving to a 1:1 DM), `--approver` is optional and defaults to the human participant; in a group conversation or `#<thread>`, `--approver` is required.
    - `--update`: Valid only with `--decisions`/`--decisions-file` or `--secret-request`/`--secret-request-file`. For decisions, sets `decisions_update: true` so any decision key in the prompt that the calling agent already issued replaces its previous active version (`status: "replaced"` — or `status: "withdrawn"` kept with `replacedBy` when re-asking a withdrawn key — and new `version: n + 1`); without `--update`, reusing an existing decision key is refused with `409 decision_key_exists`. Artifact references on `--update` are explicit per prompt; if the replaced prompt had artifact references that were omitted, the CLI prints a `Note:` naming them. For secret requests, sets `secret_requests_update: true` so any key with an existing `pending` request is marked `replaced` and re-issued as `v(n+1)` (refused with `409 secret_request_submitting` if a fulfill is in flight; without `--update`, a pending key is refused with `409 secret_request_key_pending`, while a key whose latest version is terminal creates the next version without `--update`). Because `--update` replaces only the keys included in the new prompt, revising an unanswered multi-key prompt should resend all still-pending keys of that card together. To retire a decision or secret request without a replacement, use [`scion decisions withdraw`](#scion-decisions) or [`scion secret request withdraw`](#scion-secret).
    - `--proactive-kind <blocker|completion|decision>`: With `voice-delegate:<user-id>` (requires `hub.voice_mode`): record a structured proactive Voice Mode update card without requiring a prior Voice exchange. Optional companion flags: `--proactive-topic <key>` (monotonic revision topic key), `--proactive-state <open|resolved|superseded>` (default `open`), `--proactive-prev-revision <n>` (expected previous topic revision), `--proactive-summary <text>` (up to 180 characters; defaults to the message body), `--proactive-decision-id <uuid>` (required when `--proactive-kind decision`), and `--proactive-idempotency-key <key>`.
    - `--cc <agents>`: *(Removed — use `group[...]` addressing or body `@mentions` instead.)* Fails with a usage error naming the replacement.
    - `--notify`: *(Removed — use `scion notifications subscribe` instead.)* Fails with a usage error naming the replacement.
    - `--plain`: *(Removed — plain-text delivery is no longer supported on `scion message`; plain delivery remains available for triggers via `scion trigger create --plain`.)* Fails with a usage error naming the replacement.
    - `--channel <channel>`: *(Removed — address the conversation with `conv:<uuid>` via `scion conversation list`, or use `@<agent-name>` to message an agent directly.)* Fails with a usage error naming the replacement.
    - `--thread-id <id>`: *(Removed — address the conversation with `conv:<uuid>` via `scion conversation list`.)* Fails with a usage error naming the replacement.
    - `--raw`: *(Removed — use `scion keys` instead.)* Raw keystroke delivery through messages has been removed. Any use of `--raw` (with any value, target, or mode) fails before anything is sent, with an error pointing to `scion keys`. The Hub likewise rejects a message request carrying the retired `raw` field with `422 raw_input_removed`.
    - `--in <duration>`: *(Removed — use `scion schedule create --in` instead.)* Fails with a usage error naming the replacement.
    - `--at <time>`: *(Removed — use `scion schedule create --at` instead.)* Fails with a usage error naming the replacement.
- **Subcommands:**
    - `get <message-id>`: Fetch a single inbox message by ID from the Hub (`GET /api/v1/messages/{id}`), including linked attachment metadata. Pass `--json` (or `--format json`) to output the message JSON object (including `attachments`). In text output, each artifact-backed attachment follows the message fields as `Attachment: <name> (<size>, <content type>) scion://attachment/<id>`, with a `published as <artifact ref>` line under it for each artifact published from it; legacy (non-artifact) attachments are listed without a `scion://attachment/<id>` ref (`Attachment: <name> (<size>, <content type>)`). Human-mode only (not available in agent mode — agents read messages via `scion conversation get-message`); allowed on Windows.
    - `status <message-id>`: Query or wait (`--wait[=<duration>]`, `--json`) on the delivery status of an existing message ID (requires `hub.message_delivery_status`; available in human and agent modes, including Windows). See [Delivery Status and Waiting](/scion/hosted/user/messaging/#delivery-status-and-waiting).

- **Output:**
  A successful send ends with a confirmation that names the conversation the message landed in and the message the Hub created, as a `(conversation <id>, message <id>)` suffix, for example `Message accepted for agent 'reviewer' (conversation 7b1e…, message 0f3c…).` or `Message sent to user:alice@example.com via Hub (conversation 7b1e…, message 0f3c…).` The conversation ID is the one to reply into. A group send prints both IDs on each recipient's line (`  Accepted: agent:a (conversation 7b1e…, message 0f3c…)`), because every recipient gets its own message. The ID is the one agents see as `message_id` in the delivered message. For a message recorded in a conversation, it is also the `<message-id>` that `scion conversation get-message conv:<conversation-id> <message-id>` takes; a message with no conversation cannot be fetched that way. Each part of the suffix is left out when the Hub does not report it: a message the Hub did not record in a conversation has no conversation ID, and a Hub that predates this field reports none. With `--format json`, a single send's result has the IDs in `message_id` and `conversation_id`, and a group send's `results` entries carry `message_id` and `conversation_id` for each accepted (`delivered`), deferred or `unknown` (ambiguous) recipient; a failed recipient has neither.

- **What the confirmation means:**
  The Hub reports a status for each agent send, and the CLI words its confirmation by what that status actually confirms. "Accepted" means the Hub handed the message to the agent's runtime, which buffered it as input. It does not confirm that the agent has read or acted on it. No send status currently confirms that.

  | Hub status | Meaning | CLI confirmation |
  |---|---|---|
  | `dispatched`, `delivered` | The runtime accepted and buffered the message. | `Message accepted for agent 'x' (conversation <id>, message <id>).` |
  | `delivered_not_persisted` | Accepted as above, but the Hub could not save it to history, so there is no message ID. | `Message accepted for agent 'x'.` |
  | `ambiguous` (HTTP `202`) | The Hub could not tell whether the runtime took the message. Check before you resend. | `Message accepted for agent 'x' (delivery unconfirmed) (conversation <id>, message <id>).` |
  | `deduplicated` | An agent sent an `@mention` notification that repeats one the Hub sent moments earlier for the same message, so it was not sent again. The ID is the earlier message's. | `Message accepted for agent 'x' (duplicate of an earlier send) (conversation <id>, message <id>).` |
  | `deferred` (HTTP `202`) | The agent is reincarnating. The message was saved to history and not sent yet. The new generation sees it on catch-up. | `agent x is reincarnating; message saved to history and will be seen on catch-up (conversation <id>, message <id>).` |
  | `held` (`held: true`) | The agent is suspended (sent without `--wake`) or still initializing; the message is durably queued and will be delivered when the agent is ready. | `Message accepted; it is held and will be delivered when the agent is ready (conversation <id>, message <id>).` |
  | `rejected` (HTTP `422` `message_policy_rejected`) | An enforced project message policy blocked the send before storage or delivery. | `NOT SENT (policy <name>): <reason>` on stdout (and the error on stderr, exit `1`); with `--format json`, `{"status": "rejected", "delivered": false, "code": "message_policy_rejected", "policy": "…", "reason": "…", "remediation": "…"}`. |
  | failed (an error response) | The message was not sent. | An error, and no confirmation. |

  With `--format json`, a single `scion message` send prints the Hub's response, with its raw `status` value, and any artifact warning arrives in the JSON field `artifact_warning` instead of on stderr; group sends report the statuses described below.

- **Group sends and exit codes:**
  A `group[...]` send delivers to at most six recipients at a time, and reports each recipient's outcome: accepted (`delivered` in JSON), `deferred` (saved while the agent reincarnates), `failed` (with the reason), or `unknown` (no definite answer, for example a timeout, a gateway error, or the Hub reporting delivery as `ambiguous`, so the message may have been delivered). When not every recipient was reached, the output lists the accepted and failed recipients and a recipient argument naming only the failed ones: the bare recipient (for example `agent:b`) when one failed, or `group[...]` when several did, since `group[...]` needs at least two recipients. With `--format json` the output is an object:
  ```json
  {
    "group_id": "…",
    "total": 3, "delivered": 1, "deferred": 0, "failed": 1, "unknown": 1,
    "results": [
      {"recipient": "agent:a", "status": "delivered", "message_id": "…", "conversation_id": "…"},
      {"recipient": "agent:b", "status": "failed", "error": "…"},
      {"recipient": "agent:c", "status": "unknown", "error": "…"}
    ],
    "retry_recipient": "agent:b"
  }
  ```
  Earlier versions printed only a bare array of results; that array is now the `results` field (`jq '.results[]'` instead of `jq '.[]'`).
  `scion message` exits `0` when the message was sent (for a group, every recipient was accepted or deferred), `1` when it was not sent (for a group, no recipient received it, so the whole send can be retried), and `3` when a group send partly succeeded. On exit `3`, do not resend to the whole group: retry only `retry_recipient` (pass it back as the recipient argument), and check `unknown` recipients before you resend to them. An interrupt (Ctrl-C or `SIGTERM`) while the group sends are in progress cancels them and still prints the results: sends already in flight are `unknown`, sends not yet started are `failed` (not sent), and `@mention` notifications are skipped. Outside that window an interrupt exits immediately.

- **Message Body Formatting:**
  The command delivers the `<message>` argument **verbatim** — it performs no escape expansion, no markdown rendering, and no character substitution. Whatever bytes you pass are exactly what the recipient receives.
  
  To include newlines, use real newlines inside shell quoted strings or heredocs. Do **not** use JSON-encoded bodies or literal backslash-n (`\n`) sequences — those will appear as literal characters in the delivered message.

  * **Correct (real newlines in a quoted string):**
    ```bash
    scion message --non-interactive @reviewer "PR #42 is ready for review.

    Branch: fix/auth-bug
    CI: all green"
    ```

  * **Correct (heredoc for longer messages):**
    ```bash
    scion message --non-interactive @reviewer "$(cat <<'EOF'
    PR #42 is ready for review.

    Branch: fix/auth-bug
    CI: all green
    EOF
    )"
    ```

  * **Wrong (JSON-encoded body with literal `\n`):**
    ```bash
    # BAD: literal \n chars appear in the delivered message
    scion message --non-interactive @reviewer "PR #42 is ready for review.\n\nBranch: fix/auth-bug\nCI: all green"
    ```

**Message body input:** for `--body-file` and stdin (`-` or `--body-file -`), trailing CR/LF characters are trimmed and everything else, including interior newlines, is sent exactly as read. An inline `<message>` is sent as given. An empty body is an error.

**Mentions in message body:** writing `@<agent-name>` anywhere in the message body delivers a mention notification to that agent, in both conversations and direct messages; when `hub.code_span_mentions` is enabled (on by default), a standalone single-token inline code span such as `` `@agent-name` `` also notifies. To reference an agent without notifying it (for example in example text or status notes), omit `@`, place it inside a fenced code block, `>` quote line, or multi-token inline code span, or wrap literal backticks in double backticks (``` `` `@agent-name` `` ```).

:::caution[Backticks and `$(...)` in double-quoted messages]
Your shell expands backticks and `$(...)` inside double-quoted arguments **before** `scion` runs: it executes the command and splices its output into the message. `scion` cannot detect or undo this. To send code or shell snippets verbatim, use `--body-file`, or stdin with a quoted heredoc (`<<'EOF'`):

```bash
scion message my-agent - <<'EOF'
Run `make test`, then check $(git rev-parse HEAD).
EOF
```
:::

### `scion keys`

Sends literal terminal input to an agent's tmux session via `send-keys`, with no trailing Enter and no envelope. It is a distinct operation from messaging, authorized like terminal attach rather than like `scion message`.

**Usage:** `scion keys <agent-name> <keys>`

**One argument, one tmux argument — not a sequence.** The entire `<keys>` string becomes exactly one `send-keys` argument. tmux recognizes a small set of named keys (`Enter`, `Escape`, `C-c`, arrow names, etc.; `Enter` is the canonical spelling) only when the *whole* argument matches one name exactly; anything else — including a string containing spaces — is typed character by character. `scion keys my-agent "Up Up Enter"` therefore sends the eleven literal characters `U`, `p`, ` `, `U`, `p`, ` `, `E`, `n`, `t`, `e`, `r`, not three key presses. The command takes exactly two arguments, so leaving the keys unquoted (e.g. `scion keys my-agent Up Up Enter`, four arguments) is rejected outright with an argument-count error rather than silently reinterpreted — quote any `<keys>` value containing spaces. To send multiple key presses, issue separate `scion keys` calls, one per press — there is no atomic multi-key sequence form.

```bash
scion keys my-agent "Escape"
scion keys my-agent "C-c"
scion keys my-agent "Enter"
```

**Project isolation.** When run by an agent, `scion keys` can only target agents in the agent's own project: cross-project targets are refused, both by the CLI itself and by the Hub's `/keys` authorization. A human operator using `--project` can target other projects — there is no blanket human cross-project ban — but needs attach authority on the target (the same authority as `scion attach`), not message authority.

`scion keys` calls the Hub's dedicated keys operation described in [API Reference](/scion/reference/api/#agents-apiv1agents) (the project-scoped `/keys` route), never the message path. That means: input validation and bounding to 4096 UTF-8 bytes before dispatch (an empty `<keys>` string is rejected before any request is sent); authorization mirroring `agent.attach` (a human operator needs the same authority as opening a terminal — closed/`none` message mode does not block it, and message-only authority does not grant it; an agent caller additionally needs a live attach relationship on the target — see [Permissions & Policy](/scion/hosted/ha/permissions/)); a `409` rather than a wake/start for a stopped or suspended target, and a `503` (safe to retry only after fixing the route — never a `502`/`504`, which must never be retried automatically) for an unreachable broker or no immediate route; single-attempt delivery with no automatic retry, even if the client is configured with retries; no message, conversation, or terminal-content record, only content-free audit; and a `422 keys_unsupported` error for a managed-runtime target or an un-upgraded Runtime Broker — see [API Reference](/scion/reference/api/#agents-apiv1agents) for the full outcome table. A Hub predating the `/keys` route itself (rather than just an old broker behind an up-to-date Hub) answers with that Hub's own generic `404`. The CLI reports any `404`/`405` without an `operation_id` — an old Hub, or a project the Hub does not recognize — as a rejection (`hub_unsupported`), and never falls back to the message path.

**Outcome reporting.** Every attempt resolves to one of three outcomes: `dispatched` (the Runtime Broker acknowledged terminal injection — not that the harness acted on it), `rejected` (definitely not delivered; safe to correct and retry), or `unknown` (may or may not have reached the terminal; check with `scion look` before resending). With `--format json`, the CLI prints exactly one result object on success or failure, including the outcome, the machine outcome code when known, and the Hub's `operation_id` when one was returned. The outcome code is never empty or a generic placeholder: if a proxy or gateway answers for the Hub (for example a bare `502` with no body, or any response with no keys outcome code and no `operation_id`) and the status does not prove the keys were not delivered, the CLI reports outcome `unknown` with code `keys_outcome_unknown` and a message naming the HTTP status, and exits non-zero.

`scion keys` replaces the removed `scion message --raw` flag. `scion message --raw` now fails locally, before any request is sent, with guidance naming `scion keys`; update scripts and skills to call `scion keys` directly. See [Migrating from raw message delivery](/scion/reference/raw-message-removal/).

### `scion label`

Adds, updates, or removes labels on an existing agent using merge semantics. Unmentioned labels are preserved, and concurrent updates from multiple callers are merged server-side without lost updates. An agent can also run it, but only on agents it created directly in the same project: an agent cannot change its own labels or those of any other agent (`403`). Agents also cannot set or remove reserved keys, which are refused with `403 reserved_label_key` and nothing is changed: any key starting with `scion.` (including `scion.dev/` and `scion.io/`), plus `trigger`, `trigger_event`, `trigger_source`, `scion_project_id` and `agent_id`. Every label change is recorded in the Hub mutation audit log.

**Usage:** `scion label <agent-name> [key=value ...] [--remove <key> ...]`

- **Arguments:**
    - `<agent-name>`: The target agent (slug, name, or ID in the current project, or `--project <project>`).
    - `key=value ...`: One or more label pairs to add or update. Keys and values must be printable ASCII (max 63 characters each; at most 16 labels per agent).
- **Flags:**
    - `-r, --remove <key>`: Remove a label key (repeatable; removing an absent key is an idempotent no-op).

**Examples:**

```bash
scion label my-agent env=staging team=core
scion label my-agent --remove team
scion label my-agent env=prod --remove tmp --project my-project
```

### `scion set-message-mode`

Sets the message mode for an agent, controlling which users and agents can send messages to it. Full-role agents can also call this command programmatically, but only on their descendants (agents they started, directly or through their children) within their own project; an agent changing its own mode, a peer's mode, or an agent outside its project gets `403`. Agent callers are also subject to a monotonic message-mode ceiling across `none < owner < direct < tree < project < hub`: an agent cannot grant or cascade a mode above its own, and cannot lift a quarantined (`none`-mode) descendant out of quarantine (cascades skip quarantined or above-ceiling descendants and report them). Human owners retain full control.

**Usage:** `scion set-message-mode <agent-name> <mode>`

- **Arguments:**
    - `<agent-name>`: The target agent.
    - `<mode>`: One of `none`, `owner`, `direct`, `tree`, `project` (default), or `hub`.

See [Message Authorization & Modes](/scion/hosted/user/messaging/#message-authorization--modes) and [Message Authorization Reference](/scion/reference/messaging-authorization/) for details on each mode and the agent ceiling rules. The `hub` mode enables [cross-project messaging](/scion/hosted/user/messaging/#cross-project-messaging).

### `scion messages` (alias: `msgs`)

View and manage messages sent to you by agents. Running `scion messages` without a subcommand lists your unread messages.

**Usage:** `scion messages [flags]` or `scion messages [command] [flags]`

- **Commands:**
    - `scion messages`: List your unread messages. When results are truncated by `--limit`, a notice (`Showing N of M messages; use --limit or --all to see more.`) is written to stderr in both table and `--json` modes.
        - Flags:
            - `--agent <string>`: Filter by agent name or ID.
            - `--include-read`: Include read messages.
            - `--limit <int>`: Maximum number of messages to show (default `50`). Must be a positive integer; cannot be combined with `--all`.
            - `--all`: Return all matching messages without a limit. Cannot be combined with `--limit`.
            - `--json`: Output in JSON format (`items`, `nextCursor`, `totalCount`, and `truncated`).
    - `scion messages read [message-id]`: Mark one or all messages as read. Pass a message ID to mark that specific message as read, or `--all` to mark all unread messages as read (mutually exclusive).
        - Flags:
            - `--all`: Mark all messages as read.

### `scion message-policy`

Author, inspect, test, and audit project message policies (`steps[]` rule chains) on the Hub (requires the `hub.message_policies` [experiment](/scion/reference/experiments/) on the Hub; while `hub.message_policies` is off, every subcommand fails with an error saying the experiment must be enabled). Policies evaluate only outbound agent sends on the surfaces this Hub enforces: `agent_to_user`, `agent_to_conversation`, `agent_dm`, and `mention_delivery`. On `agent_to_user` and `agent_to_conversation`, user-visible decision text (question, choice labels and descriptions, Other), secret-request description and requested variable name, and command-request script, description and displayed workdir are appended to `message.body` for policy evaluation (mention facts use only the intro; secret values, URLs and IDs are excluded). Uncovered agent paths (`group_post`, `group_set`, `mention_fanout`), scheduled deliveries, user-originated sends, and inbound external bridges are not evaluated. `list` and `get` print this Hub's coverage (`enforced_surfaces` and `uncovered_agent_paths`). In agent mode `list`, `get`, `presets`, and `test` are available; `test` accepts `project.test_message_policies` (held by `project-member` and above, not `project-viewer`; `project.manage_message_policies` also implies it, and same-project agents can call it with their own token), while `create`, `update`, `delete`, and `decisions` need project owner/admin or Hub admin permissions (`project.manage_message_policies`). Every subcommand accepts `--json`.

- `scion message-policy presets [id]`: List the Hub's built-in message policy presets (`GET /api/v1/message-policy-presets`), or inspect the full definition and ordered steps of a single preset by ID (for example `use-decisions-for-choices`, which requires a decisions card when an agent asks the reader to pick between enumerated options on `agent_to_conversation` and `agent_to_user`). Available in both human and agent modes.
- `scion message-policy create [name]`: Create a policy from a built-in preset (`--preset <id>`), from flags, from a YAML or JSON spec file (`-f`/`--file <path|->`, at most 64 KiB, unknown fields refused), or flags overriding a preset or file. When `--preset <id>` is given, `[name]` defaults to `<id>` and the preset supplies its default mode (`enforce` for `use-decisions-for-choices`), surfaces, steps, and rejection templates (`--preset` is mutually exclusive with `--file`, `--steps-file`, `--rule`, and `--rule-file`). For presets that require System One, pass `--system-one-instance <name>` or omit it to auto-select the project's sole eligible enabled, allowlisted instance (fails with a setup or disambiguation error when 0 or 2+ eligible instances exist). Without `--preset`, requires a name, at least one `--surface`, ordered rule chain steps (`--steps-file <path|->` accepting a YAML/JSON list or `{"steps": [...]}` object — `guard` is an optional CEL precondition where `true` continues the chain, `false` skips the policy, and evaluation errors follow `--on-failed`; `violation` rejects on `true` and continues on `false` — or the single-step CEL shorthand `--rule <cel>` / `--rule-file <path|->` which builds a one-step `violation` chain; mutually exclusive), and `--on-failed admit|reject`. Other flags: `--description`, `--mode shadow|enforce` (Hub default `shadow`, or the preset's default), `--enabled` (default `true`; pass `--enabled=false` to create disabled), repeatable `--sender-agent <uuid>` or `--all-agents`, `--on-uncertain admit|reject`, repeatable `--on-failed-reason REASON=OUTCOME`, and the `--reject-reason` and `--reject-remediation` chain-level defaults returned with an enforced rejection (`422`). An uncovered surface returns `400 surface_not_covered`. For CEL-only policies, messages longer than 16 KiB fail with `body_truncated` (handled by `--on-failed`).
- `scion message-policy update <id-or-name>`: Partially update a stored policy via `PATCH` (only flags explicitly passed are sent). Supports `--name`, `--description`, `--mode shadow|enforce`, `--enabled=true|false` (use `--enabled=false` to disable), `--surface`, `--sender-agent`, `--all-agents`, `--steps-file` / `--rule` / `--rule-file`, `--on-uncertain`, `--on-failed`, `--on-failed-reason`, `--reject-reason`, `--reject-remediation`, `--expected-revision`, and `-f`/`--file`.
- `scion message-policy list`: List the project's policies (`--mode shadow|enforce`, `--enabled true|false`, `--limit 1..200`, `--cursor`).
- `scion message-policy get <id-or-name>`: Show a policy, including its `steps[]` chain, `system_one_refs`, and fallback behavior.
- `scion message-policy delete <id-or-name>`: Delete a policy.
- `scion message-policy test [id-or-name]`: Test a stored chain policy, or an inline chain (`--steps-file`, `--rule`, `--rule-file`, or `-f`/`--file`), against a sample message. Nothing is stored, and the sample body is never echoed back. **Warning:** when the policy includes judgment steps (`role: judgment` / `dialect: system_one`) without synthetic `sample.step_judgments` (via `-f`/`--file`), this command executes **live** System One provider calls—sending selected sample fields to the configured external provider, potentially incurring provider cost, with no automatic replay or retry—and requires `project.manage_message_policies` (active project owner, project admin, or local Hub admin). Supply `sample.step_judgments` to test without provider requests, token mints, or secret lookups (including with `project.test_message_policies` or in agent mode). Live judgment-step tests enforce upfront per-step project-secret authorization (`403` when `project.read` and `project.secret_read` are missing for `project`/`project_or_hub` named secrets, with zero secret lookups or provider calls) and atomic N-weighted rate limiting of 30/min (burst 30) per caller per project, per Hub replica (`429 rate_limited` with `Retry-After`, zero I/O); CEL-only and all-synthetic tests are not rate-limited. A sample body is required (`--body`, `--body-file <path|->`, or `--file`). Sample flags: `--surface` (default: the policy's first surface, else `agent_to_user`), `--type`, `--has-choices`, `--urgent`, `--attachment-count`, `--sender-id`, `--sender-slug`, `--recipient-kind`, `--recipient-id`, `--recipient-slug`, and `--conv-kind`. Inline or override policy flags: `--name`, `--mode`, repeatable `--policy-surface`, `--on-uncertain`, `--on-failed`, repeatable `--on-failed-reason`, `--reject-reason`, and `--reject-remediation`.
- `scion message-policy decisions [policy-id-or-name]`: List content-free evaluation decisions, which never include the message body (`--policy` as an alternative to the positional argument, `--mode`, `--surface agent_to_user|agent_to_conversation`, `--class pass|violation|uncertain|failed`, `--action admitted|rejected|shadow`, `--limit 1..200`, `--cursor`).

### `scion system-one`

Run standalone System One semantic evaluations against Hub-managed provider instances enabled for the project (requires the `hub.system_one` and `hub.system_one_evaluate` [experiments](/scion/reference/experiments/) on the Hub, project opt-in via project settings, and the `system_one.evaluate` permission). Available in both human and agent modes (and on Windows); in agent mode, agents can evaluate only within their own project.

- `scion system-one evaluate --spec FILE [--input FILE | --text -] [--instance NAME] [--kind KIND] [--project P] [--timeout 3s] [--json]`: Evaluate a System One rule envelope or bare spec against text or JSON input (`POST /api/v1/projects/:id/system-one/evaluations`; see [API Reference — Projects](/scion/reference/api/#projects-apiv1projects)).
  - `--spec <file|->` (required): Path to a JSON or YAML rule envelope or bare System One spec (`-` reads stdin) — for example `{"version":1,"questions":[{"id":"ok","type":"binary","instructions":"Is this ready?"}],"output":{"question":"ok"}}` (see the `scion-system-one` platform skill for full binary, choice, and envelope examples). A bare spec is automatically wrapped in a `system_one` envelope with `inputs` derived from the supplied input fields.
  - `--input <file|->`: Path to a JSON or YAML input document (`{"text": "...", "json": {...}}`, or `-` for stdin). Mutually exclusive with `--text`.
  - `--text <string|->`: Text bound to `input.text`; pass `-` to read from stdin. Mutually exclusive with `--input`.
  - `--instance <name>`: Optional Hub System One instance name. When omitted, the Hub resolves the spec's `binding.instance`, then the project's `systemOneEvaluationDefaultInstance`.
  - `--kind <kind>`: Optional consumer projection kind (`filter`, `route`, `judgment_bool`, `judgment_choice`, or `judgments`; defaults from `spec.output` or `judgments`).
  - `--timeout <duration>`: Optional evaluation timeout (e.g. `3s`), sent as `timeout_ms` and clamped to the Hub's `server.hub.system_one.max_eval_time`.
  - `--json`: Print the exact v1 JSON response on stdout. On a Hub refusal, prints the error envelope JSON on stdout (and prints `Retry-After` to stderr on `429`). Without `--json`, prints a concise summary (class, outcome, per-question answers, elapsed time, and token usage).
  - **Cancellation:** `SIGINT`/`SIGTERM` cancels the in-flight HTTP request with no client retry.
  - **Exit codes:** `0` (`class: "success"`), `2` (`class: "uncertain"`), `3` (`class: "failed"`), `4` (HTTP `400` validation refusal), `5` (HTTP `401`/`403`/`404` not permitted or not enabled), `75` (HTTP `429` rate limited, `Retry-After` printed), `1` (client/transport error or unknown response `v`). Always sends `v: 1` and refuses responses with an unknown `v`.

#### `scion system-one instances`

- `scion system-one instances [--project P] [--json]`: List Hub System One provider instances enabled for standalone evaluation in the project (`GET /api/v1/projects/:id/system-one/evaluation-instances`; see [API Reference — Projects](/scion/reference/api/#projects-apiv1projects)). Available in human and agent modes (and on Windows); requires the same `hub.system_one` and `hub.system_one_evaluate` experiments, `system_one.evaluate` permission, project opt-in, and agent same-project isolation as `evaluate`.
  - `--json`: Print the exact v1 JSON response (`{"v": 1, "instances": [...]}`) on stdout, or the Hub error envelope JSON on refusal. Without `--json`, prints a table (`NAME`, `ADAPTER`, `MODEL`, `DEFAULT`, `PRIMITIVES`, `MAX_QUESTIONS`, `MAX_TOKENS`, `DISTRIBUTION`).
  - **Effective question cap:** `max_questions_per_request` reports the effective single-request question limit (clamped to the portable spec ceiling, e.g. `8`), matching spec validation and the evaluate endpoint. A value of `0` indicates that the instance's capabilities are currently unavailable.
  - **Exit codes:** `0` (success), `5` (HTTP `401`/`403`/`404` not permitted or not enabled), `75` (HTTP `429` rate limited, `Retry-After` printed), `1` (client/transport error or unknown response `v`).

### `scion conversation` (alias: `conv`)

Manages conversations — the surface-agnostic containers for message threads. Running `scion conversation` without a subcommand defaults to `list`. It also works inside Hub-connected agent containers, as does `scion notifications`; this requires a harness image built from this release or later.

Conversations are referenced using one of three forms:

- `conv:<uuid>` (or bare `<uuid>`) — by conversation ID. Accepts a full 36-character UUID or a unique hex prefix of at least 8 hex characters matched against conversations visible to the caller (including archived conversations). When a prefix resolves to an archived conversation, the CLI prints a note to stderr explaining that it is hidden from default `scion conversation list` (use `--include-archived` to list it); unmatched or ambiguous prefixes report the reason or matching candidates and suggest a longer prefix or full UUID.
- `@<agent-name>` — resolves the direct conversation with the named agent.
- `#<thread-name>` — resolves a named group conversation.

**Usage:** `scion conversation [command] [flags]`

- **Commands:**
    - `list` (default): List conversations you participate in. The NAME column shows `DM:<name>` for a direct conversation (the other participant), otherwise the conversation's display name or thread name. Conversation IDs and default-agent IDs are printed in full (never truncated), so any listed ID can be passed directly as `conv:<id>`. When results are truncated by `--limit`, a notice (`Showing N of M conversations; use --limit or --all to see more.`) is written to stderr in both table and `--json` modes.
    - `get <conversation-ref>`: Show conversation details (prints full conversation and default-agent IDs, and prints `Created By:` for linked native group threads).
    - `get-message <conversation-ref> <message-id>`: Retrieve a single message by its ID from a conversation. Authorization is participant-based — only participants of the conversation can retrieve its messages. In text output, each artifact-backed attachment the caller may read follows the message as `Attachment: <name> (<size>, <content type>) scion://attachment/<id>`, with a `published as <artifact ref>` line under it for each artifact published from it; legacy (non-artifact) attachments are listed without a `scion://attachment/<id>` ref (`Attachment: <name> (<size>, <content type>)`). In `--json` output, legacy attachments include `source: "legacy"` and omit `sha256` and `ref` (while artifact-backed attachments omit `source` and include `sha256` and `ref`). With `--save-attachments`, it also downloads artifact-backed attachments (see the flags below).
    - `link <conversation-ref> [<message-id>]`: Print the Hub web permalink for a native conversation (`/chat/dm/<encoded-key>` for direct messages, or `/chat/space/<encoded-project-id>/thread/<encoded-key>` for project group threads), or for a specific message in it (`#msg-<encoded-message-id>`). Resolves the conversation through the Hub as the calling principal (enforcing the same access checks as other conversation commands) and rejects non-native conversations or conversations without a web chat route key. When `<message-id>` is provided, verifies via the Hub that the message belongs to the conversation before printing the link (requires a full 36-character message ID; a truncated prefix fails with a hint to run `scion conversation messages <id> --full`). Prints the URL on a single line in plain output, or a JSON object (`url`, `hubPublicUrl`, optional `projectId`, `conversationId`, `conversationKey`, and optional `messageId`) with `--json`. Available in agent mode and on Windows.
    - `messages <conversation-ref>`: View messages in a conversation. The table's `ATT` column counts each message's attachments (blank when it has none). Messages delivered to the caller while the target harness was busy (`verify: "busy"`) within the last 30 minutes include an advisory `(delivered while busy to <recipient>; may still be queued in harness input)` notice.
    - `create <name>`: Create a new group conversation. The group appears as a thread in the project's web chat space. Names must start with a letter or digit, contain only letters, digits, spaces, `_`, or `-`, and be at most 100 characters (returns `400 Bad Request` otherwise). A name already used in the project returns `409` (name conflict). Pass `--participant <ref>` (repeatable) to add initial participants at creation time: `agent:<ref>` (or `agent:@<ref>`, `@<agent>` with no second `@`) resolves an agent by ID, slug, or name within the project, and `user:<ref>` (or `user:@<ref>`, `<email>`, `@<email>`) resolves a user by ID, email, or handle (display name, hyphenated display-name slug, or email local part); unknown or inaccessible participants are rejected before the conversation is created.
    - `delete [<conversation-ref>...]`: Soft-delete one or more native direct-message or project group conversations for all participants (human-only; requires `hub.conversation_lifecycle`). Prompts for confirmation on a TTY; pass `--yes` (`-y`) to skip the prompt (required non-interactively) and `--json` for JSON output. For bulk cleanup of inactive conversations, pass `--inactive-days <N>` (`1`–`36500`, mutually exclusive with positional references) along with optional `--kind direct|group|all` (default `direct`), `--peer-kind agent|user|any` (default `agent`), the global `--project <ref>` / `-g <ref>` flag (ignored for `--kind direct`; explicitly required on the command line when `--kind` is `group` or `all` — `scion use` context and the current directory do not satisfy it — and resolved by slug, name, UUID, git URL, or linked path), `--exclude-archived`, `--dry-run`, `--limit <N>` (default `100`, max `500`), `--yes`, and `--json`. Bulk mode always prints the preview table in text output; `--yes` skips only the confirmation prompt.
    - `archive [<conversation-ref>...]`: Archive one or more native direct-message or project group conversations (requires `hub.conversation_lifecycle`). Humans may archive their DMs and project group threads; agents may archive only native group threads they created and still participate in (excluding `#general`). Explicit references are idempotent and do not prompt. Bulk mode is human-only: for bulk archiving of inactive conversations, pass `--inactive-days <N>` (`1`–`36500`, mutually exclusive with positional references) along with optional `--kind direct|group|all`, `--peer-kind agent|user|any`, the global `--project <ref>` / `-g <ref>` flag (ignored for `--kind direct`; explicitly required on the command line when `--kind` is `group` or `all` — `scion use` context and the current directory do not satisfy it — and resolved by slug, name, UUID, git URL, or linked path), `--dry-run`, `--limit <N>`, `--yes` (`-y`), and `--json`; bulk archive always prints the preview table with predicted status in text output and prompts for confirmation unless `--yes` is passed.
    - `unarchive <conversation-ref>...`: Unarchive one or more archived native conversations (requires `hub.conversation_lifecycle`). Humans may unarchive their DMs and project group threads; agents may unarchive only native group threads they created and still participate in (excluding `#general`). Idempotent; does not prompt. Pass `--json` for JSON output.
    - `set-default <conversation-ref> <agent-id>`: Set the default agent for a conversation.
    - `participants <conversation-ref>`: List participants in a conversation.
    - `join <conversation-ref> <principal-kind> <principal>`: Add a participant to a conversation. `<principal-kind>` is `user` or `agent`. For `user`, `<principal>` is a user ID, email, or handle (display name, hyphenated display-name slug such as `alice-smith`, or email local part); in a project conversation it must match an active member of the conversation's project, and any other value fails with `400` (a conversation without a project takes only a user ID). For `agent`, it is an agent ID, slug, or name, matched within the conversation's project (a conversation without a project takes only an agent ID); an agent outside the project, deleted, or unknown fails with `404`. A name or handle that matches more than one principal fails with `409`; pass an ID instead. When the resolved ID differs from the input, the command prints it, for example `Added agent my-agent (<agent-id>) to conversation <conversation-id>`.
    - `leave <conversation-ref>`: Leave a conversation.
    - `catch-up <conversation-ref>`: Show recent messages in a conversation.
    - `watch <conversation-ref>`: Wait for new messages in a conversation via server-side long-polling (host-only). See [`scion conversation watch`](#scion-conversation-watch) below.
    - `group <command>`: Manage the project's thread groups. See [`scion conversation group`](#scion-conversation-group) below.
    - `react <conversation-ref> <message-id> <emoji>`: Add an emoji reaction to a live message in a native conversation, or remove your own with `--remove` (requires the [`web.chat_reactions`](/scion/reference/experiments/#server-experiments-with-notes) experiment). `<message-id>` is the full message UUID. `<emoji>` is a glyph or its bare shortcode, without colons, from the 12-emoji set: `👍` (`+1`), `👎` (`-1`), `❤️` (`heart`), `🎉` (`tada`), `😄` (`smile`), `😕` (`confused`), `👀` (`eyes`), `✅` (`white_check_mark`), `❌` (`x`), `🚀` (`rocket`), `🙏` (`pray`), `🛑` (`stop_sign`). Adding a reaction you already have, or removing one you do not have, changes nothing and succeeds. Prints `Reacted <glyph> to message <id>` (or `Already reacted …`, `Removed …`, `No <glyph> reaction to remove …`), naming the emoji by its glyph even when you passed a shortcode, followed by the message's `reactions:` summary line. The Hub assigns no meaning to any emoji. A change also notifies the agents involved in the message; see [Reactions and agents](/scion/hosted/user/messaging/#reactions-and-agents). Available in agent mode and on Windows.
    - `reactions <conversation-ref> <message-id>`: List every reaction on a message: for each emoji, its shortcode, its count (with `(including you)` when you reacted), and every actor with their kind and the time they reacted (requires `web.chat_reactions`). Prints `No reactions.` when there are none. Available in agent mode and on Windows.
- **Reactions in message output:** With `web.chat_reactions` on, `messages`, `catch-up`, `get-message` and [`watch`](#scion-conversation-watch) show each reaction add or removal as its own history entry, in order, rendered as a line such as `[reaction] Alice Smith 👍 (+1) on code-reviewer's message 1a2b3c4d… "Plan: migrate the…"` or `[reaction] Alice Smith removed 👍 (+1) on …`. The reactor and the target's sender are shown by display name for a person and by slug for an agent; the target's sender and the excerpt (up to 60 characters) are left out when the target was deleted. A message that has reactions gets a summary line under it, such as `reactions: 👍 2 (alice, bob) · 👀 1 (code-reviewer)`, naming up to 10 actors per emoji followed by `+N more`; `get-message` shows it as a `REACTIONS` row, a reaction entry as a `REACTION` row, and an edited message's `EDITED AT`. With `--json`, messages carry the `reactions`, `reactionEvent` and `editedAt` fields from the Hub. The notices pushed to agents are not shown.
- **Flags (on `list`):**
    - `--kind <string>`: Filter by kind (`direct`, `group`).
    - `--surface <string>`: Filter by surface (`native`, `discord`, `slack`, etc.).
    - `--project <string>`: Filter by project ID.
    - `--limit <int>`: Maximum number of conversations to show (default `50`). Must be a positive integer; cannot be combined with `--all`.
    - `--all`: Return all matching conversations without a limit. Cannot be combined with `--limit`.
    - `--archived`: Show only archived conversations (requires `hub.conversation_lifecycle`; mutually exclusive with `--include-archived`). On a hub without `hub.conversation_lifecycle`, the filter is ignored and active conversations are listed.
    - `--include-archived`: Include archived conversations alongside active ones (requires `hub.conversation_lifecycle`; mutually exclusive with `--archived`). On a hub without `hub.conversation_lifecycle`, the filter is ignored and active conversations are listed.
    - `--json`: Output in JSON format (`conversations`, `total`, and `truncated`).
- **Flags (on `messages`):**
    - `--limit <int>`: Maximum number of messages to show (default `25`). Must be a positive integer; cannot be combined with `--all`.
    - `--all`: Return all matching messages without a limit. Cannot be combined with `--limit`.
    - `--before <time>`: Show messages before this time (RFC 3339).
    - `--after <time>`: Show messages after this time (RFC 3339).
    - `--json`: Output in JSON format (`items`, `nextCursor`, `totalCount`, and `truncated`).
    - When results are truncated, a notice is written to stderr in both table and `--json` modes.
- **Flags (on `create`):**
    - `--project <string>`: Project ID. Defaults to the Hub-linked project, then the local project. If no project resolves, the Hub falls back to the calling agent's project; a user caller with no project gets `400 projectId is required`.
    - `--group <group>`: File the new conversation into a thread group of the same project: a group ID, or a group name resolved within the project as `scion conversation group` resolves it. The group is checked before the conversation is created, so an unknown or ambiguous group creates nothing.
    - `--participant <ref>`: Add an initial participant when creating the conversation (repeatable). Accepts `agent:<ref>` (or `agent:@<ref>`, `@<agent>`) for an agent ID, slug, or name, and `user:<ref>` (or `user:@<ref>`, `<email>`, `@<email>`) for a user ID, email, or handle (display name, hyphenated display-name slug, or email local part). Invalid syntax fails before calling the Hub, and unknown or inaccessible participants are rejected before the conversation is created.
    - `--json`: Output in JSON format.
- **Flags (on `catch-up`):**
    - `--since <duration>`: Show messages from this duration ago, e.g. `30m`, `2h` (default `1h`).
    - `--limit <int>`: Maximum number of messages to show (default `50`). Must be a positive integer; cannot be combined with `--all`.
    - `--all`: Return all matching messages without a limit. Cannot be combined with `--limit`.
    - `--json`: Output in JSON format (`items`, `nextCursor`, `totalCount`, and `truncated`).
    - When results are truncated, a notice is written to stderr in both table and `--json` modes.
- **Flags (on `get-message`):**
    - `--json`: Output in JSON format.
    - `--body`: Print only the message body to stdout, with no added bytes. Cannot be combined with `--save-attachments`.
    - `--save-attachments <dir>`: Download the message's attachments into `<dir>` (created if missing; an error if it exists and is not a directory). Only attachments stored as artifacts (the `hub.attachment_artifacts` experiment) can be downloaded, from `GET /api/v1/conversations/:id/messages/:messageId/attachments/:attachmentId`. Each file's size and SHA-256 digest are checked against the Hub's record. In file names, every character other than letters, digits, `.`, `_` and `-` becomes `_`; names that collide (ignoring case) get the first 8 characters of the attachment ID inserted before the extension. An attachment already published as an artifact is skipped with a note on stderr naming the artifact (fetch it with `scion artifact get`), a legacy (non-artifact) attachment is skipped with a note on stderr (`skipped <name>: legacy attachment (not downloadable via --save-attachments)`; fetch legacy attachments via `GET /api/v1/chat/attachments/:id`), and one the Hub no longer serves is reported as no longer available. An existing file is not overwritten: the command saves the others and exits with an error. With `--json`, each attachment in the output carries `savedPath`, or `skipped` (`published`, `exists`, or `legacy`).
    - `--attachment <id|name>`: Save only the attachment with this exact ID or name (repeatable). An unmatched value fails before anything is downloaded. Requires `--save-attachments`.
    - `--force`: Overwrite existing files. Requires `--save-attachments`.
    - `--include-published`: Also download attachments that were published as artifacts. Requires `--save-attachments`.
- **Flags (on `react`):**
    - `--remove`: Remove your reaction instead of adding it.
    - `--json`: Output the Hub's response in JSON format (`changed`, `reactions`, `historyMessageId`, and `pushed`, the agents considered for a notice with their delivery state).
- **Flags (on `reactions`):**
    - `--json`: Output in JSON format (`rev` and `items`, each with every actor).

### `scion conversation watch`

Waits for new messages in a conversation using server-side long-polling (`GET /api/v1/conversations/{id}/watch`, gated by [`hub.conversation_watch`](/scion/reference/experiments/#server-experiments-with-notes)). Host-only: removed in agent mode because Scion agents receive push delivery. Available on Windows. See [Receiving Replies from Scion Agents](/scion/hosted/user/receiving-replies/) for a full third-party agent walkthrough and token recipe.

**Usage:** `scion conversation watch <conversation-ref> [flags]`

- **Modes:**
    - **One-shot (`--once`):** Blocks until at least one matching message arrives (returning the available batch up to `--limit`) or `--timeout` elapses, prints the result, and exits. Under `--json`, prints a single compact JSON object matching the HTTP response (`events`, `nextCursor`, `hasMore`, `truncated`, `timedOut`, `retryAfterMs`) — including on timeout (`exit 124`). In plain output, prints `next-cursor: <cursor>` to stderr.
    - **Stream (default, without `--once`):** Loops long-poll requests continuously, advancing the cursor in memory and retrying transient network/5xx/429 errors with jittered backoff. Plain output prints each message as `[<timestamp>] <sender> -> <recipient>` followed by its body and, when the message has reactions, an indented `reactions:` summary line; a reaction entry prints as `[<timestamp>] [reaction] …` (see [Reactions in message output](#scion-conversation-alias-conv)). It writes `next-cursor: <cursor>` to stderr on exit. Under `--json`, emits NDJSON (one compact `Event` object per line, flushed per event) plus a cursor heartbeat line (`{"type":"cursor","nextCursor":"..."}`) when a poll times out empty.
- **Flags:**
    - `--once`: Return as soon as at least one matching message arrives, or on `--timeout`.
    - `--timeout <duration>`: Total time budget (`0` means wait indefinitely). Reaching it exits `124` in `--once` mode and `0` in stream mode.
    - `--cursor <cursor>`: Resume strictly after an opaque cursor returned by a previous watch call (takes precedence over `--after-message` and `--from-start`).
    - `--after-message <id>`: Resume after a specific message ID in the conversation (for example the message you just sent).
    - `--from-start`: With no `--cursor` or `--after-message`, replay retained history from the beginning (`start=beginning`) instead of starting from now (`start=head`).
    - `--filter <string>`: Message filter: `others` (default; excludes caller's own sends), `all` (includes all messages), or `addressed` (for a user, matches messages not sent by you that were sent explicitly to you as `recipient`, or where you have a `message_addressees` row — no production path writes user addressee rows today; body `@`-mentions in group threads do not match, so use `others` for group threads).
    - `--limit <int>`: Maximum number of messages per poll / one-shot result (`1`–`200`, default `50`).
    - `--json` / `--format json`: Machine-readable output (single JSON object in `--once` mode; NDJSON in stream mode).
- **Exit codes:**
    - `0`: At least one message delivered (`--once`), or stream mode ended normally (timeout or `SIGINT`/`SIGTERM`).
    - `124`: `--once` timed out with no matching messages.
    - `3`: Cursor expired (`410 Gone`); restart with `--after-message` or no cursor.
    - `130`: Interrupted (`SIGINT`/`SIGTERM`) in `--once` mode.
    - `1`: Any error (authentication, authorization, invalid flags/cursor, `404` route/experiment off, or exhausted retries).

### `scion conversation group`

Manages a project's **thread groups**: named sets of the project's group conversations (threads), shared by every member of the project, user or agent. A thread is in at most one group, so adding it to another group moves it. Against an older Hub that does not serve thread groups (one with its former thread groups experiment off), every subcommand fails with `this hub does not serve thread groups: upgrade the hub, or turn on its thread groups experiment`.

A `<group>` argument is a group ID, or a group name resolved within the project (`--project <id>`, defaulting to the current project) through the project's group list. Names are compared as the Hub compares them: trimmed and case-insensitive. A name that matches no group is an error. A name that matches more than one group (including an ID that is also another group's name) is an error that lists each match by name and ID; use the group ID then. An ID that is not in the project's list is looked up directly, and the Hub decides whether you can read it. A `<conversation-ref>` takes the same forms as the other `scion conversation` commands.

**Usage:** `scion conversation group [command] [flags]`

- **Commands:**
    - `list`: List the project's thread groups, sorted by name. Text output has the columns `NAME`, `THREADS` (the number of member threads) and `ID`.
    - `get <group>`: Show a thread group and its member threads (name, conversation ID and when it was added).
    - `create <name>`: Create a thread group. A name is 1 to 100 characters after trimming, with no control characters. A name already used in the project, compared case-insensitively, returns `409`. A project can have at most 100 groups (`422`).
    - `rename <group> <new-name>`: Rename a thread group. The name rules of `create` apply.
    - `delete <group>`: Delete a thread group. Its threads become ungrouped; no thread or message is deleted. Asks for confirmation; without a terminal it needs `--yes`. Only users may delete a thread group: the command is not available in agent mode, and the Hub answers `403` to an agent.
    - `add <group> <conversation-ref>`: Add a thread to a thread group, moving it out of any other group of the project. Adding a thread that is already in the group changes nothing. The thread must be a group conversation of the group's project; direct conversations and the project's `#general` thread are refused. A group holds at most 500 threads (`422`).
    - `remove <group> <conversation-ref>`: Remove a thread from a thread group. The thread is not deleted. Removing a thread that is not in the group changes nothing.
- **Flags (on every subcommand):**
    - `--project <string>`: Project ID: the project to list or create groups in, and the project a `<group>` name is resolved in. Defaults to the Hub-linked project, then the local project, as for `scion conversation create`. If no project resolves, the Hub falls back to the calling agent's project; a user caller with no project gets `400 projectId is required`. As on `scion conversation create`, this local flag takes a project ID and replaces the global `-g/--project` for these commands.
- **Flags (on `list`, `get` and `create`):**
    - `--json`: Output in JSON format. `list` prints `{"threadGroups": [...]}`, the Hub's list body; `get` and `create` print one thread group: `id`, `projectId`, `name`, `createdBy`, `createdByKind` (`user` or `agent`), `createdAt`, `updatedAt` and `threads`, where each thread has `conversationId`, `threadId` (the web chat thread ID, empty for a conversation with no web thread), `name`, `addedBy` and `addedAt`. `threads` is always a list, never `null`.
- **Flags (on `delete`):**
    - `-y, --yes`: Answer Yes to the confirmation prompt.

In agent mode (inside agent containers), every subcommand except `delete` is available.

### `scion decisions`

Lists Decisions. In human mode, `list` shows the Decisions in the current project that are waiting on you, or searches the Decisions made. In agent mode, the subcommands list, show, and withdraw the Decisions an agent has asked with `scion message --decisions` or `--decisions-file`, and record answers the agent interpreted from a user's free-text reply. The mode comes from `SCION_CLI_MODE` or `cli.mode`; flags of the other mode are hidden from help and refused with a usage error that names the mode.

Requires the `web.decisions` [experiment](/scion/reference/experiments/) (on by default); while it is off, every subcommand in both agent mode and human mode fails with `decisions need the web.decisions experiment`. The Hub refuses an agent-mode request from a caller that is not an agent with `403 agents_only`, and each agent sees only its own Decisions. See [Decisions](/scion/hosted/user/messaging/#decisions-experimental) for how Decisions are asked and answered.

**Usage:** `scion decisions [command] [flags]`

- **Commands:**
    - `list` (human mode): List the Decisions of the current project from `GET /api/v1/projects/{id}/decisions`, or across every project you are a member of from `GET /api/v1/users/me/decisions` with `--all-projects` (which runs outside a local project directory too).
        - By default (`--waiting`), lists the Decisions waiting on you, one row per open decision, with the columns `KEY`, `VER`, `QUESTION` (cut to 50 characters), `AGENT`, `CONVERSATION` and `AGE` (plus a leading `PROJECT` column with `--all-projects`), followed by `N more waiting on others (use --json for details)` when others must act on some. `--made` lists the answer log instead, newest first, with the columns `WHEN`, `KEY`, `VER`, `QUESTION`, `ANSWER`, `ANSWERED BY` (`you` for your own answers), `PROVENANCE`, `AGENT` and `CONVERSATION` (plus a leading `PROJECT` column with `--all-projects`).
        - Flags: `-q`/`--search <query>` (Decisions [filter query](/scion/reference/filter-queries/#decisions-project-decisions-page): `agent:`, `conversation:`, `by:`, `provenance:`, plus `project:` with `--all-projects`, and free text matching the question, answer, key, asking agent's name or conversation name; up to 512 bytes and 2 to 200 characters of search text; over-limit or invalid queries are rejected before the request (usage error)), `--conversation <name|key>`, `--agent <name|id>`, `--limit <n>` (1 to 200 prompts or answers; default 50), `--all-projects`, and (with `--all-projects`) `--sort project|recent` (defaults to `project` on `--waiting` and `recent` on `--made`; `--made --sort project` shows up to 5 newest answers per project) and `--project <name|slug|id>` to narrow to one member project. With `--made` only: `--answered-by me|<user-id>`, `--provenance direct|interpreted|confirmed|overridden`, `--since` and `--until` (`YYYY-MM-DD` as a UTC day, or RFC3339; the answer time). Filters combine with AND.
        - `--conversation`, `--agent` and (with `--all-projects`) `--project` match the names of the conversations, agents and projects that have Decisions you can read: exactly, ignoring case, with the leading `#` optional on conversations (`release` matches `#release`). A name that matches several prints the matches and exits with status 2. A key or ID is used as given; the key of a conversation you cannot read, or a non-member project ID, lists nothing.
        - On a Hub without Decisions search, `-q`, `--conversation`, `--agent` and (with `--all-projects`) `--project` fail with `this hub does not support decision search`.
    - `list` (agent mode): List your Decisions from `GET /api/v1/agent/decisions`, one row per version, with the columns `KEY`, `VER`, `STATUS`, `QUESTION` (cut to 50 characters), `ANSWER`, `ANSWERED BY`, `PROVENANCE`, `CONVERSATION` and `AGE`. On a `withdrawn` row, `ANSWER` shows `withdrawn <timestamp>` (plus `: <reason>` when a reason was recorded). `PROVENANCE` is `direct` (answered by the user), `interpreted` (recorded by the agent from a reply), `confirmed` or `overridden` (the user answered directly after an interpreted answer, with the same or a different choice), or `-` when there is no answer. With no Decisions to show, prints `No <state> decisions.` (or `No <state> decisions match "<query>".` when `-q`/`--search` is set).
        - Flags: `--pending` (pending Decisions only; the default), `--decided` (answered Decisions that have not been replaced), `--withdrawn` (withdrawn Decisions only), `--all` (pending, decided, replaced and withdrawn versions; pass at most one of the four), `-q`/`--search <text>` (2 to 256 characters; case-insensitive literal substring of the question, the key, or the effective answer's choice label, Other text, or comment). On a Hub without agent decision search, `-q`/`--search` fails with `this hub does not support decision search`; on a Hub without decision withdrawal, `--withdrawn` fails with `this hub does not support withdrawing decisions; update the hub`.
    - `show <key>` (agent mode): Show every version of a decision key: status, the version that replaced it, question, conversation, prompt message ID, when it was created, decided, or withdrawn (with who withdrew it and the optional reason), its choices (ID and label, plus `$other  <label> (free-form)` when Other is enabled), and every answer recorded on it, interpreted and direct, with the choice (and quoted Other text for `$other` answers), provenance, who answered, the surface, the time, any recorded comment (`comment: "..."` on the line below the answer), and, for an interpreted answer, the source message ID. An unknown key fails with `404 decision_not_found`.
    - `record <key> <choice-id> --from <message-id>`: Record the answer the agent interpreted from a user's free-text reply. `<choice-id>` is the choice's `id`, as `show` lists it.
    - `record --from <message-id> <key>=<choice-id>... [--other <key>=<text>...]`: Record 1 to 10 interpreted answers from the same reply in one batch, including free-form Other answers via repeatable `--other <key>=<text>` flags on Decisions that allow Other. The batch is atomic: if any pair is refused, nothing is recorded. Don't mix the two-argument positional form with `<key>=<choice-id>` or `--other`, and don't repeat a key.
    - `withdraw <key>... [--set] [--reason <text>]` (agent mode): Withdraw 1 to 10 pending Decisions asked by the calling agent (`POST /api/v1/agent/decisions/withdraw`). Prints `<key> v<version> withdrawn` (or `<key> v<version> already withdrawn` when repeating a withdrawal; the original reason is kept). All-or-nothing: if any named key does not exist (`decision_not_found`) or already has an answer — direct, or interpreted awaiting confirmation (`already_answered`) — prints one failure line per failed key and exits with status 1 without withdrawing anything. On a Hub without decision withdrawal, fails with `this hub does not support withdrawing decisions; update the hub`.
- **Flags:**
    - `--json` (on every subcommand): Output in JSON format. The global `--format json` does the same.
    - `--from <message-id>` (on `record`, required): The ID of the user's reply that the answer is interpreted from: the `message_id` of the inbound message envelope (see [Inbound Message Type Discrimination](/scion/hosted/user/messaging/#3-inbound-message-type-discrimination)).
    - `--other <key>=<text>` (on `record`, repeatable): Record a free-form Other answer (single-line plain text, 1 to 200 characters) for a Decision that enabled `allow_other`. Cannot be combined with positional `<key> <choice-id>`; combine with `<key>=<choice-id>` pairs for batches.
    - `--set` (on `withdraw`): Also withdraw every other pending Decision of the prompt each named key belongs to; answered siblings (including interpreted answers awaiting confirmation) are skipped.
    - `--reason <text>` (on `withdraw`): Optional plain-text reason why the Decision is no longer needed (at most 500 characters).

`record` resolves each key to its current version. The Hub refuses the record when:

- the source message is not in the decisions' conversation, or the decisions span different conversations (`400 source_wrong_conversation`);
- the source message was written by an agent rather than a user (`400 source_not_user`);
- the source message is not newer than the prompt that asked the decision (`400 source_before_prompt`);
- the reply's author may not post in the conversation, or, in a direct message, is not its participant (`403 source_author_not_allowed`);
- a choice ID is not one of the decision's choices (`400 invalid_choice`);
- a decision is already answered (`409 already_answered`; the error says who answered it and with which choice), has been replaced by a newer version (`409 replaced`), was withdrawn (`409 withdrawn`), or does not exist (`404 decision_not_found`).

On success, `record` prints each key with its version, the recorded label and choice ID. The Hub posts one `decision-response` message in the conversation (for example "*agent* recorded *name*'s answer **Yes** to **D234**, interpreted from their reply"), which is not delivered back to the agent, and marks the decisions decided. Each `record` call is a new request: running it again after it succeeded fails with "already answered".

```bash
scion decisions list                                   # human mode: waiting on you
scion decisions list --all-projects                    # human mode: across your projects
scion decisions list --search release
scion decisions list --made --conversation release --since 2026-11-01
scion decisions list --decided --search release        # agent mode
scion decisions list --withdrawn                       # agent mode
scion decisions list --all --json                      # agent mode
scion decisions show D234
scion decisions record D234 yes --from 5d0c8a2e-7f41-4b8e-9c1a-2f6e0b3d9a17
scion decisions record --from 5d0c8a2e-7f41-4b8e-9c1a-2f6e0b3d9a17 D234=yes 17=b
scion decisions record --from 5d0c8a2e-7f41-4b8e-9c1a-2f6e0b3d9a17 --other region="europe-west4 canary"
scion decisions record --from 5d0c8a2e-7f41-4b8e-9c1a-2f6e0b3d9a17 proceed=1 --other region="europe-west4 canary"
scion decisions withdraw D234 --reason "CI found a regression"
scion decisions withdraw D234 --set --reason "Moving release to Monday"
```

### `scion inbox`

Shows a read-only summary of items waiting on you across your Hub projects: decisions, agents waiting for input, pending secrets, artifact reviews, and unread chat conversations (`GET /api/v1/users/me/inbox/summary`). Prints one summary-of-state prose line per category (with previews beneath it when `--previews > 0`). Runs outside a local project directory and is available on Windows. Human-mode only (absent in agent mode, since the endpoint refuses agent identities and agents already have `scion decisions` and `scion notifications`).

Requires the `web.inbox_dashboard` [experiment](/scion/reference/experiments/) (on by default); while it is off, `scion inbox` fails with `Inbox is not enabled on this hub (experiment web.inbox_dashboard)`. Under user access token (UAT) authentication, the token must hold the `inbox:read` scope; secrets and agent execution requests (`hub.command_requests`) remain session-only and are shown as unavailable with browser links (`/profile/secrets`, `/profile/agent-secrets`, `/profile/agent-executions`), and `waiting` requires `agent:list` (tokens without `agent:list` report `waiting` as unavailable rather than `0`, while tokens with `agent:list` match `GET /api/v1/agents`). Exits `0` on success, including when an individual category reports an error (`!`).

**Usage:** `scion inbox [flags]`

- **Flags:**
    - `--previews <n>`: Maximum number of preview items per category (`0` to `10`, default `3`). Pass `0` for counts only.
    - `--chat <all|dms|mentions>`: Which unread conversations populate chat previews (default `all`). Category counts and breakdown always cover all unread conversations (plus `projects`, `starredMessages` — informational and excluded from the total — and `starredMessagesCapped: 1` when the 500-conversation starred scan budget is hit). For `reviews`, `breakdown` carries `toAddress`, `requested`, optional `drafts` (informational and excluded from the total), and per-clause `toAddressCapped: 1`, `requestedCapped: 1`, or `draftsCapped: 1` when each 500-item scan budget is hit.
    - `--format json` (global flag): Print the Hub API response JSON verbatim.

```bash
scion inbox
scion inbox --previews 5
scion inbox --previews 0
scion inbox --chat mentions
scion inbox --format json
```

### `scion usage`

Shows Track 1 LLM token and API call usage from the Hub usage ledger (`GET /api/v1/projects/{id}/usage`, `/api/v1/me/usage`, `/api/v1/users/{id}/usage`, `/api/v1/usage`, and `/api/v1/agents/{id}/usage`). Requires the `tokenomics.usage_ledger` [experiment](/scion/reference/experiments/) on the Hub. Available in both human and agent CLI modes and on Windows.

By default, `scion usage` scopes to the current project when invoked inside one (or the calling agent's own project in agent mode), and otherwise to your own user usage (`/api/v1/me/usage`). Human output renders a summary header (`Scope`, `Window`, `Status` including `measurement_status` and any `stale` / `unmeasured` agent counts) followed by aligned totals and breakdown tables. Unknown token buckets are shown as `—` (never `0`); partial values (buckets with mixed known and unknown events) are marked with `*`; saturated `int64` sums are marked with `+`.

**Usage:** `scion usage [flags]`

- **Flags:**
    - `--project <slug|id>` (global flag): Query usage for a specific project. Mutually exclusive with `--user`, `--agent`, and `--all`.
    - `--user <id|me>`: Query usage for a user (`me` for your own usage, or a user ID if you have `hub.metrics.read`). Human mode only.
    - `--agent <id|slug>`: Query usage for a single agent (always returns a `by_model` breakdown; `--by` is not supported with `--agent`).
    - `--all`: Query hub-wide usage across all projects (requires `hub.metrics.read`). Human mode only.
    - `--since <window>`: Window start as RFC 3339 timestamp, `YYYY-MM-DD`, or relative duration (for example `7d`, `24h`). Defaults to 30 days.
    - `--until <ts|date>`: Window end as RFC 3339 timestamp or `YYYY-MM-DD`. Defaults to now (DB clock).
    - `--by <dims>`: Comma-separated grouping dimensions (`model`, `harness`, `agent`, `user`, `project`, `day`, `hour`). `day` and `hour` are mutually exclusive; `hour` requires the window to fall within hourly rollup coverage and retention.
    - `--limit <n>`: Maximum number of grouped rows returned (`1` to `500`).
    - `--json` (or global `--format json`): Print the raw Hub API JSON response verbatim.

```bash
scion usage
scion usage --since 7d --by model
scion usage --project my-proj --since 24h --by hour
scion usage --user me --since 30d --by project,day
scion usage --agent my-agent --since 7d
scion usage --all --since 7d --by project
scion usage --since 7d --json
```

### `scion usage budgets`

Shows active operational quotas (`llm_units`, unit `quota_millis`, including weekly UTC pacing), raw-token budgets (`llm_tokens`), and (when `tokenomics.pricing` is also enabled) estimated USD cost budgets (`llm_cost`) with their unit, cap, consumption, state (`ok`, `warn`, or `exhausted`), coverage (`*` indicator and footnotes when a cost budget window contains unpriced or unmetered events, plus **Collecting usage** for forward-only pools awaiting a full window boundary), window, and any override. Requires the `tokenomics.usage_ledger` and `tokenomics.token_budgets` [experiments](/scion/reference/experiments/) on the Hub (plus `tokenomics.operational_quotas` for weighted `llm_units` quotas, weekly siblings, `--context-project`, `--agent`, and `--explain`). By default, it shows the current project's budgets when invoked inside one (or the calling agent's own project in agent mode), and otherwise your own user budgets (`/api/v1/me/usage/budgets`). See [Operational Quotas & Budgets](/scion/hosted/user/operational-quotas/).

**Usage:** `scion usage budgets [flags]`

- **Flags:**
    - `--project <slug|id>` (global flag): Show that project's budgets.
    - `--user <id|me>`: Show a user's budgets (`me` for your own). Human mode only.
    - `--group <id|slug>`: Show a group's pooled budgets. Human mode only.
    - `--agent <id|slug>`: Show operational quota budgets and recent running-agent interventions for an agent ID or slug. Available in both human and agent modes.
    - `--context-project <slug|id>`: Project ID or slug for a personal summary (`/api/v1/me/usage/budgets?context_project_id=`) alongside that project's shared pool and your deduplicated applicable shared team pools, showing the tightest blocking quota for that context. Human mode only; can only be combined with personal budgets (default or `--user me`).
    - `--explain <limit-name>`: Show the revision-grouped weighted contribution breakdown for a visible operational quota row.
    - `--explain-project <slug|id>`: Optional project ID or slug disambiguator for `--explain` (requires `--explain`).
    - `--json` (or global `--format json`): Print the raw Hub API JSON response.
    - At most one of `--project` (or `--global`), `--user`, `--group`, or `--agent` may be given (and `--context-project` pairs only with personal budgets).

`scion usage budgets override <budget-id>` sets or clears a temporary override on a budget, which returns it to `ok` until the override expires without raising the cap. It targets the current project (or `--project`): this needs `project.manage`, and only project and user-in-project budgets of that project can be overridden. `--user` targets a user's budget instead, which only a hub admin may override. The command reads the budget's current version first and retries once if the Hub reports a conflict (`412`).

- **Flags:**
    - `--until <ts|duration>`: When the override ends, as an RFC 3339 timestamp or a positive duration (`30m`, `2h`, `1d`). It may not be later than the end of the budget's window.
    - `--clear`: Clear an active override. Exactly one of `--until` and `--clear` is required.
    - `--user <id|me>`: Override a user's budget (hub admin only). Cannot be combined with `--project`.
    - `--reason <text>`: A reason recorded in the audit log.
    - `--json`: Print the raw Hub API JSON response.
- Not available in agent mode (`scion usage budgets` itself is). Available on Windows.

```bash
scion usage budgets
scion usage budgets --context-project my-proj
scion usage budgets --group platform
scion usage budgets --agent my-agent
scion usage budgets --explain llm_units_per_user_week
scion usage budgets --explain llm_units_per_user_project_week --explain-project my-proj
scion usage budgets override <budget-id> --until 2h --reason "release crunch"
scion usage budgets override <budget-id> --clear --project my-proj
```

### `scion trajectory`

Lists an agent's Track 2 trajectory runs and exports converted sessions in ATIF (Agent Trajectory Interchange Format) through the Hub's trajectory read API. Requires the `tokenomics.trajectory_capture` [experiment](/scion/reference/experiments/) on the Hub and the `project.trajectory.read` permission on the agent's project (held by project owners and admins and by hub admins), using an interactive login or a user access token that carries the `project_trajectory:read` scope (see [Track 2 Raw Trajectory Read Access](/scion/hosted/ha/permissions/#track-2-raw-trajectory-read-access-projecttrajectoryread)). Not available in agent mode: the Hub refuses agent tokens on every trajectory read route. Available on Windows.

The `<agent>` argument is an agent UUID, or an agent name resolved in the current project (or the one named by `--project`).

- `list <agent>`: Lists the agent's runs with harness, conversion status (`converted`, `parse_failed`, `pending`, `no_converter` or `unknown`), parser version, inventory sequence, segment count, raw size and last commit time. With `--run`, lists the converted sessions in that run's latest complete session index instead (session ID, step count, normalize status, parse error count, whether it has ATIF, whether it is a subagent session, and native path), with the run's failure reason when conversion failed.
    - `--run <run-id>`: List the converted sessions of this run.
    - `--limit <n>`: Maximum number of items to return (the Hub caps runs at 100 per page).
    - `--cursor <cursor>`: Continue from the `Next cursor` of a previous listing.
    - `--format <text|json>`: Output format (default `text`).
- `export <agent> --run <run-id>`: Downloads converted ATIF sessions through short-lived signed URLs; the Hub records each download in its audit log. With `--session`, exports one session to `<session-id>.atif.json` / `.atif.json.gz` (ATIF-v1.8) or `<session-id>.atif.jsonl` / `.atif.jsonl.gz` (ATIF-v2.0) in the current directory according to the session's `file_format` and `content_encoding`. Without `--session`, exports every session of the run that has ATIF into the directory `trajectory-<run-id>`, skipping zero-step sessions without ATIF; the run must be `converted`, and the export stops with an error if the run's conversion changes while it is paging through sessions. Files are written with owner-only permissions (owner-only access control lists on Windows), and duplicate file names, including names that differ only in case, get a numeric suffix. Prints one line per exported file, or a JSON summary with `--format json`.
    - `--run <run-id>`: Run to export (required).
    - `--session <session-id>`: Export only this session.
    - `-o, --out <path>`: Output file with `--session` (`-` writes to stdout, which cannot be combined with `--format json`), or output directory for a whole run.
    - `--gunzip`: Decompress gzip-encoded ATIF payloads while exporting.
    - `--format <text|json>`: Summary output format (default `text`).

### `scion logs`

Displays the logs of an agent.

**Usage:** `scion logs <agent-name> [flags]`

- **Flags:**
    - `-n, --tail <lines>`: Number of lines from the end (default 100).

In agent mode, agents can read logs of direct and indirect descendant agents in their own creation lineage. Requests for other same-project agents return `403` (use `scion look` instead), cross-project targets return `404`, and reading logs of an execution container (`shell` harness) requires `agent.attach`.

`--follow` was removed: it only worked for local agents, which were removed with local mode.

### `scion look`

Shows an agent's current terminal output.

**Usage:** `scion look <agent> [flags]`

- **Flags:**
    - `--plain`: Strip ANSI escape sequences from the output.
    - `--full`: Capture the full scrollback history.
    - `-n, --num-lines <n>`: Capture the last `n` lines of scrollback. Cannot be combined with `--full`.

**GCP identity header.** When the Hub has recorded a GCP identity for the agent, `scion look` first prints one line naming it: the metadata mode, the assigned service account and the agent's profile, for example `GCP identity: assign as "Build worker" (profile: gke)`. The account is shown by its registered display name, or by its email when it has no display name or you cannot read the project's service account registrations. `block` and `passthrough` show the mode only. The line goes to stderr, so stdout still carries only the terminal output for scripts that parse it. No line is printed when no identity is recorded or the agent cannot be read.

**Authority notice and capture errors.** In human CLI mode, when the Hub reports the agent's authority state as `orphaned` or `revoked` (see [Orphaned and revoked agents](/scion/hosted/single-node/auth/#orphaned-and-revoked-agents)), `scion look` prints a notice naming the cause on stderr. If `tmux capture-pane` exits non-zero inside the container, `scion look` exits non-zero with the error on stderr instead of writing error text to stdout.

**Suspended agents (saved screen).** When the agent is not running (`409 agent_not_running`) and the [`hub.suspend_screen`](/scion/reference/experiments/#server-experiments-with-notes) experiment is enabled, `scion look` falls back to `GET /api/v1/agents/{id}/screen` (gated on `agent.attach`, identical to live `scion look`). If a screen was captured before the agent's most recent suspend, `scion look` prints a "saved at" banner to stderr and the saved visible pane to stdout (with `--plain` stripping ANSI sequences client-side, and `--full` / `-n` printing the saved visible screen plus a stderr note that scrollback is not available). If no saved screen exists, `scion look` returns the original not-running error with a hint.

### `scion list` (or `ps`)

Lists all agents and their status.

**Usage:** `scion list [flags]`

**Default table and `--wide`.** By default, `scion list` prints a compact 5-column table (`NAME`, `TEMPLATE`, `PHASE`, `LAST ACTIVITY`, `LABELS`), adding `PROJECT` when `--all` is set (or agents span multiple projects) and `DECISIONS` only when at least one listed agent has an open or answered decision. On a narrow interactive terminal (TTY), `LABELS` and then `TEMPLATE` are dropped progressively so rows do not wrap, while `NAME` is never truncated; non-TTY (piped) output never drops columns. Pass `--wide` to display all 11 columns (`NAME`, `TEMPLATE`, `HARNESS-CFG`, `RUNTIME`, `PROJECT`, `BROKER`, `PHASE`, `CONTAINER`, `LAST ACTIVITY`, `DECISIONS`, `LABELS`).

**Status display (`PHASE`, `DECISIONS`, and `LABELS` columns).** In human table output, a suspended agent shows its recorded `suspendReason` (`user`, `self`, `idle`, `stalled`, or `budget_exhausted`) and any retained terminal/idle activity (`completed`, `idle`, or `harness_error`) — for example `suspended (idle)` or `suspended · completed (stalled)` (see [Agent Lifecycle](/scion/local/agent-lifecycle/#suspending-an-agent)). When an agent's Hub authority state is `orphaned` or `revoked`, `scion list` requests `include=authority` and appends `(ORPHANED)` or `(REVOKED)` to its phase (for example `running (ORPHANED)`). The `DECISIONS` column (shown automatically when any listed agent has active decisions, or always with `--wide`) summarizes each agent's active decision prompts (`-`, `1 open`, `2 answered`, or `1 open, 2 answered`); with `--format json`, `decisions` is an object (`{ "state": "open" | "answered", "openCount": <n>, "answeredCount": <n> }`, omitted when no open or answered decisions exist or `web.decisions` is off). The `LABELS` column displays sorted `key=value` pairs (truncated to keep table width compact, or `-` when unlabeled); `--format json` includes the full `labels` map.

**Applied config and GCP identity (`--format json`).** With `--format json`, each agent includes its `ancestry` chain (when recorded), effective `model`, and Hub-level content hashes applied to the agent (`templateContentHash` and `harnessConfigContentHash`, matching the hashes reported by `scion reincarnate --dry-run --json`) when recorded by the Hub. Each agent also carries a `gcpIdentity` object when the Hub has recorded one: `mode` (`block`, `passthrough` or `assign`) and, for `assign`, `serviceAccountId`, `serviceAccountEmail` and `displayName` (the registered display name, omitted when you cannot read the project's service account registrations). The table output has no identity column.

**Tree output (`--format tree` and `--format tree --json`).** Pass `--format tree` to render the parent–child creation hierarchy as an indented compact table (`NAME`, `TEMPLATE`, `PHASE`, `LAST ACTIVITY`, `LABELS`, plus `PROJECT` with `--all`) using Unicode box-drawing connectors (`├──`, `└──`, `│`). Pass `--format tree --json` to emit a nested JSON array where each agent object carries the same fields as `--format json` plus a `"children"` array (`[]` for leaf nodes), while `--format json` and `--json` remain flat. Both tree modes reconstruct the forest client-side from each agent's `ancestry` chain and combine with `--descendants`, `--ancestors`, `--lineage`, attribute filters (matching agents whose parent was excluded are promoted to top-level roots), and `--sort`/`--reverse`/`--time` (ordering roots and siblings within each parent). `--format tree` is supported only on `scion list`.

```bash
scion list --format tree
scion list --descendants=lead --format tree
scion list --lineage=worker --format tree --json
```

`scion list` takes no positional arguments; passing one is an error. To name a reference agent for `--descendants`, `--ancestors`, or `--lineage`, use `=` (for example, `--descendants=foo`, not `--descendants foo`).

- **Flags:**
    - `-a, --all`: Show all agents across all projects (also adds the `PROJECT` column to the default table).
    - `-r, --running`: Filter for active (running) agents.
    - `--wide`: Show all 11 table columns (`NAME`, `TEMPLATE`, `HARNESS-CFG`, `RUNTIME`, `PROJECT`, `BROKER`, `PHASE`, `CONTAINER`, `LAST ACTIVITY`, `DECISIONS`, `LABELS`).
    - `--phase <phase>`, `--activity <activity>`, `--template <name>`, `--label <key=value>` (repeatable): Filter by attribute. Combine with each other using AND. Passing `--activity` without `--phase` matches active or terminal agents with that activity, not suspended rows carrying a retained activity; pass `--phase suspended` together with `--activity` to match suspended rows by retained activity.
    - `--owner <user>`: Filter by owner — a user ID, name, email, or the reserved value `me` (a user whose display name is literally "me" cannot be matched by name; use their ID or email). Owner is the direct creator (`createdBy`), which for an agent-created agent is another **agent**, not the human at the root of the tree — `--owner alice` does not include agents created by alice's agents, and `--owner me` when authenticated with an agent token means "agents I directly created."
    - `--broker <name|id>`: Filter by runtime broker name or ID.
    - `--harness <harness-config name>`: Filter by harness-config name.
    - `--descendants[=<agent>]`: List every agent descended from the reference. With no value, the reference is the calling agent in agent mode, or the calling user otherwise (a user's ID is recorded as the creator in its directly-created agents' ancestry, so this still works).
    - `--ancestors[=<agent>]`: List the agents named in the reference's ancestry chain (entries that name a user rather than an agent are skipped). Same reference-resolution rule as `--descendants`. A user reference has no ancestry, so this returns an empty list when the reference defaults to the calling user.
    - `--lineage[=<agent>]`: List the reference's **creation-tree neighborhood** — the reference's direct parent agent, plus everything created (at any depth) from that parent — bounded to the reference's own project. The exact root rule: it roots at itself when it was created directly by a user, has no recorded parent at all, **or its only recorded parent is an agent you cannot list** (without `--all`, that includes a parent that is merely in a different project — the lookup for a length-one ancestry goes through the current project's endpoint, not the global one). For a deeper ancestry (two or more recorded ancestors), the direct parent is always used as the root even if you cannot see it yourself, so its other children (your siblings) that you *can* see are still listed — this is safe because the ancestry length alone already proves that entry is an agent, not a user. Same reference-resolution rule as `--descendants`. For a user reference (e.g. bare `--lineage` in human mode with no agent to infer), there is no project to bound to, so the result is identical to `--descendants` for that user: every agent they've created, at any depth, across whatever project scope is already in effect. **This is a creation-tree query, not a messaging-permission query** — it does not reflect who the reference agent is allowed to message under its message mode (`scion set-message-mode`), which can be a different and smaller set.
    - `--descendants`, `--ancestors`, and `--lineage` are mutually exclusive with each other. All of the above combine with `--phase`/`--activity`/`--template`/`--label` using AND.
    - Without `--all`, every Hub-mode filter above (including `--descendants`/`--ancestors`/`--lineage`) is scoped to the **current project** — a reference agent's ancestors/descendants/lineage in a different project will not appear. From a human shell, `--all` searches across every project you can see. **When authenticated with an agent token, `--all` cannot be combined with `--descendants`/`--ancestors`/`--lineage`**: an agent token can only list agents in its own project, so the command fails with a clear error instead of silently returning nothing. This is keyed on the credential actually in use, not on CLI mode — running inside an agent container while authenticated as a user (OAuth login, or dev auth against a localhost Hub) is not affected.

### `scion show`

Shows detailed status, configuration, capabilities, and metadata for a single agent.

**Usage:** `scion show <agent> [flags]`

- **Flags:**
    - `--json`: Output in JSON format (equivalent to `--format json`).

**Displayed fields.** Human-readable key/value output includes:
- Identity and scope: agent slug/name, ID, and project.
- Lifecycle state: `Phase` (with exit reason, suspend reason, or provisioned-only status), `Exit Code`, `Suspend Policy`, `Deletion` hold/error state, `Activity` (including prior activity when stalled), `Message` (launch or harness error details), and container status.
- Template and harness: `Template`, `Harness Config`, `Harness` (resolved harness type), `Resume` (`yes`, `no (<reason>)`, `partial (<reason>)`, or `unknown` from `harnessCapabilities`), `Model`, `Image`, and `Generation`.
- Runtime and security: `Broker`, `Runtime`, `Profile`, `Authority` (human CLI mode only; shows cause and principal when `orphaned` or `revoked`), and `GCP Identity` (metadata mode and assigned service account display name or email).
- Metadata: sorted `Labels` (or `(none)`), `Task` summary, and `Created`, `Updated`, and `Last Activity` timestamps.

With `--format json` or `--json`, `scion show` prints the enriched single-agent JSON object (the same schema as an entry in `scion list --format json`, including `model`, `templateContentHash`, `harnessConfigContentHash`, `decisions`, `resolvedHarness`, `harnessCapabilities`, `gcpIdentity`, and in human mode `authority`).

### `scion delete` (or `rm`)

Deletes an agent, removing its container, home directory, and worktree.

You can name several agents. If any of them cannot be deleted, the command exits 1 after
handling the rest. With `--format json` the result object (`"status": "partial"`, with an entry
per agent) is still printed on stdout, and no separate error message is added.

**Usage:** `scion delete <agent-name>... [flags]`

- **Flags:**
    - `-b, --preserve-branch`: Preserve the git branch associated with the worktree (default: deleted).
    - `--stopped`: Delete all agents with stopped containers.
    - `--cleanup-only`: Remove only the agent's local files: its worktree, its agent directory and, unless `--preserve-branch` is given, its git branch. Use it when a delete went through on the Hub but the local cleanup failed. It refuses while the Hub still has the agent (run `scion delete <agent-name>` instead); an agent the Hub no longer has, or has only soft-deleted, is cleaned up. When the Hub cannot be checked (unreachable, or no Hub in use) it refuses unless `--force` is given, which removes the local files without checking. Cannot be combined with `--stopped`. When a Hub delete succeeds but its local cleanup fails, `scion delete` prints the `--cleanup-only` command to retry.
    - `--self`: Allow deleting the current agent. Inside an agent container, if one of the named agents is the agent the CLI runs in, `scion delete` refuses, deletes none of the named agents, and exits 1 with a message that `--self` is required. That agent is matched by name, slug or agent ID within its own project. Deleting the current agent removes its files and branch and ends its session. With `--self` the delete goes ahead as usual; to use it after a refusal, re-run the same command with `--self` added. Other agents are deleted as usual. Outside an agent container `--self` has no effect. Also applies with `--cleanup-only`.
    - `-f, --force`: Remove the agent from the Hub even when its Runtime Broker cannot be reached or cannot resolve it, or when deleting the agent would break the authority chain of live descendant agents. A forced delete is permanent: it skips soft-delete retention, so the agent cannot be restored. Runtime resources on the Runtime Broker (containers, worktrees) may need separate cleanup on that Runtime Broker. `--force` does not override an inconsistent saved placement, and does not purge an agent that is already soft-deleted. Applies to every named agent; it cannot be combined with `--stopped` (name the agents to force-delete instead). When the Runtime Broker holds a different run of the agent than the Hub recorded, `--force` deletes the run it holds and then removes the agent; if the reported run is not a valid run ID, or that delete fails for any reason, including yet another run holding the agent by then (`409 conflict`), the Hub keeps the agent (see [`DELETE /agents/:id`](/scion/reference/api/)).

If the agent's delegation chain still anchors live (non-deleted) descendant agents in the same project, the Hub refuses the delete with `409 agent_has_live_descendants` rather than breaking those descendants' authority chains and token refresh. The CLI lists the affected live descendants (and with `--format json`, adds `"code": "agent_has_live_descendants"`, `"descendants"`, and `"truncated"` when the list is capped) and advises deleting the descendants first or re-running with `scion delete --force <agent-name>`. This check applies to multi-agent deletes and `--stopped` cleanup as well (each affected agent fails individually; `--force` cannot be combined with `--stopped`).

The Hub may answer `202` when teardown is still running (see [`DELETE /agents/:id`](/scion/reference/api/)). The CLI then polls the agent every 2 seconds for up to 180 seconds. It removes the local worktree only after the Hub confirms the delete:
- **Delete failed:** the worktree is kept and the command exits non-zero.
- **Poll timed out or the agent can't be read (for example a `403`):** the worktree and the sync state are kept. The command prints that removal is pending and exits 0.
- With `--format json`, a pending delete reports `"status": "accepted"` and `"worktreeKept": true` (`scion stop --rm` reports `"removalPending": true`).

### `scion sync`

Synchronizes the agent workspace between the host and the container.

**Usage:** `scion sync to|from <agent-name> [flags]` (the direction is required)

The project-level forms (bare `scion sync`, `scion sync push` and `scion sync pull`) and their `--force` flag were removed with the Hub's project WebDAV endpoint (`/api/v1/projects/:id/dav/`, which now returns `404 Not Found`), and exit with a usage error. To move project files, use git, the project's Files tab in the web UI, or the project workspace file API (`/api/v1/projects/:id/workspace/files` and `/api/v1/projects/:id/workspace/archive`).

Broker workspace upload and download transfers use Hub-issued signed URLs backed by remote object storage (GCS or S3): both upload and download fail with `409` (`workspace_download_unsupported`) when the Hub uses local storage, and broker workspace uploads (pulling from an agent) refuse files larger than **5 GiB** with `400`.

- **Flags:**
    - `--dry-run`: Preview changes without syncing.
    - `--exclude <glob>`: Exclude files matching the pattern.

### `scion reset-auth`

Injects a fresh Hub token into a **running** agent's container and signals it to reload, without
restarting the agent. Use this to recover an agent whose token expired and cannot self-refresh
(e.g. after a Hub signing-key rotation). Requires a Hub connection. The same action is available
as a **Reset Auth** button in the web UI. The token is passed to the container over stdin, not on the
command line, so it does not appear in the host's process list.

**Usage:** `scion reset-auth <agent-name>` or `scion reset-auth --all --reissue-scopes [--apply]`

- **Flags:**
    - `--reissue-scopes`: Instead of only refreshing the token, re-issue the agent's role and scopes from
      its delegating agent or user's current authority. The agent's delegation is re-recorded through the
      same checks agent creation applies, scopes the delegator no longer holds are removed, the agent's
      current credentials are revoked, and a running agent receives a new token. Requires a Hub
      super-admin session; the operation is audited. Descendant agents are not changed: re-issue them
      one by one, parents first, or use `--all`.
    - `--dry-run`: With `--reissue-scopes` for one agent, show the change without applying it.
    - `--all`: With `--reissue-scopes`, re-issue every agent on the Hub, parents before
      children within each project. Takes no agent argument. A failure affects only that agent, and
      re-running is safe: agents already re-issued are unchanged. This is a dry run that prints a summary
      unless `--apply` is given.
    - `--apply`: With `--all --reissue-scopes`, apply the re-issue instead of a dry run.

```bash
# Preview, then apply, a re-issue for one agent
scion reset-auth my-agent --reissue-scopes --dry-run
scion reset-auth my-agent --reissue-scopes

# Review the Hub-wide summary first, then apply it
scion reset-auth --all --reissue-scopes
scion reset-auth --all --reissue-scopes --apply
```

- **Flags:**
    - `--reissue-scopes`: Re-issue the agent's role scopes from its delegator's current authority
      instead: the agent's delegation record is re-recorded, its credentials are revoked, and a new
      token is pushed to a running agent. Hub super-admins only; audited.
    - `--dry-run`: With `--reissue-scopes`, show the change without applying it.
    - `--all`: With `--reissue-scopes`, re-issue every agent on the Hub, parents first (no agent
      argument). A dry run unless `--apply` is given.
    - `--apply`: With `--all --reissue-scopes`, apply the re-issue.

See [Reset Auth and Scope Re-issue](/scion/reference/reset-auth/).

### `scion reincarnate`

Migrates an agent to a fresh **generation**: it stops the agent, re-resolves its configuration
against the current template and harness-config catalog (template, image, harness config, model,
env keys), and starts it again with the **same** agent ID and slug. The new generation's first task
is a Hub-built preamble plus the handoff you provide. Requires a Hub connection.

The Hub accepts the request with `202 Accepted` and completes the migration in the background. If
the new generation cannot be provisioned, the Hub restores the previous generation's configuration,
unless a `--harness` home reset has happened or may have happened; see
[Switching harness-config](/scion/local/agent-lifecycle/#switching-harness-config) for recovery.
If you supplied a handoff, the restored configuration's task is that handoff, headed by a note that
the migration failed and the agent remains at its current generation. The next fresh start delivers
it, so the agent is not handed the previous generation's handoff. With no handoff, the previous
task is kept.

While the migration is in progress, messages to the agent are saved to its history rather than
delivered or dropped (the send returns `202` with status `deferred`); scheduled messages fail
instead. The new generation's preamble tells it to catch up with `scion conversation catch-up`.

Run it with no argument inside an agent container to migrate the agent itself (self-migration).
Self-migration requires `--handoff-file`, because there is no one else to describe the work in
progress. When migrating another agent, the handoff is optional. Run
`scion reincarnate --handoff-template` to print the expected handoff sections (role charter,
active work, canonical files, live conversations, child agents, pending waits, and so on); this
flag is local and offline, so it works without a Hub connection and from inside an agent container.

The new generation's preamble names who requested the migration. While a migration is in progress,
the agent's status message reads "migrating to generation N".

An interrupted migration is not resumed. For example, if the Hub restarts in the middle of a
migration, the Hub marks it failed and puts the agent in the `error` phase with the reason in its
status message. For a migration without a home reset, run `scion reincarnate` again with the same
flags: the Hub does not keep a failed migration's patch flags. A migration that had not started yet fails within about 10 minutes with
"reincarnation failed: did not start, so no changes were applied except that any handoff is
carried forward for recovery; run reincarnate again". None of its patch flags are applied. A
migration that had started fails after 30 minutes without progress. The Hub restores the previous
configuration unless the new generation had already been provisioned or a home reset may have happened.
Until the migration fails, a new request for the agent is refused with `409` (`already pending`; if a start or launch is in progress instead, the CLI reports `cannot reincarnate '<agent>' now: a start is in progress for this agent`).

Reincarnation works for agents in clone-per-agent, shared-workspace (shared-plain), and
Hub-managed workspaces. For a shared-workspace agent, the agent record, identity, and shared
checkout are preserved, and sibling agents sharing the checkout are not restarted. Agents in
worktree-per-agent projects are not yet supported; the Hub rejects the request with
`400 Bad Request`. An agent in an empty-per-agent project can be reincarnated on its current
Runtime Broker when it runs on a local-disk runtime (Docker, Podman, or Apple `container`) or when the project uses shared (`nfs`) workspace storage on Kubernetes or a local container runtime: the new
generation reuses the agent's private workspace directory in place, with its content. Reincarnation
never creates or recreates that directory on an in-place reincarnation; if it is missing, or is not a real directory, the
Runtime Broker refuses the reprovision, the reincarnation fails, and the agent stays stopped. On Kubernetes without shared (`nfs`) workspace storage, or on any other runtime without a persistent workspace directory, the Hub rejects the
request with `400 Bad Request`, and a Runtime Broker too old to reuse the workspace gets
`412 Precondition Failed`; in both cases the agent is not stopped, and `--dry-run` reports the same
answer. Reincarnating another agent requires the `agent.lifecycle` permission (the same
as stop, start, and restart); an agent can always reincarnate itself.

**Usage:** `scion reincarnate [agent-name] [flags]`

- **Flags:**
    - `--handoff-file <path>`: File whose content becomes the new generation's first task. Required for self-migration.
    - `--handoff-template`: Print the handoff template and exit. Ignores other flags and arguments, and does not contact the Hub.
    - `--harness <harness-config>`: Select a named harness-config (a single path component) and delete and rebuild the agent home, even if the name is unchanged. Requires the server-layer `hub.reincarnate_harness_switch` experiment (alpha, on by default). Run `--dry-run` first to review the HOME RESET warning; the real request proceeds without a confirmation prompt, and there is no rollback. Cannot combine with `--broker`. See [Switching harness-config](/scion/local/agent-lifecycle/#switching-harness-config) for losses, retained data, dropped settings, credentials, runtime support and recovery.
    - `--dry-run`: Print the resolved plan (old → new template, image, harness config, model, effort/thinking level — rendering canonical shorthand levels `25`/`50`/`75`/`100` as `low`/`medium`/`high`/`max` and other integer levels verbatim — env key names, branch, and under `hub.agent_edit_held`, any `Pending edits` (`pendingApplied`) and `Pending skipped` (`pendingSkipped` with reasons); for legacy agents created before `createInputs` was recorded, any remaining inline env keys other than `SCION_AUTO_EXPOSE_PORTS` and adopted `TZ` are kept as explicit with a warning in the plan) without migrating anything.
    - `--broker <name|id>`: Move the agent to another Runtime Broker (see [Moving to another Runtime Broker](#moving-to-another-runtime-broker) below). Selects the highest state-preserving transfer mode: `export` when both Runtime Brokers mount the same NFS export, `bundle` when [`hub.agent_move_bundle`](/scion/reference/experiments/#server-experiments-with-notes) is enabled and bundle preconditions hold, or `recreate` when `--force` is passed and neither preserving mode applies. The CLI dry-runs the move first and stops if it is refused; add `--dry-run` to only check it.
    - `--force`: With `--broker <name|id>`, allow a forced move that recreates a `clone-per-agent` or `empty-per-agent` workspace on the target (`transferMode: "recreate"`) when neither a shared NFS export nor bundle transfer applies. Passing `--force` never downgrades an eligible `export` or `bundle` move. Without `--dry-run`, the CLI runs the same checks as a dry run first and sends the move only if it is eligible; it does not print the verdict or consequences of an accepted move, so preview them first with `--dry-run --force`.
    - `--service-account <id|email|name>`: Patch the GCP service account of the new generation. Accepts the same forms and gets the same access checks as `scion create`.
    - `--role <role>`: Patch the agent role of the new generation: `none`, `readonly`, `baseline`, or `full`. Gets the same access checks as `scion create`; an agent reincarnating itself can lower its own role but not raise it.
    - `--model <model>`: Patch the model of the new generation. Model aliases are accepted, as with `scion start`.
    - `--harness-auth <method>`: Patch the harness auth method of the new generation: `api-key`, `oauth-token`, `auth-file`, `vertex-ai`, or `bedrock`, validated against the target harness-config. With `--harness`, also accepts `none` to deliberately run without credentials.
    - `--image <image>`, `-i`: Patch the container image of the new generation.
    - `--thinking-level <value>`: Patch the thinking level of the new generation. Accepts the same values as `scion start`: an integer from 0 to 100, or a case-insensitive shorthand: `low` (25), `medium` (50), `high` (75), `max` (100). The Hub receives the integer. Without the flag, the thinking level is not patched. An invalid value fails before contacting the Hub.

**Held edits (`hub.agent_edit_held`).** When `hub.agent_edit_held` is enabled (on by default), reincarnation automatically folds in pending configuration edits saved while the agent was running — including held `agentRole` and `gcp_identity` edits, which are re-authorized against the requester at reincarnation time. Explicit patch flags on `scion reincarnate` take precedence over held values for the same key. The plan output lists folded keys under `Pending edits` (`pendingApplied` in JSON) and any unapplied keys with their reasons under `Pending skipped` (`pendingSkipped`). In the web UI, the agent Edit page offers **Save & Reincarnate**, and the Configuration tab displays a Held-edits card showing current and pending values.

**Patch flags.** `--harness`, `--service-account`, `--role`, `--model`, `--thinking-level`, `--harness-auth`, and
`--image` change that setting on the new generation, and later reincarnations keep the new value.
`--dry-run` shows the old and new value of each patched setting. For a user, patch flags need
permission to update the agent (`agent.update`) as well as `agent.lifecycle`, so a user access token
needs the `agent:update` scope for them; otherwise sign in with `scion hub auth login`. An agent caller, including an agent
patching itself, needs the agent lifecycle permission. `--image` and `--harness` also need `agent.attach` on the agent for every caller, checked
before a dry run is planned, so an agent cannot reincarnate itself with them (an ancestor agent with the full role can). Before a real patched reincarnation the CLI dry-runs
the same request, and stops if the Hub does not apply the patch (upgrade the Hub). Patch flags other than `--harness` combine
with `--broker`: the move's checks judge the patched configuration, for example the patched service
account. When a reincarnation that changed the service account fails and the agent returns to its
previous configuration, the agent's previous service-account assignment returns with it, with the
source recorded for that assignment. If the assignment was changed again while the reincarnation
was in progress, the later assignment stays.

To reincarnate another principal's agent you must be able to delegate the agent's role. The agent
keeps its existing delegator unless you change its role with `--role`; then you become its recorded
delegator (refused with `403` if you descend from the agent, since that would close a delegation
loop). If you are an agent, the agent then depends on your delegation chain, so prefer a user for role
changes on long-lived agents.

One exception repairs agents left without recorded provenance (for example after a hub upgrade) or
whose delegation chain is broken because an ancestor or creator agent was deleted. When a user with
`agent.lifecycle` and delegation rights for the agent's role reincarnates an agent without changing
its role, and either:
- the agent's own delegation edge is missing or has no recorded provenance, or an edge further up
  its chain has no recorded provenance and every edge between it and the agent is accepted on this
  hub, **or**
- the agent's delegation chain is broken (`chain_broken`), or an ancestor or creator agent was
  soft-deleted (`chain_agent_deleted`) or hard-deleted/missing (`chain_ancestor_missing`),

the user becomes the agent's recorded delegator, replacing the broken or unrecorded link with one
rooted at that user. This clears `ceiling_unrecorded` denials (which block service-account
assignment among other actions) and restores standing for agents orphaned by a forced parent delete.
If the agent has an assigned GCP service account, the same reincarnation also records the user as
the source of that assignment, provided the user passes the same access checks as
`scion create --service-account` for the account. If the user does not, the reincarnation repairs
the delegation all the same, the agent keeps its existing assignment, and the plan carries a warning.
The **Reincarnate** button in the web UI does the same. A reincarnation by the agent itself or by
another agent keeps the edge, and so does a user's reincarnation of an agent whose chain is intact
and fully recorded, or whose first problem walking up from the agent is an edge this hub does not
accept (for example one recorded with local development credentials on a hub without dev auth);
recreate such an agent. Direct holds (`agent_held`), held ancestors (`chain_agent_held`), root
admission denials, and delegation loops are not repaired by reincarnation and remain refused.

An agent whose delegator was changed by an earlier reincarnation by another agent (for example, one
that now gets `403` when creating agents) is not repaired by this rule, because its chain is
recorded; recreate it. Two role changes by a signed-in user (for example to `baseline` and back) also
re-point its edge to that user, but recreating is recommended. A caller who cannot delegate the role, for
example a non-admin reincarnating an agent with a privileged role, gets `403` from this authority
check. It runs before the workspace and capability checks (`400`, `412`), so expect the `403` first.

#### Moving to another Runtime Broker

`scion reincarnate <agent> --broker <name|id>` moves the agent to another Runtime Broker, keeping its ID, slug, and generation chain. The Hub chooses the highest state-preserving transfer mode: `export` when both Runtime Brokers mount the same NFS export, `bundle` when [`hub.agent_move_bundle`](/scion/reference/experiments/#server-experiments-with-notes) is enabled and bundle preconditions hold, or `recreate` with `--force` when neither preserving mode applies (passing `--force` never downgrades an eligible `export` or `bundle` move). The full requirements,
permissions, limits, and operator notes are in
[Moving an Agent to Another Runtime Broker](/scion/hosted/ha/multi-broker/#moving-an-agent-to-another-runtime-broker).

The CLI first sends the same request as a dry run. The Hub runs the export eligibility checks first (`runtime_target`, `workspace_mode`, `workspace_storage_reported`, `same_export`, `workspace_on_export`, `workspace_recreatable`, `target_profile`, `target_health`, `access`, `capability`, and `capacity`), then evaluates `bundle` (adding `bundle_experiment`, `workspace_bundleable`, `bundle_storage`, and `bundle_source`) if export failed on a waivable check, and finally `recreate` if `--force` was passed and `bundle` did not apply. The first failing check decides the answer, with `400`, `403`, `409`, `412`, `422`,
`429`, or `503`, and the CLI prints the transfer mode of an eligible move (`export`, `bundle`, or `recreate`), every check (`passed`, `failed`, `not_evaluated`, or `waived`), and the move's `consequences` (`kept`, `carried`, `recreated`, and `lost`). When `bundle` did not apply on a waivable export failure, the CLI prints `bundle transfer unavailable: <reason>`, and when a forced move onto the target would apply, it prints a hint pointing at `--dry-run --force` and `--force`. A refused move
stops there, before anything changes. With `--dry-run` (or `--dry-run --force`) the CLI only prints the verdict and plan.

When the checks pass, the Hub accepts the move with `202 Accepted` and runs it in the background. It
stops the agent on the source, moves its quota to the target, provisions it on the target (in `export` mode the target confirms through its own mount that the workspace is there; in `recreate` mode it refuses with `409 move_target_not_fresh` if an agent or workspace directory already exists on the target, then creates a fresh clone of the project's git remote (the agent's branch if it was pushed) or an empty workspace), starts the new generation with the
preamble and handoff, and then removes the agent's local state from the source. A failure in these
steps does not come back to the CLI, which already has its `202`: the agent goes to the `error`
phase, and its status message gives the reason. A failure after the agent is assigned to the target
and before the new generation is running rolls the move back: the Hub removes the agent's state on the target (in `recreate` mode, only directories marked with that move's reincarnation ID) and leaves the agent stopped on the
source, in the `error` phase, with its previous configuration and workspace, and you can start it
again or retry. If the target's start fails in a way that may have left a container, the agent stays
on the target in the `error` phase instead.

A target you cannot see is reported as not found (`404 runtime_broker_not_found`), and a name that
matches more than one Runtime Broker returns `409 runtime_broker_ambiguous` (use the ID). A target that
is the agent's current Runtime Broker is a plain reincarnation. If the CLI says the Hub does not
support `--broker`, upgrade the Hub.

A self-migration with `--broker` follows the same contract as any self-migration: the CLI prints that
the container will be stopped shortly, and does not set a status such as `blocked`. An agent can move itself
only to a Runtime Broker that already serves its project.

**Runtime Brokers:** `--broker` supports moving agents across `export`, `bundle`, and `recreate` modes (Cloud Run targets require `hub.flat_cloudrun_target`). Target Runtime Brokers must already be explicitly linked to the project via `scion runtime-broker provide` or **Project Settings → Brokers** (`422 runtime_broker_not_linked` otherwise; moves never auto-link a Runtime Broker).

### `scion exec-container`

Inspects, sets, or clears your default [execution container](/scion/glossary/#execution-container) on the Hub. An execution container is an agent running the reserved built-in `shell` harness (`scion start <name> --harness shell`) where you log into CLI tools manually so approved commands can run without exposing those credentials to LLM agents.

Requires a Hub connection with an interactive session or dev credential (user access tokens, personal access tokens, and agent tokens are refused with `403`). Human-mode only (unavailable inside agent containers) and not enabled on Windows in v1. `show` and `set` require the [`hub.exec_containers`](/scion/reference/experiments/#server-experiments-with-notes) experiment; `clear` works even while the experiment is off.

- `scion exec-container show`: Shows your registered execution container, its current state (`ready`, `starting`, `stopped`, `suspended`, or `unavailable`), and whether `$HOME` persists across restarts on its runtime (`homePersistent`), or `Not configured` when none is set.
- `scion exec-container set <agent>`: Resolves `<agent>` locally within the current project (matching exact UUID, then slug, then unambiguous name) and registers it as your default execution container via `PUT /api/v1/users/me/exec-container`. The Hub validates that the target is a non-deleted execution container you can attach to.
- `scion exec-container clear`: Clears your registered execution container (`DELETE /api/v1/users/me/exec-container`). Idempotent.

### `scion live`

Starts an interactive push-to-talk Voice Mode session connected to the Hub (`/api/v1/voice/ws`). Voice turns route through the Hub's configured voice provider (Gemini Live or OpenAI Realtime) and replies arrive in your direct messages. Requires the `hub.voice_mode` [experiment](/scion/reference/experiments/#server-experiments-with-notes) on the target Hub and an authenticated human session (`scion login`). Human-mode only (not available in agent mode, and not available on Windows).

**Usage:** `scion live [flags]`

- **Flags:**
    - `--ws-path <path>`: Hub Voice Mode WebSocket path (default `/api/v1/voice/ws`).
    - `--sample-rate <hz>`: PCM16 audio sample rate in Hz: `16000`, `24000`, or `48000` (default `24000`).
    - `--frame-ms <ms>`: Audio frame duration in milliseconds, `10`–`60` (default `20`).
    - `--credit-window <frames>`: Requested playback credit window in frames, `1`–`64` (default `12`).
    - `--audio-backend <auto|none>`: Audio device backend (`auto` or `none`; default `auto`).
- **Interactive controls:** `Space` / `t` to start push-to-talk or release to send, `s` / `Enter` to stop capture and send, `c` / `Esc` to cancel capture and discard audio, `x` to stop current audio playback, `q` / `Ctrl+C` to quit and release audio devices.

## Configuration & Workspace

### `scion project`

Manages the Scion workspace (Project). `scion projects` is an alias of the group (as is `scion group`), so `scion projects list` and `scion projects use` work too.

- `scion project init` (alias `scion init`): Initialize a new project. By default, creates a `.scion` directory in the root of the current git repository, or a `.scion` marker file in a non-git directory.
    - Flags:
        - `--global`: Initialize the global project in the home directory.
        - `--machine`: Perform full machine-level setup (seeds harness-configs, templates, settings).
        - `--image-registry <string>`: Configure the container image registry path (e.g., `ghcr.io/myorg`).
    - **Container runtime & remote Hubs:** Unless the invocation Hub resolves to a validated remote `https://` Hub (`--hub`, `SCION_HUB_ENDPOINT`/`SCION_HUB_URL`, a directory link, or the current Hub from `scion use`) whose host is either a multi-label DNS name with an alphabetic final label (excluding `localhost`, `*.localhost`, `*.localdomain`, `*.local`, and container host aliases) or a globally routable IP literal, `init` and `init --machine` (or `init --global`) require a supported local container runtime on `PATH` (and `init` requires `~/.scion/` from `scion init --machine`); if none is found, the error points remote-Hub clients to `scion hub add` and `scion use`. Classification is lexical only and does not resolve DNS or `/etc/hosts` (so custom `/etc/hosts` aliases are out of scope). When targeting a remote Hub, `init` and `init --machine` (or `init --global`) skip both the local container-runtime check and the `~/.scion/` prerequisite, and `init --machine` (or `init --global`) skips the `image_registry` prompt and unconfigured note (explicit `--image-registry` and `SCION_IMAGE_REGISTRY` values are still honored).
    - **Note:** If you are in a git repository, add `.scion/agents` to your `.gitignore` to avoid issues with nested git worktrees: `echo ".scion/agents" >> .gitignore`
    - **Hub Integration:** When a hub answers, `init` links the new project to it: without a prompt on the local workstation hub, after a prompt on a remote hub. When no hub is configured or the local server is not running, `init` still succeeds and prints a note pointing at `scion server start`; the project then links on its first hub command.
- `scion project use [project]` (alias `scion use`): Show or select the current project: a project on a Hub that commands target when they run outside a scion project directory. Both names take the same flags. The selection is saved per user in `~/.scion/context.yaml`; flags, environment variables and the project of the current directory take precedence over it. See [Working with Several Hubs](/scion/hosted/user/multiple-hubs/).
    - `scion use`: Show the effective Hub and project, where each comes from (`--hub flag`, `SCION_HUB_ENDPOINT` (or `SCION_HUB_URL`), `directory link`, `current context`; for the project `--project flag`, `directory: <path>`, `current context`, `global project`; or `none`), and how the CLI would authenticate. When the current directory overrides the saved context, a `Saved context (applies outside scion project directories): <hub> / <project>` line follows. If the saved project was selected while its Hub could not confirm it, bare `scion use` labels the project `current context, unverified` and prints a note with how to verify it (and `unverified: true` in `--format json` on the effective and saved project). Reads local state only. With no Hub it prints `No hub selected. Add one with 'scion hub add <name> <url>' or start a local hub with 'scion server start'.` and exits 0. `--format json` prints `effective` (`hub`, `project`, `auth`), `context` and `overridden`.
    - `scion use <project>`: Select a project and the Hub it lives on; that Hub becomes the current Hub. `<project>` is a slug, name, UUID or git URL, as for `--project`. It is looked up in the known-project list first, and on the registered Hubs when it is not known there or with `--refresh` (5 seconds per Hub; with `--hub`, or with `SCION_HUB_ENDPOINT`/`SCION_HUB_URL` set, only that Hub). When a known project is selected on a Hub that has no valid login (or refused the login or did not answer), the command still selects it and exits 0, marks it `(unverified)` in `~/.scion/context.yaml`, and names the Hub URL in the `scion hub auth login --hub <url>` hint; the next confirmed selection clears the mark. When several Hubs have the project, an interactive run asks you to choose; without a terminal, with `--non-interactive` or in agent mode, the command fails with `project '<ref>' exists on several hubs; choose one with --hub:` and one `scion use <ref> --hub <hub>` line per candidate (JSON: `{"error": "ambiguous", "candidates": [...]}`). `--yes` never picks one. When no Hub has it, the error is `project '<ref>' not found on hubs: <hubs>`, or, when some Hubs could not be searched, `project '<ref>' not found on the hubs searched (<hubs>); it may be on the hub that could not be searched (<hub>: not logged in)`, followed by `Log in with: scion hub auth login --hub <hub>` for each Hub you are not logged in to (in a terminal, when exactly one Hub was skipped because you are not logged in to it, you are offered a login). Inside a project directory, the selection is saved and a note says the directory's project takes precedence there.
    - `scion use <project> --hub <hub>`: Select the project on that Hub.
    - `scion use --hub <hub>`: Make `<hub>` (a nickname or URL) the current Hub and restore the project last selected on it. A URL not in the hub list is added with a nickname derived from its host (`local` for the local workstation Hub). No network calls.
    - `scion use --clear`: Forget the current project on the current Hub; the Hub stays current.
    - Flags: `--refresh` (look the project up on the Hubs even if the known-project list has it), `--clear`, `--force` (replace an unreadable `~/.scion/context.yaml`).
    - Not available inside an agent.
- `scion project list` (alias `ls`): List the projects on all registered hubs, each with its hub, merged with the project directories on this machine (a linked directory shows its local path; an unlinked one shows hub `-`). Columns: `CURRENT HUB PROJECT NAME LOCAL PATH LAST USED`; `CURRENT` marks the project selected with `scion use`. By default, fetches the project list of each logged-in hub (or of `--hub`) and updates the known-project list; hubs that are not logged in or do not answer keep their cached rows and are named in one `Warning: not refreshed:` line.
    - Flags: `--hub <hub>` (only that hub's projects; a nickname or URL), `--cached` (show only the cached known-project list without making network calls), `--local` (list the project directories on this machine instead, with their type, agent count, status and workspace path; cannot be combined with `--hub` or `--cached`).
    - Scripts that parse `scion project list` should use `scion project list --local`, which keeps the earlier output, JSON included.
- `scion project export <project>` (experimental: needs the `project.template_bundles` [experiment](/scion/reference/experiments/)): Export a project as a portable template bundle (`.scion-project.tgz` archive, written `0600`) or inspect its exportable items. For projects bound to a Scion Application, `--app-mode` chooses whether to export an application reference (`reference`, default) or inline the application's files (`inline`). See [Project Template Bundles](/scion/hosted/user/project-template-bundles/).
    - Flags: `-o, --output <path>` (default `./<name>-<version>.scion-project.tgz`), `--list` (list exportable and excluded items without downloading), `--include <id>` (repeatable), `--exclude <id>` (repeatable), `--name <string>`, `--version <string>`, `--description <string>`, `--manifest-only` (print only `scion-project.yaml` without creating an archive), `--app-mode <reference|inline>`.
    - Human-mode only (not available in agent mode). Available on Windows.
- `scion project import <file|url>` (experimental: needs the `project.template_bundles` [experiment](/scion/reference/experiments/)): Import a portable project template bundle from a local `.scion-project.tgz` file or a remote URL (for example a GitHub or GitLab bundle directory or an allowlisted archive URL) as a new project (or Hub project template with `--as-template`) on the Hub. Always performs a dry-run preview first to display the import plan (resolved name, slug, source commit for remote SCM URLs, items, conflicts, executable/instruction content, setup checklist, and warnings); for remote SCM URLs, pins both the content digest (`expectedDigest`) and resolved commit SHA (`expectedSourceCommit`) from the dry run on the real import request so the source cannot change between preview and apply.
    - Flags: `--name <string>`, `--slug <string>`, `--as-template` (requires hub `project.clone` permission), `--git-remote <url>`, `--workspace-mode <mode>`, `--include <id>` (repeatable), `--exclude <id>` (repeatable), `--on-conflict <fail|skip|rename>` (default `fail`), `--dry-run`, `-y, --yes`, `--bind-app` (requires `project.applications`; supports local directories on workstation Hubs).
    - Human-mode only (not available in agent mode). Available on Windows.
- `scion project bundle validate <file|dir>`: Validate a `.scion-project.tgz` archive, an unpacked bundle directory, or (with `--source`) a source-mode Scion Application directory completely offline without contacting a Hub. Checks strict YAML decoding, supported `apiVersion`, limits, and either the manifest `files` integrity index (default archive/directory mode, workstation limits) or source-mode tree safety, skill version resolution, and control-plane/data-plane indexing (`--source`, hosted limits plus default data-plane limits). See [Project Template Bundle Manifest (`scion-project.yaml`)](/scion/reference/project-bundle-manifest/).
    - Flags: `--source` (validate a source-mode Scion Application directory instead of a bundle archive; requires a directory path), `--json` / `--format json` (machine-readable summary with `valid`, `path`, `source`, `digest`, `manifest`, and structured `errorCode`/`errorPath` on failure; `--source` mode includes `controlPlaneFileCount`, `dataPlaneFileCount`, and `application`).
    - Available in both human and agent modes, and on Windows.
- `scion project app` (experimental: needs the `project.applications` [experiment](/scion/reference/experiments/)): Inspect and manage the Scion Application bound to the current project. See [Project Template Bundles — Scion Applications](/scion/hosted/user/project-template-bundles/#scion-applications-experimental).
    - `show`: Display the bound application's source kind and URL, ref, pinned commit, snapshot digest, read-only mount path (`/scion-volumes/<mount>`), `PATH` append setting, apply state, revision, latest-version check status (`up to date` or `update available` with check timestamp when available), and snapshot file summary (`--format json` for JSON).
    - `attach <source>`: Late-bind an existing unbound project to a v1alpha2 Scion Application source (remote git URL, or a local directory on workstation Hubs). Previews the attach plan before applying and pins `expectedDigest` and `expectedSourceCommit` from the dry run. Human-mode only; available on Windows.
        - Flags: `--ref <ref>` (git branch, tag, or commit SHA), `--path <subpath>` (sub-directory within the repository containing the application manifest), `--dry-run`, `--acknowledge-executable-content`, `-y, --yes`, `--resolve <item-id>=<action>` (repeatable conflict resolution: `adopt`, `replace`, `keep`, or `rename:<slug>`).
    - `upgrade`: Upgrade the bound application to a newer commit or ref. Previews the diff plan before applying.
        - Flags: `--ref <ref>` (target git branch, tag, or commit SHA; defaults to the binding's tracked ref), `--dry-run`, `--acknowledge-executable-content`, `-y, --yes`, `--resolve <item-id>=<action>` (repeatable conflict resolution, e.g. `template/foo=rename:foo-app`).
    - `rollback`: Roll back the bound application to a retained snapshot.
        - Flags: `--to-digest <digest>` (retained snapshot digest; defaults to the most recent history entry), `--dry-run`, `--acknowledge-executable-content`, `-y, --yes`.
    - `detach`: Detach the bound application from the current project (`-y, --yes` to skip confirmation).
    - `sync`: Re-snapshot a workstation-local Scion Application from disk (`-w, --watch`, `--dry-run`, `-y, --yes`, `--debounce <duration>`, `--poll-interval <duration>`).
- `scion project leave <project>` (experimental: needs the `hub.project_self_leave` [experiment](/scion/reference/experiments/)): Remove your own direct roles on a Hub project (`POST /api/v1/projects/{id}/leave`): owner, admin, member, viewer, or a custom role. `<project>` is required (a name, slug or ID); the current project is never used by default.
    - The command first asks the Hub for a dry run (`dryRun: true`) and prints what leaving changes: the roles removed; whether you keep access through a group or your hub role; your agents in the project (by name and phase) when you keep no access; and how many of your access tokens limited to the project are revoked.
    - When you keep no access and have agents in the project, those agents are stopped and put on hold, and stay on hold if you are added back (see [Agent Suspension When a Member Leaves a Project](/scion/reference/agent-suspension/)). On a terminal you choose: delete them first, keep them on hold, or cancel. With `-y`, or without a terminal, pass `--delete-agents` or `--keep-agents`; without one of them the command exits with a usage error and changes nothing. `--delete-agents` deletes the listed agents one by one before leaving and waits for each delete as `scion delete` does: a delete the Hub has accepted counts only once it is confirmed, and a waiting line is printed on stderr meanwhile. It stops at the first delete that fails, does not take effect, or cannot be confirmed (for example when the wait ends), so the project is not left; the error names the agents already deleted. An agent already gone counts as deleted. When the Hub cannot list all your agents, `--delete-agents` refuses and deletes nothing.
    - With no agents to hold, a terminal asks for confirmation; without a terminal, `-y` is required.
    - The last usable direct owner gets `last_owner` (transfer ownership first), and a member only through a group gets `membership_group_derived` with the groups you can read (leave the group). A non-member and a missing project both get `not a member of <project> (or it doesn't exist)`. A project you can read but hold no direct role on gives `cannot leave <project>: you have no direct role on it`. While `hub.project_self_leave` is off, the command says so (`cannot leave <project>: project self-leave (hub.project_self_leave) is not enabled on this Hub`), and a Hub without the leave route gets `cannot leave <project>: this Hub does not support project leave`. Argument and flag errors (a missing project, both agent flags) are printed with usage, as for other commands, also with `--json`.
    - If the project you leave matches `~/.scion/context.yaml`'s current project on that Hub, the current project selection is cleared.
    - Flags: `--delete-agents`, `--keep-agents` (exclusive), `--dry-run` (print what leaving would change, and change nothing), `--json` (print the Hub's leave result; on any error after the arguments are parsed, `{"error": {"code", "message", "details"}}` on stdout and a non-zero exit, with the code `not_found`, `experiment_disabled`, `unsupported` (a Hub without the leave route), `forbidden` (an access token), `last_owner`, `membership_group_derived`, `usage`, `cancelled`, `agent_delete_refused` or `agent_delete_failed` (its details name the agents deleted and the one that failed), or the Hub's code; when a prompt is shown, the consequences are printed on stderr), `-y, --yes`.
    - Leaving needs an interactive login session: a user access token is refused. The Hub answers `403 forbidden` when the token reaches the leave route, and the command then says a login session is needed; a token that cannot read the project fails at the project lookup instead.
    - Not available in agent mode. Available on Windows.
- `scion project set-remote [project] <new-remote-url>`: Update the git remote URL (and optionally the default branch) for an existing git-backed project on the Hub (`PUT /api/v1/projects/{id}/git-remote`, requires `project.update`). With two arguments, `<project>` can be a name, slug, or ID; with one argument, the active project is targeted. In an interactive terminal (without `--dry-run` or `--yes`), the command first runs a server dry-run to preview remote/transport changes, GitHub App unbind or re-bind impact, multi-provider HTTPS secret matches, SSH host-key pin status, affected agents, and workspace warnings, then prompts for confirmation. See [Updating a project's git remote](/scion/local/workspace/#updating-a-projects-git-remote).
    - Flags: `--default-branch <branch>` (update `scion.dev/default-branch`; pass `""` to reset to implicit `main`), `--dry-run` (preview impact without applying changes or mutating local git config), `--no-reconcile-agents` (leave existing agents' stored clone URLs unchanged instead of reconciling them), `--github-installation-id <id>` (Hub-admin only: atomically bind an active GitHub App installation for the new remote), `--update-local` (after the Hub update succeeds, verify that the current working directory—or `--project <path>`—is a git checkout whose local `.scion` project matches the updated project, then run `git remote set-url origin <new-clone-url>`; refuses non-git or mismatched checkouts without mutating them and prints the manual command), `-y, --yes` (skip confirmation; required when stdin is not a terminal), `--format json` (print `UpdateProjectGitRemoteResponse` JSON).
    - Human-mode only (not available in agent mode). Available on Windows.
- `scion project migrate-workspace` (experimental: needs the `hub.workspace_migration` [experiment](/scion/reference/experiments/#server-experiments-with-notes)): Migrate a Hub-managed `shared-plain` project in place to `clone-per-agent`, preserving the existing workspace unchanged as a read-write shared directory (default: `orig-workspace`, mounted at `/scion-volumes/orig-workspace`). Requires `project.update` on the project (user identities only). By default, runs preflight checks, prints the preflight table, asks for confirmation unless `-y`/`--yes` is passed, starts the migration, and polls until a terminal state is reached (unless `--no-wait` is passed). See [Migrating a shared project to clone per agent](/scion/local/workspace/#migrating-a-shared-project-to-clone-per-agent).
    - Flags: `--to clone-per-agent` (target workspace sharing mode; required unless `--reincarnate-stale` is set), `--git-remote <url>` (Git remote URL; required for non-git projects and must match the existing remote on git shared projects), `--branch <name>` (optional default branch; resolved from remote `HEAD` if omitted), `--preserve-as <name>` (shared directory name for the old workspace; default `orig-workspace`), `--reincarnate none|running|all` (post-commit batch reincarnation scope; defaults to `none` in the CLI, or `running` with `--reincarnate-stale` where only `running` and `all` are accepted), `--reincarnate-stale` (batch-reincarnate running agents still on the old workspace from the latest completed migration; cannot be combined with `--dry-run`, `--to`, `--git-remote`, `--branch`, or `--preserve-as`), `--dry-run` (print the preflight table without migrating), `-y, --yes` (skip confirmation; required when non-interactive or with `--json` / `--format json`), `--no-wait` (return once accepted without polling), `--json` / `--format json`.
    - Exit codes: `0` (completed, accepted with `--no-wait`, or `--dry-run` with no blocking checks), `1` (general error, invalid flags, auth/network failure, or experiment disabled), `2` (preflight blocked), `3` (`completed_with_warnings`; prints `Error Code`, `Error Detail`, any per-agent reincarnation table, and a `--reincarnate-stale` next-step hint when `Error Code` is `reincarnate_requires_user`), `4` (`failed` and rolled back), `5` (`needs_attention`).
    - Not available in agent mode. Available on Windows.
- `scion project prune`: Detect and remove project configurations whose workspace directories no longer exist, or whose recorded workspace is itself a scion `.scion` directory. This stops any running containers associated with orphaned projects before cleaning up. A git project configuration with no agents and no recorded workspace path shows as `unverified` in `scion project list --local` and is never removed.
- `scion project status [project]` (alias `health`): Show agent status for a project from the Hub: counts per lifecycle phase and per activity, a per-agent table (template, harness, phase, activity), and troubleshooting hints for blocked, stalled, or errored agents. Uses the current project when no name is given.
    - Flags: `--all` (report across all projects on the Hub), `--json` (JSON output).
- `scion project git-key`: Manage the project's dedicated Git SSH key and pinned `known_hosts` entries on the Hub (requires the `git.project_ssh_key` experiment; currently used by Hub-side shared-workspace clone and pull only — broker and in-container SSH use are not yet enabled). Private keys are stored as project-scope `internal` secrets (`SCION_GIT_SSH_KEY`) and are never returned by the Hub or printed by the CLI.
    - `show`: Show public metadata (public key, SHA256 fingerprint, key type, version, timestamps, and pinned `known_hosts`). Available in agent mode and on Windows.
    - `generate`: Generate a new ed25519 SSH keypair on the Hub (`--rotate` or `--expected-version` to rotate an existing key). Requires project admin access; not available in agent mode; available on Windows.
    - `set --file <path>`: Upload an unencrypted SSH private key (ed25519, ecdsa p256/p384, or RSA >= 3072 bits; use `-` for stdin; `--rotate` or `--expected-version` to rotate). Requires project admin access; not available in agent mode; available on Windows.
    - `pin-host [known_hosts_line]`: Pin explicit `known_hosts` entries for a single host by argument, `--file <path>`, `--scan <host[:port]>` (scans via the Hub, displays SHA256 fingerprints, and prompts for interactive confirmation; for non-interactive use pass `--yes --fingerprint SHA256:...` to pin only keys matching the expected out-of-band fingerprint — no TOFU), or `--clear` to revert to bundled SaaS host keys. Requires project admin access; not available in agent mode; available on Windows.
    - `remove`: Remove the project's dedicated Git SSH key and pinned `known_hosts` entries. Requires project admin access; not available in agent mode; available on Windows.
- `scion project service-accounts` (alias `sa`): Manage GCP service accounts registered for the project.
    - `add <email>`: Register an existing GCP service account.
        - Flags: `--gcp-project <id>` (required, the GCP project ID), `--name <string>` (display name).
    - `mint`: Create a new service account in the Hub's GCP project (the account ID is prefixed with `scion-`). Flags: `--account-id`, `--name`, `--json`.
    - `list` (alias `ls`): List registered service accounts. The `MAPPED` column shows how many of the project's Kubernetes broker profiles map the account, out of those whose broker reported its mappings (for example `1/2`), or `-` when no profile reported. Flags: `--json`.
    - `show <id|email|name>` (aliases `get`, `describe`, `status`): Show the account as seen from this project, in sections: identity, verification (with its age), mapping per Kubernetes broker profile (`mapped`; `not mapped`, only on a complete, current-version report under 15 minutes old; `unknown` with the reason (report stale, report incomplete, report too old a version, or no stored report); or `not reported`; followed, when the broker reports them, by the Kubernetes service account, namespace and source (`mapped` or `discovered`), an `ambiguous` marker, a `report incomplete` marker with its reason, and the report's age; mappings are owned by the broker and shown read-only), Workload Identity binding (`unknown (not checked)` while `hub.k8s_workload_identity_setup` is off; while it is on, `unknown (not minted by this hub)` for bring-your-own accounts, or `bound` / `not bound` per stored Runtime Broker target with the broker heartbeat age or a stale-target note and the manual `gcloud` command when not bound, cached on the Hub for 60 seconds), the defaults that point at it (project, per-profile, Hub), the agents using it that you may see, and the next step (not verified, not mapped on a named profile, Workload Identity target not bound when `hub.k8s_workload_identity_setup` is on, or nothing missing). The account is resolved as for `scion create --service-account`; use the id or the email for a name that contains `/`. Available in agent mode (the other `project service-accounts` subcommands are not). Flags: `--json`.
    - `verify <id>`: Verify that the Hub can impersonate the service account.
    - `remove <id>` (aliases `rm`, `delete`): Remove a service account registration. The account is not deleted in GCP, and a minted account is kept there. If a project, per-broker or per-profile default points at the account, the Hub refuses. The command then prints what references the account (defaults, agents, broker profiles that map it) and exits non-zero. If the hub default points at it, a hub admin must change that default first. Agents that reference the account do not block removal; they fail at their next start. On success the command prints the defaults it cleared and the cleanup the Hub cannot do: the broker mapping, the Kubernetes ServiceAccount, the IAM bindings, and for a minted account the account in GCP. The report names only agents and projects you can see; others appear as counts. A default in a project you cannot change also blocks removal until an admin of that project changes it. `--json` prints the Hub's result or report instead.
        - Flags: `--force` (clear the project, per-broker and per-profile defaults you may change that point at the account, then remove it; a cleared `assign` default becomes `block`; the hub default is never cleared).
    - `add`, `mint`, `verify` and `list` print the Hub's warnings to stderr, for example a service account that no Kubernetes broker profile of the project maps (see [early warning for unmapped service accounts](/scion/hosted/ha/kubernetes/#gcp-identity-mode-assign-workload-identity-mapping)). Warnings never change the exit status. With `--json`, `add`, `mint` and `verify` also include the warnings in the JSON document as `warnings`; `list --json` prints only the account list.
- `scion project identity default`: Show or change the default GCP identity the Hub gives a new agent when the create request names none. Not available in agent mode.
    - `show`: Print the ladder the Hub walks, in order, with where each rung is set: the request (`--service-account` at create), the per-broker defaults (one line per Runtime Broker, by name and ID), the project default, the hub default (`set`, `not set`, or `unknown` when the Hub cannot tell), and the broker's runtime default (`block`, or `passthrough` on Kubernetes). Accounts are shown by id, with the display name when visible. Flags: `--json`.
    - `set <id|email|name|passthrough|block>`: Set the project default. An account sets the mode to `assign`; `passthrough` or `block` sets that mode and clears the stored account. A bare `assign` is refused, because it needs an account. To name an account whose display name is `passthrough`, `block` or `assign`, use its id or email.
        - Flags: `--broker <name|slug|id>` (set the default account for agents on that [Runtime Broker](/scion/hosted/ha/permissions/#per-broker-default-service-accounts) instead; the value must be an account, and other brokers' entries are kept; an unknown or ambiguous broker reference is refused before anything is written). Per-broker writes read the stored map and write it back whole, and the Hub has no conditional write, so writes by two people changing the same map at the same time are subject to last-writer-wins.
    - `unset`: Clear the project default (mode and account), so new agents fall through to the hub default.
        - Flags: `--broker <name|slug|id>` (remove only that broker's default account; a stored broker ID also works for a Runtime Broker that has since been deleted), `--profile <name>` (remove only that profile's default account).
    - An account may be named by id, email or display name. The Hub resolves it as for `scion create --service-account`, and the command stores the account id, so the default keeps working after a rename. A reference that matches more than one account (the error lists the candidate ids and scopes) or none is refused before anything is written. Each write sends only the identity fields it changes, so every other project setting keeps its stored value. The Hub checks the account as for any project default: it must be available in the project and verified. Changing a default needs the `project.update` permission (the `project-owner` and `project-admin` roles); on a 403 the command prints the Hub's message and the role needed. `set` and `unset` print the stored identity defaults after the write (`--json` for JSON).
- `scion project github`: Inspect and manage the current project's [GitHub App](/scion/hosted/single-node/github-app/) connection on the Hub. Every subcommand acts on the project the CLI resolves (see project resolution above) and takes the root `--format json` flag.
    - `status`: Show the project's repository (owner and repository on the configured GitHub host), whether the Hub has a GitHub App configured, the installation the project is associated with, whether that association is authorized and on what basis (`admin_binding`, with who bound it and when; `creator_push`, write allowed; `creator_pull`, read-only), the stored GitHub App status, and the token permissions table described under `permissions` (`GET /api/v1/projects/{id}/github`). Available in agent mode.
    - `bind`: Bind a GitHub App installation to the project as a hub administrator (`PUT /api/v1/projects/{id}/github-installation`; needs project update access and `hub.github_app.update`). Without `--installation`, the command lists the Hub's active installations and picks the one whose account matches the owner of the project's git remote; it fails when the remote is not on the configured GitHub host, when no installation matches, or when more than one matches (the error lists the candidates). Human-mode only (not available in agent mode).
        - Flags: `--installation <id>` (the installation ID to bind).
    - `unbind`: Remove the project's installation association and any hub-admin binding (`DELETE /api/v1/projects/{id}/github-installation`; needs project update access). Human-mode only (not available in agent mode).
    - `permissions`: Show the project's GitHub App token permissions: the mode (custom or default), and for each of `contents`, `pull_requests`, `issues`, `checks`, `actions`, `workflows` and `metadata`, the requested level, the App's grant, the effective level, and a note when the grant caps the request. Available in agent mode (read-only).
        - `set <permission=level>...`: Replace the permissions with a custom set (`PUT /api/v1/projects/{id}/github-permissions`). Each key is one of the seven above and each level is `none`, `read` or `write` (only `none` or `write` for `workflows`, which GitHub defines only at the write level); keys you leave out are `none`, and at least one key must be `read` or `write`. Human-mode only (not available in agent mode).
        - `reset`: Return to the default permissions, capped to what the App was granted (`DELETE /api/v1/projects/{id}/github-permissions`). Human-mode only (not available in agent mode).
    - `repos`: Manage the extra read-only repositories (up to 20 sibling repositories in the same installation) that the project's agents may clone and fetch and that Hub-side `gh://` skills may resolve from. Needs the `hub.github_extra_repos` [experiment](/scion/reference/experiments/) (the write routes answer `404` while it is off) and is governed by [`server.github_app.extra_repos_policy`](/scion/reference/admin-settings/#github-app-extra-repositories-policy).
        - `list` (also the default with no subcommand): Available in agent mode.
        - `add <owner/repo>...`, `remove <owner/repo>...`: Read the current list and save the changed list with its version (`expected_version`), so a change saved by someone else in between makes the save fail instead of being lost. Human-mode only (not available in agent mode).
    - Summary of agent-mode availability: only the read-only subcommands (`status`, `permissions`, `repos`, and `repos list`) are available in agent mode; all mutating subcommands (`bind`, `unbind`, `permissions set`, `permissions reset`, `repos add`, `repos remove`) are human-mode only. Available on Windows.
- `scion project settings`: View and change the project's settings on the Hub (`/api/v1/projects/{id}/settings`): the defaults the Hub applies to agents created in the project (template, per-template overrides via `templateOverrides`, harness config and auth, model, thinking level, active profile, limits, resources, agent roles, telemetry, auto-expose ports, and the default GCP identity). Keys are the API names (`defaultTemplate`), matched in any letter case, or the same in snake_case or kebab-case (`default_template`, `default-template`). With a user access token, `get` needs `project:read` and `set`/`unset` need `project:read` and `project:update`, on a project or hub boundary (or a login with access to the project).
    - `get [key]`: List every setting with its value (`-` when not set), or print one key (dotted keys below `defaultResources`, such as `defaultResources.limits.cpu`, and below `templateOverrides`, such as `templateOverrides.developer` or `templateOverrides.developer.model`, work too). `--resolved` shows, for each setting, the value the project stores and whether the Hub has a default for it (`present`, `absent` or `unknown`).
    - `set <key> <value> [<key> <value> ...]`: Change settings in one save; only the keys given change. Values are read by the setting's type: text, a whole number or `true`/`false`. For `defaultMaxTurns` and `defaultMaxModelCalls`, `0` or `unlimited` means no limit. `defaultResources` takes a YAML or JSON object, or one of its keys (`defaultResources.limits.memory 8Gi`), which changes that part and saves the whole value. `templateOverrides` (when the `hub.project_template_overrides` [experiment](/scion/reference/experiments/) is enabled) takes a full YAML/JSON map, a single template entry (`templateOverrides.developer '{harnessConfig: antigravity, model: large}'`), or an individual field (`templateOverrides.developer.harnessConfig antigravity`, `templateOverrides.developer.model large`, `templateOverrides.developer.thinkingLevel 75`). In text output, the Hub's warnings are printed after the save, on stderr.
    - `unset <key> [<key> ...]`: Clear settings, so agents get the Hub's default (or the built-in one). A key below `defaultResources` removes that part and keeps the rest. A key below `templateOverrides` (`templateOverrides.developer` or `templateOverrides.developer.model`) removes that template entry or field (pruning the entry if no fields remain), and `unset templateOverrides` clears the entire map.
    - The default GCP identity uses the key `defaultGCPIdentity`, with the same values, `--broker` and `--profile` flags and checks as `scion project identity default set/unset`.
    - With `--format json` or `--format yaml`, `get` without a key (and `get --resolved`) prints the Hub's response as received, including members this version of the CLI does not know. `get <key>` prints that value as the CLI reads it, and `set` and `unset` print the Hub's save result as the CLI reads it: the stored settings, plus a `warnings` list in JSON/YAML.
    - Keys the Hub does not store for a project (`bucket`, `runtimes`, `harnesses`, `profiles`) and unknown keys, including unknown keys below `defaultResources` or `templateOverrides` or inside their object values, are refused before anything is sent; an unknown key gets a suggestion.
    - Partial updates to `defaultResources` or `templateOverrides` read the current settings (including `revision`) and save with optimistic compare-and-set (`expected_revision`), so a concurrent edit fails with a conflict error instead of silently overwriting sibling entries.
    - For agents created through the Hub, the project's Hub settings decide the defaults (`scion project settings set defaultTemplate ...`). For the template, a create request with no `--template` gets the project setting, then the Hub default, then the Hub's `default` template; the `default_template` key in a local settings file is used by the Runtime Broker only when none of these resolves. Likewise a local `active_profile` applies only when neither the request nor the project names a profile.
    - None of these commands is available in agent mode. An agent reads its project's settings with an access token against the Hub API.
- `scion project reconnect <new-workspace-path>`: Reconnect a moved workspace to its externalized project configuration. This fixes projects that show as "orphaned" after being relocated.
- `scion project skills`: Manage auto-injected skills for the project.
    - `list [project]` (alias `ls`): List auto-injected skills configured for the current project (or a specified project).
    - `add [project] <uri>`: Add a skill URI to the project's auto-injected list.
        - Flags: `--as <alias>` (alias under which to mount the skill), `--optional` (continue provisioning if resolution fails), `--from-directory <url>` (discover and batch-add all skills from a GitHub repository directory).
    - `remove [project] <id|uri>` (aliases `rm`, `delete`): Remove an auto-injected skill entry from the project by its ID or full URI.
- `scion project system-one`: View and manage the Hub System One provider instances allowed for a project (`/api/v1/projects/{id}/system-one/instances[/{name}]`). Experimental: returns `404` while the `hub.system_one` [experiment](/scion/reference/experiments/) is off. Every project's allowlist is empty by default on both hosted and workstation hubs (no wildcard or implicit-allow path). Hidden in agent mode; enabled on Windows.
    - Subcommands: `list` (alias `get`), `add <instance-name>`, `remove <instance-name>` (alias `rm`), and `set [instance-name...]` (pass `--clear` with no arguments to empty the allowlist).
    - Flags: `--project <id>` (Project ID; defaults to the linked project ID), `--format json`.
    - Permissions: reading (`list`) requires `project.read` (or a scoped UAT with `project:manage_system_one_instances` held by an active project owner or admin); mutating (`add`, `remove`, `set`) requires an active project owner, project administrator, or unscoped Hub administrator (or a project/hub-boundary UAT carrying `project:manage_system_one_instances` minted by an active project owner or admin). Adding or setting an unknown Hub instance returns `422 unknown_instance`; deleting a Hub instance atomically prunes it from all project allowlists.
- `scion project hook` (alias `psh`): Manage project-scoped pre-start hooks. These shell scripts run inside the container during agent initialization, and abort agent startup on failure.
    - `list [project]` (alias `ls`): List pre-start hooks for a project.
    - `show <id-or-slug> [project]`: Show details and script content of a pre-start hook.
    - `create [project]`: Create a new hook (archives the current active hook).
        - Flags: `--name` (required, human-readable name), `--script` (required, path to shell script, or `-` for stdin), `--slug` (url-safe identifier), `--description` (optional description).
    - `update <id-or-slug> [project]`: Update an existing pre-start hook.
        - Flags: `--name`, `--script`, `--description`.
    - `activate <id-or-slug> [project]`: Mark an archived hook as active (archives any currently active hook).
    - `delete <id-or-slug> [project]` (alias `rm`, `remove`): Delete an archived hook. Active hooks cannot be deleted.
- `scion project messaging`: Manage cross-project messaging policy for a project.
    - `set [project]`: Set the inbound messaging policy.
        - Flags: `--policy <string>` (one of `none`, `members`, `all`), `--revision <int>` (required, optimistic concurrency revision).
    - `get [project]`: Show the current messaging policy and revision.
- `scion project visitors`: Grant users of a trusted issuer visitor access to a project by email or by email domain (experimental: needs the `federation.project_visitors` experiment, an issuer with `allow_visitor_grants`, project owner or admin or hub admin, and an interactive session; granting and extending also need the `project-visitor` permissions on the project). Not available in agent mode.
    - `list`: List the project's visitors with email, issuer, status (`pending` until the visitor's first request, then `active`, or `suspended`; marked `(issuer not accepted)` while the Hub does not accept visitors from that issuer), source (`email`, or the domain of the visitor rule that added them) and expiry, then the visitor rules with how many visitors each has added. `--json` prints `{"visitors": [...], "rules": [...]}`.
        - Flags: `--json`.
    - `add`: Grant visitor access by email, or with `--domain` add a visitor rule: every user of the issuer whose verified email is in exactly that domain (no subdomains) becomes a visitor on their first request. A rule replaces an expired or not yet started grant by email, never an active one; a person who is a visitor through a rule is granted by email only after `remove`.
        - Flags: `--issuer <url>` (required, a trusted issuer URL), `--email <email>` or `--domain <domain>` (exactly one), `--expires <duration>` (optional, for example `30d`), `--json`.
    - `remove <email or id>` or `remove --domain <domain>`: Revoke a visitor's access (the next request is refused; a visitor a rule added is not added again by that rule), or remove a visitor rule and every visitor it added (a rule can also be named by the rule ID `list` shows). Visitors granted by email keep their access when a rule is removed.
        - Flags: `--issuer <url>` (when the email is a visitor, or the domain has rules, from more than one issuer), `--domain <domain>`.
    - `extend <email or id>`: Set a new expiry.
        - Flags: `--expires <duration>` (required), `--issuer <url>`, `--json`.
    - Flags: `--project <id or slug>`.

### `scion service-accounts`

Manage GCP service accounts at an explicit scope: the current project's accounts by default, or hub-scoped accounts with `--global`. Subcommands: `list`, `show <id>`, `verify <id>`, `add <email>`, and `remove <id>`.

- `remove <id>` (aliases `rm`, `delete`): Remove a registration, with the same impact report, refusal and `--force` behaviour as [`scion project service-accounts remove`](#scion-project). Any project's default can block removal of a hub-scoped account. `--force` clears those defaults but never the hub default.

### `scion user`

Manages per-user Hub settings.

- `scion user skills`: Manage auto-injected skills for your user across all projects.
    - `list` (alias `ls`): List your personal auto-injected skills.
    - `add <uri>`: Add a skill URI to your personal auto-injected list.
        - Flags: `--as <alias>` (alias under which to mount the skill), `--optional` (continue provisioning if resolution fails), `--from-directory <url>` (discover and batch-add all skills from a GitHub repository directory).
    - `remove <id|uri>` (aliases `rm`, `delete`): Remove an auto-injected skill entry from your personal list by its ID or full URI.
    - Changing your injected skills with a user access token requires the `user_skill_injection:update` scope on the token.

### `scion secret`

Manages secrets from the host or within an agent container. Inside an agent container, `scion secret get`, `scion secret list`, `scion secret set`, and `scion secret request` are available in agent mode (replacing `sciontool secret get`, `sciontool secret list`, and `sciontool secret set`, which now print a message pointing to the `scion` commands and exit `1`). Agents delete agent-scoped secrets with `sciontool secret delete --scope agent`.

Unlike `scion hub secret` (which supports managing secrets at any scope: user, hub, project, broker, or agent), `scion secret` is streamlined for project-scoped secrets on the host and project, user (pending approval), or agent secrets inside an agent container.

- `scion secret set KEY VALUE`: Store a secret in the Hub.
    - If `VALUE` is `-`, the secret value is read from stdin (up to 64 KiB) so it stays out of process listings; for non-file types, a single trailing `\r\n` or `\n` is trimmed.
    - If `VALUE` starts with `@`, the remainder is treated as a file path. The file contents are read and base64-encoded, and `--type` defaults to `file`.
    - Flags:
        - `--scope <project|user|agent>`: Secret scope. Defaults to `project`. Inside an agent container, `--scope agent` stores a secret private to the calling agent (requires the `hub.agent_secrets` [experiment](/scion/reference/experiments/)), and `--scope user` creates a pending user-scope secret that awaits the originating user's approval in Scion.
        - `--type <string>`: Secret type: `environment` (default), `file`, or `on_demand` (`on_demand` is allowed at `project` and `agent` scope only and cannot be combined with `--target`).
        - `--target <string>`: Injection target path (defaults to key for env, required for file-type secrets; not supported for `on_demand`).
        - `--force`: Overwrite an existing secret (ignored for `--scope user`).
        - `--allow-progeny`: Allow progeny agents to inherit this secret (`--scope user` only; defaults to `true` when `--scope user` is specified inside an agent container).
- `scion secret get KEY`: Print the metadata of a secret (key, scope, type, target, version, timestamps). Inside an agent container (with `hub.agent_secrets` enabled), lookups check `agent` scope first, then `project` scope.
    - Flags:
        - `--value`: Print the decoded value instead. It is written to stdout as-is, with no added newline or labels, so `$(scion secret get --value API_KEY)` works inline. Reading a value requires an agent's hub identity, so it works only inside an agent container; elsewhere the command fails with a message saying so. Cannot be combined with `--metadata` or `--format json`.
        - `--metadata`: Print the metadata (the default).
        - `--scope <agent|project>`: Look the key up only in that scope. Inside an agent container, the default (no `--scope`) checks the agent's own agent-scoped secrets first, then project scope, when the `hub.agent_secrets` [experiment](/scion/reference/experiments/) is on; with it off, only project scope is used. `--scope agent` needs an agent's hub identity.
    - With `--format json`, prints the metadata object. The value is never included in JSON output.
- `scion secret list`: List metadata (key, type, version, updated time) for all project-scoped secrets on the host, or agent and project secrets inside an agent container. Secret values are never returned. With `--format json`, prints the same list shape as `scion hub secret list` on the host or project path, and the agent secret route's shape inside an agent container when `hub.agent_secrets` is on (otherwise the project list shape).
    - Flags:
        - `--scope <agent|project|all>`: Inside an agent container with the `hub.agent_secrets` [experiment](/scion/reference/experiments/) on, the list (default `all`) covers the agent's own agent-scoped secrets and the project's secrets, with `KEY`, `SCOPE`, `TYPE` and `TARGET` columns. `--scope project` (or the experiment being off) prints the project-scoped list described above.
- `scion secret request`: List or withdraw secret requests made by this agent (agent mode only; requires `hub.agent_secrets`). See [Secret Requests](/scion/hosted/user/secrets/#secret-requests-agent-asks-human-supplies).
    - `list [--pending | --fulfilled | --withdrawn | --dismissed | --expired | --all] [--json]`: List this agent's secret requests (default: `--pending`). Values are never included.
    - `withdraw <key>... [--set] [--reason <text>] [--json]`: Withdraw one or more pending secret requests (all-or-nothing; `--set` also withdraws every other pending key on each named key's card; `--reason` up to 500 characters; repeating on an already-withdrawn key is an idempotent no-op).

### `scion clean`

Removes the scion project configuration from the current project or global location.

**Usage:** `scion clean [flags]`

- **Flags:**
    - `--skip-hub-check`: Skip Hub connectivity check before removing.

In a git repository, `scion clean` removes the repository's `.scion` but leaves the project's external configuration under `~/.scion`. Once that configuration has no agent directories left (delete the agents first with `scion delete`), it shows as orphaned in `scion project list --local` and `scion project prune` removes it. A configuration that still holds agent directories is never pruned. The `.gitignore` entries that scion added are left in place.

### `scion config`

View and modify configuration settings.

- `list`: List all effective settings and where each comes from.
- `get <key>`: Get a specific configuration value (`--source` adds where it comes from).
- `set <key> <value>`: Set a configuration value.
    - In a project linked to a Hub, `default_template` and `active_profile` do not decide the defaults of agents created through the Hub; the project's Hub settings do (`scion project settings`). The local keys are only a fallback used by the Runtime Broker when the Hub provides none.
- `unset <key>`: Remove a setting so it takes its value from the layer below.
- `validate`: Validate settings files against the schema.
- `migrate`: Migrate configuration to the latest versioned format.
- `dir`: Print the path to the active configuration directory.
- `hub`: Manage Hub-level configuration settings documents (human-mode only on all platforms; requires a Hub admin login session; supports `--format json|yaml`):
    - `maintenance`: View and update Hub maintenance (admin) mode state and banner message:
        - `get` (alias `status`): Show current Hub maintenance mode state and banner message.
        - `on [--message <text> | --clear-message]`: Enable Hub maintenance mode.
        - `off [--message <text> | --clear-message]`: Disable Hub maintenance mode.
        - `set [--enabled[=true|false]] [--message <text> | --clear-message]`: Update maintenance mode state and/or banner message (at least one flag required; `--message` and `--clear-message` are mutually exclusive; omitted fields keep their current Hub values).
    - `skills`: Manage Hub-level injected skills (`system` read-only platform skills and `user_defined` admin-managed skills; Hub-scope skills have lowest precedence: `template > project > user > hub`):
        - `list` (alias `ls`): List `system` and `user_defined` Hub injected skills.
        - `add <uri> [--as <alias>] [--optional]`: Add a skill to the `user_defined` list (`--optional` prevents provisioning failure if the skill cannot be resolved).
        - `remove <uri>` (aliases `rm`, `delete`): Remove a skill from the `user_defined` list (cannot remove read-only `system` skills).
        - `set [uri ...] | --file <path|-> | --clear`: Replace the entire `user_defined` list atomically while preserving `system` skills (`--file` accepts a YAML/JSON list of skill references or an object with a `user_defined` key, or `-` for stdin; `--clear` empties the list).

`config list` shows every key `config set` accepts, the hub transport settings
(`hub.transport.mode`, `hub.transport.audience`) and each hub connection's endpoint
(`hub_connections.<name>.endpoint`), with the effective value and its source: `default`
(the embedded defaults), `global <file>`, `project <file>`, `env <VARIABLE>` or
`project-id file <file>` (for `hub.endpoint`, see below). A setting with no value shows
`<unset>`. `config get <key>` reads the same settings and gives the same value and source. The value of a
credential-like key (for example `hub.brokerToken`) is masked in both. With
`--format json`, `config list` prints an object keyed by setting
(`{"<key>": {"value": "...", "source": "..."}}`) and `config get` prints
`{"key": "...", "value": "...", "source": "..."}`.

`config get` supports those keys (including `cli.mode`) plus dotted paths into a named
entry of the `profiles` or `runtimes` maps: `profiles.<name>.<field>` and `runtimes.<name>.<field>`, where `<field>` is one of
that entry's scalar settings named by its `settings.yaml` key (e.g.
`profiles.local.runtime`, `runtimes.kubernetes.namespace`). Within a profiles/runtimes
entry, structured fields (maps, lists, nested objects — e.g. `env`, `volumes`,
`secrets`, `harness_overrides`) and credential-like field names are not supported and
return an error rather than a partial, reformatted, or unmasked value.
`harness_configs.<name>.<field>` is not supported: harness configs are normally
resolved from on-disk harness-config directories, not merged into `settings.yaml`;
use `scion harness-config` to inspect them instead.

`config set` writes the project's own settings, or the global settings
(`~/.scion/settings.yaml`) with `--global`. It refuses a key the settings file
would accept but never read, and leaves the file unchanged:
`hub.token`, `hub.apiKey`, `hub.lastSyncedAt`, `bucket.provider`, `bucket.name`,
`bucket.prefix`, `hub_connections` and `hub_connections.<name>.<field>` at either layer (Runtime Broker Hub connections live in `~/.scion/hub-credentials/<name>.json`, managed by `scion runtime-broker register`, `join`, and `deregister`), and
at the project layer, any key under a top-level key that is not read from project settings
(for example `server.*`, `use_host_credentials`, and legacy aliases that resolve under
`server`, such as `hub.brokerId`, `hub.brokerToken` and `hub.brokerNickname`; see
[Keys read from project settings](/scion/reference/orchestrator-settings/#keys-read-from-project-settings)).
A key that `config set` can write to the global settings gets a hint to use `--global`; any
other key under those top-level keys is refused as an unknown key at both layers. The error names the key
and does not include the value. After a successful write, the value of a
credential-like key (for example `hub.brokerToken`) is shown masked. A boolean
setting accepts `true`/`false`, `t`/`f`, `1`/`0`, `yes`/`no`, `y`/`n` and `on`/`off` in
upper or lower case, the file gets `true` or `false`, and other text is refused. `cli.mode`
accepts `human` or `agent`. Agent mode removes the `config` commands, so after
`scion config set cli.mode agent` the way back is
`SCION_CLI_MODE=human scion config unset [--global] cli.mode` (or removing `mode` from
the `cli` section of the settings file by hand); `config set` prints this when it writes
`agent`.

`config unset <key>` removes the key from the project's own settings, or from the
global settings with `--global`, so the setting takes its value from the layers below
instead of, for example, a boolean being written `false`. It accepts the keys
`config set` accepts, under the same rules. A key that is not in the file changes
nothing (a legacy-format file is then not migrated). A YAML file is edited in place,
and a section left empty is removed with the key. An environment variable that sets
the key still applies, and the command warns about it. When a file of the edited
layer still sets the key afterwards (a spelling `config unset` does not edit, or the
in-repo `.scion/settings.yaml` of a project whose settings are kept in its external
settings directory), the command names that file, and `--format json` adds it as
`still_set_in`. `config unset` is available in human mode
only, like `config set`.

`hub.endpoint` is a front end to the hub list (`~/.scion/context.yaml`): `config set`
never writes it into a settings file, and the CLI does not read it from one. (A
`hub.endpoint` left in the global settings is still read once by the import into the
hub list, and by the server and the Runtime Broker as a deprecated fallback for
`server.hub.public_url` and `server.broker.hub_endpoint`.)

- `scion config set --global hub.endpoint <url>` works like
  [`scion hub add`](#scion-hub) followed by `scion use --hub`: the URL must pass the same
  check, an existing entry with the same URL is reused, a new one is named after the
  host (`-2`, `-3`, ... when the name is taken), the Hub's health is checked with the
  same warning, and the Hub becomes the current Hub
  (`Hub '<name>' (<url>) is now the current hub.`).
- In a project, `scion config set hub.endpoint <url>` links the project directory to
  that Hub instead (its link entry, as `scion hub link` records it), without changing
  the current Hub.
- When the Hub just set is not the one that applies (`SCION_HUB_ENDPOINT` or
  `SCION_HUB_URL` is set, `--hub` is given, or, for `--global`, the current directory is
  linked to another Hub), `config set` says so on stderr; stdout keeps its one line.
- With `--format json`, `config set` adds `hub`, `endpoint`, `scope` (`global` or
  `local`), `created` (a new hub entry was added), `reachable`, and the effective `value`
  and `source` to `details`; `config unset` adds `hub` (the Hub it cleared or unlinked),
  `removed`, `legacy_setting_removed`, `scope`, and the effective `value` and `source`.
- `scion config get hub.endpoint` and `scion config list` show the Hub the command uses,
  as `scion hub status` reports it, with its source: `flag --hub`, `env <VARIABLE>`,
  `link hub '<name>'` or `current hub '<name>'`.
- `scion config unset --global hub.endpoint` makes no Hub current; the Hub stays in the
  hub list with its stored login, so selecting it again needs no new login. It also
  removes a `hub.endpoint` left in the global settings file, and says so on stderr, so
  a server or Runtime Broker started from those settings no longer falls back to it.
  In a project, `scion config unset hub.endpoint` removes the project's link entry
  (and the project's settings are then never imported into a link), and the current
  Hub applies there again.

### `scion cd-config`

Open a new shell in the active Scion configuration directory.

**Usage:** `scion cd-config`

### `scion cd-project`

Open a new shell in the active project's workspace directory.

**Usage:** `scion cd-project`

### `scion cdw`

Change directory to the workspace of an agent.

**Usage:** `scion cdw <agent-name>`

### `scion shared-dir`

Manages shared directories for agents within a project.

- `list`: List shared directories in the current project. In agent mode (inside a container), `list` shows Hub-managed project shared directories, read-only Scion Application snapshots, and mounted volumes with kind labels (`project`, `application`, `volume`).
- `create <name>`: Create a new shared directory.
- `info <name>`: View details about a specific shared directory.
- `remove <name>`: Remove a shared directory (permanently deletes contents).

## Template Management

### `scion templates`

Manages agent templates. `scion template` (singular) is an accepted alias. Scope defaults to the project; add the root `--global` flag to target global templates.

- `list`: List available templates from the Hub and the filesystem, grouped by scope. A failed global-scope Hub list is an error; a failed project or user list is a warning and the rest is still shown. When any Hub scope is truncated, a notice is written to stderr in both table and `--format json` modes, and `--format json` includes a top-level `truncated` boolean.
    - Flags: `--local` (list filesystem templates only; makes no Hub request, so it works offline), `--limit <int>` (maximum number of Hub templates per scope, default `50`; positive integer; cannot be combined with `--all`), `--all` (return all Hub templates without a limit).
- `show <name>`: Show a template's resolved configuration (including its redacted `Source URL` for Hub templates when set, in both text and `--format json`).
    - Flags: `--local` (search local only), `--hub` (search Hub only). Without `--local`, a Hub error is shown rather than falling back to the filesystem; the same holds for `clone` and `delete`.
- `create <name>`: Create a new template (seeded from the `default` template).
- `clone <src> <dest>`: Clone an existing template (local or Hub source) to a new local one.
    - Flags: `--local`, `--hub` (restrict where the source is searched). This `--hub` switch shadows the root `--hub <url>` flag, so select the Hub with `scion use` or `SCION_HUB_ENDPOINT`; the same holds for `delete`.
- `delete <name>` (alias `rm`): Delete a template in the target scope (`project` by default; pass `--scope global`, the root `--global` flag, or `--scope user` to delete a global or user template).
    - Flags: `--local`, `--hub`, `--scope <project|global|user>` (defaults to `project`, or `global` with `--global`; with `global` or `user`, it links and looks up no project, so it works with a token outside a project; `--global` with a different `--scope` is rejected, and `--local` cannot be used with `--scope user`).
- `import <source>`: Import agent definitions (Claude/Gemini sub-agents or Scion templates) into your templates directory.
    - Flags: `--all` (import every discovered agent), `-H, --harness <type>` (force `claude`/`gemini`), `--name <name>` (rename a single import), `--force` (overwrite), `--dry-run` (preview).
- `update-default`: Update the global default template with the latest from the binary.
    - Flags:
        - `--force`: Overwrite the existing default template if it already exists.

Hub-only commands (require an enabled Hub):

- `sync [template]` (alias `push`): Create or update a template in the Hub; only changed files are uploaded. Use `--all` to sync every local template (reads project-local templates inside a project, or global templates with `--global` or with `--scope global` outside a project), `--name <name>` to sync under a different Hub name, or `--scope <project|global|user>` to select the target Hub scope (defaults to `project`, or `global` with `--global`; with `global` or `user`, it links and looks up no project, so it works outside a project; `--global` with a different `--scope` is rejected, and `--all` cannot be used with `--scope user`).
    - The template may also be a directory path: `.` or `..`, an absolute path, or one that contains a path separator (such as `./name` or `../name`). That directory is synced as is, and the Hub name defaults to its base name (`--name` overrides it). Such an argument is read relative to the current directory, not looked up in the templates directories. If the base name cannot be a template name (for example a content-hash cache directory), sync stops and asks for `--name`.
- `pull <name>`: Download a template from the Hub to the local filesystem. Use `--to <path>` for a custom destination.
- `import-url <github-url>`: Import one or more templates from a GitHub folder URL directly through the Hub (credentials resolved from the target scope's Hub secrets; overwrites same-named templates for humans; create-only and own-project-only for agents).
    - Flags: `--scope <project|global|user>` (defaults to `project` in agent mode or inside a project context; root `--global` selects `global`), `--name <name>` (repeatable; limit to named templates), `--dry-run` (discover and list without importing), `--format json`.
- `update [name]`: Refresh a Hub template from its stored GitHub source URL.
    - Flags: `--all` (every template with a GitHub source URL), `--scope <global|project|user>` (only templates in this scope; defaults to `project` in agent mode; with `global`, `user`, or the root `--global` flag, it links and looks up no project, so it works with `--hub <url>` and a token outside a project; `--global` with a different `--scope` is rejected), `--url <url>` (override and store the source URL; refused in agent mode).
- `status`: Show the sync status of templates relative to the Hub.

See [Templates & Roles](/scion/local/templates/) for the full guide.

## Skill Bank

### `scion skills`

Manages skills in the Hub skill bank — reusable, versioned instruction snippets referenced by URI (`scion skill`, singular, is an alias). See [Skills — Authoring & Publishing](/scion/local/skills/) for the full guide. All subcommands except `create` require a Hub connection.

- `list`: List available skills.
    - Flags: `--scope <global|project|user>`, `--search <text>`, `--tags <a,b>` (repeatable or comma-separated, AND semantics). The retired `core` scope is rejected.
- `show <name-or-id>`: Show a skill's details and versions.
- `create <name>`: Scaffold a new local skill directory with a starter `SKILL.md` (local-only; does not publish).
- `publish <path>`: Publish a local skill directory to the Hub. Limits: 50 files, 10 MB/file, 50 MB total.
    - Flags: `--version <semver>` (required), `--scope <global|project|user>` (when set and `--skill-id` is not, only a same-named skill in that scope is reused: the current project's for `project`, your own for `user`; otherwise one is created there, and a failed lookup stops the command with an error. Without `--scope`, any same-named skill is reused and a new skill is created in `global`. `--scope global` links and looks up no project), `--skill-id <id>`. Global skills need the `global-catalog-author` or `hub-admin` role (see [Global catalog authoring](/scion/hosted/ha/permissions/#global-catalog-authoring)).
- `versions <name-or-id>`: List all versions of a skill.
- `resolve <uri>`: Resolve a skill URI to a concrete version, content hash, and file manifest.
- `deprecate <name-or-id>`: Mark a published version as deprecated.
    - Flags: `--version <version>` (required), `--message <text>` (required), `--replacement <uri>`.
- `delete <name-or-id>` (alias `rm`): Soft-delete a skill (archived, retained for history).

### `scion skills registries`

Manages external skill registries for [federation](/scion/hosted/single-node/skill-registry/). Admin operations.

- `list`: List configured registries.
- `add <name>`: Register an external skill registry.
    - Flags: `--endpoint <url>` (required, HTTPS), `--trust <trusted|pinned>` (default `pinned`), `--type <hub|gcp>` (default `hub`), `--description <text>`, `--auth-token <token>`, `--resolve-path <path>`.
- `show <name-or-id>`: Show registry details.
- `update <name-or-id>`: Update a registry. Flags: `--endpoint`, `--trust`, `--status <active|disabled>`, `--description`, `--auth-token`, `--resolve-path` (only changed flags are applied).
- `remove <name-or-id>`: Remove a registry.
- `pin <name-or-id> <skill-uri>`: Pin a content hash for a pinned-trust registry. Flag: `--hash <sha256:...>` (required).

## Harness Configuration

### `scion harness-config` (alias `hc`)

Manages harness-config bundles — the named, versioned definitions of each harness (config,
image, capabilities, auth, and supporting files). See
[Harness-Specific Settings](/scion/reference/harness-settings/#managing-harness-configs) for the
full lifecycle.

- `list`: List local harness-configs. Flags: `--hub` (also include Hub-registered configs).
- `show <name>`: Show config details (local path/image, or Hub ID, image status, and source URL).
- `install <source>`: Install a config from a GitHub URL, local path, rclone URI, or archive. Relative paths (`./`, `../`) and hidden-directory paths (such as `.scion/...`) are read locally rather than treated as bare hostnames, while bare hostnames such as `github.com/org/repo/...` are normalized to `https://`. The name is `--name`, else the config's `name` field, else its `harness` field, else the source directory name. Flags: `--name` (override derived name), `--force` (overwrite an existing config with the same name in the target scope, locally or on the Hub; without it install refuses), `--global` (install globally / register at global scope on the Hub; default is the current project).
- `update [name]`: Re-import (refresh) a config from its stored source URL. Flags: `--url <url>` (override/set the stored source URL for one config), `--all` (re-import every config that has a stored source URL). `--url` and `--all` are mutually exclusive; requires a Hub connection.
- `sync <name-or-path>` (alias `push`): Upload a local config to the Hub (changed files only), creating it or updating the same-named config in the target scope. The argument is a harness-config name, looked up in the project and global `harness-configs` directories, or a directory path: `.`, `..`, an absolute path, or one containing a path separator (such as `./my-claude`). A path is validated (`config.yaml` and the usual harness-config rules) and synced as is, and the Hub name defaults to `config.yaml`'s `name` field or the directory's base name; if no usable name can be derived, set one with `--name`. Target scope is the current project by default, or global with `--scope global` or the root `--global` flag; the output shows the scope used. Flags: `--name` (publish under a different Hub name), `--scope <project|global>` (target Hub scope; with `global`, it links and looks up no project, so it works outside a project, and inside a project it can publish a project-local config to the global Hub scope; `--global` with `--scope project` is rejected). See [Managing Harness-Configs](/scion/reference/harness-settings/#managing-harness-configs).
- `pull <name>`: Download a config from the Hub. Flags: `--to <path>` (destination; defaults to the global dir).
- `reset <name>`: Restore a config to the binary's embedded defaults.
- `upgrade [name]`: Add missing support files and metadata to the local copy without clobbering user values. Flags: `--dry-run`, `--activate-script`, `--force` (overwrite every file that ships in the embedded defaults, discarding local edits to them; files you added are kept). With no name, upgrades all configs in the global directory. It does not change the Hub's copy or existing agents; see [Changing a harness config affects new agents only](/scion/reference/harness-settings/#changing-a-harness-config-affects-new-agents-only).
- `delete <name>`: Delete a config from the Hub (does not remove local files). The web UI additionally offers an "Also delete stored files" option.

## Hub Integration

### `scion login`

Top-level alias for `scion hub auth login`. Authenticates with a Scion Hub server using browser-based OAuth, or the device authorization flow in headless environments or with `--no-browser`. Human mode only (not available in agent mode); available on Windows.

- Flags: `--no-browser` (use device flow instead of opening a browser), `--provider <google|github>` (OAuth provider to use), plus the root `--hub <url|name>` flag. The deprecated `--hub-url` flag is only accepted on `scion hub auth login`, not on `scion login`.
- Uses the same Hub URL resolution order, hub-list updates, and credential storage (`~/.scion/credentials.json`) as [`scion hub auth login`](#scion-hub).

### `scion hub`

Manages connection to and interaction with a Scion Hub. Authentication lives under `scion hub auth` (with `scion login` as a top-level alias for `scion hub auth login`; there is no top-level `scion auth` command).

- `scion hub auth`: Manage Hub authentication.
    - `login` (also available as top-level `scion login`): Authenticate with Hub server (opens a browser; supports `--no-browser` for device flow and `--provider github`).
        - **Hub URL.** Taken from, in order: the root `--hub` flag (a hub nickname or URL), the `SCION_HUB_ENDPOINT` environment variable, then `SCION_HUB_URL`, then the directory's link entry, then the current Hub. This is the order every Hub command uses (see [Hub resolution order](#global-flags)). `--hub-url` is a hidden, deprecated alias of `--hub` that wins over it; it prints a deprecation notice.
        - **Hub list.** A hub URL given with `--hub` or `--hub-url` that is not in the hub list yet is added to it after a successful login, with a nickname derived from its host. When no Hub is current, the Hub logged in to becomes the current Hub after a successful login (`Hub '<name>' (<url>) is now the current hub.`): one given with `--hub` or `--hub-url` (a URL or a nickname), or the directory's link entry Hub, but never one taken from an environment variable. A login never switches a Hub that is already current; when the Hub is not the current Hub, the command prints how to select it (`scion use --hub <name>`).
        - **Settings are never written.** When the Hub came from the current context or from the directory's link entry, the command prints `Logged in to <url> (current hub, selected with 'scion use').` or `Logged in to <url> (the hub this directory is linked to).` A Hub taken from an environment variable is not added to the hub list.
        - **Hubs behind Identity-Aware Proxy (IAP).** Interactive browser and device-code login cannot traverse an IAP-protected Hub. When `login` detects an IAP challenge, it fails with instructions to set `SCION_TRANSPORT_MODE=iap` and `SCION_TRANSPORT_TOKEN` (or `SCION_TRANSPORT_TOKEN_FILE`) along with a user access token in `SCION_HUB_TOKEN`; see [Workstation CLI access (a person)](/scion/hosted/ha/auth-proxy-iap/#workstation-cli-access-a-person).
    - `logout`: Clear stored credentials. Uses the same Hub URL order. The hub list is not changed.
    - `federation-token`: Obtain a short-lived user access credential that names you to a peer hub, signed with the Hub's OIDC key, and print it. Requires the `federation.project_visitors` [experiment](/scion/reference/experiments/) on the Hub (the Hub answers 404 while it is off or while its OIDC provider is not enabled). Human mode only. A user access token used for this command needs the `federation_token:mint` scope on a hub boundary.
        - Flags:
            - `--audience <url>`: Issuer URL of the peer hub the credential is for (required). It must be listed in the Hub's `server.oidc.user_token_audiences` setting; the credential expires after `server.oidc.user_token_lifetime` (15 minutes by default). See [Server Configuration](/scion/reference/server-config/).
            - `--json`: Print the credential and its expiry as JSON instead of the credential alone.
- `scion hub token`: Manage user access tokens (scoped, revocable bearer tokens for CI/CD and automation). When a CLI command looks up a project by name, slug, or git remote with a user access token in `SCION_HUB_TOKEN` and finds no match, the error adds a hint naming the scopes those lookups need (`project:read` on a token scoped to that project, or `project:list` on a hub-bound token; `project:manage` includes neither) or passing `--project <project-id>`.
    - `create`: Create a new token. Sends an explicit `boundary` (`project` with `projectId`, or `hub`) in the request body.
        - Flags:
            - `--project <string>`: Project ID or name to scope the token to (required unless `--boundary hub`).
            - `--boundary <project|hub>`: Token boundary (`project` by default, or `hub` for a hub-bound token; cannot be combined with `--project` when `hub`).
            - `--name <string>`: Token name/label (required).
            - `--scopes <scopes>`: Scopes to grant (required). This flag is **repeatable** and also accepts a **comma-separated list** of scopes (e.g., `--scopes agent:read,agent:create --scopes agent:lifecycle`). Strict empty-value validation is enforced.
            - `--expires <duration>`: Expiry: a positive duration in minutes (90m), hours (2h), days (30d) or years (1y, always 365 days), or an RFC 3339 date (2026-12-31T00:00:00Z) (default: 90d). `m` means minutes; there is no month unit (use 30d or 1y for longer).
            - `--purpose <text>`: Optional bounded description of what the token is for (≤128 bytes, single line, no control characters). Immutable after issuance — there is no update command.
            - `--label <key=value>`: Optional bounded label (repeatable). Keys are lowercase `[a-z][a-z0-9_.-]*` (≤32 bytes); values are ≤64 bytes from a restricted charset. A set of attribution-shaped keys (e.g. `user_id`, `agent`, `actor_binding`) are reserved and rejected. Immutable after issuance.
            - `--json`: Print the created token response as JSON.
    - `scopes`: List every scope accepted by `create --scopes`. With `--project <string>` (project boundary) or `--boundary hub` (no `--project`), also report which scopes you may currently select for that boundary and, for each one you cannot, why. Supports `--json`.
    - `list`: List your access tokens. Columns: `ID`, `NAME`, `PREFIX`, `BOUNDARY` (`hub`, `project:<project-id>`, `project` when the project ID is absent, or `unknown` when no boundary is reported), `SCOPES`, `STATUS`, `EXPIRES`, `LAST USED` (`--wide` adds `PURPOSE`).
        - Flags: `--boundary <project|hub>` (filter by boundary; cannot be combined with `--project` when `hub`), `--project <string>` (filter to tokens scoped to that project), `--wide`, `--json`.
    - `revoke <token-id>`: Revoke a token (remains visible in listings as revoked).
    - `delete <token-id>`: Permanently delete a token.
- `scion hub status`: Show the current Hub connection status: the Hub's nickname from the hub list (`-` when it has none), the endpoint and where it comes from (the same labels as `scion use`, for example `current context` or `directory link`), the project (the current project when the context supplied it), whether it answers, authentication and where the bearer comes from (`Source`: `OAuth`, `agent-token`, `env`, `dev`, `transport` or `none`; `bearerSource` in `--json`), whether it is the local workstation hub (`Local workstation: yes/no`), and the project's link state (linked, never linked, or unlinked). When a settings file still sets the deprecated `hub.enabled` or `hub.local_only` keys, it prints a note that they are ignored. With a hub profile selected it shows the profile instead: endpoint, bearer source (`profile:issuer` or `profile:<alias>`), the identity (email, kind, tier, expiry) and the transport principal and audience, all decoded locally (no token is printed). It probes the target with the profile credential and exits non-zero when the request sent did not carry the profile's bearer (or carried another credential), when the transport principal is not the profile's IAP service account, or when the target refuses the credential. In agent mode it runs only with a target-hub profile.
- `scion hub notifications`: **Deprecated**. This command has been moved to the top-level `scion notifications` command group.
- `scion hub add <name> <url>`: Add a Hub to the hub list under a nickname (lowercase letters, digits and `-`, starting with a letter or digit, at most 63 characters). Each Hub URL can be added once. A Hub URL must be a plain `http://` or `https://` URL with a host: one with user info, a query or a fragment is refused (`invalid hub URL ...`), and the CLI prints Hub URLs with the credential in any user info replaced by `xxxxx`. The nickname then works anywhere `--hub` takes a URL, including `scion server` and `scion runtime-broker` commands (but not inside agents). The Hub's health is checked, but an unreachable Hub is still added with a warning. Prints the login command when you are not logged in. `--use` also makes it the current Hub. For Hubs behind Google IAP or Cloud Run invoker IAM, optional transport flags persist in-memory transport settings on the hub entry in `~/.scion/context.yaml`: `--transport <iap|cloudrun_invoker>`, `--transport-sa <sa-email>` (mint in-memory tokens via IAM Credentials `signJwt` or `generateIdToken`), `--transport-audience <audience>` (defaults to the Hub URL for IAP `signjwt`), `--iap-method <signjwt|idtoken>` (auto-inferred when omitted), or `--token-cmd "<cmd> [args...]"` (credential helper executed directly without a shell; mutually exclusive with `--transport-sa`, `--iap-method`, and `--transport-audience`; see [Workstation CLI access (a person)](/scion/hosted/ha/auth-proxy-iap/#workstation-cli-access-a-person)). The first `scion` command that reads the hub list imports a `hub.endpoint` from your global settings into it once (named `local` for the local workstation Hub, otherwise after its host), and makes it current when no Hub is current. See [Working with Several Hubs](/scion/hosted/user/multiple-hubs/).
- `scion hub list`: List the Hubs in the hub list, marking the current Hub. Columns: `CURRENT NAME ENDPOINT AUTH`. `AUTH` shows how the CLI would authenticate to each Hub, from local state only: `oauth (<user>)`, `dev` (the workstation dev token, counted only for a Hub on a loopback address), `env token`, or `none`. With no Hubs it prints `No hubs registered. Add one with 'scion hub add <name> <url>'.` `--check` also reports whether each Hub responds (`REACHABLE`) and accepts the CLI's credential for it (`VERIFIED`: `yes`, `no`, or `-` when not checked); each Hub is sent only its own credential, and tokens from the environment are never sent.
- `scion hub rename <old> <new>`: Rename a Hub in the hub list. The current Hub and the projects known on that Hub follow the new name; logins are unaffected.
- `scion hub remove <name>`: Remove a Hub from the hub list, together with the projects known on it. If it was the current Hub, no Hub is current afterwards. The stored login is kept unless you pass `--logout`.
    - `add`, `rename` and `remove` accept `--force` to replace an unreadable `~/.scion/context.yaml`. The hub list commands are not available inside an agent.
    - A background workstation `scion server start` (with the web server on) adds the local Hub to the hub list as `local` (`local-2` and so on if that name is taken; `--foreground` does not add it), and makes it the current Hub when no Hub is current and the global settings name no other Hub. A successful `scion hub auth login` to a Hub URL given with `--hub-url` or `--hub` adds that Hub with a nickname derived from its host (`local` for the local workstation Hub).
- `scion hub link`: Link the current local project to the Hub that applies in that directory (for example the current Hub selected with `scion use`). The project is created on the Hub if it does not exist, or, after a prompt, linked to an existing project with the same name (the repository name from the git remote, or the directory name). With no Hub configured, the command fails with `No hub selected. Add one with 'scion hub add <name> <url>', start a local hub with 'scion server start', or pick one with 'scion use --hub <name>'.` On the local workstation Hub the link confirmation is skipped; a remote Hub still asks (or needs `--yes`). On the local workstation Hub a newly registered git project gets the `worktree-per-agent` mode, so its agents get worktrees of this checkout (see [Linked git projects](/scion/local/workspace/#linked-git-projects)). In a git repository without its own `.scion`, when the project would otherwise fall back to the global project (no `--global` or `--project`), the command refuses: run `scion init` there first, or pass `--global` to link the global project. A `.scion`-less repository inside another scion project links that parent project instead. The prompt to pick among matching projects appears on both. When the project has agents left from before the hub was required that the Hub does not know, `hub link` offers to import them; see [what the import does with each agent](/scion/reference/local-mode-removal/#what-the-import-does-with-each-agent). After linking, the command records a link entry (the hub, the hub project and the directory) in the hub list, so the directory keeps resolving to that Hub whichever Hub is current, and the project appears in `scion project list` with its local path. A Hub that was not in the hub list is added. No `hub.endpoint` is written to the project's settings.
- `scion hub unlink`: Unlink the current project from the Hub locally. It marks the project unlinked (`hub.linked: false`) and clears its Hub project ID; it does not remove the project or its agents from the Hub. Agent commands in an unlinked project refuse with a pointer to `scion hub link`. It also removes the directory's link entry from the hub list; the current context is not changed. Agents that already exist keep running on their broker; manage them with `--project <hub-slug>`, or re-link with `scion hub link`.
- `scion hub projects` (alias `project`): List projects registered on the Hub (or show details for a single project when given a positional `<project-name-or-id>`). For the projects on all your hubs, use `scion project list`. When results are truncated, a notice is written to stderr in both table and `--json` modes.
    - Flags: `--limit <int>` (default `500`; positive integer; cannot be combined with `--all` or a positional project argument), `--all` (return all projects without a limit), `--json` (outputs `{"projects": [...], "total": N, "truncated": bool}`).
    - `create [git-url]`: Create a project on the Hub. With a git URL, the project is anchored to that repository. Without one, a Hub-managed project without git is created; `--name` is then required and `--branch` is not allowed.
        - Flags: `--slug`, `--name`, `--branch`, `--workspace-mode`, `--json`
        - `--workspace-mode <shared|per-agent|worktree-per-agent>`: The [workspace sharing mode](/scion/local/workspaces-and-sharing/#setting-the-mode-on-a-hub-project). On a project without git, `per-agent` gives each agent an empty private directory (empty-per-agent). The mode is set at create time only and cannot be changed later. The Hub validates the value: unknown values, and `worktree-per-agent` without a git URL, fail with the Hub's `400` message.
    - `info [project-name-or-id]`: Show details for a project, given by name or project ID (UUID), including its providers. Each provider shows its Runtime Broker's capacity as `(agents: count/limit)`, or `(agents: count)` when that Runtime Broker has no limit. `(not enforced)` is appended when the hub-wide switch for Runtime Broker quota enforcement is off.
    - `delete [project-name-or-id]`: Delete a project from the Hub, given by name or project ID (UUID), with its broker provider associations. The Hub refuses while the project still has agents that are not deleted (including agents whose delete failed) and lists them; delete those agents first. `--force` deletes the project anyway: its agent records are removed and the Runtime Brokers are asked to delete the agents best-effort. With `--format json` a refusal is reported as `{status: "error", details: {projectId, projectName, agents, truncated}}`. Asks for confirmation unless `--yes` or `--non-interactive` is set. The project is resolved the same way as for `info`, so `info` shows the project that `delete` would remove.
        - Flags: `--yes`, `--non-interactive`, `--force`
- `scion hub shadow` and `scion hub unshadow` have been removed. `scion hub shadow` fails with `'scion hub shadow' was removed; run 'scion use <project>' to work with a hub project from any directory`. Directories it created keep working and print a cleanup notice; see [Moving from `scion hub shadow`](/scion/hosted/user/multiple-hubs/#moving-from-scion-hub-shadow).
- `scion hub brokers`: List runtime brokers registered on the Hub. When results are truncated, a notice is written to stderr in both table and `--json` modes.
    - Flags: `--limit <int>` (default `50`; positive integer; cannot be combined with `--all`), `--all` (return all runtime brokers without a limit), `--json` (outputs `{"brokers": [...], "total": N, "truncated": bool}`).
    - `info [broker-name-or-id]`: Show details for a Runtime Broker, given by name or ID (default: this host's registered Runtime Broker), including its status, capacity, `Runtime target`, and reported defaults (`runtimeTargetPresentation` in `--json`).
    - `delete <broker-name-or-id>`: Delete a Runtime Broker registration from the Hub and unlink it from its projects. Refuses before prompting or deleting while any agent (including terminal-phase `stopped`, `error`, or `halted` agents) still references that broker, naming each agent and pointing to `scion delete` so no agent is stranded as `runtime_broker_missing`. Asks for confirmation unless `--yes` is given.
    - `join-token create <broker-name>`: Create the broker if it does not exist, and a single-use join token for it, to redeem on the broker host with `scion runtime-broker join` (see [Headless Registration with a Join Token](/scion/hosted/ha/runtime-broker/#headless-registration-with-a-join-token)). The token is printed on stdout; the instructions go to stderr. For an existing broker, only its owner or a super-admin can create a token, and the new token replaces any unused earlier one. The broker's settings are not changed. Requires the `broker.create` permission, with a sign-in or a hub-boundary user access token carrying `broker:create`; a token issues a token only for a broker its user created.
        - `--admin-managed`: Register the new Runtime Broker as admin-managed (requires `broker.manage` with an interactive sign-in or dev credential — not a user access token — and experiment `hub.admin_managed_brokers`; required for new Runtime Brokers when `broker_policy.admin_managed_only` is active).
        - `--ttl <duration>`: How long the token is valid, from `5m` to `24h`. Default: the Hub's default, `1h`.
        - `--json`: Print `brokerId`, `brokerName`, `joinToken`, `expiresAt`, `hubEndpoint` and `reissued` as JSON.
- `scion hub secret`: Manage write-only secrets on the Hub. Scope defaults to your user (`scope=user`); pass `--project [<name|id>]` for project scope (a bare `--project` with no value infers the current directory's linked Hub project, or else the project selected with `scion use`, and fails if the current directory's project is not linked to a Hub), `--broker <name|id>` for Runtime Broker scope, `--scope hub` for Hub scope, or `--agent <name|id>` for agent scope. These scope flags are mutually exclusive.
    - `--agent <name|id>`: Select one agent's secrets (requires the `hub.agent_secrets` [experiment](/scion/reference/experiments/); the Hub answers `400 invalid scope: agent` while it is off). A name or slug is resolved within the inferred project when there is one, otherwise across the agents you can access; an ambiguous name fails. Listing and reading metadata need `agent.read`; `set`, `update`, and `clear`/`delete` need `agent.update`. Only the bound agent's token can read the values. See [Agent-Scoped Secrets](/scion/hosted/user/secrets/#agent-scoped-secrets).
    - `set <key> <value>`: Set a secret (`--type environment|file|on_demand`, `--target`, `--allow-progeny` for user scope only; `on_demand` is allowed at `--project` and `--agent` scope only and cannot be combined with `--target`; pass `-` as `<value>` to read from stdin up to 64 KiB — trailing CR/LF is trimmed for non-`file` types — or `@<path>` for a file).
    - `get [key]`: Get secret metadata. Honors `--format json` (as well as `--json`).
    - `list`: List secrets in the selected scope. At user scope (`scope=user`), calls `GET /api/v1/secrets?scope=user&includePending=true` and prints a `STATE` column (`approved` or `pending`) alongside `NAME`, `TYPE`, `PROGENY`, `VERSION`, and `UPDATED`, so agent-written user secrets awaiting approval appear alongside active user secrets. Honors `--format json` (as well as `--json`).
    - `update <key>`: Update secret metadata (`--type environment|file|on_demand`, `--target`, `--injection-mode`, `--description`, `--allow-progeny`, `--allow-auth-refresh`) without re-entering the value (`--type on_demand` is allowed at `--project` and `--agent` scope only and cannot be combined with `--target` or `--injection-mode`; `--allow-auth-refresh` is allowed on `project`- or `user`-scoped `file` secrets only to opt them into key-scoped CAS auth-refresh write-back when `hub.auth_secret_refresh_writeback` is enabled; human-mode only, not available in agent mode).
    - `clear <key>` (alias `delete`): Remove a secret.
    - `pending`: Review and resolve user-scoped secrets written by your agents (`scion secret set --scope user`), which wait in pending state until you approve or reject them. User-only (not available in agent mode); see [Approving User Secrets Saved by Your Agents](/scion/hosted/user/secrets/#approving-user-secrets-saved-by-your-agents).
        - `list`: List your pending user secrets (`id`, `key`, `type`, `target`, `agentSlug`, `agentId`, `projectName`, `projectId`, `created`, `updated`, `expiresAt`, `allowProgeny`, `replacesExisting`). Honors `--json` / `--format json`.
        - `show <ID>`: Show metadata for a pending user secret from `GET /api/v1/secrets?scope=user&includePending=true`, including its `id`, `key`, `type`, `target`, `valueLen`, `agentSlug`, `agentId`, `projectName`, `projectId`, `created`, `updated`, `expiresAt`, `allowProgeny`, `replacesExisting`, `replacesSecretId`, `replacesVersion`, `description`, and `overridesProjectSecrets` (project secrets of the same key that approving it would override). Honors `--json` / `--format json`.
        - `reveal <ID> [--raw]`: Fetch (`POST /api/v1/pending-secrets/{id}/reveal`, audited as `secret_pending_reveal`) and print the plaintext value of a pending user secret so you can inspect what the agent wrote before approving it. When stdout is a terminal and `--raw` is not set, non-printable and control characters are escaped (`\x1b`, etc.) so terminal control sequences cannot execute; pass `--raw` (or redirect stdout) for the exact bytes.
        - `approve <ID> [--no-progeny]`: Promote the pending secret to your active user secret (`POST /api/v1/pending-secrets/{id}/approve`) and delete the pending record. By default the promoted secret keeps the pending secret's `allowProgeny` setting (`true`); pass `--no-progeny` to send `{"allowProgeny": false}` so only agents you create directly receive it. Fails with `409 secret_pending_existing_changed` if the active secret was updated after the agent captured the pending row.
        - `reject <ID>`: Discard the pending user secret (`POST /api/v1/pending-secrets/{id}/reject`) without modifying any active user secret.
    - `migrate`: Disabled. It copied each secret's stored form into GCP Secret Manager without decoding it, which left migrated secrets unusable, so it now refuses to run and points at the Hub's `secret-hub-id-migration` maintenance migration, which decodes and verifies each value (see [Hub server: Migrations](/scion/hosted/single-node/hub-server/#migrations)). Its flags are still accepted, and none is required.
        - Flags: `--gcp-project <id>` (the GCP project ID), `--credentials <path>` (GCP credentials JSON), `--dry-run`, `--force` (re-migrate secrets that already reference Secret Manager), `--hub-id <id>` (Hub instance ID used to namespace secrets). Works from any directory; no project is required.
- `scion hub users`: Administer hub users. Not available in agent mode.
    - `provision <email>`: Pre-register a user (status `invited`, the same record an admin invite creates). The person still signs in through a configured sign-in provider; the role is assigned at first sign-in. Running it again with the same details is safe and reports that the user is already pre-registered. Requires the `user.invite` permission (hub admins hold it), with an interactive sign-in or a hub-boundary user access token carrying `user:invite`; it is not available on a Hub running with dev auth. See `POST /api/v1/users` in the [API reference](/scion/reference/api/).
        - Flags: `--display-name <string>`, `--note <string>`, `--json`.
    - `invite [email...]`: Invite one or more users to the Hub in a single request (`POST /api/v1/admin/users/invite/bulk`), creating `invited` records and optionally granting project roles. Addresses come from positional arguments (comma-separated lists accepted) and/or `--file <path|->` (one address per line, or CSV `email,note`; blank lines and `#` comments are skipped; `-` reads stdin). At most 1,000 addresses and at most 2,000 memberships (addresses × projects) per request. Requires `user.invite` (plus `user.read` when `--project` is used) and authority to grant every requested project role (`GET /api/v1/projects/:id/members/assignable-roles`); if any role cannot be granted, the Hub refuses the whole request and invites no one. Hub roles cannot be set here (assigned at first sign-in by Hub policy). Exits non-zero if refused or if any address or membership did not complete; safe to re-run (retries only what is missing).
        - Flags: `--file <path|->`, `--note <string>` (applies to addresses without their own CSV note), `--project <project>=<role>[,<role>...]` (repeatable; `<project>` is a project name or ID, `<role>` is `project-member`, `project-admin`, `project-owner`, or a custom project role name or ID), `--json`.
    - `identities <user-id-or-email>`: List the external identities linked to a Hub user profile. Requires `user.update` and the `hub.multi_identity` experiment. Flag: `--json`. See [Multi-Identity User Profiles (Admin Guide)](/scion/hosted/single-node/auth/#multi-identity-user-profiles-experimental).
    - `merge [SOURCE TARGET]`: Preview (default / `--dry-run`) or commit (`--commit`) a duplicate-user merge from a source user (tombstoned) into a surviving target user. Specify users with `--source` and `--target` or as two positional arguments, not both. Requires `user.merge`, an interactive session credential, and the `hub.multi_identity` experiment.
        - Flags: `--source <user-id-or-email>`, `--target <user-id-or-email>`, `--dry-run`, `--commit`, `--preview-hash <hash>` (cannot be combined with `--conflict-policy`), `--conflict-policy <keep_target|rename_source>`, `--conflict <category:key=keep_target|rename_source>` (repeatable), `--yes`, `--json`.
    - `merges`: List completed duplicate-user merge audit records. Requires `user.update` and the `hub.multi_identity` experiment. Flags: `--limit <1-200>` (default `50`), `--cursor <cursor>`, `--json`.
- `scion hub delegation`: Manage agent delegation grants: a bounded, time-limited subset of your Hub access that an agent you own or created exchanges, through sciontool, for short-lived delegated credentials. The scion CLI never handles those credentials. Needs your interactive login (an access token is refused). Not available in agent mode. Issuance and exchange need the `hub.agent_delegation` experiment; list, get, revoke and revoke-all always work. See [Agent delegation](/scion/reference/agent-delegation/).
    - `create <agent>`: Issue a grant for `<agent>` (ID or name). Flags: `--permission <selector>` (repeatable, required; for example `agent:read`, `agent:list`, `project:read`, `agent:message`, `agent:attach`), `--boundary <project|hub>` (default `project`), `--boundary-project <id>` (the project of a project boundary; default: the agent's project), `--name <string>` (required), `--purpose <string>`, `--label key=value` (repeatable), `--expires <duration>` (for example `12h` or `7d`; default 7 days, at most 30), `--max-credential-ttl <duration>` (default 15m, at most 60m), `--json`. With `agent:attach`, the command prints what attach gives the agent (see the linked page).
    - `list [<agent>]`: List the grants of `<agent>` that you may see, or, without an argument, the grants you issued. Flag: `--json`.
    - `get <agent> <grant-id>`: Show one grant with its status and active credentials. Flag: `--json`.
    - `revoke <agent> <grant-id>`: Revoke a grant and every credential exchanged from it. Flag: `--credential <id>` (revoke only that credential).
    - `revoke-all (--mine | <agent>)`: Revoke every unrevoked grant you issued, or every unrevoked grant of `<agent>` you may revoke this way; grants you may see but not revoke this way are reported as skipped. It asks for confirmation on a terminal (default No); `--yes` (`-y`) or `--non-interactive` confirms, and without a terminal and without either flag it refuses. Flag: `--json`.
- `scion hub profile`: Manage target-hub profiles: named, non-secret descriptions of another test hub, stored in `~/.scion/hub-profiles/<name>.yaml` (mode `0600`). Select one with `--hub-profile <name>` or `SCION_HUB_PROFILE`. With a profile selected, the bearer comes only from the profile, never from a login, `~/.scion/scion-token`, `SCION_AUTH_TOKEN` or `SCION_HUB_TOKEN`; a command with no applicable profile credential fails. Only these commands run with a profile: `hub status`, `hub profile`, `hub test-identity` (except `delegate`), `hub projects` (list, `info`, `create`, `delete`; name the project explicitly), `artifact publish`, `get`, `versions` and `delete` (`publish` needs `--project <name or id>` on the target), `project service-accounts` (`add`, `list`, `show`, `remove`, `verify`, `mint`), and `create`, `start`, `resume`, `list`, `stop`, `suspend`, `delete`, `look`, `logs` and `message` with `--project <name or id>` on the target (they act as the `--as` identity through the target's API only: no local project, settings, hub sync, agent directory, worktree or local template is used, no environment value is gathered from the local environment (`--config`, `--task-file` and `--body-file` content is sent as given), and `--attach`, `--workspace`, `--upload-template`, `delete --cleanup-only`, `list --all`, the `list` relationship filters, and `message`'s `--attach` and agent-only prompt flags are refused). Under a profile, `message` acts as the `--as` user test identity (never `SCION_AGENT_NAME`), sends to agent targets (`<agent>`, `agent:<name>`, `@<agent>`, and agent-only `group[...]`), and refuses outbound/conversation targets (`user:<name>`, `@<email>`, `conv:<uuid>`, `#<thread>`) that require an agent identity on the target hub. Every other command is refused, `--hub` with a profile fails with `--hub cannot be used with a hub profile: the profile names the hub`, and `--no-hub` fails with its removal error first. A profile whose endpoint names this agent's own hub (`SCION_HUB_ENDPOINT` or `SCION_HUB_URL`) is refused; when either is set but is not an absolute URL, every profile is refused. The check compares parsed host names and ports (lowercase, without a trailing dot, IP literals in canonical form, loopback and container bridge host names treated as one host; paths ignored). It does not resolve DNS aliases, so a profile naming another name of the same hub is not detected; the target hub's own delegation remains the boundary. In agent mode, `profile add`, `show` and `remove` apply the same check. `--as <alias>` and `--run <label>` (or `SCION_HUB_RUN`) are flags of the `hub`, `artifact`, and `project service-accounts` commands and of the agent commands above that apply only with a profile. See [Test identities on another test hub](/scion/hosted/user/test-identity-target-hubs/).
    - `add <name>`: Add a profile. Flags: `--endpoint <url>` (required; https, or http on a loopback host), `--transport <iap|none>` (default `iap`), `--iap-audience <client-id>` and `--uat-sa <email>` (the target's IAP service account; both required for `iap`), `--issuer-sa <email>` (the target's issuer service account), `--admin-issuer-sa <email>` (the target's admin issuer service account; required with an admin delegation and different from `--issuer-sa`), `--issuer-delegation <tier>=<id>` (tiers `member`, `hub-admin` and `super-admin`; repeat the flag or separate entries with commas), `--replace`.
    - `list`, `show <name>`: List profiles; show one and its cached runs. Flag: `--json`.
    - `remove <name>`: Remove a profile. Refused while it has cached runs, unless `--remove-cache`.
    - `identities`: Manage linked Google identities on your own Scion user profile (human-mode only; requires the `hub.multi_identity` experiment). See [Linked Identities (Experimental)](/scion/hosted/user/multi-identity/).
        - `list`: List linked identities, marking primary and current session. Flag: `--json`.
        - `link`: Open (or print) `<hub-url>/profile/settings` to complete browser-based Google identity linking. Flags: `--no-browser`, `--json`.
        - `set-primary <identity-id-or-email>`: Promote a verified linked identity to primary and sync your profile email. Requires an interactive session. Flag: `--json`.
        - `unlink <identity-id-or-email>`: Unlink a non-last identity and immediately invalidate sessions authenticated via it. Requires an interactive session with recent sign-in and confirmation unless `--yes` is passed. Flags: `--new-primary <identity-id-or-email>`, `--yes`, `--json`.
- `scion hub test-identity`: Manage hub test identities: short-lived synthetic member or viewer users for testing on a test hub. Without a hub profile it uses your usual Hub credential and is not available in agent mode. With a hub profile it acts as the profile's issuer delegation, keeps issued identities in the run cache (`~/.scion/hub-profiles/<profile>/run-<label>/<alias>.json`, mode `0600`, created exclusively, symlinks refused), and also runs in agent mode (`issue`, `issue-admin`, `token`, `list`, `delete`, `teardown`, `web-code`, `cleanup`, `provenance`; not `delegate`), but only against a profile for another hub. The Hub must run with `--test-mode=member:<hub id>` or `--test-mode=admin:<hub id>` (otherwise every subcommand gets `404`; see "Test mode (operators)" in the [API reference](/scion/reference/api/)), and you need the `test_identity.issue` permission: an admin sign-in, or a hub-bound access token carrying the `test_identity:issue` scope (set it in `SCION_HUB_TOKEN` for CI). Without a hub profile, a test identity's access token is written **only** to the file named by `--out`: the path must not exist yet (an existing file or a symlink, even a dangling one, is refused before any request is sent), and the file is created with mode `0600`. The token is never printed; standard output and standard error carry only the identity's ID, email, role, expiry and the token file path. See `/api/v1/test-identities` in the [API reference](/scion/reference/api/).
    - `issue --out <file>`: Issue a new test identity and write its token to `<file>`. With a hub profile, `issue --as <alias> --run <label>` stores it in the run cache instead (no `--out`); the alias must not exist in the run yet.
        - Flags:
            - `--out <file>`: File to write the token to (required without a hub profile).
            - `--role <member|viewer>`: Role of the identity (default `member`). For an admin role use `--admin-role`.
            - `--admin-role <hub-admin|super-admin>`: Issue a test identity holding the real `hub-admin` or `super-admin` role, on a hub started with `--test-mode=admin:<hub id>` (`super-admin:<hub id>` for `super-admin`). The issuer must be a live human super-admin. `--purpose` (8 to 200 characters) and `--out` are required, `--role` does not apply, and a path under a symlinked directory is refused too. Token lifetime: `hub-admin` 15m by default, at most 30m; `super-admin` 10m by default, at most 15m. Identity lifetime: at most 1h for `hub-admin` and 30m for `super-admin`. The token is never re-issued. Not available in agent mode or with a hub profile: this is the human operator's command; a runner acting through an admin issuer delegation uses `issue-admin`. See [Test Identities with Admin Roles](/scion/contributing/test-admin-identities/).
            - `--ttl <duration>`: Token lifetime, in whole seconds or more (for example `30m`). Default: the Hub's, `30m`. The token never outlives the identity.
            - `--lifetime <duration>`: Identity lifetime (for example `2h`). Default: the Hub's, `1h`; the Hub refuses more than `8h`. After it, the identity's tokens stop working.
            - `--purpose <text>`: Short label recorded on the identity and in the audit log (at most 200 characters).
            - `--json`: Print `identity`, `tokenFile` and `tokenExpiresAt` as JSON (never the token).
    - `issue-admin --admin-role <hub-admin|super-admin> --purpose <text> --as <alias> --run <label>`: The runner's command, acting through an admin issuer delegation (a human operator on their own sign-in uses `issue --admin-role` instead). With a hub profile only, in human and agent mode (in agent mode only for a profile for another hub). Issue a test hub-admin or test super-admin on a target running the test admin tier (a systemd test hub), through the profile's admin delegation of `--admin-role`, with an issuer ID token of the profile's `--admin-issuer-sa`, and store it in the run cache as `--as` (mode `0600`; the token is never printed). Flags: `--admin-role` (required), `--purpose` (required by the Hub), `--lifetime <duration>` (default the kind's; at most 60 minutes for hub-admin, 30 for super-admin), `--ttl <duration>` (default the kind's; at most 30 minutes for hub-admin, 15 for super-admin), `--json` (never the token). A delegation cannot list or delete admin identities: `delete --as <alias>` is refused for one, and `teardown` reports it `left-to-expire` and removes its cache file. See [Admin-tier delegations](/scion/hosted/user/test-identity-target-hubs/#admin-tier-delegations-systemd-test-hubs).
    - `token <id> --out <file>`: Issue a new token for a live test identity you issued (an admin sign-in may do it for any), for runs longer than one token. Flags: `--out <file>` (required), `--ttl <duration>`, `--json`. With a hub profile, `token --as <alias> --run <label>` re-issues the cached identity's token into the cache; an admin identity (`issue-admin`) is re-issued only through the profile's admin delegation that issued it, within the kind's token limit and never past the identity's expiry. Cached tokens are also re-issued automatically when a command uses `--as` within 5 minutes of the token's expiry; an expired identity is refused ("issue a new one").
    - `web-code <id> --out <file>`: Mint a single-use web-login code for a live test identity you issued, for a browser session as the identity (see [Browser Sessions as Test Identities](/scion/contributing/test-identity-browser-sessions/)). The code is valid for 5 minutes and can be redeemed once at `POST /auth/test-identity/redeem`; a new code replaces an unredeemed earlier one. The Hub must run with `--test-mode=member:<hub id>` or above (`admin:<hub id>`, `super-admin:<hub id>`) and carry the test infrastructure marker (`scion server test-infra mark`); otherwise the Hub answers `404`. `--out` must not exist yet: an existing file, a symlink, or a path under a symlinked directory is refused before any request is sent. The file is created with mode `0600` and holds only the code, which is never printed. Flags: `--out <file>` (required), `--json` (prints `identityId`, `codeId`, `expiresAt` and `codeFile`, never the code). With a hub profile, the code is minted on the target through the profile's issuer delegation, for an identity issued through it (`--as` does not apply), and still goes only to `--out`; `--admin-role <hub-admin|super-admin>` mints it through the profile's admin delegation of that tier instead, for an admin identity that delegation issued (only when the target runs with `server.hub.test_identities.admin_web_sessions` on; `--admin-role` needs a profile). In agent mode it runs only with a profile for another hub.
    - `list`: List the test identities you issued (every identity for an admin sign-in). Only live identities are listed unless `--include-expired` is set. Flags: `--limit <n>` (default: the Hub's, 100; at most 500), `--include-expired`, `--json`.
    - `delete <id>`: Delete a test identity. Its role bindings and group memberships go with it, and its tokens stop working at once. The delete is refused while the identity still owns agents, or is the last owner of a project; the command lists them, and you delete them first. Deleting an identity that does not exist (for example, deleted already) succeeds with a notice on standard error, so a teardown step can run twice. A plain delete does not remove a test identity with an admin role: the Hub answers it as not found, and without a hub profile, in human mode, the notice points to `delete <id> --purge`.
        - With a hub profile, `delete --as <alias> --run <label>` deletes the cached identity and removes it from the cache.
        - `--purge`: Also remove what the identity created: its agents (with their files on the broker), schedules, groups and projects. Only resources the Hub recorded as created under the identity are removed. A project that has another owner, or resources someone else created, is kept, and the identity's access to it is removed. Agents the identity owns without that record are listed as unproven and never removed. The command prints what it removed and kept. If the purge cannot finish (for example a broker is offline) it lists what is left and exits non-zero; run it again to finish.
    - `teardown --run <label>`: With a hub profile only. Delete every test identity of the run (each cached alias, and any identity the profile's delegation lists whose purpose names the run), then remove the run's cache. An identity already gone counts as done; if anything is left, the command lists it and exits non-zero (run it again). Flags: `--purge` (purge each identity instead of deleting it), `--json`.
    - `cleanup`: Remove what your expired or deleted test identities created: their agents (with their files on the broker), schedules, groups and projects, and the expired identities themselves. The Hub selects the targets; the command names none. Only resources the Hub recorded, at creation, as created under a test identity you issued are removed, and only for identities that have expired or been deleted: a live identity is never touched, nor is another issuer's. An admin sign-in reaches every issuer. With a hub profile it acts as the profile's issuer delegation and reaches only the identities issued through that delegation. A project with another owner, or resources someone else created, is kept. The command prints each identity it reached (`expired` or `absent`) and each target with its outcome. If the run cannot finish (for example a broker is offline) it lists what is left and exits non-zero; run it again to finish. Test identities, the admin roles included, never clean up; the Hub refuses them and the command names the refusal. In agent mode it runs only with a profile for another hub. See [Cleaning Up After Test Identities](/scion/contributing/test-identity-cleanup/).
        - Flags:
            - `--dry-run`: List what a run would remove; change nothing.
            - `--expect-absent <file>`: Check resources the run expects to be gone, one `<type>:<id>` per line (`agent`, `project`, `schedule` or `group`; blank lines and lines starting with `#` are ignored; an invalid line refuses the file before anything is sent). Each one's provenance is checked before the cleanup. A proven one is reported `cleaned` when the run removed it (`would be cleaned` with `--dry-run`), `absent (proven by deletion record <id>)` when it is already gone and the Hub proves it by the deletion record the expiry reaper, a purge or a cleanup wrote, and `NOT cleaned` with the reason otherwise (for example its identity is still live). An unproven one is printed with `proven:false`, the reason and `real-admin action required`, and is never reported as cleaned. The command exits non-zero when any expected resource is unproven or not cleaned.
            - `--json`: Print `{report, expectAbsent}` as JSON.
    - `provenance <type>:<id>`: Show whether the Hub recorded one resource (`agent`, `project`, `schedule` or `group`) as created under a test identity in your issuer scope (identities you issued, those of the profile's delegation with a hub profile, or every issuer's for an admin sign-in). A proven resource shows the identity, its issuer and its state (`live`, `expired` or `absent`); `cleanup` removes it once that identity has expired or been deleted. A resource that is already gone is shown as deleted, with the correlation ID of the deletion record that proves it. An unproven resource shows only the reason (the Hub never reports its owner or creator, and a resource that does not exist, or another issuer's, gets the same answer); cleanup never removes it, and a real administrator must decide. Flag: `--json`. In agent mode it runs only with a profile for another hub.
    - `residue <id>`: Print the residue report of one test identity with an admin role, live or purged: the grants and resources stamped with its issuance (a purge removes them) and the changes it made to rows without its stamp (reported, never reverted). It holds IDs and audit facts only. One identity per call. Only a human super-admin signed in interactively may read it; other callers get a named error. Flag: `--json`. Not available in agent mode or with a hub profile.
    - `revoke-all --reason <text>`: Emergency stop: revoke every test identity with an admin role on the Hub. Each is deleted, or suspended with its role bindings removed when it owns agents or is a project's last owner; its tokens stop working at once. Then restart the Hub without `--test-mode=admin` or `super-admin`. Only a human super-admin signed in interactively may run it; other callers get a named error. Flags: `--reason <text>` (required; printed with the result as the operator's record only, the Hub does not receive or store it), `--dry-run` (reads only the admin health summary and prints whether the admin tier is on and how many such identities are live; changes nothing, and does not check your super-admin authority), `--json`. If it fails partway (for example `503`), some identities may already be revoked; check with `--dry-run` and run it again (it is safe to repeat). Not available in agent mode or with a hub profile. See [Test Identities with Admin Roles](/scion/contributing/test-admin-identities/).
    - `delegate`: Manage workload issuer delegations on a test hub: the human consent step that lets the target's issuer service account issue member and viewer identities (or, on a Hub running the test admin tier, admin test identities) within your own live authority. Takes your interactive sign-in on that Hub; never an access token, an agent token or a hub profile. Not available in agent mode.
        - `create --workload-sub <unique id>`: Create a delegation pinned to the numeric unique id of the target's issuer service account (it must be in the Hub's startup allowlist `server.hub.test_identities.workload_issuers`). Flags: `--scope member|hub-admin|super-admin` (default `member`; the admin scopes need a Hub running `--test-mode=admin` or `super-admin`, a live super-admin sign-in and an allowlist entry with `max_tier: admin`), `--ttl <duration>` (member: default 8h, at most 7 days; hub-admin: default 4h, at most 8h; super-admin: default 1h, at most 2h), `--member-cap <1-5>` (member scope), `--admin-cap <n>` (hub-admin 1-2, super-admin 1), `--label <text>`, `--json`. The printed delegation id is not a secret; give it to the runner's profile with `--issuer-delegation <scope>=<id>` (an admin delegation also needs the profile's `--admin-issuer-sa`); the runner then uses `issue` or `issue-admin` (see [Test identities on another test hub](/scion/hosted/user/test-identity-target-hubs/#admin-tier-delegations-systemd-test-hubs)).
        - `list`: List your delegations. Flag: `--json`.
        - `revoke <id>`: Revoke a delegation; issuance through it stops at once.

```bash
# CI: issue a member identity, run tests with its token, then tear it down
scion hub test-identity issue --role member --ttl 30m --purpose "e2e" --out ./fixture.token --json > fixture.json
FIXTURE_ID=$(jq -r .identity.id fixture.json)
./run-e2e.sh --token-file ./fixture.token   # your test runner reads the token from the file
scion hub test-identity delete "$FIXTURE_ID" --purge
```
- `scion hub env`: Manage environment variables on the Hub. Scope defaults to your user (`scope=user`); pass `--project [<name|id>]` for project scope (a bare `--project` with no value infers the current directory's linked Hub project, or else the project selected with `scion use`, and fails if the current directory's project is not linked to a Hub), `--broker <name|id>` for Runtime Broker scope, or `--scope hub` for Hub scope.
    - `set <key>=<value>`: Set a variable.
    - `get [key]`: Get variable values. `get` and `list` honor `--format json` (as well as `--json`).
    - `clear <key>`: Remove a variable.
- `scion hub hook` (alias `psh`): Manage hub-scoped (baseline) pre-start hooks. Requires administrator privileges.
    - `list` (alias `ls`): List hub-scoped pre-start hooks.
    - `show <id-or-slug>`: Show details and script content of a hub-scoped hook.
    - `create`: Create a new hook (archives the current active hook).
        - Flags: `--name` (required, human-readable name), `--script` (required, path to shell script, or `-` for stdin), `--slug` (url-safe identifier), `--description` (optional description).
    - `update <id-or-slug>`: Update an existing hook.
        - Flags: `--name`, `--script`, `--description`.
    - `activate <id-or-slug>`: Mark an archived hook as active (archives any currently active hub-scoped hook).
    - `delete <id-or-slug>` (alias `rm`, `remove`): Delete an archived hook. Active hooks cannot be deleted.
- `scion hub messaging`: Manage hub-wide cross-project messaging settings. Requires administrator privileges.
    - `set`: Set hub-wide messaging settings.
        - Flags: `--cross-project-enabled <bool>` (enable or disable cross-project messaging), `--revision <int>` (required, optimistic concurrency revision).
    - `get`: Show the current hub-wide messaging settings and revision.
- `scion hub settings`: View and change the Hub's server configuration (operational settings, agent defaults, runtimes, profiles, harness configs, telemetry, federation) over `/api/v1/admin/server-config`. Keys are the dotted paths `scion hub settings schema` lists (for example `server.hub.public_url`, `default_max_turns`, `runtimes`); a key below a listed key (`runtimes.k8s.namespace`) changes that part of the current value and saves the whole value, so other entries are kept. Every change is compare-and-set: it sends the revision of each section it changes as read just before (`expected_revisions`), so a change made in between is reported as a conflict instead of being overwritten. Field errors are printed one per line with the key, and a conflict lists each section's expected and current revision and what was already saved. Needs a Hub admin login, or an access token on a hub boundary with `hub_config:read` (`get`, `schema`), plus `hub_config:update` for `set` and `unset`, which read the current value before saving; `unset --section NAME --reset` needs only `hub_config:update`.
    - `get [KEY]`: With no argument, list the sections with their source (`db`, `file` or `default`), revision and last change. With `KEY`, print its value; `--section NAME` prints every key of a section. Secret values are shown masked.
    - `set KEY VALUE [KEY VALUE ...]`: Change keys in one save. `VALUE` is read as YAML (`true`, `42`, `"text"`, `[a, b]`, `{k: v}`); `--string` sends values as text. `--file <path|->` reads a YAML or JSON document of keys instead; a null in it unsets the key.
    - `unset KEY [KEY ...]`: Clear keys, so the Hub uses its default. A key below a listed key (`runtimes.old`) is removed from the current value. The GCP permission-check keys and the agent role defaults cannot be cleared this way. `--section NAME --reset` deletes the section's saved values instead, so the Hub uses its startup configuration for the section (asks for confirmation; `--yes` answers it).
    - `schema [SECTION]`: List the sections and their keys (keys that apply only after a Hub restart are marked); with `SECTION`, print its JSON schema.
    - Flags on `set` and `unset`: `--revision SECTION=N` (repeatable; pin a section's expected revision), `--dry-run` (print the request body without sending it; values of secret keys are masked), `--no-validate` (send keys the schema does not list and let the Hub decide).
- `scion hub project-defaults`: View and change the Hub's defaults for new projects (for example `default_scratchpad`) over `/api/v1/admin/project-defaults`: `get [KEY]`, `set KEY VALUE ...`, `unset KEY ...`. Unknown keys are refused, since the Hub would ignore them. Needs a Hub admin login, or a hub-boundary access token with `hub_project_defaults:read` (`get`), plus `hub_project_defaults:update` for `set` and `unset`, which read the current value before saving.
- `scion hub experiments`: View and override the Hub's [experiments](/scion/reference/experiments/) over `/api/v1/admin/experiments`. Needs a Hub admin login, or a hub-boundary access token with `hub_experiments:update` (also needed to list them).
    - `list` (alias `ls`): Show each experiment's stage, default, override and whether it is on, with the settings revision.
    - `enable NAME ...` / `disable NAME ...`: Override experiments on or off hub-wide.
    - `reset NAME ...`: Remove overrides, returning experiments to their defaults. `--all` removes every override, including those of experiments the Hub no longer knows (asks for confirmation; `--yes` answers it); when the stored overrides are unreadable it also needs `--confirm-malformed`.
    - `--revision N` on `enable`, `disable` and `reset` pins the expected settings revision (default: the revision just read).
- `scion hub jira`: Configure the Hub's Jira Cloud integration over `/api/v1/jira`. Requires the `hub.jira_integration` [experiment](/scion/reference/experiments/) (while it is off the Hub answers `404`) and a Hub admin login (`hub.jira.read` to read, `hub.jira.update` to change). Not available in agent mode. `show`, `set` and `rotate-webhook-secret` honor `--format json|yaml`.
    - `show`: Show the site URL, Atlassian cloud ID (and whether it was resolved), whether webhooks and the `scion-jira` MCP server are enabled, the webhook URL, whether a webhook secret is set (and until when a previous secret stays valid), and the Rovo MCP URL.
    - `set`: Change only the fields passed: `--site-url <https://<tenant>.atlassian.net>`, `--cloud-id <uuid>` (without it, setting `--site-url` resolves the cloud ID from the site's `/_edge/tenant_info`), `--mcp-url <https-url>`, `--webhooks` / `--no-webhooks`, `--mcp` / `--no-mcp`. At least one is required. `--force` changes the site even when projects are linked to it.
    - `rotate-webhook-secret`: Generate a new webhook signing secret and print it once on stdout; it cannot be read back. A previous secret stays valid for 24 hours, so you can update Jira without dropping deliveries.
    - `service-account`: Manage the Hub's pool of Atlassian service accounts. Credentials are read only from files or stdin (`-`), never from flag values, and the Hub never returns them.
        - `list`, `show <name>`: List the service accounts; show one.
        - `add <name>`: Register one. Flags: `--client-id` and `--client-secret-file` (both required), `--mcp-api-key-file` and `--mcp-read-api-key-file` (optional read-write and read-only Rovo MCP API keys).
        - `update <name>`: Rename it (`--name`) or rotate credentials (`--client-id`, `--client-secret-file`, `--mcp-api-key-file`, `--mcp-read-api-key-file`); `--clear-mcp-api-key` and `--clear-mcp-read-api-key` remove a stored key.
        - `verify <name>`: Check the service account against Atlassian Cloud again.
        - `remove <name>`: Remove it from the pool; `--force` removes it even when projects are assigned to it.
- `scion hub scim`: Configure SCIM 2.0 identity provisioning settings and manage SCIM bearer tokens on the Hub. Requires the `hub.scim_provisioning` [experiment](/scion/reference/experiments/) (`404` while it is off) and super-admin permissions (`hub.scim.read` / `hub.scim.update`); mutations require an interactive super-admin session (`scion hub auth login`; `SCION_HUB_TOKEN` and user access tokens are refused), and updating SCIM configuration requires DB-backed operational settings (`501` in file-backed mode). Not available in agent mode; supported on Windows as a client-only Hub command. All subcommands honor `--json` and `--format json|yaml`. See [SCIM Provisioning](/scion/hosted/single-node/scim/).
    - `config` (defaults to `show` when run without a subcommand): Inspect or update the Hub's SCIM 2.0 provisioning configuration.
        - `show`: Display the current configuration (`enabled`, `delete_mode`, `max_tokens`, `token_max_expiry_days`, `rate_limit_per_minute`) and derived SCIM Base URL (`<hub-endpoint>/scim/v2`).
        - `set`: Partially update SCIM configuration; only flags explicitly passed are sent, and at least one is required: `--enabled=<true|false>`, `--delete-mode <deactivate|safe_delete>`, `--max-tokens <int>`, `--token-max-expiry-days <int>`, `--rate-limit <int>` (requests per minute).
    - `tokens` (alias `token`): Manage SCIM 2.0 bearer tokens used by identity providers against `/scim/v2`.
        - `list`: List SCIM bearer tokens. Flags: `--include-revoked`, `--limit <int>` (default `100`, positive integer), `--cursor <string>`.
        - `create`: Create a new SCIM bearer token and print the raw token value once to stdout (cannot be retrieved later). Flags: `--name <string>` (required), `--expires-in-days <int>` (positive integer) or `--expires-at <RFC3339>` (mutually exclusive).
        - `revoke <id>`: Revoke a SCIM bearer token immediately (remains visible in listings with `--include-revoked`).
        - `delete <id>`: Permanently delete a SCIM bearer token. Prompts for confirmation on a TTY unless `--yes` (`-y`) or `--force` is passed (required non-interactively).
- None of `scion hub settings`, `scion hub project-defaults` or `scion hub experiments` is available in agent mode.

### `scion service-accounts`

Manage GCP service accounts registered with the Hub (aliases `service-account`, `sas`). Scope comes from the root `--global` flag: with `--global` the commands address hub-scoped accounts, which belong to no project and are assignable from every project; without it they address the current project's accounts.

- `add <email>`: Register an existing GCP service account. Any current hub member may register a hub-scoped account (`--global`). A hub-scoped account can be assigned only while `gcp_iam_check_mode` is `enforce`; see [Hub-Scoped Service Accounts](/scion/hosted/ha/permissions/#hub-scoped-service-accounts).
    - Flags: `--gcp-project <id>` (required), `--name <string>` (display name).
- `list` (alias `ls`): List accounts at the selected scope. Flags: `--assignable` (the accounts assignable to an agent in this project: its own plus every hub-scoped account; not valid with `--global`), `--json`.
- `show <id>` (aliases `get`, `describe`): Show one account, including whether the Hub's impersonation check passed and, if not, why.
- `verify <id>`: Re-run the Hub's check that its identity holds `roles/iam.serviceAccountTokenCreator` on the account.
- `remove <id>` (aliases `rm`, `delete`): Remove the registration from the Hub. The GCP service account itself is not deleted. The Hub refuses (`409 sa_in_use`) while a default points at the account (a project default, a per-profile default or the Hub default) and the command prints what references it. Agents that reference the account do not block removal; they fail at their next start. On success the command lists the cleanup the Hub cannot do: the Runtime Broker mapping, the Kubernetes ServiceAccount, the IAM bindings and, for a minted account, the account itself, which is kept in GCP.
    - `--force`: Clear the project and per-profile defaults that point at the account (those you may update), then remove it. A cleared `assign` default becomes `block`. The Hub default is never cleared: a Hub admin must change it.

### `scion tunnel`

Open a tunnel from your machine to a port inside an agent, or to the agent's SSH service, through the Hub. Requires the `hub.conduit` [experiment](/scion/reference/experiments/) on the Hub and an agent with a Conduit session. See [Tunnels from your machine](/scion/hosted/user/port-forwarding/#tunnels-from-your-machine-scion-tunnel).

**Usage:** `scion tunnel <agent> (--port N [--local-port L] | --ssh) [--stdio]`

- **Flags:**
    - `--port <int>`: Agent-local TCP port to reach (on the agent's loopback address).
    - `--local-port <int>`: Local port to listen on. Default: a random free port.
    - `--ssh`: Reach the agent's SSH service instead of a port.
    - `--stdio`: Carry the tunnel on stdin and stdout instead of a local listener, for use as an ssh `ProxyCommand`.
    - `--known-hosts <path>`: With `--ssh`, the absolute path of the known-hosts file holding the agent's pinned host key, for the host-key hint only. Requires `--host-key-alias`. Written into Host blocks by `scion vscode`.
    - `--host-key-alias <host>`: With `--ssh`, the name of the pin in `--known-hosts` (the Host block's `HostKeyAlias`). Requires `--known-hosts`.

By default the tunnel listens on `127.0.0.1` and prints the address it forwards to stderr. `--hub` and `--project` make the command independent of the working directory (when `--global` and `--project <project>` are both given, `--project` is used; `--global` alone or with `--project global` gives no project). When a token from the environment gets an agent not-found error (exit `4`) and its project list is empty, the error notes that the token may lack the `project:list` scope. The command never prompts. Exit codes: `0` success, `1` other error, `2` usage error, `3` no usable credential or identity changed, `4` agent not found, `5` not permitted, `6` Hub unreachable or unavailable, `7` tunnel closed by policy, `8` tunnel limit reached, `9` agent not running, `10` agent unreachable, `11` Hub does not support tunnels, `129` hangup (`SIGHUP`), `130` interrupted, `143` terminated. A listener that gets `3`, `4`, `5` or `11` for a new connection stops accepting connections. It exits with that code once its open connections have ended. A stopped agent (`9`) refuses only that connection, and the listener keeps listening. With `--ssh`, the command prints a one-line hint when the agent's host key no longer matches its pin. Without `--known-hosts` it reads the `scion ssh-config` pins. The hint never changes host-key verification: ssh's `StrictHostKeyChecking` and the Host block's `UserKnownHostsFile` remain the only check.

```bash
scion tunnel my-agent --port 5173
scion tunnel my-agent --port 5173 --local-port 8080
scion tunnel --stdio --ssh --hub https://hub.example.com --project my-project my-agent
```

- `scion tunnel status [--json]`: Show the open tunnels and `--local-port` listeners of your running `scion tunnel` processes: the Hub endpoint, the credential identity (kind, subject and scope, never the secret; `hub` scope for the development token), the session IDs, the open listeners (`Listeners` table with a `LOCAL PORT` column in text, `listeners` with `local_port` in `--json`), and the open tunnels. With `--hub`, only tunnels to that Hub are shown. Reads local state only and never prompts.

### `scion ssh`

Open an SSH session to an agent with your system `ssh` client. The connection runs through `scion tunnel --ssh --stdio` as the `ProxyCommand`, and the agent's host key is taken from the Hub, so no keys or `known_hosts` entries need to be set up first. Same requirements as [`scion tunnel`](#scion-tunnel) with `--ssh`. Not available in agent mode.

**Usage:** `scion ssh [flags] <agent> [<command>...]`

- `<agent>` is an agent in the current project, `<project>/<agent>`, or the only agent with that name across all projects. The Hub and project are resolved as for `scion tunnel`, including the project selected with `scion use` (and honoring `--project` when combined with `--global`).
- Flags for `scion ssh` (such as `--hub` and `--project`) go before the agent. Everything after the agent is the remote command and is passed to `ssh` unchanged, flags included (a `--` right after the agent is dropped).
- The command never prompts for authentication, registration or sync. It returns the remote command's exit status, `129` on `SIGHUP`, `143` on `SIGTERM`, or `255` for a local or connection failure (including a usage or flag error), with the reason on one stderr line (naming `--hub <endpoint>` in the login hint when credentials are missing or refused). On Unix it catches `SIGHUP` and `SIGTERM`, passes the signal on to the child `ssh` process, and kills `ssh` if it has not exited within 5 seconds (on non-Unix systems only `SIGTERM` is caught and `ssh` is killed).

```bash
scion ssh my-agent
```

```bash
scion ssh my-agent git status
```

### `scion ssh-config`

Print or install SSH Host blocks for reaching agents through `scion tunnel`, for example for VS Code Remote-SSH or plain `ssh`. Not available in agent mode.

**Usage:** `scion ssh-config [flags] [<agent>]`

- Flags: `--write`; `--hub` and `--project` work as for `scion tunnel` (honoring `--project` when combined with `--global`, and naming `--hub <endpoint>` in the login hint).

- Each agent gets a Host named `scion.<hub-label>.<project>.<agent>` whose `ProxyCommand` runs `scion tunnel` with the Hub and project pinned, and whose host key is pinned in a known-hosts file kept by Scion, where `<hub-label>` is derived from the Hub's host name (not its hub-list nickname).
- With no agent, every agent the Hub lists across all projects is included. With an agent, only that agent's block is updated.
- Without `--write`, the files are printed to stdout and nothing is written. With `--write`, the blocks are installed in `~/.ssh/config.d/scion-<hub-label>`, the host keys in `~/.scion/ssh/known_hosts-<hub-label>`, and one `Include` line is added at the top of `~/.ssh/config`. Regenerating without an agent removes the blocks of agents that are no longer listed; if the listing fails or is incomplete, nothing is written.
- Exit codes: `0` success, `1` other error, `2` usage error (bad flags or arguments, or an agent name found in several projects), `3` no usable or refused credential, `4` agent not found, `5` not permitted, `6` Hub unreachable or unavailable.

Tunnel streams opened this way are re-checked with the same authorization as when the tunnel was opened, and close when your access is withdrawn.

### `scion vscode`

Open VS Code Remote-SSH on an agent's `/workspace` through the Hub, without editing `~/.ssh/config`. It sits alongside `scion ssh-config` and does not replace it. Requires the `hub.conduit` [experiment](/scion/reference/experiments/) on the Hub. Not available in agent mode.

**Usage:** `scion vscode <agent> [--path <dir>] [--prune]`

- **Flags:**
    - `--path <dir>`: Remote folder to open. Default: `/workspace`.
    - `--prune`: Also remove the Host blocks and pins of this Hub's agents that no longer exist, from a complete listing only. The agent named is still written and opened; with an incomplete listing nothing is changed and VS Code is not started.

The Hub and project are resolved as for `scion tunnel`, including the project selected with `scion use`. Each run writes the agent's Host block and pinned host key into `~/.scion/vscode/ssh_config` and `~/.scion/vscode/known_hosts` and keeps every other agent's entries. Its ProxyCommand passes `--known-hosts` and `--host-key-alias`, so a recreated agent is reported with the command that refreshes it: `scion vscode --hub <endpoint> --project <project> <agent>`. It checks the agent with one SSH tunnel, then runs `code --user-data-dir ~/.scion/vscode/user-data --remote ssh-remote+scion.<hub-label>.<project>.<agent> <path>`, where `<hub-label>` is the label a `scion ssh-config` include file already records for this Hub, or else one derived from the Hub's host name that no other Hub's entries use. That user data directory's `settings.json` sets `remote.SSH.configFile`, which is application-scoped and cannot be set per profile; your own VS Code settings are never changed, and extensions are shared. The command never prompts. Exit codes are those of `scion tunnel`; `1` when `code` is missing or fails to start, or when the user data `settings.json` has comments and does not already hold the managed values (the error names the file).

Terminals in these windows open in the agent's tmux session: the default `Scion agent` profile joins it with the `agent` window selected, `Scion shell` selects the `shell` window, and `Container shell` is a plain login shell; VS Code's auto-detected `tmux`, `bash`, `zsh` and `sh` profiles are hidden. Switch windows with `Ctrl-b n`. Closing a terminal leaves no extra tmux session behind, and switching windows does not move the web terminal. If the agent has no tmux session, the Scion profiles open a login shell instead. The scion profiles in that `settings.json` are reset on every run; a default terminal or keybinding choice you make there is kept.

```bash
scion vscode my-agent
scion vscode my-project/my-agent --path /workspace/web
```

#### Troubleshooting: new files do not appear in the explorer

**Symptom:** in a `scion vscode` window, files created outside the explorer (from a terminal, or by the agent) do not show up until you click Refresh in the explorer.

**Cause:** VS Code's file watcher runs inside the agent container and needs an inotify instance. With Docker or Podman, every agent container runs as the Runtime Broker's host user (no user-namespace remapping), so all of them share that user's `fs.inotify.max_user_instances` limit (often 128). On a busy Runtime Broker host the limit can run out, and the watcher then stops without a visible error. `max_user_watches` is usually already high, but it can run out too on workspaces with many directories.

**Confirm:** in the VS Code Output panel, the "Log (Remote Server)" or "File Watcher" channel shows inotify errors such as `EMFILE` ("Too many open files") or "unable to watch", and Refresh brings the files back. `ENOSPC` means `max_user_watches` ran out instead. On the Runtime Broker host, `scion doctor` reports the limits and their current use as its `inotify-limits` check.

**Fix:** a host administrator raises both limits on the Runtime Broker host, for example `sudo sysctl -w fs.inotify.max_user_instances=8192 fs.inotify.max_user_watches=524288`, and keeps them in a file under `/etc/sysctl.d/` (see [Scaling a Broker Host: inotify Limits](/scion/hosted/ha/runtime-broker/#scaling-a-broker-host-inotify-limits)). No restart is needed. Then reload the VS Code window (**Developer: Reload Window**). No `scion vscode` setting affects file watching: the command sets only `remote.SSH.configFile` and the terminal profiles, and sets the default terminal profile and `terminal.integrated.sendKeybindingsToShell` only when they are unset.

### `scion expose` / `scion unexpose`

Register or remove an agent-local HTTP port with the Hub's port forwarding proxy. Run these inside an agent container: they act as the calling agent, using its own Hub identity, and fail with `must be run inside an agent container with a hub connection` anywhere else. Available in agent mode. They need no local project. See [Manual Port Management](/scion/hosted/user/port-forwarding/#manual-port-management).

**Usage:** `scion expose <port> [--label <text>] [--host <addr>]`, `scion expose --list`, `scion unexpose <port>`

- **Flags (`expose`):**
    - `--label <string>`: Optional label to identify the service.
    - `--host <string>`: Local host to forward to. Default: `127.0.0.1`.
    - `--list`: List the agent's exposed ports (port, label, proxy URL) and the auto-expose status instead of exposing one.

Both commands are idempotent: exposing a port that is already exposed, or unexposing one that is not, succeeds. They replace `sciontool expose` and `sciontool unexpose`, which now print a message naming the `scion` command and exit `1`.

```bash
scion expose 8080 --label my-web-app
scion expose --list
scion unexpose 8080
```

## Artifacts

### `scion artifact`

Publishes files as artifacts and fetches them by reference (`scion://artifact/<id>[@<seq>]`). Available in agent mode, except `share`, `grants` and `delete`. An unknown subcommand is an error, also with `--help`: `scion artifact nosuch --help` exits non-zero with `unknown command`, as do `scion hub nosuch --help` and `scion config nosuch --help`. See [Artifacts](/scion/reference/artifacts/) for access rules and the API.

- `scion artifact publish <file|folder>`: Publish a file or folder in the current project; prints its reference, version and web page URL.
    - Flags: `--title <title>` (set when the artifact is created; default: the entry file's name), `--key <key>` (publishing again under the key adds a version), `--note <text>`, `--entry <path>` (a folder's entry file), `--app` (opt an HTML bundle into interactive artifact app mode by validating `scion-app.json` on finalize; requires `hub.artifacts_apps` and the owning agent's `project:artifact:app:publish` and `project:artifact:app:respond` scopes).
    - With `--review <ref>`, when the Hub refuses the review because it changes text outside its marks, the CLI prints each differing region of each file. A region that differs only in whitespace is labelled `(whitespace only)` and shows tabs as `→`, trailing spaces as `·` and line ends as `⏎`; a change to the final newline is named, and an empty side prints `(no lines)`. See [Reviews](/scion/reference/artifacts/#reviews).
- `scion artifact app <subcommand>`: Fetch and respond to interactive artifact app requests, manage owner-private deterministic exec handlers, and read or write shared app state (requires `hub.artifacts_apps`; available in agent mode on Unix, not enabled on Windows).
    - `get <artifact-id> <request-id>`: Fetch an active interactive app request (`--format json`).
    - `respond <artifact-id> <request-id> [--error cannot_answer]`: Submit a JSON `{"result": ...}` (with optional `"state"`) from stdin or the bounded `--error cannot_answer` response.
    - `handler set <artifact-id> [--action <name>|*] [--timeout 30] [--workdir ~] -- <cmd> [args...]`: Register or update an owner-private deterministic exec handler.
    - `handler list <artifact-id>`: List registered handlers (`action`, `argvDigest`, `workdir`, `timeoutS`, `updatedAt`).
    - `handler clear <artifact-id> [--action <name>|*]`: Remove a registered handler and return routing for that action to normal LLM delivery.
    - `handler test <artifact-id> --action <name> [--input '<json>']`: Self-test a registered deterministic exec handler end to end through the Hub dispatch path (`POST /api/v1/artifacts/<artifact-id>/app/handlers/test`). Validates the action and input against the published manifest schema, runs the handler via Conduit exec, waits for it to respond, and exits non-zero on any validation or handler failure. Pass `--input '-'` to read input JSON from stdin, omit `--input` (or pass `'{}'`) for zero-input actions, and pass `--format json` for machine-readable output.
    - `state get <artifact-id>` / `state set <artifact-id>`: Read or update the Hub-managed shared state snapshot for a stateful interactive app.
- `scion artifact build-pack <subcommand>`: List and fetch versioned HTML artifact build packs from the Hub-wide or current project-private catalog (requires `hub.artifact_build_packs`; available in human and agent modes on Unix, not enabled on Windows; admin catalog operations—validate, install, retire, export—are reserved for the Web UI).
    - `list`: List active build packs visible to the current project. Flags: `--scope <hub|project>` (filter by catalog scope), `--kind <html|review|app>` (filter by pack kind), `--limit <n>` (page size, default 25, max 100), `--cursor <c>` (pagination cursor from a previous call), `--json`.
    - `get <id>@<version>`: Download, validate in memory (manifest identity and SHA-256 digest), and unpack a pack's `source/` files (with fixed `0644` permissions) into a new directory without replacing an existing path. Flags: `--scope <hub|project>` (required; always explicit so a project pack cannot silently shadow a Hub pack of the same ID and version), `--dest <new-dir>` (required; must name a new directory), `--json`.
- `scion artifact get <ref>`: Write an artifact's entry file to stdout, or with `--out` the file or the whole bundle.
    - Flags: `--out`, `-o <path>` (a file, an existing directory for a single file, or the directory a bundle is written into), `--force` (replace files that already exist under `--out`).
- `scion artifact versions <ref>`: List an artifact's versions, newest first; the current one is marked `*`. Discarded versions (a rejected or stale review, or an upload not finished in time) are listed among them by number with their reason, so gaps in the numbering are explained.
- `scion artifact comments <ref>`: List the comments, suggested changes and highlights of a review as entries: kind, file, line and column, the text it is about, the comment or suggested text, and the review's author and time, after the review's note. A bare `<id>` or `scion://artifact/<id>` lists the newest review (and prints `Using <ref>@<seq> (review)` on stderr); `<id>@<seq>` or `scion://artifact/<id>@<seq>` must name a review version. `--format json` prints one object with `schemaVersion` `1`. The same access rules apply as for `get`. See [Listing review comments](/scion/reference/artifacts/#scion-artifact-comments-ref).
- `scion artifact list`: List the artifacts you can read, newest first: those you own, those shared with you, and those homed in projects whose artifacts you may read. Each line shows the reference, title, current version, why you see it (`owned`, `project` or `shared`), its review state (`STATE` column: `review on latest`, `review requested`, `review in draft`, comma-joined when multiple apply, or `-` when none), and when it last changed; one page is printed unless `--all` is given.
    - Flags: `--mine` (only artifacts you own; mutually exclusive with `--owner`), `--owner <me|agent:<id>>` (only artifacts owned by `me` or the named agent; mutually exclusive with `--mine`), `--project-id <id>` (only artifacts homed in, or shared with, that project), `--shared` (only those shared with you, or with `--project-id` with that project, from elsewhere), `--reviewed` (only artifacts whose current version is a review), `--requested` (only artifacts where your review has been requested), `--drafts` (only artifacts where you have a saved review draft), `--query <query>` (unified [filter query](/scion/reference/filter-queries/) such as `is:reviewed project:my-proj owner:agent:<id>` or plain title/key text; max 512 bytes, 200 runes text, 20 distinct `project:` values; invalid queries return `400 invalid_filter_query`), `--limit <n>` (page size), `--all` (follow every page), `--cursor <c>` (start at the page a previous `--format json` list returned as `nextCursor`).
- `scion artifact drafts [list|pull|rm]`: Manage your own saved artifact review drafts (requires the `hub.artifacts_review_drafts` experiment; available in human and agent modes). `scion artifact drafts` (or `scion artifact drafts list`) prints a metadata-only table of your saved drafts (omitting any artifact you can no longer read or review; `--json` prints the raw response). `scion artifact drafts pull <ref>` fetches your draft body and writes it to a private local file (`0600` on Unix, owner-only ACL on Windows) using a safe file name derived from the entry path (or `--out <path>`), refusing to overwrite an existing file without `--force`. `scion artifact drafts rm <ref> [--rev <n>]` deletes your saved draft (optionally conditional on revision `n`). There is no CLI push command. See [Review drafts](/scion/reference/artifacts/#review-drafts).
- `scion artifact view <ref>`: Print a short-lived link that shows a version whose entry is HTML, the way the web UI shows it, and when it expires (30 minutes unless the Hub says otherwise). When `server.hub.content_url` is configured on the Hub, the link opens on the content host (falling back to the Hub origin when unset). It never opens a browser. A version whose entry is not HTML has no view. In agent mode it prints the version and the expiry but not the link; `--show-link` prints the link too. In human mode the link is always printed.
    - Flags: `--show-link` (print the link in agent mode too), `--check` (also read the version's HTML files and report every `href` or `src` that names no file of the version, including links that start with `/` or climb above the bundle's top folder, and exit non-zero if there is one; links with a scheme, to another host or to a fragment of the same page are not checked, and a link that cannot be parsed is reported; a `<base href>` is not taken into account).
- `scion artifact share <ref>`: Create a share link and print it, with its expiry and the command that revokes it. Active links can also be re-copied or extended by their creator in the web UI. Only the artifact's owner, a user with an admin grant, or, on an agent-owned artifact, a steward (the recorded delegating user while active and holding a role that reads in the home project, a home-project owner, or a super-admin) can share it; not available in agent mode, and the Hub refuses agents. See [Share links](/scion/reference/artifacts/#share-links).
    - Flags: `--ttl <n>h|<n>d` (link lifetime; default: the Hub's, 7 days unless changed; a lifetime above the Hub's maximum, 30 days unless changed, is rejected, not shortened), `--list` (list the active links instead), `--revoke <link-id>` (revoke one instead).
- `scion artifact grants <ref>`: List an artifact's grants (id, subject, permission, created), or add, change or remove one. The artifact's owner or a user with an admin grant can see or change its grants. On an artifact owned by an agent, its stewards (the recorded delegating user while active and holding a role that reads in the home project, home-project owners, and super-admins) can also list grants, add or change `read`, `write` and `review` grants (not `admin`), and remove grants. Not available in agent mode, and the Hub refuses agents. See [Grants](/scion/reference/artifacts/#grants).
    - Flags: `--add <subject>` with `--permission read|review|write|admin` (subjects `user:<id>`, `agent:<id>` or `project:<id>`; review is for users only; a subject that already has a grant gets the new permission), `--notify` (with `--add` for a `user:<id>` subject: tell the user about a new or raised grant via an in-app `artifact_grant` notification; prints a second line, `notified` or `not notified (<reason>)` where `<reason>` is the `notifySkipped` value, or includes `notified` and `notifySkipped` in JSON output), `--remove <grant-id>`.
- `scion artifact transfer <ref> --to <agent>`: Transfer ownership of an agent-owned artifact to another eligible agent in the same project (requires the `hub.artifacts_transfer` [experiment](/scion/reference/experiments/), on by default). Available in human mode (for stewards — project owners, super-admins, or the owning agent's delegating user — using an interactive session or dev credential, to an agent they control) and in agent mode (for the live owning agent holding `project:artifact:write` in the home project, to a direct delegation child it created). `<ref>` must omit `@<seq>`, and `--to` (agent ID, slug, or name) resolves only against `GET /api/v1/artifacts/{id}/transfer-targets`. See [Ownership transfer](/scion/reference/artifacts/#ownership-transfer).
    - Flags: `--to <agent>` (required), `--clear-key` (clear the artifact's `--key` into `former_key` if the target agent already owns a live artifact with the same key in the project), `--yes` (skip confirmation; required when stdin is not a terminal unless `--non-interactive` is set), `--format json`.
- `scion artifact delete <ref>`: Delete an artifact after confirming (`--yes` skips the prompt; required when stdin is not a terminal). Its grants and share links end with it and its files are removed after the hub's grace period; there is no undelete. The artifact's owner, a user with an admin grant on it, an admin of its home project, or, on an agent-owned artifact, its recorded delegating user (while active and holding a role that reads in the home project) can delete it; not available in agent mode, and the Hub refuses agents. See [Deletion](/scion/reference/artifacts/#deletion).

## Notification Management

### `scion notifications`

Manages notifications and notification subscriptions (aliases: `notification`, `notif`).

- `scion notifications`: List your recent unacknowledged notifications.
    - Flags: `--all` (include acknowledged notifications), `--json` (format output as JSON).
    - A notification about an artifact is followed by a line with its `scion://artifact/` reference. A review of your artifact (kind `artifact_review_summary`, status `ARTIFACT_REVIEW_SUBMITTED`) also shows the start of the reviewer's note, in quotes, on its own line (see [Reviews](/scion/reference/artifacts/#reviews)). A notification for an artifact grant with `--notify` has kind `artifact_grant` and status `ARTIFACT_REVIEW_REQUESTED` (`review`) or `ARTIFACT_SHARED` (`read`, `write`, or `admin`; see [Grants](/scion/reference/artifacts/#grants)).
- `scion notifications ack [id]`: Acknowledge one or all notifications.
    - Flags: `--all` (acknowledge all unacknowledged notifications).
- `scion notifications subscribe`: Subscribe to notifications for a specific agent or all agents in a project.
    - Flags:
        - `--agent <name-or-id>`: Subscribe to specific agent.
        - `--project <name>`: Specify project (inferred from context if omitted).
        - `--triggers <triggers>`: Trigger activities to subscribe to. This flag is **repeatable** and also accepts a **comma-separated list** of triggers (e.g., `--triggers COMPLETED,WAITING_FOR_INPUT --triggers LIMITS_EXCEEDED`). Default: `COMPLETED,WAITING_FOR_INPUT,LIMITS_EXCEEDED`. Strict empty-value validation is enforced.
- `scion notifications unsubscribe [id]`: Remove a subscription by ID, or pass `--all` (with `--project`) to remove all subscriptions in a project.
    - Flags: `--all` (remove all subscriptions in the project), `--project <name>`.
- `scion notifications update <id>`: Update a subscription's trigger activities.
    - Flags:
        - `--triggers <triggers>`: Trigger activities to update (required). This flag is **repeatable** and also accepts a **comma-separated list** of triggers (e.g., `--triggers COMPLETED,WAITING_FOR_INPUT --triggers LIMITS_EXCEEDED`). Strict empty-value validation is enforced.
- `scion notifications subscriptions` (alias `subs`): List your active notification subscriptions. Runs inside or outside a local `.scion` directory. By default, filters to the active Hub project resolved in standard CLI order: `--project`/`-g` (a linked local project path, or a Hub project ID, slug, name, or git URL) or `--global`, then the agent container environment (`SCION_PROJECT_ID`), then a linked directory project's Hub project ID, then the `scion use` context project (outside a local project directory), then `~/.scion` if linked to a Hub project. An unlinked directory checkout is never sent as a Hub project filter; instead, all accessible subscriptions are listed with a note on stderr in text mode. When a project filter returns no subscriptions, the output names the filtered project and suggests `--all`.
    - Flags: `--all`, `-a` (list subscriptions across all projects; cannot be combined with `--project`/`-g` or `--global`), `--project`, `-g <project>` (filter by project), `--json` (format output as JSON).

## Scheduling

### `scion schedule`

Manage one-shot scheduled events and recurring cron schedules on the Hub for the active project (requires Hub mode; available in both human and agent mode). See [Scheduling](/scion/hosted/user/scheduling/) for event types, time zones, exec prerequisites, and authority rules.

- `scion schedule create [-- <argv...>]`: Schedule a one-shot event. Requires timing (`--in <duration>` or `--at <ISO-8601>`) and `--agent <name>` (when run inside an agent, `--agent` defaults to the calling agent). Text output prints a `cancel with: scion schedule cancel <id>` hint.
    - Flags:
        - `--name <name>`: Optional label for the scheduled event (shown in `list` and `get`, and accepted by `cancel <name>` when unique among visible pending events).
        - `--in <duration>`, `--at <ISO-8601>`: Relative delay (for example `30m`, `1h`) or absolute fire timestamp (mutually exclusive; one required).
        - `--type <message|exec>`: Event type (default: `message`; `exec` requires the `hub.conduit` and `hub.exec_schedules` experiments on the Hub).
        - `--agent <name>`: Target agent name (required outside an agent; defaults to the calling agent in agent mode).
        - `--message <text>`: Message body (`message` events only; required for `message`, rejected with `--type exec`).
        - `--interrupt`: Interrupt the target agent (`message` events only; rejected with `--type exec`).
        - `--wake`: Resume the target agent if it is suspended when a `message` event fires (`message` events only; requires permission to start it; stopped agents are not resumed; rejected with `--type exec`).
        - `--timeout <duration>`: Command timeout as a whole-second duration from `1s` to `60m` / `3600s` (default `60s`; `exec` events only, rejected with `--type message`).
        - `--capture-output <none|json|tail>`: Opt-in bounded output capture (`none` default, `json` stdout-only up to 64 KiB, or `tail` merged stdout/stderr last 64 KiB; `exec` events only, rejected with `--type message`). Captured output is stored as written without secret redaction.
        - `-- <argv...>`: Command arguments executed directly without a shell (`exec` events only; `1`–`64` non-NUL arguments, non-empty `argv[0]`, at most `4,096` bytes per argument and `16,384` bytes total; rejected with `--type message`).
- `scion schedule create-recurring [-- <argv...>]`: Create a recurring cron schedule. Requires `--name`, `--cron`, and `--agent`.
    - Flags:
        - `--name <name>` (required): Unique schedule name within the project.
        - `--cron "<min> <hour> <dom> <mon> <dow>"` (required): Standard 5-field cron expression (zone prefixes `CRON_TZ=` and `TZ=` are rejected).
        - `--time-zone <IANA-zone>`: IANA time zone in which `--cron` is evaluated (for example `America/Los_Angeles`; defaults to `UTC` when omitted; displayed next-run times follow `--tz` / display zone).
        - `--type <message|exec>`, `--agent <name>`, `--message <text>`, `--interrupt`, `--wake`, `--timeout <duration>`, `--capture-output <none|json|tail>`, `-- <argv...>`: Same event parameters and validation rules as `create`.
- `scion schedule list`: List recurring schedules and one-shot events in the project. The one-shot events table shows `ID`, `NAME`, `TYPE`, `TARGET` (target agent name/ID or template), `STATUS`, `FIRE AT`, `CREATED`, and `MESSAGE` (a truncated excerpt of the message, task, or exec command, or `<redacted>`). When caller-scoped (`scope: "caller"` or authenticated with an agent token), the Hub returns only schedules and events whose recorded authority is that agent, and text mode prints `Note: showing only schedules and events held by this agent (other project schedules are hidden).` on stdout. When either section is truncated, a notice is written to stderr in both table and `--format json` modes, and `--format json` includes `truncated` on each returned section (`events` / `schedules`).
    - Flags:
        - `--agent <name>`: Filter one-shot events and recurring schedules by target agent name (or slug) or ID.
        - `--show <all|events|recurring>`: Filter by resource type (default: `all`).
        - `--status <status>`: Filter by status (`pending`, `waiting`, `firing`, `fired`, `skipped`, `cancelled`, `expired`, `failed`, `active`, `paused`).
        - `--type <message|dispatch_agent|exec>`: Filter one-shot scheduled events by event type.
        - `--limit <int>`: Maximum number of events and schedules to show per section (default `50`). Must be a positive integer; cannot be combined with `--all`.
        - `--all`: Return all events and schedules without a limit. Cannot be combined with `--limit`.
- `scion schedule get <id>`: Inspect a one-shot event or recurring schedule by full UUID or unique UUID prefix. For `exec` events and schedules, displays `Command` (or `<redacted, N args, sha256:...>` when redacted), `Timeout`, `Capture` (when set), and `execSummary` fields (`Outcome`, `Exit Code`, `Duration`, `Output`, `Capture`, `Out Status` on events; `Last Outcome` and `Last Exit Code` from the latest history entry on recurring schedules). For capacity-blocked wakes (`waiting` or terminal capacity failures), displays retry count, next retry (while waiting), retry-until deadline, and failure reason (such as `broker_capacity`); `list` and `history` also annotate `waiting`, `failed`, and `expired` statuses with structured failure reasons and retry counts.
- `scion schedule events output <event-id>`: Fetch the captured output of an `exec` scheduled event (requires live `agent.attach` on the target agent; available in both human and agent mode). Prints pretty-printed JSON for `json` mode or raw text for `tail` mode; pass `--json` for the full response envelope.
- `scion schedule cancel <id-or-name>`: Cancel a `pending` one-shot event (accepts full UUID, unique UUID prefix, or unique event name among the caller's visible pending events; lists candidates when ambiguous).
- `scion schedule pause <id>`, `scion schedule resume <id>`, `scion schedule delete <id>`: Pause, resume, or delete a recurring schedule by full UUID or unique UUID prefix. Resuming a schedule records the caller's authority (and for `exec` schedules, requires live `agent.attach` on the stored target).
- `scion schedule run <id>`: Trigger a recurring schedule once immediately by full UUID or unique UUID prefix without changing its cron timing (`nextRunAt`) or status (paused schedules stay paused). Records a manual run (`"manual": true`) under the caller's live authority (requires `scheduled_event.update` plus live target authorization for the event type). For `exec` schedules, polls the run to completion and prints its status and, when output capture is enabled and the caller has live `agent.attach`, the captured output. Available in both human and agent mode; pass `--json` for the event and optional `execOutput` JSON envelope.
- `scion schedule history <id>`: Show recent execution history for a recurring schedule by full UUID or unique UUID prefix (adds `OUTCOME`, `EXIT`, `DURATION`, and `OUTPUT` columns when any entry is an `exec` run).

When an agent caller looks up an unknown ID prefix or receives `409`, `404`, or `403` from a Hub without a caller-scope hint, the CLI appends a caller-scope hint explaining that schedules and events held by another principal are hidden from agent lists and return `403` by ID (and that `get`, `pause`, `resume`, `run`, `delete`, and `history` take an ID or ID prefix rather than a schedule name).

### `scion trigger`

Manage project event triggers, received trigger events, signed webhook ingress endpoints, and trigger rule presets on the Hub (requires the `hub.triggers` [experiment](/scion/reference/experiments/) on the Hub; GitHub triggers also require `hub.github_triggers`, Jira triggers also require `hub.jira_integration` and `hub.jira_triggers`, chat triggers also require `hub.chat_triggers`, and agent lifecycle triggers also require `hub.lifecycle_triggers`; available in both human and agent mode unless noted, and every subcommand accepts `--json` / `--format json`).

- `scion trigger create`: Create an event trigger attached to a webhook endpoint (`--webhook <id|name>`), the project's GitHub App source (`--github`, which requires at least one `--type`, such as `github.issue_comment.created`), a bound chat conversation (`--chat <conversation-id>`, where `<conversation-id>` is a conversation UUID or `conv:<uuid>`, defaults `--type` to `chat.message.text`, and never binds implicitly), or the project's `agent_lifecycle` source (`--lifecycle`, which requires at least one `--type`, such as `agent.stalled`; `--webhook`, `--github`, `--chat`, and `--lifecycle` are mutually exclusive). Flags: `--name`, `--description`, repeatable `--action <message|dispatch-agent|github.comment|react>` (1–8 ordered actions; group each action's flags after its `--action`), `--emoji <glyph|shortcode>` and repeatable `--by-answer <answer>=<emoji>` (for `react` actions; at least one required; requires `--chat`), `--agent <name|id>`, `--message <text>`, `--interrupt`, `--wake`, `--plain`, `--offline <skip|queue>`, `--queue-ttl <duration>`, `--history <1..50>` and `--history-since <duration>` (`<= 24h`; chat-source `message` actions only), `--template <name>`, `--task <text>`, `--task-file <path>`, `--agent-name <template>`, `--on-name-conflict <suffix|skip>`, `--branch <template>`, repeatable `--label key=value`, `--ephemeral`, `--reuse-message <template>`, `--ack-comment <body>` (for `dispatch-agent` rules; requires `--github`), `--github-token <installation|user_preferred>`, `--agent-role <role>`, `--comment <body>` (shorthand for `--action github.comment`; requires `--github`), `--reply-in-thread` (requires `--comment`), `--include-agent-messages` (for `--chat` triggers; default `false`), repeatable `--allow <path>`, repeatable `--type`, repeatable `--where [<dialect>:]<expr>` (ordered AND with short-circuit; `system_one:` requires a JSON envelope against the `trigger` content environment: `event.type`, `event.source_kind`, `event.subject`, `event.attributes`, `event.payload` + optional `payload_paths`) or `--where-file <path>`, `--subject <cel>`, `--on-subject <new|skip|reuse>`, `--coalesce <duration>`, `--max-per-minute <N>`, `--max-concurrent <N>`, `--notify-user[=false]`, `--notify-agent <name|id>`, `--notify-on <failed,refused,expired[,skipped]>`.
- `scion trigger update <id|name>`: Partially update an existing event trigger (`PATCH`). Updates trigger fields (`--name`, `--description`, `--webhook`/`--github`, `--type`, `--where`/`--where-file`, `--subject <cel>`, `--on-subject <new|skip|reuse>`, `--coalesce <duration>` where `0` or `0s` clears the window and max is `10m`, `--max-per-minute`, `--max-concurrent`, `--revision <N>` for optimistic concurrency against the trigger's `revision`, `--notify-user`/`--notify-agent`/`--notify-on`, and repeatable `--action` / per-action flags including `--comment` and `--reply-in-thread` for `github.comment` actions and `--emoji` / repeatable `--by-answer <answer>=<emoji>` for `react` actions); only flags explicitly passed are updated. For `react` actions, `--by-answer` replaces the entire map, and `--emoji ""` clears the fallback emoji when a `by_answer` map remains. Human-mode only (not available in agent mode).
- `scion trigger get <id|name>`: Display configuration (including `Revision` and `Authorization revision`), numbered match rules (`1/N .. N/N`), and numbered actions (`1/N .. N/N`) for a trigger.
- `scion trigger list`: List triggers in the project (`--source webhook|github|chat|agent_lifecycle`, `--webhook`, `--status active|paused`).
- `scion trigger pause <id|name>`, `scion trigger resume <id|name>`, `scion trigger delete <id|name>`: Pause, resume, or delete a trigger (optional `--revision <N>` sends `If-Match: "<N>"` for optimistic concurrency; `0` or omitted sends no header). When `hub.rule_proposals` is enabled on the Hub and an agent submits `create`, `pause`, `resume`, `delete`, or `preset apply` outside direct authoring (or `update` via the HTTP API; `scion trigger update` is user-only in the CLI), the Hub responds `202 Accepted` and the CLI prints `submitted for approval (proposal <id>, decision <key>)` along with `scion rule proposals show <id>`.
- `scion trigger render <id|name> --event <event-id>`: Compile and preview every template slot of a trigger against a stored trigger event without firing or creating any resources (`--json` for the raw DTO; untrusted variables are highlighted in human output).
- `scion trigger validate`: Dry-run validate trigger match rules (`POST /api/v1/projects/{projectId}/triggers/validate`) without creating a trigger, proposal, or decision card and with zero side effects or provider I/O. Runs the same syntax, schema, element-bound, CEL compile, and System One spec/declared-field checks as trigger proposal submission. Flags: `--type <pattern>` (repeatable; defaults to `webhook.received` when `--source-kind` is omitted or `webhook`, and `chat.message.text` when `--source-kind` is `chat`; required for `github` and other source kinds), `--where [<dialect>:]<expr>` (repeatable; evaluated in order; mutually exclusive with `--where-file`), `--where-file <path>` (path to a JSON file containing an ordered array of `{dialect, expr}` rules; mutually exclusive with `--where`), `--source-kind <webhook|github|chat|agent_lifecycle>`, and `--format <text|json>` (default `text`; `--json` also emits JSON, including the structured error envelope on failure). Exits `0` when valid (printing `Match rules valid (N rules).` in text mode) and non-zero on validation errors such as `invalid_rule`. Available in human and agent mode, and on Windows.
- `scion trigger simulate`: Dry-run evaluate project triggers against a stored trigger event (`--event <id>`) or a synthetic webhook payload (`--endpoint <id|name>`, optional `--sample`, `--payload-file <path|->`, `--type`, `--subject`) with no side effects and no provider calls (System One elements are reported as `not_evaluated`). Optional flags: repeatable `--trigger <id|name>`, `--include-values`, `--format <text|json>`. Available in human and agent mode, and on Windows.
- `scion trigger history <id|name>`: List fire history records for a trigger (`--limit`, `--cursor`, and `--verbose` for a content-free per-rule evaluation trace), showing `action_index`, `matched_through`, and `decided_dialect`.
- `scion trigger event list`: List received trigger events, newest first (`--source`, `--webhook`, `--status`, `--since <RFC3339>`, `--limit`, `--cursor`).
- `scion trigger event get <id> [--payload] [--out <file>] [--force]`: Inspect a received trigger event's metadata, extracted `attributes`, `lists`, `headers`, and JSON `payload`, or pass `--payload` to stream the raw JSON payload (including overflow payloads > 64 KiB; `--out` writes to a file and refuses to overwrite without `--force`). Terminal output escapes C0/DEL/C1 control characters and Unicode `Cf` format characters.
- `scion trigger webhook create`: Create a webhook endpoint and print its one-time HMAC signing secret (`--name`, `--description`, `--auth <hmac|hub_token>`, `--signature-mode <scion_v1|github_v1|stripe_v1>`, `--allow-project-agents`, `--type-path`, `--subject-path`, `--dedup-path`, `--max-body <size>`, `--rate <req/s>`, `--burst <N>`, `--replay-window <30..900>`). Bind the endpoint with `--to-self` (agent callers; defaults to lifetime `agent` and creates a default message trigger to self with optional `--message`, `--interrupt`, `--wake`) or `--bind <agent>` (user callers), adding `--persistent` to unbind instead of deleting when the agent is deleted. Or pass `--agent <name|id> --message <text>` to pair an unbound endpoint with a default `webhook.received` message trigger in one transaction.
- `scion trigger webhook update <id|name>`: Partially update a webhook endpoint (`--description`, `--status <active|disabled>`, `--auth`, `--signature-mode`, `--allow-project-agents`, `--type-path`/`--subject-path`/`--dedup-path`, `--max-body`, `--rate`, `--burst`, `--replay-window`; user-only binding flags `--bind <agent>`, `--agent-lifetime`, `--persistent`, `--unbind`).
- `scion trigger webhook disable <id|name>`, `scion trigger webhook enable <id|name>`: Disable or re-enable ingress on a webhook endpoint (disabled endpoints return `404` while already-queued events still process).
- `scion trigger webhook rotate-secret <id|name>`: Rotate an endpoint's HMAC signing secret, printing the new secret once and keeping the previous version valid for a 24-hour grace window.
- `scion trigger webhook get <id|name>`, `scion trigger webhook list [--status] [--bound <agent>]`, `scion trigger webhook delete <id|name>`: Inspect, list, or delete webhook endpoints (never returning the signing secret).
- `scion trigger webhook test-send <id|name>`: Send a signed live test event through an active webhook endpoint's normal ingress verifier and trigger dispatcher, marking it with `attributes.test=true`, `test_by`, `remote_ip=internal`, and a `test-<uuid>` delivery ID and executing matching triggers for real. Flags: `--sample <name>`, `--payload-file <path|->`, `--type <event-type>`, `--subject <subject>`, `--yes` / `-y` (required when non-TTY or reading `--payload-file -`; on an interactive TTY without `--yes`, runs a dry-run preview and prompts `[y/N]`). Requires `webhook_endpoint.send`; available in human and agent mode, and on Windows.
- `scion trigger preset list [--source <kind>]`: List the trigger rule presets defined on the Hub (GitHub presets `github.command`, `github.pr_opened`, `github.pr_updated`, `github.issue_opened`, `github.label_added`, and `github.review_submitted`; Jira presets `jira.asa_mentioned`, `jira.status_changed`, `jira.label_added`, and `jira.issue_created`; Chat presets `chat.content_router` and `chat.auto_react`; and agent lifecycle presets `agent_lifecycle.agent_stalled`, `agent_lifecycle.agent_errored`, and `agent_lifecycle.agent_stopped`, depending on enabled experiments). Available in agent mode.
- `scion trigger preset show <id>`: Show a preset's description, supported action kinds, and field schema. Available in agent mode.
- `scion trigger preset apply <id>`: Compile a preset on the Hub from repeatable `--field key=value` inputs and create a trigger with the compiled event types, match rules, and subject policy (`--name`, `--description`, `--action <message|dispatch-agent|github.comment|react>`, `--agent <name|id>`, `--message <text>`, `--interrupt`, `--wake`, `--plain`, `--emoji <glyph|shortcode>` and repeatable `--by-answer <answer>=<emoji>` for `react` actions, `--dispatch` shorthand for `--action dispatch-agent` with `dispatch-agent` flags including `--ack-comment <body>` for GitHub presets, or `--comment <body>` shorthand for `--action github.comment` with optional `--reply-in-thread` for GitHub presets). Prints a warning to stderr if the compiled preset widens eligibility (`allowed_associations` beyond `OWNER`, `MEMBER`, `COLLABORATOR`, or `include_forks`/`allow_bots` with `dispatch-agent`); pass `--strict` to fail instead of applying. `--dry-run` prints the compiled rule without creating a trigger and does not need `--name` or action flags; a `--dry-run` without an action flag evaluates as a `message` action, so pass `--dispatch` to preview the `include_forks`/`allow_bots` warning. Available in agent mode (subject to agent trigger-authoring limits on the Hub: agents may author `github` triggers only with a `message` action to themselves).
- `scion trigger github`: Inspect and configure GitHub App trigger integration for the current project (requires `hub.triggers` and `hub.github_triggers`). Available on Windows.
    - `status`: Show GitHub App trigger readiness, this project's installation association, repository routing, warnings, and unmatched-command settings (Hub administrators also see Hub-level GitHub App config). Available in **agent mode** (read-only; the Hub redacts cross-project routing details for agent identities).
    - `settings`: View or update project GitHub trigger source settings (`--unmatched-command-reply`, `--unmatched-command-text`). Human-mode only (API refuses agents `403`).
    - `primary list|set <owner/repo>|unset <owner/repo>`: Manage Hub-level primary project routing per GitHub repository (hub admin, human-mode only).
- `scion trigger jira`: Inspect and configure Jira Cloud trigger integration for the current project (requires `hub.triggers`, `hub.jira_integration`, and `hub.jira_triggers`). Human-mode only (not available in agent mode); available on Windows.
    - `status`: Show Jira trigger readiness, linked Atlassian service account and bindings summary, and any stale-preset warnings.
    - `settings [--enable | --disable]`: View or toggle Jira trigger fan-out for the current project.
- `scion trigger chat`: Manage project-level chat trigger sources (group and direct conversations) for the `chat` trigger source (requires `hub.triggers` and `hub.chat_triggers`; enabling `--direct` or bare `enable` also requires `hub.chat_triggers_direct`). Available on Windows.
    - `enable [--group] [--direct]`: Partially update project chat trigger sources to enable the named kind(s) (`PUT /api/v1/projects/{id}/trigger-sources/chat`, leaving unnamed kinds unchanged); omitting both flags sends both `true` (human-mode only; requires `trigger.chat_manage`).
    - `disable [--group] [--direct]`: Partially update project chat trigger sources to disable the named kind(s) (`PUT` with `false` for each named flag); omitting both flags sends `DELETE` to disable both kinds (human-mode only; requires `trigger.chat_manage`). Explicit `--direct` and bare `disable` are honoured even when `hub.chat_triggers_direct` is off and purge direct-conversation trigger events and fires if direct was enabled.
    - `status`: Show the stored `GROUP` and `DIRECT` flags and whether direct coverage is active (`DIRECT ACTIVE: yes/no`; `--json` returns stored flags plus `directActive`). Available in agent mode.

### `scion rule proposals`

List, inspect, approve, reject, or withdraw rule authoring proposals for the current project (requires the `hub.rule_proposals` [experiment](/scion/reference/experiments/) on the Hub; alias `scion rule proposal`; every subcommand accepts `--json` / `--format json`). Proposals are shown alongside (never inside) active trigger lists.

- `scion rule proposals list`: List rule proposals in the current project. Flags: `--status <pending|approved|rejected|withdrawn|stale|expired|all>` (default `pending`; `all` lists every status), `--pending` (shorthand for `--status pending`), `--target <trigger-id>`, `--mine` (agent mode only; the Hub automatically scopes agent callers to their own proposals), `--limit <N>`, `--cursor <cursor>`.
- `scion rule proposals show <id>` (alias `get`): Show full proposal metadata including proposer, target, verb, status, expiry, `contentDigest`, `baseRevision`, `governsProposer` warning, diff, and the Hub-redacted proposal content.
- `scion rule proposals approve <id>`: Atomically approve a pending rule proposal (human users only; requires `trigger.create` plus `trigger.update` for update/pause/resume proposals or `trigger.delete` for delete proposals). Flags: `--content-digest <sha256>` (required non-interactively; interactively, omitting it displays the proposal and prompts for `[y/N]` confirmation), `--base-revision <N>`.
- `scion rule proposals reject <id>`: Reject a pending rule proposal (human users only; requires `trigger.create`). Flags: `--reason <text>`.
- `scion rule proposals withdraw <id>`: Withdraw a pending rule proposal you submitted (proposing agent only). Flags: `--reason <text>`.

## Infrastructure

### `scion runtime-broker`

Manages the local host as a Runtime Broker. The old name `scion broker` still works as a deprecated alias.

**Broker port.** `start` runs the broker on `--port`, else on `server.broker.port` from the global settings, else on 9800. While the broker runs, `start` keeps a record of that port (removed by `stop`). `register`, `deregister`, `status`, `stop`, `restart` and `hubs` use their own `--port` if given, else the recorded port, else the settings port, else 9800. When `scion server start` runs the broker, `start`, `stop`, `restart` and `scion server status` look for it on the server's `--runtime-broker-port`, else on `server.broker.port`, else on 9800.

**Broker name.** A broker registers on the Hub under its hostname unless `register --broker-name` gives another name. The Hub reuses an existing broker with the same name, so when you run several brokers on one host, give each its own `--broker-name` (and its own `HOME`, so each has its own settings, broker ID and credentials). The name is saved in the global settings as `server.broker.broker_nickname`, where `register`, `join`, `provide`, `withdraw`, `status`, project registration and the broker server itself read it instead of the hostname. An existing `server.broker.broker_name` or `server.broker.broker_nickname` setting is used the same way, so `register`, `join` and project registration send that name rather than the hostname, matching the name `scion server start` already gives the broker. If such a host was registered under its hostname, a `register --force`, or a register after its credentials and broker ID are lost, no longer matches the hostname-named broker on the Hub and creates a new one.

- `scion runtime-broker status`: Show status of the local Runtime Broker server, including the projects it provides for. Providers added with `--auto-provide` are listed right away. Right after a Runtime Broker start or restart (a daemon started under 30 seconds ago, or a Runtime Broker uptime under 30 seconds), `status` waits for the Runtime Broker to serve and for its Hub connections to report. All of this waiting shares one 5-second budget. A connection the running Runtime Broker has not reported yet is shown as `pending` (it connects on its first heartbeat), and a connection whose control-channel handshake has not yet completed is shown as `connecting`. `unknown` means no Runtime Broker answered on the port. Each Hub connection (when it runs a control channel) and each online Runtime Broker status block also prints a `Commands:` line showing whether the Hub can send commands to the Runtime Broker over the control channel (`yes (control channel connected)`, `no (the broker reports its control channel to the Hub is not connected; it is online but cannot receive commands)`, `no (the Hub refused the control channel under its transport policy; check server.trusted_proxies on the Hub)` on a live Hub connection, `pending (control channel connecting)` on a live Hub connection, or `not reported`), and the Hub status block prints `Hub API: reachable (<status>)` or `Hub API: unreachable`.
    - `--json`: Output in JSON format.
    - `--broker <id>`: Show the status of another Runtime Broker as the Hub sees it, instead of the local one.
    - `--port <port>`: Port of the local Runtime Broker.
- `scion runtime-broker start`: Start the broker server as a background daemon.
    - `--foreground`: Run in the current process instead of daemonizing. Use this as the `ExecStart` of a systemd `Type=simple` unit.
    - `--port <port>`: Listen on a custom port (default: `server.broker.port` from settings, else 9800).
    - `--auto-provide`: Automatically add this broker as a provider for new projects.
    - `--debug`: Enable debug logging.
- `scion runtime-broker stop`: Stop the broker daemon. A broker running in the foreground is stopped with Ctrl+C instead.
    - `--port <port>`: Port of the local broker (used to detect a foreground broker).
- `scion runtime-broker restart`: Stop the broker daemon and start it again with the current `scion` binary, for example after an upgrade. It does not restart a foreground broker. The new daemon keeps the `--port`, `--auto-provide` and `--debug` values the running daemon was started with, unless you pass them again.
    - `--port <port>`, `--auto-provide`, `--debug`: Override the values the daemon was started with.
- `scion runtime-broker register`: Register this host as a Runtime Broker with the Hub. The local broker server must be running. Registering from the global context (`--global`, or outside any project) never offers to link the `global` pseudo-project or add the broker as its provider, so no `global` project is created on the Hub; use `provide --project <name>` to provide for a Hub project. Requires the `broker.create` permission (see [Broker Registration Permission](/scion/hosted/ha/runtime-broker/#broker-registration-permission)). Each Hub connection is saved to `~/.scion/hub-credentials/<name>.json` (`hub_connections` is not written into settings files).
    - `--name <name>`: Name for this Hub connection. Default: derived from the Hub endpoint.
    - `--broker-name <name>`: Name this broker registers under on the Hub, saved to global settings. Default: the saved name, else the hostname. The Hub keeps the name of a broker that is already registered; to change it, deregister first. Restart the broker afterwards so it uses the new name locally.
    - `--force`: Register again even if already registered locally, or while the broker is online on the Hub. This also issues a new broker secret. Without it, re-registering a broker that is online on the Hub (`409 broker_online`) asks for confirmation on a terminal and fails without one, even with `--yes` (see [Re-registering a broker that is online](/scion/hosted/ha/runtime-broker/#re-registering-a-broker-that-is-online)).
    - `--auto-provide`: Automatically add this broker as a provider for new projects.
    - `--admin-managed`: Register this Runtime Broker as admin-managed (works for both host registration and `--instance` Runtime Broker registration; requires `broker.manage` with an interactive sign-in or dev credential — not a user access token — and experiment `hub.admin_managed_brokers`; required for new Runtime Brokers when `broker_policy.admin_managed_only` is active).
    - `--transport-mode <iap|cloudrun_invoker>`, `--transport-audience <audience>`: Transport auth for a Hub behind IAP or Cloud Run, saved to the credentials file (see [Transport Auth for IAP-Protected Hubs](/scion/hosted/ha/runtime-broker/#transport-auth-for-iap-protected-hubs)).
    - `--port <port>`: Port of the local broker.
    - `--instance <key>`: Register the configured [Runtime Broker](/scion/hosted/ha/multi-broker/#runtime-broker-instances) instance with this key (from `server.broker.instances` in the global `settings.yaml`) instead of this host. Uses your Hub login, does not need the instance to be running, and saves the instance's own credentials only after the Hub accepts the registration; the host checks them at its next start.
- `scion runtime-broker join`: Join this host to the Hub as an existing broker, using a join token from `scion hub brokers join-token create`. Sends no Hub user credential. Saves the Hub connection to `~/.scion/hub-credentials/<name>.json` and the broker ID (plus `server.broker.hub_endpoint` when unset on a host that does not run a workstation Hub) to global settings; `hub_connections` is not written into settings files. Does not provide the broker to any project.
    - `--broker-id <id>`: The broker to join as. Default: `SCION_BROKER_ID`.
    - `--token-file <path|->`: Read the token from a file, or from stdin with `-`. Without it, the token is read from `SCION_BROKER_JOIN_TOKEN`. There is no flag that takes the token itself. A file with any group or other permissions is still used, with a warning.
    - `--force`: Replace existing credentials for this Hub connection, or a different broker ID in global settings. Without it, `join` stops in either case.
    - `--name <name>`, `--transport-mode`, `--transport-audience`: As for `register`.
    - `--port <port>`: Port of the local broker. If no broker is running there, `join` warns and continues.
- `scion runtime-broker deregister`: Remove this broker's registration from the Hub, which also removes it from every project it provides for. Refuses before prompting or deleting while any agent (including terminal-phase `stopped`, `error`, or `halted` agents) still references this broker, naming each agent and pointing to `scion delete`. Deletes the local credentials for that Hub connection and removes any legacy `hub_connections.<name>` entry left in global settings. Once no Hub connection remains, it also clears this broker's ID and token from global settings and removes the empty `~/.scion/hub-credentials/` directory; other settings are kept.
    - **Local state left behind.** Without `--purge-local`, deregister lists the broker-local state it leaves in place: the broker daemon log (`~/.scion/broker.log`), the broker's state directory (`<server.broker.state_dir>/<broker-id>/`, by default `~/.scion/runtime-broker-state/<broker-id>/`) and the broker template cache (`~/.scion/cache/templates/`). The `~/.scion/hub-id` file belongs to a local Hub, not to the broker, and is always kept.
    - `--purge-local`: Also remove that broker-local state. It runs only once the last Hub connection is gone, the connections could be listed, and no broker is running (stop it with `scion runtime-broker stop` first). Otherwise the purge is skipped: the command lists the paths left in place and exits non-zero with the reason, even when the deregistration itself succeeded. A credentials file without a broker ID cannot be deregistered: when it is the connection you selected, it does not block the purge and its path is printed; any other such file is named in the error, to be removed by hand. The state directory follows `server.broker.state_dir` as read from the global settings and environment of the shell that runs `deregister`. If that setting cannot be read or is invalid, the purge removes nothing and exits non-zero; without `--purge-local`, deregister warns and lists the default state directory instead. A broker run with a custom template cache directory keeps that cache. Before it removes anything, it checks every entry against its expected location: the daemon log path, `<state root>/<broker-id>` and `<scion home>/cache/templates`. An entry is refused when it is not exactly that path, when a symlinked parent directory resolves outside its root, when the daemon log path is a directory, when its root (the state root, or the scion home for the template cache) is relative, the filesystem root or the home directory, or when the state root is the scion home or a parent of the home directory or the scion home. If any entry is refused, the command prints `Not an expected broker state location, not removed:` with each path and reason, removes nothing and exits non-zero. A symlink at the entry itself is removed as a link; its target is kept. The purge never removes settings files, the `hub-id` file, another broker ID's state or other Hubs' credentials. On a host that is no longer registered, `deregister --purge-local` removes the local state only.
    - `--name <name>`: The Hub connection to deregister. Required when there is more than one (see `hubs`).
    - `--broker-only`: Accepted, but currently has no effect.
    - `--port <port>`: Port of the local broker.
- `scion runtime-broker hubs`: List this broker's Hub connections, with live connection status when the broker is running.
    - `--json`: Output in JSON format.
    - `--port <port>`: Port of the local broker.
- `scion runtime-broker sa-mappings`: View and edit Hub-managed GCP Service Account (GSA) to Kubernetes ServiceAccount (KSA) mappings for a Kubernetes Runtime Broker (see [GCP identity mode "assign"](/scion/hosted/ha/kubernetes/#gcp-identity-mode-assign-workload-identity-mapping)). Human-mode only (not available inside agents). Hub-managed mappings apply on subsequent agent create, start, and restart dispatches without restarting the Runtime Broker and override host-file `runtime_target.kubernetes_service_account_mappings` entries for the same GSA. All subcommands support `--json` / `--format json` and use optimistic concurrency (concurrent edits return a conflict error asking you to retry).
    - `list <broker>`: List Hub-managed GSA-to-KSA mappings for `<broker>` (name or ID).
    - `set <broker> <gsa-email>=<ksa-name> [<gsa-email>=<ksa-name> ...]`: Add or update one or more mappings (merged onto existing Hub-managed mappings by default; pass `--replace` to replace the entire mapping set).
    - `unset <broker> <gsa-email> [<gsa-email> ...]`: Remove one or more mappings by GSA email (fails if a named GSA is not currently configured).
    - `clear <broker>`: Remove all Hub-managed GSA-to-KSA mappings from `<broker>`.
- `scion runtime-broker update <broker>`: Update a Runtime Broker's administrative attributes on the Hub (by name or ID). Human-mode only (not available inside agents). Supports `--json` / `--format json`.
    - `--admin-managed=<true|false>`: Approve (`true`) or revoke (`false`) the Runtime Broker's admin-managed status (`PATCH /api/v1/runtime-brokers/{id}`). Requires `broker.manage` (`hub-admin` or `super-admin`) with an interactive sign-in or dev credential (user access tokens are refused) and experiment `hub.admin_managed_brokers` (`412` while off). See [Admin-Managed Runtime Brokers](/scion/reference/security/#7-admin-managed-runtime-brokers).
- `scion runtime-broker provide`: Add this broker as a provider for a project.
    - `--project <name|id>`: The project to provide for. Without it, the project is resolved from the current directory.
    - `--path <path>`: The project path to register for this broker, resolved on this host. When `--broker` names another host's broker, give the absolute path to the project root (the directory containing `.scion`) on that host; it is sent as given, without checking this host's filesystem. For a remote broker, a path whose last element is `.scion` is refused; pass the directory that contains it. With `--project`, no path is sent unless `--path` is given: an existing provider path is kept, and otherwise the broker uses its Hub-managed project directory. The broker's global directory (`~/.scion`) is refused as the path of any project other than the global project.
    - `--make-default`: Make this broker the project's default Runtime Broker.
    - `--broker <name|id>`, `--hub <name>`: Operate on another broker or Hub connection.
    - Confirmation: `provide` asks before adding the provider. Without a terminal on stdin (a script, `ssh` without a TTY, a systemd unit), or at end of input, it fails with a message to re-run with `--yes` instead of waiting for an answer.
- `scion runtime-broker withdraw`: Remove this broker as a provider from a project.
- `scion runtime-broker prewarm <image> [image...]`: Prewarm ID-mapped image layers in rootless multi-UID Podman storage (`--userns=keep-id:uid=1000,gid=1000`) so the first agent launch does not time out copying layers or block concurrent `podman ps` calls on storage locks. Human-mode only on Linux and macOS (not inside agents, not on Windows); exits cleanly as a no-op on non-Podman, rootful Podman, or single-UID rootless Podman runtimes. See [Rootless Podman: First-Launch Layer Preparation](/scion/hosted/ha/runtime-broker/#rootless-podman-first-launch-layer-preparation-keep-id).
    - `--pull`: Pull images that are not present locally before prewarming.
    - `--timeout <duration>`: Maximum time to wait for each image to prewarm (default `15m`).
    - `--format json`: Output per-image prewarm status and duration in JSON.
- `scion runtime-broker convert (--plan | --apply | --status | --rollback | --wake)`: Plan, apply, check, roll back, or wake a move from a host's legacy profile-based config to [Runtime Broker](/scion/hosted/ha/multi-broker/#runtime-broker-instances) instances (give exactly one of `--plan`, `--apply`, `--status`, `--rollback`, or `--wake`). Available in human mode on Linux and macOS; not inside agents and not on Windows.
    - `--plan`: Print the plan without changing anything. It is read-only: it writes no file (it does not even migrate legacy settings keys or the legacy `~/.scion` layout, as other commands do), registers nothing, and sends only `GET` requests to the Hub. It prints five sections: the proposed `server.broker.instances` entries as YAML to paste into the global `settings.yaml` (each instance defaults its `name` to `<legacy-broker-name>-<key>` when the legacy Runtime Broker's name is known, falling back to `<key>` otherwise, while keeping `key` as `<key>`; keys and names are proposals you may edit); the profile -> instance map, with `(no mapping: <code>)` for a profile a blocking finding leaves out; the conversion findings, blocking and notice (including `flat_target_field_required` when a flat-target setting with a legacy source is missing or invalid—such as `project_id`, `region`, or on legacy `cloudrun` entries `service_account`, `block_service_account`, `assignable_service_accounts`, and `network`/`subnetwork`—and `flat_target_operator_input_required` when a required flat-target setting has no legacy source—such as `runtime_target.credentials_file` on Cloud Run, plus `runtime_target.service_account`, `runtime_target.block_service_account`, and `runtime_target.network` on legacy `cloudrun-instances` entries—and must be supplied in `settings.yaml`); the proposed per-instance `maxAgents` split of the legacy Runtime Broker's limit, or the decision it needs; and the agents and projects on the Hub still bound to this Runtime Broker, listing agents by name in four buckets: blocking active agents (drain with `--apply --drain` or stop before `--apply`), adoptable suspended agents on local container runtimes (`docker`, `podman`), stranded suspended agents that cannot be adopted in place (finish or recreate before switching), and skipped terminal-phase agents (`stopped`, `error`, `halted`). The Hub sections use your Hub login and this host's registered Runtime Broker ID; a section you cannot read is noted, not an error. **Values in the output.** Harness env values are redacted: shown as `<redacted>` in the human output and omitted from the JSON output, which lists their keys only. The human output's settings block otherwise keeps the values you need to paste (image registries, contexts, namespaces, and Cloud Run target settings, including folded `block_service_account` and `assignable_service_accounts`). The JSON output carries the proposed instances only in their publishable form, the shape a Runtime Broker reports to the Hub: for Cloud Run targets it publishes `region`, while omitting env values, kubeconfig paths and contexts, Cloud Run `project_id`, `service_account`, `block_service_account`, `assignable_service_accounts`, `network`, `subnetwork`, and `credentials_file`, and secret targets. Findings are printed from their code, settings key path and profiles with a fixed text, never with a settings value. Exit status: `0` when the plan has no blocking finding and needs no decision, `3` when it has a blocking finding or needs an operator decision (including `flat_target_operator_input_required`, such as `runtime_target.credentials_file`, or `runtime_target.service_account`, `runtime_target.block_service_account`, and `runtime_target.network` for `cloudrun-instances`, which the summary names so you can fill them in before activating the instance), `1` on an error (including a host that already declares `server.broker.instances`, or is already registered as a single-target Runtime Broker). A capacity plan the Hub could not supply (no Hub, or the Runtime Broker's settings not visible to you) does not change the exit status; the summary says so.
    - `--apply`: Convert this drained legacy host to the plan's flat instances: register them on the Hub, write `server.broker.instances` to `settings.yaml`, and link the instances to every project this Runtime Broker provides, re-pointing defaults. Plans with blocking findings or pending operator input (such as Cloud Run `runtime_target.credentials_file`, or `runtime_target.service_account`, `runtime_target.block_service_account`, and `runtime_target.network` for `cloudrun-instances`) are refused. No active/blocking agent may remain bound to this Runtime Broker (suspended agents on local container runtimes are adopted in place, and the report lists adopted counts and names against the plan alongside skipped terminal-phase agents). On a standalone Runtime Broker host (`--host-mode=remote`), the local server must be stopped before `--apply` runs. On a host that runs the Hub and the Runtime Broker together in one `scion server start` process (`--host-mode=colocated`, detected automatically when the local Hub is enabled and points at this host's loopback/local endpoint), the Hub must be running first so `--apply` can register the flat instances and update project links on the Hub; `--apply` then pauses before writing `settings.yaml` and prints instructions to stop `scion server` and re-run `scion runtime-broker convert --apply` to write `settings.yaml` and finish. When a co-located host runs its Hub on Postgres (`postgresql://`), pass `--single-hub-replica` to confirm no other Hub replica is serving that database during the conversion. The switch takes effect at the next `scion server start`. Re-running resumes an interrupted apply of the same plan; a changed plan is refused. The legacy Runtime Broker row stays on the Hub until you retire it: delete any remaining terminal agents with `scion delete <agent>`, then run `scion hub brokers delete <legacy-broker>` (or `scion runtime-broker deregister`); see [Retiring the legacy Runtime Broker row](/scion/hosted/ha/multi-broker/#retiring-the-legacy-runtime-broker-row). Asks for confirmation unless `--yes` is given.
    - `--status`: Show the recorded convert run (`applying`, `applied`, `rolling-back`, or `rolled-back`): step states, IDs, and fixed texts only (read-only; works without a Hub connection).
    - `--rollback`: Undo the recorded apply: restore defaults, remove the instance links, deregister the instances, remove `server.broker.instances`, and move the instance identities aside. On a standalone Runtime Broker host (`--host-mode=remote`), the local server must be stopped. On a co-located host (`--host-mode=colocated`), run `--rollback` while the Hub is running (starting `scion server start --enable-hub` without `--enable-broker` if needed) so the Hub steps can restore project defaults and deregister the flat instances; `--rollback` then pauses before restoring `settings.yaml` and moving the instance identities aside, and instructs you to stop `scion server` and re-run `scion runtime-broker convert --rollback` to complete the local file restore. Asks for confirmation unless `--yes` is given.
    - `--wake`: Resume running agents that `--apply --drain` suspended and recorded in `journal.json`'s `wakeList`, once the flat instance(s) report online on the Hub. On a co-located host, Pass 3 (`--apply` after starting the server) wakes them automatically alongside credentials cleanup; on a standalone remote Runtime Broker host, run `scion runtime-broker convert --wake` after starting the converted server. Safe to re-run after partial failures: already-running agents are marked `woken` without duplicate starts, deleted agents (`404`) are marked `gone` so they do not block completion, agents no longer bound to the converted flat instance or recorded project are refused, and manually stopped agents are refused rather than restarted fresh. Note: if a user manually resumes and deliberately re-suspends a drained agent between server start and Pass 3 / `--wake`, `--wake` cannot distinguish that manual re-suspend from `--drain`'s suspend (both carry `suspend_reason=user`) and will resume it. Asks for confirmation unless `--yes` is given.
    - `--drain`: Suspend running agents bound to the legacy Runtime Broker before adoption and record them in `journal.json`'s `wakeList` so they are restored once the flat instance is online (`--apply` only). Agents that were already suspended before `--apply --drain` are adopted without being added to `wakeList`. Running agents marked `never-suspend` are refused before any agent is suspended unless `--force` is also given. On a remote host, run `--apply --drain` while the legacy server is still running to drain and journal the wake list, then stop the server and re-run `--apply`.
    - `--force`: Override `never-suspend` policies when draining running agents (`--apply --drain` only; human principals only, enforced by the Hub's forced-suspend audit and authorization checks).
    - `--apply`, `--status`, `--rollback`, and `--wake` print only step states, IDs, and fixed texts; no settings value is printed. A copy of the settings file as it was before `--apply`, and of what `--apply` wrote, is kept owner-only (`0600`) in `<global>/runtime-brokers/.convert/` alongside `journal.json`; both copies hold settings values, so do not share them.
    - `--host-mode <colocated|remote>`: Override automatic detection of whether this host runs the Hub and Runtime Broker together in one process (`colocated`) or runs a standalone Runtime Broker talking to a separate Hub (`remote`). Applies to `--apply` and `--rollback`, and is recorded in `journal.json` so resumed runs and rollbacks use the same host mode.
    - `--single-hub-replica`: On a `colocated` host whose Hub database is Postgres (`postgresql://`), confirm that this host is the only Hub replica serving that database (`--apply` and `--rollback`).
    - `--profiles <a,b>`: Limit the conversion to these profiles (`--plan` and `--apply` only). Default: all profiles in the effective global settings, including those from the built-in defaults.
    - `--choices <file>`: A YAML or JSON list of reviewed operator choices (`--plan` and `--apply` only), each with `target_group` and either `split` (profiles kept on their own instance) or `field` and `chosen_profile` (consolidate a differing field on one profile's value, or `template:<name>` to leave it unset). A choice that cannot be applied is a blocking finding at `choices[<i>]`, not an error.
    - `--skip-hub`: Plan from the local settings only, with no Hub requests (`--plan` only). Also the behavior when no Hub is configured.
    - `--show-env-values`: Print harness env values in the human output (`--plan` only). The output then contains secrets and must not be shared. Refused with `--format json`.
    - `--format json`: One JSON object with `schemaVersion: 1`. On `--plan`, its `instances` use the publishable presentation shape (camelCase, with its own `schemaVersion`).

### `scion server`

Manages Scion server components (Hub and Broker).

- `scion server start`: Start one or more server components.
    - Flags:
        - `--enable-hub`: Enable the Hub server component.
        - `--enable-runtime-broker`: Enable the Runtime Broker component.
        - `--port <int>`: Port to listen on.
        - `--host <addr>`: Listen address of the Hub API and web server (default `127.0.0.1` in workstation mode; in hosted mode, `server.hub.host`, which defaults to `0.0.0.0`). The Runtime Broker listener is set by `server.broker.host` instead; in workstation mode it defaults to `127.0.0.1`, and `0.0.0.0` counts as unset. In hosted mode, a server that runs only the Runtime Broker listens on `127.0.0.1`, even when `server.broker.host` is set, unless `--host` is given; it then uses `server.broker.host` (the `--host` value itself does not apply to the Runtime Broker).
        - `--db <string>`: Database driver/connection.
        - `--dev-auth`: Enable dev-auth authentication. Requires a loopback listen host (`127.0.0.1`, `::1`, or `localhost`), both when the web server is enabled and when the Hub API runs standalone with the web server disabled. Workstation mode only: the server refuses to start in hosted mode when dev auth is enabled by this flag, `server.auth.dev_mode` or `SCION_SERVER_AUTH_DEVMODE`, except on a designated test hub started with `--test-mode` whose startup requirements are all met.
        - `--debug`: Set the server's default log level to `debug`. It changes logging only; see [Controlling the Log Level](/scion/hosted/single-node/observability/#controlling-the-log-level).
        - `--enable-debug-endpoints`: Serve diagnostic endpoints for local development. Off by default and independent of `--debug`. Not for hosted deployments: the server refuses to start in hosted mode (`--hosted`, `--production`, or server mode `hosted` or `production` from `settings.yaml` or `SCION_SERVER_MODE`) when this flag is set.
        - `--enable-test-login`: Serve `POST /api/v1/auth/test-login`, which signs a test user in without authentication, for integration tests and benchmarks. Off by default. The server refuses to start in hosted mode with this flag unless `server.hub.class` is `test` (settings file or `SCION_SERVER_HUB_CLASS`).
        - `--test-mode <level>:<hub id>`: Test identity level of a designated test hub: `off` (default), `member`, `admin` or `super-admin` (only on a binary whose test-admin policy classification is complete). Every level except `off` requires the hub id binding, an explicitly configured `server.hub.hub_id` (or `SCION_SERVER_HUB_HUBID`; on a hub that ran with a derived id, set it to its current id, see "Test mode (operators)" in the API reference), `server.hub.class: test`, a test infrastructure marker for this hub id (written offline with `scion server test-infra mark`) and no `--production`; `admin` adds further requirements. A level whose requirements are not all met refuses to start, and so does an unrecognised value (an empty value means `off`). Replaces `--enable-test-identities`, `--enable-test-admin-identities` and `--enable-test-super-admin-identities`, which now fail at startup. See "Test mode (operators)" in the [API reference](/scion/reference/api/).
        - `--admin-emails <emails>`: Email addresses to auto-promote to the administrator role. This flag is **repeatable** and also accepts a **comma-separated list** (e.g. `--admin-emails admin1@example.com,admin2@example.com --admin-emails admin3@example.com`). Strict empty-value validation is enforced.
- `scion server start` with no flags runs the **workstation server** (Hub, Runtime Broker and Web on 127.0.0.1, SQLite, dev auth) as a daemon. While the Hub's onboarding is not complete, it prints and opens the [onboarding wizard](/scion/getting-started/onboarding/). It opens the web UI through a single-use sign-in link, which it also prints when stdout is a terminal (otherwise it prints the `scion server open` hint). Without an `image_registry`, a workstation server starts the Hub and the web UI but not the Runtime Broker, and prints the fix; run `scion server restart` after setting the registry (a registry saved in the setup wizard counts).
- `scion server restart`, `scion server status`: Restart the daemon, or show whether it is running.
- `scion server open`: Open the web UI of the local workstation server in your browser, signed in, through a new single-use sign-in link (valid for about two minutes, up to 32 pending codes). `--print` prints the link instead of opening a browser; without `--print` the link is printed only when stdout is a terminal. The link is created with the server's development token via `POST /auth/dev-launch`; `GET /auth/dev-signin` renders a confirmation page without consuming the code (protecting it from link previews), and submitting the form (`POST /auth/dev-signin`) consumes the code and sets the session cookie (all return `404` when dev auth is off). See [Workstation Server Mode](/scion/workstation/workstation-server/#starting-the-server).
- `scion server install`: Print a systemd (Linux) or launchd (macOS) service file that runs the server at login. See [Workstation Server Mode](/scion/workstation/workstation-server/).
- `scion server stop`: Stop the server daemon. It sends an interrupt and waits up to 30 seconds for the process to exit; the PID file is removed only once it has. If the process is still running after 30 seconds, the command fails and keeps the PID file, so the process can still be found (for example by `scion server stop --force`). `--force` also stops any process listening on the server ports, even without a PID file. A server in the foreground stops on Ctrl-C. SIGTERM runs the same graceful shutdown as SIGINT. A Hub that fails to start exits with status 1 after flushing its logs.
- `scion server migrate`: Copy all Hub data — every Ent entity table, M2M join tables, `webchat_*`, and `artifact*` tables — from a SQLite database into an empty PostgreSQL database inside a single PostgreSQL transaction, reset all PostgreSQL sequences, and verify per-table `COUNT(*)` equality before committing. Any error rolls back cleanly, leaving target data tables empty so re-running is safe. **Preconditions:** stop the source Hub first (enforced via `hub_instances` liveness check unless `--source-running-ok` is passed), ensure the source SQLite schema is current with this `scion` version (if refused as too old, start the Hub once on the SQLite database with this version, stop it, and re-run), and point `--to` at an empty PostgreSQL database/schema (a non-empty target is refused). **External state:** secrets ciphertext, secret references, and artifact metadata are copied verbatim, so the PostgreSQL Hub must be configured with the same secret backend, encryption keys, and artifact storage as the source Hub. Prints a per-table report (source, filtered, target, status, and reset sequences) and a summary line. See [PostgreSQL](/scion/hosted/single-node/hub-server/#postgresql-production).
    - Flags:
        - `--from <dsn>` (required): Source SQLite database, for example `sqlite:///var/lib/scion/hub.db` (also `sqlite:`, `file://`, `file:` forms or a bare path).
        - `--to <dsn>` (required): Destination PostgreSQL connection string, for example `postgres://user:pass@host:5432/db?sslmode=require`.
        - `--keep-source`: Accepted for clarity; the source is always kept unless you pass `--drop-source`.
        - `--drop-source`: Delete the source SQLite file after a successful, verified migration.
        - `--batch-size <int>`: Maximum rows per bulk insert (`0`, the default, uses the built-in size, clamped per table to stay within PostgreSQL's 65,535 bind-parameter limit).
        - `--json`: Emit the per-table and sequence migration report as JSON on stdout (progress and notices go to stderr).
        - `--source-running-ok`: Override the `hub_instances` liveness preflight (for example, if the source Hub crashed without recording `stopped_at`).
        - `--ignore-source-table <name>`: Acknowledge and skip an unclassified table in the source SQLite database (repeatable).
        - `-c, --config <path>`: Path to server configuration file.
- `scion server backfill`: Scan historical messages that predate the conversation model and assign them to conversations based on their thread, sender, and recipient metadata.
    - **Safety Default (Dry-Run):** By default, the command runs in DRY-RUN mode — scanning and reporting what would change; it removes or rewrites no rows but still applies the schema migration. You must explicitly pass `--execute` to apply changes.
    - **Idempotency:** The backfill is idempotent: messages already attributed to a conversation are skipped, making re-running entirely safe.
    - **Compound-Cursor Resumability (DEF-81):** Supports resuming interrupted runs via `--checkpoint`. The resume checkpoint uses a compound `(created, id)` keyset cursor (instead of a strictly-greater-than timestamp) to guarantee zero permanent row loss on resume, even for messages with identical timestamps.
    - Flags:
        - `--execute`: Apply changes (default: dry-run, safe).
        - `--project <string>`: Scope backfill to a specific project ID (default: all).
        - `--batch-size <int>`: Number of messages to process per batch (default: 100).
        - `--checkpoint <string>`: Resume from this pagination cursor (project-scoped).
        - `--db <string>`: Database DSN (overrides configuration/environment DSN).
        - `-c, --config <path>`: Path to server configuration file.
- `scion server attribution-report`: Read-only scan of messages reporting conversation attribution completeness: total messages examined, already attributed, backfillable, non-UUID principals (permanently unattributable without a federated identity link table), and otherwise unresolvable counts. A non-zero non-UUID principal or unresolvable count means the conversation read switch cannot be safely enabled.
    - Flags:
        - `--project <string>`: Report for a specific project ID (default: all).
        - `--db <string>`: Database DSN (overrides config/env).
        - `-c, --config <path>`: Path to server configuration file.
- `scion server migrate-dm-keys`: Scan direct conversations and migrate legacy `external_ref` keys (`dm:<uuidA>:<uuidB>`) to the kind-encoded format (`dm:<kind>:<uuid>:<kind>:<uuid>`). Runs in **dry-run** mode by default (reports what would change without rewriting rows, though schema migration still runs); pass `--execute` to apply changes. Idempotent and safe to re-run.
    - Flags:
        - `--execute`: Apply changes (default: dry-run).
        - `--batch-size <int>`: Conversations per batch (`0` = default `100`).
        - `--db <string>`: Database DSN (overrides config/env).
        - `-c, --config <path>`: Path to server configuration file.
- `scion server preflight`: Read-only check of the Hub's stored database state and server configuration against the current binary (opens the database read-only in a single snapshot transaction, runs no migrations, and writes no files). Checks include `settings.notification_secrets`, which inspects `hub_settings["notifications"]` and emits a non-blocking warning (`settings.notification_secrets.plaintext_params`) if any notification channel still holds unmigrated plain-text sensitive parameters, without printing secret values. Exits `0` when no finding blocks, `3` when at least one finding blocks, and `1` if the preflight could not run.
    - Flags:
        - `-c, --config <path>`: Path to the server configuration file the Hub was started with.
        - `--db <dsn>`: Database DSN for a manual run (ignored with `--colocated-broker-id`).
        - `--colocated-broker-id <id>`: Legacy co-located Runtime Broker ID for executor-invoked runs (reads DSN from `SCION_PREFLIGHT_DB`).
        - `--settings-only`: Run only settings checks that require no database.
        - `--hosted`: Validate startup config as a hosted deployment (overrides `server.mode` / `SCION_SERVER_MODE`).
        - `--format json`: Print the preflight report as JSON.
- `scion server keys status`: Inspect the server's keyring file (`server.keyring_file`), database encryption policy and migration, and run a fresh encryption audit (`audit.scope: "fresh"`) against the local database (read-only), printing the same report as `GET /api/v1/admin/keys/status` without starting services or requiring the `server.secret_rotation` experiment. When the configured keyring would drop an encryption reader key still needed by stored secret values (or the database encryption policy) while the stored-value backend migration (`secret-hub-id-migration`) is not marked complete, prints a clear warning (on stdout in text mode, or stderr with `--format json`). Exits `0` whenever it produces a report (including a `NOT READY` report), `1` (`keysExitFailure`) when the operation fails (for example the database could not be opened or read, or the audit failed), and `2` (`keysExitInvalid`) on invalid configuration or an unmet precondition.
    - Flags: `--config <path>` (server settings file), `--keyring-file <path>`, `--keyring-file-allow-world-readable`, `--db <dsn>`, `--no-store` (report the keyring only; do not open the database), `--format json`.
- `scion server keys check`: Validate the keyring file and configuration (`server.keyring_file`) without starting services. When a Hub database is configured and present (or passed with `--db`; skip with `--no-store`), opens it read-only and refuses with exit `2` if the encryption keyring would drop a reader key still needed by stored secret values (or the database encryption policy) while the stored-value backend migration (`secret-hub-id-migration`) is not marked complete. Exits `0` when valid, `1` (`keysExitFailure`) when the database cannot be opened or read, and `2` (`keysExitInvalid`) on invalid configuration or an unmet precondition.
    - Flags: `--config <path>`, `--keyring-file <path>`, `--keyring-file-allow-world-readable`, `--db <dsn>`, `--no-store` (validate the keyring only; do not open the database).
- `scion server keys verify`: Read-only verification of every stored secret payload in the database configured on this host (`VerifyEncryption`). Opens the database read-only without a lock and checks that every row holding a local payload authenticates in `enc:v2:` under an allowed writer key ID (`allowed_write_kids` from the database encryption policy, or, when no policy exists and the keyring file's `write_format` is `v2`, the encryption ring's `active_id`), and that Hub-scoped infrastructure backups validate structurally after decryption. A row's format and key ID come from the key that actually authenticated it, never its envelope label (the same authenticating classification used by `audit.by_format` and `audit.by_kid` on `scion server keys status`). Reference-only rows (`reference_only`) pass without decryption; rows with an empty value and no reference (`empty_no_ref`), `plaintext`, `v1`, a `v2` key outside the allowed set (`v2_kid_not_allowed`), an unreadable value, or an invalid infrastructure backup (`invalid_payload`) fail. Prints aggregate counts only (`ok`, `allowed_write_kids`, `allowed_source`, `scanned`, `reference_only`, `empty_no_ref`, `passed`, `failed`, `failed_by_reason` with `--format json`); failing record identifiers (`id`, `key`, `scope`, `scope_id`, `reason`, and `pending` when true — never payloads) are streamed as newline-delimited JSON objects to `--report-file <path>` as failures are found (stored secret failures in ascending ID order, followed by pending secret failures in ascending ID order), a new owner-only file (an existing path or symlink is refused with exit `2`). Exits `0` when every row passes, `1` (`keysExitFailure`) when any row fails or the database cannot be opened or read, and `2` (`keysExitInvalid`) on invalid configuration or an unusable `--report-file` path.
    - Flags: `--config <path>`, `--keyring-file <path>`, `--keyring-file-allow-world-readable`, `--db <dsn>`, `--report-file <path>`, `--format json`.

## Administration

### `scion admin`

Administrative operations for managing a Scion Hub and emergency recovery. Subcommands either call the running Hub's administrative API with a session-authenticated Hub admin identity (for example `scion admin system-one`) or, for break-glass recovery (`scion admin promote`, `scion admin settings reset`), connect directly to the database when normal admin access is unavailable. Not available in agent mode.

### `scion admin promote`

Promotes an existing user to the admin role by connecting directly to the database, bypassing the running Hub server. This is a break-glass recovery command for situations where all admin users have been removed or an organization has lost admin access.

The target user must already exist in the database as a signed-in user — this command does not create new users, and it refuses pre-sign-in `invited` users (whose Hub role is assigned at first sign-in) as well as Hub test identities.

**Usage:** `scion admin promote [flags]`

- **Flags:**
    - `--email <string>`: Email address of the user to promote (required).
    - `--db <string>`: Database URL or path (overrides the config-derived connection). Accepts Postgres connection strings (`postgres://...`) or SQLite file paths.
    - `--config <string>`: Path to server configuration file (defaults to the standard `settings.yaml` resolution).

**Examples:**

```bash
# Promote using the default config-derived database connection
scion admin promote --email user@example.com

# Promote with an explicit Postgres database URL
scion admin promote --email user@example.com --db postgres://user:pass@host:5432/db

# Promote using a specific config file
scion admin promote --email user@example.com --config /path/to/server.yaml
```

:::caution[Break-glass only]
This command modifies the database directly. Use it only when normal admin access through the Hub API or Web Dashboard is unavailable. Under normal operation, manage admin roles via the Web Dashboard Users list or the `admin_emails` server setting.
:::

### `scion admin settings reset`

Deletes a managed section row from the `hub_settings` table by connecting directly to the Hub database (bypassing the running Hub server), so seed values (`SCION_SEED_*` / `settings.yaml`) apply on the next Hub restart. This is a break-glass recovery command for situations where a saved access configuration (for example `authorized_domains` or `user_access_mode`) has locked operators out from signing in. If no stored row exists, it reports that seed values already apply on next boot; if the section is already seeded (`origin: seeded`, `updated_by: seed`), it takes no action. Not available in agent mode; not supported on Windows.

**Usage:** `scion admin settings reset --section <section> [flags]`

- **Flags:**
    - `--section <string>`: Settings section to reset (required; currently only `access` is supported).
    - `--db <string>`: Database URL or path (overrides the config-derived connection; accepts Postgres connection strings or SQLite file paths).
    - `--config <string>`: Path to server configuration file.

### `scion admin system-one instance`

Manage Hub-scoped System One provider instances through the running Hub's administrative API (`/api/v1/admin/system-one/instances`). Experimental: requires the `hub.system_one` [experiment](/scion/reference/experiments/) (`404` while it is off) and a session-authenticated Hub admin or super-admin identity (user access tokens and agent credentials are refused). Not available in agent mode; supported on Windows as a client-only Hub command.

- **Subcommands:**
    - `create <name>`: Register a System One provider instance (`POST /api/v1/admin/system-one/instances`). For security, the provider API key is read **only** from standard input (piped or `--key-stdin`) or from `--key-file <path|->`; passing the key via positional arguments, value-bearing command-line flags, or environment variables is refused. The key is stored in the Hub's internal secret backend (`systemone.instance.<id>`) and is never returned in output or API responses.
        - `--adapter <name>`: Provider adapter name (for example `typesafe` or `gemini_decisions`; default `typesafe`).
        - `--model <id>`: Provider model identifier (required for `typesafe` and `gemini_decisions`, for example `jev-1.14.0`, `gemini-decision-2`, or `gemini-decision-1`). For `gemini_decisions`, `gemini-decision-2` is recommended for new instances; `gemini-decision-1` remains supported.
        - `--endpoint <https-url>`: Provider base HTTPS URL (defaults to the adapter's default when supported — `https://api.typesafe.ai` for `typesafe`, `https://generativelanguage.googleapis.com` for `gemini_decisions` — and required with `400 validation_error` when omitted on an adapter without a default; loopback, private, link-local, metadata, and unspecified IP addresses are refused).
        - `--location <string>`: Optional provider location or region.
        - `--key-file <path|->`: Path to a file containing the provider API key, or `-` for standard input.
        - `--key-stdin`: Read the provider API key from standard input.
        - `--option <key=value>`: Non-secret adapter option (repeatable).
        - `--max-in-flight <int>`: Maximum concurrent evaluations on this instance.
        - `--rate-per-sec <float>`: Sustained evaluation rate limit per second.
        - `--max-input-tokens <int>`: Maximum input token ceiling.
        - `--call-timeout <duration>`: Per-call timeout ceiling as a Go duration (for example `5s`).
        - `--enabled=<true|false>`: Enable the instance immediately upon creation (default `true`).
    - `update <name>`: Partially update mutable configuration or rotate credentials in place on an existing System One provider instance (`PATCH /api/v1/admin/system-one/instances/{name}`). Instance name, adapter, and authentication mode are immutable. Omitted flags preserve their stored values.
        - `--model <id>`: Provider model identifier.
        - `--endpoint <https-url>`: Provider base HTTPS URL (owned API-key instances only; empty string resets to the adapter default; custom endpoints are refused for named-secret and `google_access_token` instances).
        - `--location <string>`: Provider location or region.
        - `--key-file <path|->`: Path to a file containing the replacement provider API key, or `-` for standard input (owned API-key instances only; never passed via value-bearing flags or positional arguments).
        - `--key-stdin`: Read the replacement provider API key from standard input (owned API-key instances only).
        - `--secret-name <name>`: Provider-approved named Hub/project secret key (named-secret instances only).
        - `--secret-scope <hub|project|project_or_hub>`: Named-secret lookup scope (named-secret instances only).
        - `--auth-scope <url>`: OAuth2 scope URL for `google_access_token` instances (repeatable; replaces stored scopes).
        - `--quota-project <id>`: GCP billing/quota project ID for `google_access_token` instances (pass `""` to clear).
        - `--option <key=value>`: Non-secret adapter option (repeatable; replaces stored user-visible options).
        - `--clear-options`: Clear all stored user-visible adapter options (mutually exclusive with `--option`).
        - `--max-in-flight <int>`: Maximum concurrent evaluations (`0` resets to default).
        - `--rate-per-sec <float>`: Sustained evaluation rate limit per second (`0` resets to default).
        - `--max-input-tokens <int>`: Maximum input token ceiling (`0` resets to default).
        - `--call-timeout <duration>`: Per-call timeout ceiling as a Go duration (empty string resets to default).
        - `--enabled=<true|false>`: Enable or disable the instance.
        - `--expected-revision <int>`: Require the stored revision to match before updating (`409` on mismatch).
    - `list`: List configured System One provider instances (`GET /api/v1/admin/system-one/instances`), printing credential-free metadata (`name`, `adapter`, `model`, `endpoint`, `auth.kind`, `auth.secretName`, `enabled`, `updatedAt`).
        - `--adapter <name>`: Filter by provider adapter name.
        - `--enabled=<true|false>`: Filter by enabled state.
        - `--limit <1..500>`: Maximum instances to return.
        - `--cursor <string>`: Pagination cursor from a previous list response.
    - `delete <name>`: Delete a System One provider instance, atomically prune it from all project allowlists, and remove its managed internal secret (`DELETE /api/v1/admin/system-one/instances/{name}`).
    - `probe <name>`: Run an administrative diagnostic probe against an instance (`POST /api/v1/admin/system-one/instances/{name}/probe`), either listing models supported by the provider (`--models`) or evaluating an inline System One spec (JSON or YAML) against synthetic text (`--spec-file` with `--text` or `--text-file`), bounded by `server.hub.system_one.max_eval_time`. When `--project <id|slug>` is supplied, the caller must hold both `project.read` and `project.secret_read` on that project (even when `project_or_hub` would fall back to the Hub secret), **and** the instance must be on that project's System One allowlist (`scion project system-one add <name>`); probing an unlisted instance with `--project` fails closed with `failed` (`no_eligible_instance`) before any credential lookup or provider request. Probing without `--project` remains hub-admin-only and does not consult a project allowlist. Model listing (`--models`) requires an adapter that implements model discovery (such as `typesafe`); adapters without model listing (such as `gemini_decisions`) return `400 validation_error` (`"adapter does not support model listing"`). In human output, when a provider omits a response model identifier (such as `gemini_decisions`), `Resolved Model:` prints `unreported (model_unreported)`; `Usage:` prints `input_tokens=<n>, output_tokens=<n>` (plus `, truncated=<bool>` when present) when measured usage is reported, or `usage unavailable (usage_unreported)` / `usage unavailable` when usage is absent, unparseable, or unmeasured (`usage` is omitted from `--format json` output rather than presenting zero tokens as measured). Exits `0` when the evaluated outcome `class` is `success`, and exits non-zero (`1`) when `class` is not `success` (for example `failed` or `uncertain`) or the request fails; the probe report is still written to stdout before exiting.
        - `--models`: Query models supported by the provider instance (requires adapter model-listing support, such as `typesafe`; cannot be combined with spec/text flags).
        - `--project <id|slug>`: Optional project ID or slug providing evaluation project context (requires `project.read` and `project.secret_read` on that project, and the instance must be on the project's allowlist via `scion project system-one add`).
        - `--spec-file <path|->`: Path to an inline System One spec or rule envelope in JSON or YAML, or `-` for standard input.
        - `--text <string>`: Synthetic text bound to `probe.text`.
        - `--text-file <path|->`: Path to a file containing synthetic text bound to `probe.text`, or `-` for standard input (`--spec-file` and `--text-file` cannot both use `-`).
        - `--kind <kind>`: Optional consumer projection kind (`filter`, `route`, `judgment_bool`, `judgment_choice`, or `judgments`).
        - `--rule-id <string>`: Optional rule identifier recorded in evaluation provenance.
        - `--param <key=value>`: Optional rule parameter binding (repeatable).

All five subcommands honor `--format json`.

**Examples:**

```bash
# Register a TypeSafe instance reading the API key from a file
scion admin system-one instance create typesafe-main --adapter typesafe --model jev-1.14.0 --key-file /path/to/typesafe.key

# Register a Gemini Decision 2 instance reading the API key from standard input
# (gemini-decision-1 also remains supported)
scion admin system-one instance create gemini-main --adapter gemini_decisions --model gemini-decision-2 --key-stdin < /path/to/gemini-key.txt

# List configured instances
scion admin system-one instance list

# Update model and concurrency limit on an existing instance
scion admin system-one instance update typesafe-main --model jev-1.15.0 --max-in-flight 16

# Rotate an owned API key from stdin with optimistic concurrency
scion admin system-one instance update typesafe-main --key-stdin --expected-revision 2 < /path/to/new-typesafe.key

# List models reported by a TypeSafe provider instance
scion admin system-one instance probe typesafe-main --models

# Evaluate an inline spec against synthetic text on TypeSafe
scion admin system-one instance probe typesafe-main --spec-file ./probe-spec.json --text "Synthetic test sample."

# Evaluate an inline spec against synthetic text on Gemini Decision 2
scion admin system-one instance probe gemini-main --spec-file ./probe-spec.json --text "Synthetic test sample."

# Delete an instance and its managed internal secret
scion admin system-one instance delete typesafe-main
```

### `scion admin pricing`

Export and import the Hub's operator pricing overrides and model aliases in the portable `scion.pricing-config` v1 JSON format (`/api/v1/admin/pricing/export` and `/api/v1/admin/pricing/import`). Experimental: requires the `tokenomics.pricing` [experiment](/scion/reference/experiments/) (`404` while it is off) and a Hub admin identity holding `hub.config.read` (export) or `hub.config.update` (import). Not available in agent mode; supported on Windows as a client-only Hub command. Changes apply prospectively to usage recorded after import. See [Pricing Config Export & Import](/scion/reference/pricing-config/) for the full JSON schema, limits, and examples.

- **Subcommands:**
    - `export`: Export stored pricing overrides and model aliases as a `scion.pricing-config` v1 JSON document (`GET /api/v1/admin/pricing/export`). Succeeds even when the stored configuration is currently invalid (printing a warning to stderr) so operators can inspect, repair, and re-import it.
        - `-o, --output <path|->`: Write exported JSON to `<path>` (mode `0600`) instead of stdout (`-` writes to stdout).
    - `import <file|->`: Validate and atomically replace all stored pricing overrides and model aliases from `<file>` (`-` reads stdin and requires `--yes` or `--dry-run`, via `POST /api/v1/admin/pricing/import`). Runs a server-side dry run to print the diff and prompts for confirmation unless `--yes` is set. When the file carries `source.hub_revision` from an earlier export, that revision is sent as `If-Match` so concurrent edits fail with `412` unless `--use-current-revision` is passed; externally authored files without `source` fetch the current Hub revision for `If-Match`.
        - `--dry-run`: Validate and print the diff without applying changes.
        - `-y, --yes`: Skip the interactive confirmation prompt.
        - `--use-current-revision`: Use the Hub's current config revision for `If-Match` instead of `source.hub_revision` from the input file.

## Miscellaneous

### `scion doctor`

Checks this machine and, when a Hub is configured, the Hub and the platform it manages. It is for
people checking that Scion is set up and healthy, or troubleshooting agents, from their own
machine. It is not a self-check for ordinary agents (see `sciontool doctor` below), and it is not
available inside agent containers.

**Usage:** `scion doctor [flags]`

**Flags:**

- `--section <name>`: Run only the selected diagnostic section(s): `general`, `hub`, `platform`,
  or `runtime`. Repeatable or comma-separated (for example `--section platform` or
  `--section hub,platform`). Defaults to all sections. Selecting `platform` still connects to the
  Hub and reads its health summary even when `hub` is not selected.
- `--verbose`: Add the per-runtime-broker and per-Hub-instance tables, agent counts by phase,
  integration details, and per-agent readiness streak details to the Platform Health section. Text
  output only: JSON output carries the full summary under `healthSummary` instead.
- `--format json`: Print one JSON object and nothing else on stdout (see below).

**Sections:**

- **General**: Git and tmux on this machine.
- **Hub Health**: Hub reachability (`/healthz`), authentication, where the Hub credential came
  from (`hub-credential`, see the credential sources below), orphaned Runtime Broker references
  (agents and projects whose `runtimeBrokerId` or `defaultRuntimeBrokerId` points to a Runtime
  Broker that no longer exists, with remediation commands), unmapped GCP service accounts of
  the linked project, and checks of this machine's settings (NFS mounts, Kubernetes profiles,
  `flat-placement-preflight` for existing agents pinned to flat Kubernetes Runtime Brokers in
  `server.broker.instances` whose stored pod placement disagrees with their instance's
  `runtime_target`, `legacy-placement-preflight` on hosts without flat instances for `runtimes`
  and `profiles` placement settings and existing agents whose stored pod placement disagrees
  with the resolved operator policy, the deprecated server hub endpoint source on hosts
  configured as a server, telemetry, container images, broker credentials).
  - Container images: on Docker or Podman (not Kubernetes, Cloud Run or the Apple container
    runtime), doctor also inspects each local image that matches a configured harness image
    (from the harness-config directories and the `harness_configs` and harness override settings,
    with `image_registry` and `image_tag` applied; the registry prefix is ignored when matching).
    `container-image-capabilities[<image>]` warns when the image's `scion.sciontool.capabilities`
    label does not list `netns-setup`: with GCP metadata mode `block` or `assign` on Docker or rootful
    Podman, the Runtime Broker cannot confirm support before start, and the start fails if the
    image's sciontool lacks it. `container-image-version[<image>]` is an informational result when
    the image's `org.opencontainers.image.version` or `org.opencontainers.image.revision` label
    differs from this `scion` binary's version or commit; it is skipped for development builds.
    Rebuild or pull an agent image that matches the binary to clear either.
- **Platform Health**: The Hub's health summary (`GET /api/v1/admin/health/summary`), the same
  data as the [health dashboard](/scion/workstation/dashboard/). It shows the overall status, then
  every "Needs attention" item in the Hub's order (critical items as failures, warnings as
  warnings — including `"Integration <name> is degraded"` while a supervised message-broker plugin
  is restarting after a lost session and `"Integration <name> is unhealthy"` after 5 consecutive
  failed restart attempts; see [Message-Bus Plugin Supervision](/scion/hosted/user/external-channels/#message-bus-plugin-supervision)),
  then one line each for the Hub fleet (including the serving Hub's active object storage backend:
  `storage <provider>` with `bucket` and hub-scoped `prefix` when present, e.g.
  `storage gcs (bucket <name>, prefix hubs/<hubID>/)`, matching `healthSummary.hub.storage` in
  `--format json`; unauthenticated `/healthz` reports only `storage_provider`), runtime brokers, agents, dispatch and integrations
  (`N total: H healthy, D degraded, U unhealthy, K unknown`, plus per-integration lines under
  `--verbose`), an `agent-version-skew` line when the `hub.agent_version_skew_visibility`
  [experiment](/scion/reference/experiments/#server-experiments-with-notes) is enabled and active
  running agents report an image or `sciontool` build that differs from the Hub or Runtime Broker
  version (with per-agent details under `--verbose`), a `readiness-streaks` line when active running agents you can read reach `>=3`
  consecutive `not_ready` delivery failures (with per-agent reason, timestamp, and remedy details
  under `--verbose`), an `agent-authority` line (and per-agent "Needs attention" warnings) when active running agents have lost delegation authority due to a broken delegation chain (`<N> running agent(s) lost authority (delegation chain broken); have an authorized user reincarnate or recreate them`, with per-agent state and visible ancestor details under `--verbose`; see [Broken delegation chains](/scion/reference/agent-delegation/#broken-delegation-chains)), the service account check when it cannot run, and the test identity settings
  when any is on. Doctor shows the summary as the Hub computed it and does not recompute the status.
  - Reading the summary needs the `hub.health.read` permission (hub admins). Without it, the
    section shows `requires hub.health.read`, and Hub Health checks runtime brokers and agents
    from the lists you can see instead. That agent check uses the same rule as the dashboard:
    agents in error, crashed or offline count (stopped agents are ignored), and stalled agents do
    not.
  - The summary is read whenever the Hub answers, even if its `/healthz` reports it unhealthy.
    Text that comes from the Hub, such as runtime broker names and integration reasons, is shown
    with control characters removed.
  - If the Hub instance cannot read its database, the section shows "Health data not available
    (database unreachable from this hub instance)" and the list-based checks run.
- **Runtime**: The active container runtime: the Docker or Podman daemon, the Apple container CLI,
  or for Kubernetes and Cloud Run the runtime's own diagnostics (cluster connectivity, namespace
  access, RBAC permissions, CSI drivers, the `shared_dir_storage_class` StorageClass and existing
  shared-dir PersistentVolumeClaims in the namespace on Kubernetes, and on Cloud Run the
  `Cloud Run Instance Service Account (actAs)` check testing `iam.serviceAccounts.actAs` on
  `cloudrun.service_account` plus a warning when `project_storage.homes` is not `shared` on the
  Cloud Run profile).

**Exit status:** doctor reports check results and does not turn them into an exit status. It
exits zero whenever it ran, including when the Hub is unreachable or `/healthz` reports it
unhealthy, when the health summary status is `unhealthy`, or when a runtime diagnostic check
fails; read the results from the text output or from `status` in the JSON output. It exits
non-zero only when the command itself fails, for example on an invalid flag or when it cannot
write its output.

**JSON output:** `--format json` prints a single object, and nothing else, on stdout, for every
runtime. This is format version 2 (see "Changes from the earlier format" below):

```json
{
  "formatVersion": 2,
  "generatedAt": "2026-10-22T10:15:04Z",
  "status": "warn",
  "hub": {
    "endpoint": "https://hub.example.com",
    "source": "healthSummary",
    "version": "1.4.0",
    "instanceId": "7f3c9a2e-1b4d-4e8a-9c1f-0a2b3c4d5e6f",
    "summaryGeneratedAt": "2026-10-22T10:15:03.512Z",
    "auth": {"source": "env_hub_token"}
  },
  "platformHealth": {
    "state": "ok",
    "status": "warn",
    "checks": [
      {"name": "health-summary", "status": "warn", "message": "Platform is degraded (1 item(s) need attention)"},
      {"name": "attention", "status": "warn", "message": "Runtime broker \"gpu-1\" is offline"}
    ]
  },
  "general": {"checks": [{"name": "git", "status": "pass", "message": "git version 2.43.0"}]},
  "hubHealth": {"checks": [{"name": "hub-connectivity", "status": "pass", "message": "Hub at https://hub.example.com is healthy"}]},
  "runtime": {"name": "docker", "checks": [{"name": "runtime", "status": "pass", "message": "Active runtime: docker"}]},
  "healthSummary": {"status": "degraded", "generated_at": "2026-10-22T10:15:03.512Z", "...": "..."}
}
```

When the summary cannot be read, for example without `hub.health.read`:

```json
{
  "hub": {"endpoint": "https://hub.example.com", "source": "healthz", "version": "1.4.0", "auth": {"source": "env_hub_token"}},
  "platformHealth": {
    "state": "skipped",
    "reason": "permission_denied",
    "httpStatus": 403,
    "message": "requires hub.health.read",
    "checks": [{"name": "health-summary", "status": "skip", "message": "requires hub.health.read", "remediation": "..."}]
  }
}
```

Doctor's own keys are camelCase. Each check has `name`, `status` (`pass`, `warn`, `fail`, `skip`
or `info`), `message` and, when there is one, `remediation`; messages and remediations are always
on one line. Every `checks` value is an array, empty when there is nothing to report. A value
doctor did not learn is omitted, never filled in with a guess.

| Key | Meaning |
|---|---|
| `formatVersion` | `2`. Raised when the shape changes in a way that breaks consumers. |
| `generatedAt` | When doctor wrote the report, from this machine's clock, UTC (RFC 3339). |
| `status` | `fail` when any check in any section that ran failed, `warn` when any warned, `pass` otherwise. With all sections it includes the local checks (for example a missing Docker); with `--section` it covers only the selected sections. It does not affect the exit status. |
| `hub` | The Hub that answered. Omitted when no Hub endpoint is configured, or when neither `hub` nor `platform` was selected. |
| `hub.endpoint` | The configured endpoint's scheme, host, port and path, or `(endpoint not shown: it contains @)` (see "Hub endpoint credentials" below). Its query and fragment are never shown. |
| `hub.source` | `healthSummary` when `version`, `instanceId` and `summaryGeneratedAt` come from the health summary; `healthz` when the summary could not be read and `version` comes from `/healthz`. Omitted when the Hub gave neither. |
| `hub.version` | From the summary: the version every live Hub instance reports, or `mixed` when they differ. From `/healthz`: the version of the Hub process that answered. |
| `hub.instanceId` | The Hub instance that served the summary. Only from the summary: `/healthz` does not report an instance. |
| `hub.summaryGeneratedAt` | When the Hub generated the summary, from the Hub's clock. |
| `hub.auth.source` | Where doctor's Hub credential came from (table below). Never the credential, a file path or an identity. Omitted when doctor could not set up a Hub client, since no request was sent. |
| `platformHealth.state` | `ok` when the summary was read; `skipped` when doctor did not get it and knows of nothing wrong with the Hub's ability to produce it; `unavailable` when the Hub was asked and could not produce it. Any state other than `ok` means the platform was **not checked**, never that it is healthy. |
| `platformHealth.status` | Only when `state` is `ok`: the summary's verdict as a check status, `pass` (healthy), `warn` (degraded) or `fail` (unhealthy). Unlike the top-level `status`, it ignores this machine's checks. |
| `platformHealth.reason` | Only when `state` is not `ok`: a reason code (table below). |
| `platformHealth.message` | Only when `state` is not `ok`: the reason in one human-readable line. |
| `platformHealth.httpStatus` | Only when the Hub answered the summary request with an HTTP error. |
| `general`, `hubHealth`, `runtime` | The checks of the General, Hub Health and Runtime sections (empty `checks` arrays when unselected). `runtime.name` is the active runtime, omitted when no project was found or `runtime` was not selected. |
| `healthSummary` | The Hub's summary response body, byte for byte (the Hub's own snake_case keys); omitted when it was not read. |

Platform Health reason codes. They are stable; a new code may be added, so treat an unknown code
like `error`:

| `state` | `reason` | When |
|---|---|---|
| `skipped` | `no_hub_endpoint` | No Hub endpoint is configured. |
| `skipped` | `hub_unreachable` | The Hub did not answer `/healthz` (connection refused, DNS, TLS or timeout), or answered it with an HTTP error. |
| `skipped` | `client_unavailable` | Reserved: doctor could not set up a Hub client. Not normally expected. |
| `skipped` | `permission_denied` | HTTP 403: the caller lacks `hub.health.read`, or is not a user identity (an agent token). |
| `skipped` | `not_supported` | HTTP 404: the Hub predates the health summary. |
| `skipped` | `not_selected` | The `platform` section was not included in `--section`. |
| `unavailable` | `hub_unavailable` | HTTP 503: the Hub instance cannot read its database. |
| `unavailable` | `error` | Anything else: another HTTP status, a timeout, or a response that is not a summary. |

Hub credential sources (`hub.auth.source`), in the order doctor, like every Hub command, picks
them:

| Source | Credential |
|---|---|
| `stored_login` | The login stored by `scion hub auth login` for this Hub. |
| `agent_token_file` | The agent token file of an agent container, whatever kind of token it holds. It **takes precedence over `SCION_HUB_TOKEN`**: inside an agent container doctor uses the agent's identity even when `SCION_HUB_TOKEN` is set. |
| `env_auth_token` | `SCION_AUTH_TOKEN` (an agent token). |
| `env_hub_token` | `SCION_HUB_TOKEN`, for example a hub-boundary access token. |
| `dev` | A development token (`SCION_DEV_TOKEN`, `SCION_DEV_TOKEN_FILE` or `~/.scion/dev-token`). Reported only when that credential is sent; otherwise the source is `transport` or `none`. For a localhost Hub it is also preferred over an agent token file, except in a Hub-managed agent. |
| `transport` | No Hub credential was found; only the transport (proxy) credential configured in the environment, for example for IAP, is attached, when its token can be obtained. If fetching that token fails at request time, the request is sent without it. |
| `none` | No credential was found; requests are sent without one. |

The text output shows the same source as the `hub-credential` line of Hub Health.

**Hub endpoint credentials.** The Hub endpoint (from `--hub` or `SCION_HUB_ENDPOINT`) can carry a
credential, for example in user info or a query parameter. Doctor does not try to recognise one;
it applies a fixed rule, in the text and the JSON output alike:

- An endpoint that contains `@` anywhere is never shown, not even in part. Every mention of it,
  including `hub.endpoint`, reads `(endpoint not shown: it contains @)`. This also applies to an
  `@` that is not user info, such as one in the path.
- For an endpoint that contains `@`, `?` or `#`, no error text from the Hub client or the network
  (which can quote the request URL) appears in any check message or in `platformHealth.message`.
  The message ends with "error details not shown because the Hub endpoint contains @, ? or #"
  instead.
- For any other endpoint, no user info, query or fragment is shown either: the endpoint is shown
  as scheme, host, port and path, and error text is shown with the shared URL redaction applied
  (credential parameters of any URL in it are masked).

**Changes from the earlier format.** The JSON output before format version 2 had no
`formatVersion`. Version 2 breaks it, with no compatibility keys:

| Before | Version 2 |
|---|---|
| `general` (array) | `general.checks` |
| `hubChecks` (array) | `hubHealth.checks` |
| `platformHealth` (array of checks) | `platformHealth.checks`, plus `state`, `status`, `reason`, `message` and `httpStatus` |
| `runtime` (runtime name) | `runtime.name` |
| `checks` (runtime checks) | `runtime.checks` |
| `healthSummary` re-indented | `healthSummary` exactly as the Hub sent it |
| - | new: `formatVersion`, `generatedAt`, `hub` |
| - | new `hubHealth` check `hub-credential` (also in the text output) |

`status` and the exit status are unchanged. The text output and the check names are unchanged
except for the new `hub-credential` line in Hub Health and the endpoint rules above.

**Platform Health for an assistant agent:** an assistant agent that a hub admin has authorized
to monitor the platform runs `scion doctor` from an environment a person owns, not from inside an
agent container (agent containers do not offer the command, and the Hub accepts the health
summary only from user credentials). A hub admin mints a hub-boundary token and the environment
uses it with no stored login and no agent token file (either one takes precedence over
`SCION_HUB_TOKEN`; check `hub.auth.source` in the output):

```bash
scion --global hub token create --boundary hub --name health-check \
  --scopes hub_health:read,broker:read,agent:list --expires 30d
SCION_HUB_TOKEN=scion_pat_... scion doctor --format json
```

`broker:read` and `agent:list` are for the list-based checks; add `hub_integrations:read` to see
integration names.

:::note[In-container diagnostics]
A separate **`sciontool doctor`** command runs *inside* an agent container and diagnoses the
agent's own health — environment variables, Hub token (presence/format/expiry), Hub reachability,
token validity (a read-only check that does not refresh or revoke the token), the GCP metadata server, and the GitHub App token. See
[Harness Authentication](/scion/local/agent-credentials/#diagnostics).
:::

### `scion whoami`

Prints identity details of the current agent container or system user.

- **Outside an agent container**: Gracefully falls back to the system `whoami` command (e.g., printing the current operating system user).
- **Inside an agent container**: Prints the agent's identity. By default, it prints the agent's slug in plain text.

**Usage:** `scion whoami [flags]`

- **Flags:**
    - `--full`: Enriches the output with live metadata from the Hub. 
        - When run in plain text, prints a human-readable multi-line summary of both local environment settings and live Hub details (e.g., agent phase, activity, etc.).
        - When run with `--format json`, includes both Tier 1 and Tier 2 fields in the JSON object.
        - If the Hub is unreachable, the command gracefully degrades to returning environment-only details, printing a warning to `stderr`.
    - `--format json` (persistent global flag): Returns a structured JSON output representing the agent's identity configuration and state.

#### Output Details (`--format json`)

The command populates a structured JSON schema divided into two latency tiers:

##### Tier 1 (Always populated, zero latency, derived from container environment variables)
- `slug`: The agent's slug identifier (falls back to its name if slug is absent).
- `name`: The agent's display name.
- `id`: The unique agent UUID.
- `project` / `projectId`: The assigned project's name and ID.
- `template`: The name of the template used to spawn the agent.
- `harness`: The underlying agent harness (e.g., `codex`, etc.).
- `model`: The model used by the agent.
- `creator`: The identity of the agent's creator.
- `brokerName` / `brokerId`: The running broker's name and ID.
- `cliMode`: The active CLI mode.
- `hubEndpoint`: The endpoint URL of the connecting Hub.
- `hubUrl`: The reconstructed direct URL pointing to the agent's resource page on the Hub (`{hubEndpoint}/agents/{id}`).

##### Tier 2 (Enriched, requires `--full` flag and Hub connectivity)
- `phase`: The current lifecycle phase of the agent (e.g., `running`, `suspended`, `error`).
- `activity`: The current runtime activity status of the agent (e.g., `thinking`, `stalled`, `offline`).
- `labels`: Metadata key-value pairs assigned to the agent.
- `annotations`: System key-value pairs attached to the agent.
- `ancestry`: A lineage array representing the agent's parent/child spawn relationships.
- `taskSummary`: A brief summary of active task execution.
- `messageMode`: The agent's effective [message mode](/scion/hosted/user/messaging/#message-authorization--modes) (`none`, `owner`, `direct`, `tree`, `project` or `hub`), shown as `Msg Mode:` in plain text.
- `experiments`: The hub experiments that are on now, read live from `GET /api/v1/experiments` (shown as `Experiments:` in plain text, `(none)` when none is on). It includes server-checked experiments that also have a web layer, such as `web.decisions`, so an agent can tell which features are available. The key is absent when the Hub could not be asked. The agent environment variable `SCION_HUB_EXPERIMENTS` lists only the experiments dispatched to agents, fixed when the agent starts, so it is not the full list.

##### Token scopes (requires `--full`; read locally, no Hub connectivity needed)
- `scopes`: The scopes of the agent's current Hub token, decoded from the token itself (shown as `Scopes:` in plain text). For example, an agent without `project:artifact:write` cannot publish artifacts; see [Artifacts](/scion/reference/artifacts/).

### `scion update`

Checks for, verifies (checksum, archive containment, and self-check), and atomically replaces the `scion` CLI binary on Linux, macOS, and Windows, with single-step rollback. **Human-mode only** (unavailable inside agent containers, where binaries are managed by the container image).

Configuration is read strictly from global `~/.scion/settings.yaml` (`cli.update.*`) and `SCION_CLI_UPDATE_*` environment variables; project `.scion/settings.yaml` cannot override update settings. See [CLI Updates & Hub Hosting](/scion/local/cli-updates/) for update sources (`github`, `hub`), precedence, passive check caching, and Hub CLI hosting.

**Usage:** `scion update [flags]`

- **Flags:**
    - `--check`: Check the configured source for available updates without modifying the binary.
    - `--dry-run`: Download and verify the archive and binary self-check without replacing the installed binary.
    - `--source <source>`: Override the update source (`github`, `hub`, `custom_url`).
    - `--channel <channel>`: Override the release channel (`stable`, `preview`, `nightly`).
    - `--version <tag>`: Target a specific release tag (overrides `cli.update.pin` for this run).
    - `--hub-endpoint <url|nickname>`: Override the Hub endpoint URL or nickname when `source` is `hub`.
    - `--allow-downgrade`: Permit installing a version older than the current binary (`--yes` alone never bypasses this guard).
    - `--rollback`: Restore the previous binary from backup (`~/.scion/update/backup/`). Mutually exclusive with `--check`, `--dry-run`, `--source`, `--channel`, `--version`, `--hub-endpoint`, and `--allow-downgrade`.
    - `--yes`, `-y`: Skip interactive confirmation prompts (never bypasses `--allow-downgrade`).
    - `--quiet`, `-q`: Suppress non-error output.
    - `--force-replace`: Bypass the package-manager installation guard (Homebrew, Scoop, Winget, system paths).

### `scion version`

Prints the Scion version information and optionally checks for available updates using the same update source configuration as [`scion update`](#scion-update).

**Usage:** `scion version [flags]`

- **Flags:**
    - `--check`: Query the configured update source (`github` by default, or `hub`) for available updates across release channels (`stable`, `preview`, `nightly`). Outputs update availability in plain text by default, or structured JSON when combined with `--format json`.
    - `--source <source>`: Override the update source for `--check` (`github`, `hub`, `custom_url`).
    - `--hub-endpoint <url|nickname>`: Override the Hub endpoint URL or nickname for `--check` when `source` is `hub`.


