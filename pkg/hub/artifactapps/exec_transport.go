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

package artifactapps

import (
	"context"
	"time"
)

// AppExecTriggerContextVersion is the schema version of SCION_TRIGGER_CONTEXT
// delivered to deterministic artifact app exec handlers (ptone/scion#12474).
const AppExecTriggerContextVersion = 1

// AppExecTriggerContextKind is the fixed kind field of SCION_TRIGGER_CONTEXT
// for deterministic artifact app exec handlers.
const AppExecTriggerContextKind = "artifact_app_request"

// AppExecTriggerContext is the strictly reference-only JSON payload placed
// into SCION_TRIGGER_CONTEXT for deterministic app action handlers. It carries
// zero viewer input bytes, zero viewer ID, zero lease ID, and zero secrets.
type AppExecTriggerContext struct {
	V          int    `json:"v"`
	Kind       string `json:"kind"`
	ArtifactID string `json:"artifact_id"`
	RequestID  string `json:"request_id"`
	Action     string `json:"action"`
	Seq        int    `json:"seq"`
	Deadline   string `json:"deadline"`
}

// AppExecDispatch carries the parameters for starting one deterministic
// artifact app handler run via Conduit exec-start.
type AppExecDispatch struct {
	ProjectID      string
	AgentID        string
	RunID          string
	ArtifactID     string
	RequestID      string
	DeliveryID     string
	Action         string
	Seq            int
	Deadline       time.Time
	NotAfterUnixMS int64
	Argv           []string
	ArgvDigest     string
	Workdir        string
	TimeoutS       int
}

// AppExecOutcomeKind classifies the result of StartExec.
type AppExecOutcomeKind string

const (
	// AppExecStarted means sciontool accepted or replayed exec-start
	// (202 running / 200 replayed). The request transitions to sent.
	AppExecStarted AppExecOutcomeKind = "started"
	// AppExecAmbiguous means a post-send timeout or transport drop where
	// sciontool may have started the handler. The request still transitions
	// to sent so RecoverExpiredAppLeases never blindly re-execs it;
	// PollExecStatus resolves its fate.
	AppExecAmbiguous AppExecOutcomeKind = "ambiguous"
	// AppExecDeferred means a proven pre-send deferral (409 busy, active
	// hold, missing session, or missing exec route/feature). No attempt is
	// charged and the request returns to queued with backoff.
	AppExecDeferred AppExecOutcomeKind = "deferred"
	// AppExecPermanentFailure means a non-retryable refusal (stopped agent,
	// shell agent, experiment disabled, expired_before_start, or bad request).
	AppExecPermanentFailure AppExecOutcomeKind = "permanent_failure"
)

// AppExecOutcome is the typed reply returned by AppExecTransport.StartExec.
type AppExecOutcome struct {
	Kind       AppExecOutcomeKind
	RetryAfter time.Duration
	ErrorCode  string
}

// AppExecStatusResult is the typed reply returned by AppExecTransport.PollExecStatus.
type AppExecStatusResult struct {
	Running    bool
	Finished   bool
	Unknown    bool
	Outcome    string
	ExitCode   *int
	DurationMS int64
}

// AppExecTransport is the Hub Conduit exec seam used by Dispatcher for
// deterministic app action handlers without importing pkg/hub.
type AppExecTransport interface {
	// ResolveExecTarget checks whether the owning agent is running, non-shell,
	// and has a live Conduit session advertising RouteExecStart,
	// RouteExecStatus, FeatureExecContextV1, and FeatureExecWorkdir.
	ResolveExecTarget(ctx context.Context, projectID, agentID string) (TargetPlacement, error)

	// StartExec runs PrepareAppDispatch + PrepareMarkedDispatch parity checks
	// and invokes Server.StartAgentExecRun(execOwnerArtifactApp).
	StartExec(ctx context.Context, req AppExecDispatch) (AppExecOutcome, error)

	// PollExecStatus invokes Server.AgentExecRunStatus(agentID, launchID, deliveryID, "")
	// (allowed even when hub.artifacts_apps is disabled, matching AC18).
	PollExecStatus(ctx context.Context, agentID, launchID, deliveryID string) (AppExecStatusResult, error)
}
