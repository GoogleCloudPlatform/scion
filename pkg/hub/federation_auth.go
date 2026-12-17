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
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// FederationTokenHeader is the HTTP header carrying federation OIDC identity tokens.
const FederationTokenHeader = "X-Scion-Federation-Token"

// DefaultFederationScopes is the scope set granted to federated agents when
// no per-issuer default_scopes are configured. agent:log:append is not in
// it: agent.log_append is Reserved, since no handler checks it.
var DefaultFederationScopes = []AgentTokenScope{
	ScopeAgentStatusUpdate,
}

// FederationAuthenticator validates OIDC identity tokens from trusted external issuers.
type FederationAuthenticator struct {
	issuers    map[string]*issuerEntry
	algorithms []jose.SignatureAlgorithm
	log        *slog.Logger
}

// issuerEntry holds the configuration and JWKS cache for a single trusted issuer.
type issuerEntry struct {
	// config is the resolved configuration: ExpectedAudience falls back to
	// oidcIssuerURL when the operator left it empty. Authenticate uses this
	// copy, because federation tokens from a hub-type issuer are expected to
	// validate against the Hub's own OIDC issuer URL by default.
	config config.TrustedIssuerConfig
	// rawConfig is the configuration exactly as configured, with no fallback
	// applied. IssuerConfig returns this copy: callers that gate a feature on
	// "was expected_audience actually set" (e.g. the external-bearer path)
	// must see an empty ExpectedAudience as empty, not silently
	// replaced by the Hub's unrelated OIDC issuer URL.
	rawConfig config.TrustedIssuerConfig
	cache     *jwksCache
}

// federationClaims is the claims shape for inbound federation OIDC identity tokens.
// Separate from OIDCIdentityTokenClaims (outbound) to maintain trust boundary separation.
type federationClaims struct {
	jwt.Claims
	ProjectID     string   `json:"project_id,omitempty"`
	AgentName     string   `json:"agent_name,omitempty"`
	Ancestry      []string `json:"ancestry,omitempty"`
	RootUser      string   `json:"root_user,omitempty"`
	Email         string   `json:"email,omitempty"`
	EmailVerified *bool    `json:"email_verified,omitempty"` // nil when the token has no email_verified claim
	Name          string   `json:"name,omitempty"`
	// TokenKind is the scion_token_kind claim a Scion hub sets on the
	// tokens it signs ("user" or "agent"). Tokens from hubs that predate
	// the claim carry none. Read only for issuer_type hub.
	TokenKind string `json:"scion_token_kind,omitempty"`
	RunID     string `json:"run_id,omitempty"`
	Template  string `json:"template,omitempty"`
	Role      string `json:"role,omitempty"`
	Broker    string `json:"broker,omitempty"`
}

// FederationAuthOptions holds per-request inputs to
// FederationAuthenticator.AuthenticateWithOptions that do not come from the
// federation configuration.
type FederationAuthOptions struct {
	// AcceptHubUserTokens is true when this hub accepts user access
	// credentials from peer hubs at all (the federation.project_visitors
	// experiment). When false, a hub issuer's user-kind credential is refused
	// whatever the issuer's accept_user_tokens says.
	AcceptHubUserTokens bool
	// PlatformAuthSA is this hub's platform service account email
	// (AuthConfig.PlatformAuthSA). A federated identity whose email is that
	// account is refused (federationPrincipalRefusal). Empty leaves that
	// part of the check inert.
	PlatformAuthSA string
	// DriverPrincipals is this hub's proxy driver principal set
	// (AuthConfig.DriverPrincipals). A federated identity whose email is
	// one of them is refused (federationPrincipalRefusal). Empty leaves
	// that part of the check inert.
	DriverPrincipals driverPrincipalSet
}

// isGoogleUserIssuerMissingAudience reports whether issuer is the Google
// issuer, configured as issuer_type "user", with an empty expected_audience:
// the exact shape that leaves the external-bearer path permanently disabled
// for it (googleTrust, auth_external_bearer.go). It checks
// issuer.ExpectedAudience as configured (the caller's local variable, before
// the oidcIssuerURL fallback below resolves it to something non-empty),
// matching what IssuerConfig later reports and what googleTrust actually
// gates on. Pure and side-effect-free by design: NewFederationAuthenticator
// only turns a "true" result into a logged warning once the whole config has
// been accepted, never per issuer inline, so a later issuer's failure can't
// leave behind a warning about a config that never took effect.
func isGoogleUserIssuerMissingAudience(issuer config.TrustedIssuerConfig, normalizedIssuerURL string) bool {
	if normalizedIssuerURL != googleIssuerHTTPS && normalizedIssuerURL != googleIssuerBare {
		return false
	}
	return IssuerType(issuer.IssuerType) == IssuerTypeUser && issuer.ExpectedAudience == ""
}

// NewFederationAuthenticator creates a FederationAuthenticator from the given config.
// oidcIssuerURL is this hub's own OIDC issuer URL, used as the default expected audience.
// httpClient is used for JWKS endpoint fetches. The caller should configure
// CheckRedirect to return http.ErrUseLastResponse to prevent open-redirect attacks.
// mode is the server mode (e.g. "workstation", "dev", "hosted"); non-dev/workstation
// modes reject HTTP issuer URLs for security.
func NewFederationAuthenticator(cfg config.FederationConfig, oidcIssuerURL string,
	httpClient *http.Client, mode string, log *slog.Logger) (*FederationAuthenticator, error) {

	// Validate config.
	if errs := cfg.Validate(); len(errs) > 0 {
		msgs := make([]string, len(errs))
		for i, e := range errs {
			msgs[i] = e.Error()
		}
		return nil, fmt.Errorf("federation config validation failed: %s", strings.Join(msgs, "; "))
	}

	issuers := make(map[string]*issuerEntry, len(cfg.TrustedIssuers))

	// Collected here and only logged once every issuer in cfg has been
	// accepted (just before the final return): logging inline, issuer by
	// issuer, would log a warning for an earlier, disabled-shaped issuer
	// even when a later issuer in the same config fails and the whole
	// rebuild is discarded (operational_settings.go keeps the old config on
	// error) — a warning about a config that never took effect.
	var disabledExternalBearerIssuerURLs []string

	for _, issuer := range cfg.TrustedIssuers {
		// Normalize issuer URL by trimming trailing slashes for consistent map lookup.
		normalizedIssuer := strings.TrimRight(issuer.IssuerURL, "/")

		if isGoogleUserIssuerMissingAudience(issuer, normalizedIssuer) {
			disabledExternalBearerIssuerURLs = append(disabledExternalBearerIssuerURLs, issuer.IssuerURL)
		}

		// Fix 2: In hosted mode (not workstation, not dev), reject HTTP issuer URLs.
		if mode != "workstation" && mode != "dev" {
			u, err := url.Parse(normalizedIssuer)
			if err != nil {
				return nil, fmt.Errorf("invalid issuer_url %q: %v", issuer.IssuerURL, err)
			}
			if u.Scheme == "http" {
				return nil, fmt.Errorf("issuer_url %q uses http, which is not allowed in %q mode (HTTPS required)", issuer.IssuerURL, mode)
			}
		}

		// Resolve JWKS URL with 3-tier resolution:
		// 1. Explicit jwks_url config (always wins)
		// 2. Non-hub: OIDC discovery ({iss}/.well-known/openid-configuration -> jwks_uri)
		// 3. Hub: derive {iss}/.well-known/jwks.json (existing convention)
		jwksURL := issuer.JWKSURL
		if jwksURL == "" {
			issuerType := IssuerType(issuer.IssuerType)
			if issuerType == "" {
				issuerType = IssuerTypeHub
			}
			if issuerType != IssuerTypeHub {
				requireHTTPS := mode != "dev" && mode != "workstation"
				discovered, err := discoverJWKSURL(issuer.IssuerURL, httpClient, requireHTTPS)
				if err != nil {
					return nil, fmt.Errorf("federation: issuer %q: jwks_url not configured and OIDC discovery failed: %w", issuer.IssuerURL, err)
				}
				jwksURL = discovered
			} else {
				// Hub convention: derive from issuer URL
				jwksURL = strings.TrimRight(issuer.IssuerURL, "/") + "/.well-known/jwks.json"
			}
		}

		// Resolve expected audience: fall back to this hub's OIDC issuer URL.
		expectedAud := issuer.ExpectedAudience
		if expectedAud == "" {
			expectedAud = oidcIssuerURL
		}
		if expectedAud == "" {
			return nil, fmt.Errorf("issuer %q: expected_audience is empty and no oidcIssuerURL provided", issuer.IssuerURL)
		}

		// rawCfg preserves ExpectedAudience exactly as configured (possibly
		// empty); resolvedCfg carries the oidcIssuerURL fallback used by
		// Authenticate. See issuerEntry's field docs.
		rawCfg := issuer
		resolvedCfg := issuer
		resolvedCfg.ExpectedAudience = expectedAud

		// Create a jwksCache with configurable intervals.
		cache := &jwksCache{
			url:              jwksURL,
			client:           httpClient,
			refreshInterval:  cfg.Cache.RefreshInterval,
			debounceInterval: cfg.Cache.DebounceInterval,
		}

		issuers[normalizedIssuer] = &issuerEntry{
			config:    resolvedCfg,
			rawConfig: rawCfg,
			cache:     cache,
		}
	}

	// Build algorithms list: default to RS256 if none configured.
	var algorithms []jose.SignatureAlgorithm
	if len(cfg.Algorithms) == 0 {
		algorithms = []jose.SignatureAlgorithm{jose.RS256}
	} else {
		algorithms = make([]jose.SignatureAlgorithm, len(cfg.Algorithms))
		for i, alg := range cfg.Algorithms {
			algorithms[i] = jose.SignatureAlgorithm(alg)
		}
	}

	// Only now, with every issuer in cfg accepted, log the collected
	// warnings: this whole config is what takes effect, so every warning
	// logged here describes a state that is actually live.
	for _, issuerURL := range disabledExternalBearerIssuerURLs {
		log.Warn("external-bearer path disabled for this issuer: issuer_type is \"user\" but expected_audience is empty",
			"issuer_url", issuerURL)
	}

	return &FederationAuthenticator{
		issuers:    issuers,
		algorithms: algorithms,
		log:        log,
	}, nil
}

// IssuerConfig returns the trusted issuer configuration for issuerURL
// (trailing slashes ignored) and whether such an issuer is configured.
// ExpectedAudience reflects the operator's configuration exactly — it is
// empty when expected_audience was left unset, even for issuer types (hub)
// where Authenticate itself falls back to the Hub's OIDC issuer URL. Callers
// that need the resolved-for-federation audience should use Authenticate;
// callers gating a feature on "was an audience actually configured" (e.g.
// external-bearer's googleTrust) should use this accessor.
func (a *FederationAuthenticator) IssuerConfig(issuerURL string) (config.TrustedIssuerConfig, bool) {
	entry, ok := a.issuers[strings.TrimRight(issuerURL, "/")]
	if !ok {
		return config.TrustedIssuerConfig{}, false
	}
	return entry.rawConfig, true
}

// Authenticate is a convenience wrapper over AuthenticateWithOptions, the
// single acceptance point for federation credentials: it passes the options
// on and adds nothing of its own. At most one FederationAuthOptions is
// expected; with none it uses the zero options, which refuse user-kind
// credentials from hub issuers and leave the platform service account and
// proxy driver principal parts of the principal check inert. Every other
// check of AuthenticateWithOptions, including federationPrincipalRefusal,
// runs either way.
func (a *FederationAuthenticator) Authenticate(tokenString string, opts ...FederationAuthOptions) (FederatedIdentity, error) {
	return a.AuthenticateWithOptions(tokenString, federationAuthOptionsArg(opts))
}

// federationAuthOptionsArg returns the options passed to Authenticate: the
// first one, or the zero options when none is passed.
func federationAuthOptionsArg(opts []FederationAuthOptions) FederationAuthOptions {
	if len(opts) == 0 {
		return FederationAuthOptions{}
	}
	return opts[0]
}

// AuthenticateWithOptions validates a federation OIDC identity token and
// returns the authenticated FederatedIdentity on success. It is the single
// acceptance point for federation credentials: every caller, including the
// Authenticate wrapper, verifies through it, and it runs the principal check
// (federationPrincipalRefusal) last.
//
// For an issuer with issuer_type hub, the token's scion_token_kind claim
// selects the identity (see extractHubTokenIdentity): "agent", or no kind
// (tokens from hubs that predate the claim), yields a
// FederatedAgentIdentity exactly as before the claim existed; "user" yields
// a FederatedUserIdentity only when opts.AcceptHubUserTokens and the
// issuer's accept_user_tokens are both true. The issuer configuration is the
// one this authenticator was built from, which the server replaces on every
// federation configuration reload, so a changed flag applies to the next
// request.
func (a *FederationAuthenticator) AuthenticateWithOptions(tokenString string, opts FederationAuthOptions) (FederatedIdentity, error) {
	// 1. Parse JWT with algorithm pinning — rejects wrong algorithms at parse time.
	tok, err := jwt.ParseSigned(tokenString, a.algorithms)
	if err != nil {
		return nil, fmt.Errorf("federation: failed to parse JWT: %w", err)
	}

	// 2. Extract kid from JWT header.
	if len(tok.Headers) == 0 {
		return nil, fmt.Errorf("federation: JWT has no headers")
	}
	kid := tok.Headers[0].KeyID
	if kid == "" {
		return nil, fmt.Errorf("federation: JWT has no kid")
	}

	// 3. Extract unverified issuer to look up the correct key set.
	var unverified federationClaims
	if err := tok.UnsafeClaimsWithoutVerification(&unverified); err != nil {
		return nil, fmt.Errorf("federation: failed to peek at claims: %w", err)
	}

	// 4. Look up issuer (normalize trailing slashes for consistent matching).
	normalizedIssuer := strings.TrimRight(unverified.Issuer, "/")
	entry, ok := a.issuers[normalizedIssuer]
	if !ok {
		return nil, fmt.Errorf("federation: untrusted issuer %q", unverified.Issuer)
	}

	// 5. Fetch public key via JWKS cache.
	key, err := entry.cache.GetKey(kid)
	if err != nil {
		return nil, fmt.Errorf("federation: JWKS key lookup failed for kid %q: %w", kid, err)
	}

	// 6. Verify signature and extract verified claims.
	var claims federationClaims
	if err := tok.Claims(key, &claims); err != nil {
		return nil, fmt.Errorf("federation: JWT signature verification failed: %w", err)
	}

	// 7. Validate standard claims (iss, aud, exp, nbf with clock skew).
	expectedAud := entry.config.ExpectedAudience
	now := time.Now()

	// Normalize issuer for comparison (handles trailing slash differences).
	claims.Issuer = strings.TrimRight(claims.Issuer, "/")

	expected := jwt.Expected{
		Issuer:      strings.TrimRight(entry.config.IssuerURL, "/"),
		AnyAudience: jwt.Audience{expectedAud},
		Time:        now,
	}
	// Apply clock skew tolerance.
	if err := claims.ValidateWithLeeway(expected, iapClockSkew); err != nil {
		return nil, fmt.Errorf("federation: claims validation failed: %w", err)
	}

	// 8. Extract identity based on issuer type.
	issuerType := IssuerType(entry.config.IssuerType)
	if issuerType == "" {
		issuerType = IssuerTypeHub
	}

	// Build scopes.
	scopes := DefaultFederationScopes
	if len(entry.config.DefaultScopes) > 0 {
		scopes = make([]AgentTokenScope, len(entry.config.DefaultScopes))
		for i, s := range entry.config.DefaultScopes {
			scopes[i] = AgentTokenScope(s)
		}
	} else if issuerType != IssuerTypeHub {
		// Non-hub issuers default to empty scopes (zero-trust).
		scopes = nil
	}

	var identity FederatedIdentity
	switch issuerType {
	case IssuerTypeHub:
		identity, err = extractHubTokenIdentity(&claims, entry.config, scopes, opts)
	case IssuerTypeServiceAccount:
		identity, err = extractServiceAccountClaims(&claims, entry.config, scopes)
	case IssuerTypeUser:
		identity, err = extractUserClaims(&claims, entry.config, scopes)
	default:
		return nil, fmt.Errorf("federation: unknown issuer type %q", issuerType)
	}
	if err != nil {
		return nil, err
	}

	// 9. Apply issuer constraints based on type. A hub issuer's user
	// access credential carries no agent claims; extractHubUserClaims has
	// already applied its constraints (allowed_emails, allowed_domains), so
	// the agent constraints below apply to agent tokens only.
	_, hubUser := identity.(*FederatedUserIdentity)
	switch {
	case issuerType == IssuerTypeHub && hubUser:
		// Constrained in extractHubUserClaims.
	case issuerType == IssuerTypeHub:
		if len(entry.config.AllowedProjects) > 0 {
			if !contains(entry.config.AllowedProjects, claims.ProjectID) {
				return nil, fmt.Errorf("federation: project %q not in allowed_projects", claims.ProjectID)
			}
		}
		if len(entry.config.AllowedRootUsers) > 0 {
			if !contains(entry.config.AllowedRootUsers, claims.RootUser) {
				return nil, fmt.Errorf("federation: root_user %q not in allowed_root_users", claims.RootUser)
			}
			// Phase 1G security fix 2: validate EVERY element in the ancestry
			// array against allowed_root_users. Without this, a federated token
			// could name arbitrary local principals in its ancestry chain.
			for _, ancestorID := range claims.Ancestry {
				if !contains(entry.config.AllowedRootUsers, ancestorID) {
					return nil, fmt.Errorf("federation: ancestry element %q not in allowed_root_users", ancestorID)
				}
			}
		}
	case issuerType == IssuerTypeServiceAccount, issuerType == IssuerTypeUser:
		if len(entry.config.AllowedEmails) > 0 {
			var email string
			if sid, ok := identity.(*FederatedServiceIdentity); ok {
				email = sid.Email()
			} else if uid, ok := identity.(*FederatedUserIdentity); ok {
				email = uid.Email()
			}
			if email == "" || !matchesAllowedEmails(entry.config.AllowedEmails, email) {
				return nil, fmt.Errorf("federation: email %q not in allowed_emails", email)
			}
		}
		// allowed_domains applies to user identities, as on the external
		// bearer path and in extractHubUserClaims: an empty list adds no
		// constraint, the domain match is exact and case-insensitive, and
		// an email domainOf cannot parse is refused. A service account
		// identity is not subject to it.
		if uid, ok := identity.(*FederatedUserIdentity); ok && len(entry.config.AllowedDomains) > 0 {
			domain, parsed := domainOf(uid.Email())
			if !parsed || !containsFold(entry.config.AllowedDomains, domain) {
				return nil, fmt.Errorf("federation: email domain of %q not in allowed_domains", uid.Email())
			}
		}
	}

	// 10. Refuse principals that are not people, whatever the claims say
	// (federationPrincipalRefusal).
	if reason := federationPrincipalRefusal(identity, opts); reason != "" {
		return nil, fmt.Errorf("federation: %s", reason)
	}

	a.log.Debug("federation token validated",
		"issuer", identity.IssuerURL(),
		"type", identity.Type(),
		"id", identity.ID(),
	)

	return identity, nil
}

// federationPrincipalRefusal is the principal check every federation
// credential passes before it is accepted. It returns a non-empty reason
// when the verified identity must be refused, and "" otherwise.
//
// Invariant (ptone/scion#5080): every endpoint that accepts federation
// credentials refuses test identities and this hub's transport identities,
// whatever the credential's own claims say (its kind, its email_verified,
// the issuer's flags). AuthenticateWithOptions is the only place a
// federation credential is verified, and it runs this check last, so every
// route that accepts one inherits it. TestFederationPrincipalCheckCensus
// fails when a new place accepts federation credentials without it.
//
// The receiving hub knows only the claims, so the check reads the email of
// identities that carry one (user and service account identities; an agent
// identity has none):
//   - an email in a reserved test identity domain
//     (store.IsReservedTestIdentityEmail);
//   - an email of the federated account synthetic shape
//     (store.IsFederatedSyntheticEmail);
//   - a transport identity of this hub: its platform service account or
//     one of its proxy driver principals (AuthConfig.isTransportIdentity
//     with opts.PlatformAuthSA and opts.DriverPrincipals), the same
//     predicate every user-facing path of the hub checks.
//
// A peer hub's own transport identities are not known here;
// extractHubUserClaims refuses any email in the gserviceaccount.com domain
// on a peer hub user access credential.
func federationPrincipalRefusal(identity FederatedIdentity, opts FederationAuthOptions) string {
	var email string
	switch id := identity.(type) {
	case *FederatedUserIdentity:
		email = id.Email()
	case *FederatedServiceIdentity:
		email = id.Email()
	default:
		return ""
	}
	transport := AuthConfig{PlatformAuthSA: opts.PlatformAuthSA, DriverPrincipals: opts.DriverPrincipals}
	switch {
	case store.IsReservedTestIdentityEmail(email):
		return "credential names a test identity"
	case store.IsFederatedSyntheticEmail(email):
		return "credential names a federated account address"
	case transport.isTransportIdentity(email):
		return "credential names a transport identity of this hub"
	}
	return ""
}

// extractHubTokenIdentity builds the identity for a token from an issuer
// with issuer_type hub, by its scion_token_kind claim:
//   - "agent", or no kind (tokens from hubs that predate the claim): a
//     FederatedAgentIdentity through extractHubClaims, exactly as before the
//     claim existed;
//   - "user": a FederatedUserIdentity through extractHubUserClaims, only
//     when opts.AcceptHubUserTokens and the issuer's accept_user_tokens are
//     both true;
//   - any other value is refused.
//
// Every refusal is an error, which the auth middleware answers like any
// other verification failure (401 "invalid federation token").
func extractHubTokenIdentity(claims *federationClaims, issuerCfg config.TrustedIssuerConfig,
	scopes []AgentTokenScope, opts FederationAuthOptions) (FederatedIdentity, error) {
	switch claims.TokenKind {
	case "", tokenKindAgent:
		return extractHubClaims(claims, issuerCfg, scopes)
	case tokenKindUser:
		if !opts.AcceptHubUserTokens {
			return nil, fmt.Errorf("federation: user access credentials from hub issuers are not accepted")
		}
		if !issuerCfg.AcceptUserTokens {
			return nil, fmt.Errorf("federation: issuer %q does not have accept_user_tokens", claims.Issuer)
		}
		return extractHubUserClaims(claims, issuerCfg)
	default:
		return nil, fmt.Errorf("federation: unknown scion_token_kind %q", claims.TokenKind)
	}
}

// hasHubAgentClaims reports whether claims carry any claim of a hub agent
// identity token (project_id, agent_name, ancestry, root_user, run_id,
// template, role, broker).
func hasHubAgentClaims(claims *federationClaims) bool {
	if claims == nil {
		return false
	}
	return claims.ProjectID != "" ||
		claims.AgentName != "" ||
		len(claims.Ancestry) > 0 ||
		claims.RootUser != "" ||
		claims.RunID != "" ||
		claims.Template != "" ||
		claims.Role != "" ||
		claims.Broker != ""
}

// extractHubUserClaims builds the FederatedUserIdentity for a user access
// credential (scion_token_kind "user") from a hub issuer that accepts them.
// The credential must carry a subject, an email with email_verified true,
// and no agent claim; the email must not be in the gserviceaccount.com
// domain (isServiceAccountDomainEmail), and must pass the issuer's
// allowed_emails and allowed_domains (exact, case-insensitive domain match).
// The identity gets no scopes: the issuer's default_scopes are agent scopes.
// Its role is "viewer", as for a user issuer without a default_role.
func extractHubUserClaims(claims *federationClaims, issuerCfg config.TrustedIssuerConfig) (FederatedIdentity, error) {
	if hasHubAgentClaims(claims) {
		return nil, fmt.Errorf("federation: user access credential carries agent claims")
	}
	if claims.Subject == "" {
		return nil, fmt.Errorf("federation: user access credential missing sub claim")
	}
	if claims.Email == "" {
		return nil, fmt.Errorf("federation: user access credential missing email claim")
	}
	if claims.EmailVerified == nil || !*claims.EmailVerified {
		return nil, fmt.Errorf("federation: user access credential email is not verified")
	}
	// A user access credential is for a person: an email in the
	// gserviceaccount.com domain is refused, whatever hub issued it.
	if isServiceAccountDomainEmail(claims.Email) {
		return nil, fmt.Errorf("federation: user access credential names a service account")
	}
	if len(issuerCfg.AllowedEmails) > 0 && !matchesAllowedEmails(issuerCfg.AllowedEmails, claims.Email) {
		return nil, fmt.Errorf("federation: email %q not in allowed_emails", claims.Email)
	}
	if len(issuerCfg.AllowedDomains) > 0 {
		domain, ok := domainOf(claims.Email)
		if !ok || !containsFold(issuerCfg.AllowedDomains, domain) {
			return nil, fmt.Errorf("federation: email domain of %q not in allowed_domains", claims.Email)
		}
	}
	return NewFederatedUserIdentity(
		claims.Issuer, claims.Subject, claims.Email, claims.Name, "viewer", nil,
	), nil
}

// serviceAccountEmailDomain is the domain of Google service account emails.
const serviceAccountEmailDomain = "gserviceaccount.com"

// isServiceAccountDomainEmail reports whether email is in the
// gserviceaccount.com domain or any subdomain of it. The match is the one
// used for the reserved test identity domains: lower-cased, trimmed, a
// trailing dot ignored, and exact domain or subdomain suffix (not a
// substring). It is deliberately broader than isGoogleServiceAccount, which
// the Google credential validator uses and which lists only some subdomains.
func isServiceAccountDomainEmail(email string) bool {
	e := strings.ToLower(strings.TrimSpace(email))
	at := strings.LastIndex(e, "@")
	if at < 0 {
		return false
	}
	d := strings.TrimSuffix(e[at+1:], ".")
	return d == serviceAccountEmailDomain || strings.HasSuffix(d, "."+serviceAccountEmailDomain)
}

// extractHubClaims extracts Scion hub agent claims. This is the existing
// extraction logic moved into a function.
func extractHubClaims(claims *federationClaims, issuerCfg config.TrustedIssuerConfig,
	scopes []AgentTokenScope) (FederatedIdentity, error) {
	if claims.Subject == "" {
		return nil, fmt.Errorf("federation: empty sub claim")
	}
	// Phase 1G security fix 1: ancestry[0] must agree with root_user when
	// ancestry is present. A disagreement means the remote issuer composed
	// an inconsistent token — rootUser and ancestry[0] name different principals.
	if len(claims.Ancestry) > 0 && claims.Ancestry[0] != claims.RootUser {
		return nil, fmt.Errorf("federation: ancestry[0] %q disagrees with root_user %q",
			claims.Ancestry[0], claims.RootUser)
	}
	return NewFederatedAgentIdentity(
		claims.Issuer, claims.Subject, claims.ProjectID,
		claims.AgentName, claims.RootUser, claims.Ancestry, scopes,
	), nil
}

// extractServiceAccountClaims extracts GCP service account and CI OIDC
// workload claims. The subject claim is required; email is optional because CI
// OIDC issuers (such as GitHub Actions) omit it (P7 decision D4).
func extractServiceAccountClaims(claims *federationClaims,
	issuerCfg config.TrustedIssuerConfig, scopes []AgentTokenScope) (FederatedIdentity, error) {
	if claims.Subject == "" {
		return nil, fmt.Errorf("federation: service account token missing sub claim")
	}
	return NewFederatedServiceIdentity(
		claims.Issuer, claims.Subject, claims.Email, scopes,
	), nil
}

// extractUserClaims extracts Firebase/Google user claims.
func extractUserClaims(claims *federationClaims,
	issuerCfg config.TrustedIssuerConfig, scopes []AgentTokenScope) (FederatedIdentity, error) {
	if claims.Subject == "" {
		return nil, fmt.Errorf("federation: user token missing sub claim")
	}
	role := issuerCfg.DefaultRole
	if role == "" || role == "admin" {
		role = "viewer"
	}
	identity := NewFederatedUserIdentity(
		claims.Issuer, claims.Subject, claims.Email, claims.Name, role, scopes,
	)
	identity.emailVerified = claims.EmailVerified
	return identity, nil
}

// matchesAllowedEmails checks if an email matches any pattern in the allowed list.
// Supports exact match and leading-wildcard suffix match (e.g. "*@example.com").
// Note: a bare "*" pattern matches all emails (the suffix after "*" is empty,
// and strings.HasSuffix always returns true for an empty suffix). Use an empty
// AllowedEmails slice instead to express "accept all emails" in configuration.
func matchesAllowedEmails(patterns []string, email string) bool {
	email = strings.ToLower(email)
	for _, pattern := range patterns {
		pattern = strings.ToLower(pattern)
		if strings.HasPrefix(pattern, "*") {
			// Leading-wildcard: match suffix.
			suffix := pattern[1:] // strip the *
			if strings.HasSuffix(email, suffix) {
				return true
			}
		} else {
			// Exact match.
			if pattern == email {
				return true
			}
		}
	}
	return false
}

// contains checks if a string is present in a slice.
func contains(slice []string, s string) bool {
	for _, v := range slice {
		if v == s {
			return true
		}
	}
	return false
}
