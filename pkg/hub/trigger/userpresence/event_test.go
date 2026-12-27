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

package userpresence

import (
	"encoding/json"
	"sort"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBuildEvent_OnlineAndOfflineClosedSetSentinel(t *testing.T) {
	ts := time.Date(2026, 12, 24, 22, 0, 0, 0, time.UTC)

	tests := []struct {
		name      string
		edge      string
		seq       int64
		wantType  string
		wantPrev  string
		wantCurr  string
		wantDedup string
	}{
		{
			name:      "online",
			edge:      EdgeOnline,
			seq:       1,
			wantType:  EventTypeOnline,
			wantPrev:  EdgeOffline,
			wantCurr:  EdgeOnline,
			wantDedup: "user_presence:proj-1:user-1:1",
		},
		{
			name:      "offline",
			edge:      EdgeOffline,
			seq:       2,
			wantType:  EventTypeOffline,
			wantPrev:  EdgeOnline,
			wantCurr:  EdgeOffline,
			wantDedup: "user_presence:proj-1:user-1:2",
		},
	}

	wantTopKeys := []string{
		"attributes",
		"dedupKey",
		"occurredAt",
		"projectId",
		"sourceId",
		"sourceKind",
		"subject",
		"type",
	}
	wantAttrKeys := []string{
		"current_state",
		"edge",
		"previous_state",
		"user_id",
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ev, err := BuildEvent(BuildInput{
				ProjectID:  "proj-1",
				UserID:     "user-1",
				Edge:       tc.edge,
				EdgeSeq:    tc.seq,
				OccurredAt: ts,
			})
			require.NoError(t, err)

			assert.Equal(t, "proj-1", ev.ProjectID)
			assert.Equal(t, SourceKind, ev.SourceKind)
			assert.Equal(t, "proj-1", ev.SourceID)
			assert.Equal(t, tc.wantType, ev.Type)
			assert.Equal(t, "user:user-1", ev.Subject)
			assert.Equal(t, tc.wantDedup, ev.DedupKey)
			assert.Equal(t, ts, ev.OccurredAt)

			// Closed-set payload sentinel (SEC-8): exact top-level JSON keys
			// and exact attribute keys only.
			raw, err := json.Marshal(ev)
			require.NoError(t, err)

			var top map[string]any
			require.NoError(t, json.Unmarshal(raw, &top))
			topKeys := make([]string, 0, len(top))
			for k := range top {
				topKeys = append(topKeys, k)
			}
			sort.Strings(topKeys)
			assert.Equal(t, wantTopKeys, topKeys, "BuiltEvent top-level JSON key set must remain closed")

			attrs, ok := top["attributes"].(map[string]any)
			require.True(t, ok)
			attrKeys := make([]string, 0, len(attrs))
			for k := range attrs {
				attrKeys = append(attrKeys, k)
			}
			sort.Strings(attrKeys)
			assert.Equal(t, wantAttrKeys, attrKeys, "BuiltEvent attributes key set must remain closed")

			assert.Equal(t, "user-1", attrs["user_id"])
			assert.Equal(t, tc.wantCurr, attrs["edge"])
			assert.Equal(t, tc.wantPrev, attrs["previous_state"])
			assert.Equal(t, tc.wantCurr, attrs["current_state"])
		})
	}
}

func TestBuildEvent_RejectsInvalidInput(t *testing.T) {
	ts := time.Date(2026, 12, 24, 22, 0, 0, 0, time.UTC)

	_, err := BuildEvent(BuildInput{UserID: "u1", Edge: EdgeOnline, EdgeSeq: 1, OccurredAt: ts})
	require.Error(t, err)

	_, err = BuildEvent(BuildInput{ProjectID: "p1", Edge: EdgeOnline, EdgeSeq: 1, OccurredAt: ts})
	require.Error(t, err)

	_, err = BuildEvent(BuildInput{ProjectID: "p1", UserID: "u1", Edge: EdgeOnline, EdgeSeq: 0, OccurredAt: ts})
	require.Error(t, err)

	_, err = BuildEvent(BuildInput{ProjectID: "p1", UserID: "u1", Edge: "away", EdgeSeq: 1, OccurredAt: ts})
	require.Error(t, err)
}
