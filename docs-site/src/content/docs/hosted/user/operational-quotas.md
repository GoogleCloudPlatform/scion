---
title: Operational Quotas & Budgets (Experimental)
description: Configure and monitor weighted weekly operational quotas (llm_units), raw-token budgets, estimated USD cost budgets, enforcement actions, overrides, and Web UI workflows.
---

Scion's Track 1 tokenomics stack lets users, project managers, and Hub administrators monitor LLM consumption and enforce operational pacing ceilings across personal, project, team/group, and per-agent scopes.

- **Raw-token budgets (`llm_tokens`, unit `tokens`)** cap total metered tokens over UTC day, week, or month windows.
- **Estimated USD cost budgets (`llm_cost`, unit `usd_micros`)** cap estimated spend using Hub pricing catalogs and operator overrides (requires `tokenomics.pricing`).
- **Weighted operational quotas (`llm_units`, unit `quota_millis`)** provide nonmonetary weekly, daily, and monthly pacing ceilings that weight input, output, cache read, and cache write tokens differently — completely independent of `tokenomics.pricing`.

:::note[Required experiments]
All quota and budget features are currently **alpha, off by default**, and enabled by Hub administrators in **Admin → Operations Settings → Experiments** (or via `scion hub experiments enable`):

- `tokenomics.usage_ledger` — required base ledger and metering pipeline.
- `tokenomics.token_budgets` — enables raw-token budgets, budget read/override routes, and admission enforcement.
- `tokenomics.operational_quotas` — enables weighted `llm_units` quotas, weekly pacing windows, inherited child billing identity, Hub weight schedules, and `stop_and_pause` running-agent interventions (requires both `tokenomics.usage_ledger` and `tokenomics.token_budgets`).
- `tokenomics.pricing` *(optional)* — enables estimated USD cost computation, `/api/v1/admin/pricing/*`, and `llm_cost` budgets.

See [Experiments](/scion/reference/experiments/#server-experiments-with-notes) for full experiment details and kill-switch semantics.
:::

## Weekly Pacing and Weighted Budgets (`llm_units`)

Weighted operational quotas measure consumption in **`llm_units`** (stored and exchanged on the wire in **`quota_millis`**, i.e. thousandths of a quota unit, so `1000` `quota_millis` = `1.000` quota unit).

When `tokenomics.operational_quotas` is enabled, the Hub seeds **15** `llm_units` limit definitions (all defaulting to cap `0`, meaning unlimited) covering every combination of scope and UTC window:

- **Scopes:** `agent`, `user`, `user_project`, `project`, `group`
- **Windows:**
  - `day` — UTC calendar day (`00:00 UTC` → next `00:00 UTC`)
  - `week` — UTC ISO-style week (**Monday `00:00 UTC` → next Monday `00:00 UTC`**)
  - `month` — UTC calendar month (`1st 00:00 UTC` → next month `1st 00:00 UTC`)
- **Seeded names:** `llm_units_per_{agent,user,user_project,project,group}_{day,week,month}`

Enabling `tokenomics.operational_quotas` also seeds **8** weekly raw-token and estimated-USD sibling definitions (`llm_tokens_per_{user,user_project,project,group}_week` and, when `tokenomics.pricing` is on, `llm_cost_usd_per_{user,user_project,project,group}_week`).

### Hub-Wide Starter Weights and Revisions

Each accepted usage event is weighted atomically at ingest using the Hub's active **Quota Weight Schedule**:

| Token Bucket | Starter Weight | Description |
| :--- | :--- | :--- |
| **Input** | `1.000` | Standard non-cached input tokens |
| **Output** | `5.000` | Model output tokens |
| **Cache read** | `0.050` | Prompt cache hit tokens |
| **Cache write** | `1.250` | Prompt cache creation tokens |

Administrators with `quota.update` can adjust weights in **Admin → Quotas → Hub Quota Weight Schedule** or via [`PUT /api/v1/admin/quota-weights`](/scion/reference/api/#hub-quota-weight-schedule-api-tokenomicsoperational_quotas). Every weight must be a positive decimal string in `[0.001, 1000.000]` with at most 3 fractional digits.

Weight changes are **versioned and prospective**: each save increments the schedule `revision` and applies only to usage ingested afterward. Earlier usage in the same window keeps the revision that was active when it was recorded. To inspect how each revision contributed to a window total, use `scion usage budgets --explain <limit-name>` or the **Explain** breakdown in the Web UI.

## Independent Overlapping Ceilings

Scion evaluates every applicable scope **independently** — there is no balance transfer, sub-allocation, or waterfall order between personal, project, team/group, and per-agent quotas. One agent run counts simultaneously toward:

1. **Per-agent quota (`agent`):** Defaults resolve `project` → `system` → limit definition, tracked separately per agent ID.
2. **Personal quota (`user`):** Counts all usage attributed to the billing user across every project on the Hub.
3. **Per-project personal quota (`user_project`):** Counts one billing user's usage within a specific project.
4. **Shared project pool (`project`):** Counts all metered agents in that project.
5. **Pooled team / group quotas (`group`):** Counts usage across all members of an explicit Hub user group (at system or project scope), resolving nested group membership once per distinct applicable team.

If **any** blocking ceiling that applies to a launch is exhausted, admission is refused with `429 budget_exhausted` — the **tightest blocking quota** governs whether work can start.

### Inherited Child Billing Identity

When an agent spawns a sub-agent (child agent) while `tokenomics.operational_quotas` is active, the Hub records an immutable `quota_agent_origins` row at child creation that pins the child to the spawning run's inherited billing user. Descendants retain that inherited billing identity across restarts and even if the parent agent is later deleted, ensuring personal and team ceilings cannot be bypassed by spawning sub-agents. Per-agent default quotas (`llm_units_per_agent_*`) remain tracked separately per agent ID.

### Forward-Only Collection (`Collecting usage`)

Weighted quota collection is strictly **forward-only**:

- Collection starts prospectively when `tokenomics.operational_quotas` is enabled (and for each pooled team binding when its first binding is created).
- **Missing earlier usage is never treated as a measured zero.**
- Until a full window boundary completes with continuous collection, newly configured pools report `collection_complete: false` and display a **Collecting usage** badge in the Web UI and CLI.
- Disabling and later re-enabling `tokenomics.operational_quotas` records a collection gap (`had_gap: true`) and starts a fresh observation window until the next full window boundary.
- **Collection status is strictly separate from enforcement:** `collection_complete` and `had_gap` never silently disable enforcement. A collecting pool with a blocking cap above `0` still reports `can_block: true` and enforces its cap. Follow the [staged rollout runbook](/scion/hosted/single-node/observability/#staged-rollout-runbook) to observe in `notify_only` mode through at least one complete window before enabling blocking actions.

## Enforcement Actions and Overrides

Each entitlement binding selects a `tokenAction`:

| Action | Admission (create / start / resume / restart / wake / reincarnate) | Running agents | In-memory state |
| :--- | :--- | :--- | :--- |
| `notify_only` | Allowed | Untouched; sends 50% / 80% / 100% threshold notices only | Preserved |
| `pause_new` *(default)* | Refused with `429 budget_exhausted` | Allowed to finish current run | Preserved |
| `suspend_and_pause` | Refused with `429 budget_exhausted` | Notice + **≥30s grace**, then resumable suspend (`suspendReason: "budget_exhausted"`) | Preserved (resumable on supported runtimes) |
| `stop_and_pause` | Refused with `429 budget_exhausted` | Notice + **≥30s grace**, then graceful run stop | **Lost** after grace (workspace files preserved; next resume starts a fresh session) |

Key enforcement rules:

- **Threshold notices:** Crossing **50%** or **80%** notifies the user (personal scopes), project owners and admins (project scope), or group owners and admins (group scope). Reaching **100%** marks the window `exhausted` and also notifies group members.
- **No suspend-to-stop escalation:** If `suspend_and_pause` skips an agent (for example, `suspendPolicy: "never"` or a non-resumable runtime) or fails, the Hub **never** escalates it to `stop_and_pause`. See [Quota Enforcement Actions and Running-Agent Interventions](/scion/local/agent-lifecycle/#quota-enforcement-actions-and-running-agent-interventions).
- **Manual controls stay unblocked:** `scion stop`, `scion suspend`, `scion delete`, and sending messages to already-running agents are never blocked by an exhausted budget. Execution containers (`shell` harness) are exempt from budget admission.
- **Unmeasured harnesses and unpriced cost usage:** Each project has an **Unmeasured Harness Policy** (`usageUnmeasuredPolicy`: `allow` by default, or `deny`). When set to `deny`, launches using an unmeasured / unknown / calls-only harness — or launches in scope of an active blocking USD cost budget whose current window contains unpriced metered events — are refused with `403 budget_unmeasured` while any blocking cap above `0` applies.

### Temporary Overrides

An authorized manager or admin can temporarily override an exhausted budget without raising its cap, returning its state to `ok` until `override_until` (which cannot exceed the end of the current window):

- **Project managers (`project.manage`):** Can override project and user-in-project budgets in their project via **Project Settings → Project Budgets** or `scion usage budgets override <budget-id> --until <duration> --project <project>`.
- **Hub administrators (`quota.update`):** Can also override personal user budgets via `scion usage budgets override <budget-id> --until <duration> --user <user-id>` or `POST /api/v1/users/{id}/usage/budgets/{budgetId}:override`.
- **Clearing an override:** Pass `--clear` in the CLI or send `"override_until": null` to the API.

## Web UI Workflows

### Profile → My Budgets (**My Quotas & Budgets**)

Navigate to **Profile → My Budgets** (`/profile/budgets`; titled **My Quotas & Budgets** when operational quotas or pricing is enabled):

1. Use the **Project context** selector to choose either **All projects (personal only)** or a specific project.
2. Review the top weekly pacing banner, which summarizes your personal weekly quota pacing alongside the **tightest blocking quota** for the selected project context.
3. Inspect each non-additive section independently:
   - **Personal Quotas & Budgets (All Projects)**
   - **Per-Project Personal Budgets**
   - **Shared Project Pool** (for the selected context project)
   - **Applicable Shared Team Pools** (deduplicated across nested groups)
4. Expand a weighted quota row to view its per-revision weighted contribution breakdown and check for any **Collecting usage** or coverage indicators.

### Project Settings

Open **Project Settings → Configuration → Limits** to manage project-level budget behavior:

- **Unmeasured Harness Policy:** Switch between **Allow (default)** and **Deny**.
- **Project Budgets:** View active project quotas and budgets, inspect weighted breakdowns, and apply or clear temporary overrides (requires `project.manage`).

### Admin → Groups

Open **Admin → Groups** and select a group to view its **Pooled Token Budgets** panel, showing pooled group-scoped quotas and budgets across the group's members.

### Agent Detail → Usage

On an agent's detail page, open the **Usage** tab to inspect the **Agent Quotas** panel (agent-level ceilings and active or recent running-agent interventions with their status and reason) alongside the agent's token and per-model usage breakdown.

### Admin → Quotas

Open **Admin → Quotas** to configure Hub-wide limits, entitlements, and weights:

- **Hub Quota Weight Schedule:** Edit the **Input**, **Output**, **Cache read**, and **Cache write** weights, preview their effect in the live worked example, and click **Save Weight Schedule**. Saves use strong `If-Match` revision concurrency control; if another admin saves concurrently (`412`), the UI reloads the latest revision automatically so you can review and retry.
- **Limit definitions & entitlement bindings:** Select any seeded `llm_units_*`, `llm_tokens_*`, or `llm_cost_usd_*` limit definition to bind a cap and `tokenAction` to a user, project, group, or system scope.
- **`stop_and_pause` warning:** Choosing **Stop running & pause new (loses in-memory state)** displays a danger warning confirming that running agents receive a stop notice and ~30-second grace period before graceful stop, preserving workspace files while losing in-memory harness state.

## CLI Quick Reference

```bash
# Personal summary in the context of a project (shows tightest blocking quota + team pools)
scion usage budgets --context-project my-proj

# Project, group, or single-agent quotas (agent view includes running-agent interventions)
scion usage budgets --project my-proj
scion usage budgets --group platform
scion usage budgets --agent my-agent

# Inspect per-revision weighted contribution breakdown for a visible quota
scion usage budgets --explain llm_units_per_user_week
scion usage budgets --explain llm_units_per_user_project_week --explain-project my-proj

# Temporarily override an exhausted project budget for 2 hours
scion usage budgets override <budget-id> --until 2h --reason "release crunch"
```

## Related Guides and References

- [CLI Reference: `scion usage budgets`](/scion/reference/cli/#scion-usage-budgets)
- [API Reference: Usage Budgets, Quota Weights, and Admin Pricing](/scion/reference/api/#usage-budgets--overrides-api-tokenomicstoken_budgets-tokenomicsoperational_quotas)
- [Agent Lifecycle: Quota Enforcement Actions and Running-Agent Interventions](/scion/local/agent-lifecycle/#quota-enforcement-actions-and-running-agent-interventions)
- [Observability: Operational Quotas Rollout and Observability](/scion/hosted/single-node/observability/#operational-quotas-rollout-and-observability-tokenomicsoperational_quotas)
- [Pricing Configuration Format (v1)](/scion/reference/pricing-config/)
- [Experiments Reference](/scion/reference/experiments/#server-experiments-with-notes)
