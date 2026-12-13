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

// Package metadata implements a GCE compute metadata server emulator.
// It runs as an in-process HTTP server within sciontool, providing GCP
// identity to agents via the standard metadata endpoint format.
package metadata

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/log"
	"github.com/GoogleCloudPlatform/scion/pkg/transportauth"
)

const (
	// defaultMaxCachedIDTokens bounds the in-memory per-audience identity token
	// cache so workloads that vary audiences cannot grow memory unboundedly.
	defaultMaxCachedIDTokens = 128

	// idTokenRefreshMargin is the safety margin before a cached identity token's
	// expiry after which the emulator refreshes it from the Hub.
	idTokenRefreshMargin = 60 * time.Second

	// defaultIDTokenTTL is the fallback TTL when a returned identity token is
	// not a parseable JWT with an exp claim (e.g. unit-test stubs).
	defaultIDTokenTTL = 55 * time.Minute

	// hubFetchTimeout bounds detached leader fetches so a short-timeout client
	// disconnect does not abort an in-flight Hub fetch shared with followers.
	hubFetchTimeout = 15 * time.Second
)

// Config holds configuration for the metadata server.
type Config struct {
	// Mode is "assign" or "block".
	Mode string
	// Port is the local port to listen on (default: 18380).
	Port int
	// BindAddress is the IP address to bind the listener to. Defaults to
	// "127.0.0.1" when empty. On Cloud Run Instances the emulator must bind
	// the launcher's link-local address so sandboxes can reach it; set to
	// "link-local" to auto-discover, or to an explicit IPv4 address.
	//
	// Security: the emulator does not authenticate callers (§4.11 S5).
	// Never bind "0.0.0.0" — it exposes credential minting to every peer
	// on the network. The guard test TestBindAddress_Never0000 enforces this.
	BindAddress string
	// SAEmail is the service account email (required for assign mode).
	SAEmail string
	// ProjectID is the GCP project ID.
	ProjectID string
	// HubURL is the Hub endpoint for token brokering.
	HubURL string
	// AuthToken is the agent's SCION_AUTH_TOKEN for Hub authentication.
	// Deprecated: Use TokenFunc for dynamic token retrieval.
	AuthToken string
	// TokenFunc, if set, is called to get the current auth token.
	// This allows the metadata server to pick up refreshed tokens.
	// If nil, the static AuthToken field is used.
	TokenFunc func() string
	// NetworkMode is the container network mode (e.g. "host").
	// When "host", iptables interception is skipped to avoid leaking
	// redirect rules into the host's network namespace.
	NetworkMode string
	// InterceptionRequired is set when the runtime requires metadata
	// interception (InterceptionEnvVar is InterceptionRequired).
	InterceptionRequired bool
	// InterceptionSource records how metadata interception is installed
	// (InterceptionSourceEnvVar). When InterceptionSourceRuntime, the
	// runtime installs the rules in the container's network namespace
	// via a setup container and sciontool verifies them by probe.
	InterceptionSource string

	// FetchGCPToken, if set, is called to obtain a GCP access token from the
	// Hub instead of making a direct HTTP call. This allows the metadata
	// server to use the hub client's OIDC transport and correct auth headers.
	// If nil, the server falls back to direct HTTP requests.
	FetchGCPToken func(ctx context.Context, scopes []string) (*GCPAccessTokenResponse, error)

	// FetchGCPIdentityToken, if set, is called to obtain a GCP identity
	// token from the Hub. Same motivation as FetchGCPToken.
	FetchGCPIdentityToken func(ctx context.Context, audience string) (string, error)
}

// InterceptionEnvVar, InterceptionSourceEnvVar and their values mirror
// pkg/runtime/common.go, which the Docker/Podman runtime sets when metadata
// interception is enabled.
const (
	InterceptionEnvVar        = "SCION_METADATA_INTERCEPTION"
	InterceptionRequired      = "required"
	InterceptionSourceEnvVar  = "SCION_METADATA_INTERCEPTION_SOURCE"
	InterceptionSourceRuntime = "runtime"
)

// ErrInterceptionUnavailable is returned by Start when InterceptionRequired is
// set and the metadata interception could not be installed.
var ErrInterceptionUnavailable = errors.New("metadata interception unavailable")

// Hub-visible refusal messages when required metadata protection cannot be
// established. Pinned verbatim by cmd/sciontool/commands'
// TestMetadataProtectionRefusalText_Golden and asserted by
// pkg/sciontool/netcap's container_test.go.
const (
	// ProtectionUnavailableRefusal is reported when required metadata
	// protection cannot be set up or verified in the container.
	ProtectionUnavailableRefusal = "agent start refused: the configured metadata protection could not be set up in this container (metadata_protection_unavailable). Verify the broker and agent image versions match (use a broker build that supports runtime-managed interception) and host capabilities are available, or set the metadata mode to passthrough explicitly to opt out."

	// InterceptionMarkerMissingRefusal is reported when interception is
	// required, the runtime-managed source marker is missing or unrecognized,
	// and the legacy in-container fallback cannot run.
	InterceptionMarkerMissingRefusal = "agent start refused: metadata interception version skew (metadata_interception_marker_missing): the broker and agent image disagree on who installs metadata interception. Upgrade the broker to a build that supports runtime-managed interception or use a matching agent image, or set the metadata mode to passthrough explicitly to opt out."
)

const (
	modeBlock       = "block"
	modeAssign      = "assign"
	modePassthrough = "passthrough"

	maxRestarts         = 3
	healthCheckInterval = 30 * time.Second
	healthCheckTimeout  = 2 * time.Second
	healthFailThreshold = 3
)

// ConfigFromEnv reads metadata server configuration from environment variables.
// Returns nil when no metadata server should run.
//
// The mode is resolved against an explicit allow-list rather than tested for
// emptiness, because "the variable is absent" and "the variable holds something
// we do not recognise" call for opposite responses and the old os.Getenv form
// could not tell them apart:
//
//   - absent: no metadata server. Nothing configured one.
//   - passthrough: no metadata server, as a recognised decision. The agent is
//     meant to reach the real GCE metadata server, and the way to arrange that
//     is to not start a sidecar that would redirect away from it.
//   - block / assign: run, as before.
//   - anything else, including present-but-empty: run in block mode and log
//     loudly. An unrecognised mode is corruption, and the safe reading of
//     corruption on this particular control is "deny", not "do nothing" —
//     doing nothing leaves the container on the host's compute identity.
//
// Passthrough has to be named here rather than left to the default arm. The
// broker sets SCION_METADATA_MODE=passthrough on both the create path
// (start_context.go) and the start/restart path (the hub injects it verbatim
// into resolvedEnv, httpdispatcher.go) — treating that value as corruption
// would put a passthrough agent into block mode, severing the metadata access
// it is supposed to have.
func ConfigFromEnv() *Config {
	rawMode, present := os.LookupEnv("SCION_METADATA_MODE")
	if !present {
		return nil
	}

	var mode string
	switch rawMode {
	case modeBlock, modeAssign:
		mode = rawMode
	case modePassthrough:
		return nil
	default:
		// This arm delivers most of block, but not all of it, and the gap is
		// worth knowing about. It is only reachable when something other than
		// the broker populated the environment — the broker now rejects unknown
		// modes upstream with a 400 — and in that case
		// agent.hasMetadataInterception is false, so the container gets no
		// NET_ADMIN and setupIPTablesRedirect fails (non-fatally). The SA
		// endpoints below still return 403, so no credential leaks; but traffic
		// to 169.254.169.254 is not intercepted. Treat this as damage control
		// for a malformed environment, not as a hard block guarantee.
		log.Error("metadata: unrecognised SCION_METADATA_MODE %q — falling back to %q. "+
			"Valid modes are %q, %q, %q.",
			rawMode, modeBlock, modeBlock, modeAssign, modePassthrough)
		mode = modeBlock
	}

	port := 18380
	if p := os.Getenv("SCION_METADATA_PORT"); p != "" {
		_, _ = fmt.Sscanf(p, "%d", &port)
	}

	hubURL := os.Getenv("SCION_HUB_ENDPOINT")
	if hubURL == "" {
		hubURL = os.Getenv("SCION_HUB_URL")
	}

	return &Config{
		Mode:        mode,
		Port:        port,
		BindAddress: os.Getenv("SCION_METADATA_BIND_ADDRESS"),
		SAEmail:     os.Getenv("SCION_METADATA_SA_EMAIL"),
		ProjectID:   os.Getenv("SCION_METADATA_PROJECT_ID"),
		HubURL:      hubURL,
		AuthToken:   os.Getenv("SCION_AUTH_TOKEN"),
		NetworkMode: os.Getenv("SCION_NETWORK_MODE"),

		InterceptionRequired: os.Getenv(InterceptionEnvVar) == InterceptionRequired,
		InterceptionSource:   os.Getenv(InterceptionSourceEnvVar),
	}
}

// StartFailureIsFatal reports whether a Start error must stop the agent
// start (fail closed) rather than let the harness run without the emulator:
//
//   - an unavailable required interception always;
//   - any failure in assign mode, in any network mode;
//   - any failure in block mode outside host networking.
//
// Block mode under host networking is the exception: every agent on the host
// shares one loopback, so only the first block-mode emulator can bind the
// port, and the others fall through to an emulator that also denies identity
// requests (assign is refused under host networking by the broker).
func (c Config) StartFailureIsFatal(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrInterceptionUnavailable) {
		return true
	}
	if c.Mode == modeAssign {
		return true
	}
	return c.NetworkMode != "host"
}

// Server is the metadata HTTP server.
type Server struct {
	config         Config
	resolvedBindIP string // resolved bind IP from config.BindAddress; set by Start()
	srv            *http.Server
	client         *http.Client

	// Token cache
	mu          sync.RWMutex
	cachedToken *GCPAccessTokenResponse
	// Identity token cache (keyed by audience)
	idTokenMu      sync.RWMutex
	cachedIDTokens map[string]*cachedIDToken
	maxIDTokens    int

	// Singleflight for access token fetches
	fetchMu       sync.Mutex
	fetchInFlight bool
	fetchDone     chan struct{}
	fetchErr      error

	// Singleflight for identity token fetches: the done channel of the
	// in-flight fetch for each audience, guarded by idFetchMu.
	idFetchMu sync.Mutex
	idFetches map[string]chan struct{}

	cancel context.CancelFunc
	// lnMu guards srv, ln, boundAddr, boundPort, and stopped. srv and ln are
	// the HTTP server and listener currently serving (installed by Start or a
	// health-check restart, always under lnMu); Stop shuts srv down and closes
	// ln. stopped is set by Stop so that neither Start nor a restart installs
	// a server afterwards. Read srv through currentSrv.
	lnMu      sync.Mutex
	ln        net.Listener
	boundAddr string
	boundPort int
	serveDone chan struct{}
	serveWG   sync.WaitGroup
	stopped   bool
	stopOnce  sync.Once

	healthMu         sync.Mutex
	runCtx           context.Context
	healthLoopActive bool
	healthLoopGen    uint64
	restartCount     int
	abandoned        bool

	shutdownToken     string
	shutdownTokenPath string
	probePath         string
	probeToken        string

	// Hub refusals of the access token and of identity tokens (refusal.go),
	// and the shared 429 rate-limit backoff window.
	accessRefusal *refusalState
	idRefusal     *refusalState
	rateLimit     *rateLimitState
	// now, if set, replaces time.Now for the refusal windows (tests).
	now func() time.Time
	// afterRefusalCheck, if set, runs in the token handlers between the
	// first refusal check and the singleflight lock (tests).
	afterRefusalCheck func()
	// afterFollowerJoin, if set, runs in handleIdentityToken when a request
	// has joined another request's in-flight fetch for its audience, just
	// before it waits (tests).
	afterFollowerJoin func(audience string)
}

// authToken returns the current auth token, preferring the dynamic TokenFunc
// over the static AuthToken field.
func (s *Server) authToken() string {
	if s.config.TokenFunc != nil {
		return s.config.TokenFunc()
	}
	return s.config.AuthToken
}

// GCPAccessTokenResponse is the response from a GCP access token fetch.
type GCPAccessTokenResponse struct {
	AccessToken string    `json:"access_token"`
	ExpiresIn   int       `json:"expires_in"`
	TokenType   string    `json:"token_type"`
	FetchedAt   time.Time `json:"-"`
}

type cachedIDToken struct {
	Token     string
	FetchedAt time.Time
	ExpiresAt time.Time
}

// activeServer tracks the most recently started Server in this process so that
// a new Start() call can forcefully close a stale listener without relying on
// an HTTP endpoint (which may not exist on older binaries).
var (
	activeServerMu sync.Mutex
	activeServer   *Server
)

// resolveBindAddress returns the IP address the server should listen on.
// Priority:
//   - "link-local": auto-discover the host's IPv4 link-local address (169.254.0.0/16).
//   - explicit IP: use as-is (but reject "0.0.0.0" — see §4.11 S5).
//   - empty: default to "127.0.0.1".
func resolveBindAddress(raw string) (string, error) {
	switch raw {
	case "":
		return "127.0.0.1", nil
	case "link-local":
		addr, err := DiscoverLinkLocalAddress()
		if err != nil {
			return "", fmt.Errorf("metadata bind: %w", err)
		}
		return addr, nil
	case "0.0.0.0":
		return "", fmt.Errorf("metadata bind: refusing to bind 0.0.0.0 — " +
			"the emulator does not authenticate callers (§4.11 S5)")
	default:
		return raw, nil
	}
}

// DiscoverLinkLocalAddress enumerates the host's network interfaces and
// returns an IPv4 link-local address (169.254.0.0/16). When exactly one is
// found it is returned directly. When multiple are found, candidates outside
// 169.254.169.0/24 (the GCP metadata subnet) are preferred, then the
// numerically lowest IP is selected. It returns an error only when no
// link-local address is found.
func DiscoverLinkLocalAddress() (string, error) {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return "", fmt.Errorf("enumerating interfaces: %w", err)
	}

	_, linkLocalNet, _ := net.ParseCIDR("169.254.0.0/16")

	var found []string
	for _, a := range addrs {
		ipStr := a.String()
		// InterfaceAddrs returns CIDR notation (e.g. "169.254.8.1/20").
		ip, _, err := net.ParseCIDR(ipStr)
		if err != nil {
			// Try as bare IP (shouldn't happen, but be safe).
			ip = net.ParseIP(ipStr)
		}
		if ip == nil {
			continue
		}
		ip = ip.To4()
		if ip == nil {
			continue // skip IPv6
		}
		if linkLocalNet.Contains(ip) {
			found = append(found, ip.String())
		}
	}

	return selectLinkLocalAddress(found)
}

// metadataNet is 169.254.169.0/24 — the subnet containing the GCP metadata
// server (169.254.169.254). No collision has been observed, but placing hub
// traffic on an address in this /24 invites untested interactions with
// GCE_METADATA_HOST, the metadata emulator, and platform iptables rules.
// This is precautionary, not measured.
var metadataNet = func() *net.IPNet {
	_, n, _ := net.ParseCIDR("169.254.169.0/24")
	return n
}()

// selectLinkLocalAddress picks one address from the candidate list.
// It returns an error when the list is empty. When multiple addresses are
// present, it prefers candidates outside the GCP metadata /24 and sorts
// by numeric IP value within that preference.
func selectLinkLocalAddress(found []string) (string, error) {
	switch len(found) {
	case 0:
		return "", fmt.Errorf("no IPv4 link-local address (169.254.0.0/16) found on any interface")
	case 1:
		return found[0], nil
	default:
		// Multiple link-local addresses found. On Cloud Run Instances, all of
		// them reach the launcher from inside a sandbox (measured: every
		// 169.254.x.x on the launcher returns HTTP 200 against 0.0.0.0).
		// Any deterministic choice is safe. We prefer addresses outside
		// 169.254.169.0/24 (precautionary — no collision observed, but that
		// /24 contains the GCP metadata server and we avoid untested
		// interactions), then sort by numeric IP value for stability.
		sort.Slice(found, func(i, j int) bool {
			iIP := net.ParseIP(found[i]).To4()
			jIP := net.ParseIP(found[j]).To4()
			iMeta := metadataNet.Contains(iIP)
			jMeta := metadataNet.Contains(jIP)
			if iMeta != jMeta {
				return !iMeta // prefer non-metadata-adjacent
			}
			return bytes.Compare(iIP, jIP) < 0
		})
		log.Info("Multiple link-local addresses found %v; selecting %s", found, found[0])
		return found[0], nil
	}
}

// New creates a new metadata server.
func New(cfg Config) *Server {
	var probePathBuf, probeTokenBuf [32]byte
	if _, err := rand.Read(probePathBuf[:]); err != nil {
		panic(fmt.Sprintf("metadata: generate probe path: %v", err))
	}
	if _, err := rand.Read(probeTokenBuf[:]); err != nil {
		panic(fmt.Sprintf("metadata: generate probe token: %v", err))
	}
	return &Server{
		config:         cfg,
		client:         &http.Client{Timeout: 10 * time.Second},
		cachedIDTokens: make(map[string]*cachedIDToken),
		maxIDTokens:    defaultMaxCachedIDTokens,
		idFetches:      make(map[string]chan struct{}),
		accessRefusal:  newRefusalState(),
		idRefusal:      newRefusalState(),
		rateLimit:      newRateLimitState(),
		probePath:      "/" + hex.EncodeToString(probePathBuf[:]),
		probeToken:     hex.EncodeToString(probeTokenBuf[:]),
	}
}

// ProbePath returns the per-boot random path that the server answers with
// HTTP 200 OK and the per-boot probe token in every mode without requiring
// Metadata-Flavor. Used by sciontool init to verify that the metadata
// redirect reaches this emulator before starting any workload.
func (s *Server) ProbePath() string {
	return s.probePath
}

// ProbeToken returns the per-boot random token returned in the body of the
// probe endpoint. Used by sciontool init to verify that the probe response
// came from this emulator instance.
func (s *Server) ProbeToken() string {
	return s.probeToken
}

// Addr returns the bound listener address (host:port) after Start binds a
// listener, or "" if no listener has been bound.
func (s *Server) Addr() string {
	s.lnMu.Lock()
	defer s.lnMu.Unlock()
	return s.boundAddr
}

// listenPort returns the actual bound port if a listener has been bound,
// falling back to the configured port.
func (s *Server) listenPort() int {
	s.lnMu.Lock()
	defer s.lnMu.Unlock()
	if s.boundPort != 0 {
		return s.boundPort
	}
	return s.config.Port
}

func (s *Server) buildMux() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/", s.handleRoot)
	mux.HandleFunc("/computeMetadata/v1/", s.handleMetadata)
	mux.HandleFunc("/_scion/shutdown", s.handleShutdown)
	if s.probePath != "" {
		mux.HandleFunc(s.probePath, s.handleProbe)
	}
	return s.requireMetadataFlavor(mux)
}

func (s *Server) handleProbe(w http.ResponseWriter, r *http.Request) {
	if s.probePath == "" || r.URL.Path != s.probePath {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/plain")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, s.probeToken)
}

// Start starts the metadata server in the background. Returns immediately.
// If the port is already in use (e.g. a stale metadata server from a previous
// init cycle), Start attempts to gracefully shut it down and retry.
func (s *Server) Start(ctx context.Context) error {
	// A stopped server never starts again: refuse before binding or
	// installing any interception, so there is nothing to undo.
	if s.isStopped() {
		return errStartAfterStop
	}

	ctx, cancel := context.WithCancel(ctx)
	s.cancel = cancel

	bindIP, err := resolveBindAddress(s.config.BindAddress)
	if err != nil {
		cancel()
		return err
	}
	s.resolvedBindIP = bindIP
	addr := fmt.Sprintf("%s:%d", bindIP, s.config.Port)

	ln, err := listenTCP("tcp", addr)
	if err != nil && errors.Is(err, syscall.EADDRINUSE) {
		log.Info("Metadata server port %d already in use, attempting to reclaim", s.config.Port)

		// Primary: forcefully close a stale server in this process via the
		// package-level reference. This is reliable regardless of which
		// binary version started the old server.
		activeServerMu.Lock()
		prev := activeServer
		activeServerMu.Unlock()
		var prevSrv *http.Server
		if prev != nil {
			prevSrv = prev.currentSrv()
		}
		if prevSrv != nil {
			log.Info("Forcefully closing previous metadata server instance")
			_ = prevSrv.Close()
		} else {
			// Fallback: try the HTTP shutdown endpoint (cross-process or
			// the package-level reference was lost).
			s.shutdownExisting()
		}

		for attempt := 1; attempt <= 3; attempt++ {
			time.Sleep(time.Duration(attempt) * 250 * time.Millisecond)
			ln, err = listenTCP("tcp", addr)
			if err == nil {
				log.Info("Reclaimed metadata server port %d after %d retries", s.config.Port, attempt)
				break
			}
			if !errors.Is(err, syscall.EADDRINUSE) {
				break
			}
		}
	}
	if err != nil {
		cancel()
		return fmt.Errorf("metadata server listen: %w", err)
	}

	if tcpAddr, ok := ln.Addr().(*net.TCPAddr); ok {
		s.lnMu.Lock()
		s.boundPort = tcpAddr.Port
		s.boundAddr = tcpAddr.String()
		s.lnMu.Unlock()
		addr = tcpAddr.String()
	}

	if err := s.ensureShutdownToken(); err != nil {
		cancel()
		_ = ln.Close()
		return fmt.Errorf("metadata server shutdown token: %w", err)
	}

	srv := &http.Server{
		Addr:    addr,
		Handler: s.buildMux(),
	}
	if startBeforeServeHook != nil {
		startBeforeServeHook(s)
	}
	// Backstop for a Stop that lands between the entry check and here:
	// setServing then refuses and closes ln, and Start unwinds.
	serveDone, ok := s.setServing(ln, srv)
	if !ok {
		cancel()
		if rmErr := os.Remove(s.shutdownTokenPath); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			log.Debug("Failed to remove metadata shutdown token file %s: %v", s.shutdownTokenPath, rmErr)
		}
		return errStartAfterStop
	}

	// Track this server so a future Start() can forcefully close it.
	activeServerMu.Lock()
	activeServer = s
	activeServerMu.Unlock()

	go func() {
		defer s.serveWG.Done()
		defer close(serveDone)
		log.Info("Metadata server started on %s (mode=%s)", addr, s.config.Mode)
		if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
			log.Error("Metadata server error: %v", err)
		}
	}()

	// Start proactive refresh if in assign mode
	if s.config.Mode == modeAssign {
		go s.proactiveRefreshLoop(ctx)
	}

	s.healthMu.Lock()
	s.runCtx = ctx
	s.startHealthCheckLoopLocked(ctx)
	s.healthMu.Unlock()

	go func() {
		<-ctx.Done()
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer shutdownCancel()
		if cur := s.currentSrv(); cur != nil {
			_ = cur.Shutdown(shutdownCtx)
		}
	}()

	return nil
}

// Seams for tests: the iptables helpers need root and NET_ADMIN, and
// listenTCP lets tests observe listener close ordering deterministically.
var (
	runSetupIPTablesRedirect  = setupIPTablesRedirect
	runSetupMetadataBlock     = setupMetadataBlock
	runSetupIPv6MetadataBlock = setupIPv6MetadataBlock
	runNetnsHasIPv6           = NetnsHasIPv6
	listenTCP                 = net.Listen
)

// Stop gracefully shuts down the server, closes the listener, and waits for
// all serving goroutines to exit before returning. The background goroutine
// handles iptables cleanup separately.
//
// Stop is idempotent: only the first call does anything, so sciontool init
// can stop the server from a deferred call on every return path and again
// on normal shutdown.
func (s *Server) Stop() {
	s.stopOnce.Do(s.stop)
}

// errStartAfterStop and errRestartAfterStop are returned by Start and by a
// health-check restart on a server that has been stopped.
var (
	errStartAfterStop   = errors.New("metadata server: Start after Stop")
	errRestartAfterStop = errors.New("metadata server stopped; not restarting")
)

// startBeforeServeHook, when non-nil, runs in Start after the listener and
// interception are in place and just before setServing. Tests only: it
// lets a test land a Stop exactly between Start's entry check and its
// setServing backstop.
var startBeforeServeHook func(*Server)

// setServing installs srv and ln as what Stop must shut down and registers one
// serving goroutine in serveWG. If Stop has already run, it closes ln instead
// and returns (nil, false).
func (s *Server) setServing(ln net.Listener, srv *http.Server) (chan struct{}, bool) {
	s.lnMu.Lock()
	defer s.lnMu.Unlock()
	if s.stopped {
		_ = ln.Close()
		return nil, false
	}
	done := make(chan struct{})
	s.ln, s.srv, s.serveDone = ln, srv, done
	s.serveWG.Add(1)
	return done, true
}

// currentSrv returns the HTTP server currently installed, or nil.
func (s *Server) currentSrv() *http.Server {
	s.lnMu.Lock()
	defer s.lnMu.Unlock()
	return s.srv
}

// isStopped reports whether Stop has run.
func (s *Server) isStopped() bool {
	s.lnMu.Lock()
	defer s.lnMu.Unlock()
	return s.stopped
}

func (s *Server) stop() {
	s.lnMu.Lock()
	s.stopped = true
	ln, srv := s.ln, s.srv
	s.lnMu.Unlock()

	activeServerMu.Lock()
	if activeServer == s {
		activeServer = nil
	}
	activeServerMu.Unlock()

	// Close the listener and drain connections immediately so the port is
	// released before the caller proceeds. The context-cancellation goroutine
	// still runs for iptables cleanup; http.Server.Shutdown is safe to call
	// more than once.
	if srv != nil {
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = srv.Shutdown(shutdownCtx)
		shutdownCancel()
	}
	// http.Server.Shutdown closes only the listeners Serve has already
	// registered. Start runs Serve in a goroutine, so a Stop that follows
	// Start closely can run before Serve registers the listener; close it
	// here so the port is always released before Stop returns. Shutdown
	// runs first, so a Serve that starts late sees the server shutting down
	// and returns ErrServerClosed. net.ErrClosed only means Serve already
	// closed it.
	if ln != nil {
		if err := ln.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			log.Warn("Metadata server: closing listener: %v", err)
		}
	}
	// Wait for all Serve goroutines to exit so the listener socket has been
	// fully closed and no serving goroutine outlives Stop.
	s.serveWG.Wait()
	if s.shutdownTokenPath != "" {
		if err := os.Remove(s.shutdownTokenPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			log.Debug("Failed to remove metadata shutdown token file %s: %v", s.shutdownTokenPath, err)
		}
	}

	if s.cancel != nil {
		s.cancel()
	}
}

// shutdownExisting tries to shut down an existing metadata server on the port
// by sending a POST to its /_scion/shutdown endpoint. This handles the case
// where a stale server from a previous init cycle holds the port.
func (s *Server) shutdownExisting() {
	bindIP := s.resolvedBindIP
	if bindIP == "" {
		bindIP = "127.0.0.1"
	}
	client := &http.Client{Timeout: 2 * time.Second}
	url := fmt.Sprintf("http://%s:%d/_scion/shutdown", bindIP, s.config.Port)
	req, err := http.NewRequest(http.MethodPost, url, nil)
	if err != nil {
		return
	}
	req.Header.Set("Metadata-Flavor", "Google")
	token, err := readShutdownToken(shutdownTokenPath(s.config.Port))
	if err != nil {
		log.Debug("Could not read metadata shutdown token for port %d: %v", s.config.Port, err)
		return
	}
	req.Header.Set("X-Scion-Shutdown-Token", strings.TrimSpace(string(token)))
	resp, err := client.Do(req)
	if err != nil {
		log.Debug("Could not reach existing metadata server for shutdown: %v", err)
		return
	}
	_ = resp.Body.Close()
	log.Info("Sent shutdown request to existing metadata server on port %d (status=%d)", s.config.Port, resp.StatusCode)
}

// handleShutdown handles POST /_scion/shutdown requests, allowing a new
// metadata server instance to reclaim the port from a stale server.
func (s *Server) handleShutdown(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.shutdownToken == "" || r.Header.Get("X-Scion-Shutdown-Token") != s.shutdownToken {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}
	log.Info("Shutdown requested via /_scion/shutdown, stopping metadata server")
	w.WriteHeader(http.StatusOK)
	_, _ = fmt.Fprint(w, "shutting down")
	go func() {
		time.Sleep(50 * time.Millisecond)
		s.Stop()
	}()
}

func shutdownTokenPath(port int) string {
	return filepath.Join(os.TempDir(), fmt.Sprintf("scion-metadata-shutdown-%d.token", port))
}

func (s *Server) ensureShutdownToken() error {
	if s.shutdownToken != "" {
		return nil
	}
	tokenBytes := make([]byte, 32)
	if _, err := rand.Read(tokenBytes); err != nil {
		return err
	}
	s.shutdownToken = hex.EncodeToString(tokenBytes)
	s.shutdownTokenPath = shutdownTokenPath(s.listenPort())
	return writeShutdownToken(s.shutdownTokenPath, s.shutdownToken)
}

// shutdownTokenMaxBytes bounds readShutdownToken's read: the token is a
// fixed-length hex string plus a newline, so anything this long already
// isn't the file writeShutdownToken produces.
const shutdownTokenMaxBytes = 256

func (s *Server) probeHealth() bool {
	bindIP := s.resolvedBindIP
	if bindIP == "" {
		bindIP = "127.0.0.1"
	}
	client := &http.Client{Timeout: healthCheckTimeout}
	resp, err := client.Get(fmt.Sprintf("http://%s:%d/", bindIP, s.listenPort()))
	if err != nil {
		return false
	}
	_ = resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

func (s *Server) isAbandoned() bool {
	s.healthMu.Lock()
	defer s.healthMu.Unlock()
	return s.abandoned
}

func (s *Server) startHealthCheckLoopLocked(ctx context.Context) {
	if s.healthLoopActive || ctx == nil {
		return
	}
	s.healthLoopActive = true
	s.healthLoopGen++
	gen := s.healthLoopGen
	go func() {
		defer func() {
			s.healthMu.Lock()
			if s.healthLoopGen == gen {
				s.healthLoopActive = false
			}
			s.healthMu.Unlock()
		}()
		s.healthCheckLoop(ctx, gen)
	}()
}

func (s *Server) healthCheckLoop(ctx context.Context, gen uint64) {
	select {
	case <-time.After(5 * time.Second):
	case <-ctx.Done():
		return
	}

	ticker := time.NewTicker(healthCheckInterval)
	defer ticker.Stop()

	consecutiveFailures := 0

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.healthMu.Lock()
			if s.abandoned {
				if s.healthLoopGen == gen {
					s.healthLoopActive = false
				}
				s.healthMu.Unlock()
				return
			}
			s.healthMu.Unlock()
			if s.probeHealth() {
				consecutiveFailures = 0
				continue
			}
			consecutiveFailures++
			log.Error("Metadata server health check failed (%d/%d)",
				consecutiveFailures, healthFailThreshold)

			if consecutiveFailures >= healthFailThreshold {
				log.Error("Metadata server unresponsive after %d probes, attempting restart",
					consecutiveFailures)
				if err := s.restartHTTP(ctx); err != nil {
					log.Error("Metadata server restart failed: %v", err)
				} else {
					log.Info("Metadata server restarted successfully")
				}
				consecutiveFailures = 0
			}
		}
	}
}

// ResetIfAbandoned recovers the metadata server when it has entered the
// abandoned state after exhausting automatic restarts. It restarts the HTTP
// listener, clears the abandoned flag, restart counter, cached credentials,
// and backoff windows, and ensures the health-check loop is running again.
//
// When the server is not abandoned, ResetIfAbandoned is a no-op so a healthy
// server is left undisturbed.
func (s *Server) ResetIfAbandoned() error {
	s.healthMu.Lock()
	defer s.healthMu.Unlock()

	if !s.abandoned {
		return nil
	}

	if err := s.rebindHTTPLocked("auth reset recovery"); err != nil {
		return err
	}

	s.abandoned = false
	s.restartCount = 0

	s.mu.Lock()
	s.cachedToken = nil
	s.mu.Unlock()

	s.idTokenMu.Lock()
	clear(s.cachedIDTokens)
	s.idTokenMu.Unlock()

	s.accessRefusal.succeeded()
	s.idRefusal.succeeded()
	s.rateLimit.succeeded()

	s.startHealthCheckLoopLocked(s.runCtx)
	log.Info("Metadata server recovered from abandoned state")
	return nil
}

func (s *Server) restartHTTP(ctx context.Context) error {
	s.healthMu.Lock()
	defer s.healthMu.Unlock()

	if s.abandoned {
		return fmt.Errorf("metadata server abandoned after %d restart failures", maxRestarts)
	}

	s.restartCount++
	if s.restartCount > maxRestarts {
		s.abandoned = true
		log.Error("Metadata server restart limit reached (%d), abandoning", maxRestarts)
		return fmt.Errorf("restart limit reached")
	}

	restartAttempt := s.restartCount
	if err := s.rebindHTTPLocked(fmt.Sprintf("attempt %d/%d", restartAttempt, maxRestarts)); err != nil {
		return err
	}

	go func() {
		select {
		case <-time.After(60 * time.Second):
			s.healthMu.Lock()
			if s.restartCount == restartAttempt {
				s.restartCount = 0
				log.Debug("Metadata server restart counter reset (stable for 60s)")
			}
			s.healthMu.Unlock()
		case <-ctx.Done():
		}
	}()

	return nil
}

// rebindHTTPLocked tears down the current HTTP server/listener (if any), binds
// a fresh listener on the server's address, starts serving, and verifies the
// immediate health probe. Caller must hold s.healthMu.
func (s *Server) rebindHTTPLocked(reason string) error {
	s.lnMu.Lock()
	oldSrv, oldLn, oldDone := s.srv, s.ln, s.serveDone
	s.lnMu.Unlock()
	if oldSrv != nil {
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = oldSrv.Shutdown(shutdownCtx)
		shutdownCancel()
	}
	if oldLn != nil {
		_ = oldLn.Close()
	}
	if oldDone != nil {
		<-oldDone
	}

	bindIP := s.resolvedBindIP
	if bindIP == "" {
		bindIP = "127.0.0.1"
	}
	addr := fmt.Sprintf("%s:%d", bindIP, s.listenPort())
	// Check stopped, bind and install under one hold of lnMu, so a Stop
	// either runs first (and the restart binds nothing) or runs after the
	// new listener is installed (and closes it).
	s.lnMu.Lock()
	if s.stopped {
		s.lnMu.Unlock()
		return errRestartAfterStop
	}
	ln, err := listenTCP("tcp", addr)
	if err != nil {
		s.lnMu.Unlock()
		return fmt.Errorf("restart listen: %w", err)
	}
	if tcpAddr, ok := ln.Addr().(*net.TCPAddr); ok {
		s.boundPort = tcpAddr.Port
		s.boundAddr = tcpAddr.String()
		addr = tcpAddr.String()
	}
	srv := &http.Server{
		Addr:    addr,
		Handler: s.buildMux(),
	}
	serveDone := make(chan struct{})
	s.ln, s.srv, s.serveDone = ln, srv, serveDone
	s.serveWG.Add(1)
	s.lnMu.Unlock()

	go func() {
		defer s.serveWG.Done()
		defer close(serveDone)
		log.Info("Metadata server restarted on %s (%s)", addr, reason)
		if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
			log.Error("Metadata server error after restart: %v", err)
		}
	}()

	time.Sleep(100 * time.Millisecond)
	if !s.probeHealth() {
		return fmt.Errorf("restarted server failed immediate health check")
	}

	return nil
}

func (s *Server) requireMetadataFlavor(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Health check at root and the per-boot redirect probe do not require
		// the Metadata-Flavor header.
		if r.URL.Path == "/" || (s.probePath != "" && r.URL.Path == s.probePath) {
			next.ServeHTTP(w, r)
			return
		}

		if r.Header.Get("Metadata-Flavor") != "Google" {
			http.Error(w, "Missing Metadata-Flavor:Google header.", http.StatusForbidden)
			return
		}
		w.Header().Set("Metadata-Flavor", "Google")
		next.ServeHTTP(w, r)
	})
}

func (s *Server) handleRoot(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/" {
		w.Header().Set("Metadata-Flavor", "Google")
		_, _ = fmt.Fprint(w, "OK")
		return
	}
	http.NotFound(w, r)
}

func (s *Server) handleMetadata(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/computeMetadata/v1/")

	switch {
	case path == "" || path == "/":
		_, _ = fmt.Fprint(w, "project/\ninstance/\n")

	case path == "project/project-id":
		_, _ = fmt.Fprint(w, s.config.ProjectID)

	case path == "project" || path == "project/":
		_, _ = fmt.Fprint(w, "project-id\nnumeric-project-id\n")

	case path == "project/numeric-project-id":
		_, _ = fmt.Fprint(w, "0")

	case path == "instance" || path == "instance/":
		_, _ = fmt.Fprint(w, "service-accounts/\n")

	case path == "instance/service-accounts/" || path == "instance/service-accounts":
		s.handleServiceAccountList(w, r)

	case strings.HasPrefix(path, "instance/service-accounts/"):
		s.handleServiceAccount(w, r, strings.TrimPrefix(path, "instance/service-accounts/"))

	default:
		http.NotFound(w, r)
	}
}

// isRecursive returns true if the request has ?recursive=true (case-insensitive value).
func isRecursive(r *http.Request) bool {
	return strings.EqualFold(r.URL.Query().Get("recursive"), "true")
}

func (s *Server) handleServiceAccountList(w http.ResponseWriter, r *http.Request) {
	// Allow-list: assign is the only mode that has a service account to serve.
	// The previous `== modeBlock` test denied one known value and served
	// everything else, so an unrecognised mode returned SA metadata built from
	// an unpopulated config.
	if s.config.Mode != modeAssign {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}

	if isRecursive(r) {
		w.Header().Set("Content-Type", "application/json")
		result := map[string]interface{}{
			"default": s.serviceAccountInfo("default"),
		}
		if s.config.SAEmail != "" {
			result[s.config.SAEmail] = s.serviceAccountInfo(s.config.SAEmail)
		}
		_ = json.NewEncoder(w).Encode(result)
		return
	}

	_, _ = fmt.Fprintf(w, "default/\n%s/\n", s.config.SAEmail)
}

// serviceAccountInfo returns the recursive JSON representation of a service account.
func (s *Server) serviceAccountInfo(account string) map[string]interface{} {
	aliases := []string{}
	if account == "default" {
		aliases = []string{"default"}
	}
	return map[string]interface{}{
		"email":   s.config.SAEmail,
		"scopes":  []string{"https://www.googleapis.com/auth/cloud-platform"},
		"aliases": aliases,
	}
}

func (s *Server) handleServiceAccount(w http.ResponseWriter, r *http.Request, path string) {
	// Parse: {account}/{action}
	parts := strings.SplitN(path, "/", 2)
	account := parts[0]
	action := ""
	if len(parts) > 1 {
		action = parts[1]
	}

	// Validate account
	if account != "default" && account != s.config.SAEmail {
		http.NotFound(w, r)
		return
	}

	// Allow-list — see handleServiceAccountList. This endpoint additionally
	// vends tokens, so serving on an unrecognised mode was the more serious
	// half of the same defect.
	if s.config.Mode != modeAssign {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}

	switch action {
	case "email":
		_, _ = fmt.Fprint(w, s.config.SAEmail)

	case "scopes":
		scopes := "https://www.googleapis.com/auth/cloud-platform"
		_, _ = fmt.Fprint(w, scopes)

	case "token":
		s.handleToken(w, r)

	case "identity":
		s.handleIdentityToken(w, r)

	case "":
		if isRecursive(r) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(s.serviceAccountInfo(account))
			return
		}
		// List endpoints for this account
		_, _ = fmt.Fprint(w, "email\nscopes\ntoken\nidentity\n")

	default:
		http.NotFound(w, r)
	}
}

func (s *Server) serveCachedToken(w http.ResponseWriter) bool {
	body, ok := s.peekCachedToken()
	if ok {
		writeCachedToken(w, body)
	}
	return ok
}

// peekCachedToken reads the cached access token without writing a response:
// the response body, and whether the token has more than 60 s left.
func (s *Server) peekCachedToken() (map[string]interface{}, bool) {
	s.mu.RLock()
	cached := s.cachedToken
	s.mu.RUnlock()

	if cached == nil {
		return nil, false
	}
	elapsed := time.Since(cached.FetchedAt)
	remaining := time.Duration(cached.ExpiresIn)*time.Second - elapsed
	if remaining <= 60*time.Second {
		return nil, false
	}
	return map[string]interface{}{
		"access_token": cached.AccessToken,
		"expires_in":   int(remaining.Seconds()),
		"token_type":   cached.TokenType,
	}, true
}

func writeCachedToken(w http.ResponseWriter, body map[string]interface{}) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(body)
}

func (s *Server) handleToken(w http.ResponseWriter, r *http.Request) {
	if s.serveCachedToken(w) {
		return
	}
	if s.serveRefusal(w, s.accessRefusal) {
		return
	}
	if s.serveRateLimit(w) {
		return
	}
	if s.afterRefusalCheck != nil {
		s.afterRefusalCheck()
	}

	// Singleflight: collapse concurrent fetches into one Hub request
	s.fetchMu.Lock()
	if s.fetchInFlight {
		done := s.fetchDone
		s.fetchMu.Unlock()
		<-done
		if s.serveCachedToken(w) {
			return
		}
		if s.serveRefusal(w, s.accessRefusal) {
			return
		}
		if s.serveRateLimit(w) {
			return
		}
		http.Error(w, "token generation failed", http.StatusBadGateway)
		return
	}
	// A request that passed the checks above before the previous leader
	// finished must not become a new leader inside the window that leader
	// opened (or after the token it cached): re-check both while holding
	// fetchMu. Lock order: fetchMu, then refusalState.mu / rateLimit.mu / mu;
	// none is held while fetchMu is taken.
	if left, ok := s.refusalLeft(s.accessRefusal); ok {
		s.fetchMu.Unlock()
		writeRefusal(w, left)
		return
	}
	if left, ok := s.rateLimitLeft(); ok {
		s.fetchMu.Unlock()
		writeRateLimit(w, left)
		return
	}
	if body, ok := s.peekCachedToken(); ok {
		s.fetchMu.Unlock()
		writeCachedToken(w, body)
		return
	}
	s.fetchInFlight = true
	s.fetchDone = make(chan struct{})
	s.fetchMu.Unlock()

	fetchCtx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), hubFetchTimeout)
	token, err := s.fetchAccessToken(fetchCtx)
	cancel()

	s.fetchMu.Lock()
	s.fetchInFlight = false
	s.fetchErr = err
	close(s.fetchDone)
	s.fetchMu.Unlock()

	if err != nil {
		if isHubRefusal(err) && s.serveRefusal(w, s.accessRefusal) {
			return
		}
		if isHubRateLimited(err) && s.serveRateLimit(w) {
			return
		}
		log.Error("Failed to fetch GCP access token from Hub: %v", err)
		http.Error(w, "token generation failed", http.StatusBadGateway)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(token)
}

func (s *Server) serveCachedIDToken(w http.ResponseWriter, audience string) bool {
	tok, ok := s.peekCachedIDToken(audience)
	if ok {
		writeCachedIDToken(w, tok)
	}
	return ok
}

// peekCachedIDToken reads the cached identity token for audience without
// writing a response, and whether it has more than idTokenRefreshMargin left.
func (s *Server) peekCachedIDToken(audience string) (string, bool) {
	s.idTokenMu.RLock()
	cached := s.cachedIDTokens[audience]
	s.idTokenMu.RUnlock()

	if cached == nil || !s.clock().Before(cached.ExpiresAt.Add(-idTokenRefreshMargin)) {
		return "", false
	}
	return cached.Token, true
}

func writeCachedIDToken(w http.ResponseWriter, tok string) {
	w.Header().Set("Content-Type", "text/plain")
	_, _ = fmt.Fprint(w, tok)
}

func (s *Server) handleIdentityToken(w http.ResponseWriter, r *http.Request) {
	// Key only on audience: the Hub's /api/v1/agent/gcp-identity-token endpoint
	// accepts only audience and always mints via IAM GenerateIdToken with
	// IncludeEmail=true (format/licenses query params are GCE-VM-only), so
	// sharing the cache entry across format/licenses variants maximizes reuse.
	audience := r.URL.Query().Get("audience")
	if audience == "" {
		http.Error(w, "audience parameter is required", http.StatusBadRequest)
		return
	}

	if s.serveCachedIDToken(w, audience) {
		return
	}
	if s.serveRefusal(w, s.idRefusal) {
		return
	}
	if s.serveRateLimit(w) {
		return
	}
	if s.afterRefusalCheck != nil {
		s.afterRefusalCheck()
	}

	// Singleflight: collapse concurrent fetches for the same audience. Each
	// audience has its own in-flight entry, so fetches for different
	// audiences run independently.
	s.idFetchMu.Lock()
	if done, ok := s.idFetches[audience]; ok {
		s.idFetchMu.Unlock()
		if s.afterFollowerJoin != nil {
			s.afterFollowerJoin(audience)
		}
		select {
		case <-done:
		case <-r.Context().Done():
			return // the client has gone; the leader still caches the token
		}
		if s.serveCachedIDToken(w, audience) {
			return
		}
		if s.serveRefusal(w, s.idRefusal) {
			return
		}
		if s.serveRateLimit(w) {
			return
		}
		http.Error(w, "identity token generation failed", http.StatusBadGateway)
		return
	}
	// As in handleToken: re-check the windows and the cache while holding
	// idFetchMu before becoming the leader (lock order idFetchMu, then
	// refusalState.mu / rateLimit.mu / idTokenMu).
	if left, ok := s.refusalLeft(s.idRefusal); ok {
		s.idFetchMu.Unlock()
		writeRefusal(w, left)
		return
	}
	if left, ok := s.rateLimitLeft(); ok {
		s.idFetchMu.Unlock()
		writeRateLimit(w, left)
		return
	}
	if tok, ok := s.peekCachedIDToken(audience); ok {
		s.idFetchMu.Unlock()
		writeCachedIDToken(w, tok)
		return
	}
	done := make(chan struct{})
	s.idFetches[audience] = done
	s.idFetchMu.Unlock()

	token, err := func() (*cachedIDToken, error) {
		// Close only this leader's own channel and remove only its own
		// entry, also when the fetch panics, so the audience never keeps a
		// dead leader that later requests would wait on.
		defer func() {
			s.idFetchMu.Lock()
			delete(s.idFetches, audience)
			close(done)
			s.idFetchMu.Unlock()
		}()
		// Detach from the leader request's context so a leader disconnect
		// does not cancel the shared fetch and fail waiting followers (#6515).
		fetchCtx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), hubFetchTimeout)
		defer cancel()
		return s.fetchIdentityToken(fetchCtx, audience)
	}()

	if err != nil {
		if isHubRefusal(err) && s.serveRefusal(w, s.idRefusal) {
			return
		}
		if isHubRateLimited(err) && s.serveRateLimit(w) {
			return
		}
		log.Error("Failed to fetch GCP identity token from Hub: %v", err)
		http.Error(w, "identity token generation failed", http.StatusBadGateway)
		return
	}

	w.Header().Set("Content-Type", "text/plain")
	_, _ = fmt.Fprint(w, token.Token)
}

func (s *Server) fetchAccessToken(ctx context.Context) (*GCPAccessTokenResponse, error) {
	var token *GCPAccessTokenResponse
	var err error

	if s.config.FetchGCPToken != nil {
		token, err = s.config.FetchGCPToken(ctx, []string{"https://www.googleapis.com/auth/cloud-platform"})
	} else {
		token, err = s.fetchAccessTokenDirect(ctx)
	}
	s.noteFetchResult(s.accessRefusal, "access token", err)

	if err != nil {
		return nil, err
	}

	token.FetchedAt = time.Now()

	s.mu.Lock()
	s.cachedToken = token
	s.mu.Unlock()

	return token, nil
}

func (s *Server) fetchAccessTokenDirect(ctx context.Context) (*GCPAccessTokenResponse, error) {
	endpoint := fmt.Sprintf("%s/api/v1/agent/gcp-token", strings.TrimSuffix(s.config.HubURL, "/"))

	body, _ := json.Marshal(map[string][]string{
		"scopes": {"https://www.googleapis.com/auth/cloud-platform"},
	})

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+s.authToken())

	resp, err := s.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("hub request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return nil, &hubStatusError{
			code:       resp.StatusCode,
			body:       string(respBody),
			retryAfter: parseRetryAfter(resp.Header.Get("Retry-After"), s.clock()),
		}
	}

	var token GCPAccessTokenResponse
	if err := json.Unmarshal(respBody, &token); err != nil {
		return nil, fmt.Errorf("parse response: %w", err)
	}

	return &token, nil
}

type hubIDTokenResponse struct {
	Token string `json:"token"`
}

func (s *Server) fetchIdentityToken(ctx context.Context, audience string) (*cachedIDToken, error) {
	var tokenStr string
	var err error

	if s.config.FetchGCPIdentityToken != nil {
		tokenStr, err = s.config.FetchGCPIdentityToken(ctx, audience)
	} else {
		tokenStr, err = s.fetchIdentityTokenDirect(ctx, audience)
	}
	s.noteFetchResult(s.idRefusal, "identity token", err)

	if err != nil {
		return nil, err
	}

	now := s.clock()
	expiresAt, parseErr := transportauth.ParseTokenExpiry(tokenStr)
	if parseErr != nil {
		expiresAt = now.Add(defaultIDTokenTTL)
	}

	cached := &cachedIDToken{
		Token:     tokenStr,
		FetchedAt: now,
		ExpiresAt: expiresAt,
	}

	if now.Before(expiresAt.Add(-idTokenRefreshMargin)) {
		s.storeCachedIDToken(audience, cached, now)
	}

	return cached, nil
}

func (s *Server) storeCachedIDToken(audience string, cached *cachedIDToken, now time.Time) {
	s.idTokenMu.Lock()
	defer s.idTokenMu.Unlock()

	maxCap := s.maxIDTokens
	if maxCap <= 0 {
		maxCap = defaultMaxCachedIDTokens
	}

	if _, exists := s.cachedIDTokens[audience]; !exists && len(s.cachedIDTokens) >= maxCap {
		// Sweep expired entries first.
		for k, e := range s.cachedIDTokens {
			if !now.Before(e.ExpiresAt.Add(-idTokenRefreshMargin)) {
				delete(s.cachedIDTokens, k)
			}
		}
		// If still at capacity, evict the entry expiring soonest.
		if len(s.cachedIDTokens) >= maxCap {
			var oldestKey string
			var oldestExp time.Time
			first := true
			for k, e := range s.cachedIDTokens {
				if first || e.ExpiresAt.Before(oldestExp) {
					oldestKey = k
					oldestExp = e.ExpiresAt
					first = false
				}
			}
			if !first {
				delete(s.cachedIDTokens, oldestKey)
			}
		}
	}

	s.cachedIDTokens[audience] = cached
}

func (s *Server) fetchIdentityTokenDirect(ctx context.Context, audience string) (string, error) {
	endpoint := fmt.Sprintf("%s/api/v1/agent/gcp-identity-token", strings.TrimSuffix(s.config.HubURL, "/"))

	body, _ := json.Marshal(map[string]string{"audience": audience})

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return "", fmt.Errorf("create request: %w", err)
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+s.authToken())

	resp, err := s.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("hub request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return "", &hubStatusError{
			code:       resp.StatusCode,
			body:       string(respBody),
			retryAfter: parseRetryAfter(resp.Header.Get("Retry-After"), s.clock()),
		}
	}

	var result hubIDTokenResponse
	if err := json.Unmarshal(respBody, &result); err != nil {
		return "", fmt.Errorf("parse response: %w", err)
	}

	return result.Token, nil
}

func (s *Server) proactiveRefreshLoop(ctx context.Context) {
	// Wait for first request to populate the cache, then refresh proactively
	ticker := time.NewTicker(4 * time.Minute)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.refreshTick(ctx)
		}
	}
}

// refreshTick is one tick of proactiveRefreshLoop: refresh the cached access
// token when it has less than 5 minutes left, unless no token is cached or a
// hub refusal window is open. A hub refusal is logged once, by its back-off
// step (noteFetchResult); its body is not logged again here.
func (s *Server) refreshTick(ctx context.Context) {
	s.mu.RLock()
	cached := s.cachedToken
	s.mu.RUnlock()

	if cached == nil {
		return
	}
	if _, refusing := s.refusalLeft(s.accessRefusal); refusing {
		return
	}
	if _, limited := s.rateLimitLeft(); limited {
		return
	}

	elapsed := time.Since(cached.FetchedAt)
	remaining := time.Duration(cached.ExpiresIn)*time.Second - elapsed
	if remaining < 300*time.Second {
		log.Debug("Proactively refreshing GCP access token (remaining: %v)", remaining)
		refreshCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		if _, err := s.fetchAccessToken(refreshCtx); err != nil && !isHubRefusal(err) && !isHubRateLimited(err) {
			log.Error("Proactive token refresh failed: %v", err)
		}
		cancel()
	}
}
