---
title: Project Template Bundle Manifest (scion-project.yaml)
description: Schema reference, strict YAML decoding rules, archive layout, limits, and digest specification for scion-project.yaml project template bundles.
---

A **project template bundle** is a deterministic gzip-compressed tar archive (`.scion-project.tgz`, logical media type `application/vnd.scion.project-template+gzip`) or an equivalent unpacked directory containing a required `scion-project.yaml` manifest at its root.

## Archive Layout

A `.scion-project.tgz` archive has exactly one top-level directory (the bundle root):

```text
<name>-<version>/
├── scion-project.yaml              # Manifest (required, <= 1 MiB)
├── README.md                       # Optional plain text / Markdown (<= 256 KiB)
├── templates/<slug>/...            # Agent template tree (same layout as .scion/templates/<slug>/)
├── harness-configs/<slug>/...      # Project harness-config tree (config.yaml, ...)
├── skills/<slug>/<version>/...     # Project-scoped published skill files (SKILL.md, ...)
└── hooks/pre-start/<slug>.sh       # Active pre-start hook script (<= 64 KiB)
```

Entries are written deterministically: sorted by path, Unix epoch `mtime`, `uid`/`gid` 0, empty `uname`/`gname`, normalized modes (`0644` or `0755`), and gzip header without filename or timestamp.

## Top-Level Manifest Fields

| Field | Type | Required | Description |
| :--- | :--- | :--- | :--- |
| `apiVersion` | string | Yes | Schema version: `scion.dev/v1alpha1` or `scion.dev/v1alpha2` (`application` requires `scion.dev/v1alpha2`). Unknown values are rejected. |
| `kind` | string | Yes | Must be `ProjectTemplateBundle`. |
| `metadata` | object | Yes | Bundle identity and descriptive metadata. |
| `application` | object | No | Scion Application metadata (requires `apiVersion: scion.dev/v1alpha2`). |
| `generator` | object | No | Information about the exporting Scion binary (`scionVersion`). |
| `requirements` | object | No | Advisory prerequisites checked at import time (warn-only, never blocking). |
| `project` | object | No | Portable project-level workspace, shared-dir declarations, and custom labels. |
| `settings` | map | No | Portable subset of project settings (keyed by API JSON names). |
| `templates` | list | No | Agent templates under `templates/<slug>` (local `path`) or external GitHub folder references (`uri`, `v1alpha2` source mode only). |
| `harnessConfigs` | list | No | Bundled project harness-configs under `harness-configs/<slug>`. |
| `skills` | list | No | Bundled project-scoped skills under `skills/<slug>/<version>` (archive mode) or `skills/<slug>` (source mode). |
| `skillInjections` | list | No | Skill injections to apply on the imported project. |
| `envVars` | list | No | Project environment variables (plain with values, or sensitive declaration-only). |
| `requiredSecrets` | list | No | Secret declarations the importer must supply after import (no secret values). |
| `preStartHook` | object | No | Active project pre-start hook script under `hooks/pre-start/<slug>.sh`. |
| `files` | list | No | Integrity index listing every regular file in an archive-mode bundle other than `scion-project.yaml` and `README.md`. Forbidden in source mode. |

## Section Details

### `metadata`

| Field | Type | Required | Description |
| :--- | :--- | :--- | :--- |
| `name` | string | Yes | Valid slug (`<= 63` characters, lowercase alphanumeric and hyphens). Default project slug seed on import. |
| `displayName` | string | No | Human-readable display name. Default project name on import. |
| `version` | string | No | Author-supplied version string (e.g., `1.2.0`). Informational in `v1alpha1`; in source mode, also serves as the fallback semver for skills that omit `version:` in `SKILL.md` front matter. |
| `description` | string | No | Short summary of what the template provides. |
| `authors` | list | No | Free-text author entries (`{name, url?}`). Never mapped to Hub users or groups. |
| `license` | string | No | License identifier (e.g., `Apache-2.0`). |
| `homepage` | string | No | Project or template homepage URL. |
| `tags` | list of string | No | Free-form discovery tags. |
| `exportedAt` | RFC 3339 timestamp | No | Informational export timestamp. Excluded from the canonical digest. |

### `application`

Requires `apiVersion: scion.dev/v1alpha2`. Declares runtime mount and packaging metadata for a **Scion Application**:

| Field | Type | Required | Description |
| :--- | :--- | :--- | :--- |
| `mountName` | string | No | Valid slug (`<= 63` characters, lowercase alphanumeric and hyphens) mounted read-only at `/scion-volumes/<mountName>`. Defaults to `metadata.name`. |
| `path` | bool | No | Whether `/scion-volumes/<mountName>/bin` is appended to agent `PATH` via `SCION_APPEND_PATH`. Defaults to `true`. |
| `platforms` | list of string | No | Advisory list of target platforms (e.g., `linux/amd64`, `linux/arm64`). |
| `source` | object | No | Pinned upstream SCM source (`url`, optional `ref`, `commit`, `digest` as `sha256:<64 hex>`) populated in reference-exported archives (`--app-mode reference`). Forbidden in source mode. |

### `generator`

| Field | Type | Description |
| :--- | :--- | :--- |
| `scionVersion` | string | Version of the exporting Scion binary. Hub URLs and user identities are omitted for privacy. |

### `requirements`

All fields are advisory and surfaced during import dry-run planning when unmet:

| Field | Type | Description |
| :--- | :--- | :--- |
| `minScionVersion` | string | Minimum Scion version able to read this `apiVersion`. |
| `globalTemplates` | list of string | Global agent template slugs referenced (e.g., by `settings.defaultTemplate`) but not bundled. |
| `globalHarnessConfigs` | list of string | Global harness-config slugs referenced but not bundled. |
| `skills` | list of string | External skill URIs injected by the project (global, platform, or registry). |
| `profiles` | list of string | Runtime Broker profile names referenced by settings. |
| `integrations` | list of string | Hub integrations declared as needed by the bundle author. |

### `project`

| Field | Type | Description |
| :--- | :--- | :--- |
| `workspace.mode` | string | `git`, `worktree-per-agent`, `shared`, `empty-per-agent`, or `unspecified` (linked workspaces export as `unspecified`). |
| `workspace.gitRemote` | string | Sanitized git remote URL (credentials stripped). May be overridden at import time with `--git-remote`. |
| `workspace.defaultBranch` | string | Default git branch name. |
| `sharedDirs` | list | Shared directory declarations (`name`, `read_only`, `in_workspace`). Directory contents are never exported. |
| `labels` | map | Custom project labels only. Reserved `scion.io/*` and derived labels are stripped. |

### `templates`

Each entry in `templates` declares either a bundle-local template directory (`path`) or an external GitHub template folder (`uri`). `path` and `uri` are **mutually exclusive**, and **exactly one** must be set:

| Field | Type | Required | Description |
| :--- | :--- | :--- | :--- |
| `slug` | string | Yes | Template slug. |
| `name` | string | No | Template name. |
| `displayName` | string | No | Human-readable display name. |
| `description` | string | No | Template description. |
| `path` | string | Conditional | Required when `uri` is omitted; mutually exclusive with `uri`. Bundle-relative directory equal to `templates/<slug>` with at least one regular file present on disk. |
| `uri` | string | Conditional | Required when `path` is omitted; mutually exclusive with `path`. External GitHub template folder reference. Supported only in `scion.dev/v1alpha2` source mode; rejected in `.scion-project.tgz` archive mode. |

#### `templates[].uri` Grammar and Validation

`templates[].uri` accepts two GitHub folder URI forms:

1. **GitHub shorthand (`gh://`):**
   ```text
   gh://<owner>/<repo>/<path>[@<ref>]
   ```
   - **Scheme:** case-insensitive `gh://` (normalized to lowercase `gh://`).
   - **Owner and repo:** valid GitHub owner (`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,38})$`) and repository (`^[A-Za-z0-9._-]{1,100}$`, rejecting `.`, `..`, and `.git`).
   - **Folder path (`<path>`):** **literal** repo-relative folder path with at least 1 segment (unlike skill URIs, there is no 1-segment `skills/` shorthand). At most 16 segments, 1,024 bytes joined, and 255 bytes per segment.
   - **Optional ref (`@<ref>`):** at most one `@` separator; max 255 bytes. Accepts a 40-hex commit SHA, tag, or branch (including slashed branch names such as `release/v1`). When omitted, the Hub resolves the repository's default branch at fetch time.

2. **GitHub HTTPS folder URL (`https://github.com/.../tree/...`):**
   ```text
   https://github.com/<owner>/<repo>/tree/<ref>/<path>
   ```
   - **Scheme and host:** `https://` only, host `github.com` (empty port or `443`).
   - **Explicit `/tree/<ref>/<path>`:** must include `/tree/`, a `<ref>`, and at least 1 folder path segment after `<ref>` (same 16-segment / 1,024-byte / 255-byte limits). When `/tree/` has more than two segments and the first segment is not a 40-hex commit SHA, slashed refs (e.g., `release/v1`) are disambiguated at fetch time.

**Forbidden forms (rejected offline):**

- Query strings and fragments (`?`, `#`), including `?token=...` (never embed tokens or credentials in `scion-project.yaml`).
- Embedded credentials or userinfo (`user@host`).
- Non-GitHub hosts or non-HTTPS schemes (`http://`, `ssh://`, `git://`, etc.).
- Bare repository roots (`https://github.com/<owner>/<repo>`), ref-only URLs (`/tree/<ref>`), and non-folder URLs (`/blob/`, `/archive/`, `/releases/`).
- Leading or trailing slashes, empty segments, `.` or `..` traversal, `.git` segments, leading/trailing whitespace, ASCII control characters, or forbidden path characters (`@:?#&\`).

**Offline validation and local directory conflict guard:**

- `scion project bundle validate --source <dir>` checks `path`/`uri` mutual exclusivity, `v1alpha2` source-mode eligibility, and `templates[].uri` grammar completely offline without contacting GitHub or a Hub.
- In raw source mode, a `uri:` entry does not require files under `templates/<slug>/` on disk — and **must not** coexist with a local `templates/<slug>/` directory. If files or a directory exist at `templates/<slug>/` while `uri:` is declared, validation fails with `invalid_bundle` to prevent silent drift between local files and the external reference.
- In `.scion-project.tgz` archive mode, `uri:` is rejected because bundle archives must remain self-contained (exporting a bound project with `--app-mode inline` writes materialized templates as local `path: templates/<slug>` entries).

### `harnessConfigs`

Each entry in `harnessConfigs` has:

| Field | Type | Required | Description |
| :--- | :--- | :--- | :--- |
| `slug` | string | Yes | Harness-config slug. |
| `name` | string | No | Harness-config name. |
| `displayName` | string | No | Human-readable display name. |
| `description` | string | No | Harness-config description. |
| `path` | string | Yes | Bundle-relative directory under `harness-configs/<slug>`. |

### `skills` and `skillInjections`

Each entry in `skills`:

| Field | Type | Required | Description |
| :--- | :--- | :--- | :--- |
| `slug` | string | Yes | Valid skill slug. |
| `name` | string | No | Skill name. |
| `description` | string | No | Skill description. |
| `tags` | list of string | No | Skill tags. |
| `versions` | list | No | Bundled versions (`{version, path}` where `path` sits under `skills/<slug>/<version>`). |

Each entry in `skillInjections`:

| Field | Type | Required | Description |
| :--- | :--- | :--- | :--- |
| `uri` | string | Yes | Project-local (`skill://project/<name>@<version>`) or external skill URI. |
| `as` | string | No | Mount alias name. |
| `optional` | bool | No | Whether failure to resolve the skill is non-fatal. |
| `sortOrder` | int | No | Injection ordering index. |

### `envVars` and `requiredSecrets`

Each entry in `envVars`:

| Field | Type | Required | Description |
| :--- | :--- | :--- | :--- |
| `key` | string | Yes | Environment variable name (reserved `SCION_*` keys are rejected). |
| `value` | string | No | Variable value. Omitted when `sensitive: true` (declaration-only). |
| `sensitive` | bool | No | When `true`, marks a declaration-only variable; `value` must be empty. |
| `description` | string | No | Human-readable explanation shown on the setup checklist. |
| `injectionMode` | string | No | Injection mode (`always` or `as_needed`). |

Each entry in `requiredSecrets` uses the standard required-secret declaration shape (`key`, `description`, `type`, `target`, `alternative_env_keys`) without any secret value.

### `preStartHook`

| Field | Type | Required | Description |
| :--- | :--- | :--- | :--- |
| `slug` | string | Yes | Hook slug. |
| `name` | string | No | Hook display name. |
| `description` | string | No | Hook description. |
| `path` | string | Yes | Bundle-relative script path under `hooks/pre-start/<slug>.sh`. |

### `files`

Every non-manifest, non-README regular file in the bundle must appear in `files`, sorted by `path`:

| Field | Type | Required | Description |
| :--- | :--- | :--- | :--- |
| `path` | string | Yes | Clean bundle-relative path (no leading `/`, no `..`, no `.git` segments). |
| `sha256` | string | Yes | Lowercase hex SHA-256 digest of the file bytes. |
| `size` | int64 | Yes | Exact byte size of the file. |
| `mode` | string | Yes | Normalized octal mode string (`"0644"` or `"0755"`). |

## Strict YAML and Integrity Rules

Bundle readers (`pkg/projectbundle`) enforce strict parsing and integrity checks:

- **Unknown fields are rejected** (`KnownFields(true)`).
- **YAML anchors, aliases, merge keys (`<<`), custom tags, and multi-document streams are rejected.**
- **Manifest bounds:** maximum 1 MiB, at most 50,000 YAML nodes, maximum nesting depth 32.
- **Archive safety:** only regular files and implied directories are accepted. Symlinks, hardlinks, devices, FIFOs, duplicate entries, multiple top-level directories, and `.git` segments are fatal errors.
- **Exact `files` index match:** every file present in the archive (other than `scion-project.yaml` and `README.md`) must be listed in `files` with matching size, SHA-256, and POSIX mode (on non-Windows platforms). Missing or unlisted files fail with `bundle_integrity_mismatch`.

## Default Limits

| Limit | Hosted Default | Workstation / CLI Default |
| :--- | :--- | :--- |
| Compressed archive size | 32 MiB | 128 MiB |
| Unpacked total size | 128 MiB | 512 MiB |
| File count | 2,000 | 20,000 |
| Path length | 1,024 B | 4,096 B |
| Manifest size / nodes / depth | 1 MiB / 50,000 / 32 | 1 MiB / 50,000 / 32 |
| Per-file: template / harness-config | 1 MiB | 1 MiB |
| Per-file: skill | 10 MiB | 10 MiB |
| Per-file: pre-start hook | 64 KiB | 64 KiB |
| Per-file: `README.md` | 256 KiB | 256 KiB |
| Item counts: templates / harness-configs | 500 / 500 | 500 / 500 |
| Item counts: skills / env vars | 200 / 1,000 | 200 / 1,000 |

## Source Mode (Scion Applications)

A **Scion Application** can be authored directly in a Git repository or local directory ("source mode") with a root `scion-project.yaml` (`apiVersion: scion.dev/v1alpha2`) and validated offline with `scion project bundle validate --source <dir>`.

### Source Layout

```text
<app-root>/
├── scion-project.yaml              # Manifest (required, <= 1 MiB; no files: index)
├── README.md                       # Optional plain text / Markdown (<= 256 KiB)
├── templates/<slug>/...            # Control-plane: agent template tree
├── harness-configs/<slug>/...      # Control-plane: project harness-config tree
├── skills/<slug>/SKILL.md          # Control-plane: skill tree (no <version>/ subdir)
├── hooks/pre-start/<slug>.sh       # Control-plane: active pre-start hook script
├── bin/...                         # Data-plane: executables mounted read-only in agents
├── scripts/...                     # Data-plane: helper scripts mounted read-only in agents
└── files/...                       # Data-plane: static assets mounted read-only in agents
```

- **Control-plane files** are files under declared `templates/<slug>/`, `harness-configs/<slug>/`, `skills/<slug>/`, and `hooks/pre-start/<slug>.sh`.
- **Data-plane files** are regular files under `bin/`, `scripts/`, and `files/`. They are captured into the immutable application snapshot and mounted read-only inside agent containers.
- **Other repository files** outside control-plane and data-plane paths (for example CI files or documentation) are ignored during indexing, but tree-safety checks still scan the entire directory outside `.git/`.

### Source-Mode Restrictions

- `files` must be omitted from `scion-project.yaml` (the file index is computed from the source tree).
- `application.source` is forbidden in source mode (it is reserved for reference-exported archives).
- `project.workspace.gitRemote` and `project.workspace.defaultBranch` are forbidden in source mode.
- Symlinks, hardlinks, devices, and FIFOs are forbidden anywhere in the source tree outside `.git/`.
- `templates[].uri` is permitted only in `scion.dev/v1alpha2` source mode (up to 32 distinct external URIs per manifest). A `uri:` template must not have a local `templates/<slug>/` directory in the source tree. When the Hub builds an immutable application snapshot, resolved external template files are materialized under `templates/<slug>/` (subject to the same 1 MiB per-file cap and aggregate control-plane limits as local templates) and their provenance (`slug`, `uri`, `commit`, `contentHash`) is recorded in the snapshot manifest's `resolvedTemplates` list so the snapshot digest covers both local and external template bytes.

### Skill Version Resolution

In source mode, skills live at `skills/<slug>/` without a `<version>/` subdirectory and typically omit `versions:` in `scion-project.yaml`. For each skill without explicit `versions`, the reader resolves a single version by:

1. Reading `version:` from the YAML front matter of `skills/<slug>/SKILL.md`.
2. Falling back to `metadata.version` in `scion-project.yaml` when `SKILL.md` does not specify `version:`.

The resolved version must be non-empty and valid semver, or validation fails with `invalid_bundle`.

### Data-Plane Limits

Control-plane files in source mode are checked against the hosted bundle limits (`128 MiB` total, `2,000` files, and the per-kind file caps above). Data-plane files (`bin/`, `scripts/`, `files/`) have separate defaults:

| Data-Plane Limit | Default |
| :--- | :--- |
| Total data-plane size | 256 MiB |
| Data-plane file count | 20,000 |
| Per-file data-plane size | 64 MiB |

### Runtime Mount and Environment Contract

When a project is bound to a Scion Application (`scion project import <url|dir> --bind-app`), the Runtime Broker mounts the immutable application snapshot read-only into each agent container at `/scion-volumes/<mountName>` (where `<mountName>` is `application.mountName` or `metadata.name`) and injects these platform-set environment variables:

| Variable | Value |
| :--- | :--- |
| `SCION_APP_DIR` | `/scion-volumes/<mountName>` |
| `SCION_APP_NAME` | Application name (`metadata.name`) |
| `SCION_APP_DIGEST` | Canonical `sha256:<hex>` content digest of the snapshot |
| `SCION_APP_VERSION` | Application version (`metadata.version`), when set |
| `SCION_APP_COMMIT` | Pinned SCM commit SHA, when bound to a remote Git source |
| `SCION_APPEND_PATH` | `/scion-volumes/<mountName>/bin`, set only when `application.path` is enabled (the default) |

## Canonical Digest

The bundle digest is `sha256:<hex>` computed over the canonical YAML re-encoding of the manifest with `metadata.exportedAt` cleared and `files` sorted by `path`. Because `files` pins the SHA-256, size, and mode of every file in the archive, the digest uniquely identifies the entire bundle content and is deterministic across exports of identical project state.

## Complete Example

```yaml
apiVersion: scion.dev/v1alpha1
kind: ProjectTemplateBundle
metadata:
  name: web-dev-team
  displayName: Web Dev Team
  version: 1.2.0
  description: Designer, coder, and QA agents for web applications
  license: Apache-2.0
  tags: [web, frontend]
generator:
  scionVersion: v0.42.0
requirements:
  minScionVersion: v0.42.0
  globalHarnessConfigs: [claude]
project:
  workspace:
    mode: git
    gitRemote: https://github.com/example/web-app.git
    defaultBranch: main
  sharedDirs:
    - name: assets
      read_only: false
      in_workspace: false
  labels:
    team: web
settings:
  defaultTemplate: coder
  defaultHarnessConfig: claude
  defaultModel: large
templates:
  - slug: coder
    name: Coder
    path: templates/coder
envVars:
  - key: LOG_LEVEL
    value: debug
    injectionMode: always
  - key: API_BASE_URL
    sensitive: true
    description: Target API base URL for this environment
    injectionMode: as_needed
requiredSecrets:
  - key: OPENAI_API_KEY
    type: environment
    description: API key for model calls
preStartHook:
  slug: setup
  name: Setup
  path: hooks/pre-start/setup.sh
files:
  - path: hooks/pre-start/setup.sh
    sha256: "..."
    size: 128
    mode: "0755"
  - path: templates/coder/scion-agent.yaml
    sha256: "..."
    size: 812
    mode: "0644"
```

## See Also

- [Exporting and Importing Project Templates](/scion/hosted/user/project-template-bundles/) — user guide and CLI walkthrough
