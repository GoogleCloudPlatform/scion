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
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	mathrand "math/rand"
	"net"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"golang.org/x/sync/singleflight"

	"github.com/GoogleCloudPlatform/scion/pkg/adofetch"
	"github.com/GoogleCloudPlatform/scion/pkg/agent"
	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/agentkeys"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/artifacts"
	"github.com/GoogleCloudPlatform/scion/pkg/bitbucketfetch"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/registry"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/config/opsettings"
	"github.com/GoogleCloudPlatform/scion/pkg/cronzone"
	"github.com/GoogleCloudPlatform/scion/pkg/cspreport"
	"github.com/GoogleCloudPlatform/scion/pkg/desktop/budget"
	"github.com/GoogleCloudPlatform/scion/pkg/durablequeue"
	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/eventbus"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/githubfetch"
	"github.com/GoogleCloudPlatform/scion/pkg/gitlabfetch"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/analyticsexport"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/apiratelimit"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/appbinding"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/artifactapps"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/artifacthtml"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/artifactpacks"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/authrefresh"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/avatars"
	hubbranding "github.com/GoogleCloudPlatform/scion/pkg/hub/branding"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/brokerbudget"
	hubdelegate "github.com/GoogleCloudPlatform/scion/pkg/hub/delegate"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/desktops"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/eventfeed"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/gcp"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/githubapp"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/hubfire"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/imagecheck"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/keymaterial"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/portview"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/sessionstall"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/jiraapp"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/logqueryhttp"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/maintenance"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/mcpoauth"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/messagepolicypresets"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/multiidentity"
	hubpresence "github.com/GoogleCloudPlatform/scion/pkg/hub/presence"
	hubpricing "github.com/GoogleCloudPlatform/scion/pkg/hub/pricing"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/retention"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/scheduler"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/scimserver"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/tablesweep"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trajectoryrepair"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/usagequota"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/versionskew"
	hubvoice "github.com/GoogleCloudPlatform/scion/pkg/hub/voice"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/webchat"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/workspacemigrate"
	"github.com/GoogleCloudPlatform/scion/pkg/keyring"
	"github.com/GoogleCloudPlatform/scion/pkg/lifecyclehooks"
	"github.com/GoogleCloudPlatform/scion/pkg/mcpauth"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/observability/dbmetrics"
	"github.com/GoogleCloudPlatform/scion/pkg/observability/dispatchmetrics"
	"github.com/GoogleCloudPlatform/scion/pkg/observability/hubexport"
	"github.com/GoogleCloudPlatform/scion/pkg/observability/reapermetrics"
	"github.com/GoogleCloudPlatform/scion/pkg/observability/ssemetrics"
	"github.com/GoogleCloudPlatform/scion/pkg/observability/txdiag"
	"github.com/GoogleCloudPlatform/scion/pkg/ruleengine"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/firewallpolicy"
	"github.com/GoogleCloudPlatform/scion/pkg/scmfetch"
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	systemoneprovider "github.com/GoogleCloudPlatform/scion/pkg/systemone/provider"
	systemoneruntime "github.com/GoogleCloudPlatform/scion/pkg/systemone/runtime"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetryemit"
	"github.com/GoogleCloudPlatform/scion/pkg/transfer"
	"github.com/GoogleCloudPlatform/scion/pkg/triggerrule"
	"github.com/GoogleCloudPlatform/scion/pkg/util"
	"github.com/GoogleCloudPlatform/scion/pkg/util/asyncwrite"
	"github.com/GoogleCloudPlatform/scion/pkg/util/logging"
	"github.com/GoogleCloudPlatform/scion/resources"
	"github.com/google/uuid"
)

const (
	// SecretKeyAgentSigningKey is the secret key for the agent token signing key.
	SecretKeyAgentSigningKey = "agent_signing_key"
	// SecretKeyUserSigningKey is the secret key for the user token signing key.
	SecretKeyUserSigningKey = "user_signing_key"
)

// ServerConfig holds configuration for the Hub API server.
type ServerConfig struct {
	// Port is the HTTP port to listen on.
	Port int
	// StartupServerSettings is the server settings block as start-up
	// resolved it, after the workstation defaults and the command-line flags
	// (config.ConvertGlobalToV1ServerConfig of the final config). The
	// server-config GET compares environment values with it, for the keys
	// start-up overrides (startupOverriddenServerKeys), to report whether an
	// environment value is in effect. It is never returned by any API. Nil
	// when the caller does not set it; env_values then keeps the loader's
	// precedence for those keys.
	StartupServerSettings *config.V1ServerConfig
	// NodeImageRegistry is this hub process's SCION_IMAGE_REGISTRY
	// (config.ImageRegistryFromEnv, read once at startup): the node env
	// layer of hub-scope image_registry reads (setup status, image pull,
	// harness image status, maintenance builds). It never applies to a
	// dispatch, which uses the target broker's reported value
	// (ptone/scion#3916).
	NodeImageRegistry string
	// NodeImageTag is this hub process's SCION_IMAGE_TAG
	// (config.ImageTagFromEnv, read once at startup): the env layer of
	// image_tag, which beats every setting for hub-scope reads and for
	// every dispatch (ptone/scion#6625). A broker's environment is never a
	// layer.
	NodeImageTag string
	// ImageDigestsFile is the path to the deploy-time image digest pinning
	// manifest (SCION_IMAGE_DIGESTS_FILE or server.hub.image_digests_file;
	// ptone/scion#6858 Phase 4). Validated and loaded at Hub startup into
	// ImageDigestManifest.
	ImageDigestsFile string
	// ImageDigestManifest is the validated deploy-time image digest manifest
	// loaded from ImageDigestsFile (or supplied directly in tests). Applied
	// during dispatch only when hub.image_digest_pinning is enabled.
	ImageDigestManifest *versionskew.DigestManifest
	// Host is the address to bind to (e.g., "0.0.0.0" or "127.0.0.1").
	Host string
	// VoiceConfig optionally overrides operator Voice Mode provider config
	// (when nil, resolved from operator environment variables; fails closed
	// when unconfigured).
	VoiceConfig *hubvoice.Config
	// VoiceCatalog optionally overrides the Hub-wide preset VoiceCatalog
	// (primarily for offline tests injecting a stub CatalogFetcher).
	VoiceCatalog *hubvoice.VoiceCatalog
	// ReadTimeout is the maximum duration for reading the entire request.
	ReadTimeout time.Duration
	// WriteTimeout is the maximum duration before timing out writes.
	WriteTimeout time.Duration
	// CORS settings
	CORSEnabled        bool
	CORSAllowedOrigins []string
	CORSAllowedMethods []string
	CORSAllowedHeaders []string
	CORSMaxAge         int
	// DevAuthToken is the development authentication token.
	// If non-empty, development auth middleware is enabled.
	DevAuthToken string
	// DesktopBrokerAdapter optionally injects a BrokerAdapter for Project
	// Desktops. When nil, the server uses a fail-closed LocalBrokerAdapter
	// that rejects unregistered brokers.
	DesktopBrokerAdapter desktops.BrokerAdapter
	// OnDesktopMemberRevoke optionally intercepts post-commit desktop
	// membership-loss notifications (for deterministic barrier/replay tests).
	// Production leaves it nil so notifications deliver synchronously.
	OnDesktopMemberRevoke func(ctx context.Context, projectID, userID string, cutoff time.Time, deliver func())
	// AgentTokenConfig holds configuration for agent JWT tokens.
	// If SigningKey is empty, a random key is generated.
	AgentTokenConfig AgentTokenConfig
	// UserTokenConfig holds configuration for user JWT tokens.
	// If SigningKey is empty, a random key is generated.
	UserTokenConfig UserTokenConfig
	// SharedSigningSecret is the deployment-wide secret (the same value every
	// replica receives via --session-secret / SESSION_SECRET) from which the
	// agent and user JWT signing keys are derived deterministically. When set,
	// every replica derives identical signing keys regardless of its
	// host-derived HubID, so a JWT minted by one replica validates on any
	// other replica behind the load balancer. When empty, signing keys fall
	// back to per-hub storage in the secret backend / store.
	SharedSigningSecret string
	// RequireStableSigningKey makes hub startup fail rather than silently
	// generate a brand-new signing key when no existing key can be resolved.
	// Generating a new key invalidates every token previously issued by this
	// hub — agents get crypto verification errors and cannot self-refresh. After
	// a restart that changed the hub identity (e.g. a new pod hostname -> new
	// HubID) without a SharedSigningSecret, that silently orphans every live
	// agent. Enabling this turns that silent outage into a loud fail-fast.
	// Operators enabling it must provide a SharedSigningSecret or pre-provision
	// the signing keys; otherwise first boot will (correctly) refuse to start.
	RequireStableSigningKey bool
	// Keyring is the server keyring loaded from server.keyring_file
	// (ptone/scion#1530), or nil without one (legacy single-secret mode). In
	// this release the web session cookies, the agent and user JWTs and the
	// signed capabilities (skill file download URLs, artifact views, list
	// cursors and attachment deliveries) use its signing ring; every other
	// purpose uses SharedSigningSecret, which must then be the keyring's
	// "legacy" signing entry. Explicit
	// AgentTokenConfig/UserTokenConfig signing keys are refused with it.
	// When the active signing generation reaches its sign_until, /readyz
	// reports not ready and no JWT is issued.
	Keyring *keyring.Keyring
	// KeyringConfigured reports that server.keyring_file is set for this
	// hub. Keyring must then be a usable file keyring: anything else
	// refuses New before any signing key is read, so missing managed
	// material never selects legacy signing-key resolution.
	KeyringConfigured bool
	// KeyringNow is the clock for keyring deadlines (nil: time.Now). A seam
	// for tests; production leaves it nil.
	KeyringNow func() time.Time
	// ValueCipher is the server's one shared encryption object
	// (ptone/scion#1530 §5), the same pointer the local secret backend
	// holds: it encrypts and decrypts every locally stored Hub ciphertext
	// (signing-key backups, OIDC key and keyset, conduit grant ring). Nil
	// builds it from Keyring (a keyring file) or else from
	// SharedSigningSecret (legacy mode; an empty secret disables
	// encryption, as before). With a keyring file it must wrap that file's
	// encryption ring.
	ValueCipher *secret.ValueCipher

	// ConduitTCPAllowedPorts is the operator allow-list of agent-local
	// loopback ports a Conduit tcp stream grant may target in addition to
	// the agent's exposed ports. The reserved ports (9810, 18380, 18381) are
	// always refused. Only used behind the hub.conduit experiment.
	ConduitTCPAllowedPorts []int
	// ConduitPolicy is server.hub.conduit.disable_ssh, deny_ports and
	// disable_ssh_socket_forwarding, also sent to agents.
	ConduitPolicy conduit.Policy
	// ConduitGrantKeyActivation is how long a rotated-in Conduit grant key
	// is published before it signs (default 15m). It must be at least the
	// maximum interval at which grant targets refresh their key set
	// (Welcome and token refresh); otherwise a target that has not yet
	// learned the new key refuses its grants. It must also be at least the
	// hub's ring refresh interval (1m). Only used behind the hub.conduit
	// experiment.
	ConduitGrantKeyActivation time.Duration
	// ConduitAuthzRecheckInterval is the period of the re-check sweep of
	// open user streams (conduit.authz_recheck_interval; 0 = 60s). Only
	// used behind the hub.conduit experiment.
	ConduitAuthzRecheckInterval time.Duration
	// ConduitUserStreamAuthzMax is the authorization interval of
	// user-originated streams (conduit.stream_authz_max.user; 0 = 8h,
	// negative disables the deadline, for tests): when a stream reaches
	// it, the hub re-checks the user and renews or closes the stream.
	// Only used behind the hub.conduit experiment.
	ConduitUserStreamAuthzMax time.Duration
	// ConduitProxySessionMaxAge bounds how long a user conduit session
	// admitted through trusted-proxy authentication may open new tunnels
	// (conduit.proxy_session_max_age; 0 = 1h).
	ConduitProxySessionMaxAge time.Duration
	// ConduitTargetStreamDeadlines is server.hub.conduit.target_stream_deadlines
	// ("off", "enforce"; "" = off): published to targets with the grant
	// keys, and with "enforce" a user stream to a renewal-capable target is
	// opened only on a route this node can renew (design §3.5). Only used
	// behind the hub.conduit experiment.
	ConduitTargetStreamDeadlines string
	// ConduitEarlyResolveGuardForTest, when true (tests only), arms the
	// early-resolve guard from the start of New so any hub.conduit resolution
	// before SetConduitDeploymentDefault panics.
	ConduitEarlyResolveGuardForTest bool
	// PortProxyResponseHeaderTimeout bounds the wait for an agent port's
	// response headers on the conduit port proxy, the WebSocket handshake
	// included (server.hub.port_proxy.response_header_timeout; 0 = 60s).
	// The range (5s to 10m) is enforced at startup by config validation.
	// On timeout the proxy answers 504.
	PortProxyResponseHeaderTimeout time.Duration
	// PortViewTTL is the lifetime of a page view link minted when a user
	// opens an exposed port from the hub (server.hub.port_proxy.view_ttl,
	// experiment hub.port_view; 0 = 2h). The range (15m to 24h) is
	// enforced at startup by config validation.
	PortViewTTL time.Duration
	// AuthMode is the configured human auth mode (server.auth.mode). "proxy"
	// is the only value the code checks: the auth handlers then list no
	// OAuth providers and treat logout as a no-op. Any other value,
	// including "" (the default), "oauth" and "dev", leaves the hub handling
	// authentication itself. Dev auth is enabled separately (--dev-auth).
	AuthMode string
	// ProxyAuthenticator is the configured proxy authenticator (when AuthMode == "proxy").
	ProxyAuth ProxyAuthenticator
	// ProxyDriverPrincipals is auth.proxy.driverPrincipals (ptone/scion#4240,
	// phase WS2): the exact emails of the browser drivers that may carry
	// test identity web sessions through the proxy. A verified proxy
	// assertion for one of them never provisions or authenticates a user
	// (403). New validates the list (config.ValidateProxyDriverConfig): a
	// non-empty list when AuthMode is not "proxy" refuses startup. An empty
	// list in proxy mode leaves test identity web sessions unavailable.
	// Startup config only; never API-writable.
	ProxyDriverPrincipals []string
	// TrustedProxies is a list of trusted proxy IPs/CIDRs for client-IP
	// extraction only (rate limits, audit). Never used for authentication.
	TrustedProxies []string
	// TransportTrustedProxies is server.trusted_proxies: the IPs/CIDRs of
	// the TLS-terminating proxies whose X-Forwarded-Proto the hub-broker
	// transport policy trusts (config.ConfidentialArrival). New resolves it
	// with TransportTrustedProxiesSet (config.TransportTrustedProxies): when
	// the setting is not set, a proxy on this host (loopback) is trusted;
	// set to an empty list, a forwarded protocol is never trusted. The server
	// command validates it at startup (config.ParseTrustedProxies); New
	// drops an invalid list (logged), which only narrows what is accepted.
	// Startup config only; never API-writable.
	TransportTrustedProxies []string
	// TransportTrustedProxiesSet reports whether server.trusted_proxies is
	// set in any source, even as an empty list
	// (config.GlobalConfig.TrustedProxiesSet).
	TransportTrustedProxiesSet bool
	// Debug enables verbose debug logging.
	Debug bool
	// OAuthConfig holds OAuth provider credentials for CLI authentication.
	OAuthConfig OAuthConfig
	// AuthorizedDomains is a list of email domains allowed to authenticate.
	// If empty, all domains are allowed.
	AuthorizedDomains []string
	// AdminEmails is a list of email addresses that should be auto-promoted to admin role.
	// Useful for bootstrapping the first admin user.
	AdminEmails []string
	// DeferAdminReconciliation skips reconcileSuperAdminBindings inside New so
	// the caller can run ReconcileStartupAdminBindings after operational
	// settings (including DB rows and SCION_SEED_* values) have been applied.
	// Defaults to false so direct hub.New callers and unit tests keep
	// reconciling immediately.
	DeferAdminReconciliation bool
	// UserAccessMode controls how user access is evaluated at login time.
	// Values: "open" (default), "domain_restricted", "invite_only".
	UserAccessMode string
	// DefaultUserRole is the role assigned to new users who are not in the
	// admin_emails list. Values: "member" (default), "viewer".
	DefaultUserRole string
	// AgentRunScope is server.auth.agent_run_scope (ParseAgentRunScope);
	// the zero value is off.
	AgentRunScope AgentRunScope
	// InitFirewall holds the hub's operator-authoritative egress firewall
	// policy (server.hub.init_firewall), sealed onto every create, start, and
	// restart dispatch and unioned with the broker's own policy.
	InitFirewall firewallpolicy.Policy
	// BrokerAuthConfig holds configuration for Runtime Broker HMAC authentication.
	BrokerAuthConfig BrokerAuthConfig
	// HubEndpoint is the operator endpoint URL for this Hub: resolved at
	// startup from the environment, startup flags and settings.yaml, never
	// from the settings database.
	HubEndpoint string
	// HubEndpoints, when set, holds the operator and public endpoints the
	// caller resolved at startup (ResolveHubEndpoints), including a
	// server.hub.public_url saved in the settings database. When nil, both
	// are HubEndpoint. hubEndpointUses decides which one each use gets.
	HubEndpoints *HubEndpoints
	// AgentEndpoint optionally overrides HubEndpoint for the sole purpose of
	// the SCION_HUB_ENDPOINT value injected into dispatched agents (see
	// HTTPAgentDispatcher.SetAgentEndpoint). Every other use of HubEndpoint
	// (invite links, chat-bridge links, the OIDC issuer default, the
	// cloudrun_invoker audience default, broker join responses) is
	// unaffected. Empty means agents receive HubEndpoint.
	AgentEndpoint string
	// InternalURL is server.hub.internal_url: when set, the hub_url handed
	// to broker plugins for Hub API calls (see Server.PluginHubURLs). It is
	// not a public endpoint and is not in hubEndpointUses. Empty means
	// plugins receive the public endpoint as hub_url.
	InternalURL string
	// AllowedImportSources is server.hub.allowed_import_sources, normalized
	// (config.NormalizeAllowedImportSources): the sources beyond
	// https://github.com that template and harness-config imports may fetch
	// on a hosted Hub.
	AllowedImportSources []string
	// AllowedCloneHosts is server.hub.allowed_clone_hosts, normalized
	// (config.NormalizeAllowedCloneHosts): optional allow-list of Git hosts
	// (and optionally owner prefixes) the Hub may clone from at project create.
	// Empty preserves default behaviour (all https, ssh, and git hosts allowed).
	AllowedCloneHosts []string
	// ImportFetchMaxConcurrent caps concurrent remote import fetches hub-wide
	// (server.hub.import_fetch_max_concurrent). Zero or negative uses
	// DefaultImportFetchMaxConcurrent; values above MaxImportFetchMaxConcurrent
	// are clamped to MaxImportFetchMaxConcurrent.
	ImportFetchMaxConcurrent int
	// SlowRequestThreshold is the duration after which an HTTP request is
	// logged as slow. Zero uses logging.DefaultSlowRequestThreshold.
	SlowRequestThreshold time.Duration
	// SSEMaxConnectionAge is the effective maximum lifetime of a Hub SSE
	// stream (after config.EffectiveSSEMaxAge clamping) before per-stream
	// +/-20% jitter. Zero uses config.SSEDefaultMaxConnectionAge.
	SSEMaxConnectionAge time.Duration
	// SSEMaxAgeJitter overrides the random uniform [0,1) source used to jitter
	// per-stream SSE lifetimes (for tests). Nil uses math/rand/v2.Float64.
	SSEMaxAgeJitter func() float64
	// StalledThreshold is how long an agent can go without activity events
	// before being marked as stalled (default: 5 minutes). Only applies to
	// agents with a recent heartbeat (not already offline).
	StalledThreshold time.Duration
	// StartClaim holds the start-claim timing settings from the settings
	// file (zero fields use defaults; out-of-range values are replaced by
	// defaults with a warning). Hot-reloaded through ApplySnapshot.
	StartClaim StartClaimSettings
	// MoveBundle holds Hub-configured bounds and timeouts for cross-broker
	// bundle moves (server.reincarnate.move_bundle, design §3.7). Zero fields
	// fall back to the design §3.7 defaults.
	MoveBundle config.MoveBundleConfig
	// MissingAgentGrace is how long a running agent must be continuously
	// absent from its runtime broker's complete heartbeat inventory before
	// the Hub marks it phase=error with exit reason container_missing (an
	// existing preempted or evicted exit reason is kept) (default: 3 minutes,
	// minimum: 1 minute; lower values use the default).
	MissingAgentGrace time.Duration
	// MessageReadyHold bounds how long a message held awaiting agent harness
	// readiness (hold_kind=ready) waits before expiring to failed.
	// Default: 5 minutes (ptone/scion#10319).
	MessageReadyHold time.Duration
	// MessageSuspendedHold bounds how long a message queued for a suspended
	// agent (hold_kind=suspended) waits before expiring to failed.
	// Default: 24 hours, max: 48 hours (ptone/scion#8363).
	MessageSuspendedHold time.Duration
	// AutoSuspendStalled controls whether stalled agents are automatically
	// suspended (container stopped, phase set to "suspended"). Default: false.
	AutoSuspendStalled bool
	// AutoSuspendIdle controls whether running agents holding a
	// suspend-eligible activity (idle, completed, harness_error) are
	// automatically suspended after IdleSuspendAfter. Default: false.
	AutoSuspendIdle bool
	// IdleSuspendAfter is how long an agent must hold a suspend-eligible
	// activity before idle auto-suspend applies (default: 15 minutes,
	// minimum: 5 minutes; lower values use the default).
	IdleSuspendAfter time.Duration
	// BackgroundLivenessCapLocal caps how long a low-CPU post-startup
	// background process keeps a local-runtime agent (docker, podman,
	// container) from auto-suspending after its last activity/CPU work.
	// Nil means store.DefaultBackgroundLivenessCapLocal (2h); 0 disables.
	BackgroundLivenessCapLocal *time.Duration
	// BackgroundLivenessCapReserved caps how long a low-CPU post-startup
	// background process keeps a reserving-runtime agent (kubernetes,
	// cloudrun, substrate) from auto-suspending after its last activity/CPU
	// work. Nil means store.DefaultBackgroundLivenessCapReserved (30m);
	// 0 disables.
	BackgroundLivenessCapReserved *time.Duration
	// SoftDeleteRetention is how long soft-deleted agents are retained before purging.
	// Zero means soft-delete is disabled (hard-delete immediately).
	SoftDeleteRetention time.Duration
	// SoftDeleteRetainFiles controls whether workspace files are preserved during soft-delete.
	SoftDeleteRetainFiles bool
	// ChatSearchTimeout bounds one GET /api/v1/chat/search (server config
	// hub.chat.search.timeout). Zero means DefaultChatSearchTimeout.
	ChatSearchTimeout time.Duration
	// ChatSearchMaxConcurrent caps the chat searches running hub-wide at once
	// (server config hub.chat.search.max_concurrent). Zero means
	// DefaultChatSearchMaxConcurrent. On Postgres the effective cap is
	// clamped to a quarter of DatabaseMaxOpenConns (EffectiveChatSearchCap).
	ChatSearchMaxConcurrent int
	// Uploads holds the web upload limits (server config
	// hub.uploads): per-file maximums. Zero fields mean the defaults.
	Uploads config.HubUploadsConfig
	// APIRateLimits holds Hub-wide and default per-project HTTP API rate
	// limits (server.hub.api_rate_limits, ptone/scion#302).
	APIRateLimits config.HubAPIRateLimitsConfig
	// ProjectBundles holds Hub-configurable size, count, and timeout limits
	// for project template bundle export and import. Zero fields use defaults.
	ProjectBundles config.HubProjectBundlesConfig
	// DatabaseMaxOpenConns is the hub's main pool size (server config
	// database.max_open_conns after the driver defaults). It bounds the
	// Postgres chat search cap. Zero means unknown (read as the default pool).
	DatabaseMaxOpenConns int
	// PerfTrace turns on per-request performance tracing
	// (server.hub.perf_trace): phase timings, authorization store-call and
	// decision-audit counts, and DB pool waits, logged per request and
	// returned in X-Scion-Perf-* headers to admin requests that opt in. Off by
	// default; observe only. See perftrace.go.
	PerfTrace bool
	// CSPReportRawSamples (server.hub.csp_report_raw_samples) adds each
	// browser policy report's sample to its csp_violation log record. Off
	// by default: a sample can hold the start of page content, such as a
	// chat message. For a short diagnosis only; startup only.
	CSPReportRawSamples bool
	// MembershipSweepReportOnly (server.hub.membership_sweep_report_only)
	// puts the membership-standing sweep in report-only mode: it logs and
	// audits each agent it would hold (mutation type
	// agent_hold_would_set) and places no hold, revokes no credential and
	// dispatches no stop. Off by default: the sweep enforces. Event-driven
	// membership loss checks still enforce. See membership_loss.go.
	MembershipSweepReportOnly bool
	// LaunchTimeout is the whole-launch budget for an opted-in launch
	// (design §3.10). Default 5 minutes. Below minLaunchTimeout the broker's
	// fixed 20s abort margin (§3.10) would leave no time for a launch to
	// actually run, so New() rejects it and falls back to the default.
	LaunchTimeout time.Duration
	// LaunchKeepaliveSeconds is the broker keepalive interval, in seconds
	// (design §3.7). It is sent to the broker as launchKeepaliveSeconds in
	// each asynchronous create request, and sets the reaper's staleness
	// window (8x this value). Default 15.
	LaunchKeepaliveSeconds int
	// AdminMode restricts access to admin users only (maintenance mode).
	AdminMode bool
	// MaintenanceMessage is the custom message shown during admin mode.
	MaintenanceMessage string
	// TelemetryDefault is the default telemetry enabled state for new agents.
	// Exposed via GET /api/v1/settings/public so the web UI can pre-populate the checkbox.
	TelemetryDefault *bool
	// TelemetryEnforced makes telemetry mandatory for every agent this hub
	// dispatches when experiment agent_policy.telemetry_enforcement is on.
	// Read through Server.telemetryEnforced().
	TelemetryEnforced bool
	// TrajectoryAllowProjectOptOut controls whether projects may lower
	// telemetry.trajectory.capture below "full" when experiment
	// tokenomics.trajectory_capture is on. Nil (unset) defaults to true.
	// Read through Server.trajectoryAllowProjectOptOut().
	TrajectoryAllowProjectOptOut *bool
	// AnalyticsExport holds DB-backed operational settings for the Hub
	// analytics exporter (telemetry.analytics_export.*). Nil uses compiled defaults.
	AnalyticsExport *opsettings.TelemetryAnalyticsExportSettings
	// AutoExposePortsDefault is the default auto-expose-ports enabled state for new agents.
	// Exposed via GET /api/v1/settings/public so the web UI can pre-populate the checkbox.
	AutoExposePortsDefault *bool
	// EnforceBrokerQuotas controls whether the per-broker agent quota cap
	// (max_agents_per_broker) is enforced on create. nil means unset — the
	// fail-safe default (enforced) applies. See brokerQuotasEnforced.
	EnforceBrokerQuotas *bool
	// AgentSecretsUserScopeOnly controls whether agents are restricted to
	// writing user (profile) scope secrets only. nil means unset — the
	// permissive default (agents may write project scope) applies. See
	// agentSecretsUserScopeOnly.
	AgentSecretsUserScopeOnly *bool
	// BrokerPolicyAdminManagedOnly controls whether Runtime Broker
	// registration, attachment, placement, and agent starts are restricted to
	// admin-managed brokers (gated by experiment hub.admin_managed_brokers;
	// ptone/scion#7829). nil means unset (default false). See
	// adminManagedBrokersOnly.
	BrokerPolicyAdminManagedOnly *bool
	// DefaultScratchpad controls whether new projects automatically get a
	// "scratchpad" shared directory. When nil, the compiled default (true) applies.
	DefaultScratchpad *bool
	// TelemetryConfig is the full hub-level telemetry config from settings.yaml.
	// Used to populate default telemetry config on new agents when no per-agent
	// or template-level telemetry config is set.
	TelemetryConfig *api.TelemetryConfig
	// Branding is the Hub-wide UI branding config from settings.yaml (server.hub.branding).
	Branding *config.BrandingConfig
	// AgentDefaults holds the hub operational agent_defaults section
	// (Layer-1 settings, koanf keys default_template, default_harness_config,
	// default_max_turns, default_max_model_calls, default_max_duration,
	// default_resources).
	//
	// Written only by ApplySnapshot, under s.mu. Read only through
	// s.hubAgentDefaults(), which also takes s.mu — never read this field
	// directly from a request path (see operational_settings.go, the
	// propagation goroutine writes it concurrently with request handling).
	//
	// In file mode this stays at its zero value: BuildLayer1SnapshotFromFile
	// deliberately leaves the agent-defaults fields empty because a co-located
	// broker reads the same settings.yaml and applies them itself at the
	// BOTTOM of its own chain. Populating them hub-side as well would promote
	// them to the hub tier and silently outrank broker profile resources and
	// template limits. See the design's §3.2.4 and alternative A7.
	AgentDefaults opsettings.AgentDefaultsSettings
	// MaxSubscriptionsPerUser is the maximum number of notification subscriptions
	// allowed per subscriber. Zero means unlimited (default).
	MaxSubscriptionsPerUser int
	// GitHubAppConfig holds the GitHub App configuration for agent git authentication.
	GitHubAppConfig GitHubAppServerConfig
	// JiraConfig holds the Jira Cloud site configuration.
	JiraConfig JiraServerConfig
	// SCIMConfig holds the SCIM 2.0 provisioning configuration.
	SCIMConfig SCIMServerConfig
	// HubID is the unique hub instance ID used for secret namespacing.
	// If empty, secrets are looked up/stored with an empty scope ID.
	HubID string
	// HubIDPinned is true when HubID was configured explicitly
	// (server.hub.hub_id or SCION_SERVER_HUB_HUBID) rather than derived from
	// the hostname, the persisted ~/.scion/hub-id file or K_SERVICE. Every
	// replica of one logical hub must share one pinned id. Every --test-mode
	// level but off requires it (ValidateTestModeConfig).
	HubIDPinned bool
	// HubIDSource is where HubID came from (lifecycleevents.HubIDSource*:
	// pinned, persisted_file, hostname, k_service). The lifecycle observer
	// runs only on a stable ID (lifecycle_events.go).
	HubIDSource string
	// HubName names this hub in HA deployments: a lowercase DNS label
	// (config.HubNamePattern) used in log labels, telemetry and secret labels.
	HubName string
	// MonitoringDashboardURL is the optional external monitoring dashboard
	// link shown on the Health page. It is applied live from the endpoints
	// settings section (ApplySnapshot); read it through
	// monitoringDashboardURL, not directly.
	MonitoringDashboardURL string
	// ContentURL is server.hub.content_url, the hub's content host, as
	// configured at startup (settings.yaml or the environment). The value in
	// effect is applied live from the endpoints settings section
	// (ApplySnapshot); read it through HubEndpoints().Content, not directly.
	ContentURL string
	// ContentURLAllowSameSite is server.hub.content_url_allow_same_site as
	// configured at startup: the override that lets ContentURL be on the
	// hub's registrable domain. Applied live like ContentURL; read it
	// through contentURLAllowSameSiteLiveValue.
	ContentURLAllowSameSite bool
	// PublicIngress is server.hub.public_ingress (ptone/scion#11037):
	// operator-only startup configuration for the public_ingress role of the
	// shared host-role guard on :8080. Active only when the hub.public_ingress
	// experiment is enabled and URL is set.
	PublicIngress config.PublicIngressConfig
	// DisableLegacyStorageFallback disables the legacy un-namespaced storage
	// path fallback. When true, only hub-scoped paths are checked.
	DisableLegacyStorageFallback bool
	// TemplateBlobGCGrace is how long an unreferenced template blob or
	// staged upload is kept before the template blob garbage collector
	// deletes it (ptone/scion#4221). Zero means the default, 24h.
	TemplateBlobGCGrace time.Duration
	// SecretBackend is the optional secret backend for signing key storage.
	// When set before New(), ensureSigningKey can load/persist keys through the
	// production secret backend (e.g., GCP Secret Manager) instead of relying
	// solely on the SQLite store.
	SecretBackend secret.SecretBackend
	// MaintenanceConfig holds configuration for routine maintenance operations.
	MaintenanceConfig MaintenanceConfig
	// GCPIAMCheckMode controls whether IAM actAs permission is checked when
	// binding a GCP service account to an agent.
	// "off" (default) or "enforce". See sa_assign_gate.go for the constants.
	GCPIAMCheckMode string
	// GCPIAMDenyUnknownPolicy controls behavior when the Policy Troubleshooter
	// cannot evaluate deny policies (e.g., Hub SA lacks org-level permissions).
	// "fail-open" (default): if allow is granted and deny is unknown, treat as
	// allowed. "fail-closed": treat as indeterminate (denied).
	GCPIAMDenyUnknownPolicy string
	// GCPProjectID is the GCP project ID used for minting service accounts.
	// If empty, auto-detected from the metadata server when running on GCE/Cloud Run.
	GCPProjectID string
	// TelemetryProjectID is the GCP project where telemetry metrics are stored.
	// Used by the metrics dashboard to query Cloud Monitoring.
	// Falls back to GCPProjectID if empty.
	TelemetryProjectID string
	// DisableCloudLogQuery skips building the Cloud Logging query service
	// even when a GCP project ID is found in the environment
	// (logging.ResolveProjectID). Tests set it so that constructing a server
	// never creates real Cloud Logging clients from ambient env.
	DisableCloudLogQuery bool
	// LogQueryAdapter is the log query adapter the hub reads logs from
	// instead of Cloud Logging while hub.log_query_http is on. An empty URL
	// means none.
	LogQueryAdapter logqueryhttp.Config
	// GCPMintCapPerProject is the maximum number of minted service accounts allowed per project.
	// Zero means unlimited (default).
	GCPMintCapPerProject int
	// GCPMintCapGlobal is the maximum total number of minted service accounts across all projects.
	// Zero means unlimited (default).
	GCPMintCapGlobal int
	// GCPMintCapPerHub is the maximum number of minted service accounts at hub scope.
	// Zero means unlimited (default). Does not affect the global cap, which counts
	// all minted SAs regardless of scope.
	GCPMintCapPerHub int
	// TransportMode is the transport-layer auth mode: "none" (default), "cloudrun_invoker", "iap".
	// Controls which transport tokens the hub issues to agents.
	TransportMode string
	// TransportAudience is the OIDC audience for transport tokens.
	// For IAP: the IAP OAuth client ID. For cloudrun_invoker: the hub URL.
	TransportAudience string
	// TransportMinter mints transport-layer OIDC tokens for agents.
	// Nil when TransportMode == "none" or unset.
	TransportMinter TransportTokenMinter
	// PlatformAuthSA is the configured platform/transport auth service
	// account email (cfg.Auth.Transport.PlatformAuthSA). The hub does not
	// create or authenticate user accounts for this identity. Empty when no
	// transport service account is configured.
	PlatformAuthSA string
	// EnableTestIdentities turns on hub-issued test identities: POST/GET
	// /api/v1/test-identities and POST /api/v1/test-identities/{id}/token.
	// cmd sets it from the resolved --test-mode level (true for member and
	// above; see TestMode). Off by default. While it is off those routes
	// return 404 and every test-fixture user is refused at authentication.
	// It is a startup-only switch, never a runtime setting.
	EnableTestIdentities bool
	// TestIdentityWebSessionKey is the hub-local test identity web session
	// key cmd read from the test infrastructure marker at startup (WS1,
	// DEC-8), or the reason there is none. Without a usable key, test
	// identity web sessions are unavailable; the member tier is unaffected.
	TestIdentityWebSessionKey TestIdentityWebSessionKey
	// TestIdentityWorkloadIssuers is the startup allowlist of workload
	// subjects a human issuer may pin a test identity issuer delegation to
	// (server.hub.test_identities.workload_issuers, ptone/scion#4240 phase
	// X2). New validates it (config.ValidateTestIdentityWorkloadIssuers, a
	// resolved HubID, and an issuer audience distinct from every other
	// configured token audience) and refuses to build a Server otherwise.
	// It is accepted only while EnableTestIdentities is true
	// (--test-mode=member or above); it is never writable through the API.
	TestIdentityWorkloadIssuers []config.TestIdentityWorkloadIssuer
	// TestIdentityWorkloadValidator verifies workload Google ID tokens.
	// Nil means the production Google validator; tests set a fake.
	TestIdentityWorkloadValidator GoogleCredentialValidator
	// TestAdminGate is the validated test admin tier gate (--test-mode=admin,
	// ptone/scion#4240 phase A0). cmd's resolveTestMode builds it; New
	// re-checks it, verifies every signing-key class is hub-local, and
	// captures it into an immutable value. The zero value leaves the tier
	// off.
	TestAdminGate TestAdminGateConfig
	// TestMode is the resolved --test-mode level and the preconditions
	// that admitted it (test_mode.go). New refuses a configuration whose
	// EnableTestIdentities and TestAdminGate differ from what the level
	// grants. The zero value is off.
	TestMode TestModeConfig
	// TestDecisionDismissMinAge overrides store.DecisionDismissMinAge (5m)
	// for test-mode hubs only (--test-decision-dismiss-min-age,
	// ptone/scion#8582). New refuses any non-zero value unless TestMode is
	// active (member, admin, or super-admin). Never populated from
	// settings.yaml or environment variables.
	TestDecisionDismissMinAge time.Duration
	// TestAdminWebSessions is the admin-kind web session setting
	// (server.hub.test_identities.admin_web_sessions, ptone/scion#4240
	// phase WS4) cmd validated at startup. New refuses it unless the level
	// is admin or super-admin and its hub id equals HubID
	// (test_admin_web_sessions.go). The zero value is off.
	TestAdminWebSessions TestAdminWebSessionsConfig
	// OfflineAdminDelegations is the offline hub-admin delegation setting
	// (server.hub.test_identities.offline_admin_delegations) cmd validated
	// at startup. New refuses it unless the level is admin or super-admin,
	// its hub id equals HubID and the test admin audit sink is configured
	// (test_identity_offline_admin_delegation.go). The zero value is off.
	OfflineAdminDelegations OfflineAdminDelegationsConfig
	// WebSessionKeySource is the signingKeySource label of the web session
	// cookie key, set by cmd from the same session secret it passes to
	// NewWebServer: "generated" (no shared secret: a random per-process
	// key) or "shared_secret". Empty means unresolved.
	WebSessionKeySource string
	// SchedulerIntervalSeconds is the root ticker interval for the background
	// scheduler, in seconds. Default: 60. Increasing this reduces DB connection
	// pressure on small deployments.
	SchedulerIntervalSeconds int
	// SchedulerMaxConcurrency limits the number of recurring handlers that may
	// run simultaneously in a single tick. When nil (unset), the scheduler
	// uses its built-in default of 2 so the fix for issue #367 is active
	// out-of-the-box. Pointer-to-0 explicitly means unlimited.
	SchedulerMaxConcurrency *int

	// Workstation indicates non-production, single-user mode (e.g. local laptop).
	// When true, /api/v1/system/* and other workstation-only endpoints are enabled.
	Workstation bool
	// HA indicates a hosted high-availability (multi-replica) deployment where
	// node-local operations such as end-user container image builds are disabled.
	HA bool

	// ConfigPath is the --config path the server was started with ("" for
	// none). The workstation server-config PUT uses it to find the legacy
	// server.yaml sources the config loader would read.
	ConfigPath string
	// DevUserConfig holds optional identity overrides for the development user.
	DevUserConfig DevUserConfig

	// OIDCLogin holds configuration for an external OIDC provider for web login.
	OIDCLogin config.OIDCLoginConfig
	// OIDCConfig holds configuration for the OIDC Identity Provider feature.
	// When Enabled, the hub initializes an OIDCKeyManager and exposes OIDC endpoints.
	OIDCConfig config.OIDCProviderConfig

	// Federation holds configuration for hub-hub federation authentication.
	// When Federation.Enabled is true, the server initializes a FederationAuthenticator
	// and injects it into the auth middleware.
	Federation config.FederationConfig

	// GEGoogleExchange holds the trust configuration for the GE Google
	// credential exchange endpoint. When Enabled, the server creates a
	// GEExchangeService and registers the exchange route.
	GEGoogleExchange GEGoogleExchangeConfig

	// Mode is the server mode (e.g. "workstation", "dev", "hosted").
	// Used by the federation authenticator to enforce HTTPS on issuer URLs
	// in non-dev/non-workstation modes.
	Mode string

	// ProjectStorageConfig is the hub's one storage block,
	// server.project_storage, as resolved at startup
	// (config.ResolveGlobalProjectStorage: written, or synthesized from the
	// deprecated workspace_storage/shared_dir_storage/home_storage blocks).
	// The hub builds its projectfs Layout from it (projectStorageLayout);
	// never from a per-request settings-file read, the DB or project
	// settings. Its workspace view (WorkspaceStorage) selects where
	// hub-managed project workspaces live. Nil or backend "" / "local"
	// preserves the node-local behavior.
	ProjectStorageConfig *config.V1ProjectStorageConfig
	// ProjectStorageWarnings are the warnings of that resolution (non-empty
	// when the block was synthesized from the deprecated blocks); the hub
	// reports them as a degraded health check until the block is written.
	ProjectStorageWarnings []string
	// RemovedStorageOverridesFileError is the public message of the removed
	// per-runtime or per-profile storage overrides the global settings file
	// carried at startup (config.RemovedStorageOverridesError), or "". The
	// hub reports it as a degraded health check and in the admin server
	// config (ptone/scion#6371).
	RemovedStorageOverridesFileError string

	// NativeChatEnabled controls whether the built-in chat feature is active:
	// the /api/v1/chat/* routes are registered and the web UI is told to show
	// the chat interface. Nil means enabled — chat shipped default-on, so an
	// operator must opt out explicitly via server.native_chat.enabled.
	// Read through Server.nativeChatEnabled(), never directly.
	NativeChatEnabled *bool

	// AuditRetentionDays is the number of days to retain mutation audit records.
	// Nil means unset (uses DefaultAuditRetentionDays = 90). Explicit 0 disables
	// automatic cleanup (retain indefinitely). Negative values are rejected by New.
	// Used by CleanupAuditRecords via the periodic audit-record-cleanup handler.
	AuditRetentionDays *int

	// Experiments is the compiled experiments registry used to resolve
	// hub-wide feature flags (pkg/experiments). Production leaves this nil;
	// every reader goes through the nil-safe Server.experimentRegistry(),
	// which falls back to experiments.Default(). Tests that need a
	// server-layer experiment inject their own registry here (ptone/scion#2217).
	Experiments *experiments.Registry

	// MCPEnabled, MCPPublicURL, MCPPath, and MCPOAuthStaticClients configure the
	// MCP server listener state and Hub-as-AS MCP OAuth 2.1 endpoints
	// (server.mcp.enabled, server.mcp.public_url, server.mcp.path,
	// server.mcp.oauth.static_clients).
	MCPEnabled            bool
	MCPPublicURL          string
	MCPPath               string
	MCPOAuthStaticClients []config.MCPOAuthStaticClientConfig

	// SystemOneMaxEvalTime optionally overrides server.hub.system_one.max_eval_time
	// when positive. When zero, New resolves it from StartupServerSettings
	// (falling back to config.SystemOneDefaultMaxEvalTime = 3s).
	SystemOneMaxEvalTime time.Duration

	// SystemOneMaxInFlightPerProject optionally overrides
	// server.hub.system_one.max_in_flight_per_project (per Hub replica; nil
	// falls back to StartupServerSettings and then
	// config.SystemOneDefaultMaxInFlightPerProject = 4; 0 = unlimited).
	SystemOneMaxInFlightPerProject *int

	// SystemOneAdmissionWait optionally overrides
	// server.hub.system_one.admission_wait when positive (falling back to
	// StartupServerSettings and then config.SystemOneDefaultAdmissionWait = 100ms).
	SystemOneAdmissionWait time.Duration

	// ScheduleMinInterval (server.hub.schedules.min_interval) is the
	// shortest interval a recurring schedule may fire at. Zero means no
	// minimum; the server command resolves the setting's default (5m).
	ScheduleMinInterval time.Duration
	// ScheduleMaxActivePerProject
	// (server.hub.schedules.max_active_per_project) caps the active
	// recurring schedules of one project, of every kind. Zero means no cap;
	// the server command resolves the setting's default (100).
	ScheduleMaxActivePerProject int

	// DefaultMessageMode (server.hub.default_message_mode) is the message
	// mode of a new agent when neither the create request, its template nor
	// its parent agent sets one. Empty means store.MessageModeProject.
	DefaultMessageMode string
}

// MaintenanceConfig holds configuration for routine maintenance operation executors.
type MaintenanceConfig struct {
	// ImageRegistryOverride is SCION_MAINTENANCE_IMAGE_REGISTRY: the
	// registry of maintenance image builds when set. It applies to those
	// builds only; otherwise they use the hub-scope image_registry,
	// resolved at build time (maintenanceImageRegistry, ptone/scion#3916).
	ImageRegistryOverride string
	// ImageTag is the default image tag to pull (default: "latest").
	ImageTag string
	// Harnesses is the list of harness names whose images should be pulled (e.g., ["claude", "antigravity", "opencode", "codex"]).
	Harnesses []string
	// RuntimeBin overrides auto-detection of the container runtime binary (docker, podman).
	RuntimeBin string
	// RepoPath is the path to the scion source checkout for rebuild operations.
	RepoPath string
	// RepoBranch is the git branch to checkout before building. When empty,
	// the repo stays on whatever branch is currently checked out.
	RepoBranch string
	// BinaryDest is the install path for the rebuilt binary (default: /usr/local/bin/scion).
	BinaryDest string
	// ServiceName is the systemd service name to restart (default: "scion-hub").
	ServiceName string

	// DeploymentTier selects the update strategy: "source" (git-based) or "binary" (release-based).
	DeploymentTier string
	// ReleaseChannel selects which release channel to track: "nightly",
	// "preview" or "stable". When empty, derived from the running binary's
	// version string.
	ReleaseChannel string
	// UpdatePolicy controls automatic update behavior: "auto", "notify", or "disabled".
	UpdatePolicy string
	// UpdatePolicyExplicit is true when UpdatePolicy was supplied explicitly in
	// server.maintenance.update_policy (as opposed to derived from the
	// deployment tier default). An explicit "disabled" locks automatic updates
	// off in the UI and API.
	UpdatePolicyExplicit bool
	// CheckIntervalHours sets how often the scheduled update checker runs.
	// Default: 6. Minimum: 1.
	CheckIntervalHours int
	// GitHubRepo is the GitHub repository for release lookups.
	// Default: "GoogleCloudPlatform/scion".
	GitHubRepo string
	// InstallRoot is the versioned install root of the symlink layout
	// (server.maintenance.install_root, SCION_MAINTENANCE_INSTALL_ROOT;
	// default /opt/scion).
	InstallRoot string
	// Installer installs release binaries and restarts the hub. It is
	// detected once at startup (DetectMaintenanceInstaller); nil means
	// unsupported.
	Installer maintenance.Installer
	// ReleaseCatalog lists and classifies the releases of GitHubRepo. nil:
	// the hub builds one maintenance.Catalog on first use, persisted in the
	// hub_settings row system.release_catalog (see updateReleaseCatalog).
	ReleaseCatalog maintenance.CatalogSource
	// ReleaseSource looks a single release up by tag (and, when it also
	// implements maintenance.ReleaseLister, backs the default catalog).
	// nil: GitHub's API for GitHubRepo.
	ReleaseSource maintenance.ReleaseSource
	// DBSnapshotter takes the database snapshot before each update. nil:
	// derived from the store (see updateSnapshotter).
	DBSnapshotter maintenance.DBSnapshotter
}

// GitHubAppServerConfig holds the GitHub App configuration for the Hub server.
type GitHubAppServerConfig struct {
	AppID          int64
	PrivateKeyPath string
	PrivateKey     string
	WebhookSecret  string
	APIBaseURL     string
	// RawBaseURL overrides the origin used to build raw file-content URLs
	// (default https://raw.githubusercontent.com). Set alongside APIBaseURL
	// for GitHub Enterprise or for tests that serve fixture content.
	RawBaseURL            string
	WebhooksEnabled       bool
	InstallationURL       string
	AppSlug               string
	CommandMentionAliases []string
	ExtraReposPolicy      string
}

// JiraServerConfig holds the Jira Cloud site configuration for the Hub server.
// Secret material (webhook secret, service account credentials) is stored in
// the secret backend, never in this struct.
type JiraServerConfig struct {
	SiteURL         string
	CloudID         string
	WebhooksEnabled bool
	MCPEnabled      bool
	MCPURL          string
	APIBaseURL      string
	AuthURL         string
	// AllowNonAtlassianEndpoints is an operator-only server override permitting
	// auth_url, api_base_url, and mcp_url to target non-Atlassian hosts (A2 sec
	// M1). Never settable over HTTP or DB opsettings; preserved across reloads.
	AllowNonAtlassianEndpoints bool
}

// SCIMServerConfig holds the non-secret SCIM 2.0 provisioning configuration for
// the Hub server. Bearer tokens are stored separately as SHA-256 hashes in the
// scim_tokens table.
type SCIMServerConfig struct {
	Enabled            bool
	MaxTokens          int
	TokenMaxExpiryDays int
	RateLimitPerMinute int
	DeleteMode         string
}

// DefaultServerConfig returns the default server configuration.
func DefaultServerConfig() ServerConfig {
	return ServerConfig{
		Port:               9810,
		Host:               "0.0.0.0",
		ReadTimeout:        30 * time.Second,
		WriteTimeout:       60 * time.Second,
		CORSEnabled:        true,
		CORSAllowedOrigins: []string{"*"},
		CORSAllowedMethods: []string{"GET", "POST", "PUT", "PATCH", "DELETE", "OPTIONS"},
		CORSAllowedHeaders: []string{
			"Authorization", "Content-Type",
			"X-Scion-Broker-Token", "X-Scion-Agent-Token", "X-API-Key",
			// Broker HMAC authentication headers
			"X-Scion-Broker-ID", "X-Scion-Timestamp", "X-Scion-Nonce",
			"X-Scion-Signature", "X-Scion-Signed-Headers",
		},
		CORSMaxAge:               3600,
		StalledThreshold:         5 * time.Minute,
		IdleSuspendAfter:         DefaultIdleSuspendAfter,
		BrokerAuthConfig:         DefaultBrokerAuthConfig(),
		LaunchTimeout:            5 * time.Minute,
		LaunchKeepaliveSeconds:   15,
		MissingAgentGrace:        DefaultMissingAgentGrace,
		ImportFetchMaxConcurrent: DefaultImportFetchMaxConcurrent,
	}
}

const (
	// DefaultIdleSuspendAfter is the default grace period an agent must hold
	// a suspend-eligible activity before idle auto-suspend applies.
	DefaultIdleSuspendAfter = 15 * time.Minute
	// MinIdleSuspendAfter is the minimum allowed idle_suspend_after duration.
	// Lower values fall back to DefaultIdleSuspendAfter with a warning.
	MinIdleSuspendAfter = 5 * time.Minute
	// DefaultAuditRetentionDays is the default number of days to retain
	// mutation audit records when server.hub.audit_retention_days is unset.
	DefaultAuditRetentionDays = 90
)

// idleSuspendSettings returns the current AutoSuspendIdle flag and
// IdleSuspendAfter duration under s.mu.RLock().
func (s *Server) idleSuspendSettings() (bool, time.Duration) {
	s.mu.RLock()
	enabled := s.config.AutoSuspendIdle
	after := s.config.IdleSuspendAfter
	s.mu.RUnlock()
	if after < MinIdleSuspendAfter {
		after = DefaultIdleSuspendAfter
	}
	return enabled, after
}

// backgroundLivenessCaps returns the current runtime-tiered caps for Tier 3
// ("background") live work under s.mu.RLock(). Nil fields fall back to
// compiled defaults (2h local, 30m reserved); 0 disables that tier.
func (s *Server) backgroundLivenessCaps() store.BackgroundLivenessCaps {
	s.mu.RLock()
	localPtr := s.config.BackgroundLivenessCapLocal
	reservedPtr := s.config.BackgroundLivenessCapReserved
	s.mu.RUnlock()

	caps := store.BackgroundLivenessCaps{
		Local:    store.DefaultBackgroundLivenessCapLocal,
		Reserved: store.DefaultBackgroundLivenessCapReserved,
	}
	if localPtr != nil {
		caps.Local = max(*localPtr, 0)
	}
	if reservedPtr != nil {
		caps.Reserved = max(*reservedPtr, 0)
	}
	return caps
}

// stalledThreshold returns the current StalledThreshold duration under s.mu.RLock().
func (s *Server) stalledThreshold() time.Duration {
	s.mu.RLock()
	d := s.config.StalledThreshold
	s.mu.RUnlock()
	if d <= 0 {
		return DefaultServerConfig().StalledThreshold
	}
	return d
}

// autoSuspendThreshold returns the configured threshold duration for an
// automatic suspension reason (idle or stalled), or 0 for other reasons.
func (s *Server) autoSuspendThreshold(reason state.SuspendReason) time.Duration {
	switch reason {
	case state.SuspendReasonIdle:
		_, after := s.idleSuspendSettings()
		return after
	case state.SuspendReasonStalled:
		return s.stalledThreshold()
	default:
		return 0
	}
}

// idleSuspendDeliveryGateActive reports whether the lifecycle.idle_suspend
// experiment is enabled. Whenever the experiment is on, message delivery stamps
// last_delivery_at via MarkAgentDelivery even while server.hub.auto_suspend_idle
// is false, so enabling the setting (or propagating it across replicas) cannot
// open an unmarked window. When the experiment is off (and the target row holds
// no active idle-suspend claim), delivery skips MarkAgentDelivery completely so
// DB work and behavior match base (AC 8).
func (s *Server) idleSuspendDeliveryGateActive() bool {
	return s != nil && s.experimentEnabled(experiments.IdleSuspend)
}

func (s *Server) deliveryMarker() agentDeliveryMarker {
	return gatedDeliveryMarker{
		store:          s.store,
		gate:           s.idleSuspendDeliveryGateActive,
		autoSuspending: s.autoSuspending.activeReason,
	}
}

// brokerQuotasEnforced reports whether the per-broker agent quota cap
// (max_agents_per_broker) is enforced on create. Fail-safe default: an
// absent (nil) switch means enforced (design P1-D4/P1-D5).
//
// Thread-safe: s.config.EnforceBrokerQuotas is written under s.mu.Lock() by
// ApplySnapshot (on the admin PUT path, and on every replica via the
// LISTEN/NOTIFY + 60s poll propagation loop in postgres mode), so it must be
// read under s.mu.RLock() here — this is called on every QuotaService.Reserve,
// for every limit, on every create/start/restart/resume/wake.
func (s *Server) brokerQuotasEnforced() bool {
	s.mu.RLock()
	v := s.config.EnforceBrokerQuotas
	s.mu.RUnlock()
	return v == nil || *v
}

// agentSecretsUserScopeOnly reports whether agents are restricted to
// writing user (profile) scope secrets only. Permissive default: an absent
// (nil) switch means agents may write project scope, as they do today
// (design ptone/scion#2291 §5).
//
// Thread-safe: s.config.AgentSecretsUserScopeOnly is written under
// s.mu.Lock() by ApplySnapshot (on the admin PUT path, and on every replica
// via the LISTEN/NOTIFY + 60s poll propagation loop in postgres mode), so it
// must be read under s.mu.RLock() here.
func (s *Server) agentSecretsUserScopeOnly() bool {
	s.mu.RLock()
	v := s.config.AgentSecretsUserScopeOnly
	s.mu.RUnlock()
	return v != nil && *v
}

// AgentDispatcher is the interface for dispatching agent operations to a runtime broker.
// Implementations may be local (co-located hub+broker) or remote (HTTP-based).
type AgentDispatcher interface {
	// DispatchAgentCreate creates and starts an agent on the runtime broker.
	// It updates agent in place from the broker's answer. A non-nil result
	// with Launch set means the broker accepted the create for asynchronous
	// launch (see CreateDispatchResult).
	DispatchAgentCreate(ctx context.Context, agent *store.Agent) (*CreateDispatchResult, error)

	// DispatchAgentProvision provisions an agent on the runtime broker without starting it.
	// This sets up directories, worktree, templates, and settings but does not launch the container.
	DispatchAgentProvision(ctx context.Context, agent *store.Agent) error

	// DispatchAgentReprovision re-renders an EXISTING agent's on-disk config
	// on the runtime broker from its current AppliedConfig, for a
	// `scion reincarnate` request (design §3.4). Unlike DispatchAgentProvision
	// it overwrites the persisted config rather than reusing it, while
	// preserving the agent's clone-per-agent workspace, and its home
	// directory unless opts.ResetHome asks the broker to reset it. It does
	// not start the container.
	DispatchAgentReprovision(ctx context.Context, agent *store.Agent, opts ReprovisionOptions) error

	// DispatchAgentStart resumes a stopped agent on the runtime broker.
	// task is an optional task string to pass to the agent on start.
	// resume requests harness session continuation (e.g. Claude --continue);
	// callers compute it from the agent's stored phase (suspended → resume).
	DispatchAgentStart(ctx context.Context, agent *store.Agent, task string, resume bool) error

	// DispatchAgentStop stops a running agent on the runtime broker.
	DispatchAgentStop(ctx context.Context, agent *store.Agent) error

	// DispatchAgentRestart restarts an agent on the runtime broker.
	DispatchAgentRestart(ctx context.Context, agent *store.Agent) error

	// DispatchAgentResetAuth injects a fresh token into a running agent without restarting it.
	DispatchAgentResetAuth(ctx context.Context, agent *store.Agent) error

	// DispatchAgentDelete removes an agent from the runtime broker.
	// deleteFiles indicates whether to delete workspace files.
	// removeBranch indicates whether to remove the git branch.
	// softDelete indicates this is a soft-delete (broker should mark agent-info.json).
	// deletedAt is the soft-deletion timestamp (zero for hard delete).
	DispatchAgentDelete(ctx context.Context, agent *store.Agent, deleteFiles, removeBranch, softDelete bool, deletedAt time.Time) error

	// DispatchAgentMessage sends a message to an agent on the runtime broker.
	// The structuredMsg parameter is optional; when nil, the plain message string is used.
	DispatchAgentMessage(ctx context.Context, agent *store.Agent, message string, interrupt bool, structuredMsg *messages.StructuredMessage) error

	// DispatchAgentLogs retrieves agent.log content from the runtime broker.
	DispatchAgentLogs(ctx context.Context, agent *store.Agent, tail int) (string, error)

	// DispatchAgentExec executes a command in an agent on the runtime broker.
	// Returns the command output, exit code, and any error.
	DispatchAgentExec(ctx context.Context, agent *store.Agent, command []string, timeout int) (string, int, error)

	// DispatchCheckAgentPrompt checks if an agent has a non-empty prompt.md file.
	DispatchCheckAgentPrompt(ctx context.Context, agent *store.Agent) (bool, error)

	// DispatchAgentCreateWithGather creates an agent with env-gather support.
	// If the broker returns 202 with env requirements, the result carries them
	// in EnvReqs instead of an error. Launch is set when the broker accepted
	// the create for asynchronous launch.
	DispatchAgentCreateWithGather(ctx context.Context, agent *store.Agent) (*CreateDispatchResult, error)

	// DispatchFinalizeEnv sends gathered env vars to the broker to complete agent creation.
	// Launch is set in the result when the broker accepted the create for
	// asynchronous launch.
	DispatchFinalizeEnv(ctx context.Context, agent *store.Agent, env map[string]string) (*CreateDispatchResult, error)
}

// WorkspaceDispatchSpec carries the inputs a broker needs to recreate an
// agent's workspace, built once by workspaceSpecFor so create and start
// dispatch from a single source and cannot drift from each other
// (GoogleCloudPlatform/scion#1931).
//
// sciontool's own clone step is idempotent with respect to a populated
// workspace (it skips cloning when /workspace is already non-empty), and the
// broker only clears an existing workspace on a create dispatch (see
// FreshProvision), so GitClone and Branch are safe to send on start as well
// as create: where the workspace survived a stop, the clone is a no-op;
// where it didn't, it recreates it. WorkspaceMode is included so the broker
// can apply create's worktree-per-agent provisioning on start too, instead
// of always falling through to the in-container clone path GitClone
// otherwise triggers.
//
// Exported because it is a field of the exported StartExtras.
type WorkspaceDispatchSpec struct {
	// GitClone specifies git clone parameters for git-anchored projects.
	GitClone *api.GitCloneConfig
	// Branch is the git branch name (defaults to the agent slug if empty).
	Branch string
	// WorkspaceMode is the resolved workspace sharing mode (e.g.
	// "worktree-per-agent"), the same value create sends as
	// RemoteCreateAgentRequest.WorkspaceMode.
	WorkspaceMode string
	// SharedWorkspaceClone is a shared-plain git project's workspace clone
	// settings (RemoteAgentConfig.SharedWorkspaceClone); nil otherwise.
	SharedWorkspaceClone *api.GitCloneConfig
}

// StartExtras carries the dispatch-time metadata that the create path already
// sends but that the start/restart paths historically dropped (#1960): the
// Hub endpoint (for pre-resolved-skill URL rewriting), the owning user's ID,
// project-scope credentials for provision-time skill resolution, and any
// Hub-registry skills already resolved as the agent's creator. Passed to
// StartAgent/RestartAgent so the broker can attach the same skill resolver on
// every path that can reach ProvisionAgent, not just create.
//
// Workspace, TemplateID and TemplateHash carry the workspace-recreation
// inputs (GoogleCloudPlatform/scion#1931). DispatchAgentStart and
// DispatchAgentRestart both populate them, so a broker that has to
// re-provision the agent (its runtime kept no workspace or agent state
// across the stop) recreates it from the same git source and template.
//
// ProjectPath, ProjectSlug, HarnessConfig, HarnessConfigID,
// HarnessConfigHash, SharedDirs, ResolvedSecrets and InlineConfig are set on
// a restart only: the start request already carries them as its own StartAgent
// parameters. With them the broker's restart handler no longer depends on
// finding a live container to learn the agent's project, gets the same freshly
// resolved secrets a start gets (ptone/scion#2157), and applies applied
// inline config edits including cleared_fields and changed_fields
// (ptone/scion#6780).
//
// Zero value is valid and simply carries nothing extra, matching pre-#1960
// behavior for callers (e.g. local/file-mode dispatch) that have none of this.
type StartExtras struct {
	HubEndpoint          string
	UserID               string
	ProvisionCredentials map[string]string
	PreResolvedSkills    *ResolveSkillsResponse
	Workspace            WorkspaceDispatchSpec
	// RunID is the run identity the hub minted for this start or restart;
	// the broker labels the new runtime entry with it (ptone/scion#2550).
	RunID string
	// PreviousRunID is the run identity the hub expects a restart's stop leg
	// to replace (wire key previousRunId, ptone/scion#3673). Set on restart
	// only; empty keeps name-scoped stop behaviour for compatibility with
	// older hubs or agents without a recorded run ID.
	PreviousRunID string
	// HubAgentDefaults carries the hub defaults a start applies at the
	// broker's lowest tier (see startHubAgentDefaults). Nil = none.
	HubAgentDefaults *RemoteHubAgentDefaults
	// TelemetryPolicy is the project's enforced telemetry on/off, sent to
	// every broker (wire key telemetryPolicy;
	// see RemoteAgentConfig.TelemetryPolicy). Nil = none.
	TelemetryPolicy *bool
	// Image is the user's explicit image (explicitDispatchImage), already
	// registry-rewritten; empty when the user chose none. The broker applies
	// it as the top-tier image (opts.Image), the same as create's
	// Config.Image, so a start or restart ranks the image exactly as the
	// create did (ptone/scion#1799). A template-derived image is never sent.
	Image string
	// SharedWorkspace is set on a restart (the start request already
	// carries it as its own field) so the broker reads and writes a
	// shared-workspace agent's state under the same broker-side agents root
	// as its start (ptone/scion#1799).
	SharedWorkspace bool
	// TemplateName is the agent's template slug. The broker uses it for
	// naming only (the scion.template label, SCION_TEMPLATE_NAME and
	// agent-info.json), never to locate or load a template. A content hash
	// is not a template name and is not sent.
	TemplateName string
	// ExpectedRuntimeTargetID is the agent's valid pinned runtime target,
	// sent to a flat Runtime Broker (wire key expectedRuntimeTargetId).
	// Empty for an unpinned agent.
	ExpectedRuntimeTargetID string
	// Persistence is the agent's stamped persistence (wire key
	// persistence; dispatchPersistence). Empty sends nothing.
	Persistence api.Persistence
	// TemplateID and TemplateHash identify the agent's Hub template
	// (AppliedConfig.TemplateID/TemplateHash), the same values create sends
	// in RemoteAgentConfig. The broker hydrates the template from them only
	// when it has to provision the agent again; an agent whose broker-side
	// state survived the stop is started from that state as before.
	TemplateID   string
	TemplateHash string
	// Profile is the agent's settings profile as the hub records it
	// (AppliedConfig.Profile), sent on every start and restart (wire key
	// profile), even when empty, so the broker can tell "no profile" from
	// an older hub that sends none. The broker uses its own provisioning
	// record of the profile when it has one, and this value otherwise.
	// Nil sends nothing.
	Profile *string
	// The fields below are set on a restart only (see the type comment).
	ProjectPath       string
	ProjectSlug       string
	HarnessConfig     string
	HarnessConfigID   string
	HarnessConfigHash string
	// SharedDirs are set on a restart only (see the type comment).
	SharedDirs []api.SharedDir
	// AppSnapshot carries the bound Scion Application snapshot to mount
	// read-only on start/restart, re-resolved from the project binding
	// (ptone/scion#11027). Nil when the project has no bound app or the
	// project.applications experiment is off.
	AppSnapshot *api.AppSnapshotMount
	// ResolvedSecrets are the type-aware secrets buildStartEnv resolved for
	// this restart, the same set DispatchAgentStart sends as its
	// resolvedSecrets parameter. Values are never logged.
	ResolvedSecrets []ResolvedSecret
	// InlineConfig carries the agent's applied inline config (with
	// cleared_fields and changed_fields, and stored Telemetry stripped) on a
	// restart; StartAgent carries it as its own parameter (ptone/scion#6780).
	// Nil sends nothing.
	InlineConfig *api.ScionConfig
	// AsyncLaunch, LaunchID, LaunchTimeoutSeconds and LaunchKeepaliveSeconds
	// are a start's asynchronous launch fields (ptone/scion#4669), sent
	// under the same wire keys as a create's (RemoteCreateAgentRequest).
	// Zero values send nothing: the start is sent synchronously. Set by
	// dispatchAgentStart for an asynchronous start.
	AsyncLaunch            bool
	LaunchID               string
	LaunchTimeoutSeconds   int
	LaunchKeepaliveSeconds int
	// PreviousProjectIDs are earlier IDs of the agent's project that the
	// broker may carry a git project's agent over from after a re-link
	// (wire key previousProjectIds; see previousProjectIDs). Set on start
	// and restart; empty sends nothing.
	PreviousProjectIDs []string
	// EnvClassifications is the hub's classification of the resolved env
	// sent on this start or restart (wire key envClassifications), the
	// same map create sends. The broker accepts the agent credential the
	// hub issued for the start from the resolved env only when this map
	// classifies it secret-bootstrap (setStartEnvToken). Nil sends
	// nothing, which the broker reads as "classification unavailable"; an
	// empty non-nil map is sent as an empty object.
	EnvClassifications map[string]api.EnvKind
	// NoAuth carries the agent's no-credential intent (AppliedConfig.NoAuth)
	// on every start and restart (wire key noAuth, the key create uses), so
	// the broker launches the harness without credentials on every start
	// path and leaves secret material out (buildStartContext). False sends
	// nothing.
	NoAuth bool
	// PriorStatus carries the agent's last known activity status from the Hub
	// before this start, resume, or restart (wire key priorStatus;
	// ptone/scion#8900). Nil sends nothing.
	PriorStatus *api.PriorStatus
	// TaskIsFallback is true when Task was populated from AppliedConfig.Task
	// rather than an explicit start task (wire key taskIsFallback). False sends
	// nothing.
	TaskIsFallback bool
	// WakeForMessage is true when this start was triggered by an incoming
	// message waking a suspended agent (wire key wakeForMessage). False sends
	// nothing.
	WakeForMessage bool
	// WakeReadyHoldSeconds is the Hub's effective message_ready_hold TTL in
	// seconds when WakeForMessage is true (wire key wakeReadyHoldSeconds;
	// ptone/scion#10921). Zero sends nothing.
	WakeReadyHoldSeconds int
	// InitFirewall carries the hub's operator-authoritative egress firewall
	// policy (wire key initFirewall). Set unconditionally by the send
	// wrappers (sendStart, sendRestart) from the hub's server.hub.init_firewall
	// config; any value set earlier is overwritten. Nil sends nothing.
	InitFirewall *RemoteInitFirewall
	// GitHubTokenInstallationOnly mirrors
	// RemoteCreateAgentRequest.GitHubTokenInstallationOnly on start and restart
	// (wire key githubTokenInstallationOnly). False sends nothing.
	GitHubTokenInstallationOnly bool
	// GitHubInstallationID identifies the GitHub App installation that minted
	// ResolvedEnv["GITHUB_TOKEN"], so the broker can key skill rate-limit
	// cooldowns by installation across ephemeral mints (wire key
	// githubInstallationId; ptone/scion#2664). Zero sends nothing.
	GitHubInstallationID int64
	// GitSSH carries the project's verified SSH key and pinned known_hosts for
	// an SSH project remote (wire key git_ssh; design §3.9.3). Nil sends nothing.
	GitSSH *api.ProvisionGitSSH
	// HubVersion carries the Hub's build version token (wire key hubVersion,
	// bounded version.Short()) for skew observability. Empty sends nothing.
	HubVersion string
	// HubCapabilities carries the sorted list of Hub -> Broker dispatch
	// capability tokens supported by this Hub (wire key hubCapabilities,
	// pkg/api/capabilities.go). Empty sends nothing.
	HubCapabilities []string
	// GatherEnv asks a capable broker (StartEnvGather) to evaluate required
	// env completeness and return 202 EnvRequirementsResponse when keys are
	// missing, before touching the container or agent dir (ptone/scion#6101).
	GatherEnv bool
	// CheckEnvOnly (start only) asks a capable broker to evaluate required
	// env completeness and always return 202 EnvRequirementsResponse without
	// mutating agent state or starting a container (ptone/scion#6109).
	CheckEnvOnly bool
	// AvailableAsNeededKeys lists authorized as_needed env/secret target names
	// the Hub can resolve in pass 2, for broker auth auto-detection.
	AvailableAsNeededKeys []string
}

// applyStartExtras writes extras onto payload as flat top-level wire keys.
// Both the HTTP transport (brokerHTTPTransport) and the control-channel
// transport (ControlChannelBrokerClient) call this for their StartAgent and
// RestartAgent payloads, so the two transports cannot drift from each other
// on which StartExtras fields are sent or under what key.
func applyStartExtras(payload map[string]interface{}, extras StartExtras) {
	if extras.HubEndpoint != "" {
		payload["hubEndpoint"] = extras.HubEndpoint
	}
	if extras.UserID != "" {
		payload["userId"] = extras.UserID
	}
	if len(extras.ProvisionCredentials) > 0 {
		payload["provisionCredentials"] = extras.ProvisionCredentials
	}
	if extras.PreResolvedSkills != nil {
		payload["preResolvedSkills"] = extras.PreResolvedSkills
	}
	if extras.Workspace.GitClone != nil {
		payload["gitClone"] = extras.Workspace.GitClone
	}
	if extras.Workspace.Branch != "" {
		payload["branch"] = extras.Workspace.Branch
	}
	if extras.Workspace.WorkspaceMode != "" {
		payload["workspaceMode"] = extras.Workspace.WorkspaceMode
	}
	if extras.Workspace.SharedWorkspaceClone != nil {
		payload["sharedWorkspaceClone"] = extras.Workspace.SharedWorkspaceClone
	}
	if extras.RunID != "" {
		payload["runId"] = extras.RunID
	}
	if extras.PreviousRunID != "" {
		payload["previousRunId"] = extras.PreviousRunID
	}
	if extras.NoAuth {
		payload["noAuth"] = true
	}
	if extras.GitHubTokenInstallationOnly {
		payload["githubTokenInstallationOnly"] = true
	}
	if extras.GitHubInstallationID > 0 {
		payload["githubInstallationId"] = extras.GitHubInstallationID
	}
	if extras.GitSSH != nil {
		payload["git_ssh"] = extras.GitSSH
	}
	if extras.HubAgentDefaults != nil {
		payload["hubAgentDefaults"] = extras.HubAgentDefaults
	}
	if extras.TelemetryPolicy != nil {
		payload["telemetryPolicy"] = *extras.TelemetryPolicy
	}
	if extras.Image != "" {
		payload["image"] = extras.Image
	}
	if extras.SharedWorkspace {
		payload["sharedWorkspace"] = true
	}
	if extras.TemplateName != "" && !transfer.IsContentHash(extras.TemplateName) {
		payload["templateName"] = extras.TemplateName
	}
	if extras.ExpectedRuntimeTargetID != "" {
		payload["expectedRuntimeTargetId"] = extras.ExpectedRuntimeTargetID
	}
	if extras.Persistence != "" {
		payload["persistence"] = extras.Persistence
	}
	if extras.TemplateID != "" {
		payload["templateId"] = extras.TemplateID
	}
	if extras.TemplateHash != "" {
		payload["templateHash"] = extras.TemplateHash
	}
	if extras.Profile != nil {
		payload["profile"] = *extras.Profile
	}
	if extras.ProjectPath != "" {
		payload["projectPath"] = extras.ProjectPath
	}
	if extras.ProjectSlug != "" {
		payload["projectSlug"] = extras.ProjectSlug
	}
	if extras.HarnessConfig != "" {
		payload["harnessConfig"] = extras.HarnessConfig
	}
	if extras.HarnessConfigID != "" {
		payload["harnessConfigId"] = extras.HarnessConfigID
	}
	if extras.HarnessConfigHash != "" {
		payload["harnessConfigHash"] = extras.HarnessConfigHash
	}
	if len(extras.SharedDirs) > 0 {
		payload["sharedDirs"] = extras.SharedDirs
	}
	if extras.AppSnapshot != nil {
		payload["appSnapshot"] = extras.AppSnapshot
	}
	if len(extras.ResolvedSecrets) > 0 {
		payload["resolvedSecrets"] = extras.ResolvedSecrets
	}
	if extras.InlineConfig != nil {
		payload["inlineConfig"] = extras.InlineConfig
	}
	if len(extras.PreviousProjectIDs) > 0 {
		payload["previousProjectIds"] = extras.PreviousProjectIDs
	}
	if extras.AsyncLaunch {
		payload["asyncLaunch"] = true
	}
	if extras.LaunchID != "" {
		payload["launchId"] = extras.LaunchID
	}
	if extras.LaunchTimeoutSeconds > 0 {
		payload["launchTimeoutSeconds"] = extras.LaunchTimeoutSeconds
	}
	if extras.LaunchKeepaliveSeconds > 0 {
		payload["launchKeepaliveSeconds"] = extras.LaunchKeepaliveSeconds
	}
	if extras.EnvClassifications != nil {
		payload["envClassifications"] = extras.EnvClassifications
	}
	if extras.PriorStatus != nil {
		payload["priorStatus"] = extras.PriorStatus
	}
	if extras.TaskIsFallback {
		payload["taskIsFallback"] = true
	}
	if extras.WakeForMessage {
		payload["wakeForMessage"] = true
		if extras.WakeReadyHoldSeconds > 0 {
			payload["wakeReadyHoldSeconds"] = extras.WakeReadyHoldSeconds
		}
	}
	if extras.InitFirewall != nil {
		payload["initFirewall"] = extras.InitFirewall
	}
	if extras.HubVersion != "" {
		payload["hubVersion"] = extras.HubVersion
	}
	if len(extras.HubCapabilities) > 0 {
		payload["hubCapabilities"] = extras.HubCapabilities
	}
	if extras.GatherEnv {
		payload["gatherEnv"] = true
	}
	if extras.CheckEnvOnly {
		payload["checkEnvOnly"] = true
	}
	if len(extras.AvailableAsNeededKeys) > 0 {
		payload["availableAsNeededKeys"] = extras.AvailableAsNeededKeys
	}
}

// startEnvGatherBrokerClient is an optional RuntimeBrokerClient extension
// implemented by transports that disambiguate 202 EnvRequirementsResponse vs
// 202 RemoteAgentResponse on POST /start when GatherEnv or CheckEnvOnly is set
// (ptone/scion#6101, ptone/scion#6109).
type startEnvGatherBrokerClient interface {
	StartAgentWithGather(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID, task, projectPath, projectSlug, harnessConfig, harnessConfigID, harnessConfigHash string, resolvedEnv map[string]string, resolvedSecrets []ResolvedSecret, inlineConfig *api.ScionConfig, sharedDirs []api.SharedDir, sharedWorkspace, resume bool, extras StartExtras) (*RemoteAgentResponse, *RemoteEnvRequirementsResponse, error)
}

// restartEnvGatherBrokerClient is an optional RuntimeBrokerClient extension
// implemented by transports that disambiguate 202 EnvRequirementsResponse vs
// 202 RemoteAgentResponse on POST /restart when GatherEnv is set
// (ptone/scion#6101).
type restartEnvGatherBrokerClient interface {
	RestartAgentWithGather(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID string, resolvedEnv map[string]string, extras StartExtras) (*RemoteAgentResponse, *RemoteEnvRequirementsResponse, error)
}

// RuntimeBrokerClient is an interface for communicating with runtime brokers over HTTP.
// This allows the hub to dispatch operations to remote runtime brokers.
// All methods take a brokerID parameter which is used for HMAC authentication when
// the client supports it (AuthenticatedBrokerClient).
type RuntimeBrokerClient interface {
	// CreateAgent creates an agent on a remote runtime broker.
	// brokerID is used for HMAC authentication lookup.
	CreateAgent(ctx context.Context, brokerID, brokerEndpoint string, req *RemoteCreateAgentRequest) (*RemoteAgentResponse, error)

	// StartAgent starts an agent on a remote runtime broker.
	// brokerID is used for HMAC authentication lookup.
	// task is an optional task string to pass to the agent on start.
	// projectPath is the local filesystem path to the project on the broker.
	// projectSlug is the project slug for hub-native projects (no local provider path).
	// resolvedEnv contains environment variables resolved from Hub storage (API keys, etc.).
	// harnessConfig is the harness config name to use for the agent (e.g. "claude", "gemini").
	// resolvedSecrets contains type-aware secrets (including file-type) for auth resolution.
	// sharedWorkspace indicates the project uses a shared workspace mount
	// (hub-project / git-workspace hybrid) so the broker must not create a
	// per-agent worktree on (re-)start.
	// extras carries the dispatch metadata described on StartExtras.
	StartAgent(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID, task, projectPath, projectSlug, harnessConfig, harnessConfigID, harnessConfigHash string, resolvedEnv map[string]string, resolvedSecrets []ResolvedSecret, inlineConfig *api.ScionConfig, sharedDirs []api.SharedDir, sharedWorkspace, resume bool, extras StartExtras) (*RemoteAgentResponse, error)

	// StopAgent stops an agent on a remote runtime broker.
	// brokerID is used for HMAC authentication lookup.
	// projectID scopes the lookup to a specific project (required for uniqueness).
	// runID, when non-empty, names the run the stop is for
	// (ptone/scion#2550): the broker then stops only that run's entry and
	// answers a run_mismatch 404 (api.BrokerErrorCodeRunMismatch) when
	// another run holds the name; only that 404 is returned as
	// ErrStopRunNotFound, and any other 404 as a plain broker error. An
	// empty runID keeps the legacy name-scoped stop.
	StopAgent(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID, runID string) error

	// RestartAgent restarts an agent on a remote runtime broker.
	// brokerID is used for HMAC authentication lookup.
	// projectID scopes the lookup to a specific project (required for uniqueness).
	// resolvedEnv carries fresh auth tokens and identity vars so the restarted
	// container retains Hub connectivity.
	// extras carries the dispatch metadata described on StartExtras.
	// RestartAgent returns the broker's response body when it sent one
	// (nil when the body is empty or undecodable; the restart still
	// succeeded), so the dispatcher can adopt the run ID it reports.
	RestartAgent(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID string, resolvedEnv map[string]string, extras StartExtras) (*RemoteAgentResponse, error)

	// ResetAuthAgent injects a fresh auth token into a running agent without restarting it.
	// brokerID is used for HMAC authentication lookup.
	// projectID scopes the lookup to a specific project (required for uniqueness).
	ResetAuthAgent(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID, token, transportToken string) error

	// DeleteAgent deletes an agent from a remote runtime broker.
	// brokerID is used for HMAC authentication lookup.
	// projectID scopes the lookup to a specific project (required for uniqueness).
	// opts carries the query params (see DeleteAgentOptions).
	// A broker 404 returns nil (an idempotent success), except the broker's
	// refusal of a run-scoped delete because another run holds the name,
	// returned as *DeleteRunMismatchError (see deleteAgentError,
	// ptone/scion#3080).
	DeleteAgent(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID string, opts DeleteAgentOptions) error

	// MessageAgent sends a message to an agent on a remote runtime broker.
	// brokerID is used for HMAC authentication lookup.
	// structuredMsg is optional; when non-nil it takes precedence over the plain message string.
	MessageAgent(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID, message string, interrupt bool, structuredMsg *messages.StructuredMessage) error

	// CheckAgentPrompt checks if an agent has a non-empty prompt.md file.
	// brokerID is used for HMAC authentication lookup.
	// projectID scopes the lookup to a specific project (required for uniqueness).
	CheckAgentPrompt(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID string) (bool, error)

	// CreateAgentWithGather creates an agent and handles 202 env-gather responses.
	// Returns (response, nil, nil) on success, (nil, envReqs, nil) on 202, or (nil, nil, err) on error.
	CreateAgentWithGather(ctx context.Context, brokerID, brokerEndpoint string, req *RemoteCreateAgentRequest) (*RemoteAgentResponse, *RemoteEnvRequirementsResponse, error)

	// GetAgentLogs retrieves agent.log content from a remote runtime broker.
	// brokerID is used for HMAC authentication lookup.
	// projectID scopes the lookup to a specific project (required for uniqueness).
	GetAgentLogs(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID string, tail int) (string, error)

	// ExecAgent executes a command in an agent on a remote runtime broker.
	// brokerID is used for HMAC authentication lookup.
	// projectID scopes the lookup to a specific project (required for uniqueness).
	// Returns the command output, exit code, and any error.
	ExecAgent(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID string, command []string, timeout int) (string, int, error)

	// CleanupProject asks a broker to remove its local hub-native project directory.
	// brokerID is used for HMAC authentication lookup.
	// projectID is passed to enable NFS subtree cleanup (keyed by project ID).
	// 404 responses are tolerated for idempotency.
	CleanupProject(ctx context.Context, brokerID, brokerEndpoint, projectSlug, projectID string) error
}

// DeleteAgentOptions carries the optional parameters of a broker agent delete.
// SoftDelete and DeletedAt are passed as query params for broker-side
// marking. RunID, when non-empty, is sent as runId: the broker then deletes
// only the runtime entry labelled with that run and answers 404 (an
// idempotent success) when only a different run holds the name
// (ptone/scion#2550). NotAfter, when non-zero, is sent as notAfter: the
// broker refuses the delete with 409 stale_dispatch, doing nothing, if it
// arrives after that instant (ptone/scion#2906, see agent_delete_fence.go).
type DeleteAgentOptions struct {
	DeleteFiles  bool
	RemoveBranch bool
	SoftDelete   bool
	DeletedAt    time.Time
	RunID        string
	NotAfter     time.Time
	// LocalOnly removes only the broker's own state for the agent, never
	// its files on the NFS export or its branch (runtimebroker deleteAgent,
	// ?localOnly). Send it only to a broker advertising AgentMove.
	LocalOnly bool
	// PurgeRetained sends the delete as a removal of a soft-deleted agent's
	// retained files after the retention window (api.PurgeRetainedQueryParam,
	// ptone/scion#4744). Set by the purge job through withPurgeRetained.
	PurgeRetained bool
	// MoveReincarnationID marks a forced move's rollback delete
	// (api.MoveReincarnationIDQueryParam): the broker removes nothing
	// unless every agent directory that exists carries that move's marker.
	MoveReincarnationID string
	// Force marks a forced agent delete (api.ForceDeleteQueryParam,
	// ptone/scion#5597): permits the broker to force-remove a locked git
	// worktree entry for the last sharer after containment and refcount
	// checks pass.
	Force bool
	// CaptureHold requests a Tokenomics P6.2 deletion custody hold
	// (api.CaptureHoldQueryParam, ptone/scion#9254): the broker keeps files
	// and answers 409 capture_pending if pre_delete harvest fails transiently.
	CaptureHold bool
}

// deleteAgentQuery renders opts (and the context's linked-project path) as
// the query string both broker transports send, without a leading
// separator.
func deleteAgentQuery(ctx context.Context, projectID string, opts DeleteAgentOptions) string {
	query := fmt.Sprintf("deleteFiles=%t&removeBranch=%t", opts.DeleteFiles, opts.RemoveBranch)
	if projectID != "" {
		query += "&projectId=" + url.QueryEscape(projectID)
	}
	query += deleteProjectPathQuery(ctx)
	query += dispatchAgentIDQuery(ctx, "&")
	if opts.RunID != "" {
		query += "&runId=" + url.QueryEscape(opts.RunID)
	}
	if !opts.NotAfter.IsZero() {
		query += "&notAfter=" + url.QueryEscape(opts.NotAfter.UTC().Format(time.RFC3339))
	}
	if opts.SoftDelete {
		query += fmt.Sprintf("&softDelete=true&deletedAt=%s", url.QueryEscape(opts.DeletedAt.UTC().Format(time.RFC3339)))
	}
	if opts.LocalOnly {
		query += "&localOnly=true"
	}
	if opts.PurgeRetained {
		query += "&" + api.PurgeRetainedQueryParam + "=true"
	}
	if opts.MoveReincarnationID != "" {
		query += "&" + api.MoveReincarnationIDQueryParam + "=" + url.QueryEscape(opts.MoveReincarnationID)
	}
	if opts.Force {
		query += "&" + api.ForceDeleteQueryParam + "=true"
	}
	if opts.CaptureHold {
		query += "&" + api.CaptureHoldQueryParam + "=true"
	}
	// The recorded runtime (GoogleCloudPlatform/scion#2423) rides on ctx, as
	// for every other existing-agent operation, so both transports send it
	// beside runId.
	return withRecordedRuntimeQuery(ctx, query)
}

// stopAgentQuery builds the query string for a broker stop request. runId,
// when set, names the run the stop is for (ptone/scion#2550); an old broker
// ignores it and stops by name as before.
func stopAgentQuery(ctx context.Context, projectID, runID string) string {
	var query string
	if projectID != "" {
		query = "projectId=" + url.QueryEscape(projectID)
	}
	if runID != "" {
		if query != "" {
			query += "&"
		}
		query += "runId=" + url.QueryEscape(runID)
	}
	if p := dispatchAgentIDQuery(ctx, ""); p != "" {
		if query != "" {
			query += "&"
		}
		query += p
	}
	return withRecordedRuntimeQuery(ctx, query)
}

// dispatchAgentIDKey carries the hub's agent ID for a broker stop or delete;
// see withDispatchAgentID.
type dispatchAgentIDKey struct{}

// withDispatchAgentID attaches the hub's ID of the agent a broker stop or
// delete is for (ptone/scion#2632). Both transports send it as the
// api.AgentIDQueryParam query parameter; the broker uses it only to keep
// the stop or delete from cancelling the in-flight start of a different
// agent recreated under the same name. Like withRecordedRuntime it rides on
// the context to keep the RuntimeBrokerClient interface unchanged; an empty
// ID leaves ctx unchanged and the broker matches by name.
func withDispatchAgentID(ctx context.Context, agentID string) context.Context {
	if agentID == "" {
		return ctx
	}
	return context.WithValue(ctx, dispatchAgentIDKey{}, agentID)
}

// dispatchAgentIDQuery returns sep + "agentId=<escaped>" when an agent ID
// was attached with withDispatchAgentID, otherwise "".
func dispatchAgentIDQuery(ctx context.Context, sep string) string {
	if id, _ := ctx.Value(dispatchAgentIDKey{}).(string); id != "" {
		return sep + api.AgentIDQueryParam + "=" + url.QueryEscape(id)
	}
	return ""
}

// withRunIDURL appends the runId query parameter to a start or restart
// request URL (or path) when runID is set (ptone/scion#2550). The run also
// travels in the body; the parameter lets the broker record it on the
// tracked start before reading the body, so a run-scoped stop never sees
// that start without its run. An older broker ignores it.
func withRunIDURL(endpoint, runID string) string {
	if runID == "" {
		return endpoint
	}
	if strings.Contains(endpoint, "?") {
		return endpoint + "&runId=" + url.QueryEscape(runID)
	}
	return endpoint + "?runId=" + url.QueryEscape(runID)
}

// withDispatchAgentIDURL appends the api.AgentIDQueryParam query
// parameter to a start request URL (or path) when an agent ID was attached
// with withDispatchAgentID (ptone/scion#4669): the broker's asynchronous
// start needs the hub's agent ID before it reads the body. An older broker
// ignores it.
func withDispatchAgentIDURL(ctx context.Context, endpoint string) string {
	sep := "?"
	if strings.Contains(endpoint, "?") {
		sep = "&"
	}
	return endpoint + dispatchAgentIDQuery(ctx, sep)
}

// withRunIDQuery is withRunIDURL for a bare query string.
func withRunIDQuery(query, runID string) string {
	if runID == "" {
		return query
	}
	if query == "" {
		return "runId=" + url.QueryEscape(runID)
	}
	return query + "&runId=" + url.QueryEscape(runID)
}

// ErrStopRunNotFound reports that a run-scoped stop found no entry of the
// requested run on the broker: the broker answered 404 with error code
// api.BrokerErrorCodeRunMismatch, because a different run holds the
// agent's name and was left untouched (ptone/scion#2550). Callers must not
// record the current run as stopped because of it. The error still unwraps
// to the broker's status error; brokerStopCurrentRunID reads the run the
// broker reported holding the name.
var ErrStopRunNotFound = errors.New("runtime broker has no entry for the requested run")

// stopAgentError marks the broker's run-mismatch 404 on a run-scoped stop
// as ErrStopRunNotFound, on both transports. It keys on the broker's error
// code, not the status alone, so a 404 from anything else (a proxy, an
// unknown route) is returned unchanged, as is any error on a legacy stop
// without a run ID.
func stopAgentError(err error, runID string) error {
	if err == nil || runID == "" {
		return err
	}
	current, ok := brokerRunMismatch(err)
	if !ok {
		return err
	}
	if current != "" {
		return fmt.Errorf("%w (requested run %s; the broker holds run %s): %w", ErrStopRunNotFound, runID, current, err)
	}
	return fmt.Errorf("%w (requested run %s): %w", ErrStopRunNotFound, runID, err)
}

// brokerRunMismatch reports whether err is the broker's run-mismatch 404
// (api.BrokerErrorCodeRunMismatch) on a run-scoped stop or delete, and
// returns the run it reported holding the agent's name ("" when it did not
// know one). It keys on the broker's error code, not the status alone, so
// a 404 from anything else (a proxy, an unknown route) is not one.
func brokerRunMismatch(err error) (current string, ok bool) {
	var se *brokerStatusError
	if !errors.As(err, &se) || se.StatusCode != http.StatusNotFound || se.brokerErrorCode() != api.BrokerErrorCodeRunMismatch {
		return "", false
	}
	current, _ = brokerCurrentRunID(err)
	return current, true
}

// brokerStopCurrentRunID returns the run the broker reported holding the
// agent's name when it refused a run-scoped stop (ErrStopRunNotFound), so
// a hub/broker run drift can be logged. ok is false for any other error or
// when the broker did not know the run.
func brokerStopCurrentRunID(err error) (string, bool) {
	if !errors.Is(err, ErrStopRunNotFound) {
		return "", false
	}
	current, _ := brokerRunMismatch(err)
	return current, current != ""
}

// ErrDeleteRunMismatch reports that the broker refused a run-scoped delete
// because a different run holds the agent's name there: it deleted nothing
// and the other run is still on the broker (ptone/scion#3080). A caller
// must not finalize (remove or soft-delete) the agent's row because of the
// delete. *DeleteRunMismatchError carries both runs; errors.Is matches this
// sentinel and errors.As still finds the broker's status error.
var ErrDeleteRunMismatch = errors.New("runtime broker holds a different run of the agent; nothing was deleted")

// DeleteRunMismatchError is the refusal of a run-scoped delete: the broker
// answered the run-mismatch 404 naming CurrentRunID, a non-empty run other
// than RequestedRunID (ptone/scion#3080). Err is the broker's status error.
type DeleteRunMismatchError struct {
	RequestedRunID string
	CurrentRunID   string
	Err            error
}

func (e *DeleteRunMismatchError) Error() string {
	return fmt.Sprintf("%s (requested run %s; the broker holds run %s)", ErrDeleteRunMismatch, e.RequestedRunID, e.CurrentRunID)
}

func (e *DeleteRunMismatchError) Unwrap() []error { return []error{ErrDeleteRunMismatch, e.Err} }

// deleteRunMismatch returns the refusal in err of a delete that named run
// runID: the broker's run-mismatch 404 reporting a non-empty current run
// other than runID. ok is false for any other error, for a delete naming
// no run, and for a run-mismatch 404 with no current run or the same one
// (an older broker, a file-only entry, a failed re-list): those stay the
// broker's plain "not found".
func deleteRunMismatch(err error, runID string) (*DeleteRunMismatchError, bool) {
	if err == nil || runID == "" {
		return nil, false
	}
	var refused *DeleteRunMismatchError
	if errors.As(err, &refused) {
		return refused, true
	}
	current, ok := brokerRunMismatch(err)
	if !ok || current == "" || current == runID {
		return nil, false
	}
	return &DeleteRunMismatchError{RequestedRunID: runID, CurrentRunID: current, Err: err}, true
}

// deleteAgentError is the result of a broker delete that named run runID,
// on both transports. A 404 is an idempotent success (nil), except the
// broker's refusal (deleteRunMismatch), returned as *DeleteRunMismatchError
// so the caller does not finalize the row (ptone/scion#3080). Any other
// error is returned unchanged.
func deleteAgentError(err error, runID string) error {
	if refused, ok := deleteRunMismatch(err, runID); ok {
		return refused
	}
	if isBrokerStatus(err, http.StatusNotFound) {
		return nil
	}
	return err
}

// recordStopStatus writes upd, the stopped (or suspended) status a caller
// records after a stop it dispatched for run runID, only while the row
// still holds runID (store.AgentStatusUpdate.IfRunID, ptone/scion#2550).
// A broker's 202 for run X must never mark a newer run Y stopped.
//
// It reports whether the status was written. When the row has moved to
// another run it writes nothing, logs a Warn naming both runs, and returns
// false with a nil error: the caller must then skip its quota release and
// publish too. An empty runID (a row from before run IDs) writes
// unconditionally, as before.
func (s *Server) recordStopStatus(ctx context.Context, agentID, runID, action string, upd store.AgentStatusUpdate) (bool, error) {
	upd.IfRunID = runID
	err := s.store.UpdateAgentStatus(ctx, agentID, upd)
	if errors.Is(err, store.ErrRunChanged) {
		current := ""
		if a := s.getAgentBestEffort(ctx, agentID, "recordStopStatus"); a != nil {
			current = a.RunID
		}
		s.lifecycleLogger().Warn("Agent "+action+": the agent moved to a newer run after the stop was dispatched; not recording the "+action,
			"agent_id", agentID, "stopped_run_id", runID, "current_run_id", current)
		return false, nil
	}
	if errors.Is(err, store.ErrIdleSuspendPrecondition) || errors.Is(err, store.ErrClaimPredicate) {
		s.lifecycleLogger().Info("Agent "+action+": claim/commit guard rejected after stop dispatch; not recording the "+action,
			"agent_id", agentID, "stopped_run_id", runID)
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if upd.Phase != "" && !heldMessageTargetPhaseEligible(upd.Phase) &&
		(upd.Phase != string(state.PhaseSuspended) || upd.SuspendReason != string(state.SuspendReasonIdle)) {
		s.expireHeldMessagesForAgent(ctx, agentID, holdFailReasonAgentStopped)
	}
	return true, nil
}

// getAgentBestEffort reads an agent row on a detached, bounded context
// (finalizationContext) with panic recovery and nil guards, for best-effort
// post-commit in-memory refreshes that must never abort subsequent quota or
// start-claim releases (ptone/scion#8862).
func (s *Server) getAgentBestEffort(ctx context.Context, agentID, op string) (agent *store.Agent) {
	if s == nil || s.store == nil || agentID == "" {
		return nil
	}
	_ = runBestEffortCleanupStep(ctx, finalizationTimeout, s.lifecycleLogger(),
		"get_agent_best_effort", "Recovered panic refreshing agent after stop",
		[]any{"agent_id", agentID, "op", op},
		func(readCtx context.Context) error {
			fresh, err := s.store.GetAgent(readCtx, agentID)
			if err == nil {
				agent = fresh
			}
			return nil
		})
	return agent
}

// syncAgentAfterStopRecord aligns the caller's in-memory agent struct with the
// phase, suspend reason, and retained/cleared activity persisted by
// recordStopStatus so HTTP responses and published AgentStatusEvents match the
// stored row. The store refresh runs best-effort on a detached, bounded context
// with panic recovery so it can never abort subsequent quota or claim releases.
func (s *Server) syncAgentAfterStopRecord(ctx context.Context, agent *store.Agent, newPhase, suspendReason string) {
	if agent == nil {
		return
	}
	agent.Phase = newPhase
	agent.ContainerStatus = "stopped"
	if newPhase == string(state.PhaseSuspended) {
		agent.Activity = string(state.RetainedSuspendActivity(
			state.Activity(agent.Activity),
			state.Activity(agent.StalledFromActivity),
		))
		if suspendReason != "" {
			agent.SuspendReason = suspendReason
		}
	} else {
		if !state.Activity(agent.Activity).IsTerminal() {
			agent.Activity = ""
		}
		agent.SuspendReason = ""
	}
	agent.StalledFromActivity = ""
	agent.ToolName = ""
	agent.ActivitySince = nil
	if fresh := s.getAgentBestEffort(ctx, agent.ID, "syncAgentAfterStopRecord"); fresh != nil && fresh.Phase == newPhase {
		agent.Activity = fresh.Activity
		agent.SuspendReason = fresh.SuspendReason
		agent.StalledFromActivity = fresh.StalledFromActivity
		agent.ToolName = fresh.ToolName
		agent.ActivitySince = fresh.ActivitySince
		agent.Message = fresh.Message
	}
}

// stopRunStillCurrent reports whether the row still holds runID, for a
// caller that has no status to write after a stop dispatched for runID but
// must not release a newer run's reservation (ptone/scion#2550). It logs a
// Warn naming both runs when the run changed.
//
// It runs on a detached, bounded context (finalizationContext) so an expired
// stop/suspend budget does not force a spurious read failure (ptone/scion#8862).
// An empty runID, a failed read, or a recovered panic returns true (counts as
// current, matching the pre-existing failed-read contract): on the suspend
// record-error path this fails closed for credential security (revoking the
// stopped container's credentials rather than leaving them live; a concurrent
// newer run losing its token fails safe), and on queued stop a falsely-released
// reservation is restored by quota backfill.
func (s *Server) stopRunStillCurrent(ctx context.Context, agentID, runID, action string) (stillCurrent bool) {
	if runID == "" || s == nil || s.store == nil {
		return true
	}
	logger := s.lifecycleLogger()
	stillCurrent = true
	_ = runBestEffortCleanupStep(ctx, finalizationTimeout, logger,
		"stop_run_still_current", "Recovered panic checking stop run currency",
		[]any{"agent_id", agentID, "stopped_run_id", runID, "action", action},
		func(checkCtx context.Context) error {
			current, err := s.store.GetAgent(checkCtx, agentID)
			if err != nil || current == nil || current.RunID == runID {
				return nil
			}
			logger.Warn("Agent "+action+": the agent moved to a newer run after the stop was dispatched; not recording the "+action,
				"agent_id", agentID, "stopped_run_id", runID, "current_run_id", current.RunID)
			stillCurrent = false
			return nil
		})
	return stillCurrent
}

// logStopRunMismatch logs a run-scoped stop the broker refused because a
// different run holds the agent's name, naming both runs, so the operator
// can see a hub/broker run drift behind the failed stop or suspend. It is a
// no-op for any other error.
func (s *Server) logStopRunMismatch(agent *store.Agent, action string, err error) {
	if !errors.Is(err, ErrStopRunNotFound) {
		return
	}
	current, _ := brokerStopCurrentRunID(err)
	s.agentLifecycleLog.Warn("Agent "+action+": broker holds a different run than the hub recorded; nothing was stopped",
		"agent_id", agent.ID, "agent", agent.Slug, "hub_run_id", agent.RunID, "broker_run_id", current)
}

// RemoteInitFirewall carries the hub's operator-authoritative egress firewall
// policy to a Runtime Broker on create, start, and restart dispatches.
type RemoteInitFirewall struct {
	AllowDomains []string `json:"allowDomains,omitempty"`
	AllowSSH     bool     `json:"allowSsh,omitempty"`
}

// RemoteCreateAgentRequest is the request body for creating an agent on a remote runtime broker.
type RemoteCreateAgentRequest struct {
	RequestID   string             `json:"requestId,omitempty"`
	ID          string             `json:"id,omitempty"` // Hub UUID for status reporting
	Slug        string             `json:"slug"`         // URL-safe identifier for the agent
	Name        string             `json:"name"`
	ProjectID   string             `json:"projectId"`
	UserID      string             `json:"userId,omitempty"`
	Config      *RemoteAgentConfig `json:"config,omitempty"`
	ResolvedEnv map[string]string  `json:"resolvedEnv,omitempty"`
	// EnvClassifications records the classification (plain, secret-fetchable,
	// secret-injected) for each key in ResolvedEnv. Parallel structure:
	// same key names, independent lifecycle (#127, P3a).
	//
	// Three-state semantics:
	//   - Non-nil map, key present: classified as that kind.
	//   - Non-nil map, key absent: unclassified → default secret + loud error.
	//   - Nil map: classification unavailable (old hub). Distinct from "all unclassified".
	//
	// Additive wire field: old brokers ignore it (omitempty), new brokers
	// receiving from old hubs see nil and must not treat it as "all secret".
	EnvClassifications map[string]api.EnvKind `json:"envClassifications,omitempty"`
	// ResolvedSecrets contains type-aware secrets resolved by the Hub.
	// These are projected into the agent container based on their type.
	ResolvedSecrets []ResolvedSecret `json:"resolvedSecrets,omitempty"`
	HubEndpoint     string           `json:"hubEndpoint,omitempty"`
	AgentToken      string           `json:"agentToken,omitempty"`
	// tokenGrant is the authorized, not yet signed, agent token for this
	// request (hub-side only, never sent). The dispatch signs it for the
	// request's run and records its credential before setting AgentToken.
	tokenGrant *AgentTokenGrant
	// projectGitRemote is the project's recorded git remote, projectBoundTokens
	// are the own-project tokens minted by registered CredentialInjectors in
	// this dispatch, and noAuthProjectToken the project-scope GITHUB_TOKEN the
	// no-auth path put into ResolvedEnv ("" when none); hub-side only, never
	// sent. restrictCreateRequestTokenRemote decides the token remote from
	// them.
	projectGitRemote   string
	projectBoundTokens []string
	noAuthProjectToken string
	// CreatorName is the human-readable identity of who created this agent.
	// Injected as the SCION_CREATOR environment variable in the agent container.
	CreatorName string `json:"creatorName,omitempty"`
	// NoAuth indicates the agent should start without any injected credentials.
	NoAuth bool `json:"noAuth,omitempty"`
	// Attach indicates the agent should start in interactive attach mode (not detached).
	Attach bool `json:"attach,omitempty"`
	// RunID is the run identity the hub minted for this create; the broker
	// labels the runtime entry with it (scion.run_id) so a later delete can
	// target exactly this run (ptone/scion#2550). Empty for provision-only
	// requests, which create no runtime entry.
	RunID string `json:"runId,omitempty"`
	// ProvisionOnly indicates the agent should be provisioned (dirs, worktree, templates)
	// but not started. The container will not be launched.
	ProvisionOnly bool `json:"provisionOnly,omitempty"`
	// Reprovision indicates this ProvisionOnly request targets an existing
	// agent whose on-disk config should be replaced from the current
	// catalog rather than reused (`scion reincarnate`, design §3.4). See
	// runtimebroker.CreateAgentRequest.Reprovision, the wire twin this maps to.
	Reprovision bool `json:"reprovision,omitempty"`
	// ExpectExistingNFSWorkspace mirrors
	// runtimebroker.CreateAgentRequest.ExpectExistingNFSWorkspace: on a
	// ProvisionOnly request for an agent moved from another broker, the
	// broker confirms the workspace on its mount of the export first.
	ExpectExistingNFSWorkspace string `json:"expectExistingNfsWorkspace,omitempty"`
	// MoveReincarnationID mirrors
	// runtimebroker.CreateAgentRequest.MoveReincarnationID: a forced move's
	// reincarnation ID, sent with the fresh-agent-dir expectation.
	MoveReincarnationID string `json:"moveReincarnationId,omitempty"`
	// WorkspaceSource mirrors
	// runtimebroker.CreateAgentRequest.WorkspaceSource: "move-bundle" on a
	// bundle move's target provision leaves the workspace directory empty.
	WorkspaceSource string `json:"workspaceSource,omitempty"`
	// ResetHome and ResetHomeID mirror runtimebroker.CreateAgentRequest's
	// home reset fields: set only on a reprovision that resets the agent's
	// home (ptone/scion#7757).
	ResetHome   bool   `json:"resetHome,omitempty"`
	ResetHomeID string `json:"resetHomeId,omitempty"`
	// AsyncLaunch, LaunchID, LaunchTimeoutSeconds and LaunchKeepaliveSeconds
	// mirror runtimebroker.CreateAgentRequest's async launch fields. They are
	// set only by dispatchLaunching. LaunchTimeoutSeconds is the remaining
	// launch budget at send time.
	AsyncLaunch            bool   `json:"asyncLaunch,omitempty"`
	LaunchID               string `json:"launchId,omitempty"`
	LaunchTimeoutSeconds   int    `json:"launchTimeoutSeconds,omitempty"`
	LaunchKeepaliveSeconds int    `json:"launchKeepaliveSeconds,omitempty"`
	// ProjectPath is the local filesystem path to the project on the target runtime broker.
	// This is looked up from the project provider record for the target broker.
	ProjectPath string `json:"projectPath,omitempty"`
	// WorkspaceStoragePath is the GCS storage path for bootstrapped workspaces.
	// When set, the broker downloads the workspace from GCS instead of using ProjectPath.
	WorkspaceStoragePath string `json:"workspaceStoragePath,omitempty"`
	// WorkspaceStorageBucket is the GCS bucket holding WorkspaceStoragePath.
	// Brokers that predate it ignore it and use their own bucket setting.
	WorkspaceStorageBucket string `json:"workspaceStorageBucket,omitempty"`
	// WorkspaceDownloadMode mirrors
	// runtimebroker.CreateAgentRequest.WorkspaceDownloadMode: "signed_urls"
	// (api.WorkspaceDownloadModeSignedURLs) when the broker must bootstrap the
	// workspace through the Hub's signed-URL workspace download; empty for
	// the bucket download. Set by buildCreateRequestFor only.
	WorkspaceDownloadMode string `json:"workspaceDownloadMode,omitempty"`

	// GatherEnv indicates the broker should evaluate env completeness before starting.
	// If required keys are missing, the broker returns HTTP 202 with env requirements.
	GatherEnv bool `json:"gatherEnv,omitempty"`

	// AvailableAsNeededKeys lists the target key names of as_needed
	// environment-type secrets that the Hub filtered out of ResolvedSecrets
	// but could resolve in a second pass if the broker reports them as needed.
	// This lets the broker's autodetect consider these keys when selecting
	// auth type, closing the chicken-and-egg gap where autodetect only sees
	// already-resolved keys.
	AvailableAsNeededKeys []string `json:"availableAsNeededKeys,omitempty"`

	// RequiredSecrets contains declared secrets from the template config.
	// Passed to the broker so it can include them in env-gather requirements.
	RequiredSecrets []api.RequiredSecret `json:"requiredSecrets,omitempty"`

	// InitFirewall carries the hub's operator-authoritative egress firewall
	// policy. Set unconditionally by the send wrappers (sendCreate,
	// sendCreateWithGather) from the hub's server.hub.init_firewall config;
	// any value set earlier is overwritten. Nil sends nothing.
	InitFirewall *RemoteInitFirewall `json:"initFirewall,omitempty"`

	// PreResolvedSkills carries the Hub-registry skill references the Hub
	// resolved at dispatch, authorized as the agent's creator (#1784). The
	// broker installs these without calling the Hub's resolve endpoint (which
	// denies broker identities) and resolves only what is not covered here.
	PreResolvedSkills *ResolveSkillsResponse `json:"preResolvedSkills,omitempty"`

	// ProjectSlug is the project slug for hub-native projects.
	// When set, the broker creates the workspace at ~/.scion/projects/<slug>/
	// instead of the default worktree-based path.
	ProjectSlug string `json:"projectSlug,omitempty"`

	// InlineConfig carries the full ScionConfig provided via the Hub API's
	// config field. The broker applies this during agent provisioning,
	// enabling inline configuration without pre-existing templates.
	InlineConfig *api.ScionConfig `json:"inlineConfig,omitempty"`

	// SharedDirs contains project-level shared directory declarations.
	// Resolved by the Hub from the project record and passed to the broker
	// so it can provision host-side directories and inject volume mounts.
	SharedDirs []api.SharedDir `json:"sharedDirs,omitempty"`

	// AppSnapshot carries the bound Scion Application snapshot to mount
	// read-only into the agent container (ptone/scion#11027).
	AppSnapshot *api.AppSnapshotMount `json:"appSnapshot,omitempty"`

	// WorkspaceMode is the resolved workspace sharing mode for the project
	// (e.g. "shared", "per-agent", "worktree-per-agent"). Threaded from the
	// Hub so the broker can branch dispatch without re-deriving from labels.
	WorkspaceMode string `json:"workspaceMode,omitempty"`

	// PreviousProjectIDs are earlier IDs of the agent's project that the
	// broker may carry a git project's agent over from after a re-link
	// (see previousProjectIDs). An older broker ignores the key.
	PreviousProjectIDs []string `json:"previousProjectIds,omitempty"`

	// ProvisionCredentials carries project-scope secrets for use by core provision
	// logic (skill resolution, URI variable substitution, credential helpers).
	// These are NEVER forwarded to the agent container environment or harness scripts.
	// Populated by the Hub from project-scope secrets at dispatch time.
	ProvisionCredentials map[string]string `json:"provisionCredentials,omitempty"`
	// ExpectedRuntimeTargetID is the agent's pinned runtime target. It is set
	// only by buildCreateRequest, from any non-NULL pin, so every
	// create-shaped dispatch to a flat Runtime Broker carries it and none to
	// a legacy one does.
	ExpectedRuntimeTargetID string `json:"expectedRuntimeTargetId,omitempty"`
	// Persistence is the agent's stamped persistence (dispatchPersistence):
	// ephemeral, or empty for a persistent agent.
	Persistence api.Persistence `json:"persistence,omitempty"`
	// HomeFiles asks the broker to write small create-only files under .scion/
	// in the new agent's home directory before the harness starts (triggers
	// Stage 2 §5.4, ptone/scion#8058). Validated on both Hub and Broker via
	// api.ValidateHomeFiles; never set on start, resume, restart, or
	// reprovision.
	HomeFiles []api.HomeFile `json:"homeFiles,omitempty"`
	// GitHubTokenInstallationOnly instructs the broker to refuse host-env
	// passthrough and non-Hub config/bundle injection for blocked GitHub token
	// env keys (Stage 2 §5.1a, ptone/scion#8058).
	GitHubTokenInstallationOnly bool `json:"githubTokenInstallationOnly,omitempty"`
	// GitHubInstallationID identifies the GitHub App installation that minted
	// ResolvedEnv["GITHUB_TOKEN"], so the broker can key skill rate-limit
	// cooldowns by installation across per-create token mints (ptone/scion#2664).
	GitHubInstallationID int64 `json:"githubInstallationId,omitempty"`
	// GitSSH carries the project's verified SSH private key and pinned
	// known_hosts lines when dispatching an SSH-remote project with
	// git.project_ssh_key enabled (design §3.9.3). Omitted when nil.
	GitSSH *api.ProvisionGitSSH `json:"git_ssh,omitempty"`
	// HubVersion carries the Hub's build version token (bounded
	// version.Short()) for skew observability.
	HubVersion string `json:"hubVersion,omitempty"`
	// HubCapabilities carries the sorted list of Hub -> Broker dispatch
	// capability tokens supported by this Hub (pkg/api/capabilities.go).
	HubCapabilities []string `json:"hubCapabilities,omitempty"`
}

// ResolvedSecret represents a secret resolved by the Hub for projection into an agent container.
type ResolvedSecret struct {
	Name             string    `json:"name"`                       // Secret key name
	Type             string    `json:"type"`                       // environment, variable, file
	Target           string    `json:"target"`                     // Projection target
	Value            string    `json:"value"`                      // Decrypted secret value
	Source           string    `json:"source"`                     // Scope that provided this secret
	Ref              string    `json:"ref,omitempty"`              // External secret reference: for GCP Secret Manager the resource path "projects/123/secrets/name" (no "gcpsm:" prefix), which brokers mount as <ref>/versions/latest
	UpdatedAt        time.Time `json:"updatedAt,omitzero"`         // Hub secret last-modified timestamp
	Version          int       `json:"version,omitempty"`          // Hub secret version
	PreserveIfNewer  bool      `json:"preserveIfNewer,omitempty"`  // Preserve newer valid in-container file on resume
	RefreshWriteback bool      `json:"refreshWriteback,omitempty"` // Layer 2 key-scoped CAS auth-refresh write-back enabled
}

// RemoteAgentConfig contains agent configuration for remote creation.
type RemoteAgentConfig struct {
	Template      string   `json:"template,omitempty"`
	Image         string   `json:"image,omitempty"`
	HomeDir       string   `json:"homeDir,omitempty"`
	Workspace     string   `json:"workspace,omitempty"`
	Env           []string `json:"env,omitempty"`
	Task          string   `json:"task,omitempty"`
	CommandArgs   []string `json:"commandArgs,omitempty"`
	HarnessConfig string   `json:"harnessConfig,omitempty"` // Resolved harness config name for env-gather
	HarnessAuth   string   `json:"harnessAuth,omitempty"`   // Late-binding override for auth_selected_type
	Profile       string   `json:"profile,omitempty"`       // Settings profile for the runtime broker
	Branch        string   `json:"branch,omitempty"`        // Git branch name (defaults to agent slug if empty)

	// TemplateID is the Hub template ID for cache lookup on the Runtime Broker.
	// When provided, the Runtime Broker can use this to fetch the template
	// from the Hub and cache it locally.
	TemplateID string `json:"templateId,omitempty"`

	// TemplateHash is the content hash of the template for cache validation.
	// If the cached template's hash matches, it can be used without re-downloading.
	TemplateHash string `json:"templateHash,omitempty"`

	// HarnessConfigID is the Hub harness-config ID for cache lookup/hydration.
	// When set, the broker fetches the harness-config from the Hub's storage
	// backend instead of requiring it on the broker's local filesystem.
	HarnessConfigID string `json:"harnessConfigId,omitempty"`

	// HarnessConfigHash is the content hash of the harness-config for cache
	// validation, mirroring TemplateHash.
	HarnessConfigHash string `json:"harnessConfigHash,omitempty"`

	// GitClone specifies git clone parameters for git-anchored projects.
	// When set, the runtime broker skips workspace mounting and injects env vars
	// so sciontool can clone the repo inside the container.
	GitClone *api.GitCloneConfig `json:"gitClone,omitempty"`

	// SharedWorkspace indicates this agent should use a shared git clone
	// workspace (git-workspace hybrid mode). When true, the broker skips
	// worktree/clone creation and configures per-agent git credentials.
	SharedWorkspace bool `json:"sharedWorkspace,omitempty"`

	// SharedWorkspaceClone carries a shared-plain git project's workspace
	// clone settings (URL, default branch, full depth). Unlike GitClone it
	// never makes the broker clone into a per-agent workspace: only the
	// Kubernetes runtime uses it, to clone into an NFS-backed shared
	// workspace from the workspace-provision init container. A broker that
	// does not know the field ignores it.
	SharedWorkspaceClone *api.GitCloneConfig `json:"sharedWorkspaceClone,omitempty"`

	// GCPIdentity holds the GCP identity assignment for the agent.
	GCPIdentity *RemoteGCPIdentityConfig `json:"gcpIdentity,omitempty"`

	// ProjectPreStartHookScript is the active project pre-start hook script,
	// inlined at agent-create time. The broker writes it to
	// pre-start.d/30-project-custom before the agent starts.
	ProjectPreStartHookScript string `json:"projectPreStartHookScript,omitempty"`

	// HubAgentDefaults carries the hub's operational agent_defaults for
	// application at the broker's LOW-precedence defaults tier — deliberately
	// not folded into InlineConfig, which is a top-of-chain slot.
	HubAgentDefaults *RemoteHubAgentDefaults `json:"hubAgentDefaults,omitempty"`

	// TelemetryPolicy is the project's enforced telemetry on/off
	// (projectSettingTelemetryEnabled), sent to every broker; one older than
	// templateTiers ignores it. The broker applies it last, above the agent's config
	// and the requester's SCION_TELEMETRY_ENABLED flag (ptone/scion#4218).
	// Nil = no policy.
	TelemetryPolicy *bool `json:"telemetryPolicy,omitempty"`
}

// RemoteHubAgentDefaults carries the four limit/resource operational
// agent_defaults, plus the auto-expose-ports default, from the hub to a
// runtime broker.
//
// Only the fields that need no hub-side resolution travel here.
// default_template and default_harness_config are absent by design: the hub
// must resolve those itself so it can stamp TemplateID/TemplateHash and
// HarnessConfigID/HarnessConfigHash, and they therefore ride the existing
// AppliedConfig ladder instead.
//
// Version skew is safe by construction: a broker that predates this field
// ignores the unknown JSON key, so hub defaults simply do not apply — which is
// exactly today's behaviour. No capability negotiation is needed.
//
// Field-for-field JSON-compatible with api.HubAgentDefaults, which is the type
// the broker decodes into; TestRemoteHubAgentDefaults_WireCompatibleWithBroker
// pins that.
type RemoteHubAgentDefaults struct {
	MaxTurns        int               `json:"maxTurns,omitempty"`
	MaxModelCalls   int               `json:"maxModelCalls,omitempty"`
	MaxDuration     string            `json:"maxDuration,omitempty"`
	Resources       *api.ResourceSpec `json:"resources,omitempty"`
	AutoExposePorts *bool             `json:"autoExposePorts,omitempty"`
	Experiments     []string          `json:"experiments,omitempty"`
	// Telemetry is the hub's telemetry default (settings telemetry), sent
	// to every broker; one older than templateTiers ignores it. The broker applies it per
	// start below the agent's own config telemetry and never persists it
	// (ptone/scion#4218). It is never sent inline (dispatchTelemetry,
	// ptone/scion#4224).
	Telemetry *api.TelemetryConfig `json:"telemetry,omitempty"`
	// ImageTag is the hub-resolved image_tag (api.HubAgentDefaults.ImageTag),
	// set only when a tag applies (imageTagStateOf: a set value with
	// hub.image_tag_setting on, or the version default of a release build)
	// (withDispatchImageTag). A broker that predates it ignores it and runs
	// the images it resolves unchanged.
	ImageTag string `json:"imageTag,omitempty"`
	// ImageDigests carries the deploy-time bundled scion-* image digest map
	// (api.HubAgentDefaults.ImageDigests; ptone/scion#6858 Phase 4). Set
	// only when hub.image_digest_pinning is enabled and a valid manifest is
	// loaded (withDispatchImageDigests).
	ImageDigests map[string]string `json:"imageDigests,omitempty"`
	// CreateKSA authorizes opt-in broker KSA creation for a Hub-minted GCP
	// service account while hub.k8s_workload_identity_setup is enabled
	// (api.HubAgentDefaults.CreateKSA; ptone/scion#7966).
	CreateKSA bool `json:"createKSA,omitempty"`
	// LimitCeilings carries the Hub's operational agent_limits ceilings
	// (api.HubAgentDefaults.LimitCeilings; ptone/scion#9371). Omitted when
	// the agent_policy.limit_ceilings experiment is off or no ceilings are
	// configured.
	LimitCeilings *api.LimitCeilings `json:"limitCeilings,omitempty"`
	// MappedKubernetesServiceAccount is the Hub-managed Kubernetes
	// ServiceAccount name mapped to this dispatch's assigned GCP service
	// account (api.HubAgentDefaults.MappedKubernetesServiceAccount;
	// ptone/scion#12041). Set only for Kubernetes Runtime Brokers on GCP
	// identity mode "assign" when broker_settings maps the agent's GSA.
	MappedKubernetesServiceAccount string `json:"mappedKubernetesServiceAccount,omitempty"`
	// HomeStorage carries the Hub's live operational home_storage override
	// (api.HubAgentDefaults.HomeStorage; ptone/scion#12085). Omitted when no
	// override is configured or when homes="nfs" and hub.k8s_nfs_home is off.
	HomeStorage *api.HubHomeStorageOverride `json:"homeStorage,omitempty"`
	// ResourceCeiling carries the CPU and memory the Hub charged this
	// dispatch against its Runtime Broker's shared budget
	// (api.HubAgentDefaults.ResourceCeiling; ptone/scion#12807). Set only
	// for a dispatch admitted against a desktopBudget
	// (withDispatchResourceCeiling); a broker that advertises the
	// resourceCeiling capability refuses a resolved request above it.
	ResourceCeiling *api.ResourceCeiling `json:"resourceCeiling,omitempty"`
}

// RemoteGCPIdentityConfig holds GCP identity configuration sent from Hub to Broker.
type RemoteGCPIdentityConfig struct {
	MetadataMode string `json:"metadata_mode"`        // "block", "passthrough", "assign"
	SAEmail      string `json:"sa_email,omitempty"`   // Service account email
	ProjectID    string `json:"project_id,omitempty"` // GCP project ID

	// RequireLocalRuntime carries store.GCPIdentityConfig.RequireLocalRuntime
	// across the wire — see that field's doc comment. The JSON tag must stay
	// in sync with runtimebroker.GCPIdentityConfig's own field of the same
	// name; the two types are decoded independently (no shared Go type), so
	// nothing but the tag keeps them in step.
	RequireLocalRuntime bool `json:"require_local_runtime,omitempty"`

	// NativeCloudRun marks a create the hub decided runs on Cloud Run
	// Instances as the agent's own identity (markCloudRunNative). It is set
	// only from that dispatch's decision, never copied from the agent's
	// config, the create request or a template. The broker runs an assign
	// create natively only with it. The JSON tag must match
	// runtimebroker.GCPIdentityConfig's field of the same name.
	NativeCloudRun bool `json:"native_cloud_run,omitempty"`
}

// ReprovisionOptions are the options of a reprovision dispatch
// (AgentDispatcher.DispatchAgentReprovision). The zero value is a plain
// reprovision that keeps the agent's home.
type ReprovisionOptions struct {
	// ResetHome asks the broker to reset the agent's home: move the
	// existing home aside and compose a fresh one (a harness switch,
	// ptone/scion#7757). ResetID names the reset; the reincarnation ID.
	ResetHome bool
	ResetID   string
}

// RemoteAgentResponse is the response from creating an agent on a remote runtime broker.
type RemoteAgentResponse struct {
	Agent   *RemoteAgentInfo `json:"agent,omitempty"`
	Created bool             `json:"created"`

	// Reprovisioned mirrors runtimebroker.CreateAgentResponse.Reprovisioned:
	// set by the broker ONLY on the branch that actually ran
	// Manager.Reprovision (design §3.4 Amendment A2.2(a)). dispatchProvision treats a
	// reprovision dispatch whose final response lacks this as a failure —
	// an old broker has no such field and silently ran a plain Provision
	// instead, which must not be reported as reincarnate success.
	Reprovisioned bool `json:"reprovisioned,omitempty"`

	// HomeReset mirrors runtimebroker.CreateAgentResponse.HomeReset: set by
	// the broker only when a reprovision with ResetHome succeeded. A
	// home-resetting reprovision without it fails (an old broker ignores
	// ResetHome and keeps the home).
	HomeReset bool `json:"homeReset,omitempty"`

	// LaunchPending, LaunchID and LaunchInstanceID mirror
	// runtimebroker.CreateAgentResponse's async launch echo. LaunchPending
	// with a LaunchID equal to the request's means the broker accepted the
	// create for asynchronous launch; LaunchInstanceID is the broker process
	// that owns it.
	LaunchPending    bool   `json:"launchPending,omitempty"`
	LaunchID         string `json:"launchId,omitempty"`
	LaunchInstanceID string `json:"launchInstanceId,omitempty"`
}

// RemoteEnvRequirementsResponse is returned by the broker when env gather is needed.
// The Hub uses this to relay env requirements back to the CLI.
// SecretKeyInfo provides metadata about a required secret key.
type SecretKeyInfo struct {
	Description string `json:"description,omitempty"`
	Source      string `json:"source"`         // "harness", "template", "settings"
	Type        string `json:"type,omitempty"` // "environment" (default), "file", "on_demand"
}

type RemoteEnvRequirementsResponse struct {
	AgentID      string                   `json:"agentId"`
	Required     []string                 `json:"required"`
	HubHas       []string                 `json:"hubHas"`
	BrokerHas    []string                 `json:"brokerHas"`
	Needs        []string                 `json:"needs"`
	SecretInfo   map[string]SecretKeyInfo `json:"secretInfo,omitempty"`
	Alternatives map[string][]string      `json:"alternatives,omitempty"` // Maps canonical key in Needs to alternative key names from the same any_of group
}

// RemoteAgentInfo contains agent information from a remote runtime broker.
type RemoteAgentInfo struct {
	ID              string            `json:"id"`          // Hub UUID
	Slug            string            `json:"slug"`        // URL-safe identifier
	ContainerID     string            `json:"containerId"` // Runtime container ID
	Name            string            `json:"name"`
	Template        string            `json:"template,omitempty"`
	HarnessConfig   string            `json:"harnessConfig,omitempty"`
	HarnessAuth     string            `json:"harnessAuth,omitempty"`
	Image           string            `json:"image,omitempty"` // Resolved container image
	Runtime         string            `json:"runtime,omitempty"`
	Profile         string            `json:"profile,omitempty"`   // Settings profile used
	ProjectID       string            `json:"projectId,omitempty"` // Project ID reported by the broker
	Labels          map[string]string `json:"labels,omitempty"`    // Runtime labels reported by the broker
	Phase           string            `json:"phase,omitempty"`     // Lifecycle phase
	Activity        string            `json:"activity,omitempty"`  // Runtime activity
	Status          string            `json:"status"`              // Legacy: kept for backward compat with older brokers
	ContainerStatus string            `json:"containerStatus,omitempty"`
	RuntimeState    string            `json:"runtimeState,omitempty"`
	// Warnings mirrors runtimebroker.AgentResponse.Warnings: the broker's
	// hub-only env drop warnings (for example a broker-local TZ that was
	// ignored). Older brokers omit it.
	Warnings []string `json:"warnings,omitempty"`
	// RunID mirrors runtimebroker.AgentResponse.RunID: the run identity of
	// the runtime entry the broker created or found (ptone/scion#2550).
	// Older brokers omit it.
	RunID string `json:"runId,omitempty"`
	// HarnessConfigSource mirrors runtimebroker.AgentResponse.HarnessConfigSource:
	// which resolution branch supplied the harness-config (hub-hydrated,
	// template-bundled, broker-local, builtin, unresolved). Provenance only
	// (ptone/scion#620). Older brokers omit it.
	HarnessConfigSource string `json:"harnessConfigSource,omitempty"`
	// WorkspacePlacement mirrors runtimebroker.AgentResponse.WorkspacePlacement:
	// where the start this answers placed the agent's workspace. Empty
	// when no start resolved it (provision-only, older brokers).
	WorkspacePlacement string `json:"workspacePlacement,omitempty"`
	// ResolvedImageDigest mirrors runtimebroker.AgentResponse.ResolvedImageDigest:
	// the sha256 image digest resolved or inspected by the runtime when
	// launching the agent. Empty when unavailable or from older brokers.
	ResolvedImageDigest string `json:"resolvedImageDigest,omitempty"`
	// The broker's effective configuration (runtimebroker.AgentResponse,
	// WP1 slice 3): untrusted broker strings, validated by
	// brokerEffectiveConfigOf before the hub records them.
	TemplateHash          string                       `json:"templateHash,omitempty"`
	Harness               string                       `json:"harness,omitempty"`
	Model                 string                       `json:"model,omitempty"`
	HarnessConfigRevision string                       `json:"harnessConfigRevision,omitempty"`
	BrokerBuild           string                       `json:"brokerBuild,omitempty"`
	MaxTurns              int                          `json:"maxTurns,omitempty"`
	MaxModelCalls         int                          `json:"maxModelCalls,omitempty"`
	MaxDuration           string                       `json:"maxDuration,omitempty"`
	RunDeadline           string                       `json:"runDeadline,omitempty"`
	LimitsClampedBy       []string                     `json:"limitsClampedBy,omitempty"`
	KubernetesIdentity    *api.AgentKubernetesIdentity `json:"kubernetesIdentity,omitempty"`
}

// Server is the Hub API HTTP server.
type Server struct {
	// uploadFormMemoryForTest, when positive, replaces maxUploadTotalSize as
	// the in-memory multipart limit (uploadFormMaxMemory). Set by tests only.
	uploadFormMemoryForTest int64

	// workspaceBodyLimitForTest, when positive, replaces maxUploadTotalSize as
	// the workspace file write and upload body cap (workspaceBodyLimit). Set
	// by tests only.
	workspaceBodyLimitForTest int64

	// generalTopicWarned records project IDs whose #general ensure already
	// logged a Warn, so a space that keeps failing (it is retried on every
	// open) logs later failures at Debug. Cleared on success.
	generalTopicWarned sync.Map

	// brokerTemplateTiersWarned records broker IDs the heartbeat handler
	// already warned about for lacking the templateTiers capability, so the
	// WARN is logged once per broker per process
	// (warnBrokerWithoutTemplateTiers).
	brokerTemplateTiersWarned sync.Map

	// hubSAMappingCache holds the hub-wide Kubernetes mapping view behind
	// hubSAMappingWarnings for a short window (see gcp_sa_mapping_warnings.go).
	hubSAMappingCache hubSAMappingViewCache
	// storageCleanupWG tracks the background project and agent storage
	// removals started by project and agent deletes
	// (startProjectStorageCleanup, startAgentStorageCleanup), so tests can
	// wait for them.
	storageCleanupWG sync.WaitGroup
	// nfsOrphanUnavailableLogged ensures the daily NFS orphan directory scan
	// logs unavailability at most once while shared project storage is not
	// mounted on this Hub (ptone/scion#7932).
	nfsOrphanUnavailableLogged atomic.Bool
	// uploadSweepNilBlobsLogged ensures upload-session-sweep logs at most once
	// while no blob store is configured for chat_attachment staging cleanup
	// (ptone/scion#8654).
	uploadSweepNilBlobsLogged atomic.Bool
	// projectConfigIdentity records shared-backend projects whose
	// <ProjectRoot>/.scion/project-id names another project
	// (project_config_identity health check).
	projectConfigIdentity projectConfigIdentityState

	// startupLayer1 holds the startup values ApplySnapshot reverts to when
	// a saved Layer-1 setting is cleared (recordStartupLayer1Values).
	startupLayer1 startupLayer1Values
	// apiRateLimiter enforces per-replica Hub-wide and per-project HTTP API
	// rate limits on /api/v1/* when hub.api_rate_limits is enabled.
	apiRateLimiter *apiratelimit.Limiter
	// resolvedBranding holds the validated, immutable Hub UI branding snapshot,
	// read lock-free on web/public-settings request paths and swapped in ApplySnapshot.
	resolvedBranding atomic.Pointer[config.ResolvedBranding]
	// packageHarnessIcons holds the effective global package-supplied harness
	// badge defaults indexed by normalised harness key, guarded by s.mu.
	packageHarnessIcons map[string]packageHarnessIconDefault
	// avatarService resolves and atomically assigns stable project-wide agent avatars.
	avatarService *avatars.Service
	// artifactPackService manages dual-scope (Hub-wide and project-private)
	// HTML artifact build-pack catalogs (ptone/scion#13231).
	artifactPackService  *artifactpacks.Service
	artifactPackHandlers *artifactpacks.Handlers
	// notificationApply serializes notification channel registry rebuilds
	// (applyNotificationChannels) and guards the channels last applied.
	notificationApply notificationChannelsApplyState
	// federationApply records why the last ApplySnapshot did not install
	// the federation configuration, for the save report.
	federationApply federationApplyState
	// settingsApply is the apply lock: it serializes ApplySnapshot and
	// ApplyMaintenanceFromSnapshot and holds the revision last applied, so
	// an older snapshot never overwrites a newer one (ptone/scion#4457).
	settingsApply settingsApplyState
	// imageTagLog holds the image_tag state last logged (LogImageTag,
	// logImageTagIfChanged).
	imageTagLog imageTagLogState

	config ServerConfig
	// startupHubName is the name resolved at startup (ServerConfig.HubName,
	// from LoadGlobalConfig(serverConfigPath), else the hostname).
	// ApplySnapshot returns to it when the configured hub_name is unset.
	// See startupHubNameOrDefault. In file mode a name removed from
	// settings.yaml therefore stays in use until restart (ptone/scion#3070).
	startupHubName    string
	store             store.Store
	httpServer        *http.Server
	mux               *http.ServeMux
	mu                sync.RWMutex
	startTime         time.Time
	dispatcher        AgentDispatcher      // Optional dispatcher for co-located runtime broker
	storage           storage.Storage      // Optional storage backend for templates
	secretBackend     secret.SecretBackend // Optional secret backend
	pendingListDenied atomic.Bool          // Set once ListHeldPending fails with PermissionError
	agentTokenService *AgentTokenService   // Agent JWT token service
	userTokenService  *UserTokenService    // User JWT token service
	// downloadKeys sign skill file capability URLs (#1792); artifactViewKeys
	// sign artifact view capabilities (pkg/artifacts RouteView);
	// attachmentDeliveryKeys sign attachment delivery capabilities
	// (ptone/scion#4596). Each is a signing-ring purpose in keyring mode and
	// one fixed legacy key otherwise (capability_keys.go).
	downloadKeys           capabilityKeys
	artifactViewKeys       capabilityKeys
	artifactAppBindingKeys capabilityKeys
	artifactLinkCipher     artifacts.LinkTokenCipher
	attachmentDeliveryKeys capabilityKeys
	// portViewKeys sign page view capabilities (port_view.go): a
	// signing-ring purpose of its own in keyring mode, one fixed key of its
	// own otherwise; separate from every other key.
	portViewKeys capabilityKeys
	// githubScopeKeys HMAC-keys GitHub credential scopes (github_credential.go).
	githubScopeKeys capabilityKeys
	// githubScopeEphemeralKey is a lazily generated 32-byte per-process key used
	// if githubScopeKeys is unconfigured or cannot issue (never falls back to
	// unkeyed SHA-256). Guarded by mu.
	githubScopeEphemeralKey []byte
	// githubScopeKeyWarned ensures a failed githubScopeKeys.issue() warns once.
	githubScopeKeyWarned atomic.Bool
	// portViewClock replaces time.Now on the page view route (tests only).
	portViewClock func() time.Time

	// Track 2 trajectory segment test overrides (zero values use defaults).
	trajectoryCapturePolicyOverride func(context.Context, *store.Project) string
	trajectoryMaxSegmentRawBytes    int64
	trajectoryMaxRunRawBytes        int64
	trajectoryMaxRunSegments        int64
	trajectoryPrepareTTL            time.Duration
	trajectoryUploadURLExpiry       time.Duration
	trajectoryDownloadURLExpiry     time.Duration
	trajectoryClock                 func() time.Time
	trajectoryCommitAfterVerifyHook func(context.Context, *store.TrajectorySegment)
	trajectoryRepairSweeper         *trajectoryrepair.Sweeper

	// chatSpacesBatch sets the GET /chat/spaces rollup batch sizes; the
	// zero value uses the defaults (handlers_chat_v2.go).
	chatSpacesBatch chatSpacesBatchSizes

	// chatMemberFanout bounds the thread member fan-out; the zero value
	// uses the defaults (chat_member_fanout.go).
	chatMemberFanout chatMemberFanoutLimits

	// decisionBell coalesces and reconciles per-user Decisions bell
	// notifications (decisions_bell.go).
	decisionBell decisionBellState
	// decisionClock replaces time.Now on decision dismiss age checks (tests only).
	decisionClock func() time.Time

	// inboxSummaryFlight coalesces concurrent GET /api/v1/users/me/inbox/summary
	// requests for the same caller and query parameters (inbox_summary.go).
	inboxSummaryFlight singleflight.Group
	// inboxSourcesForTest, when set (tests only), replaces the default
	// inbox summary source list so tests can inject failing or timed-out sources.
	inboxSourcesForTest []inboxSourceEntry
	// inboxWaitingLimitForTest, when positive (tests only), overrides the
	// default waiting-agent window limit (inboxWaitingLimit).
	inboxWaitingLimitForTest int
	// inboxChatStarredScanBudgetForTest, when positive (tests only), overrides
	// the default starred-conversation scan budget (inboxChatStarredScanBudget).
	inboxChatStarredScanBudgetForTest int
	// maxProfileDecisionProjectsForTest, when positive (tests only), overrides
	// maxProfileDecisionProjects so truncation paths can be pinned without
	// seeding >200 projects.
	maxProfileDecisionProjectsForTest int
	// actionInboxMaxProjectsForTest, actionInboxScanCapForTest, and
	// actionInboxResolvedBatchForTest, when positive (tests only), override
	// action-inbox pagination and scan caps.
	actionInboxMaxProjectsForTest   int
	actionInboxScanCapForTest       int
	actionInboxResolvedBatchForTest int

	// Conduit stream grant key ring cache (conduit_grants.go); created on
	// first use behind the hub.conduit experiment.
	conduitGrantsOnce sync.Once
	conduitGrants     *conduitGrantKeys
	// conduit is the in-process conduit relay (conduit_relay.go); nil
	// unless hub.conduit was on at startup.
	conduit atomic.Pointer[conduitRuntime]
	// conduitStartFailure is set when the in-process relay failed to start
	// (SetConduitRelayStartFailure): the setting key that caused it, or ""
	// when the cause was not one setting. nil: no failure recorded.
	conduitStartFailure atomic.Pointer[string]
	// conduitDeploymentDefault overrides the compiled default of hub.conduit
	// for this deployment when non-nil (SetConduitDeploymentDefault). Set
	// once at startup after newCommandBus and before startConduit; stored
	// overrides and a malformed experiments document still take precedence.
	conduitDeploymentDefault atomic.Pointer[conduitDeploymentDefault]
	// conduitGuardEarlyResolve, when enabled by tests
	// (SetConduitEarlyResolveGuardForTest), panics if hub.conduit is
	// resolved before SetConduitDeploymentDefault has run.
	conduitGuardEarlyResolve atomic.Bool
	// conduitExternal is the hub's conduit runtime in external relay mode
	// (conduit_external.go): routing to separate relays, no relay of its
	// own. At most one of conduit and conduitExternal is set.
	conduitExternal atomic.Pointer[conduitExternalRuntime]
	// conduitEligibleRelays is the number of eligible separate relays at
	// the last check (-1: not checked yet), read by the readiness gauge.
	conduitEligibleRelays atomic.Int64
	// brokerPresenceRegistryFallbacks counts broker presence reads whose
	// conduit registry read failed and fell back to the legacy signals,
	// exported as scion.hub.broker.presence_registry_fallbacks with
	// cause=registry_read (broker_presence.go).
	brokerPresenceRegistryFallbacks atomic.Int64
	// brokerPresenceRecordReadFallbacks counts BrokerPresent broker record
	// reads that failed (the startup repair then counts the broker as
	// present), exported on the same counter with cause=broker_record_read.
	brokerPresenceRecordReadFallbacks atomic.Int64

	// triggerInstallationRoleFallbackCount counts how many times dispatchAgentAction.Authorize
	// resolved an empty agentRole on an installation-token trigger via the fire-time fallback
	// (ptone/scion#9837 §4.1).
	triggerInstallationRoleFallbackCount atomic.Int64
	// conduitStreamRenewer is the renewal path of relay-held streams
	// (conduit_renewal.go); nil until StartConduitExternal installs it.
	conduitStreamRenewer atomic.Pointer[conduitStreamRenewer]
	// conduitAuthz re-checks the user streams this node owns (nil while
	// no relay runs); conduitAuthzMetrics is its counter.
	conduitAuthz        atomic.Pointer[conduitStreamAuthz]
	conduitAuthzMetrics atomic.Pointer[conduitStreamAuthzMetrics]
	// conduitOpenRefusedMetrics counts user stream opens refused before
	// any grant is minted (scion.hub.conduit.stream_open_refused).
	conduitOpenRefusedMetrics atomic.Pointer[conduitOpenRefusedMetrics]
	// conduitScopeOfTest, when set (tests only, never in production),
	// replaces conduitScopeFor in the open mint (conduitScopeOf).
	conduitScopeOfTest conduitScopeFunc
	// conduitRouteCanRenewTest, when set (tests only, never in production),
	// replaces conduitRouteCanRenew's decision.
	conduitRouteCanRenewTest conduitRouteRenewFunc
	conduitBrokerRevoke      atomic.Pointer[conduitBrokerRevoker] // broker session re-check (conduit_broker_revoke.go)
	// portProxyMetrics counts agent port proxy events
	// (port_proxy_metrics.go); nil until SetPortProxyMetrics.
	portProxyMetrics atomic.Pointer[portProxyMetrics]
	// portViewMetrics counts page view outcomes (port_view_metrics.go);
	// nil until SetPortViewMetrics.
	portViewMetrics atomic.Pointer[OTelPortViewMetrics]
	// conduitRefreshMetrics counts agent AuthRefresh outcomes
	// (conduit_agent_refresh.go); nil until SetConduitAgentRefreshMetrics.
	conduitRefreshMetrics atomic.Pointer[OTelConduitAgentRefreshMetrics]
	// conduitIngressDrainMetrics counts failed drain calls of a
	// terminating hub ingress (conduit_ingress_drain.go); nil until
	// SetConduitIngressDrainMetrics.
	conduitIngressDrainMetrics atomic.Pointer[OTelConduitIngressDrainMetrics]
	// chatSearchMetrics records hub_chat_search_duration_seconds
	// (chat_search_bound.go); nil until SetChatSearchMetrics.
	chatSearchMetrics atomic.Pointer[OTelChatSearchMetrics]
	// chatSearchGate bounds concurrent chat searches (chat_search_bound.go),
	// built on first use from the config and the web chat store's backend.
	chatSearchGateOnce sync.Once
	chatSearchGate     *searchGate
	// importFetchGate bounds concurrent remote import fetches hub-wide
	// (import_fetch_bound.go), built on first use from ServerConfig.
	importFetchGateOnce sync.Once
	importFetchGate     *importFetchGate
	// conduitBrokerRPCMetrics counts routed broker requests that fell back
	// because of a hub-side fault (conduit_broker_routed_metrics.go); nil
	// until SetConduitBrokerRPCMetrics.
	conduitBrokerRPCMetrics atomic.Pointer[OTelConduitBrokerRPCMetrics]
	// conduitBrokerIncarnationMetrics counts broker sessions closed with
	// 4409 superseded_incarnation and broker incarnation flaps
	// (conduit_broker_incarnation.go); nil until
	// SetConduitBrokerIncarnationMetrics.
	conduitBrokerIncarnationMetrics atomic.Pointer[OTelConduitBrokerIncarnationMetrics]
	// conduitAuthzBindMu guards conduitAuthzUnbind, which releases the
	// re-check's binding to the current event publisher.
	conduitAuthzBindMu sync.Mutex
	conduitAuthzUnbind func()
	// conduitGrantKeysBindMu guards conduitGrantKeysUnbind, which releases
	// the grant key change subscription (conduit_grant_notify.go).
	conduitGrantKeysBindMu   sync.Mutex
	conduitGrantKeysUnbind   func()
	listCursorSealer         *listCursorSealer       // AEAD sealer for authorizedList's opaque pagination cursors (ptone/scion#2124)
	uatService               *UserAccessTokenService // User access token service
	inviteService            *InviteService          // Invite code service
	oauthService             *OAuthService           // OAuth service for CLI authentication
	authConfig               AuthConfig              // Unified auth configuration
	brokerAuthService        *BrokerAuthService      // Broker HMAC authentication service
	auditLogger              AuditLogger             // Audit logger for security events
	metrics                  MetricsRecorder         // Metrics recorder for broker auth
	controlChannel           *ControlChannelManager  // WebSocket control channel for runtime brokers
	portTunnels              *PortTunnelManager      // Agent-held port-forward tunnels
	authzService             *AuthzService           // Authorization service for policy evaluation
	devLocalAuthority        atomic.Bool             // Whether dev-local authority is admitted (set at New from DevAuthToken != "")
	events                   EventPublisher          // Event publisher for real-time SSE updates
	conversationFeed         *eventfeed.Feed         // Stateless long-poll conversation feed engine
	commandBus               CommandBus              // Inter-node dispatch signal bus (nil-safe; nil = no-op)
	notificationDispatcher   *NotificationDispatcher // Notification dispatcher for agent status events
	lifecycleHookEvaluator   *LifecycleHookEvaluator // Lifecycle hook evaluator for agent phase transitions
	haltedDispatches         sync.WaitGroup          // Test handle: in-flight onAgentHalted dispatches; not drained on shutdown
	thirdPartyStopDispatches sync.WaitGroup          // Test handle: in-flight notifyThirdPartyLifecycleAction dispatches; not drained on shutdown

	// delegationAdoptionCommitHook, when set, runs after authorization and
	// before the delegation-adoption commit transaction. Tests use it to
	// change state between the admin check and the commit.
	delegationAdoptionCommitHook func()
	// delegationAdoptionHopHook, when set, runs before each hop of a
	// delegation-adoption commit inside the transaction; an error fails the
	// commit. Tests use it to inject a write failure.
	delegationAdoptionHopHook func(i int) error
	// delegationAdoptionInitiatorKindHook, when set, replaces the mapping
	// from a request's identity and credential kind to the recorded
	// initiator credential kind in the delegation-adoption admin gate.
	// Tests use it to check the request credential kind on its own.
	delegationAdoptionInitiatorKindHook func(identity Identity, kind CredentialKind) string
	// reconcile op executor (seam): defaults to executeDispatch;
	// Phase 3/4 supply the real local-tunnel ops; tests override for exactly-once.
	execDispatch      func(ctx context.Context, d store.BrokerDispatch) (string, error)
	reconcileMu       sync.Mutex
	reconcileRunning  map[string]bool          // brokerID -> async drain goroutine active
	reconcilePending  map[string]bool          // brokerID -> re-drain requested while active
	brokerMessageSems map[string]chan struct{} // brokerID -> bounded concurrency for op "message"
	maintenance       *MaintenanceState        // Runtime maintenance mode state
	hubID             string                   // Unique hub instance ID for secret namespacing
	instanceID        string                   // Unique per-process ID (uuid); affinity key for broker dispatch
	embeddedBrokerID  string                   // Broker ID when running in hub+broker combo mode
	// profileRefs counts built-in profile references for the co-located
	// broker's settings overlay (ptone/scion#5113; profile_references.go).
	profileRefs profileReferences
	// embeddedBrokerPending is non-nil while a co-located broker is expected
	// (ExpectEmbeddedBroker) but has not yet registered; it is closed when
	// registration succeeds or fails. embeddedBrokerRegErr records a failed
	// co-located registration so callers can report it distinctly.
	embeddedBrokerPending chan struct{}
	embeddedBrokerRegErr  string
	// embeddedFlat records the co-located flat Runtime Broker instances
	// (several may share this process, ptone/scion#3272): the activated
	// Runtime Broker IDs, each instance's refusal by instance key, and the
	// instance keys startup expects an outcome for before releasing
	// waiters (ExpectEmbeddedFlatInstances).
	embeddedFlatIDs      map[string]bool
	embeddedFlatByKey    map[string]string // instance key -> activated Runtime Broker ID
	embeddedFlatFailures map[string]string
	embeddedFlatOutcomes map[string]bool
	embeddedFlatExpected []string

	// inProcessPluginBrokers holds the ids of the message-broker plugin
	// records this process provisioned itself (RegisterInProcessPluginBroker).
	// The test admin tier admits those ids; it never trusts a stored
	// attribute such as a label.
	inProcessPluginBrokers map[string]bool
	// statelessEmbeddedBroker is true when the embedded broker identity is a
	// replica-independent API adapter rather than a process-owned control channel.
	statelessEmbeddedBroker bool
	runtimeReloadFunc       func() bool        // Callback to reload the co-located broker runtime; returns true if swapped
	workstation             bool               // True when running in workstation (non-production) mode
	scheduler               *Scheduler         // Unified scheduler for recurring tasks
	actions                 actionRegistry     // Fire-core action registry (firecore_action.go)
	cleanupOnce             sync.Once          // Ensures CleanupResources runs only once
	cleanupStarted          bool               // Guarded by mu; set in CleanupBackgroundResources snapshot to block late setters
	ctx                     context.Context    // Server-lifetime context; cancelled on Shutdown
	ctxCancel               context.CancelFunc // Cancels ctx

	// shutdownMark is the "shutting down" mark (BeginShutdown,
	// ptone/scion#5054): /readyz fails, new requests are refused and
	// streams end before any listener or background service stops.
	shutdownMark shutdownState
	// shutdownHooks are the optional shutdown seams cmd sets
	// (SetShutdownHooks); zero value: today's behaviour.
	shutdownHooks ShutdownHooks
	// conduitShutdownGrace is server.hub.conduit.shutdown_grace when set
	// (SetConduitShutdownGrace), so every relay shutdown path caps the
	// GoAway drain deadline the same way (ptone/scion#5105 timing).
	conduitShutdownGrace    time.Duration
	conduitShutdownGraceSet bool

	// agentPTYMu guards agentPTYClosing, agentPTYSessions, and agentPTYWG so
	// shutdownConduitRelay can close and wait (bounded by ptyLeafFlushTimeout)
	// for direct hub PTY leaf bridges (runAgentPTY) to flush their WS 4503
	// close frames before exit. Added only under agentPTYMu while
	// !agentPTYClosing; waited on only after agentPTYClosing is set under the
	// same mutex.
	agentPTYMu       sync.Mutex
	agentPTYClosing  bool
	agentPTYSessions map[*agentPTYUpstream]struct{}
	agentPTYWG       sync.WaitGroup

	// brokerWork admits and joins broker connection work (connect,
	// disconnect, reconcile and notification drains), so shutdown stops
	// it before the store closes (broker_work.go, ptone/scion#4869).
	brokerWork brokerWorkTracker

	// startupStorageWork admits, cancels, and joins background startup and
	// storage-migration notice goroutines (cloned project identity alignment,
	// project config identity ensure, legacy provision promotion, and storage
	// migration notice planning) before the audit writer and store close
	// (startup_work.go, ptone/scion#11573).
	startupStorageWork startupWorkTracker

	// scheduledDetachedFires admits and joins recurring detached fires (wake
	// and exec, ptone/scion#7734), which run off the schedule evaluator loop
	// (executeSchedule). Admission closes when the hub stops its dispatch
	// producers; the background teardown joins them, bounded by
	// scheduledDetachedFireStopGrace.
	scheduledDetachedFires brokerWorkTracker
	// runningDetachedFires are the recurring detached fires in flight, so
	// shutdown can record the outcome of one it gave up waiting for.
	runningDetachedFires detachedFireRuns

	// dispatchedMarks reconciles message rows whose broker dispatch succeeded
	// but whose synchronous MarkMessageDispatched retries exhausted during a
	// store stall (ptone/scion#7495).
	dispatchedMarks dispatchedMarkReconciler
	// manualScheduleRuns tracks schedule IDs with an in-flight manual "Run now"
	// request on this replica to prevent concurrent double-fires.
	manualScheduleRunsMu sync.Mutex
	manualScheduleRuns   map[string]struct{}

	// execRuns tracks scheduled exec runs in flight on this replica
	// (ptone/scion#7883): the inline fires up to exec-start and the
	// detached trackers that poll exec-status. Admission closes when the
	// hub stops its dispatch producers; the teardown cancels what is still
	// running without recording an outcome, so the sweeper records the real
	// one after a restart.
	execRuns scheduledExecRunTracker
	// commandRuns tracks human-approved command runs in flight on this replica
	// (ptone/scion#9278): bounded slots and shutdown gate.
	commandRuns commandRunTracker
	// commandRunLauncher optionally overrides the post-commit approval handoff
	// in tests; nil uses s.EnqueueCommandRun.
	commandRunLauncher CommandRunLauncher
	// mcpAuthBrokerClient optionally overrides the broker client for MCP client
	// auth operations in tests; nil uses the server's dispatcher broker client.
	mcpAuthBrokerClient mcpauth.BrokerClient
	// mcpAuthStartGraceOverride optionally overrides mcpAuthStartGraceWindow in tests.
	mcpAuthStartGraceOverride time.Duration
	// scheduledExecLimiterOnce creates scheduledExecAuthoringLimiter, the
	// per-principal exec authoring rate limiter.
	scheduledExecLimiterOnce      sync.Once
	scheduledExecAuthoringLimiter *keysRateLimiter

	// autoSuspend is the auto-suspend worker the stalled-detection and
	// idle-suspend sweeps hand eligible agents to (auto_suspend_worker.go).
	autoSuspend    autoSuspendWorker
	autoSuspending autoSuspendTracker

	// autoWakeWork admits and joins background auto-wakes, and autoWakes
	// holds the one in flight per agent (auto_wake.go, ptone/scion#7826).
	autoWakeWork brokerWorkTracker
	autoWakes    autoWakeRuns

	// hubInstanceRegistryStop stops this process's hub-instance registry
	// loop and records its clean stop; set by startHubInstanceRegistry,
	// taken (and cleared) by stopHubInstanceRegistry. Guarded by mu.
	hubInstanceRegistryStop *hubInstanceRegistryStop

	// userScopedDataSweepDone is closed when the startup sweep of deleted
	// users' user-scope data ends (startUserScopedDataSweep).
	userScopedDataSweepDone <-chan struct{}

	// userDeletionLocks holds one *sync.Mutex per forced user deletion
	// this process is reconciling (userDeletionLock, ptone/scion#2143).
	userDeletionLocks sync.Map
	// userDeletionWork admits and joins background user-deletion reconcile
	// goroutines (kickUserDeletion and noteUserDeletionAgentFinished) so
	// shutdown drains them before the store closes (ptone/scion#8679).
	userDeletionWork mutationAuditTracker

	// auditWriter is the bounded asynchronous writer under the decision
	// log; decisionAuditLogger is Decide's audit emitter (P1). Both are set
	// in New and never replaced.
	auditWriter         *asyncwrite.Writer[logging.AsyncRecord]
	decisionAuditLogger *decisionAuditLogger
	// auditWriterHandler is the async slog handler over auditWriter. The
	// converted broker audit events (P4 slice 1) emit through a SlogSink
	// over it (wireBrokerAuditEnvelopes). Set in New, never replaced.
	auditWriterHandler slog.Handler
	// mutationAuditWork admits and joins async emitMutationAudit writes so
	// CloseAuditWriter drains them before the store closes (ptone/scion#8111).
	mutationAuditWork mutationAuditTracker
	// mutationAuditDrops counts best-effort mutation audit records dropped by
	// recordMutationAudit, labelled by bounded reason, and mirrors them to an
	// optional OTel counter wired via SetMutationAuditMetrics.
	mutationAuditDrops mutationAuditDropCounts
	// mutationAuditWriteTimeout overrides auditWriteTimeout when > 0 (tests only).
	mutationAuditWriteTimeout time.Duration

	// cloudLoggingHealth reports the direct Cloud Logging path for the
	// cloud_logging /healthz key (P2). Injected by cmd only when a Cloud
	// handler is configured; nil means the key is absent.
	cloudLoggingHealth atomic.Pointer[func() string]

	// githubWebhookNoSecretWarnOnce ensures the "no webhook secret configured"
	// rejection is logged at most once per process, so a hub being repeatedly
	// probed on the GitHub webhook endpoint does not fill its log.
	githubWebhookNoSecretWarnOnce sync.Once
	// jiraWebhookNoSecretWarnOnce ensures the Jira "no webhook secret configured"
	// rejection is logged at most once per process.
	jiraWebhookNoSecretWarnOnce sync.Once

	// startupGitHubAppPrivateKey records whether GitHubAppConfig.PrivateKey
	// was populated at server startup (env/config). githubAppPrivateKeyFromSecret
	// (guarded by mu) is set true when a key is uploaded via the Admin API in
	// this process so status reporting can distinguish an active configured key
	// from an in-memory cache of the uploaded hub secret.
	// githubAppKeyOverrideWarned gates the one-time override warning log before
	// doing any secret-metadata lookup. githubAppScheduleMu serializes
	// syncGitHubAppHealthCheckSchedule (acquired before mu).
	startupGitHubAppPrivateKey    bool
	githubAppPrivateKeyFromSecret bool
	githubAppKeyOverrideWarned    atomic.Bool
	githubAppScheduleMu           sync.Mutex

	logQueryService         logQuerier                                                      // Cloud Logging query service (nil = disabled)
	logQueryAdapter         logQuerier                                                      // log query adapter client (nil = none configured); handlers read both through logQuery()
	metricsDashboard        *MetricsDashboardService                                        // Cloud Monitoring metrics dashboard (nil = disabled); guarded by mu
	metricsDashboardFactory func(context.Context, string) (*MetricsDashboardService, error) // nil = NewMetricsDashboardService; overridden in tests

	// Telegram link service for code-based account linking (nil = disabled)
	telegramLinkService *TelegramLinkService

	// Discord link service for code-based account linking (nil = disabled)
	discordLinkService *DiscordLinkService

	// Teams link service for code-based account linking (nil = disabled)
	teamsLinkService *TeamsLinkService

	// Slack link service for code-based account linking (nil = disabled)
	slackLinkService *SlackLinkService

	// Plugin manager for broker integration admin API (nil = no integrations)
	pluginManager IntegrationManager
	// healthIntegrationFlights holds the running health summary query of
	// each plugin, shared by concurrent summaries (see
	// integrationHealthQuery), so a hung plugin has at most one query
	// running. Guarded by healthIntegrationMu.
	healthIntegrationMu      sync.Mutex
	healthIntegrationFlights map[string]*integrationHealthFlight

	// Web chat store for webchat_* tables (thread prefs, chat threads, etc.) — nil = disabled.
	// webChatStoreInitializing is true while startup has committed to
	// initializing the store (ExpectWebChatStore) and SetWebChatStore /
	// WebChatStoreInitFailed has not completed yet. Guarded by mu.
	webChatStore             WebChatStore
	webChatStoreInitializing bool

	// dispatcherPending is non-nil while startup has committed to configuring
	// an agent dispatcher (ExpectDispatcher) and SetDispatcher has not yet
	// installed one; it is closed when SetDispatcher installs a non-nil
	// dispatcher or when the server begins shutting down. Guarded by mu.
	dispatcherPending chan struct{}

	// chatRetention is the chat message retention wiring (chat_retention.go).
	chatRetention chatRetentionState

	// decisionRetention is the settled-decision retention wiring (decision_retention.go).
	decisionRetention decisionRetentionState

	// Artifact store for the artifact_* tables (pkg/artifacts) — nil = artifacts unavailable.
	// artifactStoreState tracks whether startup is still initializing the store
	// (ExpectArtifactStore) or failed to initialize it (ArtifactStoreInitFailed),
	// guarded by mu.
	artifactStore      artifacts.Store
	artifactStoreState artifactStoreState
	artifactHTMLCoord  *artifacthtml.Coordinator
	artifactAppDisp    *artifactapps.Dispatcher
	// artifactBlobSweeper keeps the blob sweep's position between passes
	// of the artifact maintenance loop (its only user).
	artifactBlobSweeper artifacts.BlobSweeper
	// artifactAttachmentRetirer keeps the attachment retirement's position
	// between passes of the artifact maintenance loop (its only user).
	artifactAttachmentRetirer artifacts.AttachmentRetirer

	// Attachment file store for chat attachments (W7). Nil = attachments disabled.
	// HA limitation: LocalDiskAttachmentStore is single-node only; see attachments.go.
	attachmentStore AttachmentStore
	// attachmentRetention paces the attachment retention sweep inside the
	// artifact maintenance loop (attachments_retention.go).
	attachmentRetention attachmentRetention
	// backfillAttachmentsRunning prevents concurrent legacy attachment backfill
	// runs on the same hub instance (ptone/scion#4600).
	backfillAttachmentsRunning atomic.Bool

	// Presence manager for in-memory user presence tracking (nil = disabled).
	// Single-node only; see design §4.5 HA limitation.
	presenceManager *PresenceManager

	// Ephemeral in-memory server-side throttle for chat typing indicators.
	typingThrottler *webchat.TypingThrottler

	// Scion-wide user presence area (ptone/scion#12774).
	presenceOnce     sync.Once
	presenceService  *hubpresence.Service
	presenceHandlers *hubpresence.Handlers

	// Quota enforcement service (Permissions Phase 2B). Nil-safe — callers
	// must nil-check before invoking; nil means quota enforcement is disabled.
	quotaService *QuotaService

	// B3-B6 boundary services — nil-safe; nil means boundary features are disabled.
	previewService      *PreviewService      // B3 preview engine
	governanceService   *GovernanceService   // B5 transactional governance
	capabilitiesService *CapabilitiesService // B6 capabilities computation

	// RS1: Bounded domain service for project membership and ownership mutations.
	membershipService *ProjectMembershipService

	// RS3: Bounded domain service for project deletion.
	deletionService *ProjectDeletionService

	// Per-sender token-bucket limiter for the chat send paths (#1054).
	// Set once in New and read without the lock; nil-safe.
	chatSendLimiter *chatSendLimiter

	// Per-user rate and concurrency limiter for GET /api/v1/chat/dms (#10481).
	// Set once in New and read without the lock; nil-safe.
	chatDMsLimiter *chatDMsLimiter

	// Per-pair sliding-window limiter for agent @mention fan-out loop/storm
	// protection. Set once in New and read without the lock; nil-safe.
	mentionPairLimiter *mentionPairLimiter

	// Independent token-bucket limiters for the agent-keys operation
	// (task 2.2, .design/agent-keys-contract.md "Concrete defaults"):
	// keysPrincipalLimiter is keyed per authenticated principal+project,
	// keysTargetLimiter is keyed per target agent. Both must allow a
	// request; they are separate from chatSendLimiter's aggregate DM
	// allowance (keys must not charge or evade it) and are shared by the
	// /keys routes. Set once in New and read without the lock; nil-safe.
	// In-memory and per-Hub instance, not a distributed quota service (contract §5): N Hub
	// replicas behind a load balancer allow N times the configured rate in
	// aggregate, and a Hub restart resets both buckets to full.
	keysPrincipalLimiter *keysRateLimiter
	keysTargetLimiter    *keysRateLimiter

	// Dedicated per-replica token-bucket rate limiter for live System One
	// message-policy /test evaluations (30/min, burst 30, keyed by verified
	// principal type+ID and resolved project ID; consumer-design §5.3).
	// CEL-only and synthetic-judgment /test requests do not consult it.
	// Reuses keysRateLimiter (10 min idle TTL; 10,000-bucket LRU-half cap);
	// in-memory and per Hub replica (N replicas allow N*30/min aggregate).
	messagePolicyTestLimiter *keysRateLimiter
	// reactionWriteLimiter bounds per-actor reaction writes (60/min, design §3.2).
	reactionWriteLimiter *keysRateLimiter

	// Standalone System One evaluation limiters and OTel metrics
	// (ptone/scion#10138, design §§4.9, 4.10, D4–D5):
	//   - per caller (principal type + ID + project): 30/min, burst 10
	//   - per project standalone total: 60/min
	//   - per project standalone concurrency: 1 per Hub replica
	systemOneEvalCallerLimiter     *keysRateLimiter
	systemOneEvalProjectLimiter    *keysRateLimiter
	systemOneEvalConcurrency       *systemOneEvalConcurrencyLimiter
	systemOneEvalRefusalLogLimiter *keysRateLimiter
	systemOneEvalMetrics           atomic.Pointer[OTelSystemOneEvaluateMetrics]
	systemOneBatchReverts          *systemoneruntime.BatchRevertStore
	systemOneBatchMetrics          atomic.Pointer[OTelSystemOneBatchMetrics]

	// In-memory idempotency cache for chat message sends (#1055).
	// Keyed by senderID:idempotencyKey with a 5-minute TTL.
	chatIdempotency *ChatIdempotencyCache

	// Channel registry for external notification delivery (nil = disabled)
	channelRegistry *ChannelRegistry

	// Transport token minter for agent outbound auth (nil = transport auth disabled)
	transportMinter   TransportTokenMinter
	transportAudience string
	transportMode     string

	// platformAuthSA is the configured platform/transport auth service
	// account email, if any. The hub does not create or authenticate user
	// accounts for this identity (see isReservedPlatformIdentity). Empty
	// when no transport service account is configured, which leaves that
	// check inert.
	platformAuthSA string

	// testIdentities is the state of hub-issued test identities
	// (handlers_test_identities.go).
	testIdentities testIdentityState
	// testIdentityWeb is the test identity web session state (WS1): the
	// marker cookie codec built from the hub-local key, fixed in New.
	testIdentityWeb testIdentityWebState
	// proxyDrivers is the normalized auth.proxy.driverPrincipals set (WS2),
	// fixed in New. Empty unless the hub is in proxy auth mode.
	proxyDrivers driverPrincipalSet
	// workloadIssuer is the workload-bound issuer delegation state
	// (test_identity_workload_issuer.go), fixed at startup. Nil when no
	// workload issuer is configured.
	workloadIssuer *workloadIssuerAuthenticator

	// testAdminGate is the immutable test admin tier gate captured by New
	// (test_admin_gate.go). It has no setter: testAdminTierEnabled reads
	// only this value.
	testAdminGate testAdminGate

	// testMode is the immutable resolved --test-mode level captured by New
	// (test_mode.go).
	testMode testModeState

	// testAdminWeb is the immutable admin-kind web session switch captured
	// by New (test_admin_web_sessions.go).
	testAdminWeb testAdminWebState

	// offlineAdmin is the immutable offline hub-admin delegation switch
	// captured by New (test_identity_offline_admin_delegation.go).
	offlineAdmin offlineAdminState

	// testAdminIssuance is the state of admin-kind test identity issuance
	// (handlers_test_admin_identities.go).
	testAdminIssuance testAdminIssuanceState
	// testAdminAudit is the synchronous, level-independent stdout writer
	// for test admin tier events (test_admin_audit_sink.go).
	testAdminAudit *testAdminAuditSink
	// testAdminPolicyClassified is true when New found the test-admin
	// policy classification complete (TestAdminPolicyComplete) on a hub
	// running an admin level. Admin-tier workload delegation scopes need it
	// (workloadAdminScopeAvailable). Set once in New.
	testAdminPolicyClassified bool

	// signingKeySources records the source label of each signing key
	// resolved at startup (signingKeySource). Labels only, never keys.
	signingKeySourcesMu sync.Mutex
	signingKeySources   map[string]string

	// signingKeyBootstrapOnce snapshots once per Server instance whether no
	// hub signing keys existed yet before ensureSigningKey generated any
	// (genuine first boot). Cached so subsequent signing-key initializations
	// during the same first boot still see first-boot status.
	signingKeyBootstrapOnce    sync.Once
	signingKeyInitialBootstrap bool

	// signingNotReadyLogged is set once /readyz has logged that the
	// keyring's signing ring cannot issue (signingNotReadyReason).
	signingNotReadyLogged atomic.Bool
	// cipher is the shared encryption object for stored backups
	// (ptone/scion#1530 §5; ServerConfig.ValueCipher). Never nil after New.
	cipher *secret.ValueCipher
	// encryptionAudit is the startup encryption audit (ptone/scion#1530
	// §5), written once in New and read by readiness and the backup
	// writers' overwrite guard.
	encryptionAudit   EncryptionAudit
	encryptionAuditMu sync.RWMutex

	// OIDC identity provider (nil = OIDC IdP disabled)
	oidcKeyManager       *OIDCKeyManager
	oidcIssuerURL        string
	oidcTokenRateLimiter *GCPTokenRateLimiter // per-agent rate limiter for OIDC identity token requests
	oidcTokenLifetime    time.Duration        // validity duration for OIDC identity tokens
	// oidcHandlers serves the OIDC endpoints over a live view of this
	// server (deps_oidckeys.go); set in New before registerRoutes.
	oidcHandlers *OIDCHandlers

	// authRefreshHandler serves POST /api/v1/agents/{id}/auth-refresh/{key}
	// (ptone/scion#13098, deps_authrefresh.go); set in New before registerRoutes.
	authRefreshHandler *authrefresh.Handler

	// pricingProvider caches the compiled pricing.Resolver built from embedded
	// snapshots plus Hub DB overrides and aliases; pricingHandlers serves the
	// /api/v1/admin/pricing/* endpoints (ptone/scion#9266).
	pricingOnce     sync.Once
	pricingProvider *hubpricing.Provider
	pricingHandlers *hubpricing.Handlers

	// usageQuotaHandlers serves the /api/v1/admin/quota-weights endpoint
	// behind tokenomics.operational_quotas (ptone/scion#13114).
	usageQuotaOnce     sync.Once
	usageQuotaHandlers *usagequota.Handlers

	// delegateHandlers serves the personal live-agent delegate API behind
	// hub.voice_mode (ptone/scion#12181).
	delegateOnce     sync.Once
	delegateHandlers *hubdelegate.Handlers

	// GCP token generator for agent identity (nil = GCP identity disabled)
	gcpTokenGenerator GCPTokenGenerator

	// GCP IAM admin for minting service accounts (nil = minting disabled)
	gcpIAMAdmin GCPServiceAccountAdmin
	// Short-lived cache (60s) of roles/iam.workloadIdentityUser members per
	// minted GSA email for the per-account status view (ptone/scion#7968).
	wiRoleMembersCache wiRoleMembersCache

	// Caller-permission checker for the agent service-account assignment
	// surface, and the mode gating whether it is consulted. Both are ALWAYS
	// set explicitly in NewServer — nil is a wiring bug and denies, it is not
	// a way to switch the check off. Turning the check off is done by
	// installing store.NewDisabledCallerPermissionChecker, which is a value
	// somebody has to construct and pass. See saAssignCheckerFor.
	saAssignChecker   store.CallerPermissionChecker
	saAssignCheckMode string
	// saProjectProbe and saProjectProbeHubProject are set by
	// SetSAProjectAccessProbe under s.mu; see saProjectAccessWarning.
	saProjectProbe           SAProjectAccessProbe
	saProjectProbeHubProject string
	// denyUnknownFailOpen is written with saAssignCheckMode under s.mu
	// (applyGCPIAMSettingsLocked) and read lock-free by the checker.
	denyUnknownFailOpen atomic.Bool
	// saAssignCheckDiag is set while the assignment check cannot run because
	// the hub's identity lacks the access it needs, and cleared once a
	// check call succeeds or the check stops being enforced. Updated only
	// by NoteSAAssignCheckCall. Shown on the admin health summary.
	saAssignCheckDiag atomic.Pointer[saAssignCheckDiagnostic]
	// observabilityExport is the startup state of the hub's own metrics
	// and trace exporters (SetObservabilityExportStatus); nil until set.
	// Shown read-only in the admin settings view.
	observabilityExport atomic.Pointer[hubexport.Status]
	// gcpIAMStartup is the deploy-time pair of GCP permission-check
	// settings, resolved once in New. A stored value that is absent or
	// cannot be used resolves to it (resolveGCPIAMSettings).
	gcpIAMStartup gcpIAMSettings
	// gcpIAMApproved is the transition a guarded write on this replica has
	// admitted for the next ApplySnapshot (approveGCPIAMTransition).
	gcpIAMApproved *gcpIAMTransition
	// gcpIAMLastRefusal identifies the last refused reload that was
	// recorded (recordGCPIAMRefusal), so it is recorded once.
	gcpIAMLastRefusal string

	// The same pair for the lifecycle-hook execution-identity surface. A
	// SEPARATE field rather than a shared one, deliberately: the two surfaces
	// degrade differently when the check is off (agent assign falls back to
	// policy-gated, hook identity falls back to ungated), so an operator must
	// be able to reason about — and eventually enable — them independently.
	// Sharing one field would make that impossible and would hide the
	// difference behind a single innocuous-looking setting.
	hookIdentityChecker   store.CallerPermissionChecker
	hookIdentityCheckMode string

	// hookFireLimiter rate limits fire-time actAs refusal audit records per
	// lifecycle hook (hookFireActAsAudit); created on first use.
	hookFireLimiter     *hookRefusalLimiter
	hookFireLimiterOnce sync.Once

	// userSecretWithheldLimiter rate limits the runtime read's Warn of a
	// user secret withheld by authorization; created on first use.
	userSecretWithheldLimiter     *hookRefusalLimiter
	userSecretWithheldLimiterOnce sync.Once

	// GCP token rate limiter (nil = no rate limiting)
	gcpTokenRateLimiter *GCPTokenRateLimiter

	// GCP token metrics tracker (nil = disabled)
	gcpTokenMetrics GCPTokenMetricsRecorder

	// GitHub App extra-read token mint metrics (always initialized by New).
	githubExtraReadMetrics *GitHubExtraReadMetrics

	// gs:// link fetch endpoint (/api/v1/gcs/object; no per-SA client cache —
	// a fresh token and client are minted/built per request).
	// gcsLinkBaseTransport is the one shared, credential-free base transport
	// every per-request client's oauth2.Transport wraps.
	// gcsLinkRateLimiter enforces the per-viewer rate limit; gcsLinkSem is
	// the process-wide concurrency semaphore. gcsLinkSourceFactory overrides
	// gcsObjectSourceFor in tests (nil in production).
	// gcsLinkRequestDeadlineOverride shortens the whole-request deadline
	// (gcsLinkRequestDeadline, which also bounds the mint and the response
	// write — see handleGCSObject steps 10 and 13) in tests; zero in
	// production, meaning "use the constant". gcsLinkEndpointOverride points
	// gcsObjectSourceFor's *storage.Client at a fake GCS server in tests;
	// empty in production, meaning "use the real GCS endpoint". The feature
	// itself is gated on gcpTokenGenerator != nil (step 1).
	gcsLinkBaseTransport           *http.Transport
	gcsLinkRateLimiter             *GCPTokenRateLimiter
	gcsLinkSem                     chan struct{}
	gcsLinkSourceFactory           gcsSourceFactory
	gcsLinkRequestDeadlineOverride time.Duration
	gcsLinkEndpointOverride        string

	// Database connection-pool / notify metrics recorder (P0-5). Defaults to a
	// disabled no-op recorder; SetDBMetrics wires a real exporter. Drives the
	// connection-pool sampler started in StartBackgroundServices.
	dbMetrics dbmetrics.Recorder

	// Broker dispatch metrics recorder (B5-2). Defaults to a disabled no-op
	// recorder; SetDispatchMetrics wires a real exporter.
	dispatchMetrics dispatchmetrics.Recorder

	// Launch reaper metrics recorder (design §3.7): tick-outcome counter,
	// row-error counter, disarmed-time gauge. Nil until SetReaperMetrics is
	// called; the reaper tick handler nil-checks before recording, matching
	// dbMetrics/dispatchMetrics.
	reaperMetrics reapermetrics.Recorder

	// eventStreamMetrics counts scion.hub.events.published on the event
	// publisher (event_streams.go); nil until SetEventStreamMetrics.
	eventStreamMetrics ssemetrics.Recorder

	// stopPoolSampler stops the DB pool-stats sampling goroutine on shutdown.
	stopPoolSampler func()

	// Message broker proxy for pub/sub message routing (nil = disabled)
	messageBrokerProxy *MessageBrokerProxy

	// messageHold coordinates awaiting_session re-drive workers and 30s sweep (ptone/scion#7881).
	messageHold *messageHoldRuntime

	// User last-seen activity tracker (nil = disabled)
	userActivity *UserActivityTracker

	// operationalSettings manages Layer-1 settings from the DB on every DB
	// driver (SQLite included, since #1432). Nil only when the hub has no
	// DB-backed settings, e.g. tests that build a bare Server.
	// Uses atomic.Pointer for safe concurrent access — Phase 4/5 will add
	// request-path readers while Set is called during startup.
	operationalSettings atomic.Pointer[OperationalSettings]

	// Dedicated request logger (nil = disabled)
	requestLogger *slog.Logger

	// Dedicated message logger for message audit trail (nil = uses messageLog fallback)
	dedicatedMessageLog *slog.Logger

	// Dedicated artifact decision logger (nil = entries are discarded)
	artifactDecisionLog *slog.Logger

	// contentURLLive is server.hub.content_url and
	// server.hub.content_url_allow_same_site as ApplySnapshot last applied
	// them, with what the hub derives from them (the classification, the
	// parsed content host and the hub's host name; newContentURLLiveState),
	// or nil before the first apply (ServerConfig then applies). It is read
	// on every request by the content host's guard, so it is an atomic
	// rather than a field under mu, and nothing in it is parsed per request.
	// The values share one pointer so that no reader sees a new URL with the
	// old override, or a parsed host from another apply.
	contentURLLive atomic.Pointer[contentURLLiveState]
	// contentURLWarned is the server.hub.content_url value whose problem
	// (invalid, or on or beside the hub's own host) was last logged
	// (contentURLInEffect), so each value is warned about once.
	contentURLWarned atomic.Value
	// contentURLAgentWarned is the content URL value last logged as
	// ignored for being on the agent endpoint's host name.
	contentURLAgentWarned atomic.Value
	// contentURLPublicIngressWarned is the content URL value last logged as
	// ignored for being on the public_ingress.url host name.
	contentURLPublicIngressWarned atomic.Value
	// hostRoleTableCache holds the compiled hostguard.Table derived from the
	// current contentURLLive snapshot and public_ingress configuration so
	// steady-state requests perform an atomic load with no URL parsing or
	// table allocation.
	hostRoleTableCache atomic.Pointer[cachedHostRoleTable]

	// missingAgents and lifecycleOps back the heartbeat missing-container
	// reconcile (broker_heartbeat_reconcile.go). Zero values are ready to use.
	missingAgents missingAgentTracker
	lifecycleOps  lifecycleOpTracker
	// runAdoption backs the heartbeat stranded-run adoption
	// (broker_heartbeat_run_adoption.go). The zero value is ready to use.
	runAdoption runAdoptionState

	// lifecycleTxHooks holds the agent lifecycle transaction hooks
	// (agent_lifecycle_tx.go). The zero value has no hooks and is ready to use.
	lifecycleTxHooks agentLifecycleHooks

	// startClaimCfg holds the current start-claim settings (see
	// start_claim_settings.go); set at New and by ApplySnapshot.
	startClaimCfg atomic.Pointer[StartClaimSettings]
	// startClaimsOn turns start claims on (start_claim.go); New sets it.
	startClaimsOn bool
	// startClaimTestHook, when set, adjusts a claim run before its renewal
	// starts (tests only).
	startClaimTestHook func(*startClaimRun)
	// claimStops records when the start-claim reaper last stopped an
	// agent's container (agent ID -> time.Time), to rate-limit it.
	claimStops sync.Map
	// intentStops records when the hub last stopped an agent that ran with
	// run intent stopped (agent ID -> time.Time), to rate-limit it.
	intentStops sync.Map
	// limitsStops holds the runs whose limits_exceeded stop is in flight
	// (agent ID -> run ID), so each is dispatched once
	// (limits_exceeded_stop.go). limitsStopsInFlight counts
	// those stops as a test handle only; shutdown does not wait for it.
	limitsStops         sync.Map
	limitsStopsInFlight sync.WaitGroup
	// limitsStopWait, when set, replaces the limits_exceeded stop's grace
	// wait (tests only).
	limitsStopWait func()
	// httpDrains marks brokers with a heartbeat-triggered drain of queued
	// stops running on this node (http_broker_drain.go).
	httpDrains sync.Map
	// asyncStartGate caches whether every live hub instance advertises
	// async_start_v1 (async_start_gate.go). The zero value reads false.
	asyncStartGate asyncStartGate
	// launchCommitQuotaGate caches whether every live hub instance advertises
	// launch_commit_quota_v1 (launch_commit_quota_gate.go).
	launchCommitQuotaGate launchCommitQuotaGate
	// asyncStartGateRefresherStop stops the gate's refresh loop; set by
	// startAsyncStartGateRefresher, taken (and cleared) by
	// stopAsyncStartGateRefresher. Guarded by mu.
	asyncStartGateRefresherStop *asyncStartGateRefresherStop
	// asyncStartGateRefresherStopped is set by stopAsyncStartGateRefresher;
	// a later startAsyncStartGateRefresher then starts nothing (cleanup
	// racing startup). Guarded by mu.
	asyncStartGateRefresherStopped bool

	// onListening runs once Start has bound the hub API listener
	// (SetOnListening; guarded by mu).
	onListening func()

	// Subsystem loggers for handler methods
	agentLifecycleLog *slog.Logger
	authLog           *slog.Logger
	envSecretLog      *slog.Logger
	groupsLog         *slog.Logger
	maintenanceLog    *slog.Logger
	cliReleasesOnce   sync.Once
	cliReleasesSvc    *CLIReleasesService
	messageLog        *slog.Logger
	projectsLog       *slog.Logger
	resourceLog       *slog.Logger
	templateLog       *slog.Logger
	// templateAgentConfigMisses records template rows, keyed by ID and
	// content hash, whose agent config file does not parse or is missing
	// from storage when deriving a missing snapshot
	// (ensureTemplateAgentConfig), so a broken file is read once per
	// content, not on every create and dispatch. Transient read failures
	// are not recorded. A new commit changes the content hash and retries.
	templateAgentConfigMisses sync.Map
	// harnessConfigCapsMisses records harness-config rows, keyed by ID and
	// content hash, whose stored bundle declares no capabilities when
	// backfilling on GET /api/v1/harness-configs/{id}, so storage is not
	// re-read on every GET for bare configs.
	harnessConfigCapsMisses sync.Map
	workspaceLog            *slog.Logger
	agentMetricsLog         *slog.Logger
	// perfTraceLog receives the per-request perf_trace lines. Set only when
	// server.hub.perf_trace is on; nil otherwise.
	perfTraceLog *slog.Logger

	// templateGitHubClient fetches GitHub template sources for reimport. nil
	// selects the default client (newTemplateGitHubClient); tests replace it.
	templateGitHubClient *githubfetch.Client
	// templateGitLabClient fetches GitLab template sources for import. nil
	// selects the default client (getImportGitLabClient); tests replace it.
	templateGitLabClient *gitlabfetch.Client
	// glCooldown overrides the process-wide GitLab rate-limit cooldown tracker
	// (tests only). nil uses sharedGitLabCooldown.
	glCooldown *scmfetch.Cooldown
	// templateBitbucketClient fetches Bitbucket template sources for import.
	// nil selects the default client (getImportBitbucketClient); tests replace it.
	templateBitbucketClient *bitbucketfetch.Client
	// bbCooldown overrides the process-wide Bitbucket rate-limit cooldown
	// tracker (tests only). nil uses sharedBitbucketCooldown.
	bbCooldown *scmfetch.Cooldown
	// templateADOClient fetches Azure DevOps template sources for import. nil
	// selects the default client (getImportADOClient); tests replace it.
	templateADOClient *adofetch.Client
	// adoCooldown overrides the process-wide Azure DevOps rate-limit cooldown
	// tracker (tests only). nil uses sharedADOCooldown.
	adoCooldown *scmfetch.Cooldown
	// skillGitHubDoer overrides the HTTP transport used by Hub skill resolution
	// (tests only). nil uses remotefetch (NetworkVetted hosted, NetworkSystem
	// workstation).
	skillGitHubDoer githubfetch.Doer

	// sshKeyScanDialFn overrides the TCP dialer used by POST .../git/ssh-known-hosts/scan
	// (tests only). nil uses remotefetch.DialTCP (NetworkVetted hosted,
	// NetworkSystem workstation).
	sshKeyScanDialFn func(ctx context.Context, host string, port int) (net.Conn, error)

	// templateDrift holds the caches and optional test seams for the Hub-side
	// template drift check at agent creation (template_drift.go).
	templateDrift templateDriftChecker
	// templateBatch holds the bounded in-process per-repo ref and root-tree
	// batch memo with singleflight coalescing for template reimports and drift
	// checks (template_batch_memo.go).
	templateBatch templateBatchMemo

	// appDrift holds the 10-minute on-demand drift cache for bound Scion
	// Applications (GET /api/v1/projects/{id}/app, design-app.md §4.4).
	appDrift         appbinding.DriftChecker
	appDriftResolver appbinding.DriftResolver // optional test seam

	// welcome holds the welcome project flow's previews and test seams
	// (welcome_project.go).
	welcome welcomeRuntimeState

	// Cached rate limit info from the most recent GitHub App API call
	githubAppRateLimit *githubapp.RateLimitInfo
	// jiraHTTPClient overrides the default SSRF-safe HTTP client used to
	// resolve Jira site tenant_info (test seam).
	jiraHTTPClient *http.Client
	// jiraNowFn overrides time.Now for Jira webhook secret expiry (test seam).
	jiraNowFn func() time.Time
	// jiraMinter caches minted Atlassian OAuth tokens and debounces auth_failed
	// status writes across requests (lazily initialized by JiraMinter).
	jiraMinter *jiraapp.Minter
	// jiraClient caches the shared Atlassian HTTP client (and its SSRF-safe
	// transport) across requests; rebuilt automatically if jiraHTTPClient or
	// AllowNonAtlassianEndpoints changes.
	jiraClient                  *jiraapp.Client
	jiraClientHTTP              *http.Client
	jiraClientAllowNonAtlassian bool
	// jiraASALocks serializes in-process PUT/DELETE/verify credential and row
	// mutations per canonical ASA UUID alongside the cross-replica
	// LockJiraASAMutation advisory lock. Each entry is a 1-buffered semaphore
	// channel so waiters honor context cancellation and bounded timeouts.
	jiraASALocksMu sync.Mutex
	jiraASALocks   map[string]chan struct{}
	// jiraHealthLock serializes in-process Jira site-config changes (PUT/DELETE
	// /api/v1/jira). Cross-replica site-config writes serialize via hub_settings
	// CAS; the periodic health sweep holds store.LockJiraHealthCheck independently
	// so long-running sweeps never starve site changes.
	jiraHealthLock chan struct{}
	// jiraScheduleMu serializes syncJiraHealthCheckSchedule (acquired before s.mu).
	jiraScheduleMu sync.Mutex
	// jiraSweepMu coordinates the in-process sweep running flag and the single
	// coalesced prompt-sweep worker (dirty flag + bounded lock-retry worker).
	jiraSweepMu                 sync.Mutex
	jiraSweepRunning            bool
	jiraSweepStopped            bool
	jiraSweepPromptDirty        bool
	jiraSweepPromptWorkerActive bool
	jiraSweepPromptWg           sync.WaitGroup
	jiraSweepPromptRetryInitial time.Duration
	jiraSweepPromptRetryMax     time.Duration
	jiraSweepPromptRetryTimeout time.Duration
	jiraSweepPacer              jiraapp.Pacer
	jiraOrphanGraceWindow       time.Duration
	// scimNowFn overrides time.Now for SCIM token timestamps (test seam).
	scimNowFn func() time.Time
	// scimHandlers serves the /scim/v2/* provisioning endpoints (pkg/hub/scimserver).
	scimHandlers *scimserver.SCIMHandlers
	// voiceOnce / voiceHandler serve the shared Voice Mode WebSocket endpoint (pkg/hub/voice).
	voiceOnce                   sync.Once
	voiceHandler                *hubvoice.Handler
	voiceCatalogOnce            sync.Once
	voiceCatalog                *hubvoice.VoiceCatalog
	voiceMemoryStore            hubvoice.MemoryStore
	voiceDebugOnce              sync.Once
	voiceDebugStore             *hubvoice.DebugCaptureStore
	voiceMemoryProposalVerifier hubvoice.ProposalVerifier
	voiceConfigChangedMu        sync.RWMutex
	voiceConfigChangedHooks     []func()
	// scimRateLimiter enforces per-IP auth-failure and per-token RPM budgets
	// on /scim/v2/* routes.
	scimRateLimiter *scimRateLimiter
	// mcpOAuthRuntime holds bounded in-memory state (CIMD LRU cache and DCR
	// per-IP rate limiter) for the MCP OAuth 2.1 Authorization Server.
	mcpOAuthRuntime *mcpoauth.Runtime
	// multiIdentityRuntime holds per-user and per-IP rate limiters for
	// interactive multi-identity linking endpoints.
	multiIdentityRuntime *multiidentity.Runtime
	// googleLinkValidator optionally overrides Google OIDC ID token
	// verification for interactive identity linking (nil uses the default
	// JWKS-backed HTTPGoogleCredentialValidator).
	googleLinkValidator GoogleCredentialValidator
	// proxyUserCache caches verified proxy-auth email -> UserIdentity lookups
	// and is invalidated across replicas over s.events on suspend/delete/rename.
	proxyUserCache   *ProxyUserCache
	proxyCacheBindMu sync.Mutex
	proxyCacheUnbind func()
	// githubAppIdentity caches GET /app metadata, subscribed events, and
	// permissions for GitHub App trigger readiness and mention detection
	// (github_app_identity.go).
	githubAppIdentity githubAppIdentityState

	// githubAccessCache caches GitHub-side repository access checks made
	// with a project creator's own token (github_app_association_authz.go).
	githubAccessCache githubRepoAccessCache
	// githubReadModelInconclusive is a short read-model-only negative cache
	// for inconclusive creator-access checks so project readers cannot force
	// repeated creator-token GitHub calls (github_app_association_authz.go).
	githubReadModelInconclusive githubReadModelInconclusiveCache
	// githubExtraReposInconclusive is a short negative cache for inconclusive
	// creator-access checks during extra-read token minting so a GitHub
	// outage does not stall repeated extra-read mints. Entries expire quickly
	// and only cause extra repos to be excluded (fail closed).
	githubExtraReposInconclusive githubReadModelInconclusiveCache
	// githubExtraReposCreatorCheckTimeout overrides the default overall
	// deadline for creator-access checks in one extra-read token mint
	// call (default githubExtraReposCreatorCheckBudget). Used by tests.
	githubExtraReposCreatorCheckTimeout time.Duration
	// githubReadModelSF collapses concurrent cold-cache creator-access checks
	// for the same access-cache key on GET /api/v1/projects/{id}/github.
	githubReadModelSF singleflight.Group
	// githubAssociationReportCache bounds the admin association report
	// (github_app_association_authz.go).
	githubAssociationReportCache githubAssociationReportCache
	// githubAssociationRefusalLog deduplicates repeated identical token-mint
	// association refusal warnings per project (github_app_association_authz.go).
	githubAssociationRefusalLog githubAssociationRefusalLog
	// githubRepoAccessCheck performs that check; nil selects
	// githubapp.CheckUserRepoAccess. Tests replace it at the GitHub boundary.
	githubRepoAccessCheck func(ctx context.Context, apiBaseURL, userToken, owner, repo string) (githubapp.RepoAccess, error)
	// githubAssociationExtraCheck is an optional test-only step invoked inside
	// authorizeGitHubAppAssociation to verify that refusal steps added there
	// propagate to the project GitHub read model.
	githubAssociationExtraCheck func(ctx context.Context, project *store.Project, installationID int64) error
	// githubTokenCache caches hub-internal Stage 3 installation tokens minted
	// via MintGitHubAppTokenWithPermissions in memory keyed by
	// (project_id, permission_set) until expires_at - 5m
	// (github_trigger_client_support.go).
	githubTokenCache githubInstallationTokenCache
	// githubOptionsCache caches per-project GitHub label and branch option lists
	// in memory for 60 s per replica (handlers_project_github_options.go).
	githubOptionsCache githubOptionsCache
	// githubOptionsFill collapses concurrent cache misses for the same
	// (project, kind, ownerRepo) on GET /api/v1/projects/{id}/github/options.
	githubOptionsFill singleflight.Group
	// githubCommentLimiter bounds outbound GitHub App comments per project
	// at 1/s, burst 5 (github_trigger_client_support.go).
	githubCommentLimiter githubCommentRateLimiter
	// unmatchedCommandLimiter bounds unmatched-command guidance replies to
	// 1/min per (project, subject) (action_github_comment.go).
	unmatchedCommandLimiter unmatchedCommandRateLimiter

	// Shared HTTP client for federation proxy calls (no redirect following).
	federationClient *http.Client

	// federationAuth holds the current FederationAuthenticator.
	// Swapped atomically by ApplySnapshot; read by the auth middleware.
	federationAuth atomic.Pointer[FederationAuthenticator]

	imageBuildActive atomic.Bool
	imagePullActive  atomic.Bool

	// harnessSeedLedgerFailed is true when the last bootstrap that creates
	// harness-config rows (workstation or hosted, see
	// loadSeedLedgerForBootstrap) could not load the built-in seed ledger,
	// so it created no built-in row. The onboarding status then also counts
	// the harness-configs directory (see harnessesSeeded). It covers only
	// that case: other ways a bootstrap can leave a directory without a row
	// (an import error, a lost advisory lock) are reported as errors and
	// are not covered.
	harnessSeedLedgerFailed atomic.Bool
	// harnessListWarned is true while listing harness configs for the
	// onboarding status keeps failing: the first failure of a streak logs a
	// WARN, later ones Debug, and the next good read ends the streak.
	harnessListWarned atomic.Bool
	// systemImagePull pulls the harness images of POST
	// /api/v1/system/images/pull; nil is runtime.PullImages. Tests
	// replace it.
	systemImagePull systemImagePuller

	// demotionSafe is set to true when ReconcileSuperAdminBindings completes
	// with a non-empty intended admin set. Zero value (false) means "do NOT
	// demote" — every early return, error path, or "reconciler never ran" case
	// fails closed. The login path (getUserRole) checks this before demoting.
	demotionSafe atomic.Bool

	imageChecker *imagecheck.Checker
	imageManager imageManager
	brokerClient *HybridBrokerClient

	// Mode 3 (HA) integration support fields.
	// dbDriver records the database backend ("sqlite" or "postgres") for
	// feature-gating Mode 3 endpoints that require Postgres.
	dbDriver string
	// entClient is the Ent ORM client for direct queries on
	// integration_configs and integration_updates tables (nil when HA
	// integration features are not configured).
	entClient *ent.Client
	// databaseDSN is the Postgres connection string, needed to open the
	// admin signal listener connection and for PublishAdminSignal calls
	// outside a transaction (nil/empty when database is not Postgres).
	databaseDSN string
	// pluginDBMaxOpenConns is the Postgres MaxOpenConns cap injected into
	// hub-managed broker plugins as database_max_open_conns.
	pluginDBMaxOpenConns int
	// updateTracker manages pending HA update timeouts and reconnect-based
	// completion detection.
	updateTracker *pendingUpdateTracker

	// ghResolutionStore is the DB-backed GitHub skill resolution cache (nil when entClient is nil).
	ghResolutionStore *GitHubResolutionStore

	// ghResolveFlight coalesces concurrent resolveGitHubSkill calls that
	// share a cache key (see resolveGitHubSkill), so a burst of creates
	// hitting a cold or just-expired entry for the same ref makes one
	// mint+commits+contents+Put sequence instead of one per caller. Zero
	// value is ready to use.
	ghResolveFlight singleflight.Group

	// ghRefreshFailMu guards ghLastRefreshFailure, which records the jittered
	// earliest retry time after a background stale-refresh failed for a given
	// cache key (see refreshGitHubSkillInBackground and ghRefreshFailureBackoff).
	ghRefreshFailMu      sync.Mutex
	ghLastRefreshFailure map[string]time.Time

	// ghRefreshSemOnce lazily initializes ghRefreshSem to bound concurrent
	// background GitHub skill refreshes (see hubGHRefreshConcurrency).
	ghRefreshSemOnce sync.Once
	ghRefreshSem     chan struct{}

	// ghNow and ghRandFloat64 override time.Now and rand.Float64 for
	// GitHub skill cache TTL and backoff jitter in tests; nil uses the
	// standard library defaults.
	ghNow         func() time.Time
	ghRandFloat64 func() float64

	// ghFailures remembers, per flight key, that GitHub recently returned an
	// authoritative denial (401/403/404) for a gh:// skill (see rememberGHDenial
	// and resolveGitHubSkill). It is in memory only, per hub process, and never
	// written to the store.
	ghFailures agent.FailureMemo

	// ghCooldown holds gh:// resolution requests back per credential
	// scope after a GitHub rate-limit response (see githubfetch.Cooldown).
	// Nil means the process-wide githubfetch.SharedCooldown, the same
	// tracker the broker-side resolver uses; tests set their own.
	ghCooldown *githubfetch.Cooldown

	// nonceCacheStore is the DB-backed HMAC nonce replay cache (nil when entClient is nil).
	// When set, it replaces the in-memory NonceCache in BrokerAuthService for
	// cross-instance replay protection.
	nonceCacheStore *NonceCacheStore

	// scheduledSend is the scheduled chat message sweeper's state
	// (chat_scheduled_send.go); created on first use.
	scheduledSend *scheduledSendRuntime

	// threadGroupMigration tracks the personal thread group migration
	// sweeper (ptone/scion#4424) so CleanupResources can join it.
	threadGroupMigration threadGroupMigrationRuntime

	// decisionIndexer tracks the background decision settled/facet indexer
	// (ptone/scion#8082) so CleanupBackgroundResources can join it.
	decisionIndexer decisionIndexerRuntime

	// mcpOAuthSweeper tracks the background MCP OAuth 2.1 lifecycle sweep loop
	// (ptone/scion#11963) so CleanupBackgroundResources can stop and join it.
	mcpOAuthSweeper *mcpoauth.Sweeper

	// messageStarUpkeep is the starred-message upkeep loop
	// (chat_star_upkeep.go), joined by CleanupResources.
	messageStarUpkeep messageStarUpkeepRuntime

	// timestampAutoRun tracks the background stored-timestamp check and its
	// run of utc-timestamp-normalize at start (see startStoredTimestampCheck).
	timestampAutoRun timestampAutoRunner

	// chatLinkStore is the DB-backed chat link code store (nil when entClient is nil).
	// When non-nil, Telegram/Discord/Teams link services delegate to it.
	chatLinkStore *ChatLinkStore

	// storageMigrationNotice caches the dry-run plan of the project storage
	// migration behind the Files tab notice (workspace_migration_notice.go).
	storageMigrationNotice storageMigrationNoticeCache

	// sharedDirInUseChecks are registered by co-located runtime broker(s) so
	// project-storage-migrate (dry run and real run) defers legacy shared dirs
	// still bound by running containers. Protected by s.mu.
	sharedDirInUseChecks []SharedDirInUseChecker

	// GE Google credential exchange service (nil = exchange disabled).
	geExchangeService *GEExchangeService
	// GE exchange endpoint rate limiter (per-client-IP token bucket).
	geExchangeRateLimiter *ipRateLimiter
	// GE exchange outcome counter (the ge_exchange.requests
	// logical counter). nil disables recording; see handleGEGoogleExchange
	// and SetGEExchangeMetrics.
	geExchangeMetrics GEExchangeMetricsRecorder
	// externalBearerSnapshot is the always-on, in-process recorder for the
	// three external-bearer/cache/exchange counters, wired as their default (see New) and
	// served on GET /metrics regardless of GCP export configuration. Never
	// nil after New.
	externalBearerSnapshot *ExternalBearerSnapshotMetrics
	// External-bearer path rate limiter (per-client-IP token bucket,
	// auth_external_bearer.go). Also assigned to authConfig.ExternalBearerLimiter;
	// kept here too so Start can run its cleanup goroutine, the same way
	// geExchangeRateLimiter's is started below.
	externalBearerRateLimiter *externalBearerRateLimiter
	// GitHub App setup callback rate limiter (per-client-IP token bucket,
	// github_app_setup_ratelimit.go). Kept here so StartBackgroundServices runs
	// its cleanup goroutine.
	githubAppSetupRateLimiter *githubAppSetupRateLimiter

	// Project Git SSH known_hosts scan rate limiter & global concurrency cap
	// (git_ssh_scan_ratelimit.go). Kept here so StartBackgroundServices runs
	// its cleanup goroutines.
	sshKeyScanRateLimiter *sshKeyScanRateLimiter

	// cspReports is the browser policy report endpoint (csp_reports.go),
	// and cspReportLimiter its rate limit, kept here so Start can run its
	// cleanup goroutine. Both are set by New; nil on a Server built
	// without it.
	cspReports       *cspreport.Handler
	cspReportLimiter *cspReportLimiter

	// durableQueue is the shared durable work queue (pkg/durablequeue) over
	// s.store when s.store implements store.DurableQueueStore. webhookIngress
	// handles unauthenticated POST /api/v1/hooks/{id} (handlers_hooks_ingress.go),
	// and githubWebhookIngress holds the Stage 3 verified token bucket and
	// rate-limited audit/warn state for POST /api/v1/webhooks/github (github_webhook_ingress.go).
	durableQueue           *durablequeue.StoreQueue
	wakeRetry              *scheduler.WakeRetryManager
	webhookIngress         *trigger.Ingress
	githubWebhookIngress   githubWebhookIngressState
	jiraWebhookIngress     jiraWebhookIngressState
	triggerMetricsSnapshot *TriggerSnapshotMetrics
	triggerMetrics         atomic.Pointer[triggerMetricsHolder]

	// clientIPTrustedNets is ServerConfig.TrustedProxies, parsed once in
	// New for client-IP extraction (rate limits, audit).
	clientIPTrustedNets []*net.IPNet
	// transportTrustedNets is ServerConfig.TransportTrustedProxies,
	// resolved once in New (config.TransportTrustedProxies) for
	// config.ConfidentialArrival.
	transportTrustedNets []*net.IPNet
	// transportProxyRefusals records refused broker requests from a proxy
	// on this host (transport_policy.go): the rate-limited ERROR log and
	// the broker_transport_proxy health check read it.
	transportProxyRefusals transportProxyRefusals

	// experiments is the compiled feature-flag registry (pkg/experiments).
	// Nil in production and in most tests; always read through the
	// nil-safe experimentRegistry() accessor and write mid-test through
	// setExperimentRegistry(), never directly while handlers may be reading.
	experimentsMu sync.RWMutex
	experiments   *experiments.Registry

	// desktopBrokerAdapter bridges Hub desktop routes to flat Runtime Broker
	// desktop providers (ptone/scion#12795).
	desktopBrokerAdapter desktops.BrokerAdapter
	// desktopBudgetLedger charges desktops against a Runtime Broker's shared
	// CPU/memory budget (ptone/scion#12807); nil when it could not be built.
	desktopBudgetLedger *brokerbudget.Ledger

	// reincarnationRequesterResolveTimeout bounds
	// buildReincarnationRequesterContext's store calls (design Amendment
	// A26.14/A26.18). Zero means use defaultReincarnationRequesterResolveTimeout;
	// always read through the requesterResolveTimeout() accessor, never
	// directly. Per-Server rather than a package var so a test can shorten
	// it on its own Server instance without racing other tests' workers.
	reincarnationRequesterResolveTimeout time.Duration

	// moveBundlePollInterval, moveBundleTouchInterval, and
	// moveBundleProgressInterval control the broker job-status poll,
	// record-liveness touch, and agent progress-message throttle cadences for
	// bundle moves (design §3.5, §3.7). Zero means use the production
	// defaults; per-Server so tests can shorten them without shared mutable
	// state.
	moveBundlePollInterval     time.Duration
	moveBundleTouchInterval    time.Duration
	moveBundleProgressInterval time.Duration

	// onReincarnationWorkerDone, when non-nil, is invoked when a
	// runReincarnationWorker goroutine exits. Only tests set it, on their own
	// Server, to synchronize on worker exit without sleep-based assertions.
	onReincarnationWorkerDone func(reincarnationID string)

	// conduitAuthorizeActionTestHook, when non-nil, decides each action in
	// authorizeConduitUserStream instead of authorizeConduitAction. Only
	// tests set it, on their own Server; production code never does.
	conduitAuthorizeActionTestHook func(ctx context.Context, identity Identity, agent *store.Agent, action Action) error

	// conduitIngressSampleTestHook, when non-nil, replaces the conduit
	// ingress's random sample of the eligible relays (one or two of them)
	// for relay selection. Only tests set it, on their own Server.
	conduitIngressSampleTestHook func(eligible []registry.RelayInstance) []registry.RelayInstance

	// legacyPortTunnelReturnedTestHook, when non-nil, runs in the port
	// proxy right after the port-forward tunnel returns, before the
	// answer is written. Only tests set it, on their own Server.
	legacyPortTunnelReturnedTestHook func()

	// mintCandidatesTestHook, when non-nil under a test binary, adjusts
	// the candidate scopes returned by mintCandidateScopes inside
	// AuthorizeAgentToken. Only tests set it, on their own Server.
	mintCandidatesTestHook func(agent *store.Agent, candidates []AgentTokenScope) []AgentTokenScope

	// hubRestartReservedAt is the UnixNano time Restart Hub reserved the
	// hub-binary exclusive group (0: none); see reserveHubRestart.
	hubRestartReservedAt atomic.Int64

	// lifecycleEvents is the agent lifecycle event pipeline
	// (lifecycle_events.go).
	lifecycleEvents lifecycleEventsRuntime

	// usageLedger tracks tokenomics.usage_ledger backfill state and
	// background goroutine lifecycle (usage_ledger.go).
	usageLedger usageLedgerRuntime

	// usageOTelMetrics re-emits canonical Track 1 usage counters and exposes
	// scion.usage.meter_stale on the Hub MeterProvider when a metrics sink is
	// configured (usage_otel.go).
	usageOTelMetrics *UsageOTelMetrics

	// usageRetention holds the bounded Hub DB retention sweeper for Track 1
	// usage tables (usage_retention.go).
	usageRetention *UsageRetentionSweeper

	// analyticsExporter, analyticsUsageStream, analyticsLifecycleStream, and
	// analyticsExportMetrics hold the Hub-to-object-storage analytics export
	// framework and streams (analytics_export.go).
	analyticsExporter        *analyticsexport.Exporter
	analyticsUsageStream     *analyticsexport.UsageEventsStream
	analyticsLifecycleStream *analyticsexport.LifecycleEventsStream
	analyticsMessageStream   *analyticsexport.MessageEventsStream
	analyticsExportMetrics   *analyticsexport.Metrics
	lifecycleExportDepWarned bool

	// usageCloudLoggingSink, usageCloudLoggingForwarder, and
	// usageCloudLoggingForwarderMetrics hold the default-off Cloud Logging
	// agent.usage forwarder (cloud_logging_usage_forwarder.go).
	usageCloudLoggingSink             telemetryemit.Sink
	usageCloudLoggingForwarder        *analyticsexport.CloudLoggingUsageForwarder
	usageCloudLoggingForwarderMetrics *analyticsexport.CloudLoggingForwarderMetrics
	usageCloudLoggingSinkWarned       bool
	usageCloudLoggingRetentionWarned  bool

	// tokenBudgetEvaluator evaluates raw-token budget consumption after usage
	// ingest commits (token_budget_evaluator.go).
	tokenBudgetEvaluator *TokenBudgetEvaluator

	// Workspace migration service (lazily initialized, shutdown-tracked) and
	// test seams (nil/false/"" in production).
	workspaceMigrateSvcMu                   sync.Mutex
	workspaceMigrateSvc                     *workspacemigrate.Service
	workspaceMigrateStartupCancel           context.CancelFunc
	workspaceMigrateStartupDone             chan struct{}
	workspaceMigrateTestMover               workspacemigrate.Mover
	workspaceMigrateTestProbe               workspacemigrate.GitProbe
	workspaceMigrateSupportedRuntimes       map[string]bool
	workspaceMigrateReincarnatePollInterval time.Duration
	workspaceMigrateSync                    bool
	workspaceMigrateTestHostOS              string

	// budgetBreachHandler handles P3.2 breach side effects (notifications,
	// suspend_and_pause sweep, usage.budget analytics) asynchronously outside
	// the ingest hot path (token_budget_breach.go).
	budgetBreachHandler  *BudgetBreachHandler
	budgetSuspendDrainer *durablequeue.Drainer
	budgetSuspendCancel  context.CancelFunc
	budgetSuspendDone    chan struct{}

	// pooledGroupResolver caches effective pooled-budget group memberships per
	// billing user on this replica (token_budget_groups.go).
	pooledGroupResolver *PooledGroupResolver

	// groupBudgetSeeder manages D6 mid-window seeding for pooled group budgets
	// via durablequeue (token_budget_group_seeder.go).
	groupBudgetSeeder      *GroupBudgetSeeder
	groupBudgetSeedDrainer *durablequeue.Drainer
	groupBudgetSeedCancel  context.CancelFunc
	groupBudgetSeedDone    chan struct{}

	// usageIngestNowFn overrides time.Now for stamping received_at during usage
	// ingest (nil in production -> time.Now).
	usageIngestNowFn func() time.Time

	// triggers holds the shared trigger.event durablequeue handle and
	// background drainer state (trigger_dispatch.go).
	triggers triggerRuntime

	// Test hook invoked right before WithTx inside approveRuleProposalCore
	// to test approver permission revocation between pre-check and commit.
	ruleProposalApproveBeforeTxHook func(ctx context.Context)

	// Test hook invoked inside approveRuleProposalCore's BeforeWrite hook
	// after the in-tx re-read and immediately before the CAS write (used on
	// Postgres to exercise out-of-band concurrent edits/deletes).
	ruleProposalApproveBeforeWriteHook func(ctx context.Context)

	// updateCatalog is the hub's release catalog and updateDater the
	// remembered running-release lookup, each built once on first use
	// (updateReleaseCatalog, runningReleaseDater).
	updateCatalogOnce sync.Once
	updateCatalog     maintenance.CatalogSource
	updateDaterOnce   sync.Once
	updateDater       maintenance.ReleaseSource

	// Test hooks for the legacy unsupported-installer Restart Hub path
	// (admin_maintenance.go). Zero values use exec.CommandContext and
	// adminRestartTimeout.
	legacyRestartRunner  func(ctx context.Context, name string, args ...string) error
	legacyRestartTimeout time.Duration

	// System One runtime and optional test overrides (system_one_wiring.go;
	// gated on experiments.SystemOne). Guarded by mu.
	systemOneRuntime                     *systemoneruntime.Runtime
	systemOneRegistry                    *systemoneprovider.Registry
	systemOneRuntimeOpts                 []systemoneruntime.Option
	systemOneADCCache                    *hubSystemOneADCCache
	systemOneExtraSecretNames            map[string][]string
	systemOneExtraSecretNamesSnapshotted bool

	// Shared process-wide rule engine and CEL dialect (rule_engine.go; Stage 1 §7.0).
	rules        *ruleengine.Engine
	celDialect   *ruleengine.CELDialect
	triggerRules *triggerrule.Rules

	// Message policy outbound gate, bounded shadow worker pool, decision trim
	// loop, and metrics (message_policy_gate.go, message_policy_trim.go).
	messagePolicyGate            messagePolicyGateRuntime
	messagePolicyTrim            messagePolicyDecisionTrimRuntime
	messagePolicyMetrics         atomic.Pointer[OTelMessagePolicyMetrics]
	messagePolicyShadowDrops     atomic.Int64
	chatTriggerLimiter           chatTriggerRateLimiter
	messagePolicyAdmissionErrors atomic.Int64
	messagePolicyUncovered       atomic.Int64
	messagePolicySelfExemptions  atomic.Int64

	// Test seams for panic-recovery regression tests (nil uses production defaults).
	scanSettingsPlacementFn  func(map[string]config.V1RuntimeConfig, map[string]config.V1ProfileConfig) config.SettingsPlacementReport
	legacyProvisionPromoteFn func(context.Context) legacyPromotionCounts
}

// groupsLogger returns the groups subsystem logger, falling back to
// slog.Default() when the field is nil (e.g. in tests that construct Server
// directly without the constructor).
func (s *Server) groupsLogger() *slog.Logger {
	if s.groupsLog != nil {
		return s.groupsLog
	}
	return slog.Default()
}

// projectsLogger returns the projects subsystem logger, falling back to
// slog.Default() when the field is nil.
func (s *Server) projectsLogger() *slog.Logger {
	if s.projectsLog != nil {
		return s.projectsLog
	}
	return slog.Default()
}

func newInstanceID() string {
	if podName := os.Getenv("POD_NAME"); podName != "" {
		return podName + "-" + uuid.NewString()
	}
	return uuid.NewString()
}

// InstanceID returns the per-process unique identifier for this hub instance.
func (s *Server) InstanceID() string { return s.instanceID }

// cloudLogQueryProjectID returns the GCP project New() builds the Cloud
// Logging query service for, or "" when that service must not be built:
// cfg.DisableCloudLogQuery is set, or no project ID is found in the
// environment (logging.ResolveProjectID).
func cloudLogQueryProjectID(cfg ServerConfig) string {
	if cfg.DisableCloudLogQuery {
		return ""
	}
	return logging.ResolveProjectID()
}

// New creates a new Hub API server.
func New(cfg ServerConfig, s store.Store) (_ *Server, retErr error) {
	if err := validateSessionOnlyRoutes(startupRouteMetadata()); err != nil {
		return nil, err
	}
	if err := validateVisitorRoutes(startupRouteMetadata()); err != nil {
		return nil, err
	}
	if err := validateAgentStandingRoutes(startupRouteMetadata()); err != nil {
		return nil, err
	}
	// The test-identity expiry and feature checks run in the auth
	// middleware's per-request user-row block, which needs a user store.
	if cfg.EnableTestIdentities && s == nil {
		return nil, fmt.Errorf("--test-mode requires a user store; none is configured")
	}
	if err := validateKeyringConfig(cfg); err != nil {
		return nil, err
	}
	// The test admin tier gate is re-checked here (cmd validated it first)
	// so a Server can never be built with an inconsistent gate.
	if err := validateTestAdminGateConfig(cfg, s != nil); err != nil {
		return nil, err
	}
	// The switches must be exactly what the resolved --test-mode grants,
	// and the member preconditions it carries must hold.
	if err := ValidateTestModeConfig(cfg); err != nil {
		return nil, err
	}
	// Admin-kind web sessions (WS4): only at an admin level, bound to this
	// hub's id.
	if err := validateTestAdminWebSessionsConfig(cfg); err != nil {
		return nil, err
	}
	// Offline hub-admin delegations: only at an admin level, bound to this
	// hub's id.
	if err := validateOfflineAdminDelegationsConfig(cfg); err != nil {
		return nil, err
	}
	// Workload issuer allowlist and issuer audience (X2, X4): refuse a
	// malformed allowlist, an admin-tier entry below --test-mode=admin, a
	// missing hub id, or an issuer audience shared with another accepted
	// token audience.
	if err := validateTestIdentityWorkloadIssuers(cfg); err != nil {
		return nil, err
	}
	// Proxy driver principals (WS2): exact emails only, and only in proxy
	// auth mode. The normalized list is what the server keeps.
	drivers, err := config.ValidateProxyDriverConfig(cfg.AuthMode, cfg.ProxyDriverPrincipals)
	if err != nil {
		return nil, err
	}
	cfg.ProxyDriverPrincipals = drivers
	if cfg.AuditRetentionDays != nil {
		if *cfg.AuditRetentionDays < 0 {
			return nil, fmt.Errorf("invalid server.hub.audit_retention_days %d: must be >= 0 (0 disables cleanup)", *cfg.AuditRetentionDays)
		}
		v := *cfg.AuditRetentionDays
		cfg.AuditRetentionDays = &v
	}
	if !cfg.InitFirewall.IsEmpty() {
		normalizedFW, err := firewallpolicy.Normalize(cfg.InitFirewall.AllowDomains, cfg.InitFirewall.AllowSSH)
		if err != nil {
			return nil, fmt.Errorf("invalid server.hub.init_firewall: %w", err)
		}
		cfg.InitFirewall = normalizedFW
	}
	if cfg.ImageDigestsFile != "" {
		manifest, err := versionskew.LoadDigestManifest(cfg.ImageDigestsFile)
		if err != nil {
			return nil, fmt.Errorf("invalid image digests manifest (%s): %w", cfg.ImageDigestsFile, err)
		}
		cfg.ImageDigestManifest = manifest
	} else if cfg.ImageDigestManifest != nil {
		if err := versionskew.ValidateDigestManifest(cfg.ImageDigestManifest); err != nil {
			return nil, fmt.Errorf("invalid image digests manifest: %w", err)
		}
	}
	// Apply defaults for zero-value fields that have meaningful defaults.
	defaults := DefaultServerConfig()
	if cfg.StalledThreshold == 0 || cfg.StalledThreshold < 2*time.Minute {
		if cfg.StalledThreshold != 0 {
			slog.Warn("stalled_threshold below minimum 2m, using default",
				"configured", cfg.StalledThreshold, "default", defaults.StalledThreshold)
		}
		cfg.StalledThreshold = defaults.StalledThreshold
	}
	if cfg.IdleSuspendAfter == 0 || cfg.IdleSuspendAfter < MinIdleSuspendAfter {
		if cfg.IdleSuspendAfter != 0 {
			slog.Warn("idle_suspend_after below minimum 5m, using default",
				"configured", cfg.IdleSuspendAfter, "default", defaults.IdleSuspendAfter)
		}
		cfg.IdleSuspendAfter = defaults.IdleSuspendAfter
	}
	const minLaunchTimeout = 30 * time.Second
	if cfg.LaunchTimeout < minLaunchTimeout {
		if cfg.LaunchTimeout != 0 {
			slog.Warn("launch_timeout below minimum 30s, using default",
				"configured", cfg.LaunchTimeout, "default", defaults.LaunchTimeout)
		}
		cfg.LaunchTimeout = defaults.LaunchTimeout
	}
	if cfg.LaunchKeepaliveSeconds <= 0 {
		cfg.LaunchKeepaliveSeconds = defaults.LaunchKeepaliveSeconds
	}
	if cfg.ImportFetchMaxConcurrent <= 0 {
		if cfg.ImportFetchMaxConcurrent < 0 {
			slog.Warn("import_fetch_max_concurrent below minimum 1, using default",
				"configured", cfg.ImportFetchMaxConcurrent, "default", defaults.ImportFetchMaxConcurrent)
		}
		cfg.ImportFetchMaxConcurrent = defaults.ImportFetchMaxConcurrent
	} else if cfg.ImportFetchMaxConcurrent > MaxImportFetchMaxConcurrent {
		slog.Warn("import_fetch_max_concurrent above maximum, clamping",
			"configured", cfg.ImportFetchMaxConcurrent, "max", MaxImportFetchMaxConcurrent)
		cfg.ImportFetchMaxConcurrent = MaxImportFetchMaxConcurrent
	}
	if cfg.MissingAgentGrace < MinMissingAgentGrace {
		if cfg.MissingAgentGrace != 0 {
			slog.Warn("missing_agent_grace below minimum 1m, using default",
				"configured", cfg.MissingAgentGrace, "default", defaults.MissingAgentGrace)
		}
		cfg.MissingAgentGrace = defaults.MissingAgentGrace
	}

	srvCtx, srvCancel := context.WithCancel(context.Background())

	srv := &Server{
		config:          cfg,
		store:           s,
		mux:             http.NewServeMux(),
		startTime:       time.Now(),
		events:          noopEventPublisher{},
		maintenance:     NewMaintenanceState(cfg.AdminMode, cfg.MaintenanceMessage),
		hubID:           cfg.HubID,
		instanceID:      newInstanceID(),
		workstation:     cfg.Workstation,
		ctx:             srvCtx,
		ctxCancel:       srvCancel,
		portTunnels:     NewPortTunnelManager(),
		typingThrottler: webchat.NewTypingThrottler(),
		avatarService:   avatars.NewService(s, nil),
		artifactPackService: func() *artifactpacks.Service {
			if ps, ok := s.(store.ArtifactBuildPackStore); ok {
				return artifactpacks.NewService(ps)
			}
			return artifactpacks.NewService(nil)
		}(),
		desktopBrokerAdapter: func() desktops.BrokerAdapter {
			if cfg.DesktopBrokerAdapter != nil {
				return cfg.DesktopBrokerAdapter
			}
			return desktops.NewLocalBrokerAdapter()
		}(),

		// Subsystem loggers
		agentLifecycleLog: logging.Subsystem("hub.agent-lifecycle"),
		authLog:           logging.Subsystem("hub.auth"),
		envSecretLog:      logging.Subsystem("hub.env-secrets"),
		groupsLog:         logging.Subsystem("hub.groups"),
		maintenanceLog:    logging.Subsystem("hub.maintenance"),
		messageLog:        logging.Subsystem("hub.messages"),
		projectsLog:       logging.Subsystem("hub.projects"),
		resourceLog:       logging.Subsystem("hub.resources"),
		templateLog:       logging.Subsystem("hub.templates"),
		workspaceLog:      logging.Subsystem("hub.workspace"),
		agentMetricsLog:   logging.Subsystem("hub.agent-metrics"),
		apiRateLimiter: apiratelimit.NewLimiter(
			apiRateLimitConfigFrom(cfg.APIRateLimits),
			apiratelimit.WithProjectConfigLoader(newProjectAPIRateConfigLoader(s)),
		),
	}
	if cfg.ConduitEarlyResolveGuardForTest {
		srv.conduitGuardEarlyResolve.Store(true)
	}
	srv.conversationFeed = eventfeed.NewFeed(s, &feedWaker{events: srv.getEventPublisher})
	if setter, ok := s.(interface {
		SetMessagePublisher(entadapter.MessagePublisher)
	}); ok {
		setter.SetMessagePublisher(&feedNotifier{events: srv.getEventPublisher})
	}
	if setter, ok := s.(interface {
		SetTrajectoryCaptureState(store.TrajectoryCaptureStateFunc)
	}); ok {
		setter.SetTrajectoryCaptureState(func() (bool, bool) {
			return srv.experimentEnabled(experiments.TokenomicsTrajectoryCapture), srv.trajectoryAllowProjectOptOut()
		})
	}

	// A New that fails part-way must not leak what it already started: the
	// link-service and preview cleanup loops, the OIDC key loops and the
	// audit writer's worker. The caller gets no *Server to shut down, so
	// tear it down here (ptone/scion#3641); CleanupResources also closes
	// the audit writer. Cleanup is idempotent and nil-safe on a partly
	// built Server.
	defer func() {
		if retErr != nil {
			_ = srv.CleanupResources(context.Background())
		}
	}()
	// The startup-resolved hub name, which ApplySnapshot returns to when
	// the configured hub_name is unset.
	srv.startupHubName = cfg.HubName
	srv.startupGitHubAppPrivateKey = cfg.GitHubAppConfig.PrivateKey != ""
	srv.recordStartupLayer1Values()
	srv.applyBrandingLocked(cfg.Branding)
	srv.setStartClaimSettings(cfg.StartClaim)
	// Every start trigger runs under a start claim.
	srv.startClaimsOn = true

	// Wire tunnel disconnect handler: when an agent's port-forward tunnel
	// closes (readLoop exits), clear its exposed port registrations so stale
	// ports are not advertised.
	srv.portTunnels.onDisconnect = func(agentID string) {
		srv.clearExposedPortsForAgent(context.Background(), agentID)
	}

	// Shared federation HTTP client: no redirect following to prevent
	// credential leakage via Authorization header on cross-origin redirects.
	srv.federationClient = &http.Client{
		Timeout: federationTimeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	// Set secret backend from config so ensureSigningKey can use it.
	// This must happen before signing key initialization below.
	if cfg.SecretBackend != nil {
		srv.secretBackend = cfg.SecretBackend
	}

	// The shared encryption object for signing-key, OIDC and grant-ring
	// backups (ptone/scion#1530 §5): the cipher the local secret backend
	// holds, so every stored ciphertext uses one ring (miller79/scion#5
	// closed the cleartext backup gap with the same key).
	cipher, err := serverValueCipher(cfg)
	if err != nil {
		return nil, err
	}
	srv.cipher = cipher

	// Before any key synchronization or backup write: refuse an instance
	// the database encryption policy does not admit, and audit every
	// stored payload (§5, §6).
	if err := srv.startupEncryptionChecks(context.Background(), s); err != nil {
		return nil, err
	}

	// Initialize update tracker for HA integration completion detection.
	srv.updateTracker = newPendingUpdateTracker()

	// Initialize user activity tracker (throttled to once per hour per user)
	srv.userActivity = NewUserActivityTracker(s, time.Hour)

	// Initialize GCP token metrics
	srv.gcpTokenMetrics = NewGCPTokenMetrics()

	// Initialize GitHub App extra-read mint metrics
	srv.githubExtraReadMetrics = NewGitHubExtraReadMetrics()

	// Initialize gs:// link fetch endpoint support (shared base transport,
	// per-viewer rate limiter, global concurrency semaphore). The feature's
	// own availability gate (step 1 of handleGCSObject) checks
	// gcpTokenGenerator directly at request time, so these are safe to build
	// unconditionally even when no generator is configured yet — exactly like
	// the pre-existing GCP token rate limiter below, which is likewise built
	// regardless and simply goes unused until SetGCPTokenGenerator is called.
	srv.gcsLinkBaseTransport = newGCSLinkBaseTransport()
	srv.gcsLinkRateLimiter = NewGCPTokenRateLimiter(float64(gcsLinkRateLimitPerMinute)/60.0, gcsLinkRateLimitPerMinute)
	srv.gcsLinkSem = make(chan struct{}, gcsLinkGlobalConcurrency)

	// Initialize quota enforcement service (Permissions Phase 2B).
	// limitOverride wires in the ptone/scion#2061 P2 per-broker settings
	// override (design.md §5.2): see brokerSettingLimitOverride. New is the
	// only production constructor and always sets it; shared-budget
	// admission still refuses a budgeted launch when it is nil
	// (agentBudgetAdmit), since the count-quota release paths that free a
	// budget charge are no-ops without it.
	srv.quotaService = &QuotaService{
		store:  s,
		logger: slog.Default().With("component", "quota"),
		enforced: func(limitName string) bool {
			return limitName != store.LimitMaxAgentsPerBroker || srv.brokerQuotasEnforced()
		},
		limitOverride: srv.brokerSettingLimitOverride,
	}

	// Per-sender chat send rate limiter (#1054).
	srv.chatSendLimiter = newChatSendLimiter()
	srv.chatDMsLimiter = newChatDMsLimiter()
	srv.chatIdempotency = NewChatIdempotencyCache()

	// Per-pair agent mention loop/storm protection.
	srv.mentionPairLimiter = newMentionPairLimiter()

	// Agent-keys admission rate limiters (task 2.2, contract "Concrete
	// defaults"): 5 req/s burst 10 per principal+project, 10 req/s burst 20
	// per target.
	srv.keysPrincipalLimiter = newKeysRateLimiter(agentkeys.PrincipalProjectRateLimit, agentkeys.PrincipalProjectBurst)
	srv.keysTargetLimiter = newKeysRateLimiter(agentkeys.TargetRateLimit, agentkeys.TargetBurst)
	srv.messagePolicyTestLimiter = newKeysRateLimiter(messagePolicyTestRatePerSecond, messagePolicyTestBurst)
	srv.systemOneEvalCallerLimiter = newKeysRateLimiter(systemOneEvalCallerRatePerSecond, systemOneEvalCallerBurst)
	srv.systemOneEvalProjectLimiter = newKeysRateLimiter(systemOneEvalProjectRatePerSecond, systemOneEvalProjectBurst)
	srv.reactionWriteLimiter = newReactionWriteLimiter()
	srv.systemOneEvalConcurrency = newSystemOneEvalConcurrencyLimiter(systemOneEvalProjectMaxConcurrency)
	srv.systemOneEvalRefusalLogLimiter = newKeysRateLimiter(systemOneEvalRefusalLogRatePerSecond, systemOneEvalRefusalLogBurst)

	ctx := context.Background()

	_, isGCPBackend := srv.secretBackend.(*secret.GCPBackend)

	// Initialize the agent and user token services. In managed ring mode
	// (a keyring file) the signing ring is authoritative for both keys
	// (ptone/scion#1530 Phase 3, design §4): no stored or backend signing
	// key is read, published, rewritten or deleted, and validateKeyringConfig
	// has already refused missing or incomplete ring material. Legacy mode
	// resolves the keys exactly as before.
	if managedSigning(cfg) {
		if err := srv.initRingTokenServices(cfg); err != nil {
			return nil, err
		}
	} else if err := srv.initLegacyTokenServices(ctx, cfg, isGCPBackend); err != nil {
		return nil, err
	}

	// Initialize the dedicated download-URL signing key (#1792).
	if err := srv.initDownloadSigningKey(ctx); err != nil {
		return nil, err
	}

	// Initialize the artifact view capability key (pkg/artifacts RouteView).
	if err := srv.initArtifactViewKey(ctx); err != nil {
		return nil, err
	}

	// Initialize the dedicated artifact share-link token KEK cipher.
	if err := initArtifactLinkTokenCipher(ctx, srv); err != nil {
		return nil, err
	}

	// Initialize the dedicated interactive artifact app binding signing key (ptone/scion#12159).
	if err := initArtifactAppBindingKey(ctx, srv); err != nil {
		return nil, err
	}

	// Initialize the page view capability key (port_view.go).
	if err := srv.initPortViewKey(ctx); err != nil {
		return nil, err
	}

	// Initialize the attachment delivery capability key (ptone/scion#4596).
	if err := srv.initAttachmentDeliveryKey(ctx); err != nil {
		return nil, err
	}

	// Initialize the dedicated authorized-list cursor sealing key
	// (ptone/scion#2124).
	if err := srv.initListCursorSealer(ctx); err != nil {
		return nil, err
	}

	// Initialize the dedicated GitHub credential scope HMAC key.
	if err := srv.initGitHubScopeKey(ctx); err != nil {
		return nil, err
	}

	// Initialize invite code service
	srv.inviteService = NewInviteService(s)

	// Initialize Telegram link service
	srv.telegramLinkService = NewTelegramLinkService()

	// Initialize Discord link service
	srv.discordLinkService = NewDiscordLinkService()

	// Initialize Teams link service
	srv.teamsLinkService = NewTeamsLinkService()

	// Initialize Slack link service
	srv.slackLinkService = NewSlackLinkService()

	// Validate OIDC login configuration at startup (fail fast).
	if cfg.OIDCLogin.Enabled {
		if err := validateOIDCLoginConfig(&cfg.OIDCLogin); err != nil {
			return nil, fmt.Errorf("invalid OIDC login configuration: %w", err)
		}
	}

	// Initialize OAuth service if configured (traditional OAuth or OIDC login)
	oidcLoginCfg := &cfg.OIDCLogin // may be zero-value (Enabled=false)
	if cfg.OAuthConfig.IsConfigured() || cfg.OIDCLogin.Enabled {
		srv.oauthService = NewOAuthService(cfg.OAuthConfig, oidcLoginCfg)
		slog.Info("OAuth service initialized")
		// Log which providers are configured
		logOAuthProviders("Web", cfg.OAuthConfig.Web)
		logOAuthProviders("CLI", cfg.OAuthConfig.CLI)
		logOAuthProviders("Device", cfg.OAuthConfig.Device)
		if cfg.OIDCLogin.Enabled {
			slog.Info("OIDC login provider configured",
				"displayName", cfg.OIDCLogin.DisplayName,
				"issuerUrl", cfg.OIDCLogin.IssuerURL)
		}
	} else {
		slog.Info("OAuth service NOT configured - no providers available")
		slog.Info("To enable OAuth, set environment variables SCION_SERVER_OAUTH_CLI_GOOGLE_CLIENTID, etc.")
	}

	// Log authorized domains if configured
	if len(cfg.AuthorizedDomains) > 0 {
		slog.Info("Authorized domains", "domains", strings.Join(cfg.AuthorizedDomains, ", "))
	}

	// Initialize audit logger (used by broker auth and invite system)
	// Default reconcile-drain op executor (Phase 3/4 supply the real local ops).
	srv.execDispatch = srv.executeDispatch

	srv.auditLogger = NewLogAuditLogger("[Hub Audit]", cfg.Debug)

	// Initialize broker auth service if enabled
	if cfg.BrokerAuthConfig.Enabled {
		srv.brokerAuthService = NewBrokerAuthService(cfg.BrokerAuthConfig, s)
		srv.brokerAuthService.deferNonce = srv.conduitIngressDefersBrokerNonce
		srv.metrics = NewBrokerAuthMetrics()
		slog.Info("Broker HMAC authentication enabled")
	}

	// Copied unconditionally (not gated on transport mode being enabled) so
	// provisionUser and the Google identity resolver can refuse the
	// configured platform/transport auth service account regardless of
	// whether transport minting itself is active. Empty when unset, which
	// isReservedPlatformIdentity treats as inert.
	srv.platformAuthSA = cfg.PlatformAuthSA
	srv.testIdentities = newTestIdentityState(cfg.EnableTestIdentities)
	srv.testIdentityWeb = newTestIdentityWebState(cfg.TestIdentityWebSessionKey)
	srv.proxyDrivers = newDriverPrincipalSet(cfg.ProxyDriverPrincipals)
	srv.logTestIdentityWebSessionState()
	srv.testAdminIssuance = newTestAdminIssuanceState()
	srv.workloadIssuer = newWorkloadIssuerAuthenticator(cfg, s, func() time.Time { return srv.testIdentities.clock() }, srv.workloadAdminScopeAvailable)
	if srv.workloadIssuer != nil {
		// Offline delegations (phase DL): the gate reads the running
		// level at every redeem (srv.testMode is set below, before the hub
		// serves), and the per-redeem audit goes through the test
		// identity audit hook.
		srv.workloadIssuer.testModeLevel = srv.TestModeLevel
		srv.workloadIssuer.offlineAdmin = cfg.OfflineAdminDelegations.requested()
		srv.workloadIssuer.writeAudit = func(ctx context.Context, st store.Store, record *store.MutationAuditRecord) error {
			return srv.testIdentities.hooks.writeAudit(ctx, st, record)
		}
	}
	if srv.workloadIssuer != nil && !cfg.EnableTestIdentities {
		slog.Warn("Test identity workload issuers are configured but test identities are off; workload delegation stays unavailable")
	}

	// Store transport token minter if configured
	if cfg.TransportMinter != nil {
		srv.transportMinter = cfg.TransportMinter
		srv.transportAudience = cfg.TransportAudience
		srv.transportMode = cfg.TransportMode
		slog.Info("Transport token minter configured",
			"mode", cfg.TransportMode,
			"audience", cfg.TransportAudience)
	}

	// Settings for user access credentials for peer hubs are read at
	// startup only; an invalid value fails startup rather than being
	// ignored.
	if err := cfg.OIDCConfig.ValidateUserTokens(); err != nil {
		return nil, fmt.Errorf("oidc: %w", err)
	}
	if len(cfg.OIDCConfig.UserTokenAudiences) > 0 && !cfg.OIDCConfig.Enabled {
		slog.Warn("oidc.user_token_audiences is set but oidc.enabled is false; no federation tokens are issued")
	}

	// Initialize OIDC Identity Provider key manager if enabled
	if cfg.OIDCConfig.Enabled {
		oidcIssuerURL := cfg.OIDCConfig.IssuerURL
		if oidcIssuerURL == "" {
			oidcIssuerURL = hubEndpointsFromConfig(cfg).For(HubEndpointForOIDCIssuer)
		}
		if oidcIssuerURL == "" {
			return nil, fmt.Errorf("OIDC is enabled but no issuer URL configured (set oidc.issuer_url or hub.endpoint)")
		}
		oidcIssuerURL = strings.TrimRight(oidcIssuerURL, "/")

		oidcMgr, err := NewOIDCKeyManager(ctx, OIDCKeyManagerConfig{
			Store:                   s,
			Backend:                 srv.secretBackend,
			HubID:                   srv.hubID,
			IssuerURL:               oidcIssuerURL,
			RequireStableSigningKey: cfg.RequireStableSigningKey,
			Log:                     logging.Subsystem("hub.oidc"),
			ValueCipher:             srv.cipher,
			ExistingRecordFlagged:   srv.auditFlagged,
		})
		if err != nil {
			if isGCPBackend || cfg.RequireStableSigningKey {
				return nil, fmt.Errorf("OIDC key manager: %w", err)
			}
			slog.Warn("Failed to initialize OIDC key manager", "error", err)
		} else {
			srv.oidcKeyManager = oidcMgr
			srv.oidcIssuerURL = oidcIssuerURL

			// Start background loops for key cleanup and cross-instance
			// refresh. They run on the server-lifetime context, so
			// Shutdown/CleanupResources stops them; ctx here is
			// context.Background() and would leak them (ptone/scion#3641).
			oidcMgr.StartCleanupLoop(srvCtx)
			oidcMgr.StartRefreshLoop(srvCtx)

			// OIDC identity token lifetime: use config if set, else default 15m
			srv.oidcTokenLifetime = 15 * time.Minute
			if cfg.OIDCConfig.TokenLifetime > 0 {
				srv.oidcTokenLifetime = cfg.OIDCConfig.TokenLifetime
			}

			// Per-agent rate limiter for OIDC identity token requests (0.5 req/sec avg, burst 30)
			srv.oidcTokenRateLimiter = NewGCPTokenRateLimiter(0.5, 30)

			slog.Info("OIDC Identity Provider enabled", "issuer_url", oidcIssuerURL)
		}
	}

	// Test admin tier (ptone/scion#4240 phase A0): every signing-key class
	// must resolve from a hub-local source (G7) before the gate is captured.
	// The gate is captured exactly once, here, and has no setter.
	srv.recordSigningKeySource(conduitGrantKeySecretName, conduitGrantKeySource(srv.cipher))
	srv.recordSigningKeySource(webSessionKeyName, cfg.WebSessionKeySource)
	if cfg.TestAdminGate.requested() {
		if err := srv.verifyTestAdminSigningKeys(cfg.OIDCConfig.Enabled); err != nil {
			return nil, err
		}
	}
	srv.testAdminAudit = newTestAdminAuditSink(testAdminAuditOutput)
	srv.testAdminGate = newTestAdminGate(cfg.TestAdminGate)
	if cfg.TestAdminGate.requested() {
		srv.testAdminPolicyClassified = TestAdminPolicyComplete() == nil
	}
	testModeCfg := cfg.TestMode
	if cfg.TestAdminGate.requested() {
		// verifyTestAdminSigningKeys passed above.
		testModeCfg.Preconditions = append(append([]string(nil), testModeCfg.Preconditions...), TestModePreconditionSigningKeysHubLocal)
	}
	srv.testMode = newTestModeState(testModeCfg)
	// Admin-kind web sessions (WS4) need the test admin audit sink, which
	// records every session-originated admin request.
	if cfg.TestAdminWebSessions.requested() && (srv.testAdminAudit == nil || srv.testAdminAudit.out == nil) {
		return nil, ErrTestAdminWebSessionsRequiresAuditSink
	}
	srv.testAdminWeb = testAdminWebState{on: cfg.TestAdminWebSessions.requested()}
	srv.logTestAdminWebSessionState()
	// Offline hub-admin delegations need the test admin audit sink, which
	// records every admin issuance they make.
	if cfg.OfflineAdminDelegations.requested() && (srv.testAdminAudit == nil || srv.testAdminAudit.out == nil) {
		return nil, ErrOfflineAdminDelegationsRequiresAuditSink
	}
	srv.offlineAdmin = offlineAdminState{on: cfg.OfflineAdminDelegations.requested()}
	if srv.offlineAdmin.on {
		slog.Warn("Offline hub-admin test identity delegations are ENABLED: an offline delegation can let one allow-listed workload issue test hub-admins without a human super-admin. Test hubs only.",
			"setting", config.TestIdentityOfflineAdminDelegationsKey)
	}
	// One startup line through the test admin audit sink for any level but
	// off: the gate-start banner for the admin levels (it carries the level
	// and preconditions too), the test-mode line for member.
	switch {
	case srv.testAdminGate.on():
		if err := srv.emitTestAdminGateStart(); err != nil {
			return nil, err
		}
	case srv.testMode.level != TestModeOff:
		if err := srv.emitTestModeStart(); err != nil {
			return nil, err
		}
	}
	if srv.brokerAuthService != nil {
		srv.brokerAuthService.brokerAdmission = srv.testAdminBrokerAdmission
	}

	// Initialize control channel manager
	srv.controlChannel = NewControlChannelManager(ControlChannelConfig{
		PingInterval:   30 * time.Second,
		PongWait:       60 * time.Second,
		WriteWait:      10 * time.Second,
		MaxMessageSize: 1024 * 1024, // 1MB — see issue #165
		RequestTimeout: brokerRequestTimeout,
		Debug:          cfg.Debug,
	}, logging.Subsystem("hub.control-channel"))
	// Set disconnect callback to mark broker offline when WebSocket drops.
	// See handleBrokerDisconnect for the CAS/race rationale (issue #131).
	// The callback is tracked work, so shutdown joins it before the store
	// closes; once shutdown has started it is skipped (ptone/scion#4869).
	srv.controlChannel.SetOnDisconnect(func(brokerID, sessionID string) {
		ctx, done, ok := srv.brokerWork.begin()
		if !ok {
			return
		}
		defer done()
		srv.handleBrokerDisconnect(ctx, brokerID, sessionID)
	})
	slog.Info("Control channel manager initialized")

	// Initialize authorization service
	//
	// ptone/scion#2342 (B.3 R6): the same condition that enables dev-token
	// acceptance and DevUserID seeding below (cfg.DevAuthToken != "") also
	// gates whether this server currently admits dev_local authority at
	// all. See devLocalAuthorityEnabled's doc comment (authz_dev_local.go).
	srv.devLocalAuthority.Store(cfg.DevAuthToken != "")
	// Agent identity tokens (server.oidc.agent_identity_tokens): offer the
	// agent:identity:token scope at mint only when the OIDC provider is
	// actually serving, so a token never carries a scope for a 501 route.
	if cfg.OIDCConfig.AgentIdentityTokens && srv.oidcKeyManager == nil {
		slog.Warn("oidc.agent_identity_tokens is set but the OIDC identity provider is not running; agents get no identity token scope")
	}
	// With server.hub.perf_trace on, the authorization service gets a store
	// decorator that counts and times its input reads (perftrace_store.go).
	// With it off, wrapAuthzStoreForPerfTrace returns s itself.
	srv.authzService = newAuthzServiceWith(
		wrapAuthzStoreForPerfTrace(s, cfg.PerfTrace),
		logging.Subsystem("hub.auth"),
		srv.authzWiring(cfg),
	)

	// Wire decision logging (remaining-audit P1): an async, non-blocking
	// writer over the process default handler captured here. Always on.
	// With server.hub.perf_trace on, records pass through a counting
	// decorator first (perftrace_audit.go).
	if err := srv.initDecisionAuditLog(); err != nil {
		return nil, err
	}
	srv.authzService.SetDecisionAuditEmitter(wrapAuditEmitterForPerfTrace(srv.decisionAuditLogger, cfg.PerfTrace))
	// Converted broker audit events (remaining-audit P4 slice 1) share the
	// same async writer. They are always on: never gated on the decision
	// experiment.
	if err := srv.wireBrokerAuditEnvelopes(); err != nil {
		return nil, err
	}
	if err := srv.wireSCIMAuditEnvelopes(); err != nil {
		return nil, err
	}
	if cfg.PerfTrace {
		srv.perfTraceLog = perfTraceLogger()
		slog.Warn("Request performance tracing is on (server.hub.perf_trace); per-request perf_trace lines are logged")
	}

	// Initialize B3-B6 boundary services (preview, governance, capabilities).
	srv.initBoundaryServices()

	// RS1: Initialize the project membership domain service.
	srv.membershipService = NewProjectMembershipService(
		s, srv.authzService,
		logging.Subsystem("hub.membership"),
	)
	srv.membershipService.onMemberRemoved = func(ctx context.Context, projectID, userID string) {
		_ = srv.PresenceService().NotifyMemberRemoved(ctx, projectID, userID)
	}
	srv.membershipService.onDesktopMemberLosses = func(ctx context.Context, losses []desktopMemberLoss) {
		notifyDesktopMemberLosses(ctx, srv, losses)
	}
	// Process membership loss checks right after the removal commits
	// (ptone/scion#3433).
	srv.membershipService.onMembershipLoss = srv.kickMembershipLossChecks
	srv.membershipService.userAdmitted = srv.userAdmissionByIDOn
	srv.membershipService.onGroupMembershipChanged = srv.InvalidatePooledGroupCacheForUser

	// RS3: Initialize the project deletion domain service.
	srv.deletionService = NewProjectDeletionService(
		s, srv.authzService,
		logging.Subsystem("hub.project-deletion"),
	)
	srv.deletionService.onProjectDeleted = func(projectID string) {
		srv.invalidateTriggerRuleCacheForProject(projectID)
		srv.refreshDecisionRetentionAfterProjectChange(projectID)
		if srv.apiRateLimiter != nil {
			srv.apiRateLimiter.ForgetProject(projectID)
		}
	}

	// RS4: Initialize user access token service with authorization, audit, and
	// transactional support via the bounded domain service pattern.
	srv.uatService = NewUserAccessTokenService(s, srv.authzService, logging.Subsystem("hub.uat"))
	srv.uatService.permissionGateOff = srv.uatPermissionGateOff

	// RS1 R2-R2: Run one-binding migration before accepting traffic.
	// Idempotent — safe to re-run on every startup. Consolidates legacy
	// multi-role bindings (keeps highest authority) so the D4 one-binding
	// invariant holds before constraint enforcement begins.
	if err := srv.runMembershipMigration(ctx); err != nil {
		// Fail closed: if migration fails, the server should not start with
		// potentially inconsistent binding state.
		return nil, fmt.Errorf("membership migration failed (fail-closed): %w", err)
	}

	// Wire the caller-permission checker for agent service-account assignment.
	//
	// GCP IAM check mode: read from config, default to "off" (Q1 ruling).
	// When "enforce", the PT checker (wired later in server_foreground.go)
	// gates SA assignment. The disabled checker installed here is the default
	// until a real checker replaces it via SetSAAssignChecker.
	//
	// Installed explicitly rather than left nil on purpose: a nil checker
	// denies, so "forgot to wire it" and "chose to switch it off" cannot be
	// confused for one another. See NewDisabledCallerPermissionChecker.
	//
	// The pair is reloadable (gcp_iam_settings.go): ApplySnapshot replaces it
	// when the gcp_iam section changes. An unset key takes its documented
	// default; a set but unrecognised value takes the stricter value.
	srv.gcpIAMStartup = startupGCPIAMSettings(cfg.GCPIAMCheckMode, cfg.GCPIAMDenyUnknownPolicy)
	srv.saAssignCheckMode = srv.gcpIAMStartup.CheckMode
	srv.hookIdentityCheckMode = srv.gcpIAMStartup.CheckMode
	srv.denyUnknownFailOpen.Store(srv.gcpIAMStartup.DenyUnknownFailOpen)
	slog.Info("GCP deny-unknown fallback policy",
		"policy", srv.gcpIAMStartup.denyUnknownPolicy(),
		"failOpen", srv.gcpIAMStartup.DenyUnknownFailOpen)

	srv.saAssignChecker = store.NewDisabledCallerPermissionChecker()
	if srv.saAssignCheckMode == SAAssignCheckOff {
		// Names the SURFACE and what it degrades to, not the feature. The same
		// disabled checker means "policy-gated only" here and "ungated"
		// elsewhere; a message about "the IAM check" would mislead about the
		// other one.
		slog.Warn("GCP caller-permission checking is OFF for agent service-account assignment: "+
			"assignment is gated by Hub policy only, and no caller is checked for "+
			store.PermissionActAs+" on the target account",
			"surface", SurfaceAgentAssign, "mode", srv.saAssignCheckMode)
	} else {
		slog.Info("GCP caller-permission checking is ENFORCE for agent service-account assignment",
			"surface", SurfaceAgentAssign, "mode", srv.saAssignCheckMode)
	}

	// Same wiring for the lifecycle-hook execution-identity surface, installed
	// separately because it degrades to something strictly worse. See the
	// field comment and SurfaceHookExecutionIdentity.
	srv.hookIdentityChecker = store.NewDisabledCallerPermissionChecker()
	if srv.hookIdentityCheckMode == SAAssignCheckOff {
		slog.Warn("GCP caller-permission checking is OFF for lifecycle-hook execution identity: "+
			"any caller who may write a hook may run it as any in-scope verified service account, "+
			"and no caller is checked for "+store.PermissionActAs+" on it. Unlike agent "+
			"service-account assignment, this surface has NO second policy layer to fall back on",
			"surface", lifecyclehooks.SurfaceHookExecutionIdentity,
			"mode", srv.hookIdentityCheckMode)
	} else {
		slog.Info("GCP caller-permission checking is ENFORCE for lifecycle-hook execution identity",
			"surface", lifecyclehooks.SurfaceHookExecutionIdentity,
			"mode", srv.hookIdentityCheckMode)
	}

	// PG1: Reconcile built-in role definitions with curated, versioned
	// permission lists. Roles are created if missing, or updated if the
	// code revision is higher than the stored revision.
	// Must run BEFORE seedDefaultGroupsAndBindings so the hub-member role exists.
	// A custom role that holds a newer built-in role's name is renamed first;
	// if that fails the start fails (ptone/scion#5519).
	if err := renameCustomRolesHoldingBuiltInNames(ctx, s); err != nil {
		return nil, fmt.Errorf("built-in role names (fail-closed): %w", err)
	}
	reconcileBuiltInRoles(ctx, s)
	// Report (never change) a built-in membership role row that is not a
	// system row: such a row would be treated as a custom role.
	builtInMembershipRoleRowsNotSystem(ctx, s)

	// PG1: Seed the hub-members group, migrate any legacy per-user
	// SystemDefaultRoleCreatedBy bindings, and (on file tier only) reconcile
	// the hub-members system-scope RoleBinding to the configured
	// default_user_role (or built-in hub-member). When DeferAdminReconciliation
	// is set (DB tier), skip hub-members binding seeding here so
	// ReconcileStartupAdminBindings after ApplySnapshot is the single startup
	// writer.
	var startupDefaultRole string
	var startupCustomDefaultEnabled bool
	if !cfg.DeferAdminReconciliation {
		startupDefaultRole, startupCustomDefaultEnabled = startupDefaultUserRoleConfig(ctx, s, srv, cfg.DefaultUserRole)
	}
	seedDefaultGroupsAndBindingsWithDefaultRole(ctx, s, startupDefaultRole, startupCustomDefaultEnabled, cfg.DeferAdminReconciliation)

	// Seed system limit definitions for the quota/limits subsystem (Phase 2B).
	// Shipped with unlimited defaults (DefaultValue=0) per sponsor decision OQ-2.
	seedLimitDefinitions(ctx, s)

	// Shared broker budget ledger (ptone/scion#12807): budget and operator
	// drain come from the broker settings document; before a broker admits,
	// its charges are reconciled with the desktop and agent records under
	// its current budget configuration (the startup pass here warms that;
	// a failure is retried on the broker's first admission). Reconciliation
	// writes only from admission and this pass, never from a read path.
	if ledger, err := brokerbudget.New(brokerbudget.Config{
		Store:         s,
		Logger:        logging.Subsystem("hub.broker-budget"),
		Budgets:       brokerbudget.SettingsBudgetResolver(s),
		BudgetVersion: brokerbudget.SettingsBudgetVersion(s),
		Drain:         brokerbudget.SettingsDrainChecker(),
		Enforced:      srv.brokerQuotasEnforced,
		// Agents holding capacity on a broker with a shared budget are
		// charged by reconciliation when their launch was not (a budget
		// added while they ran, a hub restart mid-launch), at max(agent
		// default, the request the hub knows); a charge is kept while the
		// count quota's own predicate, in its accounting mode, says the
		// agent holds capacity or while its count slot is live.
		AgentsHoldingCapacity: func(ctx context.Context, tx store.Store, brokerID string) ([]*store.Agent, error) {
			return agentsHoldingBrokerCapacity(ctx, srv, tx, brokerID)
		},
		AgentHoldsCapacity: func(ctx context.Context, tx store.Store, a *store.Agent) (bool, error) {
			return agentHoldsBudgetCapacity(ctx, srv, tx, a)
		},
		CountSlotHeld: agentCountSlotHeld,
		AgentRequest: func(_ context.Context, a *store.Agent) (budget.Request, error) {
			return agentBudgetRequest(srv, a)
		},
		// A charge whose desktop row never appeared is released only when
		// the co-located desktop provider confirms it holds no such
		// allocation (ptone/scion#13027).
		AbsenceConfirmer: func(ctx context.Context, brokerID string, kind budget.WorkloadKind, id string) (bool, error) {
			if kind != budget.KindDesktop {
				return false, nil
			}
			reporter, ok := srv.desktopBrokerAdapter.(desktops.AllocationReporter)
			if !ok {
				return false, nil
			}
			return reporter.DesktopAllocationAbsent(ctx, brokerID, id)
		},
	}); err != nil {
		slog.Warn("broker budget ledger unavailable; brokers with a shared budget refuse desktop placement", "error", err)
	} else {
		srv.desktopBudgetLedger = ledger
		// Startup reconciliation runs only while hub.desktops_broker_budget
		// is on: with the experiment off the hub neither charges nor
		// releases a budget row (the periodic sweep is gated the same way,
		// reconcileAgentBudgetLedger), so a hub built over a ledger from an
		// earlier run leaves live agents uncharged and existing charges as
		// they are. Operational settings are installed after New
		// (SetOperationalSettings), so a production start skips this pass;
		// once the experiment is on, the ledger reconciles each broker
		// before its first admission (ensureBrokerReconciled) and the
		// periodic sweep covers the rest.
		if agentBudgetAdmissionEnabled(srv) {
			if _, err := ledger.ReconcileAll(ctx); err != nil {
				slog.Warn("broker budget startup reconciliation failed; retried on first admission", "error", err)
			}
		}
	}

	// Remove group memberships whose user and agent were both deleted
	// (ON DELETE SET NULL leaves the row with both IDs NULL). Such rows are
	// always orphans and would otherwise count toward group roles
	// (ptone/scion#2769). Idempotent; runs on every startup, before the
	// role-binding backfill reads group memberships. Non-fatal.
	sweepOrphanedGroupMemberships(ctx, s)

	// Backfill role bindings from existing User.Role and project group memberships.
	// Must run after reconcileBuiltInRoles so the role definitions exist.
	// Members receive hub-member permissions via the canonical Hub Members group,
	// not via direct role bindings.
	if err := BackfillRoleBindings(ctx, s); err != nil {
		slog.Warn("failed to backfill role bindings", "error", err)
	}

	// Clean up redundant direct user→hub-member system-scope bindings for users
	// who already have hub-member permissions via the canonical Hub Members group.
	// Only system-created bindings (system-backfill / system-reconcile sentinels)
	// are deleted; administrator-created direct bindings are preserved.
	if err := CleanupRedundantHubMemberBindings(ctx, s); err != nil {
		slog.Warn("failed to clean up redundant hub-member bindings", "error", err)
	}

	// Idempotently backfill is_primary on existing Google external_identities
	// rows before startup admin reconciliation runs (ptone/scion#12661).
	if s != nil {
		if promoted, err := s.BackfillPrimaryExternalIdentities(ctx); err != nil {
			slog.Warn("failed to backfill primary external identities", "error", err)
		} else if promoted > 0 {
			slog.Info("backfilled primary external identities", "promoted", promoted)
		}
	}

	// Reconcile super-admin bindings: ensure User.Role == "admin" and
	// system-scoped super-admin role bindings are consistent (Phase 1F).
	// Must run after BackfillRoleBindings.
	// D11: pass AdminEmails to enable bidirectional convergence (demotion).
	// Revocation latency: takes effect on this restart; documented in commit.
	// Read effective default_user_role and custom-default-role experiment from
	// DB operational settings when present (falling back to cfg), so startup
	// admin demotion matches login-time demotion.
	// When DeferAdminReconciliation is set, the caller runs
	// ReconcileStartupAdminBindings after operational settings (DB +
	// SCION_SEED_*) have been applied and before serving requests.
	if !cfg.DeferAdminReconciliation {
		if demotionSafe, err := reconcileSuperAdminBindings(ctx, s, cfg.AdminEmails, startupDefaultRole, startupCustomDefaultEnabled); err != nil {
			slog.Error("failed to reconcile super-admin bindings — revocation may be incomplete", "error", err)
		} else {
			srv.demotionSafe.Store(demotionSafe)
		}
	}

	// Seed the dev user when dev-auth is enabled so that Ent FK constraints
	// on owner_id are satisfied when the dev user creates projects/groups.
	if cfg.DevAuthToken != "" {
		seedDevUser(ctx, s, cfg.DevUserConfig)
	}

	// Remove broker secrets and join tokens that have no broker row, once,
	// before anything re-creates a broker row with a fixed ID. Non-fatal;
	// see sweepOrphanBrokerCredentials.
	if s != nil {
		_, _, _ = sweepOrphanBrokerCredentials(ctx, s)
	}

	// Remove user-scope secrets and env vars whose user no longer exists
	// (ptone/scion#2769). Runs after seedDevUser so the dev user exists. The
	// whole sweep, lookup and removal, runs in the background under one time
	// budget and is non-fatal; see startUserScopedDataSweep.
	srv.userScopedDataSweepDone = srv.startUserScopedDataSweep(srv.ctx)

	// Seed platform skills into hub_settings["injected_skills"].system (idempotent).
	// Runs on every startup so that the system list is always in sync with the binary.
	if err := srv.seedPlatformSkillInsertions(ctx, resources.PlatformSkillsFS()); err != nil {
		slog.Warn("Failed to seed platform skill insertions", "error", err)
	}

	// Seed GitHub resolution cache settings into hub_settings["github_resolution_cache"] (idempotent).
	if err := srv.seedGitHubResolutionCacheSettings(ctx); err != nil {
		slog.Warn("Failed to seed github_resolution_cache settings", "error", err)
	}

	// Reconcile an update whose hub restart was pending (the restart that
	// started this process, usually) before the abort sweep below: the run
	// is completed or failed from the release name this binary reports
	// (its version, or git-<sha12> for a build from Git).
	if err := srv.reconcilePendingUpdate(ctx, runningReleaseName()); err != nil {
		slog.Warn("Failed to reconcile the pending update", "error", err)
	}

	// Abort any maintenance operations/migrations left in "running" state whose
	// owning hub instance is no longer live (stopped, stale, or missing from
	// hub_instances). Claims owned by a live hub instance are skipped so a
	// rolling restart never resets another live hub's work. Runs left
	// "restarting" are not touched; reconcilePendingUpdate settles them.
	srv.reapStaleMaintenanceClaims(ctx)

	// Same shape, for `scion reincarnate` (design §3.7): a reincarnation
	// record and its agent's reincarnation_state left non-terminal past the
	// staleness bound can only mean the hub replica running it is gone —
	// claim-then-create order means a failed request never leaves one behind
	// otherwise. Without this sweep those agents would be stuck behind a
	// permanent 409 forever (Phase 3 owns actually resuming them). Also
	// registered as a recurring singleton job below, so a restart is not the
	// only trigger.
	if n, err := srv.sweepStaleReincarnations(ctx); err != nil {
		slog.Warn("Failed to sweep stale reincarnations", "error", err)
	} else if n > 0 {
		slog.Info("Marked stale reincarnations failed after restart", "count", n)
	}

	// Initialize federation authenticator if enabled.
	if cfg.Federation.Enabled {
		// Derive mode for HTTPS enforcement.
		federationMode := cfg.Mode
		if federationMode == "" {
			if cfg.Workstation {
				federationMode = "workstation"
			} else {
				federationMode = "hosted"
			}
		}
		// Use the OIDC issuer URL as the default expected audience.
		federationAudience := srv.oidcIssuerURL
		if federationAudience == "" {
			federationAudience = cfg.OIDCConfig.IssuerURL
		}

		fa, err := NewFederationAuthenticator(
			cfg.Federation,
			federationAudience,
			srv.federationClient,
			federationMode,
			logging.Subsystem("hub.federation"),
		)
		if err != nil {
			return nil, fmt.Errorf("federation authenticator init: %w", err)
		}
		srv.federationAuth.Store(fa)
		slog.Info("Federation authenticator enabled",
			"trusted_issuers", len(cfg.Federation.TrustedIssuers))
	}

	// Build unified auth configuration
	srv.authConfig = AuthConfig{
		Mode:                     "production",
		DevAuthEnabled:           cfg.DevAuthToken != "",
		DevAuthToken:             cfg.DevAuthToken,
		DevUserCfg:               cfg.DevUserConfig,
		DevUser:                  newDevUserSource(cfg.DevUserConfig),
		AgentTokenSvc:            srv.agentTokenService,
		UserTokenSvc:             srv.userTokenService,
		UATSvc:                   srv.uatService,
		BrokerAuthSvc:            srv.brokerAuthService,
		ProxyAuthenticator:       cfg.ProxyAuth,
		FederationAuth:           &srv.federationAuth,
		CredentialStore:          s,
		HoldStore:                s,
		UserStore:                s,
		AccessConstraintsEnabled: func() bool { return srv.experimentEnabled(experiments.AccessConstraints) },
		AuthMode:                 cfg.AuthMode,
		Debug:                    cfg.Debug,
		Logger:                   srv.authLog,
		// Sourced from srv.platformAuthSA (set above from cfg.PlatformAuthSA),
		// not cfg.PlatformAuthSA directly, so this and Server.platformAuthSA
		// can never diverge.
		PlatformAuthSA: srv.platformAuthSA,
		AgentRunScope:  newAgentRunScopeChecker(cfg.AgentRunScope, s, srv.authLog),
		// Test identities (ptone/scion#4240): the flag and clock the JWT
		// row block's test-fixture checks use.
		TestIdentitiesEnabled: srv.testIdentities.enabled,
		Now:                   func() time.Time { return srv.testIdentities.clock() },
		// Admin test identities: the row block's admin-kind checks read
		// the kind through kindForPrincipal and the immutable gate.
		KindForPrincipal:     srv.kindForPrincipal,
		TestAdminTierEnabled: func(kind string) bool { return srv.testAdminTierEnabled(testAdminKind(kind)) },

		// Agent delegated credentials (scion_adt_ bearers); refused while
		// hub.agent_delegation is off.
		DelegatedAgentAuth: srv.authenticateDelegatedAgentCredential,

		// Federated visitors: a verified user token linked to an active
		// federated account; off while federation.project_visitors is off.
		ResolveFederatedVisitor: srv.resolveFederatedVisitor,
		// User access credentials from peer hub issuers: refused while
		// federation.project_visitors is off.
		FederationHubUserTokensEnabled: srv.federationHubUserTokensEnabled,
		// Workload-bound issuer delegations (test identities phase X2).
		WorkloadIssuer: srv.workloadIssuer,

		// Proxy driver principals (test identities phase WS2): a
		// verified assertion for one of them is refused at Step 3a.
		DriverPrincipals: srv.proxyDrivers,

		// Plain-text no-credentials 401s on port proxy routes.
		RecordPortProxyNoCredentials: srv.recordPortProxyNoCredentials,
		ResolvedBranding:             srv.ResolvedBranding,

		// MCP OAuth 2.1 access token validation (scion_oat_*).
		MCPOAuthValidate: srv.validateMCPOAuthAccessToken,
	}
	if rs := srv.authConfig.AgentRunScope; rs != nil {
		rs.route = func(r *http.Request) string {
			_, pattern := srv.mux.Handler(r)
			return pattern
		}
		slog.Info("Agent token run scope enabled", "mode", cfg.AgentRunScope.String())
	}
	// A restored agent whose root user is no longer admitted to its project
	// comes back held (ptone/scion#3433).
	srv.registerMembershipRestoreHook()
	// Agent delete, restore and the reincarnation claim revoke the agent's
	// delegation grants in their own transaction
	// (.design/agent-delegation.md §16.1).
	srv.registerAgentDelegationLifecycleHooks()

	// Wire the proxy user provisioner (wraps provisionUser with server-owned
	// ProxyUserCache invalidated across replicas over s.events).
	srv.proxyUserCache = NewProxyUserCache()
	if cfg.ProxyAuth != nil {
		srv.authConfig.ProxyUserProvisioner = MakeProxyUserProvisioner(srv)
	}

	// Initialize Cloud Logging query service (optional, gated on GCP project
	// ID and on cfg.DisableCloudLogQuery)
	if projectID := cloudLogQueryProjectID(cfg); projectID != "" {
		logQuerySvc, err := NewLogQueryService(ctx, projectID)
		if err != nil {
			slog.Warn("Failed to initialize Cloud Logging query service", "error", err)
		} else {
			srv.logQueryService = logQuerySvc
			slog.Info("Cloud Logging query service initialized", "project", projectID)
		}
	}

	srv.logQueryAdapter = newLogQueryAdapter(cfg.LogQueryAdapter)

	// Initialize metrics dashboard service (optional, gated on telemetry project ID)
	if projectID := srv.effectiveMetricsProjectLocked(cfg.TelemetryConfig); projectID != "" {
		metricsSvc, err := srv.newMetricsDashboardService(ctx, projectID)
		if err != nil {
			slog.Warn("Failed to initialize metrics dashboard service", "error", err)
		} else {
			srv.metricsDashboard = metricsSvc
			slog.Info("Metrics dashboard service initialized", "project", projectID)
		}
	}

	// Initialize GCP token rate limiter (1 req/sec average, burst of 10)
	srv.gcpTokenRateLimiter = NewGCPTokenRateLimiter(1, 10)

	// Initialize image checker for harness config image status verification
	srv.imageChecker = imagecheck.NewChecker()

	// Initialize the shared Google identity verification stack (base
	// validator + resolver) once, unconditionally. The validator is lazy — it
	// does no network I/O until ValidateIDToken/ValidateAccessToken is first
	// called — and googleTrust (auth_external_bearer.go) is the single
	// request-time source of truth for whether the external-bearer path is
	// actually reachable. Building this unconditionally means Google trust
	// added later via hot reload takes effect without a restart, and keeps
	// exactly one validator/resolver instance shared between the GE exchange
	// endpoint and the external-bearer path.
	googleValidator := NewGoogleCredentialValidator(nil)
	googleResolver := NewGoogleIdentityResolver(
		s,                    // store.Store embeds UserStore
		s,                    // store.Store embeds ExternalIdentityStore (ent-backed, durable)
		srv.isUserAuthorized, // same domain/invite/allow-registration policy as web login
		func(ctx context.Context, email string) string {
			return srv.getUserRole(ctx, email, "", "")
		},
		slog.Default(),
	)
	// See platformAuthSA above: shared by the GE exchange endpoint and the
	// external-bearer path, both of which resolve through this instance.
	googleResolver.SetPlatformAuthSA(cfg.PlatformAuthSA)
	googleResolver.SetDriverPrincipals(srv.proxyDrivers)
	googleResolver.SetOrphanUserCleanup(srv.cleanupOrphanedProvisionedUser)
	// Same policy as isUserAuthorized above, in its code-returning form,
	// so a refusal's audit entry records the code the decision returned.
	googleResolver.SetSignInDenial(srv.signInDenial)
	// Give the resolver's existing-record-by-email branch the same
	// account-state handling (invited activation, role re-evaluation,
	// super-admin binding, grant sync, audit) that provisionUser's
	// existing-record branch uses — see signInPolicyDeps / SetSignInPolicyDeps.
	googleResolver.SetSignInPolicyDeps(srv.signInPolicyDeps())
	// The external-bearer path (unlike the exchange endpoint) re-validates on
	// every request, so it gets a caching decorator in front of the shared
	// base validator. The exchange endpoint below is
	// deliberately wired to the undecorated googleValidator, not this one:
	// exchange behaviour must not change, and it already
	// mints a short-lived (default 60s) Hub token per successful exchange
	// rather than re-verifying the Google credential on every downstream
	// call, so it has neither the request-per-request cost the cache exists
	// to amortize nor a need to share cache staleness characteristics with
	// this path. The resolver (identity -> Hub user, including suspension
	// enforcement, which has no cache) is still the same shared instance
	// either way.
	srv.authConfig.GoogleValidator = NewCachingGoogleCredentialValidator(googleValidator)
	srv.authConfig.GoogleResolver = googleResolver
	// The atomic.Pointer box, not a recorder, is what must exist here:
	// SetExternalBearerMetrics stores into this same box later, once an OTel
	// MeterProvider exists (see AuthConfig.ExternalBearerMetrics for why a
	// plain field would also work given today's call order, and why the box
	// is used anyway).
	srv.authConfig.ExternalBearerMetrics = &atomic.Pointer[ExternalBearerMetricsRecorder]{}

	// The in-process counters (external-bearer outcome, cache
	// result, exchange outcome) are always constructed and wired as the
	// default recorder for all three, regardless of GCP export
	// configuration: the exchange-deletion soak gate must not depend on
	// cfg.Hub.GCPProjectID being set. cmd/server_foreground.go later wires an
	// OTel-backed recorder that dual-writes into this same instance, so
	// GET /metrics keeps counting the same totals across that switch.
	srv.externalBearerSnapshot = NewExternalBearerSnapshotMetrics()
	var defaultExtBearerMetrics ExternalBearerMetricsRecorder = srv.externalBearerSnapshot
	srv.authConfig.ExternalBearerMetrics.Store(&defaultExtBearerMetrics)
	if setter, ok := srv.authConfig.GoogleValidator.(interface {
		SetMetrics(GoogleValidatorCacheMetricsRecorder)
	}); ok {
		setter.SetMetrics(srv.externalBearerSnapshot)
	}
	srv.geExchangeMetrics = srv.externalBearerSnapshot

	// Kept on Server (not just authConfig) so Start can run its cleanup
	// goroutine below, the same way geExchangeRateLimiter's is started.
	// Without a running cleanup, the bounded bucket map fills permanently
	// after maxEntries distinct client IPs and fails closed for every new
	// one.
	srv.clientIPTrustedNets = parseTrustedProxies(cfg.TrustedProxies)
	srv.externalBearerRateLimiter = newExternalBearerRateLimiter(cfg.TrustedProxies)
	srv.authConfig.ExternalBearerLimiter = srv.externalBearerRateLimiter
	srv.githubAppSetupRateLimiter = newGitHubAppSetupRateLimiter(cfg.TrustedProxies)
	srv.sshKeyScanRateLimiter = newSSHKeyScanRateLimiter()
	srv.scimRateLimiter = newSCIMRateLimiter(cfg.TrustedProxies, srv.scimNow)
	srv.authConfig.SCIMAuth = newServerSCIMAuthConfig(srv, srv.scimRateLimiter)
	srv.scimHandlers = scimserver.NewSCIMHandlers(scimDeps{srv})
	srv.mcpOAuthRuntime = mcpoauth.NewRuntime()
	srv.multiIdentityRuntime = multiidentity.NewRuntime()
	srv.googleLinkValidator = googleValidator

	srv.cspReportLimiter = newCSPReportLimiter(cfg.TrustedProxies)

	if nets, usedDefault, err := config.TransportTrustedProxies(cfg.TransportTrustedProxies, cfg.TransportTrustedProxiesSet); err != nil {
		slog.Error("Ignoring an invalid trusted proxy list; X-Forwarded-Proto is not trusted from any peer", "error", err)
	} else {
		srv.transportTrustedNets = nets
		if usedDefault {
			slog.Warn(config.TransportTrustedProxiesDefaultWarning)
		}
	}
	srv.cspReports = newCSPReportHandler(srv.cspReportLimiter, cfg.CSPReportRawSamples)
	if cfg.CSPReportRawSamples {
		slog.Warn("Browser policy report samples are logged (server.hub.csp_report_raw_samples); samples can hold page content")
	}
	srv.triggerMetricsSnapshot = NewTriggerSnapshotMetrics()
	if dqs, ok := s.(store.DurableQueueStore); ok {
		srv.durableQueue = durablequeue.NewQueue(dqs, durablequeue.WithQueueMetrics(serverTriggerMetrics{srv: srv}))
		srv.wakeRetry = initWakeRetryManager(srv, dqs)
		srv.webhookIngress = newWebhookIngress(srv, cfg.TrustedProxies)
	}

	// Initialize GE Google credential exchange service, sharing the validator
	// and resolver above so both mechanisms produce identical decisions
	// during the exchange-to-external-bearer soak.
	if cfg.GEGoogleExchange.IsValid() {
		srv.geExchangeService = NewGEExchangeService(
			cfg.GEGoogleExchange,
			googleValidator,
			srv.userTokenService,
			googleResolver,
			slog.Default(),
		)
		srv.geExchangeRateLimiter = newGEExchangeRateLimiter()
		slog.Info("GE Google exchange service initialized",
			"allowed_client_ids", len(cfg.GEGoogleExchange.AllowedClientIDs))
	}

	srv.setExperimentRegistry(cfg.Experiments)
	srv.initSystemOneRuntime()

	rulesEngine, celDialect, err := newRuleEngine()
	if err != nil {
		return nil, fmt.Errorf("rule engine: %w", err)
	}
	srv.rules = rulesEngine
	srv.celDialect = celDialect
	if err := registerRuleConsumers(srv); err != nil {
		return nil, fmt.Errorf("rule engine consumers: %w", err)
	}
	srv.runMessagePolicyStartupCleanup(context.Background())
	if err := srv.initMessagePolicyGate(); err != nil {
		return nil, fmt.Errorf("message policy gate: %w", err)
	}

	srv.oidcHandlers = NewOIDCHandlers(oidcDeps{srv})
	srv.authRefreshHandler = authrefresh.NewHandler(buildAuthRefreshDeps(srv))

	srv.registerFireActions()
	srv.registerRoutes()

	// With lifecycle.idle_suspend off nothing records an idle suspend, so the
	// store must not report an expired claim as in progress (no claim checks
	// at all while the experiment is off).
	if g, ok := s.(interface{ SetIdleSuspendInProgressGate(func() bool) }); ok {
		g.SetIdleSuspendInProgressGate(func() bool { return srv.experimentEnabled(experiments.IdleSuspend) })
	}
	return srv, nil
}

// initLegacyTokenServices resolves the agent and user JWT signing keys of
// a legacy-mode hub (no keyring file) and builds the token services:
// explicit keys first, then the shared-secret derivation (published to the
// secret backend), then the stored keys. Unchanged by ptone/scion#1530.
func (s *Server) initLegacyTokenServices(ctx context.Context, cfg ServerConfig, isGCPBackend bool) error {
	// Initialize agent token service
	agentKey, err := s.ensureSigningKey(ctx, SecretKeyAgentSigningKey, cfg.AgentTokenConfig.SigningKey)
	if err != nil {
		// Fail-fast for a GCP backend (production) or when stable keys are
		// required. Otherwise a non-fatal error would fall through to
		// NewAgentTokenService generating an ephemeral random key, reintroducing
		// the silent token-invalidation this guard exists to prevent.
		if isGCPBackend || cfg.RequireStableSigningKey {
			return fmt.Errorf("agent signing key: %w", err)
		}
		logSigningKeyFailure("agent", err)
		// NewAgentTokenService generates an in-memory key below.
		s.recordSigningKeySource(SecretKeyAgentSigningKey, signingKeySourceEphemeral)
	} else {
		cfg.AgentTokenConfig.SigningKey = agentKey
	}
	tokenService, err := NewAgentTokenService(cfg.AgentTokenConfig)
	if err != nil {
		slog.Warn("Failed to initialize agent token service", "error", err)
	} else {
		s.agentTokenService = tokenService
		fp := sha256.Sum256(tokenService.config.SigningKey)
		slog.Info("Agent token service initialized", "key_fingerprint", hex.EncodeToString(fp[:8]))
	}

	// Initialize user token service
	userKey, err := s.ensureSigningKey(ctx, SecretKeyUserSigningKey, cfg.UserTokenConfig.SigningKey)
	if err != nil {
		if isGCPBackend || cfg.RequireStableSigningKey {
			return fmt.Errorf("user signing key: %w", err)
		}
		logSigningKeyFailure("user", err)
		// NewUserTokenService generates an in-memory key below.
		s.recordSigningKeySource(SecretKeyUserSigningKey, signingKeySourceEphemeral)
	} else {
		cfg.UserTokenConfig.SigningKey = userKey
	}
	userTokenService, err := NewUserTokenService(cfg.UserTokenConfig)
	if err != nil {
		slog.Warn("Failed to initialize user token service", "error", err)
	} else {
		s.userTokenService = userTokenService
		fp := sha256.Sum256(userTokenService.config.SigningKey)
		slog.Info("User token service initialized", "key_fingerprint", hex.EncodeToString(fp[:8]))
	}
	return nil
}

// initRingTokenServices builds the agent and user token services from the
// keyring file's signing ring (managed mode). It reads no stored or
// backend signing key.
func (s *Server) initRingTokenServices(cfg ServerConfig) error {
	ring := cfg.Keyring.Signing()
	agentSvc, err := newRingAgentTokenService(ring, cfg.AgentTokenConfig, s.keyringNow)
	if err != nil {
		return err
	}
	userSvc, err := newRingUserTokenService(ring, cfg.UserTokenConfig, s.keyringNow)
	if err != nil {
		return err
	}
	s.agentTokenService = agentSvc
	s.userTokenService = userSvc
	s.recordSigningKeySource(SecretKeyAgentSigningKey, SigningKeySourceKeyring)
	s.recordSigningKeySource(SecretKeyUserSigningKey, SigningKeySourceKeyring)
	active, ids := agentSvc.ring.generationIDs()
	slog.Info("Agent and user token services initialized from the keyring signing ring",
		"active_id", active, "ids", ids, "emit", string(ring.Emit()))
	return nil
}

// deriveSharedSigningKey deterministically derives a 32-byte HS256 signing key
// from the deployment's shared signing secret and the logical key name. The key
// name (e.g. "user_signing_key", "agent_signing_key") provides domain
// separation so the user and agent keys differ even though both originate from
// the same shared secret. Every replica configured with the same shared secret
// derives identical keys, which is what lets a JWT minted by one replica be
// validated by another.
func deriveSharedSigningKey(secret, keyName string) []byte {
	sum := sha256.Sum256([]byte("scion-hub-signing-key:" + keyName + ":" + secret))
	return sum[:]
}

// ensureSigningKey ensures a signing key exists, loading it if it does
// or generating and saving it if it doesn't (see ensureSigningKeyWithSource
// for the resolution order). It records the source label of the resolved
// key for signingKeySource; the label never carries key material.
func (s *Server) ensureSigningKey(ctx context.Context, keyName string, existingKey []byte) ([]byte, error) {
	key, source, err := s.ensureSigningKeyWithSource(ctx, keyName, existingKey)
	if err != nil {
		return nil, err
	}
	s.recordSigningKeySource(keyName, source)
	return key, nil
}

// ensureSigningKeyWithSource resolves a signing key, loading it if it
// exists or generating and saving it if it doesn't, and returns the label of
// the source it came from (signingKeySource* constants).
//
// When a secret backend (e.g., GCP Secret Manager) is configured, signing keys
// are stored and retrieved through it. Otherwise, signing keys fall back to
// direct database storage. This is acceptable for hub-internal infrastructure
// keys, unlike user-managed secrets which always require a production backend.
func (s *Server) ensureSigningKeyWithSource(ctx context.Context, keyName string, existingKey []byte) ([]byte, string, error) {
	if len(existingKey) > 0 {
		fp := sha256.Sum256(existingKey)
		slog.Info("ensureSigningKey: using pre-configured key",
			"key", keyName,
			"source", "config",
			"key_len", len(existingKey),
			"sha256_prefix", hex.EncodeToString(fp[:8]),
		)
		return existingKey, signingKeySourceConfig, nil
	}

	// When a deployment-wide shared signing secret is configured (the same
	// secret every replica receives via --session-secret / SESSION_SECRET),
	// derive the signing key deterministically from it. This makes the key
	// identical on every replica regardless of the host-derived hub ID, so a
	// JWT minted by one replica validates on any other. It mirrors the web
	// session cookie store (commit 0515e2a8), whose keys are derived from the
	// same shared secret, and is what lets the hub scale horizontally behind a
	// load balancer without operators having to pin a matching HubID on each
	// replica. Per-host secret-backend storage (below) is bypassed entirely.
	if s.config.SharedSigningSecret != "" {
		key := deriveSharedSigningKey(s.config.SharedSigningSecret, keyName)
		fp := sha256.Sum256(key)
		slog.Info("ensureSigningKey: derived from shared signing secret",
			"key", keyName,
			"source", "shared_secret",
			"key_len", len(key),
			"sha256_prefix", hex.EncodeToString(fp[:8]),
		)
		// Sync the derived key to the secret backend so that external consumers
		// (e.g. scion-chat-app) that discover signing keys via label-based
		// auto-discovery in GCP Secret Manager can still find them.
		encodedKey := base64.StdEncoding.EncodeToString(key)
		_, isGCPBackend := s.secretBackend.(*secret.GCPBackend)
		if err := s.syncSigningKeyToBackend(ctx, keyName, encodedKey, s.hubID, isGCPBackend); err != nil {
			slog.Warn("Failed to sync shared-secret-derived key to secret backend",
				"key", keyName, "error", err)
		}
		return key, signingKeySourceSharedSecret, nil
	}

	hubID := s.hubID
	hasSecretBackend := s.secretBackend != nil
	_, isGCPBackend := s.secretBackend.(*secret.GCPBackend)

	slog.Info("ensureSigningKey: resolving key",
		"key", keyName,
		"hub_id", hubID,
		"has_secret_backend", hasSecretBackend,
		"is_gcp_backend", isGCPBackend,
	)

	// Try to load from the secret backend if configured
	if hasSecretBackend {
		sv, err := s.secretBackend.Get(ctx, keyName, store.ScopeHub, hubID)
		if err == nil {
			slog.Info("Loaded existing signing key from secret backend", "key", keyName)
			key, decErr := base64.StdEncoding.DecodeString(sv.Value)
			if decErr != nil {
				return nil, "", fmt.Errorf("failed to decode signing key %s from secret backend: %w", keyName, decErr)
			}
			fp := sha256.Sum256(key)
			slog.Info("ensureSigningKey: resolved from secret backend",
				"key", keyName,
				"source", "secret_backend",
				"scope", store.ScopeHub,
				"scope_id", hubID,
				"key_len", len(key),
				"sha256_prefix", hex.EncodeToString(fp[:8]),
				"secret_ref", sv.SecretRef,
			)
			// Backfill the SQLite record as a local backup so the key survives
			// even if the secret backend becomes unavailable. This also covers
			// the case where GCPBackend.Get recovered the key directly from
			// GCP SM without a pre-existing SQLite metadata record.
			if persistErr := s.backupSigningKeyToStore(ctx, keyName, sv.Value, hubID); persistErr != nil {
				slog.Warn("Failed to persist signing key backup to store after loading from backend", "key", keyName, "error", persistErr)
			}
			return key, signingKeySourceSecretBackend, nil
		}
		if err != store.ErrNotFound {
			slog.Warn("Failed to load signing key from secret backend, trying store", "key", keyName, "error", err)
		}
	}

	// Fallback: try loading from the store directly (for migration/local dev)
	val, err := s.store.GetSecretValue(ctx, keyName, store.ScopeHub, hubID)
	if err == nil {
		if val == "" {
			// The GCP secret backend stores EncryptedValue="" in SQLite (using a
			// SecretRef instead). If GCP SM later loses the secret, this fallback
			// finds the empty row. Treat it as not-found so we continue to legacy
			// migration or generate a new key rather than silently returning nil.
			slog.Warn("Store contains empty signing key value (secret backend reference row); treating as not found", "key", keyName)
		} else {
			// Decrypt with the shared cipher; a failure is a typed error,
			// never a missing key (legacy-mode plaintext passes through).
			plaintext, decErr := s.cipher.Decrypt(val)
			if decErr != nil {
				return nil, "", fmt.Errorf("failed to decrypt signing key %s from store: %w", keyName, decErr)
			}
			val = plaintext
			slog.Info("Loaded existing signing key from store", "key", keyName)
			key, decErr := base64.StdEncoding.DecodeString(val)
			if decErr != nil {
				return nil, "", fmt.Errorf("failed to decode signing key %s from store: %w", keyName, decErr)
			}
			if len(key) == 0 {
				return nil, "", fmt.Errorf("signing key %s decoded to empty value", keyName)
			}
			fp := sha256.Sum256(key)
			slog.Info("ensureSigningKey: resolved from store",
				"key", keyName,
				"source", "store",
				"scope", store.ScopeHub,
				"scope_id", hubID,
				"key_len", len(key),
				"sha256_prefix", hex.EncodeToString(fp[:8]),
			)
			// Sync to secret backend so future restarts load from the authoritative source.
			if err := s.syncSigningKeyToBackend(ctx, keyName, val, hubID, isGCPBackend); err != nil {
				return nil, "", err
			}
			return key, signingKeySourceStore, nil
		}
	} else if err != store.ErrNotFound {
		return nil, "", fmt.Errorf("failed to load signing key %s from store: %w", keyName, err)
	}

	// Migration fallback: try legacy scope IDs used before hub-instance-ID namespacing.
	// Keys may exist under ScopeID="hub" (pre-refactor) or ScopeID="" (window between
	// the refactor and the fix that passes HubID into ServerConfig).
	if hubID != "" {
		for _, legacyScopeID := range []string{"hub", ""} {
			if legacyScopeID == hubID {
				continue
			}
			// When a secret backend is configured, read through it so that
			// encrypted-at-rest values are decrypted transparently. Fall
			// back to the raw store for configurations without a backend.
			var val string
			if hasSecretBackend {
				sv, getErr := s.secretBackend.Get(ctx, keyName, store.ScopeHub, legacyScopeID)
				if getErr == nil {
					val = sv.Value
				}
			}
			if val == "" {
				rawVal, legacyErr := s.store.GetSecretValue(ctx, keyName, store.ScopeHub, legacyScopeID)
				if legacyErr != nil {
					continue
				}
				// Decrypt with the shared cipher. An unreadable legacy record
				// is skipped here and preserved (the startup audit reports it).
				plaintext, decErr := s.cipher.Decrypt(rawVal)
				if decErr != nil {
					slog.Warn("Failed to decrypt legacy signing key from store", "key", keyName, "legacyScopeID", legacyScopeID, "error", decErr)
					continue
				}
				rawVal = plaintext
				val = rawVal
			}
			slog.Info("Loaded signing key from legacy scope ID, will migrate", "key", keyName, "legacyScopeID", legacyScopeID)
			key, decErr := base64.StdEncoding.DecodeString(val)
			if decErr != nil {
				return nil, "", fmt.Errorf("failed to decode legacy signing key %s: %w", keyName, decErr)
			}
			fp := sha256.Sum256(key)
			slog.Info("ensureSigningKey: resolved from legacy migration",
				"key", keyName,
				"source", "legacy_store",
				"legacy_scope_id", legacyScopeID,
				"target_scope_id", hubID,
				"key_len", len(key),
				"sha256_prefix", hex.EncodeToString(fp[:8]),
			)
			// Delete the old secret from the secret backend (e.g. GCP SM) first
			// so stale secrets don't confuse label-based auto-discovery by
			// external consumers like scion-chat-app.
			if hasSecretBackend {
				if delErr := s.secretBackend.Delete(ctx, keyName, store.ScopeHub, legacyScopeID); delErr != nil {
					slog.Warn("Failed to delete legacy signing key from secret backend", "key", keyName, "legacyScopeID", legacyScopeID, "error", delErr)
				} else {
					slog.Info("Deleted legacy signing key from secret backend", "key", keyName, "legacyScopeID", legacyScopeID)
				}
			}
			// Delete the old DB record — it may share the same primary key ID
			// so an INSERT with the new scope_id would collide on the PK.
			if delErr := s.store.DeleteSecret(ctx, keyName, store.ScopeHub, legacyScopeID); delErr != nil {
				slog.Warn("Failed to delete legacy signing key record", "key", keyName, "legacyScopeID", legacyScopeID, "error", delErr)
			}
			// Sync to secret backend and persist to store under current hub ID.
			if err := s.syncSigningKeyToBackend(ctx, keyName, val, hubID, isGCPBackend); err != nil {
				return nil, "", err
			}
			// Always persist the local backup — syncSigningKeyToBackend is a
			// no-op when there is no secret backend, so the key would be lost
			// on restart without this explicit save.
			if persistErr := s.backupSigningKeyToStore(ctx, keyName, val, hubID); persistErr != nil {
				slog.Warn("Failed to persist migrated signing key backup to store", "key", keyName, "error", persistErr)
			}
			return key, signingKeySourceLegacyStore, nil
		}
	}

	// Not found anywhere — we must generate a new key. Generating a new signing
	// key invalidates EVERY token previously issued by this hub: live agents see
	// "failed to verify token" crypto errors and, because the self-service
	// refresh endpoint authenticates with the (now-invalid) token, cannot
	// recover on their own. This is expected on genuine first boot, but after a
	// restart that changed the hub identity (e.g. a new pod hostname -> new
	// HubID) without a SharedSigningSecret it silently orphans every live agent.
	//
	// Fail-fast when the operator has opted into stable-key enforcement, and
	// otherwise make the token-invalidating event loud (error-level) so it is
	// alertable rather than buried in a warning.
	if s.config.RequireStableSigningKey {
		return nil, "", fmt.Errorf("refusing to generate a new signing key %q: RequireStableSigningKey is set and no existing key was found "+
			"(generating one would invalidate all live agent/user tokens); provide a SharedSigningSecret or pre-provision the key", keyName)
	}
	// Snapshot whether any hub signing keys already exist before this startup
	// generates or persists any, so genuine first-boot generation of all
	// startup signing keys is distinguishable from regenerating a key on an
	// existing hub. Only applies when the local DB is authoritative (never for
	// GCP Secret Manager, where a DB reset can leave existing keys in SM), and
	// only checked when a missing key is actually about to be generated.
	isFirstBoot := !isGCPBackend && s.isInitialSigningKeyBootstrap(ctx)
	if isFirstBoot {
		slog.Info("ensureSigningKey: no signing keys stored yet (first boot); generating initial signing key",
			"key", keyName,
			"hub_id", hubID,
		)
	} else {
		if hasSecretBackend {
			slog.Error("ensureSigningKey: no existing signing key found despite a configured secret backend; generating a NEW key — ALL previously issued tokens are now INVALID",
				"key", keyName,
				"hub_id", hubID,
				"hint", "set a SharedSigningSecret (SESSION_SECRET) or pin a stable HubID so signing keys persist across restarts/redeploys",
			)
		}
		slog.Warn("Signing key not found in any source, generating new key", "key", keyName, "hub_id", hubID)
	}
	newKey := make([]byte, 32)
	if _, err := rand.Read(newKey); err != nil {
		return nil, "", fmt.Errorf("failed to generate random signing key: %w", err)
	}

	encodedKey := base64.StdEncoding.EncodeToString(newKey)
	fp := sha256.Sum256(newKey)
	slog.Info("ensureSigningKey: generated new key",
		"key", keyName,
		"source", "generated",
		"scope_id", hubID,
		"key_len", len(newKey),
		"sha256_prefix", hex.EncodeToString(fp[:8]),
	)

	// Save through the secret backend first
	if hasSecretBackend {
		input := &secret.SetSecretInput{
			Name:        keyName,
			Value:       encodedKey,
			SecretType:  store.SecretTypeInternal,
			Scope:       store.ScopeHub,
			ScopeID:     hubID,
			Description: fmt.Sprintf("Hub signing key for %s", keyName),
		}
		if _, _, err := s.secretBackend.Set(ctx, input); err != nil {
			if isGCPBackend {
				return nil, "", fmt.Errorf("failed to persist signing key %s to Secret Manager: %w", keyName, err)
			}
			slog.Warn("Secret backend unavailable for signing key, falling back to store", "key", keyName, "error", err)
		} else {
			slog.Info("Persisted new signing key via secret backend", "key", keyName)
			// Also persist to SQLite as backup (value only, preserving SecretRef from Set).
			if persistErr := s.backupSigningKeyToStore(ctx, keyName, encodedKey, hubID); persistErr != nil {
				slog.Warn("Failed to persist signing key backup to store", "key", keyName, "error", persistErr)
			}
			return newKey, signingKeySourceGenerated, nil
		}
	}

	// Fallback: save directly to the store (acceptable only for local dev without SM)
	if err := s.backupSigningKeyToStore(ctx, keyName, encodedKey, hubID); err != nil {
		slog.Warn("Failed to persist signing key", "key", keyName, "error", err)
	} else {
		slog.Info("Persisted new signing key to store", "key", keyName)
	}

	return newKey, signingKeySourceGenerated, nil
}

// isInitialSigningKeyBootstrap reports whether no hub signing or internal
// infrastructure keys existed in the store when this Server instance began
// resolving signing keys (genuine first boot on a DB-backed hub). Always
// returns false for GCP Secret Manager backends because GCPBackend.List reads
// only the local database and cannot rule out existing keys in Secret Manager
// after a database reset. The result is snapshotted once per Server instance
// using the first ensureSigningKey caller's context (startup callers run first;
// any lookup or context error fails closed to false) so that generating the
// first key during startup does not cause subsequent startup keys in the same
// boot to log a spurious token-invalidation error.
func (s *Server) isInitialSigningKeyBootstrap(ctx context.Context) bool {
	if _, isGCPBackend := s.secretBackend.(*secret.GCPBackend); isGCPBackend {
		return false
	}
	s.signingKeyBootstrapOnce.Do(func() {
		if s.store == nil {
			return
		}
		secrets, err := s.store.ListSecrets(ctx, store.SecretFilter{Scope: store.ScopeHub})
		if err != nil {
			return
		}
		for _, sec := range secrets {
			if sec.SecretType == store.SecretTypeInternal || isInfraBackup(sec.Key, store.ScopeHub) {
				return
			}
		}
		s.signingKeyInitialBootstrap = true
	})
	return s.signingKeyInitialBootstrap
}

// syncSigningKeyToBackend syncs a signing key (found in SQLite) to the secret backend
// and maintains a local SQLite backup. When isGCPBackend is true, a sync failure is
// treated as a fatal error since the key would not survive a database reset.
//
// A non-GCP backend stores the value in the same database row as the local
// backup, so the sync is skipped (and the record preserved) when that row
// exists but is unreadable with the configured keys (ptone/scion#1530 §5:
// an unreadable record is never replaced as a startup repair). The GCP
// backend keeps the row's backup bytes on its reference-only update.
func (s *Server) syncSigningKeyToBackend(ctx context.Context, keyName, encodedValue, hubID string, isGCPBackend bool) error {
	if s.secretBackend == nil {
		return nil
	}
	if !isGCPBackend {
		if err := s.guardBackupOverwrite(ctx, keyName, store.ScopeHub, hubID); err != nil {
			slog.Warn("Not syncing signing key to secret backend: the existing record is preserved",
				"key", keyName, "error", err)
			return nil
		}
	}
	input := &secret.SetSecretInput{
		Name:        keyName,
		Value:       encodedValue,
		SecretType:  store.SecretTypeInternal,
		Scope:       store.ScopeHub,
		ScopeID:     hubID,
		Description: fmt.Sprintf("Hub signing key for %s (synced from store)", keyName),
	}
	if _, _, syncErr := s.secretBackend.Set(ctx, input); syncErr != nil {
		if isGCPBackend {
			return fmt.Errorf("failed to sync signing key %s to Secret Manager: %w", keyName, syncErr)
		}
		slog.Warn("Failed to sync signing key to secret backend", "key", keyName, "error", syncErr)
	} else {
		slog.Info("Synced signing key to secret backend", "key", keyName)
	}
	// Re-persist the actual value to SQLite as backup. The backend's Set() stores
	// EncryptedValue="" (using a SecretRef), so without this the key material
	// would be lost if the secret backend becomes unavailable.
	if persistErr := s.backupSigningKeyToStore(ctx, keyName, encodedValue, hubID); persistErr != nil {
		slog.Warn("Failed to re-persist signing key backup to store after sync", "key", keyName, "error", persistErr)
	}
	return nil
}

// logSigningKeyFailure logs a signing key loading failure for non-production
// (local/dev) deployments. When GCPBackend is configured, signing key failures
// are fatal and returned as errors from New() instead of reaching this function.
func logSigningKeyFailure(keyType string, err error) {
	slog.Warn("Failed to load signing key, will use ephemeral key (local dev only)", "key_type", keyType, "error", err)
}

// backupSigningKeyToStore saves a signing key value to SQLite as a local backup.
// If a record already exists (e.g. with a SecretRef from GCPBackend.Set), only the
// EncryptedValue is updated — the SecretRef is preserved so the UI and other consumers
// can see that the secret is backed by Secret Manager.
//
// It refuses (keymaterial.ErrExistingRecordUnreadable) to overwrite an
// existing record that is unreadable with the configured keys
// (ptone/scion#1530 §5).
//
// An existing record that the active writer key already seals, in the
// active write format, over the same key bytes is left as it is: a restart
// with an unchanged keyring then writes nothing and does not bump Version.
func (s *Server) backupSigningKeyToStore(ctx context.Context, keyName, encodedValue, hubID string) error {
	if err := s.guardBackupOverwrite(ctx, keyName, store.ScopeHub, hubID); err != nil {
		return err
	}
	existing, err := s.store.GetSecret(ctx, keyName, store.ScopeHub, hubID)
	if err != nil && err != store.ErrNotFound {
		return fmt.Errorf("checking existing secret record: %w", err)
	}
	if err == nil && keymaterial.BackupIsCurrent(s.cipher, existing.EncryptedValue, encodedValue, decodeBase64Key) {
		return nil
	}
	// Encrypt with the shared cipher, consistent with LocalBackend.Set().
	valueToStore, encErr := s.cipher.Encrypt(encodedValue)
	if encErr != nil {
		return fmt.Errorf("encrypting signing key backup: %w", encErr)
	}

	if err == nil {
		// Record exists — update value only, preserving SecretRef and other metadata.
		existing.EncryptedValue = valueToStore
		return s.store.UpdateSecret(ctx, existing)
	}
	// No existing record — create a new one.
	sec := &store.Secret{
		ID:             signingKeySecretID(keyName, hubID),
		Key:            keyName,
		EncryptedValue: valueToStore,
		Scope:          store.ScopeHub,
		ScopeID:        hubID,
		SecretType:     store.SecretTypeInternal,
		Description:    fmt.Sprintf("Hub signing key for %s", keyName),
	}
	_, err = s.store.UpsertSecret(ctx, sec)
	return err
}

// decodeBase64Key decodes a signing-key backup plaintext (standard base64).
func decodeBase64Key(v string) ([]byte, bool) {
	b, err := base64.StdEncoding.DecodeString(v)
	return b, err == nil
}

// signingKeySecretID returns a deterministic primary key for a signing key record,
// scoped to the hub instance to avoid PK collisions during migration.
// signingKeySecretID derives a stable surrogate primary key for the signing-key
// backup secret. The store keys secrets by the (key, scope, scope_id) triple, so
// the ID is only a surrogate; it is generated deterministically as a UUIDv5 so
// the value is valid for the UUID-typed primary key while remaining stable
// across restarts.
func signingKeySecretID(keyName, hubID string) string {
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte("hub-signing-key:"+hubID+":"+keyName)).String()
}

// SetDispatcher sets the agent dispatcher for co-located runtime broker operations.
//
// An HTTPAgentDispatcher attached here always gets the hub's required
// standing check (ptone/scion#3433), so no attached dispatcher can start or
// restart an agent that is held or not in good standing.
func (s *Server) SetDispatcher(d AgentDispatcher) {
	if hd, ok := d.(*HTTPAgentDispatcher); ok && hd != nil {
		hd.SetRequiredStandingCheck(s.dispatchStandingCheck)
		hd.SetShutdownGate(s.dispatchShutdownGate)
		hd.SetLifecycleCounters(s.lifecycleCounters)
		hd.SetAttachmentIssuer(s.attachmentDelivery())
		hd.SetProjectSSHKeyEnabledProvider(func() bool { return s.experimentEnabled(experiments.ProjectSSHKey) })
		hd.SetPreserveRefreshedAuthOnResumeEnabledProvider(func() bool { return s.experimentEnabled(experiments.PreserveRefreshedAuthOnResume) })
		hd.SetAuthSecretRefreshWritebackEnabledProvider(func() bool { return s.experimentEnabled(experiments.AuthSecretRefreshWriteback) })
		hd.SetApplicationsEnabledProvider(func() bool { return s.applicationsEnabled() })
	}
	s.mu.Lock()
	s.dispatcher = d
	var pending chan struct{}
	if d != nil && s.dispatcherPending != nil {
		pending = s.dispatcherPending
		s.dispatcherPending = nil
	}
	sched := s.scheduler
	s.mu.Unlock()
	if pending != nil {
		close(pending)
	}
	if d != nil && sched != nil {
		sched.OnDispatcherReady()
	}
}

// dispatcherWaitTimeout bounds how long a request arriving during Hub startup
// waits for SetDispatcher when ExpectDispatcher is active. Variable so tests
// can shorten it.
var dispatcherWaitTimeout = 10 * time.Second

// ExpectDispatcher records that this process will configure an agent
// dispatcher during startup (after the HTTP listener binds). Until
// SetDispatcher installs a non-nil dispatcher, /readyz returns 503
// ("dispatcher initializing") and message dispatch paths wait (bounded) for
// dispatcher readiness instead of failing immediately with 503.
func ExpectDispatcher(s *Server) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.dispatcher != nil || s.dispatcherPending != nil {
		return
	}
	s.dispatcherPending = make(chan struct{})
}

// dispatcherInitializing reports whether startup has committed to wiring an
// agent dispatcher (via ExpectDispatcher) and SetDispatcher has not yet
// installed one. Servers that never call ExpectDispatcher return false so hubs
// and tests without a dispatcher do not defer or skip work indefinitely.
func dispatcherInitializing(s *Server) bool {
	if s == nil {
		return false
	}
	s.mu.RLock()
	init := s.dispatcher == nil && s.dispatcherPending != nil
	s.mu.RUnlock()
	return init
}

// waitForDispatcher returns the configured agent dispatcher, waiting up to
// dispatcherWaitTimeout (or until ctx is done / the server shuts down) when
// ExpectDispatcher is pending. When ExpectDispatcher was not called, it
// returns immediately with no delay.
func waitForDispatcher(ctx context.Context, s *Server) AgentDispatcher {
	s.mu.RLock()
	d := s.dispatcher
	pending := s.dispatcherPending
	s.mu.RUnlock()
	if d != nil || pending == nil {
		return d
	}
	if s.ShuttingDown() {
		return nil
	}
	timer := time.NewTimer(dispatcherWaitTimeout)
	defer timer.Stop()
	select {
	case <-pending:
	case <-timer.C:
	case <-ctx.Done():
	}
	if s.ShuttingDown() {
		return nil
	}
	return s.GetDispatcher()
}

// GetDispatcher returns the current agent dispatcher.
func (s *Server) GetDispatcher() AgentDispatcher {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.dispatcher
}

// SetEmbeddedBrokerID records the broker ID for a co-located runtime broker
// running in the same process as the hub. This allows the hub to skip GCS
// sync operations when the broker already has filesystem access.
func (s *Server) SetEmbeddedBrokerID(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.embeddedBrokerID = id
	s.resolveEmbeddedBrokerPendingLocked()
}

// ExpectEmbeddedBroker records that this process will register a co-located
// broker. Startup calls it before the Hub starts serving, because co-located
// registration (and so SetEmbeddedBrokerID) happens only after the listener
// is up. Until SetEmbeddedBrokerID or EmbeddedBrokerRegistrationFailed is
// called, waitForEmbeddedBroker blocks (bounded) instead of treating the
// broker as non-embedded. It is a no-op once an embedded broker is known.
func (s *Server) ExpectEmbeddedBroker() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.embeddedBrokerID != "" || s.embeddedBrokerPending != nil {
		return
	}
	s.embeddedBrokerPending = make(chan struct{})
}

// EmbeddedBrokerRegistrationFailed records that co-located broker
// registration failed at startup, releasing anything waiting on it. The Hub
// then has no embedded broker for the rest of the process lifetime.
func (s *Server) EmbeddedBrokerRegistrationFailed(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err != nil {
		s.embeddedBrokerRegErr = err.Error()
	} else {
		s.embeddedBrokerRegErr = "unknown error"
	}
	s.resolveEmbeddedBrokerPendingLocked()
}

// ExpectEmbeddedFlatInstances records the instance keys of the co-located
// flat Runtime Broker instances this process hosts. With it, waiters on a
// pending co-located registration are released only once every listed
// instance has an outcome (activated or refused), so a waiter is never told
// "not embedded" for an instance still being activated. Without it the
// first outcome releases them (one instance).
func (s *Server) ExpectEmbeddedFlatInstances(keys []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.embeddedFlatExpected = append([]string(nil), keys...)
	s.resolveEmbeddedFlatPendingLocked()
}

// recordEmbeddedFlatActivated records an activated co-located flat
// instance. Callers must hold s.mu.
func (s *Server) recordEmbeddedFlatActivatedLocked(key, brokerID string) {
	if s.embeddedFlatIDs == nil {
		s.embeddedFlatIDs = map[string]bool{}
		s.embeddedFlatByKey = map[string]string{}
	}
	s.embeddedFlatIDs[brokerID] = true
	s.embeddedFlatByKey[key] = brokerID
	delete(s.embeddedFlatFailures, key)
	s.markEmbeddedFlatOutcomeLocked(key)
}

// EmbeddedFlatInstanceFailed records that the co-located flat instance key
// was not activated, or stopped serving after activation (any refusal:
// configuration, identity, unresolved ownership, registration,
// acknowledgement, or its services failing to start). An instance recorded as
// embedded stops being embedded. Every recorded refusal is reported through
// the co-located registration failure (health and admin summary), so one
// refused instance is visible even when its siblings activated.
func (s *Server) EmbeddedFlatInstanceFailed(key string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if id, ok := s.embeddedFlatByKey[key]; ok {
		delete(s.embeddedFlatIDs, id)
		delete(s.embeddedFlatByKey, key)
	}
	if s.embeddedFlatFailures == nil {
		s.embeddedFlatFailures = map[string]string{}
	}
	msg := "unknown error"
	if err != nil {
		msg = err.Error()
	}
	s.embeddedFlatFailures[key] = msg
	keys := make([]string, 0, len(s.embeddedFlatFailures))
	for k := range s.embeddedFlatFailures {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	if len(keys) == 1 && len(s.embeddedFlatExpected) <= 1 {
		s.embeddedBrokerRegErr = msg
	} else {
		parts := make([]string, 0, len(keys))
		for _, k := range keys {
			parts = append(parts, fmt.Sprintf("instance %q: %s", k, s.embeddedFlatFailures[k]))
		}
		s.embeddedBrokerRegErr = strings.Join(parts, "; ")
	}
	s.markEmbeddedFlatOutcomeLocked(key)
}

func (s *Server) markEmbeddedFlatOutcomeLocked(key string) {
	if s.embeddedFlatOutcomes == nil {
		s.embeddedFlatOutcomes = map[string]bool{}
	}
	s.embeddedFlatOutcomes[key] = true
	s.resolveEmbeddedFlatPendingLocked()
}

// resolveEmbeddedFlatPendingLocked releases waiters once every expected
// flat instance has an outcome (or, with no expectation recorded, on the
// first outcome). Callers must hold s.mu.
func (s *Server) resolveEmbeddedFlatPendingLocked() {
	if len(s.embeddedFlatOutcomes) == 0 {
		return
	}
	for _, k := range s.embeddedFlatExpected {
		if !s.embeddedFlatOutcomes[k] {
			return
		}
	}
	s.resolveEmbeddedBrokerPendingLocked()
}

// resolveEmbeddedBrokerPendingLocked releases waiters on a pending co-located
// registration. Callers must hold s.mu.
func (s *Server) resolveEmbeddedBrokerPendingLocked() {
	if s.embeddedBrokerPending != nil {
		close(s.embeddedBrokerPending)
		s.embeddedBrokerPending = nil
	}
}

// embeddedBrokerWaitTimeout bounds how long a request waits for a pending
// co-located broker registration. A variable so tests can shorten it.
var embeddedBrokerWaitTimeout = 15 * time.Second

// embeddedBrokerState describes the Hub's embedded broker for callers that
// need to explain a negative isEmbeddedBroker result.
type embeddedBrokerState struct {
	id      string          // the embedded broker ID when there is exactly one, "" otherwise
	ids     map[string]bool // every embedded broker ID (legacy or co-located flat instances)
	regErr  string          // non-empty when co-located registration failed
	pending bool            // registration still outstanding after the wait
}

// has reports whether brokerID is an embedded broker of this process.
func (st embeddedBrokerState) has(brokerID string) bool {
	return brokerID != "" && st.ids[brokerID]
}

// sortedIDs returns the embedded broker IDs, sorted.
func (st embeddedBrokerState) sortedIDs() []string {
	ids := make([]string, 0, len(st.ids))
	for id := range st.ids {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// embeddedBrokerStateLocked snapshots the embedded broker state. Callers
// must hold s.mu.
func (s *Server) embeddedBrokerStateLocked() embeddedBrokerState {
	st := embeddedBrokerState{ids: map[string]bool{}, regErr: s.embeddedBrokerRegErr, pending: s.embeddedBrokerPending != nil}
	if s.embeddedBrokerID != "" {
		st.ids[s.embeddedBrokerID] = true
	}
	for id := range s.embeddedFlatIDs {
		st.ids[id] = true
	}
	if len(st.ids) == 1 {
		for id := range st.ids {
			st.id = id
		}
	}
	return st
}

// waitForEmbeddedBroker returns the embedded broker state, first waiting up to
// embeddedBrokerWaitTimeout (or until ctx is done) if a co-located
// registration is still pending.
func (s *Server) waitForEmbeddedBroker(ctx context.Context) embeddedBrokerState {
	s.mu.RLock()
	pending := s.embeddedBrokerPending
	s.mu.RUnlock()
	if pending != nil {
		timer := time.NewTimer(embeddedBrokerWaitTimeout)
		defer timer.Stop()
		select {
		case <-pending:
		case <-timer.C:
		case <-ctx.Done():
		}
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.embeddedBrokerStateLocked()
}

// embeddedBrokerSnapshot returns the current embedded broker state without
// waiting for a pending co-located registration to resolve. GetHealthInfo
// (/healthz and the admin health summary) calls this instead of
// waitForEmbeddedBroker: it is polled frequently (and often with short
// client-side timeouts), so blocking up to embeddedBrokerWaitTimeout on
// every call would make a probe hitting the process during the startup race
// look like a timeout instead of the deliberate "not registered yet" status
// it should report. /readyz does not call this and is intentionally
// unaffected — see checkColocatedBrokerHealth in handlers_health.go for why
// /healthz degrades on this instead. A pending state self-corrects on the
// next poll once SetEmbeddedBrokerID or EmbeddedBrokerRegistrationFailed
// runs; a failure does not self-correct at all (no retry), so it persists
// until the broker configuration is fixed and the process is restarted.
func (s *Server) embeddedBrokerSnapshot() embeddedBrokerState {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.embeddedBrokerStateLocked()
}

// SetStatelessEmbeddedBrokerID records a co-located broker whose runtime
// lifecycle operations are safe from any hub replica.
func (s *Server) SetStatelessEmbeddedBrokerID(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.embeddedBrokerID = id
	s.statelessEmbeddedBroker = id != ""
	s.resolveEmbeddedBrokerPendingLocked()
}

// SetRuntimeReloadFunc registers a callback that reloads the co-located
// broker's container runtime. Called during startup wiring so that
// reloadSettings can trigger a runtime swap without a full restart.
// The callback returns true if the runtime was actually swapped.
func (s *Server) SetRuntimeReloadFunc(fn func() bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.runtimeReloadFunc = fn
}

// GetEmbeddedBrokerID returns the co-located broker ID when this process
// has exactly one embedded broker, "" otherwise (none, or several
// co-located flat instances: see GetEmbeddedBrokerIDs).
func (s *Server) GetEmbeddedBrokerID() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.embeddedBrokerStateLocked().id
}

// GetEmbeddedBrokerIDs returns every embedded broker ID of this process,
// sorted.
func (s *Server) GetEmbeddedBrokerIDs() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.embeddedBrokerStateLocked().sortedIDs()
}

// hasEmbeddedBroker reports whether this process has any embedded broker.
func (s *Server) hasEmbeddedBroker() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.embeddedBrokerStateLocked().ids) > 0
}

// GetStatelessEmbeddedBrokerID returns the embedded stateless broker ID, if any.
func (s *Server) GetStatelessEmbeddedBrokerID() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if !s.statelessEmbeddedBroker {
		return ""
	}
	return s.embeddedBrokerID
}

// isEmbeddedBroker returns true if brokerID matches the co-located broker
// running in the same process as the hub.
func (s *Server) isEmbeddedBroker(brokerID string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if brokerID == "" {
		return false
	}
	return s.embeddedBrokerID == brokerID || s.embeddedFlatIDs[brokerID]
}

// SetStorage sets the storage backend for template files.
func (s *Server) SetStorage(stor storage.Storage) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.storage = stor
}

// SetRequestLogger sets the dedicated request logger.
func (s *Server) SetRequestLogger(l *slog.Logger) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requestLogger = l
}

// SetMessageLogger sets the dedicated message audit logger.
// When set, message dispatch events are logged to this logger in addition
// to the standard subsystem logger, enabling a separate "scion-messages"
// log stream in Cloud Logging.
func (s *Server) SetMessageLogger(l *slog.Logger) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dedicatedMessageLog = l
}

// SetArtifactLogger sets the dedicated artifact decision logger, the
// "scion-artifacts" log stream (ptone/scion#5120). The artifact service and
// the artifact maintenance pass write to it; until it is set their entries
// are discarded.
func (s *Server) SetArtifactLogger(l *slog.Logger) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.artifactDecisionLog = l
}

// SetChannelRegistry sets the notification channel registry for external delivery.
// When set, user notifications are also dispatched to configured external channels
// (webhook, Slack, etc.) in addition to the standard SSE pipeline.
func (s *Server) SetChannelRegistry(r *ChannelRegistry) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.channelRegistry = r
}

// SetMessageBrokerProxy sets the message broker proxy for pub/sub message routing.
// When set, messages can be routed through the broker instead of direct dispatch.
func (s *Server) SetMessageBrokerProxy(p *MessageBrokerProxy) {
	if p != nil && p.holdOrDispatch == nil {
		p.holdOrDispatch = s.holdOrDispatch
	}
	if p != nil && p.recordMessageRecipient == nil {
		p.recordMessageRecipient = s.recordMessageRecipient
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cleanupStarted {
		return
	}
	if p != nil {
		p.SetIdleSuspendGate(s.idleSuspendDeliveryGateActive)
	}
	s.messageBrokerProxy = p
}

// GetMessageBrokerProxy returns the current message broker proxy (nil if disabled).
func (s *Server) GetMessageBrokerProxy() *MessageBrokerProxy {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.messageBrokerProxy
}

// ExpectWebChatStore records that this process will initialize a web chat
// store during startup (after the HTTP listener binds). Until SetWebChatStore
// or WebChatStoreInitFailed runs, /readyz returns 503 ("web chat store
// initializing").
func ExpectWebChatStore(s *Server) {
	s.mu.Lock()
	if s.webChatStore == nil {
		s.webChatStoreInitializing = true
	}
	s.mu.Unlock()
}

// WebChatStoreInitFailed clears the startup-initializing readiness gate when
// optional web chat store initialization fails during startup.
func WebChatStoreInitFailed(s *Server) {
	s.mu.Lock()
	s.webChatStoreInitializing = false
	s.mu.Unlock()
}

// SetWebChatStore sets the webchat store for thread prefs and chat threads API.
func (s *Server) SetWebChatStore(wcs WebChatStore) {
	s.mu.Lock()
	s.webChatStore = wcs
	if wcs != nil {
		s.webChatStoreInitializing = false
	}
	// Wire into existing broker proxy if already started (startup order varies).
	if s.messageBrokerProxy != nil {
		s.messageBrokerProxy.webChatStore = wcs
	}
	s.mu.Unlock()
}

// currentWebChatStore returns the configured WebChatStore under s.mu.
func (s *Server) currentWebChatStore() WebChatStore {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.webChatStore
}

// SetAttachmentStore sets the attachment file store for upload/download (W7).
func (s *Server) SetAttachmentStore(as AttachmentStore) {
	s.mu.Lock()
	s.attachmentStore = as
	s.mu.Unlock()
}

// InitPresenceManager creates and starts the presence manager for real-time
// user presence tracking. It seeds the in-memory map from User.last_seen.
// Call this after the event publisher is wired.
func (s *Server) InitPresenceManager() {
	s.mu.RLock()
	if s.cleanupStarted {
		s.mu.RUnlock()
		return
	}
	events := s.events
	s.mu.RUnlock()

	pm := NewPresenceManager(events, s.store)
	pm.SeedFromStore(s.ctx, s.store)
	s.mu.Lock()
	if s.cleanupStarted {
		s.mu.Unlock()
		pm.Stop()
		return
	}
	s.presenceManager = pm
	s.mu.Unlock()
}

// StopPresenceManager shuts down the presence manager's background goroutine.
func (s *Server) StopPresenceManager() {
	s.mu.RLock()
	pm := s.presenceManager
	s.mu.RUnlock()
	if pm != nil {
		pm.Stop()
	}
}

// SetPluginManager sets the plugin manager for broker integration admin API.
func (s *Server) SetPluginManager(m IntegrationManager) {
	s.mu.Lock()
	s.pluginManager = m
	s.mu.Unlock()

	s.registerReconnectCallbacks(m)
	s.registerBrokerSupervision(m)
}

// SetPluginDBMaxOpenConns records the Postgres MaxOpenConns cap injected into
// hub-managed broker plugins as database_max_open_conns.
func (s *Server) SetPluginDBMaxOpenConns(maxOpenConns int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pluginDBMaxOpenConns = maxOpenConns
}

// SetIntegrationHA configures Mode 3 (HA) integration support on the server.
// It sets the database driver, Ent client, and DSN needed for Postgres-backed
// integration config/update endpoints and the admin signal listener.
func (s *Server) SetIntegrationHA(dbDriver string, client *ent.Client, dsn string) {
	s.mu.Lock()
	s.dbDriver = dbDriver
	s.entClient = client
	s.databaseDSN = dsn

	// Initialize GitHub resolution store when ent client is available
	if client != nil {
		s.ghResolutionStore = NewGitHubResolutionStore(client)
	}

	// Initialize DB-backed nonce cache store and wire it into the broker auth
	// service for cross-instance HMAC replay protection.
	if client != nil && s.brokerAuthService != nil {
		s.nonceCacheStore = NewNonceCacheStore(client)
		s.brokerAuthService.SetNonceCacheStore(s.nonceCacheStore)
	}

	// Initialize DB-backed chat link code store and wire it into link services
	// so codes are shared across Hub instances.
	if client != nil {
		s.chatLinkStore = NewChatLinkStore(client)
		if s.telegramLinkService != nil {
			s.telegramLinkService.SetStore(s.chatLinkStore)
		}
		if s.discordLinkService != nil {
			s.discordLinkService.SetStore(s.chatLinkStore)
		}
		if s.teamsLinkService != nil {
			s.teamsLinkService.SetStore(s.chatLinkStore)
		}
		if s.slackLinkService != nil {
			s.slackLinkService.SetStore(s.chatLinkStore)
		}
	}

	s.mu.Unlock()

	if client != nil {
		s.sweepOrphanedUpdates()
	}
}

// IsPostgres reports whether the hub is running on a Postgres backend.
func (s *Server) IsPostgres() bool {
	return strings.EqualFold(s.dbDriver, "postgres")
}

// SetOperationalSettings attaches the OperationalSettings service to the
// server. This is called during hub startup (any DB driver) after seeding and
// initial refresh (settings-db §3.5/§3.9). Safe for concurrent use.
func (s *Server) SetOperationalSettings(ops *OperationalSettings) {
	if ops != nil {
		// Every section write and delete asks the test-admin policy first.
		ops.setWriteGuard(s.testAdminSettingsWriteGuard)
	}
	s.operationalSettings.Store(ops)
}

// GetOperationalSettings returns the OperationalSettings service, or nil
// when the hub has no DB-backed settings. Safe for concurrent use.
func (s *Server) GetOperationalSettings() *OperationalSettings {
	return s.operationalSettings.Load()
}

// recordLog returns the logger for message records: the dedicated message
// logger if configured, otherwise the standard subsystem message logger
// (the same choice as logMessage).
func (s *Server) recordLog() *slog.Logger {
	if s.dedicatedMessageLog != nil {
		return s.dedicatedMessageLog
	}
	return s.messageLog
}

// logMessage logs a message dispatch event to the dedicated message logger
// if configured, otherwise falls back to the standard subsystem message logger.
func (s *Server) logMessage(msg string, attrs ...any) {
	if s.dedicatedMessageLog != nil {
		s.dedicatedMessageLog.Info(msg, attrs...)
	} else {
		s.messageLog.Info(msg, attrs...)
	}
}

// GetStorage returns the current storage backend.
func (s *Server) GetStorage() storage.Storage {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.storage
}

// SetHubID sets the unique hub instance ID for secret namespacing.
func (s *Server) SetHubID(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.hubID = id
}

// HubID returns the hub instance ID. Thread-safe.
func (s *Server) HubID() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.hubID
}

// LegacyFallbackEnabled returns true when legacy un-namespaced storage path
// fallback is active (the default). Returns false when the operator has
// explicitly disabled it after completing migration.
func (s *Server) LegacyFallbackEnabled() bool {
	return !s.config.DisableLegacyStorageFallback
}

// HubName returns the hub name (a lowercase DNS label used in log labels,
// telemetry and secret labels). Thread-safe.
func (s *Server) HubName() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.config.HubName
}

// AdminEmails returns the current admin email list. The returned slice is a
// defensive copy — callers may iterate safely without holding s.mu.
// Implements AccessSettingsProvider.
func (s *Server) AdminEmails() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	result := make([]string, len(s.config.AdminEmails))
	copy(result, s.config.AdminEmails)
	return result
}

// AuthorizedDomains returns the current authorized domain list. The returned
// slice is a defensive copy. Implements AccessSettingsProvider.
func (s *Server) AuthorizedDomains() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	result := make([]string, len(s.config.AuthorizedDomains))
	copy(result, s.config.AuthorizedDomains)
	return result
}

// UserAccessMode returns the current user access mode. Thread-safe.
// Implements AccessSettingsProvider.
func (s *Server) UserAccessMode() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.config.UserAccessMode
}

// DefaultUserRole returns the configured default role for new users.
// Thread-safe. Returns "member" when unconfigured.
func (s *Server) DefaultUserRole() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.config.DefaultUserRole == "" {
		return "member"
	}
	return s.config.DefaultUserRole
}

// CustomDefaultRoleEnabled reports whether the hub.custom_default_user_role
// experiment is currently enabled. Implements AccessSettingsProvider.
func (s *Server) CustomDefaultRoleEnabled() bool {
	return s.experimentEnabled(experiments.CustomDefaultUserRole)
}

// ReconcileStartupAdminBindings runs startup super-admin binding reconciliation
// against the server's current effective AdminEmails, DefaultUserRole, and
// hub.custom_default_user_role experiment state, and updates the demotionSafe
// latch. Callers that set ServerConfig.DeferAdminReconciliation = true must
// invoke this once operational settings have been applied and before serving
// requests.
func (s *Server) ReconcileStartupAdminBindings(ctx context.Context) {
	if s.store == nil {
		return
	}
	defaultRole := s.DefaultUserRole()
	customDefaultEnabled := s.experimentEnabled(experiments.CustomDefaultUserRole)
	if group, err := s.store.GetGroupBySlug(ctx, hubMembersSlug); err == nil && group != nil {
		seedHubMemberRoleBinding(ctx, s.store, group.ID, defaultRole, customDefaultEnabled)
	}
	demotionSafe, err := reconcileSuperAdminBindings(
		ctx,
		s.store,
		s.AdminEmails(),
		defaultRole,
		customDefaultEnabled,
	)
	if err != nil {
		slog.Error("failed to reconcile super-admin bindings — revocation may be incomplete", "error", err)
	} else {
		s.demotionSafe.Store(demotionSafe)
	}
	// Restore base startup ordering where seedDevUser ran after
	// reconcileSuperAdminBindings: when dev-auth is enabled, ensure the dev
	// pseudo-user retains its system super-admin role binding even when
	// admin_emails is non-empty and does not list the dev user's email.
	if s.config.DevAuthToken != "" {
		ensureDevUserRoleBinding(ctx, s.store)
	}
}

// SetSecretBackend sets the secret backend for pluggable secret storage.
func (s *Server) SetSecretBackend(b secret.SecretBackend) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.secretBackend = b
	s.pendingListDenied.Store(false)
}

// GetSecretBackend returns the current secret backend.
func (s *Server) GetSecretBackend() secret.SecretBackend {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.secretBackend
}

// GetAgentTokenService returns the agent token service.
func (s *Server) GetAgentTokenService() *AgentTokenService {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.agentTokenService
}

// GetUserTokenService returns the user token service.
func (s *Server) GetUserTokenService() *UserTokenService {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.userTokenService
}

// RS4/G13: getUATService accessor removed — no production caller exists and
// an exported accessor would be a latent bypass door around the bounded service.
// The uatService field is accessed directly within Server methods.

// GetOAuthService returns the OAuth service.
func (s *Server) GetOAuthService() *OAuthService {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.oauthService
}

// GetStore returns the data store.
func (s *Server) GetStore() store.Store {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.store
}

// GetAuthzService returns the authorization service.
func (s *Server) GetAuthzService() *AuthzService {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.authzService
}

// GetBrokerAuthService returns the broker authentication service.
func (s *Server) GetBrokerAuthService() *BrokerAuthService {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.brokerAuthService
}

// GetAuditLogger returns the audit logger.
func (s *Server) GetAuditLogger() AuditLogger {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.auditLogger
}

// SetAuditLogger sets a custom audit logger.
func (s *Server) SetAuditLogger(logger AuditLogger) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.auditLogger = logger
}

// GetMetrics returns the metrics recorder.
func (s *Server) GetMetrics() MetricsRecorder {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.metrics
}

// SetMetrics sets a custom metrics recorder.
func (s *Server) SetMetrics(m MetricsRecorder) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.metrics = m
}

// SetDBMetrics wires the database connection-pool / notify metrics recorder
// (P0-5). When set to an enabled recorder before StartBackgroundServices, the
// hub starts sampling the DB connection pool into the pool gauges. Passing a
// disabled recorder (or never calling this) leaves pool sampling off.
func (s *Server) SetDBMetrics(rec dbmetrics.Recorder) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dbMetrics = rec
}

// SetDispatchMetrics wires the broker-dispatch metrics recorder (B5-2).
func (s *Server) SetDispatchMetrics(rec dispatchmetrics.Recorder) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dispatchMetrics = rec
}

// SetReaperMetrics wires the launch reaper's metrics recorder (design §3.7).
func (s *Server) SetReaperMetrics(rec reapermetrics.Recorder) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reaperMetrics = rec
}

// SetGCPTokenMetrics wires the GCP token metrics recorder.
func (s *Server) SetGCPTokenMetrics(m GCPTokenMetricsRecorder) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.gcpTokenMetrics = m
}

// SetUsageOTelMetrics wires the Hub Track 1 usage OTel re-emitter. Callers
// must call this before Start, not concurrently with serving requests.
func (s *Server) SetUsageOTelMetrics(m *UsageOTelMetrics) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.usageOTelMetrics = m
}

// UsageOTelMetrics returns the configured Hub Track 1 usage OTel re-emitter,
// or nil when none is wired.
func (s *Server) UsageOTelMetrics() *UsageOTelMetrics {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.usageOTelMetrics
}

// SetAgentRunScopeMetrics wires the agent token run-scope counter. It does
// nothing when server.auth.agent_run_scope is off.
func (s *Server) SetAgentRunScopeMetrics(m *OTelAgentRunScopeMetrics) {
	if c := s.authConfig.AgentRunScope; c != nil && m != nil {
		var r agentRunScopeMetrics = m
		c.metrics.Store(&r)
	}
}

// SetExternalBearerMetrics wires the external-bearer authentication outcome
// counter. Unlike SetMetrics/SetDBMetrics/SetDispatchMetrics/
// SetGCPTokenMetrics above, this recorder is read from AuthConfig by the
// free-standing UnifiedAuthMiddleware closure. That closure captures a copy
// of authConfig each time applyMiddleware runs (Start(), Handler()), not
// once inside New(); cmd/server_foreground.go happens to call this setter
// before either, so a plain field would work under today's call order too.
// Storing into the *atomic.Pointer already held by
// AuthConfig.ExternalBearerMetrics — the same indirection FederationAuth
// uses for hot reload, for the identical structural reason — means every
// copy of that cfg, however many times it was captured, keeps observing the
// same box: this setter takes effect race-free even if a future caller runs
// it after Start()/Handler() already built the request-serving chain. A nil
// recorder disables counting; it never changes the external-bearer path's
// authentication outcome.
//
// If ExternalBearerMetrics is nil (a Server built without New(), which
// never allocates the box), this allocates one rather than panicking; the
// new box is only ever observed by later callers of this method, since
// UnifiedAuthMiddleware never runs on such a Server.
func (s *Server) SetExternalBearerMetrics(m ExternalBearerMetricsRecorder) {
	if s.authConfig.ExternalBearerMetrics == nil {
		s.authConfig.ExternalBearerMetrics = &atomic.Pointer[ExternalBearerMetricsRecorder]{}
	}
	s.authConfig.ExternalBearerMetrics.Store(&m)
}

// SetGoogleValidatorCacheMetrics wires the Google-credential cache counter
// into the caching decorator constructed in New(). Logs a
// warning and does nothing if the configured validator isn't (or is no
// longer) that decorator — defensive only; production always wires
// NewCachingGoogleCredentialValidator there.
func (s *Server) SetGoogleValidatorCacheMetrics(m GoogleValidatorCacheMetricsRecorder) {
	setter, ok := s.authConfig.GoogleValidator.(interface {
		SetMetrics(GoogleValidatorCacheMetricsRecorder)
	})
	if !ok {
		slog.Warn("SetGoogleValidatorCacheMetrics: configured Google validator does not support metrics wiring; cache counter stays disabled",
			"validator_type", fmt.Sprintf("%T", s.authConfig.GoogleValidator))
		return
	}
	setter.SetMetrics(m)
}

// ExternalBearerSnapshotMetrics returns the always-on, in-process recorder
// for the external-bearer/cache/exchange counters, for GET
// /metrics (handlers_health.go) and for passing into
// NewOTelExternalBearerMetrics so the OTel-backed recorder dual-writes into
// the same instance. Never nil for a Server built through New().
func (s *Server) ExternalBearerSnapshotMetrics() *ExternalBearerSnapshotMetrics {
	return s.externalBearerSnapshot
}

// SetGEExchangeMetrics wires the GE exchange outcome counter (the
// ge_exchange.requests counter; see external_bearer_metrics.go for the
// closed label set and the real exported metric name). Unlike
// ExternalBearerMetrics above, handleGEGoogleExchange reads this directly
// off *Server (it is a Server method, not a captured-by-value closure), so a
// plain field set here — the same convention SetDBMetrics/SetDispatchMetrics/
// SetGCPTokenMetrics use — needs no atomic indirection. It is still read
// without a lock while this setter writes under s.mu, so — like
// gcpTokenMetrics — callers must call this before Start, not concurrently
// with request handling; cmd/server_foreground.go does this before
// hubSrv.Start.
func (s *Server) SetGEExchangeMetrics(m GEExchangeMetricsRecorder) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.geExchangeMetrics = m
}

// AddSharedDirInUseChecker registers a co-located broker's check for running
// containers binding legacy shared-dir paths. Safe to call concurrently.
func (s *Server) AddSharedDirInUseChecker(fn SharedDirInUseChecker) {
	if fn == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sharedDirInUseChecks = append(s.sharedDirInUseChecks, fn)
}

// SetSharedDirInUseChecker replaces the registered co-located shared-dir
// in-use checkers (nil clears them). Primarily used in tests.
func (s *Server) SetSharedDirInUseChecker(fn SharedDirInUseChecker) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if fn == nil {
		s.sharedDirInUseChecks = nil
		return
	}
	s.sharedDirInUseChecks = []SharedDirInUseChecker{fn}
}

func (s *Server) sharedDirInUseCheckers() []SharedDirInUseChecker {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if len(s.sharedDirInUseChecks) == 0 {
		return nil
	}
	out := make([]SharedDirInUseChecker, len(s.sharedDirInUseChecks))
	copy(out, s.sharedDirInUseChecks)
	return out
}

// SetLocalImageChecker wires a local container runtime into the image
// checker so it can verify images via the local Docker/Podman daemon.
// imagecheck.Checker.SetLocal is itself safe to call while checks run.
func (s *Server) SetLocalImageChecker(l imagecheck.LocalImageExister) {
	s.imageChecker.SetLocal(l)
	if mgr, ok := l.(imageManager); ok {
		// Under s.mu: this also runs after serving has started (broker
		// startup, the system-runtime PUT handler and the runtime reload
		// func), while handlers read the field through getImageManager.
		s.mu.Lock()
		s.imageManager = mgr
		s.mu.Unlock()
	}
}

// getImageManager returns the co-located runtime's image manager, or nil.
// Callers take one snapshot and use it for the whole operation.
func (s *Server) getImageManager() imageManager {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.imageManager
}

// GetMaintenanceState returns the runtime maintenance state.
func (s *Server) GetMaintenanceState() *MaintenanceState {
	return s.maintenance
}

// GetDemotionSafe returns a pointer to the process-level demotionSafe flag so
// it can be shared with the WebServer for proxy-auth login paths.
func (s *Server) GetDemotionSafe() *atomic.Bool {
	return &s.demotionSafe
}

// SetEventPublisher sets the event publisher for real-time SSE updates.
// SetGCPTokenGenerator sets the GCP token generator for agent identity.
func (s *Server) SetGCPTokenGenerator(g GCPTokenGenerator) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.gcpTokenGenerator = g
}

// SetGCPServiceAccountAdmin sets the GCP IAM admin client for minting service accounts.
func (s *Server) SetGCPServiceAccountAdmin(a GCPServiceAccountAdmin) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.gcpIAMAdmin = a
	s.wiRoleMembersCache.Clear()
}

// DenyUnknownFailOpen returns the configured deny-unknown fallback policy.
// server_foreground.go passes it to the PT checker as its policy source.
// It reflects reloads of server.hub.gcp_iam_deny_unknown_policy, so a
// checker that calls it per check follows the applied setting.
func (s *Server) DenyUnknownFailOpen() bool {
	return s.denyUnknownFailOpen.Load()
}

// SetSAAssignChecker replaces the caller-permission checker for the agent
// service-account assignment surface. Both SetSAAssignChecker and
// SetHookIdentityChecker should typically be called with the same cached
// checker instance so that the two surfaces share one cache.
func (s *Server) SetSAAssignChecker(c store.CallerPermissionChecker) {
	s.mu.Lock()
	old := s.saAssignChecker
	s.saAssignChecker = c
	s.mu.Unlock()

	// Drain stale entries from the outgoing checker. Entries cached under the
	// old checker's inner would produce decisions against the wrong backend
	// if the reference leaked (it shouldn't, but belt-and-suspenders).
	if cc, ok := old.(*CachedCallerPermissionChecker); ok {
		cc.InvalidateAll()
	}
}

// SetHookIdentityChecker replaces the caller-permission checker for the
// lifecycle-hook execution-identity surface.
func (s *Server) SetHookIdentityChecker(c store.CallerPermissionChecker) {
	s.mu.Lock()
	old := s.hookIdentityChecker
	s.hookIdentityChecker = c
	s.mu.Unlock()

	// Drain stale entries — same rationale as SetSAAssignChecker.
	if cc, ok := old.(*CachedCallerPermissionChecker); ok {
		cc.InvalidateAll()
	}
}

// invalidateActAsCache removes cached actAs decisions and Workload Identity
// role-member reads for a specific SA.
// Called after SA deletion and Hub-initiated IAM mutations (mint path).
// No-op for actAs checkers that do not support invalidation (e.g.
// DisabledCallerPermissionChecker when gcpIamCheckMode=off).
func (s *Server) invalidateActAsCache(saEmail string) {
	s.wiRoleMembersCache.Invalidate(saEmail)

	s.mu.RLock()
	assignChecker := s.saAssignChecker
	hookChecker := s.hookIdentityChecker
	s.mu.RUnlock()

	if c, ok := assignChecker.(*CachedCallerPermissionChecker); ok {
		c.InvalidateForSA(saEmail)
	}
	if c, ok := hookChecker.(*CachedCallerPermissionChecker); ok {
		c.InvalidateForSA(saEmail)
	}
}

// SetGCPProjectID sets the GCP project ID used for minting service accounts.
func (s *Server) SetGCPProjectID(projectID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.config.GCPProjectID = projectID
}

func (s *Server) SetEventPublisher(ep EventPublisher) {
	s.mu.Lock()
	if s.cleanupStarted {
		s.mu.Unlock()
		return
	}
	s.events = ep
	rec := s.eventStreamMetrics
	s.mu.Unlock()
	if p, ok := ep.(publishMetricsSetter); ok && rec != nil {
		p.SetPublishMetrics(rec)
	}
	if p, ok := ep.(inboxHintEnabledSetter); ok {
		p.SetInboxHintEnabled(func() bool {
			return s.experimentEnabled(experiments.InboxDashboard)
		})
	}
	if p, ok := ep.(inboxWaitingRecipientsSetter); ok {
		p.SetInboxWaitingRecipients(s.inboxWaitingHintRecipients)
	}
	if p, ok := ep.(conversationResolverSetter); ok {
		p.SetConversationResolver(s.resolveConversationForEvent)
	}
	// A running conduit stream re-check follows the new publisher.
	s.bindConduitAuthzEvents()
	s.bindConduitBrokerRevokeEvents()
	s.bindConduitGrantKeyEvents()
	s.bindProxyUserCacheInvalidationEvents()
	if s.brokerAuthService != nil {
		s.brokerAuthService.BindEventPublisher(ep)
	}
}

// SetCommandBus sets the inter-node dispatch signal bus. Nil is safe (treated
// as no-op). Called from the server-foreground init path after backend selection.
func (s *Server) SetCommandBus(cb CommandBus) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cleanupStarted {
		return
	}
	s.commandBus = cb
	if pgBus, ok := cb.(*PostgresCommandBus); ok {
		pgBus.SetOnReconnect(func() {
			if rec := s.dispatchMetrics; rec != nil {
				rec.IncCmdBusReconnects(context.Background(), 1)
			}
		})
	}
}

// StartNotificationDispatcher creates and starts the notification dispatcher
// if a subscription-capable EventPublisher is available. It uses a lazy getter for the
// AgentDispatcher so it works even if SetDispatcher is called later.
// Safe to call multiple times; subsequent calls are no-ops.
func (s *Server) StartNotificationDispatcher() {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.cleanupStarted || s.notificationDispatcher != nil {
		return // shutting down or already started
	}

	if _, isNoop := s.events.(noopEventPublisher); isNoop || s.events == nil {
		slog.Warn("Event publisher does not support subscriptions, notification dispatcher not started")
		return
	}

	nd := NewNotificationDispatcher(s.store, s.events, s.GetDispatcher, logging.Subsystem("hub.notifications"))
	nd.messageLog = s.dedicatedMessageLog
	nd.channelRegistryFn = s.currentChannelRegistry
	nd.webChatStoreFn = s.currentWebChatStore
	nd.autoWakeFn = s.autoWakeNotificationSubscriber
	nd.hasActiveAutoWakeFn = s.hasActiveAutoWake
	nd.idleSuspendGateFn = s.idleSuspendDeliveryGateActive
	nd.sessionStartStallGateFn = func() bool {
		return s.experimentEnabled(experiments.SessionStartStallDetection)
	}
	nd.autoSuspendThresholdFn = s.autoSuspendThreshold
	s.notificationDispatcher = nd
	s.notificationDispatcher.Start()
}

// StartLifecycleHookEvaluator creates and starts the lifecycle hook evaluator
// if a subscription-capable EventPublisher is available. The evaluator listens
// for authoritative agent phase transitions and fires matching lifecycle hooks
// asynchronously — it never blocks or aborts a transition.
// Safe to call multiple times; subsequent calls are no-ops.
func (s *Server) StartLifecycleHookEvaluator(opts ...EvaluatorOption) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.cleanupStarted || s.lifecycleHookEvaluator != nil {
		return // shutting down or already started
	}

	if _, isNoop := s.events.(noopEventPublisher); isNoop || s.events == nil {
		slog.Warn("Event publisher does not support subscriptions, lifecycle hook evaluator not started")
		return
	}

	// In multi-instance HA the active publisher is *PostgresEventPublisher,
	// which broadcasts every transition to ALL hub instances. With the in-memory
	// deduper each instance would fire the hook independently (duplicate
	// register/deregister), so the broadcast publisher MUST use the durable
	// store-backed CAS deduper. Select it from the publisher type; explicit
	// caller opts still take precedence (they are applied last).
	allOpts := opts
	if driver := deduperDriverForPublisher(s.events); driver != "" {
		allOpts = append([]EvaluatorOption{WithDBDriver(driver)}, opts...)
	}

	executor := NewHTTPExecutor(s.store, s.gcpTokenGenerator, s.auditLogger, logging.Subsystem("hub.lifecycle-hooks.executor"), s)
	ev := NewLifecycleHookEvaluator(s.store, s.events, executor, logging.Subsystem("hub.lifecycle-hooks"), allOpts...)
	s.lifecycleHookEvaluator = ev
	s.lifecycleHookEvaluator.Start()
}

// StartMessageBroker creates and starts the message broker proxy if a
// subscription-capable EventPublisher is available. The broker enables pub/sub message
// routing with topic-based subscriptions and broadcast fan-out.
// Safe to call multiple times; subsequent calls are no-ops.
func (s *Server) StartMessageBroker(b eventbus.EventBus) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.cleanupStarted || s.messageBrokerProxy != nil {
		return // shutting down or already started
	}

	if _, isNoop := s.events.(noopEventPublisher); isNoop || s.events == nil {
		slog.Warn("Event publisher does not support subscriptions, message broker proxy not started")
		return
	}

	proxy := NewMessageBrokerProxy(b, s.store, s.events, s.GetDispatcher, logging.Subsystem("hub.broker"))
	proxy.messageLog = s.dedicatedMessageLog
	proxy.webChatStore = s.webChatStore // DM watermark stamping after persist
	proxy.memberFanout = s.fanOutThreadMessageToMembersAsync
	// Phase 2 D5: inject cross-project message authorization into the broker.
	// At delivery/retry time, re-evaluate authorization using the current
	// policy state (not the cached state from enqueue time).
	proxy.messageAuthorizer = func(ctx context.Context, senderID string, targetAgent *store.Agent) *MessageDecision {
		// Only reauthorize agent-to-agent messages where sender and target
		// are in different projects (cross-project). Same-project messages
		// were already authorized at enqueue time and don't need rechecking.
		senderAgent, err := s.store.GetAgent(ctx, senderID)
		if err != nil || senderAgent == nil {
			// Sender not found or nil — could be a user sender or deleted agent.
			// User messages don't need cross-project reauthorization.
			return nil
		}
		if senderAgent.ProjectID == targetAgent.ProjectID {
			// Same project — no cross-project reauthorization needed.
			return nil
		}
		// Cross-project: build an identity wrapper and evaluate.
		// We use a minimal identity from the stored agent record since the
		// original credential is not available at retry time.
		agentIdent := &storedAgentIdentity{agent: senderAgent}
		decision := s.EvaluateAgentMessage(ctx, agentIdent, targetAgent)
		return &decision
	}
	proxy.recordArtifactRefs = s.recordMessageArtifacts
	proxy.recordHumanMentions = s.recordHumanMentions
	proxy.recordMessageRecipient = s.recordMessageRecipient
	proxy.holdOrDispatch = s.holdOrDispatch
	proxy.SetIdleSuspendGate(s.idleSuspendDeliveryGateActive)
	s.messageBrokerProxy = proxy
	proxy.Start()

	// Wire broker proxy to notification dispatcher so user notifications
	// flow through the broker plugin instead of the channel registry.
	if s.notificationDispatcher != nil {
		s.notificationDispatcher.SetBrokerProxy(proxy)
	}
}

// GetControlChannelManager returns the control channel manager.
func (s *Server) GetControlChannelManager() *ControlChannelManager {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.controlChannel
}

// getBrokerClient returns the server's hybrid broker client, or nil.
// Callers take one snapshot and use it for the whole operation.
func (s *Server) getBrokerClient() *HybridBrokerClient {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.brokerClient
}

// CreateAuthenticatedDispatcher creates an HTTPAgentDispatcher with authenticated
// broker communication. This dispatcher signs outgoing requests to Runtime Brokers
// using HMAC authentication based on shared secrets stored in the database.
// It also supports control channel fallback for NAT traversal.
func (s *Server) CreateAuthenticatedDispatcher() *HTTPAgentDispatcher {
	// Create authenticated HTTP client
	httpClient := NewAuthenticatedBrokerClient(s.store, s.config.Debug)

	// Wrap with hybrid client that prefers control channel
	var client RuntimeBrokerClient
	if s.controlChannel != nil {
		hbc := NewHybridBrokerClient(s.controlChannel, httpClient, &hmacBrokerSigner{store: s.store}, s.config.Debug)
		hbc.SetAffinityLookup(StoreAffinityLookup(s.store, 0))
		// Transient broker operations go through the conduit Router when
		// hub.conduit is on and the broker's session lists them.
		hbc.SetConduitRouting(s.newRoutedBrokerTunnel())
		if statelessBrokerID := s.GetStatelessEmbeddedBrokerID(); statelessBrokerID != "" {
			hbc.SetStatelessLocalBrokers([]string{statelessBrokerID})
		}
		s.mu.Lock()
		s.brokerClient = hbc
		s.mu.Unlock()
		client = hbc
	} else {
		client = httpClient
	}

	dispatcher := NewHTTPAgentDispatcherWithClient(s.store, client, s.config.Debug, logging.Subsystem("hub.dispatcher"))
	dispatcher.SetStorageLayout(s.projectStorageLayout)
	dispatcher.SetInitFirewall(func() firewallpolicy.Policy { return s.config.InitFirewall })
	dispatcher.SetWorkspaceStorage(s.GetStorage)
	dispatcher.SetHostedMode(!s.config.Workstation)
	dispatcher.SetHostedHarnessConfigCheck(s.checkStoredHostedHarnessConfig)
	dispatcher.SetHostedTemplateCheck(s.checkStoredHostedTemplate)
	dispatcher.SetHostedWorkspaceResolver(s.projectWorkspaceResolved)
	dispatcher.SetAllowedCloneHosts(s.config.AllowedCloneHosts)

	// Configure token generator if available
	if s.agentTokenService != nil {
		dispatcher.SetTokenGenerator(s)
	} else if s.config.Debug {
		slog.Warn("No agent token service configured - agents won't have Hub credentials")
	}

	// Set Hub endpoint if configured
	if agentHubEndpoint := s.HubEndpointFor(HubEndpointForAgents); agentHubEndpoint != "" {
		dispatcher.SetHubEndpoint(agentHubEndpoint)
		if s.config.Debug {
			slog.Debug("Dispatcher hub endpoint configured", "endpoint", endpointURLForAudit(agentHubEndpoint))
		}
	} else if s.config.Debug {
		slog.Warn("No hub.endpoint configured - agents won't know how to reach Hub")
		slog.Info("Configure via: hub.endpoint in server.yaml or SCION_SERVER_HUB_ENDPOINT env var")
	}

	// Set the agent-only endpoint override, if configured. This only changes
	// what gets injected into agents as SCION_HUB_ENDPOINT; every other use
	// of s.config.HubEndpoint (invite links, chat-bridge links, OIDC issuer
	// default, cloudrun_invoker audience default) is untouched. It applies to
	// agents on every broker attached to this Hub, including remote brokers,
	// so log it at Info (not Debug-only) so operators notice it at startup.
	if s.config.AgentEndpoint != "" {
		dispatcher.SetAgentEndpoint(s.config.AgentEndpoint)
		slog.Info("server.hub.agent_endpoint is set: agents on every broker attached to this Hub, including remote brokers, will report to this URL instead of the hub's regular endpoint",
			"agent_endpoint", endpointURLForAudit(s.config.AgentEndpoint), "hub_endpoint", endpointURLForAudit(s.HubEndpointFor(HubEndpointForAgents)))
	}

	// Set Hub name so agent log entries carry the hub label.
	if s.config.HubName != "" {
		dispatcher.SetHubName(s.config.HubName)
	}

	// Pass hub ID and secret backend to dispatcher if configured
	dispatcher.SetHubID(s.hubID)
	if s.secretBackend != nil {
		dispatcher.SetSecretBackend(s.secretBackend)
	}
	if s.authzService != nil {
		dispatcher.SetAuthzService(s.authzService)
	}

	// Wire the GitHub App token minter unconditionally; the minter checks live
	// GitHubAppConfig so an App configured at runtime via the admin API or
	// operational settings takes effect without restarting the Hub.
	dispatcher.SetGitHubAppMinter(s)
	// Wire Jira credential delivery unconditionally; deliverJira checks the live
	// hub.jira_integration experiment and authoritative persisted site config on
	// every dispatch so runtime toggles take effect without restarting the Hub.
	dispatcher.SetJiraCredentialProvider(s)
	// Personal git tokens go only to the GitHub host, which follows the
	// configured GitHub API base URL whether or not an App is configured.
	dispatcher.SetGitHubWebHostProvider(s.personalTokenGitHubHost)

	// Wire cross-node lifecycle dispatch deps (B4-2) so the dispatcher
	// can handle ErrLifecycleDeferred from route-gated Start/Stop/Restart
	// by writing durable intent, signaling the owning node, and waiting
	// for the terminal phase. In SQLite mode events/commandBus are no-ops,
	// and route() always returns routeLocal, so this never triggers.
	dispatcher.SetCrossNodeDeps(s.events, s.commandBus)
	if s.dispatchMetrics != nil {
		dispatcher.SetDispatchMetrics(s.dispatchMetrics)
	}

	// Configure transport token minter if available
	if s.transportMinter != nil && s.transportAudience != "" {
		dispatcher.SetTransportMinter(s.transportMinter, s.transportAudience, s.transportMode)
	}

	// Wire resource hash repair so the dispatcher can auto-fix stale DB
	// manifests when the shared GCS bucket was updated by another hub.
	dispatcher.SetHarnessConfigRepairer(s.syncHarnessConfigFromStorage)
	dispatcher.SetTemplateRepairer(s.syncTemplateFromStorage)

	// Resolve Hub-registry skills at dispatch as the agent's creator so the
	// broker never needs to read non-public skills with its own identity (#1784).
	dispatcher.SetSkillPreResolver(s.preResolveAgentSkills)

	// Start/restart always resolve as the agent's recorded creator, so a
	// re-provision reached through either verb resolves the same set for a
	// given agent regardless of which permitted principal dispatches it
	// (ptone/scion#1994).
	dispatcher.SetCreatorSkillPreResolver(s.preResolveAgentSkillsAsCreator)

	// Provision credentials are limited to the keys the agent's gh://
	// skill references can use, so the dispatcher reads the same merged
	// references the pre-resolvers do.
	dispatcher.SetSkillRefLister(s.dispatchSkillRefs)

	// Refuse a start or restart of an agent that is held or not in good
	// standing before any broker call (ptone/scion#3433). SetDispatcher
	// installs it too, for every dispatcher attached to the server.
	dispatcher.SetRequiredStandingCheck(s.dispatchStandingCheck)
	dispatcher.SetShutdownGate(s.dispatchShutdownGate)
	dispatcher.SetLifecycleCounters(s.lifecycleCounters)

	// Wire the hub's operational agent_defaults so dispatch can carry the
	// limit/resource ones to the broker's low-precedence tier. The accessor
	// takes s.mu; it returns the zero value in file mode, where the wire field
	// is then omitted and broker behaviour is unchanged.
	dispatcher.SetHubAgentDefaultsProvider(s.hubAgentDefaults)
	dispatcher.SetAgentLimitsProvider(s.agentLimitCeilings)
	// The shared-budget resource ceiling of a charged dispatch
	// (ptone/scion#12807): the broker refuses a resolved request above it.
	dispatcher.SetBudgetCeilingProvider(func(ctx context.Context, agent *store.Agent) (*api.ResourceCeiling, error) {
		return agentBudgetCeiling(ctx, s, agent)
	})
	dispatcher.SetHomeStorageProvider(func() opsettings.HomeStorageSettings {
		ops := s.operationalSettings.Load()
		if ops == nil {
			return opsettings.HomeStorageSettings{}
		}
		hs := ops.HomeStorage()
		if hs.Homes == config.HomeStorageBackendNFS && !s.experimentEnabled(experiments.K8sNFSHome) {
			return opsettings.HomeStorageSettings{}
		}
		return hs
	})

	// Hub telemetry default and template job config (ptone/scion#4222).
	dispatcher.SetHubTelemetryProvider(s.hubTelemetryDefault)
	dispatcher.SetTelemetryEnforcedProvider(s.telemetryEnforced)
	dispatcher.SetTemplateJobConfigProvider(s.templateJobConfigByID)

	// Wire the async agent launch settings. Enabled is always true; the
	// timeout and keepalive are static after startup.
	dispatcher.SetAsyncLaunchSettingsProvider(s.asyncLaunchSettings)
	dispatcher.SetAutoExposePortsDefaultProvider(s.autoExposePortsDefault)
	dispatcher.SetDispatchExperimentsProvider(s.dispatchExperiments)
	dispatcher.SetAgentSecretsEnabledProvider(func() bool { return s.experimentEnabled(experiments.AgentSecrets) })
	dispatcher.SetPreserveRefreshedAuthOnResumeEnabledProvider(func() bool { return s.experimentEnabled(experiments.PreserveRefreshedAuthOnResume) })
	dispatcher.SetAuthSecretRefreshWritebackEnabledProvider(func() bool { return s.experimentEnabled(experiments.AuthSecretRefreshWriteback) })
	dispatcher.SetProjectSSHKeyEnabledProvider(func() bool { return s.experimentEnabled(experiments.ProjectSSHKey) })
	dispatcher.SetApplicationsEnabledProvider(func() bool { return s.applicationsEnabled() })
	dispatcher.SetSCMMultiProviderEnabledProvider(func() bool { return s.experimentEnabled(experiments.SCMMultiProvider) })
	dispatcher.SetConduitPolicyProvider(s.conduitAgentPolicy)

	// Set image registry so bare image names are rewritten before dispatch.
	// It is read per dispatch, so a saved image_registry applies to the
	// next agent (ptone/scion#3904).
	dispatcher.SetImageRegistryProvider(s.dispatchImageRegistryFor)
	// image_tag (ptone/scion#6625): read per dispatch, "" when no tag
	// applies (imageTagStateOf).
	dispatcher.SetImageTagProvider(s.dispatchImageTagFor)
	// Image digest pinning (ptone/scion#6858 Phase 4): read per dispatch,
	// nil when hub.image_digest_pinning is off or no manifest is loaded.
	dispatcher.SetImageDigestsProvider(func() map[string]string {
		if !s.experimentEnabled(experiments.ImageDigestPinning) || s.config.ImageDigestManifest == nil {
			return nil
		}
		return s.config.ImageDigestManifest.CloneDigests()
	})

	return dispatcher
}

// agentHeartbeatTimeoutHandler returns a recurring handler function that marks
// agents as offline when their last heartbeat exceeds a 2-minute threshold.
// It publishes status events for each affected agent so SSE subscribers and the
// notification system are informed.
func (s *Server) agentHeartbeatTimeoutHandler() func(ctx context.Context) {
	return func(ctx context.Context) {
		// Tight timeout: fail fast if DB connections are saturated rather than
		// holding a connection while waiting, which worsens the thundering herd.
		ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()

		threshold := time.Now().Add(-2 * time.Minute)

		agents, err := s.store.MarkStaleAgentsOffline(ctx, threshold)
		if err != nil {
			slog.Error("Scheduler: heartbeat timeout check failed", "error", err)
			return
		}

		for i := range agents {
			s.events.PublishAgentStatus(withPriorAgentActivity(ctx, agents[i].PriorActivity), &agents[i])
		}

		if len(agents) > 0 {
			slog.Info("Scheduler: marked stale agents as offline",
				"count", len(agents), "threshold", threshold)
		}
	}
}

// agentStalledDetectionHandler returns a recurring handler function that marks
// agents as stalled when their last activity event exceeds the stalled threshold
// but they still have a recent heartbeat (process alive but hung).
// It publishes status events for each affected agent so SSE subscribers and the
// notification system are informed.
// When AutoSuspendStalled is enabled, stalled agents are additionally handed
// to the auto-suspend worker (enqueueAutoSuspend), which suspends them
// (container stopped, phase set to "suspended") after the tick returns.
// agentHeartbeatRecency is how recent last_seen must be for the stalled and
// idle auto-suspend sweeps (and the idle worker's fresh-read check) to treat
// an agent's container as online.
const agentHeartbeatRecency = 2 * time.Minute

// ThinkingStalledThreshold is the minimum inactivity window before a running
// agent in activity "thinking" (waiting on a model call) is marked stalled.
// The effective thinking threshold is max(StalledThreshold, ThinkingStalledThreshold)
// so raising stalled_threshold above 20m never makes thinking stricter than
// other activities.
const ThinkingStalledThreshold = 20 * time.Minute

func (s *Server) agentStalledDetectionHandler() func(ctx context.Context) {
	return func(ctx context.Context) {
		// Tight timeout: fail fast if DB connections are saturated rather than
		// holding a connection while waiting, which worsens the thundering herd.
		// It bounds the whole tick: the auto-suspends run on the
		// auto-suspend worker, not here (ptone/scion#4387).
		tickCtx, cancel := context.WithTimeout(ctx, stalledDetectionTimeout)
		defer cancel()

		s.mu.RLock()
		stalledThreshold := s.config.StalledThreshold
		s.mu.RUnlock()

		thinkingThreshold := max(stalledThreshold, ThinkingStalledThreshold)
		now := time.Now()
		cutoffs := store.StallCutoffs{
			Activity: now.Add(-stalledThreshold),
			Thinking: now.Add(-thinkingThreshold),
		}
		heartbeatRecency := now.Add(-agentHeartbeatRecency)

		agents, err := s.store.MarkStalledAgents(tickCtx, cutoffs, heartbeatRecency)
		if err != nil {
			slog.Error("Scheduler: stalled detection check failed", "error", err)
			return
		}

		stallDetectionOn := s.experimentEnabled(experiments.SessionStartStallDetection)
		for i := range agents {
			s.events.PublishAgentStatus(withPriorAgentActivity(tickCtx, agents[i].StalledFromActivity), &agents[i])
			if stallDetectionOn && sessionstall.IsSessionStalled(&agents[i]) {
				s.expireHeldMessagesForAgent(tickCtx, agents[i].ID, sessionstall.ReasonSessionStartTimeout, store.MessageHoldKindReady)
			}
		}

		if len(agents) > 0 {
			slog.Info("Scheduler: marked stalled agents",
				"count", len(agents), "stalled_threshold", stalledThreshold, "thinking_threshold", thinkingThreshold)
		}

		// Auto-suspend stalled agents if enabled.
		s.mu.RLock()
		autoSuspend := s.config.AutoSuspendStalled
		s.mu.RUnlock()

		if autoSuspend && len(agents) > 0 && !dispatcherInitializing(s) {
			var suspendable []store.Agent
			for i := range agents {
				if s.neverSuspendActive(&agents[i]) {
					continue
				}
				suspendable = append(suspendable, agents[i])
			}
			if len(suspendable) > 0 {
				s.enqueueAutoSuspend(suspendable)
			}
		}
	}
}

// agentIdleSuspendHandler returns the recurring sweep for idle auto-suspend
// (ptone/scion#7826 phase 3). When both the lifecycle.idle_suspend experiment
// and server.hub.auto_suspend_idle are enabled, running agents with a fresh
// heartbeat whose suspend-eligible activity (idle, completed, harness_error)
// has held since before now - idle_suspend_after are handed to the
// auto-suspend worker with suspend_reason=idle.
func (s *Server) agentIdleSuspendHandler() func(ctx context.Context) {
	return func(ctx context.Context) {
		if !s.experimentEnabled(experiments.IdleSuspend) {
			return
		}
		if dispatcherInitializing(s) {
			slog.Debug("Scheduler: deferring idle auto-suspend check until dispatcher is configured")
			return
		}
		// Settle idle suspends whose stop landed but whose record did not,
		// before selecting new candidates. It needs only the experiment: a
		// claim exists only because the sweep ran, and the operator turning
		// auto_suspend_idle off must not strand it.
		s.recoverIdleSuspendClaims(ctx)

		enabled, after := s.idleSuspendSettings()
		if !enabled {
			return
		}

		budget := s.idleAutoSuspendAvailableSlots()
		if budget <= 0 {
			return
		}

		tickCtx, cancel := context.WithTimeout(ctx, stalledDetectionTimeout)
		defer cancel()

		now := time.Now()
		cutoff := now.Add(-after)
		heartbeatRecency := now.Add(-agentHeartbeatRecency)
		liveWorkCutoff := now.Add(-store.LiveWorkFreshness)
		// Rows an abandoned idle suspend left stamped are not selected until the
		// backoff passes (also not in the tick that abandoned them).
		backoffCutoff := now.Add(-idleSuspendBackoff())

		pageSize := budget
		if pageSize < 64 {
			pageSize = 64
		}
		memo := newHarnessTypeMemo()
		var (
			selected []store.Agent
			cursor   *store.IdleSuspendCursor
		)
		excludeNeverSuspend := s.experimentEnabled(experiments.NeverSuspend)
		for len(selected) < budget && tickCtx.Err() == nil {
			page, err := s.store.ListIdleSuspendCandidates(tickCtx, cutoff, heartbeatRecency, liveWorkCutoff, backoffCutoff, cursor, pageSize, excludeNeverSuspend)
			if err != nil {
				slog.Error("Scheduler: idle auto-suspend check failed", "error", err)
				return
			}
			if len(page) == 0 {
				break
			}
			prevCursor := cursor
			for i := range page {
				c := page[i]
				if c.ActivitySince != nil {
					cursor = &store.IdleSuspendCursor{ActivitySince: *c.ActivitySince, ID: c.ID}
				}
				if s.isAutoSuspendQueued(c.ID) {
					continue
				}
				if ok, harnessType, skipReason := s.harnessSupportsResumeMemo(tickCtx, &c, memo); !ok {
					s.logIdleSuspendNonResumable(&c, harnessType, skipReason)
					continue
				}
				selected = append(selected, c)
				if len(selected) >= budget {
					break
				}
			}
			if len(page) < pageSize || cursor == prevCursor {
				break
			}
		}
		if len(selected) > 0 {
			slog.Info("Scheduler: selected idle auto-suspend candidates",
				"count", len(selected), "idle_suspend_after", after)
			s.enqueueAutoSuspendWithReason(selected, state.SuspendReasonIdle)
		}
	}
}

// stalledDetectionTimeout bounds the stalled-detection and idle-suspend ticks.
// A variable so tests can shorten it.
var stalledDetectionTimeout = 15 * time.Second

// autoSuspendStartWindow is how long after a batch of auto-suspends begins
// a new agent's auto-suspend may still start: one agent's stop budget. Each
// started agent then runs under its own stopWriteBudget, so a batch ends at
// most autoSuspendStartWindow() + stopWriteBudget() after it began. Agents
// not reached in the window are left running. A variable so tests can change it.
var autoSuspendStartWindow = stopWriteBudget

// autoSuspendStalledAgents suspends a batch of agents that were marked stalled.
func (s *Server) autoSuspendStalledAgents(ctx context.Context, agents []store.Agent) {
	items := make([]autoSuspendItem, len(agents))
	for i := range agents {
		items[i] = autoSuspendItem{agent: agents[i], reason: state.SuspendReasonStalled}
	}
	s.autoSuspendAgents(ctx, items)
}

// autoSuspendAgents suspends a batch of candidate agents one after another
// (autoSuspendAgent). The auto-suspend worker calls it with the
// server-lifetime ctx. Each agent's auto-suspend is bounded on its own, so a
// slow agent does not cut the ones after it; new agents are started only
// within autoSuspendStartWindow, and not once ctx is done (server shutdown).
func (s *Server) autoSuspendAgents(ctx context.Context, items []autoSuspendItem) {
	if dispatcherInitializing(s) {
		slog.Debug("Scheduler: skipping auto-suspend batch while dispatcher is initializing",
			"count", len(items))
		return
	}
	dispatcher := s.GetDispatcher()
	suspended := 0
	windowEnd := time.Now().Add(autoSuspendStartWindow())

	for i := range items {
		if ctx.Err() != nil || !time.Now().Before(windowEnd) {
			slog.Warn("Scheduler: auto-suspend batch stopped; remaining agents left running",
				"remaining", len(items)-i, "window", autoSuspendStartWindow(), "error", ctx.Err())
			break
		}
		if s.autoSuspendAgent(ctx, dispatcher, &items[i].agent, items[i].reason) {
			suspended++
		}
	}

	if suspended > 0 {
		slog.Info("Scheduler: auto-suspended agents", "count", suspended)
	}
}

// autoSuspendStalledAgent suspends one agent that was marked stalled.
func (s *Server) autoSuspendStalledAgent(ctx context.Context, dispatcher AgentDispatcher, snapshot *store.Agent) bool {
	return s.autoSuspendAgent(ctx, dispatcher, snapshot, state.SuspendReasonStalled)
}

// autoSuspendAgent suspends one candidate agent for reason (stalled or idle)
// and reports whether the suspension was recorded. It stops the container via
// the dispatcher and transitions the phase to suspended, under its own
// stopWriteBudget detached from ctx. The agent is re-read first and skipped
// unless all reason-specific and shared guards hold on the fresh row.
func (s *Server) autoSuspendAgent(ctx context.Context, dispatcher AgentDispatcher, snapshot *store.Agent, reason state.SuspendReason) bool {
	if reason == "" {
		reason = state.SuspendReasonStalled
	}
	// The agent's own bound, detached from the tick and from the agents
	// before it (ptone/scion#4387): the stop budget, as for a single suspend.
	ctx, cancel := detachStopFromClient(ctx, stopWriteBudget())
	defer cancel()

	agent, err := s.store.GetAgent(ctx, snapshot.ID)
	if errors.Is(err, store.ErrNotFound) || (err == nil && !agent.DeletedAt.IsZero()) {
		// Deleted while it waited: nothing to suspend.
		slog.Info("Scheduler: skipping auto-suspend; agent no longer exists",
			"agent_id", snapshot.ID, "agent_name", snapshot.Name)
		return false
	}
	if err != nil {
		slog.Error("Scheduler: auto-suspend could not re-read agent",
			"agent_id", snapshot.ID, "agent_name", snapshot.Name, "error", err)
		return false
	}
	if s.neverSuspendActive(agent) {
		slog.Info("Scheduler: skipping auto-suspend; agent has never-suspend policy",
			"agent_id", agent.ID, "agent_name", agent.Name, "suspend_reason", reason)
		return false
	}

	now := time.Now()
	var idleCond store.IdleSuspendCondition
	switch reason {
	case state.SuspendReasonIdle:
		if !s.experimentEnabled(experiments.IdleSuspend) {
			slog.Info("Scheduler: skipping idle auto-suspend; experiment disabled",
				"agent_id", agent.ID, "agent_name", agent.Name)
			return false
		}
		enabled, after := s.idleSuspendSettings()
		if !enabled {
			slog.Info("Scheduler: skipping idle auto-suspend; auto_suspend_idle disabled",
				"agent_id", agent.ID, "agent_name", agent.Name)
			return false
		}
		cutoff := now.Add(-after)
		heartbeatCutoff := now.Add(-agentHeartbeatRecency)
		if agent.Phase != string(state.PhaseRunning) ||
			(agent.RunIntent != "" && agent.RunIntent != store.RunIntentRunning) ||
			agent.RunID != snapshot.RunID ||
			agent.Activity != snapshot.Activity ||
			!state.Activity(agent.Activity).IsSuspendEligible() ||
			agent.ActivitySince == nil ||
			!agent.ActivitySince.Before(cutoff) ||
			(agent.LastDeliveryAt != nil && !agent.LastDeliveryAt.Before(cutoff)) ||
			(agent.LastAttachedAt != nil && !agent.LastAttachedAt.Before(cutoff)) ||
			agent.LastSeen.IsZero() ||
			agent.LastSeen.Before(heartbeatCutoff) {
			slog.Info("Scheduler: skipping idle auto-suspend; agent no longer eligible in the same run",
				"agent_id", agent.ID, "agent_name", agent.Name,
				"phase", agent.Phase, "activity", agent.Activity)
			return false
		}
		idleCond = store.IdleSuspendCondition{
			RunID:            agent.RunID,
			Activity:         agent.Activity,
			ActivitySince:    *agent.ActivitySince,
			IdleSuspendAfter: after,
			HeartbeatRecency: agentHeartbeatRecency,
			ClaimTTL:         idleSuspendClaimLease(),
			ClaimBackoff:     idleSuspendBackoff(),
		}
	default:
		if agent.IdleSuspendClaimLeaseActive || agent.Phase != string(state.PhaseRunning) || agent.Activity != string(state.ActivityStalled) || agent.RunID != snapshot.RunID {
			slog.Info("Scheduler: skipping auto-suspend; agent no longer stalled in the same run",
				"agent_id", agent.ID, "agent_name", agent.Name, "phase", agent.Phase, "activity", agent.Activity)
			return false
		}
		// Skip agents that stalled while initializing: the harness never
		// showed it was reading input, so a long start (or a lost readiness
		// report) is not idleness and must not suspend the agent. The stall
		// marker itself still applies, for visibility.
		if agent.StalledFromActivity == string(state.ActivityInitializing) {
			slog.Info("Scheduler: skipping auto-suspend; agent stalled while initializing",
				"agent_id", agent.ID, "agent_name", agent.Name)
			return false
		}
	}

	// Skip agents whose container reported live work recently
	// (ptone/scion#7855): a running tool call or background job is never
	// suspended, even when it no longer suppresses the stall marker.
	if agent.HasRecentLiveWork(now) {
		slog.Info("Scheduler: skipping auto-suspend; agent has live work",
			"agent_id", agent.ID, "agent_name", agent.Name)
		return false
	}

	// Skip agents whose harness does not support resume — suspending
	// them would imply resumability that doesn't exist.
	if ok, harnessType, skipReason := s.harnessSupportsResume(ctx, agent); !ok {
		harnessConfig := ""
		if agent.AppliedConfig != nil {
			harnessConfig = agent.AppliedConfig.HarnessConfig
		}
		slog.Info("Scheduler: skipping auto-suspend; harness does not support resume",
			"agent_id", agent.ID, "agent_name", agent.Name,
			"harness_config", harnessConfig, "harness", harnessType, "reason", skipReason)
		return false
	}

	// Skip agents with an active deletion, reincarnation or in-flight
	// lifecycle operation; otherwise claim the lifecycle op across the stop
	// dispatch and status write.
	if deletionActive(agent) || reincarnationInFlight(agent) {
		slog.Info("Scheduler: skipping auto-suspend; lifecycle operation active on agent",
			"agent_id", agent.ID, "agent_name", agent.Name, "suspend_reason", reason)
		return false
	}
	endLifecycleOp, ok := s.tryBeginLifecycleOp(agent.ID)
	if !ok {
		slog.Info("Scheduler: skipping auto-suspend; lifecycle operation already in flight",
			"agent_id", agent.ID, "agent_name", agent.Name, "suspend_reason", reason)
		return false
	}
	// The op ends when this function returns (including after a panic,
	// which runAutoSuspendBatch recovers), or earlier, right after the
	// status write below. endLifecycleOp is idempotent.
	defer endLifecycleOp()
	var captured *capturedScreen
	if agent.RuntimeBrokerID != "" {
		if dispatcher == nil {
			slog.Error("Scheduler: cannot auto-suspend agent because dispatcher is nil",
				"agent_id", agent.ID, "agent_name", agent.Name)
			return false
		}
		// Run the ephemeral workspace check (ptone/scion#3819) and pre-suspend
		// terminal screen capture (ptone/scion#8530) concurrently before
		// claiming so the broker round-trips stay outside the claim window.
		captured = s.preSuspendProbes(ctx, dispatcher, agent, false)
	}
	supersedes := agent.StartClaimID
	preStopRetained := string(state.RetainedSuspendActivity(
		state.Activity(agent.Activity),
		state.Activity(agent.StalledFromActivity),
	))
	preStopMessage := agent.Message
	var (
		priorIntent        store.RunIntent
		intentAt           time.Time
		claimUntil         time.Time
		claimedAutoSuspend bool
	)
	if reason == state.SuspendReasonIdle {
		if !s.experimentEnabled(experiments.IdleSuspend) {
			s.clearWorkspaceAtStop(ctx, agent)
			slog.Info("Scheduler: skipping idle auto-suspend; experiment disabled before claim",
				"agent_id", agent.ID, "agent_name", agent.Name)
			return false
		}
		enabledNow, afterNow := s.idleSuspendSettings()
		if !enabledNow {
			s.clearWorkspaceAtStop(ctx, agent)
			slog.Info("Scheduler: skipping idle auto-suspend; auto_suspend_idle disabled before claim",
				"agent_id", agent.ID, "agent_name", agent.Name)
			return false
		}
		idleCond.IdleSuspendAfter = afterNow
		idleCond.RequireSuspendPolicyAuto = s.experimentEnabled(experiments.NeverSuspend)
		priorIntent, intentAt, claimUntil, err = s.claimIdleSuspend(ctx, agent, idleCond)
		if errors.Is(err, store.ErrIdleSuspendPrecondition) {
			s.clearWorkspaceAtStop(ctx, agent)
			attrs := []any{"agent_id", agent.ID, "agent_name", agent.Name, "hub_now", time.Now().UTC()}
			var preErr *store.IdleSuspendPreconditionError
			if errors.As(err, &preErr) {
				attrs = append(attrs, "predicate", preErr.Predicate)
				attrs = append(attrs, preErr.Attrs...)
			}
			slog.Info("Scheduler: skipping idle auto-suspend; precondition lost before stop", attrs...)
			return false
		}
		if err != nil {
			s.clearWorkspaceAtStop(ctx, agent)
			slog.Error("Scheduler: idle auto-suspend claim failed",
				"agent_id", agent.ID, "agent_name", agent.Name, "error", err)
			return false
		}
		claimedAutoSuspend = true
		// The claim is cleared on a definite stop refusal (below), after the
		// suspension is recorded, and by any user or hub lifecycle write. It is
		// kept when the commit write fails, when the commit guard rejects and
		// when the stop's outcome is unknown: the expired claim is what lets
		// the idle sweep record suspended(idle) later (recoverIdleSuspendClaims,
		// "Suspend commit and recovery protocol").
	} else {
		stalledCond := store.StalledSuspendCondition{
			RunID:                    agent.RunID,
			ClaimTTL:                 idleSuspendClaimLease(),
			AllowedStartClaimID:      supersedes,
			RequireSuspendPolicyAuto: s.experimentEnabled(experiments.NeverSuspend),
		}
		priorIntent, intentAt, claimUntil, err = s.claimStalledSuspend(ctx, agent, stalledCond)
		if errors.Is(err, store.ErrAgentNeverSuspend) {
			s.clearWorkspaceAtStop(ctx, agent)
			slog.Info("Scheduler: skipping stalled auto-suspend; agent has never-suspend policy",
				"agent_id", agent.ID, "agent_name", agent.Name)
			return false
		}
		if errors.Is(err, store.ErrIdleSuspendPrecondition) {
			s.clearWorkspaceAtStop(ctx, agent)
			attrs := []any{"agent_id", agent.ID, "agent_name", agent.Name, "hub_now", time.Now().UTC()}
			var preErr *store.IdleSuspendPreconditionError
			if errors.As(err, &preErr) {
				attrs = append(attrs, "predicate", preErr.Predicate)
				attrs = append(attrs, preErr.Attrs...)
			}
			slog.Info("Scheduler: skipping stalled auto-suspend; precondition lost before stop", attrs...)
			return false
		}
		if err != nil {
			s.clearWorkspaceAtStop(ctx, agent)
			slog.Error("Scheduler: auto-suspend intent write failed",
				"agent_id", agent.ID, "agent_name", agent.Name, "error", err)
			return false
		}
		claimedAutoSuspend = true
	}
	endAutoSuspend := s.autoSuspending.begin(agent.ID, reason)
	defer endAutoSuspend()
	stalledClaimCleanupOnPanic := claimedAutoSuspend && reason != state.SuspendReasonIdle
	defer func() {
		if stalledClaimCleanupOnPanic {
			if priorIntent == store.RunIntentRunning {
				rctx, rcancel := finalizationContext(ctx)
				_, _ = s.store.RevertRunIntent(rctx, agent.ID, store.RunIntentStopped, intentAt, store.RunIntentRunning)
				rcancel()
			}
			s.clearIdleSuspendClaimBestEffort(ctx, agent.ID)
		}
	}()
	stopRunID := agent.RunID
	suspendOutcome := stopOutcome()
	if agent.RuntimeBrokerID != "" {
		// As for stop and suspend, the dispatch is bounded by
		// syncDispatch (ptone/scion#4247).
		if err := syncDispatch(ctx, func(dctx context.Context) error {
			var (
				outcome SuspendOutcome
				derr    error
			)
			if sd := s.suspendDispatcher(dispatcher); sd != nil {
				outcome, derr = sd.DispatchAgentSuspend(dctx, agent)
			} else {
				outcome, derr = stopOutcome(), dispatcher.DispatchAgentStop(dctx, agent)
			}
			if derr == nil {
				suspendOutcome = outcome
				slog.Info("Scheduler: auto-suspend dispatched", "agent_id", agent.ID, "suspend_mode", outcome.Mode)
			}
			return derr
		}); err != nil {
			s.logStopRunMismatch(agent, "auto-suspend", err)
			slog.Error("Scheduler: auto-suspend dispatch failed",
				"agent_id", agent.ID, "agent_name", agent.Name, "error", err)
			// As for suspend: the agent may still be running, so the
			// record no longer describes a stopped workspace.
			if reason == state.SuspendReasonIdle && !stopDefinitelyRefused(err) {
				// Any stop error other than a provable refusal leaves the
				// outcome unknown: the broker may have stopped the container.
				// Persist the captured screen (or clear any older row) now:
				// sweep recovery has no capture of its own and must not leave
				// an older screen labelled as this suspension's.
				s.persistSuspendScreen(ctx, agent.ID, captured)
				// Keep the stopped intent and the claim; if the container
				// still runs the intent-stop backstop stops it, and the idle
				// sweep records suspended(idle) once the row reports
				// stopping, stopped or error.
				slog.Warn("Scheduler: idle auto-suspend stop outcome unknown; leaving the claim for sweep recovery",
					"agent_id", agent.ID, "agent_name", agent.Name)
				return false
			}
			s.clearWorkspaceAtStop(ctx, agent)
			// This stop was the system's, not the user's: if it
			// replaced a running intent, put that back unless something
			// newer replaced it. A prior stopped intent (for example a
			// user stop whose dispatch also failed) stays stopped. The
			// intent is reverted before the claim is cleared: cleared first,
			// a crash in between would leave intent=stopped with no stamp.
			if priorIntent == store.RunIntentRunning {
				if _, rerr := s.store.RevertRunIntent(ctx, agent.ID, store.RunIntentStopped, intentAt, store.RunIntentRunning); rerr != nil {
					slog.Error("Scheduler: auto-suspend intent revert failed",
						"agent_id", agent.ID, "agent_name", agent.Name, "error", rerr)
				}
			}
			if claimedAutoSuspend {
				s.clearIdleSuspendClaimBestEffort(ctx, agent.ID)
			}
			stalledClaimCleanupOnPanic = false
			return false
		}
	}
	// The superseded start claim is released last on each path below:
	// after the status write and, once the suspension is recorded, after
	// the grant revocation and the quota release (see suspendAgent).
	releaseClaim := func() {
		if agent.RuntimeBrokerID != "" {
			s.releaseSupersededClaim(ctx, agent.ID, supersedes, intentAt)
		}
	}

	var stopResult store.AgentStatusResult
	statusUpdate := store.AgentStatusUpdate{
		Phase:                 string(state.PhaseSuspended),
		ContainerStatus:       "stopped",
		Activity:              "",
		RetainedActivity:      preStopRetained,
		RetainedMessage:       preStopMessage,
		SuspendReason:         string(reason),
		ClearSessionConfirmed: suspendOutcome.Mode != suspendModeNative,
		Result:                &stopResult,
	}
	if claimedAutoSuspend {
		statusUpdate.IfIdleSuspendCommit = &claimUntil
	} else {
		statusUpdate.IfNoActiveIdleClaim = true
	}
	// ClaimIdleSuspend / ClaimStalledSuspend commits the auto-suspend's intent:
	// once DispatchAgentStop succeeds, the stop is irreversible and run_intent
	// is never reverted to running. Only a run change, delete/reincarnation,
	// foreign start claim, or concurrent user lifecycle action (which clears
	// idle_suspend_claim_until) skips recording phase=suspended. A failed
	// record write is retried (recordIdleSuspendCommit) and, if it still
	// fails, left to sweep recovery with the claim kept (when idle_suspend is
	// enabled; otherwise the stalled claim is cleared on final failure).
	var recorded bool
	if reason == state.SuspendReasonIdle || s.experimentEnabled(experiments.IdleSuspend) {
		recorded, err = s.recordIdleSuspendCommit(ctx, agent.ID, stopRunID, claimUntil, statusUpdate)
	} else {
		recorded, err = s.recordStopStatus(ctx, agent.ID, stopRunID, "auto-suspend", statusUpdate)
	}
	// The op covers the dispatch and the status write only: it ends here,
	// before the claim and quota releases and the publish below.
	endLifecycleOp()
	if err != nil {
		slog.Error("Scheduler: auto-suspend status update failed",
			"agent_id", agent.ID, "agent_name", agent.Name, "error", err)
		// As for suspendAgent: the container is stopped but the write
		// failed, so revoke the credentials anyway while the row still
		// holds the stopped run, before the claim is released.
		if s.stopRunStillCurrent(ctx, agent.ID, stopRunID, "auto-suspend (credential revoke)") {
			s.revokeSuspendedCredentials(ctx, agent.ID)
		}
		releaseClaim()
		if claimedAutoSuspend && reason != state.SuspendReasonIdle && !s.experimentEnabled(experiments.IdleSuspend) {
			s.clearIdleSuspendClaimBestEffort(ctx, agent.ID)
		}
		stalledClaimCleanupOnPanic = false
		return false
	}
	if !recorded {
		releaseClaim()
		if claimedAutoSuspend && reason != state.SuspendReasonIdle && !s.experimentEnabled(experiments.IdleSuspend) {
			s.clearIdleSuspendClaimBestEffort(ctx, agent.ID)
		}
		stalledClaimCleanupOnPanic = false
		return false
	}

	preActionActivity := agent.Activity
	s.completeAutoSuspendRecord(ctx, agent, stopRunID, reason)
	s.persistSuspendScreen(ctx, agent.ID, captured)
	releaseClaim()
	if claimedAutoSuspend {
		s.clearIdleSuspendClaimBestEffort(ctx, agent.ID)
	}
	stalledClaimCleanupOnPanic = false
	endAutoSuspend()
	// Non-blocking in-memory publish; final step of auto-suspend.
	priorActivity := stopResult.PriorActivity
	if stopResult.PriorPhase == "" {
		priorActivity = preActionActivity
	}
	s.events.PublishAgentStatus(withPriorAgentActivity(ctx, priorActivity), agent)
	return true
}

// clearIdleSuspendClaimBestEffort clears the agent's idle-suspend claim on a
// detached, bounded context (finalizationContext) with panic recovery so a
// store panic on one agent cannot skip PublishAgentStatus, leak the timeout
// timer, or abort remaining agents in an auto-suspend batch (ptone/scion#8862).
func (s *Server) clearIdleSuspendClaimBestEffort(ctx context.Context, agentID string) {
	if s == nil || s.store == nil || agentID == "" {
		return
	}
	_ = runBestEffortCleanupStep(ctx, finalizationTimeout, s.lifecycleLogger(),
		"clear_idle_suspend_claim", "Recovered panic clearing idle-suspend claim",
		[]any{"agent_id", agentID},
		func(cctx context.Context) error {
			return s.store.ClearIdleSuspendClaim(cctx, agentID)
		})
}

// completeAutoSuspendRecord runs the steps that follow a recorded
// auto-suspend (the worker's commit or the sweep's recovery): credential and
// grant revocation, aligning the in-memory agent with the stored row, and the
// broker and project quota release. The worker then releases the start claim its
// stop superseded and publishes the status; recovery has no such claim (the
// store guard refuses a row holding a start claim) and only publishes.
func (s *Server) completeAutoSuspendRecord(ctx context.Context, agent *store.Agent, stopRunID string, reason state.SuspendReason) {
	// As for suspendAgent: every credential of the agent is revoked with the
	// suspension, before the claim is released (as for the grants below).
	// Unlike the grant revocation, which spares a newer run's grants
	// (ptone/scion#6403), the credential revocation spares nothing, so no
	// later step re-aligns a newer run's credentials.
	s.revokeSuspendedCredentials(ctx, agent.ID)
	// As for suspendAgent: the agent's delegation grants end with the
	// suspension, best effort (.design/agent-delegation.md §16.3). The
	// revocation selects grants by agent, so it runs before the claim is
	// released: released first, a new start could take the claim and then
	// lose its own run's grants to it. A newer run already dispatched
	// keeps the grants keyed to it (ptone/scion#6403).
	s.revokeSuspendedRunDelegationGrantsBestEffort(ctx, agent.ID, stopRunID)

	s.syncAgentAfterStopRecord(ctx, agent, string(state.PhaseSuspended), string(reason))
	if fresh := s.getAgentBestEffort(ctx, agent.ID, "auto-suspend"); fresh != nil {
		agent.Activity = fresh.Activity
		agent.SuspendReason = fresh.SuspendReason
	}
	// A suspended agent has no running container: release its
	// max_agents_per_broker reservation (ptone/scion#1963) and its
	// max_agents_per_project one (ptone/scion#6033), mirroring
	// suspendAgent's HTTP-path behavior. Guarded conditionally on the
	// suspended run, no start-kind claim, and a non-counted phase (when a
	// superseded start claim is held, the caller's releaseSupersededClaim
	// frees the idle slots once the claim clears).
	cond := store.AgentReleaseCond{
		ExpectedRunID:    stopRunID,
		NoStartKindClaim: true,
		NotCounted:       true,
	}
	_, _ = s.releaseBrokerQuotaIf(ctx, agent, cond)
	_, _ = s.releaseProjectQuotaIf(ctx, agent, cond)
}

// scheduledEventRetention is how long non-pending scheduled events are kept
// after they complete (fired_at, or created when never fired) before the
// soft-delete-purge job deletes them.
const scheduledEventRetention = 7 * 24 * time.Hour

// purgeHandler returns a recurring handler function that permanently removes
// soft-deleted agents that have exceeded the retention period, and
// non-pending scheduled events older than scheduledEventRetention.
func (s *Server) purgeHandler() func(ctx context.Context) {
	return func(ctx context.Context) {
		// Purge soft-deleted agents. The retention is read per tick, so a
		// saved change applies to the next purge without a restart
		// (ptone/scion#3904).
		//
		// A retention of 0 skips this purge: it makes later deletes hard,
		// and agents soft-deleted earlier stay until a retention is set
		// again. That is what a hub started with retention 0 does, and a
		// save never deletes those agents at once.
		//
		// Each expired agent's broker is first asked to remove the files a
		// soft delete retained there (retained_files_purge.go,
		// ptone/scion#4744); a record whose broker cannot be reached yet
		// is kept for a later run.
		if retention, _ := s.softDeleteSettings(); retention > 0 {
			cutoff := time.Now().Add(-retention)
			purged, err := s.purgeExpiredAgents(ctx, cutoff)
			if err != nil {
				slog.Error("Scheduler: agent purge failed", "error", err)
			} else if purged > 0 {
				slog.Info("Scheduler: purged soft-deleted agents", "count", purged, "cutoff", cutoff)
			}
		}

		// Remove the project trees whose deferred deletion is due (forced
		// project deletes, and removals that failed and are retried).
		s.sweepDeferredProjectDeletions(ctx)

		// Purge scheduled events that are no longer pending (failed
		// included) and completed more than scheduledEventRetention ago, on
		// every tick, whatever the soft-delete retention (ptone/scion#4517).
		// Completion is fired_at, or created for an event never fired.
		eventCutoff := time.Now().Add(-scheduledEventRetention)
		purgedEvents, err := s.store.PurgeOldScheduledEvents(ctx, eventCutoff)
		if err != nil {
			slog.Error("Scheduler: scheduled event purge failed", "error", err)
		} else if purgedEvents > 0 {
			slog.Info("Scheduler: purged old scheduled events", "count", purgedEvents)
		}

		// Reap expired trigger fires, reconcile orphaned pending trigger events,
		// and purge terminal trigger history older than 7 days (trigger_dispatch.go).
		s.runTriggerMaintenance(ctx)
	}
}

// errScheduledMessageRefused is the public refusal a deferred message fire
// records when its authority is denied, its target cannot be resolved, or
// fire-time authorization refuses it. The specific cause is logged, never
// stored on the fire record. fireAuthorityRefusalText preserves
// errScheduledAuthorityUnrecorded when no recorded authority exists.
var errScheduledMessageRefused = errors.New("scheduled_message_denied: message delivery refused")

// applyScheduledProjectDefaultGCPIdentity is the scheduler-path twin of the
// project-default/hub-default GCP identity ladder in createAgentInProject
// (handlers_agents_core.go). A scheduled dispatch carries no explicit
// gcp_identity, so the ladder here starts one rung down: the per-broker
// default for the flat Runtime Broker the agent targets, then the per-profile
// default for the profile the agent runs under, then the project default,
// then — when the project has no default at all — the hub default, then
// block (#1927). The same checks run in the same order at each assign rung
// (SA reachable from the project, SA verified, then the full
// evaluateSAAssignment gate against the immediate creator, whose identity
// must already be on ctx) via resolveDefaultSAAssignmentCore, the resolver
// shared with the HTTP create path's project-default and hub-default rungs
// (default_gcp_identity.go) — and, as on the create path, a default SA that
// fails any check fails the dispatch rather than silently degrading.
//
// Authorization principal: the scheduled dispatch has no interactive caller,
// so both the project-default and hub-default assign rungs authorize against
// the principal of the schedule's latest revision as the immediate agent
// creator — resolved by scheduledCreatorIdentity and placed on ctx by the
// caller (dispatchAgentEventHandler) before this runs.
// The hub-default rung mirrors the project-default rung's existing choice
// here; it does not introduce a new principal.
//
// When neither the project nor the hub has a default GCP identity mode
// configured at all, the applied config is left untouched (nil): unlike the
// create path's floor, this rung does not write an explicit "block" record
// for the "nothing configured" case, so the broker can apply its own
// runtime-aware default ("block" everywhere except Kubernetes, "passthrough"
// on Kubernetes — ptone/scion#2328 phase 1, since Kubernetes does not support
// "block"). An explicit "block" — at the project rung, or as the hub's own
// configured default — is different from "nothing configured" and always
// writes an explicit record, exactly as the create path does: an explicit
// choice must not be silently turned into a runtime-dependent default.
//
// The returned origin names the rung that set an assign-mode identity (or
// the host passthrough translation), for the service-account assignment the
// create records; it is "" when the result is not assign mode. It is a
// description only and changes nothing about the ladder.
func (s *Server) applyScheduledProjectDefaultGCPIdentity(ctx context.Context, agent *store.Agent, project *store.Project) (origin store.SAAssignmentOrigin, err error) {
	if agent.AppliedConfig == nil {
		agent.AppliedConfig = &store.AgentAppliedConfig{}
	}
	// A per-broker default for the flat Runtime Broker this agent targets wins
	// over the project-wide default, as on the create path.
	brokerSAID, err := s.brokerDefaultSA(ctx, agent, agent.RuntimeBrokerID, project)
	if err != nil {
		return "", err
	}
	if brokerSAID != "" {
		tier := s.brokerDefaultTierFor(ctx, agent.RuntimeBrokerID, nil)
		cfg, err := s.resolveDefaultSAAssignmentCore(ctx, nil, agent.ProjectID,
			brokerSAID, SurfaceProjectDefault, tier)
		if err != nil {
			return "", err
		}
		agent.AppliedConfig.GCPIdentity = cfg
		slog.Debug("GCP identity chosen by default", "source", "project-broker-default",
			"project_id", agent.ProjectID, "agent", agent.Name, "broker_id", agent.RuntimeBrokerID, "broker", tier.BrokerLabel(), "sa_id", cfg.ServiceAccountID)
		return store.SAAssignmentOriginScheduledProjectBrokerDefault, nil
	}
	projectSettings := projectSettingsFromAnnotations(project)
	switch projectSettings.DefaultGCPIdentityMode {
	case store.GCPMetadataModePassthrough:
		// Project-default passthrough gets the hub default's confinement
		// plus the passthrough authority of the schedule's principal, which
		// the caller placed on ctx (see projectDefaultPassthroughAllowed).
		// Effective profile, pin-back and RequireLocalRuntime mirror the
		// hub-default arm below; on denial GCPIdentity is left unset, as
		// there.
		effectiveProfile := effectiveRuntimeProfileName(agent.AppliedConfig.Profile, project)
		if allowed, resolvedProfile := s.projectDefaultPassthroughAllowed(ctx, nil, agent.RuntimeBrokerID, agent.ProjectID, agent.Name, effectiveProfile); allowed {
			if agent.AppliedConfig.Profile == "" {
				agent.AppliedConfig.Profile = resolvedProfile
			}
			if agent.AppliedConfig.CreateInputs != nil && agent.AppliedConfig.CreateInputs.Profile == "" {
				agent.AppliedConfig.CreateInputs.Profile = resolvedProfile
			}
			agent.AppliedConfig.GCPIdentity = &store.GCPIdentityConfig{
				MetadataMode:        store.GCPMetadataModePassthrough,
				RequireLocalRuntime: true,
			}
			if err := s.translatePassthroughForSandbox(ctx, nil, agent, agent.RuntimeBrokerID, project); err != nil {
				return "", fmt.Errorf("failed to configure GCP identity for sandbox runtime: %w", err)
			}
			if agentHasAssignModeIdentity(agent) {
				origin = store.SAAssignmentOriginHostPassthroughTranslation
			}
		}
	case store.GCPMetadataModeAssign:
		if projectSettings.DefaultGCPIdentityServiceAccountID == "" {
			agent.AppliedConfig.GCPIdentity = &store.GCPIdentityConfig{
				MetadataMode: store.GCPMetadataModeBlock,
			}
			return "", nil
		}
		cfg, err := s.resolveDefaultSAAssignmentCore(ctx, nil, agent.ProjectID,
			projectSettings.DefaultGCPIdentityServiceAccountID, SurfaceProjectDefault, gcp.DefaultTierProject)
		if err != nil {
			return "", err
		}
		agent.AppliedConfig.GCPIdentity = cfg
		origin = store.SAAssignmentOriginScheduledProjectDefault
	case store.GCPMetadataModeBlock:
		// Project explicitly set "block" — stop the ladder here, matching the
		// create path's rule that explicit block does not fall through to
		// the hub default (handlers_agents_core.go). Written as an explicit
		// record (not left nil): an explicit project choice must be rejected
		// on the Kubernetes runtime, the same as an explicit per-agent
		// request or hub default, rather than silently becoming
		// "passthrough" now that nil means "apply the runtime-aware
		// default" (ptone/scion#2328 phase 1). Previously this arm left
		// AppliedConfig.GCPIdentity nil, which was indistinguishable from
		// "nothing configured" — see TestScheduledDispatch_ProjectBlockNotOverriddenByHubDefault.
		agent.AppliedConfig.GCPIdentity = &store.GCPIdentityConfig{
			MetadataMode: store.GCPMetadataModeBlock,
		}
	default:
		// No project default configured (empty string) — fall back to the
		// hub-level operational default, one rung down the ladder, mirroring
		// handlers_agents_core.go's default arm.
		hubDefaults := s.hubAgentDefaults()
		switch hubDefaults.DefaultGCPIdentityMode {
		case store.GCPMetadataModePassthrough:
			// Hub-default passthrough is confined to the embedded broker,
			// exactly as on the create path; see hubDefaultPassthroughAllowed.
			// Effective profile and pin-back mirror the create path; see
			// effectiveRuntimeProfileName.
			effectiveProfile := effectiveRuntimeProfileName(agent.AppliedConfig.Profile, project)
			// Only write an explicit record when the grant is allowed. When
			// denied, leave AppliedConfig.GCPIdentity unset instead of an
			// explicit "block" record (ptone/scion#2328) — see the create
			// path's equivalent arm (handlers_agents_core.go) for the full
			// rationale: the operator chose "passthrough", not "block", so a
			// denial here is treated like no default at all.
			if allowed, resolvedProfile := s.hubDefaultPassthroughAllowed(ctx, agent.RuntimeBrokerID, agent.ProjectID, agent.Name, effectiveProfile); allowed {
				// Pin the resolved profile onto both AppliedConfig.Profile
				// and CreateInputs.Profile — the latter is what scion
				// reincarnate replays (design §3.3 Amendment A1), and
				// CreateInputs is already built above with no Profile set,
				// so without this the pin would not survive a reincarnate.
				if agent.AppliedConfig.Profile == "" {
					agent.AppliedConfig.Profile = resolvedProfile
				}
				if agent.AppliedConfig.CreateInputs != nil && agent.AppliedConfig.CreateInputs.Profile == "" {
					agent.AppliedConfig.CreateInputs.Profile = resolvedProfile
				}
				agent.AppliedConfig.GCPIdentity = &store.GCPIdentityConfig{
					MetadataMode: store.GCPMetadataModePassthrough,
					// RequireLocalRuntime: see the create path's twin in
					// handlers_agents_core.go. Set only on a grant from this
					// rung or the project-default rung above, both confined
					// by hubDefaultPassthroughAllowed.
					RequireLocalRuntime: true,
				}
				// The mode follows the pinned profile's type, as on every passthrough surface.
				if agent.RuntimeBrokerID != "" {
					if err := s.translatePassthroughForSandbox(ctx, nil, agent, agent.RuntimeBrokerID, project); err != nil {
						return "", fmt.Errorf("failed to configure GCP identity for sandbox runtime: %w", err)
					}
					if agentHasAssignModeIdentity(agent) {
						origin = store.SAAssignmentOriginHostPassthroughTranslation
					}
				}
			}
		case store.GCPMetadataModeAssign:
			if hubDefaults.DefaultGCPIdentityServiceAccountID == "" {
				agent.AppliedConfig.GCPIdentity = &store.GCPIdentityConfig{
					MetadataMode: store.GCPMetadataModeBlock,
				}
				return "", nil
			}
			cfg, err := s.resolveDefaultSAAssignmentCore(ctx, nil, agent.ProjectID,
				hubDefaults.DefaultGCPIdentityServiceAccountID, SurfaceHubDefault, gcp.DefaultTierHub)
			if err != nil {
				return "", err
			}
			agent.AppliedConfig.GCPIdentity = cfg
			origin = store.SAAssignmentOriginScheduledHubDefault
		case store.GCPMetadataModeBlock:
			// Hub explicitly configured "block" as its own default — an
			// explicit choice, kept as an explicit record (rejected on the
			// Kubernetes runtime by the broker, ptone/scion#2328 phase 1),
			// mirroring the create path's equivalent case
			// (handlers_agents_core.go).
			agent.AppliedConfig.GCPIdentity = &store.GCPIdentityConfig{
				MetadataMode: store.GCPMetadataModeBlock,
			}
		default:
			// No hub default configured at all (empty) — preserve the
			// scheduler path's prior behaviour when nothing at all is
			// configured: leave AppliedConfig.GCPIdentity untouched (nil)
			// rather than writing an explicit "block" record, unlike the
			// store.GCPMetadataModeBlock case above. Pinned by
			// TestScheduledDispatch_NoProjectDefaultLeavesGCPIdentityUnchanged
			// and TestScheduledDispatch_NoHubDefaultLeavesGCPIdentityUnchanged.
			// This nil now also signals the broker to apply its own
			// runtime-aware default (ptone/scion#2328 phase 1).
		}
	}
	return origin, nil
}

// resolveScheduledRuntimeBroker selects the runtime broker for a scheduled
// dispatch_agent fire in project. It applies selectProjectRuntimeBroker, the
// policy interactive create uses when no broker is requested, so a scheduled
// agent lands where an interactive create in the same project would. ctx must
// carry the identity the fire runs as.
//
// A refusal is returned as an error: the interactive message followed by
// scheduledBrokerRemedy, since the interactive remedy (name a broker) is not
// available to a schedule.
func (s *Server) resolveScheduledRuntimeBroker(ctx context.Context, project *store.Project) (string, error) {
	allProviders, err := s.store.GetProjectProviders(ctx, project.ID)
	if err != nil {
		return "", fmt.Errorf("failed to list runtime brokers for project %q: %w", project.ID, err)
	}
	availableBrokers, err := s.getAvailableBrokersForProject(ctx, project.ID)
	if err != nil {
		return "", fmt.Errorf("failed to list available runtime brokers for project %q: %w", project.ID, err)
	}
	sel, refusal, policyErr := s.selectProjectRuntimeBrokerInternal(ctx, project, allProviders, availableBrokers)
	if policyErr != nil {
		logBrokerPolicyDenial(ctx, policyErr.Operation, policyErr.Broker)
		return "", errors.New(policyErr.Error())
	}
	if refusal != "" {
		return "", fmt.Errorf("%s; %s", refusal, scheduledBrokerRemedy(project, len(allProviders)))
	}
	return sel.BrokerID, nil
}

// Remedies a schedule owner can act on when a scheduled fire selects no
// runtime broker. A dispatch_agent payload has no broker field, so the
// remedy is always a change to the project or its brokers.
const (
	scheduledBrokerRemedyNoProviders = "a schedule cannot choose a runtime broker: link a runtime broker to the project, then set it as the project's default runtime broker"
	scheduledBrokerRemedyDefault     = "a schedule cannot choose a runtime broker: bring the project's default runtime broker online, give the schedule's creator use of it, or change the project's default runtime broker"
	scheduledBrokerRemedyNoDefault   = "a schedule cannot choose a runtime broker: set the project's default runtime broker to an online broker the schedule's creator may use"
)

// scheduledBrokerRemedy returns the remedy for a refused scheduled broker
// selection in project, which has providerCount providers.
func scheduledBrokerRemedy(project *store.Project, providerCount int) string {
	switch {
	case providerCount == 0:
		return scheduledBrokerRemedyNoProviders
	case project.DefaultRuntimeBrokerID != "":
		return scheduledBrokerRemedyDefault
	default:
		return scheduledBrokerRemedyNoDefault
	}
}

// evaluateSchedulesHandler returns a recurring handler that evaluates due
// recurring schedules and fires their events. It queries active schedules
// whose next_run_at has passed, executes the action, and updates next_run_at.
func (s *Server) evaluateSchedulesHandler() func(ctx context.Context) {
	return func(ctx context.Context) {
		now := time.Now().UTC()
		s.recoverAbandonedDetachedFires(ctx, now, false)
		dueSchedules, err := s.store.ListDueSchedules(ctx, now)
		if err != nil {
			slog.Error("schedule-evaluator: failed to list due schedules",
				"subsystem", "scheduler", "error", err)
			return
		}

		if len(dueSchedules) == 0 {
			return
		}

		slog.Debug("schedule-evaluator: evaluating due schedules",
			"subsystem", "scheduler", "count", len(dueSchedules))

		for _, sched := range dueSchedules {
			s.executeSchedule(ctx, sched, now)
		}
	}
}

// executeSchedule fires a single recurring schedule and updates its state.
func (s *Server) executeSchedule(ctx context.Context, sched store.Schedule, now time.Time) {
	log := slog.With("subsystem", "scheduler",
		"schedule_id", sched.ID, "schedule_name", sched.Name,
		"project_id", sched.ProjectID)

	// Backstop for zone-prefixed expressions that reach the evaluator anyway
	// (for example a row written after the startup pass, or by an older
	// replica): pause the row instead of recording an invalid-expression
	// error on every tick.
	if hasCronZonePrefix(sched.CronExpr) {
		if err := s.store.UpdateScheduleStatus(ctx, sched.ID, store.ScheduleStatusPaused, store.ScheduleStatusReasonCronZoneUnsupported); err != nil {
			log.Error("schedule-evaluator: failed to pause schedule with unsupported zone prefix",
				"cron_expr", sched.CronExpr, "error", err)
			return
		}
		log.Warn("schedule paused: cron zone prefixes are not supported; remove the prefix, set the schedule's time zone, and resume",
			"cron_expr", sched.CronExpr)
		return
	}

	// Backstop for an exec or message schedule whose target agent was deleted
	// by a path that did not pause it (ptone/scion#7884, ptone/scion#8927):
	// pause with target_deleted before the authority backstop so self-targeted
	// schedules record target_deleted rather than creator_deleted.
	if (sched.EventType == scheduledEventTypeExec || sched.EventType == "message") && s.pauseScheduleIfTargetGone(ctx, sched, log) {
		return
	}

	// Backstop for a schedule whose authority agent or user was deleted
	// (or the user is being deleted) by a path that did not pause it
	// (ptone/scion#5403, ptone/scion#2143): pause it with status reason
	// creator_deleted instead of firing it to be refused.
	if s.pauseScheduleIfAuthorityGone(ctx, sched, log) {
		return
	}

	// Compute next run time
	nextRunAt, err := scheduleNextRun(sched.CronExpr, sched.TimeZone, now)
	if err != nil {
		msg := fmt.Sprintf("invalid cron expression: %v", err)
		if errors.Is(err, cronzone.ErrInvalidZone) {
			msg = fmt.Sprintf("invalid schedule time zone: %v", err)
		}
		log.Error("schedule-evaluator: invalid schedule timing",
			"cron_expr", sched.CronExpr, "time_zone", sched.TimeZone, "error", err)
		_ = s.store.UpdateScheduleAfterRun(ctx, sched.ID, now, time.Time{}, store.ScheduleRunError, msg)
		return
	}

	// Supersede any still-waiting earlier occurrence of this recurring schedule
	// so capacity-blocked ticks do not pile up duplicate retries.
	if s.wakeRetry != nil {
		s.wakeRetry.SupersedeForSchedule(ctx, sched, now)
	}

	// Create a one-shot event from the schedule. A recurring fire is already
	// claimed for immediate execution (never a future pending timer), so
	// non-exec fires start in provisional status "firing" (ptone/scion#7734,
	// ptone/scion#7791 c, ptone/scion#10592): a "pending" row would be replayed
	// by loadPersistedTimers if the hub restarted or crashed after delivery,
	// whereas "firing" is never replayed and is finalized on recovery.
	firedAt := now
	evt := store.ScheduledEvent{
		ID:         api.NewUUID(),
		ProjectID:  sched.ProjectID,
		EventType:  sched.EventType,
		FireAt:     now,
		Payload:    sched.Payload,
		Status:     store.ScheduledEventFiring,
		FiredAt:    &firedAt,
		CreatedBy:  sched.CreatedBy,
		ScheduleID: sched.ID,
		// E.2b: every recurrence copies the schedule's current initiator
		// attribution verbatim (plan §3.5) — a single struct assignment,
		// since Schedule and ScheduledEvent share the same mixin. The
		// materialized event then keeps this snapshot unchanged even if the
		// schedule is later re-attributed.
		InitiatorAttribution: sched.InitiatorAttribution,
		// The revision's frozen ceiling travels with its attribution: the
		// event keeps this snapshot for its whole life.
		AuthorityCeiling: sched.AuthorityCeiling,
	}

	detachedFire := s.scheduleFireDetaches(sched, evt)
	execFire := sched.EventType == scheduledEventTypeExec
	execWakes := execFire && scheduledExecPayloadWakes(evt.Payload)
	if detachedFire && execFire {
		// For recurring exec (ptone/scion#7884), FireAt is the missed due time
		// so runs >10m late skip with "missed window". Non-waking exec fires
		// start in status "fired" (owned by FinishScheduledExecRun,
		// CompleteUnadmittedExecEvent, and recoverUnadmittedExecEvents), while
		// waking exec fires (ptone/scion#7887) stay in provisional status
		// "firing" until CreateScheduledExecRun atomically transitions them to
		// "fired" (so a 90s wake is never prematurely failed by the 100s
		// scheduledExecAdmitWindow and capacity deferral/shutdown recovery
		// share the firing lifecycle).
		if sched.NextRunAt != nil && !sched.NextRunAt.IsZero() {
			evt.FireAt = *sched.NextRunAt
		}
		if !execWakes {
			evt.Status = store.ScheduledEventFired
		}
		execFiredAt := time.Now().UTC()
		evt.FiredAt = &execFiredAt
	}

	if err := s.store.CreateScheduledEvent(ctx, &evt); err != nil {
		log.Error("schedule-evaluator: failed to create event", "error", err)
		_ = s.store.UpdateScheduleAfterRun(ctx, sched.ID, now, nextRunAt, store.ScheduleRunError,
			fmt.Sprintf("failed to create event: %v", err))
		return
	}

	// Advance next_run_at at claim time (before delivery) for every recurring
	// fire so a crash, restart, or slow fire cannot cause a later tick to
	// double-fire this occurrence (ptone/scion#10592). If delivery fails, the
	// failure is still recorded on the event and schedule while next_run_at
	// remains at the next scheduled occurrence (standard cron semantics).
	if err := s.store.AdvanceScheduleNextRun(ctx, sched.ID, nextRunAt); err != nil {
		msg := fmt.Sprintf("failed to advance schedule before fire: %v", err)
		log.Error("schedule-evaluator: failed to advance next run before fire", "error", err)
		recordCtx, cancelRecord := context.WithTimeout(context.WithoutCancel(ctx), scheduledEventRecordTimeout)
		defer cancelRecord()
		failedAt := time.Now()
		_ = s.store.UpdateScheduledEventStatus(recordCtx, evt.ID, store.ScheduledEventFailed, &failedAt, msg)
		_ = s.store.UpdateScheduleAfterRun(recordCtx, sched.ID, now, nextRunAt, store.ScheduleRunError, msg)
		return
	}

	// A wake or exec fire runs off the evaluator loop (review 3 of
	// ptone/scion#7769, ptone/scion#7884 AC9): run inline it would hold the
	// evaluator, its slot in the scheduler's shared semaphore and, on
	// Postgres, the evaluator's advisory lock, delaying every other due
	// schedule. Its next run is already reserved, and its outcome is
	// recorded without touching next_run_at. Once the hub is shutting down
	// it is not started and is recorded as failed.
	if detachedFire {
		run := &detachedFireRun{eventID: evt.ID, scheduleID: sched.ID, ranAt: now, isExec: execFire, isExecFiring: execWakes}
		s.runningDetachedFires.add(run)
		if s.scheduledDetachedFires.goTracked(func(trackCtx context.Context) {
			defer s.runningDetachedFires.remove(run)
			fireCtx, cancelFire := context.WithCancel(context.WithoutCancel(ctx))
			defer cancelFire()
			stop := context.AfterFunc(trackCtx, cancelFire)
			defer stop()
			s.runScheduleFire(withScheduledFireAbort(fireCtx, trackCtx), log, sched, evt, now, nextRunAt, run)
		}) {
			return
		}
		s.runningDetachedFires.remove(run)
		recordCtx, cancelRecord := context.WithTimeout(context.WithoutCancel(ctx), scheduledEventRecordTimeout)
		defer cancelRecord()
		if execFire && !execWakes {
			log.Warn("schedule-evaluator: " + execReasonShuttingDown)
			_, _ = s.store.CompleteUnadmittedExecEvent(recordCtx, evt.ID, store.ScheduledEventFailed, execReasonShuttingDown, sched.ID, now)
			return
		}
		msg := errScheduledWakeShuttingDown.Error()
		if execWakes {
			msg = execReasonShuttingDown
		}
		log.Warn("schedule-evaluator: " + msg)
		_, _ = s.store.CompleteFiringScheduledEvent(recordCtx, evt.ID, store.ScheduledEventFailed, time.Now(), msg, sched.ID, now)
		return
	}
	s.runScheduleFire(ctx, log, sched, evt, now, time.Time{}, nil)
}

// scheduledDetachedFireStopGrace bounds how long shutdown waits for recurring
// wake fires still running (scheduledDetachedFires). It is short: a wake can
// take minutes, so the wait only lets fires that are about to finish record
// their outcome; the rest are logged.
var scheduledDetachedFireStopGrace = 5 * time.Second

// runScheduleFire runs the event materialized from sched and records its
// outcome on the event and the schedule. run is set for a recurring wake
// fire (nil otherwise): its next run was reserved before it ran
// (AdvanceScheduleNextRun), so its outcome is recorded without touching
// next_run_at (RecordScheduleRun), and only once (the hub's shutdown may
// record it first). A wake fire the shutdown aborted that did not deliver
// records errScheduledWakeShutdown.
func (s *Server) runScheduleFire(ctx context.Context, log *slog.Logger, sched store.Schedule, evt store.ScheduledEvent, now, nextRunAt time.Time, run *detachedFireRun) {
	detachedFire := run != nil
	var (
		errMsg   string
		deferral *hubfire.WakeDeferral
		skipped  bool
		recorded bool
		afterFn  func(context.Context)
	)
	defer func() {
		if afterFn != nil {
			afterFn(context.WithoutCancel(ctx))
		}
	}()
	// E.2b: mark this as deferred execution of the schedule, distinct from the
	// initiator attribution just copied onto evt above.
	execKind := "schedule_evaluator"
	if evt.Manual {
		execKind = "schedule_manual"
	}
	exec := ExecutorContext{Kind: execKind, ID: "schedule:" + sched.ID}
	req := scheduledFireRequestWithSchedule(ctx, s, s.store, evt, &sched, exec)
	handlerCtx, cancel := context.WithTimeout(
		withFireHistoryCreator(ContextWithExecutor(ctx, exec), evt.CreatedBy),
		scheduledEventHandlerTimeout)
	// A detached fire runs on its own goroutine (executeSchedule), outside the
	// scheduler's panic recovery: contain a handler panic here, as fireEvent
	// does, and record it as the fire's failure.
	var out hubfire.FireOutcome
	panicked := false
	func() {
		defer func() {
			if r := recover(); r != nil {
				panicked = true
				errMsg = "handler panicked"
				log.Error("schedule-evaluator: event handler panicked", "panic_type", fmt.Sprintf("%T", r))
			}
		}()
		out = s.fireAction(handlerCtx, req)
	}()
	cancel()
	afterFn = out.AfterRecord
	if !panicked {
		switch {
		case out.Detached && detachedFire:
			recorded = true
			log.Info("schedule-evaluator: event outcome recorded by its handler", "status", out.Status)
		case out.Detached && !detachedFire:
			afterFn = nil
			errMsg = "detached fire outcome without pre-fire Detaches declaration"
			log.Error("schedule-evaluator: detached fire outcome without pre-fire Detaches declaration",
				"event_type", req.ActionType, "schedule_id", sched.ID)
		case out.Error == unknownActionTypeError(req.ActionType):
			errMsg = fmt.Sprintf("unknown event type: %s", req.ActionType)
			log.Error("schedule-evaluator: unknown event type", "event_type", req.ActionType)
		case out.Status == hubfire.FireStatusWaiting && out.Deferral != nil:
			deferral = out.Deferral
			log.Info("schedule-evaluator: schedule wake deferred awaiting broker capacity",
				"event_id", evt.ID, "broker_id", out.Deferral.RuntimeBrokerID)
		case out.Status == hubfire.FireStatusSkipped:
			skipped, errMsg = true, out.Error
			log.Info("schedule-evaluator: schedule fire skipped", "reason", out.Error)
		case out.Status != hubfire.FireStatusFired:
			errMsg = out.Error
			log.Warn("schedule-evaluator: event handler failed", "error", errMsg)
		default:
			log.Info("schedule-evaluator: schedule fired successfully")
		}
	}

	if recorded {
		if detachedFire {
			// Claim detachedFireRun without touching the DB: a detaching action
			// returning FireOutcome.Detached must own the terminal write itself
			// (for example, an admitted exec run whose tracker/sweeper owns
			// event and schedule accounting), because a firing event claimed
			// with this no-op is not recovered by the shutdown abandon sweep
			// (recordAbandonedDetachedFires).
			run.tryRecord(func() {})
		}
		return
	}

	if deferral != nil {
		persistDefer := func() {
			recordCtx, cancelRecord := context.WithTimeout(context.WithoutCancel(ctx), scheduledEventRecordTimeout)
			defer cancelRecord()
			if s.wakeRetry != nil {
				if _, derr := s.wakeRetry.DeferEvent(recordCtx, evt, deferral); derr == nil {
					return
				} else {
					log.Warn("schedule-evaluator: failed to defer capacity-blocked wake; recording failure",
						"event_id", evt.ID, "error", derr)
				}
			}
			_, _ = s.store.CompleteFiringScheduledEvent(recordCtx, evt.ID, store.ScheduledEventFailed, time.Now(), deferral.Error, sched.ID, now)
		}
		if detachedFire {
			run.tryRecord(persistDefer)
		} else {
			persistDefer()
		}
		return
	}

	// A detached fire the hub's shutdown aborted before delivery/admission
	// reports the shutdown rather than whatever step the abort ended.
	if detachedFire && !skipped && errMsg != "" && scheduledFireAborted(ctx) {
		if run.isExec {
			errMsg = execReasonShuttingDown
		} else {
			errMsg = errScheduledWakeShutdown.Error()
		}
	}

	firedAt := time.Now()
	status := store.ScheduledEventFired
	runStatus := store.ScheduleRunSuccess
	switch {
	case skipped:
		status = store.ScheduledEventSkipped
		runStatus = store.ScheduleRunSkipped
	case errMsg != "":
		status = store.ScheduledEventFailed
		runStatus = store.ScheduleRunError
	}
	if !detachedFire {
		// Detach post-delivery accounting from the tick/request context so a
		// cancellation after delivery cannot strand the event or skip schedule
		// accounting (ptone/scion#10592).
		recordCtx, cancelRecord := context.WithTimeout(context.WithoutCancel(ctx), scheduledEventRecordTimeout)
		defer cancelRecord()
		// Update event status. If the handler returned an error, record as
		// failed rather than fired — matches fireEvent semantics (O-R3-1).
		_ = s.store.UpdateScheduledEventStatus(recordCtx, evt.ID, status, &firedAt, errMsg)
		if evt.Manual || nextRunAt.IsZero() {
			// Manual run or recurring run whose next_run_at was already advanced
			// at claim time: record outcome without touching next_run_at.
			_ = s.store.RecordScheduleRun(recordCtx, sched.ID, now, runStatus, errMsg)
		} else {
			_ = s.store.UpdateScheduleAfterRun(recordCtx, sched.ID, now, nextRunAt, runStatus, errMsg)
		}
		return
	}
	// A detached fire may have outlasted the tick's context, or been aborted:
	// record its outcome on a short context of its own, without touching
	// next_run_at so a late completion cannot rewind it.
	run.tryRecord(func() {
		recordCtx, cancelRecord := context.WithTimeout(context.WithoutCancel(ctx), scheduledEventRecordTimeout)
		defer cancelRecord()
		if run.isExec && !run.isExecFiring {
			_, _ = s.store.CompleteUnadmittedExecEvent(recordCtx, evt.ID, status, errMsg, sched.ID, now)
			return
		}
		_, _ = s.store.CompleteFiringScheduledEvent(recordCtx, evt.ID, status, firedAt, errMsg, sched.ID, now)
	})
}

func (s *Server) acquireManualScheduleRun(scheduleID string) bool {
	s.manualScheduleRunsMu.Lock()
	defer s.manualScheduleRunsMu.Unlock()
	if s.manualScheduleRuns == nil {
		s.manualScheduleRuns = make(map[string]struct{})
	}
	if _, exists := s.manualScheduleRuns[scheduleID]; exists {
		return false
	}
	s.manualScheduleRuns[scheduleID] = struct{}{}
	return true
}

func (s *Server) releaseManualScheduleRun(scheduleID string) {
	s.manualScheduleRunsMu.Lock()
	delete(s.manualScheduleRuns, scheduleID)
	s.manualScheduleRunsMu.Unlock()
}

// registerSchedulerHandlers registers every periodic scheduler task on
// s.scheduler, which must already be initialized (StartBackgroundServices does
// this before calling in; deferred fire actions are registered in New via
// registerFireActions). Factored out of StartBackgroundServices so tests can
// inspect registration metadata (interval, singleton mode) without starting the
// scheduler's ticker or any other background service.
//
// Most recurring sweeps are cluster-wide-once work: under multi-replica
// Postgres they must run on a single replica per tick (gated by an advisory
// lock), otherwise every replica would publish duplicate offline/stalled
// events and race on the schedule claim. On SQLite the lock is a no-op. See
// CONCURRENCY-AUDIT.md §"Singleton / leader". broker-provider-selfheal is the
// per-instance exception: every instance must run it, not just one (see its
// registration below).
// Non-critical maintenance tasks run every 5 minutes (not every 1 minute) to
// reduce DB connection pressure. Combined with per-handler jitter in the
// scheduler, this eliminates the thundering-herd pattern that was causing
// 9-54 s API latency spikes.
func (s *Server) registerSchedulerHandlers() {
	// Async-create launch reaper (design §3.7): its own dedicated ticker,
	// registered unconditionally — see
	// registerLaunchReaper's doc comment for its per-tick cost with the
	// feature off.
	s.registerLaunchReaper()

	// Membership standing (ptone/scion#3433): outbox drain and stop
	// retry, expiry scan and full sweep. Not gated by any setting.
	s.registerMembershipStandingReconciler()

	// Test identity expiry reaper (ptone/scion#4240): only with
	// --test-mode=member or above.
	s.registerTestIdentityReaper()

	s.scheduler.RegisterRecurringSingleton("agent-heartbeat-timeout", 5, store.LockAgentHeartbeatTimeout, s.agentHeartbeatTimeoutHandler())
	s.scheduler.RegisterRecurringSingleton("agent-stalled-detection", 5, store.LockAgentStalledDetection, s.agentStalledDetectionHandler())
	s.scheduler.RegisterRecurringSingleton("agent-idle-suspend", 5, store.LockAgentIdleSuspend, s.agentIdleSuspendHandler())
	// Registered whatever the startup retention: soft_delete_retention is
	// applied live, and the handler skips the agent purge while it is 0.
	// The scheduled-event purge inside it always runs.
	s.scheduler.RegisterRecurringSingleton("soft-delete-purge", 60, store.LockSoftDeletePurge, s.purgeHandler())
	// Tokenomics P6.2 deletion custody-hold retry singleton (ptone/scion#9254):
	// re-dispatches held agent deletes every minute according to per-agent
	// exponential backoff (1m..1h) until harvest succeeds or force-deleted.
	s.scheduler.RegisterRecurringSingleton(deletionHoldRetryJobName, 1, store.LockDeletionHoldRetry, s.deletionHoldRetryHandler())
	s.scheduler.RegisterRecurringSingleton("scheduled-exec-run-sweep", 1, store.LockScheduledExecRunSweep, s.scheduledExecRunSweepHandler())
	s.scheduler.RegisterRecurringSingleton("command-run-sweep", 1, store.LockCommandRunSweep, s.commandRunSweepHandler())
	s.scheduler.RegisterRecurringSingleton("schedule-evaluator", 1, store.LockScheduleEvaluator, s.evaluateSchedulesHandler())
	s.scheduler.RegisterRecurringSingleton("broker-heartbeat-timeout", 5, store.LockBrokerHeartbeatTimeout, s.brokerHeartbeatTimeoutHandler())
	s.scheduler.RegisterRecurringSingleton("broker-affinity-reap", 5, store.LockBrokerAffinityReap, s.brokerAffinityReapHandler())
	// Hourly: an expired token is already refused at join, so this only
	// keeps the table from collecting rows.
	s.scheduler.RegisterRecurringSingleton("broker-join-token-cleanup", 60, store.LockBrokerJoinTokenCleanup, s.brokerJoinTokenCleanupHandler())
	// Hourly: delete mutation audit records older than server.hub.audit_retention_days
	// (default 90; 0 disables cleanup).
	s.scheduler.RegisterRecurringSingleton("audit-record-cleanup", 60, store.LockAuditRecordCleanup, s.auditRecordCleanupHandler())
	// Hourly: an expired or revoked delegated credential is already
	// refused at use; this deletes its row once the retention period after
	// its expiry has passed (.design/agent-delegation.md §18.1). Not gated
	// by hub.agent_delegation, so rows issued before the experiment was
	// turned off are still cleaned up.
	s.scheduler.RegisterRecurringSingleton("agent-delegated-credential-purge", 60, store.LockAgentDelegatedCredentialPurge, s.agentDelegatedCredentialPurgeHandler(time.Now))
	// Hourly: an expired agent credential is already refused at use; this
	// deletes rows past the post-expiry retention grace window in bounded
	// batches (ptone/scion#12281).
	s.scheduler.RegisterRecurringSingleton("agent-credential-purge", 60, store.LockAgentCredentialPurge, newAgentCredentialPurgeHandler(s.store, time.Now))
	// Hourly: bounded retention sweeps for inactive SA assignments, released
	// usage reservations, converted session metrics, and terminal leaf
	// delegation edges (ptone/scion#12276).
	tableSweepHandler := tablesweep.NewHandler(s.store, time.Now, tablesweep.Config{
		SessionMetricsRetentionDays: func() int {
			return s.usageRetentionConfig().DailyRollupsDays
		},
	})
	s.scheduler.RegisterRecurringSingleton(
		tablesweep.JobName,
		tablesweep.SweepIntervalMinutes,
		store.LockTableRetentionSweep,
		func(ctx context.Context) {
			tableSweepHandler(ctx)
			pruneVoiceContinuity(ctx, s)
		},
	)
	// Hourly: a pending secret past its expiry is already treated as gone
	// on every path; this deletes its row and releases its held value.
	s.registerPendingSecretExpiry(s.scheduler)
	s.registerSecretRequestExpiry(s.scheduler)
	s.registerRuleProposalExpiry(s.scheduler)
	s.registerTrajectoryManifestRepair(s.scheduler)
	registerTrajectoryRetention(s.scheduler, s.store, s.trajectoryNow)
	// Not a singleton: this instance can only self-heal the providers of
	// brokers it personally holds a live local control-channel socket for
	// (see brokerProviderSelfHealHandler), so every instance must run it.
	s.scheduler.RegisterRecurring("broker-provider-selfheal", 1, s.brokerProviderSelfHealHandler())
	s.scheduler.RegisterRecurringSingleton("broker-message-sweep", 5, store.LockBrokerMessageSweep, s.brokerMessageSweepHandler())
	s.scheduler.RegisterRecurringSingleton("failed-message-retention", 60, store.LockFailedMessageRetention, s.failedMessageRetentionHandler())
	// Chat message retention (hub.chat_retention): checked every minute;
	// the handler runs a tick only while the sweep is active and once
	// tick_interval_minutes have passed since the last one.
	s.scheduler.RegisterRecurringSingleton("chat-retention", 1, store.LockChatRetention, s.chatRetentionHandler())
	// Settled-decision retention (hub.decision_retention, ptone/scion#8984):
	// checked every minute; the handler runs a tick only while experiment,
	// enabled, and a retention window are all active and tick_interval_minutes
	// have elapsed.
	s.scheduler.RegisterRecurringSingleton("decision-retention", 1, store.LockDecisionRetention, s.decisionRetentionHandler())
	// Bounded Hub DB usage-ledger retention (tokenomics.usage_ledger, ptone/scion#9237):
	// checked every minute as a single-leader singleton (LockUsageRetention);
	// enforces sweep_interval between completed passes and continues across
	// ticks within a bounded per-tick budget until every target drains.
	s.scheduler.RegisterRecurringSingleton(
		usageRetentionJobName,
		1,
		store.LockUsageRetention,
		s.usageRetentionHandler(),
	)
	// Hub-to-object-storage analytics export (tokenomics.analytics_export,
	// ptone/scion#9262): checked every minute as a single-leader singleton
	// (LockAnalyticsExport); enforces telemetry.analytics_export.tick_interval
	// per stream (default 5m).
	s.scheduler.RegisterRecurringSingleton(
		analyticsExportJobName,
		1,
		store.LockAnalyticsExport,
		s.analyticsExportHandler(),
	)
	// Hub Cloud Logging agent.usage forwarder (tokenomics.cloud_logging_usage_forwarder,
	// ptone/scion#9262): checked every minute as a single-leader singleton
	// (LockCloudLoggingUsageForwarder); requires Cloud Logging to be configured.
	s.scheduler.RegisterRecurringSingleton(
		usageCloudLoggingForwarderJobName,
		1,
		store.LockCloudLoggingUsageForwarder,
		s.usageCloudLoggingForwarderHandler(),
	)
	// Pooled user-group budget seed reconciliation (tokenomics.token_budgets,
	// ptone/scion#9243, D6): runs nightly (24h) as a singleton to enqueue any
	// missing or incomplete pre-activation seeds; never re-SETs finalized seeds.
	s.scheduler.RegisterRecurringSingleton(
		usageGroupSeedReconcileJobName,
		24*60,
		store.LockUsageGroupSeedReconcile,
		s.usageGroupSeedReconcileHandler(),
	)
	s.scheduler.RegisterRecurringSingleton("exposed-ports-sweep", 5, store.LockExposedPortsSweep, s.exposedPortsSweepHandler())
	s.scheduler.RegisterRecurringSingleton("notification-dispatch-sweep", 5, store.LockNotificationDispatchSweep, s.notificationDispatchSweepHandler())
	s.scheduler.RegisterRecurringSingleton("notification-orphan-gc", 60, store.LockNotificationOrphanGC, s.notificationOrphanGCHandler())
	// Hourly: bounded retention purge for low-volume terminal/audit tables
	// (command_runs, command_requests, artifact_event, broker_dispatch).
	s.scheduler.RegisterRecurringSingleton(
		retention.LowVolumeJobName,
		retention.LowVolumeSweepIntervalMinutes,
		store.LockLowVolumeRetention,
		retention.NewLowVolumeHandler(retention.LowVolumeDeps{
			Store: s.store,
			ArtifactStore: func() retention.ArtifactEventPurger {
				st := s.ArtifactStore()
				if st == nil {
					return nil
				}
				return st
			},
			Logger: slog.Default(),
		}),
	)
	// Hourly: delete hub-instance registry rows 24 h after their last write.
	s.registerHubInstancePrune(s.scheduler)
	// Reconcile stale max_agents_per_broker reservations (ptone/scion#1963),
	// then max_agents_per_project ones (ptone/scion#6033): runs immediately
	// at tick 0 (startup) and then hourly, fixing rows left with
	// released_at IS NULL by the pre-fix stop/suspend paths (or any future
	// drift) and backfilling agents that hold capacity, without a separate
	// one-shot migration.
	s.scheduler.RegisterRecurringSingleton("broker-quota-reconcile", 60, store.LockBrokerQuotaReconcile, s.reconcileQuotaReservations)
	s.scheduler.RegisterRecurringSingleton("reincarnation-sweep", 5, store.LockReincarnationSweep, s.reincarnationSweepHandler())
	s.scheduler.RegisterRecurringSingleton("start-claim-reaper", 1, store.LockStartClaimReaper, s.startClaimReaperHandler())
	s.scheduler.RegisterRecurringSingleton("maintenance-claim-reaper", 1, store.LockMaintenanceClaimReaper, s.maintenanceClaimReaperHandler())
	// Resumable upload session expiry and staging cleanup (ptone/scion#8654 §3.7):
	// runs every minute regardless of hub.large_uploads state so in-flight
	// sessions still drain if the experiment is turned off.
	s.scheduler.RegisterRecurringSingleton(uploadSessionSweepJobName, 1, store.LockUploadSessionSweep, s.uploadSessionSweepHandler())
	// Daily (24 h) report-only scan for orphaned agent directories on mounted
	// shared NFS project storage (ptone/scion#7932); gated by
	// hub.runtime_orphan_reconcile.
	s.scheduler.RegisterRecurringSingleton("nfs-orphan-scan", nfsOrphanScanIntervalMinutes, store.LockNFSOrphanScan, s.nfsOrphanScanHandler())
	// Forced user deletions (ptone/scion#2143): every minute, on every
	// replica (the engine's per-agent lease and the completion's
	// compare-and-set make concurrent runs safe). It runs whether or not
	// hub.user_delete_force_cascade is on, so deletions accepted while it
	// was on complete (see userDeletionReconcileHandler).
	s.scheduler.RegisterRecurring("user-deletion-reconcile", 1, s.userDeletionReconcileHandler())
	// Workspace migration reconciler (ptone/scion#10857): every minute, on
	// every replica (atomic CAS lease takeover makes concurrent runs safe).
	// Gated inside the handler per design §6 (runs only when
	// hub.workspace_migration is enabled or active rows exist).
	s.scheduler.RegisterRecurring("workspace-migration-reconcile", 1, s.workspaceMigrationReconcileHandler())
	go func() {
		// Bounded: a store that does not answer at startup must not leave
		// this goroutine behind.
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		s.demoteOwnClaimsOnRestart(ctx)
	}()

	// A2A bridge sweep — conditional on the bridge being registered as a standalone plugin.
	if a2aExternalURL := s.getA2ABridgeExternalURL(); a2aExternalURL != "" {
		s.scheduler.RegisterRecurringSingleton(
			"a2a-bridge-sweep", 5, store.LockA2ABridgeSweep,
			s.a2aBridgeSweepHandler(a2aExternalURL),
		)
	}

	// Conduit registry maintenance (design v2.4 §3.4): only when this
	// process runs a relay (hub.conduit on at startup). One replica per tick
	// under Postgres; the registry requires the three reaps to run together
	// under one lock.
	if s.conduit.Load() != nil || s.conduitExternal.Load() != nil {
		s.scheduler.RegisterRecurringSingleton("conduit-registry-reap", conduitRegistryReapInterval, store.LockConduitRegistryReap, s.conduitRegistryReapHandler())
	}

	// Register GitHub resolution cache TTL eviction (every 10 minutes)
	if s.ghResolutionStore != nil {
		s.scheduler.RegisterRecurringSingleton("github-resolution-cache-eviction", 10, store.LockGitHubResolutionCacheEviction, s.githubResolutionCacheEvictionHandler())
	}

	// Register HMAC nonce cache TTL eviction (every 5 minutes)
	if s.nonceCacheStore != nil {
		s.scheduler.RegisterRecurringSingleton("nonce-cache-eviction", 5, store.LockNonceCacheEviction, s.nonceCacheEvictionHandler())
	}

	// Register chat link code TTL eviction (every 5 minutes)
	if s.chatLinkStore != nil {
		s.scheduler.RegisterRecurringSingleton("chat-link-code-eviction", 5, store.LockChatLinkCodeEviction, s.chatLinkCodeEvictionHandler())
	}

	// Register GitHub App health check if the app is configured
	s.syncGitHubAppHealthCheckSchedule()

	// Register Jira Cloud health sweep if a Jira site is configured
	s.syncJiraHealthCheckSchedule()

	// Register the scheduled release update check unless the update policy
	// is disabled. The handler skips hubs whose effective mode is git.
	mc := s.config.MaintenanceConfig
	if shouldRegisterReleaseUpdateCheck(mc) {
		intervalHours := mc.CheckIntervalHours
		if intervalHours < 1 {
			intervalHours = 6 // default
		}
		intervalMinutes := intervalHours * 60
		// Add jitter: ±30 minutes to avoid thundering-herd when many hubs
		// check simultaneously (design doc recommendation).
		jitter := mathrand.Intn(61) - 30 // -30 to +30
		intervalMinutes += jitter
		if intervalMinutes < 60 {
			intervalMinutes = 60 // floor at 1 hour
		}
		s.scheduler.RegisterRecurringSingleton(
			"release-update-check",
			intervalMinutes,
			store.LockReleaseUpdateCheck,
			s.releaseUpdateCheckHandler(),
		)
	}

	// Always register the daily release auto-update singleton (~10 min).
	// The handler reads system.auto_update on each tick so UI toggles take
	// effect without a restart even when the hub booted with policy disabled.
	s.scheduler.RegisterRecurringSingleton(
		"release-auto-update",
		releaseAutoUpdateIntervalMinutes,
		store.LockReleaseAutoUpdate,
		s.releaseAutoUpdateHandler(),
	)

	// Periodic reconciliation for Hub-hosted CLI releases (ptone/scion#12743).
	// No-op while hub.cli_releases experiment or hosting/auto_mirror is off.
	s.scheduler.RegisterRecurringSingleton(
		"cli-release-mirror",
		15,
		store.LockCLIReleaseMirror,
		func(ctx context.Context) {
			s.cliReleasesService().ReconcileStartupMirror(ctx)
		},
	)
}

// StartBackgroundServices initializes and starts the scheduler and notification
// dispatcher. It is called by Start() for standalone mode and must be called
// explicitly in combined mode (Hub mounted on WebServer) since Start() is
// not invoked in that case.
func (s *Server) StartBackgroundServices(ctx context.Context) {
	s.mu.Lock()
	if s.cleanupStarted {
		s.mu.Unlock()
		return
	}
	if s.startTime.IsZero() {
		s.startTime = time.Now()
	}
	s.mu.Unlock()

	// Initialize and start the scheduler. Interval and concurrency are
	// configurable via server.scheduler in settings.yaml to let operators
	// tune background load to match their DB capacity (see issue #367).
	var schedOpts []SchedulerOption
	if s.config.SchedulerIntervalSeconds > 0 {
		schedOpts = append(schedOpts, WithTickInterval(time.Duration(s.config.SchedulerIntervalSeconds)*time.Second))
	}
	if s.config.SchedulerMaxConcurrency != nil {
		schedOpts = append(schedOpts, WithMaxConcurrency(*s.config.SchedulerMaxConcurrency))
	}
	// Written under s.mu: a shutdown that begins during startup reads
	// s.scheduler under s.mu.RLock (BeginShutdown, CleanupResources).
	// The reads in registerSchedulerHandlers below run on this
	// goroutine, after this write, so they need no lock.
	sched := NewScheduler(s.store, logging.Subsystem("hub.scheduler"), schedOpts...)
	sched.srv = s
	s.mu.Lock()
	if s.cleanupStarted {
		s.mu.Unlock()
		return
	}
	s.scheduler = sched
	s.mu.Unlock()
	s.registerSchedulerHandlers()
	s.startGitHubAppIdentityInit(ctx)
	s.warnGitHubAppKeyOverride(ctx)
	s.warnSharedProjectStorageNotVisible(ctx)
	refreshPackageHarnessIcons(s, ctx)
	go runPackageHarnessIconRefreshLoop(s, ctx)
	go s.runMCPAuthSweepLoop(ctx)

	// Flag any existing GCP service account rows matching the Hub's own
	// identity before serving traffic.
	if _, err := s.ScanReservedGCPServiceAccounts(ctx); err != nil {
		slog.Warn("startup scan for reserved GCP service accounts completed with errors", "error", err)
	}

	// Read-only one-shot scan at hosted Hub startup logging agent IDs whose
	// stored absolute workspace does not match their resolved project workspace.
	if !s.workstation {
		if _, err := s.ScanHostedExplicitWorkspaces(ctx); err != nil {
			slog.Warn("startup scan for hosted explicit workspaces completed with errors", "error", err)
		}
	}

	// Check stored timestamps (SQLite) and, when some are not canonical UTC,
	// run utc-timestamp-normalize once, after a snapshot. It runs in the
	// background: on a large store the check is a full scan per time column,
	// and nothing at start depends on its result.
	s.startStoredTimestampCheck(ctx)

	// Record the workspaces this hub keeps as its own, and set the hub
	// project ID as the workspace project identity of hub-cloned projects
	// created with a locally generated one.
	s.startClonedProjectIdentityAlignment(ctx)

	// Ensure project-id and project-slug in every shared-backend project's
	// configuration (<ProjectRoot>/.scion), in the background (never
	// blocks start or readiness).
	s.startProjectConfigIdentityEnsure(ctx)

	// Promote workspace-root provisioning markers left by images from
	// before the provisioning state directory, once per start, in the
	// background (provision_promote.go).
	s.startLegacyProvisionPromotion(ctx)

	// Plan the project storage migration in the background so the Files
	// tab notice is known early (never blocks start or readiness).
	s.startStorageMigrationNoticePlan(ctx)

	// Pause schedules whose cron expression carries an unsupported zone
	// prefix before the evaluator's first tick, so it never runs them.
	s.startScheduler(ctx)

	// Start the DB connection-pool stats sampler (P3-6 -> P0-5 gauges). It is a
	// no-op unless an enabled recorder was wired via SetDBMetrics and the store
	// exposes its *sql.DB; this keeps connection-budget saturation observable
	// under multi-replica Postgres (see CONNECTION-BUDGET.md).
	if rec := s.dbMetrics; rec != nil {
		if dbp, ok := s.store.(interface{ DB() *sql.DB }); ok {
			stop := dbmetrics.StartPoolSampler(ctx, rec, dbmetrics.PoolStore, dbp.DB(), 0)
			s.mu.Lock()
			if s.cleanupStarted {
				s.mu.Unlock()
				stop()
				return
			}
			s.stopPoolSampler = stop
			s.mu.Unlock()
		}
	}

	// Sweep any stale host-side SSH git temp key directories left behind by a
	// previous crashed Hub process (best-effort; counts only).
	if removed, failed := util.SweepStaleHostGitSSHDirs(util.DefaultStaleHostGitSSHDirAge); removed > 0 || failed > 0 {
		slog.Info("swept stale host git ssh temp directories", "removed", removed, "failed", failed)
	}

	// Reap abandoned pending artifact versions (exits when ctx is cancelled).
	s.startArtifactReaper(ctx)

	// Collect unreferenced template blobs and abandoned staged uploads
	// (exits when ctx is cancelled).
	s.startTemplateBlobGC(ctx)

	// Collect unrooted Scion Application snapshots, manifests, blobs, and M2
	// shared-root trees after the 24h grace period (exits when ctx is cancelled).
	s.startAppSnapshotGC(ctx)

	// Start rate limiter cleanup goroutines (exit when ctx is cancelled).
	if s.gcpTokenRateLimiter != nil {
		s.gcpTokenRateLimiter.StartCleanup(ctx)
	}
	if s.gcsLinkRateLimiter != nil {
		s.gcsLinkRateLimiter.StartCleanup(ctx)
	}
	if s.oidcTokenRateLimiter != nil {
		s.oidcTokenRateLimiter.StartCleanup(ctx)
	}
	if s.geExchangeRateLimiter != nil {
		s.geExchangeRateLimiter.StartCleanup(ctx)
	}
	if s.externalBearerRateLimiter != nil {
		s.externalBearerRateLimiter.StartCleanup(ctx)
	}
	if s.githubAppSetupRateLimiter != nil {
		s.githubAppSetupRateLimiter.StartCleanup(ctx)
	}
	if s.sshKeyScanRateLimiter != nil {
		s.sshKeyScanRateLimiter.StartCleanup(ctx)
	}
	if s.scimRateLimiter != nil {
		s.scimRateLimiter.StartCleanup(ctx)
	}
	s.bindProxyUserCacheInvalidationEvents()
	if s.cspReportLimiter != nil {
		s.cspReportLimiter.StartCleanup(ctx)
	}
	if s.webhookIngress != nil {
		s.webhookIngress.StartBackground(ctx)
		s.startWebhookEndpointInvalidationSubscriber(ctx)
	}

	// Start OIDC key cleanup loop to remove expired rotated keys from JWKS.
	if s.oidcKeyManager != nil {
		s.oidcKeyManager.StartCleanupLoop(ctx)
	}

	// Start the scheduled chat message sweeper (exits when ctx is cancelled).
	s.startScheduledSendSweeper(ctx)

	// Start the held-message backstop sweeper for Conduit deliver-message (ptone/scion#7881).
	s.startMessageHoldSweeper(ctx)

	// Starred messages need a chat store with the star capability; report
	// a misconfiguration at startup (requests answer 503 meanwhile).
	s.validateMessageStarStore()

	// Start the starred-message upkeep loop (exits when ctx is cancelled).
	// It runs with native chat enabled, whether or not the experiment is.
	s.startMessageStarUpkeep(ctx)

	// Start the periodic message-policy decision retention trim loop
	// (exits when ctx is cancelled; bounded batches).
	s.startMessagePolicyDecisionTrim(ctx)

	// Start the migration of personal chat thread groups into project
	// thread groups (ptone/scion#4424). It exits when ctx is cancelled.
	s.startThreadGroupMigrationSweeper(ctx)

	// Start the background decision settled/facet indexer (ptone/scion#8082).
	// Runs once at boot (outside Migrate) and periodically thereafter; exits
	// when ctx is cancelled.
	s.startDecisionIndexer(ctx)

	// Start the MCP OAuth 2.1 background lifecycle sweeper (ptone/scion#11963).
	// Purges past-retention expired and terminal OAuth rows; exits when ctx is
	// cancelled and is joined in CleanupBackgroundResources.
	s.startMCPOAuthSweeper(ctx)

	// Start notification dispatcher (uses the current event publisher).
	// The dispatcher is resolved lazily so it works even if SetDispatcher
	// is called after Start().
	s.StartNotificationDispatcher()

	// Start lifecycle hook evaluator (uses the current event publisher).
	// The evaluator detects postgres from the EventPublisher type for
	// backend-aware deduplication; callers may also pass WithDBDriver.
	s.StartLifecycleHookEvaluator()

	// Start the hub-instance registry writer last: it waits (at most
	// hubInstanceStartWait) for its first write, so this replica's row
	// usually exists before the listener starts. It runs on the
	// server-lifetime context, so Shutdown/CleanupResources stops it.
	registryCtx := s.ctx
	if registryCtx == nil {
		registryCtx = ctx
	}
	// startHubInstanceRegistry records the loop's stop handle on s;
	// CleanupResources uses it to join the loop and mark the row stopped.
	_ = s.startHubInstanceRegistry(registryCtx)

	// Keep the async start gate's answer fresh (ptone/scion#7250). Started
	// after the registry, so this replica's own row usually exists for its
	// first read. It runs on its own child context; CleanupBackgroundResources
	// cancels and joins it (stopAsyncStartGateRefresher) before the registry
	// row is stopped.
	s.startAsyncStartGateRefresher(registryCtx)

	// Start the lifecycle outbox drainer, only when it has work.
	s.startLifecycleEvents(ctx)

	// Reconcile Tokenomics usage ledger attribution hook and idempotent active-run backfill.
	s.reconcileUsageLedger(ctx)

	// Reconcile Tokenomics raw-token budget limit definitions when enabled (P3.1, D5).
	s.reconcileTokenBudgets(ctx)

	// Start the usage.budget_suspend queue drainer when token budgets are enabled (P3.2 B2).
	s.startBudgetSuspendDrainer(ctx)

	// Start the trigger.event queue drainer when hub.triggers is enabled.
	s.startTriggerDrainer(ctx)

	// Reconcile any expired workspace migrations on hub startup (gated per §6).
	s.startWorkspaceMigrationStartupReconcile(ctx)
}

func (s *Server) Start(ctx context.Context) error {
	s.mu.Lock()
	s.startTime = time.Now()

	handler := s.applyMiddleware(s.mux)

	s.httpServer = &http.Server{
		Addr:         fmt.Sprintf("%s:%d", s.config.Host, s.config.Port),
		Handler:      handler,
		ReadTimeout:  s.config.ReadTimeout,
		WriteTimeout: s.config.WriteTimeout,
	}
	onListening := s.onListening
	s.mu.Unlock()

	s.StartBackgroundServices(ctx)

	slog.Info("Hub API server starting", "host", s.config.Host, "port", s.config.Port)

	// Bind first, so the on-listening hook (SetOnListening) runs only once
	// the port is ours; then serve.
	ln, err := listenThenNotify(s.httpServer.Addr, onListening)
	if err != nil {
		return err
	}
	errCh := make(chan error, 1)
	go func() {
		if err := s.httpServer.Serve(ln); err != nil && err != http.ErrServerClosed {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
		s.mu.RLock()
		hooks := s.shutdownHooks
		s.mu.RUnlock()
		sctx, cancel := hooks.shutdownContext()
		defer cancel()
		return s.Shutdown(sctx)
	}
}

// Shutdown gracefully shuts down the server. It is safe to call even when
// the Server was never started (e.g. New() followed directly by Shutdown()):
// the background-service teardown below always runs via
// CleanupBackgroundResources, and only the HTTP listener drain is skipped
// when there is no listener. It is also safe to call more than once, or
// together with CleanupResources, since both are idempotent and
// http.Server.Shutdown tolerates repeated calls.
//
// The order (ptone/scion#5054) is: mark shutting down (BeginShutdown, a
// no-op if cmd already did it), wait for the co-located broker
// (ShutdownHooks.BeforeHTTPDrain), close the listener and drain HTTP
// (bounded by ctx and 30s), then the background teardown, then
// CloseAuditWriter, so audit records emitted by requests still draining
// are written rather than dropped as closed (remaining-audit P1, AC
// P1-9). Background work is joined inside the teardown, before the audit
// writer and the store close (ptone/scion#4869).
func (s *Server) Shutdown(ctx context.Context) error {
	s.mu.RLock()
	srv := s.httpServer
	hooks := s.shutdownHooks
	s.mu.RUnlock()

	slog.Info("Hub API server shutting down...")
	s.BeginShutdown()

	var err error
	if srv != nil {
		hooks.beforeHTTPDrain(ctx)
		dctx, cancelDrain := hooks.httpDrainContext(ctx)
		err = drainHTTPServer(dctx, srv)
		cancelDrain()
	}

	// Run the shared background-service teardown (control channel, broker
	// auth, scheduler, dispatchers, preview service, link services, event
	// publisher, command bus, etc). It is sync.Once-guarded, so this is a
	// no-op if it already ran.
	_ = s.CleanupBackgroundResources(ctx)

	// After the drain: wait for any in-flight async token-budget re-evaluations
	// and breach handlers (honouring the shutdown ctx) before closing the audit
	// writer / store.
	s.stopBudgetSuspendDrainer(ctx)
	s.mu.RLock()
	budgetEval := s.tokenBudgetEvaluator
	budgetBreach := s.budgetBreachHandler
	s.mu.RUnlock()
	if budgetEval != nil {
		_ = budgetEval.WaitReevalContext(ctx)
	}
	if budgetBreach != nil {
		_ = budgetBreach.WaitContext(ctx)
	}

	// After the drain: close the audit writer (bounded by its own drain
	// timeout; idempotent).
	_ = s.CloseAuditWriter(ctx)

	return err
}

// CleanupResources shuts down Hub-owned resources (control channel, broker
// auth, event publisher, ...) without stopping an HTTP server, and then
// closes the audit writer. It is safe to call more than once, including
// after Shutdown. Callers that still have HTTP requests draining should
// instead call CleanupBackgroundResources before the drain and
// CloseAuditWriter after it (combined mode does this from cmd).
func (s *Server) CleanupResources(ctx context.Context) error {
	_ = s.CleanupBackgroundResources(ctx)
	return s.CloseAuditWriter(ctx)
}

// CloseAuditWriter stops async user last-seen and mutation-audit admission,
// joins in-flight writes before the store closes (bounded by ctx and each
// tracker's timeout, cancelling stuck writes and waiting a short unwind grace),
// and closes the asynchronous decision/broker audit writer: admission stops and
// queued records are drained, bounded by min(ctx deadline, the writer's 5s
// drain timeout). Mutation audit emission is best-effort: writes cancelled at
// the shutdown bound or calls arriving after admission closes are lost (with
// warning logs) rather than hanging shutdown or racing store close; decision
// and broker audit records emitted afterwards are counted as closed. It is
// idempotent and nil-safe. It returns asyncwrite.ErrWorkerStuck when a
// noncooperative log handler is still blocked at the deadline.
//
// Every after-drain path calls it, so it first writes the browser policy
// report refusals counted while requests were draining (the report
// handler's Close is idempotent; CleanupBackgroundResources closed it
// before the drain in combined mode).
func (s *Server) CloseAuditWriter(ctx context.Context) error {
	if s.cspReports != nil {
		s.cspReports.Close()
	}
	if s.webhookIngress != nil {
		s.webhookIngress.Close(ctx)
	}
	if s.userActivity != nil {
		s.userActivity.Close(ctx)
	}
	s.stopUserDeletionWork(ctx)
	if cancelled, remaining := s.mutationAuditWork.stop(ctx, auditWriteTimeout, auditCancelDrainGrace); remaining > 0 {
		slog.Warn("Mutation audit writes still running after cancellation grace; proceeding with shutdown",
			"cancelled", cancelled,
			"running", remaining,
			"timeout", auditWriteTimeout,
			"cancel_grace", auditCancelDrainGrace)
	} else if cancelled > 0 {
		slog.Warn("Cancelled in-flight mutation audit writes at shutdown deadline",
			"cancelled", cancelled,
			"timeout", auditWriteTimeout)
	}
	if s.auditWriter == nil {
		return nil
	}
	return s.auditWriter.Close(ctx)
}

// CleanupBackgroundResources is the once-guarded background teardown of
// CleanupResources without the audit-writer close. Use it where HTTP
// requests may still be draining (Shutdown, and combined mode's web
// server); call CloseAuditWriter after the drain.
func (s *Server) CleanupBackgroundResources(ctx context.Context) error {
	s.cleanupOnce.Do(func() {
		// Fields whose setters take s.mu.Lock are snapshotted once here
		// and only the locals are used below. Setting s.cleanupStarted
		// in the same critical section ensures any concurrent or later
		// call to those setters (StartBackgroundServices,
		// StartNotificationDispatcher, StartLifecycleHookEvaluator,
		// StartMessageBroker, SetMessageBrokerProxy,
		// InitPresenceManager, SetEventPublisher, SetCommandBus) sees
		// cleanup has begun and installs nothing that would go
		// unstopped. The other fields used below are set in New(),
		// before any caller can reach this.
		s.mu.Lock()
		s.cleanupStarted = true
		cc := s.controlChannel
		stopPoolSampler := s.stopPoolSampler
		scheduler := s.scheduler
		notificationDispatcher := s.notificationDispatcher
		lifecycleHookEvaluator := s.lifecycleHookEvaluator
		messageBrokerProxy := s.messageBrokerProxy
		presenceManager := s.presenceManager
		events := s.events
		commandBus := s.commandBus
		s.mu.Unlock()

		slog.Info("Cleaning up Hub resources...")

		// Drain the conduit relay first, while the database, scheduler and
		// server context are still up: the relay row goes draining, every
		// session gets GoAway and the relay deletes its rows (bounded by ctx).
		s.shutdownConduitRelay(ctx)

		// Stop and join the async start gate's refresh loop first (bounded:
		// at most one registry read), so no gate tick reads the registry
		// once this instance's row is marked stopped below (a lone replica
		// would see no live row and log "async start disabled").
		s.stopAsyncStartGateRefresher()

		// Stop the hub-instance registry loop, join it, then mark this
		// instance's row stopped (bounded by hubInstanceStopBudget), so the
		// health summary shows a clean stop as stopped rather than stale.
		// Runs while the store is still open.
		s.stopHubInstanceRegistry(ctx)

		// Stop the lifecycle drainer after its bounded final pass, while
		// the store is still open.
		s.stopLifecycleEvents(ctx)
		s.stopUsageLedger()

		// Stop the DB pool-stats sampler. Safe to call more than once: it
		// wraps either a context.CancelFunc or a no-op from
		// StartPoolSampler. Lives in the Once body so combined mode (which
		// only calls CleanupResources, never Shutdown) also stops it.
		//
		// Read under s.mu above rather than accessed directly here: in
		// combined mode, StartBackgroundServices (which writes this field)
		// runs in one goroutine while the CleanupResources-on-ctx.Done
		// goroutine started earlier (see cmd/server_foreground.go) can race
		// it, so the write and this read must share a lock.
		if stopPoolSampler != nil {
			stopPoolSampler()
		}

		// Cancel server-lifetime context to stop background goroutines
		if s.ctxCancel != nil {
			s.ctxCancel()
		}

		// Stop any pending HA integration update pollers and timeout timers.
		if s.updateTracker != nil {
			s.updateTracker.StopAll()
		}

		// Let a scheduled chat message being delivered finish (bounded)
		// while the stores and event publisher are still open.
		s.stopScheduledSendSweeper(ctx)

		// Stop the Conduit held-message sweeper and wait (bounded) for in-flight re-drives.
		s.stopMessageHoldSweeper(ctx)

		// Wait for a thread group migration pass in progress; the cancelled
		// ctx above makes its store calls return.
		s.stopThreadGroupMigrationSweeper()

		// Stop the background decision indexer and wait for any page in progress.
		s.stopDecisionIndexer()

		// Likewise for a starred-message upkeep pass (bounded at 5 s).
		s.stopMessageStarUpkeep()

		// Stop the periodic message-policy decision retention trim loop and
		// wait for any bounded batch in progress while the store is open.
		s.stopMessagePolicyDecisionTrim()

		// Stop and join the MCP OAuth 2.1 lifecycle sweep loop while the store is open.
		s.stopMCPOAuthSweeper()

		// Drain and join the bounded message-policy shadow worker pool while
		// the store is still open.
		s.stopMessagePolicyGate(ctx)

		// Stop the stored-timestamp check and its run at start, and wait for
		// it (bounded by its own grace) so that a snapshot being copied is
		// interrupted and its temporary file removed before the process exits.
		s.stopStoredTimestampCheck()
		s.stopGitHubAppIdentityInit()
		// Cancel and join background startup / storage maintenance passes
		// before the audit writer and store close (ptone/scion#11573).
		if n := s.startupStorageWork.stop(ctx, startupStorageWorkStopGrace); n > 0 {
			slog.Warn("Startup storage work still running after shutdown grace",
				"running", n, "grace", startupStorageWorkStopGrace)
		}
		s.unbindProxyUserCacheInvalidationEvents()

		// Likewise for an auto-suspend in flight; the cancelled ctx above
		// already stops new ones from starting.
		s.stopAutoSuspendWorker(ctx)

		// Background auto-wakes (auto_wake.go) resume agents and deliver
		// through the broker connections and the store: stop them first.
		s.stopAutoWakes(ctx)

		// Stop the deferred MarkMessageDispatched reconciler while the store is
		// still open so no background CAS races store close (ptone/scion#7495).
		s.stopDispatchedMarkReconciler()

		// Stop broker connection work (connect, disconnect, reconcile and
		// notification drains) before the control channel closes: new
		// work is refused, and running drains claim no more rows, so rows
		// they have not claimed stay pending for the next connect instead
		// of failing on a closed tunnel. The work is joined below, after
		// the control channel closes, while the store is still open
		// (ptone/scion#4869).
		s.brokerWork.closeAdmission()

		if cc != nil {
			cc.Shutdown()
		}
		if n := s.brokerWork.wait(ctx, brokerWorkStopGrace); n > 0 {
			slog.Warn("Broker connection work still running after the shutdown grace; cancelled it",
				"running", n, "grace", brokerWorkStopGrace)
		}
		if s.brokerAuthService != nil {
			s.brokerAuthService.Close()
		}
		if scheduler != nil {
			scheduler.Stop()
		}
		s.waitJiraHealthSweepPrompt(ctx)
		s.stopUserDeletionWork(ctx)
		s.stopWorkspaceMigrationWork(ctx)
		s.stopTriggerDrainer(ctx)
		s.stopGroupBudgetSeedDrainer(ctx)
		if s.wakeRetry != nil {
			s.wakeRetry.Stop()
		}
		s.stopScheduledDetachedFires(ctx)
		s.stopScheduledExecRuns(ctx)
		s.stopCommandRuns(ctx)
		if notificationDispatcher != nil {
			notificationDispatcher.Stop()
		}
		if lifecycleHookEvaluator != nil {
			lifecycleHookEvaluator.Stop()
		}
		if messageBrokerProxy != nil {
			messageBrokerProxy.Stop()
		}
		if s.telegramLinkService != nil {
			s.telegramLinkService.Close()
		}
		if s.discordLinkService != nil {
			s.discordLinkService.Close()
		}
		if s.teamsLinkService != nil {
			s.teamsLinkService.Close()
		}
		if s.slackLinkService != nil {
			s.slackLinkService.Close()
		}
		// Stop the B3 preview engine's nonce cleanup goroutine.
		if s.previewService != nil {
			s.previewService.Close()
		}
		// Stop presence manager and decisions bell workers before closing event publisher
		if presenceManager != nil {
			presenceManager.Stop()
		}
		s.stopPresenceService()
		s.stopDecisionBell()
		if events != nil {
			events.Close()
		}
		if commandBus != nil {
			commandBus.Close()
		}
		if s.logQueryService != nil {
			_ = s.logQueryService.Close()
		}
		if s.logQueryAdapter != nil {
			_ = s.logQueryAdapter.Close()
		}
		s.mu.Lock()
		metricsDashboard := s.metricsDashboard
		s.metricsDashboard = nil
		s.mu.Unlock()
		if metricsDashboard != nil {
			if err := metricsDashboard.Close(); err != nil {
				slog.Warn("Failed to close metrics dashboard", "error", err)
			}
		}
		// Stop the browser policy report flush timer and write the
		// refusals still pending.
		if s.cspReports != nil {
			s.cspReports.Close()
		}
		if s.webhookIngress != nil {
			s.webhookIngress.Close(ctx)
		}
		s.mu.RLock()
		soRuntime := s.systemOneRuntime
		s.mu.RUnlock()
		if soRuntime != nil {
			soRuntime.CloseIdleConnections()
		}
	})
	return nil
}

// Handler returns the HTTP handler for the server.
// This is useful for testing without starting a listener.
func (s *Server) Handler() http.Handler {
	return s.applyMiddleware(s.mux)
}

// runMembershipMigration runs the RS1 one-binding migration at startup.
// R2-R2: wired into production startup, runs before route registration.
// Idempotent — safe to run on every startup. Fails closed on errors.
func (s *Server) runMembershipMigration(ctx context.Context) error {
	log := s.projectsLogger()
	results, err := s.membershipService.MigrateMultiRoleBindings(ctx)
	if err != nil {
		return fmt.Errorf("multi-role binding migration: %w", err)
	}

	var fixed, migErrors int
	for _, r := range results {
		if r.Error != nil {
			migErrors++
			log.Error("membership migration error",
				"project_id", r.ProjectID,
				"principal_id", r.PrincipalID,
				"error", r.Error)
		} else if r.DeletedCount > 0 {
			fixed++
		}
	}

	// Fail closed on any errors (R2-R2 requirement). This covers orphaned
	// role definitions (D-002) and transaction failures. Valid custom
	// coexistence (one built-in + N custom, or zero built-in + N custom) is
	// ignored by migration and never produces errors.
	if migErrors > 0 {
		return fmt.Errorf("membership migration had %d errors — resolve before accepting traffic", migErrors)
	}

	if fixed > 0 {
		log.Info("membership migration complete",
			"principals_fixed", fixed)
	} else {
		log.Debug("membership migration: no duplicates found")
	}

	// D4 membership-only unique constraint.
	//
	// The original D4 partial index blocked ALL second project bindings per
	// principal, which prevented custom project-scoped roles from coexisting
	// with built-in membership. Replace it with a narrower constraint that
	// only enforces "at most one built-in membership role per principal per
	// project" via the membership_kind column.
	//
	// Steps:
	//  1. Drop the legacy over-broad index if it exists.
	//  2. Backfill membership_kind='builtin' on existing built-in membership
	//     bindings (idempotent — only updates NULL rows that match).
	//  3. Install the new partial unique index on membership_kind IS NOT NULL.
	//
	// Fail-closed: abort startup on any DDL/DML failure.
	dbProvider, ok := s.store.(interface{ DB() *sql.DB })
	if !ok {
		return fmt.Errorf("D4 membership index: store does not expose raw DB — cannot install index (fail-closed)")
	}
	db := dbProvider.DB()
	if db == nil {
		return fmt.Errorf("D4 membership index: raw DB is nil — cannot install index (fail-closed)")
	}

	// All three steps run in a single transaction so a crash between
	// steps cannot leave the database without D4 enforcement. Both SQLite
	// and PostgreSQL support transactional DDL (DROP INDEX, CREATE INDEX)
	// and DML (UPDATE) within the same transaction.
	tx, err := txdiag.BeginTx(ctx, db, nil)
	if err != nil {
		return fmt.Errorf("D4 membership index: begin transaction failed (fail-closed): %w", err)
	}
	// Rollback on any failure; Commit below replaces it on success.
	defer func() { _ = tx.Rollback() }()

	// Step 1: Drop legacy over-broad D4 index.
	const dropLegacyIndex = `DROP INDEX IF EXISTS idx_rolebinding_one_per_principal_per_project`
	if _, err := tx.ExecContext(ctx, dropLegacyIndex); err != nil {
		return fmt.Errorf("D4 membership index: drop legacy index failed (fail-closed): %w", err)
	}

	// Step 2: Backfill membership_kind for existing built-in membership bindings.
	// Uses a correlated subquery against role_definitions to find bindings whose
	// role name is a built-in membership role. Idempotent.
	const backfillDML = `UPDATE role_bindings SET membership_kind = 'builtin' ` +
		`WHERE membership_kind IS NULL ` +
		`AND scope_type = 'project' ` +
		`AND role_definition_id IN (` +
		`  SELECT id FROM role_definitions ` +
		`  WHERE name IN ('project-owner', 'project-admin', 'project-member')` +
		`)`
	res, err := tx.ExecContext(ctx, backfillDML)
	if err != nil {
		return fmt.Errorf("D4 membership index: backfill membership_kind failed (fail-closed): %w", err)
	}
	if n, _ := res.RowsAffected(); n > 0 {
		log.Info("D4 membership index: backfilled membership_kind", "rows", n)
	}

	// Step 3: Install the narrower partial unique index.
	// Only constrains rows where membership_kind IS NOT NULL, allowing
	// unlimited custom project-scoped role bindings per principal.
	//
	// PostgreSQL concurrency note: the application-level pre-check in
	// CreateRoleBinding provides clean error messages for sequential callers
	// but cannot guard against concurrent inserts. This partial unique index
	// is the authoritative concurrency guard — PostgreSQL enforces it at the
	// MVCC level, rejecting a second built-in membership binding even when
	// two transactions race. SQLite tests prove the constraint semantics;
	// see TestCreateRoleBinding_BuiltInMembership_ConcurrentRace for the
	// closest approximation. A live PostgreSQL acceptance test exercising
	// concurrent INSERTs against this index should be run during deployment
	// QA to confirm production-equivalent behavior.
	const indexDDL = `CREATE UNIQUE INDEX IF NOT EXISTS ` +
		`idx_rolebinding_one_membership_per_principal_per_project ` +
		`ON role_bindings (principal_type, principal_id, scope_id) ` +
		`WHERE membership_kind IS NOT NULL AND scope_type = 'project'`
	if _, err := tx.ExecContext(ctx, indexDDL); err != nil {
		return fmt.Errorf("D4 membership index creation failed (fail-closed): %w", err)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("D4 membership index: commit failed (fail-closed): %w", err)
	}
	log.Info("D4 membership-only unique index installed on role_bindings")

	return nil
}

// registerRoutes sets up all API routes.
func (s *Server) registerRoutes() {
	// Health and metrics endpoints
	s.mux.HandleFunc("/healthz", s.guarded("/healthz", s.handleHealthz))
	s.mux.HandleFunc("/readyz", s.guarded("/readyz", s.handleReadyz))
	s.mux.HandleFunc("/metrics", s.guarded("/metrics", s.handleMetrics))

	// Authentication endpoints (these routes are handled specially in middleware)
	s.mux.HandleFunc("/api/v1/auth/login", s.guarded("/api/v1/auth/login", s.handleAuthLogin))
	s.mux.HandleFunc("/api/v1/auth/token", s.guarded("/api/v1/auth/token", s.handleAuthToken))
	s.mux.HandleFunc("/api/v1/auth/refresh", s.guarded("/api/v1/auth/refresh", s.handleAuthRefresh))
	s.mux.HandleFunc("/api/v1/auth/validate", s.guarded("/api/v1/auth/validate", s.handleAuthValidate))
	s.mux.HandleFunc("/api/v1/auth/logout", s.guarded("/api/v1/auth/logout", s.handleAuthLogout))
	s.mux.HandleFunc("/api/v1/auth/me", s.guarded("/api/v1/auth/me", s.handleAuthMe))
	s.mux.HandleFunc("/api/v1/auth/admin-status", s.guarded("/api/v1/auth/admin-status", s.handleAuthAdminStatus))
	s.mux.HandleFunc("/api/v1/auth/tokens", s.guarded("/api/v1/auth/tokens", s.handleTokens))
	s.mux.HandleFunc("/api/v1/auth/tokens/", s.guarded("/api/v1/auth/tokens/", s.handleTokenByID))
	s.mux.HandleFunc("/api/v1/auth/scopes", s.guarded("/api/v1/auth/scopes", s.handleAuthScopes))
	// User access credentials for peer hubs: 404 while
	// federation.project_visitors is off or the OIDC provider is not
	// enabled (handlers_federation_token.go).
	s.mux.HandleFunc("POST /api/v1/auth/federation-token", s.guarded("POST /api/v1/auth/federation-token", s.federationTokenHandler()))
	s.mux.HandleFunc("/api/v1/auth/providers", s.guarded("/api/v1/auth/providers", s.handleCLIAuthProviders))

	// GE Google credential exchange endpoint (unauthenticated — authentication endpoint itself)
	s.mux.HandleFunc("/api/v1/auth/integrations/google/exchange", s.guarded("/api/v1/auth/integrations/google/exchange", s.handleGEGoogleExchange))

	// CLI OAuth endpoints (unauthenticated - used for login)
	s.mux.HandleFunc("/api/v1/auth/invite/redeem", s.guarded("/api/v1/auth/invite/redeem", s.handleInviteRedeem))
	s.mux.HandleFunc("/api/v1/auth/cli/authorize", s.guarded("/api/v1/auth/cli/authorize", s.handleCLIAuthAuthorize))
	s.mux.HandleFunc("/api/v1/auth/cli/token", s.guarded("/api/v1/auth/cli/token", s.handleCLIAuthToken))
	s.mux.HandleFunc("/api/v1/auth/cli/device", s.guarded("/api/v1/auth/cli/device", s.handleCLIDeviceAuthorize))
	s.mux.HandleFunc("/api/v1/auth/cli/device/token", s.guarded("/api/v1/auth/cli/device/token", s.handleCLIDeviceToken))

	// API v1 routes
	s.mux.HandleFunc("/api/v1/agents", s.guarded("/api/v1/agents", s.handleAgents))
	s.mux.HandleFunc("/api/v1/agents/", s.guarded("/api/v1/agents/", s.handleAgentByID))

	s.mux.HandleFunc("/api/v1/projects", s.guarded("/api/v1/projects", s.handleProjects))
	s.mux.HandleFunc("/api/v1/projects/register", s.guarded("/api/v1/projects/register", s.handleProjectRegister))
	s.mux.HandleFunc("/api/v1/projects/import", s.guarded("/api/v1/projects/import", s.requireExperiment(experiments.ProjectTemplateBundles, s.handleProjectImport)))
	// Project-nested routes: /api/v1/projects/{projectId}/agents, /api/v1/projects/{projectId}/env, etc.
	// This handler must come before the generic project-by-id handler
	s.mux.HandleFunc("/api/v1/projects/", s.guarded("/api/v1/projects/", s.handleProjectRoutes))

	// Project Desktops routes (experiment-gated via hub.desktops or project opt-in; ptone/scion#12795).
	s.mux.HandleFunc("/api/v1/desktops/", s.guarded("/api/v1/desktops/", desktopByIDHandler(s)))

	s.mux.HandleFunc("/api/v1/runtime-brokers", s.guarded("/api/v1/runtime-brokers", s.handleRuntimeBrokers))
	s.mux.HandleFunc("/api/v1/runtime-brokers/", s.guarded("/api/v1/runtime-brokers/", s.handleRuntimeBrokerRoutes))

	s.mux.HandleFunc("/api/v1/templates", s.guarded("/api/v1/templates", s.handleTemplatesV2))
	s.mux.HandleFunc("/api/v1/templates/", s.guarded("/api/v1/templates/", s.handleTemplateByIDV2))

	// Scope-addressed service accounts. The project-nested routes under
	// /api/v1/projects/{id}/gcp-service-accounts remain registered and
	// unchanged; these routes exist for scopes that have no project to nest
	// under.
	//
	// The by-id subtree serves PARENTLESS accounts only -- hub and user scope.
	// A project-scoped account is 404 there, so this is not a second address
	// for accounts that already have one; it is the only address for accounts
	// that have none. P4 registered the collection alone because it only
	// needed to list; P5 needs to view, re-verify and delete a hub-scoped
	// account from a UI and a CLI that are not inside any project.
	s.mux.HandleFunc("/api/v1/gcp-service-accounts", s.guarded("/api/v1/gcp-service-accounts", s.handleGCPServiceAccounts))
	s.mux.HandleFunc("/api/v1/gcp-service-accounts/mint", s.guarded("/api/v1/gcp-service-accounts/mint", s.handleGCPServiceAccountsMint))
	s.mux.HandleFunc("/api/v1/gcp-service-accounts/", s.guarded("/api/v1/gcp-service-accounts/", s.handleGCPServiceAccountByID))

	s.mux.HandleFunc("/api/v1/gcs/object", s.guarded("/api/v1/gcs/object", s.handleGCSObject))
	s.mux.HandleFunc("/api/v1/conduit/grant-keys", s.guarded("/api/v1/conduit/grant-keys", s.handleConduitGrantKeys))
	s.mux.HandleFunc("/api/v1/conduit", s.guarded("/api/v1/conduit", s.handleConduit))
	s.mux.HandleFunc("/api/v1/desktop-guest/redeem", s.guarded("/api/v1/desktop-guest/redeem", desktopGuestHandler(s, (*desktops.GuestCredentials).HandleRedeem)))
	s.mux.HandleFunc("/api/v1/desktop-guest/refresh", s.guarded("/api/v1/desktop-guest/refresh", desktopGuestHandler(s, (*desktops.GuestCredentials).HandleRefresh)))

	// Artifact service (pkg/artifacts).
	// The patterns are literal here, not mounted through
	// artifacts.Service.RegisterRoutes, because the route-metadata tests and
	// the route-authz manifest lint read registrations from this file;
	// TestArtifactRoutesMatchService pins them to artifacts.RoutePatterns().
	artifactsHandler := s.artifactsHandler()
	s.mux.HandleFunc("/api/v1/artifacts", s.guarded("/api/v1/artifacts", artifactsHandler.ServeHTTP))
	s.mux.HandleFunc("/api/v1/artifacts/", s.guarded("/api/v1/artifacts/", artifactsHandler.ServeHTTP))
	s.mux.HandleFunc("/api/v1/artifacts/shared/", s.guarded("/api/v1/artifacts/shared/", artifactsHandler.ServeHTTP))
	s.mux.HandleFunc("/api/v1/artifacts/view/", s.guarded("/api/v1/artifacts/view/", artifactsHandler.ServeHTTP))
	// Page view of an agent's exposed port (hub.port_view experiment,
	// checked per request in the handler).
	s.mux.HandleFunc("/api/v1/portview/", s.guarded("/api/v1/portview/", s.handlePortView))

	s.mux.HandleFunc("/api/v1/skills", s.guarded("/api/v1/skills", s.handleSkills))
	s.mux.HandleFunc("/api/v1/skills/", s.guarded("/api/v1/skills/", s.handleSkillByID))

	s.mux.HandleFunc("/api/v1/skill-registries", s.guarded("/api/v1/skill-registries", s.handleSkillRegistries))
	s.mux.HandleFunc("/api/v1/skill-registries/", s.guarded("/api/v1/skill-registries/", s.handleSkillRegistryByID))

	s.mux.HandleFunc("/api/v1/harness-configs", s.guarded("/api/v1/harness-configs", s.handleHarnessConfigs))
	s.mux.HandleFunc("/api/v1/harness-configs/", s.guarded("/api/v1/harness-configs/", s.handleHarnessConfigByID))

	// Hub-scoped pre-start hooks. The project-scoped equivalents live under
	// /api/v1/projects/{projectId}/pre-start-hooks (see handleProjectRoutes).
	s.mux.HandleFunc("/api/v1/pre-start-hooks", s.guarded("/api/v1/pre-start-hooks", s.handleHubPreStartHooks))
	s.mux.HandleFunc("/api/v1/pre-start-hooks/", s.guarded("/api/v1/pre-start-hooks/", s.handleHubPreStartHookByID))

	s.mux.HandleFunc("/api/v1/users", s.guarded("/api/v1/users", s.handleUsers))
	s.mux.HandleFunc("/api/v1/users/", s.guarded("/api/v1/users/", s.handleUserByID))

	// Environment variables and secrets (generic endpoints)
	s.mux.HandleFunc("/api/v1/env", s.guarded("/api/v1/env", s.handleEnvVars))
	s.mux.HandleFunc("/api/v1/env/", s.guarded("/api/v1/env/", s.handleEnvVarByKey))
	s.mux.HandleFunc("/api/v1/secrets", s.guarded("/api/v1/secrets", s.handleSecrets))
	s.mux.HandleFunc("/api/v1/secrets/", s.guarded("/api/v1/secrets/", s.handleSecretByKey))
	s.mux.HandleFunc("/api/v1/pending-secrets", s.guarded("/api/v1/pending-secrets", s.handlePendingSecrets))
	s.mux.HandleFunc("/api/v1/pending-secrets/", s.guarded("/api/v1/pending-secrets/", s.handlePendingSecrets))

	// Session metrics (DB-backed, distinct from Cloud Monitoring metrics dashboard)
	s.mux.HandleFunc("/api/v1/metrics/session/", s.guarded("/api/v1/metrics/session/", s.handleSessionMetrics))

	// Groups and Policies (Hub Permissions System)
	s.mux.HandleFunc("/api/v1/groups", s.guarded("/api/v1/groups", s.handleGroups))
	s.mux.HandleFunc("/api/v1/groups/", s.guarded("/api/v1/groups/", s.handleGroupRoutes))
	// CO1: Policy routes return 410 Gone. Authorization uses RoleBindings.
	s.mux.HandleFunc("/api/v1/policies", s.guarded("/api/v1/policies", s.handlePolicies))
	s.mux.HandleFunc("/api/v1/policies/", s.guarded("/api/v1/policies/", s.handlePolicyRoutes))

	// Authorization explain endpoint
	s.mux.HandleFunc("/api/v1/authz/explain", s.guarded("/api/v1/authz/explain", s.handleAuthzExplain))

	// Principal resolution endpoints (Phase 4)
	s.mux.HandleFunc("/api/v1/users/me/groups", s.guarded("/api/v1/users/me/groups", s.handleMyGroups))
	// A project visitor's own visitor grants (ptone/scion#4603).
	s.mux.HandleFunc("/api/v1/users/me/visitor-grants", s.guarded("/api/v1/users/me/visitor-grants", s.handleUserMeVisitorGrants))
	// A project visitor's own DMs with agents (ptone/scion#4603).
	s.mux.HandleFunc("/api/v1/users/me/visitor-dms", s.guarded("/api/v1/users/me/visitor-dms", s.handleUserMeVisitorDMs))
	s.mux.HandleFunc("/api/v1/principals/", s.guarded("/api/v1/principals/", s.handlePrincipalRoutes))

	// User-scoped injected-skills endpoints (/users/me/...)
	s.mux.HandleFunc("/api/v1/users/me/injected-skills", s.guarded("/api/v1/users/me/injected-skills", s.handleUserMeInjectedSkills))
	s.mux.HandleFunc("/api/v1/users/me/injected-skills/", s.guarded("/api/v1/users/me/injected-skills/", func(w http.ResponseWriter, r *http.Request) {
		entryID := strings.TrimPrefix(r.URL.Path, "/api/v1/users/me/injected-skills/")
		entryID = strings.TrimSuffix(entryID, "/")
		s.handleUserMeInjectedSkillByID(w, r, entryID)
	}))

	// Agent delegation grants the caller issued (.design/agent-delegation.md
	// §7); session only, and available while hub.agent_delegation is off.
	s.mux.HandleFunc("/api/v1/users/me/delegations", s.guarded("/api/v1/users/me/delegations", s.handleUserMeDelegations))
	s.mux.HandleFunc("/api/v1/users/me/delegations/revoke-all", s.guarded("/api/v1/users/me/delegations/revoke-all", s.handleUserMeDelegationsRevokeAll))

	// User-scoped terminal workspace persistence (/users/me/terminal-workspace)
	s.mux.HandleFunc("/api/v1/users/me/terminal-workspace", s.guarded("/api/v1/users/me/terminal-workspace", s.handleUserMeTerminalWorkspace))

	// User-scoped execution container registration (/users/me/exec-container)
	s.mux.HandleFunc("/api/v1/users/me/exec-container", s.guarded("/api/v1/users/me/exec-container", s.handleUserMeExecContainer))

	// Profile decisions roll-up across member projects (/users/me/decisions)
	s.mux.HandleFunc("/api/v1/users/me/decisions", s.guarded("/api/v1/users/me/decisions", s.withDecisionsBellReconcile(s.handleUserMeDecisions)))
	s.mux.HandleFunc("/api/v1/users/me/decisions/suggestions", s.guarded("/api/v1/users/me/decisions/suggestions", s.handleUserMeDecisionSuggestions))

	// Profile secret requests roll-up across member projects and DMs (/users/me/secret-requests)
	s.mux.HandleFunc("/api/v1/users/me/secret-requests", s.guarded("/api/v1/users/me/secret-requests", s.handleUserMeActionInbox(&secretRequestActionInboxKind{srv: s})))

	// Profile command requests roll-up for the caller as named approver (/users/me/command-requests)
	s.mux.HandleFunc("/api/v1/users/me/command-requests", s.guarded("/api/v1/users/me/command-requests", s.handleUserMeActionInbox(&commandRequestActionInboxKind{srv: s})))

	// Profile inbox summary across categories (/users/me/inbox/summary)
	s.mux.HandleFunc("/api/v1/users/me/inbox/summary", s.guarded("/api/v1/users/me/inbox/summary", s.handleUserMeInboxSummary))

	// User-wide best-effort inbox message stream (/users/me/messages/stream, gated by hub.mcp_server)
	s.mux.HandleFunc("/api/v1/users/me/messages/stream", s.guarded("/api/v1/users/me/messages/stream", s.handleUserMeMessagesStream))

	// User-scoped template endpoints (/users/me/templates)
	s.mux.HandleFunc("/api/v1/users/me/templates", s.guarded("/api/v1/users/me/templates", s.handleUserMeTemplates))
	s.mux.HandleFunc("/api/v1/users/me/templates/", s.guarded("/api/v1/users/me/templates/", func(w http.ResponseWriter, r *http.Request) {
		templateID := strings.TrimPrefix(r.URL.Path, "/api/v1/users/me/templates/")
		templateID = strings.TrimSuffix(templateID, "/")
		s.handleUserMeTemplateByID(w, r, templateID)
	}))

	// Hub-scope injected-skills endpoint
	s.mux.HandleFunc("/api/v1/hub/settings/injected-skills", s.guarded("/api/v1/hub/settings/injected-skills", s.handleHubInjectedSkills))

	// Broker registration endpoints (Runtime Broker HMAC authentication)
	s.mux.HandleFunc("/api/v1/brokers", s.guarded("/api/v1/brokers", s.handleBrokersEndpoint))
	s.mux.HandleFunc("/api/v1/brokers/join", s.guarded("/api/v1/brokers/join", s.handleBrokerJoin))
	s.mux.HandleFunc("/api/v1/brokers/", s.guarded("/api/v1/brokers/", s.handleBrokerByIDRoutes))

	// Broker plugin inbound message delivery
	s.mux.HandleFunc("/api/v1/broker/inbound", s.guarded("/api/v1/broker/inbound", s.handleBrokerInbound))
	s.mux.HandleFunc("/api/v1/broker/inbound/routed", s.guarded("/api/v1/broker/inbound/routed", s.handleBrokerInboundRouted))
	s.mux.HandleFunc("/api/v1/broker/inbound/attachments", s.guarded("/api/v1/broker/inbound/attachments", s.handleBrokerAttachmentsUpload))
	s.mux.HandleFunc("/api/v1/broker/inbound/attachments/check", s.guarded("/api/v1/broker/inbound/attachments/check", s.handleBrokerAttachmentsCheck))

	// Broker plugin callback delivery (interactive card responses, action acks)
	s.mux.HandleFunc("/api/v1/broker/callback", s.guarded("/api/v1/broker/callback", s.handleBrokerCallback))

	// Broker plugin project listing (fresh list for /setup flows)
	s.mux.HandleFunc("/api/v1/broker/projects", s.guarded("/api/v1/broker/projects", s.handleBrokerProjects))

	// Admin system endpoints: declarative guard enforces hub-admin; handler-local checks remain as defense-in-depth.
	s.mux.HandleFunc("/api/v1/admin/maintenance", s.guarded("/api/v1/admin/maintenance", s.handleAdminMaintenance))
	s.mux.HandleFunc("/api/v1/admin/maintenance/operations", s.guarded("/api/v1/admin/maintenance/operations", s.handleAdminMaintenanceOps))
	s.mux.HandleFunc("/api/v1/admin/maintenance/operations/", s.guarded("/api/v1/admin/maintenance/operations/", s.handleAdminMaintenanceOps))
	s.mux.HandleFunc("/api/v1/admin/maintenance/migrations/", s.guarded("/api/v1/admin/maintenance/migrations/", s.handleAdminMaintenanceMigrations))
	s.mux.HandleFunc("/api/v1/admin/attachments/backfill", s.guarded("/api/v1/admin/attachments/backfill", s.handleAdminAttachmentsBackfill))
	s.mux.HandleFunc("/api/v1/admin/maintenance/check-updates", s.guarded("/api/v1/admin/maintenance/check-updates", s.handleCheckForUpdates))
	s.mux.HandleFunc("/api/v1/admin/maintenance/update-available", s.guarded("/api/v1/admin/maintenance/update-available", s.handleUpdateAvailable))
	s.mux.HandleFunc("/api/v1/admin/maintenance/restart", s.guarded("/api/v1/admin/maintenance/restart", s.handleAdminRestart))
	s.mux.HandleFunc("/api/v1/admin/maintenance/update-status", s.guarded("/api/v1/admin/maintenance/update-status", s.handleUpdateStatus))
	s.mux.HandleFunc("/api/v1/admin/maintenance/auto-update", s.guarded("/api/v1/admin/maintenance/auto-update", s.handleAdminMaintenanceAutoUpdate))
	s.mux.HandleFunc("/api/v1/admin/maintenance/releases", s.guarded("/api/v1/admin/maintenance/releases", s.handleMaintenanceReleases))

	// Hub-hosted CLI releases (gated by hub.cli_releases; ptone/scion#12743).
	cliRelHandlers := s.cliReleasesHandlers()
	s.mux.HandleFunc("GET /api/v1/cli-releases/manifest", s.guarded("GET /api/v1/cli-releases/manifest", s.requireExperiment(experiments.HubCLIReleases, cliRelHandlers.HandleManifest)))
	s.mux.HandleFunc("GET /api/v1/cli-releases/{tag}/SHA256SUMS", s.guarded("GET /api/v1/cli-releases/{tag}/SHA256SUMS", s.requireExperiment(experiments.HubCLIReleases, cliRelHandlers.HandleChecksums)))
	s.mux.HandleFunc("GET /api/v1/cli-releases/{tag}/assets/{os}/{arch}", s.guarded("GET /api/v1/cli-releases/{tag}/assets/{os}/{arch}", s.requireExperiment(experiments.HubCLIReleases, cliRelHandlers.HandleAssetDownload)))
	s.mux.HandleFunc("GET /api/v1/admin/maintenance/cli-releases", s.guarded("GET /api/v1/admin/maintenance/cli-releases", s.requireExperiment(experiments.HubCLIReleases, cliRelHandlers.HandleAdminGet)))
	s.mux.HandleFunc("PUT /api/v1/admin/maintenance/cli-releases/config", s.guarded("PUT /api/v1/admin/maintenance/cli-releases/config", s.requireExperiment(experiments.HubCLIReleases, cliRelHandlers.HandleAdminPutConfig)))
	s.mux.HandleFunc("POST /api/v1/admin/maintenance/cli-releases/mirror", s.guarded("POST /api/v1/admin/maintenance/cli-releases/mirror", s.requireExperiment(experiments.HubCLIReleases, cliRelHandlers.HandleAdminMirror)))
	s.mux.HandleFunc("POST /api/v1/admin/maintenance/cli-releases/{tag}/assets/{os}/{arch}", s.guarded("POST /api/v1/admin/maintenance/cli-releases/{tag}/assets/{os}/{arch}", s.requireExperiment(experiments.HubCLIReleases, cliRelHandlers.HandleAdminUploadAsset)))
	s.mux.HandleFunc("DELETE /api/v1/admin/maintenance/cli-releases/{tag}", s.guarded("DELETE /api/v1/admin/maintenance/cli-releases/{tag}", s.requireExperiment(experiments.HubCLIReleases, cliRelHandlers.HandleAdminDeleteRelease)))
	s.mux.HandleFunc("/api/v1/admin/scheduler", s.guarded("/api/v1/admin/scheduler", s.handleAdminScheduler))
	s.mux.HandleFunc("/api/v1/admin/allow-list", s.guarded("/api/v1/admin/allow-list", s.handleAdminAllowList))
	s.mux.HandleFunc("/api/v1/admin/allow-list/", s.guarded("/api/v1/admin/allow-list/", s.handleAdminAllowListByEmail))
	// Federated workload registration and listing (federation.project_visitors; 404 while off).
	s.mux.HandleFunc("/api/v1/admin/federated-workloads", s.guarded("/api/v1/admin/federated-workloads", s.handleAdminFederatedWorkloads))
	s.mux.HandleFunc("/api/v1/admin/federated-workloads/", s.guarded("/api/v1/admin/federated-workloads/", s.handleAdminFederatedWorkloadByID))
	s.mux.HandleFunc("/api/v1/admin/users/invite/bulk", s.guarded("/api/v1/admin/users/invite/bulk", s.handleAdminUserInviteBulk))
	s.mux.HandleFunc("/api/v1/admin/users/invite", s.guarded("/api/v1/admin/users/invite", s.handleAdminUserInvite))
	s.mux.HandleFunc("/api/v1/admin/invites", s.guarded("/api/v1/admin/invites", s.handleAdminInvites))
	s.mux.HandleFunc("/api/v1/admin/invites/", s.guarded("/api/v1/admin/invites/", s.handleAdminInviteByID))
	s.mux.HandleFunc("/api/v1/admin/server-config/schema", s.guarded("/api/v1/admin/server-config/schema", s.handleAdminServerConfigSchema))
	s.mux.HandleFunc("/api/v1/admin/server-config/sections/", s.guarded("/api/v1/admin/server-config/sections/", s.handleAdminServerConfigSectionReset))
	s.mux.HandleFunc("/api/v1/admin/server-config", s.guarded("/api/v1/admin/server-config", s.handleAdminServerConfig))
	s.mux.HandleFunc("/api/v1/admin/branding/normalize-asset", s.guarded("/api/v1/admin/branding/normalize-asset", hubbranding.HandleNormalizeAsset))
	harnessIconsBackend := serverHarnessIconsBackend{s: s}
	harnessIconsUpdatedBy := func(ctx context.Context) string {
		if u := GetUserIdentityFromContext(ctx); u != nil {
			if u.Email() != "" {
				return u.Email()
			}
			return u.ID()
		}
		return ""
	}
	harnessIconByKeyHandler := hubbranding.HandleHarnessIconByKey(harnessIconsBackend, harnessIconsUpdatedBy)
	s.mux.HandleFunc("GET /api/v1/admin/branding/harness-icons", s.guarded("GET /api/v1/admin/branding/harness-icons", hubbranding.HandleHarnessIconsCollection(harnessIconsBackend)))
	s.mux.HandleFunc("GET /api/v1/admin/branding/harness-icons/{key}", s.guarded("GET /api/v1/admin/branding/harness-icons/{key}", harnessIconByKeyHandler))
	s.mux.HandleFunc("PUT /api/v1/admin/branding/harness-icons/{key}", s.guarded("PUT /api/v1/admin/branding/harness-icons/{key}", harnessIconByKeyHandler))
	s.mux.HandleFunc("DELETE /api/v1/admin/branding/harness-icons/{key}", s.guarded("DELETE /api/v1/admin/branding/harness-icons/{key}", harnessIconByKeyHandler))

	// Portable avatar packs (catalog read/export and Hub admin stage/install/delete).
	avatarsHandler := avatars.NewHandlers(avatarsDeps{s})
	s.mux.HandleFunc("GET /api/v1/avatars/catalog", s.guarded("GET /api/v1/avatars/catalog", avatarsHandler.HandleCatalog))
	s.mux.HandleFunc("GET /api/v1/avatars/packs/{id}/export", s.guarded("GET /api/v1/avatars/packs/{id}/export", avatarsHandler.HandlePackExport))
	s.mux.HandleFunc("GET /api/v1/admin/avatar-packs", s.guarded("GET /api/v1/admin/avatar-packs", avatarsHandler.HandleAdminPacks))
	s.mux.HandleFunc("POST /api/v1/admin/avatar-packs/stage", s.guarded("POST /api/v1/admin/avatar-packs/stage", avatarsHandler.HandleAdminStage))
	s.mux.HandleFunc("POST /api/v1/admin/avatar-packs/install", s.guarded("POST /api/v1/admin/avatar-packs/install", avatarsHandler.HandleAdminInstall))
	s.mux.HandleFunc("DELETE /api/v1/admin/avatar-packs/{id}", s.guarded("DELETE /api/v1/admin/avatar-packs/{id}", avatarsHandler.HandleAdminPackByID))

	// HTML artifact build-pack catalogs (hub.artifact_build_packs; 404 while off).
	s.artifactPackHandlers = artifactpacks.NewHandlers(artifactPacksDeps{s})
	s.mux.HandleFunc("GET /api/v1/admin/artifact-build-packs", s.guarded("GET /api/v1/admin/artifact-build-packs", s.requireExperiment(experiments.ArtifactBuildPacks, s.artifactPackHandlers.HandleHubAdminRoot)))
	s.mux.HandleFunc("POST /api/v1/admin/artifact-build-packs/validate", s.guarded("POST /api/v1/admin/artifact-build-packs/validate", s.requireExperiment(experiments.ArtifactBuildPacks, s.artifactPackHandlers.HandleHubAdminRoot)))
	s.mux.HandleFunc("POST /api/v1/admin/artifact-build-packs/install", s.guarded("POST /api/v1/admin/artifact-build-packs/install", s.requireExperiment(experiments.ArtifactBuildPacks, s.artifactPackHandlers.HandleHubAdminRoot)))
	s.mux.HandleFunc("POST /api/v1/admin/artifact-build-packs/{id}/{version}/retire", s.guarded("POST /api/v1/admin/artifact-build-packs/{id}/{version}/retire", s.requireExperiment(experiments.ArtifactBuildPacks, s.artifactPackHandlers.HandleHubAdminRoot)))
	s.mux.HandleFunc("GET /api/v1/admin/artifact-build-packs/{id}/{version}/export", s.guarded("GET /api/v1/admin/artifact-build-packs/{id}/{version}/export", s.requireExperiment(experiments.ArtifactBuildPacks, s.artifactPackHandlers.HandleHubAdminRoot)))
	s.mux.HandleFunc("/api/v1/admin/project-defaults", s.guarded("/api/v1/admin/project-defaults", s.handleAdminProjectDefaults))
	s.mux.HandleFunc("/api/v1/admin/messaging", s.guarded("/api/v1/admin/messaging", s.handleAdminMessaging))
	s.mux.HandleFunc("/api/v1/admin/experiments", s.guarded("/api/v1/admin/experiments", s.handleAdminExperiments))
	s.mux.HandleFunc("/api/v1/admin/profiling", s.guarded("/api/v1/admin/profiling", s.handleAdminProfiling))
	// Chat message retention settings (hub.chat_retention; 404 while off).
	s.mux.HandleFunc("/api/v1/admin/chat-retention", s.guarded("/api/v1/admin/chat-retention", s.handleAdminChatRetention))
	// Decision retention settings (hub.decision_retention; 404 while off).
	s.mux.HandleFunc("/api/v1/admin/decision-retention", s.guarded("/api/v1/admin/decision-retention", s.handleAdminDecisionRetention))
	s.mux.HandleFunc("/api/v1/admin/conduit/grant-keys/rotate", s.guarded("/api/v1/admin/conduit/grant-keys/rotate", s.handleAdminConduitGrantKeyRotate))
	s.mux.HandleFunc("/api/v1/admin/conduit/grant-keys/revoke", s.guarded("/api/v1/admin/conduit/grant-keys/revoke", s.handleAdminConduitGrantKeyRevoke))
	s.mux.HandleFunc("/api/v1/admin/keys/status", s.guarded("/api/v1/admin/keys/status", s.adminKeyStatusHandler()))
	s.mux.HandleFunc("/api/v1/admin/agents/reset-auth-all", s.guarded("/api/v1/admin/agents/reset-auth-all", s.handleAdminResetAuthAll))
	s.mux.HandleFunc("/api/v1/admin/delegation-adoption", s.guarded("/api/v1/admin/delegation-adoption", s.handleDelegationAdoption))
	s.mux.HandleFunc("/api/v1/admin/delegation-adoption/previews", s.guarded("/api/v1/admin/delegation-adoption/previews", s.handleDelegationAdoptionPreviews))
	s.mux.HandleFunc("/api/v1/admin/delegation-adoption/commits", s.guarded("/api/v1/admin/delegation-adoption/commits", s.handleDelegationAdoptionCommits))
	s.mux.HandleFunc("/api/v1/admin/gcp-quota", s.guarded("/api/v1/admin/gcp-quota", s.handleAdminGCPQuota))
	s.mux.HandleFunc("/api/v1/admin/lifecycle-hooks", s.guarded("/api/v1/admin/lifecycle-hooks", s.handleAdminLifecycleHooks))
	s.mux.HandleFunc("/api/v1/admin/lifecycle-hooks/", s.guarded("/api/v1/admin/lifecycle-hooks/", s.handleAdminLifecycleHookByID))
	// System One provider instance administration (hub.system_one; 404 while off).
	// Checked per request inside the handlers rather than with requireExperiment
	// at registration so servers built over a synthetic test registry still boot.
	s.mux.HandleFunc("/api/v1/admin/system-one/adapters", s.guarded("/api/v1/admin/system-one/adapters", s.handleAdminSystemOneAdapters))
	s.mux.HandleFunc("/api/v1/admin/system-one/instances", s.guarded("/api/v1/admin/system-one/instances", s.handleAdminSystemOneInstances))
	s.mux.HandleFunc("/api/v1/admin/system-one/instances/", s.guarded("/api/v1/admin/system-one/instances/", s.handleAdminSystemOneInstanceByName))
	s.mux.HandleFunc("/api/v1/admin/validate-resources", s.guarded("/api/v1/admin/validate-resources", s.handleAdminValidateResources))
	s.mux.HandleFunc("/api/v1/admin/integrations", s.guarded("/api/v1/admin/integrations", s.handleAdminIntegrations))
	s.mux.HandleFunc("/api/v1/admin/integrations/teams/manifest", s.guarded("/api/v1/admin/integrations/teams/manifest", s.handleTeamsManifestDownload))
	s.mux.HandleFunc("/api/v1/admin/integrations/", s.guarded("/api/v1/admin/integrations/", s.handleAdminIntegrationByName))
	s.mux.HandleFunc("/api/v1/admin/diagnostics/logs/stream", s.guarded("/api/v1/admin/diagnostics/logs/stream", s.handleDiagnosticsLogsStream))
	s.mux.HandleFunc("/api/v1/admin/diagnostics/logs", s.guarded("/api/v1/admin/diagnostics/logs", s.handleDiagnosticsLogs))
	s.mux.HandleFunc("/api/v1/admin/health/summary", s.guarded("/api/v1/admin/health/summary", s.handleHealthSummary))
	s.mux.HandleFunc("/api/v1/admin/orphaned-agents", s.guarded("/api/v1/admin/orphaned-agents", s.handleAdminOrphanedAgents))
	s.mux.HandleFunc("/api/v1/admin/runtime-orphans", s.guarded("/api/v1/admin/runtime-orphans", s.handleAdminRuntimeOrphans))
	s.mux.HandleFunc("/api/v1/admin/messaging/divergence", s.guarded("/api/v1/admin/messaging/divergence", s.handleAdminMessagingDivergence))
	s.mux.HandleFunc("/api/v1/metrics/", s.guarded("/api/v1/metrics/", s.handleMetricsDashboard))
	s.mux.HandleFunc("/api/v1/admin/metrics-dashboard", s.guarded("/api/v1/admin/metrics-dashboard", s.handleAdminMetricsDashboard)) // legacy backward-compat

	// Quota management (PR-B3)
	s.mux.HandleFunc("/api/v1/admin/limits", s.guarded("/api/v1/admin/limits", s.handleAdminLimits))
	s.mux.HandleFunc("/api/v1/admin/limits/", s.guarded("/api/v1/admin/limits/", s.handleAdminLimitByID))
	s.mux.HandleFunc("/api/v1/admin/entitlements/", s.guarded("/api/v1/admin/entitlements/", s.handleAdminEntitlementByID))
	s.mux.HandleFunc("/api/v1/admin/quota-weights", s.guarded("/api/v1/admin/quota-weights", s.handleAdminQuotaWeights))
	s.mux.HandleFunc("/api/v1/admin/usage", s.guarded("/api/v1/admin/usage", s.handleAdminUsage))
	s.mux.HandleFunc("/api/v1/admin/usage/", s.guarded("/api/v1/admin/usage/", s.handleAdminUsageByLimit))
	s.mux.HandleFunc("/api/v1/usage/me", s.guarded("/api/v1/usage/me", s.handleUsageMe))

	// Tokenomics Track 1 usage read APIs (distinct from /api/v1/usage/me quota usage).
	// /api/v1/usage is an exact-match pattern (no trailing slash) so it never shadows /api/v1/usage/me.
	s.mux.HandleFunc("/api/v1/usage", s.guarded("/api/v1/usage", s.handleGlobalUsage))
	s.mux.HandleFunc("/api/v1/me/usage", s.guarded("/api/v1/me/usage", s.handleMeUsage))
	s.mux.HandleFunc("/api/v1/me/usage/budgets", s.guarded("/api/v1/me/usage/budgets", s.handleMeUsageBudgets))

	// Hub pricing configuration admin APIs (behind tokenomics.pricing, ptone/scion#9266)
	s.mux.HandleFunc("/api/v1/admin/pricing/overrides", s.guarded("/api/v1/admin/pricing/overrides", s.handleAdminPricingOverrides))
	s.mux.HandleFunc("/api/v1/admin/pricing/overrides/", s.guarded("/api/v1/admin/pricing/overrides/", s.handleAdminPricingOverrideByID))
	s.mux.HandleFunc("/api/v1/admin/pricing/aliases", s.guarded("/api/v1/admin/pricing/aliases", s.handleAdminPricingAliases))
	s.mux.HandleFunc("/api/v1/admin/pricing/aliases/", s.guarded("/api/v1/admin/pricing/aliases/", s.handleAdminPricingAliasByID))
	s.mux.HandleFunc("/api/v1/admin/pricing/catalog", s.guarded("/api/v1/admin/pricing/catalog", s.handleAdminPricingCatalog))
	s.mux.HandleFunc("/api/v1/admin/pricing/quote", s.guarded("/api/v1/admin/pricing/quote", s.handleAdminPricingQuote))
	s.mux.HandleFunc("/api/v1/admin/pricing/export", s.guarded("/api/v1/admin/pricing/export", s.handleAdminPricingExport))
	s.mux.HandleFunc("/api/v1/admin/pricing/import", s.guarded("/api/v1/admin/pricing/import", s.handleAdminPricingImport))

	// Personal live-agent delegate APIs (behind hub.voice_mode, ptone/scion#12181)
	s.mux.HandleFunc("/api/v1/delegate", s.guarded("/api/v1/delegate", s.handleDelegateGet))
	s.mux.HandleFunc("/api/v1/delegate/messages", s.guarded("/api/v1/delegate/messages", s.handleDelegateMessages))
	s.mux.HandleFunc("/api/v1/delegate/replies", s.guarded("/api/v1/delegate/replies", s.handleDelegateReplies))
	s.mux.HandleFunc("/api/v1/delegate/replies/bulk-dismiss", s.guarded("/api/v1/delegate/replies/bulk-dismiss", func(w http.ResponseWriter, r *http.Request) {
		s.delegateArea().HandleBulkDismissReplies(w, r)
	}))
	s.mux.HandleFunc("/api/v1/delegate/replies/", s.guarded("/api/v1/delegate/replies/", s.handleDelegateReplySubroute))
	s.mux.HandleFunc("/api/v1/delegate/interactions", s.guarded("/api/v1/delegate/interactions", s.handleDelegateInteractions))
	s.mux.HandleFunc("/api/v1/delegate/interactions/clear-played", s.guarded("/api/v1/delegate/interactions/clear-played", func(w http.ResponseWriter, r *http.Request) {
		s.delegateArea().HandleClearPlayedReplies(w, r)
	}))
	s.mux.HandleFunc("/api/v1/delegate/sources/", s.guarded("/api/v1/delegate/sources/", s.handleDelegateSource))

	// Role management (PR-C1)
	s.mux.HandleFunc("/api/v1/admin/roles", s.guarded("/api/v1/admin/roles", s.handleAdminRoles))
	s.mux.HandleFunc("/api/v1/admin/roles/export", s.guarded("/api/v1/admin/roles/export", s.handleAdminRolesExport))
	s.mux.HandleFunc("/api/v1/admin/roles/import", s.guarded("/api/v1/admin/roles/import", s.handleAdminRolesImport))
	s.mux.HandleFunc("/api/v1/admin/roles/", s.guarded("/api/v1/admin/roles/", s.handleAdminRoleByID))
	s.mux.HandleFunc("/api/v1/admin/role-bindings", s.guarded("/api/v1/admin/role-bindings", s.handleAdminRoleBindings))
	s.mux.HandleFunc("/api/v1/admin/role-bindings/replace", s.guarded("/api/v1/admin/role-bindings/replace", s.handleAdminRoleBindingsReplace))
	s.mux.HandleFunc("/api/v1/admin/role-bindings/", s.guarded("/api/v1/admin/role-bindings/", s.handleAdminRoleBindingByID))
	s.mux.HandleFunc("/api/v1/admin/permissions", s.guarded("/api/v1/admin/permissions", s.handleAdminPermissions))
	s.mux.HandleFunc("/api/v1/admin/access-constraints", s.guarded("/api/v1/admin/access-constraints", s.requireExperiment(experiments.AccessConstraints, s.handleAdminAccessConstraints)))
	s.mux.HandleFunc("GET /api/v1/admin/access-constraints/{id}/audit", s.guarded("GET /api/v1/admin/access-constraints/{id}/audit", s.requireExperiment(experiments.AccessConstraints, s.handleAdminAccessConstraintAudit)))
	s.mux.HandleFunc("/api/v1/admin/access-constraints/", s.guarded("/api/v1/admin/access-constraints/", s.requireExperiment(experiments.AccessConstraints, s.handleAdminAccessConstraintByID)))
	s.mux.HandleFunc("/api/v1/admin/access-constraint-previews", s.guarded("/api/v1/admin/access-constraint-previews", s.requireExperiment(experiments.AccessConstraints, s.handleAdminAccessConstraintPreviews)))
	s.mux.HandleFunc("/api/v1/admin/access-constraint-previews/", s.guarded("/api/v1/admin/access-constraint-previews/", s.requireExperiment(experiments.AccessConstraints, s.handleAdminAccessConstraintPreviews)))
	s.mux.HandleFunc("/api/v1/admin/effective-access", s.guarded("/api/v1/admin/effective-access", s.handleAdminEffectiveAccess))
	s.mux.HandleFunc("/api/v1/admin/effective-permissions", s.guarded("/api/v1/admin/effective-permissions", s.requireExperiment(experiments.EffectivePermissions, s.handleAdminEffectivePermissions)))

	// Notification endpoints (user-facing)
	s.mux.HandleFunc("/api/v1/notifications", s.guarded("/api/v1/notifications", s.handleNotifications))
	s.mux.HandleFunc("/api/v1/notifications/", s.guarded("/api/v1/notifications/", s.handleNotificationRoutes))

	// Message inbox endpoints (user-facing)
	s.mux.HandleFunc("/api/v1/messages", s.guarded("/api/v1/messages", s.handleMessages))
	s.mux.HandleFunc("/api/v1/messages/", s.guarded("/api/v1/messages/", s.handleMessageRoutes))
	s.mux.HandleFunc("/api/v1/message-channels", s.guarded("/api/v1/message-channels", s.handleMessageChannels))

	// Conversation endpoints (user and agent facing)
	s.mux.HandleFunc("/api/v1/conversations", s.guarded("/api/v1/conversations", s.handleListConversations))
	s.mux.HandleFunc("/api/v1/conversations/", s.guarded("/api/v1/conversations/", s.handleConversationRoutes))
	s.mux.HandleFunc("/api/v1/conversations/resolve", s.guarded("/api/v1/conversations/resolve", s.handleConversationResolve))
	s.mux.HandleFunc("/api/v1/conversations/bulk", s.guarded("/api/v1/conversations/bulk", s.handleConversationBulk))
	// Project-scoped chat thread groups (ptone/scion#4424).
	s.mux.HandleFunc("/api/v1/thread-groups", s.guarded("/api/v1/thread-groups", s.handleThreadGroups))
	s.mux.HandleFunc("/api/v1/thread-groups/", s.guarded("/api/v1/thread-groups/", s.handleThreadGroupRoutes))

	// Cross-project messaging endpoints (Phase 3)
	s.mux.HandleFunc("/api/v1/messaging/capabilities", s.guarded("/api/v1/messaging/capabilities", s.handleMessagingCapabilities))
	s.mux.HandleFunc("/api/v1/messaging/targets/resolve", s.guarded("/api/v1/messaging/targets/resolve", s.handleMessagingTargetsResolve))

	// Native chat endpoints. Registration is gated on server.native_chat.enabled,
	// so disabling the feature makes every /api/v1/chat/* path 404 rather than
	// leaving a live API behind a hidden UI. This is a startup-time gate:
	// flipping the toggle requires a hub restart (same as the message broker).
	if s.nativeChatEnabled() {
		// chatRoute refuses every credential the chat routes do not accept
		// (chatCredentialAllowed) before the handler runs.
		// Chat thread prefs (Phase 3 — visibility mode persistence)
		s.mux.HandleFunc("/api/v1/chat/prefs", s.guarded("/api/v1/chat/prefs", s.chatRoute(s.handleChatPrefs)))

		// Wave-2 chat endpoints (conversation REST API)
		s.mux.HandleFunc("/api/v1/chat/spaces", s.guarded("/api/v1/chat/spaces", s.chatRoute(s.handleChatSpaces)))
		s.mux.HandleFunc("/api/v1/chat/spaces/", s.guarded("/api/v1/chat/spaces/", s.chatRoute(s.handleChatSpaceRoutes)))
		s.mux.HandleFunc("/api/v1/chat/conversations/", s.guarded("/api/v1/chat/conversations/", s.chatRoute(s.handleChatConversationRoutes)))
		s.mux.HandleFunc("/api/v1/chat/topics/", s.guarded("/api/v1/chat/topics/", s.chatRoute(s.handleChatTopicRoutes)))
		s.mux.HandleFunc("/api/v1/chat/dms", s.guarded("/api/v1/chat/dms", s.chatRoute(s.handleChatDMs)))
		s.mux.HandleFunc("/api/v1/chat/unread-count", s.guarded("/api/v1/chat/unread-count", s.chatRoute(s.handleChatUnreadCount)))
		s.mux.HandleFunc("/api/v1/chat/user-prefs", s.guarded("/api/v1/chat/user-prefs", s.chatRoute(s.handleChatUserPrefs)))
		s.mux.HandleFunc("/api/v1/chat/presence", s.guarded("/api/v1/chat/presence", s.chatRoute(s.handleChatPresence)))
		// Scion-wide user presence endpoints (hub.user_presence; 404 while off).
		s.mux.HandleFunc("/api/v1/presence", s.guarded("/api/v1/presence", s.requireExperiment(experiments.UserPresence, s.handlePresenceUpsert)))
		s.mux.HandleFunc("/api/v1/presence/offline", s.guarded("/api/v1/presence/offline", s.requireExperiment(experiments.UserPresence, s.handlePresenceOffline)))
		s.mux.HandleFunc("/api/v1/chat/search", s.guarded("/api/v1/chat/search", s.chatRoute(s.handleChatSearch)))
		// Starred messages.
		s.mux.HandleFunc("/api/v1/chat/stars", s.guarded("/api/v1/chat/stars", s.chatRoute(s.handleChatStars)))
		s.mux.HandleFunc("/api/v1/chat/stars/", s.guarded("/api/v1/chat/stars/", s.chatRoute(s.handleChatStarRoutes)))
		s.mux.HandleFunc("/api/v1/chat/starred-conversations", s.guarded("/api/v1/chat/starred-conversations", s.chatRoute(s.handleChatStarredConversations)))
		s.mux.HandleFunc("/api/v1/chat/attachments", s.guarded("/api/v1/chat/attachments", s.chatAttachmentRoute(s.handleChatAttachments)))
		s.mux.HandleFunc("/api/v1/chat/attachments/", s.guarded("/api/v1/chat/attachments/", s.chatAttachmentRoute(s.handleChatAttachmentByID)))
		// Decision prompt decisions: read and answer (web.decisions; 404 while off).
		s.mux.HandleFunc("/api/v1/decisions/", s.guarded("/api/v1/decisions/", s.chatRoute(s.handleDecisionRoutes)))
		// Decision prompt set answers and dismissal (web.decisions; 404 while off).
		s.mux.HandleFunc("/api/v1/decision-prompts/", s.guarded("/api/v1/decision-prompts/", s.handleDecisionPromptRoutes))
	}

	// Secret request responder endpoints (hub.agent_secrets; 404 while off).
	s.mux.HandleFunc("/api/v1/secret-requests/", s.guarded("/api/v1/secret-requests/", s.handleSecretRequestRoutes))

	// Command request responder endpoints (hub.command_requests; 404 while off).
	s.mux.HandleFunc("/api/v1/command-requests/", s.guarded("/api/v1/command-requests/", s.handleCommandRequestRoutes))

	// Attachment delivery capability redemption by brokers (ptone/scion#4596).
	s.mux.HandleFunc("/api/v1/attachment-deliveries/", s.guarded("/api/v1/attachment-deliveries/", s.handleAttachmentDelivery))

	// Scion Application snapshot manifest & blob URLs for Runtime Brokers (ptone/scion#11027).
	s.mux.HandleFunc("/api/v1/apps/snapshots/", s.guarded("/api/v1/apps/snapshots/", s.handleAppSnapshots))

	// WebSocket control channel endpoint for Runtime Brokers
	s.mux.HandleFunc("/api/v1/runtime-brokers/connect", s.guarded("/api/v1/runtime-brokers/connect", s.handleRuntimeBrokerConnect))

	// GCP identity endpoints (agent token auth)
	s.mux.HandleFunc("/api/v1/agent/gcp-token", s.guarded("/api/v1/agent/gcp-token", s.handleAgentGCPToken))
	s.mux.HandleFunc("/api/v1/agent/gcp-identity-token", s.guarded("/api/v1/agent/gcp-identity-token", s.handleAgentGCPIdentityToken))

	// Agent self-service secret fetch (agent token auth)
	s.mux.HandleFunc("POST /api/v1/agent/secrets", s.guarded("POST /api/v1/agent/secrets", s.handleAgentSecretFetch))

	// Agent self-service hub metadata (agent token auth)
	s.mux.HandleFunc("GET /api/v1/agent/hub", s.guarded("GET /api/v1/agent/hub", s.handleAgentHubInfo))

	// Agent self-service decision list, show, interpreted answers, and withdraw (agent token auth; 404 when web.decisions is off)
	s.mux.HandleFunc("/api/v1/agent/decisions", s.guarded("/api/v1/agent/decisions", s.handleAgentDecisionRoutes))
	s.mux.HandleFunc("/api/v1/agent/decisions/", s.guarded("/api/v1/agent/decisions/", s.handleAgentDecisionRoutes))

	// Agent self-service secret-request list and withdraw (agent token auth; 404 when hub.agent_secrets is off)
	s.mux.HandleFunc("/api/v1/agent/secret-requests", s.guarded("/api/v1/agent/secret-requests", s.handleAgentSecretRequestRoutes))
	s.mux.HandleFunc("/api/v1/agent/secret-requests/", s.guarded("/api/v1/agent/secret-requests/", s.handleAgentSecretRequestRoutes))

	// Agent self-service command-request list and withdraw (agent token auth; 404 when hub.command_requests is off)
	s.mux.HandleFunc("/api/v1/agent/command-requests", s.guarded("/api/v1/agent/command-requests", s.handleAgentCommandRequestRoutes))
	s.mux.HandleFunc("/api/v1/agent/command-requests/", s.guarded("/api/v1/agent/command-requests/", s.handleAgentCommandRequestRoutes))

	// Public settings endpoint (no auth required for telemetry default, etc.)
	s.mux.HandleFunc("/api/v1/settings/public", s.guarded("/api/v1/settings/public", s.handlePublicSettings))

	// Test-identity gate status for the web test-hub banner, readable
	// without authentication (ptone/scion#4240).
	s.mux.HandleFunc("GET /api/v1/test-infra/status", s.guarded("GET /api/v1/test-infra/status", s.handleTestInfraStatus))

	// Policy reports from browsers showing the web pages; no sign-in (browsers send reports on their own).
	s.mux.HandleFunc("POST /api/v1/csp-reports", s.guarded("POST /api/v1/csp-reports", s.handleCSPReport))

	// Resolved experiments map for signed-in callers (ptone/scion#2217).
	s.mux.HandleFunc("/api/v1/experiments", s.guarded("/api/v1/experiments", s.handleExperiments))

	// Profiling switches the web client acts on, for signed-in callers.
	s.mux.HandleFunc("/api/v1/profiling", s.guarded("/api/v1/profiling", s.handleProfiling))

	// Built-in SaaS SCM provider host table for signed-in callers (ptone/scion#1421).
	s.mux.HandleFunc("GET /api/v1/scm/providers", s.guarded("GET /api/v1/scm/providers", s.requireExperiment(experiments.SCMMultiProvider, s.handleListSCMProviders)))

	// GitHub App integration endpoints: method-aware permission enforcement.
	// Read operations use hub.github_app.read; mutations use hub.github_app.update.
	s.mux.HandleFunc("GET /api/v1/github-app", s.guarded("GET /api/v1/github-app", s.handleGetGitHubApp))
	s.mux.HandleFunc("PUT /api/v1/github-app", s.guarded("PUT /api/v1/github-app", s.handleUpdateGitHubApp))
	s.mux.HandleFunc("GET /api/v1/github-app/installations", s.guarded("GET /api/v1/github-app/installations", s.handleListGitHubAppInstallations))
	s.mux.HandleFunc("POST /api/v1/github-app/installations", s.guarded("POST /api/v1/github-app/installations", s.handleCreateGitHubAppInstallation))
	s.mux.HandleFunc("GET /api/v1/github-app/installations/", s.guarded("GET /api/v1/github-app/installations/", s.handleGitHubAppInstallationByIDRead))
	s.mux.HandleFunc("PUT /api/v1/github-app/installations/", s.guarded("PUT /api/v1/github-app/installations/", s.handleGitHubAppInstallationByIDWrite))
	s.mux.HandleFunc("DELETE /api/v1/github-app/installations/", s.guarded("DELETE /api/v1/github-app/installations/", s.handleGitHubAppInstallationByIDWrite))
	s.mux.HandleFunc("POST /api/v1/github-app/installations/discover", s.guarded("POST /api/v1/github-app/installations/discover", s.handleGitHubAppDiscover))
	s.mux.HandleFunc("POST /api/v1/github-app/sync-permissions", s.guarded("POST /api/v1/github-app/sync-permissions", s.handleGitHubAppSyncPermissions))
	s.mux.HandleFunc("GET /api/v1/github-app/repo-routing", s.guarded("GET /api/v1/github-app/repo-routing", s.requireGitHubTriggers(s.handleListGitHubAppRepoRouting)))
	s.mux.HandleFunc("PUT /api/v1/github-app/repo-routing/{owner}/{repo}", s.guarded("PUT /api/v1/github-app/repo-routing/{owner}/{repo}", s.requireGitHubTriggers(s.handlePutGitHubAppRepoRouting)))
	s.mux.HandleFunc("DELETE /api/v1/github-app/repo-routing/{owner}/{repo}", s.guarded("DELETE /api/v1/github-app/repo-routing/{owner}/{repo}", s.requireGitHubTriggers(s.handleDeleteGitHubAppRepoRouting)))
	s.mux.HandleFunc("GET /api/v1/trigger-presets", s.guarded("GET /api/v1/trigger-presets", s.requireAnyTriggerPresets(s.handleListTriggerPresets)))
	s.mux.HandleFunc("POST /api/v1/trigger-presets/compile", s.guarded("POST /api/v1/trigger-presets/compile", s.requireAnyTriggerPresets(s.handleCompileTriggerPreset)))
	s.mux.HandleFunc("GET /api/v1/message-policy-presets", s.guarded("GET /api/v1/message-policy-presets", s.requireExperiment(experiments.MessagePolicies, messagepolicypresets.HandleList)))

	// Jira Cloud integration endpoints (ptone/scion#10054, Phases A1-A3).
	// Gated behind hub.jira_integration; read uses hub.jira.read, mutations use hub.jira.update.
	s.mux.HandleFunc("GET /api/v1/jira", s.guarded("GET /api/v1/jira", s.requireExperiment(experiments.JiraIntegration, s.handleGetJira)))
	s.mux.HandleFunc("PUT /api/v1/jira", s.guarded("PUT /api/v1/jira", s.requireExperiment(experiments.JiraIntegration, s.handleUpdateJira)))
	s.mux.HandleFunc("DELETE /api/v1/jira", s.guarded("DELETE /api/v1/jira", s.requireExperiment(experiments.JiraIntegration, s.handleDeleteJira)))
	s.mux.HandleFunc("POST /api/v1/jira/webhook-secret/rotate", s.guarded("POST /api/v1/jira/webhook-secret/rotate", s.requireExperiment(experiments.JiraIntegration, s.handleRotateJiraWebhookSecret)))
	s.mux.HandleFunc("GET /api/v1/jira/links", s.guarded("GET /api/v1/jira/links", s.requireExperiment(experiments.JiraIntegration, s.handleListJiraLinks)))
	s.mux.HandleFunc("GET /api/v1/jira/service-accounts", s.guarded("GET /api/v1/jira/service-accounts", s.requireExperiment(experiments.JiraIntegration, s.handleListJiraServiceAccounts)))
	s.mux.HandleFunc("POST /api/v1/jira/service-accounts", s.guarded("POST /api/v1/jira/service-accounts", s.requireExperiment(experiments.JiraIntegration, s.handleCreateJiraServiceAccount)))
	s.mux.HandleFunc("PUT /api/v1/jira/service-accounts/{id}", s.guarded("PUT /api/v1/jira/service-accounts/{id}", s.requireExperiment(experiments.JiraIntegration, s.handleUpdateJiraServiceAccount)))
	s.mux.HandleFunc("DELETE /api/v1/jira/service-accounts/{id}", s.guarded("DELETE /api/v1/jira/service-accounts/{id}", s.requireExperiment(experiments.JiraIntegration, s.handleDeleteJiraServiceAccount)))
	s.mux.HandleFunc("POST /api/v1/jira/service-accounts/{id}/verify", s.guarded("POST /api/v1/jira/service-accounts/{id}/verify", s.requireExperiment(experiments.JiraIntegration, s.handleVerifyJiraServiceAccount)))

	// Voice Mode shared WebSocket endpoint (ptone/scion#12199), user preset voice catalog (ptone/scion#12373),
	// and proactive updates human APIs (ptone/scion#12549).
	// Gated behind hub.voice_mode; returns 404 when disabled.
	s.mux.HandleFunc("/api/v1/voice/ws", s.guarded("/api/v1/voice/ws", s.requireExperiment(experiments.VoiceMode, s.handleVoiceWS)))
	s.mux.HandleFunc("GET /api/v1/voice/voices", s.guarded("GET /api/v1/voice/voices", s.requireExperiment(experiments.VoiceMode, s.handleUserVoiceCatalog)))
	s.mux.HandleFunc("GET /api/v1/voice/continuity", s.guarded("GET /api/v1/voice/continuity", s.requireExperiment(experiments.VoiceMode, s.handleVoiceContinuity)))
	s.mux.HandleFunc("GET /api/v1/voice/proactive/preferences", s.guarded("GET /api/v1/voice/proactive/preferences", s.requireExperiment(experiments.VoiceMode, s.handleVoiceProactivePreferences)))
	s.mux.HandleFunc("PUT /api/v1/voice/proactive/preferences", s.guarded("PUT /api/v1/voice/proactive/preferences", s.requireExperiment(experiments.VoiceMode, s.handleVoiceProactivePreferences)))
	s.mux.HandleFunc("GET /api/v1/voice/proactive/devices/{installationId}", s.guarded("GET /api/v1/voice/proactive/devices/{installationId}", s.requireExperiment(experiments.VoiceMode, s.handleVoiceProactiveDevice)))
	s.mux.HandleFunc("PUT /api/v1/voice/proactive/devices/{installationId}", s.guarded("PUT /api/v1/voice/proactive/devices/{installationId}", s.requireExperiment(experiments.VoiceMode, s.handleVoiceProactiveDevice)))
	s.mux.HandleFunc("GET /api/v1/voice/updates", s.guarded("GET /api/v1/voice/updates", s.requireExperiment(experiments.VoiceMode, s.handleVoiceUpdatesList)))
	s.mux.HandleFunc("POST /api/v1/voice/updates/{id}/action", s.guarded("POST /api/v1/voice/updates/{id}/action", s.requireExperiment(experiments.VoiceMode, s.handleVoiceUpdateAction)))
	voiceSourceRefH := newVoiceSourceRefHandler(s)
	s.mux.HandleFunc("GET /api/v1/voice/source-ref/{liveMessageId}", s.guarded("GET /api/v1/voice/source-ref/{liveMessageId}", s.requireExperiment(experiments.VoiceMode, voiceSourceRefH.HandleGetSourceRef)))

	// Voice Mode sparse long-term user memory endpoints (ptone/scion#12551).
	// Gated behind hub.voice_mode inside MemoryHandler;
	// returns 404 experiment_disabled when disabled.
	voiceMemH := newVoiceMemoryHandler(s)
	s.mux.HandleFunc("GET /api/v1/voice/memory", s.guarded("GET /api/v1/voice/memory", voiceMemH.HandleList))
	s.mux.HandleFunc("POST /api/v1/voice/memory", s.guarded("POST /api/v1/voice/memory", voiceMemH.HandleCreate))
	s.mux.HandleFunc("PATCH /api/v1/voice/memory/{id}", s.guarded("PATCH /api/v1/voice/memory/{id}", voiceMemH.HandleUpdate))
	s.mux.HandleFunc("DELETE /api/v1/voice/memory/{id}", s.guarded("DELETE /api/v1/voice/memory/{id}", voiceMemH.HandleDelete))
	s.mux.HandleFunc("POST /api/v1/voice/memory/clear", s.guarded("POST /api/v1/voice/memory/clear", voiceMemH.HandleClear))
	s.mux.HandleFunc("PUT /api/v1/voice/memory/pause", s.guarded("PUT /api/v1/voice/memory/pause", voiceMemH.HandlePause))

	// Voice Mode opt-in debug transcript lifecycle (ptone/scion#12597). Owner-only;
	// 404 experiment_disabled unless hub.voice_mode and hub.voice_debug_transcript are both on.
	voiceDbgH := newVoiceDebugTranscriptHandler(s)
	s.mux.HandleFunc("GET /api/v1/voice/debug-transcripts/status", s.guarded("GET /api/v1/voice/debug-transcripts/status", voiceDbgH.HandleStatus))
	s.mux.HandleFunc("POST /api/v1/voice/debug-transcripts/start", s.guarded("POST /api/v1/voice/debug-transcripts/start", voiceDbgH.HandleStart))
	s.mux.HandleFunc("POST /api/v1/voice/debug-transcripts/stop", s.guarded("POST /api/v1/voice/debug-transcripts/stop", voiceDbgH.HandleStop))
	s.mux.HandleFunc("GET /api/v1/voice/debug-transcripts/entries", s.guarded("GET /api/v1/voice/debug-transcripts/entries", voiceDbgH.HandleEntries))
	s.mux.HandleFunc("POST /api/v1/voice/debug-transcripts/export", s.guarded("POST /api/v1/voice/debug-transcripts/export", voiceDbgH.HandleExport))
	s.mux.HandleFunc("DELETE /api/v1/voice/debug-transcripts/sessions/{id}", s.guarded("DELETE /api/v1/voice/debug-transcripts/sessions/{id}", voiceDbgH.HandleDeleteSession))
	s.mux.HandleFunc("DELETE /api/v1/voice/debug-transcripts", s.guarded("DELETE /api/v1/voice/debug-transcripts", voiceDbgH.HandleDeleteAll))

	// Voice Mode Hub-admin provider configuration (ptone/scion#12328) & preset voice catalog (ptone/scion#12373).
	// Reads require hub.config.read; writes require hub.config.update + interactive session.
	s.mux.HandleFunc("GET /api/v1/admin/voice", s.guarded("GET /api/v1/admin/voice", s.handleAdminVoice))
	s.mux.HandleFunc("PUT /api/v1/admin/voice", s.guarded("PUT /api/v1/admin/voice", s.handleAdminVoice))
	s.mux.HandleFunc("DELETE /api/v1/admin/voice", s.guarded("DELETE /api/v1/admin/voice", s.handleAdminVoice))
	s.mux.HandleFunc("GET /api/v1/admin/voice/voices", s.guarded("GET /api/v1/admin/voice/voices", s.handleAdminVoiceCatalog))
	s.mux.HandleFunc("POST /api/v1/admin/voice/voices/refresh", s.guarded("POST /api/v1/admin/voice/voices/refresh", s.handleAdminVoiceCatalogRefresh))

	// SCIM 2.0 provisioning admin control plane (GoogleCloudPlatform/scion#6159).
	// Gated behind hub.scim_provisioning; super-admin only (hub.scim.read / hub.scim.update).
	s.mux.HandleFunc("GET /api/v1/admin/scim/config", s.guarded("GET /api/v1/admin/scim/config", s.requireExperiment(experiments.SCIMProvisioning, s.handleGetSCIMConfig)))
	s.mux.HandleFunc("PUT /api/v1/admin/scim/config", s.guarded("PUT /api/v1/admin/scim/config", s.requireExperiment(experiments.SCIMProvisioning, s.handleUpdateSCIMConfig)))
	s.mux.HandleFunc("GET /api/v1/admin/scim/tokens", s.guarded("GET /api/v1/admin/scim/tokens", s.requireExperiment(experiments.SCIMProvisioning, s.handleListSCIMTokens)))
	s.mux.HandleFunc("POST /api/v1/admin/scim/tokens", s.guarded("POST /api/v1/admin/scim/tokens", s.requireExperiment(experiments.SCIMProvisioning, s.handleCreateSCIMToken)))
	s.mux.HandleFunc("POST /api/v1/admin/scim/tokens/{id}/revoke", s.guarded("POST /api/v1/admin/scim/tokens/{id}/revoke", s.requireExperiment(experiments.SCIMProvisioning, s.handleRevokeSCIMToken)))
	s.mux.HandleFunc("DELETE /api/v1/admin/scim/tokens/{id}", s.guarded("DELETE /api/v1/admin/scim/tokens/{id}", s.requireExperiment(experiments.SCIMProvisioning, s.handleDeleteSCIMToken)))

	// SCIM 2.0 provisioning protocol surface (/scim/v2/*; GoogleCloudPlatform/scion#6159).
	// Authenticated exclusively by UnifiedAuthMiddleware Step 0 (scion_scim_*
	// bearer tokens) + RouteSCIM defense-in-depth guard; 404 when disabled.
	scimH := s.scimArea()
	s.mux.HandleFunc("GET /scim/v2/ServiceProviderConfig", s.guarded("GET /scim/v2/ServiceProviderConfig", scimH.HandleServiceProviderConfig))
	s.mux.HandleFunc("GET /scim/v2/ResourceTypes", s.guarded("GET /scim/v2/ResourceTypes", scimH.HandleListResourceTypes))
	s.mux.HandleFunc("GET /scim/v2/ResourceTypes/{id}", s.guarded("GET /scim/v2/ResourceTypes/{id}", scimH.HandleGetResourceType))
	s.mux.HandleFunc("GET /scim/v2/Schemas", s.guarded("GET /scim/v2/Schemas", scimH.HandleListSchemas))
	s.mux.HandleFunc("GET /scim/v2/Schemas/{id}", s.guarded("GET /scim/v2/Schemas/{id}", scimH.HandleGetSchema))
	s.mux.HandleFunc("GET /scim/v2/Users", s.guarded("GET /scim/v2/Users", scimH.HandleListUsers))
	s.mux.HandleFunc("POST /scim/v2/Users", s.guarded("POST /scim/v2/Users", scimH.HandleCreateUser))
	s.mux.HandleFunc("GET /scim/v2/Users/{id}", s.guarded("GET /scim/v2/Users/{id}", scimH.HandleGetUser))
	s.mux.HandleFunc("PUT /scim/v2/Users/{id}", s.guarded("PUT /scim/v2/Users/{id}", scimH.HandleReplaceUser))
	s.mux.HandleFunc("PATCH /scim/v2/Users/{id}", s.guarded("PATCH /scim/v2/Users/{id}", scimH.HandlePatchUser))
	s.mux.HandleFunc("DELETE /scim/v2/Users/{id}", s.guarded("DELETE /scim/v2/Users/{id}", scimH.HandleDeleteUser))
	s.mux.HandleFunc("GET /scim/v2/Groups", s.guarded("GET /scim/v2/Groups", scimH.HandleListGroups))
	s.mux.HandleFunc("POST /scim/v2/Groups", s.guarded("POST /scim/v2/Groups", scimH.HandleCreateGroup))
	s.mux.HandleFunc("GET /scim/v2/Groups/{id}", s.guarded("GET /scim/v2/Groups/{id}", scimH.HandleGetGroup))
	s.mux.HandleFunc("PUT /scim/v2/Groups/{id}", s.guarded("PUT /scim/v2/Groups/{id}", scimH.HandleReplaceGroup))
	s.mux.HandleFunc("PATCH /scim/v2/Groups/{id}", s.guarded("PATCH /scim/v2/Groups/{id}", scimH.HandlePatchGroup))
	s.mux.HandleFunc("DELETE /scim/v2/Groups/{id}", s.guarded("DELETE /scim/v2/Groups/{id}", scimH.HandleDeleteGroup))

	// Hub test identities (ptone/scion#4240). Always registered; each
	// handler returns 404 unless --test-mode is member or above.
	// The gate runs before the route guard, so a hub without the flag
	// answers 404 to every caller, whatever its permissions.
	s.mux.HandleFunc("POST /api/v1/test-identities", s.testIdentitiesGate(s.guarded("POST /api/v1/test-identities", s.handleCreateTestIdentity)))
	s.mux.HandleFunc("GET /api/v1/test-identities", s.testIdentitiesGate(s.guarded("GET /api/v1/test-identities", s.handleListTestIdentities)))
	s.mux.HandleFunc("POST /api/v1/test-identities/{id}/token", s.testIdentitiesGate(s.guarded("POST /api/v1/test-identities/{id}/token", s.handleIssueTestIdentityToken)))
	s.mux.HandleFunc("POST /api/v1/test-identities/{id}/web-login-code", s.testIdentitiesGate(s.guarded("POST /api/v1/test-identities/{id}/web-login-code", s.handleIssueTestIdentityWebCode)))
	// Admin-kind test identities (admin tier A1). 404 for every caller
	// unless the test admin gate is on; the gate runs before the guard.
	s.mux.HandleFunc("POST /api/v1/test-identities/admin", s.testAdminGate404(s.guarded("POST /api/v1/test-identities/admin", s.handleIssueTestAdminIdentity)))
	s.mux.HandleFunc("POST /api/v1/test-identities/admin/revoke-all", s.testAdminGate404(s.guarded("POST /api/v1/test-identities/admin/revoke-all", s.handleRevokeAllTestAdminIdentities)))
	s.mux.HandleFunc("GET /api/v1/test-identities/admin/{id}/residue", s.testAdminGate404(s.guarded("GET /api/v1/test-identities/admin/{id}/residue", s.handleTestAdminResidue)))
	s.mux.HandleFunc("DELETE /api/v1/test-identities/{id}", s.testIdentitiesGate(s.guarded("DELETE /api/v1/test-identities/{id}", s.handleDeleteTestIdentity)))
	// Issuer-scoped orphan cleanup and the provenance explain endpoint
	// (Phase 3c), behind the same flag.
	s.mux.HandleFunc("POST /api/v1/test-identities/cleanup", s.testIdentitiesGate(s.guarded("POST /api/v1/test-identities/cleanup", s.handleTestIdentityCleanup)))
	s.mux.HandleFunc("GET /api/v1/test-identities/provenance", s.testIdentitiesGate(s.guarded("GET /api/v1/test-identities/provenance", s.handleTestIdentityProvenance)))
	// Workload-bound issuer delegations (phase X2), behind the same flag.
	s.mux.HandleFunc("POST /api/v1/test-identity-delegations", s.testIdentitiesGate(s.guarded("POST /api/v1/test-identity-delegations", s.handleCreateTestIdentityDelegation)))
	s.mux.HandleFunc("GET /api/v1/test-identity-delegations", s.testIdentitiesGate(s.guarded("GET /api/v1/test-identity-delegations", s.handleListTestIdentityDelegations)))
	s.mux.HandleFunc("DELETE /api/v1/test-identity-delegations/{id}", s.testIdentitiesGate(s.guarded("DELETE /api/v1/test-identity-delegations/{id}", s.handleRevokeTestIdentityDelegation)))

	// Telegram account linking endpoints
	s.mux.HandleFunc("/api/v1/telegram/link", s.guarded("/api/v1/telegram/link", s.handleTelegramLink))
	s.mux.HandleFunc("/api/v1/telegram/link/verify", s.guarded("/api/v1/telegram/link/verify", s.handleTelegramLinkVerify))
	s.mux.HandleFunc("/api/v1/telegram/link/status", s.guarded("/api/v1/telegram/link/status", s.handleTelegramLinkStatus))

	// Discord account linking endpoints
	s.mux.HandleFunc("/api/v1/discord/link", s.guarded("/api/v1/discord/link", s.handleDiscordLink))
	s.mux.HandleFunc("/api/v1/discord/link/verify", s.guarded("/api/v1/discord/link/verify", s.handleDiscordLinkVerify))
	s.mux.HandleFunc("/api/v1/discord/link/status", s.guarded("/api/v1/discord/link/status", s.handleDiscordLinkStatus))

	// Teams account linking endpoints
	s.mux.HandleFunc("/api/v1/teams/link", s.guarded("/api/v1/teams/link", s.handleTeamsLink))
	s.mux.HandleFunc("/api/v1/teams/link/verify", s.guarded("/api/v1/teams/link/verify", s.handleTeamsLinkVerify))
	s.mux.HandleFunc("/api/v1/teams/link/status", s.guarded("/api/v1/teams/link/status", s.handleTeamsLinkStatus))

	// Slack account linking endpoints
	s.mux.HandleFunc("/api/v1/slack/link", s.guarded("/api/v1/slack/link", s.handleSlackLink))
	s.mux.HandleFunc("/api/v1/slack/link/verify", s.guarded("/api/v1/slack/link/verify", s.handleSlackLinkVerify))
	s.mux.HandleFunc("/api/v1/slack/link/status", s.guarded("/api/v1/slack/link/status", s.handleSlackLinkStatus))

	// Unified resource import endpoint (templates + harness-configs, global + project)
	s.mux.HandleFunc("/api/v1/resources/import", s.guarded("/api/v1/resources/import", s.handleResourcesImport))
	s.mux.HandleFunc("/api/v1/resources/discover", s.guarded("/api/v1/resources/discover", s.handleResourcesDiscover))

	// Skill directory discovery (batch-add support for injected skills). Registered
	// as an exact path so it takes precedence over the /api/v1/skills/ subtree
	// handler above.
	s.mux.HandleFunc("/api/v1/skills/discover-directory", s.guarded("/api/v1/skills/discover-directory", s.handleSkillsDiscoverDirectory))

	// GitHub App webhook and setup callback (unauthenticated — uses webhook signature)
	s.mux.HandleFunc("/api/v1/webhooks/github", s.guarded("/api/v1/webhooks/github", s.handleGitHubWebhook))
	s.mux.HandleFunc("/api/v1/webhooks/jira", s.guarded("/api/v1/webhooks/jira", s.requireExperiment(experiments.JiraIntegration, s.handleJiraWebhook)))
	s.mux.HandleFunc("/github-app/setup", s.guarded("/github-app/setup", s.handleGitHubAppSetup))

	// MCP OAuth 2.1 Authorization Server endpoints (gated per-request by hub.mcp_server && hub.mcp_oauth)
	s.mux.HandleFunc("/api/v1/mcp-oauth/protected-resource-metadata", s.guarded("/api/v1/mcp-oauth/protected-resource-metadata", s.handleMCPOAuthPRM))
	s.mux.HandleFunc("/api/v1/mcp-oauth/authorization-server-metadata", s.guarded("/api/v1/mcp-oauth/authorization-server-metadata", s.handleMCPOAuthASMetadata))
	s.mux.HandleFunc("/api/v1/mcp-oauth/token", s.guarded("/api/v1/mcp-oauth/token", s.handleMCPOAuthToken))
	s.mux.HandleFunc("/api/v1/mcp-oauth/register", s.guarded("/api/v1/mcp-oauth/register", s.handleMCPOAuthRegister))
	s.mux.HandleFunc("/api/v1/mcp-oauth/revoke", s.guarded("/api/v1/mcp-oauth/revoke", s.handleMCPOAuthRevoke))
	s.mux.HandleFunc("/oauth/authorize", s.guarded("/oauth/authorize", s.handleMCPOAuthAuthorize))
	s.mux.HandleFunc("/api/v1/oauth/consent/{id}", s.guarded("/api/v1/oauth/consent/{id}", s.handleMCPOAuthConsent))
	s.mux.HandleFunc("/api/v1/users/me/oauth-grants", s.guarded("/api/v1/users/me/oauth-grants", s.handleUserMeOAuthGrants))
	s.mux.HandleFunc("/api/v1/users/me/oauth-grants/{id}", s.guarded("/api/v1/users/me/oauth-grants/{id}", s.handleUserMeOAuthGrantByID))
	s.mux.HandleFunc("/api/v1/mcp/connection-info", s.guarded("/api/v1/mcp/connection-info", func(w http.ResponseWriter, r *http.Request) {
		s.mcpOAuthArea().HandleConnectionInfo(w, r)
	}))

	// Multi-identity profile endpoints (gated by hub.multi_identity experiment).
	s.mux.HandleFunc("/api/v1/users/me/identities", s.guarded("/api/v1/users/me/identities", s.handleUserMeIdentities))
	s.mux.HandleFunc("/api/v1/users/me/identities/link/start", s.guarded("/api/v1/users/me/identities/link/start", s.handleUserMeIdentityLinkStart))
	s.mux.HandleFunc("/api/v1/users/me/identities/{id}/primary", s.guarded("/api/v1/users/me/identities/{id}/primary", s.handleUserMeIdentitySetPrimary))
	s.mux.HandleFunc("/api/v1/users/me/identities/{id}", s.guarded("/api/v1/users/me/identities/{id}", s.handleUserMeIdentityUnlink))
	s.mux.HandleFunc("/api/v1/users/me/merge/start", s.guarded("/api/v1/users/me/merge/start", s.handleUserMeMergeStart))
	s.mux.HandleFunc("/api/v1/users/me/merge/preview", s.guarded("/api/v1/users/me/merge/preview", s.handleUserMeMergePreview))
	s.mux.HandleFunc("/api/v1/users/me/merge/commit", s.guarded("/api/v1/users/me/merge/commit", s.handleUserMeMergeCommit))
	s.mux.HandleFunc("/api/v1/admin/users/{userId}/identities", s.guarded("/api/v1/admin/users/{userId}/identities", s.handleAdminUserIdentities))
	s.mux.HandleFunc("/api/v1/admin/users/{userId}/identities/{id}", s.guarded("/api/v1/admin/users/{userId}/identities/{id}", s.handleAdminUserIdentityUnlink))
	s.mux.HandleFunc("/api/v1/admin/users/merge/preview", s.guarded("/api/v1/admin/users/merge/preview", s.handleAdminUsersMergePreview))
	s.mux.HandleFunc("/api/v1/admin/users/merge/commit", s.guarded("/api/v1/admin/users/merge/commit", s.handleAdminUsersMergeCommit))
	s.mux.HandleFunc("/api/v1/admin/users/merges", s.guarded("/api/v1/admin/users/merges", s.handleAdminUsersMergesList))

	// Generic signed webhook ingress (unauthenticated — scion_v1 HMAC signature,
	// hub.triggers experiment-gated). Checked per request inside handleWebhookIngress
	// rather than with requireExperiment at registration so servers built over a
	// synthetic test registry still boot.
	s.mux.HandleFunc("/api/v1/hooks/{id}", s.guarded("/api/v1/hooks/{id}", s.handleWebhookIngress))

	// Workstation-only system endpoints: declarative guard enforces workstation token.
	s.mux.HandleFunc("/api/v1/system/identity", s.guarded("/api/v1/system/identity", s.handleSystemIdentity))
	s.mux.HandleFunc("/api/v1/system/status", s.guarded("/api/v1/system/status", s.handleSystemStatus))
	s.mux.HandleFunc("/api/v1/system/check", s.guarded("/api/v1/system/check", s.handleSystemCheck))
	s.mux.HandleFunc("/api/v1/system/runtime", s.guarded("/api/v1/system/runtime", s.handleSystemRuntime))
	s.mux.HandleFunc("/api/v1/system/init", s.guarded("/api/v1/system/init", s.handleSystemInit))
	s.mux.HandleFunc("/api/v1/system/images/pull", s.guarded("/api/v1/system/images/pull", s.handleSystemImagesPull))
	s.mux.HandleFunc("/api/v1/system/images/build", s.guarded("/api/v1/system/images/build", s.handleSystemImagesBuild))
	s.mux.HandleFunc("/api/v1/system/apple-dns", s.guarded("/api/v1/system/apple-dns", s.handleAppleDNS))
	s.mux.HandleFunc("/api/v1/system/registry", s.guarded("/api/v1/system/registry", s.handleSystemRegistry))
	s.mux.HandleFunc("/api/v1/system/workstation-settings", s.guarded("/api/v1/system/workstation-settings", s.handleWorkstationSettings))
	s.mux.HandleFunc("/api/v1/system/welcome/preview", s.guarded("/api/v1/system/welcome/preview", s.requireExperiment(experiments.WelcomeProject, s.handleWelcomePreview)))
	s.mux.HandleFunc("/api/v1/system/welcome/install", s.guarded("/api/v1/system/welcome/install", s.requireExperiment(experiments.WelcomeProject, s.handleWelcomeInstall)))
	s.mux.HandleFunc("/api/v1/system/welcome/skip", s.guarded("/api/v1/system/welcome/skip", s.requireExperiment(experiments.WelcomeProject, s.handleWelcomeSkip)))

	// OIDC Identity Provider endpoints (unauthenticated — public metadata)
	if s.oidcKeyManager != nil {
		oidc := s.oidcArea()
		s.mux.HandleFunc("GET /.well-known/openid-configuration", s.guarded("GET /.well-known/openid-configuration", oidc.HandleOIDCDiscovery))
		s.mux.HandleFunc("GET /.well-known/jwks.json", s.guarded("GET /.well-known/jwks.json", oidc.HandleJWKS))
		s.mux.HandleFunc("POST /api/v1/agent/identity-token", s.guarded("POST /api/v1/agent/identity-token", oidc.HandleAgentIdentityToken))
	}

	// Workstation-only filesystem endpoints: declarative guard enforces workstation token.
	s.mux.HandleFunc("/api/v1/system/fs/list", s.guarded("/api/v1/system/fs/list", s.handleFSList))
	s.mux.HandleFunc("/api/v1/system/fs/mkdir", s.guarded("/api/v1/system/fs/mkdir", s.handleFSMkdir))
	s.mux.HandleFunc("/api/v1/system/fs/validate-path", s.guarded("/api/v1/system/fs/validate-path", s.handleFSValidatePath))
}

// applyMiddleware wraps the handler with middleware.
func (s *Server) applyMiddleware(h http.Handler) http.Handler {
	// Apply middleware in reverse order (last applied runs first)

	// Per-request memoization for caller agent GitHub token preference so
	// agent-list and multi-target handlers perform at most one store lookup.
	next := h
	h = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(w, r.WithContext(withCallerGitHubTokenPrefCache(r.Context())))
	})

	// Innermost: the per-request performance trace, only when
	// server.hub.perf_trace is on (perftrace_middleware.go).
	if s.config.PerfTrace {
		h = s.perfTraceMiddleware(h)
	}

	h = s.recoveryMiddleware(h)

	// Refuse new work once shutdown has begun (ptone/scion#5054). Inside
	// the broker auth below, so requests from a Runtime Broker (which
	// reports to the hub while it shuts down) are let through.
	h = s.shutdownMark.refuseDuringShutdown(h, isBrokerRequest)

	// Enforce Hub-wide and per-project HTTP API rate limits on /api/v1/*
	// (ptone/scion#302, ptone/scion#13348). Sits after auth and broker auth
	// so unauthenticated requests are already rejected and broker/agent/user
	// identities are available for attribution and exemptions.
	if s.apiRateLimiter != nil {
		h = apiratelimit.Middleware(s.apiRateLimiter, apiratelimit.MiddlewareOptions{
			IsEnabled: func() bool {
				return s.experimentEnabled(experiments.APIRateLimits)
			},
			GetIdentity: func(ctx context.Context) Identity {
				return GetIdentityFromContext(ctx)
			},
			IsBroker: func(ctx context.Context) bool {
				return GetBrokerIdentityFromContext(ctx) != nil
			},
			IsPlatformAdmin:  isAPIRateLimitPlatformAdmin,
			ResolveProjectID: resolveProjectID,
			PathForLog:       logging.RequestPath,
		})(h)
	}

	// Apply broker auth middleware (checks X-Scion-Broker-ID header for HMAC auth)
	// This runs after unified auth but before the handler, allowing hosts to authenticate
	if s.brokerAuthService != nil {
		if s.auditLogger != nil {
			h = AuditableBrokerAuthMiddleware(s.brokerAuthService, s.auditLogger, s.clientIP)(h)
		} else {
			h = BrokerAuthMiddleware(s.brokerAuthService)(h)
		}
	}

	// Attach X-Scion-Hub-Version (and X-Scion-CLI-Hosting when active) on
	// authenticated /api/* responses (after auth so identity is available).
	h = cliReleaseVersionHeadersMiddleware(s)(h)

	// Record user last-seen activity (after auth, so identity is available).
	if s.userActivity != nil {
		h = userActivityMiddleware(s.userActivity)(h)
	}

	// Apply admin mode middleware (after auth, so identity is available).
	// Always applied — checks runtime MaintenanceState on each request.
	h = adminModeMiddleware(s.maintenance)(h)

	// Grant shaping (ptone/scion#4240, admin tier A3): records the
	// request's grant actor and, for a test identity with an admin role,
	// the shaping the store applies to every grant it writes.
	h = s.grantShapingMiddleware(h)

	// Test admin audit (ptone/scion#4240): runs right after authentication,
	// so every request an admin-kind test identity makes is written to the
	// test admin audit sink before anything else handles it.
	h = s.testAdminRequestAuditMiddleware(h)

	// Apply unified auth middleware
	// This handles all authentication types: agent tokens, user tokens, API keys, dev tokens
	h = UnifiedAuthMiddleware(s.authConfig)(h)

	// Behind an authenticating front proxy (AuthMode == "proxy"), check
	// state-changing /api/v1 requests before authentication (see
	// proxyModeWriteGuard). No-op in other auth modes.
	h = s.proxyModeWriteGuard(h)

	// The audit operation context (remaining-audit P4-1) sits directly
	// inside the request logger, which mints the request ID it adopts, and
	// outside every auth middleware, so broker auth audit events carry it.
	// See auditOperationMiddleware for the re-entry and no-ID rules.
	h = auditOperationMiddleware(h)

	// The request logger wraps UnifiedAuthMiddleware, so it is the request
	// logger's own next.ServeHTTP call that invokes auth: every request is
	// logged with its final response status, whether auth allows it through
	// or rejects it outright. auth_type and principal/credential attributes
	// come from logging.SetRequestAuth on the shared *RequestMeta this
	// middleware installs (see RequestLogMiddleware), reachable from every
	// context derived from it.
	if s.requestLogger != nil {
		h = logging.RequestLogMiddleware(s.requestLogger, "hub", logging.HubPathPatterns(), s.config.SlowRequestThreshold)(h)
	} else {
		h = s.loggingMiddleware(h)
	}

	if s.config.CORSEnabled {
		h = s.corsMiddleware(h)
	}

	// Apply the sandbox page policy to every response on agent-port proxy
	// routes before CORS, auth or routing runs, so every hub-generated
	// response carries it even on a hub-only listener (ptone/scion#5944).
	h = agentPortPolicyMiddleware(h)

	// OTel HTTP tracing (outermost - wraps all middleware for full request lifecycle)
	// Requests whose path carries a bearer credential (artifact share-link
	// tokens, artifact view capabilities) are not traced, so the path
	// never reaches a span attribute.
	h = otelhttp.NewHandler(h, "hub", otelhttp.WithFilter(traceableRequest))

	// Outermost of all: the shared host-role guard (ptone/scion#7107 phase A,
	// ptone/scion#11037). On a request whose Host matches a configured non-IAP
	// role (content host, public ingress), it serves only that role's closed
	// route table and removes credential headers before any other middleware,
	// authentication included, sees the request. It must stay the last wrap here.
	h = s.HostRoleGuard(h)

	return h
}

// traceableRequest reports whether r may be traced: not when its path may
// carry a bearer credential (logging.IsCredentialURL, the predicate the
// request logs redact with, which checks the decoded and the escaped
// path).
func traceableRequest(r *http.Request) bool {
	return !logging.IsCredentialURL(r.URL)
}

// corsMiddleware adds CORS headers.
func (s *Server) corsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The page view route answers its own preflights and sets its own
		// CORS headers (handlePortView).
		if strings.HasPrefix(r.URL.Path, portview.Route) {
			next.ServeHTTP(w, r)
			return
		}
		origin := r.Header.Get("Origin")
		if origin == "" {
			next.ServeHTTP(w, r)
			return
		}

		// Check if origin is allowed
		allowed := false
		for _, o := range s.config.CORSAllowedOrigins {
			if o == "*" || o == origin {
				allowed = true
				break
			}
		}

		if allowed {
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Set("Access-Control-Allow-Methods", strings.Join(s.config.CORSAllowedMethods, ", "))
			w.Header().Set("Access-Control-Allow-Headers", strings.Join(s.config.CORSAllowedHeaders, ", "))
			w.Header().Set("Access-Control-Max-Age", fmt.Sprintf("%d", s.config.CORSMaxAge))
		}

		// Handle preflight
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}

		next.ServeHTTP(w, r)
	})
}

// requireWorkstation returns middleware that gates endpoints behind workstation mode.
// Returns 404 when the server is not running in workstation mode.
func (s *Server) requireWorkstation(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.workstation {
			http.NotFound(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// assertLoopback checks that the request originates from a loopback address.
func assertLoopback(r *http.Request) error {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("non-loopback request from %s", r.RemoteAddr)
	}
	return nil
}

// loggingMiddleware logs requests.
func (s *Server) loggingMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		wrapped := &responseWriter{ResponseWriter: w, statusCode: http.StatusOK}

		// Extract contextual metadata for logging.
		traceID := logging.ExtractTraceIDFromHeaders(r)

		attrs := []slog.Attr{
			slog.String("method", r.Method),
			slog.String("path", logging.RequestPath(r)),
			slog.String("remote_addr", r.RemoteAddr),
		}
		if traceID != "" {
			attrs = append(attrs, slog.String(logging.AttrTraceID, traceID))
		}

		if s.config.Debug {
			slog.Debug("Incoming request",
				slog.String("method", r.Method),
				slog.String("path", logging.RequestPath(r)),
				slog.String("remote_addr", r.RemoteAddr),
				slog.String("query", logging.RedactQuery(r.URL.RawQuery)),
			)
		}

		aborted := logging.ServeCatchingAbort(next, wrapped, r)

		duration := time.Since(start)
		level := slog.LevelInfo
		if wrapped.statusCode >= 500 {
			level = slog.LevelError
		} else if wrapped.statusCode >= 400 {
			level = slog.LevelWarn
		}

		// Log slow requests, exempting streaming responses.
		contentType := strings.ToLower(wrapped.Header().Get("Content-Type"))
		isStreaming := strings.HasPrefix(contentType, "text/event-stream")
		isUpgrade := r.Header.Get("Upgrade") != ""
		slowThreshold := s.config.SlowRequestThreshold
		if slowThreshold <= 0 {
			slowThreshold = logging.DefaultSlowRequestThreshold
		}
		if !isStreaming && !isUpgrade && duration > slowThreshold {
			slog.Info("Slow request",
				slog.String("method", r.Method),
				slog.String("path", logging.RequestPath(r)),
				slog.Duration("elapsed", duration),
				slog.Int("status", wrapped.statusCode),
			)
		}

		attrs = append(attrs,
			slog.Int("status", wrapped.statusCode),
			slog.Duration("duration", duration),
		)
		if aborted {
			attrs = append(attrs, slog.Bool(logging.AttrAborted, true))
		}
		slog.LogAttrs(r.Context(), level, "Request completed", attrs...)
		if aborted {
			panic(http.ErrAbortHandler)
		}
	})
}

// recoveryMiddleware recovers from panics. http.ErrAbortHandler is passed
// on, not recovered: it is how a handler (the port proxy, mid-stream)
// tells net/http to cut the connection instead of completing a response
// whose headers are already out, and writing an error body after them
// would end the stream as if it had completed.
func (s *Server) recoveryMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if err := recover(); err != nil {
				if err == http.ErrAbortHandler { //nolint:errorlint // net/http compares the sentinel by identity
					panic(err)
				}
				slog.Error("Panic recovered",
					slog.String("panic_type", fmt.Sprintf("%T", err)),
					slog.String("path", logging.RequestPath(r)),
				)
				InternalError(w)
			}
		}()
		next.ServeHTTP(w, r)
	})
}

// responseWriter wraps http.ResponseWriter to capture status code.
// It implements http.Hijacker to support WebSocket upgrades.
type responseWriter struct {
	http.ResponseWriter
	statusCode int
}

func (rw *responseWriter) WriteHeader(code int) {
	rw.statusCode = code
	rw.ResponseWriter.WriteHeader(code)
}

// Hijack implements http.Hijacker for WebSocket support.
func (rw *responseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if hj, ok := rw.ResponseWriter.(http.Hijacker); ok {
		return hj.Hijack()
	}
	return nil, nil, fmt.Errorf("hijack not supported")
}

// Flush implements http.Flusher for streaming support.
func (rw *responseWriter) Flush() {
	if f, ok := rw.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Unwrap lets http.NewResponseController reach the underlying
// ResponseWriter's own optional interfaces (e.g. SetWriteDeadline), through
// this wrapper rather than stopping at it.
func (rw *responseWriter) Unwrap() http.ResponseWriter {
	return rw.ResponseWriter
}

// logOAuthProviders logs which OAuth providers are configured for a client type.
func logOAuthProviders(clientType string, cfg OAuthClientConfig) {
	googleConfigured := cfg.Google.ClientID != "" && cfg.Google.ClientSecret != ""
	githubConfigured := cfg.GitHub.ClientID != "" && cfg.GitHub.ClientSecret != ""

	if googleConfigured || githubConfigured {
		var providers []string
		if googleConfigured {
			providers = append(providers, "Google")
		}
		if githubConfigured {
			providers = append(providers, "GitHub")
		}
		slog.Info("OAuth providers configured", "client", clientType, "providers", providers)
	} else {
		slog.Info("No OAuth providers configured", "client", clientType)
	}
}

// Helper functions

// extractID extracts the ID from a URL path like "/api/v1/agents/{id}".
func extractID(r *http.Request, prefix string) string {
	path := strings.TrimPrefix(r.URL.Path, prefix)
	path = strings.TrimPrefix(path, "/")
	// Remove any trailing path segments
	if idx := strings.Index(path, "/"); idx != -1 {
		path = path[:idx]
	}
	return path
}

// extractAction extracts the action from a URL path like "/api/v1/agents/{id}/start".
func extractAction(r *http.Request, prefix string) (id, action string) {
	path := strings.TrimPrefix(r.URL.Path, prefix)
	path = strings.TrimPrefix(path, "/")
	parts := strings.SplitN(path, "/", 2)
	if len(parts) == 0 {
		return "", ""
	}
	id = parts[0]
	if len(parts) > 1 {
		action = parts[1]
	}
	return
}

// handleRuntimeBrokerConnect handles WebSocket upgrade for Runtime Broker control channel.
func (s *Server) handleRuntimeBrokerConnect(w http.ResponseWriter, r *http.Request) {
	// Verify this is a WebSocket upgrade request
	if !isWebSocketUpgrade(r) {
		writeError(w, 400, ErrCodeInvalidRequest, "WebSocket upgrade required", nil)
		return
	}
	// Transport policy: the control channel carries agent secrets.
	if !s.requireConfidentialArrival(w, r) {
		return
	}

	// One broker authentication step, shared with the conduit endpoint
	// (conduit_broker_admit.go).
	brokerID, ok := s.authenticateBrokerUpgrade(w, r)
	if !ok {
		return
	}
	sessionID, err := s.controlChannel.HandleUpgrade(w, r, brokerID)
	if errors.Is(err, errControlChannelClosed) {
		// The hub is shutting down; the broker reconnects to a live
		// instance (ptone/scion#4869).
		slog.Info("Refused broker control channel: hub is shutting down", "brokerID", brokerID)
		return
	}
	if err != nil {
		slog.Error("Upgrade failed for broker", "brokerID", brokerID, "error", err)
		// Error already written by upgrader
		return
	}
	s.markBrokerOnline(brokerID, sessionID)
}

// stampProvidersOnline sets status=online on every project-provider row linked
// to brokerID and returns only the providers it actually stamped online, so
// its only caller, markBrokerOnline, doesn't have to query the project list
// twice for event publishing and doesn't announce a project as online when
// its row was never updated. A failed UpdateProviderStatus for one provider
// is logged and excluded from the result — a partial stamp is still strictly
// better than none, but the caller must not treat an excluded provider as
// online.
func (s *Server) stampProvidersOnline(ctx context.Context, brokerID string) ([]store.ProjectProvider, error) {
	providers, err := s.store.GetBrokerProjects(ctx, brokerID)
	if err != nil {
		return nil, err
	}
	online := make([]store.ProjectProvider, 0, len(providers))
	for _, provider := range providers {
		if err := s.store.UpdateProviderStatus(ctx, provider.ProjectID, brokerID, store.BrokerStatusOnline); err != nil {
			slog.Error("Failed to update provider status", "brokerID", brokerID, "project_id", provider.ProjectID, "error", err)
			continue
		}
		online = append(online, provider)
	}
	return online, nil
}

// markBrokerOnline updates broker and provider statuses to online after a successful WebSocket connection.
// It claims broker affinity for this hub instance + the connection's sessionID,
// which also bumps status->online and refreshes the heartbeat in one CAS write.
//
// It runs as tracked broker work (brokerWorkTracker): shutdown waits for it
// before the store closes, and once shutdown has started it does nothing,
// because the control channel it would mark online is being torn down
// (ptone/scion#4869).
func (s *Server) markBrokerOnline(brokerID, sessionID string) {
	ctx, done, ok := s.brokerWork.begin()
	if !ok {
		slog.Info("Hub is shutting down; not marking broker online", "brokerID", brokerID, "sessionID", sessionID)
		return
	}
	defer done()
	slog.Info("Broker connected, marking online", "brokerID", brokerID, "sessionID", sessionID, "instanceID", s.instanceID)

	if err := s.store.ClaimRuntimeBrokerConnection(ctx, brokerID, s.instanceID, sessionID); err != nil {
		slog.Error("Failed to claim broker connection", "brokerID", brokerID, "error", err)
	}

	providers, err := s.stampProvidersOnline(ctx, brokerID)
	if err != nil {
		slog.Error("Failed to get broker projects for status update", "brokerID", brokerID, "error", err)
		return
	}

	// Publish broker connected event
	projectIDs := make([]string, len(providers))
	for i, p := range providers {
		projectIDs[i] = p.ProjectID
	}
	broker, err := s.store.GetRuntimeBroker(ctx, brokerID)
	var brokerName string
	if err == nil {
		brokerName = broker.Name
	}
	s.events.PublishBrokerConnected(ctx, brokerID, brokerName, projectIDs)

	// Durability backstop (design §5.3): the moment this node owns the socket,
	// drain any durable dispatch intent that accumulated while the broker was
	// offline or owned elsewhere. Async so it never blocks the connect path;
	// idempotent + CAS-gated so concurrent drains execute each item once.
	// Tracked, so shutdown joins it; skipped once shutdown has started (the
	// rows are durable and drain on the next connect).
	s.brokerWork.goTracked(func(ctx context.Context) {
		s.reconcileBroker(ctx, brokerID)
	})

	// Notification redeliver (ptone/scion#495): drain undispatched agent
	// notifications for agents on this broker. Async + CAS-gated, same
	// pattern as reconcileBroker above.
	if s.notificationDispatcher != nil {
		s.brokerWork.goTracked(func(ctx context.Context) {
			s.drainUndispatchedNotifications(ctx, brokerID)
		})
	}
}

// handleBrokerDisconnect runs when a broker's control-channel WebSocket drops.
// It is the OnDisconnect callback wired to srv.controlChannel in New; factored
// out to a method (rather than left as an inline closure) so tests can drive
// it directly against a lightly-constructed *Server.
//
// ReleaseAndMarkBrokerOffline atomically clears affinity AND stamps
// status=offline in a single CAS write — if a concurrent reconnect has
// already claimed the broker with a new session, the compare fails and the
// callback is a no-op. This eliminates the TOCTOU race where a separate
// ReleaseRuntimeBrokerConnection + UpdateRuntimeBrokerHeartbeat allowed
// the offline stamp to clobber a concurrent markBrokerOnline (issue #131).
func (s *Server) handleBrokerDisconnect(ctx context.Context, brokerID, sessionID string) {
	cleared, err := s.store.ReleaseAndMarkBrokerOffline(ctx, brokerID, s.instanceID, sessionID)
	if err != nil {
		slog.Error("Failed to release broker affinity on disconnect", "brokerID", brokerID, "sessionID", sessionID, "error", err)
		return
	}
	if !cleared {
		slog.Info("broker reconnected elsewhere; skipping offline stamp", "brokerID", brokerID, "staleSession", sessionID)
		return
	}

	slog.Info("Broker disconnected, marking offline", "brokerID", brokerID, "sessionID", sessionID)

	// Guard: re-read the broker before updating provider statuses. A
	// concurrent markBrokerOnline may have already re-claimed the broker
	// between our atomic release+offline and now. If so, skip provider
	// updates to avoid clobbering the new session's online providers.
	broker, rerr := s.store.GetRuntimeBroker(ctx, brokerID)
	if rerr == nil && broker.ConnectedSessionID != nil && *broker.ConnectedSessionID != "" {
		slog.Info("broker re-claimed by new session after release; skipping provider offline stamp",
			"brokerID", brokerID, "staleSession", sessionID, "newSession", *broker.ConnectedSessionID)
		return
	}

	// Update all project provider records for this broker
	providers, err := s.store.GetBrokerProjects(ctx, brokerID)
	if err != nil {
		slog.Error("Failed to get broker projects for status update", "brokerID", brokerID, "error", err)
		return
	}
	for _, provider := range providers {
		if err := s.store.UpdateProviderStatus(ctx, provider.ProjectID, brokerID, store.BrokerStatusOffline); err != nil {
			slog.Error("Failed to update provider status", "brokerID", brokerID, "project_id", provider.ProjectID, "error", err)
		}
	}

	// Publish broker disconnected event
	projectIDs := make([]string, len(providers))
	for i, p := range providers {
		projectIDs[i] = p.ProjectID
	}
	s.events.PublishBrokerDisconnected(ctx, brokerID, projectIDs)
}

// brokerProviderSelfHealHandler returns a recurring handler that re-stamps a
// broker's project-provider rows online for every broker this hub instance
// currently holds a live control-channel connection to.
//
// issue #2090: the affinity-owning instance's disconnect callback
// (handleBrokerDisconnect) stamps every project-provider row for that
// broker_id offline. When the same broker_id is served by more than one
// instance or session — e.g. a co-located broker embedded in every replica of
// a multi-instance Hub deployment — the survivors never reconnect, so nothing
// else ever restores those rows: agent-create stays blocked with "Default
// runtime broker is unavailable" until an instance reconnects or restarts.
//
// This closes the gap from the side that can actually observe it: a live
// local socket is per-process, in-memory state, so the check must run on
// every instance rather than as a cluster-wide singleton (contrast
// brokerHeartbeatTimeoutHandler/brokerAffinityReapHandler in reaper.go, which
// are registered with RegisterRecurringSingleton because they only need one
// replica to run them).
//
// It deliberately never touches broker affinity (connected_hub_id /
// connected_session_id): reclaiming affinity from every live instance on
// every tick would fight over routing ownership between replicas that do not
// share underlying agent/container state. That reclaim isn't needed for
// correctness either — broker_routing.go's route() already prefers this
// instance's own live local socket (routeLocal) over the affinity hint, so
// dispatch to a connected instance keeps working without an affinity change.
// Restamping only the provider rows is enough to unblock agent-create, and is
// safe against a genuine broker loss: it is driven by a live local socket,
// not a cached flag, so a broker that is actually gone stops appearing in
// ListConnectedBrokers() and this handler stops touching it. From there,
// handleBrokerDisconnect is the only place that stamps this broker's
// project-provider rows offline — the heartbeat-timeout reaper
// (brokerHeartbeatTimeoutHandler → MarkStaleBrokersOffline) only ever sets
// runtime_brokers.status, never provider rows. The broker row itself is
// stamped offline by handleBrokerDisconnect's CAS (or, as a backstop, by the
// heartbeat-timeout reaper), and getAvailableBrokersForProject requires both
// rows online, so an actually-dead broker stays out of broker selection even
// while its provider rows lag behind it.
func (s *Server) brokerProviderSelfHealHandler() func(ctx context.Context) {
	return func(ctx context.Context) {
		ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		s.selfHealBrokerProviders(ctx, s.controlChannel.ListConnectedBrokers())
	}
}

// selfHealBrokerProviders re-stamps provider rows online for every broker ID
// in snapshot that this instance still holds a live local control-channel
// connection to. snapshot is normally ListConnectedBrokers() taken by the
// caller; it is accepted as a parameter (rather than read here) so tests can
// drive the loop with a snapshot that is already stale with respect to
// s.controlChannel.connections.
//
// Every row this heals from offline to online is announced with the same
// PublishBrokerConnected event markBrokerOnline publishes on a fresh
// connect, one call per broker with exactly the project IDs healed for that
// broker — mirroring handleBrokerDisconnect's PublishBrokerDisconnected on
// the way down, so the event stream stays an accurate record of provider
// status for any consumer of project.<id>.broker.status (the in-tree web
// client does not act on this subject today; see web/src/client/state.ts).
// Nothing is published for a broker where no row changed. A duplicate
// PublishBrokerConnected from two instances healing the same row on the same
// tick is harmless: both carry an identical, stateless status="online"
// payload for the same project ID, so any consumer that treats the event as
// a state fact rather than a counted transition sees no difference from a
// single publish.
func (s *Server) selfHealBrokerProviders(ctx context.Context, snapshot []string) {
	for _, brokerID := range snapshot {
		// snapshot may be stale; re-check right before stamping to narrow the
		// window against a genuine disconnect that removed this brokerID from
		// the connections map in between. This does not close the window
		// (removeConnection can still fire after this check and before the
		// UPDATE below) — the broker-status gate in getAvailableBrokersForProject
		// is the backstop that keeps an actually-dead broker out of agent-create
		// regardless.
		if !s.controlChannel.IsConnected(brokerID) {
			continue
		}

		providers, err := s.store.GetBrokerProjects(ctx, brokerID)
		if err != nil {
			slog.Error("Scheduler: broker provider self-heal failed to list projects", "brokerID", brokerID, "error", err)
			continue
		}
		var healedProjectIDs []string
		for _, provider := range providers {
			// Skip rows already online. Unlike stampProvidersOnline (used by
			// markBrokerOnline on connect, which must keep refreshing
			// last_seen every time), this handler runs every tick on every
			// instance holding a live socket, so re-stamping an
			// already-online row on every tick is pure write load with no
			// effect on status.
			if provider.Status == store.BrokerStatusOnline {
				continue
			}
			if err := s.store.UpdateProviderStatus(ctx, provider.ProjectID, brokerID, store.BrokerStatusOnline); err != nil {
				slog.Error("Failed to update provider status", "brokerID", brokerID, "project_id", provider.ProjectID, "error", err)
				continue
			}
			healedProjectIDs = append(healedProjectIDs, provider.ProjectID)
		}
		if len(healedProjectIDs) == 0 {
			continue
		}
		broker, err := s.store.GetRuntimeBroker(ctx, brokerID)
		var brokerName string
		if err == nil {
			brokerName = broker.Name
		}
		// Only reached when at least one row actually healed; a no-op broker
		// hits the continue above without logging, keeping Info quiet.
		slog.Info("Scheduler: broker provider self-heal restamped providers online", "brokerID", brokerID, "brokerName", brokerName, "count", len(healedProjectIDs))
		s.events.PublishBrokerConnected(ctx, brokerID, brokerName, healedProjectIDs)
	}
}

// isWebSocketUpgrade checks if the request is a WebSocket upgrade request.
func isWebSocketUpgrade(r *http.Request) bool {
	return strings.ToLower(r.Header.Get("Upgrade")) == "websocket" &&
		strings.Contains(strings.ToLower(r.Header.Get("Connection")), "upgrade")
}

// githubResolutionCacheEvictionHandler returns a recurring handler function
// that purges GitHub skill resolution cache entries once they are too old to
// ever be served stale again (see GitHubResolutionStore.PurgeExpired and
// staleCutoff) — not merely once their own TTL has passed, so a branch-ref
// row survives long enough for resolveGitHubSkill's stale-serve path to still
// use it. This prevents the cache table from growing unbounded and keeps
// queries fast.
func (s *Server) githubResolutionCacheEvictionHandler() func(ctx context.Context) {
	return func(ctx context.Context) {
		ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()

		if s.ghResolutionStore == nil {
			return
		}

		if err := s.ghResolutionStore.PurgeExpired(ctx); err != nil {
			slog.Error("Scheduler: github resolution cache eviction failed", "error", err)
		}
	}
}

// nonceCacheEvictionHandler returns a recurring handler function that purges
// expired HMAC nonce cache entries from the database. This prevents the nonce
// table from growing unbounded and reclaims storage for nonces whose TTL has
// passed.
func (s *Server) nonceCacheEvictionHandler() func(ctx context.Context) {
	return func(ctx context.Context) {
		ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()

		if s.nonceCacheStore == nil {
			return
		}

		purged, err := s.nonceCacheStore.PurgeExpired(ctx)
		if err != nil {
			slog.Error("Scheduler: nonce cache eviction failed", "error", err)
			return
		}
		if purged > 0 {
			slog.Info("Scheduler: nonce cache eviction completed", "purged", purged)
		}
	}
}

// brokerJoinTokenCleanupHandler returns a recurring handler, run hourly,
// that removes expired broker join tokens. Without it they would stay in
// the table until someone tried to use them or the broker was deleted.
func (s *Server) brokerJoinTokenCleanupHandler() func(ctx context.Context) {
	return func(ctx context.Context) {
		ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()

		removed, err := s.store.CleanExpiredJoinTokens(ctx)
		if err != nil {
			slog.Error("Scheduler: broker join token cleanup failed", "error", err)
			return
		}
		slog.Debug("Scheduler: broker join token cleanup completed", "removed", removed)
	}
}

// chatLinkCodeEvictionHandler returns a recurring handler function that
// purges expired chat link code entries. This prevents the chat_link_codes
// table from growing unbounded.
func (s *Server) chatLinkCodeEvictionHandler() func(ctx context.Context) {
	return func(ctx context.Context) {
		ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()

		if s.chatLinkStore == nil {
			return
		}

		if err := s.chatLinkStore.PurgeExpired(ctx); err != nil {
			slog.Error("Scheduler: chat link code eviction failed", "error", err)
		}
	}
}

// seedGitHubResolutionCacheSettings seeds the github_resolution_cache section
// in hub_settings with default TTL values. This runs on every startup so operators
// can see and adjust the cache behavior via the settings UI.
// Idempotent: calling more than once produces the same result.
func (s *Server) seedGitHubResolutionCacheSettings(ctx context.Context) error {
	settingValue := map[string]interface{}{
		"branch_ref_ttl_minutes": 30,
		"sha_ref_ttl_hours":      24,
		"enabled":                true,
	}

	value, err := json.Marshal(settingValue)
	if err != nil {
		return fmt.Errorf("seedGitHubResolutionCacheSettings: marshal: %w", err)
	}

	// Check if the setting already exists to avoid spurious revision bumps
	_, getErr := s.store.GetHubSetting(ctx, "github_resolution_cache")
	if getErr == nil {
		// Setting exists; skip upsert to avoid revision churn
		slog.Debug("seedGitHubResolutionCacheSettings: setting already exists; skipping")
		return nil
	}
	if !errors.Is(getErr, store.ErrNotFound) {
		return fmt.Errorf("seedGitHubResolutionCacheSettings: read existing setting: %w", getErr)
	}

	// Setting doesn't exist; create it with expectedRevision=-1 (upsert pattern)
	if _, upsertErr := s.store.UpsertHubSetting(ctx, "github_resolution_cache", value, "seed", -1, "seeded"); upsertErr != nil {
		return fmt.Errorf("seedGitHubResolutionCacheSettings: upsert: %w", upsertErr)
	}

	slog.Info("Seeded github_resolution_cache settings into hub_settings")
	return nil
}

// getA2ABridgeExternalURL returns the external URL of the A2A bridge if it is
// registered as a standalone plugin, or "" if not configured. Used to
// conditionally register the Hub-driven sweep scheduler job.
func (s *Server) getA2ABridgeExternalURL() string {
	s.mu.RLock()
	mgr := s.pluginManager
	s.mu.RUnlock()
	if mgr == nil {
		return ""
	}
	cfg := mgr.GetPluginConfig("broker", "a2a-bridge")
	return cfg["external_url"]
}

// a2aBridgeSweepHandler returns a recurring handler that POSTs to the bridge's
// /internal/sweep endpoint with a Hub-minted service JWT. The bridge validates
// the token and runs the sweep (reap stale tasks + purge old events).
func (s *Server) a2aBridgeSweepHandler(externalURL string) func(ctx context.Context) {
	return func(ctx context.Context) {
		if s.userTokenService == nil {
			slog.Warn("a2a-bridge-sweep: user token service not available, skipping")
			return
		}

		// Mint a short-lived JWT with a service claim. The bridge's
		// hubJWTAuthMiddleware pins on role=="service" — without this
		// claim, any valid user token could trigger sweeps.
		// The synthetic identity has no users row, so its session
		// generation is 0. Only the bridge consumes this token.
		token, _, err := s.userTokenService.MintAccessToken(UserTokenSubject{
			UserID:            "hub-scheduler",        // userID — synthetic service identity
			Email:             "hub-scheduler@system", // email
			DisplayName:       "Hub Scheduler",        // displayName
			Role:              "service",              // role — the pinned service claim
			SessionGeneration: 0,                      // sessionGeneration — no users row
			ClientType:        ClientTypeAPI,          // clientType
		})
		if err != nil {
			slog.Error("a2a-bridge-sweep: failed to mint sweep token", "error", err)
			return
		}

		req, err := http.NewRequestWithContext(ctx, "POST", externalURL+"/internal/sweep", nil)
		if err != nil {
			slog.Error("a2a-bridge-sweep: failed to create request", "error", err)
			return
		}
		req.Header.Set("Authorization", "Bearer "+token)

		sweepClient := &http.Client{Timeout: 30 * time.Second}
		resp, err := sweepClient.Do(req)
		if err != nil {
			slog.Error("a2a-bridge-sweep: request failed", "error", err)
			return
		}
		defer func() { _ = resp.Body.Close() }()

		if resp.StatusCode != http.StatusOK {
			slog.Warn("a2a-bridge-sweep: non-200 response",
				"status", resp.StatusCode, "url", externalURL)
		}
	}
}

// sweepOrphanedGroupMemberships deletes group memberships whose user and
// agent are both NULL and logs how many it removed. It runs on every startup
// and is idempotent. A failure is logged at Warn and startup continues: the
// rows are inert apart from role counts, and the next startup retries. The
// count is logged at Info only when rows were removed; the usual no-op run
// logs at Debug.
func sweepOrphanedGroupMemberships(ctx context.Context, s store.Store) {
	n, err := s.DeleteOrphanedGroupMemberships(ctx)
	if err != nil {
		slog.Warn("failed to delete orphaned group memberships", "error", err)
		return
	}
	if n > 0 {
		slog.Info("deleted orphaned group memberships", "count", n)
		return
	}
	slog.Debug("deleted orphaned group memberships", "count", n)
}
