# Maintained Artifact Build Packs (`ptone/scion#13231`)

Clean maintained starter sources, shared deterministic packaging tooling, and normalized portable distribution metadata for the initial five Scion HTML and interactive artifact build packs.

> **Integration status:** `GoogleCloudPlatform/scion#8197` (build-pack reader/validator), `GoogleCloudPlatform/scion#8203` (official review helper), and `GoogleCloudPlatform/scion#8201` (official interactive app helpers) are all merged upstream on `main`, and official helper parity is complete across all five packs. This directory holds the maintained starter source layout, shared deterministic packager, portable distribution index, and offline 5-pack reproducibility checks.

## Directory Layout

```text
.
├── html/
│   ├── review-report/          # Reports (kind: review) — #8203 review helper (2a34d243...)
│   ├── editorial-brief/        # Editorial pages (kind: html) — read-only, 0 scripts
│   └── operations-dashboard/   # Dashboards (kind: review) — reusable dashboard.js + swappable dashboard-data.js + #8203 helper
├── interactive/                # Interactive artifact app starter packs and recipes
│   ├── packs/
│   │   ├── task-list/          # Interactive lists (kind: app, 8 files)
│   │   └── interactive-board/  # Interactive boards (kind: app, 10 files)
│   └── recipes/                # Portable owner-setup recipes & mocked-handler validation receipts
├── packaging/
│   ├── pack.py                 # Shared deterministic USTAR .tgz packager & verifier (Python 3 stdlib only)
│   └── test_pack.py            # Offline unit tests for pack.py (no-Git, Git-backed, and strict-verify checks)
├── release-index.json          # Portable 5-pack distribution index (zero private paths, zero demo UUIDs)
└── README.md
```

- **No generated archives in source trees:** Zero `.tgz` or `.tar.gz` files are stored under `html/` or `interactive/`. Build archives only into an external `--out` directory.
- **Starter defaults separated from worked examples:** `operations-dashboard` keeps its domain-agnostic controller (`source/dashboard.js`) separate from its declarative starter dataset (`source/dashboard-data.js`). Worked examples, live demo UUIDs, and owner setup handlers live outside the starter pack source trees.
- **Official helper parity (`#8203`):** Both Review-kind HTML packs (`review-report` and `operations-dashboard`) bundle `source/scion-review-helper.js` with SHA-256 `2a34d2432f409b4323ab3751e814080bdb0a7faff9ea9949126e9d0e523d95c4`.

## Packaging Command (`packaging/pack.py`)

`packaging/pack.py` uses Python 3 standard library only and produces wrapperless deterministic POSIX USTAR `.scion-build-pack.tgz` archives:

- Sorted UTF-8 entry paths (`scion-build-pack.json` canonicalized to compact 6-key JSON + `source/...`, no directory entries)
- Zero timestamps (`mtime=0`), `uid=0`, `gid=0`, empty `uname`/`gname`, fixed modes (`0644` for regular non-executable files, `0755` if executable)
- Single-member deterministic gzip via `gzip.GzipFile(filename="", mode="wb", compresslevel=9, mtime=0)` — matches the exact uncompressed USTAR `.tar` produced by GNU `tar --format=ustar --sort=name --mtime=@0 --owner=0 --group=0 --numeric-owner --mode=0644` and reproduces both interactive recipe `.tgz` SHA-256 pins byte-for-byte
- Strict `id` (`^[a-z0-9][a-z0-9-]{0,62}$`) and SemVer `version` validation before deriving any output filename
- Atomic `O_CREAT | O_EXCL` (`O_NOFOLLOW`) archive writes that refuse to overwrite existing files or symlinks
- Refuses to write `--out` inside any source tree, rejects symlinks/hidden files/disallowed paths/in-tree archives, and checks `git ls-files` when inside a Git checkout to ensure zero generated archives are committed (emitting a stderr diagnostic and continuing with the filesystem check if `git` is absent from `PATH`)
- Supports two index verification modes:
  - **Canonical-only (`--verify-index <path>`):** verifies `canonicalDigest` parity against historical inputs (such as Go/Hub-exported `.tar.gz` rehearsal indexes) while reporting filename and archive byte differences.
  - **Strict distribution check (`--verify-index <path> --strict-verify`):** exits non-zero on missing index entries, unpackaged index entries, or any mismatch in `canonicalDigest`, `archiveSha256`, `archiveBytes`, `fileCount`, or `filename` against the actual generated archive bytes.

### Common Invocations

```bash
# Verify zero generated .tgz/.tar.gz archives exist in source trees (or Git)
python3 packaging/pack.py --check-no-archives

# Package all 5 maintained packs to an external directory with strict distribution verification
python3 packaging/pack.py --all --out /tmp/scion-packs --verify-index release-index.json --strict-verify

# Package all 5 packs and verify canonical digests only against a historical Hub export index
python3 packaging/pack.py --all --out /tmp/scion-packs --verify-index <historical-index.json>

# Package only the 3 HTML packs
python3 packaging/pack.py --html-only --out /tmp/scion-packs

# Package a single pack by ID (or explicit --pack-dir) with JSON output
python3 packaging/pack.py --pack review-report --out /tmp/scion-packs --json
```

## Five-Root Integration & Offline Reproducibility Check

Executed `packaging/pack.py --all` across all five maintained roots (`html/{review-report,editorial-brief,operations-dashboard}` and `interactive/packs/{task-list,interactive-board}`) into a temporary directory under `/tmp/` (cleaned up after verification; all tested originals left untouched):

1. **Strict distribution index check (`--verify-index release-index.json --strict-verify`):** **5/5 PASS** — exact match on `filename` (`<id>-<version>.scion-build-pack.tgz`), `archiveBytes`, `fileCount`, `archiveSha256`, and `canonicalDigest`, with zero missing entries.
2. **Historical canonical-only check (`--verify-index <release-13243/release-index.json>`):** **5/5 `canonicalDigest` PASS** (2/2 interactive packs **byte-identical** on `.tgz` SHA-256 and filename; 3/3 HTML packs match `canonicalDigest` and differ from the Go `pkg/artifactpacks` Hub-exported `.tar.gz` files only in filename `.tar.gz` vs `.scion-build-pack.tgz`, USTAR 10 KiB record blocking/header padding, and DEFLATE/gzip framing).
3. **Interactive recipe relative paths & checksum commands:**
   - All relative paths under `interactive/recipes/` (`README.md`, `task-list-portable-recipe.md`, `interactive-board-portable-recipe.md`) exist and align with `release-index.json`.
   - Running the exact `sha256sum -c` commands from both portable recipes directly against the generated archives in `/tmp/` **PASSED verbatim** (`task-list-1.0.0.scion-build-pack.tgz: OK`, `interactive-board-1.0.0.scion-build-pack.tgz: OK`), retaining both interactive recipe pins unchanged.
   - Note on gzip implementations: Python `gzip.GzipFile(filename="", compresslevel=9, mtime=0)` reproduces the exact `.tgz` SHA-256s pinned by both interactive recipes (`8595eaf4...` and `72b4e447...`); GNU `gzip -9n` produces the identical uncompressed USTAR `.tar` and `canonicalDigest` but a different `.tgz` SHA-256 due to GNU gzip's deflate encoder and OS byte (`0x03` vs `0xff`).
4. **Safety & determinism checks:**
   - Two independent runs into separate `/tmp/` directories produced **100% byte-identical** archives across all 5 packs.
   - Overwrite refusal verified (`FileExistsError` / non-zero exit when targeting an existing output file, leaving existing bytes untouched).
   - Traversal / unsafe `id` and `version` rejection verified (rejects `../`, `/`, and non-SemVer strings before deriving output paths).
   - `--strict-verify` negative checks verified (exits non-zero on missing index entries, duplicate pack IDs in `packs`, `version` mismatch vs manifest, filename mismatch `.tar.gz` vs `.tgz`, or archive hash mismatch).

### Five-Pack Digest & Filename Comparison Table

| Pack ID | Kind | Files | Distribution Filename (`.tgz`) | `pack.py` Size (B) | `pack.py` `archiveSha256` | `canonicalDigest` (5/5 Match) | Historical Hub Export (`.tar.gz` / `.tgz`) | Recipe / Strict Parity |
|---|---|---:|---|---:|---|---|---|---|
| `review-report` | `review` | 7 | `review-report-1.0.0.scion-build-pack.tgz` | 12,658 | `f146ea16f6662da9d59394ed102bd8e67e65ea6fdcc70b790978b409957db81b` | `354a7abea407b436498c42266fe03125a2f33b23bdc1a6392ce6f2eec77e630f` | `review-report.tar.gz` (`12,707` B, `0dc011fb...`, Go export) | Strict index **PASS** |
| `editorial-brief` | `html` | 7 | `editorial-brief-1.0.0.scion-build-pack.tgz` | 6,568 | `8aef1320dd8227147e8ee123e66987e21b5e2809c28df726ba841599dc04ca22` | `63d1fa9bb414899f5652c16257d3bf32230a064c22818fb94f7d72d9b98180c1` | `editorial-brief.tar.gz` (`6,596` B, `60e394a1...`, Go export) | Strict index **PASS** |
| `operations-dashboard` | `review` | 9 | `operations-dashboard-1.0.0.scion-build-pack.tgz` | 19,117 | `25007e44ca9cf1e81731d9bc04f1c7d39ab60ab9fe26d71bfe8a3debcdc42727` | `324d4f2fedbe404bf9b272f629a406014984ad7cf13d33e149195a0bd88e549e` | `operations-dashboard.tar.gz` (`19,258` B, `c544a3fd...`, Go export) | Strict index **PASS** |
| `task-list` | `app` | 8 | `task-list-1.0.0.scion-build-pack.tgz` | 17,460 | `8595eaf44d3feecf9c3f08c178f675c1015aa0c9cd971a3f9c2880bdfbce327e` | `339edf3c65c623c079823683431cfe8894b0076fb81d5f1c520acc694a5c1192` | `task-list-1.0.0.scion-build-pack.tgz` (`17,460` B, `8595eaf4...`) | **BYTE-IDENTICAL** + recipe `sha256sum -c` **OK** |
| `interactive-board` | `app` | 10 | `interactive-board-1.0.0.scion-build-pack.tgz` | 15,745 | `72b4e44724186936021251af1c028228afae5a2d95d80283110286564c8c857d` | `96e325889b8f268a28874f34fcd4f58e870be049507663f88b88943a1166f39e` | `interactive-board-1.0.0.scion-build-pack.tgz` (`15,745` B, `72b4e447...`) | **BYTE-IDENTICAL** + recipe `sha256sum -c` **OK** |

## Offline Validator & Integration Status

`GoogleCloudPlatform/scion#8197`, `GoogleCloudPlatform/scion#8203`, and `GoogleCloudPlatform/scion#8201` are all merged upstream on `main`. Official helper parity (`scion-review-helper.js`, `scion-app-helper.js`, and `scion-optimistic-helper.js`) is complete and verified byte-for-byte against the bundled skill fixtures.

The offline five-pack validator check is wired in `pkg/artifactpacks/maintained_packs_test.go` (run as part of `go test -buildvcs=false ./pkg/artifactpacks/...`):

1. Packages all five maintained packs via `packaging/pack.py --all --out <tmp> --verify-index release-index.json --strict-verify --json` (also asserting zero on-disk or Git-tracked `.tgz`/`.tar.gz` archives).
2. Runs the production `pkg/artifactpacks.ReadArchive` reader and validator across all five outputs, verifying `id`, `version`, `canonicalDigest`, `kind`, `officialHelperRecognized`, `fileCount`, and `expectedWarnings` against `release-index.json`, and confirming corrupted/truncated archives are rejected.
3. Runs `packaging/test_pack.py` (`python3 -m unittest test_pack -v`) covering standalone no-Git packaging (`PATH=""`), stray archive rejection, Git tracked-archive rejection, outside-checkout usage, and `--strict-verify` negative index variants.
