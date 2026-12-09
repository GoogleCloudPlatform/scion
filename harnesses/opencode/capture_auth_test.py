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
import unittest
import unittest.mock

CAPTURE_PATH = os.path.join(os.path.dirname(__file__), "capture_auth.py")
SPEC = importlib.util.spec_from_file_location("opencode_capture_auth", CAPTURE_PATH)
assert SPEC is not None
capture_auth = importlib.util.module_from_spec(SPEC)
assert SPEC.loader is not None
SPEC.loader.exec_module(capture_auth)


class OpencodeCaptureAuthTest(unittest.TestCase):
    SAMPLE_EXPORT = json.dumps([
        {"id": "cred_1", "integrationID": "anthropic", "value": {"type": "key", "key": "sk-capture-secret"}}
    ])

    def test_exports_standalone_stages_0600_and_cleans_up(self) -> None:
        calls: list[list[str]] = []
        staged_info: dict[str, object] = {}

        def fake_run(cmd, **kwargs):
            calls.append(cmd)
            if cmd[0] == "opencode":
                self.assertEqual(cmd, ["opencode", "auth", "export", "--standalone"])
                self.assertEqual(kwargs.get("env", {}).get("OPENCODE_DISABLE_AUTOUPDATE"), "1")
                return subprocess.CompletedProcess(cmd, 0, stdout=self.SAMPLE_EXPORT, stderr="")
            if cmd[0] == "scion":
                self.assertEqual(cmd[:4], ["scion", "secret", "set", "OPENCODE_AUTH"])
                tmp_path = cmd[4].lstrip("@")
                staged_info["path"] = tmp_path
                staged_info["mode"] = stat.S_IMODE(os.stat(tmp_path).st_mode)
                with open(tmp_path, "r", encoding="utf-8") as f:
                    staged_info["content"] = f.read()
                return subprocess.CompletedProcess(cmd, 0, stdout="Secret stored\n", stderr="")
            raise AssertionError(f"unexpected command: {cmd}")

        stdout, stderr = io.StringIO(), io.StringIO()
        with unittest.mock.patch.object(capture_auth.subprocess, "run", side_effect=fake_run), \
             contextlib.redirect_stdout(stdout), contextlib.redirect_stderr(stderr):
            rc = capture_auth._capture_exported_auth(quiet=False, scope="project", force=False)

        self.assertEqual(rc, 0)
        self.assertEqual(len(calls), 2)
        self.assertEqual(staged_info["mode"], 0o600)
        self.assertEqual(staged_info["content"], self.SAMPLE_EXPORT)
        self.assertFalse(os.path.exists(str(staged_info["path"])))
        self.assertNotIn("sk-capture-secret", stdout.getvalue())
        self.assertNotIn("sk-capture-secret", stderr.getvalue())
        self.assertIn("OPENCODE_AUTH", stdout.getvalue())

    def test_empty_export_returns_no_creds(self) -> None:
        for label, payload in (("empty_list", "[]"), ("blank", "   "), ("invalid_json", "not-json")):
            with self.subTest(label=label):
                stderr = io.StringIO()
                with unittest.mock.patch.object(
                    capture_auth.subprocess,
                    "run",
                    return_value=subprocess.CompletedProcess(["opencode"], 0, stdout=payload, stderr=""),
                ), contextlib.redirect_stderr(stderr):
                    rc = capture_auth._capture_exported_auth(quiet=False, scope="project")
                self.assertEqual(rc, capture_auth._CA_EXIT_NO_CREDS)
                self.assertIn("opencode auth login --standalone", stderr.getvalue())

    def test_cleans_up_temp_file_when_scion_fails(self) -> None:
        staged_paths: list[str] = []

        def fake_run(cmd, **kwargs):
            if cmd[0] == "opencode":
                return subprocess.CompletedProcess(cmd, 0, stdout=self.SAMPLE_EXPORT, stderr="")
            staged_paths.append(cmd[4].lstrip("@"))
            return subprocess.CompletedProcess(cmd, 1, stdout="", stderr="permission denied")

        stderr = io.StringIO()
        with unittest.mock.patch.object(capture_auth.subprocess, "run", side_effect=fake_run), \
             contextlib.redirect_stderr(stderr):
            rc = capture_auth._capture_exported_auth(quiet=False, scope="project")
        self.assertEqual(rc, capture_auth._CA_EXIT_ERROR)
        self.assertEqual(len(staged_paths), 1)
        self.assertFalse(os.path.exists(staged_paths[0]))
        self.assertNotIn("sk-capture-secret", stderr.getvalue())

    def test_conflict_without_force_and_passes_force_when_set(self) -> None:
        seen_cmds: list[list[str]] = []

        def fake_run(cmd, **kwargs):
            seen_cmds.append(cmd)
            if cmd[0] == "opencode":
                return subprocess.CompletedProcess(cmd, 0, stdout=self.SAMPLE_EXPORT, stderr="")
            if "--force" in cmd:
                return subprocess.CompletedProcess(cmd, 0, stdout="Secret stored\n", stderr="")
            return subprocess.CompletedProcess(cmd, 1, stdout="", stderr="already exists")

        with unittest.mock.patch.object(capture_auth.subprocess, "run", side_effect=fake_run), \
             contextlib.redirect_stdout(io.StringIO()), contextlib.redirect_stderr(io.StringIO()):
            rc_conflict = capture_auth._capture_exported_auth(quiet=False, scope="project", force=False)
            rc_forced = capture_auth._capture_exported_auth(quiet=False, scope="project", force=True)

        self.assertEqual(rc_conflict, capture_auth._CA_EXIT_CONFLICT)
        self.assertEqual(rc_forced, capture_auth._CA_EXIT_OK)
        self.assertIn("--force", seen_cmds[-1])

    def test_opencode_binary_missing(self) -> None:
        stderr = io.StringIO()
        with unittest.mock.patch.object(capture_auth.subprocess, "run", side_effect=FileNotFoundError), \
             contextlib.redirect_stderr(stderr):
            rc = capture_auth._capture_exported_auth(quiet=False, scope="project")
        self.assertEqual(rc, capture_auth._CA_EXIT_NO_CREDS)
        self.assertIn("opencode not found in PATH", stderr.getvalue())


if __name__ == "__main__":
    unittest.main()
