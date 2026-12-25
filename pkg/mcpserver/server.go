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

package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"go.opentelemetry.io/otel/metric"
)

const (
	// DefaultPort is the default listening port for the MCP server listener.
	DefaultPort = 9820
	// DefaultPath is the default HTTP path for the streamable MCP endpoint.
	DefaultPath = "/mcp"
	// DefaultPrincipalCacheTTL is the maximum TTL for /api/v1/auth/me caching.
	DefaultPrincipalCacheTTL = 60 * time.Second
	// MaxRequestBodyBytes is the shared 1 MiB maximum HTTP POST body size enforced
	// by both dispatchMCP and go-sdk's StreamableHTTPHandler.
	MaxRequestBodyBytes int64 = 1 << 20
)

// Options configures a Scion MCP server.
type Options struct {
	Host      string
	Port      int
	Path      string
	PublicURL string
	// WebBaseURL is the user-facing Scion Web UI origin (e.g.
	// "https://hub.example.com" or "http://localhost:8080") used to build
	// browser links such as artifact web URLs. It is distinct from PublicURL,
	// which identifies the MCP server's own public endpoint for OAuth audience
	// verification and RFC 9728 protected-resource metadata.
	WebBaseURL             string
	AllowedOrigins         []string
	Version                string
	Backend                HubBackend
	Logger                 *slog.Logger
	PrincipalTTL           time.Duration
	ShutdownTimeout        time.Duration
	MaxStreamsPerPrincipal int
	StreamWait             time.Duration
	// ShutdownContext, when set, returns the context bounding http.Server.Shutdown
	// during graceful shutdown (e.g., the server shutdown plan's HTTP drain
	// context). When nil, ShutdownTimeout is used.
	ShutdownContext func(context.Context) (context.Context, context.CancelFunc)
	// ExtraTools is an optional extension hook allowing callers (e.g. custom
	// wrappers) to register additional tools on the underlying *mcp.Server.
	ExtraTools func(*mcp.Server)
	// HubHealthProbe, when non-nil (standalone mode), is polled periodically
	// while Serve runs. If it fails continuously for HubUnhealthyAfter (default
	// 30s), /readyz returns 503 until a probe succeeds again (§4.5).
	HubHealthProbe    func(ctx context.Context) error
	HubHealthInterval time.Duration
	HubUnhealthyAfter time.Duration
	// Now overrides the clock for health readiness tracking and front-door log
	// rate limiting (used in tests).
	Now func() time.Time
	// MeterProvider, when non-nil, receives OTel metrics such as pre-dispatch
	// front-door refusal counters. When nil, a no-op MeterProvider is used
	// while in-process counters remain exact.
	MeterProvider metric.MeterProvider
	// FrontDoorLogBurst and FrontDoorLogInterval configure per-key rate
	// limiting for sanitized front-door refusal log lines. Non-positive values
	// use DefaultFrontDoorLogBurst and DefaultFrontDoorLogInterval.
	FrontDoorLogBurst    int
	FrontDoorLogInterval time.Duration
	// VerifyInteractiveHost, when non-nil, is called on the server side to
	// establish whether the current MCP caller comes from an explicitly
	// trusted, server-verified interactive host integration. When nil (the
	// default until a verifiable host mechanism is established), open_app
	// withholds the private interactiveEligible hint and stays preview-only.
	// When non-nil and returning false, open_app stays preview-only and
	// app_load/app_action/app_recent_checks/app_wait refuse execution.
	VerifyInteractiveHost func(ctx context.Context, req *mcp.CallToolRequest) bool
}

// Server serves the Scion MCP endpoint on its own HTTP listener alongside
// /healthz and /readyz.
type Server struct {
	opts              Options
	backend           HubBackend
	logger            *slog.Logger
	allowedOrigins    map[string]struct{}
	principalCache    *principalCache
	oauthProbeCache   *experimentCache
	streams           *StreamLimiter
	hubHealth         *hubHealthTracker
	frontDoorDiag     *frontDoorDiagnostics
	streamWait        time.Duration
	mcpServer         *mcp.Server
	mcpServerWithApps *mcp.Server
	handler           http.Handler

	shuttingDown atomic.Bool
	shutdownCh   chan struct{}
	shutdownOnce sync.Once

	mu       sync.Mutex
	httpSrv  *http.Server
	listener net.Listener
}

// New creates a new MCP Server. It does not bind a listener until Start or
// Serve is called.
func New(opts Options) (*Server, error) {
	if opts.Backend == nil {
		return nil, errors.New("mcpserver: Backend is required")
	}
	if opts.Path == "" {
		opts.Path = DefaultPath
	}
	if !strings.HasPrefix(opts.Path, "/") {
		opts.Path = "/" + opts.Path
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	if opts.Version == "" {
		opts.Version = "dev"
	}
	if opts.PrincipalTTL <= 0 || opts.PrincipalTTL > DefaultPrincipalCacheTTL {
		opts.PrincipalTTL = DefaultPrincipalCacheTTL
	}
	if opts.ShutdownTimeout <= 0 {
		opts.ShutdownTimeout = 10 * time.Second
	}
	if opts.MaxStreamsPerPrincipal < 0 {
		return nil, fmt.Errorf("mcpserver: MaxStreamsPerPrincipal must be non-negative, got %d", opts.MaxStreamsPerPrincipal)
	}
	if opts.MaxStreamsPerPrincipal == 0 {
		opts.MaxStreamsPerPrincipal = DefaultMaxStreamsPerPrincipal
	}
	if opts.StreamWait < 0 {
		return nil, fmt.Errorf("mcpserver: StreamWait must be non-negative, got %s", opts.StreamWait)
	}
	if opts.StreamWait > MaxStreamWait {
		return nil, fmt.Errorf("mcpserver: StreamWait must not exceed %s (Hub maximum), got %s", MaxStreamWait, opts.StreamWait)
	}
	if opts.StreamWait == 0 {
		opts.StreamWait = DefaultStreamWait
	}
	streamWait := opts.StreamWait

	origins := make(map[string]struct{}, len(opts.AllowedOrigins))
	for _, o := range opts.AllowedOrigins {
		if trimmed := strings.TrimSpace(o); trimmed != "" {
			origins[trimmed] = struct{}{}
		}
	}

	frontDoorDiag, err := newFrontDoorDiagnostics(opts.MeterProvider, opts.Logger, opts.FrontDoorLogBurst, opts.FrontDoorLogInterval, opts.Now)
	if err != nil {
		return nil, err
	}

	s := &Server{
		opts:            opts,
		backend:         opts.Backend,
		logger:          opts.Logger,
		allowedOrigins:  origins,
		principalCache:  newPrincipalCache(opts.PrincipalTTL),
		oauthProbeCache: newExperimentCache(DefaultExperimentCacheTTL, opts.Now),
		streams:         NewStreamLimiter(opts.MaxStreamsPerPrincipal),
		frontDoorDiag:   frontDoorDiag,
		streamWait:      streamWait,
		shutdownCh:      make(chan struct{}),
	}
	if opts.HubHealthProbe != nil {
		s.hubHealth = newHubHealthTracker(opts.HubHealthProbe, opts.HubHealthInterval, opts.HubUnhealthyAfter, opts.Now)
	}

	buildMCPServer := func(withApps bool) (*mcp.Server, error) {
		caps := &mcp.ServerCapabilities{}
		caps.AddExtension(EventsExtensionID, map[string]any{})
		if withApps {
			caps.AddExtension(MCPAppsExtensionID, map[string]any{
				"mimeTypes": []string{MCPAppMIMEType},
			})
		}

		srv := mcp.NewServer(&mcp.Implementation{
			Name:    "scion-mcp",
			Version: opts.Version,
		}, &mcp.ServerOptions{
			Logger:       opts.Logger,
			Capabilities: caps,
		})
		s.registerTools(srv, withApps)
		s.registerResources(srv)
		if withApps {
			s.registerApps(srv)
		}
		if err := s.registerEvents(srv); err != nil {
			return nil, err
		}
		if opts.ExtraTools != nil {
			opts.ExtraTools(srv)
		}
		return srv, nil
	}

	mcpSrv, err := buildMCPServer(false)
	if err != nil {
		return nil, err
	}
	mcpSrvWithApps, err := buildMCPServer(true)
	if err != nil {
		return nil, err
	}
	s.mcpServer = mcpSrv
	s.mcpServerWithApps = mcpSrvWithApps

	streamable := mcp.NewStreamableHTTPHandler(
		func(r *http.Request) *mcp.Server {
			if auth, ok := requestAuthFromContext(r.Context()); ok && s.artifactsAppsEnabled(r.Context(), auth.Credential) {
				return s.mcpServerWithApps
			}
			return s.mcpServer
		},
		&mcp.StreamableHTTPOptions{
			Stateless: true,
			Logger:    opts.Logger,
			// Containerized clients reach the embedded listener via host aliases
			// (e.g. host.docker.internal) or service hostnames; Origin allowlist
			// and required bearer/federation auth enforce DNS-rebinding defense.
			DisableLocalhostProtection: true,
			MaxRequestBodyBytes:        MaxRequestBodyBytes,
			// Tie in-flight handler contexts (wait_for_messages, events/stream)
			// to the originating HTTP request context so client disconnects
			// cancel upstream Hub long-polls promptly.
			PropagateRequestCancellation: true,
		},
	)

	mux := http.NewServeMux()
	mux.Handle(opts.Path, s.frontDoor(s.dispatchMCP(streamable)))
	mux.HandleFunc("/.well-known/oauth-protected-resource", s.handleOAuthProxy("/api/v1/mcp-oauth/protected-resource-metadata"))
	if trimmedPath := strings.TrimRight(opts.Path, "/"); trimmedPath != "" && trimmedPath != "/" {
		mux.HandleFunc("/.well-known/oauth-protected-resource"+trimmedPath, s.handleOAuthProxy("/api/v1/mcp-oauth/protected-resource-metadata"))
	}
	mux.HandleFunc("/.well-known/oauth-authorization-server", s.handleOAuthProxy("/api/v1/mcp-oauth/authorization-server-metadata"))
	mux.HandleFunc("/oauth/token", s.handleOAuthProxy("/api/v1/mcp-oauth/token"))
	mux.HandleFunc("/oauth/register", s.handleOAuthProxy("/api/v1/mcp-oauth/register"))
	mux.HandleFunc("/oauth/revoke", s.handleOAuthProxy("/api/v1/mcp-oauth/revoke"))
	mux.HandleFunc("/healthz", s.handleHealthz)
	mux.HandleFunc("/readyz", s.handleReadyz)
	s.handler = mux

	return s, nil
}

// Handler returns the HTTP handler serving /mcp, /healthz, and /readyz.
func (s *Server) Handler() http.Handler {
	return s.handler
}

// FrontDoorRefusalSnapshot returns a copy of the exact in-process pre-dispatch
// front-door refusal counts keyed by closed-enum (stage, http_status, reason,
// method_category).
func (s *Server) FrontDoorRefusalSnapshot() map[FrontDoorRefusalKey]int64 {
	return s.frontDoorDiag.snapshot()
}

// FrontDoorRefusalTotal returns the total number of pre-dispatch front-door
// refusals recorded across all refusal keys.
func (s *Server) FrontDoorRefusalTotal() int64 {
	return s.frontDoorDiag.total()
}

// BeginShutdown marks the MCP server as shutting down so /readyz and new /mcp
// requests immediately answer 503 Service Unavailable, and closes shutdownCh
// so in-flight long-polls (wait_for_messages) and active events/stream loops
// drain cleanly. Safe to call multiple times and suitable for
// shutdownSeq.addStep(shutdownPhaseMark, ...).
func (s *Server) BeginShutdown() {
	s.shuttingDown.Store(true)
	s.shutdownOnce.Do(func() {
		if s.shutdownCh != nil {
			close(s.shutdownCh)
		}
	})
}

// Start binds Host:Port and serves until ctx is cancelled or the listener fails.
// On context cancellation it calls BeginShutdown and drains active requests via
// http.Server.Shutdown within opts.ShutdownTimeout.
func (s *Server) Start(ctx context.Context) error {
	port := s.opts.Port
	if port == 0 {
		port = DefaultPort
	}
	addr := net.JoinHostPort(s.opts.Host, fmt.Sprintf("%d", port))
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("mcpserver: listen %s: %w", addr, err)
	}
	return s.Serve(ctx, ln)
}

// Serve serves on an already-bound net.Listener until ctx is cancelled.
func (s *Server) Serve(ctx context.Context, ln net.Listener) error {
	httpSrv := &http.Server{
		Handler:           s.handler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       120 * time.Second,
		// WriteTimeout is intentionally unset so future SSE streams (P3) are not cut off.
	}

	s.mu.Lock()
	s.listener = ln
	s.httpSrv = httpSrv
	s.mu.Unlock()

	probeCtx, probeCancel := context.WithCancel(ctx)
	var probeWG sync.WaitGroup
	if s.hubHealth != nil {
		probeWG.Add(1)
		go func() {
			defer probeWG.Done()
			s.hubHealth.run(probeCtx)
		}()
	}
	stopProbe := func() {
		probeCancel()
		probeWG.Wait()
	}

	errCh := make(chan error, 1)
	go func() {
		if err := httpSrv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
			return
		}
		errCh <- nil
	}()

	select {
	case err := <-errCh:
		stopProbe()
		return err
	case <-ctx.Done():
		s.BeginShutdown()
		stopProbe()
		shutCtx := context.Background()
		var cancels []context.CancelFunc
		if s.opts.ShutdownContext != nil {
			var c context.CancelFunc
			shutCtx, c = s.opts.ShutdownContext(shutCtx)
			cancels = append(cancels, c)
		}
		// R3: always bound httpSrv.Shutdown by ShutdownTimeout when the
		// caller-supplied ShutdownContext carries no deadline (e.g. default
		// server config with no shutdown_grace).
		if _, hasDeadline := shutCtx.Deadline(); !hasDeadline {
			var c context.CancelFunc
			shutCtx, c = context.WithTimeout(shutCtx, s.opts.ShutdownTimeout)
			cancels = append(cancels, c)
		}
		defer func() {
			for i := len(cancels) - 1; i >= 0; i-- {
				cancels[i]()
			}
		}()
		shutErr := httpSrv.Shutdown(shutCtx)
		if shutErr != nil {
			_ = httpSrv.Close()
		}
		serveErr := <-errCh
		if shutErr != nil {
			return shutErr
		}
		return serveErr
	}
}

// Shutdown marks the server shutting down and gracefully shuts down the HTTP
// server using ctx.
func (s *Server) Shutdown(ctx context.Context) error {
	s.BeginShutdown()
	s.mu.Lock()
	httpSrv := s.httpSrv
	s.mu.Unlock()
	if httpSrv == nil {
		return nil
	}
	return httpSrv.Shutdown(ctx)
}

// Addr returns the bound listener address, or "" if not yet listening.
func (s *Server) Addr() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.listener == nil {
		return ""
	}
	return s.listener.Addr().String()
}

func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodGet {
		_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
	}
}

func (s *Server) handleReadyz(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if s.shuttingDown.Load() {
		w.WriteHeader(http.StatusServiceUnavailable)
		if r.Method == http.MethodGet {
			_ = json.NewEncoder(w).Encode(map[string]string{"status": "shutting_down"})
		}
		return
	}
	if s.hubHealth != nil && !s.hubHealth.isReady() {
		w.WriteHeader(http.StatusServiceUnavailable)
		if r.Method == http.MethodGet {
			_ = json.NewEncoder(w).Encode(map[string]string{"status": "hub_unhealthy"})
		}
		return
	}
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodGet {
		_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
	}
}
