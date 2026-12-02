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

package authctx

import "context"

// SCIMTokenInfo carries the authenticated SCIM 2.0 provisioning bearer token
// metadata attached by UnifiedAuthMiddleware Step 0.5. It carries no raw
// bearer secret or key hash.
type SCIMTokenInfo struct {
	ID     string
	Name   string
	Prefix string
}

type scimTokenKey struct{}

// WithSCIMToken returns a copy of ctx carrying info as the authenticated SCIM
// provisioning bearer token for the request.
func WithSCIMToken(ctx context.Context, info SCIMTokenInfo) context.Context {
	return context.WithValue(ctx, scimTokenKey{}, info)
}

// SCIMToken returns the authenticated SCIM bearer token metadata recorded on
// ctx. ok is false when the request was not authenticated by a SCIM token.
func SCIMToken(ctx context.Context) (SCIMTokenInfo, bool) {
	if ctx == nil {
		return SCIMTokenInfo{}, false
	}
	info, ok := ctx.Value(scimTokenKey{}).(SCIMTokenInfo)
	if !ok || info.ID == "" {
		return SCIMTokenInfo{}, false
	}
	return info, true
}
