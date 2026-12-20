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
- Binary audio frames use the 36-byte big-endian header defined in `pkg/voiceproto/frame.go` binding `stream_id`, `epoch`, `sequence`, and (for playback frames) `generation`.
