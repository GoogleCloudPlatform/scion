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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/hubfire"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// dispatchClassGuardAllowed pins every non-test pkg/hub site that compares
// against store.TriggerActionDispatchAgent / "dispatch_agent", or embeds
// dispatch_agent or message (complement-set risk, ptone/scion#10795 R5) in an
// ActionTypes filter. Any new authority, safety, limits, or claim branch MUST
// use trigger.ActionIsDispatchClass / actionSpecIsDispatchClass instead of
// adding a type-keyed check (ptone/scion#10795, 994-rescope §6.13).
var dispatchClassGuardAllowed = map[seamCallerSite]string{
	// Predicate definitions themselves.
	{file: "pkg/hub/trigger/source_policy.go", fn: "ActionIsDispatchClass"}:                 "canonical dispatch-class predicate definition",
	{file: "pkg/hub/triggerhandlers/handlers_triggers.go", fn: "actionSpecIsDispatchClass"}: "authoring TriggerActionSpec twin of ActionIsDispatchClass",

	// SQL prefilter complement-set sites (must filter out dispatch-class message actions in Go).
	{file: "pkg/hub/triggerhandlers/trigger_creator_pause.go", fn: "(triggerService).pauseTriggersTargetingAgent"}: "SQL prefilter lists message triggers; triggerTargetsAgent skips dispatch-class message actions via trigger.ActionIsDispatchClass",

	// Trigger authoring dispatch switches (payload decoding & per-type validation).
	{file: "pkg/hub/triggerhandlers/handlers_triggers.go", fn: "(triggerService).authorizeTriggerActionSpecs"}:  "routes dispatch_agent specs to dispatch_agent authoring validator; message case handles offline=start separately",
	{file: "pkg/hub/triggerhandlers/handlers_triggers.go", fn: "validateTriggerActionCrossFields"}:              "per-action-type cross-field schema validation switch",
	{file: "pkg/hub/triggerhandlers/handlers_triggers.go", fn: "(triggerService).authorizeStoredTriggerAction"}: "routes stored dispatch_agent actions on resume; message case handles offline=start separately",
	{file: "pkg/hub/triggerhandlers/handlers_triggers.go", fn: "(triggerService).updateTriggerCore"}:            "validates action.type enum membership on trigger PATCH",
	{file: "pkg/hub/rule_proposals.go", fn: "validateTriggerActionSpecsSubmissionOnly"}:                         "validates action.type enum membership on rule proposal submission",

	// Presentation, simulation, render, metrics, and error sanitization.
	{file: "pkg/hub/triggerhandlers/handlers_trigger_simulate.go", fn: "summarizeActionPreviewNote"}:   "presentation-only action preview summary switch",
	{file: "pkg/hub/triggerhandlers/handlers_trigger_render.go", fn: "(triggerService).renderTrigger"}: "decodes DispatchAgentEventPayload for dry-run template render",
	{file: "pkg/hub/triggerhandlers/trigger_response.go", fn: "buildTriggerActionSpec"}:                "decodes DispatchAgentEventPayload into API TriggerActionSpec",
	{file: "pkg/hub/trigger_metrics.go", fn: "normalizeTriggerActionLabel"}:                            "normalizes Prometheus action_type metric label cardinality",
	{file: "pkg/hub/trigger_dispatch.go", fn: "sanitizeTriggerFireError"}:                              "presentation/error-text: fallback generic error text switch per action type (HeadlessMissingEnvError/scheduleBlockedAgentError passthrough uses trigger.ActionIsDispatchClass)",
	{file: "pkg/hub/firecore_action.go", fn: "fireAuthorityRefusalText"}:                               "formats scheduled-event refusal text for dispatch_agent schedules",

	// Scheduled events & schedules (separate feature's eventType values, not trigger actions).
	{file: "pkg/hub/raw_tombstone.go", fn: "(*Server).validateScheduledEventPayloadJSON"}:               "validates scheduled-event payload JSON by eventType",
	{file: "pkg/hub/scheduler/handlers_scheduled_events.go", fn: "(Service).CreateScheduledEvent"}:      "scheduled-event create handler (eventType, not trigger action)",
	{file: "pkg/hub/scheduler/handlers_scheduled_exec.go", fn: "(Service).ScheduledEventTypeSupported"}: "scheduled-event type allowlist",
	{file: "pkg/hub/scheduler/handlers_schedules.go", fn: "(Service).CreateSchedule"}:                   "schedule create handler (eventType, not trigger action)",
	{file: "pkg/hub/scheduler/handlers_schedules.go", fn: "(Service).UpdateSchedule"}:                   "schedule update handler (eventType, not trigger action)",
	{file: "pkg/hub/scheduler/handlers_schedules.go", fn: "(Service).ResumeSchedule"}:                   "schedule resume handler (eventType, not trigger action)",
	{file: "pkg/hub/scheduler/handlers_schedules.go", fn: "(Service).RunScheduleNow"}:                   "schedule run-now handler (eventType, not trigger action)",
}

// TestDispatchClassGuard_NoRawDispatchAgentChecks scans non-test Go files under
// pkg/hub for type-keyed comparisons against store.TriggerActionDispatchAgent or
// "dispatch_agent" (in ==/!=, switch case clauses, or ActionTypes composite
// literals) and fails on any site outside dispatchClassGuardAllowed.
func TestDispatchClassGuard_NoRawDispatchAgentChecks(t *testing.T) {
	root := c1FindRepoRoot(t)
	hubRoot := filepath.Join(root, "pkg", "hub")

	violations, observed, filesScanned, err := scanTreeForRawDispatchAgentChecks(root, hubRoot, dispatchClassGuardAllowed)
	if err != nil {
		t.Fatalf("scanning %s: %v", hubRoot, err)
	}
	if filesScanned == 0 {
		t.Fatal("dispatch-class guard scanned 0 production .go files")
	}

	// Ensure every allowlisted entry is actually observed so stale entries fail loudly.
	for site := range dispatchClassGuardAllowed {
		if observed[site] == 0 {
			violations = append(violations, fmt.Sprintf(
				"stale allowlist entry %s (%s): 0 references observed",
				site.file, site.fn,
			))
		}
	}

	if len(violations) > 0 {
		sort.Strings(violations)
		t.Fatalf("dispatch-class guard violations (use trigger.ActionIsDispatchClass / actionSpecIsDispatchClass or add justified allowlist entry):\n%s",
			strings.Join(violations, "\n"))
	}

	t.Run("self_test", func(t *testing.T) {
		tmpRoot := t.TempDir()
		fixturePath := filepath.Join(tmpRoot, "pkg", "hub", "sample.go")
		if err := os.MkdirAll(filepath.Dir(fixturePath), 0o755); err != nil {
			t.Fatal(err)
		}
		src := `package hub

func badBinaryConst(t string) bool {
	return t == store.TriggerActionDispatchAgent // WANT
}

func badBinaryLit(t string) bool {
	return t != "dispatch_agent" // WANT
}

func badSwitchCase(t string) bool {
	switch t {
	case store.TriggerActionDispatchAgent: // WANT
		return true
	}
	return false
}

func badActionTypesFilter() any {
	return store.TriggerFilter{
		ActionTypes: []string{store.TriggerActionDispatchAgent, store.TriggerActionExec}, // WANT
	}
}

func badComplementActionTypesFilter() any {
	return store.TriggerFilter{
		ActionTypes: []string{store.TriggerActionMessage, store.TriggerActionExec}, // WANT
	}
}

func badCallArg(acts []store.TriggerAction) bool {
	return actionsHasType(acts, store.TriggerActionDispatchAgent) // WANT
}

func badCallArgLit(t string) bool {
	return strings.EqualFold(t, "dispatch_agent") // WANT
}

func goodPredicate(a store.TriggerAction) bool {
	return trigger.ActionIsDispatchClass(a)
}

func allowlistedSite(t string) bool {
	return t == store.TriggerActionDispatchAgent
}
`
		if err := os.WriteFile(fixturePath, []byte(src), 0o600); err != nil {
			t.Fatal(err)
		}

		// Collect every // WANT line number from the fixture.
		wantLines := make(map[int]bool)
		for idx, line := range strings.Split(src, "\n") {
			if strings.Contains(line, "// WANT") {
				wantLines[idx+1] = true
			}
		}
		if len(wantLines) != 7 {
			t.Fatalf("expected 7 // WANT lines in self_test fixture, got %d", len(wantLines))
		}

		allow := map[seamCallerSite]string{
			{file: "pkg/hub/sample.go", fn: "allowlistedSite"}: "test allowlist",
		}
		gotViolations, gotObserved, scanned, err := scanTreeForRawDispatchAgentChecks(tmpRoot, filepath.Join(tmpRoot, "pkg", "hub"), allow)
		if err != nil {
			t.Fatalf("self_test scan error: %v", err)
		}
		if scanned != 1 {
			t.Fatalf("self_test scanned %d files, want 1", scanned)
		}
		if gotObserved[seamCallerSite{file: "pkg/hub/sample.go", fn: "allowlistedSite"}] != 1 {
			t.Fatalf("expected allowlistedSite to be observed once, got %d",
				gotObserved[seamCallerSite{file: "pkg/hub/sample.go", fn: "allowlistedSite"}])
		}

		gotLines := make(map[int]bool)
		for _, v := range gotViolations {
			// Format: "pkg/hub/sample.go:<line> (<fn>): ..."
			colonIdx := strings.Index(v, ":")
			spaceIdx := strings.Index(v, " ")
			if colonIdx < 0 || spaceIdx < colonIdx {
				t.Fatalf("unexpected violation format: %q", v)
			}
			ln, err := strconv.Atoi(v[colonIdx+1 : spaceIdx])
			if err != nil {
				t.Fatalf("parse line in %q: %v", v, err)
			}
			gotLines[ln] = true
		}

		for ln := range wantLines {
			if !gotLines[ln] {
				t.Errorf("self_test missed expected violation on line %d (got violations: %v)", ln, gotViolations)
			}
		}
		for ln := range gotLines {
			if !wantLines[ln] {
				t.Errorf("self_test reported unexpected violation on line %d (got violations: %v)", ln, gotViolations)
			}
		}
	})
}

func scanTreeForRawDispatchAgentChecks(
	repoRoot, scanRoot string,
	allowed map[seamCallerSite]string,
) (violations []string, observed map[seamCallerSite]int, filesScanned int, err error) {
	observed = make(map[seamCallerSite]int)
	fset := token.NewFileSet()

	// pkgmove:scan-covers pkg/hub/...
	// recursive walk of pkg/hub (non-test files, skipping only testdata): covers pkg/hub, pkg/hub/trigger, and every subdirectory below pkg/hub.
	walkErr := filepath.WalkDir(scanRoot, func(path string, d fs.DirEntry, wErr error) error {
		if wErr != nil {
			return wErr
		}
		if d.IsDir() {
			if d.Name() == "testdata" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(d.Name(), ".go") || strings.HasSuffix(d.Name(), "_test.go") {
			return nil
		}
		filesScanned++

		rel, rErr := filepath.Rel(repoRoot, path)
		if rErr != nil {
			return rErr
		}
		rel = filepath.ToSlash(rel)

		f, pErr := parser.ParseFile(fset, path, nil, 0)
		if pErr != nil {
			return fmt.Errorf("parse %s: %w", rel, pErr)
		}

		recordSite := func(pos token.Pos, fnName, detail string) {
			site := seamCallerSite{file: rel, fn: fnName}
			if _, ok := allowed[site]; ok {
				observed[site]++
				return
			}
			p := fset.Position(pos)
			violations = append(violations, fmt.Sprintf("%s:%d (%s): %s", rel, p.Line, fnName, detail))
		}

		for _, decl := range f.Decls {
			fd, ok := decl.(*ast.FuncDecl)
			if !ok || fd.Body == nil {
				continue
			}
			fnName := dispatchGuardFuncName(fd)
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				switch node := n.(type) {
				case *ast.BinaryExpr:
					if node.Op == token.EQL || node.Op == token.NEQ {
						if isDispatchAgentExpr(node.X) || isDispatchAgentExpr(node.Y) {
							recordSite(node.Pos(), fnName, "raw comparison against dispatch_agent action type")
						}
					}
				case *ast.CaseClause:
					for _, expr := range node.List {
						if isDispatchAgentExpr(expr) {
							recordSite(expr.Pos(), fnName, "raw switch case on dispatch_agent action type")
							break
						}
					}
				case *ast.CallExpr:
					for _, arg := range node.Args {
						if isDispatchAgentExpr(arg) {
							recordSite(arg.Pos(), fnName, "call argument passes raw dispatch_agent action type instead of ActionIsDispatchClass predicate")
							break
						}
					}
				case *ast.KeyValueExpr:
					if id, ok := node.Key.(*ast.Ident); ok && id.Name == "ActionTypes" {
						if exprContainsDispatchAgent(node.Value) {
							recordSite(node.Pos(), fnName, "ActionTypes filter hardcodes dispatch_agent instead of ActionIsDispatchClass predicate")
						}
						if exprContainsMessageAction(node.Value) {
							recordSite(node.Pos(), fnName, "ActionTypes filter includes message without dispatch-class allowlist review (R5 complement-set risk)")
						}
					}
				}
				return true
			})
		}
		return nil
	})
	return violations, observed, filesScanned, walkErr
}

func dispatchGuardFuncName(fd *ast.FuncDecl) string {
	if fd.Recv == nil || len(fd.Recv.List) == 0 {
		return fd.Name.Name
	}
	recv := fd.Recv.List[0].Type
	switch t := recv.(type) {
	case *ast.StarExpr:
		if id, ok := t.X.(*ast.Ident); ok {
			return fmt.Sprintf("(*%s).%s", id.Name, fd.Name.Name)
		}
	case *ast.Ident:
		return fmt.Sprintf("(%s).%s", t.Name, fd.Name.Name)
	}
	return fd.Name.Name
}

func isDispatchAgentExpr(expr ast.Expr) bool {
	switch e := expr.(type) {
	case *ast.SelectorExpr:
		return e.Sel != nil && e.Sel.Name == "TriggerActionDispatchAgent"
	case *ast.Ident:
		return e.Name == "TriggerActionDispatchAgent"
	case *ast.BasicLit:
		if e.Kind == token.STRING {
			s, err := strconv.Unquote(e.Value)
			return err == nil && s == "dispatch_agent"
		}
	}
	return false
}

func exprContainsDispatchAgent(expr ast.Expr) bool {
	found := false
	ast.Inspect(expr, func(n ast.Node) bool {
		if found || n == nil {
			return false
		}
		if e, ok := n.(ast.Expr); ok && isDispatchAgentExpr(e) {
			found = true
			return false
		}
		return true
	})
	return found
}

func isMessageActionExpr(expr ast.Expr) bool {
	switch e := expr.(type) {
	case *ast.SelectorExpr:
		return e.Sel != nil && e.Sel.Name == "TriggerActionMessage"
	case *ast.Ident:
		return e.Name == "TriggerActionMessage"
	case *ast.BasicLit:
		if e.Kind == token.STRING {
			s, err := strconv.Unquote(e.Value)
			return err == nil && s == "message"
		}
	}
	return false
}

func exprContainsMessageAction(expr ast.Expr) bool {
	found := false
	ast.Inspect(expr, func(n ast.Node) bool {
		if found || n == nil {
			return false
		}
		if e, ok := n.(ast.Expr); ok && isMessageActionExpr(e) {
			found = true
			return false
		}
		return true
	})
	return found
}

// TestActionSpecIsDispatchClass_ParityWithTriggerActionIsDispatchClass pins
// exact parity between the authoring predicate actionSpecIsDispatchClass and
// the canonical stored-action predicate trigger.ActionIsDispatchClass
// (ptone/scion#10795 C4), as well as the literal "start" constant pin.
func TestActionSpecIsDispatchClass_ParityWithTriggerActionIsDispatchClass(t *testing.T) {
	// trigger.ActionIsDispatchClass compares against the literal "start" to avoid
	// a package cycle back into pkg/hub; pin the constant value here.
	require.Equal(t, "start", MessageOfflineStart)

	encodeSpec := func(t *testing.T, spec TriggerActionSpec, rawPayloadOverride *string) store.TriggerAction {
		t.Helper()
		if rawPayloadOverride != nil {
			return store.TriggerAction{
				Type:    spec.Type,
				Payload: *rawPayloadOverride,
			}
		}
		var payload string
		switch strings.TrimSpace(spec.Type) {
		case store.TriggerActionDispatchAgent:
			b, err := json.Marshal(DispatchAgentEventPayload{
				Template: spec.Template,
				Task:     spec.Task,
			})
			require.NoError(t, err)
			payload = string(b)
		case store.TriggerActionMessage:
			b, err := json.Marshal(MessageEventPayload{
				AgentName: spec.AgentName,
				Message:   spec.Message,
				Offline:   spec.Offline,
				Template:  spec.Template,
			})
			require.NoError(t, err)
			payload = string(b)
		default:
			payload = "{}"
		}
		return store.TriggerAction{
			Type:    spec.Type,
			Payload: payload,
		}
	}

	strPtr := func(s string) *string { return &s }

	rows := []struct {
		name               string
		spec               TriggerActionSpec
		rawPayloadOverride *string
		want               bool
	}{
		{
			name: "dispatch_agent",
			spec: TriggerActionSpec{Type: store.TriggerActionDispatchAgent, Template: "worker"},
			want: true,
		},
		{
			name: "dispatch_agent_whitespace_padded",
			spec: TriggerActionSpec{Type: " dispatch_agent ", Template: "worker"},
			want: true,
		},
		{
			name: "message_offline_start",
			spec: TriggerActionSpec{Type: store.TriggerActionMessage, Offline: MessageOfflineStart, Template: "worker"},
			want: true,
		},
		{
			name: "message_offline_queue",
			spec: TriggerActionSpec{Type: store.TriggerActionMessage, Offline: MessageOfflineQueue},
			want: false,
		},
		{
			name: "message_offline_skip",
			spec: TriggerActionSpec{Type: store.TriggerActionMessage, Offline: MessageOfflineSkip},
			want: false,
		},
		{
			name: "message_offline_empty",
			spec: TriggerActionSpec{Type: store.TriggerActionMessage, Offline: ""},
			want: false,
		},
		{
			name: "message_offline_whitespace_padded_start",
			spec: TriggerActionSpec{Type: store.TriggerActionMessage, Offline: " start ", Template: "worker"},
			want: true,
		},
		{
			name:               "message_blank_payload_empty",
			spec:               TriggerActionSpec{Type: store.TriggerActionMessage},
			rawPayloadOverride: strPtr(""),
			want:               false,
		},
		{
			name:               "message_blank_payload_spaces",
			spec:               TriggerActionSpec{Type: store.TriggerActionMessage},
			rawPayloadOverride: strPtr("   "),
			want:               false,
		},
		{
			name: "exec",
			spec: TriggerActionSpec{Type: store.TriggerActionExec},
			want: false,
		},
	}

	for _, tc := range rows {
		t.Run(tc.name, func(t *testing.T) {
			encoded := encodeSpec(t, tc.spec, tc.rawPayloadOverride)
			gotSpec := actionSpecIsDispatchClass(tc.spec)
			gotStored := trigger.ActionIsDispatchClass(encoded)
			assert.Equal(t, tc.want, gotSpec, "actionSpecIsDispatchClass mismatch")
			assert.Equal(t, tc.want, gotStored, "trigger.ActionIsDispatchClass mismatch")
			assert.Equal(t, gotSpec, gotStored, "parity mismatch between actionSpecIsDispatchClass and trigger.ActionIsDispatchClass")
		})
	}
}

func TestSanitizeTriggerFireError_DispatchClassPassthrough(t *testing.T) {
	ctx := context.Background()
	missingEnvErr := &HeadlessMissingEnvError{Count: 2}
	blockedErr := &scheduleBlockedAgentError{msg: "agent worker is in error state; delete it to unblock"}
	otherErr := errors.New("broker HTTP 500 internal detail")

	startPayload, err := json.Marshal(MessageEventPayload{
		AgentName: "worker",
		Message:   "hello",
		Offline:   MessageOfflineStart,
		Template:  "triage-worker",
	})
	require.NoError(t, err)
	queuePayload, err := json.Marshal(MessageEventPayload{
		AgentName: "worker",
		Message:   "hello",
		Offline:   MessageOfflineQueue,
	})
	require.NoError(t, err)

	cases := []struct {
		name       string
		actionType string
		payload    string
		rawErr     error
		want       string
	}{
		{
			name:       "dispatch_agent_missing_env_passes_through",
			actionType: store.TriggerActionDispatchAgent,
			payload:    `{"template":"triage-worker"}`,
			rawErr:     missingEnvErr,
			want:       missingEnvErr.Error(),
		},
		{
			name:       "dispatch_agent_blocked_passes_through",
			actionType: store.TriggerActionDispatchAgent,
			payload:    `{"template":"triage-worker"}`,
			rawErr:     blockedErr,
			want:       blockedErr.Error(),
		},
		{
			name:       "message_offline_start_missing_env_passes_through",
			actionType: store.TriggerActionMessage,
			payload:    string(startPayload),
			rawErr:     missingEnvErr,
			want:       missingEnvErr.Error(),
		},
		{
			name:       "message_offline_start_blocked_passes_through",
			actionType: store.TriggerActionMessage,
			payload:    string(startPayload),
			rawErr:     blockedErr,
			want:       blockedErr.Error(),
		},
		{
			name:       "message_offline_queue_missing_env_maps_generic",
			actionType: store.TriggerActionMessage,
			payload:    string(queuePayload),
			rawErr:     missingEnvErr,
			want:       "message delivery failed",
		},
		{
			name:       "message_offline_start_other_error_maps_generic",
			actionType: store.TriggerActionMessage,
			payload:    string(startPayload),
			rawErr:     otherErr,
			want:       "message delivery failed",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := hubfire.FireRequest{
				ProjectID:  "proj-1",
				ActionType: tc.actionType,
				Payload:    tc.payload,
			}
			got := sanitizeTriggerFireError(ctx, nil, req, hubfire.FireStatusFailed, tc.rawErr.Error(), tc.rawErr)
			assert.Equal(t, tc.want, got)
		})
	}
}
