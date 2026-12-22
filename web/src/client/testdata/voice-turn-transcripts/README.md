# Voice turn transcripts

Deterministic recordings of the control traffic a browser produces for the
hands-free scenarios in `voice-controller-auto-turns.test.ts`. They are
committed so a Go test can replay the same control sequence against the real
voice handler (frames are synthesized by count), and so a drift on either side
fails a test.

Each file is one JSON object:

```json
{
  "scenario": "two-consecutive-turns",
  "description": "human readable summary",
  "events": [
    { "type": "input.start", "utterance": "u1", "trigger": "toggle" },
    { "type": "frames", "count": 145 },
    { "type": "input.end", "utterance": "u1", "disposition": "commit", "reason": "eof" }
  ]
}
```

- `events` is the ordered list of what was written to the socket. Only
  `input.start`, `input.end` and binary input frames are recorded;
  `activity.update` heartbeats and other control messages are omitted.
- `frames.count` is the number of consecutive binary PCM16 input frames (20 ms,
  480 samples at 24 kHz) between two control messages. Frame sequence numbers
  restart at 0 for each utterance and are contiguous.
- `utterance` is a stable alias (`u1`, `u2`, ...) assigned in order of first
  appearance. A replayer should map each alias to a fresh utterance id and a
  fresh stream id (stream ids are positive and increase per utterance).
- `trigger` is the wire trigger of `input.start`; `disposition` is `commit` or
  `discard`; `reason` is one of the existing input end reasons (`eof` for an
  automatic endpoint, `stop` for an explicit finish, `cancel` for a discard).

Regenerate after an intentional behaviour change with
`UPDATE_VOICE_TRANSCRIPTS=1 npx vitest run src/client/voice-controller-auto-turns.test.ts`
and review the diff.
