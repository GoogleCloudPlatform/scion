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
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"html/template"
	"io"
	"io/fs"
	"log"
	"log/slog"
	mathrand "math/rand/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/httpcompress"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/authctx"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/eventstreams"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/googleid"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/multiidentity"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/keyring"
	"github.com/GoogleCloudPlatform/scion/pkg/observability/ssemetrics"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/util/logging"
	"github.com/GoogleCloudPlatform/scion/pkg/util/logging/loglevel"
	"github.com/GoogleCloudPlatform/scion/pkg/version"
	"github.com/GoogleCloudPlatform/scion/pkg/webassets"
	"github.com/GoogleCloudPlatform/scion/web"
	"github.com/google/uuid"
	"github.com/gorilla/securecookie"
	"github.com/gorilla/sessions"
	"golang.org/x/net/http2"
	//nolint:staticcheck // h2c is kept for local cleartext HTTP/2 support.
	"golang.org/x/net/http2/h2c"
)

// HealthProvider is a function that returns the health info for a component.
// The returned value is serialized as a JSON sub-object in the composite
// health response. The concrete type is intentionally left as interface{}
// so that the web server does not import hub or runtimebroker types directly.
type HealthProvider func(ctx context.Context) interface{}

// WebHealthInfo holds the web server's own health information.
type WebHealthInfo struct {
	Status          string `json:"status"`
	AssetsDir       string `json:"assetsDir"`
	AssetsEmbedded  bool   `json:"assetsEmbedded"`
	WebAssetsCommit string `json:"webAssetsCommit,omitempty"`
}

// CompositeHealthResponse is the top-level health response returned by the
// web server's /healthz endpoint. It includes backward-compatible top-level
// fields (status, version, scionVersion, uptime) plus per-component sub-objects.
type CompositeHealthResponse struct {
	// Status must stay the first field: shell health checks
	// (scripts/starter-hub/gce-start-hub.sh, scripts/single-node-vm/deploy.sh)
	// read the top-level status by matching the body prefix {"status":"...".
	Status       string      `json:"status"`
	Version      string      `json:"version"`
	ScionVersion string      `json:"scionVersion"`
	Uptime       string      `json:"uptime,omitempty"`
	Web          interface{} `json:"web"`
	Hub          interface{} `json:"hub,omitempty"`
	Broker       interface{} `json:"broker,omitempty"`
}

// webSessionName is the cookie name for web sessions.
const webSessionName = "scion_sess"

// webLogSubsystem is the log component name for the web server. Its level
// (see pkg/util/logging/loglevel) controls per-request logging.
const webLogSubsystem = "hub.web"

// Session key constants for storing values in the gorilla session map.
const (
	sessKeyUserID    = "uid"
	sessKeyUserEmail = "email"
	// sessKeyUserName is a login-time display-name hint stored in the session
	// cookie. It is not rewritten on PATCH /api/v1/users/{id}; readers (/auth/me,
	// prefetchPageData, JWT middleware) prefer the authoritative users row.
	sessKeyUserName          = "name"
	sessKeyUserAvatar        = "avatar"
	sessKeyUserRole          = "role"
	sessKeyReturnTo          = "returnTo"
	sessKeyOAuthState        = "oauthState"
	sessKeyHubAccessToken    = "hubAccessToken"
	sessKeyHubRefreshToken   = "hubRefreshToken"
	sessKeyHubTokenExpiry    = "hubTokenExpiry"
	sessKeySessionGeneration = "sessGen"
	sessKeyViewAsMember      = "vam"
	sessKeyLoginIdentityID   = "lid"
	sessKeyLoginEmail        = "lemail"
	sessKeyLoginHD           = "lhd"
	sessKeyAuthTime          = "authTime"
)

// sessionLoginFields extracts the login-identity metadata stored in a web
// session cookie.
func sessionLoginFields(session *sessions.Session) (loginID, loginEmail, loginHD string, authTime int64) {
	if session == nil {
		return "", "", "", 0
	}
	loginID = sessionString(session, sessKeyLoginIdentityID)
	loginEmail = sessionString(session, sessKeyLoginEmail)
	loginHD = sessionString(session, sessKeyLoginHD)
	authTime, _ = session.Values[sessKeyAuthTime].(int64)
	return loginID, loginEmail, loginHD, authTime
}

// webMultiIdentityEnabled reports whether hub.multi_identity is enabled on the
// Hub backing ws. Defaults to false (fail-closed) when no experiment provider
// is configured.
func webMultiIdentityEnabled(ws *WebServer) bool {
	if ws == nil {
		return false
	}
	p, ok := ws.accessSettings.(experimentEnabledProvider)
	return ok && p.experimentEnabled(experiments.HubMultiIdentity)
}

// webUserContextKey is the key for storing the web session user in the request context.
type webUserContextKey struct{}

// dbUserContextKey is the key for storing the authoritative store.User in the
// request context. sessionAuthMiddleware populates this after the session-
// generation check so that downstream middleware (e.g. suspendedUserMiddleware)
// can reuse it instead of issuing a duplicate DB lookup.
type dbUserContextKey struct{}

// webSessionUser represents an authenticated user from the web session.
type webSessionUser struct {
	UserID       string `json:"id"`
	Email        string `json:"email"`
	Name         string `json:"displayName"`
	AvatarURL    string `json:"avatarUrl,omitempty"`
	Role         string `json:"role,omitempty"`
	ViewAsMember bool   `json:"viewAsMember,omitempty"`

	// Preferences is populated only by handleAuthMe, from a live store read,
	// never cached on the session. It is nil wherever webSessionUser is
	// built or read for purposes other than that response.
	Preferences *store.UserPreferences `json:"preferences,omitempty"`

	// SCIMManaged is populated only by handleAuthMe, from a live store read,
	// so the profile settings UI can render display name read-only for
	// SCIM-managed accounts without waiting for a 409 Conflict.
	SCIMManaged bool `json:"scimManaged,omitempty"`

	// TestIdentity is set only by handleAuthMe, for a valid test identity
	// web session (ptone/scion#4240, WS1).
	TestIdentity *webTestIdentityInfo `json:"testIdentity,omitempty"`

	// storedRole holds the session's real (unclamped) role from sessKeyUserRole.
	// Unexported so it is never serialized to JSON; only RealByDesign gates
	// (such as adminModeWebMiddleware, ptone/scion#8648 D4) read it via realRole.
	storedRole string
}

// realRole returns the user's real (stored) role, falling back to Role when
// constructed directly in tests without storedRole.
func (u *webSessionUser) realRole() string {
	if u == nil {
		return ""
	}
	if u.storedRole != "" {
		return u.storedRole
	}
	return u.Role
}

// getWebSessionUser retrieves the web session user from the request context.
func getWebSessionUser(ctx context.Context) *webSessionUser {
	if u, ok := ctx.Value(webUserContextKey{}).(*webSessionUser); ok {
		return u
	}
	return nil
}

// ProfilingSettingsProvider supplies the live profiling switches the web
// shell hands to the client. *Server implements it.
type ProfilingSettingsProvider interface {
	// ReadinessMarksEnabled reports the profiling readiness_marks setting,
	// the same value GET /api/v1/profiling returns.
	ReadinessMarksEnabled() bool
}

// BrandingSettingsProvider supplies the live Hub-wide UI branding snapshot to
// WebServer. *Server implements it.
type BrandingSettingsProvider interface {
	ResolvedBranding() *config.ResolvedBranding
}

// AccessSettingsProvider supplies the operational access settings that can
// change at runtime (e.g. via the admin UI or ApplySnapshot). WebServer
// reads these through the provider instead of holding its own snapshot.
// Implementations must be safe for concurrent use.
type AccessSettingsProvider interface {
	// AdminEmails returns the current list of bootstrap/admin-UI admin emails.
	AdminEmails() []string
	// AuthorizedDomains returns the current list of allowed email domains.
	AuthorizedDomains() []string
	// UserAccessMode returns the current login-time access mode
	// ("open", "domain_restricted", "invite_only").
	UserAccessMode() string
	// DefaultUserRole returns the configured default role for new users
	// ("member", "viewer", or a custom system-scope role name when enabled).
	// Returns "member" when unconfigured.
	DefaultUserRole() string
	// CustomDefaultRoleEnabled reports whether the hub.custom_default_user_role
	// experiment is enabled.
	CustomDefaultRoleEnabled() bool
}

// WebServerConfig holds configuration for the web frontend server.
type WebServerConfig struct {
	// Port is the HTTP port to listen on (default 8080).
	Port int
	// Host is the address to bind to (e.g., "0.0.0.0").
	Host string
	// AssetsDir overrides embedded assets with a filesystem directory.
	// When set, static files are served from this path instead of the embedded FS.
	AssetsDir string
	// SessionSecret is the HMAC key for signing session cookies.
	// Ignored when SigningRing is set.
	SessionSecret string
	// SigningRing, when set, supplies the session cookie keys (a keyring
	// file, ptone/scion#1530): the active generation encodes, every
	// generation decodes, each within its deadlines. Nil uses the legacy
	// adapter over SessionSecret, whose derived keys are unchanged.
	SigningRing *keyring.SigningRing
	// Now is the clock for keyring deadlines (nil: time.Now). A seam for
	// tests; production leaves it nil.
	Now func() time.Time
	// BaseURL is the public URL for OAuth redirects (e.g., "https://scion.example.com").
	BaseURL string
	// DevAuthToken is the dev token; when set, browsers sign in as the dev
	// user from a dev sign-in link (empty = disabled).
	DevAuthToken string
	// AuthMode is the configured human auth mode (server.auth.mode). "proxy"
	// is the only value the code checks: in proxy mode, OAuth providers are
	// not shown and logout behavior changes. Any other value, including ""
	// (the default), "oauth" and "dev", leaves the hub handling
	// authentication itself. Dev auth is enabled separately (DevAuthToken).
	AuthMode string
	// AdminMode restricts access to admin users only (maintenance mode).
	AdminMode bool
	// MaintenanceMessage is the custom message shown during admin mode.
	MaintenanceMessage string
	// EnableTestLogin enables the POST /api/v1/auth/test-login endpoint
	// for integration testing. Disabled by default; must never be enabled
	// in production.
	EnableTestLogin bool
	// EnableDebugEndpoints serves the GET /auth/debug diagnostic endpoint.
	// Disabled by default and independent of the log level. Intended for
	// local development only; the server command refuses it in hosted mode.
	EnableDebugEndpoints bool
	// ProxyAuthenticator verifies proxy-supplied assertions (e.g., IAP JWT).
	// Required when AuthMode == "proxy".
	ProxyAuthenticator ProxyAuthenticator
	// PlatformAuthSA is the hub's configured platform/transport auth service
	// account email (cfg.Auth.Transport.PlatformAuthSA). The web proxy-auth
	// path does not create or authenticate a user account for this identity.
	// Empty when no transport service account is configured.
	PlatformAuthSA string
	// ProxyDriverPrincipals is auth.proxy.driverPrincipals (ptone/scion#4240,
	// phase WS2), the same list the hub validates in New: the exact emails
	// of the browser drivers that may carry test identity web sessions
	// through the proxy. In proxy mode a verified assertion for a driver
	// principal never gets a session of its own (403
	// driver_principal_has_no_session); it is accepted only to redeem a
	// web-login code and as the transport of the test identity web session
	// it redeemed. Empty: test identity web sessions are unavailable behind
	// proxy auth.
	ProxyDriverPrincipals []string
	// ProxyDriverTokenAudience is auth.proxy.driverTokenAudience (WS2): the
	// audience (the IAP OAuth client ID) a driver's Google ID token must
	// carry before a valid test identity web session may take its place on
	// an /api/v1/ request (fixtureSessionBearer). Empty: that never
	// happens.
	ProxyDriverTokenAudience string
	// SSEMaxConnectionAge is the maximum lifetime of an SSE connection before
	// the server proactively closes it so the client can reconnect cleanly,
	// already clamped to the declared platform request timeout
	// (config.EffectiveSSEMaxAge). Each stream gets a +/-20% jitter on top
	// (ptone/scion#5230). Defaults to config.SSEDefaultMaxConnectionAge
	// (10m) when zero or negative.
	SSEMaxConnectionAge time.Duration
	// SSEMaxAgeJitter returns the point u in [0, 1) of a stream's maximum
	// age jitter range (config.JitterLifetime). Nil: math/rand/v2. Tests
	// pin it.
	SSEMaxAgeJitter func() float64
	// SSEHeartbeatInterval is how often the events stream sends a heartbeat
	// event. Defaults to config.SSEDefaultHeartbeatInterval (30s) when zero
	// or negative.
	SSEHeartbeatInterval time.Duration
	// SSEMaxStreamsPerUser is the maximum concurrent events streams one user
	// may hold on this hub instance (ptone/scion#5232). Defaults to
	// config.SSEDefaultMaxStreamsPerUser (8) when zero; negative disables
	// the cap (tests).
	SSEMaxStreamsPerUser int

	// PerfTrace turns on performance tracing for the SSE endpoint
	// (server.hub.perf_trace): connect-time wildcard expansion and subject
	// authorization timings, authorization store-call and decision-audit
	// counts, and delivered-event counts and write time, logged at connect
	// and at close. Off by default; observe only. See perftrace.go.
	PerfTrace bool
	// SlowRequestThreshold is the duration after which an HTTP request is
	// logged as slow. Zero uses logging.DefaultSlowRequestThreshold.
	SlowRequestThreshold time.Duration
}

// WebServer serves the web frontend SPA shell and static assets.
type WebServer struct {
	config         WebServerConfig
	accessSettings AccessSettingsProvider    // live operational settings (nil-safe: falls back to zero values)
	profiling      ProfilingSettingsProvider // live profiling switches (nil: everything off)
	branding       BrandingSettingsProvider  // live Hub-wide branding (nil: DefaultResolvedBranding)
	httpServer     *http.Server
	mux            *http.ServeMux
	assets         fs.FS  // embedded or nil
	assetsDisk     string // filesystem override path, or ""
	shellTmpl      *template.Template
	sessionStore   *sessions.CookieStore
	oauthService   *OAuthService
	store          store.Store
	userTokenSvc   *UserTokenService
	events         EventPublisher              // nil when no publisher configured
	streams        eventstreams.Registry       // open /events streams (ptone/scion#5227)
	hubHandler     http.Handler                // mounted Hub API handler, or nil
	hubShutdown    func(context.Context) error // Hub resource cleanup, or nil
	shutdownMark   shutdownState               // BeginShutdown mark (ptone/scion#5054)
	shutdownHooks  ShutdownHooks               // optional shutdown seams (SetShutdownHooks)
	onListening    func()                      // optional hook once the listener is bound (SetOnListening)
	maintenance    *MaintenanceState           // runtime maintenance mode state (shared with Hub)
	demotionSafe   *atomic.Bool                // shared with Hub; nil-safe (nil = false = don't demote)
	authzService   *AuthzService               // authorization service for SSE subject checks
	hasAssets      bool                        // cached result of asset detection
	startTime      time.Time
	log            *slog.Logger // subsystem logger for hub.web

	// hostRoleGuard is the mounted hub's host-role guard, applied
	// outermost by buildHandler (SetHostRoleGuard), or nil.
	hostRoleGuard func(http.Handler) http.Handler

	// sessionCodecs are sessionStore's codecs, active generation first.
	sessionCodecs []securecookie.Codec
	// signingRing is the ring sessionCodecs came from.
	signingRing *keyring.SigningRing
	// now is the keyring deadline clock (WebServerConfig.Now).
	now func() time.Time

	// testLoginLimiter rate-limits POST /api/v1/auth/test-login per source IP.
	testLoginLimiter *testLoginLimiter

	// devSignIn holds the pending dev sign-in codes (web_devsignin.go);
	// nil unless dev auth is on.
	devSignIn *devSignInCodes

	// testIdentityHub is the hub whose test identity state backs test
	// identity web sessions (SetTestIdentityWebSessions), or nil.
	testIdentityHub *Server
	// viewAsMemberHub is the hub whose policy, audit, and SSE hooks back
	// POST /auth/view-as-member (SetViewAsMemberHub), or nil.
	viewAsMemberHub viewAsMemberHub

	// presenceLogoutHub clears the signing-out user's presence lease across
	// all auth modes including proxy/IAP (ptone/scion#12774, SEC-3).
	presenceLogoutHub presenceLogoutHub
	// multiIdentityHub is the hub backing /auth/link/callback/google
	// (SetMultiIdentityHub), or nil.
	multiIdentityHub *Server
	// testIdentityRedeemLimiter rate-limits POST /auth/test-identity/redeem
	// per source IP, and in proxy mode also per verified proxy assertion
	// email (a separate key, testIdentityRedeemEmailRateKey).
	testIdentityRedeemLimiter *testLoginLimiter
	// proxyDrivers is the normalized ProxyDriverPrincipals set (WS2).
	proxyDrivers driverPrincipalSet
	// driverTokenValidator verifies a driver's Google ID token for the
	// fixture session bearer rule (fixtureSessionBearer). Built in
	// NewWebServer when ProxyDriverTokenAudience is set; tests replace it
	// with SetDriverTokenValidator.
	driverTokenValidator GoogleCredentialValidator
	// testIdentityKinds caches, per user ID, whether the user's row is a
	// test identity row (kind test_fixture or a reserved-domain email),
	// for classifyTestIdentitySession's fast path; see the soundness note
	// there.
	testIdentityKinds webTestIdentityKindCache

	// fingerprintedAssets holds the request paths (/assets/x-<hash>.js) of
	// the files Vite fingerprinted, read from its build manifest when assets
	// are detected (see fingerprintedAssetsFromManifest). It is built before
	// the server starts serving and only read afterwards, so it needs no lock.
	fingerprintedAssets map[string]bool

	// staticIndex serves static assets with precompressed variants and
	// ETags (pkg/webassets); see staticAssets in web_static_index.go.
	staticIndex staticAssetIndex

	// shellModulePreloads holds the request paths the SPA shell hints with
	// <link rel="modulepreload"> (see shellModulePreloadsFromManifest).
	// Like fingerprintedAssets it is built before serving starts and only
	// read afterwards.
	shellModulePreloads []string

	// Dedicated request logger (nil = disabled)
	requestLogger *slog.Logger

	// Health providers for composite health response (combo mode)
	hubHealthProvider    HealthProvider
	brokerHealthProvider HealthProvider
}

// safeJSONForHTML escapes sequences in serialized JSON that could be
// interpreted as HTML when embedded in a <script> tag. Specifically:
//   - "</  -> "<\/" prevents closing a parent <script> element.
//   - "<!--" -> "<\!--" prevents opening an HTML comment.
func safeJSONForHTML(raw string) string {
	s := strings.ReplaceAll(raw, "</", `<\/`)
	s = strings.ReplaceAll(s, "<!--", `<\!--`)
	return s
}

// spaShellTemplate is the Go html/template for the SPA shell page.
// It mirrors the structure from web/src/server/ssr/templates.ts but renders
// a client-only shell (no SSR content).
//
// It has two parts so spaHandler can send the document head before the
// page data is prefetched: "head" (everything up to </head>, which needs
// no per-request data and carries the boot hints and the entry module
// script) and "body" (the app element and the __SCION_DATA__ script).
// The entry is a module script, so it runs only after the whole document
// is parsed, and __SCION_DATA__ at the end of the body is in the DOM by
// then. Executing the template itself renders both parts in order.
var spaShellTemplate = `{{template "head" .}}{{template "body" .}}
{{- define "head"}}<!DOCTYPE html>
<html lang="en">
<head>
    <meta charset="UTF-8">
    <meta name="viewport" content="width=device-width, initial-scale=1, viewport-fit=cover, interactive-widget=resizes-content">
    <title>{{if .BrandTitle}}{{.BrandTitle}}{{else}}Scion{{end}}</title>

    <!-- app-icons:start -- kept identical to web/index.html when unbranded; see TestSPAShellAppIconTags. -->
{{- if .HasCustomFavicon}}
    <link rel="icon" href="{{.FaviconHref}}"{{if .FaviconType}} type="{{.FaviconType}}"{{end}} />
{{- else}}
    <link rel="icon" href="/favicon.ico" sizes="32x32" />
    <link rel="icon" href="/favicon.svg" type="image/svg+xml" />
{{- end}}
    <link rel="apple-touch-icon" sizes="180x180" href="{{if .AppleTouchIconHref}}{{.AppleTouchIconHref}}{{else}}/apple-touch-icon.png{{end}}" />
    <link rel="manifest" href="/manifest.webmanifest" />
    <meta name="theme-color" content="{{if .ThemeColor}}{{.ThemeColor}}{{else}}#1e293b{{end}}" />
    <!-- app-icons:end -->

    <!-- Preconnect to font CDNs for faster loading -->
    <link rel="preconnect" href="https://fonts.googleapis.com">
    <link rel="preconnect" href="https://fonts.gstatic.com" crossorigin>

    <!-- Fonts -->
{{- if .HasCustomFontSans}}
{{- if .BrandFontSansURL}}
    <link id="scion-brand-font-sans" href="{{.BrandFontSansURL}}" rel="stylesheet">
{{- end}}
{{- else}}
    <link href="https://fonts.googleapis.com/css2?family=Inter:wght@400;500;600;700&display=swap" rel="stylesheet">
{{- end}}
    <link href="https://fonts.googleapis.com/css2?family=JetBrains+Mono:wght@400;500&display=swap" rel="stylesheet">

    <!-- Shoelace components, theme CSS and icons are bundled with the client
         (main.ts registers every component; icons are served from /shoelace/).
         Nothing is loaded from a CDN. -->

    <!-- Client entry point and the chunks it imports statically. A module
         script is deferred: it runs after the document, including the
         __SCION_DATA__ script at the end of the body, is parsed. -->
{{- range .ModulePreloads}}
    <link rel="modulepreload" href="{{.}}">
{{- end}}
    <script type="module" src="/assets/main.js"></script>

    <style>
        /* Critical CSS - Core layout to prevent FOUC */

        /* Color Palette - Light Mode (inlined for fast first paint) */
        :root {
            /* Primary */
            --scion-primary-50: #eff6ff;
            --scion-primary-500: #3b82f6;
            --scion-primary-600: #2563eb;
            --scion-primary-700: #1d4ed8;

            /* Neutral */
            --scion-neutral-50: #f8fafc;
            --scion-neutral-100: #f1f5f9;
            --scion-neutral-200: #e2e8f0;
            --scion-neutral-500: #64748b;
            --scion-neutral-600: #475569;
            --scion-neutral-700: #334155;
            --scion-neutral-800: #1e293b;
            --scion-neutral-900: #0f172a;

            /* Semantic */
            --scion-primary: var(--scion-primary-500);
            --scion-primary-hover: var(--scion-primary-600);
            --scion-bg: var(--scion-neutral-50);
            --scion-bg-subtle: var(--scion-neutral-100);
            --scion-surface: #ffffff;
            --scion-text: var(--scion-neutral-800);
            --scion-text-muted: var(--scion-neutral-500);
            --scion-border: var(--scion-neutral-200);

            /* Layout */
            --scion-sidebar-width: 260px;
            --scion-header-height: 60px;

            /* Typography */
            --scion-font-sans: 'Inter', ui-sans-serif, system-ui, -apple-system, sans-serif;
            --scion-font-mono: 'JetBrains Mono', ui-monospace, monospace;
        }

        /* Dark mode support */
        @media (prefers-color-scheme: dark) {
            :root:not([data-theme="light"]) {
                --scion-primary: #60a5fa;
                --scion-primary-hover: #93c5fd;
                --scion-bg: var(--scion-neutral-900);
                --scion-bg-subtle: var(--scion-neutral-800);
                --scion-surface: var(--scion-neutral-800);
                --scion-text: #f1f5f9;
                --scion-text-muted: #94a3b8;
                --scion-border: var(--scion-neutral-700);
            }
        }

        [data-theme="dark"] {
            --scion-primary: #60a5fa;
            --scion-primary-hover: #93c5fd;
            --scion-bg: var(--scion-neutral-900);
            --scion-bg-subtle: var(--scion-neutral-800);
            --scion-surface: var(--scion-neutral-800);
            --scion-text: #f1f5f9;
            --scion-text-muted: #94a3b8;
            --scion-border: var(--scion-neutral-700);
        }

        * {
            box-sizing: border-box;
            margin: 0;
            padding: 0;
        }

        html, body {
            height: 100%;
            font-family: var(--scion-font-sans);
            background: var(--scion-bg);
            color: var(--scion-text);
            -webkit-font-smoothing: antialiased;
            -moz-osx-font-smoothing: grayscale;
        }

        /* mobile-frame:start -- kept identical (modulo comments and
           indentation) to web/index.html; see TestSPAShellIndexHTMLParity. */
        :root {
            --scion-app-height: 100vh;
        }
        @supports (height: 100dvh) {
            :root {
                --scion-app-height: 100dvh;
            }
        }

        html, body {
            overscroll-behavior: none;
        }

        html {
            touch-action: manipulation;
        }

        #app {
            height: 100%;
            min-height: 0;
        }

        /* Frame mode: set by any app shell while mounted (see
           web/src/components/shared/app-frame.ts). Document-scrolling pages
           (login, invite, onboarding) never set it. */
        html.scion-app-frame,
        html.scion-app-frame body {
            overflow: hidden;
            height: 100%;
        }

        /* Stop iOS/Android focus-zoom: the Shoelace input default is raised
           to 16px on a coarse (touch) pointer. Components that set their own
           input font-size (a local ::part override, or their own
           --sl-input-font-size-* re-declaration) bypass this variable and
           must floor it at 16px on coarse pointers themselves -- see e.g.
           chat-space-rail.ts's own @media (pointer: coarse) block. Shoelace's
           own theme sets these same custom properties on a selector list
           that includes a bare ":root" (light.css/dark.css), at the exact
           same specificity as a plain ":root" rule here -- whichever
           stylesheet loads last would otherwise win. "html:root" raises
           the specificity (adds the "html" type selector) so this rule
           always wins, regardless of load order. */
        @media (pointer: coarse) {
            html:root {
                --sl-input-font-size-small: 16px;
                --sl-input-font-size-medium: 16px;
            }
        }
        /* mobile-frame:end */

        /* Prevent FOUC for custom elements */
        scion-app:not(:defined),
        scion-login-page:not(:defined),
        scion-page-invite:not(:defined),
        scion-page-onboarding:not(:defined),
        scion-nav:not(:defined),
        scion-header:not(:defined),
        scion-breadcrumb:not(:defined),
        scion-status-badge:not(:defined),
        scion-page-home:not(:defined),
        scion-page-projects:not(:defined),
        scion-page-agents:not(:defined),
        scion-page-404:not(:defined) {
            display: block;
            opacity: 0.5;
        }

        /* Shoelace component loading state */
        sl-button:not(:defined),
        sl-icon:not(:defined),
        sl-badge:not(:defined),
        sl-drawer:not(:defined),
        sl-dropdown:not(:defined),
        sl-menu:not(:defined),
        sl-menu-item:not(:defined),
        sl-breadcrumb:not(:defined),
        sl-breadcrumb-item:not(:defined),
        sl-tooltip:not(:defined),
        sl-avatar:not(:defined) {
            visibility: hidden;
        }
    </style>
{{- if .BrandingCSS}}
    <style id="scion-branding-tokens">
{{.BrandingCSS}}    </style>
{{- end}}

    <!-- Theme detection script (runs before paint). It is the shell's only
         inline executable script, and it carries this response's script
         nonce. -->
    <script nonce="{{.ScriptNonce}}">
        (function() {
            var saved = localStorage.getItem('scion-theme');
            if (saved === 'dark' || (!saved && window.matchMedia('(prefers-color-scheme: dark)').matches)) {
                document.documentElement.setAttribute('data-theme', 'dark');
                document.documentElement.classList.add('sl-theme-dark');
            } else {
                document.documentElement.setAttribute('data-theme', 'light');
            }
        })();
    </script>
</head>
{{end}}
{{- define "body"}}<body>
    <div id="app">{{if .IsLoginPage}}<scion-login-page></scion-login-page>{{else if .IsInvitePage}}<scion-page-invite></scion-page-invite>{{else if .IsOnboardingPage}}<scion-page-onboarding></scion-page-onboarding>{{else}}<scion-app></scion-app>{{end}}</div>

    <!-- Initial state for hydration -->
    <script id="__SCION_DATA__" type="application/json">{{.InitialData}}</script>
</body>
</html>{{end}}`

// stockNoAssetsPage is the exact stock HTML page served when the binary was
// built without embedded web assets (e.g. via `go install`) and no
// --web-assets-dir was provided, with no custom Hub branding configured.
const stockNoAssetsPage = `<!DOCTYPE html>
<html lang="en">
<head>
    <meta charset="UTF-8">
    <meta name="viewport" content="width=device-width, initial-scale=1.0">
    <title>Scion – Web UI Not Available</title>
    <style>
        * { box-sizing: border-box; margin: 0; padding: 0; }
        body {
            font-family: -apple-system, BlinkMacSystemFont, 'Segoe UI', Roboto, sans-serif;
            background: #0f172a; color: #e2e8f0;
            display: flex; align-items: center; justify-content: center;
            min-height: 100vh; padding: 2rem;
        }
        .container {
            max-width: 540px; text-align: center;
        }
        h1 { font-size: 1.5rem; margin-bottom: 1rem; color: #f1f5f9; }
        p  { line-height: 1.6; margin-bottom: 1rem; color: #94a3b8; }
        code {
            background: #1e293b; padding: 0.15em 0.4em; border-radius: 4px;
            font-size: 0.9em; color: #60a5fa;
        }
        .hint {
            margin-top: 1.5rem; padding: 1rem; background: #1e293b;
            border-radius: 8px; text-align: left; font-size: 0.9rem;
        }
        .hint p { margin-bottom: 0.5rem; }
        .hint p:last-child { margin-bottom: 0; }
    </style>
</head>
<body>
    <div class="container">
        <h1>Web UI Not Available</h1>
        <p>This hub binary was built without embedded web assets.
           The Hub API is still fully operational.</p>
        <div class="hint">
            <p>To use the web UI, either:</p>
            <p>1. Rebuild with assets: <code>make all</code> (or <code>make web &amp;&amp; make build</code>)</p>
            <p>2. Point to pre-built assets: <code>--web-assets-dir /path/to/dist/client</code></p>
        </div>
    </div>
</body>
</html>`

// renderNoAssetsPage returns a self-contained HTML page served when the binary
// was built without embedded web assets and no --web-assets-dir was provided.
// When branding is unconfigured, it returns stockNoAssetsPage unchanged.
func renderNoAssetsPage(b *config.ResolvedBranding) string {
	if b == nil || !b.IsCustomized() {
		return stockNoAssetsPage
	}
	dark := b.Dark
	bodyColor := "#e2e8f0"
	if b.HasCustomPalette {
		bodyColor = dark.Text
	}
	codeRadius, hintRadius := brandPageNoAssetsRadii(b)
	fontStack := "-apple-system, BlinkMacSystemFont, 'Segoe UI', Roboto, sans-serif"
	if b.FontSans != "" && b.FontSans != config.BrandFontSansDefault && b.FontSansStack != "" {
		fontStack = b.FontSansStack
	}
	var badgeHTML string
	if isCustomBrandIdentity(b) {
		badgeHTML = fmt.Sprintf("\n        <span class=\"badge\">%s</span>", html.EscapeString(brandBadgeText(b)))
	}
	return fmt.Sprintf(`<!DOCTYPE html>
<html lang="en">
<head>
    <meta charset="UTF-8">
    <meta name="viewport" content="width=device-width, initial-scale=1.0">
    <title>%s – Web UI Not Available</title>
    <style>
        * { box-sizing: border-box; margin: 0; padding: 0; }
        body {
            font-family: %s;
            background: %s; color: %s;
            display: flex; align-items: center; justify-content: center;
            min-height: 100vh; padding: 2rem;
        }
        .container {
            max-width: 540px; text-align: center;
        }
        .brand-logo-wrap { display: block; }
        .brand-logo {
            max-height: 36px; max-width: 180px; width: auto; height: auto;
            object-fit: contain; display: block; margin: 0 auto 1.25rem;
        }
        h1 { font-size: 1.5rem; margin-bottom: 1rem; color: %s; }
        p  { line-height: 1.6; margin-bottom: 1rem; color: %s; }
        code {
            background: %s; padding: 0.15em 0.4em; border-radius: %s;
            font-size: 0.9em; color: %s;
        }
        .hint {
            margin-top: 1.5rem; padding: 1rem; background: %s;
            border-radius: %s; text-align: left; font-size: 0.9rem;
        }
        .hint p { margin-bottom: 0.5rem; }
        .hint p:last-child { margin-bottom: 0; }
        .badge {
            display: inline-block; margin-top: 1.5rem; padding: 0.25rem 0.75rem;
            font-size: 0.75rem; font-weight: 500; color: %s;
            border: 1px solid %s; border-radius: 9999px; background: %s;
        }
    </style>
</head>
<body>
    <div class="container">
        %s<h1>Web UI Not Available</h1>
        <p>This hub binary was built without embedded web assets.
           The Hub API is still fully operational.</p>
        <div class="hint">
            <p>To use the web UI, either:</p>
            <p>1. Rebuild with assets: <code>make all</code> (or <code>make web &amp;&amp; make build</code>)</p>
            <p>2. Point to pre-built assets: <code>--web-assets-dir /path/to/dist/client</code></p>
        </div>%s
    </div>
</body>
</html>`,
		html.EscapeString(b.Name),
		fontStack,
		dark.Bg, bodyColor,
		dark.Text,
		dark.TextMuted,
		dark.Surface, codeRadius, dark.Primary,
		dark.Surface, hintRadius,
		dark.Primary, dark.Border, dark.Surface,
		brandLogoHTML(b),
		badgeHTML,
	)
}

// spaShellData holds the template data for the SPA shell.
type spaShellData struct {
	IsLoginPage        bool
	IsInvitePage       bool
	IsOnboardingPage   bool
	BrandTitle         string
	HasCustomFavicon   bool
	FaviconHref        string
	FaviconType        string
	AppleTouchIconHref string
	ThemeColor         string
	HasCustomFontSans  bool
	BrandFontSansURL   string
	// BrandingCSS holds validated custom palette and style CSS rules injected into
	// <style id="scion-branding-tokens"> in <head> for zero-FOUC first paint.
	BrandingCSS template.CSS
	// InitialData is safe-for-HTML JSON embedded in the __SCION_DATA__ script tag.
	// It is typed as template.JS so html/template does not escape it further.
	InitialData template.JS
	// ModulePreloads are the request paths hinted with <link
	// rel="modulepreload"> in the head (WebServer.shellModulePreloads).
	ModulePreloads []string
	// ScriptNonce is the nonce of this response's page policy, carried by
	// the shell's one inline script (scriptNonceForShell).
	ScriptNonce string
}

// logger returns the web subsystem logger, falling back to slog.Default()
// when the field is nil (e.g. in tests that construct WebServer directly).
func (ws *WebServer) logger() *slog.Logger {
	if ws.log != nil {
		return ws.log
	}
	return slog.Default()
}

// baseURLIsHTTPS reports whether baseURL's scheme is https, compared
// case-insensitively at the point of use, so a direct caller of
// WebServerConfig or NewWebServer cannot get a non-Secure session cookie
// from an upper-case "HTTPS://" base URL. It does not rely on the server's
// resolver, which also lower-cases the scheme.
//
// A base URL that does not parse falls back to the scheme text before the
// first ":", compared case-insensitively with "https" (not an "https://"
// prefix test, which "https:/%zz" would fail), so the decision fails
// closed. The fail-safe default for Secure is true: a Secure cookie on an
// http URL breaks login visibly, while a non-Secure cookie on an https URL
// leaks silently. This fallback is a second line of defence: the server
// refuses a base URL that does not parse at startup (checkWebBaseURLListener
// in cmd), and this function must not be read as making that validation
// optional. Nor is the fallback dead code: NewWebServer is exported, so a
// direct caller bypasses the startup preflight, and on that path the
// fallback is the only cover. "The preflight already validates" is not a
// reason to delete it.
func baseURLIsHTTPS(baseURL string) bool {
	u, err := url.Parse(baseURL)
	if err != nil {
		scheme, _, _ := strings.Cut(baseURL, ":")
		return strings.EqualFold(scheme, "https")
	}
	return strings.EqualFold(u.Scheme, "https")
}

// IsLoopbackHost reports whether host is a loopback address (127.0.0.0/8,
// ::1, or "localhost"). It returns false for non-loopback IPs (including
// "0.0.0.0" and "::") and for unresolvable hostnames. It is
// config.IsLoopbackHost, the rule the public URL check uses too.
func IsLoopbackHost(host string) bool {
	return config.IsLoopbackHost(host)
}

// NewWebServer creates a new web frontend server.
func NewWebServer(cfg WebServerConfig) *WebServer {
	if cfg.Port == 0 {
		cfg.Port = 8080
	}
	if cfg.Host == "" {
		cfg.Host = "0.0.0.0"
	}

	// Defense-in-depth: refuse to start dev auth on a non-loopback interface.
	// The primary check is in initWebServer (cmd layer), but this guard
	// protects against any code path that constructs a WebServer directly.
	if cfg.DevAuthToken != "" && !IsLoopbackHost(cfg.Host) {
		log.Fatalf("dev auth cannot be enabled when the server is bound to a non-loopback address (%s). "+
			"Dev auth signs browsers in as admin and must only be used on localhost. "+
			"Either bind to 127.0.0.1/::1/localhost (--host 127.0.0.1) or disable dev auth.", cfg.Host)
	}

	ws := &WebServer{
		config:    cfg,
		mux:       http.NewServeMux(),
		startTime: time.Now(),
		log:       logging.Subsystem(webLogSubsystem),

		testLoginLimiter:          newTestLoginLimiter(),
		testIdentityRedeemLimiter: newTestLoginLimiter(),
		proxyDrivers:              newDriverPrincipalSet(cfg.ProxyDriverPrincipals),
	}
	if strings.TrimSpace(cfg.ProxyDriverTokenAudience) != "" {
		ws.driverTokenValidator = NewGoogleCredentialValidator(nil)
	}
	if cfg.DevAuthToken != "" {
		ws.devSignIn = newDevSignInCodes()
	}

	maxStreamsPerUser := cfg.SSEMaxStreamsPerUser
	if maxStreamsPerUser == 0 {
		maxStreamsPerUser = config.SSEDefaultMaxStreamsPerUser
	} else if maxStreamsPerUser < 0 {
		maxStreamsPerUser = 0
	}
	ws.streams.SetMaxStreamsPerUser(maxStreamsPerUser)

	// Initialize session store
	ring := cfg.SigningRing
	if ring == nil {
		sessionKey := cfg.SessionSecret
		if sessionKey == "" {
			// Generate a random key for development/testing
			b := make([]byte, 32)
			if _, err := rand.Read(b); err != nil {
				ws.logger().Error("Failed to generate session secret", "error", err)
			}
			sessionKey = hex.EncodeToString(b)
			ws.logger().Warn("No session secret configured, using random key (sessions will not persist across restarts)")
		}
		ring = keyring.Legacy(sessionKey).Signing()
	}
	ws.now = cfg.Now
	if ws.now == nil {
		ws.now = time.Now
	}

	// Use an encrypted, signed cookie session store so that NO session state
	// lives on a single replica's local filesystem. This is required for
	// horizontal scaling: behind a load balancer the OAuth login and callback
	// (and every subsequent API request) can land on different replicas. A
	// cookie-backed store keeps the whole session — the OAuth CSRF state token,
	// the post-login return path, the user identity, and the Hub access/refresh
	// tokens — in the client's signed+encrypted cookie, so any replica sharing
	// SESSION_SECRET can read it.
	//
	// The previous FilesystemStore kept this state on one replica's disk, which
	// caused intermittent "state_mismatch" login failures (and silently dropped
	// post-login sessions) whenever the LB routed a follow-up request to a
	// different replica. The whole session encodes to roughly 2.6 KB today —
	// well within the browser's ~4 KB per-cookie cap — so the historical
	// "JWT tokens exceed 4096 bytes" concern that motivated the disk store no
	// longer applies to the current compact HS256 tokens.
	//
	// Keys are derived deterministically from the shared signing secret of
	// each keyring generation so all replicas agree: a 32-byte HMAC
	// authentication key and a 32-byte AES-256 encryption key, with domain
	// separation so the two keys differ (deriveSessionKey; the legacy
	// adapter derives exactly the pre-keyring keys from SESSION_SECRET).
	// With a keyring file every generation gets a codec, active first: the
	// active one encodes, and each decodes until its verify_until, so a
	// cookie minted by any replica's active generation is readable here
	// (ptone/scion#1530 §3, Cookies).
	codecs, err := keyring.CookieCodecs(ring, webSessionHashPurpose, webSessionBlockPurpose, webSessionMaxAge, ws.now)
	if err != nil {
		// Unreachable with a validated keyring (cmd refuses startup first);
		// fail closed: with no codecs every session save and read fails.
		ws.logger().Error("Session cookie keyring has no usable active generation; sessions are disabled", "error", err)
	}
	cookieStore := &sessions.CookieStore{Codecs: codecs}
	ws.sessionCodecs = cookieStore.Codecs
	ws.signingRing = ring
	cookieStore.Options = &sessions.Options{
		Path:     "/",
		MaxAge:   webSessionMaxAge, // 24 hours
		HttpOnly: true,
		Secure:   baseURLIsHTTPS(cfg.BaseURL),
		SameSite: http.SameSiteLaxMode,
	}
	// securecookie's timestamp window matches the cookie MaxAge: CookieCodecs
	// set it on every codec (CookieStore.MaxAge cannot reach the wrapped
	// codecs). We intentionally leave the default 4096-byte securecookie
	// length limit in force (unlike the disk store, which disabled it): if a
	// session ever grew past the browser cookie cap, Save() would return an
	// error we can log rather than silently emitting an oversized cookie the
	// browser drops.
	ws.sessionStore = cookieStore

	// Resolve asset source
	if cfg.AssetsDir != "" {
		ws.assetsDisk = cfg.AssetsDir
		ws.logger().Info("Web server using filesystem assets", "dir", cfg.AssetsDir)
	} else if web.AssetsEmbedded {
		sub, err := embeddedClientFS()
		if err != nil {
			ws.logger().Error("Failed to create sub-filesystem from embedded assets. Run 'make web && make build' to rebuild with web assets included, or use --web-assets-dir.", "error", err)
		} else if _, err := fs.Stat(sub, "assets/main.js"); err != nil {
			ws.logger().Warn("Embedded web assets directory exists but main.js is missing. Run 'make all' (or 'make web && make build') to rebuild with web assets included, or use --web-assets-dir.")
		} else {
			ws.assets = sub
		}
		if ws.assets != nil {
			ws.logger().Info("Web server using embedded assets")
		}
	} else {
		ws.logger().Warn("No web assets available: build with embedded assets or use --web-assets-dir")
	}

	// Parse SPA shell template
	tmpl, err := template.New("spa-shell").Parse(spaShellTemplate)
	if err != nil {
		ws.logger().Error("Failed to parse SPA shell template", "error", err)
	}
	ws.shellTmpl = tmpl

	ws.hasAssets = ws.detectWebAssets()
	if ws.hasAssets {
		if manifest, ok := ws.readViteManifest(); ok {
			ws.fingerprintedAssets = fingerprintedAssetsFromManifest(manifest)
			ws.shellModulePreloads = shellModulePreloadsFromManifest(manifest)
		}
		// Build the precompressed-asset index once, at startup (it hashes
		// every servable file of the embedded build).
		ws.staticAssets()
	}

	ws.registerRoutes()

	return ws
}

// deriveSessionKey deterministically derives a 32-byte key from a
// generation's signing secret (the shared session secret in legacy mode)
// and a label; it is the derivation of the web session cookie keys
// (webSessionHashPurpose, webSessionBlockPurpose). The label provides domain separation so the
// HMAC authentication key and the AES encryption key differ even though both
// originate from the same SESSION_SECRET. Every replica configured with the
// same secret derives identical keys, which is what lets a session cookie
// minted by one replica be validated and decrypted by another.
func deriveSessionKey(secret, label string) []byte {
	sum := sha256.Sum256([]byte(label + ":" + secret))
	return sum[:]
}

// webSessionMaxAge is the session cookie (and securecookie timestamp)
// lifetime in seconds: 24 hours.
const webSessionMaxAge = 86400

// The keyring purposes of the session cookie keys: deriveSessionKey with
// the same labels, so every generation (and the legacy adapter) derives
// keys exactly as before.
var (
	webSessionHashPurpose  = sessionKeyPurpose("scion-session-hash")
	webSessionBlockPurpose = sessionKeyPurpose("scion-session-block")
)

func sessionKeyPurpose(label string) keyring.Purpose {
	return keyring.NewPurpose(label, func(secret []byte) []byte { return deriveSessionKey(string(secret), label) })
}

// resaveUnderActiveGeneration re-saves session when its cookie decoded
// only under a non-active keyring generation, so the browser gets it back
// under the active one (ptone/scion#1530 §3, Cookies). Values are saved
// unchanged: no hub token expiry is extended. It does nothing when:
//   - the response already sets the session cookie (another save on this
//     request, e.g. dev or proxy auth, already wrote it under the active
//     generation);
//   - the active generation's issuance is closed (sign_until reached;
//     /readyz reports that state, so no per-request warning).
//
// Any other save failure is logged and the request continues with the
// session as read.
func (ws *WebServer) resaveUnderActiveGeneration(w http.ResponseWriter, r *http.Request, session *sessions.Session) {
	if session == nil || session.IsNew || len(ws.sessionCodecs) < 2 {
		return
	}
	c, err := r.Cookie(webSessionName)
	if err != nil || keyring.DecodesWithActive(webSessionName, c.Value, ws.sessionCodecs) {
		return
	}
	for _, sc := range w.Header().Values("Set-Cookie") {
		if strings.HasPrefix(sc, webSessionName+"=") {
			return
		}
	}
	if _, err := ws.signingRing.Active(webSessionHashPurpose, ws.now()); err != nil {
		return
	}
	if err := session.Save(r, w); err != nil {
		ws.logger().Warn("Failed to re-save session under the active signing generation", "error", err)
	}
}

// keyringResaveMiddleware re-saves, under the active keyring generation, a
// session cookie an authenticated page request carried under another
// generation (resaveUnderActiveGeneration). Public routes (which include
// the API, see isPublicRoute) and requests without a session user pass
// through untouched. It is the innermost middleware, so the admin-mode and
// suspended-user checks run first.
func (ws *WebServer) keyringResaveMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if len(ws.sessionCodecs) > 1 && !isPublicRequest(r) && getWebSessionUser(r.Context()) != nil {
			if session, err := ws.sessionStore.Get(r, webSessionName); err == nil {
				ws.resaveUnderActiveGeneration(w, r, session)
			}
		}
		next.ServeHTTP(w, r)
	})
}

// SetMaintenanceState sets the shared runtime maintenance state.
func (ws *WebServer) SetMaintenanceState(ms *MaintenanceState) {
	ws.maintenance = ms
}

// SetDemotionSafe shares the Hub's demotionSafe flag with the web server
// so that proxy-auth login paths refuse demotion when the reconciler did.
func (ws *WebServer) SetDemotionSafe(flag *atomic.Bool) {
	ws.demotionSafe = flag
}

// isDemotionSafe returns whether login-time demotion is permitted.
// Nil-safe: returns false (don't demote) when the flag was never set.
func (ws *WebServer) isDemotionSafe() bool {
	if ws.demotionSafe == nil {
		return false
	}
	return ws.demotionSafe.Load()
}

// SetOAuthService sets the OAuth service for web OAuth flows.
func (ws *WebServer) SetOAuthService(svc *OAuthService) {
	ws.oauthService = svc
}

// SetMultiIdentityHub wires the Hub Server backing /auth/link/callback/google.
func (ws *WebServer) SetMultiIdentityHub(hub *Server) {
	ws.multiIdentityHub = hub
}

func (ws *WebServer) handleIdentityLinkCallback(w http.ResponseWriter, r *http.Request) {
	if ws.multiIdentityHub == nil {
		http.NotFound(w, r)
		return
	}
	ws.multiIdentityHub.multiIdentityAreaForWeb(ws).HandleLinkCallback(w, r)
}

func (ws *WebServer) handleIdentityMergeCallback(w http.ResponseWriter, r *http.Request) {
	if ws.multiIdentityHub == nil {
		http.NotFound(w, r)
		return
	}
	ws.multiIdentityHub.multiIdentityAreaForWeb(ws).HandleSelfServiceMergeCallback(w, r)
}

// SetStore sets the data store for user lookup/creation.
func (ws *WebServer) SetStore(s store.Store) {
	ws.store = s
}

// SetUserTokenService sets the user token service for Hub JWT generation.
func (ws *WebServer) SetUserTokenService(svc *UserTokenService) {
	ws.userTokenSvc = svc
}

// SetEventPublisher sets the event publisher for real-time SSE streaming.
func (ws *WebServer) SetEventPublisher(pub EventPublisher) {
	ws.events = pub
}

// EventStreams returns the registry of the events streams open on this
// web server (ptone/scion#5227).
func (ws *WebServer) EventStreams() *eventstreams.Registry {
	return &ws.streams
}

// SetEventStreamMetrics wires the scion.hub.sse.* recorder into the events
// stream registry (ptone/scion#5228). Nil disables it.
func (ws *WebServer) SetEventStreamMetrics(rec ssemetrics.Recorder) {
	ws.streams.SetMetrics(rec)
}

// adminEmails returns the live admin email list from the access settings
// provider. Returns nil when no provider is configured.
func (ws *WebServer) adminEmails() []string {
	if ws.accessSettings == nil {
		return nil
	}
	return ws.accessSettings.AdminEmails()
}

// conduitEnabledProvider is implemented by an access settings provider
// that reports whether hub.conduit is on (the hub Server).
type conduitEnabledProvider interface {
	ConduitEnabled() bool
}

// experimentEnabledProvider is implemented by *Server (wired via
// SetAccessSettingsProvider) for synchronous server-side experiment checks.
type experimentEnabledProvider interface {
	experimentEnabled(name string) bool
}

// voiceModeEnabled reports whether hub.voice_mode is enabled server-side.
// Defaults to false (fail-closed) when no experiment provider is configured.
func (ws *WebServer) voiceModeEnabled() bool {
	p, ok := ws.accessSettings.(experimentEnabledProvider)
	return ok && p.experimentEnabled(experiments.VoiceMode)
}

// publishConduitAuthzChanged announces a committed change that may revoke
// conduit stream authorization (see Server.publishConduitAuthzChanged). It
// is a no-op unless the settings provider reports hub.conduit on and an
// event publisher is set.
func (ws *WebServer) publishConduitAuthzChanged(m conduitAuthzMatch) {
	p, ok := ws.accessSettings.(conduitEnabledProvider)
	if !ok || !p.ConduitEnabled() || ws.events == nil {
		return
	}
	ws.events.PublishRaw(conduitAuthzChangedSubject, m)
}

// authorizedDomains returns the live authorized domains list from the access
// settings provider. Returns nil when no provider is configured.
func (ws *WebServer) authorizedDomains() []string {
	if ws.accessSettings == nil {
		return nil
	}
	return ws.accessSettings.AuthorizedDomains()
}

// userAccessMode returns the live user access mode from the access settings
// provider. Returns "" when no provider is configured.
func (ws *WebServer) userAccessMode() string {
	if ws.accessSettings == nil {
		return ""
	}
	return ws.accessSettings.UserAccessMode()
}

// defaultUserRole returns the live default user role from the access settings
// provider. Returns "member" when no provider is configured.
func (ws *WebServer) defaultUserRole() string {
	if ws.accessSettings == nil {
		return "member"
	}
	return ws.accessSettings.DefaultUserRole()
}

// customDefaultRoleEnabled reports whether the hub.custom_default_user_role
// experiment is enabled via the access settings provider.
func (ws *WebServer) customDefaultRoleEnabled() bool {
	if ws.accessSettings == nil {
		return false
	}
	return ws.accessSettings.CustomDefaultRoleEnabled()
}

// auditLoggerSource is implemented by an access settings provider that also
// carries the hub's audit logger. *Server is the production provider (see
// SetAccessSettingsProvider's caller in cmd/server_foreground.go).
type auditLoggerSource interface {
	GetAuditLogger() AuditLogger
}

var _ auditLoggerSource = (*Server)(nil)

// ruleProposalCardReader is implemented by an access settings provider that
// evaluates whether a caller may read rule-proposal decision cards (*Server in
// production, wired via SetAccessSettingsProvider).
type ruleProposalCardReader interface {
	ruleProposalCardReadable(ctx context.Context, identity Identity, projectID string) bool
}

var _ ruleProposalCardReader = (*Server)(nil)

// auditLogger returns the hub's audit logger when the access settings
// provider carries one, otherwise nil (LogInviteAuditFailure treats nil as
// a no-op).
func (ws *WebServer) auditLogger() AuditLogger {
	if src, ok := ws.accessSettings.(auditLoggerSource); ok {
		return src.GetAuditLogger()
	}
	return nil
}

// auditSignInDenied records a refused web sign-in with the same event and
// reason as provisionUser and the identity resolver: InviteAuditLoginDenied
// with signInDenialAuditReason(denial, mode). denial may be empty, in which
// case the reason follows the access mode.
func (ws *WebServer) auditSignInDenied(ctx context.Context, email, denial string) {
	LogInviteAuditFailure(ctx, ws.auditLogger(), InviteAuditLoginDenied, email,
		signInDenialAuditReason(denial, ws.userAccessMode()))
}

// SetAccessSettingsProvider sets the live operational access settings provider.
// When set, WebServer reads AdminEmails, AuthorizedDomains, and UserAccessMode
// through this provider rather than from its static config snapshot.
func (ws *WebServer) SetAccessSettingsProvider(p AccessSettingsProvider) {
	ws.accessSettings = p
}

// SetProfilingSettingsProvider sets the source of the profiling switches the
// shell's initial data carries for a signed-in user.
func (ws *WebServer) SetProfilingSettingsProvider(p ProfilingSettingsProvider) {
	ws.profiling = p
}

// SetBrandingSettingsProvider sets the live Hub-wide UI branding provider.
func (ws *WebServer) SetBrandingSettingsProvider(p BrandingSettingsProvider) {
	ws.branding = p
}

// resolvedBranding returns the live Hub branding snapshot, or stock Scion
// defaults when no BrandingSettingsProvider is wired.
func (ws *WebServer) resolvedBranding() *config.ResolvedBranding {
	if ws != nil && ws.branding != nil {
		if b := ws.branding.ResolvedBranding(); b != nil {
			return b
		}
	}
	return config.DefaultResolvedBranding()
}

// SetAuthzService sets the authorization service for SSE subject-level checks.
func (ws *WebServer) SetAuthzService(a *AuthzService) {
	ws.authzService = a
}

// SetRequestLogger sets the dedicated request logger.
func (ws *WebServer) SetRequestLogger(l *slog.Logger) {
	ws.requestLogger = l
}

// SetHubHealthProvider registers a health provider for the Hub component.
// When set, the web server's /healthz endpoint includes Hub health in the
// composite response.
func (ws *WebServer) SetHubHealthProvider(p HealthProvider) {
	ws.hubHealthProvider = p
}

// SetBrokerHealthProvider registers a health provider for the Runtime Broker
// component. When set, the web server's /healthz endpoint includes broker
// health in the composite response.
func (ws *WebServer) SetBrokerHealthProvider(p HealthProvider) {
	ws.brokerHealthProvider = p
}

// MountHubAPI mounts the Hub API handler on the web server so both are
// served on a single port. hubShutdown is called during graceful shutdown
// to clean up Hub resources (control channels, broker auth, etc.).
func (ws *WebServer) MountHubAPI(hubHandler http.Handler, hubShutdown func(context.Context) error) {
	ws.hubHandler = hubHandler
	ws.hubShutdown = hubShutdown
	// Register the Hub API handler on the mux. Go's ServeMux uses
	// longest-prefix matching, so /api/v1/ takes priority over /
	// (the SPA catch-all).
	// JSON responses are gzipped for clients that accept it; streams,
	// upgrades, the paths in isCompressBypassPath and non-GET requests to
	// the create collections (isCreateCollectionPath) are never wrapped.
	apiHandler := ws.sessionToBearerMiddleware(hubHandler)
	compressed := httpcompress.Wrap(apiHandler, httpcompress.Options{
		BypassPath: isCompressBypassPath,
		MinSize:    httpcompress.DefaultMinSize,
	})
	ws.mux.Handle("/api/v1/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && isCreateCollectionPath(r.URL.Path) {
			apiHandler.ServeHTTP(w, r)
			return
		}
		compressed.ServeHTTP(w, r)
	}))
	// Forward OIDC discovery endpoints so they are reachable in combo mode
	// (hub + web on the same port). Without this, the SPA catch-all "/"
	// intercepts /.well-known/ requests and returns HTML instead of JSON.
	ws.mux.Handle("/.well-known/", hubHandler)
	// Forward SCIM 2.0 provisioning endpoints (both bare /scim/v2 and
	// /scim/v2/*) directly to the Hub handler without sessionToBearerMiddleware
	// or gzip compression so RFC 7644 application/scim+json traffic stays
	// strictly isolated from web sessions.
	ws.mux.Handle("/scim/v2", hubHandler)
	ws.mux.Handle("/scim/v2/", hubHandler)
	// Forward /readyz to the hub handler so readiness checks work via the
	// public URL. The hub mux already has handleReadyz registered, and
	// /readyz is in isHealthEndpoint() so auth middleware allows it through.
	ws.mux.Handle("/readyz", hubHandler)
	// Forward /github-app/setup (exact path) to the hub handler so GitHub's
	// post-install redirect reaches handleGitHubAppSetup on the combined
	// web+hub server instead of falling through to the SPA catch-all.
	// /github-app/installed and any other /github-app/* paths stay on the SPA.
	ws.mux.Handle("/github-app/setup", hubHandler)
	// Forward /oauth/authorize (exact path) through sessionToBearerMiddleware
	// so signed-in browser sessions are visible to the Hub OAuth authorize
	// handler while unauthenticated browsers reach the handler and redirect to
	// /auth/login?returnTo=/oauth/consent/{id}.
	ws.mux.Handle("/oauth/authorize", ws.sessionToBearerMiddleware(hubHandler))
}

// sessionToBearerMiddleware bridges cookie-based web sessions to the
// Bearer-token authentication expected by the Hub API. If the request
// already carries an Authorization header it is passed through unchanged,
// with one exception behind proxy auth: a valid test identity web session
// takes the place of its driver's Google ID token (fixtureSessionBearer).
func (ws *WebServer) sessionToBearerMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// If the caller already supplied an Authorization header, pass through.
		if r.Header.Get("Authorization") != "" {
			// Proxy mode only, downgrade-only: see fixtureSessionBearer.
			if tok := ws.fixtureSessionBearer(w, r); tok != "" {
				r2 := r.Clone(authctx.WithCookieBridged(r.Context()))
				r2.Header.Set("Authorization", "Bearer "+tok)
				next.ServeHTTP(w, r2)
				return
			}
			next.ServeHTTP(w, r)
			return
		}

		session, err := ws.sessionStore.Get(r, webSessionName)
		if err != nil {
			// Create a fresh session so the redirect logic below can
			// handle browser proxy requests instead of returning a raw 401.
			session, _ = ws.sessionStore.New(r, webSessionName)
		}
		// A dev session keeps its cookie attributes when a token refresh
		// below saves it again.
		ws.applyDevSessionCookieOptions(session)

		// See isReservedPlatformIdentity: a session for the reserved identity
		// must not have a hub token minted or refreshed from it — including
		// an existing session, whether or not it currently holds an access
		// token (both the overflow-mint branch and the refresh branches
		// below). Clear it and continue with no Authorization header so the
		// request falls through the normal auth flow instead.
		if email, _ := session.Values[sessKeyUserEmail].(string); ws.isTransportIdentity(email) {
			for key := range session.Values {
				delete(session.Values, key)
			}
			session.Options.MaxAge = -1
			if err := session.Save(r, w); err != nil {
				ws.logger().Warn("Failed to clear session for the configured service account", "error", err)
			}
			next.ServeHTTP(w, r)
			return
		}

		// A test identity holds a web session only through a redeemed
		// web-login code (fixtureSessionValid). Such a session stores no
		// hub token: each request gets a freshly minted short-lived token,
		// and the refresh branches below are never entered. Any other
		// session for a test identity, and any session that no longer
		// passes the checks, is cleared and the request continues with no
		// Authorization header.
		//
		// classifyTestIdentitySession decides from the user row before
		// any token is minted or a stored token is forwarded, whatever
		// the session's email or cookies claim.
		res := ws.classifyTestIdentitySession(r, session, nil)
		switch res.state {
		case tiSessionStoreError:
			writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "internal error", nil)
			return
		case tiSessionUnverifiable:
			// No store to read the row from while test identities are
			// on: neither mint nor forward a token (fail closed).
			next.ServeHTTP(w, r)
			return
		case tiSessionInvalid:
			ws.logger().Info("Clearing test identity web session", "reason", res.reason)
			ws.clearTestIdentitySession(w, r, session)
			next.ServeHTTP(w, r)
			return
		case tiSessionValid:
			tok, err := ws.testIdentityAccessToken(res)
			if err != nil {
				ws.logger().Info("Clearing test identity web session", "reason", "token_unavailable")
				ws.clearTestIdentitySession(w, r, session)
				next.ServeHTTP(w, r)
				return
			}
			r2 := r.Clone(authctx.WithCookieBridged(r.Context()))
			r2.Header.Set("Authorization", "Bearer "+tok)
			next.ServeHTTP(w, r2)
			return
		}
		// tiSessionNotFixture / tiSessionUserMissing: an ordinary account
		// (a missing one is refused by the hub's row block); continue.

		sessionVam := sessionViewAsMember(session)
		accessToken, _ := session.Values[sessKeyHubAccessToken].(string)
		if accessToken == "" {
			// Session has no Hub token — this happens when the OAuth callback's
			// cookie-overflow retry stripped tokens to fit in the 4096-byte limit.
			// Generate a per-request Bearer token from session identity so the
			// Hub API request succeeds. Do NOT persist back to the session cookie
			// (it would overflow again).
			if uid, ok := session.Values[sessKeyUserID].(string); ok && uid != "" && ws.userTokenSvc != nil {
				email, _ := session.Values[sessKeyUserEmail].(string)
				name, _ := session.Values[sessKeyUserName].(string)
				role, _ := session.Values[sessKeyUserRole].(string)
				// Carry the session's own generation, never a fresh row
				// read: a session established before a revocation yields a
				// token the hub refuses. A cookie without the key reads 0.
				gen, _ := session.Values[sessKeySessionGeneration].(int64)
				loginID, loginEmail, loginHD, authTime := sessionLoginFields(session)
				if tok, _, err := ws.userTokenSvc.MintAccessToken(UserTokenSubject{
					UserID:            uid,
					Email:             email,
					DisplayName:       name,
					Role:              role,
					SessionGeneration: gen,
					ClientType:        ClientTypeWeb,
					ViewAsMember:      sessionVam,
					LoginIdentityID:   loginID,
					LoginEmail:        loginEmail,
					LoginHostedDomain: loginHD,
					AuthTime:          authTime,
				}); err == nil {
					accessToken = tok
				} else {
					ws.logger().Warn("Failed to regenerate Bearer token for cookie-overflow session", "error", err, "user", uid)
				}
			}
		}

		if accessToken == "" {
			// Browser-navigated request to a proxy route with no session:
			// redirect to login instead of letting the Hub return a raw JSON 401.
			if isBrowserRequest(r) && isProxyRoute(r.URL.Path) {
				if !ws.keepsNoAnonymousSession(r) {
					_ = ws.saveReturnTo(w, r, session, localRedirectPath(r.URL.RequestURI()))
					http.Redirect(w, r, "/auth/login", http.StatusFound)
					return
				}
				http.Redirect(w, r, ws.noSessionLoginLocation(r.URL.RequestURI()), http.StatusFound)
				return
			}
			next.ServeHTTP(w, r)
			return
		}

		// Validate the access token. If the signing key was rotated,
		// the token will fail signature verification and we must
		// force the user to re-authenticate. If the token's vam claim
		// disagrees with the session cookie, heal to the cookie by
		// re-minting from session values (the cookie is the source of truth).
		tokenValid := false
		vamMismatch := false
		if ws.userTokenSvc != nil {
			if claims, err := ws.userTokenSvc.ValidateUserToken(accessToken); err == nil && isBearerTokenType(claims.TokenType) {
				if claims.ViewAsMember != sessionVam {
					vamMismatch = true
				} else {
					tokenValid = true
				}
			}
		} else {
			// No token service — pass through and let Hub decide.
			tokenValid = true
		}

		saved := false
		if vamMismatch && ws.userTokenSvc != nil {
			if uid, ok := session.Values[sessKeyUserID].(string); ok && uid != "" {
				email, _ := session.Values[sessKeyUserEmail].(string)
				name, _ := session.Values[sessKeyUserName].(string)
				role, _ := session.Values[sessKeyUserRole].(string)
				gen, _ := session.Values[sessKeySessionGeneration].(int64)
				loginID, loginEmail, loginHD, authTime := sessionLoginFields(session)
				if newAccess, newRefresh, expiresIn, err := ws.userTokenSvc.MintTokenPair(UserTokenSubject{
					UserID:            uid,
					Email:             email,
					DisplayName:       name,
					Role:              role,
					SessionGeneration: gen,
					ClientType:        ClientTypeWeb,
					ViewAsMember:      sessionVam,
					LoginIdentityID:   loginID,
					LoginEmail:        loginEmail,
					LoginHostedDomain: loginHD,
					AuthTime:          authTime,
				}); err == nil {
					accessToken = newAccess
					tokenValid = true
					session.Values[sessKeyHubAccessToken] = newAccess
					session.Values[sessKeyHubRefreshToken] = newRefresh
					session.Values[sessKeyHubTokenExpiry] = time.Now().Add(time.Duration(expiresIn) * time.Second).UnixMilli()
					saved = true
					ws.applyDevSessionCookieOptions(session)
					if err := session.Save(r, w); err != nil {
						ws.logger().Warn("Failed to persist healed Hub token to session", "error", err)
					}
				} else {
					ws.logger().Warn("Failed to re-mint Hub token on view-as-member mismatch", "error", err, "user", uid)
				}
			}
		}
		// If token is invalid (expired or bad signature), try to refresh.
		if !tokenValid {
			refreshToken, _ := session.Values[sessKeyHubRefreshToken].(string)
			if refreshToken != "" && ws.userTokenSvc != nil {
				newAccess, newRefresh, expiresIn, err := ws.refreshHubTokens(r.Context(), refreshToken)
				if err == nil {
					accessToken = newAccess
					tokenValid = true
					session.Values[sessKeyHubAccessToken] = newAccess
					session.Values[sessKeyHubRefreshToken] = newRefresh
					session.Values[sessKeyHubTokenExpiry] = time.Now().Add(time.Duration(expiresIn) * time.Second).UnixMilli()
					saved = true
					if err := session.Save(r, w); err != nil {
						ws.logger().Warn("Failed to persist refreshed Hub token to session", "error", err)
					}
				} else {
					ws.logger().Debug("Failed to refresh Hub token", "error", err)
				}
			}
		}

		// clearSession ends the session and answers the request: a JSON
		// 401 for a browser, otherwise the request continues without a
		// token and the hub returns 401.
		clearSession := func() {
			for key := range session.Values {
				delete(session.Values, key)
			}
			session.Options.MaxAge = -1
			if err := session.Save(r, w); err != nil {
				ws.logger().Warn("Failed to clear invalid session", "error", err)
			}

			if isBrowserRequest(r) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				_ = json.NewEncoder(w).Encode(map[string]interface{}{
					"error": map[string]string{
						"code":    "session_expired",
						"message": "Your session has expired. Please sign in again.",
					},
				})
				return
			}
			// Non-browser: let Hub return 401.
			next.ServeHTTP(w, r)
		}

		// If token is still invalid after refresh attempt, the signing key
		// was likely rotated, or the refresh was refused (account not
		// active, or the session generation differs from the users row).
		// Clear the session and force re-login.
		if !tokenValid {
			ws.logger().Info("Hub token irrecoverably invalid, clearing session",
				"user_id", session.Values[sessKeyUserID])
			clearSession()
			return
		}

		// Check token expiry and proactively refresh if needed.
		if expiryMs, ok := session.Values[sessKeyHubTokenExpiry].(int64); ok {
			if time.Now().UnixMilli() >= expiryMs {
				refreshToken, _ := session.Values[sessKeyHubRefreshToken].(string)
				if refreshToken != "" && ws.userTokenSvc != nil {
					newAccess, newRefresh, expiresIn, err := ws.refreshHubTokens(r.Context(), refreshToken)
					if errors.Is(err, errHubRefreshRefused) {
						ws.logger().Info("Hub token refresh refused, clearing session",
							"user_id", session.Values[sessKeyUserID])
						clearSession()
						return
					}
					if err == nil {
						accessToken = newAccess
						session.Values[sessKeyHubAccessToken] = newAccess
						session.Values[sessKeyHubRefreshToken] = newRefresh
						session.Values[sessKeyHubTokenExpiry] = time.Now().Add(time.Duration(expiresIn) * time.Second).UnixMilli()
						saved = true
						if err := session.Save(r, w); err != nil {
							ws.logger().Warn("Failed to persist refreshed Hub token to session", "error", err)
						}
					}
				}
			}
		}

		// API requests skip sessionAuthMiddleware (isPublicRoute), so this
		// is their re-save point: a session read under a non-active keyring
		// generation goes back under the active one (once; a refresh above
		// already saved it under the active generation).
		//
		// Pilot behaviour (ptone/scion#1530 Phase 1): this runs before the
		// hub authorizes the request, so a request the hub then refuses
		// (for example a suspended user) still gets its session re-saved.
		// The re-save writes identical contents under the active pair,
		// extends no token expiry and confers nothing; gating it on the
		// response status would need a ResponseWriter wrapper that risks
		// the streaming, Flush and Hijack paths of the API mux.
		if !saved {
			ws.resaveUnderActiveGeneration(w, r, session)
		}

		// Clone the request and inject the Authorization header.
		r2 := r.Clone(authctx.WithCookieBridged(r.Context()))
		r2.Header.Set("Authorization", "Bearer "+accessToken)
		next.ServeHTTP(w, r2)
	})
}

// errHubRefreshRefused is returned by refreshHubTokens when the users row
// refuses the refresh: the account is not active, or the refresh token's
// session generation differs from the row's.
var errHubRefreshRefused = errors.New("hub token refresh refused")

// refreshHubTokens rotates the session's hub token pair from its refresh
// token. With a store, the users row must be active and its session
// generation must equal the refresh token's (any difference refuses with
// errHubRefreshRefused). The row is read only to compare: the new pair
// carries the presented refresh token's own session generation, never a
// fresh row read. Without a store (standalone web) nothing is compared and
// the hub's bearer arm decides on use.
func (ws *WebServer) refreshHubTokens(ctx context.Context, refreshToken string) (accessToken, newRefreshToken string, expiresIn int64, err error) {
	claims, err := ws.userTokenSvc.ValidateRefreshToken(refreshToken)
	if err != nil {
		return "", "", 0, fmt.Errorf("invalid refresh token: %w", err)
	}
	email := claims.Email
	displayName := claims.DisplayName
	role := claims.Role
	if ws.store != nil {
		u, uErr := checkUserAccount(ctx, ws.store, PrincipalContext{Kind: PrincipalKindUser, ID: claims.UserID})
		switch refusal := classifyUserAccount(u, uErr); refusal {
		case accountAllowed:
			email = u.Email
			displayName = u.DisplayName
			role = u.Role
		case accountLookupFault:
			return "", "", 0, fmt.Errorf("hub token refresh: user lookup failed: %w", uErr)
		default:
			ws.logger().Warn("Hub token refresh refused: account not active",
				"user_id", claims.UserID, "reason", accountRefusalReason(refusal))
			return "", "", 0, errHubRefreshRefused
		}
		if reason := sessionGenerationRefusal(claims.SessionGeneration, u.SessionGeneration); reason != "" {
			logSessionGenerationRefusal(ctx, ws.logger(), "web_refresh", claims.UserID, claims.SessionGeneration, u.SessionGeneration, reason)
			return "", "", 0, errHubRefreshRefused
		}
		if claims.LoginIdentityID != "" {
			binding, bErr := ws.store.GetExternalIdentityByID(ctx, claims.LoginIdentityID)
			switch {
			case errors.Is(bErr, store.ErrNotFound) || (bErr == nil && (binding == nil || binding.UserID != claims.UserID)):
				ws.logger().Warn("Hub token refresh refused: login identity unlinked",
					"user_id", claims.UserID, "login_identity_id", claims.LoginIdentityID)
				return "", "", 0, errHubRefreshRefused
			case bErr != nil:
				return "", "", 0, fmt.Errorf("hub token refresh: login identity lookup failed: %w", bErr)
			}
		}
	}
	return ws.userTokenSvc.MintTokenPair(UserTokenSubject{
		UserID:            claims.UserID,
		Email:             email,
		DisplayName:       displayName,
		Role:              role,
		SessionGeneration: claims.SessionGeneration,
		ClientType:        claims.ClientType,
		ViewAsMember:      claims.ViewAsMember && claims.ClientType == ClientTypeWeb,
		LoginIdentityID:   claims.LoginIdentityID,
		LoginEmail:        claims.LoginEmail,
		LoginHostedDomain: claims.LoginHostedDomain,
		AuthTime:          claims.AuthTime,
	})
}

// registerRoutes sets up the web server routes.
func (ws *WebServer) registerRoutes() {
	ws.mux.HandleFunc("/healthz", ws.handleHealthz)
	ws.mux.HandleFunc("/health", ws.handleHealthz)
	ws.mux.Handle("/assets/", ws.staticHandler())
	ws.mux.Handle("/shoelace/", ws.staticHandler())
	ws.mux.HandleFunc("/brand/", ws.handleBrandAsset)
	ws.mux.HandleFunc("/manifest.webmanifest", ws.handleWebManifest)
	// Auth routes (no session auth required)
	ws.mux.HandleFunc("/auth/login", ws.handleOAuthLogin)
	ws.mux.HandleFunc("/auth/login/", ws.handleOAuthLogin)
	ws.mux.HandleFunc("/auth/callback/", ws.handleOAuthCallback)
	ws.mux.HandleFunc("/auth/link/callback/google", ws.handleIdentityLinkCallback)
	ws.mux.HandleFunc("/auth/merge/callback/google", ws.handleIdentityMergeCallback)
	ws.mux.HandleFunc("/auth/logout", ws.handleLogout)
	ws.mux.HandleFunc("/auth/me", ws.handleAuthMe)
	ws.mux.HandleFunc("/auth/view-as-member", ws.handleViewAsMember)
	ws.mux.HandleFunc("/auth/providers", ws.handleAuthProviders)
	ws.mux.HandleFunc("/auth/debug", ws.handleAuthDebug)
	ws.mux.HandleFunc(devLaunchPath, ws.handleDevLaunch)
	ws.mux.HandleFunc(devSignInPath, ws.handleDevSignIn)
	// Test identity web sessions (ptone/scion#4240, WS1): redeem a
	// single-use web-login code. 404 unless available on this hub.
	ws.mux.HandleFunc("/auth/test-identity/redeem", ws.handleTestIdentityRedeem)
	// Test-login endpoint for integration testing (gated by EnableTestLogin)
	ws.mux.HandleFunc("/api/v1/auth/test-login", ws.handleTestLogin)
	// SSE event stream (protected by session auth middleware)
	ws.mux.HandleFunc("/events", ws.handleSSE)
	// SPA catch-all (protected by session auth middleware)
	ws.mux.HandleFunc("/", ws.spaHandler())
}

// handleHealthz returns the web server health status.
// In standalone mode, only the web sub-object is included.
// In combo mode (with hub/broker health providers), a composite response
// is returned with backward-compatible top-level fields.
func (ws *WebServer) handleHealthz(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	webHealth := &WebHealthInfo{
		Status:          "ok",
		AssetsDir:       ws.config.AssetsDir,
		AssetsEmbedded:  web.AssetsEmbedded,
		WebAssetsCommit: readWebAssetsCommit(ws.assets),
	}

	resp := CompositeHealthResponse{
		Status:       "healthy",
		Version:      "0.1.0",
		ScionVersion: version.Short(),
		Web:          webHealth,
	}

	// Include Hub health if a provider is registered.
	if ws.hubHealthProvider != nil {
		hubHealth := ws.hubHealthProvider(ctx)
		resp.Hub = hubHealth

		// Inherit top-level version/uptime from hub health if available.
		// Same severity semantics as GetHealthInfo: the composite is the
		// worst of its components, so an unhealthy hub (critical check
		// failed) makes the composite unhealthy, not merely degraded.
		if h, ok := hubHealth.(interface{ HealthStatus() string }); ok {
			resp.Status = worseHealthStatus(resp.Status, h.HealthStatus())
		}
		// Use hub's uptime as the authoritative uptime.
		if h, ok := hubHealth.(*HealthResponse); ok {
			resp.Uptime = h.Uptime
			resp.Version = h.Version
			resp.ScionVersion = h.ScionVersion
		}
	} else {
		// No hub provider — use the web server's own uptime.
		resp.Uptime = time.Since(ws.startTime).Round(time.Second).String()
	}

	// Include Broker health if a provider is registered.
	if ws.brokerHealthProvider != nil {
		brokerHealth := ws.brokerHealthProvider(ctx)
		resp.Broker = brokerHealth

		if h, ok := brokerHealth.(interface{ HealthStatus() string }); ok {
			resp.Status = worseHealthStatus(resp.Status, h.HealthStatus())
		}
	}

	status := http.StatusOK
	if ws.shutdownMark.shuttingDown() {
		webHealth.Status = "shutting_down"
		resp.Status = HealthStatusUnhealthy
		status = http.StatusServiceUnavailable
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(resp)
}

// webBuildCommitPath is the build commit stamp written into web/dist/client
// by web/scripts/stamp-build-commit.mjs during `npm run build`.
const (
	webBuildCommitPath     = ".build-commit"
	maxWebBuildCommitBytes = 128
)

var validWebBuildCommit = regexp.MustCompile(`^[0-9a-f]{7,64}(-dirty)?$`)

// readWebAssetsCommit returns the validated commit stamp from an embedded web
// asset filesystem, or "" when no assets are embedded or the stamp is absent,
// oversized, blank, or not a valid hex commit with optional -dirty suffix.
func readWebAssetsCommit(fsys fs.FS) string {
	if fsys == nil {
		return ""
	}
	f, err := fsys.Open(webBuildCommitPath)
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()

	raw, err := io.ReadAll(io.LimitReader(f, maxWebBuildCommitBytes+1))
	if err != nil || len(raw) > maxWebBuildCommitBytes {
		return ""
	}
	commit := strings.TrimSpace(string(raw))
	if !validWebBuildCommit.MatchString(commit) {
		return ""
	}
	return commit
}

// staticHandler returns an http.Handler that serves static assets.
// The handler checks ws.assets/ws.assetsDisk at serve time (not registration
// time) so that tests can override these fields after construction.
func (ws *WebServer) staticHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws.serveStaticAsset(w, r)
	})
}

func (ws *WebServer) serveStaticAsset(w http.ResponseWriter, r *http.Request) {
	if ws.assetsDisk == "" && ws.assets == nil {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		w.WriteHeader(http.StatusNotFound)
		_, _ = fmt.Fprint(w, renderNoAssetsPage(ws.resolvedBranding()))
		return
	}

	var staticFS http.FileSystem
	if ws.assetsDisk != "" {
		// Like http.Dir, but nothing outside the directory (by ".." or a
		// symlink) and no *.br/*.gz sibling is opened.
		staticFS = webassets.DirFileSystem(ws.assetsDisk)
	} else {
		// Like http.FS, but no *.br/*.gz sibling is opened.
		staticFS = webassets.FSFileSystem(ws.assets)
	}

	// Go's built-in MIME table has no entry for these, and the system
	// table (if any) varies by host, so set them explicitly. URL paths
	// always use "/", so use path.Ext rather than filepath.Ext.
	if ct, ok := staticContentTypes[strings.ToLower(path.Ext(r.URL.Path))]; ok {
		w.Header().Set("Content-Type", ct)
	}

	// Set here for the file server fallback (and the 404s below); Serve sets
	// the same value through the same policy.
	w.Header().Set("Cache-Control", ws.staticCacheControl(r.URL.Path))

	// The mux cleans only the escaped path, so a decoded path can still
	// hold dot segments or empty segments (from %2e or %2f). Such a path is
	// refused rather than cleaned, and a precompressed sibling is never
	// served by its own name, so the name the file server would open is
	// always the name checked here.
	// A segment starting with a dot (such as .vite) is never public.
	clean := cleanStaticPath(r.URL.Path)
	if clean != r.URL.Path || webassets.IsVariantName(clean) || hasDotSegment(clean) || strings.Contains(clean, "\\") {
		http.NotFound(w, r)
		return
	}

	// Indexed files are served with their precompressed variant (br, gzip)
	// and an ETag; anything else (unindexed paths) falls back to the file
	// server below. Directories are never listed.
	if srv := ws.staticAssets(); srv != nil && srv.Serve(w, r, ws.staticCacheControl) {
		return
	}
	if isStaticDir(staticFS, clean) {
		http.NotFound(w, r)
		return
	}
	http.FileServer(staticFS).ServeHTTP(w, r)
}

// hasDotSegment reports whether any segment of the slash path p starts
// with a dot (for example /.vite/manifest.json or /assets/.hidden).
// A segment starts with a dot exactly when the path does or a "/." occurs
// in it, so the check scans the path without allocating.
func hasDotSegment(p string) bool {
	return strings.HasPrefix(p, ".") || strings.Contains(p, "/.")
}

// firstSegmentIsDot reports whether the first segment of the URL path p
// starts with a dot (for example /.vite/manifest.json). No client-side
// route lives there.
func firstSegmentIsDot(p string) bool {
	return strings.HasPrefix(strings.TrimPrefix(p, "/"), ".")
}

// isStaticDir reports whether the clean request path names a directory of
// the asset file system.
func isStaticDir(fsys http.FileSystem, clean string) bool {
	f, err := fsys.Open(path.Clean(clean))
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	return err == nil && info.IsDir()
}

// cleanStaticPath cleans a URL path the way http.ServeMux does: rooted,
// path.Clean, and a trailing slash kept (so directory paths stay as they
// are).
func cleanStaticPath(p string) string {
	if p == "" {
		return "/"
	}
	if p[0] != '/' {
		p = "/" + p
	}
	np := path.Clean(p)
	if p[len(p)-1] == '/' && np != "/" {
		np += "/"
	}
	return np
}

// Cache-Control values of static assets (see staticCacheControl).
const (
	cacheControlImmutable = "public, max-age=31536000, immutable"
	cacheControlOneDay    = "public, max-age=86400"
	cacheControlNoCache   = "no-cache"
)

// staticCacheControl is the Cache-Control of a static asset. Files Vite
// fingerprinted (listed in its build manifest) are named by their content,
// so they are cached for a year and never revalidated. A hex-hashed name
// that the manifest does not list only looks content-addressed, so it is
// cached for a day. The unhashed entry (assets/main.js) and every other
// file are revalidated on each use (cheap: they carry an ETag).
func (ws *WebServer) staticCacheControl(requestPath string) string {
	switch {
	case ws.fingerprintedAssets[requestPath]:
		return cacheControlImmutable
	case isHashedAsset(requestPath):
		return cacheControlOneDay
	default:
		return cacheControlNoCache
	}
}

// staticContentTypes maps file extensions missing from Go's built-in MIME
// table to the Content-Type served for them.
var staticContentTypes = map[string]string{
	".ico":         "image/x-icon",
	".webmanifest": "application/manifest+json",
}

// viteManifestPath is where Vite writes its build manifest inside the
// client build (build.manifest in web/vite.config.ts).
const viteManifestPath = ".vite/manifest.json"

// viteManifestChunk is the part of a Vite manifest entry the hub reads.
type viteManifestChunk struct {
	File    string   `json:"file"`
	CSS     []string `json:"css"`
	Assets  []string `json:"assets"`
	IsEntry bool     `json:"isEntry"`
	// Imports lists the manifest keys of the chunks this one imports
	// statically (dynamic imports are in dynamicImports, not read here).
	Imports []string `json:"imports"`
}

// fingerprintSegment is a sanity check on the names the Vite manifest
// lists: the name must end in -<8 or more URL-safe base64 characters>.ext.
// It is not a strict hash match; the manifest is what says a file is
// fingerprinted.
var fingerprintSegment = regexp.MustCompile(`-[A-Za-z0-9_-]{8,}\.[A-Za-z0-9]+$`)

// readViteManifest reads and parses the Vite build manifest from the asset
// source (embedded FS or --web-assets-dir). ok is false when there is no
// usable manifest: a missing one (an older build or the dev server) is
// logged at Info; an unreadable or unparseable one is logged at Warn and is
// never used partially. Without a manifest only the hex rule in
// isHashedAsset gives the long cache lifetime, and the shell carries no
// module preload hints.
//
// It runs once, and only when assets were detected. If --web-assets-dir is
// replaced or rebuilt while the hub runs, what was read from it describes
// the earlier build until the hub restarts.
func (ws *WebServer) readViteManifest() (manifest map[string]viteManifestChunk, ok bool) {
	var (
		raw    []byte
		err    error
		source string
	)
	switch {
	case ws.assetsDisk != "":
		source = "disk"
		raw, err = os.ReadFile(filepath.Join(ws.assetsDisk, filepath.FromSlash(viteManifestPath)))
	case ws.assets != nil:
		source = "embedded"
		raw, err = fs.ReadFile(ws.assets, viteManifestPath)
	default:
		return nil, false
	}
	if errors.Is(err, fs.ErrNotExist) {
		ws.logger().Info("No Vite build manifest; only hex-named assets get the long cache lifetime and the shell has no module preload hints", "source", source)
		return nil, false
	}
	if err != nil {
		ws.logger().Warn("Vite build manifest unreadable; only hex-named assets get the long cache lifetime and the shell has no module preload hints", "source", source, "error", err)
		return nil, false
	}
	if err := json.Unmarshal(raw, &manifest); err != nil {
		ws.logger().Warn("Vite build manifest does not parse; only hex-named assets get the long cache lifetime and the shell has no module preload hints", "source", source, "error", err)
		return nil, false
	}
	ws.logger().Debug("Vite build manifest loaded", "source", source, "chunks", len(manifest))
	return manifest, true
}

// fingerprintedAssetsFromManifest returns the request paths of every file
// Vite fingerprinted: each chunk's file (except the entry, assets/main.js,
// which is not hashed) and the CSS and assets it lists. Only clean relative
// paths that carry a hash segment are kept.
func fingerprintedAssetsFromManifest(manifest map[string]viteManifestChunk) map[string]bool {
	set := make(map[string]bool)
	add := func(p string) {
		if requestPath, ok := fingerprintedRequestPath(p); ok {
			set[requestPath] = true
		}
	}
	for _, chunk := range manifest {
		if !chunk.IsEntry {
			add(chunk.File)
		}
		for _, p := range chunk.CSS {
			add(p)
		}
		for _, p := range chunk.Assets {
			add(p)
		}
	}
	return set
}

// shellPreloadPath is the shape a modulepreload href must have: a .js path
// of plain URL-safe characters. Vite's chunk names always fit; anything else
// in the manifest is skipped rather than escaped into the shell.
var shellPreloadPath = regexp.MustCompile(`^/assets/[A-Za-z0-9_./-]+\.js$`)

// shellEntryFile is the manifest file of the client entry, the module the
// shell loads with <script type="module" src="/assets/main.js">.
const shellEntryFile = "assets/main.js"

// shellModulePreloadsFromManifest returns the request paths the shell hints
// with <link rel="modulepreload">: the JavaScript chunks the entry imports
// statically, directly or through other static imports, in a stable
// depth-first order. The entry itself is left out (the shell's module script
// already requests it), and so are dynamic imports (loaded on demand) and
// any path that is not a clean, fingerprinted .js path under assets/ made
// of URL-safe characters.
//
// Manifest "imports" are manifest keys, not file names, so each one is
// looked up to find its file. No stylesheet is linked: the CSS these chunks
// list is applied at runtime today (Vite's preload helper adds it when a
// lazy chunk that needs it loads), and linking it from the shell would
// change when it applies and where it sits in the cascade.
func shellModulePreloadsFromManifest(manifest map[string]viteManifestChunk) []string {
	entryKey := ""
	for key, chunk := range manifest {
		if chunk.IsEntry && chunk.File == shellEntryFile {
			entryKey = key
			break
		}
	}
	if entryKey == "" {
		return nil
	}
	var preloads []string
	seen := map[string]bool{entryKey: true}
	var walk func(key string)
	walk = func(key string) {
		for _, imp := range manifest[key].Imports {
			if seen[imp] {
				continue
			}
			seen[imp] = true
			chunk, ok := manifest[imp]
			if !ok {
				continue
			}
			if requestPath, ok := fingerprintedRequestPath(chunk.File); ok && shellPreloadPath.MatchString(requestPath) {
				preloads = append(preloads, requestPath)
			}
			walk(imp)
		}
	}
	walk(entryKey)
	return preloads
}

// fingerprintedRequestPath maps a manifest path (relative to the client
// build, e.g. assets/x-AbCd1234.js) to its request path (/assets/x-AbCd1234.js).
// It accepts only clean relative paths: no scheme, no absolute path, no ".."
// segment, no backslash; and only names with a hash segment.
func fingerprintedRequestPath(p string) (string, bool) {
	if p == "" || strings.Contains(p, ":") || strings.Contains(p, "\\") || strings.HasPrefix(p, "/") {
		return "", false
	}
	if path.Clean(p) != p || p == ".." || strings.HasPrefix(p, "../") {
		return "", false
	}
	if !fingerprintSegment.MatchString(path.Base(p)) {
		return "", false
	}
	return "/" + p, true
}

// isHashedAsset checks if a path looks like it contains a content hash.
// Vite produces filenames like "chunk-abc12345.js" or "style-abc12345.css".
func isHashedAsset(path string) bool {
	// Look for the pattern: name-<hash>.ext where hash is hex chars
	lastDot := strings.LastIndex(path, ".")
	if lastDot <= 0 {
		return false
	}
	name := path[:lastDot]
	lastDash := strings.LastIndex(name, "-")
	if lastDash <= 0 || lastDash >= len(name)-1 {
		return false
	}
	hash := name[lastDash+1:]
	if len(hash) < 6 {
		return false
	}
	for _, c := range hash {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') && (c < 'A' || c > 'F') {
			return false
		}
	}
	return true
}

// resolveAPIPath maps a browser URL path to the Hub API endpoint that should
// be prefetched for SSR hydration. Returns "" for paths with no prefetch.
//
// Only routes whose page consumes the prefetched response are listed. The
// /agents and /projects list pages load their own windowed or scoped lists,
// so prefetching the unscoped lists for them was discarded server work (and,
// for a large agent list, a slower and much larger shell).
func resolveAPIPath(urlPath string) string {
	// Trim trailing slash for consistent matching
	p := strings.TrimRight(urlPath, "/")

	switch {
	case strings.HasPrefix(p, "/agents/") && strings.Count(p, "/") == 2:
		// /agents/{id} -> /api/v1/agents/{id}
		return "/api/v1" + p
	case strings.HasPrefix(p, "/projects/") && strings.Count(p, "/") == 2:
		// /projects/{id} -> /api/v1/projects/{id}
		return "/api/v1" + p
	case p == "/skills":
		return "/api/v1/skills"
	case strings.HasPrefix(p, "/skills/") && strings.Count(p, "/") == 2:
		return "/api/v1" + p
	default:
		return ""
	}
}

// resolveLiveAvatarURL returns the sanitized live users-row avatar URL when
// non-empty, falling back to the sanitized session avatar URL only when the
// row value is empty.
func resolveLiveAvatarURL(rowAvatarURL, sessionAvatarURL string) string {
	if rowAvatarURL != "" {
		return sanitizeAvatarURL(rowAvatarURL)
	}
	return sanitizeAvatarURL(sessionAvatarURL)
}

// prefetchPageData builds the initial page data JSON for the __SCION_DATA__
// script tag. It always includes user info from the session, and optionally
// prefetches page data from the Hub API via an in-process call.
func (ws *WebServer) prefetchPageData(r *http.Request) template.JS {
	// Build user info from session context (set by auth middleware).
	type pageUser struct {
		ID           string `json:"id"`
		Email        string `json:"email"`
		Name         string `json:"name"`
		AvatarURL    string `json:"avatarUrl,omitempty"`
		Role         string `json:"role,omitempty"`
		ViewAsMember bool   `json:"viewAsMember,omitempty"`
		// TestIdentity is set for a test identity web session (WS1), as
		// in GET /auth/me; the web shell shows the identity chip from it.
		TestIdentity *webTestIdentityInfo `json:"testIdentity,omitempty"`
	}

	type pageDataEnvelope struct {
		Path  string      `json:"path"`
		Title string      `json:"title"`
		User  *pageUser   `json:"user,omitempty"`
		Data  interface{} `json:"data,omitempty"`
		// ReadinessMarks is written only when it is on and the page has a
		// signed-in user, who can read the same value from GET
		// /api/v1/profiling. Otherwise it is omitted.
		ReadinessMarks bool `json:"readinessMarks,omitempty"`
		// Experiments is the "experiments" map of GET /api/v1/experiments,
		// as that endpoint answered the session user in-process. Omitted for
		// an anonymous shell or when the endpoint did not answer 200.
		Experiments map[string]bool `json:"experiments,omitempty"`
		// Branding carries Hub-wide UI branding on both authenticated and
		// anonymous (/login, /invite) shells when customized.
		Branding *config.PublicBranding `json:"branding,omitempty"`
	}

	resolvedBranding := ws.resolvedBranding()
	envelope := pageDataEnvelope{
		Path:     r.URL.Path,
		Title:    resolvedBranding.Name,
		Branding: resolvedBranding.Public(),
	}

	// Populate user from session context, preferring the live users row for
	// Name and AvatarURL so profile updates take effect without re-login.
	if u := getWebSessionUser(r.Context()); u != nil {
		envelope.Branding = resolvedBranding.PublicAuthenticated()
		liveName := u.Name
		var rowAvatar string
		dbRow, hasDBRow := r.Context().Value(dbUserContextKey{}).(*store.User)
		if hasDBRow && dbRow != nil && dbRow.ID == u.UserID {
			liveName = dbRow.DisplayName
			rowAvatar = dbRow.AvatarURL
		} else if profile, ok := loadUserProfile(r.Context(), ws.store, u.UserID); ok {
			liveName = profile.DisplayName
			rowAvatar = profile.AvatarURL
		}
		envelope.User = &pageUser{
			ID:           u.UserID,
			Email:        u.Email,
			Name:         liveName,
			AvatarURL:    resolveLiveAvatarURL(rowAvatar, u.AvatarURL),
			Role:         u.Role,
			ViewAsMember: u.ViewAsMember,
		}
		// The session middleware admitted this request; a test identity
		// row here means a valid test identity web session.
		if hasDBRow && dbRow != nil && testIdentityRowByKind(dbRow) && dbRow.ID == u.UserID {
			if m, _ := ws.readTestIdentityMarker(r); m != nil && m.UserID == dbRow.ID {
				envelope.User.TestIdentity = &webTestIdentityInfo{ExpiresAt: time.UnixMilli(m.Expiry).UTC()}
			}
		}
		if ws.profiling != nil {
			envelope.ReadinessMarks = ws.profiling.ReadinessMarksEnabled()
		}
	}

	// Read access token from session for the synthetic requests below.
	var accessToken string
	if ws.hubHandler != nil {
		if session, err := ws.sessionStore.Get(r, webSessionName); err == nil {
			accessToken, _ = session.Values[sessKeyHubAccessToken].(string)
		}
	}

	// Prefetch API data and resolved experiments under one shared 2-second
	// deadline (ptone/scion#5699) so the worst-case shell delay stays bounded
	// at 2 seconds across both in-process calls.
	const prefetchBudget = 2 * time.Second
	apiPath := resolveAPIPath(r.URL.Path)
	wantPageData := apiPath != "" && ws.hubHandler != nil
	wantExperiments := envelope.User != nil && accessToken != "" && ws.hubHandler != nil
	if wantPageData || wantExperiments {
		prefetchCtx, cancel := context.WithTimeout(r.Context(), prefetchBudget)
		defer cancel()

		// Prefetch API data if Hub is mounted and the route maps to an API path.
		if wantPageData {
			if body, ok := ws.prefetchHubGET(prefetchCtx, apiPath, accessToken); ok {
				var apiData interface{}
				if err := json.Unmarshal(body, &apiData); err == nil {
					envelope.Data = apiData
				}
			}
		}

		// Embed the resolved experiment map (ptone/scion#2489), so the client
		// can skip its boot request for GET /api/v1/experiments. Only for a
		// signed-in shell with a session hub token, and only through that
		// endpoint itself, called in-process as the session user: the hub's own
		// route authorization decides, exactly as for the client's request. An
		// anonymous shell (login, invite, a visitor without a session) never
		// carries it; any non-200 answer leaves it out and the client falls
		// back to its own request.
		if wantExperiments {
			if body, ok := ws.prefetchHubGET(prefetchCtx, "/api/v1/experiments", accessToken); ok {
				var exp experimentsResponse
				if err := json.Unmarshal(body, &exp); err == nil && exp.Experiments != nil {
					envelope.Experiments = exp.Experiments
				}
			}
		}
	}

	raw, err := json.Marshal(envelope)
	if err != nil {
		ws.logger().Error("Failed to marshal SSR page data", "error", err)
		return template.JS("{}")
	}

	return template.JS(safeJSONForHTML(string(raw)))
}

// prefetchHubGET serves a synthetic GET for apiPath through the mounted Hub
// API in-process, with accessToken (if any) as the bearer token, and
// returns the body of a 200 answer. Callers supply the deadline on ctx
// (prefetchPageData shares one 2-second deadline across all prefetches for a
// shell). The shell head is already sent when this runs (spaHandler), so a
// panic here must not cut the document short: it degrades to no data, like a
// timeout or an error status. ctx is used for cancellation and deadline only:
// the request's identity comes from the Authorization header alone (the web
// session user lives under a context key the hub does not read), so the token
// decides.
func (ws *WebServer) prefetchHubGET(ctx context.Context, apiPath, accessToken string) ([]byte, bool) {
	if ctx.Err() != nil {
		return nil, false
	}

	apiReq, err := http.NewRequestWithContext(ctx, http.MethodGet, apiPath, nil)
	if err != nil {
		return nil, false
	}
	if accessToken != "" {
		apiReq.Header.Set("Authorization", "Bearer "+accessToken)
	}
	rec := httptest.NewRecorder()
	panicked := func() (panicked bool) {
		defer func() {
			if p := recover(); p != nil {
				panicked = true
				ws.logger().Error("SPA shell page data prefetch panicked; rendering the shell without it", "path", apiPath, "panic_type", fmt.Sprintf("%T", p))
			}
		}()
		ws.hubHandler.ServeHTTP(rec, apiReq)
		return false
	}()
	if panicked || rec.Code != http.StatusOK {
		return nil, false
	}
	return rec.Body.Bytes(), true
}

// hasWebAssets reports whether the server has web assets available to serve.
// The result is cached at startup by detectWebAssets since the asset state
// does not change at runtime.
func (ws *WebServer) hasWebAssets() bool {
	return ws.hasAssets
}

// detectWebAssets checks whether web assets are available, either from an
// embedded FS or a filesystem directory. It verifies the presence of the
// core entry point (assets/main.js) to ensure the UI is actually built and
// ready to serve. Called once at startup; the result is cached in hasAssets.
func (ws *WebServer) detectWebAssets() bool {
	if ws.assetsDisk != "" {
		p := filepath.Join(ws.assetsDisk, "assets", "main.js")
		_, err := os.Stat(p)
		return err == nil
	}
	if ws.assets != nil {
		_, err := fs.Stat(ws.assets, "assets/main.js")
		return err == nil
	}
	return false
}

// perUserPageCacheControl is the Cache-Control of an HTML document that
// embeds per-user data, such as the SPA shell with its __SCION_DATA__
// object (the session user and the API response prefetched as that user).
// no-store keeps the browser and any shared cache from storing it, so a
// history navigation never restores a copy rendered for an earlier
// session. Static assets keep their own headers (see serveStaticAsset).
const perUserPageCacheControl = "no-store"

// isPreAuthSPARoute reports whether path is a pre-auth or first-run setup
// SPA page that must never receive microphone permissions.
func isPreAuthSPARoute(path string) bool {
	return path == "/login" || path == "/invite" || path == "/onboarding"
}

// spaHandler returns the SPA shell HTML for any route not matched by other handlers.
func (ws *WebServer) spaHandler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// Check if the request matches a real static file (e.g. root-level
		// public assets like notification icons) before falling through to
		// the SPA shell. Without this, files in web/public/ that don't live
		// under /assets/ or /shoelace/ would get the HTML shell instead.
		if r.URL.Path != "/" && ws.tryServeStaticFile(w, r) {
			return
		}
		// A path whose first segment starts with a dot (such as
		// /.vite/manifest.json) is neither a public file nor a client-side
		// route. A deeper dot segment can be part of a route, so it still
		// gets the shell.
		if firstSegmentIsDot(r.URL.Path) {
			http.NotFound(w, r)
			return
		}

		// When no web assets are available (e.g. binary built via `go install`
		// without embedded assets), serve a self-contained error page instead
		// of the SPA shell which would render as a blank page.
		if !ws.hasWebAssets() {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set("Cache-Control", "no-cache")
			w.WriteHeader(http.StatusOK)
			_, _ = fmt.Fprint(w, renderNoAssetsPage(ws.resolvedBranding()))
			return
		}

		nonce := scriptNonceForShell(w, r)
		setShellReportHeaders(w.Header())
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", perUserPageCacheControl)
		if getWebSessionUser(r.Context()) != nil &&
			!isPreAuthSPARoute(r.URL.Path) &&
			ws.voiceModeEnabled() {
			w.Header().Set("Permissions-Policy", webVoicePermissionsPolicy)
		}
		w.WriteHeader(http.StatusOK)

		if ws.shellTmpl == nil {
			http.Error(w, "SPA shell template not available", http.StatusInternalServerError)
			return
		}

		branding := ws.resolvedBranding()
		appleTouchHref := branding.AppleTouchIconURL
		if appleTouchHref == "" {
			appleTouchHref = "/apple-touch-icon.png"
		}
		themeColor := branding.ThemeColor
		if themeColor == "" {
			themeColor = config.DefaultBrandThemeColor
		}
		var brandingCSS template.CSS
		if (branding.HasCustomPalette || branding.HasCustomStyle) && branding.CSSText != "" {
			brandingCSS = template.CSS(branding.CSSText)
		}
		data := spaShellData{
			IsLoginPage:        r.URL.Path == "/login",
			IsInvitePage:       r.URL.Path == "/invite",
			IsOnboardingPage:   r.URL.Path == "/onboarding",
			BrandTitle:         branding.Name,
			HasCustomFavicon:   branding.FaviconURL != "",
			FaviconHref:        branding.FaviconURL,
			FaviconType:        branding.FaviconMediaType,
			AppleTouchIconHref: appleTouchHref,
			ThemeColor:         themeColor,
			HasCustomFontSans:  branding.FontSans != "" && branding.FontSans != config.BrandFontSansDefault,
			BrandFontSansURL:   branding.FontSansStylesheetURL,
			BrandingCSS:        brandingCSS,
			ModulePreloads:     ws.shellModulePreloads,
			ScriptNonce:        nonce,
		}
		// Send the head first and flush it, so the browser starts fetching
		// the entry and its preloaded chunks while the page data is
		// prefetched (which can take up to its 2-second deadline). Every
		// response header is already set above. The head holds no
		// per-request data. A writer that cannot flush just buffers.
		if err := ws.shellTmpl.ExecuteTemplate(w, "head", data); err != nil {
			ws.logger().Error("Failed to render SPA shell head", "error", err)
			return
		}
		if err := http.NewResponseController(w).Flush(); err != nil && !errors.Is(err, http.ErrNotSupported) {
			ws.logger().Debug("Failed to flush SPA shell head", "error", err)
		}
		data.InitialData = ws.prefetchPageData(r)
		if err := ws.shellTmpl.ExecuteTemplate(w, "body", data); err != nil {
			ws.logger().Error("Failed to render SPA shell body", "error", err)
		}
	}
}

// tryServeStaticFile attempts to serve the request as a static file from the
// asset filesystem. Returns true if the file was found and served, false if
// the path does not correspond to a real file.
func (ws *WebServer) tryServeStaticFile(w http.ResponseWriter, r *http.Request) bool {
	// Clean the path and strip the leading slash for fs.Open.
	name := strings.TrimPrefix(filepath.ToSlash(r.URL.Path), "/")
	if name == "" {
		return false
	}
	// A non-clean decoded path (dot or empty segments left by %2e or %2f),
	// a precompressed sibling (*.br, *.gz, checked on the clean name), a
	// path with a segment starting with a dot (such as .vite), and any path
	// containing a backslash are never public files: treat them as missing.
	clean := cleanStaticPath(r.URL.Path)
	if clean != r.URL.Path || webassets.IsVariantName(clean) || hasDotSegment(clean) || strings.Contains(clean, "\\") {
		return false
	}

	if ws.assetsDisk != "" {
		f, err := webassets.DirFileSystem(ws.assetsDisk).Open(clean)
		if err != nil {
			return false
		}
		info, statErr := f.Stat()
		_ = f.Close()
		if statErr != nil || info.IsDir() {
			return false
		}
	} else if ws.assets != nil {
		f, err := ws.assets.Open(name)
		if err != nil {
			return false
		}
		// Reject directories — only serve actual files. Without this
		// check, a request for a client-side route like /chat/space/xxx
		// could match an embedded directory and be handed to
		// http.FileServer, which returns a 404 or redirect instead of
		// the SPA shell.
		info, statErr := f.Stat()
		_ = f.Close() // Close immediately — we only needed to probe existence + type.
		if statErr != nil || info.IsDir() {
			return false
		}
	} else {
		return false
	}

	ws.serveStaticAsset(w, r)
	return true
}

// sseMaxAge returns the maximum age of one new events stream: the
// configured age (default config.SSEDefaultMaxConnectionAge) with a
// per-stream +/-20% jitter, so streams that connected together do not all
// reconnect together (ptone/scion#5230).
func (ws *WebServer) sseMaxAge() time.Duration {
	base := ws.config.SSEMaxConnectionAge
	if base <= 0 {
		base = config.SSEDefaultMaxConnectionAge
	}
	u := ws.config.SSEMaxAgeJitter
	if u == nil {
		u = mathrand.Float64
	}
	return config.JitterLifetime(base, 1, u())
}

// sseWriteTimeout bounds a single SSE frame write + flush so an abandoned
// proxy or stalled TCP connection fails promptly instead of blocking the
// handler goroutine indefinitely (ptone/scion#5109).
const sseWriteTimeout = 10 * time.Second

// writeSSEFrame writes frame to w and flushes it under a bounded per-write
// deadline, clearing the deadline afterward so idle intervals remain
// unbounded. ResponseWriters that do not support deadlines (such as
// httptest.ResponseRecorder) are handled transparently.
func writeSSEFrame(w http.ResponseWriter, flusher http.Flusher, rc *http.ResponseController, frame string) (int, error) {
	deadlineSet := rc != nil && rc.SetWriteDeadline(time.Now().Add(sseWriteTimeout)) == nil
	n, err := fmt.Fprint(w, frame)
	if err == nil {
		flusher.Flush()
	}
	if deadlineSet {
		_ = rc.SetWriteDeadline(time.Time{})
	}
	return n, err
}

// handleSSE serves the Server-Sent Events endpoint. It subscribes to the
// configured EventPublisher and streams matching events to the browser.
//
// Route: GET /events?sub=<pattern>&sub=<pattern>...
func (ws *WebServer) handleSSE(w http.ResponseWriter, r *http.Request) {
	if ws.events == nil {
		http.Error(w, "event streaming not configured", http.StatusServiceUnavailable)
		return
	}

	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming not supported", http.StatusInternalServerError)
		return
	}

	subjects := r.URL.Query()["sub"]
	if len(subjects) == 0 {
		http.Error(w, "at least one sub parameter required", http.StatusBadRequest)
		return
	}

	if errMsg := validateSSESubjects(subjects); errMsg != "" {
		http.Error(w, errMsg, http.StatusBadRequest)
		return
	}

	// A test identity web session (already checked at connect by the
	// session middleware) is re-checked on every heartbeat, and the stream
	// ends at the identity's expiry at the latest.
	var tiDeadline <-chan time.Time
	tiSession := false
	if ws.sessionStore == nil {
		// Fail closed by construction: with no session store no session
		// can be decoded, so no test identity session can exist on this
		// stream and there is nothing to re-check (a bare test server).
	} else if session, err := ws.sessionStore.Get(r, webSessionName); err == nil {
		// Decided at accept time, from the user row, before wildcard
		// expansion, subject authorization and subscribe: a long-lived
		// stream must never start, nor read anything as the context user,
		// for a test identity session that fails the checks, whichever
		// middleware admitted the request (dev auth included).
		res := ws.classifyTestIdentitySession(r, session, nil)
		switch res.state {
		case tiSessionValid:
			tiSession = true
			d := time.UnixMilli(res.marker.Expiry).Sub(ws.testIdentityNow())
			if d < 0 {
				d = 0
			}
			t := time.NewTimer(d)
			defer t.Stop()
			tiDeadline = t.C
		case tiSessionInvalid, tiSessionStoreError, tiSessionUnverifiable:
			http.Error(w, "test identity session ended", http.StatusUnauthorized)
			return
		}
	}

	// Performance tracing (server.hub.perf_trace), observe only. With the
	// setting off, trace stays nil and nothing below records anything.
	var trace *PerfTrace
	if ws.config.PerfTrace {
		trace = newPerfTrace(webPerfTraceDB(ws.store))
		trace.setEndpoint(perfEndpointSSE)
		r = r.WithContext(contextWithPerfTrace(r.Context(), trace))
		defer logPerfTraceLine(perfTraceLogger(), r, trace.Snapshot, slog.String("sse_stage", "close"))
	}

	// Membership changes of the caller (an internal per-user subject, never
	// written to the client) re-run the subject authorization in the loop,
	// so a stream does not outlive the access it was opened with
	// (ptone/scion#7494). Only the caller's own subject is subscribed, and
	// it is subscribed BEFORE the expansion and authorization below: a
	// membership change published while the stream is being set up is then
	// queued and re-checked when the loop starts, instead of being missed.
	// The deferred unsubscribe releases it on every return, refusals
	// included.
	streamUserID := ""
	if su := getWebSessionUser(r.Context()); su != nil {
		streamUserID = su.UserID
	}
	streamLoginIdentityID := ""
	if ws.sessionStore != nil {
		if sess, err := ws.sessionStore.Get(r, webSessionName); err == nil {
			if lid, ok := sess.Values[sessKeyLoginIdentityID].(string); ok {
				streamLoginIdentityID = lid
			}
		}
	}
	if streamLoginIdentityID == "" {
		if u := GetUserIdentityFromContext(r.Context()); u != nil {
			streamLoginIdentityID = userIdentityLoginID(u)
		}
	}
	membershipCh, unsubscribeMembership := subscribeMembershipChanged(ws.events, streamUserID)
	defer unsubscribeMembership()

	// Expand NATS-style wildcards (e.g. project.>) into specific
	// resource-scoped subjects before authorization. This ensures the
	// subscription only covers resources the caller can actually access,
	// preventing over-subscription to events the user shouldn't see.
	expandDone := perfPhaseStart(r.Context(), perfPhaseSSEExpand)
	subjects = ws.expandSSEWildcards(r, subjects)
	expandDone()
	if len(subjects) == 0 {
		// All wildcard subjects expanded to nothing (e.g. user has no
		// accessible projects). Fail closed — deny the connection.
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		body, _ := json.Marshal(map[string]interface{}{
			"error":           "no accessible resources for requested subjects",
			"denied_subjects": []string{},
		})
		_, _ = w.Write(body)
		return
	}

	// Subject-level authorization: verify the caller has access to every
	// requested subject. This runs once at connection time, not per-event.
	authorizeDone := perfPhaseStart(r.Context(), perfPhaseSSEAuthorize)
	denied := ws.authorizeSSESubjects(r, subjects)
	authorizeDone()
	if len(denied) > 0 {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		body, _ := json.Marshal(map[string]interface{}{
			"error":           "access denied for one or more subjects",
			"denied_subjects": denied,
		})
		_, _ = w.Write(body)
		return
	}
	if streamAuthorizedHook != nil {
		streamAuthorizedHook(streamKindWebEvents)
	}

	// Disable the server's WriteTimeout for this long-lived SSE connection.
	// Without this, the global WriteTimeout (e.g. 60s) kills the stream,
	// causing reconnection churn and wasted connection-pool slots.
	rc := http.NewResponseController(w)
	if err := rc.SetWriteDeadline(time.Time{}); err != nil {
		ws.logger().Debug("Failed to clear write deadline for SSE", "error", err)
	}

	// Register the stream before subscribing (ptone/scion#5227, #5231, #5232):
	// if this request supersedes an earlier stream with the same
	// (user, browser, tab, kind) key or exceeds the per-user cap, the older
	// stream is signaled to close before the new subscription is installed.
	// Close runs on every exit path below, with the reason set where the loop
	// returns; a panic is reported as a client close.
	stream := ws.streams.RegisterWithLogger(eventStreamKeyFromRequest(r), len(subjects), ws.logger())
	closeReason := eventstreams.CloseClient
	defer func() { stream.Close(closeReason, ws.logger()) }()

	// Install the subscription before flushing headers: EventSource can start
	// its metadata snapshot as soon as the client observes the open stream.
	// Opt into stalled-subscriber eviction: browser SSE clients reconnect and
	// resync on EOF.
	ch, wasEvicted, unsubscribe := subscribeEvictable(ws.events, subjects...)
	defer unsubscribe()

	// The stream also ends when the server begins shutting down, so it
	// does not hold the HTTP drain (ptone/scion#5054).
	streamCtx, endStream := ws.shutdownMark.streamContext(r)
	defer endStream()

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	flusher.Flush()
	if trace != nil {
		logPerfTraceLine(perfTraceLogger(), r, trace.Snapshot, slog.String("sse_stage", "connect"))
	}

	// User messages are also published on agent and project subjects that
	// any reader of the agent or project may subscribe to. DM messages go
	// only to DM participants, matching the REST DM reads; other agent
	// messages follow the agent message history rule: callers with attach
	// on the agent see all of them, other readers only the ones they sent
	// or received (see sseMessageViewer).
	viewer := ws.newSSEMessageViewer(r)

	eventID := 0
	// Each tick also re-checks a test identity web session.
	heartbeatInterval := ws.config.SSEHeartbeatInterval
	if heartbeatInterval <= 0 {
		heartbeatInterval = config.SSEDefaultHeartbeatInterval
	}
	heartbeat := time.NewTicker(heartbeatInterval)
	defer heartbeat.Stop()

	// Close at the stream's jittered maximum age, before the platform's
	// request timeout, with a reconnect hint so the client reconnects
	// cleanly (ptone/scion#5230). The age is recorded on the stream.
	maxAge := ws.sseMaxAge()
	stream.SetMaxAge(maxAge)
	reconnectTimer := time.NewTimer(maxAge)
	defer reconnectTimer.Stop()

	// recheckMembership handles one membership-changed event; it reports
	// whether the stream must end (closeReason is then set).
	recheckMembership := func(evt Event, ok bool) bool {
		if !ok {
			// The publisher closed the subscription: end the stream as
			// for the event subscription, so no change can be missed.
			closeReason = eventstreams.ClosePublisher
			return true
		}
		if !membershipChangedNames(evt, streamUserID) {
			return false
		}
		// A session-mode toggle (view-as-member enter or exit) updates the
		// session cookie, which this stream's connect-time context cannot
		// observe. Skip the subject re-check and unconditionally force a
		// reconnect so the client re-reads the cookie and re-expands wildcards
		// (ptone/scion#9073).
		// Client contract (consumed by web SSE client in Phase 4):
		// `event: reconnect` with JSON payload `{"reason":"session_mode"}` —
		// do not rename the reason value without coordinating with the frontend.
		if membershipChangedReason(evt) == membershipChangedReasonSessionMode {
			n, _ := fmt.Fprintf(w, "event: reconnect\ndata: {\"reason\":%q}\n\n", membershipChangedReasonSessionMode)
			flusher.Flush()
			stream.RecordBytes(n)
			closeReason = eventstreams.CloseAccessChanged
			return true
		}
		if membershipChangedReason(evt) == membershipChangedReasonUserMerged {
			n, _ := fmt.Fprintf(w, "event: reconnect\ndata: {\"reason\":%q}\n\n", membershipChangedReasonUserMerged)
			flusher.Flush()
			stream.RecordBytes(n)
			closeReason = eventstreams.CloseAccessChanged
			return true
		}
		if unlinkedID, ok := membershipChangedUnlinkedIdentity(evt); ok && streamLoginIdentityID != "" && streamLoginIdentityID == unlinkedID {
			n, _ := fmt.Fprintf(w, "event: reconnect\ndata: {\"reason\":%q}\n\n", membershipChangedReasonIdentityUnlinked)
			flusher.Flush()
			stream.RecordBytes(n)
			closeReason = eventstreams.CloseAccessChanged
			return true
		}
		if membershipChangedReason(evt) == membershipChangedReasonSessionRevoked {
			n, _ := fmt.Fprintf(w, "event: reconnect\ndata: {\"reason\":%q}\n\n", membershipChangedReasonSessionRevoked)
			flusher.Flush()
			stream.RecordBytes(n)
			closeReason = eventstreams.CloseAccessChanged
			return true
		}
		// Fail closed: a subject the caller may no longer read, or a
		// re-check that cannot decide, ends the stream with a reconnect
		// hint, so the client reconnects and is authorized afresh.
		if !sseStreamStillAuthorized(ws, r, subjects) {
			n, _ := fmt.Fprintf(w, "event: reconnect\ndata: {}\n\n")
			flusher.Flush()
			stream.RecordBytes(n)
			closeReason = eventstreams.CloseAccessChanged
			return true
		}
		// Still authorized: drop cached per-agent, DM, and rule-proposal
		// decisions so visibility rules are decided again.
		viewer = ws.newSSEMessageViewer(r)
		return false
	}
	// drainMembership handles every membership-changed event already
	// queued, without blocking. The event case runs it before writing, so
	// a membership change published before an event is re-checked before
	// that event is written: select picks among ready cases at random, and
	// would otherwise let the event through first.
	drainMembership := func() bool {
		for {
			select {
			case evt, ok := <-membershipCh:
				if recheckMembership(evt, ok) {
					return true
				}
			default:
				return false
			}
		}
	}

	for {
		select {
		case evt, ok := <-ch:
			if !ok {
				if wasEvicted() {
					closeReason = eventstreams.CloseEvicted
				} else {
					// Publisher closed
					closeReason = eventstreams.ClosePublisher
				}
				return
			}
			if drainMembership() {
				return
			}
			if !viewer.visible(evt) {
				continue
			}
			eventID++
			var writeStart time.Time
			if trace != nil {
				writeStart = time.Now()
			}
			// Wrap subject + data into the shape the client expects:
			//   event: update
			//   data: {"subject":"project.xxx.agent.created","data":{...}}
			// The client's SSEClient listens for event type "update" and
			// the StateManager parses the subject to route the event.
			n, writeErr := writeSSEFrame(w, flusher, rc, fmt.Sprintf("id: %d\nevent: update\ndata: {\"subject\":%q,\"data\":%s}\n\n",
				eventID, evt.Subject, evt.Data))
			if writeErr != nil {
				if n > 0 {
					stream.RecordBytes(n)
				}
				closeReason = eventstreams.CloseClient
				return
			}
			stream.RecordEvent(n)
			if trace != nil {
				trace.addSSEEvent(time.Since(writeStart))
			}
		case evt, ok := <-membershipCh:
			if recheckMembership(evt, ok) {
				return
			}
		case reason := <-stream.Evicted():
			supersededReason := "tab"
			if reason == eventstreams.CloseCap {
				supersededReason = "cap"
			}
			n, _ := writeSSEFrame(w, flusher, rc, fmt.Sprintf("event: superseded\ndata: {\"reason\":%q}\n\n", supersededReason))
			if n > 0 {
				stream.RecordBytes(n)
			}
			closeReason = reason
			return
		case <-heartbeat.C:
			if tiSession && !ws.sseTestIdentitySessionStillValid(r) {
				closeReason = eventstreams.CloseSessionEnded
				return
			}
			// A named event rather than an SSE comment: browsers never pass
			// comments to page code, so the client could not observe them.
			// No id line, so Last-Event-ID and update ids are unaffected.
			n, writeErr := writeSSEFrame(w, flusher, rc, fmt.Sprintf("event: heartbeat\ndata: %d\n\n", time.Now().UnixMilli()))
			if n > 0 {
				stream.RecordBytes(n)
			}
			if writeErr != nil {
				closeReason = eventstreams.CloseClient
				return
			}
		case <-tiDeadline:
			closeReason = eventstreams.CloseSessionEnded
			return
		case <-reconnectTimer.C:
			// Send a reconnect hint so clients can distinguish a
			// server-initiated close from an error, then return to
			// close the connection cleanly.
			n, _ := writeSSEFrame(w, flusher, rc, "event: reconnect\ndata: {}\n\n")
			if n > 0 {
				stream.RecordBytes(n)
			}
			closeReason = eventstreams.CloseMaxAge
			return
		case <-streamCtx.Done():
			// The request context ending first is the client going away;
			// otherwise the server began shutting down.
			if r.Context().Err() == nil {
				closeReason = eventstreams.CloseShutdown
			}
			return
		}
	}
}

// sseEventVisible reports whether evt may be written to the events stream
// of the given session user. Subject authorization happens once at connect
// time; this is the per-event check for DM messages.
//
// PublishUserMessage fans a DM message out to agent.<id>.message and, when
// the recipient is a user, project.<id>.user.message. Readers of the agent
// or project can subscribe to those subjects, so DM messages on them (a
// "dm:" thread id) are delivered only to users named in the DM key — the
// same rule the REST DM reads apply (isDMParticipant). Participants also
// receive every DM message on user.<id>.chat.dm. All other events pass
// through here. It is a test helper wrapping sseDMRuleAllows; the events
// stream applies that rule through sseMessageViewer.visible, which then
// also applies the agent message history rule.
func sseEventVisible(evt Event, userID string) bool {
	if !sseSubjectMayCarryDM(evt.Subject) {
		return true
	}
	msg, ok := decodeSSEUserMessage(evt.Data)
	return ok && sseDMRuleAllows(msg, userID)
}

// sseSubjectMayCarryDM matches the subjects onto which PublishUserMessage
// publishes DM messages that are not already scoped to a participant:
// agent.<id>.message and project.<id>.user.message. It is a test helper
// wrapping sseUserMessageSubject, which sseMessageViewer.visible uses.
func sseSubjectMayCarryDM(subject string) bool {
	_, _, ok := sseUserMessageSubject(subject)
	return ok
}

// sseUserMessageSubject matches agent.<id>.message and
// project.<id>.user.message, the subjects on which PublishUserMessage
// publishes user messages to every reader of the agent or project.
// agentSubject reports the agent form, and subjectAgentID is its id token
// (which may be empty); for the project form both are zero.
func sseUserMessageSubject(subject string) (subjectAgentID string, agentSubject, ok bool) {
	tokens := strings.Split(subject, ".")
	switch {
	case len(tokens) == 3 && tokens[0] == "agent" && tokens[2] == "message":
		return tokens[1], true, true
	case len(tokens) == 4 && tokens[0] == "project" && tokens[2] == "user" && tokens[3] == "message":
		return "", false, true
	}
	return "", false, false
}

// sseProjectDecisionUpdatedSubject matches project.<pid>.chat.decision.updated
// and returns <pid>.
func sseProjectDecisionUpdatedSubject(subject string) (projectID string, ok bool) {
	tokens := strings.Split(subject, ".")
	if len(tokens) == 5 && tokens[0] == "project" && tokens[1] != "" && tokens[2] == "chat" && tokens[3] == "decision" && tokens[4] == "updated" {
		return tokens[1], true
	}
	return "", false
}

// sseUserMessage holds the UserMessageEvent fields the visibility rules
// read.
type sseUserMessage struct {
	ThreadID       string `json:"threadId"`
	ConversationID string `json:"conversationId"`
	AgentID        string `json:"agentId"`
	SenderID       string `json:"senderId"`
	RecipientID    string `json:"recipientId"`
}

// decodeSSEUserMessage decodes a user message payload. ok is false when it
// cannot be read; callers fail closed, since such a message cannot be
// shown not to be a DM.
func decodeSSEUserMessage(data []byte) (msg sseUserMessage, ok bool) {
	return msg, json.Unmarshal(data, &msg) == nil
}

// sseDMRuleAllows applies the DM rule for events without a conversationId:
// a "dm:" thread goes only to users named in the DM key; any other thread
// passes. When conversationId is present, sseMessageViewer.dmAllows resolves
// the conversation and checks its kind and participants instead.
func sseDMRuleAllows(msg sseUserMessage, userID string) bool {
	if !strings.HasPrefix(msg.ThreadID, "dm:") {
		return true
	}
	return userID != "" && isDMParticipant(msg.ThreadID, userID)
}

// sseMessageViewer applies the agent message history rule
// (handleAgentMessages, handleAgentMessagesStream) to the user message
// events PublishUserMessage writes to agent.<id>.message and
// project.<id>.user.message: a caller with attach on the agent sees every
// message of that agent; any other caller sees only messages it sent or
// received. A row with no agent (human to human) is shown to its
// participants only. The rule keys on sender and recipient, not on the
// thread id, so legacy agent:<slug> threads and DMs relayed from other
// channels are covered the same way. DM threads ("dm:") are first scoped
// to participants by the DM rule (sseDMRuleAllows, see sseEventVisible).
//
// Attach is decided at most once per agent per connection, when the first
// message event for that agent arrives, and then cached. Like the subject
// authorization at connect time, a later change to the caller's attach
// access applies from the next connection.
type sseMessageViewer struct {
	userID string
	// decideAttach reports whether the caller holds attach on the agent and
	// whether that answer may be cached. Nil means no caller identity: no
	// attach anywhere.
	decideAttach func(agentID string) (allowed, cacheable bool)
	attach       map[string]bool
	// decideDM reports whether the caller passes the DM privacy rule for
	// conversationID and whether that answer may be cached.
	decideDM  func(conversationID string) (allowed, cacheable bool)
	dmAllowed map[string]bool
	// decideRuleProposal reports whether the caller may read rule-proposal
	// decision cards in projectID and whether that answer may be cached.
	decideRuleProposal func(projectID string) (allowed, cacheable bool)
	rpAllowed          map[string]bool
}

func (ws *WebServer) newSSEMessageViewer(r *http.Request) *sseMessageViewer {
	v := &sseMessageViewer{
		attach:    map[string]bool{},
		dmAllowed: map[string]bool{},
		rpAllowed: map[string]bool{},
	}
	su := getWebSessionUser(r.Context())
	if su == nil {
		return v
	}
	v.userID = su.UserID
	if ws.authzService == nil || ws.store == nil {
		return v
	}
	ctx := r.Context()
	identity := NewAuthenticatedUser(su.UserID, su.Email, su.Name, su.Role, "web")
	v.decideAttach = func(agentID string) (bool, bool) {
		agent, err := ws.store.GetAgent(ctx, agentID)
		if err != nil || agent == nil || agent.ID != agentID {
			// Fail closed. A missing agent stays missing; anything else
			// may be transient, so it is asked again next time.
			return false, errors.Is(err, store.ErrNotFound)
		}
		return agentFullHistoryDecide(ctx, ws.authzService, identity, agent).Allowed, true
	}
	v.decideDM = func(conversationID string) (bool, bool) {
		conv, err := ws.store.GetConversation(ctx, conversationID)
		if err != nil || conv == nil {
			return false, errors.Is(err, store.ErrNotFound)
		}
		if conv.Kind != "direct" {
			return true, true
		}
		if v.userID == "" {
			return false, true
		}
		if isDMParticipant(conv.ExternalRef, v.userID) {
			return true, true
		}
		participants, err := ws.store.ListParticipants(ctx, conv.ID)
		if err != nil {
			return false, false
		}
		for _, p := range participants {
			if p.PrincipalKind == "user" && p.PrincipalID == v.userID && p.LeftAt == nil {
				return true, true
			}
		}
		return false, true
	}
	if reader, ok := ws.accessSettings.(ruleProposalCardReader); ok {
		v.decideRuleProposal = func(projectID string) (bool, bool) {
			return reader.ruleProposalCardReadable(ctx, identity, projectID), true
		}
	}
	return v
}

// visible reports whether evt may be written to the caller's stream. On
// project.<pid>.chat.decision.updated, rule-proposal card events are delivered
// only to callers who satisfy ruleProposalCardReadable (unparseable payloads
// fail closed). On the user message subjects it matches the subject and decodes
// the payload once, then applies the DM rule and the attach-or-participant rule,
// in that order. Other events pass through.
func (v *sseMessageViewer) visible(evt Event) bool {
	if subjectProjectID, ok := sseProjectDecisionUpdatedSubject(evt.Subject); ok {
		var env struct {
			ThreadID string `json:"threadId"`
		}
		if err := json.Unmarshal(evt.Data, &env); err != nil {
			return false
		}
		if rpProjectID, isRP := isRuleProposalChatKey(env.ThreadID); isRP {
			if rpProjectID != subjectProjectID {
				return false
			}
			return v.canReadRuleProposals(rpProjectID)
		}
		return true
	}
	subjectAgentID, agentSubject, ok := sseUserMessageSubject(evt.Subject)
	if !ok {
		return true
	}
	msg, ok := decodeSSEUserMessage(evt.Data)
	if !ok || !v.dmAllows(msg) {
		return false
	}
	if v.userID != "" && (msg.SenderID == v.userID || msg.RecipientID == v.userID) {
		return true
	}
	// The subject names the agent the caller was authorized for; on the
	// project subject only the payload names it. An agent subject with an
	// empty id token is not resolved from the payload and gets no attach
	// access; a sender or recipient still sees it through the check above.
	agentID := msg.AgentID
	if agentSubject {
		agentID = subjectAgentID
	}
	return agentID != "" && v.hasAttach(agentID)
}

func (v *sseMessageViewer) dmAllows(msg sseUserMessage) bool {
	if msg.ConversationID == "" {
		return sseDMRuleAllows(msg, v.userID)
	}
	if allowed, ok := v.dmAllowed[msg.ConversationID]; ok {
		return allowed
	}
	if v.decideDM == nil {
		return false
	}
	allowed, cacheable := v.decideDM(msg.ConversationID)
	if cacheable {
		if v.dmAllowed == nil {
			v.dmAllowed = map[string]bool{}
		}
		v.dmAllowed[msg.ConversationID] = allowed
	}
	return allowed
}

func (v *sseMessageViewer) hasAttach(agentID string) bool {
	if allowed, ok := v.attach[agentID]; ok {
		return allowed
	}
	if v.decideAttach == nil {
		return false
	}
	allowed, cacheable := v.decideAttach(agentID)
	if cacheable {
		v.attach[agentID] = allowed
	}
	return allowed
}

func (v *sseMessageViewer) canReadRuleProposals(projectID string) bool {
	if allowed, ok := v.rpAllowed[projectID]; ok {
		return allowed
	}
	if v.decideRuleProposal == nil {
		return false
	}
	allowed, cacheable := v.decideRuleProposal(projectID)
	if cacheable {
		if v.rpAllowed == nil {
			v.rpAllowed = map[string]bool{}
		}
		v.rpAllowed[projectID] = allowed
	}
	return allowed
}

// validateSSESubjects validates the subject patterns for SSE subscriptions.
// Returns an error message if invalid, or empty string if all subjects are valid.
func validateSSESubjects(subjects []string) string {
	for _, sub := range subjects {
		if sub == "" {
			return "subject pattern must not be empty"
		}
		if len(sub) > 256 {
			return fmt.Sprintf("subject pattern too long: %d characters (max 256)", len(sub))
		}
		tokens := strings.Split(sub, ".")
		// Belt-and-suspenders: reject subjects whose first token is a
		// wildcard — a bare ">" or "*" would match all events across all
		// projects and users, bypassing subject-level authorization.
		if len(tokens) > 0 && (tokens[0] == "*" || tokens[0] == ">") {
			return fmt.Sprintf("invalid subject %q: first token must not be a wildcard", sub)
		}
		for i, token := range tokens {
			if token == "" {
				return fmt.Sprintf("invalid subject %q: empty token", sub)
			}
			// '>' must be the last token
			if token == ">" && i != len(tokens)-1 {
				return fmt.Sprintf("invalid subject %q: '>' must be the last token", sub)
			}
			// '*' must be a complete token (not mixed like "foo*bar")
			if strings.Contains(token, "*") && token != "*" {
				return fmt.Sprintf("invalid subject %q: '*' must be a complete token", sub)
			}
			// Check for allowed characters
			for _, c := range token {
				if !isAllowedSubjectChar(c) {
					return fmt.Sprintf("invalid subject %q: invalid character %q", sub, string(c))
				}
			}
		}
	}
	return ""
}

// expandSSEWildcards expands NATS-style wildcard subjects into concrete
// resource-scoped subjects. For example, "project.>" (meaning "all my
// projects") is expanded to "project.<uuid>.>" for each project the caller
// has ActionRead access to. Subjects that don't contain wildcards in a
// resource-ID position pass through unchanged. "broker" wildcards pass
// through unchanged too, since authorizeSSESubjects does not apply a
// per-resource check to that category. Every other category — including
// "admin", "system", and any namespace this function does not recognize —
// also passes through unchanged rather than being dropped here:
// authorizeSSESubjects is the single place that decides whether a category is
// allowed, and its default case denies anything not explicitly allow-listed.
// Dropping unknown categories at this stage instead would make a mixed
// request (e.g. an unknown subject alongside an allowed one) silently narrow
// to the allowed subset instead of failing the whole request closed with a
// deny reason.
//
// This expansion must run before authorizeSSESubjects so the authorization
// check sees concrete resource IDs, and before Subscribe so the event
// subscription only covers resources the caller is allowed to see.
func (ws *WebServer) expandSSEWildcards(r *http.Request, subjects []string) []string {
	sessionUser := getWebSessionUser(r.Context())
	if sessionUser == nil {
		// No session — return as-is; authorizeSSESubjects will deny.
		return subjects
	}

	var expanded []string
	for _, sub := range subjects {
		tokens := strings.Split(sub, ".")
		if len(tokens) < 2 || !isNATSWildcard(tokens[1]) {
			// No wildcard in resource-ID position — keep as-is.
			expanded = append(expanded, sub)
			continue
		}

		switch tokens[0] {
		case "project":
			// Expand project.> to project.<uuid>.> for each accessible
			// project. Fail-closed: if the store is nil or returns an
			// error, emit nothing (the subject is silently dropped,
			// which authorizeSSESubjects will not see — equivalent to
			// deny).
			projectSubs := ws.expandProjectWildcard(r, tokens)
			expanded = append(expanded, projectSubs...)

		case "user":
			// User wildcards: only the caller's own ID is allowed.
			// Expand user.> to user.<callerID>.> and let authz confirm.
			var userSuffix []string
			if tokens[1] == ">" {
				userSuffix = append(userSuffix, ">")
			}
			if len(tokens) > 2 {
				userSuffix = append(userSuffix, tokens[2:]...)
			}
			s := strings.Join(userSuffix, ".")
			if s == "" {
				expanded = append(expanded, "user."+sessionUser.UserID)
			} else {
				expanded = append(expanded, "user."+sessionUser.UserID+"."+s)
			}

		case "broker":
			// Broker subjects pass through authorization without
			// per-resource checks — wildcards are fine as-is.
			expanded = append(expanded, sub)

		default:
			// "admin", "system", and any unrecognized category: keep the
			// subject as-is. authorizeSSESubjects — not this function — is
			// what denies it, so it shows up as a denied_subjects entry
			// rather than silently vanishing from the subscription.
			expanded = append(expanded, sub)
		}
	}

	// Deduplicate expanded subjects preserving first-occurrence order.
	// This handles two scenarios:
	// 1. Duplicate wildcards in input (e.g. ["project.>", "project.>"])
	//    that each expand independently to the same concrete subjects.
	// 2. Wildcard + explicit overlap (e.g. ["project.>", "project.<uuid>.>"])
	//    where expansion produces a subject already present explicitly.
	seen := make(map[string]bool, len(expanded))
	deduped := make([]string, 0, len(expanded))
	for _, s := range expanded {
		if !seen[s] {
			seen[s] = true
			deduped = append(deduped, s)
		}
	}
	expanded = deduped

	if len(expanded) == 0 {
		// All subjects were wildcards that expanded to nothing.
		// Return an empty slice (authorizeSSESubjects will see 0
		// subjects, handleSSE already checked len > 0 above).
		return expanded
	}

	return expanded
}

// sseProjectWildcardPageSize is the ListProjects page size of
// expandProjectWildcard: the store's maximum page.
const sseProjectWildcardPageSize = 1000

// expandProjectWildcard expands a project wildcard (project.> or project.*)
// into concrete project-scoped subjects for all projects the caller can read.
// Returns an empty slice if no accessible projects exist (fail-closed).
func (ws *WebServer) expandProjectWildcard(r *http.Request, tokens []string) []string {
	if ws.store == nil || ws.authzService == nil {
		return nil // fail-closed
	}

	sessionUser := getWebSessionUser(r.Context())
	if sessionUser == nil {
		return nil
	}

	identity := NewAuthenticatedUser(
		sessionUser.UserID,
		sessionUser.Email,
		sessionUser.Name,
		sessionUser.Role,
		"web",
	)

	// Build the suffix to append after the concrete project ID.
	//
	// tokens[1] is the wildcard (> or *):
	//   - ">" at position 1 means "all descendants" — the user wants all
	//     sub-events. The expanded subject needs ".>" appended so the
	//     NATS pattern still matches sub-events (e.g. project.<uuid>.>).
	//   - "*" at position 1 means "single level" — the expanded subject
	//     is just project.<uuid> with no descendant matching.
	//
	// tokens[2:] contains any further path components after the wildcard,
	// e.g. for "project.*.agent.>" → tokens[2:] = ["agent", ">"].
	var suffixParts []string
	if tokens[1] == ">" {
		// ">" at position 1 means all descendants — preserve it.
		suffixParts = append(suffixParts, ">")
	}
	if len(tokens) > 2 {
		suffixParts = append(suffixParts, tokens[2:]...)
	}
	suffix := strings.Join(suffixParts, ".")

	// List every project, a page at a time, and keep those the caller can
	// read. Every page is drained (ptone/scion#1741): a single page would
	// silently drop the projects beyond the store's page cap. Any list
	// error fails closed for the whole expansion. Summaries carry every
	// authorization input (ID, owner, labels) without the per-project
	// computed fields, which this expansion never reads.
	var result []string
	opts := store.ListOptions{Limit: sseProjectWildcardPageSize, SkipTotalCount: true}
	for {
		page, err := ws.store.ListProjectSummaries(r.Context(), store.ProjectFilter{}, opts)
		if err != nil {
			ws.logger().Warn("expandProjectWildcard: failed to list projects", "error", err)
			return nil // fail-closed
		}
		if page == nil {
			break
		}
		if len(page.Items) > 0 {
			resources := make([]Resource, len(page.Items))
			for i := range page.Items {
				resources[i] = projectResource(&page.Items[i])
			}
			caps := ws.authzService.ComputeCapabilitiesBatch(r.Context(), identity, resources, "project")
			for i, p := range page.Items {
				if capabilityAllows(caps[i], ActionRead) {
					if suffix == "" {
						result = append(result, "project."+p.ID)
					} else {
						result = append(result, "project."+p.ID+"."+suffix)
					}
				}
			}
		}
		// A cursor that does not advance would loop forever; stop on it.
		if page.NextCursor == "" || page.NextCursor == opts.Cursor {
			break
		}
		opts.Cursor = page.NextCursor
	}
	return result
}

// isNATSWildcard returns true if the token is a NATS-style wildcard
// (> matches all descendants, * matches a single token).
func isNATSWildcard(token string) bool {
	return token == ">" || token == "*"
}

// authorizeSSESubjects checks that the caller has access to every requested
// subject. Returns the list of denied subjects; an empty slice means all are
// authorized. For project-scoped subjects (project.<id>.*) the caller must
// have ActionRead on the project. Agent subjects require a concrete canonical
// UUID and ActionRead on the resolved agent, matching the metadata endpoint.
// For user-scoped subjects (user.<id>.*) the caller's identity must match the
// user ID. broker.* is an explicit, deliberate pass-through
// (see the switch below). system.images.<jobId> requires a concrete job ID,
// and admin.* requires the admin role. Every other first token — including
// any unknown or future namespace — is denied by default.
func (ws *WebServer) authorizeSSESubjects(r *http.Request, subjects []string) []string {
	if ws.authzService == nil {
		// No authz service configured — fail closed. Callers that need
		// SSE must wire an AuthzService; allowing all subjects when authz
		// is absent would be a privilege-escalation hole.
		return subjects
	}

	// Reject subjects whose first token is a wildcard (* or >). A bare
	// ">" matches ALL events via NATS-style pattern matching, bypassing
	// project/user authorization entirely. validateSSESubjects also
	// rejects these as belt-and-suspenders, but this check is the
	// authoritative security gate.
	for _, sub := range subjects {
		tokens := strings.Split(sub, ".")
		if len(tokens) > 0 && (tokens[0] == "*" || tokens[0] == ">") {
			return subjects // deny all, fail closed
		}
	}

	// Build the caller identity from the web session.
	sessionUser := getWebSessionUser(r.Context())
	if sessionUser == nil {
		// No session user — should not happen (sessionAuthMiddleware gates
		// the SSE endpoint), but fail closed.
		return subjects
	}
	identity := NewAuthenticatedUser(
		sessionUser.UserID,
		sessionUser.Email,
		sessionUser.Name,
		sessionUser.Role,
		"web",
	)

	// Collect unique resource IDs from subjects. Wildcard tokens (> or *)
	// in resource-ID positions are rejected for the three categories that
	// carry a per-resource check (project, user, agent) — expandSSEWildcards
	// should have replaced them with concrete IDs. If one slips through, it
	// is denied. broker, notification, system and admin have no resource ID
	// to collect here; the final switch below decides them directly.
	projectIDs := map[string]bool{}
	userIDs := map[string]bool{}
	agentIDs := map[string]bool{}
	wildcardDenied := map[string]bool{} // subjects with unresolved wildcards
	for _, sub := range subjects {
		tokens := strings.Split(sub, ".")
		if len(tokens) >= 2 {
			switch tokens[0] {
			case "project":
				// Belt-and-suspenders: reject wildcards in resource-ID position.
				if isNATSWildcard(tokens[1]) {
					wildcardDenied[sub] = true
					continue
				}
				projectIDs[tokens[1]] = true
			case "user":
				if isNATSWildcard(tokens[1]) {
					wildcardDenied[sub] = true
					continue
				}
				userIDs[tokens[1]] = true
			case "agent":
				if isNATSWildcard(tokens[1]) {
					wildcardDenied[sub] = true
					continue
				}
				if len(tokens) >= 3 {
					agentIDs[tokens[1]] = true
				}
			}
			// broker, notification, system and admin pass through this loop
			// untouched — none of them has a per-resource authorization
			// check here, so there is no ID to collect. The final switch
			// below applies whatever check each of those does need.
		}
	}

	// Batch-check project access.
	deniedProjects := map[string]bool{}
	if len(projectIDs) > 0 {
		var resources []Resource
		var ids []string
		for pid := range projectIDs {
			ids = append(ids, pid)
			resources = append(resources, Resource{Type: "project", ID: pid})
		}
		caps := ws.authzService.ComputeCapabilitiesBatch(r.Context(), identity, resources, "project")
		for i, c := range caps {
			if !capabilityAllows(c, ActionRead) {
				deniedProjects[ids[i]] = true
			}
		}
	}

	// Resolve each concrete agent once. Wildcard/alias selectors must never
	// bypass resource checks, even for administrators. Event suffix wildcards
	// remain valid once access to the single agent has been established.
	allowedAgents := map[string]bool{}
	for id := range agentIDs {
		parsed, err := uuid.Parse(id)
		if err != nil || parsed.String() != id || ws.store == nil {
			continue
		}
		agent, err := ws.store.GetAgent(r.Context(), id)
		if err != nil || agent == nil || agent.ID != id {
			continue
		}
		allowedAgents[id] = ws.authzService.CheckAccess(r.Context(), identity, agentResource(agent), ActionRead).Allowed
	}

	// Check user subjects: caller can only subscribe to their own user subjects.
	deniedUsers := map[string]bool{}
	for uid := range userIDs {
		if uid != sessionUser.UserID {
			deniedUsers[uid] = true
		}
	}

	// Build denied list. Every category must be explicitly allow-listed
	// here; anything else is denied by default so a new or duplicated
	// publish namespace cannot bypass authorization by accident.
	var denied []string
	for _, sub := range subjects {
		// Deny any subject with an unresolved wildcard in resource-ID position.
		if wildcardDenied[sub] {
			denied = append(denied, sub)
			continue
		}
		tokens := strings.Split(sub, ".")
		switch tokens[0] {
		case "agent":
			if len(tokens) < 3 || !allowedAgents[tokens[1]] {
				denied = append(denied, sub)
			}
		case "project":
			if len(tokens) < 2 || deniedProjects[tokens[1]] {
				denied = append(denied, sub)
			}
		case "user":
			if len(tokens) < 2 || deniedUsers[tokens[1]] {
				denied = append(denied, sub)
			}
		case "broker":
			// Broker subjects do not carry a per-resource authorization check.
		case "system":
			// Only a concrete image-pull job ID is allowed; no wildcards
			// and no trailing tokens past the job ID. Image-build output
			// is published on user.<requesterId>.images.<jobId> instead.
			if len(tokens) != 3 || tokens[1] != "images" || isNATSWildcard(tokens[2]) {
				denied = append(denied, sub)
			}
		case "hub":
			// Internal hub events (membershipChangedSubject): never a client
			// subscription.
			denied = append(denied, sub)
		case "admin":
			// Admin-only namespace. No web client subscribes to this today.
			if sessionUser.Role != "admin" {
				denied = append(denied, sub)
			}
		default:
			// Unknown namespace: deny. Only categories explicitly handled
			// above may bypass per-resource checks.
			denied = append(denied, sub)
		}
	}
	return denied
}

// isAllowedSubjectChar returns true if the character is valid in a subject token.
func isAllowedSubjectChar(c rune) bool {
	return (c >= 'a' && c <= 'z') ||
		(c >= 'A' && c <= 'Z') ||
		(c >= '0' && c <= '9') ||
		c == '-' || c == '_' ||
		c == '*' || c == '>'
}

// isStaticAssetPath reports whether p is a normalized public static asset path
// under /assets/ or /shoelace/. It requires the cleaned path to remain under
// one of those prefixes and rejects non-clean paths (such as dot or empty
// segments left by %2e or %2f), any segment starting with a dot, and backslashes.
func isStaticAssetPath(p string) bool {
	if p == "" || p[0] != '/' || strings.Contains(p, "\\") {
		return false
	}
	clean := cleanStaticPath(p)
	if clean != p || hasDotSegment(clean) {
		return false
	}
	return strings.HasPrefix(clean, "/assets/") || strings.HasPrefix(clean, "/shoelace/")
}

// normalizePublicRoutePath validates rawPath (the escaped request path that
// http.ServeMux routes on) and returns both rawPath and its percent-decoded
// form. It returns ok == false for empty or non-rooted paths, literal
// backslashes, NUL bytes (raw or decoded), malformed percent-encoding, or
// non-clean escaped paths (dot or empty segments that http.ServeMux would
// redirect rather than dispatch directly).
func normalizePublicRoutePath(rawPath string) (raw, decoded string, ok bool) {
	if rawPath == "" || rawPath[0] != '/' || strings.ContainsAny(rawPath, "\\\x00") {
		return "", "", false
	}
	if cleanStaticPath(rawPath) != rawPath {
		return "", "", false
	}
	dec, err := url.PathUnescape(rawPath)
	if err != nil || dec == "" || dec[0] != '/' || strings.IndexByte(dec, 0) >= 0 {
		return "", "", false
	}
	return rawPath, dec, true
}

// isPublicRequest reports whether r targets a public web route, checking the
// escaped request path that http.ServeMux routes on so auth middleware and
// routing cannot disagree.
func isPublicRequest(r *http.Request) bool {
	if r == nil || r.URL == nil {
		return false
	}
	return isPublicRoute(r.URL.EscapedPath())
}

// isPublicRoute returns true for routes that do not require authentication.
//
// The path is validated in its escaped form (the form http.ServeMux routes on)
// before matching. For /api/v1/, any clean rooted escaped path routes to the
// Hub API handler and its own UnifiedAuth middleware, so encoded characters in
// sub-path parameters (for example port-proxied app URLs) pass through to Hub
// auth. For all other public routes, the percent-decoded path must also be
// clean and free of backslashes.
func isPublicRoute(path string) bool {
	raw, decoded, ok := normalizePublicRoutePath(path)
	if !ok {
		return false
	}
	if strings.HasPrefix(raw, "/api/v1/") || raw == "/scim/v2" || strings.HasPrefix(raw, "/scim/v2/") {
		// Hub API and SCIM 2.0 routes have their own auth (UnifiedAuth
		// middleware). Let them pass through the Web session auth layer
		// untouched.
		return true
	}
	if strings.Contains(decoded, "\\") || cleanStaticPath(decoded) != decoded {
		return false
	}
	switch {
	case raw == "/healthz" || raw == "/health" || raw == "/readyz":
		return true
	case isStaticAssetPath(raw) && isStaticAssetPath(decoded):
		return true
	case strings.HasPrefix(raw, "/brand/") && !strings.Contains(raw, "%"):
		return true
	case strings.HasPrefix(raw, "/auth/"):
		return true
	case strings.HasPrefix(raw, "/.well-known/"):
		// OIDC discovery endpoints must be publicly accessible (unauthenticated).
		return true
	case raw == "/github-app/setup":
		// GitHub App post-installation callback (public route on the hub).
		return true
	case raw == "/oauth/authorize":
		// MCP OAuth 2.1 authorization entry point (handles login redirect itself).
		return true
	case raw == "/login":
		return true
	case raw == "/invite":
		return true
	case isRootLevelStaticFile(raw): // e.g. /favicon.ico, /scion-notification-icon.png
		return true
	default:
		return false
	}
}

// rootStaticFiles are the files in web/public/, which Vite copies to the
// root of the built client. They are the only root-level paths served
// without a session (browsers fetch the app icons and the web app manifest
// without credentials, see appIconPaths). Any other root-level path, with
// or without a file extension, takes the normal session check. The match
// is exact, so a path holding a backslash (such as /\evil.example, from
// /%5Cevil.example) or any other spelling of a listed name never matches.
var rootStaticFiles = map[string]bool{
	"/apple-touch-icon.png":        true,
	"/favicon.ico":                 true,
	"/favicon.svg":                 true,
	"/icon-192.png":                true,
	"/icon-512.png":                true,
	"/icon-maskable-512.png":       true,
	"/manifest.webmanifest":        true,
	"/scion-notification-icon.png": true,
}

// isRootLevelStaticFile reports whether path is one of rootStaticFiles.
func isRootLevelStaticFile(path string) bool {
	return rootStaticFiles[path]
}

// isBrowserRequest returns true if the request appears to come from a browser.
func isBrowserRequest(r *http.Request) bool {
	accept := r.Header.Get("Accept")
	return strings.Contains(accept, "text/html")
}

// isProxyRoute returns true for agent port proxy routes that may be
// opened as direct browser navigation rather than through the SPA.
func isProxyRoute(path string) bool {
	// Match /api/v1/agents/{id}/ports/{port}/proxy[/...]
	const prefix = "/api/v1/agents/"
	if !strings.HasPrefix(path, prefix) {
		return false
	}
	parts := strings.Split(strings.TrimPrefix(path, prefix), "/")
	return len(parts) >= 4 && parts[1] == "ports" && parts[3] == "proxy"
}

// isCompressBypassPath reports /api/v1/ paths whose responses are never
// gzipped by the MountHubAPI compression wrapper (pkg/httpcompress). The
// wrapper already passes through upgrade and event-stream requests and every
// non-JSON response; this list adds:
//   - streaming and connection routes: agent PTY and every port
//     route (proxy, tunnel, list; see isProxyRoute), and any path ending in
//     /stream or /events;
//   - endpoints that return credentials or secret values: /api/v1/auth/,
//     the agent-facing /api/v1/agent/ endpoints (minted tokens, secret
//     fetch), agent token refresh, delegation exchange, broker registration,
//     join and secret rotation, project registration, invite creation, test
//     identities, every env or secrets route, and the pending secret
//     reveal (/api/v1/pending-secrets/{id}/reveal);
//   - responses with signed object-store or capability URLs: every agent
//     workspace route (sync-from, sync-to; the status GET is included as a
//     fail-safe), template, user template, harness-config and skill upload
//     and download, skill versions and skill resolve, artifact links,
//     version views, and the artifact view and shared routes
//     (isSignedURLPath);
//   - agent item responses (/api/v1/agents/{id} and
//     /api/v1/projects/{projectId}/agents/{id}).
//
// Keep this list in step with new streaming or credential-returning routes;
// TestCompressBypass_StreamRoutesFromCatalog fails for an uncovered stream
// or websocket entry point in the authz catalog.
func isCompressBypassPath(path string) bool {
	const api = "/api/v1/"
	if !strings.HasPrefix(path, api) {
		return false
	}
	for _, prefix := range []string{
		"/api/v1/auth/",
		"/api/v1/agent/",
		"/api/v1/test-identities",
		"/api/v1/admin/invites",
		"/api/v1/admin/scim/tokens",
		"/api/v1/artifacts/view/",
		"/api/v1/artifacts/shared/",
		"/api/v1/portview/",
		"/api/v1/oauth/consent/",
		"/api/v1/mcp-oauth/token",
	} {
		if strings.HasPrefix(path, prefix) {
			return true
		}
	}
	trimmed := strings.TrimSuffix(path, "/")
	switch trimmed {
	case "/api/v1/auth", "/api/v1/agent", "/api/v1/brokers", "/api/v1/brokers/join", "/api/v1/projects/register", "/api/v1/voice/ws":
		return true
	}
	// /events is a suffix bypass for SSE event streams, except /usage/events
	// (usage ingest POST routes return a small JSON ack, not an event stream).
	if strings.HasSuffix(trimmed, "/events") && !strings.HasSuffix(trimmed, "/usage/events") {
		return true
	}
	for _, suffix := range []string{
		"/stream",
		"/html-discussion/changes",
		"/token/refresh",
		"/refresh-token",
		"/jira-token",
		"/exchange",
		"/rotate-secret",
	} {
		if strings.HasSuffix(trimmed, suffix) {
			return true
		}
	}
	segs := strings.Split(strings.TrimPrefix(trimmed, api), "/")
	if isSignedURLPath(segs) {
		return true
	}
	// Artifact live-refresh SSE stream (/api/v1/artifacts/{id}/changes).
	if len(segs) == 3 && segs[0] == "artifacts" && segs[2] == "changes" {
		return true
	}
	// The pending secret reveal returns a held secret value.
	if len(segs) == 3 && segs[0] == "pending-secrets" && segs[2] == "reveal" {
		return true
	}
	// Secret request responder endpoints handle secret values on fulfill.
	if len(segs) >= 2 && segs[0] == "secret-requests" {
		return true
	}
	// Command request output returns captured execution container output.
	if len(segs) == 3 && segs[0] == "command-requests" && segs[2] == "output" {
		return true
	}
	// MCP client auth authorization-link returns a private OAuth authorization URL.
	if len(segs) == 6 && segs[0] == "agents" && segs[2] == "mcp-auth" && segs[3] == "attempts" && segs[5] == "authorization-link" {
		return true
	}
	// POST /api/v1/projects/{projectId}/webhook-endpoints and
	// POST /api/v1/projects/{projectId}/webhook-endpoints/{id}/rotate-secret
	// return one-time HMAC signing secrets.
	if len(segs) == 3 && segs[0] == "projects" && segs[2] == "webhook-endpoints" {
		return true
	}
	if len(segs) == 5 && segs[0] == "projects" && segs[2] == "webhook-endpoints" && segs[4] == "rotate-secret" {
		return true
	}
	for i, seg := range segs {
		switch seg {
		case "env", "secrets":
			return true
		case "agents":
			// Agent item responses (GET/PATCH /api/v1/agents/{id} and the
			// project-scoped form) stay uncompressed, as do the agents
			// returned by DELETE /api/v1/agents/{id}/pending-config and
			// PATCH /api/v1/agents/{id}/labels.
			if i+2 == len(segs) {
				return true
			}
			if i+2 < len(segs) {
				switch segs[i+2] {
				case "pty", "ports", "workspace", "pending-config", "labels":
					return true
				case "workspace-download", "workspace-upload":
					// The broker-self signed workspace download and upload
					// (/api/v1/runtime-brokers/{id}/agents/{agentId}/workspace-{download,upload})
					// answer with signed object URLs.
					return true
				case "move-bundle":
					// The broker-self move-bundle signed URL endpoints
					// (/api/v1/runtime-brokers/{id}/agents/{agentId}/move-bundle/{rid}/{upload-url,download-urls})
					// answer with signed object URLs.
					return true
				case "trajectory":
					// POST /api/v1/agents/{id}/trajectory/segments:prepare
					// returns a signed or capability upload URL;
					// GET /api/v1/agents/{id}/trajectory/segments/{segmentId}/download
					// and GET /api/v1/agents/{id}/trajectory/runs/{runId}/sessions/{sessionId}/download
					// return short-lived signed GET download URLs.
					if i+3 < len(segs) && segs[i+3] == "segments:prepare" {
						return true
					}
					if i+5 < len(segs) && segs[i+3] == "segments" && segs[i+5] == "download" {
						return true
					}
					if i+7 < len(segs) && segs[i+3] == "runs" && segs[i+5] == "sessions" && segs[i+7] == "download" {
						return true
					}
				}
			}
		}
	}
	return false
}

// isSignedURLPath reports /api/v1/ routes (as path segments after
// /api/v1/) whose responses carry signed object-store or capability URLs:
// template, user template, harness-config and skill upload and download
// routes, skill versions and skill resolve (the batch POST
// /api/v1/skills/resolve returns signed download URLs; the per-skill resolve
// is included as a fail-safe), and artifact links and version views. The upload, download and versions segments match at any depth
// below the resource (for example a file path starting with download/):
// that over-match is intentional, as it only leaves more responses
// uncompressed.
func isSignedURLPath(segs []string) bool {
	if len(segs) == 0 {
		return false
	}
	rest := segs[1:]
	switch {
	case segs[0] == "templates", segs[0] == "harness-configs", segs[0] == "skills":
	case len(segs) >= 3 && segs[0] == "users" && segs[1] == "me" && segs[2] == "templates":
		rest = segs[3:]
	case segs[0] == "artifacts":
		for _, seg := range rest {
			if seg == "links" {
				return true
			}
		}
		return len(rest) >= 2 && rest[len(rest)-1] == "view"
	default:
		return false
	}
	for _, seg := range rest {
		switch seg {
		case "upload", "download":
			return true
		case "versions", "resolve":
			if segs[0] == "skills" {
				return true
			}
		}
	}
	return false
}

// isCreateCollectionPath reports the collection paths whose create (non-GET)
// responses MountHubAPI keeps uncompressed, with or without a trailing slash:
// /api/v1/agents and /api/v1/projects/{projectId}/agents (agent create), and
// /api/v1/templates, /api/v1/users/me/templates, /api/v1/harness-configs and
// /api/v1/skills (their create responses carry signed upload URLs). GET lists
// on them are compressed.
func isCreateCollectionPath(path string) bool {
	const api = "/api/v1/"
	if !strings.HasPrefix(path, api) {
		return false
	}
	switch strings.TrimSuffix(strings.TrimPrefix(path, api), "/") {
	case "agents", "templates", "users/me/templates", "harness-configs", "skills":
		return true
	}
	segs := strings.Split(strings.TrimSuffix(strings.TrimPrefix(path, api), "/"), "/")
	return len(segs) == 3 && segs[0] == "projects" && segs[1] != "" && segs[2] == "agents"
}

// devAuthMiddleware loads the user of an existing session into the request
// context when a dev token is configured. It never creates a session: a dev
// session comes only from a sign-in link (handleDevSignIn), so a request
// with no session continues without a user and takes the normal login
// path, and /api/v1 gets no Authorization header from it.
func (ws *WebServer) devAuthMiddleware(next http.Handler) http.Handler {
	if ws.config.DevAuthToken == "" {
		return next
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Never inspect or mutate web/dev/test-identity session cookies on
		// SCIM 2.0 paths; they are authenticated solely by serveSCIMAuth.
		if isSCIMPath(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}
		session, err := ws.sessionStore.Get(r, webSessionName)
		if err != nil {
			// Session decode error — create fresh session
			session, _ = ws.sessionStore.New(r, webSessionName)
		}

		// If user already in session, load into context and continue
		if uid, ok := session.Values[sessKeyUserID].(string); ok && uid != "" {
			// A test identity session is admitted only after its checks.
			// When it fails them it ends here: it is never replaced by the
			// dev identity on this request.
			res := ws.classifyTestIdentitySession(r, session, nil)
			switch res.state {
			case tiSessionStoreError, tiSessionUnverifiable:
				ws.serveInternalError(w, r)
				return
			case tiSessionInvalid:
				ws.logger().Info("Clearing test identity web session", "reason", res.reason)
				ws.clearTestIdentitySession(w, r, session)
				ws.serveTestIdentitySessionEnded(w, r)
				return
			case tiSessionValid:
				ctx := context.WithValue(r.Context(), webUserContextKey{}, testIdentityWebSessionUser(res.row))
				ctx = context.WithValue(ctx, dbUserContextKey{}, res.row)
				next.ServeHTTP(w, r.WithContext(ctx))
				return
			}

			// A session loaded here skips sessionAuthMiddleware's check, so
			// it follows its user's session generation here, the rule hub
			// JWTs follow (see sessionGenerationRefusal): when the session's
			// generation differs from the user row's, the session ends. It
			// is cleared, no hub token is minted, and the request continues
			// with no user (a new dev session comes only from a sign-in
			// link). A session without the key reads 0.
			if ws.store != nil {
				if dbUser, err := ws.store.GetUser(r.Context(), uid); err == nil {
					if stored, _ := session.Values[sessKeySessionGeneration].(int64); stored != dbUser.SessionGeneration {
						ws.logger().Info("Ending web session", "user_id", uid, "reason", sessionGenerationRefusal(stored, dbUser.SessionGeneration))
						for key := range session.Values {
							delete(session.Values, key)
						}
						session.Options.MaxAge = -1
						if err := session.Save(r, w); err != nil {
							ws.logger().Warn("Failed to clear web session", "error", err)
						}
						next.ServeHTTP(w, r)
						return
					}
				}
			}

			ctx := ws.webSessionContextFromCookie(r.Context(), session, uid, "")
			next.ServeHTTP(w, r.WithContext(ctx))
			return
		}

		// No user: no session is created here (see handleDevSignIn).
		next.ServeHTTP(w, r)
	})
}

// proxyAuthMiddleware auto-creates a web session from a verified proxy assertion
// (e.g. Google IAP signed JWT). It runs before sessionAuthMiddleware so that
// IAP-authenticated users never see the login page.
//
// When AuthMode != "proxy" or no ProxyAuthenticator is configured, this is a no-op.
// If the user already has a valid session cookie, the proxy assertion is not
// re-verified — the session acts as a short-lived cache. The exception is a
// test identity web session (WS2): it is honoured only while the request
// carries a valid assertion for the driver that redeemed it.
func (ws *WebServer) proxyAuthMiddleware(next http.Handler) http.Handler {
	if ws.config.AuthMode != "proxy" || ws.config.ProxyAuthenticator == nil {
		return next // no-op when not in proxy mode
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Layer 4 hard-stop (ptone/scion#11037): never execute proxy
		// authentication or session lookup on public-ingress requests.
		if IsPublicIngressRequest(r.Context()) {
			next.ServeHTTP(w, r)
			return
		}

		// Skip public routes (login page, assets, API, etc.)
		if isPublicRequest(r) {
			next.ServeHTTP(w, r)
			return
		}

		// If user already in context (e.g., set by devAuthMiddleware), proceed
		if getWebSessionUser(r.Context()) != nil {
			next.ServeHTTP(w, r)
			return
		}

		// If user already has a valid session, skip proxy verification
		session, err := ws.sessionStore.Get(r, webSessionName)
		if err != nil {
			session, _ = ws.sessionStore.New(r, webSessionName)
		}
		if uid, ok := session.Values[sessKeyUserID].(string); ok && uid != "" {
			// A marked session (scion_ti cookie or marker values) is
			// decided by the classifier, driver binding included (WS2):
			// honoured only while this request carries a valid proxy
			// assertion for the driver that redeemed it, and otherwise
			// cleared with 401. It never falls through to the
			// fresh-identity path below, so a driver principal is never
			// served as itself. An unmarked session for a test identity
			// row is cleared by the ordinary checks below.
			if _, present := ws.readTestIdentityMarker(r); present || sessionString(session, sessKeyTIMarker) != "" {
				res := ws.classifyTestIdentitySession(r, session, nil)
				switch res.state {
				case tiSessionValid:
					ctx := context.WithValue(r.Context(), webUserContextKey{}, testIdentityWebSessionUser(res.row))
					ctx = context.WithValue(ctx, dbUserContextKey{}, res.row)
					next.ServeHTTP(w, r.WithContext(ctx))
					return
				case tiSessionStoreError, tiSessionUnverifiable:
					ws.serveInternalError(w, r)
					return
				case tiSessionInvalid, tiSessionUserMissing:
					ws.logger().Warn("Proxy auth: clearing a test identity web session", "user_id", uid, "reason", res.reason)
					ws.clearTestIdentitySession(w, r, session)
					ws.serveTestIdentitySessionEnded(w, r)
					return
				}
				// tiSessionNotFixture: an ordinary account with a stray
				// marker cookie. Drop the marker; the ordinary checks
				// below decide.
				ws.expireTestIdentityMarker(w)
			}
			// Session exists — re-verify user status and role from the
			// authoritative store using the immutable session user ID.
			email, _ := session.Values[sessKeyUserEmail].(string)
			if email != "" {
				currentRole, _ := session.Values[sessKeyUserRole].(string)
				// The stored role is the source of truth: it carries UI-granted
				// promotions (and demotions) that the config list knows nothing
				// about. All lookup failures now fail closed (return early),
				// so the only path that reaches role evaluation is the
				// successful lookup where storedRole is set from the DB record.
				var storedRole string
				// A nil store must fail closed — do not trust stale cookie
				// authority for authenticated protected routes.
				if ws.store == nil {
					ws.logger().Error("Proxy auth: store not configured, failing closed",
						"user_id", uid)
					ws.serveInternalError(w, r)
					return
				}
				// Authoritative lookup by immutable session user ID (not email).
				// This ensures email changes or duplicates cannot resolve the
				// wrong account.
				u, err := checkUserAccount(r.Context(), ws.store, PrincipalContext{Kind: PrincipalKindUser, ID: uid})
				switch refusal := classifyUserAccount(u, err); refusal {
				case accountAllowed:
					storedRole = u.Role
					// Refresh email from authoritative record in case it changed.
					email = u.Email
					// See isReservedPlatformIdentity: every path that provisions a
					// user or mints/re-mints a hub token checks this, including an
					// existing session for the configured service account.
					if ws.isTransportIdentity(email) || isReservedTestIdentityEmail(email) || !u.IsHumanKind() {
						ws.logger().Warn("Proxy auth: clearing stale session for a reserved identity", "user_id", u.ID)
						ws.clearStaleSession(w, r)
						return
					}
				case accountSuspended:
					ws.logger().Warn("Proxy auth: session user is suspended", "user_id", u.ID)
					ws.serveSuspendedResponse(w, r, u.Email)
					return
				case accountLookupFault:
					// Transient read failure — fail closed to prevent stale
					// authority from being trusted.
					ws.logger().Error("Proxy auth: user lookup failed, failing closed",
						"user_id", uid, "error", err)
					ws.serveInternalError(w, r)
					return
				default:
					// Account is missing, merged, deleting, or otherwise not active.
					ws.logger().Warn("Proxy auth: session user is not active",
						"user_id", uid, "reason", accountRefusalReason(refusal))
					ws.clearStaleSession(w, r)
					return
				}
				loginID, loginEmail, loginHD, authTime := sessionLoginFields(session)
				if loginID != "" {
					binding, bErr := ws.store.GetExternalIdentityByID(r.Context(), loginID)
					switch {
					case errors.Is(bErr, store.ErrNotFound) || (bErr == nil && (binding == nil || binding.UserID != uid)):
						ws.logger().Warn("Proxy auth: login identity unlinked, clearing session",
							"user_id", uid, "login_identity_id", loginID)
						ws.clearStaleSession(w, r)
						return
					case bErr != nil:
						ws.logger().Error("Proxy auth: login identity lookup failed, failing closed",
							"user_id", uid, "login_identity_id", loginID, "error", bErr)
						ws.serveInternalError(w, r)
						return
					}
				}
				uiPromoted := false
				if storedRole == "admin" && ws.store != nil {
					uiPromoted = hasUIPromotedBinding(r.Context(), ws.store, uid)
				}
				var expectedRole string
				if webMultiIdentityEnabled(ws) {
					verifiedEmails, complete := collectVerifiedUserEmails(r.Context(), ws.store, uid, email)
					expectedRole = determineUserRoleForEmails(verifiedEmails, ws.adminEmails(), storedRole, ws.isDemotionSafe() && complete, uiPromoted, ws.defaultUserRole())
				} else {
					expectedRole = determineUserRole(email, ws.adminEmails(), storedRole, ws.isDemotionSafe(), uiPromoted, ws.defaultUserRole())
				}
				if currentRole == expectedRole {
					// Role unchanged — inject user into context and proceed
					// without saving session (avoids redundant write).
					ctx := ws.webSessionContextFromCookie(r.Context(), session, uid, email)
					next.ServeHTTP(w, r.WithContext(ctx))
					return
				}
				ws.logger().Info("Session role updated",
					"old_role", currentRole,
					"new_role", expectedRole,
					"user_id", uid)
				session.Values[sessKeyUserRole] = expectedRole
				// Regenerate Hub JWT tokens with the new role so API
				// calls within this session also reflect the change.
				if ws.userTokenSvc != nil {
					name, _ := session.Values[sessKeyUserName].(string)
					// Carry the session's own generation, never a fresh
					// row read (see the cookie-overflow mint in
					// sessionToBearerMiddleware).
					gen, _ := session.Values[sessKeySessionGeneration].(int64)
					accessToken, refreshToken, expiresIn, err := ws.userTokenSvc.MintTokenPair(UserTokenSubject{
						UserID:            uid,
						Email:             email,
						DisplayName:       name,
						Role:              expectedRole,
						SessionGeneration: gen,
						ClientType:        ClientTypeWeb,
						ViewAsMember:      sessionViewAsMember(session),
						LoginIdentityID:   loginID,
						LoginEmail:        loginEmail,
						LoginHostedDomain: loginHD,
						AuthTime:          authTime,
					})
					if err == nil {
						session.Values[sessKeyHubAccessToken] = accessToken
						session.Values[sessKeyHubRefreshToken] = refreshToken
						session.Values[sessKeyHubTokenExpiry] = time.Now().Add(time.Duration(expiresIn) * time.Second).UnixMilli()
					} else {
						ws.logger().Warn("Failed to regenerate Hub tokens for role change", "error", err)
					}
				}
				if err := session.Save(r, w); err != nil {
					ws.logger().Error("Failed to save session after role update", "error", err)
				}
			}
			next.ServeHTTP(w, r)
			return
		}

		// No session — try proxy authentication
		proxyUser, proxyErr := ws.config.ProxyAuthenticator.Authenticate(r)
		if proxyErr != nil {
			// Assertion present but invalid — reject. Log the real error
			// internally but return a generic message to avoid information disclosure.
			ws.logger().Warn("Proxy auth rejected in web middleware",
				"provider", ws.config.ProxyAuthenticator.Name(),
				"error", proxyErr,
				"path", logging.RequestPath(r))
			http.Error(w, "proxy authentication failed", http.StatusUnauthorized)
			return
		}
		if proxyUser == nil {
			// No assertion present — fall through to sessionAuthMiddleware
			// (which will redirect to login)
			next.ServeHTTP(w, r)
			return
		}

		// Verified proxy identity — check authorization and provision/lookup user
		ctx := r.Context()

		// A driver principal (auth.proxy.driverPrincipals, WS2) is a
		// transport for test identity web sessions, never a user: it
		// has no session of its own, so it is refused before
		// authorization, find-or-create and any session or token.
		if ws.proxyDrivers.contains(proxyUser.Email) {
			ws.logger().Warn("Proxy auth: refusing a driver principal with no test identity web session",
				"reason", driverPrincipalNoSessionReason, "path", logging.RequestPath(r))
			writeDriverPrincipalRefusal(w)
			return
		}

		// The hub does not create or authenticate user accounts for its
		// configured transport service account; this path does its own
		// find-or-create (it does not go through Server.provisionUser), so it
		// carries the same check independently. Checked before authorization,
		// before find-or-create, and before any session/token is issued.
		if ws.isTransportIdentity(proxyUser.Email) || isReservedTestIdentityEmail(proxyUser.Email) {
			ws.logger().Warn("Proxy auth: rejecting reserved identity")
			http.Error(w, "access denied", http.StatusForbidden)
			return
		}

		if ws.store == nil {
			ws.logger().Error("Proxy auth: store not configured")
			http.Error(w, "internal server error", http.StatusInternalServerError)
			return
		}

		if !checkUserAuthorized(ctx, proxyUser.Email, ws.authorizedDomains(), ws.adminEmails(), ws.userAccessMode(), ws.store) {
			ws.logger().Warn("Proxy auth: user not authorized")
			// The decision above stands; the code is read again only for the
			// audit reason. If it reads "" (settings changed in between), the
			// reason follows the access mode.
			denial := checkSignInDenial(ctx, proxyUser.Email, ws.authorizedDomains(), ws.adminEmails(), ws.userAccessMode(), ws.store)
			ws.auditSignInDenied(ctx, proxyUser.Email, denial)
			http.Error(w, "access denied: email not authorized", http.StatusForbidden)
			return
		}

		// Find or create user (same pattern as handleOAuthCallback)
		user, err := ws.store.GetUserByEmail(ctx, proxyUser.Email)
		syncGrants := true
		applyDefaultGrants := false
		roleChanged := false
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			// Genuine DB error — don't treat as "create new user"
			ws.logger().Error("Proxy auth: failed to look up user", "error", err)
			http.Error(w, "internal server error", http.StatusInternalServerError)
			return
		}
		if errors.Is(err, store.ErrNotFound) {
			// Check whether this email belongs to a linked identity that moved
			// to a surviving profile during a merge, or to a merged tombstone
			// (never re-provision a duplicate profile for a merged source email).
			if resolved, rErr := multiidentity.ResolveUserByEmail(ctx, ws.store, proxyUser.Email); rErr == nil && resolved != nil {
				user = resolved
				err = nil
			} else if rErr != nil && !errors.Is(rErr, store.ErrNotFound) {
				ws.logger().Error("Proxy auth: failed to resolve linked identity email", "error", rErr)
				http.Error(w, "internal server error", http.StatusInternalServerError)
				return
			} else {
				if mergeRec, mErr := ws.store.GetUserMergeBySourceEmail(ctx, proxyUser.Email); mErr == nil && mergeRec != nil {
					ws.logger().Warn("Proxy auth: refusing login for merged source email",
						"source_user_id", mergeRec.SourceUserID, "target_user_id", mergeRec.TargetUserID)
					http.Error(w, "access denied: account has been merged", http.StatusForbidden)
					return
				} else if mErr != nil && !errors.Is(mErr, store.ErrNotFound) {
					ws.logger().Error("Proxy auth: failed to check user merge tombstones", "error", mErr)
					http.Error(w, "internal server error", http.StatusInternalServerError)
					return
				}
			}
		}
		if err != nil {
			applyDefaultGrants = true
			// User not found — create new user
			role := determineUserRole(proxyUser.Email, ws.adminEmails(), "", ws.isDemotionSafe(), false, ws.defaultUserRole())
			user = &store.User{
				ID:          generateID(),
				Email:       proxyUser.Email,
				DisplayName: proxyUser.DisplayName,
				AvatarURL:   "",
				Role:        role,
				Status:      "active",
				Created:     time.Now(),
				LastLogin:   time.Now(),
			}
			if err := ws.store.CreateUser(ctx, user); err != nil {
				ws.logger().Error("Proxy auth: failed to create user", "error", err)
				http.Error(w, "internal server error", http.StatusInternalServerError)
				return
			}
			ws.logger().Info("Proxy auth: created new user", "user_id", user.ID)
			// Cold-start fix: when a new user is provisioned as admin,
			// immediately create the system-scoped super-admin RoleBinding
			// (mirrors provisionUser in handlers_auth.go).
			if user.Role == "admin" {
				ensureSuperAdminRoleBinding(ctx, ws.store, user.ID)
			}
		} else {
			// Reject suspended or non-eligible (e.g. merged) users
			if user.Status == "suspended" {
				ws.logger().Warn("Proxy auth: user is suspended", "user_id", user.ID)
				ws.serveSuspendedResponse(w, r, proxyUser.Email)
				return
			}
			if user.Status != store.UserStatusActive && user.Status != store.UserStatusInvited {
				ws.logger().Warn("Proxy auth: user status not eligible", "user_id", user.ID, "status", user.Status)
				http.Error(w, "access denied", http.StatusForbidden)
				return
			}

			// Track whether we need to create or delete a super-admin
			// RoleBinding. The actual mutation is deferred until after
			// UpdateUser succeeds so that a failed UpdateUser cannot leave
			// the binding state diverged from User.Role.
			var bindingSuperAdmin string // "", "ensure", or "delete"
			activating := user.Status == store.UserStatusInvited

			if activating {
				applyDefaultGrants = true
				// Transition invited → active on first login
				// (mirrors handleOAuthCallback's invited→active block)
				ws.logger().Info("user activated from invited state via proxy auth", "user_id", user.ID)
				user.Status = store.UserStatusActive
				if proxyUser.DisplayName != "" {
					user.DisplayName = proxyUser.DisplayName
				}
				user.LastLogin = time.Now()
				oldRole := user.Role
				proxyUIPromoted := hasUIPromotedBinding(ctx, ws.store, user.ID)
				// The stored role on an invited row is a placeholder (invites carry
				// no role): evaluate as a brand-new user, except keep an admin that
				// was already promoted through the admin UI.
				activationRole := ""
				if user.Role == store.UserRoleAdmin && proxyUIPromoted {
					activationRole = user.Role
				}
				if webMultiIdentityEnabled(ws) {
					emails, complete := collectVerifiedUserEmails(ctx, ws.store, user.ID, proxyUser.Email)
					user.Role = determineUserRoleForEmails(emails, ws.adminEmails(), activationRole, ws.isDemotionSafe() && complete, proxyUIPromoted, ws.defaultUserRole())
				} else {
					user.Role = determineUserRole(proxyUser.Email, ws.adminEmails(), activationRole, ws.isDemotionSafe(), proxyUIPromoted, ws.defaultUserRole())
				}
				if oldRole == "admin" && user.Role != "admin" {
					bindingSuperAdmin = "delete"
				} else if user.Role == "admin" {
					bindingSuperAdmin = "ensure"
				}
			} else {
				// Update last login and backfill profile
				user.LastLogin = time.Now()
				if proxyUser.DisplayName != "" && user.DisplayName == "" {
					user.DisplayName = proxyUser.DisplayName
				}
				// Re-evaluate admin status on every login (matches handleOAuthCallback / provisionUser)
				proxyUIPromoted := hasUIPromotedBinding(ctx, ws.store, user.ID)
				var newRole string
				if webMultiIdentityEnabled(ws) {
					emails, complete := collectVerifiedUserEmails(ctx, ws.store, user.ID, proxyUser.Email)
					newRole = determineUserRoleForEmails(emails, ws.adminEmails(), user.Role, ws.isDemotionSafe() && complete, proxyUIPromoted, ws.defaultUserRole())
				} else {
					newRole = determineUserRole(proxyUser.Email, ws.adminEmails(), user.Role, ws.isDemotionSafe(), proxyUIPromoted, ws.defaultUserRole())
				}
				if user.Role != newRole {
					oldRole := user.Role
					ws.logger().Info("User role changed on proxy login", "user_id", user.ID, "old_role", oldRole, "new_role", newRole)
					user.Role = newRole
					roleChanged = true
					if oldRole == "admin" {
						bindingSuperAdmin = "delete"
						applyDefaultGrants = true
					} else if newRole == "admin" {
						bindingSuperAdmin = "ensure"
					}
				}
			}
			patch := signInUserPatch{
				activating:     activating,
				status:         user.Status,
				roleChanged:    roleChanged,
				role:           user.Role,
				idpDisplayName: proxyUser.DisplayName,
				lastLogin:      user.LastLogin,
			}
			var freshUser *store.User
			txErr := ws.store.WithTx(ctx, func(tx store.Store) error {
				if err := tx.LockUserRow(ctx, user.ID, true); err != nil {
					return err
				}
				fresh, err := tx.GetUser(ctx, user.ID)
				if err != nil {
					return err
				}
				if fresh.Status == store.UserStatusSuspended {
					return ErrUserSuspended
				}
				if fresh.Status != store.UserStatusActive && fresh.Status != store.UserStatusInvited {
					return ErrAccessDenied
				}
				applySignInUserPatch(fresh, patch)
				if err := tx.UpdateUser(ctx, fresh); err != nil {
					return err
				}
				freshUser = fresh
				return nil
			})
			if errors.Is(txErr, ErrUserSuspended) {
				ws.logger().Warn("Proxy auth: user is suspended", "user_id", user.ID)
				ws.serveSuspendedResponse(w, r, proxyUser.Email)
				return
			}
			if errors.Is(txErr, ErrAccessDenied) {
				ws.logger().Warn("Proxy auth: user status not eligible", "user_id", user.ID)
				http.Error(w, "access denied", http.StatusForbidden)
				return
			}
			if txErr != nil {
				if activating {
					// The stored row is still invited: issue no token or
					// session for it (mirrors provisionUser).
					ws.logger().Error("Proxy auth: failed to activate invited user", "user_id", user.ID, "error", txErr)
					http.Error(w, "internal server error", http.StatusInternalServerError)
					return
				}
				ws.logger().Warn("Failed to update user via proxy auth", "user_id", user.ID, "error", txErr)
				syncGrants = false
			} else {
				if freshUser != nil {
					user = freshUser
				}
				if activating {
					LogInviteAudit(ctx, ws.auditLogger(), InviteAuditUserActivated, proxyUser.Email, "", user.ID, proxyUser.Email, nil)
				}
				// Apply binding changes only after UpdateUser has succeeded.
				switch bindingSuperAdmin {
				case "ensure":
					ensureSuperAdminRoleBinding(ctx, ws.store, user.ID)
				case "delete":
					deleteSuperAdminRoleBinding(ctx, ws.store, user.ID)
				}
			}
		}

		// Make the hub-members group, hub-viewer binding, or custom default role
		// binding match the stored role (mirrors provisionUser). Skipped when
		// UpdateUser failed, so the grants keep following the persisted role.
		// Best-effort: a failure is logged and the login continues; the startup
		// backfill repairs built-in grants.
		if syncGrants {
			var grantErr error
			if applyDefaultGrants {
				grantErr = applyDefaultUserRoleGrants(ctx, ws.store, user.ID, user.Role, ws.defaultUserRole(), ws.customDefaultRoleEnabled())
			} else {
				grantErr = syncHubRoleGrants(ctx, ws.store, user.ID, user.Role, store.SystemReconcileCreatedBy)
			}
			if grantErr != nil {
				ws.logger().Warn("Proxy auth: failed to sync hub role grants", "user_id", user.ID, "role", user.Role, "error", grantErr)
			}
		}
		if syncGrants && roleChanged {
			ws.publishConduitAuthzChanged(conduitAuthzMatch{UserID: user.ID})
		}

		// Generate Hub JWT tokens (mirrors devAuthMiddleware / handleOAuthCallback)
		if ws.userTokenSvc != nil {
			accessToken, refreshToken, expiresIn, err := ws.userTokenSvc.MintTokenPair(UserTokenSubject{
				UserID:            user.ID,
				Email:             user.Email,
				DisplayName:       user.DisplayName,
				Role:              user.Role,
				SessionGeneration: user.SessionGeneration,
				ClientType:        ClientTypeWeb,
			})
			if err == nil {
				session.Values[sessKeyHubAccessToken] = accessToken
				session.Values[sessKeyHubRefreshToken] = refreshToken
				session.Values[sessKeyHubTokenExpiry] = time.Now().Add(time.Duration(expiresIn) * time.Second).UnixMilli()
			} else {
				ws.logger().Warn("Proxy auth: failed to generate Hub tokens", "error", err)
			}
		}

		// Populate session
		ws.dropTestIdentityValues(w, session)
		delete(session.Values, sessKeyViewAsMember)
		session.Values[sessKeyUserID] = user.ID
		session.Values[sessKeyUserEmail] = user.Email
		session.Values[sessKeyUserName] = user.DisplayName
		session.Values[sessKeyUserAvatar] = user.AvatarURL
		session.Values[sessKeyUserRole] = user.Role
		session.Values[sessKeySessionGeneration] = user.SessionGeneration

		if err := session.Save(r, w); err != nil {
			ws.logger().Error("Proxy auth: failed to save session", "error", err)
		}

		ws.logger().Info("Proxy auth: session created",
			"provider", ws.config.ProxyAuthenticator.Name(),
			"user_id", user.ID)

		webUser := &webSessionUser{
			UserID:    user.ID,
			Email:     user.Email,
			Name:      user.DisplayName,
			AvatarURL: user.AvatarURL,
			Role:      user.Role,
		}
		ctx = context.WithValue(ctx, webUserContextKey{}, webUser)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// sessionAuthMiddleware protects web routes by requiring an authenticated session.
func (ws *WebServer) sessionAuthMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Skip auth for public routes
		if isPublicRequest(r) {
			next.ServeHTTP(w, r)
			return
		}

		// If user already in context (e.g., set by devAuthMiddleware), proceed
		if getWebSessionUser(r.Context()) != nil {
			next.ServeHTTP(w, r)
			return
		}

		// Load session
		session, err := ws.sessionStore.Get(r, webSessionName)
		if err != nil {
			session, _ = ws.sessionStore.New(r, webSessionName)
		}

		// Check for user in session
		if uid, ok := session.Values[sessKeyUserID].(string); ok && uid != "" {
			// Verify session generation against the DB to support per-user
			// session revocation. A mismatch means an admin has revoked
			// this user's sessions since login.
			//
			// The fetched dbUser is stored in the request context so that
			// downstream middleware (e.g. suspendedUserMiddleware) can
			// reuse it instead of issuing a duplicate DB query.
			var ctx = r.Context()
			if ws.store != nil {
				dbUser, err := ws.store.GetUser(ctx, uid)
				if err != nil {
					if errors.Is(err, store.ErrNotFound) && ws.classifyTestIdentitySession(r, session, nil).state == tiSessionInvalid {
						// A test identity that no longer exists: the
						// session ended. No login redirect.
						ws.clearTestIdentitySession(w, r, session)
						ws.serveTestIdentitySessionEnded(w, r)
						return
					}
					if errors.Is(err, store.ErrNotFound) {
						// User deleted — clear session and force re-login.
						// Redirect to /login (the SPA login page) rather than
						// /auth/login so the user sees the provider-choice page
						// instead of being pushed into an OAuth flow for an
						// account that no longer exists.
						session.Options.MaxAge = -1
						_ = session.Save(r, w)
						http.Redirect(w, r, "/login", http.StatusFound)
						return
					}
					// Transient DB error — fail closed with 500 but do not destroy session
					ws.logger().Error("Session auth: store lookup failed", "user_id", uid, "error", err)
					http.Error(w, "Internal Server Error", http.StatusInternalServerError)
					return
				}
				// A test identity session must pass every check
				// (fixtureSessionValid, which includes the generation),
				// or it ends here with a static page and no login
				// redirect.
				res := ws.classifyTestIdentitySession(r, session, dbUser)
				switch res.state {
				case tiSessionInvalid, tiSessionStoreError:
					ws.logger().Info("Clearing test identity web session", "reason", res.reason)
					ws.clearTestIdentitySession(w, r, session)
					ws.serveTestIdentitySessionEnded(w, r)
					return
				case tiSessionValid:
					ctx = context.WithValue(ctx, dbUserContextKey{}, dbUser)
					ctx = context.WithValue(ctx, webUserContextKey{}, testIdentityWebSessionUser(dbUser))
					next.ServeHTTP(w, r.WithContext(ctx))
					return
				}

				// Any difference refuses, the rule hub JWTs follow (see
				// sessionGenerationRefusal). A cookie without the key
				// reads 0.
				cookieGen, _ := session.Values[sessKeySessionGeneration].(int64)
				if dbUser.SessionGeneration != cookieGen {
					// Generation mismatch — force re-login
					session.Options.MaxAge = -1
					_ = session.Save(r, w)
					http.Redirect(w, r, "/auth/login", http.StatusFound)
					return
				}
				ctx = context.WithValue(ctx, dbUserContextKey{}, dbUser)
			}

			ctx = ws.webSessionContextFromCookie(ctx, session, uid, "")
			next.ServeHTTP(w, r.WithContext(ctx))
			return
		}

		// No authenticated user
		if isBrowserRequest(r) {
			// Store returnTo for post-login redirect. On a dev sign-in
			// server, a request without a session cookie carries it in
			// the redirect instead (see keepsNoAnonymousSession).
			if ws.keepsNoAnonymousSession(r) {
				http.Redirect(w, r, ws.noSessionLoginLocation(r.URL.RequestURI()), http.StatusFound)
				return
			}
			_ = ws.saveReturnTo(w, r, session, localRedirectPath(r.URL.RequestURI()))
			http.Redirect(w, r, "/auth/login", http.StatusFound)
			return
		}

		// Non-browser request: return 401 JSON
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_ = json.NewEncoder(w).Encode(map[string]string{
			"error": "authentication required",
		})
	})
}

// saveReturnTo stores next, a path on this server, as the post-sign-in
// return path and saves the session. When the session cannot be saved with
// it (a long query can push the cookie past its size limit), it stores the
// path without its query and fragment, checked again with localRedirectPath.
// When that cannot be saved either, or no shorter local path exists, it drops
// the return path and saves the session without it, so a return path saved
// earlier in the session is cleared and sign-in lands on /. It returns an
// error only when the session cannot be saved at all.
//
// Any save error gets the shorter path: securecookie's size error is not
// detectable by value (an unexported sentinel formatted with %s, inside a
// MultiError). A request with a failed save logs one Warn line, as the input
// is client-controlled, with the error and the path length, never the path or
// the cookie.
func (ws *WebServer) saveReturnTo(w http.ResponseWriter, r *http.Request, session *sessions.Session, next string) error {
	session.Values[sessKeyReturnTo] = next
	err := session.Save(r, w)
	if err == nil {
		return nil
	}
	if i := strings.IndexAny(next, "?#"); i > 0 {
		if short := localRedirectPath(next[:i]); short != "/" {
			session.Values[sessKeyReturnTo] = short
			saveErr := session.Save(r, w)
			if saveErr == nil {
				ws.logger().Warn("Sign-in return path stored without its query; the session could not be saved with the full path", "error", err, "path_len", len(next))
				return nil
			}
			err = saveErr
		}
	}
	delete(session.Values, sessKeyReturnTo)
	ws.logger().Warn("Sign-in return path dropped; the session could not be saved with it, so sign-in returns to /", "error", err, "path_len", len(next))
	// Best effort, with no second log line: a session that cannot be saved
	// without the return path either has no cookie to update.
	return session.Save(r, w)
}

// handleOAuthLogin initiates the OAuth flow for a given provider.
// Route: GET /auth/login/{provider}
// Also handles GET /auth/login (redirects to /login page).
func (ws *WebServer) handleOAuthLogin(w http.ResponseWriter, r *http.Request) {
	// Extract provider from path: /auth/login/{provider} (or empty for /auth/login)
	var provider string
	if p := r.URL.Path; p != "/auth/login" {
		provider = strings.TrimPrefix(p, "/auth/login/")
		provider = strings.TrimSuffix(provider, "/")
	}

	returnToParam := r.URL.Query().Get("returnTo")
	if returnToParam == "" {
		returnToParam = r.URL.Query().Get("return_to")
	}
	reauth := r.URL.Query().Get("reauth") == "1"

	// If no provider specified, redirect to SPA login page (or directly to
	// Google when reauth=1 and Google Web OAuth is configured).
	if provider == "" {
		if reauth && ws.oauthService != nil && ws.oauthService.IsProviderConfiguredForClient(OAuthClientTypeWeb, hubclient.OAuthProviderGoogle) {
			target := "/auth/login/google?reauth=1"
			if returnToParam != "" {
				target += "&returnTo=" + url.QueryEscape(localRedirectPath(returnToParam))
			}
			http.Redirect(w, r, target, http.StatusFound)
			return
		}
		session, err := ws.sessionStore.Get(r, webSessionName)
		if err != nil {
			session, _ = ws.sessionStore.New(r, webSessionName)
		}
		if returnToParam != "" {
			_ = ws.saveReturnTo(w, r, session, localRedirectPath(returnToParam))
		}
		http.Redirect(w, r, "/login", http.StatusFound)
		return
	}

	// Validate provider
	if !hubclient.IsKnownOAuthProvider(provider) {
		http.Error(w, "unsupported OAuth provider", http.StatusBadRequest)
		return
	}

	// Check that OAuth service is available
	if ws.oauthService == nil {
		http.Error(w, "OAuth not configured", http.StatusServiceUnavailable)
		return
	}

	if !ws.oauthService.IsProviderConfiguredForClient(OAuthClientTypeWeb, provider) {
		http.Error(w, fmt.Sprintf("OAuth provider %s is not configured", provider), http.StatusBadRequest)
		return
	}

	// Generate state for CSRF protection
	stateBytes := make([]byte, 32)
	if _, err := rand.Read(stateBytes); err != nil {
		http.Error(w, "failed to generate state", http.StatusInternalServerError)
		return
	}
	state := hex.EncodeToString(stateBytes)

	// Store state in session
	session, err := ws.sessionStore.Get(r, webSessionName)
	if err != nil {
		session, _ = ws.sessionStore.New(r, webSessionName)
	}
	session.Values[sessKeyOAuthState] = state
	// The sign-in page passes returnTo on when a provider is picked; only
	// a path on this server is stored. A return path the session cannot
	// hold is dropped, so the sign-in proceeds with the OAuth state and
	// lands on /.
	var saveErr error
	if returnToParam != "" {
		saveErr = ws.saveReturnTo(w, r, session, localRedirectPath(returnToParam))
	} else {
		saveErr = session.Save(r, w)
	}
	if saveErr != nil {
		ws.logger().Error("Failed to save OAuth state to session", "error", saveErr)
		http.Error(w, "session error", http.StatusInternalServerError)
		return
	}

	// Build redirect URI
	redirectURI := ws.config.BaseURL + "/auth/callback/" + provider

	// Get authorization URL
	authURL, err := ws.oauthService.GetAuthorizationURLForClient(OAuthClientTypeWeb, provider, redirectURI, state)
	if err != nil {
		ws.logger().Error("Failed to generate OAuth URL", "provider", provider, "error", err)
		http.Error(w, "failed to generate auth URL", http.StatusInternalServerError)
		return
	}
	if reauth && provider == hubclient.OAuthProviderGoogle {
		if parsed, parseErr := url.Parse(authURL); parseErr == nil {
			q := parsed.Query()
			q.Set("prompt", "login")
			q.Set("max_age", "0")
			parsed.RawQuery = q.Encode()
			authURL = parsed.String()
		}
	}

	http.Redirect(w, r, authURL, http.StatusFound)
}

// handleOAuthCallback handles the OAuth provider callback.
// Route: GET /auth/callback/{provider}
func (ws *WebServer) handleOAuthCallback(w http.ResponseWriter, r *http.Request) {
	// Extract provider
	provider := strings.TrimPrefix(r.URL.Path, "/auth/callback/")
	provider = strings.TrimSuffix(provider, "/")

	if !hubclient.IsKnownOAuthProvider(provider) {
		http.Error(w, "unsupported OAuth provider", http.StatusBadRequest)
		return
	}

	if ws.oauthService == nil || ws.store == nil {
		http.Error(w, "OAuth not configured", http.StatusServiceUnavailable)
		return
	}

	// Load session
	session, err := ws.sessionStore.Get(r, webSessionName)
	if err != nil {
		ws.logger().Error("Failed to load session for callback", "error", err)
		http.Redirect(w, r, "/login?error=session_error", http.StatusFound)
		return
	}

	// Validate state (CSRF protection)
	expectedState, _ := session.Values[sessKeyOAuthState].(string)
	actualState := r.URL.Query().Get("state")
	if expectedState == "" || !apiclient.ValidateDevToken(actualState, expectedState) {
		ws.logger().Warn("OAuth state mismatch", "provider", provider)
		http.Redirect(w, r, "/login?error=state_mismatch", http.StatusFound)
		return
	}

	// Clear state from session
	delete(session.Values, sessKeyOAuthState)

	// Check for error from provider
	if errParam := r.URL.Query().Get("error"); errParam != "" {
		ws.logger().Warn("OAuth provider returned error", "provider", provider, "error", errParam)
		http.Redirect(w, r, "/login?error="+url.QueryEscape(errParam), http.StatusFound)
		return
	}

	code := r.URL.Query().Get("code")
	if code == "" {
		http.Redirect(w, r, "/login?error=no_code", http.StatusFound)
		return
	}

	// Build redirect URI (must match the one used in the login request)
	redirectURI := ws.config.BaseURL + "/auth/callback/" + provider

	// Exchange code for user info (direct function call, no HTTP)
	ctx := r.Context()
	userInfo, err := ws.oauthService.ExchangeCodeForClient(ctx, OAuthClientTypeWeb, provider, code, redirectURI)
	if err != nil {
		ws.logger().Error("OAuth code exchange failed", "provider", provider, "error", err)
		http.Redirect(w, r, "/login?error=exchange_failed", http.StatusFound)
		return
	}

	// See isReservedPlatformIdentity: every path that provisions a user or
	// mints/re-mints a hub token checks this. A service account cannot
	// complete interactive OAuth, so this is not reachable in practice; kept
	// for consistency with the other find-or-create paths.
	if ws.isTransportIdentity(userInfo.Email) || isReservedTestIdentityEmail(userInfo.Email) || (provider == "google" && isGoogleServiceAccount(userInfo.Email)) {
		ws.logger().Warn("OAuth callback: rejecting reserved identity")
		http.Redirect(w, r, "/login?error=unauthorized_domain", http.StatusFound)
		return
	}

	var (
		user    *store.User
		binding *store.ExternalIdentityBinding
	)

	// Subject-first resolution for Google OAuth when hub.multi_identity is
	// enabled, a subject ID is present, and either a binding already exists or
	// the email domain is authoritative (gmail.com or matching Workspace hd).
	multiIdentityOn := webMultiIdentityEnabled(ws)
	useSubjectResolver := false
	if multiIdentityOn && provider == "google" && userInfo.ID != "" {
		if _, err := ws.store.GetExternalIdentity(ctx, "google", googleid.GoogleCanonicalIssuer, userInfo.ID); err == nil {
			useSubjectResolver = true
		} else if !errors.Is(err, store.ErrNotFound) {
			ws.logger().Error("OAuth callback: external identity lookup failed", "error", err)
			http.Redirect(w, r, "/login?error=user_create_failed", http.StatusFound)
			return
		} else if isAuthoritativeEmailDomain(userInfo.Email, userInfo.HostedDomain) {
			useSubjectResolver = true
		}
	}

	if useSubjectResolver {
		signInDenialFn := func(ctx context.Context, email string) string {
			return checkSignInDenial(ctx, email, ws.authorizedDomains(), ws.adminEmails(), ws.userAccessMode(), ws.store)
		}
		authorizeFn := func(ctx context.Context, email string) bool {
			return signInDenialFn(ctx, email) == ""
		}
		roleForNewFn := func(ctx context.Context, email string) string {
			return determineUserRole(email, ws.adminEmails(), "", ws.isDemotionSafe(), false, ws.defaultUserRole())
		}
		policyDeps := signInPolicyDeps{
			authorize:    authorizeFn,
			signInDenial: signInDenialFn,
			activationRole: func(ctx context.Context, email, currentRole, userID string) string {
				oauthUIPromoted := hasUIPromotedBinding(ctx, ws.store, userID)
				activationRole := ""
				if currentRole == store.UserRoleAdmin && oauthUIPromoted {
					activationRole = currentRole
				}
				emails, complete := collectVerifiedUserEmails(ctx, ws.store, userID, email)
				return determineUserRoleForEmails(emails, ws.adminEmails(), activationRole, ws.isDemotionSafe() && complete, oauthUIPromoted, ws.defaultUserRole())
			},
			roleFor: func(ctx context.Context, email, currentRole, userID string) string {
				oauthUIPromoted := hasUIPromotedBinding(ctx, ws.store, userID)
				emails, complete := collectVerifiedUserEmails(ctx, ws.store, userID, email)
				return determineUserRoleForEmails(emails, ws.adminEmails(), currentRole, ws.isDemotionSafe() && complete, oauthUIPromoted, ws.defaultUserRole())
			},
			withTx: ws.store.WithTx,
			ensureSuperAdminBinding: func(ctx context.Context, userID string) {
				ensureSuperAdminRoleBinding(ctx, ws.store, userID)
			},
			deleteSuperAdminBinding: func(ctx context.Context, userID string) {
				deleteSuperAdminRoleBinding(ctx, ws.store, userID)
			},
			syncGrants: func(ctx context.Context, userID, role string) error {
				return syncHubRoleGrants(ctx, ws.store, userID, role, store.SystemReconcileCreatedBy)
			},
			applyDefaultGrants: func(ctx context.Context, userID, role string) error {
				return applyDefaultUserRoleGrants(ctx, ws.store, userID, role, ws.defaultUserRole(), ws.customDefaultRoleEnabled())
			},
			auditActivated: func(ctx context.Context, email, userID string) {
				LogInviteAudit(ctx, ws.auditLogger(), InviteAuditUserActivated, email, "", userID, email, nil)
			},
			auditDenied: func(ctx context.Context, email, denial string) {
				ws.auditSignInDenied(ctx, email, denial)
			},
		}
		resolver := NewGoogleIdentityResolver(ws.store, ws.store, authorizeFn, roleForNewFn, ws.logger())
		resolver.SetSignInDenial(signInDenialFn)
		resolver.SetSignInPolicyDeps(policyDeps)
		resolver.SetPlatformAuthSA(ws.config.PlatformAuthSA)
		resolver.SetDriverPrincipals(ws.proxyDrivers)

		validated := &ValidatedGoogleIdentity{
			Subject:      userInfo.ID,
			Issuer:       googleid.GoogleCanonicalIssuer,
			Email:        userInfo.Email,
			HostedDomain: userInfo.HostedDomain,
			DisplayName:  userInfo.DisplayName,
			AvatarURL:    userInfo.AvatarURL,
		}
		var resolveErr error
		user, binding, resolveErr = resolver.ResolveWithBinding(ctx, validated, ResolvePolicy{DisallowServiceAccounts: true})
		if resolveErr != nil {
			handleWebOAuthResolveError(ws, w, r, resolveErr, userInfo.Email, signInDenialFn)
			return
		}
	} else {
		// Check if user is authorized (admin bypass, domain check, access mode)
		if denial := checkSignInDenial(ctx, userInfo.Email, ws.authorizedDomains(), ws.adminEmails(), ws.userAccessMode(), ws.store); denial != "" {
			ws.logger().Warn("Unauthorized user", "reason", denial)
			ws.auditSignInDenied(ctx, userInfo.Email, denial)
			http.Redirect(w, r, "/login?error="+url.QueryEscape(denial), http.StatusFound)
			return
		}

		// Find or create user
		var lookupErr error
		user, lookupErr = ws.store.GetUserByEmail(ctx, userInfo.Email)
		syncGrants := true
		applyDefaultGrants := false
		roleChanged := false
		if lookupErr != nil {
			applyDefaultGrants = true
			// Create new user (only reachable in open/domain_restricted modes;
			// in invite_only mode, checkUserAuthorized already confirmed a User record exists)
			role := determineUserRole(userInfo.Email, ws.adminEmails(), "", ws.isDemotionSafe(), false, ws.defaultUserRole())
			user = &store.User{
				ID:          generateID(),
				Email:       userInfo.Email,
				DisplayName: userInfo.DisplayName,
				AvatarURL:   sanitizeAvatarURL(userInfo.AvatarURL),
				Role:        role,
				Status:      "active",
				Created:     time.Now(),
				LastLogin:   time.Now(),
			}
			if err := ws.store.CreateUser(ctx, user); err != nil {
				ws.logger().Error("Failed to create user", "error", err)
				http.Redirect(w, r, "/login?error=user_create_failed", http.StatusFound)
				return
			}
			// Cold-start fix: when a new user is provisioned as admin,
			// immediately create the system-scoped super-admin RoleBinding
			// (mirrors provisionUser in handlers_auth.go).
			if user.Role == "admin" {
				ensureSuperAdminRoleBinding(ctx, ws.store, user.ID)
			}
		} else {
			// Reject suspended or non-eligible (e.g. merged) users
			if user.Status == store.UserStatusSuspended {
				ws.logger().Warn("login rejected: user is suspended", "user_id", user.ID)
				http.Redirect(w, r, "/login?error=suspended", http.StatusFound)
				return
			}
			if user.Status != store.UserStatusActive && user.Status != store.UserStatusInvited {
				rejectNonEligibleOAuthUser(ws, w, r, user.ID, user.Status)
				return
			}

			// Track whether we need to create or delete a super-admin
			// RoleBinding. The actual mutation is deferred until after
			// UpdateUser succeeds so that a failed UpdateUser cannot leave
			// the binding state diverged from User.Role.
			var bindingSuperAdmin string // "", "ensure", or "delete"
			activating := user.Status == store.UserStatusInvited

			if activating {
				applyDefaultGrants = true
				// Transition invited → active on first login
				ws.logger().Info("user activated from invited state", "user_id", user.ID)
				user.Status = store.UserStatusActive
				if userInfo.DisplayName != "" {
					user.DisplayName = userInfo.DisplayName
				}
				if avatarURL := sanitizeAvatarURL(userInfo.AvatarURL); avatarURL != "" {
					user.AvatarURL = avatarURL
				} else if isInvalidStoredAvatarURL(user.AvatarURL) {
					user.AvatarURL = ""
				}
				user.LastLogin = time.Now()
				oldRole := user.Role
				oauthUIPromoted := hasUIPromotedBinding(ctx, ws.store, user.ID)
				// The stored role on an invited row is a placeholder (invites carry
				// no role): evaluate as a brand-new user, except keep an admin that
				// was already promoted through the admin UI.
				activationRole := ""
				if user.Role == store.UserRoleAdmin && oauthUIPromoted {
					activationRole = user.Role
				}
				if multiIdentityOn {
					emails, complete := collectVerifiedUserEmails(ctx, ws.store, user.ID, userInfo.Email)
					user.Role = determineUserRoleForEmails(emails, ws.adminEmails(), activationRole, ws.isDemotionSafe() && complete, oauthUIPromoted, ws.defaultUserRole())
				} else {
					user.Role = determineUserRole(userInfo.Email, ws.adminEmails(), activationRole, ws.isDemotionSafe(), oauthUIPromoted, ws.defaultUserRole())
				}
				if oldRole == "admin" && user.Role != "admin" {
					bindingSuperAdmin = "delete"
				} else if user.Role == "admin" {
					bindingSuperAdmin = "ensure"
				}
			} else {
				// Update last login
				user.LastLogin = time.Now()
				if avatarURL := sanitizeAvatarURL(userInfo.AvatarURL); isInvalidStoredAvatarURL(user.AvatarURL) {
					user.AvatarURL = avatarURL
				} else if avatarURL != "" && user.AvatarURL == "" {
					user.AvatarURL = avatarURL
				}
				if userInfo.DisplayName != "" && user.DisplayName == "" {
					user.DisplayName = userInfo.DisplayName
				}
				// Re-evaluate admin status on every login
				oauthUIPromoted := hasUIPromotedBinding(ctx, ws.store, user.ID)
				var newRole string
				if multiIdentityOn {
					emails, complete := collectVerifiedUserEmails(ctx, ws.store, user.ID, userInfo.Email)
					newRole = determineUserRoleForEmails(emails, ws.adminEmails(), user.Role, ws.isDemotionSafe() && complete, oauthUIPromoted, ws.defaultUserRole())
				} else {
					newRole = determineUserRole(userInfo.Email, ws.adminEmails(), user.Role, ws.isDemotionSafe(), oauthUIPromoted, ws.defaultUserRole())
				}
				if user.Role != newRole {
					oldRole := user.Role
					ws.logger().Info("User role changed on login", "user_id", user.ID, "old_role", oldRole, "new_role", newRole)
					user.Role = newRole
					roleChanged = true
					if oldRole == "admin" {
						bindingSuperAdmin = "delete"
						applyDefaultGrants = true
					} else if newRole == "admin" {
						bindingSuperAdmin = "ensure"
					}
				}
			}
			patch := signInUserPatch{
				activating:     activating,
				status:         user.Status,
				roleChanged:    roleChanged,
				role:           user.Role,
				idpDisplayName: userInfo.DisplayName,
				idpAvatarURL:   userInfo.AvatarURL,
				lastLogin:      user.LastLogin,
			}
			var freshUser *store.User
			txErr := ws.store.WithTx(ctx, func(tx store.Store) error {
				if err := tx.LockUserRow(ctx, user.ID, true); err != nil {
					return err
				}
				fresh, err := tx.GetUser(ctx, user.ID)
				if err != nil {
					return err
				}
				if fresh.Status == store.UserStatusSuspended {
					return ErrUserSuspended
				}
				if fresh.Status != store.UserStatusActive && fresh.Status != store.UserStatusInvited {
					return ErrAccessDenied
				}
				applySignInUserPatch(fresh, patch)
				if err := tx.UpdateUser(ctx, fresh); err != nil {
					return err
				}
				freshUser = fresh
				return nil
			})
			if errors.Is(txErr, ErrUserSuspended) {
				ws.logger().Warn("login rejected: user is suspended", "user_id", user.ID)
				http.Redirect(w, r, "/login?error=suspended", http.StatusFound)
				return
			}
			if errors.Is(txErr, ErrAccessDenied) {
				rejectNonEligibleOAuthUser(ws, w, r, user.ID, "")
				return
			}
			if txErr != nil {
				if activating {
					// The stored row is still invited: issue no token or
					// session for it (mirrors provisionUser).
					ws.logger().Error("Failed to activate invited user on login", "error", txErr)
					http.Redirect(w, r, "/login?error=user_create_failed", http.StatusFound)
					return
				}
				ws.logger().Warn("Failed to update user on login", "user_id", user.ID, "error", txErr)
				syncGrants = false
			} else {
				if freshUser != nil {
					user = freshUser
				}
				if activating {
					LogInviteAudit(ctx, ws.auditLogger(), InviteAuditUserActivated, userInfo.Email, "", user.ID, userInfo.Email, nil)
				}
				// Apply binding changes only after UpdateUser has succeeded.
				switch bindingSuperAdmin {
				case "ensure":
					ensureSuperAdminRoleBinding(ctx, ws.store, user.ID)
				case "delete":
					deleteSuperAdminRoleBinding(ctx, ws.store, user.ID)
				}
			}
		}

		// Make the hub-members group, hub-viewer binding, or custom default role
		// binding match the stored role (mirrors provisionUser). Skipped when
		// UpdateUser failed, so the grants keep following the persisted role.
		// Best-effort: a failure is logged and the login continues; the startup
		// backfill repairs built-in grants.
		if syncGrants {
			var grantErr error
			if applyDefaultGrants {
				grantErr = applyDefaultUserRoleGrants(ctx, ws.store, user.ID, user.Role, ws.defaultUserRole(), ws.customDefaultRoleEnabled())
			} else {
				grantErr = syncHubRoleGrants(ctx, ws.store, user.ID, user.Role, store.SystemReconcileCreatedBy)
			}
			if grantErr != nil {
				ws.logger().Warn("OAuth login: failed to sync hub role grants", "user_id", user.ID, "role", user.Role, "error", grantErr)
			}
		}
		if syncGrants && roleChanged {
			ws.publishConduitAuthzChanged(conduitAuthzMatch{UserID: user.ID})
		}
	}

	loginID, loginEmail, loginHD := loginIdentityFieldsFromBinding(binding, userInfo.Email)
	authTime := time.Now().UTC().Unix()

	// Generate Hub tokens if token service is available
	if ws.userTokenSvc != nil {
		accessToken, refreshToken, expiresIn, err := ws.userTokenSvc.MintTokenPair(UserTokenSubject{
			UserID:            user.ID,
			Email:             user.Email,
			DisplayName:       user.DisplayName,
			Role:              user.Role,
			SessionGeneration: user.SessionGeneration,
			ClientType:        ClientTypeWeb,
			LoginIdentityID:   loginID,
			LoginEmail:        loginEmail,
			LoginHostedDomain: loginHD,
			AuthTime:          authTime,
		})
		if err != nil {
			ws.logger().Warn("Failed to generate Hub tokens", "error", err)
		} else {
			session.Values[sessKeyHubAccessToken] = accessToken
			session.Values[sessKeyHubRefreshToken] = refreshToken
			session.Values[sessKeyHubTokenExpiry] = time.Now().Add(time.Duration(expiresIn) * time.Second).UnixMilli()
		}
	}

	// Store user info in session
	ws.dropTestIdentityValues(w, session)
	delete(session.Values, sessKeyViewAsMember)
	session.Values[sessKeyUserID] = user.ID
	session.Values[sessKeyUserEmail] = user.Email
	session.Values[sessKeyUserName] = user.DisplayName
	session.Values[sessKeyUserAvatar] = user.AvatarURL
	session.Values[sessKeyUserRole] = user.Role
	session.Values[sessKeySessionGeneration] = user.SessionGeneration
	if loginID != "" {
		session.Values[sessKeyLoginIdentityID] = loginID
	} else {
		delete(session.Values, sessKeyLoginIdentityID)
	}
	if loginEmail != "" {
		session.Values[sessKeyLoginEmail] = loginEmail
	} else {
		delete(session.Values, sessKeyLoginEmail)
	}
	if loginHD != "" {
		session.Values[sessKeyLoginHD] = loginHD
	} else {
		delete(session.Values, sessKeyLoginHD)
	}
	session.Values[sessKeyAuthTime] = authTime

	// Get returnTo and clear it
	returnTo, _ := session.Values[sessKeyReturnTo].(string)
	delete(session.Values, sessKeyReturnTo)

	if err := session.Save(r, w); err != nil {
		ws.logger().Warn("Failed to save session after OAuth callback, retrying without tokens", "error", err)
		// The most likely cause is cookie size overflow from large JWT tokens.
		// Drop the tokens and try again so the user can still log in.
		delete(session.Values, sessKeyHubAccessToken)
		delete(session.Values, sessKeyHubRefreshToken)
		delete(session.Values, sessKeyHubTokenExpiry)
		if err2 := session.Save(r, w); err2 != nil {
			ws.logger().Error("Failed to save session even without tokens", "error", err2)
			http.Redirect(w, r, "/login?error=session_error", http.StatusFound)
			return
		}
	}

	// The redirect goes to a path on this server only, whatever the
	// session holds.
	http.Redirect(w, r, localRedirectPath(returnTo), http.StatusFound)
}

func handleWebOAuthResolveError(ws *WebServer, w http.ResponseWriter, r *http.Request, resolveErr error, email string, signInDenialFn func(context.Context, string) string) {
	switch {
	case errors.Is(resolveErr, ErrUserSuspended):
		ws.logger().Warn("login rejected: user is suspended")
		http.Redirect(w, r, "/login?error=suspended", http.StatusFound)
	case errors.Is(resolveErr, ErrAccessDenied):
		denial := signInDenialFn(r.Context(), email)
		if denial == "" {
			denial = signInDeniedDomain
		}
		ws.logger().Warn("Unauthorized user", "reason", denial)
		http.Redirect(w, r, "/login?error="+url.QueryEscape(denial), http.StatusFound)
	case errors.Is(resolveErr, errBindingConflict):
		ws.logger().Warn("OAuth callback: identity binding conflict")
		http.Redirect(w, r, "/login?error=identity_binding_conflict", http.StatusFound)
	case errors.Is(resolveErr, errNonAuthoritativeEmail):
		ws.logger().Warn("OAuth callback: non-authoritative email domain")
		http.Redirect(w, r, "/login?error=non_authoritative_email", http.StatusFound)
	default:
		ws.logger().Error("OAuth callback: Google identity resolution failed", "error", resolveErr)
		http.Redirect(w, r, "/login?error=user_create_failed", http.StatusFound)
	}
}

func rejectNonEligibleOAuthUser(ws *WebServer, w http.ResponseWriter, r *http.Request, userID, status string) {
	if status != "" {
		ws.logger().Warn("login rejected: user status not eligible", "user_id", userID, "status", status)
	} else {
		ws.logger().Warn("login rejected: user status not eligible", "user_id", userID)
	}
	http.Redirect(w, r, "/login?error=unauthorized_domain", http.StatusFound)
}

// presenceLogoutHub is the narrow hub hook used by WebServer.handleLogout to
// clear presence leases on sign-out across all auth modes (SEC-3).
type presenceLogoutHub interface {
	ClearPresenceForLogout(ctx context.Context, userID, clientID string)
}

// SetPresenceLogoutHub wires the hub presence logout hook onto the web server.
func (ws *WebServer) SetPresenceLogoutHub(h presenceLogoutHub) {
	ws.presenceLogoutHub = h
}

func (ws *WebServer) resolveLogoutUserID(r *http.Request) string {
	if sessUser := getWebSessionUser(r.Context()); sessUser != nil && sessUser.UserID != "" {
		return sessUser.UserID
	}
	if ident := GetIdentityFromContext(r.Context()); ident != nil && ident.ID() != "" {
		return ident.ID()
	}
	if ws.sessionStore != nil {
		if session, err := ws.sessionStore.Get(r, webSessionName); err == nil {
			if uid := sessionString(session, sessKeyUserID); uid != "" {
				return uid
			}
		}
	}
	if ws.config.AuthMode == "proxy" && ws.config.ProxyAuthenticator != nil && ws.store != nil {
		if proxyUser, err := ws.config.ProxyAuthenticator.Authenticate(r); err == nil && proxyUser != nil && proxyUser.Email != "" {
			if !ws.proxyDrivers.contains(proxyUser.Email) &&
				!ws.isTransportIdentity(proxyUser.Email) &&
				!isReservedTestIdentityEmail(proxyUser.Email) {
				if u, uErr := ws.store.GetUserByEmail(r.Context(), proxyUser.Email); uErr == nil && u != nil {
					return u.ID
				}
			}
		}
	}
	return ""
}

// handleLogout clears the session and redirects to login (or returns JSON for API).
// In proxy mode, logout is a no-op (the proxy owns the session) — optionally
// redirect to IAP's clear_login_cookie endpoint.
// Route: GET /auth/logout, POST /auth/logout
func (ws *WebServer) handleLogout(w http.ResponseWriter, r *http.Request) {
	// Resolve authenticated user identity BEFORE the proxy/IAP early return
	// so presence leases clear deterministically in every auth mode (SEC-3).
	if ws.presenceLogoutHub != nil {
		if logoutUID := ws.resolveLogoutUserID(r); logoutUID != "" {
			clientID := strings.TrimSpace(r.Header.Get("X-Scion-Presence-Client"))
			ws.presenceLogoutHub.ClearPresenceForLogout(r.Context(), logoutUID, clientID)
		}
	}

	// In proxy mode, the hub does not own the session.
	if ws.config.AuthMode == "proxy" {
		// A test identity web session is still cleared here; a view-as-member
		// flag is also cleared so IAP sign-out ends the mode.
		if ws.sessionStore == nil {
			// No session store: nothing to clear.
		} else if session, err := ws.sessionStore.Get(r, webSessionName); err == nil {
			if ws.classifyTestIdentitySession(r, session, nil).isTestIdentitySession() {
				ws.clearTestIdentitySession(w, r, session)
			} else if sessionViewAsMember(session) {
				uid := sessionString(session, sessKeyUserID)
				delete(session.Values, sessKeyViewAsMember)
				delete(session.Values, sessKeyHubAccessToken)
				delete(session.Values, sessKeyHubRefreshToken)
				delete(session.Values, sessKeyHubTokenExpiry)
				if saveErr := session.Save(r, w); saveErr != nil {
					ws.logger().Error("Failed to clear view-as-member on proxy logout", "error", saveErr)
				}
				if ws.viewAsMemberHub != nil && uid != "" {
					ws.viewAsMemberHub.RecordViewAsMemberTransition(r.Context(), uid, false, viewAsMemberReasonSignOut)
					defer func() {
						if flusher, ok := w.(http.Flusher); ok {
							flusher.Flush()
						}
						ws.viewAsMemberHub.PublishSessionModeChanged(r.Context(), uid)
					}()
				}
			} else if _, present := ws.readTestIdentityMarker(r); present {
				ws.expireTestIdentityMarker(w)
			}
		} else if _, present := ws.readTestIdentityMarker(r); present {
			ws.expireTestIdentityMarker(w)
		}
		if isBrowserRequest(r) {
			// Redirect to IAP's clear login cookie endpoint
			http.Redirect(w, r, "/_gcp_iap/clear_login_cookie", http.StatusFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"success": true,
			"message": "proxy mode: session is managed by the authenticating proxy",
		})
		return
	}

	session, err := ws.sessionStore.Get(r, webSessionName)
	if err != nil {
		session, _ = ws.sessionStore.New(r, webSessionName)
	}

	wasVam := sessionViewAsMember(session)
	vamUID := sessionString(session, sessKeyUserID)

	// Clear all session values
	for key := range session.Values {
		delete(session.Values, key)
	}
	session.Options.MaxAge = -1 // Delete cookie
	if err := session.Save(r, w); err != nil {
		ws.logger().Error("Failed to clear session on logout", "error", err)
	}
	if _, present := ws.readTestIdentityMarker(r); present {
		ws.expireTestIdentityMarker(w)
	}
	if wasVam && ws.viewAsMemberHub != nil && vamUID != "" {
		ws.viewAsMemberHub.RecordViewAsMemberTransition(r.Context(), vamUID, false, viewAsMemberReasonSignOut)
		defer func() {
			if flusher, ok := w.(http.Flusher); ok {
				flusher.Flush()
			}
			ws.viewAsMemberHub.PublishSessionModeChanged(r.Context(), vamUID)
		}()
	}

	if isBrowserRequest(r) {
		http.Redirect(w, r, "/login", http.StatusFound)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]bool{"success": true})
}

// handleAuthMe returns the current user from the session as JSON.
// Route: GET /auth/me
func (ws *WebServer) handleAuthMe(w http.ResponseWriter, r *http.Request) {
	// A test identity web session answers only after every check, from
	// the authoritative row, with its expiry (the web shell's identity
	// chip). One that fails them is cleared and answered 401.
	if ws.sessionStore == nil {
		// No session store: nothing to check here.
	} else if session, err := ws.sessionStore.Get(r, webSessionName); err == nil {
		if uid, _ := session.Values[sessKeyUserID].(string); uid != "" {
			res := ws.classifyTestIdentitySession(r, session, nil)
			switch res.state {
			case tiSessionStoreError:
				// /auth/me grants no authority, so a store error on an
				// unhinted session keeps the existing degraded answer
				// (session fields only, below). A hinted session (any
				// test identity hint) is refused. Every authority
				// surface (sessionToBearer, page routes, dev auth, the
				// event stream) fails closed on a store error.
				if ws.isTestIdentitySessionCandidate(r, session) {
					writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "internal error", nil)
					return
				}
			case tiSessionUnverifiable:
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				_ = json.NewEncoder(w).Encode(map[string]string{"error": "authentication required"})
				return
			case tiSessionInvalid:
				ws.clearTestIdentitySession(w, r, session)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				_ = json.NewEncoder(w).Encode(map[string]string{"error": "authentication required"})
				return
			case tiSessionValid:
				resp := *testIdentityWebSessionUser(res.row)
				resp.Preferences = res.row.Preferences
				resp.SCIMManaged = res.row.SCIMManaged
				resp.TestIdentity = &webTestIdentityInfo{ExpiresAt: time.UnixMilli(res.marker.Expiry).UTC()}
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Cache-Control", "no-store")
				_ = json.NewEncoder(w).Encode(resp)
				return
			}
		}
	}

	// Check context first (set by devAuthMiddleware or sessionAuthMiddleware)
	if sessUser := getWebSessionUser(r.Context()); sessUser != nil {
		resp := *sessUser
		var rowAvatar string
		if profile, ok := loadUserProfile(r.Context(), ws.store, sessUser.UserID); ok {
			resp.Name = profile.DisplayName
			resp.Preferences = profile.Preferences
			resp.SCIMManaged = profile.SCIMManaged
			rowAvatar = profile.AvatarURL
		}
		resp.AvatarURL = resolveLiveAvatarURL(rowAvatar, sessUser.AvatarURL)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", perUserPageCacheControl)
		_ = json.NewEncoder(w).Encode(resp)
		return
	}

	// Fall back to loading from session directly
	session, err := ws.sessionStore.Get(r, webSessionName)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "authentication required"})
		return
	}

	uid, ok := session.Values[sessKeyUserID].(string)
	if !ok || uid == "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "authentication required"})
		return
	}

	user := ws.webSessionUserFromCookie(session, uid, "")
	var rowAvatar string
	if profile, ok := loadUserProfile(r.Context(), ws.store, uid); ok {
		user.Name = profile.DisplayName
		user.Preferences = profile.Preferences
		user.SCIMManaged = profile.SCIMManaged
		rowAvatar = profile.AvatarURL
	}
	user.AvatarURL = resolveLiveAvatarURL(rowAvatar, user.AvatarURL)

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", perUserPageCacheControl)
	_ = json.NewEncoder(w).Encode(user)
}

// handleAuthProviders returns which OAuth providers are enabled for web login.
// Route: GET /auth/providers
func (ws *WebServer) handleAuthProviders(w http.ResponseWriter, r *http.Request) {
	type providerInfo struct {
		ID      string `json:"id"`
		Name    string `json:"name"`
		Enabled bool   `json:"enabled"`
	}

	resp := struct {
		Providers []providerInfo `json:"providers"`
		AuthMode  string         `json:"authMode,omitempty"`
		// DevSignIn is true when this server signs browsers in from a
		// dev sign-in link (see handleDevSignIn).
		DevSignIn bool `json:"devSignIn,omitempty"`
	}{}
	resp.DevSignIn = ws.config.DevAuthToken != "" && ws.config.AuthMode != "proxy"

	// In proxy mode, no OAuth providers are active (auth is handled by the proxy).
	if ws.config.AuthMode == "proxy" {
		resp.AuthMode = "proxy"
	} else if ws.oauthService != nil {
		for _, pid := range hubclient.OAuthProviderOrder() {
			enabled := ws.oauthService.IsProviderConfiguredForClient(OAuthClientTypeWeb, pid)
			if pid == hubclient.OAuthProviderOIDC && !enabled {
				continue // Don't list OIDC if not configured
			}
			info := providerInfo{ID: pid, Enabled: enabled}
			switch pid {
			case hubclient.OAuthProviderGoogle:
				info.Name = "Google"
			case hubclient.OAuthProviderGitHub:
				info.Name = "GitHub"
			case hubclient.OAuthProviderOIDC:
				info.Name = ws.oauthService.OIDCDisplayName()
			}
			resp.Providers = append(resp.Providers, info)
		}
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

// handleAuthDebug serves the diagnostic endpoint. It is served only when
// EnableDebugEndpoints is set; otherwise it answers 404.
// Route: GET /auth/debug
func (ws *WebServer) handleAuthDebug(w http.ResponseWriter, r *http.Request) {
	if !ws.config.EnableDebugEndpoints {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}

	session, err := ws.sessionStore.Get(r, webSessionName)
	if err != nil {
		session, _ = ws.sessionStore.New(r, webSessionName)
	}

	debug := map[string]interface{}{
		"sessionIsNew":   session.IsNew,
		"hasUser":        session.Values[sessKeyUserID] != nil,
		"hasAccessToken": session.Values[sessKeyHubAccessToken] != nil,
		"config": map[string]interface{}{
			"baseURL":         ws.config.BaseURL,
			"authMode":        ws.config.AuthMode,
			"devAuthEnabled":  ws.config.DevAuthToken != "",
			"oauthConfigured": ws.oauthService != nil,
			"storeConfigured": ws.store != nil,
		},
	}

	if uid, ok := session.Values[sessKeyUserID].(string); ok {
		debug["user"] = map[string]string{
			"id":    uid,
			"email": sessionString(session, sessKeyUserEmail),
			"name":  sessionString(session, sessKeyUserName),
		}
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(debug)
}

// sessionString is a helper to safely extract a string from session values.
func sessionString(session *sessions.Session, key string) string {
	if v, ok := session.Values[key].(string); ok {
		return v
	}
	return ""
}

// webPermissionsPolicy is the Permissions-Policy on every hub response.
// untrustedContentPermissionsPolicy replaces it on user- and agent-written
// content and must deny everything this one denies.
const webPermissionsPolicy = "accelerometer=(), camera=(), geolocation=(), gyroscope=(), magnetometer=(), microphone=(), payment=(), usb=()"

// webVoicePermissionsPolicy is emitted only on authenticated, non-pre-auth
// top-level SPA shell HTML responses when hub.voice_mode is enabled
// server-side. Every directive other than microphone stays denied.
const webVoicePermissionsPolicy = "accelerometer=(), camera=(), geolocation=(), gyroscope=(), magnetometer=(), microphone=(self), payment=(), usb=()"

// securityHeadersMiddleware adds security headers to all responses. Each
// response gets its own script nonce (see web_csp.go); the SPA shell reads
// it from the request context and puts it on its inline script.
func (ws *WebServer) securityHeadersMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		nonce := newScriptNonce()
		w.Header().Set("Content-Security-Policy", webContentSecurityPolicy(nonce))
		r = r.WithContext(withScriptNonce(r.Context(), nonce))
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-XSS-Protection", "1; mode=block")
		w.Header().Set("Referrer-Policy", "strict-origin-when-cross-origin")
		w.Header().Set("Permissions-Policy", webPermissionsPolicy)
		next.ServeHTTP(w, r)
	})
}

// loggingMiddleware logs incoming requests.
func (ws *WebServer) loggingMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		wrapped := &responseWriter{ResponseWriter: w, statusCode: http.StatusOK}

		aborted := logging.ServeCatchingAbort(next, wrapped, r)

		// Every request is logged when the web component is at debug
		// level; errors and aborted responses are always logged.
		if wrapped.statusCode >= 400 || aborted || loglevel.DebugEnabled(webLogSubsystem) {
			attrs := []slog.Attr{
				slog.String("method", r.Method),
				slog.String("path", logging.RequestPath(r)),
				slog.Int("status", wrapped.statusCode),
				slog.Duration("duration", time.Since(start)),
			}
			if aborted {
				attrs = append(attrs, slog.Bool(logging.AttrAborted, true))
			}
			ws.logger().LogAttrs(r.Context(), slog.LevelInfo, "Web request", attrs...)
		}
		if aborted {
			panic(http.ErrAbortHandler)
		}
	})
}

// buildHandler constructs the full middleware chain and returns the HTTP handler.
func (ws *WebServer) buildHandler() http.Handler {
	var handler http.Handler = ws.mux

	// Keyring re-save (innermost): an authenticated page or SSR request
	// whose session was read under a non-active keyring generation gets it
	// back under the active one, only after the admin-mode and
	// suspended-user checks let it through (a successfully used session,
	// ptone/scion#1530 §3). API requests re-save in sessionToBearerMiddleware.
	handler = ws.keyringResaveMiddleware(handler)

	// Admin mode middleware (runs after session user is loaded).
	// Always applied — checks runtime MaintenanceState on each request.
	handler = ws.adminModeWebMiddleware(handler)

	// Suspended-user middleware — re-verifies the user's status against the
	// authoritative store on every protected request. Catches mid-session
	// suspensions that the cookie-based auth cannot detect. Runs after auth
	// middleware loads the user, before admin-mode and the SPA handler.
	handler = ws.suspendedUserMiddleware(handler)

	// Session auth middleware (loads session user into context, redirects to login)
	handler = ws.sessionAuthMiddleware(handler)

	// Proxy auth middleware (auto-creates session from IAP assertions in proxy mode)
	handler = ws.proxyAuthMiddleware(handler)

	// Dev-auth middleware (loads an existing dev session; sessions come
	// only from a sign-in link, see handleDevSignIn)
	handler = ws.devAuthMiddleware(handler)

	// Behind an authenticating front proxy (AuthMode == "proxy"), apply the
	// same state-changing request checks to web sign-in/sign-out endpoints
	// (/auth/* and /api/v1/auth/test-login) before authentication. No-op in
	// other auth modes.
	handler = ws.proxyModeWriteGuard(handler)

	// Refuse new requests once shutdown has begun (ptone/scion#5054); the
	// health endpoints stay reachable, and requests for the mounted hub API
	// are left to the hub handler's own refusal.
	handler = ws.shutdownMark.refuseDuringShutdown(handler, ws.isMountedHubRequest)

	// Security headers
	handler = ws.securityHeadersMiddleware(handler)

	// Request logging. A request the mounted hub handler's own
	// request logger has logged gets no second, web line (ptone/scion#7367);
	// a request the web chain answers itself is still logged here. A
	// request the content host guard below refuses never reaches this
	// logger: the guard logs that refusal itself (logContentHostRefused).
	if ws.requestLogger != nil {
		handler = logging.RequestLogMiddleware(ws.requestLogger, "web", nil, ws.config.SlowRequestThreshold, logging.DeferToNestedRequestLog())(handler)
	} else {
		handler = ws.loggingMiddleware(handler)
	}

	// Outermost: the mounted hub's host-role guard, so a request on a
	// configured non-IAP role host (content host, public ingress) reaches
	// neither the web app nor the session bridge unless admitted by that
	// role, and never with a credential. It comes from SetHostRoleGuard, or
	// else from the access settings provider when that is the hub
	// (hostRoleGuardSource), so a combined server that wires the hub as its
	// provider cannot leave it out.
	if guard := ws.hostRoleGuardFor(); guard != nil {
		handler = guard(handler)
	}

	return handler
}

// errHostRoleGuardMissing refuses to start a web server that mounts the
// hub API without the hub's host-role guard.
var errHostRoleGuardMissing = errors.New("web server: the hub API is mounted but no host-role guard is set (set the hub as the access settings provider, or SetHostRoleGuard)")

// errContentHostGuardMissing is an alias for errHostRoleGuardMissing retained
// for existing content-host tests.
//
//nolint:unused // Referenced by pkg/hub/content_host_test.go (unmodified on Commit 1).
var errContentHostGuardMissing = errHostRoleGuardMissing

// hostRoleGuardSource is implemented by the hub Server: its host-role guard.
type hostRoleGuardSource interface {
	HostRoleGuard(http.Handler) http.Handler
}

// hostRoleGuardFor returns the guard buildHandler applies outermost: the
// one SetHostRoleGuard set, else the access settings provider's when it
// is a hostRoleGuardSource (the hub), else nil.
func (ws *WebServer) hostRoleGuardFor() func(http.Handler) http.Handler {
	if ws.hostRoleGuard != nil {
		return ws.hostRoleGuard
	}
	if src, ok := ws.accessSettings.(hostRoleGuardSource); ok {
		return src.HostRoleGuard
	}
	return nil
}

// SetHostRoleGuard sets the middleware buildHandler applies outermost,
// overriding the access settings provider's (hostRoleGuardFor). Call it
// before Start.
func (ws *WebServer) SetHostRoleGuard(guard func(http.Handler) http.Handler) {
	ws.hostRoleGuard = guard
}

// SetContentHostGuard is an alias for SetHostRoleGuard retained for callers
// and existing content-host tests.
func (ws *WebServer) SetContentHostGuard(guard func(http.Handler) http.Handler) {
	ws.SetHostRoleGuard(guard)
}

// Start starts the web frontend HTTP server.
// The server uses h2c (HTTP/2 cleartext) so browsers can multiplex all
// requests over a single TCP connection without TLS. This prevents the
// HTTP/1.1 six-connection-per-origin limit from blocking requests behind
// long-lived SSE streams. When deployed behind a TLS-terminating reverse
// proxy (e.g. Caddy), the proxy negotiates HTTP/2 with the browser natively.
func (ws *WebServer) Start(ctx context.Context) error {
	// A mounted hub API is served only behind the hub's host-role guard
	// (hostRoleGuardFor): fail closed rather than serve the web app and
	// the session bridge unguarded.
	if ws.hubHandler != nil && ws.hostRoleGuardFor() == nil {
		return errHostRoleGuardMissing
	}
	handler := ws.buildHandler()

	// Wrap the handler with h2c to support HTTP/2 cleartext upgrades.
	h2s := &http2.Server{}
	//nolint:staticcheck // h2c remains intentional for cleartext local deployments.
	h2cHandler := h2c.NewHandler(handler, h2s)

	ws.httpServer = &http.Server{
		Addr:         fmt.Sprintf("%s:%d", ws.config.Host, ws.config.Port),
		Handler:      h2cHandler,
		ReadTimeout:  30 * time.Second,
		WriteTimeout: 60 * time.Second,
	}

	ws.logger().Info("Web frontend server starting", "host", ws.config.Host, "port", ws.config.Port, "h2c", true)

	// Bind first, so the on-listening hook (SetOnListening) runs only once
	// the port is ours; then serve.
	ln, err := listenThenNotify(ws.httpServer.Addr, ws.onListening)
	if err != nil {
		return err
	}
	errCh := make(chan error, 1)
	go func() {
		if err := ws.httpServer.Serve(ln); err != nil && err != http.ErrServerClosed {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
		sctx, cancel := ws.shutdownHooks.shutdownContext()
		defer cancel()
		return ws.Shutdown(sctx)
	}
}

// Shutdown gracefully shuts down the web server and any mounted Hub
// resources. The order (ptone/scion#5054) is: mark shutting down (a no-op
// if cmd already did it), wait for the co-located broker
// (ShutdownHooks.BeforeHTTPDrain), close the listener and drain HTTP
// (bounded by ctx and 30s), then the mounted hub's background teardown
// (control channels, broker auth, event publisher), so the listener no
// longer accepts requests while the hub tears down. The hub's audit
// writer is closed later by cmd, after every server has drained.
func (ws *WebServer) Shutdown(ctx context.Context) error {
	if ws.httpServer == nil {
		return nil
	}

	ws.logger().Info("Web frontend server shutting down...")
	ws.BeginShutdown()

	ws.shutdownHooks.beforeHTTPDrain(ctx)
	dctx, cancelDrain := ws.shutdownHooks.httpDrainContext(ctx)
	err := drainHTTPServer(dctx, ws.httpServer)
	cancelDrain()

	// Clean up mounted Hub resources (control channels, broker auth, event publisher)
	if ws.hubShutdown != nil {
		if herr := ws.hubShutdown(ctx); herr != nil {
			ws.logger().Error("Failed to clean up Hub resources during web server shutdown", "error", herr)
		}
	}

	return err
}

// Handler returns the HTTP handler for testing without starting a listener.
func (ws *WebServer) Handler() http.Handler {
	return ws.buildHandler()
}
