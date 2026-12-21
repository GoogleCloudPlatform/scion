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
	"go/parser"
	"go/token"
	"path/filepath"
	"strings"
	"testing"
)

// TestCreateMessageEnumeration uses go/ast to find every CreateMessage call
// site in non-test .go files under pkg/hub. Each site must appear in either
// the "stamped" set (verified to set ConversationID) or the "exempt" set
// (intentionally omits ConversationID, with a documented reason). Any
// unaccounted site causes a hard failure — this is the durable guard that
// prevents a new CreateMessage from silently missing conversation stamping
// when the S4 read-switch activates.
func TestCreateMessageEnumeration(t *testing.T) {
	// -------------------------------------------------------------------
	// Stamped sites: each of these sets ConversationID before calling
	// CreateMessage.
	// -------------------------------------------------------------------
	stamped := map[string]string{
		// ExecuteAgentDM: shared agent DM operation (#1688).
		"agent_dm_operation.go:ExecuteAgentDM": "Phase 5 dual-write: shared agent DM operation (#1688)",

		// handleAgentOutboundMessage: agent-to-user direct (deliveryUserDirect path).
		// Only one CreateMessage remains after agent DM extraction (#1688).
		"handlers_agent_messaging.go:handleAgentOutboundMessage": "Phase 5 dual-write: agent outbound DM or thread conversation",

		// handleAgentMessage direct-persist path: user/agent → agent.
		"handlers_agent_messaging.go:handleAgentMessage": "Phase 5 dual-write: user/agent → agent (authenticated sender)",

		// handleGroupMessage agent fan-out: authenticated sender → agent.
		"handlers_agent_messaging.go:handleGroupMessage:agent": "Phase 5 dual-write: group set message to agent",

		// handleGroupMessage user fan-out: authenticated sender → user.
		"handlers_agent_messaging.go:handleGroupMessage:user": "Phase 5 dual-write: group set message to user",

		// processMentions: agent mention dispatch (B15).
		"handlers_agent_messaging.go:processMentions": "B15 dual-write: agent mention dispatch conversation stamping",

		// handleBrokerInbound: external channel inbound (B15).
		"handlers_broker_inbound.go:handleBrokerInbound": "B15 dual-write: broker inbound conversation stamping",

		// dispatchRoutedRecipient: routed broker inbound (centralized routing).
		"handlers_broker_inbound_routed.go:dispatchRoutedRecipient": "Routed inbound: conversation stamped via Phase 11 or Phase 5 before CreateMessage",

		// sendAgentRouted primary: web chat user → agent.
		"handlers_chat_v2.go:sendAgentRouted:primary": "B15 dual-write: web chat user→agent primary message",

		// sendAgentRouted mention fan-out: web chat user → mentioned agent.
		"handlers_chat_v2.go:sendAgentRouted:mention": "B15 dual-write: web chat mention fan-out",

		// sendHumanToHuman: web chat user → user DM or thread. Also handles
		// the unreachable-default override (nc-delivery-unreachable review
		// R1): a topic send to an unresolvable default agent (soft-deleted,
		// or missing) shares this same call site rather than a separate
		// sendUnreachableDefaultAgent copy.
		"handlers_chat_v2.go:sendHumanToHuman": "B15 dual-write: human-to-human DM/thread conversation stamping (also covers the unreachable-default override)",

		// messagebroker deliverToUser: broker-delivered user messages.
		"messagebroker.go:deliverToUser": "Phase 5 dual-write: broker-delivered user message",

		// messagebroker deliverToAgent: broker-delivered agent messages.
		"messagebroker.go:deliverToAgent": "Phase 5 dual-write: broker-delivered agent message",

		// createInboxMessage: agent → user inbox notification (e.g. WAITING_FOR_INPUT).
		"notifications.go:createInboxMessage": "Phase 5 dual-write: agent→user inbox notification DM conversation",

		// deliverCommandRunOutcome: approved command-run outcome response to asking agent.
		"command_run_exec.go:deliverCommandRunOutcome":                "Approved command-run outcome response stamped with request ConversationID (ptone/scion#9281)",
		"command_requests_handlers.go:notifyCommandRequestDismissed":  "Dismissed command-request notification stamped with request ConversationID (ptone/scion#9285)",
		"conversation_group_create.go:emitParticipantActivityMessage": "Group participant add/remove system entry stamped with group ConversationID",
	}

	// -------------------------------------------------------------------
	// Exempt sites: intentionally do NOT set ConversationID, with reasons.
	// -------------------------------------------------------------------
	exempt := map[string]string{
		// persistScheduledMessageEvent (ptone/scion#7881, Q5=a): scheduler
		// system messages are timer/cron-originated system fires with no
		// two-party chat conversation; ScheduledEventID records evt.ID for
		// authority re-validation on re-drive.
		"message_hold.go:persistScheduledMessageEvent": "Scheduled system messages are timer/cron-originated with no two-party conversation key",

		// persistTriggerMessageEvent (ptone/scion#10417, visibility option A):
		// trigger-defined message fires are event-originated system fires with
		// no two-party human conversation; TriggerFireID records fire.ID for
		// authority re-validation and Event envelope reconstruction on re-drive.
		"message_hold.go:persistTriggerMessageEvent": "Trigger system messages are event-originated with no two-party conversation key",

		// persistArtifactNoticeMessage (ptone/scion#10417, visibility option A):
		// hub-authored artifact review, dismiss, and transfer notices are
		// internal agent-delivery rows on reservedArtifactReviewChannel with no
		// two-party human conversation.
		"message_hold.go:persistArtifactNoticeMessage": "Artifact review/dismiss/transfer notices are internal hub-authored delivery rows with no human conversation key",

		// HookStore.CreateMessage (internal/hubstorefakes, scanned through
		// guardScanSubdirs): test-only store wrapper forwarding to embedded
		// store.Store; not a production message creation site.
		"internal/hubstorefakes/hook_store.go:CreateMessage": "Test-only store wrapper (internal/hubstorefakes.HookStore) forwarding to embedded store.Store",
	}

	// Build combined set for lookup.
	accounted := make(map[string]bool, len(stamped)+len(exempt))
	for k := range stamped {
		accounted[k] = true
	}
	for k := range exempt {
		accounted[k] = true
	}

	// -------------------------------------------------------------------
	// Parse all non-test .go files under pkg/hub and find CreateMessage
	// call sites.
	// -------------------------------------------------------------------
	hubDir := findHubDir(t)
	fset := token.NewFileSet()

	// pkgmove:scan-covers guardScanSubdirs
	// scanned through guardScanSubdirs; guards CreateMessage call sites.
	entries, err := readGuardScanDirs(hubDir)
	if err != nil {
		t.Fatalf("failed to read hub directory: %v", err)
	}

	type callSite struct {
		file     string // base filename
		line     int
		funcName string // enclosing function name
	}
	var sites []callSite

	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}

		fullPath := filepath.Join(hubDir, name)
		f, err := parser.ParseFile(fset, fullPath, nil, 0)
		if err != nil {
			t.Fatalf("failed to parse %s: %v", name, err)
		}

		// Walk the AST and find every CallExpr ending in CreateMessage.
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			if !isCreateMessageCall(call) {
				return true
			}
			pos := fset.Position(call.Pos())
			funcName := enclosingFuncName(fset, f, pos.Offset)
			sites = append(sites, callSite{
				file:     name,
				line:     pos.Line,
				funcName: funcName,
			})
			return true
		})
	}

	if len(sites) == 0 {
		t.Fatal("found zero CreateMessage call sites — the scanner is broken")
	}

	// -------------------------------------------------------------------
	// Match each site to the accounted set. We match on file:enclosingFunc.
	// When a function contains multiple CreateMessage calls, they are
	// disambiguated by a suffix heuristic.
	// -------------------------------------------------------------------

	// Group sites by file:func to detect duplicates.
	type groupKey struct{ file, fn string }
	grouped := make(map[groupKey][]callSite)
	for _, s := range sites {
		k := groupKey{s.file, s.funcName}
		grouped[k] = append(grouped[k], s)
	}

	// For each site, build a lookup key and check membership.
	var unaccounted []string
	matched := make(map[string]bool)

	for gk, groupSites := range grouped {
		if len(groupSites) == 1 {
			key := gk.file + ":" + gk.fn
			if accounted[key] {
				matched[key] = true
			} else {
				unaccounted = append(unaccounted, key+
					" (line "+itoa(groupSites[0].line)+")")
			}
		} else {
			// Multiple CreateMessage calls in the same function.
			// Try disambiguation using known suffix patterns.
			for i, s := range groupSites {
				key := gk.file + ":" + gk.fn
				if accounted[key] && len(groupSites) == 1 {
					matched[key] = true
					continue
				}
				// Try suffixed keys.
				found := false
				for _, suffix := range disambiguationSuffixes(gk.file, gk.fn, i, len(groupSites)) {
					candidate := gk.file + ":" + gk.fn + ":" + suffix
					if accounted[candidate] {
						matched[candidate] = true
						found = true
						break
					}
				}
				if !found {
					// Try bare key (for single-entry funcs that happened to be grouped).
					if accounted[key] && !matched[key] {
						matched[key] = true
					} else {
						unaccounted = append(unaccounted,
							gk.file+":"+gk.fn+
								" (line "+itoa(s.line)+", call #"+itoa(i+1)+")")
					}
				}
			}
		}
	}

	if len(unaccounted) > 0 {
		t.Errorf("Found %d CreateMessage call site(s) not in stamped or exempt list:\n", len(unaccounted))
		for _, u := range unaccounted {
			t.Errorf("  - %s", u)
		}
		t.Error("\nEvery CreateMessage site must be in the stamped set (sets ConversationID) " +
			"or the exempt set (documented reason for omission). " +
			"Add the new site to the appropriate list in this test.")
	}

	// Verify all expected entries were actually found.
	for key := range accounted {
		if !matched[key] {
			t.Errorf("Expected call site %q is listed but was not found in source. "+
				"The function may have been renamed, moved, or deleted.", key)
		}
	}

	// R4-1 (triggers-arch GO #5): classify EVERY CreateMessage call site as
	// emitting a chat trigger event ("emits: ...") or not emitting
	// ("no-emit: <reason>"). Adding a new CreateMessage call site without an
	// explicit emission classification fails this test.
	chatTriggerEmission := map[string]string{
		"handlers_chat_v2.go:sendAgentRouted:primary":                 "emits: group and direct (opt-in) user->agent post via emitChatTriggerEvent (R4-1, #12066 P3)",
		"handlers_chat_v2.go:sendHumanToHuman":                        "emits: group conversation human-to-human post via emitChatTriggerEvent (R4-1)",
		"handlers_agent_messaging.go:handleAgentOutboundMessage":      "emits: agent post to group conversation via emitChatTriggerEvent after H2 message policies (R4-1)",
		"handlers_chat_v2.go:sendAgentRouted:mention":                 "emits: web-chat mention copy via emitChatTriggerEvent (FanoutCopy skipped when primary already emitted in same group; DM mentions not bindable) (R4-2)",
		"agent_dm_operation.go:ExecuteAgentDM":                        "emits: agent mention copy (copyIntent=true, non-FanoutCopy) into bound group conversation via emitChatTriggerEvent after H2 policies; direct DMs do not emit (R4-2)",
		"handlers_agent_messaging.go:handleAgentMessage":              "emits: direct human user->agent DM via emitChatTriggerEvent when project opted in (#12066 P3 Q1); agent/delegated senders do not emit",
		"handlers_agent_messaging.go:handleGroupMessage:agent":        "no-emit: per-recipient 1:1 DM conversations (direct, not bindable per R4 Amendment A1.1)",
		"handlers_agent_messaging.go:handleGroupMessage:user":         "no-emit: per-recipient 1:1 DM conversations (direct, not bindable per R4 Amendment A1.1)",
		"handlers_agent_messaging.go:processMentions":                 "no-emit: direct DM or no-conversation mention copy (direct conversations not bindable per R4 Amendment A1.1)",
		"handlers_broker_inbound.go:handleBrokerInbound":              "emits: broker-inbound group conversation post via emitChatTriggerEvent with hub-verified IsBridgeSender (R4-2)",
		"handlers_broker_inbound_routed.go:dispatchRoutedRecipient":   "emits: routed broker-inbound group post (primary; FanoutCopy skipped to avoid double-emit) via emitChatTriggerEvent with hub-verified IsBridgeSender (R4-2)",
		"messagebroker.go:deliverToUser":                              "no-emit: broker delivery subscriber (not a primary group post)",
		"messagebroker.go:deliverToAgent":                             "no-emit: broker delivery subscriber (not a primary group post)",
		"notifications.go:createInboxMessage":                         "no-emit: agent->user inbox notification DM (direct, not bindable)",
		"command_run_exec.go:deliverCommandRunOutcome":                "no-emit: system command-run outcome notification",
		"command_requests_handlers.go:notifyCommandRequestDismissed":  "no-emit: system command-request dismissed notification",
		"conversation_group_create.go:emitParticipantActivityMessage": "no-emit: system participant add/remove thread entry",
		"message_hold.go:persistScheduledMessageEvent":                "no-emit: scheduled system message has no group conversation; deliverMessageAction routes through emitChatTriggerEvent with #9950 SelfDelivery filter (R4-2)",
		"message_hold.go:persistTriggerMessageEvent":                  "no-emit: trigger-fired system message hold row (no group conversation)",
		"message_hold.go:persistArtifactNoticeMessage":                "no-emit: hub-authored artifact notice hold row (no group conversation)",
		"internal/hubstorefakes/hook_store.go:CreateMessage":          "no-emit: test-only HookStore wrapper",
	}
	for key := range accounted {
		reason, ok := chatTriggerEmission[key]
		if !ok || (!strings.HasPrefix(reason, "emits: ") && !strings.HasPrefix(reason, "no-emit: ")) {
			t.Errorf("CreateMessage call site %q lacks a valid chatTriggerEmission classification (must start with 'emits: ' or 'no-emit: ')", key)
		}
	}
	for key := range chatTriggerEmission {
		if !accounted[key] {
			t.Errorf("chatTriggerEmission entry %q is stale (not in accounted CreateMessage sites)", key)
		}
	}

	t.Logf("Verified %d CreateMessage call sites: %d stamped, %d exempt, %d classified for chat trigger emission",
		len(sites), len(stamped), len(exempt), len(chatTriggerEmission))
}

// isCreateMessageCall returns true if the call expression is a call to a
// function or method named CreateMessage.
func isCreateMessageCall(call *ast.CallExpr) bool {
	switch fn := call.Fun.(type) {
	case *ast.SelectorExpr:
		return fn.Sel.Name == "CreateMessage"
	case *ast.Ident:
		return fn.Name == "CreateMessage"
	}
	return false
}

// enclosingFuncName is defined in ast_test_helpers_test.go (shared helper).

// disambiguationSuffixes returns candidate suffixes for multi-call functions.
// The mapping is hard-coded for known cases.
func disambiguationSuffixes(file, fn string, idx, total int) []string {
	switch {
	case file == "handlers_chat_v2.go" && fn == "sendAgentRouted" && total == 2:
		if idx == 0 {
			return []string{"primary"}
		}
		return []string{"mention"}
	case file == "handlers_agent_messaging.go" && fn == "handleGroupMessage" && total == 2:
		if idx == 0 {
			return []string{"agent"}
		}
		return []string{"user"}
	case file == "messagebroker.go" && total == 2:
		if idx == 0 {
			return []string{"deliverToUser"}
		}
		return []string{"deliverToAgent"}
	}
	return nil
}

// findHubDir is defined in ast_test_helpers_test.go (shared helper).
