# Release Notes (2026-12-03)

This day added `scion show` for inspecting one agent, cost figures and USD budgets on top of usage pricing, and the start of SCIM provisioning. It also finished retiring legacy message policies and the message thread ID column, which raises the downgrade floor, and renamed the root-running Hub image.

## ⚠️ BREAKING CHANGES
* **Downgrade floor raised to `nightly-20261204`** (#6342, #6421): The Hub stops writing `messages.thread_id`, and the message-policy migration deletes legacy policies and drops their columns, so the Hub refuses update targets older than `nightly-20261204`.
* **The root-running Hub image is now `scion-hub-dev`** (#6490): The image built from `image-build/hub/Dockerfile`, formerly published as `scion-hub`, is now `scion-hub-dev`. It runs as root and has no web UI, so it isn't meant for deployment. Update any references to the old name.

## 🚀 Features
* **`scion show <agent>`** (#6427): Shows one agent's status, configuration, capabilities and metadata in detail.
* **Costs and USD budgets (experimental)** (#6447, #6480, #6498, #6513): With `tokenomics.pricing` on, the usage ledger records estimated cost, `scion usage` shows a cost column, and usage APIs return cost fields. Budgets can be set in US dollars as well as tokens, unpriced usage is handled explicitly, and the web UI has a pricing admin page and USD budget settings.
* **SCIM provisioning groundwork** (#6162, #6213): The Hub has a SCIM protocol codec and filter parser, SCIM bearer tokens with an admin API, and audit records, as the first steps toward user and group provisioning. *(Contributor: ernani)*
* **Seed experiments at startup** (#6476): `server.hub.experiments` in `settings.yaml`, or an environment variable, sets initial experiment overrides when a Hub starts, which helps test and CI Hubs.
* **Safer upgrades** (#6454, #6457): `scion doctor` checks existing agents' repository git config before an upgrade, and binary updates run the target version's settings check before installing.
* **Harness updates** (#6453, #6521, #6434): The `antigravity` harness supports `xhigh` effort on models that have it, falling back to `high` elsewhere. Model quota and 429 errors are classified as `quota_exhausted`. The `gemini-cli` harness turns off its native OTel metrics on GCP. *(Contributor for #6434: amenegola)*
* **Chat and messaging** (#6458, #6485, #6529, #6440, #6464, #6482, #6470): Web chat shows per-mention delivery results and when an interrupt was downgraded. Mentions in a one-to-one DM are routed into that DM. Fan-out copies of mention messages no longer appear in conversation listings, catch-up or watch feeds. Chat search on Postgres uses a trigram index.
* **Smaller additions** (#6477, #6362, #6505, #6489, #6481, #6494, #6449, #6488): `scion start` warns, without blocking, when the prompt names a file that doesn't exist. `scion artifact drafts` lists saved review drafts. Harness configs record and show their source commit and last update. The web UI shows GCP identity mapping status, a terminal help overlay and link cards in the review editor.
* **Other experimental work** (#6462, #6459, #6504, #6522, #6475, #6486, #6448): Jira projects can be linked and bound. Trigger presets can set the subject mode, agents can author rules directly where allowed, and `scion rule` shows proposals. Trigger events link to their fires.

## 🐛 Fixes
* **Agents, moves and reincarnation** (#6442, #6463, #6515, #6492, #6438): Reincarnation worker writes are fenced against stale sweeps and deletes. Cross-broker moves roll back cleanly and restore soft-deleted agents. Stopping persists the stopping phase. Creating an agent for a non-git linked project on a remote broker without an upload now fails clearly instead of with a generic 400.
* **Smaller fixes** (#6437, #6439, #6471, #6472, #6452, #6500, #6502, #6508, #6520, #6456, #6444, #6466, #6465): Runtime GitHub App configuration wires the token minter. Project member groups sync from role bindings. The Hub warns when stored profiles omit referenced ones. Conduit flow control and maintenance claims are fixed. The web UI covers Trusted Types for the terminal workspace. CLI token and template project handling is fixed.
