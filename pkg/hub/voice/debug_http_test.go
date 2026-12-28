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
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

type debugHTTPDeps struct{ st *DebugCaptureStore }

func (d debugHTTPDeps) DebugTranscriptGateEnabled() bool      { return true }
func (d debugHTTPDeps) DebugCaptureStore() *DebugCaptureStore { return d.st }
func (d debugHTTPDeps) CheckOrigin(*http.Request) bool        { return true }
func (d debugHTTPDeps) AdmitUserRequest(*http.Request) AdmitResult {
	return AdmitResult{Status: http.StatusOK, Snapshot: AuthSnapshot{UserID: "alice"}}
}

func TestDebugHTTP_OptionalBodyOnStartAndStop(t *testing.T) {
	st, _ := newTestDebugStore(DebugCaptureConfig{})
	h := NewDebugTranscriptHandler(debugHTTPDeps{st})
	do := func(fn http.HandlerFunc, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "/x", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		fn(w, r)
		return w
	}
	// An empty body is the same as {}.
	assert.Equal(t, http.StatusOK, do(h.HandleStart, "").Code)
	assert.True(t, st.Status("alice").Active)
	assert.Equal(t, http.StatusOK, do(h.HandleStop, "").Code)
	assert.False(t, st.Status("alice").Active)
	assert.Equal(t, http.StatusOK, do(h.HandleStart, "{}").Code)
	assert.Equal(t, http.StatusOK, do(h.HandleStop, " {} \n").Code)
	// Unknown fields, non-objects and trailing data are still rejected.
	for _, bad := range []string{`{"x":1}`, `[]`, `{} {}`, `nope`} {
		assert.Equal(t, http.StatusBadRequest, do(h.HandleStart, bad).Code, bad)
	}
}
