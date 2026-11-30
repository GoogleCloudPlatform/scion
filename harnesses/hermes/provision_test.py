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

import importlib.util
import io
import json
import os
import sys
import tempfile
import unittest
from contextlib import contextmanager, redirect_stderr

# Import scion_harness from the harnesses root (sibling of hermes/).
sys.path.insert(0, os.path.join(os.path.dirname(__file__), ".."))
import scion_harness  # type: ignore[import-not-found]

PROVISION_PATH = os.path.join(os.path.dirname(__file__), "provision.py")
SPEC = importlib.util.spec_from_file_location("hermes_provision", PROVISION_PATH)
assert SPEC is not None
provision = importlib.util.module_from_spec(SPEC)
assert SPEC.loader is not None
SPEC.loader.exec_module(provision)

MANAGED_BEGIN = scion_harness._MANAGED_BEGIN_STANDARD
MANAGED_END = scion_harness._MANAGED_END_STANDARD
LEGACY_BEGIN = "<!-- BEGIN SCION MANAGED HERMES INSTRUCTIONS -->"
LEGACY_END = "<!-- END SCION MANAGED HERMES INSTRUCTIONS -->"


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


@contextmanager
def temporary_env(name: str, value: str | None):
    """Temporarily set (or unset, with None) a single environment variable."""
    old = os.environ.get(name)
    if value is None:
        os.environ.pop(name, None)
    else:
        os.environ[name] = value
    try:
        yield
    finally:
        if old is None:
            os.environ.pop(name, None)
        else:
            os.environ[name] = old


def _make_ctx(
    bundle_dir: str,
    env_vars: list[str] | None = None,
    explicit_type: str = "",
    env_secret_files: dict[str, str] | None = None,
    harness_config: dict | None = None,
) -> scion_harness.ProvisionContext:
    """Build a ProvisionContext with auth-candidates staged in bundle_dir."""
    os.makedirs(os.path.join(bundle_dir, "inputs"), exist_ok=True)
    os.makedirs(os.path.join(bundle_dir, "outputs"), exist_ok=True)

    candidates: dict = {}
    if env_vars is not None or explicit_type or env_secret_files is not None:
        candidates["env_vars"] = env_vars or []
        candidates["env_secret_files"] = env_secret_files or {}
        if explicit_type:
            candidates["explicit_type"] = explicit_type

    cand_path = os.path.join(bundle_dir, "inputs", "auth-candidates.json")
    with open(cand_path, "w") as f:
        json.dump(candidates, f)

    manifest = {
        "harness_bundle_dir": bundle_dir,
        "harness_config": harness_config or {},
        # Never fall back to the real /workspace (ptone/scion#2993).
        "agent_workspace": os.path.join(bundle_dir, "workspace"),
    }
    return scion_harness.ProvisionContext("hermes", manifest)


class AuthResolutionTest(unittest.TestCase):
    def _select(self, env_vars: list[str], explicit: str = "") -> scion_harness.ResolvedAuth:
        with tempfile.TemporaryDirectory() as tmp:
            ctx = _make_ctx(os.path.join(tmp, "bundle"), env_vars=env_vars, explicit_type=explicit)
            return ctx.select_auth(provision.AUTH)

    def test_anthropic_takes_precedence_over_openai_and_google(self) -> None:
        result = self._select(["ANTHROPIC_API_KEY", "OPENAI_API_KEY", "GOOGLE_API_KEY"])
        self.assertEqual(result.method, "api-key")
        self.assertEqual(result.env_key, "ANTHROPIC_API_KEY")

    def test_openai_takes_precedence_over_google(self) -> None:
        result = self._select(["OPENAI_API_KEY", "GOOGLE_API_KEY"])
        self.assertEqual(result.method, "api-key")
        self.assertEqual(result.env_key, "OPENAI_API_KEY")

    def test_google_key_used_when_alone(self) -> None:
        result = self._select(["GOOGLE_API_KEY"])
        self.assertEqual(result.method, "api-key")
        self.assertEqual(result.env_key, "GOOGLE_API_KEY")

    def test_explicit_api_key_type_accepted(self) -> None:
        result = self._select(["GOOGLE_API_KEY"], explicit="api-key")
        self.assertEqual(result.method, "api-key")
        self.assertEqual(result.env_key, "GOOGLE_API_KEY")

    def test_unknown_auth_type_raises(self) -> None:
        with self.assertRaises(scion_harness.ProvisionError) as ctx:
            self._select(["ANTHROPIC_API_KEY"], explicit="auth-file")
        self.assertIn("valid types are", str(ctx.exception))

    def test_vertex_project_id_selects_vertex_ai(self) -> None:
        result = self._select(["VERTEX_PROJECT_ID"])
        self.assertEqual(result.method, "vertex-ai")
        self.assertEqual(result.env_key, "VERTEX_PROJECT_ID")

    def test_google_cloud_project_selects_vertex_ai(self) -> None:
        result = self._select(["GOOGLE_CLOUD_PROJECT"])
        self.assertEqual(result.method, "vertex-ai")
        self.assertEqual(result.env_key, "GOOGLE_CLOUD_PROJECT")

    def test_api_key_takes_precedence_over_vertex(self) -> None:
        result = self._select(["ANTHROPIC_API_KEY", "VERTEX_PROJECT_ID"])
        self.assertEqual(result.method, "api-key")
        self.assertEqual(result.env_key, "ANTHROPIC_API_KEY")

    def test_explicit_vertex_ai_type_accepted(self) -> None:
        result = self._select(["VERTEX_PROJECT_ID"], explicit="vertex-ai")
        self.assertEqual(result.method, "vertex-ai")
        self.assertEqual(result.env_key, "VERTEX_PROJECT_ID")

    def test_no_keys_raises(self) -> None:
        with self.assertRaises(scion_harness.ProvisionError) as ctx:
            self._select([])
        self.assertIn("no valid auth method found", str(ctx.exception))


_VERTEX_ENV_KEYS = [
    "VERTEX_PROJECT_ID", "VERTEX_REGION", "VERTEX_CREDENTIALS_PATH",
    "GOOGLE_CLOUD_PROJECT", "GOOGLE_CLOUD_REGION", "GOOGLE_CLOUD_LOCATION",
    "CLOUD_ML_REGION", "GOOGLE_APPLICATION_CREDENTIALS",
]


@contextmanager
def clean_vertex_env():
    """Temporarily unset Vertex/GCP and SCION_* env vars so tests aren't affected by the host."""
    keys = [
        k for k in os.environ
        if k in _VERTEX_ENV_KEYS or k.startswith("SCION_")
    ]
    saved = {k: os.environ.pop(k) for k in keys}
    try:
        yield
    finally:
        for k in list(os.environ):
            if k in _VERTEX_ENV_KEYS or k.startswith("SCION_"):
                os.environ.pop(k, None)
        os.environ.update(saved)


class VertexAIProvisionTest(unittest.TestCase):
    def test_vertex_ai_sets_default_model_and_env(self) -> None:
        with tempfile.TemporaryDirectory() as tmp, clean_vertex_env():
            home = os.path.join(tmp, "home")
            bundle = os.path.join(tmp, "bundle")
            os.makedirs(os.path.join(bundle, "outputs"))
            os.makedirs(home)

            ctx = _make_ctx(
                bundle,
                env_vars=["VERTEX_PROJECT_ID"],
                env_secret_files={"VERTEX_PROJECT_ID": ""},
                harness_config={
                    "instructions_file": "AGENTS.md",
                    "skills_dir": ".hermes/skills",
                    "system_prompt_mode": "none",
                },
            )

            stderr = io.StringIO()
            with temporary_home(home), redirect_stderr(stderr):
                provision.provision(ctx)

            with open(os.path.join(bundle, "outputs", "resolved-auth.json"), "r") as f:
                resolved = json.load(f)
            self.assertEqual(resolved["method"], "vertex-ai")
            self.assertTrue(resolved.get("vertex_ai"))

            with open(os.path.join(bundle, "outputs", "env.json"), "r") as f:
                env = json.load(f)
            self.assertEqual(env["HERMES_INFERENCE_MODEL"], "google/gemini-2.5-flash")
            self.assertEqual(env["VERTEX_REGION"], "us-central1")

    def test_vertex_ai_respects_explicit_model(self) -> None:
        """A concrete SCION_MODEL outranks the vertex-ai fallback pin.

        Previously this read ctx.model_resolution["resolved_model"] — dead
        code, since the Go side never populates manifest["model_resolution"]
        (see G3 in the generalization audit). resolve_model(ctx) reads
        SCION_MODEL directly instead, which is the value actually set by the
        broker/hub today.
        """
        with tempfile.TemporaryDirectory() as tmp, clean_vertex_env():
            home = os.path.join(tmp, "home")
            bundle = os.path.join(tmp, "bundle")
            os.makedirs(os.path.join(bundle, "outputs"))
            os.makedirs(home)

            manifest = {
                "harness_bundle_dir": bundle,
                "agent_workspace": os.path.join(tmp, "workspace"),
                "harness_config": {
                    "instructions_file": "AGENTS.md",
                    "skills_dir": ".hermes/skills",
                    "system_prompt_mode": "none",
                },
            }

            os.makedirs(os.path.join(bundle, "inputs"), exist_ok=True)
            candidates = {
                "env_vars": ["VERTEX_PROJECT_ID"],
                "env_secret_files": {"VERTEX_PROJECT_ID": ""},
            }
            with open(os.path.join(bundle, "inputs", "auth-candidates.json"), "w") as f:
                json.dump(candidates, f)

            ctx = scion_harness.ProvisionContext("hermes", manifest)

            stderr = io.StringIO()
            with temporary_home(home), temporary_env("SCION_MODEL", "google/gemini-2.5-pro"), redirect_stderr(stderr):
                provision.provision(ctx)

            with open(os.path.join(bundle, "outputs", "env.json"), "r") as f:
                env = json.load(f)
            self.assertEqual(env["HERMES_INFERENCE_MODEL"], "google/gemini-2.5-pro")

    def test_size_alias_now_resolves_through_model_aliases(self) -> None:
        """Behavior difference from pre-G3: hermes never mapped SCION_MODEL
        through harness_config.model_aliases — it only ever passed the raw
        env var straight through (ctx.model_resolution was always empty, so
        the dead-code read always fell through to `os.environ["SCION_MODEL"]`
        verbatim). A bare, unresolved size alias (e.g. on a resume path where
        the Go side had no alias table) would have leaked into
        HERMES_INFERENCE_MODEL as the literal string "medium". resolve_model
        now maps it through this harness's own config.yaml model_aliases.
        """
        with tempfile.TemporaryDirectory() as tmp, clean_vertex_env():
            home = os.path.join(tmp, "home")
            bundle = os.path.join(tmp, "bundle")
            os.makedirs(os.path.join(bundle, "outputs"))
            os.makedirs(home)

            ctx = _make_ctx(
                bundle,
                env_vars=["VERTEX_PROJECT_ID"],
                env_secret_files={"VERTEX_PROJECT_ID": ""},
                harness_config={
                    "instructions_file": "AGENTS.md",
                    "skills_dir": ".hermes/skills",
                    "system_prompt_mode": "none",
                    "model_aliases": {"medium": "google/gemini-2.5-pro"},
                },
            )

            stderr = io.StringIO()
            with temporary_home(home), temporary_env("SCION_MODEL", "medium"), redirect_stderr(stderr):
                provision.provision(ctx)

            with open(os.path.join(bundle, "outputs", "env.json"), "r") as f:
                env = json.load(f)
            self.assertEqual(env["HERMES_INFERENCE_MODEL"], "google/gemini-2.5-pro")


class VertexRegionFallbackTest(unittest.TestCase):
    """Test VERTEX_REGION → GOOGLE_CLOUD_LOCATION → GOOGLE_CLOUD_REGION → us-central1."""

    def _region_and_warnings(self, env_overrides: dict[str, str]) -> tuple[str, list[str]]:
        with tempfile.TemporaryDirectory() as tmp, clean_vertex_env():
            bundle = os.path.join(tmp, "bundle")
            os.makedirs(os.path.join(bundle, "inputs"))
            os.makedirs(os.path.join(bundle, "outputs"))

            secrets_dir = os.path.join(bundle, "secrets")
            os.makedirs(secrets_dir, exist_ok=True)
            env_secret_files: dict[str, str] = {}
            for k, v in env_overrides.items():
                path = os.path.join(secrets_dir, k)
                with open(path, "w") as f:
                    f.write(v)
                env_secret_files[k] = path

            ctx = _make_ctx(bundle, env_vars=list(env_overrides), env_secret_files=env_secret_files)
            warnings: list[str] = []
            ctx.warn = warnings.append
            return provision._build_vertex_env(ctx).get("VERTEX_REGION", ""), warnings

    def _region(self, env_overrides: dict[str, str]) -> str:
        return self._region_and_warnings(env_overrides)[0]

    def test_vertex_region_preferred(self) -> None:
        region, warnings = self._region_and_warnings({
            "VERTEX_REGION": "europe-west1",
            "GOOGLE_CLOUD_LOCATION": "us-west1",
            "GOOGLE_CLOUD_REGION": "asia-east1",
        })
        self.assertEqual(region, "europe-west1")
        # VERTEX_REGION decides, so the LOCATION/REGION conflict is not reported.
        self.assertEqual(warnings, [])

    def test_google_cloud_location_wins_over_region_with_warning(self) -> None:
        region, warnings = self._region_and_warnings({
            "GOOGLE_CLOUD_LOCATION": "us-west1",
            "GOOGLE_CLOUD_REGION": "asia-east1",
        })
        self.assertEqual(region, "us-west1")
        self.assertEqual(len(warnings), 1)
        self.assertIn("GOOGLE_CLOUD_REGION", warnings[0])

    def test_google_cloud_region_alone(self) -> None:
        self.assertEqual(self._region({"GOOGLE_CLOUD_REGION": "asia-east1"}), "asia-east1")

    def test_google_cloud_location_alone(self) -> None:
        self.assertEqual(self._region({"GOOGLE_CLOUD_LOCATION": "us-west1"}), "us-west1")

    def test_cloud_ml_region_not_read(self) -> None:
        self.assertEqual(self._region({"CLOUD_ML_REGION": "europe-west4"}), "us-central1")

    def test_default_us_central1(self) -> None:
        self.assertEqual(self._region({}), "us-central1")


class NoAuthModeTest(unittest.TestCase):
    def test_no_auth_activates_when_env_keys_empty_but_candidates_has_metadata(self) -> None:
        """auth-candidates.json always has metadata (schema_version etc.) even
        with zero credentials. The no-auth check must look at env_keys, not
        at whether the candidates dict is truthy."""
        with tempfile.TemporaryDirectory() as tmp, clean_vertex_env():
            home = os.path.join(tmp, "home")
            bundle = os.path.join(tmp, "bundle")
            os.makedirs(os.path.join(bundle, "outputs"))
            os.makedirs(home)

            ctx = _make_ctx(
                bundle,
                env_vars=[],
                env_secret_files={},
                harness_config={
                    "instructions_file": "AGENTS.md",
                    "skills_dir": ".hermes/skills",
                    "system_prompt_mode": "none",
                    "no_auth": {"behavior": "drop-to-shell"},
                },
            )

            stderr = io.StringIO()
            with temporary_home(home), redirect_stderr(stderr):
                provision.provision(ctx)

            self.assertIn("no-auth", stderr.getvalue())

            with open(os.path.join(bundle, "outputs", "resolved-auth.json"), "r") as f:
                resolved = json.load(f)
            self.assertEqual(resolved["method"], "none")


class InstructionProjectionTest(unittest.TestCase):
    def test_composes_prompts_without_skills_by_default(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            home = os.path.join(tmp, "home")
            bundle = os.path.join(tmp, "bundle")
            os.makedirs(os.path.join(bundle, "inputs"))
            os.makedirs(os.path.join(home, ".hermes", "skills", "example"))
            os.makedirs(os.path.join(home, ".hermes", "skills", "second"))

            with open(os.path.join(bundle, "inputs", "system-prompt.md"), "w") as f:
                f.write("System rules")
            with open(os.path.join(bundle, "inputs", "instructions.md"), "w") as f:
                f.write("Agent rules")
            with open(
                os.path.join(home, ".hermes", "skills", "example", "SKILL.md"), "w"
            ) as f:
                f.write("# Example Skill\n\nUse this skill.")
            with open(
                os.path.join(home, ".hermes", "skills", "second", "SKILL.md"), "w"
            ) as f:
                f.write("# Second Skill\n\nUse this other skill.")

            manifest = {
                "harness_bundle_dir": bundle,
                "agent_workspace": os.path.join(tmp, "workspace"),
                "harness_config": {
                    "instructions_file": "AGENTS.md",
                    "skills_dir": ".hermes/skills",
                    "system_prompt_mode": "prepend_to_instructions",
                },
            }
            ctx = scion_harness.ProvisionContext("hermes", manifest)

            with temporary_home(home):
                scion_harness.project_instructions(
                    ctx, "AGENTS.md", skills_dir=".hermes/skills",
                )
                scion_harness.project_instructions(
                    ctx, "AGENTS.md", skills_dir=".hermes/skills",
                )

            with open(os.path.join(home, "AGENTS.md"), "r") as f:
                content = f.read()

            self.assertEqual(content.count(MANAGED_BEGIN), 1)
            self.assertIn("# System Instruction\n\nSystem rules", content)
            self.assertIn("# Agent Instructions\n\nAgent rules", content)
            self.assertNotIn("# Skills", content)
            self.assertNotIn("# Example Skill", content)

    def test_cleans_stale_managed_block_when_inputs_empty(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            home = os.path.join(tmp, "home")
            bundle = os.path.join(tmp, "bundle")
            os.makedirs(os.path.join(bundle, "inputs"))
            os.makedirs(home)

            agents_path = os.path.join(home, "AGENTS.md")
            with open(agents_path, "w") as f:
                f.write(
                    f"{LEGACY_BEGIN}\n\n"
                    "# Agent Instructions\n\nOld managed content\n\n"
                    f"{LEGACY_END}\n\n"
                    "# User Notes\n\nKeep this.\n"
                )

            manifest = {
                "harness_bundle_dir": bundle,
                "agent_workspace": os.path.join(tmp, "workspace"),
                "harness_config": {
                    "instructions_file": "AGENTS.md",
                    "skills_dir": ".hermes/skills",
                    "system_prompt_mode": "prepend_to_instructions",
                },
            }
            ctx = scion_harness.ProvisionContext("hermes", manifest)

            with temporary_home(home):
                scion_harness.project_instructions(
                    ctx, "AGENTS.md", skills_dir=".hermes/skills",
                )

            with open(agents_path, "r") as f:
                content = f.read()

            self.assertNotIn(LEGACY_BEGIN, content)
            self.assertNotIn("Old managed content", content)
            self.assertEqual(content, "# User Notes\n\nKeep this.\n")

    def test_removes_file_when_only_stale_managed_block_remains(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            home = os.path.join(tmp, "home")
            bundle = os.path.join(tmp, "bundle")
            os.makedirs(os.path.join(bundle, "inputs"))
            os.makedirs(home)

            agents_path = os.path.join(home, "AGENTS.md")
            with open(agents_path, "w") as f:
                f.write(
                    f"{LEGACY_BEGIN}\n\n"
                    "# Agent Instructions\n\nOld managed content\n\n"
                    f"{LEGACY_END}\n"
                )

            manifest = {
                "harness_bundle_dir": bundle,
                "agent_workspace": os.path.join(tmp, "workspace"),
                "harness_config": {
                    "instructions_file": "AGENTS.md",
                    "skills_dir": ".hermes/skills",
                    "system_prompt_mode": "prepend_to_instructions",
                },
            }
            ctx = scion_harness.ProvisionContext("hermes", manifest)

            with temporary_home(home):
                scion_harness.project_instructions(
                    ctx, "AGENTS.md", skills_dir=".hermes/skills",
                )

            self.assertFalse(os.path.exists(agents_path))

    def test_preserves_content_when_end_marker_missing(self) -> None:
        content = (
            "# Before\n\n"
            f"{LEGACY_BEGIN}\n\n"
            "# Agent Instructions\n\nManaged without an end marker\n\n"
            "# After\n"
        )
        stderr = io.StringIO()

        with redirect_stderr(stderr):
            got = scion_harness._strip_managed_block(content)

        self.assertEqual(got, content)
        self.assertIn("Aborting strip to prevent data loss", stderr.getvalue())


class MCPEntryBuildingTest(unittest.TestCase):
    def test_stdio_transport(self) -> None:
        spec = {
            "transport": "stdio",
            "command": "npx",
            "args": ["-y", "@modelcontextprotocol/server-filesystem"],
            "env": {"HOME": "/home/scion"},
        }
        entry = provision._build_mcp_entry("fs", spec)
        self.assertIsNotNone(entry)
        self.assertEqual(entry["command"], "npx")
        self.assertEqual(entry["args"], ["-y", "@modelcontextprotocol/server-filesystem"])
        self.assertEqual(entry["env"], {"HOME": "/home/scion"})

    def test_sse_transport(self) -> None:
        spec = {
            "transport": "sse",
            "url": "https://mcp.example.com/sse",
            "headers": {"Authorization": "Bearer tok"},
        }
        entry = provision._build_mcp_entry("remote", spec)
        self.assertIsNotNone(entry)
        self.assertEqual(entry["url"], "https://mcp.example.com/sse")
        self.assertEqual(entry["headers"], {"Authorization": "Bearer tok"})

    def test_streamable_http_transport(self) -> None:
        spec = {
            "transport": "streamable-http",
            "url": "https://mcp.example.com/stream",
        }
        entry = provision._build_mcp_entry("stream", spec)
        self.assertIsNotNone(entry)
        self.assertEqual(entry["url"], "https://mcp.example.com/stream")
        self.assertNotIn("headers", entry)

    def test_unknown_transport_returns_none(self) -> None:
        spec = {"transport": "grpc", "url": "localhost:50051"}
        stderr = io.StringIO()
        with redirect_stderr(stderr):
            entry = provision._build_mcp_entry("bad", spec)
        self.assertIsNone(entry)
        self.assertIn("unsupported transport", stderr.getvalue())

    def test_stdio_missing_command_returns_none(self) -> None:
        spec = {"transport": "stdio"}
        stderr = io.StringIO()
        with redirect_stderr(stderr):
            entry = provision._build_mcp_entry("no-cmd", spec)
        self.assertIsNone(entry)
        self.assertIn("missing command", stderr.getvalue())

    def test_stale_mcp_json_removed_when_no_servers(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            home = os.path.join(tmp, "home")
            bundle = os.path.join(tmp, "bundle")
            hermes_dir = os.path.join(home, ".hermes")
            os.makedirs(os.path.join(bundle, "inputs"))
            os.makedirs(hermes_dir)

            mcp_path = os.path.join(hermes_dir, "mcp.json")
            with open(mcp_path, "w") as f:
                json.dump({"mcpServers": {"old": {"command": "old-server"}}}, f)
            self.assertTrue(os.path.isfile(mcp_path))

            manifest = {"harness_bundle_dir": bundle, "agent_workspace": os.path.join(tmp, "workspace")}
            ctx = scion_harness.ProvisionContext("hermes", manifest)
            with temporary_home(home):
                count = provision._apply_mcp_servers(ctx)

            self.assertEqual(count, 0)
            self.assertFalse(os.path.isfile(mcp_path))

    def test_sse_missing_url_returns_none(self) -> None:
        spec = {"transport": "sse"}
        stderr = io.StringIO()
        with redirect_stderr(stderr):
            entry = provision._build_mcp_entry("no-url", spec)
        self.assertIsNone(entry)
        self.assertIn("missing url", stderr.getvalue())


class ScionServicesYamlTest(unittest.TestCase):
    """Test that provision() writes scion-services.yaml for the Hermes dashboard."""

    def test_provision_writes_scion_services_yaml(self) -> None:
        with tempfile.TemporaryDirectory() as tmp, clean_vertex_env():
            home = os.path.join(tmp, "home")
            bundle = os.path.join(tmp, "bundle")
            os.makedirs(os.path.join(bundle, "outputs"))
            os.makedirs(home)

            # Stage a secret file so api-key auth succeeds.
            secrets_dir = os.path.join(bundle, "secrets")
            os.makedirs(secrets_dir, exist_ok=True)
            secret_path = os.path.join(secrets_dir, "GOOGLE_API_KEY")
            with open(secret_path, "w") as f:
                f.write("test-key-value")

            ctx = _make_ctx(
                bundle,
                env_vars=["GOOGLE_API_KEY"],
                env_secret_files={"GOOGLE_API_KEY": secret_path},
                harness_config={
                    "instructions_file": "AGENTS.md",
                    "skills_dir": ".hermes/skills",
                    "system_prompt_mode": "none",
                },
            )

            stderr = io.StringIO()
            with temporary_home(home), redirect_stderr(stderr):
                provision.provision(ctx)

            services_path = os.path.join(home, ".scion", "scion-services.yaml")
            self.assertTrue(
                os.path.isfile(services_path),
                "scion-services.yaml should be written by provision()",
            )

            with open(services_path, "r") as f:
                content = f.read()

            # Service name
            self.assertIn("hermes-dashboard", content)
            # Command components
            self.assertIn("hermes", content)
            self.assertIn("dashboard", content)
            self.assertIn("--no-open", content)
            self.assertIn("--skip-build", content)
            self.assertIn("--host", content)
            self.assertIn("127.0.0.1", content)
            self.assertIn("--port", content)
            self.assertIn("9119", content)
            # Restart policy
            self.assertIn("restart: always", content)
            # Ready check
            self.assertIn("ready_check:", content)
            self.assertIn("type: tcp", content)
            self.assertIn('target: "127.0.0.1:9119"', content)
            self.assertIn("timeout:", content)


class CliFlagSmokeCheckTest(unittest.TestCase):
    """Tests for check_cli_flags.py and hermes CLI flag/version pinning."""

    @classmethod
    def setUpClass(cls) -> None:
        script_path = os.path.join(os.path.dirname(__file__), "check_cli_flags.py")
        spec = importlib.util.spec_from_file_location("hermes_check_cli_flags", script_path)
        assert spec is not None and spec.loader is not None
        mod = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(mod)
        cls.check_cli_flags = mod

    # Realistic excerpt of `hermes chat --help` from hermes-agent 0.19.0.
    _HERMES_0_19_0_CHAT_HELP = """\
usage: hermes chat [-h] [-q QUERY] [-m MODEL] [-c [SESSION_NAME]] [--yolo]

options:
  -h, --help            show this help message and exit
  -m, --model MODEL     Model to use (e.g., anthropic/claude-sonnet-4)
  -c, --continue [SESSION_NAME]
                        Resume a session by name, or the most recent if no name given
  --yolo                Bypass all dangerous command approval prompts
"""

    @staticmethod
    def _build_hermes_0_19_0_parser(extra_chat_flags: tuple[str, ...] = ()):
        """Mirror hermes-agent 0.19.0's top-level + chat argparse grammar."""
        import argparse

        parser = argparse.ArgumentParser(prog="hermes")
        subparsers = parser.add_subparsers(dest="command")
        chat = subparsers.add_parser("chat")
        chat.add_argument("-q", "--query")
        chat.add_argument("-m", "--model", default=argparse.SUPPRESS)
        chat.add_argument(
            "--continue",
            "-c",
            dest="continue_last",
            nargs="?",
            const=True,
            default=argparse.SUPPRESS,
        )
        chat.add_argument("--yolo", action="store_true", default=argparse.SUPPRESS)
        for flag in extra_chat_flags:
            chat.add_argument(flag)
        return parser

    def test_config_yaml_uses_0_19_0_supported_flags(self) -> None:
        config_path = os.path.join(os.path.dirname(__file__), "config.yaml")
        cmd_cfg = self.check_cli_flags.load_command_config(config_path)
        prefix, flags = self.check_cli_flags.extract_prefix_and_flags(cmd_cfg)

        self.assertEqual(prefix, ["hermes", "chat"])
        self.assertIn("--yolo", flags)
        self.assertIn("-c", flags)
        self.assertNotIn("--create-if-missing", flags)
        self.assertEqual(
            self.check_cli_flags.check_help_output(self._HERMES_0_19_0_CHAT_HELP, [*flags, "--model"]),
            [],
        )

    def test_smoke_check_catches_unrecognized_flag_drift(self) -> None:
        drifted_cfg = {
            "base": ["hermes", "chat", "--yolo", "-c", "scion-session", "--create-if-missing"],
        }
        prefix, flags = self.check_cli_flags.extract_prefix_and_flags(drifted_cfg)
        self.assertEqual(prefix, ["hermes", "chat"])
        missing = self.check_cli_flags.check_help_output(self._HERMES_0_19_0_CHAT_HELP, flags)
        self.assertEqual(missing, ["--create-if-missing"])

        with self.assertRaisesRegex(RuntimeError, "unrecognized arguments: --create-if-missing"):
            self.check_cli_flags.verify_argv_parsing(
                drifted_cfg, parser_factory=self._build_hermes_0_19_0_parser
            )

    def test_verify_argv_parsing_checks_full_scion_scenarios(self) -> None:
        config_path = os.path.join(os.path.dirname(__file__), "config.yaml")
        cmd_cfg = self.check_cli_flags.load_command_config(config_path)
        checked = self.check_cli_flags.verify_argv_parsing(
            cmd_cfg, parser_factory=self._build_hermes_0_19_0_parser
        )
        self.assertEqual(
            checked,
            [
                ("fresh-start", ["hermes", "chat", "--yolo"]),
                (
                    "fresh-start-with-model",
                    ["hermes", "chat", "--yolo", "--model", self.check_cli_flags.SAMPLE_MODEL],
                ),
                ("resume", ["hermes", "chat", "--yolo", "-c"]),
                (
                    "resume-with-model",
                    ["hermes", "chat", "--yolo", "-c", "--model", self.check_cli_flags.SAMPLE_MODEL],
                ),
            ],
        )

    def test_verify_argv_parsing_catches_positional_task_and_session_swallow(self) -> None:
        config_path = os.path.join(os.path.dirname(__file__), "config.yaml")
        cmd_cfg = self.check_cli_flags.load_command_config(config_path)

        # Fresh start with positional task fails with unrecognized arguments.
        with self.assertRaisesRegex(RuntimeError, "unrecognized arguments"):
            self.check_cli_flags.verify_argv_parsing(
                cmd_cfg,
                parser_factory=self._build_hermes_0_19_0_parser,
                include_tasked=True,
            )

        # If a future release supports an interactive task_flag, tasked fresh + resume pass.
        task_flag_cfg = {**cmd_cfg, "task_flag": "--prompt"}
        checked = self.check_cli_flags.verify_argv_parsing(
            task_flag_cfg,
            parser_factory=lambda: self._build_hermes_0_19_0_parser(("--prompt",)),
        )
        names = [name for name, _ in checked]
        self.assertIn("fresh-start-with-task", names)
        self.assertIn("resume-with-task", names)
        self.assertIn("resume-with-model-and-task", names)

    def test_verify_config_runs_help_and_full_argv_and_passes(self) -> None:
        import subprocess

        config_path = os.path.join(os.path.dirname(__file__), "config.yaml")
        calls: list[list[str]] = []

        def fake_runner(cmd: list[str], **_kwargs):
            calls.append(cmd)
            return subprocess.CompletedProcess(
                cmd, 0, stdout=self._HERMES_0_19_0_CHAT_HELP, stderr=""
            )

        self.check_cli_flags.verify_config(
            config_path,
            runner=fake_runner,
            parser_factory=self._build_hermes_0_19_0_parser,
        )
        self.assertEqual(calls, [["hermes", "chat", "--help"]])

    def test_verify_config_fails_on_nonzero_help_exit(self) -> None:
        import subprocess

        config_path = os.path.join(os.path.dirname(__file__), "config.yaml")

        def failing_runner(cmd: list[str], **_kwargs):
            return subprocess.CompletedProcess(cmd, 2, stdout="", stderr="broken cli")

        with self.assertRaisesRegex(RuntimeError, "exited with status 2"):
            self.check_cli_flags.verify_config(
                config_path,
                runner=failing_runner,
                parser_factory=self._build_hermes_0_19_0_parser,
            )

    def test_dockerfile_pins_hermes_version_and_runs_smoke_check(self) -> None:
        dockerfile_path = os.path.join(os.path.dirname(__file__), "Dockerfile")
        with open(dockerfile_path, "r", encoding="utf-8") as f:
            content = f.read()

        import re

        m = re.search(
            r"^ARG HERMES_VERSION=(\d+\.\d+\.\d+(?:(?:a|b|rc|\.post|\.dev)\d+)?)$",
            content,
            flags=re.MULTILINE,
        )
        self.assertIsNotNone(
            m, "Dockerfile must pin ARG HERMES_VERSION=<semver> (e.g. 0.19.0), not empty or 'latest'"
        )
        self.assertIn("check_cli_flags.py", content)


if __name__ == "__main__":
    unittest.main()
