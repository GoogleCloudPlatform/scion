# `pkg/pricing` — Effective-Dated Model Pricing Catalog & Cost Oracle

`pkg/pricing` provides Scion's checked-in, LiteLLM-derived pricing catalog (`catalog.json`), a deterministic generator with effective-dated history preservation, effective-dated model/tier lookup, and an exact-decimal Go cost oracle designed for downstream BigQuery SQL views (`usage_priced`) and future Hub/CLI cost estimation.

## Provenance & Attribution

`catalog.json` is derived from [BerriAI/litellm](https://github.com/BerriAI/litellm)'s `model_prices_and_context_window.json` (MIT License; see [`NOTICE`](./NOTICE)). Each snapshot records the exact upstream `commit_sha`, `retrieved_at` UTC date, and MIT attribution in its top-level `source` header.

## Catalog Schema (`catalog.json`)

Top-level fields:

- `schema_version`: integer (`1`).
- `source`: provenance object (`name`, `repository`, `file`, `commit_sha`, `retrieved_at`, `license`, `attribution`).
- `normalization`: data-driven normalization rules consumed directly by the Go `Resolver` and required to be applied identically by the downstream BigQuery `usage_priced` SQL view:
  - `strip_provider_prefixes`: first-party provider prefixes stripped during fallback resolution (`anthropic/`, `gemini/`, `google/`, `meta/`, `openai/`, `vertex_ai/`, `xai/`). Reseller prefixes (`bedrock/`, `azure/`, etc.) are never listed here.
  - `strip_suffixes`: model suffixes stripped during fallback resolution (`[1m]`).
  - `service_tier_synonyms`: raw `service_tier` values mapped to canonical tiers (`"" -> "default"`, `"standard" -> "default"`).
- `prices`: sorted array of effective-dated `PriceRow` objects:
  - `model_key`: canonical lowercase model identifier (e.g. `claude-sonnet-4-6`, `gpt-5.4`, `gemini-2.5-pro`).
  - `provider`: first-party provider (`anthropic`, `openai`, `gemini`, `vertex_ai`, `xai`, `meta`).
  - `service_tier`: `"default"`, `"priority"`, or `"flex"`.
  - `context_tier_threshold_tokens`: `0` for the base tier, or `N * 1000` for context-tiered rates (e.g. `100000`, `128000`, `200000`, `272000`, matched when `context_input_total > threshold`).
  - `effective_from` / `effective_to`: RFC3339 UTC half-open interval `[effective_from, effective_to)` (`effective_to: null` means open-ended). The initial checked-in snapshot uses `1970-01-01T00:00:00Z` as `effective_from` so historical usage recorded prior to the first snapshot still prices cleanly; subsequent refreshes preserve history via `-previous`.
  - `input`, `output`: exact decimal strings in USD per 1,000,000 tokens.
  - `cache_read`, `cache_write_5m`, `cache_write_1h`: nullable exact decimal strings in USD per 1,000,000 tokens.
  - `speed_multiplier` *(optional)*: positive decimal multiplier for speed-tier overrides.
  - `pricing_source`: `"litellm"` for catalog rows; `"operator_override"` for overrides.
  - `priority`: integer precedence (`10` for catalog rows, `100` for operator overrides).
- `model_aliases`: sorted map of `alias -> canonical model_key`. Every alias resolves to a `model_key` in `prices`.
- `unpriceable_models`: sorted list of bare family names and size aliases (`opus`, `sonnet`, `haiku`, `claude-sonnet`, `small`, `medium`, `large`, `auto`, etc.) that cannot be honestly priced.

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
   - LiteLLM JSON is decoded with `json.Decoder.UseNumber()` and scaled by `1,000,000` using exact `math/big.Rat` arithmetic — no `float64` rounding artefacts.
4. **Context tiers & cache writes:**
   - `*_above_<N>k_tokens` fields become additional rows with `context_tier_threshold_tokens = N * 1000`.
   - 5-minute (`cache_creation_input_token_cost`) and 1-hour (`cache_creation_input_token_cost_above_1hr`) cache writes are stored separately (`cache_write_5m`, `cache_write_1h`). 12-hour cache write keys are ignored.
   - **No derived cache prices:** when LiteLLM omits a cache rate, the catalog stores `null` — never a synthetic multiplier.
5. **Service tiers:**
   - Base (`"default"`), `_priority` (`"priority"`), and `_flex` (`"flex"`) are emitted as separate `service_tier` rows.
   - Non-interactive/specialized suffixes (`_batches`, `_decisions`, `_ultrafast`, `_balanced`) are explicitly dropped.
6. **Suffixes & aliases:**
   - Any LiteLLM key carrying a `[1m]` suffix is stripped to its canonical `model_key` and recorded in `model_aliases`; runtime `[1m]` suffix stripping is driven by `normalization.strip_suffixes`.
   - Dot-versioned Claude aliases (`claude-haiku-4.5 -> claude-haiku-4-5`, used by Copilot CLI) and Antigravity effort-suffixed aliases (`gemini-4-neon-medium -> gemini-4-neon`) are emitted when the target `model_key` exists in `prices`.

## Cost Precedence, Lookup Semantics & Group Honesty

`Resolver.Lookup` and `Resolver.Price` implement the reference oracle for downstream SQL (`usage_priced`):

1. **Data-driven normalization:** `Resolver` reads `strip_provider_prefixes`, `strip_suffixes`, and `service_tier_synonyms` from `catalog.json`'s `normalization` section. Downstream BigQuery SQL views MUST apply the same `normalization` rules from the catalog to maintain parity with the Go oracle.
2. **4-tier precedence:** **Operator Override (`priority >= 100`)** > **Provider-Reported USD Cost** (`reported_cost_micros / 1e6`, proportionally scaling category costs when a catalog breakdown exists) > **Catalog Price** > **Unpriced (`NULL`)**. If an operator override matches but cannot price the row (e.g. `missing_*_rate`), pricing falls through to Provider-Reported USD when available.
3. **Override priority beats catalog context tiers:** Priority is evaluated before context-tier threshold, so an operator override at `context_tier_threshold_tokens = 0` (`priority = 100`) takes precedence over a catalog long-context row (`priority = 10`) even for long-context requests.
4. **No silent service-tier × context-tier fallback:** Within a model, effective date, and winning priority, if *any* service tier defines a context threshold `T > 0` triggered by `context_input_total > T`, and the requested service tier has no row with `threshold >= T`, lookup returns `not_found` (`unpriced` / `no_matching_tier`) rather than silently falling back to a lower-threshold row.
5. **Per-call precondition (`Calls`):** Context-tier thresholds are defined per LLM API call. When `UsageInput.Calls > 1` (an aggregated multi-call record) and `ContextInputTotal` is `nil`, summed tokens cannot determine per-call context size, so pricing a context-tiered model returns `unpriced` (`aggregated_calls_on_tiered_model`) and reported-cost category scaling is omitted while keeping the reported total. Untiered models and records with an explicit per-call `ContextInputTotal` still price normally.
6. **Zero silent cache fallback:** If a row has non-zero `cache_read`, `cache_write_5m`, or `cache_write_1h` tokens and the matched price row has `null` for that rate, pricing refuses to guess and returns `CostSourceUnpriced`.
7. **All-or-nothing group cost honesty (`AggregateGroup`):** `TotalCostUSD` is `nil` whenever any token-bearing row (`SummableTokens > 0`) in the group is unpriced, while always returning `PricedSubtotalUSD`, `UnpricedTokens`, and `CacheSavingsUSD`. Zero-token unpriced rows do not poison `TotalCostUSD`.

## Regenerating `catalog.json` (Effective-Dated History)

Network access is used only at generation time, never in tests. By default, `pricinggen` reads the existing `-output` file as `-previous` to preserve effective-dated history under the **piecewise-equality invariant**:

- Over every snapshot $k$'s validity window $[D_k, D_{k+1})$, lookups against the merged catalog equal lookups against the standalone catalog of snapshot $k$.
- **Sole documented exception:** a model absent entirely from a later snapshot (zero rows for `model_key`) stays open with its last rates until it reappears.
- **Effective-date rules:**
  - `1970-01-01T00:00:00Z` applies **only** to the initial snapshot (`-previous ""`).
  - Whenever `-previous` is non-empty, any series that is new (brand-new model or newly added tier/threshold) or re-added after a closed gap starts at $D_k$ (`<retrieved-at>T00:00:00Z` or `-transition-at`) — never `1970`.
  - Unchanged rows stay byte-identical (preserving their original `effective_from`).
  - When a series' rates change, the prior open row is closed with `effective_to = D_k` and a new open row is appended starting at $D_k$.
  - When LiteLLM drops a context tier or service tier from a model it still lists, that dropped tier's prior open row is closed at `effective_to = D_k` so future calls do not continue matching a withdrawn surcharge or tier.
  - Re-running against the same LiteLLM input is idempotent (byte-for-byte identical output).

```bash
LIT_SHA=$(git ls-remote https://github.com/BerriAI/litellm.git refs/heads/main | awk '{print $1}')
go run -buildvcs=false ./pkg/pricing/internal/gen/cmd/pricinggen \
  -input "https://raw.githubusercontent.com/BerriAI/litellm/${LIT_SHA}/model_prices_and_context_window.json" \
  -output pkg/pricing/catalog.json \
  -commit "${LIT_SHA}" \
  -retrieved-at "$(date -u +%Y-%m-%d)"
```

You can also pass a local file path to `-input` with an explicit `-commit` SHA, or pass `-previous ""` to generate a fresh initial snapshot without merging prior history.
