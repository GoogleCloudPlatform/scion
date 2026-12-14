# Release Process

Scion publishes releases through three channels. Each channel has an immutable tag for a
specific build and a long-lived branch that moves to the latest release in that channel.

| Channel | Intended use | Version example | Tracking branch |
|---------|--------------|-----------------|-----------------|
| Nightly | Bleeding-edge builds from `main` | `nightly-20260916` | `nightly` |
| Preview | Pre-release validation before stable promotion | `v0.3.0-preview.1` | `preview` |
| Stable | Production-ready releases | `v1.0.0` | `stable` |

Users select a channel by installing a release artifact whose tag belongs to that channel.
Automated consumers can follow the corresponding long-lived branch or read the channel entry
in [`LATEST.json`](../LATEST.json). Update checks remain within the installed version's channel:
stable versions check stable, preview and release-candidate versions check preview, and nightly
versions check nightly.

## Release channels

### Nightly

Nightly releases expose the latest changes on `main` for early testing.

- The nightly workflow runs daily at 03:00 UTC (7:00 PM Pacific the previous evening) and can
  also be started manually.
- Tags use `nightly-YYYYMMDD`, such as `nightly-20260916`.
- A tag is created only when `main` has commits newer than the most recent nightly tag. If the
  current day's tag already exists, the workflow does not create another one.
- The `nightly` branch is force-updated by CI to the commit for the latest nightly build.
- Nightly GitHub releases and their tags are deleted after 14 days.

Nightly releases receive the same multi-architecture build outputs as tagged preview and stable
releases, but they have not passed the preview stabilization process.

### Preview

Preview releases are pre-release builds used to validate a prospective stable release. They are
built from a `release/vX.Y` branch rather than directly from a moving `main` branch.

- Tags use `vX.Y.Z-preview.N`, such as `v0.3.0-preview.1`.
- Every Friday, CI fast-forwards the release branch to the most recent nightly that passed CI and
  tags the next preview there (see [Weekly preview workflow](#weekly-preview-workflow)). `N` goes
  up each week until the line is promoted to stable.
- During a freeze before stable, fixes are cherry-picked to the release branch and previews are
  tagged by hand with `bump-preview.sh`.
- Release-candidate tags use `vX.Y.Z-rc.N` and are treated as preview-channel releases.
- GitHub marks preview and release-candidate releases as pre-releases.
- The `preview` branch is force-updated by CI to the commit for the latest preview or release
  candidate.

### Stable

Stable releases are production-ready builds promoted from a tested preview.

- Tags use `vX.Y.Z`, such as `v1.0.0`.
- Promotion removes the `-preview.N` suffix from the latest preview tag and creates the stable
  tag on the same commit.
- The `stable` branch is force-updated by CI to the commit for the latest stable release.

## Branch taxonomy

| Branch | Purpose | Lifetime |
|--------|---------|----------|
| `main` | Development branch | Permanent |
| `release/vX.Y` | Release line for version X.Y; rolled forward to a nightly each week | Until the release is end-of-life |
| `preview` | Points to the latest preview-channel release | Permanent; auto-updated by CI |
| `stable` | Points to the latest stable release | Permanent; auto-updated by CI |
| `nightly` | Points to the latest nightly build | Permanent; auto-updated by CI |

The channel branches are moving references for consumers and automation. Release tags are the
immutable identifiers for published builds.

## Release lifecycle

1. Develop and merge changes on `main`. Nightlies are tagged from `main` every day.
2. Cut a new release line from `main` with `cut-preview.sh`. This creates the next
   `release/vX.Y` branch and its first `vX.Y.0-preview.1` tag.
3. Every Friday, when a newer nightly that passed CI exists, the weekly preview workflow
   fast-forwards `release/vX.Y` to the most recent one and tags the next `vX.Y.0-preview.N`
   (otherwise it tags nothing). The release branch is not frozen when it is cut; it follows `main`
   one tested nightly at a time.
4. To stabilize before stable, freeze the line: land fixes on `main` and cherry-pick them to the
   release branch. A cherry-pick makes the branch diverge from `main`, so the weekly workflow
   stops fast-forwarding it and fails loudly instead. During the freeze, tag each candidate with
   `bump-preview.sh`.
5. Once the latest preview is approved, promote it to stable with `promote-stable.sh`. Promotion
   tags the exact tested release-branch commit without a pre-release suffix and, in the same
   atomic push, creates the next `release/vX.(Y+1)` branch. The weekly preview workflow then tags
   `vX.(Y+1).0-preview.1` on it once a newer nightly passes CI (see
   [Promote a preview to stable](#promote-a-preview-to-stable)).

## Operator runbook

Run release scripts from the repository root with an `origin` remote that points to the release
repository. Each script fetches the latest remote branches and tags, prints the operation it will
perform, and requests confirmation before creating or pushing a tag. Use `--dry-run` to inspect
the selected branch, version, tag, and commit without creating or pushing release refs.

### Cut a new preview

```bash
./scripts/release/cut-preview.sh [--dry-run]
```

[`cut-preview.sh`](../scripts/release/cut-preview.sh) must be run while `main` is checked out. It:

1. Fetches branches and tags from `origin`.
2. Finds the highest `release/vX.Y` remote branch and selects the next minor version. If no
   release branch exists, the initial version is `v0.3`.
3. Creates `release/vX.Y` from the current `main` HEAD.
4. Creates `vX.Y.0-preview.1` at that commit.
5. Pushes the branch and tag to `origin`. The tag push starts the release build workflow.

### Weekly preview roll-forward

The [weekly preview workflow](#weekly-preview-workflow) normally runs on its own. To run it by
hand, for example to release a specific nightly:

```bash
gh workflow run build-preview-weekly.yml -R GoogleCloudPlatform/scion
gh workflow run build-preview-weekly.yml -R GoogleCloudPlatform/scion -f nightly_tag=nightly-20261022
```

A `nightly_tag` must match `nightly-YYYYMMDD` and exist. It skips the CI guard, but the
fast-forward and tag rules still apply. The run summary records which nightly was picked and why.

To preview the selection locally without changing anything, fetch first and then run the
read-only selection script:

```bash
git fetch origin --tags '+refs/heads/release/*:refs/remotes/origin/release/*'
./scripts/release/select-weekly-preview.sh [--nightly-tag nightly-YYYYMMDD] [--skip-ci-check]
```

The script uses `gh api` for the CI lookup. Its tests run with
`./scripts/release/test-select-weekly-preview.sh`.

### Bump an existing preview

```bash
./scripts/release/bump-preview.sh [--dry-run] [release-branch]
```

[`bump-preview.sh`](../scripts/release/bump-preview.sh) accepts a branch such as
`release/v0.3`. If the branch is omitted, it selects the highest versioned release branch on
`origin`. It:

1. Fetches branches and tags, then checks out and pulls the selected release branch.
2. Finds the highest `vX.Y.Z-preview.N` tag for that release line.
3. Increments `N` and tags the release branch HEAD.
4. Pushes the new tag to `origin`, starting the release build workflow.

The script requires an existing preview tag. Use `cut-preview.sh` to create the first preview for
a release line. Use this script to tag previews during a freeze, after cherry-picks have stopped the
weekly fast-forward.

### Promote a preview to stable

```bash
./scripts/release/promote-stable.sh [--dry-run] [--no-next-branch] [release-branch]
```

[`promote-stable.sh`](../scripts/release/promote-stable.sh) also selects the highest versioned
release branch when no branch is provided. It:

1. Fetches branches and tags from `origin`.
2. Finds the highest preview tag for the selected release line.
3. Verifies that the preview tag and the remote release branch HEAD point to the same commit.
4. Removes the `-preview.N` suffix to derive the stable `vX.Y.Z` tag.
5. Verifies that the stable tag does not already exist.
6. Selects the next release branch, `release/vX.(Y+1)`, and refuses if it already exists on
   `origin`. Its base commit is:
   - the stable commit, when the newest `nightly-YYYYMMDD` tag on `origin/main` contains it (the
     normal case: the release branch was only fast-forwarded to nightlies);
   - otherwise that newest nightly (the release branch has freeze cherry-picks, or its head is
     newer than the newest nightly).

   The base is never newer than the newest nightly, so the weekly workflow can fast-forward the
   branch. If no nightly is reachable from `origin/main`, the script refuses.
7. Shows the stable tag and commit, and the next branch with its base commit and the rule that
   chose it, then asks for confirmation.
8. Creates the stable tag and pushes it together with the next branch in one
   `git push --atomic`: either both refs are created on `origin` or neither is. The branch push
   carries an empty lease, so it is refused if the branch appeared on `origin` after step 6.

No preview tag is created for the next line. The weekly preview workflow only takes a nightly
that the branch does not already contain, so `vX.(Y+1).0-preview.1` is tagged on the first run
after a nightly newer than the base commit has passed CI. To get it sooner, either:

- dispatch the [weekly preview workflow](#weekly-preview-roll-forward) by hand. This tags
  `vX.(Y+1).0-preview.1` at once only when a nightly on `main` is newer than the base commit,
  which is the case when the stable commit is older than the newest nightly. When the base is the
  newest nightly (the stable commit is that nightly, or the second base rule applied), a dispatch
  tags nothing until the next nightly passes CI. The script prints which case applies after the
  promotion; or
- promote with `--no-next-branch` (only the stable tag is pushed), then run `cut-preview.sh`,
  which cuts `release/vX.(Y+1)` and its first preview from `main` HEAD.

A major-version bump (for example `v0.x` to `v1.0`) uses `--no-next-branch`; then cut the new
line by hand.

Do not run `cut-preview.sh` after a promotion that created the next branch: it always cuts the
line after the highest existing branch, so it would create `release/vX.(Y+2)`.

`--dry-run` prints both refs and pushes nothing. Its tests run with
`./scripts/release/test-promote-stable.sh`.

The commit equality check prevents promotion when fixes on the release branch have not yet been
published and tested as a preview. If it fails, publish another preview before promoting.

- Before promoting a preview to stable (or enabling an irreversible release setting), list every
  path that executes old/tagged workflow code (tag builds run the tagged commit's workflow) and
  every artifact the stable release requires that only preview builds produced (such as
  version-tagged container images).

### Promote checklist

Around `promote-stable.sh` for a stable release, the release manager checks:

1. **Release notes.** The doc-lead page for `vX.Y.Z` is merged before the tag is pushed (see
   [Release notes page for rc and stable tags](#release-notes-page-for-rc-and-stable-tags)). A
   stable's notes run from the previous stable, or from `v0.3.0-preview.1` when there is none (see
   [Release notes](#release-notes)).
2. **Downgrade floor.** Check `DowngradeFloor` in
   [`pkg/version/downgrade_floor.go`](../pkg/version/downgrade_floor.go) at the promoted commit. If
   it moved within the range the notes cover, say so in the notes.
3. **The tested preview.** The script tags the highest preview's exact commit and refuses if the
   release-branch head has moved past it. The Friday weekly run moves the branch and tags the next
   preview in one push when a newer CI-passed nightly exists, after which the script promotes that
   newer preview. Promote before the next weekly run, or test and promote the newer preview, and
   check the `Preview tag` line at the confirmation prompt.
4. **After the tag.** In the release run, confirm the `stable` branch moved to the tag's commit and
   the `stable` entry in [`LATEST.json`](#version-manifest) was merged to `main`. Both are best
   effort: a failed channel-branch push or `LATEST.json` merge only warns, and the `LATEST.json` job
   fails if it cannot push its branch or open its pull request. Confirm `publish-homebrew` retagged
   (or built) and verified the stable images at `ghcr.io/homebrew-scion` while leaving the
   preview-only tap formula untouched (see [Homebrew publishing](#homebrew-publishing)). Publish the
   images to the dev registry with `--channel-tag stable` (see
   [stage 2a](#publish-release-images-to-the-dev-registry-stage-2a)).
5. **The next line.** By default, `promote-stable.sh` creates `release/vX.(Y+1)` in the same atomic
   push; do not run `cut-preview.sh` afterward. If you instead promoted with `--no-next-branch` (for
   example for a major-version bump), `cut-preview.sh` cuts the next line from the local `main`
   HEAD, not from a CI-passed nightly. It fetches but does not pull, so a stale checkout would cut
   the line from old code: first update the local `main` to `origin/main`
   (`git pull --ff-only origin main`) and confirm that `git rev-parse HEAD` equals
   `git rev-parse origin/main`, confirm that this commit is green and holds no unreleasable change,
   and check the `Base commit` line at the confirmation prompt.

### Release notes page for rc and stable tags

The body of every preview, rc and stable release links to `/release-notes/<slug>/` (see
[Release notes](#release-notes)). Weekly previews get a placeholder page from doc-lead
automatically. For an rc or stable tag, the release manager does this:

1. Before pushing the tag (before running `promote-stable.sh`, or before pushing an rc tag by
   hand), ask doc-lead for that tag's release-notes page,
   `docs-site/src/content/docs/release-notes/<slug>.md`, or at least a placeholder.
2. Push the tag only once that page (or the placeholder) is merged, so the link in the release body
   resolves from the start.

### Publish release images to the dev registry (stage 2a)

After each stable release and each release on the preview channel (weekly previews, bumped
previews and release candidates), the release manager publishes that release's image set to
`us-central1-docker.pkg.dev/ptone-misc/public-docker`. The release manager agent runs this step; no
GitHub workflow does. It never runs for nightly tags. The driver lives outside the tag's tree. Run
it from a checkout of `main`, with the channel tag that matches the release (`preview` for
`vX.Y.Z-preview.N` and `vX.Y.Z-rc.N`, `stable` for `vX.Y.Z`):

```bash
# preview channel: vX.Y.Z-preview.N (or vX.Y.Z-rc.N in the same form)
bash image-build/scripts/build-release-images.sh vX.Y.Z-preview.N --channel-tag preview \
  --src-dir /tmp/release-images/vX.Y.Z-preview.N -- \
  --registry us-central1-docker.pkg.dev/ptone-misc/public-docker --builder cloud-build

# stable vX.Y.Z
bash image-build/scripts/build-release-images.sh vX.Y.Z --channel-tag stable \
  --src-dir /tmp/release-images/vX.Y.Z -- \
  --registry us-central1-docker.pkg.dev/ptone-misc/public-docker --builder cloud-build
```

- The images are tagged `:vX...` and `:<short-sha>`, and the matching channel tag (`:preview` or
  `:stable`) moves to the same digests. `:latest` in that registry is the build-from-main stream.
  This step never moves it: do not add `--also-tag latest`.
- The driver waits for the Cloud Build builds. `--build-timeout` is 4h per build by default, and
  `--wait-timeout` is 6h in total. It takes each image's digest from the builds' own results and
  requires `:vX...` to point to that digest. Every digest is verified, and each channel tag's
  current digest is recorded, before the first channel tag moves.
- If a tag move or read-back fails part-way, the run stops, lists the tags already moved, and writes
  the commands that point each of them back to its recorded digest to
  `<src-dir>/channel-recovery.XXXXXX` (the driver never runs them). No `build-manifest.json` is
  written then. Recover by re-running the same command, or by running the commands in that file
  (`gcloud artifacts docker tags add IMG@PREVIOUS_DIGEST IMG:CHANNEL`, or `tags delete` for a tag
  that did not exist), and record what happened in the published record. If several
  `channel-recovery.*` files exist, use for each tag the line from the oldest file that names it: a
  later file records, as its starting point, tags that an earlier run had already moved.
- Keep the record: copy `<src-dir>/build-manifest.json` (image, `:vX...` ref, digest, channel tag)
  to `<scratchpad>/projects/release-images/published/<vX...>.json`.
- **Known gap.** For release tags whose Cloud Build configs do not list their images (they push from
  inside a build step; only `cloudbuild-omni.yaml`, the `omni` target, lists its images, and stage
  2a builds `--target all`), the build results carry no image digests. For those tags the
  cloud-build commands above stop at "no build-result digest" and move no channel tag. That is a safe stop, not a partial publish. For
  such a tag the channel tag can only be moved by a pushed local build on a host with docker or
  podman: the same command with
  `-- --registry us-central1-docker.pkg.dev/ptone-misc/public-docker --platform all` and no
  `--builder cloud-build`.

## Version manifest

[`LATEST.json`](../LATEST.json) at the repository root records the latest release in each channel.
The release workflow updates the relevant entry after publishing a release and commits the change
to `main`. Other channel entries are left unchanged.

The canonical raw manifest URL is:

```text
https://raw.githubusercontent.com/GoogleCloudPlatform/scion/main/LATEST.json
```

The manifest has this structure:

```json
{
  "channels": {
    "stable":  { "version": "v1.0.0", "date": "...", "url": "..." },
    "preview": { "version": "v0.3.0-preview.2", "date": "...", "url": "..." },
    "nightly": { "version": "nightly-20260916", "date": "...", "url": "..." }
  }
}
```

Each channel entry contains:

| Field | Meaning |
|-------|---------|
| `version` | Latest tag in the channel |
| `date` | Release time as a UTC timestamp |
| `url` | GitHub release page for the tag |

Release-candidate tags update the `preview` entry. Before a channel has a published release, its
fields may be empty strings.

## Version checking

`scion version --check` fetches the manifest, detects the channel from the installed version, and
reports whether that channel contains a newer release. It does not move an installation from one
channel to another. Development builds that do not identify a release channel do not perform an
update comparison.

The Go package [`pkg/version/update`](../pkg/version/update/) provides `CheckForUpdate()` for
programmatic use. It supplies the same manifest retrieval, channel detection, and version
comparison used by the CLI. The hub server can use this package to provide automated update
notifications without implementing a separate release-discovery path.

## CI/CD architecture

### Tagged release workflow

[`build-release.yml`](../.github/workflows/build-release.yml) runs when a stable, preview,
release-candidate, or nightly tag is pushed. It:

1. Verifies that `pkg/version.DowngradeFloor` is not dated after the release's UTC date (see
   [Downgrade floor guard](#downgrade-floor-guard)).
2. Builds the web UI, cross-compiles Scion for all supported platforms, and builds `sciontool`
   for Linux.
3. Builds the Linux plugin binaries.
4. Packages and uploads the build artifacts.
5. Generates a `SHA256SUMS` checksums file covering every published asset.
6. Creates the GitHub release as a **draft** with every asset, and marks non-stable channels as
   pre-releases. Preview, rc and stable releases link the docs release notes page for the tag
   and list the pull requests since the previous release in the same channel (see
   [Release notes](#release-notes)).
7. Calls [`docs-snapshot.yml`](../.github/workflows/docs-snapshot.yml) to build and attach a
   versioned documentation tarball (`scion-docs-<tag>.tar.gz` and `.sha256`) to the draft
   (see [Versioned documentation snapshots](#versioned-documentation-snapshots)).
8. Publishes the release (`publish-release`; stable releases become "latest"), even if the docs
   snapshot failed, then force-updates the matching `stable`, `preview`, or `nightly` channel
   branch. See [Immutable releases](#immutable-releases).
9. After publishing, updates the corresponding channel in `LATEST.json` on `main`.
10. After publishing, for stable, release-candidate, and preview tags (skipping nightly), calls
    [`publish-homebrew.yml`](../.github/workflows/publish-homebrew.yml) (see
    [Homebrew publishing](#homebrew-publishing)), with `publish_formula` enabled only for preview
    tags.

Release-candidate tags route to the preview branch and preview manifest entry. Stable,
release-candidate, and preview tags all publish container images to `ghcr.io/homebrew-scion`; only
preview tags update the `homebrew-scion` tap formula.

### Immutable releases

The repository runs with GitHub **release immutability** (Settings > General >
Releases > Enable release immutability; an organization policy can also enable it). It applies to
every release published after it is enabled, nightlies included. Once a release is published,
its tag cannot move and its assets cannot be added, replaced or removed. A release can still be
deleted (the nightly cleanup does this), but its tag name can never be reused.

So everything a release carries is attached while it is a draft: `build-release.yml` creates the
draft with the binaries and `SHA256SUMS`, `docs-snapshot.yml` adds the docs tarball to the draft,
and only then does `publish-release` publish it. Consequences:

- If the docs snapshot fails, the release is still published, without a docs tarball, and that
  cannot be fixed afterwards. For a stable release, Pages assembly falls back to a published
  preview or release-candidate snapshot on the exact same commit SHA when one exists; otherwise the
  versioned docs site lacks that release.
- A manual `docs-snapshot.yml` run (backfill) needs a published release and works only for
  releases published before immutability was enabled.
- If a run fails after `Create Release` succeeded, rerun the failed jobs: `publish-release`
  publishes the existing draft, and does nothing for a release that is already published. If
  `Create Release` itself failed partway, delete the leftover draft before rerunning: the action
  updates an existing draft in place, and that update can drop the generated release notes.
- Release immutability is enabled (since 2026-12-07). Enable it on a new repository only once
  this draft flow is on `main` and one release (for example the next nightly) has gone through
  it. The older flow published first and attached the docs snapshot afterwards, which
  immutability refuses.
- **A tag push runs `build-release.yml` from the tagged commit, not from `main`.** A tag on a
  commit older than the draft flow (GoogleCloudPlatform/scion#6643, merged 2026-12-06) builds
  with the old flow, so its docs snapshot is refused and lost for good. This happened to
  `v0.4.0`, promoted from a 2026-12-04 preview; Pages assembly now serves the same-commit
  preview snapshot for it. Before tagging an old commit (a patch release on an old line, or a
  promotion of an old preview), check that `.github/workflows/build-release.yml` at that commit
  has the `publish-release` job; if not, cherry-pick the draft flow onto the release branch
  first. `promote-stable.sh` requires the newest preview tag to be the branch head, so cut a new
  preview there with `bump-preview.sh` before promoting.

### Downgrade floor guard

[`check-downgrade-floor.sh`](../scripts/release/check-downgrade-floor.sh) prevents cutting a
release whose `pkg/version.DowngradeFloor` is dated later than the release itself. A preview,
release-candidate, or stable release published before its own `nightly-YYYYMMDD` floor date sorts
below the floor in `pkg/version/update.BelowFloor` and is refused as a downgrade target
(`below_downgrade_floor`).

The guard runs automatically in three places:

- [`build-release.yml`](../.github/workflows/build-release.yml) runs it as a pre-flight gate before
  building binaries or publishing any GitHub release (covering manual tag pushes as well as
  workflow-dispatched cuts).
- [`build-preview-weekly.yml`](../.github/workflows/build-preview-weekly.yml) runs it against the
  selected nightly commit (`--ref <sha>`) before pushing the release branch fast-forward and
  preview tag.
- [`build-nightly.yml`](../.github/workflows/build-nightly.yml) runs it against `HEAD` before
  creating and pushing the `nightly-YYYYMMDD` tag.

For preview, release-candidate, and stable tags, the guard compares the floor date against the
current UTC date (or `--date DATE`). For `nightly-YYYYMMDD[.N]` tags, it compares against the
date embedded in the tag itself, matching `BelowFloor`'s same-channel comparison. To run a local
check or dry run before tagging:

```bash
./scripts/release/check-downgrade-floor.sh v0.4.0-preview.4
./scripts/release/check-downgrade-floor.sh --ref <sha> --date 2026-11-20T15:18Z v0.4.0-preview.3
```

Its tests run with `./scripts/release/test-check-downgrade-floor.sh` (also included in
`make check-custom`).

### Versioned documentation snapshots

The documentation site (`https://googlecloudplatform.github.io/scion/`) serves `main` at the root
`/scion/<slug>/` path alongside immutable tag snapshots under `/scion/<tag>/<slug>/`:

| Path | Content |
|------|---------|
| `/scion/<slug>/` | Latest documentation from `main` (default channel) |
| `/scion/<tag>/<slug>/` | Immutable snapshot built from `<tag>` (`DOCS_BASE=/scion/<tag>`) |
| `/scion/main/`, `/scion/stable/`, `/scion/preview/`, `/scion/nightly/` | HTML redirects to the latest `/overview/` page in each channel |
| `/scion/versions.json` | Channel and version manifest read by the header selectors and outdated-version banner |
| `/scion/release-notes/**`, `/scion/landing/` | Global pages served from `main` so links in GitHub Release bodies never 404 |

Publishing a versioned snapshot splits across two workflows because the `github-pages` environment
accepts deployments only from `refs/heads/main`:

1. **Snapshot build (`docs-snapshot.yml`):** Called by `build-release.yml` while the GitHub
   release is still a draft (or dispatched manually for an already published release; see
   [Immutable releases](#immutable-releases)). [`build-release-snapshot.sh`](../scripts/docs/build-release-snapshot.sh)
   extracts `docs-site/` from `refs/tags/<tag>`, builds the static site with
   `DOCS_BASE=/scion/<tag> DOCS_CHANNEL=<channel> DOCS_VERSION=<tag>`, verifies with
   `verify-snapshot-links.mjs` that no unprefixed `/scion/` internal links leaked into the HTML, and
   uploads `scion-docs-<tag>.tar.gz` and `scion-docs-<tag>.tar.gz.sha256` to the tag's GitHub
   release.
2. **Pages assembly (`docs.yml`):** Triggered on pushes to `main` touching `docs-site/` or
   `scripts/docs/`, on `workflow_dispatch`, and via `workflow_run` when `Build Multi-Arch Release`,
   `Nightly Release`, `Weekly Preview Release`, or `Build Docs Snapshot` completes with a
   succeeded `Build and Upload Docs Snapshot` job. [`assemble-pages.mjs`](../docs-site/scripts/assemble-pages.mjs)
   builds `main`, downloads and verifies SHA-256 checksums and tar paths for all retained release
   snapshots, writes `/scion/versions.json` and `/scion/{main,stable,preview,nightly}/index.html`,
   and deploys the combined artifact from `main`.

**Retention policy.** `assemble-pages.mjs` retains:

- **Stable:** all non-draft `vX.Y.Z` releases that carry snapshot assets. If a published `vX.Y.Z`
  release lacks its own snapshot assets (for example, an immutable release whose snapshot upload
  failed or that predated the draft-then-publish flow), `assemble-pages.mjs` falls back to a
  published `vX.Y.Z-preview.N` or `vX.Y.Z-rc.N` release on the exact same commit SHA that carries
  verified snapshot assets: it extracts that snapshot at `/scion/<preview-tag>/` with the same
  SHA-256 and tar safety checks, lists `vX.Y.Z` under Stable in `/scion/versions.json` pointing to
  `/scion/<preview-tag>`, and writes redirects at `/scion/stable/` and `/scion/vX.Y.Z/`. The
  promoted preview is still pruned from the Preview channel. If no preview or release-candidate
  snapshot exists for that exact commit SHA, the stable release is omitted rather than matched to an
  unrelated commit.
- **Preview:** the single most recent active `vX.Y.Z-preview.N` or `vX.Y.Z-rc.N` release overall,
  across all unreleased lines (`maxActivePreviews = 1`). Pre-releases are pruned automatically once
  their target `vX.Y.Z` is promoted to `stable` (or when a `.0` preview line is superseded by a stable
  release on the same or higher minor line), even if the older stable release predates docs snapshots.
- **Nightly:** `nightly-YYYYMMDD` releases from the last 14 days (matching nightly release cleanup).

**Backfilling or rerunning snapshots.** `assemble-pages.mjs` fails closed if a retained release's
tarball and `.sha256` checksum do not match. To attach snapshots to historical releases (such as
`v0.3.0` and `v0.4.0-preview.2`) or, for releases published before [release immutability](#immutable-releases) was enabled,
repair an interrupted asset upload, dispatch
`docs-snapshot.yml` from `main` with one or more space- or comma-separated tags:

```bash
gh workflow run docs-snapshot.yml -R GoogleCloudPlatform/scion \
  -f tags="v0.3.0 v0.4.0-preview.2"
```

For tags created before native docs versioning landed,
[`prepare-legacy-snapshot.mjs`](../docs-site/scripts/prepare-legacy-snapshot.mjs) automatically
overlays the current versioning UI and Sätteri link-rewriter shell onto the extracted tag while
preserving that tag's own Markdown content, sidebar, and redirects. To test a snapshot build
locally:

```bash
./scripts/docs/build-release-snapshot.sh --tag v0.3.0 --out-dir /tmp/scion-docs-out
```

### Nightly scheduling workflow

[`build-nightly.yml`](../.github/workflows/build-nightly.yml) runs on a daily 03:00 UTC schedule
(7:00 PM Pacific the previous evening) or by manual dispatch. It compares `main` with the latest
nightly tag, verifies `pkg/version.DowngradeFloor` is not dated after the new tag
([Downgrade floor guard](#downgrade-floor-guard)), and pushes a new dated tag only when new
commits exist. That tag starts `build-release.yml`, which builds and publishes the nightly
release. After creating a new nightly tag, the workflow deletes nightly GitHub releases and tags
older than 14 days.

GitHub cron schedules are UTC-only, so the nightly and weekly preview schedules are adjusted by
hand at each daylight saving change to keep 7:00 PM and 7:00 AM Pacific. The 03:00 and 15:00 UTC
times are for Pacific standard time; when daylight saving starts in March, revert the crons to
02:00 and 14:00 UTC.

### Weekly preview workflow

[`build-preview-weekly.yml`](../.github/workflows/build-preview-weekly.yml) runs every Friday at
15:00 UTC (7:00 AM Pacific), after that day's nightly, or by manual dispatch with an optional
`nightly_tag` input. The selection logic lives in
[`select-weekly-preview.sh`](../scripts/release/select-weekly-preview.sh). The workflow:

1. Picks the highest `release/vX.Y` branch, comparing versions numerically. It fails if none
   exists.
2. Picks a nightly. Without `nightly_tag`, it starts at the newest nightly tag that the release
   branch does not already contain. **CI guard:** it reads the `Build & Test` check run on that
   nightly's commit and walks back through older nightlies until it finds one whose conclusion is
   `success`. Failed, pending and missing checks are skipped. It never picks a nightly the branch
   already contains. If none of the newer nightlies passed, it logs a warning and tags nothing.
3. Skips, with "no new nightly since last preview", when the chosen commit is already on the
   release branch.
4. Fails when the release branch head is not an ancestor of the chosen commit, i.e. the branch
   has commits that are not on `main`. It never force-pushes. This is the normal state during a
   freeze; use `bump-preview.sh` until the line is promoted.
5. Computes the next tag from the highest `vX.Y.Z-preview.N` for the line: the highest patch `Z`
   first, then the highest `N` within it, both compared numerically, or `vX.Y.0-preview.1` if
   there is none. It fails if that tag exists or if that `vX.Y.Z` has already been promoted to
   stable.
6. Verifies `pkg/version.DowngradeFloor` at the chosen commit is not dated after the current UTC
   date ([Downgrade floor guard](#downgrade-floor-guard)).
7. Pushes the fast-forward of `release/vX.Y` and the new tag in one atomic push (a plain push,
   which the remote rejects unless the branch update is a fast-forward), over SSH with the
   `RELEASE_DEPLOY_KEY` deploy key ([The deploy key](#the-deploy-key)).
8. The tag push starts `build-release.yml` through its `push: tags` trigger (a tag pushed with a
   deploy key starts workflows; one pushed with `GITHUB_TOKEN` would not). The build publishes the
   pre-release, moves the `preview` branch, updates `LATEST.json` and publishes to Homebrew.

#### The deploy key

`GITHUB_TOKEN` cannot be granted the `workflows` permission, and GitHub refuses a push with it
when the branch update brings in changes under `.github/workflows/` (since the 2026-11-27 run;
the 2026-11-20 run with similar changes was accepted). A deploy key with write access is not
subject to that check, so the job pushes with one. It is scoped to this repository and is not tied
to a person. A repository admin sets it up once:

1. Generate a key pair locally: `ssh-keygen -t ed25519 -N '' -C 'scion weekly preview push' -f
   scion-release-key`.
2. Settings > Deploy keys > Add deploy key: paste `scion-release-key.pub` and tick **Allow write
   access**. (If the button is missing, the organization disables deploy keys.)
3. Settings > Environments > New environment `release`, with deployment branches **selected only:
   `main`**, before adding the secret. Add the environment secret `RELEASE_DEPLOY_KEY` with the
   contents of `scion-release-key`, never as a repository secret. Then delete both local files.

The key can push any branch or tag that rulesets allow: the `main` ruleset (pull request
required) still applies, because deploy keys do not bypass rulesets unless added as bypass actors.
If a tag ruleset limits who can create `v*` tags, add the deploy key as a bypass actor for it.
Rotate the key by adding a new one, replacing the secret, then deleting the old key. Without the
secret the workflow fails in its first step.

### Homebrew publishing

The [`homebrew-scion`](https://github.com/homebrew-scion) organization holds the tap,
[`homebrew-scion/homebrew-scion`](https://github.com/homebrew-scion/homebrew-scion), and the images
at `ghcr.io/homebrew-scion`. The tap formula (`brew install homebrew-scion/scion/scion`) follows the
preview channel only, while `ghcr.io/homebrew-scion` publishes release-tagged container images for
**stable** (`vX.Y.Z`), **release-candidate** (`vX.Y.Z-rc.N`), and **preview** (`vX.Y.Z-preview.N`)
releases (never `nightly-*`). After `build-release.yml` publishes any of those releases, its
`publish-homebrew` job calls
[`publish-homebrew.yml`](../.github/workflows/publish-homebrew.yml) (with `publish_formula: true`
for preview tags and `false` for stable and rc tags), which:

1. Checks that the tag matches `vX.Y.Z`, `vX.Y.Z-rc.N`, or `vX.Y.Z-preview.N` (no leading zeros)
   and that the `HOMEBREW_SCION_TOKEN` secret is set. Without the secret the job fails with an
   error and skips both steps below. The release itself is already published, so only the
   `Publish to Homebrew` job is red; see "Rerunning a failed publish" below.
2. Checks out the release tag. The "Verify checkout is the release tag" step fails the job unless
   `git describe --tags --exact-match` prints exactly the tag and the tree's `hack/version.sh`
   stamps exactly that tag, so built images never carry binaries that report `dev`. It then logs in
   to `ghcr.io` and publishes every image in `resolve_targets all` to `ghcr.io/homebrew-scion`:
   - **Preview tags (`vX.Y.Z-preview.N`):** runs `image-build/scripts/build-images.sh --registry
     ghcr.io/homebrew-scion --target all --tag <tag> --platform all --push`. One job builds the
     whole image chain for amd64 and arm64 (arm64 under QEMU), without a build cache. **Expect it
     to take about 1.5 to 3 hours**; the job times out after 6 hours.
   - **Stable (`vX.Y.Z`) and release-candidate (`vX.Y.Z-rc.N`) tags:** runs
     [`retag-homebrew-images.sh`](../scripts/release/retag-homebrew-images.sh) to find existing
     `vX.Y.Z-rc.N` or `vX.Y.Z-preview.N` tags pointing to the exact same commit (preferring the
     matching `vX.Y.Z` base, highest semver, and `rc` over `preview`), verifies every catalog image
     (`resolve_targets all`) exists on `ghcr.io/homebrew-scion` at that source tag, and retags each
     verified manifest digest to `:<tag>` (and creates `:<short-sha>` if missing) via
     `docker buildx imagetools create`. Retagging skips disk cleanup and QEMU and finishes in under
     a minute. If no same-commit preview/rc tag exists, or any catalog image is missing at the
     source tag, the workflow logs a notice and falls back automatically to the full multi-arch
     `build-images.sh` build above.
   - **Anonymous pull verification (both paths):** after retagging or building, verifies that every
     catalog image in `resolve_targets all` responds HTTP 200 to an anonymous GHCR manifest request
     at `:<tag>`.
3. For **preview tags only** (`is_preview == 'true'` and `publish_formula` is true), after the
   images job succeeds (or is skipped), regenerates `Formula/scion.rb` with
   [`update-homebrew-formula.sh`](../scripts/release/update-homebrew-formula.sh) and commits it to
   `homebrew-scion/homebrew-scion`. If the image build fails, the formula is not updated. Even a
   manual `workflow_dispatch` on a stable or rc tag with default `publish_formula: true` skips the
   formula job so the tap stays preview-only.

The formula installs the upstream release tarballs (`scion-{darwin,linux}-{amd64,arm64}.tar.gz`)
with the sha256 values from the release's `SHA256SUMS`; nothing is rebuilt. It installs only
`bin/scion`, runs no `post_install`, and its caveats point users to `scion server start`, which opens
the onboarding wizard on first start.

Images are tagged only with the release tag, for example
`ghcr.io/homebrew-scion/scion-claude:v0.4.0` or
`ghcr.io/homebrew-scion/scion-claude:v0.4.0-preview.6`, plus the immutable `:<short-sha>` tag that
`build-images.sh` always adds (and `retag-homebrew-images.sh` ensures is present). Publishing to
`ghcr.io/homebrew-scion` never moves `:latest` and adds no `:preview` or `:stable` channel tags.
A release build of Scion (`vX.Y.Z`, `vX.Y.Z-preview.N`, `vX.Y.Z-rc.N` or `nightly-YYYYMMDD`) pulls
the images tagged with its own version when `image_tag` is unset (the `hub.image_tag_version_default`
experiment, on by default), so Homebrew and release-tarball installs pull the matching images this
job publishes. Development builds, and an `image_tag` of `latest`, keep `:latest`, which in
`ghcr.io/homebrew-scion` is an old v0.2 image (harnesses added since have no `:latest` there at
all). The version comes from the build's version stamp only: a build of a tagged commit with local
changes counts as that release. The formula caveats name the release-tagged images.
Operators who move to a release build while their custom `image_registry` holds only `:latest`
images must opt out (`image_tag: latest`, or disable `hub.image_tag_version_default`) or push
images tagged with the release version.

**Version stamp caveat on retagged stable/rc images.** When a stable or rc tag retags the verified
manifest digests of a same-commit preview/rc build, the binaries embedded inside those container
images (such as `sciontool`) keep the source preview/rc tag's version stamp on that identical git
commit (for example, `v0.4.0-preview.6`). If the run instead falls back to a full rebuild, the
rebuilt container binaries are stamped with the stable or rc tag itself.

**The secret.** `HOMEBREW_SCION_TOKEN` is used for both the tap commit and the ghcr push. Store it
as a secret of a GitHub environment named `homebrew` in `GoogleCloudPlatform/scion`, not as a
repository secret; the three jobs of `publish-homebrew.yml` run in that environment. A repository
admin creates the environment once (Settings > Environments) and configures it so that a run from
an edited branch cannot read the secret:

- **Deployment branches and tags:** selected only, with the branch `main` (manual reruns and
  backfills) and the tag pattern `v*.*.*` (tag-push builds for stable, rc, and preview tags,
  including weekly previews). GitHub Environment rules use `fnmatch` glob syntax (not regular
  expressions); `v*.*.*` matches `vX.Y.Z`, `vX.Y.Z-rc.N`, and `vX.Y.Z-preview.N` while excluding
  `nightly-*`, and `publish-homebrew.yml`'s `gate` job enforces the strict release-tag regex. (If
  upgrading an existing environment that only allowed `v*-preview.*`, a repository admin must
  update or add tag rules, for example replacing `v*-preview.*` with `v*.*.*`, before stable or rc
  tag pushes can read `HOMEBREW_SCION_TOKEN`.)
- **Tags:** limit who can create `v*` tags with a tag ruleset, because any matching pushed release
  tag can reach the environment.
- **Order:** add these rules before adding the secret. A run that references an environment that
  does not exist yet creates it without any rules.
- **Environment secret only:** jobs in an environment also see repository secrets, so a
  `HOMEBREW_SCION_TOKEN` repository secret would bypass the branch and tag rules. Never add it at
  repository level.
- **Callers pass the secret:** a reusable workflow sees an environment secret only when its caller
  passes that secret, at every level of nesting. `build-release.yml` calls `publish-homebrew.yml`,
  passing `HOMEBREW_SCION_TOKEN` by name (declared under `on.workflow_call.secrets`; the
  environment's value takes precedence; `publish-homebrew.yml` marks it required). Weekly previews
  and stable/rc tag promotions start `build-release.yml` from the tag push, so there is no caller
  above it today. A new caller on the stable, rc, or preview path must pass it too. A direct caller
  of `publish-homebrew.yml` that omits it fails before any job starts. A caller higher up the chain
  that omits it passes an empty value, and the gate job fails. Pass it by name rather than with
  `secrets: inherit`, which the GitHub Actions scan flags. A manual run of `publish-homebrew.yml`
  from `main` is not nested, so it always sees the secret.
- **Required reviewers (optional):** GitHub applies them to every run that uses the environment,
  not only to manual dispatches, so each of the three jobs then waits for approval, including on
  the scheduled weekly run.

GitHub Packages accepts only a classic personal access token from outside the publishing
repository, so the token is a classic token with the `public_repo` and `write:packages` scopes and an
expiry date. A classic token cannot be limited to one repository: create it on a dedicated machine
account that is a member of the `homebrew-scion` organization only, with write access to
`homebrew-scion/homebrew-scion` and its packages and no access to `GoogleCloudPlatform/scion`.
Rotate it before it expires; an expired token fails the publish jobs.

To narrow the token later, split it in two: a fine-grained token (or GitHub App) limited to
`contents: write` on `homebrew-scion/homebrew-scion` for the tap commit, and the classic token for
the ghcr push only. In `publish-homebrew.yml` the formula push reads its token as `TAP_TOKEN` from a
single `env:` line, so the change is that line plus the token check in the gate job.

The images job's anonymous pull check fails on purpose when a new harness image is first published:
its package starts private. An org admin makes it public in the `homebrew-scion` organization's
package settings, then reruns the publish with images on, as below (for preview tags it rebuilds
and re-pushes every image; for stable/rc tags it retags from the same-commit preview/rc images, and
the pull check runs again). A rerun with `publish_images=false` skips the check and (for preview
tags) publishes the formula with no pull check at all, so choose it knowingly.

**A red `Publish to Homebrew` job does not mean the release failed.** It runs after the GitHub
release, channel branch and `LATEST.json` steps, and nothing is rolled back when it fails: the
release is published, and only the Homebrew images or formula are missing or stale. Fix the cause
and rerun the publish as below. Rerunning the whole release workflow is not needed.

**Rerunning a failed publish or backfilling a stable/rc release.** Run the workflow by hand from
`main` (the default; other branches cannot use the `homebrew` environment) with the tag. Because
the images job stages `scripts/release/` from the workflow's ref (`main` on manual runs), a manual
dispatch can also backfill an older stable release such as `v0.4.0` even if that tag predates
`retag-homebrew-images.sh`. Turn off a step that already succeeded:

```bash
gh workflow run publish-homebrew.yml -R GoogleCloudPlatform/scion -f tag=v0.4.0
gh workflow run publish-homebrew.yml -R GoogleCloudPlatform/scion -f tag=v0.4.0-preview.6
gh workflow run publish-homebrew.yml -R GoogleCloudPlatform/scion -f tag=v0.4.0-preview.6 \
  -f publish_images=false
```

For stable and rc tags, the formula job is skipped automatically even when `publish_formula` is
left at its default (`true`). For preview tags, the formula script refuses to replace a newer
version already in the tap, so rerunning an older preview cannot move users backwards; it fails
instead.

The retag helper's tests run with `./scripts/release/test-retag-homebrew-images.sh`.

**Older Linux hosts.** On Linux hosts whose glibc is older than 2.39 or libstdc++ older than
6.0.33 (Homebrew's own build baseline, for example Debian 12, Ubuntu 22.04 or RHEL 9), Homebrew
adds `gcc` as an implicit dependency of every formula, and `glibc` as well when glibc is older
than 2.39, and installs them, with their dependencies, on first use. No formula setting avoids
this, and bottles get the same dependencies. Scion is a static binary and does not use them. The
formula caveats say so on Linux and point to the release tarball, and the installation guide
recommends the tarball on such hosts. Caveat changes reach users only when the publish job
regenerates the formula for the next preview.

**Plugins.** The formula installs only `scion`, as the release tarballs contain nothing else. The
chat plugins are separate Linux-only release assets (`scion-plugin-*-linux-*.tar.gz`); the plugin
setup guides explain how to install them.

**Updating the formula locally.** The script needs only `bash`, `curl` and coreutils:

```bash
git clone https://github.com/homebrew-scion/homebrew-scion.git tap
./scripts/release/update-homebrew-formula.sh v0.3.0-preview.5 tap/Formula/scion.rb
git -C tap diff
```

Commit and push the result with your own credentials. `--sums-file FILE` reads a local
`SHA256SUMS` instead of downloading it, and `--allow-downgrade` overrides the version check. Its
tests run with `./scripts/release/test-update-homebrew-formula.sh`.

## Build matrix

The main `scion` binary is published for:

| Platform | Artifact base name |
|----------|--------------------|
| `linux/amd64` | `scion-linux-amd64` |
| `linux/arm64` | `scion-linux-arm64` |
| `darwin/amd64` | `scion-darwin-amd64` |
| `darwin/arm64` | `scion-darwin-arm64` |
| `windows/amd64` | `scion-windows-amd64` |
| `windows/arm64` | `scion-windows-arm64` |

Linux and macOS artifacts are gzip-compressed tar archives (`.tar.gz`) containing `scion`. Windows
artifacts are zip archives (`.zip`) containing `scion.exe`. The Telegram, Discord, Slack, and Teams
plugins are built for Linux on both amd64 and arm64; plugin builds are not published for macOS.

`sciontool`, the in-container helper that runs as PID 1 in agent images, is published for Linux
only, as `sciontool-linux-amd64.tar.gz` and `sciontool-linux-arm64.tar.gz` (each containing
`sciontool`). It is built the same way `image-build/scion-base/Dockerfile` builds it: without cgo,
with `-tags no_embed_web`, stamped with the release version, and checked by
`image-build/lib/assert-no-cgo.sh`, so it can stand in for the `sciontool` that image builds
compile. Releases cut before this asset was added do not have it.

## Release notes

The body of a preview, release-candidate or stable GitHub release starts with a link to that
release's page on the docs site, followed by the pull requests merged since the previous
release in the same channel. The page URL is
`https://googlecloudplatform.github.io/scion/release-notes/<slug>/`, where the slug is the tag
with every `.` replaced by `-`: `v0.3.0-preview.6` links to `.../release-notes/v0-3-0-preview-6/`
and `v0.3.0` to `.../release-notes/v0-3-0/`. The docs page for each tag
(`docs-site/src/content/docs/release-notes/<slug>.md`) is written separately and lands shortly
after the tag, so the link can briefly lead to a missing page.

[`select-previous-release-tag.sh`](../scripts/release/select-previous-release-tag.sh) picks the
previous release from the repository's tags by version order (`X.Y.Z`, then preview before rc
before stable, then `N`, so `preview.10` follows `preview.9`):

| Tag being released | Notes start from |
|--------------------|------------------|
| `vX.Y.Z-preview.N` or `vX.Y.Z-rc.N` | The previous `v*-preview.*` or `v*-rc.*` tag |
| `vX.Y.Z` | The previous stable `vX.Y.Z` tag; if there is none, the first preview tag (`v0.3.0-preview.1`) |

The workflow passes that tag to
[`softprops/action-gh-release`](https://github.com/softprops/action-gh-release) as
`previous_tag`, which has GitHub generate the notes between the two tags and adds them after
the docs link. If there is no earlier release in the channel, or the selection script fails,
the workflow logs a warning (a distinct one for each case) and GitHub picks the previous tag
itself: the newest earlier tag of any kind, usually a nightly. The docs link is still added.
A tag that does not match `vX.Y.Z[-preview.N|-rc.N]` also gets a warning, GitHub's choice of
previous tag, and no docs link.

Nightly releases keep GitHub's automatic notes and have no docs link.

To check the selection locally, fetch the tags and run the script:

```bash
git fetch origin --tags
./scripts/release/select-previous-release-tag.sh v0.3.0-preview.6
```

Its tests run with `./scripts/release/test-select-previous-release-tag.sh`.

## Checksums

Every release publishes a `SHA256SUMS` asset alongside its binaries and plugin tarballs,
covering every other asset in that release. It is generated from the final set of build
artifacts with `sha256sum -- * | sort -k2`, so it always matches exactly what was
published, including for nightly and preview builds.

`scripts/single-node-vm/deploy.sh` downloads and verifies this file automatically before
installing anything (see [Single-Node VM Deployment Guide](deploy/single-node-vm.md#quick-start)),
as does the Hub's own binary auto-updater. To verify a manual download yourself:

```bash
curl -fsSLO https://github.com/GoogleCloudPlatform/scion/releases/download/<TAG>/SHA256SUMS
curl -fsSLO https://github.com/GoogleCloudPlatform/scion/releases/download/<TAG>/scion-linux-amd64.tar.gz
sha256sum -c --ignore-missing SHA256SUMS
```

A release published before this feature shipped has no `SHA256SUMS` asset.
