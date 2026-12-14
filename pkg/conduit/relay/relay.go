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

package relay

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"

	"github.com/GoogleCloudPlatform/scion/pkg/conduit"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/clock"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/registry"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/transport"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	conduitv1 "github.com/GoogleCloudPlatform/scion/proto/conduit/v1"
)

// Defaults.
const (
	// DefaultHeartbeatInterval is how often the relay refreshes its
	// relay_instances row (design §3.4: every 15s, stale after 60s).
	DefaultHeartbeatInterval = 15 * time.Second
	// DefaultRPCTimeout caps an internal relay RPC (design §3.5).
	DefaultRPCTimeout = 120 * time.Second
	// DefaultDeleteAttempts bounds the DeleteSessionCAS retries after a
	// session ends; ReapStaleSessions is the backstop beyond that.
	DefaultDeleteAttempts = 5
	// defaultDeleteBackoff is the first retry delay (doubling, capped at
	// maxDeleteBackoff).
	defaultDeleteBackoff = 200 * time.Millisecond
	maxDeleteBackoff     = 5 * time.Second
	// deleteTimeout bounds one DeleteSessionCAS attempt.
	deleteTimeout = 10 * time.Second
	// cleanupTimeout bounds the row cleanup of a refused or abandoned
	// admission, which runs detached from the (possibly expired)
	// handshake ctx.
	cleanupTimeout = 15 * time.Second
	// DefaultReconnectWindow is the GoAway.reconnect_after_ms the relay
	// sends with a planned close (supersede, drain, row reaped). It is the
	// jitter WINDOW (design v2.6 §3.3): the dialer draws its delay
	// uniformly from [0, reconnect_after_ms], so targets the relay ends
	// together do not redial in one synchronized wave. The relay does not
	// pre-jitter it (no double jitter).
	DefaultReconnectWindow = 5 * time.Second
	// LifetimeGoAwayLead is how long before a session's lifetime cap the
	// relay sends GoAway (design §3.3: at least 60s). The drain deadline
	// that follows is bounded by the cap, so every stream is closed with
	// 4503 before the platform ends the connection.
	LifetimeGoAwayLead = 60 * time.Second
	// minDrainDeadline is the shortest drain deadline the relay sends
	// when little time is left before the cap (a GoAway with no deadline
	// would fall back to the 30s default).
	minDrainDeadline = time.Millisecond
)

// Errors.
var (
	// ErrSuperseded is reported on Fatal when the registry says another
	// generation of this relay instance now owns the row
	// (registry.ErrRelaySuperseded). The relay has stopped serving: it
	// refuses new sessions and has sent GoAway to every live session. The
	// process must drain and exit (or build a new Relay and re-register).
	ErrSuperseded = errors.New("conduit relay: superseded by a newer generation; stopped serving")
	// ErrNotServing is returned by operations on a relay that has not
	// started or has stopped.
	ErrNotServing = errors.New("conduit relay: not serving")
)

// Principal is a target principal already authenticated by the hub at the
// HTTP layer (agent JWT, broker HMAC, user bearer). The Hello must match it.
// ProjectID, ExecScope, Agent and Incarnation are the hub's authoritative
// values (from the agent/broker row), not the dialer's claims. The
// endpoint_incarnation recorded on the row is decided by the policy in
// incarnation.go (AdmitAgentIncarnation / AdmitBrokerIncarnation).
type Principal struct {
	Kind      string // registry.PrincipalAgent | PrincipalBroker | PrincipalUser
	ID        string
	ProjectID string // agents: required; brokers and users: ""
	ExecScope string // "" = unscoped
	// Agent holds the agent row's launch_id and generation (agents only).
	Agent AgentIncarnationFacts
	// Incarnation is a broker's authoritative incarnation, if the hub
	// knows one; "" accepts the broker's presented process start id.
	Incarnation string
	// TokenRun, when set (agents only), is the run the session's
	// credential was issued for. See TokenRunBinding.
	TokenRun *TokenRunBinding
	// RPCHandler, when set, serves the session's inbound RPCs in place of
	// Config.Session.RPCHandler (the hub sets it for user sessions only).
	RPCHandler conduit.RPCHandler
	// SessionID, when set, is the id the session is admitted under in place
	// of a new one (Config.NewSessionID). A separate relay chooses it before
	// asking the hub to admit the dialer, so the hub binds its admission to
	// exactly this session.
	SessionID string
	// GrantKeys, when set, are this session's Welcome.grant_keys in place
	// of Config.GrantKeys (a separate relay gets them from the hub with the
	// admission).
	GrantKeys []*conduitv1.GrantKey
	// LifetimeCap, when above zero, is this session's lifetime cap. It
	// lowers Config.LifetimeCap and never raises it; with no relay cap
	// (Config.LifetimeCap 0) it is the session's cap. A separate relay
	// sets it from the trusted ingress lifetime cap header (design §3.9
	// "Source of the cap").
	LifetimeCap time.Duration
	// IngressInstance is the hub instance whose ingress proxied this
	// session's dial ("" for a direct dial). A separate relay sets it from
	// the trusted ingress instance header; it is held in relay memory only
	// and selects the sessions of a drain(ingress_instance) (design §3.9
	// "Drain through the proxy").
	IngressInstance string
}

// TokenRunBinding compares the run an agent's credential was issued for
// with the Hello's endpoint incarnation (the container's launch id).
type TokenRunBinding struct {
	// RunID is the credential's run ("" for a credential without one).
	RunID string
	// Enforce refuses a Hello that does not match RunID with 4401.
	// Without it a mismatch is only reported to OnMismatch.
	Enforce bool
	// OnMismatch, if set, is called once for a Hello that does not match,
	// with the endpoint incarnation the Hello presented.
	OnMismatch func(presented string)
}

// GrantKeySource returns the grant verification keys to publish in
// Welcome.grant_keys: every key still within not_after (contracts §3).
type GrantKeySource func(ctx context.Context) ([]*conduitv1.GrantKey, error)

// RefreshSession identifies the session an AuthRefresh arrived on: its
// id and the endpoint incarnation admission recorded for it.
type RefreshSession struct {
	SessionID           string
	EndpointIncarnation string
}

// RefreshFunc re-validates an in-band AuthRefresh credential for p on
// sess. An error closes the session with 4401 (or the
// *conduit.CloseError code).
type RefreshFunc func(ctx context.Context, p Principal, sess RefreshSession, ar *conduitv1.AuthRefresh) error

// Config configures a Relay.
type Config struct {
	// InstanceID is this relay's instance id (the hub's instance id for an
	// in-process relay). Required.
	InstanceID string
	// InternalEndpoint is the base URL (https://host:port, or http:// to a
	// loopback host: config.CheckRelayTransport) other relays use to reach
	// this relay's internal API. "" means unaddressable: allowed
	// only in single-node profiles; RequireSelfCheck refuses it.
	InternalEndpoint string
	// PublicEndpoint is optional (separate relay profiles).
	PublicEndpoint string
	// RequireSelfCheck makes Start fail unless the relay is addressable and
	// registry.SelfCheck passes (hosted-HA, design §3.9). Without it a
	// failed self-check is logged and the relay registers as unaddressable,
	// so no other node routes to it.
	RequireSelfCheck bool
	// Singleton marks a non-HA singleton relay (server.relay.singleton;
	// design §3.9 "Cloud Run singleton"): it registers the relay feature
	// singleton, retries its startup self-check for up to
	// SingletonSelfCheckBound before registering, and on every heartbeat
	// counts the other live rows sharing its internal endpoint
	// (SingletonEndpointPeers).
	Singleton bool
	// Registry is the conduit registry. Required.
	Registry *registry.Registry
	// Store is the registry's store (the one Registry wraps). Required:
	// admission reads a principal's raw rows (liveness and epoch currency
	// ignored) for the launch-id fallback fence.
	Store registry.Store
	// Session is the template for every accepted session. StreamHandler is
	// overridden (targets do not open streams toward the relay in Phase 1);
	// Interceptor is chained, not replaced.
	Session conduit.Config
	// GrantKeys supplies Welcome.grant_keys. Required: a target without
	// keys cannot verify grants, so admission fails closed if it errors.
	GrantKeys GrantKeySource
	// Refresh validates AuthRefresh. Nil refuses every refresh with 4401.
	Refresh RefreshFunc
	// PeerAuth authenticates internal API calls in both directions.
	// Required for InternalHandler and for the self-check probe.
	PeerAuth PeerAuth
	// HTTPClient performs the self-check probe and this relay's calls to
	// other relays (default: NewHopHTTPClientWithTimeout(nil, 10s), the
	// system roots). A given client is used without redirects
	// (hopClientWithoutRedirects); it is not modified.
	HTTPClient *http.Client
	// WSDialer dials internal stream hops to other relays (nil: gorilla
	// defaults). With TLS on the internal hop it carries the hop client
	// TLS configuration (NewHopWSDialer), as HTTPClient does
	// (NewHopHTTPClient).
	WSDialer *websocket.Dialer
	// HeartbeatInterval defaults to DefaultHeartbeatInterval.
	HeartbeatInterval time.Duration
	// LifetimeHint is sent as Welcome.lifetime_hint_s (0 = none). With a
	// LifetimeCap the hint is instead each session's time until its
	// lifetime GoAway.
	LifetimeHint time.Duration
	// LifetimeCap is the per-deployment lifetime cap of a session,
	// counted from the start of its handshake (0 = no cap). At
	// LifetimeCap-LifetimeGoAwayLead the relay marks the session draining
	// and sends GoAway{4503 relay_restart}. Every drain deadline the relay
	// sends (lifetime, shutdown, supersede) ends by the cap. Must exceed
	// LifetimeGoAwayLead.
	LifetimeCap time.Duration
	// JitterLifetimeCap, when set, maps LifetimeCap to the relay cap of
	// one session, called once per session at the start of Serve, so
	// sessions opened together do not all reach their cap together
	// (ptone/scion#5245). A principal's own cap is applied after it and
	// still only lowers the result. A result at or below
	// LifetimeGoAwayLead is ignored (LifetimeCap is used).
	JitterLifetimeCap func(time.Duration) time.Duration
	// DeleteAttempts bounds DeleteSessionCAS retries (default 5).
	DeleteAttempts int
	// RPCTimeout caps internal RPCs (default 120s).
	RPCTimeout time.Duration
	// Clock drives the relay's timers (default: Session.Clock, else real).
	// The registry keeps its own clock (registry.Config.Clock).
	Clock clock.Clock
	// NewSessionID generates session ids (default uuid v4).
	NewSessionID func() string
	// ReconnectWindow is GoAway.reconnect_after_ms on relay-initiated
	// planned closes: the window the dialer draws its redial delay from
	// (default DefaultReconnectWindow; negative: 0).
	ReconnectWindow time.Duration
	// Revalidate, when set, runs once a session is admitted and
	// registered locally (so a concurrent CloseSessionsOf either sees the
	// session or happened before this check). A non-nil error closes the
	// session with CloseUnauthenticated. It covers a principal removed
	// between the caller's pre-admission check and registration.
	Revalidate func(ctx context.Context, p Principal) error
	// OnBrokerIncarnationFlap, when set, is called when a broker session
	// is admitted with an incarnation this relay admitted for the broker
	// within BrokerIncarnationFlapWindow, after another one
	// (broker_incarnation.go). Diagnostic only.
	OnBrokerIncarnationFlap func(brokerID, incarnation string)
	// OnBrokerSessionsSuperseded, when set, is called with the number of
	// local sessions of a broker closed with 4409 superseded_incarnation
	// because a newer incarnation of the broker was admitted here.
	OnBrokerSessionsSuperseded func(brokerID string, closed int)
	// OnAgentSessionAdmitted, when set, is called after an agent session is
	// registered locally and passes Revalidate, with the agent ID and a copy
	// of the session's advertised RPC routes (ptone/scion#7881).
	OnAgentSessionAdmitted func(agentID string, rpcRoutes []string)
	// Logger defaults to slog.Default().
	Logger *slog.Logger
}

type relayState int

const (
	stateNew relayState = iota
	stateServing
	stateDraining
	stateStopped
)

// Relay is the in-process relay role.
type Relay struct {
	cfg Config
	log *slog.Logger
	clk clock.Clock

	// admitMu serializes SetAdmitting with itself and with ShutdownWith's
	// draining write so the relay row's draining flag is written in order
	// and a racing SetAdmitting(true) cannot clear draining after shutdown.
	admitMu sync.Mutex

	mu    sync.Mutex
	state relayState
	// paused refuses new admissions while the relay keeps running
	// (SetAdmitting).
	paused bool
	// drainingStale is set while the relay row's draining flag may not
	// match paused (its last write failed); SetAdmitting rewrites it.
	drainingStale bool

	gen      int64
	endpoint string // registered internal endpoint ("" if unaddressable)
	sessions map[string]*entry
	// pending holds admitted sessions whose Welcome may already be out but
	// that Serve has not registered yet (r2-F1): Local and GoAway wait for
	// them instead of reporting them unknown.
	pending map[string]*entry
	hbTimer clock.Timer
	killed  bool
	// stopped is closed when the state becomes stateStopped.
	stopped     chan struct{}
	stoppedOnce sync.Once
	// servingCtx is cancelled when the relay leaves stateServing (drain,
	// supersede, kill, or stop), aborting in-flight SetAdmitting store writes.
	servingCtx    context.Context
	servingCancel context.CancelFunc

	fatal     chan error
	fatalOnce sync.Once
	// wg tracks background store-writing operations (touch, heartbeat,
	// lifetimeGoAway, ingress drain marking, SetAdmitting, GoAway) and
	// serves tracks Serve calls (including the session-row delete after
	// the session ends). Both are only Added under mu while the state is
	// not stopped, and only waited on after the state became stopped, so
	// an Add never races a Wait. admits tracks Accept's discarded-admission
	// goroutines (conduit.Config.AdmitWG), passed only for tracked Serve
	// calls and waited on after serves.Wait().
	wg     sync.WaitGroup
	serves sync.WaitGroup
	admits sync.WaitGroup

	// singletonPeers is the count of other live, non-draining rows with
	// this singleton's internal endpoint at the last check.
	singletonPeers atomic.Int64

	// bridges tracks owner-side stream bridges (internal stream WS
	// handlers) so tests can prove none leak.
	bridges       sync.WaitGroup
	activeBridges atomic.Int64

	// hops tracks owner-side internal-hop stream splices (from OpenStream
	// through splice, excluding the trailing <-hop.linkClosed() wait) so
	// ShutdownWith/closeLate can wait for 4503 StreamClose frames on
	// internal hops to flush before returning. Added only under mu while
	// state == stateServing; waited on only after state left stateServing
	// (including from a concurrent ShutdownWith hitting closeLate while
	// state == stateDraining, which is safe by the same invariant).
	hops sync.WaitGroup

	// agentAdmitsLaunchID and agentAdmitsGeneration count the agent
	// sessions admitted by this relay, by incarnation source
	// (AgentSessionsAdmitted).
	agentAdmitsLaunchID   atomic.Uint64
	agentAdmitsGeneration atomic.Uint64
	// testHookAfterOpen runs after the target accepted a bridged stream
	// and before the late-accept check (test seam for the cancel race).
	testHookAfterOpen func(hop *wsStream)
	// testHookBeforeReady runs in Serve after Accept returned and before
	// the session is marked ready (the pipelined-StreamOpen race seam).
	testHookBeforeReady func()
	// testHookPendingWait runs in Local and GoAway when they start
	// waiting for a pending session (r2-F1 seam).
	testHookPendingWait func()
	// testHookAfterReady runs in Serve right after the session became
	// visible as ready (registered, readyCh closed), before Serve acts
	// on the relay state (the lifetime-arming seam).
	testHookAfterReady func()
	// testHookAfterDone runs in Serve once the session has ended, before
	// it leaves r.sessions, with its session id.
	testHookAfterDone func(sessionID string)

	// shutdownCap and shutdownCapSet hold the drain-deadline cap of a
	// capped Shutdown (ShutdownWith with ShutdownOptions.CapDrain), set
	// under mu when the drain begins and read by drainOptions.
	shutdownCap    time.Duration
	shutdownCapSet bool

	// brokerIncs remembers the incarnations admitted per broker, for the
	// flap report (broker_incarnation.go).
	brokerIncs brokerIncarnations
	// testHookBeforeIncarnationClose runs in CloseOlderIncarnationSessions
	// after the sessions were marked and counted, before they are closed
	// (the close-once seam). testHookAfterBrokerAdmission runs when a
	// broker session's admission step has finished, with its session id.
	testHookBeforeIncarnationClose func()
	testHookAfterBrokerAdmission   func(sessionID string)
}

// ActiveBridges returns the number of owner-side stream bridges running.
func (r *Relay) ActiveBridges() int64 { return r.activeBridges.Load() }

// entry is one live local session.
type entry struct {
	rec       registry.SessionRecord
	source    string // incarnation source (incarnation.go)
	principal Principal
	sess      conduit.LocalSession

	ready atomic.Bool // sess is set
	// readyCh is closed when the admission resolves: after sess is set
	// and the entry is registered, or when the session failed to start
	// (sess stays nil). pendingID is the session id under r.pending.
	readyCh   chan struct{}
	readyOnce sync.Once
	pendingID string
	touching  atomic.Bool // a TouchSession is in flight
	again     atomic.Bool // a pong arrived while touching (coalesced)
	// closeForbidden records that a user StreamOpen was refused before
	// sess was set; Serve closes the session with 4403 once it is.
	closeForbidden atomic.Bool
	// supersededClosed records that the session was closed because a newer
	// incarnation of its broker was admitted, so it is closed and counted
	// once (broker_incarnation.go).
	supersededClosed atomic.Bool
	// capAt is when the session reaches the lifetime cap (zero: no cap).
	// Set before the entry is registered; read-only afterwards.
	capAt time.Time
	// lifetime fires the lifetime GoAway (owned by Serve).
	lifetime clock.Timer
}

// New validates cfg and returns a Relay. Call Start before Serve.
func New(cfg Config) (*Relay, error) {
	if cfg.InstanceID == "" {
		return nil, errors.New("conduit relay: InstanceID is required")
	}
	if cfg.Registry == nil || cfg.Store == nil {
		return nil, errors.New("conduit relay: Registry and Store are required")
	}
	if cfg.GrantKeys == nil {
		return nil, errors.New("conduit relay: GrantKeys is required")
	}
	// Every relay profile registers its endpoint here, so this is the one
	// place the advertised endpoint meets the internal hop rule: other
	// relays and the hub ingress dial it as registered.
	if cfg.InternalEndpoint != "" {
		if err := config.CheckRelayTransport(cfg.InternalEndpoint); err != nil {
			return nil, fmt.Errorf("conduit relay: InternalEndpoint: %w", err)
		}
	}
	if cfg.LifetimeCap < 0 || (cfg.LifetimeCap > 0 && cfg.LifetimeCap <= LifetimeGoAwayLead) {
		return nil, fmt.Errorf("conduit relay: LifetimeCap %s must be 0 or longer than the %s GoAway lead", cfg.LifetimeCap, LifetimeGoAwayLead)
	}
	if cfg.HeartbeatInterval <= 0 {
		cfg.HeartbeatInterval = DefaultHeartbeatInterval
	}
	if cfg.DeleteAttempts <= 0 {
		cfg.DeleteAttempts = DefaultDeleteAttempts
	}
	if cfg.RPCTimeout <= 0 {
		cfg.RPCTimeout = DefaultRPCTimeout
	}
	if cfg.Clock == nil {
		cfg.Clock = cfg.Session.Clock
	}
	if cfg.Clock == nil {
		cfg.Clock = clock.Real()
	}
	if cfg.Session.Clock == nil {
		cfg.Session.Clock = cfg.Clock
	}
	if cfg.NewSessionID == nil {
		cfg.NewSessionID = uuid.NewString
	}
	if cfg.ReconnectWindow == 0 {
		cfg.ReconnectWindow = DefaultReconnectWindow
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = NewHopHTTPClientWithTimeout(nil, 10*time.Second)
	} else {
		cfg.HTTPClient = hopClientWithoutRedirects(cfg.HTTPClient)
	}
	servingCtx, servingCancel := context.WithCancel(context.Background())
	return &Relay{
		cfg:           cfg,
		log:           cfg.Logger.With("component", "conduit-relay", "relay_instance_id", cfg.InstanceID),
		clk:           cfg.Clock,
		sessions:      make(map[string]*entry),
		pending:       make(map[string]*entry),
		stopped:       make(chan struct{}),
		servingCtx:    servingCtx,
		servingCancel: servingCancel,
		fatal:         make(chan error, 1),
	}, nil
}

// InstanceID returns the relay's instance id.
func (r *Relay) InstanceID() string { return r.cfg.InstanceID }

// Generation returns the registered generation (0 before Start).
func (r *Relay) Generation() int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.gen
}

// InternalEndpoint returns the endpoint the relay registered ("" when
// unaddressable).
func (r *Relay) InternalEndpoint() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.endpoint
}

// Fatal delivers at most one error after which the relay no longer serves
// (ErrSuperseded). The hub treats it like a failed listener: drain and exit.
func (r *Relay) Fatal() <-chan error { return r.fatal }

// Start runs the startup sequence (design §3.4): self-check of the internal
// endpoint, RegisterRelay, SweepOwnOlderGenerations, then the heartbeat
// loop. The internal API must already be served at InternalEndpoint, since
// the self-check dials it. With RequireSelfCheck any failure is returned
// and the relay does not register (hosted-HA must exit non-zero).
func (r *Relay) Start(ctx context.Context) error {
	r.mu.Lock()
	if r.state != stateNew {
		r.mu.Unlock()
		return errors.New("conduit relay: Start called twice")
	}
	r.mu.Unlock()

	endpoint := r.cfg.InternalEndpoint
	if err := r.selfCheck(ctx, endpoint); err != nil {
		if r.cfg.Singleton {
			return fmt.Errorf("conduit relay %s: startup failed (non-HA singleton): %w", r.cfg.InstanceID, err)
		}
		if r.cfg.RequireSelfCheck {
			return fmt.Errorf("conduit relay %s: owner-addressability self-check failed (hosted-HA requires an addressable relay; set --internal-listen and an internal endpoint that reaches exactly this process): %w", r.cfg.InstanceID, err)
		}
		if endpoint != "" {
			r.log.Warn("Conduit relay self-check failed; registering as unaddressable, so no other node routes to this relay", "internal_endpoint", endpoint, "error", err)
		}
		endpoint = ""
	}
	gen, err := r.cfg.Registry.RegisterRelay(ctx, registry.RelayInstance{
		InstanceID:       r.cfg.InstanceID,
		InternalEndpoint: endpoint,
		PublicEndpoint:   r.cfg.PublicEndpoint,
		Features:         r.relayFeatures(),
	})
	if errors.Is(err, registry.ErrRelayFeaturesColumnMissing) {
		return fmt.Errorf("conduit relay %s: cannot register: %w (upgrade the hubs, which migrate the schema, before the relays)", r.cfg.InstanceID, registry.ErrRelayFeaturesColumnMissing)
	}
	if err != nil {
		return fmt.Errorf("conduit relay %s: register: %w", r.cfg.InstanceID, err)
	}
	if n, err := r.cfg.Registry.SweepOwnOlderGenerations(ctx, r.cfg.InstanceID, gen); err != nil {
		// Not fatal: the rows are already ineligible (relay_superseded)
		// and the reaper removes them.
		r.log.Warn("Conduit relay: sweeping older-generation sessions failed", "error", err)
	} else if n > 0 {
		r.log.Info("Conduit relay: swept sessions of an older generation", "count", n)
	}
	r.mu.Lock()
	r.gen, r.endpoint, r.state = gen, endpoint, stateServing
	r.mu.Unlock()
	if r.cfg.Singleton {
		r.log.Info("Conduit relay serving as a non-HA singleton", "generation", gen, "internal_endpoint", endpoint)
		r.checkSingletonPeers(ctx)
	} else {
		r.log.Info("Conduit relay serving", "generation", gen, "internal_endpoint", endpoint)
	}
	r.armHeartbeat()
	return nil
}

func (r *Relay) armHeartbeat() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.state != stateServing && r.state != stateDraining {
		return
	}
	r.hbTimer = r.clk.AfterFunc(r.cfg.HeartbeatInterval, r.heartbeat)
}

func (r *Relay) heartbeat() {
	r.mu.Lock()
	if r.killed || r.state == stateStopped || r.state == stateNew {
		r.mu.Unlock()
		return
	}
	gen := r.gen
	r.wg.Add(1)
	r.mu.Unlock()
	defer r.wg.Done()
	ctx, cancel := context.WithTimeout(context.Background(), r.cfg.HeartbeatInterval)
	err := r.cfg.Registry.HeartbeatRelay(ctx, r.cfg.InstanceID, gen)
	cancel()
	switch {
	case errors.Is(err, registry.ErrRelaySuperseded):
		r.supersede()
		return
	case err != nil:
		// Keep serving: if the outage outlasts RelayStaleAfter the
		// registry already treats our sessions as stale, so nobody
		// routes to them; the next successful beat restores them.
		r.log.Warn("Conduit relay heartbeat failed", "error", err)
	case r.cfg.Singleton:
		pctx, pcancel := context.WithTimeout(context.Background(), r.cfg.HeartbeatInterval)
		r.checkSingletonPeers(pctx)
		pcancel()
	}
	r.armHeartbeat()
}

// supersede stops serving after ErrRelaySuperseded (fail closed): no new
// sessions, GoAway to every live session (their rows are already
// ineligible), and ErrSuperseded on Fatal.
func (r *Relay) supersede() {
	r.mu.Lock()
	if r.state == stateStopped {
		r.mu.Unlock()
		return
	}
	r.markStoppedLocked()
	entries := r.snapshotLocked()
	r.mu.Unlock()
	r.log.Error("Conduit relay superseded by a newer generation of this instance; stopped serving")
	for _, e := range entries {
		_ = e.sess.GoAway(conduit.GoAwayOptions{Code: conduit.CloseRelayRestart, Reason: reason(ReasonRelayRestart, "relay superseded"), ReconnectAfter: r.reconnectAfter(), DrainDeadline: r.drainDeadlineFor(e)})
	}
	r.fatalOnce.Do(func() { r.fatal <- ErrSuperseded })
}

// drainOptions is the GoAway of a relay drain (Shutdown, or a session
// admitted while one began): GoAway reason draining, streams still open
// at the deadline closed with 4503 relay_restart, the deadline bounded by
// the session's lifetime cap.
//
// During a capped Shutdown (SIGTERM) the deadline is also cut to the cap,
// min(drain deadline, shutdown_grace - 2s); lifetime GoAways and
// uncapped Shutdowns are unaffected.
func (r *Relay) drainOptions(e *entry) conduit.GoAwayOptions {
	d := r.drainDeadlineFor(e)
	r.mu.Lock()
	capD, capSet := r.shutdownCap, r.shutdownCapSet
	r.mu.Unlock()
	if capSet && capD < d {
		d = capD
		if d <= 0 {
			// The cap clamps at 0, but a GoAway with DrainDeadline <= 0
			// means the 30s session default (session.GoAway), so a 0
			// cap is sent as the shortest deadline the relay sends
			// (minDrainDeadline, 1ms; design §3.3).
			d = minDrainDeadline
		}
	}
	return conduit.GoAwayOptions{
		Reason:         ReasonDraining,
		CloseReason:    ReasonRelayRestart,
		ReconnectAfter: r.reconnectAfter(),
		DrainDeadline:  d,
	}
}

// ShutdownGraceMargin is the part of the platform shutdown grace kept
// back from the SIGTERM drain deadline (design §3.3): the drain deadline
// is at most shutdown_grace - ShutdownGraceMargin.
const ShutdownGraceMargin = 2 * time.Second

// ShutdownDrainCap is the drain-deadline cap of a SIGTERM drain for the
// given platform shutdown grace: shutdown_grace - 2s, clamped at 0 (never
// negative).
func ShutdownDrainCap(grace time.Duration) time.Duration {
	return max(grace-ShutdownGraceMargin, 0)
}

// drainDeadlineFor is the drain deadline of a GoAway sent to e now: the
// session default (30s), cut short so that it never ends after e's
// lifetime cap.
func (r *Relay) drainDeadlineFor(e *entry) time.Duration {
	d := r.cfg.Session.DrainDeadline
	if d <= 0 {
		d = conduit.DefaultDrainDeadline
	}
	if !e.capAt.IsZero() {
		if left := e.capAt.Sub(r.clk.Now()); left < d {
			d = max(left, minDrainDeadline)
		}
	}
	return d
}

// armLifetime schedules e's lifetime GoAway, LifetimeGoAwayLead before
// its cap (at once if the handshake already used that time up).
func (r *Relay) armLifetime(e *entry) {
	if e.capAt.IsZero() {
		return
	}
	d := max(e.capAt.Add(-LifetimeGoAwayLead).Sub(r.clk.Now()), 0)
	e.lifetime = r.clk.AfterFunc(d, func() { r.lifetimeGoAway(e) })
}

// stopLifetime stops e's lifetime GoAway timer, if armed.
func (r *Relay) stopLifetime(e *entry) {
	if e.lifetime != nil {
		e.lifetime.Stop()
	}
}

// lifetimeGoAway hands e off before its lifetime cap: the row is marked
// draining (routing stops choosing it), then GoAway{4503 relay_restart}
// is sent with the reconnect window and a drain deadline that ends by
// the cap. A drain already under way is not extended (GoAway is sent
// once per session).
func (r *Relay) lifetimeGoAway(e *entry) {
	if !r.trackBackground() {
		return
	}
	defer r.wg.Done()
	select {
	case <-e.sess.Done():
		return
	default:
	}
	if e.sess.Info().Draining {
		return // a drain is already under way; its deadline stands
	}
	r.log.Info("Conduit session nearing its lifetime cap; sending GoAway",
		"session_id", e.rec.SessionID, "principal_kind", e.principal.Kind, "principal_id", e.principal.ID,
		"cap_at", e.capAt)
	// DrainDeadline 0: goAway computes it after the draining write, so a
	// slow registry cannot push the deadline past the cap.
	r.goAway(e, conduit.GoAwayOptions{
		Code:           conduit.CloseRelayRestart,
		Reason:         ReasonRelayRestart,
		ReconnectAfter: r.reconnectAfter(),
	})
}

// sessionLifetimeCap is a session's lifetime cap: the relay's cap,
// lowered (never raised) by the principal's; either 0 means none.
func sessionLifetimeCap(relayCap, principalCap time.Duration) time.Duration {
	switch {
	case principalCap <= 0:
		return relayCap
	case relayCap <= 0 || principalCap < relayCap:
		return principalCap
	}
	return relayCap
}

// sessionRelayCap is the relay's lifetime cap for one new session:
// Config.LifetimeCap, passed through Config.JitterLifetimeCap when both are
// set and the jittered value still exceeds LifetimeGoAwayLead.
func (r *Relay) sessionRelayCap() time.Duration {
	c := r.cfg.LifetimeCap
	if c <= 0 || r.cfg.JitterLifetimeCap == nil {
		return c
	}
	if j := r.cfg.JitterLifetimeCap(c); j > LifetimeGoAwayLead {
		return j
	}
	return c
}

// lifetimeHint is Welcome.lifetime_hint_s for e: with a cap, the whole
// seconds until its lifetime GoAway; otherwise Config.LifetimeHint.
func (r *Relay) lifetimeHint(e *entry) time.Duration {
	if e == nil || e.capAt.IsZero() {
		return r.cfg.LifetimeHint
	}
	return max(e.capAt.Add(-LifetimeGoAwayLead).Sub(r.clk.Now()), 0)
}

// reconnectAfter is the reconnect hint of a relay-initiated planned close:
// the jitter window itself (design v2.6 §3.3; the dialer draws the delay).
func (r *Relay) reconnectAfter() time.Duration {
	return max(r.cfg.ReconnectWindow, 0)
}

// markStoppedLocked moves to stateStopped (no Serve or touch is registered
// from now on, so serves and wg may be waited on). Caller holds mu.
func (r *Relay) markStoppedLocked() {
	r.state = stateStopped
	r.servingCancel()
	if r.hbTimer != nil {
		r.hbTimer.Stop()
	}
	r.stoppedOnce.Do(func() { close(r.stopped) })
}

func (r *Relay) snapshotLocked() []*entry {
	out := make([]*entry, 0, len(r.sessions))
	for _, e := range r.sessions {
		out = append(out, e)
	}
	return out
}

// Serve runs one target session on conn, already authenticated as p by the
// hub. It performs the conduit handshake (admission inserts the registry
// row), serves the session until it ends, then deletes the row (CAS,
// retried). It blocks for the life of the session and returns why it ended.
func (r *Relay) Serve(ctx context.Context, conn transport.Conn, p Principal) error {
	tracked := r.trackServe()
	if tracked {
		defer r.serves.Done()
	}
	e := &entry{principal: p, readyCh: make(chan struct{})}
	if lifetimeCap := sessionLifetimeCap(r.sessionRelayCap(), p.LifetimeCap); lifetimeCap > 0 {
		e.capAt = r.clk.Now().Add(lifetimeCap)
	}
	adm := &admitter{r: r, p: p, transport: conn.Transport(), e: e}
	// Whatever happens below, a pending entry never outlives Serve's
	// startup: resolvePending is a no-op once the entry is registered.
	defer r.failPending(e)
	cfg := r.cfg.Session
	if tracked {
		cfg.AdmitWG = &r.admits
	}
	cfg.Interceptor = chainInterceptor(r.touchOnPong(e), r.cfg.Session.Interceptor)
	cfg.StreamHandler = conduit.StreamHandlerFunc(func(_ context.Context, _ *conduitv1.StreamOpen, ps conduit.PendingStream) error {
		return r.refuseDialerStream(e, ps)
	})
	if p.RPCHandler != nil {
		cfg.RPCHandler = p.RPCHandler
	}
	if cfg.Logger == nil {
		cfg.Logger = r.log
	}
	sess, err := conduit.Accept(ctx, conn, cfg, adm)
	if err != nil {
		return err
	}
	ls, ok := sess.(conduit.LocalSession)
	if !ok { // cannot happen: Accept returns *session
		_ = sess.Close()
		return errors.New("conduit relay: accepted session is not local")
	}
	rec, source, ok := adm.admitted()
	if !ok {
		_ = ls.Close()
		return errors.New("conduit relay: session started without an admission record")
	}
	if h := r.testHookBeforeReady; h != nil {
		h()
	}
	e.rec, e.source, e.sess = rec, source, ls
	// Arm the lifetime GoAway before the session becomes visible (Local,
	// readyCh): a caller that sees the session and advances the clock
	// past the GoAway point must find the timer already armed.
	r.armLifetime(e)
	e.ready.Store(true)

	r.mu.Lock()
	if r.pending[rec.SessionID] == e {
		delete(r.pending, rec.SessionID)
	}
	r.sessions[rec.SessionID] = e
	// A broker session closes itself when r.sessions holds a live
	// higher-epoch session of another incarnation of its broker
	// (broker_incarnation.go). It leaves r.sessions at once, so Local never
	// returns it.
	selfClose := r.supersededAtRegistrationLocked(e)
	if selfClose {
		delete(r.sessions, rec.SessionID)
	}
	state, killed, paused := r.state, r.killed, r.paused
	r.mu.Unlock()
	e.readyOnce.Do(func() { close(e.readyCh) })
	if h := r.testHookAfterReady; h != nil {
		h()
	}
	switch {
	case killed:
		r.stopLifetime(e)
		_ = ls.Close()
	case selfClose:
		r.stopLifetime(e)
		r.closeSupersededAtRegistration(e)
	case e.closeForbidden.Load():
		// A user StreamOpen arrived before sess was set (pipelined
		// after the Hello); refuseDialerStream could not close it.
		r.stopLifetime(e)
		_ = ls.CloseWithCode(conduit.CloseForbidden, userStreamRefused)
	case state != stateServing || paused:
		// Drain, supersede or stopped admission began while this session was admitted.
		r.stopLifetime(e)
		r.goAway(e, r.drainOptions(e))
	default:
		if r.revalidate(ctx, e) {
			r.admittedAgent(e)
			r.admittedBroker(e)
		}
	}

	<-ls.Done()
	if h := r.testHookAfterDone; h != nil {
		h(rec.SessionID)
	}
	r.stopLifetime(e)

	r.mu.Lock()
	if r.sessions[rec.SessionID] == e {
		delete(r.sessions, rec.SessionID)
	}
	killed = r.killed
	r.mu.Unlock()
	if !killed {
		r.deleteRow(context.Background(), rec.SessionID, rec.RelayGeneration)
	}
	return ls.Err()
}

// revalidate runs Config.Revalidate for a newly registered session and
// closes it with CloseUnauthenticated when the check fails. Returns true
// when the session passed revalidation and remains admitted.
func (r *Relay) revalidate(ctx context.Context, e *entry) bool {
	if r.cfg.Revalidate == nil {
		return true
	}
	rctx, cancel := context.WithTimeout(ctx, r.cfg.RPCTimeout)
	defer cancel()
	if err := r.cfg.Revalidate(rctx, e.principal); err != nil {
		r.log.Info("conduit relay: session closed after admission: principal no longer valid",
			"session_id", e.rec.SessionID, "principal_kind", e.principal.Kind, "principal_id", e.principal.ID, "error", err)
		_ = e.sess.CloseWithCode(conduit.CloseUnauthenticated, ReasonUnauthenticated)
		return false
	}
	return true
}

// admittedAgent notifies Config.OnAgentSessionAdmitted once an agent session
// is registered locally and still open after revalidation (ptone/scion#7881).
func (r *Relay) admittedAgent(e *entry) {
	cb := r.cfg.OnAgentSessionAdmitted
	if cb == nil {
		return
	}
	rec := e.rec
	if rec.PrincipalKind != registry.PrincipalAgent || rec.PrincipalID == "" {
		return
	}
	select {
	case <-e.sess.Done():
		return
	default:
	}
	cb(rec.PrincipalID, slices.Clone(rec.Capabilities.RPC))
}

// trackBackground registers a background store-writing operation with wg
// unless the relay has stopped or been killed.
func (r *Relay) trackBackground() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.state == stateStopped || r.killed {
		return false
	}
	r.wg.Add(1)
	return true
}

// trackServe registers a Serve call with serves unless the relay has
// stopped (then admission refuses the session anyway).
func (r *Relay) trackServe() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.state == stateStopped || r.killed {
		return false
	}
	r.serves.Add(1)
	return true
}

// addPending records an admitted session (its row is inserted and its
// Welcome is about to be sent) until Serve registers it.
func (r *Relay) addPending(sessionID string, e *entry) {
	if e == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	e.pendingID = sessionID
	r.pending[sessionID] = e
}

// failPending resolves a pending entry whose session will not start
// (refused after the insert, Welcome discarded, Accept failed). Waiters in
// Local and GoAway then see the session as unknown. A no-op once the entry is
// registered.
func (r *Relay) failPending(e *entry) {
	if e == nil {
		return
	}
	r.mu.Lock()
	if e.pendingID != "" && r.pending[e.pendingID] == e {
		delete(r.pending, e.pendingID)
	}
	r.mu.Unlock()
	e.readyOnce.Do(func() { close(e.readyCh) })
}

var userStreamRefused = reason(ReasonForbidden, "user sessions may not open streams")

// refuseDialerStream handles a StreamOpen sent by a target. In Phase 1 only
// the relay opens streams (toward targets). A user session must never open
// a stream (design §3.10): the frame is refused and the session is closed
// with 4403. Agents and brokers get the stream refused with 4403.
func (r *Relay) refuseDialerStream(e *entry, ps conduit.PendingStream) error {
	if e.principal.Kind == registry.PrincipalUser {
		_ = ps.Reject(conduit.CloseForbidden, userStreamRefused)
		// The session may still be starting: Accept runs the read loop
		// before Serve sets e.sess. Record the refusal first, then check
		// ready; Serve sets ready, then checks the flag, so at least one
		// side closes (a second close is a no-op).
		e.closeForbidden.Store(true)
		if e.ready.Load() {
			go func() { _ = e.sess.CloseWithCode(conduit.CloseForbidden, userStreamRefused) }()
		}
		return nil
	}
	return ps.Reject(conduit.CloseForbidden, reason(ReasonForbidden, "targets may not open streams toward the relay"))
}

// touchOnPong returns an inbound interceptor that refreshes the session
// row's last_seen on every Pong (design §3.4: bumped on pong). It never
// blocks the read loop: the touch runs in a goroutine, at most one per
// session is in flight, and pongs arriving meanwhile are coalesced into one
// follow-up touch. registry.ErrSessionNotFound (row reaped or replaced)
// sends GoAway 4503 with the reconnect window so the target reconnects
// (the dialer jitters within it, so rows reaped together, e.g. after a long
// registry outage, do not redial together).
func (r *Relay) touchOnPong(e *entry) conduit.Interceptor {
	return func(dir conduit.Direction, f *conduitv1.Frame) []*conduitv1.Frame {
		if dir == conduit.Inbound && f.GetPong() != nil && e.ready.Load() {
			r.scheduleTouch(e)
		}
		return []*conduitv1.Frame{f}
	}
}

func (r *Relay) scheduleTouch(e *entry) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.state == stateStopped || r.killed {
		return
	}
	if !e.touching.CompareAndSwap(false, true) {
		e.again.Store(true)
		return
	}
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		for {
			e.again.Store(false)
			r.touch(e)
			e.touching.Store(false)
			// A pong that arrived during the touch is served by one more
			// touch, unless another goroutine has claimed it.
			if !e.again.Load() || !e.touching.CompareAndSwap(false, true) {
				return
			}
		}
	}()
}

func (r *Relay) touch(e *entry) {
	select {
	case <-e.sess.Done():
		return
	default:
	}
	ctx, cancel := context.WithTimeout(context.Background(), deleteTimeout)
	defer cancel()
	err := r.cfg.Registry.TouchSession(ctx, e.rec.SessionID)
	switch {
	case errors.Is(err, registry.ErrSessionNotFound):
		r.log.Warn("Conduit session row is gone (reaped or replaced); closing the session", "session_id", e.rec.SessionID)
		_ = e.sess.GoAway(conduit.GoAwayOptions{Code: conduit.CloseRelayRestart, Reason: reason(ReasonRelayRestart, "session no longer registered"), ReconnectAfter: r.reconnectAfter(), DrainDeadline: r.drainDeadlineFor(e)})
	case err != nil:
		r.log.Warn("Conduit session touch failed", "session_id", e.rec.SessionID, "error", err)
	}
}

// chainInterceptor runs first, then next on each frame first returns.
func chainInterceptor(first, next conduit.Interceptor) conduit.Interceptor {
	if next == nil {
		return first
	}
	return func(dir conduit.Direction, f *conduitv1.Frame) []*conduitv1.Frame {
		var out []*conduitv1.Frame
		for _, g := range first(dir, f) {
			out = append(out, next(dir, g)...)
		}
		return out
	}
}

// deleteRow deletes a session row this relay created, retrying with bounded
// backoff (DeleteSessionCAS is idempotent) until parent is done.
// ReapStaleSessions is the backstop if every attempt fails.
func (r *Relay) deleteRow(parent context.Context, sessionID string, gen int64) {
	backoff := defaultDeleteBackoff
	for attempt := 1; ; attempt++ {
		ctx, cancel := context.WithTimeout(parent, deleteTimeout)
		_, err := r.cfg.Registry.DeleteSessionCAS(ctx, sessionID, r.cfg.InstanceID, gen)
		cancel()
		if err == nil {
			return
		}
		if attempt >= r.cfg.DeleteAttempts || parent.Err() != nil {
			r.log.Warn("Conduit session row delete failed; the stale-session reaper will remove it", "session_id", sessionID, "attempts", attempt, "error", err)
			return
		}
		ch, stop := clock.After(r.clk, backoff)
		select {
		case <-ch:
		case <-parent.Done():
			stop()
			r.log.Warn("Conduit session row delete abandoned; the stale-session reaper will remove it", "session_id", sessionID, "attempts", attempt, "error", err)
			return
		}
		backoff = min(backoff*2, maxDeleteBackoff)
	}
}

// GoAway starts a planned drain of one local session: the row is marked
// draining first (so routing stops choosing it), then GoAway is sent. A
// session that was admitted but is not registered yet is waited for, as in
// Local, bounded by ctx and the handshake timeout. It returns
// registry.ErrSessionNotFound for a session this relay does not hold, and
// ctx.Err() when ctx ends first.
func (r *Relay) GoAway(ctx context.Context, sessionID string, opts conduit.GoAwayOptions) error {
	e, err := r.registered(ctx, sessionID)
	if err != nil {
		return err
	}
	if !r.trackBackground() {
		return ErrNotServing
	}
	defer r.wg.Done()
	r.goAway(e, opts)
	return nil
}

func (r *Relay) goAway(e *entry, opts conduit.GoAwayOptions) {
	ctx, cancel := context.WithTimeout(context.Background(), deleteTimeout)
	if err := r.markSessionDraining(ctx, e); err != nil {
		r.log.Warn("Conduit: marking session draining failed", "session_id", e.rec.SessionID, "error", err)
	}
	cancel()
	// The drain deadline never ends after the session's lifetime cap
	// (0 = the session default, bounded the same way).
	if limit := r.drainDeadlineFor(e); opts.DrainDeadline <= 0 || opts.DrainDeadline > limit {
		opts.DrainDeadline = limit
	}
	_ = e.sess.GoAway(opts)
}

// markSessionDraining marks e's row draining; a row that is already gone
// is not an error.
func (r *Relay) markSessionDraining(ctx context.Context, e *entry) error {
	if err := r.cfg.Registry.SetSessionDraining(ctx, e.rec.SessionID); err != nil && !errors.Is(err, registry.ErrSessionNotFound) {
		return err
	}
	return nil
}

// Local returns the live local session with sessionID, if this relay holds
// it, together with its registry record. A session that was admitted but
// is not registered yet (its Welcome may already have reached the target,
// so the registry already routes to it) is waited for, bounded by ctx and
// the handshake timeout, instead of being reported unknown.
func (r *Relay) Local(ctx context.Context, sessionID string) (conduit.LocalSession, registry.SessionRecord, bool) {
	if r.isKilled() {
		return nil, registry.SessionRecord{}, false
	}
	e, err := r.registered(ctx, sessionID)
	if err != nil || r.isKilled() {
		return nil, registry.SessionRecord{}, false
	}
	return e.sess, e.rec, true
}

func (r *Relay) isKilled() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.killed
}

// registered returns the registered entry for sessionID. A pending
// (admitted, not yet registered) session is waited for until Serve
// registers it or its admission fails, bounded by ctx and the handshake
// timeout. The wait holds no lock: Serve and failPending take r.mu to move
// the entry and only then close readyCh, so after readyCh the session
// table is rechecked under r.mu. It returns registry.ErrSessionNotFound
// for an unknown session, one whose admission failed or that did not
// register within the handshake timeout, and ctx.Err() when ctx ends first.
func (r *Relay) registered(ctx context.Context, sessionID string) (*entry, error) {
	r.mu.Lock()
	if e := r.sessions[sessionID]; e != nil {
		r.mu.Unlock()
		return e, nil
	}
	e := r.pending[sessionID]
	r.mu.Unlock()
	if e == nil {
		return nil, registry.ErrSessionNotFound
	}
	wait := r.cfg.Session.HandshakeTimeout
	if wait <= 0 {
		wait = conduit.DefaultHandshakeTimeout
	}
	timeout, stop := clock.After(r.clk, wait)
	defer stop()
	if h := r.testHookPendingWait; h != nil {
		h()
	}
	select {
	case <-e.readyCh:
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-timeout:
		return nil, registry.ErrSessionNotFound
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.sessions[sessionID] != e {
		return nil, registry.ErrSessionNotFound
	}
	return e, nil
}

// CloseSessionsOf closes every local session of the principal (agent
// deletion). Rows are deleted as each session ends.
//
// It reaches registered sessions only: a session that is admitted but not
// yet registered is not closed. A caller must therefore first make that
// session's post-registration Revalidate fail (for example by deleting the
// agent row, or by marking the broker session denied) before calling it,
// so a session registered afterwards closes on its own.
func (r *Relay) CloseSessionsOf(kind, id string, code uint32, reason string) int {
	r.mu.Lock()
	var hit []*entry
	for _, e := range r.sessions {
		if e.rec.PrincipalKind == kind && e.rec.PrincipalID == id {
			hit = append(hit, e)
		}
	}
	r.mu.Unlock()
	for _, e := range hit {
		_ = e.sess.CloseWithCode(code, reason)
	}
	return len(hit)
}

// NotifyGrantKeysChanged sends GrantKeysChanged on every live local session
// of a target (agent or broker) whose Hello advertised
// conduit.FeatureStreamRenewal (design v2.21.27 §3.5, Key-set freshness),
// and returns how many sessions it was queued on. The frame carries no
// keys. Queuing never waits on a session, so a session with a full outbound
// buffer (which is skipped and logged) does not delay the others.
func (r *Relay) NotifyGrantKeysChanged() int {
	r.mu.Lock()
	var targets []*entry
	for _, e := range r.sessions {
		if e.rec.PrincipalKind == registry.PrincipalAgent || e.rec.PrincipalKind == registry.PrincipalBroker {
			targets = append(targets, e)
		}
	}
	r.mu.Unlock()
	n := 0
	for _, e := range targets {
		if !slices.Contains(e.sess.Info().Capabilities.GetFeatures(), conduit.FeatureStreamRenewal) {
			continue
		}
		if err := e.sess.NotifyGrantKeysChanged(); err != nil {
			r.log.Warn("Conduit relay: GrantKeysChanged not queued", "session_id", e.rec.SessionID, "error", err)
			continue
		}
		n++
	}
	return n
}

// AgentSessionsAdmitted returns how many agent sessions this relay has
// admitted since it started, by incarnation source: IncarnationSourceLaunchID
// (the Hello presented the agent's launch id) and IncarnationSourceGeneration
// (the interim fallback for a Hello without one).
func (r *Relay) AgentSessionsAdmitted() map[string]uint64 {
	return map[string]uint64{
		IncarnationSourceLaunchID:   r.agentAdmitsLaunchID.Load(),
		IncarnationSourceGeneration: r.agentAdmitsGeneration.Load(),
	}
}

// countAgentAdmit records one admitted agent session with incarnation
// source src.
func (r *Relay) countAgentAdmit(src string) {
	switch src {
	case IncarnationSourceLaunchID:
		r.agentAdmitsLaunchID.Add(1)
	case IncarnationSourceGeneration:
		r.agentAdmitsGeneration.Add(1)
	}
}

// Sessions returns the number of live local sessions.
func (r *Relay) Sessions() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.sessions)
}

// Shutdown drains the relay: it refuses new sessions, marks its relay row
// draining, marks every session row of its generation draining in one
// batched write, run alongside the relay row write (both bounded by ctx
// and one store timeout), sends GoAway with the reconnect window to
// every session and waits, until ctx is done, for every session to end and
// every Serve call to finish deleting its row, so the caller may close the
// registry store once Shutdown returns nil. Sessions still live at the
// deadline, including ones admitted while the drain began, are closed with
// 4503 and ctx's error is returned; their row deletes continue in the
// background (the reaper is the backstop).
//
// Shutdown also waits when the relay already stopped serving on its own
// (superseded) or another Shutdown is draining it, so "returned nil" always
// means no relay goroutine still uses the store.
func (r *Relay) Shutdown(ctx context.Context) error {
	return r.ShutdownWith(ctx, ShutdownOptions{})
}

// ShutdownOptions adjust a Shutdown. The zero value is a plain Shutdown.
type ShutdownOptions struct {
	// CapDrain cuts the drain deadline of every GoAway this drain sends
	// to DrainCap (SIGTERM drain, design §3.3): min(drain deadline,
	// DrainCap). Without it the deadline is the usual one.
	CapDrain bool
	// DrainCap is the cap applied with CapDrain (see ShutdownDrainCap).
	DrainCap time.Duration
	// GoAwaysSent, when set, is called once GoAway has been sent to every
	// session the drain holds, before Shutdown waits for them to end. It
	// is called at once when the relay is not serving (never started,
	// stopped, or another Shutdown is already draining it).
	GoAwaysSent func()
}

// ShutdownWith is Shutdown with options; Shutdown(ctx) is
// ShutdownWith(ctx, ShutdownOptions{}).
func (r *Relay) ShutdownWith(ctx context.Context, opts ShutdownOptions) error {
	sent := func() {
		if opts.GoAwaysSent != nil {
			opts.GoAwaysSent()
		}
	}
	r.mu.Lock()
	switch r.state {
	case stateServing:
		r.state = stateDraining
		r.servingCancel()
		if opts.CapDrain {
			r.shutdownCap, r.shutdownCapSet = max(opts.DrainCap, 0), true
		}
		gen := r.gen
		entries := r.snapshotLocked()
		r.mu.Unlock()
		r.drain(ctx, gen, entries, sent)
		r.mu.Lock()
		r.markStoppedLocked()
		r.mu.Unlock()
	case stateNew:
		r.markStoppedLocked()
		r.mu.Unlock()
		sent()
	default:
		// Stopped already, or a concurrent Shutdown is draining (it marks
		// the relay stopped when its drain ends).
		r.mu.Unlock()
		sent()
	}
	select {
	case <-r.stopped:
	case <-ctx.Done():
		return r.closeLate(ctx)
	}
	// No Serve, hop, or background store writer is registered once stopped,
	// so waiting is safe. admits is waited on after serves so Accept has
	// returned for every tracked Serve before admits.Wait begins.
	done := make(chan struct{})
	go func() {
		r.serves.Wait()
		r.admits.Wait()
		r.hops.Wait()
		r.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return r.closeLate(ctx)
	}
}

// drain is Shutdown's planned part: relay row draining, every session row
// of this generation draining in one batched write (so routing stops
// choosing them), GoAway to every session, then wait for the sessions to
// end (bounded by ctx). The two store writes run concurrently and share
// one deadline, so a registry outage delays the GoAways by at most one
// store timeout; failures are logged.
func (r *Relay) drain(ctx context.Context, gen int64, entries []*entry, sent func()) {
	dctx, cancel := context.WithTimeout(ctx, deleteTimeout)
	stopBound := r.boundCappedDrainWrites(len(entries), cancel)
	var writes sync.WaitGroup
	writes.Add(2)
	go func() {
		defer writes.Done()
		r.admitMu.Lock()
		defer r.admitMu.Unlock()
		if err := r.cfg.Registry.SetRelayDraining(dctx, r.cfg.InstanceID, gen, true); err != nil {
			r.log.Warn("Conduit relay: marking relay draining failed", "error", err)
		}
	}()
	go func() {
		defer writes.Done()
		if _, err := r.cfg.Registry.SetRelaySessionsDraining(dctx, r.cfg.InstanceID, gen); err != nil {
			r.log.Warn("Conduit relay: marking sessions draining failed", "sessions", len(entries), "error", err)
		}
	}()
	writes.Wait()
	stopBound()
	cancel()
	for _, e := range entries {
		_ = e.sess.GoAway(r.drainOptions(e))
	}
	sent()
	for _, e := range entries {
		select {
		case <-e.sess.Done():
		case <-ctx.Done():
			return
		}
	}
}

// drainSendMargin is the time kept back from a capped (SIGTERM) drain's
// deadline cap for sending the GoAways: the drain waits for its registry
// writes for at most the cap less this margin (and never beyond
// deleteTimeout), then sends the GoAways.
const drainSendMargin = 500 * time.Millisecond

// boundCappedDrainWrites bounds the registry writes of a capped (SIGTERM)
// drain, which already end at deleteTimeout, to the drain-deadline cap
// less drainSendMargin as well, on the relay clock: a slow registry then
// cannot hold the GoAways past the platform's shutdown grace. At the bound
// cancel runs (the writes give up) and a warning is logged. The returned
// func stops the bound once the writes are done. An uncapped drain is not
// bounded further (a no-op func).
func (r *Relay) boundCappedDrainWrites(sessions int, cancel context.CancelFunc) func() {
	r.mu.Lock()
	capD, capSet := r.shutdownCap, r.shutdownCapSet
	r.mu.Unlock()
	if !capSet {
		return func() {}
	}
	bound := min(deleteTimeout, capD-drainSendMargin)
	if bound <= 0 {
		// shutdown_grace of 2.5s or less: the bound is 0, so the registry
		// writes are cancelled and the GoAways go out at once (1ms deadline).
		r.log.Warn("Conduit relay: shutdown grace leaves no time for registry writes; sending GoAway without them",
			"drain_cap", capD, "sessions", sessions)
		cancel()
		return func() {}
	}
	t := r.clk.AfterFunc(bound, func() {
		r.log.Warn("Conduit relay: registry writes of the SIGTERM drain did not finish in time; sending GoAway without them",
			"bound", bound, "sessions", sessions)
		cancel()
	})
	return func() { t.Stop() }
}

// closeLateFlushTimeout bounds how long closeLate waits for the sessions it
// just closed to flush their 4503 GoAway/close frames (and for active
// internal-hop splices to flush their 4503 StreamClose frames to peer hubs)
// before ShutdownWith returns. 500ms fits inside the process shutdown unwind
// window (teardownFlushGrace = 1s) for normal graces while leaving room for
// remaining teardown and preventing a stalled peer socket from hanging exit.
// For very small shutdown_grace values (< ~2s), the hub's exitWaitEnd unwind
// window is shorter than 500ms and becomes the binding bound.
const closeLateFlushTimeout = 500 * time.Millisecond

// trackHop registers an active owner-side internal-hop splice while the relay
// is serving. Returning false means the relay has already started draining or
// stopped, so no new Add can race closeLate's or ShutdownWith's Wait.
func (r *Relay) trackHop() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.state != stateServing {
		return false
	}
	r.hops.Add(1)
	return true
}

// closeLate closes the sessions still live at Shutdown's deadline and waits
// (bounded by closeLateFlushTimeout on r.clk) for their 4503 frames and any
// active internal-hop splices to flush before returning.
func (r *Relay) closeLate(ctx context.Context) error {
	r.mu.Lock()
	late := r.snapshotLocked()
	r.mu.Unlock()
	for _, e := range late {
		_ = e.sess.CloseWithCode(conduit.CloseRelayRestart, reason(ReasonRelayRestart, "drain deadline"))
	}
	r.waitLateFlush(late)
	if len(late) > 0 {
		r.log.Warn("Conduit relay: drain deadline reached; closed the remaining sessions", "sessions", len(late))
	}
	return ctx.Err()
}

// waitLateFlush waits (bounded by closeLateFlushTimeout on r.clk) for late
// sessions and active owner-side internal-hop splices to flush their 4503
// frames. Waiting on e.sess.Done() is sufficient for the session half:
// session.closeAfterFlush closes Done from the GoAway{4503} frame's sent
// callback—after the GoAway frame carrying 4503 has been written to the wire
// (even though before conn.Close sends the WebSocket close control frame).
func (r *Relay) waitLateFlush(late []*entry) {
	flushed := make(chan struct{})
	go func() {
		for _, e := range late {
			<-e.sess.Done()
		}
		r.hops.Wait()
		close(flushed)
	}()
	fire, stop := clock.After(r.clk, closeLateFlushTimeout)
	defer stop()
	select {
	case <-flushed:
	case <-fire:
	}
}

// Kill simulates a crash (test seam for 1v and fault tests): the heartbeat
// stops, every local session is dropped without deleting its row and the
// internal API answers 503. The rows stay until the reaper removes them.
func (r *Relay) Kill() {
	r.mu.Lock()
	r.killed = true
	r.markStoppedLocked()
	entries := r.snapshotLocked()
	r.mu.Unlock()
	for _, e := range entries {
		_ = e.sess.Close()
	}
}

func (r *Relay) serving() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.state == stateServing && !r.killed
}

// admissionState returns the generation and the state admission sees (a
// killed relay reports stateStopped; a paused one stateDraining).
func (r *Relay) admissionState() (int64, relayState) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.killed {
		return r.gen, stateStopped
	}
	if r.paused && r.state == stateServing {
		return r.gen, stateDraining
	}
	return r.gen, r.state
}

// Admitting reports whether the relay admits new sessions.
func (r *Relay) Admitting() bool {
	_, st := r.admissionState()
	return st == stateServing
}

// SetAdmitting stops or resumes admission while the relay keeps running
// (design §3.9: the conduit experiment turned off at run time). Stopping
// refuses new sessions (4503 draining), marks the relay row draining so no
// hub picks this relay, and drains every open session with GoAway; the
// sessions end by their drain deadline. Resuming admits again and clears
// the row's draining flag. It is a no-op when nothing changes, unless the
// last draining flag write failed: then the flag is written again.
func (r *Relay) SetAdmitting(admitting bool) {
	r.admitMu.Lock()
	r.mu.Lock()
	if r.state != stateServing || r.killed {
		r.mu.Unlock()
		r.admitMu.Unlock()
		return
	}
	changed := r.paused != !admitting
	if !changed && !r.drainingStale {
		r.mu.Unlock()
		r.admitMu.Unlock()
		return
	}
	r.paused = !admitting
	gen := r.gen
	var entries []*entry
	if changed && !admitting {
		entries = r.snapshotLocked()
	}
	r.wg.Add(1)
	r.mu.Unlock()
	defer r.wg.Done()

	ctx, cancel := context.WithTimeout(r.servingCtx, deleteTimeout)
	err := r.cfg.Registry.SetRelayDraining(ctx, r.cfg.InstanceID, gen, !admitting)
	cancel()
	r.mu.Lock()
	// A failed write is retried by the next call, changed or not.
	r.drainingStale = err != nil
	r.mu.Unlock()
	if err != nil {
		r.log.Warn("Conduit: updating the relay row's draining flag failed; retried on the next admission update", "admitting", admitting, "error", err)
	}
	r.admitMu.Unlock()
	if !changed {
		return
	}
	if admitting {
		r.log.Info("Conduit relay admission resumed")
		return
	}
	r.log.Info("Conduit relay admission stopped; draining open sessions", "sessions", len(entries))
	for _, e := range entries {
		r.goAway(e, r.drainOptions(e))
	}
}

// evictObsoleteLaunchRows deletes the agent's non-draining launch_id rows
// that are no longer epoch-current (see admitter.recheckFallback), so the
// relays holding them close the sessions and the launch container
// reconnects. Errors are logged: the launch session then stays
// unroutable until it reconnects or its row is reaped.
func (r *Relay) evictObsoleteLaunchRows(ctx context.Context, p Principal) {
	cur, ok := launchIncarnation(p.Agent)
	if !ok {
		return
	}
	ps, err := r.cfg.Store.ListPrincipalSessions(ctx, registry.PrincipalAgent, p.ID)
	if err != nil {
		r.log.Warn("Conduit: reading launch sessions to evict failed", "principal_id", p.ID, "error", err)
		return
	}
	for _, v := range ps.Sessions {
		s := v.Session
		if !isLaunchRow(s, cur.Value) || registry.EpochCurrent(ps, s) {
			continue
		}
		if _, err := r.cfg.Registry.DeleteSessionCAS(ctx, s.SessionID, s.RelayInstanceID, s.RelayGeneration); err != nil {
			r.log.Warn("Conduit: evicting an epoch-obsolete launch session failed", "session_id", s.SessionID, "error", err)
			continue
		}
		r.log.Info("Conduit: evicted a launch session made epoch-obsolete by a refused fallback admission; it will reconnect",
			"session_id", s.SessionID, "principal_id", p.ID, "relay_instance_id", s.RelayInstanceID)
	}
}

// InstanceID returns this process's relay instance id: the configured id,
// else POD_NAME, else the host name plus a random per-process suffix (a
// random id when there is no host name). Two live processes must never
// share an id: a relay start supersedes any relay registered under the
// same id.
func InstanceID(configured string) string {
	if configured != "" {
		return configured
	}
	if pod := os.Getenv("POD_NAME"); pod != "" {
		return pod
	}
	suffix := strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	if h, err := os.Hostname(); err == nil && h != "" {
		return h + "-" + suffix
	}
	return uuid.NewString()
}
