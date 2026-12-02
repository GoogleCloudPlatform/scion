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
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

type gitSSHCapturingBrokerClient struct {
	mockRuntimeBrokerClient
	createCalls  int
	startCalls   int
	restartCalls int
	lastCreate   *RemoteCreateAgentRequest
	lastStart    StartExtras
	lastRestart  StartExtras
}

func (c *gitSSHCapturingBrokerClient) CreateAgent(_ context.Context, _, _ string, req *RemoteCreateAgentRequest) (*RemoteAgentResponse, error) {
	c.createCalls++
	c.lastCreate = req
	return &RemoteAgentResponse{
		Agent: &RemoteAgentInfo{ID: req.ID, Slug: req.Slug, Name: req.Name, Status: "running"},
	}, nil
}

func (c *gitSSHCapturingBrokerClient) StartAgent(_ context.Context, _, _, agentID, _, _, _, _, _, _, _ string, _ map[string]string, _ []ResolvedSecret, _ *api.ScionConfig, _ []api.SharedDir, _, _ bool, extras StartExtras) (*RemoteAgentResponse, error) {
	c.startCalls++
	c.lastStart = extras
	return &RemoteAgentResponse{
		Agent: &RemoteAgentInfo{ID: agentID, Status: "running"},
	}, nil
}

func (c *gitSSHCapturingBrokerClient) RestartAgent(_ context.Context, _, _, agentID, _ string, _ map[string]string, extras StartExtras) (*RemoteAgentResponse, error) {
	c.restartCalls++
	c.lastRestart = extras
	return &RemoteAgentResponse{
		Agent: &RemoteAgentInfo{ID: agentID, Status: "running"},
	}, nil
}

// seedProjectGitSSHKey generates a real ed25519 keypair, stores the metadata
// row and internal secret envelope at version=1, and returns the admitted key.
func seedProjectGitSSHKey(t *testing.T, s store.Store, sb secret.SecretBackend, projectID, knownHosts string) *admittedSSHKey {
	t.Helper()
	ctx := t.Context()
	admitted, err := generateProjectSSHKey()
	require.NoError(t, err)

	envBytes, err := json.Marshal(projectSSHKeyEnvelope{
		Version: 1,
		Key:     string(admitted.PrivateKeyPEM),
	})
	require.NoError(t, err)
	_, _, err = sb.Set(ctx, &secret.SetSecretInput{
		Name:       store.ProjectGitSSHKeySecretName,
		Value:      string(envBytes),
		SecretType: store.SecretTypeInternal,
		Scope:      store.ScopeProject,
		ScopeID:    projectID,
	})
	require.NoError(t, err)

	khSource := store.SSHKnownHostsSourceBundled
	if knownHosts != "" {
		khSource = store.SSHKnownHostsSourcePinned
	}
	_, err = s.CreateProjectGitSSHKey(ctx, &store.ProjectGitSSHKey{
		ProjectID:        projectID,
		PublicKey:        admitted.PublicKey,
		Fingerprint:      admitted.Fingerprint,
		KeyType:          admitted.KeyType,
		KeyVersion:       1,
		KnownHosts:       knownHosts,
		KnownHostsSource: khSource,
		CreatedBy:        "test-admin",
	})
	require.NoError(t, err)
	return admitted
}

func newGitSSHDispatchFixture(t *testing.T, gitRemote, cloneURL string, brokerSupportsSSH bool) (store.Store, secret.SecretBackend, *HTTPAgentDispatcher, *gitSSHCapturingBrokerClient, *store.Project, *store.Agent, *bool) {
	t.Helper()
	ctx := t.Context()
	_, s := testServer(t)
	sb := secret.NewLocalBackend(s, "test-hub-id", "")

	broker := &store.RuntimeBroker{
		ID:       tid("broker-git-ssh"),
		Slug:     "broker-git-ssh",
		Name:     "broker-git-ssh",
		Endpoint: "http://broker.local:9800",
		Status:   store.BrokerStatusOnline,
		Capabilities: &store.BrokerCapabilities{
			GitSSHKey: brokerSupportsSSH,
		},
	}
	require.NoError(t, s.CreateRuntimeBroker(ctx, broker))

	project := &store.Project{
		ID:        tid("proj-git-ssh"),
		Name:      "proj-git-ssh",
		Slug:      "proj-git-ssh",
		GitRemote: gitRemote,
	}
	require.NoError(t, s.CreateProject(ctx, project))
	require.NoError(t, s.AddProjectProvider(ctx, &store.ProjectProvider{
		ProjectID:  project.ID,
		BrokerID:   broker.ID,
		BrokerName: broker.Name,
		Status:     store.BrokerStatusOnline,
	}))

	agent := &store.Agent{
		ID:              tid("agent-git-ssh"),
		Slug:            "agent-git-ssh",
		Name:            "agent-git-ssh",
		ProjectID:       project.ID,
		RuntimeBrokerID: broker.ID,
		Phase:           "stopped",
		AppliedConfig: &store.AgentAppliedConfig{
			GitClone: &api.GitCloneConfig{
				URL:    cloneURL,
				Branch: "main",
			},
		},
	}
	require.NoError(t, s.CreateAgent(ctx, agent))

	client := &gitSSHCapturingBrokerClient{}
	d := NewHTTPAgentDispatcherWithClient(s, client, false, slog.Default())
	d.SetSecretBackend(sb)
	expOn := true
	d.SetProjectSSHKeyEnabledProvider(func() bool { return expOn })
	return s, sb, d, client, project, agent, &expOn
}

func TestDispatchGitSSH_PopulatedOnlyUnderAllConditions(t *testing.T) {
	ctx := t.Context()
	const remote = "git@github.com:example/repo.git"

	t.Run("all_conditions_met_create_start_restart_with_D11", func(t *testing.T) {
		s, sb, d, client, project, agent, _ := newGitSSHDispatchFixture(t, remote, remote, true)
		admitted := seedProjectGitSSHKey(t, s, sb, project.ID, "")

		// Create
		_, err := d.DispatchAgentCreate(ctx, agent)
		require.NoError(t, err)
		require.Equal(t, 1, client.createCalls)
		require.NotNil(t, client.lastCreate.GitSSH)
		assert.Equal(t, string(admitted.PrivateKeyPEM), client.lastCreate.GitSSH.Key)
		assert.Contains(t, client.lastCreate.GitSSH.KnownHosts, "github.com ")
		assert.Equal(t, remote, client.lastCreate.GitSSH.Remote)
		assert.Equal(t, 1, client.lastCreate.GitSSH.Version)
		// D11: SSH clone has TokenRemote cleared.
		require.NotNil(t, client.lastCreate.Config.GitClone)
		assert.Empty(t, client.lastCreate.Config.GitClone.TokenRemote)

		// Start
		require.NoError(t, d.DispatchAgentStart(ctx, agent, "", false))
		require.Equal(t, 1, client.startCalls)
		require.NotNil(t, client.lastStart.GitSSH)
		assert.Equal(t, string(admitted.PrivateKeyPEM), client.lastStart.GitSSH.Key)
		assert.Equal(t, remote, client.lastStart.GitSSH.Remote)
		assert.Equal(t, 1, client.lastStart.GitSSH.Version)
		assert.Empty(t, client.lastStart.Workspace.GitClone.TokenRemote)

		// Restart
		require.NoError(t, d.DispatchAgentRestart(ctx, agent))
		require.Equal(t, 1, client.restartCalls)
		require.NotNil(t, client.lastRestart.GitSSH)
		assert.Equal(t, string(admitted.PrivateKeyPEM), client.lastRestart.GitSSH.Key)
		assert.Equal(t, remote, client.lastRestart.GitSSH.Remote)
		assert.Equal(t, 1, client.lastRestart.GitSSH.Version)
		assert.Empty(t, client.lastRestart.Workspace.GitClone.TokenRemote)
	})

	t.Run("experiment_off_is_byte_identical", func(t *testing.T) {
		s, sb, d, _, project, agent, expOn := newGitSSHDispatchFixture(t, remote, remote, true)
		*expOn = false

		// Baseline without any SSH key configured.
		baseReq, err := d.buildCreateRequestFor(ctx, agent, "test", failOnSecretResolutionError)
		require.NoError(t, err)
		require.Nil(t, baseReq.GitSSH)
		baseReq.RequestID = ""
		baseJSON, err := json.Marshal(baseReq)
		require.NoError(t, err)

		// Now configure a valid SSH key, keeping the experiment OFF.
		_ = seedProjectGitSSHKey(t, s, sb, project.ID, "")
		offReq, err := d.buildCreateRequestFor(ctx, agent, "test", failOnSecretResolutionError)
		require.NoError(t, err)
		require.Nil(t, offReq.GitSSH)
		offReq.RequestID = ""
		offJSON, err := json.Marshal(offReq)
		require.NoError(t, err)

		assert.Equal(t, string(baseJSON), string(offJSON), "experiment off must produce byte-identical create request")
		assert.NotContains(t, string(offJSON), `"git_ssh"`)
	})

	t.Run("https_project_never_gets_ssh_key_D11", func(t *testing.T) {
		const httpsURL = "https://github.com/example/repo.git"
		s, sb, d, client, project, agent, _ := newGitSSHDispatchFixture(t, httpsURL, httpsURL, true)
		_ = seedProjectGitSSHKey(t, s, sb, project.ID, "")

		_, err := d.DispatchAgentCreate(ctx, agent)
		require.NoError(t, err)
		require.Equal(t, 1, client.createCalls)
		assert.Nil(t, client.lastCreate.GitSSH, "HTTPS clone must never receive GitSSH (D11)")
		assert.Equal(t, httpsURL, client.lastCreate.Config.GitClone.TokenRemote)
	})

	t.Run("unbound_ssh_remote_never_gets_key", func(t *testing.T) {
		s, sb, d, client, project, agent, _ := newGitSSHDispatchFixture(t, remote, "git@github.com:other/repo.git", true)
		_ = seedProjectGitSSHKey(t, s, sb, project.ID, "")

		_, err := d.DispatchAgentCreate(ctx, agent)
		require.NoError(t, err)
		require.Equal(t, 1, client.createCalls)
		assert.Nil(t, client.lastCreate.GitSSH, "unbound SSH clone must not receive GitSSH")
	})

	t.Run("unpinned_non_bundled_host_omits_key", func(t *testing.T) {
		const customRemote = "ssh://git@git.internal.example:2222/org/repo.git"
		s, sb, d, client, project, agent, _ := newGitSSHDispatchFixture(t, customRemote, customRemote, true)
		_ = seedProjectGitSSHKey(t, s, sb, project.ID, "")

		_, err := d.DispatchAgentCreate(ctx, agent)
		require.NoError(t, err)
		require.Equal(t, 1, client.createCalls)
		assert.Nil(t, client.lastCreate.GitSSH, "unpinned custom host must not receive GitSSH")
	})

	t.Run("pinned_custom_host_and_shared_workspace_clone_sends_key", func(t *testing.T) {
		const customRemote = "ssh://git@git.internal.example:2222/org/repo.git"
		s, sb, d, client, project, agent, _ := newGitSSHDispatchFixture(t, customRemote, customRemote, true)
		hostKey := seedProjectGitSSHKey(t, s, sb, project.ID, "")
		// Pin the custom host:port key on the project SSH key row.
		khLine := "[git.internal.example]:2222 " + hostKey.PublicKey
		require.NoError(t, s.DeleteProjectGitSSHKey(ctx, project.ID))
		admitted := seedProjectGitSSHKey(t, s, sb, project.ID, khLine)

		_, err := d.DispatchAgentCreate(ctx, agent)
		require.NoError(t, err)
		require.Equal(t, 1, client.createCalls)
		require.NotNil(t, client.lastCreate.GitSSH)
		assert.Equal(t, string(admitted.PrivateKeyPEM), client.lastCreate.GitSSH.Key)
		assert.Equal(t, khLine+"\n", client.lastCreate.GitSSH.KnownHosts)
		assert.Equal(t, customRemote, client.lastCreate.GitSSH.Remote)
		assert.Equal(t, 1, client.lastCreate.GitSSH.Version)
		assert.Empty(t, client.lastCreate.Config.GitClone.TokenRemote)
	})

	t.Run("torn_rotation_read_fails_dispatch_without_fallback", func(t *testing.T) {
		s, sb, d, client, project, agent, _ := newGitSSHDispatchFixture(t, remote, remote, true)
		admitted := seedProjectGitSSHKey(t, s, sb, project.ID, "")

		// Corrupt the secret envelope version so it mismatches row.KeyVersion (1).
		badEnv, err := json.Marshal(projectSSHKeyEnvelope{
			Version: 99,
			Key:     string(admitted.PrivateKeyPEM),
		})
		require.NoError(t, err)
		_, _, err = sb.Set(ctx, &secret.SetSecretInput{
			Name:       store.ProjectGitSSHKeySecretName,
			Value:      string(badEnv),
			SecretType: store.SecretTypeInternal,
			Scope:      store.ScopeProject,
			ScopeID:    project.ID,
		})
		require.NoError(t, err)

		_, err = d.DispatchAgentCreate(ctx, agent)
		require.Error(t, err)
		assert.ErrorIs(t, err, ErrProjectSSHKeyRotating)
		assert.Equal(t, 0, client.createCalls, "torn read must fail dispatch before contacting broker")

		err = d.DispatchAgentStart(ctx, agent, "", false)
		require.Error(t, err)
		assert.ErrorIs(t, err, ErrProjectSSHKeyRotating)
		assert.Equal(t, 0, client.startCalls)

		err = d.DispatchAgentRestart(ctx, agent)
		require.Error(t, err)
		assert.ErrorIs(t, err, ErrProjectSSHKeyRotating)
		assert.Equal(t, 0, client.restartCalls)
	})
}

func TestDispatchGitSSH_MixedVersionBrokerWithoutCapabilityRefused(t *testing.T) {
	ctx := t.Context()
	const remote = "git@github.com:example/repo.git"

	s, sb, d, client, project, agent, expOn := newGitSSHDispatchFixture(t, remote, remote, false)
	_ = seedProjectGitSSHKey(t, s, sb, project.ID, "")

	for _, tc := range []struct {
		name string
		call func() error
	}{
		{"create", func() error { _, err := d.DispatchAgentCreate(ctx, agent); return err }},
		{"start", func() error { return d.DispatchAgentStart(ctx, agent, "", false) }},
		{"restart", func() error { return d.DispatchAgentRestart(ctx, agent) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.call()
			require.Error(t, err)
			var refusal *RuntimeTargetRefusal
			require.True(t, errors.As(err, &refusal), "expected RuntimeTargetRefusal, got %v", err)
			assert.Equal(t, api.LaunchCodeGitSSHUnsupportedByBroker, refusal.Code)
			assert.Equal(t, http.StatusPreconditionFailed, refusal.Status)
			assert.Equal(t, "gitSshKey", refusal.Details["capability"])
			assert.Equal(t, 0, client.createCalls)
			assert.Equal(t, 0, client.startCalls)
			assert.Equal(t, 0, client.restartCalls)
		})
	}

	// When experiment is off, the same broker without GitSSHKey is NOT refused.
	*expOn = false
	_, err := d.DispatchAgentCreate(ctx, agent)
	require.NoError(t, err)
	assert.Equal(t, 1, client.createCalls)
	assert.Nil(t, client.lastCreate.GitSSH)
}

func TestDispatchGitSSH_RequestJSONRoundTripAndRedaction(t *testing.T) {
	const secretFragment = "UNIQUE-PRIVATE-KEY-SENTINEL-XYZ-789"
	gitSSH := &api.ProvisionGitSSH{
		Key:        "-----BEGIN OPENSSH PRIVATE KEY-----\n" + secretFragment + "\n-----END OPENSSH PRIVATE KEY-----\n",
		KnownHosts: "github.com ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITest\n",
		Version:    5,
	}

	req := &RemoteCreateAgentRequest{
		ID:        "agent-1",
		Slug:      "agent-1",
		Name:      "agent-1",
		ProjectID: "proj-1",
		GitSSH:    gitSSH,
	}
	raw, err := json.Marshal(req)
	require.NoError(t, err)
	assert.Contains(t, string(raw), `"git_ssh":`)

	var decoded RemoteCreateAgentRequest
	require.NoError(t, json.Unmarshal(raw, &decoded))
	require.NotNil(t, decoded.GitSSH)
	assert.Equal(t, gitSSH.Key, decoded.GitSSH.Key)
	assert.Equal(t, gitSSH.KnownHosts, decoded.GitSSH.KnownHosts)
	assert.Equal(t, 5, decoded.GitSSH.Version)

	// StartExtras wire serialization.
	payload := map[string]interface{}{}
	applyStartExtras(payload, StartExtras{GitSSH: gitSSH})
	startRaw, err := json.Marshal(payload)
	require.NoError(t, err)
	assert.Contains(t, string(startRaw), `"git_ssh":`)

	// Redaction in fmt and slog.
	var logBuf bytes.Buffer
	slog.New(slog.NewJSONHandler(&logBuf, nil)).Info("dispatch", "git_ssh", decoded.GitSSH)
	assert.NotContains(t, logBuf.String(), secretFragment)
	assert.NotContains(t, fmt.Sprintf("%+v", decoded), secretFragment)
	assert.NotContains(t, fmt.Sprintf("%#v", decoded.GitSSH), secretFragment)
}
