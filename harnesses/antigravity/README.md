# Antigravity Harness Bundle

Scion harness configuration for
[Antigravity CLI](https://antigravity.google/product/antigravity-cli), a
Gemini-based coding agent CLI. It authenticates with an OAuth token file, a
Gemini API key or Vertex AI (see [Auth Modes](#auth-modes)).

## Install

From a repository checkout:

```sh
scion harness-config install harnesses/antigravity
```

Or directly from GitHub:

```sh
scion harness-config install github.com/GoogleCloudPlatform/scion/tree/main/harnesses/antigravity
```

## Auth Modes

| Mode | Env / Secret | Notes |
|------|-------------|-------|
| `oauth-token` (default) | `AGY_TOKEN` file secret | OAuth token JSON with a `refresh_token`, staged at `~/.gemini/antigravity-cli/antigravity-oauth-token` |
| `api-key` | `GEMINI_API_KEY` or `GOOGLE_API_KEY` | The provisioner sets `modelProvider` to `gemini` in `settings.json` |
| `vertex-ai` | `GOOGLE_CLOUD_PROJECT` + `GOOGLE_CLOUD_LOCATION` (or `GOOGLE_CLOUD_REGION`) + ADC | ADC from the `gcloud-adc` file secret, `GOOGLE_APPLICATION_CREDENTIALS`, or the agent's assigned GCP service account; requires AGY CLI >= 1.1.10 |

When no type is chosen, the provisioner tries `vertex-ai`, then
`oauth-token`, then `api-key`. A bind-mounted
`antigravity-oauth-token` file also selects `oauth-token`.

For `oauth-token`, the `AGY_TOKEN` JSON must contain a `refresh_token`
field, at the top level or under `token`. At launch the generated wrapper
starts D-Bus and gnome-keyring and stores the token in the keyring before
running `agy`. `vertex-ai` skips the keyring.

If you have no token, start the agent without credentials, run `agy` to
log in, then run `python3 /home/scion/.scion/harness/capture_auth.py` to
capture `AGY_TOKEN`.

## Bundle Layout

```
antigravity/
  config.yaml       # Harness configuration (provisioner, capabilities, auth)
  provision.py       # Container-side provisioner (pre-start hook)
  capture_auth.py    # Captures AGY_TOKEN after an interactive login
  dialect.yaml       # Hook dialect mapping (antigravity events -> scion events)
  Dockerfile         # Image build (FROM scion-base)
  cloudbuild.yaml    # Cloud Build configuration
  skills/.gitkeep    # Skills directory placeholder
  home/.gitkeep      # Home files generated at provision time
```

## Image Build Chain

```
core-base -> scion-base -> scion-antigravity
```

The keyring packages (`gnome-keyring`, `libsecret`, `dbus-x11`) are
provided by `core-base`. The antigravity `Dockerfile` installs the Antigravity
CLI binary (`/usr/local/bin/agy`) on top of `scion-base` via the upstream
installer script (`https://antigravity.google/cli/install.sh --dir /usr/local/bin`),
and the `scion` omni image chains directly from this `Dockerfile` so both
standalone and omni images share the same install step.

- **Version recording & reproducibility:** Following the image-build reproducibility
  model in [`image-build/README.md`](../../image-build/README.md) ("Same recipe, not
  same bits"), the `Dockerfile` tracks the latest upstream `agy` release at build
  time rather than maintaining a manual `AGY_VERSION` pin. Both `install.sh` and the
  post-install `/usr/local/bin/agy --version` check print the exact installed version
  into the Docker / Cloud Build log, and published images are pinned by registry
  digest (`build-manifest.json`).
- **Installer failure behavior:** `curl -fsSL -o /tmp/agy-install.sh` writes the
  installer to disk before invoking `bash` (avoiding silent exit-0 when `curl` fails
  in Docker's non-`pipefail` `/bin/sh`), `install.sh` runs with `set -euo pipefail`
  and verifies the downloaded archive's SHA-512 checksum against the upstream HTTPS
  manifest (`linux_amd64` / `linux_arm64`), and `/usr/local/bin/agy --version` fails
  the build if the binary is missing or cannot execute.

```sh
# Local Docker build
docker build --build-arg BASE_IMAGE=scion-base:latest -t scion-antigravity:latest -f Dockerfile .

# Cloud Build
gcloud builds submit --config cloudbuild.yaml .
```

## Usage telemetry

`config.yaml`'s `capabilities.telemetry.native_emitter` is `no`: antigravity
has no native OTel integration (`enableTelemetry` in its own settings is
product telemetry, unrelated to OTLP, and stays disabled). `provision.py`
sets `SCION_USAGE_SOURCE=hooks` unconditionally, so `gen_ai.api.calls` comes
from the `PreInvocation`/`PostInvocation` hooks that `dialect.yaml` already
maps to `model-start`/`model-end`.

**Granularity.** `PostInvocation` fires once per main-loop model request, not
once per agent turn. A single turn that makes a tool call and then a
follow-up call produces two full `PreInvocation`/`PostInvocation` pairs
(`invocationNum` 0 and 1) before its one `Stop`; `invocationNum` resets to 0
on the next turn. Confirmed by driving the real `agy` 1.2.12 binary against
a local, credential-free mock model backend — see
`pkg/sciontool/hooks/dialects/testdata/antigravity/README.md` in the scion
checkout for the captured fixture and how it was taken.

**Known undercount.** `agy`'s own auxiliary calls — for example conversation
title generation — run against the model without firing any Invocation hook
at all, so they never show up as a call. Failed or retried main-loop
attempts were not captured either, so their behavior (whether `PostInvocation`
fires at all, and with what `status`) is uncharacterized; today `dialect.yaml`
maps no `error` field on `PostInvocation`, so every recorded call reads
`status=success`.

**Usage (calls-only).** `PreInvocation` and `PostInvocation` are identical
in shape — neither carries any usage or token field, regardless of whether
the underlying model response had one. This matches `agy`'s own embedded
hooks documentation, which states the `PostInvocation` input is "Same as
`PreInvocation` input." So `dialect.yaml` maps no token fields for either
event, and antigravity publishes calls only; a tokens follow-up would need
`agy` to add usage data to this hook payload, or a different capture
mechanism.

**Model selection & label.** `config.yaml` sets `model: medium` (resolved
through `model_aliases` to base model IDs: `small`/`medium` →
`gemini-4-hydrogen`, `large`/`extra-large` → `gemini-4-neon`), paired with
`model-alias-thinking-levels.yaml` (`small: 25`, `medium: 50`, `large: 50`,
`extra-large: 75`), so both `SCION_MODEL` and the `--model` argv flag carry
the concrete base model and `SCION_THINKING_LEVEL` carries the alias's level
unless an explicit `--thinking-level` overrides it. `agy-wrapper.sh` passes
`--model` as a fallback if caller argv omits it, strips any trailing
effort suffix (`-low`, `-medium`, `-high`, `-xhigh`, `-max`) when `--effort`
is also passed (e.g. for an explicit suffixed concrete model ID), and sends
`--effort xhigh` only for model families that accept it (`gemini-4-neon`,
`gemini-4-hydrogen`), falling back to `high` on other or unknown models.
`provision.py` does not write `"model"` into `settings.json` because `agy`
matches `settings.json`'s `"model"` field against display labels only while
`--model` accepts model IDs. The `model` label on `gen_ai.api.calls` comes
from the hook payload's per-invocation `modelName` (`dialect.yaml` maps it on
`PreInvocation`/`PostInvocation`), following design §3.2's precedence: the
payload's own value, then the agent's configured `SCION_MODEL`, then
`unknown`, truncated to 128 bytes. Note that `modelName` is `agy`'s display alias
for the configured model, not necessarily the concrete API model: this
project's own capture sent `gemini-3.1-pro-low` to `agy` and saw it call the
API as `gemini-3.1-pro-preview`. The alias is still the closest per-call
value the hook offers.

**Tool name.** `PostToolUse` repeats the `toolCall` object (`{name, args}`)
from `PreToolUse` in `agy` 1.2.12, so `dialect.yaml` maps `tool_name` from
`.toolCall.name` on both, and `agent.tool.calls` is labelled with the real
tool name.

## Known Limitations

- **Large `read_file` outputs can stall a turn:** Reading a very large file or step output in a single `read_file` call can stall the active turn while the agent remains `running`. Read large files in parts using line-range parameters (`StartLine`/`EndLine`) or shell slicing (`head`, `tail`, `sed -n`) rather than loading the entire file in one call.
- **Degenerate repeated-token output:** `agy` sessions can occasionally degrade into repeated sentinel tokens (such as `<end_of_image>`), where sending `"continue"` does not recover the session. `sciontool init` detects sustained repetition in the harness pane, sets activity `degenerate_output`, and emits the `DEGENERATE_OUTPUT` notification so the creator or lead can stop or reincarnate the agent.

## Implementation notes

`harnesses/antigravity/__init__.py` exists so this directory is a real
Python package: Python's standard library ships its own `antigravity`
module (the xkcd-353 easter egg, `Lib/antigravity.py`), which otherwise
shadows this directory and breaks
`python3 -m unittest antigravity.provision_test`.
