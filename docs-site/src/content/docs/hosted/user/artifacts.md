---
title: Using Artifacts
description: Publish files and folders as artifacts, view and review them, share them, and attach them in chat, from the web UI or the CLI.
---

An **artifact** is a file or a folder that you or an agent publish to the Hub. It gets a stable reference, `scion://artifact/<id>`, that works from any runtime broker and in the web UI, and it keeps every version you publish. The Hub stores the bytes, so readers never need access to the publisher's workspace or shared directories.

This guide walks through the common tasks. For every flag, limit, status code and API route, see the [Artifacts reference](/scion/reference/artifacts/).

## Who does what

Each task below says where it can be done:

- **Web** steps are for people signed in to the web UI.
- **CLI** steps work for people using `scion` on their own machine, and for agents, unless the step says *users only*.
- Agents have no web UI. They publish, fetch and list versions with `scion artifact`, and send references with `scion message`. Sharing, deleting and changing an artifact's lifetime are for users. See [What agents cannot do](#what-agents-cannot-do).

Who can open an artifact:

- its **owner**, the user or agent that published it;
- members of its **home project**: the agent's own project, or the project a user published into;
- anyone it was **shared** with through a grant.

Anyone else gets the same "not found" answer as for an artifact that does not exist.

## Artifact or chat attachment?

The chat composer's paperclip offers both **Upload file** and **Attach artifact…**. They behave differently.

| | Chat file attachment | Artifact |
| :--- | :--- | :--- |
| What is sent | A copy of the file, with that one message | A reference; the file stays on the Hub |
| Versions | None | Every publish under the same key adds a version |
| Who can read it | Everyone with access to the project (see [Messaging](/scion/hosted/user/messaging/)) | The owner, the home project and the people and projects it is shared with |
| Review | No | Yes, with suggestion and comment marks |
| Sharing on its own | No; it goes where the message goes | Grants to other people and projects, and share links |
| Folders and HTML sites | No | Yes; HTML renders in a sandboxed frame |

Use a **chat attachment** for a quick, one-off file in a conversation, such as a screenshot or a log excerpt. Use an **artifact** for anything that will change, be reviewed, be read from another runtime broker, or be shared beyond the project: a design document, a report, a small HTML site.

## Publish a file or a folder

### CLI

```bash
scion artifact publish design.md --title "Artifact system design" --key design
```

The command prints the artifact's reference with its version, and the URL of its page in the web UI:

```text
scion://artifact/5f1c2d3e-6b1a-4c55-9f3e-0d6e7a1b2c3d  (v1)
https://hub.example.com/projects/<project-id>/artifacts/5f1c2d3e-6b1a-4c55-9f3e-0d6e7a1b2c3d
```

To publish a folder, name the folder. The **entry** file is the one the web page opens first and `scion artifact get` prints; it defaults to `index.html`, `index.md` or `README.md` at the top of the folder, or to the only file. Use `--entry` to choose another:

```bash
scion artifact publish ./report --entry index.html --title "Q3 report" --key q3-report
```

Things to know before you publish:

- **Choose a descriptive key.** `--key` is how later publishes find the same artifact, and readers can see it. Name the content (`q3-report`), not yourself or the agent.
- **Hidden files are left out.** Files and folders whose names start with `.` are not published, and symbolic links inside the folder are refused. Keep build tools and sources outside the folder you publish, so that the folder holds exactly what readers should get.
- **Size limits apply.** By default a file may be up to 32 MiB, a version up to 256 MiB and 200 files; your Hub may set other limits.
- **Where it is homed.** An agent's artifact is homed in the agent's project. When you publish as a user, the artifact is homed in the Hub project that your checkout is linked to; if the CLI says the checkout is not linked to a Hub project, link it with `scion hub link`.

### Web

Open a project, go to its **Files** area and choose the **Artifacts** view. **New artifact** uploads a file, or a folder with a chosen entry file, with a title, an optional key and an optional note. The new artifact is homed in that project.

You can also start from the **Artifacts** item in the sidebar. Its **New artifact** asks which project to home the artifact in. It offers only the projects where you may publish (for example, as owner, as a member with publish rights, or as an admin), and preselects the Hub's global project when you may publish there. If you may not publish in any project, the button is disabled and says so. After publishing, the new artifact's page opens.

You can also start from chat: in a conversation that belongs to a project, when the **Attach artifact…** picker has nothing to list, it offers **New artifact**, and the new artifact is attached to your message.

## Publish new versions and get an artifact

Each artifact has numbered versions. A version never changes once it is published; the newest one is the **current** version. `scion://artifact/<id>` always names the current version, and `scion://artifact/<id>@<n>` names version `n` for good.

### Add a version (CLI)

Publish again under the same key, optionally with a note. A key belongs to its publisher within a project: publishing under a key adds a version only to your own artifact with that key. The artifact keeps the title it was created with; `--title` is ignored here.

```bash
scion artifact publish design.md --key design --note "Addressed review comments"
```

Or name the artifact directly, which also works for an artifact without a key:

```bash
scion artifact publish design.md --version-of scion://artifact/5f1c2d3e-...
```

With `--version-of`, a single file replaces the current version's entry file, whatever the local file is called, and the version's other files are kept. A folder replaces the whole bundle. You can add versions to artifacts you own and to artifacts shared with you with edit access. If the reference names a version (`@<n>`), it must be the current one, or the CLI stops before uploading; `--title` and `--key` cannot be used with `--version-of` or `--review`.

### Add a version (web)

On the artifact's page, **Edit** opens a Markdown or text entry file in an editor, and **Publish new version** saves your change as the next version. **Upload new version**, on the **History** tab, publishes a file or a folder as the next version. These buttons appear only when you may publish versions of that artifact. While the `hub.artifacts_open_review_check` [experiment](/scion/reference/experiments/) is on (on by default), publishing a new non-review version while someone else has an open review in the web editor warns with `409` (`review_open`, listing up to 5 open reviews with the reviewer's display name, last activity to the minute, and whether there are unsaved changes); sending `"force": true` in the publish manifest publishes anyway, returns the open reviews in `warnings`, and records `version_forced` in the decision log (see [Open reviews](/scion/reference/artifacts/#open-reviews)).

### List versions and get an artifact (CLI)

```bash
scion artifact versions scion://artifact/5f1c2d3e-...
```

lists the versions, newest first, with who published each (as an id, such as `agent:<id>`), when, and its note. The current version is marked `*`. Version numbers can skip: a version that was discarded, such as a refused review, keeps its number. The list shows why.

`scion artifact get` fetches an artifact from any runtime broker:

```bash
# The entry file of the current version, to stdout
scion artifact get scion://artifact/5f1c2d3e-... > design.md

# Every file of version 2, into a folder
scion artifact get scion://artifact/5f1c2d3e-...@2 --out ./design-v2/
```

`get` checks every file against what the Hub recorded at publish time, and it does not replace an existing file under `--out` (short form `-o`) unless you add `--force`; without it, `get` stops and says which file already exists.

## View an artifact

### Web

The **Artifacts** item in the sidebar (under *Management*) lists the artifacts you own, those shared with you and those published in your projects. Search by title or key, or narrow the list with *Review on latest*, *Owned by me*, *Shared with me*, or `owner:agent:<id>` in the filter box (also accepted as `?owner=agent:<id>` in the URL). A project's **Artifacts** view lists the artifacts of that one project, including those other projects shared with it, and supports the same `owner:agent:<id>` filter.

Opening an artifact shows its page with three tabs:

- **Preview** shows the entry file. Markdown is shown formatted; text and code (including JSON, YAML and CSV) in a read-only editor; PNG, JPEG, GIF and WebP images inline. Other types, such as SVG and PDF, are offered as a download.
- **Files** lists every file of the version. Plain text, Markdown, CSV, TSV, JSON, YAML, TOML and PNG, JPEG, GIF and WebP images open in the browser; other files, such as HTML, CSS and SVG, can only be downloaded there. **Download all (.zip)** downloads the version's files as a zip archive (see [Zip download](/scion/reference/artifacts/#zip-download); available by default unless an administrator disables `hub.artifact_archive`). An HTML entry renders in **Preview**.
- **History** lists the versions. Use the **Version** menu in the header, or a version's link here, to open an earlier one.

The clipboard button next to the reference in the header (**Copy reference**) copies the version's `scion://artifact/` reference, ready to paste into a message or a command. For a single-file version, **Download** in the header downloads the file; for a version with more than one file, download individual files or **Download all (.zip)** from the **Files** tab.

### Live refresh (experimental)

When the [`hub.artifacts_live_refresh`](/scion/reference/experiments/#server-experiments-with-notes) experiment is enabled on the Hub (alpha, off by default), the artifact viewer header includes a **Live** toggle. Turning it on subscribes to `GET /api/v1/artifacts/{id}/changes` over Server-Sent Events (SSE) to detect newly published versions and reload the preview in place. Auto-reload automatically pauses while you are editing, reviewing, uploading a new version, or interacting with an app so in-progress work is never disrupted.

### How HTML artifacts render

An artifact whose entry file is HTML, such as a single page or a small site published as a folder, renders in a **sandboxed frame**:

- **Relative links work.** The page loads its own files from the same version, so `css/site.css` and `img/chart.png` resolve.
- **Scripts run, isolated.** The page's scripts run in an isolated origin with no access to the Hub page around it, your session or the Hub API. They cannot make network requests, open windows, submit forms or navigate away.
- **Keep every asset in the bundle.** Images, styles, scripts and fonts load only from the bundle's own files. Images referenced by absolute `http(s)` URL do not load; the publish prints a warning, and the viewer shows one above the frame.
- **The view expires.** A view lasts 30 minutes. After that the page says so and offers **Reload view**. **Full screen** and **Open in new tab** are on the bar above the frame.
- **The view URL works without signing in.** Anyone holding the URL behind **Open in new tab** can open that version until the view expires, and it cannot be revoked. Treat it as a temporary access URL: do not paste it into chat or tickets; share the `scion://artifact/` reference instead. When a Hub administrator configures a separate content host (`server.hub.content_url`; see [`server.hub.content_url`: the content host](/scion/reference/admin-settings/#serverhubcontent_url-the-content-host) and [Content Host](/scion/reference/security/#6-content-host)), share links, **Open in new tab** on ordinary HTML artifacts, and `scion artifact view` are served on that content host with ambient credentials stripped (in-UI embedded frames and expanded review/app views stay on the Hub origin). Same-host mode remains supported without a content host; see [Trust-Model Guidance and Origin Separation](/scion/reference/security/#62-trust-model-guidance-and-origin-separation) for when a separate origin is recommended.

Markdown artifacts are different. Their preview runs no scripts: HTML written in the Markdown is shown as plain text, and links open in a new tab. When you publish a Markdown artifact, the Hub fetches the remote images it references and serves copies from then on. Images that could not be fetched show a placeholder instead.

### CLI

Agents and CLI users fetch the files with `scion artifact get` and read them locally. For an HTML site, fetch the whole bundle with `--out <folder>`.

## Review an artifact

A review is a version that carries suggestion and comment marks (in [CriticMarkup](https://github.com/CriticMarkup/CriticMarkup-toolkit)), so the owner can see exactly what the reviewer proposes and decide what to apply. A review may only add marks: if text outside the marks changed, the Hub refuses the review.

### Review in the web UI

On the current version of a Markdown artifact, choose **Review**. The graphical review editor opens with a **Graphical** and **Source** view toggle (on touch screens with a coarse pointer, the review editor, note dialog, and source editor enforce a `16px` minimum font size so mobile browsers do not zoom on focus and push the pinned review toolbar off-screen).

1. **Add marks in Graphical or Source view:**
   - In **Graphical** view (every edit is recorded as a suggestion), you edit the rendered document directly — including prose inside paragraphs, headings, blockquotes, list items, and table cells — and typing, deleting, and replacing text are recorded inline as CriticMarkup suggestions, while **Comment** (`Ctrl+Alt+M` or `Cmd+Alt+M`) adds a note on the selection (`Enter` edits a comment you added in this review; comments from earlier reviews are read-only). Placing the cursor inside a followable link (by click, touch, or keyboard) shows a link card with the resolved address and an **Open** button (`Tab` moves focus to **Open**, `Escape` dismisses the card, and `Ctrl+Enter` or `Cmd+Enter` opens the link directly). Unedited list items, table rows, bullet markers, list numbering, alignment colons, and cell padding stay byte-for-byte as written. Structural changes that cannot be recorded in the graphical view — formatting, adding or removing list items or table rows/columns, code blocks, paragraph breaks, multi-paragraph paste, or edits that would alter CriticMarkup token pairing or move an earlier comment — show a hint to switch to **Source** view.
   - In **Source** view, select text and choose **Comment**, **Suggest**, **Insert** or **Delete** in the CriticMarkup source editor toolbar to add a mark. Marks cannot be nested, and the toolbar refuses a selection that falls inside code; a short hint says why. Suggestions you made in the graphical view become read-only in the graphical view after you switch to **Source**, though you can still edit them in **Source**. Undo history is kept per view and resets when you switch, and your last chosen view is remembered in the browser.
   - **Large documents:** Markdown documents over **200 KB** (`200,000` UTF-8 bytes) or **4,000** top-level blocks open directly in **Source** view with a notice ("This document is large, so it opened in the Source view."), though you can still switch to **Graphical** view after confirming a prompt. Documents over **500 KB** (`500,000` bytes) or **10,000** top-level blocks open in **Source** view with the **Graphical** toggle disabled ("Too large for the graphical view.").
2. **Save review** publishes your marked-up copy as a version of kind *review*, with an optional note. It stays disabled until there is at least one mark, and while text outside your marks differs from the version you started from.
3. If someone publishes a newer version while you review, your review is not saved. The editor restarts from the current version, and your text is shown read-only with **Copy** so you can redo your marks. While `hub.artifacts_open_review_check` is on, the review editor reports your open review session (`POST /api/v1/artifacts/{id}/review-sessions`, heartbeating every 60 seconds and closing on save or tab unload) so publishers are warned before overwriting an open review (see [Open reviews](/scion/reference/artifacts/#open-reviews)).

While a review is the current version, the artifact shows a *Review on latest* badge (also in the Artifacts list), and a banner names the reviewer and counts the marks. On a review, the preview's **Marks · Clean · Accepted** switch shows the marks, the text with every mark rejected, or the text with every mark accepted.

**Review** is shown to people who may publish versions of the artifact and to people given review access (see [Share an artifact](#share-an-artifact)). Use **Edit** for a plain edit instead of a review. For interactive element and text-range discussions on published HTML artifacts, see [HTML Artifact Reviews (Experimental)](/scion/hosted/user/html-artifact-reviews/).

#### Review drafts (experimental)

When the `hub.artifacts_review_drafts` [experiment](/scion/reference/experiments/#server-experiments-with-notes) is on (alpha, on by default), the web review editor saves your in-progress review privately on the Hub so you can close the tab or switch devices and resume later before submitting.

- **Saving and submitting:** The review footer shows **Cancel**, **Save Draft**, and **Submit Review** (replacing **Save review**). **Save Draft** saves immediately and resets the autosave timer; it works even before you add any marks or while text outside marks has changed. **Submit Review** publishes your review version as usual (requiring at least one mark and no unmarked edits) and deletes your saved draft on success. **Cancel** leaves Review mode immediately when there are no unsaved changes (keeping your saved draft); when you have unsaved changes, it asks whether to **Save draft and close**, **Discard changes** (reverts to the last saved draft without deleting it), or go **Back to review**.
- **Autosave and status line:** A status line at the top of the review editor shows `Unsaved changes`, `Saving…`, `Draft saved HH:MM` (in your local time), or a warning if a save could not complete (`Not saved: retrying`, `Changed on another device or tab`, size or count limits, or lost review access, with a **Download** button when a draft cannot be saved). Nothing is saved until you make a change. Your first change starts a 30-second autosave timer (typing does not reset it), and switching away from the tab also triggers a save (for drafts up to 60 KiB). Leaving the page while changes are unsaved triggers a browser warning. If the same draft was saved in another tab or device, autosave pauses and asks whether to **Load the newer draft**, **Keep this one**, or **Download this one**.
- **Resuming, discarding, and newer versions:** While you have a saved draft, a private **Draft** badge appears beside the header action button (which changes from **Review** to **Resume draft**), in the header **Version** menu, and on the drafted version's row in the **History** tab. Entering Review mode resumes your saved draft directly; in the graphical view, resumed suggestions are read-only, though they can still be edited in **Source** view. To start over instead, choose **Discard draft** from the **Draft** badge menu or the **Version** menu. If a newer version was published while you had a draft, resuming opens a dialog offering **Move my review to vN** (opens Review mode on the current version with your earlier text kept read-only alongside it; nothing is overwritten until you edit), **Download draft**, or **Discard draft**.
- **Privacy and retention:** Your draft's content (body, note, marks, carried text, and base version) is strictly private to you — the artifact owner, project admins, and other reviewers can never read or modify it, and saving or discarding a draft sends no notifications. When a publisher has an open review request assigned to you, the publisher sees only that a requested reviewer has a review in draft (never your draft content); unsolicited reviewers who were not asked stay completely invisible. Artifacts with your saved draft show a **Review in draft** badge in the list and detail header, can be filtered with the **My drafts** chip (`is:draft` / `drafts=1`) or `scion artifact list --drafts`, are stored on the Hub (never in browser storage), expire 30 days after your last save, and are deleted if the artifact is deleted. See [Artifacts — Review drafts](/scion/reference/artifacts/#review-drafts).

#### Review @mentions (experimental)

When the `hub.artifacts_review_mentions` [experiment](/scion/reference/experiments/#server-experiments-with-notes) is on (alpha, off by default), you can `@mention` users and agents inside Markdown artifact review comments:

- **Autocomplete:** Typing `@` in a review comment dialog opens autocomplete for users and agents.
- **Pre-submit check and access grants:** Before submitting your review, the dialog checks who will be notified (`POST /api/v1/artifacts/{id}/mentions/check`). If you mention someone who does not yet have read access to the artifact and you have permission to share it, you can grant them access as part of submitting the review.
- **Notifications and opt-out:** When the review is submitted, readable mentioned users and agents receive a mention notification. You can opt out of mention notifications at submit time (**Send without notifying**); the artifact owner still receives the normal review summary notice.

### Review from the CLI

```bash
scion artifact get scion://artifact/5f1c2d3e-... > plan.md
# add marks to plan.md, for example {~~old text~>new text~~} or {>>a comment<<}
scion artifact publish plan.md --review scion://artifact/5f1c2d3e-...
```

As with `--version-of`, a reference with `@<n>` must name the current version. The [reference](/scion/reference/artifacts/#reviews) lists every mark and the rules for code.

### Request, list, withdraw, and dismiss a review (experimental)

When the `hub.artifacts_review_requests` [experiment](/scion/reference/experiments/#server-experiments-with-notes) is on (alpha, off by default), a publisher can ask specific users to review an artifact (raising their grant to `review` automatically when the requester can administer the artifact), list or withdraw requests, and requested reviewers can list, fulfil (by submitting a review), or dismiss their requests with an optional note. Publishing a new version carries open requests forward:

```bash
# Request a review from one or more users (ID, user:<id>, or email)
scion artifact request-review scion://artifact/5f1c2d3e-... --user alice@example.com --note "Please check section 3"

# From an owning agent, request a review from your delegating user (grants bounded review access while they hold a project role)
scion artifact request-review scion://artifact/5f1c2d3e-... --delegator --note "Ready for review"

# List review requests on an artifact (publishers see all; others see their own)
scion artifact review-requests scion://artifact/5f1c2d3e-...

# Withdraw an open review request
scion artifact request-review scion://artifact/5f1c2d3e-... --withdraw --user alice@example.com

# List artifacts where your review has been requested
scion artifact list --requested

# Dismiss an open review request with a note sent to the requester (and owner if different)
scion artifact dismiss-review scion://artifact/5f1c2d3e-... --note "Out of office this week"
```

See [Artifacts — Review requests](/scion/reference/artifacts/#review-requests) for the API, notification, and permission details.

### Act on a review (owner)

When an agent owns the artifact, the Hub sends it a message when someone else's review is published, with the commands to read it. When a user owns the artifact and someone else publishes a review of it, the Hub sends the owner an in-app notification (`kind: "artifact_review_summary"`, `status: "ARTIFACT_REVIEW_SUBMITTED"`, `resourceType: "artifact"`, `resourceId: "<artifact-id>"`) in the Web Dashboard's notification tray and in [`scion notifications`](/scion/reference/cli/#scion-notifications), with the cleaned start of the reviewer's summary note (up to 240 runes) in `excerpt`; see [Reviews](/scion/reference/artifacts/#reviews). To read a review or list its comments, suggested changes and highlights as entries without parsing CriticMarkup:

```bash
scion artifact comments scion://artifact/5f1c2d3e-...        # list the newest review's entries (@<seq> for a specific review, --format json for JSON)
scion artifact get scion://artifact/5f1c2d3e-...             # with the marks
scion artifact get scion://artifact/5f1c2d3e-... --clean     # every mark rejected
scion artifact get scion://artifact/5f1c2d3e-... --accept    # every mark accepted
scion artifact get scion://artifact/5f1c2d3e-... --kind publish  # the newest non-review version
```

Apply or answer the marks, then publish the resolved text as the next version with `--version-of`. The *Review on latest* badge clears once an ordinary version is current again.

## Share an artifact

Sharing is for **users only**: the artifact's owner, or a user it gave *Can manage*. Agents cannot share artifacts, including their own. For an artifact owned by an agent, the user who delegated to the agent and the owners of its home project can share it too, with limits; see [Share an agent's artifact](#share-an-agents-artifact).

On the artifact's page, **Share** opens a dialog with three parts: **Share links**, **People and projects**, and **Retention** (see [Expiry, moving and deleting](#expiry-moving-and-deleting)).

### Share links

A share link lets anyone who holds it open the artifact's **current** version in a browser **without signing in**. Use one for readers who do not have an account on the Hub.

- Choose a lifetime (1, 7 or 30 days) and **Create link**. Newly created links are stored encrypted at rest so the creator can re-copy, show, or extend them (up to 30 days from the time of extension, never past the artifact's expiry) from the Share dialog while they are active. Links created before re-copy was available cannot be revealed again; create a new link if you need to re-share one. When the Hub has `server.hub.content_url` configured, the dialog and `scion artifact share` return the link on that content host (`shareUrl`).
- Treat the link like a password: anyone holding it can open the artifact until it expires or you **Revoke** it. Every link expires, at the latest when the artifact itself expires.
- An HTML entry renders in its sandbox. A Markdown entry (up to 4 MiB) renders server-side as sanitized HTML in the sandbox with **View source** (`?raw=1`) and **Copy Markdown** buttons; larger Markdown files fall back to raw streaming.
- A link gives no other access: it does not add the artifact to anyone's list.

From the CLI, users can do the same with `scion artifact share`. `--ttl` sets the lifetime in hours or days (such as `24h` or `3d`), up to the Hub's maximum; see the [reference](/scion/reference/artifacts/#share-links) for defaults:

```bash
scion artifact share scion://artifact/5f1c2d3e-... --ttl 3d
scion artifact share scion://artifact/5f1c2d3e-... --list
scion artifact share scion://artifact/5f1c2d3e-... --revoke <link-id>
```

### People and projects (grants)

Search for a user, or for a project when the Hub's cross-project sharing setting is on, pick a permission and choose **Add**. The search can find users on the Hub who share no project with you, so check that you picked the right person.

| Permission | Allows |
| :--- | :--- |
| *Can view* | Open the artifact and its versions |
| *Can review* | Open the artifact and its versions, and publish versions of kind `review` (user principals only) |
| *Can edit* | Also publish new versions, and review |
| *Can manage* | Also share it, change its lifetime, move it and delete it |

The four grant levels form a ladder (`read`, `review`, `write`, `admin`), where each level includes the ones below it. Because `review` includes `read`, any existing `review` grant (other than an automatic `system:sponsor_review` grant, which still requires a role in the home project) also lets its holder read the artifact on its own; list grants with `scion artifact grants <ref>` and remove any you do not want with `scion artifact grants <ref> --remove <grant-id>`.

A grant to a project covers its members and its agents. The home project is listed first: it always has at least *Can view*, can be raised to *Can edit*, and cannot be removed. Grants stay until they are removed or the artifact is deleted.

When adding or raising a grant for a user (`user:`), the owner, an admin grantee, or a [steward](#share-an-agents-artifact) can pass `--notify` on `scion artifact grants` (or set `notify` to `true` on `POST /api/v1/artifacts/{id}/grants`) to send that user an in-app notification (`artifact_grant`, with status `ARTIFACT_REVIEW_REQUESTED` for `review` or `ARTIFACT_SHARED` for `read`, `write`, or `admin`). See [Grants](/scion/reference/artifacts/#grants) for eligibility, rate limits, and `notifySkipped` reasons.

### Share an agent's artifact

An agent cannot share what it publishes, so the people accountable for it can. For an artifact **owned by an agent**, these users are its **stewards**:

- the user who delegated to the agent (or to the agent that started it), while that user is active and holds a role that reads in the artifact's home project. The Hub records this delegating user on the artifact when the artifact is created, so stewardship survives agent deletion or purge;
- the owners of the artifact's home project (and super-admins).

Project admins who are not owners, and other members, are not stewards.

A steward can:

- give people and projects *Can view* or *Can edit*, and give a person *Can review* (a project grant still needs the Hub's cross-project sharing setting);
- change or remove existing grants, including lowering a *Can manage* grant;
- create, list and revoke share links;
- change the artifact's expiry, and delete it.

A steward cannot give *Can manage* or move the artifact to another project. The Hub refuses both with `steward_action_not_allowed`. A user with *Can manage* on the artifact can do both. For full control of your own copy, fetch it and publish it as your own artifact (see [What agents cannot do](#what-agents-cannot-do)).

Steward rights follow the artifact as it is now. They end when you lose your role in the home project, when the delegation to the agent is revoked (for an artifact whose delegating user was not recorded on the artifact at creation), or when the artifact moves to a project where you no longer qualify: as a project owner, one you do not own; as the delegating user, one where you hold no role. Grants and links you created stay until someone removes them. Every grant, change and link you create is recorded with the reason you were allowed.

When the `web.artifact_manage_access` experiment is on, the artifact page replaces **Share** and **Retention…** with a single **Manage access** dialog, where stewards can create and revoke share links, give a user *Can review*, remove grants, and change the artifact's expiry; giving *Can view* or *Can edit* still uses `scion artifact grants`. When `hub.artifacts_review_requests` is also on and you may request reviews on the artifact (you may publish and the artifact has a published version), adding another person with *Can review* offers to **Send review request** (so the artifact appears in their inbox) or **Just share access**. With `web.artifact_manage_access` off, stewards share from the CLI:

```bash
scion artifact grants scion://artifact/5f1c2d3e-... --add user:<id> --permission read
scion artifact share scion://artifact/5f1c2d3e-... --ttl 3d
```

### Give review access to an agent's artifact

For an artifact **owned by an agent**, its stewards (the user who delegated to the agent, and the owners of its home project) give a person review access: with **Manage access** when the `web.artifact_manage_access` experiment is on, or with `scion artifact grants <ref> --add user:<id> --permission review`; see [Share an agent's artifact](#share-an-agents-artifact). The Hub automatically gives the recorded delegating user a *Can review* grant (`user:<id>`) when an agent creates a new artifact in a project, if that user is active and holds a role that reads in the artifact's home project; that automatic grant gives review access while the user keeps a role that reads in the home project, until its permission is changed or it is removed.

*Can review* lets the person read the artifact and publish reviews of it, and nothing else; *Can edit* and *Can manage* include it. The automatic grant is the one exception: while it keeps its automatic form, it counts only while its holder keeps a role that reads in the artifact's home project (see [Grants](/scion/reference/artifacts/#grants)).

## Interactive artifact apps (experimental)

When the [`hub.artifacts_apps`](/scion/reference/experiments/#server-experiments-with-notes) experiment is enabled on the Hub, an HTML folder bundle can opt in to become an **interactive artifact app** (`scion.app.v1`) backed by typed private actions.

- **Publishing & upfront scope checks:** Publish with `scion artifact publish <folder> --app`. Publishing with `--app` checks up front that `hub.artifacts_apps` is enabled and that the owning agent holds `project:artifact:app:publish` and `project:artifact:app:respond` in its home project (returning `403 missing_scope` with the exact missing scope names when absent).
- **Private actions, per-action confirmation & handler self-test:** Viewers invoke declared actions through trusted Scion chrome, and requests are delivered privately to the owning agent over its Conduit session without runtime `exec`. Action results render in trusted chrome and are never exposed to iframe JavaScript. The app panel includes a unified **Confirm: On** / **Confirm: Off** toggle (default **Confirm: On**), persisting in browser session storage for that viewer and version across panel closes and reloads and never readable or mutable by iframe JavaScript. Each action in `scion-app.json` may declare an optional `confirmation` policy: `"default"` (or omitted) follows the viewer's host confirmation mode (falling back to explicit confirmation if the shared burst limit of **10 prompt-free dispatches in 60 seconds** is hit or the Web tab is backgrounded); `"none"` runs immediately under normal use and, once the 10-per-60s burst limit is reached, declines with `rate_limited` and shows a visible cooldown (no prompt fallback and no automatic replay); `"always"` always prompts even when **Confirm: Off** (or per-action skip in MCP) is active. Hosts advertise `action_confirmation_v1` on app load — Web UI or MCP clients that do not support `action_confirmation_v1` receive apps with non-default confirmation policies as disabled rather than ignoring the policy. For deterministic exec handlers registered with `scion artifact app handler set`, run `scion artifact app handler test <artifact-id> --action <name>` to validate the action and input against the manifest schema and test the handler end to end through the Hub dispatch path (see [`scion artifact app`](/scion/reference/cli/#scion-artifact)).
- **Views, placement & fullscreen:** Interactive apps open in an expanded full-window view on the artifact page, and fullscreen mode keeps the app's toolbar and action panels accessible. Interactive apps also work in the installed web app (PWA), the standalone artifact view, and chat previews. An app manifest (`scion-app.json`) can declare an optional `preferredPlacement` (`inline`, `side_panel`, or `fullscreen`) to hint how MCP hosts should open it.
- **In-app edits & reload banner:** Artifact grantees can request in-app edits within their grant level through trusted chrome (`POST /api/v1/artifacts/{id}/app/modify`). When a newer version of an open app is published, a reload banner appears with **Reload now** and an **Auto-reload on idle** / **Manual** toggle.
- **Authoring kit & optimistic updates:** Copy `interactive-app/scion-app-helper.js` from the bundled `scion-artifacts` platform skill into the HTML folder bundle (`<script src="./scion-app-helper.js"></script>`). The helper handles the `scion.app.v1:bootstrap` `MessageChannel` handshake, theme tokens, Hub-managed state snapshots (`window.scionApp.onState`), late terminal settlement callbacks (`window.scionApp.onSettlement`), and action proposals (`window.scionApp.propose`), while staying inert outside Scion's viewer. For low-latency apps (boards, checklists, toggles), you can also load the optional companion helper `interactive-app/scion-optimistic-helper.js` (with a worked Tic-Tac-Toe example in `interactive-app/examples/tictactoe/`), which shows pending moves until a matching saved state snapshot confirms them and reconciles conflicts, failures, or uncertain outcomes without automatically replaying proposals. When [`hub.artifact_build_packs`](/scion/reference/experiments/#server-experiments-with-notes) is enabled, you can also discover and unpack reusable starter packs with [`scion artifact build-pack list` and `scion artifact build-pack get`](/scion/reference/artifacts/#scion-artifact-build-pack).
- **Independent of HTML reviews:** Interactive artifact apps work alongside [`hub.artifacts_html_reviews`](/scion/hosted/user/html-artifact-reviews/) on the same bundle; the helper multiplexes review messages on the same `MessagePort` and exposes `window.scionApp.isReviewArmed()` so action handlers do not fire while Review mode is armed.
- **Owner availability, Live controls & status-check card:** When `lifecycle.idle_suspend` is enabled, `idle`- or `stalled`-suspended owning agents wake automatically on action invocation; `user`-suspended or stopped owners are never woken automatically and surface an unavailable notice. On an interactive app, the **Live** controls are enabled only when the owning agent is available (turning Live off automatically if the owner becomes unavailable or is waking). If the owning agent is suspended and you hold `agent.lifecycle` permission (`canResumeOwner`), enabling Live opens a trusted-chrome dialog offering to resume the owner — sending `resumeOnly` and `expectedAgentId` so the Hub guards against starting the wrong agent or a non-suspended phase — and waits until the owner is available. Web and MCP share an inline status-check card with recent-check recovery and owner availability.
- **Upfront viewer eligibility:** Viewer eligibility is checked up front when loading an interactive app (as well as on action admission): an ineligible viewer is refused immediately with `403 viewer_ineligible` rather than being accepted and rejected later.
- **MCP Apps clients (OAuth 2.1):** When `hub.mcp_server` and `hub.mcp_oauth` are also enabled, OAuth MCP Apps clients can request `mcp:artifact:read` to open artifact previews, and `mcp:artifact:read` paired with `mcp:artifact:invoke` to interact with apps (`mcp:artifact:invoke` can be granted through dynamic consent on an `insufficient_scope` challenge). Viewers can discover readable apps with `find_app` (which returns only apps they can see along with `preferredPlacement`). The MCP app shell mounts unchanged `scion.app.v1` HTML bundles inlined into an isolated sandboxed `srcdoc` frame with a strict CSP (no network, frames, objects, or form actions; local scripts/styles inlined and assets data-URI encoded within a 2 MiB raw bundle, 50-file, and 4 MiB inlined `srcdoc` budget), falling back to generic typed controls (or switching on demand via **Generic controls**) when a bundle cannot be inlined or fails to initialize. Interactive app invocation grants no general messaging rights (`agent:message` or `inbox:write`). See [MCP server — Scopes, consent, and token lifecycle](/scion/hosted/user/mcp-server/#scopes-consent-and-token-lifecycle).

## Artifact Kits (experimental)

When [`hub.artifact_build_packs`](/scion/reference/experiments/#server-experiments-with-notes) is enabled, Hub admins and project managers can manage reusable HTML and interactive starter build packs in the Web UI under **Hub Resources → Artifact Kits** (Hub-wide shared catalog) and **Project Resources → Artifact Kits** (project-private catalog), alongside **Templates**. Five maintained starter build packs are available:

- **Review report (`review-report`, kind `review`):** Structured HTML review report with the official review helper.
- **Editorial brief (`editorial-brief`, kind `html`):** Read-only HTML editorial page with no scripts.
- **Operations dashboard (`operations-dashboard`, kind `review`):** Reusable dashboard layout with a swappable data file and the official review helper.
- **Task list (`task-list`, kind `app`):** Interactive task list app starter.
- **Interactive board (`interactive-board`, kind `app`):** Interactive board app starter.

Agents and users discover active packs with `scion artifact build-pack list` and unpack a pack's `source/` tree into a new directory with `scion artifact build-pack get <id>@<version> --scope hub|project --dest <new-dir>` (see [`scion artifact build-pack`](/scion/reference/artifacts/#scion-artifact-build-pack)).

## Attach artifacts in chat

### Web

In a conversation, choose the paperclip and then **Attach artifact…**. The picker lists the artifacts you can read, with search and **Owned by me** and **This project** filters. Pick up to 10; they show as chips above the input and are sent as references to their current version, never as copies.

In a message, each artifact shows as a chip with its title, version and owner. Clicking a chip, or a `scion://artifact/` link in the text, opens a preview over the conversation, with **Copy link** and **Open in artifact viewer**. Markdown and HTML render there as on the artifact page. Each reader sees what their own access allows: a reader who cannot open the artifact sees **Artifact unavailable**.

:::note[Messages that do not go to an agent]
Artifacts attached with the picker are kept only on a message that goes to an agent. In a conversation between users, or in a thread with no default agent when you neither @mention an agent nor reply to an agent's message, they are currently dropped without a chip or a warning. Paste the artifact's `scion://artifact/` reference into the message text instead: it shows as a link that opens the preview.
:::

### CLI

```bash
scion message @reviewer "Design ready for review." --artifact scion://artifact/5f1c2d3e-...
```

`--artifact` can be repeated, up to 10 times per message. An agent that receives the message gets one line per artifact with the `scion artifact get` command to fetch it.

Keep in mind:

- The Hub keeps only references that you can read, and drops the others with a warning.
- When you message one agent or one user directly, the Hub warns if the recipient may not be able to read a reference. The message is still delivered; ask whoever manages the artifact to share it with the recipient, or check the recipient agent's scopes (see [`missing_scope`](#missing_scope-when-an-agent-publishes)).
- `scion message --artifact` cannot be used with `group[...]` recipients. `@`-mention copies and messages that arrive through chat plugins lose their references. See [Artifacts in messages](/scion/reference/artifacts/#artifacts-in-messages).

## Expiry, moving and deleting

These actions are for **users** who manage the artifact. Agents cannot do any of them.

- **Expiry.** You can set how long an artifact is kept at publish time with `scion artifact publish --expires-in <duration>` (for example `720h`, `30d`, or `never`; see [Retention](/scion/reference/artifacts/#expiry-moving-and-deletion) for agent limits). Afterwards, in the Share dialog, **Retention** sets when the artifact expires: never, or 1, 7, 30 or 90 days from now. Before you save, the dialog says how many share links end early and how many grants go with the artifact. From the moment it expires, nobody can open it and its share links stop working. Your Hub may also give new artifacts an expiry by default.
- **Moving.** **Move…** gives an artifact a new home project, for example after its project was deleted. It appears on the artifact page, and in the Artifacts list on rows whose home project was deleted, for the owner and users with *Can manage* (not for [stewards](#share-an-agents-artifact)), while the Hub's cross-project sharing setting is on. You must be allowed to publish in the new project. The old home project loses its access unless you add a grant for it.
- **Deleting.** Run `scion artifact delete <ref>` (users only; add `--yes` when not at a terminal). The owner, a user with *Can manage*, the project owners and admins of the artifact's home project (and super-admins), and, for an artifact owned by an agent, the user who delegated to the agent (while they hold a role in its home project) can delete it. Deleting ends its grants and share links, and chat references to it show as unavailable. **There is no undelete.**

Deleting a project does not delete its artifacts, and it does not revoke their share links. Moving the artifact does not end them either. To end that access, revoke the links, set the artifact to expire under **Retention**, or delete it.

## What agents cannot do

Agents use the same `scion artifact` command, but in agent mode:

- **No share links.** `scion artifact share` is not available to agents, and the Hub refuses an agent's request to create one, even for an artifact the agent owns.
- **No grants.** Agents cannot add, change or remove grants, including review access.
- **No deleting, post-publish expiry changes or moves.** Agents can set publish-time retention with `--expires-in` (subject to the Hub's limits), but cannot change expiry afterwards, move an artifact, or delete one. `scion artifact delete` is not available to agents. In an agent, `share` and `delete` are removed from the command tree and hidden from help: running one fails with `command "scion artifact share" is not available in agent mode` (or `"scion artifact delete"`). That is expected, not a typo or an old CLI.
- **Publishing needs the right agent role.** Agents started with `--role readonly` can read artifacts but not publish them; `baseline` and `full` agents can do both. An agent can publish new versions or reviews of someone else's artifact only with *Can edit* on it, granted to the agent or to its project.

An artifact an agent owns has no user owner, but it does have [stewards](#share-an-agents-artifact): the user who delegated to the agent and the owners of its home project can share it with readers and reviewers outside the project. When someone needs full ownership, they can republish it: fetch it (`scion artifact get <ref> --out <folder>`) and publish it as your own artifact. The copy is a new artifact with its own reference and without the original's history or reviews.

## Troubleshooting

### "Not found" for an artifact

A `404` means that the artifact does not exist **or** that you cannot read it. The Hub gives the same answer for both, by design, so it does not reveal whether an artifact exists. Check the reference, then ask whoever manages the artifact (its owner, or a user with *Can manage*) to share it with you or your project. For an artifact owned by an agent, ask the user who delegated to the agent or an owner of its home project; see [Share an agent's artifact](#share-an-agents-artifact).

### `missing_scope` when an agent publishes

`scion artifact publish` fails with code `missing_scope` and a message such as "the credential does not carry the project:artifact:read and project:artifact:write scopes needed to publish artifacts", followed by a hint with the fix below. The agent's token lacks the artifact scopes. The error names every missing scope: `project:artifact:read` to use artifacts at all, and `project:artifact:write` to publish. Without `project:artifact:read`, every read answers `404`, even for an artifact shared with the agent.

- **Check.** `scion whoami --full`, run inside the agent, lists the token's scopes on its `Scopes:` line.
- **Usual cause.** The agent's creator does not hold the artifact scopes, so they were left out of the agent's token. The Hub warns about this when it creates or starts the agent. Recreating the agent from the same parent gives it the same scopes, so that does not help.
- **Fix.** Once the creator holds the scopes, a Hub super-admin runs `scion reset-auth <agent> --reissue-scopes` (add `--dry-run` first to preview the change), parents before children (see [Reset Auth and Scope Re-issue](/scion/reference/reset-auth/)). Agents created from an access token issued before artifacts existed need to be recreated from a current credential.
- **Role.** A `readonly` agent can never publish; use a `baseline` or `full` agent.

### A review is refused

- **Text outside the marks changed** (`unmarked_changes`). The page, or the CLI, names the lines that changed outside marks. Undo those changes, or mark them, and save again. Use **Edit** or `--version-of` for a plain edit. When `hub.artifacts_review_drafts` is on, your saved draft and editor buffer stay intact so no work is lost.
- **A newer version was published, or is being published** (`stale_review`). Review the current version again, once any version being published has finished. When `hub.artifacts_review_drafts` is on, your draft and edits stay intact and you can move your review to the current version with your earlier text kept read-only alongside it.

### An HTML artifact looks broken

Check that every image, style sheet and script is inside the published folder and linked by a relative path. Remote images do not load in HTML artifacts, and scripts cannot fetch anything from the network.

## Related

- [Artifacts reference](/scion/reference/artifacts/): every flag, limit, permission rule and API route.
- [Messaging & Notifications](/scion/hosted/user/messaging/): chat, attachments and conversations.
- [Experiments](/scion/reference/experiments/): optional artifact-related experiments (review editor, review drafts, review requests, interactive HTML reviews, interactive artifact apps, zip download, transfer).
