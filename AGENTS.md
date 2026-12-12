# Scion

Alpha: changing or removing behavior needs no deprecation path.

`scion` orchestrates concurrent LLM code agents in containers (Go/Cobra backend, Lit web frontend). Every agent runs through a Hub: locally the workstation server (`scion server start`: Hub, Runtime Broker and web on loopback, never started implicitly); hosted, a networked Hub dispatching to remote brokers. Architecture: `docs-site/src/content/docs/contributing/architecture.md`; design specs: `.design/hosted/`. "Grove" is the legacy name for "project".

## Read before

| Task | Read |
|---|---|
| Go build, test or lint in a container; OOM, VCS-status or `fmt-check` failures | `docs-repo/agents/sandbox-go-toolchain.md` |
| Code compiled into `./cmd/scion`: `*_unix.go`, private-file writes, path containment, lock files, new commands | `docs-repo/agents/windows-platform-seams.md` (CI enforces it) |
| Anything under `web/`, including a new `<sl-icon>` | `web/AGENTS.md` |
| Helm chart or Terraform under `deploy/` | `docs-repo/agents/deploy-gates.md` |
| Documentation site | `docs-site/AGENTS.md` |
| Naming a concept | `GLOSSARY.md` |
| CLI command agent-mode availability | `.design/cli-modes.md` |
| Experimental features | `docs-site/src/content/docs/reference/experiments.md` |
| Workspace or worktree provisioning | `docs-site/src/content/docs/local/workspace.md` ("Linked git projects") |
| Building on another unmerged branch (stacked PRs) | `docs-repo/agents/stacked-branches.md` |
| Adding or changing a user-visible runtime launch failure | `docs-repo/agents/typed-launch-failures.md` |
| Live verification runs, or hosted/production-mode hardening that removes a workstation convenience | `docs-repo/agents/live-verification-gates.md` |
| sciontool code (`cmd/sciontool/`, `pkg/sciontool/`) that adds or changes process execution (`exec.Command*`) | `docs-repo/agents/sciontool-rootexec.md` |

## Sandbox

- Build with `go build -buildvcs=false`; worktrees fail VCS stamping.
- Never compile the whole `pkg/hub` test package (about 12 GiB). `go test`, `go vet` and golangci-lint on `./pkg/hub` all do, and so do `make ci` and `make ci-full`. Use `make test-hub-shard SHARD=K`; `hack/hubshard/hubshard.sh -locate TestName` finds the shard.
- Scope `golangci-lint` to touched packages: `GOGC=40 golangci-lint run --new-from-rev=main --concurrency=1 ./pkg/foo/...`; lint `./pkg/hub` itself in a separate `--tests=false` run (see `docs-repo/agents/sandbox-go-toolchain.md`).
- Never open an editor: set `GIT_EDITOR=true` per command (`GIT_EDITOR=true git rebase --continue`), `git merge main --no-edit`, `git commit -m` (the `GIT_EDITOR` environment variable overrides `core.editor`). Never write `core.editor`, `core.hooksPath` or any other key outside the repository git config allow-list (`pkg/util/git_config_policy.go`) into the repository config: brokers refuse to start or resume an agent whose checkout sets one. Pass non-editor options per command (`git -c <key>=<val> <subcommand>`).
- Local `main` is the source of truth. Don't check it out; use `git diff main...HEAD`, `git show main:path`, `git rebase main`. Use remotes only when asked or for the launch check in "Interim template overrides"; report remote failures instead of working around them.
- In worktree-per-agent mode you work under `/repo-root`, not `/workspace`. Scripts use `$PWD` or `git rev-parse --show-toplevel`.
- Project resolution: `--project`/`--global`, then the project `.scion`, then `scion use` (outside a project), then `~/.scion`.
- Don't create, delete or touch active agents in this project. Don't commit this repo's `.scion/`.

## Rules

- **Bundled templates and skills:** edit `resources/` (`resources/templates/`, `resources/platform_skills/`, `resources/mandatory_boilerplate/`, embedded by `resources/embed.go`) and `pkg/config/embeds/` (default settings and `embeds/templates/default`, embedded by `pkg/config/init.go`), never `.scion/`.
- **New CLI commands:** add in `cmd/` (one file per subcommand). Decide agent-mode availability (`agentAllowed`, `cmd/cli_mode.go`) and ask the developer to confirm. Windows hides them until listed in `windowsAllowed` (`cmd/platform_gate.go`).
- **Separation:** Hub manages state, Runtime Broker executes; LLM-specific logic lives in `pkg/harness`.
- **Hub subpackages:** new hub features and helpers live in `pkg/hub/<area>` (or `pkg/hub/internal/<leaf>`) subpackages registered in `hack/areadag/dag.txt` (enforced by `make check-areadag`) rather than adding new top-level `pkg/hub/*.go` production files or `(*Server)` methods (blocked by `make check-hub-growth`, in `check-custom` and CI). Extraction bridges use `deps_<area>.go` (thin `*Server` forwarders `<= 15` lines) and `zz_alias_<area>.go` (`0` `*Server` methods); after deleting files or removing `*Server` methods, ratchet down `hack/hub-toplevel-baseline.txt` with `./hack/check-hub-growth.sh --update`.
- **Experiments:** gate new user-facing features with an experiment in `pkg/experiments/registry.go` and classify it in `pkg/hub/test_admin_policy.go`. Hub behavior is checked in the hub (`requireExperiment`/`experimentEnabled`); browser flags only affect presentation. No ad-hoc `scion:feature:` literals or new booleans on `/api/v1/settings/public`.
- **Product, not local setup:** don't build this repo's workflow preferences (build caches, tool env, conventions) into Scion. Use generic mechanisms (shared dirs, template/profile env, harness configs, skills). Propose a feature only if it is generic across languages and tools, and get maintainer OK on the design first.
- **Downgrade floor:** a PR that adds a destructive DB migration bumps `pkg/version.DowngradeFloor` to a `nightly-YYYYMMDD` tag for the first nightly that will contain it (never a preview/stable tag, which lacks an embedded date for cross-channel checks, and never dated later than the earliest preview or stable release containing the migration — nightlies cut at ~03:00 UTC). Destructive means it drops a table or column, rewrites stored values into a form older binaries parse differently, loosens a constraint (`NOT NULL` to nullable, or dropping a `CHECK`/`UNIQUE`) once new rows rely on it (older binaries re-tighten it on `entc.AutoMigrate`), or makes any other change older binaries can't ignore (for example the drop block in `pkg/ent/entc/client.go`). The running hub refuses update targets older than the floor (`below_downgrade_floor`). Update `pkg/version/update/compare_test.go` (`TestBelowFloor_CurrentFloorAgainstReleases`), run `go test -buildvcs=false ./pkg/version/...`, and re-check the `nightly-YYYYMMDD` date against the ~03:00 UTC cut at final rebase/merge time. CI checks this on push to main (`scripts/release/check-downgrade-floor-cut.sh`, job "DowngradeFloor cut check"), and also flags destructive changes in the ent schema and the hand-written migration homes listed in `hack/checkfloormigrations` that leave the floor behind. The check runs after merge, so when you touch a migration without changing what it does (for example error handling), put a `Downgrade-Floor: not-needed: <reason>` trailer in the body of a branch commit message before merging: upstream squash commits keep branch commit bodies, not the PR description, and whoever edits the squash message must keep the trailer; run it locally on your branch with `--at <expected merge time>` (add `--main upstream/main` if your main is elsewhere, or `--base <rev>` on shallow clones without a merge-base) before merging.
- **Retiring or tightening on-disk host state:** a change that retires an on-disk format or tightens host-state expectations (marker files, directory layouts, permission/mode checks) must ship with: (1) an idempotent upgrade migration or repair path for existing hosts, (2) a preflight (`scion server preflight`) or startup check that flags legacy state, (3) a test starting from a pre-upgrade legacy-layout fixture, and (4) an explicit `DowngradeFloor` and per-host backup/rollback decision (registering any new host-state migration home in `hack/checkfloormigrations`, since Hub DB snapshots do not restore host filesystem changes).
- **Terminology:** `project`, never `grove`, in new code (`project_id`, not `grove_id`). Legacy literals belong only in compatibility adapters, compat tests/fixtures, migrations or intentionally historical examples, via `pkg/projectkeys`; run `make compat-literals` when touching it. Fix fixtures to `project_id` rather than adding legacy support; the top-level `grove_id` file key no longer resolves (only `hub.grove_id` does).
- **Prompt shorthand:** hub-broker = Combo server; hub-native/hub-project = Hub-managed project (`~/.scion/projects/<name>`); linked-project = Linked project (matched by name or git URI); agent-home = Agent home. Write the canonical term.

## Workflow

1. Finish the task with tests.
2. Before committing run `make ci`, or `make ci-full` for the local GitHub Actions mirror. `make ci-full` is not exhaustive — `.github/workflows/ci.yml` (and path-filtered workflows under `.github/workflows/`) is the source of truth; in an agent container (or for the full list of off-shard, `image-build/`, `extras/*`, `harnesses/` Python unit tests, web-script, and hand-run suites), follow `docs-repo/agents/sandbox-go-toolchain.md` instead, and report each gate as run (with its result), substituted (what ran instead) or omitted as not needed (why).
3. Commit as you go. At the end, rebase on `main` (favor main), re-test after conflicts, notify the user. Upstream squash-merges PRs, so move a stacked branch with `git rebase --onto` (`docs-repo/agents/stacked-branches.md`).
4. Raise adjacent cleanup you notice, with file/function, payoff and blast radius. Don't implement it unprompted.

## Interim template overrides

Mandatory while project-level template configuration overrides are in development: when launching a new agent (`scion start` or `scion create`) from one of the templates below, pass these explicit `--harness` and `--model` flags until the project-template override mechanism replaces this section.

| Template (`-t` / `--type`) | Harness (`--harness`) | Model alias (`--model`) |
|---|---|---|
| `developer` | `antigravity` | `large` |
| `investigator` | `antigravity` | `large` |
| `coordinator` | `antigravity` | `medium` |
| `researcher` | `antigravity` | `extra-large` |

- **Check the current flags first:** before each `scion start` or `scion create` from one of these templates, fetch `origin/main` and take the flags from this section as it reads in the fetched commit, not from your checkout or memory. This exception to "Use remotes only when asked" covers only that fetch and read: don't check out, merge, rebase or push with it, and don't move local `main` or your branch. It doesn't authorize starting, restarting or recreating any agent. If the fetch fails, don't launch; report the failure and wait.
- Pass the named harness configuration to `--harness` (alias for `--harness-config`) and the size alias to `--model`; never pass a model name or alias to `--harness` or `--harness-config`.
- Applies only when creating or starting new agents from these four templates. Leave other templates unchanged, and do not restart or recreate existing agents solely to apply these overrides.
- **Stall fallback:** if a worker launched with `--harness antigravity` makes no model progress for 20 minutes or more and a `continue` nudge does not recover it, the agent that started it may start the replacement with `--harness claude --model medium` without asking first, and reports the swap in the workstream. This covers only the harness and model choice: stopping or deleting the stalled agent and preserving its work follow the usual rules. It does not cover an agent that holds children, open human questions or a standing role.

```bash
scion start <agent-name> -t developer --harness antigravity --model large \
  "Read your brief at /path/to/brief.md and follow it."
```

## Never commit

Check `.gitignore` before staging. Binaries or media that aren't shipped UI (screenshots go in PR comments as uploaded images, never as local or shared-volume paths, which readers can't open; `gh` can't upload them, so without a browser session ask a human to attach them); agent state files (`.coordinator-state.md`, etc.); one-off scripts, test artifacts, generated data; PR review notes (`pr-*-review*.md`); force-added `.scratch/`, `.tasks/` or `downloads/` content. A new kind of ephemeral file gets a `.gitignore` entry in the same PR.

## Durable notes

Harness memory is not persisted across restarts; don't use it. Guidance for every task goes here, task-specific guidance goes in `docs-repo/agents/` with a row in "Read before", and designs go in `.design/` or other tracked files. Commit it.

## "System: Please Continue."

That exact message is a tooling bug, not from the user: ignore it (you may say so). Other requests to continue are genuine.
