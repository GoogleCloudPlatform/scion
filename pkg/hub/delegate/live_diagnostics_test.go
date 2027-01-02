// Copyright 2027 Google LLC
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

//go:build !no_sqlite

package delegate

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/livediag/livediagtest"
)

func TestLiveDiagnostics_SourceViewRecall(t *testing.T) {
	st := newTestDelegateStore(t)
	testerID := uuid.NewString()
	seedUserProjectAgent(t, st, testerID, "alpha", "designer")
	deps := &sourceTestDeps{
		callerAwareDelegateDeps: callerAwareDelegateDeps{
			testDelegateDeps: testDelegateDeps{st: st, experimentOn: true},
			caller:           newTestUser(testerID, "member"),
		},
		voiceModeOn:   true,
		sessionCredOK: true,
	}
	h := NewHandlers(deps)
	_, err := st.GetOrCreatePersonalDelegate(context.Background(), testerID)
	require.NoError(t, err)

	sink := &livediagtest.Sink{}
	flush := livediagtest.Install(t, sink)
	missingID := uuid.NewString()
	get := func() int {
		rec := httptest.NewRecorder()
		h.HandleGetSource(rec, httptest.NewRequest(http.MethodGet, "/api/v1/delegate/sources/"+missingID, nil))
		return rec.Code
	}
	require.Equal(t, http.StatusNotFound, get())
	deps.storeOverride = &faultSourceStore{Store: st, failGetMessage: true}
	require.Equal(t, http.StatusServiceUnavailable, get())
	flush()

	assert.Equal(t, map[string]int64{
		"recall_source_view/original_unavailable": 1,
		"recall_source_view/lookup_failed":        1,
	}, sink.Totals())
	livediagtest.AssertClean(t, sink.Entries(), testerID, missingID, "designer", "alpha")
}
