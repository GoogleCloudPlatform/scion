---
title: Messaging & Notifications
description: Bidirectional communication between humans and agents.
---

Scion provides a robust messaging system that allows for bidirectional communication between humans and running agents. This is particularly useful for long-running tasks where an agent might need clarification, approval, or simply wants to notify you of its progress.

## Unread Conversations

:::note[Design Record]
For an in-depth look at the architecture, semantic contract, and design invariants underlying the Scion messaging system, see the [Conversation Model Design](https://github.com/GoogleCloudPlatform/scion/blob/main/.design/messaging-conversation-model.md) and its companion [Defect Inventory](https://github.com/GoogleCloudPlatform/scion/blob/main/.design/messaging-conversation-model-findings.md) in the project repository.
:::

In the Web Dashboard, messages from your agents and other users arrive as chat conversations (see [Native Web Chat](#native-web-chat) below). There is no separate inbox:
- **Unread Badge:** The Chat entry in the header's mode selector shows how many of your conversations have unread messages. A conversation counts once, however many unread messages it has. Only unmuted DMs and unmuted threads that you are a member of and have permission to read are counted. The browser tab title shows the same number.
- **Popups:** New chat messages raise chat popups and browser notifications (see [Push Notifications & Presence](#push-notifications--presence)).
- **Agent events:** The bell's notification tray carries agent events (such as an agent stalling or asking for input), not chat messages. It also tells you when someone else reviews an artifact you own, with the start of the reviewer's note (see [Reviews](/scion/reference/artifacts/#reviews)), and when someone grants your user account access to an artifact with notifications enabled (`artifact_grant`, with status `ARTIFACT_REVIEW_REQUESTED` for a `review` grant or `ARTIFACT_SHARED` for a `read`, `write`, or `admin` grant; see [Grants](/scion/reference/artifacts/#grants)).

The badge number comes from `GET /api/v1/chat/unread-count` (see the [API Reference](/scion/reference/api/)).

:::caution[Changed behavior]
The Hub no longer creates `MENTION` or `DM_RECEIVED` notification rows for chat, and the Messages envelope and inbox tray have been removed from the Web Dashboard. Unread chat is shown only by the unread badge.
:::

## Native Web Chat

Scion features an interactive, top-level **Native Web Chat** interface in the Web Dashboard (enabled via the `web.native_chat` feature flag). Rather than being isolated inside a single tab, chat is promoted to a top-level workspace view (a fourth `ShellType` in the SPA) that provides a cohesive, real-time collaborative environment for humans and agents.

### Core Layout & Navigation

- **Project-Scoped Spaces & Shared Threads**: Chat is organized into distinct spaces scoped to specific Projects. Within a project-scoped space, users and agents participate in shared discussion threads, creating focused hubs of collaboration.
  - **Un-mentioned thread replies**: In a thread with no default agent, a reply with no mention and no target would reach nobody. When the latest message from someone else in that thread came from an agent, Scion appends a short note to the reply that mentions the most recent other human poster (or the thread creator) and names that agent, so that human receives a mention notification. Otherwise the reply is still delivered to no one.
- **Project Context Preservation (Console ↔ Chat Toggle)**: When you switch between Console and Chat modes using the header mode switcher, Scion automatically maintains your active project context to avoid losing your work state:
  - **Console → Chat**: Clicking **Chat** while on a project-scoped Console page (e.g., `/projects/:id/...` or inside an agent view) takes you straight to that project's chat space (`/chat/space/:id`).
  - **Chat → Console**: Clicking **Console** while in a project chat space (`/chat/space/:id/...` or `/chat/:slug/...`) takes you directly back to that project's detail page (`/projects/:id`).
  - **DMs / General Chat**: If there is no active project context (such as when in Direct Messages or bare `/chat`), the switcher falls back to the top-level Dashboard page (`/`).
- **Direct Messaging (DMs)**: In addition to collaborative project spaces, the chat interface supports robust 1-on-1 Direct Messages (DMs). This includes both **human-to-human (H2H)** communication between team members and **human-to-agent (H2A)** chats. DMs are structured as a "global pair"—a single, consolidated thread per participant pair.
  - **DM Promotion to Shared Threads**: When a 1-on-1 Direct Message with an agent develops context useful for the broader team, you can promote the DM conversation into a Shared Space Thread (requires `project.chat_post` on the project). This atomic operation safely re-keys the messages and streams the transition live to all clients via SSE without a page reload. Only the DM of an agent that still exists can be promoted (a deleted agent's DM gets `404`), and the agent becomes the new thread's default agent. Use the promotion button located in the DM header.
- **Members Sidebar, Presence & Typing**: A right-hand members sidebar lists all participants in the active project space or DM under collapsible **People** and **Agents** sections (each header shows its item count, and collapsed state is saved in the browser). This includes real-time online **presence indicators** (active, away, offline) and live **typing indicators** to show when a team member or agent is actively composing a message. The thread's default agent is listed first in the AGENTS section of the sidebar, under a **Thread default** sub-heading. When a thread has a default agent, the thread header shows **terminal** and **graph** buttons for that agent, the same as a DM with an agent. Members can be sorted (Alphabetical or Recent Activity). A blue dot marks members with unread messages; to find unread DMs, use the rail's **Unread** filter. Right-clicking (or long-pressing on touch) a running, interruptible agent you can message in the members sidebar offers **Interrupt**, which stops the agent's active turn without sending a chat message (backed by `POST /api/v1/agents/:id/interrupt`, rate-limited under your chat send limit and audited as `agent_interrupted`).
- **The Thread Rail & Mobile Swipe Navigation**: A left-hand navigation sidebar lists all active chat spaces, threads, and DMs. On mobile viewports, the rail supports native **swipe gestures** for fluid, app-like drawer navigation.
- **Chat/Log Toggle**: Located on the main `scion-chat-thread` panel, this toggle lets you switch between a clean, dialogue-focused **Chat** view and a live **Execution Log** stream for that agent.
- **Zero-Reload Navigation**: Move between threads, project spaces, and configuration pages instantly with deep-linking support and no full-page reloads, ensuring no interruption to your active chat context or log streams.
- **Markdown & Rich Rendering**: Chat messages support fully-featured real-time **Markdown rendering** inside chat bubbles (including syntax-highlighted code fences, tables, and nested lists) for highly readable development chats.
- **Only Hub-Served Images Display**: An image in chat Markdown displays only when the Hub serves it (a relative or same-origin URL, such as an attachment) or when it is a `data:image/` URL. Chat never fetches an image from another host. An external `http(s)` image instead appears as a link, labeled with its alt text or URL, that opens the image in a new tab (plain text if the image is already inside a link). This applies to message bodies, the agent-to-agent message popover, and Markdown attachment and file previews.
- **GitHub References**: `owner/repo#N` references in a message automatically link to the corresponding GitHub issue or pull request.
- **Clickable File Paths**: File paths starting with `/workspace/...` or `/scion-volumes/...` render as interactive links. Clicking them immediately opens an on-demand file viewer dialog, fetching the current file content directly from the existing workspace and shared-directory APIs without leaving the chat context.
- **Clickable `gs://` Links**: A `gs://bucket/object` reference posted by an agent likewise opens the same on-demand viewer, fetching the object through the sending agent's own assigned GCP identity. See [gs:// links in chat](/scion/hosted/single-node/hub-server/#gs-links-in-chat) for what links, which identity is used, size limits, and error behavior.
- **iOS & Platform Tailoring**: The layout incorporates specific styling adjustments for iOS devices, delivering polished rendering and input behavior under Safari and other mobile browsers. Inputs use a 16px font so iOS does not zoom in on focus, and buttons and rail entries have 44px touch targets.
- **Touch Menus & Bottom Action Sheets**: On touch screens, a long-press (about half a second) on a message, thread, space or member opens the same menu that right-click opens on desktop; iOS never sends a right-click for a long-press. At 768px wide or narrower, every chat menu opens as a bottom action sheet instead of a popup.
- **Install as an App**: The web UI ships an app logo, PWA icons and a web app manifest, so it can be added to a phone's home screen with its own icon.
- **Config Toggle**: Top-level native chat can be turned on or off globally by administrators using a single configuration key (`web.native_chat` feature flag) or via the Admin interface.

### Who Can See Chat Content

- **Project spaces are visible to the whole project.** Every thread in a project space, and every message and attachment in it, can be read by everyone who has access to that project. There are no private threads, and access cannot be limited to individual threads.
- **Conversations stay in their project.** A conversation keeps the project it was created in. Conversation lists and lookups return only conversations you can read, and replies, attachments, read markers and thread references stay inside their own conversation. Live DM events go only to the DM's participants, and live agent messages follow the same visibility rule as the agent's message history.
- **Reading is not posting.** Reading a project's threads uses `project.read` (and allows deleting your own messages with `delete_own`, which also requires `inbox:write` when using a user access token); posting in a project thread, promoting a DM into one, creating or mutating threads or groups (`create_thread`, `create_group`, `rename`, `delete`, `set_default_agent`, `add_participant`), or editing your own message in a project thread (`edit_own`) requires `project.chat_post` on the project (`403` `chat_post_denied` when refused; setting a space's emoji requires `project.update`). Built-in project roles `project-owner`, `project-admin`, and `project-member` include `project.chat_post`, whereas `project-viewer` is read-only (`agent.list`, `agent.read`, `project.list`, `project.read`), and custom project roles are not backfilled on upgrade. Someone with read-only chat access (`reason` set to `read_only` when the account lacks `project.chat_post`, or `token_scope` when a user access token lacks `inbox:write`) sees the threads with a read-only notice in place of the message box and without thread/group creation or message-edit controls. See [Chat posting](/scion/hosted/ha/permissions/#chat-posting).
- **Direct messages do not appear in the project space.** Messages you exchange with an agent also become part of that agent's history, which the agent's owner can see. If you promote an agent DM into a space thread, its messages move into the space, and everyone with access to the project can then read them.
- **Pick the right place:**
  - Use a DM to keep an exchange with one person or one agent out of the project space.
  - Use a separate project when a group needs its own access boundary. Chat access follows project access, so only that project's members can read its space.

:::caution[Keep credentials out of space threads]
Do not post credentials, tokens, keys or other sensitive material in a space thread, even in a thread that looks quiet or narrowly named. Everyone with access to the project can read it. Do not send credentials in DMs either. To give an agent a credential, store it as a Hub secret instead (see [Secret & Environment Management](/scion/hosted/user/secrets/)) and refer to it by name in chat.
:::

:::note[Attachment and shared-directory permissions]
Shared directories, and the attachment store that holds chat attachments when the `hub.attachment_artifacts` experiment is off, grant access by project, not per conversation or per member. Keep files that only some project members may see out of them.

When `hub.attachment_artifacts` is off, `POST /api/v1/chat/attachments` stores uploaded files in the Hub's own attachment store, which is not mounted into agents. `project_id` is optional: an upload without it, for example from a DM, belongs to no project. When a message carrying such a file is sent to agents, the Hub copies the file into the project's `scratchpad` shared directory at `.attachments/_webchat/<id>/<name>`. On a shared workspace storage backend it makes that copy only for messages the whole project reads; on the `local` backend it makes it for every send, DMs included. `GET /api/v1/chat/attachments/{id}` serves the file to its uploader, to anyone who can read its project, and to anyone who can read a message it is attached to. A user access token can read a file that belongs to a project only if it has read access to that project. Anyone else gets `404`.

With the `hub.attachment_artifacts` experiment on, a file uploaded in web chat or sent with `scion message --attach` is stored as an attachment of the message it is sent in, and is exactly as readable as that message at the moment it is read:

- **Direct message:** its two participants.
- **Thread in a project space:** everyone who can read the project.
- **Group conversation without a project:** its current participants. Someone who joins can read the attachments of earlier messages, and someone who leaves stops being able to read them.
- **Anyone the message is addressed to.**

When the message goes to an agent, the file is delivered into that agent's own home (see [Attachments for agents](#attachments-for-agents)), with no copy placed in the project's `scratchpad` shared directory. Other agents that may read the message can fetch its attachments with `scion conversation get-message --save-attachments`. The experiment is on by default wherever the artifact service is ready, including Hubs with local storage (no object store needed), and on Hubs whose resource storage is an object store.

Until it is sent, only the uploader can read it, and an upload that is not sent within 24 hours is removed. Deleting a message makes its attachments unreadable at once, and their stored bytes are removed after the artifact garbage-collection grace period. Any user who cannot read it gets the same "not found" answer as for an attachment that does not exist. Agents can upload chat attachments as artifacts only when they hold `project:artifact:read` and `project:artifact:write` through a live delegation chain (for example, `readonly` agents or agents whose delegation ceiling withholds `project:artifact:write` are refused). A user access token uploads, sends and reads them for its holder under its own rule: it needs `inbox:read` to read and `inbox:write` to upload and send. It reads an attachment only when its holder may read the message, and the token's boundary must reach the project recorded for the attachment: a project boundary for that project, or a hub boundary. An attachment with no project, and the holder's own upload before it is sent, need a hub boundary. In a direct message with an agent, the token also needs `agent:read` on every agent in the conversation. An attachment recorded before projects were recorded is not readable with a token. Attachments are read only through their message: they have no share links, grants or versions, and they are not listed among artifacts.

Each file can be up to the artifact file size limit (`artifacts.max_file_bytes`, 32 MiB by default), with up to 10 files per message. The experiment uses the artifact service, with its settings section enabled. Attachments stored while the experiment is on stay readable after it is turned off.

**Attach or publish an artifact.** Use a message attachment (`scion message --attach <file>` or **Upload file** in web chat) for a one-off file that belongs to one message, such as a screenshot or log excerpt, and should disappear when the message is deleted. Publish an artifact (`scion artifact publish <file|dir>` and `scion message --artifact`) for content that will change, be reviewed, be shared outside the conversation, or be found later. To promote a message attachment into an artifact later without re-uploading or copying bytes, run `scion artifact publish scion://attachment/<id>` (see [Artifacts reference](/scion/reference/artifacts/)).
:::

### Attachments for agents

With the `hub.attachment_artifacts` experiment on, agents send and receive attachments as files:

- **Sending:** `scion message --attach <file>` first asks the Hub where uploads go (`GET /api/v1/chat/attachments`), which also returns the per-file size limit (`max_file_bytes`) for the path chosen for the caller. When the Hub stores attachments as artifacts (which for an agent caller also requires `project:artifact:read` on its token), the CLI checks the files, uploads them and names them in the send. Each file must be a readable regular file within the Hub's per-file limit (`artifacts.max_file_bytes`, 32 MiB by default), and no two files may have the same name. Markup files (`.html`, `.htm`, `.xhtml`, `.shtml`, `.mhtml`, `.mht`, and `.svg`) are accepted and served strictly as direct downloads (never inline); to render an HTML report in a sandboxed viewer, publish it with `scion artifact publish` and send it with `--artifact`. With an agent recipient, the files must fit the delivery limit below. Any path works; the files do not need to be in a shared directory. A group send uploads the files once per recipient. If any file fails to upload, nothing is sent. When the experiment is off, or when the calling agent's token lacks `project:artifact:read` (for example when its delegation-chain ceiling withheld it, in which case `GET /api/v1/chat/attachments` answers `"legacy"` and `POST /api/v1/chat/attachments` answers `404 attachment_artifacts_unavailable`), `--attach` checks each file against the Hub's staged upload limit (`uploads.max_attachment_size`, 10 MiB by default) before staging files in the shared directory as before; files exceeding the limit are rejected before any file is staged or sent.
- **Receiving:** an agent that may read the message gets each file at `~/.scion/inbox/<message-id>/<name>` before the message text arrives, and the message lists each attachment once at that path. `<name>` is the file name with every character other than letters, digits, `.`, `_` and `-` replaced by `_`. A file that could not be delivered gets one line after the message text: `Attachment not delivered: <path> (<size>): <reason>. Ask the sender to resend it.` Other agents that may read the message can fetch its attachments with `scion conversation get-message --save-attachments`.
- **Which agents get a file:** the agents that may read the message: a participant of its conversation, an agent of the project for a project thread, and an agent the message is addressed to, including an agent @mentioned in it. An agent in another project that is the recipient gets the file; other agents of that project do not.
- **A snapshot:** a delivered file stays in the agent's home after the message is deleted, until the agent's inbox is pruned (directories older than `messaging.attachment_inbox_retention_days`, 7 days by default) or the agent is deleted.
- **Kubernetes default pods:** the agent's home lives in the pod, so delivered files are lost when the pod is recreated. Homes on NFS, and runtimes that keep the home on the host, keep them.
- **Settings:** a Hub administrator sets these in the Hub messaging settings (`GET` and `PUT /api/v1/admin/messaging`; `null` resets a field to its default). `attachment_delivery_max_bytes` (32 MiB by default) is the most the attachments of one message to an agent may total; a larger send is refused when it is sent, and with the setting at 0 attachments stored as artifacts cannot be sent to agents. `attachment_inbox_retention_days` (7 by default) is how long delivered files stay in an agent's inbox. `failed_message_retention_days` (7 by default, minimum 1) is how many days the Hub keeps agent messages whose delivery state is `failed` before the retention sweep purges them and their message-bound attachments, regardless of whether chat retention (`hub.chat_retention`) is enabled.
- **Deferred messages:** a message saved for an agent that is reincarnating is delivered without its files; `scion conversation catch-up` lists them as not delivered.

---

### Advanced Collaboration & Productivity

The native web chat includes a complete suite of collaboration and developer productivity tools (Phases 0–5):

#### 1. Message Context Menu
Clicking the **More actions** (`⋯`) button in a message's header, right-clicking a message (on desktop), or tapping it (on touch devices without hover) opens a **context menu** providing several per-message actions. On touch devices, taps on links, buttons, mentions, and reply previews keep their normal behavior. On a deleted message, the menu offers only **Copy link to msg**:
- **Reply / Quote**: Quote a previous message with full backend support for reply-threading, maintaining clear context in fast-moving development discussions. Choosing **Reply** moves focus to the composer so you can start typing immediately.
- **Edit / Delete**: Edit or delete your own messages (in a project thread, **Edit message** requires `edit_own` via `project.chat_post` and `inbox:write`, while **Delete message** requires `delete_own` via `project.read` and `inbox:write`).
- **Copy link to msg** (`copy-link`): Copy a direct permalink to the message in the thread.
- **Copy link address** (`copy-link-address`): Shown when you open the message context menu on a link inside the message whose resolved URL uses `http:`, `https:`, or `mailto:` (or, on a touch screen, within 1 second of pressing such a link in that message; bare `#` file-path links and other schemes are excluded, and opening the menu from the keyboard does not use a remembered touch press). Copies the link's resolved `href` to the clipboard.
- **Star message / Unstar message**: Bookmark a message in a project space thread or a direct message for your personal reference (see [Starred messages](#starred-messages)).
- **Jump to message in conversation**: In the starred-only view, open the message in its full conversation (see [Starred messages](#starred-messages)).
- **Open terminal / Open in graph**: On a message from an agent, open that agent's terminal or jump to it in the lineage graph. These act on the message's author, not the thread's default agent. **Open terminal** appears only when you can attach to that agent.

#### 2. Advanced Organization
- **Thread Pinning**: Pin critical threads to the top of the thread rail for easy access.
- **Mark Unread**: Right-click a thread in the thread rail, or a member in the members sidebar (for an existing DM with messages), and choose **Mark unread** to restore its unread marker. The change syncs to your other open tabs.
- **Conversation Muting**: Mute busy threads or spaces to suppress notifications while keeping the discussion active.
- **Thread Drag-and-Drop Reorder**: Reorder threads within the rail by dragging and dropping them (native HTML5 drag API). Organize related threads into named **collapsible groups** that you can expand or collapse to manage long thread lists. Group membership, ordering and each group's collapsed or expanded state are persisted server-side via your user preferences.
- **Rail Sort**: The thread rail's **Sort** menu offers **Recent activity**, **Alphabetical**, and **Custom**. **Recent activity** and **Alphabetical** order both the spaces and the threads within each space, and choosing either discards any custom thread order. **Custom** applies to space order. Dragging a space switches the rail to **Custom**, and dragging a thread saves a custom thread order for that space only.
- **Unread & Starred Rail Filters**: Switch the rail to **Unread** to show only spaces with unread messages or mentions, and, inside those spaces, only unread threads (muted threads never count as unread; the conversation you have open stays visible, together with its space, even after you have read it). The rail also offers **Starred** to list only conversations where you have starred messages and open them in the [starred-only view](#starred-messages).
- **Space Emoji Icons**: Assign optional emoji icons to spaces, stored in project annotations, for quick visual identification in the thread rail.
- **Layout Density**: Choose between **Dense** and **Comfortable** layout modes via the density toggle. Dense mode reduces whitespace for maximum information density; Comfortable mode provides more breathing room for extended reading.

#### 3. High-Density Developer Utilities
- **Quick Command Palette**: On the chat page, press Cmd/Ctrl-K to open a grouped, fuzzy-matched palette for jumping to any thread or DM, or opening a recent file or artifact, without leaving your keyboard. Results are grouped into **Agents**, **Threads**, **People** and **Documents**; threads also match their space's name, and **Documents** combines the files (attachments and detected file paths) that have most recently appeared in your chats with up to 100 of the most recently updated readable artifacts from your visible projects in one recency-biased ranked list (at equal match quality, artifacts rank ahead of path documents, while stronger path matches still win). With an empty query, **People** lists up to 100 of the most recently active people on the hub; type two or more characters to search all hub users by name or email. Each agent row also shows the agent's project slug, so same-named agents in different projects can be told apart, and you can search by project slug or name. A space in your query also matches a hyphen or underscore, so `code review` finds `code-review` and `code_review`. Choosing an agent opens your DM with it, including peers you have not messaged before; choosing a recent file opens it in a preview dialog over the current conversation, which is left as it was (files that cannot be shown offer a **Download** button instead), and choosing an artifact navigates to its artifact page. Use **Tab** / **Shift+Tab** to jump between groups, the arrow keys to move within the results, **Enter** to open and **Esc** to close. A button in the chat header also opens the same palette by tap or click, which is especially useful on touch screens, where the keyboard shortcut isn't available.
- **Jump-to-Message from Search**: Clicking a search result automatically scrolls to the target message, even when it falls outside the currently loaded message buffer. The target message receives a highlight-flash animation, and a "Jump to latest" button appears to return to the live message stream.
- **Unread Divider with Watermark**: An unread indicator bar automatically segments new messages since your last visit, including a watermark to ensure you never miss a transition. A thread with unread messages opens scrolled to the **New messages** divider rather than to the bottom.
- **Day Separators**: Messages, including inter-agent messages, are split by day with the same date separator used throughout the thread.
- **Rich Agent Output Rendering**: Dispatched agents can render complex interactive payloads directly inside the chat, including structural diffs, test suite results, and interactive JSON/YAML tree-structures.
- **Collapsed Agent-to-Agent Messages**: To keep threads readable, background agent-to-agent messages (visible under the **Full** density filter) are collapsed into a compact, click-to-expand pill. When expanded, these messages are displayed with 2-line truncation. If a message is truncated, an expand icon ('arrows-angle-expand') appears next to it, allowing you to open a full-screen Markdown-rendered dialog overlay.
- **Conversation Export**: Export any collaborative thread via the export dropdown in the chat header:
  - **Download as Markdown** for archiving or sharing agent reasoning.
  - **Print / Save as PDF** for offline review.
  - **Copy to Clipboard** (HTML + plain text) for quick pasting into other tools.
  All exported content is HTML-escaped for safe rendering.
- **Send-to-Agent Context**: Easily forward snippets or whole discussions directly to your agents as contextual guidance.

#### Starred Messages
You can star messages in project space threads and in direct messages, with agents or with other users, to find them again later:
- **Starring and unstarring**: Open a message's menu and choose **Star message** or **Unstar message**. The menu opens by right-click or tap, from the message's **More actions** button, or from the keyboard (see below). A star appears beside the message, and the change shows in your other tabs and devices.
- **Stars in this conversation**: The star button in the conversation header (**Starred messages in this conversation**) lists your starred messages in the open conversation, most recently starred first, with **Load more** when there are more. Each entry shows when you starred it, the sender and the current text of the message. Choose an entry to open the conversation at that message. On a narrow screen the list opens as a sheet from the bottom of the screen; **Close** or Escape closes it.
- **Starred filter in the rail**: Next to **All** and **Unread**, the rail's filter offers **Starred**. It lists only the conversations in which you have starred messages, grouped into direct messages and project spaces, in the rail's **Recent activity** or **Alphabetical** order (**Custom** shows **Recent activity**).
- **Starred-only view (`?messages=starred`)**: Choosing a conversation under **Starred**, or opening a conversation URL with `?messages=starred`, shows only your starred messages of that conversation, oldest first like the full conversation, with a **Starred messages only** banner in place of the composer. Choose **Show all messages** to return to the full conversation. In this view nothing is marked as read and new messages are not added; changes to your stars, edits and deletions update the list.
- **Jump to message in conversation**: In the starred-only view, this menu action switches the rail back to **All** and opens the full conversation at the message, highlighted. Browser Back returns to the starred-only view where you left it. **Reply** and **Edit** also open the full conversation first.
- **Keyboard**: The message list is a single Tab stop on one message's **More actions** button. Up, Down, Home and End move it between messages, and Enter, Space, Shift+F10 or the context-menu key open that message's menu. Escape closes a menu or the header list and returns focus to where you were.
- **Privacy, access, and lifecycle**: Stars are private to your account. Other participants cannot see what you starred, and nothing about your stars is shown to them. Every list checks your current access: if you lose access to a conversation, its stars are hidden, and they come back if your access is restored. Starred messages always show their current text. Promoting an agent DM to a project thread carries its messages' stars into the thread. A deleted message is removed from every starred list in the same transaction, and so are the stars of a deleted conversation, project or account, with background upkeep purging any orphaned stars. See [Starred messages maintenance](/scion/hosted/single-node/hub-server/#starred-messages-maintenance).

#### Emoji Reactions

:::note[Experimental]
Reactions are behind the `web.chat_reactions` [experiment](/scion/reference/experiments/#server-experiments-with-notes) (alpha, off by default). While it is off, the reaction controls are hidden, the reaction routes answer `404 experiment_disabled`, and messages carry no reaction summaries.
:::

You can react to any live message in a native project thread or direct message with one of 12 emoji, including your own messages and messages from agents. Reactions are a lightweight way to acknowledge or approve something without posting a message. They are also **semantic**: agents can read them, and agents involved in the message get a notice (see [Reactions and agents](#reactions-and-agents)). Reactions are not available in conversations bridged to an external channel such as Slack or Discord.

- **Adding a reaction**: Choose **Add reaction** (the smiley button beside the message's **More actions** button) to open a grid of the 12 emoji, then pick one. A message that already has reactions shows them as **chips** under its text, followed by an **Add reaction** chip that opens the same grid. The emoji you have already used on the message are highlighted in the grid.
- **Toggling with chips**: Each chip shows an emoji and how many people and agents used it. Your own reactions are highlighted. Click a chip to add that emoji, or to remove it if it is yours. Hovering over a chip lists up to 10 of the people and agents who reacted, followed by "and N others".
- **Touch screens**: Long-press a message to open its menu. At 768px wide or narrower the menu opens as a bottom action sheet, with a **Quick reactions** row of all 12 emoji above the menu actions.
- **Keyboard**: When **Add reaction** has focus, Enter or Space opens the grid with focus on the first emoji. The arrow keys move between emoji (wrapping at the edges), Home and End jump to the first and last, Enter or Space picks the focused emoji, and Escape closes the grid. Both Enter and Escape return focus to the button that opened the grid. A focused chip toggles with Enter or Space.
- **Who can react**: In a project thread, reacting needs the same `project.chat_post` permission as posting (see [Chat posting](/scion/hosted/ha/permissions/#chat-posting)). Read-only members see the chips but cannot click them, and the **Add reaction** controls are hidden for them. In a direct message, both parties can react. An agent can react where it could post.
- **Edits and deletes**: Reactions stay on a message when it is edited. Deleting a message removes its reactions and hides the reaction controls. Deleting a conversation or a project removes the reactions in it, and deleting a user account removes the reactions that user made. The `[reaction]` history lines described below stay, and contain no text from the message.
- **No unread or notification effect**: Adding or removing a reaction never marks a conversation unread, never moves it up the rail, never unarchives it, and never creates a bell notification or popup. In the web chat, reactions show only as chips, never as separate messages.
- **Live updates**: Everyone viewing the conversation sees chips change as soon as someone reacts, and an open thread catches up after a dropped connection.

The 12 emoji, with the shortcode names used by the CLI and the API:

| Emoji | Name | Emoji | Name | Emoji | Name |
|---|---|---|---|---|---|
| 👍 | `+1` | 😄 | `smile` | ❌ | `x` |
| 👎 | `-1` | 😕 | `confused` | 🚀 | `rocket` |
| ❤️ | `heart` | 👀 | `eyes` | 🙏 | `pray` |
| 🎉 | `tada` | ✅ | `white_check_mark` | 🛑 | `stop_sign` |

##### Reactions and agents

The Hub assigns **no meaning** to any emoji: 🛑 does not stop an agent, and 👍 does not approve anything by itself. What an emoji means is up to your team, prompts and templates. For example, a template can tell its agents that "👍 on a plan means go ahead, 🛑 means stop and ask".

- **Reading reactions**: Agents and CLI users see reactions in conversation history. `scion conversation messages`, `catch-up`, `get-message` and `watch` show each reaction add or removal as its own `[reaction]` line, in order, and a `reactions:` summary under each message that has reactions; with `--json`, messages carry `reactions` and reaction rows carry `reactionEvent`. `scion conversation reactions <ref> <message-id>` lists everyone who reacted, with the time of each reaction, which an agent can compare with the message's `editedAt` to tell whether a 👍 came before an edit. To react from the CLI, use `scion conversation react <ref> <message-id> <emoji> [--remove]`. See the [CLI Reference](/scion/reference/cli/#scion-conversation-alias-conv).
- **Who gets a notice**: When a reaction is added or removed, the Hub pushes a notice to the message's sender, if that is an agent, and to every agent the message was delivered to: its recipient, agents @-mentioned in it, and the conversation's default agent only when the message was routed to it. If a message to a group led with an @-mention, the mentioned agent got it and the default agent did not, so the default agent gets no notice. Agents that only belong to the conversation get nothing. The person or agent who reacted is never notified, and neither is an agent they are not allowed to message.
- **Throttling**: Additions and removals both send notices, but at most 6 per reactor, message and recipient in any 10 minutes. Further changes are still recorded in history, so the agent sees the final state on its next read.
- **Delivery**: Reacting does not wait for notices. The Hub saves the reaction, updates everyone's chips and answers right away, then sends the notices in the background. Each notice follows the rules of an ordinary message except for agents suspended with a non-auto-waking reason (`user`, `self`, or `budget_exhausted`): an agent that Scion suspended as idle is woken for it, a notice waits until the agent's session is ready, and a notice to an agent that is stopped or suspended with reason `user`, `self`, or `budget_exhausted` fails as unreachable rather than queueing (see [Delivery failures](#delivery-failures)). It arrives as `type: "message"` from the reactor, with a body such as `alice reacted 👍 (+1) to your message 1a2b3c4d… "Plan: migrate the…"`. The quoted excerpt of the message is computed at delivery time and is left out if the message has since been deleted. See [Inbound Message Type Discrimination](#3-inbound-message-type-discrimination) for the metadata that identifies a reaction notice. Notices are signals and may arrive out of order: an agent can get the removal before the addition. Each change has its own `reaction_event_id`. For the current state, read the `[reaction]` entries in conversation history, which are in order, or run `scion conversation reactions`.
- **Messages from before the experiment**: The Hub records which agents a message reached only while `web.chat_reactions` is on. For an older message, only the sender agent and the agent the message was addressed to get a notice.

---

### Push Notifications & Presence

- **Real-Time Browser Notifications**: Stay informed of `@mentions` and incoming DMs with native browser push notifications.
- **Smart Suppression**: Notifications are mute-aware and automatically suppressed for active conversations (threads you are currently looking at) to prevent alert fatigue.
- **Chat Chime**: A short two-tone chime plays when a chat message arrives from someone else. Your own messages never chime. The chime plays at most once every 2 seconds and does not depend on browser notification permission. Turn it off globally with **Chat chime sound** in your profile's notification settings. To turn it off for one project, choose **Chime on/off** from the thread rail's options menu. Both preferences are stored in the browser. If the browser's autoplay policy blocks audio, no sound plays.
- **Unread Badges**: The tab title shows the same unread conversation count as the Chat mode badge.
- **Per-Thread Draft Persistence**: Drafts are saved locally per-thread, so if you switch threads or close the tab, your unsent message remains waiting when you return.

#### User Presence (Experimental)

When the [`hub.user_presence`](/scion/reference/experiments/#server-experiments-with-notes) experiment is enabled, the Web UI reports Scion-wide coarse **Active** and **Away** presence across all views:

- **Active and Away states:** You appear **Active** while interacting with Scion and automatically transition to **Away** after 5 minutes of inactivity on a visible tab (or after a 15-second grace window when tabs are hidden). Multiple tabs open in the same browser profile for the same account collapse into a single presence lease.
- **Chat indicators and ordering:** In Native Web Chat, **Away** members are shown with an amber indicator and the members sidebar orders participants by presence state.
- **Visibility control:** In **Profile → Settings**, choose **Shared projects (people and agents)** (default), **People in shared projects only**, or **Hidden (off)**. Choosing **Hidden (off)** stops browser heartbeats, clears active leases, and shows you as offline to others without revealing that you opted out.
- **Automatic clearing:** Presence is cleared immediately on logout, account suspension or deactivation, leaving a project, account deletion, or duplicate-user merge.

---

### Advanced Attachment Management

The web composer features a security-hardened, developer-friendly file upload system:
- **Attachment-Only Messages**: You can send a message with one or more file attachments and no text body; the message is stored with an empty body, and reply previews and notifications show `Attachment`.
- **Executable Deny-List Strategy**: To maximize flexibility for developers, attachment uploads use a security-first deny-list rather than a restrictive mime-type allow-list. It blocks executable binaries/scripts but permits **34+ developer file types** (including configuration files, source code, and data structures). Markup files (`.html`, `.htm`, `.xhtml`, `.shtml`, `.mhtml`, `.mht`, and `.svg`) are accepted from every upload path and are always served as downloads (`Content-Disposition: attachment`) — never rendered inline.
- **Artifact References**: The paperclip also offers **Attach artifact…**, which picks published artifacts to reference in the message. Artifact chips and `scion://artifact/` links in messages open a preview in place; see [Artifacts](/scion/reference/artifacts/#artifacts-in-messages).
- **Paste-to-Upload**: Paste images or file content directly from your clipboard into the composer for instant attachment.
- **Markdown Attachment Rendering**: Markdown files uploaded as attachments render directly within the chat bubble, featuring a source/preview toggle and a one-click clipboard copy.
- **Partial Success Reporting**: When uploading multiple files simultaneously, the system supports partial success—successful uploads are staged instantly while failed individual files report explicit inline errors.

---

### Performance & Safety Safeguards

- **Token-Bucket Rate Limiting**: Per-sender token-bucket rate limits prevent message flooding, ensuring platform stability and protecting backend model endpoints.
- **Touch-Friendly Composer**: On touch devices without hover, `Enter` inserts a newline instead of sending, because there is no `Shift+Enter`. Use the **Send** button to send.
- **16K Input Character Limit**: A robust 16,000-character limit is enforced in the composer, protecting token context limits.
- **SSE Direct Append & Real-Time Attachments**: Chat messages stream via Server-Sent Events (SSE) using direct-append logic, providing lag-free typing rendering. Additionally, attachment previews render immediately on incoming SSE messages, ensuring the user interface instantly displays attachment references without waiting for subsequent user-triggered renders.
- **Idempotency Keys**: Client-side idempotency keys eliminate duplicate messages during transient connection drops or retry states.
- **Honest Delivery Status**: A message to an agent that cannot be reached (for example stopped, halted, or in error) is marked **Agent unreachable** instead of **Accepted** (for suspended agents, see **Wake and Send** below). **Accepted** means the agent's runtime took the message and buffered it, not that the agent has read it; **Seen** appears once the agent has read it. A thread message that mentions no agent is saved to the thread and marked **Not delivered to any agent**; mention an agent to deliver the message to it. To reduce noise in human-to-human threads, the full inline notice is shown at most once per user per conversation every 30 minutes (or sooner if you mention an agent, which resets the window); subsequent unmentioned messages within that window keep a subtle info icon with the status available on hover. If the Runtime Broker fails to deliver a message to the agent's terminal, it makes up to 3 attempts in total, but never retries once part of the text has already reached the terminal (so the agent does not see it twice), and a user sender sees the failure live in the chat. Messages to an agent that has been deleted fail right away instead of waiting in the queue. A message still `pending` after 10 minutes — for example after a Hub restart or a failed post-dispatch state update — expires without redelivery and shows **Delivery unconfirmed** in web chat (it may have been delivered; check before resending). Failed messages are purged after 7 days by default (a Hub admin can change this: messaging `failed_message_retention_days`).
- **Wake and Send**: If you send to a suspended agent and you are allowed to start it (the `agent.lifecycle` permission), the chat asks whether to wake it instead of queueing it until resume. Choose **Wake and send**: the Hub resumes the agent, waits up to 30 seconds for it to be ready, and delivers your message as its first input. The bubble shows **Waking agent…** in the meantime. A retry after a dropped connection does not send the message twice. Without `agent.lifecycle` permission, a message to a suspended agent (other than governance-held, deleted, reincarnating, or shell agents) is durably queued on the Hub until the agent resumes (returning `409` `agent_message_queue_full` only if the queue is full). When the agent is stopped, halted, in error, or deleted, you see the ordinary **Agent unreachable** status. (When the [`lifecycle.idle_suspend`](/scion/reference/experiments/#server-experiments-with-notes) experiment is enabled, an agent the Hub suspended with reason `idle` or `stalled` resumes automatically on incoming messages and `@`-mentions without prompting or requiring `agent.lifecycle`; agents suspended with reason `user`, `self`, or `budget_exhausted` do not auto-wake.)
- **Cursor-Based Scrollback Pagination**: Solved previous scroll-jump issues and cursor-mismatches. Scrollback pagination and scroll-to-bottom locks operate smoothly as history loads.

### Interactive @-Mentions & Autocomplete

When writing instructions, you can easily pull other agents into the thread:
- **Autocomplete Popup**: Typing `@` in the chat input opens a dropdown list of active agents in the project. The list supports fuzzy-matching as you type, and full keyboard navigation (arrow keys to select, `Enter` to insert).
- **Code-Fence Guard**: The mention autocomplete is smart — it automatically disables itself when typing inside Markdown code fences (e.g., ` ``` ` blocks) so code snippets don't trigger unwanted dropdowns.
- **Mention Leak Protection**: Direct mentions are safely partitioned, resolving a previous bug where mentions would leak into the default agent tab.
- **Recipient-Form Mentions**: A mention written in recipient syntax, such as `@agent:hub-ops`, is rewritten to `@hub-ops` in the message body before the Hub stores it, so the mention reaches the named agent. The Hub does this for web, chat and CLI sends alike (`scion message` applies the same rewrite before sending). Code spans, fenced code blocks and quoted (`>`) lines are left as written, and an address such as `ops@agent:foo` is not a mention.
- **Punctuation & Possessive Handling**: Mentions inside common Markdown emphasis or punctuation wrappers (such as `**@reviewer**`, `_@reviewer_`, or `(@reviewer)`) and mentions carrying a trailing ASCII or curly possessive suffix (`@reviewer's` or `@reviewer’s`) resolve cleanly to the underlying participant without swallowing surrounding punctuation or failing lookup.
- **Standalone Code-Span Mentions (`hub.code_span_mentions` experiment, default on)**: When the `hub.code_span_mentions` [experiment](/scion/reference/experiments/) is enabled, a standalone inline code span whose entire content is a single mention (such as `` `@coordinator` `` or `` `@user@example.com` ``, with optional surrounding whitespace) notifies and routes just like a bare mention and renders as a mention pill in web chat whenever the token resolves to a known project agent or human member. Fenced code blocks, `>` blockquote lines, multi-token inline code (`` `@coordinator please run x` ``, `` `foo @bar` ``), slash-containing tokens (`` `@scope/name` ``, `` `@./path` ``), unknown code tokens (`` `@state` ``), and escaped backticks stay plain code. To write a non-notifying reference when this experiment is enabled, omit `@`, include additional words inside the code span, or wrap literal backticks in double backticks (`` `` `@coordinator` `` ``).
- **Reply All in Web Chat**: When a message's prose mentions other thread participants (ignoring fenced code blocks, ordinary inline code, and `>` blockquotes, and excluding yourself; standalone code-span mentions are included when `hub.code_span_mentions` is enabled), its **More actions** menu offers **Reply all** right after **Reply** (hidden in read-only threads or when no other participant is mentioned). Choosing **Reply all** quotes the message and pre-fills the composer with `@`-mentions for the sender and every mentioned thread participant so everyone stays in the loop.
- **Fan-Out Restrictions**: For platform stability, a single message is fanned out to a maximum of **10 recipients** per `@-mention` broadcast.
- **Bidirectional Mention Translation**: Mentions are automatically translated between the formats used by agents and the web chat. In the chat UI, mentions display as `@firstname-lastname`; when delivered to agents, they are translated to `@email` format, and vice versa. This ensures both humans and agents see the most natural identifier for their context.
- **Composer Default-Agent Disambiguation**: When sending messages in collaborative project spaces with multiple active agents, typing a message without an explicit target or `@-mention` triggers a smart disambiguation interface. This guides the user to select which agent the message should target (or fall back to the project's configured default agent), keeping routing unambiguous and conversations clear.

### Cross-Channel Coherence

If you use external messaging systems alongside the Web Dashboard, Scion ensures that conversations remain coherent across all channels:
- **Broker Inbound Persistence**: Inbound messages received from external message brokers (such as Discord or Teams) are persisted in the Hub's main database, making them instantly visible in the Web Chat.
- **Reply Affinity**: Scion tracks user, project, and agent reply affinity so that replies are routed back to the initiating channel.
- **TouchThread & Broadcast Propagation**: Messages and read states propagate smoothly across surfaces via `TouchThread` and `Broadcasted` events, ensuring that reading or replying to a thread on Discord or Teams instantly syncs the unread badges in your Web Dashboard.

## CLI Message Management

You can also interact with the messaging system directly from the CLI using the `scion messages` command (aliases: `msgs`, `inbox`).

```bash
# View unread messages
scion messages

# View all messages for a specific agent
scion messages --agent <agent-name>

# Mark a message as read
scion messages read <message-id>
```

### Sending Messages

Use `scion message` to send messages. The preferred addressing form uses `@`:

```bash
# Send to an agent (preferred form)
scion message @tech-lead "Please review the auth module."

# Send a global DM to a user by email
scion message @preston@example.com "Build is green, ready for review."

# Legacy forms (still work but @-form is preferred)
scion message agent:tech-lead "Please review the auth module."

# Attach a file
scion message @tech-lead "See the test results." --attach ./results.json

# Point at a published artifact (see Artifacts); the recipient is told how to fetch it
scion message @tech-lead "Design ready for review." --artifact scion://artifact/5f1c2d3e-6b1a-4c55-9f3e-0d6e7a1b2c3d

# Read message body from a file (useful for long messages or scripted workflows)
scion message @tech-lead --body-file ./review-notes.md

# Read the message body from stdin (`-`, or equivalently `--body-file -`)
git log --oneline -5 | scion message @tech-lead -
scion message @tech-lead --body-file - < ./review-notes.md
```

For `--body-file` and stdin, trailing CR/LF characters are trimmed; everything else is sent exactly as read. Writing `@<agent-name>` anywhere in a message body delivers a mention notification to that agent (in conversations and direct messages alike); to reference an agent without notifying it in example text, omit `@` or place it inside a fenced code block, `>` quote line, or multi-token inline code span. When `--attach` cannot upload files to the Hub as artifacts (for example while the `hub.attachment_artifacts` experiment is off) and falls back to staging them on the local `scratchpad` shared directory, `scion message` prints a `Warning: attachments are staged on the local scratchpad instead of uploaded to the hub (<reason>); they may not reach the hub or recipients on another broker` line on stderr.

A successful send to an agent prints `Message accepted for agent '<name>' (conversation <id>, message <id>).` A group send prints `(conversation <id>, message <id>)` on each accepted recipient's line, and `--format json` includes `conversation_id` and `message_id` on single sends and per-recipient `results` entries. The conversation ID is the conversation the message was recorded in and the one to reply into (`conv:<id>`). "Accepted" means the Hub handed the message to the agent's runtime, which buffered it. It does not mean the agent has read it. A send to an agent that is reincarnating prints a separate notice that the message was saved for catch-up. A send to a soft-deleted agent returns the same `404` as an unknown target.

**Messages to an agent that is still starting.** Until its harness accepts input, an agent's activity is `initializing` (shown as "starting"). What happens depends on whether the send woke the agent or targeted an agent that is already running:

- **Agent in `provisioning`, `cloning`, or `starting` phase:** direct messages (human or agent) sent while the agent is still provisioning, cloning, or starting are held by the Hub (`hold_kind=ready`, bounded by [`server.hub.message_ready_hold`](/scion/reference/server-config/#hub-settings-serverhub), default `5m`, floor `90s`) and redriven in order once the agent reaches `running` and becomes ready.
- **Agent resuming or being woken past the wake wait window** (for example a `--wake` send or automatic wake of an idle-suspended agent): the Hub holds the message (`hold_kind=ready`, bounded by [`server.hub.message_ready_hold`](/scion/reference/server-config/#hub-settings-serverhub), default `5m`, floor `90s`) and redrives it once the harness reports ready; the CLI prints `Message accepted; it is held and will be delivered when the agent is ready (conversation <id>, message <id>).` If the agent does not become ready before the hold expires, the message is marked `failed`.
- **Agent already running whose harness is still initializing** (for example right after `scion start`): the Hub dispatches the message to the runtime and the CLI prints the ordinary `Message accepted for agent '<name>'` line. For a `verify: hook` harness, the runtime reports not-ready and the Hub holds the message only if the in-container readiness timeout expires, and redrives it once ready; for a `verify: none` harness, the runtime pastes it once ready or after at most `ready.timeout` (90 seconds by default).

An `--interrupt` sent while initializing is delivered as an ordinary message. To wait for readiness before you send, start the agent with [`scion start --wait-ready`](/scion/reference/cli/#scion-start-or-run).

See [`scion message`](/scion/reference/cli/#scion-message-or-msg) for what each status means.

### Delivery Status and Waiting

:::note[Experimental]
`GET /api/v1/messages/{id}/delivery`, `scion message status`, and `--wait` are gated by the `hub.message_delivery_status` [experiment](/scion/reference/experiments/) (off by default). While it is off, the endpoint answers `404` and the CLI prints a hint naming the experiment.
:::

Every `scion message` send is **non-blocking by default**: it returns as soon as the Hub accepts the message. When `hub.message_delivery_status` is enabled, a sender (user or agent), recipient, or conversation reader can query a body-free delivery status projection by bare message ID — or opt into waiting for delivery to settle:

```bash
# Inspect a single inbox message and its attachment metadata (human mode)
scion message get <message-id>
scion message get <message-id> --json

# Check delivery status once (human or agent mode, including Windows)
scion message status <message-id>
scion message status <message-id> --json

# Poll until delivery settles (default 120s, max 10m; backoff 1s -> 5s)
scion message status <message-id> --wait
scion message status <message-id> --wait=2m

# Send and wait on the returned message ID
scion message @tech-lead "Please review the auth module." --wait
scion message @tech-lead "Wake and run tests." --wake --wait=5m
```

Other callers without access to the message or its conversation receive `404` so message IDs are not revealed. `--wait` applies to agent recipients only (it is refused for `user:`, `@<email>`, and `group[...]` targets, and stops immediately while `accepted` if a `conv:` or `#thread` message resolves to a non-agent recipient). When passing a custom duration, use the `=` form (`--wait=2m`, not `--wait 2m`).

When combining `--wait` with `--format json` on `scion message`, stdout always contains a single JSON object `{ "send": <send-response>, "delivery"?: <delivery-projection>, "wait_error"?: <string> }`, so the sent `message_id` and any mention or attachment metadata are preserved even if waiting fails.

**Delivery statuses and verification:**

| `deliveryStatus` | Stored `dispatchState` | Meaning |
| :--- | :--- | :--- |
| `accepted` | `pending`, `dispatched`, `delivering`, `awaiting_session` | The Hub accepted the message and is delivering or holding it until the agent is ready. |
| `delivered` | `delivered` | The message was delivered to the agent. Check `verified` alongside it: `true` means the harness fired a prompt-submit or model-start hook after the paste; `false` means it was delivered without hook confirmation (for example a busy target or a legacy container image); omitted (`unverified (legacy)`) means an older row or broker with no outcome metadata. In `scion conversation messages`, messages delivered to the caller while the harness was busy (`verify: "busy"`) within the last 30 minutes are annotated with `(delivered while busy to <recipient>; may still be queued in harness input)`. |
| `unconfirmed` | `partial` | The runtime pasted the message (and retried up to `delivery.retries` times — default `1`, configurable `0–3` — if the harness stayed idle), but no confirmation hook fired. Check the conversation or agent before resending. |
| `failed` | `failed`, `no_recipient` | Delivery failed permanently (see `failureReason`, for example `agent did not become ready`). |
| `deferred` | `deferred` | The recipient was mid-`scion reincarnate`. The message is saved to history for catch-up and is never pushed into the session; do not resend. |
| `not_applicable` | `not_applicable` | Recorded without live delivery (for example a comment-free decision confirmation where the agent already acted on the answer). |

**Exit codes with `--wait`:**

| Code | Meaning |
| :--- | :--- |
| `0` | `delivered` |
| `1` | Error (network, authentication, invalid `--wait` duration, `hub.message_delivery_status` disabled, or sent to a non-agent recipient whose delivery status is not tracked). If a message ID was printed (in text output or in `send.message_id` under `--format json`), the message **was sent** and waiting failed — check its status rather than resending. |
| `2` | `failed` |
| `3` | `unconfirmed` (`partial`) |
| `4` | Timed out while still `accepted` |
| `5` | Settled without live delivery (`deferred` to catch-up, or `not_applicable`) |

### Decisions (Experimental)

When the `web.decisions` [experiment](/scion/reference/experiments/) is enabled (on by default; refused with `400 experiment_disabled` on sends and `404` on decision routes while off), an agent can send a `decision-prompt` message to a user (`user:<email>` or `@email`) or a conversation (`conv:<uuid>` or `#<thread>`) using `--decisions <json>` or `--decisions-file <path|->` (with optional `--update` to replace an earlier version of a decision key):

```bash
scion message @alice@example.com "Pick a target:" --decisions '[{
  "id": "D1",
  "question": "Which environment should we deploy to?",
  "default": "staging",
  "choices": [
    {"id": "staging", "label": "Staging", "description": "Verify on staging first"},
    {"id": "prod", "label": "Production", "description": "Deploy directly to production"}
  ]
}]'
```

- **Agent-only sender**: Only an agent running in agent mode (`SCION_AGENT_NAME` set) can send `--decisions` / `--decisions-file`; human CLI callers and sends targeting an agent (`@agent-slug`) or a group (`group[...]`) are refused (`400` `validation_error`), and client sends that set `type: "decision-prompt"` or `"decision-response"` directly are refused with `400 hub_minted_type`.
- **Limits and keys**: A prompt carries **1 to 10 decisions** (serialized JSON up to 32,768 bytes), each with a markdown `question` (up to 2,000 runes), optional `default` (matching a fixed choice by `id` or `label`; cannot name Other), optional `allow_other` (`true`, a custom label string, or `{"label", "description", "placeholder"}` — all optional, with `label` defaulting to `"Other"` and up to 100 runes, `description` up to 300 runes, and `placeholder` up to 100 runes), and **1 to 10 choices** (each choice is a string label or `{"id", "label", "description"}` with `label` up to 100 runes and `description` up to 300 runes; a single choice such as `"Approved"` or `"Confirmed"` creates a one-click confirmation or approval that lands in the decision log). To keep cards scannable, the CLI prints a soft warning on stderr (without blocking the send) when a `question` exceeds **200 runes** or a choice `label` exceeds **40 runes**, recommending that build details, scope lists, links, and caveats go in the message body instead. A decision `id` (`key` in stored views) is either chosen by the agent (`[A-Za-z0-9_-]{1,32}` containing at least one non-digit, such as `D234`) or omitted so the Hub assigns the agent's next positive integer (`1`, `2`, …; an unissued all-digit key is refused with `400 decision_key_not_issued`). Each agent may have at most 50 pending decisions (`409 too_many_pending_decisions`).
- **Updating an earlier decision (`--update`)**: Re-using a decision key the agent already posted requires `--update` (`decisions_update: true` in the message request); without it the Hub refuses the send with `409 decision_key_exists` (`details.existing` listing each existing key's `key`, `version`, `status`, and `answer`, for example `D234 already exists (v1, withdrawn)` or `D234 already exists (v1, dismissed by alice)`). With `--update`, a previous pending or decided version is marked `replaced` (a withdrawn or dismissed version keeps its status and gains `replacedBy`), and the new row is created at `version: n + 1` (restarting the 5-minute minimum dismiss age). Because `--update` replaces only the keys included in the new prompt, updating a subset of an unanswered multi-decision set leaves the remaining pending decisions on the earlier card as a smaller set; to keep a revised set together on a single card, resend all still-pending keys of that set in the `--update` payload. To retire a decision without a replacement, use [`scion decisions withdraw`](/scion/reference/cli/#scion-decisions).
- **Withdrawing an obsolete decision (agents)**: When an open decision is no longer needed, the asking agent retires it with `scion decisions withdraw <key>... [--set] [--reason <text>]` (`POST /api/v1/agent/decisions/withdraw`). Only `pending` decisions of the calling agent may be withdrawn: a key that has any answer — including an interpreted answer awaiting confirmation — is refused with `409 withdraw_failed` (`already_answered`), a dismissed key is refused with `409 withdraw_failed` (`dismissed`), and in a multi-key call any failure leaves every key unchanged; repeating the call on an already-withdrawn key is idempotent (`alreadyWithdrawn`, keeping the original reason). Passing `--set` (`wholeSet: true`) also withdraws every other `pending` decision of each key's prompt while leaving answered, dismissed, and interpreted-awaiting-confirmation siblings untouched. Withdrawn decisions leave **Waiting on you** (project and profile pages) and stop counting towards the agent's 50-pending cap, publish `chat.decision.updated` (`status: "withdrawn"`, `withdrawn: {at, reason, byName}`) without posting a chat message in the conversation, and refuse late single, set, and interpreted answers with `409`.
- **Dismissing a decision (users)**: When a decision is stale or no longer relevant (for example after the asking agent has been deleted or the work moved on), any user who may answer it can dismiss it from the Web UI once the decision version is at least **5 minutes** old (`409 too_recent` with `details.availableAt` before then; in a direct message only that DM's user may dismiss, in a topic any member allowed to post may dismiss, on an interpreted answer awaiting confirmation only the named user may dismiss, and agents receive `403 users_only`):
  - **Per-card menu and confirmation dialog**: Open cards with at least one row waiting on you show a **⋯** menu in the card header (both in Web Chat and on the Project and Profile **Decisions** pages) with **Dismiss…** (disabled with a countdown tooltip during the first 5 minutes). On a multi-decision set, the dialog lets you choose which open rows waiting on you to dismiss (rows waiting on another user are shown disabled with why), enter an optional plain-text reason (up to 500 runes), and see whether a live asking agent will be notified or a deleted agent is gone (`POST /api/v1/decision-prompts/{messageId}/dismiss` with optional `decisionIds`, `reason`, `surface`, and `idempotencyKey`; `409 dismiss_changed` with `details.reasons` and `details.decisions` if a selected row changed first).
  - **Bulk dismiss on Waiting on you**: On the Project and Profile **Waiting on you** tabs, you can select up to 50 eligible cards (or choose **Select all on this page**) and click **Dismiss…** in the selection bar to dismiss every row waiting on you across those cards with one optional shared reason (up to 4 per-card requests in flight, reporting partial failures per card).
  - **Effect and history**: Dismissal is permanent (no undo) and closes the selected rows for everyone (`status: "dismissed"`, `dismissed: {at, byUserId, byName, reason, surface, responseMessageId}`), removes them from **Waiting on you**, its header/profile badges, and the notification bell, frees the asking agent's 50-pending cap, and refuses late single (`409 dismissed`), set (`409 answer_set_changed`), and interpreted (`dismissed`) answers. When every row of a multi-decision card is dismissed in one call, the card collapses to a single dismissed footer without **Submit answers**. The Hub stores a compact `decision-response` line in the conversation ("*alice* dismissed **D234** · *reason*", or an expandable "*alice* dismissed *N* decisions" summary) and delivers one `decision-response` to a live asking agent (`choice_id: "$dismissed"`, `outcome: "dismiss"`, optional `decision_dismiss_reason`, and JSON `decision_answers` entries; if the asking agent has been deleted, nothing is sent and `deliveryStatus` is `"gone"`). Dismissals appear on the **Made** tab under the **Dismissed** provenance filter (`provenance=dismissed`, with text search matching `dismiss_reason`).
- **Markdown fallback and `ask_user` status**: The Hub appends a markdown rendering of the decisions to `msg` so notifications, bridged channels, and clients with `web.decisions` off still display the questions and options, and serves the intro and decision rows separately (`decisionIntro`, `decisions`, and `answerMode`) in chat history (`messageDecisions`, `messageDecisionIntros`, `messageDecisionAnswerModes`, `messageDecisionResponses`, and `messageDecisionResponseSets`) and on the live `chat.message` event. Each change to a decision (answered, replaced, withdrawn, or dismissed) is published as a `chat.decision.updated` event (carrying `messageId` and the updated `decision`) on `project.<id>.chat.decision.updated` for a conversation in a project and on `user.<uid>.chat.decision.updated` for each user participant of a direct message, so every open tab updates its card without a reload. After the send succeeds, `scion message` places the agent in `waiting_for_input`.
- **Answering in Web Chat and via the API**:
  - **Single-decision prompts (`answerMode: "single"`)**: Clicking a choice button calls `POST /api/v1/decisions/{rowId}/answer` with `{"choice_id": "<id>", "comment"?: "<text>", "idempotency_key"?: "<key>"}` (interactive web session required; `409 already_answered` if already answered directly, `409 replaced` if replaced by `--update`, `409 withdrawn` if withdrawn by the asking agent, `409 dismissed` if dismissed by a user, or `403 not_recorded_answerer` over an interpreted answer of another user), records the answer (the response carries `decision`, `responseMessageId`, and `replayed`), and dispatches a `decision-response` message (carrying `decision_key`, `decision_version`, `choice_id`, `decision_provenance`, and when present `decision_comment` metadata) to the asking agent.
  - **Multi-decision prompts (`answerMode: "set"`, 2 to 10 decisions)**: Clicking choices stages a local selection for each decision. Once every actionable decision in the prompt has a selected choice, clicking **Submit answers** calls `POST /api/v1/decision-prompts/{messageId}/answers` with `{"answers": [{"decision_row_id": "<uuid>", "choice_id": "<id>"}, ...], "comment"?: "<text>", "idempotency_key"?: "<key>"}`, records all answers in one transaction (the response carries `responseMessageId`, `batchId`, `decisions`, and `replayed`), and dispatches one combined `decision-response` (carrying `decision_answers` as `KEY@version=choiceId` pairs, `decision_batch`, and when present `decision_comment` metadata, with `decisionResponseSet` carrying `promptMessageId`, `batchId`, optional `comment`, and `answers` in chat history and SSE) to the agent. Calling `POST /api/v1/decisions/{rowId}/answer` on a multi-decision prompt is refused with `409 batch_required`, and if the actionable set changed (for example a decision was replaced by `--update`, withdrawn, dismissed, or already answered), the set submit is refused with `409 answer_set_changed` (`details.decisions` and `details.reasons`; `422 idempotency_mismatch` if an `idempotency_key` is reused with different answers or a different comment).
  - **The web cards**: With the experiment on, Web Chat shows a decision prompt as a card in the agent's message (the intro above it; the markdown copy is hidden) instead of plain text:
    - The recommended choice (`default`) has an outlined button, and a single-choice confirmation (one choice without `allow_other`) renders as one primary button (or an outlined row when the choice has a description). Choices with descriptions are shown as rows with the description under the label. On a single-decision card, one click records the answer, and pressing Enter on the focused card chooses the recommended answer. An answered card shows the chosen button filled and "Answered by *name* · *time*" ("by you" for your own answer).
    - A multi-decision card lists every decision with its key. Recommended choices are outlined but not selected, so every decision needs a click; the counter starts at the number of open decisions. To have recommended choices start selected instead, turn on **Preselect recommended choices** in the **Decisions** card of your profile settings page. The setting is stored per user on the hub as the `preselectRecommendedChoices` preference (see the [Users API](/scion/reference/api/)). The footer shows how many open decisions still have no selection (**N remaining**), and **Submit answers** stays disabled until that reaches 0; its tooltip names the keys still missing. After the submit, every row shows "Answered by …" and the footer "Submitted by *name* · *time*". Decisions that were answered or replaced elsewhere are disabled, are left out of the count ("0 remaining · 1 replaced"), and the rest are submitted as a smaller set. If the submit is refused with `409 answer_set_changed`, the card takes the fresh decisions, keeps your selections on decisions that are still open, and shows a warning naming the changed keys (for example "**17** was answered by Bob") until the next submit.
    - A decision replaced by `--update` is disabled with "Replaced by v*N* · *time* · **Jump to v*N***", which scrolls to the new version. An answer recorded by the agent from someone's reply (`scion decisions record`) is shown with an interpreted badge ("Interpreted by *agent* from *name*'s reply"): the recorded user can confirm or change it, while other viewers see it read-only.
    - When you cannot answer, the card is disabled and says why under the choices, before you click: the asking agent's messaging rules do not accept messages from you (the reason uses the same wording as a refused message, read from the agent's messageability), or you can read the conversation but not post in it. An answer refused with `403` on click disables the card the same way, and nothing is recorded. If the asking agent no longer exists, the card stays answerable with a note that the answer is recorded but not delivered.
    - The `decision-response` message is shown as a compact line instead of a message bubble: "*name* chose **Yes** for **D234** *question* · Jump" for a single answer, and "*name* answered 3 decisions · Show answers" for a set, which expands to each key and answer ("(recommended)" when it matched the default) with **Jump to question**. A response that could not be delivered to the agent is marked "not delivered (agent gone)".
- **Free-form "Other" answers**: When the asking agent enables `allow_other` on a decision (either a single decision or individual questions in a set), an **Other** button (showing the agent's label with an ellipsis, such as **Other…** or **Another region…**) appears after the fixed choices:
  - **Answering on a single-decision card**: Clicking the Other button does not submit immediately — it opens an inline single-line text input (plain text, up to **200 characters**, with no newlines or control characters; a character counter appears from 160 characters). Press **Enter** or click **Send** (disabled while empty) to submit, or press **Escape** / click **Cancel** to close. Picking a fixed choice while the editor is open submits that choice and discards the draft.
  - **Answering on a set card**: Each question with `allow_other` has its own Other button and inline input (there is no per-row Send). A row with Other selected counts as **unanswered** (**remaining**) until its input contains non-empty text within the 200-character limit; **Submit answers** stays disabled and its tooltip names the rows still needing a choice or text (`Choose or type an answer for <key> first`, or `Shorten the answer for <key>` when the text is too long). Switching that row to a fixed choice hides the input while keeping your draft in memory if you switch back; drafts are held in memory only and are not saved across page reloads. **Preselect recommended choices** never selects Other.
  - **Where the text shows**: Your typed text is shown as plain text (never rendered as Markdown or HTML, and `@mentions` in it do not notify anyone) under the choices on the answered card, on the compact `decision-response` line in chat (`✓ Alice chose Another region — “europe-west4 canary” for region Which region for the canary?`, and `region Another region — “europe-west4 canary”` per row in an expanded set response), on the **Made** tab of the Project and Profile Decisions pages (clamped to two lines in the table with the full text in the expanded row detail, and searchable via text search), and is delivered to the asking agent in its `decision-response` message (`text="…"`).
  - **Permanence and editing**: The typed text is stored permanently with the answer in the append-only decision log, survives chat retention purges, and is kept even if the answering user's account is later deleted. Recorded answers cannot be edited; changing an Other answer is only possible where Scion already allows overriding an agent-interpreted answer (submitting `$other` with the same trimmed text confirms it; submitting different text or a different choice records an override).
  - **Do not type secrets**: Other answers are stored in the decision log, visible to everyone who can read the conversation, and searchable. Never enter credentials, tokens, keys, or other secrets into an Other field.
- **Optional comment on a decision**: On a single-decision card, click **Add comment** under the choices (or above the footer on a multi-decision set card — one overall comment per card, never gating **Submit answers**) to open an inline plain-text comment field (one line, up to **200 characters**, with no newlines or control characters; a counter appears from 160 characters, and pressing **Escape** in an empty field closes it). On a single-decision card, clicking a choice (or submitting an Other answer) sends the choice and your comment together in one request; pressing **Enter** inside the comment field does not submit. Confirming an agent-interpreted answer with a comment delivers the comment to the asking agent (confirming without a comment delivers nothing). Comments render as plain text on the answered card (once in the footer on a submitted set), on the compact `decision-response` line in chat, and on the **Made** tab of the Project and Profile Decisions pages (clamped to two lines with the full text in the tooltip and expanded row, tagged **set comment** on rows from a set, and searchable). Comments are visible to everyone who can read the conversation, are immutable, are stored permanently in the decision log (kept on user deletion and chat retention purges), and are searchable — never put secrets in a comment.
- **Reviewing decisions (agents)**: An agent checks the Decisions it has asked with [`scion decisions`](/scion/reference/cli/#scion-decisions). `scion decisions list` shows its pending Decisions (`--decided` for answered ones, `--withdrawn` for withdrawn ones, `--dismissed` for dismissed ones, `--all` to include replaced, withdrawn, and dismissed versions, and `-q <text>` to search the question, key, effective answer label, Other text, comment, or dismissal reason), with each answer, who gave it and its provenance (or the withdrawal or dismissal timestamp and reason). `scion decisions show <key>` shows every version of one key, its choices with their IDs, withdrawal or dismissal details, and every answer recorded on it (including any comment). Both take `--json` and need `web.decisions` (`show`, `record`, and `withdraw` are agent-only).
- **Finding decisions (users)**: With `web.decisions` on, you can review and answer Decisions from both the Web UI and the CLI:
  - **Open decisions in this conversation**: Every project thread and agent direct message header shows an **Open decisions** signpost button next to the star (`GET /api/v1/chat/conversations/{key}/decisions`). The icon turns accent-coloured when at least one prompt waits on you, and stays neutral when nothing is open or every open prompt waits on others. Clicking it opens a list (anchored panel on desktop, bottom sheet on narrow screens) grouped into **Waiting on you** and **Waiting on others**, oldest first, showing the prompt count in the heading and accessible name. Choosing an entry jumps to and highlights that decision card in the thread—including prompts outside the currently loaded history window—while purged or deleted prompts link directly to the project Decisions page filtered to the conversation. The list updates live as prompts are posted, answered, confirmed, withdrawn, dismissed, or replaced.
  - **Project Decisions page (`/projects/:id/decisions`)**: Reachable from the **Decisions** button in the project header (which displays a **Waiting on you** count badge), with tabs for **Waiting on you**, **Waiting on others**, and **Made**, a unified filter query box (`q`, up to 512 bytes and 2–200 characters of search text; over-limit queries return `400 invalid_filter_query` — see [Filter Queries](/scion/reference/filter-queries/#decisions-project-decisions-page)) covering conversation, asking agent, answerer, and provenance, plus date range inputs (`GET /api/v1/projects/{id}/decisions`). Prompts whose chat message was later purged by [chat retention](/scion/reference/admin-settings/#chat-retention) remain visible (`promptAvailable: false`) and answerable directly from the Decisions page (`surface: "decisions_page"`).
  - **Profile Decisions roll-up and pinned notification**: Your profile includes a cross-project **Decisions** view (`GET /api/v1/users/me/decisions`, rolling up the 200 most recently active member projects you can read, grouped by project on pending decisions or sorted by recency on made decisions), and the notification bell surfaces a single pinned summary item while Decisions are waiting on you.
  - **CLI**: In human mode, `scion decisions list` shows the Decisions waiting on you in the current project (`--all-projects` across every project you belong to, with `--sort project|recent`), or `--made` for the answer log; `-q <query>` accepts the Decisions [filter query dialect](/scion/reference/filter-queries/#decisions-project-decisions-page) (up to 512 bytes and 2–200 characters of search text across question, answer, key, agent, and conversation names, plus structured `agent:`, `conversation:`, `by:`, `provenance:`, and `project:` terms), and `--conversation`, `--agent`, and (with `--all-projects`) `--project` narrow by name. See the [CLI reference](/scion/reference/cli/#scion-decisions).
- **Recording an answer from a free-text reply (agents)**: A user may answer in words instead of clicking a choice, for example by replying "go with staging" in the conversation, or from a surface that shows only the markdown copy. The decision then stays pending. When the agent reads the reply as one of the choices, it records that reading with `scion decisions record <key> <choice-id> --from <message-id>`, where `<message-id>` is the reply's `message_id` from the inbound envelope (see [Inbound Message Type Discrimination](#3-inbound-message-type-discrimination)) and `<choice-id>` is a choice `id` as `scion decisions show` lists it. For a decision with `allow_other` enabled, record a free-form reply with `--other <key>="<text>"` (repeatable). To record several decisions answered in the same reply, use one batch: `scion decisions record --from <message-id> D1=staging D2=yes` (or combine `<key>=<choice-id>` pairs with `--other <key>="<text>"`; 1 to 10 answers total, all recorded or none).
  - The answer is recorded as **interpreted**, kept apart from direct answers: it names the agent that interpreted it and the user whose reply it came from (who is recorded as the answerer), and links to the reply. The decision is marked decided, and the Hub posts a `decision-response` line in the conversation ("*agent* recorded *name*'s answer **Staging** to **D1**, interpreted from their reply"); it is not delivered back to the agent.
  - The Hub accepts only a reply written by a user, in the same conversation as the prompt, after the prompt, from someone allowed to post there (in a direct message, its participant). A decision that is already answered, replaced, or withdrawn, or that names no such choice, is refused, and in a batch one refused pair refuses the whole batch. The [CLI reference](/scion/reference/cli/#scion-decisions) lists the error codes.
  - The user whose reply was interpreted can still answer the decision directly afterwards. Their answer is recorded as a confirmation (same choice) or an override (a different choice), which `scion decisions` shows as `confirmed` or `overridden`. Another user cannot answer over it (`403 not_recorded_answerer`).
  - Record only what the reply actually says. If it is ambiguous, ask again (for example with `--update` to post a clearer version) rather than guessing.

:::tip[Asking for secrets]
Never ask a user to paste credentials, tokens, or keys into chat, into a decision's Other field, or into a decision comment. When the `hub.agent_secrets` experiment is enabled, use a **secret request** (`scion message --secret-request KEY`) so the user submits the value directly into the Hub's secret store; see [Secret Requests](/scion/hosted/user/secrets/#secret-requests-agent-asks-human-supplies).
:::

### Message Formatting

The `scion message` CLI delivers the body argument **verbatim** — it performs no escape expansion, no markdown rendering, and no character substitution. Whatever bytes you pass are exactly what the recipient sees.

To include newlines, use real newlines inside shell quoted strings or heredocs. Do **not** use JSON-encoded bodies or literal backslash-n (`\n`) sequences — those will appear as literal characters in the delivered message.

:::caution[Backticks and `$(...)` are expanded by your shell]
Inside a double-quoted argument, the shell runs anything in backticks or `$(...)` **before** `scion` starts, and substitutes the output into the message (often an empty string, plus whatever side effects the command had). Use double quotes only for plain text. For bodies that contain code, backticks, or `$`, use `--body-file`, or stdin with a quoted heredoc:

```bash
scion message --non-interactive @reviewer - <<'EOF'
Please run `make test` and paste the output of $(go env GOPATH).
EOF
```
:::

**Correct** — real newlines in a quoted string (plain text only, no backticks or `$`):
```bash
scion message --non-interactive @reviewer "PR #42 is ready for review.

Branch: fix/auth-bug
CI: all green"
```

**Correct** — heredoc for longer messages:
```bash
scion message --non-interactive @reviewer "$(cat <<'EOF'
PR #42 is ready for review.

Branch: fix/auth-bug
CI: all green
EOF
)"
```

**Wrong** — JSON-encoded body with literal `\n`:
```bash
# BAD: literal \n chars appear in the delivered message
scion message --non-interactive @reviewer "PR #42 is ready for review.\n\nBranch: fix/auth-bug\nCI: all green"
```

### Related Commands

- **`scion keys`**: Send literal terminal input to an agent's tmux session (e.g., `scion keys editor "Enter"`, as a separate call from `scion keys editor "Escape"`), with no envelope and no automatic Enter. Useful for unblocking interactive prompts. Works for container-backed agents; not supported for managed-runtime agents (see [Managed Agents](/scion/hosted/single-node/managed-agents/#limitations)). When run by an agent, it can only target agents in the agent's own project — cross-project targets are refused, by the CLI and the Hub alike; a human operator using `--project` can target other projects, with the same authority as `scion attach` on the target. It is authorized like terminal attach rather than messaging — message mode does not gate it — and requires, for an agent caller, a live attach relationship on the target in addition to shared project membership (see [CLI Reference](/scion/reference/cli/#scion-keys)). There is no key-sequence syntax: issue one `scion keys` call per key press. This replaces the removed `--raw` flag on `scion message`, which now fails with guidance naming `scion keys`.

### Conversation Management

The `scion conversation` command (alias `conv`) provides a surface-agnostic interface for managing conversations — the containers for message threads that span across the web chat, external channels, and CLI.

Conversations are referenced using one of three forms:
- `conv:<uuid>` — by conversation ID. `scion conversation list` prints full conversation IDs, so a listed ID can be used as `conv:<id>`.
- `@<agent-name>` — resolves the direct conversation with the named agent.
- `#<thread-name>` — resolves a named group conversation.

```bash
# List your conversations
scion conversation list

# View messages in a specific conversation
scion conversation messages @tech-lead

# Create a new group conversation
scion conversation create "sprint-planning"

# Set a default agent for a conversation
scion conversation set-default "#sprint-planning" agent-id

# Catch up on recent messages (last 2 hours)
scion conversation catch-up @tech-lead --since 2h

# Retrieve a single message by ID
scion conversation get-message conv:a1b2c3d4-... msg-uuid-here

# React to a message, remove the reaction, or list who reacted (requires web.chat_reactions)
scion conversation react "#sprint-planning" msg-uuid-here +1
scion conversation react "#sprint-planning" msg-uuid-here +1 --remove
scion conversation reactions "#sprint-planning" msg-uuid-here

# List participants in a conversation
scion conversation participants "#sprint-planning"

# Join or leave a conversation
scion conversation join "#sprint-planning" user user-id
scion conversation leave "#sprint-planning"

# Archive or unarchive a conversation (requires hub.conversation_lifecycle;
# agents may archive/unarchive only native group threads they created and still participate in)
scion conversation archive conv:a1b2c3d4-...
scion conversation unarchive conv:a1b2c3d4-...
scion conversation list --archived

# Delete a conversation (human-only, requires hub.conversation_lifecycle)
scion conversation delete conv:a1b2c3d4-...

# Preview and bulk-archive or bulk-delete inactive conversations (human-only, defaults to agent DMs)
scion conversation archive --inactive-days 90 --dry-run
scion conversation archive --inactive-days 90 --yes
scion conversation delete --inactive-days 90 --kind group --project <project-id> --dry-run
```

Archived conversations are hidden from default lists and unread counts, remain readable and postable by reference, and automatically unarchive when they receive a new message. Deleting a conversation soft-deletes it for all participants; its messages are purged permanently only when the `hub.chat_retention` sweep is enabled.

A direct conversation registers both participants, so DMs you send or receive appear in `scion conversation list`.

An agent post into a group conversation or thread (by `conv:<id>` or thread ID) that @mentions no agent, and neither addresses (`user:`/email recipient, `recipient_id`) nor @mentions a human, is delivered to the conversation's default agent, as a human post is (if the sender may message it, and never to the sender itself). A group post targeting only a human skips the default agent, sets `no_agent_woken`, and causes `scion message` to print `No agent was woken by this post.` — the same one-line notice behavior used whenever a group post reaches no agent.

For full flag details, see the [CLI Reference](/scion/reference/cli/#scion-conversation-alias-conv).

## Discord

Scion supports Discord through two separate integration pathways:

- **Bidirectional Discord Bot:** Interact with agents directly from Discord channels using slash commands under `/scion` (e.g., `/scion setup` to link channels, `/scion default` to set routing targets, `/scion agents` to check state). Agent replies are pushed back into the Discord channel with their own name and RoboHash-generated avatar.
- **Outbound Webhook Notifications:** A simpler, outbound-only mechanism where agents push status updates, alerts, and `ask_user` requests to a designated Discord channel. Messages are color-coded by severity, and urgent notifications can trigger `@user` or `@role` mentions.

For a full setup guide and configuration options, see [External Channels](/scion/hosted/user/external-channels/).

## Telegram

Scion also supports **bidirectional** messaging over Telegram: message your agents from a
Telegram group or in a direct message with the bot, and receive their replies in the chat. For a step-by-step Workstation setup,
see [Setting Up Telegram](/scion/getting-started/telegram/); for how it fits alongside other
channels, see [External Channels](/scion/hosted/user/external-channels/).

## Agent `ask_user` Integration

When an agent uses the `ask_user` tool (or similar mechanism depending on the harness), Scion automatically performs two actions:
1. **State Update:** The agent's state changes to `WAITING_FOR_INPUT`.
2. **Explicit Message:** A persistent message from the agent, clearly stating what it needs, reaches you in Chat (and Discord, if configured), and the agent event appears in the notification tray.

## Real-Time Delivery

Messages are delivered in real-time to the Web Dashboard via Server-Sent Events (SSE). The **Messages Tab** on the individual agent detail page provides a real-time stream of all communication with that specific agent.

When an agent finishes a turn, its Stop hook mirrors the agent's reply to the user who created it, so it reaches you as a message from that agent. Only agents created directly by a user are mirrored; sub-agents (agents created by other agents) are not. Each user notification is stored exactly once.

Messages record the sender's and recipient's projects. Human callers see these as `senderProjectId` and `recipientProjectId` on conversation messages; agent callers see them only on direct messages where both parties are named in the conversation.

Messages sent by an agent with a [delegated credential](/scion/reference/agent-delegation/) keep the agent as `sender` (`agent:<slug>`) and record `authorizingUserId` and `delegationGrantId`. The CLI (`scion conversation messages`, `scion conversation catch-up`, and `scion messages`) and the Web Dashboard's agent message viewer show `authorized by <user> via delegation <grant>` (with the user's display name, email, or ID); web chat shows `authorized by <user>` with `via delegation <grant>` in the tooltip; and `scion conversation get-message` prints `AUTHORIZED BY`, `AUTHORIZING USER ID`, and `DELEGATION GRANT ID` rows.

### Delivery failures

Messages are not silently dropped in these cases:

- **Non-running recipients.** A message is rejected if the recipient agent is stopped, halted, or in error. For direct messages, human or agent, the send fails immediately with a `409` error. Direct messages to an agent in `provisioning`, `cloning`, or `starting` are held by the Hub (`hold_kind=ready`) and delivered in order once the agent becomes ready rather than rejected with `409`. For a **suspended** agent (other than governance-held, deleted, reincarnating, or shell agents), a message sent without `--wake` is durably queued on the Hub (up to 10 messages per agent, held for at most 10 minutes by default) and delivered when the agent resumes; sends beyond the count cap or buffer-age limit return `409 Conflict` (`agent_message_queue_full`). When the agent is resumed or restarted without an explicit prompt while queued messages are waiting, those queued messages are delivered ahead of the automatic resume or restart notice. Pass `--wake` to resume a suspended agent immediately and then deliver. Waking requires the same lifecycle permission as starting the agent (`agent.lifecycle`), for user and agent senders alike; without it the send fails with `403` and the agent is not resumed. Group and message-broker deliveries evaluate non-running recipients per recipient. A sending agent gets a `DELIVERY_FAILED` system notice ("Message delivery to `<agent>` failed: …") for each rejected recipient.
- **Reincarnating recipients.** While an agent is being migrated with [`scion reincarnate`](/scion/reference/cli/#scion-reincarnate), messages to it are saved to its conversation history instead of being dispatched or dropped. DMs, group messages and @mentions return `202` with status `deferred`, and a sending agent gets a `DELIVERY_DEFERRED` system notice rather than a failure. The new generation is told to read what it missed with `scion conversation catch-up`. Scheduled messages that fire during a reincarnation fail loudly instead of being deferred.
- **Late broker failures.** A Runtime Broker may accept a message into its short delivery buffer and then fail to deliver it, for example because the container has gone away. The broker reports this to the Hub. The Hub marks the message `failed` rather than leaving it `dispatched`, and notifies the sending agent.
- **Group messages to non-running members.** Group messages do not wake agents. For a suspended member (other than governance-held, deleted, reincarnating, or shell agents), its copy of the message is durably queued on the Hub (`held`) until the agent resumes, failing only if its queue is full. Any other non-running member is not dispatched to; its copy of the message is stored as `failed` with a reason, and the sender gets a per-member failure result.
- **Runtime Broker timeouts, Hub shutdowns, and pending expiry.** An agent-to-agent direct message is dispatched on a context that the sending request's cancellation does not reach, capped at 30 seconds, so a sender that disconnects after the message is stored does not leave it `pending`. While the Hub is shutting down, an agent send is refused before dispatch with `503` (`unavailable`, `Retry-After: 10`); if a message row was already stored (`details.message_id`), it is marked `failed` and was never sent. If the Runtime Broker refuses the delivery, the failure is still recorded: the message is marked `failed` and the sending agent gets its `DELIVERY_FAILED` notice. A dispatch that reaches the 30-second limit is reported as ambiguous (`202`) on synchronous sends (or sends a `DELIVERY_UNCONFIRMED` notice to the sending agent on background auto-wake deliveries) and is marked `failed` immediately (`dispatch outcome unknown`) rather than left `pending`. A dispatch whose post-dispatch state update could not be recorded is also reported as ambiguous (`202`), stays `pending`, and once it is 10 minutes old is marked `failed` without redelivery (preserving at-most-once delivery), sends a `DELIVERY_UNCONFIRMED` notice to an agent sender, and shows **Delivery unconfirmed** in web chat — in both cases delivery is unconfirmed and the message may have been delivered, so check before resending and do not blindly resend. Failure reasons from the Runtime Broker are sanitized before they are stored or shown in a notice.
- **Agent messages to humans.** If the Hub's delivery queue for a project is saturated, the agent's send fails with `503` (`unavailable`); retry later. A retry may duplicate the message on an external chat channel such as Discord.

## Message Authorization & Modes

:::tip[Full Reference]
For the complete authorization reference — including mode decision tables, cross-project messaging controls, piercing rules, denial codes, and the API for changing modes — see [Messaging Authorization](/scion/reference/messaging-authorization/).
:::

Every agent is protected by a **Message Mode** that controls which users and other agents can send messages to it. An agent's message mode can be managed in several ways:

- **Web Dashboard**: Use the mode controls on the agent detail page.
- **CLI**: Use `scion set-message-mode <agent-name> <mode>`, or set the initial mode at creation time with `scion start --message-mode <mode>`.
- **Agent self-service**: Full-role agents can call `set_message_mode` programmatically to adjust the message modes of their descendants (agents they started, directly or through their children). An agent cannot change its own mode or the mode of a peer agent in the project; that answers `403`.

The available modes are:

- **Project Mode (Default)**: Any user with the `agent:message` permission in the project can message the agent. Any same-project agent in `project` or `hub` mode (or in `tree` mode within the same creation tree) can also message it. Note that the default project-member role does **not** include `agent:message` — messaging requires an owner, admin, or ancestry relationship with the agent. This aligns messaging authorization with the terminal attach permission gate.
- **Hub Mode**: Behaves like Project mode within the agent's own project, and additionally allows the agent to send direct messages across project boundaries when [cross-project messaging](#cross-project-messaging) is enabled. A project-mode agent can *receive* a cross-project DM but cannot *reply* across the boundary until granted Hub mode.
- **Tree Mode (`tree`, UI label: Tree plus owner)**: Admits the agent's origin owner (`Ancestry[0]`), plus same-project agents in the same creation tree (sharing the same owner-created root agent) that are in `tree`, `project`, or `hub` mode, or in `direct` mode when they are a direct parent or child. The rule is symmetric so replies work in both directions.
- **Direct Mode (`direct`, UI label: Direct plus owner)**: Admits the agent's origin owner plus its direct parent and direct child agents (when the counterpart is in `direct` or `tree` mode). Siblings, grandparents, and agents in `owner`, `project`, or `hub` mode are denied.
- **Owner Mode (`owner`)**: Strictly restricts messaging to the agent's origin owner (`Ancestry[0]`). No agent-to-agent messaging is permitted in either direction.
- **None Mode (`none`, UI label: Sealed)**: Seals the agent from all messaging except system-plane notices and a super-admin's messages (see [Piercing](#piercing)). No other user and no agent can message a none-mode agent, so a task sent later as a message is refused and the agent stays idle. Give a none-mode agent its task when you create it: the creation-time task is passed to the harness when the agent starts, not delivered as a message, so the seal does not block it.

### Choosing a mode

- Use **`project`** when all agents in a project should collaborate freely.
- Use **`tree`** when an owner-created coordinator spawns sub-agents that should collaborate freely with each other and with the root without exposing them to unrelated trees in the same project. Set the root to `tree` with cascade (`scion set-message-mode <root> tree --cascade`) — newly spawned children inherit `tree` automatically.
- Use **`direct`** when each agent should only talk to its immediate parent and children (strict hub-and-spoke delegation).
- Use **`owner`** for isolated single-agent tasks that only report back to their human owner.
- Use **`none`** to quarantine an agent immediately.

A new agent's mode is set once, at creation: the `--message-mode` flag of `scion create` or `scion start` if given, else the template's `message_mode`, else the parent agent's mode when an agent creates it, else the Hub's default message mode ([`server.hub.default_message_mode`](/scion/reference/server-config/#hub-settings-serverhub), `project` unless the operator sets it). A default that resolves to `hub` still needs a hub-mode grant.

To see modes:

- `scion whoami --full` shows the calling agent's own mode (`messageMode` in `--format json`).
- `scion conversation get` and `scion conversation participants` show a **MSG MODE** column for agent participants in the conversation's project; for a conversation without a project (a DM or legacy group), in the calling agent's project (`messageMode` in JSON). It shows `-` for users, for agents outside that project, and for every agent when a user reads a conversation without a project.
- When a send is denied, the CLI error names the reason and both modes, for example `message_denied: Message delivery denied [reason: mode_incompatible, sender mode: direct, recipient mode: project] (status: 403)`.

### Piercing
Highly privileged users can bypass an agent's message mode restrictions. This is called **piercing**.
- **Project Owners** can pierce `owner`, `direct`, and `tree` modes.
- **Super-admins** pierce all modes, including `none` mode.
Piercing applies only to user identities — it is never inherited by an owner's agents.

The Web Dashboard displays reachability indicators (e.g., whether you can message a specific agent) based on the computed messageability, which takes into account the agent's mode, your ancestry relationship to it, and any piercing privileges.

---

## Cross-Project Messaging

Agents can send direct messages across project boundaries when all three independent controls permit it. Cross-project messaging is **off by default**; all three must be enabled for a message to be delivered.

### The Three-Control System

| Control | Setting | Default | Who can change it |
| :--- | :--- | :--- | :--- |
| **Hub availability** | `cross_project_messaging_enabled` (Hub messaging settings) | `false` | Hub administrator |
| **Agent outbound reach** | Agent message mode set to `hub` | `project` | Agent owner or project admin |
| **Receiving project inbound policy** | `crossProjectInbound` on the destination project | `none` | Project owner or Hub administrator |

### Project Inbound Policy

Each project controls which cross-project messages it accepts via its `crossProjectInbound` setting:

| Policy | Meaning |
| :--- | :--- |
| `none` | Accept no agent messages from other projects (default). |
| `members` | Accept an external agent only when its originating human holds active membership in the receiving project beyond `project-viewer` (viewer-only membership is denied with `cross_project_origin_not_member`). |
| `any` | Accept an eligible agent from any project on the Hub. |

### Enabling Cross-Project Messaging

1. **Hub administrator enables the feature globally:**
   ```bash
   scion hub messaging set --cross-project-enabled=true --revision <N>
   ```

2. **Project owner sets an inbound policy on the receiving project:**
   ```bash
   scion project messaging set --project <project> --policy members --revision <N>
   ```

3. **Grant `hub` mode to the sending agent:**
   ```bash
   scion set-message-mode <agent-name> hub
   ```

4. **Send a cross-project message:**
   ```bash
   scion message --project <target-project> @<agent-name> "message"
   ```

### Denial Codes

When a cross-project message is rejected, the system returns a specific denial code explaining the reason:

| Code | Meaning |
| :--- | :--- |
| `cross_project_disabled` | Cross-project messaging is disabled by the Hub administrator. |
| `cross_project_sender_mode` | The sender must be in Hub mode to send cross-project messages. |
| `cross_project_target_mode` | The recipient must be in Project or Hub mode to receive cross-project messages. |
| `cross_project_inbound_none` | The recipient's project does not accept messages from external agents. |
| `cross_project_origin_not_member` | The sender's originating user is not a member of the recipient's project. |
| `cross_project_untrusted_origin` | The sender's identity origin could not be verified. |
| `cross_project_surface_unsupported` | Cross-project messaging is not supported for this conversation type (e.g., group conversations). |

:::note[Hub Mode Grant Guard]
An **agent** can only grant `hub` mode to another agent when the calling agent is itself in `hub` mode, has the `full` authorization role, and holds the `project:agent:set_message_mode` scope. Human callers (project owners, super-admins) can seed `hub` mode directly without these restrictions.
:::

---

## Developer Guide & Best Practices

For developers authoring agents and custom orchestrators, Scion's messaging system follows a set of strict protocol rules and architectural patterns.

### 1. Message Length Limits

Scion maintains different limits depending on the recipient type:

* **User-Directed Messages (Agent-to-Human)**: Limited to **2,000 Unicode characters (runes)**. Each CJK character or emoji counts as a single character. Exceeding this limit causes `scion message` to fail with exit code `1` and print:
  `validation_error: message exceeds 2000 character limit`
  * *Tip*: If you have a long message or log to send to a user, split it into multiple messages under 1,800 characters, or write the full content to a shared scratchpad file and send the filepath.
* **Agent-to-Agent Messages**: **No enforced length cap in code**. You can send larger payloads safely between agents.
* **Large-DM offload (opt-in)**: A Hub administrator can set `offload_threshold_runes` in the Hub messaging settings (`PUT /api/v1/admin/messaging`). When an agent-recipient DM body is longer than the threshold, the agent's terminal receives a short stub instead: the body size, a preview, and one command to fetch the full body (for example, `scion conversation get-message conv:<conversation-id> <message-id> --body`). The stored message, the Web Dashboard, and other observers always keep the full body. Plain messages are never offloaded. The default threshold is `0` (disabled); leave it there until your agent images include a `scion` CLI with that fetch command.

### 2. Reply Explicitly

Scion does not forward an agent's end-of-turn text to anyone. A user, an agent or an [A2A](/scion/hosted/user/a2a-bridge/) caller sees only what the agent sends on purpose with `scion message`. Instruct agents that answer people or other agents to reply with `scion message`.

Pass `--reply-to <message-id>` (using the incoming envelope's `message_id` or the `id` from `scion conversation messages --json`) to link a reply to a specific earlier message in direct conversations, group conversations, agent-to-agent DMs, or Live targets (personal-delegate DMs and `voice-delegate:<user-id>` proactive updates; not valid with `group[...]` fan-out). The Hub verifies the sender's read authorization before storing or delivering and stores a reference to the cited message rather than copying its text (refusing invalid or unauthorized IDs with `400` or `403` without storing a row). On Live targets, `--reply-to` can also cite an authorized message from another native chat conversation (project thread or DM) that both sender and recipient can read; Live displays it as **In reply to** and drops its short excerpt if access to the cited message is later revoked.

### 3. Inbound Message Type Discrimination

When an agent receives an inbound message in Hub mode, it arrives as a JSON object wrapped in standard delimiters:

```text
You are receiving a message from the orchestration system (read the scion-messaging skill before replying):

---BEGIN SCION MESSAGE---
{
  "timestamp": "2026-10-08T21:00:41Z",
  "message_id": "5d0c8a2e-7f41-4b8e-9c1a-2f6e0b3d9a17",
  "conversation": {
    "id": "af3cd254-0489-408f-a876-a749ec6e7f98",
    "kind": "direct",
    "surface": "native"
  },
  "from": "agent:tech-lead",
  "type": "message",
  "msg": "Write a unit test for the auth package."
}
---END SCION MESSAGE---
```

The `timestamp` is when the message was created, and `message_id` is the ID of the message the Hub stored for this delivery, so an agent can name the exact message it received, for example to tell the sender which message it is answering. When the envelope names a conversation, the agent can also fetch the message with `scion conversation get-message conv:<conversation.id> <message_id>`; when `conversation` is omitted, there is no conversation to pass and the message cannot be fetched that way. `message_id` is omitted when the Hub stored no message for the delivery: scheduled messages, status notifications, artifact review notices, and plain-text deliveries (triggers created with `--plain`, or scheduled events created through the API with `plain`), which carry only the text. In a reply, `reply_to` still names the message being replied to; `message_id` names the reply itself.

When a person sends a message, the envelope's `metadata` carries their IANA time zone name as `sender_timezone` (for example `Europe/Berlin`), so the agent can read times the sender mentions in the sender's own zone. A pinned profile time zone always takes precedence; when **Display timezone** is set to **Auto** (the stored profile preference is empty), the web UI sends the browser's detected IANA zone and `scion message` sends the host's local IANA zone (from `TZ` or the system zone), which the Hub validates and stamps as `sender_timezone` alongside `sender_timezone_source: "auto"`. `sender_timezone` is absent when no zone is pinned and no valid client zone is supplied (for example on an integration inbound message or an invalid client value), or when the sender is an agent. Only the Hub sets `sender_timezone` and `sender_timezone_source`; any client-supplied metadata values for those keys are dropped. Your time zone (pinned or auto-detected) is shared with any agent you message, including agents other members own, and the Hub's message log records it.

**Always check the `type` field before acting or replying:**

| Type | Meaning | Action Required |
|---|---|---|
| **`message`** | A message for you: a direct message, a group message, or a message routed to you in a chat thread. An @mention fanned out from another agent's `scion message` also arrives as `message`, and so does a notification that an agent you subscribe to is waiting for input (see below). When the message went to several agents, `to` may list them. | Read and act on it. |
| **`reply`** | A reply to a message you previously sent. Routes to the original sender agent, not the thread default. `reply_to` is the ID of the message being replied to, and `reply_context` holds its first 32 characters. | Read and act on it like a `message`. |
| **`mention`** | You were @mentioned in a chat message whose primary recipient is someone else. `to` lists every agent the message engaged, including you. | Treat as FYI unless explicitly directed otherwise. |
| **`event`** | A notice generated by Scion rather than written to you. The `event` object says what happened: `event.type` is one of `agent.state-changed` (an agent you subscribe to changed state; `event.subject` names the agent and `event.status` the state, for example `COMPLETED` or `STALLED`), `schedule.fired` (a scheduled message; `msg` is the scheduled text), `delivery.failed` (a delivery status notice for a message you sent, distinguished by `event.status`: `DELIVERY_FAILED` when it was not delivered, `DELIVERY_DEFERRED` when it was saved for an agent that is reincarnating, or `DELIVERY_UNCONFIRMED` when a pending delivery expired after 10 minutes — delivery is unconfirmed, it may have been delivered; check before resending; do not blindly resend), `port.exposed`, `artifact.review` (a review or review `@mention` notice; on live and auto-woken deliveries `event.subject` is `artifact:<artifact-id>`, `event.attributes` carries `artifact_id`, `version_seq`, `reviewer_kind` (`user` or `agent`), `reviewer_id`, and `reviewer_email` for user reviewers who are effective members of the recipient agent's project (omitted for cross-project reviewers) or `reviewer_name` (the agent slug) for agent reviewers, and mention notices also carry 1-based `event.lists.comment_indexes`; notices held while the agent is still starting and redriven later carry only `type: "artifact.review"`, so the structured fields are best-effort), or `artifact.ownership-transferred`. | Act on a `schedule.fired` message's text; on `DELIVERY_UNCONFIRMED`, check whether the recipient received the message before resending; treat the others as FYI or follow the instructions in the notice. |

**Reaction notices.** When someone reacts to a message you sent or received in a native conversation (the `web.chat_reactions` experiment), you get a `type: "message"` from the reactor whose `metadata` carries `reaction_op` (`add` or `remove`), `reaction_emoji` (the glyph), `reaction_name` (its shortcode, such as `+1`), `reaction_target_id` (the message reacted to) and `reaction_event_id` (the matching `[reaction]` row in conversation history). Only the Hub sets these keys. The Hub stores the notice as a `reaction-notice` message, which conversation history and `get-message` do not show. See [Reactions and agents](#reactions-and-agents).

:::note[Conversation Model Migration]
The messaging system has transitioned to a conversation-based model where messages carry a `conversation_id` and are addressed to conversations rather than agents directly. The `scion conversation` CLI command (alias `conv`) provides full management of conversations — listing, viewing messages, creating group conversations, managing participants, and more (see [Conversation Management](#conversation-management) above). Inbound messages name their conversation in the envelope's `conversation` object (`id`, `kind`, `surface`, and `name` when it has one). The object is omitted when a delivery has no conversation, for example `@all` chat-integration broadcasts, mentions fanned out from an agent's message, and notifications. Agents should discriminate on the envelope `type` values described above; the send types used by `scion message` and the API (such as `instruction`, `state-change` or `group-set`) are not shown to the recipient.

To migrate historical messages that predate the conversation model, administrators can use the `scion server backfill` command.

#### Retired Legacy Wire Fields (`legacy_message_field`)
Client requests to `/api/v1/agents/{id}/message`, `/api/v1/projects/{p}/agents/{a}/message`, `/api/v1/agents/{id}/outbound-message`, and scheduled message payloads no longer accept non-zero legacy routing fields (`channel`, `thread_id`, `observer_only: true`, or `plain: true` on message endpoints). Sending a non-zero value returns HTTP `400` with error code `legacy_message_field` and a `details.replacement` hint before any side effects run (use `conversation_ref` / `conversation_id` to address conversations, and triggers or scheduled events for `plain: true`). Zero values (`plain: false`, `recipient: ""`) are accepted, and `recipients` is ignored. Broker plugin inbound endpoints require `surface` (returning `400 inbound_surface_required` when omitted and `400 inbound_surface_mismatch` when it disagrees with the authenticated plugin identity).

#### Safe Idempotent Backfilling
The backfill process is safe and fully idempotent — messages that are already attributed to a conversation are skipped automatically. By default, the backfill runs in a safe **dry-run** mode, allowing operators to preview what would be migrated. The `--execute` flag must be explicitly passed to commit changes to the database.

#### Compound Keyset Resumability (DEF-81)
If a backfill operation is interrupted, it can be safely resumed from its last page of progress using the `--checkpoint` flag with the cursor printed in the previous run's report.
The backfill uses a robust **compound keyset cursor** `(created, id)` (rather than a strictly-greater-than timestamp). This eliminates the potential for permanent row loss on resume, ensuring that any messages sharing identical timestamps are correctly processed and never skipped during resumes.
:::

#### Handling Waiting-for-Input Notifications

When an agent signals `WAITING_FOR_INPUT` (by calling `sciontool status ask_user`), a notification is dispatched to all subscribed agents (including its creator). It arrives as a `message` from the waiting agent, with text such as `<agent> is WAITING_FOR_INPUT: <question>`.

* **Parent Agent Role**: If you are the parent agent that created the waiting agent, you may be the intended respondent. Use `scion message @<name>` to reply with the answer.
* **Peer Agent Rule**: Unrelated peer agents should **NOT** reply to waiting-for-input notifications. Answering a peer's input prompt wastes context tokens, causes false loop signals, and violates project-scoped boundaries. To request a peer's input, always send it an explicit message instead.

#### Halted Agent Notifications

When the platform [halts](/scion/concepts/#halted-phase-the-platform-ended-the-run) an agent (for example its Kubernetes pod was preempted or evicted, or it was killed for running out of memory), Scion sends one `HALTED` notification for that halt, with text such as:

```
worker-1 was halted by the platform (preempted). Workspace kept. Resume: scion resume worker-1.
```

The workspace part says what `scion resume` does with the workspace: `Workspace kept`, `Workspace re-cloned` (a workspace on the pod's own storage), or `Workspace may be re-cloned` (where it lives is not known).

Who receives it:

* **The agent's creator**, when they have no subscription to the agent or its project: the user who created the agent, or the agent that created it (while that agent still exists in the same project). A creator who has a subscription gets `HALTED` only if that subscription selects it.
* **Subscribers with the `HALTED` trigger.** `HALTED` is one of the default triggers of the subscription recorded when an agent is created with notify on, and one of the Web Dashboard's default and selectable triggers. The default triggers of `scion notifications subscribe` do not include it; add it with `--triggers`.
* **Subscribers with only the `ERROR` trigger**, when the halt replaced what would have been an `error` (for example a preempted pod whose workspace did not survive). They receive it with status `ERROR`, as they would have without the halt.

Each subscriber, including the creator, receives one notification per halt.

#### Notification Delivery Retries

If a notification cannot be delivered to a subscriber agent (for example because its Runtime Broker is not connected), it is not marked as sent. A notification to a `suspended` subscriber is kept pending without a delivery attempt and without starting its container, and is delivered by the first sweep after the agent resumes (only direct messages with `wake` resume a suspended agent). A notification to a [held](/scion/reference/agent-suspension/) subscriber is never delivered, even after the hold is lifted: it is recorded as `failed` with the reason `subscriber_held`. The Hub's sweep runs about every 5 minutes, and delivery is also retried when the Runtime Broker reconnects; after a failed attempt the next retry waits 5 minutes, doubling with each attempt up to one hour. Each notification records its number of delivery attempts (`dispatchAttempts`) and an outcome (`dispatchOutcome`): `delivered`, or `failed` with a reason (`dispatchReason`): `expired` once it is 24 hours old and still undelivered (including for a subscriber that stayed suspended or has no Runtime Broker), or `subscription_gone`, `subscriber_gone`, `watched_agent_gone` or `subscriber_held`. The outcome is empty while delivery is still pending. Notification list queries return at most 200 entries (newest first), and acknowledged notifications and terminal-failed agent notifications older than 30 days are purged automatically (unacknowledged user notifications are retained until acknowledged).

:::tip[Project-Scoped Message Isolation]
When using slug-based query paths or addressing agents via `agent:<name>` (e.g., `scion message agent:<name>`), Scion strictly scopes all message queries and deliveries by the active `ProjectID`. This ensures that even if different projects contain agents with identical names or slugs, messages are completely isolated within each project and never leak across project boundaries.
:::

### 4. Subscription Management and Agent Self-Service

* **Automatic Subscription**: The `--notify` flag on `scion start` is **deprecated**. When you start a sub-agent, Scion automatically registers your subscription via creation ancestry.
* **Explicit Subscription**: Use `scion notifications subscribe` when you need to subscribe to notifications from a peer agent that you did *not* create (the `--notify` flag has been removed from `scion message`).
* **Agent Self-Service Subscriptions**: Running agents in Hosted mode are empowered to programmatically manage their own notification subscriptions. Previously restricted to administrative users (returning a `403 Forbidden` for agents), agents with appropriate API credentials can now perform the following operations:
  - **CRUD Operations**: Live agents can list, create, update, and delete their own subscriptions via the Hub API or client utilities.
  - **Identity Qualification**: To prevent cross-project security leaks, every subscription request is qualified by the agent's specific `(project, slug)` coordinates.
  - **Granular Scopes**: Authorization gates require the agent token to hold the `project:read` scope for reading subscriptions and the `project:agent:notify` scope for writing (creating, updating, or deleting) subscriptions.
  - **Ownership Constraints**: Acknowledging notifications or modifying/deleting existing subscriptions strictly requires ownership validation, meaning an agent can only modify or acknowledge subscriptions that target or belong to itself.

### 5. Security Controls for Direct Messages

Scion employs strict, ingress-level security controls and invariants for Direct Messages (DMs) to prevent spoofing, cross-project injection, and message divergence:
- **Server-Side Sender Identity & Derivation**: Sender identity is forced server-side based on the authenticated request context, completely ignoring any sender claims in the payload. Furthermore, DM conversation keys are derived dynamically from the authenticated caller rather than trusting the payload, closing spoofed-sender conversation-selection vectors.
- **Canonical DM Key Enforcement**: Thread IDs (used as DM keys) undergo strict canonicality enforcement. Non-canonical kinds and UUIDs are rejected immediately at derivation without silent normalization, ensuring precise routing.
- **Participant Guard Consolidation**: A unified participant guard (`CheckDMParticipantKey`) protects all DM ingresses (adding/ensuring participants or merging conversations). This strict invariant guarantees that participant records cannot diverge from their canonical thread keys.
- **Publish Gating & Stamping**: Message publishing to real-time streams (SSE) is securely gated on successful database persistence (dual-write conversation stamping). This ensures that a message is never broadcasted to clients without being safely committed to history.

### 6. Sleep Anti-Pattern & Polling

:::danger[Avoid Sleep]
**Never use the shell `sleep` command to wait for external processes.** Running a blocking `sleep` loop keeps your agent alive but inactive, triggering the Hub's stall detector and leading to an automatic suspend.
:::

Instead, pair `sciontool status blocked` with a scheduled self-callback using `scion schedule create`:

```bash
# Correct way to wait 5 minutes for a build to finish:
scion schedule create --in 5m --message "Check build status" --agent "$(scion whoami --non-interactive --format json | jq -r .name)"
sciontool status blocked "Waiting for build job 103"
```
The scheduled message delivers the wake-up poke; `status blocked` tells the platform that your silence is intentional, keeping you from being suspended.

### 7. @mention Parsing & Conversation Addressing

`@<agent-name>` is now the **preferred addressing form** for sending messages to agents via the CLI (e.g., `scion message @tech-lead "..."`). This form addresses the agent's conversation directly.

When a human or an agent sends a message, Scion automatically scans for recipient targeting to fan-out notifications:

#### Body @mentions
Any name starting with `@` in the message body (e.g., `@dev-lead`) is automatically parsed. If the name matches an active agent within the same project, Scion generates a secondary message of type `mention` and delivers it to that agent.

#### Multi-Recipient Addressing
To send to multiple recipients at once, use the `group[...]` addressing form:
```bash
scion message "group[tech-lead, dev-agent, qa-agent]" "Let's review the deployment strategy"
```
A group send reports each recipient's outcome and exits `3` when only some recipients received the message; see [Group sends and exit codes](/scion/reference/cli/#scion-message-or-msg).

:::caution[Removed Flag]
The `--cc` flag has been removed from `scion message`. Use `group[...]` addressing or body `@mentions` for multi-recipient delivery instead.
:::

#### Validation & Integration Rules
1. **Deduplication**: If an agent is both `@mentioned` inside the body of a message and explicitly addressed as a recipient, Scion automatically deduplicates the list so they only receive a single `mention` message.
2. **Project Scope Restriction**: Mentions are restricted to the parent project boundary. Body-mentions can only be resolved and delivered to agents that belong to the *same* project. Unresolved names will result in a warning printed to stderr, but will not fail delivery of the primary message.
3. **Fan-Out Restrictions**: A single message is fanned out to a maximum of **10 recipients** per `@-mention` broadcast.
4. **Agent-Authored Mentions**: When an agent's message @mentions another agent, the Hub delivers the mention server-side, authorized like a direct message and charged to the sender's send budget. Mentions between the same pair of agents are also capped (10 deliveries per 10 minutes) to stop mention loops. A mention that is denied or rate-limited is skipped without failing the primary message.

