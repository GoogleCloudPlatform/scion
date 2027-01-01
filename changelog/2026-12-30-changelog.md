# Release Notes (2026-12-30)

This day's changes let operational quotas stop and pause running agents, added maintained starter build packs for HTML artifacts, and fixed broker setup on single-node VMs and Scion Application snapshots on co-located brokers.

## 🚀 Features
* **Quotas can stop and pause running agents (experimental)** (#8231): Under `tokenomics.operational_quotas`, a quota can now use `stop_and_pause` in the Hub, web UI and CLI. When a limit is reached, running agents get a notice and at least 30 seconds' grace before their current run is stopped. Suspended agents are never escalated to stopped. `GET /api/v1/agents/{id}/usage/budgets` lists interventions, with hidden scopes redacted. Rollout, inventory and pre-downgrade runbooks were added.
* **Starter build packs for HTML artifacts** (#8226): Five maintained starter build packs ship with Scion: review report, editorial brief, operations dashboard, task list and interactive board. They come with a deterministic packager, a portable release index and reviewed interactive recipes, for use with `hub.artifact_build_packs`.

## 🐛 Fixes
* **Single-node VM broker settings** (#8237): `scripts/single-node-vm/deploy.sh` now writes the co-located `Local Docker` broker under `server.broker.instances`. Previously, passthrough to the Hub's default GCP broker failed closed because the broker had no runtimes configured.
* **Application snapshots on co-located brokers** (#8236): Co-located Runtime Brokers with local storage now find Scion Application snapshots on an agent's first start. Previously they looked in the wrong path before the Hub ID was resolved.
* **Live exact-recall audio** (#8233): Exact recall audio plays only when its transcript matches the authorized quote exactly, through the voice rate limiter. Quotes whose access was revoked can't leak into debug captures.
