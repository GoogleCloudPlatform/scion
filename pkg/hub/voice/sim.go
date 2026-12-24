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

package voice

import (
	"context"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
)

const (
	// DefaultSimAgentID is the deterministic simulator agent ID used for
	// zero-API-key Phase 1 voice round trips.
	DefaultSimAgentID = "sim-agent"
	// DefaultSimProject is the deterministic simulator project name.
	DefaultSimProject = "sim-project"
	// DefaultSimPrompt is the non-sensitive synthetic prompt passed to the
	// deterministic simulator on input.start so zero user audio or transcripts
	// are ever retained or logged.
	DefaultSimPrompt = "sim:roundtrip"
)

// simContinuityDispatcher keeps the deterministic offline SimDispatcher for
// local simulator dispatches while delegating unknown request_id reconciliation
// to the real durable delegateDispatcher so two-process HA reconnects in
// simulator mode reconcile persisted messages rows truthfully.
type simContinuityDispatcher struct {
	*voiceproto.SimDispatcher
	reconciler voiceproto.Dispatcher
}

func (d *simContinuityDispatcher) Reconcile(ctx context.Context, requestID string) (voiceproto.DispatchReceipt, error) {
	if rec, err := d.SimDispatcher.Reconcile(ctx, requestID); err == nil {
		return rec, nil
	}
	if d.reconciler != nil {
		return d.reconciler.Reconcile(ctx, requestID)
	}
	return d.SimDispatcher.Reconcile(ctx, requestID)
}

func (d *simContinuityDispatcher) EnsureCommittedIntent(ctx context.Context, requestID, utteranceID string) error {
	if ic, ok := d.reconciler.(voiceproto.IntentCommitter); ok {
		return ic.EnsureCommittedIntent(ctx, requestID, utteranceID)
	}
	return nil
}

func (d *simContinuityDispatcher) SettleAbortedIntent(ctx context.Context, requestID, reason string) {
	if ic, ok := d.reconciler.(voiceproto.IntentCommitter); ok {
		ic.SettleAbortedIntent(ctx, requestID, reason)
	}
}

// NewDefaultSimSession constructs a deterministic, zero-network, zero-API-key
// voiceproto.Session seeded with DefaultSimAgentID in DefaultSimProject.
func NewDefaultSimSession(sessionID string, cfg voiceproto.SessionConfig) *voiceproto.Session {
	return newSimSessionWithReconciler(sessionID, cfg, nil)
}

func newSimSessionWithReconciler(sessionID string, cfg voiceproto.SessionConfig, reconciler voiceproto.Dispatcher) *voiceproto.Session {
	cfg.SessionID = sessionID
	simDisp := voiceproto.NewSimDispatcher([]voiceproto.DirectoryAgent{
		{
			AgentID:     DefaultSimAgentID,
			Project:     DefaultSimProject,
			DisplayName: DefaultSimAgentID,
			Role:        "simulator",
			Allowed:     true,
		},
	})
	var disp voiceproto.Dispatcher = simDisp
	if reconciler != nil {
		disp = &simContinuityDispatcher{
			SimDispatcher: simDisp,
			reconciler:    reconciler,
		}
	}
	prov := voiceproto.NewSimProvider()
	prov.RegisterUtteranceRoute(DefaultSimPrompt, voiceproto.ProviderToolCall{
		TargetHint:  DefaultSimAgentID,
		ProjectHint: DefaultSimProject,
		Body:        DefaultSimPrompt,
	})
	return voiceproto.NewSession(prov, disp, cfg)
}
