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

//go:build !no_sqlite

package hub

import (
	"bytes"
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
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func setProjectSSHKeyExperiment(t *testing.T, srv *Server, s store.Store, on bool) {
	t.Helper()
	if s != nil && srv.secretBackend == nil {
		srv.SetSecretBackend(secret.NewLocalBackend(s, "test-hub-id", ""))
	}
	setServerExperimentDefault(t, srv, experiments.ProjectSSHKey, on)
	require.Equal(t, on, srv.experimentEnabled(experiments.ProjectSSHKey))
}

func seedSSHKeyTestProjectRole(t *testing.T, s store.Store, userID, projectID, roleName string) {
	t.Helper()
	ctx := context.Background()
	rd, err := s.GetRoleDefinitionByName(ctx, roleName, store.RoleScopeProject)
	require.NoError(t, err)
	_, err = s.CreateRoleBinding(ctx, &store.RoleBinding{
		ID:               api.NewUUID(),
		RoleDefinitionID: rd.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      userID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          projectID,
	})
	require.NoError(t, err)
}

func testGenerateOpenSSHPEM(t *testing.T, key any) ([]byte, ssh.PublicKey) {
	t.Helper()
	block, err := ssh.MarshalPrivateKey(key, "")
	require.NoError(t, err)
	signer, err := ssh.NewSignerFromKey(key)
	require.NoError(t, err)
	return pem.EncodeToMemory(block), signer.PublicKey()
}

func startLoopbackKeyScanSSHServer(t *testing.T) (host string, port int, hostPub ssh.PublicKey, authAttempts *atomic.Int32) {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	hostSigner, err := ssh.NewSignerFromKey(priv)
	require.NoError(t, err)

	attempts := &atomic.Int32{}
	cfg := &ssh.ServerConfig{
		PublicKeyCallback: func(_ ssh.ConnMetadata, _ ssh.PublicKey) (*ssh.Permissions, error) {
			attempts.Add(1)
			return nil, errors.New("keyscan must never authenticate")
		},
		PasswordCallback: func(_ ssh.ConnMetadata, _ []byte) (*ssh.Permissions, error) {
			attempts.Add(1)
			return nil, errors.New("keyscan must never authenticate")
		},
	}
	cfg.AddHostKey(hostSigner)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer func() { _ = c.Close() }()
				sc, _, _, err := ssh.NewServerConn(c, cfg)
				if err == nil && sc != nil {
					_ = sc.Close()
				}
			}(conn)
		}
	}()

	tcpAddr := ln.Addr().(*net.TCPAddr)
	return "127.0.0.1", tcpAddr.Port, hostSigner.PublicKey(), attempts
}

func TestProjectGitSSHKey_ExperimentOffRefusal(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()
	proj := &store.Project{ID: api.NewUUID(), Name: "SSH Exp Off", Slug: "ssh-exp-off"}
	require.NoError(t, s.CreateProject(ctx, proj))

	// Experiment is off by default.
	require.False(t, srv.experimentEnabled(experiments.ProjectSSHKey))

	cases := []struct {
		method string
		path   string
		body   any
	}{
		{http.MethodGet, "/api/v1/projects/" + proj.ID + "/git/ssh-key", nil},
		{http.MethodPut, "/api/v1/projects/" + proj.ID + "/git/ssh-key", PutProjectGitSSHKeyRequest{Generate: true}},
		{http.MethodDelete, "/api/v1/projects/" + proj.ID + "/git/ssh-key", nil},
		{http.MethodGet, "/api/v1/projects/" + proj.ID + "/git/ssh-known-hosts", nil},
		{http.MethodPut, "/api/v1/projects/" + proj.ID + "/git/ssh-known-hosts", PutProjectGitSSHKnownHostsRequest{KnownHosts: "", ExpectedVersion: 1}},
		{http.MethodPost, "/api/v1/projects/" + proj.ID + "/git/ssh-known-hosts/scan", ScanProjectGitSSHKnownHostsRequest{Host: "github.com", Port: 22}},
	}
	for _, tc := range cases {
		rec := doRequest(t, srv, tc.method, tc.path, tc.body)
		assert.Equal(t, http.StatusNotFound, rec.Code, "%s %s must 404 when experiment is off", tc.method, tc.path)
	}
}

func TestProjectGitSSHKey_GenerateUploadGetDelete(t *testing.T) {
	srv, s := testServer(t)
	setProjectSSHKeyExperiment(t, srv, s, true)
	ctx := context.Background()

	proj := &store.Project{ID: api.NewUUID(), Name: "SSH CRUD", Slug: "ssh-crud"}
	require.NoError(t, s.CreateProject(ctx, proj))

	base := "/api/v1/projects/" + proj.ID + "/git/ssh-key"

	// Initially 404.
	rec := doRequest(t, srv, http.MethodGet, base, nil)
	assert.Equal(t, http.StatusNotFound, rec.Code)

	// Generate (create, version 1).
	rec = doRequest(t, srv, http.MethodPut, base, PutProjectGitSSHKeyRequest{Generate: true, ExpectedVersion: 0})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var created ProjectGitSSHKeyResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &created))
	assert.Equal(t, 1, created.Version)
	assert.Equal(t, "ssh-ed25519", created.KeyType)
	assert.True(t, strings.HasPrefix(created.Fingerprint, "SHA256:"))
	assert.True(t, strings.HasPrefix(created.PublicKey, "ssh-ed25519 "))
	assert.Nil(t, created.RotatedAt)
	assert.NotContains(t, rec.Body.String(), "PRIVATE KEY")

	// GET returns same metadata.
	rec = doRequest(t, srv, http.MethodGet, base, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	var fetched ProjectGitSSHKeyResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &fetched))
	assert.Equal(t, created.Fingerprint, fetched.Fingerprint)
	assert.Equal(t, 1, fetched.Version)

	// Rotate via uploaded ed25519 key.
	_, uploadPriv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	uploadPEM, uploadPub := testGenerateOpenSSHPEM(t, uploadPriv)
	rec = doRequest(t, srv, http.MethodPut, base, PutProjectGitSSHKeyRequest{
		PrivateKey:      string(uploadPEM),
		ExpectedVersion: 1,
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var rotated ProjectGitSSHKeyResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &rotated))
	assert.Equal(t, 2, rotated.Version)
	assert.Equal(t, ssh.FingerprintSHA256(uploadPub), rotated.Fingerprint)
	assert.NotNil(t, rotated.RotatedAt)

	// DELETE removes row and secret.
	rec = doRequest(t, srv, http.MethodDelete, base, nil)
	assert.Equal(t, http.StatusNoContent, rec.Code)

	rec = doRequest(t, srv, http.MethodGet, base, nil)
	assert.Equal(t, http.StatusNotFound, rec.Code)

	_, err = srv.secretBackend.Get(ctx, store.ProjectGitSSHKeySecretName, store.ScopeProject, proj.ID)
	assert.ErrorIs(t, err, store.ErrNotFound)

	// Second DELETE returns 404.
	rec = doRequest(t, srv, http.MethodDelete, base, nil)
	assert.Equal(t, http.StatusNotFound, rec.Code)
}

func TestProjectGitSSHKey_AdmissionTable(t *testing.T) {
	_, edPriv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	edPEM, _ := testGenerateOpenSSHPEM(t, edPriv)

	p256Priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	p256PEM, _ := testGenerateOpenSSHPEM(t, p256Priv)

	p384Priv, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	require.NoError(t, err)
	p384PEM, _ := testGenerateOpenSSHPEM(t, p384Priv)

	p521Priv, err := ecdsa.GenerateKey(elliptic.P521(), rand.Reader)
	require.NoError(t, err)
	p521PEM, _ := testGenerateOpenSSHPEM(t, p521Priv)

	rsa3072Priv, err := rsa.GenerateKey(rand.Reader, 3072)
	require.NoError(t, err)
	rsa3072PEM, _ := testGenerateOpenSSHPEM(t, rsa3072Priv)

	rsa2048Priv, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	rsa2048PEM, _ := testGenerateOpenSSHPEM(t, rsa2048Priv)

	encBlock, err := ssh.MarshalPrivateKeyWithPassphrase(edPriv, "", []byte("passphrase"))
	require.NoError(t, err)
	encPEM := pem.EncodeToMemory(encBlock)

	cases := []struct {
		name    string
		raw     []byte
		wantOK  bool
		wantErr error
	}{
		{"ed25519", edPEM, true, nil},
		{"ecdsa-p256", p256PEM, true, nil},
		{"ecdsa-p384", p384PEM, true, nil},
		{"rsa-3072", rsa3072PEM, true, nil},
		{"ecdsa-p521-rejected", p521PEM, false, errSSHKeyUnsupportedType},
		{"rsa-2048-rejected", rsa2048PEM, false, errSSHKeyRSATooSmall},
		{"passphrase-protected-rejected", encPEM, false, errSSHKeyPassphrase},
		{"certificate-rejected", []byte("ssh-ed25519-cert-v01@openssh.com AAAA"), false, errSSHKeyCertificate},
		{"garbage-rejected", []byte("not-a-key-SENTINEL-SECRET-INPUT"), false, errSSHKeyInvalid},
		{"empty-rejected", nil, false, errSSHKeyInvalid},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			admitted, err := parseAndAdmitSSHPrivateKey(tc.raw)
			if tc.wantOK {
				require.NoError(t, err)
				assert.NotEmpty(t, admitted.PublicKey)
				assert.True(t, strings.HasPrefix(admitted.Fingerprint, "SHA256:"))
				assert.NotEmpty(t, admitted.PrivateKeyPEM)
			} else {
				require.ErrorIs(t, err, tc.wantErr)
				assert.NotContains(t, err.Error(), "SENTINEL-SECRET-INPUT")
			}
		})
	}
}

func TestProjectGitSSHKey_CASRace409(t *testing.T) {
	srv, s := testServer(t)
	setProjectSSHKeyExperiment(t, srv, s, true)
	ctx := context.Background()

	proj := &store.Project{ID: api.NewUUID(), Name: "SSH CAS", Slug: "ssh-cas"}
	require.NoError(t, s.CreateProject(ctx, proj))
	keyURL := "/api/v1/projects/" + proj.ID + "/git/ssh-key"
	khURL := "/api/v1/projects/" + proj.ID + "/git/ssh-known-hosts"

	// Create version 1.
	rec := doRequest(t, srv, http.MethodPut, keyURL, PutProjectGitSSHKeyRequest{Generate: true, ExpectedVersion: 0})
	require.Equal(t, http.StatusCreated, rec.Code)

	// Second create with expected_version=0 -> 409.
	rec = doRequest(t, srv, http.MethodPut, keyURL, PutProjectGitSSHKeyRequest{Generate: true, ExpectedVersion: 0})
	assert.Equal(t, http.StatusConflict, rec.Code)

	// Rotate with stale expected_version=99 -> 409.
	rec = doRequest(t, srv, http.MethodPut, keyURL, PutProjectGitSSHKeyRequest{Generate: true, ExpectedVersion: 99})
	assert.Equal(t, http.StatusConflict, rec.Code)

	// Rotate with version=1 succeeds -> version=2.
	rec = doRequest(t, srv, http.MethodPut, keyURL, PutProjectGitSSHKeyRequest{Generate: true, ExpectedVersion: 1})
	require.Equal(t, http.StatusOK, rec.Code)

	// Replay version=1 on known_hosts -> 409.
	rec = doRequest(t, srv, http.MethodPut, khURL, PutProjectGitSSHKnownHostsRequest{
		KnownHosts:      "",
		ExpectedVersion: 1,
	})
	assert.Equal(t, http.StatusConflict, rec.Code)
}

func TestProjectGitSSHKey_AuthzNonAdminCannotMutate(t *testing.T) {
	srv, s := testServer(t)
	setProjectSSHKeyExperiment(t, srv, s, true)
	ctx := context.Background()

	owner := &store.User{ID: api.NewUUID(), Email: "ssh-owner@example.com", DisplayName: "Owner", Role: store.UserRoleMember, Status: "active"}
	member := &store.User{ID: api.NewUUID(), Email: "ssh-member@example.com", DisplayName: "Member", Role: store.UserRoleMember, Status: "active"}
	outsider := &store.User{ID: api.NewUUID(), Email: "ssh-outsider@example.com", DisplayName: "Outsider", Role: store.UserRoleMember, Status: "active"}
	require.NoError(t, s.CreateUser(ctx, owner))
	require.NoError(t, s.CreateUser(ctx, member))
	require.NoError(t, s.CreateUser(ctx, outsider))

	proj := &store.Project{ID: api.NewUUID(), Name: "SSH Authz", Slug: "ssh-authz", OwnerID: owner.ID}
	require.NoError(t, s.CreateProject(ctx, proj))
	seedSSHKeyTestProjectRole(t, s, owner.ID, proj.ID, "project-owner")
	seedSSHKeyTestProjectRole(t, s, member.ID, proj.ID, "project-member")

	base := "/api/v1/projects/" + proj.ID + "/git"

	// Owner can create.
	rec := doRequestAsUser(t, srv, owner, http.MethodPut, base+"/ssh-key", PutProjectGitSSHKeyRequest{Generate: true})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())

	// Member can read key & known_hosts, but cannot mutate or scan.
	rec = doRequestAsUser(t, srv, member, http.MethodGet, base+"/ssh-key", nil)
	assert.Equal(t, http.StatusOK, rec.Code)
	rec = doRequestAsUser(t, srv, member, http.MethodGet, base+"/ssh-known-hosts", nil)
	assert.Equal(t, http.StatusOK, rec.Code)

	rec = doRequestAsUser(t, srv, member, http.MethodPut, base+"/ssh-key", PutProjectGitSSHKeyRequest{Generate: true, ExpectedVersion: 1})
	assert.Equal(t, http.StatusForbidden, rec.Code)
	rec = doRequestAsUser(t, srv, member, http.MethodDelete, base+"/ssh-key", nil)
	assert.Equal(t, http.StatusForbidden, rec.Code)
	rec = doRequestAsUser(t, srv, member, http.MethodPut, base+"/ssh-known-hosts", PutProjectGitSSHKnownHostsRequest{KnownHosts: "", ExpectedVersion: 1})
	assert.Equal(t, http.StatusForbidden, rec.Code)
	rec = doRequestAsUser(t, srv, member, http.MethodPost, base+"/ssh-known-hosts/scan", ScanProjectGitSSHKnownHostsRequest{Host: "github.com", Port: 22})
	assert.Equal(t, http.StatusForbidden, rec.Code)

	// Outsider cannot read or mutate.
	rec = doRequestAsUser(t, srv, outsider, http.MethodGet, base+"/ssh-key", nil)
	assert.Equal(t, http.StatusForbidden, rec.Code)

	// Agent-JWT principal (even with full project agent role) can read public
	// metadata on GET /git/ssh-key, must get 403 on all mutations and scan,
	// and must get 404 on generic secrets/SCION_GIT_SSH_KEY.
	ag := &store.Agent{
		ID:        api.NewUUID(),
		Slug:      "ssh-authz-agent",
		Name:      "SSH Authz Agent",
		ProjectID: proj.ID,
		OwnerID:   owner.ID,
		Phase:     "running",
	}
	require.NoError(t, s.CreateAgent(ctx, ag))
	agentToken, err := srv.GenerateAgentToken(ag.ID, proj.ID, nil, AgentRoleFull, nil)
	require.NoError(t, err)

	rec = doRequestWithAgentToken(t, srv, http.MethodGet, base+"/ssh-key", nil, agentToken)
	assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.NotContains(t, rec.Body.String(), "PRIVATE KEY")

	rec = doRequestWithAgentToken(t, srv, http.MethodPut, base+"/ssh-key", PutProjectGitSSHKeyRequest{Generate: true, ExpectedVersion: 1}, agentToken)
	assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	rec = doRequestWithAgentToken(t, srv, http.MethodDelete, base+"/ssh-key", nil, agentToken)
	assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	rec = doRequestWithAgentToken(t, srv, http.MethodPut, base+"/ssh-known-hosts", PutProjectGitSSHKnownHostsRequest{KnownHosts: "", ExpectedVersion: 1}, agentToken)
	assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	rec = doRequestWithAgentToken(t, srv, http.MethodPost, base+"/ssh-known-hosts/scan", ScanProjectGitSSHKnownHostsRequest{Host: "github.com", Port: 22}, agentToken)
	assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())

	rec = doRequestWithAgentToken(t, srv, http.MethodGet, "/api/v1/secrets/"+store.ProjectGitSSHKeySecretName+"?scope=project&scopeId="+proj.ID, nil, agentToken)
	assert.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
}

func TestProjectGitSSHKnownHosts_PinAndScan(t *testing.T) {
	srv, s := testServer(t)
	setProjectSSHKeyExperiment(t, srv, s, true)
	ctx := context.Background()

	proj := &store.Project{ID: api.NewUUID(), Name: "SSH Scan", Slug: "ssh-scan"}
	require.NoError(t, s.CreateProject(ctx, proj))
	base := "/api/v1/projects/" + proj.ID + "/git"

	// Create key v=1.
	rec := doRequest(t, srv, http.MethodPut, base+"/ssh-key", PutProjectGitSSHKeyRequest{Generate: true})
	require.Equal(t, http.StatusCreated, rec.Code)

	// Start loopback fake sshd.
	host, port, hostPub, authAttempts := startLoopbackKeyScanSSHServer(t)

	// Without test dial override on a hosted server, NetworkVetted must refuse loopback!
	srv.config.Workstation = false
	rec = doRequest(t, srv, http.MethodPost, base+"/ssh-known-hosts/scan", ScanProjectGitSSHKnownHostsRequest{
		Host: host,
		Port: port,
	})
	assert.Equal(t, http.StatusBadRequest, rec.Code, "hosted NetworkVetted must refuse loopback scan")

	// With test dialer wired to loopback, scan succeeds, never authenticates, and persists nothing (no TOFU).
	srv.sshKeyScanDialFn = func(ctx context.Context, h string, p int) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "tcp", net.JoinHostPort(h, strconv.Itoa(p)))
	}
	rec = doRequest(t, srv, http.MethodPost, base+"/ssh-known-hosts/scan", ScanProjectGitSSHKnownHostsRequest{
		Host: host,
		Port: port,
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Zero(t, authAttempts.Load(), "keyscan must never attempt SSH authentication")

	var scanResp ScanProjectGitSSHKnownHostsResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &scanResp))
	require.Len(t, scanResp.Keys, 1)
	assert.Equal(t, ssh.FingerprintSHA256(hostPub), scanResp.Keys[0].Fingerprint)
	assert.Contains(t, scanResp.KnownHosts, fmt.Sprintf("[%s]:%d", host, port))

	// Verify NO TOFU: known_hosts is still empty in DB.
	rec = doRequest(t, srv, http.MethodGet, base+"/ssh-known-hosts", nil)
	require.Equal(t, http.StatusOK, rec.Code)
	var khResp ProjectGitSSHKnownHostsResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &khResp))
	assert.Empty(t, khResp.KnownHosts)

	// Validation rejects markers, multi-host, wildcards, hashed hosts.
	pubText := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(hostPub)))
	for _, bad := range []string{
		"@revoked git.example.com " + pubText,
		"@cert-authority git.example.com " + pubText,
		"git.example.com,other.example.com " + pubText,
		"*.example.com " + pubText,
		"|1|abc=|def= " + pubText,
		"git.example.com " + pubText + "\nother.example.com " + pubText,
		"not a known_hosts line",
	} {
		rec = doRequest(t, srv, http.MethodPut, base+"/ssh-known-hosts", PutProjectGitSSHKnownHostsRequest{
			KnownHosts:      bad,
			ExpectedVersion: 1,
		})
		assert.Equal(t, http.StatusBadRequest, rec.Code, "expected 400 for %q", bad)
	}

	// Pinning valid scanned known_hosts increments version to 2 and keeps loadProjectSSHIdentity valid!
	rec = doRequest(t, srv, http.MethodPut, base+"/ssh-known-hosts", PutProjectGitSSHKnownHostsRequest{
		KnownHosts:      scanResp.KnownHosts,
		Source:          store.SSHKnownHostsSourceScanned,
		ExpectedVersion: 1,
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &khResp))
	assert.Equal(t, 2, khResp.Version)
	assert.Equal(t, store.SSHKnownHostsSourceScanned, khResp.KnownHostsSource)

	keyBytes, kh, src, err := srv.loadProjectSSHIdentity(ctx, proj.ID)
	require.NoError(t, err)
	assert.NotEmpty(t, keyBytes)
	assert.Equal(t, scanResp.KnownHosts, kh)
	assert.Equal(t, store.SSHKnownHostsSourceScanned, src)
}

func TestProjectGitSSHKey_NoKeyBytesInResponsesErrorsOrLogs(t *testing.T) {
	var logBuf bytes.Buffer
	origLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(origLogger) })

	srv, s := testServer(t)
	setProjectSSHKeyExperiment(t, srv, s, true)
	ctx := context.Background()

	proj := &store.Project{ID: api.NewUUID(), Name: "SSH NoLeak", Slug: "ssh-noleak"}
	require.NoError(t, s.CreateProject(ctx, proj))
	base := "/api/v1/projects/" + proj.ID + "/git/ssh-key"

	_, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	pemBytes, _ := testGenerateOpenSSHPEM(t, priv)
	pemLines := strings.Split(strings.TrimSpace(string(pemBytes)), "\n")
	require.GreaterOrEqual(t, len(pemLines), 3)
	secretMiddle := pemLines[1] // base64 body of the private key

	// Upload valid key.
	rec := doRequest(t, srv, http.MethodPut, base, PutProjectGitSSHKeyRequest{PrivateKey: string(pemBytes)})
	require.Equal(t, http.StatusCreated, rec.Code)
	assert.NotContains(t, rec.Body.String(), secretMiddle)
	assert.NotContains(t, rec.Body.String(), "PRIVATE KEY")

	// GET response never leaks key bytes.
	rec = doRequest(t, srv, http.MethodGet, base, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.NotContains(t, rec.Body.String(), secretMiddle)

	// Invalid upload with sentinel never echoes input in error or logs.
	const badSentinel = "UNIQUE-BAD-KEY-SENTINEL-987654"
	rec = doRequest(t, srv, http.MethodPut, base, PutProjectGitSSHKeyRequest{PrivateKey: badSentinel, ExpectedVersion: 1})
	require.Equal(t, http.StatusBadRequest, rec.Code)
	assert.NotContains(t, rec.Body.String(), badSentinel)

	// Delete.
	rec = doRequest(t, srv, http.MethodDelete, base, nil)
	require.Equal(t, http.StatusNoContent, rec.Code)

	// Captured logs must never contain key material or sentinel.
	logs := logBuf.String()
	assert.NotContains(t, logs, secretMiddle)
	assert.NotContains(t, logs, "BEGIN OPENSSH PRIVATE KEY")
	assert.NotContains(t, logs, badSentinel)
}

func TestProjectGitSSHKey_TornRotationReadRefuses(t *testing.T) {
	srv, s := testServer(t)
	setProjectSSHKeyExperiment(t, srv, s, true)
	ctx := context.Background()

	proj := &store.Project{ID: api.NewUUID(), Name: "SSH Torn", Slug: "ssh-torn"}
	require.NoError(t, s.CreateProject(ctx, proj))
	base := "/api/v1/projects/" + proj.ID + "/git/ssh-key"

	rec := doRequest(t, srv, http.MethodPut, base, PutProjectGitSSHKeyRequest{Generate: true})
	require.Equal(t, http.StatusCreated, rec.Code)

	// Happy path succeeds.
	keyBytes, _, _, err := srv.loadProjectSSHIdentity(ctx, proj.ID)
	require.NoError(t, err)
	require.NotEmpty(t, keyBytes)

	// Case 1: envelope.v != row.version -> refuses with ErrProjectSSHKeyRotating.
	staleEnv, err := json.Marshal(projectSSHKeyEnvelope{Version: 99, Key: string(keyBytes)})
	require.NoError(t, err)
	_, _, err = srv.secretBackend.Set(ctx, &secret.SetSecretInput{
		Name:          store.ProjectGitSSHKeySecretName,
		Value:         string(staleEnv),
		SecretType:    store.SecretTypeInternal,
		InjectionMode: store.InjectionModeAsNeeded,
		Scope:         store.ScopeProject,
		ScopeID:       proj.ID,
	})
	require.NoError(t, err)
	_, _, _, err = srv.loadProjectSSHIdentity(ctx, proj.ID)
	assert.ErrorIs(t, err, ErrProjectSSHKeyRotating)

	// Case 2: envelope.v == row.version, but key fingerprint != row.fingerprint -> refuses with ErrProjectSSHKeyRotating.
	_, otherPriv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	otherPEM, _ := testGenerateOpenSSHPEM(t, otherPriv)
	mismatchEnv, err := json.Marshal(projectSSHKeyEnvelope{Version: 1, Key: string(otherPEM)})
	require.NoError(t, err)
	_, _, err = srv.secretBackend.Set(ctx, &secret.SetSecretInput{
		Name:          store.ProjectGitSSHKeySecretName,
		Value:         string(mismatchEnv),
		SecretType:    store.SecretTypeInternal,
		InjectionMode: store.InjectionModeAsNeeded,
		Scope:         store.ScopeProject,
		ScopeID:       proj.ID,
	})
	require.NoError(t, err)
	_, _, _, err = srv.loadProjectSSHIdentity(ctx, proj.ID)
	assert.ErrorIs(t, err, ErrProjectSSHKeyRotating)

	// Case 3: secret missing while row exists -> refuses with ErrProjectSSHKeyRotating.
	require.NoError(t, srv.secretBackend.Delete(ctx, store.ProjectGitSSHKeySecretName, store.ScopeProject, proj.ID))
	_, _, _, err = srv.loadProjectSSHIdentity(ctx, proj.ID)
	assert.ErrorIs(t, err, ErrProjectSSHKeyRotating)
}

func TestProjectGitSSHKey_HiddenFromGenericSecretsAPI(t *testing.T) {
	srv, s := testServer(t)
	setProjectSSHKeyExperiment(t, srv, s, true)
	ctx := context.Background()

	proj := &store.Project{ID: api.NewUUID(), Name: "SSH Secret Hide", Slug: "ssh-secret-hide"}
	require.NoError(t, s.CreateProject(ctx, proj))

	rec := doRequest(t, srv, http.MethodPut, "/api/v1/projects/"+proj.ID+"/git/ssh-key", PutProjectGitSSHKeyRequest{Generate: true})
	require.Equal(t, http.StatusCreated, rec.Code)

	// Generic secrets list must never include SCION_GIT_SSH_KEY.
	rec = doRequest(t, srv, http.MethodGet, "/api/v1/secrets?scope=project&scopeId="+proj.ID, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.NotContains(t, rec.Body.String(), store.ProjectGitSSHKeySecretName)

	// Generic secret GET must return 404.
	rec = doRequest(t, srv, http.MethodGet, "/api/v1/secrets/"+store.ProjectGitSSHKeySecretName+"?scope=project&scopeId="+proj.ID, nil)
	assert.Equal(t, http.StatusNotFound, rec.Code)

	// Generic secret PUT must refuse as a reserved name (400), and DELETE must refuse (409 internal_secret), leaving the key untouched.
	rec = doRequest(t, srv, http.MethodPut, "/api/v1/secrets/"+store.ProjectGitSSHKeySecretName, map[string]string{
		"scope":   store.ScopeProject,
		"scopeId": proj.ID,
		"value":   "b3ZlcndyaXRlLWF0dGVtcHQ=",
		"type":    "on_demand",
	})
	assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())

	rec = doRequest(t, srv, http.MethodDelete, "/api/v1/secrets/"+store.ProjectGitSSHKeySecretName+"?scope=project&scopeId="+proj.ID, nil)
	assert.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())

	// Key remains intact and readable via loadProjectSSHIdentity.
	keyBytes, _, _, err := srv.loadProjectSSHIdentity(ctx, proj.ID)
	require.NoError(t, err)
	assert.NotEmpty(t, keyBytes)
}

func TestProjectGitSSHKey_ProjectDeleteRemovesRowAndSecret(t *testing.T) {
	srv, s := testServer(t)
	setProjectSSHKeyExperiment(t, srv, s, true)
	ctx := context.Background()

	owner := &store.User{ID: api.NewUUID(), Email: "ssh-del-owner@example.com", DisplayName: "Del Owner", Role: store.UserRoleMember, Status: "active"}
	require.NoError(t, s.CreateUser(ctx, owner))

	proj := &store.Project{ID: api.NewUUID(), Name: "SSH Delete Cascade", Slug: "ssh-delete-cascade", OwnerID: owner.ID}
	require.NoError(t, s.CreateProject(ctx, proj))
	seedSSHKeyTestProjectRole(t, s, owner.ID, proj.ID, "project-owner")

	// Generate SSH key.
	rec := doRequestAsUser(t, srv, owner, http.MethodPut, "/api/v1/projects/"+proj.ID+"/git/ssh-key", PutProjectGitSSHKeyRequest{Generate: true})
	require.Equal(t, http.StatusCreated, rec.Code)

	// Confirm row and secret exist.
	_, err := s.GetProjectGitSSHKey(ctx, proj.ID)
	require.NoError(t, err)
	_, err = srv.secretBackend.Get(ctx, store.ProjectGitSSHKeySecretName, store.ScopeProject, proj.ID)
	require.NoError(t, err)

	// Delete the project via HTTP (full session owner).
	delRec := doRequestAsUser(t, srv, owner, http.MethodDelete, "/api/v1/projects/"+proj.ID, nil)
	require.True(t, delRec.Code == http.StatusNoContent || delRec.Code == http.StatusOK, "project delete status=%d body=%s", delRec.Code, delRec.Body.String())

	// Both the project_git_ssh_keys row AND the SCION_GIT_SSH_KEY secret must be gone.
	_, err = s.GetProjectGitSSHKey(ctx, proj.ID)
	assert.ErrorIs(t, err, store.ErrNotFound)
	_, err = srv.secretBackend.Get(ctx, store.ProjectGitSSHKeySecretName, store.ScopeProject, proj.ID)
	assert.ErrorIs(t, err, store.ErrNotFound)
}

// spySecretBackend counts Get/Set/Delete calls while delegating to inner.
type spySecretBackend struct {
	secret.SecretBackend
	calls atomic.Int32
}

func (b *spySecretBackend) Get(ctx context.Context, name, scope, scopeID string) (*secret.SecretWithValue, error) {
	b.calls.Add(1)
	return b.SecretBackend.Get(ctx, name, scope, scopeID)
}

func (b *spySecretBackend) Set(ctx context.Context, input *secret.SetSecretInput) (bool, *secret.SecretMeta, error) {
	b.calls.Add(1)
	return b.SecretBackend.Set(ctx, input)
}

func (b *spySecretBackend) Delete(ctx context.Context, name, scope, scopeID string) error {
	b.calls.Add(1)
	return b.SecretBackend.Delete(ctx, name, scope, scopeID)
}

func TestProjectGitSSHKnownHosts_NeverTouchesSecretBackend(t *testing.T) {
	srv, s := testServer(t)
	setProjectSSHKeyExperiment(t, srv, s, true)
	ctx := context.Background()

	proj := &store.Project{ID: api.NewUUID(), Name: "SSH KH NoSecret", Slug: "ssh-kh-nosecret"}
	require.NoError(t, s.CreateProject(ctx, proj))
	base := "/api/v1/projects/" + proj.ID + "/git"

	// Create key (version=1, key_version=1).
	rec := doRequest(t, srv, http.MethodPut, base+"/ssh-key", PutProjectGitSSHKeyRequest{Generate: true})
	require.Equal(t, http.StatusCreated, rec.Code)

	// Wrap secret backend with spy and reset counter.
	spy := &spySecretBackend{SecretBackend: srv.secretBackend}
	srv.SetSecretBackend(spy)

	_, hostPriv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	_, hostPub := testGenerateOpenSSHPEM(t, hostPriv)
	khLine := "git.example.com " + strings.TrimSpace(string(ssh.MarshalAuthorizedKey(hostPub)))

	// PUT known_hosts must never call the secret backend.
	rec = doRequest(t, srv, http.MethodPut, base+"/ssh-known-hosts", PutProjectGitSSHKnownHostsRequest{
		KnownHosts:      khLine,
		Source:          store.SSHKnownHostsSourcePinned,
		ExpectedVersion: 1,
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Zero(t, spy.calls.Load(), "PUT ssh-known-hosts must never read or write the secret backend")

	// Row version bumped to 2 while key_version stayed 1; reader still succeeds!
	row, err := s.GetProjectGitSSHKey(ctx, proj.ID)
	require.NoError(t, err)
	assert.Equal(t, 2, row.Version)
	assert.Equal(t, 1, row.KeyVersion)

	keyBytes, kh, src, err := srv.loadProjectSSHIdentity(ctx, proj.ID)
	require.NoError(t, err)
	assert.NotEmpty(t, keyBytes)
	assert.Equal(t, khLine, kh)
	assert.Equal(t, store.SSHKnownHostsSourcePinned, src)
}

func TestProjectGitSSHKey_KnownHostsLosingCASRaceLeavesNewKeyReadable(t *testing.T) {
	srv, s := testServer(t)
	setProjectSSHKeyExperiment(t, srv, s, true)
	ctx := context.Background()

	proj := &store.Project{ID: api.NewUUID(), Name: "SSH KH Race", Slug: "ssh-kh-race"}
	require.NoError(t, s.CreateProject(ctx, proj))
	base := "/api/v1/projects/" + proj.ID + "/git"

	// Initial key (version=1, key_version=1).
	rec := doRequest(t, srv, http.MethodPut, base+"/ssh-key", PutProjectGitSSHKeyRequest{Generate: true})
	require.Equal(t, http.StatusCreated, rec.Code)

	// Key PUT wins at expected_version=1 -> version=2, key_version=2, new key written.
	_, newPriv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	newPEM, newPub := testGenerateOpenSSHPEM(t, newPriv)
	rec = doRequest(t, srv, http.MethodPut, base+"/ssh-key", PutProjectGitSSHKeyRequest{
		PrivateKey:      string(newPEM),
		ExpectedVersion: 1,
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	// Concurrent/stale known_hosts PUT at expected_version=1 loses CAS (409) and never touches secret.
	_, hostPriv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	_, hostPub := testGenerateOpenSSHPEM(t, hostPriv)
	khLine := "git.example.com " + strings.TrimSpace(string(ssh.MarshalAuthorizedKey(hostPub)))

	rec = doRequest(t, srv, http.MethodPut, base+"/ssh-known-hosts", PutProjectGitSSHKnownHostsRequest{
		KnownHosts:      khLine,
		Source:          store.SSHKnownHostsSourcePinned,
		ExpectedVersion: 1,
	})
	assert.Equal(t, http.StatusConflict, rec.Code)

	// Reader must cleanly load the NEW key (no stuck ErrProjectSSHKeyRotating).
	keyBytes, _, _, err := srv.loadProjectSSHIdentity(ctx, proj.ID)
	require.NoError(t, err)
	signer, err := ssh.ParsePrivateKey(keyBytes)
	require.NoError(t, err)
	assert.Equal(t, ssh.FingerprintSHA256(newPub), ssh.FingerprintSHA256(signer.PublicKey()))
}

// casRaceHookSecretBackend wraps a SecretBackend and runs an optional hook on
// the first Set call for SCION_GIT_SSH_KEY before delegating, allowing tests
// to deterministically interleave a concurrent CAS update during a key PUT.
type casRaceHookSecretBackend struct {
	secret.SecretBackend
	onFirstSet func(ctx context.Context)
	fired      atomic.Bool
}

func (b *casRaceHookSecretBackend) Set(ctx context.Context, input *secret.SetSecretInput) (bool, *secret.SecretMeta, error) {
	if input.Name == store.ProjectGitSSHKeySecretName && b.onFirstSet != nil && b.fired.CompareAndSwap(false, true) {
		b.onFirstSet(ctx)
	}
	return b.SecretBackend.Set(ctx, input)
}

func TestProjectGitSSHKey_KeyPUTLosingToKnownHostsRestoresPriorSecret(t *testing.T) {
	srv, s := testServer(t)
	setProjectSSHKeyExperiment(t, srv, s, true)
	ctx := context.Background()

	proj := &store.Project{ID: api.NewUUID(), Name: "SSH Key vs KH Race", Slug: "ssh-key-vs-kh-race"}
	require.NoError(t, s.CreateProject(ctx, proj))
	base := "/api/v1/projects/" + proj.ID + "/git"

	// Create initial key (version=1, key_version=1).
	_, origPriv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	origPEM, origPub := testGenerateOpenSSHPEM(t, origPriv)
	rec := doRequest(t, srv, http.MethodPut, base+"/ssh-key", PutProjectGitSSHKeyRequest{
		PrivateKey: string(origPEM),
	})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())

	// Interleave a known_hosts CAS update right before the rotating key PUT writes its secret.
	_, hostPriv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	_, hostPub := testGenerateOpenSSHPEM(t, hostPriv)
	khLine := "git.example.com " + strings.TrimSpace(string(ssh.MarshalAuthorizedKey(hostPub)))

	hook := &casRaceHookSecretBackend{
		SecretBackend: srv.secretBackend,
		onFirstSet: func(hctx context.Context) {
			_, khErr := s.UpdateProjectGitSSHKnownHostsCAS(hctx, proj.ID, 1, khLine, store.SSHKnownHostsSourcePinned)
			require.NoError(t, khErr)
		},
	}
	srv.SetSecretBackend(hook)

	// Rotating key PUT with expected_version=1 writes v=2, then loses CAS (409)
	// because known_hosts bumped version to 2 while keeping key_version=1.
	rec = doRequest(t, srv, http.MethodPut, base+"/ssh-key", PutProjectGitSSHKeyRequest{
		Generate:        true,
		ExpectedVersion: 1,
	})
	require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())

	// Prior secret envelope must have been restored so readers still load the original key + new pin.
	keyBytes, kh, _, err := srv.loadProjectSSHIdentity(ctx, proj.ID)
	require.NoError(t, err)
	signer, err := ssh.ParsePrivateKey(keyBytes)
	require.NoError(t, err)
	assert.Equal(t, ssh.FingerprintSHA256(origPub), ssh.FingerprintSHA256(signer.PublicKey()))
	assert.Equal(t, khLine, kh)
}

func TestProjectGitSSHKey_KeyPUTLosingToConcurrentKeyPUT(t *testing.T) {
	srv, s := testServer(t)
	setProjectSSHKeyExperiment(t, srv, s, true)
	ctx := context.Background()

	proj := &store.Project{ID: api.NewUUID(), Name: "SSH Key vs Key Race", Slug: "ssh-key-vs-key-race"}
	require.NoError(t, s.CreateProject(ctx, proj))
	base := "/api/v1/projects/" + proj.ID + "/git"

	// Create initial key (version=1, key_version=1).
	rec := doRequest(t, srv, http.MethodPut, base+"/ssh-key", PutProjectGitSSHKeyRequest{Generate: true})
	require.Equal(t, http.StatusCreated, rec.Code)

	// Simulate a concurrent winning key PUT completing right before the losing
	// key PUT writes its secret envelope (so the loser overwrites the winner's
	// secret and then loses the row CAS).
	_, winPriv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	winPEM, winPub := testGenerateOpenSSHPEM(t, winPriv)
	winEnv, err := json.Marshal(projectSSHKeyEnvelope{Version: 2, Key: string(winPEM)})
	require.NoError(t, err)
	baseBackend := srv.secretBackend

	hook := &casRaceHookSecretBackend{
		SecretBackend: baseBackend,
		onFirstSet: func(hctx context.Context) {
			_, _, sErr := baseBackend.Set(hctx, &secret.SetSecretInput{
				Name:          store.ProjectGitSSHKeySecretName,
				Value:         string(winEnv),
				SecretType:    store.SecretTypeInternal,
				InjectionMode: store.InjectionModeAsNeeded,
				Scope:         store.ScopeProject,
				ScopeID:       proj.ID,
			})
			require.NoError(t, sErr)
			_, rErr := s.UpdateProjectGitSSHKeyCAS(hctx, proj.ID, 1, &store.ProjectGitSSHKey{
				PublicKey:   strings.TrimSpace(string(ssh.MarshalAuthorizedKey(winPub))),
				Fingerprint: ssh.FingerprintSHA256(winPub),
				KeyType:     winPub.Type(),
			})
			require.NoError(t, rErr)
		},
	}
	srv.SetSecretBackend(hook)

	// Losing key PUT gets 409 and must NOT clobber the moved key_version with the old v1 envelope.
	rec = doRequest(t, srv, http.MethodPut, base+"/ssh-key", PutProjectGitSSHKeyRequest{
		Generate:        true,
		ExpectedVersion: 1,
	})
	require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())

	// Reader fails closed with the actionable mismatch message (telling the user to rotate).
	_, _, _, err = srv.loadProjectSSHIdentity(ctx, proj.ID)
	require.ErrorIs(t, err, ErrProjectSSHKeyRotating)
	assert.Contains(t, err.Error(), "rotate the key")

	// A subsequent rotation at expected_version=2 recovers cleanly.
	srv.SetSecretBackend(baseBackend)
	rec = doRequest(t, srv, http.MethodPut, base+"/ssh-key", PutProjectGitSSHKeyRequest{
		Generate:        true,
		ExpectedVersion: 2,
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	_, _, _, err = srv.loadProjectSSHIdentity(ctx, proj.ID)
	require.NoError(t, err)
}

type deleteRecordingSecretBackend struct {
	secret.SecretBackend
	deleted      []string
	failFirstKey string
	failedOnce   atomic.Bool
}

func (b *deleteRecordingSecretBackend) Delete(ctx context.Context, key, scope, scopeID string) error {
	if scope == store.ScopeProject {
		if b.failFirstKey == key && b.failedOnce.CompareAndSwap(false, true) {
			return errors.New("transient backend error")
		}
		b.deleted = append(b.deleted, key)
	}
	return b.SecretBackend.Delete(ctx, key, scope, scopeID)
}

func TestProjectDelete_RemovesProjectSecretsFromExternalBackendWithRetry(t *testing.T) {
	srv, s := testServer(t)
	setProjectSSHKeyExperiment(t, srv, s, true)
	ctx := context.Background()

	proj := &store.Project{ID: api.NewUUID(), Name: "SSH Del Ext", Slug: "ssh-del-ext"}
	require.NoError(t, s.CreateProject(ctx, proj))

	// Create both the internal SSH key secret and a regular project secret.
	rec := doRequest(t, srv, http.MethodPut, "/api/v1/projects/"+proj.ID+"/git/ssh-key", PutProjectGitSSHKeyRequest{Generate: true})
	require.Equal(t, http.StatusCreated, rec.Code)

	_, _, err := srv.secretBackend.Set(ctx, &secret.SetSecretInput{
		Name: "PROJECT_OTHER_SECRET", Value: "val", SecretType: store.SecretTypeEnvironment,
		Target: "PROJECT_OTHER_SECRET", Scope: store.ScopeProject, ScopeID: proj.ID,
		CreatedBy: DevUserID, UpdatedBy: DevUserID,
	})
	require.NoError(t, err)

	// Wrap backend with a spy that records Delete calls and injects a transient
	// failure on the first Delete of SCION_GIT_SSH_KEY to exercise the retry.
	recBackend := &deleteRecordingSecretBackend{
		SecretBackend: srv.secretBackend,
		failFirstKey:  store.ProjectGitSSHKeySecretName,
	}
	srv.SetSecretBackend(recBackend)

	rec = doRequest(t, srv, http.MethodDelete, "/api/v1/projects/"+proj.ID, nil)
	require.True(t, rec.Code == http.StatusNoContent || rec.Code == http.StatusOK, "delete status %d: %s", rec.Code, rec.Body.String())

	assert.True(t, recBackend.failedOnce.Load(), "transient failure should have been triggered on first attempt")
	assert.Contains(t, recBackend.deleted, store.ProjectGitSSHKeySecretName)
	assert.Contains(t, recBackend.deleted, "PROJECT_OTHER_SECRET")
}

func TestProjectGitSSHKey_ReservedNameRejectedInGenericSecretWrites(t *testing.T) {
	srv, s := testServer(t)
	setProjectSSHKeyExperiment(t, srv, s, true)
	ctx := context.Background()

	proj := &store.Project{ID: api.NewUUID(), Name: "SSH Reserved", Slug: "ssh-reserved"}
	require.NoError(t, s.CreateProject(ctx, proj))

	// Even before any project SSH key exists, generic secret writes to
	// SCION_GIT_SSH_KEY must be rejected across all scopes for types that
	// bypass the SCION_* environment-variable prefix reservation (file at
	// user/project/hub scope, and on_demand at project scope), using the
	// canonical "scopeId" field.
	cases := []struct {
		name       string
		scope      string
		scopeID    string
		secretType string
		target     string
	}{
		{"user/file", store.ScopeUser, DevUserID, store.SecretTypeFile, "/tmp/test-ssh-key"},
		{"project/on_demand", store.ScopeProject, proj.ID, store.SecretTypeOnDemand, ""},
		{"project/file", store.ScopeProject, proj.ID, store.SecretTypeFile, "/tmp/test-ssh-key"},
		{"hub/file", store.ScopeHub, "", store.SecretTypeFile, "/tmp/test-ssh-key"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := map[string]any{
				"value":   "bm90LWFsbG93ZWQ=",
				"scope":   tc.scope,
				"scopeId": tc.scopeID,
				"type":    tc.secretType,
			}
			if tc.target != "" {
				body["target"] = tc.target
			}
			rec := doRequest(t, srv, http.MethodPut, "/api/v1/secrets/"+store.ProjectGitSSHKeySecretName, body)
			assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			assert.Contains(t, rec.Body.String(), "reserved for project Git SSH keys", rec.Body.String())
		})
	}
}

func TestProjectGitSSHKey_CreateRaceRollback(t *testing.T) {
	t.Run("loser_keeps_secret_when_winner_row_exists", func(t *testing.T) {
		srv, s := testServer(t)
		setProjectSSHKeyExperiment(t, srv, s, true)
		ctx := context.Background()

		proj := &store.Project{ID: api.NewUUID(), Name: "SSH Create Race Winner", Slug: "ssh-create-race-winner"}
		require.NoError(t, s.CreateProject(ctx, proj))
		base := "/api/v1/projects/" + proj.ID + "/git"
		baseBackend := srv.secretBackend

		// Interleave a winning create right before the losing create writes its secret.
		_, winPriv, err := ed25519.GenerateKey(rand.Reader)
		require.NoError(t, err)
		winPEM, winPub := testGenerateOpenSSHPEM(t, winPriv)
		winEnv, err := json.Marshal(projectSSHKeyEnvelope{Version: 1, Key: string(winPEM)})
		require.NoError(t, err)

		hook := &casRaceHookSecretBackend{
			SecretBackend: baseBackend,
			onFirstSet: func(hctx context.Context) {
				_, _, sErr := baseBackend.Set(hctx, &secret.SetSecretInput{
					Name:          store.ProjectGitSSHKeySecretName,
					Value:         string(winEnv),
					SecretType:    store.SecretTypeInternal,
					InjectionMode: store.InjectionModeAsNeeded,
					Scope:         store.ScopeProject,
					ScopeID:       proj.ID,
				})
				require.NoError(t, sErr)
				_, rErr := s.CreateProjectGitSSHKey(hctx, &store.ProjectGitSSHKey{
					ProjectID:   proj.ID,
					PublicKey:   strings.TrimSpace(string(ssh.MarshalAuthorizedKey(winPub))),
					Fingerprint: ssh.FingerprintSHA256(winPub),
					KeyType:     winPub.Type(),
				})
				require.NoError(t, rErr)
			},
		}
		srv.SetSecretBackend(hook)

		rec := doRequest(t, srv, http.MethodPut, base+"/ssh-key", PutProjectGitSSHKeyRequest{
			Generate:        true,
			ExpectedVersion: 0,
		})
		require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())

		// Because the winner's row exists, rollback must NOT delete the secret;
		// the reader fails closed with the actionable rotate-the-key error.
		_, _, _, err = srv.loadProjectSSHIdentity(ctx, proj.ID)
		require.ErrorIs(t, err, ErrProjectSSHKeyRotating)
		assert.Contains(t, err.Error(), "rotate the key")
	})

	t.Run("loser_deletes_secret_when_row_still_absent", func(t *testing.T) {
		srv, s, _, fault := testServerWithStoreFault(t, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
			return &hubstorefakes.HookStore{
				Store: inner,
				Fault: f,
				OnCreateProjectGitSSHKey: func(ctx context.Context, key *store.ProjectGitSSHKey) (*store.ProjectGitSSHKey, error) {
					return nil, store.ErrAlreadyExists
				},
			}
		})
		setProjectSSHKeyExperiment(t, srv, s, true)
		ctx := context.Background()

		proj := &store.Project{ID: api.NewUUID(), Name: "SSH Create Race Absent", Slug: "ssh-create-race-absent"}
		require.NoError(t, s.CreateProject(ctx, proj))
		base := "/api/v1/projects/" + proj.ID + "/git"

		fault.Arm()
		rec := doRequest(t, srv, http.MethodPut, base+"/ssh-key", PutProjectGitSSHKeyRequest{
			Generate:        true,
			ExpectedVersion: 0,
		})
		require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())

		// Row is still absent, so rollback must have deleted the orphaned secret.
		_, err := srv.secretBackend.Get(ctx, store.ProjectGitSSHKeySecretName, store.ScopeProject, proj.ID)
		assert.ErrorIs(t, err, store.ErrNotFound)
	})
}

type priorVersionDisablerSpy struct {
	secret.SecretBackend
	mu                 sync.Mutex
	calls              []string
	keepVersions       []string
	nextBackendVersion int
	lastSetVersion     string
	failErr            error
}

func (p *priorVersionDisablerSpy) Set(ctx context.Context, input *secret.SetSecretInput) (bool, *secret.SecretMeta, error) {
	created, meta, err := p.SecretBackend.Set(ctx, input)
	if err != nil {
		return created, meta, err
	}
	p.mu.Lock()
	p.nextBackendVersion++
	ver := fmt.Sprintf("sm-ver-%d", p.nextBackendVersion)
	p.lastSetVersion = ver
	p.mu.Unlock()
	if meta != nil {
		cp := *meta
		cp.BackendVersion = ver
		meta = &cp
	} else {
		meta = &secret.SecretMeta{BackendVersion: ver}
	}
	return created, meta, nil
}

func (p *priorVersionDisablerSpy) DisablePriorVersions(_ context.Context, name, scope, scopeID, keepVersion string) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls = append(p.calls, fmt.Sprintf("%s/%s/%s@%s", scope, scopeID, name, keepVersion))
	p.keepVersions = append(p.keepVersions, keepVersion)
	if p.failErr != nil {
		return 0, p.failErr
	}
	return 1, nil
}

func (p *priorVersionDisablerSpy) callCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.calls)
}

func (p *priorVersionDisablerSpy) lastKeepVersion() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.keepVersions) == 0 {
		return ""
	}
	return p.keepVersions[len(p.keepVersions)-1]
}

func (p *priorVersionDisablerSpy) currentSetVersion() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.lastSetVersion
}

func TestProjectGitSSHKey_RotationDisablesPriorVersionsOnlyOnCASWin(t *testing.T) {
	srv, s := testServer(t)
	setProjectSSHKeyExperiment(t, srv, s, true)
	ctx := context.Background()

	proj := &store.Project{ID: api.NewUUID(), Name: "SSH Prior Versions", Slug: "ssh-prior-versions"}
	require.NoError(t, s.CreateProject(ctx, proj))
	base := "/api/v1/projects/" + proj.ID + "/git"

	spy := &priorVersionDisablerSpy{SecretBackend: srv.secretBackend}
	srv.SetSecretBackend(spy)

	// Create (v1) succeeds -> DisablePriorVersions called once with the exact BackendVersion from Set.
	rec := doRequest(t, srv, http.MethodPut, base+"/ssh-key", PutProjectGitSSHKeyRequest{Generate: true, ExpectedVersion: 0})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	assert.Equal(t, 1, spy.callCount())
	v1 := spy.currentSetVersion()
	require.NotEmpty(t, v1)
	assert.Equal(t, v1, spy.lastKeepVersion())

	// Rotate (v2) succeeds -> DisablePriorVersions called again with the new BackendVersion from Set.
	rec = doRequest(t, srv, http.MethodPut, base+"/ssh-key", PutProjectGitSSHKeyRequest{Generate: true, ExpectedVersion: 1})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, 2, spy.callCount())
	v2 := spy.currentSetVersion()
	require.NotEmpty(t, v2)
	assert.NotEqual(t, v1, v2)
	assert.Equal(t, v2, spy.lastKeepVersion())

	// Stale expected_version (409) -> DisablePriorVersions NOT called.
	rec = doRequest(t, srv, http.MethodPut, base+"/ssh-key", PutProjectGitSSHKeyRequest{Generate: true, ExpectedVersion: 1})
	require.Equal(t, http.StatusConflict, rec.Code)
	assert.Equal(t, 2, spy.callCount())

	// PUT ssh-known-hosts -> DisablePriorVersions NOT called.
	_, hostPriv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	_, hostPub := testGenerateOpenSSHPEM(t, hostPriv)
	khLine := "git.example.com " + strings.TrimSpace(string(ssh.MarshalAuthorizedKey(hostPub)))
	rec = doRequest(t, srv, http.MethodPut, base+"/ssh-known-hosts", PutProjectGitSSHKnownHostsRequest{
		KnownHosts:      khLine,
		Source:          store.SSHKnownHostsSourcePinned,
		ExpectedVersion: 2,
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, 2, spy.callCount())

	// Best-effort: error from DisablePriorVersions does NOT fail the committed rotation.
	spy.failErr = errors.New("sm transient error")
	rec = doRequest(t, srv, http.MethodPut, base+"/ssh-key", PutProjectGitSSHKeyRequest{Generate: true, ExpectedVersion: 3})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, 3, spy.callCount())
	v3 := spy.currentSetVersion()
	require.NotEmpty(t, v3)
	assert.NotEqual(t, v2, v3)
	assert.Equal(t, v3, spy.lastKeepVersion())
}

func TestProjectGitSSHKnownHostsScan_RateLimitAndConcurrencyCap(t *testing.T) {
	srv, s := testServer(t)
	setProjectSSHKeyExperiment(t, srv, s, true)
	ctx := context.Background()

	require.NotNil(t, srv.sshKeyScanRateLimiter, "expected sshKeyScanRateLimiter to be initialized")

	// Start loopback sshd and wire test dialer.
	host, port, _, _ := startLoopbackKeyScanSSHServer(t)
	srv.sshKeyScanDialFn = func(ctx context.Context, h string, p int) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "tcp", net.JoinHostPort(h, strconv.Itoa(p)))
	}

	now := time.Now()
	srv.sshKeyScanRateLimiter.projectBuckets.nowFunc = func() time.Time { return now }
	srv.sshKeyScanRateLimiter.userBuckets.nowFunc = func() time.Time { return now }

	proj1 := &store.Project{ID: api.NewUUID(), Name: "Scan RL 1", Slug: "scan-rl-1"}
	require.NoError(t, s.CreateProject(ctx, proj1))
	scanURL1 := "/api/v1/projects/" + proj1.ID + "/git/ssh-known-hosts/scan"
	scanBody := ScanProjectGitSSHKnownHostsRequest{Host: host, Port: port}

	// Per-project burst (3) succeeds; 4th request returns 429 with Retry-After.
	for i := range sshKeyScanProjectBurst {
		rec := doRequest(t, srv, http.MethodPost, scanURL1, scanBody)
		require.Equal(t, http.StatusOK, rec.Code, "burst request %d: %s", i+1, rec.Body.String())
	}
	rec := doRequest(t, srv, http.MethodPost, scanURL1, scanBody)
	require.Equal(t, http.StatusTooManyRequests, rec.Code, rec.Body.String())
	retryAfter, err := strconv.Atoi(rec.Header().Get("Retry-After"))
	require.NoError(t, err, "expected numeric Retry-After header, got %q", rec.Header().Get("Retry-After"))
	assert.GreaterOrEqual(t, retryAfter, 1)

	// Advancing clock refills per-project bucket and allows again.
	now = now.Add(time.Duration(retryAfter+1) * time.Second)
	rec = doRequest(t, srv, http.MethodPost, scanURL1, scanBody)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	// Per-user burst across distinct projects: advance clock so buckets are full,
	// then let a single user scan sshKeyScanUserBurst distinct projects -> OK,
	// and the next distinct project -> 429 with Retry-After.
	now = now.Add(1 * time.Minute)
	user := &store.User{ID: api.NewUUID(), Email: "scan-user@example.com", DisplayName: "Scan User", Role: store.UserRoleMember, Status: "active"}
	require.NoError(t, s.CreateUser(ctx, user))
	for i := range sshKeyScanUserBurst + 1 {
		p := &store.Project{
			ID:      api.NewUUID(),
			Name:    fmt.Sprintf("Scan User Proj %d", i),
			Slug:    fmt.Sprintf("scan-user-proj-%d", i),
			OwnerID: user.ID,
		}
		require.NoError(t, s.CreateProject(ctx, p))
		seedSSHKeyTestProjectRole(t, s, user.ID, p.ID, "project-owner")
		r := doRequestAsUser(t, srv, user, http.MethodPost, "/api/v1/projects/"+p.ID+"/git/ssh-known-hosts/scan", scanBody)
		if i < sshKeyScanUserBurst {
			require.Equal(t, http.StatusOK, r.Code, "user burst request %d: %s", i+1, r.Body.String())
		} else {
			require.Equal(t, http.StatusTooManyRequests, r.Code, "expected 429 after user burst: %s", r.Body.String())
			ra, convErr := strconv.Atoi(r.Header().Get("Retry-After"))
			require.NoError(t, convErr)
			assert.GreaterOrEqual(t, ra, 1)
		}
	}

	// Global concurrency cap: block sshKeyScanMaxConcurrent in-flight scans and
	// verify the next scan immediately gets 429 with Retry-After, then succeeds
	// once the in-flight scans finish.
	now = now.Add(1 * time.Minute)
	inFlight := make(chan struct{}, sshKeyScanMaxConcurrent)
	releaseDial := make(chan struct{})
	var dialBlocked atomic.Bool
	dialBlocked.Store(true)
	srv.sshKeyScanDialFn = func(ctx context.Context, h string, p int) (net.Conn, error) {
		if dialBlocked.Load() {
			inFlight <- struct{}{}
			<-releaseDial
		}
		var d net.Dialer
		return d.DialContext(ctx, "tcp", net.JoinHostPort(h, strconv.Itoa(p)))
	}

	var wg sync.WaitGroup
	for i := range sshKeyScanMaxConcurrent {
		p := &store.Project{
			ID:   api.NewUUID(),
			Name: fmt.Sprintf("Scan Conc Proj %d", i),
			Slug: fmt.Sprintf("scan-conc-proj-%d", i),
		}
		require.NoError(t, s.CreateProject(ctx, p))
		u := &store.User{
			ID:          api.NewUUID(),
			Email:       fmt.Sprintf("scan-conc-%d@example.com", i),
			DisplayName: fmt.Sprintf("Conc User %d", i),
			Role:        store.UserRoleMember,
			Status:      "active",
		}
		require.NoError(t, s.CreateUser(ctx, u))
		seedSSHKeyTestProjectRole(t, s, u.ID, p.ID, "project-owner")

		wg.Add(1)
		go func(projID string, usr *store.User) {
			defer wg.Done()
			r := doRequestAsUser(t, srv, usr, http.MethodPost, "/api/v1/projects/"+projID+"/git/ssh-known-hosts/scan", scanBody)
			assert.Equal(t, http.StatusOK, r.Code)
		}(p.ID, u)
	}

	// Wait for all sshKeyScanMaxConcurrent slots to enter dial.
	for range sshKeyScanMaxConcurrent {
		select {
		case <-inFlight:
		case <-time.After(5 * time.Second):
			close(releaseDial)
			t.Fatal("timed out waiting for concurrent scans to enter dial")
		}
	}

	// One more concurrent scan from a fresh project+user must get 429 immediately.
	extraProj := &store.Project{ID: api.NewUUID(), Name: "Scan Extra", Slug: "scan-extra"}
	require.NoError(t, s.CreateProject(ctx, extraProj))
	extraUser := &store.User{ID: api.NewUUID(), Email: "scan-extra@example.com", DisplayName: "Extra", Role: store.UserRoleMember, Status: "active"}
	require.NoError(t, s.CreateUser(ctx, extraUser))
	seedSSHKeyTestProjectRole(t, s, extraUser.ID, extraProj.ID, "project-owner")

	rec = doRequestAsUser(t, srv, extraUser, http.MethodPost, "/api/v1/projects/"+extraProj.ID+"/git/ssh-known-hosts/scan", scanBody)
	require.Equal(t, http.StatusTooManyRequests, rec.Code, rec.Body.String())
	ra, err := strconv.Atoi(rec.Header().Get("Retry-After"))
	require.NoError(t, err)
	assert.Equal(t, sshKeyScanConcurrencyRetryAfter, ra)

	// Unblock in-flight scans and verify slots are released.
	dialBlocked.Store(false)
	close(releaseDial)
	wg.Wait()

	rec = doRequestAsUser(t, srv, extraUser, http.MethodPost, "/api/v1/projects/"+extraProj.ID+"/git/ssh-known-hosts/scan", scanBody)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
}

func TestSSHKeyScanRateLimiter_PerUserInFlightCapAndUserBucketOrdering(t *testing.T) {
	lim := newSSHKeyScanRateLimiter()

	// 1. Per-user in-flight cap (sshKeyScanMaxUserConcurrent = 2):
	//    User A can hold 2 concurrent slots; a 3rd for User A is denied even
	//    though global cap (4) still has room, while User B can still acquire.
	relA1, ok, _ := lim.Acquire("proj-1", "user-A")
	require.True(t, ok)
	relA2, ok, _ := lim.Acquire("proj-2", "user-A")
	require.True(t, ok)

	_, ok, ra := lim.Acquire("proj-3", "user-A")
	require.False(t, ok, "third concurrent scan by same user must be denied")
	assert.Equal(t, sshKeyScanConcurrencyRetryAfter, ra)

	relB1, ok, _ := lim.Acquire("proj-3", "user-B")
	require.True(t, ok, "another user must still be able to scan while user-A is capped")
	relB1()
	relA1()
	relA2()

	// 2. User bucket denial must NOT consume the project token bucket.
	lim2 := newSSHKeyScanRateLimiter()
	// Exhaust user-X's burst (5) across distinct projects.
	for i := range sshKeyScanUserBurst {
		rel, ok, _ := lim2.Acquire(fmt.Sprintf("proj-exhaust-%d", i), "user-X")
		require.True(t, ok)
		rel()
	}
	// user-X now denied on proj-shared; must not consume proj-shared's burst.
	_, ok, _ = lim2.Acquire("proj-shared", "user-X")
	require.False(t, ok)

	// Another user-Y must still get the full sshKeyScanProjectBurst (3) on proj-shared.
	for i := range sshKeyScanProjectBurst {
		rel, ok, _ := lim2.Acquire("proj-shared", "user-Y")
		require.True(t, ok, "proj-shared token %d should not have been consumed by denied user-X", i+1)
		rel()
	}
}
