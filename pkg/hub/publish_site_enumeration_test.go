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
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"sort"
	"strings"
	"sync"
	"testing"

	"golang.org/x/tools/go/packages"
)

// TestPersistedRowEffectEnumeration uses go/packages + go/types to find every
// call site of externally visible effects that require a persisted message row
// in non-test .go files under pkg/hub (and guardScanSubdirs). Each site must
// appear in the "guarded" set (the call only executes when CreateMessage has
// already succeeded). Any unaccounted site causes a hard failure.
//
// Effect categories in scope:
//   - SSE publish: EventPublisher.PublishUserMessage (any call whose receiver
//     type implements EventPublisher). Every one must be in the guarded set.
//     Every (*MessageBrokerProxy).PublishUserMessage call must be listed in
//     proxyExcluded (by file, function and receiver, exactly once each):
//     persistence for those is handled by the deliverToUser callback, not by
//     the caller. Any other PublishUserMessage call (for example on an
//     unrelated type) or any PublishUserMessage selector that is not called
//     directly (a method value or method expression) is reported as
//     unclassified. See scanPublishUserMessage.
//
// Effect categories deliberately NOT enumerated:
//   - Watermark updates (TouchDMActivity, TouchTopicActivity): currently
//     structurally guarded by early return or conditional scope in all
//     existing call sites.
//   - Attachment links (linkAttachmentRefs, LinkAttachmentToMessage):
//     currently structurally guarded by early return or conditional scope
//     in all existing call sites.
//   - Audit log entries (messageLog.Info): currently structurally guarded
//     by early return or conditional scope in all existing call sites.
//
// The latter three categories are omitted because adding them would require
// receiver-type resolution beyond go/ast's capability. The enumerated
// category is the one with externally visible user impact (SSE event
// delivery).
func TestPersistedRowEffectEnumeration(t *testing.T) {
	// -------------------------------------------------------------------
	// Guarded sites: each of these only executes after CreateMessage has
	// succeeded (error return, else-branch, or conditional block).
	// -------------------------------------------------------------------
	guarded := map[string]string{
		// createInboxMessage: CreateMessage error triggers early return
		// before publish.
		"notifications.go:createInboxMessage": "CreateMessage error triggers early return before publish",

		// sendAgentRouted interrupted (defer fallback if a panic occurs after
		// the pre-dispatch pending publish): registered only after
		// CreateMessage succeeded, and gated by pendingPublished after
		// markFailed has updated the committed row.
		"handlers_chat_v2.go:sendAgentRouted:interrupted": "Registered after CreateMessage succeeded; gated by pendingPublished after markFailed updates committed row",

		// sendAgentRouted pending (pre-dispatch copy at persist time):
		// CreateMessage error triggers early return before publish.
		"handlers_chat_v2.go:sendAgentRouted:pending": "CreateMessage error triggers early return before pre-dispatch pending publish",

		// sendAgentRouted primary (settled state after dispatch/re-read):
		// CreateMessage error triggers early return before publish.
		"handlers_chat_v2.go:sendAgentRouted:primary": "CreateMessage error triggers early return before settled primary publish",

		// sendAgentRouted suspended queue-full early return: CreateMessage
		// error triggers early return before publish (ptone/scion#8363).
		"handlers_chat_v2.go:sendAgentRouted:queue_full": "CreateMessage error triggers early return before suspended queue-full publish",

		// sendAgentRouted mention fan-out: publish in else branch of
		// CreateMessage error check.
		"handlers_chat_v2.go:sendAgentRouted:mention": "Publish in else branch of CreateMessage error check",

		// sendHumanToHuman: CreateMessage error triggers early return
		// before publish. Also covers the unreachable-default override,
		// which shares this call site.
		"handlers_chat_v2.go:sendHumanToHuman": "CreateMessage error triggers early return before publish",

		// deliverToUser: CreateMessage error triggers early return.
		"messagebroker.go:deliverToUser": "CreateMessage error triggers early return before all effects",

		// handleBrokerInbound: publish in else branch of CreateMessage
		// error check.
		"handlers_broker_inbound.go:handleBrokerInbound": "Publish in else branch of CreateMessage error check",

		// dispatchRoutedRecipient: publish in else branch of CreateMessage
		// error check.
		"handlers_broker_inbound_routed.go:dispatchRoutedRecipient": "Publish in else branch of CreateMessage error check",

		// agent_dm_operation.go:ExecuteAgentDM: the shared agent DM operation
		// (#1688). CreateMessage error triggers early return before publish.
		"agent_dm_operation.go:ExecuteAgentDM": "CreateMessage error triggers early return before publish",

		// handleAgentOutboundMessage deliveryUserDirect path: CreateMessage
		// error triggers early return before publish (only non-broker,
		// non-agent-DM recipient path remains after #1688 extraction).
		"handlers_agent_messaging.go:handleAgentOutboundMessage": "CreateMessage error triggers early return before publish",

		// handleAgentMessage: publish inside if persistedMsgID != empty
		// block.
		"handlers_agent_messaging.go:handleAgentMessage": "Publish inside if persistedMsgID != empty block",

		// handleGroupMessage agent fan-out: publish in else branch of
		// CreateMessage error check.
		"handlers_agent_messaging.go:handleGroupMessage:agent": "Publish in else branch of CreateMessage error check",

		// handleGroupMessage user fan-out: publish in else branch of
		// CreateMessage error check.
		"handlers_agent_messaging.go:handleGroupMessage:user": "Publish in else branch of CreateMessage error check",

		// processMentions: publish inside if persisted block.
		"handlers_agent_messaging.go:processMentions": "Publish inside if persisted block",

		// publishDecisionResponse: called by handleDecisionAnswer only after
		// RecordAnswer stored the decision-response row in the answer's
		// transaction; any RecordAnswer error returns before it.
		"decisions_answer.go:publishDecisionResponse": "Called only after RecordAnswer stored the response row; a RecordAnswer error returns before it",

		// publishDecisionResponseSet: called by handleDecisionSetAnswer only
		// after RecordAnswerSet stored the set's one decision-response row in
		// the submit's transaction; any RecordAnswerSet error returns
		// before it, and a replay returns before it too.
		"decisions_batch.go:publishDecisionResponseSet": "Called only after RecordAnswerSet stored the response row; a RecordAnswerSet error or a replay returns before it",

		"message_delivery_failures.go:notifyStoredMessageSenderDelivered":   "Acts only on already-persisted rows after MarkMessageDelivered / FinishMessageDelivery has committed dispatch_state=delivered; publish mirrors the committed write",
		"message_delivery_failures.go:notifyStoredMessageSenderPartial":     "Acts only on already-persisted rows after MarkMessageUnconfirmed has committed dispatch_state=partial; publish mirrors the committed write",
		"message_delivery_failures.go:notifyStoredMessageSenderFailed":      "Acts only on already-persisted rows after FailUndeliveredMessage / ExpireHeldMessages has committed dispatch_state=failed; publish mirrors the committed write",
		"message_delivery_failures.go:notifyStoredMessageSenderUnconfirmed": "Acts only on already-persisted rows after ExpireAndListStuckPendingMessages / FailUndeliveredMessage has committed dispatch_state=failed; publish mirrors the committed write",

		// emitParticipantActivityMessage: CreateMessage error triggers early
		// return before publish.
		"conversation_group_create.go:emitParticipantActivityMessage": "CreateMessage error triggers early return before publish",
	}

	// -------------------------------------------------------------------
	// Broker proxy calls: MessageBrokerProxy.PublishUserMessage hands the
	// message to the bus; persistence happens later in its deliverToUser
	// callback, not at the caller. Every PublishUserMessage call that is
	// not the event publish (see classifyPublishUserMessageCall) must be
	// one of these, keyed by file, enclosing function and receiver
	// expression, with the exact number of such calls expected (see
	// checkProxyCalls).
	// -------------------------------------------------------------------
	proxyExcluded := map[proxyCallKey]int{
		// bp.PublishUserMessage: broker path to a user.
		{"handlers_agent_messaging.go", "handleAgentOutboundMessage", "bp"}: 1,
		// bp.PublishUserMessage after the handler stored the message (D2,
		// ptone/scion#4596): deliverToUser sees StoredMessageID and runs only
		// its post-persist steps.
		{"attachments_send.go", "storeOutboundBeforeBroker", "bp"}: 1,
		// nd.brokerProxy.PublishUserMessage: notification delivery.
		{"notifications.go", "publishToBroker", "nd.brokerProxy"}: 1,
		// p.PublishUserMessage: group fan-out to user recipients.
		{"messagebroker.go", "PublishToGroup", "p"}: 1,
	}

	// Build accounted set from guarded entries.
	accounted := make(map[string]bool, len(guarded))
	for k := range guarded {
		accounted[k] = true
	}

	// -------------------------------------------------------------------
	// Load all non-test .go files under pkg/hub (and guardScanSubdirs)
	// with go/types information and find PublishUserMessage call sites.
	// -------------------------------------------------------------------
	scan := loadHubPublishScan(t)
	sites := scan.sites
	proxyCalls := scan.proxyCalls
	unclassified := scan.unclassified

	for _, u := range unclassified {
		t.Errorf("unclassified PublishUserMessage use at %s: a PublishUserMessage selector that is not "+
			"called directly (method value or method expression) cannot be checked; call it directly.", u)
	}
	for _, e := range checkProxyCalls(proxyCalls, proxyExcluded) {
		t.Error(e)
	}

	if len(sites) == 0 {
		t.Fatal("found zero persisted-row effect call sites — the scanner is broken")
	}

	// -------------------------------------------------------------------
	// Match each site to the accounted set. We match on file:enclosingFunc.
	// When a function contains multiple enumerated calls, they are
	// disambiguated by target kind ("publish" vs "notify") and, within the
	// same target kind, by a suffix heuristic.
	// -------------------------------------------------------------------

	// Group sites by file:func to detect duplicates.
	type groupKey struct{ file, fn string }
	grouped := make(map[groupKey][]publishCallSite)
	for _, s := range sites {
		k := groupKey{s.file, s.funcName}
		grouped[k] = append(grouped[k], s)
	}

	// For each site, build a lookup key and check membership.
	var unaccounted []string
	matched := make(map[string]bool)

	for gk, groupSites := range grouped {
		if len(groupSites) == 1 {
			// Single call in this function — try bare key first.
			key := gk.file + ":" + gk.fn
			if accounted[key] {
				matched[key] = true
			} else {
				unaccounted = append(unaccounted, key+
					" (line "+itoa(groupSites[0].line)+")")
			}
		} else {
			// Multiple enumerated calls in the same function.
			// Check if they have mixed targets (publish + notify).
			hasPublish := false
			hasNotify := false
			for _, s := range groupSites {
				switch s.target {
				case "publish":
					hasPublish = true
				case "notify":
					hasNotify = true
				}
			}
			mixedTargets := hasPublish && hasNotify

			// Sub-group by target kind for disambiguation within each kind.
			targetGroups := make(map[string][]publishCallSite)
			for _, s := range groupSites {
				targetGroups[s.target] = append(targetGroups[s.target], s)
			}

			for target, tgSites := range targetGroups {
				if len(tgSites) == 1 && mixedTargets {
					// Single call of this target kind in a mixed-target
					// function — use target as suffix.
					key := gk.file + ":" + gk.fn + ":" + target
					if accounted[key] {
						matched[key] = true
					} else {
						unaccounted = append(unaccounted, key+
							" (line "+itoa(tgSites[0].line)+")")
					}
				} else if len(tgSites) == 1 && !mixedTargets {
					// Two calls of the same target? Should not happen
					// with len(tgSites)==1, but handle bare key.
					key := gk.file + ":" + gk.fn
					if accounted[key] {
						matched[key] = true
					} else {
						unaccounted = append(unaccounted, key+
							" (line "+itoa(tgSites[0].line)+")")
					}
				} else {
					// Multiple calls of the same target kind — use
					// target-specific disambiguation suffixes.
					for i, s := range tgSites {
						found := false
						for _, suffix := range persistedRowDisambiguationSuffixes(gk.file, gk.fn, target, i, len(tgSites)) {
							candidate := gk.file + ":" + gk.fn + ":" + suffix
							if accounted[candidate] {
								matched[candidate] = true
								found = true
								break
							}
						}
						if !found {
							// Try bare key (fallback).
							key := gk.file + ":" + gk.fn
							if accounted[key] && !matched[key] {
								matched[key] = true
							} else {
								unaccounted = append(unaccounted,
									gk.file+":"+gk.fn+
										" (line "+itoa(s.line)+", "+target+" call #"+itoa(i+1)+")")
							}
						}
					}
				}
			}
		}
	}

	if len(unaccounted) > 0 {
		t.Errorf("Found %d persisted-row effect call site(s) not in guarded list:\n", len(unaccounted))
		for _, u := range unaccounted {
			t.Errorf("  - %s", u)
		}
		t.Error("\nEvery PublishUserMessage site (event publish) " +
			"must be in the guarded set " +
			"(preceded by a successful CreateMessage). " +
			"Add the new site to the guarded list in this test.")
	}

	// Verify all expected entries were actually found.
	for key := range accounted {
		if !matched[key] {
			t.Errorf("Expected call site %q is listed but was not found in source. "+
				"The function may have been renamed, moved, or deleted.", key)
		}
	}

	t.Logf("Verified %d persisted-row effect call sites: %d guarded, %d broker proxy calls excluded",
		len(sites), len(guarded), len(proxyCalls))
}

// publishCallSite is one event publish call found by the scanner.
type publishCallSite struct {
	file     string // slash path relative to pkg/hub (base name for pkg/hub itself)
	line     int
	offset   int
	funcName string // enclosing function name
	target   string // "publish" (the only enumerated target today)
}

// proxyCallKey identifies a non-event PublishUserMessage call: file,
// enclosing function and the receiver expression as written.
type proxyCallKey struct {
	file, funcName, receiver string
}

// proxyCall is one non-event PublishUserMessage call found by the scanner.
// isProxy is true only when go/types resolved the receiver to
// *MessageBrokerProxy (or MessageBrokerProxy); any other receiver type
// (publishCallOther) is rejected by checkProxyCalls even if its receiver
// expression text matches an entry in proxyExcluded.
type proxyCall struct {
	key      proxyCallKey
	line     int
	isProxy  bool
	recvType string
}

type fanoutSite struct {
	file   string
	fn     string
	offset int
	line   int
}

type hubPublishScanResult struct {
	sites        []publishCallSite
	proxyCalls   []proxyCall
	unclassified []string
	fanouts      []fanoutSite
	firstPublish map[string]int // "file:func" -> earliest event-publish byte offset
}

var (
	hubPublishScanOnce sync.Once
	hubPublishScanData hubPublishScanResult
	hubPublishScanErr  error
)

// loadHubPublishScan type-checks pkg/hub and every existing guardScanSubdirs
// package once per test binary, extracts the lightweight publish/proxy/fanout
// call sites, and releases all AST and go/types memory before returning.
func loadHubPublishScan(t *testing.T) hubPublishScanResult {
	t.Helper()
	hubDir := findHubDir(t)
	hubPublishScanOnce.Do(func() {
		hubPublishScanData, hubPublishScanErr = runHubPublishScan(hubDir)
	})
	if hubPublishScanErr != nil {
		t.Fatalf("failed to scan hub packages for PublishUserMessage: %v", hubPublishScanErr)
	}
	return hubPublishScanData
}

func runHubPublishScan(hubDir string) (hubPublishScanResult, error) {
	prevGOGC := debug.SetGCPercent(25)
	defer func() {
		debug.SetGCPercent(prevGOGC)
		runtime.GC()
		debug.FreeOSMemory()
	}()

	dirs, err := guardScanDirs(hubDir)
	if err != nil {
		return hubPublishScanResult{}, fmt.Errorf("list guard scan dirs: %w", err)
	}
	patterns := make([]string, 0, len(dirs))
	for _, rel := range dirs {
		if rel == "." {
			patterns = append(patterns, ".")
		} else {
			patterns = append(patterns, "./"+filepath.ToSlash(rel))
		}
	}

	cfg := &packages.Config{
		Mode:  packages.NeedName | packages.NeedFiles | packages.NeedSyntax | packages.NeedTypes | packages.NeedTypesInfo,
		Dir:   hubDir,
		Env:   guardPackagesEnv(),
		Tests: false,
	}
	// pkgmove:scan-covers guardScanSubdirs
	// Type-checks pkg/hub and every existing guardScanSubdirs package via go/packages.
	pkgs, err := packages.Load(cfg, patterns...)
	if err != nil {
		return hubPublishScanResult{}, fmt.Errorf("packages.Load %v: %w", patterns, err)
	}
	var loadErrs []string
	for _, pkg := range pkgs {
		for _, e := range pkg.Errors {
			loadErrs = append(loadErrs, e.Error())
		}
	}
	if len(loadErrs) > 0 {
		return hubPublishScanResult{}, fmt.Errorf("package load errors: %s", strings.Join(loadErrs, "; "))
	}

	var hubTypesPkg *types.Package
	for _, pkg := range pkgs {
		if pkg.Name == "hub" && pkg.Types != nil {
			hubTypesPkg = pkg.Types
			break
		}
	}
	classifier, err := newPublishClassifier(hubTypesPkg)
	if err != nil {
		return hubPublishScanResult{}, err
	}

	res := hubPublishScanResult{
		firstPublish: make(map[string]int),
	}

	for i, pkg := range pkgs {
		if pkg.TypesInfo == nil || pkg.Fset == nil {
			pkgs[i] = nil
			continue
		}
		for _, f := range pkg.Syntax {
			filename := pkg.Fset.Position(f.Pos()).Filename
			rel, relErr := filepath.Rel(hubDir, filename)
			if relErr != nil {
				return hubPublishScanResult{}, fmt.Errorf("relative path for %s: %w", filename, relErr)
			}
			name := filepath.ToSlash(rel)
			ev, px, un := scanPublishUserMessage(pkg.Fset, f, pkg.TypesInfo, classifier, name)
			res.sites = append(res.sites, ev...)
			res.proxyCalls = append(res.proxyCalls, px...)
			res.unclassified = append(res.unclassified, un...)

			for _, s := range ev {
				key := name + ":" + s.funcName
				if off, seen := res.firstPublish[key]; !seen || s.offset < off {
					res.firstPublish[key] = s.offset
				}
			}
			res.fanouts = append(res.fanouts, scanFanoutCalls(pkg.Fset, f, name)...)
		}
		// Release per-package AST and go/types graphs immediately so the
		// deferred GC + FreeOSMemory returns the heap to the OS before
		// subsequent shard tests run.
		pkg.Syntax = nil
		pkg.TypesInfo = nil
		pkg.Types = nil
		pkg.Fset = nil
		pkgs[i] = nil
	}
	pkgs = nil
	classifier = nil
	return res, nil
}

func scanFanoutCalls(fset *token.FileSet, f *ast.File, name string) []fanoutSite {
	var fanouts []fanoutSite
	ast.Inspect(f, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := unwrapParens(call.Fun).(*ast.SelectorExpr)
		if !ok {
			return true
		}
		switch sel.Sel.Name {
		case "fanOutThreadMessageToMembersAsync", "recordThreadMembersThenFanOutAsync", "recordThreadMembersThenFanOutStagedAsync", "memberFanout":
			pos := fset.Position(call.Pos())
			fn := enclosingFuncName(fset, f, pos.Offset)
			fanouts = append(fanouts, fanoutSite{file: name, fn: fn, offset: pos.Offset, line: pos.Line})
		}
		return true
	})
	return fanouts
}

// publishClassifier resolves PublishUserMessage calls against the hub
// package's EventPublisher interface and MessageBrokerProxy named type.
type publishClassifier struct {
	eventPublisher *types.Interface
	brokerProxy    *types.Named
}

func newPublishClassifier(hubPkg *types.Package) (*publishClassifier, error) {
	if hubPkg == nil {
		return nil, fmt.Errorf("hub package is nil")
	}
	scope := hubPkg.Scope()
	epObj := scope.Lookup("EventPublisher")
	if epObj == nil {
		return nil, fmt.Errorf("EventPublisher not found in %s", hubPkg.Path())
	}
	epIface, ok := epObj.Type().Underlying().(*types.Interface)
	if !ok {
		return nil, fmt.Errorf("EventPublisher in %s has underlying type %T, want *types.Interface", hubPkg.Path(), epObj.Type().Underlying())
	}
	bpObj := scope.Lookup("MessageBrokerProxy")
	if bpObj == nil {
		return nil, fmt.Errorf("MessageBrokerProxy not found in %s", hubPkg.Path())
	}
	bpNamed, ok := bpObj.Type().(*types.Named)
	if !ok {
		return nil, fmt.Errorf("MessageBrokerProxy in %s has type %T, want *types.Named", hubPkg.Path(), bpObj.Type())
	}
	return &publishClassifier{
		eventPublisher: epIface,
		brokerProxy:    bpNamed,
	}, nil
}

func unwrapParens(expr ast.Expr) ast.Expr {
	for {
		p, ok := expr.(*ast.ParenExpr)
		if !ok {
			return expr
		}
		expr = p.X
	}
}

// scanPublishUserMessage finds, in one type-checked file, every event publish
// call (receiver implements EventPublisher), every non-event PublishUserMessage
// call (distinguishing *MessageBrokerProxy calls from calls on unrelated
// types), and every PublishUserMessage selector that is not the function of a
// call (a method value such as f := s.events.PublishUserMessage, or a method
// expression), which a call-based scan could not see and so is reported as
// unclassified ("file:func (line N)").
func scanPublishUserMessage(fset *token.FileSet, f *ast.File, info *types.Info, classifier *publishClassifier, name string) (events []publishCallSite, proxies []proxyCall, unclassified []string) {
	calledFuns := map[ast.Expr]bool{}
	ast.Inspect(f, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.CallExpr:
			// Pre-order: a call is visited before its Fun, so the selector
			// check below already knows which selectors are called (including
			// parenthesised calls like (s.events.PublishUserMessage)(...)).
			fun := unwrapParens(x.Fun)
			calledFuns[fun] = true
			kind, recvType := classifier.classifyCall(info, x)
			if kind == publishCallNone {
				return true
			}
			pos := fset.Position(x.Pos())
			funcName := enclosingFuncName(fset, f, pos.Offset)
			if kind == publishCallEvent {
				events = append(events, publishCallSite{file: name, line: pos.Line, offset: pos.Offset, funcName: funcName, target: "publish"})
				return true
			}
			receiver := ""
			if sel, ok := fun.(*ast.SelectorExpr); ok {
				receiver = types.ExprString(sel.X)
			}
			recvTypeStr := "<unknown>"
			if recvType != nil {
				recvTypeStr = types.TypeString(recvType, func(p *types.Package) string {
					if p == nil {
						return ""
					}
					return p.Name()
				})
			}
			proxies = append(proxies, proxyCall{
				key:      proxyCallKey{file: name, funcName: funcName, receiver: receiver},
				line:     pos.Line,
				isProxy:  kind == publishCallProxy,
				recvType: recvTypeStr,
			})
		case *ast.SelectorExpr:
			if x.Sel.Name == "PublishUserMessage" && !calledFuns[x] {
				pos := fset.Position(x.Pos())
				unclassified = append(unclassified, fmt.Sprintf("%s:%s (line %d)", name, enclosingFuncName(fset, f, pos.Offset), pos.Line))
			}
		}
		return true
	})
	return events, proxies, unclassified
}

// checkProxyCalls compares the non-event PublishUserMessage calls found
// with the expected broker proxy ones (key -> exact count) and returns one
// error per difference: a call whose receiver is not *MessageBrokerProxy
// (publishCallOther), a broker proxy call whose file, function and receiver
// is not listed, a listed call that occurs a different number of times, or
// one that is missing.
func checkProxyCalls(found []proxyCall, expected map[proxyCallKey]int) []string {
	type otherKey struct {
		proxyCallKey
		recvType string
	}
	proxyLines := map[proxyCallKey][]int{}
	otherLines := map[otherKey][]int{}
	for _, c := range found {
		if c.isProxy {
			proxyLines[c.key] = append(proxyLines[c.key], c.line)
		} else {
			ok := otherKey{proxyCallKey: c.key, recvType: c.recvType}
			otherLines[ok] = append(otherLines[ok], c.line)
		}
	}
	var errs []string
	for key, ls := range otherLines {
		errs = append(errs, fmt.Sprintf("unclassified PublishUserMessage call at %s:%s on receiver %q (type %s, lines %v): "+
			"receiver is neither EventPublisher nor *MessageBrokerProxy. "+
			"Add it to guarded (as an event publish) or to proxyExcluded.", key.file, key.funcName, key.receiver, key.recvType, ls))
	}
	for key, ls := range proxyLines {
		want, listed := expected[key]
		switch {
		case !listed:
			errs = append(errs, fmt.Sprintf("unclassified PublishUserMessage call at %s:%s on receiver %q (lines %v): "+
				"broker proxy call is not listed in proxyExcluded.", key.file, key.funcName, key.receiver, ls))
		case len(ls) != want:
			errs = append(errs, fmt.Sprintf("broker proxy call %s:%s on receiver %q occurs %d times (lines %v), "+
				"proxyExcluded expects exactly %d.", key.file, key.funcName, key.receiver, len(ls), ls, want))
		}
	}
	for key := range expected {
		if len(proxyLines[key]) == 0 {
			errs = append(errs, fmt.Sprintf("broker proxy call %s:%s on receiver %q is listed in proxyExcluded but was "+
				"not found in source. The function may have been renamed, moved, or deleted.", key.file, key.funcName, key.receiver))
		}
	}
	sort.Strings(errs)
	return errs
}

// publishCallKind classifies a call for the persisted-row scanners.
type publishCallKind int

const (
	// publishCallNone: not a PublishUserMessage call.
	publishCallNone publishCallKind = iota
	// publishCallEvent: EventPublisher.PublishUserMessage (receiver implements EventPublisher).
	publishCallEvent
	// publishCallProxy: (*MessageBrokerProxy).PublishUserMessage.
	publishCallProxy
	// publishCallOther: any other PublishUserMessage call (for example a
	// same-named method on an unrelated type, a bare function call, or a
	// selector whose receiver type could not be resolved).
	publishCallOther
)

// classifyCall classifies every call named PublishUserMessage by its resolved
// receiver type in go/types:
//   - receiver implements EventPublisher (EventPublisher itself, *eventBuilder,
//     noopEventPublisher, or any wrapper/interface implementing EventPublisher)
//     -> publishCallEvent;
//   - receiver is *MessageBrokerProxy (or MessageBrokerProxy)
//     -> publishCallProxy;
//   - any other PublishUserMessage call (bare function, unrelated receiver
//     type, or unresolved selection) -> publishCallOther.
func (c *publishClassifier) classifyCall(info *types.Info, call *ast.CallExpr) (publishCallKind, types.Type) {
	fun := unwrapParens(call.Fun)
	switch fn := fun.(type) {
	case *ast.Ident:
		if fn.Name == "PublishUserMessage" {
			return publishCallOther, nil
		}
		return publishCallNone, nil
	case *ast.SelectorExpr:
		if fn.Sel.Name != "PublishUserMessage" {
			return publishCallNone, nil
		}
		recvType := selectionReceiverType(info, fn)
		return c.classifyReceiverType(recvType), recvType
	}
	return publishCallNone, nil
}

func selectionReceiverType(info *types.Info, sel *ast.SelectorExpr) types.Type {
	if info == nil || sel == nil {
		return nil
	}
	s := info.Selections[sel]
	if s == nil {
		return nil
	}
	if s.Kind() != types.MethodVal && s.Kind() != types.MethodExpr {
		return nil
	}
	return s.Recv()
}

func (c *publishClassifier) classifyReceiverType(recvType types.Type) publishCallKind {
	if recvType == nil || c == nil {
		return publishCallOther
	}
	if c.isEventPublisher(recvType) {
		return publishCallEvent
	}
	if c.isBrokerProxy(recvType) {
		return publishCallProxy
	}
	return publishCallOther
}

func (c *publishClassifier) isEventPublisher(t types.Type) bool {
	if t == nil || c.eventPublisher == nil {
		return false
	}
	t = types.Unalias(t)
	if types.Implements(t, c.eventPublisher) {
		return true
	}
	if _, isPtr := t.(*types.Pointer); !isPtr {
		if _, isIface := t.Underlying().(*types.Interface); !isIface {
			if types.Implements(types.NewPointer(t), c.eventPublisher) {
				return true
			}
		}
	}
	return false
}

func (c *publishClassifier) isBrokerProxy(t types.Type) bool {
	if t == nil || c.brokerProxy == nil {
		return false
	}
	t = types.Unalias(t)
	if ptr, ok := t.(*types.Pointer); ok {
		t = types.Unalias(ptr.Elem())
	}
	return types.Identical(t, c.brokerProxy)
}

// persistedRowDisambiguationSuffixes returns candidate suffixes for multi-call
// functions containing enumerated persisted-row effect calls. The target
// parameter indicates whether this is a "publish" or "notify" call. The
// mapping is hard-coded for known cases.
func persistedRowDisambiguationSuffixes(file, fn, target string, idx, total int) []string {
	switch {
	case file == "handlers_chat_v2.go" && fn == "sendAgentRouted" && target == "publish" && total == 5:
		switch idx {
		case 0:
			return []string{"interrupted"}
		case 1:
			return []string{"pending"}
		case 2:
			return []string{"queue_full"}
		case 3:
			return []string{"primary"}
		case 4:
			return []string{"mention"}
		}
	case file == "handlers_agent_messaging.go" && fn == "handleGroupMessage" && target == "publish" && total == 2:
		if idx == 0 {
			return []string{"agent"}
		}
		return []string{"user"}
	}
	return nil
}

// TestMemberFanoutFollowsPublish pins the member fan-out effect, which
// sends a stored message to members' user subjects: every call
// (fanOutThreadMessageToMembersAsync, recordThreadMembersThenFanOutAsync,
// or the broker proxy's memberFanout hook) must be in a listed function and
// come after a PublishUserMessage call in that function, so it only runs
// for a message whose persisted-row publish is already guarded by
// TestPersistedRowEffectEnumeration. A new call site fails here until it is
// reviewed and listed.
func TestMemberFanoutFollowsPublish(t *testing.T) {
	allowed := map[string]bool{
		"handlers_chat_v2.go:sendAgentRouted":                    true,
		"handlers_chat_v2.go:sendHumanToHuman":                   true,
		"handlers_agent_messaging.go:handleAgentOutboundMessage": true,
		"messagebroker.go:deliverToUser":                         true,
		"decisions_answer.go:publishDecisionResponse":            true,
		"decisions_batch.go:publishDecisionResponseSet":          true,
	}

	scan := loadHubPublishScan(t)
	found := make(map[string]bool)
	for _, site := range scan.fanouts {
		key := site.file + ":" + site.fn
		found[key] = true
		if !allowed[key] {
			t.Errorf("unlisted member fan-out call at %s (line %d)", key, site.line)
			continue
		}
		if off, ok := scan.firstPublish[key]; !ok || off > site.offset {
			t.Errorf("member fan-out at %s (line %d) does not follow a PublishUserMessage call", key, site.line)
		}
	}
	for key := range allowed {
		if !found[key] {
			t.Errorf("listed member fan-out site %s no longer exists; update the list", key)
		}
	}
}

// typeCheckPublishFixture parses and type-checks a self-contained synthetic
// package hub fixture with go/types, returning the file set, AST, type info,
// and publishClassifier.
func typeCheckPublishFixture(t *testing.T, filename, src string) (*token.FileSet, *ast.File, *types.Info, *publishClassifier) {
	t.Helper()
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, filename, src, 0)
	if err != nil {
		t.Fatalf("parse fixture %s: %v", filename, err)
	}
	info := &types.Info{
		Types:      make(map[ast.Expr]types.TypeAndValue),
		Defs:       make(map[*ast.Ident]types.Object),
		Uses:       make(map[*ast.Ident]types.Object),
		Selections: make(map[*ast.SelectorExpr]*types.Selection),
	}
	conf := types.Config{}
	pkg, err := conf.Check("hub", fset, []*ast.File{f}, info)
	if err != nil {
		t.Fatalf("type-check fixture %s: %v", filename, err)
	}
	classifier, err := newPublishClassifier(pkg)
	if err != nil {
		t.Fatalf("newPublishClassifier(%s): %v", filename, err)
	}
	return fset, f, info, classifier
}

// TestClassifyPublishUserMessageCall pins how the persisted-row scanners
// classify PublishUserMessage calls by receiver type:
//   - any receiver whose type implements EventPublisher (regardless of
//     variable name, including renamed aliases, concrete *eventBuilder,
//     method expressions, and parenthesised calls) -> publishCallEvent;
//   - *MessageBrokerProxy (and MessageBrokerProxy) -> publishCallProxy;
//   - any other PublishUserMessage call (same-named method on an unrelated
//     type, even if the variable is named `events` or `bp`, or a bare
//     function) -> publishCallOther;
//   - other methods -> publishCallNone.
func TestClassifyPublishUserMessageCall(t *testing.T) {
	const src = `package hub

type EventPublisher interface {
	PublishUserMessage(a, b, c, d int, opts ...int)
	PublishChatMemberMessage(a, b, c, d, e int)
	PublishUserNotification(a, b int)
}

type eventBuilder struct{}

func (*eventBuilder) PublishUserMessage(a, b, c, d int, opts ...int) {}
func (*eventBuilder) PublishChatMemberMessage(a, b, c, d, e int)     {}
func (*eventBuilder) PublishUserNotification(a, b int)               {}

type noopEventPublisher struct{}

func (noopEventPublisher) PublishUserMessage(a, b, c, d int, opts ...int) {}
func (noopEventPublisher) PublishChatMemberMessage(a, b, c, d, e int)     {}
func (noopEventPublisher) PublishUserNotification(a, b int)               {}

type MessageBrokerProxy struct {
	events EventPublisher
}

func (*MessageBrokerProxy) PublishUserMessage(a, b, c, d int) error { return nil }

type Server struct {
	events EventPublisher
}

type NotificationDispatcher struct {
	events      EventPublisher
	brokerProxy *MessageBrokerProxy
}

// unrelatedPublisher has a same-named 4-arg PublishUserMessage method but does
// NOT implement EventPublisher and is NOT *MessageBrokerProxy.
type unrelatedPublisher struct{}

func (*unrelatedPublisher) PublishUserMessage(a, b, c, d int) {}

func PublishUserMessage(a, b, c, d int) {}

func exercise(
	s *Server,
	p *MessageBrokerProxy,
	nd *NotificationDispatcher,
	bp *MessageBrokerProxy,
	ep EventPublisher,
	eb *eventBuilder,
	noop noopEventPublisher,
	unrelated *unrelatedPublisher,
) {
	s.events.PublishUserMessage(1, 2, 3, 4)
	p.events.PublishUserMessage(1, 2, 3, 4)
	nd.events.PublishUserMessage(1, 2, 3, 4)
	s.events.PublishUserMessage(1, 2, 3, 4, 5)
	(s.events.PublishUserMessage)(1, 2, 3, 4)
	ep.PublishUserMessage(1, 2, 3, 4)
	eb.PublishUserMessage(1, 2, 3, 4)
	noop.PublishUserMessage(1, 2, 3, 4)
	(*eventBuilder).PublishUserMessage(eb, 1, 2, 3, 4)
	bp.PublishUserMessage(1, 2, 3, 4)
	p.PublishUserMessage(1, 2, 3, 4)
	nd.brokerProxy.PublishUserMessage(1, 2, 3, 4)
	(bp.PublishUserMessage)(1, 2, 3, 4)
	// Same-named method on an unrelated type even when variable is named events or bp:
	// name-based classification would misclassify these as EventPublisher / proxy.
	events := unrelated
	events.PublishUserMessage(1, 2, 3, 4)
	PublishUserMessage(1, 2, 3, 4)
	s.events.PublishChatMemberMessage(1, 2, 3, 4, 5)
	s.events.PublishUserNotification(1, 2)
}
`
	fset, f, info, classifier := typeCheckPublishFixture(t, "classify_fixture.go", src)

	wantOrder := []struct {
		expr string
		kind publishCallKind
	}{
		{"s.events.PublishUserMessage(1, 2, 3, 4)", publishCallEvent},
		{"p.events.PublishUserMessage(1, 2, 3, 4)", publishCallEvent},
		{"nd.events.PublishUserMessage(1, 2, 3, 4)", publishCallEvent},
		{"s.events.PublishUserMessage(1, 2, 3, 4, 5)", publishCallEvent},
		{"(s.events.PublishUserMessage)(1, 2, 3, 4)", publishCallEvent},
		{"ep.PublishUserMessage(1, 2, 3, 4)", publishCallEvent},
		{"eb.PublishUserMessage(1, 2, 3, 4)", publishCallEvent},
		{"noop.PublishUserMessage(1, 2, 3, 4)", publishCallEvent},
		{"(*eventBuilder).PublishUserMessage(eb, 1, 2, 3, 4)", publishCallEvent},
		{"bp.PublishUserMessage(1, 2, 3, 4)", publishCallProxy},
		{"p.PublishUserMessage(1, 2, 3, 4)", publishCallProxy},
		{"nd.brokerProxy.PublishUserMessage(1, 2, 3, 4)", publishCallProxy},
		{"(bp.PublishUserMessage)(1, 2, 3, 4)", publishCallProxy},
		{"events.PublishUserMessage(1, 2, 3, 4)", publishCallOther},
		{"PublishUserMessage(1, 2, 3, 4)", publishCallOther},
		{"s.events.PublishChatMemberMessage(1, 2, 3, 4, 5)", publishCallNone},
		{"s.events.PublishUserNotification(1, 2)", publishCallNone},
	}

	var calls []*ast.CallExpr
	ast.Inspect(f, func(n ast.Node) bool {
		if fn, ok := n.(*ast.FuncDecl); ok && fn.Name.Name == "exercise" {
			ast.Inspect(fn.Body, func(bn ast.Node) bool {
				if c, ok := bn.(*ast.CallExpr); ok {
					calls = append(calls, c)
				}
				return true
			})
			return false
		}
		return true
	})

	if len(calls) != len(wantOrder) {
		t.Fatalf("found %d calls in exercise(), want %d", len(calls), len(wantOrder))
	}
	for i, want := range wantOrder {
		got, _ := classifier.classifyCall(info, calls[i])
		if got != want.kind {
			pos := fset.Position(calls[i].Pos())
			t.Errorf("line %d (%s): classifyCall = %v, want %v", pos.Line, want.expr, got, want.kind)
		}
	}
}

// TestScanPublishUserMessageFixtures runs the type-based scanner and the
// broker proxy check over fixture source, pinning both the original guard
// invariants and the improvements over name-based matching:
//   - a renamed receiver variable holding EventPublisher (pub := s.events) is
//     classified as an event publish (not misclassified as non-event);
//   - rebinding a listed proxy receiver name (bp) to EventPublisher inside a
//     proxyExcluded function is classified as an event publish and does NOT
//     satisfy proxyExcluded (closes ptone/scion#4355 rebinding gap);
//   - a same-named method on an unrelated type held in a variable named
//     `events` is NOT misclassified as an event publish, and instead is
//     reported as unclassified;
//   - a parenthesised event publish call (s.events.PublishUserMessage)(...) is
//     classified as an event publish rather than an unclassified selector;
//   - a second call on a listed proxy receiver is counted, not collapsed;
//   - a missing listed proxy call is reported;
//   - uncalled method values and method expressions are reported as
//     unclassified.
func TestScanPublishUserMessageFixtures(t *testing.T) {
	const src = `package hub

type EventPublisher interface {
	PublishUserMessage(a, b, c, d int, opts ...int)
}

type eventBuilder struct{}

func (*eventBuilder) PublishUserMessage(a, b, c, d int, opts ...int) {}

type MessageBrokerProxy struct{}

func (*MessageBrokerProxy) PublishUserMessage(a, b, c, d int) error { return nil }

type Server struct {
	events EventPublisher
}

type unrelatedType struct{}

func (*unrelatedType) PublishUserMessage(a, b, c, d int) {}

func (s *Server) handleAgentOutboundMessage(bp *MessageBrokerProxy) {
	bp.PublishUserMessage(1, 2, 3, 4)
	pub := s.events
	pub.PublishUserMessage(1, 2, 3, 4)
	(s.events.PublishUserMessage)(1, 2, 3, 4)
}

// reboundProxyName demonstrates the ptone/scion#4355 gap: bp is listed in
// proxyExcluded for this function, but bp is actually an EventPublisher.
func (s *Server) reboundProxyName() {
	bp := s.events
	bp.PublishUserMessage(1, 2, 3, 4)
}

// unrelatedNamedEvents demonstrates a name-based false positive: the receiver
// variable is named "events" with 4 args, but its type is unrelatedType.
func unrelatedNamedEvents(u *unrelatedType) {
	events := u
	events.PublishUserMessage(1, 2, 3, 4)
}

func (p *MessageBrokerProxy) PublishToGroup() {
	p.PublishUserMessage(1, 2, 3, 4)
	p.PublishUserMessage(1, 2, 3, 4)
}

func (s *Server) methodValue() {
	f := s.events.PublishUserMessage
	f(1, 2, 3, 4)
}

func methodExpr() {
	g := (*eventBuilder).PublishUserMessage
	_ = g
}
`
	fset, f, info, classifier := typeCheckPublishFixture(t, "fixture.go", src)
	events, proxies, unclassified := scanPublishUserMessage(fset, f, info, classifier, "fixture.go")

	// Event publish sites: pub.PublishUserMessage, (s.events.PublishUserMessage),
	// and rebound bp.PublishUserMessage.
	// Notably, unrelatedNamedEvents's `events.PublishUserMessage` is NOT here.
	var gotEvents []string
	for _, ev := range events {
		gotEvents = append(gotEvents, fmt.Sprintf("%s:%d", ev.funcName, ev.line))
	}
	wantEvents := []string{
		"handleAgentOutboundMessage:26",
		"handleAgentOutboundMessage:27",
		"reboundProxyName:34",
	}
	if strings.Join(gotEvents, "|") != strings.Join(wantEvents, "|") {
		t.Errorf("event publish sites = %v, want %v", gotEvents, wantEvents)
	}

	// Only uncalled methodValue and methodExpr selectors are unclassified;
	// parenthesised (s.events.PublishUserMessage)(...) is NOT unclassified.
	wantUnclassified := []string{
		"fixture.go:methodValue (line 50)",
		"fixture.go:methodExpr (line 55)",
	}
	if strings.Join(unclassified, "|") != strings.Join(wantUnclassified, "|") {
		t.Errorf("unclassified = %v, want %v", unclassified, wantUnclassified)
	}

	expected := map[proxyCallKey]int{
		{"fixture.go", "handleAgentOutboundMessage", "bp"}:  1,
		{"fixture.go", "reboundProxyName", "bp"}:            1,
		{"fixture.go", "PublishToGroup", "p"}:               1,
		{"fixture.go", "publishToBroker", "nd.brokerProxy"}: 1,
	}
	errs := strings.Join(checkProxyCalls(proxies, expected), "\n")
	for _, want := range []string{
		// Rebinding bp to EventPublisher does not satisfy proxyExcluded for reboundProxyName.
		`broker proxy call fixture.go:reboundProxyName on receiver "bp" is listed in proxyExcluded but was not found`,
		// Unrelated type named "events" is reported as unclassified with its type.
		`unclassified PublishUserMessage call at fixture.go:unrelatedNamedEvents on receiver "events" (type *hub.unrelatedType, lines [41])`,
		// A second call on a listed receiver is counted, not collapsed.
		`broker proxy call fixture.go:PublishToGroup on receiver "p" occurs 2 times (lines [45 46])`,
		// A listed call that is gone is reported.
		`broker proxy call fixture.go:publishToBroker on receiver "nd.brokerProxy" is listed in proxyExcluded but was not found`,
	} {
		if !strings.Contains(errs, want) {
			t.Errorf("checkProxyCalls errors missing %q; got:\n%s", want, errs)
		}
	}
	if strings.Contains(errs, `handleAgentOutboundMessage`) {
		t.Errorf("the listed bp call in handleAgentOutboundMessage must pass; got:\n%s", errs)
	}

	// The real proxy calls pass exactly.
	if errs := checkProxyCalls([]proxyCall{
		{key: proxyCallKey{"fixture.go", "handleAgentOutboundMessage", "bp"}, line: 24, isProxy: true, recvType: "*hub.MessageBrokerProxy"},
		{key: proxyCallKey{"fixture.go", "reboundProxyName", "bp"}, line: 34, isProxy: true, recvType: "*hub.MessageBrokerProxy"},
		{key: proxyCallKey{"fixture.go", "PublishToGroup", "p"}, line: 45, isProxy: true, recvType: "*hub.MessageBrokerProxy"},
		{key: proxyCallKey{"fixture.go", "publishToBroker", "nd.brokerProxy"}, line: 60, isProxy: true, recvType: "*hub.MessageBrokerProxy"},
	}, expected); len(errs) != 0 {
		t.Errorf("an exact match must pass; got %v", errs)
	}
}
