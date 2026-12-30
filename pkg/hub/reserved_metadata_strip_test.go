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

//go:build !no_sqlite

package hub

// ---------------------------------------------------------------------------
// U5 (ptone/scion#2257, design auto-offload-large-dm §4.2 item 4): every
// agent-recipient dispatch site must strip client- or plugin-supplied
// body_offloaded / body_chars / body_sha256 before render/dispatch, or have
// a written exemption reason. TestReservedKeyStripCoverage is the durable
// guard — it reads msg_containment_callsite_test.go's own AST-classified
// call sites (the authoritative site inventory) and requires every
// dispatchWithBrokerRetry/DispatchAgentMessage entry to be accounted for
// here, the same pattern TestExternalEffectCallSiteClassification already
// uses for authorization guarding.
// ---------------------------------------------------------------------------

import "testing"

// stripExemptions lists every (file, function) dispatch/render site that is
// intentionally NOT in strippedSites, with the reason it is safe: the site
// never forwards client- or plugin-supplied metadata at all.
var stripExemptions = map[stripSiteKey]string{
	{"broker_routing.go", "dispatchMarkedAgentMessage"}:           "primitive wrapper: single choke point calling MarkAgentDelivery then DispatchAgentMessage, not a call site",
	{"broker_routing.go", "dispatchWithBrokerRetry"}:              "primitive wrapper: the retry loop implementation itself, not a call site",
	{"messagebroker.go", "publishDeliveryFailed"}:                 "hub-built delivery-failure notice to the original sender; no client metadata",
	{"messagebroker.go", "publishDeliveryDeferred"}:               "hub-built delivery-deferred notice to the original sender; no client metadata",
	{"messagebroker.go", "publishDeliveryUnconfirmed"}:            "hub-built delivery-unconfirmed notice to the original sender; no client metadata",
	{"artifacts_review.go", "deliverArtifactReviewNotice"}:        "hub-built review notice to the artifact's owner; messages.NewSystemMessage carries no client metadata",
	{"artifacts_review.go", "dispatchReviewRequestDismissNotice"}: "hub-built review-request dismiss notice to the artifact's agent owner/requester; messages.NewSystemMessage carries no client metadata",
	{"artifacts_transfer.go", "dispatchTransferNotice"}:           "hub-built ownership transfer notice to new/former owner; messages.NewSystemMessage carries no client metadata",
	{"notifications.go", "dispatchToAgent"}:                       "hub-built notification fan-out; no client metadata",
	{"action_message.go", "deliverMessageAction"}:                 "deferred message action; messages.NewSystemMessage carries no client metadata",
	{"message_hold_redrive.go", "dispatchClaimedHeldMessage"}:     "re-drives stored row via storedMessageDispatch, which rebuilds StructuredMessage from store.Message columns only and carries no client metadata",
	{"reconcile.go", "execDispatchMessage"}:                       "durable-intent replay of a message already stripped by the originating hub's send path before DispatchAgentMessage (ptone/scion#9944)",
	{"notification_sweep.go", "retryDispatch"}:                    "hub-built notification fan-out retry; no client metadata",
	{"agent_dm_operation.go", "agentDMAutoWakeItem"}:              "dispatches the message ExecuteAgentDM already stripped (step 7b) before queuing it behind the auto-wake",
	{"auto_wake.go", "chatSecondaryAutoWakeItemWithLog"}:          "dispatches the secondary copy sendAgentRouted / processMentions already stripped (mentionMsg.Metadata) before queuing it behind the auto-wake",
	{"message_action_dispatch.go", "actionResponseAutoWakeItem"}:  "dispatches the action response dispatchActionResponse already stripped before queuing it behind the auto-wake",
	{"token_budget_breach.go", "SendAgentNotice"}:                 "hub-authored quota exhaustion grace-period notice; plain string with nil StructuredMessage and no client metadata",
	{"token_budget_breach.go", "sendSuspendNotices"}:              "hub-authored token budget exhaustion grace-period notice; plain string with nil StructuredMessage and no client metadata",
	{"deps_delegate.go", "DispatchToAgent"}:                       "dispatches the outbound delegate message pkg/hub/delegate.HandleSendMessage already stripped via sanitizeDelegateOutboundMetadata (messaging.StripReservedMetadata) before Hub stamping",
}

// TestReservedKeyStripCoverage requires every dispatchWithBrokerRetry /
// dispatchMarkedAgentMessage / DispatchAgentMessage call site classified in
// effectCallSiteClassifications (msg_containment_callsite_test.go) to be
// either a strippedSites entry or a stripExemptions entry with a reason. A
// new dispatch site fails this test until it is classified into one of the
// two, closing the same gap TestExternalEffectCallSiteClassification closes
// for authorization.
func TestReservedKeyStripCoverage(t *testing.T) {
	seen := make(map[stripSiteKey]bool)
	for _, e := range effectCallSiteClassifications {
		if e.symbol != "dispatchWithBrokerRetry" && e.symbol != "dispatchMarkedAgentMessage" && e.symbol != "DispatchAgentMessage" {
			continue
		}
		key := stripSiteKey{e.file, e.function}
		seen[key] = true

		_, stripped := strippedSites[key]
		reason, exempt := stripExemptions[key]
		if !stripped && !exempt {
			t.Errorf("UNCLASSIFIED reserved-metadata strip site: %s:%s (symbol %s)\n"+
				"  Every dispatch site must be in strippedSites (it calls "+
				"messaging.StripReservedMetadata before render/dispatch) or in "+
				"stripExemptions with a reason.", e.file, e.function, e.symbol)
		}
		if stripped && exempt {
			t.Errorf("%s:%s is in both strippedSites and stripExemptions (reason %q) — pick one", e.file, e.function, reason)
		}
	}

	if len(seen) == 0 {
		t.Fatal("found zero dispatchWithBrokerRetry/DispatchAgentMessage entries in effectCallSiteClassifications — scanner or classification table is broken")
	}

	// Stale entries: every strippedSites/stripExemptions key must correspond
	// to a real, currently-classified site.
	for key := range strippedSites {
		if !seen[key] {
			t.Errorf("STALE strippedSites entry: %s:%s — no longer a dispatchWithBrokerRetry/DispatchAgentMessage site in effectCallSiteClassifications", key.file, key.function)
		}
	}
	for key := range stripExemptions {
		if !seen[key] {
			t.Errorf("STALE stripExemptions entry: %s:%s — no longer a dispatchWithBrokerRetry/DispatchAgentMessage site in effectCallSiteClassifications", key.file, key.function)
		}
	}
}
