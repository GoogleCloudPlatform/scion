# Release Notes (2026-12-10)

This day turned on twenty more experiments by default, including Decisions, the Inbox, cross-broker moves, harness switching and view as member. It also added `scion trigger validate` and deferred resume and restart prompts behind queued messages.

## ⚠️ BREAKING CHANGES
* **Twenty experiments now on by default** (#7002): `web.decisions`, `web.inbox_dashboard`, `web.terminal_key_bar`, `hub.agent_delegation`, `hub.agent_edit_held`, `hub.agent_move_bundle`, `hub.reincarnate_harness_switch`, `hub.attachment_artifacts`, `hub.artifacts_review_drafts`, `hub.artifacts_open_review_check`, `hub.artifacts_transfer`, `hub.code_span_mentions`, `hub.effective_permissions`, `hub.view_as_member`, `hub.image_tag_setting`, `hub.port_view`, `hub.project_self_leave`, `hub.template_config_validation`, `hub.template_drift_warning` and `federation.project_visitors` are on unless a Hub turns them off. Among other things, this enables multiple-choice decisions and the Inbox, moving agents between brokers with their files, switching an agent's harness on reincarnate, storing chat attachments as artifacts, and schema checks on template import.

## 🚀 Features
* **Validate triggers before saving (experimental)** (#7098, #7115, #7080): `scion trigger validate` and a dry-run validate route check a trigger without saving it. System One inputs are validated when a rule proposal is submitted.
* **Agents can read triggers that message them** (#7101): An agent that a trigger messages can read that trigger.

## 🐛 Fixes
* **Queued messages come first** (#7103): Resume and restart prompts wait behind messages already queued for the agent, and busy deliveries are reported.
* **Smaller fixes** (#7083, #7096, #7097, #7099, #7106, #6430, #7086): An unknown subcommand under a command group exits non-zero, and CLI suggestions keep their tabs. Rule-proposal decision cards return the right response, render their intro and hide Dismiss. Rule-engine callback panics are contained. The `gemini-cli` harness allows `SCION_USAGE_SOURCE` in its settings. *(Contributor for #6430: amenegola)* Trajectory snapshot allowlists are narrowed.
