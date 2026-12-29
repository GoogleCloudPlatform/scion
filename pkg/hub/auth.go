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
	"errors"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/authctx"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/desktops"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	hubvoice "github.com/GoogleCloudPlatform/scion/pkg/hub/voice"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/util/logging"
)

// AuthConfig holds authentication configuration.
type AuthConfig struct {
	// Mode is the authentication mode: "production", "development", "testing"
	Mode string
	// DevAuthEnabled enables development token authentication
	DevAuthEnabled bool
	// DevAuthToken is the valid development token
	DevAuthToken string
	// DevUserCfg holds identity overrides for the development user
	DevUserCfg DevUserConfig
	// DevUser, when set, is the live development identity (see
	// devUserSource); it takes precedence over DevUserCfg so an identity
	// change is picked up by the next request. Nil uses DevUserCfg as is.
	DevUser *devUserSource
	// AgentTokenSvc handles agent JWT validation
	AgentTokenSvc *AgentTokenService
	// UserTokenSvc handles user JWT validation
	UserTokenSvc *UserTokenService
	// UATSvc handles user access token validation
	UATSvc *UserAccessTokenService
	// BrokerAuthSvc is the broker HMAC authentication service.
	//
	// UnifiedAuthMiddleware does not validate broker signatures itself:
	// BrokerAuthMiddleware, which runs later in the chain, does. This field tells
	// UnifiedAuthMiddleware whether that downstream validator is actually
	// installed and active (it is only installed when the service is non-nil, see
	// Server.applyMiddleware, and it no-ops when the service is disabled).
	//
	// When it is not, a request carrying X-Scion-Broker-ID must be rejected rather
	// than passed through, because nothing further down the chain will ever
	// establish an identity for it. See issue #591.
	BrokerAuthSvc *BrokerAuthService
	// ProxyAuthenticator is the configured proxy authenticator (for proxy auth mode).
	ProxyAuthenticator ProxyAuthenticator
	// ProxyUserProvisioner is a function that provisions a user from a verified
	// proxy identity. It runs provisionUser and returns the stored user.
	// Required when ProxyAuthenticator is set.
	ProxyUserProvisioner func(ctx context.Context, info *ProxyUserInfo) (UserIdentity, error)
	// AuthMode is the configured human auth mode (server.auth.mode), copied
	// from ServerConfig.AuthMode. It is informational here: the auth
	// middleware does not read it. Proxy authentication is driven by
	// ProxyAuthenticator, and dev auth by DevAuthToken.
	AuthMode string
	// FederationAuth points to the server's atomic.Pointer for the
	// FederationAuthenticator. nil when federation was never configured.
	// The middleware loads from this pointer on each request to see
	// hot-reloaded authenticators.
	FederationAuth *atomic.Pointer[FederationAuthenticator]
	// GoogleValidator verifies Google ID tokens / access tokens for the
	// external-bearer path (auth_external_bearer.go). nil disables that path
	// even when FederationAuth trusts accounts.google.com.
	GoogleValidator GoogleCredentialValidator
	// GoogleResolver resolves a validated Google identity to a Hub user for
	// the external-bearer path, sharing decisions with GEExchangeService.
	GoogleResolver *GoogleIdentityResolver
	// ExternalBearerLimiter rate-limits the external-bearer path per client
	// IP, consulted only on a Google-credential-cache miss. nil disables
	// rate limiting for that path (see authenticateExternalBearer).
	ExternalBearerLimiter *externalBearerRateLimiter
	// ExternalBearerMetrics records the outcome of every external-bearer
	// authentication attempt (the external_bearer counter; see
	// external_bearer_metrics.go for the closed label set and the real
	// exported metric names). UnifiedAuthMiddleware captures a copy of this
	// cfg each time applyMiddleware runs (Start(), Handler()).
	// cmd/server_foreground.go calls SetExternalBearerMetrics before either,
	// so a plain field would work today; the *atomic.Pointer (the
	// FederationAuth shape above) makes a setter call after the handler is
	// already built still take effect, race-free, so correctness does not
	// depend on that ordering. A nil pointer, or one currently holding a nil
	// interface, disables recording; it never changes the external-bearer
	// path's authentication outcome.
	ExternalBearerMetrics *atomic.Pointer[ExternalBearerMetricsRecorder]
	// CredentialStore handles agent credential validation (Phase 1H).
	// When non-nil, agent tokens are validated against persistent credential state.
	CredentialStore store.AgentCredentialStore
	// HoldStore enables the per-request agent hold check (ptone/scion#3433):
	// a token whose agent has an active hold is refused exactly like a
	// revoked credential, whether or not the token has a credential row.
	HoldStore store.AgentHoldStore
	// UserStore enables per-request user-status checks (e.g. suspension
	// enforcement) for self-contained credentials like JWTs that do not
	// themselves hit the database.
	UserStore store.UserStore
	// AccessConstraintsEnabled, when non-nil, reports whether the
	// hub.access_constraints experiment is enabled. When it returns false,
	// auth failures on the constraint audit route normalize to NotFound("route")
	// so refused credentials and valid credentials hitting requireExperiment
	// receive identical 404 responses.
	AccessConstraintsEnabled func() bool
	// Debug enables verbose logging
	Debug bool
	// Logger is the subsystem logger for auth middleware (defaults to slog.Default())
	Logger *slog.Logger
	// PlatformAuthSA is the hub's configured platform/transport auth service
	// account email. UnifiedAuthMiddleware's tokenTypeUser and tokenTypeUAT
	// arms use it to reject an otherwise-valid user JWT or PAT issued for
	// that identity — see isReservedPlatformIdentity's invariant comment.
	// Wired from the same server-config value as Server.platformAuthSA (see
	// server.go's New) so the two cannot diverge. Empty when no transport
	// service account is configured, which leaves the check inert.
	PlatformAuthSA string
	// AgentRunScope checks the run an agent token was issued for. Nil when
	// server.auth.agent_run_scope is off: the check is then not run.
	AgentRunScope *agentRunScopeChecker
	// TestIdentitiesEnabled mirrors --test-mode (member or above). The JWT arm's
	// per-request user-row block refuses every test-fixture row while it is
	// false, and an expired one while it is true (testFixtureRejection).
	// When it is true a UserStore is required: without one the row block
	// would not run, so the JWT arm fails closed instead.
	TestIdentitiesEnabled bool
	// Now is the clock for the test-fixture expiry check. Nil means
	// time.Now.
	Now func() time.Time
	// DriverPrincipals is the hub's auth.proxy.driverPrincipals set
	// (ptone/scion#4240, phase WS2). A verified proxy assertion for a
	// driver principal is refused at Step 3a with 403 before any user is
	// provisioned (a Google identity for one is refused by
	// GoogleIdentityResolver.Resolve, on the external-bearer path and the
	// GE exchange alike): a driver principal is a transport for test
	// identity web sessions, never a user.
	DriverPrincipals driverPrincipalSet
	// KindForPrincipal reads a user principal's stored kind
	// (Server.kindForPrincipal). The JWT arm's row block uses it for the
	// admin-kind checks (testAdminRejection). Nil reads the kind from the
	// row the block loaded, through the same classification.
	KindForPrincipal func(ctx context.Context, userID string) (principalKind, error)
	// TestAdminTierEnabled reports whether an admin test identity kind is
	// enabled (the immutable startup gate). Nil means every admin kind is
	// off, so the row block refuses every admin-kind row.
	TestAdminTierEnabled func(kind string) bool
	// DelegatedAgentAuth authenticates an agent delegated credential
	// (Authorization: Bearer scion_adt_...) and returns its request state
	// (the delegated identity and the rows loaded for it). It returns
	// errDelegatedCredentialUnavailable when the credential's status could
	// not be determined and any other error to refuse the credential. Nil
	// refuses every delegated credential.
	DelegatedAgentAuth func(ctx context.Context, token string) (*DelegatedRequestState, error)
	// ResolveFederatedVisitor maps a verified federated identity (person user
	// or registered workload) to the VisitorIdentity of its linked active
	// federated account (Server.resolveFederatedVisitor). It returns (nil, nil)
	// to keep the verified identity, which it does for every identity that is
	// not a linked active account and whenever the federation.project_visitors
	// experiment is off. errFederatedVisitorRefused (a suspended account, or a
	// workload account presented by a user-type token) and
	// errFederatedVisitorIssuerNotAccepted (an issuer the hub no longer accepts
	// visitors from) answer 403; any other error answers 503. Nil keeps every
	// verified identity.
	ResolveFederatedVisitor func(ctx context.Context, identity FederatedIdentity) (*VisitorIdentity, error)
	// FederationHubUserTokensEnabled reports, on each request, whether
	// user access credentials from hub issuers may be accepted at all
	// (Server.federationHubUserTokensEnabled: the
	// federation.project_visitors experiment). The issuer's
	// accept_user_tokens must also be set. Nil refuses every such
	// credential; agent tokens are unaffected.
	FederationHubUserTokensEnabled func() bool
	// WorkloadIssuer is the workload-bound issuer delegation arm's startup
	// state (test_identity_workload_issuer.go). Nil when no workload issuer
	// is configured: a request that names a delegation is then refused.
	// The arm accepts a request only while TestIdentitiesEnabled is true.
	WorkloadIssuer *workloadIssuerAuthenticator
	// RecordPortProxyNoCredentials counts one plain-text no-credentials
	// 401 on a port proxy route (Server.recordPortProxyNoCredentials).
	// Nil counts nothing.
	RecordPortProxyNoCredentials func()
	// ResolvedBranding returns the current Hub branding snapshot for
	// unauthenticated plain-text port proxy errors. Nil falls back to defaults.
	ResolvedBranding func() *config.ResolvedBranding
	// SCIMAuth configures UnifiedAuthMiddleware Step 0 for /scim/v2/*
	// routes (GoogleCloudPlatform/scion#6159). Nil causes /scim/v2/* requests
	// to fail closed with RFC 7644 404 without falling through to other arms.
	SCIMAuth *SCIMAuthConfig
	// MCPOAuthValidate validates opaque MCP OAuth 2.1 access tokens (scion_oat_*).
	// Nil fails closed with 401.
	MCPOAuthValidate func(ctx context.Context, token string) (*ScopedUserIdentity, error)
}

// tokenType represents the type of authentication token.
type tokenType int

const (
	tokenTypeUnknown tokenType = iota
	tokenTypeDev
	tokenTypeUser
	tokenTypeUAT
	tokenTypeAgent
	tokenTypeDelegatedAgent
	tokenTypeSCIM
	tokenTypeOAuth
)

// brokerAuthActive reports whether BrokerAuthMiddleware will actually validate
// broker HMAC signatures for this service. It mirrors that middleware's own skip
// conditions exactly (nil service, or service disabled) so that the two cannot
// drift: if this returns false, nothing downstream authenticates a broker request.
func brokerAuthActive(svc *BrokerAuthService) bool {
	return svc != nil && svc.config.Enabled
}

const constraintAuditPathPrefix = "/api/v1/admin/access-constraints/"

// isConstraintAuditAuthFailureRoute matches only the canonical live-constraint
// audit subresource. Query parameters are intentionally irrelevant, while an
// encoded path is rejected even when net/url decodes it to the same URL.Path.
func isConstraintAuditAuthFailureRoute(r *http.Request) bool {
	if r.Method != http.MethodGet || r.URL.RawPath != "" || r.URL.EscapedPath() != r.URL.Path {
		return false
	}
	if !strings.HasPrefix(r.URL.Path, constraintAuditPathPrefix) || !strings.HasSuffix(r.URL.Path, "/audit") {
		return false
	}

	id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, constraintAuditPathPrefix), "/audit")
	return id != "" && id != "." && id != ".." && !strings.Contains(id, "/")
}

// constraintAuditAuthFailureWriter preserves authentication's fail-closed
// control flow while making credential rejection responses indistinguishable
// from the endpoint's absent-resource response. It never forwards the rejected
// body. Infrastructure failures remain unchanged.
type constraintAuditAuthFailureWriter struct {
	http.ResponseWriter
	// header is the response header map as it was when the writer was
	// wrapped. A normalized response carries exactly these headers plus
	// the not-found response's own.
	header     http.Header
	resource   string
	normalized bool
}

func (w *constraintAuditAuthFailureWriter) WriteHeader(statusCode int) {
	if w.normalized {
		return
	}
	switch statusCode {
	case http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden:
		w.normalized = true
		h := w.Header()
		clear(h)
		for k, v := range w.header {
			h[k] = v
		}
		resource := w.resource
		if resource == "" {
			resource = "Access Constraint"
		}
		NotFound(w.ResponseWriter, resource)
		return
	}
	w.ResponseWriter.WriteHeader(statusCode)
}

func (w *constraintAuditAuthFailureWriter) Write(body []byte) (int, error) {
	if w.normalized {
		return len(body), nil
	}
	return w.ResponseWriter.Write(body)
}

func normalizeConstraintAuditAuthFailures(w http.ResponseWriter, r *http.Request, accessConstraintsEnabled func() bool) http.ResponseWriter {
	if isConstraintAuditAuthFailureRoute(r) {
		resource := "Access Constraint"
		if accessConstraintsEnabled != nil && !accessConstraintsEnabled() {
			resource = "route"
		}
		return &constraintAuditAuthFailureWriter{ResponseWriter: w, header: w.Header().Clone(), resource: resource}
	}
	return w
}

// serveAfterAuth unwraps the response normalizer before entering downstream
// middleware or a handler, so only authentication failures are rewritten.
// It also carries the request's note of authorization checks stopped by
// the request context ending, and writes its one summary line (if any)
// when the handler returns, including on panic.
func serveAfterAuth(w http.ResponseWriter, next http.Handler, r *http.Request) {
	if ctx, note := withAuthzStoppedNote(r.Context()); note != nil {
		r = r.WithContext(ctx)
		defer note.Emit(r)
	}
	if normalizer, ok := w.(*constraintAuditAuthFailureWriter); ok {
		next.ServeHTTP(normalizer.ResponseWriter, r)
		return
	}
	next.ServeHTTP(w, r)
}

func handlerAfterAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serveAfterAuth(w, next, r)
	})
}

// UnifiedAuthMiddleware creates middleware that handles all authentication types.
// It processes tokens in priority order:
// 1. Agent tokens (X-Scion-Agent-Token or agent JWT in Bearer)
// 2. Broker HMAC auth (X-Scion-Broker-ID header) - deferred to BrokerAuthMiddleware
// when that middleware is installed and enabled; rejected outright when it is not
// 3. Development tokens (scion_dev_* prefix)
// 4. User access tokens (scion_pat_* prefix)
// 5. User JWTs
func UnifiedAuthMiddleware(cfg AuthConfig) func(http.Handler) http.Handler {
	devUsers := cfg.DevUser
	if devUsers == nil {
		devUsers = newDevUserSource(cfg.DevUserCfg)
	}
	log := cfg.Logger
	if log == nil {
		log = slog.Default()
	}

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w = normalizeConstraintAuditAuthFailures(w, r, cfg.AccessConstraintsEnabled)
			ctx := r.Context()

			// Skip auth for unauthenticated endpoints (health checks, CLI OAuth)
			if isUnauthenticatedEndpoint(r.URL.Path) {
				if cfg.Debug {
					log.Debug("Skipping auth for unauthenticated endpoint", "path", logging.RequestPath(r))
				}
				serveAfterAuth(w, next, r)
				return
			}

			// Layer 4 hard-stop (ptone/scion#11037): a request admitted through
			// the public_ingress role must never execute any proxy authenticator,
			// session lookup, Bearer/PAT/UAT/dev-token, agent token, federation
			// token, or workload delegation auth. Only handler-verified webhook
			// pass-throughs (POST /api/v1/hooks/{id}) may proceed with zero
			// identity.
			if IsPublicIngressRequest(ctx) {
				if isWebhookIngressRequest(r) {
					ctx = contextWithAuthType(ctx, AuthTypeSignedURL)
					serveAfterAuth(w, next, r.WithContext(ctx))
					return
				}
				writeError(w, http.StatusUnauthorized, ErrCodeUnauthorized, "authentication not permitted on public ingress", nil)
				return
			}

			// Step 0.1: desktop guest credentials (ptone/scion#13141). A guest
			// workload token or bootstrap is not an identity: it is accepted only
			// on the Conduit upgrade and the two guest routes, which verify it
			// against the live launch binding themselves, and on nothing else.
			// It runs after the public-ingress hard stop and before every
			// identity arm, so no other credential can ride along.
			if isDesktopGuestRequest(r) {
				serveAfterAuth(w, next, r)
				return
			}

			// Step 0: SCIM 2.0 provisioning surface (/scim/v2 and /scim/v2/*).
			// Runs BEFORE workload delegation and every other authentication arm
			// so no non-SCIM credential or delegation header (including
			// X-Scion-Issuer-Delegation) can bypass SCIM feature gating, auth,
			// or RFC 7644 error formatting, and never falls through.
			if isSCIMPath(r.URL.Path) {
				serveSCIMAuth(w, r, next, cfg, log)
				return
			}

			// Step 0.5: Workload-bound issuer delegation (test identities,
			// ptone/scion#4240). A request that names a delegation, or whose
			// bearer carries the hub's issuer audience, is handled only by
			// this arm and never falls through: it runs before every other
			// arm, so a workload token never reaches the agent, federation,
			// external-bearer (serveExternalBearer) or proxy paths, and it is
			// accepted only on the test identity issuance routes.
			if isWorkloadDelegationRequest(r, cfg.WorkloadIssuer) {
				serveWorkloadDelegation(w, r, next, cfg, log)
				return
			}

			// Step 1: Try agent token (X-Scion-Agent-Token header or agent JWT)
			if token := extractAgentToken(r); token != "" {
				if cfg.AgentTokenSvc != nil {
					if claims, err := cfg.AgentTokenSvc.ValidateAgentToken(token); err == nil {
						// Steps 1a-1c: credential status, hold and token run
						// (verifyAgentTokenCredential).
						var refusal agentTokenRefusal
						ctx, refusal = verifyAgentTokenCredential(ctx, cfg, log, claims, runScopeRequestFrom(r), runScopeSourceHTTP)
						if refusal != agentTokenAccepted {
							writeAgentTokenRefusal(ctx, w, log, refusal, claims.Subject)
							return
						}

						ctx = context.WithValue(ctx, agentContextKey{}, claims)
						ctx = withStandingMemo(ctx)
						identity := &agentIdentityWrapper{claims}
						ctx = contextWithIdentity(ctx, identity)
						ctx = contextWithCredentialContext(ctx, credentialContextForIdentity(identity))
						ctx = contextWithAuthType(ctx, AuthTypeAgent)
						serveAfterAuth(w, next, r.WithContext(ctx))
						return
					} else if r.Header.Get("X-Scion-Agent-Token") != "" {
						// Agent token header was present but invalid
						refuseAgentToken(ctx, w, log, agentTokenCauseInvalidToken, "error", err)
						return
					}
				}
				// Bearer token wasn't an agent token, continue to user auth
			}

			// Step 1.5: Federation OIDC token (X-Scion-Federation-Token header)
			if federationToken := r.Header.Get(FederationTokenHeader); federationToken != "" {
				var fedAuth *FederationAuthenticator
				if cfg.FederationAuth != nil {
					fedAuth = cfg.FederationAuth.Load()
				}
				if fedAuth == nil {
					// Header present but federation not enabled — reject, don't silently ignore
					writeError(w, http.StatusUnauthorized, ErrCodeUnauthorized,
						"federation authentication is not configured", nil)
					return
				}
				fedOpts := FederationAuthOptions{
					AcceptHubUserTokens: cfg.FederationHubUserTokensEnabled != nil && cfg.FederationHubUserTokensEnabled(),
					PlatformAuthSA:      cfg.PlatformAuthSA,
					DriverPrincipals:    cfg.DriverPrincipals,
				}
				identity, err := fedAuth.Authenticate(federationToken, fedOpts)
				if err != nil {
					if cfg.Debug {
						log.Debug("Federation token validation failed", "error", err)
					}
					writeError(w, http.StatusUnauthorized, ErrCodeUnauthorized,
						"invalid federation token", nil)
					return
				}
				// A verified user token whose (issuer, subject) is linked
				// to an active federated account becomes that account's
				// VisitorIdentity; a suspended account, or one whose issuer
				// the hub no longer accepts visitors from, is refused; every
				// other case keeps the verified identity unchanged.
				if cfg.ResolveFederatedVisitor != nil {
					visitor, vErr := cfg.ResolveFederatedVisitor(ctx, identity)
					if errors.Is(vErr, errFederatedVisitorRefused) {
						writeError(w, http.StatusForbidden, ErrCodeForbidden,
							visitorAccountRefusedMessage, nil)
						return
					}
					if errors.Is(vErr, errFederatedVisitorIssuerNotAccepted) {
						writeError(w, http.StatusForbidden, ErrCodeForbidden,
							visitorRouteRefusalMessage, nil)
						return
					}
					if vErr != nil {
						log.Error("Federation visitor lookup failed", "issuer", identity.IssuerURL(), "error", vErr)
						writeError(w, http.StatusServiceUnavailable, ErrCodeUnavailable,
							"unable to verify federated account", nil)
						return
					}
					if visitor != nil {
						identity = visitor
					}
				}
				ctx = contextWithIdentity(ctx, identity)
				ctx = contextWithCredentialContext(ctx, credentialContextForIdentity(identity))
				ctx = contextWithAuthType(ctx, AuthTypeFederation)
				if cfg.Debug {
					log.Debug("Federated identity authenticated",
						"issuer", identity.IssuerURL(),
						"type", identity.Type(),
						"id", identity.ID())
				}
				serveAfterAuth(w, next, r.WithContext(ctx))
				return
			}

			// Step 2: Check for broker HMAC authentication (X-Scion-Broker-ID header)
			// If present, defer to BrokerAuthMiddleware, which runs later in the
			// chain and validates the HMAC signature.
			//
			// This branch sets an auth-type label only — it never establishes an
			// identity. Deferring is therefore only safe when BrokerAuthMiddleware
			// is actually installed and enabled; otherwise the request would reach
			// the handlers with no identity and no signature check at all. Fail
			// closed instead of passing it through (#591, design §8.1).
			if brokerID := r.Header.Get("X-Scion-Broker-ID"); brokerID != "" {
				if !brokerAuthActive(cfg.BrokerAuthSvc) {
					log.Warn("Rejecting broker-authenticated request: broker authentication is not available",
						slog.String("broker_id", brokerID),
						slog.String("path", logging.RequestPath(r)),
					)
					writeError(w, http.StatusUnauthorized, ErrCodeUnauthorized,
						"broker authentication is not enabled", nil)
					return
				}
				if cfg.Debug {
					log.Debug("Broker auth headers present, deferring to BrokerAuthMiddleware", "brokerID", brokerID)
				}
				ctx = contextWithAuthType(ctx, AuthTypeBroker)
				// Broker HMAC and on-behalf-of authentication run downstream.
				// Keep the exact-route normalizer attached until that delegated
				// authentication succeeds inside the broker middleware.
				next.ServeHTTP(w, r.WithContext(ctx))
				return
			}

			// Step 3: Extract bearer token
			token := extractBearerToken(r)
			if token == "" {
				// Step 3a: Try proxy authenticator (new verified-assertion path)
				if cfg.ProxyAuthenticator != nil {
					proxyUser, proxyErr := cfg.ProxyAuthenticator.Authenticate(r)
					if proxyErr != nil {
						// Assertion present but invalid — reject
						if cfg.Debug {
							log.Debug("Proxy auth rejected", "provider", cfg.ProxyAuthenticator.Name(), "error", proxyErr)
						}
						writeError(w, http.StatusUnauthorized, ErrCodeUnauthorized,
							"invalid proxy assertion: "+proxyErr.Error(), nil)
						return
					}
					if proxyUser != nil {
						// A driver principal is a transport, never a user
						// (WS2): refused before provisioning, and never
						// served as itself. Opaque-origin artifact view
						// subresources (GET/HEAD /api/v1/artifacts/view/...)
						// carry no session cookie or Hub bearer token under
						// an authenticating proxy; dispatch them without any
						// identity (AuthTypeSignedURL) so the artifact view
						// handler validates the HMAC capability itself.
						if cfg.DriverPrincipals.contains(proxyUser.Email) {
							if isArtifactViewRequest(r) {
								ctx = contextWithAuthType(ctx, AuthTypeSignedURL)
								serveAfterAuth(w, next, r.WithContext(ctx))
								return
							}
							log.Warn("Proxy auth: refusing a driver principal on the API",
								"reason", driverPrincipalNoSessionReason,
								"path", logging.RequestPath(r))
							writeDriverPrincipalRefusal(w)
							return
						}
						// Verified proxy identity — provision the user
						identity, err := cfg.ProxyUserProvisioner(ctx, proxyUser)
						if err != nil {
							if cfg.Debug {
								log.Debug("Proxy user provisioning failed", "provider", cfg.ProxyAuthenticator.Name(), "error", err)
							}
							if errors.Is(err, ErrAccessDenied) {
								writeError(w, http.StatusForbidden, ErrCodeForbidden,
									"access denied: email not authorized", nil)
							} else if errors.Is(err, ErrUserSuspended) {
								writeError(w, http.StatusForbidden, "user_suspended",
									"access denied: user account is suspended", nil)
							} else {
								writeError(w, http.StatusInternalServerError, "internal_error",
									"user provisioning failed", nil)
							}
							return
						}
						ctx = context.WithValue(ctx, userContextKey{}, identity)
						ctx = contextWithIdentity(ctx, identity)
						ctx = contextWithCredentialContext(ctx, credentialContextForIdentity(identity))
						ctx = contextWithAuthType(ctx, AuthTypeProxy)
						if cfg.Debug {
							log.Debug("Proxy user authenticated", "provider", cfg.ProxyAuthenticator.Name(), "user_id", identity.ID())
						}
						serveAfterAuth(w, next, r.WithContext(ctx))
						return
					}
					// (nil, nil) = no assertion present, fall through
				}

				// Step 3c: Skill file capability URL (#1792). A credential-less
				// GET of /api/v1/skills/{id}/files/{path} carrying exp/sig
				// parameters is passed through WITHOUT an identity. Only the
				// request shape is checked here; handleSkillFileRead verifies
				// the HMAC signature unconditionally and rejects the request
				// if it does not validate, and every other handler sees an
				// anonymous request exactly as it would for a public route.
				if isSignedSkillFileRequest(r) || isSignedTrajectoryContentRequest(r) {
					ctx = contextWithAuthType(ctx, AuthTypeSignedURL)
					serveAfterAuth(w, next, r.WithContext(ctx))
					return
				}

				// Step 3d: Artifact view capability. A credential-less GET or
				// HEAD under /api/v1/artifacts/view/ is passed through WITHOUT
				// an identity: the artifact service verifies the capability
				// in the path on every request and serves nothing without
				// one, and the route never uses an identity.
				if isArtifactViewRequest(r) {
					ctx = contextWithAuthType(ctx, AuthTypeSignedURL)
					serveAfterAuth(w, next, r.WithContext(ctx))
					return
				}

				// Step 3e: Artifact share link. A credential-less GET or HEAD
				// under /api/v1/artifacts/shared/ is passed through WITHOUT an
				// identity, like the view route: the artifact service resolves
				// the link token in the path on every request, serves nothing
				// without a live link, and never uses an identity on the route.
				if isArtifactSharedRequest(r) {
					ctx = contextWithAuthType(ctx, AuthTypeSignedURL)
					serveAfterAuth(w, next, r.WithContext(ctx))
					return
				}

				// Step 3f: Port page view (hub.port_view). A credential-less
				// request of any method under /api/v1/portview/ in the
				// route's one shape (isPortViewRequest) is passed through
				// WITHOUT an identity: the route serves on the capability
				// in its path alone, checked on every request, and never
				// authorizes by an identity. It must stay above 3g.
				if isPortViewRequest(r) {
					ctx = contextWithAuthType(ctx, AuthTypeSignedURL)
					serveAfterAuth(w, next, r.WithContext(ctx))
					return
				}

				// Step 3f.5: Generic webhook ingress (Stage 2 §7.1, dual-posture).
				// A credential-less POST to ^/api/v1/hooks/[0-9a-f-]{36}$ is passed
				// through WITHOUT an identity so HMAC endpoints behave identically
				// to Stage 1; requests carrying any credential were already
				// validated above (invalid -> 401 before the handler) so hub_token
				// endpoints can authorize via webhookEndpointAccessDecision(send).
				if isWebhookIngressRequest(r) {
					ctx = contextWithAuthType(ctx, AuthTypeSignedURL)
					serveAfterAuth(w, next, r.WithContext(ctx))
					return
				}

				// Step 3g: no credential of any kind reached a port proxy
				// route on a request that is not a page navigation
				// (a navigation without a web session is sent to login by
				// sessionToBearerMiddleware). Answer with the plain-text
				// 401 that names the cause, not the JSON one.
				//
				// ORDER: this step must stay the last one before the final
				// 401. Any new step that lets a request without a
				// credential through (as 3c to 3f do) goes ABOVE this
				// one; placed below it, its port proxy requests would get
				// this 401 instead.
				if isProxyRoute(r.URL.Path) && !isBrowserRequest(r) {
					var b *config.ResolvedBranding
					if cfg.ResolvedBranding != nil {
						b = cfg.ResolvedBranding()
					}
					hinted := writePortProxyNoCredentialsWithBranding(w, r, b)
					if cfg.RecordPortProxyNoCredentials != nil {
						cfg.RecordPortProxyNoCredentials()
					}
					log.Debug("Port proxy request without credentials",
						slog.String("method", r.Method),
						slog.String("path", logging.RequestPath(r)),
						slog.Bool("sandboxed_subresource", hinted),
					)
					return
				}

				writeError(w, http.StatusUnauthorized, ErrCodeUnauthorized,
					"missing authorization header", nil)
				return
			}

			// Step 4: Detect token type and validate
			switch detectTokenType(token) {
			case tokenTypeDev:
				if !cfg.DevAuthEnabled {
					writeError(w, http.StatusUnauthorized, ErrCodeUnauthorized,
						"development authentication is not enabled", nil)
					return
				}
				if !apiclient.ValidateDevToken(token, cfg.DevAuthToken) {
					writeError(w, http.StatusUnauthorized, ErrCodeUnauthorized,
						"invalid development token", nil)
					return
				}
				// The development user's account status is checked here,
				// on every request, as the hub user token arm checks any
				// other user's (checkUserAccount).
				if !admitDevUserAccount(ctx, cfg, log, w) {
					return
				}
				devUser := devUsers.Load()
				ctx = context.WithValue(ctx, userContextKey{}, devUser)
				ctx = contextWithIdentity(ctx, devUser)
				ctx = contextWithCredentialContext(ctx, credentialContextForIdentity(devUser))
				ctx = contextWithAuthType(ctx, AuthTypeDevToken)
				if cfg.Debug {
					log.Debug("Dev user authenticated")
				}

			case tokenTypeUAT:
				if cfg.UATSvc == nil {
					writeError(w, http.StatusUnauthorized, ErrCodeUnauthorized,
						"user access token authentication is not enabled", nil)
					return
				}
				scopedUser, err := cfg.UATSvc.ValidateToken(ctx, token)
				if err != nil {
					logUATRejection(log, ctx, err)
					if errors.Is(err, ErrUserSuspended) {
						writeError(w, http.StatusForbidden, "user_suspended",
							"access denied: user account is suspended", nil)
						return
					}
					writeError(w, http.StatusUnauthorized, ErrCodeUnauthorized,
						"invalid access token", nil)
					return
				}
				// See isReservedPlatformIdentity: every credential-acceptance
				// point checks this too, including a PAT issued under a
				// reserved-identity user row.
				if cfg.isTransportIdentity(scopedUser.Email()) {
					logCredentialRejected(log, ctx, "reserved_identity", true, scopedUser.CredentialID())
					writeError(w, http.StatusUnauthorized, ErrCodeUnauthorized,
						"invalid access token", nil)
					return
				}
				// Non-human account kinds (test identities, federated accounts,
				// etc.) are refused by ValidateToken above via !user.IsHumanKind().
				// This reserved-domain email check remains as a second layer for
				// any token under a reserved-domain user row.
				if isReservedTestIdentityEmail(scopedUser.Email()) {
					logCredentialRejected(log, ctx, "reserved_test_identity", true, scopedUser.CredentialID())
					writeError(w, http.StatusUnauthorized, ErrCodeUnauthorized,
						"invalid access token", nil)
					return
				}
				ctx = context.WithValue(ctx, userContextKey{}, scopedUser)
				ctx = contextWithIdentity(ctx, scopedUser)
				ctx = contextWithCredentialContext(ctx, credentialContextForIdentity(scopedUser))
				ctx = contextWithAuthType(ctx, AuthTypeUAT)
				if cfg.Debug {
					boundary := scopedUser.Boundary()
					log.Debug("UAT authenticated", "user_id", scopedUser.ID(), "boundary_kind", string(boundary.Kind), "project_id", boundary.ProjectID)
				}

			case tokenTypeOAuth:
				if cfg.MCPOAuthValidate == nil {
					writeError(w, http.StatusUnauthorized, ErrCodeUnauthorized,
						"invalid access token", nil)
					return
				}
				scopedUser, err := cfg.MCPOAuthValidate(ctx, token)
				if err != nil {
					if errors.Is(err, ErrUserSuspended) {
						writeError(w, http.StatusForbidden, "user_suspended",
							"access denied: user account is suspended", nil)
						return
					}
					writeError(w, http.StatusUnauthorized, ErrCodeUnauthorized,
						"invalid access token", nil)
					return
				}
				if cfg.isTransportIdentity(scopedUser.Email()) {
					logCredentialRejected(log, ctx, "reserved_identity", true, scopedUser.CredentialID())
					writeError(w, http.StatusUnauthorized, ErrCodeUnauthorized,
						"invalid access token", nil)
					return
				}
				if isReservedTestIdentityEmail(scopedUser.Email()) {
					logCredentialRejected(log, ctx, "reserved_test_identity", true, scopedUser.CredentialID())
					writeError(w, http.StatusUnauthorized, ErrCodeUnauthorized,
						"invalid access token", nil)
					return
				}
				ctx = context.WithValue(ctx, userContextKey{}, scopedUser)
				ctx = contextWithIdentity(ctx, scopedUser)
				ctx = contextWithCredentialContext(ctx, credentialContextForIdentity(scopedUser))
				ctx = contextWithAuthType(ctx, AuthTypeOAuth)
				if cfg.Debug {
					boundary := scopedUser.Boundary()
					log.Debug("MCP OAuth token authenticated", "email", scopedUser.Email(), "boundary_kind", string(boundary.Kind), "project_id", boundary.ProjectID)
				}

			case tokenTypeDelegatedAgent:
				// An agent delegated credential (.design/agent-delegation.md
				// §11.1). Reached only when no agent token header
				// authenticated the request: a valid X-Scion-Agent-Token wins
				// as the plain agent (step 1), and an invalid one is refused
				// there. Every refusal, including the experiment being off,
				// is the same 401 as any unusable credential.
				if cfg.DelegatedAgentAuth == nil {
					writeError(w, http.StatusUnauthorized, ErrCodeUnauthorized,
						"invalid access token", nil)
					return
				}
				state, err := cfg.DelegatedAgentAuth(ctx, token)
				if err == nil && (state == nil || state.Identity() == nil) {
					err = errDelegatedCredentialRefused
				}
				if err != nil {
					if errors.Is(err, errDelegatedCredentialUnavailable) {
						log.Error("Delegated credential status lookup failed", "error", err)
						writeError(w, http.StatusServiceUnavailable, ErrCodeUnavailable,
							"unable to verify credential status", nil)
						return
					}
					writeError(w, http.StatusUnauthorized, ErrCodeUnauthorized,
						"invalid access token", nil)
					return
				}
				// The identity is set before its credential context, with the
				// same pointer, so the credential binds the identity.
				ctx = contextWithIdentity(ctx, state.Identity())
				ctx = contextWithCredentialContext(ctx, credentialContextForIdentity(state.Identity()))
				ctx = contextWithAuthType(ctx, AuthTypeAgentDelegation)
				ctx = withStandingMemo(ctx)
				ctx = ContextWithDelegatedState(ctx, state)

			case tokenTypeSCIM:
				// SCIM bearer tokens (scion_scim_*) are strictly isolated to
				// the SCIM 2.0 endpoint authenticator and must fail closed on
				// every non-SCIM Hub route without ever reaching
				// serveExternalBearer.
				writeError(w, http.StatusUnauthorized, ErrCodeUnauthorized,
					"invalid access token", nil)
				return

			case tokenTypeUser:
				if cfg.UserTokenSvc == nil {
					// Fall back to dev auth if user tokens not configured
					if cfg.DevAuthEnabled && apiclient.ValidateDevToken(token, cfg.DevAuthToken) {
						if !admitDevUserAccount(ctx, cfg, log, w) {
							return
						}
						devUser := devUsers.Load()
						ctx = context.WithValue(ctx, userContextKey{}, devUser)
						ctx = contextWithIdentity(ctx, devUser)
						ctx = contextWithCredentialContext(ctx, credentialContextForIdentity(devUser))
						ctx = contextWithAuthType(ctx, AuthTypeDevToken)
						if cfg.Debug {
							log.Debug("Dev user authenticated (fallback)")
						}
						serveAfterAuth(w, next, r.WithContext(ctx))
						return
					}
					writeError(w, http.StatusUnauthorized, ErrCodeUnauthorized,
						"user authentication is not enabled", nil)
					return
				}
				claims, err := cfg.UserTokenSvc.ValidateUserToken(token)
				if err != nil {
					// Not a Hub-issued user JWT. It may be a Google ID token
					// forwarded verbatim by a trusted external caller.
					if serveExternalBearer(w, r, handlerAfterAuth(next), ctx, token, cfg, log) {
						return
					}
					writeError(w, http.StatusUnauthorized, ErrCodeUnauthorized,
						"invalid access token: "+err.Error(), nil)
					return
				}
				if !isBearerTokenType(claims.TokenType) {
					writeError(w, http.StatusUnauthorized, ErrCodeUnauthorized,
						"invalid access token: unsupported token type", nil)
					return
				}
				// PRIMARY choke: see isReservedPlatformIdentity's invariant
				// comment. This check applies to every self-contained user
				// JWT that reaches this point, independent of which mint
				// site issued it or how long ago — it is what revokes an
				// already-issued, unexpired access token for the reserved
				// identity. Agent, federation, and broker credentials never
				// reach this arm (see UnifiedAuthMiddleware's earlier steps),
				// so this cannot deny an agent or broker token.
				if cfg.isTransportIdentity(claims.Email) {
					writeError(w, http.StatusUnauthorized, ErrCodeUnauthorized,
						"invalid access token", nil)
					return
				}
				// The test-fixture checks below live in the user-row block,
				// which needs a store. Fail closed rather than skip them.
				if cfg.TestIdentitiesEnabled && cfg.UserStore == nil {
					log.Error("JWT auth: test identities are enabled but no user store is configured")
					writeError(w, http.StatusServiceUnavailable, "store_error",
						"unable to verify user status", nil)
					return
				}
				// JWT tokens are self-contained; check current user status
				// from the store to enforce suspension between token refreshes.
				//
				// With no UserStore the row block, and with it the session
				// generation check below, is skipped and no generation is
				// recorded in the request context. No store means no
				// revocation can have been recorded. Serving hubs always have
				// a store: enforced by TestInitHubServer_RefusesNilStore
				// (cmd) and TestNew_WiresAuthUserStoreFromStore (pkg/hub).
				var rowGen int64
				haveRowGen := false
				email := claims.Email
				displayName := claims.DisplayName
				role := claims.Role
				if cfg.UserStore != nil {
					// The account must be active (checkUserAccount, the rule
					// decide applies): a suspended account, an account with no
					// user record (for example deleted after the token was
					// issued; the token is self-contained) and an account in
					// any other non-active status are refused.
					u, uErr := checkUserAccount(ctx, cfg.UserStore, PrincipalContext{Kind: PrincipalKindUser, ID: claims.UserID})
					switch refusal := classifyUserAccount(u, uErr); refusal {
					case accountAllowed:
					case accountLookupFault:
						log.Error("JWT auth: user store lookup failed",
							"user_id", claims.UserID, "error", uErr)
						writeAccountRefusal(w, refusal)
						return
					case accountSuspended:
						log.Warn("JWT auth rejected: user is suspended",
							"user_id", claims.UserID)
						writeAccountRefusal(w, refusal)
						return
					case accountMissing:
						log.Warn("JWT auth rejected: no user record for this token",
							"user_id", claims.UserID)
						writeAccountRefusal(w, refusal)
						return
					default:
						log.Warn("JWT auth rejected: user is not active",
							"reason", accountRefusalReason(refusal))
						writeAccountRefusal(w, refusal)
						return
					}
					if u != nil {
						// Prefer the live users-row Email, DisplayName, and Role
						// over login-time JWT claims so primary-email switches,
						// display-name renames, and admin role demotions take
						// effect immediately without waiting for JWT expiry.
						email = u.Email
						displayName = u.DisplayName
						role = u.Role
					}
					if claims.LoginIdentityID != "" {
						if extIDs, ok := cfg.UserStore.(store.ExternalIdentityStore); ok {
							binding, bErr := extIDs.GetExternalIdentityByID(ctx, claims.LoginIdentityID)
							switch {
							case errors.Is(bErr, store.ErrNotFound) || (bErr == nil && (binding == nil || binding.UserID != claims.UserID)):
								log.Warn("JWT auth rejected: login identity unlinked",
									"user_id", claims.UserID, "login_identity_id", claims.LoginIdentityID)
								writeError(w, http.StatusUnauthorized, ErrCodeUnauthorized,
									"invalid access token: login identity unlinked", nil)
								return
							case bErr != nil:
								log.Error("JWT auth: login identity lookup failed",
									"user_id", claims.UserID, "login_identity_id", claims.LoginIdentityID, "error", bErr)
								writeError(w, http.StatusServiceUnavailable, "store_error",
									"unable to verify login identity", nil)
								return
							}
						}
					}
					// The token's session generation must equal the users
					// row's: any difference refuses (a missing claim reads
					// as 0). This read of the row must stay authoritative;
					// see sessionGenerationRefusal before adding a replica
					// or cache on the user read path.
					if reason := sessionGenerationRefusal(claims.SessionGeneration, u.SessionGeneration); reason != "" {
						logSessionGenerationRefusal(ctx, log, "jwt_auth", claims.UserID, claims.SessionGeneration, u.SessionGeneration, reason)
						writeError(w, http.StatusUnauthorized, ErrCodeUnauthorized,
							"invalid access token: session revoked", nil)
						return
					}
					rowGen, haveRowGen = u.SessionGeneration, true
					// A federated account authenticates only with its
					// issuer's token (the federated branch above), never
					// with a hub-issued session or user token.
					if u.IsFederated() {
						log.Warn("JWT auth rejected: federated account",
							"user_id", claims.UserID)
						writeError(w, http.StatusUnauthorized, ErrCodeUserNotFound,
							"invalid access token: no active user record for this token", nil)
						return
					}
					// Test identities (ptone/scion#4240): the row is the
					// revocation handle. A test-fixture row is refused while
					// the feature is off, when its expiry is missing, and
					// once it has expired; a non-fixture row in the reserved
					// domain is refused always.
					now := time.Now()
					if cfg.Now != nil {
						now = cfg.Now()
					}
					if reason := testFixtureRejection(u, cfg.TestIdentitiesEnabled, now); reason != "" {
						log.Warn("JWT auth rejected: test identity not admitted",
							"user_id", claims.UserID, "reason", reason)
						writeError(w, http.StatusUnauthorized, ErrCodeUserNotFound,
							"invalid access token: no active user record for this token", nil)
						return
					}
					// Admin test identities: the same row block refuses an
					// admin-kind row whose kind is off, whose expiry is
					// missing or past, or whose token's role claim is not
					// the kind's role. The kind is read through
					// kindForPrincipal; a read error fails closed.
					if uErr == nil {
						kind, reason, kErr := testAdminRowRejection(ctx, cfg.KindForPrincipal, cfg.TestAdminTierEnabled, u, claims.Role, now)
						if kErr != nil {
							log.Error("JWT auth: user kind lookup failed",
								"user_id", claims.UserID, "error", kErr)
							writeError(w, http.StatusServiceUnavailable, "store_error",
								"unable to verify user status", nil)
							return
						}
						if reason != "" {
							log.Warn("JWT auth rejected: test admin identity not admitted",
								"user_id", claims.UserID, "reason", reason)
							writeError(w, http.StatusUnauthorized, ErrCodeUserNotFound,
								"invalid access token: no active user record for this token", nil)
							return
						}
						if kind.IsTestAdmin() {
							ctx = contextWithTestAdminActor(ctx, u, testAdminCredentialFor(claims.ClientType))
						}
					}
				}
				if claims.ViewAsMember && claims.ClientType != ClientTypeWeb {
					log.Warn("JWT auth rejected: view-as-member claim on non-web token",
						"user_id", claims.UserID, "client_type", claims.ClientType)
					writeError(w, http.StatusUnauthorized, ErrCodeUnauthorized,
						"invalid access token: view-as-member claim is only valid on web tokens", nil)
					return
				}
				user := NewAuthenticatedUser(
					claims.UserID,
					email,
					displayName,
					role,
					string(claims.ClientType),
				)
				if claims.LoginIdentityID != "" || claims.LoginEmail != "" || claims.LoginHostedDomain != "" || claims.AuthTime > 0 {
					var authTime time.Time
					if claims.AuthTime > 0 {
						authTime = time.Unix(claims.AuthTime, 0).UTC()
					}
					user = user.WithLoginIdentity(
						claims.LoginIdentityID,
						claims.LoginEmail,
						claims.LoginHostedDomain,
						authTime,
					)
				}
				if claims.ViewAsMember {
					user = user.WithViewAsMember()
					ctx = contextWithViewAsMember(ctx, claims.UserID)
				}
				ctx = context.WithValue(ctx, userContextKey{}, user)
				ctx = contextWithIdentity(ctx, user)
				ctx = contextWithCredentialContext(ctx, credentialContextForIdentity(user))
				ctx = contextWithAuthType(ctx, AuthTypeJWT)
				if haveRowGen {
					// The users-row generation compared above (equal to the
					// claim), for consumers that re-check later.
					ctx = authctx.WithSessionGeneration(ctx, rowGen)
				}
				if claims.Expiry != nil {
					ctx = authctx.WithTokenExpiry(ctx, claims.Expiry.Time())
				}
				if cfg.Debug {
					log.Debug("User authenticated", "user_id", user.ID())
				}

			default:
				// Opaque (non-JWT) bearer tokens land here — detectTokenType
				// routes every 3-segment token to tokenTypeUser, so this arm
				// never sees a JWT. This is the external-bearer path's
				// access-token hook site (auth_external_bearer.go):
				// serveExternalBearer returns true whenever it has fully
				// handled the request (Google trust configured, whether
				// validation succeeds or fails), so this arm returns and the
				// "unrecognized token format" rejection below never runs. It
				// returns false only when the token is not applicable to
				// this path at all (e.g. no Google trust configured), in
				// which case that rejection runs as usual. The ID-token hook
				// site is reached only from the tokenTypeUser case above.
				if serveExternalBearer(w, r, handlerAfterAuth(next), ctx, token, cfg, log) {
					return
				}
				writeError(w, http.StatusUnauthorized, ErrCodeUnauthorized,
					"unrecognized token format", nil)
				return
			}

			serveAfterAuth(w, next, r.WithContext(ctx))
		})
	}
}

// serveWorkloadDelegation is UnifiedAuthMiddleware's workload-bound issuer
// delegation arm (test_identity_workload_issuer.go, isWorkloadDelegationRequest).
// It never falls through to another arm: a request it handles is served as
// the delegation's grantor, within the delegation's scope, or refused.
func serveWorkloadDelegation(w http.ResponseWriter, r *http.Request, next http.Handler, cfg AuthConfig, log *slog.Logger) {
	ctx := r.Context()
	auth, refusal := cfg.WorkloadIssuer.authenticate(ctx, r, cfg.TestIdentitiesEnabled)
	if refusal != nil {
		log.Warn("workload delegation refused",
			slog.String("auth_type", AuthTypeWorkloadDelegation),
			slog.String("reason", refusal.reason),
			slog.Int("status", refusal.status))
		writeWorkloadDelegationRefusal(w, refusal)
		return
	}
	ctx = context.WithValue(ctx, userContextKey{}, auth.identity)
	ctx = contextWithIdentity(ctx, auth.identity)
	ctx = contextWithCredentialContext(ctx, auth.credential)
	ctx = contextWithAuthType(ctx, AuthTypeWorkloadDelegation)
	ctx = ContextWithWorkloadDelegationState(ctx, auth.state)
	serveAfterAuth(w, next, r.WithContext(ctx))
}

// logUATRejection logs a single "credential rejected" line for a UAT that
// failed ValidateToken (plan §3.1(3)). It classifies the reason from the
// returned error's *UATRejection, when present. Any other error shape means
// ValidateToken itself could not complete — a store or database failure, not
// a client-presented bad credential — so it is logged distinctly (reason
// "lookup_error", at Error level), never folded into the client-facing
// "invalid" reason: an operator must be able to tell an outage from a wave
// of bad tokens.
func logUATRejection(log *slog.Logger, ctx context.Context, err error) {
	var rej *UATRejection
	if errors.As(err, &rej) {
		logCredentialRejected(log, ctx, rej.Reason, rej.Found, rej.TokenID)
		return
	}
	logCredentialRejectedAtLevel(log, ctx, slog.LevelError, "lookup_error", false, "")
}

// logCredentialRejected logs the standard "credential rejected" warning line.
// The token ID is included only when found is true, i.e. the presented value
// matched a server-verified stored record — this marks the record as
// rejected, never as an authenticated principal (rulings, plan correction
// (b)). The presented token string itself is never logged (ruling Q3).
func logCredentialRejected(log *slog.Logger, ctx context.Context, reason string, found bool, tokenID string) {
	logCredentialRejectedAtLevel(log, ctx, slog.LevelWarn, reason, found, tokenID)
}

// logCredentialRejectedAtLevel is logCredentialRejected's implementation,
// parameterized on level so an internal lookup failure (logUATRejection's
// fallback) can be distinguished from an ordinary client-side rejection.
func logCredentialRejectedAtLevel(log *slog.Logger, ctx context.Context, level slog.Level, reason string, found bool, tokenID string) {
	attrs := []any{
		slog.String("auth_type", AuthTypeUAT),
		slog.String("reason", reason),
	}
	if found && tokenID != "" {
		attrs = append(attrs, slog.String("credential.id", tokenID))
	}
	if reqID := logging.RequestIDFromContext(ctx); reqID != "" {
		attrs = append(attrs, slog.String(logging.AttrRequestID, reqID))
	}
	log.Log(ctx, level, "credential rejected", attrs...)
}

// isDesktopGuestRequest reports whether r is a desktop guest credential
// request: the Conduit WebSocket upgrade with a guest workload token, or a
// POST to a guest redeem or refresh route. It carries no identity; the
// handlers authenticate the credential against the launch binding. Any
// other credential on these paths, or a guest credential elsewhere, is not
// matched and follows the ordinary arms (which refuse it).
func isDesktopGuestRequest(r *http.Request) bool {
	if r.Header.Get("X-Scion-Agent-Token") != "" || r.Header.Get(HeaderBrokerID) != "" {
		return false
	}
	bearer := extractBearerToken(r)
	switch r.URL.Path {
	case "/api/v1/conduit":
		return desktops.IsGuestToken(bearer)
	case desktops.GuestRedeemPath:
		return desktops.IsGuestBootstrap(bearer)
	case desktops.GuestRefreshPath:
		return desktops.IsGuestToken(bearer)
	}
	return false
}

// detectTokenType identifies the type of token.
func detectTokenType(token string) tokenType {
	switch {
	case strings.HasPrefix(token, apiclient.DevTokenPrefix):
		return tokenTypeDev
	case strings.HasPrefix(token, "scion_pat_"):
		return tokenTypeUAT
	case strings.HasPrefix(token, delegatedCredentialPrefix):
		// Before the JWT check and the external-bearer fallback, so a
		// delegated credential is never offered to either.
		return tokenTypeDelegatedAgent
	case strings.HasPrefix(token, store.SCIMTokenPrefix):
		// Before the JWT check and the external-bearer fallback, so a
		// SCIM provisioning bearer token is never offered to either.
		return tokenTypeSCIM
	case strings.HasPrefix(token, store.MCPOAuthAccessTokenPrefix):
		// Before the JWT check and the external-bearer fallback, so an
		// MCP OAuth 2.1 access token is never offered to either.
		return tokenTypeOAuth
	case looksLikeJWT(token):
		// Could be user or agent JWT - need to inspect claims
		// For now, assume user token (agent tokens use X-Scion-Agent-Token)
		return tokenTypeUser
	default:
		return tokenTypeUnknown
	}
}

// looksLikeJWT checks if a token appears to be a JWT.
func looksLikeJWT(token string) bool {
	parts := strings.Split(token, ".")
	return len(parts) == 3
}

// extractBearerToken extracts the bearer token from the Authorization header.
func extractBearerToken(r *http.Request) string {
	authHeader := r.Header.Get("Authorization")
	if authHeader == "" {
		return ""
	}

	parts := strings.SplitN(authHeader, " ", 2)
	if len(parts) != 2 || !strings.EqualFold(parts[0], "bearer") {
		return ""
	}

	return parts[1]
}

// isHealthEndpoint returns true if the path is a health check endpoint.
func isHealthEndpoint(path string) bool {
	return path == "/healthz" || path == "/health" || path == "/readyz"
}

// isUnauthenticatedEndpoint returns true if the path does not require authentication.
// This includes health endpoints and OAuth/login endpoints.
func isUnauthenticatedEndpoint(path string) bool {
	if isHealthEndpoint(path) {
		return true
	}
	// OAuth/login/token endpoints - these are pre-authentication or authentication-management endpoints
	switch path {
	case "/api/v1/auth/login": // Web frontend OAuth token exchange
		return true
	case "/api/v1/auth/token": // OAuth code exchange (unified)
		return true
	case "/api/v1/auth/refresh": // Token refresh
		return true
	case "/api/v1/auth/validate": // Token validation
		return true
	case "/api/v1/auth/logout": // Logout
		return true
	case "/api/v1/auth/providers": // OAuth provider discovery for CLI login
		return true
	case "/api/v1/auth/cli/authorize": // CLI OAuth authorization URL
		return true
	case "/api/v1/auth/cli/token": // CLI OAuth token exchange
		return true
	case "/api/v1/auth/cli/device": // CLI device flow initiation
		return true
	case "/api/v1/auth/cli/device/token": // CLI device flow token polling
		return true
	case "/api/v1/auth/integrations/google/exchange": // GE Google credential exchange (pre-auth; handler validates Google credential)
		return true
	case "/api/v1/auth/test-login": // Test-login for integration testing (gated by --enable-test-login)
		return true
	case "/api/v1/brokers/join": // Broker registration bootstrap (uses join token)
		return true
	case "/api/v1/webhooks/github": // GitHub App webhook (uses webhook signature verification)
		return true
	case "/api/v1/webhooks/jira": // Jira Cloud webhook (uses webhook signature verification)
		return true
	case "/github-app/setup": // GitHub App post-installation callback (browser redirect)
		return true
	case "/oauth/authorize": // MCP OAuth 2.1 browser authorization entry point (redirects unauthenticated users to /auth/login)
		return true
	case "/api/v1/mcp-oauth/protected-resource-metadata": // RFC 9728 Protected Resource Metadata (proxied by MCP listener)
		return true
	case "/api/v1/mcp-oauth/authorization-server-metadata": // RFC 8414 Authorization Server Metadata (proxied by MCP listener)
		return true
	case "/api/v1/mcp-oauth/token": // OAuth 2.1 token endpoint (proxied by MCP listener)
		return true
	case "/api/v1/mcp-oauth/register": // RFC 7591 Dynamic Client Registration (proxied by MCP listener)
		return true
	case "/api/v1/mcp-oauth/revoke": // RFC 7009 token revocation endpoint (proxied by MCP listener)
		return true
	case "/.well-known/openid-configuration": // OIDC discovery document (public metadata)
		return true
	case "/.well-known/jwks.json": // OIDC JSON Web Key Set (public keys)
		return true
	case "/api/v1/settings/public": // Public settings (no auth required)
		return true
	case "/api/v1/test-infra/status": // Test-identity gate status for the web banner (four bools and the issuer audience)
		return true
	case "/api/v1/csp-reports": // Browser policy reports for the web pages (no sign-in; browsers send reports on their own)
		return true
	}
	return false
}

// isWebhookIngressRequest reports whether r is a POST to /api/v1/hooks/{id}
// matching the exact canonical lowercase UUID shape (§7.1, §8.1 step 1).
// Checking both Path and EscapedPath rejects percent-encoded traversal or
// subpath attempts; non-POST methods and subpaths never match and require auth.
func isWebhookIngressRequest(r *http.Request) bool {
	return r.Method == http.MethodPost &&
		trigger.IsHooksRequestPath(r.URL.Path) &&
		trigger.IsHooksRequestPath(r.URL.EscapedPath())
}

// isReservedPlatformIdentity reports whether email is the hub's configured
// platform/transport auth service account. A reserved-platform-identity
// credential is never minted, re-minted, accepted as valid at validation, or
// reported valid — and the validation choke (below) also revokes an
// already-issued, unexpired token, not just new ones.
//
// Invariant: every path that provisions a user, or mints, re-mints, or
// validates a hub token, checks this. That covers, today:
//   - Provisioning: Server.provisionUser (API proxy/IAP, OAuth, and session
//     login), GoogleIdentityResolver.Resolve (GE exchange and the
//     external-bearer path), WebServer.proxyAuthMiddleware's fresh-identity
//     branch, and the web OAuth callback.
//   - Re-minting from an existing credential: Server.handleAuthRefresh,
//     WebServer.proxyAuthMiddleware's existing-session branch, and
//     WebServer.sessionToBearerMiddleware (both its cookie-overflow mint and
//     its refresh branches).
//   - Validation (the choke that also revokes an already-issued token):
//     UnifiedAuthMiddleware's tokenTypeUser arm (the primary choke — every
//     self-contained hub-issued user JWT passes through it) and its
//     tokenTypeUAT arm (PATs), and Server.handleAuthValidate.
//   - Agent delegation: grant issuance refuses a reserved issuer
//     (Server.handleCreateAgentDelegation), and the delegated credential
//     arm (Server.authenticateDelegatedAgentCredential) and exchange
//     (Server.handleExchangeAgentDelegation) refuse, and revoke, a grant
//     whose issuer is reserved; decideAgentDelegation denies it too.
//
// Intentionally NOT checked, because none of them can authenticate as this
// identity or are gated some other way: devAuthMiddleware (mints a token
// only for the fixed dev-user identity, never an external one),
// handlers_test_login (gated behind --enable-test-login, never enabled in
// production), and the a2a-bridge's synthetic service token (server.go,
// an internal token that never carries an external identity's email).
//
// Stating the covered and excluded sites here makes the guard set auditable
// by checking this list against the code, rather than by a reachability
// argument for each new call site.
//
// Comparison trims surrounding whitespace and is case-insensitive on both
// sides. Returns false whenever platformAuthSA is empty, so the check is
// inert on hubs that do not configure a transport service account (the
// common case).
func isReservedPlatformIdentity(email, platformAuthSA string) bool {
	platformAuthSA = strings.TrimSpace(platformAuthSA)
	if platformAuthSA == "" {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(email), platformAuthSA)
}

// parseTrustedProxies parses a list of IP addresses and CIDR ranges.
func parseTrustedProxies(proxies []string) []*net.IPNet {
	var nets []*net.IPNet
	for _, p := range proxies {
		// Try parsing as CIDR
		_, ipNet, err := net.ParseCIDR(p)
		if err == nil {
			nets = append(nets, ipNet)
			continue
		}
		// Try parsing as single IP
		ip := net.ParseIP(p)
		if ip != nil {
			// Convert to /32 or /128 CIDR
			var mask net.IPMask
			if ip.To4() != nil {
				mask = net.CIDRMask(32, 32)
			} else {
				mask = net.CIDRMask(128, 128)
			}
			nets = append(nets, &net.IPNet{IP: ip, Mask: mask})
		}
	}
	return nets
}

// isTrustedProxy checks if the request originates from a trusted proxy.
func isTrustedProxy(r *http.Request, trustedNets []*net.IPNet) bool {
	// Get client IP
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return false
	}

	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}

	for _, n := range trustedNets {
		if n.Contains(ip) {
			return true
		}
	}

	return false
}

// agentCredentialIDContextKey stores the credential ID for a validated agent token.
type agentCredentialIDContextKey struct{}

// GetAgentCredentialIDFromContext returns the credential ID for a validated
// agent token, or "" if not set.
func GetAgentCredentialIDFromContext(ctx context.Context) string {
	id, _ := ctx.Value(agentCredentialIDContextKey{}).(string)
	return id
}

// RequireAuth is middleware that ensures a request is authenticated.
// It returns 401 if no identity is present in the context.
func RequireAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if GetIdentityFromContext(r.Context()) == nil {
			writeError(w, http.StatusUnauthorized, ErrCodeUnauthorized,
				"authentication required", nil)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// RequireUserAuth is middleware that ensures a request is from an authenticated user.
// It returns 401 if no user identity is present in the context.
func RequireUserAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if GetUserIdentityFromContext(r.Context()) == nil {
			writeError(w, http.StatusUnauthorized, ErrCodeUnauthorized,
				"user authentication required", nil)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// RequireRole is middleware that ensures the authenticated user has the required role.
func RequireRole(roles ...string) func(http.Handler) http.Handler {
	roleSet := make(map[string]bool)
	for _, r := range roles {
		roleSet[r] = true
	}

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			user := GetUserIdentityFromContext(r.Context())
			if user == nil {
				writeError(w, http.StatusUnauthorized, ErrCodeUnauthorized,
					"authentication required", nil)
				return
			}

			if !roleSet[user.Role()] {
				writeError(w, http.StatusForbidden, ErrCodeForbidden,
					"insufficient permissions", nil)
				return
			}

			next.ServeHTTP(w, r)
		})
	}
}

// ---- Proxy user resolution cache ----

const proxyUserCacheTTL = 60 * time.Second

// proxyUserCacheEntry holds a cached provisioned user identity.
type proxyUserCacheEntry struct {
	identity  UserIdentity
	expiresAt time.Time
}

// ProxyUserCache is a short-TTL cache keyed by verified email wrapping the
// provisionUser store lookup. The JWT signature verification still runs every
// request; only the store round-trip is cached.
type ProxyUserCache struct {
	mu    sync.RWMutex
	epoch uint64
	cache map[string]*proxyUserCacheEntry
}

// NewProxyUserCache creates a new proxy user resolution cache.
func NewProxyUserCache() *ProxyUserCache {
	return &ProxyUserCache{
		cache: make(map[string]*proxyUserCacheEntry),
	}
}

func normalizeProxyUserCacheKey(email string) string {
	return strings.ToLower(strings.TrimSpace(email))
}

// Epoch returns the current monotonic invalidation epoch.
func (c *ProxyUserCache) Epoch() uint64 {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.epoch
}

// Get returns a cached user identity if present and not expired.
func (c *ProxyUserCache) Get(email string) (UserIdentity, bool) {
	identity, _, ok := c.GetWithEpoch(email)
	return identity, ok
}

// GetWithEpoch returns a cached user identity if present and not expired,
// along with the cache's current invalidation epoch observed under the lock.
// Callers that fall back to loading from the store on a miss should pass the
// returned epoch to SetIfEpoch so a concurrent InvalidateEmail or Clear
// prevents a stale read from repopulating the cache.
func (c *ProxyUserCache) GetWithEpoch(email string) (UserIdentity, uint64, bool) {
	key := normalizeProxyUserCacheKey(email)
	if key == "" {
		return nil, c.Epoch(), false
	}
	c.mu.RLock()
	epoch := c.epoch
	entry, ok := c.cache[key]
	if !ok {
		c.mu.RUnlock()
		return nil, epoch, false
	}
	if time.Now().After(entry.expiresAt) {
		c.mu.RUnlock()
		c.mu.Lock()
		epoch = c.epoch
		if entry, ok = c.cache[key]; ok && time.Now().After(entry.expiresAt) {
			delete(c.cache, key)
		}
		c.mu.Unlock()
		return nil, epoch, false
	}
	identity := entry.identity
	c.mu.RUnlock()
	return identity, epoch, true
}

// Set stores a user identity in the cache under its normalized email key.
func (c *ProxyUserCache) Set(email string, identity UserIdentity) {
	key := normalizeProxyUserCacheKey(email)
	if key == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cache[key] = &proxyUserCacheEntry{
		identity:  identity,
		expiresAt: time.Now().Add(proxyUserCacheTTL),
	}
}

// SetIfEpoch stores a user identity in the cache only if no invalidation
// (InvalidateEmail or Clear) has occurred since expectedEpoch was read.
// Returns true if the entry was stored.
func (c *ProxyUserCache) SetIfEpoch(email string, identity UserIdentity, expectedEpoch uint64) bool {
	key := normalizeProxyUserCacheKey(email)
	if key == "" {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.epoch != expectedEpoch {
		return false
	}
	c.cache[key] = &proxyUserCacheEntry{
		identity:  identity,
		expiresAt: time.Now().Add(proxyUserCacheTTL),
	}
	return true
}

// InvalidateEmail evicts the cached entry for email (case-insensitively) and
// advances the invalidation epoch so concurrent in-flight lookups do not
// repopulate a stale identity.
func (c *ProxyUserCache) InvalidateEmail(email string) {
	key := normalizeProxyUserCacheKey(email)
	if key == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.epoch++
	delete(c.cache, key)
}

// Clear drops all cached proxy user resolutions and advances the invalidation
// epoch so concurrent in-flight lookups do not repopulate stale identities.
func (c *ProxyUserCache) Clear() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.epoch++
	clear(c.cache)
}

// MakeProxyUserProvisioner creates the ProxyUserProvisioner function that
// wraps provisionUser with the server's short-TTL ProxyUserCache. It converts
// the stored user to the canonical UserIdentity (real UUID/role from the store).
func MakeProxyUserProvisioner(server *Server) func(ctx context.Context, info *ProxyUserInfo) (UserIdentity, error) {
	cache := server.ensureProxyUserCache()

	return func(ctx context.Context, info *ProxyUserInfo) (UserIdentity, error) {
		// Check cache first (keyed by normalized verified email) and capture
		// the invalidation epoch before querying the store so a concurrent
		// InvalidateEmail or Clear prevents caching a stale identity.
		identity, epoch, ok := cache.GetWithEpoch(info.Email)
		if ok {
			return identity, nil
		}

		// Provision: authorize + find-or-create + hub membership
		user, err := server.provisionUser(ctx, &ExternalUserInfo{
			Email:       info.Email,
			DisplayName: info.DisplayName,
		})
		if err != nil {
			return nil, err
		}

		// Build canonical identity from stored user
		identity = NewAuthenticatedUser(
			user.ID,
			user.Email,
			user.DisplayName,
			user.Role,
			string(ClientTypeWeb),
		)

		cache.SetIfEpoch(info.Email, identity, epoch)
		return identity, nil
	}
}

// voiceInboxContext is the only place a Voice read context is bound to an
// identity and credential. It derives a child of the turn context (so
// cancellation and deadlines propagate), sets the admitted snapshot's exact
// identity, then records the credential kind: ContextWithCredentialContext
// captures the identity current at that moment, so RequestCredentialBindsIdentity
// holds by construction. No scopes, boundary, project or token caveats are set.
// It lives with the authentication middleware because only those files may
// record a request credential context. It has a single caller (readInbox in
// deps_voice.go); a source-scan test enforces that.
func voiceInboxContext(parent context.Context, snap hubvoice.AuthSnapshot) context.Context {
	id, _ := snap.Identity.(principal.Identity)
	ctx := contextWithIdentity(parent, id)
	return contextWithCredentialContext(ctx, principal.CredentialContext{Kind: principalKindFromSnapshot(snap.CredentialKind)})
}

func principalKindFromSnapshot(k hubvoice.CredentialKind) principal.CredentialKind {
	switch k {
	case hubvoice.CredentialKindDev:
		return CredentialKindDev
	case hubvoice.CredentialKindInteractive:
		return CredentialKindInteractive
	}
	return ""
}
