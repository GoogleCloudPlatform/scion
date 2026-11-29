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
"""Build-time smoke check for Hermes CLI flags configured in config.yaml.

Reads command.base and command.resume_flag from config.yaml, runs
`<prefix> --help` against the installed CLI, and verifies that every
configured option flag appears in the help output.

This catches CLI flag drift (for example passing a flag that is not in the
installed hermes-agent release) during image build rather than at container
start. Note that simply passing `--help` alongside unknown flags is NOT
sufficient for Python argparse CLIs, because argparse executes `--help` and
exits 0 before checking for unrecognized arguments.

Stdlib-only so it works in minimal Python 3 environments and unit tests
without third-party YAML packages.
"""

from __future__ import annotations

import json
import re
import shlex
import subprocess
import sys
from typing import Any, Callable


def _parse_command_block_stdlib(text: str) -> dict[str, Any]:
    """Minimal stdlib YAML parser for the top-level `command:` block."""
    in_command = False
    command: dict[str, Any] = {}
    current_list_key: str | None = None

    for raw_line in text.splitlines():
        stripped = raw_line.strip()
        if not stripped or stripped.startswith("#"):
            continue

        indent = len(raw_line) - len(raw_line.lstrip(" "))
        if indent == 0:
            current_list_key = None
            in_command = stripped == "command:"
            continue

        if not in_command:
            continue

        if current_list_key is not None and stripped.startswith("- "):
            item = stripped[2:].strip()
            if (len(item) >= 2 and item[0] == item[-1] and item[0] in ("'", '"')):
                item = item[1:-1]
            command[current_list_key].append(item)
            continue

        current_list_key = None
        if ":" not in stripped:
            continue
        key, _, val = stripped.partition(":")
        key = key.strip()
        val = val.strip()
        if val == "":
            command[key] = []
            current_list_key = key
        elif val.startswith("["):
            command[key] = json.loads(val)
        elif len(val) >= 2 and val[0] == val[-1] and val[0] in ("'", '"'):
            command[key] = val[1:-1]
        else:
            command[key] = val

    return command


def load_command_config(config_path: str) -> dict[str, Any]:
    """Load the `command` mapping from a harness config.yaml file."""
    with open(config_path, "r", encoding="utf-8") as f:
        text = f.read()

    try:
        import yaml  # type: ignore[import-untyped]
    except ImportError:
        return _parse_command_block_stdlib(text)

    data = yaml.safe_load(text) or {}
    cmd = data.get("command") or {}
    if not isinstance(cmd, dict):
        raise ValueError(f"{config_path}: command must be a mapping")
    return cmd


def extract_prefix_and_flags(command_cfg: dict[str, Any]) -> tuple[list[str], list[str]]:
    """Split command.base and command.resume_flag into (prefix, flags).

    `prefix` is the binary plus any leading non-flag subcommand tokens
    (e.g. `["hermes", "chat"]`). `flags` is the deduplicated list of option
    flags (e.g. `["--yolo", "-c"]`), with any `=value` suffix stripped.
    """
    base = command_cfg.get("base") or []
    if not isinstance(base, list) or not base or not all(isinstance(x, str) for x in base):
        raise ValueError("command.base must be a non-empty list of strings")

    prefix: list[str] = []
    flags: list[str] = []
    seen_flag = False

    for token in base:
        if token.startswith("-"):
            seen_flag = True
            flag = token.split("=", 1)[0]
            if flag not in flags:
                flags.append(flag)
        elif not seen_flag:
            prefix.append(token)

    resume_flag = command_cfg.get("resume_flag") or ""
    if isinstance(resume_flag, str) and resume_flag.strip():
        for token in shlex.split(resume_flag):
            if token.startswith("-"):
                flag = token.split("=", 1)[0]
                if flag not in flags:
                    flags.append(flag)

    if not prefix:
        raise ValueError(f"command.base has no executable prefix: {base!r}")
    return prefix, flags


def check_help_output(help_text: str, flags: list[str]) -> list[str]:
    """Return any flags from `flags` that are not advertised in `help_text`."""
    missing: list[str] = []
    for flag in flags:
        pattern = r"(?:^|[\s,/\[])" + re.escape(flag) + r"(?=$|[\s,=\[\]])"
        if not re.search(pattern, help_text, flags=re.MULTILINE):
            missing.append(flag)
    return missing


def verify_config(
    config_path: str,
    *,
    runner: Callable[..., subprocess.CompletedProcess[str]] = subprocess.run,
) -> None:
    """Verify every CLI flag in config_path's command section via `<prefix> --help`."""
    command_cfg = load_command_config(config_path)
    prefix, flags = extract_prefix_and_flags(command_cfg)

    help_cmd = [*prefix, "--help"]
    proc = runner(help_cmd, capture_output=True, text=True, check=False)
    output = (proc.stdout or "") + "\n" + (proc.stderr or "")
    if proc.returncode != 0:
        raise RuntimeError(
            f"{' '.join(help_cmd)} exited with status {proc.returncode}:\n{output.strip()}"
        )

    missing = check_help_output(output, flags)
    if missing:
        raise RuntimeError(
            f"{' '.join(help_cmd)} does not advertise configured flag(s): {', '.join(missing)}"
        )


def main(argv: list[str] | None = None) -> int:
    args = argv if argv is not None else sys.argv[1:]
    if len(args) != 1:
        print("usage: check_cli_flags.py <path/to/config.yaml>", file=sys.stderr)
        return 2
    try:
        verify_config(args[0])
    except Exception as exc:
        print(f"check_cli_flags: FAIL: {exc}", file=sys.stderr)
        return 1
    print(f"check_cli_flags: OK ({args[0]})")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
