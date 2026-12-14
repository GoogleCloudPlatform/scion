# release-images P8: release-process docs, stable promote checklist, Homebrew pointer, and channel-aware onboarding default (ptone/scion#6625, ptone/scion#7707)

Phase 8 docs plus Option D channel-aware onboarding registry default (`ptone/scion#7707`).

## Decisions documented

- D1: Stable releases are promoted from the latest tested preview after smoke tests.
- D2: The Homebrew tap formula stays preview-only for now; stable releases are published on GitHub
  Releases, while `ghcr.io/homebrew-scion` publishes release-tagged images for stable, rc, and
  preview releases (Option A, landed in `GoogleCloudPlatform/scion#6947`).
- D3: Channel-aware onboarding registry default (Option D): the suggested default registry depends
  on the build's release channel (`pkg/config.DefaultImageRegistryForVersion`).

## Changes

- `docs/release-process.md`:
  - Homebrew publishing: links the `homebrew-scion` organization and the tap repository while
    preserving the Option A documentation (stable, rc, and preview images published to
    `ghcr.io/homebrew-scion`; preview-only tap formula; anonymous pull verification).
  - New operator runbook subsection "Promote checklist": release notes page first, `DowngradeFloor`,
    promoting the tested preview (checking the `Preview tag` line at the prompt because the weekly
    run moves the branch and tags a newer preview atomically when a newer CI-passed nightly exists),
    post-tag checks (`stable` branch, `LATEST.json`, Homebrew image retag/verification and skipped
    tap formula, stage 2a `--channel-tag stable`), and the next release line (`promote-stable.sh`
    creates `release/vX.(Y+1)` atomically unless `--no-next-branch` is passed, in which case
    `cut-preview.sh` uses local `main` HEAD after `git pull --ff-only origin main`).
- `docs-site/src/content/docs/getting-started/install.md`: adds the preview-only tap line above the
  "Which image tag agents use" note.
- `.design/project-log/release-images-p5a-channel-tag-and-checklist.md`: records that the pinned
  shellcheck 0.9.0 lint ran later and what CI found in `GoogleCloudPlatform/scion#4655`.
- Channel-aware onboarding registry default (Option D):
  - `pkg/config/image_registry.go`: `DefaultPreviewImageRegistry`, `DefaultStableImageRegistry`,
    `DefaultDevImageRegistry`, `DefaultImageRegistryForChannel`, and
    `DefaultImageRegistryForVersion` (`stable`/`preview`/`dev` → `ghcr.io/homebrew-scion`;
    `nightly` → `""` because official nightlies do not publish container images).
  - `pkg/hub/system_handlers.go`: `OnboardingStatus.ImageRegistrySuggestion` (always serialized in
    JSON so an explicit empty suggestion on nightly builds is distinguished from older hubs).
  - `cmd/project.go` and `cmd/image_registry_presence.go`: CLI onboarding prompt and missing-registry
    hints use `DefaultImageRegistryForVersion(version.Version)`.
  - `web/src/components/pages/onboarding.ts`: `registryPrefill` uses
    `status.imageRegistrySuggestion` when present, falling back to `DEFAULT_REGISTRY_SUGGESTION`
    for older hubs.

## Notes

- The image-tag paragraph in the Homebrew section belongs to `GoogleCloudPlatform/scion#4660`; this
  change does not modify it.
- Rebased onto `upstream-main` after `GoogleCloudPlatform/scion#6947` (Option A stable/rc image
  retagging) and atomic next-branch creation in `promote-stable.sh` had already landed, so the
  promote checklist and Homebrew publishing section reflect current workflow behavior rather than
  the older pre-Option A draft.
