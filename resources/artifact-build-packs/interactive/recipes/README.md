# Validation Receipt: Portable Interactive Owner Setup Recipes (`ptone/scion#13243`)

> **Index ownership:** `artifacts-owner` is the single index writer for `ptone/scion#13243`. This directory contains only the two validated portable interactive owner setup recipes and this validation receipt — zero release-index writes, zero repository edits, and zero live Hub publications were performed.

## Deliverables

- `task-list-portable-recipe.md` — portable owner setup recipe and deterministic Python handler for `task-list@1.0.0`.
- `interactive-board-portable-recipe.md` — portable owner setup recipe and deterministic Python handler for `interactive-board@1.0.0`.

## Archive SHA-256 Verification

Both final archives were verified via `sha256sum` and extracted into clean temporary directories prior to validation:

| Pack | Archive | Expected & Observed SHA-256 | Result |
|---|---|---|---|
| `task-list@1.0.0` | `task-list-1.0.0.scion-build-pack.tgz` | `8595eaf44d3feecf9c3f08c178f675c1015aa0c9cd971a3f9c2880bdfbce327e` | **Match** |
| `interactive-board@1.0.0` | `interactive-board-1.0.0.scion-build-pack.tgz` | `72b4e44724186936021251af1c028228afae5a2d95d80283110286564c8c857d` | **Match** (supersedes `7131fceacad0ffcea5bc4a939f12f1dd25840c4365df75dfefe9995617af945a`, which failed `#8197` with `422 invalid_review_index`) |

## Portability & Hygiene Verification (`grep`)

Ran:

```bash
grep -En '/scion-volumes/|/workspace|/home/scion|cac84b18|e118c03e|[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}' \
  task-list-portable-recipe.md interactive-board-portable-recipe.md
```

- **Result:** exit code `1` (0 matches) — confirmed zero `/scion-volumes/` paths, zero `/workspace` or hardcoded user paths, and zero live demo UUIDs in both recipes (re-verified after safety-guard updates).
- **Repository state:** `git status -sb` clean (zero repo edits).

## Setup Safety Guard Verification (`/tmp`)

Both recipes' verbatim Step 1–3 shell blocks were executed in isolated temporary `$HOME` directories under `/tmp` to verify fail-fast checksum enforcement, fresh-directory/no-clobber guards, and private permissions (`0700` dirs & handlers, `0600` seed files):

| Pack | Bad Archive (corrupted byte) | Second Run Against Populated Dir/State |
|---|---|---|
| `task-list@1.0.0` | **PASS** — Step 1 exited `1` on `sha256sum -c` before `mkdir`/`tar`; `$APP_ROOT` not created (target untouched). | **PASS** — Steps 1, 2, and 3 each exited `1` with refusal messages; existing `tasks.json` and `task_list_handler.py` remained byte-identical (SHA-256 unchanged). |
| `interactive-board@1.0.0` | **PASS** — Step 1 exited `1` on `sha256sum -c` before `mkdir`/`tar`; `$APP_ROOT` not created (target untouched). | **PASS** — Steps 1, 2, and 3 each exited `1` with refusal messages; existing `board.json` and `board_handler.py` remained byte-identical (SHA-256 unchanged). |

Step 5 in both recipes explicitly labels `scion artifact app handler test` calls as **state-changing and disposable-only** (never run against live user state).

## Handler Validation Outcomes

Each handler script and synthetic seed file was extracted verbatim from its recipe Markdown, syntax-checked with `python3 -m py_compile`, and smoke-tested end-to-end with mocked `SCION_TRIGGER_CONTEXT` (`v: 1`, `kind: "artifact_app_request"`) and a mock `scion` CLI binary. Every emitted `result` and `state` payload was validated strictly against the extracted `source/scion-app.json` schema.

### `task-list@1.0.0` (`task_list_handler.py`)
- `py_compile`: **PASS**
- `--emit-state` (synthetic seed: 3 tasks, 1 done): **PASS** (matches all 39 declared `state.fields`)
- `add_task`: **PASS** (`task_id=4`, `total_count=4`)
- `toggle_task`: **PASS** (`task_id=4`, `done=true`, `done_count=2`, `total_count=4`)
- `delete_task`: **PASS** (`deleted_id=2`, `total_count=3`)
- `clear_completed`: **PASS** (`removed_count=2`, `remaining_count=1`, `done_count=0`)
- `refresh_list`: **PASS** (`done_count=0`, `total_count=1`)

### `interactive-board@1.0.0` (`board_handler.py`)
- `py_compile`: **PASS**
- `--emit-state` (synthetic seed: Game #1, empty board, X to move): **PASS** (matches all 18 declared `state.fields`)
- `make_move`: **PASS** (played X win on `r0`, verified `cell_occupied` rejection on taken square, verified `game_over` rejection after win, `x_wins=1`)
- `new_game`: **PASS** (`game_number=2`, board cleared, `x_wins=1` preserved)
- `reset_scores`: **PASS** (`game_number=1`, `x_wins=0`, `o_wins=0`, `draws=0`)
