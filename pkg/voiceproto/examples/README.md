# Voice Mode Protocol v1 · Frozen Event Examples

These JSON files are the frozen v1 control-plane wire examples shared by Web, CLI, Hub, and provider adapters (`ptone/scion#12180`).

All examples are validated on every `go test ./pkg/voiceproto/...` run via `examples_test.go`, which decodes each file with `DisallowUnknownFields`, validates all v1 invariants, re-marshals, and asserts structural equivalence.

## Key Invariants Reflected in These Examples
- Every envelope carries `"v": 1` and `"type"`.
- Server-issued session/ownership `epoch` is distinct from playback `generation`.
- `tool.result` omits provider-internal tool call IDs, requires `message_id` on `accepted`, and forbids `message_id` on `ambiguous`, `denied`, and `unknown`.
- `playback.end(reason="generated")` does not mark a reply completed; only a current-epoch, current-generation `playback.ack(status="completed")` does.
- `card.action(action="displayed")` is independent of `playback.ack(status="completed")`.
- `caption.update` never carries a dispatch receipt and never proves message delivery.
- `draft.update` and `draft.action` are emitted/accepted only when the independent `draft` capability is negotiated via `session.hello`/`session.ready`; `draft.update` with `state="composer"` is strictly content-free (empty `recipient_label`, `project_label`, `body`).
- Binary audio frames use the 36-byte big-endian header defined in `pkg/voiceproto/frame.go` binding `stream_id`, `epoch`, `sequence`, and (for playback frames) `generation`.
- `answer.source` (server to client, negotiated by subprotocol `scion.voice.v1.recall`) attributes a direct answer to verified Hub records. It is never a send receipt: `tool.result` stays send-only and a direct answer produces no Sent or Accepted card. Only `verified` and `unverified_fallback` may list sources; `unavailable`, `access_changed` and `lookup_timeout` carry none. `checking` is the only non-terminal state and a terminal state is idempotent per `utterance_id`. Examples 23-26 cover verified, checking, access_changed and unverified_fallback.
- `card.action(action="ask_update")` carries only `action_id` (no `message_id`, no destination); the Hub resolves the destination from its own `AnswerRecord` and routes the send through `Session.guardedSend`. The resulting `tool.result` echoes both `request_id` and `action_id` so concurrent actions settle strictly on their own IDs even when receipts arrive out of order. Examples 27-28 cover `card.action(ask_update)` and `tool.result` with `action_id` echo.
