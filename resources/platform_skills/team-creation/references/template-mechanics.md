# Scion Template Mechanics Reference

Shared single-agent template reference for both standalone templates (used by the **agent-designer** template's `agent-design` skill) and multi-agent role templates (used by the **team-creation** platform skill).

## Template Directory Structure

Each template lives in `.scion/templates/<template-name>/` (or a user-specified directory) and contains:

```text
.scion/templates/<template-name>/
├── scion-agent.yaml       # REQUIRED: template metadata and config
├── agents.md              # REQUIRED: agent behavioral instructions
├── system-prompt.md       # OPTIONAL: replaces the harness's default system prompt (usually omit)
└── skills/                # OPTIONAL: harness skills (agentskills.io standard)
    └── <skill-name>/
        └── SKILL.md
```

Custom templates automatically **inherit** from the built-in `default` template, which provides shell configs, git setup, and base Scion infrastructure. Do **not** create a `home/` directory or duplicate infrastructure files.

### Template Naming

- Directory names use **kebab-case**: `pr-scout`, `panel-judge`, `code-reviewer`, `team-lead`.
- The directory name is the `--type <name>` value passed to `scion start`; `description` in `scion-agent.yaml` is cosmetic.
- Name templates after the job or role, not the project.

## Required File Formats

### `scion-agent.yaml`

Every template MUST have this file. Minimal valid config:

```yaml
schema_version: "1"
description: "Short description of this agent role"
agent_instructions: agents.md
```

Optional fields you may include when the role requires them:

```yaml
model: extra-large         # Default model: alias (auto|small|medium|large|extra-large) or explicit ID.
                           # Lowest priority; `scion start --model` overrides it.
default_harness_config: claude   # A preference only; `scion start --harness-config` overrides it.
max_turns: 50              # Maximum conversation turns
max_duration: "30m"        # Maximum wall-clock time (e.g. "1h", "30m")

env:
  ROLE: "reviewer"

services:
  - name: chromium
    command: ["chromium", "--headless", "--no-sandbox", "--remote-debugging-port=9222"]
    restart: always
    ready_check:
      type: tcp
      target: "localhost:9222"
      timeout: "10s"

mcp_servers:
  github:
    transport: stdio
    command: github-mcp-server
    args: ["stdio"]

skills:
  - uri: "skill://scion/global/idea-refine@latest"
  - uri: "skill://scion/global/code-review-and-quality@^1.0"
    optional: true
```

An agent only has the MCP servers its template declares. Unlike an in-process subagent, it does not inherit its parent's servers.

### Fields to Never Use

These fields are deprecated or cause broken agent startup — never include them in generated `scion-agent.yaml` files:

| Field | Reason |
|---|---|
| `harness` | Deprecated — causes runtime error |
| `harness_config` | Unnecessary; project defaults apply automatically |
| `explicit_workspace` | Causes interactive theme prompt instead of running |
| `config_dir` | Breaks harness startup |

A minimal valid `scion-agent.yaml` needs only `schema_version`, `description`, and `agent_instructions`. Add only the fields listed under optional fields above.

### `agents.md` (Agent Instructions)

Contains the behavioral instructions injected into the agent's context.

- Focus on what the agent owns, what it must not do, its voice/output contract, and how it wakes and handles idle/empty runs.
- Do **not** include instructions on how to use the Scion CLI (starting agents, messaging, `sciontool status`, etc.) — every agent automatically receives base CLI operating instructions from the platform.

### `system-prompt.md` (Optional; usually omit)

**Warning:** on harnesses whose `system_prompt_mode` is `native` (Claude Code among them), this file is passed as `--system-prompt` and **replaces the harness's entire default system prompt**, including its built-in tool-use guidance. Prefer putting the persona at the top of `agents.md`. Use `system-prompt.md` only when you deliberately want to replace the harness prompt.

Frames the agent's persona, expertise, and perspective — *who* the agent is, while `agents.md` shapes *what* it does. If the role does not need to replace the harness's native prompt, omit this file and omit `system_prompt:` from `scion-agent.yaml`.

## Harness Skills

Templates can include a `skills/` directory containing reusable skill definitions that follow the [agentskills.io](https://agentskills.io/) standard. Each skill is a subdirectory with a `SKILL.md` file:

```text
skills/
└── my-skill/
    └── SKILL.md
```

A `SKILL.md` file has YAML frontmatter with `name` (strictly matching the directory name) and `description`, followed by markdown content:

```markdown
---
name: my-skill
description: >-
  Short description of what this skill does and when the agent should use it.
---

Skill instructions and reference material here.
```

- **Script execution:** Template-local skills and GitHub URI skills keep executable bits, whereas embedded platform skills and older Scion hubs do not. Always invoke scripts via an interpreter (`bash x.sh`, `bun x.ts`, `python3 x.py`) rather than `./x`.
- **Three skill sources only:** Scion loads skills only from template `skills/`, platform skills, and URI references. It never loads skills from the agent's repo checkout.
- **Harness-portable:** During agent provisioning, Scion automatically mounts skills into the harness-specific location (for example `.claude/skills/` for Claude, `.gemini/skills/` for Gemini). Write `SKILL.md` without assuming one harness.

Use skills to package domain knowledge, tool-usage patterns, or specialized workflows that an agent needs. Point to skills by name from `agents.md` rather than pasting long playbooks inline.

## Registry Skills (URI References)

In addition to local `skills/` directories, templates can declare skill dependencies via URI references in `scion-agent.yaml`. These skills are downloaded and installed at provision time.

### URI Formats

```text
skill://<registry>/<scope>/<name>@<version>                          # skill bank (Hub registry)
gh://<owner>/<repo>/<name>[@<ref>]                                    # GitHub, <repo>/skills/<name>
gh://<owner>/<repo>/<path>/<name>[@<ref>]                             # GitHub, explicit path (e.g. .claude/skills/<name>)
https://github.com/<owner>/<repo>/tree/<ref>/<path>                   # GitHub, any path (monorepos, plugins)
```

Pin GitHub refs to a full 40-character commit SHA for skills you did not write. For scopes, version constraints, private-repo tokens, and resolution behavior, read `references/skill-uris.md`.

### Declaring Skills in `scion-agent.yaml`

```yaml
skills:
  - uri: "skill://scion/global/idea-refine@latest"
  - uri: "skill://scion/global/code-review-and-quality@^1.0"
    optional: true        # provisioning succeeds even if this can't be resolved
  - uri: "skill://scion/global/code-reviewer@latest"
    as: "review"          # install under a different directory name
```

Each entry supports:
- **`uri`** (required): The skill URI.
- **`optional`** (default `false`): When `true`, provisioning continues even if the skill cannot be resolved. When `false`, unresolvable skills fail provisioning.
- **`as`** (optional): Install the skill under a different directory name than its registry name.

### URI References vs. Local Skills

- **URI references:** Use for published, shared skills from the skill bank or a public repo that exist independently of this template.
- **Local `skills/` directory:** Use for skills specific to this template's workflow or customized forks of upstream skills.

**Never declare the same skill name both locally and by URI.** URI skills are installed after template-local ones and overwrite them. To customize an upstream skill, fork it into `skills/` under the same name and drop the URI entry.

## Single-Template Validation Checklist

Run this before syncing or starting an agent from any new or edited template:

- [ ] `scion-agent.yaml` exists and sets `schema_version: "1"`, `description`, and `agent_instructions: agents.md`
- [ ] None of the forbidden fields (`harness`, `harness_config`, `explicit_workspace`, `config_dir`) appear in `scion-agent.yaml`
- [ ] Template directory name is kebab-case; no `home/` directory was created
- [ ] No `system-prompt.md` unless replacing the harness's native prompt is deliberate
- [ ] No platform CLI usage instructions are duplicated in `agents.md`
- [ ] Every local `skills/<dir>/SKILL.md` has valid YAML frontmatter with `name` matching `<dir>`
- [ ] Skill scripts are invoked through an interpreter (`bash`, `bun`, `python3`), not `./script`
- [ ] Every URI skill uses a valid format (`references/skill-uris.md`), pins third-party GitHub refs to a commit SHA, and marks non-essential skills `optional: true`
- [ ] No skill name is declared both locally and by URI

## Provision Smoke & Harness Preflight

The validation checklist catches format errors. Only a running agent proves provisioning works.

1. **Provision smoke (required when URI skills or custom scripts are attached):** Start one cheap agent on a small model with a task like: *"List your harness's skills directory (for example `$HOME/.claude/skills/*/` or `$HOME/.gemini/skills/*/`), print the first 3 lines of `<expected SKILL.md files>`, message the output to `@<you>`, then signal completion."* The expected count is local skills + URI skills + platform skills. A missing directory means a URI did not resolve. Delete the smoke agent afterwards, and repeat whenever the URI set changes.
2. **Harness preflight (when a workflow depends on specific vendors):** Start one trivial agent on each `harness-config` the workflow names. `scion harness-config list` shows configs that exist, not ones that start — expired tokens, missing auth, missing images, and boot crashes are common. Record the runnable set and define fallback behavior when a vendor is unavailable.
3. **Syncing scope warning:** Syncing a template (`scion templates sync <name>`, or `scion start --upload-template`) publishes it at **project scope** for every project member. Tell the user before the first sync, and read back the resolved template (`scion templates show <name>` or `scion templates list`) afterwards rather than trusting only the write acknowledgement.
