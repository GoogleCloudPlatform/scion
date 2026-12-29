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

// Package hub provides the Scion Hub API server.
package hub

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
)

// BrokerAuthConfig holds broker authentication configuration.
type BrokerAuthConfig struct {
	// Enabled controls whether broker authentication is active.
	Enabled bool
	// MaxClockSkew is the maximum allowed time difference between client and server.
	MaxClockSkew time.Duration
	// EnableNonceCache enables replay attack prevention via nonce caching.
	EnableNonceCache bool
	// NonceCacheTTL is how long nonces are cached (should be > MaxClockSkew).
	NonceCacheTTL time.Duration
	// JoinTokenExpiry is how long join tokens remain valid.
	JoinTokenExpiry time.Duration
	// JoinTokenLength is the length of generated join tokens in bytes.
	JoinTokenLength int
	// SecretKeyLength is the length of generated secret keys in bytes.
	SecretKeyLength int
}

// DefaultBrokerAuthConfig returns the default broker authentication configuration.
func DefaultBrokerAuthConfig() BrokerAuthConfig {
	return BrokerAuthConfig{
		Enabled:          true,
		MaxClockSkew:     5 * time.Minute,
		EnableNonceCache: true, // Enabled by default for replay attack prevention
		NonceCacheTTL:    10 * time.Minute,
		JoinTokenExpiry:  1 * time.Hour,
		JoinTokenLength:  32,
		SecretKeyLength:  32, // 256 bits
	}
}

// OnBehalfOfResolver resolves a user email to a store.User.
// This minimal interface decouples the on-behalf-of logic from the full store.
type OnBehalfOfResolver interface {
	GetUserByEmail(ctx context.Context, email string) (*store.User, error)
}

// BrokerAuthService handles broker registration and HMAC-based authentication.
type BrokerAuthService struct {
	config             BrokerAuthConfig
	store              store.Store
	nonces             *NonceCache      // in-memory fallback (used when DB is unavailable)
	nonceStore         *NonceCacheStore // DB-backed nonce cache (used in multi-instance mode)
	onBehalfOfResolver OnBehalfOfResolver
	// brokerAdmission, when set, is consulted before any HMAC credential is
	// checked. A non-nil error refuses the request. The hub sets it to
	// Server.testAdminBrokerAdmission, which refuses every broker other than
	// the co-located one while the test admin tier is on.
	brokerAdmission func(ctx context.Context, brokerID string) error
	// deferNonce, when set and true for a request, makes
	// ValidateBrokerSignature verify the request without recording its
	// nonce. The hub sets it to Server.conduitIngressDefersBrokerNonce: a
	// conduit dial the ingress forwards to a separate relay, whose Admit
	// records the nonce instead (conduit_ingress_broker_nonce.go).
	deferNonce func(r *http.Request) bool

	credChangeMu        sync.RWMutex
	credChangeNextID    uint64
	credChangeListeners map[uint64]brokerCredentialListener
	credEventBindMu     sync.Mutex
	credEventUnbind     func()
}

// brokerCredentialChangedSubject is the non-project event subject published on
// s.events whenever a broker's credentials change (for example via
// POST /api/v1/brokers/{id}/rotate-secret) so co-located embedded brokers on
// every Hub replica refresh their in-memory HMAC credentials even when
// hub.conduit is disabled.
const brokerCredentialChangedSubject = "broker.credential.changed"

type brokerCredentialListener struct {
	brokerID string
	fn       func()
}

// defersNonce reports whether ValidateBrokerSignature leaves r's nonce to
// the hop that admits it (deferNonce).
func (s *BrokerAuthService) defersNonce(r *http.Request) bool {
	return s != nil && s.deferNonce != nil && s.deferNonce(r)
}

// admitBroker applies brokerAdmission, if any.
func (s *BrokerAuthService) admitBroker(ctx context.Context, brokerID string) error {
	if s == nil || s.brokerAdmission == nil {
		return nil
	}
	return s.brokerAdmission(ctx, brokerID)
}

// NonceCache provides replay attack prevention by caching used nonces.
type NonceCache struct {
	mu     sync.RWMutex
	nonces map[string]time.Time
	ttl    time.Duration
	done   chan struct{}
}

// NewNonceCache creates a new nonce cache.
func NewNonceCache(ttl time.Duration) *NonceCache {
	nc := &NonceCache{
		nonces: make(map[string]time.Time),
		ttl:    ttl,
		done:   make(chan struct{}),
	}
	// Start cleanup goroutine
	go nc.cleanup()
	return nc
}

// Stop shuts down the cleanup goroutine. It is safe to call multiple times.
func (nc *NonceCache) Stop() {
	select {
	case <-nc.done:
		// Already stopped.
	default:
		close(nc.done)
	}
}

// Add adds a nonce to the cache. Returns false if nonce already exists.
func (nc *NonceCache) Add(nonce string) bool {
	nc.mu.Lock()
	defer nc.mu.Unlock()

	if _, exists := nc.nonces[nonce]; exists {
		return false
	}
	nc.nonces[nonce] = time.Now()
	return true
}

// cleanup periodically removes expired nonces.
func (nc *NonceCache) cleanup() {
	ticker := time.NewTicker(nc.ttl / 2)
	defer ticker.Stop()

	for {
		select {
		case <-nc.done:
			return
		case <-ticker.C:
			nc.mu.Lock()
			cutoff := time.Now().Add(-nc.ttl)
			for nonce, addedAt := range nc.nonces {
				if addedAt.Before(cutoff) {
					delete(nc.nonces, nonce)
				}
			}
			nc.mu.Unlock()
		}
	}
}

// NewBrokerAuthService creates a new broker authentication service.
// The store is used both for broker operations and as the default
// OnBehalfOfResolver for delegated requestor identity.
func NewBrokerAuthService(config BrokerAuthConfig, s store.Store) *BrokerAuthService {
	svc := &BrokerAuthService{
		config:             config,
		store:              s,
		onBehalfOfResolver: s, // store.Store satisfies OnBehalfOfResolver
	}
	if config.EnableNonceCache {
		svc.nonces = NewNonceCache(config.NonceCacheTTL)
	}
	return svc
}

// Close releases resources held by the BrokerAuthService, including stopping the
// nonce cache cleanup goroutine and any event-publisher subscription.
func (bas *BrokerAuthService) Close() {
	bas.credEventBindMu.Lock()
	unbind := bas.credEventUnbind
	bas.credEventUnbind = nil
	bas.credEventBindMu.Unlock()
	if unbind != nil {
		unbind()
	}
	if bas.nonces != nil {
		bas.nonces.Stop()
	}
}

// OnBrokerCredentialChanged registers fn to run whenever brokerID's credentials
// change (locally or via a cross-replica event). It returns an unregister func.
func (bas *BrokerAuthService) OnBrokerCredentialChanged(brokerID string, fn func()) func() {
	if bas == nil || brokerID == "" || fn == nil {
		return func() {}
	}
	bas.credChangeMu.Lock()
	if bas.credChangeListeners == nil {
		bas.credChangeListeners = make(map[uint64]brokerCredentialListener)
	}
	bas.credChangeNextID++
	id := bas.credChangeNextID
	bas.credChangeListeners[id] = brokerCredentialListener{brokerID: brokerID, fn: fn}
	bas.credChangeMu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			bas.credChangeMu.Lock()
			delete(bas.credChangeListeners, id)
			bas.credChangeMu.Unlock()
		})
	}
}

// NotifyBrokerCredentialChanged invokes registered credential-change listeners
// matching brokerID (or all listeners when brokerID is empty, e.g. on LISTEN
// reconnect resync).
func (bas *BrokerAuthService) NotifyBrokerCredentialChanged(brokerID string) {
	if bas == nil {
		return
	}
	bas.credChangeMu.RLock()
	var fns []func()
	for _, l := range bas.credChangeListeners {
		if brokerID == "" || l.brokerID == brokerID {
			fns = append(fns, l.fn)
		}
	}
	bas.credChangeMu.RUnlock()
	for _, fn := range fns {
		fn()
	}
}

// BindEventPublisher binds this BrokerAuthService to cross-replica broker
// credential change notifications on ep (releasing any previous binding).
func (bas *BrokerAuthService) BindEventPublisher(ep EventPublisher) {
	if bas == nil {
		return
	}
	bas.credEventBindMu.Lock()
	if bas.credEventUnbind != nil {
		bas.credEventUnbind()
		bas.credEventUnbind = nil
	}
	if ep == nil {
		bas.credEventBindMu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	var removeListen func()
	if ln, ok := ep.(conduitListenNotifier); ok {
		removeListen = ln.AddOnListen(func() {
			bas.NotifyBrokerCredentialChanged("")
		})
	}
	ch, unsubscribe := ep.Subscribe(brokerCredentialChangedSubject, conduitBrokerChangedSubject)
	var once sync.Once
	release := func() {
		once.Do(func() {
			cancel()
			if removeListen != nil {
				removeListen()
			}
			if unsubscribe != nil {
				unsubscribe()
			}
		})
	}
	bas.credEventUnbind = release
	bas.credEventBindMu.Unlock()

	if ch != nil {
		go func() {
			for {
				select {
				case <-ctx.Done():
					return
				case evt, ok := <-ch:
					if !ok {
						return
					}
					if evt.Subject != brokerCredentialChangedSubject && evt.Subject != conduitBrokerChangedSubject {
						continue
					}
					var c conduitBrokerChange
					if err := json.Unmarshal(evt.Data, &c); err != nil {
						bas.NotifyBrokerCredentialChanged("")
						continue
					}
					bas.NotifyBrokerCredentialChanged(c.BrokerID)
				}
			}
		}()
	}
}

// SetNonceCacheStore sets a database-backed nonce cache store. When set, the
// DB store is preferred over the in-memory cache for nonce replay detection.
// This enables replay protection across multiple hub instances.
func (bas *BrokerAuthService) SetNonceCacheStore(store *NonceCacheStore) {
	bas.nonceStore = store
}

// NonceStore returns the database-backed nonce cache store, or nil if not set.
func (bas *BrokerAuthService) NonceStore() *NonceCacheStore {
	return bas.nonceStore
}

// =============================================================================
// Broker Registration
// =============================================================================

// CreateBrokerRegistrationRequest is the request body for POST /api/v1/brokers.
type CreateBrokerRegistrationRequest struct {
	BrokerID     string            `json:"brokerId,omitempty"` // Optional stable broker UUID supplied by the client
	Name         string            `json:"name"`
	AutoProvide  bool              `json:"autoProvide,omitempty"`
	AdminManaged bool              `json:"adminManaged,omitempty"`
	Capabilities []string          `json:"capabilities,omitempty"`
	Labels       map[string]string `json:"labels,omitempty"`

	// GCP host identity — the GCP service account that runs on this broker's
	// host. Set by the operator so the Hub can gate passthrough on actAs.
	GCPHostServiceAccountEmail string `json:"gcpHostServiceAccountEmail,omitempty"`
	GCPHostProjectID           string `json:"gcpHostProjectId,omitempty"`

	// RuntimeTarget is the registration descriptor of a flat (single-target)
	// Runtime Broker (.design/flat-runtime-brokers-contract.md section 6).
	// Nil means a legacy registration.
	RuntimeTarget *api.RuntimeTargetDescriptor `json:"runtimeTarget,omitempty"`

	// JoinTokenTTLSeconds is the lifetime of the issued join token. Zero
	// means BrokerAuthConfig.JoinTokenExpiry; any other value must be within
	// [MinJoinTokenTTLSeconds, MaxJoinTokenTTLSeconds].
	JoinTokenTTLSeconds int `json:"joinTokenTtlSeconds,omitempty"`

	// PreserveSettings, when the request matches an existing broker, leaves
	// that broker's record unchanged (AutoProvide, labels and GCP host
	// fields) and only issues a new join token. For a new broker it creates
	// the record with AutoProvide off and no GCP host fields, whatever the
	// request says; only Labels are applied. It skips only the
	// broker.auto_provide check, because AutoProvide is never stored: the
	// caller must still hold broker.create, and for a matched broker must be
	// its creator or a super-admin presenting an interactive session or dev
	// credential.
	PreserveSettings bool `json:"preserveSettings,omitempty"`

	// Force allows re-registering a broker that is currently online,
	// replacing its credentials (which disconnects the running broker).
	// When false and the matched broker is online, registration is refused
	// with 409 Conflict (broker_online). Not required for PreserveSettings
	// join-token re-mints, which are explicit named operations that do not
	// disconnect the broker until the token is redeemed.
	Force bool `json:"force,omitempty"`
}

// Join token lifetime bounds for CreateBrokerRegistrationRequest.JoinTokenTTLSeconds.
const (
	MinJoinTokenTTLSeconds = 300   // 5 minutes
	MaxJoinTokenTTLSeconds = 86400 // 24 hours
)

// ValidJoinTokenTTLSeconds reports whether ttl is an acceptable
// JoinTokenTTLSeconds value: zero (use the configured default) or within
// [MinJoinTokenTTLSeconds, MaxJoinTokenTTLSeconds].
func ValidJoinTokenTTLSeconds(ttl int) bool {
	return ttl == 0 || (ttl >= MinJoinTokenTTLSeconds && ttl <= MaxJoinTokenTTLSeconds)
}

// CreateBrokerRegistrationResponse is the response for POST /api/v1/brokers.
type CreateBrokerRegistrationResponse struct {
	BrokerID     string    `json:"brokerId"`
	JoinToken    string    `json:"joinToken"` // scion_join_<base64>
	ExpiresAt    time.Time `json:"expiresAt"`
	Reregistered bool      `json:"reregistered,omitempty"`
	// RuntimeTarget echoes the stored descriptor of a flat Runtime Broker
	// row (the activation acknowledgement); nil for a legacy row.
	RuntimeTarget *api.RuntimeTargetDescriptor `json:"runtimeTarget,omitempty"`
	// Reissued is true when an earlier join token for this broker was
	// replaced by this one. The earlier token no longer works.
	Reissued bool `json:"reissued,omitempty"`
	// JoinTokenTTL is the lifetime the token was issued with. It is
	// recorded in the audit log and not sent to the client.
	JoinTokenTTL time.Duration `json:"-"`
	// KeptSettings lists requested values that were not applied because
	// the stored value is kept (see KeptSetting). Empty requested values
	// are never listed.
	KeptSettings []KeptSetting `json:"keptSettings,omitempty"`
	// GCPHostSet is true when this registration filled the GCP host pair
	// of an existing broker. It is recorded in the audit log and not sent
	// to the client.
	GCPHostSet bool `json:"-"`
}

// BrokerJoinRequest is the request body for POST /api/v1/brokers/join.
type BrokerJoinRequest struct {
	BrokerID     string   `json:"brokerId"`
	JoinToken    string   `json:"joinToken"`
	Hostname     string   `json:"hostname"`
	Version      string   `json:"version"`
	HostOS       string   `json:"hostOs,omitempty"`
	Capabilities []string `json:"capabilities,omitempty"`
	// WorkspaceStorage is the broker's workspace storage descriptor. An
	// older broker omits it and the stored descriptor is left unchanged.
	WorkspaceStorage *api.BrokerWorkspaceStorage `json:"workspaceStorage,omitempty"`
	// RuntimeTarget is the Runtime Broker descriptor; it must equal the
	// stored target.
	RuntimeTarget *api.RuntimeTargetDescriptor `json:"runtimeTarget,omitempty"`
}

// BrokerJoinResponse is the response for POST /api/v1/brokers/join.
type BrokerJoinResponse struct {
	SecretKey   string `json:"secretKey"` // Base64-encoded 256-bit key
	HubEndpoint string `json:"hubEndpoint"`
	BrokerID    string `json:"brokerId"`
	// RuntimeTarget echoes the stored descriptor of a flat Runtime Broker
	// row (the activation acknowledgement); nil for a legacy row.
	RuntimeTarget *api.RuntimeTargetDescriptor `json:"runtimeTarget,omitempty"`
}

// JoinTokenPrefix is the prefix for join tokens.
const JoinTokenPrefix = "scion_join_"

// CapabilitiesFromStrings converts a broker-reported registration capability
// name list into a structured store.BrokerCapabilities snapshot.
func CapabilitiesFromStrings(names []string) *store.BrokerCapabilities {
	return capabilitiesFromStrings(names)
}

// capabilitiesFromStrings converts the broker-reported capability name list
// (CreateBrokerRegistrationRequest.Capabilities / BrokerJoinRequest.Capabilities,
// e.g. []string{"sync", "attach", "reprovision"}) into the structured
// store.BrokerCapabilities the hub gates dispatch decisions on. Unrecognized
// names are ignored rather than rejected, so an older hub talking to a newer
// broker (or vice versa) never fails registration over an unknown capability
// string.
func capabilitiesFromStrings(names []string) *store.BrokerCapabilities {
	caps := &store.BrokerCapabilities{}
	for _, name := range names {
		// "reprovisionResetHome:<runtime>" adds one runtime to
		// ReprovisionResetHomeRuntimes (ptone/scion#7757).
		if rt, ok := strings.CutPrefix(strings.TrimSpace(name), "reprovisionResetHome:"); ok {
			if rt != "" && !slices.Contains(caps.ReprovisionResetHomeRuntimes, rt) {
				caps.ReprovisionResetHomeRuntimes = append(caps.ReprovisionResetHomeRuntimes, rt)
			}
			continue
		}
		// "restartingRuntime:<runtime>" adds one runtime to
		// RestartingRuntimes (ptone/scion#7928).
		if rt, ok := strings.CutPrefix(strings.TrimSpace(name), "restartingRuntime:"); ok {
			if rt != "" && !slices.Contains(caps.RestartingRuntimes, rt) {
				caps.RestartingRuntimes = append(caps.RestartingRuntimes, rt)
			}
			continue
		}
		// "scmSkillProvider:<provider>" adds one provider to
		// SCMSkillProviders (ptone/scion#1421).
		if p, ok := strings.CutPrefix(strings.TrimSpace(name), "scmSkillProvider:"); ok {
			if p != "" && !slices.Contains(caps.SCMSkillProviders, p) {
				caps.SCMSkillProviders = append(caps.SCMSkillProviders, p)
			}
			continue
		}
		// "supported_workload:<workload>" adds one workload to
		// SupportedWorkloads (ptone/scion#12795).
		if w, ok := strings.CutPrefix(strings.TrimSpace(name), "supported_workload:"); ok {
			if w != "" && !slices.Contains(caps.SupportedWorkloads, w) {
				caps.SupportedWorkloads = append(caps.SupportedWorkloads, w)
			}
			continue
		}
		// "enabled_workload:<workload>" adds one workload to
		// EnabledWorkloads (ptone/scion#12795).
		if w, ok := strings.CutPrefix(strings.TrimSpace(name), "enabled_workload:"); ok {
			if w != "" && !slices.Contains(caps.EnabledWorkloads, w) {
				caps.EnabledWorkloads = append(caps.EnabledWorkloads, w)
			}
			continue
		}
		switch strings.ToLower(strings.TrimSpace(name)) {
		case "workloads_declared":
			if caps.SupportedWorkloads == nil {
				caps.SupportedWorkloads = []string{}
			}
			if caps.EnabledWorkloads == nil {
				caps.EnabledWorkloads = []string{}
			}
		case "webpty", "web_pty":
			caps.WebPTY = true
		case "sync":
			caps.Sync = true
		case "attach":
			caps.Attach = true
		case "reprovision":
			caps.Reprovision = true
		case "asynclaunch", "async_launch":
			caps.AsyncLaunch = true
		case "asyncstart", "async_start":
			caps.AsyncStart = true
		case "emptyperagentworkspace", "empty_per_agent_workspace":
			caps.EmptyPerAgentWorkspace = true
		case "ephemeralpersistence", "ephemeral_persistence":
			caps.EphemeralPersistence = true
		case "agentmove", "agent_move":
			caps.AgentMove = true
		case "agentmoverecreate", "agent_move_recreate":
			caps.AgentMoveRecreate = true
		case "agentmovebundle", "agent_move_bundle":
			caps.AgentMoveBundle = true
		case "attachmentdelivery", "attachment_delivery":
			caps.AttachmentDelivery = true
		case "homefiles", "home_files":
			caps.HomeFiles = true
		case "githubtokeninstallationonly", "github_token_installation_only":
			caps.GitHubTokenInstallationOnly = true
		case "hubghcredentialref", "hub_gh_credential_ref":
			caps.HubGHCredentialRef = true
		case "appsnapshots", "app_snapshots", "app-snapshots":
			caps.AppSnapshots = true
		case "artifactappreferencev1", "artifact_app_reference_v1":
			caps.ArtifactAppReferenceV1 = true
		case "reprovisionemptyperagent", "reprovision_empty_per_agent":
			caps.ReprovisionEmptyPerAgent = true
		case "changedfields", "changed_fields":
			caps.ChangedFields = true
		case "clearedfields", "cleared_fields":
			caps.ClearedFields = true
		case "unlimitedcountlimits", "unlimited_count_limits":
			caps.UnlimitedCountLimits = true
		case "limitceilings", "limit_ceilings":
			caps.LimitCeilings = true
		case "resourceceiling", "resource_ceiling":
			caps.ResourceCeiling = true
		case "clearedresourcesubfields", "cleared_resource_subfields":
			caps.ClearedResourceSubfields = true
		case "startsinflight", "starts_in_flight":
			caps.StartsInFlight = true
		case "templatetiers", "template_tiers":
			caps.TemplateTiers = true
		case "witargetsv1", "wi_targets_v1":
			caps.WITargetsV1 = true
		case "gitsshkey", "git_ssh_key":
			caps.GitSSHKey = true
		case "capturehold", "capture_hold":
			caps.CaptureHold = true
		case "startenvgather", "start_env_gather":
			caps.StartEnvGather = true
		}
	}
	return caps
}

// FindExistingBroker looks up the broker record, if any, that a registration
// request for the given name and (optional) caller-supplied ID would match.
// It returns (nil, nil) when no existing broker matches, which means the
// request describes a brand-new registration. Callers that need to authorize
// a match before it is acted upon (e.g. the HTTP handler's ownership gate)
// should use this method rather than re-deriving the matching rule, and pin
// the mutation to its result.
//
// A flat registration (target non-nil) is matched by ID only; a flat row is
// never matched by name. A legacy registration (target nil) matches first by
// name among legacy rows only (GetLegacyRuntimeBrokerByName), then by ID.
func (s *BrokerAuthService) FindExistingBroker(ctx context.Context, name, brokerID string, target *api.RuntimeTargetDescriptor) (*store.RuntimeBroker, error) {
	var existingBroker *store.RuntimeBroker
	if target == nil {
		byName, err := s.store.GetLegacyRuntimeBrokerByName(ctx, name)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return nil, fmt.Errorf("failed to check existing broker: %w", err)
		}
		existingBroker = byName
	}

	if existingBroker == nil && brokerID != "" {
		existingByID, err := s.store.GetRuntimeBroker(ctx, brokerID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return nil, fmt.Errorf("failed to check existing broker by ID: %w", err)
		}
		existingBroker = existingByID
	}

	return existingBroker, nil
}

// brokerRegistrationLookupKey marks the context of the existing-broker
// lookup that createBrokerRegistration performs itself, so a store wrapper
// can tell it apart from the caller's authorization-time lookup.
type brokerRegistrationLookupKey struct{}

func withBrokerRegistrationLookup(ctx context.Context) context.Context {
	return context.WithValue(ctx, brokerRegistrationLookupKey{}, true)
}

// isBrokerRegistrationLookup reports whether ctx belongs to the lookup that
// createBrokerRegistration performs before it mutates the broker.
func isBrokerRegistrationLookup(ctx context.Context) bool {
	v, _ := ctx.Value(brokerRegistrationLookupKey{}).(bool)
	return v
}

// ErrBrokerRegistrationAuthorizationStale is returned by
// CreateBrokerRegistrationForAuthorizedMatch and
// CreateBrokerRegistrationForAuthorizedNew when the existing-broker lookup
// performed during the mutation no longer matches what the caller was
// authorized against: the authorization decision and this call must agree
// on whether an existing broker is being reused, and on which one, and a
// re-registration that keeps auto-provide on without the broker.auto_provide
// check requires the re-read broker to still have it on.
var ErrBrokerRegistrationAuthorizationStale = errors.New("broker registration authorization is stale; retry")

// ErrJoinTokenTTLOutOfRange is returned when
// CreateBrokerRegistrationRequest.JoinTokenTTLSeconds is outside the
// accepted range.
var ErrJoinTokenTTLOutOfRange = fmt.Errorf("joinTokenTtlSeconds must be between %d and %d", MinJoinTokenTTLSeconds, MaxJoinTokenTTLSeconds)

// ErrBrokerOnline is returned when a broker re-registration matches an existing
// broker that is currently online and CreateBrokerRegistrationRequest.Force is
// false.
var ErrBrokerOnline = errors.New("matched broker is currently online")

// BrokerOnlineError wraps ErrBrokerOnline with the matched broker's identity
// and status so callers can report which online broker would be replaced.
type BrokerOnlineError struct {
	BrokerID   string
	BrokerName string
	Status     string
}

func (e *BrokerOnlineError) Error() string {
	return fmt.Sprintf("broker %q (ID: %s) is currently online; re-registering will replace its credentials and disconnect it. Pass force=true (CLI: --force) to proceed, or use a different broker name",
		e.BrokerName, e.BrokerID)
}

func (e *BrokerOnlineError) Unwrap() error {
	return ErrBrokerOnline
}

// brokerOnlineHeartbeatWindow matches the stale-broker reaper threshold
// (reaper.go): a broker marked online whose last heartbeat is older than this
// window is treated as stale rather than actively online.
const brokerOnlineHeartbeatWindow = 5 * time.Minute

// isBrokerRecordOnline reports whether a stored broker record indicates the
// broker is currently online based on its affinity/heartbeat freshness and
// stored status.
func isBrokerRecordOnline(b *store.RuntimeBroker, now time.Time) bool {
	if b == nil {
		return false
	}
	if b.ConnectedHubID != nil && *b.ConnectedHubID != "" &&
		!b.LastHeartbeat.IsZero() && now.Sub(b.LastHeartbeat) < defaultAffinityFreshness {
		return true
	}
	if b.Status == store.BrokerStatusOnline {
		return b.LastHeartbeat.IsZero() || now.Sub(b.LastHeartbeat) < brokerOnlineHeartbeatWindow
	}
	return false
}

// CreateBrokerRegistration creates a new broker with a join token.
// Requires admin authentication.
//
// It carries no host service account decision, so a registration through it
// never writes the broker's host service account email. On a new row a
// requested one is refused with ErrHostSAClaimNotAuthorized. On an existing
// row whose pair is unset and not set through the update API
// (registrationFillsGCPHost) it is refused with ErrHostSAClaimStale, after
// the record update; on any other existing row the requested pair is kept
// and reported.
func (s *BrokerAuthService) CreateBrokerRegistration(ctx context.Context, req CreateBrokerRegistrationRequest, createdBy string) (*CreateBrokerRegistrationResponse, error) {
	return s.createBrokerRegistration(ctx, req, createdBy, "", false, true, hostSAClaimVerdict{})
}

// CreateBrokerRegistrationForAuthorizedMatch is CreateBrokerRegistration for
// a caller that has already been authorized against a specific existing
// broker returned by FindExistingBroker. expectedExistingBrokerID must equal
// that broker's ID; if the lookup performed here resolves to a different
// broker, or no longer finds a match at all, the registration is refused
// (ErrBrokerRegistrationAuthorizationStale) rather than mutating a record
// the caller was not authorized against.
//
// autoProvideAuthorized reports whether the caller passed the
// broker.auto_provide check. When it is false and req.AutoProvide is true,
// the caller was admitted only to keep an auto-provide setting that was
// already on, so the broker re-read here must still have auto-provide on;
// otherwise the registration is refused with
// ErrBrokerRegistrationAuthorizationStale.
//
// hostSA is the caller's actAs decision for the requested host service
// account (Server.evaluateHostSAClaim). The write stores a changed, non-empty
// host service account only when hostSA allows exactly that value; otherwise
// it is refused with ErrHostSAClaimNotAuthorized and nothing is written.
func (s *BrokerAuthService) CreateBrokerRegistrationForAuthorizedMatch(ctx context.Context, req CreateBrokerRegistrationRequest, createdBy, expectedExistingBrokerID string, autoProvideAuthorized bool, hostSA hostSAClaimVerdict) (*CreateBrokerRegistrationResponse, error) {
	if expectedExistingBrokerID == "" {
		return nil, errors.New("expectedExistingBrokerID is required")
	}
	return s.createBrokerRegistration(ctx, req, createdBy, expectedExistingBrokerID, false, autoProvideAuthorized, hostSA)
}

// CreateBrokerRegistrationForAuthorizedNew is CreateBrokerRegistration for a
// caller that has already been authorized for a first-time registration,
// specifically because FindExistingBroker found no match at authorization
// time. If the lookup performed here now finds an existing broker — a
// registration for the same name or ID landed in the window between
// authorization and this call — the request is refused
// (ErrBrokerRegistrationAuthorizationStale) rather than treated as an
// implicit re-registration of a broker the caller was never authorized
// against. hostSA is as for CreateBrokerRegistrationForAuthorizedMatch.
func (s *BrokerAuthService) CreateBrokerRegistrationForAuthorizedNew(ctx context.Context, req CreateBrokerRegistrationRequest, createdBy string, hostSA hostSAClaimVerdict) (*CreateBrokerRegistrationResponse, error) {
	return s.createBrokerRegistration(ctx, req, createdBy, "", true, true, hostSA)
}

// createBrokerRegistration implements CreateBrokerRegistration,
// CreateBrokerRegistrationForAuthorizedMatch, and
// CreateBrokerRegistrationForAuthorizedNew.
//
// expectedExistingBrokerID and expectNoExistingMatch express what the
// caller was authorized for, if anything:
//   - both unset (empty / false): no pin, used by the plain entry point
//     that performs no HTTP-level authorization decision of its own.
//   - expectedExistingBrokerID set: the lookup below must resolve to that
//     exact broker.
//   - expectNoExistingMatch true: the lookup below must resolve to no
//     broker at all.
//
// autoProvideAuthorized false with req.AutoProvide true means the caller was
// admitted only to keep auto-provide on for the matched broker, so the
// broker re-read below must still have it on. A first-time registration
// always passes true: its caller checks broker.auto_provide whenever
// req.AutoProvide is set, except for a PreserveSettings request, whose
// AutoProvide is forced off below and by the HTTP handler.
//
// hostSA is the caller's host service account decision. Immediately before
// the row is written, hostSAClaimWriteAllowed compares the stored value of
// the row re-read here with the value about to be stored; a change to a
// non-empty value needs hostSA to allow exactly that value.
func (s *BrokerAuthService) createBrokerRegistration(ctx context.Context, req CreateBrokerRegistrationRequest, createdBy, expectedExistingBrokerID string, expectNoExistingMatch, autoProvideAuthorized bool, hostSA hostSAClaimVerdict) (*CreateBrokerRegistrationResponse, error) {
	if err := s.admitBroker(ctx, req.BrokerID); err != nil {
		return nil, err
	}
	// Hub-reserved labels are never taken from a client.
	req.Labels = stripReservedBrokerLabels(req.Labels)
	if req.Name == "" {
		return nil, errors.New("name is required")
	}
	if !ValidJoinTokenTTLSeconds(req.JoinTokenTTLSeconds) {
		return nil, ErrJoinTokenTTLOutOfRange
	}

	if req.PreserveSettings {
		// A token-only request never sets broker settings.
		req.AutoProvide = false
		req.GCPHostServiceAccountEmail = ""
		req.GCPHostProjectID = ""
	}

	// GCP SA emails are case-insensitive; normalize to lowercase before
	// storage so that later comparisons (e.g. actAs checks) are reliable.
	req.GCPHostServiceAccountEmail = strings.ToLower(req.GCPHostServiceAccountEmail)

	// Before generating a new broker ID, check for an existing broker with same name
	var brokerID string
	var reregistered bool

	// Flat registrations go through Server.registerFlatRuntimeBroker; this
	// service path handles legacy (profile-based) registrations only.
	if req.RuntimeTarget != nil {
		return nil, errors.New("flat Runtime Broker registrations are handled by the Hub's flat registration path")
	}

	existingBroker, err := s.FindExistingBroker(withBrokerRegistrationLookup(ctx), req.Name, req.BrokerID, nil)
	if err != nil {
		return nil, err
	}

	if expectedExistingBrokerID != "" && (existingBroker == nil || existingBroker.ID != expectedExistingBrokerID) {
		return nil, ErrBrokerRegistrationAuthorizationStale
	}
	if expectNoExistingMatch && existingBroker != nil {
		return nil, ErrBrokerRegistrationAuthorizationStale
	}
	if existingBroker != nil && req.AutoProvide && !autoProvideAuthorized && !existingBroker.AutoProvide {
		return nil, ErrBrokerRegistrationAuthorizationStale
	}

	// R4: a legacy registration never re-registers a flat row, and never
	// creates a row next to a flat row with the same name or slug.
	if existingBroker.IsFlat() {
		return nil, runtimeTargetChangedRefusal(existingBroker.ID, existingBroker.RuntimeTarget.ID, "")
	}
	// Service-layer backstop for the handler's online-broker guard
	// (isBrokerOnlineForReregister), catching TOCTOU races and direct service
	// callers. PreserveSettings re-mints ('scion hub brokers join-token create')
	// are exempt because they are explicit, named, owner-only token mints that
	// do not disconnect the broker until the token is redeemed.
	if existingBroker != nil && !req.PreserveSettings && !req.Force && isBrokerRecordOnline(existingBroker, time.Now()) {
		return nil, &BrokerOnlineError{
			BrokerID:   existingBroker.ID,
			BrokerName: existingBroker.Name,
			Status:     existingBroker.Status,
		}
	}
	if existingBroker == nil {
		if err := legacyRegistrationNameConflict(ctx, s.store, req.Name, slugify(req.Name), req.BrokerID); err != nil {
			return nil, err
		}
	}

	var kept []KeptSetting
	var gcp registrationGCPHostResult
	if existingBroker != nil && req.PreserveSettings {
		// Reuse existing broker and leave its metadata as it is, except when
		// an authorized adminManaged stamp upgrades an existing row (e.g.
		// 'scion hub brokers join-token create --admin-managed', only while
		// broker_policy.admin_managed_only is off).
		brokerID = existingBroker.ID
		reregistered = true
		if req.AdminManaged {
			if _, err := s.store.SetRuntimeBrokerAdminManaged(ctx, brokerID, true); err != nil {
				return nil, fmt.Errorf("failed to update existing broker: %w", err)
			}
		}
	} else if existingBroker != nil {
		// Reuse existing broker - update its metadata. Labels are added
		// when the key is absent; the GCP host pair is filled below only
		// while unset (see broker_registration_fields.go).
		brokerID = existingBroker.ID
		reregistered = true
		// A refused fill of the host service account refuses the
		// registration before anything is written.
		if err := registrationFillDenied(req.GCPHostServiceAccountEmail, req.GCPHostProjectID, hostSA); err != nil {
			return nil, err
		}
		priorHostSA := hostSAClaimOf(existingBroker)
		existingBroker.AutoProvide = req.AutoProvide
		existingBroker.Labels, kept = mergeRegistrationLabels(existingBroker.Labels, req.Labels)
		existingBroker.Updated = time.Now()
		if err := hostSAClaimWriteAllowed(priorHostSA, hostSAClaimOf(existingBroker), hostSA); err != nil {
			return nil, err
		}
		autoProvide := req.AutoProvide
		if err := s.store.PatchRuntimeBroker(ctx, existingBroker.ID, store.RuntimeBrokerFieldUpdate{
			AutoProvide: &autoProvide,
			MergeLabels: func(current map[string]string) map[string]string {
				merged, k := mergeRegistrationLabels(current, req.Labels)
				kept = k
				return merged
			},
		}); err != nil {
			return nil, fmt.Errorf("failed to update existing broker: %w", err)
		}
		if req.AdminManaged {
			if _, err := s.store.SetRuntimeBrokerAdminManaged(ctx, brokerID, true); err != nil {
				return nil, fmt.Errorf("failed to update existing broker: %w", err)
			}
		}
		if gcp, err = fillRegistrationGCPHost(ctx, s.store, brokerID, req.GCPHostServiceAccountEmail, req.GCPHostProjectID, hostSA); err != nil {
			return nil, err
		}
	} else {
		// Create new broker - use client-supplied ID if provided, otherwise generate
		if req.BrokerID != "" {
			brokerID = req.BrokerID
		} else {
			brokerID = uuid.New().String()
		}

		labels := registrationLabels(req.Labels)
		labels[store.BrokerRoleLabel] = store.BrokerRoleRemote
		broker := &store.RuntimeBroker{
			ID:                         brokerID,
			Name:                       req.Name,
			Slug:                       slugify(req.Name),
			Status:                     store.BrokerStatusOffline,
			AutoProvide:                req.AutoProvide,
			AdminManaged:               req.AdminManaged,
			Labels:                     labels,
			GCPHostServiceAccountEmail: req.GCPHostServiceAccountEmail,
			GCPHostProjectID:           req.GCPHostProjectID,
			Created:                    time.Now(),
			Updated:                    time.Now(),
			CreatedBy:                  createdBy,
		}
		if broker.GCPHostServiceAccountEmail != "" || broker.GCPHostProjectID != "" {
			broker.GCPHostSource = store.GCPHostSourceRegistration
		}

		if err := hostSAClaimWriteAllowed(hostSAClaim{}, hostSAClaimOf(broker), hostSA); err != nil {
			return nil, err
		}
		if err := s.store.CreateRuntimeBrokerClearingCredentials(ctx, broker); err != nil {
			return nil, fmt.Errorf("failed to create runtime broker: %w", err)
		}
	}

	resp, err := s.issueJoinToken(ctx, brokerID, createdBy, reregistered, req.JoinTokenTTLSeconds, nil)
	if err != nil {
		return nil, err
	}
	resp.KeptSettings = append(gcp.Kept, kept...)
	resp.GCPHostSet = gcp.Applied
	return resp, nil
}

// issueJoinToken mints and stores a join token for brokerID and builds the
// registration response. When the token cannot be stored, a row this
// registration just created (reregistered false) is deleted again.
// ttlSeconds is the request's join token lifetime (0: the configured
// default; validated by the caller). target is the stored descriptor of a
// flat row (the activation acknowledgement), nil for a legacy row.
func (s *BrokerAuthService) issueJoinToken(ctx context.Context, brokerID, createdBy string, reregistered bool, ttlSeconds int, target *api.RuntimeTargetDescriptor) (*CreateBrokerRegistrationResponse, error) {
	// Generate join token
	tokenBytes := make([]byte, s.config.JoinTokenLength)
	if _, err := rand.Read(tokenBytes); err != nil {
		return nil, fmt.Errorf("failed to generate join token: %w", err)
	}
	joinToken := JoinTokenPrefix + base64.URLEncoding.EncodeToString(tokenBytes)

	// Hash the token for storage
	tokenHash := sha256Hash(joinToken)

	// Calculate expiry
	ttl := s.config.JoinTokenExpiry
	if ttlSeconds > 0 {
		ttl = time.Duration(ttlSeconds) * time.Second
	}
	expiresAt := time.Now().Add(ttl)

	// Store the join token
	joinTokenRecord := &store.BrokerJoinToken{
		BrokerID:  brokerID,
		TokenHash: tokenHash,
		ExpiresAt: expiresAt,
		CreatedAt: time.Now(),
		CreatedBy: createdBy,
	}

	// One token per broker: issuing a new one replaces any earlier token
	// that has not been used yet.
	reissued, err := s.store.UpsertJoinToken(ctx, joinTokenRecord)
	if err != nil {
		// Clean up the broker record on failure (only if we just created it)
		if !reregistered {
			_ = s.store.DeleteRuntimeBroker(ctx, brokerID)
		}
		return nil, fmt.Errorf("failed to create join token: %w", err)
	}

	// The stored expiry: the store bounds a token minted by a test identity
	// with an admin role by the identity's expiry (admin tier A3).
	return &CreateBrokerRegistrationResponse{
		BrokerID:      brokerID,
		JoinToken:     joinToken,
		ExpiresAt:     joinTokenRecord.ExpiresAt,
		Reregistered:  reregistered,
		Reissued:      reissued,
		JoinTokenTTL:  ttl,
		RuntimeTarget: copyRuntimeTarget(target),
	}, nil
}

// CompleteBrokerJoin completes broker registration with join token exchange.
// Returns the shared secret for HMAC authentication.
func (s *BrokerAuthService) CompleteBrokerJoin(ctx context.Context, req BrokerJoinRequest, hubEndpoint string) (*BrokerJoinResponse, error) {
	if err := s.admitBroker(ctx, req.BrokerID); err != nil {
		return nil, err
	}
	if req.BrokerID == "" {
		return nil, errors.New("brokerId is required")
	}
	if req.JoinToken == "" {
		return nil, errors.New("joinToken is required")
	}

	// Hash the provided token
	tokenHash := sha256Hash(req.JoinToken)

	// Generate shared secret
	secretKey := make([]byte, s.config.SecretKeyLength)
	if _, err := rand.Read(secretKey); err != nil {
		return nil, fmt.Errorf("failed to generate secret key: %w", err)
	}

	// Consume the token and install the secret in one transaction. The
	// token is deleted by a single conditional statement, so only one of
	// several concurrent joins with the same token gets past it. If any
	// later step fails the transaction rolls back and the token is still
	// usable, so a failed join can be retried.
	now := time.Now()
	var joined *store.RuntimeBroker
	err := s.store.WithTx(ctx, func(tx store.Store) error {
		if err := tx.ConsumeJoinToken(ctx, tokenHash, req.BrokerID, now); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return errJoinTokenNotConsumed
			}
			return fmt.Errorf("failed to validate join token: %w", err)
		}

		// Flat Runtime Broker descriptor check (contract section 6), after
		// the token is validated and before the secret is replaced: a flat
		// row must be joined with its stored descriptor, and a legacy row
		// without one. A refusal rolls the transaction back, so the token
		// stays unconsumed and the existing secret untouched.
		broker, err := tx.GetRuntimeBroker(ctx, req.BrokerID)
		if err != nil {
			return fmt.Errorf("failed to get runtime broker: %w", err)
		}
		if err := joinRuntimeTargetRefusal(broker, req); err != nil {
			return err
		}

		// Delete any existing secret for this broker (re-registration case)
		if err := tx.DeleteBrokerSecret(ctx, req.BrokerID); err != nil && !errors.Is(err, store.ErrNotFound) {
			return fmt.Errorf("failed to replace broker secret: %w", err)
		}

		// Store the broker secret
		brokerSecret := &store.BrokerSecret{
			BrokerID:  req.BrokerID,
			SecretKey: secretKey,
			Algorithm: store.BrokerSecretAlgorithmHMACSHA256,
			CreatedAt: now,
			Status:    store.BrokerSecretStatusActive,
		}
		if err := tx.CreateBrokerSecret(ctx, brokerSecret); err != nil {
			return fmt.Errorf("failed to store broker secret: %w", err)
		}

		// Update the runtime broker (read above) with connection info
		applyBrokerJoinRequest(broker, req, now)
		if err := tx.UpdateRuntimeBroker(ctx, broker); err != nil {
			return fmt.Errorf("failed to update runtime broker: %w", err)
		}
		joined = broker
		return nil
	})
	if errors.Is(err, errJoinTokenNotConsumed) {
		return nil, s.classifyUnconsumedJoinToken(ctx, tokenHash, req.BrokerID, now)
	}
	if err != nil {
		return nil, err
	}

	return &BrokerJoinResponse{
		SecretKey:     base64.StdEncoding.EncodeToString(secretKey),
		HubEndpoint:   hubEndpoint,
		BrokerID:      req.BrokerID,
		RuntimeTarget: copyRuntimeTarget(joined.RuntimeTarget),
	}, nil
}

// joinRuntimeTargetRefusal is the join-time descriptor check (flat Runtime
// Brokers contract, section 6): a flat row must be joined with its stored
// descriptor, and a legacy row without one. Nil when the join may proceed.
func joinRuntimeTargetRefusal(joining *store.RuntimeBroker, req BrokerJoinRequest) error {
	if !joining.IsFlat() && req.RuntimeTarget == nil {
		return nil
	}
	if joining.IsFlat() && sameRuntimeTarget(joining.RuntimeTarget, req.RuntimeTarget) {
		return nil
	}
	stored, reported := "", ""
	if joining.IsFlat() {
		stored = joining.RuntimeTarget.ID
	}
	if req.RuntimeTarget != nil {
		reported = req.RuntimeTarget.ID
	}
	return runtimeTargetChangedRefusal(req.BrokerID, stored, reported)
}

// Join token errors returned by CompleteBrokerJoin. The handler maps the
// first two to 401 invalid_join_token and the third to 401
// expired_join_token.
var (
	ErrJoinTokenInvalid        = errors.New("invalid join token")
	ErrJoinTokenBrokerMismatch = errors.New("join token does not match broker")
	ErrJoinTokenExpired        = errors.New("join token has expired")
)

// errJoinTokenNotConsumed aborts the CompleteBrokerJoin transaction when no
// token was consumed; the reason is worked out afterwards.
var errJoinTokenNotConsumed = errors.New("join token not consumed")

// RevokeExposedJoinToken consumes the pending join token of brokerID when
// joinToken is that token (same hash, same broker, not expired), and does
// nothing otherwise. A join refused because it arrived unencrypted over the
// network calls it: the token has crossed the network in the clear, so it
// must not stay usable for a later join over TLS. A token that does not
// match is left alone, so a request with a wrong token cannot revoke the
// broker's real one. It reports whether a token was revoked.
func (s *BrokerAuthService) RevokeExposedJoinToken(ctx context.Context, brokerID, joinToken string) (bool, error) {
	if brokerID == "" || joinToken == "" {
		return false, nil
	}
	err := s.store.ConsumeJoinToken(ctx, sha256Hash(joinToken), brokerID, time.Now())
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("failed to revoke join token: %w", err)
	}
	return true, nil
}

// classifyUnconsumedJoinToken explains why ConsumeJoinToken matched no row,
// with a read outside the join transaction. The read only selects the error
// returned; a concurrent change can at most change which of the three join
// token errors the caller sees.
func (s *BrokerAuthService) classifyUnconsumedJoinToken(ctx context.Context, tokenHash, brokerID string, now time.Time) error {
	joinToken, err := s.store.GetJoinToken(ctx, tokenHash)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return ErrJoinTokenInvalid
		}
		return fmt.Errorf("failed to validate join token: %w", err)
	}
	if joinToken.BrokerID != brokerID {
		return ErrJoinTokenBrokerMismatch
	}
	if !joinToken.ExpiresAt.After(now) {
		// Best effort, and only this token while it is still expired: a
		// token re-issued for the broker in the meantime has another hash
		// and is kept. The cleanup job removes it otherwise.
		_ = s.store.DeleteExpiredJoinToken(ctx, tokenHash, now)
		return ErrJoinTokenExpired
	}
	// The token exists and is valid now, so another join consumed a token
	// with this hash concurrently and has not finished, or this token
	// replaced it in the meantime. Either way this request did not use it.
	return ErrJoinTokenInvalid
}

// applyBrokerJoinRequest records the connection details a joining broker
// reports on its broker record.
func applyBrokerJoinRequest(broker *store.RuntimeBroker, req BrokerJoinRequest, now time.Time) {
	// Always stored, even when empty: an older broker sends "" on an
	// untagged build, which must show as unknown rather than keep a stale
	// token from an earlier join (ptone/scion#5972).
	broker.Version = brokerVersionToken(req.Version)
	// HostOS is normalised to a bounded lowercase ASCII token; empty or
	// invalid values store "" so older or re-joined brokers do not keep a
	// stale host OS. Compatibility metadata only.
	broker.HostOS = api.NormalizeBrokerHostOS(req.HostOS)
	if broker.Version == "" || broker.Version == "unknown" {
		slog.Warn("Runtime broker joined without a build version",
			"broker_id", broker.ID,
			"broker_name", broker.Name,
			"version", broker.Version,
		)
	}
	broker.Status = store.BrokerStatusOnline
	broker.ConnectionState = "connected"
	broker.LastHeartbeat = now
	broker.Updated = now

	// Update capabilities if provided in the join request. This was
	// previously accepted but silently discarded (the join handshake is the
	// only point at which a broker reports what it supports — there is no
	// separate heartbeat-time capability refresh). `scion reincarnate`'s
	// broker-capability gate (design §5) needs Reprovision here to
	// distinguish an upgraded broker from an old one.
	if len(req.Capabilities) > 0 {
		broker.Capabilities = capabilitiesFromStrings(req.Capabilities)
	}

	// An omitted descriptor keeps the stored one, as on heartbeat (see the
	// heartbeat handler for why a stale descriptor is safe).
	if req.WorkspaceStorage != nil {
		broker.WorkspaceStorage = req.WorkspaceStorage
	}
}

// GenerateAndStoreSecret returns the broker's stored HMAC secret, or
// generates and stores one when there is none. Co-located flat Runtime
// Broker instances (cmd/server_flat_host.go, guarded single-process per
// instance ID) use ReplaceBrokerSecret instead, and responses to remote
// callers use MintSecretIfAbsent, which never returns a stored secret.
// All three remaining callers of GenerateAndStoreSecret (audited in
// ptone/scion#7625) intentionally retain reuse-if-present semantics for
// multi-replica or mid-session shared-DB compatibility:
//   - startRuntimeBroker (cmd/server_foreground.go) — legacy single-broker
//     co-located mode shared across replicated Hub instances until Phase 6;
//   - provisionInProcessPluginBrokerSecret (cmd/server_foreground.go) —
//     Hub-spawned subprocess plugins sharing a deterministic UUIDv5 across
//     Hub replicas (enforcing scion.io/plugin label ownership);
//   - getPluginHubCredsChecked / ensurePluginBroker
//     (pkg/hub/handlers_integrations.go) — mid-session plugin reloads and
//     self-managed standalone bridges across replicas (enforcing
//     pluginBrokerLabel ownership).
//
// Returns the base64-encoded secret key.
func (s *BrokerAuthService) GenerateAndStoreSecret(ctx context.Context, brokerID string) (string, error) {
	if brokerID == "" {
		return "", errors.New("brokerId is required")
	}

	// Check if broker already has a secret
	existingSecret, err := s.store.GetBrokerSecret(ctx, brokerID)
	if err == nil && existingSecret != nil {
		// Broker already has a secret - return it (re-registration case)
		return base64.StdEncoding.EncodeToString(existingSecret.SecretKey), nil
	}

	// Generate shared secret
	secretKey := make([]byte, s.config.SecretKeyLength)
	if _, err := rand.Read(secretKey); err != nil {
		return "", fmt.Errorf("failed to generate secret key: %w", err)
	}

	// Store the broker secret
	brokerSecret := &store.BrokerSecret{
		BrokerID:  brokerID,
		SecretKey: secretKey,
		Algorithm: store.BrokerSecretAlgorithmHMACSHA256,
		CreatedAt: time.Now(),
		Status:    store.BrokerSecretStatusActive,
	}

	if err := s.store.CreateBrokerSecret(ctx, brokerSecret); err != nil {
		return "", fmt.Errorf("failed to store broker secret: %w", err)
	}

	return base64.StdEncoding.EncodeToString(secretKey), nil
}

// EnsureEmbeddedBrokerSecret returns the active stored HMAC secret for a
// hosted co-located embedded flat Runtime Broker, or atomically mints and
// stores one on cold start. If two replicas race on cold start and
// CreateBrokerSecret returns store.ErrAlreadyExists, it re-reads the winning
// active secret once. If an existing secret is inactive or expired, it
// replaces it with a fresh active secret.
//
// Only the gated co-located flat embedded broker activation path (where
// hostedRolloutTakeoverAllowed and CreatedBy == "" have been verified, or
// cold start after CreateRuntimeBrokerClearingCredentials) may call this.
// Secret bytes are never logged.
func (s *BrokerAuthService) EnsureEmbeddedBrokerSecret(ctx context.Context, brokerID string) (string, error) {
	if brokerID == "" {
		return "", errors.New("brokerId is required")
	}

	existingSecret, err := s.store.GetBrokerSecret(ctx, brokerID)
	if err == nil && existingSecret != nil {
		active := existingSecret.Status == store.BrokerSecretStatusActive &&
			len(existingSecret.SecretKey) > 0 &&
			(existingSecret.ExpiresAt.IsZero() || !time.Now().After(existingSecret.ExpiresAt))
		if active {
			return base64.StdEncoding.EncodeToString(existingSecret.SecretKey), nil
		}
		return s.ReplaceBrokerSecret(ctx, brokerID)
	}
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return "", fmt.Errorf("failed to look up broker secret: %w", err)
	}

	secretKey := make([]byte, s.config.SecretKeyLength)
	if _, err := rand.Read(secretKey); err != nil {
		return "", fmt.Errorf("failed to generate secret key: %w", err)
	}

	brokerSecret := &store.BrokerSecret{
		BrokerID:  brokerID,
		SecretKey: secretKey,
		Algorithm: store.BrokerSecretAlgorithmHMACSHA256,
		CreatedAt: time.Now(),
		Status:    store.BrokerSecretStatusActive,
	}
	if err := s.store.CreateBrokerSecret(ctx, brokerSecret); err != nil {
		if errors.Is(err, store.ErrAlreadyExists) {
			winner, getErr := s.store.GetBrokerSecret(ctx, brokerID)
			if getErr != nil {
				return "", fmt.Errorf("failed to read winning broker secret: %w", getErr)
			}
			if winner == nil || winner.Status != store.BrokerSecretStatusActive ||
				len(winner.SecretKey) == 0 ||
				(!winner.ExpiresAt.IsZero() && time.Now().After(winner.ExpiresAt)) {
				return "", errors.New("concurrently created broker secret is not active")
			}
			return base64.StdEncoding.EncodeToString(winner.SecretKey), nil
		}
		return "", fmt.Errorf("failed to store broker secret: %w", err)
	}

	return base64.StdEncoding.EncodeToString(secretKey), nil
}

// ReplaceBrokerSecret generates a new HMAC secret for brokerID and installs
// it in place of any stored one, in one transaction: before the commit only
// the prior secret verifies, after it only the new one, and a failed
// replacement rolls back and leaves the prior secret as it was. Unlike
// GenerateAndStoreSecret it never returns a stored secret. The co-located
// flat Runtime Broker calls it on every activation, so a secret saved
// earlier stops verifying from the first co-located start.
// Returns the base64-encoded new secret key.
func (s *BrokerAuthService) ReplaceBrokerSecret(ctx context.Context, brokerID string) (string, error) {
	if brokerID == "" {
		return "", errors.New("brokerId is required")
	}

	secretKey := make([]byte, s.config.SecretKeyLength)
	if _, err := rand.Read(secretKey); err != nil {
		return "", fmt.Errorf("failed to generate secret key: %w", err)
	}

	err := s.store.WithTx(ctx, func(tx store.Store) error {
		if err := tx.DeleteBrokerSecret(ctx, brokerID); err != nil && !errors.Is(err, store.ErrNotFound) {
			return fmt.Errorf("failed to remove prior broker secret: %w", err)
		}
		return tx.CreateBrokerSecret(ctx, &store.BrokerSecret{
			BrokerID:  brokerID,
			SecretKey: secretKey,
			Algorithm: store.BrokerSecretAlgorithmHMACSHA256,
			CreatedAt: time.Now(),
			Status:    store.BrokerSecretStatusActive,
		})
	})
	if err != nil {
		return "", fmt.Errorf("failed to replace broker secret: %w", err)
	}

	return base64.StdEncoding.EncodeToString(secretKey), nil
}

// MintSecretIfAbsent generates and stores a new HMAC secret for brokerID
// only when the broker has no stored secret. It returns the new
// base64-encoded secret and minted=true when it stored one, or "" and
// minted=false when a secret already exists: unlike GenerateAndStoreSecret,
// it never returns a stored secret. A secret created concurrently between
// the check and the insert makes the insert fail with store.ErrAlreadyExists,
// which is reported the same way as an existing secret ("" and
// minted=false): the stored secret is not read and never returned.
func (s *BrokerAuthService) MintSecretIfAbsent(ctx context.Context, brokerID string) (string, bool, error) {
	if brokerID == "" {
		return "", false, errors.New("brokerId is required")
	}

	existingSecret, err := s.store.GetBrokerSecret(ctx, brokerID)
	if err == nil && existingSecret != nil {
		return "", false, nil
	}
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return "", false, fmt.Errorf("failed to look up broker secret: %w", err)
	}

	secretKey := make([]byte, s.config.SecretKeyLength)
	if _, err := rand.Read(secretKey); err != nil {
		return "", false, fmt.Errorf("failed to generate secret key: %w", err)
	}

	brokerSecret := &store.BrokerSecret{
		BrokerID:  brokerID,
		SecretKey: secretKey,
		Algorithm: store.BrokerSecretAlgorithmHMACSHA256,
		CreatedAt: time.Now(),
		Status:    store.BrokerSecretStatusActive,
	}
	if err := s.store.CreateBrokerSecret(ctx, brokerSecret); err != nil {
		if errors.Is(err, store.ErrAlreadyExists) {
			return "", false, nil
		}
		return "", false, fmt.Errorf("failed to store broker secret: %w", err)
	}

	return base64.StdEncoding.EncodeToString(secretKey), true, nil
}

// =============================================================================
// HMAC Signature Validation
// =============================================================================

// HMAC authentication headers as per runtime-broker-auth.md
const (
	HeaderBrokerID      = "X-Scion-Broker-ID"
	HeaderTimestamp     = "X-Scion-Timestamp"
	HeaderNonce         = "X-Scion-Nonce"
	HeaderSignature     = "X-Scion-Signature"
	HeaderSignedHeaders = "X-Scion-Signed-Headers"
	// HeaderOnBehalfOf carries a delegated requestor identity.
	// Format: scheme:identifier (e.g. "user:alice@example.com").
	// The hub resolves this to a real user and sets the user identity
	// in the request context alongside the broker identity.
	HeaderOnBehalfOf = "X-Scion-On-Behalf-Of"
)

// Broker signature validation errors. Each is a mechanical, unexported
// sentinel so the auth_failure audit event can classify a failure without
// matching error text (brokerAuthFailureCode). Error() text is
// byte-identical to the strings these replace, because
// writeBrokerAuthError sends err.Error() to the client; wrapping sites add
// the same detail as before, with %w.
var (
	errBrokerAuthMissingBrokerID    = errors.New("missing X-Scion-Broker-ID header")
	errBrokerAuthMissingTimestamp   = errors.New("missing X-Scion-Timestamp header")
	errBrokerAuthMissingSignature   = errors.New("missing X-Scion-Signature header")
	errBrokerAuthMissingNonce       = errors.New("missing X-Scion-Nonce header")
	errBrokerAuthMalformedTimestamp = errors.New("invalid timestamp format")
	errBrokerAuthClockSkew          = errors.New("timestamp outside acceptable range")
	errBrokerAuthNonceCheck         = errors.New("nonce cache check failed")
	errBrokerAuthReplay             = errors.New("nonce already used (possible replay attack)")
	errBrokerAuthUnknownBroker      = errors.New("unknown broker")
	errBrokerAuthSecretLookup       = errors.New("failed to get broker secret")
	errBrokerAuthSecretsLookup      = errors.New("failed to get broker secrets")
	// errBrokerAuthSecretInactive is a fragment: it is only ever returned
	// wrapped with the secret status ("%w %s" gives "broker secret is <status>").
	errBrokerAuthSecretInactive   = errors.New("broker secret is")
	errBrokerAuthSecretExpired    = errors.New("broker secret has expired")
	errBrokerAuthInvalidSignature = errors.New("invalid signature")
	errBrokerAuthNoValidSecrets   = errors.New("no valid secrets found")
	errBrokerAuthBrokerLookup     = errors.New("failed to get runtime broker")
	// errBrokerAuthBodyTooLarge reports a body over
	// apiclient.MaxSignedRequestBodyBytes. Callers answer it with 413
	// (writeBrokerAuthFailure), not 401.
	errBrokerAuthBodyTooLarge = errors.New(apiclient.SignedBodyTooLargeMessage)
)

// requireLiveBroker refuses a request whose signature verified against a
// stored secret when the broker's runtime_brokers row does not exist: a
// secret authenticates only the live broker row with its ID, never an ID
// whose row was deleted. It runs after the signature check, so a caller
// without the secret learns nothing from it. A lookup failure is refused
// (fail closed).
func (s *BrokerAuthService) requireLiveBroker(ctx context.Context, brokerID string) error {
	if _, err := s.store.GetRuntimeBroker(ctx, brokerID); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return fmt.Errorf("%w: %s", errBrokerAuthUnknownBroker, brokerID)
		}
		return fmt.Errorf("%w: %w", errBrokerAuthBrokerLookup, err)
	}
	return nil
}

// maxBrokerSignedJSONBodySize matches the 2 MiB HMAC signed-request ceiling
// enforced by BrokerAuthMiddleware (apiclient.MaxSignedRequestBodyBytes) so
// broker-authenticated JSON ingest endpoints never silently drop below the
// signed ceiling.
const (
	maxBrokerSignedJSONBodySize = apiclient.MaxSignedRequestBodyBytes
	brokerSignedBodyTooLargeMsg = apiclient.SignedBodyTooLargeMessage
)

// limitBrokerAuthBody bounds r's body before the verifier reads it to build
// the canonical string. The verifiers have no response writer, so the cap is
// installed with a nil writer; an over-cap declared length is refused
// without reading a byte.
func limitBrokerAuthBody(r *http.Request) error {
	if err := apiclient.LimitSignedRequestBody(nil, r); err != nil {
		return errBrokerAuthBodyTooLarge
	}
	return nil
}

// ValidateBrokerSignature validates an HMAC-signed request from a Runtime Broker.
func (s *BrokerAuthService) ValidateBrokerSignature(ctx context.Context, r *http.Request) (BrokerIdentity, error) {
	// Extract required headers
	brokerID := r.Header.Get(HeaderBrokerID)
	if brokerID == "" {
		return nil, errBrokerAuthMissingBrokerID
	}
	if err := s.admitBroker(ctx, brokerID); err != nil {
		return nil, err
	}

	timestamp := r.Header.Get(HeaderTimestamp)
	if timestamp == "" {
		return nil, errBrokerAuthMissingTimestamp
	}

	signature := r.Header.Get(HeaderSignature)
	if signature == "" {
		return nil, errBrokerAuthMissingSignature
	}

	nonce := r.Header.Get(HeaderNonce)
	if nonce == "" {
		return nil, errBrokerAuthMissingNonce
	}

	// Bound the body before anything reads it (the canonical string hashes
	// it before the signature is compared).
	if err := limitBrokerAuthBody(r); err != nil {
		return nil, err
	}

	// A signed body must declare its length (before the nonce is recorded).
	if err := apiclient.CheckSignedBodyFraming(r); err != nil {
		return nil, err
	}

	// Parse and validate timestamp
	ts, err := strconv.ParseInt(timestamp, 10, 64)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errBrokerAuthMalformedTimestamp, err)
	}

	requestTime := time.Unix(ts, 0)
	clockSkew := time.Since(requestTime)
	if clockSkew < 0 {
		clockSkew = -clockSkew
	}
	if clockSkew > s.config.MaxClockSkew {
		return nil, fmt.Errorf("%w (skew: %v)", errBrokerAuthClockSkew, clockSkew)
	}

	// Get the broker's secret
	brokerSecret, err := s.store.GetBrokerSecret(ctx, brokerID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, fmt.Errorf("%w: %s", errBrokerAuthUnknownBroker, brokerID)
		}
		return nil, fmt.Errorf("%w: %w", errBrokerAuthSecretLookup, err)
	}

	// Check if secret is active
	if brokerSecret.Status != store.BrokerSecretStatusActive {
		return nil, fmt.Errorf("%w %s", errBrokerAuthSecretInactive, brokerSecret.Status)
	}

	// Check expiry
	if !brokerSecret.ExpiresAt.IsZero() && time.Now().After(brokerSecret.ExpiresAt) {
		return nil, errBrokerAuthSecretExpired
	}

	// Build canonical string and verify signature
	canonicalString := s.buildCanonicalString(r, timestamp, nonce)
	expectedSig := computeHMAC(brokerSecret.SecretKey, canonicalString)
	expectedSigB64 := base64.StdEncoding.EncodeToString(expectedSig)

	if !hmac.Equal([]byte(signature), []byte(expectedSigB64)) {
		return nil, errBrokerAuthInvalidSignature
	}

	// The broker row must exist: checked after the signature verifies and
	// before the nonce is recorded, so only a request that authenticates as
	// a live broker records its nonce.
	if err := s.requireLiveBroker(ctx, brokerID); err != nil {
		return nil, err
	}

	// Record the nonce only for a request whose signature verified, so a
	// request with a valid nonce and a bad signature leaves the nonce
	// unused. A request deferNonce selects is verified here and has its
	// nonce recorded by the hop that admits it.
	if !s.defersNonce(r) {
		if err := s.recordNonce(ctx, nonce); err != nil {
			return nil, err
		}
	}

	return NewBrokerIdentity(brokerID), nil
}

// recordNonce records nonce when the nonce cache is enabled, refusing a
// nonce already recorded. It uses the DB-backed store for multi-instance
// replay protection when configured, otherwise the in-memory cache. DB
// errors are fail-closed (the request is rejected, not silently passed).
// Defence-in-depth: an empty nonce never reaches the DB store.
func (s *BrokerAuthService) recordNonce(ctx context.Context, nonce string) error {
	if !s.config.EnableNonceCache || nonce == "" {
		return nil
	}
	if s.nonceStore != nil {
		isNew, err := s.nonceStore.CheckAndStore(ctx, nonce, s.config.NonceCacheTTL)
		if err != nil {
			return fmt.Errorf("%w: %w", errBrokerAuthNonceCheck, err)
		}
		if !isNew {
			return errBrokerAuthReplay
		}
		return nil
	}
	if s.nonces != nil && !s.nonces.Add(nonce) {
		return errBrokerAuthReplay
	}
	return nil
}

// buildCanonicalString builds the canonical string for HMAC signing.
// It delegates to apiclient.BuildCanonicalString, the single implementation
// shared with the signer and the broker verifiers, so the two sides cannot
// drift apart.
func (s *BrokerAuthService) buildCanonicalString(r *http.Request, timestamp, nonce string) []byte {
	return apiclient.BuildCanonicalString(r, timestamp, nonce)
}

// =============================================================================
// Secret Rotation
// =============================================================================

// RotateSecretRequest is the request body for POST /api/v1/brokers/{id}/rotate-secret.
type RotateSecretRequest struct {
	// GracePeriod is how long the old secret remains valid after rotation.
	// Defaults to 5 minutes if not specified.
	GracePeriod time.Duration `json:"gracePeriod,omitempty"`
}

// RotateSecretResponse is the response for POST /api/v1/brokers/{id}/rotate-secret.
type RotateSecretResponse struct {
	SecretKey   string    `json:"secretKey"` // Base64-encoded new secret
	RotatedAt   time.Time `json:"rotatedAt"`
	GracePeriod string    `json:"gracePeriod"` // Duration string
}

// RotateBrokerSecret generates a new secret for a broker.
// The old secret is marked as deprecated and remains valid for the grace period.
// Note: Current schema only supports one secret per broker, so this replaces immediately.
// TODO: Add schema migration to support multiple secrets per broker for true dual-secret rotation.
func (s *BrokerAuthService) RotateBrokerSecret(ctx context.Context, brokerID string, gracePeriod time.Duration) (*RotateSecretResponse, error) {
	if gracePeriod <= 0 {
		gracePeriod = 5 * time.Minute
	}

	// Get existing secret
	existingSecret, err := s.store.GetBrokerSecret(ctx, brokerID)
	if err != nil {
		return nil, fmt.Errorf("failed to get existing secret: %w", err)
	}

	// Generate new secret
	newSecretKey := make([]byte, s.config.SecretKeyLength)
	if _, err := rand.Read(newSecretKey); err != nil {
		return nil, fmt.Errorf("failed to generate new secret: %w", err)
	}

	now := time.Now()

	// Update the secret with new key
	// Note: In a full implementation with multi-secret support, we would:
	// 1. Mark old secret as deprecated with expiry = now + gracePeriod
	// 2. Create new secret with status active
	existingSecret.SecretKey = newSecretKey
	existingSecret.RotatedAt = now
	existingSecret.Status = store.BrokerSecretStatusActive

	if err := s.store.UpdateBrokerSecret(ctx, existingSecret); err != nil {
		return nil, fmt.Errorf("failed to update secret: %w", err)
	}

	return &RotateSecretResponse{
		SecretKey:   base64.StdEncoding.EncodeToString(newSecretKey),
		RotatedAt:   now,
		GracePeriod: gracePeriod.String(),
	}, nil
}

// ValidateBrokerSignatureWithRotation validates a request trying multiple secrets.
// This supports the grace period during secret rotation where both old and new
// secrets are valid.
func (s *BrokerAuthService) ValidateBrokerSignatureWithRotation(ctx context.Context, r *http.Request) (BrokerIdentity, error) {
	// Extract required headers
	brokerID := r.Header.Get(HeaderBrokerID)
	if brokerID == "" {
		return nil, errBrokerAuthMissingBrokerID
	}
	if err := s.admitBroker(ctx, brokerID); err != nil {
		return nil, err
	}

	// Bound the body before the secret lookup and before anything reads
	// it; validateWithSecret repeats this (it is idempotent).
	if err := limitBrokerAuthBody(r); err != nil {
		return nil, err
	}

	// Get all active secrets for this broker
	secrets, err := s.store.GetActiveSecrets(ctx, brokerID)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errBrokerAuthSecretsLookup, err)
	}

	if len(secrets) == 0 {
		return nil, fmt.Errorf("%w: %s", errBrokerAuthUnknownBroker, brokerID)
	}

	// Try each secret until one validates
	var lastErr error
	for _, secret := range secrets {
		// Skip expired secrets
		if !secret.ExpiresAt.IsZero() && time.Now().After(secret.ExpiresAt) {
			continue
		}

		identity, err := s.validateWithSecret(ctx, r, brokerID, secret.SecretKey)
		if err == nil {
			return identity, nil
		}
		// A signature that verified but whose broker row is missing (or
		// could not be read) is refused at once, not masked by trying
		// another secret.
		if errors.Is(err, errBrokerAuthUnknownBroker) || errors.Is(err, errBrokerAuthBrokerLookup) {
			return nil, err
		}
		lastErr = err
	}

	if lastErr != nil {
		return nil, lastErr
	}
	return nil, errBrokerAuthNoValidSecrets
}

// validateWithSecret validates a request using a specific secret key.
func (s *BrokerAuthService) validateWithSecret(ctx context.Context, r *http.Request, brokerID string, secretKey []byte) (BrokerIdentity, error) {
	timestamp := r.Header.Get(HeaderTimestamp)
	if timestamp == "" {
		return nil, errBrokerAuthMissingTimestamp
	}

	signature := r.Header.Get(HeaderSignature)
	if signature == "" {
		return nil, errBrokerAuthMissingSignature
	}

	nonce := r.Header.Get(HeaderNonce)
	if nonce == "" {
		return nil, errBrokerAuthMissingNonce
	}

	// Bound the body before anything reads it (the canonical string hashes
	// it before the signature is compared).
	if err := limitBrokerAuthBody(r); err != nil {
		return nil, err
	}

	// A signed body must declare its length (before the nonce is recorded).
	if err := apiclient.CheckSignedBodyFraming(r); err != nil {
		return nil, err
	}

	// Parse and validate timestamp
	ts, err := strconv.ParseInt(timestamp, 10, 64)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errBrokerAuthMalformedTimestamp, err)
	}

	requestTime := time.Unix(ts, 0)
	clockSkew := time.Since(requestTime)
	if clockSkew < 0 {
		clockSkew = -clockSkew
	}
	if clockSkew > s.config.MaxClockSkew {
		return nil, fmt.Errorf("%w (skew: %v)", errBrokerAuthClockSkew, clockSkew)
	}

	// Build canonical string and verify signature
	canonicalString := s.buildCanonicalString(r, timestamp, nonce)
	expectedSig := computeHMAC(secretKey, canonicalString)
	expectedSigB64 := base64.StdEncoding.EncodeToString(expectedSig)

	if !hmac.Equal([]byte(signature), []byte(expectedSigB64)) {
		return nil, errBrokerAuthInvalidSignature
	}

	// The broker row must exist: checked after the signature verifies and
	// before the nonce is recorded, in the same order as
	// ValidateBrokerSignature.
	if err := s.requireLiveBroker(ctx, brokerID); err != nil {
		return nil, err
	}

	// Only add nonce to cache after successful validation — use DB-backed
	// store for multi-instance replay protection when configured; otherwise
	// use in-memory cache. DB errors are fail-closed.
	// Defence-in-depth: guard against empty nonce reaching the DB store.
	if s.config.EnableNonceCache && nonce != "" {
		if s.nonceStore != nil {
			isNew, err := s.nonceStore.CheckAndStore(ctx, nonce, s.config.NonceCacheTTL)
			if err != nil {
				return nil, fmt.Errorf("%w: %w", errBrokerAuthNonceCheck, err)
			}
			if !isNew {
				return nil, errBrokerAuthReplay
			}
		} else if s.nonces != nil {
			if !s.nonces.Add(nonce) {
				return nil, errBrokerAuthReplay
			}
		}
	}

	return NewBrokerIdentity(brokerID), nil
}

// =============================================================================
// Helper Functions
// =============================================================================

// computeHMAC computes HMAC-SHA256.
func computeHMAC(secret, data []byte) []byte {
	h := hmac.New(sha256.New, secret)
	h.Write(data)
	return h.Sum(nil)
}

// sha256Hash returns the hex-encoded SHA-256 hash of a string.
func sha256Hash(s string) string {
	h := sha256.Sum256([]byte(s))
	return base64.StdEncoding.EncodeToString(h[:])
}

// slugify converts a name to a URL-safe slug.
func slugify(name string) string {
	name = strings.ToLower(name)
	name = strings.ReplaceAll(name, " ", "-")
	// Remove non-alphanumeric characters except hyphens
	var result strings.Builder
	for _, r := range name {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' {
			result.WriteRune(r)
		}
	}
	return result.String()
}

// =============================================================================
// Middleware
// =============================================================================

// errOnBehalfOfIneligible refuses a hub test identity as an on-behalf-of
// principal.
var errOnBehalfOfIneligible = errors.New("on-behalf-of principal not eligible")

// resolveOnBehalfOf parses the X-Scion-On-Behalf-Of header and resolves the
// principal to a UserIdentity. Returns (nil, nil) when the header is absent.
// Returns a non-nil error with an appropriate HTTP status when the header is
// present but the principal cannot be resolved.
func (svc *BrokerAuthService) resolveOnBehalfOf(ctx context.Context, r *http.Request) (UserIdentity, int, error) {
	header := r.Header.Get(HeaderOnBehalfOf)
	if header == "" {
		return nil, 0, nil
	}

	// Parse scheme:identifier
	parts := strings.SplitN(header, ":", 2)
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return nil, http.StatusBadRequest, fmt.Errorf("invalid on-behalf-of format: expected scheme:identifier")
	}

	scheme, identifier := parts[0], parts[1]

	// Only "user" scheme is currently supported
	if scheme != "user" {
		return nil, http.StatusBadRequest, fmt.Errorf("unsupported on-behalf-of scheme: %s", scheme)
	}

	if svc.onBehalfOfResolver == nil {
		return nil, http.StatusInternalServerError, fmt.Errorf("on-behalf-of resolver not configured")
	}

	// A hub test identity is reachable only through its own hub-issued
	// token, whose per-request row check carries its expiry and the
	// feature switch. On-behalf-of resolves by email without that check, so
	// it refuses the reserved domain (before any lookup) and any
	// test-fixture row, whether or not test identities are enabled.
	if emailResolvedPrincipalRefused(identifier, nil) {
		return nil, http.StatusForbidden, errOnBehalfOfIneligible
	}

	user, err := svc.onBehalfOfResolver.GetUserByEmail(ctx, identifier)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, http.StatusForbidden, fmt.Errorf("on-behalf-of principal not found")
		}
		return nil, http.StatusInternalServerError, fmt.Errorf("failed to resolve on-behalf-of principal: %w", err)
	}
	if user == nil {
		return nil, http.StatusForbidden, fmt.Errorf("on-behalf-of principal not found")
	}

	// C2b containment: fail closed on any non-active status via the shared
	// account-status rule so any future non-active status also fails closed.
	if !userAccountActive(user) {
		return nil, http.StatusForbidden, fmt.Errorf("on-behalf-of principal is not active (status: %s)", user.Status)
	}
	if emailResolvedPrincipalRefused(identifier, user) {
		return nil, http.StatusForbidden, errOnBehalfOfIneligible
	}

	// Construct an AuthenticatedUser with "integration" client type,
	// matching the precedent from handlers_broker_inbound.go.
	authenticatedUser := NewAuthenticatedUser(user.ID, user.Email, user.DisplayName, user.Role, "integration")
	return authenticatedUser, 0, nil
}

// applyOnBehalfOf is the single shared helper that installs the authenticated
// broker/on-behalf-of context for an HMAC-verified request (ptone/scion#2123).
// Both BrokerAuthMiddleware and AuditableBrokerAuthMiddleware call it instead
// of each wiring their own copy, so the two configurations always agree on
// the request's ctx credential.
//
// Callers must pass brokerIdent only after ValidateBrokerSignature succeeds:
// this function does not itself verify the HMAC. On success ctx carries:
//   - the broker identity (contextWithBrokerIdentity), unconditionally;
//   - when the X-Scion-On-Behalf-Of header resolves to an active local user,
//     that user as the request identity, the BrokerOnBehalfOf marker
//     (contextWithBrokerOnBehalfOf) binding Credential.ID to this broker, and
//     a broker CredentialContext;
//   - otherwise, the broker itself as the request identity and a broker
//     CredentialContext, with no marker set — so a broker acting for itself,
//     with no on-behalf-of header, is never mistaken for an authorized
//     narrowing of a local user (it stays broker/broker and is denied by
//     Decide's unsupported-principal switch).
//
// A missing header resolves userIdent == nil, which takes the broker-only
// branch below and never calls contextWithBrokerOnBehalfOf. An invalid or
// unresolvable header returns ok=false before either branch runs: neither
// path installs the marker in that case, and the caller must not proceed.
func (svc *BrokerAuthService) applyOnBehalfOf(ctx context.Context, w http.ResponseWriter, r *http.Request, brokerIdent BrokerIdentity) (context.Context, UserIdentity, bool) {
	ctx = contextWithBrokerIdentity(ctx, brokerIdent)

	userIdent, statusCode, oboErr := svc.resolveOnBehalfOf(ctx, r)
	if oboErr != nil {
		errCode := ErrCodeForbidden
		if statusCode == http.StatusBadRequest {
			errCode = ErrCodeInvalidRequest
		}
		writeError(w, statusCode, errCode, oboErr.Error(), nil)
		return nil, nil, false
	}

	if userIdent != nil {
		ctx = context.WithValue(ctx, userContextKey{}, userIdent)
		ctx = contextWithIdentity(ctx, userIdent)
		ctx = contextWithBrokerOnBehalfOf(ctx, BrokerOnBehalfOf{Broker: brokerIdent, BrokerID: brokerIdent.ID()})
	} else {
		ctx = contextWithIdentity(ctx, brokerIdent)
	}
	ctx = contextWithCredentialContext(ctx, CredentialContext{Kind: CredentialKindBroker, ID: brokerIdent.ID(), Type: brokerIdent.Type()})
	return ctx, userIdent, true
}

// BrokerAuthMiddleware creates middleware for HMAC-based broker authentication.
// This runs AFTER UnifiedAuthMiddleware and checks for X-Scion-Broker-ID header.
// When the X-Scion-On-Behalf-Of header is also present, the middleware resolves
// the asserted principal and sets both broker and user identities in context.
func BrokerAuthMiddleware(svc *BrokerAuthService) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Layer 4 hard-stop (ptone/scion#11037): never execute broker HMAC
			// authentication on public-ingress requests.
			if IsPublicIngressRequest(r.Context()) {
				next.ServeHTTP(w, r)
				return
			}

			// Skip if broker auth service is not configured
			if svc == nil || !svc.config.Enabled {
				next.ServeHTTP(w, r)
				return
			}

			// Skip if not a broker-authenticated request, or if targeting SCIM 2.0
			// (which is authenticated exclusively by UnifiedAuthMiddleware Step 0).
			if isSCIMPath(r.URL.Path) {
				next.ServeHTTP(w, r)
				return
			}
			brokerID := r.Header.Get(HeaderBrokerID)
			if brokerID == "" {
				next.ServeHTTP(w, r)
				return
			}

			// Validate HMAC signature
			identity, err := svc.ValidateBrokerSignature(r.Context(), r)
			if err != nil {
				writeBrokerAuthFailure(w, err)
				return
			}

			// Install the authenticated broker/on-behalf-of context: broker
			// identity, effective user (when OBO resolves), the OBO marker,
			// and the broker credential — all from the one shared helper.
			ctx, _, ok := svc.applyOnBehalfOf(r.Context(), w, r, identity)
			if !ok {
				return
			}

			serveAfterAuth(w, next, r.WithContext(ctx))
		})
	}
}

// writeBrokerAuthError writes a broker authentication error response.
func writeBrokerAuthError(w http.ResponseWriter, message string) {
	writeError(w, http.StatusUnauthorized, ErrCodeBrokerAuthFailed, message, nil)
}

// writeBrokerAuthFailure answers a failed broker signature check: 413 for a
// body over apiclient.MaxSignedRequestBodyBytes, 401 broker_deregistered for
// an unknown/deregistered broker (so the broker treats it as terminal and
// stops retrying), otherwise the 401 broker_auth_failed of
// writeBrokerAuthError.
// The HTTP error code "payload_too_large" follows the hub's existing 413
// responses; the audit failure code for the same refusal is "malformed"
// (brokerAuthFailureCode). The two namespaces differ on purpose.
func writeBrokerAuthFailure(w http.ResponseWriter, err error) {
	if errors.Is(err, errBrokerAuthBodyTooLarge) {
		writeError(w, http.StatusRequestEntityTooLarge, "payload_too_large", err.Error(), nil)
		return
	}
	if errors.Is(err, errBrokerAuthUnknownBroker) {
		writeError(w, http.StatusUnauthorized, ErrCodeBrokerDeregistered, err.Error(), nil)
		return
	}
	writeBrokerAuthError(w, err.Error())
}

// registrationLabels returns a copy of a registration request's non-reserved
// labels with scion.io/broker-type set to "external".
func registrationLabels(in map[string]string) map[string]string {
	out := make(map[string]string, len(in)+1)
	for k, v := range stripReservedBrokerLabels(in) {
		out[k] = v
	}
	out[store.BrokerTypeLabel] = store.BrokerTypeExternal
	return out
}

// reservedBrokerLabels are the Hub-managed label keys: only hub-internal
// code sets them, and a client-supplied value is dropped on registration
// and update.
var reservedBrokerLabels = []string{pluginBrokerLabel, store.BrokerRoleLabel, store.BrokerTypeLabel}

// isReservedBrokerLabel reports whether key is Hub-managed.
func isReservedBrokerLabel(key string) bool {
	for _, k := range reservedBrokerLabels {
		if key == k {
			return true
		}
	}
	return false
}

// stripReservedBrokerLabels returns labels without the hub-reserved keys
// (reservedBrokerLabels). nil stays nil.
func stripReservedBrokerLabels(in map[string]string) map[string]string {
	if in == nil {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		if isReservedBrokerLabel(k) {
			continue
		}
		out[k] = v
	}
	return out
}
