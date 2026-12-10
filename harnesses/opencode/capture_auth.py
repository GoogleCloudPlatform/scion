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
"""Capture-auth for OpenCode 2.x — exports credentials via
`opencode auth export --standalone` and stores them as the OPENCODE_AUTH
file secret."""

from __future__ import annotations

import json
import os
import subprocess
import sys
import tempfile

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import scion_harness

_CA_EXIT_OK = 0
_CA_EXIT_ERROR = 1
_CA_EXIT_NO_CREDS = 2
_CA_EXIT_CONFLICT = 3

_OPENCODE_AUTH_TARGET = os.path.join(
    os.environ.get("HOME") or os.path.expanduser("~"),
    ".local", "share", "opencode", "auth.json",
)


def _export_opencode_auth() -> str | None:
    """Run `opencode auth export --standalone` and return the JSON array string.

    Returns None when no credentials are stored or export fails (diagnostics are
    printed to stderr; exported secret material is never printed).
    """
    env = os.environ.copy()
    env["OPENCODE_DISABLE_AUTOUPDATE"] = "1"
    try:
        result = subprocess.run(
            ["opencode", "auth", "export", "--standalone"],
            capture_output=True,
            text=True,
            timeout=30,
            env=env,
        )
    except FileNotFoundError:
        print("capture-auth: opencode not found in PATH", file=sys.stderr)
        return None
    except subprocess.TimeoutExpired:
        print("capture-auth: opencode auth export timed out", file=sys.stderr)
        return None

    if result.returncode != 0:
        err_lines = (result.stderr or "").strip().splitlines()
        detail = f": {err_lines[-1]}" if err_lines else ""
        print(
            f"capture-auth: opencode auth export failed (exit {result.returncode}){detail}",
            file=sys.stderr,
        )
        return None

    raw = (result.stdout or "").strip()
    if not raw:
        return None
    try:
        parsed = json.loads(raw)
    except json.JSONDecodeError:
        print("capture-auth: opencode auth export returned invalid JSON", file=sys.stderr)
        return None

    if not isinstance(parsed, list) or len(parsed) == 0:
        return None
    return raw


def _capture_exported_auth(
    quiet: bool = False,
    scope: str = "user",
    force: bool = False,
) -> int:
    """Export OpenCode 2.x credentials and store as the OPENCODE_AUTH file secret."""
    exported = _export_opencode_auth()
    if not exported:
        if not quiet:
            print(
                "capture-auth: no OpenCode credentials found — "
                "run 'opencode auth login --standalone' first, then re-run this script",
                file=sys.stderr,
            )
        return _CA_EXIT_NO_CREDS

    fd, tmp_path = tempfile.mkstemp(prefix="opencode_auth_", suffix=".json")
    try:
        f = None
        try:
            os.fchmod(fd, 0o600)
            f = os.fdopen(fd, "w", encoding="utf-8")
            f.write(exported)
        finally:
            if f is not None:
                f.close()
            else:
                try:
                    os.close(fd)
                except OSError:
                    pass

        cmd = [
            "scion", "secret", "set", "OPENCODE_AUTH",
            f"@{tmp_path}",
            "--type", "file",
            "--target", _OPENCODE_AUTH_TARGET,
            "--scope", scope,
        ]
        if scope == "user":
            cmd.append("--allow-progeny")
        if force:
            cmd.append("--force")

        try:
            result = subprocess.run(cmd, capture_output=True, text=True, timeout=30)
        except FileNotFoundError:
            print("capture-auth: scion not found in PATH", file=sys.stderr)
            return _CA_EXIT_ERROR
        except subprocess.TimeoutExpired:
            print("capture-auth: scion timed out setting OPENCODE_AUTH", file=sys.stderr)
            return _CA_EXIT_ERROR

        outcome = scion_harness.secret_set_outcome(result, scope)
        if outcome == "held":
            print(scion_harness.held_message("OPENCODE_AUTH"))
            return _CA_EXIT_CONFLICT
        if outcome == "conflict":
            print('CONFLICT: secret "OPENCODE_AUTH" already exists (use --force to overwrite)')
            return _CA_EXIT_CONFLICT
        if outcome not in ("pending", "stored"):
            print(
                f"capture-auth: failed to set OPENCODE_AUTH: {result.stderr.strip()}",
                file=sys.stderr,
            )
            return _CA_EXIT_ERROR

        if not quiet:
            print(scion_harness.captured_message("OPENCODE_AUTH", "opencode auth export", outcome))
        return _CA_EXIT_OK
    finally:
        try:
            os.unlink(tmp_path)
        except OSError:
            pass


def main(argv: list[str] | None = None) -> int:
    import argparse
    parser = argparse.ArgumentParser(add_help=False)
    parser.add_argument("--scope", choices=["project", "user"], default="user")
    parser.add_argument("--force", action="store_true")
    known, _ = parser.parse_known_args(argv)

    rc = scion_harness.capture_auth_main(argv)

    auth_rc = _capture_exported_auth(quiet=(rc == _CA_EXIT_OK), scope=known.scope, force=known.force)

    if auth_rc == _CA_EXIT_OK:
        return _CA_EXIT_OK
    if rc == _CA_EXIT_OK:
        return _CA_EXIT_OK
    return auth_rc if auth_rc != _CA_EXIT_NO_CREDS else rc


if __name__ == "__main__":
    sys.exit(main())
