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
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/projectkeys"
	"golang.org/x/sync/singleflight"
)

// defaultAgentPidsLimit caps the processes and threads one agent container
// may hold (docker run --pids-limit). Without it a container inherits the
// host's limit (about 200k), so a runaway agent can exhaust the host: one
// spawning keyring daemons reached 44k threads (#210). Busy agents use a
// few hundred.
const defaultAgentPidsLimit = 4096

type DockerRuntime struct {
	Command string
	Host    string
	// Hardened enables opt-in hardened Docker mode: runs agent containers with
	// --security-opt no-new-privileges, --cap-drop ALL plus only the minimal
	// capabilities sciontool init needs before dropping privileges, and
	// SCION_HARDENED=1 so init removes /etc/sudoers.d grants and strips sudo's
	// setuid bit. Default false.
	Hardened bool

	// listGroup collapses concurrent List calls into a single `docker ps`
	// exec. Every caller (PTY lookup, message delivery, heartbeat) issues
	// the exact same command regardless of labelFilter — filtering happens
	// afterward in Go — so there is never a reason to run it twice at once.
	// Its zero value is ready to use.
	listGroup singleflight.Group

	// gitSSHDirs tracks host tmpfs staging directories by container ID/name so
	// Stop and Delete remove them promptly.
	gitSSHDirs hostGitSSHTracker

	// envSecretsDirs tracks host staging directories for environment-type
	// secrets by container ID/name so Stop and Delete remove them promptly.
	envSecretsDirs hostEnvSecretsTracker
}

func NewDockerRuntime() *DockerRuntime {
	return &DockerRuntime{
		Command: "docker",
	}
}

func (r *DockerRuntime) Name() string {
	return "docker"
}

// HomeReadableByBroker implements BrokerReadableHomeRuntime: Docker bind-mounts
// the broker-local agent home into the container.
func (r *DockerRuntime) HomeReadableByBroker() bool {
	return true
}

var _ BrokerReadableHomeRuntime = (*DockerRuntime)(nil)

func (r *DockerRuntime) ExecUser() string {
	return "scion"
}

func (r *DockerRuntime) Run(ctx context.Context, config RunConfig) (string, error) {
	if err := checkImageVolumeLaunch(config.Volumes, r.Name()); err != nil {
		return "", err
	}
	if err := checkFirewallWithoutMetadataInterception(config); err != nil {
		return "", err
	}
	if err := prepareContainerSecretEnv(&config); err != nil {
		return "", err
	}
	config.RuntimeName = r.Name()
	if r.Hardened {
		config.Hardened = true
	}

	var hostGitSSHDir string
	if hasGitSSH(config.GitSSH) {
		var err error
		hostGitSSHDir, err = stageHostGitSSHDir(r.Name(), config.GitSSH)
		if err != nil {
			return "", err
		}
		config.gitSSHHostStagingDir = hostGitSSHDir
		defer func() {
			if hostGitSSHDir != "" {
				_ = os.RemoveAll(hostGitSSHDir)
			}
		}()
	}

	var hostEnvSecretsDir string
	if stagedEnv := collectStagedEnvSecrets(config); len(stagedEnv) > 0 {
		var err error
		hostEnvSecretsDir, err = stageHostEnvSecretsDir(r.Name(), stagedEnv)
		if err != nil {
			return "", err
		}
		config.envSecretsHostStagingDir = hostEnvSecretsDir
		defer func() {
			if hostEnvSecretsDir != "" {
				_ = os.RemoveAll(hostEnvSecretsDir)
			}
		}()
	}

	args, err := buildCommonRunArgs(config)
	if err != nil {
		return "", err
	}

	// sciontool already handles PID 1 responsibilities (zombie reaping, signal forwarding),
	// so we don't use --init to avoid competing init processes.
	newArgs := []string{"run", "-t"}

	// Apply resource constraints from config.
	//
	// TODO(cgroup-limits): rootless Podman on cgroup v1 cannot set resource
	// limits at all — passing --cpus (or --memory) makes the container fail to
	// start, and the error is returned from here, so the agent start fails hard
	// rather than degrading to an unlimited container. Docker itself is not
	// affected; the exposure is in the sibling adapter in podman.go, which has
	// an identical block and carries the same TODO.
	//
	// This matters now that config.BuiltinDefaultResources() supplies a default
	// limits.cpu of "2" for every agent, so --cpus is emitted on hosts that
	// previously never saw it. The planned fix is to probe the host once and
	// skip the resource flags with a warning when limits are unsupported;
	// podman.go already detects rootless mode (detectRootlessMode), so only the
	// cgroup-version half of the probe is missing. That probe is deliberately
	// not implemented here. Until it lands, affected deployments must opt out
	// via `runtime.enforce_resource_defaults: false`.
	newArgs, err = appendContainerResourceArgs(newArgs, config.Resources)
	if err != nil {
		return "", err
	}
	newArgs = appendContainerGoRuntimeEnvArgs(newArgs, config.Resources, args)
	newArgs = append(newArgs, "--pids-limit", strconv.Itoa(defaultAgentPidsLimit))

	newArgs = appendSharedDirGroupArgs(newArgs, config, "docker", true)

	newArgs = append(newArgs, args[1:]...)

	WriteRuntimeDebugFile(config, r.Command, newArgs)

	// Async-launch gate immediately before the container create (design
	// t1-async-create-v11.md §3.8.3); a no-op on the synchronous path.
	hooks := config.launchHooks()
	if err := hooks.checkpoint(ctx, CheckpointStepLaunching); err != nil {
		return "", err
	}
	if config.MetadataInterception {
		checkImageNetnsSetupSupport(ctx, r.Command, config.Image)
	}
	out, err := runSimpleCommand(ctx, r.Command, newArgs...)
	if err != nil {
		if ctx.Err() != nil {
			// The caller gave up while the daemon may still have been
			// creating/starting the container. Clean up any partial result
			// instead of leaking it. See ptone/scion#1886.
			rollbackCancelledCreate(r.Command, config.Name, config.Labels[api.LabelRunID])
			return "", ctx.Err()
		}
		runErr := fmt.Errorf("container run failed: %w (output: %s)", err, out)
		if code, step := classifyDockerRunError(out, err); code != "" {
			if step == api.LaunchStepImagePull {
				hooks.progress(api.LaunchStepImagePull)
			}
			return "", newLaunchFailure(code, step, "", runErr)
		}
		return "", runErr
	}

	// Run returns the whole trimmed output, as before; only the launch
	// handle is restricted to a well-formed container ID line.
	id := strings.TrimSpace(out)
	if config.MetadataInterception {
		if err := runNetnsSetup(ctx, r.Command, id, config); err != nil {
			removeNetnsSetupContainers(ctx, r.Command, id)
			if rmErr := removeCreatedContainer(r.Command, id); rmErr != nil {
				return "", fmt.Errorf("metadata network setup failed: %w (container cleanup also failed: %v)", err, rmErr)
			}
			return "", fmt.Errorf("metadata network setup failed: %w", err)
		}
	}
	if hostGitSSHDir != "" {
		r.gitSSHDirs.Track(id, config.Name, hostGitSSHDir)
		hostGitSSHDir = ""
	}
	if hostEnvSecretsDir != "" {
		r.envSecretsDirs.Track(id, config.Name, hostEnvSecretsDir)
		hostEnvSecretsDir = ""
	}
	reportContainerCreated(hooks, config.Name, out)
	return id, nil
}

// defaultContainerStopTimeout is how long docker and podman stop wait after
// SIGTERM before they kill the container, when the RunRef sets no
// StopTimeout. The engines default to 10s, the same as sciontool init's
// default grace period, which would kill init before it could end the child,
// report the final status to the Hub (up to 5s) and exit. 30s covers init's
// default 10s grace period and that report when the agent runs no sidecar
// services. It does not cover a grace period raised with SCION_GRACE_PERIOD
// or --grace-period, nor the sidecar shutdown, which init bounds by a second
// grace period.
const defaultContainerStopTimeout = 30 * time.Second

// stopTimeoutArgs returns the stop timeout flag for docker and podman stop:
// -t with whole seconds, rounded up. Both engines accept -t.
func stopTimeoutArgs(ref RunRef) []string {
	d := ref.StopTimeout
	if d <= 0 {
		d = defaultContainerStopTimeout
	}
	// Divide first, then round up: d + time.Second - 1 overflows for a d
	// within a second of the largest Duration.
	secs := int64(d / time.Second)
	if d%time.Second > 0 {
		secs++
	}
	return []string{"-t", strconv.FormatInt(secs, 10)}
}

// Stop stops the container ref.ID. As with Delete, the engine container ID
// is already unique per run, so ref.RunID needs no further check here; run
// targeting is enforced by the caller resolving the ID from List.
func (r *DockerRuntime) Stop(ctx context.Context, ref RunRef) error {
	defer r.gitSSHDirs.CleanupOrInspect(ctx, r.Command, ref.ID)
	defer r.envSecretsDirs.CleanupOrInspect(ctx, r.Command, ref.ID)
	args := append([]string{"stop"}, stopTimeoutArgs(ref)...)
	out, err := runSimpleCommand(ctx, r.Command, append(args, ref.ID)...)
	if err != nil && out != "" {
		// Include runtime's stderr output in the error so callers can match
		// on messages like "not running" or "No such container".
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(out))
	}
	return err
}

// Delete removes the container ref.ID and best-effort removes any leftover
// netns-setup containers labelled for it. The engine container ID is already
// unique per run, so ref.RunID needs no further check here; run targeting is
// enforced by the caller resolving the ID from List.
func (r *DockerRuntime) Delete(ctx context.Context, ref RunRef) error {
	r.gitSSHDirs.CleanupOrInspect(ctx, r.Command, ref.ID)
	r.envSecretsDirs.CleanupOrInspect(ctx, r.Command, ref.ID)
	removeNetnsSetupContainers(ctx, r.Command, ref.ID)
	_, err := runSimpleCommand(ctx, r.Command, "rm", "-f", ref.ID)
	return err
}

type dockerListOutput struct {
	ID          string  `json:"ID"`
	Names       string  `json:"Names"`
	Status      string  `json:"Status"`
	Image       string  `json:"Image"`
	Labels      string  `json:"Labels"`
	RunDeadline *string `json:"RunDeadline,omitempty"`
	ScionAgent  *string `json:"ScionAgent,omitempty"`
	RunID       *string `json:"RunID,omitempty"`
	ScionName   *string `json:"ScionName,omitempty"`
	AgentID     *string `json:"AgentID,omitempty"`
	ProjectID   *string `json:"ProjectID,omitempty"`
}

// dockerListFormat renders exactly the fields in dockerListOutput as JSON.
//
// Do not replace this with "{{json .}}": that template references every
// container field, including .Size, which makes the Docker CLI request
// size=1 from the daemon. Computing sizes walks every container's overlay
// filesystem (snapshotter.Usage) and fails the whole `docker ps` call when a
// file disappears mid-walk, which is routine for agent containers with busy
// /tmp directories. See ptone/scion#1867.
//
// Broker identity and enforcement labels are additionally extracted via
// Docker's `.Label "<key>"` template method, which reads directly from the
// container's label map and is immune to comma-splitting ambiguity in `.Labels`.
const dockerListFormat = `{"ID":{{json .ID}},"Names":{{json .Names}},"Status":{{json .Status}},"Image":{{json .Image}},"Labels":{{json .Labels}},"RunDeadline":{{json (.Label "scion.dev/run-deadline")}},"ScionAgent":{{json (.Label "scion.agent")}},"RunID":{{json (.Label "scion.run_id")}},"ScionName":{{json (.Label "scion.name")}},"AgentID":{{json (.Label "agent_id")}},"ProjectID":{{json (.Label "scion.project_id")}}}`

// Bounded retry/backoff for `docker ps`. Even with the size-free format
// (dockerListFormat, see #1867/#1888) `docker ps` can still fail
// intermittently — a busy daemon, a momentarily locked overlay snapshot,
// etc. These failures are typically transient, and List has ~20 callers
// (PTY attach, message delivery, heartbeat) that previously hard-failed on
// the first error. See #1864.
const (
	dockerListMaxAttempts    = 3
	dockerListInitialBackoff = 150 * time.Millisecond
	dockerListBackoffMult    = 3.0
	// dockerListJitter is the +/- fraction applied to each backoff so that
	// concurrent callers retrying after the same failure don't all land on
	// the daemon at once.
	dockerListJitter = 0.2
	// dockerListGroupTimeout bounds the detached context the singleflight
	// group's shared exec runs under (see List below). It comfortably covers
	// dockerListMaxAttempts worth of retries and backoff plus exec time, so a
	// slow-but-successful `docker ps` isn't cut off before every joined
	// caller would have given up on their own.
	dockerListGroupTimeout = 10 * time.Second
)

func (r *DockerRuntime) List(ctx context.Context, labelFilter map[string]string) ([]api.AgentInfo, error) {
	// Use DoChan rather than Do: Do would run the shared exec under
	// whichever caller's ctx happens to start the call, so that caller
	// cancelling would abort docker ps for every other caller collapsed into
	// it. Instead the shared exec runs on its own detached-but-bounded
	// context, and each caller selects between the shared result and its own
	// ctx.Done().
	resultCh := r.listGroup.DoChan("ps", func() (any, error) {
		groupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), dockerListGroupTimeout)
		defer cancel()
		return r.execListWithRetry(groupCtx)
	})

	var out []byte
	select {
	case res := <-resultCh:
		if res.Err != nil {
			return nil, res.Err
		}
		out = res.Val.([]byte)
	case <-ctx.Done():
		return nil, fmt.Errorf("docker ps failed: %w", ctx.Err())
	}

	var agents []api.AgentInfo
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	for _, line := range lines {
		if line == "" {
			continue
		}
		var d dockerListOutput
		if err := json.Unmarshal([]byte(line), &d); err != nil {
			continue
		}

		labels := parseDockerListLabels(d.Labels)
		d.applyAuthoritativeLabels(labels)

		// Filter by labels if requested
		match := LabelsMatchFilter(labels, labelFilter)

		if match {
			// Prefer the scion.name label (slugified) over Docker container name
			agentName := labels["scion.name"]
			if agentName == "" {
				agentName = d.Names
			}
			info := api.AgentInfo{
				ID:              labels[api.LabelAgentID],
				ContainerID:     d.ID,
				RunID:           labels[api.LabelRunID],
				Name:            agentName,
				ContainerStatus: d.Status,
				Phase:           phaseFromContainerStatus(d.Status),
				Image:           d.Image,
				Labels:          labels,
				Annotations:     labels,
				Template:        labels["scion.template"],
				HarnessConfig:   labels["scion.harness_config"],
				HarnessAuth:     labels["scion.harness_auth"],
				Project:         projectkeys.ProjectNameFromLabels(labels),
				ProjectID:       projectkeys.ProjectIDFromLabels(labels),
				ProjectPath:     projectkeys.ProjectPathFromLabels(labels),
				Runtime:         r.Name(),
			}
			if code, ok := ExitCodeFromContainerStatus(d.Status); ok {
				c := code
				info.ExitCode = &c
				if code != 0 {
					info.ExitReason = string(state.ExitReasonCrashed)
				}
			}
			agents = append(agents, info)
		}
	}

	return agents, nil
}

// execListWithRetry runs `docker ps` for List, retrying transient failures
// with jittered backoff. It gives up immediately once ctx is done (including
// the last attempt reaching the deadline), since a retry cannot outlive its
// caller's context anyway.
func (r *DockerRuntime) execListWithRetry(ctx context.Context) ([]byte, error) {
	args := []string{"ps", "-a", "--no-trunc", "--format", dockerListFormat}

	var lastErr error
	backoff := dockerListInitialBackoff
	for attempt := 1; attempt <= dockerListMaxAttempts; attempt++ {
		cmd := exec.CommandContext(ctx, r.Command, args...)
		out, err := cmd.CombinedOutput()
		if err == nil {
			return out, nil
		}
		lastErr = fmt.Errorf("docker ps failed: %w", err)

		if attempt == dockerListMaxAttempts || ctx.Err() != nil {
			break
		}

		jitter := 1 + dockerListJitter*(2*rand.Float64()-1)
		sleep := time.Duration(float64(backoff) * jitter)
		runtimeLog().Debug("docker ps failed, retrying", "attempt", attempt, "max_attempts", dockerListMaxAttempts, "backoff", sleep, "error", err)

		timer := time.NewTimer(sleep)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, fmt.Errorf("docker ps failed: %w", ctx.Err())
		case <-timer.C:
		}

		backoff = time.Duration(float64(backoff) * dockerListBackoffMult)
	}

	return nil, lastErr
}

func (r *DockerRuntime) GetLogs(ctx context.Context, id string) (string, error) {
	return runCombinedCommand(ctx, r.Command, "logs", id)
}

func (r *DockerRuntime) Attach(ctx context.Context, id string) error {
	// We need to find the container first to handle names properly
	agents, err := r.List(ctx, nil)
	if err != nil {
		return fmt.Errorf("failed to list containers: %w", err)
	}

	agent, err := findContainerAgent(agents, id)
	if err != nil {
		return err
	}
	if agent == nil {
		return fmt.Errorf("agent '%s' container not found, it may have exited and been removed", id)
	}

	// Check if running
	if agent.Phase != string(state.PhaseRunning) {
		return fmt.Errorf("agent '%s' is not running (status: %s), use 'scion resume %s' to resume it", id, agent.ContainerStatus, id)
	}

	// Ensure tmux uses the latest client's terminal size so the session
	// redraws correctly on attach (handles containers started before the
	// window-size option was added to session creation).
	_, _ = runSimpleCommand(ctx, r.Command, "exec", "--user", "scion",
		agent.ContainerID, "tmux", "set-option", "-g", "window-size", "latest")

	args := append([]string{"exec", "-it"}, ExecDetachKeysArgs(r.Command)...)
	return runInteractiveCommand(r.Command, append(args, "--user", "scion", agent.ContainerID, "tmux", "attach", "-t", "scion")...)
}

// dockerExecDetachKeys is the --detach-keys value used for docker exec of a
// tmux attach. docker cannot turn detach keys off (an empty value means "use
// the default"), so this moves them to a rarely typed sequence. docker holds
// back a lone Ctrl-\ until the next key arrives, and the full sequence ends
// the exec (the tmux session keeps running).
const dockerExecDetachKeys = "ctrl-\\,ctrl-^"

// ExecDetachKeysArgs returns the --detach-keys flag for an interactive
// "<runtime> exec -it ... tmux attach", or nil for runtimes that don't take
// one. By default docker and podman reserve Ctrl-p Ctrl-q for detaching. They
// hold back every Ctrl-p until the next key arrives, and Ctrl-p is a common
// history key in agent CLIs. Detaching from an attach session is tmux's job
// (Ctrl-b d), so podman gets an empty sequence, which disables its detach
// keys, and docker gets dockerExecDetachKeys, a rarely typed sequence (docker
// cannot disable them). Matching is on the binary's
// base name, so other runtimes (and test adapters) get no extra flag.
func ExecDetachKeysArgs(runtimeCmd string) []string {
	switch filepath.Base(runtimeCmd) {
	case "docker":
		return []string{"--detach-keys=" + dockerExecDetachKeys}
	case "podman":
		return []string{"--detach-keys="}
	default:
		return nil
	}
}

func (r *DockerRuntime) ImageExists(ctx context.Context, image string) (bool, error) {
	out, err := runSimpleCommand(ctx, r.Command, "image", "inspect", image)
	if err == nil {
		return true, nil
	}
	// Exit-code errors could mean "image not found" OR a daemon-level failure
	// (e.g. daemon unreachable). Both produce exec.ExitError with a non-zero
	// exit code, so we inspect the command output to distinguish the two.
	// Docker prints "No such image" when the image genuinely does not exist.
	if isExitError(err) {
		if isImageNotFoundOutput(out) {
			return false, nil
		}
		if ctx.Err() == nil && isDockerDaemonConnectError(out) {
			return false, newLaunchFailure(api.LaunchCodeRuntimeUnavailable, api.LaunchStepLaunching, "", err)
		}
		return false, err
	}
	if ctx.Err() == nil && isRuntimeBinaryNotFound(err) {
		return false, newLaunchFailure(api.LaunchCodeRuntimeUnavailable, api.LaunchStepLaunching, "", err)
	}
	return false, err
}

func (r *DockerRuntime) ImageID(ctx context.Context, image string) (string, error) {
	out, err := runSimpleCommand(ctx, r.Command, "image", "inspect", "--format", "{{.ID}}", image)
	if err != nil {
		return "", fmt.Errorf("image inspect failed: %w", err)
	}
	return strings.TrimSpace(out), nil
}

func (r *DockerRuntime) RemoveImage(ctx context.Context, image string) error {
	_, err := runSimpleCommand(ctx, r.Command, "rmi", image)
	return err
}

func (r *DockerRuntime) PullImage(ctx context.Context, image string) error {
	reportLaunchProgress(ctx, api.LaunchStepImagePull)
	out, err := runSimpleCommand(ctx, r.Command, "pull", image)
	if err != nil {
		var pullErr error
		if trimmed := strings.TrimSpace(out); trimmed != "" {
			pullErr = fmt.Errorf("pull %q: %w\n%s", image, err, trimmed)
		} else {
			pullErr = fmt.Errorf("pull %q: %w", image, err)
		}
		if ctx.Err() == nil {
			if code := classifyDockerPullError(image, out, err); code != "" {
				return newLaunchFailure(code, api.LaunchStepImagePull, "", pullErr)
			}
		}
		return pullErr
	}
	return nil
}

func (r *DockerRuntime) Exec(ctx context.Context, id string, cmd []string) (string, error) {
	// Resolve slug/name to actual container ID (container names include the
	// project prefix, e.g. "myproject--agent", so the bare slug won't match).
	if !resolvedContainerID(ctx) {
		if agents, err := r.List(ctx, nil); err == nil {
			resolved, err := resolveContainerID(agents, id)
			if err != nil {
				return "", err
			}
			id = resolved
		}
	}
	args := append([]string{"exec", "--user", "scion", id}, cmd...)
	out, err := runCombinedCommand(ctx, r.Command, args...)
	// A container removed after the lookup above must surface as
	// ErrContainerNotFound, not as the command's exit (ptone/scion#3655).
	return out, dockerExecNotFound.classifyExecErr(ctx, err, out, id, r.List)
}

// ExecWithStdin runs cmd inside the container with stdin piped from the
// given reader. The -i flag is required for `docker exec` to attach stdin;
// without it, data written to stdin never reaches the container even though
// os/exec has a Stdin set on the outer `docker` process. See #1355.
func (r *DockerRuntime) ExecWithStdin(ctx context.Context, id string, cmd []string, stdin io.Reader) (string, error) {
	if !resolvedContainerID(ctx) {
		if agents, err := r.List(ctx, nil); err == nil {
			resolved, err := resolveContainerID(agents, id)
			if err != nil {
				return "", err
			}
			id = resolved
		}
	}
	args := append([]string{"exec", "-i", "--user", "scion", id}, cmd...)
	out, err := runSimpleCommandWithStdin(ctx, stdin, r.Command, args...)
	// A container removed after the lookup above must surface as
	// ErrContainerNotFound, not as the command's exit (ptone/scion#10631).
	return out, dockerExecNotFound.classifyExecErr(ctx, err, out, id, r.List)
}

// GetWorkspacePath returns the host path to the container's /workspace mount.
func (r *DockerRuntime) GetWorkspacePath(ctx context.Context, id string) (string, error) {
	// Use docker inspect to get mount information
	out, err := runSimpleCommand(ctx, r.Command, "inspect", "--format", "{{json .Mounts}}", id)
	if err != nil {
		return "", fmt.Errorf("failed to inspect container: %w", err)
	}

	type mountInfo struct {
		Source      string `json:"Source"`
		Destination string `json:"Destination"`
		Type        string `json:"Type"`
	}

	var mounts []mountInfo
	if err := json.Unmarshal([]byte(out), &mounts); err != nil {
		return "", fmt.Errorf("failed to parse mounts: %w", err)
	}

	// Look for /workspace mount
	for _, m := range mounts {
		if m.Destination == "/workspace" {
			return m.Source, nil
		}
	}

	return "", fmt.Errorf("no /workspace mount found for container %s", id)
}

// applyAuthoritativeLabels overlays the direct `.Label "<key>"` extractions
// from dockerListFormat onto the comma-split label map. When present (non-nil),
// each field reflects Docker's container label map directly and overrides (or
// removes, when empty) any spoofed entry injected via commas inside another
// label's value.
func (d dockerListOutput) applyAuthoritativeLabels(labels map[string]string) {
	applyAuthoritativeDockerLabel(labels, api.LabelRunDeadline, d.RunDeadline)
	applyAuthoritativeDockerLabel(labels, "scion.agent", d.ScionAgent)
	applyAuthoritativeDockerLabel(labels, api.LabelRunID, d.RunID)
	applyAuthoritativeDockerLabel(labels, "scion.name", d.ScionName)
	applyAuthoritativeDockerLabel(labels, "agent_id", d.AgentID)
	applyAuthoritativeDockerLabel(labels, projectkeys.LabelProjectID, d.ProjectID)
}

func applyAuthoritativeDockerLabel(labels map[string]string, key string, val *string) {
	if val == nil {
		return
	}
	if *val == "" {
		delete(labels, key)
		return
	}
	labels[key] = *val
}

// parseDockerListLabels parses Docker's comma-separated `k=v,k=v` label
// string from `docker ps --format {{json .Labels}}`. Because Docker formats
// labels from an unordered map and a comma inside another label's value can
// inject a duplicate `scion.dev/run-deadline` entry, duplicate run-deadline
// keys fail closed: keep the earliest parseable RFC3339 timestamp, and treat
// any unparsable duplicate as immediately expired.
func parseDockerListLabels(raw string) map[string]string {
	labels := make(map[string]string)
	for _, pair := range strings.Split(raw, ",") {
		parts := strings.SplitN(pair, "=", 2)
		if len(parts) != 2 {
			continue
		}
		k, v := parts[0], parts[1]
		if k == api.LabelRunDeadline {
			if prev, exists := labels[k]; exists {
				labels[k] = mergeDockerRunDeadline(prev, v)
				continue
			}
		}
		if k == "scion.agent" {
			if prev, exists := labels[k]; exists && (prev == "true" || v == "true") {
				labels[k] = "true"
				continue
			}
		}
		labels[k] = v
	}
	return labels
}

func mergeDockerRunDeadline(prev, next string) string {
	const expiredSentinel = "1970-01-01T00:00:00Z"
	tPrev, errPrev := time.Parse(time.RFC3339, strings.TrimSpace(prev))
	tNext, errNext := time.Parse(time.RFC3339, strings.TrimSpace(next))
	if errPrev != nil || errNext != nil {
		return expiredSentinel
	}
	if tNext.Before(tPrev) {
		return tNext.UTC().Format(time.RFC3339)
	}
	return tPrev.UTC().Format(time.RFC3339)
}
