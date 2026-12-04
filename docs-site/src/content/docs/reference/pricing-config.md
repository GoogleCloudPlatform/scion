---
title: Pricing Configuration Format (v1)
description: Portable JSON v1 schema, validation rules, limits, and CLI/API workflow for exporting and importing Scion Hub pricing overrides and model aliases.
---

Scion Hub administrators can export and import operator pricing overrides and model aliases as a single portable JSON document (`scion.pricing-config`, version `1`). External tools and agents can author this file from this specification and hand it to an administrator to validate and import into the Hub.

The machine-readable JSON Schema is checked in at [`pkg/pricing/schemas/pricing-config-v1.schema.json`](https://github.com/GoogleCloudPlatform/scion/blob/main/pkg/pricing/schemas/pricing-config-v1.schema.json).

:::note
Pricing configuration changes apply **prospectively** to usage recorded after the import. Previously ingested usage events keep the estimated cost resolved at ingest time.
:::

## Top-Level Envelope

| Field | Type | Required | Description |
| :--- | :--- | :--- | :--- |
| `format` | string | Yes | Must be `"scion.pricing-config"`. |
| `version` | integer | Yes | Must be `1`. |
| `source` | object or `null` | No | Read-only provenance added by export (`hub_revision`, `exported_at`, `config_valid`, `config_error`). Ignored on import. |
| `overrides` | array | No (default `[]`) | Full set of operator pricing override entries. Replaces all stored overrides on import. |
| `aliases` | array | No (default `[]`) | Full set of operator model alias entries. Replaces all stored aliases on import. |

Unknown fields at the top level, inside any override entry, or inside any alias entry are rejected with their RFC 6901 JSON Pointer location. Duplicate JSON object keys at any level (including inside `source`), UTF-8 byte order marks (BOM), invalid UTF-8 byte sequences, control characters (`Cc`, including ESC, NUL, CR, LF) and Unicode format characters (`Cf`, including bidi overrides and zero-width characters) in identifiers/providers (and in `notes` except `\n` and `\t`), and trailing tokens after the root JSON object are rejected. Field length limits are measured in UTF-8 bytes, lowercase checks are Unicode-aware, and `notes` are trimmed before length checks. Entries carry no database IDs, timestamps (`created_at`/`updated_at`), or `created_by` metadata — on import, unchanged rows preserve their existing `created_by` and `created_at`, while added or modified rows record the importing Hub administrator and import timestamp.

## Override Entries (`overrides[]`)

| Field | Type | Required | Default | Rules |
| :--- | :--- | :--- | :--- | :--- |
| `model_key` | string | Yes | — | Lowercase, trimmed, 1–256 bytes. Must not match any `unpriceable_models` entry in embedded snapshots (e.g. `sonnet`, `opus`, `auto`). |
| `provider` | string | Yes | — | Non-empty string, 1–128 bytes (e.g. `anthropic`, `openai`, `gemini`, `vertex_ai`, `xai`, `meta`, or a custom provider). |
| `service_tier` | string | No | `"default"` | Canonical lowercase string (`"default"`, `"priority"`, `"flex"`), ≤ 128 bytes. `"standard"` is rejected (use `"default"`). |
| `context_tier_threshold_tokens` | integer | No | `0` | Non-negative integer (`>= 0`). `0` is the base tier; positive values (e.g. `200000`) apply when per-call `context_input_total > threshold`. |
| `effective_from` | string | Yes | — | Inclusive start timestamp in whole-second RFC3339 format without fractional seconds (e.g. `2026-12-01T00:00:00Z`). |
| `effective_to` | string or `null` | No | `null` | Optional exclusive end timestamp in whole-second RFC3339 format. When present, must be strictly after `effective_from`. `null` means open-ended. |
| `input_per_1m` | string | Yes | — | Exact decimal string in **USD per 1,000,000 tokens**, `>= 0`. |
| `output_per_1m` | string | Yes | — | Exact decimal string in **USD per 1,000,000 tokens**, `>= 0`. |
| `cache_read_per_1m` | string or `null` | No | `null` | Optional exact decimal string in **USD per 1,000,000 tokens**, `>= 0`. |
| `cache_write_5m_per_1m` | string or `null` | No | `null` | Optional 5-minute cache write rate in **USD per 1,000,000 tokens**, `>= 0`. |
| `cache_write_1h_per_1m` | string or `null` | No | `null` | Optional 1-hour cache write rate in **USD per 1,000,000 tokens**, `>= 0`. |
| `speed_multiplier` | string or `null` | No | `null` | Optional strictly positive (`> 0`) exact decimal multiplier. |
| `priority` | integer or `null` | No | `100` | Integer `>= 100`. Higher priority wins over lower priority and over embedded catalog rows (priority `10`). |
| `pricing_source` | string | No | `"operator_override"` | When present and non-empty, must be `"operator_override"`. |
| `notes` | string | No | `""` | Optional operator notes, ≤ 2,000 bytes after trimming whitespace. |

### Units and Decimal Rules

- All token rates (`*_per_1m`) are expressed in **USD per 1,000,000 tokens** as JSON strings (never JSON numbers, to avoid floating-point rounding drift).
- Decimal strings must be base-10 digits with an optional fractional part (e.g. `"2.5"`, `"0.25"`, `"0"`), at most 64 bytes, with no scientific notation, currency symbols, or thousands separators.
- On import, rates are canonicalized to their shortest exact decimal representation (e.g. `"02.500"` becomes `"2.5"`).
- When a cache rate is `null` or omitted and a usage event reports non-zero tokens in that cache bucket, the **entire usage event** resolves as unpriced (`missing_cache_read_rate`, `missing_cache_write_5m_rate`, or `missing_cache_write_1h_rate`), or falls through to a provider-reported USD cost if one is present on the event. Set every cache rate that the model emits in usage telemetry.

### Effective-Window Overlap Rule

Within any `(model_key, service_tier, context_tier_threshold_tokens, priority)` tuple, the half-open intervals `[effective_from, effective_to)` of all overrides must not overlap. Adjacent windows where one row's `effective_to` equals the next row's `effective_from` are valid.

## Alias Entries (`aliases[]`)

| Field | Type | Required | Rules |
| :--- | :--- | :--- | :--- |
| `alias` | string | Yes | Lowercase, trimmed, 1–256 bytes. Must be unique within `aliases`. |
| `model_key` | string | Yes | Lowercase, trimmed, 1–256 bytes. |
| `notes` | string | No | Optional notes, ≤ 2,000 bytes after trimming whitespace. |

### Alias Validation Rules

1. **Target must exist:** `model_key` must match a real `model_key` defined in either an embedded catalog snapshot or an override in the same document.
2. **No self-aliases:** `alias` must not equal `model_key`.
3. **No shadowing:** `alias` must not match:
   - any real `model_key` in embedded snapshots or overrides (remap real models via overrides, not aliases);
   - any `unpriceable_models` entry in embedded snapshots;
   - any embedded snapshot alias that targets a different `model_key`;
   - any of the above **after** applying any snapshot's normalization rules (provider-prefix stripping such as `anthropic/` or suffix stripping such as `[1m]`).
4. **No alias chains:** `model_key` must not target a snapshot alias or another operator alias.

## Limits

| Limit | Value |
| :--- | :--- |
| Maximum document size | 2 MiB (`2,097,152` bytes) |
| Maximum JSON nesting depth | `16` (including inside `source`; v1 needs depth ≤ 4 outside `source`) |
| Maximum JSON tokens | `100,000` |
| Maximum JSON string / key length | `4,096` bytes |
| Maximum override entries | `2,000` |
| Maximum alias entries | `2,000` |
| Maximum reported validation problems | `100` (plus one truncation notice; locations capped at 256 bytes and messages at 512 bytes so error bodies stay well under 1 MiB) |
| Maximum `model_key` / `alias` length | `256` bytes |
| Maximum `provider` / `service_tier` length | `128` bytes |
| Maximum decimal string length | `64` bytes |
| Maximum `notes` length | `2,000` bytes |

## Import Semantics, Concurrency, and Error Reporting

- **Atomic full replace:** `POST /api/v1/admin/pricing/import` replaces the entire stored override and alias set inside one database transaction. All rows are re-created with new IDs and new row ETags; unchanged rows preserve their existing `created_by` and `created_at` metadata, while added or modified rows record the importing administrator and import timestamp. Any validation error or mid-write failure persists nothing.
- **Size cap (`413 Payload Too Large`):** Import requests larger than 2 MiB (`2,097,152` bytes) are rejected with `413 Payload Too Large` before parsing. Note that `GET /api/v1/admin/pricing/export` can exceed both the 2 MiB size limit and the 2,000-entry import count limits if many rows were created via row-level CRUD; the CLI supports reading larger exports so operators can inspect and trim them before re-importing.
- **Fail closed (no repair exemption):** Even if the Hub's currently stored configuration is invalid, an imported document must pass full validation. Importing a valid document is the supported recovery path for an invalid stored configuration.
- **Compare-and-swap (`If-Match`):** `GET /api/v1/admin/pricing/export` returns the current monotonic config revision as a strong `ETag` (for example `"rev-4"`). `POST /api/v1/admin/pricing/import` requires `If-Match` with that ETag (`428` if missing, `412` if stale). When importing a file with `scion admin pricing import`, if the file includes `source.hub_revision`, the CLI sends that revision as `If-Match` so concurrent edits made since export return `412` instead of being silently overwritten (pass `--use-current-revision` to overwrite the Hub's current revision). Externally authored files without `source` fetch the current Hub revision for `If-Match`.
- **Invalid stored config export:** `GET /api/v1/admin/pricing/export` still returns `200 OK` when the stored configuration is invalid so operators can inspect and fix it, setting `X-Scion-Pricing-Config-Valid: false` and `source.config_valid: false`.
- **Dry run:** Append `?dry_run=true` to validate and return the added/changed/removed diff summary without writing.
- **Structured errors:** Validation failures return `400 Bad Request` with `error.details.problems`, where each entry carries an RFC 6901 JSON Pointer `location` (for example `/overrides/0/input_per_1m` or `/aliases/1/model_key`) and a human-readable `message`.

## CLI Usage

Both commands require a Hub administrator identity and are available in human mode only (behind the `tokenomics.pricing` Hub experiment):

```bash
# Export current Hub pricing configuration to a file
scion admin pricing export -o pricing-config.json

# Preview changes without writing
scion admin pricing import pricing-config.json --dry-run

# Interactive import (prints diff and prompts before applying)
scion admin pricing import pricing-config.json

# Non-interactive import
scion admin pricing import pricing-config.json --yes

# Overwrite even if the Hub revision changed since the file was exported
scion admin pricing import pricing-config.json --use-current-revision
```

## Complete Example

```json
{
  "format": "scion.pricing-config",
  "version": 1,
  "overrides": [
    {
      "model_key": "claude-sonnet-4-6",
      "provider": "anthropic",
      "service_tier": "default",
      "context_tier_threshold_tokens": 0,
      "effective_from": "2026-12-01T00:00:00Z",
      "effective_to": "2027-06-01T00:00:00Z",
      "input_per_1m": "2.5",
      "output_per_1m": "12",
      "cache_read_per_1m": "0.25",
      "cache_write_5m_per_1m": "3.125",
      "cache_write_1h_per_1m": "5",
      "priority": 100,
      "pricing_source": "operator_override",
      "notes": "Enterprise negotiated base rate"
    },
    {
      "model_key": "acme-internal-coder-v1",
      "provider": "acme",
      "service_tier": "default",
      "context_tier_threshold_tokens": 0,
      "effective_from": "2026-12-01T00:00:00Z",
      "effective_to": null,
      "input_per_1m": "0.8",
      "output_per_1m": "2.4",
      "speed_multiplier": "1",
      "priority": 110,
      "pricing_source": "operator_override",
      "notes": "Internal hosted model"
    }
  ],
  "aliases": [
    {
      "alias": "corp-default-coder",
      "model_key": "acme-internal-coder-v1",
      "notes": "Alias pointing to custom override model"
    },
    {
      "alias": "corp-sonnet-primary",
      "model_key": "claude-sonnet-4-6"
    }
  ]
}
```
