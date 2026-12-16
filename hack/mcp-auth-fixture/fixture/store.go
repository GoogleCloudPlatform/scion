package fixture

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"golang.org/x/crypto/argon2"
)

const (
	argonTime    = 1
	argonMemory  = 16 * 1024 // 16 MiB: fast for test runs while genuinely salted Argon2id
	argonThreads = 1
	argonKeyLen  = 32
)

// SyntheticCredential is returned to the executor (via CredentialsFile or
// in-memory test helper) and is never logged or persisted in the repository.
type SyntheticCredential struct {
	Username string `json:"username"`
	Subject  string `json:"subject"`
	Password string `json:"password"`
}

// CredentialsManifest is written to Config.CredentialsFile (0600) so the P23
// executor can supply run-generated synthetic credentials to the browser tester.
type CredentialsManifest struct {
	RunID       string                `json:"run_id"`
	BaseURL     string                `json:"base_url"`
	Issuer      string                `json:"issuer"`
	Resource    string                `json:"resource"`
	ClientID    string                `json:"client_id"`
	RedirectURI string                `json:"redirect_uri"`
	Scope       string                `json:"scope"`
	Users       []SyntheticCredential `json:"users"`
	GeneratedAt string                `json:"generated_at"`
}

type storedUser struct {
	Username string
	Subject  string
	Salt     []byte
	Hash     []byte
}

type browserSession struct {
	Subject   string
	Username  string
	CSRFToken string
	ExpiresAt time.Time
}

type authRequest struct {
	ClientID            string
	RedirectURI         string
	Resource            string
	Scope               string
	CodeChallenge       string
	CodeChallengeMethod string
	State               string
	LoginCSRF           string
	ExpiresAt           time.Time
}

type authCode struct {
	Subject       string
	ClientID      string
	RedirectURI   string
	Resource      string
	Scope         string
	CodeChallenge string
	ExpiresAt     time.Time
	Used          bool
	IssuedTokHash string // tracks issued access token for replay revocation
}

type accessToken struct {
	Subject   string
	ClientID  string
	Resource  string
	Scope     string
	RunID     string
	ExpiresAt time.Time
}

// store holds all mutable OAuth state under a single mutex so concurrent code
// redemptions, token writes, and run resets are atomic.
type store struct {
	mu       sync.Mutex
	runID    string
	users    map[string]*storedUser     // keyed by username
	sessions map[string]*browserSession // keyed by sha256(sessionID)
	authReqs map[string]*authRequest    // keyed by sha256(authReqID)
	codes    map[string]*authCode       // keyed by sha256(code)
	tokens   map[string]*accessToken    // keyed by sha256(token)
}

func newStore(runID, userAPassword string) (*store, []SyntheticCredential, error) {
	s := &store{}
	creds, err := s.resetLocked(runID, userAPassword)
	if err != nil {
		return nil, nil, err
	}
	return s, creds, nil
}

func (s *store) reset(newRunID, userAPassword string) ([]SyntheticCredential, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.resetLocked(newRunID, userAPassword)
}

func (s *store) resetLocked(runID, userAPassword string) ([]SyntheticCredential, error) {
	defs := []struct {
		username string
		subject  string
	}{
		{username: "user-a", subject: "synth:user-a"},
		{username: "user-b", subject: "synth:user-b"},
	}

	users := make(map[string]*storedUser, len(defs))
	creds := make([]SyntheticCredential, 0, len(defs))
	for _, d := range defs {
		var pw string
		var err error
		if d.username == "user-a" && userAPassword != "" {
			pw = userAPassword
		} else {
			pw, err = randomToken(24) // 192 bits entropy
			if err != nil {
				return nil, fmt.Errorf("generate synthetic password: %w", err)
			}
		}
		salt := make([]byte, 16)
		if _, err := rand.Read(salt); err != nil {
			return nil, fmt.Errorf("generate password salt: %w", err)
		}
		hash := hashPassword(pw, salt)
		users[d.username] = &storedUser{
			Username: d.username,
			Subject:  d.subject,
			Salt:     salt,
			Hash:     hash,
		}
		creds = append(creds, SyntheticCredential{
			Username: d.username,
			Subject:  d.subject,
			Password: pw,
		})
	}

	s.runID = runID
	s.users = users
	s.sessions = make(map[string]*browserSession)
	s.authReqs = make(map[string]*authRequest)
	s.codes = make(map[string]*authCode)
	s.tokens = make(map[string]*accessToken)
	return creds, nil
}

func (s *store) currentRunID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.runID
}

func (s *store) authenticateUser(username, password string) (string, bool) {
	s.mu.Lock()
	u, ok := s.users[username]
	if !ok {
		s.mu.Unlock()
		// Perform a dummy Argon2id derivation to avoid trivial timing leak.
		_ = hashPassword(password, make([]byte, 16))
		return "", false
	}
	salt := append([]byte(nil), u.Salt...)
	expected := append([]byte(nil), u.Hash...)
	subject := u.Subject
	s.mu.Unlock()

	got := hashPassword(password, salt)
	if subtle.ConstantTimeCompare(got, expected) != 1 {
		return "", false
	}
	return subject, true
}

func (s *store) createSession(username, subject string, now time.Time) (sessionID, csrfToken string, err error) {
	sessionID, err = randomToken(32) // 256 bits
	if err != nil {
		return "", "", err
	}
	csrfToken, err = randomToken(32)
	if err != nil {
		return "", "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sessions[hashSecret(sessionID)] = &browserSession{
		Subject:   subject,
		Username:  username,
		CSRFToken: csrfToken,
		ExpiresAt: now.Add(DefaultSessionTTL),
	}
	return sessionID, csrfToken, nil
}

func (s *store) getSession(sessionID string, now time.Time) (*browserSession, bool) {
	if sessionID == "" {
		return nil, false
	}
	key := hashSecret(sessionID)
	s.mu.Lock()
	defer s.mu.Unlock()
	sess, ok := s.sessions[key]
	if !ok {
		return nil, false
	}
	if now.After(sess.ExpiresAt) {
		delete(s.sessions, key)
		return nil, false
	}
	cp := *sess
	return &cp, true
}

func (s *store) deleteSession(sessionID string) {
	if sessionID == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.sessions, hashSecret(sessionID))
}

func (s *store) createAuthRequest(req authRequest, now time.Time) (reqID string, err error) {
	reqID, err = randomToken(32)
	if err != nil {
		return "", err
	}
	req.ExpiresAt = now.Add(DefaultAuthReqTTL)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.authReqs[hashSecret(reqID)] = &req
	return reqID, nil
}

func (s *store) getAuthRequest(reqID string, now time.Time) (*authRequest, bool) {
	if reqID == "" {
		return nil, false
	}
	key := hashSecret(reqID)
	s.mu.Lock()
	defer s.mu.Unlock()
	req, ok := s.authReqs[key]
	if !ok {
		return nil, false
	}
	if now.After(req.ExpiresAt) {
		delete(s.authReqs, key)
		return nil, false
	}
	cp := *req
	return &cp, true
}

func (s *store) consumeAuthRequest(reqID string, now time.Time) (*authRequest, bool) {
	if reqID == "" {
		return nil, false
	}
	key := hashSecret(reqID)
	s.mu.Lock()
	defer s.mu.Unlock()
	req, ok := s.authReqs[key]
	if !ok {
		return nil, false
	}
	delete(s.authReqs, key)
	if now.After(req.ExpiresAt) {
		return nil, false
	}
	cp := *req
	return &cp, true
}

func (s *store) issueAuthCode(c authCode, ttl time.Duration, now time.Time) (string, error) {
	code, err := randomToken(32) // 256 bits
	if err != nil {
		return "", err
	}
	c.ExpiresAt = now.Add(ttl)
	c.Used = false
	s.mu.Lock()
	defer s.mu.Unlock()
	s.codes[hashSecret(code)] = &c
	return code, nil
}

var (
	errInvalidGrant = errors.New("invalid_grant")
)

// redeemAuthCode atomically verifies client_id, redirect_uri, optional resource,
// expiration, and PKCE S256 verifier, and consumes the single-use code ONLY
// after all checks pass. On replay of an already-used code, any previously
// issued access token for that code is revoked.
func (s *store) redeemAuthCode(
	code, clientID, redirectURI, resource, codeVerifier string,
	tokenTTL time.Duration,
	now time.Time,
) (rawToken string, scope string, expiresIn int, err error) {
	if code == "" || codeVerifier == "" {
		return "", "", 0, errInvalidGrant
	}
	// RFC 7636 §4.1: verifier length 43..128 characters.
	if len(codeVerifier) < 43 || len(codeVerifier) > 128 {
		return "", "", 0, errInvalidGrant
	}

	codeKey := hashSecret(code)

	// Pre-generate candidate token outside lock? Generating inside or before
	// lock is fine; generating before lock avoids holding mutex during rand.Read.
	candToken, err := randomToken(32) // 256 bits
	if err != nil {
		return "", "", 0, err
	}
	tokKey := hashSecret(candToken)

	s.mu.Lock()
	defer s.mu.Unlock()

	rec, ok := s.codes[codeKey]
	if !ok {
		return "", "", 0, errInvalidGrant
	}
	if rec.Used {
		// OAuth 2.1 replay protection: revoke any token previously issued for this code.
		if rec.IssuedTokHash != "" {
			delete(s.tokens, rec.IssuedTokHash)
		}
		return "", "", 0, errInvalidGrant
	}
	if now.After(rec.ExpiresAt) {
		delete(s.codes, codeKey)
		return "", "", 0, errInvalidGrant
	}
	if rec.ClientID != clientID {
		return "", "", 0, errInvalidGrant
	}
	if rec.RedirectURI != redirectURI {
		return "", "", 0, errInvalidGrant
	}
	if resource != "" && rec.Resource != resource {
		return "", "", 0, errInvalidGrant
	}
	if !verifyPKCES256(codeVerifier, rec.CodeChallenge) {
		return "", "", 0, errInvalidGrant
	}

	// All checks passed: atomically consume code and store hashed access token.
	rec.Used = true
	rec.IssuedTokHash = tokKey
	s.tokens[tokKey] = &accessToken{
		Subject:   rec.Subject,
		ClientID:  rec.ClientID,
		Resource:  rec.Resource,
		Scope:     rec.Scope,
		RunID:     s.runID,
		ExpiresAt: now.Add(tokenTTL),
	}
	return candToken, rec.Scope, int(tokenTTL.Seconds()), nil
}

func (s *store) lookupAccessToken(rawToken string, now time.Time) (*accessToken, bool) {
	if rawToken == "" {
		return nil, false
	}
	key := hashSecret(rawToken)
	s.mu.Lock()
	defer s.mu.Unlock()
	tok, ok := s.tokens[key]
	if !ok {
		return nil, false
	}
	if now.After(tok.ExpiresAt) {
		delete(s.tokens, key)
		return nil, false
	}
	cp := *tok
	return &cp, true
}

// issueTokenForTest allows unit tests within the fixture package to mint a
// token with custom resource/scope/expiry to verify resource-server enforcement.
func (s *store) issueCustomToken(tok accessToken) (string, error) {
	raw, err := randomToken(32)
	if err != nil {
		return "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if tok.RunID == "" {
		tok.RunID = s.runID
	}
	s.tokens[hashSecret(raw)] = &tok
	return raw, nil
}

func hashPassword(password string, salt []byte) []byte {
	return argon2.IDKey([]byte(password), salt, argonTime, argonMemory, argonThreads, argonKeyLen)
}

func hashSecret(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func verifyPKCES256(verifier, expectedChallenge string) bool {
	sum := sha256.Sum256([]byte(verifier))
	computed := base64.RawURLEncoding.EncodeToString(sum[:])
	return subtle.ConstantTimeCompare([]byte(computed), []byte(expectedChallenge)) == 1
}

func randomToken(nBytes int) (string, error) {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

func writeCredentialsFile(path string, manifest CredentialsManifest) error {
	if path == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("create credentials dir: %w", err)
	}
	data, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal credentials manifest: %w", err)
	}
	data = append(data, '\n')
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return fmt.Errorf("write credentials temp file: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("rename credentials file: %w", err)
	}
	return nil
}
