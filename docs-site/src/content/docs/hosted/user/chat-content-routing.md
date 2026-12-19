---
title: Route Chat Content to an Agent
description: Watch a bound group conversation and route matching messages to an agent using the chat.content_router preset or the scion trigger CLI.
---

You can watch a group conversation in your project and automatically route matching messages to an agent using the `chat` trigger source.

:::note[Experiments required]
Chat triggers require both `hub.triggers` and `hub.chat_triggers` to be enabled on the Hub. See [Triggers & Webhooks](/scion/hosted/user/triggers/) for an overview of the trigger system.
:::

## How conversation bindings work

A conversation emits `chat.message.*` trigger events **only** after a human project participant with `trigger.create` explicitly binds it to the project:

- **Group conversations only:** direct (1:1) conversations cannot be bound.
- **Explicit binding required:** `scion trigger create --chat <conversation>` never binds a conversation implicitly for any principal (human or agent). If the conversation is not bound yet, the Hub refuses the request and prints the bind command.
- **Unbinding fails closed:** unbinding a conversation stops future event emission and fire-time authorization while leaving existing triggers and historical records intact.

### 1. Bind a group conversation

Run `scion trigger chat bind` as a human participant who holds `trigger.create` in the conversation's project:

```bash
scion trigger chat bind <conversation-id>
```

List active conversation bindings in the current project:

```bash
scion trigger chat bindings
```

## Route messages with the CLI

Create a chat trigger attached to a bound conversation with `--chat <conversation>`, a CEL match expression (`--where`), a concurrency subject (`--subject`), and a `message` action:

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

To automatically add an emoji reaction on behalf of the addressed agent(s) when a human message matches a rule, attach a `react` action (`--action react --emoji <emoji>`) to a bound `--chat` conversation. Put a cheap CEL prefilter first so a model-backed `system_one:` rule only runs on human messages with a resolved addressee:

```bash
scion trigger create \
  --name ack-on-request \
  --chat <conversation-id> \
  --where 'event.attributes.origin == "user" && event.attributes.addressee_basis != "none"' \
  --where 'system_one:{"inputs":["event.message.body"],"spec":{"version":1,"binding":{"instance":"<instance-name>"},"questions":[{"id":"is_request","type":"binary","instructions":"Is the sender asking the addressed agent to take an action?"}],"output":{"question":"is_request"}}}' \
  --action react --emoji 👍
```

`react` triggers require `trigger.react_as_agent` (held by project owners, project admins, and hub admins; not available to agents). Every active mentioned agent (or the conversation's active default agent when no agent was mentioned) reacts, up to 8 agents per fire.

### Auto-react with the `chat.auto_react` preset

Instead of installing separate binary rules per reaction type, use the `chat.auto_react` preset to classify each addressed user message once into `ack` (`👍`), `agree` (`❤️`), `humor` (`😄`), or `none` (abstain with no reaction). Pass your project's configured System One `instance` or `pool`:

```bash
# Preview the compiled [CEL prefilter, System One choice] rule chain
scion trigger preset apply chat.auto_react \
  --field instance=<instance-name> \
  --dry-run

# Apply the preset with a fail-closed by-answer reaction map (no fallback emoji)
scion trigger preset apply chat.auto_react \
  --name auto-react-group \
  --field instance=<instance-name> \
  --field conversation_id=<conversation-id> \
  --action react \
  --by-answer ack=👍 --by-answer agree=❤️ --by-answer humor=😄
```

Optional preset fields include `reactions` (`core` default, `core_celebrate` adding `celebrate` → `🎉`, `core_looking` adding `looking` → `👀`, or `all`), `conversation_id`, and `strict_direct_address` (`"false"` or `"true"`, skipping messages that also mention human users). Because the preset omits a fallback `--emoji`, unmapped or missing answers fail closed without adding a reaction.

## Route messages with the `chat.content_router` preset

The `chat.content_router` preset compiles a regex pattern and optional conversation filter into a typed env v3 CEL rule with subject `event.subject` (`reuse` mode) and a suggested `message` action.

### In the Web Dashboard

1. Open your project's **Triggers** page and click **Create Trigger**.
2. Select **Chat** as the source.
3. In the **Preset** tab, choose **Chat Content Router** (`chat.content_router`).
4. Enter a literal RE2 `pattern` (for example `(?i)deploy\s+prod`).
5. Optionally enter a bound `conversation_id` to restrict matching to one bound conversation (leave blank to match any bound conversation in the project).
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
// Scope a project-wide chat trigger to a single bound conversation by ID
event.message.context.conversation.id == "11111111-1111-1111-1111-111111111111" &&
  event.message.body.contains("rollback")
```

```cel
// Match human messages with a resolved addressee (mention or conversation default agent)
event.attributes.origin == "user" &&
  event.attributes.addressee_basis != "none" &&
  size(event.message.addressee.agent_ids) > 0
```

:::tip[Avoiding agent loops]
Agent-sent messages are excluded by default. Only pass `--include-agent-messages` when you intentionally want a trigger to observe agent posts, and guard on `event.actor.slug` or `event.actor.id` to prevent feedback loops.
:::

## Unbinding a conversation

To stop a conversation from emitting trigger events:

```bash
scion trigger chat unbind <conversation-id-or-binding-id>
```
