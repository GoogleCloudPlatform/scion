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
"""Build-time smoke check for Hermes CLI flags and full argv parsing.

Reads command.base, command.resume_flag, command.task_flag, and
command.task_position from config.yaml and verifies two things against the
installed hermes-agent CLI:

1. `<prefix> --help` exits 0 and advertises every configured option flag
   (plus `--model`, which Scion passes via baseArgs when a model is selected).
2. The real hermes top-level argparse parser (`hermes_cli._parser`) parses
   the full `argv` combinations that Scion's ContainerScriptHarness builds
   (taskless fresh start, taskless resume, model override, and tasked
   start/resume when `task_flag` is configured) with the expected parsed
   fields (e.g. `continue_last is True` on bare `-c`, never swallowing a
   subsequent token as a session name).

Note that simply passing `--help` alongside unknown flags is NOT sufficient
for Python argparse CLIs, because argparse executes `--help` and exits 0
before checking for unrecognized arguments.

Stdlib-only so it works in minimal Python 3 environments and unit tests
without third-party YAML packages.
"""

from __future__ import annotations

import argparse
import contextlib
import io
import json
import re
import shlex
import subprocess
import sys
from typing import Any, Callable

SAMPLE_MODEL = "anthropic/claude-sonnet-4"
SAMPLE_TASK = "Verify CLI flags"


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
            if len(item) >= 2 and item[0] == item[-1] and item[0] in ("'", '"'):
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
    """Split command.base, resume_flag, and task_flag into (prefix, flags).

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

    for key in ("resume_flag", "task_flag"):
        raw = command_cfg.get(key) or ""
        if isinstance(raw, str) and raw.strip():
            for token in shlex.split(raw):
                if token.startswith("-"):
                    flag = token.split("=", 1)[0]
                    if flag not in flags:
                        flags.append(flag)

    if not prefix:
        raise ValueError(f"command.base has no executable prefix: {base!r}")
    return prefix, flags


def build_scion_argv(
    command_cfg: dict[str, Any],
    *,
    resume: bool = False,
    model: str | None = None,
    task: str | None = None,
) -> list[str]:
    """Build the full argv that Scion's ContainerScriptHarness.GetCommand emits."""
    base = command_cfg.get("base") or []
    if not isinstance(base, list) or not base or not all(isinstance(x, str) for x in base):
        raise ValueError("command.base must be a non-empty list of strings")

    resume_tokens: list[str] = []
    resume_flag = command_cfg.get("resume_flag") or ""
    if resume and isinstance(resume_flag, str) and resume_flag.strip():
        resume_tokens = shlex.split(resume_flag)

    base_args: list[str] = ["--model", model] if model else []

    if not task:
        return [*base, *resume_tokens, *base_args]

    task_flag = command_cfg.get("task_flag") or ""
    task_tokens = [task_flag.strip(), task] if isinstance(task_flag, str) and task_flag.strip() else [task]

    task_position = command_cfg.get("task_position") or "after_base_args"
    if task_position == "before_base_args":
        return [*base, *resume_tokens, *task_tokens, *base_args]
    return [*base, *resume_tokens, *base_args, *task_tokens]


def build_argv_scenarios(
    command_cfg: dict[str, Any],
    *,
    sample_model: str = SAMPLE_MODEL,
    sample_task: str = SAMPLE_TASK,
    include_tasked: bool | None = None,
) -> list[tuple[str, list[str], dict[str, Any]]]:
    """Return `(name, argv, meta)` scenarios Scion builds from `command_cfg`.

    Always includes taskless fresh start (with and without `--model`) and,
    when `resume_flag` is configured, taskless resume (with and without
    `--model`). When `task_flag` is configured (or `include_tasked=True`),
    also includes tasked fresh start and tasked resume scenarios.
    """
    has_resume = bool((command_cfg.get("resume_flag") or "").strip())
    has_task_flag = bool((command_cfg.get("task_flag") or "").strip())
    check_tasked = has_task_flag if include_tasked is None else include_tasked

    scenarios: list[tuple[str, list[str], dict[str, Any]]] = [
        (
            "fresh-start",
            build_scion_argv(command_cfg, resume=False, model=None, task=None),
            {"resume": False, "model": None, "task": None},
        ),
        (
            "fresh-start-with-model",
            build_scion_argv(command_cfg, resume=False, model=sample_model, task=None),
            {"resume": False, "model": sample_model, "task": None},
        ),
    ]

    if has_resume:
        scenarios.extend(
            [
                (
                    "resume",
                    build_scion_argv(command_cfg, resume=True, model=None, task=None),
                    {"resume": True, "model": None, "task": None},
                ),
                (
                    "resume-with-model",
                    build_scion_argv(command_cfg, resume=True, model=sample_model, task=None),
                    {"resume": True, "model": sample_model, "task": None},
                ),
            ]
        )

    if check_tasked:
        scenarios.append(
            (
                "fresh-start-with-task",
                build_scion_argv(command_cfg, resume=False, model=sample_model, task=sample_task),
                {"resume": False, "model": sample_model, "task": sample_task},
            )
        )
        if has_resume:
            scenarios.extend(
                [
                    (
                        "resume-with-task",
                        build_scion_argv(command_cfg, resume=True, model=None, task=sample_task),
                        {"resume": True, "model": None, "task": sample_task},
                    ),
                    (
                        "resume-with-model-and-task",
                        build_scion_argv(
                            command_cfg, resume=True, model=sample_model, task=sample_task
                        ),
                        {"resume": True, "model": sample_model, "task": sample_task},
                    ),
                ]
            )

    return scenarios


def load_hermes_parser() -> argparse.ArgumentParser:
    """Import and build the real hermes-agent top-level argparse parser."""
    try:
        from hermes_cli._parser import build_top_level_parser  # type: ignore[import-not-found]
    except ImportError as exc:
        raise RuntimeError(
            "could not import hermes_cli._parser.build_top_level_parser to validate full argv; "
            f"update check_cli_flags.py if hermes-agent moved its CLI parser: {exc}"
        ) from exc
    parser, _subparsers, _chat_parser = build_top_level_parser()
    return parser


def verify_argv_parsing(
    command_cfg: dict[str, Any],
    *,
    parser_factory: Callable[[], argparse.ArgumentParser] = load_hermes_parser,
    sample_model: str = SAMPLE_MODEL,
    sample_task: str = SAMPLE_TASK,
    include_tasked: bool | None = None,
) -> list[tuple[str, list[str]]]:
    """Parse every full Scion argv scenario against the hermes argparse parser."""
    scenarios = build_argv_scenarios(
        command_cfg,
        sample_model=sample_model,
        sample_task=sample_task,
        include_tasked=include_tasked,
    )
    resume_flag = (command_cfg.get("resume_flag") or "").strip()
    checked: list[tuple[str, list[str]]] = []

    for name, argv, meta in scenarios:
        parser = parser_factory()
        stderr_buf = io.StringIO()
        try:
            with contextlib.redirect_stderr(stderr_buf):
                ns = parser.parse_args(argv[1:])
        except SystemExit as exc:
            err_msg = stderr_buf.getvalue().strip()
            raise RuntimeError(
                f"scenario {name!r} argv {argv!r} failed to parse (exit {exc.code}): {err_msg}"
            ) from exc

        if meta["model"] is not None:
            got_model = getattr(ns, "model", None)
            if got_model != meta["model"]:
                raise RuntimeError(
                    f"scenario {name!r} argv {argv!r} parsed model={got_model!r}, want {meta['model']!r}"
                )

        if meta["resume"] and resume_flag in ("-c", "--continue"):
            got_continue = getattr(ns, "continue_last", None)
            if got_continue is not True:
                raise RuntimeError(
                    f"scenario {name!r} argv {argv!r} parsed continue_last={got_continue!r}, want True"
                )

        if meta["task"] is not None:
            got_continue = getattr(ns, "continue_last", None)
            if got_continue == meta["task"]:
                raise RuntimeError(
                    f"scenario {name!r} argv {argv!r} misparsed task as continue_last session name"
                )

        checked.append((name, argv))

    return checked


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
    parser_factory: Callable[[], argparse.ArgumentParser] = load_hermes_parser,
) -> None:
    """Verify CLI flags via `<prefix> --help` and parse full Scion argvs."""
    command_cfg = load_command_config(config_path)
    prefix, flags = extract_prefix_and_flags(command_cfg)
    help_flags = list(flags)
    if "--model" not in help_flags:
        help_flags.append("--model")

    help_cmd = [*prefix, "--help"]
    proc = runner(help_cmd, capture_output=True, text=True, check=False)
    output = (proc.stdout or "") + "\n" + (proc.stderr or "")
    if proc.returncode != 0:
        raise RuntimeError(
            f"{' '.join(help_cmd)} exited with status {proc.returncode}:\n{output.strip()}"
        )

    missing = check_help_output(output, help_flags)
    if missing:
        raise RuntimeError(
            f"{' '.join(help_cmd)} does not advertise configured flag(s): {', '.join(missing)}"
        )

    verify_argv_parsing(command_cfg, parser_factory=parser_factory)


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
