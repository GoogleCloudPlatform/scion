---
title: HTML Artifact Reviews (Experimental)
description: Review published HTML artifacts with element and text-range comments, private drafts, typed mentions, live presence, agent CLI replies, and durable data-review-id tags.
---

Interactive HTML artifact reviews let people and agents discuss a published HTML site directly on its rendered result without republishing the site or embedding review data into the site's bytes.

Comments belong to the **artifact** and persist across publications. Threads anchored to a durable `data-review-id` follow that element even if it moves across pages or redesigns, while version-local comments stay visible in **Detached** with their original version and excerpt.

:::note
HTML artifact reviews are gated by the `hub.artifacts_html_reviews` [experiment](/scion/reference/experiments/#server-experiments-with-notes) (alpha, off by default). Markdown artifact reviews (`CriticMarkup`) remain unchanged.
:::

## Reviewer workflow

Open any ready HTML artifact version in the web UI. Ordinary browsing shows only a compact **Review** widget in the corner—no comment pins or markers clutter the page, and all native links, menus, and scripts behave normally.

### Enter Review mode

Select **Review** to open the discussion gutter alongside the site and the floating bottom toolbar:

- **Presence:** Authenticated collaborators who currently have Review open on the artifact appear in the toolbar as initials grouped by displayed version, with full names on hover or in the overflow list. On entry, the toolbar discloses that your name is visible to collaborators while Review is open. Presence never reveals your selection, typing, or private drafts.
- **Themes:** Switch the preview between **System**, **Light**, and **Dark** from the bottom toolbar. System mode follows your Scion theme and updates live.
- **Live updates:** The gutter subscribes to live discussion invalidations over SSE (falling back to conditional polling if streaming is unavailable) and shows a reconnecting indicator if the connection drops.

### Select elements or text

- **Element comment:** Right-click any element and choose **Comment on this element**, click **Add comment** in the toolbar to arm a single click or tap, or focus an element with the keyboard and press `Shift+F10` (or the context-menu key). Press `Escape` to cancel.
  - When clicking a child inside a tagged container, the composer offers the nearest `data-review-id` container alongside the exact clicked element.
  - Badges distinguish anchor continuity visually and in text: **Follows this element** (durable `data-review-id`), **Only on vN** (local text range), and **Not following · No durable tag** (untagged element or page comment).
- **Text-range comment:** Drag or use keyboard selection to highlight contiguous text within a block. A focusable **Add comment** button appears beside the selection (and in the toolbar) without interfering with copy or native touch handles. Selecting text alone never saves anything.

### Private drafts, earlier versions, and submitting

Every comment or reply you click **Add** on is saved immediately as a private pending item on the Hub, labeled **Pending · only you**. No other reviewer, artifact owner, or admin can see your pending items, their count, or any alert until you submit. Pending items expire 30 days after their last edit.

- **Batch submit:** Click **Submit N** in the toolbar to preview all items in the batch, grouped by viewed version (`viewedSeq`), with the exact notification audience. Confirming posts all items atomically in one transaction without creating a new artifact version.
  - Each submit supports up to 50 items and 10 distinct mentioned recipients. If you have more pending items or distinct mentions, the panel batches them greedily and leaves the remaining items pending for your next submit.
- **Typed `@mentions`:** Type `@` in the composer to pick readable users or agents. Before submit, the preview verifies every mentioned principal via `POST /api/v1/artifacts/{id}/mentions/check`. HTML reviews never grant access—ineligible, inactive, or unresolved mentions must be edited out before submitting. If the pre-submit check fails transiently, use **Retry check** in the preview dialog.
- **Targeted notifications:** On submit, only the **artifact owner** and **explicitly mentioned** users or agents receive a single deduplicated notice pointing to the exact posted comment IDs. Other readers see updates live in the gutter without notification noise.
- **New publication while drafting:** If a newer version (for example `v8`) is published while you have pending items from `v7`, each earlier item shows a **Started on v7 · Check against v8** warning with **Compare**, **Edit for v8**, and **Keep on v7**. You must explicitly review earlier items before submitting.
- **Leaving with pending work:** Collapsing Review, switching versions, or navigating away with pending items offers **Submit and leave**, **Keep private and leave**, **Discard** (with confirmation), or **Stay**.
- **Detached & Closed threads:** Unresolved threads whose target has no durable tag, disappeared, or became duplicated on a newer version stay accessible under **Detached** with their original version, excerpt, and reason. If a missing or duplicate `data-review-id` is later restored uniquely, the thread reattaches automatically. Resolving a thread moves it to **Closed**; use the **Closed** filter to browse or reopen it.

## Authoring reviewable HTML artifacts

To make comments follow components across redesigns and new publications, add artifact-wide, case-sensitive `data-review-id` attributes to meaningful elements and include a `scion-review.json` target index alongside your HTML files.

### Rules for `data-review-id` and `scion-review.json`

- **Tag syntax:** `[A-Za-z][A-Za-z0-9_-]{0,63}` (case-sensitive, unique across the entire bundle).
- **No duplicates:** Duplicate `data-review-id` values invalidate that tag across all files in the version so comments never attach ambiguously to the wrong element.
- **Dynamic targets:** Elements mounted dynamically by client JavaScript must be declared with `"dynamic": true` in `scion-review.json`.
- **Index limits:** `scion-review.json` may be up to 128 KiB and declare up to 1,000 targets, with labels up to 120 characters. A missing or invalid index falls back cleanly to version-local page commenting.
- **No external runtime dependencies:** Ship local relative assets (`./scion-review.css` and `./scion-review-helper.js`). Published HTML renders inside an opaque-origin sandboxed iframe (`allow-scripts`, no `allow-same-origin`, `connect-src 'none'`).

### Authoring kit and shared theme palettes

Provisioned agents receive a ready-to-copy authoring kit under the `scion-artifacts` skill (`html-review/`), including:

- `scion-review.css` — semantic light and dark theme variables (`--scion-surface`, `--scion-text`, `--scion-text-muted`, `--scion-border`, `--scion-accent`, `--scion-selection-bg`) with automatic `prefers-color-scheme` and host theme override support.
- `scion-review-helper.js` — classic script that establishes the `scion.review.v1` `MessageChannel` handshake with the Scion parent shell, reports element/text geometry, and applies host Light/Dark/System theme selections. It registers no review gestures until the parent shell enters Review mode.
- Alternate starter kits under `html-review/kits/` for reports, dashboards, and editorial pages.

### Complete working example

Create a folder containing `index.html`, `scion-review.json`, and copies of `scion-review.css` and `scion-review-helper.js` from the authoring kit:

```html
<!doctype html>
<html lang="en">
<head>
  <meta charset="utf-8">
  <meta name="viewport" content="width=device-width, initial-scale=1">
  <title>Quarterly Proposal</title>
  <link rel="stylesheet" href="./scion-review.css">
</head>
<body>
  <main>
    <header data-review-id="hero" tabindex="0">
      <h1>Quarterly Proposal</h1>
      <p class="muted">Select text or right-click any card to leave feedback.</p>
    </header>

    <section class="grid">
      <article class="card" data-review-id="pricing-annual" tabindex="0">
        <h2>Annual Plan</h2>
        <p>$99 / seat / year, billed annually with one month included on renewal.</p>
      </article>

      <article class="card" data-review-id="pricing-monthly" tabindex="0">
        <h2>Monthly Plan</h2>
        <p>$12 / seat / month, billed monthly with flexible seat counts.</p>
      </article>
    </section>

    <section class="callout">
      <h2>Untagged Notes</h2>
      <p>Comments here stay local to this version until a tag is added and associated.</p>
    </section>
  </main>

  <script src="./scion-review-helper.js"></script>
</body>
</html>
```

Declare the static targets in `scion-review.json`:

```json
{
  "schemaVersion": 1,
  "targets": [
    { "tag": "hero", "file": "index.html", "label": "Hero header" },
    { "tag": "pricing-annual", "file": "index.html", "label": "Annual plan card" },
    { "tag": "pricing-monthly", "file": "index.html", "label": "Monthly plan card" }
  ]
}
```

Publish the folder as an artifact:

```bash
scion artifact publish ./proposal --entry index.html --title "Quarterly Proposal" --key quarterly-proposal
```

## Agent and CLI workflow

Agents and CLI users read, reply to, and upgrade HTML discussion threads with `scion artifact comments --html` using a **pinned** version reference (`scion://artifact/<id>@<seq>`).

### Read threads and exact comments

```bash
# List open threads projected onto v1
scion artifact comments --html scion://artifact/<id>@1

# List closed or detached threads
scion artifact comments --html scion://artifact/<id>@2 --closed
scion artifact comments --html scion://artifact/<id>@2 --detached

# Fetch one thread with all replies
scion artifact comments --html scion://artifact/<id>@1 --thread <thread-id>

# Fetch exact comment IDs (for example from an owner or mention notice)
scion artifact comments --html scion://artifact/<id>@1 --comment <comment-id-1> --comment <comment-id-2>
```

Add `--json` to any command for structured output.

### Reply without republishing

Post a plain-text reply directly to an open thread without publishing a new version. Provide a UUID `--operation-id` so retries are idempotent:

```bash
# Preview who will be notified (read-only)
scion artifact comments --html scion://artifact/<id>@1 \
  --thread <thread-id> --reply-to <comment-id> \
  --mention-author --mention user:<user-id> --preview-mentions

# Post the reply with explicit mentions
scion artifact comments --html scion://artifact/<id>@1 \
  --thread <thread-id> --reply-to <comment-id> \
  --body-file ./reply.txt --operation-id "$(uuidgen)" \
  --mention-author --mention agent:<agent-id>
```

- `--mention-author` is opt-in and resolves the author of the exact `--reply-to` comment (not automatically the thread root).
- Plain replies never subscribe prior authors; only the artifact owner and explicitly mentioned principals are notified.
- When replying against an older version `v1` after `v2` is published, pass `--checked-against 2` to confirm historical posting.

### One-time upgrade of an untagged element thread

If a reviewer commented on an untagged element in `v1`, the publishing agent can add a unique static `data-review-id` to that element, declare it in `scion-review.json`, publish `v2`, and associate the existing open thread once:

```bash
scion artifact comments --html scion://artifact/<id>@2 \
  --thread <thread-id> \
  --associate-tag forecast \
  --file index.html \
  --expected-revision 1
```

Only the agent that published the current target version (with publish access) may perform this association. The thread keeps its original `v1` provenance and follows `forecast` from `v2` onward.

## Operator rollout and rollback

Interactive HTML artifact reviews are controlled by the `hub.artifacts_html_reviews` server and web experiment (off by default).

### Enable

1. Ensure the Hub is running a build with the additive `artifact_html_*` tables migrated on all replicas (SQLite or PostgreSQL) and that artifact storage is configured.
2. Enable the experiment:
   - **CLI:** `scion hub experiments enable hub.artifacts_html_reviews`
   - **Web UI:** **Admin → Operations Settings → Experiments** → enable **Interactive HTML artifact reviews**.
   - **Config / seed:** set `hub.artifacts_html_reviews: true` in your Hub experiments configuration.

### Disable and roll back safely

Disable the experiment at any time via `scion hub experiments disable hub.artifacts_html_reviews` or the Admin UI:

- **New requests rejected:** All `/api/v1/artifacts/{id}/html-discussion*` routes immediately return `404` (`experiment_disabled`), and the web UI hides the HTML Review toggle.
- **Active streams closed:** Connected `GET /html-discussion/changes` SSE streams close on their next reauthorization tick with `event: revoked`.
- **Notice dispatch paused:** The background notice worker stops delivering HTML discussion notices while disabled.
- **Retention and deletion preserved:** Background expiration reaping (`ReapExpiredHTMLDiscussion`: 30-day pending drafts, 24-hour operation receipts and notices) and artifact deletion (`deleteArtifactTx`) remain active while the experiment is off so no orphaned rows accumulate.
- **Safe re-enable:** Re-enabling `hub.artifacts_html_reviews` restores the UI and API and resumes delivery only for eligible, unexpired notices whose recipients still hold read access.

See also [Using Artifacts](/scion/hosted/user/artifacts/) and the [Experiments reference](/scion/reference/experiments/#server-experiments-with-notes).
