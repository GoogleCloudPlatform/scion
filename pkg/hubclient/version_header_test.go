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
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/version"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHubClient_SendsCLIVersionAndObservesHeaders(t *testing.T) {
	var seenCLIVer atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenCLIVer.Store(r.Header.Get(apiclient.HeaderCLIVersion))
		w.Header().Set(apiclient.HeaderHubVersion, "v0.12.9")
		w.Header().Set(apiclient.HeaderCLIHosting, "enabled")
		_ = json.NewEncoder(w).Encode(HealthResponse{Status: "ok"})
	}))
	defer srv.Close()

	var observedHub atomic.Value
	c, err := New(srv.URL,
		WithHTTPClient(srv.Client()),
		WithResponseObserver(func(resp *http.Response) {
			observedHub.Store(resp.Header.Get(apiclient.HeaderHubVersion))
		}),
	)
	require.NoError(t, err)

	_, err = c.Health(context.Background())
	require.NoError(t, err)

	assert.Equal(t, version.Short(), seenCLIVer.Load())
	assert.Equal(t, "v0.12.9", observedHub.Load())
	assert.Equal(t, srv.URL, BaseURL(c))
	assert.NotNil(t, AuthenticatedHTTPClient(c))
}
