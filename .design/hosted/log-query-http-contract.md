# Log query HTTP contract

Status: proposed, version 1 (GoogleCloudPlatform/scion#7833). Behind the
`hub.log_query_http` experiment.

The hub reads logs for the web UI from Cloud Logging, or over this contract
from an *adapter*: an HTTP service outside the hub that queries one log
backend. The hub's client is `pkg/hub/logqueryhttp`; its Go types are the
reference for the JSON.

An adapter can be written in any language. `pkg/hub/logqueryhttp/conformance/v1`
holds the JSON Schema of the bodies and examples to check an adapter against:
entries, requests, and what each request must return. The hub's tests run on
the same files.

All three endpoints below are required: the viewers show both history and new
entries.

## Configuration

| Variable | Meaning |
|---|---|
| `SCION_LOG_QUERY_URL` | The adapter's base URL. The paths below are appended. |
| `SCION_LOG_QUERY_TOKEN` | Bearer token the hub sends. Required. Use `https` unless the network between hub and adapter is trusted. |

Both are read at startup. While the experiment is off, the hub reads from
Cloud Logging as if no adapter were configured. Backend credentials belong to
the adapter; the hub never sees them.

## Requests

Every request carries `Authorization: Bearer <token>`. Success is status 200.
The hub does not follow redirects. Any other status carries
`{"error": {"code": "...", "message": "..."}}`; the hub logs it and does not
show it to the user, and cuts a long one. The hub waits up to 10 seconds for a
query. For a tail it waits as long for the response headers, or for a complete
error response.

### `GET /v1/capabilities`

```json
{"version": 1, "filters": ["log", "agentId", "participantId"]}
```

`filters` lists the supported filters by field name, `since` and `until`
included. The hub refuses another version, and refuses a request that needs a
filter not listed. It reuses the response for up to five minutes,
or 10 seconds for a request the response does not cover.

### `POST /v1/query`

The body is a filter plus `since` (inclusive), `until` (exclusive), both
RFC 3339, and `limit` (always sent, 1 to 1000). Without `since`, the adapter
looks back at least 24 hours. The response is `{"entries": [...]}`, newest
first. The hub does not send a range in which `since` is not before `until`.

There is no paging in version 1: the viewers show recent history, not a
complete one. A client can read further back with `until`, but it is exclusive,
so when more entries than `limit` share a timestamp, the rest cannot be
reached.

### `POST /v1/tail`

The body is a filter. The adapter sends the response headers at once, then
one JSON object per line: `{"entry": {...}}` for each new entry, or
`{"error": {...}}`, which ends the stream. Blank lines are keepalives. The
hub closes the connection when the viewer leaves. Whether the adapter polls
its backend or streams from it is its own choice.

## Filter

Clauses are combined with AND. An empty or absent field is no clause.

| Field | Matches |
|---|---|
| `log` | One of `scion-server`, `scion-agents`, `scion-messages`, `scion-artifacts`. Absent: any of the four, and nothing else the backend holds. |
| `agentId` | With `log: scion-messages`, the sender or the recipient (`sender_id`, `recipient_id`). Otherwise the `agent_id` label, and never an entry of the message log. |
| `projectId`, `brokerId`, `hub` | The `project_id`, `broker_id`, `hub` label. |
| `participantId` | The sender or the recipient, whatever the log. |
| `sources` | Any of: `hub` and `broker` (server log, `subsystem` starting with `hub.` or `broker.`), `agent`, `messages`, `artifacts` (that log). |
| `minSeverity` | That severity or above: `DEFAULT`, `DEBUG`, `INFO`, `NOTICE`, `WARNING`, `ERROR`, `CRITICAL`, `ALERT`, `EMERGENCY`. |
| `search` | A case-insensitive substring of the message. |

With `log: scion-messages`, only message records match: entries with a
`sender` or `recipient` label and without `log_kind=event`.

An adapter refuses a filter field or value it does not support, or does not
know, with status 400. It never ignores one.

## Entry

The JSON shape of `CloudLogEntry` (`pkg/hub/logquery.go`). `timestamp`,
`severity`, `message`, `insertId` and `logName` are required.

- `insertId` is required, unique, and the same each time the entry is read:
  viewers drop duplicates by it.
- `labels` carries identities as `agent_id`, `project_id`, `broker_id`,
  `sender`, `sender_id`, `recipient`, `recipient_id`, the message log's
  `log_kind`, and the hub's name as `hub`, whatever the
  backend calls them. On the agent
  log they come from the identity the telemetry pipeline stamps
  (`scion.agent.id` and the like), never from an attribute the harness set.
- `logName` is exactly one of the four names in the `log` row above, not a
  path or another name the backend uses for it. `jsonPayload.subsystem` is the
  subsystem. The hub derives the source shown in Admin Diagnostics from them.

## Authorization

The hub decides who may read what and expresses it as filters. `log`,
`agentId`, `projectId` and `participantId` are therefore access constraints,
and `hub` keeps hubs that share a backend apart. The hub checks every entry of
a query or a tail against these five, and drops an entry that does not match or
lacks the label. It also drops:

- an entry whose `logName` is missing or not one of the four names;
- with `log: scion-messages`, an entry that is not a message record, as defined
  under Filter.

Reading an agent's logs does not include reading its messages. With `agentId`
and without `log: scion-messages`, the hub also drops the entries of
`scion-messages`: delivery events there can carry both an `agent_id`
label and the message text.

### Who can write identity labels

The hub drops an entry with the wrong label. It cannot tell a forged label from
a real one, so an adapter is only as trustworthy as write access to its
backend. When deploying one:

- Give write access only to the hub, the brokers and the agents' telemetry
  pipeline, or a collector in front of the backend.
- The hub and the brokers write the server, message and artifact logs, with
  their labels. The pipeline (`sciontool`) writes the agent log: it stamps the
  agent's identity, the hub and the log name, and drops attributes a harness
  sends under those names.
- An agent's container holds the headers of its log destination
  (`telemetry.cloud.logs`), so a process there can bypass the pipeline and
  write any record. Where agents are not trusted, keep the backend's
  credentials out of the container: point agents at a collector that sets the
  log name and the hub itself. For the collector to vouch for the agent's
  identity too, each agent needs its own credential there.
- An adapter reads identities only from the attributes Scion stamps, never from
  the text of an entry.

## Where adapters live

Adapters live outside this repository, the Loki adapter included. The contract,
its schema and the conformance files stay here.
