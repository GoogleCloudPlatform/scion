---
title: Skills — Authoring & Publishing
description: Author, version, and publish reusable agent skills through the Scion Skill Bank.
---

A **skill** is a reusable, harness-agnostic instruction snippet — a folder containing a `SKILL.md` file plus any supporting files — that is mounted into an agent's harness at provisioning time. Skills follow the open [Agent Skills](https://agentskills.io/home) convention.

Scion supports two ways to deliver skills to agents:

- **Template-mounted skills** — skill folders committed inside a template's `skills/` directory. These travel with the template and require no Hub. See [Templates & Roles](/scion/local/templates/#skills).
- **The Skill Bank** — a Hub-backed registry that lets you publish versioned skills once and reference them by URI from any template or agent, with semantic-version resolution, content-hash caching, and federation across external registries.

This page covers the Skill Bank: how to author, publish, version, and consume skills with the `scion skills` command group. For Hub-side registry administration and federation, see [Skill Registry & Federation](/scion/hosted/single-node/skill-registry/).

:::note
The `scion skills` commands (except `create`) talk to a Hub. Make sure a Hub is selected (from your hub list, or with `--hub`) — see [Connecting to a Hub](/scion/hosted/user/hosted-user/).
:::

## Anatomy of a skill

A skill is a directory whose only required member is a `SKILL.md` file. `SKILL.md` has YAML frontmatter followed by Markdown instructions:

```text
my-skill/
├── SKILL.md          # required: frontmatter + instructions
├── reference.md      # optional: supporting docs
└── scripts/
    └── helper.sh     # optional: any supporting files
```

**`SKILL.md` example:**

```markdown
---
name: deploy-checklist
description: Pre-deployment checklist and rollback steps for production services.
---

# Deploy Checklist

1. Confirm the change has an approved PR.
2. Run the smoke-test suite.
3. ...
```

Frontmatter fields:

| Field | Required | Description |
| :--- | :--- | :--- |
| `name` | Yes | Skill name in **kebab-case** (lowercase alphanumeric with hyphens, 1–64 chars, no leading/trailing hyphen). |
| `description` | Yes | A short, human-readable summary shown in listings. |
| `experiment` | No | Built-in platform skills only: gates the whole skill (`SKILL.md`) or a supporting `.md` file on a registered [experiment](/scion/reference/experiments/) (sections inside Markdown files can also be wrapped in `<!-- scion:experiment <id> -->` … `<!-- scion:end-experiment -->`; see [Platform skills](#platform-skills) and [Platform and Workspace Skills](/scion/reference/agent-config/#platform-and-workspace-skills)). |

### Scaffolding a new skill

`scion skills create` scaffolds a local skill directory with a starter `SKILL.md`. It is a purely local operation — nothing is published.

```bash
scion skills create deploy-checklist
# Created skill directory: deploy-checklist/
#   deploy-checklist/SKILL.md  (edit this file)
```

Edit the generated `SKILL.md`, add any supporting files, then [publish](#publishing-a-skill) when ready.

## Referencing skills from an agent

Skills are consumed by declaring them in the `skills:` list of a `scion-agent.yaml` (in a template or an agent config), or by attaching them at agent creation time with repeatable `--skill <uri>` flags on `scion create` / `scion start` or the **Skills** tab in the Web Dashboard's agent creation form (duplicate skills are validated and removed). Each entry references a skill by URI and is resolved at provision time:

```yaml
# scion-agent.yaml
schema_version: "1"
name: release-manager

skills:
  - uri: deploy-checklist              # bare name → latest, default search order
  - uri: skill://scion/global/notes@^1.2   # semver range
  - uri: gh://my-org/skills/linting        # federated GitHub source
    as: lint-rules                          # mount under a different name
  - uri: skill://scion/user/alice/scratch
    optional: true                          # skip (with a warning) if it can't be resolved or installed
```

| Field | Required | Description |
| :--- | :--- | :--- |
| `uri` | Yes | A [skill reference URI](#skill-reference-uris) or bare skill name. |
| `as` | No | Mount the skill under a different directory name. |
| `optional` | No | If `true`, provisioning continues even when the skill cannot be resolved or installed. The skipped skill is logged as a warning that names it and gives the reason. |

At provisioning time Scion resolves every required skill, downloads its files (using the [content-hash cache](#content-hash-caching)), and installs them into the harness's skills directory inside the Agent home (for example `.claude/skills/` or `.gemini/skills/`). The harness's `skills_dir` must be a relative path inside the Agent home (`harness skills_dir must be a relative path inside the agent home`). A harness with no skills directory (no `skills_dir` in its harness-config) cannot take skills: the agent's required skills then fail with `install_failed` (`harness does not support skills (no skills_dir configured; set skills_dir in the harness config or mark the skill optional)`), and optional skills are skipped. The reserved `shell` harness of execution containers is the exception: it installs no skills and does not fail, and Scion installs each skill without following symbolic links in the source or the Agent home, within `4096` entries, `64 MiB`, and `32` directory levels per skill (skipping symlinks, special files, and files with multiple hard links in the source, and refusing if a directory on the skill's path in the Agent home or source is a symlink or not a directory).

When a Hub dispatches the agent, the Hub resolves Hub-registry skill references with the permissions of the principal creating the agent. That principal is the user, or the parent agent when an agent creates a child. The Runtime Broker's own identity is not used. A required skill provisions whenever the agent's creator can read it. A skill the creator cannot read is reported the same way as one that does not exist, so the failure does not reveal that the skill is there. The broker installs Hub-resolved skills as-is. It resolves only what the Hub did not cover itself, such as `gh://`, `gcp-skill://`, federated registries, and references found only in broker-local templates.

### When a required skill cannot be resolved or installed

If a required skill cannot be resolved, or resolves but cannot be downloaded, verified or installed, the request fails with an error instead of reporting success. This applies to `scion create`, `scion start`, restart, and resuming a stopped or suspended agent. A new agent whose provisioning failed is removed. An existing agent keeps its record and is not started. Starting can re-provision the agent, which resolves its skills again. Skills marked `optional: true` are skipped instead, with a warning in the provisioning log.

The error uses code `skill_resolution_failed`. Its message names the skill reference, and `details` has the reference (`skill`) and the cause (`cause`). The HTTP status depends on the cause:

| Cause | Status | Meaning |
| :--- | :--- | :--- |
| `not_found` | 404 | The skill does not exist at that reference, or the agent's creator cannot read it. |
| `forbidden` | 403 | The creator may not resolve `gh://` skills for this project. |
| `rate_limited` | 429 | GitHub rate-limited the request. The response has a `Retry-After` header when GitHub sent one. |
| `timeout` | 504 | GitHub did not respond before the deadline. |
| `upstream_unavailable`, `unreachable` | 502 | GitHub returned repeated server errors, or could not be reached. |
| `install_failed` | 500 | The skill could not be installed: either it resolved but its files could not be downloaded, verified or written, or a non-shell harness has no `skills_dir` configured. The message gives a short reason, such as `download failed with status 404`; a failure on the broker's own filesystem is reported as `install failed on the broker`. |
| `unsupported_skill_content` | 500 | A `gh://` skill cannot be installed as it is in the repository: its directory contains a git submodule, has more than 1000 files or a path that would leave the skill directory, or GitHub truncated its listing. Retrying does not help; change the skill. |
| any other cause | 500 | An internal failure while resolving the skill. |

For `scion create` (which only provisions), a provisioning failure for any other reason is reported as a warning on the created agent.

On a Hub that runs several nodes, a create, start, restart or resume handed to another Hub node returns the same error, status and `Retry-After` as on a single node. For a create, this covers a failure the broker reports when it answers the request. A failure the broker reports after it has accepted an asynchronous launch is reported through that launch, as on a single node.

## Skill reference URIs

A skill reference is either a **bare name** or a full `skill://` URI. Federated sources use their own schemes (`gh://`, `gcp-skill://`).

**Grammar:**

```text
skill://<registry>/<scope>/<scopeId>/<name>@<version>
```

Most segments are optional. Common forms:

| Form | Meaning |
| :--- | :--- |
| `deploy-checklist` | Bare name — default registry (`scion`), scope search order, `latest`. |
| `skill://scion/global/deploy-checklist` | Explicit registry + `global` scope. |
| `skill://scion/project/<projectId>/deploy-checklist` | Project-scoped skill (scope + scope ID). |
| `skill://scion/user/<userId>/scratch@1.4.0` | User-scoped skill, exact version. |
| `skill://project/deploy-checklist` | Scope-alias form (registry defaults to `scion`). |
| `skill://global/deploy-checklist` | Scope-alias form for a global skill; the same as `skill://scion/global/deploy-checklist`. Prefer the full form: older Hubs read `skill://global/...` as a federated registry named `global`. |
| `skill://registry.example.com/global/tool@^2.0` | External registry (federation). |
| `gh://<owner>/<repo>/<name-or-path>[@<ref>][?token=<SECRET>]` | Skill sourced from a GitHub repository. A single segment resolves to `skills/<name>`; multi-segment paths (e.g. `.claude/skills/<name>`) resolve directly. Supports private repos and per-URI credentials. |
| `gl://<group>/[<sub...>/]<project>[//]<skill>[@<ref>][?token=<SECRET>]` | Skill sourced from a GitLab repository (requires the `scm.multi_provider` [experiment](/scion/reference/experiments/) on the Hub). |
| `ado://<org>/<project>/<repo>/<skill>[@<ref>][?token=<SECRET>]` | Skill sourced from an Azure DevOps repository (requires `scm.multi_provider` on the Hub). |
| `bb://<workspace>/<repo>/<skill>[@<ref>][?token=<SECRET>]` | Skill sourced from a Bitbucket Cloud repository (requires `scm.multi_provider` on the Hub). |
| `gcp-skill://<alias>/<skillId>@<version>` | Skill sourced from GCP Vertex AI. |

### Version specifiers

The `@version` suffix accepts:

- `latest` (the default when omitted) — the highest published stable version, or the highest deprecated stable version when no published stable version exists.
- An exact version, e.g. `1.4.0` (a leading `v` is stripped).
- A semver range, e.g. `^1.0`, `~1.2`, `>=1.0.0` — resolves to the highest matching published stable version, or the highest matching deprecated stable version when no published stable version matches.
- A content hash, e.g. `sha256:abc123…` — resolves to the exact version with that hash (matching `contentHash`, or `contentHashV2` while the `hub.skill_content_hash_v2` [experiment](/scion/reference/experiments/) is enabled; see [Content hash forms](/scion/hosted/single-node/skill-registry/#content-hash-forms)). `published` and `deprecated` versions match; `draft` and `archived` versions never do.

### GitHub skill URIs (`gh://`)

The `gh://` scheme retrieves skill files directly from a GitHub repository. It works out-of-the-box for public repositories, and supports secure private repository resolution.

A single segment after `<owner>/<repo>` resolves to `skills/<name>` at the repository root (for example, `gh://my-org/skills/linting` resolves to `skills/linting`). When more than one path segment is provided, the explicit repository path is used directly (for example, `gh://my-org/my-repo/.claude/skills/triage@<sha>` resolves to `.claude/skills/triage` with skill name `triage`).

A `gh://` skill contains every regular file under the skill directory, including files in subdirectories such as `scripts/` or `references/`. Scion reads the directory with one GitHub git trees API call per resolution. A file that is executable in the repository is installed executable (`0755`); every other file is installed `0644`. Setuid, setgid and sticky bits are never applied. Symlinks in the skill directory are skipped. Resolution fails with an error, before any file is downloaded, when the skill directory contains a git submodule, has more than 1000 files, or has a path that would leave the skill directory, or when GitHub truncates the listing because the directory has too many entries. These failures carry the error code `unsupported_skill_content`.

If GitHub rejects the credential sent with a skill file download at install time (`401`, `403` or `404`, for example because the token expired or was revoked), as can happen when the skill's resolution was cached or done by the Hub, Scion retries that file once without credentials. Hash checks apply to the result as usual. A fresh resolution with a rejected token still fails.

#### Private repository resolution

For private repositories, Scion resolves skills using the project's configured git credentials or custom secrets:

1. **Default credentials**: A plain `gh://` URI automatically uses the project's default `GITHUB_TOKEN` (such as a GitHub App installation token or a PAT configured at the project level).
2. **Named credentials (per-URI selection)**: Use the `?token=SECRET_NAME` query parameter on the URI to target a specific project secret:
   ```yaml
   - uri: gh://acme-corp/partner-skills/my-skill@v1.2.3?token=PARTNER_GITHUB_TOKEN
   ```
   Scion retrieves the secret from the `ProvisionCredentials` channel during provisioning. The secret value is processed completely in memory and is **never** forwarded to the agent's container environment or harness scripts.
3. **Runtime Broker fallback**: when the project's environment supplies no `GITHUB_TOKEN`, a plain `gh://` URI uses `GITHUB_TOKEN` from the environment of the Runtime Broker process (on a workstation, the `scion server` process). It takes precedence over a `GITHUB_TOKEN` project secret that is not an environment secret.

:::caution[Project `GITHUB_TOKEN` metadata visibility]
When a project configures a project-level `GITHUB_TOKEN` Personal Access Token (PAT), every principal authorized to resolve skills for that project can use Hub-side `gh://` skill resolution (`POST /api/v1/skills/resolve`) to inspect repository metadata—such as resolved commit SHAs and file listings under any resolved repository path—for any repository that PAT can read. Prefer a [GitHub App installation](/scion/hosted/single-node/github-app/) (scoped to the project's repository and any explicit extra read-only repositories) or a least-privilege, repository-scoped `GH_<OWNER>__<REPO>` secret ([Secrets & Environment](/scion/hosted/user/secrets/#naming-convention)) when you want to limit which private repositories project skill readers can inspect.
:::

#### Input validation & auto-normalization

To make adding skills as seamless as possible, Scion automatically validates and transforms full GitHub browser URLs to canonical `gh://` shorthand. This is supported in the CLI, Web UI, and Hub API:

- **Browser tree URLs**: `https://github.com/owner/repo/tree/main/skills/my-skill` is normalized to `gh://owner/repo/my-skill@main`.
- **Browser blob URLs**: `https://github.com/owner/repo/blob/main/skills/my-skill/SKILL.md` is normalized to `gh://owner/repo/my-skill@main`.
- **Secret validation**: Any named secret via `?token=SECRET_NAME` is validated to ensure it matches standard environment variable naming (`[A-Z][A-Z0-9_]*`).

:::note
The old `scion://` scheme is no longer supported and is rejected during validation with a clear error pointing to `skill://`.
:::

:::note[The `core` scope is retired]
Skills used to have a fourth scope, `core`. It is retired: a reference with a `core` scope segment, such as `skill://core/<name>`, `skill://scion/core/<name>` or `skill://<registry>/core/<name>`, is rejected with an error that names the `global` replacement (for example `skill://scion/global/<name>`). The `skill://global/` and `skill://core/` prefixes always mean the local Hub's scope, even if a federated registry named `global` or `core` is configured. Existing `core` skills became `global` skills when the Hub was upgraded; see the [release notes](/scion/release-notes/#global-catalog-writes-need-the-global-permissions-and-the-core-skill-scope-is-retired).
:::

### Multi-provider SCM skill URIs (`gl://`, `ado://`, `bb://`)

:::note[Experiment required on the Hub]
Accepting, discovering, and dispatching GitLab, Azure DevOps, and Bitbucket skill references on a Hub requires enabling the `scm.multi_provider` [experiment](/scion/reference/experiments/). While `scm.multi_provider` is off, the Hub rejects these schemes and web URLs with the same unsupported-scheme error as unknown schemes and omits their credentials from `ProvisionCredentials`.
:::

When `scm.multi_provider` is enabled on the Hub, Scion resolves skills directly on the Runtime Broker from `gitlab.com`, `dev.azure.com` (and `*.visualstudio.com`), and `bitbucket.org`:

```text
gl://<group>/<project>/<skill>[@<ref>][?token=<SECRET>]               # top-level GitLab project
gl://<group>/<sub...>/<project>//<skill>[@<ref>][?token=<SECRET>]     # nested GitLab groups ('//' required)
ado://<org>/<project>/<repo>/<skill>[@<ref>][?token=<SECRET>]         # Azure DevOps (fixed 3-segment repo)
bb://<workspace>/<repo>/<skill>[@<ref>][?token=<SECRET>]              # Bitbucket Cloud (fixed 2-segment repo)
```

- **Nested GitLab groups:** when a `gl://` path has more than three segments, you must separate the repository path from the skill name with `//` (for example `gl://org/team/skills-repo//deploy-checklist@main`). Without `//`, validation rejects it with `nested GitLab groups need '//' before the skill name`. Explicit `//` is also accepted for top-level `gl://`, `ado://`, and `bb://` URIs.
- **Full HTTPS web URLs:** you can also paste a provider web URL:
  - GitLab: `https://gitlab.com/<group>/<project>/-/tree/<ref>/<path>`
  - Azure DevOps: `https://dev.azure.com/<org>/<project>/_git/<repo>?path=/<path>&version=GB<ref>` (or `https://<org>.visualstudio.com/<project>/_git/<repo>?path=/<path>`)
  - Bitbucket Cloud: `https://bitbucket.org/<workspace>/<repo>/src/<ref>/<path>`

  URLs pointing to `skills/<name>` normalize to the corresponding shorthand (`gl://`, `ado://`, `bb://`); custom paths outside `skills/` stay canonical `https://` URLs. Directory discovery (`--from-directory`) accepts GitLab (`/-/tree/`), Azure DevOps (`/_git/`), and Bitbucket (`/src/`) directory URLs alongside GitHub (`/tree/`).

#### Credentials and `?token=` rules

Multi-provider skill credentials reuse the same project-scope `ProvisionCredentials` delivery path as `gh://` (authorized per secret via `secret.deliver`, project scope only; user-scope secrets are never delivered to a Runtime Broker, and provision credentials are never forwarded into the agent container environment).

For a bare ref without `?token=`, Scion looks up credentials **only for that ref's provider**, walking deepest-first through convention keys and then the provider's default key (see [Secrets & Environment](/scion/hosted/user/secrets/#naming-convention)):

| Provider | Convention keys (deepest-first) | Default key |
| :--- | :--- | :--- |
| GitLab (`gl://`) | `GL_<GROUP>__<SUB>__<PROJECT>`, `GL_<GROUP>__<SUB>`, `GL_<GROUP>` | `GITLAB_TOKEN` |
| Azure DevOps (`ado://`) | `ADO_<ORG>__<PROJECT>__<REPO>`, `ADO_<ORG>__<PROJECT>`, `ADO_<ORG>` | `AZURE_DEVOPS_EXT_PAT` |
| Bitbucket (`bb://`) | `BB_<WORKSPACE>__<REPO>`, `BB_<WORKSPACE>` | `BITBUCKET_TOKEN` |

For an explicit `?token=SECRET_NAME` override that is not already a convention key of a bare ref for the **same** provider, the Hub delivers the project secret to the Runtime Broker only if:

1. **Value matches that provider's token shape** — GitLab prefixes (`glpat-`, `gloas-`, `gldt-`, `glrt-`, `glcbt-`, `glimt-`, `glft-`, `glsoat-`, `glagent-`), Bitbucket prefixes (`ATCTT`, `ATBB`, `ATATT`), or GitHub prefixes (`ghp_`, `gho_`, `ghu_`, `ghs_`, `ghr_`, `github_pat_`); Azure DevOps PATs have no fixed prefix; **or**
2. **Name starts with that provider's convention prefix** (`GL_`, `ADO_`, or `BB_` followed by at least one character; GitHub `?token=` continues to require a GitHub-shaped token value).

Arbitrary project secrets (such as `?token=OPENAI_API_KEY`) are never delivered to a Runtime Broker. Cross-provider isolation is enforced across all four providers (`gh://`, `gl://`, `ado://`, `bb://`): a `?token=` naming another provider's convention prefix or default key (such as `?token=GL_TEAM` or `?token=GITLAB_TOKEN` on a `gh://` or `bb://` ref) is never delivered for that ref (if an owning bare ref for that other provider is also present on the agent, the Hub delivers the secret only for that bare ref), and both `GitHubSkillResolver` and `SCMSkillResolver` on the Runtime Broker refuse foreign-provider `?token=` names before making any network request.

#### Mixed-version Runtime Brokers

- **New Hub, older Runtime Broker:** each Runtime Broker advertises its supported non-GitHub skill providers in `Capabilities.SCMSkillProviders`. When `scm.multi_provider` is enabled and an agent's merged skill references include a `gl://`, `ado://`, or `bb://` ref (or its web URL) that the target broker does not advertise, the Hub refuses Create, Start, Restart, and FinalizeEnv with HTTP `412` and typed launch failure code `skill_scheme_unsupported_by_broker` (`the runtime broker does not support the skill provider; upgrade the broker`).
- **Older Hub, newer Runtime Broker:** an older Hub does not send `GL_*`, `ADO_*`, or `BB_*` credentials in `ProvisionCredentials`, so public multi-provider refs resolve while private refs fail as not found or rejected until the Hub is upgraded.

### Scopes and resolution order

Skills live in one of three **scopes**:

| Scope | Description |
| :--- | :--- |
| `global` | Shared across all users of the Hub. |
| `project` | Scoped to a specific project (requires a scope ID). |
| `user` | Personal to a specific user (requires a scope ID). |

When a reference does not name a scope, the Hub searches in this order and returns the first match:

```text
user → project → global
```

More specific scopes therefore override broader ones — a user's own skill shadows a global skill of the same name.

### Destination-Name Collision Resolution

When multiple skills are resolved for an agent, they are mounted into the harness's skills directory. If multiple skills resolve to the same destination folder name (for example, if they share a name but come from different scopes, or use overlapping `as` aliases), Scion performs a precedence-based deduplication pass to resolve the collision rather than failing.

The precedence hierarchy for resolving destination name collisions is (highest priority wins):

```text
project > template > user > hub > platform
```

- **Project**: Skills explicitly defined at the project scope.
- **Template**: Skills mounted or supplied by the agent's template.
- **User**: Personal/user-scoped skills.
- **Hub**: Global skills published to the Hub's Skill Registry.
- **Platform**: Built-in system or workspace skills injected by Scion.

#### Collision Reporting

When a destination-name collision is detected and resolved:
1. Scion logs the collision and the resolution outcome in the Hub and agent dispatch logs.
2. The collision details and final resolved mapping are recorded in a `resolved-skills.json` file inside the agent's run/state directory.

If a required skill loses a collision to an optional one, the winner is treated as required: if it then fails to install, provisioning fails and names the winning URI. The collision warning names the dropped required URI.

Each `SkillReference` includes a `Scope` field, annotated at all injection sites, allowing full traceability of where each skill was sourced and how collisions were handled.

## Publishing a skill

`scion skills publish` uploads a local skill directory to the Hub as an immutable, versioned release. A `--version` (valid [SemVer 2.0.0](https://semver.org/)) is required, and the directory must contain a `SKILL.md`.

```bash
# Publish version 1.0.0 (creates the skill if it does not yet exist)
scion skills publish ./deploy-checklist --version 1.0.0

# Publish into a specific scope for a new skill (default is global)
scion skills publish ./deploy-checklist --version 1.0.0 --scope project

# Publish a new version of an existing skill by ID
scion skills publish ./deploy-checklist --version 1.1.0 --skill-id <skill-id>
```

**Flags:**

| Flag | Default | Description |
| :--- | :--- | :--- |
| `--version` | *(required)* | SemVer version to publish (e.g. `1.0.0`). |
| `--scope` | `global` (for a new skill) | Scope to publish into: `global`, `project`, or `user`. When `--scope` is set and `--skill-id` is not, Scion adds the version only to a skill of that name **in that scope**: the current project's skill for `project`, your own skill for `user`. It creates the skill there if there is none, so a same-named skill in another scope, project or user's scope is never published to. If that lookup fails (for example because the Hub refuses the list), the command stops with an error rather than creating a possibly duplicate skill. Without `--scope`, any skill of that name you can see gets the version, and a new skill is created in `global`. With `project`, the skill is attached to the current Hub-linked project; the command fails if no project can be determined (run `scion hub link` first). With `global`, no project is linked or looked up; outside a Scion project, add the root `--global` flag. |
| `--skill-id` | *(auto)* | Publish a new version for an existing skill ID. If omitted, Scion matches by directory name as described for `--scope` and creates the skill when no match exists. |

:::note[Global scope permissions]
Creating a skill in the `global` scope needs the `skill.create_global` permission; publishing a new version of a global skill, changing it or deprecating a version needs `skill.update_global`, and deleting it needs `skill.delete_global`. The `global-catalog-author` role grants all three (and the matching template permissions) without Hub administrator authority, and `hub-admin` holds them as well. Owning a global skill grants nothing: the user who created it needs the role to keep changing it. For a CI token that publishes global skills, see [Hub-boundary tokens for global catalog authoring](/scion/hosted/user/personal-access-tokens/#hub-boundary-tokens-for-global-catalog-authoring); for the role and permission details, see [Global catalog authoring](/scion/hosted/ha/permissions/#global-catalog-authoring).
:::

**Per-version limits:** at most **50 files**, **10 MB** per file, and **50 MB** total. `.git/`, `.DS_Store`, `__pycache__`, and files matching `.gitignore` patterns are excluded automatically.

On success the command reports the resolved version and its `sha256:` content hash:

```text
Published deploy-checklist v1.0.0 (hash: sha256:9f2b…)
```

## Versioning and immutability

Each publish creates a new `SkillVersion`. Versions are content-addressed by a `sha256:` hash computed over their files (`contentHash`, plus `contentHashV2` covering file paths and normalized modes when the `hub.skill_content_hash_v2` [experiment](/scion/reference/experiments/) is enabled; see [Content hash forms](/scion/hosted/single-node/skill-registry/#content-hash-forms)), so a given `name@version` always resolves to the same bytes. This makes resolution reproducible and enables the [content-hash cache](#content-hash-caching).

To retire a version without deleting it, deprecate it. Deprecated versions remain resolvable by exact semver reference and by `@sha256:` content hash. `latest` and semver ranges prefer published versions and return a deprecated version only when no published version matches.

```bash
scion skills deprecate deploy-checklist \
  --version 1.0.0 \
  --message "Superseded by 2.x" \
  --replacement "skill://scion/global/deploy-checklist@^2.0"
```

| Flag | Required | Description |
| :--- | :--- | :--- |
| `--version` | Yes | The version to deprecate. |
| `--message` | Yes | Message shown to users of the deprecated version. |
| `--replacement` | No | Skill URI users should migrate to. |

## Content-hash caching

Runtime brokers cache resolved skill content on disk, keyed by its `sha256:` content hash, under:

```text
~/.scion/cache/skills/
```

Because the cache is content-addressed, identical content is stored once regardless of how many skills or versions reference it, and a cached entry is reused across agents and re-provisions without re-downloading. The cache is size-bounded (100 MB by default) with least-recently-used eviction.

## Managing skills

```bash
# List skills (optionally filter by scope, search text, or tags)
scion skills list
scion skills list --scope global --search deploy
scion skills list --tags ci,production          # comma-separated, AND semantics
scion skills list --tags ci --tags production   # repeatable; same filter

# Show a skill's details and its versions
scion skills show deploy-checklist

# List all versions of a skill
scion skills versions deploy-checklist

# Resolve a URI to a concrete version, hash, and file manifest
scion skills resolve "skill://scion/global/deploy-checklist@^1.0"

# Soft-delete a skill (archived, retained for history)
scion skills delete deploy-checklist        # alias: rm
```

Most commands accept either a skill **name** or **ID**. Add the global `--format json` flag for machine-readable output.

:::tip
`scion skill` (singular) is an alias for `scion skills`.
:::

### From inside an agent

Agents can browse skills too. In agent mode, the CLI allows `scion skills list` and `scion skills show`, but not `versions`, `resolve`, or `delete`. Access is read-only. An agent can see:

- The Hub's global skill catalog
- Skills scoped to the agent's own project
- The personal (user-scoped) skills of the user at the root of the agent's creation chain

Other projects' skills and other users' personal skills are not visible. Agent project scope and the creator's delegated permissions still apply on top of these grants.

## Auto-Injected Skills (Multi-Scope)

While you can manually reference skills inside templates or agent configurations, Scion also supports **auto-injection**. This allows you to configure skills that are automatically injected into every provisioned agent, without needing to modify your templates or configurations.

Injected skills are managed at multiple scopes. During agent provisioning, Scion resolves these scopes in order from broadest to most specific. More specific scopes have higher precedence and can override broader ones (lowest to highest precedence):

```text
Hub (System + User-Defined) → User → Project → Template
```

1. **Hub Scope** (broadest): Configured by the Hub administrator for the entire platform. This includes pre-seeded **System** (built-in) skills under the `scion-platform://` URI scheme (such as status signaling and messaging operations) as well as admin-defined global skills.

   :::caution
   A **global** skill on the Hub's injected list reaches every agent, and every holder of `skill.update_global` (every `global-catalog-author` and hub admin) can change its content, for example by publishing a new version. Add a global skill here only if you trust every holder of that permission with that reach, or pin it to an exact version (`@1.2.0`) or content hash (`@sha256:<hash>`), whose content cannot change. See [Global catalog authoring](/scion/hosted/ha/permissions/#global-catalog-authoring).
   :::
2. **User Scope**: Configured by you. These skills are automatically injected into every agent you provision, regardless of the project.
3. **Project Scope**: Configured for a specific project. These skills are automatically injected into all agents running within that project.
4. **Template Scope** (highest): Defined directly inside the agent's template. A template-level skill reference always overrides any injected skill of the same name.

### Managing Project-Scoped Injected Skills

Use the `scion project skills` command group to manage skills that should be auto-injected for every agent in a project:

```bash
# List injected skills for the current project (or a specified project)
scion project skills list
scion project skills list my-project

# Add a skill to the project's injected list
scion project skills add skill://scion/global/deploy-checklist@^1.0
scion project skills add my-project skill://scion/global/deploy-checklist@^1.0 --as checklist --optional

# Discover and batch-add all skills from a GitHub directory path
scion project skills add --from-directory https://github.com/my-org/skills/tree/main/production-skills

# Remove a skill by its UUID or full URI
scion project skills remove <uuid>
scion project skills remove skill://scion/global/deploy-checklist@^1.0
```

### Managing User-Scoped Injected Skills

Use the `scion user skills` command group to manage skills that should be auto-injected for every agent you provision, across all of your projects:

```bash
# List your personal injected skills
scion user skills list

# Add a skill to your personal injected list
scion user skills add skill://scion/global/personal-notes@latest
scion user skills add skill://scion/global/personal-notes@latest --as notes --optional

# Discover and batch-add all skills from a GitHub directory path
scion user skills add --from-directory https://github.com/my-org/skills/tree/main/personal-skills

# Remove a skill by its UUID or full URI
scion user skills remove <uuid>
scion user skills remove skill://scion/global/personal-notes@latest
```

#### Progeny Propagation for User Skills

By default, child agents (progeny) do not inherit the user-scoped injected skills of the parent agent's owner. However, you can explicitly configure personal injected skills to propagate down the agent ancestry tree by enabling the **AllowProgeny** setting (available via the Scion Web Dashboard or Hub API).

When enabled, Scion automatically manages an implicit **progeny policy** (`progeny-skill-access:<id>`) on the Hub. If a progeny agent is spawned, Scion walks its ancestor tree; if the personal skill's creator is in that tree and has granted progeny access, the descendant agent inherits the skill injection.

### Batch-Adding Injected Skills via the Web UI

In addition to managing injected skills via the CLI, the Scion Web Dashboard allows configuring **Injected Skills** for a project, user profile, or globally on the Hub. To simplify adding multiple skills at once, Scion provides a **directory-discovery** workflow:

1. Under the settings page (Project Settings, User Profile, or Hub Settings), open the **Injected Skills** panel and click **Add Skill**.
2. Paste a GitHub directory URL (e.g., `https://github.com/org/repo/tree/main/skills-directory`) into the **Skill URI** input.
3. If the input matches a directory structure on GitHub, a **Discover Skills from Directory** helper button appears.
4. Clicking it triggers an automated scan of the remote directory. A **checkbox interstitial dialog** will display all discovered skill subdirectories.
5. Select or deselect skills using the checkboxes, then click confirm. 
6. Scion adds all checked skills as individual URI references in a single atomic update.

:::note[Security & Privacy]
Before performing discovery or logging requests (`POST /api/v1/skills/discover-directory`), Scion's API strips embedded userinfo, fragments, and all query parameters except `?token=<SECRET_NAME>` (where `<SECRET_NAME>` matches `[A-Z][A-Z0-9_]*`, a `token` value that is not such a name is refused with `400`), preventing sensitive tokens, query strings, or usernames from appearing in candidate URIs or system logs.
:::

## Platform skills

Beyond skills you publish, **platform skills** are embedded in the Scion binary (`resources/platform_skills/`, displayed in Hub settings under `scion-platform://`) and injected automatically into the harness's skills directory inside the Agent home at provisioning time. They provide baseline capabilities without any Hub or template setup:

| Skill | Gate | Purpose |
| :--- | :--- | :--- |
| `git-operations` | Always | Git safety rules, shallow-clone diagnostics and deepening, working-tree resets, and non-interactive git operations. |
| `git-sandbox` | `inject_when: git_workspace` | Git workflow protocol for sandbox and worktree workspaces. |
| `scion-access-token-link` | `inject_when: hub_enabled` *(with gated section)* | Interviews users, recommends least-privilege scopes, and builds prefilled `/profile/tokens?...` review links for [user access tokens](/scion/hosted/user/personal-access-tokens/#prefilled-token-creation-links). Gates user-mediated agent deputization guidance on `hub.agent_secrets`. |
| `scion-agent-manage` | Always | Managing concurrent agents (`scion start`, `look`, `reincarnate`), lifecycle rules (`references/agent-lifecycle.md`), and recovery (`references/troubleshooting.md`). |
| `scion-artifacts` | Always | Publishing, versioning, fetching, listing, and reviewing [artifacts](/scion/hosted/user/artifacts/) with CriticMarkup (`scion artifact`), sending references with `scion message --artifact`, and agent-mode limits. |
| `scion-cli-operations` | Always | Container sandbox operational constraints and Hub-only CLI/API access rules. |
| `scion-conversation` | Always | Managing conversations, participants, and message retrieval (`scion conversation`). |
| `scion-messaging` | Always *(with gated sections)* | Sending messages to users and agents (`scion message`), addressing, mentions, and history catch-up (see [Messaging & Notifications](/scion/hosted/user/messaging/)). Gates `references/decisions.md` and inline decision-prompt guidance on `web.decisions`. |
| `scion-scheduler` | Always | One-shot and recurring [schedules](/scion/hosted/user/scheduling/) (`scion schedule`), time zones, scheduled container exec (`--type exec`), and the blocked-wait pairing rule. |
| `scion-web-serving` | Always | Exposing HTTP services and web apps through the Hub's [port proxy](/scion/hosted/user/port-forwarding/) (`scion expose`, `unexpose`, `tunnel`, and `references/web-apps.md`, referenced by the mandatory agent instructions preamble). |
| `team-creation` | Always | Scaffolding and extending multi-agent team templates under `.scion/templates/` (see [Templates & Roles](/scion/local/templates/#the-team-creation-skill)). |

### Environment gating (`inject_when`)

Platform skills honor an optional `inject_when` frontmatter condition in `SKILL.md`, which gates injection on the agent's environment:

| `inject_when` | Injected when |
| :--- | :--- |
| *(unset)* | Always. |
| `git_workspace` | The workspace is a git repository. |
| `hub_enabled` | The agent is provisioned by a Runtime Broker or has a Hub endpoint configured. |

### Experiment gating (`experiment` and `scion:experiment`)

Platform skills and their supporting `.md` files can gate guidance on a registered [experiment](/scion/reference/experiments/) so agents are only shown features that are enabled:

- **Whole skill (`SKILL.md` frontmatter):** Setting `experiment: <id>` in `SKILL.md` omits the entire skill directory while `<id>` is off (for example, `scion-triggers` is installed only when `hub.triggers` is enabled).
- **Supporting file (`*.md` frontmatter):** Setting `experiment: <id>` in another Markdown file inside the skill omits that file while `<id>` is off (for example, `scion-messaging/references/decisions.md` requires `web.decisions`).
- **Inline Markdown block:** Wrapping lines between `<!-- scion:experiment <id> -->` and `<!-- scion:end-experiment -->` (each marker on its own line) keeps those lines only while `<id>` is on and strips the marker lines either way.

When a Runtime Broker provisions an agent for a Hub, Scion evaluates these gates against the experiments the Hub dispatches (`HubAgentDefaults.Experiments`, never the broker host's own settings); outside Hub dispatch, it checks `local_experiments` in the effective settings. Every gate fails closed: an off, unknown, or retired experiment ID — or an unclosed or nested block — omits the gated skill or content.

Ordinary restarts and resumes leave already-installed platform skill directories untouched; [`scion reincarnate`](/scion/local/agent-lifecycle/) reprovisions platform skills from the current binary and experiment state, including removing a platform-owned skill whose `SKILL.md` experiment is now off. A skill supplied by a template always takes precedence over a platform skill of the same name.

## See also

- [Skill Registry & Federation](/scion/hosted/single-node/skill-registry/) — Hub-side registry administration, external registries, and trust/pinning.
- [Templates & Roles](/scion/local/templates/#skills) — template-mounted skills.
- [Scion CLI Reference](/scion/reference/cli/#scion-skills) — the full `scion skills` command reference.
