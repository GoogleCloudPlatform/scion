// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package hub

import (
	"go/ast"
)

// effectCallSiteClassifications is the authoritative classification map.
// Every production call site of the four external-effect primitives must
// appear here. "guarded" means messaging/dispatch authorization occurs
// before the call; "exempt" means the call is intentionally unguarded
// with a documented reason.
var effectCallSiteClassifications = []effectCallSiteEntry{
	// ---- dispatchWithBrokerRetry ----

	// broker_routing.go: dispatchMarkedAgentMessage is the single choke point
	// calling MarkAgentDelivery and DispatchAgentMessage; dispatchWithBrokerRetry
	// wraps it with transient broker retries. Both are primitives, not call sites.
	{file: "broker_routing.go", function: "dispatchMarkedAgentMessage", symbol: "DispatchAgentMessage",
		class: "exempt", reason: "primitive wrapper: single message-dispatch choke point calling MarkAgentDelivery then DispatchAgentMessage"},
	{file: "broker_routing.go", function: "dispatchWithBrokerRetry", symbol: "dispatchMarkedAgentMessage",
		class: "exempt", reason: "primitive wrapper: the retry loop implementation itself"},

	// handlers_agent_messaging.go: handleAgentMessage — guarded by routers
	// at handlers_agents_core.go:2700 and handlers_projects_core.go:2529.
	{file: "handlers_agent_messaging.go", function: "handleAgentMessage", symbol: "dispatchWithBrokerRetry",
		class: "guarded", reason: "authorizeAgentMessage called in both routers before this handler"},

	// agent_dm_operation.go: ExecuteAgentDM — the shared agent DM operation
	// (#1688). Authorization is the first admission check inside the operation
	// (authorizeAgentMessage called before any side effects).
	{file: "agent_dm_operation.go", function: "ExecuteAgentDM", symbol: "dispatchWithBrokerRetry",
		class: "guarded", reason: "authorizeAgentMessage called inside ExecuteAgentDM before persistence/dispatch/observer (#1688)"},

	// agent_dm_operation.go: agentDMAutoWakeItem — the dispatch of a mention
	// queued behind a background auto-wake (ptone/scion#7826). It is built
	// only inside ExecuteAgentDM, after authorizeAgentMessage admitted the
	// send and the row was persisted.
	{file: "agent_dm_operation.go", function: "agentDMAutoWakeItem", symbol: "dispatchWithBrokerRetry",
		class: "guarded", reason: "built only inside ExecuteAgentDM after authorizeAgentMessage admitted the send (ptone/scion#7826)"},

	// auto_wake.go: chatSecondaryAutoWakeItemWithLog — the dispatch of a
	// mention secondary's copy queued behind a background auto-wake. It is
	// built only in sendAgentRouted's secondary loop and processMentions,
	// after each secondary's authorizeAgentMessage.
	{file: "auto_wake.go", function: "chatSecondaryAutoWakeItemWithLog", symbol: "dispatchWithBrokerRetry",
		class: "guarded", reason: "built only in sendAgentRouted / processMentions after the secondary's authorizeAgentMessage (ptone/scion#7826)"},

	// handlers_agent_messaging.go: handleGroupMessage — guarded at :1286.
	{file: "handlers_agent_messaging.go", function: "handleGroupMessage", symbol: "dispatchWithBrokerRetry",
		class: "guarded", reason: "authorizeAgentMessage at handlers_agent_messaging.go:1286"},

	// handlers_agent_messaging.go: broadcastDirect — guarded per-recipient
	// at handlers_agent_messaging.go:1644.
	{file: "handlers_agent_messaging.go", function: "broadcastDirect", symbol: "dispatchWithBrokerRetry",
		class: "guarded", reason: "authorizeAgentMessage per-recipient at handlers_agent_messaging.go:1644"},

	// message_action_dispatch.go: dispatchActionResponse — shared delivery
	// helper for message-action responses (decisions single/set answer and
	// dismiss, and future kinds). Every caller calls authorizeAgentMessage on
	// the asker before recording and before delivery (and confirm-only answers
	// are never delivered).
	{file: "message_action_dispatch.go", function: "dispatchActionResponse", symbol: "dispatchWithBrokerRetry",
		class: "guarded", reason: "authorizeAgentMessage in handleDecisionAnswer / handleDecisionSetAnswer / handleDecisionPromptDismiss before recording and delivery"},

	// message_action_dispatch.go: actionResponseAutoWakeItem — background
	// auto-wake delivery built only inside dispatchActionResponse after the
	// caller's authorizeAgentMessage admitted delivery (ptone/scion#8517).
	{file: "message_action_dispatch.go", function: "actionResponseAutoWakeItem", symbol: "dispatchWithBrokerRetry",
		class: "guarded", reason: "built only inside dispatchActionResponse after authorizeAgentMessage admitted delivery (ptone/scion#8517)"},

	// handlers_agent_messaging.go: publishBroadcastDeliveryFailed — derivative
	// notice back to the original sender agent.
	{file: "handlers_agent_messaging.go", function: "publishBroadcastDeliveryFailed", symbol: "dispatchMarkedAgentMessage",
		class: "exempt", reason: "derivative: delivery-failure notice to original sender, not attacker-chosen target"},

	// handlers_agent_messaging.go: processMentions — guarded at :1852.
	{file: "handlers_agent_messaging.go", function: "processMentions", symbol: "dispatchWithBrokerRetry",
		class: "guarded", reason: "authorizeAgentMessage at handlers_agent_messaging.go:1852"},

	// handlers_broker_inbound.go: guarded at :164 (authorizeAgentMessage).
	{file: "handlers_broker_inbound.go", function: "handleBrokerInbound", symbol: "dispatchWithBrokerRetry",
		class: "guarded", reason: "authorizeAgentMessage at handlers_broker_inbound.go:164"},

	// handlers_broker_inbound_routed.go: dispatchRoutedRecipient — guarded per-recipient.
	{file: "handlers_broker_inbound_routed.go", function: "dispatchRoutedRecipient", symbol: "dispatchWithBrokerRetry",
		class: "guarded", reason: "authorizeAgentMessage called per-recipient before dispatch"},

	// handlers_chat_v2.go: sendAgentRouted primary — guarded at :1125.
	{file: "handlers_chat_v2.go", function: "sendAgentRouted", symbol: "dispatchWithBrokerRetry",
		class: "guarded", reason: "authorizeAgentMessage at handlers_chat_v2.go:1125"},

	// messagebroker.go: deliverToAgent — UNGUARDED internal surface.
	// No authorizeAgentMessage call anywhere in this function.
	// Classified as exempt pending full RS6 remediation.
	{file: "messagebroker.go", function: "deliverToAgent", symbol: "dispatchWithBrokerRetry",
		class: "exempt", reason: "UNGUARDED internal surface (F-RS6-07); no external reach identified; deferred to RS6/AH"},

	// messagebroker.go: publishDeliveryFailed — derivative notice.
	{file: "messagebroker.go", function: "publishDeliveryFailed", symbol: "dispatchMarkedAgentMessage",
		class: "exempt", reason: "derivative: delivery-failure notice to original sender"},

	// token_budget_breach.go: sendSuspendNotices — hub-authored budget
	// exhaustion grace-period notice to running agents in scope of a
	// suspend_and_pause crossing (Tokenomics P3.2 B2); no user/external text.
	{file: "token_budget_breach.go", function: "sendSuspendNotices", symbol: "dispatchWithBrokerRetry",
		class: "exempt", reason: "hub-authored token budget exhaustion grace-period notice before suspend_and_pause; no user-controlled text or target"},

	// messagebroker.go: publishDeliveryDeferred — derivative notice (design
	// agent-reincarnate §3.7, O2 p2a-r1 review). Same shape as
	// publishDeliveryFailed above: tells the original sender their message
	// was deferred, not dropped, while the recipient is mid-migration.
	{file: "messagebroker.go", function: "publishDeliveryDeferred", symbol: "dispatchMarkedAgentMessage",
		class: "exempt", reason: "derivative: delivery-deferred notice to original sender"},

	// messagebroker.go: publishDeliveryUnconfirmed — derivative notice
	// (ptone/scion#7405). Same shape as publishDeliveryFailed above: tells the
	// original sender their expired pending message may already have been
	// delivered and to check before resending.
	{file: "messagebroker.go", function: "publishDeliveryUnconfirmed", symbol: "dispatchMarkedAgentMessage",
		class: "exempt", reason: "derivative: delivery-unconfirmed notice to original sender"},

	// artifacts_review.go: deliverArtifactReviewNotice — derivative notice
	// (ptone/scion#3229). Sent after the artifact service finalized a review
	// version for a request-authenticated reviewer who could write the
	// artifact; it goes to the artifact's owning agent, as "system", with
	// a body built from the reference alone.
	{file: "artifacts_review.go", function: "deliverArtifactReviewNotice", symbol: "dispatchWithBrokerRetry",
		class: "exempt", reason: "derivative: review notice to the artifact's owning agent after an authorized finalize"},

	// artifacts_review.go: dispatchReviewRequestDismissNotice — derivative notice
	// (ptone/scion#5548). Sent after the artifact service dismissed an open
	// review request for the request-authenticated reviewer; it goes to the
	// artifact's agent owner/requester, as "system", with a hub-built body.
	{file: "artifacts_review.go", function: "dispatchReviewRequestDismissNotice", symbol: "dispatchWithBrokerRetry",
		class: "exempt", reason: "derivative: review-request dismiss notice to the artifact's agent owner/requester after an authorized dismiss"},

	// artifacts_transfer.go: dispatchTransferNotice — derivative notice
	// (ptone/scion#9337). Sent after an authorized steward committed an
	// ownership transfer; goes to the new owner (and live former owner) as
	// "system" with sanitized steward display name and artifact reference.
	{file: "artifacts_transfer.go", function: "dispatchTransferNotice", symbol: "dispatchWithBrokerRetry",
		class: "exempt", reason: "derivative: ownership transfer notice to new/former owning agent after an authorized transfer"},

	// notifications.go: dispatchToAgent — UNGUARDED notification fan-out.
	// Subscription-only authorization; revocation not re-evaluated.
	{file: "notifications.go", function: "dispatchToAgent", symbol: "dispatchWithBrokerRetry",
		class: "exempt", reason: "UNGUARDED notification fan-out (F-RS6-08); subscription-only authz; deferred to RS6/AH"},

	// action_message.go: deliverMessageAction — GUARDED after C1 containment.
	// messageAction.Authorize calls authorizeMessageFire -> authorizeAgentMessage before dispatch.
	{file: "action_message.go", function: "deliverMessageAction", symbol: "dispatchWithBrokerRetry",
		class: "guarded", reason: "C1 containment: authorizeMessageFire before dispatch"},

	// message_hold_redrive.go: dispatchClaimedHeldMessage — GUARDED (ptone/scion#7881, A2-S4).
	// revalidateClaimedHeldMessage re-evaluates target incarnation, delegation grant,
	// and authorizeAgentMessage immediately before dispatchClaimedHeldMessage.
	{file: "message_hold_redrive.go", function: "dispatchClaimedHeldMessage", symbol: "dispatchWithBrokerRetry",
		class: "guarded", reason: "A2-S4: revalidateClaimedHeldMessage runs authorizeAgentMessage before dispatchClaimedHeldMessage"},

	// agent_create_headless.go: createAgentHeadless — guarded by
	// dispatchAgentAction.Authorize -> authorizeDispatchAgentFire before Fire.
	{file: "agent_create_headless.go", function: "createAgentHeadless", symbol: "DispatchAgentCreateWithGather",
		class: "guarded", reason: "dispatchAgentAction.Authorize runs authorizeDispatchAgentFire before createAgentHeadless"},

	// reconcile.go: deliverMessage — dead code. The seam is assigned but
	// never invoked in production.
	{file: "reconcile.go", function: "deliverMessage", symbol: "dispatchMarkedAgentMessage",
		class: "exempt", reason: "dead code: seam assigned at server.go but never invoked (F-RS6-18)"},

	// reconcile.go: execDispatchStart — durable-intent replay. Replays
	// a previously authorized dispatch.
	{file: "reconcile.go", function: "execDispatchStart", symbol: "DispatchAgentStart",
		class: "exempt", reason: "durable-intent replay of previously authorized dispatch"},
	// The same replay through the start-options entry point
	// (ptone/scion#4669): a dispatcher that takes options gets the
	// intent's options; it is classified with the plain call above.
	{file: "reconcile.go", function: "execDispatchStart", symbol: "DispatchAgentStartWithOptions",
		class: "exempt", reason: "durable-intent replay of previously authorized dispatch"},

	// reconcile.go: execDispatchCreate (via DispatchAgentCreateWithGather) —
	// durable-intent replay.
	{file: "reconcile.go", function: "execDispatchCreate", symbol: "DispatchAgentCreateWithGather",
		class: "exempt", reason: "durable-intent replay of previously authorized dispatch"},

	// reconcile.go: execDispatchMessage (via dispatchMarkedAgentMessage) —
	// durable-intent replay of a cross-node message dispatch (op "message").
	{file: "reconcile.go", function: "execDispatchMessage", symbol: "dispatchMarkedAgentMessage",
		class: "exempt", reason: "durable-intent replay of previously authorized message dispatch (ptone/scion#9944)"},

	// start_claim.go: startAgentCore — the shared start path that runs a
	// start under its start claim. Its callers authorize before calling it:
	// handleAgentLifecycle and handleExistingAgent (guarded by their routers'
	// authz), and wakeAgentForDM (called after admission checks in
	// ExecuteAgentDM, #1691 AC-2, or guarded by the calling routers for
	// user→agent).
	{file: "start_claim.go", function: "startAgentCore", symbol: "DispatchAgentStart",
		class: "guarded", reason: "every caller authorizes before calling: lifecycle and create-on-existing routers' authz; wake after DM admission checks"},
	// The same start through the start-options entry point, for an
	// opted-in asynchronous start (ptone/scion#4669); classified with the
	// plain call above.
	{file: "start_claim.go", function: "startAgentCore", symbol: "DispatchAgentStartWithOptions",
		class: "guarded", reason: "every caller authorizes before calling: lifecycle and create-on-existing routers' authz; wake after DM admission checks"},

	// reincarnate_worker.go: DispatchAgentStart in runReincarnationWorker —
	// the detached background worker for `scion reincarnate` (design §3.1).
	// Started only from handleReincarnateAgent, after authorizeAgentReincarnate
	// (design §3.8, decision D2) has already authorized the request; the
	// worker itself does not re-check authorization.
	{file: "reincarnate_worker.go", function: "runReincarnationWorker", symbol: "DispatchAgentStart",
		class: "guarded", reason: "authorizeAgentReincarnate in handleReincarnateAgent runs before the worker is started"},

	// handlers_agents_core.go: DispatchAgentCreateWithGather in createAgentInProject.
	{file: "handlers_agents_core.go", function: "createAgentInProject", symbol: "DispatchAgentCreateWithGather",
		class: "guarded", reason: "authorizeAgentCreate at handlers_agents_core.go"},

	// workspace_handlers.go: DispatchAgentCreate in handleWorkspaceSyncToFinalize.
	{file: "workspace_handlers.go", function: "handleWorkspaceSyncToFinalize", symbol: "DispatchAgentCreate",
		class: "guarded", reason: "workspace agent creation with project authorization"},

	// notification_sweep.go: retryDispatch — UNGUARDED notification retry.
	// The periodic sweep and the broker-connect drain (both via retryBatch)
	// and the exported RetryDispatch wrapper reach the call only through
	// retryDispatch. It re-sends the same notification as notifications.go
	// dispatchToAgent and shares that site's open item; a future guard must
	// be added to both sites together.
	{file: "notification_sweep.go", function: "retryDispatch", symbol: "dispatchWithBrokerRetry",
		class: "exempt", reason: "UNGUARDED notification retry (F-RS6-08); shares dispatchToAgent's open item; guard both sites together; deferred to RS6/AH"},
}

// sharedClassificationSites pairs call sites that must carry the same
// classification in effectCallSiteClassifications. A retry site re-sends
// what its original send site sent, so the two change class together.
var sharedClassificationSites = []struct {
	site, sameAs effectCallSiteKey
}{
	{
		site:   effectCallSiteKey{"notification_sweep.go", "retryDispatch", "dispatchWithBrokerRetry"},
		sameAs: effectCallSiteKey{"notifications.go", "dispatchToAgent", "dispatchWithBrokerRetry"},
	},
	{
		site:   effectCallSiteKey{"reconcile.go", "execDispatchStart", "DispatchAgentStartWithOptions"},
		sameAs: effectCallSiteKey{"reconcile.go", "execDispatchStart", "DispatchAgentStart"},
	},
	{
		site:   effectCallSiteKey{"start_claim.go", "startAgentCore", "DispatchAgentStartWithOptions"},
		sameAs: effectCallSiteKey{"start_claim.go", "startAgentCore", "DispatchAgentStart"},
	},
}

// effectCallSiteKey identifies one entry in effectCallSiteClassifications.
type effectCallSiteKey struct{ file, function, symbol string }

type effectCallSite struct {
	file     string // base filename
	function string // enclosing function name
	symbol   string // called function/method name
	line     int
}

// extractCallSymbol returns the function/method name from a call expression.
func extractCallSymbol(call *ast.CallExpr) string {
	switch fn := call.Fun.(type) {
	case *ast.SelectorExpr:
		return fn.Sel.Name
	case *ast.Ident:
		return fn.Name
	}
	return ""
}

// effectCallSiteEntry describes one classified external-effect call site.
type effectCallSiteEntry struct {
	file     string // base filename (e.g. "server.go")
	function string // enclosing function name
	symbol   string // called function/method name
	class    string // "guarded" or "exempt"
	reason   string // why this classification is correct
}
