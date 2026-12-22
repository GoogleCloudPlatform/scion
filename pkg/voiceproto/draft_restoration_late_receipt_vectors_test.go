package voiceproto_test

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type lateReceiptFixtureFile struct {
	SchemaVersion     string                   `json:"schema_version"`
	Description       string                   `json:"description"`
	SourceTable       string                   `json:"source_table"`
	DesignerTableRows []lateReceiptTableRow    `json:"designer_table_rows"`
	Vectors           []lateReceiptFixtureCase `json:"vectors"`
}

type lateReceiptTableRow struct {
	ID              string `json:"id"`
	Slice           string `json:"slice"`
	ValidResult     string `json:"valid_result"`
	VisibleStatus   string `json:"visible_status"`
	PendingEntry    string `json:"pending_entry"`
	RequiredOutcome string `json:"required_outcome"`
}

type lateReceiptFixtureCase struct {
	ID           string               `json:"id"`
	Slice        string               `json:"slice"`
	DesignerRows []string             `json:"designer_rows"`
	Description  string               `json:"description"`
	InitialState restorationInitState `json:"initial_state"`
	Steps        []lateReceiptStep    `json:"steps"`
}

type lateReceiptStep struct {
	Event  restorationEvent  `json:"event"`
	Expect lateReceiptExpect `json:"expect"`
}

type lateReceiptExpect struct {
	ComposerPhase       string              `json:"composer_phase,omitempty"`
	SubmissionActionID  string              `json:"submission_action_id,omitempty"`
	SubmissionStatus    string              `json:"submission_status,omitempty"`
	VisibleStatus       string              `json:"visible_status,omitempty"`
	SubmissionConsumed  *bool               `json:"submission_consumed,omitempty"`
	SubmissionDismissed *bool               `json:"submission_dismissed,omitempty"`
	RememberedCount     *int                `json:"remembered_count,omitempty"`
	ActiveTimers        *int                `json:"active_timers,omitempty"`
	UserComposedSends   *int                `json:"user_composed_sends,omitempty"`
	Dispatches          *int                `json:"dispatches,omitempty"`
	AriaLive            string              `json:"aria_live,omitempty"`
	Effects             *restorationEffects `json:"effects"`
	FocusTarget         string              `json:"focus_target"`
}

func TestDraftRestorationLateReceiptVectorsSchemaAndCoverage(t *testing.T) {
	path := filepath.Join("testdata", "draft_restoration_late_receipt_vectors.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}

	var file lateReceiptFixtureFile
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&file); err != nil {
		t.Fatalf("decode %s strictly: %v", path, err)
	}

	if file.SchemaVersion != "restoration-late-receipt-v1" {
		t.Fatalf("schema_version = %q, want %q", file.SchemaVersion, "restoration-late-receipt-v1")
	}
	if strings.TrimSpace(file.Description) == "" {
		t.Fatal("description must be non-empty")
	}
	if strings.TrimSpace(file.SourceTable) == "" {
		t.Fatal("source_table must be non-empty")
	}

	requiredRows := []string{"W6-1", "W6-2", "W6-3", "W6-4", "W6-5"}
	rowByID := make(map[string]lateReceiptTableRow, len(file.DesignerTableRows))
	for _, row := range file.DesignerTableRows {
		if row.ID == "" || row.Slice != "W6" || row.ValidResult == "" || row.VisibleStatus == "" || row.PendingEntry == "" || row.RequiredOutcome == "" {
			t.Fatalf("incomplete designer_table_rows entry: %+v", row)
		}
		if _, dup := rowByID[row.ID]; dup {
			t.Fatalf("duplicate designer_table_rows id %q", row.ID)
		}
		rowByID[row.ID] = row
	}
	for _, reqID := range requiredRows {
		if _, ok := rowByID[reqID]; !ok {
			t.Fatalf("missing required designer table row %q", reqID)
		}
	}

	validEventKinds := map[string]bool{
		"wire.draft_update":        true,
		"wire.tool_result":         true,
		"user.composer_open":       true,
		"user.composer_submit":     true,
		"user.composer_cancel":     true,
		"timer.timeout":            true,
		"transport.close":          true,
		"session.identity_changed": true,
		"session.access_lost":      true,
	}
	validComposerPhases := map[string]bool{
		"closed":      true,
		"open":        true,
		"submitting":  true,
		"unconfirmed": true,
	}
	validStatuses := map[string]bool{
		"delivery_unconfirmed": true,
		"sent":                 true,
		"not_sent":             true,
	}
	validOutcomes := map[string]bool{
		"accepted":  true,
		"denied":    true,
		"unknown":   true,
		"ambiguous": true,
	}

	if len(file.Vectors) == 0 {
		t.Fatal("vectors must contain at least one fixture")
	}

	seenIDs := make(map[string]bool)
	coveredRows := make(map[string][]string)

	for _, fx := range file.Vectors {
		if fx.ID == "" {
			t.Fatal("fixture id must be non-empty")
		}
		if seenIDs[fx.ID] {
			t.Fatalf("duplicate fixture id %q", fx.ID)
		}
		seenIDs[fx.ID] = true

		if fx.Slice != "W6" {
			t.Fatalf("fixture %q has slice %q, want W6", fx.ID, fx.Slice)
		}
		if strings.TrimSpace(fx.Description) == "" {
			t.Fatalf("fixture %q has empty description", fx.ID)
		}
		if len(fx.DesignerRows) == 0 {
			t.Fatalf("fixture %q must reference at least one designer_rows entry", fx.ID)
		}
		for _, rowID := range fx.DesignerRows {
			if _, ok := rowByID[rowID]; !ok {
				t.Fatalf("fixture %q references unknown designer row %q", fx.ID, rowID)
			}
			coveredRows[rowID] = append(coveredRows[rowID], fx.ID)
		}

		if !validComposerPhases[fx.InitialState.ComposerPhase] {
			t.Fatalf("fixture %q invalid initial_state.composer_phase %q", fx.ID, fx.InitialState.ComposerPhase)
		}
		if fx.InitialState.FocusTarget == "" || fx.InitialState.UserID == "" {
			t.Fatalf("fixture %q initial_state requires focus_target and user_id", fx.ID)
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
			}

			if step.Expect.ComposerPhase != "" && !validComposerPhases[step.Expect.ComposerPhase] {
				t.Fatalf("fixture %q step %d: invalid expect.composer_phase %q", fx.ID, i, step.Expect.ComposerPhase)
			}
			if step.Expect.SubmissionStatus != "" && !validStatuses[step.Expect.SubmissionStatus] {
				t.Fatalf("fixture %q step %d: invalid expect.submission_status %q", fx.ID, i, step.Expect.SubmissionStatus)
			}
			if step.Expect.Effects == nil {
				t.Fatalf("fixture %q step %d: expect.effects is required", fx.ID, i)
			}
			if step.Expect.FocusTarget == "" {
				t.Fatalf("fixture %q step %d: expect.focus_target is required", fx.ID, i)
			}
		}
	}

	for _, row := range file.DesignerTableRows {
		if len(coveredRows[row.ID]) == 0 {
			t.Errorf("designer table row %q (%s) has no covering fixture", row.ID, row.ValidResult)
		}
	}
}
