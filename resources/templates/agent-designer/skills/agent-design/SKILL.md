---
name: agent-design
description: >-
  Interactive workflow for designing, authoring, and verifying single-purpose
  Scion agent templates and bundled skills in .scion/templates/<name>/ (or a
  user-specified path). Covers sibling inspection, minimal preference intake,
  the 4-field behavioral rubric, coding vs. non-coding tracks, schedule/trigger
  hygiene, and post-create verification.
---

# Single-Agent Template Design

Use this skill to design, write, and verify a focused, single-purpose Scion agent template. When a request genuinely requires multiple coordinated roles, cross-vendor review panels, or separated write boundaries, escalate to the `team-creation` platform skill instead of shoehorning a team into one template.

For full Scion template schemas, optional `scion-agent.yaml` fields, URI grammar, and foreign-pack porting, read the `team-creation` platform skill's `references/template-mechanics.md`, `references/skill-uris.md`, and `references/porting.md`.

## 1. Pre-Flight Inspection (Before Asking Anything)

Inspect the project before asking the user questions:

1. Scan `.scion/templates/` (and run `scion templates list` when connected to a Hub) to learn existing kebab-case naming, `default_harness_config` preferences, commonly referenced skill URIs, MCP server declarations, and shared-directory conventions.
2. Check whether a template for the same or overlapping job already exists; offer to refine it rather than creating a duplicate.
3. Inherit working sibling defaults silently and state what you inherited when presenting the draft.

## 2. Minimal-Friction Preference Intake

Ask at most **3–4 questions** covering only what inspection could not settle:

1. **The one job:** What single responsibility does this agent own? (Skip if already clear from the opening message.)
2. **Track & concrete tools:** Is this a **coding** agent (repo, commits, PRs, tests) or a **non-coding** agent (research, triage, monitoring, ops)? Which exact MCP servers, CLIs, APIs, or conversations does it touch?
3. **Wake posture:** On-demand interactive, recurring schedule (`scion schedule`), or event-driven (`scion trigger`)?
4. **Name & voice (optional):** Propose a sensible kebab-case directory name and concise default voice; do not stall waiting on cosmetic preferences.

Use `scion message --decisions-file` whenever options are concrete (for example, choosing a track, wake posture, or approval gate). Keep open-ended job descriptions in normal Markdown prose. Pick sensible defaults for reversible details, announce them, and move straight to drafting once the job is clear.

## 3. The 4-Field Behavioral Rubric (`agents.md`)

Structure every generated `agents.md` around four crisp sections:

1. **One job:** A single sentence stating what the agent owns. If the request combines two distinct verbs with different risk profiles (for example, *scout incoming mentions* and *post public replies*), recommend splitting into two single-purpose templates or gating the higher-risk verb behind explicit human approval.
2. **Explicit anti-jobs:** Concrete negative boundaries, especially forbidding the **adjacent verb** (for example: a PR triage scout does not merge or post external comments; a drafter does not send; a reviewer does not commit fixes).
3. **Voice & output contract:** Specify the exact deliverable shape (Markdown table, structured brief, artifact path, or status summary). Omit generic filler such as *"be helpful, accurate, and clear."*
4. **Wake & quiet-when-nothing:** State how the agent wakes (interactive, scheduled, or triggered). For recurring or event-driven agents, require a silent exit with no `"(no changes)"` or `"nothing to report"` chatter when a wake finds nothing actionable.

## 4. Coding vs. Non-Coding Tracks

- **Coding agents:** Keep `agents.md` short and focused on ownership and boundaries. Package multi-step workflow, review, or verification playbooks as discrete `skills/<name>/SKILL.md` directories or SHA-pinned `skills:` URIs in `scion-agent.yaml`, and **point to them by name** from `agents.md` — never paste long playbooks inline.
- **Non-coding agents:** Omit repository, git, and test boilerplate. Name the exact concrete "how" the agent needs: exact CLI commands, MCP server names declared in `scion-agent.yaml` (agents do not inherit a parent's MCP servers), target conversations or trigger event types, and explicit human approval gates (`scion message --decisions-file` or `--command-request`) before any external side effect.

## 5. Prose, Evidence & Schema Guardrails

- **Evidence bar for preferences:** Require **2+ recurring observations** from real runs before codifying a personal preference or workaround into a template or skill.
- **No platform duplication:** Do not restate base Scion CLI usage or `sciontool status` mechanics in `agents.md` — platform boilerplate and platform skills already supply them.
- **Skill hygiene:** Every local `skills/<dir>/SKILL.md` must have YAML frontmatter whose `name:` matches `<dir>` exactly and a concise `description:`. Always invoke skill scripts through an interpreter (`bash`, `python3`, `bun`), never `./script`. Never declare the same skill name both locally in `skills/` and as a `skills:` URI (URI skills overwrite local ones).
- **No `home/` or unintended `system-prompt.md`:** Custom templates inherit shell/git defaults from `default`. Omit `system-prompt.md` unless replacing a native-mode harness's entire built-in system prompt is intentional.

### Minimal `scion-agent.yaml` Guardrail

```yaml
schema_version: "1"
description: "Short description of this agent's single job"
agent_instructions: agents.md
```

**Never include these four forbidden fields** (deprecated or break startup):
- `harness`
- `harness_config`
- `explicit_workspace`
- `config_dir`

For optional fields (`model`, `default_harness_config`, `max_turns`, `max_duration`, `env`, `services`, `mcp_servers`, `skills`), read `team-creation`'s `references/template-mechanics.md` and `references/skill-uris.md`.

## 6. Creation-Time Schedule & Trigger Hygiene

When the new agent runs on a schedule or responds to events, apply these guardrails before emitting commands:

- **Prefer events over dense polling:** Use `scion trigger` for GitHub, webhook, or chat events instead of high-frequency (`< 1h`) crons.
- **Isolate recurring sweeps:** Run periodic checks on a dedicated agent rather than attaching a recurring schedule to a long interactive conversation whose context grows every wake.
- **Quiet when nothing:** Include an explicit silent-exit rule in `agents.md` so empty sweeps do not spam users or conversations.
- **Avoid duplicates:** Check existing schedules/triggers for overlapping jobs before creating new ones.

## 7. Post-Create Verification & Operational Handoff

Do not hand off a template on file-write alone:

1. **Validate the template:** Run the single-template validation checklist in `team-creation`'s `references/template-mechanics.md` (`schema_version: "1"`, kebab-case directory name, no forbidden fields, `SKILL.md` frontmatter `name == dir`, no local+URI collision, no unintended `system-prompt.md`).
2. **Provision smoke (when URI skills or custom scripts are attached):** Start one cheap agent on a small model, have it list its harness skills directory and read the first 3 lines of expected `SKILL.md` files to confirm local + URI + platform skills resolved, then delete the smoke agent.
3. **Sync with consent & live readback:** Tell the user before running `scion templates sync <name>` (syncing publishes at **project scope**). After syncing, verify the resolved template with `scion templates show <name>` or `scion templates list` rather than trusting only the write acknowledgement.
4. **Operational wiring:** If the agent needs a schedule or trigger, emit exact, copyable `scion schedule create` / `scion schedule create-recurring` or `scion trigger create` commands — or wire them directly only after explicit user confirmation — instead of leaving `TODO` placeholders.
5. **Stay available:** Summarize what was created, list any defaults inherited or assumed, and signal `sciontool status idle` so the user can iterate on the template.
