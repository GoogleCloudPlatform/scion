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

package clireleases

import (
	"context"
	"net/http"
	"strings"
)

// Version and CLI hosting HTTP headers exchanged between CLI and Hub.
const (
	HeaderHubVersion = "X-Scion-Hub-Version"
	HeaderCLIHosting = "X-Scion-CLI-Hosting"
)

// VersionHeadersMiddleware attaches X-Scion-Hub-Version on authenticated API
// responses (/api/*), plus X-Scion-CLI-Hosting: enabled when both the
// hub.cli_releases experiment and CLI hosting config are enabled.
func VersionHeadersMiddleware(
	isAuthenticated func(*http.Request) bool,
	hubVersion func() string,
	isHostingEnabled func(context.Context) bool,
) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasPrefix(r.URL.Path, "/api/") && isAuthenticated != nil && isAuthenticated(r) {
				if hubVersion != nil {
					if v := strings.TrimSpace(hubVersion()); v != "" {
						w.Header().Set(HeaderHubVersion, v)
					}
				}
				if isHostingEnabled != nil && isHostingEnabled(r.Context()) {
					w.Header().Set(HeaderCLIHosting, "enabled")
				}
			}
			next.ServeHTTP(w, r)
		})
	}
}
