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

package commands

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	core "github.com/GoogleCloudPlatform/scion/pkg/conduit"
	"github.com/GoogleCloudPlatform/scion/pkg/projectkeys"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/conduit"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/conduit/hostkey"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/conduit/sshd"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/control"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/hub"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/log"
	scionportforward "github.com/GoogleCloudPlatform/scion/pkg/sciontool/portforward"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/statusrelay"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/supervisor"
)

// envSSHMaxChannels overrides the SSH server's per-connection channel
// cap (default sshd.DefaultMaxChannels).
const envSSHMaxChannels = "SCION_CONDUIT_SSH_MAX_CHANNELS"

// portForwarding chooses how the hub reaches the agent's ports.
type portForwarding struct {
	getenv         func(string) string
	disableConduit bool
	// conduit builds the conduit dialer; legacy runs the port-forward
	// tunnel until ctx ends.
	conduit func() (conduitRunner, error)
	legacy  func(ctx context.Context)
}

type conduitRunner interface {
	Run(ctx context.Context) error
}

// run dials the conduit endpoint only when the hub advertises it
// (hub.conduit in SCION_HUB_EXPERIMENTS) and the caller has not disabled it. Without the
// capability it runs exactly the legacy tunnel and never calls
// /api/v1/conduit. A hub that answers the conduit endpoint with 404 falls
// back to the legacy tunnel.
func (p portForwarding) run(ctx context.Context) {
	if p.disableConduit || !conduit.HubServesConduit(p.getenv) {
		p.legacy(ctx)
		return
	}
	a, err := p.conduit()
	if err != nil {
		log.Error("Conduit: cannot start (%v); using the port-forward tunnel", err)
		p.legacy(ctx)
		return
	}
	log.Info("Started conduit dialer")
	err = a.Run(ctx)
	switch {
	case errors.Is(err, conduit.ErrUnsupported):
		log.Info("Conduit: hub has no conduit endpoint; using the port-forward tunnel")
		p.legacy(ctx)
	case err != nil && ctx.Err() == nil:
		log.Error("Conduit dialer stopped: %v", err)
	}
}

// newPortForwarding wires portForwarding to the hub client; getenv reads
// the agent environment (os.Getenv outside tests). ptyUser is the agent
// user that PTY streams' tmux clients run as; ssh is the conduit SSH
// server (prepareConduitSSH), nil when there is none. deliver, when not nil,
// registers the deliver-message control route (conduitDeliverOptions);
// execOpts, when not nil, registers the exec routes (conduitExecOptions).
func newPortForwarding(c *hub.Client, disableConduit bool, ptyUser conduit.PTYUser, ssh *sshd.Config, deliver *control.DeliverOptions, execOpts *control.ExecOptions, getenv func(string) string) portForwarding {
	return newPortForwardingWithDeniedPorts(c, disableConduit, ptyUser, ssh, deliver, execOpts, getenv, nil)
}

func newPortForwardingWithDeniedPorts(c *hub.Client, disableConduit bool, ptyUser conduit.PTYUser, ssh *sshd.Config, deliver *control.DeliverOptions, execOpts *control.ExecOptions, getenv func(string) string, extraDeniedPorts []int) portForwarding {
	return portForwarding{
		getenv:         getenv,
		disableConduit: disableConduit,
		conduit: func() (conduitRunner, error) {
			// The control handler is the session's only RPC target: a
			// hub-originated RpcRequest reaches /v1/control/* and nothing
			// else in sciontool.
			ctl := control.New(control.Options{KickTokenRefresh: c.KickTokenRefresh, Deliver: deliver, Exec: execOpts})
			a, err := conduit.New(conduit.Options{
				HubURL:                c.HubURL(),
				AgentID:               c.AgentID(),
				ProjectID:             projectkeys.ProjectIDFromEnv(getenv),
				LaunchID:              getenv(conduit.EnvLaunchID),
				Token:                 c.AuthToken,
				ApplyTransportHeaders: c.ApplyTransportHeaders,
				HTTPClient:            c.HTTPClient(),
				PTYUser:               ptyUser,
				SSH:                   ssh,
				Policy:                conduitPolicyWithExtraDenied(getenv, extraDeniedPorts),
				// After a 4401 the reconnect waits for the refresh loop's
				// next result instead of refreshing itself, so refreshes
				// stay single-flight; the redial then presents the token
				// the loop produced. The loop serves no kick while it backs
				// off after failed refreshes (up to 5 minutes), so a 4401
				// in that window gives up after the bound and the redial
				// uses the current token.
				RefreshCredential: func(ctx context.Context) error {
					return c.KickTokenRefreshWait(ctx, conduitCredentialRefreshBound)
				},
				Session:   core.Config{RPCHandler: control.RPCHandler(ctl)},
				RPCRoutes: ctl.Routes(),
				Features:  ctl.Features(),
			})
			if err != nil {
				return nil, err
			}
			return authRefreshingAgent{agent: a, client: c}, nil
		},
		legacy: func(ctx context.Context) {
			log.Info("Started port-forward tunnel manager")
			scionportforward.NewManager(c).SetDeniedPorts(extraDeniedPorts).Run(ctx)
		},
	}
}

// conduitCredentialRefreshBound bounds how long a reconnect after a 4401
// waits for the refresh loop: one refresh request's timeout plus margin.
const conduitCredentialRefreshBound = hub.DefaultTokenRefreshTimeout + 15*time.Second

// authRefreshingAgent runs the conduit agent and, while it runs, sends
// each token the refresh loop obtains to the hub as AuthRefresh on the
// live session. A failed refresh sends nothing.
type authRefreshingAgent struct {
	agent  *conduit.Agent
	client *hub.Client
}

func (r authRefreshingAgent) Run(ctx context.Context) error {
	unsubscribe := r.client.SubscribeTokenRefresh(func(res hub.TokenRefreshResult) {
		if res.Err != nil || res.Token == "" {
			return
		}
		// Off the refresh loop's goroutine: the send may wait for room
		// on the session. These goroutines can run in any order;
		// RefreshAuth orders tokens by Seq and drops stale ones.
		go func() {
			if err := r.agent.RefreshAuth(res.Token, res.Seq); err != nil && !errors.Is(err, conduit.ErrNoLiveSession) {
				log.Debug("Conduit: sending the refreshed credential failed: %v", err)
			}
		}()
	})
	defer unsubscribe()
	return r.agent.Run(ctx)
}

// conduitDeliverOptions returns the deliver-message route options, or nil
// when the route must not be registered (design v2.22 §1.5): the agent was
// launched without hub.conduit_deliver, tmux is not on PATH, or the child
// does not run the harness in the "scion" tmux session the route pastes
// into. Commands run as the PTY user, which owns that tmux server; agentHome
// and u.UID/u.GID are wired into DeliverOptions so busy detection reads the
// harness user's agent-info.json and /tmp delivery files are owned by the
// harness user rather than root.
func conduitDeliverOptions(getenv func(string) string, lookPath func(string) (string, error), childArgs []string, u conduit.PTYUser, agentHome string) *control.DeliverOptions {
	_, err := lookPath("tmux")
	if !control.DeliverEnabled(getenv, err == nil) || !childRunsScionTmux(childArgs) {
		return nil
	}
	opts := &control.DeliverOptions{
		Runner:       control.NewLocalRunner(u.UID, u.GID, u.Username, u.RequirePrivilegeDrop),
		FileOwnerUID: u.UID,
		FileOwnerGID: u.GID,
	}
	if agentHome != "" {
		opts.AgentInfoPath = filepath.Join(agentHome, "agent-info.json")
		opts.StatusRelaySocketPath = statusrelay.SocketPath(agentHome)
	}
	return opts
}

// conduitExecOptions returns the exec route options (exec-start and
// exec-status), or nil when the routes must not be registered: the agent
// was launched without hub.exec_schedules (or the platform cannot run
// them; control.ExecEnabled). Runs execute as the PTY user, with its
// privilege-drop rule, in env: the harness's tmux session environment
// (harnessShellEnv).
func conduitExecOptions(getenv func(string) string, u conduit.PTYUser, env func() ([]string, error)) *control.ExecOptions {
	if !control.ExecEnabled(getenv) {
		return nil
	}
	return &control.ExecOptions{
		UID:                  u.UID,
		GID:                  u.GID,
		Username:             u.Username,
		RequirePrivilegeDrop: u.RequirePrivilegeDrop,
		Env:                  env,
		LaunchID:             getenv(conduit.EnvLaunchID),
	}
}

// harnessShellEnv returns the environment of scheduled exec runs, built
// for each run from the harness's configuration: the same environment the
// harness child (and so its tmux session) gets, secret overrides included.
func harnessShellEnv(cfg supervisor.Config) func() ([]string, error) {
	return func() ([]string, error) { return supervisor.HarnessShellEnv(cfg, os.Environ()) }
}

// childRunsScionTmux reports whether the child command starts tmux session
// "scion" (`tmux new-session ... -s scion ...`), where the harness runs in
// window 0. The runtimes pass it as one shell string (`sh -c "tmux
// new-session -d -s scion -n agent ..."`, pkg/runtime/common.go
// buildTmuxStartCmd), so every argument is split into words.
func childRunsScionTmux(args []string) bool {
	var words []string
	for _, a := range args {
		words = append(words, strings.Fields(a)...)
	}
	tmux, newSession := false, false
	for i, w := range words {
		switch {
		case filepath.Base(w) == "tmux":
			tmux, newSession = true, false
		case tmux && (w == "new-session" || w == "new"):
			newSession = true
		case tmux && newSession && w == "-s" && i+1 < len(words) && words[i+1] == "scion":
			return true
		}
	}
	return false
}

// conduitPTYUser is the identity PTY streams' tmux clients run as: the
// harness's (see harnessSupervisorConfig), which owns the tmux server.
func conduitPTYUser(targetUID, targetGID int, rootless, requirePrivilegeDrop bool) conduit.PTYUser {
	u := conduit.PTYUser{UID: targetUID, GID: targetGID, RequirePrivilegeDrop: requirePrivilegeDrop}
	if targetUID > 0 || rootless {
		u.Username = "scion"
	}
	return u
}

// conduitHostKeyDir holds the conduit SSH host key files (a variable so
// tests can point it at a temporary directory).
var conduitHostKeyDir = hostkey.DefaultDir

// newConduitSSH builds the embedded SSH server's configuration. It is
// only called once the conduit dialer is being started (hub.conduit on),
// so with conduit off no SSH server or host key exists. The host key is
// kept per agent launch (hostkey.LoadOrCreate with SCION_LAUNCH_ID): a
// container restart keeps it, a new launch gets a new one. When it cannot
// be stored, it is held in memory, with one warning. A variable so tests
// can observe the calls.
var newConduitSSH = func(ptyUser conduit.PTYUser, env func() ([]string, error), getenv func(string) string) (*sshd.Config, error) {
	res, err := hostkey.LoadOrCreate(conduitHostKeyDir, getenv(conduit.EnvLaunchID))
	if err != nil {
		return nil, err
	}
	if !res.Persisted {
		log.Warn("Conduit: SSH host key held in memory only (%s)", res.Reason)
	}
	key := res.Signer
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	return &sshd.Config{
		HostKey:     key,
		User:        sshd.User(ptyUser),
		Env:         env,
		MaxChannels: sshMaxChannels(getenv),
		HelperPath:  exe,
	}, nil
}

// sshHostKeyReporter reports the SSH host key's public line to the hub
// (*hub.Client in production).
type sshHostKeyReporter interface {
	ReportSSHHostKey(ctx context.Context, publicKey string) error
}

// reportSSHHostKeyTimeout bounds the background report, retries included.
var reportSSHHostKeyTimeout = 2 * time.Minute

// conduitSSHFirstReportWait bounds the first host key report, which runs
// before the harness starts.
var conduitSSHFirstReportWait = 5 * time.Second

// prepareConduitSSH builds the conduit SSH server's configuration and
// makes the first attempt to report its host key, before the harness
// starts. It returns nil, building and reporting nothing, unless enabled
// (conduit not disabled), the hub serves conduit and the operator policy
// allows ssh; the caller checks that a hub client is configured and port
// forwarding is not disabled.
// A first report that does not succeed within conduitSSHFirstReportWait
// continues in the background (reportSSHHostKey). The first host key
// reported for a run is kept; a repeat of the same key succeeds.
func prepareConduitSSH(r sshHostKeyReporter, enabled bool, ptyUser conduit.PTYUser, env func() ([]string, error), getenv func(string) string) *sshd.Config {
	return prepareConduitSSHWithDeniedPorts(r, enabled, ptyUser, env, getenv, nil)
}

func prepareConduitSSHWithDeniedPorts(r sshHostKeyReporter, enabled bool, ptyUser conduit.PTYUser, env func() ([]string, error), getenv func(string) string, extraDeniedPorts []int) *sshd.Config {
	if !enabled || !conduit.HubServesConduit(getenv) {
		return nil
	}
	policy := conduitPolicyWithExtraDenied(getenv, extraDeniedPorts)
	if policy.DisableSSH {
		log.Info("Conduit: SSH server disabled by the hub's conduit policy")
		return nil
	}
	ssh, err := newConduitSSH(ptyUser, env, getenv)
	if err != nil {
		log.Error("Conduit: SSH server unavailable (%v); not offering ssh streams", err)
		return nil
	}
	ssh.Policy = policy
	key := sshd.AuthorizedKey(ssh.HostKey)
	ctx, cancel := context.WithTimeout(context.Background(), conduitSSHFirstReportWait)
	err = r.ReportSSHHostKey(ctx, key)
	cancel()
	if err != nil {
		log.Info("Conduit: SSH host key report continues in the background (%v)", err)
		go reportSSHHostKeyWithTimeout(r, key, reportSSHHostKeyTimeout)
	}
	return ssh
}

// reportSSHHostKey sends the host key's public line to the hub once (the
// client retries transient failures), so it can be served as the agent's
// sshHostKey. The reported host key is bound to the reporting agent's
// current run. A failure is logged and otherwise ignored.
func reportSSHHostKey(r sshHostKeyReporter, publicKey string) {
	reportSSHHostKeyWithTimeout(r, publicKey, reportSSHHostKeyTimeout)
}

func reportSSHHostKeyWithTimeout(r sshHostKeyReporter, publicKey string, timeout time.Duration) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	if err := r.ReportSSHHostKey(ctx, publicKey); err != nil {
		log.Warn("Conduit: SSH host key not reported: %v", err)
	}
}

// sshSessionEnv returns the environment of SSH sessions, built for each
// session by the supervisor from the harness's configuration: SSH
// sessions do not receive secret overrides; other environment matches the
// harness child.
func sshSessionEnv(cfg supervisor.Config) func() ([]string, error) {
	return func() ([]string, error) { return supervisor.SSHSessionEnv(cfg, os.Environ()) }
}

// sshMaxChannels reads envSSHMaxChannels: a positive integer, or the
// default (with a warning when the value is set but invalid).
func sshMaxChannels(getenv func(string) string) int {
	raw := getenv(envSSHMaxChannels)
	if raw == "" {
		return sshd.DefaultMaxChannels
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 {
		log.Warn("Conduit: ignoring %s=%q (want a positive integer); using %d", envSSHMaxChannels, raw, sshd.DefaultMaxChannels)
		return sshd.DefaultMaxChannels
	}
	return n
}

// conduitPolicy reads core.EnvPolicy, failing closed on a bad value.
func conduitPolicy(getenv func(string) string) core.Policy {
	p, err := core.ParsePolicy(getenv(core.EnvPolicy))
	if err != nil {
		log.Error("Conduit: %v; refusing ssh and every port", err)
	}
	return p
}

// conduitPolicyWithExtraDenied reads core.EnvPolicy and adds any caller-supplied
// denied ports (such as substrate-serve's control server port) without mutating
// the parsed slice.
func conduitPolicyWithExtraDenied(getenv func(string) string, extraDeniedPorts []int) core.Policy {
	p := conduitPolicy(getenv)
	if len(extraDeniedPorts) > 0 {
		p.DenyPorts = mergeDeniedPorts(p.DenyPorts, extraDeniedPorts)
	}
	return p
}

// mergeDeniedPorts returns a new slice containing every positive port from base
// followed by any positive port from extra not already present.
func mergeDeniedPorts(base, extra []int) []int {
	out := make([]int, 0, len(base)+len(extra))
	for _, p := range base {
		if p > 0 && !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	for _, p := range extra {
		if p > 0 && !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	return out
}
