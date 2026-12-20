# scion-plugin-discord

Discord message broker plugin for the Scion hub. Provides bidirectional messaging between Discord channels and Scion agents.

**Two operating modes:**
- **Plugin mode** (default) — runs as a [go-plugin](https://github.com/hashicorp/go-plugin) subprocess managed by the hub
- **Standalone mode** — runs as an independent gRPC service with HA support via Postgres advisory locks

**Outbound:** Hub publishes `StructuredMessage`s → plugin formats and sends them to linked Discord channels via the Bot API, using per-agent webhooks for distinct agent identities (custom name + avatar).
**Inbound:** Discord messages (via Gateway) → plugin converts to `StructuredMessage`s → delivered to agents via the hub's inbound endpoint.

## Prerequisites

- **Platform:** Unix host (Linux or macOS). This plugin is Unix-only and does not build for `GOOS=windows` because inbound attachment writes rely on Unix-only `projectfs.WriteAttachment`.
- Scion hub running with FanOutBroker support (`server.message_broker.types`)
- A Discord account with permission to create applications at [discord.com/developers](https://discord.com/developers/applications)
- Go 1.26+ (for building from source)
- **Standalone mode only:** PostgreSQL database shared with the hub

## Setup Guide

### 1. Create the Discord Bot

1. Go to [discord.com/developers/applications](https://discord.com/developers/applications) and click **New Application**
2. Name it (e.g., "Scion"), then go to the **Bot** tab
3. Click **Reset Token** and copy the bot token (you'll need it for `settings.yaml`)
4. Copy the **Application ID** and **Public Key** from the **General Information** tab

#### Enable Privileged Gateway Intents

Under the **Bot** tab, scroll to **Privileged Gateway Intents** and enable:

- **Message Content Intent** — required for reading @-mention message text. There is no slash-command-only fallback mode.
- **Server Members Intent** — required for resolving user information

> **Note:** Scion bots are self-hosted and typically serve <100 guilds, so privileged intents are straightforward to enable without Discord's verification process.

### 2. Invite the Bot to Your Server

Go to the **OAuth2** tab, then **URL Generator**:

1. Select scopes: `bot` and `applications.commands`
2. Select the bot permissions listed below (or use the permissions integer `329101954112`)
3. Copy the generated URL and open it to invite the bot

> **Multi-server:** The same invite URL works for all servers. Each server admin opens the URL and selects their server. See [Multi-Server Setup](#multi-server-setup) for details.

#### Required Bot Permissions

| Permission | Purpose |
|-----------|---------|
| Send Messages | Post agent responses in channels |
| Send Messages in Threads | Reply within conversation threads |
| Create Public Threads | Create thread-per-conversation |
| Embed Links | Rich embed formatting for agent responses |
| Read Message History | Access thread context for conversations |
| View Channels | Discover and read linked channels |
| Use Application Commands | Register and respond to `/scion` slash commands |
| Manage Threads | Archive/unarchive conversation threads |
| Manage Webhooks | **Required for per-agent identity** — each agent appears with its own name and avatar via Discord webhooks |
| Add Reactions | Acknowledge messages (optional) |

> **Manage Webhooks** must be granted either via Server Settings → Roles → [Bot role] → enable Manage Webhooks, or included in the OAuth2 invite URL permissions. Without it, all messages will be sent as the bot user instead of with per-agent personas.

### 3. Build and Install

The plugin binary must be built separately from the hub. The hub discovers it by name (`scion-plugin-discord`) on `$PATH` or via an explicit `path` in `settings.yaml`.

```bash
cd extras/scion-discord
go build -o scion-plugin-discord ./cmd/scion-plugin-discord
sudo install scion-plugin-discord /usr/local/bin/
```

### 4. Configure settings.yaml

Add the Discord plugin to the hub's `settings.yaml` (note that `plugins` MUST be nested under the `server` block):

```yaml
server:
  message_broker:
    enabled: true
    types:
      - discord

  plugins:
    broker:
      discord:
        config:
          bot_token: "your-bot-token"
          application_id: "your-application-id"
          public_key: "your-public-key"

          # Per-guild command registration (instant, recommended for multi-server).
          # Comma-separated list of Discord guild (server) IDs.
          # Leave empty for global commands (can take up to 1 hour to propagate).
          # guild_ids: "111111111111111111,222222222222222222"
          guild_ids: ""

          # SQLite database for channel links, user mappings, and state.
          # Default: discord.db (relative to hub working directory).
          db_path: /var/lib/scion/discord.db

          # Optional tuning.
          # send_queue_size: 100     # max queued messages per channel
          # send_min_delay: 50ms     # minimum delay between sends (rate limiting)
          # agent_cache_ttl: 30s     # how long to cache agent lists from hub
          # async_create: true       # opt /scion thread in to async agent create
```

### 5. Start the Hub

```bash
sudo systemctl restart scion-hub

# Or manually
./scion server
```

The hub will discover and launch `scion-plugin-discord` as a managed subprocess. Look for `Discord broker configured` in the logs to confirm startup.

### 6. Link a Discord Channel

1. **Invite the bot** to your Discord server using the OAuth2 URL
2. **Run `/scion setup`** in any channel → select a project from the list
3. **Register your identity:** run `/scion register` → click the link → authenticate on your hub's profile page (`/profile/discord`)

## Multi-Server Setup

The Discord bot supports multiple servers simultaneously with a single bot token and Gateway connection.

### Invite to Additional Servers

The same OAuth2 invite URL works for all servers — each server admin selects their server in Discord's authorization dialog. No per-server unique URLs are needed.

### Configure Guild IDs

For instant slash command availability on specific servers, set `guild_ids` to a comma-separated list of Discord guild (server) IDs:

```yaml
guild_ids: "111111111111111111,222222222222222222"
```

To find a guild ID: enable Developer Mode in Discord (Settings → Advanced → Developer Mode), then right-click the server name → Copy Server ID.

**Registration modes:**

| Config | Behavior |
|--------|----------|
| `guild_ids: ""` (default) | Global registration — commands appear on ALL servers (may take up to 1hr) |
| `guild_ids: "<id1>,<id2>"` | Per-guild registration — commands appear instantly on listed servers only |
| `guild_id: "<id>"` | (Deprecated) Same as guild_ids with a single ID |

When using per-guild registration, unlisted servers will not have `/scion` commands available. The bot is effectively non-functional on those servers.

### Guild Removal

When the bot is removed from a server, all channel links for that server are automatically deactivated. Messages will no longer be sent to channels on the removed server.

If a server experiences a temporary Discord outage, links are preserved and resume automatically when the server becomes available again.

### Trust Model

**One bot = one trust domain.** All servers sharing the same bot token can see the same set of projects (via `/scion setup`). User registration is per-user, not per-server — a user registered on one server is registered on all servers the bot serves.

If you need isolation between servers, use separate bot tokens (separate Discord Applications) with separate Scion hub deployments.

### Operational Notes

- **Rate limits** are shared across all servers (one bot token = one Discord REST API budget)
- **User registration** is per-user, not per-server
- **Channel links** include the server name for disambiguation in `/scion info` output
- **Sharding** is not supported — Discord requires sharding at 2,500+ guilds, which is beyond typical self-hosted Scion deployments

## Agent-Led Installation and Setup

If you are using an AI coding assistant or deployment agent (like Antigravity) to set up and configure this plugin on your Scion instance, you can guide the agent with the following instructions:

### 1. Interactive Information Gathering
An agent should proactively ask the user for:
- **Discord Bot Token:** (e.g. `MTUxNDcwOD...`)
- **Discord Application ID:** (e.g. `1514708...`)
- **Discord Public Key (Optional):**

Upon receiving the **Application ID**, the agent can automatically construct and output the Discord Server Invitation URL using the required permissions integer `329101954112` (which covers all mandatory permissions, including `Manage Webhooks`):
```text
https://discord.com/api/oauth2/authorize?client_id=<APPLICATION_ID>&permissions=329101954112&scope=bot%20applications.commands
```

### 2. Remote Configuration via gcloud ssh
The agent can automatically configure your remote GCE server:
1. **Identify GCE Instance:** Determine the running instance name, zone, and project ID.
2. **Build and Install Plugin:** Compile the binary locally or directly on the remote VM, and install to `/usr/local/bin/scion-plugin-discord`.
3. **Inject Settings:** Append or modify the YAML configuration inside the remote settings file (located at `/home/scion/.scion/settings.yaml`).
4. **Service Restart & Verification:** Safely restart the service and stream the logs.

### 3. Agent Prompts
You can copy and paste the following prompt to have an agent execute this installation:

> **Agent Prompt:**
> Please configure the Discord plugin on our active Scion Hub instance.
> 
> 1. Ask me for my Discord Bot Token and Application ID.
> 2. Once I provide the Application ID, generate and output my Discord bot server invite link with permissions set to `329101954112`.
> 3. SSH into the active GCE VM and configure the `/home/scion/.scion/settings.yaml` file:
>    - Ensure `- discord` is enabled under `server.message_broker.types`.
>    - Add the `server.plugins.broker.discord` block with the provided token and app-id (ensure `plugins` is nested under `server:` and not at the root level).
>    - Set `db_path` to `/home/scion/.scion/discord.db`.
> 4. Run `sudo systemctl restart scion-hub` and check the logs via `journalctl` to verify that the message `Discord gateway connected` or `Discord bot ready` is present.

### 4. Verification Checklist (for the Agent)
The agent should verify the following to confirm a successful installation:
- [ ] `which scion-plugin-discord` returns `/usr/local/bin/scion-plugin-discord`.
- [ ] The SQLite database directory for `db_path` exists and is writable by the `scion` user.
- [ ] `/home/scion/.scion/settings.yaml` is valid YAML and includes the `discord` broker type.
- [ ] The `plugins:` block is properly nested under the `server:` block in `/home/scion/.scion/settings.yaml`.
- [ ] `systemctl is-active scion-hub` returns `active`.


## User Guide

### Slash Commands

All commands are subcommands of `/scion`:

| Command | Description |
|---------|-------------|
| `/scion setup` | Link this channel to a Scion project |
| `/scion unlink` | Unlink this channel from its project |
| `/scion agents` | List agents in the linked project with real-time state |
| `/scion default [agent]` | Set, change, or show the default agent |
| `/scion status <agent>` | Show detailed status for an agent |
| `/scion send <path>` | Send a file from the shared scratchpad by absolute path or partial-name search |
| `/scion register` | Link your Discord account to your Scion hub identity |
| `/scion unregister` | Remove your Discord account link |
| `/scion info` | Show your registration status |
| `/scion settings` | Configure channel notification settings |
| `/scion help` | Show available commands |

Commands that modify configuration (`setup`, `unlink`) require Discord's **Manage Channels** permission.

### Registration Flow

1. Run `/scion register` in any channel (response is ephemeral — only you can see it)
2. Click the profile link button in the response
3. Authenticate on the hub and confirm the 6-character code
4. The plugin detects confirmation and stores the link

Registration codes expire after 15 minutes. Run `/scion register` again for a fresh code.

### File Retrieval (`/scion send`)

The `/scion send <path>` command allows you to retrieve files from your project's **shared scratchpad directory** directly inside Discord:

- **Fuzzy Search & Selector**: You can specify an absolute path or a partial filename. If multiple files match, the bot presents an interactive button picker (for up to 5 matches) to let you select the exact file.
- **Path Confinement**: All file retrieval operations are strictly confined to the `/scion-volumes/` mount.
- **Symlink Protection**: The command includes robust symlink traversal validation. Symlinks pointing outside of `/scion-volumes/` are rejected to prevent directory traversal and exfiltration of host system files.

### Sending Messages to Agents

Messages are routed based on @-mentions. If a default agent is set and the message is plain text (no `@mention`), it is automatically routed to the default agent.

| Pattern | Routing |
|---------|---------|
| `hello, can you help?` | Routes to the default agent (if set) |
| `@BotName message` | Routes to the default agent |
| `@agentslug message` | Routes to the named agent |
| `@all message` | Broadcasts to ALL agents in the linked project |
| *(reply to a bot message)* | Continues the conversation with the same agent |

The bot strips @-mentions from the message text before forwarding to the agent. Use `/scion default` to set, change, or clear the default agent.

### Receiving Messages from Agents

- **Agent replies** appear in the linked channel with the agent's own name and avatar (via webhooks)
- **Rich formatting** uses Discord embeds for structured responses
- **Agent avatars** are generated via [RoboHash](https://robohash.org/) based on the agent slug
- Messages exceeding Discord's 2000-character limit are split or truncated
- Embed descriptions exceeding 4096 characters are truncated with `[truncated]`

### Agent Identity (Webhooks)

Each agent appears in Discord with a distinct username and avatar, powered by Discord webhooks. The plugin lazily creates one webhook per channel ("Scion Agent Relay") and sends messages through it with per-agent `username` and `avatar_url` parameters. This requires the **Manage Webhooks** permission.

If the permission is not granted, messages fall back to the bot's own identity.

## Configuration Reference

### Plugin Config Keys

These keys go in `plugins.broker.discord.config` in `settings.yaml`:

| Key | Required | Default | Description |
|-----|----------|---------|-------------|
| `bot_token` | **Yes** | — | Discord bot token |
| `application_id` | **Yes** | — | Discord application ID |
| `public_key` | No | — | Discord application public key |
| `guild_ids` | No | — | Comma-separated guild IDs for per-guild slash command registration (instant updates). Empty = global commands (may take up to 1hr to propagate) |
| `guild_id` | No | — | (Deprecated) Alias for `guild_ids`; accepts a single guild ID |
| `db_path` | No | `discord.db` | Path to SQLite database for persistent state |
| `mention_routing` | No | `true` | Enable @-mention routing for messages |
| `send_queue_size` | No | `100` | Max queued outbound messages per channel |
| `send_min_delay` | No | `50ms` | Minimum delay between sends (rate-limit protection) |
| `agent_cache_ttl` | No | `5m` | TTL for cached agent lists from the hub |
| `async_create` | No | `true` | `/scion thread` asks the hub for an asynchronous create. The hub answers as soon as the broker accepts the create; the bot then edits the thread's status message with each launch step (shown as its code, for example `image_pull`). It ends with "✅ Ready — agent `<slug>`" once the agent is running, "❌ Agent `<slug>` failed to start (`<code>`): <message>" when the launch fails, or "⚠️ Couldn't confirm that agent `<slug>` started: <reason>." when the wait ends first (the launch budget ran out, the agent was deleted, the hub refused the status read, or it gave up 13 minutes after the command, the limit of the Discord interaction; the agent may still start). The thread is bound and the kickoff is sent only once the agent is running; after a failure or an unconfirmed start the thread stays unbound (bind it later with `/scion default <agent>`). A hub or broker without async launch answers synchronously, as before. `false` always uses the synchronous create. |
| `register_url` | No | `hub_url` | Public URL for user-facing registration links. Used instead of internal `hub_url` to fix broken links behind auth proxies. |
| `send_search_root` | No | `/scion-volumes/` | Configurable base directory for file searches when executing `/scion send` commands. |

### Example settings.yaml (Complete)

```yaml
server:
  message_broker:
    enabled: true
    types:
      - broker-log
      - discord

  plugins:
    broker:
      broker-log:
        self_managed: true
        address: "localhost:9091"
      discord:
        config:
          bot_token: "MTIzNDU2Nzg5.example.token"
          application_id: "123456789012345678"
          public_key: "abcdef1234567890abcdef1234567890abcdef1234567890"
          guild_ids: "987654321098765432,123456789012345678"
          db_path: /var/lib/scion/discord.db
```

## Architecture

```
Discord Gateway API
     │
     ▼
 ┌──────────────────┐   Gateway events     ┌──────────────────────┐
 │  Discord Channels │ ◄───────────────── │  scion-plugin-       │
 │  & DMs            │ ──────────────────►│  discord              │
 └──────────────────┘   Bot API / Webhooks│                      │
                                          │  ┌─ CommandHandler   │
                                          │  ├─ CallbackHandler  │
                                          │  ├─ RegistrationHndlr│
                                          │  ├─ WebhookManager   │
                                          │  └─ SendQueue        │
                                          │        │             │
                                          │  SQLite (state)      │
                                          └──────────┬───────────┘
                                                     │ go-plugin RPC
                                                     ▼
                                          ┌──────────────────────┐
                                          │     Scion Hub        │
                                          │   (FanOutBroker)     │
                                          │                      │
                                          │  ┌─ broker-log       │
                                          │  ├─ discord    ◄─────│
                                          │  └─ chat-app         │
                                          └──────────────────────┘
```

- **FanOutBroker spoke:** The plugin runs as one of potentially several broker spokes. The hub publishes messages to all configured spokes concurrently.
- **Gateway mode:** The plugin connects to Discord via WebSocket Gateway (not HTTP interactions), receiving real-time message events.
- **Registration** uses a hub-issued 6-character code. The user generates a code via `/scion register`, then confirms it on the hub's `/profile/discord` page.
- **SQLite state** persists channel links, user mappings, conversation contexts, notification preferences, and pending ask-user callbacks across restarts.
- **Send queue** uses per-channel worker goroutines with configurable rate limiting to avoid Discord 429 errors.
- **Webhook identity** gives each agent a unique name and RoboHash avatar in Discord, managed per-channel with automatic recreation if deleted.

## Standalone Mode (HA Deployment)

Standalone mode runs the Discord bot as an independent service, communicating with the hub via gRPC. This enables high-availability deployments with automatic failover.

### How It Works

- The binary detects standalone mode via `--standalone` flag or `DISCORD_STANDALONE=true` env var
- A Postgres advisory lock held on a dedicated database connection ensures only one instance opens the Discord Gateway at a time (Discord enforces one WebSocket session per bot token)
- The lock holder periodically verifies the connection is alive; on loss, it closes the Gateway and re-enters standby
- All instances serve gRPC and answer health checks; only the lock holder reports `SERVING` (see [Health Checks (Cloud Run)](#health-checks-cloud-run))
- The lock holder runs the Gateway; standby instances retry every ~30s
- On primary failure, Postgres releases the session-level lock when it ends the holder's database session, and a standby promotes after a takeover delay (~30–60s after the lock is released) to prevent dual-Gateway storms
- Outbound messages (hub → Discord) are delivered via REST API, which works from any instance — only the Gateway connection is serialized

### Quick Start (Standalone)

```bash
# Build
cd extras/scion-discord
go build -o scion-plugin-discord ./cmd/scion-plugin-discord

# Run
export DATABASE_URL="postgres://user:pass@localhost:5432/scion?sslmode=disable"
export DISCORD_BOT_TOKEN="your-bot-token"
export DISCORD_APPLICATION_ID="your-app-id"
export DISCORD_HUB_URL="https://your-hub.example.com"
export DISCORD_BROKER_ID="your-broker-uuid"
export DISCORD_HMAC_KEY="your-base64-hmac-key"
./scion-plugin-discord --standalone
```

### Docker

```bash
# Build from repository root
docker build -f extras/scion-discord/Dockerfile -t scion-discord .

# Run
docker run -e DATABASE_URL=... -e DISCORD_BOT_TOKEN=... scion-discord
```

### Required Environment Variables

| Variable | Required | Default | Description |
|----------|----------|---------|-------------|
| `DATABASE_URL` | **Yes** | — | Postgres connection string (shared with hub) |
| `DISCORD_BOT_TOKEN` | **Yes** | — | Discord bot token from Developer Portal |
| `DISCORD_APPLICATION_ID` | Recommended | — | For slash command registration |
| `DISCORD_PUBLIC_KEY` | No | — | For interaction verification |
| `DISCORD_HUB_URL` | **Yes** | — | Hub base URL for registration API / inbound delivery |
| `DISCORD_BROKER_ID` | **Yes** | — | Registered broker ID (UUID) |
| `DISCORD_HMAC_KEY` | **Yes** | — | Base64-encoded HMAC secret for hub authentication |
| `DISCORD_GUILD_IDS` | No | — | Comma-separated guild IDs for per-guild commands |
| `DISCORD_GUILD_ID` | No | — | (Deprecated) Alias for `DISCORD_GUILD_IDS` |
| `GRPC_PORT` | No | `50051` | gRPC listen port |
| `CONFIG_FILE` | No | — | Path to local YAML config file |
| `UPDATE_HOOK` | No | — | Command to run on update signal (default: exit for platform restart) |

### Health Checks (Cloud Run)

In standalone mode the binary registers the standard gRPC health service (`grpc.health.v1.Health`) on `GRPC_PORT`. The status is set on the overall service (empty service name), so a probe does not need a service name.

The status is `SERVING` only while the instance holds the gateway lock. It is `NOT_SERVING` while the instance is starting, while it is a standby, after it loses the lock, and when the database or the database proxy is unreachable.

Timing, from the lock loop's 30 s interval and its 5 s connection check timeout:

- **Detection:** the lock holder pings its dedicated lock connection once per interval. If the ping fails immediately (for example, the proxy closed the connection or the connection was reset), the status becomes `NOT_SERVING` within 30 s of the failure. If the ping hangs, the 5 s timeout applies and the status becomes `NOT_SERVING` within 35 s.
- **Recovery:** the instance re-acquires the lock without a restart. The lock must be acquirable on two consecutive ticks (the takeover delay), so the status returns to `SERVING` 30–60 s after the database is reachable again.
- **Startup:** the status starts as `NOT_SERVING`. Startup retries the initial database connection until it succeeds. The store then opens with a single ping; if that ping fails, the process exits and Cloud Run replaces the container. After the store opens, the lock loop needs two consecutive ticks, so `SERVING` comes at least 30 s after the database is reachable. A new instance that starts while another instance holds the lock (for example during a revision rollout) stays `NOT_SERVING` until it takes the lock.

Recommended probe configuration:

- Keep the default TCP startup probe. Do not use the gRPC health check as a startup probe: a new instance reports `NOT_SERVING` for as long as another instance holds the lock, so the startup probe can fail during a rollout.
- Use a gRPC liveness probe only when the service runs a single instance (`max-instances` 1). With more than one instance, standbys report `NOT_SERVING` and fail the liveness probe.

Example liveness probe for the container spec (assumes `max-instances` 1 and the default `GRPC_PORT` of `50051`):

```yaml
livenessProbe:
  grpc:
    port: 50051
  initialDelaySeconds: 60
  periodSeconds: 10
  failureThreshold: 9
```

With these values a running container tolerates 90 s of `NOT_SERVING` (9 failures 10 s apart), which covers the 30–60 s takeover delay when an instance waits for the lock. A new container also waits the 60 s initial delay before the first probe, so it tolerates about 150 s of `NOT_SERVING` after it starts. A database or proxy failure leads to `NOT_SERVING` within 35 s and a failed liveness probe about 90 s later, so Cloud Run replaces the container instance about 2 minutes after the failure. While the database stays unreachable, each replacement container reports `NOT_SERVING` and is replaced in turn until the database returns.

### Hub Configuration for gRPC Mode

In the hub's `settings.yaml`, configure the Discord integration with `mode: grpc`:

```yaml
server:
  message_broker:
    enabled: true
    types:
      - discord

  plugins:
    broker:
      discord:
        mode: grpc
        address: "discord-bot:50051"  # hostname:port of the standalone service
```

Without `mode: grpc`, the hub launches Discord as a go-plugin subprocess (plugin mode).

### Broker Auth Credentials

The `/scion register` command makes direct HTTP calls to the hub API, authenticated via HMAC-SHA256. The standalone bot needs `DISCORD_HUB_URL`, `DISCORD_BROKER_ID`, and `DISCORD_HMAC_KEY` to authenticate.

To register a broker:
```bash
# Register via hub API
curl -X POST https://your-hub/api/v1/brokers -d '{"name":"plugin-discord"}'

# Complete join to get HMAC secret
curl -X POST https://your-hub/api/v1/brokers/join -d '{"broker_id":"<id-from-step-1>"}'
```

### Privileged Gateway Intents

The bot requires privileged Gateway intents enabled in the [Discord Developer Portal](https://discord.com/developers/applications) → Bot → Privileged Gateway Intents:

- **MESSAGE CONTENT INTENT** — required for reading message text
- **SERVER MEMBERS INTENT** — required for resolving user info
- **PRESENCE INTENT** — required by the bot's intent flags

Without Message Content Intent, the bot connects but messages arrive with empty content. Without any required intent, the Gateway rejects the connection entirely (error 4014).

### Bot Invite Permissions

Minimum required permissions (integer: 84992): Send Messages, Read Message History, View Channels, Embed Links.

For per-agent webhook identity, add **Manage Webhooks** permission. Without it, all messages appear as the bot user instead of distinct per-agent personas.

### One Bot Token = One Hub

Discord enforces exactly ONE Gateway WebSocket session per bot token. If the same token is used by two independent deployments, they fight over the session (opcode 9 INVALID SESSION reconnect storm).

Within a single deployment, the advisory lock handles this — only one replica connects at a time. Across different hub deployments, use different bot tokens (create separate Discord Applications).

### message_broker.types Requirement

The hub's outbound message dispatch only routes to integrations listed in `message_broker.types`. Loading the Discord plugin is not enough — `discord` must also appear in this list:

```yaml
message_broker:
  types: [discord]
```

### HA Failover Behavior

1. Instance A acquires the advisory lock on a dedicated DB connection → opens the Discord Gateway
2. Instance B fails to acquire → enters standby, retries every 30s
3. Instance A crashes → Postgres releases the session-level lock when it ends the session of the dedicated connection (at once when the connection closes; if the connection drops without closing, only once Postgres detects the dead session)
4. Instance B observes the lock acquirable on two consecutive ticks (takeover delay) → opens Gateway ~30–60s after the lock is released
5. Messages queued during the gap are delivered on reconnect (deferred message reconciliation)
6. If Instance A's lock connection dies without a crash, Instance A detects it on the next verify tick, closes the Gateway, and re-enters standby

### Config Layering

In standalone mode, configuration is resolved with the following priority (highest wins):

1. **DB config** (`integration_configs` table) — managed by admin UI
2. **Environment variables** (`DISCORD_*` prefix)
3. **Local YAML file** (`CONFIG_FILE` env var)

Config changes made via the admin UI are delivered to the running service via Postgres LISTEN/NOTIFY without restart.

### SQLite to Postgres Migration

When moving a Hub from SQLite to Postgres (or moving the Discord plugin from plugin mode with SQLite to Postgres / standalone mode), migrate the plugin's SQLite database before starting the Hub against Postgres:

```bash
./scion-plugin-discord migrate \
  --from /var/lib/scion/discord.db \
  --to "postgres://user:pass@localhost:5432/scion?sslmode=require"
```

- **Read-only source:** The SQLite file is opened with `mode=ro` and `PRAGMA query_only = ON` and is never modified.
- **Copied tables:** `channel_links` (`discord_channel_links`), `user_mappings` (`discord_user_mappings`), `thread_defaults` (`discord_thread_defaults`), `notification_prefs` (`discord_notification_prefs`), and `conversation_context` (`discord_conversation_context`).
- **Skipped ephemeral tables:** `user_project_agents` (1h agent-list cache, repopulated from the hub), `pending_ask_users` (TTL-expiring ask-user state), and `callback_lookups` (TTL-expiring button callback state).
- **Idempotent & verified:** Writes use `ON CONFLICT DO UPDATE` upserts, and after copying the command checks `COUNT(*)` on source and target for every copied table and fails on any mismatch. The Postgres DSN is redacted in log output.

## Troubleshooting

### Disallowed Gateway Intents (Error 4014)

If the hub logs contain an error similar to:
```text
websocket: close 4014: Disallowed intent(s).
```
This means the bot has not been granted the required privileged intents in the Discord Developer Portal.

**Solution:**
1. Navigate to [discord.com/developers/applications](https://discord.com/developers/applications) and select your application.
2. Go to the **Bot** tab on the left-side menu.
3. Scroll down to the **Privileged Gateway Intents** section.
4. Enable both **Server Members Intent** and **Message Content Intent**.
5. Click **Save Changes** and restart your Scion hub server (`sudo systemctl restart scion-hub`).

