---
title: Harness Authentication
description: Configuring LLM credentials for Scion agents to access model providers.
---

Scion automatically handles discovering and injecting LLM credentials into agent containers so that the underlying harnesses (Claude, Gemini, etc.) can authenticate with their respective model providers (Anthropic, Google, OpenAI).

> **Note**: This documentation covers how harnesses gain access to LLM models, as well as how agents authenticate to Git repositories.

## Workstation vs. Hosted Brokers

Every agent is started by a Runtime Broker on behalf of a Hub. What the agent can pick up from your machine depends on where that broker runs:

- **Workstation** (the broker inside `scion server start`, on your machine, with the Hub on loopback and dev auth): API keys exported in the shell you run `scion` from are sent with the start request. The harness login files in your home directory are given to the agent too; see [Host credential files on a workstation](#host-credential-files-on-a-workstation). Your gcloud ADC file is given to agents only when you opt in with `auto_inject_gcloud_adc: true` (the onboarding wizard offers it). A hosted server never gives agents the host's ADC file, whatever the setting says. Hub secrets take precedence over all of these.
- **Hosted brokers**: the agent's environment is strictly isolated from the broker's host machine. You must provide credentials explicitly via Hub Secrets or profile settings, which are then securely injected into the agent container at launch.

## Host credential files on a workstation

On a workstation server, an agent gets the harness login files from your home directory, for
example `~/.claude/.credentials.json` after you sign in to Claude Code on this machine, or
`~/.gemini/oauth_creds.json` after a Gemini CLI login. You do not need to upload them as
secrets. This is controlled by the global setting `use_host_credentials`:

```yaml
# ~/.scion/settings.yaml
use_host_credentials: false   # default: true on a workstation
```

or `scion config set --global use_host_credentials false`.

- **When it applies.** Only when the broker runs inside a workstation server (not hosted mode)
  with dev auth, the start request comes over that server's own connection, and the Hub endpoint is
  loopback. Hosted brokers never read host credential files, whatever the setting says.
- **Which files.** Only the credential files declared by the harness configs that ship with
  Scion (the paths in the table under [`auth-file`](#harness-specific-credential-file-auth-file)).
  A template-bundled, project or user-installed harness config cannot add paths. A file must be a
  regular file inside your home directory, after following symlinks, and at most 1 MiB. Copilot's
  `~/.copilot/config.json` is used only when it holds sign-in data; a config file with only
  preferences is skipped.
- **Precedence.** A Hub secret with the same name or the same target path wins over the host file.
- **When it is read.** On every start, restart and resume. Turning the setting off takes effect on
  the next start; the server does not need a restart. If the settings file cannot be read, no host
  files are given to agents.
- **What it does not cover.** Environment variables (API keys come from your shell through the
  start request) and gcloud ADC (opt in with `auto_inject_gcloud_adc: true`).

The broker logs the names of the files it gave to an agent, never their contents.

---

## The Container-Script Provisioning Model

All harnesses are provisioned by a **container-script** (`provision.py`) that runs inside the
agent container, backed by the shared `scion_harness` Python library. Credential resolution is a
two-part collaboration:

1. **Host-side gather (Go)**: Before the container starts, Scion collects candidate credentials from environment variables and well-known file paths. On a hosted broker this includes only the secrets and variables explicitly injected into the agent; direct Hub-secret access from inside the agent is blocked.
2. **In-container select (`provision.py`)**: The harness's provisioner evaluates the staged candidates against the harness's declared auth methods (the `auth:` block in its `config.yaml`), selects one, and writes the harness-native configuration (e.g. `~/.claude.json`, `~/.gemini/settings.json`, `~/.hermes/.env`).

The selection logic lives in each bundle's `provision.py` via `scion_harness.AuthSpec` /
`ctx.select_auth(...)`. The order of methods in that spec — not the `config.yaml` `autodetect`
map — determines which credential wins when several are present. For how Scion chooses the auth
method before provisioning (explicit precedence, auto-detection order, and GCP identity), see
[How a Harness Auth Method Is Chosen](#how-a-harness-auth-method-is-chosen).

### Source precedence

For each credential key, the resolution order is:

1. **Staged candidate / secret file** — credentials the Hub or CLI explicitly staged for the agent.
2. **Environment variable** — a matching variable in the agent's process environment.
3. **Well-known file** — a native credential file at its conventional path (e.g. `~/.config/gcloud/application_default_credentials.json`).

Staged candidates are matched across *all* keys before the process-environment fallback fires, so
a user-provided secret is never shadowed by a stale container environment variable.

**Vertex AI / GCP metadata** is not a "source" gathered this way — it is an auth *type*
(`vertex-ai`) selected when a GCP service account is assigned to the agent. At runtime, tokens are
served by Scion's in-container GCP metadata server.

:::note[Harness-specific ordering]
Each harness declares its own precedence among *methods*. For example, Hermes selects the first
present of `ANTHROPIC_API_KEY` > `OPENAI_API_KEY` > `GOOGLE_API_KEY`; Copilot uses
`COPILOT_GITHUB_TOKEN` > `GH_TOKEN` > `GITHUB_TOKEN`; Claude uses `ANTHROPIC_API_KEY` >
`AWS_BEARER_TOKEN_BEDROCK` > `CLAUDE_CODE_OAUTH_TOKEN` > auth-file > `vertex-ai`. See the per-harness sections in
[Supported Agent Harnesses](/scion/supported-harnesses/).
:::

---

## The Three-Stage Auth Workflow

Beyond a plain API key, most harnesses authenticate through an interactive login. Scion supports
this with a **no-auth start → authenticate → capture** workflow that lets you bring an agent up
with no credentials, log in interactively, and then persist the resulting credentials so future
agents start pre-authenticated.

1. **No-auth start** — When no usable credentials are found, provisioning does **not** fail. The
   agent still starts and drops to an interactive shell, with a graceful warning explaining that it
   is running in no-auth mode. See [No-Auth Fallback](#no-auth-fallback).
2. **Authenticate** — Inside the agent (via `scion attach` or the terminal page), you run the
   harness's native login command (e.g. `claude setup-token`, `codex login --device-auth`,
   `copilot login`, `agy`). Each bundle's no-auth message tells you exactly which command to run.
3. **Capture** — You run the bundle's `capture_auth.py`, which locates the credential files the
   harness just wrote and stores them in the Hub secret store (`--scope user` by default, or
   `--scope project`). A user-scoped capture is held as a **pending secret** (`captured (pending approval in Scion)`)
   until you approve it in **Profile > Secrets** or with `scion hub secret pending approve <ID>`
   (a project-scoped capture is stored directly). Once approved (or stored at project scope), on the
   next start the host stages those secrets back into the agent and provisioning selects them
   automatically. See [Capturing Credentials](#capturing-credentials-from-a-running-agent).

If you already have a plain API key (or a credential file) you can skip stages 1–3 entirely by
providing it up front — see [Credential Sources & Setup](#credential-sources--setup).

The per-harness login and capture details:

| Harness | No-auth login command | Captured secret(s) |
| :--- | :--- | :--- |
| **Claude** | `claude setup-token` | `CLAUDE_AUTH` (file `~/.claude/.credentials.json`); `CLAUDE_CODE_OAUTH_TOKEN` (extracted from the terminal scrollback after `setup-token`) |
| **Gemini** | native Gemini auth (e.g. OAuth login) | `GEMINI_OAUTH_CREDS` (file `~/.gemini/oauth_creds.json`) |
| **Codex** | `codex login --device-auth` | `CODEX_AUTH` (file `~/.codex/auth.json`) |
| **OpenCode** | `opencode auth login --standalone` | `OPENCODE_AUTH` (exported via `opencode auth export --standalone`, staged at `~/.local/share/opencode/auth.json` and imported via `opencode auth import --standalone`) |
| **Copilot** | `copilot login` | `COPILOT_CONFIG` (file `~/.copilot/config.json`) |
| **Hermes** | `hermes setup` | *(none — Hermes is API-key only; provide the key up front)* |
| **Pi** | `pi`, then `/login` | `PI_AUTH` (file `~/.pi/agent/auth.json`) |
| **Antigravity** | `agy` | `AGY_TOKEN` (file `~/.gemini/antigravity-cli/antigravity-oauth-token`, with a gnome-keyring fallback) |

---

## How a Harness Auth Method Is Chosen

Scion resolves an agent's harness auth method in two phases: **explicit settings first**, then **auto-detection** only when no explicit setting is present.

### 1. Explicit-setting precedence

An explicit auth method always wins over auto-detection. From highest to lowest precedence:

1. **Agent `harnessAuth`** — set on the create/start request (`--harness-auth`, top-level `harnessAuth`, or `config.auth_selectedType`, persisted as `auth_selectedType` in `scion-agent.json`).
   - When left unset at agent creation on a Hub, the Hub fills `harnessAuth` from the **project default** annotation `scion.io/default-harness-auth` (configured in **Project Settings > Configuration > Auth & Security**), and if that is also unset, from the **Hub operational default** `agent_defaults.default_harness_auth`. Because these populate `harnessAuth` at create time, they outrank template, profile, and settings values below.
2. **Template `auth_selectedType`** — declared in the template's `scion-agent.yaml` / `scion-agent.json`.
3. **Profile override `auth_selected_type`** — `profiles.<name>.harness_overrides.<harness>.auth_selected_type` (or `agent_defaults.harness_overrides.<harness>.auth_selected_type` on a flat instance).
4. **Settings `auth_selected_type`** — `harness_configs.<name>.auth_selected_type` in `settings.yaml`.

Bundled harness-config `config.yaml` files leave `auth_selected_type` unset, so items 1–4 apply as listed above. If a custom harness-config bundle's `config.yaml` sets `auth_selected_type`, provisioning merges it ahead of `settings.yaml` `harness_configs` and profile `harness_overrides` (while Runtime Broker preflight lets profile `harness_overrides` override it).

### 2. Auto-detection order (when no explicit method is set)

Only when none of the explicit settings above is set does Scion run auto-detection (used by both the Runtime Broker preflight and agent start), in this order:

1. **File credentials** — file secrets matching the harness's `auth.autodetect.files` map (e.g. `CLAUDE_AUTH`, `GEMINI_OAUTH_CREDS`, `gcloud-adc`).
2. **Environment credentials** — environment variables and environment secrets matching the harness's `auth.autodetect.env` map (e.g. `GEMINI_API_KEY`, `ANTHROPIC_API_KEY`, `AWS_BEARER_TOKEN_BEDROCK`).
3. **GCP identity** — selects `vertex-ai` only when the agent's effective GCP identity mode is `assign` or `passthrough` and the harness declares a `vertex-ai` auth type.

Two exceptions between the file and environment steps match the harness `provision.py` order: for harnesses whose `default_type` is `api-key` (`claude`, `gemini-cli`, `grok-build`, `hermes`), an API key in the environment wins over a `gcloud-adc` file credential; and for `claude`, `AWS_BEARER_TOKEN_BEDROCK` in the environment wins over both `~/.claude/.credentials.json` (`auth-file`) and `gcloud-adc` (`vertex-ai`). Every other file credential still wins over environment credentials.

**Why a user API key beats an assigned GCP service account:** When the Hub merges environment variables and secrets into an agent's environment, **user scope** has the highest priority among the shared scopes (`runtime_broker` < `hub` < `project` < `user`, with agent-scoped secrets above user; see [Secrets — Resolution Hierarchy](/scion/hosted/user/secrets/#resolution-hierarchy)). Any API key stored in a user's profile (for example `GEMINI_API_KEY` or `ANTHROPIC_API_KEY`) is therefore present in the environment step and is detected **before** the GCP identity step runs.

### 3. GCP identity `assign` / `passthrough` is not an auth method choice

Setting an agent's GCP identity mode to `assign` or `passthrough` provides Google Cloud credentials (via the metadata server or Workload Identity) and removes the need for a `gcloud-adc` file secret when `vertex-ai` is used, but it does **not** set `harnessAuth` or `auth_selectedType`. It only feeds the final auto-detection step when no file or environment credential was detected.

:::tip[Force Vertex AI with an assigned service account for a project]
To make a project use Vertex AI with an assigned GCP service account regardless of API keys in users' profiles, set the project's default harness auth to **`vertex-ai`** (in **Project Settings > Configuration > Auth & Security**, or via the `scion.io/default-harness-auth` project annotation). Because that fills `harnessAuth` on new agents at create time, explicit `vertex-ai` auth wins and auto-detection does not run. Users can still override it for a single agent with `--harness-auth`.
:::

### 4. Affected harnesses

This interaction applies to every harness that declares both environment-detected credentials and a `vertex-ai` auth type: **`gemini-cli`**, **`antigravity`**, **`claude`**, **`hermes`**, **`opencode`**, and **`grok-build`**.

---

## Authentication Approaches

Scion supports two approaches to harness authentication: the **Automatic (Implicit) Approach** and the **Explicit Path**.

### The Automatic (Implicit) Approach

By default, when an agent starts, the provisioner discovers and applies credentials automatically:
it gathers the staged candidates and environment, selects the best method according to the
harness's declared priority order (usually preferring a direct API key over a credential file),
validates the result, and writes the harness's native settings. The decision is made right before
the agent starts (late-binding), so the final strategy reflects whatever credentials are actually
available at launch.

If no usable credentials are found, provisioning **falls back to no-auth** rather than failing
(see [No-Auth Fallback](#no-auth-fallback) below).

### The Explicit Path

You can override the automatic detection by explicitly forcing a specific authentication method in your agent's profile or template configuration (using the `auth_selectedType` field). You can also override this on the fly when starting an agent by using the `--harness-auth` flag (e.g., `scion start my-agent --harness-auth vertex-ai`).

When you configure the explicit path, the automatic fallback is disabled. The credentials required for your chosen method **must** be present (either gathered from the local environment or provided via Hub secrets), otherwise the agent will immediately fail to start.

The available explicit authentication types are:

- **Provider API Key** (`api-key`): Direct API key authentication.
- **OAuth Token** (`oauth-token`): A raw OAuth token injected via an environment variable (e.g. Claude's `CLAUDE_CODE_OAUTH_TOKEN`).
- **Vertex Model Garden** (`vertex-ai`): Google Cloud Vertex AI using Application Default Credentials (ADC).
- **AWS Bedrock** (`bedrock`): Amazon Bedrock API token authentication (`AWS_BEARER_TOKEN_BEDROCK` and `AWS_REGION`).
- **Harness specific credential file** (`auth-file`): A credential file native to the harness, such as an OAuth credentials file.

Not every harness supports every type — see the
[auth capability matrix](/scion/supported-harnesses/#feature-capability-matrix).

:::note
Scion translates these universal explicit auth types to harness-native values internally. You should always use the universal values (`api-key`, `oauth-token`, `vertex-ai`, `bedrock`, `auth-file`) in your Scion configuration.
:::

---

## Credential Sources & Setup

The following sections detail the environment variables and files that Scion consults for each authentication method, and how to configure them locally or via the Scion Hub.

### Provider API Key (`api-key`)

This is the simplest method, relying on standard environment variables to provide a direct API key.

**Required Sources:**
- **Claude**: `ANTHROPIC_API_KEY`
- **Gemini**: `GEMINI_API_KEY` or `GOOGLE_API_KEY`
- **Antigravity**: `GEMINI_API_KEY` or `GOOGLE_API_KEY` (lowest-priority fallback method)
- **OpenCode**: `ANTHROPIC_API_KEY` or `OPENAI_API_KEY` (Anthropic preferred)
- **Codex**: `CODEX_API_KEY` or `OPENAI_API_KEY` (Codex-specific key preferred)
- **Hermes**: `ANTHROPIC_API_KEY`, `OPENAI_API_KEY`, or `GOOGLE_API_KEY` (in that order)
- **Copilot**: a GitHub token via `COPILOT_GITHUB_TOKEN`, `GH_TOKEN`, or `GITHUB_TOKEN`

**Local Setup:**
```bash
export ANTHROPIC_API_KEY="sk-ant-api01-..."
scion start --harness claude my-agent
```

**Hub Setup:**
You can establish these secrets via the Scion Hub Web Interface by navigating to the **Secrets** section, or you can use the CLI:
```bash
scion hub secret set ANTHROPIC_API_KEY "sk-ant-api01-..."
scion hub secret set GEMINI_API_KEY "AIza..."
```

### OAuth Token (`oauth-token`)

Some harnesses accept a raw OAuth token through an environment variable instead of a full
credential file. This is distinct from the `auth-file` method (a file on disk) and from
Antigravity's file-based OAuth token.

**Required Sources:**
- **Claude**: `CLAUDE_CODE_OAUTH_TOKEN` (generate on your host with `claude setup-token`).

**Hub Setup:**
```bash
scion hub secret set CLAUDE_CODE_OAUTH_TOKEN "sk-ant-oat01-..."
```

This is also the token that Claude's `capture_auth.py` stores automatically after an in-agent
`claude setup-token` login (see [Capturing Credentials](#capturing-credentials-from-a-running-agent)).

### Vertex Model Garden (`vertex-ai`)

Uses Google Cloud's Vertex AI endpoints with Application Default Credentials (ADC). On a Hub, Scion supports two primary ways to authenticate: via an assigned GCP Identity (Service Account) or an injected ADC file secret. Supported by `gemini-cli`, `antigravity`, `claude`, `hermes`, `opencode`, and `grok-build` (`codex`, `copilot`, `muse-code`, and `pi` do not support Vertex AI).

:::note
Assigning a GCP service account (`assign` or `passthrough`) does not select `vertex-ai` when a user-scope API key is present. To make a project always use Vertex AI with its assigned service account, set the project's default harness auth to `vertex-ai` — see [How a Harness Auth Method Is Chosen](#how-a-harness-auth-method-is-chosen).
:::

**Required Sources:**
- **Assigned GCP Identity**: If the agent is assigned a Hub-managed GCP Service Account via metadata emulation, Vertex AI will automatically use it. This is the recommended and most secure approach.
- **ADC JSON file**: On a workstation, your host file at `~/.config/gcloud/application_default_credentials.json` is used when `auto_inject_gcloud_adc: true` is set in your global settings. Otherwise, you can upload an ADC file via the `gcloud-adc` file secret or specify the `GOOGLE_APPLICATION_CREDENTIALS` environment variable pointing to a custom credential file.
- `GOOGLE_CLOUD_PROJECT`: Your Google Cloud project ID.
- `GOOGLE_CLOUD_REGION`: The region (e.g., `us-east5`). Required for Claude, optional but recommended for Gemini. `GOOGLE_CLOUD_LOCATION` and `CLOUD_ML_REGION` are accepted as alternatives. If more than one is set, Scion uses them in this order: `GOOGLE_CLOUD_LOCATION`, then `GOOGLE_CLOUD_REGION`, then `CLOUD_ML_REGION`. It prints a warning when `GOOGLE_CLOUD_LOCATION` and `GOOGLE_CLOUD_REGION` are both set to different values. Hermes checks `VERTEX_REGION` first. Hermes, Antigravity and OpenCode do not read `CLOUD_ML_REGION` directly (OpenCode also accepts `VERTEX_LOCATION`, last).

**Workstation Setup:**
```bash
# Assuming ADC is already generated via `gcloud auth application-default login`,
# and ~/.scion/settings.yaml contains: auto_inject_gcloud_adc: true
export GOOGLE_CLOUD_PROJECT="my-project"
export GOOGLE_CLOUD_REGION="us-east5"
scion start --harness claude my-agent
```

**Hub Setup:**
On a shared Hub, the recommended approach is to assign a GCP Service Account to the agent at creation time.

:::note[IAM-Gated Service Account Assignment]
Binding a GCP Service Account to an agent on a Hub requires satisfying two authorization gates:
1. **Hub Authorization**: The caller must have `ActionAssign` on the service account resource inside Scion.
2. **GCP IAM Authorization**: If the Hub is configured with `gcp_iam_check_mode: enforce`, binding requires the caller to have Google Cloud's `iam.serviceAccounts.actAs` permission on the target service account. The Hub queries Google's **Policy Troubleshooter API v3** to evaluate this.
   - If Policy Troubleshooter is unable to reach a decision (due to unknown conditions, or missing Hub reviewer permissions), the check by default fails open if the allow policy is granted, but can be configured to fail closed via gcp_iam_deny_unknown_policy.
   - Results are cached (60s TTL for allows, 10s TTL for denies) to optimize performance.
:::

:::tip[Cross-Cloud Identity: AWS Access via GCP Federation]
When an agent is assigned a GCP Service Account identity, it can also use Google's built-in workload identity federation to securely access AWS resources (such as Amazon S3, Amazon Bedrock, or DynamoDB) without managing static AWS access keys or secrets. For a complete configuration and troubleshooting guide, see the [AWS Federation Guide](/scion/hosted/user/aws-federation/).
:::

Alternatively, to use an ADC file secret:
```bash
# 1. Upload the ADC credential file (written to ~/.config/gcloud/application_default_credentials.json in container)
scion hub secret set --type file \
  --target ~/.config/gcloud/application_default_credentials.json \
  gcloud-adc @~/.config/gcloud/application_default_credentials.json

# 2. Set the environment variables
scion hub secret set GOOGLE_CLOUD_PROJECT "my-project"
scion hub secret set GOOGLE_CLOUD_REGION "us-east5"
```

:::note
**Direct Hub secret access from agents is explicitly blocked for security.** The Hub injects secrets into the agent at startup.
The `gcloud-adc` secret automatically writes the ADC file to the well-known GCP path inside the container. Scion does **not** set the `GOOGLE_APPLICATION_CREDENTIALS` environment variable by default when using `gcloud-adc`. If you need to use `GOOGLE_APPLICATION_CREDENTIALS` as an alternative for Vertex AI or to point to a non-standard path, set it up as a standard environment variable secret alongside your file secret.
:::

:::tip[Claude Vertex AI Translation]
For the Claude harness in `vertex-ai` mode, the container-side provisioner sets `CLAUDE_CODE_USE_VERTEX=1` and translates `GOOGLE_CLOUD_PROJECT` to `ANTHROPIC_VERTEX_PROJECT_ID` and the resolved region (`GOOGLE_CLOUD_LOCATION`, `GOOGLE_CLOUD_REGION`, or `CLOUD_ML_REGION`) to `CLOUD_ML_REGION` during container provisioning (including on Cloud Run, where Scion forwards the resolved `GOOGLE_CLOUD_PROJECT`, `GOOGLE_CLOUD_LOCATION`, and `GOOGLE_CLOUD_REGION` values to the container). This ensures that Claude Code's native Vertex AI client authenticates and operates against the intended project and region without manual environment adjustments.
:::

:::tip[Antigravity Vertex AI & ADC]
For the Antigravity harness, `vertex-ai` authentication is powered entirely by Google Cloud Application Default Credentials (ADC) — either via an assigned GCP Service Account or an uploaded `gcloud-adc` file — plus the Google Cloud project (`GOOGLE_CLOUD_PROJECT`) and location/region (`GOOGLE_CLOUD_LOCATION` or `GOOGLE_CLOUD_REGION`) environment variables, and no longer requires `AGY_TOKEN`. At runtime, Scion sets `AGY_ADC_AUTH=true`, maps `gcloud-adc` (if uploaded) to `GOOGLE_APPLICATION_CREDENTIALS`, and sets `GOOGLE_CLOUD_QUOTA_PROJECT` to `GOOGLE_CLOUD_PROJECT` unless `GOOGLE_CLOUD_QUOTA_PROJECT` is already configured. This mode requires AGY CLI >= 1.1.10.
:::

:::tip[Antigravity API Key Fallback]
In addition to Vertex AI and OAuth refresh tokens, the Antigravity harness supports direct API Key authentication. Evaluation priority is `vertex-ai` > `oauth-token` > `api-key`. If either `GEMINI_API_KEY` or `GOOGLE_API_KEY` is set and no higher-priority auth is resolved, the provisioner automatically configures `modelProvider: "Gemini"` inside the agent's `settings.json` and authenticates using this key.
:::

:::caution[Defensive Auth Protection]
To prevent auth state corruption across container restarts, Scion implements a strict defensive guard rejecting known harness implementation names (e.g., `container-script`) from being stored or written as authentication types into `opts.HarnessAuth` or `scion-agent.json`. This ensures that previous backfill scripts or configurations cannot accidentally pollute the agent's authentication setup and cause self-perpetuating "not logged in" errors on subsequent runs.
:::

### AWS Bedrock (`bedrock`)

Uses Amazon Bedrock API token authentication for the Claude harness, matching Claude Code's native Bedrock environment behavior.

**Required Sources:**
- `AWS_BEARER_TOKEN_BEDROCK`: Your Amazon Bedrock API key / bearer token (handled as a secret and never logged or emitted into plain runtime environment variables).
- `AWS_REGION`: The AWS region (for example `us-east-1`). `AWS_DEFAULT_REGION` is accepted as an alternative (`AWS_REGION` wins when both are set, with a warning if they differ).

**Workstation Setup:**
```bash
export AWS_BEARER_TOKEN_BEDROCK="ABSK..."
export AWS_REGION="us-east-1"
scion start --harness claude my-agent
```

**Hub Setup:**
```bash
scion hub secret set AWS_BEARER_TOKEN_BEDROCK "ABSK..."
scion hub env set AWS_REGION "us-east-1"
scion start --harness claude --harness-auth bedrock my-agent
```

:::tip[Claude Bedrock Environment Translation]
For the Claude harness in `bedrock` mode, the container-side provisioner sets `CLAUDE_CODE_USE_BEDROCK=1`, injects `AWS_BEARER_TOKEN_BEDROCK` from its staged secret file, and exports the resolved region as `AWS_REGION` (including when sourced from `AWS_DEFAULT_REGION`). Setting `AWS_BEARER_TOKEN_BEDROCK` auto-detects `bedrock` mode during preflight (`AWS_REGION` and `CLAUDE_CODE_USE_BEDROCK` alone do not trigger Bedrock auto-detection; any ambient `CLAUDE_CODE_USE_BEDROCK` in the launch environment is stripped so the container provisioner owns the flag cleanly across all auth modes).
:::

### Harness specific credential file (`auth-file`)

Some harnesses authenticate with their own credential files, such as OAuth credential files. Scion
stages the file at the harness's expected path inside the container. The file is provided either by
uploading it as a **file secret**, or (on a workstation) by having it present at its conventional
path in your home directory; see [Host credential files on a workstation](#host-credential-files-on-a-workstation).

**Well-known paths & file-secret keys:**

| Harness | Container path | File-secret key |
| :--- | :--- | :--- |
| **Gemini** | `~/.gemini/oauth_creds.json` | `GEMINI_OAUTH_CREDS` |
| **Claude** | `~/.claude/.credentials.json` | `CLAUDE_AUTH` |
| **Codex** | `~/.codex/auth.json` | `CODEX_AUTH` |
| **OpenCode** | `~/.local/share/opencode/auth.json` (imported via `opencode auth import --standalone`; export from OpenCode 2.x with `opencode auth export --standalone`) | `OPENCODE_AUTH` |
| **Copilot** | `~/.copilot/config.json` | `COPILOT_CONFIG` |
| **Antigravity** | `~/.gemini/antigravity-cli/antigravity-oauth-token` | `AGY_TOKEN` |

:::caution[Upgrading a Hub]
Harness-config resolution changed in the 2026-10-06 release. Upgrade the Hub before, or together with, its Runtime Brokers. Existing agents that use `auth-file` must re-authenticate (or be re-created) once after the upgrade. Agents that authenticate with environment secrets are not affected.
:::

**Workstation Setup:**
If you have run the harness's native authentication command (e.g. an OAuth login on your host), the workstation broker gives the resulting credential file to the agent, as long as `use_host_credentials` is not turned off.

**Hub Setup:**
Upload the credential file as a file secret via the Web Interface or CLI, targeting the harness's expected path:
```bash
scion hub secret set --type file \
  --target ~/.gemini/oauth_creds.json \
  GEMINI_OAUTH_CREDS @~/.gemini/oauth_creds.json
```

---

## No-Auth Fallback

When automatic detection finds no usable credentials, and the harness permits it, provisioning
does **not** abort — it falls back to a **no-auth** mode so the agent still starts (typically
dropping to an interactive shell). A graceful warning is written to the agent's logs explaining
that no auth candidates were found, that it is running in no-auth mode, and which login command to
run next.

This lets you launch an agent, log in to the harness interactively (e.g. `claude setup-token`,
`copilot login`, `hermes setup`, `agy`), and then capture the resulting credentials for reuse
(see below). Every bundle declares `no_auth.behavior: drop-to-shell` along with a message, and
optionally a login command to run first. Copilot runs no command: it starts a shell with sign-in
instructions. A harness-config can add environment variables for no-auth mode only, in a
`no-auth-env.yaml` file next to its `config.yaml` with one `env` map; an entry never replaces a
value already set, including one from the harness config's own `env`. Starts with credentials
never get these variables. Copilot's `config.yaml` sets `DBUS_SESSION_BUS_ADDRESS: "disabled:"`
by default for every start, so it runs with no session bus in every mode and keeps its sign-in in
`~/.copilot/config.json`; its `no-auth-env.yaml` (a missing bus path) is only a fallback if that
entry is removed. A value set for the agent, for example in
`profiles.<profile>.harness_overrides.copilot.env`, replaces the default (see
`harnesses/copilot/README.md`).

The fallback applies only to **automatic** resolution. If you selected an auth type via the
[Explicit Path](#the-explicit-path), the fallback is disabled — the required credentials must be
present or the agent fails to start with an actionable error.

**Runtime Broker check before the container starts.** A Runtime Broker checks the staged auth
candidates before it creates the container, and fails the start at once when the harness's
provisioner would certainly reject it: an explicitly selected auth type whose credentials are all
missing, or, for a harness that has no no-auth fallback, no satisfied auth type at all. The error
names the harness and the accepted auth types and, for a selected auth type, the environment
keys it looks for, never their values. An auth type that declares `required_files` is never
rejected by this check, because a credential file can reach the container by routes the Runtime
Broker cannot see (volumes, file secrets, a persistent home, pre-start hooks). All shipped harness
configs declare a no-auth fallback, so for them only an explicit auth type can fail this way.

:::note[Git Credentials and GCP Service Accounts in No-Auth Fallback]
* **Strict Secret Suppression with Git Clone Exemption**: When an agent starts in `NoAuth` fallback mode (no LLM credentials resolved), the Hub withholds all Hub-resolved environment variables and secrets — including `always`-injected environment variables, `file` secrets, and harness credentials — except `GITHUB_TOKEN` (resolved from project secrets, or from the owner's user-scoped `GITHUB_TOKEN` when the agent's delegation chain is recorded to the owner) so repository cloning in `clone-per-agent` and `worktree-per-agent` workspaces still succeeds without exposing other secrets to an unauthenticated shell.
* **GCP Service Account Check**: To prevent false no-auth fallback triggers, Scion skips explicit environment variable checks for GCP-backed auth types when a verified Google Cloud Service Account (SA) is assigned to the agent (unless the agent's resolved GCP identity mode is explicitly `block`, in which case any project default service account is ignored).
:::

## Capturing Credentials from a Running Agent

For harnesses that authenticate through an interactive login (rather than a plain API key), you
can capture the credentials an agent produced and store them as a secret, so future
agents start pre-authenticated instead of dropping to no-auth.

After logging in interactively inside the agent (via `scion attach` or the terminal page), you can run the credential capture process.

### Secret Scope Selection

Credential capture supports scoping captured credentials to either the **project** (visible to all agents in the project) or the **user** (personal secrets visible only to your own agents).

*   **In the Web UI**: Clicking the **Capture Auth** button triggers an interactive dialog allowing you to choose between **Project** scope and **User** scope before executing the capture script. If `~/.scion/harness/capture_auth.py` is absent in the container (for example when [`server.broker.allow_container_script_harnesses`](/scion/reference/server-config/#broker-settings-serverbroker) is `false` on the Runtime Broker), the terminal page shows a warning toast instead of sending the command.
*   **Via CLI/Script**: The `capture_auth.py` script defaults to `user` scope with progeny enabled. You can optionally override this with `--scope project` to make the credential available to all users in the project:
    ```bash
    # Capture credentials to the user scope (default)
    python3 ~/.scion/harness/capture_auth.py

    # Capture credentials to the project scope
    python3 ~/.scion/harness/capture_auth.py --scope project
    ```

:::caution[Project scope shares your captured credential]
- **Project scope** makes the capturing user's credential available to **all agents in the project**, including agents started by other users (intended for teams sharing a subscription).
- **User (Profile) scope** stores a personal credential available only to your own agents (and their progeny, if enabled on approval).
- In the Web UI, the **Capture Auth** dialog defaults to **Project** scope whenever `agent_secrets.user_scope_only` is not enforced. Choose **Profile secret** (`--scope user`) for personal credentials.
- Sharing a credential across users may be subject to the harness provider's terms of service.
:::

**Hub admins can restrict this to user scope only.** If the "Restrict agent-written secrets to
profile scope" setting is on (Admin > Access Settings > Agent & Broker Access, `agent_secrets.user_scope_only`), the hub
rejects any project-scope write an agent attempts — capture included — with a 403, whatever
harness, flag, or `--force` is used. In the Web UI, the Project option in the Capture Auth dialog
is disabled with an explanation and Profile is preselected while the setting is on; retrying a
rejected capture with `--scope user` (or via the CLI/Script path above) still works. This does not
affect user-originated project writes made directly through the web UI or `scion hub secret set
--project`.

### How capture works

The host generates a capture manifest (`inputs/capture-auth-config.json`) from the harness's
`auth.types.*.required_files` declarations — every credential file the harness can authenticate
with that has a well-known path. `capture_auth.py` reads that manifest, locates each file the
harness just wrote, and stores it as a secret by shelling out to
`scion secret set <key> @<file> --type <type> --target <path> --scope <project|user> --allow-progeny`.

When run directly via `capture_auth.py` without `--scope`, the generic capture flow uses **user scope** with **progeny enabled** (`--allow-progeny`), keeping credentials private to your user identity while passing them down to child agents (progeny) your agent creates. By contrast, the Web UI **Capture Auth** dialog passes `--scope` explicitly and defaults to **project** scope when `agent_secrets.user_scope_only` is not enforced (and harness-specific extra capture paths in Claude and Antigravity default to `project` unless `--scope user` is passed).

**Owner approval for user-scoped captures.** A user-scoped secret saved by an agent (`--scope user`, the default for `capture_auth.py`) is held on the Hub as a **pending secret** (`202 Accepted`, `state: "pending"`, expiring after 7 days; capped at 10 pending secrets per agent and 50 per owner) and is not delivered to any agent until you approve it:
- `capture_auth.py` prints `captured (pending approval in Scion)` and exits `0`. Because a user-scoped save does not overwrite an existing approved secret directly, re-authentication at user scope completes in one run without `--force`, and your existing approved secret stays in effect until you approve the replacement (`--force` has no effect at user scope).
- Approve, reject, or inspect the held value from **Profile > Secrets** in the Web UI (where you can also untick **Also deliver to agents your agents create** to turn progeny off at approval) or with `scion hub secret pending` (`list`, `show <ID>`, `reveal <ID>`, `approve <ID> [--no-progeny]`, `reject <ID>`). See [Approving user secrets saved by your agents](/scion/hosted/user/secrets/#approving-user-secrets-saved-by-your-agents).
- Project-scoped captures (`--scope project`) are stored immediately without a pending approval step.

- **What is captured** — the harness's credential file(s). For example, Codex captures
  `~/.codex/auth.json` as the `CODEX_AUTH` file secret; Gemini captures
  `~/.gemini/oauth_creds.json` as `GEMINI_OAUTH_CREDS`. See the table in
  [The Three-Stage Auth Workflow](#the-three-stage-auth-workflow).
- **Where it goes** — into the **secret store** (the Hub's secret store), scoped either to the originating user (held as a pending secret until you approve it) or to the project. This is why captured credentials survive container restarts: the file lives in the store, not in the ephemeral container, and the host re-stages it on every subsequent start.
- **Harness-specific extras** — some bundles override the generic flow:
  - **Claude** additionally scans the terminal scrollback for the `sk-ant-oat…` token printed by
    `claude setup-token` and stores it as the `CLAUDE_CODE_OAUTH_TOKEN` environment secret.
  - **Antigravity** falls back to extracting `AGY_TOKEN` from the container's gnome-keyring (via
    `secret-tool`) when no token file is found on disk.
- **API-key-only harnesses** — Hermes declares no credential files, so there is nothing for
  `capture_auth.py` to capture; provide its API key up front instead.

### Exit codes

The script's exit code distinguishes outcomes:

| Code | Meaning |
| :--- | :--- |
| `0` | One or more credentials captured (at user scope, held pending your approval in Scion; at project scope, stored immediately). |
| `2` | No credentials found to capture (nothing logged in yet, or the harness has no capturable files). |
| `3` | A conflict — at project scope, a secret with that key already exists (re-run with `--force` to overwrite it); at user scope, another agent already holds a pending secret with that name (`409 secret_pending_held_by_other_agent` — approve or reject that pending secret first). |
| `1` | An error occurred while capturing (for example, a pending-secret cap of 10 per agent or 50 per owner was reached, `429 secret_pending_cap`). |

```bash
# Overwrite an existing project-scoped captured secret
python3 ~/.scion/harness/capture_auth.py --scope project --force
```

:::note
There is currently no `scion auth capture` CLI wrapper; capture is performed by running
`capture_auth.py` inside the agent (or clicking the button in the Web UI), which delegates to `scion secret set`.
:::

## Persistence Across Restarts

Once captured (and, for user-scoped captures, approved by you), credentials live in the Hub secret
store rather than in the ephemeral agent container. On each subsequent start:

1. The host-side gather stages the stored secret back into the agent (as a candidate or file
   secret).
2. `provision.py` finds it and selects the corresponding auth method automatically.
3. The agent starts pre-authenticated — no interactive login required.

This means the no-auth → authenticate → capture cycle is a **one-time** cost per credential.
Restarting, stopping, or resuming the agent reuses the captured secret.

### Clearing or replacing captured credentials

Captured credentials are ordinary project secrets, so you manage them with the secret commands:

```bash
# Replace a captured credential: re-run capture with --force, or overwrite the secret directly
scion hub secret set CODEX_AUTH @~/.codex/auth.json --type file --target ~/.codex/auth.json

# Remove a captured credential entirely
scion hub secret clear CODEX_AUTH
```

After clearing a captured secret, the next agent start reverts to no-auth (or whatever other
credential is available), letting you re-run the login → capture cycle.

:::caution[`scion reset-auth` is not for clearing captured credentials]
`scion reset-auth` refreshes an agent's **Hub token**, not its captured harness credentials — see
[Repairing Auth on a Running Agent](#repairing-auth-on-a-running-agent). To clear or replace a
captured harness credential, use the secret commands above.
:::

## Repairing Auth on a Running Agent

If a long-running agent's **Hub token** expires and it cannot self-refresh (for example after a Hub
signing-key rotation), you can inject a fresh token **without restarting** the agent:

```bash
scion reset-auth <agent-name>
```

This generates a new token on the Hub, pushes it into the running container, and signals the agent
to restart its token-refresh loop. If the signal does not reach the agent, it still picks up the new
token: the agent checks its token file every few seconds and adopts a new token the Hub accepts
through the same reset. It requires Hub connectivity and only works on a **running** agent (a
stopped agent gets a fresh token on its next start). The same action is available as a
**Reset Auth** button in the web UI. See [Diagnostics](#diagnostics) to identify when this is
needed.

## Diagnostics

Two diagnostic commands help troubleshoot auth and connectivity:

- **`scion doctor`** (host-side): checks host prerequisites and, when a Hub is configured, the Hub and the platform it manages — Git, tmux, Hub reachability and authentication, where the Hub credential came from (`hub-credential`), the Hub's Platform Health summary, and the active container runtime (Docker/Podman daemon or Kubernetes cluster access). Supports `--format json`, which emits `formatVersion: 2` with `generatedAt`, a `hub` block (endpoint, version, serving instance and credential source) and `platformHealth.state` (`ok`, `skipped` or `unavailable`, with a `reason` code when not `ok`). See [`scion doctor`](/scion/reference/cli/#scion-doctor).
- **`sciontool doctor`** (in-container): checks the *agent's* health from inside the container — required environment variables, the Hub token (presence, format, expiry), Hub reachability, token validity (a read-only check that leaves the agent's token untouched), the GCP metadata server and token acquisition, and the GitHub App token. When the token check fails it prints a remediation hint pointing you at `scion reset-auth`.
  It also reports the credential held by the long-running `sciontool init` process, which the other checks cannot see, because they read the token file. Doctor shows:
  - whether init holds the same credential as the token file (compared by credential ID and a short hash, never the value);
  - init's last heartbeat, refresh and start-up check results, with times;
  - whether init's credential has expired or is refused.

  The check fails when init's credential has expired or its requests are refused (401/403). When the credential has expired or the Hub refused it, doctor says how to reload the credential.
  In the 20 seconds after a new token file is written, init may still be switching to it, so doctor only warns and asks you to run it again.
  Init publishes this state in a root-owned file. When the state file is absent and `init` (PID 1) is the `sciontool` binary running as a non-root user (such as `scion` on Kubernetes), `sciontool doctor` reports `[INFO] Init credential check not applicable: init (PID 1) runs as a non-root user and does not publish its credential state` instead of a warning; when PID 1 runs with effective UID `0` or its privilege cannot be determined, a missing state file is reported as `[WARN] Init credential state unavailable ...`.
  When the Hub refuses a GCP credential request with HTTP `403`, the in-container metadata server opens a capped exponential back-off window with jitter (base 10 seconds, max 5 minutes), tracked separately for the access token and for identity tokens: during the window, token requests receive the cached `403` refusal (`credential refused by hub; retry after ...`) without calling the Hub and one log line is written per back-off step. A successful fetch resets the back-off, as does a change to the agent's assignment (its service account or Hub credential), which is retried at once; any other error returns `502` with no back-off. Concurrent identity-token fetches are deduplicated per target audience.

## Agent Progeny & Secret Access

When an agent creates sub-agents (progeny), Scion enforces strict controls over which secrets those child agents can access.

By default, child agents operate under a **granular secret access** model. They do not automatically inherit all secrets from the project or their parent. Instead, they only have access to the credentials necessary to perform their specific tasks, maintaining a least-privilege security boundary across the agent ancestry chain. **Agent-scoped secrets** (gated by `hub.agent_secrets`) are bound to a single agent and never propagate to child agents (`allowProgeny` is rejected); see [Agent-Scoped Secrets](/scion/hosted/user/secrets/#agent-scoped-secrets).

### Propagation of User-Scoped Secrets (`--allow-progeny`)

For user-scoped (personal) secrets, you can explicitly configure them to propagate down the agent ancestry chain (progeny) by setting the `--allow-progeny` flag upon creation:

```bash
scion hub secret set --allow-progeny MY_PERSONAL_TOKEN my-secret-value
```

When a child agent is created, started, or reads secrets at runtime, Scion walks the ancestry and delegation chain of the agent (from child to ancestors) to resolve secrets. If the secret's creator is in the agent's ancestry chain AND `allow-progeny` is enabled — and, when the agent's delegation chain has recorded provenance, every hop on the chain allows `secret.use`, every agent delegator on the chain is live and holds `project:secret:read`, and the root user is active, admitted to the project, not restricted from `secret.use`, and the recorded author of the secret — the secret is safely inherited and projected into the descendant agent (at start, restart, and resume, progeny-shared owner secrets are decided once per request on the owner-material chain, and a legacy chain with no recorded ancestry is withheld; see [Propagation to Descendant Agents](/scion/hosted/user/secrets/#propagation-to-descendant-agents-progeny)). When an agent saves a user-scoped secret on your behalf, it waits for your approval first, and approving it records you as `created_by` (and `agent:<id>` as `updated_by`) so progeny inheritance works across your agent trees unless you turn progeny off at approval (`--no-progeny`). Under the hood, this dynamically manages implicit **progeny policies** (`progeny-secret-access:<id>`) on the Scion Hub.

---

## Troubleshooting

### "no valid auth method found"
The harness couldn't find any usable credentials through the automatic implicit approach. Check that you have exported the correct environment variables locally, or that your Hub secrets are properly assigned and available to the agent's workspace. If you intend to log in interactively, the agent will have dropped to a shell in no-auth mode instead — follow the printed login command, then capture.

### "auth type selected but..."
You have configured the **Explicit Path** (e.g., selecting `vertex-ai`) but the specific credentials required for that path (like `GOOGLE_CLOUD_PROJECT`) are missing. The explicit path disables fallback, so ensure all required sources for the chosen explicit type are provided.

### "no auth method satisfied"
The Runtime Broker refused the start before creating a container (see [No-Auth Fallback](#no-auth-fallback)). The message names the harness, the accepted auth types and, for a selected auth type, the credentials it looks for. Provide one of them as a Hub secret (`scion hub secret set`) or a Hub environment setting (`scion hub env set`), or select a different auth type with `--harness-auth`.

### "agent secrets could not be resolved" or "agent environment settings could not be read"
Create, start, restart, resume and waking an agent for a direct message fail closed with `503` when the Hub cannot resolve the agent's configured secret metadata or read its stored environment settings, instead of starting the agent without them. A start leaves the agent as it was, a restart leaves it stopped (its stop leg has already run), and a failed create is rolled back. A provision-only create still succeeds; the agent's later start fails closed. A reincarnation answers `202` and then fails at its start leg: it is recorded as failed with the same message and the previous config is restored. This points to a secret backend or database problem on the Hub, not a missing credential (an agent with no secrets or settings starts normally). Retry once the Hub's backend is healthy; the Hub's server log has the cause. When an individual secret's metadata resolves but the secret store cannot return its value (`access`, `not_found`, or `missing`), the Hub skips that secret so the dispatch proceeds without it and returns a warning in `warnings` (`secrets not delivered because the secret store could not return them: <items>; the agent was <started|restarted|created> without them`; see [Start-Time Authorization](/scion/hosted/user/secrets/#start-time-authorization)).

### "the hub issued no agent token for this start"
A Hub-dispatched create, start, or restart requires a Hub-issued agent token (`StartOptions.HubIssuedToken`). If the Hub issues none, the Runtime Broker removes any previous `~/.scion/scion-token` file from the Agent home and fails the start with `500 runtime_error` (`the hub issued no agent token for this start; check the hub's agent token service`) without starting a container; on a restart, the running container is stopped first, leaving the agent stopped. Check the Hub's agent token signing configuration (`server.keyring_file` / JWT signing keys) and server logs. Setting `SCION_AUTH_TOKEN` in an agent's or harness-config's `env` does not satisfy this requirement: in Runtime Broker mode that variable is stripped and ignored with a start warning.

### "unknown auth type"
The value you passed to `--harness-auth` (or `auth_selectedType`) is not one this harness supports. Valid universal types are `api-key`, `oauth-token`, `auth-file`, and `vertex-ai`, but each harness only accepts a subset — see the [auth capability matrix](/scion/supported-harnesses/#feature-capability-matrix).

### `capture_auth.py` reports "no credentials found to capture" (exit 2)
Either you have not completed the interactive login yet, or the harness has no capturable credential file (e.g. Hermes is API-key only). Complete the login command printed in the no-auth message first, then re-run capture.

### Vertex AI not activating
For Claude, Vertex Model Garden requires **all three** variables: credentials, project, and region. If any are missing, it will not authenticate. For Gemini, both credentials and a project are required. Ensure these are set either in your local environment or as Hub secrets.

## Git Authentication

Scion agents frequently need to interact with remote Git repositories to push changes, open PRs, or sync states. Authentication with GitHub is handled securely using native GitHub App integration or Personal Access Tokens (PATs).

### GitHub App Integration (Recommended)

Scion provides deep integration with GitHub Apps to manage Git credentials automatically, eliminating the need to manage static PATs. A Hub admin sets up the App once; see [GitHub App Setup](/scion/hosted/single-node/github-app/).

1. **Automated Token Refresh**: The Scion Hub maintains a background refresh loop that constantly mints valid installation tokens for your GitHub App.
2. **Credential Helper**: Scion injects `sciontool` as a Git credential helper into the agent container (`git config --global credential.helper`).
3. **On-Demand Tokens**: When the agent executes a `git clone`, `push`, or `pull`, Git asks the credential helper for a password. `sciontool` retrieves the fresh, short-lived token provided by the Hub, ensuring operations never fail due to token expiration—even for long-running agents.

This flow is enabled for a project whose GitHub App installation association is authorized (checked when the association is recorded and at every token mint): the project's git remote must be on the configured GitHub host (`github.com`, or the host of `github_app.api_base_url`), the installation must be active and its account must match the remote's owner, and either an active Hub admin bound the installation to that remote (`PUT /api/v1/projects/{id}/github-installation`, recorded in `scion.dev/github-installation-binding` with `installation_id`, `remote`, `bound_by`, and `bound_at`) or the project creator's user-scope `GITHUB_TOKEN` secret has at least `pull` access to the repository on GitHub (`pull`-only proof caps the minted token to read-only, whereas `push` access allows write permissions). On agent create, start, restart, and token refresh, the Hub mints a GitHub App installation token from the agent's own project, or, when the agent's project has no installation configured, from the project named by the `scion.dev/github-token-source-project` label only when the agent's authoritative source user is active and holds `agent.create` in that source project (and that source project's installation association is authorized).

### Personal Access Tokens (PATs)

If GitHub App integration is not available, you can use a Personal Access Token. When using a PAT:

1. You create a fine-grained PAT on GitHub.
2. You provide the PAT to the Hub as a secret named `GITHUB_TOKEN`.
3. Scion injects this token into the agent container as an environment variable (`GITHUB_TOKEN`), which Git uses for HTTPS authentication.

For detailed instructions on setting this up, see [Git-Based Projects](/scion/workstation/git-projects/).

### Multi-Repository (Convention-Based) Secrets

When your templates reference skills or repositories across multiple GitHub owners or organizations, a single default `GITHUB_TOKEN` may not have the required permissions.

To address this, Scion supports **convention-based multi-GitHub credential resolution** using project secrets (e.g., `GH_OWNER__REPO` or `GH_OWNER`). For setup examples, precedence rules, and naming conventions, see the [GitHub Multi-Repo Credentials](/scion/hosted/user/secrets/#github-multi-repo-credentials) section in the Secrets Guide.
