# `pkg/pricing` — Effective-Dated Model Pricing Catalog & Cost Oracle

`pkg/pricing` provides Scion's checked-in, LiteLLM-derived pricing catalog (`catalog.json`), a deterministic generator, effective-dated model/tier lookup, and an exact-decimal Go cost oracle used by downstream BigQuery SQL views and Hub/CLI cost estimation.

## Provenance & Attribution

`catalog.json` is derived from [BerriAI/litellm](https://github.com/BerriAI/litellm)'s `model_prices_and_context_window.json` (MIT License; see [`NOTICE`](./NOTICE)). Each snapshot records the exact upstream `commit_sha`, `retrieved_at` UTC date, and MIT attribution in its top-level `source` header.

## Catalog Schema (`catalog.json`)

Top-level fields:

- `schema_version`: integer (`1`).
- `source`: provenance object (`name`, `repository`, `file`, `commit_sha`, `retrieved_at`, `license`, `attribution`).
- `prices`: sorted array of effective-dated `PriceRow` objects:
  - `model_key`: canonical lowercase model identifier (e.g. `claude-sonnet-4-6`, `gpt-5.4`, `gemini-2.5-pro`).
  - `provider`: first-party provider (`anthropic`, `openai`, `gemini`, `vertex_ai`, `xai`, `meta`).
  - `service_tier`: `"default"`, `"priority"`, or `"flex"`.
  - `context_tier_threshold_tokens`: `0` for the base tier, or `N * 1000` for context-tiered rates (e.g. `100000`, `128000`, `200000`, `272000`, matched when `context_input_total > threshold`).
  - `effective_from` / `effective_to`: RFC3339 UTC half-open interval `[effective_from, effective_to)` (`effective_to: null` means open-ended).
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
   - `vertex_ai`: `gemini-*` only (strips `vertex_ai/`; fills Google-hosted Gemini models absent from `gemini`, never third-party resold models)
   - `xai`: `grok-*` (strips `xai/`)
   - `meta`: `muse-*` (strips `meta/`, used by `harnesses/muse-code`)
2. **Excluded providers & modalities:**
   - All Bedrock (`bedrock`, `bedrock_converse`, `bedrock_mantle`), Azure (`azure`, `azure_ai`), Vertex AI third-party reseller models (`vertex_ai-anthropic_models`, etc.), and aggregator/gateway providers (`openrouter`, `github_copilot`, `fireworks_ai`, `together_ai`, etc.) are excluded.
   - Only `mode` in `{"chat", "responses", ""}` with both `input_cost_per_token` and `output_cost_per_token` are included; non-text-coding modalities (`audio`, `realtime`, `tts`, `transcribe`, `image`, `live`, `whisper`, `search-api`) are excluded.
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
   - `[1m]` suffixes are stripped into canonical `model_key` and recorded in `model_aliases` (plus `[1m]` aliases for 1M-context Claude models).
   - Dot-versioned Claude aliases (`claude-haiku-4.5 -> claude-haiku-4-5`, used by Copilot CLI) and Antigravity effort-suffixed aliases (`gemini-4-neon-medium -> gemini-4-neon`) are emitted when the target `model_key` exists in `prices`.

## Cost Precedence & Group Honesty

`Resolver.Price` implements the reference oracle for downstream SQL (`usage_priced`):

1. **Operator Override (`priority >= 100`)** > **Provider-Reported USD Cost** (`reported_cost_micros / 1e6`, proportionally scaling category costs when a catalog breakdown exists) > **Catalog Price** > **Unpriced (`NULL`)**.
2. If a row has non-zero `cache_read`, `cache_write_5m`, or `cache_write_1h` tokens and the matched price row has `null` for that rate, catalog pricing refuses to guess and returns `CostSourceUnpriced`.
3. `AggregateGroup` enforces **all-or-nothing group cost honesty**: `TotalCostUSD` is `nil` whenever any token-bearing row in the group is unpriced, while always returning `PricedSubtotalUSD`, `UnpricedTokens`, and `CacheSavingsUSD`.

## Regenerating `catalog.json`

Network access is used only at generation time, never in tests:

```bash
LIT_SHA=$(git ls-remote https://github.com/BerriAI/litellm.git refs/heads/main | awk '{print $1}')
go run -buildvcs=false ./pkg/pricing/internal/gen/cmd/pricinggen \
  -input "https://raw.githubusercontent.com/BerriAI/litellm/${LIT_SHA}/model_prices_and_context_window.json" \
  -output pkg/pricing/catalog.json \
  -commit "${LIT_SHA}" \
  -retrieved-at "$(date -u +%Y-%m-%d)"
```

You can also pass a local file path to `-input` with an explicit `-commit` SHA.
