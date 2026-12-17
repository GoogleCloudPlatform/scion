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
	"context"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
)

// Long-lived streams re-check the credential that opened them.
//
// A stream authorized once at open keeps running after the request's
// authorization was decided. A stream that admits user access tokens
// re-checks the request's credential on a fixed interval and ends when the
// check fails, so a token that is revoked, expires, belongs to a suspended
// user or loses the permission stops receiving data within one
// interval. The diagnostics log stream re-checks every credential
// (streamCredentialStillAuthorized); the agent and project streams and
// PTY sessions re-check only a user access token
// (streamTokenStillAuthorized), so a session keeps its stream.

// streamCredentialRecheckInterval is how often a long-lived stream
// re-checks its credential. Tests shorten it.
var streamCredentialRecheckInterval = 15 * time.Second

// streamCredentialEndedEvent is the SSE event a stream writes before it
// ends because its credential stops authorizing it. It is the same for
// every cause.
const streamCredentialEndedEvent = "event: error\ndata: {\"message\":\"stream ended: the credential does not authorize this stream\"}\n\n"

// streamCredentialStatus is the outcome of re-checking a stream's credential.
type streamCredentialStatus int

const (
	// streamCredentialOK: the credential still validates and still authorizes
	// the stream's permission on the resource.
	streamCredentialOK streamCredentialStatus = iota
	// streamCredentialInvalid: the credential no longer validates (revoked,
	// expired, suspended user, missing/non-user identity, or unavailable store).
	streamCredentialInvalid
	// streamCredentialForbidden: the credential still validates, but the
	// principal no longer holds the required permission on the resource.
	streamCredentialForbidden
)

// checkStreamCredential evaluates whether the credential of the stream
// request in ctx still validates and still authorizes permission on resource.
// The request is built as the route guard evaluated it: the credential
// recorded on the request (AuthzRequestFromContext), with the identity's
// credential only when none is recorded.
func checkStreamCredential(s *Server, ctx context.Context, resource Resource, action Action, permission string) streamCredentialStatus {
	if s.authzService == nil || s.store == nil {
		return streamCredentialInvalid
	}
	user, ok := GetIdentityFromContext(ctx).(UserIdentity)
	if !ok || isNilIdentity(user) {
		return streamCredentialInvalid
	}
	if !s.bearerStillValid(ctx) {
		return streamCredentialInvalid
	}
	req := AuthzRequestFromContext(ctx, resource, action)
	req.Permission = permission
	if !s.authzService.Decide(ctx, req).Allowed {
		return streamCredentialForbidden
	}
	return streamCredentialOK
}

// streamCredentialStillAuthorized reports whether the credential of the
// stream request in ctx still authorizes the stream. A missing identity,
// a non-user identity, a failed token check, or a denied authorization
// decision fails the check.
func (s *Server) streamCredentialStillAuthorized(ctx context.Context, resource Resource, action Action, permission string) bool {
	return checkStreamCredential(s, ctx, resource, action, permission) == streamCredentialOK
}

// requestCredentialIsRecheckedBearer reports whether the credential of the
// request in ctx is a revocable bearer token subject to periodic live re-check
// on long-lived streams (a user access token or an MCP OAuth 2.1 access token).
func requestCredentialIsRecheckedBearer(ctx context.Context) bool {
	credential := GetCredentialContextFromContext(ctx)
	if credential.Kind == "" {
		credential = credentialContextForIdentity(GetIdentityFromContext(ctx))
	}
	return credential.Kind == CredentialKindUAT || credential.Kind == CredentialKindOAuth
}

// oauthBearerStillValid reports whether the MCP OAuth 2.1 access token
// identified by tokenID still validates for user: both hub.mcp_server and
// hub.mcp_oauth must be enabled, the access token and its parent grant must
// exist, belong to user, and remain unrevoked and unexpired with a valid
// boundary, and the user must remain an active, non-reserved human account.
func oauthBearerStillValid(s *Server, ctx context.Context, user UserIdentity, tokenID string) bool {
	if !s.experimentEnabled(experiments.MCPServer) || !s.experimentEnabled(experiments.MCPOAuth) {
		return false
	}
	tok, err := s.store.GetMCPOAuthAccessToken(ctx, tokenID)
	if err != nil || tok == nil || tok.Revoked || tok.UserID != user.ID() {
		return false
	}
	if time.Until(tok.ExpiresAt) <= 0 {
		return false
	}
	if tok.ValidateBoundary() != nil {
		return false
	}
	grant, err := s.store.GetMCPOAuthGrant(ctx, tok.GrantID)
	if err != nil || grant == nil || grant.Revoked || grant.UserID != user.ID() {
		return false
	}
	u, err := checkUserAccount(ctx, s.store, PrincipalContext{Kind: PrincipalKindUser, ID: tok.UserID})
	if err != nil || !u.IsHumanKind() {
		return false
	}
	if s.authConfig.isTransportIdentity(u.Email) || isReservedTestIdentityEmail(u.Email) {
		return false
	}
	return true
}

// streamTokenStillAuthorized is the re-check of a stream that ends only
// for a revocable bearer token (UAT or MCP OAuth access token): a request
// whose credential is a UAT or OAuth access token must pass
// streamCredentialStillAuthorized; any other credential passes, so sessions,
// dev and agent credentials keep their stream.
func (s *Server) streamTokenStillAuthorized(ctx context.Context, resource Resource, action Action, permission string) bool {
	if !requestCredentialIsRecheckedBearer(ctx) {
		return true
	}
	return s.streamCredentialStillAuthorized(ctx, resource, action, permission)
}

// streamTokenRecheck returns the channel a stream selects on to re-check a
// revocable bearer token credential every streamCredentialRecheckInterval, and
// the function that stops it. For any other credential the channel is nil
// and never fires.
func streamTokenRecheck(ctx context.Context) (<-chan time.Time, func()) {
	if !requestCredentialIsRecheckedBearer(ctx) {
		return nil, func() {}
	}
	t := time.NewTicker(streamCredentialRecheckInterval)
	return t.C, t.Stop
}

// endStreamForCredential writes streamCredentialEndedEvent unless the
// request is already cancelled. A re-check on a cancelled request can fail;
// such a stream ends without the event.
func endStreamForCredential(ctx context.Context, w io.Writer, flusher http.Flusher) {
	if ctx.Err() != nil {
		return
	}
	_, _ = fmt.Fprint(w, streamCredentialEndedEvent)
	flusher.Flush()
}
