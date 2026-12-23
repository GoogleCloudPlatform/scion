package voiceproto_test

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

type restorationFixtureFile struct {
	SchemaVersion     string               `json:"schema_version"`
	Description       string               `json:"description"`
	SourceTable       string               `json:"source_table"`
	DesignerTableRows []designerTableRow   `json:"designer_table_rows"`
	Vectors           []restorationFixture `json:"vectors"`
	Edit              []restorationFixture `json:"edit"`
}

type designerTableRow struct {
	ID              string `json:"id"`
	Slice           string `json:"slice"`
	Change          string `json:"change"`
	Event           string `json:"event"`
	RequiredOutcome string `json:"required_outcome"`
}

type restorationFixture struct {
	ID               string               `json:"id"`
	Slice            string               `json:"slice"`
	DesignerRows     []string             `json:"designer_rows"`
	RegressionGuards []string             `json:"regression_guards,omitempty"`
	Description      string               `json:"description"`
	InitialState     restorationInitState `json:"initial_state"`
	Steps            []restorationStep    `json:"steps"`
}

type restorationInitState struct {
	Connected     bool   `json:"connected"`
	DraftGranted  bool   `json:"draft_granted"`
	UserID        string `json:"user_id"`
	ComposerPhase string `json:"composer_phase"`
	FocusTarget   string `json:"focus_target"`
}

type restorationStep struct {
	Event  restorationEvent  `json:"event"`
	Expect restorationExpect `json:"expect"`
}

type restorationEvent struct {
	Kind           string          `json:"kind"`
	Msg            json.RawMessage `json:"msg,omitempty"`
	DraftID        string          `json:"draftId,omitempty"`
	ActionID       string          `json:"actionId,omitempty"`
	Body           string          `json:"body,omitempty"`
	AgentID        string          `json:"agentId,omitempty"`
	RecipientLabel string          `json:"recipientLabel,omitempty"`
	ProjectLabel   string          `json:"projectLabel,omitempty"`
	OfferDraftID   string          `json:"offerDraftId,omitempty"`
	UserID         string          `json:"userId,omitempty"`
	Reason         string          `json:"reason,omitempty"`
}

type restorationWireDraftUpdate struct {
	V              int                     `json:"v"`
	Type           string                  `json:"type"`
	Epoch          int                     `json:"epoch"`
	DraftID        string                  `json:"draft_id"`
	Revision       int                     `json:"revision"`
	Seq            int                     `json:"seq"`
	State          string                  `json:"state"`
	RecipientLabel string                  `json:"recipient_label"`
	ProjectLabel   string                  `json:"project_label"`
	Body           string                  `json:"body"`
	ReasonCategory string                  `json:"reason_category,omitempty"`
	Actions        []string                `json:"actions"`
	Token          string                  `json:"token"`
	RequestID      string                  `json:"request_id"`
	MessageID      string                  `json:"message_id,omitempty"`
	FailureCode    string                  `json:"failure_code,omitempty"`
	CancelReason   string                  `json:"cancel_reason,omitempty"`
	LastAction     *restorationWireLastAct `json:"last_action,omitempty"`
}

type restorationWireLastAct struct {
	ActionID string `json:"action_id"`
	Outcome  string `json:"outcome"`
	Code     string `json:"code,omitempty"`
}

type restorationWireToolResult struct {
	V         int    `json:"v"`
	Type      string `json:"type"`
	Epoch     int    `json:"epoch"`
	RequestID string `json:"request_id"`
	ActionID  string `json:"action_id"`
	Outcome   string `json:"outcome"`
	MessageID string `json:"message_id,omitempty"`
	Reason    string `json:"reason,omitempty"`
}

type restorationWireSessionReady struct {
	V         int    `json:"v"`
	Type      string `json:"type"`
	Epoch     int    `json:"epoch"`
	AutoTurns bool   `json:"auto_turns,omitempty"`
	Draft     bool   `json:"draft,omitempty"`
	Recall    bool   `json:"recall,omitempty"`
}

type restorationExpect struct {
	DraftID                   string                 `json:"draft_id,omitempty"`
	DraftState                string                 `json:"draft_state,omitempty"`
	DraftGranted              *bool                  `json:"draft_granted,omitempty"`
	Revision                  int                    `json:"revision,omitempty"`
	RecipientLabel            *string                `json:"recipient_label,omitempty"`
	ProjectLabel              *string                `json:"project_label,omitempty"`
	Body                      *string                `json:"body,omitempty"`
	SelectedAgentID           *string                `json:"selected_agent_id,omitempty"`
	TokenPresent              *bool                  `json:"token_present,omitempty"`
	Dismissed                 *bool                  `json:"dismissed,omitempty"`
	PendingCount              *int                   `json:"pending_count,omitempty"`
	ActiveTimers              *int                   `json:"active_timers,omitempty"`
	ComposerPhase             string                 `json:"composer_phase,omitempty"`
	Dispatches                *int                   `json:"dispatches,omitempty"`
	Cancellations             *int                   `json:"cancellations,omitempty"`
	UserComposedSends         *int                   `json:"user_composed_sends,omitempty"`
	Notice                    string                 `json:"notice,omitempty"`
	NoticeForbiddenSubstrings []string               `json:"notice_forbidden_substrings,omitempty"`
	AriaLive                  string                 `json:"aria_live,omitempty"`
	ProtocolError             string                 `json:"protocol_error,omitempty"`
	Effects                   *restorationEffects    `json:"effects"`
	UIControls                *restorationUIControls `json:"ui_controls"`
	FocusTarget               string                 `json:"focus_target"`
	FocusForbidden            []string               `json:"focus_forbidden,omitempty"`
}

type restorationEffects struct {
	WireSent      []string `json:"wire_sent"`
	TimersArmed   int      `json:"timers_armed"`
	TimersCleared int      `json:"timers_cleared"`
	AutoRetry     *bool    `json:"auto_retry,omitempty"`
}

type restorationUIControls struct {
	Enabled       []string `json:"enabled"`
	Disabled      []string `json:"disabled"`
	Absent        []string `json:"absent"`
	SpinnerActive bool     `json:"spinner_active"`
}

func TestDraftRestorationVectorsSchemaAndCoverage(t *testing.T) {
	path := filepath.Join("testdata", "draft_restoration_vectors.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}

	var file restorationFixtureFile
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&file); err != nil {
		t.Fatalf("decode %s strictly: %v", path, err)
	}

	if file.SchemaVersion != "restoration-v1" {
		t.Fatalf("schema_version = %q, want %q", file.SchemaVersion, "restoration-v1")
	}
	if strings.TrimSpace(file.Description) == "" {
		t.Fatal("description must be non-empty")
	}
	if strings.TrimSpace(file.SourceTable) == "" {
		t.Fatal("source_table must be non-empty")
	}

	requiredRows := []string{"G6-1", "G6-2", "A1", "A2", "B1", "B2", "C1", "C2", "D1", "D2"}
	rowByID := make(map[string]designerTableRow, len(file.DesignerTableRows))
	for _, row := range file.DesignerTableRows {
		if row.ID == "" || row.Slice == "" || row.Change == "" || row.Event == "" || row.RequiredOutcome == "" {
			t.Fatalf("incomplete designer_table_rows entry: %+v", row)
		}
		if _, dup := rowByID[row.ID]; dup {
			t.Fatalf("duplicate designer_table_rows id %q", row.ID)
		}
		rowByID[row.ID] = row
	}
	for _, reqID := range requiredRows {
		if _, ok := rowByID[reqID]; !ok {
			t.Fatalf("missing required designer table row %q in designer_table_rows", reqID)
		}
	}

	validEventKinds := map[string]bool{
		"wire.draft_update":        true,
		"wire.tool_result":         true,
		"wire.session_ready":       true,
		"user.send":                true,
		"user.edit":                true,
		"user.edit_open":           true,
		"user.edit_discard":        true,
		"user.cancel":              true,
		"user.escape":              true,
		"user.check_status":        true,
		"user.dismiss":             true,
		"user.composer_open":       true,
		"user.composer_submit":     true,
		"user.composer_cancel":     true,
		"timer.timeout":            true,
		"transport.close":          true,
		"session.identity_changed": true,
		"session.access_lost":      true,
	}
	validDraftStates := map[string]bool{
		"draft":                true,
		"sending":              true,
		"accepted":             true,
		"delivery_unconfirmed": true,
		"failed":               true,
		"canceled":             true,
		"expired":              true,
		"composer":             true,
		"unavailable":          true,
	}
	validComposerPhases := map[string]bool{
		"closed":      true,
		"open":        true,
		"submitting":  true,
		"unconfirmed": true,
	}
	validCancelReasons := map[string]bool{
		"user":       true,
		"superseded": true,
		"withdrawn":  true,
	}
	validOutcomes := map[string]bool{
		"accepted":  true,
		"denied":    true,
		"unknown":   true,
		"ambiguous": true,
	}

	seenIDs := make(map[string]bool)
	coveredRows := make(map[string][]string)
	coveredGuards := make(map[string][]string)

	validateGroup := func(groupName string, fixtures []restorationFixture, allowedSlices []string) {
		if len(fixtures) == 0 {
			t.Fatalf("group %q must contain at least one fixture", groupName)
		}
		for _, fx := range fixtures {
			if fx.ID == "" {
				t.Fatalf("group %q contains fixture with empty id", groupName)
			}
			if seenIDs[fx.ID] {
				t.Fatalf("duplicate fixture id %q", fx.ID)
			}
			seenIDs[fx.ID] = true

			if !slices.Contains(allowedSlices, fx.Slice) {
				t.Fatalf("fixture %q in group %q has slice %q, allowed %v", fx.ID, groupName, fx.Slice, allowedSlices)
			}
			if strings.TrimSpace(fx.Description) == "" {
				t.Fatalf("fixture %q has empty description", fx.ID)
			}
			if len(fx.DesignerRows) == 0 {
				t.Fatalf("fixture %q must declare at least one designer_rows entry", fx.ID)
			}
			for _, rowID := range fx.DesignerRows {
				row, ok := rowByID[rowID]
				if !ok {
					t.Fatalf("fixture %q references unknown designer row %q", fx.ID, rowID)
				}
				if row.Slice != fx.Slice {
					t.Fatalf("fixture %q (slice %q) references row %q (slice %q)", fx.ID, fx.Slice, rowID, row.Slice)
				}
				coveredRows[rowID] = append(coveredRows[rowID], fx.ID)
			}
			for _, guard := range fx.RegressionGuards {
				coveredGuards[guard] = append(coveredGuards[guard], fx.ID)
			}

			if !validComposerPhases[fx.InitialState.ComposerPhase] {
				t.Fatalf("fixture %q has invalid initial_state.composer_phase %q", fx.ID, fx.InitialState.ComposerPhase)
			}
			if fx.InitialState.FocusTarget == "" {
				t.Fatalf("fixture %q has empty initial_state.focus_target", fx.ID)
			}
			if fx.InitialState.UserID == "" {
				t.Fatalf("fixture %q has empty initial_state.user_id", fx.ID)
			}
			if len(fx.Steps) == 0 {
				t.Fatalf("fixture %q must have at least one step", fx.ID)
			}

			for i, step := range fx.Steps {
				if !validEventKinds[step.Event.Kind] {
					t.Fatalf("fixture %q step %d: invalid event.kind %q", fx.ID, i, step.Event.Kind)
				}

				switch step.Event.Kind {
				case "wire.draft_update":
					var msg restorationWireDraftUpdate
					d := json.NewDecoder(bytes.NewReader(step.Event.Msg))
					d.DisallowUnknownFields()
					if err := d.Decode(&msg); err != nil {
						t.Fatalf("fixture %q step %d: invalid draft.update msg: %v", fx.ID, i, err)
					}
					if msg.V != 1 || msg.Type != "draft.update" {
						t.Fatalf("fixture %q step %d: draft.update v=%d type=%q", fx.ID, i, msg.V, msg.Type)
					}
					if !validDraftStates[msg.State] {
						t.Fatalf("fixture %q step %d: invalid draft.update state %q", fx.ID, i, msg.State)
					}
					if msg.State == "composer" {
						if msg.RecipientLabel != "" || msg.ProjectLabel != "" || msg.Body != "" || msg.Token != "" || msg.MessageID != "" {
							t.Fatalf("fixture %q step %d: composer offer must have empty labels, body, token, message_id", fx.ID, i)
						}
					}
					if msg.CancelReason != "" && !validCancelReasons[msg.CancelReason] {
						t.Fatalf("fixture %q step %d: invalid cancel_reason %q", fx.ID, i, msg.CancelReason)
					}
					if msg.LastAction != nil && msg.LastAction.Outcome != "ok" && msg.LastAction.Outcome != "rejected" {
						t.Fatalf("fixture %q step %d: invalid last_action.outcome %q", fx.ID, i, msg.LastAction.Outcome)
					}
				case "wire.tool_result":
					var msg restorationWireToolResult
					d := json.NewDecoder(bytes.NewReader(step.Event.Msg))
					d.DisallowUnknownFields()
					if err := d.Decode(&msg); err != nil {
						t.Fatalf("fixture %q step %d: invalid tool.result msg: %v", fx.ID, i, err)
					}
					if msg.V != 1 || msg.Type != "tool.result" {
						t.Fatalf("fixture %q step %d: tool.result v=%d type=%q", fx.ID, i, msg.V, msg.Type)
					}
					if !validOutcomes[msg.Outcome] {
						t.Fatalf("fixture %q step %d: invalid tool.result outcome %q", fx.ID, i, msg.Outcome)
					}
				case "wire.session_ready":
					var msg restorationWireSessionReady
					d := json.NewDecoder(bytes.NewReader(step.Event.Msg))
					d.DisallowUnknownFields()
					if err := d.Decode(&msg); err != nil {
						t.Fatalf("fixture %q step %d: invalid session.ready msg: %v", fx.ID, i, err)
					}
					if msg.V != 1 || msg.Type != "session.ready" {
						t.Fatalf("fixture %q step %d: session.ready v=%d type=%q", fx.ID, i, msg.V, msg.Type)
					}
				}

				if step.Expect.DraftState != "" && !validDraftStates[step.Expect.DraftState] {
					t.Fatalf("fixture %q step %d: invalid expect.draft_state %q", fx.ID, i, step.Expect.DraftState)
				}
				if step.Expect.ComposerPhase != "" && !validComposerPhases[step.Expect.ComposerPhase] {
					t.Fatalf("fixture %q step %d: invalid expect.composer_phase %q", fx.ID, i, step.Expect.ComposerPhase)
				}
				if step.Expect.Effects == nil {
					t.Fatalf("fixture %q step %d: expect.effects is required", fx.ID, i)
				}
				if step.Expect.UIControls == nil {
					t.Fatalf("fixture %q step %d: expect.ui_controls is required", fx.ID, i)
				}
				if step.Expect.FocusTarget == "" {
					t.Fatalf("fixture %q step %d: expect.focus_target is required", fx.ID, i)
				}
				if slices.Contains(step.Expect.FocusForbidden, step.Expect.FocusTarget) {
					t.Fatalf("fixture %q step %d: focus_target %q is in focus_forbidden", fx.ID, i, step.Expect.FocusTarget)
				}
				for _, forbidden := range step.Expect.NoticeForbiddenSubstrings {
					if step.Expect.Notice != "" && strings.Contains(step.Expect.Notice, forbidden) {
						t.Fatalf("fixture %q step %d: notice %q contains forbidden substring %q", fx.ID, i, step.Expect.Notice, forbidden)
					}
				}

				// Disjointness of enabled / disabled / absent UI controls.
				ctrlSet := make(map[string]string)
				for _, c := range step.Expect.UIControls.Enabled {
					ctrlSet[c] = "enabled"
				}
				for _, c := range step.Expect.UIControls.Disabled {
					if prev, dup := ctrlSet[c]; dup {
						t.Fatalf("fixture %q step %d: ui control %q listed in both %s and disabled", fx.ID, i, c, prev)
					}
					ctrlSet[c] = "disabled"
				}
				for _, c := range step.Expect.UIControls.Absent {
					if prev, dup := ctrlSet[c]; dup {
						t.Fatalf("fixture %q step %d: ui control %q listed in both %s and absent", fx.ID, i, c, prev)
					}
					ctrlSet[c] = "absent"
				}
			}
		}
	}

	validateGroup("vectors", file.Vectors, []string{"G6", "W2", "W3", "W4"})
	validateGroup("edit", file.Edit, []string{"W5"})

	// Verify 100% designer table row coverage.
	for _, row := range file.DesignerTableRows {
		if len(coveredRows[row.ID]) == 0 {
			t.Errorf("designer table row %q (%s: %s) has no covering fixture", row.ID, row.Change, row.Event)
		}
	}

	// Verify all required rev-4 and rev-5 regression guards are covered.
	requiredGuards := []string{"rev4-R1", "rev4-R2", "rev4-R3", "rev4-R4", "rev5-R1", "rev5-R2", "rev5-R3", "rev5-O1"}
	for _, guard := range requiredGuards {
		if len(coveredGuards[guard]) == 0 {
			t.Errorf("regression guard %q has no covering fixture", guard)
		}
	}
}
