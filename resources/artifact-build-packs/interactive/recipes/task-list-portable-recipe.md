# Portable Owner Setup Recipe: `task-list@1.0.0`

This recipe walks an owning agent through setting up, publishing, seeding, and self-testing the `task-list@1.0.0` interactive artifact app from a fresh extraction of `task-list-1.0.0.scion-build-pack.tgz`.

- **No repo or shared-volume assumptions:** all working files, local state, and the deterministic handler live under agent-private `$HOME/scion-apps/task-list/`.
- **Zero LLM turns per click:** once registered via `scion artifact app handler set`, confirmed viewer actions execute the local Python handler directly via Conduit exec.

## Prerequisites

- The `task-list-1.0.0.scion-build-pack.tgz` archive (expected SHA-256: `8595eaf44d3feecf9c3f08c178f675c1015aa0c9cd971a3f9c2880bdfbce327e`).
- `scion` CLI authenticated as the owning agent, with `python3` (3.9+) available in the container.

---

## Step 1: Verify and Extract the Build Pack

Place or reference the downloaded archive as `PACK_TGZ` and extract it into a **fresh, agent-private** directory. The subshell uses `set -euo pipefail` so it fails fast on checksum mismatch or an existing directory without exiting your interactive shell:

```bash
export PACK_TGZ="$HOME/downloads/task-list-1.0.0.scion-build-pack.tgz"
export APP_ROOT="$HOME/scion-apps/task-list"

(
  set -euo pipefail
  umask 077

  if [ -e "$APP_ROOT" ] || [ -L "$APP_ROOT" ]; then
    echo "Refusing to reuse existing app directory: $APP_ROOT" >&2
    exit 1
  fi

  # Verify archive integrity before creating target directories or invoking tar
  printf '%s  %s\n' \
    "8595eaf44d3feecf9c3f08c178f675c1015aa0c9cd971a3f9c2880bdfbce327e" \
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
`index.html`, `app.css`, `app.js`, `scion-app.json`, `scion-app-helper.js`, `scion-optimistic-helper.js`, `scion-review.json`.

*(Optional adaptation)* To customize domain labels or categories without editing `app.js`, add a small config script setting `window.TASK_LIST_CONFIG` and load it in `source/index.html` immediately before `./app.js`.

---

## Step 2: Create Synthetic Seed Data

Write an initial local JSON backing store with synthetic seed tasks in `$APP_ROOT/data/tasks.json` (up to 12 slots, matching `scion-app.json`). This step refuses to overwrite an existing seed file:

```bash
(
  set -euo pipefail
  umask 077
  SEED_FILE="$APP_ROOT/data/tasks.json"

  if [ -e "$SEED_FILE" ] || [ -L "$SEED_FILE" ]; then
    echo "Refusing to overwrite existing seed file: $SEED_FILE" >&2
    exit 1
  fi

  set -o noclobber
  cat > "$SEED_FILE" <<'EOF'
{
  "next_id": 4,
  "tasks": [
    {"id": 1, "title": "Draft quarterly roadmap outline", "done": true},
    {"id": 2, "title": "Review onboarding checklist with team", "done": false},
    {"id": 3, "title": "Prepare release walkthrough notes", "done": false}
  ]
}
EOF
  chmod 0600 "$SEED_FILE"
)
```

---

## Step 3: Install the Deterministic Python Handler

Install the handler in agent-private storage (`$APP_ROOT/handler/task_list_handler.py`) rather than a shared workspace or volume. The handler:

1. Parses the reference-only `SCION_TRIGGER_CONTEXT` JSON (`v == 1`, `kind == "artifact_app_request"`).
2. Fetches the untrusted typed input via `scion artifact app get <artifact-id> <request-id> --format json`.
3. Applies `add_task`, `toggle_task`, `delete_task`, `clear_completed`, or `refresh_list` under an advisory file lock (`fcntl.flock`) with atomic file replacement.
4. Submits the typed `result` and full 12-slot `state` snapshot atomically via `scion artifact app respond <artifact-id> <request-id>`.

```bash
(
  set -euo pipefail
  umask 077
  HANDLER_FILE="$APP_ROOT/handler/task_list_handler.py"

  if [ -e "$HANDLER_FILE" ] || [ -L "$HANDLER_FILE" ]; then
    echo "Refusing to overwrite existing handler: $HANDLER_FILE" >&2
    exit 1
  fi

  set -o noclobber
  cat > "$HANDLER_FILE" <<'EOF'
#!/usr/bin/env python3
"""Deterministic owner handler for the task-list@1.0.0 interactive artifact app."""

from __future__ import annotations

import datetime
import fcntl
import json
import os
import pathlib
import subprocess
import sys
import tempfile

MAX_SLOTS = 12
MAX_ID = 999999
MAX_TITLE_LEN = 120
DEFAULT_STORE = pathlib.Path.home() / "scion-apps" / "task-list" / "data" / "tasks.json"
SCION_BIN = os.environ.get("SCION_BIN", "scion")


def store_path() -> pathlib.Path:
    override = os.environ.get("TASK_LIST_STORE_PATH", "").strip()
    return pathlib.Path(override) if override else DEFAULT_STORE


def utc_now() -> str:
    return datetime.datetime.now(datetime.timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")


def load_store(path: pathlib.Path) -> dict:
    if not path.exists():
        return {"next_id": 1, "tasks": []}
    with path.open("r", encoding="utf-8") as fh:
        data = json.load(fh)
    tasks = data.get("tasks", [])
    next_id = int(data.get("next_id", 1))
    return {"next_id": max(1, min(next_id, MAX_ID)), "tasks": tasks[:MAX_SLOTS]}


def save_store(path: pathlib.Path, data: dict) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    fd, tmp_name = tempfile.mkstemp(prefix=".tasks-", suffix=".json", dir=str(path.parent))
    try:
        with os.fdopen(fd, "w", encoding="utf-8") as fh:
            json.dump(data, fh, indent=2)
            fh.write("\n")
        os.replace(tmp_name, path)
    except Exception:
        if os.path.exists(tmp_name):
            os.unlink(tmp_name)
        raise


def build_state_snapshot(tasks: list) -> dict:
    trimmed = tasks[:MAX_SLOTS]
    done_count = sum(1 for item in trimmed if bool(item.get("done")))
    state = {
        "task_count": len(trimmed),
        "done_count": done_count,
        "last_updated": utc_now(),
    }
    for idx in range(1, MAX_SLOTS + 1):
        prefix = f"slot_{idx:02d}_"
        if idx <= len(trimmed):
            item = trimmed[idx - 1]
            state[prefix + "id"] = int(item["id"])
            state[prefix + "title"] = str(item["title"])[:MAX_TITLE_LEN]
            state[prefix + "done"] = bool(item.get("done", False))
        else:
            state[prefix + "id"] = 0
            state[prefix + "title"] = ""
            state[prefix + "done"] = False
    return state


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


def handle_action(store: dict, action: str, inp: dict) -> tuple[dict | None, str | None]:
    tasks = list(store["tasks"])
    next_id = int(store["next_id"])

    if action == "add_task":
        raw_title = inp.get("title", "")
        if not isinstance(raw_title, str):
            return None, "cannot_answer"
        title = raw_title.strip()[:MAX_TITLE_LEN]
        if not title or len(tasks) >= MAX_SLOTS or next_id > MAX_ID:
            return None, "cannot_answer"
        new_id = next_id
        tasks.append({"id": new_id, "title": title, "done": False})
        store["tasks"] = tasks
        store["next_id"] = min(next_id + 1, MAX_ID)
        return {
            "summary": f"Added task #{new_id}: {title}",
            "task_id": new_id,
            "total_count": len(tasks),
        }, None

    if action == "toggle_task":
        task_id = inp.get("task_id")
        if not isinstance(task_id, int) or isinstance(task_id, bool) or task_id < 1:
            return None, "cannot_answer"
        for item in tasks:
            if int(item["id"]) == task_id:
                item["done"] = not bool(item.get("done", False))
                store["tasks"] = tasks
                done_count = sum(1 for t in tasks if bool(t.get("done")))
                status_word = "done" if item["done"] else "open"
                return {
                    "summary": f"Marked task #{task_id} {status_word}.",
                    "task_id": task_id,
                    "done": item["done"],
                    "done_count": done_count,
                    "total_count": len(tasks),
                }, None
        return None, "cannot_answer"

    if action == "delete_task":
        task_id = inp.get("task_id")
        if not isinstance(task_id, int) or isinstance(task_id, bool) or task_id < 1:
            return None, "cannot_answer"
        remaining = [t for t in tasks if int(t["id"]) != task_id]
        if len(remaining) == len(tasks):
            return None, "cannot_answer"
        store["tasks"] = remaining
        return {
            "summary": f"Deleted task #{task_id}.",
            "deleted_id": task_id,
            "total_count": len(remaining),
        }, None

    if action == "clear_completed":
        remaining = [t for t in tasks if not bool(t.get("done", False))]
        removed = len(tasks) - len(remaining)
        store["tasks"] = remaining
        return {
            "summary": f"Cleared {removed} completed task(s).",
            "removed_count": removed,
            "remaining_count": len(remaining),
        }, None

    if action == "refresh_list":
        done_count = sum(1 for t in tasks if bool(t.get("done")))
        return {
            "summary": f"Refreshed list ({done_count}/{len(tasks)} done).",
            "done_count": done_count,
            "total_count": len(tasks),
        }, None

    return None, "cannot_answer"


def main() -> int:
    if len(sys.argv) > 1 and sys.argv[1] == "--emit-state":
        data = load_store(store_path())
        print(json.dumps(build_state_snapshot(data["tasks"])))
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
            store = load_store(path)
            result, err_code = handle_action(store, action, inp)
            if err_code is not None:
                run_scion(
                    ["artifact", "app", "respond", artifact_id, request_id],
                    stdin_obj={"error": err_code},
                )
                return 0
            save_store(path, store)
            state = build_state_snapshot(store["tasks"])
        finally:
            fcntl.flock(lfh.fileno(), fcntl.LOCK_UN)

    run_scion(
        ["artifact", "app", "respond", artifact_id, request_id],
        stdin_obj={"result": result, "state": state},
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
  --title "Interactive Task List" \
  --key "interactive-task-list"

# Capture the returned UUID (from scion://artifact/<artifact-id>)
export ARTIFACT_ID="<artifact-id>"

# 2. Seed the Hub's shared state snapshot from the local seed file
python3 "$APP_ROOT/handler/task_list_handler.py" --emit-state | \
  scion artifact app state set "$ARTIFACT_ID"

# 3. Register the deterministic wildcard handler in agent-private $HOME
scion artifact app handler set "$ARTIFACT_ID" \
  --action '*' \
  --timeout 30 \
  --workdir '~' \
  -- python3 "$HOME/scion-apps/task-list/handler/task_list_handler.py"

# 4. Verify registration
scion artifact app handler list "$ARTIFACT_ID"
```

---

## Step 5: Self-Test End-to-End via Hub Dispatch (Disposable-Only)

> **Warning — Local-state-changing and disposable-only:** `scion artifact app handler test` invokes the real handler and validates the returned `state` snapshot against the app schema, but **skips the Hub state write** (`pkg/artifacts/apps.go:1849` at `af00dbbd`). Because the handler can still mutate the local backing JSON file (`$APP_ROOT/data/tasks.json`), running self-tests causes local backing state to diverge from Hub shared state. **Never run these test commands against live user state.** Run them only on a disposable test instance.

Validate every action through the real Hub schema validator and Conduit exec path on a disposable test instance:

```bash
# WARNING: Local-state-changing and disposable-only — skips Hub state writes,
# but mutates local $APP_ROOT/data/tasks.json. Never run against live user state.

# Add a task
scion artifact app handler test "$ARTIFACT_ID" \
  --action add_task \
  --input '{"title":"Verify deterministic handler"}' \
  --format json

# Toggle the newly added task (#4)
scion artifact app handler test "$ARTIFACT_ID" \
  --action toggle_task \
  --input '{"task_id":4}' \
  --format json

# Delete task #2
scion artifact app handler test "$ARTIFACT_ID" \
  --action delete_task \
  --input '{"task_id":2}' \
  --format json

# Clear completed tasks (#1 and #4)
scion artifact app handler test "$ARTIFACT_ID" \
  --action clear_completed \
  --input '{}' \
  --format json

# Confirm the Hub's persisted shared state snapshot remained unchanged (self-tests skip Hub state writes)
scion artifact app state get "$ARTIFACT_ID" --format json
```

Do not share the self-tested disposable instance (its local `$APP_ROOT/data/tasks.json` has diverged from Hub shared state). Once self-tests pass, use a **fresh, consistently seeded instance** (Steps 1–4 without running Step 5 against it) for sharing in the target conversation.
