# `pkg/pricing` — Immutable Dated Pricing Snapshots & Cost Oracle

`pkg/pricing` provides Scion's checked-in, LiteLLM-derived immutable pricing snapshots (`snapshots/<YYYY-MM-DD>.json`), a deterministic standalone snapshot generator, derived effective-dated lookup, and an exact-decimal Go cost oracle designed for downstream BigQuery SQL views (`usage_priced`) and future Hub/CLI cost estimation.

## Provenance & Attribution

Each snapshot in `snapshots/<YYYY-MM-DD>.json` is derived from [BerriAI/litellm](https://github.com/BerriAI/litellm)'s `model_prices_and_context_window.json` (MIT License; see [`NOTICE`](./NOTICE)). Every snapshot records its own upstream `commit_sha`, `retrieved_at` UTC date, `effective_date` (matching its filename), and verbatim MIT attribution (`Copyright (c) 2023 Berri AI`).

## Snapshot Schema (`snapshots/<YYYY-MM-DD>.json`)

Snapshots are **immutable** and standalone — a refresh adds a new `<YYYY-MM-DD>.json` file and never mutates prior snapshots. Rows inside a snapshot carry no `effective_from` or `effective_to` fields; effective-dated history is derived across the ordered snapshot sequence.

Top-level fields:

- `schema_version`: integer (`1`).
- `effective_date`: `YYYY-MM-DD` UTC date; MUST equal the filename `<YYYY-MM-DD>.json`.
- `source`: provenance object (`name`, `repository`, `file`, `commit_sha`, `retrieved_at`, `license`, `attribution`).
- `normalization`: data-driven normalization rules consumed directly by the Go `Resolver` and required to be applied identically by the downstream BigQuery `usage_priced` SQL view:
  - `strip_provider_prefixes`: first-party provider prefixes stripped during fallback resolution (`anthropic/`, `gemini/`, `google-vertex/`, `google/`, `meta/`, `openai/`, `vertex_ai/`, `xai/`). Reseller prefixes (`bedrock/`, `azure/`, etc.) are never listed here.
  - `strip_suffixes`: model suffixes stripped during fallback resolution (`@default`, `[1m]`).
  - `service_tier_synonyms`: raw `service_tier` values mapped to canonical tiers (`"" -> "default"`, `"standard" -> "default"`).
- `prices`: sorted array of `PriceRow` objects:
  - `model_key`: canonical lowercase model identifier (e.g. `claude-sonnet-4-6`, `gpt-5.4`, `gemini-2.5-pro`).
  - `provider`: first-party provider (`anthropic`, `openai`, `gemini`, `vertex_ai`, `xai`, `meta`).
  - `service_tier`: `"default"`, `"priority"`, or `"flex"`.
  - `context_tier_threshold_tokens`: `0` for the base tier, or `N * 1000` for context-tiered rates (e.g. `100000`, `128000`, `200000`, `272000`, matched when `context_input_total > threshold`).
  - `input`, `output`: exact decimal strings in USD per 1,000,000 tokens.
  - `cache_read`, `cache_write_5m`, `cache_write_1h`: nullable exact decimal strings in USD per 1,000,000 tokens.
  - `speed_multiplier` *(optional)*: positive decimal multiplier for speed-tier overrides.
  - `pricing_source`: `"litellm"` for snapshot rows; `"operator_override"` for overrides.
  - `priority`: integer precedence (`10` for snapshot rows, `100` for operator overrides).
  - *(Operator overrides passed via `WithOverrides` additionally carry their own explicit RFC3339 `effective_from` and optional exclusive `effective_to`.)*
- `model_aliases`: sorted map of `alias -> canonical model_key`. Every alias resolves to a `model_key` in `prices` and is forbidden from shadowing any `model_key` in `prices` or `unpriceable_models`.
- `unpriceable_models`: sorted list of bare family names and size aliases (`opus`, `sonnet`, `haiku`, `claude-sonnet`, `small`, `medium`, `large`, `auto`, etc.) that cannot be honestly priced.

## Derived Effective-Dated History & BigQuery P8.3b Contract

Both `pkg/pricing.Resolver` and the downstream BigQuery `usage_priced` view (P8.3b) derive effective-dated history from the ordered snapshot files (`DefaultSnapshotEntries()`):

1. **Snapshot validity windows (`LEAD()`):** Given ordered snapshots with dates $D_0 < D_1 < \dots < D_n$ (midnight UTC), snapshot $k$ is active on $[D_k, D_{k+1})$ where $D_{n+1} = \text{NULL}$ (open-ended), derivable in BigQuery SQL via `LEAD(effective_date) OVER (ORDER BY effective_date)`. Events with `event_ts < D_0` (prior to the first checked-in snapshot) use snapshot $0$ ($D_0$).
2. **Whole-model-absent fallback:** For an event at time $t$ with active snapshot $k$:
   - If the resolved model is present in snapshot $k$ (in its `prices`, `model_aliases`, or `unpriceable_models`), it is resolved and priced **only** from snapshot $k$. Dropped service tiers are unpriced; a dropped context threshold within a tier means the snapshot no longer defines that long-context premium, so long-context calls match that tier's highest remaining threshold `< context` in the active snapshot (or the base `threshold = 0` row). New tiers start at $D_k$ by construction, and aliases/`unpriceable_models` are effective-dated by construction.
   - If the resolved model is absent entirely from snapshot $k$, lookup falls back to the most recent earlier snapshot $j < k$ containing it.
3. **Data-driven normalization:** `Resolver` reads `strip_provider_prefixes`, `strip_suffixes`, and `service_tier_synonyms` directly from the snapshot's `normalization` block. The BigQuery `usage_priced` view MUST apply the same `normalization` data from each snapshot so SQL and Go results match identically.
4. **Operator overrides & aliases:** Operator override rows must have `priority >= 100` (`PriorityOverride`), a canonical lowercase `service_tier` (e.g. `"default"`, `"priority"`, `"flex"`, not `"standard"`), and explicit RFC3339 `[effective_from, effective_to)` intervals evaluated independently of snapshot windows. Operator aliases passed via `WithAliases` must be lowercase and trimmed, target a known `model_key` (from snapshots or overrides), must not form chains, and must not shadow a real `model_key`, an `unpriceable_models` entry, or an existing snapshot alias with a different target (remap real models via overrides, not aliases). `ValidateConfig` runs the full `NewResolver` validation over a candidate override and alias set against the embedded snapshots.
5. **Integer money conversion:** `RatToNanos(*big.Rat) (int64, bool)` converts exact USD rationals into integer nano-USD (`1e-9` USD) using round-half-up (returning `ok=false` on nil, negative, or `int64` overflow). `NanosToMicros(int64) int64` converts summed nano-USD into integer micro-USD (`1e-6` USD) using round-half-up (sum-then-convert; never re-round intermediate sums).

## Scoping & Transformation Rules

Rather than ingesting all 7,000+ entries in LiteLLM, the generator applies an explicit, ordered first-party include list (`DefaultProviderRules` in `internal/gen/gen.go`) scoped to models Scion harnesses use:

1. **First-party provider precedence (earlier wins on canonical `model_key` collision):**
   - `anthropic`: `claude-*` (strips `anthropic/`)
   - `openai`: `gpt-*`, `o1*`, `o3*`, `o4*`, `codex*` (strips `openai/`, excludes `ft:*`)
   - `gemini`: `gemini-*` (strips `gemini/`)
   - `vertex_ai`: `litellm_provider == "vertex_ai"` and `gemini-*` only (strips `vertex_ai/`; lower precedence than `gemini`)
   - `vertex_ai-language-models`: `litellm_provider == "vertex_ai-language-models"` and `gemini-*` only (recorded with canonical provider `vertex_ai`, strips `vertex_ai/`; lower precedence than `gemini` and `vertex_ai`, covering Vertex-only first-party Gemini models). Third-party resold models under Vertex AI (`vertex_ai-anthropic_models`, etc.) remain excluded.
   - `xai`: `grok-*` (strips `xai/`)
   - `meta`: `muse-*` (strips `meta/`, used by `harnesses/muse-code`)
2. **Excluded providers & modalities:**
   - All Bedrock (`bedrock`, `bedrock_converse`, `bedrock_mantle`), Azure (`azure`, `azure_ai`), Vertex AI third-party reseller models (`vertex_ai-anthropic_models`, etc.), and aggregator/gateway providers (`openrouter`, `github_copilot`, `fireworks_ai`, `together_ai`, etc.) are excluded.
   - Only `mode` in `{"chat", "responses", ""}` with both `input_cost_per_token` and `output_cost_per_token` are included; non-text-coding modalities (`audio`, `realtime`, `tts`, `transcribe`, `image`, `live`, `whisper`, `search-api`) are excluded.
   - Any `(service_tier, context_tier_threshold_tokens)` combination with only one of `input` or `output` fails generation explicitly rather than being silently dropped.
3. **Exact decimal conversion:**
   - LiteLLM JSON is decoded with `json.Decoder.UseNumber()`, validated by a strict base-10 decimal regex, and scaled by `1,000,000` using exact `math/big.Rat` arithmetic — no `float64` rounding artefacts.
4. **Context tiers & cache writes:**
   - `*_above_<N>k_tokens` fields become additional rows with `context_tier_threshold_tokens = N * 1000`.
   - 5-minute (`cache_creation_input_token_cost`) and 1-hour (`cache_creation_input_token_cost_above_1hr`) cache writes are stored separately (`cache_write_5m`, `cache_write_1h`). 12-hour cache write keys are ignored.
   - **No derived cache prices:** when LiteLLM omits a cache rate, the snapshot stores `null` — never a synthetic multiplier.
5. **Service tiers:**
   - Base (`"default"`), `_priority` (`"priority"`), and `_flex` (`"flex"`) are emitted as separate `service_tier` rows.
   - Non-interactive/specialized suffixes (`_batches`, `_decisions`, `_ultrafast`, `_balanced`) are explicitly dropped.
6. **Suffixes & aliases:**
   - Any LiteLLM key carrying a `[1m]` suffix is stripped to its canonical `model_key` and recorded in `model_aliases`; runtime `[1m]` suffix stripping is driven by `normalization.strip_suffixes`.
   - Dot-versioned Claude aliases (`claude-haiku-4.5 -> claude-haiku-4-5`, 1–2 digit minor versions only, used by Copilot CLI), Vertex AI `@YYYYMMDD` aliases for dated Claude models (`claude-haiku-4-5@20251001 -> claude-haiku-4-5-20251001`, used by OpenCode 2.x), and Antigravity effort-suffixed aliases (`gemini-4-neon-medium -> gemini-4-neon`) are emitted only when the target `model_key` exists and the alias does not collide with a real `model_key` in the snapshot.

## Cost Precedence, Lookup Semantics & Group Honesty

`Resolver.Lookup` and `Resolver.Price` implement the reference oracle for downstream SQL (`usage_priced`):

1. **4-tier precedence:** **Operator Override (`priority >= 100`)** > **Provider-Reported USD Cost** (`reported_cost_micros / 1e6`, proportionally scaling category costs when a catalog breakdown exists) > **Catalog Snapshot Price** > **Unpriced (`NULL`)**. If an operator override matches but cannot price the row (e.g. `missing_*_rate`), pricing falls through to Provider-Reported USD when available.
2. **Override priority beats catalog context tiers:** Priority is evaluated before context-tier threshold, so an operator override at `context_tier_threshold_tokens = 0` (`priority = 100`) takes precedence over a catalog long-context row (`priority = 10`) even for long-context requests.
3. **No silent service-tier × context-tier fallback:** Within a model, snapshot, and winning priority, if *any* service tier defines a context threshold `T > 0` triggered by `context_input_total > T`, and the requested service tier has no row with `threshold >= T`, lookup returns `not_found` (`unpriced` / `no_matching_tier`) rather than silently falling back to a lower-threshold row. *(Note: this rule assumes service tiers of a model share the same threshold ladder; if one tier ever introduced a strictly lower threshold that another tier legitimately omits, this rule would treat the gap conservatively as unpriced.)*
4. **Per-call precondition (`Calls`):** Context-tier thresholds are defined per LLM API call. When `UsageInput.Calls > 1` (an aggregated multi-call record) and `ContextInputTotal` is `nil`, summed tokens cannot determine per-call context size, so pricing a context-tiered model returns `unpriced` (`aggregated_calls_on_tiered_model`) and reported-cost category scaling is omitted while keeping the reported total. Untiered models and records with an explicit per-call `ContextInputTotal` still price normally.
5. **Zero silent cache fallback & malformed inputs:** If a row has non-zero `cache_read`, `cache_write_5m`, or `cache_write_1h` tokens and the matched price row has `null` for that rate, pricing refuses to guess and returns `CostSourceUnpriced`. Inconsistent `cache_write_1h > cache_write`, negative calls/tokens, and `int64` token-sum overflow return `CostSourceUnpriced` with `Malformed = true`.
6. **All-or-nothing group cost honesty (`AggregateGroup`):** `TotalCostUSD` is `nil` whenever any token-bearing (`SummableTokens > 0`) or malformed row in the group is unpriced, while always returning `PricedSubtotalUSD`, `UnpricedTokens`, and `CacheSavingsUSD`. Valid zero-token unpriced rows do not poison `TotalCostUSD`.

## Adding a New Snapshot

Network access is used only at generation time, never in tests. `pricinggen` writes a new immutable `pkg/pricing/snapshots/<YYYY-MM-DD>.json` file, refusing to overwrite an existing file or write a date `<=` the latest existing snapshot:

```bash
LIT_SHA=$(git ls-remote https://github.com/BerriAI/litellm.git refs/heads/main | awk '{print $1}')
go run -buildvcs=false ./pkg/pricing/internal/gen/cmd/pricinggen \
  -input "https://raw.githubusercontent.com/BerriAI/litellm/${LIT_SHA}/model_prices_and_context_window.json" \
  -snapshots-dir pkg/pricing/snapshots \
  -commit "${LIT_SHA}" \
  -retrieved-at "$(date -u +%Y-%m-%d)"
```

You can also pass a local file path to `-input` with an explicit `-commit` SHA, and optionally `-date YYYY-MM-DD` (defaults to `-retrieved-at`). If `-input` is a pinned `raw.githubusercontent.com` URL and `-commit` is also passed with a different SHA, `pricinggen` exits with an error.

## Portable Pricing Configuration Format (v1)

Operators and external tools can author, export, and import Hub pricing overrides and aliases using the portable `scion.pricing-config` v1 JSON format (`ConfigDocument`, `ParseConfigDocument`, `ValidateConfigDocument` in `config_doc.go`):

- **Reference documentation:** [`docs-site/src/content/docs/reference/pricing-config.md`](../../docs-site/src/content/docs/reference/pricing-config.md)
- **JSON Schema (v1):** [`schemas/pricing-config-v1.schema.json`](./schemas/pricing-config-v1.schema.json)
- **Drift guard:** `TestConfigDocument_DocsExampleAndSchemaStayInSync` (`config_doc_schema_test.go`) validates the documentation's complete example and invalid fixtures against both the JSON Schema and the Go parser.
