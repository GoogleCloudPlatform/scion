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

from __future__ import annotations

import contextlib
import importlib.util
import io
import json
import os
import stat
import subprocess
import tempfile
import unittest
import unittest.mock
from contextlib import contextmanager

PROVISION_PATH = os.path.join(os.path.dirname(__file__), "provision.py")
SPEC = importlib.util.spec_from_file_location("opencode_provision", PROVISION_PATH)
assert SPEC is not None
provision = importlib.util.module_from_spec(SPEC)
assert SPEC.loader is not None
SPEC.loader.exec_module(provision)

scion_harness = provision.sh


@contextmanager
def temporary_home(path: str):
    old_home = os.environ.get("HOME")
    os.environ["HOME"] = path
    try:
        yield
    finally:
        if old_home is None:
            os.environ.pop("HOME", None)
        else:
            os.environ["HOME"] = old_home


CONFIG_REL = os.path.join(".config", "opencode", "opencode.json")
CLI_CONFIG_REL = os.path.join(".config", "opencode", "cli.json")


def _seed_config(home: str, content: str, rel: str = CONFIG_REL) -> str:
    path = os.path.join(home, rel)
    os.makedirs(os.path.dirname(path), exist_ok=True)
    with open(path, "w", encoding="utf-8") as f:
        f.write(content)
    return path


def _read_config(home: str) -> dict:
    with open(os.path.join(home, CONFIG_REL), "r", encoding="utf-8") as f:
        return json.load(f)


def _read_cli_config(home: str) -> dict:
    with open(os.path.join(home, CLI_CONFIG_REL), "r", encoding="utf-8") as f:
        return json.load(f)


def _load_shipped_model_aliases() -> dict[str, str]:
    """Parse model_aliases from the shipped harnesses/opencode/config.yaml (stdlib-only)."""
    cfg_path = os.path.join(os.path.dirname(__file__), "config.yaml")
    aliases: dict[str, str] = {}
    in_aliases = False
    with open(cfg_path, "r", encoding="utf-8") as f:
        for raw_line in f:
            line = raw_line.split("#", 1)[0].rstrip()
            if not line.strip():
                continue
            if line == "model_aliases:":
                in_aliases = True
                continue
            if in_aliases:
                if not raw_line.startswith((" ", "\t")):
                    break
                key, _, val = line.strip().partition(":")
                if key and val.strip():
                    aliases[key.strip()] = val.strip().strip("\"'")
    return aliases


def _invoke(
    home: str,
    *,
    env_vars: list[str],
    explicit_type: str = "",
    harness_config: dict | None = None,
    mcp_servers: dict | None = None,
    file_secret_files: dict[str, str] | None = None,
    prefetch_return: str | None = None,
) -> dict:
    bundle = os.path.join(home, ".scion", "harness")
    os.makedirs(os.path.join(bundle, "inputs"), exist_ok=True)
    if mcp_servers is not None:
        with open(os.path.join(bundle, "inputs", "mcp-servers.json"), "w", encoding="utf-8") as f:
            json.dump({"mcp_servers": mcp_servers}, f)
    candidates: dict[str, object] = {"env_vars": env_vars}
    if explicit_type:
        candidates["explicit_type"] = explicit_type
    if file_secret_files:
        candidates["file_secret_files"] = file_secret_files
    with open(os.path.join(bundle, "inputs", "auth-candidates.json"), "w", encoding="utf-8") as f:
        json.dump(candidates, f)

    manifest = {
        "harness_bundle_dir": bundle,
        "harness_config": harness_config or {},
        # Never fall back to the real /workspace (ptone/scion#2993).
        "agent_workspace": os.path.join(home, "workspace"),
    }
    # Stub the models.dev prefetch so the tests make no network calls.
    with temporary_home(home), unittest.mock.patch.object(
        provision, "_prefetch_models_catalog", return_value=prefetch_return
    ):
        ctx = scion_harness.ProvisionContext("opencode", manifest)
        provision.provision(ctx)
        env_path = os.path.join(bundle, "outputs", "env.json")
        with open(env_path, "r", encoding="utf-8") as f:
            return json.load(f)


class OpencodeProvisionTest(unittest.TestCase):
    def test_api_key_auth_declares_hooks_usage_source(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            env = _invoke(tmp, env_vars=["ANTHROPIC_API_KEY"])
        self.assertEqual(env["SCION_USAGE_SOURCE"], "hooks")
        self.assertNotIn("OPENCODE_MODELS_PATH", env)

    def test_prefetch_models_catalog_exports_opencode_models_path(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            cache_path = os.path.join(tmp, ".cache", "opencode", "models.json")
            env = _invoke(tmp, env_vars=["ANTHROPIC_API_KEY"], prefetch_return=cache_path)
        self.assertEqual(env["OPENCODE_MODELS_PATH"], cache_path)
        self.assertEqual(env["SCION_USAGE_SOURCE"], "hooks")

    def test_vertex_ai_auth_also_declares_hooks_usage_source(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            with temporary_home(tmp), unittest.mock.patch.dict(
                os.environ,
                {"GOOGLE_CLOUD_PROJECT": "proj-1", "GOOGLE_CLOUD_REGION": "us-central1"},
            ):
                env = _invoke(
                    tmp,
                    env_vars=["GOOGLE_CLOUD_PROJECT", "GOOGLE_CLOUD_REGION"],
                    explicit_type="vertex-ai",
                )
        self.assertEqual(env["SCION_USAGE_SOURCE"], "hooks")
        self.assertEqual(env["GOOGLE_VERTEX_PROJECT"], "proj-1")
        self.assertEqual(env["GOOGLE_CLOUD_PROJECT"], "proj-1")
        self.assertEqual(env["GOOGLE_VERTEX_LOCATION"], "us-central1")
        self.assertEqual(env["GOOGLE_CLOUD_LOCATION"], "us-central1")
        self.assertEqual(env["VERTEX_LOCATION"], "us-central1")
        for legacy_key in ("VERTEXAI_PROJECT", "VERTEXAI_LOCATION", "GOOGLE_CLOUD_REGION"):
            self.assertNotIn(legacy_key, env)

    def test_launch_script_uses_standalone_and_disables_autoupdate(self) -> None:
        launch_path = os.path.join(os.path.dirname(__file__), "home", ".local", "bin", "opencode-launch.sh")
        with open(launch_path, "r", encoding="utf-8") as f:
            script = f.read()
        self.assertIn("OPENCODE_DISABLE_AUTOUPDATE=1", script)
        self.assertIn('exec opencode --standalone "$@"', script)
        self.assertNotIn("SCION_GIT_TOKEN", script)
        self.assertNotIn("credential.helper", script)


class ModelResolutionTest(unittest.TestCase):
    def _resolved_model(
        self, tmp: str, *, scion_model: str | None, harness_config: dict | None = None
    ) -> str | None:
        with unittest.mock.patch.dict(os.environ, {}, clear=False):
            if scion_model is None:
                os.environ.pop("SCION_MODEL", None)
            else:
                os.environ["SCION_MODEL"] = scion_model
            _invoke(tmp, env_vars=["ANTHROPIC_API_KEY"], harness_config=harness_config)
        return _read_config(tmp).get("model")

    def test_no_model_requested_omits_model_key(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            self.assertIsNone(self._resolved_model(tmp, scion_model=None))

    def test_concrete_model_passes_through(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            model = self._resolved_model(tmp, scion_model="anthropic/claude-sonnet-4-5")
            self.assertEqual(model, "anthropic/claude-sonnet-4-5")

    def test_case_sensitive_concrete_model_id_is_preserved(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            case_sensitive_id = "openai/ft:gpt-4o-mini-2024-07-18:my-org::AbC12xYz"
            model = self._resolved_model(tmp, scion_model=case_sensitive_id)
            self.assertEqual(model, case_sensitive_id)

    def test_size_alias_now_resolves_through_model_aliases(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            model = self._resolved_model(
                tmp,
                scion_model="medium",
                harness_config={"model_aliases": {"medium": "anthropic/claude-sonnet-4-5"}},
            )
            self.assertEqual(model, "anthropic/claude-sonnet-4-5")

    def test_shorthand_now_resolves_through_model_aliases(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            model = self._resolved_model(
                tmp,
                scion_model="m",
                harness_config={"model_aliases": {"medium": "anthropic/claude-sonnet-4-5"}},
            )
            self.assertEqual(model, "anthropic/claude-sonnet-4-5")

    def test_shipped_model_aliases_use_provider_model_form_and_provision(self) -> None:
        aliases = _load_shipped_model_aliases()
        for tier in ("small", "medium", "large", "extra-large"):
            self.assertIn(tier, aliases)
            provider, sep, model_id = aliases[tier].partition("/")
            self.assertEqual(sep, "/", f"alias {tier!r} = {aliases[tier]!r} missing provider/")
            self.assertTrue(provider, f"alias {tier!r} has empty provider")
            self.assertTrue(model_id, f"alias {tier!r} has empty model ID")
            with self.subTest(tier=tier), tempfile.TemporaryDirectory() as tmp:
                stderr = io.StringIO()
                with contextlib.redirect_stderr(stderr):
                    got = self._resolved_model(
                        tmp,
                        scion_model=tier,
                        harness_config={"model_aliases": aliases},
                    )
                self.assertEqual(got, aliases[tier])
                self.assertNotIn("not in provider/model form", stderr.getvalue())

    def test_retired_google_vertex_anthropic_model_is_rewritten(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            stderr = io.StringIO()
            with contextlib.redirect_stderr(stderr):
                model = self._resolved_model(
                    tmp,
                    scion_model="google-vertex-anthropic/claude-sonnet-4-5@20250929",
                )
        self.assertEqual(model, "google-vertex/claude-sonnet-4-5@20250929")
        self.assertIn("google-vertex-anthropic", stderr.getvalue())
        self.assertIn("google-vertex/claude-sonnet-4-5@20250929", stderr.getvalue())

    def test_existing_config_retired_provider_models_are_rewritten(self) -> None:
        with tempfile.TemporaryDirectory() as tmp, unittest.mock.patch.dict(os.environ, {}, clear=False):
            os.environ.pop("SCION_MODEL", None)
            _seed_config(
                tmp,
                json.dumps({
                    "model": "google-vertex-anthropic/claude-sonnet-4-5",
                    "agents": {"title": {"model": "google-vertex-anthropic/claude-haiku-4-5"}},
                }),
            )
            stderr = io.StringIO()
            with contextlib.redirect_stderr(stderr):
                _invoke(tmp, env_vars=["ANTHROPIC_API_KEY"])
            config = _read_config(tmp)
        self.assertEqual(config["model"], "google-vertex/claude-sonnet-4-5")
        self.assertEqual(config["agents"]["title"]["model"], "google-vertex/claude-haiku-4-5")
        self.assertEqual(stderr.getvalue().count("retired in opencode 2.0"), 2)


class ConfigSchemaTest(unittest.TestCase):
    """OpenCode 2.x native config schema:
    - opencode.json: mcp.servers, agents.title.model, update: "disable"
    - cli.json: $schema https://opencode.ai/v2/cli.json, theme: {name, mode}
    """

    VERTEX_ENV = {"GOOGLE_CLOUD_PROJECT": "proj-1", "GOOGLE_CLOUD_REGION": "us-central1"}

    def _invoke_vertex(self, tmp: str, *, scion_model: str | None = None) -> None:
        with temporary_home(tmp), unittest.mock.patch.dict(os.environ, self.VERTEX_ENV):
            if scion_model is None:
                os.environ.pop("SCION_MODEL", None)
            else:
                os.environ["SCION_MODEL"] = scion_model
            _invoke(tmp, env_vars=list(self.VERTEX_ENV), explicit_type="vertex-ai")

    def test_mcp_servers_merge_under_mcp_servers_key(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            os.makedirs(os.path.dirname(os.path.join(tmp, CONFIG_REL)))
            with open(os.path.join(tmp, CONFIG_REL), "w", encoding="utf-8") as f:
                json.dump(
                    {
                        "$schema": "https://opencode.ai/config.json",
                        "mcp": {"servers": {"keep": {"disabled": True}}},
                    },
                    f,
                )
            _invoke(
                tmp,
                env_vars=["ANTHROPIC_API_KEY"],
                mcp_servers={
                    "local-tool": {"transport": "stdio", "command": "npx", "args": ["tool"], "env": {"A": "1"}},
                    "remote-tool": {"transport": "sse", "url": "https://example.com/mcp"},
                },
            )
            config = _read_config(tmp)
        self.assertNotIn("mcpServers", config)
        self.assertEqual(config["$schema"], "https://opencode.ai/config.json")
        self.assertEqual(config["update"], "disable")
        self.assertEqual(
            config["mcp"],
            {
                "servers": {
                    "keep": {"disabled": True},
                    "local-tool": {"type": "local", "command": ["npx", "tool"], "environment": {"A": "1"}},
                    "remote-tool": {"type": "remote", "url": "https://example.com/mcp"},
                }
            },
        )

    def test_vertex_writes_v2_provider_schema(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            self._invoke_vertex(tmp)
            config = _read_config(tmp)
        self.assertEqual(config["$schema"], "https://opencode.ai/config.json")
        self.assertEqual(config["update"], "disable")
        self.assertEqual(config["model"], "google-vertex/gemini-2.5-pro")
        self.assertEqual(config["agents"], {"title": {"model": "google-vertex/gemini-2.5-flash"}})
        for legacy in ("small_model", "disabled_providers", "providers", "mcpServers"):
            self.assertNotIn(legacy, config)

    def test_vertex_explicit_model_wins(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            self._invoke_vertex(tmp, scion_model="google-vertex/gemini-2.5-flash-lite")
            config = _read_config(tmp)
        self.assertEqual(config["model"], "google-vertex/gemini-2.5-flash-lite")

    def test_user_model_and_update_setting_kept(self) -> None:
        with tempfile.TemporaryDirectory() as tmp, unittest.mock.patch.dict(os.environ, {}):
            os.environ.pop("SCION_MODEL", None)
            _seed_config(tmp, json.dumps({"model": "openai/gpt-5", "update": "notify"}))
            _invoke(tmp, env_vars=["ANTHROPIC_API_KEY"])
            config = _read_config(tmp)
        self.assertEqual(config["model"], "openai/gpt-5")
        self.assertEqual(config["update"], "notify")

    def test_unparsable_config_is_left_untouched(self) -> None:
        content = '{\n  // keep\n  "update": "disable",\n  "mcp": {"servers": {"keep": {"disabled": true}}},\n}\n'
        with tempfile.TemporaryDirectory() as tmp, unittest.mock.patch.dict(
            os.environ, {"SCION_MODEL": "anthropic/claude-sonnet-4-5"}
        ):
            path = _seed_config(tmp, content)
            stderr = io.StringIO()
            with contextlib.redirect_stderr(stderr):
                _invoke(
                    tmp,
                    env_vars=["ANTHROPIC_API_KEY"],
                    mcp_servers={"remote-tool": {"transport": "sse", "url": "https://example.com/mcp"}},
                )
            with open(path, "r", encoding="utf-8") as f:
                self.assertEqual(f.read(), content)
        self.assertIn("opencode.json", stderr.getvalue())
        self.assertIn("not a plain JSON object and is left unchanged", stderr.getvalue())

    def test_non_object_json_config_is_left_untouched(self) -> None:
        content = "[1]"
        with tempfile.TemporaryDirectory() as tmp, unittest.mock.patch.dict(
            os.environ, {"SCION_MODEL": "anthropic/claude-sonnet-4-5"}
        ):
            path = _seed_config(tmp, content)
            stderr = io.StringIO()
            with contextlib.redirect_stderr(stderr):
                _invoke(tmp, env_vars=["ANTHROPIC_API_KEY"])
            with open(path, "r", encoding="utf-8") as f:
                self.assertEqual(f.read(), content)
        self.assertIn("not a plain JSON object and is left unchanged", stderr.getvalue())

    def test_config_path_that_is_a_directory_is_left_untouched(self) -> None:
        with tempfile.TemporaryDirectory() as tmp, unittest.mock.patch.dict(
            os.environ, {"SCION_MODEL": "anthropic/claude-sonnet-4-5"}
        ):
            path = os.path.join(tmp, CONFIG_REL)
            os.makedirs(path)
            stderr = io.StringIO()
            with contextlib.redirect_stderr(stderr):
                _invoke(
                    tmp,
                    env_vars=["ANTHROPIC_API_KEY"],
                    mcp_servers={"remote-tool": {"transport": "sse", "url": "https://example.com/mcp"}},
                )
            self.assertTrue(os.path.isdir(path))
            self.assertEqual(os.listdir(path), [])
        self.assertIn("is left unchanged", stderr.getvalue())
        self.assertNotIn("model=", stderr.getvalue())

    def test_vertex_default_keeps_user_model_and_title_model(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            _seed_config(
                tmp,
                json.dumps({
                    "model": "google-vertex/gemini-2.5-flash",
                    "agents": {"title": {"model": "google-vertex/x"}},
                }),
            )
            self._invoke_vertex(tmp)
            config = _read_config(tmp)
        self.assertEqual(config["model"], "google-vertex/gemini-2.5-flash")
        self.assertEqual(config["agents"]["title"]["model"], "google-vertex/x")

    def test_model_without_provider_is_not_written(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            _seed_config(tmp, json.dumps({"model": "openai/gpt-5"}))
            with unittest.mock.patch.dict(os.environ, {"SCION_MODEL": "claude-sonnet"}):
                _invoke(tmp, env_vars=["ANTHROPIC_API_KEY"])
            self.assertEqual(_read_config(tmp)["model"], "openai/gpt-5")
        with tempfile.TemporaryDirectory() as tmp:
            self._invoke_vertex(tmp, scion_model="medium")
            self.assertEqual(_read_config(tmp)["model"], "google-vertex/gemini-2.5-pro")

    def test_vertex_defaults_removed_after_switch_to_api_key(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            self._invoke_vertex(tmp, scion_model="google-vertex/gemini-2.5-flash-lite")
            with unittest.mock.patch.dict(os.environ, {"SCION_MODEL": "anthropic/claude-sonnet-4-5"}):
                _invoke(tmp, env_vars=["ANTHROPIC_API_KEY"])
            config = _read_config(tmp)
        self.assertEqual(config["model"], "anthropic/claude-sonnet-4-5")
        self.assertNotIn("agents", config)

    def test_vertex_default_model_removed_after_switch_without_model(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            self._invoke_vertex(tmp)
            with unittest.mock.patch.dict(os.environ, {}):
                os.environ.pop("SCION_MODEL", None)
                _invoke(tmp, env_vars=["ANTHROPIC_API_KEY"])
            config = _read_config(tmp)
        self.assertNotIn("model", config)
        self.assertNotIn("agents", config)

    def test_explicit_vertex_model_kept_after_switch_to_api_key(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            self._invoke_vertex(tmp)
            with unittest.mock.patch.dict(os.environ, {"SCION_MODEL": "google-vertex/gemini-2.5-pro"}):
                _invoke(tmp, env_vars=["ANTHROPIC_API_KEY"])
            config = _read_config(tmp)
        self.assertEqual(config["model"], "google-vertex/gemini-2.5-pro")

    def test_user_agents_title_model_kept_after_switch_to_api_key(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            _seed_config(
                tmp,
                json.dumps({"agents": {"title": {"model": "anthropic/claude-haiku-4-5"}}}),
            )
            _invoke(tmp, env_vars=["ANTHROPIC_API_KEY"])
            config = _read_config(tmp)
        self.assertEqual(config["agents"]["title"]["model"], "anthropic/claude-haiku-4-5")

    def test_unparsable_config_logs_no_success(self) -> None:
        with tempfile.TemporaryDirectory() as tmp, unittest.mock.patch.dict(
            os.environ, {"SCION_MODEL": "anthropic/claude-sonnet-4-5"}
        ):
            _seed_config(tmp, "{ // jsonc\n}\n")
            stderr = io.StringIO()
            with contextlib.redirect_stderr(stderr):
                _invoke(
                    tmp,
                    env_vars=["ANTHROPIC_API_KEY"],
                    mcp_servers={"remote-tool": {"transport": "sse", "url": "https://example.com/mcp"}},
                )
        log = stderr.getvalue()
        self.assertNotIn("applied 1 mcp server", log)
        self.assertIn("failed to write MCP config", log)
        self.assertNotIn("model=", log)
        self.assertIn("method=api-key", log)

    def test_written_model_is_logged(self) -> None:
        with tempfile.TemporaryDirectory() as tmp, unittest.mock.patch.dict(
            os.environ, {"SCION_MODEL": "anthropic/claude-sonnet-4-5"}
        ):
            stderr = io.StringIO()
            with contextlib.redirect_stderr(stderr):
                _invoke(tmp, env_vars=["ANTHROPIC_API_KEY"])
        self.assertIn("method=api-key model=anthropic/claude-sonnet-4-5", stderr.getvalue())

    def test_bare_model_warning_text(self) -> None:
        with tempfile.TemporaryDirectory() as tmp, unittest.mock.patch.dict(
            os.environ, {"SCION_MODEL": "claude-sonnet"}
        ):
            stderr = io.StringIO()
            with contextlib.redirect_stderr(stderr):
                _invoke(tmp, env_vars=["ANTHROPIC_API_KEY"])
            self.assertNotIn("model", _read_config(tmp))
        self.assertIn("is not in provider/model form; model not changed", stderr.getvalue())
        self.assertNotIn("model=", stderr.getvalue())

    def test_scion_mcp_server_replaces_same_name_user_entry(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            _seed_config(
                tmp,
                json.dumps({"mcp": {"servers": {"tool": {"type": "local", "command": ["old"]}}}}),
            )
            _invoke(
                tmp,
                env_vars=["ANTHROPIC_API_KEY"],
                mcp_servers={"tool": {"transport": "sse", "url": "https://example.com/mcp"}},
            )
            config = _read_config(tmp)
        self.assertEqual(
            config["mcp"],
            {"servers": {"tool": {"type": "remote", "url": "https://example.com/mcp"}}},
        )

    def test_model_with_empty_model_part_is_not_written(self) -> None:
        with tempfile.TemporaryDirectory() as tmp, unittest.mock.patch.dict(
            os.environ, {"SCION_MODEL": "anthropic/"}
        ):
            _invoke(tmp, env_vars=["ANTHROPIC_API_KEY"])
            self.assertNotIn("model", _read_config(tmp))

    def test_non_utf8_config_is_left_untouched(self) -> None:
        content = b'{"theme": "\xff"}'
        with tempfile.TemporaryDirectory() as tmp, unittest.mock.patch.dict(
            os.environ, {"SCION_MODEL": "anthropic/claude-sonnet-4-5"}
        ):
            path = _seed_config(tmp, "")
            with open(path, "wb") as f:
                f.write(content)
            with contextlib.redirect_stderr(io.StringIO()):
                _invoke(tmp, env_vars=["ANTHROPIC_API_KEY"])
            with open(path, "rb") as f:
                self.assertEqual(f.read(), content)

    def test_seeded_home_config_uses_v2_cli_json(self) -> None:
        home_dir = os.path.join(os.path.dirname(__file__), "home", ".config", "opencode")
        opencode_path = os.path.join(home_dir, "opencode.json")
        cli_path = os.path.join(home_dir, "cli.json")
        self.assertTrue(os.path.isfile(opencode_path))
        self.assertFalse(os.path.exists(os.path.join(home_dir, "tui.json")))
        self.assertFalse(os.path.exists(os.path.join(home_dir, ".opencode.json")))
        self.assertTrue(os.path.isfile(cli_path))
        with open(opencode_path, "r", encoding="utf-8") as f:
            opencode_cfg = json.load(f)
        self.assertEqual(opencode_cfg.get("update"), "disable")
        self.assertNotIn("theme", opencode_cfg)
        with open(cli_path, "r", encoding="utf-8") as f:
            cli_cfg = json.load(f)
        self.assertEqual(
            cli_cfg,
            {"$schema": "https://opencode.ai/v2/cli.json", "theme": {"name": "matrix", "mode": "system"}},
        )

    def test_provision_seeds_theme_in_cli_json_not_opencode_json(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            _invoke(tmp, env_vars=["ANTHROPIC_API_KEY"])
            config = _read_config(tmp)
            cli = _read_cli_config(tmp)
        self.assertNotIn("theme", config)
        self.assertEqual(
            cli,
            {"$schema": "https://opencode.ai/v2/cli.json", "theme": {"name": "matrix", "mode": "system"}},
        )

    def test_provision_does_not_clobber_existing_cli_json(self) -> None:
        for label, content in (
            ("custom_theme", json.dumps({"theme": {"name": "tokyonight", "mode": "dark"}})),
            ("empty_object", "{}"),
            ("jsonc", '{\n  // user comment\n  "theme": {"name": "opencode", "mode": "system"},\n}\n'),
        ):
            with self.subTest(label=label), tempfile.TemporaryDirectory() as tmp:
                path = _seed_config(tmp, content, CLI_CONFIG_REL)
                _invoke(tmp, env_vars=["ANTHROPIC_API_KEY"])
                with open(path, "r", encoding="utf-8") as f:
                    self.assertEqual(f.read(), content)


class AuthFileImportTest(unittest.TestCase):
    """OpenCode 2.x auth-file provisioning imports OPENCODE_AUTH via
    `opencode auth import --standalone <staged-file>` and cleans up the
    temporary file securely.
    """

    SAMPLE_EXPORT = json.dumps([
        {"id": "cred_1", "integrationID": "anthropic", "value": {"type": "key", "key": "sk-secret-test"}}
    ])

    def test_imports_staged_secret_with_0600_temp_file_and_cleans_up(self) -> None:
        seen: dict[str, object] = {}

        def fake_run(cmd, **kwargs):
            seen["cmd"] = cmd
            seen["env"] = kwargs.get("env", {})
            staged_path = cmd[-1]
            seen["path"] = staged_path
            seen["mode"] = stat.S_IMODE(os.stat(staged_path).st_mode)
            with open(staged_path, "r", encoding="utf-8") as f:
                seen["content"] = f.read()
            return subprocess.CompletedProcess(cmd, 0, stdout="", stderr="")

        with tempfile.TemporaryDirectory() as tmp:
            secret_file = os.path.join(tmp, "staged-secret")
            with open(secret_file, "w", encoding="utf-8") as f:
                f.write(self.SAMPLE_EXPORT)
            with unittest.mock.patch.object(provision.subprocess, "run", side_effect=fake_run):
                _invoke(
                    tmp,
                    env_vars=[],
                    explicit_type="auth-file",
                    file_secret_files={"OPENCODE_AUTH": secret_file},
                )
            self.assertEqual(seen["cmd"][:4], ["opencode", "auth", "import", "--standalone"])
            self.assertEqual(seen["mode"], 0o600)
            self.assertEqual(seen["content"], self.SAMPLE_EXPORT)
            self.assertEqual(seen["env"]["OPENCODE_DISABLE_AUTOUPDATE"], "1")
            # Temp staged file must be removed after import.
            self.assertFalse(os.path.exists(str(seen["path"])))

    def test_cleans_up_temp_file_on_import_failure(self) -> None:
        staged_paths: list[str] = []

        def fake_run(cmd, **kwargs):
            staged_paths.append(cmd[-1])
            return subprocess.CompletedProcess(cmd, 1, stdout="", stderr="invalid credential payload")

        with tempfile.TemporaryDirectory() as tmp:
            secret_file = os.path.join(tmp, "staged-secret")
            with open(secret_file, "w", encoding="utf-8") as f:
                f.write(self.SAMPLE_EXPORT)
            with unittest.mock.patch.object(provision.subprocess, "run", side_effect=fake_run):
                with self.assertRaises(scion_harness.ProvisionError) as cm:
                    _invoke(
                        tmp,
                        env_vars=[],
                        explicit_type="auth-file",
                        file_secret_files={"OPENCODE_AUTH": secret_file},
                    )
            self.assertIn("opencode auth import failed (exit 1)", str(cm.exception))
            self.assertNotIn("sk-secret-test", str(cm.exception))
            self.assertEqual(len(staged_paths), 1)
            self.assertFalse(os.path.exists(staged_paths[0]))

    def test_unlinks_broker_staged_auth_json_before_import(self) -> None:
        # Both when auth.json is referenced directly via file_secret_files and
        # when it is discovered on disk, auth.json must be removed *before*
        # `opencode auth import --standalone` runs so OpenCode 2.x's first-run
        # V1 legacy migration never sees a V2 JSON array at auth.json.
        for label, use_file_secret_map in (("file_secret_map", True), ("disk_only", False)):
            with self.subTest(label=label), tempfile.TemporaryDirectory() as tmp:
                auth_file = os.path.join(tmp, ".local", "share", "opencode", "auth.json")
                os.makedirs(os.path.dirname(auth_file), exist_ok=True)
                with open(auth_file, "w", encoding="utf-8") as f:
                    f.write(self.SAMPLE_EXPORT)

                auth_json_existed_during_import: list[bool] = []

                def fake_run(cmd, **kwargs):
                    auth_json_existed_during_import.append(os.path.exists(auth_file))
                    self.assertTrue(os.path.isfile(cmd[-1]))
                    return subprocess.CompletedProcess(cmd, 0, stdout="", stderr="")

                file_secrets = {"OPENCODE_AUTH": auth_file} if use_file_secret_map else None
                with unittest.mock.patch.object(provision.subprocess, "run", side_effect=fake_run):
                    _invoke(
                        tmp,
                        env_vars=[],
                        explicit_type="auth-file",
                        file_secret_files=file_secrets,
                    )
                self.assertEqual(auth_json_existed_during_import, [False])
                self.assertFalse(os.path.exists(auth_file))

    def test_unlinks_symlinked_auth_json_before_import_without_removing_target(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            target_file = os.path.join(tmp, "mounted-secret.json")
            with open(target_file, "w", encoding="utf-8") as f:
                f.write(self.SAMPLE_EXPORT)
            auth_file = os.path.join(tmp, ".local", "share", "opencode", "auth.json")
            os.makedirs(os.path.dirname(auth_file), exist_ok=True)
            os.symlink(target_file, auth_file)

            symlink_existed_during_import: list[bool] = []

            def fake_run(cmd, **kwargs):
                symlink_existed_during_import.append(os.path.lexists(auth_file))
                self.assertTrue(os.path.isfile(cmd[-1]))
                return subprocess.CompletedProcess(cmd, 0, stdout="", stderr="")

            with unittest.mock.patch.object(provision.subprocess, "run", side_effect=fake_run):
                _invoke(
                    tmp,
                    env_vars=[],
                    explicit_type="auth-file",
                    file_secret_files={"OPENCODE_AUTH": auth_file},
                )
            self.assertEqual(symlink_existed_during_import, [False])
            self.assertFalse(os.path.lexists(auth_file))
            # Unlinking the symlink must leave its target intact.
            self.assertTrue(os.path.isfile(target_file))

    def test_unlinks_broker_staged_auth_json_on_validation_and_import_failure(self) -> None:
        for label, payload in (
            ("empty", "   "),
            ("invalid_json", "{not-json"),
            ("v1_object", json.dumps({"anthropic": {"type": "api", "key": "sk-v1"}})),
        ):
            with self.subTest(label=label), tempfile.TemporaryDirectory() as tmp:
                auth_file = os.path.join(tmp, ".local", "share", "opencode", "auth.json")
                os.makedirs(os.path.dirname(auth_file), exist_ok=True)
                with open(auth_file, "w", encoding="utf-8") as f:
                    f.write(payload)
                with self.assertRaises(scion_harness.ProvisionError):
                    _invoke(
                        tmp,
                        env_vars=[],
                        explicit_type="auth-file",
                        file_secret_files={"OPENCODE_AUTH": auth_file},
                    )
                self.assertFalse(os.path.exists(auth_file))

        with tempfile.TemporaryDirectory() as tmp:
            auth_file = os.path.join(tmp, ".local", "share", "opencode", "auth.json")
            os.makedirs(os.path.dirname(auth_file), exist_ok=True)
            with open(auth_file, "w", encoding="utf-8") as f:
                f.write(self.SAMPLE_EXPORT)
            staged_paths: list[str] = []

            def fake_run(cmd, **kwargs):
                staged_paths.append(cmd[-1])
                self.assertFalse(os.path.exists(auth_file))
                return subprocess.CompletedProcess(cmd, 1, stdout="", stderr="import error")

            with unittest.mock.patch.object(provision.subprocess, "run", side_effect=fake_run):
                with self.assertRaises(scion_harness.ProvisionError):
                    _invoke(
                        tmp,
                        env_vars=[],
                        explicit_type="auth-file",
                        file_secret_files={"OPENCODE_AUTH": auth_file},
                    )
            self.assertFalse(os.path.exists(auth_file))
            self.assertEqual(len(staged_paths), 1)
            self.assertFalse(os.path.exists(staged_paths[0]))

    def test_rejects_v1_object_payload_without_leaking_secret(self) -> None:
        v1_payload = json.dumps({"anthropic": {"type": "api", "key": "sk-v1-secret-value"}})
        with tempfile.TemporaryDirectory() as tmp:
            secret_file = os.path.join(tmp, "staged-secret")
            with open(secret_file, "w", encoding="utf-8") as f:
                f.write(v1_payload)
            with self.assertRaises(scion_harness.ProvisionError) as cm:
                _invoke(
                    tmp,
                    env_vars=[],
                    explicit_type="auth-file",
                    file_secret_files={"OPENCODE_AUTH": secret_file},
                )
        self.assertIn("JSON array exported by OpenCode 2.x", str(cm.exception))
        self.assertNotIn("sk-v1-secret-value", str(cm.exception))

    def test_rejects_empty_or_invalid_json_secret(self) -> None:
        for label, payload in (("empty", "   "), ("invalid_json", "{not-json sk-secret")):
            with self.subTest(label=label), tempfile.TemporaryDirectory() as tmp:
                secret_file = os.path.join(tmp, "staged-secret")
                with open(secret_file, "w", encoding="utf-8") as f:
                    f.write(payload)
                with self.assertRaises(scion_harness.ProvisionError) as cm:
                    _invoke(
                        tmp,
                        env_vars=[],
                        explicit_type="auth-file",
                        file_secret_files={"OPENCODE_AUTH": secret_file},
                    )
                self.assertNotIn("sk-secret", str(cm.exception))

    def test_vertex_defaults_removed_after_switch_to_auth_file(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            vertex_env = {"GOOGLE_CLOUD_PROJECT": "proj-1", "GOOGLE_CLOUD_LOCATION": "us-central1"}
            with temporary_home(tmp), unittest.mock.patch.dict(os.environ, vertex_env):
                os.environ.pop("SCION_MODEL", None)
                _invoke(tmp, env_vars=list(vertex_env), explicit_type="vertex-ai")
            secret_file = os.path.join(tmp, "staged-secret")
            with open(secret_file, "w", encoding="utf-8") as f:
                f.write(self.SAMPLE_EXPORT)
            with unittest.mock.patch.dict(os.environ, {}, clear=False), unittest.mock.patch.object(
                provision.subprocess,
                "run",
                return_value=subprocess.CompletedProcess([], 0, stdout="", stderr=""),
            ):
                os.environ.pop("SCION_MODEL", None)
                _invoke(
                    tmp,
                    env_vars=[],
                    explicit_type="auth-file",
                    file_secret_files={"OPENCODE_AUTH": secret_file},
                )
            config = _read_config(tmp)
        self.assertNotIn("model", config)
        self.assertNotIn("agents", config)


def _write_secrets(home: str, values: dict[str, str]) -> dict[str, str]:
    """Stage env secret files under home; returns name -> path."""
    secrets = os.path.join(home, "secrets")
    os.makedirs(secrets, exist_ok=True)
    paths: dict[str, str] = {}
    for key, value in values.items():
        paths[key] = os.path.join(secrets, key)
        with open(paths[key], "w", encoding="utf-8") as f:
            f.write(value)
    return paths


class VertexLocationPrecedenceTest(unittest.TestCase):
    """GOOGLE_VERTEX_LOCATION > GOOGLE_CLOUD_LOCATION > GOOGLE_CLOUD_REGION > VERTEX_LOCATION,
    and Vertex overlay emits OpenCode 2.x env vars (GOOGLE_VERTEX_PROJECT,
    GOOGLE_CLOUD_PROJECT, GOOGLE_VERTEX_LOCATION, GOOGLE_CLOUD_LOCATION,
    VERTEX_LOCATION) while dropping unset values without ${VAR} placeholders.
    """

    _ALL_VERTEX_ENV = (
        "GOOGLE_VERTEX_PROJECT",
        "GOOGLE_CLOUD_PROJECT",
        "VERTEXAI_PROJECT",
        "GOOGLE_VERTEX_LOCATION",
        "GOOGLE_CLOUD_LOCATION",
        "GOOGLE_CLOUD_REGION",
        "CLOUD_ML_REGION",
        "VERTEX_LOCATION",
    )

    def _overlay(
        self,
        env: dict[str, str],
        *,
        env_vars: list[str] | None = None,
        secrets: dict[str, str] | None = None,
    ) -> tuple[dict[str, str], list[str]]:
        with tempfile.TemporaryDirectory() as tmp:
            bundle = os.path.join(tmp, ".scion", "harness")
            os.makedirs(os.path.join(bundle, "inputs"))
            candidates: dict[str, object] = {
                "env_vars": list(env) if env_vars is None else list(env_vars),
            }
            if secrets:
                candidates["env_secret_files"] = _write_secrets(tmp, secrets)
            with open(os.path.join(bundle, "inputs", "auth-candidates.json"), "w", encoding="utf-8") as f:
                json.dump(candidates, f)
            with unittest.mock.patch.dict(os.environ, {}, clear=False):
                for k in self._ALL_VERTEX_ENV:
                    os.environ.pop(k, None)
                os.environ.update(env)
                ctx = scion_harness.ProvisionContext("opencode", {"harness_bundle_dir": bundle})
                warnings: list[str] = []
                ctx.warn = warnings.append
                return provision._vertex_env_overlay(ctx), warnings

    def test_google_vertex_vars_win_over_google_cloud_vars(self) -> None:
        overlay, warnings = self._overlay({
            "GOOGLE_VERTEX_PROJECT": "proj-vertex",
            "GOOGLE_CLOUD_PROJECT": "proj-cloud",
            "GOOGLE_VERTEX_LOCATION": "global",
            "GOOGLE_CLOUD_LOCATION": "us-central1",
        })
        self.assertEqual(overlay, {
            "GOOGLE_VERTEX_PROJECT": "proj-vertex",
            "GOOGLE_CLOUD_PROJECT": "proj-vertex",
            "GOOGLE_VERTEX_LOCATION": "global",
            "GOOGLE_CLOUD_LOCATION": "global",
            "VERTEX_LOCATION": "global",
        })
        self.assertEqual(warnings, [])

    def test_location_wins_over_region_with_warning(self) -> None:
        overlay, warnings = self._overlay({
            "GOOGLE_CLOUD_PROJECT": "proj-1",
            "GOOGLE_CLOUD_REGION": "us-central1",
            "GOOGLE_CLOUD_LOCATION": "europe-west4",
        })
        self.assertEqual(overlay, {
            "GOOGLE_VERTEX_PROJECT": "proj-1",
            "GOOGLE_CLOUD_PROJECT": "proj-1",
            "GOOGLE_VERTEX_LOCATION": "europe-west4",
            "GOOGLE_CLOUD_LOCATION": "europe-west4",
            "VERTEX_LOCATION": "europe-west4",
        })
        self.assertEqual(len(warnings), 1)
        self.assertIn("GOOGLE_CLOUD_REGION", warnings[0])

    def test_region_alone(self) -> None:
        overlay, warnings = self._overlay({"GOOGLE_CLOUD_PROJECT": "proj-1", "GOOGLE_CLOUD_REGION": "us-central1"})
        self.assertEqual(overlay["GOOGLE_VERTEX_LOCATION"], "us-central1")
        self.assertEqual(overlay["GOOGLE_CLOUD_LOCATION"], "us-central1")
        self.assertEqual(overlay["VERTEX_LOCATION"], "us-central1")
        self.assertNotIn("GOOGLE_CLOUD_REGION", overlay)
        self.assertEqual(warnings, [])

    def test_location_beats_vertex_location(self) -> None:
        overlay, warnings = self._overlay({
            "GOOGLE_CLOUD_PROJECT": "proj-1",
            "VERTEX_LOCATION": "asia-east1",
            "GOOGLE_CLOUD_LOCATION": "europe-west4",
        })
        self.assertEqual(overlay["GOOGLE_VERTEX_LOCATION"], "europe-west4")
        self.assertEqual(overlay["GOOGLE_CLOUD_LOCATION"], "europe-west4")
        self.assertEqual(overlay["VERTEX_LOCATION"], "europe-west4")
        self.assertEqual(warnings, [])

    def test_cloud_ml_region_not_read(self) -> None:
        overlay, warnings = self._overlay({
            "GOOGLE_CLOUD_PROJECT": "proj-1",
            "CLOUD_ML_REGION": "europe-west4",
            "VERTEX_LOCATION": "asia-east1",
        })
        self.assertEqual(overlay["GOOGLE_VERTEX_LOCATION"], "asia-east1")
        self.assertEqual(overlay["VERTEX_LOCATION"], "asia-east1")
        self.assertEqual(warnings, [])

    def test_unset_candidates_are_omitted_without_placeholders(self) -> None:
        overlay, warnings = self._overlay(
            {},
            env_vars=["GOOGLE_CLOUD_PROJECT", "GOOGLE_CLOUD_REGION", "GOOGLE_CLOUD_LOCATION"],
        )
        self.assertEqual(overlay, {})
        self.assertEqual(warnings, [])

        with tempfile.TemporaryDirectory() as tmp:
            with unittest.mock.patch.dict(os.environ, {}, clear=False):
                for k in self._ALL_VERTEX_ENV:
                    os.environ.pop(k, None)
                env = _invoke(
                    tmp,
                    env_vars=["GOOGLE_CLOUD_PROJECT", "GOOGLE_CLOUD_REGION"],
                    explicit_type="vertex-ai",
                )
        self.assertEqual(env, {"SCION_USAGE_SOURCE": "hooks"})

    def test_staged_secret_wins_over_process_env(self) -> None:
        overlay, warnings = self._overlay(
            {"GOOGLE_CLOUD_PROJECT": "proj-env", "GOOGLE_CLOUD_LOCATION": "loc-env"},
            env_vars=["GOOGLE_CLOUD_PROJECT", "GOOGLE_CLOUD_LOCATION"],
            secrets={"GOOGLE_CLOUD_PROJECT": "proj-staged", "GOOGLE_CLOUD_LOCATION": "loc-staged"},
        )
        self.assertEqual(overlay, {
            "GOOGLE_VERTEX_PROJECT": "proj-staged",
            "GOOGLE_CLOUD_PROJECT": "proj-staged",
            "GOOGLE_VERTEX_LOCATION": "loc-staged",
            "GOOGLE_CLOUD_LOCATION": "loc-staged",
            "VERTEX_LOCATION": "loc-staged",
        })
        self.assertEqual(warnings, [])

    def test_staged_secret_location_conflict_warns(self) -> None:
        overlay, warnings = self._overlay(
            {"GOOGLE_CLOUD_LOCATION": "same-env", "GOOGLE_CLOUD_REGION": "same-env"},
            env_vars=["GOOGLE_CLOUD_PROJECT", "GOOGLE_CLOUD_REGION", "GOOGLE_CLOUD_LOCATION"],
            secrets={
                "GOOGLE_CLOUD_PROJECT": "proj-staged",
                "GOOGLE_CLOUD_REGION": "us-central1",
                "GOOGLE_CLOUD_LOCATION": "europe-west4",
            },
        )
        self.assertEqual(overlay["GOOGLE_VERTEX_LOCATION"], "europe-west4")
        self.assertEqual(overlay["GOOGLE_CLOUD_LOCATION"], "europe-west4")
        self.assertEqual(overlay["VERTEX_LOCATION"], "europe-west4")
        self.assertEqual(len(warnings), 1)
        self.assertIn("GOOGLE_CLOUD_REGION", warnings[0])

    def test_google_vertex_project_without_location_value_omits_location_keys(self) -> None:
        overlay, warnings = self._overlay(
            {"GOOGLE_VERTEX_PROJECT": "proj-vertex"},
            env_vars=["GOOGLE_VERTEX_PROJECT", "GOOGLE_CLOUD_LOCATION"],
        )
        self.assertEqual(overlay, {
            "GOOGLE_VERTEX_PROJECT": "proj-vertex",
            "GOOGLE_CLOUD_PROJECT": "proj-vertex",
        })
        self.assertEqual(warnings, [])

    def test_read_vertex_rejects_credential_names(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            bundle = os.path.join(tmp, ".scion", "harness")
            os.makedirs(os.path.join(bundle, "inputs"))
            with open(os.path.join(bundle, "inputs", "auth-candidates.json"), "w", encoding="utf-8") as f:
                json.dump({"env_vars": ["ANTHROPIC_API_KEY", "OPENAI_API_KEY", "CLOUD_ML_REGION", "VERTEXAI_PROJECT"]}, f)
            ctx = scion_harness.ProvisionContext("opencode", {"harness_bundle_dir": bundle})
            for name in ("ANTHROPIC_API_KEY", "OPENAI_API_KEY", "CLOUD_ML_REGION", "VERTEXAI_PROJECT"):
                with self.subTest(name=name), self.assertRaises(ValueError):
                    provision._read_vertex(ctx, name)

    def test_secret_file_only_location_not_compared(self) -> None:
        overlay, warnings = self._overlay(
            {"GOOGLE_CLOUD_PROJECT": "proj-1", "GOOGLE_CLOUD_REGION": "us-central1"},
            env_vars=["GOOGLE_CLOUD_PROJECT", "GOOGLE_CLOUD_REGION"],
            secrets={"GOOGLE_CLOUD_LOCATION": "europe-west4"},
        )
        self.assertEqual(overlay, {
            "GOOGLE_VERTEX_PROJECT": "proj-1",
            "GOOGLE_CLOUD_PROJECT": "proj-1",
            "GOOGLE_VERTEX_LOCATION": "us-central1",
            "GOOGLE_CLOUD_LOCATION": "us-central1",
            "VERTEX_LOCATION": "us-central1",
        })
        self.assertEqual(warnings, [])


class OpenCodeRemoteMcpHeaderTest(unittest.TestCase):
    """ptone/scion#12923: remote MCP static bearer uses oauth:false and {env:VAR}."""

    def test_static_bearer_env_var_emits_oauth_false_and_env_interpolation(self) -> None:
        secret_token = "sct_super_secret_bearer_token_value"
        for transport in ("streamable-http", "sse"):
            with self.subTest(transport=transport):
                with tempfile.TemporaryDirectory() as tmp, unittest.mock.patch.dict(
                    os.environ, {"SCION_MCP_TOKEN": secret_token}
                ):
                    _invoke(
                        tmp,
                        env_vars=["ANTHROPIC_API_KEY"],
                        mcp_servers={
                            "scion": {
                                "transport": transport,
                                "url": "https://hub.example.com/mcp",
                                "headers": {
                                    "Authorization": "Bearer ${SCION_MCP_TOKEN}",
                                    "X-Client": "scion",
                                },
                            },
                        },
                    )
                    config_path = os.path.join(tmp, CONFIG_REL)
                    with open(config_path, "r", encoding="utf-8") as f:
                        raw = f.read()
                    config = json.loads(raw)

                self.assertNotIn(secret_token, raw)
                self.assertNotIn("${SCION_MCP_TOKEN}", raw)
                entry = config["mcp"]["servers"]["scion"]
                self.assertEqual(
                    entry,
                    {
                        "type": "remote",
                        "url": "https://hub.example.com/mcp",
                        "oauth": False,
                        "headers": {
                            "Authorization": "Bearer {env:SCION_MCP_TOKEN}",
                            "X-Client": "scion",
                        },
                    },
                )

    def test_static_bearer_case_insensitive_and_native_env_syntax(self) -> None:
        for header_name, header_val, want_val in (
            ("authorization", "bearer ${MY_TOKEN}", "bearer {env:MY_TOKEN}"),
            ("AUTHORIZATION", "BEARER  ${UPPER_TOKEN}", "BEARER  {env:UPPER_TOKEN}"),
            ("Authorization", "Bearer {env:ALREADY_NATIVE}", "Bearer {env:ALREADY_NATIVE}"),
            ("Authorization", "Bearer static-literal-token", "Bearer static-literal-token"),
        ):
            with self.subTest(header=header_name, val=header_val):
                entry = provision._translate_mcp_server(
                    "scion",
                    {
                        "transport": "streamable-http",
                        "url": "https://hub.example.com/mcp",
                        "headers": {header_name: header_val},
                    },
                )
                self.assertIsNotNone(entry)
                assert entry is not None
                self.assertIs(entry["oauth"], False)
                self.assertEqual(entry["headers"][header_name], want_val)

    def test_non_bearer_headers_translate_env_vars_without_forcing_oauth_false(self) -> None:
        secret_fed = "fed_jwt_secret_value"
        with tempfile.TemporaryDirectory() as tmp, unittest.mock.patch.dict(
            os.environ, {"MCP_FEDERATION_TOKEN": secret_fed}
        ):
            _invoke(
                tmp,
                env_vars=["ANTHROPIC_API_KEY"],
                mcp_servers={
                    "federated": {
                        "transport": "streamable-http",
                        "url": "https://hub.example.com/mcp",
                        "headers": {
                            "X-Scion-Federation-Token": "${MCP_FEDERATION_TOKEN}",
                            "X-Client": "scion",
                        },
                    },
                },
            )
            config_path = os.path.join(tmp, CONFIG_REL)
            with open(config_path, "r", encoding="utf-8") as f:
                raw = f.read()
            config = json.loads(raw)

        self.assertNotIn(secret_fed, raw)
        self.assertNotIn("${MCP_FEDERATION_TOKEN}", raw)
        entry = config["mcp"]["servers"]["federated"]
        self.assertNotIn("oauth", entry)
        self.assertEqual(
            entry["headers"],
            {
                "X-Scion-Federation-Token": "{env:MCP_FEDERATION_TOKEN}",
                "X-Client": "scion",
            },
        )


if __name__ == "__main__":
    unittest.main()
