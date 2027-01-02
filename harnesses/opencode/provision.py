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
"""OpenCode 2.x container-side provisioner.

Runs inside the agent container during the pre-start lifecycle hook, invoked
by `sciontool harness provision --manifest ...`. The host-side
ContainerScriptHarness has already:

  * Staged this script and config.yaml under $HOME/.scion/harness/.
  * Projected available auth env vars into the container's launch environment
    (so the OpenCode child process will see ANTHROPIC_API_KEY, OPENAI_API_KEY,
    etc. — but `sciontool harness provision` strips them from THIS script's env
    for containment, so we read the *names* of available creds from
    inputs/auth-candidates.json instead of os.environ).
  * Staged any OPENCODE_AUTH file secret (reported in inputs/auth-candidates.json).

This script's job is therefore:

  1. Determine which auth method OpenCode will use, honoring an explicit
     selection if present and otherwise applying the precedence:
         AnthropicAPIKey > OpenAIAPIKey > OpenCodeAuthFile > VertexAI.
  2. Fail (exit 1) with an actionable message if no method is available.
  3. For auth-file, import OPENCODE_AUTH into OpenCode 2.x's SQLite credential
     store via `opencode auth import --standalone` and securely remove the
     temporary staged file.
  4. Write outputs/resolved-auth.json and outputs/env.json (carrying
     SCION_USAGE_SOURCE=hooks, resolved Vertex AI project/location env vars
     when using vertex-ai, and OPENCODE_MODELS_PATH when the models catalog
     prefetch succeeds).
  5. Write OpenCode 2.x native config in ~/.config/opencode/opencode.json and
     seed ~/.config/opencode/cli.json if absent.

The script is intentionally stdlib-only so it works on any container image
that ships python3 (declared in config.yaml's required_image_tools).
"""

from __future__ import annotations

import json
import os
import re
import subprocess
import sys
import tempfile
from typing import Any

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import scion_harness as sh  # noqa: E402

assert sh.INTERFACE_VERSION >= 2, (
    "opencode provision.py requires scion_harness INTERFACE_VERSION >= 2; "
    f"got {sh.INTERFACE_VERSION}. Update the staged scion_harness.py."
)

OPENCODE_DATA_DIR = "~/.local/share/opencode"
OPENCODE_AUTH_FILE = "~/.local/share/opencode/auth.json"
OPENCODE_CONFIG_FILE = "~/.config/opencode/opencode.json"
OPENCODE_CONFIG_SCHEMA = "https://opencode.ai/config.json"
OPENCODE_CLI_CONFIG_FILE = "~/.config/opencode/cli.json"
OPENCODE_CLI_SCHEMA = "https://opencode.ai/v2/cli.json"
DEFAULT_THEME = {"name": "matrix", "mode": "system"}

# Model IDs use opencode's provider/model form (models.dev catalog).
VERTEX_DEFAULT_MODEL = "google-vertex/gemini-2.5-pro"
VERTEX_DEFAULT_SMALL_MODEL = "google-vertex/gemini-2.5-flash"

# Providers retired in OpenCode 2.0 and consolidated into replacements.
_RETIRED_PROVIDER_MAP = {
    "google-vertex-anthropic": "google-vertex",
}

VALID_AUTH_TYPES = ("api-key", "auth-file", "vertex-ai")

AUTH = sh.AuthSpec(
    harness="opencode",
    methods=[
        sh.env_method(
            "api-key",
            any_of=["ANTHROPIC_API_KEY", "OPENAI_API_KEY"],
            hint="set ANTHROPIC_API_KEY or OPENAI_API_KEY",
        ),
        sh.file_method("auth-file", path=OPENCODE_AUTH_FILE, secret_key="OPENCODE_AUTH"),
    ],
)


# ---------------------------------------------------------------------------
# Vertex AI helpers (native — multi-group env check doesn't fit AuthSpec)
# ---------------------------------------------------------------------------

_VERTEX_PROJECT_VARS = ("GOOGLE_VERTEX_PROJECT", "GOOGLE_CLOUD_PROJECT")
# Precedence: GOOGLE_VERTEX_LOCATION > GOOGLE_CLOUD_LOCATION > GOOGLE_CLOUD_REGION > VERTEX_LOCATION.
_VERTEX_LOCATION_VARS = sh.vertex_location_keys(
    preferred=("GOOGLE_VERTEX_LOCATION",),
    include_ml_region=False,
    fallback=("VERTEX_LOCATION",),
)
# Vertex AI discovery names: project and location, never credentials.
_VERTEX_DISCOVERY_KEYS = frozenset((*_VERTEX_PROJECT_VARS, *_VERTEX_LOCATION_VARS))


def _read_vertex(ctx: sh.ProvisionContext, name: str) -> str:
    """Read a Vertex AI discovery value ("" when unset).

    Order: a staged secret file, then the process env for auth candidate
    names. Only names in _VERTEX_DISCOVERY_KEYS are accepted, so a
    credential cannot take the process-env fallback through this helper.
    """
    if name not in _VERTEX_DISCOVERY_KEYS:
        raise ValueError(f"{name} is not a Vertex AI discovery name")
    return ctx.read_secret(name, env_fallback=name in ctx.env_keys)


def _has_vertex(ctx: sh.ProvisionContext) -> bool:
    env_keys = ctx.env_keys
    has_project = bool(env_keys & set(_VERTEX_PROJECT_VARS))
    has_location = bool(env_keys & set(_VERTEX_LOCATION_VARS))
    # gcp_metadata_mode is not currently populated in auth-candidates.json by
    # the Go staging layer; this guard is reserved for future use.
    gcp_meta_mode = str(ctx.candidates.get("gcp_metadata_mode") or "").strip()
    return has_project and has_location and gcp_meta_mode != "block"


def _select_vertex_explicit(ctx: sh.ProvisionContext) -> sh.ResolvedAuth:
    env_keys = ctx.env_keys
    has_project = bool(env_keys & set(_VERTEX_PROJECT_VARS))
    has_location = bool(env_keys & set(_VERTEX_LOCATION_VARS))
    gcp_meta_mode = str(ctx.candidates.get("gcp_metadata_mode") or "").strip()

    if not has_project or not has_location:
        raise sh.ProvisionError(
            "opencode: auth type 'vertex-ai' selected but missing "
            "GOOGLE_VERTEX_PROJECT/GOOGLE_CLOUD_PROJECT and/or "
            "GOOGLE_VERTEX_LOCATION/GOOGLE_CLOUD_LOCATION/GOOGLE_CLOUD_REGION/VERTEX_LOCATION"
        )
    if gcp_meta_mode == "block":
        raise sh.ProvisionError(
            "opencode: auth type 'vertex-ai' selected but GCP metadata "
            "access is blocked (gcp_metadata_mode='block')"
        )
    return sh.ResolvedAuth(method="vertex-ai")


def _vertex_env_overlay(ctx: sh.ProvisionContext) -> dict[str, str]:
    """Build vertex env.json with resolved Vertex AI discovery values.

    OpenCode 2.x's google-vertex provider reads GOOGLE_VERTEX_PROJECT /
    GOOGLE_CLOUD_PROJECT and GOOGLE_VERTEX_LOCATION / GOOGLE_CLOUD_LOCATION /
    VERTEX_LOCATION (it does not read VERTEXAI_* or GOOGLE_CLOUD_REGION).

    The overlay is applied literally by sciontool, so a key with no value from
    either a staged secret or the process environment is left out instead of
    emitting a ${VAR} placeholder (ptone/scion#7315).
    """
    env_keys = ctx.env_keys
    project_key = next((k for k in _VERTEX_PROJECT_VARS if k in env_keys), "")
    location_key = next((k for k in _VERTEX_LOCATION_VARS if k in env_keys), "")
    if location_key in (sh.VERTEX_LOCATION_KEY, sh.VERTEX_REGION_KEY):
        sh.warn_vertex_location_conflict(
            lambda k: _read_vertex(ctx, k) if k in env_keys else "",
            ctx.warn,
        )

    env: dict[str, str] = {}
    if project_key:
        project = _read_vertex(ctx, project_key)
        if project:
            env["GOOGLE_VERTEX_PROJECT"] = project
            env["GOOGLE_CLOUD_PROJECT"] = project
    if location_key:
        location = _read_vertex(ctx, location_key)
        if location:
            env["GOOGLE_VERTEX_LOCATION"] = location
            env["GOOGLE_CLOUD_LOCATION"] = location
            env["VERTEX_LOCATION"] = location
    return env


# ---------------------------------------------------------------------------
# MCP translation (native — OpenCode uses local/remote, not stdio/sse)
# ---------------------------------------------------------------------------

_MCP_ENV_VAR_RE = re.compile(r"\$\{([A-Za-z_][A-Za-z0-9_]*)\}")
_MCP_BEARER_VALUE_RE = re.compile(r"^Bearer\s+\S+", re.IGNORECASE)


def _translate_mcp_headers(headers: dict[Any, Any]) -> tuple[dict[str, str], bool]:
    """Translate universal MCP HTTP headers into OpenCode's native format.

    OpenCode interpolates environment variables using `{env:VAR}` syntax rather
    than `${VAR}`. Any `${VAR}` placeholders are rewritten to `{env:VAR}` so
    token values are never resolved and written into `opencode.json`.

    Returns (translated_headers, has_static_bearer) where has_static_bearer is
    True when an Authorization Bearer header is present (requiring
    `"oauth": false` so OpenCode does not initiate OAuth discovery).
    """
    translated: dict[str, str] = {}
    has_static_bearer = False
    for raw_key, raw_val in headers.items():
        key = str(raw_key)
        val = _MCP_ENV_VAR_RE.sub(r"{env:\1}", str(raw_val))
        translated[key] = val
        if key.strip().lower() == "authorization" and _MCP_BEARER_VALUE_RE.match(val.strip()):
            has_static_bearer = True
    return translated, has_static_bearer


def _translate_mcp_server(name: str, spec: dict[str, Any]) -> dict[str, Any] | None:
    """Translate a universal MCPServerConfig into OpenCode 2.x's native shape.

    OpenCode uses a different schema from Claude/Gemini:
      - parent key is "mcp.servers" (opencode.json)
      - "type": "local" | "remote" instead of stdio/sse/streamable-http
      - local entries take a single "command" array (no separate args)
      - local env var key is "environment" (not "env")
      - remote entries take url/headers/oauth (with "oauth": false and {env:VAR}
        header interpolation for static bearer tokens)

    Returns None if the entry is unusable (warns to stderr).
    """
    transport = (spec.get("transport") or "").strip()

    if transport == "stdio":
        cmd = spec.get("command")
        if not isinstance(cmd, str) or not cmd:
            print(f"opencode provision: mcp server {name!r}: stdio transport missing command", file=sys.stderr)
            return None
        args = spec.get("args") or []
        if not isinstance(args, list):
            args = []
        out: dict[str, Any] = {
            "type": "local",
            "command": [cmd] + [str(a) for a in args],
        }
        env = spec.get("env")
        if isinstance(env, dict) and env:
            out["environment"] = {str(k): str(v) for k, v in env.items()}
        return out

    if transport in ("sse", "streamable-http"):
        url = spec.get("url")
        if not isinstance(url, str) or not url:
            print(f"opencode provision: mcp server {name!r}: {transport} transport missing url", file=sys.stderr)
            return None
        out = {"type": "remote", "url": url}
        headers = spec.get("headers")
        if isinstance(headers, dict) and headers:
            translated_headers, has_static_bearer = _translate_mcp_headers(headers)
            if has_static_bearer:
                out["oauth"] = False
            out["headers"] = translated_headers
        return out

    print(f"opencode provision: mcp server {name!r}: unsupported transport {transport!r}", file=sys.stderr)
    return None


def _unlink_auth_json(auth_file: str) -> None:
    """Remove a plaintext auth.json file or symlink if present (ignore EROFS/EBUSY)."""
    try:
        os.unlink(auth_file)
    except OSError:
        pass


def _import_opencode_auth(ctx: sh.ProvisionContext) -> bool:
    """Import OPENCODE_AUTH into OpenCode 2.x's credential store via CLI.

    OpenCode 2.x stores credentials in SQLite (~/.local/share/opencode/opencode.db)
    rather than reading auth.json on every startup. This validates the JSON
    export array, writes it to a private 0600 temporary file, removes any
    broker-staged ~/.local/share/opencode/auth.json before invoking
    `opencode auth import --standalone <file>` (so OpenCode's one-shot V1
    legacy migration never sees a V2 JSON array at auth.json), and cleans up
    both the temporary file and auth.json in a finally block on success or
    failure. Returns True if credentials were imported.
    """
    auth_file = sh.expand_path(OPENCODE_AUTH_FILE)
    if "OPENCODE_AUTH" in ctx.file_secret_files:
        content = ctx.read_file_secret("OPENCODE_AUTH")
    elif os.path.isfile(auth_file):
        try:
            with open(auth_file, "r", encoding="utf-8") as f:
                content = f.read()
        except OSError as exc:
            raise sh.ProvisionError(f"failed to read {auth_file}: {exc}") from exc
    else:
        return False

    tmp_path: str | None = None
    try:
        if not content.strip():
            raise sh.ProvisionError("OPENCODE_AUTH secret is empty")
        try:
            parsed = json.loads(content)
        except json.JSONDecodeError as exc:
            raise sh.ProvisionError(
                f"OPENCODE_AUTH secret is not valid JSON (line {exc.lineno}, col {exc.colno})"
            ) from None

        if not isinstance(parsed, list):
            raise sh.ProvisionError(
                "OPENCODE_AUTH secret must be a JSON array exported by OpenCode 2.x "
                "('opencode auth export --standalone'); re-capture credentials with OpenCode 2.x"
            )

        data_dir = sh.expand_path(OPENCODE_DATA_DIR)
        os.makedirs(data_dir, mode=0o700, exist_ok=True)

        fd, tmp_path = tempfile.mkstemp(prefix="opencode-auth-", suffix=".json", dir=data_dir)
        f = None
        try:
            os.fchmod(fd, 0o600)
            f = os.fdopen(fd, "w", encoding="utf-8")
            f.write(content)
        finally:
            if f is not None:
                f.close()
            else:
                try:
                    os.close(fd)
                except OSError:
                    pass

        # Unlink any staged auth.json before invoking opencode so OpenCode 2.x's
        # first-run V1 legacy credential migration does not see a V2 JSON array.
        _unlink_auth_json(auth_file)

        env = os.environ.copy()
        env["OPENCODE_DISABLE_AUTOUPDATE"] = "1"
        try:
            result = subprocess.run(
                ["opencode", "auth", "import", "--standalone", tmp_path],
                capture_output=True,
                text=True,
                timeout=30,
                env=env,
            )
        except FileNotFoundError:
            raise sh.ProvisionError("opencode binary not found in PATH for auth import") from None
        except subprocess.TimeoutExpired:
            raise sh.ProvisionError("opencode auth import timed out after 30s") from None

        if result.returncode != 0:
            err_line = (result.stderr or "").strip().splitlines()
            detail = f": {err_line[-1]}" if err_line else ""
            raise sh.ProvisionError(
                f"opencode auth import failed (exit {result.returncode}){detail}"
            )
    finally:
        if tmp_path is not None:
            try:
                os.unlink(tmp_path)
            except FileNotFoundError:
                pass
        _unlink_auth_json(auth_file)

    return True


def _load_config() -> dict[str, Any] | None:
    """Load ~/.config/opencode/opencode.json: {} if absent, None if unusable.

    opencode parses the file as JSONC, so a file that json.load rejects can
    still be valid for opencode. None means: leave the file as it is.
    """
    config_path = sh.expand_path(OPENCODE_CONFIG_FILE)
    if not os.path.exists(config_path):
        return {}
    try:
        existing = sh.load_json(config_path)
    except (OSError, ValueError):
        return None
    return existing if isinstance(existing, dict) else None


def _save_config(config_data: dict[str, Any]) -> None:
    config_data.setdefault("$schema", OPENCODE_CONFIG_SCHEMA)
    config_data.setdefault("update", "disable")
    sh.atomic_write_json(sh.expand_path(OPENCODE_CONFIG_FILE), config_data)


def _write_mcp_config(servers: dict[str, Any]) -> None:
    """Merge translated MCP servers into the config's "mcp.servers" map."""
    config_data = _load_config()
    if config_data is None:
        raise OSError(f"{sh.expand_path(OPENCODE_CONFIG_FILE)} is left unchanged")
    mcp_block = config_data.get("mcp")
    if not isinstance(mcp_block, dict):
        mcp_block = {}
    servers_block = mcp_block.get("servers")
    if not isinstance(servers_block, dict):
        servers_block = {}
    for name, native in servers.items():
        servers_block[name] = native
    mcp_block["servers"] = servers_block
    config_data["mcp"] = mcp_block
    _save_config(config_data)


def _write_vertex_provider_config() -> None:
    """Point opencode at Gemini on Vertex AI.

    OpenCode 2.x's google-vertex provider autoloads from
    GOOGLE_VERTEX_PROJECT / GOOGLE_CLOUD_PROJECT and
    GOOGLE_VERTEX_LOCATION / GOOGLE_CLOUD_LOCATION / VERTEX_LOCATION
    (set by _vertex_env_overlay), so only default models are needed here.
    Neither default replaces a model already in the file; an explicit
    SCION_MODEL still wins (_write_model_config).
    """
    config_data = _load_config()
    if config_data is None:
        return
    config_data.setdefault("model", VERTEX_DEFAULT_MODEL)
    agents = config_data.get("agents")
    if not isinstance(agents, dict):
        agents = {}
    title_agent = agents.get("title")
    if not isinstance(title_agent, dict):
        title_agent = {}
    title_agent.setdefault("model", VERTEX_DEFAULT_SMALL_MODEL)
    agents["title"] = title_agent
    config_data["agents"] = agents
    _save_config(config_data)


def _normalize_retired_provider(ctx: sh.ProvisionContext, model: str) -> str:
    """Rewrite retired 1.x provider IDs (e.g. google-vertex-anthropic) to 2.x equivalents."""
    provider, sep, model_id = model.partition("/")
    if sep and provider in _RETIRED_PROVIDER_MAP and model_id:
        replacement = _RETIRED_PROVIDER_MAP[provider]
        rewritten = f"{replacement}/{model_id}"
        ctx.warn(
            f"provider {provider!r} was retired in opencode 2.0; "
            f"rewriting model {model!r} to {rewritten!r}"
        )
        return rewritten
    return model


def _write_model_config(ctx: sh.ProvisionContext, model: str, method: str) -> str:
    """Write the resolved model into the config; return the written model or "".

    A "model" already in the file is kept (with retired 1.x provider prefixes
    rewritten to their 2.x replacements). Without vertex-ai, values equal to
    the Vertex defaults (an earlier provision's) are removed.
    """
    config_data = _load_config()
    if config_data is None:
        return ""
    written_model = ""
    if model:
        model = _normalize_retired_provider(ctx, model)
        provider, _, model_id = model.partition("/")
        if provider and model_id:
            config_data["model"] = model
            written_model = model
        else:
            ctx.warn(f"model {model!r} is not in provider/model form; model not changed")

    if not written_model and isinstance(config_data.get("model"), str):
        config_data["model"] = _normalize_retired_provider(ctx, config_data["model"])

    agents = config_data.get("agents")
    if isinstance(agents, dict):
        title_agent = agents.get("title")
        if isinstance(title_agent, dict) and isinstance(title_agent.get("model"), str):
            title_agent["model"] = _normalize_retired_provider(ctx, title_agent["model"])

    if method != "vertex-ai":
        if not written_model and config_data.get("model") == VERTEX_DEFAULT_MODEL:
            del config_data["model"]
        agents = config_data.get("agents")
        if isinstance(agents, dict):
            title_agent = agents.get("title")
            if isinstance(title_agent, dict) and title_agent.get("model") == VERTEX_DEFAULT_SMALL_MODEL:
                del title_agent["model"]
                if not title_agent:
                    del agents["title"]
                if not agents:
                    del config_data["agents"]
    _save_config(config_data)
    return written_model


def _write_cli_config() -> None:
    """Seed ~/.config/opencode/cli.json with the default theme if absent.

    OpenCode 2.x reads terminal client settings such as "theme" from a single
    global ~/.config/opencode/cli.json (replacing 1.x tui.json / tui.jsonc).
    Existing user files (including symlinks or custom settings) are left
    untouched.
    """
    cli_path = sh.expand_path(OPENCODE_CLI_CONFIG_FILE)
    if os.path.lexists(cli_path):
        return
    sh.atomic_write_json(
        cli_path,
        {"$schema": OPENCODE_CLI_SCHEMA, "theme": dict(DEFAULT_THEME)},
    )


# ---------------------------------------------------------------------------
# Main provision logic
# ---------------------------------------------------------------------------


def provision(ctx: sh.ProvisionContext) -> None:
    explicit = ctx.explicit_type

    if explicit == "vertex-ai":
        resolved = _select_vertex_explicit(ctx)
    elif explicit and explicit not in ("api-key", "auth-file"):
        raise sh.ProvisionError(
            f"opencode: unknown auth type {explicit!r}; "
            f"valid types are: {', '.join(VALID_AUTH_TYPES)}"
        )
    else:
        try:
            resolved = ctx.select_auth(AUTH)
        except sh.ProvisionError:
            if not explicit and _has_vertex(ctx):
                resolved = sh.ResolvedAuth(method="vertex-ai")
            else:
                raise

    extra: dict[str, Any] = {}
    # Usage telemetry comes from hooks (see dialect.yaml and usage.yaml).
    env: dict[str, str] = {"SCION_USAGE_SOURCE": "hooks"}

    if resolved.method == "auth-file":
        if _import_opencode_auth(ctx):
            extra["auth_imported"] = True

    if _load_config() is None:
        ctx.warn(
            f"{sh.expand_path(OPENCODE_CONFIG_FILE)} is not a plain JSON object and is left "
            "unchanged; scion model, MCP and Vertex AI settings are not applied to it"
        )

    if resolved.method == "vertex-ai":
        extra["vertex_project_env"] = "GOOGLE_VERTEX_PROJECT"
        extra["vertex_location_env"] = "GOOGLE_VERTEX_LOCATION"
        env.update(_vertex_env_overlay(ctx))
        _write_vertex_provider_config()

    models_path = _prefetch_models_catalog(ctx)
    if isinstance(models_path, str) and models_path:
        env["OPENCODE_MODELS_PATH"] = models_path

    ctx.write_outputs(resolved, env=env, extra=extra)

    sh.apply_mcp_translated(ctx, _translate_mcp_server, _write_mcp_config)

    resolved_model = sh.resolve_model(ctx)
    written_model = _write_model_config(ctx, resolved_model, resolved.method)
    _write_cli_config()

    ctx.info(f"method={resolved.method}" + (f" model={written_model}" if written_model else ""))


# ---------------------------------------------------------------------------
# Models catalog pre-fetch
# ---------------------------------------------------------------------------


def _prefetch_models_catalog(ctx: sh.ProvisionContext) -> str | None:
    """Pre-fetch latest models.dev catalog so opencode has fresh model data.

    OpenCode 2.x caches its models catalog in SQLite and ignores
    ~/.cache/opencode/models.json unless OPENCODE_MODELS_PATH points to it.
    Returns the written cache path on success so provision() can export
    OPENCODE_MODELS_PATH, or None if skipped/failed.

    This is best-effort — a fetch failure is logged but never fails provision.
    """
    import urllib.request

    cache_dir = os.path.join(ctx.home, ".cache", "opencode")
    os.makedirs(cache_dir, exist_ok=True)
    cache_path = os.path.join(cache_dir, "models.json")

    try:
        req = urllib.request.Request(
            "https://models.opencode.ai/api.json",
            headers={"User-Agent": "scion-opencode-provision/2.0"},
        )
        with urllib.request.urlopen(req, timeout=10) as resp:
            data = resp.read(10 * 1024 * 1024)  # 10MB cap
        # Sanity-check: a real catalog is several KB of valid JSON.
        if len(data) > 100:
            try:
                json.loads(data)
            except ValueError:
                ctx.info("models catalog response is not valid JSON, skipping")
                return None
            tmp_path = cache_path + ".tmp"
            with open(tmp_path, "wb") as f:
                f.write(data)
            os.replace(tmp_path, cache_path)
            ctx.info(f"pre-fetched models catalog ({len(data)} bytes)")
            return cache_path
        else:
            ctx.info("models catalog response too small, skipping")
            return None
    except Exception as e:
        ctx.info(f"models catalog pre-fetch failed (non-fatal): {e}")
        return None


if __name__ == "__main__":
    sh.run("opencode", provision)
