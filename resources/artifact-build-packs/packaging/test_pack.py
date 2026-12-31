#!/usr/bin/env python3
"""Offline unit tests for resources/artifact-build-packs/packaging/pack.py."""

from __future__ import annotations

import copy
import json
import os
import pathlib
import shutil
import subprocess
import sys
import tempfile
import unittest

PACKAGING_DIR = pathlib.Path(__file__).resolve().parent
PACK_PY = PACKAGING_DIR / "pack.py"
SOURCE_ROOT = PACKAGING_DIR.parent


def copy_maintained_fixture(dest: pathlib.Path) -> pathlib.Path:
    """Copy the five maintained pack roots and release-index.json into dest."""
    shutil.copytree(SOURCE_ROOT / "html", dest / "html")
    shutil.copytree(SOURCE_ROOT / "interactive", dest / "interactive")
    shutil.copy2(SOURCE_ROOT / "release-index.json", dest / "release-index.json")
    return dest


def run_pack(
    args: list[str], *, env: dict[str, str] | None = None
) -> subprocess.CompletedProcess[str]:
    return subprocess.run(
        [sys.executable, str(PACK_PY), *args],
        capture_output=True,
        text=True,
        env=env,
    )


def git_env() -> dict[str, str]:
    # Strip any inherited GIT_* variables (such as GIT_DIR, GIT_WORK_TREE, or
    # GIT_INDEX_FILE set by Git hooks) so fixture git and pack.py subprocesses
    # stay strictly confined to their temporary directories.
    env = {k: v for k, v in os.environ.items() if not k.startswith("GIT_")}
    env.update(
        {
            "GIT_AUTHOR_NAME": "Pack Test",
            "GIT_AUTHOR_EMAIL": "pack-test@example.invalid",
            "GIT_COMMITTER_NAME": "Pack Test",
            "GIT_COMMITTER_EMAIL": "pack-test@example.invalid",
            "GIT_CONFIG_NOSYSTEM": "1",
            "GIT_CONFIG_GLOBAL": os.devnull,
            "PYTHONDONTWRITEBYTECODE": "1",
        }
    )
    return env


class PackOfflineTests(unittest.TestCase):
    def test_empty_path_strict_distribution_check_and_json(self) -> None:
        with tempfile.TemporaryDirectory(prefix="abp-empty-path-") as td:
            tmp = pathlib.Path(td)
            fixture = copy_maintained_fixture(tmp / "root")
            out_dir = tmp / "out"
            self.assertFalse(out_dir.exists())

            env = {"PATH": "", "PYTHONDONTWRITEBYTECODE": "1"}
            proc = run_pack(
                [
                    "--root",
                    str(fixture),
                    "--all",
                    "--out",
                    str(out_dir),
                    "--verify-index",
                    str(fixture / "release-index.json"),
                    "--strict-verify",
                    "--json",
                ],
                env=env,
            )
            self.assertEqual(proc.returncode, 0, msg=f"stderr:\n{proc.stderr}\nstdout:\n{proc.stdout}")
            self.assertIn("git not found on PATH", proc.stderr)
            self.assertIn("skipping Git tracked-archive check", proc.stderr)

            payload = json.loads(proc.stdout)
            self.assertTrue(payload["clean"])
            self.assertTrue(payload["strictVerify"])
            self.assertTrue(payload["verifyOk"])
            self.assertEqual(payload["verifyErrors"], [])
            self.assertEqual(len(payload["packs"]), 5)

            archives = sorted(p.name for p in out_dir.iterdir() if p.is_file())
            self.assertEqual(len(archives), 5)

    def test_empty_path_rejects_stray_archives_in_source_tree(self) -> None:
        for suffix in (".tgz", ".tar.gz"):
            with self.subTest(suffix=suffix):
                with tempfile.TemporaryDirectory(prefix="abp-stray-") as td:
                    tmp = pathlib.Path(td)
                    fixture = copy_maintained_fixture(tmp / "root")
                    stray = fixture / "html" / "editorial-brief" / "source" / f"stray{suffix}"
                    stray.write_bytes(b"not-a-real-archive")
                    out_dir = tmp / "out"

                    env = {"PATH": "", "PYTHONDONTWRITEBYTECODE": "1"}
                    proc = run_pack(
                        [
                            "--root",
                            str(fixture),
                            "--all",
                            "--out",
                            str(out_dir),
                            "--verify-index",
                            str(fixture / "release-index.json"),
                            "--strict-verify",
                        ],
                        env=env,
                    )
                    self.assertNotEqual(proc.returncode, 0)
                    self.assertIn(f"stray{suffix}", proc.stderr)
                    self.assertIn("skipping Git tracked-archive check", proc.stderr)
                    self.assertFalse(out_dir.exists())

    def test_git_clean_checkout_matches_standalone_hashes(self) -> None:
        if shutil.which("git") is None:
            self.skipTest("git not available on PATH")

        with tempfile.TemporaryDirectory(prefix="abp-git-clean-") as td:
            tmp = pathlib.Path(td)
            standalone_root = copy_maintained_fixture(tmp / "standalone")
            standalone_out = tmp / "standalone-out"
            standalone = run_pack(
                [
                    "--root",
                    str(standalone_root),
                    "--all",
                    "--out",
                    str(standalone_out),
                    "--verify-index",
                    str(standalone_root / "release-index.json"),
                    "--strict-verify",
                    "--json",
                ],
                env={"PATH": "", "PYTHONDONTWRITEBYTECODE": "1"},
            )
            self.assertEqual(standalone.returncode, 0, msg=standalone.stderr)
            standalone_hashes = {
                p["id"]: (p["archiveSha256"], p["canonicalDigest"])
                for p in json.loads(standalone.stdout)["packs"]
            }

            repo_root = copy_maintained_fixture(tmp / "repo")
            genv = git_env()
            subprocess.run(["git", "-C", str(repo_root), "init", "-q"], check=True, env=genv)
            subprocess.run(["git", "-C", str(repo_root), "add", "."], check=True, env=genv)
            subprocess.run(
                ["git", "-C", str(repo_root), "commit", "-q", "-m", "fixture"],
                check=True,
                env=genv,
            )

            repo_out = tmp / "repo-out"
            with_git = run_pack(
                [
                    "--root",
                    str(repo_root),
                    "--all",
                    "--out",
                    str(repo_out),
                    "--verify-index",
                    str(repo_root / "release-index.json"),
                    "--strict-verify",
                    "--json",
                ],
                env=genv,
            )
            self.assertEqual(with_git.returncode, 0, msg=with_git.stderr)
            self.assertNotIn("skipping Git tracked-archive check", with_git.stderr)
            git_hashes = {
                p["id"]: (p["archiveSha256"], p["canonicalDigest"])
                for p in json.loads(with_git.stdout)["packs"]
            }
            self.assertEqual(git_hashes, standalone_hashes)

    def test_git_tracked_archive_removed_from_disk_is_rejected(self) -> None:
        if shutil.which("git") is None:
            self.skipTest("git not available on PATH")

        with tempfile.TemporaryDirectory(prefix="abp-git-tracked-") as td:
            tmp = pathlib.Path(td)
            repo_root = copy_maintained_fixture(tmp / "repo")
            genv = git_env()
            subprocess.run(["git", "-C", str(repo_root), "init", "-q"], check=True, env=genv)
            subprocess.run(["git", "-C", str(repo_root), "add", "."], check=True, env=genv)
            subprocess.run(
                ["git", "-C", str(repo_root), "commit", "-q", "-m", "fixture"],
                check=True,
                env=genv,
            )

            # Stage an archive, then remove it from disk without staging removal
            # so only the Git tracked-file check can catch it.
            tracked = repo_root / "html" / "review-report" / "ghost.tgz"
            tracked.write_bytes(b"ghost-archive")
            subprocess.run(
                ["git", "-C", str(repo_root), "add", str(tracked.relative_to(repo_root))],
                check=True,
                env=genv,
            )
            tracked.unlink()
            self.assertFalse(tracked.exists())

            out_dir = tmp / "out"
            proc = run_pack(
                [
                    "--root",
                    str(repo_root),
                    "--all",
                    "--out",
                    str(out_dir),
                    "--verify-index",
                    str(repo_root / "release-index.json"),
                    "--strict-verify",
                ],
                env=genv,
            )
            self.assertEqual(proc.returncode, 2, msg=f"stderr:\n{proc.stderr}\nstdout:\n{proc.stdout}")
            self.assertIn("git-tracked:", proc.stderr)
            self.assertIn("ghost.tgz", proc.stderr)
            self.assertFalse(out_dir.exists())

    def test_git_available_outside_any_checkout(self) -> None:
        if shutil.which("git") is None:
            self.skipTest("git not available on PATH")

        with tempfile.TemporaryDirectory(prefix="abp-outside-git-") as td:
            tmp = pathlib.Path(td)
            fixture = copy_maintained_fixture(tmp / "root")
            out_dir = tmp / "out"
            env = git_env()
            env["GIT_CEILING_DIRECTORIES"] = str(tmp)

            proc = run_pack(
                [
                    "--root",
                    str(fixture),
                    "--all",
                    "--out",
                    str(out_dir),
                    "--verify-index",
                    str(fixture / "release-index.json"),
                    "--strict-verify",
                    "--json",
                ],
                env=env,
            )
            self.assertEqual(proc.returncode, 0, msg=f"stderr:\n{proc.stderr}\nstdout:\n{proc.stdout}")
            self.assertNotIn("skipping Git tracked-archive check", proc.stderr)
            payload = json.loads(proc.stdout)
            self.assertTrue(payload["verifyOk"])
            self.assertEqual(len(payload["packs"]), 5)

    def test_strict_verify_rejects_mutated_index_variants(self) -> None:
        base_index = json.loads((SOURCE_ROOT / "release-index.json").read_text(encoding="utf-8"))

        def mutate_missing_pack(d: dict) -> None:
            d["packs"] = d["packs"][:-1]

        def mutate_duplicate_id(d: dict) -> None:
            d["packs"].append(copy.deepcopy(d["packs"][0]))

        def mutate_version_drift(d: dict) -> None:
            d["packs"][0]["version"] = "1.0.1"

        def mutate_missing_file_count(d: dict) -> None:
            del d["packs"][0]["fileCount"]

        def mutate_null_file_count(d: dict) -> None:
            d["packs"][0]["fileCount"] = None

        def mutate_missing_archive_bytes(d: dict) -> None:
            del d["packs"][0]["archiveBytes"]

        def mutate_null_archive_bytes(d: dict) -> None:
            d["packs"][0]["archiveBytes"] = None

        def mutate_changed_canonical_digest(d: dict) -> None:
            d["packs"][0]["canonicalDigest"] = "0" * 64

        def mutate_changed_archive_sha256(d: dict) -> None:
            d["packs"][0]["archiveSha256"] = "f" * 64

        variants = [
            ("missing_pack", mutate_missing_pack),
            ("duplicate_id", mutate_duplicate_id),
            ("version_drift", mutate_version_drift),
            ("missing_file_count", mutate_missing_file_count),
            ("null_file_count", mutate_null_file_count),
            ("missing_archive_bytes", mutate_missing_archive_bytes),
            ("null_archive_bytes", mutate_null_archive_bytes),
            ("changed_canonical_digest", mutate_changed_canonical_digest),
            ("changed_archive_sha256", mutate_changed_archive_sha256),
        ]

        with tempfile.TemporaryDirectory(prefix="abp-strict-neg-") as td:
            tmp = pathlib.Path(td)
            fixture = copy_maintained_fixture(tmp / "root")

            for name, mutator in variants:
                with self.subTest(variant=name):
                    mutated = copy.deepcopy(base_index)
                    mutator(mutated)
                    idx_path = tmp / f"index-{name}.json"
                    idx_path.write_text(json.dumps(mutated, indent=2), encoding="utf-8")
                    out_dir = tmp / f"out-{name}"
                    try:
                        proc = run_pack(
                            [
                                "--root",
                                str(fixture),
                                "--all",
                                "--out",
                                str(out_dir),
                                "--verify-index",
                                str(idx_path),
                                "--strict-verify",
                                "--json",
                            ],
                            env={"PATH": "", "PYTHONDONTWRITEBYTECODE": "1"},
                        )
                        self.assertEqual(
                            proc.returncode,
                            1,
                            msg=f"variant {name} unexpectedly succeeded:\n{proc.stdout}\n{proc.stderr}",
                        )
                        payload = json.loads(proc.stdout)
                        self.assertFalse(payload["verifyOk"])
                        self.assertTrue(len(payload["verifyErrors"]) > 0)
                    finally:
                        if out_dir.exists():
                            shutil.rmtree(out_dir)


if __name__ == "__main__":
    unittest.main()
