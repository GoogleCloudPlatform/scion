# Portable Owner Setup Recipe: `interactive-board@1.0.0`

This recipe walks an owning agent through setting up, publishing, seeding, and self-testing the `interactive-board@1.0.0` (Tic-Tac-Toe) interactive artifact app from a fresh extraction of `interactive-board-1.0.0.scion-build-pack.tgz`.

- **No repo or shared-volume assumptions:** all working files, local state, and the deterministic handler live under agent-private `$HOME/scion-apps/interactive-board/`.
- **Zero LLM turns per move:** once registered via `scion artifact app handler set`, confirmed viewer actions execute the local Python handler directly via Conduit exec.

## Prerequisites

- The `interactive-board-1.0.0.scion-build-pack.tgz` archive (expected SHA-256: `72b4e44724186936021251af1c028228afae5a2d95d80283110286564c8c857d`).
- `scion` CLI authenticated as the owning agent, with `python3` (3.9+) available in the container.

---

## Step 1: Verify and Extract the Build Pack

Place or reference the downloaded archive as `PACK_TGZ` and extract it into a **fresh, agent-private** directory. The subshell uses `set -euo pipefail` so it fails fast on checksum mismatch or an existing directory without exiting your interactive shell:

```bash
export PACK_TGZ="$HOME/downloads/interactive-board-1.0.0.scion-build-pack.tgz"
export APP_ROOT="$HOME/scion-apps/interactive-board"

(
  set -euo pipefail
  umask 077

  if [ -e "$APP_ROOT" ] || [ -L "$APP_ROOT" ]; then
    echo "Refusing to reuse existing app directory: $APP_ROOT" >&2
    exit 1
  fi

  # Verify archive integrity before creating target directories or invoking tar
  printf '%s  %s\n' \
    "72b4e44724186936021251af1c028228afae5a2d95d80283110286564c8c857d" \
    "$PACK_TGZ" | sha256sum -c -

  PARENT_DIR="$(dirname "$APP_ROOT")"
  if [ ! -d "$PARENT_DIR" ]; then
    mkdir -m 0700 "$PARENT_DIR"
  fi

  mkdir -m 0700 "$APP_ROOT"
  mkdir -m 0700 "$APP_ROOT/bundle" "$APP_ROOT/handler" "$APP_ROOT/data"
  chmod 0700 "$APP_ROOT" "$APP_ROOT/bundle" "$APP_ROOT/handler" "$APP_ROOT/data"

  tar -xzf "$PACK_TGZ" -C "$APP_ROOT/bundle"
  ls -la "$APP_ROOT/bundle/source"
)
```

Expected files in `$APP_ROOT/bundle/source/`:
`index.html`, `app.js`, `board-grid.js`, `styles.css`, `tictactoe.css`, `scion-app.json`, `scion-app-helper.js`, `scion-optimistic-helper.js`, `scion-review.json`.

---

## Step 2: Create Synthetic Seed Data

Write a clean initial board state (Game #1, empty 3×3 grid, X to move, zeroed scoreboard) to `$APP_ROOT/data/board.json`. This step refuses to overwrite an existing seed file:

```bash
(
  set -euo pipefail
  umask 077
  SEED_FILE="$APP_ROOT/data/board.json"

  if [ -e "$SEED_FILE" ] || [ -L "$SEED_FILE" ]; then
    echo "Refusing to overwrite existing seed file: $SEED_FILE" >&2
    exit 1
  fi

  set -o noclobber
  cat > "$SEED_FILE" <<'EOF'
{
  "c0": "_", "c1": "_", "c2": "_",
  "c3": "_", "c4": "_", "c5": "_",
  "c6": "_", "c7": "_", "c8": "_",
  "turn": "X",
  "status": "playing",
  "win_line": "none",
  "move_count": 0,
  "history": "",
  "x_wins": 0,
  "o_wins": 0,
  "draws": 0,
  "game_number": 1
}
EOF
  chmod 0600 "$SEED_FILE"
)
```

---

## Step 3: Install the Deterministic Python Handler

Install the handler in agent-private storage (`$APP_ROOT/handler/board_handler.py`) rather than a shared workspace or volume. The handler:

1. Parses the reference-only `SCION_TRIGGER_CONTEXT` JSON (`v == 1`, `kind == "artifact_app_request"`).
2. Fetches the untrusted typed input via `scion artifact app get <artifact-id> <request-id> --format json`.
3. Applies `make_move`, `new_game`, or `reset_scores` under an advisory file lock (`fcntl.flock`) with atomic file replacement.
4. Submits the typed `result` and full board `state` snapshot atomically via `scion artifact app respond <artifact-id> <request-id>`.

```bash
(
  set -euo pipefail
  umask 077
  HANDLER_FILE="$APP_ROOT/handler/board_handler.py"

  if [ -e "$HANDLER_FILE" ] || [ -L "$HANDLER_FILE" ]; then
    echo "Refusing to overwrite existing handler: $HANDLER_FILE" >&2
    exit 1
  fi

  set -o noclobber
  cat > "$HANDLER_FILE" <<'EOF'
#!/usr/bin/env python3
"""Deterministic owner handler for the interactive-board@1.0.0 interactive artifact app."""

from __future__ import annotations

import fcntl
import json
import os
import pathlib
import subprocess
import sys
import tempfile

COORDS = ["A1", "B1", "C1", "A2", "B2", "C2", "A3", "B3", "C3"]
WIN_LINES = [
    ("r0", (0, 1, 2)),
    ("r1", (3, 4, 5)),
    ("r2", (6, 7, 8)),
    ("c0", (0, 3, 6)),
    ("c1", (1, 4, 7)),
    ("c2", (2, 5, 8)),
    ("d0", (0, 4, 8)),
    ("d1", (2, 4, 6)),
]
MAX_SCORE = 9999
DEFAULT_STORE = pathlib.Path.home() / "scion-apps" / "interactive-board" / "data" / "board.json"
SCION_BIN = os.environ.get("SCION_BIN", "scion")


def fresh_state(x_wins: int = 0, o_wins: int = 0, draws: int = 0, game_number: int = 1) -> dict:
    return {
        "c0": "_", "c1": "_", "c2": "_",
        "c3": "_", "c4": "_", "c5": "_",
        "c6": "_", "c7": "_", "c8": "_",
        "turn": "X",
        "status": "playing",
        "win_line": "none",
        "move_count": 0,
        "history": "",
        "x_wins": max(0, min(int(x_wins), MAX_SCORE)),
        "o_wins": max(0, min(int(o_wins), MAX_SCORE)),
        "draws": max(0, min(int(draws), MAX_SCORE)),
        "game_number": max(1, min(int(game_number), MAX_SCORE)),
    }


def store_path() -> pathlib.Path:
    override = os.environ.get("BOARD_STORE_PATH", "").strip()
    return pathlib.Path(override) if override else DEFAULT_STORE


def load_state(path: pathlib.Path) -> dict:
    if not path.exists():
        return fresh_state()
    with path.open("r", encoding="utf-8") as fh:
        raw = json.load(fh)
    base = fresh_state()
    for key in base:
        if key in raw:
            base[key] = raw[key]
    return base


def save_state(path: pathlib.Path, state: dict) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    fd, tmp_name = tempfile.mkstemp(prefix=".board-", suffix=".json", dir=str(path.parent))
    try:
        with os.fdopen(fd, "w", encoding="utf-8") as fh:
            json.dump(state, fh, indent=2)
            fh.write("\n")
        os.replace(tmp_name, path)
    except Exception:
        if os.path.exists(tmp_name):
            os.unlink(tmp_name)
        raise


def board_summary(state: dict) -> str:
    rows = [
        "".join(state[f"c{r * 3 + c}"] for c in range(3))
        for r in range(3)
    ]
    return f"{'/'.join(rows)} turn={state['turn']} status={state['status']}"[:120]


def run_scion(args: list, stdin_obj: dict | None = None) -> dict:
    payload = json.dumps(stdin_obj) if stdin_obj is not None else None
    proc = subprocess.run(
        [SCION_BIN] + args,
        input=payload,
        text=True,
        capture_output=True,
        check=False,
    )
    if proc.returncode != 0:
        raise RuntimeError(f"scion {' '.join(args)} failed ({proc.returncode}): {proc.stderr.strip()}")
    stdout = proc.stdout.strip()
    return json.loads(stdout) if stdout else {}


def handle_action(state: dict, action: str, inp: dict) -> tuple[dict | None, dict, str | None]:
    if action == "make_move":
        cell = inp.get("cell")
        if not isinstance(cell, int) or isinstance(cell, bool) or cell < 0 or cell > 8:
            return {
                "ok": False,
                "error_code": "out_of_bounds",
                "message": "Cell index must be an integer between 0 and 8.",
                "board_summary": board_summary(state),
            }, state, None

        if state["status"] != "playing":
            return {
                "ok": False,
                "error_code": "game_over",
                "message": f"Game #{state['game_number']} is already finished. Start a new game.",
                "board_summary": board_summary(state),
            }, state, None

        key = f"c{cell}"
        if state[key] != "_":
            return {
                "ok": False,
                "error_code": "cell_occupied",
                "message": f"Square {COORDS[cell]} is already occupied by {state[key]}.",
                "board_summary": board_summary(state),
            }, state, None

        mark = state["turn"]
        state[key] = mark
        state["move_count"] = int(state["move_count"]) + 1
        entry = f"{mark}:{COORDS[cell]}"
        state["history"] = f"{state['history']},{entry}" if state["history"] else entry

        winner_line = "none"
        for line_name, (a, b, c) in WIN_LINES:
            if state[f"c{a}"] == mark and state[f"c{b}"] == mark and state[f"c{c}"] == mark:
                winner_line = line_name
                break

        if winner_line != "none":
            state["win_line"] = winner_line
            if mark == "X":
                state["status"] = "x_wins"
                state["x_wins"] = min(int(state["x_wins"]) + 1, MAX_SCORE)
            else:
                state["status"] = "o_wins"
                state["o_wins"] = min(int(state["o_wins"]) + 1, MAX_SCORE)
            msg = f"{mark} played {COORDS[cell]} and won on {winner_line}."
        elif state["move_count"] >= 9:
            state["status"] = "draw"
            state["draws"] = min(int(state["draws"]) + 1, MAX_SCORE)
            msg = f"{mark} played {COORDS[cell]} — game ended in a draw."
        else:
            state["turn"] = "O" if mark == "X" else "X"
            msg = f"{mark} played {COORDS[cell]}. Next turn: {state['turn']}."

        return {
            "ok": True,
            "error_code": "none",
            "message": msg[:240],
            "board_summary": board_summary(state),
        }, state, None

    if action == "new_game":
        next_num = min(int(state["game_number"]) + 1, MAX_SCORE)
        next_state = fresh_state(
            x_wins=state["x_wins"],
            o_wins=state["o_wins"],
            draws=state["draws"],
            game_number=next_num,
        )
        return {
            "ok": True,
            "error_code": "none",
            "message": f"Started Game #{next_num}. X to move.",
            "game_number": next_num,
        }, next_state, None

    if action == "reset_scores":
        next_state = fresh_state()
        return {
            "ok": True,
            "error_code": "none",
            "message": "Board and scores reset to Game #1.",
        }, next_state, None

    return None, state, "cannot_answer"


def main() -> int:
    if len(sys.argv) > 1 and sys.argv[1] == "--emit-state":
        print(json.dumps(load_state(store_path())))
        return 0

    raw_ctx = os.environ.get("SCION_TRIGGER_CONTEXT", "").strip()
    if not raw_ctx:
        print("SCION_TRIGGER_CONTEXT is required", file=sys.stderr)
        return 2

    ctx = json.loads(raw_ctx)
    if ctx.get("v") != 1 or ctx.get("kind") != "artifact_app_request":
        print("Unsupported SCION_TRIGGER_CONTEXT payload", file=sys.stderr)
        return 2

    artifact_id = str(ctx["artifact_id"])
    request_id = str(ctx["request_id"])
    req = run_scion(["artifact", "app", "get", artifact_id, request_id, "--format", "json"])
    action = str(req.get("action") or ctx.get("action") or "")
    inp = req.get("input") if isinstance(req.get("input"), dict) else {}

    path = store_path()
    path.parent.mkdir(parents=True, exist_ok=True)
    lock_file = path.with_suffix(".lock")
    with lock_file.open("w", encoding="utf-8") as lfh:
        fcntl.flock(lfh.fileno(), fcntl.LOCK_EX)
        try:
            state = load_state(path)
            result, next_state, err_code = handle_action(state, action, inp)
            if err_code is not None:
                run_scion(
                    ["artifact", "app", "respond", artifact_id, request_id],
                    stdin_obj={"error": err_code},
                )
                return 0
            save_state(path, next_state)
        finally:
            fcntl.flock(lfh.fileno(), fcntl.LOCK_UN)

    run_scion(
        ["artifact", "app", "respond", artifact_id, request_id],
        stdin_obj={"result": result, "state": next_state},
    )
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
EOF

  chmod 0700 "$HANDLER_FILE"
  python3 -m py_compile "$HANDLER_FILE"
)
```

---

## Step 4: Publish the App, Seed Shared State, and Register the Handler

Run these commands as the owning agent, substituting `<artifact-id>` with the UUID returned by `scion artifact publish`:

```bash
# 1. Publish the extracted source/ bundle in interactive app mode
scion artifact publish "$APP_ROOT/bundle/source" \
  --entry index.html \
  --app \
  --title "Interactive Tic-Tac-Toe Board" \
  --key "interactive-board"

# Capture the returned UUID (from scion://artifact/<artifact-id>)
export ARTIFACT_ID="<artifact-id>"

# 2. Seed the Hub's shared state snapshot from the local seed file
python3 "$APP_ROOT/handler/board_handler.py" --emit-state | \
  scion artifact app state set "$ARTIFACT_ID"

# 3. Register the deterministic wildcard handler in agent-private $HOME
scion artifact app handler set "$ARTIFACT_ID" \
  --action '*' \
  --timeout 30 \
  --workdir '~' \
  -- python3 "$HOME/scion-apps/interactive-board/handler/board_handler.py"

# 4. Verify registration
scion artifact app handler list "$ARTIFACT_ID"
```

---

## Step 5: Self-Test End-to-End via Hub Dispatch (Disposable-Only)

> **Warning — Local-state-changing and disposable-only:** `scion artifact app handler test` invokes the real handler and validates the returned `state` snapshot against the app schema, but **skips the Hub state write** (`pkg/artifacts/apps.go:1849` at `af00dbbd`). Because the handler can still mutate the local backing JSON file (`$APP_ROOT/data/board.json`), running self-tests causes local backing state to diverge from Hub shared state. **Never run these test commands against live user state.** Run them only on a disposable test instance.

Validate every action through the real Hub schema validator and Conduit exec path on a disposable test instance:

```bash
# WARNING: Local-state-changing and disposable-only — skips Hub state writes,
# but mutates local $APP_ROOT/data/board.json. Never run against live user state.

# Play X at center (B2 = cell 4)
scion artifact app handler test "$ARTIFACT_ID" \
  --action make_move \
  --input '{"cell":4}' \
  --format json

# Start a new game (advances to Game #2, preserves scoreboard)
scion artifact app handler test "$ARTIFACT_ID" \
  --action new_game \
  --input '{}' \
  --format json

# Reset board and scoreboard back to Game #1
scion artifact app handler test "$ARTIFACT_ID" \
  --action reset_scores \
  --input '{}' \
  --format json

# Confirm the Hub's persisted shared state snapshot remained unchanged (self-tests skip Hub state writes)
scion artifact app state get "$ARTIFACT_ID" --format json
```

Do not share the self-tested disposable instance (its local `$APP_ROOT/data/board.json` has diverged from Hub shared state). Once self-tests pass, use a **fresh, consistently seeded instance** (Steps 1–4 without running Step 5 against it) for sharing in the target conversation.
