# Harness-Config Authoring Guide

How to build a scion harness-config bundle for a coding-agent CLI. Written for
authors who already know their target tool and are building their first scion
harness — typically shipping the bundle in their own repository and installing
it with `scion harness-config install`.

The [codex bundle](codex/) is the reference example throughout: it exercises
every part of the system (declarative auth with env + file methods, custom MCP
translation, telemetry reconciliation, a `dialect.yaml` hook dialect, and a
`provision_test.py`). Read it side by side with this guide.

## What a harness-config is

A harness-config teaches scion how to run a coding-agent CLI (a "harness")
inside an agent container. It is a self-contained directory of:

- **Declarative metadata** (`config.yaml`) the host uses to build the CLI
  command line, select auth, advertise capabilities, and stage inputs.
- **A container-side provisioner** (`provision.py`) that runs inside the agent
  container at the pre-start lifecycle event and performs all harness-native
  file writes (auth files, client settings, MCP registration, instructions).
- **A container image** (`Dockerfile`) with the CLI installed, built on a
  scion base image.
- **Seed files** (`home/`) copied into the agent's home directory.

The split is deliberate: host and broker code never rewrite harness-native
config formats. The host stages *universal* inputs (instructions, system
prompt, auth candidates, MCP servers, telemetry) into a bundle directory in
the agent home; your `provision.py` translates them into whatever your tool
natively reads.

Users install a bundle from a local checkout or straight from GitHub:

```sh
scion harness-config install harnesses/codex
scion harness-config install https://github.com/GoogleCloudPlatform/scion/harnesses/codex
```

Installed bundles live at `~/.scion/harness-configs/<name>/` (global) or
`.scion/harness-configs/<name>/` (project). Resolution precedence is
template → project → global. Related CLI: `scion harness-config
list|show|upgrade|reset|sync|pull`.

## Bundle layout

```
<name>/
  config.yaml        # required — harness metadata, parsed and schema-validated by the host
  provision.py       # container-side provisioner (pre-start)
  scion_harness.py   # vendored shared library imported by provision.py
  capture_auth.py    # thin shim: sys.exit(scion_harness.capture_auth_main())
  dialect.yaml       # optional — data-driven hook-event dialect
  agent-plugins.yaml # optional — native Agent Plugins support (see Capabilities)
  no-auth-env.yaml   # optional — env added only in no-auth mode (see no_auth)
  usage.yaml         # optional — live usage metering capability (see Usage metering)
  model-alias-thinking-levels.yaml # optional — canonical 0-100 thinking level per size alias
  home/              # seeded into the agent home at install time
    .bashrc
    .<tool>/...      # native client settings, hook wiring, notify scripts
  Dockerfile         # image build, FROM ${BASE_IMAGE} (a scion-base)
  cloudbuild.yaml    # optional — Cloud Build config for the image
  provision_test.py  # optional — unit tests for provision.py
  README.md          # install instructions, auth modes, build steps
```

At install time, `provision.py`, `scion_harness.py`, `capture_auth.py`,
`dialect.yaml`, `agent-plugins.yaml`, `no-auth-env.yaml`, `usage.yaml`,
`model-alias-thinking-levels.yaml` (plus `schema/`, `examples/`, `tests/fixtures/`) stay at the
bundle root; everything under `home/` is copied into the harness-config's
`home/` directory verbatim. `Dockerfile`, `cloudbuild.yaml`, `README.md`,
`provision_test.py`, `.gitkeep`, and `init-firewall.sh` are not installed.
Always place seed files under an explicit `home/` prefix — files at the bundle
root that aren't recognized support files are routed through a legacy
filename-mapping table you don't want to depend on.

The install machinery computes a content-hash revision over the bundle
(skipping `cloudbuild.yaml`, `README.md`, `.gitkeep`) that is stamped on
agents for audit, so keep generated files deterministic.

## config.yaml

Validated on load against the settings-v1 JSON schema (`scion` will refuse an
invalid bundle). Fields, grouped by concern:

### Identity

| Field | Meaning |
|---|---|
| `harness` | Harness type name (required). Also the default `--dialect` your hooks should use. |
| `name` | Optional override for the config's directory-derived name (no path separators). |
| `image` | Container image tag the runtime launches, e.g. `scion-codex:latest`. Must match what your Dockerfile builds. |
| `user` | In-container user; use `scion` (created by scion-base with uid 1000). |

### Provisioner

```yaml
provisioner:
  type: container-script
  interface_version: 1
  lib: vendored
  command: ["python3", "/home/scion/.scion/harness/provision.py"]
  timeout: 30s
  lifecycle_events: [pre-start]
  required_image_tools: [python3]
```

`type: container-script` is the only supported type for new harnesses.
`lib: vendored` tells the host to stage *your* bundle's `scion_harness.py`
next to `provision.py` (the alternative, `injected`, uses the copy embedded
in the scion binary — fine for quick experiments, but vendored gives you a
pinned, reviewable library version). `required_image_tools` lists binaries
that must exist in the image (`python3` always; add `jq` etc. if your
provision-time hook commands need them).

### Command construction

```yaml
command:
  base: ["codex", "--sandbox", "danger-full-access", ...]
  task_flag: "--prompt"          # omit for positional task argument
  task_position: after_base_args # or before_base_args
  resume_flag: "resume --last"   # split on whitespace into argv tokens
  system_prompt_flag: "--system-prompt"  # only if the CLI accepts a native flag
```

The host assembles: `base... [resume tokens] [harness args] [task]` (default
`after_base_args`), or `base... [resume tokens] [task] [harness args]` with
`before_base_args`. Pick the position that matches how your CLI parses argv
when extra flags are passed through — this is a common parity bug (see the
comments in the codex and opencode configs). `resume_flag` is whitespace-split,
so multi-token resume subcommands work. If `system_prompt_flag` is set, the
host appends it with the staged system-prompt content at launch.

Base flags should put the tool in full-permission, non-interactive-approval
mode (`--yolo`, `--dangerously-skip-permissions`, `approval_policy = never`,
etc.) — the agent runs unattended inside a sandboxed container.

> **⚠ Always configure the CLI for interactive/REPL mode.**
> The Scion runtime manages the terminal session via a PTY, delivers task
> prompts as input, and expects the tool to stay running for the agent's
> entire lifetime. `command.base` must launch the CLI in its interactive
> (REPL) mode — **not** single-prompt or batch mode. Single-prompt flags
> (e.g. `-p`, `--single`, `--batch`) cause the tool to exit after one task,
> breaking session management, resume, and follow-up prompts.
>
> ```yaml
> # WRONG — single-prompt mode exits after one task
> command:
>   base: ["grok", "-p", "--yolo"]
>
> # RIGHT — interactive mode stays running
> command:
>   base: ["grok", "--yolo"]
> ```

### Prompts, instructions, skills

| Field | Meaning |
|---|---|
| `config_dir` | Harness-native config directory relative to home, e.g. `.codex`. |
| `skills_dir` | Where installed skills land, e.g. `.codex/skills`. |
| `instructions_file` | Home-relative file your provisioner projects scion instructions into, e.g. `.codex/AGENTS.md`. |
| `system_prompt_file` | Home-relative native system-prompt file, if the tool has one. |
| `system_prompt_mode` | `native` (tool has a real system-prompt channel), `prepend_to_instructions` (downgrade into the instructions file), or `none`. |

> **All paths must be relative** (e.g. `.copilot/skills`, not `~/.copilot/skills`).
> The Go provisioner joins them with `agentHome` via `filepath.Join`; `~` is
> **not** expanded and will produce a broken literal path like
> `/home/scion/~/.copilot/skills`.

`scion_harness.project_instructions()` honors `system_prompt_mode` and
`skills_dir` from these fields. It projects system prompt and instruction
content by default, but `include_skills` defaults to `False` because scion's
host-side provisioner already installs skills as individual files under
`skills_dir`. Only pass `include_skills=True` for a harness that has no native
skills directory and must inline `SKILL.md` content into its instruction file.

### Models

```yaml
model_aliases:
  small: gpt-5.4-mini
  medium: gpt-5.4
  large: gpt-5.5
  extra-large: gpt-5.5
```

Templates reference abstract sizes. Provide all four conventional aliases.

Scion delivers the agent's model to the container in the `SCION_MODEL` env
var — that is the only live channel. `SCION_MODEL` may still carry a raw tier
name (e.g. on resume/restart paths where the Go side had no alias table to
resolve against), so resolve it in `provision.py` with the shared helper:

```python
model = scion_harness.resolve_model(ctx) or "<your default>"
```

`scion_harness.resolve_model(ctx)` (`harnesses/scion_harness.py`) is a Python
port of `config.NormalizeModelAlias` / `config.ResolveModelAlias`
(`pkg/config/templates.go`): it reads `SCION_MODEL`, normalizes shorthand
(s/m/l/xl and case) the same way Go does to recognize a size tier, and maps
a recognized tier through `ctx.harness_config["model_aliases"]`, returning
`""` when nothing is set. Concrete, non-tier names are returned with their
original case — unlike Go, which lower-cases them too — because `SCION_MODEL`
can arrive un-normalized from a path Go never touches (an explicit
template/hub `env:` entry), and case-sensitive concrete IDs are real (e.g.
OpenAI fine-tuned model suffixes). Scion also passes `--model <resolved>` on
the CLI command line when the agent has a model configured, so a harness-side
spelling the Go side does not accept for a *tier* would make the two
disagree — that is why tier normalization must stay in lockstep with the Go
side, which `resolve_model` already does for you. Then write the result to
the tool's native settings file or the env overlay.
Do **not** pin the tool's model env var in the `env` block below — see the
precedence note there.

### Environment

- `env`: static env vars set in the container.
- `env_template`: values with placeholder expansion (see table below).

#### Template variables

`env_template` values are expanded by `expandEnvTemplate`
(`pkg/harness/container_script_harness.go`) before they are injected into the
container environment. The following placeholders are supported — these are the
**only** three; any other `{{ .… }}` token is left as-is:

| Placeholder | Expands to |
|---|---|
| `{{ .AgentName }}` | The agent's name (e.g. `my-agent`). |
| `{{ .AgentHome }}` | The **host-side** path to the agent's home directory. This is the path on the machine running scion, *not* the container's `$HOME`. |
| `{{ .UnixUsername }}` | The unix username of the agent user inside the container (e.g. `scion`). |

> **⚠ Warning — `{{ .AgentHome }}` is a host path.**
> Because `{{ .AgentHome }}` resolves to the host-side agent home directory,
> it should generally **not** be used to construct paths that the containerized
> tool will consume at runtime — the host path does not exist inside the
> container. Tools should rely on their own default `$HOME`-relative paths
> instead. Misuse of `{{ .AgentHome }}` was the root cause of
> [#1225](https://github.com/GoogleCloudPlatform/scion/pull/1225).

```yaml
# WRONG — AgentHome is the host path, not container $HOME
env_template:
  TOOL_HOME: "{{ .AgentHome }}/.tool"

# RIGHT — use placeholders for custom tool variables
env_template:
  MY_TOOL_AGENT: "{{ .AgentName }}"
```

Precedence: container env (`env`, `env_template`, template/CLI env) beats the
`env.json` overlay your provisioner writes — the overlay only adds keys that
are not already set, so a runtime value can never be masked by a harness
script. That makes the `env` block the wrong place for anything the
provisioner needs to compute at start time (the selected model, auth-mode
dependent vars); put the default in `provision.py` instead.

### Interrupts

`interrupt_key` (tmux key, e.g. `C-c` or `Escape`), and for tools needing a
multi-key interrupt, `interrupt_signal: sequence` +
`interrupt_sequence: [Escape, C-c]` (each entry sent as a separate key).

### Readiness and delivery

Two optional blocks describe when the tool is ready for a pasted message and
how a pasted message is submitted. Durations are Go duration strings
(`300ms`, `1.5s`, `1m30s`). Durations need a unit, so write zero as `0s`:
the schema rejects a bare `0`. Only the units `ns`, `us`, `ms`, `s`, `m`
and `h` are accepted (not `µs`).

```yaml
ready:
  strategy: hook                    # hook | delay (default delay)
  settle: 1.5s                      # 0 to 60s; default 8s for delay, 1.5s for hook
  timeout: 90s                      # hook only, 10s to 10m; default 90s
  pane_pattern: ""                  # optional Go RE2 regex (<= 512 bytes) ANDed with strategy
delivery:
  submit_keys: [Enter]              # 1 to 4 tmux key names; default [Enter]
  extra_submits: 2                  # 0 to 5; default 2
  extra_submit_delay: 300ms         # 0 to 5s; default 300ms
  escape_json_slash_commands: false # escape whitespace-preceded /<letter> as \/ in JSON envelopes; default true for antigravity, false otherwise
  verify: none                      # none | hook (default none; built-in hook for claude and antigravity; custom harnesses keep legacy behavior)
  verify_events: [prompt-submit]    # normalized hook events that confirm submission: prompt-submit, model-start
  verify_timeout: 10s               # 1s to 60s; default 10s
  retries: 1                        # 0 to 3; default 1 (retried only when harness stays idle)
```

**`ready`.** One rule: the tool is ready at *signal time + `settle`* (and, when
`pane_pattern` is set, once `tmux capture-pane` matches it).

- `hook`: the signal is the ready marker that a session-start hook writes
  for the current run (with millisecond precision in `/tmp/scion-harness-ready`).
  Use it only when the tool fires a session-start hook at startup, before any
  user input. `timeout` is the deadline from launch: when `delivery.verify` is
  `none`, the message is pasted anyway after `timeout`; when `delivery.verify`
  is `hook`, a readiness timeout returns `not_ready_timeout` without pasting so
  the Hub holds and redrives the message once the agent is ready.
- `delay`: the signal is the creation of the tmux session. Use it when the
  tool has no early hook. `timeout` is not allowed with `delay`.

The broker passes the resolved `ready` block (project, template and hub
harness-config overrides included) to the container, and both readiness
readers use it: `sciontool init`, which ends the agent's initializing state,
and the broker's wait before it pastes a held message. A session-start from
`/clear` or `/compact` never counts as the hook signal. The built-in bundles
use `hook` for claude, gemini-cli, grok-build and pi, and `delay` 8s for every
other harness; change a value only with evidence that the tool reads its
input by then. The copilot bundle uses `delay` because its `sessionStart`
fires only when the first prompt is submitted, so `hook` held the first
message of an agent started without a task for the whole `timeout`. A
harness-config with no `ready` block gets the block of the built-in bundle
for its `harness` type, or `delay` 8s if there is none.

**`delivery`.** A message is loaded into a tmux buffer and pasted with
bracketed paste. Then each key in `submit_keys` is sent with its own
`tmux send-keys` call. After that, the whole `submit_keys` list is sent
`extra_submits` more times, with `extra_submit_delay` before each pass. An
empty message (a bare confirmation) sends `submit_keys` once, with no extra
passes. The defaults give paste, Enter, then two more Enters 300ms apart.

**Delivery verification (`verify`, `verify_events`, `verify_timeout`, `retries`).**
When `verify: hook` is set, in-container exec-path delivery (`sciontool deliver`)
checks `/tmp/scion-prompt-events` (updated by `sciontool hook` on normalized
`prompt-submit` and `model-start` events) for up to `verify_timeout` after
submitting. If the counter advances, the message is reported `delivered` with
`verified: true`. If the harness was busy at paste time (queuing input), it is
reported `delivered` with `verified: false` and `verify: "busy"`. If the
harness was idle and remained idle, delivery retries from readiness up to
`retries` times before reporting `unconfirmed` (stored as `partial`). Custom
harnesses default to `verify: none`.

> **Built-in defaults applied in code.** Claude's `verify: hook`
> (`verify_events: [prompt-submit]`) default is applied in Go code
> (`ResolvedDelivery()`), not written into its bundled `config.yaml` file —
> matching `escape_json_slash_commands`, so bundled configs stay compatible
> with pre-3698 schema validation.

**Mixed-version and upgrade notes:**

- `sciontool deliver --capabilities` advertises the container's resolved verify
  mode (`resolved_verify`, an additive JSON field ignored by older brokers).
  The broker caches it per container run and drives delivery decisions from the
  container-reported mode rather than broker-side `ds.Verify`.
- For `verify: none` (and images omitting `resolved_verify`), the broker keeps
  its pre-flush readiness wait outside `injectionLock` and passes
  `--no-ready-wait` to `sciontool deliver`.
- For `verify: hook`, readiness runs in-container inside `sciontool deliver`
  (serialized behind the broker's per-container `injectionLock` and
  in-container `flock(/tmp/scion-deliver.lock)`), and transient errors never
  fall back to a blind legacy paste.
- **Old images (without `sciontool deliver`):** definitively unavailable probes
  are cached and fall back to the legacy multi-exec tmux sequence
  (`verified: false`, `verify: "legacy"`).
- **Transient probe failures:** hold the message as `not_ready` (fail-safe when
  the container's verify mode is unknown) rather than pasting blind; the Hub
  redrives the held message once the agent is ready.
- **Mixed upgrade window (old broker + new image):** a container started by a
  pre-upgrade broker on a newer image has no `SCION_HARNESS_DELIVERY` env var,
  so `sciontool deliver` uses its default submit settings (`Enter`, 2 extra
  submits, `300ms` delay); this affects only `generic` or custom harnesses
  during that mixed window.

Each key must be 1 to 32 bytes, with no whitespace or control characters,
and must not start with `-` (tmux would read it as a `send-keys` option).
It must not end with `;` either: tmux strips a trailing `;` from the
argument and treats it as a command separator, so `Enter;` would arrive as
`Enter` and `;` would send nothing, with no error.

Message delivery reads the embedded bundle's `delivery` block, the same as
the interrupt keys. Project, template and hub harness-config overrides do not
change it yet.

Write both blocks out in full, even where they equal the defaults, so the
values are visible to authors. If a value fails validation and the config
reaches the runtime by a path that skips load-time validation, the runtime
uses the default for that field and logs a warning.

#### Pane-pattern readiness, built-in Antigravity defaults, and Conduit verification

- **`ready.pane_pattern`:** optional Go RE2 regular expression (at most 512 bytes)
  ANDed with `ready.strategy` during in-container readiness waits (`sciontool deliver`
  and the Conduit `deliver-message` route). Once the strategy's signal + `settle`
  has elapsed, the container polls `tmux capture-pane -p -t scion:0` until the
  pattern matches or the readiness deadline expires. `pane_pattern` applies even
  when `delivery.verify` is `none` (if it never matches under `verify: none`, the
  fallback blind paste happens after `settle + 30s` for `delay` or `timeout` for
  `hook`). When `delivery.verify` is `hook`, an unmatched `pane_pattern` returns
  `not_ready_timeout` without pasting and holds the message until ready.
- **Antigravity built-in defaults (applied in code):** to keep bundled
  `config.yaml` files compatible with the pre-#3698 settings schema, Antigravity's
  verification and pane-pattern defaults live in `builtinHarnessDeliveryDefaults`
  (`pkg/config/settings_v1.go`):
  - `ready.pane_pattern`: `(?m)^─{10,}\r?\n>[^\n]*\r?\n─{10,}` (matches the
    horizontal-rule-bounded input box on fresh boot, idle, `-continue` resume,
    and busy states without matching the `Signing in...` splash screen).
  - `delivery.verify`: `hook`, `delivery.verify_events`: `[model-start]`,
    `delivery.verify_timeout`: `10s`, `delivery.retries`: `1`.
  - Antigravity's `PreInvocation` (`model-start`) also fires with
    `invocationNum >= 1` for post-tool continuation model calls inside an
    in-flight turn; `sciontool hook` advances the confirmation counter only when
    `invocationNum == 0`, while still tracking `model-start`/`model-end` for
    busy detection.
- **Conduit-route verification:** when `hub.conduit_deliver` is enabled, the
  in-container `deliver-message` control route runs the same
  `tmuxdeliver.DeliverVerified` library as `sciontool deliver` (sharing
  `/tmp/scion-deliver.lock`, `pane_pattern`, hook confirmation, and retries,
  bounded within `HubDeliverTimeout`), and reports `verified`, `verify`, and
  `attempts` back to the Hub (`unconfirmed` maps to `partial`; `not_ready`
  unbinds and enters the `hold_kind=ready` hold).

### Capabilities

An honest support matrix consumed by templates, preflight checks, and UIs:

```yaml
capabilities:
  limits:
    max_turns: { support: "yes" }
    max_model_calls: { support: "no", reason: "no model start/end hook events" }
    max_duration: { support: "yes" }
  telemetry:
    enabled: { support: "yes" }
    native_emitter: { support: "yes" }
  prompts:
    system_prompt: { support: "partial", reason: "downgraded into AGENTS.md" }
    agent_instructions: { support: "yes" }
  auth:
    api_key: { support: "yes" }
    auth_file: { support: "yes" }
    oauth_token: { support: "no" }
    vertex_ai: { support: "no", reason: "..." }
    bedrock: { support: "no", reason: "..." }
  mcp:
    stdio: { support: "yes" }
    sse: { support: "partial", reason: "mapped to single HTTP type" }
    streamable_http: { support: "yes" }
    project_scope: { support: "no", reason: "demoted to global" }
  resume: { support: "yes" }
```

Every field takes `support: yes|partial|no` plus an optional `reason` (give
one for anything but `yes`). What each signals:

- **limits.max_turns / max_model_calls** — enforceable only if your hook
  wiring emits the corresponding normalized events (`prompt-submit`,
  `model-start`/`model-end`). Don't claim support without the events.
- **limits.max_duration** — wall-clock; effectively always `yes`.
- **telemetry.enabled / native_emitter** — whether scion can toggle telemetry
  and whether the tool emits OTEL natively (vs. scion inferring from hooks).
- **prompts.system_prompt** — `yes` only for a true native system-prompt
  channel; `partial` when `system_prompt_mode: prepend_to_instructions`.
- **auth.\*** — which auth types in your `auth:` block actually work.
- **mcp.\*** — transports your provisioner translates; `project_scope`
  reflects whether project-scoped servers are honored or demoted to global.
- **resume** — whether `resume_flag` genuinely restores a session.

**Agent Plugins support goes in `agent-plugins.yaml`, not in `capabilities`.**
The bundle file sits next to `config.yaml` and has the same shape as a
capability field:

```yaml
support: "partial"
reason: "Native install via local marketplace; Codex skips sse MCP servers"
```

It declares what this bundle's `provision.py` can install, so it is refreshed
together with the provisioner scripts on seeding and `harness-config upgrade`.
The harness reports it as the `agent_plugins` capability. A bundle without the
file (and without the deprecated key below) has no plugin support: Scion
reports it as predating Agent Plugins. An unreadable or invalid file (including
a support level this Scion version does not know) is a warning, not a load
error: Agent Plugins is treated as `no` with the error as the reason. Every
bundled harness must ship a valid file; CI parses them strictly.
`capabilities.agent_plugins` in `config.yaml` is deprecated: it is still read
when the bundle has no `agent-plugins.yaml`, but hubs, brokers and CLIs built
before Agent Plugins reject `config.yaml` with that key
(ptone/scion#5196). The same applies to any new key: binaries already deployed
validate `config.yaml` against their own schema, so data they do not need to
read belongs in a separate bundle file.

### Usage metering (`usage.yaml`)

**Live usage metering capabilities go in `usage.yaml`, not in `config.yaml`.**
Like `agent-plugins.yaml` and `no-auth-env.yaml`, `usage.yaml` sits next to
`config.yaml` so older binaries ignore it and updates ship via seeding and
`scion harness-config upgrade` without image rebuilds:

```yaml
# harnesses/<name>/usage.yaml
schema_version: 1
usage:
  live:
    source: native          # native | hooks | sqlite_native | file_tailer | none
    token_types:
      - input
      - output
      - cache_read
      - cache_write
      - reasoning
    not_applicable_token_types: []   # e.g. [cache_write] for gemini-cli
    counts_failed_calls: true
```

- `schema_version` must be `1`.
- `usage.live.source` declares the Track 1 live metering mechanism: `native`,
  `hooks`, `sqlite_native`, `file_tailer`, or `none`.
- `usage.live.token_types` lists the canonical token types emitted live
  (`input`, `output`, `cache_read`, `cache_write`, `reasoning`). Leave empty
  (`[]`) for calls-only harnesses (`source != none`) or unmeasured harnesses
  (`source: none`).
- `usage.live.not_applicable_token_types` lists canonical token types that do
  not apply to the harness's provider API (for example `cache_write` on
  `gemini-cli`); entries must be disjoint from `token_types`.
- `usage.live.counts_failed_calls` indicates whether failed model calls are
  reported live (must be `false` when `source: none`).
- Unknown keys at any level (including the future `usage.trajectory` section)
  are ignored for forward compatibility. An unreadable, invalid, or
  unsupported-version `usage.yaml` — including a newer bundle that introduces a
  future/unknown `usage.live.source` enum value or an unknown `token_types` /
  `not_applicable_token_types` entry — logs a warning and causes older runtimes
  to treat the whole usage capability as `nil` (unknown) while keeping the
  harness usable. Introducing a new token type therefore requires a
  `schema_version` bump or retirement of older runtimes. Every bundled harness
  must ship a valid `usage.yaml`; CI parses them strictly.

### Per-alias thinking levels (`model-alias-thinking-levels.yaml`)

**Per-alias thinking levels go in `model-alias-thinking-levels.yaml`, not in
`config.yaml`.** Like `usage.yaml`, `agent-plugins.yaml`, and
`no-auth-env.yaml`, it sits next to `config.yaml` so older binaries ignore it
without failing schema validation and updates ship via seeding and
`scion harness-config upgrade`:

```yaml
# harnesses/<name>/model-alias-thinking-levels.yaml
schema_version: 1
levels:
  small: 25
  medium: 50
  large: 50
  extra-large: 75
```

- `schema_version` must be `1`.
- `levels` maps canonical size aliases (`small`, `medium`, `large`,
  `extra-large`) to canonical 0–100 thinking levels, which are then mapped
  through `config.yaml`'s `thinking:` block inside the container.
- Unknown keys are rejected by the strict parser. An unreadable, invalid, or
  unsupported-version file logs a warning and leaves the alias levels `nil`
  without failing the harness-config load.
- The Hub pairs `model_aliases` and `model-alias-thinking-levels.yaml` from the
  same bundle; an explicit request `--thinking-level` overrides the alias
  level, while the alias level overrides project, template, and Hub defaults.

### Auth

```yaml
auth:
  default_type: api-key
  types:
    api-key:
      required_env:
        - any_of: ["CODEX_API_KEY", "OPENAI_API_KEY"]
    auth-file:
      required_files:
        - name: CODEX_AUTH
          type: file
          target_suffix: "/.codex/auth.json"
          field: CodexAuthFile
  autodetect:
    env:
      CODEX_API_KEY: api-key
      OPENAI_API_KEY: api-key
    files:
      CODEX_AUTH: auth-file
```

- `types.<name>.required_env` — list of `any_of` groups; each group needs at
  least one var present. Multiple groups = all groups required (e.g.
  vertex-ai needs a project var AND a region var).
- `types.<name>.required_files` — file credentials. Key fields:
  - `name`: secret key (also the capture-auth key and staging filename).
  - `target_suffix`: in-container path suffix, e.g. `/.codex/auth.json`;
    used to match host file mappings and to derive the capture source
    (`~` + suffix).
  - `field`: the Go `AuthConfig` field this file maps to (needed for the
    hardcoded set of known credential files the host knows how to gather;
    see Known Gaps).
  - `alternative_env_keys`: env vars that satisfy the requirement instead of
    the file (e.g. `GOOGLE_APPLICATION_CREDENTIALS` for ADC).
  - `skipped_when_gcp_service_account_assigned`: drop the requirement when a
    GCP workload identity is attached.
  - `required`: broker must source the secret before dispatch (vs.
    documentary).
- `autodetect` — maps discovered env vars / file secrets to an auth type when
  the user didn't select one explicitly. A file credential wins over an env
  credential, except that when `default_type` is `api-key`, an env API key
  wins over a `vertex-ai` file credential (for example `gcloud-adc`).

Conventional type names — `api-key`, `oauth-token`, `auth-file`, `vertex-ai`, `bedrock` —
line up with the `capabilities.auth` matrix; use them.

Declare every method your provisioner accepts, with the same name and the
same credentials. On a broker start, Scion rejects the start before any
container is created when the selected auth type is env-only (it declares
`required_env` but no `required_files`) and none of its keys are staged. It
does the same when no type is selected, the harness has no `no_auth`, and no
declared type is satisfied. Types that declare `required_files`, and keys
named `SCION_*`, are never rejected. A method your `provision.py` accepts but
this block does not declare, or declares as env-only while the provisioner
also accepts a file, can therefore be rejected on the broker even though the
provisioner would accept it.

### no_auth

```yaml
no_auth:
  behavior: drop-to-shell
  command: codex login --device-auth
  message: |
    This agent started without credentials.
    Run: codex login --device-auth
    Then run: python3 /home/scion/.scion/harness/capture_auth.py
```

When no credentials are found, instead of failing, the agent drops to a shell
with your message. The user logs in interactively, then runs the staged
`capture_auth.py`, which reads `inputs/capture-auth-config.json` (generated by
the host from your `required_files` declarations) and stores each credential
as a secret via `scion secret set` — so the next agent starts
authenticated.

`command` is optional: without it the agent starts the shell with the message
only.

**Env for no-auth mode goes in `no-auth-env.yaml`, not in `config.yaml`.** The
file sits next to `config.yaml` and holds one key, `env`, a map of variable
names to literal values. Scion adds them to the container only when the agent
runs in no-auth mode (the bundle needs a `no_auth` block), never for a start
with credentials. An entry never replaces env set by settings, the agent or
the hub, and names reserved for scion (`SCION_*`, `GCE_METADATA_*`, hub-only
keys) and entries with an empty value are ignored with a warning, as is an
invalid file; an entry whose name is empty or contains `=` is ignored without a
warning. Like
`agent-plugins.yaml`, it is kept out of `config.yaml` so older binaries can
still validate `config.yaml`; they ignore the file. Copilot's `no-auth-env.yaml`
names a missing session bus. It is only a fallback: Copilot's `config.yaml` `env`
already sets `DBUS_SESSION_BUS_ADDRESS: "disabled:"` by default for every start,
and a value already set is never replaced:

```yaml
# harnesses/copilot/no-auth-env.yaml
env:
  DBUS_SESSION_BUS_ADDRESS: unix:path=/home/scion/.scion/harness/no-session-bus
```

### MCP (declarative mapping)

If your tool's MCP registry is a JSON file with per-server entries that match
the universal schema 1:1 (command/args/env/url/headers plus a transport-type
field), declare a mapping and skip custom code:

```yaml
mcp:
  global_config_file: .copilot/mcp-config.json   # home-relative
  global_config_path: mcpServers                 # dotted path in the JSON
  transport_field: type
  transport_map:
    stdio: local
    sse: http
    streamable-http: http
```

Your provision.py then calls `scion_harness.apply_mcp_servers_simple(...)`.
If the native format is TOML or structurally different (codex, opencode),
leave `mcp:` out and write a translate function using
`scion_harness.apply_mcp_translated(...)` instead.

### dialect (inline)

There is also a free-form `dialect:` map field in the schema; current bundles
use a separate `dialect.yaml` file instead (see Hooks below).

## Runtime contract: host staging → provision.py

At agent provision time, the host (`ContainerScriptHarness`) stages a bundle
into the agent home. Inside the container it appears as:

```
$HOME/.scion/harness/
  manifest.json        # what/where — read by scion_harness.run()
  config.yaml          # your config, verbatim
  provision.py         # your script (chmod 755)
  scion_harness.py     # staged per provisioner.lib mode
  capture_auth.py      # if present in the bundle
  dialect.yaml         # if present in the bundle
  inputs/
    instructions.md            # composed agent instructions (if any)
    system-prompt.md           # system prompt content (if any)
    auth-candidates.json       # candidate env vars, secret file paths, explicit type
    mcp-servers.json           # universal MCP server map (if any configured)
    telemetry.json             # effective TelemetryConfig + env overlay
    resolved-skills.json       # resolved skills (if any)
    capture-auth-config.json   # generated from auth required_files
  outputs/             # your script writes here
    resolved-auth.json
    env.json
    status.json        # written by sciontool, not your script (see below)
  secrets/             # 0600 files, one per credential
    <ENV_VAR_NAME>
    <FILE_SECRET_NAME>
```

The host also writes a trusted lifecycle hook at
`$HOME/.scion/hooks/pre-start.d/20-harness-provision` that runs
`sciontool harness provision --manifest $HOME/.scion/harness/manifest.json`,
which executes your `provisioner.command` on every agent start/resume. Secret
env vars are stripped from the script's process environment — read secret
*values* from the staged files in `secrets/` (via the `ProvisionContext`
helpers), never from `os.environ`.

`outputs/status.json` is owned by `sciontool harness provision`; do not write
it from your script. It holds the last run's outcome (`running`, `ok`, or
`failed` with the error). On failure that error (secret-scrubbed, single
line, capped at 1 KiB) is appended to the agent's "pre-start hook failed"
status message, so make your `ProvisionError` messages say what is missing
and never include credential values.

`manifest.json` gives you: `schema_version`, `command` (`"provision"`),
`agent_name`, `agent_home`, `agent_workspace`, `harness_bundle_dir`,
`harness_config` (your parsed config.yaml — read `instructions_file`,
`system_prompt_mode`, etc. from here rather than hardcoding), `inputs` /
`outputs` paths, and `platform`. For the model, use
`scion_harness.resolve_model(ctx)`, which reads `SCION_MODEL` and maps it
through `harness_config["model_aliases"]` — see the Model resolution section
above.

### What provision.py must do

1. Select an auth method (`ctx.select_auth(AUTH)`) and write the tool's
   native credential file(s) or env overlay.
2. Project instructions: `scion_harness.project_instructions(ctx,
   instructions_file)`. Leave `include_skills` at its default `False` when
   your config declares `skills_dir`; pass `include_skills=True` only for
   harnesses that cannot load skills from files.
3. Translate MCP servers (`apply_mcp_servers_simple` or
   `apply_mcp_translated`).
4. Reconcile telemetry into native client settings if the tool supports it
   (`ctx.telemetry`).
5. Any other native writes: trust the workspace, pre-approve keys, disable
   auto-update/onboarding prompts, generate hook files.
6. Write outputs: `ctx.write_outputs(resolved, env={...})` —
   `resolved-auth.json` records the chosen method; `env.json` maps env vars
   to project into the harness process (values may be literal or `${VAR}`
   placeholders resolved from the environment at launch).

Keep the script **stdlib-only** and **idempotent** — it runs on every start
and resume. Use the library's atomic write and managed-marker helpers; never
clobber user edits outside your managed regions.

Minimal skeleton (see [codex/provision.py](codex/provision.py) for the real
thing):

```python
import scion_harness

AUTH = scion_harness.AuthSpec("mytool", [
    scion_harness.env_method("api-key", any_of=["MYTOOL_API_KEY"]),
    scion_harness.file_method("auth-file", path="~/.mytool/auth.json",
                              secret_key="MYTOOL_AUTH"),
])

def provision(ctx: scion_harness.ProvisionContext) -> None:
    resolved = ctx.select_auth(AUTH)
    # ... write native auth/config files ...
    scion_harness.project_instructions(
        ctx, str(ctx.harness_config.get("instructions_file") or "AGENTS.md"))
    ctx.write_outputs(resolved, env={})

if __name__ == "__main__":
    scion_harness.run("mytool", provision)
```

## scion_harness.py

The shared, stdlib-only library. **Vendor it**: copy the canonical
`harnesses/scion_harness.py` from the scion repo into your bundle, set
`provisioner.lib: vendored`, and update your copy manually when you pick up
new library features. Guard against staleness at the top of provision.py:

```python
assert scion_harness.INTERFACE_VERSION >= 2
```

(Bundles inside the scion repo itself are kept in sync mechanically via
`go generate ./harnesses/` or, from the repo root, `go run ./harnesses/gen`;
both stamp a `GENERATED FILE` header and produce identical output. External
bundles just track the canonical file.)

Key API surface:

- **`run(harness_name, provision_fn)`** — entry-point scaffold: parses
  `--manifest`, loads it, dispatches the `provision` command, maps
  `ProvisionError`/`OSError` to exit code 1 (`EXIT_UNSUPPORTED = 2` for
  unknown commands).
- **`ProvisionContext`** — properties: `bundle_dir`, `inputs_dir`, `home`,
  `workspace`, `harness_config`, `candidates`, `explicit_type`, `env_keys`,
  `file_paths`, `env_secret_files`, `file_secret_files`, `telemetry`.
  Methods: `read_secret(name)` / `read_file_secret(name)`
  (staged secret values, trailing newline stripped), `read_input_text(name)`,
  `select_auth(spec)`, `write_outputs(resolved, env=, extra=)`,
  `info()` / `warn()` (stderr).
- **`resolve_model(ctx)`** — reads `SCION_MODEL`, normalizes shorthand (see
  the Model resolution section above), and maps the result through
  `ctx.harness_config["model_aliases"]`; returns `""` when nothing is set.
- **`resolve_thinking(ctx)`** — reads `SCION_THINKING_LEVEL` (0-100), parses
  and clamps it with `parse_thinking_level`, and maps it through
  `ctx.harness_config["thinking"]` (the config.yaml `thinking:` block:
  `levels: [{max, value}]` plus optional `default`) via `map_thinking_level`.
  Returns the native value string, or `None` when the provisioner should emit
  nothing. Writing the value to the harness's native knob stays in
  provision.py. Requires `INTERFACE_VERSION >= 3`. Three writers ship as
  examples: codex writes a TOML key (`model_reasoning_effort`), antigravity
  adds a CLI flag in its wrapper script (`agy --effort`), and claude adds an
  env var to the `write_outputs(env=...)` overlay (`CLAUDE_CODE_EFFORT_LEVEL`).
- **Auth engine** — `AuthSpec(harness, [methods])` with
  `env_method(name, any_of=/all_of=, hint=, env_fallback=)` and
  `file_method(name, path=, secret_key=, hint=, present_check=)`. A file
  already in the container at `path` satisfies a file method unless
  `present_check(path)` returns False; set it when that path can also hold
  a non-credential file (copilot's `config.json` holds settings too). Staged
  file secrets and candidate file mappings always satisfy it. `select_auth` honors an
  explicit user selection, otherwise tries methods **in declaration order**
  (your precedence), checking staged candidates/secrets before any env
  fallback; raises `ProvisionError` with the accumulated hints if nothing
  matches, or returns `ResolvedAuth(method="none")` when `no_auth` behavior
  is configured and no candidates were staged.
- **`project_instructions(ctx, target, ...)`** — composes
  `inputs/system-prompt.md` (per `system_prompt_mode`),
  `inputs/instructions.md`, and, only when `include_skills=True`, installed
  `SKILL.md` files from `skills_dir` into the target file inside
  `<!-- BEGIN/END SCION MANAGED -->` markers, preserving user content outside
  the block. `include_skills` defaults to `False`; keep it that way for
  harnesses that declare `skills_dir`, because those skills are installed as
  native files by the host-side provisioner.
- **MCP** — `apply_mcp_servers_simple(bundle_path, mcp_mapping, workspace)`
  for JSON-native tools (driven by the `mcp:` block);
  `apply_mcp_translated(ctx, translate_fn, write_fn)` for custom formats
  (warn-and-skip per server, demotes project scope to global).
- **File helpers** — `atomic_write_json`, `atomic_write_text` (tmp +
  `os.replace`), `expand_path`, `load_json`,
  `read_json_skipping_comment_lines` and `drop_json_comment_lines` (the
  host's `//` comment-line rule); TOML emit/reconcile helpers:
  `toml_escape`, `toml_inline_table`, `toml_string_array` (tomllib is
  read-only, so TOML editing is manual, line-oriented text surgery).
  `strip_toml_sections(content, header_predicate)` removes whole
  `[table]`/`[[table]]` sections whose (comment-stripped,
  whitespace-normalized) header matches the predicate; it tracks
  bracket-nesting depth so a nested-array element line isn't mistaken for a
  header, and it tracks multi-line (`"""`/`'''`) strings across lines —
  including escaped closing-delimiter sequences inside a multi-line *basic*
  string — so a header-shaped line, or an unbalanced bracket in ordinary
  prose, inside one of those is correctly treated as string content rather
  than TOML structure. It is still not a full TOML tokenizer, so every TOML
  writer must still validate before persisting: parse the original and the
  edited content with `tomllib` and require everything you don't own to be
  unchanged. Use `toml_edit_preserves(original, content, managed_keys)` for
  the check alone, or `write_toml_if_preserves(ctx, path, original,
  content, managed_keys, what=...)` to check-and-write-or-warn-and-leave-
  untouched in one call. `managed_keys` accepts two kinds of entries:
  a bare top-level key (`str`), exempting the whole top-level table or
  value (e.g. `{"mcp_servers"}` for an MCP writer that fully replaces that
  table each time); or a key-path (`tuple[str, ...]`, e.g.
  `("model", "vertex-grok")`), exempting only that one nested subtree while
  still requiring every sibling under the same parent to stay unchanged —
  use a key-path whenever your write owns only one sub-table of a larger,
  potentially-shared top-level table, so it can't be fooled into accepting
  damage to an unrelated sibling (e.g. another tool's `[model.custom]`).
  `what` is a short label (e.g. `"vertex-ai auth/model config"`) included
  in the warning on a rejected write, alongside the managed keys, so the
  log names which step failed and what it owned. `strip_toml_top_level_key
  (content, key)` and `insert_toml_top_level_line(content, line)` do the
  equivalent surgery for bare top-level `key = value` lines rather than
  whole sections (codex uses these for `model`/`model_reasoning_effort`);
  both also skip lines inside a multi-line string (including a
  backslash-escaped closing-delimiter sequence inside a `"""` (basic)
  string, on any line including the one that opens it — `'''` (literal)
  strings have no escapes in TOML at all, so no such handling applies
  there), and correctly consume the 1-2 extra content quote characters
  TOML allows immediately before a closing delimiter (`""""`/`'''''`, e.g.
  `"""say "hi""""` is the content `say "hi"`) instead of stopping after the
  first 3-quote run. There are no known residual gaps in this scanner as of
  ptone/scion#2427; the `tomllib` round-trip check above remains the
  backstop regardless, since this is still a line-oriented scanner rather
  than a full TOML tokenizer. A seeded, bounded fuzz test
  (`TestTomlScannerFuzz` in `harnesses/scion_harness_test.py`) checks
  `strip_toml_sections`'s output against a fresh `tomllib` parse across a
  generated corpus of tricky multi-line-string/bracket/quote fragments on
  every test run, to catch the next scanner edge automatically rather than
  by manual review. See `harnesses/scion_harness_test.py`'s
  `TestStripTomlSections` / `TestTomlEnteringArrayDepths` /
  `TestTomlEditPreserves` / `TestWriteTomlIfPreserves` /
  `TestTomlScannerFuzz` for worked examples, including the fragility repro
  cases (trailing comments on headers, nested arrays, multi-line strings
  with header-shaped lines, unbalanced brackets, escaped delimiters, or
  extra closing quotes, header whitespace variants like `[ models ]`) this
  API was hardened against (ptone/scion#2426, ptone/scion#2427).
- **`capture_auth_main()`** — the whole capture-auth flow; your
  `capture_auth.py` is a two-line shim around it. Exit codes: 0 captured,
  1 error, 2 no credentials found, 3 conflict (secret exists; `--force`).
- **`ProvisionError`** — raise for any fatal provisioning condition.

## Hooks and dialect.yaml

Scion observes the agent through hook events: your harness invokes
`sciontool hook --dialect=<name>` with a JSON event payload on stdin. The
event is normalized and drives status, logging, limits enforcement, Hub
updates, and telemetry.

Three wiring patterns, by how configurable your tool is:

1. **Static config in `home/`** — claude and gemini-cli ship hook wiring in
   their seeded settings files, piping every lifecycle event to
   `sciontool hook --dialect=...` ([claude/home/.claude/settings.json](claude/home/.claude/settings.json)).
2. **Wrapper script in `home/`** — codex routes its registered hooks through
   [`scion_notify.sh`](codex/home/.codex/scion_notify.sh), which filters the
   event name and forwards known lifecycle payloads to
   `sciontool hook --dialect=codex`.
3. **Generated at provision time** — when hook config must contain runtime
   values or merge with user settings, write it from provision.py (antigravity
   generates `~/.gemini/config/hooks.json` wiring events directly into
   `sciontool hook --dialect=antigravity`).

`sciontool` has built-in dialects for `claude`, `gemini`, and `codex`. For any
other harness, ship a **`dialect.yaml`** in the bundle — it is staged to
`$HOME/.scion/harness/dialect.yaml`, and `sciontool hook` loads it when its
`dialect:` name matches the `--dialect` flag (a bundled dialect also overrides
a built-in of the same name):

```yaml
dialect: mytool
event_name_fields: [hook_event_name, type, event]  # tried in order
mappings:
  BeforeTool:
    event: tool-start
    fields:               # optional dotted-path field extraction
      tool_name: toolCall.name
      tool_input: toolCall.args
  AfterAgent:
    event: agent-end
```

Map into the normalized event vocabulary: `session-start`, `session-end`,
`prompt-submit`, `tool-start`, `tool-end`, `model-start`, `model-end`,
`agent-end`, `agent-error` (a turn that ended on an error, from a dedicated
failure hook), `subagent-end`, `response-complete`, `notification`.

Optional per-mapping keys cover events that only sometimes mean what
their name says or always represent a failure:

```yaml
  Notification:
    event: notification
    skip_when:            # ignore the event when any condition holds
      - field: notificationType   # dotted path; missing or non-string reads as ""
        equals: agent_error       # or not_equals: <value>
  errorOccurred:
    event: model-end
    uncounted: true       # not counted by max_model_calls, API-call metrics or usage
    failed: true          # mark as failed even with an empty error string and no success field
```

Use `uncounted` for a model-end the tool sends for only some calls (for
example only failed ones); counting it would make `max_model_calls` count
failures. Use `failed: true` on dedicated failure events (such as
`PostToolUseFailure`) so telemetry counts them as failed even when the
payload has no `success` field and an empty `error` string.
Extractable fields include `prompt`, `tool_name`, `tool_call_id`, `tool_input`,
`tool_output`, `message`, `session_id`, `success`, `error`, `file_path`,
and the token fields `input_tokens` (→ `input`), `output_tokens`
(→ `output`), `cached_tokens` (→ `cache_read`), `cache_write_tokens` (→
`cache_write`) and `reasoning_tokens` (→ `reasoning`, informational only).
`output_tokens` must be the *total* output including reasoning (canonical
usage contract, `.design/hosted/usage-telemetry.md` §3.2); a `fields`
mapping is a pure path copy with no arithmetic, so if the tool reports
output and reasoning as exclusive values, the hook/bridge script must sum
them into the payload field your `output_tokens` mapping reads, before the
payload reaches sciontool. YAML cannot do this. (A built-in Go dialect
would sum them in Go instead.)

Your `capabilities.limits` claims must match this wiring: `max_turns` needs
`prompt-submit`, `max_model_calls` needs model start/end events.

Agent-side status signaling (`sciontool status task_completed|blocked|idle|ask_user`)
is usually driven by agent instructions/templates; a hook or bridge script may
emit `task_completed` directly only from a run-settled callback (`pi`), never
from a per-turn boundary, and never over a status set earlier in that run,
whether the agent reported it (`ask_user`, `blocked`, `idle`) or limit
enforcement set it (`limits_exceeded`).

## Dockerfile and image pipeline

Every scion harness image must be built **on a scion base image** — the base
provides the `scion` user (uid 1000, zsh), `sciontool` (the container
entrypoint is `sciontool init --`), python3, node/npm with a shared global
prefix, and the standard developer toolchain. Take the base as a build arg:

```dockerfile
# syntax=docker/dockerfile:1
ARG BASE_IMAGE
FROM ${BASE_IMAGE}

ARG MYTOOL_VERSION=latest

# Create the tool's config + skills dirs owned by the agent user.
RUN mkdir -p /home/scion/.mytool/skills && \
    chown -R scion:scion /home/scion/.mytool

# Install the CLI on the standard PATH; clean caches.
RUN npm install -g @acme/mytool@${MYTOOL_VERSION} \
    && npm cache clean --force

CMD ["mytool"]
```

Rules of thumb:

- **Never hardcode the base** — accept `BASE_IMAGE` so users can pin a
  registry/tag (`scion-base:latest` locally, or the published
  `us-central1-docker.pkg.dev/.../scion-base:<tag>`).
- **Own what the agent writes**: pre-create the tool's config dir and any
  cache/state dirs and `chown scion:scion` them. Root-owned surprises in
  `$HOME` are the most common first-run failure.
- Do root-level work (`apt-get`, sudoers entries, firewall scripts) as
  `USER root`; the entrypoint handles dropping privileges at runtime — don't
  end with a `USER` directive that breaks `sciontool init`.
- Install the CLI at a pinned or arg-controlled version; symlink into
  `/usr/local/bin` if the installer doesn't.
- Tag the result to match `config.yaml`'s `image:` field.

Local build:

```sh
docker build --build-arg BASE_IMAGE=scion-base:latest \
  -t scion-mytool:latest -f Dockerfile .
```

For published images, ship a `cloudbuild.yaml` following the codex pattern:
buildx multi-arch (`linux/amd64,linux/arm64`), `--build-arg
BASE_IMAGE=$_REGISTRY/scion-base:$_TAG`, tags for both `$_SHORT_SHA` and
`$_TAG`, `--pull --push`. See [codex/cloudbuild.yaml](codex/cloudbuild.yaml)
and `image-build/` in the scion repo for how the base images themselves are
built.

## home/ seed files

Everything under `home/` is copied into the agent home. Use it for:

- `.bashrc` sourcing scion env.
- Native client settings that are static: disable auto-update, onboarding
  nags, and telemetry prompts; set `approval_policy`/yolo mode; pre-trust
  `/workspace`; wire hooks (patterns above).
- Notify/hook shell scripts.

Anything that depends on runtime values (workspace path, model, credentials,
telemetry endpoint) belongs in `provision.py`, not in a seed file.

## Testing and iteration

- **Unit-test provision.py** with a fixtures-based `provision_test.py`
  (pattern: [codex/provision_test.py](codex/provision_test.py)) — fake a
  bundle dir with `manifest.json` + `inputs/`, run `provision()`, assert on
  the native files and `outputs/`.
- **Install locally**: `scion harness-config install ./path/to/bundle` (this
  also schema-validates `config.yaml`), then create an agent with the config
  and watch the pre-start provision log.
- **Re-run in place**: inside a container,
  `python3 ~/.scion/harness/provision.py --manifest ~/.scion/harness/manifest.json`
  re-executes provisioning against the staged inputs.
- **Test hook mapping** by piping a captured payload:
  `echo '{"hook_event_name": "BeforeTool", ...}' | sciontool hook --dialect=mytool`.

## New-harness checklist

1. `config.yaml`: identity, provisioner block, command block, model aliases,
   instructions/system-prompt fields, honest capabilities, auth types +
   autodetect, `no_auth` drop-to-shell.
2. Vendor `scion_harness.py`; write `provision.py` (auth → native files,
   instructions projection, MCP, telemetry, outputs); add the two-line
   `capture_auth.py`.
3. `dialect.yaml` + hook wiring (static, notify script, or generated) if the
   tool exposes lifecycle events; align `capabilities.limits`.
4. `home/` seeds: `.bashrc`, native settings with auto-update/onboarding
   disabled and full-permission mode.
5. `Dockerfile` on `${BASE_IMAGE}`, config dirs chowned to `scion`;
   `cloudbuild.yaml` if publishing.
6. `provision_test.py`, `README.md` (install command, auth-mode table, build
   instructions).
7. Install, create an agent per auth mode you claim to support, and verify:
   command line, resume, instructions file content, MCP registration, hook
   events, `no_auth` → login → `capture_auth.py` round trip.

## Known Gaps & Future Work

Current limitations of the harness-config system — listed here so the
guidance above stays aspirational-free. Don't design around these as if
permanent; check whether they've been fixed.

- **Project-scoped MCP** is not implemented for most harnesses;
  `apply_mcp_translated` demotes project-scoped servers to global with a log
  line. Claude's simple mapping is the only project-scope path exercised.
- **Version numbering is not unified**: `provisioner.interface_version` in
  config.yaml (1), the manifest `schema_version` (1), and
  `scion_harness.INTERFACE_VERSION` (3) are three separate counters. Guard on
  the library's `INTERFACE_VERSION`; the other two are effectively constant
  today.
- **`outputs/status.json`** is declared in the manifest outputs but nothing
  writes or reads it yet.
- **Root-level seed-file mapping is hardcoded**: bundle files outside `home/`
  that aren't recognized support files are placed via a per-filename switch
  (`config.toml` → `.codex/`, etc.). The `home/` prefix path is the
  supported, generic mechanism.
- **`required_files.field` couples to compiled-in Go struct fields**
  (`AuthConfig`), so fully novel file credentials for out-of-tree harnesses
  may not be gathered host-side without a scion change; env-based secrets and
  the capture-auth flow are the portable path (antigravity's `AGY_TOKEN`
  works this way).
- **capture-auth source derivation** assumes the credential lives at
  `~` + `target_suffix` inside the container; credentials at other locations
  need a custom `capture_auth.py`.
- **MappingDialect has no per-field source fallbacks** — one dotted path per
  field (codex's hyphenated `last-assistant-message` legacy key can't be
  expressed alongside the new one).
- **`sciontool hook --dialect` help text** only advertises the built-in
  dialects; bundled `dialect.yaml` dialects work but are undocumented there.
- **Vendored-lib drift for external bundles** is manual: nothing warns when
  your vendored `scion_harness.py` falls behind the canonical copy (in-repo
  bundles are covered by `go run ./harnesses/gen` + a sync test). The host
  logs the staged `LIB_VERSION` at provision time — check it when debugging.
- **`HasSystemPrompt`** checks for the native system-prompt file on disk, but
  the file is only written at pre-start, so host-side checks before first
  start can misreport.
- **Model alias keys** (`small`/`medium`/`large`/`extra-large`) are
  convention, not schema-enforced; missing aliases fail at resolution time,
  not install time.
