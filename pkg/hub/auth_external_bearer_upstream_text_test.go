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
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// External bearer auth answers a tokeninfo answer that fails to decode with
// its fixed 503 text; the upstream value reaches only the server log,
// rendered, in one record.
//
// Must not run in parallel: it swaps the default logger.
func TestExternalBearer_TokenInfoDecodeError_LoggedNotReturned(t *testing.T) {
	body, err := json.Marshal(map[string]string{"expires_in": upstreamMarkerBody})
	if err != nil {
		t.Fatal(err)
	}
	endpoints := newTestEndpoints(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}),
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(body)
		}),
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			t.Error("userinfo must not be called when tokeninfo fails")
		}),
	)
	defer endpoints.close()
	// The config takes slog.Default() as its logger, so capture first.
	logs := captureUpstreamLog(t)
	resolver := NewGoogleIdentityResolver(newFakeUserStore(), newMemExtIDStore(), alwaysAuthorized, nil, slog.Default())
	cfg := newExternalBearerConfig(t, newTestValidator(endpoints), resolver)

	rec, result := doExternalBearerRequest(cfg, "opaque-access-token-decode")

	require.False(t, result.reached, "handler must not be reached")
	require.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), `"upstream_unavailable"`)
	assert.Contains(t, rec.Body.String(), "external identity provider unavailable")
	assert.NotContains(t, rec.Body.String(), upstreamMarker)
	assertLoggedOnceRendered(t, logs, "External bearer: upstream verification unavailable")
	assert.Equal(t, 1, strings.Count(logs.String(), upstreamMarker), "the marker reaches exactly one log record")
}
