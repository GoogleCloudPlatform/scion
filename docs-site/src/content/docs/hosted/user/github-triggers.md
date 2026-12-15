---
title: GitHub triggers reference
description: Reference for GitHub App trigger event types, normalized attributes, GitHub command grammar, PR enrichment, presets, execution semantics, push caps, security guidance, and CLI commands.
---

This reference documents the event schema, **GitHub command** grammar, presets, runtime semantics, and CLI commands for GitHub App trigger sources (`source_kind: "github"`).

For task-oriented setup on the project GitHub page (connecting a project, configuring token permissions, extra read-only repositories, and using the Automation tab), see [Working with GitHub](/scion/hosted/user/github/). For general trigger concepts, webhook endpoints, CEL syntax, templating, and fire history, see [Triggers & Webhooks](/scion/hosted/user/triggers/).

:::caution[Experimental]
GitHub App triggers require both the `hub.triggers` and `hub.github_triggers` [experiments](/scion/reference/experiments/). While either experiment is off, GitHub trigger routes answer `404` and GitHub events are not drained.
:::

:::note[Workstation mode]
GitHub App webhooks require a publicly reachable Hub, so GitHub triggers apply to hosted Hubs. Hub-level App registration and webhook configuration are covered in [GitHub App Setup](/scion/hosted/single-node/github-app/).
:::

## Event types

The GitHub trigger normalizer handles seven webhook event families. Action-bearing families except `check_suite` carry a GitHub `action` field and produce the canonical event type `github.<family>.<action>` (with `<action>` lowercased); `push` has no `action` and produces `github.push`; `check_suite` normalizes `completed` deliveries only and produces `github.check_suite`.

| GitHub webhook (`X-GitHub-Event`) | Canonical `event.type` | Default `event.subject` | Common actions |
| :--- | :--- | :--- | :--- |
| `pull_request` | `github.pull_request.<action>` | `github:<owner>/<repo>#<number>` | `opened`, `synchronize`, `reopened`, `closed`, `ready_for_review`, `converted_to_draft`, `edited`, `labeled`, `unlabeled`, `assigned`, `unassigned`, `review_requested`, `review_request_removed` |
| `issues` | `github.issues.<action>` | `github:<owner>/<repo>#<number>` | `opened`, `edited`, `closed`, `reopened`, `labeled`, `unlabeled`, `assigned`, `unassigned` |
| `issue_comment` | `github.issue_comment.<action>` | `github:<owner>/<repo>#<number>` | `created`, `edited`, `deleted` |
| `pull_request_review` | `github.pull_request_review.<action>` | `github:<owner>/<repo>#<number>` | `submitted`, `edited`, `dismissed` |
| `pull_request_review_comment` | `github.pull_request_review_comment.<action>` | `github:<owner>/<repo>#<number>` | `created`, `edited`, `deleted` |
| `push` | `github.push` | `github:<owner>/<repo>@<ref>` | *(none — see note below)* |
| `check_suite` | `github.check_suite` | `github:<owner>/<repo>#<number>` (or `github:<owner>/<repo>@<head_branch>`, falling back to `@<head_sha>` when `head_branch` is empty or null, when `pull_requests` is empty) | `completed` *(other actions ignored — see note below)* |

- **`push` has no `action`:** GitHub `push` webhooks do not include an `action` field, so the canonical event type is always `github.push`. When `github:<owner>/<repo>@<ref>` exceeds 256 bytes or contains non-printable Unicode runes, the ref is escaped, truncated on a UTF-8 rune boundary, and suffixed with `~<first 32 hex chars of sha256(raw ref)>`.
- **`check_suite` App setup and `completed`-only handling:** In your GitHub App settings, subscribe to **Check suites** and grant permission **Checks: read** (see the [App setup guide](/scion/hosted/single-node/github-app/) for required vs optional events). Only `action: "completed"` deliveries are normalized into `github.check_suite` (`requested` and `rerequested` are ignored). When `pull_requests` is empty (for example fork PRs or branch-only runs), `is_pull_request` is `"false"` and the subject falls back to `github:<owner>/<repo>@<head_branch>` (or `github:<owner>/<repo>@<head_sha>` when `head_branch` is null or empty, such as detached HEAD or tag runs) using the same length and hashing bounds as `push`.
- **Unlisted actions:** Any unlisted action identifier (`[a-zA-Z0-9_-]`, up to 64 bytes) within the five action-bearing families above is still normalized with its common and primary-object attributes.
- **Unsupported event families:** Deliveries outside the seven families above (such as `ping`, `installation`, `installation_repositories`, and `check_run`) are not normalized into trigger events.

## Attributes and lists

Normalized events expose string-valued `event.attributes` and string-array `event.lists` for CEL match expressions and action templates. Booleans and integers in `event.attributes` are stored as strings (for example `'true'`, `'false'`, `'42'`).

**Size bounds:**

- `event.attributes` is capped at **8 KiB** serialized JSON. When exceeded, prose fields are shortened first on UTF-8 rune boundaries in priority order (`body`, `diff_hunk`, `command_line`, `command_args`, `issue_title`/`title`, `head_message`), then the largest unprotected keys are dropped; protected identifier keys are never truncated (if protected keys alone exceed 8 KiB, normalization fails closed).
- `event.lists` is capped at **8 KiB** serialized JSON. When trimmed, `event.attributes.lists_truncated` is set to `"true"` (`event.lists.enriched` is never trimmed).
- The projected JSON payload (`event.payload`) is capped at **64 KiB**. When reduced or truncated, `event.attributes.payload_truncated` is set to `"true"`.

### Common attributes

Present on all seven event families (unless noted as conditional):

| Attribute | Value / format | Notes |
| :--- | :--- | :--- |
| `provider` | `"github"` | Always `"github"`. |
| `event` | GitHub event family | One of the seven `X-GitHub-Event` names above. |
| `action` | Lowercase action string | Present on all families except `push`. |
| `repo` | `<owner>/<repo>` | Repository full name (`repository.full_name`). |
| `repo_owner` | Login string | Repository owner login. |
| `repo_name` | Repository name | Short repository name. |
| `repo_private` | `"true"` \| `"false"` | Whether the repository is private. |
| `default_branch` | Branch name | Repository default branch, when present. |
| `installation_id` | Decimal integer string | GitHub App installation ID. |
| `delivery` | Delivery UUID string | `X-GitHub-Delivery` header, when present. |
| `sender` | Login string | `sender.login`. |
| `sender_id` | Decimal integer string | `sender.id`, when positive. |
| `sender_type` | `"User"` \| `"Bot"` \| `"Organization"` | `sender.type`, when present. |
| `performed_via_app_id` | Decimal integer string | Set only on object-creating actions (`issue_comment.created`, `pull_request_review_comment.created`, `pull_request_review.submitted`, `issues.opened`, `pull_request.opened`) when the created object carries `performed_via_github_app.id > 0`. |

### Pull request and issue attributes

| Attribute | Families | Notes |
| :--- | :--- | :--- |
| `number` | `pull_request`, `issues`, `issue_comment`, `pull_request_review`, `pull_request_review_comment` | Issue or PR number. |
| `is_pull_request` | Same 5 families | `"true"` on PR families and PR conversation comments; `"false"` on plain issues and issue comments. |
| `title` | Same 5 families | Issue or PR title, truncated to 512 bytes. |
| `author` | Same 5 families | Issue or PR author login (`user.login`). |
| `author_association` | Same 5 families | Actor's GitHub association (`OWNER`, `MEMBER`, `COLLABORATOR`, `CONTRIBUTOR`, `FIRST_TIME_CONTRIBUTOR`, `FIRST_TIMER`, `MANNEQUIN`, or `NONE` if absent). Taken from the PR, issue, comment, or review object respectively. |
| `state` | Same 5 families | Object state (for example `"open"`, `"closed"`). |
| `html_url` | Same 5 families | Primary URL of the PR, issue, comment, or review. |
| `body` | Same 5 families | Body text, truncated to 4 KiB. On `pull_request` and `issues`, populated only on `opened` and `edited`. |
| `milestone` | `pull_request`, `issues`, `issue_comment` | Milestone title, when set. |
| `created_at`, `updated_at` | Same 5 families | UTC RFC3339 timestamps, when present. |
| `base_ref`, `base_sha` | `pull_request`, `pull_request_review`, `pull_request_review_comment` (and enriched PR `issue_comment`) | Target branch ref and SHA. Non-printable runes and backslashes in `base_ref` are escaped as `\u{xxxx}` / `\\` (setting `base_ref_escaped = "true"`). |
| `head_ref`, `head_sha` | Same as `base_ref` | Head branch ref and SHA. Escaping sets `head_ref_escaped = "true"`. |
| `head_repo` | Same as `base_ref` | Head repository full name (empty if a fork repository was deleted). |
| `is_fork` | Same as `base_ref` | `"true"` when `head_repo` is empty or differs from `repo` (case-insensitive); `"false"` otherwise. |
| `draft` | Same as `base_ref` | `"true"` \| `"false"`. |
| `merged` | Same as `base_ref` | `"true"` \| `"false"`. |
| `mergeable_state` | Same as `base_ref` | GitHub mergeable state string, when present. |
| `changed_files`, `additions`, `deletions`, `commits` | `pull_request` | Non-negative PR diff/commit counts as decimal strings, when present. |
| `label` | `pull_request`, `issues` | Added/removed label name on `labeled` and `unlabeled`. |
| `assignee` | `pull_request`, `issues` | Added/removed assignee login on `assigned` and `unassigned`. |
| `requested_reviewer`, `requested_team` | `pull_request` | Requested reviewer login or team slug on `review_requested` and `review_request_removed`. |

### Comment and review attributes

| Attribute | Families | Notes |
| :--- | :--- | :--- |
| `comment_id` | `issue_comment`, `pull_request_review_comment` | Numeric comment ID. |
| `comment_url` | `issue_comment`, `pull_request_review_comment` | Comment HTML URL (mirrors `html_url`). |
| `issue_title`, `issue_state`, `issue_url` | `issue_comment` | Parent issue/PR title, state, and URL. |
| `pull_request_url` | `issue_comment` (on PRs), `pull_request_review`, `pull_request_review_comment` | Pull request HTML URL. |
| `review_id` | `pull_request_review` | Numeric review ID. |
| `review_state` | `pull_request_review` | Lowercased review state (`approved`, `changes_requested`, `commented`, `dismissed`). |
| `in_reply_to` | `pull_request_review_comment` | Parent review comment ID (`in_reply_to_id`), when present. |
| `path` | `pull_request_review_comment` | File path the inline review comment is anchored to. |
| `line` | `pull_request_review_comment` | Diff line number (`comment.line`, falling back to `comment.original_line`). |
| `side` | `pull_request_review_comment` | Diff side (`LEFT` or `RIGHT`), when present. |
| `diff_hunk` | `pull_request_review_comment` | Trailing 1 KiB of `comment.diff_hunk`. |

### GitHub command and mention attributes

Populated only on the five creation actions (see [GitHub command grammar](#github-command-grammar)):

| Attribute | Value / notes |
| :--- | :--- |
| `mention` | `"true"` when the App slug or a configured alias is mentioned in prose. |
| `command` | Lowercased command word without leading `/` (up to 32 characters). |
| `command_args` | Trimmed remainder of the command line, truncated to 1 KiB. |
| `command_line` | Full trimmed prose line containing the command, truncated to 1 KiB. |
| `mention_detection` | `"unavailable"` if the App slug was unknown when normalizing a creation action. |

### Push attributes

| Attribute | Value / notes |
| :--- | :--- |
| `ref` | Full Git ref (for example `refs/heads/main`), capped at 1 KiB. Non-printable runes and backslashes are escaped (`ref_escaped = "true"`); truncation sets `ref_truncated = "true"`. |
| `before`, `after` | 40- or 64-character lowercase hex commit SHAs. |
| `is_default_branch` | `"true"` when `ref == "refs/heads/" + default_branch`. |
| `forced`, `created`, `deleted` | `"true"` \| `"false"`. |
| `pusher` | `pusher.name`, truncated to 256 bytes, when present. |
| `commit_count` | Number of entries in the webhook's `commits` array (see [Push rules and caps](#push-rules-and-caps)). |
| `head_message` | `head_commit.message`, truncated to 512 bytes, when present. |

### Check suite attributes

| Attribute | Value / notes |
| :--- | :--- |
| `conclusion` | Lowercased `check_suite.conclusion` (for example `"success"`, `"failure"`, `"timed_out"`, `"cancelled"`, `"neutral"`, `"skipped"`, `"action_required"`, `"stale"`), when present. |
| `status` | Lowercased `check_suite.status` (for example `"completed"`), when present. |
| `head_sha` | Commit SHA (`check_suite.head_sha`). |
| `head_branch` | Branch name (`check_suite.head_branch`), when non-empty. Non-printable runes and backslashes are escaped (`head_branch_escaped = "true"`). |
| `app_slug` | GitHub App slug (`check_suite.app.slug`), when present. |
| `is_pull_request` | `"true"` when `check_suite.pull_requests` contains at least one positive PR number; `"false"` otherwise (for example fork PRs or branch-only runs). |
| `number` | First positive PR number from `check_suite.pull_requests`, when `is_pull_request` is `"true"`. |
| `html_url` | Check suite HTML URL (`check_suite.html_url`), when present. |
| `created_at`, `updated_at` | UTC RFC3339 timestamps, when present. |

### Freshness, enrichment, and truncation flags

| Attribute | Value / notes |
| :--- | :--- |
| `enriched` | `"true"` after successful PR enrichment on `issue_comment`; `"failed"` if enrichment failed; absent otherwise. |
| `stale` | `"true"` when `received_at - occurred_at > 24h` or when the webhook payload carries no timestamp (fail closed). |
| `lists_truncated` | `"true"` when `event.lists` was trimmed to fit 8 KiB or a `push` had more than 20 commits. |
| `payload_truncated` | `"true"` when the projected JSON payload was reduced or truncated to fit 64 KiB (including ordinary pushes with more than 20 commits). |

### `event.lists`

| List key | Families | Contents |
| :--- | :--- | :--- |
| `labels` | `pull_request`, `issues`, `issue_comment`, `pull_request_review`, `pull_request_review_comment` | Label names (`labels[].name`). Updated on PR enrichment. |
| `assignees` | Same 5 families | Assignee logins (`assignees[].login`). |
| `requested_reviewers` | `pull_request`, `pull_request_review`, `pull_request_review_comment` (and enriched PR `issue_comment`) | Requested reviewer logins (`requested_reviewers[].login`). |
| `requested_teams` | `pull_request`, `pull_request_review`, `pull_request_review_comment` (and enriched PR `issue_comment` when present) | Requested team slugs (`requested_teams[].slug`). |
| `commits` | `push` | Commit SHAs from `commits[:20]` (oldest 20 commits). |
| `pull_request_numbers` | `check_suite` | Positive PR numbers from `check_suite.pull_requests` as decimal strings (empty on fork PRs or branch-only runs). |
| `enriched` | Enriched PR `issue_comment` | Attribute and list keys populated by PR enrichment. |

## GitHub command grammar

A **GitHub command** has the form `@<handle> /<name> [args]`, where `<handle>` is the Hub's GitHub App slug or any configured mention alias (`server.github_app.mention_aliases`, without leading `@` or trailing `[bot]`).

- **Eligible actions only:** Mention and command parsing runs **only** on the five creation actions:
  - `github.issue_comment.created`
  - `github.pull_request_review_comment.created`
  - `github.pull_request_review.submitted`
  - `github.issues.opened`
  - `github.pull_request.opened`
  Edits (`edited`), deletions (`deleted`), and all other actions skip command parsing so editing an older comment never re-fires a command.
- **Case-insensitive:** Both `@<handle>` and `/<name>` are matched case-insensitively; `event.attributes.command` is stored in lowercase.
- **Command word syntax:** Must follow at least one space or tab after the mention, start with `/` followed by an ASCII letter (`a`–`z`, `A`–`Z`), and continue with ASCII letters, digits, `_`, or `-` up to 32 characters.
- **Trailing punctuation blocks the command:** The command word must end at whitespace or the end of the line (this prevents Unix paths such as `/usr/bin/env` from matching). Writing `@acme-scion /review.` or `@acme-scion /review,` sets `mention = "true"` but does **not** set `command`.
- **First command wins:** Only the first matching command in reading order is extracted. `command_args` is the trimmed remainder of that line, truncated to **1 KiB** (`1024` bytes); `command_line` is the trimmed full line, also truncated to **1 KiB**.
- **Ignored Markdown regions:** Mentions and commands inside fenced code blocks (`` ``` `` or `~~~`), inline backtick code spans, `>` blockquote lines, and `<!-- ... -->` HTML comments are ignored.
- **Bot senders:** Commands *are* parsed for third-party `Bot` senders on the five creation actions so rules that explicitly set `allow_bots = true` can match `event.attributes.command`. Default presets exclude bots (`sender_type != 'Bot'`), and the App's own bot events are always dropped.

## PR conversation comment enrichment

GitHub's `issue_comment` webhook on a pull request sets `is_pull_request = "true"` and `pull_request_url`, but omits branch, fork, draft, and merge metadata.

When the trigger drainer processes an `issue_comment` event with `is_pull_request == "true"` and no `enriched` attribute yet, it makes **one** GitHub API call (`GET /repos/{owner}/{repo}/pulls/{number}`) with an installation token and merges:

- **Attributes:** `base_ref`, `base_sha`, `head_ref`, `head_sha`, `head_repo`, `is_fork`, `draft`, `merged`, `state`, `mergeable_state` (when present), conditional `base_ref_escaped` / `head_ref_escaped`, and `enriched = "true"`.
- **Lists:** refreshed `labels`, `requested_reviewers`, `requested_teams` (when present), and `event.lists.enriched` recording every fetched key.

If the API call fails (for example due to a missing permission, rate limit, or transient error), the Hub sets `enriched = "failed"` and leaves the PR-only attributes unset. Preset fork guards (`event.attributes.is_fork == 'false'` without `has(...)`) intentionally **fail closed** when `is_fork` is absent: CEL evaluation produces an error and the trigger engine records a `skipped` fire rather than admitting an unverified comment from a possible fork PR.

## Presets

Server-side presets compile structured fields into event types, CEL rules, subject policy, and a suggested `dispatch_agent` action. All seven GitHub presets support `dispatch_agent`, `message`, and `github.comment` actions, and accept an optional `subject_mode` enum field (`new`, `skip`, or `reuse`; defaulting to `reuse` on `github.pr_updated` and `github.ci_completed`, and `new` on the other five presets) that sets `subject.mode` and is preserved in compiled `form.fields.subject_mode` (`Match.Form`) so re-compiling a stored form reproduces the chosen subject policy. When compiling a `dispatch_agent` suggestion, presets set `template: "default"` (a placeholder for the caller to override), `githubToken: "installation"`, `ephemeral: false`, and never set `noAuth` or `agentRole`.

| Preset ID | Matched event types | Default subject policy | Fields (type, default) |
| :--- | :--- | :--- | :--- |
| `github.command` | `issue_comment.created`, plus `pull_request_review_comment.created` & `pull_request_review.submitted` (when `include_review_comments` and `on != issue`), `pull_request.opened` (`on != issue`), `issues.opened` (`on != pull_request`) | `new` | `command` *(string, required)*; `on` *(enum: `pull_request` \| `issue` \| `any`, default `pull_request`)*; `allowed_associations` *(list, default `OWNER, MEMBER, COLLABORATOR`)*; `allow_bots` *(bool, `false`)*; `include_review_comments` *(bool, `true`)*; `include_forks` *(bool, `false`)*; `include_body` *(bool, `false`)*; `subject_mode` *(enum: `new` \| `skip` \| `reuse`, default `new`)* |
| `github.pr_opened` | `pull_request.opened`, `pull_request.ready_for_review`, `pull_request.reopened` | `new` | `base_branches` *(list, default `["default"]` — `'default'` matches the repo's default branch; empty matches any)*; `include_drafts` *(bool, `false`)*; `include_forks` *(bool, `false`)*; `allowed_associations` *(list, default `OWNER, MEMBER, COLLABORATOR`)*; `allow_bots` *(bool, `false`)*; `subject_mode` *(enum: `new` \| `skip` \| `reuse`, default `new`)* |
| `github.pr_updated` | `pull_request.synchronize` | `reuse`, `coalesce_window: "30s"` | `base_branches` *(list, default `["default"]`)*; `include_drafts` *(bool, `false`)*; `include_forks` *(bool, `false`)*; `allowed_associations` *(list, default `OWNER, MEMBER, COLLABORATOR`)*; `allow_bots` *(bool, `false`)*; `coalesce_window` *(duration, default `"30s"`, `0s` disables, max `10m`)*; `subject_mode` *(enum: `new` \| `skip` \| `reuse`, default `reuse`)* |
| `github.issue_opened` | `issues.opened` | `new` | `labels_any` *(list, default `[]`)*; `allowed_associations` *(list, default `OWNER, MEMBER, COLLABORATOR`)*; `allow_bots` *(bool, `false`)*; `subject_mode` *(enum: `new` \| `skip` \| `reuse`, default `new`)* |
| `github.label_added` | `pull_request.labeled` and/or `issues.labeled` per `on` | `new` | `label` *(string, required)*; `on` *(enum: `pull_request` \| `issue` \| `any`, default `any`)*; `include_forks` *(bool, `false`)*; `allow_bots` *(bool, `false`)*; `subject_mode` *(enum: `new` \| `skip` \| `reuse`, default `new`)* |
| `github.review_submitted` | `pull_request_review.submitted` | `new` | `states` *(list of `approved` \| `changes_requested` \| `commented`, default `["changes_requested"]`)*; `allowed_associations` *(list, default `OWNER, MEMBER, COLLABORATOR`)*; `include_forks` *(bool, `false`)*; `allow_bots` *(bool, `false`)*; `subject_mode` *(enum: `new` \| `skip` \| `reuse`, default `new`)* |
| `github.ci_completed` | `check_suite` (`github.check_suite`) | `reuse`, `coalesce_window: "2m0s"` | `pr` *(string, required, `<owner>/<repo>#<n>`)*; `conclusions` *(list, default `["success", "failure", "cancelled", "timed_out"]`)*; `apps_any` *(list of lowercase slugs `^[a-z0-9-]+$`, 1–16 items, default `["github-actions"]`)*; `coalesce_window` *(duration, default `"2m"`, `0s` disables, max `10m`)*; `max_event_age` *(duration, default `"1h"`, range `60s`–`24h`, compiled as `max_event_age_seconds` in `Match.Form`)*; `subject_mode` *(enum: `new` \| `skip` \| `reuse`, default `reuse`)* |

### Using presets from the CLI

```bash
# List GitHub presets
scion trigger preset list --source github

# Inspect a preset's fields, types, and defaults
scion trigger preset show github.command

# Preview the compiled CEL rule and subject policy without creating a trigger
scion trigger preset apply github.command \
  --field command=review --field on=pull_request --dry-run

# Create a dispatch_agent trigger from a preset, failing if eligibility is widened
scion trigger preset apply github.command \
  --name pr-review-cmd \
  --field command=review --field on=pull_request \
  --dispatch --template reviewer --strict

# Subscribe the current agent to CI completion on a PR (wakes if suspended; queues up to 6h if stopped)
scion trigger preset apply github.ci_completed \
  --pr octo-org/octo-repo#42 --message-self
```

When using `github.ci_completed` with `--message-self`, the PR agent is woken if suspended; a stopped agent is not restarted — the message waits up to 6h in the offline queue. Because the default `--message-self` delivery uses `offline: "queue"` (not dispatch-class), the Hub GitHub App identity prerequisite and the `max_event_age` (default `1h`) staleness bound apply only to dispatch-class actions (`--action dispatch-agent`, `github.comment`, or hand-authored `offline: "start"`).

Triggers created from `github.ci_completed` are paused automatically with reason `pr_closed` when their target pull request closes (merged or not) and resumed automatically if the pull request is reopened (only if paused with reason `pr_closed`; user pauses and other system reasons are preserved). A trigger paused with `pr_closed` whose owning or target agent is later deleted is re-paused as `creator_deleted`/`target_deleted` and is not resumed on reopen. Delete the trigger yourself when you are done with the PR.

### `--strict` widening check

When applying a preset, the CLI checks whether the compiled fields widen eligibility beyond trusted defaults:

- `allowed_associations` includes any value other than `OWNER`, `MEMBER`, or `COLLABORATOR`;
- `include_forks=true` with a `dispatch_agent` action;
- `allow_bots=true` with a `dispatch_agent` action;
- `apps_any` includes any slug other than `github-actions`; or
- `conclusions` includes any value other than `success`, `failure`, `cancelled`, or `timed_out`.

By default, the CLI prints a warning to stderr and proceeds. Passing **`--strict`** refuses the apply with an error (`preset apply refused by --strict`) instead of creating the trigger.

### Provider-backed field options

Preset field schemas may declare an `options.source` hint:

- `github.labels` (on `github.issue_opened.labels_any` and `github.label_added.label`)
- `github.branches` (on `github.pr_opened.base_branches` and `github.pr_updated.base_branches`)
- `github.commands_in_use` (on `github.command.command`)

The project GitHub page resolves these through `GET /api/v1/projects/{id}/github/options?kind=labels|branches|commands_in_use` (cached per Hub replica for 60 seconds, or 15 seconds on failure) to populate combobox suggestions. The option lists are advisory: both the API and CLI accept any valid string value.

## CEL match examples

```text
// Match /review on a non-fork PR by a repository maintainer (non-bot)
event.attributes.command == 'review' &&
  event.attributes.is_pull_request == 'true' &&
  event.attributes.is_fork == 'false' &&
  event.attributes.author_association in ['OWNER', 'MEMBER', 'COLLABORATOR'] &&
  event.attributes.sender_type != 'Bot'
```

```text
// Match newly opened issues carrying either "bug" or "security"
event.lists.labels.exists(l, l in ['bug', 'security']) &&
  event.attributes.sender_type != 'Bot'
```

```text
// Match non-bot pushes to the default branch (excluding branch deletions)
event.attributes.is_default_branch == 'true' &&
  event.attributes.deleted == 'false' &&
  event.attributes.sender_type != 'Bot'
```

## Execution semantics

### Subject `reuse` mode

- **Applies only to `dispatch_agent`:** `subject.mode: "reuse"` is accepted on triggers with any action type, but subject claim lookup, deferral while a target agent is launching, and wake-and-message delivery apply **only** to `dispatch_agent` actions at their own `action_index`. On `message` or `github.comment` actions, `reuse` behaves as `new` and never blocks sibling actions.
- **Stale events are refused on `reuse` dispatch rules:** Pre-fire replay guards run per action *before* coalescing, claim lookup, or reuse delivery. A stale event (`event.attributes.stale == "true"`) on a `dispatch_agent` rule with `subject.mode: "reuse"` is recorded as `refused` (`stale event`) rather than waking or messaging the live agent.

### Coalescing (`coalesce_window`)

`subject.coalesce_window` accepts a whole-second Go duration from `0s` (disabled) up to `10m` (for example `30s`, `2m`).

- Coalescing is **latest-wins** per `(trigger_id, action_index, subject)`: when a new matching event arrives during the window, the earlier coalescing fire is marked `skipped` (`coalesced`) and the new fire's `not_before` is set to `now + coalesce_window`.
- **No maximum coalesce wait:** There is no upper bound on how many times the window can slide. A subject receiving matching events faster than `coalesce_window` does not fire until the burst stops for one full window. For a subject that receives matching events continuously, use a shorter `coalesce_window` (or disable it with `0s`) so the trigger fires.

### Own-App bot-loop guard

Scion enforces loop protection at both ingress and drain time:

1. **At webhook ingress:** Before creating a `trigger_events` row, the Hub drops deliveries where `sender.type == "Bot"` and `sender.login == "<app-slug>[bot]"` (case-insensitive), or where an object-creating action's created object carries `performed_via_github_app.id == <app-id>`.
2. **At drain time:** Before firing `dispatch_agent` or `github.comment`, the dispatcher re-checks `performed_via_app_id == <app-id>` (refused with `github own app event`) and, for `Bot` senders, checks `<app-slug>[bot]`. If the App's bot login is unknown (for example `GET /app` failed and `server.github_app.app_slug` is unset), `Bot`-sender fires fail closed (`github app identity unknown`) until the App identity is resolved.

In practice, `git push` and `gh` actions performed by a Scion agent using the Hub's GitHub App installation token (the default `sciontool credential-helper`) emit GitHub webhooks—such as `push` and `pull_request.synchronize`—attributed to `<app-slug>[bot]` and are dropped at webhook ingress **before** any `trigger_events` row is created. Because this drop happens at ingress, it applies to **every** trigger action type, including passive `message` triggers (the `message` action exemption below is drain-time only). To have an agent's push fire triggers, push with a user credential (for example a PAT or `gh auth`) or react to a different, non-self event.

### `message` action exemption

Pre-fire replay and loop guards apply to `dispatch_agent` and `github.comment`, **not** to passive `message` triggers. A `message` trigger is therefore exempt from both the 24-hour stale-event refusal and the drain-time own-App / unknown-App-identity refusal.

### 24-hour freshness window

The replay-protection freshness threshold (`StaleThreshold`) is **24 hours**. If `received_at - occurred_at > 24h`, or if the webhook payload carries no timestamp at all (fail closed), normalization sets `event.attributes.stale = "true"`. Guarded actions (`dispatch_agent` and `github.comment`) refuse stale events (`stale event`); passive `message` triggers still receive them.

## Push rules and caps

There is no built-in preset for `github.push`; configure push rules with custom CEL (`--github --type github.push --where ...`):

- **Always filter bots and refs:** GitHub `push` payloads do not carry `author_association`. Always include `event.attributes.sender_type != 'Bot'` alongside a ref filter (such as `event.attributes.is_default_branch == 'true'` or `event.attributes.ref == 'refs/heads/main'`) to prevent CI/release-bot push loops.
- **`commit_count` is capped at 2048 (a lower bound):** GitHub's `push` webhook payload caps the `commits` array at 2048 commits. `event.attributes.commit_count` counts the entries present in the webhook payload, so on pushes larger than 2048 commits it is a lower bound.
- **`event.lists.commits` keeps the oldest 20:** The normalizer retains at most the first 20 commit SHAs (`commits[:20]`) in `event.lists.commits` and sets `event.attributes.lists_truncated = "true"` when `commit_count > 20`.
- **`payload_truncated` on pushes with more than 20 commits:** The bounded 64 KiB JSON projection also slices `commits[:20]` (and reduces per-commit file arrays exceeding 20 paths or 1 KiB per path), so `event.attributes.payload_truncated = "true"` is set on ordinary pushes with more than 20 commits.

## Security guidance

- **Keep preset defaults narrow:** Preset defaults restrict triggers to `OWNER`, `MEMBER`, and `COLLABORATOR` and exclude bots and forks. Avoid widening `allowed_associations` or enabling `include_forks` / `allow_bots` on `dispatch_agent` rules unless the template and repository permissions are hardened for untrusted input; use `--strict` in automated setup scripts.
- **Never echo untrusted `body` or `title` into App comments or ack text:** `github.comment` actions and `dispatch_agent` `ackComment` replies post under the GitHub App's own identity. Never interpolate `${event.attributes.body}`, `${event.attributes.title}`, or `${event.attributes.command_args}` into comment or ack templates—an untrusted user could inject `@mentions`, Markdown links, or `/commands` attributed to the App.
- **Installation token identity:** Agents dispatched by GitHub presets receive `githubToken: "installation"` by default so they act as the GitHub App on the repository (override with `--github-token user_preferred` only when needed).
- **Reduced default role for installation agents:** When `agentRole` is omitted on a `dispatch_agent` trigger whose resolved `githubToken` is `installation`, the Hub resolves the role via the installation default ladder — project annotation `scion.io/default-installation-agent-role` → Hub `agent_defaults.default_installation_agent_role` → `baseline` — capped by `scion.io/max-agent-role`, Hub `default_max_agent_role`, and the author's delegation ceiling, and stores both `agentRole` and `agentRoleSource` (`explicit`, `installation_default`, or `ladder`) on the rule. Pre-existing installation rules with an empty `agentRole` are backfilled once at Hub startup (audited as `trigger_installation_role_backfill`, with fire-time fallback metric `scion.hub.trigger.installation_role_fallback_total`). Defaulted roles are capped at fire time if project or Hub limits are lowered later without refusing; explicit roles above a cap are refused (`403` on authoring/update, `refused` at fire). When an update to a trigger that already has `dispatch_agent` actions reorders, adds, or removes actions in a way that changes the count or position of `dispatch_agent` actions, set `agentRole` explicitly (or `noAuth: true`, with `agentRoleSource` omitted or `"explicit"`) on every `dispatch_agent` action because array positions identify actions until stable action IDs land (otherwise the update is refused with `400` `invalid_rule`, `details.category: "agent_role_pairing"`).

## CLI reference

### Creating and updating GitHub triggers

```bash
# Create a custom GitHub trigger (--type is required with --github)
scion trigger create \
  --name main-push-notify \
  --github \
  --type github.push \
  --where "event.attributes.is_default_branch == 'true' && event.attributes.sender_type != 'Bot'" \
  --agent lead \
  --message "New push to main at ${event.attributes.after}" \
  --wake

# Create a dispatch_agent trigger with reuse, coalescing, and an ack comment
scion trigger create \
  --name pr-sync-agent \
  --github \
  --type github.pull_request.synchronize \
  --where "event.attributes.is_fork == 'false' && event.attributes.sender_type != 'Bot'" \
  --on-subject reuse \
  --coalesce 30s \
  --dispatch \
  --template reviewer \
  --task "Review updated commits on ${event.attributes.repo}#${event.attributes.number}." \
  --github-token installation \
  --ack-comment "Queued update for **${result.agent_name}**."

# Create a github.comment trigger (use --reply-in-thread only with pull_request_review_comment.* types)
scion trigger create \
  --name review-comment-ack \
  --github \
  --type github.pull_request_review_comment.created \
  --comment "Acknowledged review note from @${event.attributes.sender}." \
  --reply-in-thread

# Update a trigger's coalescing window (pass 0 or 0s to clear; human-only)
scion trigger update pr-sync-agent --coalesce 2m
scion trigger update pr-sync-agent --coalesce 0s
```

### GitHub trigger status, settings, and routing

| Command | Who can run | Purpose |
| :--- | :--- | :--- |
| `scion trigger github status` | Human only | Show GitHub App trigger readiness, project association, repository routing, warnings, and unmatched-command settings (Hub admins also see Hub-level webhook status). |
| `scion trigger github settings [--unmatched-command-reply on\|off] [--unmatched-command-text <text>]` | Human only | View or update the project's unmatched-command reply toggle and optional custom suffix (pass `""` to reset to the default text). |
| `scion trigger github primary list [--installation <id>]` | Hub admin (human only) | List repository primary-project routing entries across the Hub. |
| `scion trigger github primary set <owner/repo> --project <id-or-slug> [--installation <id>]` | Hub admin (human only) | Pin a primary project to receive GitHub trigger webhooks when multiple projects share a repository. |
| `scion trigger github primary unset <owner/repo> [--installation <id>]` | Hub admin (human only) | Remove the primary-project routing entry for a repository (restores fan-out). |

:::note[Agent-mode availability]
`scion trigger github *` and `scion trigger update` are human-only and unavailable inside agent containers. Agents can run `scion trigger create --github` and `scion trigger preset apply` only for `message` triggers targeting themselves; `dispatch_agent`, `github.comment`, and `--ack-comment` are refused for agents.
:::

## See also

- [Working with GitHub](/scion/hosted/user/github/): project GitHub page task guide (Connection, Agent access, Automation, and troubleshooting).
- [Triggers & Webhooks](/scion/hosted/user/triggers/): webhook endpoints, CEL match rules, templating, offline queuing, and fire history.
- [GitHub App Setup](/scion/hosted/single-node/github-app/): Hub-admin App registration, installation sync, status codes, and webhook configuration.
