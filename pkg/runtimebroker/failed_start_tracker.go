// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package runtimebroker

import "sync"

// failedStartTracker records an actual failed runtime launch in broker
// memory. The local agent directory can live in a writable workspace, so
// its display-only host state cannot provide this evidence. On a broker
// restart the Hub's launch reports, journal recovery and deadlines settle
// failed launches as usual.
type failedStartTracker struct {
	mu       sync.Mutex
	attempts map[failedStartIdentity]*failedStartAttempt
}

type failedStartIdentity struct {
	projectID string
	agentID   string
}

type failedStartAttempt struct {
	runID  string
	failed bool
}

// trackDispatch binds the runtime launch callback to the Hub's dispatch
// identity and expected run. Only the current attempt may finish its record.
func (t *failedStartTracker) trackDispatch(projectID, agentID, expectedRunID string) func(string) func(bool) {
	if projectID == "" || agentID == "" || expectedRunID == "" {
		return nil
	}
	return func(runID string) func(bool) {
		if runID != expectedRunID {
			return nil
		}
		key := failedStartIdentity{projectID: projectID, agentID: agentID}
		attempt := &failedStartAttempt{runID: runID}
		t.mu.Lock()
		if t.attempts == nil {
			t.attempts = make(map[failedStartIdentity]*failedStartAttempt)
		}
		t.attempts[key] = attempt
		t.mu.Unlock()
		return func(failed bool) {
			t.mu.Lock()
			defer t.mu.Unlock()
			if t.attempts[key] != attempt {
				return
			}
			if failed {
				attempt.failed = true
			} else {
				delete(t.attempts, key)
			}
		}
	}
}

func (t *failedStartTracker) confirmed(projectID, agentID, runID string) bool {
	if t == nil || projectID == "" || agentID == "" || runID == "" {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	attempt := t.attempts[failedStartIdentity{projectID: projectID, agentID: agentID}]
	return attempt != nil && attempt.runID == runID && attempt.failed
}
