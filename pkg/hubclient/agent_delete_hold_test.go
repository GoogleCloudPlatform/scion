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

package hubclient

import (
	"context"
	"testing"
	"time"
)

type heldStubAgentService struct {
	AgentService
	polls int
	agent *Agent
}

func (s *heldStubAgentService) Get(_ context.Context, _ string) (*Agent, error) {
	s.polls++
	return s.agent, nil
}

// TestWaitForAgentDeletion_HeldReturnsImmediately verifies P6.2 O4: a held
// delete is a terminal wait outcome and does not hang for DefaultDeletionPollTimeout.
func TestWaitForAgentDeletion_HeldReturnsImmediately(t *testing.T) {
	svc := &heldStubAgentService{
		agent: &Agent{
			ID: "ag-held",
			Deletion: &DeletionInfo{
				State: DeletionStateHeld,
				Code:  DeletionCodeCapturePending,
				Error: "awaiting trajectory capture harvest (1024 B trajectory pending, hub_unavailable)",
			},
		},
	}

	res := WaitForAgentDeletion(context.Background(), svc, "ag-held", DeletionWaitOptions{
		Interval: 2 * time.Second,
		Timeout:  180 * time.Second,
		After: func(time.Duration) <-chan time.Time {
			t.Fatalf("WaitForAgentDeletion must not sleep/poll again after seeing held")
			return nil
		},
	})

	if res.Outcome != DeletionHeld {
		t.Fatalf("Outcome = %v, want DeletionHeld", res.Outcome)
	}
	if res.Polls != 1 {
		t.Fatalf("Polls = %d, want 1", res.Polls)
	}
	if res.Deletion == nil || res.Deletion.Code != DeletionCodeCapturePending {
		t.Fatalf("unexpected Deletion: %+v", res.Deletion)
	}
}
