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

package v2

import (
	"bufio"
	"bytes"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

// SchemaFS holds the embedded Harbor ATIF-v2.0 Draft 2020-12 JSON Schemas.
//
//go:embed schemas/*.json
var SchemaFS embed.FS

const (
	recordSchemaID           = "https://atif.dev/schema/v2.0/atif-record.schema.json"
	commonDefsSchemaID       = "https://atif.dev/schema/v2.0/common-defs.schema.json"
	canonicalActionsSchemaID = "https://atif.dev/schema/v2.0/canonical-actions.schema.json"
	stepWrapperSchemaID      = "https://atif.dev/schema/v2.0/step-wrapper.schema.json"
)

var (
	compileOnce  sync.Once
	recordSchema *jsonschema.Schema
	stepSchema   *jsonschema.Schema
	compileErr   error
)

func compileSchemas() (*jsonschema.Schema, *jsonschema.Schema, error) {
	compileOnce.Do(func() {
		files := []struct {
			path string
			id   string
		}{
			{path: "schemas/common-defs.schema.json", id: commonDefsSchemaID},
			{path: "schemas/canonical-actions.schema.json", id: canonicalActionsSchemaID},
			{path: "schemas/atif-record.schema.json", id: recordSchemaID},
		}

		c := jsonschema.NewCompiler()
		c.AssertFormat()

		for _, f := range files {
			raw, err := SchemaFS.ReadFile(f.path)
			if err != nil {
				compileErr = fmt.Errorf("read embedded %s: %w", f.path, err)
				return
			}
			doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
			if err != nil {
				compileErr = fmt.Errorf("unmarshal embedded %s: %w", f.path, err)
				return
			}
			if err := c.AddResource(f.id, doc); err != nil {
				compileErr = fmt.Errorf("register embedded schema %s: %w", f.id, err)
				return
			}
		}

		var err error
		recordSchema, err = c.Compile(recordSchemaID)
		if err != nil {
			compileErr = fmt.Errorf("compile ATIF v2 record schema: %w", err)
			return
		}

		stepWrapper := map[string]any{
			"$ref": recordSchemaID + "#/$defs/Step",
		}
		if err := c.AddResource(stepWrapperSchemaID, stepWrapper); err != nil {
			compileErr = fmt.Errorf("register ATIF v2 step wrapper schema: %w", err)
			return
		}
		stepSchema, err = c.Compile(stepWrapperSchemaID)
		if err != nil {
			compileErr = fmt.Errorf("compile ATIF v2 step schema: %w", err)
			return
		}
	})
	return recordSchema, stepSchema, compileErr
}

// ValidateRecordJSON strictly validates a single ATIF-v2.0 AtifRecord JSON
// line against the embedded Draft 2020-12 JSON Schemas and ATIF v2.0 semantic
// invariants (strict RFC 3339 timestamps, inclusive token bounds, int32/int64
// wire ranges, extension namespace syntax, multi-environment names, root
// lineage consistency, and inline ContentPart action_id resolution).
func ValidateRecordJSON(data []byte) error {
	_, err := validateAndParseRecordJSON(data)
	return err
}

func validateAndParseRecordJSON(data []byte) (*AtifRecord, error) {
	if err := rejectLoneUTF16Surrogates(data); err != nil {
		return nil, fmt.Errorf("ATIF-v2.0 record JSON validation failed: %w", err)
	}
	schema, _, err := compileSchemas()
	if err != nil {
		return nil, err
	}
	v, err := jsonschema.UnmarshalJSON(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("decode ATIF-v2.0 record JSON: %w", err)
	}
	if err := schema.Validate(v); err != nil {
		return nil, fmt.Errorf("ATIF-v2.0 record schema validation failed: %w", err)
	}
	if err := validateRawIntegerRanges(v); err != nil {
		return nil, fmt.Errorf("ATIF-v2.0 record integer range validation failed: %w", err)
	}
	rec, err := ParseRecord(data)
	if err != nil {
		return nil, err
	}
	if err := validateRecordSemantics(rec); err != nil {
		return nil, err
	}
	return rec, nil
}

// ValidateStepJSON strictly validates a single consolidated ATIF-v2.0 Step JSON
// object against #/$defs/Step and Step-level semantic invariants.
func ValidateStepJSON(data []byte) error {
	if err := rejectLoneUTF16Surrogates(data); err != nil {
		return fmt.Errorf("ATIF-v2.0 step JSON validation failed: %w", err)
	}
	_, schema, err := compileSchemas()
	if err != nil {
		return err
	}
	v, err := jsonschema.UnmarshalJSON(bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("decode ATIF-v2.0 step JSON: %w", err)
	}
	if err := schema.Validate(v); err != nil {
		return fmt.Errorf("ATIF-v2.0 step schema validation failed: %w", err)
	}
	if err := validateRawIntegerRanges(v); err != nil {
		return fmt.Errorf("ATIF-v2.0 step integer range validation failed: %w", err)
	}
	step, err := ParseStep(data)
	if err != nil {
		return err
	}
	return validateStepSemantics(step)
}

// ValidateTrajectoriesStream strictly validates an entire consolidated ATIF
// v2.0 trajectories NDJSON stream (.atif.jsonl):
//   - Line 1 must be type="meta" with schema_version=="ATIF-v2.0" and
//     document_type=="trajectories" (no duplicate meta lines).
//   - Only meta, session, trajectory, step, and extension records are allowed
//     (no event records).
//   - Every line passes ValidateRecordJSON.
//   - Session records must precede trajectory records referencing that session.
//   - Trajectory IDs must be unique; step records must follow their trajectory
//     record, have contiguous step_ids starting at first_step_id (default 1),
//     have unique action_ids per trajectory, and match declared step_count.
//   - Parent trajectory references must be acyclic; delta-mode trajectories
//     (parent_steps_excluded=true) must reference an existing parent trajectory
//     with no step_id gap from the parent chain.
func ValidateTrajectoriesStream(r io.Reader) error {
	if r == nil {
		return errors.New("validate ATIF-v2.0 trajectories stream: nil reader")
	}
	br := bufio.NewReaderSize(r, 64*1024)

	type trajState struct {
		traj          *Trajectory
		declaredCount *int
		firstStepID   int
		actualSteps   int
		lastStepID    int
		seenActionIDs map[string]struct{}
		sessionID     string
		parentTrajID  string
		stepsExcluded bool
	}

	var (
		lineNum          int
		sawMeta          bool
		seenSessions     = make(map[string]struct{})
		sessionsWithTraj = make(map[string]struct{})
		trajectories     = make(map[string]*trajState)
		trajectoryOrder  []string
	)

	for {
		line, _, err := readBoundedLine(br, MaxReaderLineBytes)
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return fmt.Errorf("line %d: %w", lineNum+1, err)
		}
		lineNum++
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 {
			continue
		}

		rec, err := validateAndParseRecordJSON(trimmed)
		if err != nil {
			return fmt.Errorf("line %d: %w", lineNum, err)
		}

		if !sawMeta {
			if rec.Type != RecordTypeMeta || rec.Meta == nil {
				return fmt.Errorf("line %d: trajectories stream must begin with type='meta'", lineNum)
			}
			if rec.Meta.DocumentType != DocumentTypeTrajectories {
				return fmt.Errorf("line %d: expected document_type=%q, got %q", lineNum, DocumentTypeTrajectories, rec.Meta.DocumentType)
			}
			sawMeta = true
			continue
		}

		switch rec.Type {
		case RecordTypeMeta:
			return fmt.Errorf("line %d: duplicate type='meta' record", lineNum)
		case RecordTypeEvent:
			return fmt.Errorf("line %d: type='event' record is not allowed in a trajectories document", lineNum)
		case RecordTypeSession:
			sid := derefStr(rec.SessionID)
			if _, dup := seenSessions[sid]; dup {
				return fmt.Errorf("line %d: duplicate session_id %q", lineNum, sid)
			}
			if _, used := sessionsWithTraj[sid]; used {
				return fmt.Errorf("line %d: session record for %q appears after a trajectory record for that session", lineNum, sid)
			}
			seenSessions[sid] = struct{}{}
		case RecordTypeTrajectory:
			tid := derefStr(rec.TrajectoryID)
			if _, dup := trajectories[tid]; dup {
				return fmt.Errorf("line %d: duplicate trajectory_id %q", lineNum, tid)
			}
			if rec.SessionID != nil && *rec.SessionID != "" {
				sessionsWithTraj[*rec.SessionID] = struct{}{}
			}
			firstStepID := 1
			if rec.Trajectory.FirstStepID != nil {
				firstStepID = *rec.Trajectory.FirstStepID
			}
			st := &trajState{
				traj:          rec.Trajectory,
				declaredCount: rec.Trajectory.StepCount,
				firstStepID:   firstStepID,
				seenActionIDs: make(map[string]struct{}),
				sessionID:     derefStr(rec.SessionID),
				parentTrajID:  derefStr(rec.Trajectory.ParentTrajectoryID),
				stepsExcluded: rec.Trajectory.ParentStepsExcluded != nil && *rec.Trajectory.ParentStepsExcluded,
			}
			trajectories[tid] = st
			trajectoryOrder = append(trajectoryOrder, tid)
		case RecordTypeStep:
			tid := derefStr(rec.TrajectoryID)
			st, ok := trajectories[tid]
			if !ok {
				return fmt.Errorf("line %d: step record for trajectory_id %q appears before its trajectory record", lineNum, tid)
			}
			expectedStepID := st.firstStepID + st.actualSteps
			if rec.Step.StepID != expectedStepID {
				return fmt.Errorf("line %d: trajectory %q step_id %d is non-contiguous (expected %d)", lineNum, tid, rec.Step.StepID, expectedStepID)
			}
			for _, act := range rec.Step.Actions {
				if _, dup := st.seenActionIDs[act.ActionID]; dup {
					return fmt.Errorf("line %d: trajectory %q duplicate action_id %q", lineNum, tid, act.ActionID)
				}
				st.seenActionIDs[act.ActionID] = struct{}{}
			}
			st.actualSteps++
			st.lastStepID = rec.Step.StepID
		case RecordTypeExtension:
			// Already validated by ValidateRecordJSON.
		}
	}

	if !sawMeta {
		return errors.New("ATIF-v2.0 trajectories stream is empty (missing line-1 meta)")
	}

	// Cross-trajectory checks: step_count, parent cycles, and delta-mode parent step continuity.
	// Detect parent_trajectory_id cycles via iterative 3-color DFS (0=unseen, 1=visiting, 2=done)
	// so every trajectory is visited at most once in O(T) time and memory.
	color := make(map[string]uint8, len(trajectoryOrder))
	var path []string
	for _, tid := range trajectoryOrder {
		st := trajectories[tid]
		if st.declaredCount != nil && *st.declaredCount != st.actualSteps {
			return fmt.Errorf("trajectory %q: declared step_count %d does not match serialized step count %d", tid, *st.declaredCount, st.actualSteps)
		}
		if color[tid] == 0 {
			path = path[:0]
			curr := tid
			for curr != "" {
				switch color[curr] {
				case 1:
					return fmt.Errorf("trajectory %q: parent_trajectory_id cycle detected at %q", tid, curr)
				case 2:
					curr = ""
					continue
				}
				color[curr] = 1
				path = append(path, curr)
				parentSt, ok := trajectories[curr]
				if !ok {
					break
				}
				curr = parentSt.parentTrajID
			}
			for _, node := range path {
				color[node] = 2
			}
		}
		// Delta mode: parent_steps_excluded == true requires parent trajectory
		// to exist and supply steps covering [1 .. firstStepID-1].
		if st.stepsExcluded {
			if st.parentTrajID == "" {
				return fmt.Errorf("trajectory %q: parent_steps_excluded=true requires parent_trajectory_id", tid)
			}
			parent, ok := trajectories[st.parentTrajID]
			if !ok {
				return fmt.Errorf("trajectory %q: parent_steps_excluded=true references missing parent_trajectory_id %q", tid, st.parentTrajID)
			}
			parentMaxStep := parent.lastStepID
			if parentMaxStep == 0 && parent.declaredCount != nil {
				parentMaxStep = parent.firstStepID + *parent.declaredCount - 1
			}
			if st.firstStepID > parentMaxStep+1 {
				return fmt.Errorf("trajectory %q: delta first_step_id %d leaves a gap after parent %q last step %d", tid, st.firstStepID, st.parentTrajID, parentMaxStep)
			}
		}
	}

	return nil
}

// ValidateEventsStream strictly validates an ATIF-v2.0 events NDJSON stream
// (.atif-e.jsonl) at the record schema and stream-framing level (without
// running 3-phase DAG consolidation).
//
// If the stream's line-1 meta declares a future ATIF-v2.x minor version (e.g.
// ATIF-v2.1), ValidateEventsStream applies ATIF v2's lenient forward-compat
// rules (skipping unknown record types and future payload variants while still
// enforcing JSON syntax and surrogate safety).
func ValidateEventsStream(r io.Reader) error {
	if r == nil {
		return errors.New("validate ATIF-v2.0 events stream: nil reader")
	}
	br := bufio.NewReaderSize(r, 64*1024)

	type eventKind int
	const (
		evKindOther eventKind = iota
		evKindTrajectoryPatch
		evKindStepOrAction
		evKindBranch
	)

	type trajEventState struct {
		lastSeq         *int64
		eventKinds      map[string]eventKind
		actionOwnerResp map[string]string
		activeRespID    string
		eventRespID     map[string]string
		eventNode       map[string]*actionTreeNode
		activeNode      *actionTreeNode
		lastAgentRespID string
		lastAgentNode   *actionTreeNode
		roots           []*actionTreeNode
	}

	var (
		lineNum      int
		sawMeta      bool
		forwardMinor bool
		trajStates   = make(map[string]*trajEventState)
		trajOrder    []string
	)

	getTraj := func(tid string) *trajEventState {
		st, ok := trajStates[tid]
		if !ok {
			st = &trajEventState{
				eventKinds:      make(map[string]eventKind),
				actionOwnerResp: make(map[string]string),
				eventRespID:     make(map[string]string),
				eventNode:       make(map[string]*actionTreeNode),
			}
			trajStates[tid] = st
			trajOrder = append(trajOrder, tid)
		}
		return st
	}

	attachNode := func(st *trajEventState, parent *actionTreeNode, added, checks []string) *actionTreeNode {
		node := &actionTreeNode{
			added:  added,
			checks: checks,
			hasAny: len(added) > 0 || (parent != nil && parent.hasAny),
		}
		if parent == nil {
			st.roots = append(st.roots, node)
		} else {
			parent.children = append(parent.children, node)
		}
		return node
	}

	for {
		line, _, err := readBoundedLine(br, MaxReaderLineBytes)
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return fmt.Errorf("line %d: %w", lineNum+1, err)
		}
		lineNum++
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 {
			continue
		}

		if !sawMeta {
			if err := rejectLoneUTF16Surrogates(trimmed); err != nil {
				return fmt.Errorf("line %d: %w", lineNum, err)
			}
			rawObj, err := decodeObjectUseNumber(trimmed)
			if err != nil {
				return fmt.Errorf("line %d: %w", lineNum, err)
			}
			if rawObj["type"] != RecordTypeMeta {
				return fmt.Errorf("line %d: events stream must begin with type='meta'", lineNum)
			}
			metaObj, ok := rawObj["meta"].(map[string]any)
			if !ok {
				return fmt.Errorf("line %d: meta must be an object", lineNum)
			}
			sv, _ := metaObj["schema_version"].(string)
			dt, _ := metaObj["document_type"].(string)
			if dt != DocumentTypeEvents {
				return fmt.Errorf("line %d: expected document_type=%q, got %q", lineNum, DocumentTypeEvents, dt)
			}
			if sv == SchemaVersionV20 {
				if err := ValidateRecordJSON(trimmed); err != nil {
					return fmt.Errorf("line %d: %w", lineNum, err)
				}
			} else if isATIFV2MinorVersion(sv) {
				forwardMinor = true
			} else {
				return fmt.Errorf("line %d: invalid schema_version %q", lineNum, sv)
			}
			sawMeta = true
			continue
		}

		if forwardMinor {
			// Forward-compatible ATIF-v2.x minor stream: accept unknown record
			// types and unknown future fields/variants per SPEC.md while still
			// enforcing JSON object syntax and surrogate safety.
			if err := rejectLoneUTF16Surrogates(trimmed); err != nil {
				return fmt.Errorf("line %d: %w", lineNum, err)
			}
			if _, err := decodeObjectUseNumber(trimmed); err != nil {
				return fmt.Errorf("line %d: %w", lineNum, err)
			}
			continue
		}

		rec, err := validateAndParseRecordJSON(trimmed)
		if err != nil {
			return fmt.Errorf("line %d: %w", lineNum, err)
		}

		switch rec.Type {
		case RecordTypeMeta:
			return fmt.Errorf("line %d: duplicate type='meta' record", lineNum)
		case RecordTypeSession, RecordTypeTrajectory, RecordTypeStep:
			return fmt.Errorf("line %d: type=%q record is not allowed in an events document", lineNum, rec.Type)
		case RecordTypeExtension:
			continue
		case RecordTypeEvent:
			ev := rec.Event
			if ev.Session != nil {
				continue
			}
			tid := derefStr(rec.TrajectoryID)
			st := getTraj(tid)

			// Monotonic non-decreasing explicit event.seq per trajectory.
			if ev.Seq != nil {
				if st.lastSeq != nil && *ev.Seq < *st.lastSeq {
					return fmt.Errorf("line %d: trajectory %q event.seq %d decreased below previous %d", lineNum, tid, *ev.Seq, *st.lastSeq)
				}
				seqVal := *ev.Seq
				st.lastSeq = &seqVal
			}

			// Branch validation: after_event_id must reference an earlier
			// step/action/branch event (not a trajectory patch or unknown ID).
			if ev.Branch != nil {
				if ev.Branch.AfterEventID != nil {
					target := *ev.Branch.AfterEventID
					kind, exists := st.eventKinds[target]
					if !exists {
						return fmt.Errorf("line %d: trajectory %q branch.after_event_id %q does not reference an earlier event", lineNum, tid, target)
					}
					if kind == evKindTrajectoryPatch {
						return fmt.Errorf("line %d: trajectory %q branch.after_event_id %q cannot target a trajectory patch event", lineNum, tid, target)
					}
					// Restore active step response_id and action tree node from target event.
					st.activeRespID = st.eventRespID[target]
					st.activeNode = st.eventNode[target]
				} else {
					st.activeRespID = ""
					st.activeNode = nil
				}
			}

			// Record event kind & lightweight action ownership checks.
			switch {
			case ev.Trajectory != nil:
				st.eventKinds[ev.EventID] = evKindTrajectoryPatch
			case ev.Step != nil:
				st.eventKinds[ev.EventID] = evKindStepOrAction
				respID := derefStr(ev.ResponseID)
				isMetricsOnlyLate := ev.Step.Source == "agent" &&
					len(ev.Step.Content) == 0 && len(ev.Step.Actions) == 0 &&
					ev.Step.Metrics != nil && respID != "" &&
					st.lastAgentRespID != ""

				if isMetricsOnlyLate {
					// R9: late metrics-only agent event aliases its response_id
					// to the most recent agent step's actions.
					st.activeRespID = respID
					st.activeNode = st.lastAgentNode
				} else if ev.Step.Source == "agent" {
					sameStep := (respID != "" && respID == st.activeRespID) ||
						(respID == "" && st.activeRespID == "" && st.activeNode != nil && st.activeNode.hasAny)
					if !sameStep {
						st.activeRespID = respID
						st.activeNode = nil
					}
					var added []string
					if len(ev.Step.Actions) > 0 {
						added = make([]string, 0, len(ev.Step.Actions))
						for _, act := range ev.Step.Actions {
							if prevResp, exists := st.actionOwnerResp[act.ActionID]; exists && respID != "" && prevResp != "" && prevResp != respID {
								return fmt.Errorf("line %d: trajectory %q duplicate action_id %q across distinct response_ids (%q vs %q)", lineNum, tid, act.ActionID, prevResp, respID)
							}
							if respID != "" {
								st.actionOwnerResp[act.ActionID] = respID
							}
							added = append(added, act.ActionID)
						}
					}
					var checks []string
					for _, part := range ev.Step.Content {
						if part.ActionID != nil {
							checks = append(checks, *part.ActionID)
						}
					}
					if len(added) > 0 || len(checks) > 0 {
						st.activeNode = attachNode(st, st.activeNode, added, checks)
					}
					st.lastAgentRespID = st.activeRespID
					st.lastAgentNode = st.activeNode
				} else {
					// Non-agent step closes any open agent step.
					st.activeRespID = ""
					st.activeNode = nil
				}
				st.eventRespID[ev.EventID] = st.activeRespID
				st.eventNode[ev.EventID] = st.activeNode
			case ev.Action != nil:
				st.eventKinds[ev.EventID] = evKindStepOrAction
				actID := ev.Action.ActionID
				if ev.ResponseID != nil && *ev.ResponseID != "" {
					if prevResp, exists := st.actionOwnerResp[actID]; exists && prevResp != *ev.ResponseID {
						return fmt.Errorf("line %d: trajectory %q duplicate action_id %q across distinct response_ids (%q vs %q)", lineNum, tid, actID, prevResp, *ev.ResponseID)
					}
					st.actionOwnerResp[actID] = *ev.ResponseID
				}
				// If this action updates an already-owned action (possibly from
				// a displaced branch), record that branch's response/actions on
				// this event so a later rewind onto this event restores them.
				if ownerResp, exists := st.actionOwnerResp[actID]; exists && ownerResp != "" {
					st.eventRespID[ev.EventID] = ownerResp
					st.eventNode[ev.EventID] = attachNode(st, st.activeNode, []string{actID}, nil)
				} else {
					node := attachNode(st, st.activeNode, []string{actID}, nil)
					st.activeNode = node
					st.eventRespID[ev.EventID] = st.activeRespID
					st.eventNode[ev.EventID] = node
				}
			case ev.Branch != nil:
				st.eventKinds[ev.EventID] = evKindBranch
				st.eventRespID[ev.EventID] = st.activeRespID
				st.eventNode[ev.EventID] = st.activeNode
			}
		}
	}

	if !sawMeta {
		return errors.New("ATIF-v2.0 events stream is empty (missing line-1 meta)")
	}

	// Verify all content[].action_id references via a single iterative DFS per
	// trajectory using one mutable active-action hash set (O(N) time and memory).
	for _, tid := range trajOrder {
		if err := verifyActionTree(tid, trajStates[tid].roots); err != nil {
			return err
		}
	}
	return nil
}

// actionTreeNode records per-event action deltas and content[].action_id
// lookups in an event tree so ValidateEventsStream can verify every branch
// path in a single iterative DFS with one mutable map (O(N) time and memory).
type actionTreeNode struct {
	added    []string
	checks   []string
	children []*actionTreeNode
	hasAny   bool
}

func verifyActionTree(tid string, roots []*actionTreeNode) error {
	type frame struct {
		node       *actionTreeNode
		childIdx   int
		entered    bool
		newlyAdded []string
	}
	active := make(map[string]struct{})
	var stack []frame
	for _, root := range roots {
		stack = append(stack[:0], frame{node: root})
		for len(stack) > 0 {
			top := &stack[len(stack)-1]
			if !top.entered {
				top.entered = true
				for _, id := range top.node.added {
					if _, exists := active[id]; !exists {
						active[id] = struct{}{}
						top.newlyAdded = append(top.newlyAdded, id)
					}
				}
				for _, chk := range top.node.checks {
					if _, ok := active[chk]; !ok {
						return fmt.Errorf("trajectory %q: content action_id %q does not resolve in active step", tid, chk)
					}
				}
			}
			if top.childIdx < len(top.node.children) {
				child := top.node.children[top.childIdx]
				top.childIdx++
				stack = append(stack, frame{node: child})
				continue
			}
			for _, id := range top.newlyAdded {
				delete(active, id)
			}
			stack = stack[:len(stack)-1]
		}
	}
	return nil
}

func derefStr(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func validateRecordSemantics(rec *AtifRecord) error {
	switch rec.Type {
	case RecordTypeMeta:
		if rec.Meta == nil {
			return errors.New("meta record missing meta payload")
		}
		if rec.Meta.CreateTime != nil {
			if err := validateRFC3339Timestamp(*rec.Meta.CreateTime); err != nil {
				return fmt.Errorf("meta.create_time: %w", err)
			}
		}
		if err := validateExtensionsMap(rec.Meta.Extensions); err != nil {
			return fmt.Errorf("meta.extensions: %w", err)
		}
		if rec.Meta.Manifest != nil {
			for i := range rec.Meta.Manifest.Sessions {
				if err := validateSessionSemantics(&rec.Meta.Manifest.Sessions[i].Session); err != nil {
					return fmt.Errorf("meta.manifest.sessions[%d]: %w", i, err)
				}
			}
			for i := range rec.Meta.Manifest.Trajectories {
				mt := &rec.Meta.Manifest.Trajectories[i].Trajectory
				if err := validateManifestTrajectorySemantics(mt); err != nil {
					return fmt.Errorf("meta.manifest.trajectories[%d]: %w", i, err)
				}
			}
		}
	case RecordTypeSession:
		if rec.Session == nil {
			return errors.New("session record missing session payload")
		}
		return validateSessionSemantics(rec.Session)
	case RecordTypeTrajectory:
		if rec.Trajectory == nil {
			return errors.New("trajectory record missing trajectory payload")
		}
		return validateTrajectorySemantics(rec.Trajectory)
	case RecordTypeStep:
		if rec.Step == nil {
			return errors.New("step record missing step payload")
		}
		return validateStepSemantics(rec.Step)
	case RecordTypeEvent:
		if rec.Event == nil {
			return errors.New("event record missing event payload")
		}
		return validateEventSemantics(rec.Event)
	case RecordTypeExtension:
		if rec.Extension == nil {
			return errors.New("extension record missing extension payload")
		}
		if err := validateExtensionNamespace(rec.Extension.Namespace); err != nil {
			return fmt.Errorf("extension.namespace: %w", err)
		}
	}
	return nil
}

func validateSessionSemantics(s *Session) error {
	if s.StartTime != nil {
		if err := validateRFC3339Timestamp(*s.StartTime); err != nil {
			return fmt.Errorf("start_time: %w", err)
		}
	}
	if s.EndTime != nil {
		if err := validateRFC3339Timestamp(*s.EndTime); err != nil {
			return fmt.Errorf("end_time: %w", err)
		}
	}
	if s.FinalMetrics != nil {
		if err := validateFinalMetricsSemantics(s.FinalMetrics); err != nil {
			return fmt.Errorf("final_metrics: %w", err)
		}
	}
	if err := validateExtensionsMap(s.Extensions); err != nil {
		return fmt.Errorf("extensions: %w", err)
	}
	return nil
}

func validateTrajectorySemantics(t *Trajectory) error {
	if t.ParentTrajectoryID == nil {
		if t.TrajectoryDepth != nil && *t.TrajectoryDepth != 0 {
			return fmt.Errorf("root trajectory without parent_trajectory_id cannot have trajectory_depth=%d", *t.TrajectoryDepth)
		}
		if len(t.AncestorTrajectoryIDs) > 0 {
			return errors.New("root trajectory without parent_trajectory_id cannot have non-empty ancestor_trajectory_ids")
		}
	}
	if t.StartTime != nil {
		if err := validateRFC3339Timestamp(*t.StartTime); err != nil {
			return fmt.Errorf("start_time: %w", err)
		}
	}
	if t.EndTime != nil {
		if err := validateRFC3339Timestamp(*t.EndTime); err != nil {
			return fmt.Errorf("end_time: %w", err)
		}
	}
	if err := validateEnvironments(t.Environments); err != nil {
		return err
	}
	if t.FinalMetrics != nil {
		if err := validateFinalMetricsSemantics(t.FinalMetrics); err != nil {
			return fmt.Errorf("final_metrics: %w", err)
		}
	}
	if err := validateExtensionsMap(t.Agent.Extensions); err != nil {
		return fmt.Errorf("agent.extensions: %w", err)
	}
	if err := validateExtensionsMap(t.Extensions); err != nil {
		return fmt.Errorf("extensions: %w", err)
	}
	return nil
}

func validateManifestTrajectorySemantics(t *ManifestTrajectory) error {
	if t.ParentTrajectoryID == nil {
		if t.TrajectoryDepth != nil && *t.TrajectoryDepth != 0 {
			return fmt.Errorf("root manifest trajectory without parent_trajectory_id cannot have trajectory_depth=%d", *t.TrajectoryDepth)
		}
		if len(t.AncestorTrajectoryIDs) > 0 {
			return errors.New("root manifest trajectory without parent_trajectory_id cannot have non-empty ancestor_trajectory_ids")
		}
	}
	if t.StartTime != nil {
		if err := validateRFC3339Timestamp(*t.StartTime); err != nil {
			return fmt.Errorf("start_time: %w", err)
		}
	}
	if t.EndTime != nil {
		if err := validateRFC3339Timestamp(*t.EndTime); err != nil {
			return fmt.Errorf("end_time: %w", err)
		}
	}
	if err := validateEnvironments(t.Environments); err != nil {
		return err
	}
	if t.FinalMetrics != nil {
		if err := validateFinalMetricsSemantics(t.FinalMetrics); err != nil {
			return fmt.Errorf("final_metrics: %w", err)
		}
	}
	if err := validateExtensionsMap(t.Extensions); err != nil {
		return fmt.Errorf("extensions: %w", err)
	}
	return nil
}

func validateEnvironments(envs []EnvironmentDefinition) error {
	if len(envs) > 1 {
		seen := make(map[string]struct{}, len(envs))
		for i, env := range envs {
			if env.Name == nil || *env.Name == "" {
				return fmt.Errorf("environments[%d].name is required when multiple environments are declared", i)
			}
			if _, dup := seen[*env.Name]; dup {
				return fmt.Errorf("environments[%d].name %q is duplicated", i, *env.Name)
			}
			seen[*env.Name] = struct{}{}
		}
	}
	for i, env := range envs {
		if err := validateExtensionsMap(env.Extensions); err != nil {
			return fmt.Errorf("environments[%d].extensions: %w", i, err)
		}
	}
	return nil
}

func validateStepSemantics(step *Step) error {
	if step == nil {
		return errors.New("step is nil")
	}
	if step.StartTime != nil {
		if err := validateRFC3339Timestamp(*step.StartTime); err != nil {
			return fmt.Errorf("start_time: %w", err)
		}
	}
	if step.EndTime != nil {
		if err := validateRFC3339Timestamp(*step.EndTime); err != nil {
			return fmt.Errorf("end_time: %w", err)
		}
	}
	if step.Metrics != nil {
		if err := validateStepMetricsSemantics(step.Metrics); err != nil {
			return fmt.Errorf("metrics: %w", err)
		}
	}
	if err := validateExtensionsMap(step.Extensions); err != nil {
		return fmt.Errorf("extensions: %w", err)
	}

	actionIDs := make(map[string]struct{}, len(step.Actions))
	for i := range step.Actions {
		act := &step.Actions[i]
		if _, dup := actionIDs[act.ActionID]; dup {
			return fmt.Errorf("actions[%d].action_id %q is duplicated within step", i, act.ActionID)
		}
		actionIDs[act.ActionID] = struct{}{}
		if act.StartTime != nil {
			if err := validateRFC3339Timestamp(*act.StartTime); err != nil {
				return fmt.Errorf("actions[%d].start_time: %w", i, err)
			}
		}
		if act.EndTime != nil {
			if err := validateRFC3339Timestamp(*act.EndTime); err != nil {
				return fmt.Errorf("actions[%d].end_time: %w", i, err)
			}
		}
		if act.Approval != nil && act.Approval.DecisionTime != nil {
			if err := validateRFC3339Timestamp(*act.Approval.DecisionTime); err != nil {
				return fmt.Errorf("actions[%d].approval.decision_time: %w", i, err)
			}
		}
		if act.Metrics != nil {
			if err := validateStepMetricsSemantics(act.Metrics); err != nil {
				return fmt.Errorf("actions[%d].metrics: %w", i, err)
			}
		}
		if err := validateExtensionsMap(act.Extensions); err != nil {
			return fmt.Errorf("actions[%d].extensions: %w", i, err)
		}
		for j := range act.Output {
			if err := validateExtensionsMap(act.Output[j].Extensions); err != nil {
				return fmt.Errorf("actions[%d].output[%d].extensions: %w", i, j, err)
			}
		}
	}

	// Every inline action ContentPart must resolve to an Action in step.actions.
	for i := range step.Content {
		p := &step.Content[i]
		if p.ActionID != nil {
			if _, ok := actionIDs[*p.ActionID]; !ok {
				return fmt.Errorf("content[%d].action_id %q not found in step.actions", i, *p.ActionID)
			}
		}
		if err := validateExtensionsMap(p.Extensions); err != nil {
			return fmt.Errorf("content[%d].extensions: %w", i, err)
		}
	}
	return nil
}

func validateEventSemantics(ev *TrajectoryEvent) error {
	if err := validateRFC3339Timestamp(ev.Timestamp); err != nil {
		return fmt.Errorf("event.timestamp: %w", err)
	}
	if err := validateExtensionsMap(ev.Extensions); err != nil {
		return fmt.Errorf("event.extensions: %w", err)
	}
	if ev.Session != nil {
		if ev.Session.FinalMetrics != nil {
			if err := validateFinalMetricsSemantics(ev.Session.FinalMetrics); err != nil {
				return fmt.Errorf("event.session.final_metrics: %w", err)
			}
		}
		if err := validateExtensionsMap(ev.Session.Extensions); err != nil {
			return fmt.Errorf("event.session.extensions: %w", err)
		}
	}
	if ev.Trajectory != nil {
		if err := validateEnvironments(ev.Trajectory.Environments); err != nil {
			return fmt.Errorf("event.trajectory: %w", err)
		}
		if ev.Trajectory.FinalMetrics != nil {
			if err := validateFinalMetricsSemantics(ev.Trajectory.FinalMetrics); err != nil {
				return fmt.Errorf("event.trajectory.final_metrics: %w", err)
			}
		}
		if err := validateExtensionsMap(ev.Trajectory.Extensions); err != nil {
			return fmt.Errorf("event.trajectory.extensions: %w", err)
		}
	}
	if ev.Step != nil {
		if ev.Step.StartTime != nil {
			if err := validateRFC3339Timestamp(*ev.Step.StartTime); err != nil {
				return fmt.Errorf("event.step.start_time: %w", err)
			}
		}
		if ev.Step.EndTime != nil {
			if err := validateRFC3339Timestamp(*ev.Step.EndTime); err != nil {
				return fmt.Errorf("event.step.end_time: %w", err)
			}
		}
		if ev.Step.Metrics != nil {
			if err := validateStepMetricsSemantics(ev.Step.Metrics); err != nil {
				return fmt.Errorf("event.step.metrics: %w", err)
			}
		}
		if err := validateExtensionsMap(ev.Step.Extensions); err != nil {
			return fmt.Errorf("event.step.extensions: %w", err)
		}
		for i := range ev.Step.Actions {
			if ev.Step.Actions[i].Metrics != nil {
				if err := validateStepMetricsSemantics(ev.Step.Actions[i].Metrics); err != nil {
					return fmt.Errorf("event.step.actions[%d].metrics: %w", i, err)
				}
			}
			if err := validateExtensionsMap(ev.Step.Actions[i].Extensions); err != nil {
				return fmt.Errorf("event.step.actions[%d].extensions: %w", i, err)
			}
		}
	}
	if ev.Action != nil {
		if ev.Action.StartTime != nil {
			if err := validateRFC3339Timestamp(*ev.Action.StartTime); err != nil {
				return fmt.Errorf("event.action.start_time: %w", err)
			}
		}
		if ev.Action.EndTime != nil {
			if err := validateRFC3339Timestamp(*ev.Action.EndTime); err != nil {
				return fmt.Errorf("event.action.end_time: %w", err)
			}
		}
		if ev.Action.Metrics != nil {
			if err := validateStepMetricsSemantics(ev.Action.Metrics); err != nil {
				return fmt.Errorf("event.action.metrics: %w", err)
			}
		}
		if err := validateExtensionsMap(ev.Action.Extensions); err != nil {
			return fmt.Errorf("event.action.extensions: %w", err)
		}
	}
	return nil
}

func validateStepMetricsSemantics(m *StepMetrics) error {
	if err := validateInclusiveTokens(m.InputTokens, m.CacheReadTokens, m.CacheWriteTokens, m.OutputTokens, m.ReasoningTokens); err != nil {
		return err
	}
	for i := range m.Granular {
		g := &m.Granular[i]
		if err := validateInclusiveTokens(g.InputTokens, g.CacheReadTokens, g.CacheWriteTokens, g.OutputTokens, g.ReasoningTokens); err != nil {
			return fmt.Errorf("granular[%d]: %w", i, err)
		}
	}
	return validateExtensionsMap(m.Extensions)
}

func validateFinalMetricsSemantics(m *FinalMetrics) error {
	if err := validateInclusiveTokens(m.TotalInputTokens, m.TotalCacheReadTokens, m.TotalCacheWriteTokens, m.TotalOutputTokens, m.TotalReasoningTokens); err != nil {
		return err
	}
	for i := range m.Granular {
		g := &m.Granular[i]
		if err := validateInclusiveTokens(g.InputTokens, g.CacheReadTokens, g.CacheWriteTokens, g.OutputTokens, g.ReasoningTokens); err != nil {
			return fmt.Errorf("granular[%d]: %w", i, err)
		}
	}
	return validateExtensionsMap(m.Extensions)
}

// validateInclusiveTokens enforces ATIF v2.0's inclusive token invariants:
//   - input_tokens >= cache_read_tokens + cache_write_tokens
//   - output_tokens >= reasoning_tokens
func validateInclusiveTokens(input, cacheRead, cacheWrite, output, reasoning *int64) error {
	if cacheRead != nil || cacheWrite != nil {
		if input == nil {
			return errors.New("cache_read_tokens/cache_write_tokens require input_tokens")
		}
		var cacheSum int64
		if cacheRead != nil {
			cacheSum += *cacheRead
		}
		if cacheWrite != nil {
			if *cacheWrite > math.MaxInt64-cacheSum {
				return errors.New("cache_read_tokens + cache_write_tokens overflows int64")
			}
			cacheSum += *cacheWrite
		}
		if *input < cacheSum {
			return fmt.Errorf("input_tokens (%d) must be >= cache_read_tokens + cache_write_tokens (%d)", *input, cacheSum)
		}
	}
	if reasoning != nil {
		if output == nil {
			return errors.New("reasoning_tokens requires output_tokens")
		}
		if *output < *reasoning {
			return fmt.Errorf("output_tokens (%d) must be >= reasoning_tokens (%d)", *output, *reasoning)
		}
	}
	return nil
}

// validateRFC3339Timestamp enforces strict RFC 3339 timestamps with an explicit
// timezone offset (as required by common-defs.schema.json#/$defs/Timestamp).
func validateRFC3339Timestamp(v string) error {
	if v == "" || strings.TrimSpace(v) != v {
		return fmt.Errorf("invalid RFC 3339 timestamp %q", v)
	}
	t, err := time.Parse(time.RFC3339Nano, v)
	if err != nil {
		return fmt.Errorf("invalid RFC 3339 timestamp %q: %w", v, err)
	}
	if t.Year() < 1 {
		return fmt.Errorf("invalid RFC 3339 timestamp %q: year must be >= 1", v)
	}
	_, offset := t.Zone()
	if offset >= 24*3600 || offset <= -24*3600 {
		return fmt.Errorf("invalid RFC 3339 timestamp %q: timezone offset must be strictly less than 24h", v)
	}
	return nil
}

func validateExtensionsMap(ext map[string]map[string]any) error {
	for ns := range ext {
		if err := validateExtensionNamespace(ns); err != nil {
			return err
		}
	}
	return nil
}

// validateExtensionNamespace checks that ns is either a valid reverse-DNS
// domain identifier (at least two dot-separated DNS-like labels, e.g.
// "io.scion.trajectory") or a valid RFC 3986 URI with a scheme (e.g.
// "https://example.com/ext" or "urn:example:ext").
func validateExtensionNamespace(ns string) error {
	if ns == "" || strings.ContainsAny(ns, " \t\r\n") {
		return fmt.Errorf("invalid extension namespace %q", ns)
	}
	if strings.Contains(ns, ":") {
		u, err := url.Parse(ns)
		if err != nil || u.Scheme == "" {
			return fmt.Errorf("invalid extension namespace URI %q", ns)
		}
		for i := 0; i < len(u.Scheme); i++ {
			c := u.Scheme[i]
			valid := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') ||
				(i > 0 && ((c >= '0' && c <= '9') || c == '+' || c == '-' || c == '.'))
			if !valid {
				return fmt.Errorf("invalid extension namespace URI scheme %q", ns)
			}
		}
		return nil
	}
	labels := strings.Split(ns, ".")
	if len(labels) < 2 {
		return fmt.Errorf("invalid reverse-DNS extension namespace %q: must contain at least one '.'", ns)
	}
	for _, lbl := range labels {
		if lbl == "" || lbl[0] == '-' || lbl[len(lbl)-1] == '-' {
			return fmt.Errorf("invalid reverse-DNS extension namespace %q", ns)
		}
		for i := 0; i < len(lbl); i++ {
			c := lbl[i]
			valid := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') ||
				(c >= '0' && c <= '9') || c == '-' || c == '_'
			if !valid {
				return fmt.Errorf("invalid reverse-DNS extension namespace %q", ns)
			}
		}
	}
	return nil
}

// validateRawIntegerRanges walks the decoded JSON tree (produced by
// jsonschema.UnmarshalJSON, which uses json.Number) and enforces signed int32
// and int64 wire ranges on known ATIF v2.0 integer fields (skipping opaque
// user/extension maps).
func validateRawIntegerRanges(v any) error {
	obj, ok := v.(map[string]any)
	if !ok {
		return nil
	}
	for k, val := range obj {
		if opaqueMapKeys[k] {
			continue
		}
		if k == "exit_code" {
			if num, ok := val.(json.Number); ok {
				n, err := strconv.ParseInt(num.String(), 10, 32)
				if err != nil {
					return fmt.Errorf("field %q value %s exceeds signed int32 range", k, num.String())
				}
				_ = n
				continue
			}
		}
		if protojsonIntScalarFields[k] {
			if num, ok := val.(json.Number); ok {
				if _, err := strconv.ParseInt(num.String(), 10, 64); err != nil {
					return fmt.Errorf("field %q value %s exceeds signed int64 range", k, num.String())
				}
				continue
			}
		}
		if protojsonIntArrayFields[k] {
			if arr, ok := val.([]any); ok {
				for i, elem := range arr {
					if num, ok := elem.(json.Number); ok {
						if _, err := strconv.ParseInt(num.String(), 10, 64); err != nil {
							return fmt.Errorf("field %q[%d] value %s exceeds signed int64 range", k, i, num.String())
						}
					}
				}
				continue
			}
		}
		switch tv := val.(type) {
		case map[string]any:
			if err := validateRawIntegerRanges(tv); err != nil {
				return err
			}
		case []any:
			for _, elem := range tv {
				if err := validateRawIntegerRanges(elem); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// rejectLoneUTF16Surrogates scans JSON string literals in data and rejects any
// \uD800-\uDFFF escape that is not part of a valid high+low surrogate pair.
// Go's encoding/json silently replaces lone surrogates with U+FFFD.
func rejectLoneUTF16Surrogates(data []byte) error {
	inString := false
	for i := 0; i < len(data); i++ {
		b := data[i]
		if !inString {
			if b == '"' {
				inString = true
			}
			continue
		}
		if b == '"' {
			inString = false
			continue
		}
		if b != '\\' {
			continue
		}
		i++
		if i >= len(data) {
			break
		}
		if data[i] != 'u' {
			continue
		}
		if i+4 >= len(data) {
			continue
		}
		code, err := strconv.ParseUint(string(data[i+1:i+5]), 16, 16)
		if err != nil {
			continue
		}
		if code >= 0xDC00 && code <= 0xDFFF {
			return fmt.Errorf("lone low UTF-16 surrogate \\u%04x", code)
		}
		if code >= 0xD800 && code <= 0xDBFF {
			if i+10 >= len(data) || data[i+5] != '\\' || data[i+6] != 'u' {
				return fmt.Errorf("lone high UTF-16 surrogate \\u%04x", code)
			}
			low, err := strconv.ParseUint(string(data[i+7:i+11]), 16, 16)
			if err != nil || low < 0xDC00 || low > 0xDFFF {
				return fmt.Errorf("lone high UTF-16 surrogate \\u%04x", code)
			}
			i += 10
		} else {
			i += 4
		}
	}
	return nil
}
