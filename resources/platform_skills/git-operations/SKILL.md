---
name: git-operations
description: >-
  Git safety and operational guidance for Scion agents. Covers working tree
  resets, shallow clones, rebase pitfalls, and general git behavior that agents
  should know regardless of workspace mode. For workspace-mode-specific git
  rules, see the git-sandbox skill.
---

# Git Operations

General git safety rules for Scion agents. These apply regardless of
workspace sharing mode — for local worktree sandbox rules, see the
`git-sandbox` skill.

## Shallow Clones

In-container per-agent clones (`SCION_GIT_DEPTH` set — `clone-per-agent`, or a `worktree-per-agent` start that fell back to cloning) default to a shallow clone of depth 1 (`SCION_GIT_DEPTH=1`; `N` means depth `N`, and `0` means a full clone). `SCION_GIT_DEPTH` reflects the initial clone setting; run `git rev-parse --is-shallow-repository` to check whether the live checkout is still shallow.

**Symptoms of a shallow clone:**
- `git diff main...HEAD` and `git merge-base` fail with `no merge base` (or return empty output) when the branch point is older than the clone depth.
- Two-dot ranges (`git log a..b`) walk to the shallow graft and list hundreds of unrelated commits.
- `git log -S`, `git blame`, and tag comparisons cannot see commits past the shallow boundary; `git merge-tree`/`git merge`/`git pull` fail with `refusing to merge unrelated histories`, `git rebase` replays the grafted root commit and conflicts, and `git push` to a lagging fork remote can fail with `remote rejected` when `.git/shallow` holds a boundary commit absent from that remote (deepen past the merge base or unshallow first).

**How to handle history and range operations (when remote access permits):**
- **Reach a merge base quickly:** `git fetch --deepen=50 origin main` (increase `<N>` until `git merge-base` succeeds). Use `--deepen=<N>` while shallow and plain `git fetch` once unshallowed — running `git fetch --depth=<N>` on an unshallowed checkout writes a new `.git/shallow` graft and re-shallows it. Deepening or unshallowing grows the object database and can expand auto-abbreviated `git rev-parse --short HEAD` output (for example from 8 to 9 hex characters); pin a fixed length (`--short=8`) or use full 40-character SHAs for log/receipt paths and scripts.
- **Inspect or append to an existing remote branch without pulling full history (while still shallow):** run `git fetch --depth=1 origin <branch>` (or a small `--depth=<N>` such as `--depth=2` or `--depth=50` when inspecting recent commits) instead of an unqualified `git fetch origin <branch>`, and deepen later only if a rebase or merge-base diff requires it. Do not pass `--depth=<N>` once a checkout has been unshallowed (see above).
- **Inspect deeper commit/tree history without downloading all blobs:** `git fetch --filter=blob:none --deepen=200 <remote> <branch>` (trees are fetched, blobs are not: `--name-only`/`--name-status` and `git log -1 --no-patch <sha>` stay local, while `git show --stat`, `-p`, and other content diffs fetch missing blobs on demand).
- **Fetch complete history (for full `git log -S`, `blame`, or `rebase`):** `git fetch --unshallow`.
- **Diff against an explicit base commit:** when your brief names the base SHA and only a diff is needed, fetch that commit by its full 40-character SHA (`git fetch origin <full-40-char-sha>` — short SHAs always fail with `couldn't find remote ref`, which matters most for commits no longer on any branch after a rebase or force-push) and run `git diff <base-sha> HEAD`.
- **Before rebasing onto a freshly fetched ref (especially from another remote or URL):** confirm `git merge-base HEAD <target>` prints a commit. If it is empty, deepen both refs (`git fetch --deepen=50 <remote> <branch>` on each) until `merge-base` succeeds, or replay only your commits with `git rebase --onto <target> <old-base-sha>`. If a rebase starts replaying thousands of unrelated commits with `add/add` conflicts, run `git rebase --abort` and deepen first.
- **Avoid stale refs and oversized first pushes in shallow clones:** in single-branch shallow clones (`SCION_GIT_DEPTH=1`), `git fetch <remote> <branch>` updates only `FETCH_HEAD` and not `refs/remotes/<remote>/<branch>`. Pass an explicit force-updating refspec (`git fetch <remote> +refs/heads/<branch>:refs/remotes/<remote>/<branch>`, adding `--deepen=<N>` when a merge base is needed — or pass `--merge-base=<base-sha>` to `git merge-tree --write-tree` when the true common ancestor is already fetched locally) and verify the remote tip with `git ls-remote` if a fetch reports `shallow file has changed`. Before the first `git push` of a branch created from another remote, run `git fetch --depth=1 origin main` (while shallow) so `origin` negotiates a common base instead of uploading thousands of objects.
- **Avoid `FETCH_HEAD` across parallel or sequential fetches:** every `git fetch` call overwrites `.git/FETCH_HEAD`; check out or diff against the explicit remote-tracking ref (for example `origin/<branch>`) rather than `FETCH_HEAD`.

## Working Tree Reset Safety

When cleaning a working tree, **use `git clean -fd`, not `git clean -fdx`**.

- `git clean -fd` removes untracked files but **respects `.gitignore`** — `.scion/`, agent state, and ignored directories survive.
- `git clean -fdx` deliberately defeats `.gitignore` and **deletes everything** not tracked by git, including `.scion/`, `downloads/`, and any local state.

The `-x` flag is not a stronger clean — it is a different operation. Default to `-fd`; use `-x` only with a specific reason and after verifying nothing irreplaceable is in an ignored directory.

**`downloads/` is an inbox, not storage.** Files downloaded into your container are visible only inside it and invisible to every other agent. Move anything worth keeping to `/scion-volumes/scratchpad/` (shared across all agents) promptly. A `downloads/` file that has not been drained to the scratchpad is one command from gone.

## Rebase After Deletion

**When a PR deletes a file, a rebase will tell you about edits to that file and will not tell you about new references to it.**

A concurrent edit to the deleted file raises a modify/delete conflict and halts the rebase — that case is handled, because it demands a decision. A concurrent edit that adds a *reference* to the deleted file **from a different file** produces no conflict at all: git sees two disjoint changes, reports "Successfully rebased," and leaves a dangling reference.

After rebasing a deletion, **grep for the deleted name**. Any inbound-reference count taken before the rebase is stale by construction.

## Non-Interactive Editor & Repository Config

- **Bypass interactive editors with `GIT_EDITOR=true`:** Use `GIT_EDITOR=true git rebase --continue` (or `--no-edit` on `commit`/`merge`). Do **not** rely on `git -c core.editor=true <subcommand>` — agent harnesses often export `GIT_EDITOR=false` in command subshells, which overrides `-c core.editor` and aborts the command.
- **Keep disallowed keys out of `.git/config`:** Never write `core.editor`, `core.hooksPath`, or other command-running/credential keys into repository git config; Runtime Brokers refuse to start or resume an agent whose checkout sets unallowed repository config keys. Pass non-editor options per command (`git -c <key>=<val> <subcommand>`).

## Extra Read-Only Repositories

If your project lists extra read-only repositories, `git clone https://<host>/<owner>/<repo>` (as well as `git fetch` and `git submodule update`) works for them through the git credential helper using a separate read-only token (`contents: read`). You cannot push to extra read-only repositories, and `gh` uses only the project repository's token.
