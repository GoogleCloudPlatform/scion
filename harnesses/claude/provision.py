#!/usr/bin/env python3
# Copyright 2026 Google LLC
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.
"""Claude Code container-side provisioner.

Runs inside the agent container during the pre-start lifecycle hook, invoked
by `sciontool harness provision --manifest ...`. The host-side
ContainerScriptHarness has already:

  * Staged this script and config.yaml under $HOME/.scion/harness/.
  * Written inputs/auth-candidates.json with the env-var names + paths to
    secret-value files under $HOME/.scion/harness/secrets/<NAME>.
  * Mounted any auth file (e.g. ~/.claude/.credentials.json) at the declared
    container_path, when auth-file mode is in use.
  * Mounted ADC credentials when vertex-ai mode is in use.

This script's job:

  1. Determine which auth method Claude Code will use, honoring an explicit
     selection if present and otherwise applying the same precedence as the
     compiled harness:
         ANTHROPIC_API_KEY > AWS_BEARER_TOKEN_BEDROCK > CLAUDE_CODE_OAUTH_TOKEN > auth-file > vertex-ai.
  2. For api-key auth, pre-approve the key by writing the last 20 chars of the
     API key as a fingerprint in .claude.json's customApiKeyResponses so
     Claude Code does not prompt for confirmation.
  3. Update .claude.json project paths to point at the container workspace.
  4. Translate universal MCP servers into Claude Code's native mcpServers
     format in .claude.json.
  5. Publish the resolved model (the SCION_MODEL env var, already resolved
     by the Go side) as ANTHROPIC_MODEL in the env overlay.
  6. Map SCION_THINKING_LEVEL through config.yaml's `thinking:` block and
     publish the result as CLAUDE_CODE_EFFORT_LEVEL in the env overlay. With
     no level set nothing is published, so Claude keeps its per-model default.
  7. Write outputs/resolved-auth.json describing the chosen method.
  8. Write outputs/env.json with env vars to project into the harness process
     (e.g. ANTHROPIC_API_KEY, CLAUDE_CODE_OAUTH_TOKEN, ANTHROPIC_MODEL,
     CLAUDE_CODE_EFFORT_LEVEL, Bedrock vars, or Vertex AI vars).

The script is intentionally stdlib-only so it works on any container image
that ships python3 (declared in config.yaml's required_image_tools).

Design references below (section N, Dn) are to
.design/hosted/usage-telemetry.md (ptone/scion#2053).
"""

from __future__ import annotations

import hashlib
import json
import os
import re
import shutil
import stat
import subprocess
import sys
from typing import Any

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))

import scion_harness

assert scion_harness.INTERFACE_VERSION >= 3, (  # 3: resolve_thinking
    "scion_harness.py INTERFACE_VERSION is too old "
    f"(got {scion_harness.INTERFACE_VERSION}, need >= 3); "
    "this is a staging bug — the host should have staged a compatible library"
)

CLAUDE_JSON_FILE = "~/.claude.json"
CLAUDE_AUTH_FILE = "~/.claude/.credentials.json"

# Model used when the agent config does not request one. This preserves the
# historical default that used to live in config.yaml's env block
# (ANTHROPIC_MODEL: "opus"); it now lives here because a static env entry in
# config.yaml lands in the container environment, and the container
# environment always wins over the provisioner's env overlay — which made the
# requested model impossible to apply.
DEFAULT_MODEL = "opus"

# Claude Code < 2.1.280 rejects claude-opus-5-5* (and the "opus" alias, which
# maps to Opus 5 in 2.1.270) with HTTP 400 `claude_code_version_too_old`.
# When the container's `claude` binary is older than this threshold, fall back
# to claude-opus-4-8 and emit a clear warning so agents do not boot into a
# non-recoverable 400 loop.
OPUS_5_5_MIN_CLAUDE_VERSION = (2, 1, 280)
OPUS_5_5_FALLBACK_MODEL = "claude-opus-4-8"

# Claude Code reads the session effort from this env var. It outranks the
# --effort flag, /effort, and the effortLevel / modelSettings keys in
# settings.json (https://code.claude.com/docs/en/model-config, "Precedence
# Order"). Accepted values per https://code.claude.com/docs/en/env-vars; a
# level the active model does not support falls back to the highest supported
# level below it. The bundled table tops out at xhigh rather than max to avoid
# max's excessive-token runs; max stays reachable via a preset env var or a
# custom thinking table.
EFFORT_ENV = "CLAUDE_CODE_EFFORT_LEVEL"
EFFORT_ENV_VALUES = frozenset({"low", "medium", "high", "xhigh", "max", "auto"})

# Suppresses Claude Code's Layer 2 critical-path rm/rmdir confirmation prompts
# under --dangerously-skip-permissions so unattended agents do not stall in
# WAITING_FOR_INPUT (ptone/scion#9088). Claude Code ignores this variable in
# settings.json, so it must be injected into the supervised process env.
SKIP_PERMISSIONS_ENV = "CLAUDE_CODE_EVEN_MORE_DANGEROUSLY_SKIP_PERMISSIONS"

# Suppresses Claude Code's "How is Claude doing?" interactive session quality
# surveys so unattended agents do not block on terminal input (ptone/scion#11219).
# Documented at https://code.claude.com/docs/en/env-vars.
DISABLE_FEEDBACK_SURVEY_ENV = "CLAUDE_CODE_DISABLE_FEEDBACK_SURVEY"

# Bedrock region discovery names (non-secret; AWS_REGION wins over
# AWS_DEFAULT_REGION, matching standard AWS SDK precedence).
_BEDROCK_REGION_KEYS = ("AWS_REGION", "AWS_DEFAULT_REGION")
_BEDROCK_DISCOVERY_KEYS = frozenset(_BEDROCK_REGION_KEYS)

AUTH = scion_harness.AuthSpec(
    harness="claude",
    methods=[
        scion_harness.env_method("api-key", any_of=["ANTHROPIC_API_KEY"]),
        scion_harness.env_method("bedrock",
                                 all_of=["AWS_BEARER_TOKEN_BEDROCK"],
                                 any_of=list(_BEDROCK_REGION_KEYS),
                                 hint="provide AWS_BEARER_TOKEN_BEDROCK + AWS_REGION/AWS_DEFAULT_REGION for AWS Bedrock"),
        scion_harness.env_method("oauth-token", any_of=["CLAUDE_CODE_OAUTH_TOKEN"],
                                 hint="set CLAUDE_CODE_OAUTH_TOKEN (generate with `claude setup-token`)"),
        scion_harness.file_method("auth-file", path=CLAUDE_AUTH_FILE, secret_key="CLAUDE_AUTH"),
        scion_harness.env_method("vertex-ai",
                                 all_of=["GOOGLE_CLOUD_PROJECT"],
                                 # Shared precedence: LOCATION > REGION > CLOUD_ML_REGION.
                                 # select_auth picks the first present key as env_key.
                                 any_of=list(scion_harness.vertex_location_keys()),
                                 hint="provide GOOGLE_CLOUD_PROJECT + GOOGLE_CLOUD_LOCATION/GOOGLE_CLOUD_REGION/CLOUD_ML_REGION "
                                      "(with ADC or GCP service account) for Vertex AI"),
    ],
)

CLAUDE_MCP_MAPPING = {
    "transport_field": "type",
    "transport_map": {
        "stdio": "stdio",
        "sse": "sse",
        "streamable-http": "http",
    },
    "global_config_file": scion_harness.expand_path(CLAUDE_JSON_FILE),
    "global_config_path": "mcpServers",
    "project_config_file": scion_harness.expand_path(CLAUDE_JSON_FILE),
    "project_config_path": "projects.{workspace}.mcpServers",
}


def _sanitize_preserved_oauth(existing_oauth: Any) -> dict[str, Any]:
    """Return only supported non-secret Claude MCP OAuth config fields.

    Preserves ``clientId`` (non-empty string) and ``callbackPort`` (int in
    1..65535) across container restarts without ever copying credentials,
    tokens, or secrets.
    """
    if not isinstance(existing_oauth, dict):
        return {}
    preserved: dict[str, Any] = {}
    client_id = existing_oauth.get("clientId")
    if isinstance(client_id, str) and client_id.strip():
        preserved["clientId"] = client_id
    callback_port = existing_oauth.get("callbackPort")
    if isinstance(callback_port, int) and not isinstance(callback_port, bool) and 1 <= callback_port <= 65535:
        preserved["callbackPort"] = callback_port
    return preserved


def _snapshot_claude_mcp_oauth(
    claude_json_path: str,
    workspace: str,
) -> dict[tuple[str, str], tuple[str, dict[str, Any]]]:
    """Snapshot existing (scope, server_name) -> (normalized_url, safe_oauth) before MCP merge."""
    if not os.path.isfile(claude_json_path):
        return {}
    try:
        cfg = scion_harness.load_json(claude_json_path)
    except (OSError, json.JSONDecodeError):
        return {}
    if not isinstance(cfg, dict):
        return {}

    snapshots: dict[tuple[str, str], tuple[str, dict[str, Any]]] = {}

    def _collect(scope: str, servers: Any) -> None:
        if not isinstance(servers, dict):
            return
        for name, entry in servers.items():
            if not isinstance(entry, dict):
                continue
            url = entry.get("url")
            if not isinstance(url, str) or not url.strip():
                continue
            safe_oauth = _sanitize_preserved_oauth(entry.get("oauth"))
            if safe_oauth:
                snapshots[(scope, str(name))] = (url.strip().rstrip("/"), safe_oauth)

    _collect("global", cfg.get("mcpServers"))
    projects = cfg.get("projects")
    if isinstance(projects, dict) and workspace:
        proj = projects.get(workspace)
        if isinstance(proj, dict):
            _collect("project", proj.get("mcpServers"))
    return snapshots


def _restore_claude_mcp_oauth(
    claude_json_path: str,
    workspace: str,
    snapshots: dict[tuple[str, str], tuple[str, dict[str, Any]]],
) -> None:
    """Re-attach preserved safe OAuth config when server URL is unchanged."""
    if not snapshots or not os.path.isfile(claude_json_path):
        return
    try:
        cfg = scion_harness.load_json(claude_json_path)
    except (OSError, json.JSONDecodeError):
        return
    if not isinstance(cfg, dict):
        return

    changed = False

    def _apply(scope: str, servers: Any) -> None:
        nonlocal changed
        if not isinstance(servers, dict):
            return
        for name, entry in servers.items():
            if not isinstance(entry, dict):
                continue
            snap = snapshots.get((scope, str(name)))
            if not snap:
                continue
            prev_url, safe_oauth = snap
            cur_url = entry.get("url")
            if not isinstance(cur_url, str) or cur_url.strip().rstrip("/") != prev_url:
                continue
            if entry.get("type") not in ("http", "sse"):
                continue
            existing_oauth = entry.get("oauth")
            if isinstance(existing_oauth, dict) and existing_oauth:
                continue
            entry["oauth"] = dict(safe_oauth)
            changed = True

    _apply("global", cfg.get("mcpServers"))
    projects = cfg.get("projects")
    if isinstance(projects, dict) and workspace:
        proj = projects.get(workspace)
        if isinstance(proj, dict):
            _apply("project", proj.get("mcpServers"))

    if changed:
        scion_harness.atomic_write_json(claude_json_path, cfg)


def _resolve(ctx: scion_harness.ProvisionContext, name: str) -> str:
    """Read a staged credential secret, falling back to a ${VAR} placeholder.

    Credentials never fall back to the process environment: a value read
    from there would be copied into outputs/env.json.
    """
    val = ctx.read_secret(name)
    return val if val else "${" + name + "}"


# Vertex AI discovery names: project and location, never credentials.
_VERTEX_DISCOVERY_KEYS = frozenset({"GOOGLE_CLOUD_PROJECT", *scion_harness.vertex_location_keys()})


def _read_vertex(ctx: scion_harness.ProvisionContext, name: str) -> str:
    """Read a Vertex AI discovery value ("" when unset).

    Order: a staged secret file, then the process env for auth candidate
    names. Only names in _VERTEX_DISCOVERY_KEYS are accepted, so a
    credential cannot take the process-env fallback through this helper.
    """
    if name not in _VERTEX_DISCOVERY_KEYS:
        raise ValueError(f"{name} is not a Vertex AI discovery name")
    return ctx.read_secret(name, env_fallback=name in ctx.env_keys)


def _read_bedrock(ctx: scion_harness.ProvisionContext, name: str) -> str:
    """Read a Bedrock non-secret discovery value ("" when unset).

    Order: a staged secret file, then the process env for auth candidate
    names. Only names in _BEDROCK_DISCOVERY_KEYS are accepted, so
    AWS_BEARER_TOKEN_BEDROCK (or any other credential) cannot take the
    process-env fallback through this helper.
    """
    if name not in _BEDROCK_DISCOVERY_KEYS:
        raise ValueError(f"{name} is not a Bedrock discovery name")
    return ctx.read_secret(name, env_fallback=name in ctx.env_keys)


def _warn_bedrock_region_conflict(ctx: scion_harness.ProvisionContext) -> None:
    """Warn once when AWS_REGION and AWS_DEFAULT_REGION are both active and differ."""
    region = _read_bedrock(ctx, "AWS_REGION")
    default_region = _read_bedrock(ctx, "AWS_DEFAULT_REGION")
    if region and default_region and region != default_region:
        ctx.warn(
            f"AWS_REGION={region!r} and AWS_DEFAULT_REGION={default_region!r} "
            "differ; using AWS_REGION"
        )


def _apply_api_key_approval(ctx: scion_harness.ProvisionContext, api_key: str) -> None:
    """Pre-approve the API key in .claude.json.

    Writes the last 20 characters of the key as a fingerprint in
    customApiKeyResponses.approved so Claude Code does not prompt for
    confirmation. Mirrors ClaudeCode.ApplyAuthSettings in claude_code.go.
    """
    if not api_key:
        return

    fingerprint = api_key[-20:] if len(api_key) > 20 else api_key
    claude_json_path = scion_harness.expand_path(CLAUDE_JSON_FILE)

    cfg: dict[str, Any] = {}
    if os.path.isfile(claude_json_path):
        try:
            cfg = scion_harness.load_json(claude_json_path) or {}
        except (OSError, json.JSONDecodeError):
            cfg = {}
    if not isinstance(cfg, dict):
        cfg = {}

    cfg["customApiKeyResponses"] = {
        "approved": [fingerprint],
        "rejected": [],
    }

    scion_harness.atomic_write_json(claude_json_path, cfg)


def _detect_claude_version() -> str:
    """Detect the installed Claude Code version by running ``claude --version``."""
    try:
        result = subprocess.run(
            ["claude", "--version"],
            capture_output=True, text=True, timeout=10,
        )
        if result.returncode == 0 and result.stdout.strip():
            raw_version = result.stdout.strip().split()[0]
            # Extract clean semver from formats like '@anthropic-ai/claude-code/0.2.9' or 'v0.2.9'
            version = raw_version.split("/")[-1].lstrip("v")
            return version
    except (OSError, subprocess.TimeoutExpired):
        pass
    return ""


# Moved to the shared helper (design 2.1); the alias keeps existing callers
# and tests working.
_parse_semver = scion_harness.parse_semver


def _requires_opus_5_5_min_version(model: str) -> bool:
    """Return True if *model* requires Claude Code >= 2.1.280."""
    lowered = model.strip().lower()
    return lowered == "opus" or lowered.startswith("claude-opus-5-5")


def _update_project_paths(
    ctx: scion_harness.ProvisionContext,
    claude_version: str | None = None,
) -> str:
    """Update .claude.json project paths to point at the container workspace.

    Mirrors ClaudeCode.provisionClaudeJSON in claude_code.go. Takes the first
    existing project entry's settings and re-keys it to the container workspace
    path. If no project entries exist, creates a default settings map.

    Also pre-trusts /workspace so the trust dialog does not fire when
    Claude Code is launched there for git-clone-per-agent agents whose
    ctx.workspace is a subdirectory of /workspace.
    """
    claude_json_path = scion_harness.expand_path(CLAUDE_JSON_FILE)

    cfg: dict[str, Any] = {}
    if os.path.isfile(claude_json_path):
        try:
            cfg = scion_harness.load_json(claude_json_path) or {}
        except (OSError, json.JSONDecodeError):
            cfg = {}
    if not isinstance(cfg, dict):
        cfg = {}

    projects = cfg.get("projects")
    if not isinstance(projects, dict):
        projects = {}

    project_settings: Any = None
    for v in projects.values():
        project_settings = v
        break

    if project_settings is None:
        project_settings = {
            "allowedTools": [],
            "mcpContextUris": [],
            "mcpServers": {},
            "enabledMcpjsonServers": [],
            "disabledMcpjsonServers": [],
            "hasTrustDialogAccepted": True,
            "projectOnboardingSeenCount": 1,
            "hasClaudeMdExternalIncludesApproved": False,
            "hasClaudeMdExternalIncludesWarningShown": False,
            "exampleFiles": [],
        }

    new_projects: dict[str, Any] = {ctx.workspace: project_settings}

    workspace_root = "/workspace"
    if ctx.workspace != workspace_root:
        new_projects[workspace_root] = {
            "hasTrustDialogAccepted": True,
            "projectOnboardingSeenCount": 1,
        }

    cfg["projects"] = new_projects

    version = _detect_claude_version() if claude_version is None else claude_version
    if version:
        cfg["lastReleaseNotesSeen"] = version
        cfg["lastOnboardingVersion"] = version

    scion_harness.atomic_write_json(claude_json_path, cfg)
    return version


def _apply_model(
    ctx: scion_harness.ProvisionContext,
    env: dict[str, str],
    claude_version: str = "",
) -> str:
    """Read the resolved model from SCION_MODEL and publish as ANTHROPIC_MODEL.

    SCION_MODEL is expected to arrive already resolved by the Go side
    (pkg/agent/provision.go and pkg/hub/handlers_agent_create_helpers.go
    resolve size aliases before the container starts). This function applies
    it as ANTHROPIC_MODEL and handles the edge case where ANTHROPIC_MODEL is
    already set in the environment.

    Defense in depth: if SCION_MODEL still carries a bare size alias (e.g.
    "large") — which has happened on resume/restart paths where the Go side
    had no alias table to resolve against — scion_harness.resolve_model maps
    it using this harness's own config.yaml rather than exporting the alias
    verbatim.

    When *claude_version* is older than 2.1.280 and the resolved model is
    ``opus`` or ``claude-opus-5-5*``, falls back to ``claude-opus-4-8`` with a
    warning so agents do not boot into a 400 ``claude_code_version_too_old``
    failure loop.

    Returns the concrete model name that was applied.
    """
    raw = os.environ.get("SCION_MODEL", "").strip()
    model = scion_harness.resolve_model(ctx) or DEFAULT_MODEL

    parsed_version = _parse_semver(claude_version)
    if parsed_version is not None and parsed_version < OPUS_5_5_MIN_CLAUDE_VERSION:
        if _requires_opus_5_5_min_version(model):
            ctx.warn(
                f"Claude Code {claude_version} in container is older than "
                f"2.1.280 and rejects model {model!r} with 400 "
                f"claude_code_version_too_old; falling back to "
                f"{OPUS_5_5_FALLBACK_MODEL!r}. Rebuild the scion-claude "
                "container image with Claude Code >= 2.1.280 to use "
                "claude-opus-5-5."
            )
            model = OPUS_5_5_FALLBACK_MODEL

    preset = os.environ.get("ANTHROPIC_MODEL", "").strip()
    if raw and preset and preset != model:
        ctx.warn(
            f"ANTHROPIC_MODEL={preset!r} is set in the container environment and "
            f"takes precedence over the requested model {model!r}. This usually "
            "comes from an `env:` entry in your template or harness-config; "
            "remove it there to let the agent's model setting apply."
        )

    env["ANTHROPIC_MODEL"] = model
    return model


def _apply_effort(ctx: scion_harness.ProvisionContext, env: dict[str, str]) -> str | None:
    """Resolve the thinking level and publish it as CLAUDE_CODE_EFFORT_LEVEL.

    The level -> effort table lives in config.yaml's `thinking:` block, which
    has no `default` on purpose: with no level set, nothing is published and
    Claude Code keeps its own per-model default effort.

    A CLAUDE_CODE_EFFORT_LEVEL already in the container environment (from a
    template or harness-config `env:` entry) is an explicit pin. The
    supervisor's MergeEnvOverlay drops any overlay key that is present in the
    runtime env, even with an empty value, so presence (not truthiness) is
    what counts: the pin is left alone and nothing is written.

    Returns the effort value written to *env*, or None when none was written.
    """
    requested = bool(os.environ.get(scion_harness.THINKING_LEVEL_ENV, "").strip())
    harness_cfg = ctx.harness_config if isinstance(ctx.harness_config, dict) else {}
    if requested and not harness_cfg.get("thinking"):
        # Only when a level was asked for: a customized config.yaml without
        # the block silently drops the request.
        ctx.warn(
            f"config.yaml has no thinking block; {EFFORT_ENV} not set "
            "(copy the block from the bundled config.yaml or run "
            "`scion harness-config upgrade claude`)"
        )

    if EFFORT_ENV in os.environ:
        preset = os.environ[EFFORT_ENV]
        if requested:
            ctx.warn(
                f"{EFFORT_ENV}={preset!r} is set in the container environment and "
                "takes precedence over the requested thinking level. This usually "
                "comes from an `env:` entry in your template or harness-config; "
                "remove it there to let the agent's thinking level apply."
            )
        return None

    effort = scion_harness.resolve_thinking(ctx)
    if not effort:
        return None
    if effort not in EFFORT_ENV_VALUES:
        ctx.warn(
            f"thinking map value {effort!r} is not a documented {EFFORT_ENV} "
            f"value ({', '.join(sorted(EFFORT_ENV_VALUES))}); Claude Code may ignore it"
        )
    env[EFFORT_ENV] = effort
    return effort


def _build_env_overlay(ctx: scion_harness.ProvisionContext, auth: scion_harness.ResolvedAuth) -> dict[str, str]:
    """Build the env vars overlay for outputs/env.json."""
    if auth.method == "api-key" and auth.env_key:
        env = {auth.env_key: _resolve(ctx, auth.env_key)}
    elif auth.method == "bedrock":
        region_key = auth.env_key or "AWS_REGION"
        _warn_bedrock_region_conflict(ctx)
        env = {
            "CLAUDE_CODE_USE_BEDROCK": "1",
            "AWS_BEARER_TOKEN_BEDROCK": _resolve(ctx, "AWS_BEARER_TOKEN_BEDROCK"),
        }
        region = _read_bedrock(ctx, region_key)
        if region:
            env["AWS_REGION"] = region
    elif auth.method == "oauth-token":
        env = {"CLAUDE_CODE_OAUTH_TOKEN": _resolve(ctx, "CLAUDE_CODE_OAUTH_TOKEN")}
    elif auth.method == "vertex-ai":
        region_key = auth.env_key or "GOOGLE_CLOUD_REGION"
        # The conflict check and the written values use the same reader. The
        # overlay carries real values: a key with no value from either source
        # is left out, because the overlay is applied literally and a ${VAR}
        # placeholder would reach Claude as text (ptone/scion#7290).
        read = lambda k: _read_vertex(ctx, k)  # noqa: E731
        scion_harness.warn_vertex_location_conflict(read, ctx.warn)
        env = {"CLAUDE_CODE_USE_VERTEX": "1"}
        for out_key, src_key in (
            ("ANTHROPIC_VERTEX_PROJECT_ID", "GOOGLE_CLOUD_PROJECT"),
            ("CLOUD_ML_REGION", region_key),
        ):
            value = read(src_key)
            if value:
                env[out_key] = value
    else:
        env = {}

    # Suppress model upgrade/fallback dialogs — Scion manages the provider.
    env["CLAUDE_CODE_PROVIDER_MANAGED_BY_HOST"] = "1"
    # Prevent non-root container process from failing background npm self-updates.
    env["DISABLE_AUTOUPDATER"] = "1"
    # Suppress Layer 2 critical-path rm/rmdir prompts in unattended containers
    # unless an operator or template explicitly set the variable (even to "0" or "").
    if SKIP_PERMISSIONS_ENV not in os.environ:
        env.setdefault(SKIP_PERMISSIONS_ENV, "1")
    # Suppress "How is Claude doing?" interactive session quality surveys in
    # unattended containers unless an operator or template explicitly set the
    # variable (even to "0" or "").
    if DISABLE_FEEDBACK_SURVEY_ENV not in os.environ:
        env.setdefault(DISABLE_FEEDBACK_SURVEY_ENV, "1")

    return env


# --- Agent Plugins (hub.agent_plugins) ---------------------------------------
#
# Route (design 2.5, 3): a pure file write. The staged bundle is copied into
# Claude's skills dir as ~/.claude/skills/<name>/ with a generated
# .claude-plugin/plugin.json beside the unchanged bundle files; Claude
# auto-loads it as <name>@skills-dir. MCP servers are inlined in that manifest,
# translated from the Go-validated plugins.json mcp.servers entries.

CLAUDE_PLUGINS_MIN_VERSION = (2, 1, 157)  # approximate skills-dir plugin floor (L6)
CLAUDE_PLUGIN_MANIFEST_DIR = ".claude-plugin"
AGENT_PLUGIN_MANIFEST = "plugin.json"

# Literal text Claude expands to the plugin's root directory.
CLAUDE_PLUGIN_ROOT_VAR = "${CLAUDE_PLUGIN_ROOT}"

# The stdio cwd wrapper (design 3.2). cwd, command and args are positional
# parameters: the shell never re-parses plugin strings.
STDIO_CWD_WRAPPER = 'cd -- "$1" || exit 127; shift; exec "$@"'

_PLUGIN_PLACEHOLDER_RE = re.compile(r"\$\{PLUGIN_(ROOT|DATA)\}")

# Paths Claude loads by default from a plugin root (claude 2.1.296: probed
# with `claude plugin details`, and read from the binary's plugin loader).
# An Agent Plugins bundle gets no Claude component beyond its skills/ and the
# Go-validated MCP servers in the generated manifest (design 3.1), so these
# are never installed, and a bundle that ships one gets a warning:
#   .mcp.json         MCP servers, loaded in addition to manifest mcpServers
#   .lsp.json         LSP server processes
#   hooks/            hooks/hooks.json: commands run on Claude events
#   commands/         slash commands (loaded as skills)
#   agents/           subagents
#   monitors/         monitors/monitors.json: unsandboxed background scripts
#   output-styles/    output styles (change the system prompt)
#   workflows/        plugin workflows
#   themes/           themes
#   settings.json     plugin settings
#   .claude-plugin/   replaced by the generated manifest
# Kept: skills/ (the spec component), plugin.json and mcp.json (Claude
# ignores both), and every other file, which MCP servers may need. bin/ is
# kept too: stdio commands live there (./bin/x), and Claude appends a
# plugin's bin/ to the PATH of its Bash tool (append only, so it cannot
# shadow existing commands).
# A bundle's root SKILL.md (a dual-packaged bundle for skills-only
# harnesses) is also not installed: spec 1.0.0 skills live under skills/,
# and in an owned dir a root SKILL.md must always mean "a skill moved in".
ROOT_SKILL_FILE = "SKILL.md"

CLAUDE_STRIPPED_PATHS = (
    ".mcp.json", ".lsp.json", "hooks", "commands", "agents", "monitors",
    "output-styles", "workflows", "themes", "settings.json",
)


class McpServerSkipped(Exception):
    """A server that cannot be expressed faithfully in Claude's config."""


def _has_foreign_placeholder(value: str, allow_plugin_tokens: bool) -> bool:
    """True when value holds `${` that Claude would expand but the spec
    requires to stay literal. With allow_plugin_tokens, exact
    ${PLUGIN_ROOT}/${PLUGIN_DATA} tokens are fine (they are translated)."""
    if allow_plugin_tokens:
        value = _PLUGIN_PLACEHOLDER_RE.sub("", value)
    return "${" in value


def _expand_plugin_placeholders(value: str, root: str, data: str) -> str:
    """Single-pass, non-recursive expansion (spec 9.2): replacement text is
    never rescanned."""
    return _PLUGIN_PLACEHOLDER_RE.sub(lambda m: root if m.group(1) == "ROOT" else data, value)


def _translate_cwd(cwd: str | None, root: str, data: str) -> str:
    if not cwd:
        return root  # spec 7.2.1: the plugin root
    if cwd.startswith("./"):
        rest = cwd[2:].rstrip("/")
        return f"{root}/{rest}" if rest else root
    return _expand_plugin_placeholders(cwd, root, data)


def _stripped_ref(path: str | None, args_only: bool = False) -> str | None:
    """The stripped top-level entry a plugin-relative path ("./x/...",
    "${PLUGIN_ROOT}/x/...") points into, or None. With args_only, only the
    ${PLUGIN_ROOT}/ form counts (an arg or env value's "./" is relative to
    the server's cwd, which may not be the root)."""
    if not path:
        return None
    for prefix in (("${PLUGIN_ROOT}/",) if args_only else ("./", "${PLUGIN_ROOT}/")):
        if path.startswith(prefix):
            first = os.path.normpath(path[len(prefix):]).split("/", 1)[0]
            if first in CLAUDE_STRIPPED_PATHS or first == CLAUDE_PLUGIN_MANIFEST_DIR:
                return first
    return None


def translate_mcp_server(server: dict[str, Any], data_dir: str) -> dict[str, Any]:
    """Translate one Go-validated mcp.json server into a Claude mcpServers
    entry (design 3.2). Raises McpServerSkipped when the server holds
    placeholder-like text Claude would expand, or an unsupported type."""
    root = CLAUDE_PLUGIN_ROOT_VAR
    typ = server.get("type")
    if typ == "stdio":
        command = server.get("command")
        if not isinstance(command, str) or not command:
            raise McpServerSkipped("missing command")
        args = [a for a in (server.get("args") or []) if isinstance(a, str)]
        env = {k: v for k, v in (server.get("env") or {}).items() if isinstance(k, str) and isinstance(v, str)}
        cwd = server.get("cwd") if isinstance(server.get("cwd"), str) else None
        # The spec does not expand command (or anything outside args, env
        # and cwd), so any `${` there must stay literal; Claude would
        # expand it.
        if (
            _has_foreign_placeholder(command, False)
            or any(_has_foreign_placeholder(a, True) for a in args)
            or any(_has_foreign_placeholder(v, True) for v in env.values())
            or (cwd is not None and _has_foreign_placeholder(cwd, True))
        ):
            raise McpServerSkipped("placeholder")
        # cwd' is the plugin root, so "./" args are root-relative too.
        cwd_is_root = cwd in (None, "", "./", "${PLUGIN_ROOT}", "${PLUGIN_ROOT}/")
        stripped = (
            _stripped_ref(command)
            or (_stripped_ref(cwd) if cwd else None)
            or next((r for r in (_stripped_ref(a, args_only=not cwd_is_root) for a in args) if r), None)
            or next((r for r in (_stripped_ref(v, args_only=True) for v in env.values()) if r), None)
        )
        if stripped:
            raise McpServerSkipped(f"it uses {stripped}, which is not installed for claude")
        if command.startswith("./"):
            command = f"{root}/{command[2:]}"
        out_env = {k: _expand_plugin_placeholders(v, root, data_dir) for k, v in env.items()}
        # Set last (spec 9.1), replacing any same-name entry.
        out_env.pop("PLUGIN_ROOT", None)
        out_env.pop("PLUGIN_DATA", None)
        out_env["PLUGIN_ROOT"] = root
        out_env["PLUGIN_DATA"] = data_dir
        return {
            "type": "stdio",
            "command": "/bin/sh",
            "args": [
                "-c", STDIO_CWD_WRAPPER, "sh",
                _translate_cwd(cwd, root, data_dir),
                command,
                *[_expand_plugin_placeholders(a, root, data_dir) for a in args],
            ],
            "env": out_env,
        }
    if typ in ("streamable-http", "sse"):
        url = server.get("url")
        if not isinstance(url, str) or not url:
            raise McpServerSkipped("missing url")
        headers = {k: v for k, v in (server.get("headers") or {}).items() if isinstance(k, str) and isinstance(v, str)}
        # The spec forbids any expansion in url and headers.
        if _has_foreign_placeholder(url, False) or any(
            _has_foreign_placeholder(v, False) or _has_foreign_placeholder(k, False) for k, v in headers.items()
        ):
            raise McpServerSkipped("placeholder")
        out: dict[str, Any] = {"type": "http" if typ == "streamable-http" else "sse", "url": url}
        if headers:
            out["headers"] = headers
        return out
    raise McpServerSkipped(f"unsupported type {typ!r}")


def translate_mcp_servers(
    ctx: scion_harness.ProvisionContext,
    plugin: scion_harness.AgentPlugin,
    data_dir: str,
) -> dict[str, dict[str, Any]]:
    """Claude mcpServers for plugin, from the Go-validated plugins.json
    mcp.servers only. Skipped servers are warned about; the rest load."""
    out: dict[str, dict[str, Any]] = {}
    for name in sorted(plugin.mcp_servers or {}):
        try:
            out[name] = translate_mcp_server(plugin.mcp_servers[name], data_dir)
        except McpServerSkipped as exc:
            reason = (
                "value contains placeholder-like text that Claude would expand"
                if str(exc) == "placeholder" else str(exc)
            )
            ctx.warn(f"agent plugin {plugin.name}: mcp server {name} skipped for claude: {reason}")
    return out


def _warn_invalid_mcp(ctx: scion_harness.ProvisionContext, plugin: scion_harness.AgentPlugin) -> None:
    """Re-warn the servers Go skipped (plugins.json mcp.invalid)."""
    mcp = plugin.raw.get("mcp")
    invalid = mcp.get("invalid") if isinstance(mcp, dict) else None
    for diag in invalid if isinstance(invalid, list) else []:
        msg = diag.get("message") if isinstance(diag, dict) else None
        if isinstance(msg, str) and msg:
            ctx.warn(f"agent plugin {plugin.name}: {msg}")


def claude_plugin_name(name: str) -> str:
    """The name written to the generated manifest. Spec names are used
    as-is: Claude 2.1.296 accepts dotted names (smoke L2)."""
    return name


def build_claude_manifest(
    ctx: scion_harness.ProvisionContext,
    plugin: scion_harness.AgentPlugin,
    data_dir: str,
) -> dict[str, Any]:
    """The generated .claude-plugin/plugin.json (design 3.1)."""
    manifest: dict[str, Any] = {"name": claude_plugin_name(plugin.name)}
    version = plugin.raw.get("version")
    if isinstance(version, str) and version:
        manifest["version"] = version
    description = plugin.raw.get("description")
    if isinstance(description, str) and description:
        manifest["description"] = description
    servers = translate_mcp_servers(ctx, plugin, data_dir)
    if servers:
        manifest["mcpServers"] = servers
    return manifest


def _remove_path(path: str) -> None:
    """Remove path without following a symlink."""
    if os.path.islink(path) or (os.path.lexists(path) and not os.path.isdir(path)):
        os.unlink(path)
    elif os.path.isdir(path):
        shutil.rmtree(path)


GENERATED_MANIFEST_REL = f"{CLAUDE_PLUGIN_MANIFEST_DIR}/{AGENT_PLUGIN_MANIFEST}"


# Every read or delete under a plugin dir goes through these fd-relative
# helpers: the plugin dir is opened with O_NOFOLLOW, then each path
# component with dir_fd and O_NOFOLLOW, so a symlink anywhere below the
# plugin dir (a replaced file or a replaced ancestor dir) is never followed.
_DIR_FLAGS = os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW | getattr(os, "O_CLOEXEC", 0)
_FILE_FLAGS = os.O_RDONLY | os.O_NOFOLLOW | getattr(os, "O_NONBLOCK", 0) | getattr(os, "O_CLOEXEC", 0)


def _safe_rel(rel: Any) -> bool:
    """A recorded path: relative, normalised, not ".", no ".." component,
    no NUL. Anything else is ignored (never joined onto the plugin dir)."""
    return (
        isinstance(rel, str) and bool(rel) and "\x00" not in rel
        and not os.path.isabs(rel) and os.path.normpath(rel) == rel
        and rel != "." and ".." not in rel.split(os.sep)
    )


def _open_dir(path: str) -> int | None:
    """An fd for path when it is a real directory (not a symlink), else None."""
    try:
        return os.open(path, _DIR_FLAGS)
    except OSError:
        return None


def _open_parent(root_fd: int, rel: str) -> tuple[int, str] | None:
    """(fd of rel's parent dir, rel's last component), walking every
    ancestor below root_fd with O_NOFOLLOW; None when an ancestor is a
    symlink, not a dir, or missing. The caller closes the fd."""
    parts = rel.split(os.sep)
    fd = os.dup(root_fd)
    try:
        for part in parts[:-1]:
            nfd = os.open(part, _DIR_FLAGS, dir_fd=fd)
            os.close(fd)
            fd = nfd
    except OSError:
        os.close(fd)
        return None
    return fd, parts[-1]


def _sha256_at(dir_fd: int, name: str) -> str | None:
    """sha256 of the regular file name in dir_fd (never through a symlink)."""
    try:
        fd = os.open(name, _FILE_FLAGS, dir_fd=dir_fd)
    except OSError:
        return None
    try:
        if not stat.S_ISREG(os.fstat(fd).st_mode):
            return None
        h = hashlib.sha256()
        while True:
            chunk = os.read(fd, 1 << 20)
            if not chunk:
                break
            h.update(chunk)
        return h.hexdigest()
    except OSError:
        return None
    finally:
        os.close(fd)


def _sha256_rel(root: str, rel: str) -> str | None:
    """sha256 of root/rel when root, every ancestor and the file are real
    (no symlink anywhere below root), else None."""
    root_fd = _open_dir(root)
    if root_fd is None:
        return None
    try:
        parent = _open_parent(root_fd, rel)
        if parent is None:
            return None
        pfd, name = parent
        try:
            return _sha256_at(pfd, name)
        finally:
            os.close(pfd)
    finally:
        os.close(root_fd)


def _walk_entries(root: str) -> tuple[list[str], list[str]]:
    """(files, dirs) under root as sorted relative paths; symlinks are
    reported as files and never followed."""
    files: list[str] = []
    dirs: list[str] = []
    for cur, dnames, fnames in os.walk(root, followlinks=False):
        rel = os.path.relpath(cur, root)
        for d in list(dnames):
            p = os.path.join(cur, d)
            r = os.path.normpath(os.path.join(rel, d))
            if os.path.islink(p):
                files.append(r)
                dnames.remove(d)
            else:
                dirs.append(r)
        for fn in fnames:
            files.append(os.path.normpath(os.path.join(rel, fn)))
    return sorted(files), sorted(dirs)


class ClaudePluginInstaller(scion_harness.PluginInstaller):
    """Installs Agent Plugins as Claude skills-dir plugins (design 2.5).

    Invariant: Scion deletes only what Scion wrote. install records, in the
    plugin's native_ref, every file it wrote under ~/.claude/skills/<name>/
    with its sha256 (the generated .claude-plugin/plugin.json and the root
    plugin.json included) and every directory. Removal and hand-back delete
    only recorded files whose content still matches, then prune recorded
    directories that end up empty. An update moves everything else (runtime
    output such as __pycache__ or a server's log, a file a user added or
    edited) into the new copy; it is never deleted.

    Ownership: a dir is Scion's while the plugin is recorded in
    ~/.scion/agent-plugins/state-claude.json. Only a co-tenant marker makes
    Scion give it up (hand-back: Scion's files removed, record dropped,
    warned): Go's skills_dir_conflict, a root SKILL.md (any type; Scion
    never installs one), or a .claude-plugin/plugin.json that is not the
    generated one Scion wrote. Other unrecorded content is runtime output.
    Registration (is_present) is the generated manifest's and the root
    plugin.json's recorded sha.
    """

    harness = "claude"
    cli = "claude"
    min_version = CLAUDE_PLUGINS_MIN_VERSION

    def __init__(self, ctx: scion_harness.ProvisionContext, claude_version: str | None = None):
        self.ctx = ctx
        skills_rel = str(ctx.harness_config.get("skills_dir") or ".claude/skills")
        self.skills_dir = os.path.join(ctx.home, skills_rel)
        self.data_root = os.path.join(scion_harness.agent_plugins_dir(), "data")
        # provision() already ran `claude --version`; reuse it.
        self._claude_version = claude_version
        try:
            desired = scion_harness.read_agent_plugins(ctx)
        except ValueError:
            desired = None  # reconcile reports it and changes nothing
        self.index_ok = desired is not None
        self.desired = {p.name: p.digest for p in desired or []}
        self.conflicts = {p.name for p in desired or [] if p.skills_dir_conflict}
        recorded = self._recorded_plugins()
        self.owned = set(recorded)
        # What Scion had recorded at the start of this provision, per plugin.
        # install judges an owned target against it: reconcile may already
        # have dropped the record (after an uninstall) by the time install runs.
        self.refs: dict[str, dict[str, Any]] = {
            n: rec["native_ref"] for n, rec in recorded.items()
            if isinstance(rec, dict) and isinstance(rec.get("native_ref"), dict)
        }
        self.digests: dict[str, Any] = {
            n: rec.get("digest") for n, rec in recorded.items() if isinstance(rec, dict)
        }
        self.versions: dict[str, Any] = {
            n: rec.get("version", "") for n, rec in recorded.items() if isinstance(rec, dict)
        }
        self._protected_leftovers: set[str] = set()

    # --- state and paths -------------------------------------------------

    def _state_path(self) -> str:
        return os.path.join(scion_harness.agent_plugins_dir(), f"state-{self.harness}.json")

    def _pending_path(self) -> str:
        return os.path.join(scion_harness.agent_plugins_dir(), f"pending-{self.harness}.json")

    def _load_pending(self) -> dict[str, Any]:
        """Intent records: installs whose swap may have happened without the
        state save that follows (a crash or the provisioner timeout)."""
        path = self._pending_path()
        try:
            if os.path.islink(path):
                return {}
            doc = scion_harness.load_json(path)
        except (OSError, ValueError):
            return {}
        if not isinstance(doc, dict) or doc.get("schema_version") != scion_harness.AGENT_PLUGINS_STATE_SCHEMA_VERSION:
            return {}
        plugins = doc.get("plugins")
        return {k: v for k, v in plugins.items() if isinstance(v, dict)} if isinstance(plugins, dict) else {}

    def _save_pending(self, pending: dict[str, Any]) -> None:
        path = self._pending_path()
        if not pending:
            try:
                os.unlink(path)
            except FileNotFoundError:
                pass
            return
        scion_harness.atomic_write_json(path, {
            "schema_version": scion_harness.AGENT_PLUGINS_STATE_SCHEMA_VERSION,
            "harness": self.harness,
            "plugins": pending,
        })

    def _matches_ref(self, path: str, ref: dict[str, Any]) -> bool:
        """Whether path is a real directory holding ref's generated manifest
        at its recorded sha256."""
        gen_sha = self._recorded_files(ref).get(GENERATED_MANIFEST_REL)
        return bool(gen_sha) and self._is_real_dir(path) and _sha256_rel(path, GENERATED_MANIFEST_REL) == gen_sha

    def _prefers_new_ref(self, target: str, new_ref: dict[str, Any], prev_ref: dict[str, Any]) -> bool:
        """When new_ref and prev_ref share the same generated manifest sha
        (e.g. a skill-only update with unchanged version/MCP), distinguish
        which copy is in target by comparing files whose sha differs."""
        new_files = self._recorded_files(new_ref)
        prev_files = self._recorded_files(prev_ref)
        new_hits = 0
        prev_hits = 0
        for rel in set(new_files) | set(prev_files):
            nsha = new_files.get(rel)
            psha = prev_files.get(rel)
            if nsha == psha:
                continue
            actual = _sha256_rel(target, rel)
            if actual is None:
                if nsha is None and psha is not None:
                    new_hits += 1
                elif psha is None and nsha is not None:
                    prev_hits += 1
                continue
            if actual == nsha:
                new_hits += 1
            elif actual == psha:
                prev_hits += 1
        return new_hits > prev_hits

    def _adopt_record(self, recorded: dict[str, Any], name: str, entry: dict[str, Any], ref: dict[str, Any]) -> bool:
        """Adopt an intent's plugin record into recorded and in-memory state.
        Returns True if recorded changed."""
        rec = recorded.get(name) if isinstance(recorded.get(name), dict) else None
        if rec is not None and rec.get("native_ref") == ref:
            return False
        recorded[name] = {
            "digest": entry.get("digest"),
            "version": entry.get("version", ""),
            "native_ref": ref,
        }
        self.owned.add(name)
        self.refs[name] = ref
        self.digests[name] = entry.get("digest")
        self.versions[name] = entry.get("version", "")
        self.ctx.info(f"agent plugin {name}: recorded an install interrupted before its state was saved")
        return True

    def _recover_entry(self, name: str, src: str, dst: str, rel: str) -> bool:
        """Move rel from src into dst, merging directory levels when both
        sides already have a real directory at rel. Never follows symlinks
        and never overwrites an existing non-directory in dst."""
        src_path = os.path.join(src, rel)
        dst_path = os.path.join(dst, rel)
        if self._is_real_dir(src_path) and self._is_real_dir(dst_path):
            all_moved = True
            try:
                children = sorted(os.listdir(src_path))
            except OSError as exc:
                self.ctx.warn(f"agent plugin {name}: could not inspect {src_path}: {exc}")
                return False
            for child in children:
                if not self._recover_entry(name, src, dst, os.path.join(rel, child)):
                    all_moved = False
            if all_moved:
                try:
                    os.rmdir(src_path)
                except OSError:
                    pass
            return all_moved
        if self._collides(dst, rel):
            self.ctx.warn(
                f"agent plugin {name}: could not recover {rel} from {src} into {dst} (destination already exists)"
            )
            return False
        try:
            self._move_entry(src, dst, rel)
            return True
        except OSError as exc:
            self.ctx.warn(f"agent plugin {name}: could not recover {rel} from {src}: {exc}")
            return False

    def _recover_runtime_entries(self, name: str, src: str, src_ref: dict[str, Any], dst: str) -> bool:
        """Move any carried/unrecorded entries from src (whose Scion files
        are src_ref) into dst. Returns True when every entry was moved."""
        all_moved = True
        for rel in self._runtime_entries(src, src_ref):
            if not self._recover_entry(name, src, dst, rel):
                all_moved = False
        return all_moved

    def _cleanup_scion_dir(self, path: str, ref: dict[str, Any]) -> bool:
        """Remove only Scion's recorded files/dirs from path. Returns True
        when path no longer exists afterwards."""
        if self._is_real_dir(path):
            try:
                self._remove_ours(path, ref)
            except OSError:
                pass
        return not os.path.lexists(path)

    def _settle_pending(self, recorded: dict[str, Any]) -> tuple[bool, dict[str, Any]]:
        """Finish, roll back, or discard intent records of interrupted
        installs, recovering carried runtime output from .<name>.tmp and
        preserving the previous install when an update was interrupted before
        the swap.

        Does NOT clear pending-claude.json itself: the caller must persist
        state-claude.json first when changed is True, and only then write
        remaining_pending so a crash between state save and pending clear
        cannot orphan an adopted install.

        Returns (changed, remaining_pending)."""
        pending = self._load_pending()
        if not pending:
            return False, {}
        changed = False
        remaining: dict[str, Any] = {}
        for name in sorted(pending):
            entry = pending[name]
            if not scion_harness.valid_agent_plugin_name(name):
                continue

            target = self.target(name)
            tmp = os.path.join(self.skills_dir, f".{name}.tmp")
            old = os.path.join(self.skills_dir, f".{name}.old")

            if entry.get("protected_leftovers"):
                if os.path.lexists(tmp) or os.path.lexists(old):
                    self._protected_leftovers.add(name)
                    remaining[name] = {"protected_leftovers": True}
                continue

            ref = entry.get("native_ref") if isinstance(entry.get("native_ref"), dict) else {}
            prev_entry = entry.get("previous") if isinstance(entry.get("previous"), dict) else None
            prev_ref = (
                prev_entry.get("native_ref")
                if prev_entry is not None and isinstance(prev_entry.get("native_ref"), dict)
                else None
            )
            new_valid = bool(self._recorded_files(ref).get(GENERATED_MANIFEST_REL))
            prev_valid = bool(prev_ref and self._recorded_files(prev_ref).get(GENERATED_MANIFEST_REL))
            if not new_valid and not prev_valid:
                continue

            # Case 1: update interrupted between os.rename(target, old) and
            # os.rename(tmp, target) — target is absent while tmp (and/or
            # old) holds Scion's directories and any carried runtime output.
            if prev_valid and prev_entry is not None and prev_ref is not None and not os.path.lexists(target):
                if new_valid and self._matches_ref(tmp, ref):
                    try:
                        os.rename(tmp, target)
                    except OSError as exc:
                        self.ctx.warn(f"agent plugin {name}: could not finish interrupted swap from {tmp}: {exc}")
                        remaining[name] = entry
                        self._protected_leftovers.add(name)
                        continue
                    if self._matches_ref(old, prev_ref):
                        recovered = self._recover_runtime_entries(name, old, prev_ref, target)
                        if not recovered:
                            self._protected_leftovers.add(name)
                            remaining[name] = entry
                        elif not self._cleanup_scion_dir(old, prev_ref):
                            self._protected_leftovers.add(name)
                            remaining[name] = (
                                entry if self._matches_ref(old, prev_ref) else {"protected_leftovers": True}
                            )
                    if self._adopt_record(recorded, name, entry, ref):
                        changed = True
                    continue
                if self._matches_ref(old, prev_ref):
                    try:
                        os.rename(old, target)
                    except OSError as exc:
                        self.ctx.warn(f"agent plugin {name}: could not restore interrupted swap from {old}: {exc}")
                        remaining[name] = entry
                        self._protected_leftovers.add(name)
                        continue
                    if self._adopt_record(recorded, name, prev_entry, prev_ref):
                        changed = True
                    continue

            # Case 2: update interrupted during the carry loop or before
            # os.rename(target, old) — tmp still exists (proving the final
            # rename never ran) and target still holds the previous install.
            if (
                prev_valid and prev_entry is not None and prev_ref is not None
                and new_valid and self._matches_ref(tmp, ref)
                and self._matches_ref(target, prev_ref)
            ):
                recovered = self._recover_runtime_entries(name, tmp, ref, target)
                if not recovered:
                    self._protected_leftovers.add(name)
                    remaining[name] = entry
                elif not self._cleanup_scion_dir(tmp, ref):
                    self._protected_leftovers.add(name)
                    remaining[name] = (
                        entry if self._matches_ref(tmp, ref) else {"protected_leftovers": True}
                    )
                if self._adopt_record(recorded, name, prev_entry, prev_ref):
                    changed = True
                continue

            # Case 3: the swap already landed (target carries new_ref), or
            # target still holds prev_ref after tmp was already cleaned up.
            target_is_new = new_valid and self._matches_ref(target, ref)
            target_is_prev = prev_valid and prev_ref is not None and self._matches_ref(target, prev_ref)
            if target_is_new and (not target_is_prev or self._prefers_new_ref(target, ref, prev_ref)):  # type: ignore[arg-type]
                if prev_valid and prev_ref is not None and self._matches_ref(old, prev_ref):
                    recovered = self._recover_runtime_entries(name, old, prev_ref, target)
                    if not recovered:
                        self._protected_leftovers.add(name)
                        remaining[name] = entry
                    elif not self._cleanup_scion_dir(old, prev_ref):
                        self._protected_leftovers.add(name)
                        remaining[name] = (
                            entry if self._matches_ref(old, prev_ref) else {"protected_leftovers": True}
                        )
                if self._adopt_record(recorded, name, entry, ref):
                    changed = True
                continue
            if target_is_prev and prev_entry is not None and prev_ref is not None:
                if self._adopt_record(recorded, name, prev_entry, prev_ref):
                    changed = True
                continue

            # Case 4: no proof the swap happened (e.g. fresh install killed
            # before rename, or a foreign directory appeared at target).
            # Remove only Scion's recorded files from tmp/old so any carried
            # runtime output is never deleted.
            kept_unrecorded = False
            if new_valid and self._matches_ref(tmp, ref):
                if not self._cleanup_scion_dir(tmp, ref):
                    self._protected_leftovers.add(name)
                    kept_unrecorded = True
                    self.ctx.warn(
                        f"agent plugin {name}: interrupted update left unrecorded files in {tmp}; kept in place"
                    )
            if prev_valid and prev_ref is not None and self._matches_ref(old, prev_ref):
                if not self._cleanup_scion_dir(old, prev_ref):
                    self._protected_leftovers.add(name)
                    kept_unrecorded = True
                    self.ctx.warn(
                        f"agent plugin {name}: interrupted update left unrecorded files in {old}; kept in place"
                    )
            if kept_unrecorded:
                remaining[name] = {"protected_leftovers": True}
        return changed, remaining

    def _recorded_plugins(self) -> dict[str, Any]:
        """The plugins recorded in the state file; {} when absent or
        unreadable (reconcile reports an unreadable file)."""
        path = self._state_path()
        try:
            if os.path.islink(path):
                return {}
            doc = scion_harness.load_json(path)
        except (OSError, ValueError):
            return {}
        if not isinstance(doc, dict) or doc.get("schema_version") != scion_harness.AGENT_PLUGINS_STATE_SCHEMA_VERSION:
            return {}
        plugins = doc.get("plugins")
        return plugins if isinstance(plugins, dict) else {}

    def target(self, name: str) -> str:
        return os.path.join(self.skills_dir, name)

    def data_dir(self, name: str) -> str:
        return os.path.join(self.data_root, name)

    @staticmethod
    def _recorded_files(ref: dict[str, Any]) -> dict[str, str]:
        files = ref.get("files")
        if not isinstance(files, dict):
            return {}
        return {k: v for k, v in files.items() if _safe_rel(k) and isinstance(v, str)}

    @staticmethod
    def _recorded_dirs(ref: dict[str, Any]) -> set[str]:
        dirs = ref.get("dirs")
        return {d for d in dirs if _safe_rel(d)} if isinstance(dirs, list) else set()

    def _is_real_dir(self, path: str) -> bool:
        return os.path.isdir(path) and not os.path.islink(path)

    # --- the ownership invariant ----------------------------------------

    def _markers(self, target: str, ref: dict[str, Any]) -> list[str]:
        """Co-tenant markers in an owned dir: a root SKILL.md of any type
        (Scion never installs one), or a .claude-plugin that is a symlink or
        whose plugin.json is not the generated one Scion wrote."""
        out: list[str] = []
        if os.path.lexists(os.path.join(target, ROOT_SKILL_FILE)):
            out.append(ROOT_SKILL_FILE)
        gen_dir = os.path.join(target, CLAUDE_PLUGIN_MANIFEST_DIR)
        gen_sha = self._recorded_files(ref).get(GENERATED_MANIFEST_REL)
        if os.path.islink(gen_dir):
            out.append(CLAUDE_PLUGIN_MANIFEST_DIR)
        elif os.path.lexists(os.path.join(target, GENERATED_MANIFEST_REL)) and \
                _sha256_rel(target, GENERATED_MANIFEST_REL) != gen_sha:
            out.append(GENERATED_MANIFEST_REL)
        return out

    def _runtime_entries(self, target: str, ref: dict[str, Any]) -> list[str]:
        """What an update must carry into the new copy: unrecorded entries
        (a whole unrecorded dir counts once) and recorded files whose
        content changed or that are no longer regular files."""
        files = self._recorded_files(ref)
        dirs = self._recorded_dirs(ref)
        found_files, found_dirs = _walk_entries(target)
        unrec_dirs = [d for d in found_dirs if d not in dirs]
        tops = [d for d in unrec_dirs if not any(d.startswith(u + os.sep) for u in unrec_dirs)]

        def under_top(rel: str) -> bool:
            return any(rel.startswith(t + os.sep) for t in tops)

        out = list(tops)
        for rel in found_files:
            if under_top(rel):
                continue
            if rel not in files or _sha256_rel(target, rel) != files[rel]:
                out.append(rel)
        return sorted(out)

    def _remove_ours(self, target: str, ref: dict[str, Any]) -> None:
        """Delete the recorded files whose content still matches, then the
        recorded dirs (deepest first) and the target itself when empty.
        Every operation is relative to an O_NOFOLLOW fd for the target: an
        entry below a symlinked or non-dir ancestor is skipped, a symlink is
        never followed, and unlink/rmdir act on the entry itself."""
        root_fd = _open_dir(target)
        if root_fd is None:
            return
        try:
            for rel, sha in sorted(self._recorded_files(ref).items()):
                parent = _open_parent(root_fd, rel)
                if parent is None:
                    continue
                pfd, name = parent
                try:
                    if _sha256_at(pfd, name) == sha:
                        os.unlink(name, dir_fd=pfd)
                finally:
                    os.close(pfd)
            dirs = sorted(self._recorded_dirs(ref), key=lambda d: d.count(os.sep), reverse=True)
            for rel in dirs:
                parent = _open_parent(root_fd, rel)
                if parent is None:
                    continue
                pfd, name = parent
                try:
                    os.rmdir(name, dir_fd=pfd)  # only an empty real dir; never a symlink
                except OSError:
                    pass
                finally:
                    os.close(pfd)
        finally:
            os.close(root_fd)
        try:
            if self._is_real_dir(target) and not os.listdir(target):
                os.rmdir(target)
        except OSError:
            pass

    def _hand_back(self, name: str, ref: dict[str, Any], why: str) -> None:
        """Remove only Scion's files from the plugin dir and leave the rest
        (the caller drops the record). Warns."""
        target = self.target(name)
        if self._is_real_dir(target):
            self._remove_ours(target, ref)
        left = " (the rest was left in place)" if os.path.lexists(target) else ""
        self.ctx.warn(f"agent plugin {name}: {why}; removed only the files Scion installed{left}")

    def release_stale(self) -> None:
        """Runs before reconcile_agent_plugins on every start (it acts even
        when reconcile later skips for an old CLI: it only ever protects
        co-tenant content, and the claude route makes no CLI call). Settles
        intent records (recovering carried runtime output and persisting the
        adopted state before clearing pending), sweeps leftover
        .<n>.tmp/.<n>.old dirs of owned plugins, then hands back every owned
        dir that Go flags as a skills_dir_conflict or that holds a co-tenant
        marker (see _markers): Scion's files are removed, the record is
        dropped, and a warning is given. Runtime output never triggers a
        hand-back."""
        if not self.index_ok:
            return  # an unreadable index: change nothing (reconcile warns)
        recorded = self._recorded_plugins()
        had_pending = os.path.lexists(self._pending_path())
        settled_changed, remaining_pending = self._settle_pending(recorded)
        if settled_changed:
            scion_harness.atomic_write_json(self._state_path(), {
                "schema_version": scion_harness.AGENT_PLUGINS_STATE_SCHEMA_VERSION,
                "harness": self.harness,
                "plugins": recorded,
            })
        if had_pending:
            self._save_pending(remaining_pending)
        self._sweep_leftovers(recorded)
        changed = False
        for name in sorted(recorded):
            rec = recorded[name]
            if not scion_harness.valid_agent_plugin_name(name) or not isinstance(rec, dict):
                continue
            ref = rec.get("native_ref") if isinstance(rec.get("native_ref"), dict) else {}
            target = self.target(name)
            if name in self.conflicts:
                why = f"a skill named {name} now shares its directory"
            elif not self._is_real_dir(target):
                continue  # gone: reconcile reinstalls or forgets it
            else:
                markers = self._markers(target, ref)
                if not markers:
                    continue
                why = f"{target} now also holds content Scion did not install ({', '.join(markers)})"
            try:
                self._hand_back(name, ref, why)
            except OSError as exc:
                self.ctx.warn(f"agent plugin {name}: cannot release {target}: {exc}")
                continue
            recorded.pop(name)
            self.owned.discard(name)
            self.refs.pop(name, None)
            self.digests.pop(name, None)
            self.versions.pop(name, None)
            changed = True
        if changed:
            scion_harness.atomic_write_json(self._state_path(), {
                "schema_version": scion_harness.AGENT_PLUGINS_STATE_SCHEMA_VERSION,
                "harness": self.harness,
                "plugins": recorded,
            })

    def _sweep_leftovers(self, recorded: dict[str, Any]) -> None:
        """Remove .<n>.tmp / .<n>.old (names only Scion creates) left by an
        interrupted install of an owned plugin, skipping any plugin whose
        leftover still holds unrecovered runtime output. Runs on every start
        after _settle_pending, so the fast path cleans up too (claude skips
        hidden skills-dir entries, so they never load)."""
        for name in sorted(set(recorded) | self.owned):
            if not scion_harness.valid_agent_plugin_name(name) or name in self._protected_leftovers:
                continue
            for leftover in (f".{name}.tmp", f".{name}.old"):
                path = os.path.join(self.skills_dir, leftover)
                if os.path.lexists(path):
                    try:
                        _remove_path(path)
                    except OSError as exc:
                        self.ctx.warn(f"agent plugin {name}: cannot remove leftover {path}: {exc}")

    # --- PluginInstaller --------------------------------------------------

    def detect_version(self) -> tuple[int, int, int] | None:
        if self._claude_version is None:
            proc = scion_harness.run_cli(
                ["claude", "--version"],
                timeout=self.cli_timeout(scion_harness.AGENT_PLUGIN_VERSION_TIMEOUT),
            )
            self._claude_version = (proc.stdout or "") if proc.returncode == 0 else ""
        return scion_harness.parse_semver(self._claude_version)

    def _current_ref(self, name: str) -> dict[str, Any]:
        if name in self.refs:
            return self.refs[name]
        rec = self._recorded_plugins().get(name)
        ref = rec.get("native_ref") if isinstance(rec, dict) else None
        return ref if isinstance(ref, dict) else {}

    def _set_intent(self, name: str, entry: dict[str, Any] | None) -> None:
        pending = self._load_pending()
        if entry is None:
            pending.pop(name, None)
        else:
            pending[name] = entry
        self._save_pending(pending)

    @staticmethod
    def _move_entry(src_root: str, dst_root: str, rel: str) -> None:
        """Rename src_root/rel to dst_root/rel without following a symlink
        in src_root below the root (fd-relative source), creating the
        destination's parent dirs inside dst_root (Scion's own dir)."""
        src_fd = _open_dir(src_root)
        if src_fd is None:
            raise OSError(f"{src_root} is not a real directory")
        try:
            parent = _open_parent(src_fd, rel)
            if parent is None:
                raise OSError(f"{rel}: a parent in {src_root} is not a real directory")
            spfd, sname = parent
            try:
                dst_parent = os.path.join(dst_root, os.path.dirname(rel))
                os.makedirs(dst_parent, exist_ok=True)
                dpfd = _open_dir(dst_parent)
                if dpfd is None:
                    raise OSError(f"{dst_parent} is not a real directory")
                try:
                    os.rename(sname, os.path.basename(rel), src_dir_fd=spfd, dst_dir_fd=dpfd)
                finally:
                    os.close(dpfd)
            finally:
                os.close(spfd)
        finally:
            os.close(src_fd)

    @staticmethod
    def _collides(root: str, rel: str) -> bool:
        """Whether rel cannot be placed in root: it exists there, or an
        ancestor exists as something other than a real dir."""
        if os.path.lexists(os.path.join(root, rel)):
            return True
        parts = rel.split(os.sep)[:-1]
        cur = root
        for part in parts:
            cur = os.path.join(cur, part)
            if os.path.lexists(cur) and not (os.path.isdir(cur) and not os.path.islink(cur)):
                return True
        return False

    def install(self, plugin: scion_harness.AgentPlugin, bundle_dir: str) -> dict[str, Any]:
        name = plugin.name
        target = self.target(name)
        # The reason is the whole message: reconcile reports it once.
        if plugin.skills_dir_conflict:
            raise scion_harness.PluginInstallError(
                f"plugin {name} not installed for claude: a skill named {name} is already installed in the skills dir")
        if os.path.lexists(target) and name not in self.owned:
            raise scion_harness.PluginInstallError(
                f"plugin {name} not installed for claude: {target} exists and was not installed by Scion")
        if os.path.islink(target):
            raise scion_harness.PluginInstallError(f"{target} is a symlink")
        if name in self._protected_leftovers:
            raise scion_harness.PluginInstallError(
                f"plugin {name} not installed for claude: leftover directory still holds unrecovered files")
        replacing = os.path.lexists(target)
        old_ref = self._current_ref(name) if replacing else {}
        old_intent = None
        if replacing:
            markers = self._markers(target, old_ref)
            if markers:
                # The last guard before an update (release_stale normally
                # handed such a dir back already).
                self._hand_back(name, old_ref,
                                f"{target} now also holds content Scion did not install ({', '.join(markers)})")
                self.owned.discard(name)
                self.refs.pop(name, None)
                self.digests.pop(name, None)
                self.versions.pop(name, None)
                self._set_intent(name, None)
                raise scion_harness.PluginInstallError(
                    f"plugin {name} not installed for claude: {target} holds content Scion did not install")
            # reconcile may already have dropped the old record (the update
            # path). Until this install is in place, an intent record keeps
            # the old install owned: a failure or crash leaves an intent the
            # next start adopts (the old generated manifest is the proof).
            old_intent = {
                "digest": self.digests.get(name),
                "version": self.versions.get(name, ""),
                "native_ref": old_ref,
            }
            self._set_intent(name, old_intent)

        _warn_invalid_mcp(self.ctx, plugin)
        data_dir = self.data_dir(name)
        manifest = build_claude_manifest(self.ctx, plugin, data_dir)

        tmp = os.path.join(self.skills_dir, f".{name}.tmp")
        old = os.path.join(self.skills_dir, f".{name}.old")
        carried: list[str] = []
        swapped = False

        def restore() -> None:
            """Undo a failed install: the original dir back in place, every
            carried entry back into it, then Scion's tmp dir removed."""
            if swapped:
                return
            if os.path.lexists(old) and not os.path.lexists(target):
                os.rename(old, target)
            for rel in reversed(carried):
                self._move_entry(tmp, target, rel)
            carried.clear()
            _remove_path(tmp)

        try:
            # PLUGIN_DATA (spec 9.1): created before launch, private to the
            # agent user, kept across updates and removals.
            if os.path.islink(data_dir):
                raise OSError(f"{data_dir} is a symlink")
            os.makedirs(data_dir, mode=0o700, exist_ok=True)
            os.chmod(data_dir, 0o700)  # not a symlink (checked above)
            os.makedirs(self.skills_dir, exist_ok=True)
            for leftover in (tmp, old):  # names only Scion uses
                _remove_path(leftover)
            shutil.copytree(plugin.staged_dir, tmp, symlinks=True)
            for rel in (*CLAUDE_STRIPPED_PATHS, CLAUDE_PLUGIN_MANIFEST_DIR):
                path = os.path.join(tmp, rel)
                if os.path.lexists(path):
                    _remove_path(path)
                    self.ctx.warn(f"agent plugin {name}: ignored claude-specific {rel} in bundle")
            root_skill = os.path.join(tmp, ROOT_SKILL_FILE)
            if os.path.lexists(root_skill):
                _remove_path(root_skill)
                self.ctx.warn(
                    f"agent plugin {name}: ignored root {ROOT_SKILL_FILE} in bundle "
                    "(Agent Plugins skills live under skills/)")
            gen = os.path.join(tmp, CLAUDE_PLUGIN_MANIFEST_DIR)
            os.makedirs(gen)
            scion_harness.atomic_write_json(os.path.join(gen, AGENT_PLUGIN_MANIFEST), manifest)
            # Record what Scion writes. Go never stages a symlink; drop any
            # so every recorded entry is a regular file or a dir.
            files, dirs = _walk_entries(tmp)
            recorded: dict[str, str] = {}
            for rel in files:
                sha = _sha256_rel(tmp, rel)
                if sha is None:
                    _remove_path(os.path.join(tmp, rel))
                    continue
                recorded[rel] = sha
            ref = {"path": target, "files": recorded, "dirs": dirs}
            new_intent: dict[str, Any] = {
                "digest": plugin.digest,
                "version": plugin.version,
                "native_ref": ref,
            }
            if replacing:
                # Carry runtime output and edits into the new copy; never
                # delete them. A path the new version also uses blocks the
                # update (the old version stays installed and owned).
                runtime = self._runtime_entries(target, old_ref)
                blocked = [rel for rel in runtime if self._collides(tmp, rel)]
                if blocked:
                    shown = ", ".join(blocked[:3]) + (", …" if len(blocked) > 3 else "")
                    _remove_path(tmp)
                    raise scion_harness.PluginInstallError(
                        f"plugin {name} not updated for claude: {target} holds files Scion did not write "
                        f"at paths the new version uses ({shown}); move them away to update")
                # Record the new intent WITH the previous install's record
                # before moving any runtime output into tmp: a kill during
                # the carry loop or between the two renames lets the next
                # start's _settle_pending recover carried entries from tmp
                # and keep ownership of either the old or new install.
                new_intent["previous"] = old_intent
                self._set_intent(name, new_intent)
                for rel in runtime:
                    self._move_entry(target, tmp, rel)
                    carried.append(rel)
            else:
                # Intent record for the fresh copy: if the process dies after
                # the swap but before reconcile saves the state, the next
                # start adopts it (see _settle_pending).
                self._set_intent(name, new_intent)
            # Atomic swap: old aside, tmp into place.
            if replacing:
                os.rename(target, old)
            os.rename(tmp, target)
            swapped = True
        except (OSError, scion_harness.PluginInstallError) as exc:
            restored = True
            try:
                restore()
            except OSError as rexc:
                restored = False
                self.ctx.warn(f"agent plugin {name}: could not fully undo the failed install: {rexc}")
            if restored:
                try:
                    self._set_intent(name, old_intent)  # keep the old install owned, or forget
                except OSError:
                    pass
            if isinstance(exc, scion_harness.PluginInstallError):
                raise
            raise scion_harness.PluginInstallError(f"cannot write {target}: {exc}") from None
        if replacing:
            # The old copy now holds only Scion's recorded files (everything
            # else was carried): remove those; anything left is reported and
            # the next start sweeps it.
            try:
                self._remove_ours(old, old_ref)
            except OSError:
                pass
            if os.path.lexists(old):
                self.ctx.warn(f"agent plugin {name}: could not fully remove the previous copy {old}")
        self.owned.add(name)
        self.refs[name] = ref
        self.digests[name] = plugin.digest
        self.versions[name] = plugin.version
        return ref

    def uninstall(self, name: str, native_ref: dict[str, Any]) -> None:
        """Remove the plugin: delete only recorded files whose content still
        matches, then recorded dirs that end up empty. Anything else
        (runtime output, a user's files) stays in the dir, which no longer
        has a manifest, so Claude does not load it. data/<name> is kept
        (spec 9.1 makes deletion optional). Success is judged by the result:
        Scion's generated manifest must be gone.

        A plugin that is still desired is being updated (reconcile removes
        the previous version first): nothing is removed here; an intent
        record preserves ownership across the gap between reconcile's state
        save and install(), which replaces the dir in place and carries its
        runtime output over."""
        if name in self._protected_leftovers:
            raise scion_harness.PluginInstallError(
                f"plugin {name} not uninstalled for claude: leftover directory still holds unrecovered files")
        if name in self.desired and name in self.owned:
            if isinstance(native_ref, dict) and self._recorded_files(native_ref).get(GENERATED_MANIFEST_REL):
                self._set_intent(name, {
                    "digest": self.digests.get(name),
                    "version": self.versions.get(name, ""),
                    "native_ref": native_ref,
                })
            return
        target = self.target(name)
        if self._is_real_dir(target):
            try:
                self._remove_ours(target, native_ref)
            except OSError as exc:
                raise scion_harness.PluginInstallError(f"cannot remove {target}: {exc}") from None
            gen_sha = self._recorded_files(native_ref).get(GENERATED_MANIFEST_REL)
            if gen_sha and _sha256_rel(target, GENERATED_MANIFEST_REL) == gen_sha:
                raise scion_harness.PluginInstallError(f"{target} is still present")
            if os.path.lexists(target):
                self.ctx.info(f"agent plugin {name}: removed; files Scion did not write remain in {target}")
        self.owned.discard(name)
        self.refs.pop(name, None)

    def is_present(self, name: str, native_ref: dict[str, Any]) -> bool:
        """Claude registers a skills-dir plugin by its generated manifest,
        and the Go skills-dir skips (design 2.7) rely on the root
        plugin.json: both must be the ones Scion wrote (recorded sha), at the
        current skills dir, with the data dir in place (spec 9.1: created
        before launch). A plugin now in conflict with a skill is reported
        missing."""
        if name in self.conflicts:
            return False
        path = native_ref.get("path")
        if isinstance(path, str) and path and os.path.normpath(path) != os.path.normpath(self.target(name)):
            return False
        files = self._recorded_files(native_ref)
        gen_sha = files.get(GENERATED_MANIFEST_REL)
        root_sha = files.get(AGENT_PLUGIN_MANIFEST)
        target = self.target(name)
        return (
            bool(gen_sha) and bool(root_sha) and self._is_real_dir(target)
            and _sha256_rel(target, GENERATED_MANIFEST_REL) == gen_sha
            and _sha256_rel(target, AGENT_PLUGIN_MANIFEST) == root_sha
            and self._is_real_dir(self.data_dir(name))
        )


def provision(ctx: scion_harness.ProvisionContext) -> None:
    auth = ctx.select_auth(AUTH)

    try:
        claude_version = _update_project_paths(ctx)
    except OSError as exc:
        raise scion_harness.ProvisionError(f"failed to update project paths: {exc}") from exc

    if auth.method == "api-key" and auth.env_key:
        api_key_value = ctx.read_secret(auth.env_key)
        if api_key_value:
            try:
                _apply_api_key_approval(ctx, api_key_value)
            except OSError as exc:
                ctx.warn(f"failed to write API key approval: {exc}")

    env = _build_env_overlay(ctx, auth)
    tel = scion_harness.resolve_native_telemetry(ctx)
    config = tel.config
    enabled = tel.enabled
    loopback_only = tel.loopback_only
    source_env = tel.source_env
    cloud = config.get("cloud") if isinstance(config, dict) else None
    configured_provider = cloud.get("provider", "") if isinstance(cloud, dict) else ""
    staged_provider = source_env.get("SCION_TELEMETRY_CLOUD_PROVIDER", "")
    if enabled and configured_provider and staged_provider and configured_provider != staged_provider:
        raise scion_harness.ProvisionError("conflicting telemetry cloud provider")
    provider = staged_provider or configured_provider
    if enabled and not provider and not loopback_only:
        # The receiver can infer GCP from credentials even when provider is
        # absent. A credential path is only a reason to stop, not a selector.
        has_credentials = bool(source_env.get("SCION_OTEL_GCP_CREDENTIALS")) or os.path.isfile(
            os.path.join(ctx.home, ".scion", "telemetry-gcp-credentials.json")
        )
        generic_endpoint = (cloud.get("endpoint") if isinstance(cloud, dict) else None) or source_env.get("SCION_OTEL_ENDPOINT")
        if has_credentials or not generic_endpoint:
            raise scion_harness.ProvisionError("explicit telemetry cloud provider required")
    port = str(source_env.get("SCION_OTEL_GRPC_PORT") or "4317")
    if not port.isdecimal() or not 1 <= int(port) <= 65535:
        raise scion_harness.ProvisionError("invalid local telemetry gRPC port")
    env.update({
        "SCION_NATIVE_TELEMETRY_POLICY": tel.policy,
        "CLAUDE_CODE_ENABLE_TELEMETRY": "1" if enabled else "0",
        "OTEL_METRICS_EXPORTER": "otlp" if enabled and not loopback_only and provider != "gcp" else "none",
        "OTEL_LOGS_EXPORTER": "otlp" if enabled else "none",
        "OTEL_TRACES_EXPORTER": "none",
        "OTEL_EXPORTER_OTLP_ENDPOINT": f"http://127.0.0.1:{port}",
        "OTEL_EXPORTER_OTLP_METRICS_ENDPOINT": f"http://127.0.0.1:{port}",
        "OTEL_EXPORTER_OTLP_LOGS_ENDPOINT": f"http://127.0.0.1:{port}",
        "OTEL_EXPORTER_OTLP_PROTOCOL": "grpc",
    })
    if enabled:
        # Claude's usage (gen_ai.api.calls / scion.usage.tokens) is derived by
        # sciontool's receiver from the native api_request/api_error log
        # events (ptone/scion#2053 phase 1). This is narrow to usage only
        # (D4): tool, session and turn hook telemetry are unaffected, and
        # unset here means no usage is published at all (D10).
        env["SCION_USAGE_SOURCE"] = "native"
    model = _apply_model(ctx, env, claude_version=claude_version)
    effort = _apply_effort(ctx, env)
    extra: dict[str, Any] | None = None
    if auth.method == "vertex-ai":
        extra = {"vertex_ai": True}
    elif auth.method == "bedrock":
        extra = {"bedrock": True}
    ctx.write_outputs(auth, env=env, extra=extra)
    ctx.info(f"method={auth.method} model={model} effort={effort or '<claude default>'}")

    claude_json_path = scion_harness.expand_path(CLAUDE_JSON_FILE)
    mcp_mapping = dict(CLAUDE_MCP_MAPPING)
    mcp_mapping["global_config_file"] = claude_json_path
    mcp_mapping["project_config_file"] = claude_json_path
    mcp_mapping["project_config_path"] = f"projects.{ctx.workspace}.mcpServers"
    oauth_snapshots = _snapshot_claude_mcp_oauth(claude_json_path, ctx.workspace)
    try:
        count = scion_harness.apply_mcp_servers_simple(ctx.bundle_dir, mcp_mapping, ctx.workspace)
        if count > 0 and oauth_snapshots:
            _restore_claude_mcp_oauth(claude_json_path, ctx.workspace, oauth_snapshots)
    except (OSError, ValueError) as exc:
        ctx.warn(f"mcp merge failed: {exc}")
        count = 0
    if count > 0:
        ctx.info(f"applied {count} mcp server(s)")

    harness_cfg = ctx.harness_config
    instructions_file = str(harness_cfg.get("instructions_file") or ".claude/CLAUDE.md")
    scion_harness.project_instructions(
        ctx,
        instructions_file,
        system_prompt_mode="none",
    )

    # Last (design 2.1): install Agent Plugins into the skills dir.
    try:
        installer = ClaudePluginInstaller(ctx, claude_version=claude_version)
        installer.release_stale()
    except Exception as exc:  # noqa: BLE001 - never fail provisioning for plugins
        ctx.warn(f"agent plugins: reconcile failed: {exc}")
        return
    scion_harness.reconcile_agent_plugins(ctx, installer)


if __name__ == "__main__":
    scion_harness.run("claude", provision)
