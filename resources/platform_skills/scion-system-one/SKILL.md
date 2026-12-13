---
name: scion-system-one
description: >-
  Run standalone System One semantic evaluations from the CLI
  (scion system-one evaluate and instances). Covers eligibility and project
  opt-in, instance discovery, minimal binary and choice rule specs, reading
  --json verdicts and confidence metrics (margin/p_top), size and rate limits,
  and refusal codes.
---

# Scion System One (Standalone Evaluation)

Use `scion system-one` to run on-demand semantic evaluations (yes/no or closed-set choice judgments) against Hub-managed System One provider instances approved for your project.

For full flag syntax: `scion system-one --help`, `scion system-one instances --help`, and `scion system-one evaluate --help`.

## 1. Eligibility and stop condition

Standalone evaluation is gated server-side:

- **Hub experiments:** requires both `hub.system_one` and `hub.system_one_evaluate` (`hub.system_one_evaluate` is server-layer only and does not appear in `scion whoami --full`).
- **Project opt-in:** project setting `systemOneEvaluation` must be `users` or `users_and_agents` (**agents require `users_and_agents`**), and `systemOneEvaluationInstances` must be non-empty.
- **Agent token scope:** requires `system_one:evaluate` (included in `baseline` and `full` agent roles; pre-upgrade agent tokens receive `403` until re-minted).

**Stop condition:** if `scion system-one evaluate` exits `5` with `403 evaluation_not_enabled`, **stop** — do not retry or probe further. Ask a project owner or admin to enable agent evaluation (managing `systemOneEvaluation*` requires a CLI build from `2026-12-01` or later):

```bash
scion project settings set systemOneEvaluation users_and_agents --project <project-id>
scion project settings set systemOneEvaluationInstances <instance> --project <project-id>
```

## 2. Discover instances first

List the instances enabled for standalone evaluation in your project before evaluating:

```bash
scion system-one instances --json
```

Look for `"is_default": true` to see which instance runs when you omit `--instance`.

Instance selection precedence:
1. `--instance <name>` on the command line
2. `spec.binding.instance` inside the rule spec
3. The project's evaluation default (`is_default: true`)

## 3. Smallest binary spec and one-liners

Pass either a **bare spec** (the CLI auto-wraps it in a `system_one` envelope with `inputs` derived from `--text` / `--input`) or a full **rule envelope** (`{"dialect":"system_one","inputs":["input.text"],"spec":{...}}`).

### Minimal bare binary spec (`spec.json`)

```json
{
  "version": 1,
  "questions": [
    {
      "id": "is_outage",
      "type": "binary",
      "instructions": "Is this text reporting a production service outage or critical incident?",
      "criteria": {
        "true": "The text explicitly reports that a production service is down, unreachable, or experiencing a critical outage.",
        "false": "The text is unrelated to an outage, such as routine status, feature discussion, or a social message."
      }
    }
  ],
  "output": {
    "question": "is_outage"
  }
}
```

`criteria.true` and `criteria.false` are optional for validation, but including them visibly sharpens the probability distribution. Write `criteria.true`/`criteria.false` so they partition the boundary cases you care about (e.g. degraded latency vs hard outage); the example spec returned `true` at margin `0.57` on a degraded-latency input.

### Equivalent rule envelope

```json
{
  "dialect": "system_one",
  "inputs": ["input.text"],
  "spec": {
    "version": 1,
    "questions": [
      {
        "id": "is_outage",
        "type": "binary",
        "instructions": "Is this text reporting a production service outage or critical incident?"
      }
    ],
    "output": {
      "question": "is_outage"
    }
  }
}
```

### One-liners

```bash
# File spec + inline text
scion system-one evaluate --spec spec.json --kind judgment_bool \
  --text "URGENT: Production API is returning 503 across all regions." --json

# Stdin spec + inline text (cannot read both --spec and input from '-')
cat spec.json | scion system-one evaluate --spec - --kind judgment_bool \
  --text "Hey team, want to grab lunch at noon?" --json

# File spec + JSON input file ({"text": "...", "json": {...}})
scion system-one evaluate --spec spec.json --input input.json --kind judgment_bool --json
```

`--spec` and `--input` accept JSON or YAML, and `--text -` reads text from stdin (you cannot read both `--spec` and input from `-`).

### Projection kinds (`--kind`)

`--kind` is optional — omit it to get the spec's native projection (`judgment_bool` for binary output, `judgment_choice` for choice output, `filter` for choice with `output.match`, or `judgments` when `output` is omitted):

- `judgment_bool` — binary verdict in `outcome.bool` (`true` or `false`).
- `judgment_choice` — closed-set choice ID in `outcome.string`.
- `filter` — boolean match predicate in `outcome.bool` (for choice specs, matches against `spec.output.match`).
- `route` — routing label in `outcome.string`.
- `judgments` — multi-question answers in `answers.<id>` (`outcome.kind` is still `"judgments"`, without a single projected `outcome.bool` or `outcome.string`).

**Validator tip:** `invalid_rule` responses report the exact failing path (for example `spec.version` or `spec.questions: questions count must be 1..8`). When in doubt, send `{}` to `--spec -` and follow the error path. Do not add an `uncertainty` field to the spec — unknown fields are rejected by strict JSON decoding.

## 4. Reading results

**Exit `0` means *evaluated* (`class: "success"`), not `true`.** Always read `outcome.bool` (or `answers.<id>.bool`) for the verdict.

| Exit code | Meaning |
| :--- | :--- |
| `0` | Evaluated (`class: "success"`). Read `outcome` / `answers`. |
| `2` | Uncertain (`class: "uncertain"`). No `outcome`; check `reason` and `answers.<id>`. |
| `3` | Failed (`class: "failed"`). Runtime or provider error (e.g. `timeout`). |
| `4` | Refused: validation error (HTTP 400). |
| `5` | Refused: not permitted or not enabled (HTTP 401/403/404). |
| `75` | Refused: rate limited (HTTP 429; `Retry-After` printed). |
| `1` | Client or transport error. |

Exit `1` with a 5xx/transport error is transient — retry once with a short backoff; `4xx` refusals other than `429` are not.

**Check `metrics.margin.value` and `metrics.p_top.value`, not just `class`.** Uncertainty thresholds and tie behavior are instance-dependent: on an ambiguous 50/50 prompt, one instance may return `class: "uncertain"` (`reason: "tie"`, exit `2`) while another returns `class: "success"` (exit `0`) with a near-zero margin (for example `margin.value: 0.05`). Treat low-margin `success` results as ambiguous in your own logic. `metrics.norm_entropy` complements `margin`/`p_top` (`1` = maximally uncertain). `notes` (e.g. `model_unreported`) is informational provider metadata, not a degraded result.

### Captured `--json` output shapes (trimmed to the fields agents read)

#### `true` verdict (exit `0`)

```json
{
  "class": "success",
  "outcome": {
    "kind": "judgment_bool",
    "bool": true
  },
  "answers": {
    "is_outage": {
      "bool": true,
      "distribution": {
        "false": 0.033071086124210836,
        "true": 0.9669289138757892
      },
      "metrics": {
        "margin": {"value": 0.9338578277515783, "unit": "probability", "min": 0, "max": 1, "source": "scion"},
        "p_top": {"value": 0.9669289138757892, "unit": "probability", "min": 0, "max": 1, "source": "scion"}
      }
    }
  }
}
```

#### `false` verdict (exit `0`)

```json
{
  "class": "success",
  "outcome": {
    "kind": "judgment_bool",
    "bool": false
  },
  "answers": {
    "is_outage": {
      "bool": false,
      "distribution": {
        "false": 0.99,
        "true": 0.01
      },
      "metrics": {
        "margin": {"value": 0.98, "unit": "probability", "min": 0, "max": 1, "source": "scion"},
        "p_top": {"value": 0.99, "unit": "probability", "min": 0, "max": 1, "source": "scion"}
      }
    }
  }
}
```

#### `uncertain` verdict (exit `2`)

```json
{
  "class": "uncertain",
  "reason": "tie",
  "answers": {
    "is_higher": {
      "distribution": {
        "false": 0.5,
        "true": 0.5
      },
      "metrics": {
        "margin": {"value": 0, "unit": "probability", "min": 0, "max": 1, "source": "scion"},
        "p_top": {"value": 0.5, "unit": "probability", "min": 0, "max": 1, "source": "scion"}
      },
      "tied": true
    }
  }
}
```

#### Refused call — instance not enabled (exit `4`)

```json
{
  "error": {
    "code": "instance_not_enabled_for_evaluation",
    "message": "System One instance \"nonexistent-instance\" is not enabled for standalone evaluation in this project"
  }
}
```

#### Refused call — project not opted in (exit `5`)

```json
{
  "error": {
    "code": "evaluation_not_enabled",
    "message": "standalone System One evaluation is not enabled for agent callers in this project (project setting systemOneEvaluation is off)"
  }
}
```

## 5. Choice questions (`type: "choice"`)

For closed-world selection, declare `type: "choice"` with 2–64 `options` (`{id, description, abstain?}`, at most one `abstain: true`, and no `criteria` field), and evaluate with `--kind judgment_choice`:

```json
{
  "version": 1,
  "questions": [
    {
      "id": "severity",
      "type": "choice",
      "instructions": "Classify the severity of this incident report.",
      "options": [
        {"id": "sev1", "description": "Production outage or data loss"},
        {"id": "sev2", "description": "Degraded service or partial impact"},
        {"id": "info", "description": "Routine update or non-incident"},
        {"id": "unknown", "description": "Not enough context", "abstain": true}
      ]
    }
  ],
  "output": {
    "question": "severity"
  }
}
```

```bash
scion system-one evaluate --spec choice.json --kind judgment_choice --text "..." --json
```

Read the selected option ID from `outcome.string` (or `answers.severity.choice`). For `filter` projection on a choice question, also set `output.match` to a non-empty list of matching option IDs. See the **System One elements** section of the hosted Triggers documentation (`hosted/user/triggers/#system-one-elements`) or the `scion-triggers` skill for the full choice schema.

## 6. Limits and rate

- **Rule size:** `16 KiB` max for the submitted rule JSON.
- **Input size:** `32 KiB` max for `input.text`, `32 KiB` max for `input.json`, `64 KiB` max combined (`128 KiB` max HTTP request body). Chunk larger inputs before evaluating.
- **Evaluation timeout:** `3 s` default (`--timeout` is clamped by the Hub's `max_eval_time`).
- **Rate and concurrency limits:** `30` evaluations/minute per caller, `60` evaluations/minute per project, and `1` concurrent standalone evaluation per project per Hub replica.
- **Do not loop on `uncertain`:** retrying the same ambiguous input wastes budget and triggers `429 rate_limited`. Tighten the instructions/criteria, supply clearer input, or escalate to a human instead.

## 7. Refusal codes

| HTTP | Exit | `error.code` | Fix |
| :--- | :--- | :--- | :--- |
| 400 | `4` | `invalid_rule` | Fix the spec or envelope at the reported `details.path` (also returned for `spec.version != 1`, rule JSON over `16 KiB`, pool bindings, or strict-JSON unknown/duplicate/non-canonical keys). |
| 400 | `4` | `input_too_large` | Trim or chunk input below `32 KiB` per field / `64 KiB` combined (`128 KiB` max HTTP request body). |
| 400 | `4` | `instance_required` | Run `scion system-one instances --json` and pass `--instance <name>` (no project default is set). |
| 400 | `4` | `instance_not_enabled_for_evaluation` | Pick an instance listed by `scion system-one instances --json`. |
| 400 | `4` | `unsupported_dialect` | Use `"dialect": "system_one"` (or pass a bare spec). |
| 400 | `4` | `unsupported_version` | Set HTTP API request envelope `v: 1` (set automatically by the CLI; `spec.version != 1` returns `invalid_rule`). |
| 400 | `4` | `validation_error` | Fix unsupported `--kind`, malformed request JSON, or (raw API) negative `timeout_ms` (CLI rejects `--timeout <= 0` locally with exit `1`). |
| 401 | `5` | `unauthorized` | Re-authenticate or check your agent Hub token. |
| 403 | `5` | `evaluation_not_enabled` | Stop; ask a project owner/admin to set `systemOneEvaluation=users_and_agents` and `systemOneEvaluationInstances`. |
| 403 | `5` | `forbidden` | Agent token lacks `system_one:evaluate` scope (needs `baseline`/`full` role, or re-mint a pre-upgrade token). |
| 404 | `5` | `not_found` | `"Endpoint not found"` means the Hub lacks `hub.system_one` or `hub.system_one_evaluate` — stop and ask a Hub admin. `"Project not found"` means `--project` did not match a visible project (verify against `scion whoami`; cross-project agent tokens also receive `404`). |
| 429 | `75` | `rate_limited` | Back off for the printed `Retry-After` interval and reduce call rate (`30/min` per caller, `60/min` per project, `1` concurrent standalone eval per project per Hub replica). |

Exit `1` with a 5xx/transport error is transient — retry once with a short backoff; `4xx` refusals other than `429` are not.

## 8. Standalone evaluation vs triggers

Use `scion system-one evaluate` (this skill) when **you** want to evaluate text or JSON on demand against `input.text` / `input.json`.

To attach a `system_one:` match rule to an event-driven project trigger (evaluating webhook, GitHub, or chat events against `event.payload` / `event.message.body`), use the **`scion-triggers`** skill instead.
