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
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"net"
	"sort"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/GoogleCloudPlatform/scion/pkg/artifacts/remotefetch"
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

const (
	maxSSHPrivateKeyBytes = 64 << 10 // 64 KiB
	maxKnownHostsBytes    = 64 << 10 // 64 KiB
	minRSABits            = 3072
	sshKeyScanTimeout     = 10 * time.Second
	sshKeyScanPerProbe    = 4 * time.Second
)

// ErrProjectSSHKeyRotating is returned by loadProjectSSHIdentity when a
// mismatch between the secret envelope and metadata row persists after retry
// (envelope version != row key_version, secret missing while row exists, or
// private key fingerprint != row fingerprint).
var ErrProjectSSHKeyRotating = errors.New("project ssh key secret does not match its metadata; rotate the key")

// Fixed admission and validation errors. None of these ever echo user input or
// raw parser errors that might contain key material.
var (
	errSSHKeyInvalid         = errors.New("invalid SSH private key")
	errSSHKeyPassphrase      = errors.New("passphrase-protected SSH private keys are not supported")
	errSSHKeyCertificate     = errors.New("SSH certificates are not supported")
	errSSHKeyRSATooSmall     = errors.New("RSA SSH private key must be at least 3072 bits")
	errSSHKeyUnsupportedType = errors.New("unsupported SSH key type; accepted types are ed25519, ecdsa (p256/p384), and RSA >= 3072 bits")

	errKnownHostsInvalid   = errors.New("invalid known_hosts entry")
	errKnownHostsMarker    = errors.New("known_hosts markers such as @revoked and @cert-authority are not supported")
	errKnownHostsMultiHost = errors.New("known_hosts entries must be for a single host")
	errKnownHostsPattern   = errors.New("known_hosts host must be a single explicit hostname or [hostname]:port without wildcards or hashing")
)

// projectSSHKeyEnvelope is the JSON payload stored in the secret backend under
// project scope, key SCION_GIT_SSH_KEY, type "internal" (design §3.9.1).
type projectSSHKeyEnvelope struct {
	Version int    `json:"v"`
	Key     string `json:"key"`
}

// admittedSSHKey holds a validated SSH keypair ready for persistence.
type admittedSSHKey struct {
	PrivateKeyPEM []byte
	PublicKey     string
	Fingerprint   string
	KeyType       string
}

// generateProjectSSHKey generates a fresh ed25519 SSH keypair using crypto/rand.
func generateProjectSSHKey() (*admittedSSHKey, error) {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, errors.New("failed to generate SSH key")
	}
	return buildAdmittedSSHKey(priv)
}

// parseAndAdmitSSHPrivateKey validates an uploaded SSH private key per design
// §3.9.1: accepts ed25519, ecdsa (p256/p384), and RSA >= 3072 bits; rejects
// passphrase-protected keys, certificates, DSA, RSA < 3072, and invalid input
// with fixed error strings that never echo input bytes.
func parseAndAdmitSSHPrivateKey(raw []byte) (*admittedSSHKey, error) {
	if len(raw) == 0 || len(raw) > maxSSHPrivateKeyBytes {
		return nil, errSSHKeyInvalid
	}
	// Quick check for SSH certificate text pasted as a key.
	if strings.Contains(string(raw), "-cert-v01@openssh.com") {
		return nil, errSSHKeyCertificate
	}

	rawKey, err := ssh.ParseRawPrivateKey(raw)
	if err != nil {
		var passErr *ssh.PassphraseMissingError
		if errors.As(err, &passErr) {
			return nil, errSSHKeyPassphrase
		}
		return nil, errSSHKeyInvalid
	}

	switch k := rawKey.(type) {
	case ed25519.PrivateKey:
		// accepted
	case *ed25519.PrivateKey:
		if k == nil {
			return nil, errSSHKeyInvalid
		}
		rawKey = *k
	case *ecdsa.PrivateKey:
		if k == nil || (k.Curve != elliptic.P256() && k.Curve != elliptic.P384()) {
			return nil, errSSHKeyUnsupportedType
		}
	case *rsa.PrivateKey:
		if k == nil || k.N == nil {
			return nil, errSSHKeyInvalid
		}
		if k.N.BitLen() < minRSABits {
			return nil, errSSHKeyRSATooSmall
		}
	default:
		// Rejects DSA and any other unsupported key algorithm.
		return nil, errSSHKeyUnsupportedType
	}

	return buildAdmittedSSHKey(rawKey)
}

func buildAdmittedSSHKey(rawKey any) (*admittedSSHKey, error) {
	signer, err := ssh.NewSignerFromKey(rawKey)
	if err != nil {
		return nil, errSSHKeyInvalid
	}
	pub := signer.PublicKey()
	if _, isCert := pub.(*ssh.Certificate); isCert || strings.HasSuffix(pub.Type(), "-cert-v01@openssh.com") {
		return nil, errSSHKeyCertificate
	}
	block, err := ssh.MarshalPrivateKey(rawKey, "")
	if err != nil {
		return nil, errSSHKeyInvalid
	}
	pemBytes := pem.EncodeToMemory(block)
	if len(pemBytes) == 0 {
		return nil, errSSHKeyInvalid
	}
	return &admittedSSHKey{
		PrivateKeyPEM: pemBytes,
		PublicKey:     strings.TrimSpace(string(ssh.MarshalAuthorizedKey(pub))),
		Fingerprint:   ssh.FingerprintSHA256(pub),
		KeyType:       pub.Type(),
	}, nil
}

// validateAndNormalizeKnownHosts validates pinned known_hosts lines per design
// §3.9.2: empty input clears the pin; otherwise every non-comment line must
// parse with ssh.ParseKnownHosts, carry no marker (@revoked, @cert-authority),
// name a single explicit host (or [host]:port) without wildcards/negation/hash,
// and all lines must refer to the same host.
func validateAndNormalizeKnownHosts(raw string) (string, error) {
	if strings.TrimSpace(raw) == "" {
		return "", nil
	}
	if len(raw) > maxKnownHostsBytes || strings.ContainsRune(raw, '\x00') {
		return "", errKnownHostsInvalid
	}

	lines := strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n")
	var firstHost string
	seen := make(map[string]struct{})
	out := make([]string, 0, len(lines))

	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		marker, hosts, pubKey, _, rest, err := ssh.ParseKnownHosts([]byte(trimmed + "\n"))
		if err != nil || len(bytesTrimSpace(rest)) > 0 {
			return "", errKnownHostsInvalid
		}
		if marker != "" {
			return "", errKnownHostsMarker
		}
		if len(hosts) != 1 {
			return "", errKnownHostsPattern
		}
		normHost, err := normalizeKnownHostToken(hosts[0])
		if err != nil {
			return "", err
		}
		if firstHost == "" {
			firstHost = normHost
		} else if normHost != firstHost {
			return "", errKnownHostsMultiHost
		}
		canonical := fmt.Sprintf("%s %s", normHost, strings.TrimSpace(string(ssh.MarshalAuthorizedKey(pubKey))))
		if _, dup := seen[canonical]; !dup {
			seen[canonical] = struct{}{}
			out = append(out, canonical)
		}
	}

	if len(out) == 0 {
		return "", errKnownHostsInvalid
	}
	return strings.Join(out, "\n"), nil
}

func bytesTrimSpace(b []byte) []byte {
	return []byte(strings.TrimSpace(string(b)))
}

func normalizeKnownHostToken(token string) (string, error) {
	if token == "" || strings.ContainsAny(token, "*?!|, \t\r\n") {
		return "", errKnownHostsPattern
	}
	if strings.HasPrefix(token, "[") {
		host, portStr, err := net.SplitHostPort(token)
		if err != nil || host == "" {
			return "", errKnownHostsPattern
		}
		port, err := strconv.Atoi(portStr)
		if err != nil || port < 1 || port > 65535 {
			return "", errKnownHostsPattern
		}
		host = strings.ToLower(host)
		if port == 22 {
			return host, nil
		}
		return fmt.Sprintf("[%s]:%d", host, port), nil
	}
	if strings.Contains(token, ":") {
		// Accept a bare IPv6 literal for port 22 (the form OpenSSH looks up in
		// known_hosts for default-port IPv6 connections); reject unbracketed
		// host:port or malformed tokens.
		if ip := net.ParseIP(token); ip != nil && ip.To4() == nil {
			return strings.ToLower(token), nil
		}
		return "", errKnownHostsPattern
	}
	return strings.ToLower(token), nil
}

// ScannedSSHHostKey describes one SSH host key observed during a keyscan.
type ScannedSSHHostKey struct {
	KeyType        string `json:"key_type"`
	Fingerprint    string `json:"fingerprint"`
	PublicKey      string `json:"public_key"`
	KnownHostsLine string `json:"known_hosts_line"`
}

var errKeyScanCaptured = errors.New("keyscan captured")

// sshKeyScanDialer returns the TCP dial function used by the SSH keyscan
// endpoint: NetworkVetted on hosted Hubs (SSRF denylist, single DNS resolution)
// and NetworkSystem on workstation Hubs. Tests may override via sshKeyScanDialFn.
func (s *Server) sshKeyScanDial(ctx context.Context, host string, port int) (net.Conn, error) {
	if s.sshKeyScanDialFn != nil {
		return s.sshKeyScanDialFn(ctx, host, port)
	}
	fetcher := remotefetch.New(remotefetch.Config{
		Network:        s.templateReimportNetworkMode(),
		ConnectTimeout: sshKeyScanPerProbe,
		Logger:         slog.Default(),
	})
	return fetcher.DialTCP(ctx, host, port)
}

// scanSSHHostKeys performs an ssh-keyscan equivalent in Go using x/crypto/ssh.
// It dials via dialFn, records the remote server's host key in HostKeyCallback,
// and aborts the handshake before any authentication occurs.
func scanSSHHostKeys(ctx context.Context, dialFn func(context.Context, string, int) (net.Conn, error), host string, port int) ([]ScannedSSHHostKey, error) {
	scanCtx, cancel := context.WithTimeout(ctx, sshKeyScanTimeout)
	defer cancel()

	hostEntry := strings.ToLower(host)
	if port != 22 {
		hostEntry = fmt.Sprintf("[%s]:%d", hostEntry, port)
	}

	probeAlgos := [][]string{
		{ssh.KeyAlgoED25519},
		{ssh.KeyAlgoECDSA256},
		{ssh.KeyAlgoECDSA384},
		{ssh.KeyAlgoRSASHA256},
	}

	byFP := make(map[string]ScannedSSHHostKey)
	var firstDialErr error
	anyConnected := false

	probe := func(algos []string) error {
		probeCtx, probeCancel := context.WithTimeout(scanCtx, sshKeyScanPerProbe)
		defer probeCancel()

		conn, err := dialFn(probeCtx, host, port)
		if err != nil {
			if firstDialErr == nil {
				firstDialErr = err
			}
			return err
		}
		anyConnected = true
		defer func() { _ = conn.Close() }()

		if dl, ok := probeCtx.Deadline(); ok {
			_ = conn.SetDeadline(dl)
		}

		var captured ssh.PublicKey
		cfg := &ssh.ClientConfig{
			User:              "git",
			Auth:              nil, // Never authenticate during keyscan.
			HostKeyAlgorithms: algos,
			HostKeyCallback: func(_ string, _ net.Addr, key ssh.PublicKey) error {
				captured = key
				return errKeyScanCaptured
			},
			Timeout: sshKeyScanPerProbe,
		}
		addr := net.JoinHostPort(host, strconv.Itoa(port))
		c, _, _, _ := ssh.NewClientConn(conn, addr, cfg)
		if c != nil {
			_ = c.Close()
		}
		if captured != nil {
			fp := ssh.FingerprintSHA256(captured)
			if _, exists := byFP[fp]; !exists {
				pubLine := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(captured)))
				byFP[fp] = ScannedSSHHostKey{
					KeyType:        captured.Type(),
					Fingerprint:    fp,
					PublicKey:      pubLine,
					KnownHostsLine: fmt.Sprintf("%s %s", hostEntry, pubLine),
				}
			}
		}
		return nil
	}

	for _, algos := range probeAlgos {
		if err := probe(algos); err != nil {
			// If the address was denied by NetworkVetted or invalid host, stop immediately.
			var fe *remotefetch.Error
			if errors.As(err, &fe) && (fe.Reason == remotefetch.ReasonDeniedAddress || fe.Reason == remotefetch.ReasonHost || fe.Reason == remotefetch.ReasonBadURL) {
				return nil, err
			}
			if !anyConnected {
				// First probe failed to connect at all; no point repeating 3 more times.
				return nil, err
			}
		}
	}
	if len(byFP) == 0 && anyConnected {
		_ = probe(nil)
	}
	if len(byFP) == 0 {
		if firstDialErr != nil {
			return nil, firstDialErr
		}
		return nil, errors.New("no SSH host keys could be retrieved from remote host")
	}

	result := make([]ScannedSSHHostKey, 0, len(byFP))
	for _, k := range byFP {
		result = append(result, k)
	}
	sort.Slice(result, func(i, j int) bool {
		if result[i].KeyType != result[j].KeyType {
			return result[i].KeyType < result[j].KeyType
		}
		return result[i].Fingerprint < result[j].Fingerprint
	})
	return result, nil
}

// readProjectSSHKeySecretFromBackend is the single hub-internal reader of the
// project Git SSH key secret envelope.
func readProjectSSHKeySecretFromBackend(ctx context.Context, sb secret.SecretBackend, projectID string) (*secret.SecretWithValue, error) {
	if sb == nil {
		return nil, store.ErrNotFound
	}
	return sb.Get(ctx, store.ProjectGitSSHKeySecretName, store.ScopeProject, projectID)
}

// readProjectSSHKeySecret reads the project Git SSH key secret envelope using
// the server's secret backend.
func (s *Server) readProjectSSHKeySecret(ctx context.Context, projectID string) (*secret.SecretWithValue, error) {
	return readProjectSSHKeySecretFromBackend(ctx, s.secretBackend, projectID)
}

// snapshotProjectSSHKeyEnvelope reads the current raw secret envelope for a
// project's Git SSH key so a rotating PUT can restore it if its row CAS loses
// to a metadata-only update.
func (s *Server) snapshotProjectSSHKeyEnvelope(ctx context.Context, projectID string) (string, bool) {
	sec, err := s.readProjectSSHKeySecret(ctx, projectID)
	if err != nil || sec == nil {
		return "", false
	}
	return sec.Value, true
}

// loadProjectSSHIdentity loads and verifies a project's Git SSH identity for
// Hub-side git operations (design §3.9.1). It reads the metadata row first,
// then the internal secret envelope, and returns the key only when both
// envelope.v == row.key_version AND SHA256 fingerprint(parse(key)) == row.fingerprint.
// On a mismatch (torn rotation read), it retries once and then fails with
// ErrProjectSSHKeyRotating. Returns store.ErrNotFound if the project has no
// configured SSH key.
func (s *Server) loadProjectSSHIdentity(ctx context.Context, projectID string) (key []byte, knownHosts string, source string, err error) {
	key, knownHosts, source, _, err = loadProjectSSHIdentityVerified(ctx, s.store, s.secretBackend, projectID)
	return key, knownHosts, source, err
}

// loadProjectSSHIdentityVerified is the shared verified reader of a project's
// Git SSH identity (row + secret envelope, version and SHA256 fingerprint
// checked, single retry on torn rotation read), also returning row.KeyVersion.
func loadProjectSSHIdentityVerified(ctx context.Context, st store.Store, sb secret.SecretBackend, projectID string) (key []byte, knownHosts string, source string, version int, err error) {
	if st == nil || sb == nil {
		return nil, "", "", 0, store.ErrNotFound
	}
	for attempt := 0; attempt < 2; attempt++ {
		if attempt > 0 {
			delay := 50 * time.Millisecond
			if n, err := rand.Int(rand.Reader, big.NewInt(51)); err == nil {
				delay += time.Duration(n.Int64()) * time.Millisecond
			}
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return nil, "", "", 0, ctx.Err()
			case <-timer.C:
			}
		}
		row, err := st.GetProjectGitSSHKey(ctx, projectID)
		if err != nil {
			return nil, "", "", 0, err
		}
		sec, err := readProjectSSHKeySecretFromBackend(ctx, sb, projectID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				continue
			}
			return nil, "", "", 0, errors.New("failed to load project ssh key secret")
		}
		var env projectSSHKeyEnvelope
		if err := json.Unmarshal([]byte(sec.Value), &env); err != nil {
			continue
		}
		if env.Version != row.KeyVersion || env.Key == "" {
			continue
		}
		keyBytes := []byte(env.Key)
		signer, err := ssh.ParsePrivateKey(keyBytes)
		if err != nil {
			continue
		}
		if ssh.FingerprintSHA256(signer.PublicKey()) != row.Fingerprint {
			continue
		}
		return keyBytes, row.KnownHosts, row.KnownHostsSource, row.KeyVersion, nil
	}
	return nil, "", "", 0, ErrProjectSSHKeyRotating
}
