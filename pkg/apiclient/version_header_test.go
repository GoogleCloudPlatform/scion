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

package apiclient

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTransport_CLIVersionHeaderAndResponseObserver(t *testing.T) {
	var seenCLIVer atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenCLIVer.Store(r.Header.Get(HeaderCLIVersion))
		w.Header().Set(HeaderHubVersion, "v0.12.5")
		w.Header().Set(HeaderCLIHosting, "enabled")
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	var observedHubVer atomic.Value
	var observedHosting atomic.Value
	tr := NewTransport(
		srv.URL,
		WithHTTPClient(srv.Client()),
		WithCLIVersion("v0.12.0"),
		WithResponseObserver(func(resp *http.Response) {
			observedHubVer.Store(resp.Header.Get(HeaderHubVersion))
			observedHosting.Store(resp.Header.Get(HeaderCLIHosting))
		}),
	)

	resp, err := tr.Get(context.Background(), "/api/v1/health", nil)
	require.NoError(t, err)
	_ = resp.Body.Close()

	assert.Equal(t, "v0.12.0", seenCLIVer.Load())
	assert.Equal(t, "v0.12.5", observedHubVer.Load())
	assert.Equal(t, "enabled", observedHosting.Load())

	// Also verify AuthenticatedHTTPClient sends X-Scion-CLI-Version to hub origin.
	seenCLIVer.Store("")
	authClient := tr.AuthenticatedHTTPClient()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL+"/api/v1/cli-releases/manifest", nil)
	require.NoError(t, err)
	resp2, err := authClient.Do(req)
	require.NoError(t, err)
	_ = resp2.Body.Close()
	assert.Equal(t, "v0.12.0", seenCLIVer.Load())
}
