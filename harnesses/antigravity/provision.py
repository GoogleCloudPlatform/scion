#!/usr/bin/env python3
"""Antigravity container-side provisioner.

Runs inside the agent container during the pre-start lifecycle hook, invoked
by `sciontool harness provision --manifest ...`. Responsibilities:

  1. Resolve auth from staged candidates (GEMINI_API_KEY or GOOGLE_API_KEY).
  2. Copy staged instructions to GEMINI.md (AGY's native instructions file).
  3. Generate .agents/hooks.json wiring AGY hook events to sciontool.
  4. Write outputs/env.json and outputs/resolved-auth.json.

Stdlib-only — no external dependencies (beyond the staged scion_harness lib).
"""

from __future__ import annotations

import json
import os
import shlex
import shutil
import stat
import subprocess
import sys
from typing import Any, NamedTuple

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))

import scion_harness

assert scion_harness.INTERFACE_VERSION >= 3, (
    f"scion_harness INTERFACE_VERSION {scion_harness.INTERFACE_VERSION} < 3"
)

PROVISION_VERSION = "2026-07-09T01:00:00Z"

DEFAULT_MODEL_ALIAS = "medium"
# Last-resort fallback only when harness_config.model_aliases is missing or
# omits DEFAULT_MODEL_ALIAS.
FLASH_MODEL = "Gemini 3.8 Flash (Medium)"
# Effort suffixes accepted on agy model IDs. Bundled size aliases normally
# arrive suffix-free (paired with model-alias-thinking-levels.yaml), so this
# strip is a no-op for them, but it remains necessary for explicit concrete
# suffixed IDs (e.g. --model gemini-4-neon-medium --thinking-level 10),
# customized harness configs with suffixed aliases, and pre-sync hub records
# so --model and --effort never trigger agy's conflict error.
_EFFORT_SUFFIXES = ("-low", "-medium", "-high", "-xhigh", "-max")
# Model families known to accept `agy --effort xhigh` (ptone/scion#10713).
# Any other or unknown model falls back to _XHIGH_FALLBACK_TIER so `agy`
# never rejects the invocation. Matched case-insensitively against the
# effort-suffix-stripped model ID (exact family or `<family>-...`).
_XHIGH_SUPPORTED_MODEL_FAMILIES = (
    "gemini-4-neon",
    "gemini-4-hydrogen",
)
_XHIGH_FALLBACK_TIER = "high"


AGY_MCP_MAPPING: dict[str, Any] = {
    "global_config_file": ".gemini/config/mcp_config.json",
    "global_config_path": "mcpServers",
    "transport_field": "type",
    "transport_map": {
        "stdio": "stdio",
        "sse": "sse",
        "streamable-http": "streamable-http",
    },
}

AGY_MIN_VERTEX_VERSION = (1, 1, 10)
# Cold page-in of `agy --version` on contended nodes or after a VM stop/start
# can exceed 5s; 15s leaves half of the 30s provisioner budget (config.yaml)
# for the rest of provisioning.
AGY_VERSION_PROBE_TIMEOUT = 15
# Fail-closed when the version probe times out. Flip to False to warn and
# continue (fail-open) on timeout.
AGY_VERSION_FAIL_CLOSED_ON_TIMEOUT = True
_PROBE_OUTPUT_LIMIT = 120


class _AgyVersionProbe(NamedTuple):
    version: tuple[int, ...] | None
    status: str  # "ok", "timeout", "not_installed", "unparseable"
    detail: str


def _truncate_single_line(text: str, limit: int = _PROBE_OUTPUT_LIMIT) -> str:
    collapsed = " ".join(text.split())
    if len(collapsed) > limit:
        return collapsed[:limit] + "..."
    return collapsed


def _probe_agy_version(
    timeout: float = AGY_VERSION_PROBE_TIMEOUT,
) -> _AgyVersionProbe:
    """Probe the installed AGY CLI version and classify any failure.

    Logs failure reasons to stderr without emitting environment or secrets.
    """
    try:
        proc = subprocess.run(
            ["agy", "--version"],
            stdin=subprocess.DEVNULL,
            capture_output=True,
            text=True,
            errors="replace",
            timeout=timeout,
        )
    except subprocess.TimeoutExpired as exc:
        detail = f"agy version probe timed out after {timeout:g}s"
        print(
            f"antigravity provision: warning: {detail} ({type(exc).__name__})",
            file=sys.stderr,
        )
        return _AgyVersionProbe(None, "timeout", detail)
    except FileNotFoundError as exc:
        detail = "agy binary not found (not installed)"
        print(
            f"antigravity provision: warning: {detail} ({type(exc).__name__}: {exc})",
            file=sys.stderr,
        )
        return _AgyVersionProbe(None, "not_installed", detail)
    except (OSError, subprocess.SubprocessError) as exc:
        detail = f"agy could not be executed ({type(exc).__name__}: {exc})"
        print(
            f"antigravity provision: warning: {detail}",
            file=sys.stderr,
        )
        return _AgyVersionProbe(None, "not_installed", detail)

    if proc.returncode != 0:
        err_excerpt = _truncate_single_line(proc.stderr or "")
        suffix = f": {err_excerpt}" if err_excerpt else ""
        detail = f"agy --version failed with exit code {proc.returncode}{suffix}"
        print(
            f"antigravity provision: warning: {detail}",
            file=sys.stderr,
        )
        return _AgyVersionProbe(None, "not_installed", detail)

    out = (proc.stdout or "").strip()
    version = scion_harness.parse_semver(out)
    if version is None:
        excerpt = _truncate_single_line(out)
        if excerpt:
            detail = f"agy --version returned unparseable version output: {excerpt!r}"
        else:
            detail = "agy --version returned empty version output"
        print(
            f"antigravity provision: warning: {detail}",
            file=sys.stderr,
        )
        return _AgyVersionProbe(None, "unparseable", detail)

    return _AgyVersionProbe(version, "ok", "")


def _strip_effort_suffix(model: str) -> str:
    """Strip a trailing AGY effort suffix so --model and --effort do not conflict.

    Preserves the input unchanged if stripping would leave an empty base.
    """
    for suffix in _EFFORT_SUFFIXES:
        if model.endswith(suffix) and len(model) > len(suffix):
            return model[: -len(suffix)]
    return model


def _supports_xhigh(model: str) -> bool:
    """Return True if *model* belongs to a family that accepts `--effort xhigh`."""
    normalized = _strip_effort_suffix(model.strip()).lower()
    if not normalized:
        return False
    return any(
        normalized == family or normalized.startswith(f"{family}-")
        for family in _XHIGH_SUPPORTED_MODEL_FAMILIES
    )


def _resolve_effort_for_model(thinking_tier: str | None, model: str) -> str | None:
    """Clamp `xhigh` to `high` for models that do not support `xhigh`."""
    if thinking_tier == "xhigh" and not _supports_xhigh(model):
        return _XHIGH_FALLBACK_TIER
    return thinking_tier


def _resolve_model(ctx: scion_harness.ProvisionContext) -> str:
    """Resolve the effective AGY model name.

    Precedence:
      1. SCION_MODEL (the broker-resolved value), via
         scion_harness.resolve_model(ctx) — normalized here, at provision
         time, through this harness's config.yaml model_aliases.
      2. harness_config.model, normalized through the same alias table via
         scion_harness.normalize_model_alias(), rather than passed raw. A
         tier such as "medium" set directly on harness_config (e.g. by an
         older template or an explicit override) is resolved the same way
         SCION_MODEL would be, instead of reaching agy unresolved.
      3. harness_config.model_aliases["medium"] (the default tier alias from
         config.yaml, so updating the alias table changes the default with no
         code change).
      4. FLASH_MODEL (last-resort fallback when model_aliases is missing or
         omits "medium").
    """
    resolved = scion_harness.resolve_model(ctx)
    if resolved:
        return resolved
    configured = scion_harness.normalize_model_alias(
        str(ctx.harness_config.get("model") or ""), ctx.harness_config
    )
    if configured:
        return configured
    aliases = (
        ctx.harness_config.get("model_aliases")
        if isinstance(ctx.harness_config, dict)
        else None
    )
    if isinstance(aliases, dict):
        default_model = str(aliases.get(DEFAULT_MODEL_ALIAS) or "").strip()
        if default_model:
            return default_model
    return FLASH_MODEL


ANTIGRAVITY_AUTH = scion_harness.AuthSpec(
    "antigravity",
    [
        scion_harness.env_method(
            "vertex-ai",
            all_of=["GOOGLE_CLOUD_PROJECT"],
            any_of=["GOOGLE_CLOUD_LOCATION", "GOOGLE_CLOUD_REGION"],
            env_fallback=True,
            hint="set GOOGLE_CLOUD_PROJECT and GOOGLE_CLOUD_LOCATION with gcloud-adc",
        ),
        scion_harness.env_method(
            "oauth-token",
            any_of=["AGY_TOKEN"],
            env_fallback=True,
            hint="set AGY_TOKEN",
        ),
        scion_harness.env_method(
            "api-key",
            any_of=["GEMINI_API_KEY", "GOOGLE_API_KEY"],
            hint="set GEMINI_API_KEY or GOOGLE_API_KEY",
        ),
    ],
    fallback_to_none_on_error=True,
)


def _has_disk_oauth_token(ctx: scion_harness.ProvisionContext) -> bool:
    """Check if a bind-mounted antigravity-oauth-token exists on disk."""
    path = os.path.join(
        ctx.home, ".gemini", "antigravity-cli", "antigravity-oauth-token"
    )
    return os.path.isfile(path)


# ---------------------------------------------------------------------------
# Telemetry – native OTel export
# ---------------------------------------------------------------------------
#
# Antigravity's native OTel export (agy >= 1.5.31) always targets sciontool's
# local OTLP/HTTP receiver (port 4318, http/protobuf, uncompressed).
# ANTIGRAVITY_OTEL_ENABLED=true is required to activate export, and
# ANTIGRAVITY_OTEL_* takes precedence over standard OTEL_* env vars.
# Setting ANTIGRAVITY_OTEL_EXPORTER_OTLP_PROTOCOL=http/protobuf and
# ANTIGRAVITY_OTEL_EXPORTER_OTLP_COMPRESSION=none explicitly guards against
# inherited OTEL_* settings that sciontool's receiver rejects.
# In metering/loopback-only mode, ANTIGRAVITY_OTEL_TRACES_EXPORTER=none avoids
# ~30 language-server startup spans per CLI invocation while keeping
# antigravity.gen_ai.usage log export active.

_DEFAULT_OTEL_HTTP_PORT = "4318"
_DEFAULT_OTEL_PROTOCOL = "http/protobuf"


def _resolve_otel_endpoint(env: dict[str, str] | None) -> str:
    """Resolve the OTLP/HTTP endpoint Antigravity's native exporter targets.

    Always the local sciontool receiver, unless SCION_ANTIGRAVITY_OTEL_ENDPOINT
    is set (local-debugging escape hatch only; bypasses sciontool's redaction
    and identity stamping). The generic SCION_OTEL_ENDPOINT and
    telemetry.cloud.endpoint are deliberately not honored here.
    """
    env = env or {}
    override = (
        env.get("SCION_ANTIGRAVITY_OTEL_ENDPOINT")
        or os.environ.get("SCION_ANTIGRAVITY_OTEL_ENDPOINT")
        or ""
    ).strip()
    if override:
        return override
    port = str(
        env.get("SCION_OTEL_HTTP_PORT")
        or os.environ.get("SCION_OTEL_HTTP_PORT")
        or _DEFAULT_OTEL_HTTP_PORT
    )
    if not port.isdecimal() or not 1 <= int(port) <= 65535:
        raise scion_harness.ProvisionError("invalid local telemetry HTTP port")
    return f"http://127.0.0.1:{port}"


def _resolve_otel_protocol(env: dict[str, str] | None) -> str:
    """Resolve the OTLP protocol (http/protobuf unless debug-overridden)."""
    env = env or {}
    override = (
        env.get("SCION_ANTIGRAVITY_OTEL_PROTOCOL")
        or os.environ.get("SCION_ANTIGRAVITY_OTEL_PROTOCOL")
        or ""
    ).strip()
    if override:
        return override
    return _DEFAULT_OTEL_PROTOCOL


def _build_telemetry_env(
    env: dict[str, str] | None,
    *,
    loopback_only: bool = False,
) -> dict[str, str]:
    """Build env vars that direct Antigravity's native OTel emitter to sciontool."""
    endpoint = _resolve_otel_endpoint(env)
    protocol = _resolve_otel_protocol(env)
    traces_exporter = "none" if loopback_only else "otlp"
    otel_env = {
        "ANTIGRAVITY_OTEL_ENABLED": "true",
        "ANTIGRAVITY_OTEL_LOGS_EXPORTER": "otlp",
        "ANTIGRAVITY_OTEL_TRACES_EXPORTER": traces_exporter,
        "ANTIGRAVITY_OTEL_EXPORTER_OTLP_ENDPOINT": endpoint,
        "ANTIGRAVITY_OTEL_EXPORTER_OTLP_PROTOCOL": protocol,
        "ANTIGRAVITY_OTEL_EXPORTER_OTLP_COMPRESSION": "none",
        "OTEL_EXPORTER_OTLP_ENDPOINT": endpoint,
        "OTEL_EXPORTER_OTLP_PROTOCOL": protocol,
        "OTEL_EXPORTER_OTLP_COMPRESSION": "none",
        "OTEL_LOGS_EXPORTER": "otlp",
        "OTEL_TRACES_EXPORTER": traces_exporter,
    }
    return otel_env


def _resolve_location(ctx: scion_harness.ProvisionContext) -> str:
    """Return the Vertex AI location: GOOGLE_CLOUD_LOCATION, else
    GOOGLE_CLOUD_REGION, warning when both are set and differ
    (ptone/scion#4719). Antigravity does not read CLOUD_ML_REGION."""
    _, location = scion_harness.resolve_vertex_location(
        lambda k: ctx.read_secret(k, env_fallback=True),
        warn_fn=ctx.warn,
        include_ml_region=False,
    )
    return location


def provision(ctx: scion_harness.ProvisionContext) -> None:
    ctx.info(
        f"version={PROVISION_VERSION} "
        f"home={ctx.home} uid={os.getuid()} gid={os.getgid()}"
    )

    # Explicit "none" is valid for antigravity (file-only or no-auth setups).
    if ctx.explicit_type == "none":
        resolved = scion_harness.ResolvedAuth(method="none")
    else:
        # Disk-path probe: bind-mounted antigravity-oauth-token must count
        # toward token detection even when AGY_TOKEN is not staged as a
        # candidate. Check before select_auth so we can override "none".
        has_disk_token = _has_disk_oauth_token(ctx)

        try:
            resolved = ctx.select_auth(ANTIGRAVITY_AUTH)
        except scion_harness.ProvisionError:
            # config.yaml declares oauth-token as a file (AGY_TOKEN projected
            # to the antigravity-oauth-token path). select_auth checks only
            # the AGY_TOKEN env route, so an explicit oauth-token with only
            # the file present is accepted here rather than rejected.
            if ctx.explicit_type == "oauth-token" and has_disk_token:
                ctx.info("detected bind-mounted antigravity-oauth-token; using oauth-token auth")
                resolved = scion_harness.ResolvedAuth(method="oauth-token")
            elif ctx.explicit_type:
                raise
            else:
                resolved = scion_harness.ResolvedAuth(method="none")

        if resolved.method == "none" and has_disk_token:
            ctx.info("detected bind-mounted antigravity-oauth-token; using oauth-token auth")
            resolved = scion_harness.ResolvedAuth(method="oauth-token")

    method = resolved.method

    has_token = False
    is_adc = False
    env_overlay: dict[str, str] = {}

    # --- Telemetry: inject native OTel env vars when enabled ----------------
    tel = scion_harness.resolve_native_telemetry(ctx)
    tel_source_env = tel.source_env or None

    if tel.enabled:
        otel_env = _build_telemetry_env(tel_source_env, loopback_only=tel.loopback_only)
        env_overlay.update(otel_env)
        ctx.info(f"telemetry: injected {len(otel_env)} OTel env var(s)")
    # SCION_NATIVE_TELEMETRY_POLICY lets the env guard (hooks/envoverlay.go)
    # protect the ANTIGRAVITY_OTEL_* and OTEL_* vars above from being
    # overridden at runtime.
    env_overlay["SCION_NATIVE_TELEMETRY_POLICY"] = tel.policy
    if tel.enabled:
        # Antigravity's usage (gen_ai.api.calls / scion.usage.tokens) is
        # derived by sciontool's receiver from native antigravity.gen_ai.usage
        # OTLP log events (agy >= 1.5.31).
        env_overlay["SCION_USAGE_SOURCE"] = "native"
    # --- end telemetry ----------------------------------------------------

    if method == "vertex-ai":
        # vertex-ai is now the ADC path: validate version and wire ADC environment.
        probe = _probe_agy_version()
        min_ver_str = scion_harness.format_semver(AGY_MIN_VERTEX_VERSION)
        if probe.version is not None:
            if probe.version < AGY_MIN_VERTEX_VERSION:
                ver_str = ".".join(str(v) for v in probe.version)
                raise scion_harness.ProvisionError(
                    f"vertex-ai auth requires AGY CLI >= {min_ver_str}, found {ver_str}"
                )
        elif probe.status == "timeout" and not AGY_VERSION_FAIL_CLOSED_ON_TIMEOUT:
            ctx.warn(
                f"{probe.detail}; continuing with vertex-ai auth (fail-open on timeout)"
            )
        else:
            raise scion_harness.ProvisionError(
                f"vertex-ai auth requires AGY CLI >= {min_ver_str}: {probe.detail}"
            )
        is_adc = True
        env_overlay["AGY_ADC_AUTH"] = "true"

        # Resolve GOOGLE_APPLICATION_CREDENTIALS from staged file secret or env.
        gac_path = ctx.file_secret_files.get("gcloud-adc")
        if gac_path:
            env_overlay["GOOGLE_APPLICATION_CREDENTIALS"] = scion_harness.expand_path(gac_path)
        else:
            gac_env = os.environ.get("GOOGLE_APPLICATION_CREDENTIALS", "")
            if gac_env:
                env_overlay["GOOGLE_APPLICATION_CREDENTIALS"] = gac_env

        # Resolve GCP project/location.
        project = ctx.read_secret("GOOGLE_CLOUD_PROJECT", env_fallback=True)
        if project:
            env_overlay["GOOGLE_CLOUD_PROJECT"] = project
        location = _resolve_location(ctx)
        if location:
            env_overlay["GOOGLE_CLOUD_LOCATION"] = location

        ver_display = (
            ".".join(str(v) for v in probe.version)
            if probe.version is not None
            else "unknown (probe timed out)"
        )
        ctx.info(f"vertex-ai ADC auth: AGY version {ver_display}")

    elif method == "api-key":
        api_key_name = resolved.env_key or "GEMINI_API_KEY"
        # Validate key exists and is non-empty; overlay uses shell interpolation.
        if not ctx.read_secret(api_key_name, env_fallback=True):
            raise scion_harness.ProvisionError(f"{api_key_name} secret is empty")
        env_overlay[api_key_name] = f"${{{api_key_name}}}"
        ctx.info(f"api-key auth: {api_key_name} configured")

    elif method == "oauth-token":
        token_raw = _read_agy_token(ctx)
        if not token_raw:
            oauth_token_path = os.path.join(
                ctx.home, ".gemini", "antigravity-cli", "antigravity-oauth-token"
            )
            try:
                with open(oauth_token_path, "r", encoding="utf-8") as f:
                    token_raw = f.read().rstrip("\r\n")
                if token_raw:
                    ctx.info(
                        f"read AGY_TOKEN from bind-mounted path {oauth_token_path}"
                    )
            except OSError:
                pass
        if not token_raw:
            raise scion_harness.ProvisionError("AGY_TOKEN secret is empty")
        try:
            token_obj = json.loads(token_raw)
        except json.JSONDecodeError as exc:
            raise scion_harness.ProvisionError(
                f"AGY_TOKEN is not valid JSON: {exc}"
            )
        has_refresh = (
            "refresh_token" in token_obj
            or (
                isinstance(token_obj.get("token"), dict)
                and "refresh_token" in token_obj["token"]
            )
        )
        if not isinstance(token_obj, dict) or not has_refresh:
            raise scion_harness.ProvisionError(
                "AGY_TOKEN must contain refresh_token"
            )
        has_token = True

    # vertex-ai is enterprise/GCP mode. oauth-token is also enterprise when
    # GOOGLE_CLOUD_PROJECT is present (wrapper script handles GCP settings).
    # Use ctx.read_secret so staged secrets are checked, not just os.environ.
    project = ctx.read_secret("GOOGLE_CLOUD_PROJECT", env_fallback=True)
    is_enterprise = method == "vertex-ai" or (
        method == "oauth-token" and bool(project)
    )
    if is_enterprise and method == "oauth-token":
        if project:
            env_overlay["GOOGLE_CLOUD_PROJECT"] = project
        location = _resolve_location(ctx)
        if location:
            env_overlay["GOOGLE_CLOUD_LOCATION"] = location

    instructions_file = ctx.harness_config.get("instructions_file") or "GEMINI.md"
    model = _resolve_model(ctx)
    # The level -> --effort tier table lives in config.yaml's `thinking:`
    # block; resolve_thinking owns the parse, clamp and logging. None means
    # no --effort flag, so AGY's own default applies.
    harness_cfg = ctx.harness_config if isinstance(ctx.harness_config, dict) else {}
    thinking_requested = bool(os.environ.get(scion_harness.THINKING_LEVEL_ENV, "").strip())
    if thinking_requested and not harness_cfg.get("thinking"):
        # Only when a level was asked for: with no level, no --effort is the
        # intended outcome, so a missing block changes nothing worth a warning.
        ctx.warn(
            "config.yaml has no thinking block; --effort not passed "
            "(update the harness-config)"
        )
    thinking_tier = scion_harness.resolve_thinking(ctx)
    effective_model = _strip_effort_suffix(model) if thinking_tier else model
    effective_tier = _resolve_effort_for_model(thinking_tier, effective_model)
    if thinking_tier and effective_tier != thinking_tier:
        ctx.info(
            f"model={effective_model} does not support effort={thinking_tier}; "
            f"falling back to {effective_tier}"
        )
    ctx.info(f"model={effective_model} tier={effective_tier or '<agy default>'}")

    _generate_wrapper_script(
        ctx.home, has_token, is_enterprise, is_adc=is_adc,
        model=effective_model, thinking_tier=thinking_tier,
        secrets_dir=scion_harness.harness_dir_override(scion_harness.HARNESS_SECRETS_DIR_ENV),
    )
    ctx.write_outputs(resolved, env=env_overlay)
    _copy_instructions(ctx.bundle_dir, ctx.home, instructions_file)
    _generate_hooks_json(ctx.home)
    _prestage_onboarding(
        ctx.home, enterprise=is_enterprise,
        thinking_tier=effective_tier, auth_method=method,
    )

    _apply_mcp(ctx)

    ctx.info(f"method={method}")


def _read_agy_token(ctx: scion_harness.ProvisionContext) -> str:
    """Read AGY_TOKEN from staged secret file (with path expansion) or env."""
    secret_path = ctx.env_secret_files.get("AGY_TOKEN")
    if secret_path:
        try:
            with open(scion_harness.expand_path(secret_path), "r", encoding="utf-8") as f:
                return f.read().rstrip("\r\n")
        except OSError:
            pass
    return os.environ.get("AGY_TOKEN", "")


# ---- Native functions below: keyring, hooks, onboarding, MCP ----

# Fallback JSON emitted on stdout when a generated hook runs outside a Scion
# container (where `sciontool`, `jq`, or `$HOME/.scion/harness/dialect.yaml` is
# unavailable). Must stay aligned with `responses:` in
# harnesses/antigravity/dialect.yaml: Antigravity enforces strict per-event
# protobuf response schemas (for example, PostToolUse rejects "decision" with
# `unknown field "decision"`).
_HOOK_FALLBACK_RESPONSES: dict[str, dict[str, Any]] = {
    "SessionStart": {},
    "PreInvocation": {},
    "PostInvocation": {},
    "PreToolUse": {"decision": "allow"},
    "PostToolUse": {},
    "Stop": {},
}
_HOOKS_GIT_EXCLUDE_PATTERN = "/.agents/hooks.json"
_HOOKS_JSON_MAX_BYTES = 1024 * 1024
_GIT_EXCLUDE_MAX_BYTES = 1024 * 1024
_GIT_META_MAX_BYTES = 4096


def _build_hook_command(event: str) -> str:
    """Return a POSIX sh command that invokes sciontool inside the container
    and degrades to a schema-valid no-op response on the host.
    """
    fallback = json.dumps(
        _HOOK_FALLBACK_RESPONSES[event],
        separators=(",", ":"),
        sort_keys=True,
    )
    return (
        f"if command -v sciontool >/dev/null 2>&1 && command -v jq >/dev/null 2>&1 "
        f'&& [ -n "${{HOME:-}}" ] && [ -f "$HOME/.scion/harness/dialect.yaml" ]; then '
        f"jq --arg ev {event} '. + {{\"hook_event_name\": $ev}}' "
        f"| sciontool hook --dialect=antigravity; "
        f"else cat >/dev/null; printf '%s\\n' {shlex.quote(fallback)}; fi"
    )


def _read_bounded_fd(fd: int, max_bytes: int) -> bytes:
    """Read up to max_bytes + 1 bytes from an open file descriptor."""
    chunks: list[bytes] = []
    remaining = max_bytes + 1
    while remaining > 0:
        chunk = os.read(fd, remaining)
        if not chunk:
            break
        chunks.append(chunk)
        remaining -= len(chunk)
    return b"".join(chunks)


def _write_all_fd(fd: int, data: bytes) -> None:
    """Write all bytes to an open file descriptor."""
    view = memoryview(data)
    written = 0
    while written < len(view):
        n = os.write(fd, view[written:])
        if n <= 0:
            raise OSError("short write to file descriptor")
        written += n


def _read_existing_hooks_json(agents_dir: str) -> dict[str, Any]:
    """Read existing .agents/hooks.json without following symlinks.

    Raises OSError if agents_dir itself is a symlink or cannot be opened as a
    directory. Returns {} when hooks.json does not exist, is not a regular
    file, exceeds the size cap, or does not contain a JSON object.
    """
    dir_fd = os.open(agents_dir, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
    try:
        try:
            fd = os.open(
                "hooks.json",
                os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK,
                dir_fd=dir_fd,
            )
        except OSError:
            return {}
        try:
            if not stat.S_ISREG(os.fstat(fd).st_mode):
                return {}
            raw = _read_bounded_fd(fd, _HOOKS_JSON_MAX_BYTES)
        finally:
            os.close(fd)
    finally:
        os.close(dir_fd)

    if len(raw) > _HOOKS_JSON_MAX_BYTES:
        return {}
    try:
        parsed = json.loads(raw.decode("utf-8"))
    except (UnicodeDecodeError, ValueError):
        return {}
    return parsed if isinstance(parsed, dict) else {}


def _is_real_git_dir(dir_fd: int) -> bool:
    """Return True if dir_fd looks like a real git repository directory."""
    try:
        head_st = os.lstat("HEAD", dir_fd=dir_fd)
        objects_st = os.lstat("objects", dir_fd=dir_fd)
    except OSError:
        return False
    return stat.S_ISREG(head_st.st_mode) and stat.S_ISDIR(objects_st.st_mode)


def _open_common_git_dir_fd(workspace_path: str) -> int | None:
    """Open the repository's common git directory without following symlinks.

    Supports both standard `.git/` directories and git worktree/submodule
    `.git` files (`gitdir: ...`, following `commondir` when present).
    Returns None when workspace_path has no `.git` entry. Raises OSError on
    symlinked or invalid git metadata paths.
    """
    ws_fd = os.open(workspace_path, os.O_RDONLY | os.O_DIRECTORY)
    try:
        try:
            dotgit_st = os.lstat(".git", dir_fd=ws_fd)
        except FileNotFoundError:
            return None

        if stat.S_ISLNK(dotgit_st.st_mode):
            raise OSError("refusing to follow symlinked .git")

        if stat.S_ISDIR(dotgit_st.st_mode):
            return os.open(
                ".git",
                os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW,
                dir_fd=ws_fd,
            )

        if not stat.S_ISREG(dotgit_st.st_mode):
            return None

        dotgit_fd = os.open(
            ".git",
            os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK,
            dir_fd=ws_fd,
        )
        try:
            if not stat.S_ISREG(os.fstat(dotgit_fd).st_mode):
                return None
            raw = _read_bounded_fd(dotgit_fd, _GIT_META_MAX_BYTES)
        finally:
            os.close(dotgit_fd)
    finally:
        os.close(ws_fd)

    if len(raw) > _GIT_META_MAX_BYTES:
        raise OSError(".git file exceeds metadata size limit")

    raw_gitdir = ""
    for line in raw.decode("utf-8", errors="replace").splitlines():
        if line.startswith("gitdir:"):
            raw_gitdir = line[len("gitdir:"):].strip()
            break
    if not raw_gitdir:
        return None
    if "\x00" in raw_gitdir:
        raise OSError(".git file contains embedded NUL byte")

    gitdir_path = (
        raw_gitdir
        if os.path.isabs(raw_gitdir)
        else os.path.normpath(os.path.join(workspace_path, raw_gitdir))
    )
    gitdir_fd = os.open(gitdir_path, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
    common_fd = gitdir_fd
    try:
        try:
            commondir_fd = os.open(
                "commondir",
                os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK,
                dir_fd=gitdir_fd,
            )
        except FileNotFoundError:
            commondir_fd = -1

        if commondir_fd >= 0:
            try:
                if stat.S_ISREG(os.fstat(commondir_fd).st_mode):
                    raw_common = _read_bounded_fd(commondir_fd, _GIT_META_MAX_BYTES)
                else:
                    raw_common = b""
            finally:
                os.close(commondir_fd)

            if len(raw_common) > _GIT_META_MAX_BYTES:
                raise OSError("commondir file exceeds metadata size limit")
            common_rel = raw_common.decode("utf-8", errors="replace").strip()
            if "\x00" in common_rel:
                raise OSError("commondir file contains embedded NUL byte")
            if common_rel:
                common_path = (
                    common_rel
                    if os.path.isabs(common_rel)
                    else os.path.normpath(os.path.join(gitdir_path, common_rel))
                )
                common_fd = os.open(
                    common_path,
                    os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW,
                )
                os.close(gitdir_fd)

        if not _is_real_git_dir(common_fd):
            raise OSError("refusing gitdir target that is not a git repository")
        return common_fd
    except BaseException:
        os.close(common_fd)
        raise


def _ensure_git_exclude(
    workspace_path: str,
    pattern: str = _HOOKS_GIT_EXCLUDE_PATTERN,
) -> bool:
    """Ensure pattern is listed in the workspace repository's local info/exclude.

    Returns True if the pattern was appended, False if already present or if
    workspace_path is not a git repository. Never modifies tracked .gitignore
    and never follows symlinks at .git, info, or exclude.
    """
    common_fd = _open_common_git_dir_fd(workspace_path)
    if common_fd is None:
        return False

    try:
        git_stat = os.fstat(common_fd)
        target_uid, target_gid = git_stat.st_uid, git_stat.st_gid

        created_info = False
        try:
            info_fd = os.open(
                "info",
                os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW,
                dir_fd=common_fd,
            )
        except FileNotFoundError:
            try:
                os.mkdir("info", 0o755, dir_fd=common_fd)
                created_info = True
            except FileExistsError:
                pass
            info_fd = os.open(
                "info",
                os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW,
                dir_fd=common_fd,
            )

        try:
            if created_info and target_uid != 0:
                try:
                    os.fchown(info_fd, target_uid, target_gid)
                except OSError:
                    pass

            created_exclude = False
            try:
                ex_fd = os.open(
                    "exclude",
                    os.O_RDWR | os.O_APPEND | os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW | os.O_NONBLOCK,
                    0o644,
                    dir_fd=info_fd,
                )
                created_exclude = True
            except FileExistsError:
                ex_fd = os.open(
                    "exclude",
                    os.O_RDWR | os.O_APPEND | os.O_NOFOLLOW | os.O_NONBLOCK,
                    dir_fd=info_fd,
                )

            try:
                ex_stat = os.fstat(ex_fd)
                if not stat.S_ISREG(ex_stat.st_mode):
                    raise OSError("git info/exclude is not a regular file")
                if created_exclude and target_uid != 0:
                    try:
                        os.fchown(ex_fd, target_uid, target_gid)
                    except OSError:
                        pass

                os.lseek(ex_fd, 0, os.SEEK_SET)
                raw = _read_bounded_fd(ex_fd, _GIT_EXCLUDE_MAX_BYTES)
                if len(raw) > _GIT_EXCLUDE_MAX_BYTES:
                    raise OSError("git info/exclude exceeds size limit")

                norm_pattern = pattern.rstrip(" \t\r")
                accepted = {norm_pattern, norm_pattern.lstrip("/")}
                for line in raw.decode("utf-8", errors="replace").splitlines():
                    if line.rstrip(" \t\r") in accepted:
                        return False
                needs_newline = len(raw) > 0 and not raw.endswith(b"\n")

                entry = (b"\n" if needs_newline else b"") + pattern.encode("utf-8") + b"\n"
                _write_all_fd(ex_fd, entry)
                return True
            finally:
                os.close(ex_fd)
        finally:
            os.close(info_fd)
    finally:
        os.close(common_fd)


def _generate_hooks_json(home: str) -> None:
    """Generate .agents/hooks.json wiring AGY events to sciontool."""

    def _simple_hook(event: str) -> list[dict[str, Any]]:
        return [
            {
                "type": "command",
                "command": _build_hook_command(event),
                "timeout": 10,
            }
        ]

    def _tool_hook(event: str) -> list[dict[str, Any]]:
        return [
            {
                "matcher": ".*",
                "hooks": [
                    {
                        "type": "command",
                        "command": _build_hook_command(event),
                        "timeout": 10,
                    }
                ],
            }
        ]

    scion_hooks: dict[str, Any] = {
        "SessionStart": _simple_hook("SessionStart"),
        "PreInvocation": _simple_hook("PreInvocation"),
        "PostInvocation": _simple_hook("PostInvocation"),
        "PreToolUse": _tool_hook("PreToolUse"),
        "PostToolUse": _tool_hook("PostToolUse"),
        "Stop": _simple_hook("Stop"),
    }

    # AGY only fires project-local hooks. The global path
    # (~/.gemini/antigravity-cli/hooks.json) loads but never executes.
    workspace_path = os.environ.get("SCION_WORKSPACE_PATH", "/workspace")
    agents_dir = os.path.join(workspace_path, ".agents")
    try:
        os.makedirs(agents_dir, exist_ok=True)
        hooks_data = _read_existing_hooks_json(agents_dir)
        hooks_data["scion-hooks"] = scion_hooks
        hooks_path = os.path.join(agents_dir, "hooks.json")
        scion_harness.atomic_write_json(hooks_path, hooks_data)
        print(
            f"antigravity provision: generated hooks.json at {hooks_path}",
            file=sys.stderr,
        )
        # Fix ownership — provisioner runs as root but workspace is owned
        # by the scion user. Without this, the broker (non-root) cannot
        # delete root-owned files, blocking agent deletion.
        ws_stat = os.stat(workspace_path)
        target_uid, target_gid = ws_stat.st_uid, ws_stat.st_gid
        if target_uid != 0:
            os.lchown(agents_dir, target_uid, target_gid)
            os.lchown(hooks_path, target_uid, target_gid)
    except (OSError, PermissionError) as exc:
        print(
            f"antigravity provision: warning: could not write hooks.json "
            f"to {agents_dir}: {exc}",
            file=sys.stderr,
        )
        return

    try:
        if _ensure_git_exclude(workspace_path, _HOOKS_GIT_EXCLUDE_PATTERN):
            print(
                f"antigravity provision: added {_HOOKS_GIT_EXCLUDE_PATTERN} to git info/exclude",
                file=sys.stderr,
            )
    except (OSError, PermissionError) as exc:
        print(
            f"antigravity provision: warning: could not update git info/exclude "
            f"for {workspace_path}: {exc}",
            file=sys.stderr,
        )


def _generate_wrapper_script(
    home: str, has_token: bool, is_enterprise: bool,
    is_adc: bool = False,
    model: str = "",
    thinking_tier: str | None = None,
    secrets_dir: str | None = None,
) -> None:
    """Generate agy-wrapper.sh that inits keyring and execs AGY.

    The keyring daemons must run in the same process tree as AGY so they
    stay alive for the duration of the session. A provisioner-started daemon
    dies when the provisioner exits, so we bootstrap inline here.

    Token injection always includes an env-var fallback because the
    provisioner runs before scion-env is sourced — AGY_TOKEN may
    only be available in the child process environment, not during provisioning.

    GCP/enterprise settings are also patched here at runtime for the same
    reason — GOOGLE_CLOUD_PROJECT/GOOGLE_CLOUD_LOCATION and AGY_USE_GCP
    are only available in the child environment.

    When is_adc=True (vertex-ai auth), keyring/DBUS init and token injection
    are skipped because ADC auth uses GOOGLE_APPLICATION_CREDENTIALS instead
    of the keyring-based OAuth flow. GCP settings patching still runs.
    """
    # secrets_dir is SCION_HARNESS_SECRETS_DIR when set.
    if secrets_dir is None:
        secrets_dir = os.path.join(home, ".scion", "harness", "secrets")
    secret_path = os.path.join(secrets_dir, "AGY_TOKEN")
    oauth_token_path = os.path.join(
        home, ".gemini", "antigravity-cli", "antigravity-oauth-token"
    )
    settings_path = os.path.join(
        home, ".gemini", "antigravity-cli", "settings.json"
    )
    onboarding_path = os.path.join(
        home, ".gemini", "antigravity-cli", "cache", "onboarding.json"
    )

    # Enterprise marker: provisioner writes this when vertex-ai is selected
    # or oauth-token has GOOGLE_CLOUD_PROJECT. The wrapper checks both this
    # file and AGY_USE_GCP env.
    enterprise_marker = os.path.join(
        home, ".scion", "harness", ".enterprise-mode"
    )
    if is_enterprise:
        os.makedirs(os.path.dirname(enterprise_marker), exist_ok=True)
        with open(enterprise_marker, "w") as f:
            f.write("1")
    elif os.path.exists(enterprise_marker):
        # Idempotent reprovision: if the auth mode switched away from
        # enterprise (e.g. to plain oauth-token), remove the stale marker so
        # the wrapper does not keep running in enterprise/GCP mode.
        os.remove(enterprise_marker)

    # Build keyring/token injection block — skipped for ADC auth since ADC
    # uses GOOGLE_APPLICATION_CREDENTIALS, not the keyring-based OAuth flow.
    if is_adc:
        keyring_block = """
# ADC auth: skip keyring/DBUS init and token injection.
# ADC uses GOOGLE_APPLICATION_CREDENTIALS, not the keyring-based OAuth flow.
echo "agy-wrapper: ADC auth mode — skipping keyring initialization" >&2

# Export AGY_ADC_AUTH for the AGY process. Belt-and-suspenders: env_overlay
# sets this via env.json, but we also export it here as a backup so the
# variable is guaranteed present even if env.json injection is skipped.
export AGY_ADC_AUTH=true
"""
    else:
        keyring_block = f"""
# Initialize DBUS session bus
eval $(dbus-launch --sh-syntax)
export DBUS_SESSION_BUS_ADDRESS

# Unlock and start gnome-keyring
eval $(echo "test" | gnome-keyring-daemon --unlock 2>/dev/null)
gnome-keyring-daemon --start --components=secrets,pkcs11,ssh > /dev/null 2>&1

echo "agy-wrapper: keyring initialized (DBUS=$DBUS_SESSION_BUS_ADDRESS)" >&2

# Save DBUS session address so other processes (e.g. capture_auth.py) can use the keyring
echo "DBUS_SESSION_BUS_ADDRESS=$DBUS_SESSION_BUS_ADDRESS" > ~/.scion/harness/.dbus-env

# Inject OAuth token into keyring (staging file, target path, env var fallback)
if [ -f {shlex.quote(secret_path)} ]; then
    secret-tool store \\
        --label="Password for antigravity on gemini" \\
        service gemini username antigravity \\
        < {shlex.quote(secret_path)} 2>/dev/null \\
        && echo "agy-wrapper: token injected into keyring (from staging file)" >&2 \\
        || echo "agy-wrapper: WARNING: failed to inject token" >&2
elif [ -f "{oauth_token_path}" ]; then
    secret-tool store \\
        --label="Password for antigravity on gemini" \\
        service gemini username antigravity \\
        < "{oauth_token_path}" 2>/dev/null \\
        && echo "agy-wrapper: token injected into keyring (from target path)" >&2 \\
        || echo "agy-wrapper: WARNING: failed to inject token" >&2
elif [ -n "${{AGY_TOKEN:-}}" ]; then
    printf '%s' "$AGY_TOKEN" | secret-tool store \\
        --label="Password for antigravity on gemini" \\
        service gemini username antigravity 2>/dev/null \\
        && echo "agy-wrapper: token injected into keyring (from env)" >&2 \\
        || echo "agy-wrapper: WARNING: failed to inject token" >&2
else
    echo "agy-wrapper: no token available, AGY will prompt for login" >&2
fi
"""

    effective_model = _strip_effort_suffix(model) if thinking_tier else model
    if thinking_tier:
        fallback_block = ""
        fallback_exec_ref = ""
        if effective_model:
            fallback_block = f"""
_model_args=()
if [ "$_has_model_flag" = "false" ]; then
    _model_args=(--model {shlex.quote(effective_model)})
fi
"""
            fallback_exec_ref = ' "${_model_args[@]}"'
        if thinking_tier == "xhigh":
            xhigh_patterns = "|".join(
                f"{family}|{family}-*" for family in _XHIGH_SUPPORTED_MODEL_FAMILIES
            )
            effort_block = f"""
_effective_model="$_caller_model"
if [ "$_has_model_flag" = "false" ]; then
    _effective_model={shlex.quote(effective_model)}
fi
_effective_model_lc="$(printf '%s' "$_effective_model" | tr '[:upper:]' '[:lower:]')"
_effort_tier={shlex.quote(_XHIGH_FALLBACK_TIER)}
case "$_effective_model_lc" in
    {xhigh_patterns})
        _effort_tier="xhigh"
        ;;
esac
"""
            effort_flag = ' --effort "$_effort_tier"'
        else:
            effort_block = ""
            effort_flag = f" --effort {shlex.quote(thinking_tier)}"
        model_block = f"""
# Strip trailing effort suffixes from caller-supplied --model values so they
# do not conflict with the resolved effort flag (SCION_THINKING_LEVEL wins).
_strip_effort_suffix() {{
    _stripped="$1"
    case "$_stripped" in
        ?*-low) _stripped="${{_stripped%-low}}" ;;
        ?*-medium) _stripped="${{_stripped%-medium}}" ;;
        ?*-high) _stripped="${{_stripped%-high}}" ;;
        ?*-xhigh) _stripped="${{_stripped%-xhigh}}" ;;
        ?*-max) _stripped="${{_stripped%-max}}" ;;
    esac
}}
_has_model_flag=false
_caller_model=""
_skip_next=false
_rewrite_next_model=false
_after_double_dash=false
_exec_args=()
for _arg in "$@"; do
    if [ "$_after_double_dash" = "true" ]; then
        _exec_args+=("$_arg")
        continue
    fi
    if [ "$_skip_next" = "true" ]; then
        _skip_next=false
        _exec_args+=("$_arg")
        continue
    fi
    if [ "$_rewrite_next_model" = "true" ]; then
        _rewrite_next_model=false
        _strip_effort_suffix "$_arg"
        _caller_model="$_stripped"
        _exec_args+=("$_stripped")
        continue
    fi
    case "$_arg" in
        --)
            _after_double_dash=true
            _exec_args+=("$_arg")
            ;;
        -prompt-interactive|--prompt-interactive)
            _skip_next=true
            _exec_args+=("$_arg")
            ;;
        --model|-model)
            _has_model_flag=true
            _rewrite_next_model=true
            _exec_args+=("$_arg")
            ;;
        --model=*)
            _has_model_flag=true
            _strip_effort_suffix "${{_arg#--model=}}"
            _caller_model="$_stripped"
            _exec_args+=("--model=${{_stripped}}")
            ;;
        -model=*)
            _has_model_flag=true
            _strip_effort_suffix "${{_arg#-model=}}"
            _caller_model="$_stripped"
            _exec_args+=("-model=${{_stripped}}")
            ;;
        *)
            _exec_args+=("$_arg")
            ;;
    esac
done{fallback_block}{effort_block}
# Exec AGY with all arguments passed through
exec "$_agy_bin" --dangerously-skip-permissions{effort_flag}{fallback_exec_ref} "${{_exec_args[@]}}"
"""
    elif effective_model:
        model_block = f"""
# Default model fallback: pass --model when caller argv omits it (e.g. older
# brokers or resumed agents). agy's --model accepts model IDs, whereas
# settings.json "model" only matches display labels (ptone/scion#9679).
_has_model_flag=false
_skip_next=false
for _arg in "$@"; do
    if [ "$_skip_next" = "true" ]; then
        _skip_next=false
        continue
    fi
    case "$_arg" in
        --) break ;;
        -prompt-interactive|--prompt-interactive) _skip_next=true ;;
        --model|--model=*|-model|-model=*) _has_model_flag=true; break ;;
    esac
done
_model_args=()
if [ "$_has_model_flag" = "false" ]; then
    _model_args=(--model {shlex.quote(effective_model)})
fi

# Exec AGY with all arguments passed through
exec "$_agy_bin" --dangerously-skip-permissions "${{_model_args[@]}}" "$@"
"""
    else:
        model_block = """
# Exec AGY with all arguments passed through
exec "$_agy_bin" --dangerously-skip-permissions "$@"
"""

    script = f"""#!/bin/bash
# Generated by antigravity provision.py {PROVISION_VERSION}
set -e
{keyring_block}
# GCP/enterprise mode: patch settings.json with gcp block and mark
# enterprise onboarding complete. Triggered by explicit vertex-ai auth
# (marker file) or AGY_USE_GCP=true env var.
_use_gcp=false
if [ -f "{enterprise_marker}" ]; then
    _use_gcp=true
elif [ "${{AGY_USE_GCP:-}}" = "true" ] || [ "${{AGY_USE_GCP:-}}" = "1" ] || [ "${{AGY_USE_GCP:-}}" = "yes" ]; then
    _use_gcp=true
elif [ -n "${{GOOGLE_CLOUD_PROJECT:-}}" ]; then
    _use_gcp=true
fi

if [ "$_use_gcp" = "true" ]; then
    _gcp_project="${{GOOGLE_CLOUD_PROJECT:-}}"
    _gcp_location="${{GOOGLE_CLOUD_LOCATION:-${{GOOGLE_CLOUD_REGION:-global}}}}"

    if [ -n "$_gcp_project" ]; then
        python3 -c "
import json, sys
p = '{settings_path}'
with open(p) as f: d = json.load(f)
d['gcp'] = {{'project': '$_gcp_project', 'location': '$_gcp_location'}}
d['enableTelemetry'] = False
with open(p, 'w') as f: json.dump(d, f, indent=2); f.write('\\n')
print('agy-wrapper: patched settings.json with gcp config', file=sys.stderr)
"
    else
        echo "agy-wrapper: WARNING: GCP mode but GOOGLE_CLOUD_PROJECT not set" >&2
    fi

    python3 -c "
import json, sys
p = '{onboarding_path}'
with open(p) as f: d = json.load(f)
d['enterpriseOnboardingComplete'] = True
with open(p, 'w') as f: json.dump(d, f, indent=2); f.write('\\n')
print('agy-wrapper: marked enterprise onboarding complete', file=sys.stderr)
"
fi

# Resolve the agy binary: prefer PATH, fall back to the image's standard
# install location (/usr/local/bin/agy), and fail clearly if absent.
_agy_bin="$(command -v agy 2>/dev/null || true)"
if [ -z "$_agy_bin" ] && [ -x /usr/local/bin/agy ]; then
    _agy_bin="/usr/local/bin/agy"
fi
if [ -z "$_agy_bin" ]; then
    echo "agy-wrapper: missing harness binary: agy (not found on PATH or at /usr/local/bin/agy)" >&2
    exit 1
fi
{model_block}"""

    wrapper_path = os.path.join(home, ".scion", "harness", "agy-wrapper.sh")
    os.makedirs(os.path.dirname(wrapper_path), exist_ok=True)
    with open(wrapper_path, "w", encoding="utf-8") as f:
        f.write(script)
    os.chmod(wrapper_path, 0o755)
    print(
        f"antigravity provision: generated wrapper at {wrapper_path}",
        file=sys.stderr,
    )


def _apply_mcp(ctx: scion_harness.ProvisionContext) -> None:
    """Apply staged MCP server configuration into AGY's mcp_config.json."""
    try:
        count = scion_harness.apply_mcp_servers_simple(ctx.bundle_dir, AGY_MCP_MAPPING)
    except (ValueError, OSError) as exc:
        ctx.info(f"MCP config error: {exc}")
        return
    if count > 0:
        ctx.info(f"applied {count} MCP server(s)")


def _copy_instructions(bundle: str, home: str, instructions_file: str) -> None:
    """Copy staged instructions to the path declared in config.yaml."""
    src = os.path.join(bundle, "inputs", "instructions.md")
    if not os.path.isfile(src):
        return
    dst = os.path.join(home, instructions_file)
    os.makedirs(os.path.dirname(dst), exist_ok=True)
    shutil.copy2(src, dst)
    print(
        f"antigravity provision: copied instructions to {dst}",
        file=sys.stderr,
    )


def _prestage_onboarding(
    home: str, workspace: str = "/workspace", enterprise: bool = False,
    model: str = "", thinking_tier: str | None = None,
    auth_method: str = "",
) -> None:
    """Pre-stage AGY config files to skip interactive onboarding.

    AGY requires several files to exist before it will skip the login
    menu, theme selection, workspace trust prompt, and TOS agreement.

    When enterprise=True (vertex-ai mode), also marks enterprise
    onboarding complete. GCP project/location are patched at runtime
    by the wrapper script (env vars aren't available during provisioning).
    """
    import uuid

    gemini_dir = os.path.join(home, ".gemini")
    cli_dir = os.path.join(gemini_dir, "antigravity-cli")
    config_dir = os.path.join(gemini_dir, "config")
    projects_dir = os.path.join(config_dir, "projects")
    skills_dir = os.path.join(config_dir, "skills")
    cache_dir = os.path.join(cli_dir, "cache")
    bin_dir = os.path.join(cli_dir, "bin")
    antigravity_dir = os.path.join(home, ".antigravitycli")

    for d in (cli_dir, config_dir, projects_dir, skills_dir,
              cache_dir, bin_dir, antigravity_dir,
              os.path.join(cli_dir, "knowledge"),
              os.path.join(cli_dir, "log"),
              os.path.join(cli_dir, "conversations"),
              os.path.join(cli_dir, "brain")):
        os.makedirs(d, exist_ok=True)

    # settings.json — trusts workspace and marks onboarding complete.
    # onboardingComplete lives here (not in cache/onboarding.json) per
    # observed post-login AGY config state. "model" is intentionally NOT
    # written here: agy 1.5.18 matches settings.json "model" against display
    # labels only, whereas model_aliases uses model IDs; models are passed via
    # --model on argv instead (ptone/scion#9679).
    settings_path = os.path.join(cli_dir, "settings.json")
    settings: dict[str, Any] = {
        "colorScheme": "dark",
        "onboardingComplete": True,
        "showFeedbackSurvey": False,
        "trustedWorkspaces": [workspace],
    }
    # changed starts True for a brand-new file so it's always written, even
    # when model is empty and auth_method isn't api-key.
    changed = True
    if os.path.isfile(settings_path):
        try:
            loaded = scion_harness.load_json(settings_path)
        except (OSError, ValueError):
            # ValueError covers both json.JSONDecodeError and the
            # UnicodeDecodeError a non-UTF-8 file raises when load_json's
            # open() tries to decode it — this path now runs in every auth
            # mode (not just api-key, as before this PR), so a malformed or
            # non-UTF-8 file must fall back to the fresh defaults above
            # rather than crash provisioning.
            loaded = None
        if isinstance(loaded, dict):
            # Use the existing file as the base so every other key (and any
            # key this function doesn't know about) is preserved. A
            # malformed or unexpected (non-dict) file falls back to the
            # fresh defaults above instead of {} — losing
            # onboardingComplete/trustedWorkspaces here would mean a
            # headless agent stalls on AGY's interactive onboarding/trust
            # prompts, which is exactly what those keys exist to skip.
            settings = loaded
            changed = False
            # Back-fill any onboarding default missing from a valid but
            # incomplete existing file (e.g. hand-edited, or written by an
            # older provisioner version), without overriding a value already
            # present.
            if "colorScheme" not in settings:
                settings["colorScheme"] = "dark"
                changed = True
            if "onboardingComplete" not in settings:
                settings["onboardingComplete"] = True
                changed = True
            if "showFeedbackSurvey" not in settings:
                settings["showFeedbackSurvey"] = False
                changed = True
            trusted_workspaces = settings.get("trustedWorkspaces")
            if not isinstance(trusted_workspaces, list):
                settings["trustedWorkspaces"] = [workspace]
                changed = True
            elif workspace not in trusted_workspaces:
                trusted_workspaces.append(workspace)
                changed = True
    if auth_method == "api-key":
        if settings.get("modelProvider") != "gemini":
            settings["modelProvider"] = "gemini"
            changed = True
    elif settings.get("modelProvider") == "gemini":
        # Idempotent reprovision: if the auth mode switched away from api-key
        # (e.g. to vertex-ai / ADC), drop the stale api-key modelProvider so
        # AGY does not keep routing to generativelanguage.googleapis.com.
        del settings["modelProvider"]
        changed = True
    if changed:
        scion_harness.atomic_write_json(settings_path, settings)

    # cache/onboarding.json — marks onboarding complete.
    # Always set enterpriseOnboardingComplete=true regardless of auth mode:
    # in consumer mode it's a no-op; in GCP mode it's required to skip the
    # enterprise onboarding flow (theme selector, etc.).
    onboarding_path = os.path.join(cache_dir, "onboarding.json")
    if not os.path.isfile(onboarding_path):
        scion_harness.atomic_write_json(onboarding_path, {
            "consumerOnboardingComplete": True,
            "enterpriseOnboardingComplete": True,
            "onboardingComplete": True,
        })

    # installation_id — unique per container
    install_id_path = os.path.join(cli_dir, "installation_id")
    if not os.path.isfile(install_id_path):
        with open(install_id_path, "w") as f:
            f.write(str(uuid.uuid4()))

    # project registration with gitFolder format
    project_id = str(uuid.uuid4())
    project_path = os.path.join(projects_dir, project_id + ".json")
    if not any(f.endswith(".json") for f in os.listdir(projects_dir)):
        scion_harness.atomic_write_json(project_path, {
            "id": project_id,
            "name": workspace,
            "projectResources": {
                "resources": [{
                    "gitFolder": {
                        "folderUri": f"file://{workspace}",
                        "allowWrite": True,
                    },
                }],
            },
        })

    # workspace marker
    workspace_marker = os.path.join(antigravity_dir, project_id + ".json")
    if not any(f.endswith(".json") for f in os.listdir(antigravity_dir)):
        with open(workspace_marker, "w") as f:
            pass  # empty file

    # bin/agentapi shim
    agentapi_path = os.path.join(bin_dir, "agentapi")
    if not os.path.isfile(agentapi_path):
        with open(agentapi_path, "w") as f:
            f.write('#!/bin/sh\nexec "/usr/local/bin/agy" agentapi "$@"\n')
        os.chmod(agentapi_path, 0o755)

    # skills/.gitkeep
    gitkeep_path = os.path.join(skills_dir, ".gitkeep")
    if not os.path.isfile(gitkeep_path):
        with open(gitkeep_path, "w") as f:
            pass

    # config migration marker
    migrated_path = os.path.join(config_dir, ".migrated")
    if not os.path.isfile(migrated_path):
        with open(migrated_path, "w") as f:
            pass

    # .geminiignore
    ignore_path = os.path.join(gemini_dir, ".geminiignore")
    if not os.path.isfile(ignore_path):
        with open(ignore_path, "w") as f:
            f.write(".scion/\n")

    # Chown everything under ~/.gemini to the agent user so AGY (which runs
    # as that user) can write back to settings.json, onboarding.json, etc.
    # The provisioner runs as root; without this AGY silently fails on writes
    # and loops back to onboarding steps like the theme selector.
    # Use stat(home) to get the target uid/gid — USER env var may be "root"
    # when the provisioner runs as root, making getpwnam("root") wrong.
    try:
        home_stat = os.stat(home)
        uid, gid = home_stat.st_uid, home_stat.st_gid
        print(
            f"antigravity provision: chowning ~/.gemini to uid={uid} gid={gid}",
            file=sys.stderr,
        )
        count = 0
        skipped = 0
        for dirpath, dirnames, filenames in os.walk(gemini_dir):
            try:
                os.chown(dirpath, uid, gid)
            except OSError:
                skipped += 1
            for fname in filenames:
                fpath = os.path.join(dirpath, fname)
                try:
                    os.chown(fpath, uid, gid)
                    count += 1
                except OSError:
                    skipped += 1
        print(
            f"antigravity provision: chown complete "
            f"({count} files, {skipped} skipped read-only)",
            file=sys.stderr,
        )
    except OSError as exc:
        print(
            f"antigravity provision: warning: chown ~/.gemini failed: {exc}",
            file=sys.stderr,
        )

    print(
        "antigravity provision: pre-staged onboarding files",
        file=sys.stderr,
    )


if __name__ == "__main__":
    scion_harness.run("antigravity", provision)
