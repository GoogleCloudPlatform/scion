package fixture

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"
)

const (
	DefaultClientID     = "scion-mcp-auth-test"
	DefaultScope        = "probe:read"
	DefaultCallbackPort = 18541
	DefaultCodeTTL      = 60 * time.Second
	DefaultTokenTTL     = 5 * time.Minute
	DefaultAuthReqTTL   = 5 * time.Minute
	DefaultSessionTTL   = 30 * time.Minute
	MaxChallengeLen     = 64
)

// Config configures a self-hosted OAuth 2.1 AS + MCP fixture instance.
type Config struct {
	// BaseURL is the externally reachable run-specific base URL B (e.g.
	// "https://ii2.example/run-abc" or "http://127.0.0.1:18540"). Trailing
	// slashes are trimmed.
	BaseURL string

	// CallbackPort is the local callback port N for the preregistered client's
	// exact redirect URI http://localhost:<N>/callback.
	CallbackPort int

	// ClientID is the preregistered public client identifier.
	// Defaults to "scion-mcp-auth-test".
	ClientID string

	// RunID identifies this test run. If empty, a random run ID is generated.
	RunID string

	// SecureCookies controls the Secure attribute on session/CSRF cookies.
	// When nil, defaults to true iff BaseURL uses the https scheme.
	SecureCookies *bool

	// CodeTTL is the authorization code lifetime. Defaults to 60s.
	CodeTTL time.Duration

	// TokenTTL is the access token lifetime. Defaults to 5m.
	TokenTTL time.Duration

	// ReceiptsFile, if non-empty, receives sanitized JSONL evidence receipts.
	ReceiptsFile string

	// CredentialsFile, if non-empty, receives run-generated synthetic user
	// credentials (0600 permissions) on startup and reset.
	CredentialsFile string

	// UserAPassword, if non-empty, overrides random password generation for
	// synthetic user-a (still Argon2id-hashed; user-b remains random).
	UserAPassword string

	// Clock returns the current UTC time. Defaults to time.Now().UTC().
	Clock func() time.Time
}

func (c *Config) normalize() error {
	if strings.TrimSpace(c.BaseURL) == "" {
		return errors.New("base URL is required")
	}
	u, err := url.Parse(strings.TrimRight(strings.TrimSpace(c.BaseURL), "/"))
	if err != nil {
		return fmt.Errorf("invalid base URL: %w", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("base URL scheme must be http or https, got %q", u.Scheme)
	}
	if u.Host == "" {
		return errors.New("base URL host is required")
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return errors.New("base URL must not include query or fragment")
	}
	c.BaseURL = u.String()

	if c.CallbackPort == 0 {
		c.CallbackPort = DefaultCallbackPort
	}
	if c.CallbackPort < 1 || c.CallbackPort > 65535 {
		return fmt.Errorf("callback port must be between 1 and 65535, got %d", c.CallbackPort)
	}
	if strings.TrimSpace(c.ClientID) == "" {
		c.ClientID = DefaultClientID
	}
	if strings.TrimSpace(c.RunID) == "" {
		id, err := randomHex(8)
		if err != nil {
			return fmt.Errorf("generate run ID: %w", err)
		}
		c.RunID = "run-" + id
	}
	if c.SecureCookies == nil {
		v := u.Scheme == "https"
		c.SecureCookies = &v
	}
	if c.CodeTTL <= 0 {
		c.CodeTTL = DefaultCodeTTL
	}
	if c.TokenTTL <= 0 {
		c.TokenTTL = DefaultTokenTTL
	}
	if c.Clock == nil {
		c.Clock = func() time.Time { return time.Now().UTC() }
	}
	return nil
}

// Issuer returns B/auth.
func (c Config) Issuer() string {
	return c.BaseURL + "/auth"
}

// Resource returns B/mcp.
func (c Config) Resource() string {
	return c.BaseURL + "/mcp"
}

// ResourceMetadataURL returns B/.well-known/oauth-protected-resource.
func (c Config) ResourceMetadataURL() string {
	return c.BaseURL + "/.well-known/oauth-protected-resource"
}

// RedirectURI returns the exact preregistered redirect URI http://localhost:<N>/callback.
func (c Config) RedirectURI() string {
	return fmt.Sprintf("http://localhost:%d/callback", c.CallbackPort)
}

// BasePath returns the path component of BaseURL (empty if BaseURL has no path prefix).
func (c Config) BasePath() string {
	u, err := url.Parse(c.BaseURL)
	if err != nil {
		return ""
	}
	return strings.TrimRight(u.Path, "/")
}

// IsLoopbackBase reports whether BaseURL's host is a loopback address.
func (c Config) IsLoopbackBase() bool {
	u, err := url.Parse(c.BaseURL)
	if err != nil {
		return false
	}
	h := strings.ToLower(u.Hostname())
	return h == "localhost" || h == "127.0.0.1" || h == "::1"
}

func randomHex(nBytes int) (string, error) {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}
