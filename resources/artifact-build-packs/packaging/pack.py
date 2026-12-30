#!/usr/bin/env python3
"""Deterministic USTAR .tgz packager and verifier for Scion artifact build packs.

Packages any maintained build-pack source directory (HTML or interactive app) into
a wrapperless, deterministic POSIX USTAR gzip archive (Python gzip compresslevel=9,
mtime=0) in an external --out directory, refuses overwrites, validates id/version
before deriving output paths, prints both archiveSha256 and canonicalDigest, checks
that no generated archives are present in source trees or tracked in Git, and
supports both canonical-only verification (--verify-index) and strict distribution
verification (--verify-index --strict-verify).

Uses Python 3 standard library only (zero third-party dependencies).
"""

from __future__ import annotations

import argparse
import errno
import gzip
import hashlib
import io
import json
import os
import pathlib
import re
import stat
import struct
import subprocess
import sys
import tarfile
from typing import Any

MANIFEST_NAME = "scion-build-pack.json"
MANIFEST_KEYS = ("schemaVersion", "id", "version", "title", "kind", "entry")
VALID_KINDS = ("html", "review", "app")
MAX_MANIFEST_BYTES = 64 * 1024
MAX_PATH_BYTES = 240
MAX_FILES = 256
MAX_FILE_BYTES = 4 * 1024 * 1024
MAX_COMPRESSED_BYTES = 8 * 1024 * 1024
MAX_EXPANDED_BYTES = 16 * 1024 * 1024
ARCHIVE_SUFFIXES = (".tgz", ".tar.gz")
WINDOWS_RESERVED = {
    "CON", "PRN", "AUX", "NUL",
    *(f"COM{i}" for i in range(1, 10)),
    *(f"LPT{i}" for i in range(1, 10)),
}
# Strict slug & SemVer 2.0.0 patterns (no path separators, traversal, or unsafe chars).
PACK_ID_RE = re.compile(r"^[a-z0-9][a-z0-9-]{0,62}$")
SEMVER_RE = re.compile(
    r"^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)"
    r"(?:-[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*)?"
    r"(?:\+[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*)?$"
)


def default_root() -> pathlib.Path:
    return pathlib.Path(__file__).resolve().parent.parent


def discover_packs(root: pathlib.Path) -> dict[str, pathlib.Path]:
    """Discover maintained pack directories under html/<id> and interactive/packs/<id>."""
    packs: dict[str, pathlib.Path] = {}
    search_bases = [root / "html", root / "interactive" / "packs"]
    for base in search_bases:
        if not base.is_dir():
            continue
        for child in sorted(base.iterdir()):
            if child.is_dir() and (child / MANIFEST_NAME).is_file():
                packs[child.name] = child
    return packs


def validate_portable_path(rel_path: str) -> None:
    raw = rel_path.encode("utf-8")
    if len(raw) == 0 or len(raw) > MAX_PATH_BYTES:
        raise ValueError(f"path length out of bounds (1..{MAX_PATH_BYTES}): {rel_path!r}")
    if rel_path.startswith("/") or rel_path.endswith("/"):
        raise ValueError(f"path must be relative without leading/trailing slash: {rel_path!r}")
    if "\\" in rel_path or ":" in rel_path:
        raise ValueError(f"path contains disallowed backslash or colon: {rel_path!r}")
    for b in raw:
        if b < 0x20 or b > 0x7E:
            raise ValueError(f"path must be printable ASCII: {rel_path!r}")
    for seg in rel_path.split("/"):
        if not seg or seg in (".", "..") or seg.startswith("."):
            raise ValueError(f"invalid or hidden path segment {seg!r} in {rel_path!r}")
        if seg.endswith(" ") or seg.endswith("."):
            raise ValueError(f"segment has trailing space or dot {seg!r} in {rel_path!r}")
        stem = seg.split(".", 1)[0].upper()
        if stem in WINDOWS_RESERVED:
            raise ValueError(f"Windows reserved device name {seg!r} in {rel_path!r}")


def validate_pack_id_and_version(pack_id: str, version: str) -> None:
    if not PACK_ID_RE.fullmatch(pack_id):
        raise ValueError(
            f"invalid pack id {pack_id!r}: must match {PACK_ID_RE.pattern} "
            "(lowercase ASCII slug, no traversal or path separators)"
        )
    if not SEMVER_RE.fullmatch(version) or len(version) > 64:
        raise ValueError(
            f"invalid pack version {version!r}: must be valid SemVer 2.0.0 <= 64 chars "
            "(no traversal or path separators)"
        )


def load_canonical_manifest(pack_dir: pathlib.Path) -> tuple[dict[str, Any], bytes]:
    manifest_path = pack_dir / MANIFEST_NAME
    if not manifest_path.is_file() or manifest_path.is_symlink():
        raise ValueError(f"missing regular {MANIFEST_NAME} in {pack_dir}")
    raw = manifest_path.read_bytes()
    if len(raw) > MAX_MANIFEST_BYTES:
        raise ValueError(f"{MANIFEST_NAME} exceeds {MAX_MANIFEST_BYTES} bytes")
    if b"\x00" in raw:
        raise ValueError(f"{MANIFEST_NAME} contains NUL byte")

    def reject_duplicate_keys(pairs: list[tuple[str, Any]]) -> dict[str, Any]:
        obj: dict[str, Any] = {}
        for k, v in pairs:
            if k in obj:
                raise ValueError(f"duplicate key {k!r} in {MANIFEST_NAME}")
            obj[k] = v
        return obj

    data = json.loads(raw.decode("utf-8"), object_pairs_hook=reject_duplicate_keys)
    if not isinstance(data, dict):
        raise ValueError(f"{MANIFEST_NAME} must be a JSON object")
    if set(data.keys()) != set(MANIFEST_KEYS):
        missing = sorted(set(MANIFEST_KEYS) - set(data.keys()))
        extra = sorted(set(data.keys()) - set(MANIFEST_KEYS))
        raise ValueError(f"{MANIFEST_NAME} key mismatch: missing={missing} extra={extra}")
    if data["schemaVersion"] != 1 or isinstance(data["schemaVersion"], bool):
        raise ValueError(f"{MANIFEST_NAME} schemaVersion must be integer 1")
    for k in ("id", "version", "title", "kind", "entry"):
        if not isinstance(data[k], str) or not data[k].strip():
            raise ValueError(f"{MANIFEST_NAME} {k!r} must be a non-empty string")
    validate_pack_id_and_version(data["id"], data["version"])
    if data["kind"] not in VALID_KINDS:
        raise ValueError(f"{MANIFEST_NAME} kind {data['kind']!r} not in {VALID_KINDS}")
    validate_portable_path(data["entry"])

    ordered = {k: data[k] for k in MANIFEST_KEYS}
    canonical_bytes = json.dumps(
        ordered, separators=(",", ":"), ensure_ascii=False
    ).encode("utf-8")
    return ordered, canonical_bytes


def collect_entries(pack_dir: pathlib.Path) -> tuple[dict[str, Any], list[tuple[str, bytes, int]]]:
    manifest, canonical_manifest = load_canonical_manifest(pack_dir)
    source_dir = pack_dir / "source"
    if not source_dir.is_dir() or source_dir.is_symlink():
        raise ValueError(f"missing source/ directory in {pack_dir}")

    # Ensure no stray top-level files other than scion-build-pack.json and source/
    for child in pack_dir.iterdir():
        if child.name not in (MANIFEST_NAME, "source"):
            raise ValueError(
                f"unexpected top-level entry {child.name!r} in {pack_dir} "
                f"(only {MANIFEST_NAME} and source/ are allowed)"
            )

    entries: list[tuple[str, bytes, int]] = [(MANIFEST_NAME, canonical_manifest, 0o644)]
    seen_lower: set[str] = {MANIFEST_NAME.lower()}

    for dirpath, dirnames, filenames in os.walk(source_dir, followlinks=False):
        dirnames.sort()
        filenames.sort()
        cur = pathlib.Path(dirpath)
        for d in dirnames:
            dp = cur / d
            if dp.is_symlink():
                raise ValueError(f"symlink directory disallowed: {dp}")
        for f in filenames:
            fp = cur / f
            if fp.is_symlink():
                raise ValueError(f"symlink file disallowed: {fp}")
            st = fp.lstat()
            if not stat.S_ISREG(st.st_mode):
                raise ValueError(f"non-regular file disallowed: {fp}")
            rel = fp.relative_to(pack_dir).as_posix()
            if rel.lower().endswith(ARCHIVE_SUFFIXES):
                raise ValueError(f"generated archive disallowed inside source tree: {rel}")
            validate_portable_path(rel)
            if rel.lower() in seen_lower:
                raise ValueError(f"case-insensitive path collision: {rel}")
            seen_lower.add(rel.lower())
            data = fp.read_bytes()
            if len(data) > MAX_FILE_BYTES:
                raise ValueError(f"file exceeds {MAX_FILE_BYTES} bytes: {rel}")
            mode = 0o755 if (st.st_mode & 0o111) else 0o644
            entries.append((rel, data, mode))

    entry_rel = f"source/{manifest['entry']}"
    if not any(p == entry_rel for p, _, _ in entries):
        raise ValueError(f"declared entry {entry_rel!r} not found in {pack_dir}")
    if len(entries) > MAX_FILES:
        raise ValueError(f"file count {len(entries)} exceeds limit {MAX_FILES}")

    entries.sort(key=lambda item: item[0].encode("utf-8"))
    return manifest, entries


def compute_canonical_digest(entries: list[tuple[str, bytes, int]]) -> str:
    """Compute SHA-256 over sorted entries: uint64_be(len(path))||path||uint64_be(len(content))||content."""
    h = hashlib.sha256()
    for rel, content, _mode in sorted(entries, key=lambda item: item[0].encode("utf-8")):
        pb = rel.encode("utf-8")
        h.update(struct.pack(">Q", len(pb)))
        h.update(pb)
        h.update(struct.pack(">Q", len(content)))
        h.update(content)
    return h.hexdigest()


def build_deterministic_archive(entries: list[tuple[str, bytes, int]]) -> tuple[bytes, bytes]:
    """Return (gzip_bytes, uncompressed_tar_bytes) using deterministic POSIX USTAR + gzip level 9."""
    tar_buf = io.BytesIO()
    with tarfile.open(fileobj=tar_buf, mode="w", format=tarfile.USTAR_FORMAT) as tf:
        for rel, content, mode in entries:
            ti = tarfile.TarInfo(name=rel)
            ti.size = len(content)
            ti.mode = mode
            ti.uid = 0
            ti.gid = 0
            ti.uname = ""
            ti.gname = ""
            ti.mtime = 0
            ti.type = tarfile.REGTYPE
            tf.addfile(ti, io.BytesIO(content))
    tar_bytes = tar_buf.getvalue()
    if len(tar_bytes) > MAX_EXPANDED_BYTES:
        raise ValueError(f"expanded tar {len(tar_bytes)} exceeds limit {MAX_EXPANDED_BYTES}")

    gz_buf = io.BytesIO()
    with gzip.GzipFile(filename="", mode="wb", fileobj=gz_buf, compresslevel=9, mtime=0) as gz:
        gz.write(tar_bytes)
    gz_bytes = gz_buf.getvalue()
    if len(gz_bytes) > MAX_COMPRESSED_BYTES:
        raise ValueError(f"compressed archive {len(gz_bytes)} exceeds limit {MAX_COMPRESSED_BYTES}")
    return gz_bytes, tar_bytes


def write_exclusive_file(out_dir: pathlib.Path, filename: str, data: bytes) -> pathlib.Path:
    """Atomically create a new archive file; refuse to overwrite any existing file or symlink."""
    if "/" in filename or "\\" in filename or filename in ("", ".", ".."):
        raise ValueError(f"unsafe output filename: {filename!r}")
    resolved_out = out_dir.resolve()
    out_path = resolved_out / filename
    if out_path.parent != resolved_out:
        raise ValueError(f"output path escaped --out directory: {out_path}")
    flags = os.O_WRONLY | os.O_CREAT | os.O_EXCL
    if hasattr(os, "O_NOFOLLOW"):
        flags |= os.O_NOFOLLOW
    try:
        fd = os.open(out_path, flags, 0o644)
    except OSError as exc:
        if exc.errno == errno.EEXIST:
            raise FileExistsError(
                f"refusing to overwrite existing output archive: {out_path}"
            ) from exc
        raise
    try:
        with os.fdopen(fd, "wb") as f:
            f.write(data)
    except BaseException:
        try:
            out_path.unlink()
        except OSError:
            pass
        raise
    return out_path


def check_no_archives(root: pathlib.Path) -> list[str]:
    """Verify zero generated .tgz/.tar.gz archives exist in maintained source trees or Git."""
    violations: list[str] = []
    for sub in ("html", "interactive"):
        base = root / sub
        if not base.is_dir():
            continue
        for p in sorted(base.rglob("*")):
            if p.is_file() and p.name.lower().endswith(ARCHIVE_SUFFIXES):
                violations.append(f"filesystem: {p.relative_to(root).as_posix()}")

    # If inside a Git repository, also verify no generated archives are tracked under root.
    try:
        git_check = subprocess.run(
            ["git", "-C", str(root), "rev-parse", "--is-inside-work-tree"],
            capture_output=True,
            text=True,
        )
        if git_check.returncode == 0 and git_check.stdout.strip() == "true":
            ls_files = subprocess.run(
                ["git", "-C", str(root), "ls-files", "--", "*.tgz", "*.tar.gz"],
                capture_output=True,
                text=True,
                check=True,
            )
            for line in ls_files.stdout.splitlines():
                if line.strip():
                    violations.append(f"git-tracked: {line.strip()}")
    except FileNotFoundError:
        print(
            "WARNING: git not found on PATH; skipping Git tracked-archive check "
            "(filesystem archive check still ran).",
            file=sys.stderr,
        )
    return violations


def ensure_out_outside_sources(out_dir: pathlib.Path, pack_dirs: list[pathlib.Path]) -> None:
    resolved_out = out_dir.resolve()
    for pd in pack_dirs:
        resolved_pd = pd.resolve()
        if resolved_out == resolved_pd or resolved_pd in resolved_out.parents:
            raise ValueError(
                f"--out directory {resolved_out} must be outside pack source tree {resolved_pd}"
            )


def load_index_map(index_path: pathlib.Path) -> tuple[dict[str, dict[str, Any]], list[str]]:
    data = json.loads(index_path.read_text(encoding="utf-8"))
    index_map: dict[str, dict[str, Any]] = {}
    errors: list[str] = []
    for idx, entry in enumerate(data.get("packs", [])):
        if not isinstance(entry, dict) or not isinstance(entry.get("id"), str) or not entry["id"]:
            errors.append(f"packs[{idx}]: missing or invalid pack id in {index_path}")
            continue
        pid = entry["id"]
        if pid in index_map:
            errors.append(f"{pid}: duplicate pack id in {index_path}")
            continue
        index_map[pid] = entry
    return index_map, errors


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(
        description="Deterministic USTAR .tgz packager for Scion artifact build packs."
    )
    parser.add_argument(
        "--root",
        type=pathlib.Path,
        default=default_root(),
        help="Maintained build-packs root directory (default: parent of packaging/).",
    )
    parser.add_argument(
        "--pack",
        action="append",
        default=[],
        help="Pack ID to package (repeatable; e.g. review-report, task-list).",
    )
    parser.add_argument(
        "--pack-dir",
        action="append",
        type=pathlib.Path,
        default=[],
        help="Explicit pack directory containing scion-build-pack.json and source/ (repeatable).",
    )
    parser.add_argument(
        "--all",
        action="store_true",
        help="Package all discovered packs under html/ and interactive/packs/.",
    )
    parser.add_argument(
        "--html-only",
        action="store_true",
        help="Package all discovered HTML packs under html/.",
    )
    parser.add_argument(
        "--out",
        type=pathlib.Path,
        help="External output directory for generated archives (required when packaging; refuses overwrites).",
    )
    parser.add_argument(
        "--verify-index",
        type=pathlib.Path,
        help="Optional release-index.json to verify canonicalDigest (canonical-only by default for historical inputs).",
    )
    parser.add_argument(
        "--strict-verify",
        action="store_true",
        help="With --verify-index: fail non-zero on missing index entries, unknown packaged packs, or any missing, null, or mismatched canonicalDigest, archiveSha256, archiveBytes, fileCount, version, or filename.",
    )
    parser.add_argument(
        "--check-no-archives",
        action="store_true",
        help="Verify zero generated .tgz/.tar.gz archives exist in source trees or Git.",
    )
    parser.add_argument(
        "--json",
        action="store_true",
        help="Emit machine-readable JSON output.",
    )
    args = parser.parse_args(argv)

    if args.strict_verify and not args.verify_index:
        parser.error("--strict-verify requires --verify-index <path>")

    root = args.root.resolve()
    violations = check_no_archives(root)
    if violations:
        for v in violations:
            print(f"ERROR: generated archive found: {v}", file=sys.stderr)
        return 2

    if args.check_no_archives and not (args.pack or args.pack_dir or args.all or args.html_only):
        if args.json:
            print(json.dumps({"clean": True, "violations": []}, indent=2))
        else:
            print("OK: zero generated .tgz/.tar.gz archives in source trees (and Git if tracked).")
        return 0

    discovered = discover_packs(root)
    targets: list[pathlib.Path] = []
    if args.all:
        targets.extend(discovered.values())
    elif args.html_only:
        for pid, pdir in discovered.items():
            if pdir.parent == root / "html":
                targets.append(pdir)
    for pid in args.pack:
        if pid not in discovered:
            print(
                f"ERROR: unknown pack ID {pid!r}; discovered: {sorted(discovered.keys())}",
                file=sys.stderr,
            )
            return 2
        targets.append(discovered[pid])
    for pdir in args.pack_dir:
        targets.append(pdir.resolve())

    if not targets:
        parser.error("specify --all, --html-only, --pack <id>, --pack-dir <dir>, or --check-no-archives")
    if args.out is None:
        parser.error("--out <dir> is required when packaging")

    # Deduplicate preserving order
    unique_targets: list[pathlib.Path] = []
    seen_dirs: set[pathlib.Path] = set()
    for t in targets:
        rt = t.resolve()
        if rt not in seen_dirs:
            seen_dirs.add(rt)
            unique_targets.append(rt)

    ensure_out_outside_sources(args.out, unique_targets)
    args.out.mkdir(parents=True, exist_ok=True)

    index_map: dict[str, dict[str, Any]] = {}
    index_load_errors: list[str] = []
    if args.verify_index:
        index_map, index_load_errors = load_index_map(args.verify_index)
    results: list[dict[str, Any]] = []
    verify_errors: list[str] = list(index_load_errors) if args.strict_verify else []
    seen_pack_ids: set[str] = set()

    for pack_dir in unique_targets:
        manifest, entries = collect_entries(pack_dir)
        validate_pack_id_and_version(manifest["id"], manifest["version"])
        canonical_digest = compute_canonical_digest(entries)
        gz_bytes, tar_bytes = build_deterministic_archive(entries)
        archive_sha256 = hashlib.sha256(gz_bytes).hexdigest()
        tar_sha256 = hashlib.sha256(tar_bytes).hexdigest()

        out_name = f"{manifest['id']}-{manifest['version']}.scion-build-pack.tgz"
        out_path = write_exclusive_file(args.out, out_name, gz_bytes)
        seen_pack_ids.add(manifest["id"])

        rec: dict[str, Any] = {
            "id": manifest["id"],
            "version": manifest["version"],
            "kind": manifest["kind"],
            "filename": out_name,
            "sourceDir": str(pack_dir),
            "outputPath": str(out_path),
            "fileCount": len(entries),
            "archiveBytes": len(gz_bytes),
            "expandedTarBytes": len(tar_bytes),
            "archiveSha256": archive_sha256,
            "expandedTarSha256": tar_sha256,
            "canonicalDigest": canonical_digest,
        }

        if args.verify_index:
            if manifest["id"] not in index_map:
                rec["indexEntryPresent"] = False
                if args.strict_verify:
                    verify_errors.append(f"{manifest['id']}: missing from {args.verify_index}")
            else:
                ref = index_map[manifest["id"]]
                rec["indexEntryPresent"] = True
                canon_ok = canonical_digest == ref.get("canonicalDigest")
                version_ok = manifest["version"] == ref.get("version")
                archive_ok = archive_sha256 == ref.get("archiveSha256")
                filename_ok = out_name == ref.get("filename")
                raw_bytes = ref.get("archiveBytes")
                raw_count = ref.get("fileCount")
                bytes_is_int = isinstance(raw_bytes, int) and not isinstance(raw_bytes, bool)
                count_is_int = isinstance(raw_count, int) and not isinstance(raw_count, bool)
                bytes_ok = (
                    bytes_is_int and len(gz_bytes) == raw_bytes
                    if args.strict_verify
                    else (True if raw_bytes is None else (bytes_is_int and len(gz_bytes) == raw_bytes))
                )
                count_ok = (
                    count_is_int and len(entries) == raw_count
                    if args.strict_verify
                    else (True if raw_count is None else (count_is_int and len(entries) == raw_count))
                )
                rec["indexCanonicalMatch"] = canon_ok
                rec["indexVersionMatch"] = version_ok
                rec["indexArchiveMatch"] = archive_ok
                rec["indexFilenameMatch"] = filename_ok
                rec["indexBytesMatch"] = bytes_ok
                rec["indexFileCountMatch"] = count_ok
                rec["indexExpectedCanonicalDigest"] = ref.get("canonicalDigest")
                rec["indexExpectedVersion"] = ref.get("version")
                rec["indexExpectedArchiveSha256"] = ref.get("archiveSha256")
                rec["indexExpectedFilename"] = ref.get("filename")

                if not canon_ok:
                    verify_errors.append(
                        f"{manifest['id']}: canonicalDigest mismatch "
                        f"(got {canonical_digest}, expected {ref.get('canonicalDigest')})"
                    )
                if args.strict_verify:
                    if not version_ok:
                        verify_errors.append(
                            f"{manifest['id']}: version mismatch "
                            f"(got {manifest['version']!r}, expected {ref.get('version')!r})"
                        )
                    if not archive_ok:
                        verify_errors.append(
                            f"{manifest['id']}: archiveSha256 mismatch "
                            f"(got {archive_sha256}, expected {ref.get('archiveSha256')})"
                        )
                    if not filename_ok:
                        verify_errors.append(
                            f"{manifest['id']}: filename mismatch "
                            f"(got {out_name!r}, expected {ref.get('filename')!r})"
                        )
                    if not bytes_ok:
                        verify_errors.append(
                            f"{manifest['id']}: archiveBytes mismatch "
                            f"(got {len(gz_bytes)}, expected {raw_bytes!r})"
                        )
                    if not count_ok:
                        verify_errors.append(
                            f"{manifest['id']}: fileCount mismatch "
                            f"(got {len(entries)}, expected {raw_count!r})"
                        )

        results.append(rec)

    missing_from_build: list[str] = []
    if args.strict_verify:
        for expected_id in sorted(index_map.keys()):
            if expected_id not in seen_pack_ids:
                missing_from_build.append(expected_id)
                verify_errors.append(
                    f"{expected_id}: listed in {args.verify_index} but not packaged"
                )

    if args.json:
        payload: dict[str, Any] = {
            "clean": True,
            "strictVerify": args.strict_verify,
            "verifyOk": len(verify_errors) == 0,
            "verifyErrors": verify_errors,
            "missingFromBuild": missing_from_build,
            "packs": results,
        }
        print(json.dumps(payload, indent=2))
    else:
        for r in results:
            status = ""
            if "indexCanonicalMatch" in r:
                c_tag = "MATCH" if r["indexCanonicalMatch"] else "MISMATCH"
                a_tag = "BYTE-IDENTICAL" if r["indexArchiveMatch"] else "DIFF"
                f_tag = "MATCH" if r["indexFilenameMatch"] else f"DIFF(expected={r['indexExpectedFilename']})"
                status = f" | index canonical={c_tag}, archive={a_tag}, filename={f_tag}"
            elif r.get("indexEntryPresent") is False:
                status = " | index entry=MISSING"
            print(
                f"{r['id']}@{r['version']} ({r['kind']}, {r['fileCount']} files, "
                f"{r['archiveBytes']} B gz / {r['expandedTarBytes']} B tar)\n"
                f"  output:          {r['outputPath']}\n"
                f"  archiveSha256:   {r['archiveSha256']}\n"
                f"  canonicalDigest: {r['canonicalDigest']}{status}"
            )
        if verify_errors:
            for err in verify_errors:
                print(f"VERIFY ERROR: {err}", file=sys.stderr)

    return 1 if verify_errors else 0


if __name__ == "__main__":
    raise SystemExit(main())
