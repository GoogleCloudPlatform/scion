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

package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/agenthome"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/projectkeys"
	"github.com/GoogleCloudPlatform/scion/pkg/util"
)

// The docker-sandbox runtime runs each agent in a Docker Sandboxes microVM
// (https://docs.docker.com/ai/sandboxes/), driving the local sbx CLI. A
// sandbox has its own kernel, and its egress goes through sbx's host proxy,
// which is deny-by-default.
//
// A start is five sbx calls (design: GoogleCloudPlatform/scion#6699):
//
//  1. sbx create: a sandbox from the agent image, with the directory binds
//     and env buildCommonRunArgs built for every local runtime. sbx mounts
//     its first (primary) path at its own host path, so that is an empty
//     directory in the agent home (sbxPrimaryRel) and every bind follows as
//     HOST:TARGET;
//  2. sbx policy allow network: the Hub's host loopback port, when the agent
//     reaches the Hub on the host;
//  3. sbx run -d: detached, so sbx does not stop the sandbox once no session
//     is attached;
//  4. sbx exec -u root: prepareSandbox confines the sandbox and mounts the
//     single-file binds and masks sbx cannot (docker_sandbox_prepare.go);
//  5. sbx exec -u root: start sciontool init in the background, confined.
//     sbx never runs the image ENTRYPOINT: PID 1 is its own keepalive.
//
// sbx has no labels, so the runtime keeps each sandbox's scion labels in a
// broker-side records file (sbxRecordStore).

// dockerSandboxRuntimeName is the runtime's name, its settings type and its
// RunConfig.RuntimeName.
const dockerSandboxRuntimeName = "docker-sandbox"

// defaultSbxCommand is the sbx CLI, looked up on PATH.
const defaultSbxCommand = "sbx"

// Files the runtime keeps in the agent home, relative to it: sciontool
// init's output and its exit status. The home is a bind mount, so the
// broker reads both from the host (through agenthome, never following a
// link the agent may have planted).
const (
	sbxInitLogRel  = ".scion/sbx-init.log"
	sbxInitExitRel = ".scion/sbx-init.exit"
	// sbxPrimaryRel is the sandbox's primary path: an empty directory, since
	// sbx mounts the primary path read-write at its own host path.
	sbxPrimaryRel = ".scion/sbx-primary"
	// sbxLogReadMax bounds GetLogs.
	sbxLogReadMax = 8 << 20
)

// sbxListGroupTimeout bounds the detached context of a shared `sbx ls`.
const sbxListGroupTimeout = 15 * time.Second

// sbxHostEnvKeys are the environment variables the sbx CLI itself needs from
// the broker (to find its daemon and configuration).
var sbxHostEnvKeys = map[string]bool{
	"HOME": true, "PATH": true, "USER": true, "LOGNAME": true, "SHELL": true,
	"TMPDIR": true, "LANG": true, "TZ": true,
}

// sbxEnvNamePattern is an env name sbx takes literally.
var sbxEnvNamePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// sbxHostOwnEnvName reports whether name changes how a process on the broker
// host runs (the sbx CLI, its daemon or what they load). An agent env entry
// with such a name never enters the sbx process environment.
func sbxHostOwnEnvName(name string) bool {
	if sbxHostEnvKeys[name] {
		return true
	}
	switch name {
	case "SSLKEYLOGFILE", "OPENSSL_CONF", "GCONV_PATH", "DBUS_SESSION_BUS_ADDRESS",
		"SSH_AUTH_SOCK", "BASH_ENV", "ENV", "IFS":
		return true
	}
	if strings.HasSuffix(strings.ToUpper(name), "_PROXY") {
		return true
	}
	for _, prefix := range []string{"XDG_", "SBX_", "DOCKER_", "LD_", "DYLD_", "LC_", "SSL_CERT_", "GO"} {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}

// sbxLoaderEnvName reports whether name makes the dynamic loader or libc run
// or load something else. sbx gives the sandbox's environment to every exec,
// the root ones that run before the agent is confined included, so an agent
// env entry with such a name refuses the start.
func sbxLoaderEnvName(name string) bool {
	switch name {
	case "GLIBC_TUNABLES", "GCONV_PATH", "LOCPATH":
		return true
	}
	return strings.HasPrefix(name, "LD_")
}

// sbxSecretEnvNames returns the env names whose values are credentials on
// this launch, which stay off the sbx command line.
func sbxSecretEnvNames(cfg RunConfig, names []string) map[string]bool {
	secret := podmanSecretEnvNames(cfg)
	for _, n := range names {
		for _, suffix := range []string{"_TOKEN", "_KEY", "_SECRET", "_PASSWORD", "_CREDENTIALS"} {
			if strings.HasSuffix(strings.ToUpper(n), suffix) {
				secret[n] = true
			}
		}
	}
	return secret
}

// sbxRootPath is the PATH of everything the runtime runs as root in a
// sandbox, whatever PATH the agent env sets.
const sbxRootPath = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"

// sbxNameLocks holds one lock per sandbox name, so two starts of one name
// cannot both find it free.
var sbxNameLocks sync.Map

func lockSbxName(name string) (unlock func()) {
	m, _ := sbxNameLocks.LoadOrStore(name, &sync.Mutex{})
	mu := m.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

// DockerSandboxRuntime runs agents in Docker Sandboxes through the sbx CLI.
type DockerSandboxRuntime struct {
	// Command is the sbx CLI.
	Command string

	records *sbxRecordStore
	// recordsErr is why records could not be opened; every call that needs
	// them returns it.
	recordsErr error

	// listGroup collapses concurrent `sbx ls` calls into one.
	listGroup singleflight.Group
}

// NewDockerSandboxRuntime returns the docker-sandbox runtime, which runs the
// sbx CLI found on PATH (ExecCLI gives the Runtime Broker's attach path the
// same command).
func NewDockerSandboxRuntime() *DockerSandboxRuntime {
	rt := &DockerSandboxRuntime{Command: defaultSbxCommand}
	rt.records, rt.recordsErr = defaultSbxRecordStore()
	return rt
}

// NewDockerSandboxRuntimeForTest returns a docker-sandbox runtime that runs
// command as the sbx CLI and keeps its records in recordsDir.
func NewDockerSandboxRuntimeForTest(command, recordsDir string) *DockerSandboxRuntime {
	return &DockerSandboxRuntime{Command: command, records: &sbxRecordStore{dir: recordsDir}}
}

func (r *DockerSandboxRuntime) Name() string { return dockerSandboxRuntimeName }

// ExecCLI returns the command line program that runs `exec` for the runtime
// named runtimeName, for callers that exec into an agent with the runtime's
// CLI directly (the Runtime Broker's attach and tmux probes). For the
// container runtimes the name is the program; docker-sandbox's is sbx, whose
// exec takes the same -i, -t, -e and --user flags.
func ExecCLI(runtimeName string) string {
	if runtimeName == dockerSandboxRuntimeName {
		return defaultSbxCommand
	}
	return runtimeName
}

// ErrSandboxNotRunning is returned by AgentExecArgs for a sandbox an exec
// would start.
var ErrSandboxNotRunning = errors.New("sandbox is not running")

// AgentExecArgs returns the arguments, for ExecCLI(runtimeName), that run cmd
// in the agent container id with the exec flags. For docker-sandbox it first
// checks that the sandbox is running, since sbx exec starts a stopped one
// (without sciontool or the confinement prepareSandbox sets up), and runs cmd
// under no_new_privs; without -it, sbx is also told not to prompt.
func AgentExecArgs(ctx context.Context, runtimeName string, flags []string, id string, cmd ...string) ([]string, error) {
	var args []string
	if runtimeName == dockerSandboxRuntimeName {
		if err := NewDockerSandboxRuntime().requireRunning(ctx, id); err != nil {
			return nil, err
		}
		if !slices.Contains(flags, "-it") {
			args = append(args, "--no-input")
		}
		cmd = append(slices.Clone(sbxNoNewPrivs), cmd...)
	}
	args = append(append(append(args, "exec"), flags...), id)
	return append(args, cmd...), nil
}

func (r *DockerSandboxRuntime) ExecUser() string { return "scion" }

// HomeReadableByBroker implements BrokerReadableHomeRuntime: the agent home
// is a bind mount of the broker-local home directory.
func (r *DockerSandboxRuntime) HomeReadableByBroker() bool { return true }

// AsyncLaunchUnsupported implements AsyncLaunchUnsupportedRuntime: a start
// is several sbx calls the runtime cleans up itself, so the broker runs it
// synchronously.
func (r *DockerSandboxRuntime) AsyncLaunchUnsupported() bool { return true }

var (
	_ BrokerReadableHomeRuntime     = (*DockerSandboxRuntime)(nil)
	_ AsyncLaunchUnsupportedRuntime = (*DockerSandboxRuntime)(nil)
)

func (r *DockerSandboxRuntime) store() (*sbxRecordStore, error) {
	if r.recordsErr != nil {
		return nil, r.recordsErr
	}
	if r.records == nil {
		return nil, errors.New("docker-sandbox: no records store")
	}
	return r.records, nil
}

// Run creates and starts the agent's sandbox and returns its name, which is
// the handle every other method takes.
func (r *DockerSandboxRuntime) Run(ctx context.Context, cfg RunConfig) (string, error) {
	if err := checkImageVolumeLaunch(cfg.Volumes, r.Name()); err != nil {
		return "", err
	}
	if hasGitSSH(cfg.GitSSH) {
		return "", newGitSSHUnsupportedByRuntimeFailure(dockerSandboxRuntimeName)
	}
	if v, set := effectiveInitFirewall(cfg); set {
		if on, err := CloudRunInitFirewallRequested(v); err != nil || on {
			return "", sbxUnsupported("the init firewall (SCION_INIT_FIREWALL); egress is governed by sbx network policies")
		}
	}
	records, err := r.store()
	if err != nil {
		return "", err
	}
	if err := prepareContainerSecretEnv(&cfg); err != nil {
		return "", err
	}
	cfg.RuntimeName = dockerSandboxRuntimeName
	if cfg.UnixUsername == "" {
		cfg.UnixUsername = "scion"
	}
	args, err := buildCommonRunArgs(cfg)
	if err != nil {
		return "", err
	}
	spec, err := parseSbxSpec(args)
	if err != nil {
		return "", err
	}
	fileBinds, err := splitSbxMounts(spec)
	if err != nil {
		return "", err
	}
	// sciontool init realigns the agent user to SCION_HOST_UID/GID. sbx
	// shows a mounted file as owned by whichever uid reads it, so there is
	// nothing to align with, and sbx exec -u keeps the image's ids: the
	// runtime passes those ids at init (sbxInitCommand) instead.
	spec.Env = withoutSbxEnv(spec.Env, "SCION_HOST_UID", "SCION_HOST_GID")
	containerHome := util.GetHomeDir(cfg.UnixUsername)
	homeSrc := sbxMountSource(spec.Mounts, containerHome)
	if homeSrc == "" {
		return "", sbxUnsupported("an agent without a home directory")
	}
	if err := prepareSbxHome(homeSrc); err != nil {
		return "", err
	}
	createArgs, procEnv, err := sbxCreateArgs(cfg, spec, filepath.Join(homeSrc, filepath.FromSlash(sbxPrimaryRel)))
	if err != nil {
		return "", err
	}
	WriteRuntimeDebugFile(cfg, r.Command, createArgs)

	workdir := spec.Workdir
	if workdir == "" {
		workdir = containerHome
	}
	runID := cfg.Labels[api.LabelRunID]
	rec := &sbxRecord{
		RunID:     runID,
		Labels:    spec.Labels,
		Image:     spec.Image,
		Workdir:   workdir,
		Workspace: sbxWorkspaceSource(spec.Mounts, workdir),
		InitLog:   filepath.Join(homeSrc, filepath.FromSlash(sbxInitLogRel)),
		CreatedAt: time.Now().UTC(),
	}

	hooks := cfg.launchHooks()
	if err := hooks.checkpoint(ctx, CheckpointStepLaunching); err != nil {
		return "", err
	}
	// A sandbox that already has the name is another run's or the user's:
	// neither its record nor the sandbox is touched.
	defer lockSbxName(spec.Name)()
	existing, err := r.listSandboxes(ctx)
	if err != nil {
		return "", err
	}
	for _, e := range existing {
		if e.Name == spec.Name {
			return "", fmt.Errorf("sandbox %s already exists: %w", spec.Name, ErrRunConflict)
		}
	}
	// The record goes first, so a sandbox the broker created is never
	// unrecorded; a failed start removes both.
	if err := records.put(spec.Name, rec); err != nil {
		return "", err
	}
	hooks.progress(api.LaunchStepContainerCreate)
	if out, err := r.runSbx(ctx, procEnv, createArgs...); err != nil {
		if ctx.Err() == nil && sbxExistsOutput(out) {
			// Created by someone else since the check above.
			if rerr := records.remove(spec.Name, runID); rerr != nil {
				runtimeLog().Warn("docker-sandbox: removing the record of a refused start failed", "sandbox", spec.Name, "error", rerr)
			}
			return "", fmt.Errorf("sandbox %s already exists: %w", spec.Name, ErrRunConflict)
		}
		r.cleanupFailedStart(spec.Name, runID)
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", classifySbxError("sbx create", out, err)
	}
	hooks.created(api.ResourceHandle{Kind: api.ResourceKindContainer, Name: spec.Name, UID: spec.Name})

	if err := r.startSandbox(ctx, cfg, spec, fileBinds, containerHome); err != nil {
		r.cleanupFailedStart(spec.Name, runID)
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", err
	}
	return spec.Name, nil
}

// prepareSbxHome readies the files the runtime keeps in the agent home:
// sciontool init's output and exit status, removed so that root in the
// sandbox opens new files rather than whatever the agent left there (a link
// included), and an empty primary directory. The agent is not running yet,
// and agenthome refuses a linked directory on the way.
func prepareSbxHome(homeSrc string) error {
	home, err := agenthome.Open(homeSrc)
	if err != nil {
		return fmt.Errorf("docker-sandbox: open agent home: %w", err)
	}
	defer func() { _ = home.Close() }()
	if err := home.MkdirAll(".scion", 0o755); err != nil {
		return fmt.Errorf("docker-sandbox: prepare agent home: %w", err)
	}
	for _, rel := range []string{sbxInitLogRel, sbxInitExitRel} {
		if err := home.RemoveAll(rel); err != nil {
			return fmt.Errorf("docker-sandbox: prepare agent home: %w", err)
		}
	}
	if err := home.RemoveAll(sbxPrimaryRel); err != nil {
		return fmt.Errorf("docker-sandbox: prepare agent home: %w", err)
	}
	if err := home.MkdirAll(sbxPrimaryRel, 0o755); err != nil {
		return fmt.Errorf("docker-sandbox: prepare agent home: %w", err)
	}
	return nil
}

// startSandbox opens the Hub port, detaches and starts the sandbox,
// prepares it and starts sciontool init in it.
func (r *DockerSandboxRuntime) startSandbox(ctx context.Context, cfg RunConfig, spec *sbxSpec, fileBinds []sbxFileBind, containerHome string) error {
	// Only the operator-derived endpoint opens a port: the agent env's Hub
	// endpoint is the creator's to set.
	if hostPort := sbxHubHostPort(cfg.TrustedHubEndpoint); hostPort != "" {
		if out, err := r.runSbx(ctx, nil, "policy", "allow", "network", "--sandbox", spec.Name, hostPort); err != nil {
			return classifySbxError("sbx policy allow network", out, err)
		}
	}
	hooks := cfg.launchHooks()
	hooks.progress(api.LaunchStepContainerStart)
	if out, err := r.runSbx(ctx, nil, "run", "-d", "--name", spec.Name); err != nil {
		return classifySbxError("sbx run", out, err)
	}
	uid, gid, err := r.prepareSandbox(ctx, spec.Name, cfg.UnixUsername, spec.Masks, fileBinds)
	if err != nil {
		return err
	}
	hooks.progress(api.LaunchStepStartupGate)
	initCmd := sbxInitCommand(spec.Command, path.Join(containerHome, sbxInitLogRel), path.Join(containerHome, sbxInitExitRel), uid, gid)
	args := []string{"exec", "-u", "root"}
	if spec.Workdir != "" {
		args = append(args, "-w", spec.Workdir)
	}
	args = append(args, spec.Name, "/bin/sh", "-c", initCmd)
	if out, err := r.runSbx(ctx, nil, args...); err != nil {
		return classifySbxError("sbx exec (start sciontool init)", out, err)
	}
	return nil
}

// sbxInitCommand returns the shell line that starts sciontool init in the
// background with command as its child, as the image ENTRYPOINT
// (sciontool init --) would in a container, with no_new_privs and
// sbxAgentBoundingSet. init's output goes to logPath and its exit status to
// exitPath, both opened before the agent starts (the agent can replace
// either path with a link later, and the shell writing them is root); then
// PID 1 is sent SIGTERM, which stops the sandbox, so the sandbox stops when
// the agent does, as a container does when its PID 1 exits.
func sbxInitCommand(command, logPath, exitPath string, uid, gid int) string {
	inner := "exec 3>" + shellQuote(exitPath) + "; " +
		"SCION_HOST_UID=" + strconv.Itoa(uid) + " SCION_HOST_GID=" + strconv.Itoa(gid) + " " +
		"setpriv --no-new-privs --bounding-set " + sbxAgentBoundingSet + " -- " +
		"/usr/bin/env PATH=\"$agent_path\" sciontool init -- sh -c " + shellQuote(command) +
		" >>" + shellQuote(logPath) + " 2>&1 </dev/null 3>&-; echo $? >&3; kill -TERM 1"
	// The agent env's PATH is kept aside until root's part is done.
	return "agent_path=$PATH; export agent_path; PATH=" + sbxRootPath +
		"; nohup /bin/sh -c " + shellQuote(inner) + " >/dev/null 2>&1 </dev/null &"
}

// sbxCreateArgs builds the `sbx create` arguments for spec, with primary as
// the sandbox's primary path, and the environment of the sbx process. A
// secret is passed as a bare -e KEY whose value sbx copies from its own
// environment, so it is never on a command line; every other entry, and any
// name the host reads itself, is passed as KEY=VALUE, so agent env never
// changes how sbx runs on the host.
func sbxCreateArgs(cfg RunConfig, spec *sbxSpec, primary string) ([]string, []string, error) {
	args := []string{"create", "--name", spec.Name, "-t", spec.Image, "--pull", "missing", "--no-progress"}
	cpus, mem, err := sbxResourceArgs(cfg.Resources)
	if err != nil {
		return nil, nil, err
	}
	args = append(args, cpus...)
	args = append(args, mem...)

	// Later entries win, as with docker run -e.
	values := map[string]string{}
	bare := map[string]bool{}
	var order []string
	for _, e := range spec.Env {
		k, v, hasVal := strings.Cut(e, "=")
		if _, seen := values[k]; !seen && !bare[k] {
			order = append(order, k)
		}
		if hasVal {
			values[k] = v
			delete(bare, k)
			continue
		}
		// A bare entry copies the broker's own value (buildCommonRunArgs
		// never emits one for a name refused for agents).
		if hv, ok := os.LookupEnv(k); ok {
			values[k] = hv
			delete(bare, k)
		} else {
			delete(values, k)
			bare[k] = true
		}
	}
	procEnv := sbxBaseEnv()
	secret := sbxSecretEnvNames(cfg, order)
	for _, k := range order {
		v, ok := values[k]
		if !ok {
			continue
		}
		if !sbxEnvNamePattern.MatchString(k) {
			return nil, nil, sbxUnsupported("an env name that is not a valid identifier (%q)", k)
		}
		if sbxLoaderEnvName(k) {
			return nil, nil, sbxUnsupported("the env variable %s, which would load code into the sandbox's root processes", k)
		}
		if !secret[k] || sbxHostOwnEnvName(k) {
			args = append(args, "-e", k+"="+v)
			continue
		}
		args = append(args, "-e", k)
		procEnv = append(procEnv, k+"="+v)
	}

	// sbx mounts the first path, the primary one, read-write at its own host
	// path; it cannot be read-only or mounted elsewhere.
	args = append(args, "shell", primary)
	for _, m := range spec.Mounts {
		args = append(args, m.arg())
	}
	return args, procEnv, nil
}

// withoutSbxEnv returns env without the entries named names.
func withoutSbxEnv(env []string, names ...string) []string {
	out := env[:0:0]
	for _, e := range env {
		k, _, _ := strings.Cut(e, "=")
		drop := false
		for _, n := range names {
			drop = drop || k == n
		}
		if !drop {
			out = append(out, e)
		}
	}
	return out
}

// sbxBaseEnv is the part of the broker's environment the sbx CLI runs with:
// the names it needs itself.
func sbxBaseEnv() []string {
	var env []string
	for k := range sbxHostEnvKeys {
		if v, ok := os.LookupEnv(k); ok {
			env = append(env, k+"="+v)
		}
	}
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "XDG_") || strings.HasPrefix(kv, "SBX_") || strings.HasPrefix(kv, "DOCKER_") {
			env = append(env, kv)
		}
	}
	return env
}

// sbxResourceArgs returns the --cpus and --memory arguments for resources
// (limits, else requests). sbx takes whole CPUs, so a fractional CPU count
// is rounded up.
func sbxResourceArgs(resources *api.ResourceSpec) (cpus, mem []string, err error) {
	if resources == nil {
		return nil, nil, nil
	}
	if c := firstNonEmpty(resources.Limits.CPU, resources.Requests.CPU); c != "" {
		cores, perr := util.ParseCPU(c)
		if perr != nil {
			return nil, nil, fmt.Errorf("invalid cpu resource %q: %w", c, perr)
		}
		n := int(cores)
		if float64(n) < cores {
			n++
		}
		if n < 1 {
			n = 1
		}
		cpus = []string{"--cpus", strconv.Itoa(n)}
	}
	if m := firstNonEmpty(resources.Limits.Memory, resources.Requests.Memory); m != "" {
		bytes, perr := util.ParseMemory(m)
		if perr != nil {
			return nil, nil, fmt.Errorf("invalid memory resource %q: %w", m, perr)
		}
		mib := bytes / (1 << 20)
		if mib < 512 {
			// sbx's minimum.
			mib = 512
		}
		mem = []string{"--memory", strconv.FormatInt(mib, 10) + "m"}
	}
	return cpus, mem, nil
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// sbxMountSource returns the source of the mount at target, or "".
func sbxMountSource(mounts []sbxMount, target string) string {
	for _, m := range mounts {
		if m.Target == target {
			return m.Source
		}
	}
	return ""
}

// sbxWorkspaceSource returns the host source of the agent's workspace: the
// mount at workdir, else the one at /workspace.
func sbxWorkspaceSource(mounts []sbxMount, workdir string) string {
	if src := sbxMountSource(mounts, workdir); src != "" {
		return src
	}
	return sbxMountSource(mounts, "/workspace")
}

// sbxHubHostPort returns the host loopback port of the Hub endpoint, as an
// sbx network rule resource (localhost:PORT), or "" when endpoint is empty or
// not on the host. Inside a sandbox the host is host.docker.internal, which
// sbx routes to the host's loopback interface through its proxy; the proxy
// refuses it until a rule allows the port.
func sbxHubHostPort(endpoint string) string {
	u, err := url.Parse(endpoint)
	if err != nil || !strings.EqualFold(u.Hostname(), "host.docker.internal") {
		return ""
	}
	port := u.Port()
	if port == "" {
		switch strings.ToLower(u.Scheme) {
		case "https", "wss":
			port = "443"
		default:
			port = "80"
		}
	}
	return "localhost:" + port
}

// cleanupFailedStart removes what a failed start may have left: the sandbox
// and its record.
func (r *DockerSandboxRuntime) cleanupFailedStart(name, runID string) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if out, err := r.runSbx(ctx, nil, "rm", "-f", name); err != nil && !sbxNotFoundOutput(out) {
		runtimeLog().Warn("docker-sandbox: removing the sandbox of a failed start failed", "sandbox", name, "error", err, "output", strings.TrimSpace(out))
		return
	}
	if r.records != nil {
		if err := r.records.remove(name, runID); err != nil {
			runtimeLog().Warn("docker-sandbox: removing the record of a failed start failed", "sandbox", name, "error", err)
		}
	}
}

// runSbx runs the sbx CLI with args and returns its combined output. env,
// when not nil, is the whole environment of the sbx process; nil inherits
// the broker's. --no-input makes every command that would prompt fail
// instead.
func (r *DockerSandboxRuntime) runSbx(ctx context.Context, env []string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, r.Command, append([]string{"--no-input"}, args...)...)
	if env != nil {
		cmd.Env = env
	}
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// runSbxStdin runs the sbx CLI with args and stdin, in the broker's
// environment, and returns its combined output.
func (r *DockerSandboxRuntime) runSbxStdin(ctx context.Context, stdin io.Reader, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, r.Command, append([]string{"--no-input"}, args...)...)
	cmd.Stdin = stdin
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// sbxNoNewPrivs prefixes a command the runtime runs in the sandbox as the
// agent user, so that nothing it starts can gain privileges either.
var sbxNoNewPrivs = []string{"setpriv", "--no-new-privs", "--"}

// classifySbxError wraps a failed sbx call. A missing sbx CLI, and an sbx
// that is not signed in, are runtime_unavailable; the rest are returned as
// is, with sbx's output.
func classifySbxError(what, out string, err error) error {
	wrapped := fmt.Errorf("%s failed: %w (output: %s)", what, err, strings.TrimSpace(out))
	if isRuntimeBinaryNotFound(err) || strings.Contains(out, "not signed in") || strings.Contains(out, "sbx login") {
		return newLaunchFailure(api.LaunchCodeRuntimeUnavailable, api.LaunchStepLaunching, "", wrapped)
	}
	if strings.Contains(strings.ToLower(out), "pull") && (strings.Contains(out, "not found") || strings.Contains(out, "denied") || strings.Contains(out, "unauthorized")) {
		return newLaunchFailure(api.LaunchCodeImagePullFailed, api.LaunchStepImagePull, "", wrapped)
	}
	return wrapped
}

// sbxNotFoundOutput reports whether sbx output says the sandbox does not
// exist.
func sbxNotFoundOutput(out string) bool {
	lower := strings.ToLower(out)
	return strings.Contains(lower, "not found") || strings.Contains(lower, "no such sandbox") || strings.Contains(lower, "does not exist")
}

// sbxExistsOutput reports whether sbx output says the name is taken.
func sbxExistsOutput(out string) bool {
	return strings.Contains(strings.ToLower(out), "already exists")
}

// sbxListEntry is one sandbox in `sbx ls --json`.
type sbxListEntry struct {
	Name     string `json:"name"`
	ID       string `json:"id"`
	Status   string `json:"status"`
	Detached bool   `json:"detached"`
}

// listSandboxes runs `sbx ls --json`, collapsing concurrent calls.
func (r *DockerSandboxRuntime) listSandboxes(ctx context.Context) ([]sbxListEntry, error) {
	ch := r.listGroup.DoChan("ls", func() (any, error) {
		gctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), sbxListGroupTimeout)
		defer cancel()
		cmd := exec.CommandContext(gctx, r.Command, "--no-input", "ls", "--json")
		out, err := cmd.Output()
		if err != nil {
			var stderr string
			var ee *exec.ExitError
			if errors.As(err, &ee) {
				stderr = string(ee.Stderr)
			}
			return nil, classifySbxError("sbx ls", stderr, err)
		}
		var entries []sbxListEntry
		if trimmed := strings.TrimSpace(string(out)); trimmed != "" && trimmed != "null" {
			if err := json.Unmarshal([]byte(trimmed), &entries); err != nil {
				return nil, fmt.Errorf("sbx ls: parse output: %w", err)
			}
		}
		return entries, nil
	})
	select {
	case res := <-ch:
		if res.Err != nil {
			return nil, res.Err
		}
		return res.Val.([]sbxListEntry), nil
	case <-ctx.Done():
		return nil, fmt.Errorf("sbx ls: %w", ctx.Err())
	}
}

// List reports the sandboxes this runtime created (those it has a record
// of) with their recorded labels.
func (r *DockerSandboxRuntime) List(ctx context.Context, labelFilter map[string]string) ([]api.AgentInfo, error) {
	records, err := r.store()
	if err != nil {
		return nil, err
	}
	recs, err := records.all()
	if err != nil {
		return nil, err
	}
	if len(recs) == 0 {
		return nil, nil
	}
	entries, err := r.listSandboxes(ctx)
	if err != nil {
		return nil, err
	}
	var agents []api.AgentInfo
	for _, e := range entries {
		rec, ok := recs[e.Name]
		if !ok {
			continue
		}
		labels := make(map[string]string, len(rec.Labels))
		for k, v := range rec.Labels {
			labels[k] = v
		}
		if !LabelsMatchFilter(labels, labelFilter) {
			continue
		}
		name := labels["scion.name"]
		if name == "" {
			name = e.Name
		}
		phase := phaseFromContainerStatus(e.Status)
		info := api.AgentInfo{
			ID:              labels[api.LabelAgentID],
			ContainerID:     e.Name,
			RunID:           labels[api.LabelRunID],
			Name:            name,
			ContainerStatus: e.Status,
			Phase:           phase,
			Image:           rec.Image,
			Labels:          labels,
			Annotations:     labels,
			Template:        labels["scion.template"],
			HarnessConfig:   labels["scion.harness_config"],
			HarnessAuth:     labels["scion.harness_auth"],
			Project:         projectkeys.ProjectNameFromLabels(labels),
			ProjectID:       projectkeys.ProjectIDFromLabels(labels),
			ProjectPath:     projectkeys.ProjectPathFromLabels(labels),
			Runtime:         dockerSandboxRuntimeName,
		}
		if phase == string(state.PhaseStopped) {
			if code, ok := readSbxExitCode(rec); ok {
				info.ExitCode = &code
				if code != 0 {
					info.ExitReason = string(state.ExitReasonCrashed)
				}
			}
		}
		agents = append(agents, info)
	}
	return agents, nil
}

// sbxAgentHomeDir returns the host agent home a record's init log path
// (Run's InitLog) lives in. ok is false when the path does not end in
// sbxInitLogRel.
func sbxAgentHomeDir(initLog string) (string, bool) {
	home, ok := strings.CutSuffix(initLog, string(filepath.Separator)+filepath.FromSlash(sbxInitLogRel))
	return home, ok && home != ""
}

// readSbxExitCode reads sciontool init's exit status from the agent home.
func readSbxExitCode(rec *sbxRecord) (int, bool) {
	homeDir, ok := sbxAgentHomeDir(rec.InitLog)
	if !ok {
		return 0, false
	}
	home, err := agenthome.Open(homeDir)
	if err != nil {
		return 0, false
	}
	defer func() { _ = home.Close() }()
	data, err := home.ReadFile(sbxInitExitRel, 64)
	if err != nil {
		return 0, false
	}
	code, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		return 0, false
	}
	return code, true
}

// lookup returns the sandbox named id and its record, or
// ErrContainerNotFound.
func (r *DockerSandboxRuntime) lookup(ctx context.Context, id string) (*sbxListEntry, *sbxRecord, error) {
	records, err := r.store()
	if err != nil {
		return nil, nil, err
	}
	rec, err := records.get(id)
	if err != nil {
		return nil, nil, err
	}
	if rec == nil {
		return nil, nil, fmt.Errorf("sandbox %s: %w", id, ErrContainerNotFound)
	}
	entries, err := r.listSandboxes(ctx)
	if err != nil {
		return nil, nil, err
	}
	for i := range entries {
		if entries[i].Name == id {
			return &entries[i], rec, nil
		}
	}
	return nil, rec, fmt.Errorf("sandbox %s: %w", id, ErrContainerNotFound)
}

// Stop stops the sandbox ref.ID. Stopping sends SIGTERM to every process in
// it, so sciontool init shuts the agent down. sbx stop takes no timeout;
// ref.StopTimeout is ignored.
func (r *DockerSandboxRuntime) Stop(ctx context.Context, ref RunRef) error {
	rec, err := r.ownRecord(ref)
	if err != nil {
		return err
	}
	if rec == nil {
		return fmt.Errorf("sandbox %s: %w", ref.ID, ErrContainerNotFound)
	}
	out, err := r.runSbx(ctx, nil, "stop", ref.ID)
	if err != nil {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(out))
	}
	return nil
}

// Delete removes the sandbox ref.ID and its record. A sandbox with no record
// is not Scion's, or is already gone: nothing is done.
func (r *DockerSandboxRuntime) Delete(ctx context.Context, ref RunRef) error {
	rec, err := r.ownRecord(ref)
	if err != nil || rec == nil {
		return err
	}
	out, err := r.runSbx(ctx, nil, "rm", "-f", ref.ID)
	if err != nil && !sbxNotFoundOutput(out) {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(out))
	}
	records, err := r.store()
	if err != nil {
		return err
	}
	return records.remove(ref.ID, ref.RunID)
}

// ownRecord returns the record of the sandbox ref.ID, or nil when Scion has
// none (or ref.ID is no sandbox name). It returns ErrRunMismatch when ref
// names a run and the record belongs to another one.
func (r *DockerSandboxRuntime) ownRecord(ref RunRef) (*sbxRecord, error) {
	if !validSbxName(ref.ID) {
		return nil, nil
	}
	records, err := r.store()
	if err != nil {
		return nil, err
	}
	rec, err := records.get(ref.ID)
	if err != nil {
		return nil, err
	}
	if rec != nil && ref.RunID != "" && rec.RunID != "" && rec.RunID != ref.RunID {
		return nil, fmt.Errorf("sandbox %s: %w", ref.ID, ErrRunMismatch)
	}
	return rec, nil
}

// GetLogs returns sciontool init's output, read from the agent home.
func (r *DockerSandboxRuntime) GetLogs(ctx context.Context, id string) (string, error) {
	records, err := r.store()
	if err != nil {
		return "", err
	}
	rec, err := records.get(id)
	if err != nil {
		return "", err
	}
	if rec == nil {
		return "", fmt.Errorf("sandbox %s: %w", id, ErrContainerNotFound)
	}
	homeDir, ok := sbxAgentHomeDir(rec.InitLog)
	if !ok {
		return "", fmt.Errorf("sandbox %s: %w", id, ErrContainerNotFound)
	}
	home, err := agenthome.Open(homeDir)
	if err != nil {
		return "", fmt.Errorf("docker-sandbox: open agent home: %w", err)
	}
	defer func() { _ = home.Close() }()
	data, err := home.ReadFile(sbxInitLogRel, sbxLogReadMax)
	if err != nil {
		return "", fmt.Errorf("docker-sandbox: read sciontool log: %w", err)
	}
	return string(data), nil
}

// requireRunning returns an error unless the sandbox id exists and is
// running. sbx exec starts a stopped sandbox, which must never happen
// behind the agent's back: a container runtime's exec fails instead.
func (r *DockerSandboxRuntime) requireRunning(ctx context.Context, id string) error {
	e, _, err := r.lookup(ctx, id)
	if err != nil {
		return err
	}
	if phaseFromContainerStatus(e.Status) != string(state.PhaseRunning) {
		return fmt.Errorf("sandbox %s (status: %s): %w", id, e.Status, ErrSandboxNotRunning)
	}
	return nil
}

// Attach attaches the terminal to the agent's tmux session.
func (r *DockerSandboxRuntime) Attach(ctx context.Context, id string) error {
	if err := r.requireRunning(ctx, id); err != nil {
		return err
	}
	args := append([]string{"exec", "-it", "-u", "scion", id}, sbxNoNewPrivs...)
	return runInteractiveCommand(r.Command, append(args, "tmux", "attach", "-t", "scion")...)
}

// ImageExists reports whether image is in sbx's own image store (sbx does
// not use the host Docker image store). The check is not available from
// the CLI in a stable form, so it reports false and lets sbx create pull
// the image when missing (--pull missing).
func (r *DockerSandboxRuntime) ImageExists(ctx context.Context, image string) (bool, error) {
	return false, nil
}

// ImageID is not available: sbx keeps its own image store.
func (r *DockerSandboxRuntime) ImageID(ctx context.Context, image string) (string, error) {
	return "", fmt.Errorf("docker-sandbox: image IDs are not available: %w", errors.ErrUnsupported)
}

// RemoveImage removes image from sbx's image store.
func (r *DockerSandboxRuntime) RemoveImage(ctx context.Context, image string) error {
	if image == "" || strings.HasPrefix(image, "-") {
		return fmt.Errorf("docker-sandbox: invalid image name %q", image)
	}
	out, err := r.runSbx(ctx, nil, "template", "rm", image)
	if err != nil {
		return fmt.Errorf("sbx template rm: %w: %s", err, strings.TrimSpace(out))
	}
	return nil
}

// PullImage does nothing: sbx has no pull command, and sbx create pulls
// the image when it is missing.
func (r *DockerSandboxRuntime) PullImage(ctx context.Context, image string) error {
	return nil
}

// Exec runs cmd in the running sandbox id as the scion user.
func (r *DockerSandboxRuntime) Exec(ctx context.Context, id string, cmd []string) (string, error) {
	if err := r.requireRunning(ctx, id); err != nil {
		return "", err
	}
	args := append(append([]string{"exec", "-u", "scion", id}, sbxNoNewPrivs...), cmd...)
	return r.runSbx(ctx, nil, args...)
}

// ExecWithStdin runs cmd in the running sandbox id as the scion user, with
// stdin piped from the reader (never on the command line).
func (r *DockerSandboxRuntime) ExecWithStdin(ctx context.Context, id string, cmd []string, stdin io.Reader) (string, error) {
	if err := r.requireRunning(ctx, id); err != nil {
		return "", err
	}
	args := append(append([]string{"exec", "-i", "-u", "scion", id}, sbxNoNewPrivs...), cmd...)
	return r.runSbxStdin(ctx, stdin, args...)
}

// GetWorkspacePath returns the host path of the agent's workspace.
func (r *DockerSandboxRuntime) GetWorkspacePath(ctx context.Context, id string) (string, error) {
	records, err := r.store()
	if err != nil {
		return "", err
	}
	rec, err := records.get(id)
	if err != nil {
		return "", err
	}
	if rec == nil || rec.Workspace == "" {
		return "", fmt.Errorf("no workspace mount found for sandbox %s", id)
	}
	return rec.Workspace, nil
}
