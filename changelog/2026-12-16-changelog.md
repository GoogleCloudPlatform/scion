# Release Notes (2026-12-16)

This day's changes made workstation gcloud credential injection strictly opt-in and closed more Helm `extraEnv` loopholes for secrets. They also added an optional clone-host allow-list for project remotes, an experimental MCP client OAuth login flow, draining and wake support for Runtime Broker conversion, and richer agent identity token claims.

## ⚠️ BREAKING CHANGES
* **Workstation gcloud ADC is strictly opt-in** (#7428, #7435, #7437): A workstation server no longer exports `GOOGLE_APPLICATION_CREDENTIALS` from your gcloud Application Default Credentials file at startup unless `auto_inject_gcloud_adc: true` is set in your global settings. The broker now checks the setting and the file each time it gathers an agent's environment, so toggling it takes effect immediately. A `GOOGLE_APPLICATION_CREDENTIALS` value you set yourself is never overwritten, and unreadable or non-regular ADC files are rejected without blocking.
* **Helm refuses more secrets in `extraEnv`** (#7438, #7425): The `scion-hub` chart refuses `SCION_SERVER_SESSION_SECRET` and `SESSION_SECRET` in `hub.extraEnv`, so use `auth.sessionSecret` or `auth.existingSecret` instead. The `scion-hub` and `scion-relay` charts also refuse `SCION_SERVER_OIDCLOGIN_*` variables and credential-like names such as `CLIENTSECRET` or `DEVTOKEN`, matching names regardless of case.

## 🚀 Features
* **Clone-host allow-list for project remotes** (#7416): The optional `allowed_clone_hosts` setting limits which Git hosts, and optionally which owner or group prefixes, the Hub's project remotes may use. It applies to project creation, registration, cloning, import, remote updates, pulls and fetches. The default empty list allows every host.
* **MCP client OAuth login (experimental)** (#6971): Under the `hub.mcp_client_auth` experiment (off by default), the human who created a Claude Code agent can sign it in to an OAuth-protected MCP server through a private Hub review view. The OAuth exchange stays out of the model's conversation transcript.
* **Drain and wake during broker conversion** (#7432, #7422, #7420, #7423, #7424): `scion runtime-broker convert --apply --drain` suspends the agents running on a legacy Runtime Broker and records them, and they are woken once the flat instance is online. That happens automatically on co-located hosts, or with `--wake` on remote hosts. Agents that must never be suspended are refused unless you pass `--force`. Conversion now fails closed on suspended agents it couldn't adopt and lists adopted and skipped agents by name. A rolled-back conversion no longer blocks `scion server start`, and a reverse proxy answering `502`, `503` or `504` counts as a stopped Hub during the probe. Embedded flat brokers now register as `hosted`.
* **Richer agent identity tokens** (#7434): Agent JWTs and OIDC identity tokens now carry the agent's template, role and broker. Agent JWTs also add the agent name, root user and token kind, and OIDC identity tokens add the run ID.
* **Effort in reincarnate dry runs** (#7430): `scion reincarnate --dry-run` always shows the resolved effort level below the model.
* **Dropped audit records are counted** (#7431): The Hub counts mutation-audit records it drops and records the reason (validation, timeout, store error or shutdown) in the metric `scion.hub.authz.mutation_audit.dropped`.

## 🔒 Security
* **Workspace migration probes resist DNS rebinding** (#7408): Remote probes during workspace migration run as isolated dry runs, with tightly scoped secrets, and connect only to IP addresses that were checked first.

## 🐛 Fixes
* **Configured model kept on resume** (#7427): Resuming an agent keeps its configured model even when no model is set in its environment. The `antigravity` harness no longer falls back to a stale Flash model label.
* **Unknown harness names are flagged** (#7429): Unknown harness names now log a warning instead of silently falling back to the generic harness, and aliases such as `gemini` resolve to their canonical harness.
* **Exec output on Kubernetes and Substrate** (#7399): The `kubernetes` and `substrate` runtimes return combined stdout and stderr from commands run in an agent, whether the command succeeds or fails. On Substrate, commands honor the caller's deadline and run in `/workspace`.
