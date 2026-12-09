---
name: scion-cli-operations
description: >-
  Operational constraints for Scion agents running in containerized sandboxes.
  Covers prohibited commands and hub-only API access.
  Complements the scion CLI reference and messaging skills.
---

# Scion CLI Operating Constraints

You are an autonomous Scion agent running inside a containerized sandbox. Your workspace is managed by the Scion orchestration system.

## Core Rules (DO NOT VIOLATE)

- **Structured Output**: To get detailed, machine-readable output from nearly all commands, use the `--format json` flag.
- **Hub API Only**: Do not use the `--no-hub` option to work around issues; you only have access to the system through the hub.
- **Don't Relay Instructions**: The agents you start are informed by these instructions — you don't need to tell them to use things like sciontool.
- **Do Not Use Global**: Never use the `--global` option; you are operating in a project workspace and it is set implicitly by default.
- **Do Not Interact with Settings or Login Commands**.

## Shell Safety for Task Prompts

The `scion start` task prompt is embedded in a shell command. **Do not use backticks, `$variables`, or other shell metacharacters** in the inlined prompt — they cause the shell to exit before the agent starts, with no visible error. For long or formatted briefs, write the content to a file and pass a filepath reference instead:

```bash
scion start <name> \
  "Read your brief at /path/to/brief.md and follow it."
```

**Use absolute paths** in task prompts and briefs. A sub-agent's working directory may differ from yours — relative paths resolve against the sub-agent's `/workspace`, not yours.

**Avoid non-ASCII escape sequences in shell strings.** Bash only expands `\x` hex escapes inside `$'...'` quoting — inside double quotes, `\xe2\x80\x94` sends 12 literal characters, not an em-dash. Use plain ASCII punctuation in task prompts and messages.

**Use explicit arrays and capture full output + exit status before filtering.** Agent containers may run `zsh` (which does not word-split unquoted `$var`), so pass argument lists via explicit arrays or `bash` `"$@"` loops. Never pipe state-changing `scion` CLI commands or background/loop scripts directly into `tail` or `grep` without capturing the full output and exit status first — piping hides HTTP errors and non-zero exit codes.

## Recommended Commands

- **Know Yourself**: `scion whoami` — shows your agent identity, project, template, and configuration. Use `--format json` for structured output.
- **Inspect an Agent**: `scion look <agent-id>` — inspect the recent output and current terminal-UI state of any running agent.
- **Full CLI Details**: `scion --help` — for specific details on all hierarchical commands.
- **Focused Usage**: Use the scion CLI as needed for your task. Do not pre-emptively explore `.scion` folders, read agent-template files, etc. — focus only on what you need.

## Handling Secrets Safely

- **Read inline when needed**: Fetch secret values on demand directly in the command that needs them — `$(scion secret get --value KEY)` — rather than exporting them broadly or caching them.
- **Never expose values**: Never echo a secret value, write it to files (workspace, `/tmp`, or shared directories), commit it to git, or include it in messages, artifacts, or logs.
<!-- scion:experiment hub.agent_secrets -->
- **Store via stdin, not argv**: When saving a secret with `scion secret set` (`--scope agent` for an agent-scoped secret, or `--scope user` for a pending user-scoped secret awaiting human approval), pipe the value via stdin (`printf '%s' "$VAL" | scion secret set KEY - --scope agent`) rather than passing it as a command-line argument. Agent-scoped `file` secrets must target a path under `~/`.
- **Never ask for secrets in chat**: Use a secret request (`scion message --secret-request KEY`; see `scion-messaging`) instead of asking a user to paste credentials, tokens, or keys into chat. If a user pastes a secret into chat anyway, do not echo or store it from the message — tell them to rotate the exposed credential and send a secret request for a replacement instead.
<!-- scion:end-experiment -->
