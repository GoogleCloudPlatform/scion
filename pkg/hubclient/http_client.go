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

import "net/http"

// AuthenticatedHTTPClient returns an *http.Client backed by c's configured
// authentication and transport layers (scoped strictly to the Hub's origin),
// or nil if c is not a concrete hubclient implementation.
func AuthenticatedHTTPClient(c Client) *http.Client {
	impl, ok := c.(*client)
	if !ok || impl == nil || impl.transport == nil {
		return nil
	}
	return impl.transport.AuthenticatedHTTPClient()
}

// BaseURL returns the configured Hub base URL for c, or "" if c is not a
// concrete hubclient implementation.
func BaseURL(c Client) string {
	impl, ok := c.(*client)
	if !ok || impl == nil || impl.transport == nil {
		return ""
	}
	return impl.transport.BaseURL
}
