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

package githubfetch

import (
	"log/slog"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/artifacts/remotefetch"
	"github.com/GoogleCloudPlatform/scion/pkg/scmfetch"
)

// Request describes one HTTP GET made through a Doer.
type Request = scmfetch.Request

// Response is an open streaming HTTP response from a Doer.
type Response = scmfetch.Response

// Doer is the transport seam for Client. Production builds a Doer backed by
// remotefetch.Fetcher; tests inject an httptest-backed Doer without relaxing
// remotefetch's unexported seams.
type Doer = scmfetch.Doer

// RemoteFetchDoer adapts a *remotefetch.Fetcher to Doer.
type RemoteFetchDoer = scmfetch.RemoteFetchDoer

// CloseIdleConnections closes any idle keep-alive connections held by the
// underlying remotefetch.Fetcher. It does not interrupt active requests and
// is a no-op in NetworkVetted mode or before any request has been made.
func (d *RemoteFetchDoer) CloseIdleConnections() {
	if d != nil && d.Fetcher != nil {
		d.Fetcher.CloseIdleConnections()
	}
}

// NewDoer builds a production Doer backed by remotefetch.Fetcher with the
// endpoint's AllowedHosts, the requested network mode, and a redirect cap of 3.
func NewDoer(ep Endpoint, network remotefetch.NetworkMode, maxBytes int64, timeout time.Duration, logger *slog.Logger) Doer {
	return scmfetch.NewDoer(ep.AllowedHosts(), network, maxBytes, timeout, logger)
}
