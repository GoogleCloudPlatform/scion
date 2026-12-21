---
title: Route Chat Content to an Agent
description: Enable project chat trigger sources for group and direct conversations and route or react to matching messages using presets or the scion trigger CLI.
---

You can watch group conversations and (for auto-reactions) direct conversations in your project using the `chat` trigger source.

:::note[Experiments required]
Chat triggers require both `hub.triggers` and `hub.chat_triggers` to be enabled on the Hub. Enabling direct (1:1 DM) conversations (`scion trigger chat enable --direct` or bare `scion trigger chat enable`) also requires the server-only `hub.chat_triggers_direct` experiment. See [Triggers & Webhooks](/scion/hosted/user/triggers/) for an overview of the trigger system.
:::

## Enable project chat trigger sources

Chat conversations emit `chat.message.*` trigger events **only** after a human project administrator holding `trigger.chat_manage` (project owner, project admin, hub admin, or super admin) explicitly enables chat trigger sources for the project:

```bash
# Enable both group and direct conversations (requires hub.chat_triggers_direct)
scion trigger chat enable

# Or enable only one kind (partial update; leaves the other kind unchanged)
scion trigger chat enable --group
scion trigger chat enable --direct

# Check current status (shows stored flags and whether direct is active; also available in agent mode)
scion trigger chat status
scion trigger chat status --json
```

- **Visibility warning:** Enabling `--group` captures messages from all group conversations in the project as trigger events readable by project members holding `trigger.read`. Enabling `--direct` captures members' direct messages with non-sealed project agents as trigger events readable by project members holding `trigger.read`.
- **Direct experiment prerequisite:** `--direct` (and bare `scion trigger chat enable`) requires `hub.chat_triggers_direct` on the Hub; while that experiment is off, enabling direct is refused with `400`, any previously stored `direct: true` flag stays inert (`scion trigger chat status` reports `DIRECT ACTIVE: no` and `--json` includes `directActive: false`), and `enable --group` / `disable --group` leave the stored `direct` flag and its records untouched.
- **Explicit project enablement required:** `scion trigger create --chat <conversation>` never enables chat trigger sources implicitly for any principal (human or agent). If the matching project chat source is disabled, the Hub refuses the request with an enable hint.
- **Direct (1:1 DM) coverage rules:** Direct conversations emit events only for native human-to-agent DMs whose peer agent belongs to the project and is neither sealed (`message_mode: none`), held, nor deleted. Direct-conversation events match only `react` triggers authored by human admins (`trigger.react_as_agent`); reactions are visible only to the two DM principals and never send reaction notices to third-party agents.
- **Disabling fails closed:** Disabling stops future event emission and fire-time authorization immediately. `scion trigger chat disable --direct` and bare `scion trigger chat disable` (which sends `DELETE` to disable both kinds) are always honoured—even while `hub.chat_triggers_direct` is off—and purge direct-conversation trigger events and fires for the project when `direct` was enabled; disabling `--group` leaves existing triggers and historical group records intact until normal retention.

## Route messages with the CLI

Create a chat trigger attached to a group conversation with `--chat <conversation>`, a CEL match expression (`--where`), a concurrency subject (`--subject`), and a `message` action:

```bash
scion trigger create \
  --name prod-deploy-router \
  --chat <conversation-id> \
  --where 'event.message.body.matches("(?i)deploy\\s+prod")' \
  --subject 'event.subject' \
  --on-subject reuse \
  --agent lead \
  --message 'Matched chat message in ${event.subject}' \
  --wake
```

When `--type` is omitted with `--chat`, it defaults to `chat.message.text`. Pass `--type chat.message.*` to match all chat message event kinds (text, events, and reactions).

For chat-source `message` actions, you can also attach recent conversation context with `--history <1..50>` and/or `--history-since <duration>` (`> 0` and `<= 24h`, e.g. `30m`). Fired `trigger.fired` envelopes carry `facts` (the hub-captured `trigger_chat` snapshot), `reply_to` (`{conversation_id, thread_id?, message_id}`), and `external_payload.history` when history flags are configured.

When combining a cheap CEL guard with a `system_one:` rule on a `--chat` trigger, `system_one` sees the chat-scoped `trigger_chat` content environment v1 (a superset of `trigger`), so you can select `"inputs": ["event.message.body"]` (and other curated `event.message.*` / `event.actor.*` fields) directly; `"inputs": ["event.payload"], "payload_paths": ["body"]` also remains valid as the portable form for mixed-source rules (see [System One elements](/scion/hosted/user/triggers/#system-one-elements)).

### List chat triggers

Filter the project's triggers to only chat triggers:

```bash
scion trigger list --source chat
```

## Acknowledge matching messages with a reaction

To automatically add an emoji reaction on behalf of the addressed agent(s) when a human message matches a rule, attach a `react` action (`--action react --emoji <emoji>`) to a `--chat` trigger. Put a cheap CEL prefilter first so a model-backed `system_one:` rule only runs on human messages with a resolved addressee:

```bash
scion trigger create \
  --name ack-on-request \
  --chat <conversation-id> \
  --where 'event.attributes.origin == "user" && event.attributes.addressee_basis != "none"' \
  --where 'system_one:{"inputs":["event.message.body"],"spec":{"version":1,"binding":{"instance":"<instance-name>"},"questions":[{"id":"is_request","type":"binary","instructions":"Is the sender asking the addressed agent to take an action?"}],"output":{"question":"is_request"}}}' \
  --action react --emoji 👍
```

`react` triggers require `trigger.react_as_agent` (held by project owners, project admins, and hub admins; not available to agents). In group conversations, every active mentioned agent (or the conversation's active default agent when no agent was mentioned) reacts, up to 8 agents per fire. In direct conversations, the peer agent reacts (`addressee_basis == "dm_peer"`).

### Auto-react with the `chat.auto_react` preset

Instead of installing separate binary rules per reaction type, use the `chat.auto_react` preset to classify each addressed user message once into `ack` (`👍`), `agree` (`❤️`), `humor` (`😄`), or `none` (abstain with no reaction). Pass your project's configured System One `instance` or `pool` (list available instances with `scion system-one instances` or `scion admin system-one instance list`).

`scion trigger preset apply chat.auto_react` automatically derives the fail-closed `react` action and `by_answer` map from the preset's `reactions` set—no `--action react` or `--by-answer` boilerplate is needed unless you want to override the defaults:

```bash
# Preview the compiled [CEL prefilter, System One choice] rule chain and derived by_answer map
scion trigger preset apply chat.auto_react \
  --field instance=<instance-name> \
  --dry-run

# Apply the preset for group conversations (derives by_answer automatically)
scion trigger preset apply chat.auto_react \
  --name auto-react-group \
  --field instance=<instance-name> \
  --field conversation_kind=group

# One-step setup (human-only): create the trigger and enable the matching project chat source
scion trigger preset apply chat.auto_react \
  --name auto-react-group \
  --field instance=<instance-name> \
  --field conversation_kind=group \
  --enable-chat-source

# Or scope auto-reactions specifically to direct (1:1 DM) conversations (requires hub.chat_triggers_direct)
scion trigger preset apply chat.auto_react \
  --name auto-react-dm \
  --field instance=<instance-name> \
  --field conversation_kind=direct \
  --enable-chat-source
```

- **One-step `--enable-chat-source` (human-only):** opt-in flag on `scion trigger preset apply` for `chat.*` presets (default `false`; omitting it never enables any chat source). Refused in agent mode before any network call—same human-only policy as `scion trigger chat enable` (agents author or propose the trigger and ask a project administrator to run `scion trigger chat enable`). When set, the CLI creates the trigger first and then enables the matching project chat source (`group` for `conversation_kind=group`, `direct` for `conversation_kind=direct`, or `group` plus a `--direct` hint for `conversation_kind=any`/omitted so `direct` is never enabled implicitly). If enabling fails after trigger creation, the CLI exits non-zero and prints the `scion trigger chat enable` command to finish manually.

Optional preset fields include:

- `reactions`: `core` (default: `ack`, `agree`, `humor`), `core_celebrate` (adds `celebrate` → `🎉`), `core_looking` (adds `looking` → `👀`), or `all`.
- `conversation_id`: optional conversation UUID (or `conv:<uuid>`) to restrict matching to one conversation.
- `conversation_kind`: `any` (default, matches both group and direct conversations), `group`, or `direct`. When set to `group` or `direct`, the preset adds `event.message.context.conversation.kind == "<kind>"` to the CEL prefilter.
- `strict_direct_address`: `"false"` (default) or `"true"`, requiring `mention_user_count == "0"` in the CEL prefilter so messages that also `@mention` human users are skipped. Note that `strict_direct_address` is **not** a no-op in direct messages: `mention_user_count` counts human `@mentions` in the message body, so a DM message that `@mentions` another user is excluded when `strict_direct_address` is `"true"`.

Because the preset omits a fallback `--emoji`, unmapped or missing answers fail closed without adding a reaction.

:::note[Direct-message classifier cost]
Unlike group conversations—where unaddressed messages are filtered out in CEL before reaching System One—**every** user text message (2–4000 bytes) in an enabled direct conversation resolves to `addressee_basis == "dm_peer"` and reaches any matching System One classifier. Classifier volume is bounded by per-conversation, per-agent, and per-project rate limits, the pending event cap, the per-event System One allowance, and your bound instance's configured limits.
:::

## Route messages with the `chat.content_router` preset

The `chat.content_router` preset compiles a regex pattern and optional conversation filter into a typed env v3 CEL rule with subject `event.subject` (`reuse` mode) and a suggested `message` action.

### In the Web Dashboard

1. Open your project's **Triggers** page and click **Create Trigger**.
2. Select **Chat** as the source.
3. In the **Preset** tab, choose **Chat Content Router** (`chat.content_router`).
4. Enter a literal RE2 `pattern` (for example `(?i)deploy\s+prod`).
5. Optionally enter a `conversation_id` to restrict matching to one conversation (leave blank to match any enabled group conversation in the project).
6. Choose the target agent and save.

### From the CLI

Preview the compiled rule with `--dry-run`:

```bash
scion trigger preset apply chat.content_router \
  --field pattern='(?i)deploy\s+prod' \
  --dry-run
```

Or apply it directly to create a trigger:

```bash
scion trigger preset apply chat.content_router \
  --name prod-deploy-router \
  --field pattern='(?i)deploy\s+prod' \
  --field conversation_id=<conversation-id> \
  --agent lead \
  --message 'Matched chat message in ${event.subject}' \
  --wake
```

## Typed CEL facts for chat triggers

Chat triggers evaluate under trigger environment v3 with typed `event.message.*`, `event.actor.*`, and `event.target.*` facts:

```cel
// Match text messages from human users mentioning a severity tag
event.message.kind == "text" &&
  event.actor.kind == "user" &&
  event.message.body.matches("(?i)\\bsev[12]\\b")
```

```cel
// Scope a project-wide chat trigger to a single conversation by ID
event.message.context.conversation.id == "11111111-1111-1111-1111-111111111111" &&
  event.message.body.contains("rollback")
```

```cel
// Match human messages with a resolved addressee (mention, default agent, or DM peer)
event.attributes.origin == "user" &&
  event.attributes.addressee_basis != "none" &&
  size(event.message.addressee.agent_ids) > 0
```

:::tip[Avoiding agent loops]
Agent-sent messages are excluded by default. Only pass `--include-agent-messages` when you intentionally want a trigger to observe agent posts, and guard on `event.actor.slug` or `event.actor.id` to prevent feedback loops.
:::

## Disable chat trigger sources

To disable chat trigger sources for the project:

```bash
# Disable both group and direct conversations (purges direct-conversation trigger events and fires)
scion trigger chat disable

# Or disable only one kind
scion trigger chat disable --group
scion trigger chat disable --direct
```
