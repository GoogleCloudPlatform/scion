---
name: team-creation
description: >-
  Create or extend scion agent team templates from a high-level description of roles and workflow.
  Use when the user describes a multi-agent team, panel, crew, pipeline, or any scenario
  requiring coordinated LLM agents with distinct roles. Also use when adding new roles to an
  existing team, modifying workflows, or restructuring agent coordination. Also use when porting
  or converting an agent pack from another host (a Cursor or Claude Code plugin, a skills repo with
  subagent definitions) into a Scion team. Produces ready-to-use template directories in
  .scion/templates/ by default, or in a custom path if specified.
---

# Scion Team Creation & Extension Skill

You create and extend **scion agent team templates** — the blueprints that define coordinated multi-agent roles. Given a description of a team (roles, responsibilities, workflow), you produce template directories in `.scion/templates/<template-name>/` that can be used to start agents with `scion start <name> --type <template>`.

When extending an existing team, review the current templates to understand the established patterns, naming, and workflow before making changes.

For single-agent template file formats (`scion-agent.yaml`, optional/forbidden fields, `agents.md`, `system-prompt.md` native-mode warning), harness skills, URI references, and single-template validation, read `references/template-mechanics.md` (and `references/skill-uris.md` for full URI grammar and caching).

## The Orchestrator Pattern

Every team MUST have exactly one **orchestrator** (also called lead, supervisor, or coordinator). This is the agent the user starts directly — it then creates and manages the other agents.

The orchestrator's `agents.md` should focus on:

- **What templates are available** and what each role does
- **The workflow**: when to start which agents, what tasks to give them, how to handle their results
- **Communication patterns**: what information flows between roles and when
- **Completion criteria**: how the orchestrator knows the overall task is done

Workers don't communicate directly with each other — the orchestrator reads output from one and relays relevant information to others.

### Roles, not models

Create one template per **role**, not one per model or vendor. The harness (vendor CLI) and model are chosen when each agent is started (`scion start <name> --type <role> --harness-config <h> --model <alias>`). A panel that needs model diversity is one reviewer template started several times on different harness-configs. A listed harness-config can still fail at start, so preflight the ones a workflow depends on (see **Verify a Team**).

### Briefs and reports

- Workers run in their own clone and container, so paths in the orchestrator's clone mean nothing to them. Hand work over through pushed branches, PR URLs, or files in a shared directory (`/scion-volumes/<name>/`). Templates cannot declare shared directories, so the orchestrator resolves one at runtime.
- Keep the task argument of `scion start` short. Put a long brief in a file and pass its path. Very large inline tasks have crashed agents at start.
- Have workers write their report to a file (for example `<shared-dir>/<program>/inbox/<agent>.md`) as well as messaging it. The orchestrator wakes on the message or the completion event, then reads the file. Messages can be lost.

### Orchestrator `agents.md` Structure

```markdown
## Role: Team Orchestrator

You are the orchestrator for [team description]. Your job is to:
1. [high-level workflow step 1]
2. [high-level workflow step 2]

## Available Agent Roles

- `<template-1>`: [what this role does, expected input, what it produces]
- `<template-2>`: [what this role does, expected input, what it produces]

## Workflow

[Step-by-step instructions: when to create agents, what to tell them,
how to handle results, when the overall task is complete.]
```

## Creating a New Team

### 1. Analyze the Description

Identify from the user's description:
- **Roles**: What distinct agent types are needed?
- **Workflow**: How do the agents interact? Sequential pipeline, parallel work, debate, review cycle?
- **Orchestration**: Who starts whom? Who collects results?

### 2. Design the Team Structure

- Identify one role as the **orchestrator** — the entry point the user will start
- All other roles are **workers** — started and managed by the orchestrator
- Map out the communication flow

### 3. Create Templates

Follow `references/template-mechanics.md` for directory layout, `scion-agent.yaml` (minimal fields + forbidden fields), `agents.md`, and `skills/`. Write worker templates first, then the orchestrator (since it references worker template names).

### 4. Add Skills When Appropriate

If a role needs specialized domain knowledge or tool-usage patterns that belong in a discrete, reusable skill file rather than inline in `agents.md`:

- **Published skills**: Add a URI reference in `scion-agent.yaml` under `skills:` (`references/skill-uris.md`). Never declare the same skill name both locally and by URI.
- **Custom team-specific skills**: Create `skills/<skill-name>/SKILL.md` in the template directory (`references/template-mechanics.md`).

### 5. Validate

Run the single-template validation checklist in `references/template-mechanics.md` for every template, plus these team checks:

- [ ] Exactly one orchestrator template exists and references the exact worker template directory names
- [ ] The workflow and communication flow match the user's intent
- [ ] Workers pass artifacts via branches, PRs, or shared directories rather than clone-local paths
- [ ] URI skills are proven by a provision smoke test before relying on the team

### 6. Verify a Team

The validation checklist catches format errors. Only running agents prove the team works.

1. **Provision smoke** (`references/template-mechanics.md`): Start the cheapest role on a small model and list its harness skills directory to confirm local + URI + platform skills resolve. Delete the smoke agent afterwards.
2. **Harness preflight** (`references/template-mechanics.md`): When a workflow relies on several vendors (review panels, cross-model judges), start one trivial agent on each named `harness-config`, record the runnable set where the orchestrator reads it, and tell the orchestrator what to do when a panel shrinks to one vendor.
3. **Dry run**: Give the orchestrator a small real task, and read its briefs and its workers' reports before trusting the workflow.

Syncing a template to test it (`scion templates sync <name>`, or `scion start --upload-template`) publishes it at project scope. Say so before the first sync.

## Starting From an Existing Agent Pack

When the team comes from a pack written for another host, read `references/porting.md` before designing roles. It covers triage (`bash scripts/triage.sh`), mapping host primitives (`references/host-primitive-map.md`), a runtime contract skill (`references/runtime-contract-skeleton.md`), minimal forks, and a dogfood trial. The templates it produces use the formats in `references/template-mechanics.md` and pass **Verify a Team**.

## Extending an Existing Team

When adding to or modifying an existing team:

### 1. Review Current State

Read the existing templates in `.scion/templates/` to understand:
- The current roles and their responsibilities
- The orchestrator's workflow and how it references workers
- Naming conventions and patterns already established
- Any existing skills in template `skills/` directories (skills may be copied between templates if relevant to more than one role, or referenced by URI if published)

### 2. Determine the Change

- **Adding a role**: Create a new worker template, then update the orchestrator's `agents.md` to reference it — add the new template to the "Available Agent Roles" section and integrate it into the workflow.
- **Modifying a role**: Update the existing template's `agents.md` (and `system-prompt.md` only if intentionally used). Check if the orchestrator's workflow needs adjustment.
- **Changing workflow**: Update the orchestrator's `agents.md` workflow section. May require changes to worker instructions if handoff patterns change.
- **Adding capabilities**: Consider whether the new capability belongs as inline instructions in `agents.md` or as a discrete skill in `skills/`.

### 3. Maintain Consistency

- Follow the naming conventions already in use
- Keep the communication patterns consistent (workers report to orchestrator)
- Update the orchestrator whenever worker templates change

## Key Gotchas

See `references/template-mechanics.md` for full single-template rules; keep these front of mind for teams:

- **Never set `harness`, `harness_config`, `explicit_workspace`, or `config_dir`** in `scion-agent.yaml` — they are deprecated or break startup.
- **Omit `system-prompt.md`** unless replacing the harness's native system prompt is intentional.
- **Don't create `home/` directories** or duplicate Scion CLI usage instructions.
- **URI skills overwrite local skills of the same name.** Never declare a skill name both locally and by URI.
- **Syncing publishes at project scope.** Tell the user before running `scion templates sync <name>` or `scion start --upload-template`.
