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

// Package fakesshd provides an in-process loopback SSH server backed by
// golang.org/x/crypto/ssh for testing real git/ssh invocations without
// external infrastructure. It serves git-upload-pack and git-receive-pack for
// configured bare repositories, validates client public keys against an
// allow-list, and records every public key offered during userauth.
package fakesshd

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"golang.org/x/crypto/ssh"
)

// KeyPair holds an in-memory Ed25519 SSH key pair generated for tests.
type KeyPair struct {
	PrivateKeyPEM []byte
	PublicKey     ssh.PublicKey
	Signer        ssh.Signer
	Fingerprint   string
}

// GenerateEd25519Key generates a fresh Ed25519 key pair in OpenSSH PEM format.
func GenerateEd25519Key(t testing.TB) KeyPair {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("fakesshd: generate ed25519 key: %v", err)
	}
	block, err := ssh.MarshalPrivateKey(priv, "")
	if err != nil {
		t.Fatalf("fakesshd: marshal private key: %v", err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatalf("fakesshd: new signer: %v", err)
	}
	pub := signer.PublicKey()
	return KeyPair{
		PrivateKeyPEM: pem.EncodeToMemory(block),
		PublicKey:     pub,
		Signer:        signer,
		Fingerprint:   ssh.FingerprintSHA256(pub),
	}
}

// Config configures a fake SSH server.
type Config struct {
	// HostKey is the server's SSH host key. If nil, a fresh Ed25519 key is
	// generated automatically.
	HostKey ssh.Signer

	// AuthorizedKeys is the set of client public keys accepted during
	// publickey authentication. If empty, all client keys are rejected.
	AuthorizedKeys []ssh.PublicKey

	// Repos maps logical repository paths (e.g. "org/repo.git" or
	// "/org/repo.git") to local filesystem paths of bare git repositories.
	Repos map[string]string
}

// OfferedKey records a client public key offered during SSH userauth.
type OfferedKey struct {
	User        string
	Key         ssh.PublicKey
	Fingerprint string
	Accepted    bool
}

// Server is an in-process loopback SSH server for git transport tests.
type Server struct {
	ln   net.Listener
	host string
	port int

	mu             sync.Mutex
	hostKey        ssh.Signer
	authorizedKeys map[string]struct{}
	repos          map[string]string
	offered        []OfferedKey
	conns          map[net.Conn]struct{}
	closed         bool

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// New starts a loopback SSH server and registers t.Cleanup to shut it down.
func New(t testing.TB, cfg Config) *Server {
	t.Helper()

	hostKey := cfg.HostKey
	if hostKey == nil {
		hostKey = GenerateEd25519Key(t).Signer
	}

	authKeys := make(map[string]struct{}, len(cfg.AuthorizedKeys))
	for _, k := range cfg.AuthorizedKeys {
		if k != nil {
			authKeys[string(k.Marshal())] = struct{}{}
		}
	}

	repos := make(map[string]string, len(cfg.Repos))
	for k, v := range cfg.Repos {
		repos[normalizeRepoKey(k)] = v
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("fakesshd: listen: %v", err)
	}
	tcpAddr, ok := ln.Addr().(*net.TCPAddr)
	if !ok {
		_ = ln.Close()
		t.Fatalf("fakesshd: unexpected addr type %T", ln.Addr())
	}

	ctx, cancel := context.WithCancel(context.Background())
	s := &Server{
		ln:             ln,
		host:           "127.0.0.1",
		port:           tcpAddr.Port,
		hostKey:        hostKey,
		authorizedKeys: authKeys,
		repos:          repos,
		conns:          make(map[net.Conn]struct{}),
		ctx:            ctx,
		cancel:         cancel,
	}

	s.wg.Add(1)
	go s.acceptLoop()

	t.Cleanup(func() {
		_ = s.Close()
	})
	return s
}

// Addr returns the server's "127.0.0.1:<port>" address.
func (s *Server) Addr() string {
	return fmt.Sprintf("%s:%d", s.host, s.port)
}

// Host returns the server's loopback host ("127.0.0.1").
func (s *Server) Host() string { return s.host }

// Port returns the server's bound TCP port.
func (s *Server) Port() int { return s.port }

// HostKey returns the server's current host public key.
func (s *Server) HostKey() ssh.PublicKey {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.hostKey.PublicKey()
}

// SetHostKey replaces the server's host key for subsequent connections.
// Useful for simulating a changed host key on the same host and port.
func (s *Server) SetHostKey(signer ssh.Signer) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.hostKey = signer
}

// KnownHostsLine returns an OpenSSH known_hosts entry pinning this server's
// current host key in "[127.0.0.1]:<port> <type> <base64>" form.
func (s *Server) KnownHostsLine() string {
	pub := s.HostKey()
	return fmt.Sprintf("[%s]:%d %s", s.host, s.port, strings.TrimSpace(string(ssh.MarshalAuthorizedKey(pub))))
}

// RepoURL returns an ssh:// clone URL targeting repoPath on this server.
func (s *Server) RepoURL(repoPath string) string {
	return fmt.Sprintf("ssh://git@%s:%d/%s", s.host, s.port, strings.TrimPrefix(repoPath, "/"))
}

// OfferedKeys returns a snapshot of every public key offered by clients during
// user authentication, in the order received (including rejected keys).
func (s *Server) OfferedKeys() []OfferedKey {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]OfferedKey, len(s.offered))
	copy(out, s.offered)
	return out
}

// OfferedFingerprints returns the unique SHA256 fingerprints of all public
// keys offered to this server, in order of first appearance.
func (s *Server) OfferedFingerprints() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	seen := make(map[string]struct{}, len(s.offered))
	var out []string
	for _, o := range s.offered {
		if _, dup := seen[o.Fingerprint]; dup {
			continue
		}
		seen[o.Fingerprint] = struct{}{}
		out = append(out, o.Fingerprint)
	}
	return out
}

// ResetOfferedKeys clears the recorded offered-key log.
func (s *Server) ResetOfferedKeys() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.offered = nil
}

// Close stops the server, closes active connections, and waits for handlers to
// exit. Close is idempotent.
func (s *Server) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	conns := make([]net.Conn, 0, len(s.conns))
	for c := range s.conns {
		conns = append(conns, c)
	}
	s.mu.Unlock()

	s.cancel()
	err := s.ln.Close()
	for _, c := range conns {
		_ = c.Close()
	}
	s.wg.Wait()
	return err
}

func (s *Server) acceptLoop() {
	defer s.wg.Done()
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return
		}
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			_ = conn.Close()
			return
		}
		s.conns[conn] = struct{}{}
		s.mu.Unlock()

		s.wg.Add(1)
		go func(c net.Conn) {
			defer s.wg.Done()
			defer func() {
				s.mu.Lock()
				delete(s.conns, c)
				s.mu.Unlock()
				_ = c.Close()
			}()
			s.handleConn(c)
		}(conn)
	}
}

func (s *Server) handleConn(conn net.Conn) {
	s.mu.Lock()
	hostKey := s.hostKey
	s.mu.Unlock()

	cfg := &ssh.ServerConfig{
		PublicKeyCallback: func(meta ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			s.mu.Lock()
			_, accepted := s.authorizedKeys[string(key.Marshal())]
			s.offered = append(s.offered, OfferedKey{
				User:        meta.User(),
				Key:         key,
				Fingerprint: ssh.FingerprintSHA256(key),
				Accepted:    accepted,
			})
			s.mu.Unlock()
			if !accepted {
				return nil, fmt.Errorf("unauthorized public key")
			}
			return &ssh.Permissions{}, nil
		},
	}
	cfg.AddHostKey(hostKey)

	sshConn, chans, reqs, err := ssh.NewServerConn(conn, cfg)
	if err != nil {
		return
	}
	defer func() { _ = sshConn.Close() }()

	go ssh.DiscardRequests(reqs)

	for newChan := range chans {
		if newChan.ChannelType() != "session" {
			_ = newChan.Reject(ssh.UnknownChannelType, "unknown channel type")
			continue
		}
		ch, requests, err := newChan.Accept()
		if err != nil {
			continue
		}
		s.wg.Add(1)
		go func(channel ssh.Channel, in <-chan *ssh.Request) {
			defer s.wg.Done()
			s.handleSession(channel, in)
		}(ch, requests)
	}
}

func (s *Server) handleSession(channel ssh.Channel, in <-chan *ssh.Request) {
	defer func() { _ = channel.Close() }()

	var extraEnv []string
	for req := range in {
		switch req.Type {
		case "env":
			var envReq struct {
				Name  string
				Value string
			}
			if err := ssh.Unmarshal(req.Payload, &envReq); err == nil && envReq.Name == "GIT_PROTOCOL" {
				extraEnv = append(extraEnv, "GIT_PROTOCOL="+envReq.Value)
				if req.WantReply {
					_ = req.Reply(true, nil)
				}
			} else if req.WantReply {
				_ = req.Reply(false, nil)
			}
		case "exec":
			var execReq struct {
				Command string
			}
			if err := ssh.Unmarshal(req.Payload, &execReq); err != nil {
				if req.WantReply {
					_ = req.Reply(false, nil)
				}
				return
			}
			if req.WantReply {
				_ = req.Reply(true, nil)
			}
			status := s.runGitExec(channel, execReq.Command, extraEnv)
			_, _ = channel.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{Status: status}))
			return
		default:
			if req.WantReply {
				_ = req.Reply(false, nil)
			}
		}
	}
}

func (s *Server) runGitExec(channel ssh.Channel, rawCmd string, extraEnv []string) uint32 {
	gitSubcmd, repoPath, ok := parseGitExecCommand(rawCmd)
	if !ok {
		_, _ = fmt.Fprintf(channel.Stderr(), "fakesshd: unsupported command %q\n", rawCmd)
		return 1
	}

	s.mu.Lock()
	fsPath, exists := s.repos[normalizeRepoKey(repoPath)]
	s.mu.Unlock()
	if !exists {
		_, _ = fmt.Fprintf(channel.Stderr(), "fakesshd: repository not found: %s\n", repoPath)
		return 128
	}

	cmd := exec.CommandContext(s.ctx, "git", gitSubcmd, fsPath)
	cmd.Env = append(os.Environ(), extraEnv...)
	cmd.Stdin = channel
	cmd.Stdout = channel
	cmd.Stderr = channel.Stderr()

	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return uint32(exitErr.ExitCode())
		}
		return 1
	}
	return 0
}

// parseGitExecCommand parses "git-upload-pack '/org/repo.git'" or
// "git-receive-pack 'org/repo.git'" into ("upload-pack"|"receive-pack", repoPath).
func parseGitExecCommand(raw string) (subcmd, repoPath string, ok bool) {
	raw = strings.TrimSpace(raw)
	var rest string
	switch {
	case strings.HasPrefix(raw, "git-upload-pack "):
		subcmd = "upload-pack"
		rest = strings.TrimSpace(strings.TrimPrefix(raw, "git-upload-pack "))
	case strings.HasPrefix(raw, "git-receive-pack "):
		subcmd = "receive-pack"
		rest = strings.TrimSpace(strings.TrimPrefix(raw, "git-receive-pack "))
	case strings.HasPrefix(raw, "git upload-pack "):
		subcmd = "upload-pack"
		rest = strings.TrimSpace(strings.TrimPrefix(raw, "git upload-pack "))
	case strings.HasPrefix(raw, "git receive-pack "):
		subcmd = "receive-pack"
		rest = strings.TrimSpace(strings.TrimPrefix(raw, "git receive-pack "))
	default:
		return "", "", false
	}
	if rest == "" {
		return "", "", false
	}
	repoPath = unquoteSingleArg(rest)
	return subcmd, repoPath, repoPath != ""
}

func unquoteSingleArg(s string) string {
	if len(s) >= 2 && s[0] == '\'' && s[len(s)-1] == '\'' {
		return strings.ReplaceAll(s[1:len(s)-1], `'\''`, "'")
	}
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		return s[1 : len(s)-1]
	}
	return s
}

func normalizeRepoKey(p string) string {
	p = strings.TrimSpace(p)
	p = strings.TrimPrefix(p, "/")
	p = strings.TrimSuffix(p, "/")
	p = strings.TrimSuffix(p, ".git")
	return p
}

// InitBareRepoWithCommit creates a bare git repository in a test temp dir
// containing an initial commit on branch "main" with the supplied file
// contents (defaulting to README.md if files is empty). Returns the bare
// repository path.
func InitBareRepoWithCommit(t testing.TB, files map[string]string) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skipf("git binary not available: %v", err)
	}
	base := t.TempDir()
	bare := filepath.Join(base, "repo.git")
	work := filepath.Join(base, "work")

	runGit(t, "", "init", "--bare", "--initial-branch=main", bare)
	runGit(t, "", "init", "--initial-branch=main", work)
	runGit(t, work, "config", "user.email", "test@scion.local")
	runGit(t, work, "config", "user.name", "Scion Test")

	if len(files) == 0 {
		files = map[string]string{"README.md": "hello from fakesshd\n"}
	}
	for rel, content := range files {
		full := filepath.Join(work, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", full, err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", full, err)
		}
	}
	runGit(t, work, "add", ".")
	runGit(t, work, "commit", "-m", "initial commit")
	runGit(t, work, "remote", "add", "origin", bare)
	runGit(t, work, "push", "origin", "main")
	return bare
}

func runGit(t testing.TB, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	cmd.Env = append(os.Environ(),
		"GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_TERMINAL_PROMPT=0",
	)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, out.String())
	}
}
