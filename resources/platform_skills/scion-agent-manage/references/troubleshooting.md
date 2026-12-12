# Troubleshooting and Recovery

Most stuck agents are recoverable without recreation. Always start with `scion look <agent>` to inspect current state before acting.

## Triage Table

| Symptom | Cause | Recovery |
|---|---|---|
| Transient API error in log | LLM provider rate-limit or timeout | `scion message <agent> "continue"` — do NOT recreate |
| `STALLED` notice, or the screen shows the same thinking, loading or tool-call state with no new activity across two looks | Usually a slow or hung model call; this looks the same as a broker or network fault | If `scion look <agent>` shows output advancing (for example a long foreground build or test), wait rather than interrupting. Otherwise send `scion message <agent> "continue"`, and use `scion message <agent> --interrupt "continue"` only if that does not unstick the turn. Recreate only if nudges fail |
| `HARNESS_ERROR` notice | The harness is alive but a model or API call failed, or a turn ended without output | `scion look <agent>`, then `scion message <agent> "continue"` (a new message retries). Recreate only if nudges fail |
| `LIMITS_EXCEEDED` state | Context/rate limit hit | `scion message <agent> "continue"` |
| `QUOTA_EXHAUSTED` notice | Model or provider quota depleted | `scion look <agent>`, then wait for quota reset or replace/reincarnate with an alternate model or harness rather than looping `"continue"` nudges |
| `failed to verify token: error in cryptographic primitive` | Hub regenerated signing keys on restart, or multi-replica key mismatch | `scion message <agent> "continue"` — message delivery does not depend on the agent's own token. If looping between `login` and `session_expired`, escalate to an operator: the hub needs `SharedSigningSecret` (`SCION_SERVER_SESSION_SECRET`) pinned in deployment config so keys survive restarts |
| `Token refresh failed … 401` repeating every 30s | Token expired; refresh deadlocked | `scion message <agent> "continue"` — if no effect, recreate |
| Container exit 255 / status `Exited` | Container crash | Recreate the agent |
| Phase `created`, lastSeen zero, persists 5+ min | Agent creation timed out | Wait a few minutes; if stuck, delete and recreate. **If recurring:** system is under load — reduce concurrent agent count rather than retrying |
| `scion start` fails with 422 `no_runtime_broker` | Temporary connection issue after a system restart or reconnect | Wait 30–60s and retry. If persistent, escalate to an operator. Reduce concurrent starts if it recurs under load |
| Phase `starting` + activity `completed` | A duplicate sciontool process resets the agent's phase. Common trigger: `go test` (or any child process) inheriting hub env vars and spawning a second `sciontool init` | Kill duplicate process, recreate. **Diagnostic:** look for `sciontool init starting as PID <different-pid>` and `Failed to start telemetry: ... address already in use` in agent logs — the second PID and the port conflict confirm a duplicate |
| Context at 100% | Memory/context limit reached | Send the clear keystrokes (see below) |
| `gh` CLI returns 401 | Stale `GH_TOKEN` env var, not an agent state issue | Fall back to `curl` with known-good token |
| Rebase fails "unrelated histories" | Shallow clone hides common ancestor | `git fetch --unshallow` then retry `git rebase origin/main` — **not** force-push or branch recreation |
| Interactive prompt blocking agent | Harness waiting for user input | `scion keys <agent> "Enter"` or appropriate dismissal |

## Context Clear

When an agent's context approaches 100%, clear it manually with literal terminal input — one key per call, since `scion keys` has no sequence syntax:

```bash
scion keys <agent> "/"
scion keys <agent> "clear"
scion keys <agent> "Enter"
```

Always `scion look <agent>` first to verify screen state before sending keystrokes.

## Anti-Patterns

- **Recreating or replacing blind on first sign of trouble.** Most stuck states recover with `scion message <agent> "continue"`. Recreation destroys unpushed work and in-memory state. When nudges fail and you do replace or recreate an agent, verify first whether it already partially executed side effects (commits, PRs, messages, scratchpad outputs) so the replacement does not duplicate or clobber completed work; when relying on a time-boxed fallback, use a scheduled check (`scion-scheduler`) rather than polling.
- **Sending keystrokes blind.** Always `scion look` first — `scion keys` input goes to whatever is on screen.
- **Treating all 401s the same.** Hub token 401 (agent state) and GitHub token 401 (API auth) have different recovery paths.
- **Reporting a fix as live because it merged.** A merged fix affects agents only once the Hub and brokers run a build that contains it. Before telling someone a fix is in effect, read the Hub's `scionVersion` from its `/healthz` endpoint (no credential needed) and confirm the merge commit is an ancestor of that build, with enough history fetched (see `git-operations`).
