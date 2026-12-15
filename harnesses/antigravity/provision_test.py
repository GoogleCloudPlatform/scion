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
import json
import os
import shlex
import shutil
import subprocess
import tempfile
import unittest
import unittest.mock
from contextlib import contextmanager
from typing import Any

PROVISION_PATH = os.path.join(os.path.dirname(__file__), "provision.py")
SPEC = importlib.util.spec_from_file_location("antigravity_provision", PROVISION_PATH)
assert SPEC is not None
provision = importlib.util.module_from_spec(SPEC)
assert SPEC.loader is not None
SPEC.loader.exec_module(provision)

scion_harness = provision.scion_harness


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
def env_vars(**values: str | None):
    """Temporarily set (or unset, with None) environment variables."""
    previous = {k: os.environ.get(k) for k in values}
    for key, val in values.items():
        if val is None:
            os.environ.pop(key, None)
        else:
            os.environ[key] = val
    try:
        yield
    finally:
        for key, val in previous.items():
            if val is None:
                os.environ.pop(key, None)
            else:
                os.environ[key] = val


# Mirrors harnesses/antigravity/config.yaml's model_aliases exactly (G4/am-dev
# scope rule: tests exercise the real pins, they do not restate or alter them).
ANTIGRAVITY_MODEL_ALIASES = {
    "small": "gemini-4-hydrogen",
    "medium": "gemini-4-hydrogen",
    "large": "gemini-4-neon",
    "extra-large": "gemini-4-neon",
}

_DEFAULT_ALIASES = object()


def make_ctx(
    home: str,
    *,
    model: str | None = None,
    model_aliases: Any = _DEFAULT_ALIASES,
) -> Any:
    harness_config: dict[str, Any] = {}
    if model_aliases is _DEFAULT_ALIASES:
        harness_config["model_aliases"] = dict(ANTIGRAVITY_MODEL_ALIASES)
    elif model_aliases is not None:
        harness_config["model_aliases"] = model_aliases
    if model is not None:
        harness_config["model"] = model
    manifest = {
        "harness_bundle_dir": os.path.join(home, ".scion", "harness"),
        "harness_config": harness_config,
        # Never fall back to the real /workspace (ptone/scion#2993).
        "agent_workspace": os.path.join(home, "workspace"),
    }
    return scion_harness.ProvisionContext("antigravity", manifest)


def _invoke(
    home: str,
    *,
    env_vars: list[str],
    explicit_type: str = "",
    harness_config: dict[str, Any] | None = None,
    telemetry_input: dict[str, Any] | None = None,
) -> dict:
    bundle = os.path.join(home, ".scion", "harness")
    os.makedirs(os.path.join(bundle, "inputs"), exist_ok=True)
    candidates = {"env_vars": env_vars}
    if explicit_type:
        candidates["explicit_type"] = explicit_type
    with open(os.path.join(bundle, "inputs", "auth-candidates.json"), "w", encoding="utf-8") as f:
        json.dump(candidates, f)
    if telemetry_input is not None:
        with open(os.path.join(bundle, "inputs", "telemetry.json"), "w", encoding="utf-8") as f:
            json.dump(telemetry_input, f)

    # _generate_hooks_json (provision.py) writes .agents/hooks.json under
    # SCION_WORKSPACE_PATH (default "/workspace" -- the real repo checkout)
    # and chowns it. Without pinning this to a tempdir subdirectory, every
    # test run would write into the real workspace instead of its own
    # sandbox -- a live repo checkout, potentially shared, and (inside an
    # antigravity agent) the real hook wiring.
    ws = os.path.join(home, "workspace")
    os.makedirs(ws, exist_ok=True)

    manifest = {"harness_bundle_dir": bundle, "harness_config": harness_config or {}, "agent_workspace": ws}
    with temporary_home(home), unittest.mock.patch.dict(os.environ, {"SCION_WORKSPACE_PATH": ws}):
        ctx = scion_harness.ProvisionContext("antigravity", manifest)
        provision.provision(ctx)
        env_path = os.path.join(bundle, "outputs", "env.json")
        with open(env_path, "r", encoding="utf-8") as f:
            env = json.load(f)

    hooks_path = os.path.join(ws, ".agents", "hooks.json")
    assert os.path.isfile(hooks_path), f"expected {hooks_path} to exist (hooks.json wiring)"
    return env


class AntigravityProvisionTest(unittest.TestCase):
    # Antigravity (agy >= 1.5.31) uses native OTLP/HTTP protobuf log export
    # (antigravity.gen_ai.usage) when telemetry or Hub metering is enabled.
    # When telemetry is disabled, SCION_USAGE_SOURCE is omitted and
    # SCION_NATIVE_TELEMETRY_POLICY is "disabled".

    _SCRUB_TELEMETRY = {
        "SCION_USAGE_HUB_INGEST": "",
        "SCION_NATIVE_METERING_SUPPORTED": "",
        "SCION_TELEMETRY_ENABLED": "",
        "SCION_ANTIGRAVITY_OTEL_ENDPOINT": "",
        "SCION_ANTIGRAVITY_OTEL_PROTOCOL": "",
        "SCION_OTEL_HTTP_PORT": "",
    }

    def test_api_key_auth_without_telemetry_omits_usage_source(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            with unittest.mock.patch.dict(
                os.environ,
                {
                    **self._SCRUB_TELEMETRY,
                    "GEMINI_API_KEY": "test-key",
                    "GOOGLE_CLOUD_PROJECT": "",
                    "GOOGLE_CLOUD_LOCATION": "",
                    "GOOGLE_CLOUD_REGION": "",
                    "AGY_TOKEN": "",
                },
            ):
                env = _invoke(tmp, env_vars=["GEMINI_API_KEY"])
        self.assertEqual(env["SCION_NATIVE_TELEMETRY_POLICY"], "disabled")
        self.assertNotIn("SCION_USAGE_SOURCE", env)
        self.assertNotIn("ANTIGRAVITY_OTEL_ENABLED", env)

    def test_vertex_ai_auth_with_telemetry_enabled_declares_native_usage_source(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            with unittest.mock.patch.object(
                provision,
                "_probe_agy_version",
                return_value=provision._AgyVersionProbe((1, 5, 31), "ok", ""),
            ):
                with unittest.mock.patch.dict(
                    os.environ,
                    {
                        **self._SCRUB_TELEMETRY,
                        "GOOGLE_CLOUD_PROJECT": "proj-1",
                        "GOOGLE_CLOUD_REGION": "us-central1",
                    },
                ):
                    env = _invoke(
                        tmp,
                        env_vars=["GOOGLE_CLOUD_PROJECT", "GOOGLE_CLOUD_REGION"],
                        explicit_type="vertex-ai",
                        telemetry_input={
                            "telemetry": {"enabled": True},
                            "env": {"SCION_OTEL_HTTP_PORT": "14318"},
                        },
                    )
        self.assertEqual(env["SCION_NATIVE_TELEMETRY_POLICY"], "enabled")
        self.assertEqual(env["SCION_USAGE_SOURCE"], "native")
        self.assertEqual(env["ANTIGRAVITY_OTEL_ENABLED"], "true")
        self.assertEqual(env["ANTIGRAVITY_OTEL_LOGS_EXPORTER"], "otlp")
        self.assertEqual(env["ANTIGRAVITY_OTEL_TRACES_EXPORTER"], "otlp")
        self.assertEqual(env["ANTIGRAVITY_OTEL_EXPORTER_OTLP_ENDPOINT"], "http://127.0.0.1:14318")
        self.assertEqual(env["ANTIGRAVITY_OTEL_EXPORTER_OTLP_PROTOCOL"], "http/protobuf")
        self.assertEqual(env["ANTIGRAVITY_OTEL_EXPORTER_OTLP_COMPRESSION"], "none")
        self.assertEqual(env.get("AGY_ADC_AUTH"), "true")

    def test_metering_mode_disables_traces_exporter_and_enables_native_usage(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            with unittest.mock.patch.dict(
                os.environ,
                {
                    **self._SCRUB_TELEMETRY,
                    "SCION_USAGE_HUB_INGEST": "1",
                    "SCION_NATIVE_METERING_SUPPORTED": "1",
                },
            ):
                env = _invoke(tmp, env_vars=[], explicit_type="none")
        self.assertEqual(env["SCION_NATIVE_TELEMETRY_POLICY"], "metering")
        self.assertEqual(env["SCION_USAGE_SOURCE"], "native")
        self.assertEqual(env["ANTIGRAVITY_OTEL_ENABLED"], "true")
        self.assertEqual(env["ANTIGRAVITY_OTEL_LOGS_EXPORTER"], "otlp")
        self.assertEqual(env["ANTIGRAVITY_OTEL_TRACES_EXPORTER"], "none")
        self.assertEqual(env["OTEL_TRACES_EXPORTER"], "none")
        self.assertEqual(env["ANTIGRAVITY_OTEL_EXPORTER_OTLP_ENDPOINT"], "http://127.0.0.1:4318")
        self.assertEqual(env["ANTIGRAVITY_OTEL_EXPORTER_OTLP_PROTOCOL"], "http/protobuf")
        self.assertEqual(env["ANTIGRAVITY_OTEL_EXPORTER_OTLP_COMPRESSION"], "none")

    def test_invalid_otel_http_port_raises(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            with unittest.mock.patch.dict(os.environ, self._SCRUB_TELEMETRY):
                with self.assertRaises(scion_harness.ProvisionError):
                    _invoke(
                        tmp,
                        env_vars=[],
                        explicit_type="none",
                        telemetry_input={
                            "telemetry": {"enabled": True},
                            "env": {"SCION_OTEL_HTTP_PORT": "not-a-port"},
                        },
                    )


class VertexLocationPrecedenceTest(unittest.TestCase):
    """GOOGLE_CLOUD_LOCATION wins over GOOGLE_CLOUD_REGION (ptone/scion#4719)."""

    def _location(self, env: dict[str, str]) -> tuple[str, list[str]]:
        with tempfile.TemporaryDirectory() as tmp:
            bundle = os.path.join(tmp, ".scion", "harness")
            os.makedirs(os.path.join(bundle, "inputs"))
            clear = {"GOOGLE_CLOUD_LOCATION": "", "GOOGLE_CLOUD_REGION": "", "CLOUD_ML_REGION": ""}
            with unittest.mock.patch.dict(os.environ, {**clear, **env}):
                ctx = scion_harness.ProvisionContext("antigravity", {"harness_bundle_dir": bundle})
                warnings: list[str] = []
                ctx.warn = warnings.append
                return provision._resolve_location(ctx), warnings

    def test_both_differ_location_wins_with_warning(self) -> None:
        location, warnings = self._location({"GOOGLE_CLOUD_LOCATION": "europe-west4", "GOOGLE_CLOUD_REGION": "us-central1"})
        self.assertEqual(location, "europe-west4")
        self.assertEqual(len(warnings), 1)

    def test_region_alone(self) -> None:
        self.assertEqual(self._location({"GOOGLE_CLOUD_REGION": "us-central1"}), ("us-central1", []))

    def test_cloud_ml_region_not_read(self) -> None:
        self.assertEqual(self._location({"CLOUD_ML_REGION": "europe-west4"}), ("", []))


class ExplicitOAuthTokenTest(unittest.TestCase):
    # config.yaml declares oauth-token as the AGY_TOKEN file; the provisioner
    # also takes AGY_TOKEN from the env. An explicit oauth-token must be
    # accepted either way (ptone/scion#4623).
    TOKEN = json.dumps({"refresh_token": "r"})
    CLEAR = {"AGY_TOKEN": "", "GOOGLE_CLOUD_PROJECT": "", "GOOGLE_CLOUD_LOCATION": "", "GOOGLE_CLOUD_REGION": ""}

    def _resolved_method(self, home: str) -> str:
        with open(os.path.join(home, ".scion", "harness", "outputs", "resolved-auth.json"), encoding="utf-8") as f:
            return json.load(f)["method"]

    def test_file_only_explicit_oauth_token_is_accepted(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            token_dir = os.path.join(tmp, ".gemini", "antigravity-cli")
            os.makedirs(token_dir)
            with open(os.path.join(token_dir, "antigravity-oauth-token"), "w", encoding="utf-8") as f:
                f.write(self.TOKEN)
            with unittest.mock.patch.dict(os.environ, self.CLEAR):
                _invoke(tmp, env_vars=[], explicit_type="oauth-token")
            self.assertEqual(self._resolved_method(tmp), "oauth-token")

    def test_env_only_explicit_oauth_token_is_accepted(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            env = dict(self.CLEAR, AGY_TOKEN=self.TOKEN)
            with unittest.mock.patch.dict(os.environ, env):
                _invoke(tmp, env_vars=["AGY_TOKEN"], explicit_type="oauth-token")
            self.assertEqual(self._resolved_method(tmp), "oauth-token")

    def test_explicit_oauth_token_with_nothing_present_is_rejected(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            with unittest.mock.patch.dict(os.environ, self.CLEAR):
                with self.assertRaises(scion_harness.ProvisionError):
                    _invoke(tmp, env_vars=[], explicit_type="oauth-token")

    def test_explicit_api_key_is_not_rescued_by_the_token_file(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            token_dir = os.path.join(tmp, ".gemini", "antigravity-cli")
            os.makedirs(token_dir)
            with open(os.path.join(token_dir, "antigravity-oauth-token"), "w", encoding="utf-8") as f:
                f.write(self.TOKEN)
            with unittest.mock.patch.dict(os.environ, dict(self.CLEAR, GEMINI_API_KEY="", GOOGLE_API_KEY="")):
                with self.assertRaises(scion_harness.ProvisionError):
                    _invoke(tmp, env_vars=[], explicit_type="api-key")


class ModelResolutionTest(unittest.TestCase):
    """Covers model resolution precedence in _resolve_model (ptone/scion#2453,
    ptone/scion#9153, ptone/scion#9679):
      1. SCION_MODEL (via scion_harness.resolve_model)
      2. harness_config.model (via scion_harness.normalize_model_alias, not raw)
      3. harness_config.model_aliases["medium"] (default tier from config.yaml)
      4. FLASH_MODEL (last-resort fallback when model_aliases lacks "medium")
    """

    def test_scion_model_tier_resolves_through_config_model_aliases(self) -> None:
        with tempfile.TemporaryDirectory() as tmp, temporary_home(tmp):
            ctx = make_ctx(tmp)
            with env_vars(SCION_MODEL="medium"):
                model = provision._resolve_model(ctx)
        self.assertEqual(model, "gemini-4-hydrogen")

    def test_scion_model_concrete_id_case_preserved(self) -> None:
        with tempfile.TemporaryDirectory() as tmp, temporary_home(tmp):
            ctx = make_ctx(tmp)
            with env_vars(SCION_MODEL="Gemini-Custom-Preview"):
                model = provision._resolve_model(ctx)
        self.assertEqual(model, "Gemini-Custom-Preview")

    def test_scion_model_unset_uses_harness_config_model_tier(self) -> None:
        # harness_config.model carries a raw tier (e.g. from an older
        # template) -- it must be resolved through model_aliases exactly like
        # SCION_MODEL would be, not passed through raw.
        with tempfile.TemporaryDirectory() as tmp, temporary_home(tmp):
            ctx = make_ctx(tmp, model="large")
            with env_vars(SCION_MODEL=None):
                model = provision._resolve_model(ctx)
        self.assertEqual(model, "gemini-4-neon")

    def test_scion_model_unset_uses_harness_config_model_extra_large(self) -> None:
        with tempfile.TemporaryDirectory() as tmp, temporary_home(tmp):
            ctx = make_ctx(tmp, model="extra-large")
            with env_vars(SCION_MODEL=None):
                model = provision._resolve_model(ctx)
        self.assertEqual(model, "gemini-4-neon")

    def test_scion_model_unset_uses_harness_config_model_xl_shorthand(self) -> None:
        with tempfile.TemporaryDirectory() as tmp, temporary_home(tmp):
            ctx = make_ctx(tmp, model="xl")
            with env_vars(SCION_MODEL=None):
                model = provision._resolve_model(ctx)
        self.assertEqual(model, "gemini-4-neon")

    def test_agy_model_env_is_ignored(self) -> None:
        # AGY_MODEL support was removed (ptone/scion#9679): it must be ignored
        # both when harness_config.model is set and when it is omitted.
        for label, cfg_model in (("with_config_model", "medium"), ("without_config_model", None)):
            with self.subTest(case=label), tempfile.TemporaryDirectory() as tmp, temporary_home(tmp):
                ctx = make_ctx(tmp, model=cfg_model)
                with env_vars(SCION_MODEL=None, AGY_MODEL="agy-operator-model"):
                    model = provision._resolve_model(ctx)
                self.assertEqual(model, ANTIGRAVITY_MODEL_ALIASES["medium"])

    def test_medium_alias_fallback_when_nothing_requested(self) -> None:
        with tempfile.TemporaryDirectory() as tmp, temporary_home(tmp):
            ctx = make_ctx(tmp)
            with env_vars(SCION_MODEL=None):
                model = provision._resolve_model(ctx)
        self.assertEqual(model, ANTIGRAVITY_MODEL_ALIASES["medium"])
        self.assertNotEqual(model, provision.FLASH_MODEL)

    def test_changing_medium_alias_changes_default(self) -> None:
        custom_aliases = dict(ANTIGRAVITY_MODEL_ALIASES, medium="gemini-next-medium")
        with tempfile.TemporaryDirectory() as tmp, temporary_home(tmp):
            ctx = make_ctx(tmp, model_aliases=custom_aliases)
            with env_vars(SCION_MODEL=None):
                model = provision._resolve_model(ctx)
        self.assertEqual(model, "gemini-next-medium")

    def test_flash_model_last_resort_when_medium_alias_missing_or_blank(self) -> None:
        cases = (
            ("missing_table", None),
            ("empty_table", {}),
            ("no_medium_key", {"large": "gemini-4-neon-medium"}),
            ("blank_medium", {"medium": "   "}),
            ("non_dict_aliases", "not-a-dict"),
        )
        for label, aliases in cases:
            with self.subTest(case=label):
                with tempfile.TemporaryDirectory() as tmp, temporary_home(tmp):
                    ctx = make_ctx(tmp, model_aliases=aliases)
                    with env_vars(SCION_MODEL=None):
                        model = provision._resolve_model(ctx)
                self.assertEqual(model, provision.FLASH_MODEL)

    # --- Precedence ordering (review round 1, R1) -----------------------
    # Each test below pins one step of the precedence chain by setting both
    # the winning source and the next lower one, so a mutant that swaps two
    # steps' check order fails here.

    def test_scion_model_wins_over_harness_config_model(self) -> None:
        with tempfile.TemporaryDirectory() as tmp, temporary_home(tmp):
            ctx = make_ctx(tmp, model="large")
            with env_vars(SCION_MODEL="medium"):
                model = provision._resolve_model(ctx)
        self.assertEqual(model, "gemini-4-hydrogen")

    def test_blank_scion_model_falls_through_to_harness_config_model(self) -> None:
        # Whitespace-only SCION_MODEL must be treated as unset, not as a
        # (non-matching) concrete model that would block the fallback chain.
        with tempfile.TemporaryDirectory() as tmp, temporary_home(tmp):
            ctx = make_ctx(tmp, model="small")
            with env_vars(SCION_MODEL="  "):
                model = provision._resolve_model(ctx)
        self.assertEqual(model, "gemini-4-hydrogen")

    def test_harness_config_model_concrete_id_case_preserved(self) -> None:
        with tempfile.TemporaryDirectory() as tmp, temporary_home(tmp):
            ctx = make_ctx(tmp, model="Gemini-Custom-Preview")
            with env_vars(SCION_MODEL=None):
                model = provision._resolve_model(ctx)
        self.assertEqual(model, "Gemini-Custom-Preview")


class SettingsJsonReprovisionTest(unittest.TestCase):
    """Covers settings.json pre-staging and re-provisioning (ptone/scion#2453,
    ptone/scion#9679): onboarding defaults and api-key modelProvider are
    maintained while unrelated keys are preserved, and _prestage_onboarding
    does NOT write model IDs into settings.json's "model" field (agy 1.5.18
    matches display labels only in settings.json; models reach agy via --model).
    """

    def test_existing_settings_preserves_other_keys_and_does_not_write_model_id(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            cli_dir = os.path.join(tmp, ".gemini", "antigravity-cli")
            os.makedirs(cli_dir, exist_ok=True)
            settings_path = os.path.join(cli_dir, "settings.json")
            with open(settings_path, "w", encoding="utf-8") as f:
                json.dump(
                    {
                        "colorScheme": "light",
                        "customUserSetting": "keep-me",
                    },
                    f,
                )

            provision._prestage_onboarding(
                tmp,
                workspace=os.path.join(tmp, "workspace"),
                model="gemini-4-hydrogen-medium",
            )

            with open(settings_path, "r", encoding="utf-8") as f:
                settings = json.load(f)

        self.assertNotIn("model", settings)
        self.assertEqual(settings["customUserSetting"], "keep-me")
        self.assertEqual(settings["colorScheme"], "light")

    def test_existing_settings_user_set_color_scheme_preserved(self) -> None:
        # Upstream Gemini review comment (GoogleCloudPlatform/scion#2190,
        # harnesses/antigravity/provision.py:630): back-filling missing
        # onboarding defaults into a valid-but-incomplete existing file must
        # not override a value the user (or a prior provision) already set.
        with tempfile.TemporaryDirectory() as tmp:
            cli_dir = os.path.join(tmp, ".gemini", "antigravity-cli")
            os.makedirs(cli_dir, exist_ok=True)
            settings_path = os.path.join(cli_dir, "settings.json")
            with open(settings_path, "w", encoding="utf-8") as f:
                json.dump({"colorScheme": "light"}, f)

            provision._prestage_onboarding(
                tmp,
                workspace=os.path.join(tmp, "workspace"),
                model="gemini-4-hydrogen-medium",
            )

            with open(settings_path, "r", encoding="utf-8") as f:
                settings = json.load(f)

        self.assertEqual(settings["colorScheme"], "light")
        self.assertNotIn("model", settings)

    def test_existing_settings_missing_onboarding_complete_is_backfilled(self) -> None:
        # Upstream Gemini review comment: a valid existing settings.json that
        # lacks onboardingComplete (e.g. hand-edited, or written by an older
        # provisioner version) must get it back-filled -- otherwise a
        # headless agent stalls on AGY's interactive onboarding, which this
        # key exists to skip -- while every other key is preserved.
        with tempfile.TemporaryDirectory() as tmp:
            cli_dir = os.path.join(tmp, ".gemini", "antigravity-cli")
            os.makedirs(cli_dir, exist_ok=True)
            settings_path = os.path.join(cli_dir, "settings.json")
            with open(settings_path, "w", encoding="utf-8") as f:
                json.dump({"customUserSetting": "keep-me"}, f)

            provision._prestage_onboarding(
                tmp,
                workspace=os.path.join(tmp, "workspace"),
                model="gemini-4-hydrogen-medium",
            )

            with open(settings_path, "r", encoding="utf-8") as f:
                settings = json.load(f)

        self.assertIs(settings["onboardingComplete"], True)
        self.assertEqual(settings["customUserSetting"], "keep-me")
        self.assertNotIn("model", settings)

    def test_fresh_settings_disables_feedback_survey_and_preserves_defaults(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            workspace = os.path.join(tmp, "workspace")
            provision._prestage_onboarding(
                tmp,
                workspace=workspace,
                model="gemini-4-hydrogen-medium",
            )
            settings_path = os.path.join(
                tmp, ".gemini", "antigravity-cli", "settings.json"
            )
            with open(settings_path, "r", encoding="utf-8") as f:
                settings = json.load(f)

        self.assertIs(settings["showFeedbackSurvey"], False)
        self.assertEqual(settings["colorScheme"], "dark")
        self.assertIs(settings["onboardingComplete"], True)
        self.assertEqual(settings["trustedWorkspaces"], [workspace])

    def test_existing_settings_missing_feedback_survey_is_backfilled(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            cli_dir = os.path.join(tmp, ".gemini", "antigravity-cli")
            os.makedirs(cli_dir, exist_ok=True)
            settings_path = os.path.join(cli_dir, "settings.json")
            with open(settings_path, "w", encoding="utf-8") as f:
                json.dump(
                    {
                        "colorScheme": "light",
                        "onboardingComplete": True,
                        "customUserSetting": "keep-me",
                    },
                    f,
                )

            provision._prestage_onboarding(
                tmp,
                workspace=os.path.join(tmp, "workspace"),
                model="gemini-4-hydrogen-medium",
            )

            with open(settings_path, "r", encoding="utf-8") as f:
                settings = json.load(f)

        self.assertIs(settings["showFeedbackSurvey"], False)
        self.assertEqual(settings["colorScheme"], "light")
        self.assertEqual(settings["customUserSetting"], "keep-me")

    def test_existing_settings_user_set_feedback_survey_preserved(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            cli_dir = os.path.join(tmp, ".gemini", "antigravity-cli")
            os.makedirs(cli_dir, exist_ok=True)
            settings_path = os.path.join(cli_dir, "settings.json")
            with open(settings_path, "w", encoding="utf-8") as f:
                json.dump(
                    {
                        "colorScheme": "light",
                        "onboardingComplete": True,
                        "showFeedbackSurvey": True,
                    },
                    f,
                )

            provision._prestage_onboarding(
                tmp,
                workspace=os.path.join(tmp, "workspace"),
                model="gemini-4-hydrogen-medium",
            )

            with open(settings_path, "r", encoding="utf-8") as f:
                settings = json.load(f)

        self.assertIs(settings["showFeedbackSurvey"], True)
        self.assertEqual(settings["colorScheme"], "light")

    def test_existing_settings_workspace_appended_to_trusted_workspaces(self) -> None:
        # Upstream Gemini review comment: the current workspace must be
        # present in trustedWorkspaces (the trust-dialog skip) even on
        # re-provision into a settings.json that already lists other
        # workspaces -- existing entries must be kept, not replaced.
        with tempfile.TemporaryDirectory() as tmp:
            cli_dir = os.path.join(tmp, ".gemini", "antigravity-cli")
            os.makedirs(cli_dir, exist_ok=True)
            settings_path = os.path.join(cli_dir, "settings.json")
            with open(settings_path, "w", encoding="utf-8") as f:
                json.dump(
                    {"trustedWorkspaces": ["/some/other/workspace"]},
                    f,
                )

            workspace = os.path.join(tmp, "workspace")
            provision._prestage_onboarding(tmp, workspace=workspace, model="gemini-4-hydrogen-medium")

            with open(settings_path, "r", encoding="utf-8") as f:
                settings = json.load(f)

        self.assertEqual(
            settings["trustedWorkspaces"], ["/some/other/workspace", workspace]
        )
        self.assertNotIn("model", settings)

    def test_existing_settings_model_provider_still_set_for_api_key_auth(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            cli_dir = os.path.join(tmp, ".gemini", "antigravity-cli")
            os.makedirs(cli_dir, exist_ok=True)
            settings_path = os.path.join(cli_dir, "settings.json")
            with open(settings_path, "w", encoding="utf-8") as f:
                json.dump({}, f)

            provision._prestage_onboarding(
                tmp,
                workspace=os.path.join(tmp, "workspace"),
                model="gemini-4-hydrogen-medium",
                auth_method="api-key",
            )

            with open(settings_path, "r", encoding="utf-8") as f:
                settings = json.load(f)

        self.assertNotIn("model", settings)
        self.assertEqual(settings["modelProvider"], "gemini")

    def test_existing_settings_model_provider_absent_for_non_api_key_auth(self) -> None:
        # Review round 2, O1: the api-key-only modelProvider guard is a
        # rewritten branch in this PR, and writing modelProvider under
        # vertex-ai/ADC/oauth would be the auth-mode regression the brief
        # warns about. Pin it for the existing-file path.
        with tempfile.TemporaryDirectory() as tmp:
            cli_dir = os.path.join(tmp, ".gemini", "antigravity-cli")
            os.makedirs(cli_dir, exist_ok=True)
            settings_path = os.path.join(cli_dir, "settings.json")
            with open(settings_path, "w", encoding="utf-8") as f:
                json.dump({}, f)

            provision._prestage_onboarding(
                tmp,
                workspace=os.path.join(tmp, "workspace"),
                model="gemini-4-hydrogen-medium",
                auth_method="vertex-ai",
            )

            with open(settings_path, "r", encoding="utf-8") as f:
                settings = json.load(f)

        self.assertNotIn("model", settings)
        self.assertNotIn("modelProvider", settings)

    def test_malformed_existing_settings_model_provider_absent_for_non_api_key_auth(self) -> None:
        # Same as above (O1), but for the malformed-file fallback path added
        # in round 1 (R2), per the review's "also covers the 'every auth
        # mode' wording" suggestion.
        with tempfile.TemporaryDirectory() as tmp:
            cli_dir = os.path.join(tmp, ".gemini", "antigravity-cli")
            os.makedirs(cli_dir, exist_ok=True)
            settings_path = os.path.join(cli_dir, "settings.json")
            with open(settings_path, "w", encoding="utf-8") as f:
                f.write("{bad json")

            provision._prestage_onboarding(
                tmp,
                workspace=os.path.join(tmp, "workspace"),
                model="gemini-4-hydrogen-medium",
                auth_method="vertex-ai",
            )

            with open(settings_path, "r", encoding="utf-8") as f:
                settings = json.load(f)

        self.assertNotIn("model", settings)
        self.assertNotIn("modelProvider", settings)

    def test_non_utf8_existing_settings_falls_back_to_fresh_defaults(self) -> None:
        # Review round 3, O1: load_json's open() raises UnicodeDecodeError
        # (a ValueError, not a json.JSONDecodeError) on a non-UTF-8 file.
        # This read now runs in every auth mode (not just api-key, as
        # before this PR), so a non-UTF-8 settings.json must fall back to
        # the fresh defaults instead of crashing provisioning.
        with tempfile.TemporaryDirectory() as tmp:
            cli_dir = os.path.join(tmp, ".gemini", "antigravity-cli")
            os.makedirs(cli_dir, exist_ok=True)
            settings_path = os.path.join(cli_dir, "settings.json")
            with open(settings_path, "wb") as f:
                f.write(b"\xff\xfe{")

            workspace = os.path.join(tmp, "workspace")
            provision._prestage_onboarding(
                tmp,
                workspace=workspace,
                model="gemini-4-hydrogen-medium",
                auth_method="vertex-ai",
            )

            with open(settings_path, "r", encoding="utf-8") as f:
                settings = json.load(f)

        self.assertNotIn("model", settings)
        self.assertNotIn("modelProvider", settings)
        self.assertIs(settings["onboardingComplete"], True)
        self.assertEqual(settings["trustedWorkspaces"], [workspace])

    def test_malformed_existing_settings_falls_back_to_fresh_defaults(self) -> None:
        # Review round 1, R2: a malformed (or unexpectedly non-dict) existing
        # settings.json must not be rewritten as bare {"model": ...} -- that
        # drops onboardingComplete/trustedWorkspaces, which this function
        # exists to pre-stage so a headless agent skips AGY's interactive
        # onboarding/trust prompts. It should fall back to the same fresh
        # defaults the first-creation path writes, same as if the file never
        # existed, with modelProvider for api-key applied on top.
        with tempfile.TemporaryDirectory() as tmp:
            cli_dir = os.path.join(tmp, ".gemini", "antigravity-cli")
            os.makedirs(cli_dir, exist_ok=True)
            settings_path = os.path.join(cli_dir, "settings.json")
            with open(settings_path, "w", encoding="utf-8") as f:
                f.write("{bad json")

            workspace = os.path.join(tmp, "workspace")
            provision._prestage_onboarding(
                tmp,
                workspace=workspace,
                model="gemini-4-hydrogen-medium",
                auth_method="api-key",
            )

            with open(settings_path, "r", encoding="utf-8") as f:
                settings = json.load(f)

        self.assertNotIn("model", settings)
        self.assertEqual(settings["modelProvider"], "gemini")
        self.assertIs(settings["onboardingComplete"], True)
        self.assertEqual(settings["trustedWorkspaces"], [workspace])

    def test_existing_settings_stale_gemini_model_provider_removed_on_vertex_ai_reprovision(self) -> None:
        # ptone/scion#10702: an agent first provisioned under api-key has
        # modelProvider="gemini" in settings.json; reprovisioning under
        # vertex-ai (or any non-api-key auth) must drop that stale key while
        # preserving other existing keys.
        with tempfile.TemporaryDirectory() as tmp:
            cli_dir = os.path.join(tmp, ".gemini", "antigravity-cli")
            os.makedirs(cli_dir, exist_ok=True)
            settings_path = os.path.join(cli_dir, "settings.json")
            workspace = os.path.join(tmp, "workspace")
            with open(settings_path, "w", encoding="utf-8") as f:
                json.dump(
                    {
                        "colorScheme": "light",
                        "onboardingComplete": True,
                        "trustedWorkspaces": [workspace],
                        "modelProvider": "gemini",
                        "customUserSetting": "keep-me",
                    },
                    f,
                )

            provision._prestage_onboarding(
                tmp,
                workspace=workspace,
                auth_method="vertex-ai",
            )

            with open(settings_path, "r", encoding="utf-8") as f:
                settings = json.load(f)

        self.assertNotIn("modelProvider", settings)
        self.assertEqual(settings["colorScheme"], "light")
        self.assertEqual(settings["customUserSetting"], "keep-me")
        self.assertIs(settings["onboardingComplete"], True)
        self.assertEqual(settings["trustedWorkspaces"], [workspace])

    def test_existing_settings_non_gemini_model_provider_preserved_on_non_api_key_reprovision(self) -> None:
        # ptone/scion#10702: only the api-key-provisioned "gemini" value is
        # removed; an explicit/unknown modelProvider value is left untouched.
        with tempfile.TemporaryDirectory() as tmp:
            cli_dir = os.path.join(tmp, ".gemini", "antigravity-cli")
            os.makedirs(cli_dir, exist_ok=True)
            settings_path = os.path.join(cli_dir, "settings.json")
            workspace = os.path.join(tmp, "workspace")
            with open(settings_path, "w", encoding="utf-8") as f:
                json.dump(
                    {
                        "colorScheme": "dark",
                        "onboardingComplete": True,
                        "trustedWorkspaces": [workspace],
                        "modelProvider": "custom-provider",
                    },
                    f,
                )

            provision._prestage_onboarding(
                tmp,
                workspace=workspace,
                auth_method="vertex-ai",
            )

            with open(settings_path, "r", encoding="utf-8") as f:
                settings = json.load(f)

        self.assertEqual(settings["modelProvider"], "custom-provider")

    def test_provision_api_key_then_reprovision_vertex_ai_drops_stale_model_provider(self) -> None:
        # ptone/scion#10702: end-to-end provision() across an api-key ->
        # vertex-ai (ADC) resume on the same agent home.
        with tempfile.TemporaryDirectory() as tmp:
            settings_path = os.path.join(
                tmp, ".gemini", "antigravity-cli", "settings.json"
            )
            with unittest.mock.patch.dict(
                os.environ,
                {
                    "GEMINI_API_KEY": "test-key",
                    "GOOGLE_API_KEY": "",
                    "GOOGLE_CLOUD_PROJECT": "",
                    "GOOGLE_CLOUD_LOCATION": "",
                    "GOOGLE_CLOUD_REGION": "",
                    "AGY_TOKEN": "",
                },
            ):
                _invoke(tmp, env_vars=["GEMINI_API_KEY"])

            with open(settings_path, "r", encoding="utf-8") as f:
                first_settings = json.load(f)
            self.assertEqual(first_settings["modelProvider"], "gemini")

            first_settings["customUserSetting"] = "keep-me"
            with open(settings_path, "w", encoding="utf-8") as f:
                json.dump(first_settings, f)

            with unittest.mock.patch.object(
                provision,
                "_probe_agy_version",
                return_value=provision._AgyVersionProbe((1, 2, 12), "ok", ""),
            ):
                with unittest.mock.patch.dict(
                    os.environ,
                    {
                        "GEMINI_API_KEY": "",
                        "GOOGLE_API_KEY": "",
                        "GOOGLE_CLOUD_PROJECT": "proj-1",
                        "GOOGLE_CLOUD_REGION": "us-central1",
                        "GOOGLE_CLOUD_LOCATION": "",
                        "AGY_TOKEN": "",
                    },
                ):
                    env = _invoke(
                        tmp,
                        env_vars=["GOOGLE_CLOUD_PROJECT", "GOOGLE_CLOUD_REGION"],
                    )

            with open(settings_path, "r", encoding="utf-8") as f:
                resumed_settings = json.load(f)

        self.assertEqual(env.get("AGY_ADC_AUTH"), "true")
        self.assertNotIn("modelProvider", resumed_settings)
        self.assertEqual(resumed_settings["customUserSetting"], "keep-me")
        self.assertIs(resumed_settings["onboardingComplete"], True)


def _load_shipped_config() -> dict[str, Any]:
    """Load model and model_aliases from the shipped harnesses/antigravity/config.yaml."""
    config_path = os.path.join(os.path.dirname(__file__), "config.yaml")
    cfg: dict[str, Any] = {}
    in_aliases = False
    aliases: dict[str, str] = {}
    with open(config_path, "r", encoding="utf-8") as f:
        for raw_line in f:
            line = raw_line.split("#", 1)[0].rstrip()
            if not line.strip():
                continue
            if not line[0].isspace():
                in_aliases = False
                key, sep, val = line.partition(":")
                if not sep:
                    continue
                key = key.strip()
                val = val.strip().strip('"').strip("'")
                if key == "model" and val:
                    cfg["model"] = val
                elif key == "model_aliases":
                    in_aliases = True
            elif in_aliases:
                key, sep, val = line.strip().partition(":")
                if sep:
                    aliases[key.strip()] = val.strip().strip('"').strip("'")
    if aliases:
        cfg["model_aliases"] = aliases
    return cfg


class ProvisionModelWiringTest(unittest.TestCase):
    """Covers ptone/scion#2453, #9153, and #9679: drive the real provision()
    entry point via _invoke and execute the generated agy-wrapper.sh against a
    stub agy binary so we verify both:
      1. The resolved model reaches agy via --model on argv when omitted by the
         caller (default, SCION_MODEL), while an explicit --model passed on
         argv wins without duplication, and legacy AGY_MODEL is ignored.
      2. settings.json is never given a model ID in its "model" key (which agy
         1.5.18 matches against display labels only).
    """

    def _run_wrapper(
        self,
        tmp: str,
        wrapper_args: list[str],
        *,
        scion_model: str | None = None,
        extra_env: dict[str, str] | None = None,
        harness_config: dict[str, Any] | None = None,
    ) -> tuple[list[str], dict[str, Any]]:
        """Provision with vertex-ai (ADC, skips dbus/keyring) and execute
        agy-wrapper.sh with stubbed agy, returning (agy_argv, settings_json)."""
        if harness_config is None:
            harness_config = _load_shipped_config()
        provision_env: dict[str, str | None] = {
            "SCION_MODEL": scion_model,
            "GOOGLE_CLOUD_PROJECT": "test-proj",
            "GOOGLE_CLOUD_LOCATION": "global",
            "GOOGLE_CLOUD_REGION": None,
        }
        if extra_env:
            provision_env.update(extra_env)
        with env_vars(**provision_env), unittest.mock.patch.object(
            provision,
            "_probe_agy_version",
            return_value=provision._AgyVersionProbe((1, 5, 18), "ok", ""),
        ):
            _invoke(
                tmp,
                env_vars=["GOOGLE_CLOUD_PROJECT", "GOOGLE_CLOUD_LOCATION"],
                explicit_type="vertex-ai",
                harness_config=harness_config,
            )

        wrapper_path = os.path.join(tmp, ".scion", "harness", "agy-wrapper.sh")
        check = subprocess.run(["bash", "-n", wrapper_path], capture_output=True, text=True)
        self.assertEqual(check.returncode, 0, f"bash -n failed: {check.stderr}")

        stub_bin = os.path.join(tmp, "stub-bin")
        os.makedirs(stub_bin, exist_ok=True)
        argv_out = os.path.join(tmp, "agy-argv.json")
        stub_agy = os.path.join(stub_bin, "agy")
        with open(stub_agy, "w", encoding="utf-8") as f:
            f.write(
                "#!/usr/bin/env python3\n"
                "import json, sys\n"
                f"with open({argv_out!r}, 'w', encoding='utf-8') as out:\n"
                "    json.dump(sys.argv[1:], out)\n"
            )
        os.chmod(stub_agy, 0o755)

        run_env = {
            "PATH": stub_bin + os.pathsep + os.environ.get("PATH", ""),
            "HOME": tmp,
            "GOOGLE_CLOUD_PROJECT": "test-proj",
            "GOOGLE_CLOUD_LOCATION": "global",
        }
        if extra_env:
            run_env.update(extra_env)
        res = subprocess.run(
            [wrapper_path, *wrapper_args],
            env=run_env,
            capture_output=True,
            text=True,
        )
        self.assertEqual(res.returncode, 0, f"wrapper failed: {res.stderr}")
        with open(argv_out, "r", encoding="utf-8") as f:
            agy_argv = json.load(f)
        settings_path = os.path.join(tmp, ".gemini", "antigravity-cli", "settings.json")
        with open(settings_path, "r", encoding="utf-8") as f:
            settings = json.load(f)
        return agy_argv, settings

    def test_unset_model_passes_default_medium_alias_on_argv_and_not_settings_json(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            argv, settings = self._run_wrapper(tmp, ["-prompt-interactive", "hello"])
        self.assertNotIn("model", settings)
        self.assertEqual(argv.count("--model"), 1)
        idx = argv.index("--model")
        self.assertEqual(argv[idx + 1], ANTIGRAVITY_MODEL_ALIASES["medium"])
        self.assertNotEqual(argv[idx + 1], provision.FLASH_MODEL)
        self.assertEqual(argv[-2:], ["-prompt-interactive", "hello"])

    def test_scion_model_tier_reaches_agy_via_wrapper_and_not_settings_json(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            argv, settings = self._run_wrapper(tmp, [], scion_model="large")
        self.assertNotIn("model", settings)
        self.assertEqual(argv.count("--model"), 1)
        idx = argv.index("--model")
        self.assertEqual(argv[idx + 1], "gemini-4-neon")

    def test_explicit_caller_model_flag_wins_without_duplication(self) -> None:
        for flag_args in (
            ["--model", "user-model", "-prompt-interactive", "hi"],
            ["--model=user-model", "-prompt-interactive", "hi"],
            ["-model", "user-model", "-prompt-interactive", "hi"],
            ["-model=user-model", "-prompt-interactive", "hi"],
        ):
            with self.subTest(flag_args=flag_args), tempfile.TemporaryDirectory() as tmp:
                argv, settings = self._run_wrapper(tmp, flag_args)
                self.assertNotIn("model", settings)
                self.assertNotIn(ANTIGRAVITY_MODEL_ALIASES["medium"], argv)
                self.assertEqual(argv[1:], flag_args)

    def test_model_flag_after_double_dash_still_injects_default(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            argv, _ = self._run_wrapper(tmp, ["--", "--model", "not-a-flag"])
        self.assertEqual(argv[1:3], ["--model", ANTIGRAVITY_MODEL_ALIASES["medium"]])
        self.assertEqual(argv[3:], ["--", "--model", "not-a-flag"])

    def test_task_text_matching_model_flag_still_injects_default(self) -> None:
        for task_args in (
            ["-prompt-interactive", "--model"],
            ["-prompt-interactive", "--model=not-a-flag"],
            ["--prompt-interactive", "-model"],
        ):
            with self.subTest(task_args=task_args), tempfile.TemporaryDirectory() as tmp:
                argv, _ = self._run_wrapper(tmp, task_args)
                self.assertEqual(argv[1:3], ["--model", ANTIGRAVITY_MODEL_ALIASES["medium"]])
                self.assertEqual(argv[3:], task_args)

    def test_resume_without_model_flag_receives_default_model(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            argv, _ = self._run_wrapper(tmp, ["-continue"])
        self.assertEqual(argv[1:3], ["--model", ANTIGRAVITY_MODEL_ALIASES["medium"]])
        self.assertIn("-continue", argv)

    def test_model_aliases_fixture_matches_config_yaml(self) -> None:
        """Guard against drift between ANTIGRAVITY_MODEL_ALIASES and config.yaml (ptone/scion#5198)."""
        shipped = _load_shipped_config()
        self.assertEqual(
            ANTIGRAVITY_MODEL_ALIASES,
            shipped.get("model_aliases"),
            "ANTIGRAVITY_MODEL_ALIASES in provision_test.py must match harnesses/antigravity/config.yaml",
        )

    def test_shipped_config_precedence_and_ignores_agy_model(self) -> None:
        """Runs against the real shipped harnesses/antigravity/config.yaml:
        asserts config.yaml declares model: medium, verifies precedence
        explicit --model (all four flag forms) > template model > harness
        default medium, and confirms AGY_MODEL in the environment is ignored.
        """
        shipped = _load_shipped_config()
        self.assertEqual(
            shipped.get("model"),
            "medium",
            "shipped harnesses/antigravity/config.yaml must declare model: medium",
        )
        expected_default = shipped["model_aliases"]["medium"]
        expected_template = shipped["model_aliases"]["large"]
        ignored_env = {"AGY_MODEL": "agy-operator-model"}

        # 1. Harness default wins when no explicit flag or template model is set,
        #    and AGY_MODEL is ignored (both with shipped config and when model is
        #    omitted from harness_config).
        shipped_no_model = {"model_aliases": dict(shipped["model_aliases"])}
        for label, cfg in (("shipped", shipped), ("without_model_key", shipped_no_model)):
            with self.subTest(case=f"default_{label}"), tempfile.TemporaryDirectory() as tmp:
                argv, settings = self._run_wrapper(
                    tmp,
                    ["-prompt-interactive", "hello"],
                    extra_env=ignored_env,
                    harness_config=cfg,
                )
                self.assertNotIn("model", settings)
                self.assertEqual(argv[1:3], ["--model", expected_default])
                self.assertNotIn("agy-operator-model", argv)

        # 2. Template model (SCION_MODEL) beats harness default and AGY_MODEL.
        with self.subTest(case="template_over_default"), tempfile.TemporaryDirectory() as tmp:
            argv, settings = self._run_wrapper(
                tmp,
                ["-prompt-interactive", "hello"],
                scion_model="large",
                extra_env=ignored_env,
                harness_config=shipped,
            )
            self.assertNotIn("model", settings)
            self.assertEqual(argv[1:3], ["--model", expected_template])
            self.assertNotIn("agy-operator-model", argv)

        # 3. Explicit --model (all four flag forms) beats template model,
        #    harness default, and AGY_MODEL without duplication.
        for flag_args in (
            ["--model", "explicit-model", "-prompt-interactive", "hi"],
            ["--model=explicit-model", "-prompt-interactive", "hi"],
            ["-model", "explicit-model", "-prompt-interactive", "hi"],
            ["-model=explicit-model", "-prompt-interactive", "hi"],
        ):
            with self.subTest(case="explicit", flag_args=flag_args), tempfile.TemporaryDirectory() as tmp:
                argv, settings = self._run_wrapper(
                    tmp,
                    flag_args,
                    scion_model="large",
                    extra_env=ignored_env,
                    harness_config=shipped,
                )
                self.assertNotIn("model", settings)
                self.assertEqual(argv[1:], flag_args)
                self.assertNotIn(expected_default, argv)
                self.assertNotIn(expected_template, argv)
                self.assertNotIn("agy-operator-model", argv)

    def test_model_with_spaces_is_shell_quoted_as_single_argv_token(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            argv, _ = self._run_wrapper(tmp, [], scion_model="Gemini 4 Hydrogen (Medium)")
        self.assertEqual(argv[1:3], ["--model", "Gemini 4 Hydrogen (Medium)"])



# Mirrors harnesses/antigravity/config.yaml's `thinking:` block exactly. The
# Go test TestEmbeddedHarnessThinkingBlocks pins the yaml side to the same
# literal table, so the two cannot drift.
ANTIGRAVITY_THINKING = {
    "levels": [
        {"max": 25, "value": "low"},
        {"max": 50, "value": "medium"},
        {"max": 75, "value": "high"},
        {"max": 100, "value": "xhigh"},
    ],
}


class ProvisionThinkingWiringTest(unittest.TestCase):
    """ptone/scion#2673: the level -> `agy --effort` tier table moved from a
    hard-coded _resolve_thinking_tier into config.yaml's `thinking:` block
    (quartile cut points 25 low / 50 medium / 100 high). Drives the real
    provision() entry point and reads the generated agy-wrapper.sh."""

    def _wrapper(
        self,
        raw: str | None,
        thinking: dict[str, Any] | None = None,
        *,
        omit_thinking: bool = False,
    ) -> tuple[str, list[str]]:
        """Provision and return (agy-wrapper.sh, warnings). `thinking`
        None means config.yaml's table; any other value, including {}, is
        passed through as-is. omit_thinking drops the key entirely."""
        harness_config: dict[str, Any] = {"model_aliases": dict(ANTIGRAVITY_MODEL_ALIASES)}
        if not omit_thinking:
            harness_config["thinking"] = ANTIGRAVITY_THINKING if thinking is None else thinking
        warnings: list[str] = []
        real_warn = scion_harness.ProvisionContext.warn

        def capture(ctx: Any, message: str) -> None:
            warnings.append(message)
            real_warn(ctx, message)

        with tempfile.TemporaryDirectory() as tmp:
            with env_vars(SCION_THINKING_LEVEL=raw, SCION_MODEL=None), \
                    unittest.mock.patch.object(scion_harness.ProvisionContext, "warn", capture):
                _invoke(
                    tmp,
                    env_vars=[],
                    explicit_type="none",
                    harness_config=harness_config,
                )
            wrapper_path = os.path.join(tmp, ".scion", "harness", "agy-wrapper.sh")
            with open(wrapper_path, "r", encoding="utf-8") as f:
                return f.read(), warnings

    def test_effort_tier_follows_quartile_table(self) -> None:
        cases = (
            ("0", "low"),
            ("25", "low"),
            ("26", "medium"),
            ("30", "medium"),  # low under the old 50/75 cut points
            ("50", "medium"),
            ("51", "high"),
            ("60", "high"),  # medium under the old 50/75 cut points
            ("75", "high"),
            ("76", "xhigh"),
            ("100", "xhigh"),
            ("150", "xhigh"),
            ("-5", "low"),  # silently dropped by the old .isdigit() check
        )
        for raw, tier in cases:
            with self.subTest(raw=raw):
                wrapper, warnings = self._wrapper(raw)
                self.assertEqual(wrapper.count("--effort"), 1)
                self.assertEqual(warnings, [])
                if tier != "xhigh":
                    self.assertIn(f"--effort {tier} ", wrapper)
                else:
                    # xhigh is resolved per-model at runtime in agy-wrapper.sh.
                    self.assertIn("--effort ", wrapper)
                    self.assertIn("xhigh", wrapper)

    def test_effort_tier_is_shell_quoted(self) -> None:
        """Tier values come from config.yaml (any non-empty string), so a
        typo like "high max" must reach agy as one quoted argument rather
        than splitting the wrapper's command line."""
        thinking = {"levels": [{"max": 100, "value": "high max"}]}
        wrapper, _ = self._wrapper("60", thinking)
        self.assertIn("--effort 'high max' ", wrapper)
        self.assertNotIn("--effort high max", wrapper)

    def test_missing_thinking_block_warns_when_level_requested(self) -> None:
        """Gemini review G1: a stale/customized config.yaml without the
        thinking block silently drops a requested level, so warn."""
        for label, kwargs in (("omitted", {"omit_thinking": True}), ("empty", {"thinking": {}})):
            with self.subTest(block=label):
                wrapper, warnings = self._wrapper("60", **kwargs)
                self.assertNotIn("--effort", wrapper)
                self.assertTrue(
                    any("no thinking block" in w for w in warnings),
                    f"expected a missing-thinking-block warning, got: {warnings}",
                )

    def test_missing_thinking_block_silent_without_level(self) -> None:
        """No level requested -> no --effort is the intended outcome, so a
        missing block must not warn on every start."""
        for raw in (None, "   "):
            with self.subTest(raw=raw):
                wrapper, warnings = self._wrapper(raw, omit_thinking=True)
                self.assertNotIn("--effort", wrapper)
                self.assertEqual(warnings, [])
                _, warnings = self._wrapper(raw, thinking={})
                self.assertFalse(
                    any("no thinking block" in w for w in warnings),
                    f"unexpected missing-thinking-block warning: {warnings}",
                )

    def test_unset_level_passes_no_effort_flag(self) -> None:
        for raw in (None, "", "   "):
            with self.subTest(raw=raw):
                wrapper, warnings = self._wrapper(raw)
                self.assertNotIn("--effort", wrapper)
                self.assertEqual(warnings, [])

    def test_invalid_level_passes_no_effort_flag_and_warns(self) -> None:
        for raw in ("abc", "1.5"):
            with self.subTest(raw=raw):
                wrapper, warnings = self._wrapper(raw)
                self.assertNotIn("--effort", wrapper)
                self.assertTrue(
                    any("not a valid integer" in w for w in warnings),
                    f"expected an invalid-level warning, got: {warnings}",
                )


class ProvisionModelEffortConflictTest(unittest.TestCase):
    """Covers ptone/scion#10674 (Option a, precedence P1): when
    SCION_THINKING_LEVEL resolves to a tier (`--effort <tier>`), any trailing
    effort suffix (`-low`, `-medium`, `-high`, `-xhigh`, `-max`) on `--model`
    is stripped in both the provisioner fallback and the wrapper's caller argv
    rewriting so agy never sees a conflicting `--model` + `--effort` pair.
    When SCION_THINKING_LEVEL is unset, suffixed model IDs are preserved."""

    def _run_wrapper_with_thinking(
        self,
        tmp: str,
        wrapper_args: list[str],
        *,
        scion_model: str | None = None,
        thinking_level: str | None = None,
        harness_config: dict[str, Any] | None = None,
    ) -> list[str]:
        if harness_config is None:
            harness_config = _load_shipped_config()
            harness_config["thinking"] = ANTIGRAVITY_THINKING
        provision_env: dict[str, str | None] = {
            "SCION_MODEL": scion_model,
            "SCION_THINKING_LEVEL": thinking_level,
            "GOOGLE_CLOUD_PROJECT": "test-proj",
            "GOOGLE_CLOUD_LOCATION": "global",
            "GOOGLE_CLOUD_REGION": None,
        }
        with env_vars(**provision_env), unittest.mock.patch.object(
            provision,
            "_probe_agy_version",
            return_value=provision._AgyVersionProbe((1, 5, 22), "ok", ""),
        ):
            _invoke(
                tmp,
                env_vars=["GOOGLE_CLOUD_PROJECT", "GOOGLE_CLOUD_LOCATION"],
                explicit_type="vertex-ai",
                harness_config=harness_config,
            )

        wrapper_path = os.path.join(tmp, ".scion", "harness", "agy-wrapper.sh")
        check = subprocess.run(["bash", "-n", wrapper_path], capture_output=True, text=True)
        self.assertEqual(check.returncode, 0, f"bash -n failed: {check.stderr}")

        stub_bin = os.path.join(tmp, "stub-bin")
        os.makedirs(stub_bin, exist_ok=True)
        argv_out = os.path.join(tmp, "agy-argv.json")
        stub_agy = os.path.join(stub_bin, "agy")
        with open(stub_agy, "w", encoding="utf-8") as f:
            f.write(
                "#!/usr/bin/env python3\n"
                "import json, sys\n"
                f"with open({argv_out!r}, 'w', encoding='utf-8') as out:\n"
                "    json.dump(sys.argv[1:], out)\n"
            )
        os.chmod(stub_agy, 0o755)

        run_env = {
            "PATH": stub_bin + os.pathsep + os.environ.get("PATH", ""),
            "HOME": tmp,
            "GOOGLE_CLOUD_PROJECT": "test-proj",
            "GOOGLE_CLOUD_LOCATION": "global",
        }
        res = subprocess.run(
            [wrapper_path, *wrapper_args],
            env=run_env,
            capture_output=True,
            text=True,
        )
        self.assertEqual(res.returncode, 0, f"wrapper failed: {res.stderr}")
        with open(argv_out, "r", encoding="utf-8") as f:
            return json.load(f)

    def test_strip_effort_suffix_helper(self) -> None:
        cases = (
            ("gemini-4-neon-low", "gemini-4-neon"),
            ("gemini-4-neon-medium", "gemini-4-neon"),
            ("gemini-4-neon-high", "gemini-4-neon"),
            ("gemini-4-neon-xhigh", "gemini-4-neon"),
            ("gemini-4-neon-max", "gemini-4-neon"),
            ("gemini-4-neon", "gemini-4-neon"),
            ("gemini-3.1-pro", "gemini-3.1-pro"),
            ("my-custom-model-v2", "my-custom-model-v2"),
            ("-low", "-low"),
            ("-medium", "-medium"),
            ("", ""),
        )
        for raw, want in cases:
            with self.subTest(raw=raw):
                self.assertEqual(provision._strip_effort_suffix(raw), want)

    def test_broker_supplied_model_flag_stripped_across_all_forms_and_suffixes(self) -> None:
        cases = (
            (["--model", "gemini-4-neon-medium", "-prompt-interactive", "hi"], ["--model", "gemini-4-neon", "-prompt-interactive", "hi"]),
            (["--model=gemini-4-neon-medium", "-prompt-interactive", "hi"], ["--model=gemini-4-neon", "-prompt-interactive", "hi"]),
            (["-model", "gemini-4-neon-high", "-prompt-interactive", "hi"], ["-model", "gemini-4-neon", "-prompt-interactive", "hi"]),
            (["-model=gemini-4-neon-xhigh", "-prompt-interactive", "hi"], ["-model=gemini-4-neon", "-prompt-interactive", "hi"]),
            (["--model", "gemini-4-hydrogen-low", "-prompt-interactive", "hi"], ["--model", "gemini-4-hydrogen", "-prompt-interactive", "hi"]),
            (["--model=custom-model-max", "-prompt-interactive", "hi"], ["--model=custom-model", "-prompt-interactive", "hi"]),
        )
        for wrapper_args, want_tail in cases:
            with self.subTest(wrapper_args=wrapper_args), tempfile.TemporaryDirectory() as tmp:
                argv = self._run_wrapper_with_thinking(
                    tmp,
                    wrapper_args,
                    scion_model="large",
                    thinking_level="10",
                )
                self.assertEqual(
                    argv,
                    ["--dangerously-skip-permissions", "--effort", "low", *want_tail],
                )

    def test_fallback_model_args_stripped_when_caller_omits_model_flag(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            argv = self._run_wrapper_with_thinking(
                tmp,
                ["-prompt-interactive", "hello"],
                scion_model="large",
                thinking_level="10",
            )
        self.assertEqual(
            argv,
            [
                "--dangerously-skip-permissions",
                "--effort",
                "low",
                "--model",
                "gemini-4-neon",
                "-prompt-interactive",
                "hello",
            ],
        )

    def test_fallback_model_args_empty_wrapper_argv_with_thinking_level(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            argv = self._run_wrapper_with_thinking(
                tmp,
                [],
                scion_model="extra-large",
                thinking_level="50",
            )
        self.assertEqual(
            argv,
            [
                "--dangerously-skip-permissions",
                "--effort",
                "medium",
                "--model",
                "gemini-4-neon",
            ],
        )

    def test_unset_thinking_level_preserves_suffixed_models(self) -> None:
        # Broker-supplied suffixed model preserved intact when SCION_THINKING_LEVEL is unset.
        for model_id in ("gemini-4-neon-medium", "gemini-4-hydrogen-low", "gemini-4-neon-high"):
            with self.subTest(path="broker", model_id=model_id), tempfile.TemporaryDirectory() as tmp:
                argv = self._run_wrapper_with_thinking(
                    tmp,
                    ["--model", model_id, "-prompt-interactive", "hi"],
                    thinking_level=None,
                )
                self.assertEqual(
                    argv,
                    ["--dangerously-skip-permissions", "--model", model_id, "-prompt-interactive", "hi"],
                )

        # Fallback _model_args preserved intact when SCION_THINKING_LEVEL is unset.
        for alias, want_id in ANTIGRAVITY_MODEL_ALIASES.items():
            with self.subTest(path="fallback", alias=alias), tempfile.TemporaryDirectory() as tmp:
                argv = self._run_wrapper_with_thinking(
                    tmp,
                    ["-prompt-interactive", "hi"],
                    scion_model=alias,
                    thinking_level=None,
                )
                self.assertEqual(
                    argv,
                    ["--dangerously-skip-permissions", "--model", want_id, "-prompt-interactive", "hi"],
                )

    def test_unsuffixed_and_non_effort_hyphenated_models_unchanged(self) -> None:
        for model_id in ("gemini-4-neon", "gemini-3.1-pro", "my-custom-model-v2", "-low"):
            with self.subTest(model_id=model_id), tempfile.TemporaryDirectory() as tmp:
                argv = self._run_wrapper_with_thinking(
                    tmp,
                    ["--model", model_id, "-prompt-interactive", "hi"],
                    thinking_level="10",
                )
                self.assertEqual(
                    argv,
                    [
                        "--dangerously-skip-permissions",
                        "--effort",
                        "low",
                        "--model",
                        model_id,
                        "-prompt-interactive",
                        "hi",
                    ],
                )

    def test_double_dash_and_prompt_interactive_args_untouched(self) -> None:
        with self.subTest(case="double_dash"), tempfile.TemporaryDirectory() as tmp:
            argv = self._run_wrapper_with_thinking(
                tmp,
                ["--", "--model", "foo-medium", "--model=bar-high"],
                scion_model="large",
                thinking_level="10",
            )
            self.assertEqual(
                argv,
                [
                    "--dangerously-skip-permissions",
                    "--effort",
                    "low",
                    "--model",
                    "gemini-4-neon",
                    "--",
                    "--model",
                    "foo-medium",
                    "--model=bar-high",
                ],
            )

        for prompt_args in (
            ["-prompt-interactive", "--model foo-medium"],
            ["-prompt-interactive", "--model=foo-medium"],
            ["--prompt-interactive", "-model=foo-high"],
            ["--model", "gemini-4-neon-medium", "-prompt-interactive", "--model foo-high"],
        ):
            with self.subTest(case="prompt_interactive", prompt_args=prompt_args), tempfile.TemporaryDirectory() as tmp:
                argv = self._run_wrapper_with_thinking(
                    tmp,
                    prompt_args,
                    scion_model="large",
                    thinking_level="10",
                )
                if prompt_args[0] == "--model":
                    self.assertEqual(
                        argv,
                        [
                            "--dangerously-skip-permissions",
                            "--effort",
                            "low",
                            "--model",
                            "gemini-4-neon",
                            "-prompt-interactive",
                            "--model foo-high",
                        ],
                    )
                else:
                    self.assertEqual(
                        argv,
                        [
                            "--dangerously-skip-permissions",
                            "--effort",
                            "low",
                            "--model",
                            "gemini-4-neon",
                            *prompt_args,
                        ],
                    )

    def test_wrapper_rewrites_caller_model_even_when_fallback_model_empty(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            provision._generate_wrapper_script(
                tmp, has_token=False, is_enterprise=False, is_adc=True,
                model="", thinking_tier="low",
            )
            wrapper_path = os.path.join(tmp, ".scion", "harness", "agy-wrapper.sh")
            check = subprocess.run(["bash", "-n", wrapper_path], capture_output=True, text=True)
            self.assertEqual(check.returncode, 0, f"bash -n failed: {check.stderr}")

            stub_bin = os.path.join(tmp, "stub-bin")
            os.makedirs(stub_bin, exist_ok=True)
            argv_out = os.path.join(tmp, "agy-argv.json")
            stub_agy = os.path.join(stub_bin, "agy")
            with open(stub_agy, "w", encoding="utf-8") as f:
                f.write(
                    "#!/usr/bin/env python3\n"
                    "import json, sys\n"
                    f"with open({argv_out!r}, 'w', encoding='utf-8') as out:\n"
                    "    json.dump(sys.argv[1:], out)\n"
                )
            os.chmod(stub_agy, 0o755)
            res = subprocess.run(
                [wrapper_path, "--model", "gemini-4-neon-medium", "-prompt-interactive", "hi"],
                env={"PATH": stub_bin + os.pathsep + os.environ.get("PATH", ""), "HOME": tmp},
                capture_output=True,
                text=True,
            )
            self.assertEqual(res.returncode, 0, f"wrapper failed: {res.stderr}")
            with open(argv_out, "r", encoding="utf-8") as f:
                argv = json.load(f)
        self.assertEqual(
            argv,
            ["--dangerously-skip-permissions", "--effort", "low", "--model", "gemini-4-neon", "-prompt-interactive", "hi"],
        )


class ProvisionXhighModelSupportTest(unittest.TestCase):
    """Covers ptone/scion#10713: `agy --effort xhigh` is only sent for model
    families that accept it (gemini-4-neon, gemini-4-hydrogen); unsupported
    and unknown models fall back to `high`, while other effort levels are
    unchanged."""

    def _run_wrapper_with_thinking(
        self,
        tmp: str,
        wrapper_args: list[str],
        *,
        scion_model: str | None = None,
        thinking_level: str | None = None,
        harness_config: dict[str, Any] | None = None,
    ) -> list[str]:
        if harness_config is None:
            harness_config = _load_shipped_config()
            harness_config["thinking"] = ANTIGRAVITY_THINKING
        provision_env: dict[str, str | None] = {
            "SCION_MODEL": scion_model,
            "SCION_THINKING_LEVEL": thinking_level,
            "GOOGLE_CLOUD_PROJECT": "test-proj",
            "GOOGLE_CLOUD_LOCATION": "global",
            "GOOGLE_CLOUD_REGION": None,
        }
        with env_vars(**provision_env), unittest.mock.patch.object(
            provision,
            "_probe_agy_version",
            return_value=provision._AgyVersionProbe((1, 5, 22), "ok", ""),
        ):
            _invoke(
                tmp,
                env_vars=["GOOGLE_CLOUD_PROJECT", "GOOGLE_CLOUD_LOCATION"],
                explicit_type="vertex-ai",
                harness_config=harness_config,
            )

        wrapper_path = os.path.join(tmp, ".scion", "harness", "agy-wrapper.sh")
        check = subprocess.run(["bash", "-n", wrapper_path], capture_output=True, text=True)
        self.assertEqual(check.returncode, 0, f"bash -n failed: {check.stderr}")

        stub_bin = os.path.join(tmp, "stub-bin")
        os.makedirs(stub_bin, exist_ok=True)
        argv_out = os.path.join(tmp, "agy-argv.json")
        stub_agy = os.path.join(stub_bin, "agy")
        with open(stub_agy, "w", encoding="utf-8") as f:
            f.write(
                "#!/usr/bin/env python3\n"
                "import json, sys\n"
                f"with open({argv_out!r}, 'w', encoding='utf-8') as out:\n"
                "    json.dump(sys.argv[1:], out)\n"
            )
        os.chmod(stub_agy, 0o755)

        run_env = {
            "PATH": stub_bin + os.pathsep + os.environ.get("PATH", ""),
            "HOME": tmp,
            "GOOGLE_CLOUD_PROJECT": "test-proj",
            "GOOGLE_CLOUD_LOCATION": "global",
        }
        res = subprocess.run(
            [wrapper_path, *wrapper_args],
            env=run_env,
            capture_output=True,
            text=True,
        )
        self.assertEqual(res.returncode, 0, f"wrapper failed: {res.stderr}")
        with open(argv_out, "r", encoding="utf-8") as f:
            return json.load(f)

    def test_supports_xhigh_table(self) -> None:
        cases = (
            ("gemini-4-neon", True),
            ("gemini-4-hydrogen", True),
            ("gemini-4-neon-medium", True),
            ("gemini-4-neon-xhigh", True),
            ("gemini-4-hydrogen-low", True),
            ("gemini-4-neon-preview", True),
            ("gemini-4-hydrogen-001", True),
            ("Gemini-4-Neon", True),
            ("GEMINI-4-HYDROGEN", True),
            ("  gemini-4-neon  ", True),
            ("gemini-4-carbon", False),
            ("gemini-3.1-pro", False),
            ("gemini-3.8-flash", False),
            ("Gemini 3.8 Flash (Medium)", False),
            ("claude-sonnet-4", False),
            ("unknown-model", False),
            ("gemini-4-neon2", False),
            ("gemini-4-hydrogen2", False),
            ("my-gemini-4-neon", False),
            ("", False),
            ("   ", False),
        )
        for model, want in cases:
            with self.subTest(model=model):
                self.assertEqual(provision._supports_xhigh(model), want)

    def test_resolve_effort_for_model_table(self) -> None:
        cases = (
            ("xhigh", "gemini-4-neon", "xhigh"),
            ("xhigh", "gemini-4-hydrogen", "xhigh"),
            ("xhigh", "gemini-4-neon-preview", "xhigh"),
            ("xhigh", "gemini-3.1-pro", "high"),
            ("xhigh", "gemini-4-carbon", "high"),
            ("xhigh", "unknown-model", "high"),
            ("xhigh", "", "high"),
            ("high", "gemini-4-neon", "high"),
            ("high", "gemini-3.1-pro", "high"),
            ("medium", "gemini-3.1-pro", "medium"),
            ("low", "unknown-model", "low"),
            ("high max", "unknown-model", "high max"),
            (None, "gemini-3.1-pro", None),
        )
        for tier, model, want in cases:
            with self.subTest(tier=tier, model=model):
                self.assertEqual(provision._resolve_effort_for_model(tier, model), want)

    def test_provision_and_wrapper_effort_by_model_and_level(self) -> None:
        cases = (
            # Supported models via aliases and concrete IDs -> xhigh at 76/100/150
            ("alias_small_100", "small", "100", "xhigh", "gemini-4-hydrogen"),
            ("alias_medium_100", "medium", "100", "xhigh", "gemini-4-hydrogen"),
            ("alias_large_100", "large", "100", "xhigh", "gemini-4-neon"),
            ("alias_xl_76", "extra-large", "76", "xhigh", "gemini-4-neon"),
            ("alias_xl_150", "extra-large", "150", "xhigh", "gemini-4-neon"),
            ("concrete_neon_100", "gemini-4-neon", "100", "xhigh", "gemini-4-neon"),
            ("concrete_hydrogen_100", "gemini-4-hydrogen", "100", "xhigh", "gemini-4-hydrogen"),
            ("concrete_neon_preview_100", "gemini-4-neon-preview", "100", "xhigh", "gemini-4-neon-preview"),
            ("concrete_neon_mixed_case_100", "Gemini-4-Neon", "100", "xhigh", "Gemini-4-Neon"),
            ("concrete_neon_suffixed_100", "gemini-4-neon-medium", "100", "xhigh", "gemini-4-neon"),
            # Unsupported and unknown models -> fall back to high at 76/100
            ("unsupported_31pro_100", "gemini-3.1-pro", "100", "high", "gemini-3.1-pro"),
            ("unsupported_carbon_76", "gemini-4-carbon", "76", "high", "gemini-4-carbon"),
            ("unknown_model_100", "unknown-future-model", "100", "high", "unknown-future-model"),
            ("unknown_prefix_lookalike_100", "gemini-4-neon2", "100", "high", "gemini-4-neon2"),
            # Other effort tiers unchanged for supported, unsupported, and unknown models
            ("supported_75_high", "large", "75", "high", "gemini-4-neon"),
            ("unsupported_75_high", "gemini-3.1-pro", "75", "high", "gemini-3.1-pro"),
            ("unsupported_50_medium", "gemini-3.1-pro", "50", "medium", "gemini-3.1-pro"),
            ("unknown_25_low", "unknown-future-model", "25", "low", "unknown-future-model"),
        )
        for label, scion_model, level, want_effort, want_model in cases:
            with self.subTest(case=label), tempfile.TemporaryDirectory() as tmp:
                argv = self._run_wrapper_with_thinking(
                    tmp,
                    ["-prompt-interactive", "hi"],
                    scion_model=scion_model,
                    thinking_level=level,
                )
                self.assertEqual(
                    argv,
                    [
                        "--dangerously-skip-permissions",
                        "--effort",
                        want_effort,
                        "--model",
                        want_model,
                        "-prompt-interactive",
                        "hi",
                    ],
                )

    def test_runtime_caller_model_flag_controls_xhigh_fallback(self) -> None:
        cases = (
            # Supported default provisioned, caller overrides with unsupported model (all 4 forms)
            ("override_unsupported_long", "large", ["--model", "gemini-3.1-pro", "-prompt-interactive", "hi"], "high", ["--model", "gemini-3.1-pro", "-prompt-interactive", "hi"]),
            ("override_unsupported_long_eq", "large", ["--model=gemini-3.1-pro", "-prompt-interactive", "hi"], "high", ["--model=gemini-3.1-pro", "-prompt-interactive", "hi"]),
            ("override_unsupported_short", "large", ["-model", "gemini-4-carbon", "-prompt-interactive", "hi"], "high", ["-model", "gemini-4-carbon", "-prompt-interactive", "hi"]),
            ("override_unsupported_short_eq", "large", ["-model=unknown-model", "-prompt-interactive", "hi"], "high", ["-model=unknown-model", "-prompt-interactive", "hi"]),
            # Unsupported model provisioned, caller overrides with supported model
            ("override_supported_from_unsupported", "gemini-3.1-pro", ["--model", "gemini-4-neon", "-prompt-interactive", "hi"], "xhigh", ["--model", "gemini-4-neon", "-prompt-interactive", "hi"]),
            ("override_supported_suffixed", "gemini-3.1-pro", ["--model=gemini-4-hydrogen-medium", "-prompt-interactive", "hi"], "xhigh", ["--model=gemini-4-hydrogen", "-prompt-interactive", "hi"]),
            ("override_supported_mixed_case", "gemini-3.1-pro", ["--model", "Gemini-4-Neon", "-prompt-interactive", "hi"], "xhigh", ["--model", "Gemini-4-Neon", "-prompt-interactive", "hi"]),
            ("override_lookalike_unsupported", "large", ["--model", "gemini-4-neon2", "-prompt-interactive", "hi"], "high", ["--model", "gemini-4-neon2", "-prompt-interactive", "hi"]),
        )
        for label, scion_model, wrapper_args, want_effort, want_tail in cases:
            with self.subTest(case=label), tempfile.TemporaryDirectory() as tmp:
                argv = self._run_wrapper_with_thinking(
                    tmp,
                    wrapper_args,
                    scion_model=scion_model,
                    thinking_level="100",
                )
                self.assertEqual(
                    argv,
                    ["--dangerously-skip-permissions", "--effort", want_effort, *want_tail],
                )

    def test_empty_fallback_model_with_xhigh_falls_back_to_high(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            provision._generate_wrapper_script(
                tmp, has_token=False, is_enterprise=False, is_adc=True,
                model="", thinking_tier="xhigh",
            )
            wrapper_path = os.path.join(tmp, ".scion", "harness", "agy-wrapper.sh")
            check = subprocess.run(["bash", "-n", wrapper_path], capture_output=True, text=True)
            self.assertEqual(check.returncode, 0, f"bash -n failed: {check.stderr}")

            stub_bin = os.path.join(tmp, "stub-bin")
            os.makedirs(stub_bin, exist_ok=True)
            argv_out = os.path.join(tmp, "agy-argv.json")
            stub_agy = os.path.join(stub_bin, "agy")
            with open(stub_agy, "w", encoding="utf-8") as f:
                f.write(
                    "#!/usr/bin/env python3\n"
                    "import json, sys\n"
                    f"with open({argv_out!r}, 'w', encoding='utf-8') as out:\n"
                    "    json.dump(sys.argv[1:], out)\n"
                )
            os.chmod(stub_agy, 0o755)
            res = subprocess.run(
                [wrapper_path, "-prompt-interactive", "hi"],
                env={"PATH": stub_bin + os.pathsep + os.environ.get("PATH", ""), "HOME": tmp},
                capture_output=True,
                text=True,
            )
            self.assertEqual(res.returncode, 0, f"wrapper failed: {res.stderr}")
            with open(argv_out, "r", encoding="utf-8") as f:
                argv = json.load(f)
        self.assertEqual(
            argv,
            ["--dangerously-skip-permissions", "--effort", "high", "-prompt-interactive", "hi"],
        )

    def test_provision_logs_xhigh_fallback_for_unsupported_model(self) -> None:
        infos: list[str] = []
        real_info = scion_harness.ProvisionContext.info

        def capture(ctx: Any, message: str) -> None:
            infos.append(message)
            real_info(ctx, message)

        harness_config = _load_shipped_config()
        harness_config["thinking"] = ANTIGRAVITY_THINKING
        with tempfile.TemporaryDirectory() as tmp, \
                env_vars(SCION_MODEL="gemini-3.1-pro", SCION_THINKING_LEVEL="100"), \
                unittest.mock.patch.object(scion_harness.ProvisionContext, "info", capture):
            _invoke(tmp, env_vars=[], explicit_type="none", harness_config=harness_config)
        self.assertTrue(
            any("does not support effort=xhigh" in m and "high" in m for m in infos),
            f"expected xhigh fallback info log, got: {infos}",
        )
        self.assertTrue(
            any("model=gemini-3.1-pro tier=high" in m for m in infos),
            f"expected effective tier=high info log, got: {infos}",
        )


class AgyVersionProbeTest(unittest.TestCase):
    """Covers ptone/scion#3569 / GoogleCloudPlatform/scion#6130: agy version
    probe timeout, failure classification, stderr logging, and vertex-ai gate
    messages."""

    VERTEX_ENV = {
        "GOOGLE_CLOUD_PROJECT": "proj-1",
        "GOOGLE_CLOUD_LOCATION": "global",
        "GOOGLE_CLOUD_REGION": "",
        "SCION_USAGE_SOURCES_SUPPORTED": "",
    }

    def _invoke_vertex_ai(self, home: str) -> dict[str, Any]:
        with unittest.mock.patch.dict(os.environ, self.VERTEX_ENV):
            return _invoke(
                home,
                env_vars=["GOOGLE_CLOUD_PROJECT", "GOOGLE_CLOUD_LOCATION"],
                explicit_type="vertex-ai",
            )

    def test_probe_timeout_fits_within_provisioner_budget(self) -> None:
        self.assertGreater(provision.AGY_VERSION_PROBE_TIMEOUT, 5)
        self.assertLess(provision.AGY_VERSION_PROBE_TIMEOUT, 30)

    def test_probe_success_parses_semver_and_uses_configured_timeout(self) -> None:
        for stdout, expected in (
            ("1.5.16\n", (1, 5, 16)),
            ("agy 1.1.10\n", (1, 1, 10)),
            ("v2.0.3-beta.1\n", (2, 0, 3)),
        ):
            with self.subTest(stdout=stdout):
                proc = subprocess.CompletedProcess(["agy", "--version"], 0, stdout, "")
                with unittest.mock.patch.object(provision.subprocess, "run", return_value=proc) as run_mock:
                    result = provision._probe_agy_version()
                self.assertEqual(result.version, expected)
                self.assertEqual(result.status, "ok")
                self.assertEqual(run_mock.call_args.kwargs["timeout"], provision.AGY_VERSION_PROBE_TIMEOUT)
                self.assertEqual(run_mock.call_args.kwargs["stdin"], subprocess.DEVNULL)

    def test_probe_timeout_classified_and_logged_to_stderr(self) -> None:
        exc = subprocess.TimeoutExpired(["agy", "--version"], provision.AGY_VERSION_PROBE_TIMEOUT)
        stderr = unittest.mock.MagicMock()
        captured: list[str] = []
        stderr.write.side_effect = captured.append
        with unittest.mock.patch.object(provision.subprocess, "run", side_effect=exc), \
                unittest.mock.patch.object(provision.sys, "stderr", stderr):
            result = provision._probe_agy_version()
        self.assertIsNone(result.version)
        self.assertEqual(result.status, "timeout")
        self.assertIn(f"timed out after {provision.AGY_VERSION_PROBE_TIMEOUT:g}s", result.detail)
        logged = "".join(captured)
        self.assertIn("TimeoutExpired", logged)
        self.assertIn(f"timed out after {provision.AGY_VERSION_PROBE_TIMEOUT:g}s", logged)

    def test_probe_file_not_found_classified_as_not_installed_and_logged(self) -> None:
        exc = FileNotFoundError(2, "No such file or directory", "agy")
        stderr = unittest.mock.MagicMock()
        captured: list[str] = []
        stderr.write.side_effect = captured.append
        with unittest.mock.patch.object(provision.subprocess, "run", side_effect=exc), \
                unittest.mock.patch.object(provision.sys, "stderr", stderr):
            result = provision._probe_agy_version()
        self.assertIsNone(result.version)
        self.assertEqual(result.status, "not_installed")
        self.assertIn("not found", result.detail.lower())
        logged = "".join(captured)
        self.assertIn("FileNotFoundError", logged)

    def test_probe_nonzero_exit_classified_as_not_installed_and_logged(self) -> None:
        proc = subprocess.CompletedProcess(["agy", "--version"], 127, "", "agy: command not found\n")
        stderr = unittest.mock.MagicMock()
        captured: list[str] = []
        stderr.write.side_effect = captured.append
        with unittest.mock.patch.object(provision.subprocess, "run", return_value=proc), \
                unittest.mock.patch.object(provision.sys, "stderr", stderr):
            result = provision._probe_agy_version()
        self.assertIsNone(result.version)
        self.assertEqual(result.status, "not_installed")
        self.assertIn("127", result.detail)
        logged = "".join(captured)
        self.assertIn("127", logged)

    def test_probe_unparseable_output_classified_and_logged(self) -> None:
        for stdout in ("not-a-version\n", ""):
            with self.subTest(stdout=stdout):
                proc = subprocess.CompletedProcess(["agy", "--version"], 0, stdout, "")
                stderr = unittest.mock.MagicMock()
                captured: list[str] = []
                stderr.write.side_effect = captured.append
                with unittest.mock.patch.object(provision.subprocess, "run", return_value=proc), \
                        unittest.mock.patch.object(provision.sys, "stderr", stderr):
                    result = provision._probe_agy_version()
                self.assertIsNone(result.version)
                self.assertEqual(result.status, "unparseable")
                logged = "".join(captured)
                self.assertTrue(logged.strip(), "expected unparseable probe failure to log to stderr")

    def test_probe_non_utf8_output_classified_as_unparseable(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            stub_agy = os.path.join(tmp, "agy")
            with open(stub_agy, "w", encoding="utf-8") as f:
                f.write("#!/usr/bin/env python3\nimport sys\nsys.stdout.buffer.write(b'\\xff\\xfe\\x80\\n')\n")
            os.chmod(stub_agy, 0o755)
            stderr = unittest.mock.MagicMock()
            captured: list[str] = []
            stderr.write.side_effect = captured.append
            with unittest.mock.patch.dict(os.environ, {"PATH": tmp + os.pathsep + os.environ.get("PATH", "")}), \
                    unittest.mock.patch.object(provision.sys, "stderr", stderr):
                result = provision._probe_agy_version()
        self.assertIsNone(result.version)
        self.assertEqual(result.status, "unparseable")
        self.assertIn("unparseable", result.detail.lower())
        self.assertTrue("".join(captured).strip())

    def test_vertex_ai_gate_fails_closed_on_timeout_with_clear_message(self) -> None:
        exc = subprocess.TimeoutExpired(["agy", "--version"], provision.AGY_VERSION_PROBE_TIMEOUT)
        with tempfile.TemporaryDirectory() as tmp, \
                unittest.mock.patch.object(provision.subprocess, "run", side_effect=exc):
            with self.assertRaises(scion_harness.ProvisionError) as cm:
                self._invoke_vertex_ai(tmp)
        msg = str(cm.exception)
        self.assertIn(f"timed out after {provision.AGY_VERSION_PROBE_TIMEOUT:g}s", msg)
        self.assertNotIn("found unknown", msg)

    def test_vertex_ai_gate_fail_open_policy_toggle_allows_timeout(self) -> None:
        exc = subprocess.TimeoutExpired(["agy", "--version"], provision.AGY_VERSION_PROBE_TIMEOUT)
        with tempfile.TemporaryDirectory() as tmp, \
                unittest.mock.patch.object(provision, "AGY_VERSION_FAIL_CLOSED_ON_TIMEOUT", False), \
                unittest.mock.patch.object(provision.subprocess, "run", side_effect=exc):
            env = self._invoke_vertex_ai(tmp)
        self.assertEqual(env.get("AGY_ADC_AUTH"), "true")

    def test_vertex_ai_gate_fail_open_toggle_still_rejects_non_timeout_failures(self) -> None:
        cases = (
            ("not_installed", {"side_effect": FileNotFoundError(2, "No such file or directory", "agy")}),
            ("unparseable", {"return_value": subprocess.CompletedProcess(["agy", "--version"], 0, "dev-build\n", "")}),
        )
        for label, run_kwargs in cases:
            with self.subTest(case=label), tempfile.TemporaryDirectory() as tmp, \
                    unittest.mock.patch.object(provision, "AGY_VERSION_FAIL_CLOSED_ON_TIMEOUT", False), \
                    unittest.mock.patch.object(provision.subprocess, "run", **run_kwargs):
                with self.assertRaises(scion_harness.ProvisionError):
                    self._invoke_vertex_ai(tmp)

    def test_vertex_ai_gate_reports_not_installed(self) -> None:
        exc = FileNotFoundError(2, "No such file or directory", "agy")
        with tempfile.TemporaryDirectory() as tmp, \
                unittest.mock.patch.object(provision.subprocess, "run", side_effect=exc):
            with self.assertRaises(scion_harness.ProvisionError) as cm:
                self._invoke_vertex_ai(tmp)
        msg = str(cm.exception)
        self.assertIn("not found", msg.lower())
        self.assertNotIn("found unknown", msg)

    def test_vertex_ai_gate_reports_nonzero_exit(self) -> None:
        proc = subprocess.CompletedProcess(["agy", "--version"], 2, "", "exec error\n")
        with tempfile.TemporaryDirectory() as tmp, \
                unittest.mock.patch.object(provision.subprocess, "run", return_value=proc):
            with self.assertRaises(scion_harness.ProvisionError) as cm:
                self._invoke_vertex_ai(tmp)
        msg = str(cm.exception)
        self.assertIn("exit code 2", msg)
        self.assertNotIn("found unknown", msg)

    def test_vertex_ai_gate_reports_unparseable_version(self) -> None:
        proc = subprocess.CompletedProcess(["agy", "--version"], 0, "dev-build\n", "")
        with tempfile.TemporaryDirectory() as tmp, \
                unittest.mock.patch.object(provision.subprocess, "run", return_value=proc):
            with self.assertRaises(scion_harness.ProvisionError) as cm:
                self._invoke_vertex_ai(tmp)
        msg = str(cm.exception)
        self.assertIn("unparseable", msg.lower())
        self.assertIn("dev-build", msg)
        self.assertNotIn("found unknown", msg)

    def test_vertex_ai_gate_rejects_old_version_and_accepts_supported_version(self) -> None:
        old_proc = subprocess.CompletedProcess(["agy", "--version"], 0, "1.1.9\n", "")
        with tempfile.TemporaryDirectory() as tmp, \
                unittest.mock.patch.object(provision.subprocess, "run", return_value=old_proc):
            with self.assertRaises(scion_harness.ProvisionError) as cm:
                self._invoke_vertex_ai(tmp)
        self.assertIn("found 1.1.9", str(cm.exception))

        ok_proc = subprocess.CompletedProcess(["agy", "--version"], 0, "1.5.16\n", "")
        with tempfile.TemporaryDirectory() as tmp, \
                unittest.mock.patch.object(provision.subprocess, "run", return_value=ok_proc):
            env = self._invoke_vertex_ai(tmp)
        self.assertEqual(env.get("AGY_ADC_AUTH"), "true")


class HooksFallbackAndExecutionTest(unittest.TestCase):
    """Verify generated .agents/hooks.json degrades cleanly outside containers
    and preserves user-defined hook groups (GoogleCloudPlatform/scion#1842).
    """

    @staticmethod
    def _extract_event_commands(hooks_data: dict[str, Any]) -> dict[str, str]:
        scion_hooks = hooks_data["scion-hooks"]
        commands: dict[str, str] = {}
        for event, entries in scion_hooks.items():
            self_entry = entries[0]
            if "command" in self_entry:
                commands[event] = self_entry["command"]
            else:
                commands[event] = self_entry["hooks"][0]["command"]
        return commands

    @staticmethod
    def _parse_dialect_responses() -> dict[str, dict[str, Any]]:
        """Parse the `responses:` block of harnesses/antigravity/dialect.yaml
        using stdlib only (no PyYAML dependency in harness unit tests).
        """
        dialect_path = os.path.join(os.path.dirname(os.path.abspath(__file__)), "dialect.yaml")
        with open(dialect_path, encoding="utf-8") as f:
            lines = f.read().splitlines()

        in_responses = False
        responses: dict[str, dict[str, Any]] = {}
        current_event: str | None = None
        for line in lines:
            stripped = line.strip()
            if not stripped or stripped.startswith("#"):
                continue
            if not line.startswith(" "):
                in_responses = stripped == "responses:"
                current_event = None
                continue
            if not in_responses:
                continue
            if line.startswith("  ") and not line.startswith("    "):
                key, _, rest = stripped.partition(":")
                rest = rest.strip()
                if rest == "{}":
                    responses[key] = {}
                    current_event = None
                else:
                    responses[key] = {}
                    current_event = key
            elif line.startswith("    ") and current_event is not None:
                k, _, v = stripped.partition(":")
                responses[current_event][k.strip()] = v.strip()
        return responses

    @staticmethod
    def _make_clean_bin_dir(root: str, include: tuple[str, ...]) -> str:
        bin_dir = os.path.join(root, "clean-bin")
        os.makedirs(bin_dir, exist_ok=True)
        for tool in include:
            resolved = shutil.which(tool)
            if resolved is None:
                raise RuntimeError(f"required test tool {tool!r} not found on PATH")
            dst = os.path.join(bin_dir, tool)
            if not os.path.lexists(dst):
                os.symlink(resolved, dst)
        return bin_dir

    def test_fallback_responses_match_shipped_dialect_yaml(self) -> None:
        expected = self._parse_dialect_responses()
        self.assertEqual(
            expected,
            {
                "SessionStart": {},
                "PreInvocation": {},
                "PostInvocation": {},
                "PreToolUse": {"decision": "allow"},
                "PostToolUse": {},
                "Stop": {},
            },
        )
        self.assertEqual(provision._HOOK_FALLBACK_RESPONSES, expected)

    def test_generated_hooks_without_sciontool_emit_schema_valid_json_and_drain_stdin(self) -> None:
        expected = self._parse_dialect_responses()
        with tempfile.TemporaryDirectory() as tmp:
            ws = os.path.join(tmp, "workspace")
            os.makedirs(ws)
            with env_vars(SCION_WORKSPACE_PATH=ws):
                provision._generate_hooks_json(tmp)

            with open(os.path.join(ws, ".agents", "hooks.json"), encoding="utf-8") as f:
                hooks_data = json.load(f)

            commands = self._extract_event_commands(hooks_data)
            self.assertEqual(set(commands.keys()), set(expected.keys()))

            # Construct a PATH that has cat and a stub jq, plus a staged
            # dialect.yaml, while strictly excluding sciontool — simulating
            # host agy CLI without depending on host jq being installed.
            host_bin = self._make_clean_bin_dir(tmp, ("cat",))
            stub_jq = os.path.join(host_bin, "jq")
            with open(stub_jq, "w", encoding="utf-8") as f:
                f.write("#!/bin/sh\necho 'jq should not run without sciontool' >&2\nexit 99\n")
            os.chmod(stub_jq, 0o755)
            dialect_dir = os.path.join(tmp, ".scion", "harness")
            os.makedirs(dialect_dir, exist_ok=True)
            with open(os.path.join(dialect_dir, "dialect.yaml"), "w", encoding="utf-8") as f:
                f.write("dialect: antigravity\n")
            # Large stdin payload (>128 KiB) proves stdin is fully drained
            # without triggering SIGPIPE/EPIPE on the writer side.
            large_payload = json.dumps(
                {
                    "conversationId": "conv-host-1",
                    "toolCall": {"name": "Bash", "args": {"cmd": "x" * 131072}},
                }
            )

            for event, cmd in commands.items():
                with self.subTest(event=event):
                    res = subprocess.run(
                        ["/bin/sh", "-c", cmd],
                        input=large_payload,
                        env={"PATH": host_bin, "HOME": tmp},
                        capture_output=True,
                        text=True,
                        timeout=10,
                    )
                    self.assertEqual(res.returncode, 0, f"{event} exited {res.returncode}: {res.stderr}")
                    self.assertEqual(res.stderr, "", f"{event} produced unexpected stderr: {res.stderr}")
                    parsed = json.loads(res.stdout)
                    self.assertEqual(parsed, expected[event])
                    if event != "PreToolUse":
                        self.assertNotIn("decision", parsed)

    def test_generated_hooks_without_jq_degrade_gracefully(self) -> None:
        expected = self._parse_dialect_responses()
        with tempfile.TemporaryDirectory() as tmp:
            ws = os.path.join(tmp, "workspace")
            os.makedirs(ws)
            with env_vars(SCION_WORKSPACE_PATH=ws):
                provision._generate_hooks_json(tmp)

            with open(os.path.join(ws, ".agents", "hooks.json"), encoding="utf-8") as f:
                hooks_data = json.load(f)
            commands = self._extract_event_commands(hooks_data)

            # PATH with cat and a fake sciontool + dialect.yaml, but NO jq.
            no_jq_bin = self._make_clean_bin_dir(tmp, ("cat",))
            fake_sciontool = os.path.join(no_jq_bin, "sciontool")
            with open(fake_sciontool, "w", encoding="utf-8") as f:
                f.write("#!/bin/sh\necho 'should not run' >&2\nexit 99\n")
            os.chmod(fake_sciontool, 0o755)
            dialect_dir = os.path.join(tmp, ".scion", "harness")
            os.makedirs(dialect_dir, exist_ok=True)
            with open(os.path.join(dialect_dir, "dialect.yaml"), "w", encoding="utf-8") as f:
                f.write("dialect: antigravity\n")

            for event, cmd in commands.items():
                with self.subTest(event=event):
                    res = subprocess.run(
                        ["/bin/sh", "-c", cmd],
                        input='{"conversationId":"conv-no-jq"}\n',
                        env={"PATH": no_jq_bin, "HOME": tmp},
                        capture_output=True,
                        text=True,
                        timeout=10,
                    )
                    self.assertEqual(res.returncode, 0, res.stderr)
                    self.assertEqual(res.stderr, "")
                    self.assertEqual(json.loads(res.stdout), expected[event])

    def test_generated_hooks_without_dialect_yaml_degrade_gracefully_even_with_sciontool_and_jq(self) -> None:
        expected = self._parse_dialect_responses()
        with tempfile.TemporaryDirectory() as tmp:
            ws = os.path.join(tmp, "workspace")
            os.makedirs(ws)
            with env_vars(SCION_WORKSPACE_PATH=ws):
                provision._generate_hooks_json(tmp)

            with open(os.path.join(ws, ".agents", "hooks.json"), encoding="utf-8") as f:
                hooks_data = json.load(f)
            commands = self._extract_event_commands(hooks_data)

            # Simulate a developer host that has BOTH sciontool and jq on PATH
            # but no $HOME/.scion/harness/dialect.yaml (nor container HOME).
            host_bin = self._make_clean_bin_dir(tmp, ("cat",))
            for tool in ("sciontool", "jq"):
                stub = os.path.join(host_bin, tool)
                with open(stub, "w", encoding="utf-8") as f:
                    f.write(f"#!/bin/sh\necho '{tool} should not run without dialect.yaml' >&2\nexit 99\n")
                os.chmod(stub, 0o755)

            for label, env in (
                ("missing_dialect_yaml", {"PATH": host_bin, "HOME": tmp}),
                ("unset_home", {"PATH": host_bin}),
            ):
                for event, cmd in commands.items():
                    with self.subTest(case=label, event=event):
                        res = subprocess.run(
                            ["/bin/sh", "-c", cmd],
                            input='{"conversationId":"conv-host-with-sciontool"}\n',
                            env=env,
                            capture_output=True,
                            text=True,
                            timeout=10,
                        )
                        self.assertEqual(res.returncode, 0, res.stderr)
                        self.assertEqual(res.stderr, "")
                        self.assertEqual(json.loads(res.stdout), expected[event])

    def test_generated_hooks_with_sciontool_pipe_injected_event_payload(self) -> None:
        if shutil.which("jq") is None:
            self.skipTest("jq not found on PATH")
        with tempfile.TemporaryDirectory() as tmp:
            ws = os.path.join(tmp, "workspace")
            os.makedirs(ws)
            with env_vars(SCION_WORKSPACE_PATH=ws):
                provision._generate_hooks_json(tmp)

            with open(os.path.join(ws, ".agents", "hooks.json"), encoding="utf-8") as f:
                hooks_data = json.load(f)
            commands = self._extract_event_commands(hooks_data)

            dialect_dir = os.path.join(tmp, ".scion", "harness")
            os.makedirs(dialect_dir, exist_ok=True)
            with open(os.path.join(dialect_dir, "dialect.yaml"), "w", encoding="utf-8") as f:
                f.write("dialect: antigravity\n")

            container_bin = self._make_clean_bin_dir(tmp, ("cat", "jq"))
            capture_args = os.path.join(tmp, "sciontool-args.txt")
            capture_stdin = os.path.join(tmp, "sciontool-stdin.json")
            fake_sciontool = os.path.join(container_bin, "sciontool")
            with open(fake_sciontool, "w", encoding="utf-8") as f:
                f.write(
                    "#!/bin/sh\n"
                    f"printf '%s\\n' \"$*\" > {shlex.quote(capture_args)}\n"
                    f"cat > {shlex.quote(capture_stdin)}\n"
                    "printf '%s\\n' '{\"from\":\"sciontool\"}'\n"
                )
            os.chmod(fake_sciontool, 0o755)

            sample_input = {"conversationId": "conv-container-1", "toolCall": {"name": "Bash"}}
            for event, cmd in commands.items():
                with self.subTest(event=event):
                    res = subprocess.run(
                        ["/bin/sh", "-c", cmd],
                        input=json.dumps(sample_input),
                        env={"PATH": container_bin, "HOME": tmp},
                        capture_output=True,
                        text=True,
                        timeout=10,
                    )
                    self.assertEqual(res.returncode, 0, res.stderr)
                    self.assertEqual(res.stderr, "")
                    self.assertEqual(json.loads(res.stdout), {"from": "sciontool"})
                    with open(capture_args, encoding="utf-8") as f:
                        self.assertEqual(f.read().strip(), "hook --dialect=antigravity")
                    with open(capture_stdin, encoding="utf-8") as f:
                        piped = json.load(f)
                    self.assertEqual(piped["hook_event_name"], event)
                    self.assertEqual(piped["conversationId"], "conv-container-1")
                    self.assertEqual(piped["toolCall"], {"name": "Bash"})

    def test_existing_user_hooks_json_preserved_when_merging_scion_hooks(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            ws = os.path.join(tmp, "workspace")
            agents_dir = os.path.join(ws, ".agents")
            os.makedirs(agents_dir)
            user_hooks = {
                "PreToolUse": [
                    {
                        "matcher": ".*",
                        "hooks": [{"type": "command", "command": "echo '{\"decision\":\"allow\"}'"}],
                    }
                ]
            }
            hooks_path = os.path.join(agents_dir, "hooks.json")
            with open(hooks_path, "w", encoding="utf-8") as f:
                json.dump({"user-hooks": user_hooks}, f)

            with env_vars(SCION_WORKSPACE_PATH=ws):
                provision._generate_hooks_json(tmp)

            with open(hooks_path, encoding="utf-8") as f:
                merged = json.load(f)

            self.assertEqual(merged["user-hooks"], user_hooks)
            self.assertIn("scion-hooks", merged)

    def test_malformed_existing_hooks_json_replaced_cleanly(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            ws = os.path.join(tmp, "workspace")
            agents_dir = os.path.join(ws, ".agents")
            os.makedirs(agents_dir)
            hooks_path = os.path.join(agents_dir, "hooks.json")
            with open(hooks_path, "w", encoding="utf-8") as f:
                f.write("{not valid json")

            with env_vars(SCION_WORKSPACE_PATH=ws):
                provision._generate_hooks_json(tmp)

            with open(hooks_path, encoding="utf-8") as f:
                data = json.load(f)

            self.assertEqual(list(data.keys()), ["scion-hooks"])


class HooksGitExcludeTest(unittest.TestCase):
    """Verify _generate_hooks_json excludes /.agents/hooks.json via git's local
    info/exclude without touching tracked .gitignore (GoogleCloudPlatform/scion#1842).
    """

    @staticmethod
    def _git(cwd: str, *args: str) -> str:
        env = dict(os.environ)
        env["GIT_CONFIG_GLOBAL"] = os.devnull
        env["GIT_CONFIG_SYSTEM"] = os.devnull
        res = subprocess.run(
            ["git", *args],
            cwd=cwd,
            env=env,
            capture_output=True,
            text=True,
            check=True,
        )
        return res.stdout

    def test_standard_git_repo_excludes_hooks_json_and_stays_clean(self) -> None:
        if shutil.which("git") is None:
            self.skipTest("git not found on PATH")
        with tempfile.TemporaryDirectory() as tmp:
            ws = os.path.join(tmp, "repo")
            os.makedirs(ws)
            self._git(ws, "init")

            with env_vars(SCION_WORKSPACE_PATH=ws):
                provision._generate_hooks_json(tmp)

            exclude_path = os.path.join(ws, ".git", "info", "exclude")
            with open(exclude_path, encoding="utf-8") as f:
                lines = [line.strip() for line in f.read().splitlines()]
            self.assertIn("/.agents/hooks.json", lines)
            self.assertFalse(os.path.exists(os.path.join(ws, ".gitignore")))
            self.assertEqual(self._git(ws, "status", "--porcelain"), "")

            # Other user files under .agents/ must remain visible to git while
            # hooks.json stays hidden.
            with open(os.path.join(ws, ".agents", "custom.txt"), "w", encoding="utf-8") as f:
                f.write("keep visible\n")
            status = self._git(ws, "status", "--porcelain", "-uall")
            self.assertIn(".agents/custom.txt", status)
            self.assertNotIn(".agents/hooks.json", status)

    def test_git_worktree_excludes_hooks_json_in_common_git_dir(self) -> None:
        if shutil.which("git") is None:
            self.skipTest("git not found on PATH")
        with tempfile.TemporaryDirectory() as tmp:
            main_repo = os.path.join(tmp, "main-repo")
            wt_dir = os.path.join(tmp, "agent-wt")
            os.makedirs(main_repo)
            self._git(main_repo, "init")
            self._git(main_repo, "config", "user.email", "test@example.com")
            self._git(main_repo, "config", "user.name", "Test User")
            with open(os.path.join(main_repo, "README.md"), "w", encoding="utf-8") as f:
                f.write("hello\n")
            self._git(main_repo, "add", "README.md")
            self._git(main_repo, "commit", "-m", "initial")
            self._git(main_repo, "worktree", "add", "-b", "agent-branch", wt_dir)

            # Confirm .git in the worktree is a regular file with gitdir:.
            self.assertTrue(os.path.isfile(os.path.join(wt_dir, ".git")))

            with env_vars(SCION_WORKSPACE_PATH=wt_dir):
                provision._generate_hooks_json(tmp)

            common_exclude = os.path.join(main_repo, ".git", "info", "exclude")
            with open(common_exclude, encoding="utf-8") as f:
                lines = [line.strip() for line in f.read().splitlines()]
            self.assertIn("/.agents/hooks.json", lines)
            self.assertEqual(self._git(wt_dir, "status", "--porcelain"), "")

    def test_git_exclude_is_idempotent_and_handles_missing_trailing_newline(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            ws = os.path.join(tmp, "repo")
            info_dir = os.path.join(ws, ".git", "info")
            os.makedirs(info_dir)
            exclude_path = os.path.join(info_dir, "exclude")
            with open(exclude_path, "w", encoding="utf-8") as f:
                f.write("*.tmp")

            with env_vars(SCION_WORKSPACE_PATH=ws):
                provision._generate_hooks_json(tmp)
                provision._generate_hooks_json(tmp)

            with open(exclude_path, encoding="utf-8") as f:
                content = f.read()
            self.assertEqual(content, "*.tmp\n/.agents/hooks.json\n")

    def test_git_exclude_does_not_duplicate_unanchored_entry(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            ws = os.path.join(tmp, "repo")
            info_dir = os.path.join(ws, ".git", "info")
            os.makedirs(info_dir)
            exclude_path = os.path.join(info_dir, "exclude")
            with open(exclude_path, "w", encoding="utf-8") as f:
                f.write(".agents/hooks.json\n")

            with env_vars(SCION_WORKSPACE_PATH=ws):
                provision._generate_hooks_json(tmp)

            with open(exclude_path, encoding="utf-8") as f:
                self.assertEqual(f.read(), ".agents/hooks.json\n")

    def test_non_git_workspace_graceful_noop(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            ws = os.path.join(tmp, "plain-workspace")
            os.makedirs(ws)
            with env_vars(SCION_WORKSPACE_PATH=ws):
                provision._generate_hooks_json(tmp)
            self.assertTrue(os.path.isfile(os.path.join(ws, ".agents", "hooks.json")))
            self.assertFalse(os.path.exists(os.path.join(ws, ".git")))

    def test_readonly_git_exclude_does_not_fail_provisioning(self) -> None:
        if os.geteuid() == 0:
            self.skipTest("root ignores chmod 0o555 read-only directories")
        with tempfile.TemporaryDirectory() as tmp:
            ws = os.path.join(tmp, "repo")
            info_dir = os.path.join(ws, ".git", "info")
            os.makedirs(info_dir)
            os.chmod(info_dir, 0o555)
            try:
                with env_vars(SCION_WORKSPACE_PATH=ws):
                    provision._generate_hooks_json(tmp)
                self.assertTrue(os.path.isfile(os.path.join(ws, ".agents", "hooks.json")))
                self.assertFalse(os.path.exists(os.path.join(info_dir, "exclude")))
            finally:
                os.chmod(info_dir, 0o755)

    def test_symlinked_git_paths_and_bogus_gitdir_are_refused(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            # 1. Symlinked .git directory
            outside1 = os.path.join(tmp, "outside1")
            os.makedirs(outside1)
            ws1 = os.path.join(tmp, "ws1")
            os.makedirs(ws1)
            os.symlink(outside1, os.path.join(ws1, ".git"))
            with env_vars(SCION_WORKSPACE_PATH=ws1):
                provision._generate_hooks_json(tmp)
            self.assertEqual(os.listdir(outside1), [])

            # 2. Symlinked .git/info directory
            outside2 = os.path.join(tmp, "outside2")
            os.makedirs(outside2)
            ws2 = os.path.join(tmp, "ws2")
            os.makedirs(os.path.join(ws2, ".git"))
            os.symlink(outside2, os.path.join(ws2, ".git", "info"))
            with env_vars(SCION_WORKSPACE_PATH=ws2):
                provision._generate_hooks_json(tmp)
            self.assertEqual(os.listdir(outside2), [])

            # 3. Symlinked .git/info/exclude file
            sentinel = os.path.join(tmp, "sentinel.txt")
            with open(sentinel, "w", encoding="utf-8") as f:
                f.write("untouched\n")
            ws3 = os.path.join(tmp, "ws3")
            os.makedirs(os.path.join(ws3, ".git", "info"))
            os.symlink(sentinel, os.path.join(ws3, ".git", "info", "exclude"))
            with env_vars(SCION_WORKSPACE_PATH=ws3):
                provision._generate_hooks_json(tmp)
            with open(sentinel, encoding="utf-8") as f:
                self.assertEqual(f.read(), "untouched\n")

            # 4. Crafted .git file pointing gitdir: at a non-git directory
            outside4 = os.path.join(tmp, "outside4")
            os.makedirs(outside4)
            ws4 = os.path.join(tmp, "ws4")
            os.makedirs(ws4)
            with open(os.path.join(ws4, ".git"), "w", encoding="utf-8") as f:
                f.write(f"gitdir: {outside4}\n")
            with env_vars(SCION_WORKSPACE_PATH=ws4):
                provision._generate_hooks_json(tmp)
            self.assertEqual(os.listdir(outside4), [])

    def test_failed_hooks_write_does_not_modify_git_exclude(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            ws = os.path.join(tmp, "repo")
            info_dir = os.path.join(ws, ".git", "info")
            os.makedirs(info_dir)
            sentinel_dir = os.path.join(tmp, "sentinel-agents")
            os.makedirs(sentinel_dir)
            os.symlink(sentinel_dir, os.path.join(ws, ".agents"))

            with env_vars(SCION_WORKSPACE_PATH=ws):
                provision._generate_hooks_json(tmp)

            self.assertEqual(os.listdir(sentinel_dir), [])
            self.assertFalse(os.path.exists(os.path.join(info_dir, "exclude")))

    def test_oversized_git_exclude_is_left_untouched_without_failing_provisioning(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            ws = os.path.join(tmp, "repo")
            info_dir = os.path.join(ws, ".git", "info")
            os.makedirs(info_dir)
            exclude_path = os.path.join(info_dir, "exclude")
            oversized = b"x" * (provision._GIT_EXCLUDE_MAX_BYTES + 16) + b"\n"
            with open(exclude_path, "wb") as f:
                f.write(oversized)

            with env_vars(SCION_WORKSPACE_PATH=ws):
                provision._generate_hooks_json(tmp)

            self.assertTrue(os.path.isfile(os.path.join(ws, ".agents", "hooks.json")))
            with open(exclude_path, "rb") as f:
                self.assertEqual(f.read(), oversized)

    def test_embedded_nul_bytes_in_git_metadata_warn_without_crashing(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            # 1. NUL byte in .git file's gitdir: line
            ws1 = os.path.join(tmp, "ws-nul-gitdir")
            os.makedirs(ws1)
            with open(os.path.join(ws1, ".git"), "wb") as f:
                f.write(b"gitdir: /tmp/bad\x00path\n")
            with env_vars(SCION_WORKSPACE_PATH=ws1):
                provision._generate_hooks_json(tmp)
            self.assertTrue(os.path.isfile(os.path.join(ws1, ".agents", "hooks.json")))

            # 2. NUL byte in worktree commondir file
            ws2 = os.path.join(tmp, "ws-nul-commondir")
            os.makedirs(ws2)
            fake_gitdir = os.path.join(tmp, "wt-gitdir")
            os.makedirs(fake_gitdir)
            with open(os.path.join(fake_gitdir, "commondir"), "wb") as f:
                f.write(b"../..\x00bad\n")
            with open(os.path.join(ws2, ".git"), "w", encoding="utf-8") as f:
                f.write(f"gitdir: {fake_gitdir}\n")
            with env_vars(SCION_WORKSPACE_PATH=ws2):
                provision._generate_hooks_json(tmp)
            self.assertTrue(os.path.isfile(os.path.join(ws2, ".agents", "hooks.json")))

    def test_leading_space_in_git_exclude_does_not_suppress_append(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            ws = os.path.join(tmp, "repo")
            info_dir = os.path.join(ws, ".git", "info")
            os.makedirs(info_dir)
            exclude_path = os.path.join(info_dir, "exclude")
            # In gitignore syntax a leading space is literal, not whitespace.
            with open(exclude_path, "w", encoding="utf-8") as f:
                f.write(" /.agents/hooks.json\n")

            with env_vars(SCION_WORKSPACE_PATH=ws):
                provision._generate_hooks_json(tmp)

            with open(exclude_path, encoding="utf-8") as f:
                self.assertEqual(f.read(), " /.agents/hooks.json\n/.agents/hooks.json\n")


if __name__ == "__main__":
    unittest.main()


class WrapperSecretsDirTest(unittest.TestCase):
    """agy-wrapper.sh reads AGY_TOKEN from SCION_HARNESS_SECRETS_DIR when set."""

    def _wrapper(self, home: str, secrets_dir: str | None) -> str:
        provision._generate_wrapper_script(home, True, False, secrets_dir=secrets_dir)
        with open(os.path.join(home, ".scion", "harness", "agy-wrapper.sh"), encoding="utf-8") as f:
            return f.read()

    def test_default_reads_bundle_secrets(self) -> None:
        with tempfile.TemporaryDirectory() as home:
            script = self._wrapper(home, None)
        self.assertIn(os.path.join(home, ".scion", "harness", "secrets", "AGY_TOKEN"), script)

    def test_secrets_dir_used_when_set(self) -> None:
        with tempfile.TemporaryDirectory() as home:
            script = self._wrapper(home, "/run/scion/mem/harness-secrets")
        self.assertIn("/run/scion/mem/harness-secrets/AGY_TOKEN", script)
        self.assertNotIn(os.path.join(home, ".scion", "harness", "secrets", "AGY_TOKEN"), script)

    def test_secrets_dir_is_shell_quoted(self) -> None:
        secrets_dir = "/run/scion/mem/harness secrets/it's"
        with tempfile.TemporaryDirectory() as home:
            script = self._wrapper(home, secrets_dir)
            wrapper = os.path.join(home, ".scion", "harness", "agy-wrapper.sh")
            check = subprocess.run(["bash", "-n", wrapper], capture_output=True, text=True)
        quoted = shlex.quote(secrets_dir + "/AGY_TOKEN")
        self.assertIn(f"if [ -f {quoted} ]; then", script)
        self.assertIn(f"< {quoted} 2>/dev/null", script)
        self.assertEqual(check.returncode, 0, check.stderr)

    def test_secrets_dir_outside_mem_dir_rejected(self) -> None:
        with tempfile.TemporaryDirectory() as tmp, \
                unittest.mock.patch.dict(os.environ, {
                    "SCION_HARNESS_SECRETS_DIR": "/etc",
                    "SCION_HARNESS_OUTPUTS_DIR": "",
                }):
            with self.assertRaises(scion_harness.ProvisionError):
                _invoke(tmp, env_vars=[], explicit_type="none")

    def test_provision_passes_env_value(self) -> None:
        seen: dict[str, Any] = {}

        def fake_wrapper(*args: Any, **kwargs: Any) -> None:
            seen["secrets_dir"] = kwargs.get("secrets_dir")

        for value, want in (("", None), ("/run/scion/mem/harness-secrets", "/run/scion/mem/harness-secrets")):
            with self.subTest(value=value):
                seen.clear()
                with tempfile.TemporaryDirectory() as tmp, \
                        unittest.mock.patch.object(provision, "_generate_wrapper_script", fake_wrapper), \
                        unittest.mock.patch.dict(os.environ, {
                            "SCION_HARNESS_SECRETS_DIR": value,
                            "SCION_HARNESS_OUTPUTS_DIR": "",
                        }):
                    _invoke(tmp, env_vars=[], explicit_type="none")
                self.assertEqual(seen["secrets_dir"], want)


class WrapperPathAndMissingBinaryTest(unittest.TestCase):
    """Verify configured wrapper path exists after provisioning and missing agy fails clearly."""

    def test_configured_command_path_exists_after_provisioning(self) -> None:
        config_path = os.path.join(os.path.dirname(os.path.abspath(__file__)), "config.yaml")
        with open(config_path, encoding="utf-8") as f:
            config_text = f.read()
        self.assertIn('base: ["/home/scion/.scion/harness/agy-wrapper.sh"]', config_text)

        with tempfile.TemporaryDirectory() as tmp, \
                unittest.mock.patch.dict(os.environ, {
                    "GEMINI_API_KEY": "test-key",
                    "SCION_HARNESS_SECRETS_DIR": "",
                    "SCION_HARNESS_OUTPUTS_DIR": "",
                }):
            _invoke(tmp, env_vars=["GEMINI_API_KEY"], explicit_type="api-key")
            wrapper = os.path.join(tmp, ".scion", "harness", "agy-wrapper.sh")
            self.assertTrue(os.path.isfile(wrapper), f"expected wrapper at {wrapper}")
            self.assertTrue(os.access(wrapper, os.X_OK), f"expected wrapper to be executable: {wrapper}")
            check = subprocess.run(["bash", "-n", wrapper], capture_output=True, text=True)
            self.assertEqual(check.returncode, 0, check.stderr)

    def test_missing_agy_binary_fails_with_clear_error(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            provision._generate_wrapper_script(tmp, has_token=False, is_enterprise=False, is_adc=True)
            wrapper = os.path.join(tmp, ".scion", "harness", "agy-wrapper.sh")
            with open(wrapper, encoding="utf-8") as f:
                script = f.read()
            # Point the fallback path at a nonexistent location so this test
            # exercises the missing-binary branch even on images where
            # /usr/local/bin/agy is installed.
            missing_fallback = os.path.join(tmp, "no-such-dir", "agy")
            patched = script.replace("/usr/local/bin/agy", missing_fallback)
            patched_path = os.path.join(tmp, "agy-wrapper-missing.sh")
            with open(patched_path, "w", encoding="utf-8") as f:
                f.write(patched)
            os.chmod(patched_path, 0o755)

            empty_bin = os.path.join(tmp, "empty-bin")
            os.makedirs(empty_bin, exist_ok=True)
            res = subprocess.run(
                ["/bin/bash", patched_path],
                env={"HOME": tmp, "PATH": empty_bin},
                capture_output=True,
                text=True,
            )
            self.assertEqual(res.returncode, 1, f"expected exit 1 (not 127), got {res.returncode}: {res.stderr}")
            self.assertIn("missing harness binary: agy", res.stderr)
            self.assertIn(missing_fallback, res.stderr)
