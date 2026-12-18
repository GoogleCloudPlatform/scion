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

package runtimebroker

import (
	"context"
	"encoding/json"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/harness"
	"github.com/GoogleCloudPlatform/scion/pkg/mcpauth"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeLoginProc struct {
	pr         *io.PipeReader
	pw         *io.PipeWriter
	exitCh     chan int
	terminated atomic.Bool
	closeOnce  sync.Once
}

func newFakeLoginProc() *fakeLoginProc {
	pr, pw := io.Pipe()
	return &fakeLoginProc{pr: pr, pw: pw, exitCh: make(chan int, 1)}
}

func (p *fakeLoginProc) Output() io.Reader { return p.pr }

func (p *fakeLoginProc) Wait() (int, error) {
	code := <-p.exitCh
	p.closeOnce.Do(func() { _ = p.pw.Close() })
	return code, nil
}

func (p *fakeLoginProc) Terminate(_ context.Context) {
	p.terminated.Store(true)
	p.closeOnce.Do(func() { _ = p.pw.Close() })
	select {
	case p.exitCh <- 143:
	default:
	}
}

func (p *fakeLoginProc) finish(code int) {
	p.closeOnce.Do(func() { _ = p.pw.Close() })
	select {
	case p.exitCh <- code:
	default:
	}
}

type fakeMCPAuthExecutor struct {
	mu             sync.Mutex
	containerAlive bool
	versionOut     string
	healthOut      string
	healthExit     int
	startCount     atomic.Int32
	lastProc       *fakeLoginProc
	onStart        func(p *fakeLoginProc)
}

func (e *fakeMCPAuthExecutor) ContainerExists(_ context.Context, _ mcpAuthTarget) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.containerAlive
}

func (e *fakeMCPAuthExecutor) RunExec(_ context.Context, _ mcpAuthTarget, _ string, argv []string) (int, string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(argv) >= 2 && argv[1] == "--version" {
		return 0, e.versionOut, nil
	}
	return e.healthExit, e.healthOut, nil
}

func (e *fakeMCPAuthExecutor) StartLoginPTY(_ context.Context, _ mcpAuthTarget, _ string, _ []string) (mcpAuthLoginProcess, error) {
	e.startCount.Add(1)
	p := newFakeLoginProc()
	e.mu.Lock()
	e.lastProc = p
	cb := e.onStart
	e.mu.Unlock()
	if cb != nil {
		go cb(p)
	}
	return p, nil
}

func newTestMCPAuthManager(exec *fakeMCPAuthExecutor) *MCPAuthManager {
	return &MCPAuthManager{
		sessions: make(map[string]*mcpAuthSession),
		active:   make(map[mcpAuthExclusivityKey]string),
		adapter:  harness.NewClaudeMCPAuthAdapter(),
		executor: exec,
		nowFunc:  func() time.Time { return time.Now().UTC() },
	}
}

func TestMCPAuthManager_FullFlowNoLeakageAndExclusivity(t *testing.T) {
	secretCanary := "SUPER_SECRET_PTY_CANARY_999"
	authURL := "https://auth.example.test/auth/authorize?response_type=code&client_id=scion-mcp-auth-test&redirect_uri=http%3A%2F%2Flocalhost%3A18541%2Fcallback&code_challenge=E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM&code_challenge_method=S256&scope=probe%3Aread&state=secretstate"

	exec := &fakeMCPAuthExecutor{
		containerAlive: true,
		versionOut:     "2.1.332 (Claude Code)\n",
		healthOut:      "auth-probe:\n  Status: ✓ Connected\n  URL: https://fixture.test/mcp\n",
		healthExit:     0,
		onStart: func(p *fakeLoginProc) {
			_, _ = io.WriteString(p.pw, "Private banner "+secretCanary+"\n"+authURL+"\nWaiting...\n")
		},
	}
	mgr := newTestMCPAuthManager(exec)
	target := mcpAuthTarget{RuntimeCmd: "docker", ContainerID: "cid-1", RunID: "run-1", ExecUser: "scion", WorkDir: "/workspace"}
	binding := mcpauth.BrokerBinding{
		HubID:                "hub-1",
		ProjectID:            uuid.NewString(),
		AgentID:              uuid.NewString(),
		ContainerID:          "cid-1",
		AgentRunID:           "run-1",
		AgentGeneration:      1,
		ConfigSHA256:         "sha-1",
		AttemptID:            uuid.NewString(),
		ProcessNonce:         uuid.NewString(),
		ServerName:           "auth-probe",
		ExpectedServerURL:    "https://fixture.test/mcp",
		ExpectedCallbackPort: 18541,
	}

	// Start login attempt.
	receipt, err := mgr.Start(context.Background(), target, mcpauth.BrokerStartRequest{
		Binding:  binding,
		Mode:     mcpauth.ModeLogin,
		Deadline: time.Now().UTC().Add(5 * time.Minute),
	})
	require.NoError(t, err)
	assert.Equal(t, mcpauth.StateStarting, receipt.State)

	// Idempotent start with same AttemptID returns receipt without starting a second process.
	receipt2, err := mgr.Start(context.Background(), target, mcpauth.BrokerStartRequest{
		Binding:  binding,
		Mode:     mcpauth.ModeLogin,
		Deadline: time.Now().UTC().Add(5 * time.Minute),
	})
	require.NoError(t, err)
	assert.Equal(t, receipt.AttemptID, receipt2.AttemptID)
	assert.Equal(t, int32(1), exec.startCount.Load())

	// Second concurrent attempt on same (hub, project, container, server) is refused with busy.
	otherBinding := binding
	otherBinding.AttemptID = uuid.NewString()
	otherBinding.ProcessNonce = uuid.NewString()
	_, err = mgr.Start(context.Background(), target, mcpauth.BrokerStartRequest{
		Binding:  otherBinding,
		Mode:     mcpauth.ModeLogin,
		Deadline: time.Now().UTC().Add(5 * time.Minute),
	})
	require.Error(t, err)
	var be *mcpauth.BrokerError
	require.ErrorAs(t, err, &be)
	assert.Equal(t, mcpauth.ErrBusy, be.ErrorCode)

	// Wait for awaiting_authorization.
	require.Eventually(t, func() bool {
		r, gerr := mgr.GetStatus(binding)
		return gerr == nil && r.State == mcpauth.StateAwaitingAuthorization
	}, 2*time.Second, 20*time.Millisecond)

	// Receipt must NEVER contain raw PTY output or auth URL.
	r, err := mgr.GetStatus(binding)
	require.NoError(t, err)
	rBytes, _ := json.Marshal(r)
	assert.NotContains(t, string(rBytes), secretCanary)
	assert.NotContains(t, string(rBytes), "secretstate")

	// Authorization link is available from memory only while awaiting_authorization.
	link, err := mgr.GetAuthorizationLink(binding)
	require.NoError(t, err)
	assert.Equal(t, authURL, link.URL)
	assert.Equal(t, "probe:read", link.RequestedScope)

	// Complete login process -> transitions to authorized (NEVER ready) and clears URL.
	exec.mu.Lock()
	exec.lastProc.finish(0)
	exec.mu.Unlock()

	require.Eventually(t, func() bool {
		r, gerr := mgr.GetStatus(binding)
		return gerr == nil && r.State == mcpauth.StateAuthorized
	}, 2*time.Second, 20*time.Millisecond)

	_, err = mgr.GetAuthorizationLink(binding)
	require.Error(t, err, "authorization link must be cleared after login exit")

	// Trigger health check -> ready with verified_at.
	_, err = mgr.TriggerCheck(mcpauth.BrokerCheckRequest{
		Binding:  binding,
		Deadline: time.Now().UTC().Add(5 * time.Minute),
	})
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		r, gerr := mgr.GetStatus(binding)
		return gerr == nil && r.State == mcpauth.StateReady && r.VerifiedAt != nil
	}, 2*time.Second, 20*time.Millisecond)

	// Cancelling an already-ready attempt returns ready without rewriting it.
	cancelReceipt, err := mgr.Cancel(binding)
	require.NoError(t, err)
	assert.Equal(t, mcpauth.StateReady, cancelReceipt.State)
}

func TestMCPAuthManager_UnsupportedRuntimeAndVersionAndCancel(t *testing.T) {
	exec := &fakeMCPAuthExecutor{
		containerAlive: true,
		versionOut:     "2.1.331 (Claude Code)\n",
	}
	mgr := newTestMCPAuthManager(exec)
	binding := mcpauth.BrokerBinding{
		HubID:        "hub-1",
		ProjectID:    uuid.NewString(),
		AgentID:      uuid.NewString(),
		ContainerID:  "cid-1",
		AttemptID:    uuid.NewString(),
		ProcessNonce: uuid.NewString(),
		ServerName:   "auth-probe",
	}

	// Non-Docker runtime rejected.
	_, err := mgr.Start(context.Background(), mcpAuthTarget{RuntimeCmd: "kubernetes", ContainerID: "cid-1"}, mcpauth.BrokerStartRequest{
		Binding:  binding,
		Mode:     mcpauth.ModeLogin,
		Deadline: time.Now().UTC().Add(time.Minute),
	})
	var be *mcpauth.BrokerError
	require.ErrorAs(t, err, &be)
	assert.Equal(t, mcpauth.ErrUnsupportedRuntime, be.ErrorCode)

	// Wrong Claude version rejected.
	_, err = mgr.Start(context.Background(), mcpAuthTarget{RuntimeCmd: "docker", ContainerID: "cid-1"}, mcpauth.BrokerStartRequest{
		Binding:  binding,
		Mode:     mcpauth.ModeLogin,
		Deadline: time.Now().UTC().Add(time.Minute),
	})
	require.ErrorAs(t, err, &be)
	assert.Equal(t, mcpauth.ErrUnsupportedClient, be.ErrorCode)

	// Fix version, start, then cancel -> process terminated.
	exec.versionOut = "2.1.332 (Claude Code)\n"
	binding.AttemptID = uuid.NewString()
	binding.ProcessNonce = uuid.NewString()
	_, err = mgr.Start(context.Background(), mcpAuthTarget{RuntimeCmd: "docker", ContainerID: "cid-1"}, mcpauth.BrokerStartRequest{
		Binding:  binding,
		Mode:     mcpauth.ModeLogin,
		Deadline: time.Now().UTC().Add(time.Minute),
	})
	require.NoError(t, err)

	cancelReceipt, err := mgr.Cancel(binding)
	require.NoError(t, err)
	assert.Equal(t, mcpauth.StateCancelled, cancelReceipt.State)
	assert.True(t, exec.lastProc.terminated.Load())
}

func TestMCPAuthManager_LiveContainerPinningAndMismatch(t *testing.T) {
	authURL := "https://auth.example.test/auth/authorize?response_type=code&client_id=scion-mcp-auth-test&redirect_uri=http%3A%2F%2Flocalhost%3A18541%2Fcallback&code_challenge=E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM&code_challenge_method=S256&scope=probe%3Aread&state=st1"

	exec := &fakeMCPAuthExecutor{
		containerAlive: true,
		versionOut:     "2.1.332 (Claude Code)\n",
		healthOut:      "auth-probe:\n  Status: ✓ Connected\n  URL: https://fixture.test/mcp\n",
		healthExit:     0,
		onStart: func(p *fakeLoginProc) {
			_, _ = io.WriteString(p.pw, authURL+"\r\nWaiting for authorization...\r\n")
		},
	}
	mgr := newTestMCPAuthManager(exec)
	liveTarget := mcpAuthTarget{
		RuntimeCmd:  "docker",
		ContainerID: "docker-cid-live",
		RunID:       "run-live",
		AgentID:     "agent-live",
		ExecUser:    "scion",
		WorkDir:     "/workspace",
	}
	baseBinding := mcpauth.BrokerBinding{
		HubID:                "hub-1",
		ProjectID:            uuid.NewString(),
		AgentID:              "agent-live",
		AgentRunID:           "run-live",
		AgentGeneration:      2,
		ConfigSHA256:         "cfg-sha-1",
		AttemptID:            uuid.NewString(),
		ProcessNonce:         uuid.NewString(),
		ServerName:           "auth-probe",
		ExpectedServerURL:    "https://fixture.test/mcp",
		ExpectedCallbackPort: 18541,
	}

	// 1. Provisional "run:" prefix in ContainerID is NO LONGER bypassed -> placement_changed.
	prefixBinding := baseBinding
	prefixBinding.ContainerID = "run:run-live"
	_, err := mgr.Start(context.Background(), liveTarget, mcpauth.BrokerStartRequest{
		Binding:  prefixBinding,
		Mode:     mcpauth.ModeLogin,
		Deadline: time.Now().UTC().Add(time.Minute),
	})
	var be *mcpauth.BrokerError
	require.ErrorAs(t, err, &be)
	assert.Equal(t, mcpauth.ErrPlacementChanged, be.ErrorCode)

	// 2. Start with mismatched AgentRunID -> placement_changed.
	wrongRunBinding := baseBinding
	wrongRunBinding.AgentRunID = "run-other"
	_, err = mgr.Start(context.Background(), liveTarget, mcpauth.BrokerStartRequest{
		Binding:  wrongRunBinding,
		Mode:     mcpauth.ModeLogin,
		Deadline: time.Now().UTC().Add(time.Minute),
	})
	require.ErrorAs(t, err, &be)
	assert.Equal(t, mcpauth.ErrPlacementChanged, be.ErrorCode)

	// 3. Start with mismatched explicit ContainerID -> placement_changed.
	wrongCIDBinding := baseBinding
	wrongCIDBinding.ContainerID = "docker-cid-old"
	_, err = mgr.Start(context.Background(), liveTarget, mcpauth.BrokerStartRequest{
		Binding:  wrongCIDBinding,
		Mode:     mcpauth.ModeLogin,
		Deadline: time.Now().UTC().Add(time.Minute),
	})
	require.ErrorAs(t, err, &be)
	assert.Equal(t, mcpauth.ErrPlacementChanged, be.ErrorCode)

	// 4. Start with empty ContainerID + matching AgentRunID -> succeeds and pins resolved live ContainerID.
	receipt, err := mgr.Start(context.Background(), liveTarget, mcpauth.BrokerStartRequest{
		Binding:  baseBinding,
		Mode:     mcpauth.ModeLogin,
		Deadline: time.Now().UTC().Add(time.Minute),
	})
	require.NoError(t, err)
	assert.Equal(t, "docker-cid-live", receipt.ContainerID)

	pinned := baseBinding
	pinned.ContainerID = receipt.ContainerID

	require.Eventually(t, func() bool {
		r, gerr := mgr.GetStatus(pinned)
		return gerr == nil && r.State == mcpauth.StateAwaitingAuthorization
	}, 2*time.Second, 20*time.Millisecond)

	// 5. Status/Link/Check with mismatched container, RunID, generation, or config SHA -> placement_changed.
	badContainer := pinned
	badContainer.ContainerID = "docker-cid-other"
	_, err = mgr.GetStatus(badContainer)
	require.ErrorAs(t, err, &be)
	assert.Equal(t, mcpauth.ErrPlacementChanged, be.ErrorCode)

	badRun := pinned
	badRun.AgentRunID = "run-restarted"
	_, err = mgr.GetAuthorizationLink(badRun)
	require.ErrorAs(t, err, &be)
	assert.Equal(t, mcpauth.ErrPlacementChanged, be.ErrorCode)

	badGen := pinned
	badGen.AgentGeneration = 3
	_, err = mgr.TriggerCheck(mcpauth.BrokerCheckRequest{Binding: badGen, Deadline: time.Now().UTC().Add(time.Minute)})
	require.ErrorAs(t, err, &be)
	assert.Equal(t, mcpauth.ErrPlacementChanged, be.ErrorCode)

	badSHA := pinned
	badSHA.ConfigSHA256 = "cfg-sha-changed"
	_, err = mgr.GetStatus(badSHA)
	require.ErrorAs(t, err, &be)
	assert.Equal(t, mcpauth.ErrPlacementChanged, be.ErrorCode)

	// 6. Live container disappears -> GetAuthorizationLink rejects with placement_changed.
	exec.mu.Lock()
	exec.containerAlive = false
	exec.mu.Unlock()
	_, err = mgr.GetAuthorizationLink(pinned)
	require.ErrorAs(t, err, &be)
	assert.Equal(t, mcpauth.ErrPlacementChanged, be.ErrorCode)
}

func TestMCPAuthManager_BlankContainerIDRecoveryAndCancelReleasesExclusivity(t *testing.T) {
	exec := &fakeMCPAuthExecutor{
		containerAlive: true,
		versionOut:     "2.1.332 (Claude Code)\n",
	}
	mgr := newTestMCPAuthManager(exec)
	target := mcpAuthTarget{
		RuntimeCmd:  "docker",
		ContainerID: "docker-cid-real-1",
		RunID:       "run-rec-1",
		AgentID:     "agent-rec-1",
		ExecUser:    "scion",
		WorkDir:     "/workspace",
	}
	unpinnedBinding := mcpauth.BrokerBinding{
		HubID:                "hub-1",
		ProjectID:            "proj-1",
		AgentID:              "agent-rec-1",
		AgentSlug:            "agent-rec",
		ContainerID:          "", // Hub had provisional token and blanked it
		AgentRunID:           "run-rec-1",
		AgentGeneration:      1,
		AttemptID:            "att-rec-1",
		ProcessNonce:         "nonce-rec-1",
		ServerName:           "auth-probe",
		ExpectedServerURL:    "https://fixture.test/mcp",
		ExpectedCallbackPort: 18541,
		ConfigSHA256:         "cfg-rec-1",
		InitiatingUserID:     "user-1",
	}

	receipt, err := mgr.Start(context.Background(), target, mcpauth.BrokerStartRequest{
		Binding:  unpinnedBinding,
		Mode:     mcpauth.ModeLogin,
		Deadline: time.Now().UTC().Add(time.Minute),
	})
	require.NoError(t, err)
	assert.Equal(t, "docker-cid-real-1", receipt.ContainerID)
	exec.mu.Lock()
	firstProc := exec.lastProc
	exec.mu.Unlock()
	require.NotNil(t, firstProc)

	// Simulate Hub Start receipt never applied: Hub polls GetStatus with blank ContainerID.
	statusReceipt, err := mgr.GetStatus(unpinnedBinding)
	require.NoError(t, err)
	assert.Equal(t, "docker-cid-real-1", statusReceipt.ContainerID)

	// Hub cancels with blank ContainerID -> must terminate process AND release exclusivity key.
	cancelReceipt, err := mgr.Cancel(unpinnedBinding)
	require.NoError(t, err)
	assert.Equal(t, mcpauth.StateCancelled, cancelReceipt.State)
	assert.True(t, firstProc.terminated.Load())

	// A fresh attempt on the same container + server must NOT hit busy!
	freshBinding := unpinnedBinding
	freshBinding.AttemptID = "att-rec-2"
	freshBinding.ProcessNonce = "nonce-rec-2"
	freshReceipt, err := mgr.Start(context.Background(), target, mcpauth.BrokerStartRequest{
		Binding:  freshBinding,
		Mode:     mcpauth.ModeLogin,
		Deadline: time.Now().UTC().Add(time.Minute),
	})
	require.NoError(t, err)
	assert.Equal(t, "att-rec-2", freshReceipt.AttemptID)
	_, _ = mgr.Cancel(freshBinding)
}

func TestMCPAuthManager_TerminalReceiptRetentionAndPruning(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Microsecond)
	var mu sync.Mutex
	clock := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	exec := &fakeMCPAuthExecutor{
		containerAlive: true,
		versionOut:     "2.1.332 (Claude Code)\n",
	}
	mgr := &MCPAuthManager{
		sessions: make(map[string]*mcpAuthSession),
		active:   make(map[mcpAuthExclusivityKey]string),
		adapter:  harness.NewClaudeMCPAuthAdapter(),
		executor: exec,
		nowFunc:  clock,
	}
	target := mcpAuthTarget{
		RuntimeCmd:  "docker",
		ContainerID: "docker-cid-prune",
		RunID:       "run-prune",
		AgentID:     "agent-prune",
	}
	binding := mcpauth.BrokerBinding{
		HubID:                "hub-1",
		ProjectID:            "proj-1",
		AgentID:              "agent-prune",
		AgentSlug:            "agent-prune",
		ContainerID:          "docker-cid-prune",
		AgentRunID:           "run-prune",
		AgentGeneration:      1,
		AttemptID:            "att-prune-1",
		ProcessNonce:         "nonce-prune-1",
		ServerName:           "auth-probe",
		ExpectedServerURL:    "https://fixture.test/mcp",
		ExpectedCallbackPort: 18541,
		ConfigSHA256:         "cfg-prune-1",
		InitiatingUserID:     "user-1",
	}
	_, err := mgr.Start(context.Background(), target, mcpauth.BrokerStartRequest{
		Binding:  binding,
		Mode:     mcpauth.ModeLogin,
		Deadline: now.Add(2 * time.Minute),
	})
	require.NoError(t, err)
	_, err = mgr.Cancel(binding)
	require.NoError(t, err)

	// Within 10-minute retention window: receipt is still returned.
	mu.Lock()
	now = now.Add(5 * time.Minute)
	mu.Unlock()
	r, err := mgr.GetStatus(binding)
	require.NoError(t, err)
	assert.Equal(t, mcpauth.StateCancelled, r.State)

	// Past 10-minute retention window: receipt is pruned -> 410 session_lost.
	mu.Lock()
	now = now.Add(6 * time.Minute)
	mu.Unlock()
	_, err = mgr.GetStatus(binding)
	var be *mcpauth.BrokerError
	require.ErrorAs(t, err, &be)
	assert.Equal(t, mcpauth.ErrSessionLost, be.ErrorCode)
}

func TestDockerMCPAuthExecArgs_SuppressesHooks(t *testing.T) {
	target := mcpAuthTarget{
		RuntimeCmd:  "docker",
		ContainerID: "cid-123",
		ExecUser:    "scion",
		WorkDir:     "/workspace",
	}

	t.Run("check command with nonce", func(t *testing.T) {
		got := dockerMCPAuthExecArgs(target, "nonce-check-1", []string{"claude", "mcp", "get", "auth-probe"})
		want := []string{
			"exec",
			"--user", "scion",
			"-w", "/workspace",
			"-e", "SCION_HOOK_SUPPRESS=1",
			"-e", "SCION_MCP_AUTH_NONCE=nonce-check-1",
			"cid-123",
			"claude", "mcp", "get", "auth-probe",
		}
		assert.Equal(t, want, got)
	})

	t.Run("version check without nonce still suppresses hooks", func(t *testing.T) {
		got := dockerMCPAuthExecArgs(target, "", []string{"claude", "--version"})
		want := []string{
			"exec",
			"--user", "scion",
			"-w", "/workspace",
			"-e", "SCION_HOOK_SUPPRESS=1",
			"cid-123",
			"claude", "--version",
		}
		assert.Equal(t, want, got)
	})
}

func TestDockerMCPAuthLoginPTYArgs_SuppressesHooks(t *testing.T) {
	target := mcpAuthTarget{
		RuntimeCmd:  "docker",
		ContainerID: "cid-456",
		ExecUser:    "scion",
		WorkDir:     "/workspace",
	}

	t.Run("login command with nonce", func(t *testing.T) {
		got := dockerMCPAuthLoginPTYArgs(target, "nonce-login-1", []string{"claude", "mcp", "login", "auth-probe", "--no-browser"})
		want := []string{
			"exec", "-it",
			"--user", "scion",
			"-w", "/workspace",
			"-e", "SCION_HOOK_SUPPRESS=1",
			"-e", "SCION_MCP_AUTH_NONCE=nonce-login-1",
			"cid-456",
			"claude", "mcp", "login", "auth-probe", "--no-browser",
		}
		assert.Equal(t, want, got)
	})

	t.Run("login command without nonce still suppresses hooks", func(t *testing.T) {
		got := dockerMCPAuthLoginPTYArgs(target, "", []string{"claude", "mcp", "login", "auth-probe", "--no-browser"})
		want := []string{
			"exec", "-it",
			"--user", "scion",
			"-w", "/workspace",
			"-e", "SCION_HOOK_SUPPRESS=1",
			"cid-456",
			"claude", "mcp", "login", "auth-probe", "--no-browser",
		}
		assert.Equal(t, want, got)
	})
}

func TestMCPAuthManager_ArbitraryServerAndEphemeralCallbackPort(t *testing.T) {
	ephemeralURL := "https://hub.example.test/oauth/authorize?response_type=code&client_id=dcr-client&redirect_uri=http%3A%2F%2Flocalhost%3A54321%2Fcallback&code_challenge=E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM&code_challenge_method=S256&scope=mcp%3Aread&state=ephemeral_state"

	exec := &fakeMCPAuthExecutor{
		containerAlive: true,
		versionOut:     "2.2.0 (Claude Code)\n",
		healthOut:      "scion-hub:\n  Status: ✓ Connected\n  URL: https://hub.example.test/mcp\n",
		healthExit:     0,
		onStart: func(p *fakeLoginProc) {
			_, _ = io.WriteString(p.pw, "Open this URL:\n"+ephemeralURL+"\nWaiting...\n")
		},
	}
	mgr := newTestMCPAuthManager(exec)
	target := mcpAuthTarget{RuntimeCmd: "docker", ContainerID: "cid-eph", RunID: "run-eph", ExecUser: "scion", WorkDir: "/workspace"}
	ctx := context.Background()

	// Rejects flag-like server names with configuration_mismatch.
	badBinding := mcpauth.BrokerBinding{
		HubID:             "hub-1",
		ProjectID:         uuid.NewString(),
		AgentID:           uuid.NewString(),
		ContainerID:       "cid-eph",
		AgentRunID:        "run-eph",
		AttemptID:         uuid.NewString(),
		ProcessNonce:      uuid.NewString(),
		ServerName:        "--no-browser",
		ExpectedServerURL: "https://hub.example.test/mcp",
		ConfigSHA256:      "sha-bad",
	}
	_, err := mgr.Start(ctx, target, mcpauth.BrokerStartRequest{
		Binding:  badBinding,
		Mode:     mcpauth.ModeLogin,
		Deadline: time.Now().UTC().Add(2 * time.Minute),
	})
	require.Error(t, err)
	var be *mcpauth.BrokerError
	require.ErrorAs(t, err, &be)
	assert.Equal(t, mcpauth.ErrConfigurationMismatch, be.ErrorCode)

	// Accepts arbitrary valid server name with ExpectedCallbackPort == 0 and captures port 54321.
	binding := mcpauth.BrokerBinding{
		HubID:                "hub-1",
		ProjectID:            uuid.NewString(),
		AgentID:              uuid.NewString(),
		ContainerID:          "cid-eph",
		AgentRunID:           "run-eph",
		AttemptID:            uuid.NewString(),
		ProcessNonce:         uuid.NewString(),
		ServerName:           "scion-hub",
		ExpectedServerURL:    "https://hub.example.test/mcp",
		ExpectedCallbackPort: 0,
		ConfigSHA256:         "sha-eph",
	}
	_, err = mgr.Start(ctx, target, mcpauth.BrokerStartRequest{
		Binding:  binding,
		Mode:     mcpauth.ModeLogin,
		Deadline: time.Now().UTC().Add(2 * time.Minute),
	})
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		rec, gerr := mgr.GetStatus(binding)
		return gerr == nil && rec.State == mcpauth.StateAwaitingAuthorization && rec.CallbackPort == 54321
	}, 2*time.Second, 10*time.Millisecond)

	link, err := mgr.GetAuthorizationLink(binding)
	require.NoError(t, err)
	assert.Equal(t, ephemeralURL, link.URL)
	assert.Equal(t, "hub.example.test", link.AuthHost)

	exec.mu.Lock()
	proc := exec.lastProc
	exec.mu.Unlock()
	proc.finish(0)

	require.Eventually(t, func() bool {
		rec, gerr := mgr.GetStatus(binding)
		return gerr == nil && rec.State == mcpauth.StateAuthorized
	}, 2*time.Second, 10*time.Millisecond)

	_, err = mgr.TriggerCheck(mcpauth.BrokerCheckRequest{
		Binding:  binding,
		Deadline: time.Now().UTC().Add(2 * time.Minute),
	})
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		rec, gerr := mgr.GetStatus(binding)
		return gerr == nil && rec.State == mcpauth.StateReady
	}, 2*time.Second, 10*time.Millisecond)
}
