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
	"encoding/json"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
)

// brokerDispatchOpMessage is the broker_dispatch op for cross-node message
// forwarding (ptone/scion#9944).
const brokerDispatchOpMessage = "message"

// StartDispatchArgs carries the parameters for a cross-node agent start.
// Only fields that the owner's DispatchAgentStart cannot re-derive are
// included. Env/secret resolution is performed by the OWNER via
// DispatchAgentStart (all hub instances share the same store + secret
// backend), so resolved env/secrets are NOT serialized here.
type StartDispatchArgs struct {
	Task   string `json:"task,omitempty"`
	Resume bool   `json:"resume,omitempty"`
	// Async asks the owner to send the start as an asynchronous launch
	// (StartDispatchOptions.Async, ptone/scion#4669). An owner that does
	// not know it runs the start synchronously, and the requester's wait
	// then ends on the agent's phase as before.
	Async bool `json:"async,omitempty"`
	// Kind and PriorPhase are StartDispatchOptions.Kind and PriorPhase for
	// an Async start: the requester wrote starting before deferring, so
	// the owner cannot read the prior phase from the row.
	Kind       string `json:"kind,omitempty"`
	PriorPhase string `json:"priorPhase,omitempty"`
	// PriorStatus is the requester's pre-dispatch snapshot of the agent's
	// last reported activity (ptone/scion#8900). The requester wrote starting
	// before deferring, which clears any retained activity on the row, so the
	// owner cannot re-read it from the store.
	PriorStatus *api.PriorStatus `json:"priorStatus,omitempty"`
	// WakeForMessage is true when the start was triggered by an incoming
	// message waking a suspended agent (StartDispatchOptions.WakeForMessage).
	WakeForMessage bool `json:"wakeForMessage,omitempty"`
	// WakeReadyHoldTTL carries StartDispatchOptions.WakeReadyHoldTTL across
	// cross-node start forwarding (ptone/scion#10921).
	WakeReadyHoldTTL time.Duration `json:"wakeReadyHoldTTL,omitempty"`
}

// RestartDispatchArgs carries parameters for a cross-node agent restart that
// the owner cannot re-derive from the shared store after the requester writes
// starting. Auth tokens and identity vars are still re-resolved on the owner.
type RestartDispatchArgs struct {
	// PriorStatus is the requester's pre-dispatch snapshot of the agent's
	// last reported activity (ptone/scion#8900).
	PriorStatus *api.PriorStatus `json:"priorStatus,omitempty"`
}

// StopDispatchArgs carries the parameters for a queued stop. A stop needs
// nothing beyond what the dispatch row already carries (agentID, projectID),
// except for a stop queued while the broker was offline: IntentAt is then the
// run_intent_at of the stop intent the row was queued for, and the drain
// applies the row only if that intent is still the current one.
//
// RunID is the run the stop was dispatched for (ptone/scion#2550). The
// executing node sends it to the broker in place of the row's current run
// ID, so a queued stop never stops a run started after it was queued. Empty
// (a row queued by an older hub, or an agent with no run ID) stops with the
// row's run ID as before.
type StopDispatchArgs struct {
	IntentAt *time.Time `json:"intentAt,omitempty"`
	// SupersedesClaim is the start claim the agent held when the stop was
	// recorded; the drain releases it once the stop is applied.
	SupersedesClaim string `json:"supersedesClaim,omitempty"`
	RunID           string `json:"runId,omitempty"`
}

// DeleteDispatchArgs carries the parameters for a cross-node agent delete.
// RunID is the run the delete was dispatched for, and PreviousRunIDs are
// the agent's previous runs the delete also names (ptone/scion#3097), both
// from the requesting node's copy of the agent (the delete engine's claim
// snapshot) when the intent is written (ptone/scion#2550). The owning node
// sends exactly these, never its own later read of the row, so an intent
// written for run A never deletes a run B started since. An intent with no
// RunID (written by an older hub, or for an agent with no run ID) uses the
// re-read row's run and, when the intent lists none, its previous runs, as
// before.
// Claim, when non-zero, is the delete engine's deletion claim: the executing
// node sends the delete (the current run's and each previous run's) only
// while that claim is still the row's current, live one (ptone/scion#2906).
//
// Target identifies the agent on its broker, so a claimless intent can
// still be executed after the agent row is gone, as it is after a project
// delete (ptone/scion#3665). An intent without it (written by an older
// hub) needs the row, as before.
//
// NotAfter, set only on a claimless intent, is the deadline its delete
// must reach the broker by, fixed when the intent is written
// (ptone/scion#3674). The executing node drops the intent once it has
// passed, and otherwise sends it, so the broker refuses a late delete with
// 409 stale_dispatch. An engine's intent carries its Claim instead, and the
// executing node computes the deadline from the claim.
type DeleteDispatchArgs struct {
	DeleteFiles    bool                `json:"deleteFiles,omitempty"`
	RemoveBranch   bool                `json:"removeBranch,omitempty"`
	SoftDelete     bool                `json:"softDelete,omitempty"`
	DeletedAt      time.Time           `json:"deletedAt,omitempty"`
	RunID          string              `json:"runId,omitempty"`
	PreviousRunIDs []string            `json:"previousRunIds,omitempty"`
	Claim          int64               `json:"claim,omitempty"`
	Target         *DeleteIntentTarget `json:"target,omitempty"`
	NotAfter       time.Time           `json:"notAfter,omitzero"`
	// PurgeRetained marks the purge job's removal of a soft-deleted
	// agent's retained files (withPurgeRetained, ptone/scion#4744); the
	// executing node sends the delete the same way.
	PurgeRetained bool `json:"purgeRetained,omitempty"`
	// Force marks a forced agent delete (ptone/scion#5597); the executing
	// node sends the delete with force=true to the broker.
	Force bool `json:"force,omitempty"`
	// CaptureHold requests a Tokenomics P6.2 custody hold on cross-node
	// deletes (ptone/scion#9254).
	CaptureHold bool `json:"captureHold,omitempty"`
}

// DeleteIntentTarget is what a delete intent records about its agent so
// it can be executed without the agent row (ptone/scion#3665).
type DeleteIntentTarget struct {
	BrokerID  string `json:"brokerId"`
	ProjectID string `json:"projectId,omitempty"`
	Slug      string `json:"slug"`
	Runtime   string `json:"runtime,omitempty"`
	// Pin is the agent's pinned runtime target when the intent was
	// written, or nil for an unpinned agent (and for an intent written by
	// an older hub). Executed without the row, the target takes this pin,
	// so the dispatcher's placement check compares it with the Runtime
	// Broker row as it is then (ptone/scion#4957).
	Pin *DeleteIntentPin `json:"pin,omitempty"`
}

// DeleteIntentPin is an agent's pinned runtime target as a delete intent
// records it (store.Agent's PinnedRuntime* fields).
type DeleteIntentPin struct {
	RuntimeBrokerID   string `json:"runtimeBrokerId"`
	RuntimeTargetID   string `json:"runtimeTargetId"`
	RuntimeTargetType string `json:"runtimeTargetType"`
}

// CheckPromptDispatchArgs is intentionally empty — the agent slug/ID in the
// dispatch row is sufficient for the owner to run the local check.
type CheckPromptDispatchArgs struct{}

// FinalizeEnvDispatchArgs carries the gathered env vars and any transient
// create-only HomeFiles for cross-node finalize.
type FinalizeEnvDispatchArgs struct {
	Env       map[string]string `json:"env,omitempty"`
	HomeFiles []api.HomeFile    `json:"homeFiles,omitempty"`
}

// CreateWithGatherDispatchArgs carries transient create-only parameters (such
// as HomeFiles) that are not stored on the agent record; the owner rebuilds the
// rest of RemoteCreateAgentRequest from the shared store.
type CreateWithGatherDispatchArgs struct {
	HomeFiles []api.HomeFile `json:"homeFiles,omitempty"`
}

// MessageDispatchArgs carries the full payload for a cross-node message
// dispatch (op "message", ptone/scion#9944). Stored in broker_dispatch.args
// (never in the scion_broker_cmd NOTIFY payload, which stays a tiny
// {broker_id, kind} wakeup signal). Hub-internal fields on StructuredMessage
// (StoredMessageID and AttachmentPlan) are json:"-" on StructuredMessage and
// therefore carried explicitly here so the owning hub preserves Conduit row
// binding and issues fresh attachment capabilities.
type MessageDispatchArgs struct {
	MessageID       string                         `json:"messageId,omitempty"`
	Message         string                         `json:"message"`
	Interrupt       bool                           `json:"interrupt,omitempty"`
	StructuredMsg   *messages.StructuredMessage    `json:"structuredMsg,omitempty"`
	StoredMessageID string                         `json:"storedMessageId,omitempty"`
	AttachmentPlan  []messages.AttachmentPlanEntry `json:"attachmentPlan,omitempty"`
	// TimeoutMS is the bounded relative remaining budget (in milliseconds)
	// computed by the originating hub at enqueue time, already capped by the
	// waiter's rolling window. Optional so mixed-version HA hubs that only
	// populate broker_dispatch.deadline_at remain wire-compatible.
	TimeoutMS int64 `json:"timeoutMs,omitempty"`
}

// RehydratedStructuredMessage returns a copy of a.StructuredMsg with the
// hub-internal json:"-" fields (StoredMessageID, AttachmentPlan) restored, or
// nil when StructuredMsg is nil.
func (a *MessageDispatchArgs) RehydratedStructuredMessage() *messages.StructuredMessage {
	if a == nil || a.StructuredMsg == nil {
		return nil
	}
	cp := *a.StructuredMsg
	cp.StoredMessageID = a.StoredMessageID
	if len(a.AttachmentPlan) > 0 {
		cp.AttachmentPlan = append([]messages.AttachmentPlanEntry(nil), a.AttachmentPlan...)
	}
	return &cp
}

// CheckPromptResult is serialized into broker_dispatch.result by the owner.
type CheckPromptResult struct {
	HasPrompt bool `json:"hasPrompt"`
}

// FinalizeEnvResult is serialized into broker_dispatch.result by the owner.
type FinalizeEnvResult struct {
	Success bool `json:"success"`
	// Launch is set when the owner's send was accepted for asynchronous
	// launch.
	Launch *LaunchAccepted `json:"launch,omitempty"`
	// Warnings are the owner's dispatch warnings, such as the outcome of
	// the compensating delete of a run that landed after a delete won
	// (ptone/scion#3456). The requester adds them to its own collector.
	Warnings []string `json:"warnings,omitempty"`
	// GatheredAsNeededKeys carries the key names (never values) of as_needed
	// env vars and environment secrets admitted by the owner's second pass
	// (ptone/scion#10706), so the requesting node persists them on
	// AppliedConfig.
	GatheredAsNeededKeys map[string]string `json:"gatheredAsNeededKeys,omitempty"`
	// Phase, ContainerStatus, Activity, and RuntimeState carry the broker's
	// synchronous post-dispatch status echo back to the requesting node so
	// PersistSync inside createUnderClaim sees the fresh broker status
	// (ptone/scion#2028 F1).
	Phase           string `json:"phase,omitempty"`
	ContainerStatus string `json:"containerStatus,omitempty"`
	Activity        string `json:"activity,omitempty"`
	RuntimeState    string `json:"runtimeState,omitempty"`
}

// CreateWithGatherResult is serialized into broker_dispatch.result by the owner.
type CreateWithGatherResult struct {
	EnvRequirements *RemoteEnvRequirementsResponse `json:"envRequirements,omitempty"`
	// Launch is set when the owner's send was accepted for asynchronous
	// launch.
	Launch *LaunchAccepted `json:"launch,omitempty"`
	// Warnings are the owner's dispatch warnings (see FinalizeEnvResult).
	Warnings []string `json:"warnings,omitempty"`
	// GatheredAsNeededKeys carries the key names (never values) of as_needed
	// env vars and environment secrets admitted by the owner's create gather
	// (ptone/scion#10706).
	GatheredAsNeededKeys map[string]string `json:"gatheredAsNeededKeys,omitempty"`
	// Phase, ContainerStatus, Activity, and RuntimeState carry the broker's
	// synchronous post-dispatch status echo back to the requesting node
	// (ptone/scion#2028 F1).
	Phase           string `json:"phase,omitempty"`
	ContainerStatus string `json:"containerStatus,omitempty"`
	Activity        string `json:"activity,omitempty"`
	RuntimeState    string `json:"runtimeState,omitempty"`
}

// LifecycleDispatchResult is serialized into broker_dispatch.result by the
// owner of a completed start or restart (ptone/scion#3456). Rows written by
// owners that predate it carry an empty result, which decodes to the zero
// value.
type LifecycleDispatchResult struct {
	// Warnings are the owner's dispatch warnings, such as the outcome of
	// the compensating delete of a run that landed after a delete won.
	Warnings []string `json:"warnings,omitempty"`
	// DeleteWon reports that the broker start landed but a delete won
	// while it was in flight (deleteWonAfterLanding on the owner). The
	// agent never reaches the start's success phase then, so the requester
	// stops waiting for it once the row is done.
	DeleteWon bool `json:"deleteWon,omitempty"`
	// Launch is set when the owner's start was accepted as an
	// asynchronous launch (StartDispatchResult.Launch, ptone/scion#4669).
	// The agent reaches its success phase only when the launch ends, so
	// the requester stops waiting once the row is done with it.
	Launch *LaunchAccepted `json:"launch,omitempty"`
	// ContainerStatus carries the broker's fresh synchronous ContainerStatus
	// echo back to the requesting node (ptone/scion#2028 F1/N4).
	ContainerStatus string `json:"containerStatus,omitempty"`
}

// marshalLifecycleResult returns the result for a completed start or restart
// row: "" when there is nothing to carry, as before.
func marshalLifecycleResult(r LifecycleDispatchResult) string {
	if len(r.Warnings) == 0 && !r.DeleteWon && r.Launch == nil && r.ContainerStatus == "" {
		return ""
	}
	b, err := json.Marshal(r)
	if err != nil {
		return ""
	}
	return string(b)
}

// decodeLifecycleResult decodes a completed start or restart row's result;
// an empty or unreadable result is the zero value.
func decodeLifecycleResult(result string) LifecycleDispatchResult {
	var r LifecycleDispatchResult
	if result != "" {
		_ = json.Unmarshal([]byte(result), &r)
	}
	return r
}

// MarshalDispatchArgs serializes a dispatch args struct to JSON for storage in
// broker_dispatch.args.
func MarshalDispatchArgs(v interface{}) (string, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// UnmarshalStartArgs deserializes start dispatch args from the broker_dispatch row.
func UnmarshalStartArgs(raw string) (*StartDispatchArgs, error) {
	var a StartDispatchArgs
	if err := json.Unmarshal([]byte(raw), &a); err != nil {
		return nil, err
	}
	return &a, nil
}

// UnmarshalMessageArgs deserializes message dispatch args from the broker_dispatch row.
func UnmarshalMessageArgs(raw string) (*MessageDispatchArgs, error) {
	var a MessageDispatchArgs
	if err := json.Unmarshal([]byte(raw), &a); err != nil {
		return nil, err
	}
	return &a, nil
}

// UnmarshalRestartArgs deserializes restart dispatch args from the broker_dispatch row.
func UnmarshalRestartArgs(raw string) (*RestartDispatchArgs, error) {
	var a RestartDispatchArgs
	if err := json.Unmarshal([]byte(raw), &a); err != nil {
		return nil, err
	}
	return &a, nil
}

// UnmarshalStopArgs deserializes stop dispatch args from the broker_dispatch row.
func UnmarshalStopArgs(raw string) (*StopDispatchArgs, error) {
	var a StopDispatchArgs
	if err := json.Unmarshal([]byte(raw), &a); err != nil {
		return nil, err
	}
	return &a, nil
}

// UnmarshalDeleteArgs deserializes delete dispatch args from the broker_dispatch row.
func UnmarshalDeleteArgs(raw string) (*DeleteDispatchArgs, error) {
	var a DeleteDispatchArgs
	if err := json.Unmarshal([]byte(raw), &a); err != nil {
		return nil, err
	}
	return &a, nil
}

// UnmarshalFinalizeEnvArgs deserializes finalize_env dispatch args.
func UnmarshalFinalizeEnvArgs(raw string) (*FinalizeEnvDispatchArgs, error) {
	var a FinalizeEnvDispatchArgs
	if err := json.Unmarshal([]byte(raw), &a); err != nil {
		return nil, err
	}
	return &a, nil
}

// UnmarshalCreateArgs deserializes create dispatch args.
func UnmarshalCreateArgs(raw string) (*CreateWithGatherDispatchArgs, error) {
	var a CreateWithGatherDispatchArgs
	if err := json.Unmarshal([]byte(raw), &a); err != nil {
		return nil, err
	}
	return &a, nil
}
