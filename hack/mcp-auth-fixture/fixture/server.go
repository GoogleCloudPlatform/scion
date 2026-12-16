package fixture

import (
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Fixture is a self-hosted OAuth 2.1 Authorization Server + read-only
// Streamable HTTP MCP server for P1/P23 live integration testing.
type Fixture struct {
	cfg       Config
	store     *store
	receipts  *receiptSink
	mcpServer *mcp.Server
	mcpHTTP   http.Handler

	mu    sync.RWMutex
	creds []SyntheticCredential
}

// New initializes a Fixture with run-generated synthetic users and an official
// MCP Go SDK Streamable HTTP server.
func New(cfg Config) (*Fixture, error) {
	if err := cfg.normalize(); err != nil {
		return nil, err
	}
	receipts, err := newReceiptSink(cfg.ReceiptsFile)
	if err != nil {
		return nil, err
	}
	st, creds, err := newStore(cfg.RunID, cfg.UserAPassword)
	if err != nil {
		return nil, err
	}

	f := &Fixture{
		cfg:      cfg,
		store:    st,
		receipts: receipts,
		creds:    creds,
	}
	f.mcpServer = f.newMCPServer()
	f.mcpHTTP = f.newMCPHTTPHandler()

	if err := f.writeCurrentCredentials(); err != nil {
		return nil, err
	}
	return f, nil
}

// Config returns the normalized fixture configuration.
func (f *Fixture) Config() Config {
	return f.cfg
}

// RunID returns the active run ID.
func (f *Fixture) RunID() string {
	return f.store.currentRunID()
}

// SyntheticCredentials returns a copy of the current run's generated synthetic
// user credentials. For executor/test use only; never log these values.
func (f *Fixture) SyntheticCredentials() []SyntheticCredential {
	f.mu.RLock()
	defer f.mu.RUnlock()
	out := make([]SyntheticCredential, len(f.creds))
	copy(out, f.creds)
	return out
}

// Receipts returns a snapshot of all sanitized evidence receipts recorded so far.
func (f *Fixture) Receipts() []Receipt {
	return f.receipts.snapshot()
}

// Reset invalidates the entire run (all browser sessions, authorization
// requests, authorization codes, and access tokens), rotates the run ID and
// synthetic user passwords, and rewrites CredentialsFile if configured.
func (f *Fixture) Reset(newRunID string) error {
	if strings.TrimSpace(newRunID) == "" {
		id, err := randomHex(8)
		if err != nil {
			return fmt.Errorf("generate new run ID: %w", err)
		}
		newRunID = "run-" + id
	}
	creds, err := f.store.reset(newRunID, f.cfg.UserAPassword)
	if err != nil {
		return err
	}
	f.mu.Lock()
	f.creds = creds
	f.mu.Unlock()
	return f.writeCurrentCredentials()
}

func (f *Fixture) writeCurrentCredentials() error {
	if f.cfg.CredentialsFile == "" {
		return nil
	}
	manifest := CredentialsManifest{
		RunID:       f.RunID(),
		BaseURL:     f.cfg.BaseURL,
		Issuer:      f.cfg.Issuer(),
		Resource:    f.cfg.Resource(),
		ClientID:    f.cfg.ClientID,
		RedirectURI: f.cfg.RedirectURI(),
		Scope:       DefaultScope,
		Users:       f.SyntheticCredentials(),
		GeneratedAt: f.cfg.Clock().UTC().Format(time.RFC3339),
	}
	return writeCredentialsFile(f.cfg.CredentialsFile, manifest)
}

// Handler returns the public HTTP handler serving OAuth metadata, OAuth
// authorization/token endpoints, and the protected Streamable HTTP MCP endpoint.
//
// If Config.BaseURL includes a path prefix (e.g. https://ii2.example/run-1),
// the handler accepts both prefixed paths (/run-1/...) and stripped paths (/...)
// so it works regardless of whether the reverse proxy strips the prefix.
func (f *Fixture) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/oauth-protected-resource", f.handleProtectedResourceMetadata)
	mux.HandleFunc("/.well-known/oauth-protected-resource/mcp", f.handleProtectedResourceMetadata)
	mux.HandleFunc("/.well-known/oauth-authorization-server/auth", f.handleAuthServerMetadata)
	mux.HandleFunc("/auth/.well-known/oauth-authorization-server", f.handleAuthServerMetadata)

	mux.HandleFunc("/auth/authorize", f.handleAuthorize)
	mux.HandleFunc("/auth/login", f.handleLogin)
	mux.HandleFunc("/auth/consent", f.handleConsent)
	mux.HandleFunc("/auth/logout", f.handleLogout)
	mux.HandleFunc("/auth/token", f.handleToken)

	mux.Handle("/mcp", f.mcpHTTP)

	basePath := f.cfg.BasePath()
	if basePath == "" {
		return mux
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == basePath || strings.HasPrefix(r.URL.Path, basePath+"/") {
			r2 := r.Clone(r.Context())
			r2.URL.Path = strings.TrimPrefix(r.URL.Path, basePath)
			if r2.URL.Path == "" {
				r2.URL.Path = "/"
			}
			mux.ServeHTTP(w, r2)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

// AdminHandler returns the executor-only loopback admin HTTP handler.
// This handler MUST only be bound to a private loopback port and NEVER exposed
// behind the public base URL B.
func (f *Fixture) AdminHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		writeJSONNoStore(w, http.StatusOK, map[string]string{
			"status": "ok",
			"run_id": f.RunID(),
		})
	})
	mux.HandleFunc("/receipts", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		writeJSONNoStore(w, http.StatusOK, map[string]any{
			"run_id":   f.RunID(),
			"receipts": f.Receipts(),
		})
	})
	mux.HandleFunc("/reset", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		newRunID := r.URL.Query().Get("run_id")
		if err := f.Reset(newRunID); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSONNoStore(w, http.StatusOK, map[string]string{
			"status": "reset",
			"run_id": f.RunID(),
		})
	})
	return mux
}
