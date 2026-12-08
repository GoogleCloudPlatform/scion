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
TUI_CONFIG_REL = os.path.join(".config", "opencode", "tui.json")
TUI_CONFIG_JSONC_REL = os.path.join(".config", "opencode", "tui.jsonc")


def _seed_config(home: str, content: str, rel: str = CONFIG_REL) -> str:
    path = os.path.join(home, rel)
    os.makedirs(os.path.dirname(path), exist_ok=True)
    with open(path, "w", encoding="utf-8") as f:
        f.write(content)
    return path


def _read_config(home: str) -> dict:
    with open(os.path.join(home, CONFIG_REL), "r", encoding="utf-8") as f:
        return json.load(f)


def _read_tui_config(home: str) -> dict:
    with open(os.path.join(home, TUI_CONFIG_REL), "r", encoding="utf-8") as f:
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
) -> dict:
    bundle = os.path.join(home, ".scion", "harness")
    os.makedirs(os.path.join(bundle, "inputs"), exist_ok=True)
    if mcp_servers is not None:
        with open(os.path.join(bundle, "inputs", "mcp-servers.json"), "w", encoding="utf-8") as f:
            json.dump({"mcp_servers": mcp_servers}, f)
    candidates = {"env_vars": env_vars}
    if explicit_type:
        candidates["explicit_type"] = explicit_type
    with open(os.path.join(bundle, "inputs", "auth-candidates.json"), "w", encoding="utf-8") as f:
        json.dump(candidates, f)

    manifest = {
        "harness_bundle_dir": bundle,
        "harness_config": harness_config or {},
        # Never fall back to the real /workspace (ptone/scion#2993).
        "agent_workspace": os.path.join(home, "workspace"),
    }
    # Stub the models.dev prefetch so the tests make no network calls.
    with temporary_home(home), unittest.mock.patch.object(provision, "_prefetch_models_catalog"):
        ctx = scion_harness.ProvisionContext("opencode", manifest)
        provision.provision(ctx)
        env_path = os.path.join(bundle, "outputs", "env.json")
        with open(env_path, "r", encoding="utf-8") as f:
            return json.load(f)


class OpencodeProvisionTest(unittest.TestCase):
    def test_api_key_auth_declares_hooks_usage_source(self) -> None:
        # OpenCode has no native OTel usage signal (config.yaml's
        # capabilities.telemetry.native_emitter is "no"), so usage comes from
        # hooks (design D9/D10, ptone/scion#2053 phase 3b). This is the D10
        # opt-in: the fixture-backed mapping in dialect.yaml is what makes
        # publishing hook usage for this harness allowed at all.
        with tempfile.TemporaryDirectory() as tmp:
            env = _invoke(tmp, env_vars=["ANTHROPIC_API_KEY"])
        self.assertEqual(env["SCION_USAGE_SOURCE"], "hooks")

    def test_vertex_ai_auth_also_declares_hooks_usage_source(self) -> None:
        # _vertex_env_overlay used to *replace* the env dict outright, which
        # would have silently dropped SCION_USAGE_SOURCE for every vertex-ai
        # agent. Pin that the vertex path merges instead.
        with tempfile.TemporaryDirectory() as tmp:
            with temporary_home(tmp), unittest.mock.patch.dict(
                os.environ,
                {"GOOGLE_CLOUD_PROJECT": "proj-1", "GOOGLE_CLOUD_REGION": "us-central1"},
            ):
                env = _invoke(tmp, env_vars=["GOOGLE_CLOUD_PROJECT", "GOOGLE_CLOUD_REGION"], explicit_type="vertex-ai")
        self.assertEqual(env["SCION_USAGE_SOURCE"], "hooks")
        self.assertEqual(env["VERTEXAI_PROJECT"], "proj-1")
        self.assertEqual(env["GOOGLE_CLOUD_PROJECT"], "proj-1")
        self.assertEqual(env["VERTEX_LOCATION"], "us-central1")
        self.assertEqual(env["GOOGLE_CLOUD_REGION"], "us-central1")
        self.assertEqual(env["VERTEXAI_LOCATION"], "us-central1")


class ModelResolutionTest(unittest.TestCase):
    """provision() used to read the dead ctx.model_resolution manifest field
    (the Go side never populates it — see G3 in the generalization audit)
    before falling through to the raw SCION_MODEL env var, with no
    model_aliases mapping at all. It now calls the shared
    scion_harness.resolve_model(ctx) helper.
    """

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
        """R1 of the round-1 review: a concrete model ID's case must survive
        resolve_model unchanged. SCION_MODEL can arrive un-normalized from an
        explicit source Go never touches (a template/hub `env:` block, or
        `--env SCION_MODEL=...`) — Go's run.go::reResolveModelAlias only
        rewrites tier names, not concrete ones. OpenAI fine-tuned model IDs
        carry a mixed-case suffix and OpenCode authenticates with
        OPENAI_API_KEY, so this is a real path, not a hypothetical.
        """
        with tempfile.TemporaryDirectory() as tmp:
            case_sensitive_id = "openai/ft:gpt-4o-mini-2024-07-18:my-org::AbC12xYz"
            model = self._resolved_model(tmp, scion_model=case_sensitive_id)
            self.assertEqual(model, case_sensitive_id)

    def test_size_alias_now_resolves_through_model_aliases(self) -> None:
        """Behavior difference from before G3: a bare size alias used to be
        written into the config verbatim (e.g. "medium") because the
        dead ctx.model_resolution read always fell through to the raw
        SCION_MODEL value with no alias lookup. resolve_model now maps it
        through this harness's own config.yaml model_aliases.
        """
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
        # ptone/scion#2706: shipped config.yaml model_aliases must be in
        # provider/model form so opencode 1.x accepts resolved size tiers.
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


class ConfigSchemaTest(unittest.TestCase):
    """ptone/scion#2679: opencode 1.x (sst/opencode) loads only
    config.json, opencode.json and opencode.jsonc from ~/.config/opencode
    (packages/opencode/src/config/config.ts in v1.18.34). The provisioner
    used to write ~/.config/opencode/.opencode.json with the legacy
    Go-opencode keys (mcpServers, providers, agents), which the installed
    CLI never reads.
    """

    VERTEX_ENV = {"GOOGLE_CLOUD_PROJECT": "proj-1", "GOOGLE_CLOUD_REGION": "us-central1"}

    def _invoke_vertex(self, tmp: str, *, scion_model: str | None = None) -> None:
        with temporary_home(tmp), unittest.mock.patch.dict(os.environ, self.VERTEX_ENV):
            if scion_model is None:
                os.environ.pop("SCION_MODEL", None)
            else:
                os.environ["SCION_MODEL"] = scion_model
            _invoke(tmp, env_vars=list(self.VERTEX_ENV), explicit_type="vertex-ai")

    def test_legacy_dotfile_is_not_written(self) -> None:
        with tempfile.TemporaryDirectory() as tmp, unittest.mock.patch.dict(
            os.environ, {"SCION_MODEL": "anthropic/claude-sonnet-4-5"}
        ):
            _invoke(tmp, env_vars=["ANTHROPIC_API_KEY"])
            self.assertTrue(os.path.isfile(os.path.join(tmp, CONFIG_REL)))
            self.assertFalse(os.path.exists(os.path.join(tmp, ".config", "opencode", ".opencode.json")))

    def test_mcp_servers_merge_under_mcp_key(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            os.makedirs(os.path.dirname(os.path.join(tmp, CONFIG_REL)))
            with open(os.path.join(tmp, CONFIG_REL), "w", encoding="utf-8") as f:
                json.dump({"$schema": "https://opencode.ai/config.json", "mcp": {"keep": {"enabled": False}}}, f)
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
        self.assertEqual(
            config["mcp"],
            {
                "keep": {"enabled": False},
                "local-tool": {"type": "local", "command": ["npx", "tool"], "environment": {"A": "1"}},
                "remote-tool": {"type": "remote", "url": "https://example.com/mcp"},
            },
        )

    def test_vertex_writes_current_provider_schema(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            self._invoke_vertex(tmp)
            config = _read_config(tmp)
        self.assertEqual(config["$schema"], "https://opencode.ai/config.json")
        self.assertEqual(config["model"], "google-vertex/gemini-2.5-pro")
        self.assertEqual(config["small_model"], "google-vertex/gemini-2.5-flash")
        self.assertIn("github-copilot", config["disabled_providers"])
        for legacy in ("providers", "agents", "mcpServers"):
            self.assertNotIn(legacy, config)

    def test_vertex_explicit_model_wins(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            self._invoke_vertex(tmp, scion_model="google-vertex/gemini-2.5-flash-lite")
            config = _read_config(tmp)
        self.assertEqual(config["model"], "google-vertex/gemini-2.5-flash-lite")

    def test_user_model_kept_when_no_model_resolves(self) -> None:
        # R1: with no SCION_MODEL, a model already in opencode.json stays.
        with tempfile.TemporaryDirectory() as tmp, unittest.mock.patch.dict(os.environ, {}):
            os.environ.pop("SCION_MODEL", None)
            _seed_config(tmp, json.dumps({"model": "openai/gpt-5", "theme": "x"}))
            _invoke(tmp, env_vars=["ANTHROPIC_API_KEY"])
            config = _read_config(tmp)
        self.assertEqual(config["model"], "openai/gpt-5")
        self.assertEqual(config["theme"], "x")

    def test_unparsable_config_is_left_untouched(self) -> None:
        # R2: opencode reads this file as JSONC, so a file json.load
        # rejects must not be replaced.
        content = '{\n  // keep\n  "theme": "x",\n  "mcp": {"keep": {"enabled": false}},\n}\n'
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
        # RV3-N2: valid JSON that is not an object is left as it is.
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
        # F1: a config path that is not a regular file is unusable; it is
        # left in place with a warning instead of failing provision.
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

    def test_vertex_default_keeps_user_model(self) -> None:
        # R3: the Vertex default must not overwrite a model the user set.
        with tempfile.TemporaryDirectory() as tmp:
            _seed_config(tmp, json.dumps({"model": "google-vertex/gemini-2.5-flash", "small_model": "google-vertex/x"}))
            self._invoke_vertex(tmp)
            config = _read_config(tmp)
        self.assertEqual(config["model"], "google-vertex/gemini-2.5-flash")
        # O1: a user small_model is kept too.
        self.assertEqual(config["small_model"], "google-vertex/x")

    def test_model_without_provider_is_not_written(self) -> None:
        # R4: bare model names such as "claude-sonnet" cannot be parsed by
        # opencode as provider/model and must not overwrite an existing model.
        with tempfile.TemporaryDirectory() as tmp:
            _seed_config(tmp, json.dumps({"model": "openai/gpt-5"}))
            with unittest.mock.patch.dict(os.environ, {"SCION_MODEL": "claude-sonnet"}):
                _invoke(tmp, env_vars=["ANTHROPIC_API_KEY"])
            self.assertEqual(_read_config(tmp)["model"], "openai/gpt-5")
        with tempfile.TemporaryDirectory() as tmp:
            self._invoke_vertex(tmp, scion_model="medium")
            self.assertEqual(_read_config(tmp)["model"], "google-vertex/gemini-2.5-pro")

    def test_vertex_defaults_removed_after_switch_to_api_key(self) -> None:
        # O2: Vertex defaults written by an earlier provision are removed
        # when the agent now uses another auth method.
        with tempfile.TemporaryDirectory() as tmp:
            self._invoke_vertex(tmp, scion_model="google-vertex/gemini-2.5-flash-lite")
            with unittest.mock.patch.dict(os.environ, {"SCION_MODEL": "anthropic/claude-sonnet-4-5"}):
                _invoke(tmp, env_vars=["ANTHROPIC_API_KEY"])
            config = _read_config(tmp)
        self.assertEqual(config["model"], "anthropic/claude-sonnet-4-5")
        self.assertNotIn("small_model", config)
        self.assertNotIn("disabled_providers", config)

    def test_vertex_default_model_removed_after_switch_without_model(self) -> None:
        # RV2-R1: with no SCION_MODEL after a switch away from vertex-ai,
        # the Vertex default model is removed (opencode cannot load it).
        with tempfile.TemporaryDirectory() as tmp:
            self._invoke_vertex(tmp)
            with unittest.mock.patch.dict(os.environ, {}):
                os.environ.pop("SCION_MODEL", None)
                _invoke(tmp, env_vars=["ANTHROPIC_API_KEY"])
            config = _read_config(tmp)
        self.assertNotIn("model", config)
        self.assertNotIn("small_model", config)

    def test_explicit_vertex_model_kept_after_switch_to_api_key(self) -> None:
        # RV3-N1: an explicit SCION_MODEL equal to the Vertex default is
        # still written on a non-vertex auth method.
        with tempfile.TemporaryDirectory() as tmp:
            self._invoke_vertex(tmp)
            with unittest.mock.patch.dict(os.environ, {"SCION_MODEL": "google-vertex/gemini-2.5-pro"}):
                _invoke(tmp, env_vars=["ANTHROPIC_API_KEY"])
            config = _read_config(tmp)
        self.assertEqual(config["model"], "google-vertex/gemini-2.5-pro")
        with tempfile.TemporaryDirectory() as tmp:
            with unittest.mock.patch.dict(os.environ, {"SCION_MODEL": "google-vertex/gemini-2.5-pro"}):
                _invoke(tmp, env_vars=["ANTHROPIC_API_KEY"])
            config = _read_config(tmp)
        self.assertEqual(config["model"], "google-vertex/gemini-2.5-pro")

    def test_user_values_kept_after_switch_to_api_key(self) -> None:
        # O2: values that differ from the Vertex defaults are user values.
        with tempfile.TemporaryDirectory() as tmp:
            _seed_config(
                tmp,
                json.dumps({"small_model": "anthropic/claude-haiku-4-5", "disabled_providers": ["github-copilot", "x"]}),
            )
            _invoke(tmp, env_vars=["ANTHROPIC_API_KEY"])
            config = _read_config(tmp)
        self.assertEqual(config["small_model"], "anthropic/claude-haiku-4-5")
        self.assertEqual(config["disabled_providers"], ["github-copilot", "x"])

    def test_legacy_seed_dotfile_is_removed(self) -> None:
        # O3: the old seed content is removed; anything else is kept.
        legacy_rel = os.path.join(".config", "opencode", ".opencode.json")
        seed = '{\n  "$schema": "https://opencode.ai/config.json",\n  "theme": "matrix"\n}'
        with tempfile.TemporaryDirectory() as tmp:
            path = _seed_config(tmp, seed, legacy_rel)
            _invoke(tmp, env_vars=["ANTHROPIC_API_KEY"])
            self.assertFalse(os.path.exists(path))
        with tempfile.TemporaryDirectory() as tmp:
            path = _seed_config(tmp, json.dumps({"theme": "matrix", "mcpServers": {}}), legacy_rel)
            _invoke(tmp, env_vars=["ANTHROPIC_API_KEY"])
            self.assertTrue(os.path.exists(path))

    def test_legacy_user_dotfile_kept_with_notice(self) -> None:
        # RV2-O1: a kept legacy file gets one notice; the seed gets none.
        legacy_rel = os.path.join(".config", "opencode", ".opencode.json")
        with tempfile.TemporaryDirectory() as tmp:
            _seed_config(tmp, json.dumps({"theme": "x"}), legacy_rel)
            stderr = io.StringIO()
            with contextlib.redirect_stderr(stderr):
                _invoke(tmp, env_vars=["ANTHROPIC_API_KEY"])
        self.assertEqual(stderr.getvalue().count("not read by opencode 1.x"), 1)
        self.assertIn("move any settings you added to opencode.json", stderr.getvalue())
        # RV3-N2: an unparsable (JSONC) legacy file is kept with the notice.
        jsonc = '{\n  // keep\n  "theme": "x",\n}\n'
        with tempfile.TemporaryDirectory() as tmp:
            path = _seed_config(tmp, jsonc, legacy_rel)
            stderr = io.StringIO()
            with contextlib.redirect_stderr(stderr):
                _invoke(tmp, env_vars=["ANTHROPIC_API_KEY"])
            with open(path, "r", encoding="utf-8") as f:
                self.assertEqual(f.read(), jsonc)
        self.assertEqual(stderr.getvalue().count("not read by opencode 1.x"), 1)
        with tempfile.TemporaryDirectory() as tmp:
            stderr = io.StringIO()
            with contextlib.redirect_stderr(stderr):
                _invoke(tmp, env_vars=["ANTHROPIC_API_KEY"])
        self.assertNotIn("not read by opencode", stderr.getvalue())

    def test_unparsable_config_logs_no_success(self) -> None:
        # RV2-N2: no "applied N mcp server(s)" and no "model=" when the
        # file is left unchanged.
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
        # RV2-N3: the warning does not claim a configured model exists.
        with tempfile.TemporaryDirectory() as tmp, unittest.mock.patch.dict(
            os.environ, {"SCION_MODEL": "claude-sonnet"}
        ):
            stderr = io.StringIO()
            with contextlib.redirect_stderr(stderr):
                _invoke(tmp, env_vars=["ANTHROPIC_API_KEY"])
            self.assertNotIn("model", _read_config(tmp))
        self.assertIn("is not in provider/model form; model not changed", stderr.getvalue())
        self.assertNotIn("model=", stderr.getvalue())

    def test_vertex_appends_to_user_disabled_providers(self) -> None:
        # RV2-N4 (Mh): a user list is extended, not replaced.
        with tempfile.TemporaryDirectory() as tmp:
            _seed_config(tmp, json.dumps({"disabled_providers": ["x"]}))
            self._invoke_vertex(tmp)
            config = _read_config(tmp)
        self.assertEqual(config["disabled_providers"], ["x", "github-copilot"])

    def test_scion_mcp_server_replaces_same_name_user_entry(self) -> None:
        # RV2-N4 (Mc): a scion server wins over a user entry of that name.
        with tempfile.TemporaryDirectory() as tmp:
            _seed_config(tmp, json.dumps({"mcp": {"tool": {"type": "local", "command": ["old"]}}}))
            _invoke(
                tmp,
                env_vars=["ANTHROPIC_API_KEY"],
                mcp_servers={"tool": {"transport": "sse", "url": "https://example.com/mcp"}},
            )
            config = _read_config(tmp)
        self.assertEqual(config["mcp"], {"tool": {"type": "remote", "url": "https://example.com/mcp"}})

    def test_vertex_defaults_removed_after_switch_to_auth_file(self) -> None:
        # RV2-N4 (Mg): the O2 cleanup also runs for auth-file.
        with tempfile.TemporaryDirectory() as tmp:
            self._invoke_vertex(tmp)
            auth = os.path.join(tmp, ".local", "share", "opencode", "auth.json")
            os.makedirs(os.path.dirname(auth))
            with open(auth, "w", encoding="utf-8") as f:
                f.write("{}")
            with unittest.mock.patch.dict(os.environ, {}):
                os.environ.pop("SCION_MODEL", None)
                _invoke(tmp, env_vars=[], explicit_type="auth-file")
            config = _read_config(tmp)
        for key in ("model", "small_model", "disabled_providers"):
            self.assertNotIn(key, config)

    def test_model_with_empty_model_part_is_not_written(self) -> None:
        # RV2-N4 (Md): "anthropic/" has no model part.
        with tempfile.TemporaryDirectory() as tmp, unittest.mock.patch.dict(
            os.environ, {"SCION_MODEL": "anthropic/"}
        ):
            _invoke(tmp, env_vars=["ANTHROPIC_API_KEY"])
            self.assertNotIn("model", _read_config(tmp))

    def test_non_utf8_config_is_left_untouched(self) -> None:
        # RV2-N4 (Mi): a file that is not UTF-8 is not replaced.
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

    def test_seeded_home_config_uses_loaded_filename(self) -> None:
        home_dir = os.path.join(os.path.dirname(__file__), "home", ".config", "opencode")
        opencode_path = os.path.join(home_dir, "opencode.json")
        tui_path = os.path.join(home_dir, "tui.json")
        self.assertTrue(os.path.isfile(opencode_path))
        self.assertFalse(os.path.exists(os.path.join(home_dir, ".opencode.json")))
        self.assertTrue(os.path.isfile(tui_path))
        with open(opencode_path, "r", encoding="utf-8") as f:
            opencode_cfg = json.load(f)
        self.assertNotIn("theme", opencode_cfg)
        with open(tui_path, "r", encoding="utf-8") as f:
            tui_cfg = json.load(f)
        self.assertEqual(tui_cfg, {"$schema": "https://opencode.ai/tui.json", "theme": "matrix"})

    def test_provision_seeds_theme_in_tui_json_not_opencode_json(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            _invoke(tmp, env_vars=["ANTHROPIC_API_KEY"])
            config = _read_config(tmp)
            tui = _read_tui_config(tmp)
        self.assertNotIn("theme", config)
        self.assertEqual(tui, {"$schema": "https://opencode.ai/tui.json", "theme": "matrix"})

    def test_provision_does_not_clobber_existing_tui_json(self) -> None:
        # Regular JSON file (even without theme or with custom theme), JSONC,
        # and tui.jsonc must all be left untouched.
        for label, rel, content in (
            ("custom_theme", TUI_CONFIG_REL, json.dumps({"theme": "tokyonight", "diff_style": "stacked"})),
            ("no_theme", TUI_CONFIG_REL, "{}"),
            ("jsonc", TUI_CONFIG_REL, '{\n  // user comment\n  "theme": "system",\n}\n'),
            ("tui_jsonc", TUI_CONFIG_JSONC_REL, '{\n  // user tui.jsonc\n  "theme": "opencode",\n}\n'),
        ):
            with self.subTest(label=label), tempfile.TemporaryDirectory() as tmp:
                path = _seed_config(tmp, content, rel)
                _invoke(tmp, env_vars=["ANTHROPIC_API_KEY"])
                with open(path, "r", encoding="utf-8") as f:
                    self.assertEqual(f.read(), content)
                if rel == TUI_CONFIG_JSONC_REL:
                    self.assertFalse(os.path.exists(os.path.join(tmp, TUI_CONFIG_REL)))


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
    """GOOGLE_CLOUD_LOCATION wins over GOOGLE_CLOUD_REGION (ptone/scion#4719)
    and Vertex overlay drops unset values instead of writing ${VAR} placeholders
    (ptone/scion#7315).
    """

    _ALL_VERTEX_ENV = (
        "GOOGLE_CLOUD_PROJECT",
        "VERTEXAI_PROJECT",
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

    def test_location_wins_over_region_with_warning(self) -> None:
        overlay, warnings = self._overlay({
            "GOOGLE_CLOUD_PROJECT": "proj-1",
            "GOOGLE_CLOUD_REGION": "us-central1",
            "GOOGLE_CLOUD_LOCATION": "europe-west4",
        })
        self.assertEqual(overlay["VERTEXAI_PROJECT"], "proj-1")
        self.assertEqual(overlay["GOOGLE_CLOUD_PROJECT"], "proj-1")
        self.assertEqual(overlay["VERTEX_LOCATION"], "europe-west4")
        self.assertEqual(overlay["GOOGLE_CLOUD_REGION"], "europe-west4")
        self.assertEqual(overlay["VERTEXAI_LOCATION"], "europe-west4")
        self.assertEqual(len(warnings), 1)
        self.assertIn("GOOGLE_CLOUD_REGION", warnings[0])

    def test_region_alone(self) -> None:
        overlay, warnings = self._overlay({"GOOGLE_CLOUD_PROJECT": "proj-1", "GOOGLE_CLOUD_REGION": "us-central1"})
        self.assertEqual(overlay["VERTEX_LOCATION"], "us-central1")
        self.assertEqual(overlay["GOOGLE_CLOUD_REGION"], "us-central1")
        self.assertEqual(overlay["VERTEXAI_LOCATION"], "us-central1")
        self.assertEqual(warnings, [])

    def test_location_beats_vertex_location(self) -> None:
        overlay, warnings = self._overlay({
            "GOOGLE_CLOUD_PROJECT": "proj-1",
            "VERTEX_LOCATION": "asia-east1",
            "GOOGLE_CLOUD_LOCATION": "europe-west4",
        })
        self.assertEqual(overlay["VERTEX_LOCATION"], "europe-west4")
        self.assertEqual(warnings, [])

    def test_cloud_ml_region_not_read(self) -> None:
        # opencode does not read CLOUD_ML_REGION; VERTEX_LOCATION is chosen.
        overlay, warnings = self._overlay({
            "GOOGLE_CLOUD_PROJECT": "proj-1",
            "CLOUD_ML_REGION": "europe-west4",
            "VERTEX_LOCATION": "asia-east1",
        })
        self.assertEqual(overlay["VERTEX_LOCATION"], "asia-east1")
        self.assertEqual(warnings, [])

    def test_unset_candidates_are_omitted_without_placeholders(self) -> None:
        # Candidates with neither a staged secret nor a process-env value are
        # left out of the overlay rather than written as literal ${KEY}
        # placeholders (ptone/scion#7315).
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
            "VERTEXAI_PROJECT": "proj-staged",
            "GOOGLE_CLOUD_PROJECT": "proj-staged",
            "VERTEX_LOCATION": "loc-staged",
            "GOOGLE_CLOUD_REGION": "loc-staged",
            "VERTEXAI_LOCATION": "loc-staged",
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
        self.assertEqual(overlay["VERTEX_LOCATION"], "europe-west4")
        self.assertEqual(overlay["GOOGLE_CLOUD_REGION"], "europe-west4")
        self.assertEqual(overlay["VERTEXAI_LOCATION"], "europe-west4")
        self.assertEqual(len(warnings), 1)
        self.assertIn("GOOGLE_CLOUD_REGION", warnings[0])

    def test_vertexai_project_without_location_value_omits_location_keys(self) -> None:
        overlay, warnings = self._overlay(
            {"VERTEXAI_PROJECT": "proj-vertexai"},
            env_vars=["VERTEXAI_PROJECT", "GOOGLE_CLOUD_LOCATION"],
        )
        self.assertEqual(overlay, {
            "VERTEXAI_PROJECT": "proj-vertexai",
            "GOOGLE_CLOUD_PROJECT": "proj-vertexai",
        })
        self.assertEqual(warnings, [])

    def test_read_vertex_rejects_credential_names(self) -> None:
        # The process-env fallback is limited to opencode's Vertex discovery names.
        with tempfile.TemporaryDirectory() as tmp:
            bundle = os.path.join(tmp, ".scion", "harness")
            os.makedirs(os.path.join(bundle, "inputs"))
            with open(os.path.join(bundle, "inputs", "auth-candidates.json"), "w", encoding="utf-8") as f:
                json.dump({"env_vars": ["ANTHROPIC_API_KEY", "OPENAI_API_KEY", "CLOUD_ML_REGION"]}, f)
            ctx = scion_harness.ProvisionContext("opencode", {"harness_bundle_dir": bundle})
            for name in ("ANTHROPIC_API_KEY", "OPENAI_API_KEY", "CLOUD_ML_REGION"):
                with self.subTest(name=name), self.assertRaises(ValueError):
                    provision._read_vertex(ctx, name)

    def test_secret_file_only_location_not_compared(self) -> None:
        # opencode resolves the location only from candidate env_vars. A
        # LOCATION staged only as a secret file is not used, so it must not
        # produce a "using GOOGLE_CLOUD_LOCATION" warning (ptone/scion#4719).
        overlay, warnings = self._overlay(
            {"GOOGLE_CLOUD_REGION": "us-central1"},
            env_vars=["GOOGLE_CLOUD_PROJECT", "GOOGLE_CLOUD_REGION"],
            secrets={"GOOGLE_CLOUD_LOCATION": "europe-west4"},
        )
        self.assertEqual(overlay, {
            "VERTEX_LOCATION": "us-central1",
            "GOOGLE_CLOUD_REGION": "us-central1",
            "VERTEXAI_LOCATION": "us-central1",
        })
        self.assertEqual(warnings, [])


if __name__ == "__main__":
    unittest.main()
