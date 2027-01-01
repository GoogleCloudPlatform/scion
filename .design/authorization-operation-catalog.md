# Authorization Operation Catalog

*Generated from Go-native OperationSpec definitions. Do not edit manually.*

## Table of Contents

- [agent.lifecycle.create](#agentlifecyclecreate) — Create an agent in a project
- [agent.lifecycle.delete](#agentlifecycledelete) — Delete an agent; force=true while trajectory capture custody hold applies (or on a held agent) additionally requires project.trajectory.force_delete on the project (403 capture_force_delete_forbidden) and records audit + capture-gap harvest rows
- [agent.lifecycle.control](#agentlifecyclecontrol) — Start, stop, suspend, snapshot-tag, revert, or restart an agent; suspending a never-suspend agent requires force=true from a human principal (agent principals are refused with 403 force_suspend_forbidden); snapshot-tag and revert are gated by hub.substrate_snapshots and snapshot-tag with published=true additionally requires hub.config.update from a human principal
- [agent.lifecycle.restore](#agentlifecyclerestore) — Restore a soft-deleted agent
- [agent.lifecycle.exec](#agentlifecycleexec) — Run a command in an agent's container
- [agent.screen.read](#agentscreenread) — Read the terminal screen saved before an agent's most recent suspend
- [agent.lifecycle.env](#agentlifecycleenv) — Submit environment values to an agent
- [agent.lifecycle.resetauth](#agentlifecycleresetauth) — Reset an agent's harness authentication
- [agent.hold.lift](#agentholdlift) — Lift the holds of a suspended agent whose owners are admitted to its project again (hub admin)
- [agent.mounts.acknowledge](#agentmountsacknowledge) — Run a live bind-mount check and acknowledge a missing host bind source hold on a running legacy container (hub admin)
- [agent.lifecycle.reincarnate](#agentlifecyclereincarnate) — Reincarnate an agent. Patch flags also require agent.update for user callers, and --image or --harness requires agent.attach for all callers
- [agent.read](#agentread) — Read a single agent's metadata by ID
- [agent.list](#agentlist) — List agents within the caller's authorized project scope. A user access token needs agent:list on either boundary: a project token lists only its boundary project's agents. The project form lists one project's agents and decides agent.list on that project. An agent delegated credential is admitted on the hub and project forms: its scope is the authorizing user's list scope within the grant boundary (on the project form, within that one project), and each item is also decided for agent.read
- [agent.update](#agentupdate) — Update agent configuration or metadata. Changing config.env or config.image also requires agent.attach; agent principals are refused label edits; writes agent.suspend_policy.set when suspendPolicy changes and agent.labels.update when labels change
- [agent.labels.update](#agentlabelsupdate) — Merge-update an agent's labels (add, change, or remove individual keys without replacing unrelated labels). Admits human callers with agent.update and local agents editing non-reserved keys on their direct children in the same project (never self, orphans, or reserved scion.*/system keys); audits every label change atomically
- [agent.update.pendingconfig.delete](#agentupdatependingconfigdelete) — Discard an agent's pending config edits (behind hub.agent_edit_held; 404 while it is off)
- [agent.status.update](#agentstatusupdate) — Report an agent's status: the agent itself, or a user who may update the agent
- [agent.workspace.read](#agentworkspaceread) — Read an agent's workspace sync status
- [agent.workspace.sync](#agentworkspacesync) — Sync an agent's workspace from or to the agent
- [agent.logs.read](#agentlogsread) — Read an agent's runtime logs and Cloud Logging entries, and stream its Cloud Logging entries. A stream opened by a token ends once the token stops validating or loses agent.read
- [agent.messages.read](#agentmessagesread) — Read and stream an agent's message history and message logs. agent.attach gives the full history; agent.read alone gives the messages the caller sent or received. A stream opened by a token ends once the token stops validating or loses the permission that admitted it
- [agent.metrics.read](#agentmetricsread) — Read an agent's aggregate or individual session metrics
- [agent.lifecycle.keys](#agentlifecyclekeys) — Send keystrokes to an agent's session
- [agent.action.message](#agentactionmessage) — Send a message to an agent through its message action. A user's post into a thread by thread key also needs the post action of chat-thread-access on the agent's project (project:read, then project.chat_post; 403 chat_post_denied with reason read_only), decided before any wake or row
- [agent.action.interrupt](#agentactioninterrupt) — Send a message-free interrupt signal to a running agent using its harness-configured interrupt key or sequence. Shares authorizeAgentMessage policy for regular users and agents, but explicitly rejects federation visitors and delegated agent credentials.
- [agent.attach](#agentattach) — Attach to an agent session via WebSocket. A session opened by a token closes with 4401 once the token stops validating and 4403 once it loses agent.attach
- [agent.portaccess](#agentportaccess) — Access forwarded ports on an agent
- [agent.port.list](#agentportlist) — List an agent's exposed ports
- [agent.port.register](#agentportregister) — Register, delete or clear an agent's exposed ports
- [agent.port.tunnel](#agentporttunnel) — Open the calling agent's own port tunnel
- [agent.setmessagemode](#agentsetmessagemode) — Change an agent's message mode
- [agent.token.refresh](#agenttokenrefresh) — Refresh the calling agent's own hub token
- [agent.outbound.message](#agentoutboundmessage) — Deliver an outbound message from the calling agent
- [agent.proactive.eligibility](#agentproactiveeligibility) — Check whether the calling agent is eligible to send a proactive update of a given category to a targeted user (voice-delegate:<user-id>); returns strictly boolean eligibility or 404 while hub.voice_mode is off
- [agent.metrics.report](#agentmetricsreport) — Report runtime metrics for the calling agent
- [agent.usage.read](#agentusageread) — Read an agent's Track 1 token usage summary and meter health (behind tokenomics.usage_ledger)
- [agent.usage.budgets.read](#agentusagebudgetsread) — Read an agent's active operational quota budgets (behind tokenomics.usage_ledger and tokenomics.token_budgets)
- [agent.usage.ingest](#agentusageingest) — Ingest canonical Track 1 usage events and meter health heartbeats for the calling agent (behind tokenomics.usage_ledger)
- [agent.usage.capabilities](#agentusagecapabilities) — Probe Hub Track 1 usage ingest capabilities for the calling agent (behind tokenomics.usage_ledger)
- [agent.trajectory.segments.prepare](#agenttrajectorysegmentsprepare) — Prepare a Track 2 raw trajectory segment upload and issue a short-lived no-overwrite upload URL for the calling agent (behind tokenomics.trajectory_capture)
- [agent.trajectory.segments.commit](#agenttrajectorysegmentscommit) — Verify and commit a prepared Track 2 raw trajectory segment and write its Hub-authored manifest for the calling agent (behind tokenomics.trajectory_capture)
- [agent.trajectory.segments.content](#agenttrajectorysegmentscontent) — Upload raw trajectory segment bytes via Hub-proxied no-overwrite PUT with HMAC capability URL and agent JWT (behind tokenomics.trajectory_capture)
- [project.trajectory.segments.list](#projecttrajectorysegmentslist) — List committed Track 2 raw trajectory segment metadata for an agent (behind tokenomics.trajectory_capture; requires project.trajectory.read on the agent's project; session or UAT with project_trajectory:read; agent tokens barred)
- [project.trajectory.segments.download](#projecttrajectorysegmentsdownload) — Issue a short-lived signed GET URL for a committed Track 2 raw trajectory segment (and optional manifest) after synchronously writing a mandatory read-audit row (behind tokenomics.trajectory_capture; requires project.trajectory.read on the agent's project; session or UAT with project_trajectory:read; agent tokens barred)
- [agent.trajectory.segments.content.read](#agenttrajectorysegmentscontentread) — Download committed Track 2 raw trajectory segment or manifest bytes via a Hub-issued short-lived HMAC capability URL issued by the audit-logged download endpoint (behind tokenomics.trajectory_capture)
- [project.trajectory.runs.list](#projecttrajectoryrunslist) — List Track 2 trajectory runs and conversion status for an agent (behind tokenomics.trajectory_capture; requires project.trajectory.read on the agent's project; session or UAT with project_trajectory:read; agent tokens barred)
- [project.trajectory.sessions.list](#projecttrajectorysessionslist) — List converted ATIF sessions from the latest complete session index for a run (behind tokenomics.trajectory_capture; requires project.trajectory.read on the agent's project; session or UAT with project_trajectory:read; agent tokens barred)
- [project.trajectory.sessions.download](#projecttrajectorysessionsdownload) — Issue a short-lived signed GET URL (or same-origin Hub-proxied HMAC content URL with ?mode=view) for one converted ATIF session object after synchronously writing a mandatory read-audit row (behind tokenomics.trajectory_capture; requires project.trajectory.read on the agent's project; session or UAT with project_trajectory:read; agent tokens barred)
- [agent.trajectory.sessions.content.read](#agenttrajectorysessionscontentread) — Download converted Track 2 ATIF session bytes via a Hub-issued short-lived HMAC capability URL issued by the audit-logged download endpoint (behind tokenomics.trajectory_capture)
- [agent.authrefresh](#agentauthrefresh) — Write back a refreshed harness OAuth credential file to an explicitly opted-in Hub file secret (allow_auth_refresh=true) using version compare-and-swap (ptone/scion#13098)
- [agent.secrets.access](#agentsecretsaccess) — List, read, write and delete the secrets available to the calling agent: its own agent-scoped secrets, its project's and its creating user's. A user-scope write is held as a pending secret for the owner's approval (secret.user.pending.*)
- [agent.stopall](#agentstopall) — Stop all running agents on the hub
- [agent.stopall.project](#agentstopallproject) — Stop all running agents in a project
- [agent.mcpauth.create](#agentmcpauthcreate) — Start a native MCP client OAuth login or health-check attempt on an agent. Requires an interactive local human session, caller == agent.created_by, live agent.attach, and hub.mcp_client_auth enabled (404 while off). Agents, visitors, and UATs are refused.
- [agent.mcpauth.read](#agentmcpauthread) — Discover effective MCP servers and poll sanitized status of an MCP client auth attempt. Requires an interactive local human session, caller == agent.created_by == attempt.owner_user_id, live agent.attach, and hub.mcp_client_auth enabled (404 while off). Returns nondisclosing 404 for unauthorized IDs.
- [agent.mcpauth.authorizationlink](#agentmcpauthauthorizationlink) — Fetch the in-memory OAuth authorization link for an awaiting MCP client auth attempt. Sets Cache-Control: no-store and Referrer-Policy: no-referrer, bypasses response compression, and never persists the URL. Requires an interactive local human session, caller == agent.created_by == attempt.owner_user_id, live agent.attach, and hub.mcp_client_auth enabled (404 while off).
- [agent.mcpauth.check](#agentmcpauthcheck) — Trigger a native MCP server health check on an authorized or verification_failed attempt. Requires an interactive local human session, caller == agent.created_by == attempt.owner_user_id, live agent.attach, and hub.mcp_client_auth enabled (404 while off).
- [agent.mcpauth.cancel](#agentmcpauthcancel) — Cancel an active MCP client auth attempt via CAS and terminate its container-side process. Requires an interactive local human session, caller == agent.created_by == attempt.owner_user_id, live agent.attach, and hub.mcp_client_auth enabled (404 while off).
- [project.membership.add](#projectmembershipadd) — Add a member to a project with a specified role
- [project.membership.update](#projectmembershipupdate) — Change a project member's role
- [project.membership.remove](#projectmembershipremove) — Remove a member from a project
- [project.membership.leave](#projectmembershipleave) — Leave a project: remove the caller's own direct project roles (ptone/scion#7494)
- [project.membership.list](#projectmembershiplist) — List project members and their roles
- [project.membership.transfer](#projectmembershiptransfer) — Atomically transfer project ownership from the actor to another user
- [project.membership.principal.set](#projectmembershipprincipalset) — Replace a principal's whole set of project roles
- [project.membership.principal.remove](#projectmembershipprincipalremove) — Remove every project role a principal holds
- [project.membership.rolebinding.create](#projectmembershiprolebindingcreate) — Create a project-scoped binding of a built-in project role through the role-binding API
- [project.membership.rolebinding.delete](#projectmembershiprolebindingdelete) — Delete a project-scoped role binding through the role-binding API
- [project.membership.rolebinding.replace](#projectmembershiprolebindingreplace) — Atomically replace a project-scoped binding of a built-in project role with another built-in project role through the role-binding API
- [project.visitors.list](#projectvisitorslist) — List a project's visitor grants (federated accounts holding the project-visitor role)
- [project.visitors.add](#projectvisitorsadd) — Grant a user or registered workload of a trusted issuer visitor access to a project by email or {issuer, subject}; the email form creates the federated account in status pending when none exists, while the subject form requires an existing active workload account and never creates an account
- [project.visitors.update](#projectvisitorsupdate) — Replace the window (not before, expires at) of a project visitor grant
- [project.visitors.remove](#projectvisitorsremove) — Revoke a project visitor grant; the visitor's next request is refused. Revoking a binding a visitor rule created also excludes the visitor from that rule, so the rule does not bind them again
- [project.visitors.rules.list](#projectvisitorsruleslist) — List a project's visitor rules (visitor access by issuer and email domain)
- [project.visitors.rules.add](#projectvisitorsrulesadd) — Add a visitor rule: visitor access to a project for every user of a trusted issuer whose verified email is in a domain, bound per user on the user's first matching request
- [project.visitors.rules.update](#projectvisitorsrulesupdate) — Replace the window (not before, expires at) of a project visitor rule and of every visitor binding it created
- [project.visitors.rules.remove](#projectvisitorsrulesremove) — Remove a project visitor rule; every visitor binding it created and its exclusions are deleted in the same transaction, and grants by email are unchanged
- [project.lifecycle.create](#projectlifecyclecreate) — Create a new project. project.create is checked as a collection-level create at the hub scope; a token needs project:create on a hub boundary. Naming an existing project by id needs project.update on it
- [project.lifecycle.delete](#projectlifecycledelete) — Delete a project with cascading security state cleanup and atomic audit
- [project.read](#projectread) — Read a single project's metadata by ID or slug
- [project.list](#projectlist) — List projects within the caller's authorized scope. A user access token needs project:list on either boundary: a project token lists only its boundary project
- [project.update](#projectupdate) — Update project settings and metadata
- [project.register](#projectregister) — Register a project from an external source. Register checks project.create as a collection-level create at the hub scope; a token needs project:create on a hub boundary. An existing project named by id or matched by slug needs project.update on it. The embedded-broker form (a broker in the request body) is session-only (CREDENTIAL_MANAGEMENT): a token or any other non-session credential is refused before any lookup or write
- [project.clone](#projectclone) — Clone a project into a new project owned by the caller. The caller needs project.update on the source and project.create as a collection-level create at the hub scope; a token also needs the project:clone selector
- [project.export](#projectexport) — Inspect export inventory or export a project as a portable .scion-project.tgz template bundle (or manifest YAML). Requires project.update on the source project; a scoped token also needs the project:export selector; user identities only (404 while project.template_bundles is off)
- [project.workspacemigrate](#projectworkspacemigrate) — Preview (dryRun), start, or inspect an in-place project workspace mode migration (shared-plain to clone-per-agent). Requires project.update on the project; user identities only (404 while hub.workspace_migration is off)
- [hub.workspacemigrate.resolve](#hubworkspacemigrateresolve) — Resolve a workspace migration stuck in needs_attention by retrying rollback or abandoning the claim. Admin only (hub.maintenance.execute); interactive user sessions only (404 while hub.workspace_migration is off)
- [project.import](#projectimport) — Preview (dryRun) or import a portable .scion-project.tgz template bundle into a new project owned by the caller. Requires hub project.create and project-owner grant coverage; a scoped token also needs the project:import selector; asTemplate additionally requires hub project.clone; importing a pre-start hook additionally requires an interactive session credential and hub project.manage_pre_start_hooks (scoped tokens are refused); user identities only (404 while project.template_bundles is off)
- [project.import.checklist](#projectimportchecklist) — Re-derive the post-import setup checklist (missing required secrets, sensitive env declarations, and unmet Hub requirements) for an imported project (404 while project.template_bundles is off)
- [project.app.get](#projectappget) — Read the Scion Application binding and snapshot metadata for a project (human-only; 404 while project.applications or project.template_bundles is off)
- [project.app.attach](#projectappattach) — Plan or apply a Scion Application late-bind attach onto an unbound project (human-only; 404 while project.applications or project.template_bundles is off)
- [project.app.upgrade](#projectappupgrade) — Plan or apply a Scion Application upgrade on a bound project (human-only; 404 while project.applications or project.template_bundles is off)
- [project.app.rollback](#projectapprollback) — Plan or apply a Scion Application rollback from retained binding history (human-only; 404 while project.applications or project.template_bundles is off)
- [project.app.detach](#projectappdetach) — Detach a Scion Application binding from a project, clearing managed_by on all app rows in one transaction (human-only; 404 while project.applications or project.template_bundles is off)
- [project.app.sync](#projectappsync) — Plan or apply a workstation-local Scion Application re-snapshot from disk (human-only; workstation-only; 404 while project.applications or project.template_bundles is off)
- [schedule.event.list](#scheduleeventlist) — List scheduled events or recurring schedules in a project
- [schedule.event.read](#scheduleeventread) — Read a scheduled event, a recurring schedule or a schedule's run history
- [schedule.event.create](#scheduleeventcreate) — Create a scheduled event or recurring schedule of any event type. A user access token needs scheduled_event:create and passes the event type's target checks
- [schedule.event.update](#scheduleeventupdate) — Update or resume a recurring schedule of any event type. A user access token needs scheduled_event:update and passes the event type's target checks
- [schedule.event.pause](#scheduleeventpause) — Pause a recurring schedule. Pausing only stops future runs, so a token with scheduled_event:update is admitted
- [schedule.event.run](#scheduleeventrun) — Trigger an immediate manual run of a recurring schedule of any event type. Inserts a manual scheduled event carrying the caller's live attribution and ceiling without changing the schedule row's cron timing, status, or stored attribution, and fires it (delivering a message, starting an exec run, or dispatching an agent). A user access token needs scheduled_event:update and passes the event type's target checks
- [schedule.event.delete](#scheduleeventdelete) — Cancel a scheduled event or delete a recurring schedule
- [schedule.event.fire](#scheduleeventfire) — Fire a scheduled message, dispatch_agent or exec event, one-shot or materialized from a recurring schedule, under the authority its revision recorded. An exec fire (ptone/scion#7883, ptone/scion#7887) re-checks agent.attach on the target under the revision's ceiling (and agent.lifecycle when wake is enabled and the target is suspended) before its one exec-start; exec-start and exec-status are reached only from the scheduler's exec fire, run tracker and sweeper, never from a request
- [webhookendpoint.list](#webhookendpointlist) — List webhook endpoints in a project. Agent callers see only webhook endpoints they own (scope=caller)
- [webhookendpoint.read](#webhookendpointread) — Read a webhook endpoint in a project (never returns the signing secret). An agent caller reading another principal's endpoint receives the same 404 as not-found
- [webhookendpoint.create](#webhookendpointcreate) — Create a webhook endpoint in a project, minting its one-time HMAC signing secret into a hub-scoped internal secret row. When defaultTrigger is supplied, also creates a default message trigger in the same transaction under trigger.create, webhook_endpoint.read, and message-target authoring checks
- [webhookendpoint.update](#webhookendpointupdate) — Update a webhook endpoint's description, status (active/disabled), agent binding, auth mode, signature mode, allowProjectAgents, rate limits, body limit, or replay window. Agent callers may update only endpoints they own (and cannot modify agent binding via PATCH); bound non-owner agents receive 403 and unrelated agents receive 404. Refuses with 409 if the change would drop replay protection while active replay-protected triggers depend on the endpoint
- [webhookendpoint.rotatesecret](#webhookendpointrotatesecret) — Rotate a webhook endpoint's HMAC signing secret, writing version n+1 before bumping secret_version and keeping version n valid for a 24h grace window. Returns the new secret once. Agent callers may rotate only endpoints they own
- [webhookendpoint.send](#webhookendpointsend) — Send an authenticated webhook event to a hub_token-mode endpoint on POST /api/v1/hooks/{id}. Handler-internal entry point: the route itself stays exempt for the anonymous HMAC posture via isWebhookIngressRequest, while requests carrying a credential are validated by UnifiedAuthMiddleware and authorized here via webhookEndpointAccessDecision(send)
- [webhookendpoint.testsend](#webhookendpointtestsend) — Send a hub-signed (or hub_token-authenticated) live test webhook event in-process through the real webhook ingress verifier, marked with attributes.test=true, test_by, remote_ip=internal, and a test-<uuid> delivery ID. Requires confirm:true and the webhook_endpoint.send decision
- [webhookendpoint.delete](#webhookendpointdelete) — Delete a webhook endpoint, removing its hub-scoped internal signing secret rows and pausing dependent triggers with status_reason=source_deleted. An agent caller targeting another principal's endpoint receives the same 404 as not-found
- [trigger.list](#triggerlist) — List triggers, trigger events, or trigger fires in a project. Agent callers see only triggers they hold, fires of triggers they hold, and events received on endpoints they own or fired by triggers they hold (scope=caller)
- [trigger.read](#triggerread) — Read a trigger definition, a trigger's fire history, a trigger event, or the project's admitted trigger match-rule dialects. An agent caller reading an event it neither received on its own endpoint nor fired through a trigger it holds receives the same 404 as not-found
- [trigger.render](#triggerrender) — Dry-run compile and render a trigger's template slots against a stored trigger event without firing or exercising recorded authority. Requires trigger.read on the trigger and read visibility on the event (agents without visibility on the event receive 404)
- [trigger.simulate](#triggersimulate) — Dry-run evaluate a project's triggers against a stored trigger event without firing, claiming, or enqueuing. Requires trigger.read on the project and read visibility on the event (agents without visibility on the event receive 404); includeValues defaults to true for users and false for agents
- [trigger.validate](#triggervalidate) — Dry-run validate trigger match rules (syntax, bounds, CEL compile, System One spec shape and static declared-field check) without creating a trigger, proposal, or decision card, and without authority, D1/D2, or provider I/O. Requires trigger.read on the project and shares the per-project dry-run rate limiter with trigger.simulate
- [trigger.create](#triggercreate) — Create an event trigger in a project. Webhook triggers resolve source.id through webhookEndpointAccessDecision(read); GitHub triggers (source.kind=github, source.id="") require hub.github_triggers and an authorized GitHub App association on the project; a github.comment action or a dispatch_agent action with ackComment requires github_trigger.comment (users only in Stage 3; agents cannot author github.comment triggers or ackComment because github_trigger.comment has no agent scope); a react action (chat source only, requires web.chat_reactions) requires trigger.react_as_agent (project-admin/owner/hub-admin/super-admin users only; agents cannot author react triggers); all actions pass their target checks. When hub.rule_proposals is enabled, agent creates outside the keep_direct carve-out return 202 Accepted with a pending rule proposal
- [trigger.update](#triggerupdate) — Update or resume a trigger in a project. Agents cannot directly PATCH triggers; resume and dispatch-affecting updates re-validate the source (webhook endpoint read access or authorized GitHub App association) and action target (a github.comment action or a dispatch_agent action with ackComment requires github_trigger.comment, users only in Stage 3; a react action requires trigger.react_as_agent, users only) and record the caller's attribution and frozen ceiling. When hub.rule_proposals is enabled, agent PATCHes (and agent resumes outside keep_direct) on readable targets return 202 Accepted with a pending rule proposal
- [trigger.pause](#triggerpause) — Pause an event trigger. Pausing only stops future fires, so a user access token with trigger:update is admitted. When hub.rule_proposals is enabled, agent pauses outside keep_direct on readable targets return 202 Accepted with a pending rule proposal
- [trigger.delete](#triggerdelete) — Delete an event trigger in a project. When hub.rule_proposals is enabled, agent deletes outside keep_direct on readable targets return 202 Accepted with a pending rule proposal
- [trigger.proposals.read](#triggerproposalsread) — List or inspect rule proposals in a project (gated by hub.rule_proposals). Users need trigger.create (readers without trigger.create cannot view proposed content); proposing agents see only their own proposals. Exec action argv is redacted unless the caller holds live agent.attach on the target
- [trigger.proposals.approve](#triggerproposalsapprove) — Approve a pending rule proposal in a project (gated by hub.rule_proposals). Users only, holding trigger.create (plus verb permission); atomically verifies digest, base revision and projection digest, re-validates and re-attributes via the shared trigger authoring cores (keeping prior principal on metadata-only edits), applies the stored bytes, and transitions pending to approved. A supplied digest mismatch marks the proposal stale (equivalent to rejecting)
- [trigger.proposals.reject](#triggerproposalsreject) — Reject a pending rule proposal in a project without mutating any trigger (gated by hub.rule_proposals). Users only, holding trigger.create
- [trigger.proposals.withdraw](#triggerproposalswithdraw) — Withdraw a pending rule proposal submitted by the calling agent (gated by hub.rule_proposals)
- [trigger.fire](#triggerfire) — Fire a matched event trigger's message, dispatch_agent, github.comment, or react action through the shared fire core under the authority recorded by the trigger's current revision; a dispatch_agent fire re-checks agent.create, CanDelegate, the frozen ceiling and standing, and creates the agent under the recorded principal; a react fire re-checks trigger.react_as_agent (user principal, frozen ceiling, live Decide), web.chat_reactions, and live conversation/addressee-agent standing before writing a hub-minted reaction attributed to the addressee agent with trigger provenance
- [artifact.read](#artifactread) — Read an artifact's metadata or file bytes, one by one or as a zip of a version (owner, home-project readers via the scope grant, or principal grants); unreadable artifacts answer 404
- [artifact.list](#artifactlist) — List the artifacts the caller owns, holds a grant on, or that are shared to a project it is a member of (?mine=1); each row passes the artifact.read check, so an artifact the caller cannot read is omitted, never denied
- [artifact.create](#artifactcreate) — Create an artifact homed in a project (the caller's own, or ?scope=): a single file published at once (?name=), or a manifest that starts a pending first version (JSON body), whose files are then uploaded and finalized through the artifact.version.upload and artifact.version.finalize routes
- [artifact.update](#artifactupdate) — Set or clear an artifact's expiry, or move it to another home project (PATCH); a move also requires artifact.create in the target project and cross-project sharing on; it removes the old home project's grant, so that project's members lose read unless another grant covers them, and gives the target project a read grant unless it already holds a scope grant (an admin one is refused with 409 home_admin_grant); a steward may change the expiry but a move from it is refused with 403 steward_action_not_allowed
- [artifact.transfer](#artifacttransfer) — Transfer ownership of an agent-owned artifact to another eligible agent in the same project (POST /{id}/transfer; ptone/scion#9337, ptone/scion#12576); 404 while hub.artifacts_transfer is off or caller cannot read; admits either a user principal with an interactive session or dev credential holding a steward clause (project-owner via artifact.steward, or delegator; live owners require caller control) or the artifact's current owning agent transferring to a live direct delegation child it created; target must be live, same project, controlled/direct-child, in good standing, and have a resolvable provenance root
- [artifact.transfer.targets](#artifacttransfertargets) — List eligible target agents for ownership transfer of an agent-owned artifact (GET /{id}/transfer-targets; ptone/scion#9337, ptone/scion#12576); 404 while hub.artifacts_transfer is off or caller cannot read; admits session-only stewards (with live-owner check) and the artifact's current owning agent (listing eligible direct delegation children)
- [artifact.grant.list](#artifactgrantlist) — List an artifact's principal and scope grants, home grant first, with whether cross-project sharing is on
- [artifact.grant.put](#artifactgrantput) — Give a user, agent or project read, write or admin on an artifact, or a user review, or change an existing grant's permission (POST); a steward (on an artifact owned by an agent: an owner of its home project, or the agent's delegating user who reads in the home project) gives read, review or write, and an admin grant from it is refused with 403 steward_action_not_allowed; every other caller that can read the artifact is refused with the same 403 before its body is read, and an accepted request can still answer 409 too_many_grants, or 404 when the artifact went away meanwhile; with notify, may write one hub notification (artifact.grant.notify)
- [artifact.grant.notify](#artifactgrantnotify) — Ask for review: with notify on an artifact grant to a user (POST, body notify true), write one hub notification to that user after the grant commits, naming the granter and the level, never the artifact's title or any request text; only an artifact manager or steward on an interactive, unscoped user session (the scheduled-send gate) sends it, only to an active user the caller may read, only when the grant raises the user's level; at most 30 per hour per requester (burst 10) and 600 per hour in all (burst 60); a refusal never blocks the grant and answers notifySkipped (self, not_permitted, unavailable, not_raised, rate_limited)
- [artifact.grant.delete](#artifactgrantdelete) — Remove one grant from an artifact; the home project's grant cannot be removed
- [artifact.link.list](#artifactlinklist) — List an artifact's unexpired share links (ids, creator, expiry; never the tokens)
- [artifact.link.create](#artifactlinkcreate) — Create a share link: an unguessable token, shown once, that lets anyone holding it read the artifact's current version without signing in until it expires (at most the hub's maximum lifetime, never past the artifact's own expiry) or is revoked
- [artifact.link.revoke](#artifactlinkrevoke) — Revoke one share link of an artifact
- [artifact.link.reveal](#artifactlinkreveal) — Explicitly reveal and decrypt the capability URL of one active share link created by the caller
- [artifact.link.extend](#artifactlinkextend) — Extend the expiry of one active share link (capped at 30 days from now and clamped to the artifact's expiry)
- [artifact.delete](#artifactdelete) — Delete an artifact with its grants and share links (its files are removed after the hub's grace period); allowed for its managers (the owner or an admin grantee), on an artifact owned by an agent for its stewards (an owner of its home project, or the agent's delegating user who reads there), and, as custodian, for an admin of its home project (project.manage there), each a user whose credential permits artifact.manage in the home project
- [artifact.version.create](#artifactversioncreate) — Start a pending version of an artifact from a manifest; a review grantee may start review versions only
- [artifact.review.session.write](#artifactreviewsessionwrite) — Record or end the caller's own review session of an artifact (the heartbeat of a review tab, ptone/scion#6849); 404 while the hub.artifacts_open_review_check experiment is off; any caller who may start a review version passes (the write check of artifact.version.create); rate limited per principal after authorization; the row is always the caller's own; a DELETE that deletes the caller's session row writes a review_session_ended decision-log entry; the Hub keeps the row until the reaper deletes it, at least an hour after its last beat, so this includes a session that no longer counts as open; a DELETE when no such row exists writes none (both answer 204)
- [artifact.review.draft.list](#artifactreviewdraftlist) — List metadata only for the caller's own saved review drafts across artifacts they can still read and review (ptone/scion#8473); 404 while the hub.artifacts_review_drafts experiment is off; draft bodies, notes and carried text are never returned, and any artifact the caller cannot read or review is omitted so no titles or metadata leak
- [artifact.review.draft.read](#artifactreviewdraftread) — Read the caller's own saved draft review of an artifact (200 with draft null when none exists, plus currentSeq; ptone/scion#7116, ptone/scion#8470); 404 while the hub.artifacts_review_drafts experiment is off; requires review access (the readableArtifact and canWriteErr checks of artifact.version.create); the row is always keyed by the caller's own principal with no administrator, steward, owner or publisher override
- [artifact.review.draft.write](#artifactreviewdraftwrite) — Create, replace or delete the caller's own saved draft review of an artifact with optimistic rev concurrency (ptone/scion#7116, ptone/scion#8470); 404 while the hub.artifacts_review_drafts experiment is off; requires review access (the readableArtifact and canWriteErr checks of artifact.version.create); rate limited per principal (LimitDraftWrite) after authorization and before reading the request body; the row is always keyed by the caller's own principal with no override; a DELETE that deletes the caller's draft row writes a review_draft_deleted decision-log entry without content, while a DELETE when no draft exists writes none (both answer 204); draft saves never trigger review notifications
- [artifact.review.request.list](#artifactreviewrequestlist) — List review requests on an artifact (ptone/scion#9296, ptone/scion#9307); 404 while the hub.artifacts_review_requests experiment is off or when the caller cannot read the artifact; publishers receive every open request and up to 50 most recent closed ones (with reviewerCanReview and inDraft for open requests when drafts are enabled); other readable callers receive only requests addressed to themselves
- [artifact.review.request.create](#artifactreviewrequestcreate) — Request or remind a review of an artifact from one or more users (ptone/scion#9296, ptone/scion#9306, ptone/scion#9307, ptone/scion#5548); 404 while the hub.artifacts_review_requests experiment is off; requires readableArtifact, publish access (canPublish), credential permission artifact.request_review in the artifact's home scope, and either an interactive user session (403 interactive_session_required for non-interactive user credentials before charging the limiter) or an owning agent in its own home project (403 for non-owning agents or after a move); reviewers who already can review get access=existing, user requesters who may administer raise the reviewer's grant to review (access=raised), and owning agents write a role-gated bounded review grant for reviewers reading via a home-project role (access=bounded, at most 10 bounded grants per artifact); rate limited per requester (30/h users via LimitReviewRequest, 10/h agents via LimitReviewRequestAgent)
- [artifact.review.request.withdraw](#artifactreviewrequestwithdraw) — Withdraw an open review request on an artifact (ptone/scion#9296, ptone/scion#9307); 404 while the hub.artifacts_review_requests experiment is off, when the caller cannot read the artifact, or when the request does not exist; allowed for the request's requester when their credential permits artifact.request_review in the artifact's home scope (agents may withdraw only requests they made, subject to the same check), or for the artifact owner, admin grantee, or steward via adminAuthorityWith (which requires artifact.manage in the home scope); 409 request_closed if the request is no longer open; raised grants are left in place
- [artifact.review.request.dismiss](#artifactreviewrequestdismiss) — Dismiss the caller's own open review request on an artifact with an optional note (ptone/scion#9296, ptone/scion#9306); 404 while the hub.artifacts_review_requests experiment is off, when the caller's credential does not permit artifact.read in the artifact's home scope, or when no open request exists for the caller; session callers who lost read access via role or grant removal can still dismiss and receive only the request row; rate limited per user (LimitReviewRequestDismiss)
- [artifact.review.mentions.check](#artifactreviewmentionscheck) — Pre-submit @mention access and same-project grant-at-submit eligibility check for artifact reviews (ptone/scion#5114, ptone/scion#11659); 404 while both hub.artifacts_review_mentions and hub.artifacts_html_reviews are off, requires review write access on the artifact, rate limited per principal (LimitMentionsCheck)
- [artifact.app.find](#artifactappfind) — Discover readable current-version interactive HTML artifact apps by title/key, publisher agent name/slug, home project, optional latest ordering, or explicit browse=true (ptone/scion#12967); 404 while hub.artifacts_apps is off; each candidate passes artifact.read before matching or disclosure, so unauthorized apps are omitted without leaking existence, counts, or labels
- [project.artifactbuildpacks.manage](#projectartifactbuildpacksmanage) — List, validate, install, retire, and export project-private HTML artifact build-pack versions (ptone/scion#13231); 404 while hub.artifact_build_packs is off; requires interactive human session with live ProjectMembershipEvidence and project.manage (never project.update)
- [project.artifactbuildpacks.list](#projectartifactbuildpackslist) — List active Hub-wide and current-project HTML artifact build packs (ptone/scion#13231); 404 while hub.artifact_build_packs is off; accepts interactive human project members (ProjectMembershipEvidence + project.read) or project-bound agents (project:read + live delegation); refuses UAT, MCP OAuth, and broker credentials
- [project.artifactbuildpacks.read](#projectartifactbuildpacksread) — Download an active Hub-wide or current-project HTML artifact build-pack source archive (ptone/scion#13231); 404 while hub.artifact_build_packs is off or pack is retired/out-of-scope; accepts interactive human project members (ProjectMembershipEvidence + project.read) or project-bound agents (project:read + live delegation); refuses UAT, MCP OAuth, and broker credentials
- [artifact.app.load](#artifactappload) — Resolve an opted-in interactive HTML artifact app version and issue a short-lived signed adapter binding (ptone/scion#12159); 404 while hub.artifacts_apps is off or caller cannot read; requires authenticated local human project member with artifact.app.invoke and viewer-to-owner message permission
- [artifact.app.invoke](#artifactappinvoke) — Admit a viewer-private typed interactive app action request against the current ready app publication (ptone/scion#12159); 404 while hub.artifacts_apps is off; requires local human with artifact.app.invoke, valid signed binding, viewer-to-owner message permission, message policy pass, and running owning agent (503 agent_temporarily_unavailable without wake)
- [artifact.app.modify](#artifactappmodify) — Admit a trusted-chrome reserved in-app modification request ($scion_modify_app) against the current ready app publication; 404 while hub.artifacts_apps is off; requires local human with artifact.app.invoke, write (or admin) artifact grant, valid signed binding, viewer-to-owner message permission, message policy pass, and running owning agent
- [artifact.app.read](#artifactappread) — Read or long-poll a viewer's own private app requests, or allow the owning agent to fetch an active delivered request without viewer ID (ptone/scion#12159); 404 while hub.artifacts_apps is off or request belongs to another principal
- [artifact.app.respond](#artifactapprespond) — Submit a typed schema-validated result or bounded cannot_answer error for an active delivered interactive app request (ptone/scion#12159); 404 while hub.artifacts_apps is off; owning agent in original project with artifact.app.respond only
- [artifact.app.handlers](#artifactapphandlers) — Register, list (argvDigest only, never raw argv), clear, or self-test owner-private deterministic exec action handlers for an interactive artifact app (ptone/scion#12474, ptone/scion#12748); 404 while hub.artifacts_apps is off; owning agent in original project with artifact.app.publish and artifact.app.respond only
- [artifact.app.state.read](#artifactappstateread) — Read the current shared Hub-managed state snapshot for an opted-in interactive artifact app (ptone/scion#12473); 404 while hub.artifacts_apps is off; owning agent in original project with artifact.app.respond only (403 to humans, UATs, brokers, delegates, and sibling agents; 409 for viewer-scoped or non-stateful apps)
- [artifact.app.state.write](#artifactappstatewrite) — Write the shared Hub-managed schema-validated state snapshot for an opted-in interactive artifact app (ptone/scion#12473); 404 while hub.artifacts_apps is off; owning agent in original project with artifact.app.respond only (403 to humans, UATs, brokers, delegates, and sibling agents; 409 for viewer-scoped or non-stateful apps)
- [artifact.htmldiscussion.read](#artifacthtmldiscussionread) — Read HTML artifact interactive discussion threads, thread details, and comments by ID (ptone/scion#11659); 404 while hub.artifacts_html_reviews is off, non-project scoped, or caller cannot read
- [artifact.htmldiscussion.changes](#artifacthtmldiscussionchanges) — Authenticated SSE stream of HTML artifact discussion revision and publication invalidations (ptone/scion#11659); 404 while hub.artifacts_html_reviews is off or caller cannot read; capped at 6 concurrent streams per principal per replica with periodic reauthorization and SSEMaxConnectionAge
- [artifact.changes](#artifactchanges) — Authenticated SSE stream of versioned artifact currentSeq advancements (ptone/scion#12794); 404 while hub.artifacts_live_refresh is off or caller cannot read; shares the 6-stream-per-principal cap pool with artifact.htmldiscussion.changes, with periodic reauthorization, keepalive heartbeat, and SSEMaxConnectionAge
- [artifact.htmldiscussion.write](#artifacthtmldiscussionwrite) — Manage caller's own private pending HTML review comments and atomically submit them to the shared discussion (ptone/scion#11659); 404 while hub.artifacts_html_reviews is off or pending item belongs to another principal; requires review write access and rate limited per principal
- [artifact.htmldiscussion.presence](#artifacthtmldiscussionpresence) — Renew or remove the caller's own ephemeral HTML review tab presence lease (ptone/scion#11947); 404 while hub.artifacts_html_reviews is off or caller cannot read; requires interactive browser session (403 for agent tokens or PATs/UATs), sessionIDPattern tabID, and dedicated per-principal rate limit
- [artifact.version.upload](#artifactversionupload) — Upload one manifest file of a pending version; only the principal that started the version may upload to it
- [artifact.version.finalize](#artifactversionfinalize) — Finalize a pending version once every file has arrived, making it ready (and current unless a later one is); only the principal that started it may finalize it, and a review is checked against its base
- [artifact.version.view](#artifactversionview) — Get a view URL for a ready version whose entry is HTML: a capability, valid for a limited time, that serves only that version's files under /api/v1/artifacts/view/ in the sandboxed viewer (see the view exemption); the caller needs only the read check
- [artifact.version.read](#artifactversionread) — List an artifact's versions (ready ones, and discarded ones by number and reason) or read one ready version's metadata and file list
- [project.env.read](#projectenvread) — Read a project's environment variables (list or one key)
- [project.env.write](#projectenvwrite) — Set or delete a project environment variable
- [project.secret.read](#projectsecretread) — Read a project's secret metadata (list or one key)
- [project.secret.write](#projectsecretwrite) — Set, patch or delete a project secret
- [project.providers.list](#projectproviderslist) — List the runtime brokers that provide for a project
- [project.shareddir.read](#projectshareddirread) — List a project's shared directories and read their files and archives
- [project.shareddir.write](#projectshareddirwrite) — Create or delete a project shared directory, and upload, write or delete its files
- [project.injectedskills.read](#projectinjectedskillsread) — List the skills injected into a project's agents
- [project.injectedskills.write](#projectinjectedskillswrite) — Add, replace or remove skills injected into a project's agents
- [project.gcpsa.create](#projectgcpsacreate) — Register a project-scoped GCP service account. Project-route service account writes use project.manage
- [project.messagelogs.read](#projectmessagelogsread) — Read and stream a project's message log. A stream opened by a token ends once the token stops validating or loses project.read
- [project.metrics.read](#projectmetricsread) — Read a project's metrics summary, session metrics summary and metrics dashboard
- [project.usage.read](#projectusageread) — Read a project's Track 1 token usage summary and aggregate meter health (behind tokenomics.usage_ledger)
- [project.usage.budgets.read](#projectusagebudgetsread) — Read a project's raw-token budgets and current window state (behind tokenomics.usage_ledger and tokenomics.token_budgets)
- [project.usage.budgets.override](#projectusagebudgetsoverride) — Set or clear an admin override on a raw-token budget state row belonging to this project (either project scope or user_project scope for this project; behind tokenomics.usage_ledger and tokenomics.token_budgets)
- [project.prestarthooks.read](#projectprestarthooksread) — List or read a project's pre-start hooks
- [project.prestarthooks.write](#projectprestarthookswrite) — Create, update, delete or activate a project pre-start hook
- [project.settings.read](#projectsettingsread) — Read a project's settings and its resolved settings
- [project.settings.update](#projectsettingsupdate) — Replace a project's settings
- [project.messagingpolicy.read](#projectmessagingpolicyread) — Read a project's cross-project inbound messaging policy
- [project.messagingpolicy.update](#projectmessagingpolicyupdate) — Set a project's cross-project inbound messaging policy. The caller also must be an active direct project owner or a local unscoped hub admin
- [project.systemoneinstances.read](#projectsystemoneinstancesread) — Read a project's System One hub instance allowlist (ptone/scion#8045 D1; 404 while hub.system_one is off)
- [project.systemoneinstances.manage](#projectsystemoneinstancesmanage) — Set, add, or remove entries in a project's System One hub instance allowlist. Caller must hold project.manage_system_one_instances and be an active project owner, project admin, or local unscoped hub admin (ptone/scion#8045 D1; 404 while hub.system_one is off)
- [project.systemoneinstances.available](#projectsystemoneinstancesavailable) — Read-only discovery summary of Hub System One provider instances (name, adapter, model, enabled, question types, distribution completeness, native metrics, abstains; no secrets or endpoints) for callers who already pass project System One binding authorization (404 unless both hub.system_one and hub.message_policies are on)
- [project.systemone.evaluate](#projectsystemoneevaluate) — Run a standalone System One rule evaluation against an opted-in project's hub-credentialed provider instance (ptone/scion#10138; 404 unless both hub.system_one and hub.system_one_evaluate are on; project opt-in and caller-kind policy enforced on top of system_one.evaluate)
- [project.systemone.evaluationinstances.list](#projectsystemoneevaluationinstanceslist) — List credential-free capability summaries of System One provider instances enabled for standalone evaluation in an opted-in project (ptone/scion#10139; 404 unless both hub.system_one and hub.system_one_evaluate are on; same permission and opt-in/caller-kind policy as evaluate; zero provider calls and zero secret reads)
- [project.messagepolicy.read](#projectmessagepolicyread) — List or read a project's configured message policies and surface coverage declaration (ptone/scion#8047; 404 while hub.message_policies is off)
- [project.messagepolicy.create](#projectmessagepolicycreate) — Create a message policy on covered outbound surfaces in a project. The caller must also be an active project owner, project admin, or local unscoped hub admin (ptone/scion#8047; 404 while hub.message_policies is off)
- [project.messagepolicy.update](#projectmessagepolicyupdate) — Update a project message policy, bump its revision, and invalidate its compiled rule cache entry. The caller must also be an active project owner, project admin, or local unscoped hub admin (ptone/scion#8047; 404 while hub.message_policies is off)
- [project.messagepolicy.delete](#projectmessagepolicydelete) — Delete a project message policy and invalidate its compiled rule cache entry. The caller must also be an active project owner, project admin, or local unscoped hub admin (ptone/scion#8047; 404 while hub.message_policies is off)
- [project.messagepolicy.test](#projectmessagepolicytest) — Evaluate an inline or stored project message policy against sample send facts without persisting decisions or echoing message content. Accepts project.test_message_policies (or project.manage_message_policies for an active project owner, project admin, or local unscoped hub admin), or a same-project agent's own agent JWT carrying project:read. When any step uses the system_one dialect and no synthetic judgments are supplied, live System One evaluation additionally requires project.manage_message_policies held by an active project owner, project admin, or local unscoped hub admin (otherwise 403; callers without manage permission supply synthetic sample.step_judgments for dry-run testing), performs a live provider call (sending selected fields, potentially incurring provider cost, with no automatic replay or retry; requires project.secret_read for project-scoped secrets; rate-limited to 30/min per caller per project per replica, returning 429 rate_limited with Retry-After). CEL-only and synthetic-judgment tests are not rate-limited (ptone/scion#8047, ptone/scion#8048, ptone/scion#12076; 404 while hub.message_policies is off)
- [project.messagepolicy.decisions](#projectmessagepolicydecisions) — List content-free message policy evaluation decisions for a project or a single policy. The caller must also be an active project owner, project admin, or local unscoped hub admin (ptone/scion#8047; 404 while hub.message_policies is off)
- [project.template.set](#projecttemplateset) — Mark or unmark a project as a template. The caller needs project.update and project.clone on the project
- [template.project.import](#templateprojectimport) — Discover or import templates into a project
- [harnessconfig.project.import](#harnessconfigprojectimport) — Discover or import harness configs into a project
- [project.workspace.read](#projectworkspaceread) — Read a project's workspace: archive and file reads
- [project.workspace.write](#projectworkspacewrite) — Change a project's workspace: file upload, write and delete, and git pull
- [project.github.read](#projectgithubread) — Read a project's GitHub integration overview, status, permissions and git identity
- [trigger.github.options.read](#triggergithuboptionsread) — Read GitHub preset field options (labels, branches, or commands_in_use) for a project behind requireGitHubTriggers
- [project.github.installation.bind](#projectgithubinstallationbind) — Bind a GitHub App installation to a project (admin only: also requires hub.github_app.update)
- [project.github.write](#projectgithubwrite) — Change a project's GitHub installation, status check, GitHub permissions and git identity
- [project.jira.read](#projectjiraread) — Read a project's unified Jira Cloud link, bindings, sharing summary, and capability flags (agents may read; 404 when hub.jira_integration is off)
- [project.jira.bindings.write](#projectjirabindingswrite) — Bind or unbind a Jira Cloud project on a Scion project with access proof (project.update or hub.jira.update, interactive session only; 404 when hub.jira_integration is off)
- [project.jira.verify](#projectjiraverify) — Re-prove a Scion project's Jira project bindings with its assigned Atlassian service account (project.update or hub.jira.update, interactive session only; 404 when hub.jira_integration is off)
- [project.members.assignableroles](#projectmembersassignableroles) — List the roles the caller may assign in a project
- [project.triggersources.github.read](#projecttriggersourcesgithubread) — Read a project's GitHub trigger source settings, readiness, and repository routing status (redacted routing for non-user identities)
- [project.triggersources.github.update](#projecttriggersourcesgithubupdate) — Update a project's GitHub trigger source unmatched-command reply settings
- [project.triggersources.jira.read](#projecttriggersourcesjiraread) — Read a project's Jira trigger source settings (triggers_enabled and link presence); requires hub.jira_triggers, hub.jira_integration, and hub.triggers; refuses agent identities
- [project.triggersources.jira.update](#projecttriggersourcesjiraupdate) — Toggle triggers_enabled on a project's Jira link; requires hub.jira_triggers, hub.jira_integration, and hub.triggers; refuses agent identities
- [project.triggersources.chat.read](#projecttriggersourceschatread) — Read the project-level chat trigger source switch (group and direct flags) for a project (gated by hub.triggers and hub.chat_triggers)
- [trigger.chat.sources.update](#triggerchatsourcesupdate) — Replace the project-level chat trigger source flags (group and direct) for a project (gated by hub.triggers and hub.chat_triggers; direct=true requires hub.chat_triggers_direct; admin users holding trigger.chat_manage only; direct true->false atomically purges direct chat trigger events/fires)
- [trigger.chat.sources.delete](#triggerchatsourcesdelete) — Disable all project-level chat trigger sources (group=false, direct=false) for a project (gated by hub.triggers and hub.chat_triggers; admin users holding trigger.chat_manage only; purges direct chat trigger events/fires when direct was enabled)
- [agent.message.send](#agentmessagesend) — Send a message to an agent
- [inbox.summary.read](#inboxsummaryread) — Read the caller's aggregated inbox summary across categories (pending_secrets, waiting agents, artifact reviews, chat, decisions). Interactive web sessions and dev credentials receive the full view; user access tokens with inbox:read receive the token view (pending_secrets marked unavailable, excluded from total). Agents, visitors, federated users, and UATs without inbox:read get 403; unsupported methods get 405; 404 while web.inbox_dashboard is off
- [inbox.messages.stream](#inboxmessagesstream) — Stream best-effort inbox messages for the authenticated user across conversations over SSE (user.<id>.chat.message, user.<id>.chat.dm, user.<id>.message), carrying each message's per-conversation eventfeed cursor. Admits interactive sessions, dev credentials, user access tokens with inbox:read (each delivered message is additionally checked against the token's REST conversation read rules — agent:read for agent DMs, project:read for project topics, hub boundary for user-to-user DMs and projectless groups, project-boundary containment — every token strips session-only metadata, and streams terminate on token revocation or lost project membership), and project visitors while both federation.project_visitors and hub.mcp_server are enabled (delivering only messages in the visitor's own DMs with agents in projects where the visitor holds an active grant, and terminating on grant revocation or user suspension). Refuses agents, non-visitor federated users, and UATs without inbox:read with 403; unsupported methods get 405; 404 while hub.mcp_server is off
- [inbox.message.read](#inboxmessageread) — List and read the caller's own inbox messages. A project token lists only messages of its boundary project
- [inbox.message.delivery.read](#inboxmessagedeliveryread) — Read the body-free delivery status projection for a message by bare ID (sender, recipient, or conversation reader; experiment hub.message_delivery_status; returns 404 otherwise)
- [inbox.message.write](#inboxmessagewrite) — Mark the caller's own inbox messages read. Mark-all by a project token touches only messages of its boundary project
- [inbox.channels.list](#inboxchannelslist) — List the registered message channels: static capability metadata with no records
- [inbox.capabilities.read](#inboxcapabilitiesread) — Read the hub messaging capabilities: static capability metadata with no records
- [inbox.conversation.list](#inboxconversationlist) — List the caller's conversations. A group conversation is listed only while the caller can read it (project:read on its project, or the participant rule for a group with no project; a token is checked as its user); a participant row alone does not list it. A token lists only conversations inside its boundary, and a direct conversation with an agent only with agent:read on that agent; the project group union also needs project:read
- [inbox.conversation.create](#inboxconversationcreate) — Create a group conversation in a project. Order: project:read on the project, then (for a token) inbox:write for it, then for a user the create_group action of chat-space-access (project.chat_post on the account; 403 chat_post_denied with details.chat_action create_group and reason read_only without it), all before anything is minted. Agents are not decided by chat-space-access; their message-mode join check follows
- [project.conversation.read](#projectconversationread) — Read a group conversation, its messages and one message. Needs project:read on the conversation's project; a group with no project needs participation, and a token needs inbox:read on a hub boundary for it
- [inbox.conversation.direct.read](#inboxconversationdirectread) — Read a direct conversation, its messages and one message. A token needs inbox:read for the peer agent's project and agent:read on the peer agent; a direct conversation between users needs a hub boundary
- [inbox.conversation.message.attachment.download](#inboxconversationmessageattachmentdownload) — Download an artifact-backed attachment of a conversation message. Authorizes the message read identically to conversation message get (DM canonical key + cross-project read gate, or group project membership, plus scoped-UAT inbox:read boundary), then checks MayReadAttachments without requiring project:artifact:read; missing or refused attachments answer 404
- [inbox.conversation.defaultagent.set](#inboxconversationdefaultagentset) — Set the default agent of a group conversation. Needs project:read on the conversation's project; a token also needs inbox:write for it. A user on a project conversation then needs the set_default_agent action of chat-thread-access (project.chat_post on the account; 403 chat_post_denied with details.chat_action set_default_agent and reason read_only without it), decided before the body is read; agents and groups with no project are not decided by it
- [inbox.conversation.participant.add](#inboxconversationparticipantadd) — Add a participant to a group conversation. Every caller needs project:read on the conversation's project; an added agent must be in that project and an added user must be a member of it; a token also needs inbox:write for it. A caller who is not a participant or cannot read the group gets the unknown-conversation answer, and an agent of another project the unknown-agent answer. A user on a project conversation then needs the add_participant action of chat-thread-access (project.chat_post on the account; 403 chat_post_denied with details.chat_action add_participant and reason read_only without it), decided before the body is read; agents and groups with no project are not decided by it
- [inbox.conversation.participant.remove](#inboxconversationparticipantremove) — Remove an agent participant from a group conversation. Human callers only (session or scoped UAT with inbox:write); agents are refused with 403. Caller must be an active participant and hold project:read on the conversation's project (otherwise 404 Conversation), plus the remove_participant action of chat-thread-access (project.chat_post on the account; 403 chat_post_denied with details.chat_action remove_participant and reason read_only without it). Target validation runs only after conversation authz; only principalKind "agent" is allowed (400 otherwise), and unknown, cross-project, or non-participating targets all answer 404 participant not found. Clears default_agent if the removed agent was the group's default agent
- [inbox.conversation.leave](#inboxconversationleave) — Leave a conversation the caller takes part in. A token needs inbox:write for the conversation
- [inbox.conversation.delete](#inboxconversationdelete) — Soft-delete a native DM (both participants) or project group thread (delegating to DeleteTopic with last-active-thread protection) behind hub.conversation_lifecycle. Human callers only (session or scoped UAT with inbox:write, plus agent:read on the DM peer or project.chat_post on a group); agents are refused with 403 and invisible conversations get 404
- [inbox.conversation.archive](#inboxconversationarchive) — Archive or unarchive a native DM or project group thread behind hub.conversation_lifecycle (idempotent; enforces last-active-thread protection on group archive). Human callers (session or scoped UAT with inbox:write, plus agent:read on the DM peer or project.chat_post on a group) may archive or unarchive their DMs and project group threads; agent callers (agent JWT) are admitted only for same-project non-#general native group threads they created (created_by_kind == agent and created_by == agent.ID) where they remain an active participant. Other agent requests (DMs, #general, other creators' or unknown-creator threads, threads the agent left) are refused with 403 and invisible or cross-project conversations get 404
- [inbox.conversation.bulk](#inboxconversationbulk) — Preview (default dryRun=true) or execute bulk archive or soft-delete of inactive native DMs or project group threads behind hub.conversation_lifecycle. Human callers only (session or scoped UAT with inbox:write; group kinds also require project:read, project-scoped inbox:write, and project.chat_post). Never acts outside the caller's DMs or the named project, re-checks inactivity inside each item's transaction, and enforces last-active-thread protection per group item
- [inbox.conversation.resolve](#inboxconversationresolve) — Resolve a conversation reference. A group reference needs project:read on its project and an agent reference needs agent:read on the agent, for every user caller; a token also needs inbox:read for the result
- [project.threadgroup.list](#projectthreadgrouplist) — List a project's chat thread groups. Needs project:read on the project; an agent must belong to it
- [project.threadgroup.read](#projectthreadgroupread) — Read a chat thread group. Needs project:read on the group's project; an agent must belong to it
- [inbox.threadgroup.create](#inboxthreadgroupcreate) — Create a chat thread group in a project. Needs project:read on the project (an agent must belong to it); a token also needs inbox:write for it
- [inbox.threadgroup.update](#inboxthreadgroupupdate) — Rename a chat thread group, or add or remove one of its threads. Needs project:read on the group's project (an agent must belong to it); a token also needs inbox:write for it. An added thread must be a live group conversation of the same project
- [inbox.threadgroup.delete](#inboxthreadgroupdelete) — Delete a chat thread group; its threads become ungrouped. Users only (an agent gets 403). Needs project:read on the group's project; a token also needs inbox:write for it
- [agent.message.target.resolve](#agentmessagetargetresolve) — Resolve a messaging target in another project through the agent message authorization. Only a target the caller may message is answered; any other target gets the unknown-target answer
- [inbox.notification.read](#inboxnotificationread) — List the caller's notifications. A token lists only rows inside its boundary; with agentId, rows addressed to the agent subscriber need agent:read on that agent, for every user caller
- [inbox.notification.ack](#inboxnotificationack) — Acknowledge the caller's notifications. Ack-all by a project token touches only rows of its boundary project
- [inbox.notification.subscription.create](#inboxnotificationsubscriptioncreate) — Create notification subscriptions. A user caller needs project:read on the project and agent:read on a watched agent; a token also needs inbox:write for the project
- [inbox.notification.subscription.read](#inboxnotificationsubscriptionread) — List the caller's notification subscriptions. A token lists only rows inside its boundary
- [inbox.notification.subscription.write](#inboxnotificationsubscriptionwrite) — Update and delete the caller's notification subscriptions. A token changes only rows inside its boundary
- [inbox.notification.template.create](#inboxnotificationtemplatecreate) — Create a subscription template. A template filed under a project needs project:read on it; a token also needs inbox:write for it
- [inbox.notification.template.read](#inboxnotificationtemplateread) — List subscription templates: only templates of projects the caller may read, and for a token only templates inside its boundary
- [inbox.notification.template.delete](#inboxnotificationtemplatedelete) — Delete a subscription template the caller created. A token needs inbox:write for the template's project
- [project.conversation.gcsobject.read](#projectconversationgcsobjectread) — Fetch a gs:// object named in a message of a project group conversation, through the sending agent's assigned service account. Needs project:read on the conversation's project; a token needs it inside its boundary
- [web.events.stream](#webeventsstream) — Stream hub events to the web client. The web server admits only a signed-in web session; a token never opens the stream
- [delegate.get](#delegateget) — Get or lazily provision the caller's own stable personal live-agent delegate principal (behind hub.voice_mode)
- [delegate.message.send](#delegatemessagesend) — Send an outbound message from the caller's personal live-agent delegate to an authorized project agent via live AuthorizeUserToAgent (behind hub.voice_mode)
- [delegate.replies.list](#delegatereplieslist) — List pending containerless replies for the caller's personal delegate, rechecking live owner standing and target access per reply (behind hub.voice_mode)
- [delegate.replies.ack](#delegaterepliesack) — Mark a pending containerless delegate reply as presented or acknowledged after rechecking ownership and live target access (behind hub.voice_mode)
- [delegate.replies.bulkdismiss](#delegaterepliesbulkdismiss) — Bulk-dismiss snapshot-scoped or explicit pending containerless delegate replies for the caller without overwriting completed replies or later arrivals (behind hub.voice_mode)
- [delegate.interactions.list](#delegateinteractionslist) — List bounded 7-day read-only reload history (accepted dispatches without outbound body and explicitly completed replies) for the caller's personal delegate, rechecking live owner standing and target access per item (behind hub.voice_mode)
- [delegate.interactions.clearplayed](#delegateinteractionsclearplayed) — Hide previously played containerless delegate replies from Voice history without deleting messages or completion records (behind hub.voice_mode)
- [delegate.sources.get](#delegatesourcesget) — Reopen a single authorized delegate reply or outbound message source with verbatim body after live owner standing, ownership, and target-agent authorization recheck (behind hub.voice_mode)
- [chat.prefs.read](#chatprefsread) — Read the caller's visibility preference for an agent's chat thread. Needs agent:read on the agent; a token also needs inbox:read for the agent's project
- [chat.prefs.update](#chatprefsupdate) — Write the caller's visibility preference for an agent's chat thread. Needs agent:read on the agent; a token also needs inbox:write for the agent's project
- [chat.space.list](#chatspacelist) — List the chat spaces: the projects the caller can read. A project token lists only its boundary project; the caller's rail preferences need inbox:read on a hub boundary
- [chat.unreadcount.read](#chatunreadcountread) — Count the caller's conversations with unread messages. A token needs inbox:read; threads count only in projects it can read and DMs only where the DM rule passes
- [chat.thread.list](#chatthreadlist) — List the threads of a chat space. Needs project:read on the space's project; each thread carries _capabilities, what the caller may do in it (chat-thread-access)
- [chat.thread.create](#chatthreadcreate) — Create a thread in a chat space. Order: project:read on the space's project, then (for a token) inbox:write for it (plain 403), then, before the body is validated and before any write, a default agent on create needs the set_default_agent action of chat-thread-access and the thread needs the create_thread action of chat-space-access (both project.chat_post on the account; 403 chat_post_denied with details.chat_action and reason read_only without it)
- [chat.space.members.read](#chatspacemembersread) — List the members of a chat space. Needs project:read on the space's project; agent rows also need the agent list scope
- [chat.space.markread](#chatspacemarkread) — Mark every thread of a chat space read for the caller. Needs project:read on the space's project; a token also needs inbox:write for it
- [chat.space.emoji.update](#chatspaceemojiupdate) — Set or clear the emoji of a chat space. Needs project:update on the space's project
- [chat.topic.read](#chattopicread) — Read a chat thread. Needs project:read on the thread's project
- [chat.topic.update](#chattopicupdate) — Rename a chat thread or set its default agent. Needs project:read on the thread's project; a token also needs inbox:write for it. Then chat-thread-access decides, before the body is validated: a name needs the rename action and a default agent the set_default_agent action (project.chat_post on the account); a reader without them gets 403 chat_post_denied with details.chat_action and reason read_only, and nothing changes
- [chat.topic.delete](#chattopicdelete) — Delete a chat thread via the shared conversationLifecycle service (soft delete; the last active thread of a space stays). Ungated by hub.conversation_lifecycle (archived-aware last-thread rule applies when enabled). Needs project:read on the thread's project; a token also needs inbox:write for it. Then the delete action of chat-thread-access (project.chat_post on the account); a reader without it gets 403 chat_post_denied with details.chat_action delete and reason read_only, and the thread stays
- [chat.conversation.history.topic](#chatconversationhistorytopic) — Read the messages of a chat thread. Decided by chat-thread-access: needs project:read on the thread's project (a caller without it gets the missing-thread answer). _capabilities lists what the caller may do in the thread (post needs project.chat_post on the account, and for a token inbox:write for the project), with reason read_only or token_scope when post is missing; canPost is its post action
- [chat.conversation.history.dm](#chatconversationhistorydm) — Read the messages of one of the caller's DMs. A token needs inbox:read: a DM with an agent needs the agent's project inside its boundary and agent:read on the agent; a DM between users needs a hub boundary
- [chat.conversation.send.topic](#chatconversationsendtopic) — Post a message to a chat thread. Decided by chat-thread-access: needs project:read and project.chat_post on the thread's project; a caller without project:read gets the missing-thread answer, and one that reads the thread but may not post gets 403 chat_post_denied with details.reason read_only (no project.chat_post) or token_scope (a token without inbox:write for the project). project.chat_post is checked on a token holder's account, and the project:chat_post selector is not needed (it only lets a token delegate roles that include project.chat_post). Agent recipients need agent:message
- [chat.conversation.send.dmagent](#chatconversationsenddmagent) — Post a message to one of the caller's DMs with an agent. Needs agent:message on the agent; a token also needs inbox:write for the agent's project
- [chat.conversation.send.dmuser](#chatconversationsenddmuser) — Post a message to one of the caller's DMs with another user. Every caller needs read access to the peer user record; a token also needs inbox:write on a hub boundary
- [chat.message.edit](#chatmessageedit) — Edit one of the caller's chat messages. Only the author edits, and only before an agent replies. A token needs inbox:write, and the message's conversation is re-checked for it first: for a thread, project:read and inbox:write for the thread's project, with a plain 403 when either is missing or the thread is missing or deleted; for a DM, the DM rule. A thread message is then decided by chat-thread-access: project:read on the thread's project now (a session sender who lost it, or a session's message of a deleted thread or of a key that is no thread, gets the missing-thread answer, 404), then the edit_own action (project.chat_post on the account; 403 chat_post_denied with details.chat_action edit_own and reason read_only without it). A DM message is not decided by it
- [chat.message.delete](#chatmessagedelete) — Delete one of the caller's chat messages (soft delete). Only the author deletes, and only before an agent replies. A token needs inbox:write, and the message's conversation is re-checked for it first: for a thread, project:read and inbox:write for the thread's project, with a plain 403 when either is missing or the thread is missing or deleted; for a DM, the DM rule. A thread message is then decided by chat-thread-access: project:read on the thread's project now (a session sender who lost it, or a session's message of a deleted thread or of a key that is no thread, gets the missing-thread answer, 404), then the delete_own action, which every reader of the thread holds. A DM message is not decided by it
- [chat.conversation.readstate.topic](#chatconversationreadstatetopic) — Read the caller's read state on a chat thread. Needs project:read on the thread's project
- [chat.conversation.readstate.dm](#chatconversationreadstatedm) — Read the caller's read state on one of its DMs. A token needs inbox:read under the DM rule
- [chat.conversation.markread.topic](#chatconversationmarkreadtopic) — Move the caller's read marker on a chat thread. Needs project:read on the thread's project; a token also needs inbox:write for it
- [chat.conversation.markread.dm](#chatconversationmarkreaddm) — Move the caller's read marker on one of the caller's DMs. A token needs inbox:write under the DM rule
- [chat.conversation.markunread.topic](#chatconversationmarkunreadtopic) — Mark unread for the caller a chat thread. Needs project:read on the thread's project; a token also needs inbox:write for it
- [chat.conversation.markunread.dm](#chatconversationmarkunreaddm) — Mark unread for the caller one of the caller's DMs. A token needs inbox:write under the DM rule
- [chat.conversation.mute.topic](#chatconversationmutetopic) — Mute or unmute for the caller a chat thread. Needs project:read on the thread's project; a token also needs inbox:write for it
- [chat.conversation.mute.dm](#chatconversationmutedm) — Mute or unmute for the caller one of the caller's DMs. A token needs inbox:write under the DM rule
- [chat.conversation.pin.topic](#chatconversationpintopic) — Pin or unpin for the caller a chat thread. Needs project:read on the thread's project; a token also needs inbox:write for it
- [chat.conversation.pin.dm](#chatconversationpindm) — Pin or unpin for the caller one of the caller's DMs. A token needs inbox:write under the DM rule
- [chat.conversation.typing.topic](#chatconversationtypingtopic) — Publish the caller's typing indicator on a chat thread. Needs project:read on the thread's project; a token also needs inbox:write for it
- [chat.conversation.typing.dm](#chatconversationtypingdm) — Publish the caller's typing indicator on one of the caller's DMs. A token needs inbox:write under the DM rule
- [chat.conversation.interagent.read](#chatconversationinteragentread) — Read the messages an agent in one of the caller's DMs exchanged with other agents. Needs DM participation and agent:attach on the agent
- [chat.dm.list](#chatdmlist) — List the caller's DMs. A token needs inbox:read and lists only the DMs the DM rule lets it read
- [chat.userprefs.read](#chatuserprefsread) — Read the caller's chat rail preferences, a project-less record. A token needs inbox:read on a hub boundary
- [chat.userprefs.update](#chatuserprefsupdate) — Write the caller's chat rail preferences, a project-less record. A federated caller is refused. A token needs inbox:write on a hub boundary
- [chat.presence.update](#chatpresenceupdate) — Publish the caller's presence. It fans out only on the named projects the caller can read (project:read), each once, at most 1000; the others are left out. A federated caller is refused. A token also needs inbox:write
- [presence.update](#presenceupdate) — Upsert the caller's coarse Scion-wide user presence lease (active/away) for a browser clientId (behind hub.user_presence). Session-only human writer; federated, agent, broker, delegated, and non-active users are refused
- [presence.offline](#presenceoffline) — Clear one clientId presence lease for the authenticated interactive session user on last-tab unload (behind hub.user_presence)
- [project.presence.read](#projectpresenceread) — Read coarse active/away presence states for eligible active members of one project (behind hub.user_presence). Human callers require an interactive session plus project:read; project-scoped agents read their home project's shared_projects members only
- [chat.search.topic](#chatsearchtopic) — Search the messages of one chat thread. Needs project:read on the thread's project
- [chat.search.project](#chatsearchproject) — Search the messages of one project's chat. Needs project:read on the project; a token keeps a DM row only when the DM rule lets it read the DM under inbox:read
- [chat.search.unscoped](#chatsearchunscoped) — Search the messages of every project the caller can read. A project token searches only its boundary project; a token keeps a DM row only when the DM rule lets it read the DM under inbox:read
- [chat.search.dm](#chatsearchdm) — Search the messages of one of the caller's DMs. A token needs inbox:read under the DM rule
- [chat.star.add](#chatstaradd) — Star a message for the caller (private). The message must be a live message of the conversation named in the body. A thread needs project:read on its project; a DM needs the caller in a user slot of its key. A token also needs inbox:write: a thread's project, or an agent DM's peer agent project with agent:read on the agent, inside its boundary; a DM between users needs a hub boundary
- [chat.star.read](#chatstarread) — Read the current detail of one of the caller's stars. Needs read access to the star's conversation now (project:read for a thread; the caller in a user slot of a DM key); a token also needs inbox:read under the same rule (a thread's or agent DM's project inside its boundary, agent:read on a DM's agent; a hub boundary for a DM between users)
- [chat.star.state](#chatstarstate) — Report which of up to 200 messages the caller starred, keeping only live messages in conversations the caller can read now (threads by project:read, DMs by participation); a token keeps only conversations it may read under inbox:read (a thread's or agent DM's project inside its boundary; a hub boundary for a DM between users)
- [chat.star.list](#chatstarlist) — List the caller's stars in one conversation (a thread or a DM), newest first, with a sealed cursor. Needs read access to it (project:read for a thread; the caller in a user slot of a DM key); a token also needs inbox:read under the same rule (a thread's or agent DM's project inside its boundary, agent:read on a DM's agent; a hub boundary for a DM between users)
- [chat.star.conversations](#chatstarconversations) — List the conversations in which the caller has at least one live star (the Starred rail): one row per conversation with its current name, activity and project, no excerpt or count, sorted by activity or name, with a sealed cursor. Each conversation is kept only while the caller can read it now (project:read for a thread; the caller in a user slot of a DM key); a token keeps only conversations it may read under inbox:read (a thread's or agent DM's project inside its boundary, agent:read on a DM's agent; a hub boundary for a DM between users). An optional projectId must be a project the caller can read
- [chat.conversation.history.starred](#chatconversationhistorystarred) — Read only the caller's starred messages of one conversation (?starred=true), in history order with a sealed cursor bound to the conversation, the caller and the filter. Needs the conversation's normal read access (project:read on a thread's project, participation in a DM) and inbox:read: a token needs inbox:read for the thread's or peer agent's project, or a hub boundary for a DM between users. An around target must itself be starred
- [chat.star.remove](#chatstarremove) — Remove the caller's own star of a message; always 204. No message or conversation lookup; a project token removes only a star whose stored project is inside its boundary
- [chat.reaction.add](#chatreactionadd) — Add a curated emoji reaction to a live message in a native conversation (behind web.chat_reactions). Users need read access (project:read on a thread's project, canonical DM key participation plus DM peer standing check on a DM) and ChatActionReact (project.chat_post on a thread), plus inbox:write for a scoped UAT; agents are authorized by agentThreadPostPolicy on threads and canonical DM participation plus DM peer standing check and cross-project read gate on DMs
- [chat.reaction.remove](#chatreactionremove) — Remove the caller's own emoji reaction from a live message in a native conversation (behind web.chat_reactions). Users need read access (project:read on a thread's project, canonical DM key participation plus DM peer standing check on a DM) and ChatActionReact (project.chat_post on a thread), plus inbox:write for a scoped UAT; agents are authorized by agentThreadPostPolicy on threads and canonical DM participation plus DM peer standing check and cross-project read gate on DMs
- [chat.reaction.list.group](#chatreactionlistgroup) — List all emoji reactions and every reacting actor (with reactedAt) on a message in a group or thread conversation (behind web.chat_reactions). Authorized identically to reading the target message via authorizeConversationMessageRead: needs project:read on the conversation's project (a projectless group needs participation, and a token needs inbox:read on a hub boundary)
- [chat.reaction.list.direct](#chatreactionlistdirect) — List all emoji reactions and every reacting actor (with reactedAt) on a message in a direct conversation (behind web.chat_reactions). Authorized identically to reading the target message via authorizeConversationMessageRead: needs participation; a token needs inbox:read for the peer agent's project and agent:read on the peer agent (a direct conversation between users needs inbox:read on a hub boundary)
- [chat.attachment.upload.project](#chatattachmentuploadproject) — Upload chat attachments to a space (single-request multipart or resumable chunked session behind hub.large_uploads). Needs project:read on the space's project, a token also inbox:write for it, and then the post action of chat-thread-access (project.chat_post on the account; 403 chat_post_denied without it)
- [chat.attachment.upload.noproject](#chatattachmentuploadnoproject) — Upload project-less chat attachments (single-request multipart or resumable chunked session behind hub.large_uploads), reachable only through the messages that reference them. A federated caller is refused. A token needs inbox:write on a hub boundary
- [chat.attachment.upload.agent](#chatattachmentuploadagent) — Upload attachments as the calling agent, stored as artifacts in the agent's own upload scope (ptone/scion#4596). The agent must be in good standing (agentMaySend); the upload is readable only by the agent until a send binds it
- [chat.attachment.probe](#chatattachmentprobe) — Answer where the caller's attachment uploads go (artifact or legacy) and the delivery budget (ptone/scion#4596). Reads and writes nothing
- [chat.attachment.download.project](#chatattachmentdownloadproject) — Download a chat attachment of a project. Needs project:read on the project; a session also reads its own uploads and files attached to messages it can read
- [chat.conversation.promote](#chatconversationpromote) — Promote one of the caller's DMs with an agent into a thread of the agent's space. Needs DM participation, project:read on the agent's project, and the create_thread action of chat-space-access (project.chat_post; 403 chat_post_denied without it); a token also needs inbox:write under the DM rule, and project.chat_post is checked on its holder's account (the project:chat_post selector is not needed)
- [chat.decision.read](#chatdecisionread) — Read one version of a decision prompt decision. Needs read access to the prompt's conversation (stored chat_key, falling back to messages.thread_id: project:read for a thread; the caller in a user slot of a DM key), surviving chat retention purge of the prompt message. Agents, visitors and tokens get 403; a missing or unreadable decision is 404. 404 while web.decisions is off
- [chat.decision.answer](#chatdecisionanswer) — Answer a decision prompt decision by choice id (the label is copied from the stored row) with optional surface (native, decisions_page or inbox). Needs the right to send in the prompt's conversation (stored chat_key, falling back to messages.thread_id: project:read and project.chat_post for a thread; for a DM, only the user in its key), surviving chat retention purge of the prompt message. Agents, visitors and tokens get 403, and so does a user other than the one an agent-interpreted answer records, or a user the asking agent takes no messages from (MESSAGE_DENIED, the chat send's check; a confirm is not delivered, so it is not checked). A replaced version or an answered one is 409, as is an idempotency key reused for another answer; the first answer wins. Records the answer and a decision-response message, delivers it to the asking agent and publishes decision.updated. 404 while web.decisions is off
- [chat.decisionprompt.answer](#chatdecisionpromptanswer) — Answer every actionable decision of a decision prompt with two or more decisions as one set, by choice id (labels are copied from the stored rows) with optional surface (native, decisions_page or inbox). Needs the right to send in the prompt's conversation (stored chat_key, falling back to messages.thread_id: project:read and project.chat_post for a thread; for a DM, only the user in its key), surviving chat retention purge of the prompt message. Agents and visitors get 403, tokens and other non-session credentials the session-only 403, and a user the asking agent takes no messages from 403 MESSAGE_DENIED (an all-confirm set is not delivered, so it is not checked). A missing or unreadable prompt is 404; a malformed set is 400; a set that does not equal the actionable set is 409 answer_set_changed with fresh views and a reason per row, and stores nothing; an idempotency key reused for other answers is 422. Records one answer per row with a shared batch id and one decision-response message in one transaction, delivers it to the asking agent and publishes decision.updated per row. 404 while web.decisions is off
- [chat.secretrequest.read](#chatsecretrequestread) — Read a secret-request card (metadata and per-key status, never secret values) plus canRespond and reason. Requires a signed-in user session, recipient membership on the prompt's conversation, and agent.read on the requesting agent. 404 while hub.agent_secrets is off
- [chat.usersecretrequests.list](#chatusersecretrequestslist) — List open or resolved secret-request cards across the caller's member projects and DMs, with unfiltered open/answerable counts, filtered counts, agent/project facets, sort=recent|project, and cursor pagination. Requires an interactive human session (agents, visitors and UATs get 403); each row requires recipient membership and agent.read on the requesting agent; answerable counts additionally require answering recipient membership and agent.attach. Unsupported methods get 405; 404 while hub.agent_secrets is off
- [chat.usercommandrequests.list](#chatusercommandrequestslist) — List open or resolved command-request cards where the caller is the named approver (excluding self-run markdown_block rows), with unfiltered open/answerable counts, filtered counts, agent/project facets, sort=recent|project, and cursor pagination. Requires an interactive human session (agents, visitors, federated callers and UATs get 403); each row requires command-request recipient eligibility matching GET /api/v1/command-requests/{id}. Unsupported methods get 405; 404 while hub.command_requests is off
- [chat.commandrequest.read](#chatcommandrequestread) — Read a command-request row and its run view (never output), plus the approver's resolved execution container state for the named approver only. Requires an interactive human session and card recipient membership. 404 while hub.command_requests is off
- [chat.commandrequest.approve](#chatcommandrequestapprove) — Approve a pending command request matching command_sha256, atomically transitioning pending -> approved and inserting a single queued command_runs row for the approver's execution container. Requires an interactive human session, same-origin CSRF check on cookie sessions, recipient membership, named approver match, and an eligible non-stopped execution container. 404 while hub.command_requests is off
- [chat.commandrequest.output](#chatcommandrequestoutput) — Read the captured output tail of an approved command run. Requires an interactive human session, caller == run.approver_user_id, and live agent.attach on exec_agent_id (fails closed if deleted). Sets Cache-Control: no-store and bypasses response compression. 404 while hub.command_requests is off
- [chat.commandrequest.frommessage](#chatcommandrequestfrommessage) — Create and approve a version-1 command request from a verbatim fenced shell block in an agent-authored chat message, inserting both the approved command_requests row (surface=markdown_block) and the single queued command_runs row in one insert-only transaction. Requires an interactive human session, same-origin CSRF check on cookie sessions, single-addressed-human recipient match, message age < 24 h, verbatim-fence and canonical-hash match, and an eligible non-stopped execution container. 404 while hub.command_requests is off
- [chat.commandrequest.dismiss](#chatcommandrequestdismiss) — Dismiss a pending command request with an optional reason (<=500 runes), atomically transitioning pending -> dismissed, notifying the requesting agent via a command-response message, and emitting a dismissed audit event. Requires an interactive human session, same-origin CSRF check on cookie sessions, recipient membership, and named approver match. 404 while hub.command_requests is off
- [chat.secretrequest.fulfill](#chatsecretrequestfulfill) — Fulfill all pending keys of a secret-request card, storing each value at agent scope in the secret backend, notifying the requesting agent via a secret-response message, and emitting fulfilled audit events (never values). Requires a signed-in user session, same-origin browser check, recipient membership, and agent.attach on the requesting agent. 404 while hub.agent_secrets is off
- [chat.secretrequest.dismiss](#chatsecretrequestdismiss) — Dismiss all or a subset of pending keys on a secret-request card with an optional reason, notifying the requesting agent via a secret-response message and emitting dismissed audit events. Requires a signed-in user session, same-origin browser check, recipient membership, and agent.attach on the requesting agent. 404 while hub.agent_secrets is off
- [chat.decisionprompt.dismiss](#chatdecisionpromptdismiss) — Dismiss open decisions of a decision prompt without answering, once the version is at least 5 minutes old, with an optional plain-text reason (up to 500 characters) and surface (native, decisions_page or inbox). Needs the right to send in the prompt's conversation (stored chat_key, falling back to messages.thread_id: project:read and project.chat_post for a thread; for a DM, only the user in its key; a UAT also needs inbox:write and the prompt's project inside its boundary), surviving chat retention purge of the prompt message. Agents get 403 users_only, visitors and non-session/non-UAT credentials get 403, and a user a live asking agent takes no messages from gets 403 MESSAGE_DENIED. A missing or unreadable prompt is 404; a too-recent version is 409 too_recent with details.availableAt; an already-settled prompt is 409 dismiss_changed (with details.availableAt when a listed row is too recent). Records one outcome=dismiss ($dismissed) answer row per dismissed decision with a shared batch id and one decision-response message in one transaction, delivers it to a live asking agent, and reports deliveryStatus: delivered, held (for the agent's next session), gone (stored without failure, not sent), unreachable (a suspended or stopped asker: stored failed, not sent), failed, or none when nothing new was dismissed; and publishes decision.updated per row. 404 while web.decisions is off
- [chat.projectdecisions.list](#chatprojectdecisionslist) — List pending decision prompts or the append-only recorded answer log for a project, with live waitingOnYou and waitingOnOthers counts and filter facets. Needs project:read on the project, then scopes every prompt, log entry, count, and facet to conversations the caller can read (project topics plus the caller's own canonical DMs with project agents; a UAT token includes DMs only with inbox:read). Agents, visitors and non-session/non-UAT credentials get 403; unsupported methods get 405; 404 while web.decisions is off
- [chat.projectdecisions.suggestions](#chatprojectdecisionssuggestions) — Search uncapped decision filter value suggestions (agent, conversation, or by) for a project. Needs project:read on the project, then scopes every candidate to conversations the caller can read (project topics plus the caller's own canonical DMs with project agents; a UAT token includes DMs only with inbox:read). Agents, visitors and non-session/non-UAT credentials get 403; unsupported methods get 405; 404 while web.decisions is off
- [chat.userdecisions.list](#chatuserdecisionslist) — List pending decision prompts or recorded decision answers across every project the caller is a member of and can read, with live waitingOnYou and waitingOnOthers counts, sort=project|recent, optional project narrowing, and filter facets (capped at 200 readable member projects with truncatedProjects). Filters candidate member projects by project:read (a project-bounded UAT sees only its boundary project; a UAT without project:read gets 200 with empty results), then scopes every prompt, log entry, group, count, and facet to conversations the caller can read (project topics plus the caller's own canonical DMs with project agents; a UAT includes DMs only with inbox:read). Non-member projects and project-visitor bindings are excluded even for hub admins. Agents, visitors and non-session/non-UAT credentials get 403; unsupported methods get 405; 404 while web.decisions is off
- [chat.userdecisions.suggestions](#chatuserdecisionssuggestions) — Search uncapped decision filter value suggestions (agent, conversation, or by) across every project the caller is a member of and can read (capped at 200 readable member projects). Filters candidate member projects by project:read (a project-bounded UAT sees only its boundary project; a UAT without project:read gets 200 with empty values), then scopes every candidate to conversations the caller can read (project topics plus the caller's own canonical DMs with project agents; a UAT includes DMs only with inbox:read). Agents, visitors and non-session/non-UAT credentials get 403; unsupported methods get 405; 404 while web.decisions is off
- [chat.conversation.decisions.topic](#chatconversationdecisionstopic) — List open decision prompts in one chat thread with per-viewer prompt counts (oldest first, capped at 100). Needs project:read on the thread's project (a caller without it gets the missing-thread 404); a token also needs inbox:read for the project. Agents and visitors get 403; unsupported methods get 405; unknown query parameters get 400; 404 while web.decisions is off
- [chat.conversation.decisions.dm](#chatconversationdecisionsdm) — List open decision prompts in one of the caller's DMs with per-viewer prompt counts (oldest first, capped at 100; user-to-user DMs return an empty list). Needs DM participation; a token also needs inbox:read and agent:read on the peer agent under the DM rule. Agents and visitors get 403; unsupported methods get 405; unknown query parameters get 400; 404 while web.decisions is off
- [chat.scheduled.list](#chatscheduledlist) — List the caller's own pending, sending and failed scheduled messages in a chat topic or DM. Requires an interactive, unscoped user session (scheduledSendCaller refuses tokens, federated identities, broker-delegated users and agents with 403), plus read access to the topic or DM participation
- [chat.scheduled.create](#chatscheduledcreate) — Schedule a chat message to be sent later as the caller in a topic or DM. Requires an interactive, unscoped user session (scheduledSendCaller refuses tokens, federated identities, broker-delegated users and agents with 403), the same conversation send access as a live send (authorizeChatSend), and counts against the sender's chat send allowance and active scheduled-message cap
- [chat.scheduled.cancel](#chatscheduledcancel) — Cancel one of the caller's own pending scheduled chat messages in a conversation. Requires an interactive, unscoped user session (scheduledSendCaller); only the sender's own pending row can be cancelled (409 if already claimed or sent)
- [chat.scheduled.sendnow](#chatscheduledsendnow) — Requeue one of the caller's own missed, interrupted or wake-failed scheduled chat messages for immediate delivery. Requires an interactive, unscoped user session (scheduledSendCaller), conversation send access (authorizeChatSend), and the sender's chat send allowance
- [chat.scheduled.dismiss](#chatscheduleddismiss) — Dismiss one of the caller's own failed scheduled chat messages from the conversation. Requires an interactive, unscoped user session (scheduledSendCaller); only the sender's own row can be dismissed
- [role.definition.create](#roledefinitioncreate) — Create a custom role definition (create, import, duplicate). A token needs role:create and role:read on a hub boundary and the holder's live role.create authority; the holder must hold every permission of the role within the token's selectors. A project-scoped definition can be bound in every project, so it is judged on the holder's system-scope authority; a system-scoped definition is refused to every token
- [role.definition.update](#roledefinitionupdate) — Update a custom role definition. A token needs role:update and role:read on a hub boundary and the holder's live role.update authority; the holder must hold every permission of the updated role within the token's selectors, judged as for create
- [role.definition.delete](#roledefinitiondelete) — Delete a custom role definition. A token needs role:delete and role:read on a hub boundary and the holder's live role.delete authority; system roles and roles that are still bound are kept
- [role.binding.create](#rolebindingcreate) — Create a role binding (grant authority to a principal) for a custom project role or at system scope. A token needs role_binding:create on a hub boundary and the holder's live role_binding.create authority. A system-scoped binding is refused to every token. For a custom project role the holder must also have current project.manage access to the binding's project and hold every permission of the role in that project within the token's selectors
- [role.binding.delete](#rolebindingdelete) — Delete a system-scoped role binding (revoke authority from a principal). A token needs role_binding:delete on a hub boundary and the holder's live role_binding.delete authority; the constraint-admin lockout guard applies. Deleting a super-admin binding is refused to every token (session only)
- [role.binding.replace](#rolebindingreplace) — Atomically replace a system-scoped or custom project-scoped role binding in one transaction. Requires role_binding.delete and role_binding.create at hub scope plus CanDelegate on the new role. System-scoped replacements are refused to every token (session only), super-admin replacements enforce session-only credential, CanDelegate on super-admin, self-lockout, and serialized last-admin checks, and constraint-admin downgrades enforce the admin lockout guard.
- [group.member.add](#groupmemberadd) — Add a member to a group. A user access token needs group:addMember on a hub boundary, and the group's closure may carry no authority beyond the token's own
- [group.member.remove](#groupmemberremove) — Remove a member from a group. A user access token needs group:removeMember on a hub boundary. Removing a member from a group that is the subject of an access constraint is session only
- [group.delete](#groupdelete) — Delete a group. A user access token needs group:delete on a hub boundary. Deleting a group that is the subject of an access constraint is session only
- [access.constraint.create](#accessconstraintcreate) — Create an access constraint (tighten boundary). A token needs access_constraint:admin and access_constraint:read on a hub boundary and the holder's live access_constraint.admin authority; the preview token and governance checks apply, and the commit re-checks judge the holder's authority within the token's selectors
- [access.constraint.update](#accessconstraintupdate) — Update an access constraint (may relax or tighten boundary). A token needs access_constraint:admin and access_constraint:read on a hub boundary and the holder's live access_constraint.admin authority, and may only tighten: an update that relaxes the boundary (adds permissions, changes subject or scope, or narrows or adds its time window) is session only. The commit re-checks judge the holder's authority within the token's selectors
- [access.constraint.delete](#accessconstraintdelete) — Delete an access constraint (relax boundary). Session only: deleting a boundary relaxes it, and a user access token is refused before the preview token is used
- [access.constraint.preview](#accessconstraintpreview) — Generate an access constraint preview and read a preview job and its result. A token needs access_constraint:admin on a hub boundary and the holder's live access_constraint.admin authority
- [credential.token.read](#credentialtokenread) — List or read the caller's own user access tokens
- [credential.token.create](#credentialtokencreate) — Create a user access token (UAT)
- [credential.token.revoke](#credentialtokenrevoke) — Revoke or delete a user access token
- [federation.token.mint](#federationtokenmint) — Obtain a short-lived user access credential for the caller, signed with the hub's OIDC key, for one peer hub audience listed in server.oidc.user_token_audiences. Only a local human user with status active; a user access token needs federation_token:mint on a hub boundary. 404 while federation.project_visitors is off
- [user.admin.suspend](#useradminsuspend) — Suspend or reactivate a user account (dispatched from PATCH /api/v1/users/{id} when status field is present). A token needs user:suspend on a hub boundary, checked on the hub-level user record. The caller's own status and changing an invited user's status are refused for every credential
- [user.admin.invite](#useradmininvite) — Invite users to the platform (single or bulk) and manage invitation codes (list, create, read stats, read, revoke, delete). The invited record has status invited, the placeholder role member and no role binding or group membership; an invitation code names no role. A token needs user:invite on the hub boundary and the holder's live user.invite authority
- [user.admin.provision](#useradminprovision) — Pre-register a user (status invited) through POST /api/v1/users; invitation-equivalent, shares the invite creation core; no role, no grants. A token needs user:invite on the hub boundary and the holder's live user.invite authority, checked at the hub user collection; the user_provision audit records the token as the credential. Refused for every caller on a hub running with dev authentication
- [user.admin.promote](#useradminpromote) — Promote or demote a user's administrative level (dispatched from PATCH /api/v1/users/{id} when role field is present). A token needs user:promote on a hub boundary, checked on the hub-level user record. CanDelegate applies to every change that involves a super-admin binding, so a token never creates or removes one; the last super-admin, self-demotion, invited-user and binding-drift guards apply to every credential, and a token's own role is session-only
- [user.admin.delete](#useradmindelete) — Delete a user account. A token needs user:delete on a hub boundary, checked on the hub-level user record, and is refused while the user holds a direct system-scope role binding of any lifecycle state (403 forbidden, details.reason system_role_binding_held; judged again in the transaction on the bindings the delete removes, 409 conflict with details.reason binding_state_drift), with or without force. The completion of a forced deletion a token requested applies the same rule
- [user.admin.deleteblockers](#useradmindeleteblockers) — List what blocks deleting a user (agents and active delegations), without deleting. A token needs user:delete on a hub boundary, checked on the hub-level user record
- [user.admin.deletion](#useradmindeletion) — Read the forced deletion of a user: its state and the outcome of each of the user's agents. A token needs user:delete on a hub boundary, checked on the hub-level user record
- [group.read](#groupread) — Read group details
- [quota.group.budgets.read](#quotagroupbudgetsread) — Read pooled raw-token budgets for a user group (behind tokenomics.usage_ledger and tokenomics.token_budgets). Hub admins (quota.read) and group owners/admins see per-member breakdown; regular effective members see pool totals only
- [group.list](#grouplist) — List groups. Each row is shown only when the caller may read it (group.read); a user access token needs group:read on a hub boundary, and a group with no project resolves to the hub
- [group.create](#groupcreate) — Create a new group. A user access token needs group:create on a hub boundary; the target is the hub's group collection. Creating under a parent group runs the member-add delegation check on the parent
- [group.update](#groupupdate) — Update group metadata. A user access token that changes the owner needs group:update and live update access on the group, and for the new owner it must pass the delegation check of a member add on the group's role bindings; group:addMember and the group role hierarchy do not apply. A refused owner change returns one fixed 403, including for a group that does not exist
- [user.read](#userread) — Read a user profile
- [user.list](#userlist) — List users. A session sees the users it may read. A token needs user:list at the hub collection on a hub boundary, and then sees only the users it may read, each checked as a hub-level user record, so it also needs user:read
- [user.update](#userupdate) — Update another user's profile (display name and preferences). The same PATCH dispatches user.admin.suspend for a status field and user.admin.promote for a role field, and every field's check passes before any write. A token needs user:update on a hub boundary, checked on the hub-level user record; a token PATCH that names no status field is checked as a profile update
- [user.self.update](#userselfupdate) — Update the caller's own profile (display name and preferences) through PATCH /api/v1/users/{id} naming the caller's own record. A status field on the caller's own record is refused by the self-status guard
- [hub.user.usage.read](#hubuserusageread) — Read another user's Track 1 token usage summary by billing_user_id (behind tokenomics.usage_ledger). Requires hub.metrics.read on the hub
- [user.usage.self.read](#userusageselfread) — Read the caller's own Track 1 token usage summary through GET /api/v1/users/{id}/usage naming the caller's own user ID (behind tokenomics.usage_ledger). A project-boundary user access token is restricted to its boundary project
- [hub.user.usage.budgets.read](#hubuserusagebudgetsread) — Read another user's raw-token budgets and current window state (behind tokenomics.usage_ledger and tokenomics.token_budgets). Requires hub.metrics.read on the hub
- [user.usage.budgets.self.read](#userusagebudgetsselfread) — Read the caller's own raw-token budgets through GET /api/v1/users/{id}/usage/budgets naming the caller's own user ID (behind tokenomics.usage_ledger and tokenomics.token_budgets). A project-boundary user access token restricts user_project rows to its boundary project
- [quota.user.usage.budgets.override](#quotauserusagebudgetsoverride) — Set or clear an admin override on a user's raw-token budget state row (behind tokenomics.usage_ledger and tokenomics.token_budgets). Requires quota.update on the hub
- [role.read](#roleread) — Read role definitions and the permission registry. A token needs role:read on a hub boundary; the write methods on the same routes also need their own selector
- [role.binding.read](#rolebindingread) — Read role binding assignments
- [role.binding.effectivepermissions](#rolebindingeffectivepermissions) — Resolve a user principal's effective permissions and grant provenance. A token needs role_binding:read on a hub boundary; HEAD answers whether the caller may read it
- [access.constraint.read](#accessconstraintread) — Read access constraint definitions and the principals a constraint affects. A token needs access_constraint:read on a hub boundary; the write methods on the same routes also need access_constraint:admin
- [hub.audit.constraint](#hubauditconstraint) — Read one access constraint's audit history. hub.audit.read is a hub-level permission: a token needs hub_audit:read on a hub boundary and is checked against the hub-level constraint record; a denied caller gets the same not-found answer as for a missing constraint
- [user.session.logout](#usersessionlogout) — Sign-in flow logout step; the hub holds no server-side session state for it to change
- [user.session.revoke](#usersessionrevoke) — Revoke every cookie session of a user (platform admin only)
- [user.terminalworkspace](#userterminalworkspace) — Read or replace the caller's own terminal workspace
- [user.execcontainer](#userexeccontainer) — Read, set, or clear the caller's own execution container registration
- [user.skillinjection.update](#userskillinjectionupdate) — Add, replace or remove the skills injected into the caller's own agents. A user access token needs user_skill_injection:update on a hub boundary
- [user.skillinjection.read](#userskillinjectionread) — List the skills injected into the caller's own agents. Any token of the holder reads its own entries; the entries belong to no project
- [template.user.read](#templateuserread) — List, read or download the caller's own user-scope templates. A user access token needs template:read on a hub boundary
- [template.user.create](#templateusercreate) — Create a template in the caller's own user scope; the scope and owner are the caller. A user access token needs template:create on a hub boundary
- [template.user.update](#templateuserupdate) — Update, upload to or finalize one of the caller's own user-scope templates. A user access token needs template:update on a hub boundary
- [template.user.delete](#templateuserdelete) — Delete one of the caller's own user-scope templates, through /api/v1/users/me/templates/{id} or /api/v1/templates/{id}. A user access token needs template:delete on a hub boundary
- [hub.audit.effectiveaccess](#hubauditeffectiveaccess) — Read any principal's effective access composition at the system scope. A token needs hub_audit:read on a hub boundary; HEAD answers whether the caller may read it
- [hub.audit.explain](#hubauditexplain) — Explain another principal's authorization, or compare two principals' effective permissions. A token needs hub_audit:read on a hub boundary; grant details of the other principal are redacted
- [user.self.explain](#userselfexplain) — Explain the caller's own authorization. A token's decisions apply its ceiling and boundary, and its effective permission list holds only the permissions it may use; a project-boundary token explains only targets in its boundary project, while its holder is a current member of that project
- [user.self.profile](#userselfprofile) — Read the caller's own profile and preferences. Any token reads its holder's own profile. A visitor reads its own federated account; an unlinked federated user is refused
- [user.self.scopes](#userselfscopes) — List the token selectors and, for a requested boundary, the caller's own mint eligibility for each. Any token reads the selector list. Eligibility needs an interactive session: a token request naming a boundary or project is refused
- [user.self.adminstatus](#userselfadminstatus) — Read the caller's own admin status and system-scope permissions. For a token the permission list holds only the permissions its ceiling allows that are eligible for its boundary kind
- [user.self.groups](#userselfgroups) — List the caller's own effective groups. A project-boundary token lists groups that belong to no project and the groups of its boundary project, the latter only while its holder is a current member of that project
- [user.invite.redeem](#userinviteredeem) — Redeem an invitation code for the caller's identity. Session-only: a token does not bind an invitation to its holder
- [user.chatlink.verify](#userchatlinkverify) — Link a pending chat account to the caller's identity with a verification code. Session-only: a token does not bind an external account to its holder
- [hub.authreset](#hubauthreset) — Reset all agent authentication credentials (emergency action)
- [hub.authreset.reissue](#hubauthresetreissue) — Re-issue an agent's role scopes from its delegator's current authority (dispatched from POST .../agents/{id}/reset-auth when reissue_scopes is set; hub super-admin only)
- [hub.authreset.reissueall](#hubauthresetreissueall) — Re-issue every agent's role scopes from its delegator's current authority (dispatched from POST /api/v1/admin/agents/reset-auth-all when reissue_scopes is set; dry run by default; hub super-admin only)
- [hub.config.read](#hubconfigread) — Read server configuration, schema, and pricing catalog/overrides/aliases
- [hub.config.update](#hubconfigupdate) — Update server configuration sections. The route guard checks hub.config.read, so a token needs hub_config:read and hub_config:update, and writes configuration keys only
- [hub.artifactbuildpacks.read](#hubartifactbuildpacksread) — List and export Hub-wide HTML artifact build-pack versions (ptone/scion#13231); 404 while hub.artifact_build_packs is off; requires interactive human session with effective Hub admin or super-admin role binding and hub.config.read
- [hub.artifactbuildpacks.manage](#hubartifactbuildpacksmanage) — Validate, install, and retire Hub-wide HTML artifact build-pack versions (ptone/scion#13231); 404 while hub.artifact_build_packs is off; requires interactive human session with effective Hub admin or super-admin role binding and hub.config.update
- [hub.avatars.catalog](#hubavatarscatalog) — Read installed portable avatar pack catalog metadata and export portable avatar pack manifests for rendering and reuse
- [hub.federatedworkloads.list](#hubfederatedworkloadslist) — List registered federated workloads or read one by ID. Gated by federation.project_visitors. Requires hub.config.read on system scope with an interactive session, dev credential, or hub-bounded UAT carrying hub_config:read
- [hub.federatedworkloads.register](#hubfederatedworkloadsregister) — Register a federated workload (trusted issuer, subject) as an active local federated workload account (no grants; project owners grant access separately). Gated by federation.project_visitors. The route guard checks hub.config.read and POST elevates to hub.config.update on system scope, so an interactive session, dev credential, or hub-bounded UAT carrying hub_config:read and hub_config:update is required
- [hub.messaging.update](#hubmessagingupdate) — Read and update messaging configuration switches
- [hub.profiling.update](#hubprofilingupdate) — Read and update the profiling switches (session only)
- [hub.branding.normalizeasset](#hubbrandingnormalizeasset) — Normalise an uploaded branding logo or icon image (session only)
- [hub.branding.harnessicons.read](#hubbrandingharnessiconsread) — Read custom harness badge overrides and global package defaults (session only)
- [hub.branding.harnessicons.update](#hubbrandingharnessiconsupdate) — Write or remove an explicit custom harness badge override (session only)
- [hub.chatretention.update](#hubchatretentionupdate) — Read and update the chat message retention settings (session only)
- [hub.voice.config.read](#hubvoiceconfigread) — Read Hub Voice Mode provider configuration (non-secret metadata and credential reference name only)
- [hub.voice.config.update](#hubvoiceconfigupdate) — Update or reset Hub Voice Mode provider configuration (interactive Hub-admin session only)
- [hub.voice.catalog.read](#hubvoicecatalogread) — Read Hub Voice Mode preset voice catalog for the configured provider/model (non-secret voice options only)
- [hub.voice.catalog.refresh](#hubvoicecatalogrefresh) — Force-refresh Hub Voice Mode preset voice catalog from the configured provider (interactive Hub-admin session only, same-origin, rate-limited, audited)
- [hub.decisionretention.update](#hubdecisionretentionupdate) — Read and update the settled-decision retention settings (session only)
- [hub.experiments.update](#hubexperimentsupdate) — Read and update hub-wide experiment overrides
- [hub.conduitgrantkeys.rotate](#hubconduitgrantkeysrotate) — Rotate the conduit grant signing key (kids and timestamps only in the response)
- [hub.conduitgrantkeys.revoke](#hubconduitgrantkeysrevoke) — Revoke a conduit grant key at once (the kid only in the response)
- [hub.maintenance.execute](#hubmaintenanceexecute) — Execute maintenance operations including migrations and restarts
- [hub.clireleases.read](#hubclireleasesread) — Read Hub-hosted CLI release manifest, SHA256SUMS, and platform archive downloads (gated by hub.cli_releases; requires authenticated UserIdentity, rejecting agent, broker, delegated-agent, and Broker-OBO credentials)
- [hub.clireleases.manage](#hubclireleasesmanage) — Inspect, configure, mirror, upload, and delete Hub-hosted CLI releases (gated by hub.cli_releases; session-only hub.maintenance.execute)
- [hub.adminmode.read](#hubadminmoderead) — Read admin/maintenance mode state
- [hub.adminmode.update](#hubadminmodeupdate) — Toggle admin/maintenance mode
- [hub.allowlist.read](#huballowlistread) — Read the platform email allow list and its domains. A token needs hub_allow_list:read on the hub boundary; it does not admit the allow-list writes
- [hub.allowlist.update](#huballowlistupdate) — Manage the platform email allow list: add and import create invited records (status invited, placeholder role member, no role binding or group membership); delete removes an invited record under the last-project-owner guard and binding cascade of user.admin.delete. The route guard checks hub.allow_list.read, so a token needs hub_allow_list:read and hub_allow_list:update on the hub boundary
- [hub.health.read](#hubhealthread) — Read platform health summary and GCP quota status
- [hub.orphanedagents.read](#huborphanedagentsread) — List the hub's agents whose authority state is orphaned or revoked: the non-deleted agents, paged, filtered by computed state (an operator diagnostic under the permission of the health summary; session only until its token admission is governed)
- [hub.runtimeorphans.read](#hubruntimeorphansread) — List the runtime objects no hub agent owns, as recorded from broker heartbeat inventories, filtered by broker, project and kind (an operator diagnostic under the permission of the health summary; session only until its token admission is governed)
- [hub.diagnostics.read](#hubdiagnosticsread) — Read diagnostic logs, the diagnostic log stream and messaging divergence data. The log stream re-checks a token credential on every heartbeat and ends once the token stops validating or loses hub.diagnostics.read
- [hub.scheduler.read](#hubschedulerread) — Read scheduler status and configuration
- [hub.projectdefaults.read](#hubprojectdefaultsread) — Read project default settings
- [hub.lifecyclehooks.read](#hublifecyclehooksread) — Read lifecycle hook definitions
- [hub.projectdefaults.update](#hubprojectdefaultsupdate) — Update project default settings. The route guard checks hub.project_defaults.read, so a token needs hub_project_defaults:read and hub_project_defaults:update, and writes configuration keys only
- [hub.lifecyclehooks.update](#hublifecyclehooksupdate) — Create, update, delete and activate hub lifecycle hooks and hub pre-start hooks. The admin lifecycle-hook route guard checks hub.lifecycle_hooks.read, so a token writing there needs hub_lifecycle_hooks:read and hub_lifecycle_hooks:update
- [hub.settings.update](#hubsettingsupdate) — Set the user-defined hub injected skills; system entries are preserved
- [hub.validate.execute](#hubvalidateexecute) — Validate resource definitions against schema
- [hub.integrations.read](#hubintegrationsread) — Read integration configurations, the available-integrations list, integration health and integration update status
- [hub.integrations.update](#hubintegrationsupdate) — Update an integration's settings, restart, disable, or enable an integration. The route guard checks hub.integrations.read, so a token needs hub_integrations:read and hub_integrations:update. A config update that sets secrets or any settings key outside the configuration set requires an interactive session
- [hub.integrations.install](#hubintegrationsinstall) — Install an integration and start an integration update; both build and install code on the hub host, so an interactive session only
- [hub.integrations.delete](#hubintegrationsdelete) — Remove or unregister an installed chat integration; deletes Hub-managed host files, Hub-scoped secrets, and broker HMAC credentials, so an interactive session only
- [hub.teamsmanifest.read](#hubteamsmanifestread) — Read Teams integration manifest
- [hub.metrics.read](#hubmetricsread) — Read metrics dashboard data
- [hub.usage.read](#hubusageread) — Read hub-wide Track 1 token usage summary and aggregate meter health across all projects (behind tokenomics.usage_ledger). Distinct from /api/v1/usage/me (quota usage)
- [hub.githubapp.read](#hubgithubappread) — Read GitHub App configuration and installations
- [hub.githubapp.update](#hubgithubappupdate) — Create, update and delete GitHub App installations, discover installations and sync permissions
- [hub.githubapp.config.update](#hubgithubappconfigupdate) — Update the GitHub App configuration, which sets the hub's app credentials; an interactive session only
- [hub.jira.read](#hubjiraread) — Read Jira Cloud site configuration and readiness (404 when hub.jira_integration is off)
- [hub.jira.update](#hubjiraupdate) — Update Jira Cloud site configuration (interactive session only; 404 when hub.jira_integration is off)
- [hub.jira.delete](#hubjiradelete) — Disconnect the Jira Cloud site configuration (409 while links exist unless ?force=true; interactive session only; 404 when hub.jira_integration is off)
- [hub.jira.project.assign](#hubjiraprojectassign) — Assign, reassign, or unassign a Hub-pool Atlassian service account on a Scion project (hub.jira.update, interactive session only; 404 when hub.jira_integration is off)
- [hub.jira.links.list](#hubjiralinkslist) — List all Jira-linked Scion projects with their assigned Atlassian service account, access level, bindings, and status (404 when hub.jira_integration is off)
- [hub.jira.webhook.rotate](#hubjirawebhookrotate) — Rotate the Jira Cloud webhook signing secret (returns the new secret once; interactive session only; 404 when hub.jira_integration is off)
- [hub.jira.asa.list](#hubjiraasalist) — List Hub-pool Jira Atlassian service accounts without returning secrets (404 when hub.jira_integration is off)
- [hub.jira.asa.create](#hubjiraasacreate) — Register a Hub-pool Jira Atlassian service account after verifying OAuth credentials (interactive session only; 404 when hub.jira_integration is off)
- [hub.jira.asa.update](#hubjiraasaupdate) — Update a Hub-pool Jira Atlassian service account name or rotate credentials (interactive session only; 404 when hub.jira_integration is off)
- [hub.jira.asa.delete](#hubjiraasadelete) — Delete a Hub-pool Jira Atlassian service account and its hub-scoped secrets (interactive session only; 404 when hub.jira_integration is off)
- [hub.jira.asa.verify](#hubjiraasaverify) — Re-verify a Hub-pool Jira Atlassian service account against Atlassian OAuth, Jira myself, and Rovo MCP (interactive session only; 404 when hub.jira_integration is off)
- [hub.scim.config.read](#hubscimconfigread) — Read effective SCIM 2.0 provisioning configuration (super-admin only; 404 when hub.scim_provisioning is off)
- [hub.scim.config.update](#hubscimconfigupdate) — Update SCIM 2.0 provisioning configuration (super-admin, interactive session only; 404 when hub.scim_provisioning is off)
- [hub.scim.tokens.list](#hubscimtokenslist) — List SCIM 2.0 bearer token metadata without secrets (super-admin only; 404 when hub.scim_provisioning is off)
- [hub.scim.tokens.create](#hubscimtokenscreate) — Mint a new SCIM 2.0 bearer token returning the plaintext token once (super-admin, interactive session only; 404 when hub.scim_provisioning is off)
- [hub.scim.tokens.revoke](#hubscimtokensrevoke) — Revoke a SCIM 2.0 bearer token (super-admin, interactive session only; 404 when hub.scim_provisioning is off)
- [hub.scim.tokens.delete](#hubscimtokensdelete) — Permanently delete a SCIM 2.0 bearer token (super-admin, interactive session only; 404 when hub.scim_provisioning is off)
- [hub.scim.discovery.read](#hubscimdiscoveryread) — Read SCIM 2.0 ServiceProviderConfig, ResourceTypes, and Schemas discovery metadata (SCIM bearer token only; 404 when disabled)
- [hub.scim.users.read](#hubscimusersread) — List, filter, or read human users via SCIM 2.0 (excludes test identities, federated accounts, and DevUserID; SCIM bearer token only)
- [hub.scim.users.create](#hubscimuserscreate) — Provision a new non-privileged human user via SCIM 2.0 (refuses admin_emails, PlatformAuthSA, ProxyDriverPrincipals, and reserved test/federated emails)
- [hub.scim.users.update](#hubscimusersupdate) — Update, rename, reactivate (non-privileged only), or harden-deactivate a human user via SCIM 2.0 PUT/PATCH (enforces last-super-admin and constraint-admin lockout guards, increments session generation, revokes PATs, and invalidates ProxyUserCache across replicas)
- [hub.scim.users.delete](#hubscimusersdelete) — Deactivate or safe-delete a human user via SCIM 2.0 DELETE (refuses privileged/system-binding users in safe_delete mode; fail-safe suspends and revokes sessions/PATs when blocked by active agents or sole project ownership)
- [hub.scim.groups.read](#hubscimgroupsread) — List, filter, or read SCIM-eligible explicit groups (excludes project_agents, project:*:members, and hub-members; honors excludedAttributes=members)
- [hub.scim.groups.create](#hubscimgroupscreate) — Create a SCIM-managed explicit group with optional validated human members (owner_id NULL, quota-checked)
- [hub.scim.groups.update](#hubscimgroupsupdate) — Replace or patch an eligible group and its human user memberships via SCIM 2.0 (enforces ancestor-aware non-amplification closure and access-constraint TOCTOU guard, preserves agent/child-group rows and retained member roles, protects last owner)
- [hub.scim.groups.delete](#hubscimgroupsdelete) — Delete a SCIM-eligible explicit group (enforces ancestor-aware non-amplification closure and access-constraint TOCTOU guard, fires group-change loss and cache invalidations)
- [quota.read](#quotaread) — Read limit definitions, entitlements, and usage. The route guard checks quota.read on the hub-scoped quota target
- [quota.create](#quotacreate) — Create limit definitions and entitlement bindings. The route guard checks quota.read, so a token needs quota:read and quota:create
- [quota.update](#quotaupdate) — Update limit definitions and entitlement bindings. The route guard checks quota.read, so a token needs quota:read and quota:update
- [quota.brokersettings.update](#quotabrokersettingsupdate) — Replace (PUT) or merge-patch (PATCH) a runtime broker's settings document. Requires broker.read on the broker and each changed key's declared permission and credential policy (maxAgents: quota.update on the hub-scoped quota target, session JWT or scoped UAT; kubernetesServiceAccountMappings: broker.update on the broker, interactive session or dev credential only); a no-op write requires write permission on at least one registered key
- [quota.delete](#quotadelete) — Delete limit definitions and entitlement bindings. The route guard checks quota.read, so a token needs quota:read and quota:delete
- [quota.usage.self.read](#quotausageselfread) — Read the caller's own quota usage: each limit's effective value and active count for the caller only (distinct from GET /api/v1/me/usage, which returns Track 1 token usage)
- [hub.usage.self.read](#hubusageselfread) — Read the caller's own Track 1 token usage summary by billing_user_id (behind tokenomics.usage_ledger; distinct from GET /api/v1/usage/me, which returns quota usage). A project-boundary user access token is restricted to its boundary project
- [hub.usage.budgets.self.read](#hubusagebudgetsselfread) — Read the caller's own raw-token budgets and current window state (behind tokenomics.usage_ledger and tokenomics.token_budgets). A project-boundary user access token restricts user_project rows to its boundary project
- [hub.experiments.read](#hubexperimentsread) — Read the resolved experiment flags. Any signed-in user, agent or broker reads the web-layer map (and any user access token reads it). Project visitors are admitted only for allowlisted named flag probes (?name=hub.mcp_server) and refused on the bare map
- [hub.profiling.read](#hubprofilingread) — Read the client profiling switch. Any signed-in identity (user, agent or broker) reads it, and any user access token reads it
- [hub.scmproviders.read](#hubscmprovidersread) — List built-in SaaS SCM provider host definitions. Any signed-in identity (user, agent or broker) reads it, and any user access token reads it; 404 while the scm.multi_provider experiment is off
- [hub.injectedskills.read](#hubinjectedskillsread) — Read the hub injected skill references. Any signed-in identity reads them, and any token reads them
- [hub.conduitgrantkeys.read](#hubconduitgrantkeysread) — Read the conduit grant verification keys (public halves only). Any signed-in identity reads them, and any token reads them; 404 while the hub.conduit experiment is off
- [hub.triggerpresets.read](#hubtriggerpresetsread) — List static trigger rule preset field schemas. Any signed-in user or agent identity reads them, and any token reads them; 404 while no preset-providing trigger source is enabled
- [hub.messagepolicypresets.read](#hubmessagepolicypresetsread) — List static built-in message policy presets. Any signed-in user or agent identity reads them, and any token reads them; 404 while hub.message_policies is disabled
- [hub.triggerpresets.compile](#hubtriggerpresetscompile) — Compile a trigger rule preset form into match types, ordered CEL rules, subject policy, and suggested action without persisting anything. Any signed-in user or agent identity calls it, and any token calls it; 404 while no preset-providing trigger source is enabled. With an optional project_id it reads the project and requires project read access (an agent only for its own project and with the project read scope); an unreadable project answers 404 like a nonexistent one
- [hub.prestarthooks.read](#hubprestarthooksread) — Read hub pre-start hooks. Any signed-in user reads them; the script body is returned only to a holder of hub.lifecycle_hooks.read on an interactive session or dev credential; every other credential, a user access token included, gets it redacted
- [hub.policies.removed](#hubpoliciesremoved) — Removed policy API; every method and sub-path answers 410 Gone and points callers to role bindings
- [systemone.instance.read](#systemoneinstanceread) — List and read hub-scoped System One provider instances (redacted; stored API keys are never returned); interactive session only
- [systemone.instance.create](#systemoneinstancecreate) — Create a hub-scoped System One provider instance and store its API key as an internal hub secret; interactive session only
- [systemone.instance.update](#systemoneinstanceupdate) — Update a hub-scoped System One provider instance and optionally rotate its credentials within the existing auth mode; interactive session only
- [systemone.instance.delete](#systemoneinstancedelete) — Delete a hub-scoped System One provider instance and remove its internal secret; interactive session only
- [systemone.instance.execute](#systemoneinstanceexecute) — Probe a hub-scoped System One provider instance with a model list query or a stateless inline portable spec evaluation; interactive session only
- [skill.list](#skilllist) — List skills; each row is filtered by skill read. A user access token needs skill:list on either boundary; its page, total and cursor count only the rows it may read. An agent delegated credential lists project-scoped skills only: its scope is the authorizing user's skill list scope within the grant boundary, and each item is also decided for skill.read
- [skill.read](#skillread) — Read a skill, its versions, its download URLs, its resolved version and its files. A record the caller may not read answers as not found
- [skill.create](#skillcreate) — Create a skill in a project named by the request body. A user access token needs skill:create on a boundary that contains the project
- [skill.update](#skillupdate) — Update a project- or user-scope skill: its metadata, version publishing and deprecation, file uploads and finalize (global catalog skills use skill.global.update). A user-scope skill refuses a federated caller (requireProfileWriter)
- [skill.delete](#skilldelete) — Delete a project- or user-scope skill definition (global catalog skills use skill.global.delete). A user-scope skill refuses a federated caller (requireProfileWriter)
- [skill.register](#skillregister) — Manage skill registries and their pinned hashes. The route guard checks skill.register on the hub-scoped registry target, so a user access token needs skill:register on a hub boundary
- [template.list](#templatelist) — List templates; each row is filtered by template read. The unfiltered list is used only with hub-level evidence for template.list: a user access token needs template:list on a hub boundary and hub-wide list authority for it. Every other token, project tokens included, gets the per-row template read scan. An agent delegated credential lists project-scoped templates only: its scope is the authorizing user's template list scope within the grant boundary, and each item is also decided for template.read
- [template.read](#templateread) — Read a template, its download URLs, its storage validation and its files. A record the caller may not read answers as not found
- [template.create](#templatecreate) — Create a template in a project or the caller's own user scope the request body names (global catalog templates use template.global.create). A user-scope create refuses a federated caller (requireProfileWriter)
- [template.update](#templateupdate) — Update a project- or user-scope template: its definition and metadata, file uploads, finalize and file writes (global catalog templates use template.global.update). A user-scope template refuses a federated caller (requireProfileWriter)
- [template.delete](#templatedelete) — Delete a project template (global catalog templates use template.global.delete; a user-scope template is template.user.delete)
- [harnessconfig.list](#harnessconfiglist) — List harness configurations; each row is filtered by harness config read. The unfiltered list is used only with hub-level evidence for harness_config.list: a user access token needs harness_config:list on a hub boundary and hub-wide list authority for it. Every other token, project tokens included, gets the per-row harness config read scan
- [harnessconfig.read](#harnessconfigread) — Read a harness configuration, its download URLs, its storage validation, its image status and its files. A record the caller may not read answers as not found
- [harnessconfig.create](#harnessconfigcreate) — Create a harness configuration in the global, project or caller's own user scope the request body names; a user-scope config's scope and owner are the caller. A user-scope harness config refuses a federated caller (requireProfileWriter)
- [harnessconfig.update](#harnessconfigupdate) — Update a harness configuration: its definition and metadata, file uploads, finalize, the image check and file writes. On a user-scope harness config the existing route gate (authorizeHarnessConfigRoute) already refuses a federated caller, with requireProfileWriter behind it
- [harnessconfig.delete](#harnessconfigdelete) — Delete a global or project harness configuration. The route gate needs harness_config read and the delete needs harness_config delete on the owning scope. A user-scope config is harnessconfig.user.delete
- [skill.global.create](#skillglobalcreate) — Create a skill in the global catalog (scope=global). The check is skill.create_global on a collection-level request at the hub scope, so a user access token needs skill:create_global on a hub boundary
- [skill.global.update](#skillglobalupdate) — Update a global-catalog skill (scope=global): its metadata, version publishing and deprecation, file uploads and finalize. Selected by the stored skill record's scope via catalogWriteAction, requiring skill.update_global (skill:update_global on a hub boundary)
- [skill.global.delete](#skillglobaldelete) — Delete a global-catalog skill definition (scope=global). Selected by the stored skill record's scope via catalogWriteAction, requiring skill.delete_global (skill:delete_global on a hub boundary)
- [skill.discover.project](#skilldiscoverproject) — Discover the skills in a remote GitHub directory for a project named by the request body, spending that project's GitHub credentials. A user access token needs skill:create on a boundary that contains the project
- [skill.discover.global](#skilldiscoverglobal) — Discover the skills in a public remote GitHub directory with no project named. A user access token needs skill:create_global on a hub boundary
- [skill.resolve.local](#skillresolvelocal) — Resolve skill:// references against the hub catalog. Each candidate is checked for skill read; a candidate the caller may not read answers as not found
- [skill.resolve.github.project](#skillresolvegithubproject) — Resolve gh:// references with a project named by the request body, using that project's GitHub credentials. The caller needs skill read on the project, so a user access token needs skill:read on a boundary that contains the project; a refused reference answers forbidden
- [skill.resolve.github.public](#skillresolvegithubpublic) — Resolve gh:// references from public repositories with no project named; the hub fetches them and writes its resolution cache. A user access token needs skill:read on the global catalog, on a hub boundary; a refused reference answers forbidden
- [skill.file.signedread](#skillfilesignedread) — Read one skill version file through a signed URL issued by the skill download. The signature alone authorizes exactly the skill, version and file it was issued for; no principal is evaluated
- [template.global.create](#templateglobalcreate) — Create a template in the global catalog (scope=global). The check is template.create_global on a collection-level request at the hub scope, so a user access token needs template:create_global on a hub boundary
- [template.global.update](#templateglobalupdate) — Update a global-catalog template (scope=global): its definition and metadata, file uploads, finalize and file writes. Selected by the stored template record's scope via catalogWriteAction, requiring template.update_global (template:update_global on a hub boundary)
- [template.global.delete](#templateglobaldelete) — Delete a global-catalog template (scope=global). Selected by the stored template record's scope via catalogWriteAction, requiring template.delete_global (template:delete_global on a hub boundary)
- [template.clone](#templateclone) — Clone a readable template into a project the request body names (global destination is template.global.clone; user destination is template.user.clone). The source needs template read; the destination needs template create on its project, so a user access token needs template:read and template:create on a boundary that contains both
- [template.global.clone](#templateglobalclone) — Clone a readable template into the global catalog (scope=global). The source needs template read; the destination checks template.create_global on a collection-level request at the hub scope, so a user access token needs template:read and template:create_global on a hub boundary
- [template.reimport](#templatereimport) — Reimport a project template from its source (global templates use template.global.reimport; user templates use template.user.reimport). The template needs template read and the reimport needs template create on the owning project, as import does
- [template.global.reimport](#templateglobalreimport) — Reimport a global-catalog template (scope=global) from its source. The template needs template read and the reimport checks template.create_global on a collection-level request at the hub scope, so a user access token needs template:read and template:create_global on a hub boundary
- [template.import.global](#templateimportglobal) — Import or discover templates for the global catalog. The check is template.create_global on a collection-level request at the hub scope, so a user access token needs template:create_global on a hub boundary
- [template.import.project](#templateimportproject) — Import or discover templates for a project named by the request body. The check is template create on a collection-level request inside that project
- [harnessconfig.clone](#harnessconfigclone) — Clone a readable harness configuration into the global scope or a project the request body names. The route gate needs harness_config read on the source; the destination needs harness_config create on its scope
- [harnessconfig.reimport](#harnessconfigreimport) — Reimport a global or project harness configuration from its source. The route gate needs harness_config read and the reimport needs harness_config create on the owning scope, as import does
- [harnessconfig.import.global](#harnessconfigimportglobal) — Import or discover harness configurations for the global catalog. The check is harness_config create on a collection-level request at the hub scope, so a user access token needs harness_config:create on a hub boundary
- [harnessconfig.import.project](#harnessconfigimportproject) — Import or discover harness configurations for a project named by the request body. The check is harness_config create on a collection-level request inside that project
- [template.user.clone](#templateuserclone) — Clone a readable template into the caller's own user scope. The source needs template:read; a user access token needs template:create on a hub boundary for the destination
- [template.user.reimport](#templateuserreimport) — Reimport one of the caller's own user-scope templates from its source. The read gate needs template:read and the reimport needs template:update on the record, on a hub boundary for a user access token
- [skill.user.create](#skillusercreate) — Create a skill in the caller's own user scope; the scope and owner are the caller. A user access token needs skill:create on a hub boundary
- [harnessconfig.user.clone](#harnessconfiguserclone) — Clone a readable harness configuration into the caller's own user scope. The source needs harness_config:read; a user access token needs harness_config:create on a hub boundary for the destination
- [harnessconfig.user.delete](#harnessconfiguserdelete) — Delete one of the caller's own user-scope harness configurations. The route gate needs harness_config:read and the delete needs harness_config:delete, on a hub boundary for a user access token
- [harnessconfig.user.reimport](#harnessconfiguserreimport) — Reimport one of the caller's own user-scope harness configurations from its source. The route gate needs harness_config:read and the reimport needs harness_config:update, on a hub boundary for a user access token
- [template.user.import](#templateuserimport) — Import or discover templates for the caller's own user scope. A user access token needs template:create on a hub boundary
- [harnessconfig.user.import](#harnessconfiguserimport) — Import or discover harness configurations for the caller's own user scope. A user access token needs harness_config:create on a hub boundary
- [broker.read](#brokerread) — Read runtime broker status or list brokers
- [broker.material.read](#brokermaterialread) — Read a runtime broker's environment variables (sensitive values masked) and secret metadata. A user needs broker.read on the broker and, beyond it, the owner relationship or broker.update; the broker reads its own material
- [broker.material.write](#brokermaterialwrite) — Set, patch or delete a runtime broker's environment variables and secrets. A user needs an interactive session and broker.update on the broker; the broker writes its own material
- [broker.update](#brokerupdate) — Update a runtime broker's name, labels or host service account. A user needs an interactive session and broker.update on the broker
- [broker.conversion.adopt](#brokerconversionadopt) — CAS-repin suspended agents from a legacy Runtime Broker to a flat Runtime Broker (or revert on rollback) during conversion. Requires an interactive session and broker.update on both the legacy and target flat brokers
- [broker.delete](#brokerdelete) — Deregister a runtime broker: unlink it from every project, clear project defaults that name it, and remove its credentials. A user needs an interactive session and broker.delete on the broker
- [broker.heartbeat](#brokerheartbeat) — Record a broker heartbeat: broker liveness and the state of the agents it runs. The broker sends its own; a user needs an interactive session and broker.update on the broker from a role binding (the owner relationship does not apply)
- [broker.agent.launchreport](#brokeragentlaunchreport) — Record a broker's launch report for an agent it runs
- [broker.agent.deliver](#brokeragentdeliver) — Relay one deliver-message flush from a broker to an agent it runs, over the agent's conduit session (design v2.22 deliver-message)
- [broker.agent.deliverappreference](#brokeragentdeliverappreference) — Relay one opaque interactive artifact app reference from a broker to an agent it runs, over the agent's Conduit session (ptone/scion#12159)
- [broker.agent.workspacedownload](#brokeragentworkspacedownload) — Issue signed download URLs for the uploaded workspace files of an agent the broker runs
- [broker.agent.workspaceupload](#brokeragentworkspaceupload) — Issue signed PUT URLs for uploading workspace files of a running agent the broker runs
- [broker.agent.movebundle.uploadurl](#brokeragentmovebundleuploadurl) — Issue a signed PUT URL for one compressed part of an agent's move bundle
- [broker.agent.movebundle.downloadurls](#brokeragentmovebundledownloadurls) — Issue signed GET URLs for the manifest parts of an agent's move bundle
- [broker.messagefailures.report](#brokermessagefailuresreport) — Record buffered message delivery failures reported by a broker
- [broker.agent.usage.ingest](#brokeragentusageingest) — Ingest harvested Track 1 usage events and meter health updates for an agent owned by the calling broker (behind tokenomics.usage_ledger)
- [broker.agent.trajectory.segments.prepare](#brokeragenttrajectorysegmentsprepare) — Prepare a Track 2 raw trajectory segment upload during broker harvest and issue a short-lived no-overwrite upload URL (behind tokenomics.trajectory_capture)
- [broker.agent.trajectory.segments.commit](#brokeragenttrajectorysegmentscommit) — Verify and commit a prepared Track 2 raw trajectory segment uploaded during broker harvest and write its Hub-authored manifest (behind tokenomics.trajectory_capture)
- [broker.agent.trajectory.segments.content](#brokeragenttrajectorysegmentscontent) — Upload raw trajectory segment bytes during broker harvest via Hub-proxied no-overwrite PUT with HMAC capability URL and broker HMAC auth (behind tokenomics.trajectory_capture)
- [broker.agent.trajectory.harvests.create](#brokeragenttrajectoryharvestscreate) — Record a broker post-exit / pre-delete / pre-reset harvest outcome report for an agent owned by the calling broker (behind tokenomics.trajectory_capture)
- [broker.attachment.redeem](#brokerattachmentredeem) — Redeem an attachment delivery capability (ptone/scion#4596): the broker the hub issued it to downloads one attachment, once, before it expires, to write it into the recipient agent's home
- [broker.app.snapshot.manifest](#brokerappsnapshotmanifest) — Fetch an immutable Scion Application snapshot manifest and paginated blob download URLs for broker hydration (404 while project.applications or project.template_bundles is off)
- [broker.controlchannel.call](#brokercontrolchannelcall) — Carry a call between the hub and a connected broker over the control channel; each call runs under the operation that initiated it
- [gcp.identity.create](#gcpidentitycreate) — Create a GCP service account binding
- [gcp.identity.delete](#gcpidentitydelete) — Delete a GCP service account binding
- [gcp.identity.assign](#gcpidentityassign) — Assign a GCP service account to an agent
- [gcp.identity.mint](#gcpidentitymint) — Mint a GCP access or identity token for the agent's assigned service account
- [secret.read](#secretread) — Read project or broker secrets (scope=project or runtime_broker). User and hub scope are the session-only operations secret.user.read and secret.hub.read
- [secret.write](#secretwrite) — Create, update or delete project or broker secrets (scope=project or runtime_broker). User and hub scope are the session-only operations secret.user.write and secret.hub.write
- [agent.secret.read](#agentsecretread) — Read agent-scoped secret metadata (scope=agent&scopeId=<agentID>). Values are never readable by humans; gated on hub.agent_secrets.
- [agent.secret.write](#agentsecretwrite) — Create, update or delete agent-scoped secrets (scope=agent&scopeId=<agentID>). Values are write-only for humans; gated on hub.agent_secrets.
- [gcp.identity.read](#gcpidentityread) — Read GCP service account details or list accounts. A project's list requires project.read on it (members, and agents of that project only); the hub-scoped list requires gcp_service_account.list at hub scope (hub members)
- [gcp.identity.verify](#gcpidentityverify) — Verify a GCP service account's IAM configuration
- [env.read](#envread) — Read project or broker environment variables (scope=project or runtime_broker). User and hub scope are the session-only operations env.user.read, env.hub.read and env.hub.list
- [env.hub.list](#envhublist) — List hub-level environment variables (scope=hub). Agents may read; for users this is session only (an unscoped admin lists every entry, and a session holder of hub.env_vars.read lists them without secret entries; every user access token is refused)
- [env.user.read](#envuserread) — Read the caller's own user-level environment variables (scope=user, the default). A federated caller reads its own (retained prior behaviour)
- [env.user.write](#envuserwrite) — Create, update or delete the caller's own user-level environment variables (scope=user, the default). A federated caller is refused (requireProfileWriter)
- [secret.user.read](#secretuserread) — Read the caller's own user-level secrets (scope=user, the default). A federated caller reads its own (retained prior behaviour)
- [secret.user.write](#secretuserwrite) — Create, update or delete the caller's own user-level secrets (scope=user, the default). A federated caller is refused (requireProfileWriter)
- [secret.user.pending.read](#secretuserpendingread) — List the caller's own pending secrets: user-scope secrets written by an agent that wait for the caller's approval, alone or merged with the caller's approved user secrets (includePending=true). Metadata and provenance only, never the value. A federated caller is refused
- [secret.user.pending.decide](#secretuserpendingdecide) — Approve (writing the caller's own user-level secret the agent requested) or reject one of the caller's own pending secrets. Another user's or an expired pending secret is not found. A federated caller is refused (requireProfileWriter)
- [secret.user.pending.reveal](#secretuserpendingreveal) — Return the held value of one of the caller's own pending secrets, audited (secret_pending_reveal). Another user's or an expired pending secret is not found. Cross-site and non-JSON browser requests are refused. A federated caller is refused (requireProfileWriter)
- [env.hub.read](#envhubread) — Read one hub-level environment variable (scope=hub). Agents may read; a user must be an unscoped admin
- [env.hub.write](#envhubwrite) — Create, update or delete hub-level environment variables (scope=hub). A user must be an unscoped admin
- [secret.hub.read](#secrethubread) — Read hub-level secrets (scope=hub). Agents may read; a user must be an unscoped admin
- [secret.hub.write](#secrethubwrite) — Create, update or delete hub-level secrets (scope=hub). A user must be an unscoped admin
- [testidentity.create](#testidentitycreate) — Issue a short-lived synthetic member or viewer test identity and one access token for it (no refresh token, no cookie)
- [testidentity.list](#testidentitylist) — List test identities: the caller's own, or every identity for an unscoped platform admin session
- [testidentity.token.issue](#testidentitytokenissue) — Re-issue one access token for a live test identity, for its issuer or an unscoped platform admin session; an admin-kind identity's token is re-issued only through the admin-scope workload delegation that issued it (phase X4b)
- [testidentity.webcode.issue](#testidentitywebcodeissue) — Mint a single-use, five-minute web-login code for a live test identity, for its issuer, a workload issuer delegation on the identities it issued (member scope: member-tier identities; admin scope, phase X4b: admin-kind identities of its kind), or an unscoped platform admin session; only on hubs where test identity web sessions are available. Kind test_fixture needs test_identity.issue; an admin kind (test_hub_admin, test_super_admin) only while server.hub.test_identities.admin_web_sessions is on at an admin --test-mode level, and only with the issuer checks of that kind's issuance (its capability, a live super-admin through current bindings, an access token with exactly the kind's scope)
- [testidentity.delete](#testidentitydelete) — Delete a test identity (its role bindings, group memberships and user-scope data go with it), for its issuer, an unscoped platform admin session, or a holder of test_identity.issue and user.delete; refused with 409 while it owns agents or is a project's last owner. With ?purge=true it also removes the agents, schedules, groups and projects stamped as created under the identity (the identity ID is the only input), keeps stamped projects that have another owner or other resources, and reports unstamped agents as unproven; for an admin-kind identity (purged by its issuer or a super-admin) it first removes every grant stamped with its issuance and reports its residue
- [testidentity.cleanup](#testidentitycleanup) — Remove the agents, schedules, groups and projects stamped as created under the caller's expired or deleted test identities (and the expired identities themselves), with the purge engine; the hub selects the targets from the provenance stamps, the request names none (no body; ?dryRun=true lists the targets and writes nothing). An issuer reaches its own identities, a workload delegation only the identities issued through it, an unscoped platform admin session every issuer's; a live identity is never touched
- [testidentity.provenance](#testidentityprovenance) — Explain whether the hub recorded one agent, project, schedule or group as created under a test identity of the caller's issuer scope (its own, its own delegation's, or every issuer's for an unscoped platform admin session): proven with the stamp and the identity's state, proven deleted by an in-scope deletion record for a resource that is gone, or unproven with only the reason (a missing resource and another issuer's stamp get the same answer, and no owner or creator data is returned)
- [testidentity.admin.create](#testidentityadmincreate) — Issue a short-lived test identity holding an expiring hub-admin role (on a hub started with --test-mode=admin or above) or super-admin role (--test-mode=super-admin), and one access token for it (no refresh token, no cookie)
- [testidentity.admin.revokeall](#testidentityadminrevokeall) — Revoke every admin-kind test identity: remove every grant stamped with its issuance, then delete it (or, when the user delete refuses it, suspend it and remove its role bindings), for a human super-admin session
- [testidentity.admin.residue](#testidentityadminresidue) — Read the residue report of an admin-kind test identity, live or purged: the grants and resources stamped with it, and its changes to rows without its stamp, for a human super-admin session
- [testidentity.delegation.create](#testidentitydelegationcreate) — Delegate test identity issuance to one pinned workload identity (a subject in the server.hub.test_identities.workload_issuers allowlist) with one scope: test_identity:issue (member and viewer; member cap, lifetime at most 7 days), or on a hub running the admin tier test_identity:issue_admin (admin cap 1-2, at most 8 h) or test_identity:issue_super_admin (admin cap 1, at most 2 h)
- [testidentity.delegation.list](#testidentitydelegationlist) — List test identity issuer delegations: the caller's own, or every delegation for an unscoped platform admin session
- [testidentity.delegation.revoke](#testidentitydelegationrevoke) — Revoke a test identity issuer delegation, for its grantor or an unscoped platform admin session; the next mint through it is refused
- [agent.delegation.create](#agentdelegationcreate) — Issue an agent delegation grant binding one agent the issuer controls to a boundary, a frozen permission ceiling and an expiry
- [agent.delegation.exchange](#agentdelegationexchange) — Exchange an agent delegation grant, with the bound agent's own agent token, for a short-lived opaque delegated credential
- [agent.delegation.revoke](#agentdelegationrevoke) — Revoke an agent delegation grant and every credential exchanged from it
- [agent.delegation.credential.revoke](#agentdelegationcredentialrevoke) — Revoke one delegated credential exchanged from an agent delegation grant
- [agent.delegation.list](#agentdelegationlist) — List agent delegation grants: those bound to one agent, or those the caller issued; grants outside the caller's authority are left out
- [agent.delegation.read](#agentdelegationread) — Read one agent delegation grant; a grant outside the caller's authority answers as missing
- [agent.delegation.revokeall](#agentdelegationrevokeall) — Revoke every unrevoked agent delegation grant the caller issued, or every one bound to an agent, with the credentials exchanged from them; grants outside the caller's authority are skipped and reported
- [voice.session.connect](#voicesessionconnect) — Connect to the shared Hub Voice Mode WebSocket endpoint for interactive human voice sessions (v1 voiceproto). Enforces human-only session authentication, strict same-origin browser upgrade checks, per-user session ownership, and live standing/experiment rechecks; returns 404 before upgrade while hub.voice_mode is off
- [voice.catalog.read](#voicecatalogread) — Read sanitized preset voice options and effective voice resolution for the authenticated interactive human user; returns 404 while hub.voice_mode is off
- [voice.proactive.read](#voiceproactiveread) — Read the authenticated interactive human user's proactive update preferences, per-browser-profile device permissions, or authorized proactive updates feed; returns 404 while hub.voice_mode is off
- [voice.proactive.write](#voiceproactivewrite) — Update the authenticated interactive human user's proactive update preferences, per-browser-profile device permissions, or apply an item triage action with optimistic-concurrency revisioning; returns 404 while hub.voice_mode is off
- [voice.memory.list](#voicememorylist) — List the authenticated human caller's non-expired personal Voice Mode memories and pause/version state with live project/agent authorization projection; returns 404 while hub.voice_mode is off
- [voice.memory.create](#voicememorycreate) — Create (or atomically replace at the 20-entry limit) a personal Voice Mode memory entry for the authenticated human caller, enforcing secret/approval validation, live project/agent read authorization, and proposal-bound source derivation; returns 404 while hub.voice_mode is off
- [voice.memory.update](#voicememoryupdate) — Update one of the authenticated human caller's personal Voice Mode memory entries with optimistic concurrency (expected_revision) and live project/agent read authorization; returns 404 while hub.voice_mode is off
- [voice.memory.delete](#voicememorydelete) — Forget one of the authenticated human caller's personal Voice Mode memory entries; returns 404 while hub.voice_mode is off
- [voice.memory.clear](#voicememoryclear) — Clear all personal Voice Mode memory entries owned by the authenticated human caller; returns 404 while hub.voice_mode is off
- [voice.memory.pause](#voicememorypause) — Pause or resume personal Voice Mode memory for the authenticated human caller; returns 404 while hub.voice_mode is off
- [voice.continuity.read](#voicecontinuityread) — Read owner-scoped Voice Mode continuity status (reconciled unresolved send intents, playback lease state, and replay-offered reply IDs) for the authenticated interactive human user; returns 404 while hub.voice_mode is off
- [voice.debugtranscript.status](#voicedebugtranscriptstatus) — Read the authenticated human caller's own latest Voice Mode debug transcript capture status; returns 404 while hub.voice_mode or hub.voice_debug_transcript is off
- [voice.debugtranscript.start](#voicedebugtranscriptstart) — Start an explicit, bounded, in-memory Voice Mode debug transcript capture for the authenticated human caller; returns 404 while hub.voice_mode or hub.voice_debug_transcript is off
- [voice.debugtranscript.stop](#voicedebugtranscriptstop) — Stop the authenticated human caller's own active Voice Mode debug transcript capture; returns 404 while hub.voice_mode or hub.voice_debug_transcript is off
- [voice.debugtranscript.entries](#voicedebugtranscriptentries) — List the authenticated human caller's own captured Voice Mode debug transcript entries (no admin or cross-user read path); returns 404 while hub.voice_mode or hub.voice_debug_transcript is off
- [voice.debugtranscript.export](#voicedebugtranscriptexport) — Explicitly export selected entries of the authenticated human caller's own Voice Mode debug transcript with optional field redaction; returns 404 while hub.voice_mode or hub.voice_debug_transcript is off
- [voice.debugtranscript.deletesession](#voicedebugtranscriptdeletesession) — Delete one of the authenticated human caller's own Voice Mode debug transcript capture sessions; returns 404 while hub.voice_mode or hub.voice_debug_transcript is off
- [voice.debugtranscript.deleteall](#voicedebugtranscriptdeleteall) — Delete every Voice Mode debug transcript capture session of the authenticated human caller; returns 404 while hub.voice_mode or hub.voice_debug_transcript is off
- [desktop.list](#desktoplist) — List the live desktops of a project with sanitized control state and participants. Needs project read access. 404 while the hub.desktops experiment is off; 403 when the project is not opted in (label scion.dev/desktops)
- [desktop.create](#desktopcreate) — Create a desktop on an eligible broker for a project, recording the caller as its owner participant. Needs project update access. 404 while the hub.desktops experiment is off; 403 when the project is not opted in (label scion.dev/desktops)
- [desktop.read](#desktopread) — Read one desktop with sanitized control state and participants. Needs project read access; a deleted desktop is 404. 404 while the hub.desktops experiment is off; 403 when the project is not opted in (label scion.dev/desktops)
- [desktop.delete](#desktopdelete) — Delete a desktop and release its broker allocation. Needs project update access and the desktop owner role or hub admin. Still allowed when the experiment or project opt-in was turned off, so live allocations are never stranded; repeat deletes are idempotent
- [desktop.participant.add](#desktopparticipantadd) — Add or update a participant (human or agent principal, role owner, operator or viewer) on a desktop. Needs project update access and the desktop owner role or hub admin; a deleted desktop is 410. 404 while the hub.desktops experiment is off; 403 when the project is not opted in (label scion.dev/desktops)
- [desktop.participant.remove](#desktopparticipantremove) — Remove a participant from a desktop. Needs project update access and the desktop owner role or hub admin; a deleted desktop is 410. 404 while the hub.desktops experiment is off; 403 when the project is not opted in (label scion.dev/desktops)
- [desktop.control.recipients](#desktopcontrolrecipients) — List live eligible human Owner and Operator viewer tabs that the current active driver may pass control to, excluding the sending tab. Uncached (Cache-Control: no-store); needs project read access and active driver authority on a non-watch-only desktop; a deleted desktop is 410. 404 while the hub.desktops experiment is off; 403 when the project is not opted in (label scion.dev/desktops)
- [desktop.control.move](#desktopcontrolmove) — Move Control Here: the current human active driver moves control to another live viewer tab of the same authenticated human. Explicit intent only (no automatic move on open, focus or reconnect); bound to allocation, session generation, control generation and exact from/to connections; the target must be a continuous eligible participant on a non-watch-only desktop; never falls back to Take or to a sibling tab; a deleted desktop is 410. 404 while the hub.desktops experiment is off; 403 when the project is not opted in (label scion.dev/desktops)
- [desktop.control.request](#desktopcontrolrequest) — Ask for Control queue: an eligible observing human Owner or Operator tab asks the current human driver for control (POST), the requester cancels (DELETE) or the driver declines (POST decline). Requests are bound to the requester's exact connection and the current allocation and generations, are surfaced in the desktop status with sanitized names, never time out into a takeover, and drop on disconnect, demotion, authority loss or any driver or generation change; a deleted desktop is 410. 404 while the hub.desktops experiment is off; 403 when the project is not opted in (label scion.dev/desktops)
- [desktop.control](#desktopcontrol) — Take, pass, pause, confirm the target of, or acknowledge observation of desktop control (the active operator and generation). Needs project read access; the handler then applies the participant role matrix and generation checks, and a deleted desktop is 410. 404 while the hub.desktops experiment is off; 403 when the project is not opted in (label scion.dev/desktops)
- [desktop.stream](#desktopstream) — Open the desktop frame and input WebSocket stream. Needs project read access and a desktop participant row, rechecked right before the viewer registers; a deleted desktop is 410. 404 while the hub.desktops experiment is off; 403 when the project is not opted in (label scion.dev/desktops)

---

## agent.lifecycle.create

**Domain:** agent

**Description:** Create an agent in a project

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/agents` |
| http_route | POST | `/api/v1/projects/{projectId}/agents` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `project_body`; boundaries `project`, `hub`)

**Base Permission:** `agent.create`

**Resource Resolver:** project-from-body

**Effects:** `create-resource`, `grant-authority`

### Delegation

- **Kind:** `non_amplification`
- Actor must hold the role and scopes delegated to the new agent (CanDelegate non-amplification); an agent actor is also evaluated against the delegation ceiling of its live delegation chain for agent.create on the target project

### Audit

- **Event Type:** `agent_delegation`
- **Context Fields:** actor_id
- **After Fields:** agent_id, can_delegate_result
- **Atomic:** Yes

**Denial Codes:** `forbidden`, `conflict`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestAgentCreate_ExplicitRoleAboveParentDenied`
- `pkg/hub:TestAgentCreate_RequiresLiveDelegator`
- `pkg/hub:TestCreateAuditFailureRollsBack`

---

## agent.lifecycle.delete

**Domain:** agent

**Description:** Delete an agent; force=true while trajectory capture custody hold applies (or on a held agent) additionally requires project.trajectory.force_delete on the project (403 capture_force_delete_forbidden) and records audit + capture-gap harvest rows

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | DELETE | `/api/v1/agents/{id}` |
| http_route | DELETE | `/api/v1/projects/{projectId}/agents/{id}` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `agent_record`; boundaries `project`, `hub`)

**Base Permission:** `agent.delete`

**Resource Resolver:** agent-from-url

**Effects:** `delete-resource`

### Audit

- **Event Type:** `agent.lifecycle.delete`
- **Context Fields:** actor_id, project_id
- **Before Fields:** agent_id, agent_name
- **Atomic:** Yes

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`

---

## agent.lifecycle.control

**Domain:** agent

**Description:** Start, stop, suspend, snapshot-tag, revert, or restart an agent; suspending a never-suspend agent requires force=true from a human principal (agent principals are refused with 403 force_suspend_forbidden); snapshot-tag and revert are gated by hub.substrate_snapshots and snapshot-tag with published=true additionally requires hub.config.update from a human principal

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/agents/{id}/start` |
| http_route | POST | `/api/v1/agents/{id}/stop` |
| http_route | POST | `/api/v1/agents/{id}/suspend` |
| http_route | POST | `/api/v1/agents/{id}/snapshot-tag` |
| http_route | POST | `/api/v1/agents/{id}/revert` |
| http_route | POST | `/api/v1/agents/{id}/restart` |
| http_route | POST | `/api/v1/projects/{projectId}/agents/{id}/start` |
| http_route | POST | `/api/v1/projects/{projectId}/agents/{id}/stop` |
| http_route | POST | `/api/v1/projects/{projectId}/agents/{id}/suspend` |
| http_route | POST | `/api/v1/projects/{projectId}/agents/{id}/snapshot-tag` |
| http_route | POST | `/api/v1/projects/{projectId}/agents/{id}/revert` |
| http_route | POST | `/api/v1/projects/{projectId}/agents/{id}/restart` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `agent_record`; boundaries `project`, `hub`)

**Base Permission:** `agent.lifecycle`

**Resource Resolver:** agent-from-url

**Effects:** `update-resource`

### Audit

- **Event Type:** `agent.suspend.forced`
- **Context Fields:** actor_id, agent_id
- **Before Fields:** phase, activity, suspend_policy
- **After Fields:** phase, suspend_reason
- **Atomic:** No
- **Non-Atomic Justification:** Forced suspend dispatches the container stop to the runtime broker before recording phase=suspended; the agent.suspend.forced audit record is emitted via emitMutationAudit immediately after the status write commits

**Denial Codes:** `forbidden`, `conflict`

### Tests

- `pkg/hub:TestAgentSubRoute_CatalogDrift`

---

## agent.lifecycle.restore

**Domain:** agent

**Description:** Restore a soft-deleted agent

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/agents/{id}/restore` |
| http_route | POST | `/api/v1/projects/{projectId}/agents/{id}/restore` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `agent_record`; boundaries `project`, `hub`)

**Base Permission:** `agent.lifecycle`

**Resource Resolver:** agent-from-url

**Effects:** `update-resource`

**Denial Codes:** `forbidden`, `conflict`

### Tests

- `pkg/hub:TestAgentSubRoute_CatalogDrift`

---

## agent.lifecycle.exec

**Domain:** agent

**Description:** Run a command in an agent's container

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/agents/{id}/exec` |
| http_route | POST | `/api/v1/projects/{projectId}/agents/{id}/exec` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `agent_record`; boundaries `project`, `hub`)

**Base Permission:** `agent.attach`

**Resource Resolver:** agent-from-url

**Effects:** `update-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestAgentSubRoute_CatalogDrift`

---

## agent.screen.read

**Domain:** agent

**Description:** Read the terminal screen saved before an agent's most recent suspend

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/agents/{id}/screen` |
| http_route | GET | `/api/v1/projects/{projectId}/agents/{id}/screen` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `agent_record`; boundaries `project`, `hub`)

**Base Permission:** `agent.attach`

**Resource Resolver:** agent-from-url

**Effects:** `read-one`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestAgentSubRoute_CatalogDrift`

---

## agent.lifecycle.env

**Domain:** agent

**Description:** Submit environment values to an agent

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/agents/{id}/env` |
| http_route | POST | `/api/v1/projects/{projectId}/agents/{id}/env` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `agent_record`; boundaries `project`, `hub`)

**Base Permission:** `agent.attach`

**Resource Resolver:** agent-from-url

**Effects:** `update-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestAgentSubRoute_CatalogDrift`

---

## agent.lifecycle.resetauth

**Domain:** agent

**Description:** Reset an agent's harness authentication

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/agents/{id}/reset-auth` |
| http_route | POST | `/api/v1/projects/{projectId}/agents/{id}/reset-auth` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `agent_record`; boundaries `project`, `hub`)

**Base Permission:** `agent.attach`

**Resource Resolver:** agent-from-url

**Effects:** `update-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestAgentSubRoute_CatalogDrift`

---

## agent.hold.lift

**Domain:** agent

**Description:** Lift the holds of a suspended agent whose owners are admitted to its project again (hub admin)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/agents/{id}/hold/lift` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `GOV_PENDING`)

**Base Permission:** `agent.update`

**Resource Resolver:** agent-from-url

**Effects:** `update-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestAgentSubRoute_CatalogDrift`
- `pkg/hub:TestAgentHoldLift`

---

## agent.mounts.acknowledge

**Domain:** agent

**Description:** Run a live bind-mount check and acknowledge a missing host bind source hold on a running legacy container (hub admin)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/agents/{id}/acknowledge-mounts` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `GOV_PENDING`)

**Base Permission:** `agent.update`

**Resource Resolver:** agent-from-url

**Effects:** `update-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestAgentSubRoute_CatalogDrift`
- `pkg/hub:TestAgentAcknowledgeMounts`

---

## agent.lifecycle.reincarnate

**Domain:** agent

**Description:** Reincarnate an agent. Patch flags also require agent.update for user callers, and --image or --harness requires agent.attach for all callers

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/agents/{id}/reincarnate` |
| http_route | POST | `/api/v1/projects/{projectId}/agents/{id}/reincarnate` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `agent_record`; boundaries `project`, `hub`)

**Base Permission:** `agent.lifecycle`

**Resource Resolver:** agent-from-url

**Effects:** `update-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestAgentSubRoute_CatalogDrift`
- `pkg/hub:TestReincarnateAgent_ImageEditRequiresAttach`
- `pkg/hub:TestReincarnateAgent_HarnessSwitchRequiresAttach`

---

## agent.read

**Domain:** agent

**Description:** Read a single agent's metadata by ID

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/agents/{id}` |
| http_route | GET | `/api/v1/projects/{projectId}/agents/{id}` |

**Principals:** `user`, `agent`, `agent_delegated`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`, `delegated_agent`

**Bearer:** `admit` (target `agent_record`; boundaries `project`, `hub`)

**Base Permission:** `agent.read`

**Resource Resolver:** agent-from-url

**Effects:** `read-one`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`

---

## agent.list

**Domain:** agent

**Description:** List agents within the caller's authorized project scope. A user access token needs agent:list on either boundary: a project token lists only its boundary project's agents. The project form lists one project's agents and decides agent.list on that project. An agent delegated credential is admitted on the hub and project forms: its scope is the authorizing user's list scope within the grant boundary (on the project form, within that one project), and each item is also decided for agent.read

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/agents` |
| http_route | GET | `/api/v1/projects/{id}/agents` |

**Principals:** `user`, `agent`, `agent_delegated`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`, `delegated_agent`

**Bearer:** `admit` (target `list_scope`; boundaries `project`, `hub`)

**Base Permission:** `agent.list`

**Resource Resolver:** list-scope-resolver

**Effects:** `list-scoped`

### Invariants

| ID | Kind | Description | Fail-Closed |
|----|------|-------------|-------------|
| scope-pushed-query | security | Rows, totalCount, and nextCursor come from the same SQL predicate that includes the authorization scope | Yes |
| cursor-scope-binding | security | Cursor binding includes endpoint, caller filters, authorization scope, and principal/credential context | Yes |
| no-broad-query-on-none | security | ScopeSetNone produces empty list without issuing any resource query | Yes |
| slug-not-oracle | security | Project slug lookup for agent list filter must not distinguish unauthorized from nonexistent | Yes |

**Denial Codes:** `forbidden`, `credential_insufficient`, `user_suspended`, `credential_not_admitted`, `delegated_list_sort_unsupported`

### Tests

- `pkg/hub:TestRS2_AgentListScopePushed`
- `pkg/hub:TestRS2_AgentListMineSharedClassification`
- `pkg/hub:TestRS2_AgentListSlugOracle`
- `pkg/hub:TestRS2_AgentListMultiPageInterleaved`
- `pkg/hub:TestRS2_FailureInjection_PrincipalGroupClosure`
- `pkg/hub:TestRS2_FailureInjection_StoreListCount`
- `pkg/hub:TestRS2_CursorReplayAfterGrantRemoval`
- `pkg/hub:TestRS2_CursorReplayAfterBindingExpiry`
- `pkg/hub:TestRS2_AllPlusConstraint_EndToEnd`
- `pkg/hub:TestRS2_ProductionAgentJWT`
- `pkg/hub:TestRS2_SystemAllSharedSemantics`
- `pkg/hub:TestRS2_GroupChangeCursorReplay`
- `pkg/hub:TestRS2_ConstraintChangeCursorReplay`
- `pkg/hub:TestRS2_TransitiveGroupAccess`
- `pkg/hub:TestRS2_FilterCompositionMatrix`
- `pkg/hub:TestListCaveats_ProjectBoundaryRequiresListPermissionInCeiling`
- `pkg/hub:TestProjectAgentListToken_RequiresAgentListOnTheProject`
- `pkg/hub:TestListFilters_CannotEnlargeTokenResults`
- `pkg/hub:TestAgentDelegatedAgentList_ExplicitScopeAcrossProjects`
- `pkg/hub:TestAgentDelegatedAgentList_MixedItemsAndCounts`
- `pkg/hub:TestDelegatedProjectAgentList_ScopeAndBinding`

---

## agent.update

**Domain:** agent

**Description:** Update agent configuration or metadata. Changing config.env or config.image also requires agent.attach; agent principals are refused label edits; writes agent.suspend_policy.set when suspendPolicy changes and agent.labels.update when labels change

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | PATCH | `/api/v1/agents/{id}` |
| http_route | PATCH | `/api/v1/projects/{projectId}/agents/{id}` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `agent_record`; boundaries `project`, `hub`)

**Base Permission:** `agent.update`

**Resource Resolver:** agent-from-url

**Effects:** `update-resource`

### Audit

- **Event Type:** `agent.suspend_policy.set`
- **Context Fields:** actor_id
- **Before Fields:** suspend_policy
- **After Fields:** suspend_policy
- **Atomic:** Yes

**Denial Codes:** `forbidden`, `conflict`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestAgentUpdateToken_PassthroughGateStillApplies`
- `pkg/hub:TestAgentUpdateToken_ServiceAccountAssignRequiresAssignSelector`
- `pkg/hub:TestPatchAgent_ImageEditRequiresAttach`
- `pkg/hub:TestPendingReauth_ImageEditRequiresAttach`
- `pkg/hub:TestPatchAgentLabels_PatchMultiFieldAuditAndRollback`

---

## agent.labels.update

**Domain:** agent

**Description:** Merge-update an agent's labels (add, change, or remove individual keys without replacing unrelated labels). Admits human callers with agent.update and local agents editing non-reserved keys on their direct children in the same project (never self, orphans, or reserved scion.*/system keys); audits every label change atomically

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | PATCH | `/api/v1/agents/{id}/labels` |
| http_route | PATCH | `/api/v1/projects/{projectId}/agents/{id}/labels` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `agent_record`; boundaries `project`, `hub`)

**Base Permission:** `agent.update`

**Resource Resolver:** agent-from-url

**Effects:** `update-resource`

### Audit

- **Event Type:** `agent.labels.update`
- **Context Fields:** actor_id
- **Before Fields:** labels
- **After Fields:** labels
- **Atomic:** Yes

**Denial Codes:** `forbidden`, `conflict`

### Tests

- `pkg/hub:TestAgentSubRoute_CatalogDrift`
- `pkg/hub:TestPatchAgentLabels_Authorization`
- `pkg/hub:TestPatchAgentLabels_CreatorAgentMatrix`
- `pkg/hub:TestPatchAgentLabels_ReservedKeysAndUnauthenticated`
- `pkg/hub:TestPatchAgentLabels_ConcurrentMerge`

---

## agent.update.pendingconfig.delete

**Domain:** agent

**Description:** Discard an agent's pending config edits (behind hub.agent_edit_held; 404 while it is off)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | DELETE | `/api/v1/agents/{id}/pending-config` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `agent_record`; boundaries `project`, `hub`)

**Base Permission:** `agent.update`

**Resource Resolver:** agent-from-url

**Effects:** `update-resource`

**Denial Codes:** `forbidden`, `conflict`

### Tests

- `pkg/hub:TestAgentSubRoute_CatalogDrift`
- `pkg/hub:TestAgentPendingConfig_DiscardClearsAndAudits`

---

## agent.status.update

**Domain:** agent

**Description:** Report an agent's status: the agent itself, or a user who may update the agent

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/agents/{id}/status` |
| http_route | POST | `/api/v1/projects/{projectId}/agents/{id}/status` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `agent_record`; boundaries `project`, `hub`)

**Base Permission:** `agent.update`

**Resource Resolver:** agent-from-url

**Effects:** `update-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestAgentSubRoute_CatalogDrift`

---

## agent.workspace.read

**Domain:** agent

**Description:** Read an agent's workspace sync status

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/agents/{id}/workspace` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `agent_record`; boundaries `project`, `hub`)

**Base Permission:** `agent.read`

**Resource Resolver:** agent-from-url

**Effects:** `read-one`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`

---

## agent.workspace.sync

**Domain:** agent

**Description:** Sync an agent's workspace from or to the agent

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/agents/{id}/workspace/sync-from` |
| http_route | POST | `/api/v1/agents/{id}/workspace/sync-to` |
| http_route | POST | `/api/v1/agents/{id}/workspace/sync-to/finalize` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `agent_record`; boundaries `project`, `hub`)

**Base Permission:** `agent.update`

**Resource Resolver:** agent-from-url

**Effects:** `update-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`

---

## agent.logs.read

**Domain:** agent

**Description:** Read an agent's runtime logs and Cloud Logging entries, and stream its Cloud Logging entries. A stream opened by a token ends once the token stops validating or loses agent.read

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/agents/{id}/logs` |
| http_route | GET | `/api/v1/projects/{projectId}/agents/{id}/logs` |
| http_route | GET | `/api/v1/agents/{id}/cloud-logs` |
| http_route | GET | `/api/v1/projects/{projectId}/agents/{id}/cloud-logs` |
| sse | GET | `/api/v1/agents/{id}/cloud-logs/stream` |
| sse | GET | `/api/v1/projects/{projectId}/agents/{id}/cloud-logs/stream` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `agent_record`; boundaries `project`, `hub`)

**Base Permission:** `agent.read`

**Resource Resolver:** agent-from-url

**Effects:** `read-one`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`

---

## agent.messages.read

**Domain:** agent

**Description:** Read and stream an agent's message history and message logs. agent.attach gives the full history; agent.read alone gives the messages the caller sent or received. A stream opened by a token ends once the token stops validating or loses the permission that admitted it

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/agents/{id}/messages` |
| http_route | GET | `/api/v1/agents/{id}/message-logs` |
| http_route | GET | `/api/v1/projects/{projectId}/agents/{id}/message-logs` |
| sse | GET | `/api/v1/agents/{id}/messages/stream` |
| sse | GET | `/api/v1/agents/{id}/message-logs/stream` |
| sse | GET | `/api/v1/projects/{projectId}/agents/{id}/message-logs/stream` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `agent_record`; boundaries `project`, `hub`)

**Base Permission:** `agent.read`

**Resource Resolver:** agent-from-url

**Effects:** `read-one`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`

---

## agent.metrics.read

**Domain:** agent

**Description:** Read an agent's aggregate or individual session metrics

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/agents/{id}/metrics/summary` |
| http_route | GET | `/api/v1/metrics/session/{id}` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `agent_record`; boundaries `project`, `hub`)

**Base Permission:** `agent.read`

**Resource Resolver:** agent-from-url

**Effects:** `read-one`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`

---

## agent.lifecycle.keys

**Domain:** agent

**Description:** Send keystrokes to an agent's session

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/agents/{id}/keys` |
| http_route | POST | `/api/v1/projects/{projectId}/agents/{id}/keys` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `agent_record`; boundaries `project`, `hub`)

**Base Permission:** `agent.attach`

**Resource Resolver:** agent-from-url

**Effects:** `update-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`

---

## agent.action.message

**Domain:** agent

**Description:** Send a message to an agent through its message action. A user's post into a thread by thread key also needs the post action of chat-thread-access on the agent's project (project:read, then project.chat_post; 403 chat_post_denied with reason read_only), decided before any wake or row

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/agents/{id}/message` |
| http_route | POST | `/api/v1/projects/{projectId}/agents/{id}/message` |

**Principals:** `user`, `agent`, `agent_delegated`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`, `delegated_agent`

**Bearer:** `admit` (target `agent_record`; boundaries `project`, `hub`)

**Base Permission:** `agent.message`

**Resource Resolver:** agent-from-url

**Effects:** `emit-external-effect`

### Audit

- **Event Type:** `agent.message.send`
- **Context Fields:** actor_id, project_id
- **After Fields:** message_id, target_agent_id
- **Atomic:** No
- **Non-Atomic Justification:** Message dispatch is fire-and-forget; audit recorded before dispatch

### External Effect Policy

- **Delivery:** `fire_and_forget`
- **Failure Mode:** `log_and_continue`
- **Idempotency:** message ID
- **Retry:** no retry for user-sent messages
- **Auth Before Emit:** Yes

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`

---

## agent.action.interrupt

**Domain:** agent

**Description:** Send a message-free interrupt signal to a running agent using its harness-configured interrupt key or sequence. Shares authorizeAgentMessage policy for regular users and agents, but explicitly rejects federation visitors and delegated agent credentials.

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/agents/{id}/interrupt` |
| http_route | POST | `/api/v1/projects/{projectId}/agents/{id}/interrupt` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `agent_record`; boundaries `project`, `hub`)

**Base Permission:** `agent.message`

**Resource Resolver:** agent-from-url

**Effects:** `emit-external-effect`

### Audit

- **Event Type:** `agent.message.send`
- **Context Fields:** actor_id, project_id
- **After Fields:** target_agent_id
- **Atomic:** No
- **Non-Atomic Justification:** Interrupt dispatch is fire-and-forget; authorization checked before dispatch

### External Effect Policy

- **Delivery:** `fire_and_forget`
- **Failure Mode:** `log_and_continue`
- **Idempotency:** delivery ID
- **Retry:** no retry for user-sent interrupts
- **Auth Before Emit:** Yes

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`

---

## agent.attach

**Domain:** agent

**Description:** Attach to an agent session via WebSocket. A session opened by a token closes with 4401 once the token stops validating and 4403 once it loses agent.attach

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| websocket | GET | `/api/v1/agents/{id}/pty` |

**Principals:** `user`, `agent`, `agent_delegated`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`, `delegated_agent`

**Bearer:** `admit` (target `agent_record`; boundaries `project`, `hub`)

**Base Permission:** `agent.attach`

**Resource Resolver:** agent-from-url

**Effects:** `read-one`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`

---

## agent.portaccess

**Domain:** agent

**Description:** Access forwarded ports on an agent

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/agents/{id}/ports/{port}/proxy` |
| http_route | POST | `/api/v1/agents/{id}/ports/{port}/proxy` |
| http_route | PUT | `/api/v1/agents/{id}/ports/{port}/proxy` |
| http_route | DELETE | `/api/v1/agents/{id}/ports/{port}/proxy` |
| http_route | GET | `/api/v1/agents/{id}/ports/{port}/proxy/{subpath}` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `agent_record`; boundaries `project`, `hub`)

**Base Permission:** `agent.port_access`

**Resource Resolver:** agent-from-url

**Effects:** `read-one`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`

---

## agent.port.list

**Domain:** agent

**Description:** List an agent's exposed ports

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/agents/{id}/ports` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `agent_record`; boundaries `project`, `hub`)

**Base Permission:** `agent.read`

**Resource Resolver:** agent-from-url

**Effects:** `read-one`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`

---

## agent.port.register

**Domain:** agent

**Description:** Register, delete or clear an agent's exposed ports

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/agents/{id}/ports` |
| http_route | DELETE | `/api/v1/agents/{id}/ports/{port}` |
| http_route | DELETE | `/api/v1/agents/{id}/ports` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `agent_record`; boundaries `project`, `hub`)

**Base Permission:** `agent.port_access`

**Resource Resolver:** agent-from-url

**Effects:** `update-resource`

**Denial Codes:** `forbidden`, `conflict`

### Tests

- `pkg/hub:TestPortRegistration_UsesAgentRecordTarget`
- `pkg/hub:TestPortManageToken_RequiresSelectorBoundaryAndHubLevelHolder`

---

## agent.port.tunnel

**Domain:** agent

**Description:** Open the calling agent's own port tunnel

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| websocket | GET | `/api/v1/agents/{id}/ports/tunnel` |

**Principals:** `agent`

**Credentials:** `agent_jwt`

**Bearer:** `non_user` (pinned by `TestPortTunnel_OnlyTheAgentItself`)

**Resource Resolver:** agent-self

**Effects:** `update-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestPortTunnel_OnlyTheAgentItself`

### Exemptions

- **internal_only:** Only the agent itself opens its port tunnel, with its own agent JWT and the port-forward scope; every user is refused (scope: agent self access) — waives: `base_permission`

---

## agent.setmessagemode

**Domain:** agent

**Description:** Change an agent's message mode

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/agents/{id}/set_message_mode` |
| http_route | POST | `/api/v1/projects/{projectId}/agents/{id}/set_message_mode` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `agent_record`; boundaries `project`, `hub`)

**Base Permission:** `agent.set_message_mode`

**Resource Resolver:** agent-from-url

**Effects:** `update-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestSetMessageModeToken_ProjectAdminDenialStillApplies`

---

## agent.token.refresh

**Domain:** agent

**Description:** Refresh the calling agent's own hub token

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/agents/{id}/token/refresh` |
| http_route | POST | `/api/v1/agents/{id}/refresh-token` |
| http_route | POST | `/api/v1/agents/{id}/jira-token` |

**Principals:** `agent`

**Credentials:** `agent_jwt`

**Bearer:** `non_user`

**Resource Resolver:** agent-self

**Effects:** `update-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestBearerDisposition_EveryRoutePatternCovered`

### Exemptions

- **internal_only:** The agent authenticates with its own agent JWT for its own record; no user permission applies (scope: agent self access) — waives: `base_permission`

---

## agent.outbound.message

**Domain:** agent

**Description:** Deliver an outbound message from the calling agent

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/agents/{id}/outbound-message` |
| http_route | POST | `/api/v1/projects/{projectId}/agents/{id}/outbound-message` |

**Principals:** `agent`

**Credentials:** `agent_jwt`

**Bearer:** `non_user`

**Resource Resolver:** agent-self

**Effects:** `create-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestBearerDisposition_EveryRoutePatternCovered`

### Exemptions

- **internal_only:** The agent authenticates with its own agent JWT for its own record; no user permission applies (scope: agent self access) — waives: `base_permission`

---

## agent.proactive.eligibility

**Domain:** agent

**Description:** Check whether the calling agent is eligible to send a proactive update of a given category to a targeted user (voice-delegate:<user-id>); returns strictly boolean eligibility or 404 while hub.voice_mode is off

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/agents/{id}/proactive-eligibility` |

**Principals:** `agent`

**Credentials:** `agent_jwt`

**Bearer:** `non_user`

**Resource Resolver:** agent-self

**Effects:** `read-one`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestVoiceProactive_FirstProofAndHTTPContract`

### Exemptions

- **internal_only:** The agent authenticates with its own agent JWT for its own record; no user permission applies (scope: agent self access) — waives: `base_permission`

---

## agent.metrics.report

**Domain:** agent

**Description:** Report runtime metrics for the calling agent

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/agents/{id}/metrics` |

**Principals:** `agent`

**Credentials:** `agent_jwt`

**Bearer:** `non_user`

**Resource Resolver:** agent-self

**Effects:** `update-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestBearerDisposition_EveryRoutePatternCovered`

### Exemptions

- **internal_only:** The agent authenticates with its own agent JWT for its own record; no user permission applies (scope: agent self access) — waives: `base_permission`

---

## agent.usage.read

**Domain:** agent

**Description:** Read an agent's Track 1 token usage summary and meter health (behind tokenomics.usage_ledger)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/agents/{id}/usage` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `agent_record`; boundaries `project`, `hub`)

**Base Permission:** `agent.read`

**Resource Resolver:** agent-from-url

**Effects:** `read-one`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`

---

## agent.usage.budgets.read

**Domain:** agent

**Description:** Read an agent's active operational quota budgets (behind tokenomics.usage_ledger and tokenomics.token_budgets)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/agents/{id}/usage/budgets` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `agent_record`; boundaries `project`, `hub`)

**Base Permission:** `agent.read`

**Resource Resolver:** agent-from-url

**Effects:** `read-one`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`

---

## agent.usage.ingest

**Domain:** agent

**Description:** Ingest canonical Track 1 usage events and meter health heartbeats for the calling agent (behind tokenomics.usage_ledger)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/agents/{id}/usage/events` |

**Principals:** `agent`

**Credentials:** `agent_jwt`

**Bearer:** `non_user`

**Resource Resolver:** agent-self

**Effects:** `update-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestBearerDisposition_EveryRoutePatternCovered`

### Exemptions

- **internal_only:** The agent authenticates with its own agent JWT for its own usage ledger; no user permission applies (scope: agent self access) — waives: `base_permission`

---

## agent.usage.capabilities

**Domain:** agent

**Description:** Probe Hub Track 1 usage ingest capabilities for the calling agent (behind tokenomics.usage_ledger)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/agents/{id}/usage/capabilities` |

**Principals:** `agent`

**Credentials:** `agent_jwt`

**Bearer:** `non_user`

**Resource Resolver:** agent-self

**Effects:** `read-one`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestBearerDisposition_EveryRoutePatternCovered`

### Exemptions

- **internal_only:** The agent authenticates with its own agent JWT for its own usage capability probe; no user permission applies (scope: agent self access) — waives: `base_permission`

---

## agent.trajectory.segments.prepare

**Domain:** agent

**Description:** Prepare a Track 2 raw trajectory segment upload and issue a short-lived no-overwrite upload URL for the calling agent (behind tokenomics.trajectory_capture)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/agents/{id}/trajectory/segments:prepare` |

**Principals:** `agent`

**Credentials:** `agent_jwt`

**Bearer:** `non_user`

**Resource Resolver:** agent-self

**Effects:** `update-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestBearerDisposition_EveryRoutePatternCovered`

### Exemptions

- **internal_only:** The agent authenticates with its own agent JWT for its own trajectory segment prepare; no user permission applies (scope: agent self access) — waives: `base_permission`

---

## agent.trajectory.segments.commit

**Domain:** agent

**Description:** Verify and commit a prepared Track 2 raw trajectory segment and write its Hub-authored manifest for the calling agent (behind tokenomics.trajectory_capture)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/agents/{id}/trajectory/segments:commit` |

**Principals:** `agent`

**Credentials:** `agent_jwt`

**Bearer:** `non_user`

**Resource Resolver:** agent-self

**Effects:** `update-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestBearerDisposition_EveryRoutePatternCovered`

### Exemptions

- **internal_only:** The agent authenticates with its own agent JWT for its own trajectory segment commit; no user permission applies (scope: agent self access) — waives: `base_permission`

---

## agent.trajectory.segments.content

**Domain:** agent

**Description:** Upload raw trajectory segment bytes via Hub-proxied no-overwrite PUT with HMAC capability URL and agent JWT (behind tokenomics.trajectory_capture)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | PUT | `/api/v1/agents/{id}/trajectory/segments/{segmentId}/content` |

**Principals:** `agent`

**Credentials:** `agent_jwt`

**Bearer:** `non_user`

**Resource Resolver:** agent-self

**Effects:** `update-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestBearerDisposition_EveryRoutePatternCovered`

### Exemptions

- **internal_only:** The agent authenticates with its own agent JWT and a Hub-issued HMAC capability URL for its own trajectory segment upload; no user permission applies (scope: agent self access) — waives: `base_permission`

---

## project.trajectory.segments.list

**Domain:** project

**Description:** List committed Track 2 raw trajectory segment metadata for an agent (behind tokenomics.trajectory_capture; requires project.trajectory.read on the agent's project; session or UAT with project_trajectory:read; agent tokens barred)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/agents/{id}/trajectory/segments` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `agent_record`; boundaries `project`, `hub`)

**Base Permission:** `project.trajectory.read`

**Resource Resolver:** agent-from-url

**Effects:** `read-one`

**Denial Codes:** `forbidden`, `credential_insufficient`

### Tests

- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`

---

## project.trajectory.segments.download

**Domain:** project

**Description:** Issue a short-lived signed GET URL for a committed Track 2 raw trajectory segment (and optional manifest) after synchronously writing a mandatory read-audit row (behind tokenomics.trajectory_capture; requires project.trajectory.read on the agent's project; session or UAT with project_trajectory:read; agent tokens barred)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/agents/{id}/trajectory/segments/{segmentId}/download` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `agent_record`; boundaries `project`, `hub`)

**Base Permission:** `project.trajectory.read`

**Resource Resolver:** agent-from-url

**Effects:** `read-one`

**Denial Codes:** `forbidden`, `credential_insufficient`

### Tests

- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`

---

## agent.trajectory.segments.content.read

**Domain:** agent

**Description:** Download committed Track 2 raw trajectory segment or manifest bytes via a Hub-issued short-lived HMAC capability URL issued by the audit-logged download endpoint (behind tokenomics.trajectory_capture)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/agents/{id}/trajectory/segments/{segmentId}/content` |

**Bearer:** `non_user`

**Resource Resolver:** agent-from-url

**Effects:** `read-one`

### Tests

- `pkg/hub:TestTrajectoryRead_LocalHMACDownloadEndToEnd`

### Exemptions

- **public_endpoint:** Capability URL: the short-lived HMAC signature issued by the audit-logged trajectory segment download endpoint authorizes reading one segment or manifest object, with no principal (scope: signed trajectory segment content download) — waives: `principals`, `credentials`, `base_permission`, `denial_codes`

---

## project.trajectory.runs.list

**Domain:** project

**Description:** List Track 2 trajectory runs and conversion status for an agent (behind tokenomics.trajectory_capture; requires project.trajectory.read on the agent's project; session or UAT with project_trajectory:read; agent tokens barred)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/agents/{id}/trajectory/runs` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `agent_record`; boundaries `project`, `hub`)

**Base Permission:** `project.trajectory.read`

**Resource Resolver:** agent-from-url

**Effects:** `read-one`

**Denial Codes:** `forbidden`, `credential_insufficient`

### Tests

- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`

---

## project.trajectory.sessions.list

**Domain:** project

**Description:** List converted ATIF sessions from the latest complete session index for a run (behind tokenomics.trajectory_capture; requires project.trajectory.read on the agent's project; session or UAT with project_trajectory:read; agent tokens barred)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/agents/{id}/trajectory/runs/{runId}/sessions` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `agent_record`; boundaries `project`, `hub`)

**Base Permission:** `project.trajectory.read`

**Resource Resolver:** agent-from-url

**Effects:** `read-one`

**Denial Codes:** `forbidden`, `credential_insufficient`

### Tests

- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`

---

## project.trajectory.sessions.download

**Domain:** project

**Description:** Issue a short-lived signed GET URL (or same-origin Hub-proxied HMAC content URL with ?mode=view) for one converted ATIF session object after synchronously writing a mandatory read-audit row (behind tokenomics.trajectory_capture; requires project.trajectory.read on the agent's project; session or UAT with project_trajectory:read; agent tokens barred)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/agents/{id}/trajectory/runs/{runId}/sessions/{sessionId}/download` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `agent_record`; boundaries `project`, `hub`)

**Base Permission:** `project.trajectory.read`

**Resource Resolver:** agent-from-url

**Effects:** `read-one`

**Denial Codes:** `forbidden`, `credential_insufficient`

### Tests

- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`

---

## agent.trajectory.sessions.content.read

**Domain:** agent

**Description:** Download converted Track 2 ATIF session bytes via a Hub-issued short-lived HMAC capability URL issued by the audit-logged download endpoint (behind tokenomics.trajectory_capture)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/agents/{id}/trajectory/runs/{runId}/sessions/{sessionId}/content` |

**Bearer:** `non_user`

**Resource Resolver:** agent-from-url

**Effects:** `read-one`

### Tests

- `pkg/hub:TestTrajectoryATIF_LocalHMACDownloadEndToEnd`

### Exemptions

- **public_endpoint:** Capability URL: the short-lived HMAC signature issued by the audit-logged trajectory ATIF download endpoint authorizes reading one ATIF session object, with no principal (scope: signed trajectory ATIF content download) — waives: `principals`, `credentials`, `base_permission`, `denial_codes`

---

## agent.authrefresh

**Domain:** agent

**Description:** Write back a refreshed harness OAuth credential file to an explicitly opted-in Hub file secret (allow_auth_refresh=true) using version compare-and-swap (ptone/scion#13098)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/agents/{id}/auth-refresh/{key}` |

**Principals:** `agent`

**Credentials:** `agent_jwt`

**Bearer:** `non_user`

**Resource Resolver:** agent-self

**Effects:** `update-resource`

### Audit

- **Event Type:** `secret.auth_refresh`
- **Context Fields:** agent_id, project_id, scope, key
- **Before Fields:** old_version
- **After Fields:** new_version
- **Atomic:** Yes

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub/authrefresh:TestHandler_AllGates`

### Exemptions

- **internal_only:** The agent authenticates with its own agent JWT matching {id}; gated behind hub.auth_secret_refresh_writeback, harness refreshable key binding, and explicit per-secret allow_auth_refresh opt-in (scope: agent self auth credential refresh write-back) — waives: `base_permission`

---

## agent.secrets.access

**Domain:** agent

**Description:** List, read, write and delete the secrets available to the calling agent: its own agent-scoped secrets, its project's and its creating user's. A user-scope write is held as a pending secret for the owner's approval (secret.user.pending.*)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/agents/{id}/secrets` |
| http_route | GET | `/api/v1/agents/{id}/secrets/{key}` |
| http_route | PUT | `/api/v1/agents/{id}/secrets/{key}` |
| http_route | DELETE | `/api/v1/agents/{id}/secrets/{key}` |

**Principals:** `agent`

**Credentials:** `agent_jwt`

**Bearer:** `non_user`

**Resource Resolver:** agent-self

**Effects:** `read-secret`, `update-resource`, `delete-resource`

### Audit

- **Event Type:** `agent.secrets.access`
- **Context Fields:** actor_id, project_id, scope
- **Before Fields:** secret_key
- **Atomic:** Yes

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestBearerDisposition_EveryRoutePatternCovered`

### Exemptions

- **internal_only:** The agent authenticates with its own agent JWT, whose subject must match the agent ID in the path; no user permission applies; the project and user scope IDs come from the token (scope: agent self access) — waives: `base_permission`

---

## agent.stopall

**Domain:** agent

**Description:** Stop all running agents on the hub

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/agents/stop-all` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `hub_instance`; boundaries `hub`)

**Base Permission:** `agent.stop_all`

**Resource Resolver:** hub-scoped

**Effects:** `update-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestStopAllHubForm_RequiresStopAllSelectorAndHubBoundary`

---

## agent.stopall.project

**Domain:** agent

**Description:** Stop all running agents in a project

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/projects/{projectId}/agents/stop-all` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `project_path`; boundaries `project`, `hub`)

**Base Permission:** `agent.stop_all`

**Resource Resolver:** project-from-url

**Effects:** `update-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestStopAllHubForm_RequiresStopAllSelectorAndHubBoundary`

---

## agent.mcpauth.create

**Domain:** agent

**Description:** Start a native MCP client OAuth login or health-check attempt on an agent. Requires an interactive local human session, caller == agent.created_by, live agent.attach, and hub.mcp_client_auth enabled (404 while off). Agents, visitors, and UATs are refused.

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/agents/{id}/mcp-auth/attempts` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `INTERACTIVE_STATE`)

**Base Permission:** `agent.attach`

**Resource Resolver:** agent-from-url

**Effects:** `create-resource`, `emit-external-effect`

### Audit

- **Event Type:** `agent.mcpauth.create`
- **Context Fields:** actor_id, agent_id, attempt_id, server_name, mode
- **After Fields:** attempt_id, state, version
- **Atomic:** No
- **Non-Atomic Justification:** Attempt row is committed before broker dispatch; audit records metadata only (never OAuth URLs or tokens)

### External Effect Policy

- **Delivery:** `fire_and_forget`
- **Failure Mode:** `log_and_continue`
- **Idempotency:** request_id
- **Retry:** unique (owner_user_id, request_id) replays identical parameters or returns 409 on changed parameters; broker mutex enforces single active attempt per (hub_id, project_id, container_id, server_name)
- **Auth Before Emit:** Yes

**Denial Codes:** `forbidden`, `not_found`, `conflict`

### Tests

- `pkg/hub:TestMCPAuth_EndToEndAndAuthz`

---

## agent.mcpauth.read

**Domain:** agent

**Description:** Discover effective MCP servers and poll sanitized status of an MCP client auth attempt. Requires an interactive local human session, caller == agent.created_by == attempt.owner_user_id, live agent.attach, and hub.mcp_client_auth enabled (404 while off). Returns nondisclosing 404 for unauthorized IDs.

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/agents/{id}/mcp-auth/servers` |
| http_route | GET | `/api/v1/agents/{id}/mcp-auth/attempts` |
| http_route | GET | `/api/v1/agents/{id}/mcp-auth/attempts/{attemptId}` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `INTERACTIVE_STATE`)

**Base Permission:** `agent.attach`

**Resource Resolver:** agent-from-url

**Effects:** `read-one`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestMCPAuth_EndToEndAndAuthz`

---

## agent.mcpauth.authorizationlink

**Domain:** agent

**Description:** Fetch the in-memory OAuth authorization link for an awaiting MCP client auth attempt. Sets Cache-Control: no-store and Referrer-Policy: no-referrer, bypasses response compression, and never persists the URL. Requires an interactive local human session, caller == agent.created_by == attempt.owner_user_id, live agent.attach, and hub.mcp_client_auth enabled (404 while off).

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/agents/{id}/mcp-auth/attempts/{attemptId}/authorization-link` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `INTERACTIVE_STATE`)

**Base Permission:** `agent.attach`

**Resource Resolver:** agent-from-url

**Effects:** `read-one`

**Denial Codes:** `forbidden`, `not_found`, `conflict`

### Tests

- `pkg/hub:TestMCPAuth_EndToEndAndAuthz`

---

## agent.mcpauth.check

**Domain:** agent

**Description:** Trigger a native MCP server health check on an authorized or verification_failed attempt. Requires an interactive local human session, caller == agent.created_by == attempt.owner_user_id, live agent.attach, and hub.mcp_client_auth enabled (404 while off).

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/agents/{id}/mcp-auth/attempts/{attemptId}/check` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `INTERACTIVE_STATE`)

**Base Permission:** `agent.attach`

**Resource Resolver:** agent-from-url

**Effects:** `update-resource`, `emit-external-effect`

### Audit

- **Event Type:** `agent.mcpauth.check`
- **Context Fields:** actor_id, agent_id, attempt_id, server_name
- **After Fields:** attempt_id, state, version
- **Atomic:** No
- **Non-Atomic Justification:** CAS transition to checking commits before broker health check dispatch

### External Effect Policy

- **Delivery:** `fire_and_forget`
- **Failure Mode:** `log_and_continue`
- **Idempotency:** expected_version
- **Retry:** duplicate check while checking returns 202 idempotently; CAS enforces state IN (authorized, verification_failed)
- **Auth Before Emit:** Yes

**Denial Codes:** `forbidden`, `not_found`, `conflict`

### Tests

- `pkg/hub:TestMCPAuth_EndToEndAndAuthz`

---

## agent.mcpauth.cancel

**Domain:** agent

**Description:** Cancel an active MCP client auth attempt via CAS and terminate its container-side process. Requires an interactive local human session, caller == agent.created_by == attempt.owner_user_id, live agent.attach, and hub.mcp_client_auth enabled (404 while off).

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/agents/{id}/mcp-auth/attempts/{attemptId}/cancel` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `INTERACTIVE_STATE`)

**Base Permission:** `agent.attach`

**Resource Resolver:** agent-from-url

**Effects:** `update-resource`, `emit-external-effect`

### Audit

- **Event Type:** `agent.mcpauth.cancel`
- **Context Fields:** actor_id, agent_id, attempt_id, server_name
- **After Fields:** attempt_id, state, version
- **Atomic:** No
- **Non-Atomic Justification:** CAS transition to cancelled commits before best-effort broker process termination

### External Effect Policy

- **Delivery:** `fire_and_forget`
- **Failure Mode:** `log_and_continue`
- **Idempotency:** expected_version
- **Retry:** repeated cancellation returns current terminal state; never rewrites ready
- **Auth Before Emit:** Yes

**Denial Codes:** `forbidden`, `not_found`, `conflict`

### Tests

- `pkg/hub:TestMCPAuth_EndToEndAndAuthz`

---

## project.membership.add

**Domain:** project.membership

**Description:** Add a member to a project with a specified role

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/projects/{id}/members` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `project_path`; boundaries `project`, `hub`; pinned by `TestMembershipToken_CannotGrantRoleAboveCaller`)

**Base Permission:** `project.manage`

**Resource Resolver:** project-from-url

**Effects:** `grant-authority`

### Delegation

- **Kind:** `non_amplification`
- Actor must hold all permissions in the target role (CanDelegate non-amplification)

### Governance

- **Kind:** peer_superior
- RS1 governance: CT1 D5 typed governance matrix — owners manage all roles, admins manage members only. Enforced by ProjectMembershipService.checkGovernance.

### Invariants

| ID | Kind | Description | Fail-Closed |
|----|------|-------------|-------------|
| direct-user-only-owner | security | project-owner role is direct-user-only | Yes |
| single-binding-per-principal | business | CT1 D4: one direct binding per principal per project | No |

### Audit

- **Event Type:** `project_member_add`
- **Context Fields:** actor_id, project_id
- **After Fields:** target_principal_id, target_role
- **Atomic:** Yes

**Denial Codes:** `forbidden`, `role_assignment_forbidden`, `target_role_protected`, `principal_ineligible`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`

---

## project.membership.update

**Domain:** project.membership

**Description:** Change a project member's role

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | PATCH | `/api/v1/projects/{id}/members/{memberId}` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `project_path`; boundaries `project`, `hub`; pinned by `TestMembershipToken_GovernanceMatrixApplies`)

**Base Permission:** `project.manage`

**Resource Resolver:** project-from-url

**Effects:** `change-authority`

### Delegation

- **Kind:** `conditional_on_increase`
- CanDelegate checked when new role has more permissions than old role

**Authority Evaluation:** `before_and_after`

### Governance

- **Kind:** peer_superior
- RS1 governance: CT1 D5 typed governance matrix — owners manage all roles, admins manage members only. Both old and new target roles are governed. Enforced by ProjectMembershipService.checkGovernance.

### Invariants

| ID | Kind | Description | Fail-Closed |
|----|------|-------------|-------------|
| direct-user-only-owner | security | project-owner role is direct-user-only | Yes |
| last-owner-guard | security | Cannot demote the last active direct owner | Yes |

### Audit

- **Event Type:** `project_member_role_change`
- **Context Fields:** actor_id, project_id
- **Before Fields:** target_principal_id, old_role
- **After Fields:** new_role
- **Atomic:** Yes

**Denial Codes:** `forbidden`, `role_assignment_forbidden`, `target_role_protected`, `last_owner`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`

---

## project.membership.remove

**Domain:** project.membership

**Description:** Remove a member from a project

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | DELETE | `/api/v1/projects/{id}/members/{memberId}` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `project_path`; boundaries `project`, `hub`; pinned by `TestMembershipToken_GovernanceMatrixApplies`)

**Base Permission:** `project.manage`

**Resource Resolver:** project-from-url

**Effects:** `revoke-authority`

**Authority Evaluation:** `proposed_post_state`

### Governance

- **Kind:** peer_superior
- RS1 governance: CT1 D5 typed governance matrix — owners manage all roles, admins manage members only. CT1 D1 allows self-removal when another active direct owner remains. Enforced by ProjectMembershipService.checkGovernance.

### Invariants

| ID | Kind | Description | Fail-Closed |
|----|------|-------------|-------------|
| last-owner-guard | security | Cannot remove the last active direct owner | Yes |

### Audit

- **Event Type:** `project_member_remove`
- **Context Fields:** actor_id, project_id
- **Before Fields:** target_principal_id, target_role
- **Atomic:** Yes

**Denial Codes:** `forbidden`, `role_assignment_forbidden`, `target_role_protected`, `last_owner`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`

---

## project.membership.leave

**Domain:** project.membership

**Description:** Leave a project: remove the caller's own direct project roles (ptone/scion#7494)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/projects/{id}/leave` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `GOV_PENDING`)

**Base Permission:** `project.read`

**Resource Resolver:** project-from-url

**Effects:** `revoke-authority`

**Authority Evaluation:** `proposed_post_state`

### Governance

- **Kind:** peer_superior
- self only: removes the caller's own direct user bindings on the project, classified removable by leaveBindingClass (allow-list, fails closed); never another principal, never group, agent or visitor bindings. The governance matrix and the hub-level role-binding override do not apply. Enforced by ProjectMembershipService.LeaveProject.

### Invariants

| ID | Kind | Description | Fail-Closed |
|----|------|-------------|-------------|
| last-owner-guard | security | The last usable direct owner cannot leave | Yes |
| constraint-admin-lockout | security | A leave cannot leave a scope without a constraint admin | Yes |

### Audit

- **Event Type:** `project_member_leave`
- **Context Fields:** actor_id, project_id
- **Before Fields:** target_principal_id, target_roles
- **Atomic:** Yes

**Denial Codes:** `forbidden`, `not_found`, `last_owner`, `membership_group_derived`, `constraint_admin_lockout`, `credential_insufficient`, `leave_binding_unclassified`, `conflict`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestProjectLeave_TokenRefusedSessionOnly`

---

## project.membership.list

**Domain:** project.membership

**Description:** List project members and their roles

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/projects/{id}/members` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `project_path`; boundaries `project`, `hub`)

**Base Permission:** `project.read`

**Resource Resolver:** project-from-url

**Effects:** `list-scoped`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestAgentProjectReadScopeMatrix_CatalogEntryPoints`

---

## project.membership.transfer

**Domain:** project.membership

**Description:** Atomically transfer project ownership from the actor to another user

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/projects/{id}/transfer-ownership` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `project_path`; boundaries `project`, `hub`; pinned by `TestTransferOwnershipToken_RequiresDirectOwner`)

**Base Permission:** `project.manage`

**Resource Resolver:** project-from-url

**Effects:** `change-authority`

### Delegation

- **Kind:** `conditional_on_increase`
- Actor must be a direct project owner; target is promoted to owner, actor is downgraded to member — conditional-on-increase applies to the target's authority change

**Authority Evaluation:** `before_and_after`

### Governance

- **Kind:** peer_superior
- RS1 governance: only active direct project owners may transfer ownership. Actor-must-be-direct-owner is enforced by the ProjectMembershipService.

### Invariants

| ID | Kind | Description | Fail-Closed |
|----|------|-------------|-------------|
| direct-user-only-owner | security | project-owner role is direct-user-only | Yes |
| last-owner-guard | security | Post-state: at least one active direct owner must remain | Yes |
| single-binding-per-principal | business | CT1 D4: one direct binding per principal per project; atomic replacement for both actor and target | No |

### Audit

- **Event Type:** `project_ownership_transfer`
- **Context Fields:** actor_id, project_id
- **Before Fields:** old_owner_id
- **After Fields:** new_owner_id, old_owner_role, new_owner_role
- **Atomic:** Yes

**Denial Codes:** `forbidden`, `role_assignment_forbidden`, `principal_ineligible`, `last_owner`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`

---

## project.membership.principal.set

**Domain:** project.membership

**Description:** Replace a principal's whole set of project roles

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | PUT | `/api/v1/projects/{id}/members/principals/{type}/{principalId}` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `project_path`; boundaries `project`, `hub`; pinned by `TestMembershipToken_CannotGrantRoleAboveCaller`)

**Base Permission:** `project.manage`

**Resource Resolver:** project-from-url

**Effects:** `grant-authority`, `change-authority`, `revoke-authority`

### Delegation

- **Kind:** `conditional_on_increase`
- CanDelegate checked for every created binding; a built-in role change is checked only when the new role is higher

**Authority Evaluation:** `before_and_after`

### Governance

- **Kind:** peer_superior
- Built-in roles follow the governance matrix (owners manage all roles, admins manage members only, direct owners for admin and owner targets); custom roles need custom-role authority (direct owner). Enforced by ProjectMembershipService.SetMemberRoles.

### Invariants

| ID | Kind | Description | Fail-Closed |
|----|------|-------------|-------------|
| direct-user-only-owner | security | project-owner role is direct-user-only | Yes |
| single-binding-per-principal | business | CT1 D4: one built-in binding per principal per project | No |
| last-owner-guard | security | Cannot remove or demote the last active direct owner | Yes |

### Audit

- **Event Type:** `project_member_role_change`
- **Context Fields:** actor_id, project_id
- **Before Fields:** target_principal_id, old_role
- **After Fields:** new_role
- **Atomic:** Yes

**Denial Codes:** `forbidden`, `role_assignment_forbidden`, `target_role_protected`, `principal_ineligible`, `last_owner`, `credential_insufficient`

### Tests

- `pkg/hub:TestMembershipToken_SelectorAndBoundaryPerRoute`

---

## project.membership.principal.remove

**Domain:** project.membership

**Description:** Remove every project role a principal holds

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | DELETE | `/api/v1/projects/{id}/members/principals/{type}/{principalId}` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `project_path`; boundaries `project`, `hub`; pinned by `TestMembershipToken_LastOwnerProtected`)

**Base Permission:** `project.manage`

**Resource Resolver:** project-from-url

**Effects:** `revoke-authority`

**Authority Evaluation:** `proposed_post_state`

### Governance

- **Kind:** peer_superior
- Built-in roles follow the governance matrix; custom roles need custom-role authority (direct owner). Enforced by ProjectMembershipService.SetMemberRoles.

### Invariants

| ID | Kind | Description | Fail-Closed |
|----|------|-------------|-------------|
| last-owner-guard | security | Cannot remove the last active direct owner | Yes |

### Audit

- **Event Type:** `project_member_remove`
- **Context Fields:** actor_id, project_id
- **Before Fields:** target_principal_id, target_role
- **Atomic:** Yes

**Denial Codes:** `forbidden`, `role_assignment_forbidden`, `target_role_protected`, `last_owner`, `credential_insufficient`

### Tests

- `pkg/hub:TestMembershipToken_SelectorAndBoundaryPerRoute`

---

## project.membership.rolebinding.create

**Domain:** project.membership

**Description:** Create a project-scoped binding of a built-in project role through the role-binding API

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/admin/role-bindings` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `project_body`; boundaries `project`, `hub`; pinned by `TestMembershipToken_CannotGrantRoleAboveCaller`)

**Base Permission:** `project.manage`

**Resource Resolver:** project-from-body

**Effects:** `grant-authority`

### Delegation

- **Kind:** `non_amplification`
- Actor must hold all permissions in the target role (CanDelegate non-amplification)

### Governance

- **Kind:** peer_superior
- Routed to ProjectMembershipService.AddMember (create-only): the governance matrix, direct-owner rule and one-binding invariant apply. The project-scope branch runs before any hub-level check.

### Invariants

| ID | Kind | Description | Fail-Closed |
|----|------|-------------|-------------|
| direct-user-only-owner | security | project-owner role is direct-user-only | Yes |
| single-binding-per-principal | business | CT1 D4: one direct binding per principal per project | No |

### Audit

- **Event Type:** `project_member_add`
- **Context Fields:** actor_id, project_id
- **After Fields:** target_principal_id, target_role
- **Atomic:** Yes

**Denial Codes:** `forbidden`, `role_assignment_forbidden`, `target_role_protected`, `principal_ineligible`, `conflict`

### Tests

- `pkg/hub:TestMembershipToken_SelectorAndBoundaryPerRoute`

---

## project.membership.rolebinding.delete

**Domain:** project.membership

**Description:** Delete a project-scoped role binding through the role-binding API

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | DELETE | `/api/v1/admin/role-bindings/{id}` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `role_binding_record`; boundaries `project`, `hub`; pinned by `TestMembershipToken_GovernanceMatrixApplies`)

**Base Permission:** `project.manage`

**Resource Resolver:** project-from-binding

**Effects:** `revoke-authority`

**Authority Evaluation:** `proposed_post_state`

### Governance

- **Kind:** peer_superior
- Project-scoped bindings are removed under project governance: a caller with project.manage on the binding's project goes to ProjectMembershipService.RemoveMember (governance matrix, direct-owner rule, last-owner guard) before any hub-level check; any other caller needs role_binding.delete at hub scope.

### Invariants

| ID | Kind | Description | Fail-Closed |
|----|------|-------------|-------------|
| last-owner-guard | security | Cannot remove the last active direct owner | Yes |

### Audit

- **Event Type:** `project_member_remove`
- **Context Fields:** actor_id, project_id
- **Before Fields:** target_principal_id, target_role
- **Atomic:** Yes

**Denial Codes:** `forbidden`, `role_assignment_forbidden`, `target_role_protected`, `last_owner`

### Tests

- `pkg/hub:TestRoleBindingDelete_ProjectBindingUnderProjectGovernance`

---

## project.membership.rolebinding.replace

**Domain:** project.membership

**Description:** Atomically replace a project-scoped binding of a built-in project role with another built-in project role through the role-binding API

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/admin/role-bindings/replace` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `role_binding_record`; boundaries `project`, `hub`; pinned by `TestAdminRoleBindingReplace_ProjectBuiltIn`)

**Base Permission:** `project.manage`

**Resource Resolver:** project-from-binding

**Effects:** `grant-authority`, `revoke-authority`

### Delegation

- **Kind:** `conditional_on_increase`
- Actor must hold all permissions in the new role when authority increases (CanDelegate)

**Authority Evaluation:** `proposed_post_state`

### Governance

- **Kind:** peer_superior
- Routed to ProjectMembershipService.UpdateMemberRole: the governance matrix, direct-owner rule, last-owner guard, and D4 delete-before-create ordering apply.

### Invariants

| ID | Kind | Description | Fail-Closed |
|----|------|-------------|-------------|
| direct-user-only-owner | security | project-owner role is direct-user-only | Yes |
| last-owner-guard | security | Cannot demote the last active direct owner | Yes |
| single-binding-per-principal | business | CT1 D4: one direct binding per principal per project | No |

### Audit

- **Event Type:** `project_member_role_change`
- **Context Fields:** actor_id, project_id
- **Before Fields:** target_principal_id, target_role
- **After Fields:** target_principal_id, target_role
- **Atomic:** Yes

**Denial Codes:** `forbidden`, `role_assignment_forbidden`, `target_role_protected`, `last_owner`, `principal_ineligible`, `conflict`

### Tests

- `pkg/hub:TestAdminRoleBindingReplace_ProjectBuiltIn`

---

## project.visitors.list

**Domain:** project.visitors

**Description:** List a project's visitor grants (federated accounts holding the project-visitor role)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/projects/{id}/visitors` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `GOV_PENDING`)

**Base Permission:** `project.manage_visitors`

**Resource Resolver:** project-from-url

**Effects:** `list-scoped`

**Denial Codes:** `forbidden`, `credential_insufficient`

### Tests

- `pkg/hub:TestProjectVisitors_AddListRemove`

---

## project.visitors.add

**Domain:** project.visitors

**Description:** Grant a user or registered workload of a trusted issuer visitor access to a project by email or {issuer, subject}; the email form creates the federated account in status pending when none exists, while the subject form requires an existing active workload account and never creates an account

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/projects/{id}/visitors` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `GOV_PENDING`)

**Base Permission:** `project.manage_visitors`

**Resource Resolver:** project-from-url

**Effects:** `grant-authority`

### Delegation

- **Kind:** `non_amplification`
- The actor must hold every permission of the project-visitor role on the project (an unscoped local platform admin passes)

### Governance

- **Kind:** peer_superior
- Holders of project.manage_visitors (project owners and admins, and hub admins) grant visitor access; granting also needs every permission of the project-visitor role on the project. A visitor holds no management authority. Both forms are gated by federation.project_visitors. For the email form, the issuer must be trusted with allow_visitor_grants and the email must pass its allowed_emails and allowed_domains. For the subject form, (issuer, subject) must already be registered as an active workload account via hub.federatedworkloads.register.

### Invariants

| ID | Kind | Description | Fail-Closed |
|----|------|-------------|-------------|
| visitor-role-only | security | The grant binds only the project-visitor role, at project scope, to a federated account (CreateVisitorRoleBinding) | Yes |

### Audit

- **Event Type:** `project_visitor_grant`
- **Context Fields:** actor_id, project_id
- **After Fields:** visitor_id, principal, issuer, email (person form only), subject, not_before, expires_at
- **Atomic:** Yes

**Denial Codes:** `forbidden`, `credential_insufficient`, `principal_ineligible`, `not_found`, `conflict`, `validation_error`

### Tests

- `pkg/hub:TestProjectVisitors_AddListRemove`
- `pkg/hub:TestProjectVisitors_GrantNeedsEveryVisitorPermission`
- `pkg/hub:TestProjectVisitors_AuditFailureLeavesNoChange`
- `pkg/hub:TestProjectVisitorGrant_SubjectFormAndMarkerSuppression`

---

## project.visitors.update

**Domain:** project.visitors

**Description:** Replace the window (not before, expires at) of a project visitor grant

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | PATCH | `/api/v1/projects/{id}/visitors/{visitorId}` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `GOV_PENDING`)

**Base Permission:** `project.manage_visitors`

**Resource Resolver:** project-from-url

**Effects:** `change-authority`

### Delegation

- **Kind:** `conditional_on_increase`
- Only a window change that extends the grant (an earlier or cleared start, or a later or cleared expiry) needs every permission of the project-visitor role on the project, as for a grant; shortening never does

**Authority Evaluation:** `before_and_after`

### Governance

- **Kind:** peer_superior
- Holders of project.manage_visitors (project owners and admins, and hub admins) shorten any visitor grant of the project; extending one also needs every permission of the project-visitor role on the project.

### Audit

- **Event Type:** `project_visitor_update`
- **Context Fields:** actor_id, project_id
- **Before Fields:** visitor_id, not_before, expires_at
- **After Fields:** not_before, expires_at
- **Atomic:** Yes

**Denial Codes:** `forbidden`, `credential_insufficient`, `not_found`

### Tests

- `pkg/hub:TestProjectVisitors_WindowHonoured`
- `pkg/hub:TestProjectVisitors_GrantNeedsEveryVisitorPermission`
- `pkg/hub:TestProjectVisitors_WhoMayGrant`

---

## project.visitors.remove

**Domain:** project.visitors

**Description:** Revoke a project visitor grant; the visitor's next request is refused. Revoking a binding a visitor rule created also excludes the visitor from that rule, so the rule does not bind them again

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | DELETE | `/api/v1/projects/{id}/visitors/{visitorId}` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `GOV_PENDING`)

**Base Permission:** `project.manage_visitors`

**Resource Resolver:** project-from-url

**Effects:** `revoke-authority`

### Governance

- **Kind:** peer_superior
- Holders of project.manage_visitors (project owners and admins, and hub admins) revoke any visitor grant of the project.

### Audit

- **Event Type:** `project_visitor_revoke`
- **Context Fields:** actor_id, project_id
- **Before Fields:** visitor_id, issuer, email, subject
- **Atomic:** Yes

**Denial Codes:** `forbidden`, `credential_insufficient`, `not_found`

### Tests

- `pkg/hub:TestProjectVisitors_RevokeRefusesNextRequest`
- `pkg/hub:TestProjectVisitors_WhoMayGrant`
- `pkg/hub:TestProjectVisitorRules_RevokeOneVisitorExcludes`

---

## project.visitors.rules.list

**Domain:** project.visitors

**Description:** List a project's visitor rules (visitor access by issuer and email domain)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/projects/{id}/visitors/rules` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `GOV_PENDING`)

**Base Permission:** `project.manage_visitors`

**Resource Resolver:** project-from-url

**Effects:** `list-scoped`

**Denial Codes:** `forbidden`, `credential_insufficient`

### Tests

- `pkg/hub:TestProjectVisitorRules_AddListRemove`

---

## project.visitors.rules.add

**Domain:** project.visitors

**Description:** Add a visitor rule: visitor access to a project for every user of a trusted issuer whose verified email is in a domain, bound per user on the user's first matching request

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/projects/{id}/visitors/rules` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `GOV_PENDING`)

**Base Permission:** `project.manage_visitors`

**Resource Resolver:** project-from-url

**Effects:** `grant-authority`

### Delegation

- **Kind:** `non_amplification`
- The actor must hold every permission of the project-visitor role on the project (an unscoped local platform admin passes), as for a grant by email

### Governance

- **Kind:** peer_superior
- Holders of project.manage_visitors (project owners and admins, and hub admins) add visitor rules; adding one also needs every permission of the project-visitor role on the project. The issuer must be trusted with allow_visitor_grants, and its allowed_emails and allowed_domains must admit the whole domain. The domain matches exactly (case-insensitive), with no wildcard or subdomain match.

### Invariants

| ID | Kind | Description | Fail-Closed |
|----|------|-------------|-------------|
| visitor-rule-bindings-only | security | A rule binds only the project-visitor role, at the rule's project, to a federated account of the rule's issuer, tagged with the rule's ID and carrying its window (CreateVisitorRoleBinding) | Yes |

### Audit

- **Event Type:** `project_visitor_rule_add`
- **Context Fields:** actor_id, project_id
- **After Fields:** rule_id, issuer, domain, not_before, expires_at
- **Atomic:** Yes

**Denial Codes:** `forbidden`, `credential_insufficient`, `principal_ineligible`, `conflict`

### Tests

- `pkg/hub:TestProjectVisitorRules_AddListRemove`
- `pkg/hub:TestProjectVisitorRules_AddRefusals`
- `pkg/hub:TestProjectVisitorRules_AddNeedsEveryVisitorPermission`

---

## project.visitors.rules.update

**Domain:** project.visitors

**Description:** Replace the window (not before, expires at) of a project visitor rule and of every visitor binding it created

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | PATCH | `/api/v1/projects/{id}/visitors/rules/{ruleId}` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `GOV_PENDING`)

**Base Permission:** `project.manage_visitors`

**Resource Resolver:** project-from-url

**Effects:** `change-authority`

### Delegation

- **Kind:** `conditional_on_increase`
- Only a window change that extends the rule (an earlier or cleared start, or a later or cleared expiry) needs every permission of the project-visitor role on the project; shortening never does

**Authority Evaluation:** `before_and_after`

### Governance

- **Kind:** peer_superior
- Holders of project.manage_visitors (project owners and admins, and hub admins) shorten any visitor rule of the project; extending one also needs every permission of the project-visitor role on the project. The rule's bindings take the new window in the same transaction.

### Audit

- **Event Type:** `project_visitor_rule_update`
- **Context Fields:** actor_id, project_id
- **Before Fields:** rule_id, not_before, expires_at
- **After Fields:** not_before, expires_at
- **Atomic:** Yes

**Denial Codes:** `forbidden`, `credential_insufficient`, `not_found`

### Tests

- `pkg/hub:TestProjectVisitorRules_WindowHonoured`
- `pkg/hub:TestProjectVisitorRules_AddNeedsEveryVisitorPermission`

---

## project.visitors.rules.remove

**Domain:** project.visitors

**Description:** Remove a project visitor rule; every visitor binding it created and its exclusions are deleted in the same transaction, and grants by email are unchanged

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | DELETE | `/api/v1/projects/{id}/visitors/rules/{ruleId}` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `GOV_PENDING`)

**Base Permission:** `project.manage_visitors`

**Resource Resolver:** project-from-url

**Effects:** `revoke-authority`

### Governance

- **Kind:** peer_superior
- Holders of project.manage_visitors (project owners and admins, and hub admins) remove any visitor rule of the project.

### Audit

- **Event Type:** `project_visitor_rule_remove`
- **Context Fields:** actor_id, project_id
- **Before Fields:** rule_id, issuer, domain, removed_visitor_ids
- **Atomic:** Yes

**Denial Codes:** `forbidden`, `credential_insufficient`, `not_found`

### Tests

- `pkg/hub:TestProjectVisitorRules_RemoveDeletesOnlyItsBindings`
- `pkg/hub:TestProjectVisitorRules_AuditFailureLeavesNoChange`

---

## project.lifecycle.create

**Domain:** project

**Description:** Create a new project. project.create is checked as a collection-level create at the hub scope; a token needs project:create on a hub boundary. Naming an existing project by id needs project.update on it

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/projects` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `hub_collection`; boundaries `hub`; pinned by `TestProjectCreateToken_RequiresCreateSelectorAndHubBoundary`)

**Base Permission:** `project.create`

**Resource Resolver:** hub-scoped

**Effects:** `create-resource`, `grant-authority`

### Delegation

- **Kind:** `non_amplification`
- The creator is bound to the project-owner role on the project the call creates. A credential with a permission ceiling must cover every permission of that role before any write (projectOwnerGrantDenial); for other callers project.create gates the grant

### Audit

- **Event Type:** `project_member_add`
- **Context Fields:** actor_id, project_id
- **After Fields:** user_id, role
- **Atomic:** Yes

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestOwnerGrantCoverageCheck`
- `pkg/hub:TestOwnerBindingAuditFailureRollsBack`
- `pkg/hub:TestProjectCreateToken_RequiresCreateSelectorAndHubBoundary`
- `pkg/hub:TestProjectCreateToken_IdempotentPathRequiresUpdate`

---

## project.lifecycle.delete

**Domain:** project

**Description:** Delete a project with cascading security state cleanup and atomic audit

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | DELETE | `/api/v1/projects/{id}` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `IRREVERSIBLE_CASCADE`)

**Base Permission:** `project.delete`

**Resource Resolver:** project-from-url

**Effects:** `delete-resource`, `emit-external-effect`

### Governance

- **Kind:** ownership_ancestry
- RS3 governance: direct project owner or super-admin. Hub-admin lacks project.delete and is denied at base permission. Group-derived ownership does not confer deletion authority. Stale Project.OwnerID is not consulted. Enforced by ProjectDeletionService.checkDeletionGovernance.

### Invariants

| ID | Kind | Description | Fail-Closed |
|----|------|-------------|-------------|
| target-exists | business | Project must exist and not be already deleted | Yes |
| agents-runtime-deleted | business | Unless force=true, refused with 409 conflict while the project has an agent that is not soft-deleted (runtime deletion not confirmed); checked under the agent row lock, after authorization | Yes |

### Audit

- **Event Type:** `project.lifecycle.delete`
- **Context Fields:** actor_id
- **Before Fields:** project_id, project_name, project_slug, owner_id
- **After Fields:** cascade_summary
- **Atomic:** Yes

### External Effect Policy

- **Delivery:** `fire_and_forget`
- **Failure Mode:** `log_and_continue`
- **Idempotency:** project ID (single deletion per project)
- **Retry:** no retry — cascading deletes are best-effort; DB cascade is authoritative
- **Auth Before Emit:** Yes

**Denial Codes:** `forbidden`, `user_suspended`, `credential_insufficient`, `not_found`, `conflict`

### Tests

- `pkg/hub:TestRS3_ProjectDeleteOwnerPositiveControl`
- `pkg/hub:TestProjectDelete_LiveAgentRefused`
- `pkg/hub:TestProjectDelete_GuardRunsAfterAuthorization`
- `pkg/hub:TestRS3_ProjectDeleteGovernanceMatrix`
- `pkg/hub:TestRS3_ProjectDeleteAtomicAudit`

---

## project.read

**Domain:** project

**Description:** Read a single project's metadata by ID or slug

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/projects/{id}` |

**Principals:** `user`, `agent`, `agent_delegated`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`, `delegated_agent`

**Bearer:** `admit` (target `project_path`; boundaries `project`, `hub`)

**Base Permission:** `project.read`

**Resource Resolver:** project-from-url

**Effects:** `read-one`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`

---

## project.list

**Domain:** project

**Description:** List projects within the caller's authorized scope. A user access token needs project:list on either boundary: a project token lists only its boundary project

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/projects` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `list_scope`; boundaries `project`, `hub`)

**Base Permission:** `project.list`

**Resource Resolver:** list-scope-resolver

**Effects:** `list-scoped`

### Invariants

| ID | Kind | Description | Fail-Closed |
|----|------|-------------|-------------|
| scope-pushed-query | security | Rows, totalCount, and nextCursor come from the same SQL predicate that includes the authorization scope | Yes |
| cursor-scope-binding | security | Cursor binding includes endpoint, caller filters, authorization scope, and principal/credential context | Yes |
| no-broad-query-on-none | security | ScopeSetNone produces empty list without issuing any resource query | Yes |

**Denial Codes:** `forbidden`, `credential_insufficient`, `user_suspended`

### Tests

- `pkg/hub:TestRS2_ProjectListScopePushed`
- `pkg/hub:TestRS2_ProjectListMineSharedClassification`
- `pkg/hub:TestRS2_ProjectListCursorBinding`
- `pkg/hub:TestRS2_ProjectListMultiPageInterleaved`
- `pkg/hub:TestRS2_ProjectListInterleavedWithCallerFilter`
- `pkg/hub:TestRS2_FailureInjection_PrincipalGroupClosure`
- `pkg/hub:TestRS2_FailureInjection_StoreListCount`
- `pkg/hub:TestRS2_CursorReplayAfterGrantRemoval`
- `pkg/hub:TestRS2_CursorReplayAfterBindingExpiry`
- `pkg/hub:TestRS2_AllPlusConstraint_EndToEnd`
- `pkg/hub:TestRS2_MalformedConstraintExclusionHTTP`
- `pkg/hub:TestRS2_SystemAllSharedSemantics`
- `pkg/hub:TestRS2_GroupChangeCursorReplay`
- `pkg/hub:TestRS2_ConstraintChangeCursorReplay`
- `pkg/hub:TestRS2_SuspensionCursorReplay`
- `pkg/hub:TestRS2_CredentialChangeCursorReplay`
- `pkg/hub:TestRS2_TransferredOwnership`
- `pkg/hub:TestRS2_TransitiveGroupAccess`
- `pkg/hub:TestRS2_FilterCompositionMatrix`
- `pkg/hub:TestProjectListToken_RequiresProjectListSelector`

---

## project.update

**Domain:** project

**Description:** Update project settings and metadata

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | PATCH | `/api/v1/projects/{id}` |
| http_route | PUT | `/api/v1/projects/{id}/git-remote` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `project_path`; boundaries `project`, `hub`)

**Base Permission:** `project.update`

**Resource Resolver:** project-from-url

**Effects:** `update-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`

---

## project.register

**Domain:** project

**Description:** Register a project from an external source. Register checks project.create as a collection-level create at the hub scope; a token needs project:create on a hub boundary. An existing project named by id or matched by slug needs project.update on it. The embedded-broker form (a broker in the request body) is session-only (CREDENTIAL_MANAGEMENT): a token or any other non-session credential is refused before any lookup or write

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/projects/register` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `hub_collection`; boundaries `hub`; pinned by `TestProjectRegisterToken_EnforcesProjectCreate`)

**Base Permission:** `project.create`

**Resource Resolver:** project-from-body

**Effects:** `create-resource`, `grant-authority`

### Delegation

- **Kind:** `non_amplification`
- When the call creates the project, the creator is bound to the project-owner role on it; registering an existing project binds no owner. A credential with a permission ceiling must cover every permission of that role before any write (projectOwnerGrantDenial); for other callers project.create gates the grant

### Audit

- **Event Type:** `project_member_add`
- **Context Fields:** actor_id, project_id
- **After Fields:** user_id, role
- **Atomic:** Yes

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestOwnerGrantCoverageCheck`
- `pkg/hub:TestOwnerBindingAuditFailureRollsBack`
- `pkg/hub:TestProjectRegisterToken_EnforcesProjectCreate`
- `pkg/hub:TestProjectRegisterToken_EmbeddedBrokerFormIsSessionOnly`

---

## project.clone

**Domain:** project

**Description:** Clone a project into a new project owned by the caller. The caller needs project.update on the source and project.create as a collection-level create at the hub scope; a token also needs the project:clone selector

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/projects/{id}/clone` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `hub_collection`; boundaries `hub`; pinned by `TestProjectCloneToken_RequiresSourceReadCloneAndCreate`)

**Base Permission:** `project.create`

**Resource Resolver:** project-from-url

**Effects:** `create-resource`, `grant-authority`

### Delegation

- **Kind:** `non_amplification`
- The caller is bound to the project-owner role on the clone. A credential with a permission ceiling must cover every permission of that role before any write (projectOwnerGrantDenial); for other callers project.create gates the grant

### Audit

- **Event Type:** `project_member_add`
- **Context Fields:** actor_id, project_id
- **After Fields:** user_id, role
- **Atomic:** Yes

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestOwnerBindingRequiresCanDelegate`
- `pkg/hub:TestProjectCloneToken_RequiresSourceReadCloneAndCreate`

---

## project.export

**Domain:** project

**Description:** Inspect export inventory or export a project as a portable .scion-project.tgz template bundle (or manifest YAML). Requires project.update on the source project; a scoped token also needs the project:export selector; user identities only (404 while project.template_bundles is off)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/projects/{id}/export-inventory` |
| http_route | POST | `/api/v1/projects/{id}/export` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `project_path`; boundaries `project`, `hub`; pinned by `TestProjectBundle_ScopedTokenAuthz`)

**Base Permission:** `project.update`

**Resource Resolver:** project-from-url

**Effects:** `read-one`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestProjectBundle_AuthzAndExperimentGate`
- `pkg/hub:TestProjectBundle_ScopedTokenAuthz`

---

## project.workspacemigrate

**Domain:** project

**Description:** Preview (dryRun), start, or inspect an in-place project workspace mode migration (shared-plain to clone-per-agent). Requires project.update on the project; user identities only (404 while hub.workspace_migration is off)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/projects/{id}/workspace-migrations` |
| http_route | GET | `/api/v1/projects/{id}/workspace-migrations/latest` |
| http_route | POST | `/api/v1/projects/{id}/workspace-migrations/{mid}/reincarnate` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `project_path`; boundaries `project`, `hub`; pinned by `TestProjectWorkspaceMigration_FullFlowAndGuards`)

**Base Permission:** `project.update`

**Resource Resolver:** project-from-url

**Effects:** `update-resource`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestProjectWorkspaceMigration_FullFlowAndGuards`

---

## hub.workspacemigrate.resolve

**Domain:** hub

**Description:** Resolve a workspace migration stuck in needs_attention by retrying rollback or abandoning the claim. Admin only (hub.maintenance.execute); interactive user sessions only (404 while hub.workspace_migration is off)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/projects/{id}/workspace-migrations/{mid}/resolve` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `HOST_OPERATIONS`)

**Base Permission:** `hub.maintenance.execute`

**Resource Resolver:** hub-scoped

**Effects:** `update-resource`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestProjectWorkspaceMigration_ResolveAndReconciler`

---

## project.import

**Domain:** project

**Description:** Preview (dryRun) or import a portable .scion-project.tgz template bundle into a new project owned by the caller. Requires hub project.create and project-owner grant coverage; a scoped token also needs the project:import selector; asTemplate additionally requires hub project.clone; importing a pre-start hook additionally requires an interactive session credential and hub project.manage_pre_start_hooks (scoped tokens are refused); user identities only (404 while project.template_bundles is off)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/projects/import` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `hub_collection`; boundaries `hub`; pinned by `TestProjectBundle_ScopedTokenAuthz`)

**Base Permission:** `project.create`

**Resource Resolver:** hub

**Effects:** `create-resource`, `grant-authority`

### Delegation

- **Kind:** `non_amplification`
- The caller is bound to the project-owner role on the imported project. A credential with a permission ceiling must cover every permission of that role before any write (authorizeProjectOwnerGrant); for other callers project.create gates the grant

### Audit

- **Event Type:** `project_member_add`
- **Context Fields:** actor_id, project_id
- **After Fields:** user_id, role
- **Atomic:** Yes

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestProjectBundle_AuthzAndExperimentGate`
- `pkg/hub:TestProjectBundle_ScopedTokenAuthz`

---

## project.import.checklist

**Domain:** project

**Description:** Re-derive the post-import setup checklist (missing required secrets, sensitive env declarations, and unmet Hub requirements) for an imported project (404 while project.template_bundles is off)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/projects/{id}/import-checklist` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `project_path`; boundaries `project`, `hub`; pinned by `TestProjectBundle_ImportChecklist_ACF9`)

**Base Permission:** `project.read`

**Resource Resolver:** project-from-url

**Effects:** `read-one`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestProjectBundle_ImportChecklist_ACF9`

---

## project.app.get

**Domain:** project

**Description:** Read the Scion Application binding and snapshot metadata for a project (human-only; 404 while project.applications or project.template_bundles is off)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/projects/{id}/app` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `project_path`; boundaries `project`, `hub`; pinned by `TestProjectApp_InstallAndGuards_P81`)

**Base Permission:** `project.read`

**Resource Resolver:** project-from-url

**Effects:** `read-one`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestProjectApp_InstallAndGuards_P81`

---

## project.app.attach

**Domain:** project

**Description:** Plan or apply a Scion Application late-bind attach onto an unbound project (human-only; 404 while project.applications or project.template_bundles is off)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/projects/{id}/app/attach` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `project_path`; boundaries `project`, `hub`; pinned by `TestProjectApp_Attach_P12579`)

**Base Permission:** `project.update`

**Resource Resolver:** project-from-url

**Effects:** `update-resource`

### Audit

- **Event Type:** `project.app.attach`
- **Context Fields:** actor_id, project_id
- **After Fields:** to_commit, to_digest, hook_changed, bin_changed
- **Atomic:** No
- **Non-Atomic Justification:** Structured slog audit event emitted immediately after CAS binding commit (matching project.import and project.app.upgrade).

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestProjectApp_Attach_P12579`

---

## project.app.upgrade

**Domain:** project

**Description:** Plan or apply a Scion Application upgrade on a bound project (human-only; 404 while project.applications or project.template_bundles is off)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/projects/{id}/app/upgrade` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `project_path`; boundaries `project`, `hub`; pinned by `TestProjectApp_UpgradeAndRollback_AC3_AC4`)

**Base Permission:** `project.update`

**Resource Resolver:** project-from-url

**Effects:** `update-resource`

### Audit

- **Event Type:** `project.app.upgrade`
- **Context Fields:** actor_id, project_id
- **Before Fields:** from_commit, from_digest
- **After Fields:** to_commit, to_digest, hook_changed, bin_changed
- **Atomic:** No
- **Non-Atomic Justification:** Structured slog audit event emitted immediately after CAS binding commit (matching project.import and project.app.install).

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestProjectApp_UpgradeAndRollback_AC3_AC4`

---

## project.app.rollback

**Domain:** project

**Description:** Plan or apply a Scion Application rollback from retained binding history (human-only; 404 while project.applications or project.template_bundles is off)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/projects/{id}/app/rollback` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `project_path`; boundaries `project`, `hub`; pinned by `TestProjectApp_UpgradeAndRollback_AC3_AC4`)

**Base Permission:** `project.update`

**Resource Resolver:** project-from-url

**Effects:** `update-resource`

### Audit

- **Event Type:** `project.app.rollback`
- **Context Fields:** actor_id, project_id
- **Before Fields:** from_commit, from_digest
- **After Fields:** to_commit, to_digest, hook_changed, bin_changed
- **Atomic:** No
- **Non-Atomic Justification:** Structured slog audit event emitted immediately after CAS binding commit (matching project.import and project.app.install).

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestProjectApp_UpgradeAndRollback_AC3_AC4`

---

## project.app.detach

**Domain:** project

**Description:** Detach a Scion Application binding from a project, clearing managed_by on all app rows in one transaction (human-only; 404 while project.applications or project.template_bundles is off)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/projects/{id}/app/detach` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `project_path`; boundaries `project`, `hub`; pinned by `TestProjectApp_AllKindsGuardsAndDetach_AC8`)

**Base Permission:** `project.update`

**Resource Resolver:** project-from-url

**Effects:** `delete-resource`

### Audit

- **Event Type:** `project.app.detach`
- **Context Fields:** actor_id, project_id
- **Before Fields:** from_commit, from_digest
- **Atomic:** No
- **Non-Atomic Justification:** Structured slog audit event emitted immediately after transactional DetachProjectApp commit (matching project.import and project.app.install).

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestProjectApp_AllKindsGuardsAndDetach_AC8`

---

## project.app.sync

**Domain:** project

**Description:** Plan or apply a workstation-local Scion Application re-snapshot from disk (human-only; workstation-only; 404 while project.applications or project.template_bundles is off)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/projects/{id}/app/sync` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `project_path`; boundaries `project`, `hub`; pinned by `TestProjectApp_LocalSyncAndHostedRefusal_P85`)

**Base Permission:** `project.update`

**Resource Resolver:** project-from-url

**Effects:** `update-resource`

### Audit

- **Event Type:** `project.app.sync`
- **Context Fields:** actor_id, project_id
- **Before Fields:** from_commit, from_digest
- **After Fields:** to_commit, to_digest, hook_changed, bin_changed
- **Atomic:** No
- **Non-Atomic Justification:** Structured slog audit event emitted immediately after CAS binding commit (matching project.import and project.app.upgrade).

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestProjectApp_LocalSyncAndHostedRefusal_P85`

---

## schedule.event.list

**Domain:** schedule

**Description:** List scheduled events or recurring schedules in a project

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/projects/{projectId}/scheduled-events` |
| http_route | GET | `/api/v1/projects/{projectId}/schedules` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `project_path`; boundaries `project`, `hub`)

**Base Permission:** `scheduled_event.list`

**Resource Resolver:** project-from-url

**Effects:** `list-scoped`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`

---

## schedule.event.read

**Domain:** schedule

**Description:** Read a scheduled event, a recurring schedule or a schedule's run history

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/projects/{projectId}/scheduled-events/{id}` |
| http_route | GET | `/api/v1/projects/{projectId}/scheduled-events/{id}/output` |
| http_route | GET | `/api/v1/projects/{projectId}/schedules/{id}` |
| http_route | GET | `/api/v1/projects/{projectId}/schedules/{id}/history` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `project_path`; boundaries `project`, `hub`)

**Base Permission:** `scheduled_event.read`

**Resource Resolver:** project-from-url

**Effects:** `read-one`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`

---

## schedule.event.create

**Domain:** schedule

**Description:** Create a scheduled event or recurring schedule of any event type. A user access token needs scheduled_event:create and passes the event type's target checks

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/projects/{projectId}/scheduled-events` |
| http_route | POST | `/api/v1/projects/{projectId}/schedules` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `project_path`; boundaries `project`, `hub`)

**Base Permission:** `scheduled_event.create`

**Resource Resolver:** project-from-url

**Effects:** `create-resource`, `grant-authority`

### Delegation

- **Kind:** `non_amplification`
- Only the dispatch_agent event type grants authority. Authoring any event type records the author's frozen effect ceiling (revisionAuthorityCeiling); a dispatch_agent event or schedule then creates an agent at fire time, with a delegation edge from the recorded principal, after CanDelegate for that principal. A message event or schedule grants no authority. Effects are listed per operation, not per event type, so grant-authority is listed for the whole operation

### Audit

- **Event Type:** `agent_delegation`
- **Context Fields:** actor_id
- **After Fields:** agent_id, can_delegate_result
- **Atomic:** No
- **Non-Atomic Justification:** The authoring write records no mutation audit record: it stores the initiator attribution and the frozen effect ceiling on the event or schedule row in the same insert. The agent_delegation record is written when a dispatch_agent event fires, in the agent-create transaction with the agent row and its delegation edge. A message event writes none

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestScheduleAuthoringToken_RequiresCreateSelector`

---

## schedule.event.update

**Domain:** schedule

**Description:** Update or resume a recurring schedule of any event type. A user access token needs scheduled_event:update and passes the event type's target checks

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | PATCH | `/api/v1/projects/{projectId}/schedules/{id}` |
| http_route | POST | `/api/v1/projects/{projectId}/schedules/{id}/resume` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `project_path`; boundaries `project`, `hub`)

**Base Permission:** `scheduled_event.update`

**Resource Resolver:** project-from-url

**Effects:** `update-resource`, `grant-authority`

### Delegation

- **Kind:** `non_amplification`
- Only the dispatch_agent event type grants authority. A resume, and an update that changes the event type, payload, cron expression or enables the schedule, records the caller's initiator attribution and frozen effect ceiling (revisionAuthorityCeiling) in place of the stored ones; an update that changes none of those fields records neither. An update can switch a schedule to dispatch_agent. A dispatch_agent schedule then creates an agent at fire time, with a delegation edge from the recorded principal, after CanDelegate for that principal. A message schedule grants no authority. Effects are listed per operation, not per event type, so grant-authority is listed for the whole operation

### Audit

- **Event Type:** `agent_delegation`
- **Context Fields:** actor_id
- **After Fields:** agent_id, can_delegate_result
- **Atomic:** No
- **Non-Atomic Justification:** The update or resume write records no mutation audit record: it stores the initiator attribution and the frozen effect ceiling on the schedule row in the same conditional update that bumps its authorization revision. The agent_delegation record is written when a dispatch_agent schedule fires, in the agent-create transaction with the agent row and its delegation edge. A message schedule writes none

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestScheduleResumeToken_RechecksTarget`

---

## schedule.event.pause

**Domain:** schedule

**Description:** Pause a recurring schedule. Pausing only stops future runs, so a token with scheduled_event:update is admitted

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/projects/{projectId}/schedules/{id}/pause` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `project_path`; boundaries `project`, `hub`)

**Base Permission:** `scheduled_event.update`

**Resource Resolver:** project-from-url

**Effects:** `update-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestSchedulePause_AdmitsTokenWithUpdateSelector`

---

## schedule.event.run

**Domain:** schedule

**Description:** Trigger an immediate manual run of a recurring schedule of any event type. Inserts a manual scheduled event carrying the caller's live attribution and ceiling without changing the schedule row's cron timing, status, or stored attribution, and fires it (delivering a message, starting an exec run, or dispatching an agent). A user access token needs scheduled_event:update and passes the event type's target checks

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/projects/{projectId}/schedules/{id}/run` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `project_path`; boundaries `project`, `hub`)

**Base Permission:** `scheduled_event.update`

**Resource Resolver:** project-from-url

**Effects:** `create-resource`, `grant-authority`, `emit-external-effect`

### Delegation

- **Kind:** `non_amplification`
- Only the dispatch_agent event type grants authority. Triggering a manual run of any event type records the caller's live initiator attribution and frozen effect ceiling (revisionAuthorityCeiling) on the inserted manual scheduled event row, leaving the schedule row's stored attribution and authorization revision untouched. A dispatch_agent manual run immediately creates an agent with a delegation edge from the caller's recorded principal, after CanDelegate for that principal. A message or exec manual run grants no authority. Effects are listed per operation, not per event type, so grant-authority is listed for the whole operation

### Audit

- **Event Type:** `agent_delegation`
- **Context Fields:** actor_id
- **After Fields:** agent_id, can_delegate_result
- **Atomic:** No
- **Non-Atomic Justification:** The manual event insert records no mutation audit record: it stores the caller's initiator attribution and frozen effect ceiling on the manual event row (leaving the schedule row untouched). When a dispatch_agent manual run fires, the agent_delegation record is written in the agent-create transaction with the agent row and its delegation edge; message and exec manual runs record their outcome on the manual scheduled event row and write no agent_delegation audit record

### External Effect Policy

- **Delivery:** `fire_and_forget`
- **Failure Mode:** `log_and_continue`
- **Idempotency:** manual scheduled event ID; per-replica manualScheduleRuns mutex rejects concurrent manual runs on the same schedule with 409 conflict, and exec runs additionally acquire a DB overlap lease
- **Retry:** no automatic retry — each manual run fires once (synchronously with context.WithoutCancel, or in a tracked detached goroutine for wake/exec) and records fired/failed status on the manual event row
- **Auth Before Emit:** Yes

**Denial Codes:** `forbidden`, `conflict`

### Tests

- `pkg/hub:TestScheduleRunNow_UsesRunnerAttributionAndCeilingNotAuthor`
- `pkg/hub:TestScheduleRunNow_AuthoringCredentialGateRefused`
- `pkg/hub/scheduler:TestScheduleRunNow_AuthzAndCrossProjectIsolation`
- `pkg/hub:TestScheduleRunNow_ExecCaptureOutputAndAuthz`
- `pkg/hub/scheduler:TestScheduleRunNow_DispatchAgentAuthzDenied`
- `pkg/hub/scheduler:TestScheduleRunNow_MessageAuthzDenied`

---

## schedule.event.delete

**Domain:** schedule

**Description:** Cancel a scheduled event or delete a recurring schedule

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | DELETE | `/api/v1/projects/{projectId}/scheduled-events/{id}` |
| http_route | DELETE | `/api/v1/projects/{projectId}/schedules/{id}` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `project_path`; boundaries `project`, `hub`)

**Base Permission:** `scheduled_event.delete`

**Resource Resolver:** project-from-url

**Effects:** `delete-resource`

### Audit

- **Event Type:** `schedule.event.delete`
- **Context Fields:** actor_id, project_id
- **Before Fields:** event_id
- **Atomic:** Yes

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`

---

## schedule.event.fire

**Domain:** schedule

**Description:** Fire a scheduled message, dispatch_agent or exec event, one-shot or materialized from a recurring schedule, under the authority its revision recorded. An exec fire (ptone/scion#7883, ptone/scion#7887) re-checks agent.attach on the target under the revision's ceiling (and agent.lifecycle when wake is enabled and the target is suspended) before its one exec-start; exec-start and exec-status are reached only from the scheduler's exec fire, run tracker and sweeper, never from a request

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| scheduler_job | — | `executeSchedule:dispatch_agent` |
| scheduler_job | — | `executeSchedule:exec` |
| scheduler_job | — | `executeSchedule:message` |
| scheduler_job | — | `fireEvent:dispatch_agent` |
| scheduler_job | — | `fireEvent:message` |
| scheduler_job | — | `fireEvent:exec` |
| internal_dispatch | — | `StartAgentExecRun:exec-start` |
| internal_dispatch | — | `AgentExecRunStatus:exec-status` |

**Principals:** `system`

**Credentials:** `system_internal`

**Bearer:** `non_user` (pinned by `TestScheduledFire_UsesRecordedTokenCeiling`)

**Resource Resolver:** event-project

**Effects:** `create-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestScheduledFire_UsesRecordedTokenCeiling`
- `pkg/hub:TestScheduledFire_UsesRecordedTokenBoundary`
- `pkg/hub:TestScheduledExecFire_AuthzMatrix`
- `pkg/hub:TestScheduledExecFire_HubGate`

### Exemptions

- **internal_only:** The scheduler fires the event with no request credential. resolveRecordedAuthority resolves the revision's recorded principal and credential, and the fire is bounded by the revision's recorded ceiling and boundary. The exec control routes are internal-only call sites of the exec fire: exec-start follows the full fire-time authorization; exec-status only recovers the outcome of a run already admitted, on its recorded launch (scope: scheduler fire) — waives: `base_permission`

---

## webhookendpoint.list

**Domain:** webhookendpoint

**Description:** List webhook endpoints in a project. Agent callers see only webhook endpoints they own (scope=caller)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/projects/{projectId}/webhook-endpoints` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `project_path`; boundaries `project`, `hub`)

**Base Permission:** `webhook_endpoint.list`

**Resource Resolver:** project-from-url

**Effects:** `list-scoped`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestTriggersAuthzMatrix`
- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`

---

## webhookendpoint.read

**Domain:** webhookendpoint

**Description:** Read a webhook endpoint in a project (never returns the signing secret). An agent caller reading another principal's endpoint receives the same 404 as not-found

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/projects/{projectId}/webhook-endpoints/{id}` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `project_path`; boundaries `project`, `hub`)

**Base Permission:** `webhook_endpoint.read`

**Resource Resolver:** project-from-url

**Effects:** `read-one`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestTriggersAuthzMatrix`
- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`

---

## webhookendpoint.create

**Domain:** webhookendpoint

**Description:** Create a webhook endpoint in a project, minting its one-time HMAC signing secret into a hub-scoped internal secret row. When defaultTrigger is supplied, also creates a default message trigger in the same transaction under trigger.create, webhook_endpoint.read, and message-target authoring checks

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/projects/{projectId}/webhook-endpoints` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `project_path`; boundaries `project`, `hub`)

**Base Permission:** `webhook_endpoint.create`

**Resource Resolver:** project-from-url

**Effects:** `create-resource`

### Delegation

- **Kind:** `non_amplification`
- Creating a bare webhook endpoint records only ownership and grants no deferred authority. When defaultTrigger is supplied, the default message trigger records the caller's initiator attribution and frozen effect ceiling (triggerRevisionAuthorityCeiling) in the same transaction, identical to trigger.create

### Audit

- **Event Type:** `webhook_endpoint_create`
- **Context Fields:** actor_id, project_id
- **After Fields:** endpoint_id
- **Atomic:** Yes

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestTriggersAuthzMatrix`
- `pkg/hub:TestWebhookEndpointCRUD_SecretLifecycleAndCascadePause`
- `pkg/hub:TestWebhookEndpointCreate_DefaultTrigger`
- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`

---

## webhookendpoint.update

**Domain:** webhookendpoint

**Description:** Update a webhook endpoint's description, status (active/disabled), agent binding, auth mode, signature mode, allowProjectAgents, rate limits, body limit, or replay window. Agent callers may update only endpoints they own (and cannot modify agent binding via PATCH); bound non-owner agents receive 403 and unrelated agents receive 404. Refuses with 409 if the change would drop replay protection while active replay-protected triggers depend on the endpoint

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | PATCH | `/api/v1/projects/{projectId}/webhook-endpoints/{id}` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `project_path`; boundaries `project`, `hub`)

**Base Permission:** `webhook_endpoint.update`

**Resource Resolver:** project-from-url

**Effects:** `update-resource`

### Audit

- **Event Type:** `webhook_endpoint_update`
- **Context Fields:** actor_id, project_id
- **After Fields:** endpoint_id
- **Atomic:** Yes

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestWebhookEndpointUpdateAndDisable`
- `pkg/hub:TestWebhookEndpointBoundAgentAccess`
- `pkg/hub:TestWebhookEndpointPatch_ReplayProtectionAndLimits`
- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`

---

## webhookendpoint.rotatesecret

**Domain:** webhookendpoint

**Description:** Rotate a webhook endpoint's HMAC signing secret, writing version n+1 before bumping secret_version and keeping version n valid for a 24h grace window. Returns the new secret once. Agent callers may rotate only endpoints they own

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/projects/{projectId}/webhook-endpoints/{id}/rotate-secret` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `project_path`; boundaries `project`, `hub`)

**Base Permission:** `webhook_endpoint.update`

**Resource Resolver:** project-from-url

**Effects:** `update-resource`

### Audit

- **Event Type:** `webhook_endpoint_rotate_secret`
- **Context Fields:** actor_id, project_id
- **After Fields:** endpoint_id
- **Atomic:** Yes

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestWebhookEndpointSecretRotation_GraceWindowAndMaintenance`
- `pkg/hub:TestWebhookEndpointBoundAgentAccess`
- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`

---

## webhookendpoint.send

**Domain:** webhookendpoint

**Description:** Send an authenticated webhook event to a hub_token-mode endpoint on POST /api/v1/hooks/{id}. Handler-internal entry point: the route itself stays exempt for the anonymous HMAC posture via isWebhookIngressRequest, while requests carrying a credential are validated by UnifiedAuthMiddleware and authorized here via webhookEndpointAccessDecision(send)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| internal_dispatch | — | `authorizeWebhookIngressHubToken:hub_token` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `project_path`; boundaries `project`, `hub`)

**Base Permission:** `webhook_endpoint.send`

**Resource Resolver:** project-from-endpoint

**Effects:** `create-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestWebhookIngress_HubTokenAuthMatrix`

---

## webhookendpoint.testsend

**Domain:** webhookendpoint

**Description:** Send a hub-signed (or hub_token-authenticated) live test webhook event in-process through the real webhook ingress verifier, marked with attributes.test=true, test_by, remote_ip=internal, and a test-<uuid> delivery ID. Requires confirm:true and the webhook_endpoint.send decision

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/projects/{projectId}/webhook-endpoints/{id}/test-send` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `project_path`; boundaries `project`, `hub`)

**Base Permission:** `webhook_endpoint.send`

**Resource Resolver:** project-from-url

**Effects:** `create-resource`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestWebhookEndpointTestSend_AuthzMatrix`
- `pkg/hub:TestWebhookEndpointTestSend_EndToEnd_AllModes`
- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`

---

## webhookendpoint.delete

**Domain:** webhookendpoint

**Description:** Delete a webhook endpoint, removing its hub-scoped internal signing secret rows and pausing dependent triggers with status_reason=source_deleted. An agent caller targeting another principal's endpoint receives the same 404 as not-found

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | DELETE | `/api/v1/projects/{projectId}/webhook-endpoints/{id}` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `project_path`; boundaries `project`, `hub`)

**Base Permission:** `webhook_endpoint.delete`

**Resource Resolver:** project-from-url

**Effects:** `delete-resource`

### Audit

- **Event Type:** `webhook_endpoint_delete`
- **Context Fields:** actor_id, project_id
- **Before Fields:** endpoint_id
- **Atomic:** Yes

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestTriggersAuthzMatrix`
- `pkg/hub:TestWebhookEndpointCRUD_SecretLifecycleAndCascadePause`
- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`

---

## trigger.list

**Domain:** trigger

**Description:** List triggers, trigger events, or trigger fires in a project. Agent callers see only triggers they hold, fires of triggers they hold, and events received on endpoints they own or fired by triggers they hold (scope=caller)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/projects/{projectId}/triggers` |
| http_route | GET | `/api/v1/projects/{projectId}/trigger-events` |
| http_route | GET | `/api/v1/projects/{projectId}/trigger-fires` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `project_path`; boundaries `project`, `hub`)

**Base Permission:** `trigger.list`

**Resource Resolver:** project-from-url

**Effects:** `list-scoped`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestTriggersAuthzMatrix`
- `pkg/hub/triggerhandlers:TestTriggerEventsAndHistory_AuthzMatrix`
- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`

---

## trigger.read

**Domain:** trigger

**Description:** Read a trigger definition, a trigger's fire history, a trigger event, or the project's admitted trigger match-rule dialects. An agent caller reading an event it neither received on its own endpoint nor fired through a trigger it holds receives the same 404 as not-found

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/projects/{projectId}/triggers/dialects` |
| http_route | GET | `/api/v1/projects/{projectId}/triggers/{id}` |
| http_route | GET | `/api/v1/projects/{projectId}/triggers/{id}/history` |
| http_route | GET | `/api/v1/projects/{projectId}/trigger-events/{id}` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `project_path`; boundaries `project`, `hub`)

**Base Permission:** `trigger.read`

**Resource Resolver:** project-from-url

**Effects:** `read-one`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestTriggersAuthzMatrix`
- `pkg/hub/triggerhandlers:TestTriggerEventsAndHistory_AuthzMatrix`
- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`

---

## trigger.render

**Domain:** trigger

**Description:** Dry-run compile and render a trigger's template slots against a stored trigger event without firing or exercising recorded authority. Requires trigger.read on the trigger and read visibility on the event (agents without visibility on the event receive 404)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/projects/{projectId}/triggers/{id}/render` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `project_path`; boundaries `project`, `hub`)

**Base Permission:** `trigger.read`

**Resource Resolver:** project-from-url

**Effects:** `read-one`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestTriggerRender`
- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`

---

## trigger.simulate

**Domain:** trigger

**Description:** Dry-run evaluate a project's triggers against a stored trigger event without firing, claiming, or enqueuing. Requires trigger.read on the project and read visibility on the event (agents without visibility on the event receive 404); includeValues defaults to true for users and false for agents

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/projects/{projectId}/triggers/simulate` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `project_path`; boundaries `project`, `hub`)

**Base Permission:** `trigger.read`

**Resource Resolver:** project-from-url

**Effects:** `read-one`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestTriggerSimulate`
- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`

---

## trigger.validate

**Domain:** trigger

**Description:** Dry-run validate trigger match rules (syntax, bounds, CEL compile, System One spec shape and static declared-field check) without creating a trigger, proposal, or decision card, and without authority, D1/D2, or provider I/O. Requires trigger.read on the project and shares the per-project dry-run rate limiter with trigger.simulate

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/projects/{projectId}/triggers/validate` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `project_path`; boundaries `project`, `hub`)

**Base Permission:** `trigger.read`

**Resource Resolver:** project-from-url

**Effects:** `read-one`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestTriggerValidate`
- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`

---

## trigger.create

**Domain:** trigger

**Description:** Create an event trigger in a project. Webhook triggers resolve source.id through webhookEndpointAccessDecision(read); GitHub triggers (source.kind=github, source.id="") require hub.github_triggers and an authorized GitHub App association on the project; a github.comment action or a dispatch_agent action with ackComment requires github_trigger.comment (users only in Stage 3; agents cannot author github.comment triggers or ackComment because github_trigger.comment has no agent scope); a react action (chat source only, requires web.chat_reactions) requires trigger.react_as_agent (project-admin/owner/hub-admin/super-admin users only; agents cannot author react triggers); all actions pass their target checks. When hub.rule_proposals is enabled, agent creates outside the keep_direct carve-out return 202 Accepted with a pending rule proposal

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/projects/{projectId}/triggers` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `project_path`; boundaries `project`, `hub`)

**Base Permission:** `trigger.create`

**Resource Resolver:** project-from-url

**Effects:** `create-resource`

### Delegation

- **Kind:** `non_amplification`
- Authoring a trigger records the author's initiator attribution and frozen effect ceiling (triggerRevisionAuthorityCeiling) on the trigger row. A message trigger grants no authority; a dispatch_agent trigger requires agent.create and CanDelegate within the caller's role ceiling and creates agents bounded by the recorded principal's current authority and frozen ceiling (when agentRole is omitted and resolved githubToken is installation, the role resolves via the installation default ladder — project setting defaultInstallationAgentRole (projectSettingDefaultInstallationAgentRole), then hub agent_defaults.default_installation_agent_role, then baseline — capped by existing ceilings and stored with agentRoleSource); a github.comment action or a dispatch_agent action with ackComment requires github_trigger.comment (users only in Stage 3; agents are refused because github_trigger.comment has no agent scope); a react action requires trigger.react_as_agent (users only; agents are refused because trigger.react_as_agent has no agent scope) and fires hub-minted reactions attributed to the hub-resolved addressee agent with trigger provenance

### Audit

- **Event Type:** `trigger_create`
- **Context Fields:** actor_id, project_id
- **After Fields:** trigger_id, revision_after
- **Atomic:** Yes

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestTriggersAuthzMatrix`
- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`

---

## trigger.update

**Domain:** trigger

**Description:** Update or resume a trigger in a project. Agents cannot directly PATCH triggers; resume and dispatch-affecting updates re-validate the source (webhook endpoint read access or authorized GitHub App association) and action target (a github.comment action or a dispatch_agent action with ackComment requires github_trigger.comment, users only in Stage 3; a react action requires trigger.react_as_agent, users only) and record the caller's attribution and frozen ceiling. When hub.rule_proposals is enabled, agent PATCHes (and agent resumes outside keep_direct) on readable targets return 202 Accepted with a pending rule proposal

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | PATCH | `/api/v1/projects/{projectId}/triggers/{id}` |
| http_route | POST | `/api/v1/projects/{projectId}/triggers/{id}/resume` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `project_path`; boundaries `project`, `hub`)

**Base Permission:** `trigger.update`

**Resource Resolver:** project-from-url

**Effects:** `update-resource`

### Delegation

- **Kind:** `non_amplification`
- A resume, and an update that changes the source, match rules, action, subject rules or status, records the caller's initiator attribution and frozen effect ceiling (triggerRevisionAuthorityCeiling) in place of the stored ones; a metadata-only update changes neither. A message trigger grants no authority; a dispatch_agent trigger requires agent.create and CanDelegate within the caller's role ceiling; a github.comment action or a dispatch_agent action with ackComment requires github_trigger.comment (users only in Stage 3; agents have no github_trigger.comment scope); a react action requires trigger.react_as_agent (users only; agents have no trigger.react_as_agent scope) and fires hub-minted reactions attributed to the hub-resolved addressee agent with trigger provenance

### Audit

- **Event Type:** `trigger_update`
- **Context Fields:** actor_id, project_id
- **Before Fields:** trigger_id, revision_before
- **After Fields:** trigger_id, revision_after
- **Atomic:** Yes

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestTriggersAuthzMatrix`
- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`

---

## trigger.pause

**Domain:** trigger

**Description:** Pause an event trigger. Pausing only stops future fires, so a user access token with trigger:update is admitted. When hub.rule_proposals is enabled, agent pauses outside keep_direct on readable targets return 202 Accepted with a pending rule proposal

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/projects/{projectId}/triggers/{id}/pause` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `project_path`; boundaries `project`, `hub`)

**Base Permission:** `trigger.update`

**Resource Resolver:** project-from-url

**Effects:** `update-resource`

### Audit

- **Event Type:** `trigger_pause`
- **Context Fields:** actor_id, project_id
- **Before Fields:** trigger_id
- **Atomic:** Yes

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestTriggersAuthzMatrix`
- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`

---

## trigger.delete

**Domain:** trigger

**Description:** Delete an event trigger in a project. When hub.rule_proposals is enabled, agent deletes outside keep_direct on readable targets return 202 Accepted with a pending rule proposal

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | DELETE | `/api/v1/projects/{projectId}/triggers/{id}` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `project_path`; boundaries `project`, `hub`)

**Base Permission:** `trigger.delete`

**Resource Resolver:** project-from-url

**Effects:** `delete-resource`

### Audit

- **Event Type:** `trigger_delete`
- **Context Fields:** actor_id, project_id
- **Before Fields:** trigger_id
- **Atomic:** Yes

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestTriggersAuthzMatrix`
- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`

---

## trigger.proposals.read

**Domain:** trigger

**Description:** List or inspect rule proposals in a project (gated by hub.rule_proposals). Users need trigger.create (readers without trigger.create cannot view proposed content); proposing agents see only their own proposals. Exec action argv is redacted unless the caller holds live agent.attach on the target

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/projects/{projectId}/rule-proposals` |
| http_route | GET | `/api/v1/projects/{projectId}/rule-proposals/{id}` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `project_path`; boundaries `project`, `hub`)

**Base Permission:** `trigger.create`

**Resource Resolver:** project-from-url

**Effects:** `list-scoped`, `read-one`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestRuleProposals_ReadAndLifecycle`
- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`

---

## trigger.proposals.approve

**Domain:** trigger

**Description:** Approve a pending rule proposal in a project (gated by hub.rule_proposals). Users only, holding trigger.create (plus verb permission); atomically verifies digest, base revision and projection digest, re-validates and re-attributes via the shared trigger authoring cores (keeping prior principal on metadata-only edits), applies the stored bytes, and transitions pending to approved. A supplied digest mismatch marks the proposal stale (equivalent to rejecting)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/projects/{projectId}/rule-proposals/{id}/approve` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `project_path`; boundaries `project`, `hub`)

**Base Permission:** `trigger.create`

**Resource Resolver:** project-from-url

**Effects:** `create-resource`, `update-resource`

### Audit

- **Event Type:** `rule_proposal_approve`
- **Context Fields:** actor_id, project_id
- **After Fields:** proposal_id, proposer_id, approver_id, decision, content_digest
- **Atomic:** Yes

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestRuleProposalOracle_ConcurrentApprovalsSingleWinner`
- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`

---

## trigger.proposals.reject

**Domain:** trigger

**Description:** Reject a pending rule proposal in a project without mutating any trigger (gated by hub.rule_proposals). Users only, holding trigger.create

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/projects/{projectId}/rule-proposals/{id}/reject` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `project_path`; boundaries `project`, `hub`)

**Base Permission:** `trigger.create`

**Resource Resolver:** project-from-url

**Effects:** `update-resource`

### Audit

- **Event Type:** `rule_proposal_reject`
- **Context Fields:** actor_id, project_id
- **After Fields:** proposal_id, proposer_id, approver_id, decision, content_digest
- **Atomic:** Yes

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestRuleProposals_ReadAndLifecycle`
- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`

---

## trigger.proposals.withdraw

**Domain:** trigger

**Description:** Withdraw a pending rule proposal submitted by the calling agent (gated by hub.rule_proposals)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/projects/{projectId}/rule-proposals/{id}/withdraw` |

**Principals:** `agent`

**Credentials:** `agent_jwt`

**Bearer:** `non_user`

**Base Permission:** `trigger.read`

**Resource Resolver:** project-from-url

**Effects:** `update-resource`

### Audit

- **Event Type:** `rule_proposal_withdraw`
- **Context Fields:** actor_id, project_id
- **After Fields:** proposal_id, proposer_id, decision, content_digest
- **Atomic:** Yes

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestRuleProposals_ReadAndLifecycle`
- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`

---

## trigger.fire

**Domain:** trigger

**Description:** Fire a matched event trigger's message, dispatch_agent, github.comment, or react action through the shared fire core under the authority recorded by the trigger's current revision; a dispatch_agent fire re-checks agent.create, CanDelegate, the frozen ceiling and standing, and creates the agent under the recorded principal; a react fire re-checks trigger.react_as_agent (user principal, frozen ceiling, live Decide), web.chat_reactions, and live conversation/addressee-agent standing before writing a hub-minted reaction attributed to the addressee agent with trigger provenance

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| scheduler_job | — | `triggerDrainer:message` |
| scheduler_job | — | `triggerRetryDrainer:message` |
| scheduler_job | — | `sendAgentFireNotification:message` |
| scheduler_job | — | `triggerDrainer:dispatch_agent` |
| scheduler_job | — | `triggerDrainer:exec` |
| scheduler_job | — | `triggerDrainer:github.comment` |
| scheduler_job | — | `triggerDrainer:react` |

**Principals:** `system`

**Credentials:** `system_internal`

**Bearer:** `non_user` (pinned by `TestScheduledFire_UsesRecordedTokenCeiling`)

**Resource Resolver:** event-project

**Effects:** `create-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestTriggerDispatchE2E_RevokedAuthorityRecordsRefusedFire`
- `pkg/hub:TestScheduledFire_UsesRecordedTokenCeiling`
- `pkg/hub:TestTriggerDispatchAgent_EndToEndWebhookToAgent`
- `pkg/hub:TestTriggerDispatchAgent_RenderRefusalAndCollisionMatrix`

### Exemptions

- **internal_only:** The trigger.event durable queue drainer fires matched triggers with no request credential. fireAction resolves the trigger revision's recorded principal and credential via resolveRecordedAuthority, and every fire is bounded by the revision's recorded ceiling, boundary, and live standing (scope: trigger drainer fire) — waives: `base_permission`

---

## artifact.read

**Domain:** artifact

**Description:** Read an artifact's metadata or file bytes, one by one or as a zip of a version (owner, home-project readers via the scope grant, or principal grants); unreadable artifacts answer 404

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/artifacts/{id}` |
| http_route | GET | `/api/v1/artifacts/{id}/files/{path}` |
| http_route | GET | `/api/v1/artifacts/{id}/versions/{seq}/files/{path}` |
| http_route | GET | `/api/v1/artifacts/{id}/versions/{seq}/archive` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `artifact_record`; boundaries `project`, `hub`; pinned by `TestArtifactsUserAccessTokensAreBounded`)

**Base Permission:** `artifact.read`

**Resource Resolver:** artifact-home-project

**Effects:** `read-one`

**Denial Codes:** `not_found`

### Tests

- `pkg/hub:TestArtifactsTwoAgentsSameProject`

---

## artifact.list

**Domain:** artifact

**Description:** List the artifacts the caller owns, holds a grant on, or that are shared to a project it is a member of (?mine=1); each row passes the artifact.read check, so an artifact the caller cannot read is omitted, never denied

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/artifacts` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `artifact_record`; boundaries `project`, `hub`; pinned by `TestArtifactsListUserAccessTokensAreBounded`)

**Base Permission:** `artifact.read`

**Resource Resolver:** artifact-home-project

**Effects:** `list-scoped`

**Denial Codes:** `not_found`

### Tests

- `pkg/hub:TestArtifactsListMine`

---

## artifact.create

**Domain:** artifact

**Description:** Create an artifact homed in a project (the caller's own, or ?scope=): a single file published at once (?name=), or a manifest that starts a pending first version (JSON body), whose files are then uploaded and finalized through the artifact.version.upload and artifact.version.finalize routes

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/artifacts` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `project_query`; boundaries `project`, `hub`; pinned by `TestArtifactsUserAccessTokensAreBounded`)

**Base Permission:** `artifact.create`

**Resource Resolver:** project-from-query

**Effects:** `create-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestArtifactsTwoAgentsSameProject`

---

## artifact.update

**Domain:** artifact

**Description:** Set or clear an artifact's expiry, or move it to another home project (PATCH); a move also requires artifact.create in the target project and cross-project sharing on; it removes the old home project's grant, so that project's members lose read unless another grant covers them, and gives the target project a read grant unless it already holds a scope grant (an admin one is refused with 409 home_admin_grant); a steward may change the expiry but a move from it is refused with 403 steward_action_not_allowed

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | PATCH | `/api/v1/artifacts/{id}` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `artifact_record`; boundaries `project`, `hub`; pinned by `TestArtifactsManageAndVersionRoutesUserAccessTokensAreBounded`)

**Base Permission:** `artifact.manage`

**Resource Resolver:** artifact-home-project

**Effects:** `update-resource`

### Audit

- **Event Type:** `artifact_event (expiry_set, expiry_cleared, moved)`
- **Context Fields:** artifact_id, actor_kind, actor_ref, authority
- **Before Fields:** oldExpiresAt, fromScope, droppedGrantId
- **After Fields:** newExpiresAt, toScope
- **Atomic:** Yes

**Denial Codes:** `not_found`, `forbidden`, `cross_project_sharing_disabled`, `steward_action_not_allowed`

### Tests

- `pkg/hub:TestArtifactsGrantsOnRoutes`
- `pkg/hub:TestArtifactStewardOnRoutes`
- `pkg/artifacts:TestPatchExpiry`
- `pkg/artifacts:TestPatchRehome`
- `pkg/artifacts:TestStewardBoundedTable`
- `pkg/artifacts:TestStewardRaceAnswersNotFound`

---

## artifact.transfer

**Domain:** artifact

**Description:** Transfer ownership of an agent-owned artifact to another eligible agent in the same project (POST /{id}/transfer; ptone/scion#9337, ptone/scion#12576); 404 while hub.artifacts_transfer is off or caller cannot read; admits either a user principal with an interactive session or dev credential holding a steward clause (project-owner via artifact.steward, or delegator; live owners require caller control) or the artifact's current owning agent transferring to a live direct delegation child it created; target must be live, same project, controlled/direct-child, in good standing, and have a resolvable provenance root

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/artifacts/{id}/transfer` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `agent_jwt`

**Bearer:** `session_only` (reason `GOV_PENDING`)

**Base Permission:** `artifact.manage`

**Resource Resolver:** artifact-home-project

**Effects:** `update-resource`, `change-authority`

### Delegation

- **Kind:** `conditional_on_increase`
- Steward transfers agent-owned artifact to another agent the caller controls, or the owning agent transfers its own artifact to a direct delegation child it created, in the same project; target agent gains owner write authority and its provenance root becomes the recorded sponsor

**Authority Evaluation:** `before_and_after`

### Audit

- **Event Type:** `artifact_event (owner_transferred)`
- **Context Fields:** artifact_id, actor_kind, actor_ref, authority
- **Before Fields:** from, formerSponsor
- **After Fields:** to, sponsor, keyCleared
- **Atomic:** Yes

**Denial Codes:** `not_found`, `forbidden`, `transfer_not_allowed`, `owner_live`, `target_ineligible`, `owner_changed`, `key_conflict`

### Tests

- `pkg/artifacts:TestTransferAuthorizationMatrix`
- `pkg/hub:TestArtifactTransferRoutes`

---

## artifact.transfer.targets

**Domain:** artifact

**Description:** List eligible target agents for ownership transfer of an agent-owned artifact (GET /{id}/transfer-targets; ptone/scion#9337, ptone/scion#12576); 404 while hub.artifacts_transfer is off or caller cannot read; admits session-only stewards (with live-owner check) and the artifact's current owning agent (listing eligible direct delegation children)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/artifacts/{id}/transfer-targets` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `agent_jwt`

**Bearer:** `session_only` (reason `GOV_PENDING`)

**Base Permission:** `artifact.manage`

**Resource Resolver:** artifact-home-project

**Effects:** `list-scoped`

**Denial Codes:** `not_found`, `forbidden`, `transfer_not_allowed`, `owner_live`

### Tests

- `pkg/artifacts:TestTransferTargetsRoute`
- `pkg/hub:TestArtifactTransferRoutes`

---

## artifact.grant.list

**Domain:** artifact

**Description:** List an artifact's principal and scope grants, home grant first, with whether cross-project sharing is on

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/artifacts/{id}/grants` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `artifact_record`; boundaries `project`, `hub`; pinned by `TestArtifactsManageAndVersionRoutesUserAccessTokensAreBounded`)

**Base Permission:** `artifact.manage`

**Resource Resolver:** artifact-home-project

**Effects:** `list-scoped`

**Denial Codes:** `not_found`, `forbidden`

### Tests

- `pkg/hub:TestArtifactsGrantsOnRoutes`
- `pkg/artifacts:TestGrantsAdminGate`
- `pkg/artifacts:TestStewardBoundedTable`

---

## artifact.grant.put

**Domain:** artifact

**Description:** Give a user, agent or project read, write or admin on an artifact, or a user review, or change an existing grant's permission (POST); a steward (on an artifact owned by an agent: an owner of its home project, or the agent's delegating user who reads in the home project) gives read, review or write, and an admin grant from it is refused with 403 steward_action_not_allowed; every other caller that can read the artifact is refused with the same 403 before its body is read, and an accepted request can still answer 409 too_many_grants, or 404 when the artifact went away meanwhile; with notify, may write one hub notification (artifact.grant.notify)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/artifacts/{id}/grants` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `artifact_record`; boundaries `project`, `hub`; pinned by `TestArtifactsManageAndVersionRoutesUserAccessTokensAreBounded`)

**Base Permission:** `artifact.manage`

**Resource Resolver:** artifact-home-project

**Effects:** `grant-authority`

### Delegation

- **Kind:** `non_amplification`
- A manager (the owner or an admin grantee) grants at most admin, the level it holds, and admin is never given to the home project's grant; a steward grants at most write (no stored admin grant can outlive its computed authority), decided from roles, the delegating user recorded on the artifact and, when none is recorded, the delegation chain (StewardClause), never from grants the caller holds

### Audit

- **Event Type:** `artifact_event (grant_created, grant_changed)`
- **Context Fields:** artifact_id, actor_kind, actor_ref, authority
- **Before Fields:** oldPermission
- **After Fields:** grantId, subjectKind, subjectRef, permission, newPermission
- **Atomic:** Yes

**Denial Codes:** `not_found`, `forbidden`, `cross_project_sharing_disabled`, `steward_action_not_allowed`

### Tests

- `pkg/hub:TestArtifactsGrantsOnRoutes`
- `pkg/artifacts:TestGrantsAdminGate`
- `pkg/artifacts:TestPutGrantNonAdministratorUniform403`
- `pkg/hub:TestArtifactStewardOnRoutes`
- `pkg/artifacts:TestStewardBoundedTable`
- `pkg/artifacts:TestStewardEvents`
- `pkg/artifacts:TestStoreCreationEvents`
- `pkg/artifacts:TestMigration0014ReviewLadder`
- `pkg/artifacts:TestGrantWritesAllowlist`
- `pkg/artifacts:TestPutGrantEventFaultRollsBack`

---

## artifact.grant.notify

**Domain:** artifact

**Description:** Ask for review: with notify on an artifact grant to a user (POST, body notify true), write one hub notification to that user after the grant commits, naming the granter and the level, never the artifact's title or any request text; only an artifact manager or steward on an interactive, unscoped user session (the scheduled-send gate) sends it, only to an active user the caller may read, only when the grant raises the user's level; at most 30 per hour per requester (burst 10) and 600 per hour in all (burst 60); a refusal never blocks the grant and answers notifySkipped (self, not_permitted, unavailable, not_raised, rate_limited)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/artifacts/{id}/grants` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `INTERACTIVE_STATE`)

**Base Permission:** `artifact.manage`

**Resource Resolver:** artifact-home-project

**Effects:** `create-resource`

**Denial Codes:** `not_found`, `forbidden`

### Tests

- `pkg/hub:TestArtifactsGrantNotifyOnRoutes`
- `pkg/hub:TestGrantNotifyGate`
- `pkg/hub:TestArtifactGrantNotifyCatalogEntry`
- `pkg/hub:TestGrantNotifyTokenOnRoute`
- `pkg/artifacts:TestGrantNotifyOrder`

---

## artifact.grant.delete

**Domain:** artifact

**Description:** Remove one grant from an artifact; the home project's grant cannot be removed

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | DELETE | `/api/v1/artifacts/{id}/grants/{grantId}` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `artifact_record`; boundaries `project`, `hub`; pinned by `TestArtifactsManageAndVersionRoutesUserAccessTokensAreBounded`)

**Base Permission:** `artifact.manage`

**Resource Resolver:** artifact-home-project

**Effects:** `revoke-authority`

### Governance

- **Kind:** domain_specific
- Only the artifact's managers (its owner or an admin grantee, a user whose credential permits artifact.manage in the home project) and, on an artifact owned by an agent, its stewards remove its grants; the home project's grant is refused (409 home_grant)
- **Callback:** `pkg/artifacts.(*Service).adminAuthorityWith`

### Audit

- **Event Type:** `artifact_event (grant_removed)`
- **Context Fields:** artifact_id, actor_kind, actor_ref, authority
- **Before Fields:** grantId, subjectKind, subjectRef, permission
- **Atomic:** Yes

**Denial Codes:** `not_found`, `forbidden`, `home_grant`

### Tests

- `pkg/hub:TestArtifactsManageAndVersionRoutesUserAccessTokensAreBounded`
- `pkg/artifacts:TestGrantsAdminGate`
- `pkg/artifacts:TestOwnerPathsRecordEvents`

---

## artifact.link.list

**Domain:** artifact

**Description:** List an artifact's unexpired share links (ids, creator, expiry; never the tokens)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/artifacts/{id}/links` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `artifact_record`; boundaries `project`, `hub`; pinned by `TestArtifactsManageAndVersionRoutesUserAccessTokensAreBounded`)

**Base Permission:** `artifact.manage`

**Resource Resolver:** artifact-home-project

**Effects:** `list-scoped`

**Denial Codes:** `not_found`, `forbidden`

### Tests

- `pkg/hub:TestArtifactsShareLinkOnRoutes`
- `pkg/artifacts:TestLinkListAndRevoke`

---

## artifact.link.create

**Domain:** artifact

**Description:** Create a share link: an unguessable token, shown once, that lets anyone holding it read the artifact's current version without signing in until it expires (at most the hub's maximum lifetime, never past the artifact's own expiry) or is revoked

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/artifacts/{id}/links` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `artifact_record`; boundaries `project`, `hub`; pinned by `TestArtifactsManageAndVersionRoutesUserAccessTokensAreBounded`)

**Base Permission:** `artifact.manage`

**Resource Resolver:** artifact-home-project

**Effects:** `grant-authority`

### Delegation

- **Kind:** `non_amplification`
- A link gives read of the current version only, which the creating manager (the owner or an admin grantee) or steward already holds; it gives no write, review or admin

### Audit

- **Event Type:** `artifact_event (link_created)`
- **Context Fields:** artifact_id, actor_kind, actor_ref, authority
- **After Fields:** linkId, expiresAt
- **Atomic:** Yes

**Denial Codes:** `not_found`, `forbidden`

### Tests

- `pkg/hub:TestArtifactsShareLinkOnRoutes`
- `pkg/artifacts:TestLinkManagePermissions`
- `pkg/artifacts:TestStewardEvents`

---

## artifact.link.revoke

**Domain:** artifact

**Description:** Revoke one share link of an artifact

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | DELETE | `/api/v1/artifacts/{id}/links/{linkId}` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `artifact_record`; boundaries `project`, `hub`; pinned by `TestArtifactsManageAndVersionRoutesUserAccessTokensAreBounded`)

**Base Permission:** `artifact.manage`

**Resource Resolver:** artifact-home-project

**Effects:** `revoke-authority`

### Governance

- **Kind:** domain_specific
- Only the artifact's managers (its owner or an admin grantee, a user whose credential permits artifact.manage in the home project) and, on an artifact owned by an agent, its stewards revoke its share links
- **Callback:** `pkg/artifacts.(*Service).adminAuthorityWith`

### Audit

- **Event Type:** `artifact_event (link_revoked)`
- **Context Fields:** artifact_id, actor_kind, actor_ref, authority
- **Before Fields:** linkId
- **Atomic:** Yes

**Denial Codes:** `not_found`, `forbidden`

### Tests

- `pkg/hub:TestArtifactsShareLinkOnRoutes`
- `pkg/artifacts:TestLinkListAndRevoke`

---

## artifact.link.reveal

**Domain:** artifact

**Description:** Explicitly reveal and decrypt the capability URL of one active share link created by the caller

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/artifacts/{id}/links/{linkId}/reveal` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `artifact_record`; boundaries `project`, `hub`; pinned by `TestArtifactsManageAndVersionRoutesUserAccessTokensAreBounded`)

**Base Permission:** `artifact.manage`

**Resource Resolver:** artifact-home-project

**Effects:** `read-secret`

### Governance

- **Kind:** domain_specific
- Requires artifact manager/steward authority (adminAuthorityWith) and link-secret authorization (canManageLinkSecret, creator-only by default)
- **Callback:** `pkg/artifacts.(*Service).adminAuthorityWith + canManageLinkSecret`

### Audit

- **Event Type:** `artifact_event (link_revealed)`
- **Context Fields:** artifact_id, actor_kind, actor_ref, authority
- **After Fields:** linkId
- **Atomic:** Yes

**Denial Codes:** `not_found`, `forbidden`

### Tests

- `pkg/artifacts:TestLinkReveal_AuthzCreatorOnlyAgentAndNonReader`
- `pkg/hub:TestArtifactsManageAndVersionRoutesUserAccessTokensAreBounded`

---

## artifact.link.extend

**Domain:** artifact

**Description:** Extend the expiry of one active share link (capped at 30 days from now and clamped to the artifact's expiry)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/artifacts/{id}/links/{linkId}/extend` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `artifact_record`; boundaries `project`, `hub`; pinned by `TestArtifactsManageAndVersionRoutesUserAccessTokensAreBounded`)

**Base Permission:** `artifact.manage`

**Resource Resolver:** artifact-home-project

**Effects:** `grant-authority`

### Delegation

- **Kind:** `non_amplification`
- Extends read-only current-version access already held by the link creator, capped at 30 days from extension and clamped to artifact expiry

### Governance

- **Kind:** domain_specific
- Requires artifact manager/steward authority (adminAuthorityWith) and link-secret authorization (canManageLinkSecret, creator-only by default)
- **Callback:** `pkg/artifacts.(*Service).adminAuthorityWith + canManageLinkSecret`

### Audit

- **Event Type:** `artifact_event (link_extended)`
- **Context Fields:** artifact_id, actor_kind, actor_ref, authority
- **Before Fields:** previousExpiresAt
- **After Fields:** linkId, expiresAt
- **Atomic:** Yes

**Denial Codes:** `not_found`, `forbidden`

### Tests

- `pkg/artifacts:TestLinkExtend_CapClampAndAuthz`
- `pkg/hub:TestArtifactsManageAndVersionRoutesUserAccessTokensAreBounded`

---

## artifact.delete

**Domain:** artifact

**Description:** Delete an artifact with its grants and share links (its files are removed after the hub's grace period); allowed for its managers (the owner or an admin grantee), on an artifact owned by an agent for its stewards (an owner of its home project, or the agent's delegating user who reads there), and, as custodian, for an admin of its home project (project.manage there), each a user whose credential permits artifact.manage in the home project

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | DELETE | `/api/v1/artifacts/{id}` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `artifact_record`; boundaries `project`, `hub`; pinned by `TestArtifactsManageAndVersionRoutesUserAccessTokensAreBounded`)

**Base Permission:** `artifact.manage`

**Resource Resolver:** artifact-home-project

**Effects:** `delete-resource`

### Audit

- **Event Type:** `artifact_event (deleted)`
- **Context Fields:** artifact_id, actor_kind, actor_ref, authority
- **Before Fields:** grantsRemoved, linksRevoked, draftsRemoved
- **Atomic:** Yes

**Denial Codes:** `not_found`, `forbidden`

### Tests

- `pkg/hub:TestArtifactDeleteOfOrphanOnRoutes`
- `pkg/artifacts:TestDeleteArtifactAllowed`
- `pkg/artifacts:TestDeleteArtifactRefused`
- `pkg/artifacts:TestStoreChangeAndEventCommitTogether`

---

## artifact.version.create

**Domain:** artifact

**Description:** Start a pending version of an artifact from a manifest; a review grantee may start review versions only

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/artifacts/{id}/versions` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `artifact_record`; boundaries `project`, `hub`; pinned by `TestArtifactsManageAndVersionRoutesUserAccessTokensAreBounded`)

**Base Permission:** `artifact.create`

**Resource Resolver:** artifact-home-project

**Effects:** `create-resource`

**Denial Codes:** `not_found`, `forbidden`, `review_only`

### Tests

- `pkg/hub:TestArtifactsTwoStepBundleOnRoutes`
- `pkg/artifacts:TestTwoStepWriteAuthorization`

---

## artifact.review.session.write

**Domain:** artifact

**Description:** Record or end the caller's own review session of an artifact (the heartbeat of a review tab, ptone/scion#6849); 404 while the hub.artifacts_open_review_check experiment is off; any caller who may start a review version passes (the write check of artifact.version.create); rate limited per principal after authorization; the row is always the caller's own; a DELETE that deletes the caller's session row writes a review_session_ended decision-log entry; the Hub keeps the row until the reaper deletes it, at least an hour after its last beat, so this includes a session that no longer counts as open; a DELETE when no such row exists writes none (both answer 204)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | PUT | `/api/v1/artifacts/{id}/review-sessions/{sid}` |
| http_route | DELETE | `/api/v1/artifacts/{id}/review-sessions/{sid}` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `artifact_record`; boundaries `project`, `hub`; pinned by `TestArtifactsManageAndVersionRoutesUserAccessTokensAreBounded`)

**Base Permission:** `artifact.create`

**Resource Resolver:** artifact-home-project

**Effects:** `create-resource`, `delete-resource`

### Audit

- **Event Type:** `artifact decision log (review_session_ended)`
- **Context Fields:** route, principal_kind, principal_id, project_id
- **Before Fields:** artifact_id
- **Atomic:** No
- **Non-Atomic Justification:** The entry is written after the store deletes the session row, outside its transaction, as for every artifact decision-log entry. The row is the caller's own presence signal: it stops counting as open at most five minutes after its last beat (sooner for an idle or outdated review) and is kept until the reaper deletes it, at least an hour after its last beat, so a lost entry loses no authority or data. The decision log rather than a durable artifact_event record is a deliberate choice for this ephemeral row only; it is not a precedent for an operation that deletes a durable resource

**Denial Codes:** `not_found`, `forbidden`, `rate_limited`, `too_many_review_sessions`

### Tests

- `pkg/hub:TestArtifactsOpenReviewOnRoutes`
- `pkg/artifacts:TestReviewSessionAuthorization`
- `pkg/artifacts:TestReviewSessionEndLogged`

---

## artifact.review.draft.list

**Domain:** artifact

**Description:** List metadata only for the caller's own saved review drafts across artifacts they can still read and review (ptone/scion#8473); 404 while the hub.artifacts_review_drafts experiment is off; draft bodies, notes and carried text are never returned, and any artifact the caller cannot read or review is omitted so no titles or metadata leak

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/artifacts/review-drafts` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `artifact_record`; boundaries `project`, `hub`; pinned by `TestArtifactsReviewDraftsListRoute`)

**Base Permission:** `artifact.create`

**Resource Resolver:** artifact-home-project

**Effects:** `list-scoped`

**Denial Codes:** `not_found`

### Tests

- `pkg/hub:TestArtifactsReviewDraftsListRoute`
- `pkg/artifacts:TestListReviewDraftsMetadataAndAccess`

---

## artifact.review.draft.read

**Domain:** artifact

**Description:** Read the caller's own saved draft review of an artifact (200 with draft null when none exists, plus currentSeq; ptone/scion#7116, ptone/scion#8470); 404 while the hub.artifacts_review_drafts experiment is off; requires review access (the readableArtifact and canWriteErr checks of artifact.version.create); the row is always keyed by the caller's own principal with no administrator, steward, owner or publisher override

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/artifacts/{id}/review-draft` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `artifact_record`; boundaries `project`, `hub`; pinned by `TestArtifactsManageAndVersionRoutesUserAccessTokensAreBounded`)

**Base Permission:** `artifact.create`

**Resource Resolver:** artifact-home-project

**Effects:** `read-one`

**Denial Codes:** `not_found`, `forbidden`

### Tests

- `pkg/hub:TestArtifactsReviewDraftsOnRoutes`
- `pkg/hub:TestArtifactsReviewDraftsAgentCreatorAndScopedTokenIsolation`
- `pkg/artifacts:TestReviewDraftAuthorizationOrder`

---

## artifact.review.draft.write

**Domain:** artifact

**Description:** Create, replace or delete the caller's own saved draft review of an artifact with optimistic rev concurrency (ptone/scion#7116, ptone/scion#8470); 404 while the hub.artifacts_review_drafts experiment is off; requires review access (the readableArtifact and canWriteErr checks of artifact.version.create); rate limited per principal (LimitDraftWrite) after authorization and before reading the request body; the row is always keyed by the caller's own principal with no override; a DELETE that deletes the caller's draft row writes a review_draft_deleted decision-log entry without content, while a DELETE when no draft exists writes none (both answer 204); draft saves never trigger review notifications

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | PUT | `/api/v1/artifacts/{id}/review-draft` |
| http_route | DELETE | `/api/v1/artifacts/{id}/review-draft` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `artifact_record`; boundaries `project`, `hub`; pinned by `TestArtifactsManageAndVersionRoutesUserAccessTokensAreBounded`)

**Base Permission:** `artifact.create`

**Resource Resolver:** artifact-home-project

**Effects:** `create-resource`, `update-resource`, `delete-resource`

### Audit

- **Event Type:** `artifact decision log (review_draft_deleted)`
- **Context Fields:** route, principal_kind, principal_id, project_id
- **Before Fields:** artifact_id
- **Atomic:** No
- **Non-Atomic Justification:** The entry is written after the store deletes the caller's draft row, outside its transaction, as for every artifact decision-log entry (version creates and finalizes included; artifact_event records only artifact lifetime, home and access changes, and never records a reviewer's private draft activity on the artifact). A draft is the caller's own private, 30-day-TTL scratch state rather than a shared resource or authority grant, and is routinely deleted by the caller immediately after submitting a review

**Denial Codes:** `not_found`, `forbidden`, `rate_limited`, `too_many_drafts`

### Tests

- `pkg/hub:TestArtifactsReviewDraftsOnRoutes`
- `pkg/hub:TestArtifactsReviewDraftsAgentCreatorAndScopedTokenIsolation`
- `pkg/artifacts:TestReviewDraftAuthorizationOrder`
- `pkg/artifacts:TestReviewDraftNoContentInLogsOrErrors`

---

## artifact.review.request.list

**Domain:** artifact

**Description:** List review requests on an artifact (ptone/scion#9296, ptone/scion#9307); 404 while the hub.artifacts_review_requests experiment is off or when the caller cannot read the artifact; publishers receive every open request and up to 50 most recent closed ones (with reviewerCanReview and inDraft for open requests when drafts are enabled); other readable callers receive only requests addressed to themselves

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/artifacts/{id}/review-requests` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `artifact_record`; boundaries `project`, `hub`; pinned by `TestArtifactsManageAndVersionRoutesUserAccessTokensAreBounded`)

**Base Permission:** `artifact.read`

**Resource Resolver:** artifact-home-project

**Effects:** `list-scoped`

**Denial Codes:** `not_found`

### Tests

- `pkg/hub:TestArtifactsReviewRequestsOnRoutes`
- `pkg/artifacts:TestListReviewRequestsPublisherAndSelfView`

---

## artifact.review.request.create

**Domain:** artifact

**Description:** Request or remind a review of an artifact from one or more users (ptone/scion#9296, ptone/scion#9306, ptone/scion#9307, ptone/scion#5548); 404 while the hub.artifacts_review_requests experiment is off; requires readableArtifact, publish access (canPublish), credential permission artifact.request_review in the artifact's home scope, and either an interactive user session (403 interactive_session_required for non-interactive user credentials before charging the limiter) or an owning agent in its own home project (403 for non-owning agents or after a move); reviewers who already can review get access=existing, user requesters who may administer raise the reviewer's grant to review (access=raised), and owning agents write a role-gated bounded review grant for reviewers reading via a home-project role (access=bounded, at most 10 bounded grants per artifact); rate limited per requester (30/h users via LimitReviewRequest, 10/h agents via LimitReviewRequestAgent)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/artifacts/{id}/review-requests` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `agent_jwt`

**Bearer:** `session_only` (reason `INTERACTIVE_STATE`)

**Base Permission:** `artifact.request_review`

**Resource Resolver:** artifact-home-project

**Effects:** `create-resource`, `update-resource`

**Denial Codes:** `not_found`, `forbidden`, `interactive_session_required`, `rate_limited`, `nothing_to_review`

### Tests

- `pkg/hub:TestArtifactsReviewRequestsOnRoutes`
- `pkg/artifacts:TestReviewRequestsAuthorization`

---

## artifact.review.request.withdraw

**Domain:** artifact

**Description:** Withdraw an open review request on an artifact (ptone/scion#9296, ptone/scion#9307); 404 while the hub.artifacts_review_requests experiment is off, when the caller cannot read the artifact, or when the request does not exist; allowed for the request's requester when their credential permits artifact.request_review in the artifact's home scope (agents may withdraw only requests they made, subject to the same check), or for the artifact owner, admin grantee, or steward via adminAuthorityWith (which requires artifact.manage in the home scope); 409 request_closed if the request is no longer open; raised grants are left in place

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/artifacts/{id}/review-requests/{rid}/withdraw` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `artifact_record`; boundaries `project`, `hub`; pinned by `TestArtifactsManageAndVersionRoutesUserAccessTokensAreBounded`)

**Base Permission:** `artifact.request_review`

**Resource Resolver:** artifact-home-project

**Effects:** `update-resource`

**Denial Codes:** `not_found`, `forbidden`, `request_closed`

### Tests

- `pkg/hub:TestArtifactsReviewRequestsOnRoutes`
- `pkg/artifacts:TestWithdrawReviewRequestPermissionsAndLifecycle`

---

## artifact.review.request.dismiss

**Domain:** artifact

**Description:** Dismiss the caller's own open review request on an artifact with an optional note (ptone/scion#9296, ptone/scion#9306); 404 while the hub.artifacts_review_requests experiment is off, when the caller's credential does not permit artifact.read in the artifact's home scope, or when no open request exists for the caller; session callers who lost read access via role or grant removal can still dismiss and receive only the request row; rate limited per user (LimitReviewRequestDismiss)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/artifacts/{id}/review-request/dismiss` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `self_record`; boundaries `project`, `hub`; pinned by `TestArtifactsReviewRequestsOnRoutes`)

**Base Permission:** `artifact.read`

**Resource Resolver:** artifact-home-project

**Effects:** `update-resource`

**Denial Codes:** `not_found`, `request_closed`, `rate_limited`

### Tests

- `pkg/hub:TestArtifactsReviewRequestsOnRoutes`
- `pkg/artifacts:TestReviewRequestDismissAndLostReadAndFilters`

---

## artifact.review.mentions.check

**Domain:** artifact

**Description:** Pre-submit @mention access and same-project grant-at-submit eligibility check for artifact reviews (ptone/scion#5114, ptone/scion#11659); 404 while both hub.artifacts_review_mentions and hub.artifacts_html_reviews are off, requires review write access on the artifact, rate limited per principal (LimitMentionsCheck)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/artifacts/{id}/mentions/check` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `artifact_record`; boundaries `project`, `hub`; pinned by `TestArtifactsManageAndVersionRoutesUserAccessTokensAreBounded`)

**Base Permission:** `artifact.create`

**Resource Resolver:** artifact-home-project

**Effects:** `read-one`

**Denial Codes:** `not_found`, `forbidden`, `experiment_disabled`, `rate_limited`

### Tests

- `pkg/hub:TestArtifactReviewMentions_CheckEndpoint`

---

## artifact.app.find

**Domain:** artifact

**Description:** Discover readable current-version interactive HTML artifact apps by title/key, publisher agent name/slug, home project, optional latest ordering, or explicit browse=true (ptone/scion#12967); 404 while hub.artifacts_apps is off; each candidate passes artifact.read before matching or disclosure, so unauthorized apps are omitted without leaking existence, counts, or labels

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/artifacts/find-app` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `artifact_record`; boundaries `project`, `hub`; pinned by `TestArtifactsFindAppRoute`)

**Base Permission:** `artifact.read`

**Resource Resolver:** artifact-home-project

**Effects:** `list-scoped`

**Denial Codes:** `not_found`

### Tests

- `pkg/hub:TestArtifactsFindAppRoute`
- `pkg/artifacts:TestFindAppHTTP`

---

## project.artifactbuildpacks.manage

**Domain:** project

**Description:** List, validate, install, retire, and export project-private HTML artifact build-pack versions (ptone/scion#13231); 404 while hub.artifact_build_packs is off; requires interactive human session with live ProjectMembershipEvidence and project.manage (never project.update)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/projects/{id}/admin/artifact-build-packs` |
| http_route | POST | `/api/v1/projects/{id}/admin/artifact-build-packs/validate` |
| http_route | POST | `/api/v1/projects/{id}/admin/artifact-build-packs/install` |
| http_route | POST | `/api/v1/projects/{id}/admin/artifact-build-packs/{packId}/{version}/retire` |
| http_route | GET | `/api/v1/projects/{id}/admin/artifact-build-packs/{packId}/{version}/export` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `CATALOG_ADMINISTRATION`)

**Base Permission:** `project.manage`

**Resource Resolver:** project-from-url

**Effects:** `update-resource`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestArtifactBuildPacks_AuthzAndDualScopeRoundTrip`

---

## project.artifactbuildpacks.list

**Domain:** project

**Description:** List active Hub-wide and current-project HTML artifact build packs (ptone/scion#13231); 404 while hub.artifact_build_packs is off; accepts interactive human project members (ProjectMembershipEvidence + project.read) or project-bound agents (project:read + live delegation); refuses UAT, MCP OAuth, and broker credentials

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/projects/{id}/artifact-build-packs` |

**Principals:** `user`, `agent`, `agent_delegated`

**Credentials:** `session_jwt`, `agent_jwt`, `delegated_agent`

**Bearer:** `session_only` (reason `CATALOG_ADMINISTRATION`)

**Base Permission:** `project.read`

**Resource Resolver:** project-from-url

**Effects:** `list-scoped`

**Denial Codes:** `forbidden`, `not_found`, `credential_not_admitted`

### Tests

- `pkg/hub:TestArtifactBuildPacks_AuthzAndDualScopeRoundTrip`

---

## project.artifactbuildpacks.read

**Domain:** project

**Description:** Download an active Hub-wide or current-project HTML artifact build-pack source archive (ptone/scion#13231); 404 while hub.artifact_build_packs is off or pack is retired/out-of-scope; accepts interactive human project members (ProjectMembershipEvidence + project.read) or project-bound agents (project:read + live delegation); refuses UAT, MCP OAuth, and broker credentials

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/projects/{id}/artifact-build-packs/{scope}/{packId}/{version}/source` |

**Principals:** `user`, `agent`, `agent_delegated`

**Credentials:** `session_jwt`, `agent_jwt`, `delegated_agent`

**Bearer:** `session_only` (reason `CATALOG_ADMINISTRATION`)

**Base Permission:** `project.read`

**Resource Resolver:** project-from-url

**Effects:** `read-one`

**Denial Codes:** `forbidden`, `not_found`, `credential_not_admitted`

### Tests

- `pkg/hub:TestArtifactBuildPacks_AuthzAndDualScopeRoundTrip`

---

## artifact.app.load

**Domain:** artifact

**Description:** Resolve an opted-in interactive HTML artifact app version and issue a short-lived signed adapter binding (ptone/scion#12159); 404 while hub.artifacts_apps is off or caller cannot read; requires authenticated local human project member with artifact.app.invoke and viewer-to-owner message permission

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/artifacts/{id}/app/load` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `artifact_record`; boundaries `project`, `hub`; pinned by `TestArtifactsManageAndVersionRoutesUserAccessTokensAreBounded`)

**Base Permission:** `artifact.app.invoke`

**Resource Resolver:** artifact-home-project

**Effects:** `read-one`

**Denial Codes:** `not_found`, `forbidden`, `experiment_disabled`, `viewer_ineligible`

### Tests

- `pkg/artifacts:TestAppHTTP_DisabledAndUnauthenticated`

---

## artifact.app.invoke

**Domain:** artifact

**Description:** Admit a viewer-private typed interactive app action request against the current ready app publication (ptone/scion#12159); 404 while hub.artifacts_apps is off; requires local human with artifact.app.invoke, valid signed binding, viewer-to-owner message permission, message policy pass, and running owning agent (503 agent_temporarily_unavailable without wake)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/artifacts/{id}/app/requests` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `artifact_record`; boundaries `project`, `hub`; pinned by `TestArtifactsManageAndVersionRoutesUserAccessTokensAreBounded`)

**Base Permission:** `artifact.app.invoke`

**Resource Resolver:** artifact-home-project

**Effects:** `create-resource`

### Audit

- **Event Type:** `artifact_app_request (viewer-private typed request with non-secret authority snapshot)`
- **Context Fields:** artifact_id, version_id, viewer_id, target_agent_id, operation_id
- **After Fields:** request_id, action, state, revision
- **Atomic:** Yes

**Denial Codes:** `not_found`, `forbidden`, `experiment_disabled`, `viewer_ineligible`, `binding_expired`, `invalid_binding`, `policy_denied`, `quota_exceeded`, `stale_version`, `agent_temporarily_unavailable`

### Tests

- `pkg/artifacts:TestAppStore_LifecycleQuotasClaimsAndPurge`

---

## artifact.app.modify

**Domain:** artifact

**Description:** Admit a trusted-chrome reserved in-app modification request ($scion_modify_app) against the current ready app publication; 404 while hub.artifacts_apps is off; requires local human with artifact.app.invoke, write (or admin) artifact grant, valid signed binding, viewer-to-owner message permission, message policy pass, and running owning agent

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/artifacts/{id}/app/modify` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `artifact_record`; boundaries `project`, `hub`; pinned by `TestArtifactsManageAndVersionRoutesUserAccessTokensAreBounded`)

**Base Permission:** `artifact.app.invoke`

**Resource Resolver:** artifact-home-project

**Effects:** `create-resource`

### Audit

- **Event Type:** `artifact_app_request (trusted-chrome reserved $scion_modify_app request with non-secret authority snapshot)`
- **Context Fields:** artifact_id, version_id, viewer_id, target_agent_id, operation_id
- **After Fields:** request_id, action, state, revision
- **Atomic:** Yes

**Denial Codes:** `not_found`, `forbidden`, `experiment_disabled`, `viewer_ineligible`, `binding_expired`, `invalid_binding`, `policy_denied`, `quota_exceeded`, `stale_version`, `agent_temporarily_unavailable`

### Tests

- `pkg/artifacts:TestAppModify_GrantLadderAndLifecycle`

---

## artifact.app.read

**Domain:** artifact

**Description:** Read or long-poll a viewer's own private app requests, or allow the owning agent to fetch an active delivered request without viewer ID (ptone/scion#12159); 404 while hub.artifacts_apps is off or request belongs to another principal

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/artifacts/{id}/app/requests` |
| http_route | GET | `/api/v1/artifacts/{id}/app/requests/{requestId}` |
| http_route | GET | `/api/v1/artifacts/{id}/app/requests/{requestId}/wait` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `artifact_record`; boundaries `project`, `hub`; pinned by `TestArtifactsManageAndVersionRoutesUserAccessTokensAreBounded`)

**Base Permission:** `artifact.read`

**Resource Resolver:** artifact-home-project

**Effects:** `read-one`

**Denial Codes:** `not_found`, `forbidden`, `experiment_disabled`, `viewer_ineligible`, `record_expired`

### Tests

- `pkg/artifacts:TestAppStore_LifecycleQuotasClaimsAndPurge`

---

## artifact.app.respond

**Domain:** artifact

**Description:** Submit a typed schema-validated result or bounded cannot_answer error for an active delivered interactive app request (ptone/scion#12159); 404 while hub.artifacts_apps is off; owning agent in original project with artifact.app.respond only

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/artifacts/{id}/app/requests/{requestId}/response` |

**Principals:** `agent`

**Credentials:** `agent_jwt`

**Bearer:** `non_user` (pinned by `TestArtifactApp_HubWiringAndSigningKey`)

**Base Permission:** `artifact.app.respond`

**Resource Resolver:** artifact-home-project

**Effects:** `update-resource`

### Audit

- **Event Type:** `artifact_app_response (terminal typed result or bounded cannot_answer error)`
- **Context Fields:** artifact_id, request_id, target_agent_id
- **After Fields:** state, revision, response_digest
- **Atomic:** Yes

**Denial Codes:** `not_found`, `forbidden`, `experiment_disabled`, `app_disabled`, `authority_revoked`, `request_expired`, `stale_version`, `state_not_configured`

### Tests

- `pkg/artifacts:TestAppStore_LifecycleQuotasClaimsAndPurge`

---

## artifact.app.handlers

**Domain:** artifact

**Description:** Register, list (argvDigest only, never raw argv), clear, or self-test owner-private deterministic exec action handlers for an interactive artifact app (ptone/scion#12474, ptone/scion#12748); 404 while hub.artifacts_apps is off; owning agent in original project with artifact.app.publish and artifact.app.respond only

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | PUT | `/api/v1/artifacts/{id}/app/handlers` |
| http_route | GET | `/api/v1/artifacts/{id}/app/handlers` |
| http_route | DELETE | `/api/v1/artifacts/{id}/app/handlers/{action}` |
| http_route | POST | `/api/v1/artifacts/{id}/app/handlers/test` |

**Principals:** `agent`

**Credentials:** `agent_jwt`

**Bearer:** `non_user` (pinned by `TestArtifactApp_HubWiringAndSigningKey`)

**Base Permission:** `artifact.app.respond`

**Resource Resolver:** artifact-home-project

**Effects:** `update-resource`

### Audit

- **Event Type:** `artifact_app_handler_audit (owner-private exec handler registration with argv_digest only)`
- **Context Fields:** principal, artifact_id, action
- **After Fields:** argv_digest, timeout_s, disposition
- **Atomic:** No
- **Non-Atomic Justification:** structured slog audit event emitted immediately after SQLite/Postgres handler upsert or delete commits

**Denial Codes:** `not_found`, `forbidden`, `experiment_disabled`, `app_disabled`, `unknown_action`, `handler_limit_exceeded`

### Tests

- `pkg/artifacts:TestAppHandlers_CRUDAndAuthz`

---

## artifact.app.state.read

**Domain:** artifact

**Description:** Read the current shared Hub-managed state snapshot for an opted-in interactive artifact app (ptone/scion#12473); 404 while hub.artifacts_apps is off; owning agent in original project with artifact.app.respond only (403 to humans, UATs, brokers, delegates, and sibling agents; 409 for viewer-scoped or non-stateful apps)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/artifacts/{id}/app/state` |

**Principals:** `agent`

**Credentials:** `agent_jwt`

**Bearer:** `non_user` (pinned by `TestArtifactApp_HubWiringAndSigningKey`)

**Base Permission:** `artifact.app.respond`

**Resource Resolver:** artifact-home-project

**Effects:** `read-one`

**Denial Codes:** `not_found`, `forbidden`, `experiment_disabled`, `app_disabled`, `state_not_configured`

### Tests

- `pkg/artifacts:TestAppState_HTTPAuthzAndScopes`

---

## artifact.app.state.write

**Domain:** artifact

**Description:** Write the shared Hub-managed schema-validated state snapshot for an opted-in interactive artifact app (ptone/scion#12473); 404 while hub.artifacts_apps is off; owning agent in original project with artifact.app.respond only (403 to humans, UATs, brokers, delegates, and sibling agents; 409 for viewer-scoped or non-stateful apps)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | PUT | `/api/v1/artifacts/{id}/app/state` |

**Principals:** `agent`

**Credentials:** `agent_jwt`

**Bearer:** `non_user` (pinned by `TestArtifactApp_HubWiringAndSigningKey`)

**Base Permission:** `artifact.app.respond`

**Resource Resolver:** artifact-home-project

**Effects:** `update-resource`

### Audit

- **Event Type:** `artifact_app_state (shared schema-validated snapshot write)`
- **Context Fields:** artifact_id, owner_agent_id
- **After Fields:** revision
- **Atomic:** Yes

**Denial Codes:** `not_found`, `forbidden`, `experiment_disabled`, `app_disabled`, `state_not_configured`

### Tests

- `pkg/artifacts:TestAppState_HTTPAuthzAndScopes`

---

## artifact.htmldiscussion.read

**Domain:** artifact

**Description:** Read HTML artifact interactive discussion threads, thread details, and comments by ID (ptone/scion#11659); 404 while hub.artifacts_html_reviews is off, non-project scoped, or caller cannot read

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/artifacts/{id}/html-discussion` |
| http_route | GET | `/api/v1/artifacts/{id}/html-discussion/threads/{threadId}` |
| http_route | GET | `/api/v1/artifacts/{id}/html-discussion/comments` |
| http_route | GET | `/api/v1/artifacts/{id}/html-discussion/presence` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `artifact_record`; boundaries `project`, `hub`; pinned by `TestArtifactsManageAndVersionRoutesUserAccessTokensAreBounded`)

**Base Permission:** `artifact.read`

**Resource Resolver:** artifact-home-project

**Effects:** `read-one`

**Denial Codes:** `not_found`, `experiment_disabled`

### Tests

- `pkg/artifacts:TestHTMLDiscussionFourFlagCombinations`
- `pkg/artifacts:TestHTMLDiscussionPhase1GuardsAndAuth`

---

## artifact.htmldiscussion.changes

**Domain:** artifact

**Description:** Authenticated SSE stream of HTML artifact discussion revision and publication invalidations (ptone/scion#11659); 404 while hub.artifacts_html_reviews is off or caller cannot read; capped at 6 concurrent streams per principal per replica with periodic reauthorization and SSEMaxConnectionAge

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| sse | GET | `/api/v1/artifacts/{id}/html-discussion/changes` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `artifact_record`; boundaries `project`, `hub`; pinned by `TestArtifactsManageAndVersionRoutesUserAccessTokensAreBounded`)

**Base Permission:** `artifact.read`

**Resource Resolver:** artifact-home-project

**Effects:** `read-one`

**Denial Codes:** `not_found`, `experiment_disabled`, `rate_limited`

### Tests

- `pkg/hub/artifacthtml:TestServeChangesImmediateGapLocalSignalAndRevocation`

---

## artifact.changes

**Domain:** artifact

**Description:** Authenticated SSE stream of versioned artifact currentSeq advancements (ptone/scion#12794); 404 while hub.artifacts_live_refresh is off or caller cannot read; shares the 6-stream-per-principal cap pool with artifact.htmldiscussion.changes, with periodic reauthorization, keepalive heartbeat, and SSEMaxConnectionAge

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| sse | GET | `/api/v1/artifacts/{id}/changes` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `artifact_record`; boundaries `project`, `hub`; pinned by `TestArtifactsManageAndVersionRoutesUserAccessTokensAreBounded`)

**Base Permission:** `artifact.read`

**Resource Resolver:** artifact-home-project

**Effects:** `read-one`

**Denial Codes:** `not_found`, `experiment_disabled`, `rate_limited`

### Tests

- `pkg/hub/internal/artifactsse:TestServeVersionChanges_InitGapSignalPollHeartbeatAndRevocation`
- `pkg/hub:TestArtifactChangesStream_EndToEnd`

---

## artifact.htmldiscussion.write

**Domain:** artifact

**Description:** Manage caller's own private pending HTML review comments and atomically submit them to the shared discussion (ptone/scion#11659); 404 while hub.artifacts_html_reviews is off or pending item belongs to another principal; requires review write access and rate limited per principal

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/artifacts/{id}/html-discussion/pending` |
| http_route | POST | `/api/v1/artifacts/{id}/html-discussion/pending` |
| http_route | PUT | `/api/v1/artifacts/{id}/html-discussion/pending/{itemId}` |
| http_route | DELETE | `/api/v1/artifacts/{id}/html-discussion/pending/{itemId}` |
| http_route | POST | `/api/v1/artifacts/{id}/html-discussion/pending/discard` |
| http_route | POST | `/api/v1/artifacts/{id}/html-discussion/submit` |
| http_route | PUT | `/api/v1/artifacts/{id}/html-discussion/threads/{threadId}/tag` |
| http_route | PATCH | `/api/v1/artifacts/{id}/html-discussion/threads/{threadId}` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `artifact_record`; boundaries `project`, `hub`; pinned by `TestArtifactsManageAndVersionRoutesUserAccessTokensAreBounded`)

**Base Permission:** `artifact.create`

**Resource Resolver:** artifact-home-project

**Effects:** `create-resource`, `update-resource`, `delete-resource`

### Audit

- **Event Type:** `artifact_html_comment / artifact_html_operation (immutable posted comment + 24h operation receipt)`
- **Context Fields:** artifact_id, author_kind, author_ref, operation_id
- **Before Fields:** artifact_id, pending_item_id
- **After Fields:** comment_id, thread_id, revision
- **Atomic:** Yes

**Denial Codes:** `not_found`, `forbidden`, `experiment_disabled`, `rate_limited`, `operation_conflict`, `pending_conflict`, `stale_publication`

### Tests

- `pkg/artifacts:TestHTMLDiscussionStoreLifecycleAndCleanup`
- `pkg/artifacts:TestHTMLDiscussionPhase1GuardsAndAuth`

---

## artifact.htmldiscussion.presence

**Domain:** artifact

**Description:** Renew or remove the caller's own ephemeral HTML review tab presence lease (ptone/scion#11947); 404 while hub.artifacts_html_reviews is off or caller cannot read; requires interactive browser session (403 for agent tokens or PATs/UATs), sessionIDPattern tabID, and dedicated per-principal rate limit

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | PUT | `/api/v1/artifacts/{id}/html-discussion/presence/{tabId}` |
| http_route | DELETE | `/api/v1/artifacts/{id}/html-discussion/presence/{tabId}` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `INTERACTIVE_STATE`)

**Base Permission:** `artifact.read`

**Resource Resolver:** artifact-home-project

**Effects:** `update-resource`, `delete-resource`

### Audit

- **Event Type:** `artifact_html_presence (ephemeral 45s browser tab lease, auto-reaped on expiry)`
- **Context Fields:** artifact_id, principal_kind, principal_ref, tab_id
- **Before Fields:** artifact_id, tab_id
- **After Fields:** viewed_seq, expires_at
- **Atomic:** Yes

**Denial Codes:** `not_found`, `forbidden`, `experiment_disabled`, `browser_session_required`, `rate_limited`, `too_many_presence_tabs`

### Tests

- `pkg/artifacts:TestHTMLDiscussionPresenceRoutesAndGuards`

---

## artifact.version.upload

**Domain:** artifact

**Description:** Upload one manifest file of a pending version; only the principal that started the version may upload to it

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | PUT | `/api/v1/artifacts/{id}/versions/{seq}/files/{path}` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `artifact_record`; boundaries `project`, `hub`; pinned by `TestArtifactsManageAndVersionRoutesUserAccessTokensAreBounded`)

**Base Permission:** `artifact.create`

**Resource Resolver:** artifact-home-project

**Effects:** `update-resource`

**Denial Codes:** `not_found`, `forbidden`, `review_only`

### Tests

- `pkg/hub:TestArtifactsTwoStepBundleOnRoutes`
- `pkg/artifacts:TestTwoStepWriteAuthorization`

---

## artifact.version.finalize

**Domain:** artifact

**Description:** Finalize a pending version once every file has arrived, making it ready (and current unless a later one is); only the principal that started it may finalize it, and a review is checked against its base

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/artifacts/{id}/versions/{seq}/finalize` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `artifact_record`; boundaries `project`, `hub`; pinned by `TestArtifactsManageAndVersionRoutesUserAccessTokensAreBounded`)

**Base Permission:** `artifact.create`

**Resource Resolver:** artifact-home-project

**Effects:** `update-resource`

**Denial Codes:** `not_found`, `forbidden`, `review_only`

### Tests

- `pkg/hub:TestArtifactsTwoStepBundleOnRoutes`
- `pkg/hub:TestArtifactsReviewOnRoutes`
- `pkg/artifacts:TestTwoStepWriteAuthorization`

---

## artifact.version.view

**Domain:** artifact

**Description:** Get a view URL for a ready version whose entry is HTML: a capability, valid for a limited time, that serves only that version's files under /api/v1/artifacts/view/ in the sandboxed viewer (see the view exemption); the caller needs only the read check

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/artifacts/{id}/versions/{seq}/view` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `artifact_record`; boundaries `project`, `hub`; pinned by `TestArtifactsManageAndVersionRoutesUserAccessTokensAreBounded`)

**Base Permission:** `artifact.read`

**Resource Resolver:** artifact-home-project

**Effects:** `read-one`

**Denial Codes:** `not_found`

### Tests

- `pkg/hub:TestArtifactsHTMLViewOnRoutes`
- `pkg/artifacts:TestViewMintAuthorization`

---

## artifact.version.read

**Domain:** artifact

**Description:** List an artifact's versions (ready ones, and discarded ones by number and reason) or read one ready version's metadata and file list

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/artifacts/{id}/versions` |
| http_route | GET | `/api/v1/artifacts/{id}/versions/{seq}` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `artifact_record`; boundaries `project`, `hub`; pinned by `TestArtifactsManageAndVersionRoutesUserAccessTokensAreBounded`)

**Base Permission:** `artifact.read`

**Resource Resolver:** artifact-home-project

**Effects:** `read-one`, `list-scoped`

**Denial Codes:** `not_found`

### Tests

- `pkg/hub:TestArtifactsTwoStepBundleOnRoutes`
- `pkg/artifacts:TestListVersionsDiscarded`

---

## project.env.read

**Domain:** project

**Description:** Read a project's environment variables (list or one key)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/projects/{id}/env` |
| http_route | GET | `/api/v1/projects/{id}/env/{key}` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `project_path`; boundaries `project`, `hub`)

**Base Permission:** `project.read`

**Resource Resolver:** project-from-url

**Effects:** `read-one`, `list-scoped`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`

---

## project.env.write

**Domain:** project

**Description:** Set or delete a project environment variable

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | PUT | `/api/v1/projects/{id}/env/{key}` |
| http_route | DELETE | `/api/v1/projects/{id}/env/{key}` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `project_path`; boundaries `project`, `hub`)

**Base Permission:** `project.update`

**Resource Resolver:** project-from-url

**Effects:** `create-resource`, `update-resource`, `delete-resource`

### Audit

- **Event Type:** `project.env.write`
- **Context Fields:** actor_id, project_id
- **Before Fields:** env_key
- **Atomic:** Yes

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`

---

## project.secret.read

**Domain:** project

**Description:** Read a project's secret metadata (list or one key)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/projects/{id}/secrets` |
| http_route | GET | `/api/v1/projects/{id}/secrets/{key}` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `project_path`; boundaries `project`, `hub`)

**Base Permission:** `project.read`

**Resource Resolver:** project-from-url

**Effects:** `read-one`, `list-scoped`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`

---

## project.secret.write

**Domain:** project

**Description:** Set, patch or delete a project secret

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | PUT | `/api/v1/projects/{id}/secrets/{key}` |
| http_route | PATCH | `/api/v1/projects/{id}/secrets/{key}` |
| http_route | DELETE | `/api/v1/projects/{id}/secrets/{key}` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `project_path`; boundaries `project`, `hub`)

**Base Permission:** `project.update`

**Resource Resolver:** project-from-url

**Effects:** `create-resource`, `update-resource`, `delete-resource`

### Audit

- **Event Type:** `project.secret.write`
- **Context Fields:** actor_id, project_id
- **Before Fields:** secret_key
- **Atomic:** Yes

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`

---

## project.providers.list

**Domain:** project

**Description:** List the runtime brokers that provide for a project

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/projects/{id}/providers` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `project_path`; boundaries `project`, `hub`)

**Base Permission:** `project.read`

**Resource Resolver:** project-from-url

**Effects:** `list-scoped`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`

---

## project.shareddir.read

**Domain:** project

**Description:** List a project's shared directories and read their files and archives

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/projects/{id}/shared-dirs` |
| http_route | GET | `/api/v1/projects/{id}/shared-dirs/{name}/archive` |
| http_route | GET | `/api/v1/projects/{id}/shared-dirs/{name}/files` |
| http_route | GET | `/api/v1/projects/{id}/shared-dirs/{name}/files/{path}` |
| http_route | GET | `/api/v1/projects/{id}/shared-dirs/{name}/uploads/{sid}` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `project_path`; boundaries `project`, `hub`)

**Base Permission:** `project.read`

**Resource Resolver:** project-from-url

**Effects:** `read-one`, `list-scoped`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`

---

## project.shareddir.write

**Domain:** project

**Description:** Create or delete a project shared directory, and upload, write or delete its files

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/projects/{id}/shared-dirs` |
| http_route | POST | `/api/v1/projects/{id}/shared-dirs/{name}/files` |
| http_route | PUT | `/api/v1/projects/{id}/shared-dirs/{name}/files/{path}` |
| http_route | DELETE | `/api/v1/projects/{id}/shared-dirs/{name}/files/{path}` |
| http_route | DELETE | `/api/v1/projects/{id}/shared-dirs/{name}` |
| http_route | POST | `/api/v1/projects/{id}/shared-dirs/{name}/uploads` |
| http_route | PUT | `/api/v1/projects/{id}/shared-dirs/{name}/uploads/{sid}` |
| http_route | POST | `/api/v1/projects/{id}/shared-dirs/{name}/uploads/{sid}/complete` |
| http_route | DELETE | `/api/v1/projects/{id}/shared-dirs/{name}/uploads/{sid}` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `project_path`; boundaries `project`, `hub`)

**Base Permission:** `project.update`

**Resource Resolver:** project-from-url

**Effects:** `create-resource`, `update-resource`, `delete-resource`

### Audit

- **Event Type:** `project.shareddir.write`
- **Context Fields:** actor_id, project_id
- **Before Fields:** shared_dir_name
- **Atomic:** Yes

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`

---

## project.injectedskills.read

**Domain:** project

**Description:** List the skills injected into a project's agents

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/projects/{id}/injected-skills` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `project_path`; boundaries `project`, `hub`)

**Base Permission:** `project.read`

**Resource Resolver:** project-from-url

**Effects:** `list-scoped`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`

---

## project.injectedskills.write

**Domain:** project

**Description:** Add, replace or remove skills injected into a project's agents

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/projects/{id}/injected-skills` |
| http_route | DELETE | `/api/v1/projects/{id}/injected-skills/{entryId}` |
| http_route | PUT | `/api/v1/projects/{id}/injected-skills` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `project_path`; boundaries `project`, `hub`)

**Base Permission:** `project.update`

**Resource Resolver:** project-from-url

**Effects:** `create-resource`, `update-resource`, `delete-resource`

### Audit

- **Event Type:** `project.injectedskills.write`
- **Context Fields:** actor_id, project_id
- **Before Fields:** entry_id
- **Atomic:** Yes

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`

---

## project.gcpsa.create

**Domain:** project

**Description:** Register a project-scoped GCP service account. Project-route service account writes use project.manage

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/projects/{id}/gcp-service-accounts` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `project_path`; boundaries `project`, `hub`)

**Base Permission:** `project.manage`

**Resource Resolver:** project-from-url

**Effects:** `create-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`

---

## project.messagelogs.read

**Domain:** project

**Description:** Read and stream a project's message log. A stream opened by a token ends once the token stops validating or loses project.read

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/projects/{id}/message-logs` |
| sse | GET | `/api/v1/projects/{id}/message-logs/stream` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `project_path`; boundaries `project`, `hub`)

**Base Permission:** `project.read`

**Resource Resolver:** project-from-url

**Effects:** `list-scoped`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`

---

## project.metrics.read

**Domain:** project

**Description:** Read a project's metrics summary, session metrics summary and metrics dashboard

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/projects/{id}/metrics-summary` |
| http_route | GET | `/api/v1/projects/{id}/metrics/summary` |
| http_route | GET | `/api/v1/projects/{id}/metrics` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `project_path`; boundaries `project`, `hub`)

**Base Permission:** `project.read`

**Resource Resolver:** project-from-url

**Effects:** `read-one`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`

---

## project.usage.read

**Domain:** project

**Description:** Read a project's Track 1 token usage summary and aggregate meter health (behind tokenomics.usage_ledger)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/projects/{id}/usage` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `project_path`; boundaries `project`, `hub`)

**Base Permission:** `project.read`

**Resource Resolver:** project-from-url

**Effects:** `read-one`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`

---

## project.usage.budgets.read

**Domain:** project

**Description:** Read a project's raw-token budgets and current window state (behind tokenomics.usage_ledger and tokenomics.token_budgets)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/projects/{id}/usage/budgets` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `project_path`; boundaries `project`, `hub`)

**Base Permission:** `project.read`

**Resource Resolver:** project-from-url

**Effects:** `read-one`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`

---

## project.usage.budgets.override

**Domain:** project

**Description:** Set or clear an admin override on a raw-token budget state row belonging to this project (either project scope or user_project scope for this project; behind tokenomics.usage_ledger and tokenomics.token_budgets)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/projects/{id}/usage/budgets/{budgetId}:override` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `project_path`; boundaries `project`, `hub`)

**Base Permission:** `project.manage`

**Resource Resolver:** project-from-url

**Effects:** `update-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`

---

## project.prestarthooks.read

**Domain:** project

**Description:** List or read a project's pre-start hooks

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/projects/{id}/pre-start-hooks` |
| http_route | GET | `/api/v1/projects/{id}/pre-start-hooks/{hookId}` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `project_path`; boundaries `project`, `hub`)

**Base Permission:** `project.read`

**Resource Resolver:** project-from-url

**Effects:** `read-one`, `list-scoped`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`

---

## project.prestarthooks.write

**Domain:** project

**Description:** Create, update, delete or activate a project pre-start hook

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/projects/{id}/pre-start-hooks` |
| http_route | PUT | `/api/v1/projects/{id}/pre-start-hooks/{hookId}` |
| http_route | POST | `/api/v1/projects/{id}/pre-start-hooks/{hookId}/activate` |
| http_route | DELETE | `/api/v1/projects/{id}/pre-start-hooks/{hookId}` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `GOV_PENDING`)

**Base Permission:** `project.manage_pre_start_hooks`

**Resource Resolver:** project-from-url

**Effects:** `create-resource`, `update-resource`, `delete-resource`

### Audit

- **Event Type:** `project.prestarthooks.write`
- **Context Fields:** actor_id, project_id
- **Before Fields:** hook_id
- **Atomic:** Yes

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`
- `pkg/hub:TestProjectPreStartHookWrite_ProjectOwnerDenied`

---

## project.settings.read

**Domain:** project

**Description:** Read a project's settings and its resolved settings

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/projects/{id}/settings` |
| http_route | GET | `/api/v1/projects/{id}/settings/resolved` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `project_path`; boundaries `project`, `hub`)

**Base Permission:** `project.read`

**Resource Resolver:** project-from-url

**Effects:** `read-one`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`

---

## project.settings.update

**Domain:** project

**Description:** Replace a project's settings

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | PUT | `/api/v1/projects/{id}/settings` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `project_path`; boundaries `project`, `hub`)

**Base Permission:** `project.update`

**Resource Resolver:** project-from-url

**Effects:** `update-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`

---

## project.messagingpolicy.read

**Domain:** project

**Description:** Read a project's cross-project inbound messaging policy

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/projects/{id}/messaging-policy` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `project_path`; boundaries `project`, `hub`)

**Base Permission:** `project.read`

**Resource Resolver:** project-from-url

**Effects:** `read-one`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`
- `pkg/hub:TestAgentProjectReadScopeMatrix_CatalogEntryPoints`

---

## project.messagingpolicy.update

**Domain:** project

**Description:** Set a project's cross-project inbound messaging policy. The caller also must be an active direct project owner or a local unscoped hub admin

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | PUT | `/api/v1/projects/{id}/messaging-policy` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `project_path`; boundaries `project`, `hub`; pinned by `TestProjectMessagingPolicyPut_RequiresSetMessagingPolicySelector`)

**Base Permission:** `project.set_messaging_policy`

**Resource Resolver:** project-from-url

**Effects:** `update-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestProjectMessagingPolicyPut_RequiresSetMessagingPolicySelector`

---

## project.systemoneinstances.read

**Domain:** project

**Description:** Read a project's System One hub instance allowlist (ptone/scion#8045 D1; 404 while hub.system_one is off)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/projects/{id}/system-one/instances` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `project_path`; boundaries `project`, `hub`)

**Base Permission:** `project.read`

**Resource Resolver:** project-from-url

**Effects:** `read-one`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestProjectSystemOneInstances_AuthzMatrixAndExperimentGate`

---

## project.systemoneinstances.manage

**Domain:** project

**Description:** Set, add, or remove entries in a project's System One hub instance allowlist. Caller must hold project.manage_system_one_instances and be an active project owner, project admin, or local unscoped hub admin (ptone/scion#8045 D1; 404 while hub.system_one is off)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | PUT | `/api/v1/projects/{id}/system-one/instances` |
| http_route | PUT | `/api/v1/projects/{id}/system-one/instances/{name}` |
| http_route | DELETE | `/api/v1/projects/{id}/system-one/instances/{name}` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `project_path`; boundaries `project`, `hub`; pinned by `TestProjectSystemOneInstances_AuthzMatrixAndExperimentGate`)

**Base Permission:** `project.manage_system_one_instances`

**Resource Resolver:** project-from-url

**Effects:** `update-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestProjectSystemOneInstances_AuthzMatrixAndExperimentGate`

---

## project.systemoneinstances.available

**Domain:** project

**Description:** Read-only discovery summary of Hub System One provider instances (name, adapter, model, enabled, question types, distribution completeness, native metrics, abstains; no secrets or endpoints) for callers who already pass project System One binding authorization (404 unless both hub.system_one and hub.message_policies are on)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/projects/{id}/system-one/available-instances` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `project_path`; boundaries `project`, `hub`; pinned by `TestProjectSystemOneAvailableInstances_AuthzAndNoSecretLeakage`)

**Base Permission:** `project.manage_system_one_instances`

**Resource Resolver:** project-from-url

**Effects:** `list-scoped`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestProjectSystemOneAvailableInstances_AuthzAndNoSecretLeakage`

---

## project.systemone.evaluate

**Domain:** project

**Description:** Run a standalone System One rule evaluation against an opted-in project's hub-credentialed provider instance (ptone/scion#10138; 404 unless both hub.system_one and hub.system_one_evaluate are on; project opt-in and caller-kind policy enforced on top of system_one.evaluate)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/projects/{id}/system-one/evaluations` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `project_path`; boundaries `project`, `hub`; pinned by `TestProjectSystemOneEvaluate_StubAuthzAndExperimentGate`)

**Base Permission:** `system_one.evaluate`

**Resource Resolver:** project-from-url

**Effects:** `emit-external-effect`

### Audit

- **Event Type:** `system_one.evaluate`
- **Context Fields:** project_id, caller_id, caller_kind
- **After Fields:** eval_id, instance_name, result_class, usage
- **Atomic:** No
- **Non-Atomic Justification:** Stateless outbound provider evaluation mutates no hub database state; content-free structured audit event (event_type=system_one_evaluation, audit_action=system_one.evaluate) and usage metrics are emitted after evaluation

### External Effect Policy

- **Delivery:** `at_least_once`
- **Failure Mode:** `fail_operation`
- **Idempotency:** ephemeral standalone evaluation invocation (stateless; no automatic retries)
- **Retry:** single bounded evaluation within server.hub.system_one.max_eval_time
- **Auth Before Emit:** Yes

**Denial Codes:** `forbidden`, `rate_limited`, `not_found`

### Tests

- `pkg/hub:TestProjectSystemOneEvaluate_StubAuthzAndExperimentGate`

---

## project.systemone.evaluationinstances.list

**Domain:** project

**Description:** List credential-free capability summaries of System One provider instances enabled for standalone evaluation in an opted-in project (ptone/scion#10139; 404 unless both hub.system_one and hub.system_one_evaluate are on; same permission and opt-in/caller-kind policy as evaluate; zero provider calls and zero secret reads)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/projects/{id}/system-one/evaluation-instances` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `project_path`; boundaries `project`, `hub`; pinned by `TestProjectSystemOneEvaluationInstances_RefusalMatrixZeroIO`)

**Base Permission:** `system_one.evaluate`

**Resource Resolver:** project-from-url

**Effects:** `list-scoped`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestProjectSystemOneEvaluationInstances_RefusalMatrixZeroIO`

---

## project.messagepolicy.read

**Domain:** project

**Description:** List or read a project's configured message policies and surface coverage declaration (ptone/scion#8047; 404 while hub.message_policies is off)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/projects/{id}/message-policies` |
| http_route | GET | `/api/v1/projects/{id}/message-policies/{policyId}` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `project_path`; boundaries `project`, `hub`; pinned by `TestMessagePolicyAuthz_Target7_CredentialMatrix`)

**Base Permission:** `project.read_message_policies`

**Resource Resolver:** project-from-url

**Effects:** `list-scoped`, `read-one`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestMessagePolicyAuthz_Target7_CredentialMatrix`

---

## project.messagepolicy.create

**Domain:** project

**Description:** Create a message policy on covered outbound surfaces in a project. The caller must also be an active project owner, project admin, or local unscoped hub admin (ptone/scion#8047; 404 while hub.message_policies is off)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/projects/{id}/message-policies` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `project_path`; boundaries `project`, `hub`; pinned by `TestMessagePolicyAuthz_Target7_CredentialMatrix`)

**Base Permission:** `project.manage_message_policies`

**Resource Resolver:** project-from-url

**Effects:** `create-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestMessagePolicyAuthz_Target7_CredentialMatrix`

---

## project.messagepolicy.update

**Domain:** project

**Description:** Update a project message policy, bump its revision, and invalidate its compiled rule cache entry. The caller must also be an active project owner, project admin, or local unscoped hub admin (ptone/scion#8047; 404 while hub.message_policies is off)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | PATCH | `/api/v1/projects/{id}/message-policies/{policyId}` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `project_path`; boundaries `project`, `hub`; pinned by `TestMessagePolicyAuthz_Target7_CredentialMatrix`)

**Base Permission:** `project.manage_message_policies`

**Resource Resolver:** project-from-url

**Effects:** `update-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestMessagePolicyAuthz_Target7_CredentialMatrix`

---

## project.messagepolicy.delete

**Domain:** project

**Description:** Delete a project message policy and invalidate its compiled rule cache entry. The caller must also be an active project owner, project admin, or local unscoped hub admin (ptone/scion#8047; 404 while hub.message_policies is off)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | DELETE | `/api/v1/projects/{id}/message-policies/{policyId}` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `project_path`; boundaries `project`, `hub`; pinned by `TestMessagePolicyAuthz_Target7_CredentialMatrix`)

**Base Permission:** `project.manage_message_policies`

**Resource Resolver:** project-from-url

**Effects:** `delete-resource`

### Audit

- **Event Type:** `project_message_policy_delete`
- **Context Fields:** actor_id, project_id
- **Before Fields:** policy_id, policy_name, mode, revision
- **Atomic:** No
- **Non-Atomic Justification:** Policy deletion commits in the store and emits a structured mutation audit record immediately afterward via emitMutationAudit

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestMessagePolicyAuthz_Target7_CredentialMatrix`

---

## project.messagepolicy.test

**Domain:** project

**Description:** Evaluate an inline or stored project message policy against sample send facts without persisting decisions or echoing message content. Accepts project.test_message_policies (or project.manage_message_policies for an active project owner, project admin, or local unscoped hub admin), or a same-project agent's own agent JWT carrying project:read. When any step uses the system_one dialect and no synthetic judgments are supplied, live System One evaluation additionally requires project.manage_message_policies held by an active project owner, project admin, or local unscoped hub admin (otherwise 403; callers without manage permission supply synthetic sample.step_judgments for dry-run testing), performs a live provider call (sending selected fields, potentially incurring provider cost, with no automatic replay or retry; requires project.secret_read for project-scoped secrets; rate-limited to 30/min per caller per project per replica, returning 429 rate_limited with Retry-After). CEL-only and synthetic-judgment tests are not rate-limited (ptone/scion#8047, ptone/scion#8048, ptone/scion#12076; 404 while hub.message_policies is off)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/projects/{id}/message-policies/test` |
| http_route | POST | `/api/v1/projects/{id}/message-policies/{policyId}/test` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `project_path`; boundaries `project`, `hub`; pinned by `TestMessagePolicyAuthz_Target7_CredentialMatrix`)

**Base Permission:** `project.test_message_policies`

**Resource Resolver:** project-from-url

**Effects:** `read-one`

**Denial Codes:** `forbidden`, `rate_limited`

### Tests

- `pkg/hub:TestMessagePolicyAuthz_Target7_CredentialMatrix`

---

## project.messagepolicy.decisions

**Domain:** project

**Description:** List content-free message policy evaluation decisions for a project or a single policy. The caller must also be an active project owner, project admin, or local unscoped hub admin (ptone/scion#8047; 404 while hub.message_policies is off)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/projects/{id}/message-policies/decisions` |
| http_route | GET | `/api/v1/projects/{id}/message-policies/{policyId}/decisions` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `project_path`; boundaries `project`, `hub`; pinned by `TestMessagePolicyAuthz_Target7_CredentialMatrix`)

**Base Permission:** `project.manage_message_policies`

**Resource Resolver:** project-from-url

**Effects:** `list-scoped`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestMessagePolicyAuthz_Target7_CredentialMatrix`

---

## project.template.set

**Domain:** project

**Description:** Mark or unmark a project as a template. The caller needs project.update and project.clone on the project

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/projects/{id}/set-template` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `project_path`; boundaries `project`, `hub`; pinned by `TestSetTemplate_RequiresUpdateAndCloneOnTheProject`)

**Base Permission:** `project.update`

**Resource Resolver:** project-from-url

**Effects:** `update-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestSetTemplate_RequiresUpdateAndCloneOnTheProject`

---

## template.project.import

**Domain:** template

**Description:** Discover or import templates into a project

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/projects/{id}/discover-templates` |
| http_route | POST | `/api/v1/projects/{id}/import-templates` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `project_collection`; boundaries `project`, `hub`)

**Base Permission:** `template.create`

**Resource Resolver:** project-from-url

**Effects:** `create-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`

---

## harnessconfig.project.import

**Domain:** harnessconfig

**Description:** Discover or import harness configs into a project

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/projects/{id}/discover-harness-configs` |
| http_route | POST | `/api/v1/projects/{id}/import-harness-configs` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `project_collection`; boundaries `project`, `hub`)

**Base Permission:** `harness_config.create`

**Resource Resolver:** project-from-url

**Effects:** `create-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`

---

## project.workspace.read

**Domain:** project

**Description:** Read a project's workspace: archive and file reads

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/projects/{id}/workspace/archive` |
| http_route | GET | `/api/v1/projects/{id}/workspace/files` |
| http_route | GET | `/api/v1/projects/{id}/workspace/files/{path}` |
| http_route | GET | `/api/v1/projects/{id}/workspace/uploads/{sid}` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `project_path`; boundaries `project`, `hub`)

**Base Permission:** `project.read`

**Resource Resolver:** project-from-url

**Effects:** `read-one`, `list-scoped`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`

---

## project.workspace.write

**Domain:** project

**Description:** Change a project's workspace: file upload, write and delete, and git pull

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/projects/{id}/workspace/files` |
| http_route | PUT | `/api/v1/projects/{id}/workspace/files/{path}` |
| http_route | DELETE | `/api/v1/projects/{id}/workspace/files/{path}` |
| http_route | POST | `/api/v1/projects/{id}/workspace/pull` |
| http_route | POST | `/api/v1/projects/{id}/workspace/uploads` |
| http_route | PUT | `/api/v1/projects/{id}/workspace/uploads/{sid}` |
| http_route | POST | `/api/v1/projects/{id}/workspace/uploads/{sid}/complete` |
| http_route | DELETE | `/api/v1/projects/{id}/workspace/uploads/{sid}` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `project_path`; boundaries `project`, `hub`)

**Base Permission:** `project.update`

**Resource Resolver:** project-from-url

**Effects:** `create-resource`, `update-resource`, `delete-resource`

### Audit

- **Event Type:** `project.workspace.write`
- **Context Fields:** actor_id, project_id
- **Before Fields:** path
- **Atomic:** Yes

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`

---

## project.github.read

**Domain:** project

**Description:** Read a project's GitHub integration overview, status, permissions and git identity

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/projects/{id}/github` |
| http_route | GET | `/api/v1/projects/{id}/github-status` |
| http_route | GET | `/api/v1/projects/{id}/github-permissions` |
| http_route | GET | `/api/v1/projects/{id}/git-identity` |
| http_route | GET | `/api/v1/projects/{id}/git/ssh-key` |
| http_route | GET | `/api/v1/projects/{id}/git/ssh-known-hosts` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `project_path`; boundaries `project`, `hub`)

**Base Permission:** `project.read`

**Resource Resolver:** project-from-url

**Effects:** `read-one`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`
- `pkg/hub:TestAgentProjectReadScopeMatrix_CatalogEntryPoints`

---

## trigger.github.options.read

**Domain:** trigger

**Description:** Read GitHub preset field options (labels, branches, or commands_in_use) for a project behind requireGitHubTriggers

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/projects/{id}/github/options` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `project_path`; boundaries `project`, `hub`)

**Base Permission:** `trigger.create`

**Resource Resolver:** project-from-url

**Effects:** `read-one`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestProjectGitHubOptions_AuthzGatingAndKinds`
- `pkg/hub:TestProjectGitHubOptions_ScopedTokens`

---

## project.github.installation.bind

**Domain:** project

**Description:** Bind a GitHub App installation to a project (admin only: also requires hub.github_app.update)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | PUT | `/api/v1/projects/{id}/github-installation` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `project_path`; boundaries `hub`)

**Base Permission:** `project.update`

**Resource Resolver:** project-from-url

**Effects:** `update-resource`

### Audit

- **Event Type:** `project.github.installation.bind`
- **Context Fields:** actor_id, project_id
- **Before Fields:** setting
- **Atomic:** Yes

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`
- `pkg/hub:TestGitHubInstallationBind_RequiresHubGitHubAppUpdate`
- `pkg/hub:TestGitHubInstallationBind_HubBearerBoundaryOnly`

---

## project.github.write

**Domain:** project

**Description:** Change a project's GitHub installation, status check, GitHub permissions and git identity

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | DELETE | `/api/v1/projects/{id}/github-installation` |
| http_route | POST | `/api/v1/projects/{id}/github-status` |
| http_route | PUT | `/api/v1/projects/{id}/github-permissions` |
| http_route | DELETE | `/api/v1/projects/{id}/github-permissions` |
| http_route | PUT | `/api/v1/projects/{id}/github-extra-repos` |
| http_route | DELETE | `/api/v1/projects/{id}/github-extra-repos` |
| http_route | PUT | `/api/v1/projects/{id}/git-identity` |
| http_route | DELETE | `/api/v1/projects/{id}/git-identity` |
| http_route | PUT | `/api/v1/projects/{id}/git/ssh-key` |
| http_route | DELETE | `/api/v1/projects/{id}/git/ssh-key` |
| http_route | PUT | `/api/v1/projects/{id}/git/ssh-known-hosts` |
| http_route | POST | `/api/v1/projects/{id}/git/ssh-known-hosts/scan` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `project_path`; boundaries `project`, `hub`)

**Base Permission:** `project.update`

**Resource Resolver:** project-from-url

**Effects:** `create-resource`, `update-resource`, `delete-resource`

### Audit

- **Event Type:** `project.github.write`
- **Context Fields:** actor_id, project_id
- **Before Fields:** setting
- **Atomic:** Yes

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`

---

## project.jira.read

**Domain:** project

**Description:** Read a project's unified Jira Cloud link, bindings, sharing summary, and capability flags (agents may read; 404 when hub.jira_integration is off)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/projects/{id}/jira` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `project_path`; boundaries `project`, `hub`)

**Base Permission:** `project.read`

**Resource Resolver:** project-from-url

**Effects:** `read-one`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`
- `pkg/hub:TestAgentProjectReadScopeMatrix_CatalogEntryPoints`
- `pkg/hub:TestJiraLinksAPI_ProjectReadModelAndSharedWith`

---

## project.jira.bindings.write

**Domain:** project

**Description:** Bind or unbind a Jira Cloud project on a Scion project with access proof (project.update or hub.jira.update, interactive session only; 404 when hub.jira_integration is off)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/projects/{id}/jira/bindings` |
| http_route | DELETE | `/api/v1/projects/{id}/jira/bindings/{jira_project_id}` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `CREDENTIAL_MANAGEMENT`)

**Base Permission:** `project.update`

**Resource Resolver:** project-from-url

**Effects:** `create-resource`, `delete-resource`

### Audit

- **Event Type:** `project.jira.binding.write`
- **Context Fields:** actor_id, project_id
- **Before Fields:** jira_project_id
- **Atomic:** No
- **Non-Atomic Justification:** Binding runs external Atlassian access proof before persisting row and recomputing link status; structured log is emitted on completion

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`
- `pkg/hub:TestJiraLinksAPI_MutatingRoutesSessionOnly`

---

## project.jira.verify

**Domain:** project

**Description:** Re-prove a Scion project's Jira project bindings with its assigned Atlassian service account (project.update or hub.jira.update, interactive session only; 404 when hub.jira_integration is off)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/projects/{id}/jira/verify` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `CREDENTIAL_MANAGEMENT`)

**Base Permission:** `project.update`

**Resource Resolver:** project-from-url

**Effects:** `update-resource`

### Audit

- **Event Type:** `project.jira.binding.verify`
- **Context Fields:** actor_id, project_id
- **Atomic:** No
- **Non-Atomic Justification:** Verify runs external Atlassian access proofs and commits per-row binding proof stamps via MutateJiraProjectLink before emitting the mutation audit record

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`
- `pkg/hub:TestJiraLinksAPI_MutatingRoutesSessionOnly`

---

## project.members.assignableroles

**Domain:** project

**Description:** List the roles the caller may assign in a project

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/projects/{id}/members/assignable-roles` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `project_path`; boundaries `project`, `hub`)

**Base Permission:** `project.manage`

**Resource Resolver:** project-from-url

**Effects:** `list-scoped`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`

---

## project.triggersources.github.read

**Domain:** project

**Description:** Read a project's GitHub trigger source settings, readiness, and repository routing status (redacted routing for non-user identities)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/projects/{id}/trigger-sources/github` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `project_path`; boundaries `project`, `hub`)

**Base Permission:** `project.read`

**Resource Resolver:** project-from-url

**Effects:** `read-one`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestProjectGitHubTriggerSettings_ScopedTokens`
- `pkg/hub:TestProjectGitHubTriggerSettings_AgentJWT`

---

## project.triggersources.github.update

**Domain:** project

**Description:** Update a project's GitHub trigger source unmatched-command reply settings

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | PUT | `/api/v1/projects/{id}/trigger-sources/github` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `project_path`; boundaries `project`, `hub`)

**Base Permission:** `github_trigger.configure`

**Resource Resolver:** project-from-url

**Effects:** `update-resource`

### Audit

- **Event Type:** `project.github_trigger_settings.update`
- **Context Fields:** actor_id, project_id
- **Before Fields:** unmatched_command_reply, unmatched_command_text_bytes
- **After Fields:** unmatched_command_reply, unmatched_command_text_bytes
- **Atomic:** Yes

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestProjectGitHubTriggerSettings_ScopedTokens`

---

## project.triggersources.jira.read

**Domain:** project

**Description:** Read a project's Jira trigger source settings (triggers_enabled and link presence); requires hub.jira_triggers, hub.jira_integration, and hub.triggers; refuses agent identities

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/projects/{id}/trigger-sources/jira` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `project_path`; boundaries `project`, `hub`)

**Base Permission:** `project.read`

**Resource Resolver:** project-from-url

**Effects:** `read-one`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestProjectJiraTriggerSettings_ScopedTokensAndRBAC`

---

## project.triggersources.jira.update

**Domain:** project

**Description:** Toggle triggers_enabled on a project's Jira link; requires hub.jira_triggers, hub.jira_integration, and hub.triggers; refuses agent identities

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | PUT | `/api/v1/projects/{id}/trigger-sources/jira` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `project_path`; boundaries `project`, `hub`)

**Base Permission:** `project.update`

**Resource Resolver:** project-from-url

**Effects:** `update-resource`

### Audit

- **Event Type:** `project.jira_trigger_settings.update`
- **Context Fields:** actor_id, project_id
- **Before Fields:** triggers_enabled
- **After Fields:** triggers_enabled
- **Atomic:** Yes

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestProjectJiraTriggerSettings_ScopedTokensAndRBAC`

---

## project.triggersources.chat.read

**Domain:** project

**Description:** Read the project-level chat trigger source switch (group and direct flags) for a project (gated by hub.triggers and hub.chat_triggers)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/projects/{id}/trigger-sources/chat` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `project_path`; boundaries `project`, `hub`)

**Base Permission:** `project.read`

**Resource Resolver:** project-from-url

**Effects:** `read-one`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestChatTriggerSources_AuthzMatrix`

---

## trigger.chat.sources.update

**Domain:** trigger

**Description:** Replace the project-level chat trigger source flags (group and direct) for a project (gated by hub.triggers and hub.chat_triggers; direct=true requires hub.chat_triggers_direct; admin users holding trigger.chat_manage only; direct true->false atomically purges direct chat trigger events/fires)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | PUT | `/api/v1/projects/{id}/trigger-sources/chat` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `project_path`; boundaries `project`, `hub`)

**Base Permission:** `trigger.chat_manage`

**Resource Resolver:** project-from-url

**Effects:** `update-resource`

### Audit

- **Event Type:** `trigger.chat.sources.updated`
- **Context Fields:** project_id, actor_id
- **Before Fields:** group_before, direct_before
- **After Fields:** group_after, direct_after
- **Atomic:** No
- **Non-Atomic Justification:** Durable MutationAuditRecord emitted synchronously via emitMutationAuditSync immediately after transaction commit.

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestChatTriggerSources_AuthzMatrix`

---

## trigger.chat.sources.delete

**Domain:** trigger

**Description:** Disable all project-level chat trigger sources (group=false, direct=false) for a project (gated by hub.triggers and hub.chat_triggers; admin users holding trigger.chat_manage only; purges direct chat trigger events/fires when direct was enabled)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | DELETE | `/api/v1/projects/{id}/trigger-sources/chat` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `project_path`; boundaries `project`, `hub`)

**Base Permission:** `trigger.chat_manage`

**Resource Resolver:** project-from-url

**Effects:** `delete-resource`

### Audit

- **Event Type:** `trigger.chat.sources.deleted`
- **Context Fields:** project_id, actor_id
- **Before Fields:** group_before, direct_before
- **After Fields:** group_after, direct_after
- **Atomic:** No
- **Non-Atomic Justification:** Durable MutationAuditRecord emitted synchronously via emitMutationAuditSync immediately after transaction commit.

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestChatTriggerSources_AuthzMatrix`

---

## agent.message.send

**Domain:** agent.message

**Description:** Send a message to an agent

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| broker_call | — | `broker.inbound` |

**Principals:** `user`, `agent`, `broker`

**Credentials:** `session_jwt`, `agent_jwt`, `broker_token`

**Bearer:** `non_user`

**Base Permission:** `agent.message`

**Resource Resolver:** agent-from-thread

**Effects:** `emit-external-effect`

### Audit

- **Event Type:** `agent.message.send`
- **Context Fields:** actor_id, project_id
- **After Fields:** message_id, target_agent_id
- **Atomic:** No
- **Non-Atomic Justification:** Message dispatch is fire-and-forget; audit recorded before dispatch

### External Effect Policy

- **Delivery:** `fire_and_forget`
- **Failure Mode:** `log_and_continue`
- **Idempotency:** message ID
- **Retry:** no retry for user-sent messages
- **Auth Before Emit:** Yes

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`

---

## inbox.summary.read

**Domain:** inbox

**Description:** Read the caller's aggregated inbox summary across categories (pending_secrets, waiting agents, artifact reviews, chat, decisions). Interactive web sessions and dev credentials receive the full view; user access tokens with inbox:read receive the token view (pending_secrets marked unavailable, excluded from total). Agents, visitors, federated users, and UATs without inbox:read get 403; unsupported methods get 405; 404 while web.inbox_dashboard is off

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/users/me/inbox/summary` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `self_record`; boundaries `project`, `hub`; pinned by `TestUserMeInboxSummary_AuthAndValidation`)

**Base Permission:** `inbox.read`

**Resource Resolver:** self-principal

**Effects:** `list-scoped`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestUserMeInboxSummary_AuthAndValidation`

---

## inbox.messages.stream

**Domain:** inbox

**Description:** Stream best-effort inbox messages for the authenticated user across conversations over SSE (user.<id>.chat.message, user.<id>.chat.dm, user.<id>.message), carrying each message's per-conversation eventfeed cursor. Admits interactive sessions, dev credentials, user access tokens with inbox:read (each delivered message is additionally checked against the token's REST conversation read rules — agent:read for agent DMs, project:read for project topics, hub boundary for user-to-user DMs and projectless groups, project-boundary containment — every token strips session-only metadata, and streams terminate on token revocation or lost project membership), and project visitors while both federation.project_visitors and hub.mcp_server are enabled (delivering only messages in the visitor's own DMs with agents in projects where the visitor holds an active grant, and terminating on grant revocation or user suspension). Refuses agents, non-visitor federated users, and UATs without inbox:read with 403; unsupported methods get 405; 404 while hub.mcp_server is off

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| sse | GET | `/api/v1/users/me/messages/stream` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `self_record`; boundaries `project`, `hub`; pinned by `TestUserMeMessagesStream_AuthAndExperiment`)

**Base Permission:** `inbox.read`

**Resource Resolver:** self-principal

**Effects:** `list-scoped`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestUserMeMessagesStream_AuthAndExperiment`

---

## inbox.message.read

**Domain:** inbox

**Description:** List and read the caller's own inbox messages. A project token lists only messages of its boundary project

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/messages` |
| http_route | GET | `/api/v1/messages/{id}` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `self_record`; boundaries `project`, `hub`)

**Base Permission:** `inbox.read`

**Resource Resolver:** self-principal

**Effects:** `list-scoped`, `read-one`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestInboxToken_ProjectBoundaryFiltersMessages`
- `pkg/hub:TestInboxToken_ProjectMembershipRecheckedOnEveryRequest`

---

## inbox.message.delivery.read

**Domain:** inbox

**Description:** Read the body-free delivery status projection for a message by bare ID (sender, recipient, or conversation reader; experiment hub.message_delivery_status; returns 404 otherwise)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/messages/{id}/delivery` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `self_record`; boundaries `project`, `hub`; pinned by `TestMessageDeliveryStatus_AuthzAndExperiment`)

**Base Permission:** `inbox.read`

**Resource Resolver:** message-participant-or-conversation-reader

**Effects:** `read-one`

**Denial Codes:** `not_found`, `forbidden`

### Tests

- `pkg/hub:TestMessageDeliveryStatus_AuthzAndExperiment`

---

## inbox.message.write

**Domain:** inbox

**Description:** Mark the caller's own inbox messages read. Mark-all by a project token touches only messages of its boundary project

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/messages/{id}/read` |
| http_route | POST | `/api/v1/messages/read-all` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `self_record`; boundaries `project`, `hub`)

**Base Permission:** `inbox.write`

**Resource Resolver:** self-principal

**Effects:** `update-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestInboxToken_MarkAllReadTouchesOnlyVisibleRows`
- `pkg/hub:TestInboxToken_RefusedCredentialKinds`

---

## inbox.channels.list

**Domain:** inbox

**Description:** List the registered message channels: static capability metadata with no records

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/message-channels` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit_self` (self filter `none`; pinned by `TestMessagingStaticMetadata_AnyTokenReads`)

**Resource Resolver:** none

**Effects:** `read-one`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestMessagingStaticMetadata_AnyTokenReads`

### Exemptions

- **authentication_only:** Static channel metadata; carries no user records (scope: static messaging metadata only) — waives: `base_permission`

---

## inbox.capabilities.read

**Domain:** inbox

**Description:** Read the hub messaging capabilities: static capability metadata with no records

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/messaging/capabilities` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit_self` (self filter `none`; pinned by `TestMessagingStaticMetadata_AnyTokenReads`)

**Resource Resolver:** none

**Effects:** `read-one`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestMessagingStaticMetadata_AnyTokenReads`

### Exemptions

- **authentication_only:** Static capability metadata; carries no user records (scope: static messaging metadata only) — waives: `base_permission`

---

## inbox.conversation.list

**Domain:** inbox

**Description:** List the caller's conversations. A group conversation is listed only while the caller can read it (project:read on its project, or the participant rule for a group with no project; a token is checked as its user); a participant row alone does not list it. A token lists only conversations inside its boundary, and a direct conversation with an agent only with agent:read on that agent; the project group union also needs project:read

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/conversations` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `self_record`; boundaries `project`, `hub`)

**Base Permission:** `inbox.read`

**Resource Resolver:** self-principal

**Effects:** `list-scoped`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestConversationListToken_FilteredToBoundary`
- `pkg/hub:TestConversationList_OmitsGroupsOfUnreadableProject`
- `pkg/hub:TestConversationList_GroupReadLookupErrorOmitsRow`

---

## inbox.conversation.create

**Domain:** inbox

**Description:** Create a group conversation in a project. Order: project:read on the project, then (for a token) inbox:write for it, then for a user the create_group action of chat-space-access (project.chat_post on the account; 403 chat_post_denied with details.chat_action create_group and reason read_only without it), all before anything is minted. Agents are not decided by chat-space-access; their message-mode join check follows

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/conversations` |
| http_route | POST | `/api/v1/conversations/` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `project_body`; boundaries `project`, `hub`)

**Base Permission:** `inbox.write`

**Resource Resolver:** project-from-body

**Effects:** `create-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestConversationCreateToken_RequiresInboxWriteAndProjectRead`
- `pkg/hub:TestChatCreateConversation_RequiresCreateGroupAction`

---

## project.conversation.read

**Domain:** project

**Description:** Read a group conversation, its messages and one message. Needs project:read on the conversation's project; a group with no project needs participation, and a token needs inbox:read on a hub boundary for it

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/conversations/{id}` |
| http_route | GET | `/api/v1/conversations/{id}/messages` |
| http_route | GET | `/api/v1/conversations/{id}/messages/{messageId}` |
| http_route | GET | `/api/v1/conversations/{id}/watch` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `conversation_record`; boundaries `project`, `hub`)

**Base Permission:** `project.read`

**Resource Resolver:** conversation-project

**Effects:** `read-one`, `list-scoped`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestGroupConversationToken_ProjectlessGroupRequiresHubBoundary`
- `pkg/hub:TestConversationWatch_AuthzParity`

---

## inbox.conversation.direct.read

**Domain:** inbox

**Description:** Read a direct conversation, its messages and one message. A token needs inbox:read for the peer agent's project and agent:read on the peer agent; a direct conversation between users needs a hub boundary

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/conversations/{id}` |
| http_route | GET | `/api/v1/conversations/{id}/messages` |
| http_route | GET | `/api/v1/conversations/{id}/messages/{messageId}` |
| http_route | GET | `/api/v1/conversations/{id}/watch` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `self_record`; boundaries `project`, `hub`)

**Base Permission:** `inbox.read`

**Resource Resolver:** self-principal

**Effects:** `read-one`, `list-scoped`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestDirectConversationToken_PeerAgentMustBeInsideBoundary`
- `pkg/hub:TestConversationWatch_AuthzParity`

---

## inbox.conversation.message.attachment.download

**Domain:** inbox

**Description:** Download an artifact-backed attachment of a conversation message. Authorizes the message read identically to conversation message get (DM canonical key + cross-project read gate, or group project membership, plus scoped-UAT inbox:read boundary), then checks MayReadAttachments without requiring project:artifact:read; missing or refused attachments answer 404

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/conversations/{id}/messages/{messageId}/attachments/{attachmentId}` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `conversation_record`; boundaries `project`, `hub`)

**Base Permission:** `inbox.read`

**Resource Resolver:** conversation-project

**Effects:** `read-one`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestConversationMessageAttachment_DownloadAuthz`

---

## inbox.conversation.defaultagent.set

**Domain:** inbox

**Description:** Set the default agent of a group conversation. Needs project:read on the conversation's project; a token also needs inbox:write for it. A user on a project conversation then needs the set_default_agent action of chat-thread-access (project.chat_post on the account; 403 chat_post_denied with details.chat_action set_default_agent and reason read_only without it), decided before the body is read; agents and groups with no project are not decided by it

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | PUT | `/api/v1/conversations/{id}/default-agent` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `conversation_record`; boundaries `project`, `hub`)

**Base Permission:** `inbox.write`

**Resource Resolver:** conversation-project

**Effects:** `update-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestConversationCreateToken_RequiresInboxWriteAndProjectRead`
- `pkg/hub:TestChatConversationDefaultAgent_RequiresSetDefaultAgentAction`

---

## inbox.conversation.participant.add

**Domain:** inbox

**Description:** Add a participant to a group conversation. Every caller needs project:read on the conversation's project; an added agent must be in that project and an added user must be a member of it; a token also needs inbox:write for it. A caller who is not a participant or cannot read the group gets the unknown-conversation answer, and an agent of another project the unknown-agent answer. A user on a project conversation then needs the add_participant action of chat-thread-access (project.chat_post on the account; 403 chat_post_denied with details.chat_action add_participant and reason read_only without it), decided before the body is read; agents and groups with no project are not decided by it

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/conversations/{id}/participants` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `conversation_record`; boundaries `project`, `hub`)

**Base Permission:** `inbox.write`

**Resource Resolver:** conversation-project

**Effects:** `update-resource`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestConversationAddParticipant_RequiresProjectReadAndMemberPrincipals`
- `pkg/hub:TestConversationAddParticipant_UnreadableGroupMatchesUnknownConversation`
- `pkg/hub:TestConversationAddParticipant_AgentOfOtherProjectMatchesUnknownAgent`
- `pkg/hub:TestChatConversationAddParticipant_RequiresAddParticipantAction`

---

## inbox.conversation.participant.remove

**Domain:** inbox

**Description:** Remove an agent participant from a group conversation. Human callers only (session or scoped UAT with inbox:write); agents are refused with 403. Caller must be an active participant and hold project:read on the conversation's project (otherwise 404 Conversation), plus the remove_participant action of chat-thread-access (project.chat_post on the account; 403 chat_post_denied with details.chat_action remove_participant and reason read_only without it). Target validation runs only after conversation authz; only principalKind "agent" is allowed (400 otherwise), and unknown, cross-project, or non-participating targets all answer 404 participant not found. Clears default_agent if the removed agent was the group's default agent

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | DELETE | `/api/v1/conversations/{id}/participants/{principalKind}/{principalId}` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `conversation_record`; boundaries `project`, `hub`)

**Base Permission:** `inbox.write`

**Resource Resolver:** conversation-project

**Effects:** `update-resource`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestConversationRemoveParticipant_AuthzMatrix`
- `pkg/hub:TestConversationRemoveParticipant_ClearsDefaultAgent`

---

## inbox.conversation.leave

**Domain:** inbox

**Description:** Leave a conversation the caller takes part in. A token needs inbox:write for the conversation

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/conversations/{id}/leave` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `self_record`; boundaries `project`, `hub`)

**Base Permission:** `inbox.write`

**Resource Resolver:** self-principal

**Effects:** `update-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestConversationLeaveToken_RequiresInboxWrite`

---

## inbox.conversation.delete

**Domain:** inbox

**Description:** Soft-delete a native DM (both participants) or project group thread (delegating to DeleteTopic with last-active-thread protection) behind hub.conversation_lifecycle. Human callers only (session or scoped UAT with inbox:write, plus agent:read on the DM peer or project.chat_post on a group); agents are refused with 403 and invisible conversations get 404

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | DELETE | `/api/v1/conversations/{id}` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `self_record`; boundaries `project`, `hub`)

**Base Permission:** `inbox.write`

**Resource Resolver:** self-principal

**Effects:** `delete-resource`

### Audit

- **Event Type:** `inbox.conversation.delete`
- **Context Fields:** actor_id
- **Before Fields:** conversation_id
- **Atomic:** No
- **Non-Atomic Justification:** Soft-delete records conversations.deleted_at in one transaction; messages remain until chat retention Phase B and lifecycle events publish post-commit

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestConversationLifecycle_DeleteDM_AuthzMatrix`
- `pkg/hub:TestConversationLifecycle_GroupDelete_AuthzAndLastThread`

---

## inbox.conversation.archive

**Domain:** inbox

**Description:** Archive or unarchive a native DM or project group thread behind hub.conversation_lifecycle (idempotent; enforces last-active-thread protection on group archive). Human callers (session or scoped UAT with inbox:write, plus agent:read on the DM peer or project.chat_post on a group) may archive or unarchive their DMs and project group threads; agent callers (agent JWT) are admitted only for same-project non-#general native group threads they created (created_by_kind == agent and created_by == agent.ID) where they remain an active participant. Other agent requests (DMs, #general, other creators' or unknown-creator threads, threads the agent left) are refused with 403 and invisible or cross-project conversations get 404

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/conversations/{id}/archive` |
| http_route | POST | `/api/v1/conversations/{id}/unarchive` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `self_record`; boundaries `project`, `hub`)

**Base Permission:** `inbox.write`

**Resource Resolver:** self-principal

**Effects:** `update-resource`

### Audit

- **Event Type:** `inbox.conversation.archive`
- **Context Fields:** actor_id
- **Before Fields:** conversation_id
- **Atomic:** No
- **Non-Atomic Justification:** Archive/unarchive commits conversations.archived_at in one transaction (guarded for group threads) and emits a best-effort mutation audit record and lifecycle SSE event post-commit

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestConversationLifecycle_ArchiveUnarchive_AuthzMatrix`
- `pkg/hub:TestConversationLifecycle_AgentArchiveUnarchive_AuthzMatrix`

---

## inbox.conversation.bulk

**Domain:** inbox

**Description:** Preview (default dryRun=true) or execute bulk archive or soft-delete of inactive native DMs or project group threads behind hub.conversation_lifecycle. Human callers only (session or scoped UAT with inbox:write; group kinds also require project:read, project-scoped inbox:write, and project.chat_post). Never acts outside the caller's DMs or the named project, re-checks inactivity inside each item's transaction, and enforces last-active-thread protection per group item

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/conversations/bulk` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `self_record`; boundaries `project`, `hub`)

**Base Permission:** `inbox.write`

**Resource Resolver:** self-principal

**Effects:** `delete-resource`, `update-resource`

### Audit

- **Event Type:** `inbox.conversation.bulk`
- **Context Fields:** actor_id
- **Before Fields:** action, inactive_before
- **Atomic:** No
- **Non-Atomic Justification:** Bulk runs per-item transactions through the single-item lifecycle service so last-thread or became-active skips do not abort other items; lifecycle events publish per mutated item post-commit

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestConversationLifecycle_Bulk_AuthzMatrix`
- `pkg/hub:TestConversationLifecycle_Bulk_DirectDryRunExecuteAndScoping`

---

## inbox.conversation.resolve

**Domain:** inbox

**Description:** Resolve a conversation reference. A group reference needs project:read on its project and an agent reference needs agent:read on the agent, for every user caller; a token also needs inbox:read for the result

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/conversations/resolve` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `self_record`; boundaries `project`, `hub`)

**Base Permission:** `inbox.read`

**Resource Resolver:** self-principal

**Effects:** `read-one`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestConversationResolve_GroupReferenceRequiresProjectRead`
- `pkg/hub:TestConversationResolve_AgentReferenceRequiresAgentRead`

---

## project.threadgroup.list

**Domain:** project

**Description:** List a project's chat thread groups. Needs project:read on the project; an agent must belong to it

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/thread-groups` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `project_query`; boundaries `project`, `hub`)

**Base Permission:** `project.read`

**Resource Resolver:** project-from-query

**Effects:** `list-scoped`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestThreadGroups_TokenWithoutInboxWriteReadsOnly`
- `pkg/hub:TestThreadGroups_OtherProjectAgentForbidden`

---

## project.threadgroup.read

**Domain:** project

**Description:** Read a chat thread group. Needs project:read on the group's project; an agent must belong to it

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/thread-groups/{id}` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `thread_group_record`; boundaries `project`, `hub`)

**Base Permission:** `project.read`

**Resource Resolver:** threadgroup-project

**Effects:** `read-one`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestThreadGroups_TokenWithoutInboxWriteReadsOnly`
- `pkg/hub:TestThreadGroups_NonMemberUserForbidden`

---

## inbox.threadgroup.create

**Domain:** inbox

**Description:** Create a chat thread group in a project. Needs project:read on the project (an agent must belong to it); a token also needs inbox:write for it

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/thread-groups` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `project_body`; boundaries `project`, `hub`)

**Base Permission:** `inbox.write`

**Resource Resolver:** project-from-body

**Effects:** `create-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestThreadGroups_TokenWithoutInboxWriteReadsOnly`
- `pkg/hub:TestThreadGroups_SameProjectAgentAllButDelete`

---

## inbox.threadgroup.update

**Domain:** inbox

**Description:** Rename a chat thread group, or add or remove one of its threads. Needs project:read on the group's project (an agent must belong to it); a token also needs inbox:write for it. An added thread must be a live group conversation of the same project

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | PATCH | `/api/v1/thread-groups/{id}` |
| http_route | POST | `/api/v1/thread-groups/{id}/threads` |
| http_route | DELETE | `/api/v1/thread-groups/{id}/threads/{conversationId}` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `thread_group_record`; boundaries `project`, `hub`)

**Base Permission:** `inbox.write`

**Resource Resolver:** threadgroup-project

**Effects:** `update-resource`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestThreadGroups_TokenWithoutInboxWriteReadsOnly`
- `pkg/hub:TestThreadGroups_AddThreadValidation`

---

## inbox.threadgroup.delete

**Domain:** inbox

**Description:** Delete a chat thread group; its threads become ungrouped. Users only (an agent gets 403). Needs project:read on the group's project; a token also needs inbox:write for it

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | DELETE | `/api/v1/thread-groups/{id}` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `thread_group_record`; boundaries `project`, `hub`)

**Base Permission:** `inbox.write`

**Resource Resolver:** threadgroup-project

**Effects:** `delete-resource`

### Audit

- **Event Type:** `inbox.threadgroup.delete`
- **Context Fields:** actor_id, project_id
- **Before Fields:** thread_group_id
- **Atomic:** Yes

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestThreadGroups_SameProjectAgentAllButDelete`
- `pkg/hub:TestThreadGroups_TokenWithoutInboxWriteReadsOnly`

---

## agent.message.target.resolve

**Domain:** agent.message

**Description:** Resolve a messaging target in another project through the agent message authorization. Only a target the caller may message is answered; any other target gets the unknown-target answer

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/messaging/targets/resolve` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `agent_record`; boundaries `project`, `hub`)

**Base Permission:** `agent.message`

**Resource Resolver:** agent-from-query

**Effects:** `read-one`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestMessagingTargetsResolve_TokenNeedsAgentMessage`
- `pkg/hub:TestMessagingTargetsResolve_ReplyOnlyTargetMatchesMissing`

---

## inbox.notification.read

**Domain:** inbox

**Description:** List the caller's notifications. A token lists only rows inside its boundary; with agentId, rows addressed to the agent subscriber need agent:read on that agent, for every user caller

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/notifications` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `self_record`; boundaries `project`, `hub`)

**Base Permission:** `inbox.read`

**Resource Resolver:** self-principal

**Effects:** `list-scoped`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestNotificationToken_RowsFilteredToBoundary`
- `pkg/hub:TestNotificationsByAgent_OtherSubscriberRowsRequireAgentRead`

---

## inbox.notification.ack

**Domain:** inbox

**Description:** Acknowledge the caller's notifications. Ack-all by a project token touches only rows of its boundary project

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/notifications/ack-all` |
| http_route | POST | `/api/v1/notifications/{id}/ack` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `self_record`; boundaries `project`, `hub`)

**Base Permission:** `inbox.write`

**Resource Resolver:** self-principal

**Effects:** `update-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestNotificationToken_RowsFilteredToBoundary`

---

## inbox.notification.subscription.create

**Domain:** inbox

**Description:** Create notification subscriptions. A user caller needs project:read on the project and agent:read on a watched agent; a token also needs inbox:write for the project

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/notifications/subscriptions` |
| http_route | POST | `/api/v1/notifications/subscriptions/bulk` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `project_body`; boundaries `project`, `hub`)

**Base Permission:** `inbox.write`

**Resource Resolver:** project-from-body

**Effects:** `create-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestNotificationSubscription_RequiresProjectAndAgentRead`

---

## inbox.notification.subscription.read

**Domain:** inbox

**Description:** List the caller's notification subscriptions. A token lists only rows inside its boundary

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/notifications/subscriptions` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `self_record`; boundaries `project`, `hub`)

**Base Permission:** `inbox.read`

**Resource Resolver:** self-principal

**Effects:** `list-scoped`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestNotificationToken_RowsFilteredToBoundary`

---

## inbox.notification.subscription.write

**Domain:** inbox

**Description:** Update and delete the caller's notification subscriptions. A token changes only rows inside its boundary

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | PATCH | `/api/v1/notifications/subscriptions/{id}` |
| http_route | DELETE | `/api/v1/notifications/subscriptions/{id}` |
| http_route | POST | `/api/v1/notifications/subscriptions/bulk-delete` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `self_record`; boundaries `project`, `hub`)

**Base Permission:** `inbox.write`

**Resource Resolver:** self-principal

**Effects:** `update-resource`, `delete-resource`

### Audit

- **Event Type:** `inbox.notification.subscription.write`
- **Context Fields:** actor_id
- **Before Fields:** subscription_id
- **Atomic:** Yes

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestNotificationToken_RowsFilteredToBoundary`

---

## inbox.notification.template.create

**Domain:** inbox

**Description:** Create a subscription template. A template filed under a project needs project:read on it; a token also needs inbox:write for it

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/notifications/templates` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `project_body`; boundaries `project`, `hub`)

**Base Permission:** `inbox.write`

**Resource Resolver:** project-from-body

**Effects:** `create-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestNotificationTemplates_ListedOnlyForReadableProjects`

---

## inbox.notification.template.read

**Domain:** inbox

**Description:** List subscription templates: only templates of projects the caller may read, and for a token only templates inside its boundary

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/notifications/templates` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `self_record`; boundaries `project`, `hub`)

**Base Permission:** `inbox.read`

**Resource Resolver:** self-principal

**Effects:** `list-scoped`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestNotificationTemplates_ListedOnlyForReadableProjects`

---

## inbox.notification.template.delete

**Domain:** inbox

**Description:** Delete a subscription template the caller created. A token needs inbox:write for the template's project

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | DELETE | `/api/v1/notifications/templates/{id}` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `self_record`; boundaries `project`, `hub`)

**Base Permission:** `inbox.write`

**Resource Resolver:** self-principal

**Effects:** `delete-resource`

### Audit

- **Event Type:** `inbox.notification.template.delete`
- **Context Fields:** actor_id
- **Before Fields:** template_id
- **Atomic:** Yes

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestNotificationTemplates_ListedOnlyForReadableProjects`

---

## project.conversation.gcsobject.read

**Domain:** project

**Description:** Fetch a gs:// object named in a message of a project group conversation, through the sending agent's assigned service account. Needs project:read on the conversation's project; a token needs it inside its boundary

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/gcs/object` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `conversation_record`; boundaries `project`, `hub`)

**Base Permission:** `project.read`

**Resource Resolver:** message-conversation-project

**Effects:** `read-one`

**Denial Codes:** `not_found`

### Tests

- `pkg/hub:TestGCSObjectToken_ProjectGroupNeedsProjectRead`

---

## web.events.stream

**Domain:** web

**Description:** Stream hub events to the web client. The web server admits only a signed-in web session; a token never opens the stream

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| sse | GET | `/events` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `INTERACTIVE_STATE`)

**Resource Resolver:** event-subjects

**Effects:** `read-one`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestWebEventStream_RefusesUserAccessToken`

### Exemptions

- **authentication_only:** Each requested subject is authorized for the session user when the stream opens; no single resource permission applies (scope: web event stream) — waives: `base_permission`

---

## delegate.get

**Domain:** delegate

**Description:** Get or lazily provision the caller's own stable personal live-agent delegate principal (behind hub.voice_mode)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/delegate` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `INTERACTIVE_STATE`)

**Resource Resolver:** self-principal

**Effects:** `read-one`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestDelegate_EndToEndAndSecurityInvariants`

### Exemptions

- **authentication_only:** The path names no user; the subject is always the authenticated caller's own personal delegate (scope: caller's personal delegate) — waives: `base_permission`

---

## delegate.message.send

**Domain:** delegate

**Description:** Send an outbound message from the caller's personal live-agent delegate to an authorized project agent via live AuthorizeUserToAgent (behind hub.voice_mode)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/delegate/messages` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `self_record`; boundaries `project`, `hub`)

**Base Permission:** `agent.message`

**Resource Resolver:** self-principal

**Effects:** `emit-external-effect`

### Audit

- **Event Type:** `delegate.message.send`
- **Context Fields:** actor_id, executor_id
- **After Fields:** message_id, conversation_id
- **Atomic:** No
- **Non-Atomic Justification:** The message is persisted before fire-and-forget agent dispatch; audit records both owning user and delegate executor

### External Effect Policy

- **Delivery:** `fire_and_forget`
- **Failure Mode:** `log_and_continue`
- **Idempotency:** message ID
- **Retry:** no retry for delegate-sent messages
- **Auth Before Emit:** Yes

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestDelegate_EndToEndAndSecurityInvariants`

---

## delegate.replies.list

**Domain:** delegate

**Description:** List pending containerless replies for the caller's personal delegate, rechecking live owner standing and target access per reply (behind hub.voice_mode)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/delegate/replies` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `INTERACTIVE_STATE`)

**Resource Resolver:** self-principal

**Effects:** `list-scoped`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestDelegate_EndToEndAndSecurityInvariants`

### Exemptions

- **authentication_only:** The path names no user; each returned reply is live-rechecked against AuthorizeUserToAgent for its replying agent (scope: caller's pending delegate replies) — waives: `base_permission`

---

## delegate.replies.ack

**Domain:** delegate

**Description:** Mark a pending containerless delegate reply as presented or acknowledged after rechecking ownership and live target access (behind hub.voice_mode)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/delegate/replies/{id}/ack` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `INTERACTIVE_STATE`)

**Resource Resolver:** self-principal

**Effects:** `update-resource`

### Audit

- **Event Type:** `delegate.replies.ack`
- **Context Fields:** actor_id
- **After Fields:** state
- **Atomic:** Yes

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestDelegate_EndToEndAndSecurityInvariants`

### Exemptions

- **authentication_only:** The path names only the caller's own pending reply; cross-user IDs return 404 and live target access is rechecked (scope: caller's pending delegate reply state) — waives: `base_permission`

---

## delegate.replies.bulkdismiss

**Domain:** delegate

**Description:** Bulk-dismiss snapshot-scoped or explicit pending containerless delegate replies for the caller without overwriting completed replies or later arrivals (behind hub.voice_mode)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/delegate/replies/bulk-dismiss` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `INTERACTIVE_STATE`)

**Resource Resolver:** self-principal

**Effects:** `update-resource`

### Audit

- **Event Type:** `delegate.replies.bulk_dismiss`
- **Context Fields:** actor_id
- **After Fields:** dismissed_count, revision
- **Atomic:** Yes

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub/delegate:TestHandleBulkDismissAndClearPlayed`

### Exemptions

- **authentication_only:** The path names no user; each candidate reply is live-rechecked against AuthorizeUserToAgent and owner/delegate isolation (scope: caller's pending delegate replies) — waives: `base_permission`

---

## delegate.interactions.list

**Domain:** delegate

**Description:** List bounded 7-day read-only reload history (accepted dispatches without outbound body and explicitly completed replies) for the caller's personal delegate, rechecking live owner standing and target access per item (behind hub.voice_mode)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/delegate/interactions` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `INTERACTIVE_STATE`)

**Resource Resolver:** self-principal

**Effects:** `list-scoped`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestDelegate_EndToEndAndSecurityInvariants`

### Exemptions

- **authentication_only:** The path names no user; each returned dispatch and completed reply is live-rechecked against AuthorizeUserToAgent for its target/replying agent (scope: caller's bounded delegate interaction history) — waives: `base_permission`

---

## delegate.interactions.clearplayed

**Domain:** delegate

**Description:** Hide previously played containerless delegate replies from Voice history without deleting messages or completion records (behind hub.voice_mode)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/delegate/interactions/clear-played` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `INTERACTIVE_STATE`)

**Resource Resolver:** self-principal

**Effects:** `update-resource`

### Audit

- **Event Type:** `delegate.interactions.clear_played`
- **Context Fields:** actor_id
- **After Fields:** cleared_count, revision
- **Atomic:** Yes

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub/delegate:TestHandleBulkDismissAndClearPlayed`

### Exemptions

- **authentication_only:** The path names no user; each candidate reply is live-rechecked against AuthorizeUserToAgent and owner/delegate isolation (scope: caller's completed delegate interaction history) — waives: `base_permission`

---

## delegate.sources.get

**Domain:** delegate

**Description:** Reopen a single authorized delegate reply or outbound message source with verbatim body after live owner standing, ownership, and target-agent authorization recheck (behind hub.voice_mode)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/delegate/sources/{message_id}` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `INTERACTIVE_STATE`)

**Resource Resolver:** self-principal

**Effects:** `read-one`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestDelegateSource_AuthzAndNonEnumeration`

### Exemptions

- **authentication_only:** The path names only a message_id hint; ownership and live AuthorizeCallerToAgent are verified before any retention check or body is returned, and unauthorized/deleted/cross-user requests collapse to 404 source_unavailable (scope: caller's own reopened delegate source message) — waives: `base_permission`

---

## chat.prefs.read

**Domain:** chat

**Description:** Read the caller's visibility preference for an agent's chat thread. Needs agent:read on the agent; a token also needs inbox:read for the agent's project

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/chat/prefs` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `agent_record`; boundaries `project`, `hub`)

**Base Permission:** `inbox.read`

**Resource Resolver:** agent-from-query

**Effects:** `read-one`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestChatPrefsToken_RequiresInboxSelectorAndAgentRead`

---

## chat.prefs.update

**Domain:** chat

**Description:** Write the caller's visibility preference for an agent's chat thread. Needs agent:read on the agent; a token also needs inbox:write for the agent's project

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | PUT | `/api/v1/chat/prefs` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `agent_record`; boundaries `project`, `hub`)

**Base Permission:** `inbox.write`

**Resource Resolver:** agent-from-query

**Effects:** `update-resource`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestChatPrefsToken_RequiresInboxSelectorAndAgentRead`

---

## chat.space.list

**Domain:** chat

**Description:** List the chat spaces: the projects the caller can read. A project token lists only its boundary project; the caller's rail preferences need inbox:read on a hub boundary

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/chat/spaces` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `project_collection`; boundaries `project`, `hub`)

**Base Permission:** `project.read`

**Resource Resolver:** project-collection

**Effects:** `list-scoped`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestChatSpacesToken_FilteredToBoundary`

---

## chat.unreadcount.read

**Domain:** chat

**Description:** Count the caller's conversations with unread messages. A token needs inbox:read; threads count only in projects it can read and DMs only where the DM rule passes

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/chat/unread-count` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `self_record`; boundaries `project`, `hub`)

**Base Permission:** `inbox.read`

**Resource Resolver:** self-principal

**Effects:** `read-one`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestChatUnreadCountToken_FilteredToBoundary`

---

## chat.thread.list

**Domain:** chat

**Description:** List the threads of a chat space. Needs project:read on the space's project; each thread carries _capabilities, what the caller may do in it (chat-thread-access)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/chat/spaces/{id}/threads` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `project_path`; boundaries `project`, `hub`)

**Base Permission:** `project.read`

**Resource Resolver:** project-from-path

**Effects:** `list-scoped`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestChatWriteToken_RequiresInboxWrite`

---

## chat.thread.create

**Domain:** chat

**Description:** Create a thread in a chat space. Order: project:read on the space's project, then (for a token) inbox:write for it (plain 403), then, before the body is validated and before any write, a default agent on create needs the set_default_agent action of chat-thread-access and the thread needs the create_thread action of chat-space-access (both project.chat_post on the account; 403 chat_post_denied with details.chat_action and reason read_only without it)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/chat/spaces/{id}/threads` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `project_path`; boundaries `project`, `hub`)

**Base Permission:** `inbox.write`

**Resource Resolver:** project-from-path

**Effects:** `create-resource`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestChatWriteToken_RequiresInboxWrite`
- `pkg/hub:TestChatCreateThread_RequiresCreateThreadAction`
- `pkg/hub:TestChatCreateThread_DefaultAgentNeedsSetDefaultAgent`

---

## chat.space.members.read

**Domain:** chat

**Description:** List the members of a chat space. Needs project:read on the space's project; agent rows also need the agent list scope

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/chat/spaces/{id}/members` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `project_path`; boundaries `project`, `hub`)

**Base Permission:** `project.read`

**Resource Resolver:** project-from-path

**Effects:** `list-scoped`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestChatWriteToken_RequiresInboxWrite`

---

## chat.space.markread

**Domain:** chat

**Description:** Mark every thread of a chat space read for the caller. Needs project:read on the space's project; a token also needs inbox:write for it

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/chat/spaces/{id}/read` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `project_path`; boundaries `project`, `hub`)

**Base Permission:** `inbox.write`

**Resource Resolver:** project-from-path

**Effects:** `update-resource`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestChatWriteToken_RequiresInboxWrite`

---

## chat.space.emoji.update

**Domain:** chat

**Description:** Set or clear the emoji of a chat space. Needs project:update on the space's project

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | PUT | `/api/v1/chat/spaces/{id}/emoji` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `project_path`; boundaries `project`, `hub`)

**Base Permission:** `project.update`

**Resource Resolver:** project-from-path

**Effects:** `update-resource`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestChatWriteToken_RequiresInboxWrite`

---

## chat.topic.read

**Domain:** chat

**Description:** Read a chat thread. Needs project:read on the thread's project

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/chat/topics/{id}` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `conversation_record`; boundaries `project`, `hub`)

**Base Permission:** `project.read`

**Resource Resolver:** conversation-project

**Effects:** `read-one`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestChatWriteToken_RequiresInboxWrite`

---

## chat.topic.update

**Domain:** chat

**Description:** Rename a chat thread or set its default agent. Needs project:read on the thread's project; a token also needs inbox:write for it. Then chat-thread-access decides, before the body is validated: a name needs the rename action and a default agent the set_default_agent action (project.chat_post on the account); a reader without them gets 403 chat_post_denied with details.chat_action and reason read_only, and nothing changes

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | PATCH | `/api/v1/chat/topics/{id}` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `conversation_record`; boundaries `project`, `hub`)

**Base Permission:** `inbox.write`

**Resource Resolver:** conversation-project

**Effects:** `update-resource`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestChatWriteToken_RequiresInboxWrite`
- `pkg/hub:TestChatTopicRename_RequiresRenameAction`
- `pkg/hub:TestChatTopicDefaultAgent_RequiresSetDefaultAgentAction`

---

## chat.topic.delete

**Domain:** chat

**Description:** Delete a chat thread via the shared conversationLifecycle service (soft delete; the last active thread of a space stays). Ungated by hub.conversation_lifecycle (archived-aware last-thread rule applies when enabled). Needs project:read on the thread's project; a token also needs inbox:write for it. Then the delete action of chat-thread-access (project.chat_post on the account); a reader without it gets 403 chat_post_denied with details.chat_action delete and reason read_only, and the thread stays

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | DELETE | `/api/v1/chat/topics/{id}` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `conversation_record`; boundaries `project`, `hub`)

**Base Permission:** `inbox.write`

**Resource Resolver:** conversation-project

**Effects:** `update-resource`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestChatWriteToken_RequiresInboxWrite`
- `pkg/hub:TestChatTopicDelete_RequiresDeleteAction`

---

## chat.conversation.history.topic

**Domain:** chat

**Description:** Read the messages of a chat thread. Decided by chat-thread-access: needs project:read on the thread's project (a caller without it gets the missing-thread answer). _capabilities lists what the caller may do in the thread (post needs project.chat_post on the account, and for a token inbox:write for the project), with reason read_only or token_scope when post is missing; canPost is its post action

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/chat/conversations/{id}/messages` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `conversation_record`; boundaries `project`, `hub`)

**Base Permission:** `project.read`

**Resource Resolver:** chat-thread-access

**Effects:** `read-one`, `list-scoped`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestChatWriteToken_RequiresInboxWrite`

---

## chat.conversation.history.dm

**Domain:** chat

**Description:** Read the messages of one of the caller's DMs. A token needs inbox:read: a DM with an agent needs the agent's project inside its boundary and agent:read on the agent; a DM between users needs a hub boundary

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/chat/conversations/{id}/messages` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `self_record`; boundaries `project`, `hub`)

**Base Permission:** `inbox.read`

**Resource Resolver:** self-principal

**Effects:** `read-one`, `list-scoped`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestChatDirectMessageToken_PeerAgentInsideBoundary`
- `pkg/hub:TestChatHumanDirectMessage_RequiresHubBoundary`

---

## chat.conversation.send.topic

**Domain:** chat

**Description:** Post a message to a chat thread. Decided by chat-thread-access: needs project:read and project.chat_post on the thread's project; a caller without project:read gets the missing-thread answer, and one that reads the thread but may not post gets 403 chat_post_denied with details.reason read_only (no project.chat_post) or token_scope (a token without inbox:write for the project). project.chat_post is checked on a token holder's account, and the project:chat_post selector is not needed (it only lets a token delegate roles that include project.chat_post). Agent recipients need agent:message

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/chat/conversations/{id}/messages` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `conversation_record`; boundaries `project`, `hub`)

**Base Permission:** `inbox.write`

**Resource Resolver:** chat-thread-access

**Effects:** `create-resource`, `emit-external-effect`

### Audit

- **Event Type:** `chat.conversation.send.topic`
- **Context Fields:** actor_id, conversation_key
- **After Fields:** message_id
- **Atomic:** No
- **Non-Atomic Justification:** The message is stored before agent dispatch, which is fire-and-forget

### External Effect Policy

- **Delivery:** `fire_and_forget`
- **Failure Mode:** `log_and_continue`
- **Idempotency:** message ID
- **Retry:** no retry for user-sent messages
- **Auth Before Emit:** Yes

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestChatWriteToken_RequiresInboxWrite`
- `pkg/hub:TestChatSendTopic_RequiresChatPost`

---

## chat.conversation.send.dmagent

**Domain:** chat

**Description:** Post a message to one of the caller's DMs with an agent. Needs agent:message on the agent; a token also needs inbox:write for the agent's project

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/chat/conversations/{id}/messages` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `self_record`; boundaries `project`, `hub`)

**Base Permission:** `inbox.write`

**Resource Resolver:** self-principal

**Effects:** `create-resource`, `emit-external-effect`

### Audit

- **Event Type:** `chat.conversation.send.dmagent`
- **Context Fields:** actor_id, conversation_key
- **After Fields:** message_id
- **Atomic:** No
- **Non-Atomic Justification:** The message is stored before agent dispatch, which is fire-and-forget

### External Effect Policy

- **Delivery:** `fire_and_forget`
- **Failure Mode:** `log_and_continue`
- **Idempotency:** message ID
- **Retry:** no retry for user-sent messages
- **Auth Before Emit:** Yes

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestChatDirectMessageToken_PeerAgentInsideBoundary`

---

## chat.conversation.send.dmuser

**Domain:** chat

**Description:** Post a message to one of the caller's DMs with another user. Every caller needs read access to the peer user record; a token also needs inbox:write on a hub boundary

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/chat/conversations/{id}/messages` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `self_record`; boundaries `hub`)

**Base Permission:** `inbox.write`

**Resource Resolver:** self-principal

**Effects:** `create-resource`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestChatHumanDirectMessage_RequiresHubBoundary`

---

## chat.message.edit

**Domain:** chat

**Description:** Edit one of the caller's chat messages. Only the author edits, and only before an agent replies. A token needs inbox:write, and the message's conversation is re-checked for it first: for a thread, project:read and inbox:write for the thread's project, with a plain 403 when either is missing or the thread is missing or deleted; for a DM, the DM rule. A thread message is then decided by chat-thread-access: project:read on the thread's project now (a session sender who lost it, or a session's message of a deleted thread or of a key that is no thread, gets the missing-thread answer, 404), then the edit_own action (project.chat_post on the account; 403 chat_post_denied with details.chat_action edit_own and reason read_only without it). A DM message is not decided by it

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | PUT | `/api/v1/chat/conversations/{id}/messages/{messageId}` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `conversation_record`; boundaries `project`, `hub`)

**Base Permission:** `inbox.write`

**Resource Resolver:** conversation-project

**Effects:** `update-resource`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestChatMessageEdit_RechecksTargetConversation`
- `pkg/hub:TestChatMessageEdit_RequiresEditOwnAction`
- `pkg/hub:TestChatMessageEdit_SenderWithoutProjectRead_NotFound`

---

## chat.message.delete

**Domain:** chat

**Description:** Delete one of the caller's chat messages (soft delete). Only the author deletes, and only before an agent replies. A token needs inbox:write, and the message's conversation is re-checked for it first: for a thread, project:read and inbox:write for the thread's project, with a plain 403 when either is missing or the thread is missing or deleted; for a DM, the DM rule. A thread message is then decided by chat-thread-access: project:read on the thread's project now (a session sender who lost it, or a session's message of a deleted thread or of a key that is no thread, gets the missing-thread answer, 404), then the delete_own action, which every reader of the thread holds. A DM message is not decided by it

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | DELETE | `/api/v1/chat/conversations/{id}/messages/{messageId}` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `conversation_record`; boundaries `project`, `hub`)

**Base Permission:** `inbox.write`

**Resource Resolver:** conversation-project

**Effects:** `update-resource`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestChatMessageEdit_RechecksTargetConversation`
- `pkg/hub:TestChatMessageDelete_DeleteOwnAction`
- `pkg/hub:TestChatMessageDelete_SenderWithoutProjectRead_NotFound`

---

## chat.conversation.readstate.topic

**Domain:** chat

**Description:** Read the caller's read state on a chat thread. Needs project:read on the thread's project

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/chat/conversations/{id}/read` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `conversation_record`; boundaries `project`, `hub`)

**Base Permission:** `project.read`

**Resource Resolver:** conversation-project

**Effects:** `read-one`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestChatWriteToken_RequiresInboxWrite`

---

## chat.conversation.readstate.dm

**Domain:** chat

**Description:** Read the caller's read state on one of its DMs. A token needs inbox:read under the DM rule

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/chat/conversations/{id}/read` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `self_record`; boundaries `project`, `hub`)

**Base Permission:** `inbox.read`

**Resource Resolver:** self-principal

**Effects:** `read-one`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestChatDirectMessageToken_PeerAgentInsideBoundary`

---

## chat.conversation.markread.topic

**Domain:** chat

**Description:** Move the caller's read marker on a chat thread. Needs project:read on the thread's project; a token also needs inbox:write for it

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/chat/conversations/{id}/read` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `conversation_record`; boundaries `project`, `hub`)

**Base Permission:** `inbox.write`

**Resource Resolver:** conversation-project

**Effects:** `update-resource`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestChatWriteToken_RequiresInboxWrite`

---

## chat.conversation.markread.dm

**Domain:** chat

**Description:** Move the caller's read marker on one of the caller's DMs. A token needs inbox:write under the DM rule

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/chat/conversations/{id}/read` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `self_record`; boundaries `project`, `hub`)

**Base Permission:** `inbox.write`

**Resource Resolver:** self-principal

**Effects:** `update-resource`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestChatDirectMessageToken_PeerAgentInsideBoundary`

---

## chat.conversation.markunread.topic

**Domain:** chat

**Description:** Mark unread for the caller a chat thread. Needs project:read on the thread's project; a token also needs inbox:write for it

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/chat/conversations/{id}/unread` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `conversation_record`; boundaries `project`, `hub`)

**Base Permission:** `inbox.write`

**Resource Resolver:** conversation-project

**Effects:** `update-resource`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestChatWriteToken_RequiresInboxWrite`

---

## chat.conversation.markunread.dm

**Domain:** chat

**Description:** Mark unread for the caller one of the caller's DMs. A token needs inbox:write under the DM rule

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/chat/conversations/{id}/unread` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `self_record`; boundaries `project`, `hub`)

**Base Permission:** `inbox.write`

**Resource Resolver:** self-principal

**Effects:** `update-resource`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestChatDirectMessageToken_PeerAgentInsideBoundary`

---

## chat.conversation.mute.topic

**Domain:** chat

**Description:** Mute or unmute for the caller a chat thread. Needs project:read on the thread's project; a token also needs inbox:write for it

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | PUT | `/api/v1/chat/conversations/{id}/mute` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `conversation_record`; boundaries `project`, `hub`)

**Base Permission:** `inbox.write`

**Resource Resolver:** conversation-project

**Effects:** `update-resource`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestChatWriteToken_RequiresInboxWrite`

---

## chat.conversation.mute.dm

**Domain:** chat

**Description:** Mute or unmute for the caller one of the caller's DMs. A token needs inbox:write under the DM rule

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | PUT | `/api/v1/chat/conversations/{id}/mute` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `self_record`; boundaries `project`, `hub`)

**Base Permission:** `inbox.write`

**Resource Resolver:** self-principal

**Effects:** `update-resource`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestChatDirectMessageToken_PeerAgentInsideBoundary`

---

## chat.conversation.pin.topic

**Domain:** chat

**Description:** Pin or unpin for the caller a chat thread. Needs project:read on the thread's project; a token also needs inbox:write for it

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | PUT | `/api/v1/chat/conversations/{id}/pin` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `conversation_record`; boundaries `project`, `hub`)

**Base Permission:** `inbox.write`

**Resource Resolver:** conversation-project

**Effects:** `update-resource`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestChatWriteToken_RequiresInboxWrite`

---

## chat.conversation.pin.dm

**Domain:** chat

**Description:** Pin or unpin for the caller one of the caller's DMs. A token needs inbox:write under the DM rule

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | PUT | `/api/v1/chat/conversations/{id}/pin` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `self_record`; boundaries `project`, `hub`)

**Base Permission:** `inbox.write`

**Resource Resolver:** self-principal

**Effects:** `update-resource`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestChatDirectMessageToken_PeerAgentInsideBoundary`

---

## chat.conversation.typing.topic

**Domain:** chat

**Description:** Publish the caller's typing indicator on a chat thread. Needs project:read on the thread's project; a token also needs inbox:write for it

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/chat/conversations/{id}/typing` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `conversation_record`; boundaries `project`, `hub`)

**Base Permission:** `inbox.write`

**Resource Resolver:** conversation-project

**Effects:** `update-resource`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestChatWriteToken_RequiresInboxWrite`

---

## chat.conversation.typing.dm

**Domain:** chat

**Description:** Publish the caller's typing indicator on one of the caller's DMs. A token needs inbox:write under the DM rule

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/chat/conversations/{id}/typing` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `self_record`; boundaries `project`, `hub`)

**Base Permission:** `inbox.write`

**Resource Resolver:** self-principal

**Effects:** `update-resource`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestChatDirectMessageToken_PeerAgentInsideBoundary`

---

## chat.conversation.interagent.read

**Domain:** chat

**Description:** Read the messages an agent in one of the caller's DMs exchanged with other agents. Needs DM participation and agent:attach on the agent

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/chat/conversations/{id}/interagent` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `agent_record`; boundaries `project`, `hub`)

**Base Permission:** `agent.attach`

**Resource Resolver:** agent-from-dm-key

**Effects:** `read-one`, `list-scoped`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestChatDirectMessageToken_PeerAgentInsideBoundary`

---

## chat.dm.list

**Domain:** chat

**Description:** List the caller's DMs. A token needs inbox:read and lists only the DMs the DM rule lets it read

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/chat/dms` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `self_record`; boundaries `project`, `hub`)

**Base Permission:** `inbox.read`

**Resource Resolver:** self-principal

**Effects:** `list-scoped`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestChatDMListToken_FilteredToBoundary`

---

## chat.userprefs.read

**Domain:** chat

**Description:** Read the caller's chat rail preferences, a project-less record. A token needs inbox:read on a hub boundary

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/chat/user-prefs` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `self_record`; boundaries `hub`)

**Base Permission:** `inbox.read`

**Resource Resolver:** self-principal

**Effects:** `read-one`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestChatUserPrefsToken_RequiresHubBoundary`

---

## chat.userprefs.update

**Domain:** chat

**Description:** Write the caller's chat rail preferences, a project-less record. A federated caller is refused. A token needs inbox:write on a hub boundary

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | PUT | `/api/v1/chat/user-prefs` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `self_record`; boundaries `hub`)

**Base Permission:** `inbox.write`

**Resource Resolver:** self-principal

**Effects:** `update-resource`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestChatUserPrefsToken_RequiresHubBoundary`
- `pkg/hub:TestChatProfileWrites_FederatedUserRefused`

---

## chat.presence.update

**Domain:** chat

**Description:** Publish the caller's presence. It fans out only on the named projects the caller can read (project:read), each once, at most 1000; the others are left out. A federated caller is refused. A token also needs inbox:write

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/chat/presence` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `project_body`; boundaries `project`, `hub`)

**Base Permission:** `inbox.write`

**Resource Resolver:** project-from-body

**Effects:** `update-resource`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestChatPresence_EveryProjectRequiresProjectRead`
- `pkg/hub:TestChatProfileWrites_FederatedUserRefused`

---

## presence.update

**Domain:** presence

**Description:** Upsert the caller's coarse Scion-wide user presence lease (active/away) for a browser clientId (behind hub.user_presence). Session-only human writer; federated, agent, broker, delegated, and non-active users are refused

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/presence` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `INTERACTIVE_STATE`)

**Resource Resolver:** self-principal

**Effects:** `update-resource`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestUserPresence_EndToEndAndSecurityInvariants`

### Exemptions

- **authentication_only:** The path names no user; the lease always belongs to the authenticated interactive session user (scope: caller's own presence lease) — waives: `base_permission`

---

## presence.offline

**Domain:** presence

**Description:** Clear one clientId presence lease for the authenticated interactive session user on last-tab unload (behind hub.user_presence)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/presence/offline` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `INTERACTIVE_STATE`)

**Resource Resolver:** self-principal

**Effects:** `update-resource`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestUserPresence_EndToEndAndSecurityInvariants`

### Exemptions

- **authentication_only:** The path names no user; the lease deletion always targets the authenticated interactive session user (scope: caller's own presence lease) — waives: `base_permission`

---

## project.presence.read

**Domain:** project

**Description:** Read coarse active/away presence states for eligible active members of one project (behind hub.user_presence). Human callers require an interactive session plus project:read; project-scoped agents read their home project's shared_projects members only

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/projects/{id}/presence` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `agent_jwt`

**Bearer:** `session_only` (reason `INTERACTIVE_STATE`)

**Base Permission:** `project.read`

**Resource Resolver:** project-from-path

**Effects:** `read-one`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestUserPresence_EndToEndAndSecurityInvariants`

---

## chat.search.topic

**Domain:** chat

**Description:** Search the messages of one chat thread. Needs project:read on the thread's project

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/chat/search` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `conversation_record`; boundaries `project`, `hub`)

**Base Permission:** `project.read`

**Resource Resolver:** conversation-project

**Effects:** `list-scoped`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestChatSearchToken_DMRowsNeedInboxRead`

---

## chat.search.project

**Domain:** chat

**Description:** Search the messages of one project's chat. Needs project:read on the project; a token keeps a DM row only when the DM rule lets it read the DM under inbox:read

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/chat/search` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `project_query`; boundaries `project`, `hub`)

**Base Permission:** `project.read`

**Resource Resolver:** project-from-query

**Effects:** `list-scoped`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestChatSearchToken_DMRowsNeedInboxRead`

---

## chat.search.unscoped

**Domain:** chat

**Description:** Search the messages of every project the caller can read. A project token searches only its boundary project; a token keeps a DM row only when the DM rule lets it read the DM under inbox:read

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/chat/search` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `project_collection`; boundaries `project`, `hub`)

**Base Permission:** `project.read`

**Resource Resolver:** project-collection

**Effects:** `list-scoped`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestChatSearchToken_DMRowsNeedInboxRead`

---

## chat.search.dm

**Domain:** chat

**Description:** Search the messages of one of the caller's DMs. A token needs inbox:read under the DM rule

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/chat/search` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `self_record`; boundaries `project`, `hub`)

**Base Permission:** `inbox.read`

**Resource Resolver:** self-principal

**Effects:** `list-scoped`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestChatSearchToken_DMRowsNeedInboxRead`

---

## chat.star.add

**Domain:** chat

**Description:** Star a message for the caller (private). The message must be a live message of the conversation named in the body. A thread needs project:read on its project; a DM needs the caller in a user slot of its key. A token also needs inbox:write: a thread's project, or an agent DM's peer agent project with agent:read on the agent, inside its boundary; a DM between users needs a hub boundary

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | PUT | `/api/v1/chat/stars/{messageId}` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `conversation_record`; boundaries `project`, `hub`)

**Base Permission:** `inbox.write`

**Resource Resolver:** conversation-project

**Effects:** `create-resource`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestChatStars_TokenSelectors`
- `pkg/hub:TestChatStars_PutIdempotentAndPrivate`
- `pkg/hub:TestChatStars_DMTokenBoundaries`

---

## chat.star.read

**Domain:** chat

**Description:** Read the current detail of one of the caller's stars. Needs read access to the star's conversation now (project:read for a thread; the caller in a user slot of a DM key); a token also needs inbox:read under the same rule (a thread's or agent DM's project inside its boundary, agent:read on a DM's agent; a hub boundary for a DM between users)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/chat/stars/{messageId}` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `self_record`; boundaries `project`, `hub`)

**Base Permission:** `inbox.read`

**Resource Resolver:** self-principal

**Effects:** `read-one`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestChatStars_TokenSelectors`
- `pkg/hub:TestChatStars_DetailAndListHideUnreadable`
- `pkg/hub:TestChatStars_DMTokenBoundaries`

---

## chat.star.state

**Domain:** chat

**Description:** Report which of up to 200 messages the caller starred, keeping only live messages in conversations the caller can read now (threads by project:read, DMs by participation); a token keeps only conversations it may read under inbox:read (a thread's or agent DM's project inside its boundary; a hub boundary for a DM between users)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/chat/stars/state` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `self_record`; boundaries `project`, `hub`)

**Base Permission:** `inbox.read`

**Resource Resolver:** self-principal

**Effects:** `list-scoped`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestChatStars_TokenSelectors`
- `pkg/hub:TestChatStars_StateFiltersByAccess`
- `pkg/hub:TestChatStars_DMTokenBoundaries`

---

## chat.star.list

**Domain:** chat

**Description:** List the caller's stars in one conversation (a thread or a DM), newest first, with a sealed cursor. Needs read access to it (project:read for a thread; the caller in a user slot of a DM key); a token also needs inbox:read under the same rule (a thread's or agent DM's project inside its boundary, agent:read on a DM's agent; a hub boundary for a DM between users)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/chat/stars` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `conversation_record`; boundaries `project`, `hub`)

**Base Permission:** `inbox.read`

**Resource Resolver:** conversation-project

**Effects:** `list-scoped`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestChatStars_TokenSelectors`
- `pkg/hub:TestChatStars_ListPaginates`
- `pkg/hub:TestChatStars_DMTokenBoundaries`

---

## chat.star.conversations

**Domain:** chat

**Description:** List the conversations in which the caller has at least one live star (the Starred rail): one row per conversation with its current name, activity and project, no excerpt or count, sorted by activity or name, with a sealed cursor. Each conversation is kept only while the caller can read it now (project:read for a thread; the caller in a user slot of a DM key); a token keeps only conversations it may read under inbox:read (a thread's or agent DM's project inside its boundary, agent:read on a DM's agent; a hub boundary for a DM between users). An optional projectId must be a project the caller can read

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/chat/starred-conversations` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `self_record`; boundaries `project`, `hub`)

**Base Permission:** `inbox.read`

**Resource Resolver:** self-principal

**Effects:** `list-scoped`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestChatStarredConversations_TokenSelectors`
- `pkg/hub:TestChatStarredConversations_GroupsAndPaginates`

---

## chat.conversation.history.starred

**Domain:** chat

**Description:** Read only the caller's starred messages of one conversation (?starred=true), in history order with a sealed cursor bound to the conversation, the caller and the filter. Needs the conversation's normal read access (project:read on a thread's project, participation in a DM) and inbox:read: a token needs inbox:read for the thread's or peer agent's project, or a hub boundary for a DM between users. An around target must itself be starred

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/chat/conversations/{id}/messages` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `conversation_record`; boundaries `project`, `hub`)

**Base Permission:** `inbox.read`

**Resource Resolver:** conversation-project

**Effects:** `read-one`, `list-scoped`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestChatStarredHistory_TokenSelectors`
- `pkg/hub:TestChatStarredHistory_GateAndValidation`

---

## chat.star.remove

**Domain:** chat

**Description:** Remove the caller's own star of a message; always 204. No message or conversation lookup; a project token removes only a star whose stored project is inside its boundary

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | DELETE | `/api/v1/chat/stars/{messageId}` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `self_record`; boundaries `project`, `hub`)

**Base Permission:** `inbox.write`

**Resource Resolver:** self-principal

**Effects:** `update-resource`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestChatStars_TokenSelectors`
- `pkg/hub:TestChatStars_DeleteAlways204`

---

## chat.reaction.add

**Domain:** chat

**Description:** Add a curated emoji reaction to a live message in a native conversation (behind web.chat_reactions). Users need read access (project:read on a thread's project, canonical DM key participation plus DM peer standing check on a DM) and ChatActionReact (project.chat_post on a thread), plus inbox:write for a scoped UAT; agents are authorized by agentThreadPostPolicy on threads and canonical DM participation plus DM peer standing check and cross-project read gate on DMs

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | PUT | `/api/v1/conversations/{id}/messages/{messageId}/reactions/{emoji}` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `conversation_record`; boundaries `project`, `hub`)

**Base Permission:** `inbox.write`

**Resource Resolver:** conversation-project

**Effects:** `create-resource`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestChatReactions_AddRemoveIdempotentAndEnrichment`
- `pkg/hub:TestChatReactions_AuthzAndErrors`
- `pkg/hub:TestChatReactions_AgentReactors`

---

## chat.reaction.remove

**Domain:** chat

**Description:** Remove the caller's own emoji reaction from a live message in a native conversation (behind web.chat_reactions). Users need read access (project:read on a thread's project, canonical DM key participation plus DM peer standing check on a DM) and ChatActionReact (project.chat_post on a thread), plus inbox:write for a scoped UAT; agents are authorized by agentThreadPostPolicy on threads and canonical DM participation plus DM peer standing check and cross-project read gate on DMs

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | DELETE | `/api/v1/conversations/{id}/messages/{messageId}/reactions/{emoji}` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `conversation_record`; boundaries `project`, `hub`)

**Base Permission:** `inbox.write`

**Resource Resolver:** conversation-project

**Effects:** `update-resource`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestChatReactions_AddRemoveIdempotentAndEnrichment`
- `pkg/hub:TestChatReactions_AuthzAndErrors`
- `pkg/hub:TestChatReactions_AgentReactors`

---

## chat.reaction.list.group

**Domain:** chat

**Description:** List all emoji reactions and every reacting actor (with reactedAt) on a message in a group or thread conversation (behind web.chat_reactions). Authorized identically to reading the target message via authorizeConversationMessageRead: needs project:read on the conversation's project (a projectless group needs participation, and a token needs inbox:read on a hub boundary)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/conversations/{id}/messages/{messageId}/reactions` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `conversation_record`; boundaries `project`, `hub`)

**Base Permission:** `project.read`

**Resource Resolver:** conversation-project

**Effects:** `read-one`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestChatReactions_GetDetailRoute`

---

## chat.reaction.list.direct

**Domain:** chat

**Description:** List all emoji reactions and every reacting actor (with reactedAt) on a message in a direct conversation (behind web.chat_reactions). Authorized identically to reading the target message via authorizeConversationMessageRead: needs participation; a token needs inbox:read for the peer agent's project and agent:read on the peer agent (a direct conversation between users needs inbox:read on a hub boundary)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/conversations/{id}/messages/{messageId}/reactions` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `self_record`; boundaries `project`, `hub`)

**Base Permission:** `inbox.read`

**Resource Resolver:** self-principal

**Effects:** `read-one`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestChatReactions_GetDetailRoute`

---

## chat.attachment.upload.project

**Domain:** chat

**Description:** Upload chat attachments to a space (single-request multipart or resumable chunked session behind hub.large_uploads). Needs project:read on the space's project, a token also inbox:write for it, and then the post action of chat-thread-access (project.chat_post on the account; 403 chat_post_denied without it)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/chat/attachments` |
| http_route | POST | `/api/v1/chat/attachments/uploads` |
| http_route | PUT | `/api/v1/chat/attachments/uploads/{sid}` |
| http_route | GET | `/api/v1/chat/attachments/uploads/{sid}` |
| http_route | POST | `/api/v1/chat/attachments/uploads/{sid}/complete` |
| http_route | DELETE | `/api/v1/chat/attachments/uploads/{sid}` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `project_body`; boundaries `project`, `hub`)

**Base Permission:** `inbox.write`

**Resource Resolver:** project-from-body

**Effects:** `create-resource`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestChatProjectUpload_RequiresInboxWriteAndProjectRead`
- `pkg/hub:TestChatUploads_OwnerScopeBindingAndAuthz`

---

## chat.attachment.upload.noproject

**Domain:** chat

**Description:** Upload project-less chat attachments (single-request multipart or resumable chunked session behind hub.large_uploads), reachable only through the messages that reference them. A federated caller is refused. A token needs inbox:write on a hub boundary

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/chat/attachments` |
| http_route | POST | `/api/v1/chat/attachments/uploads` |
| http_route | PUT | `/api/v1/chat/attachments/uploads/{sid}` |
| http_route | GET | `/api/v1/chat/attachments/uploads/{sid}` |
| http_route | POST | `/api/v1/chat/attachments/uploads/{sid}/complete` |
| http_route | DELETE | `/api/v1/chat/attachments/uploads/{sid}` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `self_record`; boundaries `hub`)

**Base Permission:** `inbox.write`

**Resource Resolver:** self-principal

**Effects:** `create-resource`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestChatProjectlessUpload_RequiresHubBoundary`
- `pkg/hub:TestChatProfileWrites_FederatedUserRefused`
- `pkg/hub:TestChatUploads_OwnerScopeBindingAndAuthz`

---

## chat.attachment.upload.agent

**Domain:** chat

**Description:** Upload attachments as the calling agent, stored as artifacts in the agent's own upload scope (ptone/scion#4596). The agent must be in good standing (agentMaySend); the upload is readable only by the agent until a send binds it

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/chat/attachments` |

**Principals:** `agent`

**Credentials:** `agent_jwt`

**Bearer:** `non_user`

**Resource Resolver:** agent-self

**Effects:** `create-resource`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestAgentUpload_RefusedWhenAgentMaySendFalse`
- `pkg/hub:TestAgentUpload_NotInStandingRefused`

### Exemptions

- **internal_only:** The agent uploads into its own upload scope with its own agent JWT; the gate is the agent's standing (the target-independent part of sending), no user permission applies (scope: agent self access) — waives: `base_permission`

---

## chat.attachment.probe

**Domain:** chat

**Description:** Answer where the caller's attachment uploads go (artifact or legacy) and the delivery budget (ptone/scion#4596). Reads and writes nothing

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/chat/attachments` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit_self` (self filter `none`; pinned by `TestAttachmentProbe_AnyTokenReads`)

**Resource Resolver:** self-principal

**Effects:** `read-one`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestAttachmentProbe_AnswersPerCredential`

### Exemptions

- **authentication_only:** Describes the caller's own upload capability (the experiment state for its credential class and the delivery budget); carries no user records (scope: caller self description only) — waives: `base_permission`

---

## chat.attachment.download.project

**Domain:** chat

**Description:** Download a chat attachment of a project. Needs project:read on the project; a session also reads its own uploads and files attached to messages it can read

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/chat/attachments/{id}` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `project_path`; boundaries `project`, `hub`)

**Base Permission:** `project.read`

**Resource Resolver:** attachment-project

**Effects:** `read-one`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestChatAttachmentDownloadToken_ProjectFileNeedsProjectRead`

---

## chat.conversation.promote

**Domain:** chat

**Description:** Promote one of the caller's DMs with an agent into a thread of the agent's space. Needs DM participation, project:read on the agent's project, and the create_thread action of chat-space-access (project.chat_post; 403 chat_post_denied without it); a token also needs inbox:write under the DM rule, and project.chat_post is checked on its holder's account (the project:chat_post selector is not needed)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/chat/conversations/{id}/promote` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `conversation_record`; boundaries `project`, `hub`)

**Base Permission:** `inbox.write`

**Resource Resolver:** conversation-project

**Effects:** `create-resource`, `update-resource`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestChatDirectMessageToken_PeerAgentInsideBoundary`

---

## chat.decision.read

**Domain:** chat

**Description:** Read one version of a decision prompt decision. Needs read access to the prompt's conversation (stored chat_key, falling back to messages.thread_id: project:read for a thread; the caller in a user slot of a DM key), surviving chat retention purge of the prompt message. Agents, visitors and tokens get 403; a missing or unreadable decision is 404. 404 while web.decisions is off

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/decisions/{rowId}` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `INTERACTIVE_STATE`)

**Base Permission:** `inbox.read`

**Resource Resolver:** conversation-project

**Effects:** `read-one`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestDecisionGet_ReadAccess`

---

## chat.decision.answer

**Domain:** chat

**Description:** Answer a decision prompt decision by choice id (the label is copied from the stored row) with optional surface (native, decisions_page or inbox). Needs the right to send in the prompt's conversation (stored chat_key, falling back to messages.thread_id: project:read and project.chat_post for a thread; for a DM, only the user in its key), surviving chat retention purge of the prompt message. Agents, visitors and tokens get 403, and so does a user other than the one an agent-interpreted answer records, or a user the asking agent takes no messages from (MESSAGE_DENIED, the chat send's check; a confirm is not delivered, so it is not checked). A replaced version or an answered one is 409, as is an idempotency key reused for another answer; the first answer wins. Records the answer and a decision-response message, delivers it to the asking agent and publishes decision.updated. 404 while web.decisions is off

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/decisions/{rowId}/answer` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `INTERACTIVE_STATE`)

**Base Permission:** `inbox.write`

**Resource Resolver:** conversation-project

**Effects:** `create-resource`, `emit-external-effect`

### Audit

- **Event Type:** `chat.decision.answer`
- **Context Fields:** actor_id, decision_row_id
- **After Fields:** response_message_id
- **Atomic:** No
- **Non-Atomic Justification:** The answer and its response message are stored in one transaction before agent delivery, which is fire-and-forget

### External Effect Policy

- **Delivery:** `fire_and_forget`
- **Failure Mode:** `log_and_continue`
- **Idempotency:** idempotency_key of the answer
- **Retry:** a client retry with the same idempotency key replays the recorded answer
- **Auth Before Emit:** Yes

**Denial Codes:** `forbidden`, `not_found`, `conflict`

### Tests

- `pkg/hub:TestDecisionAnswer_Authorization`
- `pkg/hub:TestDecisionAnswer_ConcurrentOneWinner`
- `pkg/hub:TestDecisionAnswer_IdempotencyKeyKeepsChecks`
- `pkg/hub:TestDecisionAnswer_AskerRefusesMessages`

---

## chat.decisionprompt.answer

**Domain:** chat

**Description:** Answer every actionable decision of a decision prompt with two or more decisions as one set, by choice id (labels are copied from the stored rows) with optional surface (native, decisions_page or inbox). Needs the right to send in the prompt's conversation (stored chat_key, falling back to messages.thread_id: project:read and project.chat_post for a thread; for a DM, only the user in its key), surviving chat retention purge of the prompt message. Agents and visitors get 403, tokens and other non-session credentials the session-only 403, and a user the asking agent takes no messages from 403 MESSAGE_DENIED (an all-confirm set is not delivered, so it is not checked). A missing or unreadable prompt is 404; a malformed set is 400; a set that does not equal the actionable set is 409 answer_set_changed with fresh views and a reason per row, and stores nothing; an idempotency key reused for other answers is 422. Records one answer per row with a shared batch id and one decision-response message in one transaction, delivers it to the asking agent and publishes decision.updated per row. 404 while web.decisions is off

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/decision-prompts/{messageId}/answers` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `INTERACTIVE_STATE`)

**Base Permission:** `inbox.write`

**Resource Resolver:** conversation-project

**Effects:** `create-resource`, `emit-external-effect`

### Audit

- **Event Type:** `chat.decisionprompt.answer`
- **Context Fields:** actor_id, prompt_message_id, batch_id
- **After Fields:** response_message_id
- **Atomic:** No
- **Non-Atomic Justification:** The answers and their response message are stored in one transaction before agent delivery, which is fire-and-forget

### External Effect Policy

- **Delivery:** `fire_and_forget`
- **Failure Mode:** `log_and_continue`
- **Idempotency:** idempotency_key of the set
- **Retry:** a client retry with the same idempotency key and answers replays the recorded set
- **Auth Before Emit:** Yes

**Denial Codes:** `forbidden`, `not_found`, `conflict`

### Tests

- `pkg/hub:TestDecisionSetAnswer_RecordsAndDeliversOneResponse`
- `pkg/hub:TestDecisionSetAnswer_ChangedSet409`
- `pkg/hub:TestDecisionSetAnswer_Authorization`

---

## chat.secretrequest.read

**Domain:** chat

**Description:** Read a secret-request card (metadata and per-key status, never secret values) plus canRespond and reason. Requires a signed-in user session, recipient membership on the prompt's conversation, and agent.read on the requesting agent. 404 while hub.agent_secrets is off

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/secret-requests/{messageId}` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `INTERACTIVE_STATE`)

**Base Permission:** `agent.read`

**Resource Resolver:** agent

**Effects:** `read-one`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestSecretRequests_EndToEnd`

---

## chat.usersecretrequests.list

**Domain:** chat

**Description:** List open or resolved secret-request cards across the caller's member projects and DMs, with unfiltered open/answerable counts, filtered counts, agent/project facets, sort=recent|project, and cursor pagination. Requires an interactive human session (agents, visitors and UATs get 403); each row requires recipient membership and agent.read on the requesting agent; answerable counts additionally require answering recipient membership and agent.attach. Unsupported methods get 405; 404 while hub.agent_secrets is off

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/users/me/secret-requests` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `INTERACTIVE_STATE`)

**Base Permission:** `agent.read`

**Resource Resolver:** project-collection

**Effects:** `list-scoped`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestUserMeSecretRequests_AuthorizationAndScope`

---

## chat.usercommandrequests.list

**Domain:** chat

**Description:** List open or resolved command-request cards where the caller is the named approver (excluding self-run markdown_block rows), with unfiltered open/answerable counts, filtered counts, agent/project facets, sort=recent|project, and cursor pagination. Requires an interactive human session (agents, visitors, federated callers and UATs get 403); each row requires command-request recipient eligibility matching GET /api/v1/command-requests/{id}. Unsupported methods get 405; 404 while hub.command_requests is off

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/users/me/command-requests` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `INTERACTIVE_STATE`)

**Resource Resolver:** self-principal

**Effects:** `list-scoped`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestUserMeCommandRequests_AuthorizationAndScope`

### Exemptions

- **authentication_only:** The path lists only command requests where approver_user_id equals the authenticated session caller and passes recipient eligibility (matching GET /api/v1/command-requests/{id}); no agent.read permission applies (scope: caller's own approver-scoped command requests) — waives: `base_permission`

---

## chat.commandrequest.read

**Domain:** chat

**Description:** Read a command-request row and its run view (never output), plus the approver's resolved execution container state for the named approver only. Requires an interactive human session and card recipient membership. 404 while hub.command_requests is off

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/command-requests/{id}` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `INTERACTIVE_STATE`)

**Base Permission:** `agent.read`

**Resource Resolver:** agent

**Effects:** `read-one`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestCommandRequests_EndToEnd`

---

## chat.commandrequest.approve

**Domain:** chat

**Description:** Approve a pending command request matching command_sha256, atomically transitioning pending -> approved and inserting a single queued command_runs row for the approver's execution container. Requires an interactive human session, same-origin CSRF check on cookie sessions, recipient membership, named approver match, and an eligible non-stopped execution container. 404 while hub.command_requests is off

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/command-requests/{id}/approve` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `INTERACTIVE_STATE`)

**Base Permission:** `agent.attach`

**Resource Resolver:** agent

**Effects:** `create-resource`, `update-resource`, `emit-external-effect`

### Audit

- **Event Type:** `chat.commandrequest.approve`
- **Context Fields:** actor_id, row_id, agent_id, key, command_sha256
- **After Fields:** run_id, exec_agent_id
- **Atomic:** No
- **Non-Atomic Justification:** Approve CAS and command_runs insert share one transaction; SSE publish, audit event, and async executor launch run post-commit

### External Effect Policy

- **Delivery:** `fire_and_forget`
- **Failure Mode:** `log_and_continue`
- **Idempotency:** idempotency_key (optional)
- **Retry:** repeating the call with the same idempotency_key from the same approver replays the approved run without re-launching
- **Auth Before Emit:** Yes

**Denial Codes:** `forbidden`, `not_found`, `conflict`

### Tests

- `pkg/hub:TestCommandRequests_EndToEnd`

---

## chat.commandrequest.output

**Domain:** chat

**Description:** Read the captured output tail of an approved command run. Requires an interactive human session, caller == run.approver_user_id, and live agent.attach on exec_agent_id (fails closed if deleted). Sets Cache-Control: no-store and bypasses response compression. 404 while hub.command_requests is off

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/command-requests/{id}/output` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `INTERACTIVE_STATE`)

**Base Permission:** `agent.attach`

**Resource Resolver:** agent

**Effects:** `read-one`

### Audit

- **Event Type:** `chat.commandrequest.output`
- **Context Fields:** actor_id, row_id, run_id, exec_agent_id, command_sha256
- **Atomic:** No
- **Non-Atomic Justification:** Read-only output fetch emits output_viewed audit event with metadata only (never output bytes) before writing the response

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestCommandRequestOutput_AuthzAndSharing`

---

## chat.commandrequest.frommessage

**Domain:** chat

**Description:** Create and approve a version-1 command request from a verbatim fenced shell block in an agent-authored chat message, inserting both the approved command_requests row (surface=markdown_block) and the single queued command_runs row in one insert-only transaction. Requires an interactive human session, same-origin CSRF check on cookie sessions, single-addressed-human recipient match, message age < 24 h, verbatim-fence and canonical-hash match, and an eligible non-stopped execution container. 404 while hub.command_requests is off

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/command-requests/from-message` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `INTERACTIVE_STATE`)

**Base Permission:** `agent.attach`

**Resource Resolver:** agent

**Effects:** `create-resource`, `emit-external-effect`

### Audit

- **Event Type:** `chat.commandrequest.frommessage`
- **Context Fields:** actor_id, message_id, agent_id, key, command_sha256
- **After Fields:** row_id, run_id, exec_agent_id
- **Atomic:** No
- **Non-Atomic Justification:** Create-and-approve insert and command_runs insert share one transaction; SSE publish, audit event, and async executor launch run post-commit

### External Effect Policy

- **Delivery:** `fire_and_forget`
- **Failure Mode:** `log_and_continue`
- **Idempotency:** idempotency_key (optional)
- **Retry:** insert-only on version 1; repeating with the same idempotency_key from the same caller replays the approved run, otherwise returns 409 already_resolved with the existing run
- **Auth Before Emit:** Yes

**Denial Codes:** `forbidden`, `not_found`, `conflict`

### Tests

- `pkg/hub:TestCommandRequests_FromMessage_EndToEnd`

---

## chat.commandrequest.dismiss

**Domain:** chat

**Description:** Dismiss a pending command request with an optional reason (<=500 runes), atomically transitioning pending -> dismissed, notifying the requesting agent via a command-response message, and emitting a dismissed audit event. Requires an interactive human session, same-origin CSRF check on cookie sessions, recipient membership, and named approver match. 404 while hub.command_requests is off

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/command-requests/{id}/dismiss` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `INTERACTIVE_STATE`)

**Base Permission:** `agent.attach`

**Resource Resolver:** agent

**Effects:** `update-resource`, `emit-external-effect`

### Audit

- **Event Type:** `chat.commandrequest.dismiss`
- **Context Fields:** actor_id, row_id, agent_id, key, command_sha256
- **After Fields:** status
- **Atomic:** No
- **Non-Atomic Justification:** Dismiss CAS runs in one transaction; SSE publish, audit event, and best-effort agent notification run post-commit

### External Effect Policy

- **Delivery:** `fire_and_forget`
- **Failure Mode:** `log_and_continue`
- **Idempotency:** idempotency_key (optional)
- **Retry:** repeating dismiss on an already-dismissed request is idempotent and returns the dismissed view without re-notifying
- **Auth Before Emit:** Yes

**Denial Codes:** `forbidden`, `not_found`, `conflict`

### Tests

- `pkg/hub:TestCommandRequests_DismissAndWithdraw`

---

## chat.secretrequest.fulfill

**Domain:** chat

**Description:** Fulfill all pending keys of a secret-request card, storing each value at agent scope in the secret backend, notifying the requesting agent via a secret-response message, and emitting fulfilled audit events (never values). Requires a signed-in user session, same-origin browser check, recipient membership, and agent.attach on the requesting agent. 404 while hub.agent_secrets is off

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/secret-requests/{messageId}/fulfill` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `INTERACTIVE_STATE`)

**Base Permission:** `agent.attach`

**Resource Resolver:** agent

**Effects:** `create-resource`, `update-resource`, `emit-external-effect`

### Audit

- **Event Type:** `chat.secretrequest.fulfill`
- **Context Fields:** actor_id, message_id, agent_id, key
- **After Fields:** secret_version
- **Atomic:** No
- **Non-Atomic Justification:** Claim CAS, backend.Set, finish CAS with response message, then fire-and-forget agent delivery

### External Effect Policy

- **Delivery:** `fire_and_forget`
- **Failure Mode:** `log_and_continue`
- **Idempotency:** idempotencyKey (optional)
- **Retry:** repeating the call with the same idempotencyKey from the same user replays the fulfilled result
- **Auth Before Emit:** Yes

**Denial Codes:** `forbidden`, `not_found`, `conflict`

### Tests

- `pkg/hub:TestSecretRequests_EndToEnd`

---

## chat.secretrequest.dismiss

**Domain:** chat

**Description:** Dismiss all or a subset of pending keys on a secret-request card with an optional reason, notifying the requesting agent via a secret-response message and emitting dismissed audit events. Requires a signed-in user session, same-origin browser check, recipient membership, and agent.attach on the requesting agent. 404 while hub.agent_secrets is off

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/secret-requests/{messageId}/dismiss` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `INTERACTIVE_STATE`)

**Base Permission:** `agent.attach`

**Resource Resolver:** agent

**Effects:** `create-resource`, `update-resource`, `emit-external-effect`

### Audit

- **Event Type:** `chat.secretrequest.dismiss`
- **Context Fields:** actor_id, message_id, agent_id, key
- **After Fields:** response_message_id
- **Atomic:** No
- **Non-Atomic Justification:** Dismiss CAS and response message are stored in one transaction before fire-and-forget agent delivery

### External Effect Policy

- **Delivery:** `fire_and_forget`
- **Failure Mode:** `log_and_continue`
- **Idempotency:** idempotencyKey (optional)
- **Retry:** repeating the call with the same idempotencyKey from the same user replays the dismissed result
- **Auth Before Emit:** Yes

**Denial Codes:** `forbidden`, `not_found`, `conflict`

### Tests

- `pkg/hub:TestSecretRequests_EndToEnd`

---

## chat.decisionprompt.dismiss

**Domain:** chat

**Description:** Dismiss open decisions of a decision prompt without answering, once the version is at least 5 minutes old, with an optional plain-text reason (up to 500 characters) and surface (native, decisions_page or inbox). Needs the right to send in the prompt's conversation (stored chat_key, falling back to messages.thread_id: project:read and project.chat_post for a thread; for a DM, only the user in its key; a UAT also needs inbox:write and the prompt's project inside its boundary), surviving chat retention purge of the prompt message. Agents get 403 users_only, visitors and non-session/non-UAT credentials get 403, and a user a live asking agent takes no messages from gets 403 MESSAGE_DENIED. A missing or unreadable prompt is 404; a too-recent version is 409 too_recent with details.availableAt; an already-settled prompt is 409 dismiss_changed (with details.availableAt when a listed row is too recent). Records one outcome=dismiss ($dismissed) answer row per dismissed decision with a shared batch id and one decision-response message in one transaction, delivers it to a live asking agent, and reports deliveryStatus: delivered, held (for the agent's next session), gone (stored without failure, not sent), unreachable (a suspended or stopped asker: stored failed, not sent), failed, or none when nothing new was dismissed; and publishes decision.updated per row. 404 while web.decisions is off

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/decision-prompts/{messageId}/dismiss` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `conversation_record`; boundaries `project`, `hub`; pinned by `TestDecisionPromptDismiss_Authorization`)

**Base Permission:** `inbox.write`

**Resource Resolver:** conversation-project

**Effects:** `create-resource`, `update-resource`, `emit-external-effect`

### Audit

- **Event Type:** `chat.decisionprompt.dismiss`
- **Context Fields:** actor_id, prompt_message_id, batch_id
- **After Fields:** response_message_id
- **Atomic:** No
- **Non-Atomic Justification:** The dismissal answer rows and response message are stored in one transaction before agent delivery, which is fire-and-forget

### External Effect Policy

- **Delivery:** `fire_and_forget`
- **Failure Mode:** `log_and_continue`
- **Idempotency:** idempotencyKey (optional); prompt message ID otherwise
- **Retry:** repeating the call on an already-dismissed prompt returns alreadyDismissed and stores nothing new
- **Auth Before Emit:** Yes

**Denial Codes:** `forbidden`, `not_found`, `conflict`

### Tests

- `pkg/hub:TestDecisionPromptDismiss_Authorization`
- `pkg/hub:TestDecisionPromptDismiss_MinimumAgeAndDelivery`
- `pkg/hub:TestDecisionPromptDismiss_GoneAsker`

---

## chat.projectdecisions.list

**Domain:** chat

**Description:** List pending decision prompts or the append-only recorded answer log for a project, with live waitingOnYou and waitingOnOthers counts and filter facets. Needs project:read on the project, then scopes every prompt, log entry, count, and facet to conversations the caller can read (project topics plus the caller's own canonical DMs with project agents; a UAT token includes DMs only with inbox:read). Agents, visitors and non-session/non-UAT credentials get 403; unsupported methods get 405; 404 while web.decisions is off

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/projects/{id}/decisions` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `project_path`; boundaries `project`, `hub`; pinned by `TestProjectDecisions_TokenAndCallerAuthz`)

**Base Permission:** `project.read`

**Resource Resolver:** project-from-url

**Effects:** `list-scoped`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestProjectDecisions_TokenAndCallerAuthz`
- `pkg/hub:TestProjectDecisions_DMPrivacyAcrossTabsCountsAndFacets`

---

## chat.projectdecisions.suggestions

**Domain:** chat

**Description:** Search uncapped decision filter value suggestions (agent, conversation, or by) for a project. Needs project:read on the project, then scopes every candidate to conversations the caller can read (project topics plus the caller's own canonical DMs with project agents; a UAT token includes DMs only with inbox:read). Agents, visitors and non-session/non-UAT credentials get 403; unsupported methods get 405; 404 while web.decisions is off

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/projects/{id}/decisions/suggestions` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `project_path`; boundaries `project`, `hub`; pinned by `TestProjectDecisionSuggestions_AuthzScopeAndExperiments`)

**Base Permission:** `project.read`

**Resource Resolver:** project-from-url

**Effects:** `list-scoped`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestProjectDecisionSuggestions_AuthzScopeAndExperiments`

---

## chat.userdecisions.list

**Domain:** chat

**Description:** List pending decision prompts or recorded decision answers across every project the caller is a member of and can read, with live waitingOnYou and waitingOnOthers counts, sort=project|recent, optional project narrowing, and filter facets (capped at 200 readable member projects with truncatedProjects). Filters candidate member projects by project:read (a project-bounded UAT sees only its boundary project; a UAT without project:read gets 200 with empty results), then scopes every prompt, log entry, group, count, and facet to conversations the caller can read (project topics plus the caller's own canonical DMs with project agents; a UAT includes DMs only with inbox:read). Non-member projects and project-visitor bindings are excluded even for hub admins. Agents, visitors and non-session/non-UAT credentials get 403; unsupported methods get 405; 404 while web.decisions is off

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/users/me/decisions` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `project_collection`; boundaries `project`, `hub`; pinned by `TestUserMeDecisions_TokenAndCallerAuthz`)

**Base Permission:** `project.read`

**Resource Resolver:** project-collection

**Effects:** `list-scoped`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestUserMeDecisions_TokenAndCallerAuthz`
- `pkg/hub:TestUserMeDecisions_DMPrivacyAndMembershipScope`

---

## chat.userdecisions.suggestions

**Domain:** chat

**Description:** Search uncapped decision filter value suggestions (agent, conversation, or by) across every project the caller is a member of and can read (capped at 200 readable member projects). Filters candidate member projects by project:read (a project-bounded UAT sees only its boundary project; a UAT without project:read gets 200 with empty values), then scopes every candidate to conversations the caller can read (project topics plus the caller's own canonical DMs with project agents; a UAT includes DMs only with inbox:read). Agents, visitors and non-session/non-UAT credentials get 403; unsupported methods get 405; 404 while web.decisions is off

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/users/me/decisions/suggestions` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `project_collection`; boundaries `project`, `hub`; pinned by `TestUserMeDecisionSuggestions_AuthzScopeAndValidation`)

**Base Permission:** `project.read`

**Resource Resolver:** project-collection

**Effects:** `list-scoped`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestUserMeDecisionSuggestions_AuthzScopeAndValidation`

---

## chat.conversation.decisions.topic

**Domain:** chat

**Description:** List open decision prompts in one chat thread with per-viewer prompt counts (oldest first, capped at 100). Needs project:read on the thread's project (a caller without it gets the missing-thread 404); a token also needs inbox:read for the project. Agents and visitors get 403; unsupported methods get 405; unknown query parameters get 400; 404 while web.decisions is off

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/chat/conversations/{id}/decisions` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `conversation_record`; boundaries `project`, `hub`; pinned by `TestConversationDecisions_Authz`)

**Base Permission:** `inbox.read`

**Resource Resolver:** chat-thread-access

**Effects:** `list-scoped`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestConversationDecisions_Authz`

---

## chat.conversation.decisions.dm

**Domain:** chat

**Description:** List open decision prompts in one of the caller's DMs with per-viewer prompt counts (oldest first, capped at 100; user-to-user DMs return an empty list). Needs DM participation; a token also needs inbox:read and agent:read on the peer agent under the DM rule. Agents and visitors get 403; unsupported methods get 405; unknown query parameters get 400; 404 while web.decisions is off

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/chat/conversations/{id}/decisions` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `self_record`; boundaries `project`, `hub`; pinned by `TestConversationDecisions_Authz`)

**Base Permission:** `inbox.read`

**Resource Resolver:** self-principal

**Effects:** `list-scoped`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestConversationDecisions_Authz`

---

## chat.scheduled.list

**Domain:** chat

**Description:** List the caller's own pending, sending and failed scheduled messages in a chat topic or DM. Requires an interactive, unscoped user session (scheduledSendCaller refuses tokens, federated identities, broker-delegated users and agents with 403), plus read access to the topic or DM participation

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/chat/conversations/{id}/scheduled` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `INTERACTIVE_STATE`)

**Base Permission:** `inbox.read`

**Resource Resolver:** chat-thread-access

**Effects:** `list-scoped`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestScheduledSend_PendingVisibleOnlyToSender`
- `pkg/hub:TestScheduledSend_OutsiderRefused`
- `pkg/hub:TestScheduledSend_ScopedTokenRefused`

---

## chat.scheduled.create

**Domain:** chat

**Description:** Schedule a chat message to be sent later as the caller in a topic or DM. Requires an interactive, unscoped user session (scheduledSendCaller refuses tokens, federated identities, broker-delegated users and agents with 403), the same conversation send access as a live send (authorizeChatSend), and counts against the sender's chat send allowance and active scheduled-message cap

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/chat/conversations/{id}/scheduled` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `INTERACTIVE_STATE`)

**Base Permission:** `inbox.write`

**Resource Resolver:** chat-thread-access

**Effects:** `create-resource`

**Denial Codes:** `forbidden`, `not_found`, `conflict`

### Tests

- `pkg/hub:TestScheduledSend_OutsiderRefused`
- `pkg/hub:TestScheduledSend_ScopedTokenRefused`

---

## chat.scheduled.cancel

**Domain:** chat

**Description:** Cancel one of the caller's own pending scheduled chat messages in a conversation. Requires an interactive, unscoped user session (scheduledSendCaller); only the sender's own pending row can be cancelled (409 if already claimed or sent)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | DELETE | `/api/v1/chat/conversations/{id}/scheduled/{scheduledId}` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `INTERACTIVE_STATE`)

**Base Permission:** `inbox.write`

**Resource Resolver:** self-principal

**Effects:** `delete-resource`

### Audit

- **Event Type:** `chat.scheduled.cancel`
- **Context Fields:** principal_id, scheduled_message_id, conversation_key, status
- **Before Fields:** scheduled_message_id, status
- **Atomic:** No
- **Non-Atomic Justification:** CancelScheduledMessage commits the status transition before auditScheduledMessage emits the structured audit event

**Denial Codes:** `forbidden`, `not_found`, `conflict`

### Tests

- `pkg/hub:TestScheduledSend_CancelBeforeFire_NeverSent`
- `pkg/hub:TestScheduledSend_ScopedTokenRefused`

---

## chat.scheduled.sendnow

**Domain:** chat

**Description:** Requeue one of the caller's own missed, interrupted or wake-failed scheduled chat messages for immediate delivery. Requires an interactive, unscoped user session (scheduledSendCaller), conversation send access (authorizeChatSend), and the sender's chat send allowance

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/chat/conversations/{id}/scheduled/{scheduledId}/send-now` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `INTERACTIVE_STATE`)

**Base Permission:** `inbox.write`

**Resource Resolver:** chat-thread-access

**Effects:** `update-resource`

**Denial Codes:** `forbidden`, `not_found`, `conflict`

### Tests

- `pkg/hub:TestScheduledSend_SendNowChecks`
- `pkg/hub:TestScheduledSend_ScopedTokenRefused`

---

## chat.scheduled.dismiss

**Domain:** chat

**Description:** Dismiss one of the caller's own failed scheduled chat messages from the conversation. Requires an interactive, unscoped user session (scheduledSendCaller); only the sender's own row can be dismissed

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/chat/conversations/{id}/scheduled/{scheduledId}/dismiss` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `INTERACTIVE_STATE`)

**Base Permission:** `inbox.write`

**Resource Resolver:** self-principal

**Effects:** `update-resource`

**Denial Codes:** `forbidden`, `not_found`, `conflict`

### Tests

- `pkg/hub:TestScheduledSend_Dismiss`
- `pkg/hub:TestScheduledSend_ScopedTokenRefused`

---

## role.definition.create

**Domain:** role

**Description:** Create a custom role definition (create, import, duplicate). A token needs role:create and role:read on a hub boundary and the holder's live role.create authority; the holder must hold every permission of the role within the token's selectors. A project-scoped definition can be bound in every project, so it is judged on the holder's system-scope authority; a system-scoped definition is refused to every token

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/admin/roles` |
| http_route | POST | `/api/v1/admin/roles/import` |
| http_route | POST | `/api/v1/admin/roles/{id}/duplicate` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `hub_instance`; boundaries `hub`)

**Base Permission:** `role.create`

**Resource Resolver:** hub-scoped

**Effects:** `create-resource`

### Audit

- **Event Type:** `role.definition.create`
- **Context Fields:** actor_id
- **After Fields:** role_name, permissions
- **Atomic:** Yes

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestCustomRoleCreateToken_ProjectScopeJudgedOnHubAuthority`
- `pkg/hub:TestRoleDefinitionWriteToken_SelectorAndBoundaryPerRoute`

### Exemptions

- **authentication_only:** audit obligation waived; full operation contract deferred to AH1 (scope: AF1 catalog only) — waives: `audit_obligation`

---

## role.definition.update

**Domain:** role

**Description:** Update a custom role definition. A token needs role:update and role:read on a hub boundary and the holder's live role.update authority; the holder must hold every permission of the updated role within the token's selectors, judged as for create

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | PUT | `/api/v1/admin/roles/{id}` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `hub_instance`; boundaries `hub`)

**Base Permission:** `role.update`

**Resource Resolver:** hub-scoped

**Effects:** `update-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestRoleDefinitionWriteToken_SelectorAndBoundaryPerRoute`

---

## role.definition.delete

**Domain:** role

**Description:** Delete a custom role definition. A token needs role:delete and role:read on a hub boundary and the holder's live role.delete authority; system roles and roles that are still bound are kept

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | DELETE | `/api/v1/admin/roles/{id}` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `hub_instance`; boundaries `hub`)

**Base Permission:** `role.delete`

**Resource Resolver:** hub-scoped

**Effects:** `delete-resource`

### Audit

- **Event Type:** `role.definition.delete`
- **Context Fields:** actor_id
- **Before Fields:** role_name
- **Atomic:** Yes

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestRoleDefinitionWriteToken_SelectorAndBoundaryPerRoute`

---

## role.binding.create

**Domain:** role.binding

**Description:** Create a role binding (grant authority to a principal) for a custom project role or at system scope. A token needs role_binding:create on a hub boundary and the holder's live role_binding.create authority. A system-scoped binding is refused to every token. For a custom project role the holder must also have current project.manage access to the binding's project and hold every permission of the role in that project within the token's selectors

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/admin/role-bindings` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `hub_instance`; boundaries `hub`)

**Base Permission:** `role_binding.create`

**Resource Resolver:** hub-scoped

**Effects:** `grant-authority`

### Delegation

- **Kind:** `non_amplification`
- Actor must hold all permissions in the bound role (CanDelegate)

### Audit

- **Event Type:** `role_binding_create`
- **Context Fields:** actor_id
- **After Fields:** principal_id, role_name, scope
- **Atomic:** Yes

**Denial Codes:** `forbidden`, `role_assignment_forbidden`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestRoleBindingCreateToken_SystemScopeAlwaysDenied`
- `pkg/hub:TestCustomRoleBindingToken_NeedsCreateSelectorAndProjectAccess`

---

## role.binding.delete

**Domain:** role.binding

**Description:** Delete a system-scoped role binding (revoke authority from a principal). A token needs role_binding:delete on a hub boundary and the holder's live role_binding.delete authority; the constraint-admin lockout guard applies. Deleting a super-admin binding is refused to every token (session only)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | DELETE | `/api/v1/admin/role-bindings/{id}` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `hub_instance`; boundaries `hub`)

**Base Permission:** `role_binding.delete`

**Resource Resolver:** hub-scoped

**Effects:** `revoke-authority`

**Authority Evaluation:** `proposed_post_state`

### Governance

- **Kind:** peer_superior
- Revoking authority from a peer or superior principal requires governance review

### Audit

- **Event Type:** `role_binding_delete`
- **Context Fields:** actor_id
- **Before Fields:** principal_id, role_name, scope
- **Atomic:** Yes

**Denial Codes:** `forbidden`, `role_assignment_forbidden`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestRoleBindingDeleteToken_SuperAdminBindingDenied`
- `pkg/hub:TestRoleBindingDeleteToken_SystemBindingNeedsDeleteSelector`

---

## role.binding.replace

**Domain:** role.binding

**Description:** Atomically replace a system-scoped or custom project-scoped role binding in one transaction. Requires role_binding.delete and role_binding.create at hub scope plus CanDelegate on the new role. System-scoped replacements are refused to every token (session only), super-admin replacements enforce session-only credential, CanDelegate on super-admin, self-lockout, and serialized last-admin checks, and constraint-admin downgrades enforce the admin lockout guard.

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/admin/role-bindings/replace` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `hub_instance`; boundaries `hub`)

**Base Permission:** `role_binding.create`

**Resource Resolver:** hub-scoped

**Effects:** `grant-authority`, `revoke-authority`

### Delegation

- **Kind:** `non_amplification`
- Actor must hold all permissions in the replacement role (CanDelegate), and super-admin delegation authority when replacing a super-admin binding

**Authority Evaluation:** `proposed_post_state`

### Governance

- **Kind:** peer_superior
- Replacing a constraint-admin or super-admin binding enforces admin lockout and last-admin guards

### Audit

- **Event Type:** `role_binding_replace`
- **Context Fields:** actor_id
- **Before Fields:** principal_id, role_name, scope
- **After Fields:** principal_id, role_name, scope
- **Atomic:** Yes

**Denial Codes:** `forbidden`, `role_assignment_forbidden`, `conflict`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestAdminRoleBindingReplace_SystemScopeAndInvariants`

---

## group.member.add

**Domain:** group

**Description:** Add a member to a group. A user access token needs group:addMember on a hub boundary, and the group's closure may carry no authority beyond the token's own

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/groups/{id}/members` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `group_record`; boundaries `hub`)

**Base Permission:** `group.addMember`

**Resource Resolver:** group-from-url

**Effects:** `grant-authority`

### Delegation

- **Kind:** `non_amplification`
- Adding a member to a role-bearing group effectively grants authority; actor must hold the group's role permissions. A user access token is refused when the closure carries a system-scoped binding, and must hold, in each project the closure binds, every permission those bindings carry

### Audit

- **Event Type:** `group_member_add`
- **Context Fields:** actor_id, group_id
- **After Fields:** member_principal_id
- **Atomic:** Yes

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestGroupMemberAddToken_ProjectBindingsOnClosureRequireCallerAuthority`
- `pkg/hub:TestGroupMemberAddToken_SystemBindingsOnClosureDenied`
- `pkg/hub:TestGroupChangeToken_SelectorAndBoundaryPerRoute`

---

## group.member.remove

**Domain:** group

**Description:** Remove a member from a group. A user access token needs group:removeMember on a hub boundary. Removing a member from a group that is the subject of an access constraint is session only

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | DELETE | `/api/v1/groups/{id}/members/{memberType}/{memberId}` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `group_record`; boundaries `hub`)

**Base Permission:** `group.removeMember`

**Resource Resolver:** group-from-url

**Effects:** `revoke-authority`

### Governance

- **Kind:** peer_superior
- Removing from a constraint-bearing group may change effective authority; governed by group role hierarchy

### Audit

- **Event Type:** `group_member_remove`
- **Context Fields:** actor_id, group_id
- **Before Fields:** member_principal_id
- **Atomic:** Yes

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestGroupChangeToken_SelectorAndBoundaryPerRoute`
- `pkg/hub:TestConstraintSubjectGroupToken_MemberRemoveSessionOnly`
- `pkg/hub:TestConstraintSubjectGroupSession_MemberRemoveAndDeleteAdmitted`

---

## group.delete

**Domain:** group

**Description:** Delete a group. A user access token needs group:delete on a hub boundary. Deleting a group that is the subject of an access constraint is session only

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | DELETE | `/api/v1/groups/{id}` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `group_record`; boundaries `hub`)

**Base Permission:** `group.delete`

**Resource Resolver:** group-from-url

**Effects:** `delete-resource`

### Audit

- **Event Type:** `group_delete`
- **Context Fields:** actor_id
- **Before Fields:** group_id, group_name
- **Atomic:** Yes

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestGroupChangeToken_SelectorAndBoundaryPerRoute`
- `pkg/hub:TestConstraintSubjectGroupToken_DeleteSessionOnly`
- `pkg/hub:TestConstraintSubjectGroupSession_MemberRemoveAndDeleteAdmitted`

---

## access.constraint.create

**Domain:** access.constraint

**Description:** Create an access constraint (tighten boundary). A token needs access_constraint:admin and access_constraint:read on a hub boundary and the holder's live access_constraint.admin authority; the preview token and governance checks apply, and the commit re-checks judge the holder's authority within the token's selectors

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/admin/access-constraints` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `hub_instance`; boundaries `hub`)

**Base Permission:** `access_constraint.admin`

**Resource Resolver:** hub-scoped

**Effects:** `tighten-boundary`

**Authority Evaluation:** `before_and_after`

### Governance

- **Kind:** constraint_admin
- Constraint creation requires constraint admin authority

### Audit

- **Event Type:** `access.constraint.create`
- **Context Fields:** actor_id
- **Before Fields:** effective_authority_before
- **After Fields:** constraint_id, constraint_type, target_scope
- **Atomic:** Yes

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestConstraintAdminToken_RequiresConstraintAdminSelector`
- `pkg/hub:TestConstraintCommit_AppliesTokenSelectors`

---

## access.constraint.update

**Domain:** access.constraint

**Description:** Update an access constraint (may relax or tighten boundary). A token needs access_constraint:admin and access_constraint:read on a hub boundary and the holder's live access_constraint.admin authority, and may only tighten: an update that relaxes the boundary (adds permissions, changes subject or scope, or narrows or adds its time window) is session only. The commit re-checks judge the holder's authority within the token's selectors

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | PUT | `/api/v1/admin/access-constraints/{id}` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `hub_instance`; boundaries `hub`)

**Base Permission:** `access_constraint.admin`

**Resource Resolver:** hub-scoped

**Effects:** `relax-boundary`, `tighten-boundary`

**Authority Evaluation:** `before_and_after`

### Governance

- **Kind:** constraint_admin
- Constraint modification requires constraint admin authority; relaxation has higher governance bar

### Audit

- **Event Type:** `access.constraint.update`
- **Context Fields:** actor_id
- **Before Fields:** constraint_id, old_scope
- **After Fields:** new_scope
- **Atomic:** Yes

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestConstraintAdminToken_RequiresConstraintAdminSelector`
- `pkg/hub:TestConstraintRelaxToken_SessionOnly`
- `pkg/hub:TestConstraintCommit_AppliesTokenSelectors`

---

## access.constraint.delete

**Domain:** access.constraint

**Description:** Delete an access constraint (relax boundary). Session only: deleting a boundary relaxes it, and a user access token is refused before the preview token is used

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | DELETE | `/api/v1/admin/access-constraints/{id}` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `GOV_PENDING`)

**Base Permission:** `access_constraint.admin`

**Resource Resolver:** hub-scoped

**Effects:** `relax-boundary`

**Authority Evaluation:** `before_and_after`

### Governance

- **Kind:** constraint_admin
- Constraint deletion relaxes boundary and requires constraint admin authority

### Audit

- **Event Type:** `access.constraint.delete`
- **Context Fields:** actor_id
- **Before Fields:** constraint_id, constraint_type, target_scope
- **After Fields:** effective_authority_after
- **Atomic:** Yes

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestConstraintRelaxToken_SessionOnly`

---

## access.constraint.preview

**Domain:** access.constraint

**Description:** Generate an access constraint preview and read a preview job and its result. A token needs access_constraint:admin on a hub boundary and the holder's live access_constraint.admin authority

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/admin/access-constraint-previews` |
| http_route | GET | `/api/v1/admin/access-constraint-previews/{jobId}` |
| http_route | GET | `/api/v1/admin/access-constraint-previews/{jobId}/result` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `hub_instance`; boundaries `hub`)

**Base Permission:** `access_constraint.admin`

**Resource Resolver:** hub-scoped

**Effects:** `read-one`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestConstraintAdminToken_RequiresConstraintAdminSelector`

---

## credential.token.read

**Domain:** credential

**Description:** List or read the caller's own user access tokens

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/auth/tokens` |
| http_route | GET | `/api/v1/auth/tokens/{id}` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `CREDENTIAL_MANAGEMENT`)

**Base Permission:** `user.read`

**Resource Resolver:** self-principal

**Effects:** `list-scoped`, `read-one`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestSessionOnlyGate_ReasonIsReported`

### Exemptions

- **authentication_only:** Token reads are authenticated-only (user reads own tokens); no per-resource permission required beyond session validity (scope: self-token management only) — waives: `base_permission`

---

## credential.token.create

**Domain:** credential

**Description:** Create a user access token (UAT)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/auth/tokens` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `CREDENTIAL_MANAGEMENT`)

**Base Permission:** `user.read`

**Resource Resolver:** self-principal

**Effects:** `mint-credential`

### Governance

- **Kind:** issuer_credential
- User mints tokens for self; token scopes cannot exceed session authority

### Audit

- **Event Type:** `credential.token.create`
- **Context Fields:** actor_id
- **After Fields:** token_id, scopes
- **Atomic:** Yes

**Denial Codes:** `forbidden`, `scope_violation`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestRS4_IssuerAuthority`
- `pkg/hub:TestRS4_TargetScope`
- `pkg/hub:TestRS4_Audit_Mint`

### Exemptions

- **authentication_only:** Token creation is authenticated-only (user manages own tokens); no per-resource permission required beyond session validity (scope: self-token management only) — waives: `base_permission`

---

## credential.token.revoke

**Domain:** credential

**Description:** Revoke or delete a user access token

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/auth/tokens/{id}/revoke` |
| http_route | DELETE | `/api/v1/auth/tokens/{id}` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `CREDENTIAL_MANAGEMENT`)

**Base Permission:** `user.read`

**Resource Resolver:** self-principal

**Effects:** `revoke-authority`

### Governance

- **Kind:** issuer_credential
- User may revoke own tokens; admin may revoke via hub-admin path

### Audit

- **Event Type:** `credential.token.revoke`
- **Context Fields:** actor_id
- **Before Fields:** token_id, action
- **Atomic:** Yes

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestRS4_Audit_Revoke`
- `pkg/hub:TestRS4_Audit_Delete`

### Exemptions

- **authentication_only:** Token revocation is authenticated-only (user manages own tokens) (scope: self-token management only) — waives: `base_permission`

---

## federation.token.mint

**Domain:** federation

**Description:** Obtain a short-lived user access credential for the caller, signed with the hub's OIDC key, for one peer hub audience listed in server.oidc.user_token_audiences. Only a local human user with status active; a user access token needs federation_token:mint on a hub boundary. 404 while federation.project_visitors is off

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/auth/federation-token` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `self_record`; boundaries `hub`)

**Base Permission:** `federation_token.mint`

**Resource Resolver:** self-principal

**Effects:** `mint-credential`

### Governance

- **Kind:** issuer_credential
- A user obtains a credential for themselves only, for an audience the hub admin allows, with a lifetime capped at one hour; it carries no project or agent claims

### Audit

- **Event Type:** `federation_token_issued`
- **Context Fields:** actor_id, credential_kind
- **After Fields:** audience, jti, expires_at
- **Atomic:** Yes

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestFederationToken_RefusedCallers`
- `pkg/hub:TestFederationToken_UserAccessTokenNeedsMintScope`
- `pkg/hub:TestFederationToken_AudienceAllowList`
- `pkg/hub:TestFederationToken_AuditWritten`
- `pkg/hub:TestFederationToken_AuditFailureIssuesNothing`
- `pkg/hub:TestFederationToken_RefusedCredentialKinds`

---

## user.admin.suspend

**Domain:** user.admin

**Description:** Suspend or reactivate a user account (dispatched from PATCH /api/v1/users/{id} when status field is present). A token needs user:suspend on a hub boundary, checked on the hub-level user record. The caller's own status and changing an invited user's status are refused for every credential

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| internal_dispatch | — | `updateUser:status-field` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `hub_instance`; boundaries `hub`; pinned by `TestUserPatchToken_StatusRequiresSuspendSelector`)

**Base Permission:** `user.suspend`

**Resource Resolver:** user-from-url

**Effects:** `change-principal-status`

### Audit

- **Event Type:** `user.admin.suspend`
- **Context Fields:** actor_id
- **Before Fields:** target_user_id, old_status
- **After Fields:** new_status
- **Atomic:** Yes

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestUserPatchToken_StatusRequiresSuspendSelector`
- `pkg/hub:TestUserPatchToken_SelfStatusGuardStillApplies`
- `pkg/hub:TestUpdateUser_SuspendInvitedUserConflict`

---

## user.admin.invite

**Domain:** user.admin

**Description:** Invite users to the platform (single or bulk) and manage invitation codes (list, create, read stats, read, revoke, delete). The invited record has status invited, the placeholder role member and no role binding or group membership; an invitation code names no role. A token needs user:invite on the hub boundary and the holder's live user.invite authority

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/admin/users/invite` |
| http_route | POST | `/api/v1/admin/users/invite/bulk` |
| http_route | GET | `/api/v1/admin/invites` |
| http_route | POST | `/api/v1/admin/invites` |
| http_route | GET | `/api/v1/admin/invites/stats` |
| http_route | GET | `/api/v1/admin/invites/{id}` |
| http_route | POST | `/api/v1/admin/invites/{id}/revoke` |
| http_route | DELETE | `/api/v1/admin/invites/{id}` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `hub_instance`; boundaries `hub`)

**Base Permission:** `user.invite`

**Resource Resolver:** hub-scoped

**Effects:** `issue-credential`

### Governance

- **Kind:** issuer_credential
- Invitation issues a credential granting platform access

### Audit

- **Event Type:** `user.admin.invite`
- **Context Fields:** actor_id
- **After Fields:** invite_email, invite_id
- **Atomic:** Yes

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestInviteToken_RequiresInviteSelectorAndHubBoundary`
- `pkg/hub:TestInvitationToken_CreatesNoRoleBindingOrGroupMembership`

---

## user.admin.provision

**Domain:** user.admin

**Description:** Pre-register a user (status invited) through POST /api/v1/users; invitation-equivalent, shares the invite creation core; no role, no grants. A token needs user:invite on the hub boundary and the holder's live user.invite authority, checked at the hub user collection; the user_provision audit records the token as the credential. Refused for every caller on a hub running with dev authentication

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/users` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `hub_collection`; boundaries `hub`)

**Base Permission:** `user.invite`

**Resource Resolver:** hub-scoped

**Effects:** `create-resource`, `issue-credential`

### Governance

- **Kind:** issuer_credential
- Pre-registration admits sign-in under invite_only, identical to user.admin.invite

### Audit

- **Event Type:** `user.admin.provision`
- **Context Fields:** actor_id, credential_id, credential_kind
- **After Fields:** target_user_id, email, status, display_name
- **Atomic:** Yes

**Denial Codes:** `forbidden`, `credential_insufficient`, `user_suspended`, `conflict`, `role_assignment_forbidden`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestHandleProvisionUser`
- `pkg/hub:TestProvisionToken_RequiresInviteSelectorAndHubBoundary`
- `pkg/hub:TestProvisionToken_DetailViewNeedsReadSelector`
- `pkg/hub:TestProvisionToken_RecordOutlivesTokenAndHolderAuthority`
- `pkg/hub:TestInvitationToken_CreatesNoRoleBindingOrGroupMembership`

---

## user.admin.promote

**Domain:** user.admin

**Description:** Promote or demote a user's administrative level (dispatched from PATCH /api/v1/users/{id} when role field is present). A token needs user:promote on a hub boundary, checked on the hub-level user record. CanDelegate applies to every change that involves a super-admin binding, so a token never creates or removes one; the last super-admin, self-demotion, invited-user and binding-drift guards apply to every credential, and a token's own role is session-only

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| internal_dispatch | — | `updateUser:role-field` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `hub_instance`; boundaries `hub`; pinned by `TestUserRoleToken_PromotionToAdminDenied`)

**Base Permission:** `user.promote`

**Resource Resolver:** user-from-url

**Effects:** `change-authority`

### Delegation

- **Kind:** `conditional_on_increase`
- Promotion delegation checked only when effective authority increases

**Authority Evaluation:** `before_and_after`

### Audit

- **Event Type:** `user.admin.promote`
- **Context Fields:** actor_id
- **Before Fields:** target_user_id, old_level
- **After Fields:** new_level
- **Atomic:** Yes

**Denial Codes:** `forbidden`, `conflict`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestUserRoleToken_PromotionToAdminDenied`
- `pkg/hub:TestUserRoleToken_LastSuperAdminProtected`
- `pkg/hub:TestUserPatchToken_MixedRoleAndStatusAllOrNothing`

---

## user.admin.delete

**Domain:** user.admin

**Description:** Delete a user account. A token needs user:delete on a hub boundary, checked on the hub-level user record, and is refused while the user holds a direct system-scope role binding of any lifecycle state (403 forbidden, details.reason system_role_binding_held; judged again in the transaction on the bindings the delete removes, 409 conflict with details.reason binding_state_drift), with or without force. The completion of a forced deletion a token requested applies the same rule

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | DELETE | `/api/v1/users/{id}` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `hub_instance`; boundaries `hub`)

**Base Permission:** `user.delete`

**Resource Resolver:** user-from-url

**Effects:** `delete-resource`

### Audit

- **Event Type:** `user.admin.delete`
- **Context Fields:** actor_id
- **Before Fields:** target_user_id, email, role, status
- **Atomic:** Yes

**Denial Codes:** `forbidden`, `last_owner`, `user_delete_blocked`, `conflict`, `user_delete_force_forbidden`, `user_delete_blockers_changed`, `user_deletion_in_progress`, `not_found`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestDeleteUser_GuardOrder`
- `pkg/hub:TestForceDeleteUser_ForbiddenWritesNothing`
- `pkg/hub:TestUserDeleteToken_LastProjectOwnerProtected`
- `pkg/hub:TestUserDeleteToken_SystemBindingHolderRefused`
- `pkg/hub:TestUserDeleteToken_ForceUsesTokenAgentDelete`
- `pkg/hub:TestUserDeleteToken_BindingAddedAfterPreCheckRefused`
- `pkg/hub:TestUserDeleteToken_ForcedCompletionKeepsSystemBinding`
- `pkg/hub:TestUserDeleteToken_ConcurrentlyDeletedUserNotFound`

---

## user.admin.deleteblockers

**Domain:** user.admin

**Description:** List what blocks deleting a user (agents and active delegations), without deleting. A token needs user:delete on a hub boundary, checked on the hub-level user record

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/users/{id}/delete-blockers` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `hub_instance`; boundaries `hub`)

**Base Permission:** `user.delete`

**Resource Resolver:** user-from-url

**Effects:** `read-one`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestUserDeleteBlockers_RequiresUserDelete`
- `pkg/hub:TestUserDeleteReadsToken_RequireDeleteSelectorAndHubBoundary`

---

## user.admin.deletion

**Domain:** user.admin

**Description:** Read the forced deletion of a user: its state and the outcome of each of the user's agents. A token needs user:delete on a hub boundary, checked on the hub-level user record

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/users/{id}/deletion` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `hub_instance`; boundaries `hub`)

**Base Permission:** `user.delete`

**Resource Resolver:** user-from-url

**Effects:** `read-one`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestUserDeletion_RequiresUserDelete`
- `pkg/hub:TestUserDeleteReadsToken_RequireDeleteSelectorAndHubBoundary`

---

## group.read

**Domain:** group

**Description:** Read group details

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/groups/{id}` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Base Permission:** `group.read`

**Resource Resolver:** group-from-url

**Effects:** `read-one`, `list-scoped`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`

---

## quota.group.budgets.read

**Domain:** quota

**Description:** Read pooled raw-token budgets for a user group (behind tokenomics.usage_ledger and tokenomics.token_budgets). Hub admins (quota.read) and group owners/admins see per-member breakdown; regular effective members see pool totals only

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/groups/{id}/usage/budgets` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `group_record`; boundaries `hub`)

**Base Permission:** `quota.read`

**Resource Resolver:** group-from-url

**Effects:** `read-one`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestGroupUsageBudgets_ReadAndAuthz`

---

## group.list

**Domain:** group

**Description:** List groups. Each row is shown only when the caller may read it (group.read); a user access token needs group:read on a hub boundary, and a group with no project resolves to the hub

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/groups` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `group_record`; boundaries `hub`)

**Base Permission:** `group.read`

**Resource Resolver:** group-per-row

**Effects:** `list-scoped`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestExplicitGroupToken_ResolvesHubTarget`

---

## group.create

**Domain:** group

**Description:** Create a new group. A user access token needs group:create on a hub boundary; the target is the hub's group collection. Creating under a parent group runs the member-add delegation check on the parent

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/groups` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `hub_collection`; boundaries `hub`)

**Base Permission:** `group.create`

**Resource Resolver:** hub-scoped

**Effects:** `create-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestGroupCreateToken_RequiresCreateSelectorOnHubBoundary`

---

## group.update

**Domain:** group

**Description:** Update group metadata. A user access token that changes the owner needs group:update and live update access on the group, and for the new owner it must pass the delegation check of a member add on the group's role bindings; group:addMember and the group role hierarchy do not apply. A refused owner change returns one fixed 403, including for a group that does not exist

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | PATCH | `/api/v1/groups/{id}` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `group_record`; boundaries `hub`)

**Base Permission:** `group.update`

**Resource Resolver:** group-from-url

**Effects:** `update-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestGroupChangeToken_SelectorAndBoundaryPerRoute`
- `pkg/hub:TestGroupOwnerChangeToken_RequiresDelegationForNewOwner`

---

## user.read

**Domain:** user

**Description:** Read a user profile

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/users/{id}` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Base Permission:** `user.read`

**Resource Resolver:** user-from-url

**Effects:** `read-one`, `list-scoped`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`

---

## user.list

**Domain:** user

**Description:** List users. A session sees the users it may read. A token needs user:list at the hub collection on a hub boundary, and then sees only the users it may read, each checked as a hub-level user record, so it also needs user:read

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/users` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `hub_collection`; boundaries `hub`)

**Base Permission:** `user.list`

**Resource Resolver:** hub-scoped

**Effects:** `list-scoped`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestUserListToken_RequiresUserListAndHubBoundary`

---

## user.update

**Domain:** user

**Description:** Update another user's profile (display name and preferences). The same PATCH dispatches user.admin.suspend for a status field and user.admin.promote for a role field, and every field's check passes before any write. A token needs user:update on a hub boundary, checked on the hub-level user record; a token PATCH that names no status field is checked as a profile update

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | PATCH | `/api/v1/users/{id}` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `hub_instance`; boundaries `hub`)

**Base Permission:** `user.update`

**Resource Resolver:** user-from-url

**Effects:** `update-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestUserPatchToken_CrossUserProfileRequiresUpdateSelector`
- `pkg/hub:TestUserPatchToken_MixedFieldsAllOrNothing`

---

## user.self.update

**Domain:** user

**Description:** Update the caller's own profile (display name and preferences) through PATCH /api/v1/users/{id} naming the caller's own record. A status field on the caller's own record is refused by the self-status guard

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | PATCH | `/api/v1/users/{id}` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `INTERACTIVE_STATE`)

**Resource Resolver:** self-principal

**Effects:** `update-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestUserPatchToken_SelfProfileSessionOnly`

### Exemptions

- **authentication_only:** The path names the caller's own record, so no resource permission applies to the caller's own profile (scope: caller's own profile fields) — waives: `base_permission`

---

## hub.user.usage.read

**Domain:** hub

**Description:** Read another user's Track 1 token usage summary by billing_user_id (behind tokenomics.usage_ledger). Requires hub.metrics.read on the hub

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/users/{id}/usage` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `hub_instance`; boundaries `hub`)

**Base Permission:** `hub.metrics.read`

**Resource Resolver:** hub-scoped

**Effects:** `read-one`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`

---

## user.usage.self.read

**Domain:** user

**Description:** Read the caller's own Track 1 token usage summary through GET /api/v1/users/{id}/usage naming the caller's own user ID (behind tokenomics.usage_ledger). A project-boundary user access token is restricted to its boundary project

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/users/{id}/usage` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit_self` (self filter `boundary_project`; pinned by `TestUserUsageRead_SelfTokenReadsOwn`)

**Resource Resolver:** self-principal

**Effects:** `read-one`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestUserUsageRead_SelfTokenReadsOwn`

### Exemptions

- **authentication_only:** Returns only the caller's own Track 1 token usage; carries no other user's records (scope: caller's own Track 1 token usage only) — waives: `base_permission`

---

## hub.user.usage.budgets.read

**Domain:** hub

**Description:** Read another user's raw-token budgets and current window state (behind tokenomics.usage_ledger and tokenomics.token_budgets). Requires hub.metrics.read on the hub

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/users/{id}/usage/budgets` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `hub_instance`; boundaries `hub`)

**Base Permission:** `hub.metrics.read`

**Resource Resolver:** hub-scoped

**Effects:** `read-one`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`

---

## user.usage.budgets.self.read

**Domain:** user

**Description:** Read the caller's own raw-token budgets through GET /api/v1/users/{id}/usage/budgets naming the caller's own user ID (behind tokenomics.usage_ledger and tokenomics.token_budgets). A project-boundary user access token restricts user_project rows to its boundary project

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/users/{id}/usage/budgets` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit_self` (self filter `boundary_project`; pinned by `TestUserUsageBudgetsRead_SelfTokenReadsOwn`)

**Resource Resolver:** self-principal

**Effects:** `read-one`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestUserUsageBudgetsRead_SelfTokenReadsOwn`

### Exemptions

- **authentication_only:** Returns only the caller's own raw-token budgets; carries no other user's records (scope: caller's own raw-token budgets only) — waives: `base_permission`

---

## quota.user.usage.budgets.override

**Domain:** quota

**Description:** Set or clear an admin override on a user's raw-token budget state row (behind tokenomics.usage_ledger and tokenomics.token_budgets). Requires quota.update on the hub

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/users/{id}/usage/budgets/{budgetId}:override` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `hub_instance`; boundaries `hub`)

**Base Permission:** `quota.update`

**Resource Resolver:** hub-scoped

**Effects:** `update-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`

---

## role.read

**Domain:** role

**Description:** Read role definitions and the permission registry. A token needs role:read on a hub boundary; the write methods on the same routes also need their own selector

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/admin/roles` |
| http_route | GET | `/api/v1/admin/roles/{id}` |
| http_route | GET | `/api/v1/admin/roles/export` |
| http_route | HEAD | `/api/v1/admin/roles/export` |
| http_route | GET | `/api/v1/admin/roles/{id}/export` |
| http_route | HEAD | `/api/v1/admin/roles/{id}/export` |
| http_route | GET | `/api/v1/admin/permissions` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `hub_instance`; boundaries `hub`)

**Base Permission:** `role.read`

**Resource Resolver:** hub-scoped

**Effects:** `read-one`, `list-scoped`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestRoleReadToken_DoesNotAdmitRoleWrites`
- `pkg/hub:TestRoleRoutesToken_WriteMethodsNeedWriteSelectors`

---

## role.binding.read

**Domain:** role.binding

**Description:** Read role binding assignments

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/admin/role-bindings` |
| http_route | GET | `/api/v1/admin/role-bindings/user/{userId}` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `hub_instance`; boundaries `hub`)

**Base Permission:** `role_binding.read`

**Resource Resolver:** hub-scoped

**Effects:** `read-one`, `list-scoped`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestRoleReadToken_DoesNotAdmitRoleWrites`

---

## role.binding.effectivepermissions

**Domain:** role.binding

**Description:** Resolve a user principal's effective permissions and grant provenance. A token needs role_binding:read on a hub boundary; HEAD answers whether the caller may read it

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/admin/effective-permissions` |
| http_route | HEAD | `/api/v1/admin/effective-permissions` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `hub_instance`; boundaries `hub`)

**Base Permission:** `role_binding.read`

**Resource Resolver:** hub-scoped

**Effects:** `read-one`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestAdminEffectivePermissions_CallerGates`

---

## access.constraint.read

**Domain:** access.constraint

**Description:** Read access constraint definitions and the principals a constraint affects. A token needs access_constraint:read on a hub boundary; the write methods on the same routes also need access_constraint:admin

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/admin/access-constraints` |
| http_route | GET | `/api/v1/admin/access-constraints/{id}` |
| http_route | GET | `/api/v1/admin/access-constraints/{id}/affected-principals` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `hub_instance`; boundaries `hub`)

**Base Permission:** `access_constraint.read`

**Resource Resolver:** hub-scoped

**Effects:** `read-one`, `list-scoped`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestConstraintReadToken_DoesNotAdmitConstraintAdmin`
- `pkg/hub:TestConstraintWriteRoutesToken_WriteMethodsNeedAdminSelector`

---

## hub.audit.constraint

**Domain:** hub

**Description:** Read one access constraint's audit history. hub.audit.read is a hub-level permission: a token needs hub_audit:read on a hub boundary and is checked against the hub-level constraint record; a denied caller gets the same not-found answer as for a missing constraint

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/admin/access-constraints/{id}/audit` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `hub_instance`; boundaries `hub`)

**Base Permission:** `hub.audit.read`

**Resource Resolver:** hub-scoped

**Effects:** `read-one`

**Denial Codes:** `not_found`

### Tests

- `pkg/hub:TestConstraintAuditToken_RequiresHubAuditReadOnHubBoundary`

---

## user.session.logout

**Domain:** user

**Description:** Sign-in flow logout step; the hub holds no server-side session state for it to change

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/auth/logout` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `non_user`

**Resource Resolver:** none

**Effects:** `update-resource`

### Tests

- `pkg/hub:TestBearerDisposition_EveryRoutePatternCovered`

### Exemptions

- **authentication_only:** Sign-in flow step that reads and changes no hub state; no resource permission applies (scope: session logout) — waives: `base_permission`, `denial_codes`

---

## user.session.revoke

**Domain:** user

**Description:** Revoke every cookie session of a user (platform admin only)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/users/{id}/revoke-sessions` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `SESSION_RECOVERY`)

**Resource Resolver:** user-from-url

**Effects:** `revoke-authority`

### Governance

- **Kind:** peer_superior
- Only an unscoped local platform admin may revoke another user's sessions

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestSessionOnlyGate_ReasonIsReported`

### Exemptions

- **hub_admin:** Platform-admin role check (requireAdminFor); the session generation increment is logged, not audited (scope: user session revocation) — waives: `base_permission`, `audit_obligation`

---

## user.terminalworkspace

**Domain:** user

**Description:** Read or replace the caller's own terminal workspace

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/users/me/terminal-workspace` |
| http_route | PUT | `/api/v1/users/me/terminal-workspace` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `INTERACTIVE_STATE`)

**Resource Resolver:** self-principal

**Effects:** `read-one`, `update-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestSessionOnlyGate_ReasonIsReported`

### Exemptions

- **authentication_only:** The path names no user; the subject is always the caller, so no resource permission applies (scope: caller's own terminal workspace) — waives: `base_permission`

---

## user.execcontainer

**Domain:** user

**Description:** Read, set, or clear the caller's own execution container registration

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/users/me/exec-container` |
| http_route | PUT | `/api/v1/users/me/exec-container` |
| http_route | DELETE | `/api/v1/users/me/exec-container` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `INTERACTIVE_STATE`)

**Resource Resolver:** self-principal

**Effects:** `read-one`, `update-resource`, `delete-resource`

### Audit

- **Event Type:** `user.exec_container.set, user.exec_container.clear`
- **Context Fields:** actor_id
- **Before Fields:** agent_id
- **After Fields:** agent_id
- **Atomic:** No
- **Non-Atomic Justification:** Single-row per-user upsert/delete; best-effort synchronous mutation audit follows PutUserExecContainer and DeleteUserExecContainer

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestSessionOnlyGate_ReasonIsReported`

### Exemptions

- **authentication_only:** The path names no user; the subject is always the caller, so no resource permission applies (scope: caller's own execution container registration) — waives: `base_permission`

---

## user.skillinjection.update

**Domain:** user.skillinjection

**Description:** Add, replace or remove the skills injected into the caller's own agents. A user access token needs user_skill_injection:update on a hub boundary

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | DELETE | `/api/v1/users/me/injected-skills/{id}` |
| http_route | POST | `/api/v1/users/me/injected-skills` |
| http_route | PUT | `/api/v1/users/me/injected-skills` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `self_record`; boundaries `hub`)

**Base Permission:** `user_skill_injection.update`

**Resource Resolver:** self-principal

**Effects:** `create-resource`, `update-resource`, `delete-resource`

### Audit

- **Event Type:** `user.skillinjection.update`
- **Context Fields:** actor_id
- **Before Fields:** skill_injection_id
- **Atomic:** Yes

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestUserInjectedSkillsWrite_TokenNeedsUpdateScope`
- `pkg/hub:TestUserInjectedSkillsWrite_ProjectBoundaryTokenDenied`
- `pkg/hub:TestUserInjectedSkillsWrite_SessionAndDevUnchanged`
- `pkg/hub:TestUserInjectedSkillsWrite_FederatedUserDenied`

---

## user.skillinjection.read

**Domain:** user.skillinjection

**Description:** List the skills injected into the caller's own agents. Any token of the holder reads its own entries; the entries belong to no project

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/users/me/injected-skills` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit_self` (self filter `none`; pinned by `TestUserInjectedSkillsList_AnyTokenReadsOwnEntries`)

**Resource Resolver:** self-principal

**Effects:** `list-scoped`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestUserInjectedSkillsList_AnyTokenReadsOwnEntries`

### Exemptions

- **authentication_only:** The path names no user; the subject is always the caller, and the list carries only the caller's own entries (scope: caller's own user-scope injected skills) — waives: `base_permission`

---

## template.user.read

**Domain:** template

**Description:** List, read or download the caller's own user-scope templates. A user access token needs template:read on a hub boundary

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/users/me/templates` |
| http_route | GET | `/api/v1/users/me/templates/{id}` |
| http_route | GET | `/api/v1/users/me/templates/{id}/download` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `catalog_record`; boundaries `hub`)

**Base Permission:** `template.read`

**Resource Resolver:** self-principal

**Effects:** `read-one`, `list-scoped`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestUserTemplateWrite_RequiresTemplateSelector`

---

## template.user.create

**Domain:** template

**Description:** Create a template in the caller's own user scope; the scope and owner are the caller. A user access token needs template:create on a hub boundary

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/users/me/templates` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `catalog_record`; boundaries `hub`)

**Base Permission:** `template.create`

**Resource Resolver:** self-principal

**Effects:** `create-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestUserTemplateWrite_RequiresTemplateSelector`
- `pkg/hub:TestUserTemplateWrites_FederatedUserRefused`

---

## template.user.update

**Domain:** template

**Description:** Update, upload to or finalize one of the caller's own user-scope templates. A user access token needs template:update on a hub boundary

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | PUT | `/api/v1/users/me/templates/{id}` |
| http_route | POST | `/api/v1/users/me/templates/{id}/upload` |
| http_route | POST | `/api/v1/users/me/templates/{id}/finalize` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `catalog_record`; boundaries `hub`)

**Base Permission:** `template.update`

**Resource Resolver:** self-principal

**Effects:** `update-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestUserTemplateWrite_RequiresTemplateSelector`
- `pkg/hub:TestUserTemplateWrites_FederatedUserRefused`

---

## template.user.delete

**Domain:** template

**Description:** Delete one of the caller's own user-scope templates, through /api/v1/users/me/templates/{id} or /api/v1/templates/{id}. A user access token needs template:delete on a hub boundary

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | DELETE | `/api/v1/users/me/templates/{id}` |
| http_route | DELETE | `/api/v1/templates/{id}` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `catalog_record`; boundaries `hub`)

**Base Permission:** `template.delete`

**Resource Resolver:** self-principal

**Effects:** `delete-resource`

### Audit

- **Event Type:** `template.delete`
- **Context Fields:** actor_id
- **Before Fields:** template_id, template_name
- **Atomic:** Yes

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestUserTemplateWrite_RequiresTemplateSelector`
- `pkg/hub:TestUserTemplateWrites_FederatedUserRefused`

---

## hub.audit.effectiveaccess

**Domain:** hub

**Description:** Read any principal's effective access composition at the system scope. A token needs hub_audit:read on a hub boundary; HEAD answers whether the caller may read it

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/admin/effective-access` |
| http_route | HEAD | `/api/v1/admin/effective-access` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `hub_instance`; boundaries `hub`)

**Base Permission:** `hub.audit.read`

**Resource Resolver:** hub-scoped

**Effects:** `read-one`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestHubAuditToken_EffectiveAccessAndCrossPrincipalExplain`

---

## hub.audit.explain

**Domain:** hub

**Description:** Explain another principal's authorization, or compare two principals' effective permissions. A token needs hub_audit:read on a hub boundary; grant details of the other principal are redacted

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/authz/explain` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `hub_instance`; boundaries `hub`)

**Base Permission:** `hub.audit.read`

**Resource Resolver:** hub-scoped

**Effects:** `read-one`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestHubAuditToken_EffectiveAccessAndCrossPrincipalExplain`

---

## user.self.explain

**Domain:** user

**Description:** Explain the caller's own authorization. A token's decisions apply its ceiling and boundary, and its effective permission list holds only the permissions it may use; a project-boundary token explains only targets in its boundary project, while its holder is a current member of that project

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/authz/explain` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit_self` (self filter `boundary_project`; pinned by `TestExplainSelfToken_ProjectBoundaryLimitedToItsProject`)

**Resource Resolver:** self-principal

**Effects:** `read-one`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestExplainSelfToken_ProjectBoundaryLimitedToItsProject`

### Exemptions

- **authentication_only:** Explains the caller's own authorization; every explained decision runs with the caller's own credential (scope: caller's own authorization only) — waives: `base_permission`

---

## user.self.profile

**Domain:** user

**Description:** Read the caller's own profile and preferences. Any token reads its holder's own profile. A visitor reads its own federated account; an unlinked federated user is refused

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/auth/me` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`, `federated_user`

**Bearer:** `admit_self` (self filter `none`; pinned by `TestSelfIdentityReadsToken_AnyTokenReads`)

**Resource Resolver:** self-principal

**Effects:** `read-one`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestSelfIdentityReadsToken_AnyTokenReads`
- `pkg/hub:TestSelfReadCredential_VisitorIdentityOnly`
- `pkg/hub:TestVisitorRoute_AuthMeReturnsVisitorOwnProfile`
- `pkg/hub:TestVisitorRoute_UnlinkedFederatedUserUnchanged`

### Exemptions

- **authentication_only:** Reads the caller's own profile; carries no authority (scope: caller's own profile only) — waives: `base_permission`

---

## user.self.scopes

**Domain:** user

**Description:** List the token selectors and, for a requested boundary, the caller's own mint eligibility for each. Any token reads the selector list. Eligibility needs an interactive session: a token request naming a boundary or project is refused

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/auth/scopes` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit_self` (self filter `none`; pinned by `TestSelfIdentityReadsToken_AnyTokenReads`)

**Resource Resolver:** self-principal

**Effects:** `read-one`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestSelfIdentityReadsToken_AnyTokenReads`
- `pkg/hub:TestAuthScopes_TokenCannotRequestBoundaryEligibility`

### Exemptions

- **authentication_only:** Lists the selector catalog and the caller's own mint eligibility; carries no authority (scope: selector catalog and caller's own eligibility only) — waives: `base_permission`

---

## user.self.adminstatus

**Domain:** user

**Description:** Read the caller's own admin status and system-scope permissions. For a token the permission list holds only the permissions its ceiling allows that are eligible for its boundary kind

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/auth/admin-status` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit_self` (self filter `none`; pinned by `TestAdminStatusToken_ReportsCeilingIntersection`)

**Resource Resolver:** self-principal

**Effects:** `read-one`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestAdminStatusToken_ReportsCeilingIntersection`

### Exemptions

- **authentication_only:** Reads the caller's own admin status; a token's permission list is limited to its ceiling and boundary (scope: caller's own admin status only) — waives: `base_permission`

---

## user.self.groups

**Domain:** user

**Description:** List the caller's own effective groups. A project-boundary token lists groups that belong to no project and the groups of its boundary project, the latter only while its holder is a current member of that project

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/users/me/groups` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit_self` (self filter `boundary_project`; pinned by `TestMyGroupsToken_ProjectBoundaryFiltersProjectGroups`)

**Resource Resolver:** self-principal

**Effects:** `list-scoped`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestMyGroupsToken_ProjectBoundaryFiltersProjectGroups`

### Exemptions

- **authentication_only:** Lists the caller's own group memberships; a project token sees only its boundary project's groups and groups with no project (scope: caller's own groups only) — waives: `base_permission`

---

## user.invite.redeem

**Domain:** user

**Description:** Redeem an invitation code for the caller's identity. Session-only: a token does not bind an invitation to its holder

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/auth/invite/redeem` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `IDENTITY_BINDING`)

**Resource Resolver:** self-principal

**Effects:** `update-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestInviteRedeem_SessionOnly`

### Exemptions

- **authentication_only:** Redeems an invitation for the caller's own identity; the handler requires an interactive session and refuses a federated caller (scope: caller's own identity only) — waives: `base_permission`

---

## user.chatlink.verify

**Domain:** user

**Description:** Link a pending chat account to the caller's identity with a verification code. Session-only: a token does not bind an external account to its holder

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/telegram/link/verify` |
| http_route | POST | `/api/v1/discord/link/verify` |
| http_route | POST | `/api/v1/teams/link/verify` |
| http_route | POST | `/api/v1/slack/link/verify` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `IDENTITY_BINDING`)

**Resource Resolver:** self-principal

**Effects:** `update-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestChatLinkVerify_SessionOnly`

### Exemptions

- **authentication_only:** Links an external chat account to the caller's own identity; the handler requires an interactive session and refuses a federated caller (scope: caller's own identity only) — waives: `base_permission`

---

## hub.authreset

**Domain:** hub

**Description:** Reset all agent authentication credentials (emergency action)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/admin/agents/reset-auth-all` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `SESSION_RECOVERY`)

**Base Permission:** `hub.auth_reset.execute`

**Resource Resolver:** hub-scoped

**Effects:** `revoke-authority`

### Governance

- **Kind:** peer_superior
- Mass auth reset is a drastic authority revocation requiring hub admin governance

### Audit

- **Event Type:** `hub.authreset`
- **Context Fields:** actor_id
- **Before Fields:** agent_count
- **Atomic:** Yes

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestAdminResetAuthAll_TokenRefused`
- `pkg/hub:TestAdminResetAuthAll_SessionPassesGuard`
- `pkg/hub:TestAdminResetAuthAll_DevCredentialPassesGuard`

---

## hub.authreset.reissue

**Domain:** hub

**Description:** Re-issue an agent's role scopes from its delegator's current authority (dispatched from POST .../agents/{id}/reset-auth when reissue_scopes is set; hub super-admin only)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| internal_dispatch | — | `handleAgentResetAuth:reissue-scopes` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `GOV_PENDING`)

**Base Permission:** `hub.auth_reset.execute`

**Resource Resolver:** hub-scoped

**Effects:** `change-authority`, `revoke-authority`, `mint-credential`

### Delegation

- **Kind:** `conditional_on_increase`
- The re-issued role and scopes are checked with CanDelegate against the delegator's live grant (never the operator's), and the role is never raised

**Authority Evaluation:** `before_and_after`

### Governance

- **Kind:** peer_superior
- Re-recording an agent's delegated authority and revoking its credentials is a hub super-admin action

### Audit

- **Event Type:** `agent_scopes_reissued`
- **Context Fields:** actor_id
- **Before Fields:** role_before, edge_replaced
- **After Fields:** role_after, edge_new, scopes_added, scopes_removed, credentials_revoked
- **Atomic:** Yes

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestScopeReissue_OperatorRefusals`
- `pkg/hub:TestScopeReissue_UserDelegatorFailClosed`
- `pkg/hub:TestScopeReissue_UserDelegatorLookupFault`
- `pkg/hub:TestScopeReissue_SessionRootedEqualsCreateToday`
- `pkg/hub:TestScopeReissue_SessionRootedEqualsCreateTodayAfterChange`

---

## hub.authreset.reissueall

**Domain:** hub

**Description:** Re-issue every agent's role scopes from its delegator's current authority (dispatched from POST /api/v1/admin/agents/reset-auth-all when reissue_scopes is set; dry run by default; hub super-admin only)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| internal_dispatch | — | `handleAdminResetAuthAll:reissue-scopes` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `GOV_PENDING`)

**Base Permission:** `hub.auth_reset.execute`

**Resource Resolver:** hub-scoped

**Effects:** `change-authority`, `revoke-authority`, `mint-credential`

### Delegation

- **Kind:** `conditional_on_increase`
- Each agent's re-issued role and scopes are checked with CanDelegate against its own delegator's live grant (never the operator's), and no role is raised

**Authority Evaluation:** `before_and_after`

### Governance

- **Kind:** peer_superior
- A hub-wide re-issue of delegated authority is a hub super-admin action; each agent is re-issued and audited on its own

### Audit

- **Event Type:** `agent_scopes_reissue_batch`
- **Context Fields:** actor_id
- **Before Fields:** total
- **After Fields:** dry_run, succeeded, noop, refused, push_failed
- **Atomic:** No
- **Non-Atomic Justification:** Each agent's re-issue commits with its own agent_scopes_reissued row in one transaction; the batch row is a summary written after the run with a fresh context, and the response reports batch_audit_recorded=false if it could not be written

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestScopeReissueBulk_OperatorRefusals`

---

## hub.config.read

**Domain:** hub

**Description:** Read server configuration, schema, and pricing catalog/overrides/aliases

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/admin/server-config` |
| http_route | GET | `/api/v1/admin/server-config/schema` |
| http_route | GET | `/api/v1/admin/pricing/overrides` |
| http_route | GET | `/api/v1/admin/pricing/overrides/{id}` |
| http_route | GET | `/api/v1/admin/pricing/aliases` |
| http_route | GET | `/api/v1/admin/pricing/aliases/{id}` |
| http_route | GET | `/api/v1/admin/pricing/catalog` |
| http_route | POST | `/api/v1/admin/pricing/quote` |
| http_route | GET | `/api/v1/admin/pricing/export` |
| http_route | GET | `/api/v1/admin/avatar-packs` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `hub_instance`; boundaries `hub`)

**Base Permission:** `hub.config.read`

**Resource Resolver:** hub-scoped

**Effects:** `read-one`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestHubConfigToken_ProjectBoundaryDenied`

---

## hub.config.update

**Domain:** hub

**Description:** Update server configuration sections. The route guard checks hub.config.read, so a token needs hub_config:read and hub_config:update, and writes configuration keys only

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | PUT | `/api/v1/admin/server-config` |
| http_route | PATCH | `/api/v1/admin/server-config` |
| http_route | POST | `/api/v1/admin/server-config` |
| http_route | DELETE | `/api/v1/admin/server-config/sections/{id}` |
| http_route | POST | `/api/v1/admin/pricing/overrides` |
| http_route | PUT | `/api/v1/admin/pricing/overrides/{id}` |
| http_route | DELETE | `/api/v1/admin/pricing/overrides/{id}` |
| http_route | POST | `/api/v1/admin/pricing/aliases` |
| http_route | PUT | `/api/v1/admin/pricing/aliases/{id}` |
| http_route | DELETE | `/api/v1/admin/pricing/aliases/{id}` |
| http_route | POST | `/api/v1/admin/pricing/import` |
| http_route | POST | `/api/v1/admin/avatar-packs/stage` |
| http_route | POST | `/api/v1/admin/avatar-packs/install` |
| http_route | DELETE | `/api/v1/admin/avatar-packs/{id}` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `hub_instance`; boundaries `hub`)

**Base Permission:** `hub.config.update`

**Resource Resolver:** hub-scoped

**Effects:** `update-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestServerConfigUpdate_AuthorityKeysRefuseTokens`

---

## hub.artifactbuildpacks.read

**Domain:** hub

**Description:** List and export Hub-wide HTML artifact build-pack versions (ptone/scion#13231); 404 while hub.artifact_build_packs is off; requires interactive human session with effective Hub admin or super-admin role binding and hub.config.read

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/admin/artifact-build-packs` |
| http_route | GET | `/api/v1/admin/artifact-build-packs/{id}/{version}/export` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `CATALOG_ADMINISTRATION`)

**Base Permission:** `hub.config.read`

**Resource Resolver:** hub-scoped

**Effects:** `read-one`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestArtifactBuildPacks_AuthzAndDualScopeRoundTrip`

---

## hub.artifactbuildpacks.manage

**Domain:** hub

**Description:** Validate, install, and retire Hub-wide HTML artifact build-pack versions (ptone/scion#13231); 404 while hub.artifact_build_packs is off; requires interactive human session with effective Hub admin or super-admin role binding and hub.config.update

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/admin/artifact-build-packs/validate` |
| http_route | POST | `/api/v1/admin/artifact-build-packs/install` |
| http_route | POST | `/api/v1/admin/artifact-build-packs/{id}/{version}/retire` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `CATALOG_ADMINISTRATION`)

**Base Permission:** `hub.config.update`

**Resource Resolver:** hub-scoped

**Effects:** `update-resource`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestArtifactBuildPacks_AuthzAndDualScopeRoundTrip`

---

## hub.avatars.catalog

**Domain:** hub

**Description:** Read installed portable avatar pack catalog metadata and export portable avatar pack manifests for rendering and reuse

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/avatars/catalog` |
| http_route | GET | `/api/v1/avatars/packs/{id}/export` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit_self` (self filter `none`; pinned by `TestAvatarPacks_TwoHubRoundTripAndPermissions`)

**Resource Resolver:** hub-scoped

**Effects:** `read-one`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestAvatarPacks_TwoHubRoundTripAndPermissions`

### Exemptions

- **authentication_only:** Reads Hub-installed non-secret declarative avatar pack catalog and portable exports needed by authenticated UI surfaces (scope: installed declarative avatar pack catalog and exports only) — waives: `base_permission`

---

## hub.federatedworkloads.list

**Domain:** hub

**Description:** List registered federated workloads or read one by ID. Gated by federation.project_visitors. Requires hub.config.read on system scope with an interactive session, dev credential, or hub-bounded UAT carrying hub_config:read

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/admin/federated-workloads` |
| http_route | GET | `/api/v1/admin/federated-workloads/{id}` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `hub_instance`; boundaries `hub`)

**Base Permission:** `hub.config.read`

**Resource Resolver:** hub-scoped

**Effects:** `list-scoped`, `read-one`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestListAndGetFederatedWorkloads_AuthzAndResponses`
- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`

---

## hub.federatedworkloads.register

**Domain:** hub

**Description:** Register a federated workload (trusted issuer, subject) as an active local federated workload account (no grants; project owners grant access separately). Gated by federation.project_visitors. The route guard checks hub.config.read and POST elevates to hub.config.update on system scope, so an interactive session, dev credential, or hub-bounded UAT carrying hub_config:read and hub_config:update is required

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/admin/federated-workloads` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `hub_instance`; boundaries `hub`)

**Base Permission:** `hub.config.update`

**Resource Resolver:** hub-scoped

**Effects:** `create-resource`, `change-principal-status`

### Audit

- **Event Type:** `federated_workload_registered`
- **Context Fields:** actor_id
- **Before Fields:** link_state
- **After Fields:** user_id, issuer, subject, display_name, class
- **Atomic:** Yes

**Denial Codes:** `forbidden`, `not_found`, `conflict`, `validation_error`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestRegisterFederatedWorkload_ValidationAndAuthz`
- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`

---

## hub.messaging.update

**Domain:** hub

**Description:** Read and update messaging configuration switches

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/admin/messaging` |
| http_route | PUT | `/api/v1/admin/messaging` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `hub_instance`; boundaries `hub`)

**Base Permission:** `hub.messaging.update`

**Resource Resolver:** hub-scoped

**Effects:** `update-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`

---

## hub.profiling.update

**Domain:** hub

**Description:** Read and update the profiling switches (session only)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/admin/profiling` |
| http_route | PUT | `/api/v1/admin/profiling` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `HOST_OPERATIONS`)

**Base Permission:** `hub.config.update`

**Resource Resolver:** hub-scoped

**Effects:** `update-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestAdminProfiling_TokenRefused`

---

## hub.branding.normalizeasset

**Domain:** hub

**Description:** Normalise an uploaded branding logo or icon image (session only)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/admin/branding/normalize-asset` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `HOST_OPERATIONS`)

**Base Permission:** `hub.config.update`

**Resource Resolver:** hub-scoped

**Effects:** `update-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestBrandingNormalizeAsset_AuthzAndTokenRefused`

---

## hub.branding.harnessicons.read

**Domain:** hub

**Description:** Read custom harness badge overrides and global package defaults (session only)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/admin/branding/harness-icons` |
| http_route | GET | `/api/v1/admin/branding/harness-icons/{key}` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `HOST_OPERATIONS`)

**Base Permission:** `hub.config.read`

**Resource Resolver:** hub-scoped

**Effects:** `read-one`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestHarnessIconsAdminEndpoints_AuthzAndPrecedence`

---

## hub.branding.harnessicons.update

**Domain:** hub

**Description:** Write or remove an explicit custom harness badge override (session only)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | PUT | `/api/v1/admin/branding/harness-icons/{key}` |
| http_route | DELETE | `/api/v1/admin/branding/harness-icons/{key}` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `HOST_OPERATIONS`)

**Base Permission:** `hub.config.update`

**Resource Resolver:** hub-scoped

**Effects:** `update-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestHarnessIconsAdminEndpoints_AuthzAndPrecedence`

---

## hub.chatretention.update

**Domain:** hub

**Description:** Read and update the chat message retention settings (session only)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/admin/chat-retention` |
| http_route | PUT | `/api/v1/admin/chat-retention` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `IRREVERSIBLE_CASCADE`)

**Base Permission:** `hub.config.update`

**Resource Resolver:** hub-scoped

**Effects:** `update-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestAdminChatRetention_TokenRefused`

---

## hub.voice.config.read

**Domain:** hub

**Description:** Read Hub Voice Mode provider configuration (non-secret metadata and credential reference name only)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/admin/voice` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `hub_instance`; boundaries `hub`)

**Base Permission:** `hub.config.read`

**Resource Resolver:** hub-scoped

**Effects:** `read-one`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestAdminVoiceSettings_AuthorizationAndSecurity`

---

## hub.voice.config.update

**Domain:** hub

**Description:** Update or reset Hub Voice Mode provider configuration (interactive Hub-admin session only)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | PUT | `/api/v1/admin/voice` |
| http_route | DELETE | `/api/v1/admin/voice` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `CREDENTIAL_MANAGEMENT`)

**Base Permission:** `hub.config.update`

**Resource Resolver:** hub-scoped

**Effects:** `update-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestAdminVoiceSettings_AuthorizationAndSecurity`

---

## hub.voice.catalog.read

**Domain:** hub

**Description:** Read Hub Voice Mode preset voice catalog for the configured provider/model (non-secret voice options only)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/admin/voice/voices` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `hub_instance`; boundaries `hub`)

**Base Permission:** `hub.config.read`

**Resource Resolver:** hub-scoped

**Effects:** `read-one`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestAdminVoiceCatalog_AuthorizationAndBehavior`

---

## hub.voice.catalog.refresh

**Domain:** hub

**Description:** Force-refresh Hub Voice Mode preset voice catalog from the configured provider (interactive Hub-admin session only, same-origin, rate-limited, audited)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/admin/voice/voices/refresh` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `CREDENTIAL_MANAGEMENT`)

**Base Permission:** `hub.config.update`

**Resource Resolver:** hub-scoped

**Effects:** `update-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestAdminVoiceCatalog_AuthorizationAndBehavior`

---

## hub.decisionretention.update

**Domain:** hub

**Description:** Read and update the settled-decision retention settings (session only)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/admin/decision-retention` |
| http_route | PUT | `/api/v1/admin/decision-retention` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `IRREVERSIBLE_CASCADE`)

**Base Permission:** `hub.config.update`

**Resource Resolver:** hub-scoped

**Effects:** `update-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestAdminDecisionRetention_TokenRefused`

---

## hub.experiments.update

**Domain:** hub

**Description:** Read and update hub-wide experiment overrides

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/admin/experiments` |
| http_route | PUT | `/api/v1/admin/experiments` |
| http_route | DELETE | `/api/v1/admin/experiments` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `hub_instance`; boundaries `hub`)

**Base Permission:** `hub.experiments.update`

**Resource Resolver:** hub-scoped

**Effects:** `update-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`

---

## hub.conduitgrantkeys.rotate

**Domain:** hub

**Description:** Rotate the conduit grant signing key (kids and timestamps only in the response)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/admin/conduit/grant-keys/rotate` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `CREDENTIAL_MANAGEMENT`)

**Base Permission:** `hub.conduit_grant_keys.execute`

**Resource Resolver:** hub-scoped

**Effects:** `update-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestAdminConduitGrantKeyRotate`

---

## hub.conduitgrantkeys.revoke

**Domain:** hub

**Description:** Revoke a conduit grant key at once (the kid only in the response)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/admin/conduit/grant-keys/revoke` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `CREDENTIAL_MANAGEMENT`)

**Base Permission:** `hub.conduit_grant_keys.execute`

**Resource Resolver:** hub-scoped

**Effects:** `update-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestAdminConduitGrantKeyRevoke`

---

## hub.maintenance.execute

**Domain:** hub

**Description:** Execute maintenance operations including migrations and restarts

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/admin/maintenance/operations` |
| http_route | GET | `/api/v1/admin/maintenance/operations/{id}` |
| http_route | POST | `/api/v1/admin/maintenance/operations/{id}/run` |
| http_route | POST | `/api/v1/admin/maintenance/restart` |
| http_route | POST | `/api/v1/admin/maintenance/check-updates` |
| http_route | POST | `/api/v1/admin/maintenance/migrations/{id}/run` |
| http_route | POST | `/api/v1/admin/attachments/backfill` |
| http_route | GET | `/api/v1/admin/maintenance/update-available` |
| http_route | DELETE | `/api/v1/admin/maintenance/update-available` |
| http_route | GET | `/api/v1/admin/maintenance/update-status` |
| http_route | PUT | `/api/v1/admin/maintenance/auto-update` |
| http_route | GET | `/api/v1/admin/maintenance/releases` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Base Permission:** `hub.maintenance.execute`

**Resource Resolver:** hub-scoped

**Effects:** `update-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`

---

## hub.clireleases.read

**Domain:** hub

**Description:** Read Hub-hosted CLI release manifest, SHA256SUMS, and platform archive downloads (gated by hub.cli_releases; requires authenticated UserIdentity, rejecting agent, broker, delegated-agent, and Broker-OBO credentials)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/cli-releases/manifest` |
| http_route | GET | `/api/v1/cli-releases/{tag}/SHA256SUMS` |
| http_route | GET | `/api/v1/cli-releases/{tag}/assets/{os}/{arch}` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit_self` (self filter `none`; pinned by `TestCLIReleases_AuthzMatrix`)

**Resource Resolver:** hub-scoped

**Effects:** `read-one`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestCLIReleases_AuthzMatrix`

### Exemptions

- **authentication_only:** Serves non-secret Hub-hosted CLI release manifests, checksums, and binary archives to authenticated human/CLI users (scope: Hub-hosted CLI release artifacts only) — waives: `base_permission`

---

## hub.clireleases.manage

**Domain:** hub

**Description:** Inspect, configure, mirror, upload, and delete Hub-hosted CLI releases (gated by hub.cli_releases; session-only hub.maintenance.execute)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/admin/maintenance/cli-releases` |
| http_route | PUT | `/api/v1/admin/maintenance/cli-releases/config` |
| http_route | POST | `/api/v1/admin/maintenance/cli-releases/mirror` |
| http_route | POST | `/api/v1/admin/maintenance/cli-releases/{tag}/assets/{os}/{arch}` |
| http_route | DELETE | `/api/v1/admin/maintenance/cli-releases/{tag}` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `HOST_OPERATIONS`)

**Base Permission:** `hub.maintenance.execute`

**Resource Resolver:** hub-scoped

**Effects:** `update-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestCLIReleases_AuthzMatrix`

---

## hub.adminmode.read

**Domain:** hub

**Description:** Read admin/maintenance mode state

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/admin/maintenance` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Base Permission:** `hub.admin_mode.read`

**Resource Resolver:** hub-scoped

**Effects:** `read-one`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestHubAdminReadUpdateRoutePermissions`

---

## hub.adminmode.update

**Domain:** hub

**Description:** Toggle admin/maintenance mode

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | PUT | `/api/v1/admin/maintenance` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Base Permission:** `hub.admin_mode.update`

**Resource Resolver:** hub-scoped

**Effects:** `update-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`

---

## hub.allowlist.read

**Domain:** hub

**Description:** Read the platform email allow list and its domains. A token needs hub_allow_list:read on the hub boundary; it does not admit the allow-list writes

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/admin/allow-list` |
| http_route | GET | `/api/v1/admin/allow-list/domains` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `hub_instance`; boundaries `hub`)

**Base Permission:** `hub.allow_list.read`

**Resource Resolver:** hub-scoped

**Effects:** `list-scoped`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestHubAdminReadUpdateRoutePermissions`
- `pkg/hub:TestAllowListReadToken_DoesNotAdmitWrites`

---

## hub.allowlist.update

**Domain:** hub

**Description:** Manage the platform email allow list: add and import create invited records (status invited, placeholder role member, no role binding or group membership); delete removes an invited record under the last-project-owner guard and binding cascade of user.admin.delete. The route guard checks hub.allow_list.read, so a token needs hub_allow_list:read and hub_allow_list:update on the hub boundary

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/admin/allow-list` |
| http_route | POST | `/api/v1/admin/allow-list/import` |
| http_route | DELETE | `/api/v1/admin/allow-list/{email}` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `hub_instance`; boundaries `hub`)

**Base Permission:** `hub.allow_list.update`

**Resource Resolver:** hub-scoped

**Effects:** `update-resource`

**Denial Codes:** `forbidden`, `last_owner`, `user_delete_blocked`, `conflict`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestAllowListReadToken_DoesNotAdmitWrites`
- `pkg/hub:TestAllowListDeleteToken_LastProjectOwnerProtected`
- `pkg/hub:TestInvitationToken_CreatesNoRoleBindingOrGroupMembership`

---

## hub.health.read

**Domain:** hub

**Description:** Read platform health summary and GCP quota status

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/admin/health/summary` |
| http_route | GET | `/api/v1/admin/gcp-quota` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `hub_instance`; boundaries `hub`)

**Base Permission:** `hub.health.read`

**Resource Resolver:** hub-scoped

**Effects:** `read-one`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`

---

## hub.orphanedagents.read

**Domain:** hub

**Description:** List the hub's agents whose authority state is orphaned or revoked: the non-deleted agents, paged, filtered by computed state (an operator diagnostic under the permission of the health summary; session only until its token admission is governed)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/admin/orphaned-agents` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `GOV_PENDING`)

**Base Permission:** `hub.health.read`

**Resource Resolver:** hub-scoped

**Effects:** `list-scoped`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestAdminOrphanedAgents_Access`

---

## hub.runtimeorphans.read

**Domain:** hub

**Description:** List the runtime objects no hub agent owns, as recorded from broker heartbeat inventories, filtered by broker, project and kind (an operator diagnostic under the permission of the health summary; session only until its token admission is governed)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/admin/runtime-orphans` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `GOV_PENDING`)

**Base Permission:** `hub.health.read`

**Resource Resolver:** hub-scoped

**Effects:** `list-scoped`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestAdminRuntimeOrphans`

---

## hub.diagnostics.read

**Domain:** hub

**Description:** Read diagnostic logs, the diagnostic log stream and messaging divergence data. The log stream re-checks a token credential on every heartbeat and ends once the token stops validating or loses hub.diagnostics.read

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/admin/diagnostics/logs` |
| sse | GET | `/api/v1/admin/diagnostics/logs/stream` |
| http_route | GET | `/api/v1/admin/messaging/divergence` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `hub_instance`; boundaries `hub`)

**Base Permission:** `hub.diagnostics.read`

**Resource Resolver:** hub-scoped

**Effects:** `read-one`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestDiagnosticsLogStream_EndsWhenTokenStopsValidating`

---

## hub.scheduler.read

**Domain:** hub

**Description:** Read scheduler status and configuration

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/admin/scheduler` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `hub_instance`; boundaries `hub`)

**Base Permission:** `hub.scheduler.read`

**Resource Resolver:** hub-scoped

**Effects:** `read-one`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`

---

## hub.projectdefaults.read

**Domain:** hub

**Description:** Read project default settings

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/admin/project-defaults` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `hub_instance`; boundaries `hub`)

**Base Permission:** `hub.project_defaults.read`

**Resource Resolver:** hub-scoped

**Effects:** `read-one`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`

---

## hub.lifecyclehooks.read

**Domain:** hub

**Description:** Read lifecycle hook definitions

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/admin/lifecycle-hooks` |
| http_route | GET | `/api/v1/admin/lifecycle-hooks/{id}` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `hub_instance`; boundaries `hub`)

**Base Permission:** `hub.lifecycle_hooks.read`

**Resource Resolver:** hub-scoped

**Effects:** `read-one`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`

---

## hub.projectdefaults.update

**Domain:** hub

**Description:** Update project default settings. The route guard checks hub.project_defaults.read, so a token needs hub_project_defaults:read and hub_project_defaults:update, and writes configuration keys only

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | PUT | `/api/v1/admin/project-defaults` |
| http_route | PATCH | `/api/v1/admin/project-defaults` |
| http_route | POST | `/api/v1/admin/project-defaults` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `hub_instance`; boundaries `hub`)

**Base Permission:** `hub.project_defaults.update`

**Resource Resolver:** hub-scoped

**Effects:** `update-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestProjectDefaultsUpdate_EveryKeyClassifiedForTokens`

---

## hub.lifecyclehooks.update

**Domain:** hub

**Description:** Create, update, delete and activate hub lifecycle hooks and hub pre-start hooks. The admin lifecycle-hook route guard checks hub.lifecycle_hooks.read, so a token writing there needs hub_lifecycle_hooks:read and hub_lifecycle_hooks:update

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/admin/lifecycle-hooks` |
| http_route | PUT | `/api/v1/admin/lifecycle-hooks/{id}` |
| http_route | DELETE | `/api/v1/admin/lifecycle-hooks/{id}` |
| http_route | POST | `/api/v1/pre-start-hooks` |
| http_route | PUT | `/api/v1/pre-start-hooks/{id}` |
| http_route | POST | `/api/v1/pre-start-hooks/{id}/activate` |
| http_route | DELETE | `/api/v1/pre-start-hooks/{id}` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `hub_instance`; boundaries `hub`)

**Base Permission:** `hub.lifecycle_hooks.update`

**Resource Resolver:** hub-scoped

**Effects:** `update-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`

---

## hub.settings.update

**Domain:** hub

**Description:** Set the user-defined hub injected skills; system entries are preserved

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | PUT | `/api/v1/hub/settings/injected-skills` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `hub_instance`; boundaries `hub`)

**Base Permission:** `hub.settings.update`

**Resource Resolver:** hub-scoped

**Effects:** `update-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`

---

## hub.validate.execute

**Domain:** hub

**Description:** Validate resource definitions against schema

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/admin/validate-resources` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `hub_instance`; boundaries `hub`)

**Base Permission:** `hub.validate.execute`

**Resource Resolver:** hub-scoped

**Effects:** `read-one`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`

---

## hub.integrations.read

**Domain:** hub

**Description:** Read integration configurations, the available-integrations list, integration health and integration update status

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/admin/integrations` |
| http_route | GET | `/api/v1/admin/integrations/{name}` |
| http_route | GET | `/api/v1/admin/integrations/available` |
| http_route | GET | `/api/v1/admin/integrations/{name}/health` |
| http_route | GET | `/api/v1/admin/integrations/{name}/update/{id}` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `hub_instance`; boundaries `hub`)

**Base Permission:** `hub.integrations.read`

**Resource Resolver:** hub-scoped

**Effects:** `read-one`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`

---

## hub.integrations.update

**Domain:** hub

**Description:** Update an integration's settings, restart, disable, or enable an integration. The route guard checks hub.integrations.read, so a token needs hub_integrations:read and hub_integrations:update. A config update that sets secrets or any settings key outside the configuration set requires an interactive session

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | PUT | `/api/v1/admin/integrations/{name}/config` |
| http_route | POST | `/api/v1/admin/integrations/{name}/restart` |
| http_route | POST | `/api/v1/admin/integrations/{name}/disable` |
| http_route | POST | `/api/v1/admin/integrations/{name}/enable` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `hub_instance`; boundaries `hub`)

**Base Permission:** `hub.integrations.update`

**Resource Resolver:** hub-scoped

**Effects:** `update-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestIntegrationConfigUpdate_SecretsSessionOnlyForTokens`

---

## hub.integrations.install

**Domain:** hub

**Description:** Install an integration and start an integration update; both build and install code on the hub host, so an interactive session only

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/admin/integrations/{name}/install` |
| http_route | POST | `/api/v1/admin/integrations/{name}/update` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `HOST_OPERATIONS`)

**Base Permission:** `hub.integrations.update`

**Resource Resolver:** hub-scoped

**Effects:** `update-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestIntegrationInstall_SessionOnlyForTokens`

---

## hub.integrations.delete

**Domain:** hub

**Description:** Remove or unregister an installed chat integration; deletes Hub-managed host files, Hub-scoped secrets, and broker HMAC credentials, so an interactive session only

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | DELETE | `/api/v1/admin/integrations/{name}` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `HOST_OPERATIONS`)

**Base Permission:** `hub.integrations.update`

**Resource Resolver:** hub-scoped

**Effects:** `delete-resource`

### Audit

- **Event Type:** `integration.delete`
- **Context Fields:** actor_id
- **Before Fields:** name, self_managed, force, active_conversations, trigger_sources, secrets_deleted, broker_revoked, config_removed, binary_removed
- **Atomic:** No
- **Non-Atomic Justification:** Removal spans host filesystem files, secrets backend, runtime broker identity, and settings.yaml; the audit record is written synchronously via emitMutationAuditSync after cleanup completes

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestIntegrationDelete_SessionOnlyForTokens`

---

## hub.teamsmanifest.read

**Domain:** hub

**Description:** Read Teams integration manifest

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/admin/integrations/teams/manifest` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `hub_instance`; boundaries `hub`)

**Base Permission:** `hub.teams_manifest.read`

**Resource Resolver:** hub-scoped

**Effects:** `read-one`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`

---

## hub.metrics.read

**Domain:** hub

**Description:** Read metrics dashboard data

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/metrics/{name}` |
| http_route | GET | `/api/v1/admin/metrics-dashboard` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `hub_instance`; boundaries `hub`)

**Base Permission:** `hub.metrics.read`

**Resource Resolver:** hub-scoped

**Effects:** `read-one`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestMetricsDashboard_RequiresMetricsSelector`

---

## hub.usage.read

**Domain:** hub

**Description:** Read hub-wide Track 1 token usage summary and aggregate meter health across all projects (behind tokenomics.usage_ledger). Distinct from /api/v1/usage/me (quota usage)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/usage` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `hub_instance`; boundaries `hub`)

**Base Permission:** `hub.metrics.read`

**Resource Resolver:** hub-scoped

**Effects:** `read-one`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`

---

## hub.githubapp.read

**Domain:** hub

**Description:** Read GitHub App configuration and installations

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/github-app` |
| http_route | GET | `/api/v1/github-app/installations` |
| http_route | GET | `/api/v1/github-app/installations/{id}` |
| http_route | GET | `/api/v1/github-app/repo-routing` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `hub_instance`; boundaries `hub`)

**Base Permission:** `hub.github_app.read`

**Resource Resolver:** hub-scoped

**Effects:** `read-one`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`

---

## hub.githubapp.update

**Domain:** hub

**Description:** Create, update and delete GitHub App installations, discover installations and sync permissions

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/github-app/installations` |
| http_route | PUT | `/api/v1/github-app/installations/{id}` |
| http_route | DELETE | `/api/v1/github-app/installations/{id}` |
| http_route | POST | `/api/v1/github-app/installations/discover` |
| http_route | POST | `/api/v1/github-app/sync-permissions` |
| http_route | PUT | `/api/v1/github-app/repo-routing/{owner}/{repo}` |
| http_route | DELETE | `/api/v1/github-app/repo-routing/{owner}/{repo}` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `hub_instance`; boundaries `hub`)

**Base Permission:** `hub.github_app.update`

**Resource Resolver:** hub-scoped

**Effects:** `update-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`

---

## hub.githubapp.config.update

**Domain:** hub

**Description:** Update the GitHub App configuration, which sets the hub's app credentials; an interactive session only

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | PUT | `/api/v1/github-app` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `CREDENTIAL_MANAGEMENT`)

**Base Permission:** `hub.github_app.update`

**Resource Resolver:** hub-scoped

**Effects:** `update-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestGitHubAppConfigUpdate_SessionOnlyForTokens`

---

## hub.jira.read

**Domain:** hub

**Description:** Read Jira Cloud site configuration and readiness (404 when hub.jira_integration is off)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/jira` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `hub_instance`; boundaries `hub`)

**Base Permission:** `hub.jira.read`

**Resource Resolver:** hub-scoped

**Effects:** `read-one`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`

---

## hub.jira.update

**Domain:** hub

**Description:** Update Jira Cloud site configuration (interactive session only; 404 when hub.jira_integration is off)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | PUT | `/api/v1/jira` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `CREDENTIAL_MANAGEMENT`)

**Base Permission:** `hub.jira.update`

**Resource Resolver:** hub-scoped

**Effects:** `update-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestJiraAPI_MutatingRoutesSessionOnly`

---

## hub.jira.delete

**Domain:** hub

**Description:** Disconnect the Jira Cloud site configuration (409 while links exist unless ?force=true; interactive session only; 404 when hub.jira_integration is off)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | DELETE | `/api/v1/jira` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `CREDENTIAL_MANAGEMENT`)

**Base Permission:** `hub.jira.update`

**Resource Resolver:** hub-scoped

**Effects:** `delete-resource`

### Audit

- **Event Type:** `jira.site.disconnect`
- **Context Fields:** actor_id
- **Before Fields:** site_url, cloud_id
- **Atomic:** No
- **Non-Atomic Justification:** Site config persistence (opsettings DB or settings.yaml) writes no link or binding state (site_mismatch is derived at read time); structured audit record is emitted on completion

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestJiraLinksAPI_MutatingRoutesSessionOnly`
- `pkg/hub:TestJiraSiteAPI_DeleteSite409Force`

---

## hub.jira.project.assign

**Domain:** hub

**Description:** Assign, reassign, or unassign a Hub-pool Atlassian service account on a Scion project (hub.jira.update, interactive session only; 404 when hub.jira_integration is off)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | PUT | `/api/v1/projects/{id}/jira` |
| http_route | DELETE | `/api/v1/projects/{id}/jira` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `CREDENTIAL_MANAGEMENT`)

**Base Permission:** `hub.jira.update`

**Resource Resolver:** project-from-url

**Effects:** `create-resource`, `update-resource`, `delete-resource`

### Audit

- **Event Type:** `jira.project_link.assign`
- **Context Fields:** actor_id, project_id
- **Before Fields:** service_account_id, access_level
- **Atomic:** No
- **Non-Atomic Justification:** Assignment may re-prove existing Jira project bindings against Atlassian before persisting status; structured log is emitted on completion

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`
- `pkg/hub:TestJiraLinksAPI_MutatingRoutesSessionOnly`

---

## hub.jira.links.list

**Domain:** hub

**Description:** List all Jira-linked Scion projects with their assigned Atlassian service account, access level, bindings, and status (404 when hub.jira_integration is off)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/jira/links` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `hub_instance`; boundaries `hub`)

**Base Permission:** `hub.jira.read`

**Resource Resolver:** hub-scoped

**Effects:** `list-scoped`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`
- `pkg/hub:TestJiraLinksAPI_AdminOverview`

---

## hub.jira.webhook.rotate

**Domain:** hub

**Description:** Rotate the Jira Cloud webhook signing secret (returns the new secret once; interactive session only; 404 when hub.jira_integration is off)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/jira/webhook-secret/rotate` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `CREDENTIAL_MANAGEMENT`)

**Base Permission:** `hub.jira.update`

**Resource Resolver:** hub-scoped

**Effects:** `update-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestJiraAPI_MutatingRoutesSessionOnly`
- `pkg/hub:TestJiraAPI_RotateWebhookSecret`

---

## hub.jira.asa.list

**Domain:** hub

**Description:** List Hub-pool Jira Atlassian service accounts without returning secrets (404 when hub.jira_integration is off)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/jira/service-accounts` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `hub_instance`; boundaries `hub`)

**Base Permission:** `hub.jira.read`

**Resource Resolver:** hub-scoped

**Effects:** `list-scoped`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`
- `pkg/hub:TestJiraASAAPI_CRUDAndVerify`

---

## hub.jira.asa.create

**Domain:** hub

**Description:** Register a Hub-pool Jira Atlassian service account after verifying OAuth credentials (interactive session only; 404 when hub.jira_integration is off)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/jira/service-accounts` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `CREDENTIAL_MANAGEMENT`)

**Base Permission:** `hub.jira.update`

**Resource Resolver:** hub-scoped

**Effects:** `create-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestJiraASAAPI_MutatingRoutesSessionOnly`
- `pkg/hub:TestJiraASAAPI_CRUDAndVerify`

---

## hub.jira.asa.update

**Domain:** hub

**Description:** Update a Hub-pool Jira Atlassian service account name or rotate credentials (interactive session only; 404 when hub.jira_integration is off)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | PUT | `/api/v1/jira/service-accounts/{id}` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `CREDENTIAL_MANAGEMENT`)

**Base Permission:** `hub.jira.update`

**Resource Resolver:** hub-scoped

**Effects:** `update-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestJiraASAAPI_MutatingRoutesSessionOnly`
- `pkg/hub:TestJiraASAAPI_CRUDAndVerify`

---

## hub.jira.asa.delete

**Domain:** hub

**Description:** Delete a Hub-pool Jira Atlassian service account and its hub-scoped secrets (interactive session only; 404 when hub.jira_integration is off)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | DELETE | `/api/v1/jira/service-accounts/{id}` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `CREDENTIAL_MANAGEMENT`)

**Base Permission:** `hub.jira.update`

**Resource Resolver:** hub-scoped

**Effects:** `delete-resource`

### Audit

- **Event Type:** `jira.service_account.delete`
- **Context Fields:** actor_id
- **Before Fields:** asa_id, asa_name
- **Atomic:** No
- **Non-Atomic Justification:** ASA row deletion in the store and hub-scoped internal secret removal in the secret backend span two stores; structured audit log is emitted on completion

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestJiraASAAPI_MutatingRoutesSessionOnly`
- `pkg/hub:TestJiraASAAPI_CRUDAndVerify`

---

## hub.jira.asa.verify

**Domain:** hub

**Description:** Re-verify a Hub-pool Jira Atlassian service account against Atlassian OAuth, Jira myself, and Rovo MCP (interactive session only; 404 when hub.jira_integration is off)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/jira/service-accounts/{id}/verify` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `CREDENTIAL_MANAGEMENT`)

**Base Permission:** `hub.jira.update`

**Resource Resolver:** hub-scoped

**Effects:** `update-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestJiraASAAPI_MutatingRoutesSessionOnly`
- `pkg/hub:TestJiraASAAPI_CRUDAndVerify`

---

## hub.scim.config.read

**Domain:** hub

**Description:** Read effective SCIM 2.0 provisioning configuration (super-admin only; 404 when hub.scim_provisioning is off)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/admin/scim/config` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `hub_instance`; boundaries `hub`)

**Base Permission:** `hub.scim.read`

**Resource Resolver:** hub-scoped

**Effects:** `read-one`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestSCIMAdminAPI_ConfigAndRBAC`

---

## hub.scim.config.update

**Domain:** hub

**Description:** Update SCIM 2.0 provisioning configuration (super-admin, interactive session only; 404 when hub.scim_provisioning is off)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | PUT | `/api/v1/admin/scim/config` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `CREDENTIAL_MANAGEMENT`)

**Base Permission:** `hub.scim.update`

**Resource Resolver:** hub-scoped

**Effects:** `update-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestSCIMAdminAPI_ConfigAndRBAC`

---

## hub.scim.tokens.list

**Domain:** hub

**Description:** List SCIM 2.0 bearer token metadata without secrets (super-admin only; 404 when hub.scim_provisioning is off)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/admin/scim/tokens` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `hub_instance`; boundaries `hub`)

**Base Permission:** `hub.scim.read`

**Resource Resolver:** hub-scoped

**Effects:** `list-scoped`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestSCIMAdminAPI_TokenLifecycleAndIsolation`

---

## hub.scim.tokens.create

**Domain:** hub

**Description:** Mint a new SCIM 2.0 bearer token returning the plaintext token once (super-admin, interactive session only; 404 when hub.scim_provisioning is off)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/admin/scim/tokens` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `CREDENTIAL_MANAGEMENT`)

**Base Permission:** `hub.scim.update`

**Resource Resolver:** hub-scoped

**Effects:** `mint-credential`

### Governance

- **Kind:** peer_superior
- Only a hub super-admin with an interactive session may mint SCIM 2.0 bearer tokens; active cap and maximum expiry are enforced atomically in WithTx

### Audit

- **Event Type:** `scim_token_create`
- **Context Fields:** actor_id
- **After Fields:** id, prefix, expires_at
- **Atomic:** Yes

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestSCIMAdminAPI_TokenLifecycleAndIsolation`

---

## hub.scim.tokens.revoke

**Domain:** hub

**Description:** Revoke a SCIM 2.0 bearer token (super-admin, interactive session only; 404 when hub.scim_provisioning is off)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/admin/scim/tokens/{id}/revoke` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `CREDENTIAL_MANAGEMENT`)

**Base Permission:** `hub.scim.update`

**Resource Resolver:** hub-scoped

**Effects:** `revoke-authority`

### Governance

- **Kind:** peer_superior
- Only a hub super-admin with an interactive session may revoke SCIM 2.0 bearer tokens

### Audit

- **Event Type:** `scim_token_revoke`
- **Context Fields:** actor_id
- **Before Fields:** id, prefix, revoked
- **After Fields:** id, prefix, revoked
- **Atomic:** Yes

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestSCIMAdminAPI_TokenLifecycleAndIsolation`

---

## hub.scim.tokens.delete

**Domain:** hub

**Description:** Permanently delete a SCIM 2.0 bearer token (super-admin, interactive session only; 404 when hub.scim_provisioning is off)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | DELETE | `/api/v1/admin/scim/tokens/{id}` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `CREDENTIAL_MANAGEMENT`)

**Base Permission:** `hub.scim.update`

**Resource Resolver:** hub-scoped

**Effects:** `revoke-authority`

### Governance

- **Kind:** peer_superior
- Only a hub super-admin with an interactive session may permanently delete SCIM 2.0 bearer tokens

### Audit

- **Event Type:** `scim_token_delete`
- **Context Fields:** actor_id
- **Before Fields:** id, prefix, revoked
- **Atomic:** Yes

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestSCIMAdminAPI_TokenLifecycleAndIsolation`

---

## hub.scim.discovery.read

**Domain:** hub

**Description:** Read SCIM 2.0 ServiceProviderConfig, ResourceTypes, and Schemas discovery metadata (SCIM bearer token only; 404 when disabled)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/scim/v2/ServiceProviderConfig` |
| http_route | GET | `/scim/v2/ResourceTypes` |
| http_route | GET | `/scim/v2/ResourceTypes/{id}` |
| http_route | GET | `/scim/v2/Schemas` |
| http_route | GET | `/scim/v2/Schemas/{id}` |

**Principals:** `system`

**Credentials:** `scim_token`

**Bearer:** `non_user`

**Resource Resolver:** scim-discovery

**Effects:** `read-one`

**Denial Codes:** `credential_insufficient`, `not_found`, `rate_limited`

### Tests

- `pkg/hub:TestSCIMEndpoints_DiscoveryAndAuth`

### Exemptions

- **route_guarded:** SCIM 2.0 endpoints are authenticated exclusively by UnifiedAuthMiddleware Step 0 scion_scim_* bearer tokens and RouteSCIM; no user RBAC permission applies (scope: /scim/v2/* discovery) — waives: `base_permission`

---

## hub.scim.users.read

**Domain:** hub

**Description:** List, filter, or read human users via SCIM 2.0 (excludes test identities, federated accounts, and DevUserID; SCIM bearer token only)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/scim/v2/Users` |
| http_route | GET | `/scim/v2/Users/{id}` |

**Principals:** `system`

**Credentials:** `scim_token`

**Bearer:** `non_user`

**Resource Resolver:** scim-human-user

**Effects:** `list-scoped`, `read-one`

**Denial Codes:** `credential_insufficient`, `not_found`, `rate_limited`

### Tests

- `pkg/hub:TestSCIMEndpoints_UsersLifecycleAndOffboarding`

### Exemptions

- **route_guarded:** SCIM 2.0 endpoints are authenticated exclusively by UnifiedAuthMiddleware Step 0 scion_scim_* bearer tokens and RouteSCIM; human-only visibility is enforced in scimserver (scope: /scim/v2/Users read) — waives: `base_permission`

---

## hub.scim.users.create

**Domain:** hub

**Description:** Provision a new non-privileged human user via SCIM 2.0 (refuses admin_emails, PlatformAuthSA, ProxyDriverPrincipals, and reserved test/federated emails)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/scim/v2/Users` |

**Principals:** `system`

**Credentials:** `scim_token`

**Bearer:** `non_user`

**Resource Resolver:** scim-human-user

**Effects:** `create-resource`

### Audit

- **Event Type:** `scim_user_provision`
- **Context Fields:** actor_id
- **After Fields:** role, status, scim_managed
- **Atomic:** Yes

**Denial Codes:** `credential_insufficient`, `forbidden`, `conflict`, `rate_limited`

### Tests

- `pkg/hub:TestSCIMEndpoints_UsersLifecycleAndOffboarding`

### Exemptions

- **route_guarded:** SCIM 2.0 provisioning uses scion_scim_* bearer auth and enforces non-amplification (member/viewer only, reserved email blocks) in scimserver (scope: /scim/v2/Users create) — waives: `base_permission`

---

## hub.scim.users.update

**Domain:** hub

**Description:** Update, rename, reactivate (non-privileged only), or harden-deactivate a human user via SCIM 2.0 PUT/PATCH (enforces last-super-admin and constraint-admin lockout guards, increments session generation, revokes PATs, and invalidates ProxyUserCache across replicas)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | PUT | `/scim/v2/Users/{id}` |
| http_route | PATCH | `/scim/v2/Users/{id}` |

**Principals:** `system`

**Credentials:** `scim_token`

**Bearer:** `non_user`

**Resource Resolver:** scim-human-user

**Effects:** `update-resource`, `change-principal-status`

**Authority Evaluation:** `proposed_post_state`

### Audit

- **Event Type:** `scim_user_update`
- **Context Fields:** actor_id
- **Before Fields:** status
- **After Fields:** status
- **Atomic:** Yes

**Denial Codes:** `credential_insufficient`, `forbidden`, `not_found`, `conflict`, `rate_limited`

### Tests

- `pkg/hub:TestSCIMEndpoints_UsersLifecycleAndOffboarding`

### Exemptions

- **route_guarded:** SCIM 2.0 updates use scion_scim_* bearer auth and enforce break-glass deactivation, no admin email/reactivation mutation, and last-admin lockout guards in scimserver (scope: /scim/v2/Users update/deactivate) — waives: `base_permission`

---

## hub.scim.users.delete

**Domain:** hub

**Description:** Deactivate or safe-delete a human user via SCIM 2.0 DELETE (refuses privileged/system-binding users in safe_delete mode; fail-safe suspends and revokes sessions/PATs when blocked by active agents or sole project ownership)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | DELETE | `/scim/v2/Users/{id}` |

**Principals:** `system`

**Credentials:** `scim_token`

**Bearer:** `non_user`

**Resource Resolver:** scim-human-user

**Effects:** `delete-resource`, `change-principal-status`

**Authority Evaluation:** `proposed_post_state`

### Audit

- **Event Type:** `scim_user_delete`
- **Context Fields:** actor_id
- **Before Fields:** role, status
- **After Fields:** status, deleted
- **Atomic:** Yes

**Denial Codes:** `credential_insufficient`, `forbidden`, `not_found`, `conflict`, `rate_limited`

### Tests

- `pkg/hub:TestSCIMEndpoints_UsersLifecycleAndOffboarding`

### Exemptions

- **route_guarded:** SCIM 2.0 delete uses scion_scim_* bearer auth and reuses deleteUserRowCascadeModeTx with tokenDeleteBindingsCheck plus fail-safe offboarding (scope: /scim/v2/Users delete) — waives: `base_permission`

---

## hub.scim.groups.read

**Domain:** hub

**Description:** List, filter, or read SCIM-eligible explicit groups (excludes project_agents, project:*:members, and hub-members; honors excludedAttributes=members)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/scim/v2/Groups` |
| http_route | GET | `/scim/v2/Groups/{id}` |

**Principals:** `system`

**Credentials:** `scim_token`

**Bearer:** `non_user`

**Resource Resolver:** scim-explicit-group

**Effects:** `list-scoped`, `read-one`

**Denial Codes:** `credential_insufficient`, `not_found`, `rate_limited`

### Tests

- `pkg/hub:TestSCIMEndpoints_GroupsGovernanceAndSync`

### Exemptions

- **route_guarded:** SCIM 2.0 group reads use scion_scim_* bearer auth and expose only SCIM-eligible explicit groups (scope: /scim/v2/Groups read) — waives: `base_permission`

---

## hub.scim.groups.create

**Domain:** hub

**Description:** Create a SCIM-managed explicit group with optional validated human members (owner_id NULL, quota-checked)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/scim/v2/Groups` |

**Principals:** `system`

**Credentials:** `scim_token`

**Bearer:** `non_user`

**Resource Resolver:** scim-explicit-group

**Effects:** `create-resource`

### Audit

- **Event Type:** `scim_group_create`
- **Context Fields:** actor_id
- **After Fields:** slug, member_count, scim_managed
- **Atomic:** Yes

**Denial Codes:** `credential_insufficient`, `conflict`, `rate_limited`

### Tests

- `pkg/hub:TestSCIMEndpoints_GroupsGovernanceAndSync`

### Exemptions

- **route_guarded:** SCIM 2.0 group creation uses scion_scim_* bearer auth and enforces flat human members and group member quotas (scope: /scim/v2/Groups create) — waives: `base_permission`

---

## hub.scim.groups.update

**Domain:** hub

**Description:** Replace or patch an eligible group and its human user memberships via SCIM 2.0 (enforces ancestor-aware non-amplification closure and access-constraint TOCTOU guard, preserves agent/child-group rows and retained member roles, protects last owner)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | PUT | `/scim/v2/Groups/{id}` |
| http_route | PATCH | `/scim/v2/Groups/{id}` |

**Principals:** `system`

**Credentials:** `scim_token`

**Bearer:** `non_user`

**Resource Resolver:** scim-explicit-group

**Effects:** `update-resource`

**Authority Evaluation:** `proposed_post_state`

### Audit

- **Event Type:** `scim_group_update`
- **Context Fields:** actor_id
- **After Fields:** added_count, removed_count
- **Atomic:** Yes

**Denial Codes:** `credential_insufficient`, `forbidden`, `not_found`, `conflict`, `rate_limited`

### Tests

- `pkg/hub:TestSCIMEndpoints_GroupsGovernanceAndSync`

### Exemptions

- **route_guarded:** SCIM 2.0 group sync uses scion_scim_* bearer auth and enforces ancestor-aware system-binding/access-constraint refusal and TOCTOU recheckGroupClosureTx (scope: /scim/v2/Groups update/patch) — waives: `base_permission`

---

## hub.scim.groups.delete

**Domain:** hub

**Description:** Delete a SCIM-eligible explicit group (enforces ancestor-aware non-amplification closure and access-constraint TOCTOU guard, fires group-change loss and cache invalidations)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | DELETE | `/scim/v2/Groups/{id}` |

**Principals:** `system`

**Credentials:** `scim_token`

**Bearer:** `non_user`

**Resource Resolver:** scim-explicit-group

**Effects:** `delete-resource`

**Authority Evaluation:** `proposed_post_state`

### Audit

- **Event Type:** `scim_group_delete`
- **Context Fields:** actor_id
- **Before Fields:** slug, member_count
- **Atomic:** Yes

**Denial Codes:** `credential_insufficient`, `forbidden`, `not_found`, `conflict`, `rate_limited`

### Tests

- `pkg/hub:TestSCIMEndpoints_GroupsGovernanceAndSync`

### Exemptions

- **route_guarded:** SCIM 2.0 group delete uses scion_scim_* bearer auth and enforces ancestor-aware system-binding/access-constraint refusal and TOCTOU recheckGroupClosureTx (scope: /scim/v2/Groups delete) — waives: `base_permission`

---

## quota.read

**Domain:** quota

**Description:** Read limit definitions, entitlements, and usage. The route guard checks quota.read on the hub-scoped quota target

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/admin/limits` |
| http_route | GET | `/api/v1/admin/limits/{id}` |
| http_route | GET | `/api/v1/admin/limits/{id}/entitlements` |
| http_route | GET | `/api/v1/admin/entitlements/{id}` |
| http_route | GET | `/api/v1/admin/quota-weights` |
| http_route | GET | `/api/v1/admin/usage` |
| http_route | GET | `/api/v1/admin/usage/{limit}` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `hub_instance`; boundaries `hub`)

**Base Permission:** `quota.read`

**Resource Resolver:** hub-scoped

**Effects:** `read-one`, `list-scoped`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestQuotaAdminToken_ResolvesHubTarget`

---

## quota.create

**Domain:** quota

**Description:** Create limit definitions and entitlement bindings. The route guard checks quota.read, so a token needs quota:read and quota:create

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/admin/limits` |
| http_route | POST | `/api/v1/admin/limits/{id}/entitlements` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `hub_instance`; boundaries `hub`)

**Base Permission:** `quota.create`

**Resource Resolver:** hub-scoped

**Effects:** `create-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestQuotaAdminToken_ResolvesHubTarget`

---

## quota.update

**Domain:** quota

**Description:** Update limit definitions and entitlement bindings. The route guard checks quota.read, so a token needs quota:read and quota:update

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | PUT | `/api/v1/admin/limits/{id}` |
| http_route | PUT | `/api/v1/admin/entitlements/{id}` |
| http_route | PUT | `/api/v1/admin/quota-weights` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `hub_instance`; boundaries `hub`)

**Base Permission:** `quota.update`

**Resource Resolver:** hub-scoped

**Effects:** `update-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestQuotaAdminToken_ResolvesHubTarget`

---

## quota.brokersettings.update

**Domain:** quota

**Description:** Replace (PUT) or merge-patch (PATCH) a runtime broker's settings document. Requires broker.read on the broker and each changed key's declared permission and credential policy (maxAgents: quota.update on the hub-scoped quota target, session JWT or scoped UAT; kubernetesServiceAccountMappings: broker.update on the broker, interactive session or dev credential only); a no-op write requires write permission on at least one registered key

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | PUT | `/api/v1/runtime-brokers/{id}/settings` |
| http_route | PATCH | `/api/v1/runtime-brokers/{id}/settings` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `hub_instance`; boundaries `hub`)

**Base Permission:** `quota.update`

**Resource Resolver:** hub-scoped

**Effects:** `update-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestBrokerSettingsPut_RequiresQuotaUpdateEvenWithoutChanges`
- `pkg/hub:TestBrokerSettingsPut_EachChangedKeyIsAuthorized`

---

## quota.delete

**Domain:** quota

**Description:** Delete limit definitions and entitlement bindings. The route guard checks quota.read, so a token needs quota:read and quota:delete

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | DELETE | `/api/v1/admin/limits/{id}` |
| http_route | DELETE | `/api/v1/admin/entitlements/{id}` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `hub_instance`; boundaries `hub`)

**Base Permission:** `quota.delete`

**Resource Resolver:** hub-scoped

**Effects:** `delete-resource`

### Audit

- **Event Type:** `quota.delete`
- **Context Fields:** actor_id
- **Before Fields:** limit_id, limit_name
- **Atomic:** Yes

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestQuotaAdminToken_ResolvesHubTarget`

---

## quota.usage.self.read

**Domain:** quota

**Description:** Read the caller's own quota usage: each limit's effective value and active count for the caller only (distinct from GET /api/v1/me/usage, which returns Track 1 token usage)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/usage/me` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit_self` (self filter `none`; pinned by `TestUsageMe_ReturnsOnlyTheHolder`)

**Resource Resolver:** none

**Effects:** `read-one`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestUsageMe_ReturnsOnlyTheHolder`

### Exemptions

- **authentication_only:** Returns only the caller's own usage; carries no other user's records (scope: caller's own quota usage only) — waives: `base_permission`

---

## hub.usage.self.read

**Domain:** hub

**Description:** Read the caller's own Track 1 token usage summary by billing_user_id (behind tokenomics.usage_ledger; distinct from GET /api/v1/usage/me, which returns quota usage). A project-boundary user access token is restricted to its boundary project

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/me/usage` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit_self` (self filter `boundary_project`; pinned by `TestMeUsageRead_SelfTokenReadsOwn`)

**Resource Resolver:** self-principal

**Effects:** `read-one`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestMeUsageRead_SelfTokenReadsOwn`

### Exemptions

- **authentication_only:** Returns only the caller's own Track 1 token usage; carries no other user's records (scope: caller's own Track 1 token usage only) — waives: `base_permission`

---

## hub.usage.budgets.self.read

**Domain:** hub

**Description:** Read the caller's own raw-token budgets and current window state (behind tokenomics.usage_ledger and tokenomics.token_budgets). A project-boundary user access token restricts user_project rows to its boundary project

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/me/usage/budgets` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit_self` (self filter `boundary_project`; pinned by `TestMeUsageBudgetsRead_SelfTokenReadsOwn`)

**Resource Resolver:** self-principal

**Effects:** `read-one`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestMeUsageBudgetsRead_SelfTokenReadsOwn`

### Exemptions

- **authentication_only:** Returns only the caller's own raw-token budgets; carries no other user's records (scope: caller's own raw-token budgets only) — waives: `base_permission`

---

## hub.experiments.read

**Domain:** hub

**Description:** Read the resolved experiment flags. Any signed-in user, agent or broker reads the web-layer map (and any user access token reads it). Project visitors are admitted only for allowlisted named flag probes (?name=hub.mcp_server) and refused on the bare map

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/experiments` |

**Principals:** `user`, `agent`, `broker`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`, `broker_token`, `federated_user`

**Bearer:** `admit_self` (self filter `none`; pinned by `TestExperimentsRead_AnyTokenReads`)

**Resource Resolver:** none

**Effects:** `read-one`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestExperimentsRead_AnyTokenReads`
- `pkg/hub:TestAuthenticatedReads_AgentTokenReads`
- `pkg/hub:TestAuthenticatedReads_BrokerReads`
- `pkg/hub:TestHandleExperiments_NamedProbe_VisitorUserAgent`

### Exemptions

- **authentication_only:** Resolved web-layer experiment flags; carries no authority and no other user's records (scope: resolved experiment flags) — waives: `base_permission`

---

## hub.profiling.read

**Domain:** hub

**Description:** Read the client profiling switch. Any signed-in identity (user, agent or broker) reads it, and any user access token reads it

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/profiling` |

**Principals:** `user`, `agent`, `broker`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`, `broker_token`

**Bearer:** `admit_self` (self filter `none`; pinned by `TestProfilingRead_AnyTokenReads`)

**Resource Resolver:** none

**Effects:** `read-one`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestProfilingRead_AnyTokenReads`
- `pkg/hub:TestAuthenticatedReads_AgentTokenReads`
- `pkg/hub:TestAuthenticatedReads_BrokerReads`

### Exemptions

- **authentication_only:** One client profiling boolean; carries no authority and no other user's records (scope: client profiling switch) — waives: `base_permission`

---

## hub.scmproviders.read

**Domain:** hub

**Description:** List built-in SaaS SCM provider host definitions. Any signed-in identity (user, agent or broker) reads it, and any user access token reads it; 404 while the scm.multi_provider experiment is off

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/scm/providers` |

**Principals:** `user`, `agent`, `broker`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`, `broker_token`

**Bearer:** `admit_self` (self filter `none`; pinned by `TestSCMProviders_AnyTokenReads`)

**Resource Resolver:** none

**Effects:** `read-one`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestSCMProviders_Routes`
- `pkg/hub:TestSCMProviders_AnyTokenReads`

### Exemptions

- **authentication_only:** Static built-in SaaS SCM host table; reads no tenant records, mutates no state, and carries no authority (scope: built-in SaaS SCM host table) — waives: `base_permission`

---

## hub.injectedskills.read

**Domain:** hub

**Description:** Read the hub injected skill references. Any signed-in identity reads them, and any token reads them

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/hub/settings/injected-skills` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit_self` (self filter `none`; pinned by `TestHubInjectedSkillsRead_AnyTokenReads`)

**Resource Resolver:** none

**Effects:** `read-one`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestHubInjectedSkillsRead_AnyTokenReads`

### Exemptions

- **authentication_only:** Hub skill references every user and agent reads at provision time; carries no authority (scope: hub injected skill references) — waives: `base_permission`

---

## hub.conduitgrantkeys.read

**Domain:** hub

**Description:** Read the conduit grant verification keys (public halves only). Any signed-in identity reads them, and any token reads them; 404 while the hub.conduit experiment is off

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/conduit/grant-keys` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit_self` (self filter `none`; pinned by `TestConduitGrantKeysRead_AnyTokenReads`)

**Resource Resolver:** none

**Effects:** `read-one`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestConduitGrantKeysRead_AnyTokenReads`
- `pkg/hub:TestConduitGrantKeysEndpoint`

### Exemptions

- **authentication_only:** Public verification key halves only; carries no authority (scope: conduit grant public keys) — waives: `base_permission`

---

## hub.triggerpresets.read

**Domain:** hub

**Description:** List static trigger rule preset field schemas. Any signed-in user or agent identity reads them, and any token reads them; 404 while no preset-providing trigger source is enabled

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/trigger-presets` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit_self` (self filter `none`; pinned by `TestTriggerPresets_AnyTokenReadsAndCompiles`)

**Resource Resolver:** none

**Effects:** `read-one`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub/triggerhandlers:TestTriggerPresets_Routes`
- `pkg/hub:TestTriggerPresets_AnyTokenReadsAndCompiles`

### Exemptions

- **authentication_only:** Static server-side preset schemas only; reads no tenant records, mutates no state, and carries no authority (scope: trigger preset schemas) — waives: `base_permission`

---

## hub.messagepolicypresets.read

**Domain:** hub

**Description:** List static built-in message policy presets. Any signed-in user or agent identity reads them, and any token reads them; 404 while hub.message_policies is disabled

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/message-policy-presets` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit_self` (self filter `none`; pinned by `TestMessagePolicyPresets_AnyTokenReads`)

**Resource Resolver:** none

**Effects:** `read-one`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub/messagepolicypresets:TestHandleList_GET`
- `pkg/hub:TestMessagePolicyPresets_AnyTokenReads`

### Exemptions

- **authentication_only:** Static server-side preset definitions only; reads no tenant records, mutates no state, and carries no authority (scope: message policy presets) — waives: `base_permission`

---

## hub.triggerpresets.compile

**Domain:** hub

**Description:** Compile a trigger rule preset form into match types, ordered CEL rules, subject policy, and suggested action without persisting anything. Any signed-in user or agent identity calls it, and any token calls it; 404 while no preset-providing trigger source is enabled. With an optional project_id it reads the project and requires project read access (an agent only for its own project and with the project read scope); an unreadable project answers 404 like a nonexistent one

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/trigger-presets/compile` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit_self` (self filter `none`; pinned by `TestTriggerPresets_AnyTokenReadsAndCompiles`)

**Resource Resolver:** none

**Effects:** `read-one`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub/triggerhandlers:TestTriggerPresets_Routes`
- `pkg/hub:TestTriggerPresets_AnyTokenReadsAndCompiles`

### Exemptions

- **authentication_only:** Preset-to-CEL compiler that mutates no state; without project_id it reads no tenant records, and with project_id the handler itself authorizes project read (CheckAccess, agent same-project and project:read scope) before any provider hook (scope: trigger preset compiler) — waives: `base_permission`

---

## hub.prestarthooks.read

**Domain:** hub

**Description:** Read hub pre-start hooks. Any signed-in user reads them; the script body is returned only to a holder of hub.lifecycle_hooks.read on an interactive session or dev credential; every other credential, a user access token included, gets it redacted

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/pre-start-hooks` |
| http_route | GET | `/api/v1/pre-start-hooks/{id}` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit_self` (self filter `none`; pinned by `TestHubPreStartHookRead_MemberAndProjectTokensRead`)

**Resource Resolver:** none

**Effects:** `read-one`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestHubPreStartHookRead_TokenGetsRedactedScript`
- `pkg/hub:TestHubPreStartHookRead_MemberAndProjectTokensRead`

### Exemptions

- **authentication_only:** Hook metadata for the inherited-hook banner; the script is redacted for every token and non-admin (scope: hub pre-start hook metadata) — waives: `base_permission`

---

## hub.policies.removed

**Domain:** hub

**Description:** Removed policy API; every method and sub-path answers 410 Gone and points callers to role bindings

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/policies` |
| http_route | GET | `/api/v1/policies/{id}` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `non_user`

**Resource Resolver:** none

**Effects:** `read-one`

### Tests

- `pkg/hub:TestBearerDisposition_EveryRoutePatternCovered`

### Exemptions

- **authentication_only:** The handler answers 410 Gone for every caller and reads or changes nothing; no resource permission applies (scope: removed policy API) — waives: `base_permission`, `denial_codes`

---

## systemone.instance.read

**Domain:** systemone.instance

**Description:** List and read hub-scoped System One provider instances (redacted; stored API keys are never returned); interactive session only

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/admin/system-one/adapters` |
| http_route | GET | `/api/v1/admin/system-one/instances` |
| http_route | GET | `/api/v1/admin/system-one/instances/{name}` |
| http_route | GET | `/api/v1/admin/system-one/instances/{name}/projects` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `CREDENTIAL_MANAGEMENT`)

**Base Permission:** `system_one_instance.read`

**Resource Resolver:** hub-scoped

**Effects:** `read-one`, `list-scoped`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestSystemOneInstances_AuthzAndGating`
- `pkg/hub:TestSystemOneInstances_CRUDAndProbe`

---

## systemone.instance.create

**Domain:** systemone.instance

**Description:** Create a hub-scoped System One provider instance and store its API key as an internal hub secret; interactive session only

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/admin/system-one/instances` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `CREDENTIAL_MANAGEMENT`)

**Base Permission:** `system_one_instance.create`

**Resource Resolver:** hub-scoped

**Effects:** `create-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestSystemOneInstances_AuthzAndGating`
- `pkg/hub:TestSystemOneInstances_CRUDAndProbe`

---

## systemone.instance.update

**Domain:** systemone.instance

**Description:** Update a hub-scoped System One provider instance and optionally rotate its credentials within the existing auth mode; interactive session only

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | PATCH | `/api/v1/admin/system-one/instances/{name}` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `CREDENTIAL_MANAGEMENT`)

**Base Permission:** `system_one_instance.update`

**Resource Resolver:** hub-scoped

**Effects:** `update-resource`

### Audit

- **Event Type:** `systemone.instance.update`
- **Context Fields:** actor_id
- **After Fields:** instance_id, instance_name, revision, key_rotated
- **Atomic:** No
- **Non-Atomic Justification:** Instance row update in the store and optional internal API-key rotation in the secret backend span two stores; structured audit log is emitted on completion

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestSystemOneInstances_AuthzAndGating`
- `pkg/hub:TestSystemOneInstances_Update`

---

## systemone.instance.delete

**Domain:** systemone.instance

**Description:** Delete a hub-scoped System One provider instance and remove its internal secret; interactive session only

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | DELETE | `/api/v1/admin/system-one/instances/{name}` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `CREDENTIAL_MANAGEMENT`)

**Base Permission:** `system_one_instance.delete`

**Resource Resolver:** hub-scoped

**Effects:** `delete-resource`

### Audit

- **Event Type:** `systemone.instance.delete`
- **Context Fields:** actor_id
- **Before Fields:** instance_id, instance_name
- **Atomic:** No
- **Non-Atomic Justification:** Instance row deletion in the store and internal secret removal in the secret backend span two stores; structured audit log is emitted on completion

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestSystemOneInstances_AuthzAndGating`
- `pkg/hub:TestSystemOneInstances_CredentialSeparationAndSecretIsolation`

---

## systemone.instance.execute

**Domain:** systemone.instance

**Description:** Probe a hub-scoped System One provider instance with a model list query or a stateless inline portable spec evaluation; interactive session only

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/admin/system-one/instances/{name}/probe` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `CREDENTIAL_MANAGEMENT`)

**Base Permission:** `system_one_instance.execute`

**Resource Resolver:** hub-scoped

**Effects:** `emit-external-effect`

### Audit

- **Event Type:** `systemone.instance.probe`
- **Context Fields:** actor_id
- **After Fields:** instance_name, result_class
- **Atomic:** No
- **Non-Atomic Justification:** Stateless outbound provider probe mutates no hub database state; structured provenance log is emitted by the runtime

### External Effect Policy

- **Delivery:** `at_least_once`
- **Failure Mode:** `fail_operation`
- **Idempotency:** ephemeral probe invocation (stateless evaluation)
- **Retry:** single bounded attempt within max_eval_time (no automatic retries in P1)
- **Auth Before Emit:** Yes

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestSystemOneInstances_AuthzAndGating`
- `pkg/hub:TestSystemOneInstances_CRUDAndProbe`

---

## skill.list

**Domain:** skill

**Description:** List skills; each row is filtered by skill read. A user access token needs skill:list on either boundary; its page, total and cursor count only the rows it may read. An agent delegated credential lists project-scoped skills only: its scope is the authorizing user's skill list scope within the grant boundary, and each item is also decided for skill.read

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/skills` |

**Principals:** `user`, `agent`, `agent_delegated`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`, `delegated_agent`

**Bearer:** `admit` (target `list_scope`; boundaries `project`, `hub`)

**Base Permission:** `skill.list`

**Resource Resolver:** project-from-url

**Effects:** `list-scoped`

**Denial Codes:** `forbidden`, `credential_not_admitted`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestSkillListToken_CountsOnlyAuthorizedRows`
- `pkg/hub:TestDelegatedSkillList_ScopeAndItemFilter`
- `pkg/hub:TestDelegatedListRoutes_CursorBoundToCredentialGrantAgentAndBoundary`
- `pkg/hub:TestDelegatedCatalogLists_HubCatalogNeverListed`

---

## skill.read

**Domain:** skill

**Description:** Read a skill, its versions, its download URLs, its resolved version and its files. A record the caller may not read answers as not found

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/skills/{id}` |
| http_route | GET | `/api/v1/skills/{id}/versions` |
| http_route | GET | `/api/v1/skills/{id}/versions/{vid}` |
| http_route | GET | `/api/v1/skills/{id}/download` |
| http_route | GET | `/api/v1/skills/{id}/resolve` |
| http_route | GET | `/api/v1/skills/{id}/files/{path}` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `catalog_record`; boundaries `project`, `hub`)

**Base Permission:** `skill.read`

**Resource Resolver:** skill-from-url

**Effects:** `read-one`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`

---

## skill.create

**Domain:** skill

**Description:** Create a skill in a project named by the request body. A user access token needs skill:create on a boundary that contains the project

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/skills` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `project_body`; boundaries `project`, `hub`)

**Base Permission:** `skill.create`

**Resource Resolver:** project-from-body

**Effects:** `create-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`

---

## skill.update

**Domain:** skill

**Description:** Update a project- or user-scope skill: its metadata, version publishing and deprecation, file uploads and finalize (global catalog skills use skill.global.update). A user-scope skill refuses a federated caller (requireProfileWriter)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | PATCH | `/api/v1/skills/{id}` |
| http_route | POST | `/api/v1/skills/{id}/versions` |
| http_route | POST | `/api/v1/skills/{id}/versions/{vid}/deprecate` |
| http_route | POST | `/api/v1/skills/{id}/upload` |
| http_route | POST | `/api/v1/skills/{id}/finalize` |
| http_route | PUT | `/api/v1/skills/{id}/files/{path}` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `catalog_record`; boundaries `project`, `hub`)

**Base Permission:** `skill.update`

**Resource Resolver:** skill-from-url

**Effects:** `update-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestUserSkillWrites_FederatedUserRefused`

---

## skill.delete

**Domain:** skill

**Description:** Delete a project- or user-scope skill definition (global catalog skills use skill.global.delete). A user-scope skill refuses a federated caller (requireProfileWriter)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | DELETE | `/api/v1/skills/{id}` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `catalog_record`; boundaries `project`, `hub`)

**Base Permission:** `skill.delete`

**Resource Resolver:** skill-from-url

**Effects:** `delete-resource`

### Audit

- **Event Type:** `skill.delete`
- **Context Fields:** actor_id, project_id
- **Before Fields:** skill_id, skill_name
- **Atomic:** Yes

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestUserSkillWrites_FederatedUserRefused`

---

## skill.register

**Domain:** skill

**Description:** Manage skill registries and their pinned hashes. The route guard checks skill.register on the hub-scoped registry target, so a user access token needs skill:register on a hub boundary

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/skill-registries` |
| http_route | GET | `/api/v1/skill-registries` |
| http_route | GET | `/api/v1/skill-registries/{id}` |
| http_route | PUT | `/api/v1/skill-registries/{id}` |
| http_route | PATCH | `/api/v1/skill-registries/{id}` |
| http_route | POST | `/api/v1/skill-registries/{id}/pin` |
| http_route | GET | `/api/v1/skill-registries/{id}/pins` |
| http_route | POST | `/api/v1/skill-registries/{id}/unpin` |
| http_route | DELETE | `/api/v1/skill-registries/{id}` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `hub_instance`; boundaries `hub`)

**Base Permission:** `skill.register`

**Resource Resolver:** hub-scoped

**Effects:** `create-resource`, `update-resource`, `delete-resource`

### Audit

- **Event Type:** `skill.register`
- **Context Fields:** actor_id
- **Before Fields:** registry_id
- **Atomic:** Yes

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestSkillRegistryToken_RequiresRegisterSelector`

---

## template.list

**Domain:** template

**Description:** List templates; each row is filtered by template read. The unfiltered list is used only with hub-level evidence for template.list: a user access token needs template:list on a hub boundary and hub-wide list authority for it. Every other token, project tokens included, gets the per-row template read scan. An agent delegated credential lists project-scoped templates only: its scope is the authorizing user's template list scope within the grant boundary, and each item is also decided for template.read

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/templates` |

**Principals:** `user`, `agent`, `agent_delegated`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`, `delegated_agent`

**Bearer:** `admit` (target `hub_collection`; boundaries `hub`)

**Base Permission:** `template.list`

**Resource Resolver:** project-from-url

**Effects:** `list-scoped`

**Denial Codes:** `forbidden`, `credential_not_admitted`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestCatalogWideList_UsesListSelectorThroughEvidence`
- `pkg/hub:TestDelegatedTemplateList_ScopeAndItemFilter`
- `pkg/hub:TestDelegatedListRoutes_CursorBoundToCredentialGrantAgentAndBoundary`
- `pkg/hub:TestDelegatedCatalogLists_HubCatalogNeverListed`

---

## template.read

**Domain:** template

**Description:** Read a template, its download URLs, its storage validation and its files. A record the caller may not read answers as not found

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/templates/{id}` |
| http_route | GET | `/api/v1/templates/{id}/download` |
| http_route | GET | `/api/v1/templates/{id}/validate` |
| http_route | GET | `/api/v1/templates/{id}/files` |
| http_route | GET | `/api/v1/templates/{id}/files/{path}` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `catalog_record`; boundaries `project`, `hub`)

**Base Permission:** `template.read`

**Resource Resolver:** template-from-url

**Effects:** `read-one`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`

---

## template.create

**Domain:** template

**Description:** Create a template in a project or the caller's own user scope the request body names (global catalog templates use template.global.create). A user-scope create refuses a federated caller (requireProfileWriter)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/templates` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `catalog_record`; boundaries `project`, `hub`)

**Base Permission:** `template.create`

**Resource Resolver:** project-from-body

**Effects:** `create-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestGenericUserTemplateWrites_FederatedUserRefused`

---

## template.update

**Domain:** template

**Description:** Update a project- or user-scope template: its definition and metadata, file uploads, finalize and file writes (global catalog templates use template.global.update). A user-scope template refuses a federated caller (requireProfileWriter)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | PUT | `/api/v1/templates/{id}` |
| http_route | PATCH | `/api/v1/templates/{id}` |
| http_route | POST | `/api/v1/templates/{id}/upload` |
| http_route | POST | `/api/v1/templates/{id}/finalize` |
| http_route | POST | `/api/v1/templates/{id}/files` |
| http_route | PUT | `/api/v1/templates/{id}/files/{path}` |
| http_route | DELETE | `/api/v1/templates/{id}/files/{path}` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `catalog_record`; boundaries `project`, `hub`)

**Base Permission:** `template.update`

**Resource Resolver:** template-from-url

**Effects:** `update-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestGenericUserTemplateWrites_FederatedUserRefused`

---

## template.delete

**Domain:** template

**Description:** Delete a project template (global catalog templates use template.global.delete; a user-scope template is template.user.delete)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | DELETE | `/api/v1/templates/{id}` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `catalog_record`; boundaries `project`, `hub`)

**Base Permission:** `template.delete`

**Resource Resolver:** template-from-url

**Effects:** `delete-resource`

### Audit

- **Event Type:** `template.delete`
- **Context Fields:** actor_id, project_id
- **Before Fields:** template_id, template_name
- **Atomic:** Yes

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestGenericUserTemplateWrites_FederatedUserRefused`

---

## harnessconfig.list

**Domain:** harnessconfig

**Description:** List harness configurations; each row is filtered by harness config read. The unfiltered list is used only with hub-level evidence for harness_config.list: a user access token needs harness_config:list on a hub boundary and hub-wide list authority for it. Every other token, project tokens included, gets the per-row harness config read scan

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/harness-configs` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `hub_collection`; boundaries `hub`)

**Base Permission:** `harness_config.list`

**Resource Resolver:** project-from-url

**Effects:** `list-scoped`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestCatalogWideList_UsesListSelectorThroughEvidence`

---

## harnessconfig.read

**Domain:** harnessconfig

**Description:** Read a harness configuration, its download URLs, its storage validation, its image status and its files. A record the caller may not read answers as not found

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/harness-configs/{id}` |
| http_route | GET | `/api/v1/harness-configs/{id}/download` |
| http_route | GET | `/api/v1/harness-configs/{id}/validate` |
| http_route | GET | `/api/v1/harness-configs/{id}/image-status` |
| http_route | GET | `/api/v1/harness-configs/{id}/files` |
| http_route | GET | `/api/v1/harness-configs/{id}/files/{path}` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `catalog_record`; boundaries `project`, `hub`)

**Base Permission:** `harness_config.read`

**Resource Resolver:** project-from-url

**Effects:** `read-one`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`

---

## harnessconfig.create

**Domain:** harnessconfig

**Description:** Create a harness configuration in the global, project or caller's own user scope the request body names; a user-scope config's scope and owner are the caller. A user-scope harness config refuses a federated caller (requireProfileWriter)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/harness-configs` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `catalog_record`; boundaries `project`, `hub`)

**Base Permission:** `harness_config.create`

**Resource Resolver:** project-from-body

**Effects:** `create-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestUserHarnessConfigWrites_FederatedUserRefused`

---

## harnessconfig.update

**Domain:** harnessconfig

**Description:** Update a harness configuration: its definition and metadata, file uploads, finalize, the image check and file writes. On a user-scope harness config the existing route gate (authorizeHarnessConfigRoute) already refuses a federated caller, with requireProfileWriter behind it

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | PUT | `/api/v1/harness-configs/{id}` |
| http_route | PATCH | `/api/v1/harness-configs/{id}` |
| http_route | POST | `/api/v1/harness-configs/{id}/upload` |
| http_route | POST | `/api/v1/harness-configs/{id}/finalize` |
| http_route | POST | `/api/v1/harness-configs/{id}/check-image` |
| http_route | POST | `/api/v1/harness-configs/{id}/files` |
| http_route | PUT | `/api/v1/harness-configs/{id}/files/{path}` |
| http_route | DELETE | `/api/v1/harness-configs/{id}/files/{path}` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `catalog_record`; boundaries `project`, `hub`)

**Base Permission:** `harness_config.update`

**Resource Resolver:** harnessconfig-from-url

**Effects:** `update-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestUserHarnessConfigWrites_FederatedUserRefused`

---

## harnessconfig.delete

**Domain:** harnessconfig

**Description:** Delete a global or project harness configuration. The route gate needs harness_config read and the delete needs harness_config delete on the owning scope. A user-scope config is harnessconfig.user.delete

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | DELETE | `/api/v1/harness-configs/{id}` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `catalog_record`; boundaries `project`, `hub`)

**Base Permission:** `harness_config.delete`

**Resource Resolver:** harnessconfig-from-url

**Effects:** `delete-resource`

### Audit

- **Event Type:** `harnessconfig.delete`
- **Context Fields:** actor_id, project_id
- **Before Fields:** config_id, config_name
- **Atomic:** Yes

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestUserHarnessConfigWrites_FederatedUserRefused`
- `pkg/hub:TestHarnessDeleteToken_RequiresReadAndDelete`

---

## skill.global.create

**Domain:** skill

**Description:** Create a skill in the global catalog (scope=global). The check is skill.create_global on a collection-level request at the hub scope, so a user access token needs skill:create_global on a hub boundary

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/skills` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `hub_collection`; boundaries `hub`)

**Base Permission:** `skill.create_global`

**Resource Resolver:** hub-scoped

**Effects:** `create-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestGlobalSkillCreate_RequiresCreateGlobalSelectorAndHubBoundary`

---

## skill.global.update

**Domain:** skill

**Description:** Update a global-catalog skill (scope=global): its metadata, version publishing and deprecation, file uploads and finalize. Selected by the stored skill record's scope via catalogWriteAction, requiring skill.update_global (skill:update_global on a hub boundary)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | PATCH | `/api/v1/skills/{id}` |
| http_route | POST | `/api/v1/skills/{id}/versions` |
| http_route | POST | `/api/v1/skills/{id}/versions/{vid}/deprecate` |
| http_route | POST | `/api/v1/skills/{id}/upload` |
| http_route | POST | `/api/v1/skills/{id}/finalize` |
| http_route | PUT | `/api/v1/skills/{id}/files/{path}` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `catalog_record`; boundaries `hub`)

**Base Permission:** `skill.update_global`

**Resource Resolver:** skill-from-url

**Effects:** `update-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestGlobalSkillWrite_RequiresTwinSelectorAndHubBoundary`

---

## skill.global.delete

**Domain:** skill

**Description:** Delete a global-catalog skill definition (scope=global). Selected by the stored skill record's scope via catalogWriteAction, requiring skill.delete_global (skill:delete_global on a hub boundary)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | DELETE | `/api/v1/skills/{id}` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `catalog_record`; boundaries `hub`)

**Base Permission:** `skill.delete_global`

**Resource Resolver:** skill-from-url

**Effects:** `delete-resource`

### Audit

- **Event Type:** `skill.delete`
- **Context Fields:** actor_id, project_id
- **Before Fields:** skill_id, skill_name
- **Atomic:** Yes

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestGlobalSkillWrite_RequiresTwinSelectorAndHubBoundary`

---

## skill.discover.project

**Domain:** skill

**Description:** Discover the skills in a remote GitHub directory for a project named by the request body, spending that project's GitHub credentials. A user access token needs skill:create on a boundary that contains the project

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/skills/discover-directory` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `project_collection`; boundaries `project`, `hub`)

**Base Permission:** `skill.create`

**Resource Resolver:** project-from-body

**Effects:** `read-one`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestDiscoverDirectory_RequiresSkillCreateOnProject`

---

## skill.discover.global

**Domain:** skill

**Description:** Discover the skills in a public remote GitHub directory with no project named. A user access token needs skill:create_global on a hub boundary

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/skills/discover-directory` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `hub_collection`; boundaries `hub`)

**Base Permission:** `skill.create_global`

**Resource Resolver:** hub-scoped

**Effects:** `read-one`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestDiscoverDirectory_GlobalRequiresCreateGlobalSelector`

---

## skill.resolve.local

**Domain:** skill

**Description:** Resolve skill:// references against the hub catalog. Each candidate is checked for skill read; a candidate the caller may not read answers as not found

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/skills/resolve` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `catalog_record`; boundaries `project`, `hub`)

**Base Permission:** `skill.read`

**Resource Resolver:** skill-from-body

**Effects:** `read-one`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestLocalSkillResolve_TokenNeedsSkillRead`

---

## skill.resolve.github.project

**Domain:** skill

**Description:** Resolve gh:// references with a project named by the request body, using that project's GitHub credentials. The caller needs skill read on the project, so a user access token needs skill:read on a boundary that contains the project; a refused reference answers forbidden

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/skills/resolve` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `project_body`; boundaries `project`, `hub`)

**Base Permission:** `skill.read`

**Resource Resolver:** project-from-body

**Effects:** `read-one`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestProjectGitHubSkillResolve_TokenNeedsSkillReadOnProject`

---

## skill.resolve.github.public

**Domain:** skill

**Description:** Resolve gh:// references from public repositories with no project named; the hub fetches them and writes its resolution cache. A user access token needs skill:read on the global catalog, on a hub boundary; a refused reference answers forbidden

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/skills/resolve` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `catalog_record`; boundaries `hub`)

**Base Permission:** `skill.read`

**Resource Resolver:** hub-scoped

**Effects:** `read-one`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestPublicGitHubSkillResolve_TokenNeedsSkillReadOnHub`

---

## skill.file.signedread

**Domain:** skill

**Description:** Read one skill version file through a signed URL issued by the skill download. The signature alone authorizes exactly the skill, version and file it was issued for; no principal is evaluated

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/skills/{id}/files/{path}` |

**Bearer:** `non_user`

**Resource Resolver:** skill-from-url

**Effects:** `read-one`

### Tests

- `pkg/hub:TestSignedSkillFileURL_EndToEnd`

### Exemptions

- **public_endpoint:** Capability URL: the signature issued by the skill download authorizes one skill version file, with no principal (scope: signed skill file read) — waives: `principals`, `credentials`, `base_permission`, `denial_codes`

---

## template.global.create

**Domain:** template

**Description:** Create a template in the global catalog (scope=global). The check is template.create_global on a collection-level request at the hub scope, so a user access token needs template:create_global on a hub boundary

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/templates` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `hub_collection`; boundaries `hub`)

**Base Permission:** `template.create_global`

**Resource Resolver:** hub-scoped

**Effects:** `create-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestGlobalTemplateWrite_RequiresTwinSelectorAndHubBoundary`

---

## template.global.update

**Domain:** template

**Description:** Update a global-catalog template (scope=global): its definition and metadata, file uploads, finalize and file writes. Selected by the stored template record's scope via catalogWriteAction, requiring template.update_global (template:update_global on a hub boundary)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | PUT | `/api/v1/templates/{id}` |
| http_route | PATCH | `/api/v1/templates/{id}` |
| http_route | POST | `/api/v1/templates/{id}/upload` |
| http_route | POST | `/api/v1/templates/{id}/finalize` |
| http_route | POST | `/api/v1/templates/{id}/files` |
| http_route | PUT | `/api/v1/templates/{id}/files/{path}` |
| http_route | DELETE | `/api/v1/templates/{id}/files/{path}` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `catalog_record`; boundaries `hub`)

**Base Permission:** `template.update_global`

**Resource Resolver:** template-from-url

**Effects:** `update-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestGlobalTemplateWrite_RequiresTwinSelectorAndHubBoundary`

---

## template.global.delete

**Domain:** template

**Description:** Delete a global-catalog template (scope=global). Selected by the stored template record's scope via catalogWriteAction, requiring template.delete_global (template:delete_global on a hub boundary)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | DELETE | `/api/v1/templates/{id}` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `catalog_record`; boundaries `hub`)

**Base Permission:** `template.delete_global`

**Resource Resolver:** template-from-url

**Effects:** `delete-resource`

### Audit

- **Event Type:** `template.delete`
- **Context Fields:** actor_id, project_id
- **Before Fields:** template_id, template_name
- **Atomic:** Yes

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestGlobalTemplateWrite_RequiresTwinSelectorAndHubBoundary`

---

## template.clone

**Domain:** template

**Description:** Clone a readable template into a project the request body names (global destination is template.global.clone; user destination is template.user.clone). The source needs template read; the destination needs template create on its project, so a user access token needs template:read and template:create on a boundary that contains both

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/templates/{id}/clone` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `catalog_record`; boundaries `project`, `hub`)

**Base Permission:** `template.create`

**Resource Resolver:** project-from-body

**Effects:** `create-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestCatalogCloneToken_RequiresReadAndCreate`

---

## template.global.clone

**Domain:** template

**Description:** Clone a readable template into the global catalog (scope=global). The source needs template read; the destination checks template.create_global on a collection-level request at the hub scope, so a user access token needs template:read and template:create_global on a hub boundary

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/templates/{id}/clone` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `hub_collection`; boundaries `hub`)

**Base Permission:** `template.create_global`

**Resource Resolver:** hub-scoped

**Effects:** `create-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestCatalogCloneToken_RequiresReadAndCreate`

---

## template.reimport

**Domain:** template

**Description:** Reimport a project template from its source (global templates use template.global.reimport; user templates use template.user.reimport). The template needs template read and the reimport needs template create on the owning project, as import does

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/templates/{id}/reimport` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `catalog_record`; boundaries `project`, `hub`)

**Base Permission:** `template.create`

**Resource Resolver:** template-from-url

**Effects:** `update-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestCatalogReimportToken_RequiresReadAndCreate`

---

## template.global.reimport

**Domain:** template

**Description:** Reimport a global-catalog template (scope=global) from its source. The template needs template read and the reimport checks template.create_global on a collection-level request at the hub scope, so a user access token needs template:read and template:create_global on a hub boundary

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/templates/{id}/reimport` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `hub_collection`; boundaries `hub`)

**Base Permission:** `template.create_global`

**Resource Resolver:** hub-scoped

**Effects:** `update-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestCatalogReimportToken_RequiresReadAndCreate`

---

## template.import.global

**Domain:** template

**Description:** Import or discover templates for the global catalog. The check is template.create_global on a collection-level request at the hub scope, so a user access token needs template:create_global on a hub boundary

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/resources/import` |
| http_route | POST | `/api/v1/resources/discover` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `hub_collection`; boundaries `hub`)

**Base Permission:** `template.create_global`

**Resource Resolver:** hub-scoped

**Effects:** `create-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestGlobalResourceImport_ResolvesHubThroughEvidence`

---

## template.import.project

**Domain:** template

**Description:** Import or discover templates for a project named by the request body. The check is template create on a collection-level request inside that project

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/resources/import` |
| http_route | POST | `/api/v1/resources/discover` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `project_collection`; boundaries `project`, `hub`)

**Base Permission:** `template.create`

**Resource Resolver:** project-from-body

**Effects:** `create-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestProjectResourceImport_TokenNeedsCreateOnTheProject`

---

## harnessconfig.clone

**Domain:** harnessconfig

**Description:** Clone a readable harness configuration into the global scope or a project the request body names. The route gate needs harness_config read on the source; the destination needs harness_config create on its scope

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/harness-configs/{id}/clone` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `catalog_record`; boundaries `project`, `hub`)

**Base Permission:** `harness_config.create`

**Resource Resolver:** project-from-body

**Effects:** `create-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestCatalogCloneToken_RequiresReadAndCreate`

---

## harnessconfig.reimport

**Domain:** harnessconfig

**Description:** Reimport a global or project harness configuration from its source. The route gate needs harness_config read and the reimport needs harness_config create on the owning scope, as import does

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/harness-configs/{id}/reimport` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `catalog_record`; boundaries `project`, `hub`)

**Base Permission:** `harness_config.create`

**Resource Resolver:** harnessconfig-from-url

**Effects:** `update-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestCatalogReimportToken_RequiresReadAndCreate`

---

## harnessconfig.import.global

**Domain:** harnessconfig

**Description:** Import or discover harness configurations for the global catalog. The check is harness_config create on a collection-level request at the hub scope, so a user access token needs harness_config:create on a hub boundary

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/resources/import` |
| http_route | POST | `/api/v1/resources/discover` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `hub_collection`; boundaries `hub`)

**Base Permission:** `harness_config.create`

**Resource Resolver:** hub-scoped

**Effects:** `create-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestGlobalResourceImport_ResolvesHubThroughEvidence`

---

## harnessconfig.import.project

**Domain:** harnessconfig

**Description:** Import or discover harness configurations for a project named by the request body. The check is harness_config create on a collection-level request inside that project

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/resources/import` |
| http_route | POST | `/api/v1/resources/discover` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Bearer:** `admit` (target `project_collection`; boundaries `project`, `hub`)

**Base Permission:** `harness_config.create`

**Resource Resolver:** project-from-body

**Effects:** `create-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestProjectResourceImport_TokenNeedsCreateOnTheProject`

---

## template.user.clone

**Domain:** template

**Description:** Clone a readable template into the caller's own user scope. The source needs template:read; a user access token needs template:create on a hub boundary for the destination

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/templates/{id}/clone` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `catalog_record`; boundaries `hub`)

**Base Permission:** `template.create`

**Resource Resolver:** self-principal

**Effects:** `create-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestCloneToUserScope_RequiresCreateOnDestination`

---

## template.user.reimport

**Domain:** template

**Description:** Reimport one of the caller's own user-scope templates from its source. The read gate needs template:read and the reimport needs template:update on the record, on a hub boundary for a user access token

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/templates/{id}/reimport` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `catalog_record`; boundaries `hub`)

**Base Permission:** `template.update`

**Resource Resolver:** self-principal

**Effects:** `update-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestTemplateUserReimport_RequiresUpdateAction`

---

## skill.user.create

**Domain:** skill

**Description:** Create a skill in the caller's own user scope; the scope and owner are the caller. A user access token needs skill:create on a hub boundary

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/skills` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `catalog_record`; boundaries `hub`)

**Base Permission:** `skill.create`

**Resource Resolver:** self-principal

**Effects:** `create-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestUserScopeSkillCreate_RequiresSkillCreate`
- `pkg/hub:TestUserSkillWrites_FederatedUserRefused`

---

## harnessconfig.user.clone

**Domain:** harnessconfig

**Description:** Clone a readable harness configuration into the caller's own user scope. The source needs harness_config:read; a user access token needs harness_config:create on a hub boundary for the destination

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/harness-configs/{id}/clone` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `catalog_record`; boundaries `hub`)

**Base Permission:** `harness_config.create`

**Resource Resolver:** self-principal

**Effects:** `create-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestCloneToUserScope_RequiresCreateOnDestination`

---

## harnessconfig.user.delete

**Domain:** harnessconfig

**Description:** Delete one of the caller's own user-scope harness configurations. The route gate needs harness_config:read and the delete needs harness_config:delete, on a hub boundary for a user access token

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | DELETE | `/api/v1/harness-configs/{id}` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `catalog_record`; boundaries `hub`)

**Base Permission:** `harness_config.delete`

**Resource Resolver:** self-principal

**Effects:** `delete-resource`

### Audit

- **Event Type:** `harnessconfig.delete`
- **Context Fields:** actor_id
- **Before Fields:** config_id, config_name
- **Atomic:** Yes

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestHarnessUserDelete_RequiresDeleteAction`

---

## harnessconfig.user.reimport

**Domain:** harnessconfig

**Description:** Reimport one of the caller's own user-scope harness configurations from its source. The route gate needs harness_config:read and the reimport needs harness_config:update, on a hub boundary for a user access token

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/harness-configs/{id}/reimport` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `catalog_record`; boundaries `hub`)

**Base Permission:** `harness_config.update`

**Resource Resolver:** self-principal

**Effects:** `update-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestHarnessUserReimport_RequiresUpdateAction`

---

## template.user.import

**Domain:** template

**Description:** Import or discover templates for the caller's own user scope. A user access token needs template:create on a hub boundary

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/resources/import` |
| http_route | POST | `/api/v1/resources/discover` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `catalog_record`; boundaries `hub`)

**Base Permission:** `template.create`

**Resource Resolver:** self-principal

**Effects:** `create-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestUserScopeImport_RequiresCreateSelector`
- `pkg/hub:TestUserResourceImport_FederatedUserRefused`

---

## harnessconfig.user.import

**Domain:** harnessconfig

**Description:** Import or discover harness configurations for the caller's own user scope. A user access token needs harness_config:create on a hub boundary

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/resources/import` |
| http_route | POST | `/api/v1/resources/discover` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `catalog_record`; boundaries `hub`)

**Base Permission:** `harness_config.create`

**Resource Resolver:** self-principal

**Effects:** `create-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestUserScopeImport_RequiresCreateSelector`
- `pkg/hub:TestUserResourceImport_FederatedUserRefused`

---

## broker.read

**Domain:** broker

**Description:** Read runtime broker status or list brokers

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/runtime-brokers` |
| http_route | GET | `/api/v1/runtime-brokers/{id}` |
| http_route | GET | `/api/v1/runtime-brokers/{id}/settings` |
| http_route | GET | `/api/v1/runtime-brokers/{id}/projects` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `hub_instance`; boundaries `hub`)

**Base Permission:** `broker.read`

**Resource Resolver:** hub-scoped

**Effects:** `read-one`, `list-scoped`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`
- `pkg/hub:TestHubTokenBrokerOwner_ReadsOwnBrokerThroughOwnerGrant`

---

## broker.material.read

**Domain:** broker

**Description:** Read a runtime broker's environment variables (sensitive values masked) and secret metadata. A user needs broker.read on the broker and, beyond it, the owner relationship or broker.update; the broker reads its own material

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/runtime-brokers/{id}/env` |
| http_route | GET | `/api/v1/runtime-brokers/{id}/env/{key}` |
| http_route | GET | `/api/v1/runtime-brokers/{id}/secrets` |
| http_route | GET | `/api/v1/runtime-brokers/{id}/secrets/{key}` |

**Principals:** `user`, `broker`

**Credentials:** `session_jwt`, `scoped_uat`, `broker_token`

**Bearer:** `admit` (target `hub_instance`; boundaries `hub`)

**Base Permission:** `broker.read`

**Resource Resolver:** hub-scoped

**Effects:** `read-one`, `list-scoped`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`
- `pkg/hub:TestBrokerMaterial_ReadsRequireBrokerRead`

---

## broker.material.write

**Domain:** broker

**Description:** Set, patch or delete a runtime broker's environment variables and secrets. A user needs an interactive session and broker.update on the broker; the broker writes its own material

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | PUT | `/api/v1/runtime-brokers/{id}/env/{key}` |
| http_route | DELETE | `/api/v1/runtime-brokers/{id}/env/{key}` |
| http_route | PUT | `/api/v1/runtime-brokers/{id}/secrets/{key}` |
| http_route | PATCH | `/api/v1/runtime-brokers/{id}/secrets/{key}` |
| http_route | DELETE | `/api/v1/runtime-brokers/{id}/secrets/{key}` |

**Principals:** `user`, `broker`

**Credentials:** `session_jwt`, `broker_token`

**Bearer:** `session_only` (reason `GOV_PENDING`)

**Base Permission:** `broker.update`

**Resource Resolver:** hub-scoped

**Effects:** `create-resource`, `update-resource`, `delete-resource`

### Audit

- **Event Type:** `broker.material.write`
- **Context Fields:** actor_id, broker_id
- **Before Fields:** key
- **Atomic:** Yes

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`
- `pkg/hub:TestBrokerMaterial_WritesSessionOnly`

---

## broker.update

**Domain:** broker

**Description:** Update a runtime broker's name, labels or host service account. A user needs an interactive session and broker.update on the broker

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | PATCH | `/api/v1/runtime-brokers/{id}` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `GOV_PENDING`)

**Base Permission:** `broker.update`

**Resource Resolver:** hub-scoped

**Effects:** `update-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`

---

## broker.conversion.adopt

**Domain:** broker

**Description:** CAS-repin suspended agents from a legacy Runtime Broker to a flat Runtime Broker (or revert on rollback) during conversion. Requires an interactive session and broker.update on both the legacy and target flat brokers

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/runtime-brokers/{id}/conversion-adoption/apply` |
| http_route | POST | `/api/v1/runtime-brokers/{id}/conversion-adoption/rollback` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `GOV_PENDING`)

**Base Permission:** `broker.update`

**Resource Resolver:** hub-scoped

**Effects:** `update-resource`

**Denial Codes:** `forbidden`, `conflict`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub/convertadopt:TestHandlers_Authz`
- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`

---

## broker.delete

**Domain:** broker

**Description:** Deregister a runtime broker: unlink it from every project, clear project defaults that name it, and remove its credentials. A user needs an interactive session and broker.delete on the broker

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | DELETE | `/api/v1/runtime-brokers/{id}` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `GOV_PENDING`)

**Base Permission:** `broker.delete`

**Resource Resolver:** hub-scoped

**Effects:** `delete-resource`

### Audit

- **Event Type:** `broker.deregister`
- **Context Fields:** actor_id, broker_id
- **Before Fields:** broker_name
- **Atomic:** Yes

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`

---

## broker.heartbeat

**Domain:** broker

**Description:** Record a broker heartbeat: broker liveness and the state of the agents it runs. The broker sends its own; a user needs an interactive session and broker.update on the broker from a role binding (the owner relationship does not apply)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/runtime-brokers/{id}/heartbeat` |

**Principals:** `broker`, `user`

**Credentials:** `broker_token`, `session_jwt`

**Bearer:** `session_only` (reason `HOST_OPERATIONS`)

**Base Permission:** `broker.update`

**Resource Resolver:** broker-self

**Effects:** `update-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestBearerDispositionMatrix_CatalogEntryPoints`
- `pkg/hub:TestBrokerHeartbeat_UserPathSessionOnly`

---

## broker.agent.launchreport

**Domain:** broker

**Description:** Record a broker's launch report for an agent it runs

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/runtime-brokers/{id}/agents/{agentId}/launch` |

**Principals:** `broker`

**Credentials:** `broker_token`

**Bearer:** `non_user`

**Resource Resolver:** broker-self

**Effects:** `update-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestBearerDisposition_EveryRoutePatternCovered`

### Exemptions

- **internal_only:** The broker authenticates with its own HMAC credential for its own record; no user permission applies (scope: broker self access) — waives: `base_permission`

---

## broker.agent.deliver

**Domain:** broker

**Description:** Relay one deliver-message flush from a broker to an agent it runs, over the agent's conduit session (design v2.22 deliver-message)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/runtime-brokers/{id}/agents/{agentId}/deliver` |

**Principals:** `broker`

**Credentials:** `broker_token`

**Bearer:** `non_user`

**Resource Resolver:** broker-self

**Effects:** `update-resource`

**Denial Codes:** `forbidden`, `conflict`

### Tests

- `pkg/hub:TestBearerDisposition_EveryRoutePatternCovered`
- `pkg/hub:TestBrokerAgentDeliver_Authorization`

### Exemptions

- **internal_only:** The broker authenticates with its own HMAC credential for an agent assigned to it; the user's authority was checked at the message route (agent.message) before the bound message rows were written (scope: broker self access, agent assigned to the broker) — waives: `base_permission`

---

## broker.agent.deliverappreference

**Domain:** broker

**Description:** Relay one opaque interactive artifact app reference from a broker to an agent it runs, over the agent's Conduit session (ptone/scion#12159)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/runtime-brokers/{id}/agents/{agentId}/deliver-app-reference` |

**Principals:** `broker`

**Credentials:** `broker_token`

**Bearer:** `non_user`

**Resource Resolver:** broker-self

**Effects:** `update-resource`

**Denial Codes:** `forbidden`, `conflict`

### Tests

- `pkg/hub:TestBearerDisposition_EveryRoutePatternCovered`

### Exemptions

- **internal_only:** The broker authenticates with its own HMAC credential for an agent assigned to it; viewer authority, owner identity, and request claim are revalidated from storage before relaying (scope: broker self access, agent assigned to the broker) — waives: `base_permission`

---

## broker.agent.workspacedownload

**Domain:** broker

**Description:** Issue signed download URLs for the uploaded workspace files of an agent the broker runs

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/runtime-brokers/{id}/agents/{agentId}/workspace-download` |

**Principals:** `broker`

**Credentials:** `broker_token`

**Bearer:** `non_user`

**Resource Resolver:** broker-self

**Effects:** `read-one`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestBearerDisposition_EveryRoutePatternCovered`

### Exemptions

- **internal_only:** The broker authenticates with its own HMAC credential for an agent assigned to it in a project it still provides for; no user permission applies (scope: broker self access) — waives: `base_permission`

---

## broker.agent.workspaceupload

**Domain:** broker

**Description:** Issue signed PUT URLs for uploading workspace files of a running agent the broker runs

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/runtime-brokers/{id}/agents/{agentId}/workspace-upload` |

**Principals:** `broker`

**Credentials:** `broker_token`

**Bearer:** `non_user`

**Resource Resolver:** broker-self

**Effects:** `update-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestBearerDisposition_EveryRoutePatternCovered`
- `pkg/hub/workspacesync:TestHandleUpload_AuthzMatrix`

### Exemptions

- **internal_only:** The broker authenticates with its own HMAC credential for a running agent assigned to it in a project it still provides for; no user permission applies (scope: broker self access) — waives: `base_permission`

---

## broker.agent.movebundle.uploadurl

**Domain:** broker

**Description:** Issue a signed PUT URL for one compressed part of an agent's move bundle

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/runtime-brokers/{id}/agents/{agentId}/move-bundle/{rid}/upload-url` |

**Principals:** `broker`

**Credentials:** `broker_token`

**Bearer:** `non_user`

**Resource Resolver:** broker-self

**Effects:** `update-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestBearerDisposition_EveryRoutePatternCovered`
- `pkg/hub:TestMoveBundleUploadURL_AuthzMatrix`

### Exemptions

- **internal_only:** The source broker authenticates with its own HMAC credential for a bundle move in stopping state where it is the recorded source broker; no user permission applies (scope: broker self access) — waives: `base_permission`

---

## broker.agent.movebundle.downloadurls

**Domain:** broker

**Description:** Issue signed GET URLs for the manifest parts of an agent's move bundle

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/runtime-brokers/{id}/agents/{agentId}/move-bundle/{rid}/download-urls` |

**Principals:** `broker`

**Credentials:** `broker_token`

**Bearer:** `non_user`

**Resource Resolver:** broker-self

**Effects:** `read-one`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestBearerDisposition_EveryRoutePatternCovered`
- `pkg/hub:TestMoveBundleDownloadURLs_AuthzMatrix`

### Exemptions

- **internal_only:** The target broker authenticates with its own HMAC credential for a bundle move in provisioning state where it is the recorded target broker and the agent is assigned to it; no user permission applies (scope: broker self access) — waives: `base_permission`

---

## broker.messagefailures.report

**Domain:** broker

**Description:** Record buffered message delivery failures reported by a broker

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/runtime-brokers/{id}/message-failures` |

**Principals:** `broker`

**Credentials:** `broker_token`

**Bearer:** `non_user`

**Resource Resolver:** broker-self

**Effects:** `update-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestBearerDisposition_EveryRoutePatternCovered`

### Exemptions

- **internal_only:** The broker authenticates with its own HMAC credential for its own record; no user permission applies (scope: broker self access) — waives: `base_permission`

---

## broker.agent.usage.ingest

**Domain:** broker

**Description:** Ingest harvested Track 1 usage events and meter health updates for an agent owned by the calling broker (behind tokenomics.usage_ledger)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/brokers/{id}/agents/{agentId}/usage/events` |

**Principals:** `broker`

**Credentials:** `broker_token`

**Bearer:** `non_user`

**Resource Resolver:** broker-self

**Effects:** `update-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestBearerDisposition_EveryRoutePatternCovered`
- `pkg/hub:TestUsageIngest_BrokerHarvestRoute`

### Exemptions

- **internal_only:** The broker authenticates with its own HMAC credential and must own the target agent; no user permission applies (scope: broker self access) — waives: `base_permission`

---

## broker.agent.trajectory.segments.prepare

**Domain:** broker

**Description:** Prepare a Track 2 raw trajectory segment upload during broker harvest and issue a short-lived no-overwrite upload URL (behind tokenomics.trajectory_capture)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/brokers/{id}/agents/{agentId}/trajectory/segments:prepare` |

**Principals:** `broker`

**Credentials:** `broker_token`

**Bearer:** `non_user`

**Resource Resolver:** broker-self

**Effects:** `update-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestBearerDisposition_EveryRoutePatternCovered`
- `pkg/hub:TestBrokerTrajectorySegments_HappyPathAndAuthz`

### Exemptions

- **internal_only:** The broker authenticates with its own HMAC credential and must own the target agent; no user permission applies (scope: broker self access) — waives: `base_permission`

---

## broker.agent.trajectory.segments.commit

**Domain:** broker

**Description:** Verify and commit a prepared Track 2 raw trajectory segment uploaded during broker harvest and write its Hub-authored manifest (behind tokenomics.trajectory_capture)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/brokers/{id}/agents/{agentId}/trajectory/segments:commit` |

**Principals:** `broker`

**Credentials:** `broker_token`

**Bearer:** `non_user`

**Resource Resolver:** broker-self

**Effects:** `update-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestBearerDisposition_EveryRoutePatternCovered`
- `pkg/hub:TestBrokerTrajectorySegments_HappyPathAndAuthz`

### Exemptions

- **internal_only:** The broker authenticates with its own HMAC credential and must own the target agent; no user permission applies (scope: broker self access) — waives: `base_permission`

---

## broker.agent.trajectory.segments.content

**Domain:** broker

**Description:** Upload raw trajectory segment bytes during broker harvest via Hub-proxied no-overwrite PUT with HMAC capability URL and broker HMAC auth (behind tokenomics.trajectory_capture)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | PUT | `/api/v1/brokers/{id}/agents/{agentId}/trajectory/segments/{segmentId}/content` |

**Principals:** `broker`

**Credentials:** `broker_token`

**Bearer:** `non_user`

**Resource Resolver:** broker-self

**Effects:** `update-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestBearerDisposition_EveryRoutePatternCovered`
- `pkg/hub:TestBrokerTrajectorySegments_HappyPathAndAuthz`

### Exemptions

- **internal_only:** The broker authenticates with its own HMAC credential and a Hub-issued HMAC capability URL and must own the target agent; no user permission applies (scope: broker self access) — waives: `base_permission`

---

## broker.agent.trajectory.harvests.create

**Domain:** broker

**Description:** Record a broker post-exit / pre-delete / pre-reset harvest outcome report for an agent owned by the calling broker (behind tokenomics.trajectory_capture)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/brokers/{id}/agents/{agentId}/trajectory/harvests` |

**Principals:** `broker`

**Credentials:** `broker_token`

**Bearer:** `non_user`

**Resource Resolver:** broker-self

**Effects:** `update-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestBearerDisposition_EveryRoutePatternCovered`
- `pkg/hub:TestBrokerTrajectoryHarvests_ReportReplayAndValidation`

### Exemptions

- **internal_only:** The broker authenticates with its own HMAC credential and must own the target agent; no user permission applies (scope: broker self access) — waives: `base_permission`

---

## broker.attachment.redeem

**Domain:** broker

**Description:** Redeem an attachment delivery capability (ptone/scion#4596): the broker the hub issued it to downloads one attachment, once, before it expires, to write it into the recipient agent's home

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/attachment-deliveries/{token}` |

**Principals:** `broker`

**Credentials:** `broker_token`

**Bearer:** `non_user`

**Resource Resolver:** broker-self

**Effects:** `read-one`

**Denial Codes:** `not_found`

### Tests

- `pkg/hub:TestDeliveryRedemption_WrongBrokerRefused`
- `pkg/hub:TestDeliveryRedemption_UniformRefusal`

### Exemptions

- **internal_only:** The broker authenticates with its own HMAC credential and presents a capability the hub signed for that broker and recipient under the attachment read decision; no user permission applies (scope: broker capability redemption) — waives: `base_permission`

---

## broker.app.snapshot.manifest

**Domain:** broker

**Description:** Fetch an immutable Scion Application snapshot manifest and paginated blob download URLs for broker hydration (404 while project.applications or project.template_bundles is off)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/apps/snapshots/{digest}` |

**Principals:** `broker`

**Credentials:** `broker_token`

**Bearer:** `non_user`

**Resource Resolver:** broker-self

**Effects:** `read-one`

**Denial Codes:** `not_found`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestProjectApp_InstallAndGuards_P81`

### Exemptions

- **internal_only:** The runtime broker authenticates with its own HMAC credential to hydrate an immutable content-addressed application snapshot assigned by the hub; no user permission applies (scope: broker snapshot hydration) — waives: `base_permission`

---

## broker.controlchannel.call

**Domain:** broker

**Description:** Carry a call between the hub and a connected broker over the control channel; each call runs under the operation that initiated it

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| broker_call | — | `TunnelRequest:controlchannel` |
| broker_call | — | `OpenStream:controlchannel` |
| broker_call | — | `SendStreamData:brokerconnection` |
| broker_call | — | `ResizeStream:brokerconnection` |
| broker_call | — | `CloseStream:brokerconnection` |
| broker_call | — | `handleResponse:controlchannel` |
| broker_call | — | `handleStreamData:controlchannel` |
| broker_call | — | `handleStreamClose:controlchannel` |
| broker_call | — | `handleEvent:controlchannel` |

**Principals:** `broker`, `system`

**Credentials:** `broker_token`, `system_internal`

**Bearer:** `non_user`

**Resource Resolver:** initiating-operation

**Effects:** `read-one`, `update-resource`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub:TestBearerDisposition_EveryRoutePatternCovered`

### Exemptions

- **internal_only:** Transport between the hub and an authenticated broker; authorization belongs to the initiating operation (scope: control channel transport) — waives: `base_permission`

---

## gcp.identity.create

**Domain:** gcp.identity

**Description:** Create a GCP service account binding

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/gcp-service-accounts` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Base Permission:** `gcp_service_account.create`

**Resource Resolver:** project-from-body

**Effects:** `assign-credential`

### Governance

- **Kind:** issuer_credential
- Service account creation assigns a credential to project scope

### Audit

- **Event Type:** `gcp.identity.create`
- **Context Fields:** actor_id, project_id
- **After Fields:** service_account_email
- **Atomic:** Yes

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`

---

## gcp.identity.delete

**Domain:** gcp.identity

**Description:** Delete a GCP service account binding

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | DELETE | `/api/v1/gcp-service-accounts/{id}` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Base Permission:** `gcp_service_account.delete`

**Resource Resolver:** gcp-service-account-from-url

**Effects:** `delete-resource`

### Audit

- **Event Type:** `gcp.identity.delete`
- **Context Fields:** actor_id
- **Before Fields:** service_account_id
- **Atomic:** Yes

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`

---

## gcp.identity.assign

**Domain:** gcp.identity

**Description:** Assign a GCP service account to an agent

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| internal_dispatch | — | `createAgentInProject:gcp-identity-assign` |
| internal_dispatch | — | `applyAgentUpdate:gcp-identity-assign` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Base Permission:** `gcp_service_account.assign`

**Resource Resolver:** gcp-service-account-from-url

**Effects:** `assign-credential`

### Governance

- **Kind:** issuer_credential
- Assigning a service account to an agent grants the agent access to the service account's identity

### Audit

- **Event Type:** `gcp.identity.assign`
- **Context Fields:** actor_id
- **After Fields:** service_account_id, agent_id
- **Atomic:** Yes

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`

---

## gcp.identity.mint

**Domain:** gcp.identity

**Description:** Mint a GCP access or identity token for the agent's assigned service account

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/agent/gcp-token` |
| http_route | POST | `/api/v1/agent/gcp-identity-token` |

**Principals:** `agent`

**Credentials:** `agent_jwt`

**Bearer:** `non_user`

**Base Permission:** `gcp_service_account.use`

**Resource Resolver:** agent-gcp-service-account

**Effects:** `mint-credential`

### Governance

- **Kind:** issuer_credential
- Agent mints GCP tokens for its assigned service account while the principal recorded as the assignment's source holds gcp_service_account.assign on it (and passes actAs in enforce mode)

### Audit

- **Event Type:** `gcp.identity.mint`
- **Context Fields:** agent_id
- **After Fields:** service_account_email, token_scopes
- **Atomic:** No
- **Non-Atomic Justification:** Token minting calls external GCP API; audit recorded before external call

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`

---

## secret.read

**Domain:** secret

**Description:** Read project or broker secrets (scope=project or runtime_broker). User and hub scope are the session-only operations secret.user.read and secret.hub.read

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/secrets` |
| http_route | GET | `/api/v1/secrets/{key}` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Base Permission:** `project.read`

**Resource Resolver:** project-from-url

**Effects:** `read-secret`

### Audit

- **Event Type:** `secret.read`
- **Context Fields:** actor_id, project_id
- **Atomic:** Yes

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`

---

## secret.write

**Domain:** secret

**Description:** Create, update or delete project or broker secrets (scope=project or runtime_broker). User and hub scope are the session-only operations secret.user.write and secret.hub.write

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | PUT | `/api/v1/secrets/{key}` |
| http_route | DELETE | `/api/v1/secrets/{key}` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Base Permission:** `project.update`

**Resource Resolver:** project-from-url

**Effects:** `create-resource`, `update-resource`, `delete-resource`

### Audit

- **Event Type:** `secret.write`
- **Context Fields:** actor_id, project_id
- **Before Fields:** secret_key
- **Atomic:** Yes

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`

---

## agent.secret.read

**Domain:** agent

**Description:** Read agent-scoped secret metadata (scope=agent&scopeId=<agentID>). Values are never readable by humans; gated on hub.agent_secrets.

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/secrets` |
| http_route | GET | `/api/v1/secrets/{key}` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `agent_record`; boundaries `project`, `hub`)

**Base Permission:** `agent.read`

**Resource Resolver:** agent-from-query

**Effects:** `read-secret`

### Audit

- **Event Type:** `agent.secret.read`
- **Context Fields:** actor_id, agent_id
- **Atomic:** Yes

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`

---

## agent.secret.write

**Domain:** agent

**Description:** Create, update or delete agent-scoped secrets (scope=agent&scopeId=<agentID>). Values are write-only for humans; gated on hub.agent_secrets.

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | PUT | `/api/v1/secrets/{key}` |
| http_route | PATCH | `/api/v1/secrets/{key}` |
| http_route | DELETE | `/api/v1/secrets/{key}` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Bearer:** `admit` (target `agent_record`; boundaries `project`, `hub`)

**Base Permission:** `agent.update`

**Resource Resolver:** agent-from-query

**Effects:** `create-resource`, `update-resource`, `delete-resource`

### Audit

- **Event Type:** `agent.secret.write`
- **Context Fields:** actor_id, agent_id
- **Before Fields:** secret_key
- **Atomic:** Yes

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`

---

## gcp.identity.read

**Domain:** gcp.identity

**Description:** Read GCP service account details or list accounts. A project's list requires project.read on it (members, and agents of that project only); the hub-scoped list requires gcp_service_account.list at hub scope (hub members)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/gcp-service-accounts` |
| http_route | GET | `/api/v1/gcp-service-accounts/{id}` |
| http_route | GET | `/api/v1/projects/{id}/gcp-service-accounts` |
| http_route | GET | `/api/v1/projects/{id}/gcp-service-accounts/{saId}` |
| http_route | GET | `/api/v1/projects/{id}/gcp-service-accounts/{saId}/status` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Base Permission:** `gcp_service_account.read`

**Resource Resolver:** project-from-url

**Effects:** `read-one`, `list-scoped`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`

---

## gcp.identity.verify

**Domain:** gcp.identity

**Description:** Verify a GCP service account's IAM configuration

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/gcp-service-accounts/{id}/verify` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`

**Base Permission:** `gcp_service_account.verify`

**Resource Resolver:** gcp-identity-from-url

**Effects:** `assign-credential`

### Governance

- **Kind:** issuer_credential
- Verification may re-bind IAM credentials

### Audit

- **Event Type:** `gcp.identity.verify`
- **Context Fields:** actor_id, project_id
- **After Fields:** service_account_id, verification_status
- **Atomic:** Yes

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`

---

## env.read

**Domain:** env

**Description:** Read project or broker environment variables (scope=project or runtime_broker). User and hub scope are the session-only operations env.user.read, env.hub.read and env.hub.list

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/env` |
| http_route | GET | `/api/v1/env/{key}` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `scoped_uat`, `agent_jwt`

**Base Permission:** `project.read`

**Resource Resolver:** project-from-url

**Effects:** `read-one`, `list-scoped`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`

---

## env.hub.list

**Domain:** env

**Description:** List hub-level environment variables (scope=hub). Agents may read; for users this is session only (an unscoped admin lists every entry, and a session holder of hub.env_vars.read lists them without secret entries; every user access token is refused)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/env` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `agent_jwt`

**Bearer:** `session_only` (reason `CREDENTIAL_MANAGEMENT`)

**Base Permission:** `hub.env_vars.read`

**Resource Resolver:** hub-scoped

**Effects:** `list-scoped`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestHubEnvSecret_ProjectBoundaryTokenRefused`
- `pkg/hub:TestHubEnvSecret_HubBoundaryTokenWithoutHubMaterialScopeRefused`

---

## env.user.read

**Domain:** env

**Description:** Read the caller's own user-level environment variables (scope=user, the default). A federated caller reads its own (retained prior behaviour)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/env` |
| http_route | GET | `/api/v1/env/{key}` |

**Principals:** `user`

**Credentials:** `session_jwt`, `federated_user`

**Bearer:** `session_only` (reason `CREDENTIAL_MANAGEMENT`)

**Resource Resolver:** self-principal

**Effects:** `read-one`, `list-scoped`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestUserEnvSecret_ProjectBoundaryTokenRefused`
- `pkg/hub:TestUserEnvSecretWrites_SessionAllowedTokenRefused`
- `pkg/hub:TestUserEnvSecretWrites_FederatedUserRefused`
- `pkg/hub:TestUserEnvSecretReads_FederatedOwnScopeAllowed`

### Exemptions

- **authentication_only:** User-level env and secret material is the caller's own record, so no resource permission applies; a session credential is required (scope: caller's own user-level environment variables and secrets) — waives: `base_permission`

---

## env.user.write

**Domain:** env

**Description:** Create, update or delete the caller's own user-level environment variables (scope=user, the default). A federated caller is refused (requireProfileWriter)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | PUT | `/api/v1/env/{key}` |
| http_route | DELETE | `/api/v1/env/{key}` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `CREDENTIAL_MANAGEMENT`)

**Resource Resolver:** self-principal

**Effects:** `create-resource`, `update-resource`, `delete-resource`

### Audit

- **Event Type:** `env.write`
- **Context Fields:** actor_id
- **Before Fields:** env_key
- **Atomic:** Yes

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestUserEnvSecret_ProjectBoundaryTokenRefused`
- `pkg/hub:TestUserEnvSecretWrites_SessionAllowedTokenRefused`
- `pkg/hub:TestUserEnvSecretWrites_FederatedUserRefused`

### Exemptions

- **authentication_only:** User-level env and secret material is the caller's own record, so no resource permission applies; a session credential is required (scope: caller's own user-level environment variables and secrets) — waives: `base_permission`

---

## secret.user.read

**Domain:** secret

**Description:** Read the caller's own user-level secrets (scope=user, the default). A federated caller reads its own (retained prior behaviour)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/secrets` |
| http_route | GET | `/api/v1/secrets/{key}` |

**Principals:** `user`

**Credentials:** `session_jwt`, `federated_user`

**Bearer:** `session_only` (reason `CREDENTIAL_MANAGEMENT`)

**Resource Resolver:** self-principal

**Effects:** `read-secret`

### Audit

- **Event Type:** `secret.read`
- **Context Fields:** actor_id
- **Atomic:** Yes

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestUserEnvSecret_ProjectBoundaryTokenRefused`
- `pkg/hub:TestUserEnvSecretWrites_SessionAllowedTokenRefused`
- `pkg/hub:TestUserEnvSecretWrites_FederatedUserRefused`
- `pkg/hub:TestUserEnvSecretReads_FederatedOwnScopeAllowed`

### Exemptions

- **authentication_only:** User-level env and secret material is the caller's own record, so no resource permission applies; a session credential is required (scope: caller's own user-level environment variables and secrets) — waives: `base_permission`

---

## secret.user.write

**Domain:** secret

**Description:** Create, update or delete the caller's own user-level secrets (scope=user, the default). A federated caller is refused (requireProfileWriter)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | PUT | `/api/v1/secrets/{key}` |
| http_route | PATCH | `/api/v1/secrets/{key}` |
| http_route | DELETE | `/api/v1/secrets/{key}` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `CREDENTIAL_MANAGEMENT`)

**Resource Resolver:** self-principal

**Effects:** `create-resource`, `update-resource`, `delete-resource`

### Audit

- **Event Type:** `secret.write`
- **Context Fields:** actor_id
- **Before Fields:** secret_key
- **Atomic:** Yes

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestUserEnvSecret_ProjectBoundaryTokenRefused`
- `pkg/hub:TestUserEnvSecretWrites_SessionAllowedTokenRefused`
- `pkg/hub:TestUserEnvSecretWrites_FederatedUserRefused`

### Exemptions

- **authentication_only:** User-level env and secret material is the caller's own record, so no resource permission applies; a session credential is required (scope: caller's own user-level environment variables and secrets) — waives: `base_permission`

---

## secret.user.pending.read

**Domain:** secret

**Description:** List the caller's own pending secrets: user-scope secrets written by an agent that wait for the caller's approval, alone or merged with the caller's approved user secrets (includePending=true). Metadata and provenance only, never the value. A federated caller is refused

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/pending-secrets` |
| http_route | GET | `/api/v1/secrets` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `CREDENTIAL_MANAGEMENT`)

**Resource Resolver:** self-principal

**Effects:** `list-scoped`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestPendingSecretsAPI_Refusals`
- `pkg/hub:TestPendingSecretsAPI_ListApproveReject`

### Exemptions

- **authentication_only:** User-level env and secret material is the caller's own record, so no resource permission applies; a session credential is required (scope: caller's own user-level environment variables and secrets) — waives: `base_permission`

---

## secret.user.pending.decide

**Domain:** secret

**Description:** Approve (writing the caller's own user-level secret the agent requested) or reject one of the caller's own pending secrets. Another user's or an expired pending secret is not found. A federated caller is refused (requireProfileWriter)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/pending-secrets/{id}/approve` |
| http_route | POST | `/api/v1/pending-secrets/{id}/reject` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `CREDENTIAL_MANAGEMENT`)

**Resource Resolver:** self-principal

**Effects:** `create-resource`, `update-resource`, `delete-resource`

### Audit

- **Event Type:** `secret.write`
- **Context Fields:** actor_id
- **Before Fields:** secret_key
- **Atomic:** Yes

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestPendingSecretsAPI_Refusals`
- `pkg/hub:TestPendingSecretsAPI_ListApproveReject`

### Exemptions

- **authentication_only:** User-level env and secret material is the caller's own record, so no resource permission applies; a session credential is required (scope: caller's own user-level environment variables and secrets) — waives: `base_permission`

---

## secret.user.pending.reveal

**Domain:** secret

**Description:** Return the held value of one of the caller's own pending secrets, audited (secret_pending_reveal). Another user's or an expired pending secret is not found. Cross-site and non-JSON browser requests are refused. A federated caller is refused (requireProfileWriter)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/pending-secrets/{id}/reveal` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `CREDENTIAL_MANAGEMENT`)

**Resource Resolver:** self-principal

**Effects:** `read-secret`

### Audit

- **Event Type:** `secret.read`
- **Context Fields:** actor_id
- **Atomic:** Yes

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestPendingSecretsAPI_Refusals`
- `pkg/hub:TestPendingSecretsAPI_ListApproveReject`
- `pkg/hub:TestPendingSecretsAPI_Reveal`
- `pkg/hub:TestPendingSecretsAPI_RevealRefusals`
- `pkg/hub:TestPendingSecretsAPI_RevealCrossSiteRefused`
- `pkg/hub:TestPendingSecretsAPI_RevealNoCORSHeaders`
- `pkg/hub:TestPendingSecretsAPI_RevealProxyModeCrossSite`

### Exemptions

- **authentication_only:** User-level env and secret material is the caller's own record, so no resource permission applies; a session credential is required (scope: caller's own user-level environment variables and secrets) — waives: `base_permission`

---

## env.hub.read

**Domain:** env

**Description:** Read one hub-level environment variable (scope=hub). Agents may read; a user must be an unscoped admin

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/env/{key}` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `agent_jwt`

**Bearer:** `session_only` (reason `CREDENTIAL_MANAGEMENT`)

**Resource Resolver:** hub-scoped

**Effects:** `read-one`

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestHubEnvSecret_ProjectBoundaryTokenRefused`
- `pkg/hub:TestHubEnvSecret_HubBoundaryTokenWithoutHubMaterialScopeRefused`
- `pkg/hub:TestHubEnvSecret_SessionAdminAllowed`
- `pkg/hub:TestHubEnvSecret_NonAdminSessionRefused`
- `pkg/hub:TestHubEnvSecret_TestAdminSessionRefused`

### Exemptions

- **hub_admin:** Unscoped local platform admin on a session credential (IsUnscopedLocalPlatformAdmin); no registered permission covers hub-level env and secret material (scope: hub-level environment variables and secrets) — waives: `base_permission`

---

## env.hub.write

**Domain:** env

**Description:** Create, update or delete hub-level environment variables (scope=hub). A user must be an unscoped admin

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | PUT | `/api/v1/env/{key}` |
| http_route | DELETE | `/api/v1/env/{key}` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `CREDENTIAL_MANAGEMENT`)

**Resource Resolver:** hub-scoped

**Effects:** `create-resource`, `update-resource`, `delete-resource`

### Audit

- **Event Type:** `env.write`
- **Context Fields:** actor_id
- **Before Fields:** env_key
- **Atomic:** Yes

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestHubEnvSecret_ProjectBoundaryTokenRefused`
- `pkg/hub:TestHubEnvSecret_HubBoundaryTokenWithoutHubMaterialScopeRefused`
- `pkg/hub:TestHubEnvSecret_SessionAdminAllowed`
- `pkg/hub:TestHubEnvSecret_NonAdminSessionRefused`
- `pkg/hub:TestHubEnvSecret_TestAdminSessionRefused`

### Exemptions

- **hub_admin:** Unscoped local platform admin on a session credential (IsUnscopedLocalPlatformAdmin); no registered permission covers hub-level env and secret material (scope: hub-level environment variables and secrets) — waives: `base_permission`

---

## secret.hub.read

**Domain:** secret

**Description:** Read hub-level secrets (scope=hub). Agents may read; a user must be an unscoped admin

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/secrets` |
| http_route | GET | `/api/v1/secrets/{key}` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `agent_jwt`

**Bearer:** `session_only` (reason `CREDENTIAL_MANAGEMENT`)

**Resource Resolver:** hub-scoped

**Effects:** `read-secret`

### Audit

- **Event Type:** `secret.read`
- **Context Fields:** actor_id
- **Atomic:** Yes

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestHubEnvSecret_ProjectBoundaryTokenRefused`
- `pkg/hub:TestHubEnvSecret_HubBoundaryTokenWithoutHubMaterialScopeRefused`
- `pkg/hub:TestHubEnvSecret_SessionAdminAllowed`
- `pkg/hub:TestHubEnvSecret_NonAdminSessionRefused`
- `pkg/hub:TestHubEnvSecret_TestAdminSessionRefused`

### Exemptions

- **hub_admin:** Unscoped local platform admin on a session credential (IsUnscopedLocalPlatformAdmin); no registered permission covers hub-level env and secret material (scope: hub-level environment variables and secrets) — waives: `base_permission`

---

## secret.hub.write

**Domain:** secret

**Description:** Create, update or delete hub-level secrets (scope=hub). A user must be an unscoped admin

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | PUT | `/api/v1/secrets/{key}` |
| http_route | PATCH | `/api/v1/secrets/{key}` |
| http_route | DELETE | `/api/v1/secrets/{key}` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `CREDENTIAL_MANAGEMENT`)

**Resource Resolver:** hub-scoped

**Effects:** `create-resource`, `update-resource`, `delete-resource`

### Audit

- **Event Type:** `secret.write`
- **Context Fields:** actor_id
- **Before Fields:** secret_key
- **Atomic:** Yes

**Denial Codes:** `forbidden`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestHubEnvSecret_ProjectBoundaryTokenRefused`
- `pkg/hub:TestHubEnvSecret_HubBoundaryTokenWithoutHubMaterialScopeRefused`
- `pkg/hub:TestHubEnvSecret_SessionAdminAllowed`
- `pkg/hub:TestHubEnvSecret_NonAdminSessionRefused`
- `pkg/hub:TestHubEnvSecret_TestAdminSessionRefused`

### Exemptions

- **hub_admin:** Unscoped local platform admin on a session credential (IsUnscopedLocalPlatformAdmin); no registered permission covers hub-level env and secret material (scope: hub-level environment variables and secrets) — waives: `base_permission`

---

## testidentity.create

**Domain:** testidentity

**Description:** Issue a short-lived synthetic member or viewer test identity and one access token for it (no refresh token, no cookie)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/test-identities` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`, `workload_delegation`

**Bearer:** `admit` (target `hub_collection`; boundaries `hub`)

**Base Permission:** `test_identity.issue`

**Resource Resolver:** hub-scoped

**Effects:** `create-resource`, `mint-credential`

### Governance

- **Kind:** issuer_credential
- The role is member or viewer only; live identities are capped per issuer and per hub, and issuance is rate limited per issuer

### Audit

- **Event Type:** `test_identity_issue`
- **Context Fields:** actor_id, credential_id, credential_kind
- **After Fields:** user_id, role, issued_by, purpose, expires_at, token_ttl_seconds, workload_delegation
- **Atomic:** Yes

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestTestIdentity_IssuerAuthorization`

---

## testidentity.list

**Domain:** testidentity

**Description:** List test identities: the caller's own, or every identity for an unscoped platform admin session

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/test-identities` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`, `workload_delegation`

**Bearer:** `admit` (target `hub_collection`; boundaries `hub`)

**Base Permission:** `test_identity.issue`

**Resource Resolver:** hub-scoped

**Effects:** `list-scoped`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestTestIdentity_ListIsolation`

---

## testidentity.token.issue

**Domain:** testidentity

**Description:** Re-issue one access token for a live test identity, for its issuer or an unscoped platform admin session; an admin-kind identity's token is re-issued only through the admin-scope workload delegation that issued it (phase X4b)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/test-identities/{id}/token` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`, `workload_delegation`

**Bearer:** `admit` (target `hub_collection`; boundaries `hub`)

**Base Permission:** `test_identity.issue`

**Resource Resolver:** hub-scoped

**Effects:** `mint-credential`

### Governance

- **Kind:** issuer_credential
- Only the identity's issuer (or an unscoped platform admin session) re-issues a member-tier token, with test_identity.issue; the token never outlives the identity. An admin-kind identity's token (no re-issue for any other caller: 409) is re-issued only through the admin-scope workload delegation that issued it, of the identity's kind, with that kind's issuer checks (its capability, a live super-admin grantor through current bindings), at most the kind's token lifetime and never past the identity's expiry or its creation plus the kind's maximum lifetime; the delegation, the grantor and the identity are re-checked inside the mint transaction, and a test admin audit sink line carries the delegation id. Admin token re-issue is bounded only by the per-delegation test identity rate limiter, not by an admin-specific limit; each re-issue adds a live token (earlier ones stay valid until they expire), and every token ends no later than the identity's kind lifetime

### Audit

- **Event Type:** `test_identity_token_issue`
- **Context Fields:** actor_id, credential_id, credential_kind
- **After Fields:** user_id, role, issued_by, token_ttl_seconds, workload_delegation
- **Atomic:** Yes

**Denial Codes:** `forbidden`, `not_found`, `conflict`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestTestIdentity_TokenReissue`
- `pkg/hub:TestWorkloadAdminCredentials_TokenReissueOwnIdentity`
- `pkg/hub:TestWorkloadAdminCredentials_TokenReissueRefusals`

---

## testidentity.webcode.issue

**Domain:** testidentity

**Description:** Mint a single-use, five-minute web-login code for a live test identity, for its issuer, a workload issuer delegation on the identities it issued (member scope: member-tier identities; admin scope, phase X4b: admin-kind identities of its kind), or an unscoped platform admin session; only on hubs where test identity web sessions are available. Kind test_fixture needs test_identity.issue; an admin kind (test_hub_admin, test_super_admin) only while server.hub.test_identities.admin_web_sessions is on at an admin --test-mode level, and only with the issuer checks of that kind's issuance (its capability, a live super-admin through current bindings, an access token with exactly the kind's scope)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/test-identities/{id}/web-login-code` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`, `workload_delegation`

**Bearer:** `admit` (target `hub_collection`; boundaries `hub`)

**Base Permission:** `test_identity.issue`

**Resource Resolver:** hub-scoped

**Effects:** `mint-credential`

### Governance

- **Kind:** issuer_credential
- Only the identity's issuer (or a workload delegation, for the identities of its tier issued through it, or an unscoped platform admin session) mints a code; for an admin-kind identity the caller also passes that kind's issuer checks, and through an admin-scope delegation the delegation, the grantor and the identity are re-checked inside the mint transaction and a test admin audit sink line carries the delegation id; at most one unredeemed code per identity, redeemable once, never past the identity's expiry (for an admin kind, nor its creation plus the kind's maximum lifetime)

### Audit

- **Event Type:** `test_identity_web_code_issue`
- **Context Fields:** actor_id, credential_id, credential_kind
- **After Fields:** user_id, code_id, code_expires_at, issued_by, workload_delegation
- **Atomic:** Yes

**Denial Codes:** `forbidden`, `not_found`, `conflict`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestTestIdentityWeb_Mint`
- `pkg/hub:TestAdminWebSessions_RefusedWithoutSetting`
- `pkg/hub:TestAdminWebSessions_MintNeedsTheKindsIssuerChecks`
- `pkg/hub:TestWorkloadDelegation_WebLoginCodeForOwnIdentity`
- `pkg/hub:TestWorkloadDelegation_WebLoginCodeRefusedOutsideOwnMemberIdentities`
- `pkg/hub:TestWorkloadDelegation_RevokedAfterAuthMintsNothing`
- `pkg/hub:TestWorkloadAdminCredentials_WebCodeOwnIdentity`
- `pkg/hub:TestWorkloadAdminCredentials_WebCodeRefusals`

---

## testidentity.delete

**Domain:** testidentity

**Description:** Delete a test identity (its role bindings, group memberships and user-scope data go with it), for its issuer, an unscoped platform admin session, or a holder of test_identity.issue and user.delete; refused with 409 while it owns agents or is a project's last owner. With ?purge=true it also removes the agents, schedules, groups and projects stamped as created under the identity (the identity ID is the only input), keeps stamped projects that have another owner or other resources, and reports unstamped agents as unproven; for an admin-kind identity (purged by its issuer or a super-admin) it first removes every grant stamped with its issuance and reports its residue

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | DELETE | `/api/v1/test-identities/{id}` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`, `workload_delegation`

**Bearer:** `admit` (target `hub_collection`; boundaries `hub`)

**Base Permission:** `test_identity.issue`

**Resource Resolver:** hub-scoped

**Effects:** `delete-resource`

### Governance

- **Kind:** issuer_credential
- Only a kind=test_fixture user is deleted; any other user ID answers 404, even for an admin (with ?purge=true: an admin-kind identity too, and the same 200 empty report for any ID the caller may not purge); test identities of every kind are refused as callers

### Audit

- **Event Type:** `test_identity_delete`
- **Context Fields:** actor_id, credential_id, credential_kind
- **Before Fields:** user_id, role, issued_by, purpose, expires_at
- **Atomic:** Yes

**Denial Codes:** `forbidden`, `not_found`, `user_delete_blocked`, `conflict`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestTestIdentity_Delete`

---

## testidentity.cleanup

**Domain:** testidentity

**Description:** Remove the agents, schedules, groups and projects stamped as created under the caller's expired or deleted test identities (and the expired identities themselves), with the purge engine; the hub selects the targets from the provenance stamps, the request names none (no body; ?dryRun=true lists the targets and writes nothing). An issuer reaches its own identities, a workload delegation only the identities issued through it, an unscoped platform admin session every issuer's; a live identity is never touched

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/test-identities/cleanup` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`, `workload_delegation`

**Bearer:** `admit` (target `hub_collection`; boundaries `hub`)

**Base Permission:** `test_identity.issue`

**Resource Resolver:** hub-scoped

**Effects:** `delete-resource`

### Governance

- **Kind:** issuer_credential
- Bounded by the stamp's fixture_issuer_id: the caller's own identities, its own delegation's, or every issuer's for an unscoped platform admin session; each identity is admitted by the purge route's rules; test identities of every kind are refused as callers

### Audit

- **Event Type:** `test_identity_cleanup`
- **Context Fields:** actor_id, credential_id, credential_kind, correlation_id
- **Before Fields:** provenance_basis
- **After Fields:** identities, deleted, not_done, unproven
- **Atomic:** Yes

**Denial Codes:** `forbidden`, `not_found`, `conflict`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestFixtureCleanup_IssuerIsolation`
- `pkg/hub:TestFixtureCleanup_DelegationIsolation`
- `pkg/hub:TestFixtureCleanup_LimitCountsOnlyAdmittedNonLive`
- `pkg/hub:TestFixtureCleanup_AdminKindTargets`
- `pkg/hub:TestFixtureCleanup_DelegationCannotReachAdminKind`
- `pkg/hub:TestFixtureCleanup_AdminScopeDelegationRefused`

---

## testidentity.provenance

**Domain:** testidentity

**Description:** Explain whether the hub recorded one agent, project, schedule or group as created under a test identity of the caller's issuer scope (its own, its own delegation's, or every issuer's for an unscoped platform admin session): proven with the stamp and the identity's state, proven deleted by an in-scope deletion record for a resource that is gone, or unproven with only the reason (a missing resource and another issuer's stamp get the same answer, and no owner or creator data is returned)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/test-identities/provenance` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`, `workload_delegation`

**Bearer:** `admit` (target `hub_collection`; boundaries `hub`)

**Base Permission:** `test_identity.issue`

**Resource Resolver:** hub-scoped

**Effects:** `read-one`

### Governance

- **Kind:** issuer_credential
- Only stamps and deletion records in the caller's issuer scope are proven; unproven, missing and out-of-scope resources are indistinguishable and carry no owner or creator fields; test identities of every kind are refused as callers

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestFixtureProvenance_Route`
- `pkg/hub:TestFixtureProvenance_ScopeAndDeletionRecords`

---

## testidentity.admin.create

**Domain:** testidentity

**Description:** Issue a short-lived test identity holding an expiring hub-admin role (on a hub started with --test-mode=admin or above) or super-admin role (--test-mode=super-admin), and one access token for it (no refresh token, no cookie)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/test-identities/admin` |

**Principals:** `user`

**Credentials:** `session_jwt`, `scoped_uat`, `workload_delegation`

**Bearer:** `admit` (target `hub_collection`; boundaries `hub`)

**Base Permission:** `test_identity.issue_admin`

**Resource Resolver:** hub-scoped

**Effects:** `create-resource`, `grant-authority`, `mint-credential`

### Delegation

- **Kind:** `non_amplification`
- The issued hub-admin or super-admin authority never exceeds the issuer's: the issuer must be a live super-admin through its own current bindings (canIssueTestAdmin), and an access token issuer's frozen ceiling must carry the requested kind's capability. A workload issuer delegation (phase X4) acts for its human grantor within its one admin scope (test_identity:issue_admin or test_identity:issue_super_admin), which must be the requested kind's; inside the issuance transaction the delegation is re-read and the grantor is re-checked as a live human super-admin holding the capability (recheckTestAdminDelegationGrantor). An offline hub-admin delegation (test hub-admin only, behind server.hub.test_identities.offline_admin_delegations at an admin --test-mode level) has no human grantor: the offline gate stands in for the live super-admin check when the request authenticates and again inside the issuance transaction (recheckOfflineAdminDelegationGrantor), so the issued authority never exceeds test hub-admin. The binding expires with the identity

### Governance

- **Kind:** issuer_credential
- The issuer is a human, live super-admin through its own current bindings; an access token issuer presents a hub-boundary token with exactly the requested kind's scope (test_identity:issue_admin or test_identity:issue_super_admin), at most 8 h old, loaded and checked on every issuance. A workload delegation issuer is admitted only with its delegation's admin scope available at the hub's --test-mode level; besides issuance it re-issues tokens for and mints web-login codes for the identities it issued (phase X4b), and nothing else; an offline hub-admin delegation only issues test hub-admins. One live admin-kind identity per issuer, or per workload delegation its admin cap (at most 2 test hub-admins or 1 test super-admin); four per hub of which at most one test super-admin, counted across every issuer, access token and delegation under the issuance lock; issuance is rate limited per issuer or delegation (6/h hub-admin, 2/h super-admin)

### Audit

- **Event Type:** `test_admin_issue`
- **Context Fields:** actor_id, credential_id, credential_kind
- **After Fields:** user_id, kind, role, issued_by, issuer_credential_id, issuance_id, purpose, expires_at, token_ttl_seconds, workload_delegation
- **Atomic:** Yes

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestTestAdmin_IssuanceMatrix`
- `pkg/hub:TestWorkloadAdminDelegation_IssuanceSinkLineAndAudit`

---

## testidentity.admin.revokeall

**Domain:** testidentity

**Description:** Revoke every admin-kind test identity: remove every grant stamped with its issuance, then delete it (or, when the user delete refuses it, suspend it and remove its role bindings), for a human super-admin session

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/test-identities/admin/revoke-all` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `CREDENTIAL_MANAGEMENT`)

**Base Permission:** `test_identity.issue_admin`

**Resource Resolver:** hub-scoped

**Effects:** `delete-resource`, `revoke-authority`

### Governance

- **Kind:** issuer_credential
- Only a human caller holding an active super-admin binding, on an interactive session; only admin-kind rows are touched

### Audit

- **Event Type:** `test_admin_revoke`
- **Context Fields:** actor_id, credential_id, credential_kind
- **Before Fields:** user_id, role, issued_by, purpose, expires_at
- **After Fields:** outcome
- **Atomic:** Yes

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestTestAdmin_RevokeAll`
- `pkg/hub:TestAdminWebSessions_RevokeAllEndsLiveSession`

---

## testidentity.admin.residue

**Domain:** testidentity

**Description:** Read the residue report of an admin-kind test identity, live or purged: the grants and resources stamped with it, and its changes to rows without its stamp, for a human super-admin session

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/test-identities/admin/{id}/residue` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `CREDENTIAL_MANAGEMENT`)

**Base Permission:** `test_identity.issue_admin`

**Resource Resolver:** hub-scoped

**Effects:** `read-one`

### Governance

- **Kind:** issuer_credential
- Only a human caller holding an active super-admin binding, on an interactive session; only admin-kind identities are reported

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestTestAdminA3_ResidueRoute`

---

## testidentity.delegation.create

**Domain:** testidentity

**Description:** Delegate test identity issuance to one pinned workload identity (a subject in the server.hub.test_identities.workload_issuers allowlist) with one scope: test_identity:issue (member and viewer; member cap, lifetime at most 7 days), or on a hub running the admin tier test_identity:issue_admin (admin cap 1-2, at most 8 h) or test_identity:issue_super_admin (admin cap 1, at most 2 h)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/test-identity-delegations` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `CREDENTIAL_MANAGEMENT`)

**Base Permission:** `test_identity.issue`

**Resource Resolver:** hub-scoped

**Effects:** `issue-credential`

### Governance

- **Kind:** issuer_credential
- Only a live human user's interactive session may delegate; the subject must be allow-listed for the scope's tier (max_tier admin for an admin scope). An admin scope is accepted only at its --test-mode level with A2 in place, and only from a live human super-admin's interactive session holding the scope's capability (canIssueTestAdmin). Every mint re-checks the grantor's live bindings, the delegation (including its scope's maximum age from creation) and the allowlist; an admin mint re-checks the grantor inside the issuance transaction

### Audit

- **Event Type:** `test_identity_delegation_create`
- **Context Fields:** actor_id, credential_id, credential_kind
- **After Fields:** delegation_id, grantor, workload_sub, scope, member_cap, admin_cap, label, expires_at
- **Atomic:** Yes

**Denial Codes:** `forbidden`, `not_found`, `validation_error`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestTestIdentityDelegation_CreateAuthorization`
- `pkg/hub:TestWorkloadAdminDelegation_SuperAdminCreateOnlyFromLiveHumanSuperAdminSession`

---

## testidentity.delegation.list

**Domain:** testidentity

**Description:** List test identity issuer delegations: the caller's own, or every delegation for an unscoped platform admin session

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/test-identity-delegations` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `CREDENTIAL_MANAGEMENT`)

**Base Permission:** `test_identity.issue`

**Resource Resolver:** hub-scoped

**Effects:** `list-scoped`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestTestIdentityDelegation_ListAndRevoke`

---

## testidentity.delegation.revoke

**Domain:** testidentity

**Description:** Revoke a test identity issuer delegation, for its grantor or an unscoped platform admin session; the next mint through it is refused

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | DELETE | `/api/v1/test-identity-delegations/{id}` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `CREDENTIAL_MANAGEMENT`)

**Base Permission:** `test_identity.issue`

**Resource Resolver:** hub-scoped

**Effects:** `revoke-authority`

### Governance

- **Kind:** issuer_credential
- Only the grantor or an unscoped platform admin session revokes; any other caller gets 404

### Audit

- **Event Type:** `test_identity_delegation_revoke`
- **Context Fields:** actor_id, credential_id, credential_kind
- **Before Fields:** delegation_id, grantor, workload_sub, scope
- **Atomic:** Yes

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestTestIdentityDelegation_ListAndRevoke`

---

## agent.delegation.create

**Domain:** agent.delegation

**Description:** Issue an agent delegation grant binding one agent the issuer controls to a boundary, a frozen permission ceiling and an expiry

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/agents/{id}/delegations` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `CREDENTIAL_MANAGEMENT`)

**Base Permission:** `agent.delegation.create`

**Resource Resolver:** agent-from-url

**Effects:** `issue-credential`

### Governance

- **Kind:** issuer_credential
- Only the agent's owner or recorded ancestor, admitted to the agent's project, may issue; the ceiling is limited to selectors the issuer may mint and to the hub agent-delegation policy

### Audit

- **Event Type:** `agent_delegation_grant_create`
- **Context Fields:** actor_id, agent_id
- **After Fields:** grant_id, boundary_kind, permissions, expires_at
- **Atomic:** Yes

**Denial Codes:** `forbidden`, `scope_violation`, `credential_not_admitted`, `reserved_identity`, `issuer_not_controller`, `issuer_project_access`, `permission_not_delegable`, `agent_not_found`, `agent_not_eligible`, `agent_reincarnating`, `subdelegation_not_supported`, `grant_limit_reached`, `audit_failed`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestAgentDelegationIssuance_IssuesGrantWithAudit`
- `pkg/hub:TestAgentDelegationIssuance_RefusesNonSessionCredentials`

---

## agent.delegation.exchange

**Domain:** agent.delegation

**Description:** Exchange an agent delegation grant, with the bound agent's own agent token, for a short-lived opaque delegated credential

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/agents/{id}/delegations/{grantId}/exchange` |

**Principals:** `agent`

**Credentials:** `agent_jwt`

**Bearer:** `non_user` (pinned by `TestAgentDelegationExchange_RefusesUATAndSession`)

**Base Permission:** `agent.delegation.exchange`

**Resource Resolver:** agent-from-url

**Effects:** `mint-credential`

### Governance

- **Kind:** issuer_credential
- Only the bound agent, whose agent credential row is live, may exchange; the issuer, grant, agent and policy are re-checked, and the credential never exceeds the grant ceiling, the grant expiry or the agent credential's expiry

### Audit

- **Event Type:** `agent_delegation_credential_issue`
- **Context Fields:** actor_id, grant_id
- **After Fields:** credential_id, permissions, expires_at
- **Atomic:** Yes

**Denial Codes:** `credential_not_admitted`, `agent_credential_invalid`, `grant_not_found`, `grant_agent_changed`, `issuer_not_controller`, `issuer_project_access`, `grant_inactive`, `issuer_invalid`, `permission_not_delegable`, `invalid_audience`, `outside_ceiling`, `audit_failed`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestAgentDelegationExchange_IssuesCredentialWithAudit`
- `pkg/hub:TestAgentDelegationExchange_RefusesUATAndSession`

---

## agent.delegation.revoke

**Domain:** agent.delegation

**Description:** Revoke an agent delegation grant and every credential exchanged from it

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | DELETE | `/api/v1/agents/{id}/delegations/{grantId}` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `agent_jwt`

**Bearer:** `session_only` (reason `CREDENTIAL_MANAGEMENT`)

**Base Permission:** `agent.delegation.revoke`

**Resource Resolver:** agent-from-url

**Effects:** `revoke-authority`

### Governance

- **Kind:** issuer_credential
- Per grant: the issuer; the bound agent with its own agent token (its credential row live and unexpired, the path agent its subject); the agent's current owner; holders of the operation's permission on the hub (hub admins), for any grant; holders of it on project P (project owners and admins), for project(P)-bounded grants only. A dev session counts only as hub authority. Delegated credentials and user access tokens are refused

### Audit

- **Event Type:** `agent_delegation_grant_revoke`
- **Context Fields:** actor_id, grant_id
- **Before Fields:** grant_id, revoke_reason, revoked_credential_ids
- **Atomic:** Yes

**Denial Codes:** `forbidden`, `credential_not_admitted`, `agent_credential_invalid`, `grant_not_found`, `audit_failed`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestAgentDelegationRevoke_CascadesWithOneAuditRow`
- `pkg/hub:TestAgentDelegationManagement_ControlAuthority`

---

## agent.delegation.credential.revoke

**Domain:** agent.delegation

**Description:** Revoke one delegated credential exchanged from an agent delegation grant

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | DELETE | `/api/v1/agents/{id}/delegations/{grantId}/credentials/{credentialId}` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `agent_jwt`

**Bearer:** `session_only` (reason `CREDENTIAL_MANAGEMENT`)

**Base Permission:** `agent.delegation.credential.revoke`

**Resource Resolver:** agent-from-url

**Effects:** `revoke-authority`

### Governance

- **Kind:** issuer_credential
- Per grant: the issuer; the bound agent with its own agent token (its credential row live and unexpired, the path agent its subject); the agent's current owner; holders of the operation's permission on the hub (hub admins), for any grant; holders of it on project P (project owners and admins), for project(P)-bounded grants only. A dev session counts only as hub authority. Delegated credentials and user access tokens are refused

### Audit

- **Event Type:** `agent_delegation_credential_revoke`
- **Context Fields:** actor_id, grant_id
- **Before Fields:** credential_id, grant_id, revoke_reason
- **Atomic:** Yes

**Denial Codes:** `forbidden`, `credential_not_admitted`, `agent_credential_invalid`, `grant_not_found`, `not_found`, `audit_failed`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestAgentDelegationCredentialRevoke_RevokesOneWithAudit`
- `pkg/hub:TestAgentDelegationManagement_ControlAuthority`

---

## agent.delegation.list

**Domain:** agent.delegation

**Description:** List agent delegation grants: those bound to one agent, or those the caller issued; grants outside the caller's authority are left out

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/agents/{id}/delegations` |
| http_route | GET | `/api/v1/users/me/delegations` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `agent_jwt`

**Bearer:** `session_only` (reason `CREDENTIAL_MANAGEMENT`)

**Base Permission:** `agent.delegation.list`

**Resource Resolver:** agent-from-url

**Effects:** `list-scoped`

### Governance

- **Kind:** issuer_credential
- Per grant: the issuer; the bound agent with its own agent token (its credential row live and unexpired, the path agent its subject); the agent's current owner; holders of the operation's permission on the hub (hub admins), for any grant; holders of it on project P (project owners and admins), for project(P)-bounded grants only. A dev session counts only as hub authority. Delegated credentials and user access tokens are refused. The caller's own issued grants on /users/me/delegations, session only

**Denial Codes:** `forbidden`, `credential_not_admitted`, `agent_credential_invalid`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestAgentDelegationList_LeavesOutGrantsOutsideAuthority`
- `pkg/hub:TestAgentDelegationManagement_NoSecretFieldsInResponses`

---

## agent.delegation.read

**Domain:** agent.delegation

**Description:** Read one agent delegation grant; a grant outside the caller's authority answers as missing

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/agents/{id}/delegations/{grantId}` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `agent_jwt`

**Bearer:** `session_only` (reason `CREDENTIAL_MANAGEMENT`)

**Base Permission:** `agent.delegation.read`

**Resource Resolver:** agent-from-url

**Effects:** `read-one`

### Governance

- **Kind:** issuer_credential
- Per grant: the issuer; the bound agent with its own agent token (its credential row live and unexpired, the path agent its subject); the agent's current owner; holders of the operation's permission on the hub (hub admins), for any grant; holders of it on project P (project owners and admins), for project(P)-bounded grants only. A dev session counts only as hub authority. Delegated credentials and user access tokens are refused

**Denial Codes:** `forbidden`, `credential_not_admitted`, `agent_credential_invalid`, `grant_not_found`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestAgentDelegationManagement_ControlAuthority`
- `pkg/hub:TestAgentDelegationManagement_NoSecretFieldsInResponses`

---

## agent.delegation.revokeall

**Domain:** agent.delegation

**Description:** Revoke every unrevoked agent delegation grant the caller issued, or every one bound to an agent, with the credentials exchanged from them; grants outside the caller's authority are skipped and reported

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/users/me/delegations/revoke-all` |
| http_route | POST | `/api/v1/agents/{id}/delegations/revoke-all` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `CREDENTIAL_MANAGEMENT`)

**Base Permission:** `agent.delegation.revoke_all`

**Resource Resolver:** agent-from-url

**Effects:** `revoke-authority`

### Governance

- **Kind:** issuer_credential
- Session only. On /users/me/delegations/revoke-all, the caller's own issued grants. On /agents/{id}/delegations/revoke-all, per grant: the issuer; the agent's current owner; holders of agent.delegation.revoke_all on the hub (hub admins), for any grant; holders of it on project P, for project(P)-bounded grants only. A dev session counts only as hub authority. Grants outside the caller's authority are skipped and reported, never revoked. Delegated credentials, agent tokens and user access tokens are refused

### Audit

- **Event Type:** `agent_delegation_grant_revoke`
- **Context Fields:** actor_id, grant_id
- **Before Fields:** grant_id, revoke_reason, revoked_credential_ids
- **Atomic:** Yes

**Denial Codes:** `forbidden`, `credential_not_admitted`, `audit_failed`

### Tests

- `pkg/hub/authzop:TestCatalogValidation`
- `pkg/hub:TestAgentDelegationRevokeAll_CallerGrants`
- `pkg/hub:TestAgentDelegationRevokeAll_AgentGrantsSkipsOutsideAuthority`

---

## voice.session.connect

**Domain:** voice

**Description:** Connect to the shared Hub Voice Mode WebSocket endpoint for interactive human voice sessions (v1 voiceproto). Enforces human-only session authentication, strict same-origin browser upgrade checks, per-user session ownership, and live standing/experiment rechecks; returns 404 before upgrade while hub.voice_mode is off

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| websocket | GET | `/api/v1/voice/ws` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `INTERACTIVE_STATE`)

**Resource Resolver:** self-principal

**Effects:** `read-one`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub/voice:TestVoiceWS_PrincipalAdmission`

### Exemptions

- **authentication_only:** Voice Mode connects an interactive human caller to their own user-bound in-memory voice session; no project or agent permission applies at WebSocket connect time (scope: caller's own interactive voice session) — waives: `base_permission`

---

## voice.catalog.read

**Domain:** voice

**Description:** Read sanitized preset voice options and effective voice resolution for the authenticated interactive human user; returns 404 while hub.voice_mode is off

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/voice/voices` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `INTERACTIVE_STATE`)

**Resource Resolver:** self-principal

**Effects:** `read-one`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestUserVoiceCatalog_AuthorizationAndSanitization`

### Exemptions

- **authentication_only:** Voice Mode preset catalog returns non-secret provider voice options and the caller's own effective voice resolution for their interactive human session; no project or agent permission applies (scope: caller's own interactive voice preferences) — waives: `base_permission`

---

## voice.proactive.read

**Domain:** voice

**Description:** Read the authenticated interactive human user's proactive update preferences, per-browser-profile device permissions, or authorized proactive updates feed; returns 404 while hub.voice_mode is off

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/voice/proactive/preferences` |
| http_route | GET | `/api/v1/voice/proactive/devices/{installationId}` |
| http_route | GET | `/api/v1/voice/updates` |
| http_route | GET | `/api/v1/voice/source-ref/{liveMessageId}` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `INTERACTIVE_STATE`)

**Resource Resolver:** self-principal

**Effects:** `read-one`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestVoiceProactive_FirstProofAndHTTPContract`

### Exemptions

- **authentication_only:** Proactive update preferences, device permissions, and the live-reverified update feed are scoped to the authenticated interactive human caller's own voice session (scope: caller's own interactive voice proactive settings and updates) — waives: `base_permission`

---

## voice.proactive.write

**Domain:** voice

**Description:** Update the authenticated interactive human user's proactive update preferences, per-browser-profile device permissions, or apply an item triage action with optimistic-concurrency revisioning; returns 404 while hub.voice_mode is off

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | PUT | `/api/v1/voice/proactive/preferences` |
| http_route | PUT | `/api/v1/voice/proactive/devices/{installationId}` |
| http_route | POST | `/api/v1/voice/updates/{id}/action` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `INTERACTIVE_STATE`)

**Resource Resolver:** self-principal

**Effects:** `update-resource`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestVoiceProactive_FirstProofAndHTTPContract`

### Exemptions

- **authentication_only:** Proactive update preference mutations, device permission mutations, and item triage actions apply only to the authenticated interactive human caller's own voice state with live source re-verification (scope: caller's own interactive voice proactive settings and updates) — waives: `base_permission`

---

## voice.memory.list

**Domain:** voice

**Description:** List the authenticated human caller's non-expired personal Voice Mode memories and pause/version state with live project/agent authorization projection; returns 404 while hub.voice_mode is off

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/voice/memory` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `INTERACTIVE_STATE`)

**Resource Resolver:** self-principal

**Effects:** `list-scoped`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestVoiceMemory_EndToEndAndSecurityInvariants`

### Exemptions

- **authentication_only:** Voice Mode personal memory is strictly owner-scoped to the authenticated human user; project and agent references are live-authorized per entry on read (scope: caller's own interactive voice memory) — waives: `base_permission`

---

## voice.memory.create

**Domain:** voice

**Description:** Create (or atomically replace at the 20-entry limit) a personal Voice Mode memory entry for the authenticated human caller, enforcing secret/approval validation, live project/agent read authorization, and proposal-bound source derivation; returns 404 while hub.voice_mode is off

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/voice/memory` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `INTERACTIVE_STATE`)

**Resource Resolver:** self-principal

**Effects:** `create-resource`

### Audit

- **Event Type:** `voice.memory.create`
- **Context Fields:** actor_id, target_id
- **After Fields:** scope, kind, revision, memory_version
- **Atomic:** Yes

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestVoiceMemory_EndToEndAndSecurityInvariants`

### Exemptions

- **authentication_only:** Voice Mode personal memory is strictly owner-scoped to the authenticated human user; project and agent references are live-authorized on write (scope: caller's own interactive voice memory) — waives: `base_permission`

---

## voice.memory.update

**Domain:** voice

**Description:** Update one of the authenticated human caller's personal Voice Mode memory entries with optimistic concurrency (expected_revision) and live project/agent read authorization; returns 404 while hub.voice_mode is off

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | PATCH | `/api/v1/voice/memory/{id}` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `INTERACTIVE_STATE`)

**Resource Resolver:** self-principal

**Effects:** `update-resource`

### Audit

- **Event Type:** `voice.memory.update`
- **Context Fields:** actor_id, target_id
- **Before Fields:** scope, kind, revision
- **After Fields:** scope, kind, revision, memory_version
- **Atomic:** Yes

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestVoiceMemory_EndToEndAndSecurityInvariants`

### Exemptions

- **authentication_only:** Voice Mode personal memory is strictly owner-scoped to the authenticated human user; project and agent references are live-authorized on update (scope: caller's own interactive voice memory) — waives: `base_permission`

---

## voice.memory.delete

**Domain:** voice

**Description:** Forget one of the authenticated human caller's personal Voice Mode memory entries; returns 404 while hub.voice_mode is off

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | DELETE | `/api/v1/voice/memory/{id}` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `INTERACTIVE_STATE`)

**Resource Resolver:** self-principal

**Effects:** `delete-resource`

### Audit

- **Event Type:** `voice.memory.delete`
- **Context Fields:** actor_id, target_id
- **Before Fields:** scope, kind, revision
- **After Fields:** memory_version
- **Atomic:** Yes

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestVoiceMemory_EndToEndAndSecurityInvariants`

### Exemptions

- **authentication_only:** Voice Mode personal memory is strictly owner-scoped to the authenticated human user (scope: caller's own interactive voice memory) — waives: `base_permission`

---

## voice.memory.clear

**Domain:** voice

**Description:** Clear all personal Voice Mode memory entries owned by the authenticated human caller; returns 404 while hub.voice_mode is off

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/voice/memory/clear` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `INTERACTIVE_STATE`)

**Resource Resolver:** self-principal

**Effects:** `delete-resource`

### Audit

- **Event Type:** `voice.memory.delete`
- **Context Fields:** actor_id, target_id
- **Before Fields:** scope, kind, revision
- **After Fields:** memory_version
- **Atomic:** Yes

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestVoiceMemory_EndToEndAndSecurityInvariants`

### Exemptions

- **authentication_only:** Voice Mode personal memory is strictly owner-scoped to the authenticated human user (scope: caller's own interactive voice memory) — waives: `base_permission`

---

## voice.memory.pause

**Domain:** voice

**Description:** Pause or resume personal Voice Mode memory for the authenticated human caller; returns 404 while hub.voice_mode is off

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | PUT | `/api/v1/voice/memory/pause` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `INTERACTIVE_STATE`)

**Resource Resolver:** self-principal

**Effects:** `update-resource`

### Audit

- **Event Type:** `voice.memory.update`
- **Context Fields:** actor_id, target_id
- **Before Fields:** scope, kind, revision
- **After Fields:** scope, kind, revision, memory_version
- **Atomic:** Yes

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestVoiceMemory_EndToEndAndSecurityInvariants`

### Exemptions

- **authentication_only:** Voice Mode personal memory is strictly owner-scoped to the authenticated human user (scope: caller's own interactive voice memory) — waives: `base_permission`

---

## voice.continuity.read

**Domain:** voice

**Description:** Read owner-scoped Voice Mode continuity status (reconciled unresolved send intents, playback lease state, and replay-offered reply IDs) for the authenticated interactive human user; returns 404 while hub.voice_mode is off

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/voice/continuity` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `INTERACTIVE_STATE`)

**Resource Resolver:** self-principal

**Effects:** `read-one`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestVoiceContinuityHTTP_AuthorizationAndIsolation`

### Exemptions

- **authentication_only:** Voice continuity status returns the caller's own reconciled voice send intents, playback lease status, and replay-offered reply IDs for their interactive human session; no project or agent permission applies (scope: caller's own interactive voice continuity state) — waives: `base_permission`

---

## voice.debugtranscript.status

**Domain:** voice

**Description:** Read the authenticated human caller's own latest Voice Mode debug transcript capture status; returns 404 while hub.voice_mode or hub.voice_debug_transcript is off

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/voice/debug-transcripts/status` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `INTERACTIVE_STATE`)

**Resource Resolver:** self-principal

**Effects:** `read-one`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestVoiceDebugTranscriptHTTP_OwnerOnlyLifecycle`

### Exemptions

- **authentication_only:** Voice debug transcripts are strictly owner-scoped to the authenticated human user, held in bounded Hub memory only, and have no administrative or cross-user access path (scope: caller's own voice debug transcript capture) — waives: `base_permission`, `audit_obligation`

---

## voice.debugtranscript.start

**Domain:** voice

**Description:** Start an explicit, bounded, in-memory Voice Mode debug transcript capture for the authenticated human caller; returns 404 while hub.voice_mode or hub.voice_debug_transcript is off

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/voice/debug-transcripts/start` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `INTERACTIVE_STATE`)

**Resource Resolver:** self-principal

**Effects:** `create-resource`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestVoiceDebugTranscriptHTTP_OwnerOnlyLifecycle`

### Exemptions

- **authentication_only:** Voice debug transcripts are strictly owner-scoped to the authenticated human user, held in bounded Hub memory only, and have no administrative or cross-user access path (scope: caller's own voice debug transcript capture) — waives: `base_permission`, `audit_obligation`

---

## voice.debugtranscript.stop

**Domain:** voice

**Description:** Stop the authenticated human caller's own active Voice Mode debug transcript capture; returns 404 while hub.voice_mode or hub.voice_debug_transcript is off

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/voice/debug-transcripts/stop` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `INTERACTIVE_STATE`)

**Resource Resolver:** self-principal

**Effects:** `update-resource`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestVoiceDebugTranscriptHTTP_OwnerOnlyLifecycle`

### Exemptions

- **authentication_only:** Voice debug transcripts are strictly owner-scoped to the authenticated human user, held in bounded Hub memory only, and have no administrative or cross-user access path (scope: caller's own voice debug transcript capture) — waives: `base_permission`, `audit_obligation`

---

## voice.debugtranscript.entries

**Domain:** voice

**Description:** List the authenticated human caller's own captured Voice Mode debug transcript entries (no admin or cross-user read path); returns 404 while hub.voice_mode or hub.voice_debug_transcript is off

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/voice/debug-transcripts/entries` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `INTERACTIVE_STATE`)

**Resource Resolver:** self-principal

**Effects:** `list-scoped`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestVoiceDebugTranscriptHTTP_OwnerOnlyLifecycle`

### Exemptions

- **authentication_only:** Voice debug transcripts are strictly owner-scoped to the authenticated human user, held in bounded Hub memory only, and have no administrative or cross-user access path (scope: caller's own voice debug transcript capture) — waives: `base_permission`, `audit_obligation`

---

## voice.debugtranscript.export

**Domain:** voice

**Description:** Explicitly export selected entries of the authenticated human caller's own Voice Mode debug transcript with optional field redaction; returns 404 while hub.voice_mode or hub.voice_debug_transcript is off

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/voice/debug-transcripts/export` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `INTERACTIVE_STATE`)

**Resource Resolver:** self-principal

**Effects:** `read-one`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestVoiceDebugTranscriptHTTP_OwnerOnlyLifecycle`

### Exemptions

- **authentication_only:** Voice debug transcripts are strictly owner-scoped to the authenticated human user, held in bounded Hub memory only, and have no administrative or cross-user access path (scope: caller's own voice debug transcript capture) — waives: `base_permission`, `audit_obligation`

---

## voice.debugtranscript.deletesession

**Domain:** voice

**Description:** Delete one of the authenticated human caller's own Voice Mode debug transcript capture sessions; returns 404 while hub.voice_mode or hub.voice_debug_transcript is off

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | DELETE | `/api/v1/voice/debug-transcripts/sessions/{id}` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `INTERACTIVE_STATE`)

**Resource Resolver:** self-principal

**Effects:** `delete-resource`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestVoiceDebugTranscriptHTTP_OwnerOnlyLifecycle`

### Exemptions

- **authentication_only:** Voice debug transcripts are strictly owner-scoped to the authenticated human user, held in bounded Hub memory only, and have no administrative or cross-user access path (scope: caller's own voice debug transcript capture) — waives: `base_permission`, `audit_obligation`

---

## voice.debugtranscript.deleteall

**Domain:** voice

**Description:** Delete every Voice Mode debug transcript capture session of the authenticated human caller; returns 404 while hub.voice_mode or hub.voice_debug_transcript is off

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | DELETE | `/api/v1/voice/debug-transcripts` |

**Principals:** `user`

**Credentials:** `session_jwt`

**Bearer:** `session_only` (reason `INTERACTIVE_STATE`)

**Resource Resolver:** self-principal

**Effects:** `delete-resource`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub:TestVoiceDebugTranscriptHTTP_OwnerOnlyLifecycle`

### Exemptions

- **authentication_only:** Voice debug transcripts are strictly owner-scoped to the authenticated human user, held in bounded Hub memory only, and have no administrative or cross-user access path (scope: caller's own voice debug transcript capture) — waives: `base_permission`, `audit_obligation`

---

## desktop.list

**Domain:** desktop

**Description:** List the live desktops of a project with sanitized control state and participants. Needs project read access. 404 while the hub.desktops experiment is off; 403 when the project is not opted in (label scion.dev/desktops)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/projects/{id}/desktops` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `agent_jwt`

**Bearer:** `session_only` (reason `INTERACTIVE_STATE`)

**Base Permission:** `project.read`

**Resource Resolver:** project-from-url

**Effects:** `list-scoped`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub/desktops:TestComponent_ExperimentGating_AndSeparateProjectEligibility`

---

## desktop.create

**Domain:** desktop

**Description:** Create a desktop on an eligible broker for a project, recording the caller as its owner participant. Needs project update access. 404 while the hub.desktops experiment is off; 403 when the project is not opted in (label scion.dev/desktops)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/projects/{id}/desktops` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `agent_jwt`

**Bearer:** `session_only` (reason `INTERACTIVE_STATE`)

**Base Permission:** `project.update`

**Resource Resolver:** project-from-url

**Effects:** `create-resource`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub/desktops:TestComponent_BrokerEligibility_AgentOnlyRejected_DesktopOnlyZeroAgentsAdmitted`
- `pkg/hub/desktops:TestComponent_CreateDesktop_AtomicIntentFailureLeavesNoSideEffects`

### Exemptions

- **authentication_only:** The desktops handler records no audit event for this mutation; the desktop and participant rows carry created_by_id, timestamps and soft-delete state (scope: Project Desktops handler mutation) — waives: `audit_obligation`

---

## desktop.read

**Domain:** desktop

**Description:** Read one desktop with sanitized control state and participants. Needs project read access; a deleted desktop is 404. 404 while the hub.desktops experiment is off; 403 when the project is not opted in (label scion.dev/desktops)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/desktops/{id}` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `agent_jwt`

**Bearer:** `session_only` (reason `INTERACTIVE_STATE`)

**Base Permission:** `project.read`

**Resource Resolver:** desktop-project

**Effects:** `read-one`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub/desktops:TestComponent_ProjectAccessEnforcementAndServerDerivedGrantSource`

---

## desktop.delete

**Domain:** desktop

**Description:** Delete a desktop and release its broker allocation. Needs project update access and the desktop owner role or hub admin. Still allowed when the experiment or project opt-in was turned off, so live allocations are never stranded; repeat deletes are idempotent

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | DELETE | `/api/v1/desktops/{id}` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `agent_jwt`

**Bearer:** `session_only` (reason `INTERACTIVE_STATE`)

**Base Permission:** `project.update`

**Resource Resolver:** desktop-project

**Effects:** `delete-resource`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub/desktops:TestComponent_ParticipantsControlHandoff_AndIdempotentDelete`
- `pkg/hub/desktops:TestComponent_RecoverableDelete_BrokerUnreachableThenRecovered`

### Exemptions

- **authentication_only:** The desktops handler records no audit event for this mutation; the desktop and participant rows carry created_by_id, timestamps and soft-delete state (scope: Project Desktops handler mutation) — waives: `audit_obligation`

---

## desktop.participant.add

**Domain:** desktop

**Description:** Add or update a participant (human or agent principal, role owner, operator or viewer) on a desktop. Needs project update access and the desktop owner role or hub admin; a deleted desktop is 410. 404 while the hub.desktops experiment is off; 403 when the project is not opted in (label scion.dev/desktops)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/desktops/{id}/participants` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `agent_jwt`

**Bearer:** `session_only` (reason `INTERACTIVE_STATE`)

**Base Permission:** `project.update`

**Resource Resolver:** desktop-project

**Effects:** `create-resource`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub/desktops:TestComponent_ParticipantsControlHandoff_AndIdempotentDelete`
- `pkg/hub/desktops:TestComponent_ProjectAccessEnforcementAndServerDerivedGrantSource`

### Exemptions

- **authentication_only:** The desktops handler records no audit event for this mutation; the desktop and participant rows carry created_by_id, timestamps and soft-delete state (scope: Project Desktops handler mutation) — waives: `audit_obligation`

---

## desktop.participant.remove

**Domain:** desktop

**Description:** Remove a participant from a desktop. Needs project update access and the desktop owner role or hub admin; a deleted desktop is 410. 404 while the hub.desktops experiment is off; 403 when the project is not opted in (label scion.dev/desktops)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | DELETE | `/api/v1/desktops/{id}/participants/{principalId}` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `agent_jwt`

**Bearer:** `session_only` (reason `INTERACTIVE_STATE`)

**Base Permission:** `project.update`

**Resource Resolver:** desktop-project

**Effects:** `delete-resource`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub/desktops:TestComponent_ParticipantsControlHandoff_AndIdempotentDelete`

### Exemptions

- **authentication_only:** The desktops handler records no audit event for this mutation; the desktop and participant rows carry created_by_id, timestamps and soft-delete state (scope: Project Desktops handler mutation) — waives: `audit_obligation`

---

## desktop.control.recipients

**Domain:** desktop

**Description:** List live eligible human Owner and Operator viewer tabs that the current active driver may pass control to, excluding the sending tab. Uncached (Cache-Control: no-store); needs project read access and active driver authority on a non-watch-only desktop; a deleted desktop is 410. 404 while the hub.desktops experiment is off; 403 when the project is not opted in (label scion.dev/desktops)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | GET | `/api/v1/desktops/{id}/control/recipients` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `agent_jwt`

**Bearer:** `session_only` (reason `INTERACTIVE_STATE`)

**Base Permission:** `project.read`

**Resource Resolver:** desktop-project

**Effects:** `list-scoped`

**Denial Codes:** `forbidden`, `not_found`, `conflict`

### Tests

- `pkg/hub/desktops:TestComponent_PassRecipients_TabLabelsAndHandoffRevalidation`

---

## desktop.control.move

**Domain:** desktop

**Description:** Move Control Here: the current human active driver moves control to another live viewer tab of the same authenticated human. Explicit intent only (no automatic move on open, focus or reconnect); bound to allocation, session generation, control generation and exact from/to connections; the target must be a continuous eligible participant on a non-watch-only desktop; never falls back to Take or to a sibling tab; a deleted desktop is 410. 404 while the hub.desktops experiment is off; 403 when the project is not opted in (label scion.dev/desktops)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/desktops/{id}/control/move` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `agent_jwt`

**Bearer:** `session_only` (reason `INTERACTIVE_STATE`)

**Base Permission:** `project.read`

**Resource Resolver:** desktop-project

**Effects:** `update-resource`

**Denial Codes:** `forbidden`, `not_found`, `conflict`

### Tests

- `pkg/hub/desktops:TestComponent_MoveControlHere_SameHumanExplicitMove`
- `pkg/hub/desktops:TestComponent_MoveControlHere_WatchOnlyRejected`

---

## desktop.control.request

**Domain:** desktop

**Description:** Ask for Control queue: an eligible observing human Owner or Operator tab asks the current human driver for control (POST), the requester cancels (DELETE) or the driver declines (POST decline). Requests are bound to the requester's exact connection and the current allocation and generations, are surfaced in the desktop status with sanitized names, never time out into a takeover, and drop on disconnect, demotion, authority loss or any driver or generation change; a deleted desktop is 410. 404 while the hub.desktops experiment is off; 403 when the project is not opted in (label scion.dev/desktops)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/desktops/{id}/control/requests` |
| http_route | DELETE | `/api/v1/desktops/{id}/control/requests/{requestId}` |
| http_route | POST | `/api/v1/desktops/{id}/control/requests/{requestId}/decline` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `agent_jwt`

**Bearer:** `session_only` (reason `INTERACTIVE_STATE`)

**Base Permission:** `project.read`

**Resource Resolver:** desktop-project

**Effects:** `update-resource`

**Denial Codes:** `forbidden`, `not_found`, `conflict`

### Tests

- `pkg/hub/desktops:TestComponent_ControlRequests_QueueLifecycleAndStalePass`

---

## desktop.control

**Domain:** desktop

**Description:** Take, pass, pause, confirm the target of, or acknowledge observation of desktop control (the active operator and generation). Needs project read access; the handler then applies the participant role matrix and generation checks, and a deleted desktop is 410. 404 while the hub.desktops experiment is off; 403 when the project is not opted in (label scion.dev/desktops)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| http_route | POST | `/api/v1/desktops/{id}/control/take` |
| http_route | POST | `/api/v1/desktops/{id}/control/pass` |
| http_route | POST | `/api/v1/desktops/{id}/control/pause` |
| http_route | POST | `/api/v1/desktops/{id}/control/confirm-target` |
| http_route | POST | `/api/v1/desktops/{id}/control/ack-observation` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `agent_jwt`

**Bearer:** `session_only` (reason `INTERACTIVE_STATE`)

**Base Permission:** `project.read`

**Resource Resolver:** desktop-project

**Effects:** `update-resource`

**Denial Codes:** `forbidden`, `not_found`, `conflict`

### Tests

- `pkg/hub/desktops:TestComponent_ControlAuthorization_ActionMatrixAndConcurrentTakeWithoutExpectedGen`
- `pkg/hub/desktops:TestComponent_HTTPAckObservation_StaleAndWrongConnectionRejected`

---

## desktop.stream

**Domain:** desktop

**Description:** Open the desktop frame and input WebSocket stream. Needs project read access and a desktop participant row, rechecked right before the viewer registers; a deleted desktop is 410. 404 while the hub.desktops experiment is off; 403 when the project is not opted in (label scion.dev/desktops)

### Entry Points

| Kind | Method | Pattern |
|------|--------|---------|
| websocket | GET | `/api/v1/desktops/{id}/stream` |

**Principals:** `user`, `agent`

**Credentials:** `session_jwt`, `agent_jwt`

**Bearer:** `session_only` (reason `INTERACTIVE_STATE`)

**Base Permission:** `project.read`

**Resource Resolver:** desktop-project

**Effects:** `read-one`

**Denial Codes:** `forbidden`, `not_found`

### Tests

- `pkg/hub/desktops:TestComponent_ProjectAccessEnforcementAndServerDerivedGrantSource`

---

