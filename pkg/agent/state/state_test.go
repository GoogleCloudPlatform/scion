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

package state

import (
	"encoding/json"
	"testing"
	"time"
)

func TestPhaseIsValid(t *testing.T) {
	tests := []struct {
		phase Phase
		want  bool
	}{
		// All 10 valid phases.
		{PhaseCreated, true},
		{PhaseProvisioning, true},
		{PhaseCloning, true},
		{PhaseStarting, true},
		{PhaseRunning, true},
		{PhaseSuspended, true},
		{PhaseStopping, true},
		{PhaseStopped, true},
		{PhaseError, true},
		{PhaseHalted, true},
		// Legacy values that should NOT be valid.
		{"pending", false},
		{"deleted", false},
		{"restored", false},
		// Case sensitivity.
		{"RUNNING", false},
		{"Running", false},
		{"CREATED", false},
		// Empty and garbage.
		{"", false},
		{"bogus", false},
	}

	for _, tt := range tests {
		t.Run(string(tt.phase), func(t *testing.T) {
			if got := tt.phase.IsValid(); got != tt.want {
				t.Errorf("Phase(%q).IsValid() = %v, want %v", tt.phase, got, tt.want)
			}
		})
	}
}

func TestPhaseValidate(t *testing.T) {
	if err := PhaseRunning.Validate(); err != nil {
		t.Errorf("PhaseRunning.Validate() returned unexpected error: %v", err)
	}
	if err := Phase("bogus").Validate(); err == nil {
		t.Error("Phase(\"bogus\").Validate() returned nil, want error")
	}
}

func TestPhaseString(t *testing.T) {
	if s := PhaseRunning.String(); s != "running" {
		t.Errorf("PhaseRunning.String() = %q, want %q", s, "running")
	}
}

func TestActivityIsValid(t *testing.T) {
	tests := []struct {
		activity Activity
		want     bool
	}{
		// All 12 valid activities.
		{ActivityInitializing, true},
		{ActivityWorking, true},
		{ActivityThinking, true},
		{ActivityExecuting, true},
		{ActivityWaitingForInput, true},
		{ActivityBlocked, true},
		{ActivityIdle, true},
		{ActivityCompleted, true},
		{ActivityLimitsExceeded, true},
		{ActivityStalled, true},
		{ActivityOffline, true},
		{ActivityCrashed, true},
		{ActivityHarnessError, true},
		{ActivityQuotaExhausted, true},
		// Empty is valid (omitempty / non-running phase).
		{"", true},
		// Legacy values that should NOT be valid.
		{"busy", false},
		{"IDLE", false},
		{"THINKING", false},
		{"EXECUTING", false},
		{"WAITING_FOR_INPUT", false},
		// Garbage.
		{"bogus", false},
	}

	for _, tt := range tests {
		name := string(tt.activity)
		if name == "" {
			name = "(empty)"
		}
		t.Run(name, func(t *testing.T) {
			if got := tt.activity.IsValid(); got != tt.want {
				t.Errorf("Activity(%q).IsValid() = %v, want %v", tt.activity, got, tt.want)
			}
		})
	}
}

func TestActivityValidate(t *testing.T) {
	if err := ActivityWorking.Validate(); err != nil {
		t.Errorf("ActivityWorking.Validate() returned unexpected error: %v", err)
	}
	if err := Activity("").Validate(); err != nil {
		t.Errorf("Activity(\"\").Validate() returned unexpected error: %v", err)
	}
	if err := Activity("busy").Validate(); err == nil {
		t.Error("Activity(\"busy\").Validate() returned nil, want error")
	}
}

func TestActivityString(t *testing.T) {
	if s := ActivityWaitingForInput.String(); s != "waiting_for_input" {
		t.Errorf("ActivityWaitingForInput.String() = %q, want %q", s, "waiting_for_input")
	}
}

func TestActivityIsSticky(t *testing.T) {
	tests := []struct {
		activity Activity
		want     bool
	}{
		{ActivityWaitingForInput, true},
		{ActivityBlocked, true},
		{ActivityIdle, true},
		{ActivityCompleted, true},
		{ActivityLimitsExceeded, true},
		{ActivityCrashed, true},
		{ActivityHarnessError, true},
		{ActivityQuotaExhausted, true},
		{ActivityWorking, false},
		{ActivityThinking, false},
		{ActivityExecuting, false},
		{ActivityStalled, false},
		{ActivityOffline, false},
		{"", false},
	}

	for _, tt := range tests {
		name := string(tt.activity)
		if name == "" {
			name = "(empty)"
		}
		t.Run(name, func(t *testing.T) {
			if got := tt.activity.IsSticky(); got != tt.want {
				t.Errorf("Activity(%q).IsSticky() = %v, want %v", tt.activity, got, tt.want)
			}
		})
	}
}

// TestActivityIsSuspendEligible covers every activity: only idle, completed,
// and harness_error may be auto-suspended by the idle policy; blocked and
// waiting_for_input wait on a specific event and never are.
func TestActivityIsSuspendEligible(t *testing.T) {
	eligible := map[Activity]bool{
		ActivityIdle:             true,
		ActivityCompleted:        true,
		ActivityHarnessError:     true,
		ActivityQuotaExhausted:   true,
		ActivityDegenerateOutput: true,
	}
	for _, a := range append(Activities(), "") {
		if got := a.IsSuspendEligible(); got != eligible[a] {
			t.Errorf("Activity(%q).IsSuspendEligible() = %v, want %v", a, got, eligible[a])
		}
	}

	gotList := SuspendEligibleActivities()
	if len(gotList) != len(eligible) {
		t.Fatalf("SuspendEligibleActivities() = %v (len %d), want len %d", gotList, len(gotList), len(eligible))
	}
	for _, s := range gotList {
		if !eligible[Activity(s)] {
			t.Errorf("SuspendEligibleActivities() returned unexpected %q", s)
		}
	}
}

func TestActivityIsPlatformSet(t *testing.T) {
	tests := []struct {
		activity Activity
		want     bool
	}{
		{ActivityStalled, true},
		{ActivityOffline, true},
		{ActivityWorking, false},
		{ActivityThinking, false},
		{ActivityExecuting, false},
		{ActivityWaitingForInput, false},
		{ActivityBlocked, false},
		{ActivityIdle, false},
		{ActivityCompleted, false},
		{ActivityLimitsExceeded, false},
		{ActivityCrashed, false},
		{"", false},
	}

	for _, tt := range tests {
		name := string(tt.activity)
		if name == "" {
			name = "(empty)"
		}
		t.Run(name, func(t *testing.T) {
			if got := tt.activity.IsPlatformSet(); got != tt.want {
				t.Errorf("Activity(%q).IsPlatformSet() = %v, want %v", tt.activity, got, tt.want)
			}
		})
	}
}

func TestActivityIsTerminal(t *testing.T) {
	tests := []struct {
		activity Activity
		want     bool
	}{
		{ActivityCrashed, true},
		{ActivityLimitsExceeded, true},
		{ActivityWorking, false},
		{ActivityThinking, false},
		{ActivityExecuting, false},
		{ActivityWaitingForInput, false},
		{ActivityBlocked, false},
		{ActivityIdle, false},
		{ActivityCompleted, false},
		{ActivityStalled, false},
		{ActivityOffline, false},
		{"", false},
	}

	for _, tt := range tests {
		name := string(tt.activity)
		if name == "" {
			name = "(empty)"
		}
		t.Run(name, func(t *testing.T) {
			if got := tt.activity.IsTerminal(); got != tt.want {
				t.Errorf("Activity(%q).IsTerminal() = %v, want %v", tt.activity, got, tt.want)
			}
		})
	}
}

func TestDisplayStatus(t *testing.T) {
	tests := []struct {
		name  string
		state AgentState
		want  string
	}{
		{
			name:  "running with activity returns activity",
			state: AgentState{Phase: PhaseRunning, Activity: ActivityThinking},
			want:  "thinking",
		},
		{
			name:  "running with executing returns executing",
			state: AgentState{Phase: PhaseRunning, Activity: ActivityExecuting},
			want:  "executing",
		},
		{
			name:  "running with waiting_for_input returns waiting_for_input",
			state: AgentState{Phase: PhaseRunning, Activity: ActivityWaitingForInput},
			want:  "waiting_for_input",
		},
		{
			name:  "non-running phase returns phase",
			state: AgentState{Phase: PhaseProvisioning},
			want:  "provisioning",
		},
		{
			name:  "suspended returns phase",
			state: AgentState{Phase: PhaseSuspended},
			want:  "suspended",
		},
		{
			name:  "suspended with completed still returns suspended",
			state: AgentState{Phase: PhaseSuspended, Activity: ActivityCompleted},
			want:  "suspended",
		},
		{
			name:  "suspended with idle still returns suspended",
			state: AgentState{Phase: PhaseSuspended, Activity: ActivityIdle},
			want:  "suspended",
		},
		{
			name:  "stopped returns phase",
			state: AgentState{Phase: PhaseStopped},
			want:  "stopped",
		},
		{
			name:  "stopped with crashed returns crashed",
			state: AgentState{Phase: PhaseStopped, Activity: ActivityCrashed},
			want:  "crashed",
		},
		{
			name:  "stopped with limits_exceeded returns limits_exceeded",
			state: AgentState{Phase: PhaseStopped, Activity: ActivityLimitsExceeded},
			want:  "limits_exceeded",
		},
		{
			name:  "stopped with completed still returns stopped",
			state: AgentState{Phase: PhaseStopped, Activity: ActivityCompleted},
			want:  "stopped",
		},
		{
			name:  "error returns phase",
			state: AgentState{Phase: PhaseError},
			want:  "error",
		},
		{
			name:  "running with empty activity returns running",
			state: AgentState{Phase: PhaseRunning},
			want:  "running",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.state.DisplayStatus(); got != tt.want {
				t.Errorf("DisplayStatus() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestAgentStateValidate(t *testing.T) {
	tests := []struct {
		name    string
		state   AgentState
		wantErr bool
	}{
		{
			name:    "valid running with activity",
			state:   AgentState{Phase: PhaseRunning, Activity: ActivityWorking},
			wantErr: false,
		},
		{
			name:    "valid running with no activity",
			state:   AgentState{Phase: PhaseRunning},
			wantErr: false,
		},
		{
			name:    "valid non-running with no activity",
			state:   AgentState{Phase: PhaseStopped},
			wantErr: false,
		},
		{
			name:    "valid created with no activity",
			state:   AgentState{Phase: PhaseCreated},
			wantErr: false,
		},
		{
			name:    "valid suspended with no activity",
			state:   AgentState{Phase: PhaseSuspended},
			wantErr: false,
		},
		{
			name:    "valid: completed retained with suspended phase",
			state:   AgentState{Phase: PhaseSuspended, Activity: ActivityCompleted},
			wantErr: false,
		},
		{
			name:    "valid: idle retained with suspended phase",
			state:   AgentState{Phase: PhaseSuspended, Activity: ActivityIdle},
			wantErr: false,
		},
		{
			name:    "invalid: activity with suspended phase",
			state:   AgentState{Phase: PhaseSuspended, Activity: ActivityWorking},
			wantErr: true,
		},
		{
			name:    "invalid: blocked activity with suspended phase",
			state:   AgentState{Phase: PhaseSuspended, Activity: ActivityBlocked},
			wantErr: true,
		},
		{
			name:    "invalid: waiting_for_input activity with suspended phase",
			state:   AgentState{Phase: PhaseSuspended, Activity: ActivityWaitingForInput},
			wantErr: true,
		},
		{
			name:    "invalid: crashed activity with suspended phase",
			state:   AgentState{Phase: PhaseSuspended, Activity: ActivityCrashed},
			wantErr: true,
		},
		{
			name:    "invalid: stalled activity with suspended phase",
			state:   AgentState{Phase: PhaseSuspended, Activity: ActivityStalled},
			wantErr: true,
		},
		{
			name:    "valid: terminal activity with stopped phase",
			state:   AgentState{Phase: PhaseStopped, Activity: ActivityCrashed},
			wantErr: false,
		},
		{
			name:    "valid: limits_exceeded with stopped phase",
			state:   AgentState{Phase: PhaseStopped, Activity: ActivityLimitsExceeded},
			wantErr: false,
		},
		{
			name:    "valid: completed retained with stopped phase",
			state:   AgentState{Phase: PhaseStopped, Activity: ActivityCompleted},
			wantErr: false,
		},
		{
			name:    "valid: completed retained with halted phase",
			state:   AgentState{Phase: PhaseHalted, Activity: ActivityCompleted},
			wantErr: false,
		},
		{
			name:    "invalid: crashed activity with halted phase",
			state:   AgentState{Phase: PhaseHalted, Activity: ActivityCrashed},
			wantErr: true,
		},
		{
			name:    "invalid: working activity with halted phase",
			state:   AgentState{Phase: PhaseHalted, Activity: ActivityWorking},
			wantErr: true,
		},
		{
			name:    "invalid: non-terminal activity with stopped phase",
			state:   AgentState{Phase: PhaseStopped, Activity: ActivityWorking},
			wantErr: true,
		},
		{
			name:    "invalid: activity with provisioning phase",
			state:   AgentState{Phase: PhaseProvisioning, Activity: ActivityThinking},
			wantErr: true,
		},
		{
			name:    "invalid: bad phase",
			state:   AgentState{Phase: "bogus"},
			wantErr: true,
		},
		{
			name:    "invalid: bad activity",
			state:   AgentState{Phase: PhaseRunning, Activity: "bogus"},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.state.Validate()
			if (err != nil) != tt.wantErr {
				t.Errorf("Validate() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestJSONRoundTrip(t *testing.T) {
	original := AgentState{
		Phase:    PhaseRunning,
		Activity: ActivityExecuting,
		Detail: Detail{
			ToolName:    "Bash",
			Message:     "Running tests",
			TaskSummary: "Implement auth module",
		},
	}

	data, err := json.Marshal(original)
	if err != nil {
		t.Fatalf("Marshal failed: %v", err)
	}

	var decoded AgentState
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("Unmarshal failed: %v", err)
	}

	if decoded.Phase != original.Phase {
		t.Errorf("Phase = %q, want %q", decoded.Phase, original.Phase)
	}
	if decoded.Activity != original.Activity {
		t.Errorf("Activity = %q, want %q", decoded.Activity, original.Activity)
	}
	if decoded.Detail.ToolName != original.Detail.ToolName {
		t.Errorf("Detail.ToolName = %q, want %q", decoded.Detail.ToolName, original.Detail.ToolName)
	}
	if decoded.Detail.Message != original.Detail.Message {
		t.Errorf("Detail.Message = %q, want %q", decoded.Detail.Message, original.Detail.Message)
	}
	if decoded.Detail.TaskSummary != original.Detail.TaskSummary {
		t.Errorf("Detail.TaskSummary = %q, want %q", decoded.Detail.TaskSummary, original.Detail.TaskSummary)
	}
}

func TestJSONOmitempty(t *testing.T) {
	t.Run("empty activity and detail omitted", func(t *testing.T) {
		s := AgentState{Phase: PhaseStopped}
		data, err := json.Marshal(s)
		if err != nil {
			t.Fatalf("Marshal failed: %v", err)
		}

		var raw map[string]interface{}
		if err := json.Unmarshal(data, &raw); err != nil {
			t.Fatalf("Unmarshal failed: %v", err)
		}

		if _, ok := raw["activity"]; ok {
			t.Error("expected 'activity' to be omitted from JSON, but it was present")
		}
		if p, ok := raw["phase"]; !ok || p != "stopped" {
			t.Errorf("expected phase = 'stopped', got %v", p)
		}
	})

	t.Run("detail with values is present", func(t *testing.T) {
		s := AgentState{
			Phase:    PhaseRunning,
			Activity: ActivityExecuting,
			Detail:   Detail{ToolName: "Bash"},
		}
		data, err := json.Marshal(s)
		if err != nil {
			t.Fatalf("Marshal failed: %v", err)
		}

		var raw map[string]interface{}
		if err := json.Unmarshal(data, &raw); err != nil {
			t.Fatalf("Unmarshal failed: %v", err)
		}

		detail, ok := raw["detail"].(map[string]interface{})
		if !ok {
			t.Fatal("expected 'detail' to be present in JSON")
		}
		if detail["toolName"] != "Bash" {
			t.Errorf("expected detail.toolName = 'Bash', got %v", detail["toolName"])
		}
		// message and taskSummary should be omitted when empty.
		if _, ok := detail["message"]; ok {
			t.Error("expected 'message' to be omitted from detail, but it was present")
		}
		if _, ok := detail["taskSummary"]; ok {
			t.Error("expected 'taskSummary' to be omitted from detail, but it was present")
		}
	})
}

func TestPhasesEnumeration(t *testing.T) {
	phases := Phases()
	if len(phases) != 10 {
		t.Fatalf("Phases() returned %d items, want 10", len(phases))
	}

	// Verify all returned phases are valid.
	for _, p := range phases {
		if !p.IsValid() {
			t.Errorf("Phases() returned invalid phase: %q", p)
		}
	}

	// Defensive copy: mutating the returned slice must not affect future calls.
	phases[0] = "mutated"
	fresh := Phases()
	if fresh[0] == "mutated" {
		t.Error("Phases() did not return a defensive copy; mutation leaked")
	}
}

func TestPhaseOrdinal(t *testing.T) {
	tests := []struct {
		phase   Phase
		ordinal int
	}{
		{PhaseCreated, 1},
		{PhaseProvisioning, 2},
		{PhaseCloning, 3},
		{PhaseStarting, 4},
		{PhaseRunning, 5},
		{PhaseSuspended, 0},
		{PhaseStopping, 0},
		{PhaseStopped, 0},
		{PhaseError, 0},
		{PhaseHalted, 0},
	}
	for _, tt := range tests {
		if got := tt.phase.Ordinal(); got != tt.ordinal {
			t.Errorf("Phase(%q).Ordinal() = %d, want %d", tt.phase, got, tt.ordinal)
		}
	}

	// Verify strict ordering for forward-progress phases.
	forward := []Phase{PhaseCreated, PhaseProvisioning, PhaseCloning, PhaseStarting, PhaseRunning}
	for i := 1; i < len(forward); i++ {
		if forward[i].Ordinal() <= forward[i-1].Ordinal() {
			t.Errorf("Ordinal(%q)=%d should be > Ordinal(%q)=%d",
				forward[i], forward[i].Ordinal(), forward[i-1], forward[i-1].Ordinal())
		}
	}
}

func TestPhaseIsActivePhase(t *testing.T) {
	active := []Phase{PhaseCreated, PhaseProvisioning, PhaseCloning, PhaseStarting, PhaseRunning}
	for _, p := range active {
		if !p.IsActivePhase() {
			t.Errorf("Phase(%q).IsActivePhase() = false, want true", p)
		}
	}

	notActive := []Phase{PhaseSuspended, PhaseStopping, PhaseStopped, PhaseError, PhaseHalted}
	for _, p := range notActive {
		if p.IsActivePhase() {
			t.Errorf("Phase(%q).IsActivePhase() = true, want false", p)
		}
	}
}

func TestActivityImpliesRunning(t *testing.T) {
	implies := []Activity{ActivityWorking, ActivityThinking, ActivityExecuting,
		ActivityWaitingForInput, ActivityBlocked, ActivityIdle, ActivityCompleted, ActivityHarnessError, ActivityQuotaExhausted}
	for _, a := range implies {
		if !a.ImpliesRunning() {
			t.Errorf("Activity(%q).ImpliesRunning() = false, want true", a)
		}
	}

	doesNotImply := []Activity{ActivityLimitsExceeded, ActivityStalled, ActivityOffline, ActivityCrashed}
	for _, a := range doesNotImply {
		if a.ImpliesRunning() {
			t.Errorf("Activity(%q).ImpliesRunning() = true, want false", a)
		}
	}
}

func TestActivitiesEnumeration(t *testing.T) {
	activities := Activities()
	if len(activities) != 15 {
		t.Fatalf("Activities() returned %d items, want 15", len(activities))
	}

	// Verify all returned activities are valid.
	for _, a := range activities {
		if !a.IsValid() {
			t.Errorf("Activities() returned invalid activity: %q", a)
		}
	}

	// Defensive copy: mutating the returned slice must not affect future calls.
	activities[0] = "mutated"
	fresh := Activities()
	if fresh[0] == "mutated" {
		t.Error("Activities() did not return a defensive copy; mutation leaked")
	}
}

func TestExitReasonIsValid(t *testing.T) {
	tests := []struct {
		reason ExitReason
		want   bool
	}{
		// Empty is valid: no reason given.
		{"", true},
		{ExitReasonCrashed, true},
		{ExitReasonLimitsExceeded, true},
		{ExitReasonPreempted, true},
		{ExitReasonEvicted, true},
		{ExitReasonOOMKilled, true},
		{"oom_killed", true},
		{ExitReasonSignaled, true},
		{"signaled", true},
		// Unrecognised values.
		{"OOMKilled", false},
		{"bogus", false},
		{"Preempted", false},
		{"EVICTED", false},
	}

	for _, tt := range tests {
		t.Run(string(tt.reason), func(t *testing.T) {
			if got := tt.reason.IsValid(); got != tt.want {
				t.Errorf("ExitReason(%q).IsValid() = %v, want %v", tt.reason, got, tt.want)
			}
		})
	}
}

func TestAgentStateAcceptsInput(t *testing.T) {
	tests := []struct {
		phase    Phase
		activity Activity
		want     bool
	}{
		{PhaseRunning, ActivityInitializing, false},
		{PhaseRunning, "", false},
		{PhaseRunning, ActivityWorking, true},
		{PhaseRunning, ActivityThinking, true},
		{PhaseRunning, ActivityExecuting, true},
		{PhaseRunning, ActivityWaitingForInput, true},
		{PhaseRunning, ActivityBlocked, true},
		{PhaseRunning, ActivityIdle, true},
		{PhaseRunning, ActivityCompleted, true},
		{PhaseRunning, ActivityStalled, true},
		{PhaseRunning, ActivityOffline, true},
		{PhaseRunning, Activity("some_future_value"), true},
		{PhaseStarting, "", false},
		{PhaseStarting, ActivityInitializing, false},
		{PhaseStarting, ActivityWorking, false},
		{PhaseCreated, "", false},
		{PhaseProvisioning, "", false},
		{PhaseCloning, "", false},
		{PhaseSuspended, "", false},
		{PhaseStopping, ActivityWorking, false},
		{PhaseStopped, ActivityCrashed, false},
		{PhaseError, "", false},
	}
	for _, tt := range tests {
		t.Run(string(tt.phase)+"/"+string(tt.activity), func(t *testing.T) {
			s := AgentState{Phase: tt.phase, Activity: tt.activity}
			if got := s.AcceptsInput(); got != tt.want {
				t.Errorf("AgentState{%q,%q}.AcceptsInput() = %v, want %v", tt.phase, tt.activity, got, tt.want)
			}
		})
	}
}

func TestInitializingClassification(t *testing.T) {
	a := ActivityInitializing
	if a.IsSticky() || a.IsTerminal() || a.ImpliesRunning() || a.IsPlatformSet() {
		t.Errorf("initializing must be non-sticky, non-terminal, not implying running, not platform-set")
	}
	if err := (AgentState{Phase: PhaseRunning, Activity: a}).Validate(); err != nil {
		t.Errorf("running/initializing should validate: %v", err)
	}
	if err := (AgentState{Phase: PhaseStopped, Activity: a}).Validate(); err == nil {
		t.Error("stopped/initializing should not validate")
	}
}

func TestInitializingDisplay(t *testing.T) {
	// The legacy Status string must stay "running" so older hubs and CLIs
	// keep treating the agent as running.
	if got := (AgentState{Phase: PhaseRunning, Activity: ActivityInitializing}).DisplayStatus(); got != "running" {
		t.Errorf("DisplayStatus() = %q, want running", got)
	}
	if got := ActivityInitializing.DisplayLabel(); got != "starting" {
		t.Errorf("DisplayLabel() = %q, want starting", got)
	}
	if got := ActivityWorking.DisplayLabel(); got != "working" {
		t.Errorf("DisplayLabel() = %q, want working", got)
	}
}

func TestHarnessErrorClassification(t *testing.T) {
	a := ActivityHarnessError
	if !a.IsSticky() || !a.ImpliesRunning() {
		t.Errorf("harness_error must be sticky and imply running")
	}
	if a.IsTerminal() || a.IsPlatformSet() {
		t.Errorf("harness_error must be non-terminal and not platform-set")
	}
	if got := a.DisplayLabel(); got != "harness error" {
		t.Errorf("DisplayLabel() = %q, want %q", got, "harness error")
	}
	running := AgentState{Phase: PhaseRunning, Activity: a}
	if err := running.Validate(); err != nil {
		t.Errorf("running/harness_error should validate: %v", err)
	}
	// The legacy status string is the raw activity, distinct from the
	// "error" phase so subscribers can tell a live harness from a crash.
	if got := running.DisplayStatus(); got != "harness_error" {
		t.Errorf("DisplayStatus() = %q, want harness_error", got)
	}
	if !running.AcceptsInput() {
		t.Error("a harness_error agent is alive at its prompt and accepts input")
	}
	if err := (AgentState{Phase: PhaseStopped, Activity: a}).Validate(); err == nil {
		t.Error("stopped/harness_error should not validate")
	}
	if err := (AgentState{Phase: PhaseSuspended, Activity: a}).Validate(); err != nil {
		t.Errorf("suspended/harness_error should validate as a retained suspend activity: %v", err)
	}
}

func TestQuotaExhaustedClassification(t *testing.T) {
	a := ActivityQuotaExhausted
	if !a.IsSticky() || !a.ImpliesRunning() {
		t.Errorf("quota_exhausted must be sticky and imply running")
	}
	if a.IsTerminal() || a.IsPlatformSet() {
		t.Errorf("quota_exhausted must be non-terminal and not platform-set")
	}
	if got := a.DisplayLabel(); got != "quota exhausted" {
		t.Errorf("DisplayLabel() = %q, want %q", got, "quota exhausted")
	}
	running := AgentState{Phase: PhaseRunning, Activity: a}
	if err := running.Validate(); err != nil {
		t.Errorf("running/quota_exhausted should validate: %v", err)
	}
	if got := running.DisplayStatus(); got != "quota_exhausted" {
		t.Errorf("DisplayStatus() = %q, want quota_exhausted", got)
	}
	if !running.AcceptsInput() {
		t.Error("a quota_exhausted agent is alive at its prompt and accepts input")
	}
	if err := (AgentState{Phase: PhaseStopped, Activity: a}).Validate(); err == nil {
		t.Error("stopped/quota_exhausted should not validate")
	}
	if err := (AgentState{Phase: PhaseSuspended, Activity: a}).Validate(); err != nil {
		t.Errorf("suspended/quota_exhausted should validate as a retained suspend activity: %v", err)
	}
}

func TestReadyTiming(t *testing.T) {
	if ReadySettleSession != 8*time.Second || ReadyDeadline != 90*time.Second {
		t.Errorf("readiness timing changed: settle=%s deadline=%s", ReadySettleSession, ReadyDeadline)
	}
}

func TestExitReasonLabel(t *testing.T) {
	cases := map[ExitReason]string{
		ExitReasonPreempted:        "preempted",
		ExitReasonEvicted:          "evicted",
		ExitReasonOOMKilled:        "out of memory",
		ExitReasonContainerMissing: "container lost",
		ExitReasonCrashed:          "crashed",
		ExitReasonLimitsExceeded:   "limits exceeded",
		ExitReasonSignaled:         "signal",
		"":                         "unknown",
		"something-else":           "unknown",
	}
	for r, want := range cases {
		if got := r.Label(); got != want {
			t.Errorf("ExitReason(%q).Label() = %q, want %q", r, got, want)
		}
	}
}

func TestActivityIsRetainedOnSuspend(t *testing.T) {
	wantRetained := map[Activity]bool{
		ActivityIdle:             true,
		ActivityCompleted:        true,
		ActivityHarnessError:     true,
		ActivityQuotaExhausted:   true,
		ActivityDegenerateOutput: true,
	}
	for _, a := range append(Activities(), Activity("")) {
		want := wantRetained[a]
		if got := a.IsRetainedOnSuspend(); got != want {
			t.Errorf("Activity(%q).IsRetainedOnSuspend() = %v, want %v", a, got, want)
		}
	}
	for _, upper := range []Activity{"IDLE", "COMPLETED", "HARNESS_ERROR", "DEGENERATE_OUTPUT", "Idle", "Completed", "Harness_Error", "Degenerate_Output"} {
		if !upper.IsRetainedOnSuspend() {
			t.Errorf("Activity(%q).IsRetainedOnSuspend() = false, want true", upper)
		}
	}
	for _, nonRetained := range []Activity{"WORKING", "STALLED", "CRASHED"} {
		if nonRetained.IsRetainedOnSuspend() {
			t.Errorf("Activity(%q).IsRetainedOnSuspend() = true, want false", nonRetained)
		}
	}
}

func TestRetainedSuspendActivity(t *testing.T) {
	tests := []struct {
		name        string
		activity    Activity
		stalledFrom Activity
		want        Activity
	}{
		{"completed kept", ActivityCompleted, "", ActivityCompleted},
		{"idle kept", ActivityIdle, "", ActivityIdle},
		{"harness_error kept", ActivityHarnessError, "", ActivityHarnessError},
		{"quota_exhausted kept", ActivityQuotaExhausted, "", ActivityQuotaExhausted},
		{"uppercase COMPLETED normalized", "COMPLETED", "", ActivityCompleted},
		{"uppercase IDLE normalized", "IDLE", "", ActivityIdle},
		{"uppercase HARNESS_ERROR normalized", "HARNESS_ERROR", "", ActivityHarnessError},
		{"uppercase QUOTA_EXHAUSTED normalized", "QUOTA_EXHAUSTED", "", ActivityQuotaExhausted},
		{"working cleared", ActivityWorking, "", ""},
		{"blocked cleared", ActivityBlocked, "", ""},
		{"waiting_for_input cleared", ActivityWaitingForInput, "", ""},
		{"crashed cleared", ActivityCrashed, "", ""},
		{"empty stays empty", "", "", ""},
		{"stalled from completed restores completed", ActivityStalled, ActivityCompleted, ActivityCompleted},
		{"stalled from idle restores idle", ActivityStalled, ActivityIdle, ActivityIdle},
		{"stalled from harness_error restores harness_error", ActivityStalled, ActivityHarnessError, ActivityHarnessError},
		{"stalled from quota_exhausted restores quota_exhausted", ActivityStalled, ActivityQuotaExhausted, ActivityQuotaExhausted},
		{"uppercase STALLED from IDLE restores idle", "STALLED", "IDLE", ActivityIdle},
		{"stalled from working cleared", ActivityStalled, ActivityWorking, ""},
		{"stalled from blocked cleared", ActivityStalled, ActivityBlocked, ""},
		{"stalled with empty stalledFrom cleared", ActivityStalled, "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := RetainedSuspendActivity(tt.activity, tt.stalledFrom); got != tt.want {
				t.Errorf("RetainedSuspendActivity(%q, %q) = %q, want %q", tt.activity, tt.stalledFrom, got, tt.want)
			}
		})
	}
}

func TestActivityIsRetainedOnStop(t *testing.T) {
	for _, a := range append(Activities(), Activity("")) {
		want := a == ActivityCompleted
		if got := a.IsRetainedOnStop(); got != want {
			t.Errorf("Activity(%q).IsRetainedOnStop() = %v, want %v", a, got, want)
		}
	}
	for _, upper := range []Activity{"COMPLETED", "Completed"} {
		if !upper.IsRetainedOnStop() {
			t.Errorf("Activity(%q).IsRetainedOnStop() = false, want true", upper)
		}
	}
}

func TestRetainedStopActivity(t *testing.T) {
	tests := []struct {
		name        string
		activity    Activity
		stalledFrom Activity
		want        Activity
	}{
		{"completed kept", ActivityCompleted, "", ActivityCompleted},
		{"uppercase COMPLETED normalized", "COMPLETED", "", ActivityCompleted},
		{"crashed kept", ActivityCrashed, "", ActivityCrashed},
		{"limits_exceeded kept", ActivityLimitsExceeded, "", ActivityLimitsExceeded},
		{"idle cleared", ActivityIdle, "", ""},
		{"working cleared", ActivityWorking, "", ""},
		{"blocked cleared", ActivityBlocked, "", ""},
		{"harness_error cleared", ActivityHarnessError, "", ""},
		{"quota_exhausted cleared", ActivityQuotaExhausted, "", ""},
		{"empty stays empty", "", "", ""},
		{"stalled from completed restores completed", ActivityStalled, ActivityCompleted, ActivityCompleted},
		{"stalled from working cleared", ActivityStalled, ActivityWorking, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := RetainedStopActivity(tt.activity, tt.stalledFrom); got != tt.want {
				t.Errorf("RetainedStopActivity(%q, %q) = %q, want %q", tt.activity, tt.stalledFrom, got, tt.want)
			}
		})
	}
}

func TestRetainedHaltActivity(t *testing.T) {
	tests := []struct {
		name        string
		activity    Activity
		stalledFrom Activity
		want        Activity
	}{
		{"completed kept", ActivityCompleted, "", ActivityCompleted},
		{"uppercase COMPLETED normalized", "COMPLETED", "", ActivityCompleted},
		{"crashed cleared", ActivityCrashed, "", ""},
		{"limits_exceeded cleared", ActivityLimitsExceeded, "", ""},
		{"idle cleared", ActivityIdle, "", ""},
		{"working cleared", ActivityWorking, "", ""},
		{"blocked cleared", ActivityBlocked, "", ""},
		{"harness_error cleared", ActivityHarnessError, "", ""},
		{"quota_exhausted cleared", ActivityQuotaExhausted, "", ""},
		{"empty stays empty", "", "", ""},
		{"stalled from completed restores completed", ActivityStalled, ActivityCompleted, ActivityCompleted},
		{"stalled from working cleared", ActivityStalled, ActivityWorking, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := RetainedHaltActivity(tt.activity, tt.stalledFrom); got != tt.want {
				t.Errorf("RetainedHaltActivity(%q, %q) = %q, want %q", tt.activity, tt.stalledFrom, got, tt.want)
			}
		})
	}
	if got := (AgentState{Phase: PhaseHalted, Activity: ActivityCompleted}).DisplayStatus(); got != string(PhaseHalted) {
		t.Errorf("DisplayStatus() for halted+completed = %q, want %q", got, PhaseHalted)
	}
}

func TestIsPreHookStartupMessage(t *testing.T) {
	for _, msg := range []string{
		"Agent started",
		"Harness started",
		"Harness readiness not confirmed by deadline; assuming ready",
	} {
		if !IsPreHookStartupMessage(msg) {
			t.Errorf("IsPreHookStartupMessage(%q) = false, want true", msg)
		}
	}
	for _, msg := range []string{
		"",
		"Session started",
		"Harness ready",
		"Processing",
		"Executing: Bash",
		"Ready",
		StalledNoHookActivityHint,
	} {
		if IsPreHookStartupMessage(msg) {
			t.Errorf("IsPreHookStartupMessage(%q) = true, want false", msg)
		}
	}
}
