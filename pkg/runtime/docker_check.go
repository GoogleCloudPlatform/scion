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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os/exec"
	"slices"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/google/uuid"
)

// LabelDockerCheck identifies a restricted launch, including after a broker
// restart. Its value is unique to one create, even on a duplicate dispatch.
const LabelDockerCheck = "scion.dev/docker-check"

// IncludesDockerCheck checks the scoped list before deduplication. Two
// views of one container can disagree about which labels were returned.
func IncludesDockerCheck(entries []api.AgentInfo) bool {
	return slices.ContainsFunc(entries, func(entry api.AgentInfo) bool {
		return entry.Labels[LabelDockerCheck] != ""
	})
}

const checkTmpfs = "rw,noexec,nosuid,nodev,size=32m,mode=1777"

// RunDockerCheck is deliberately separate from Run. The only input to the
// container is the image's fixed executable. No init script, shell, home,
// workspace, network, credential delivery or user-supplied arguments.
func (r *DockerRuntime) RunDockerCheck(ctx context.Context, cfg RunConfig) (id string, err error) {
	if err := checkFirewallWithoutMetadataInterception(cfg); err != nil {
		return "", err
	}
	if r.Host != "" || daemonLocalityEnv("DOCKER_CONTEXT") != "" || !strings.HasPrefix(cfg.Image, "sha256:") || len(cfg.Image) != 71 || !containerIDPattern.MatchString(cfg.Image[7:]) ||
		cfg.Labels == nil || cfg.Labels[api.LabelRunID] == "" || cfg.Labels[api.LabelAgentID] == "" || !cfg.RunDeadline.After(time.Now()) {
		return "", errors.New("incomplete local Docker check")
	}
	ctx, cancel := context.WithDeadline(ctx, cfg.RunDeadline)
	defer cancel()
	ctx, stop := context.WithTimeout(ctx, 20*time.Second)
	defer stop()
	// Require the same local Docker endpoint used by other broker checks.
	if local, err := dockerDaemonLocal(ctx, r.Command); err != nil || !local {
		return "", errors.New("a Docker check requires a local daemon")
	}
	hooks := cfg.launchHooks()
	if err := hooks.checkpoint(ctx, CheckpointStepLaunching); err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}

	labels := maps.Clone(cfg.Labels)
	labels[LabelDockerCheck] = uuid.NewString()
	labels[api.LabelRunDeadline] = cfg.RunDeadline.UTC().Format(time.RFC3339Nano)
	labels[LabelBindSources], err = encodeBindSourcesLabel([]BindMount{})
	if err != nil {
		return "", err
	}
	args := []string{"create", "--interactive", "--pull=never", "--network=none", "--ipc=private", "--restart=no", "--read-only",
		"--cap-drop=ALL", "--security-opt=no-new-privileges", "--user=1000:1000", "--log-driver=none",
		"--memory=512m", "--memory-swap=512m", "--cpus=0.5", "--pids-limit=48",
		"--tmpfs=/tmp:" + checkTmpfs, "--workdir=/tmp", "--env=HOME=/tmp", "--no-healthcheck",
		"--entrypoint=/check", "--name", cfg.Name}
	for _, key := range slices.Sorted(maps.Keys(labels)) {
		args = append(args, "--label", key+"="+labels[key])
	}
	// Capture the stopped container's immutable ID even on cancellation. Never
	// remove by name. A concurrent dispatch may already own that name.
	createCtx, finish := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	out, createErr := r.checkCommand(createCtx, append(args, cfg.Image)...)
	finish()
	id = strings.TrimSpace(string(out))
	if len(id) != 64 || !containerIDPattern.MatchString(id) {
		// A failed CLI can lose the reply after a successful create.
		cleanup, done := context.WithTimeout(context.Background(), 10*time.Second)
		defer done()
		ids, listErr := r.checkCommand(cleanup, "ps", "--all", "--quiet", "--no-trunc", "--filter", "label="+LabelDockerCheck+"="+labels[LabelDockerCheck])
		id = strings.TrimSpace(string(ids))
		if listErr != nil || id != "" && (len(id) != 64 || !containerIDPattern.MatchString(id)) {
			return "", errors.New("unknown outcome creating the Docker check")
		}
		if id == "" {
			return "", errors.New("failed to create the Docker check")
		}
		createErr = errors.New("missing reply to Docker check creation")
	}
	reportContainerCreated(hooks, cfg.Name, id)
	defer func(handle string) {
		if err == nil {
			return
		}
		cleanup, done := context.WithTimeout(context.Background(), 10*time.Second)
		defer done()
		if _, removeErr := r.checkCommand(cleanup, "rm", "--force", "--volumes", handle); removeErr != nil {
			err = errors.Join(err, errors.New("unconfirmed Docker check removal"))
		}
	}(id)
	if createErr != nil {
		return "", errors.New("failed to create the Docker check")
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if !r.checkMatches(ctx, id, cfg, labels, false) {
		return "", errors.New("refused Docker check before start")
	}
	if err := hooks.checkpoint(ctx, CheckpointStepLaunching); err != nil {
		return "", err
	}
	if _, err := r.checkCommand(ctx, "start", id); err != nil {
		return "", errors.New("failed to start the Docker check")
	}
	if !r.checkMatches(ctx, id, cfg, labels, true) {
		return "", errors.New("failed to verify the running Docker check")
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	return id, nil
}

// Inspect output can include image-supplied data. Bound it and keep it and
// stderr out of errors and debug logs.
type checkOutput struct{ buf bytes.Buffer }

func (b *checkOutput) Write(p []byte) (int, error) {
	if b.buf.Len()+len(p) > 64<<10 {
		return 0, io.ErrShortBuffer
	}
	return b.buf.Write(p)
}

func (r *DockerRuntime) checkCommand(ctx context.Context, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, r.Command, args...)
	var out checkOutput
	cmd.Stdout = &out
	cmd.WaitDelay = 2 * time.Second
	err := cmd.Run()
	return out.buf.Bytes(), err
}

type checkInspection struct {
	ID, Name, Image, Path string
	Args                  []string
	Mounts                []json.RawMessage
	State                 struct {
		Status                            string
		Running, Paused, Restarting, Dead bool
	}
	Config struct {
		User, WorkingDir string
		Env              []string
		Labels           map[string]string
		Volumes          map[string]json.RawMessage
		OpenStdin, Tty   bool
		Healthcheck      struct{ Test []string }
	}
	HostConfig struct {
		NetworkMode, PidMode, IpcMode                    string
		Privileged, ReadonlyRootfs                       bool
		Binds, CapAdd, CapDrop, SecurityOpt, VolumesFrom []string
		Devices, DeviceRequests, Mounts                  []json.RawMessage
		Tmpfs                                            map[string]string
		Memory, MemorySwap, NanoCpus, PidsLimit          int64
		LogConfig                                        struct{ Type string }
		RestartPolicy                                    struct{ Name string }
	}
}

func (r *DockerRuntime) checkMatches(ctx context.Context, id string, cfg RunConfig, labels map[string]string, running bool) bool {
	raw, err := r.checkCommand(ctx, "inspect", "--type=container", id)
	var entries []checkInspection
	if err != nil || json.Unmarshal(raw, &entries) != nil || len(entries) != 1 {
		return false
	}
	d := entries[0]
	c, h, s := d.Config, d.HostConfig, d.State
	state := "created"
	if running {
		state = "running"
	}
	return d.ID == id && d.Image == cfg.Image && d.Name == "/"+cfg.Name && d.Path == "/check" && len(d.Args) == 0 &&
		s.Status == state && s.Running == running && !s.Paused && !s.Restarting && !s.Dead &&
		c.User == "1000:1000" && c.WorkingDir == "/tmp" && c.OpenStdin && !c.Tty && maps.Equal(c.Labels, labels) &&
		slices.Equal(c.Env, []string{"HOME=/tmp"}) &&
		slices.Equal(c.Healthcheck.Test, []string{"NONE"}) && len(c.Volumes) == 0 && len(d.Mounts) == 0 &&
		len(h.Binds) == 0 && len(h.VolumesFrom) == 0 && len(h.Mounts) == 0 && len(h.Devices) == 0 && len(h.DeviceRequests) == 0 &&
		len(h.Tmpfs) == 1 && h.Tmpfs["/tmp"] == checkTmpfs && h.NetworkMode == "none" && h.PidMode == "" && h.IpcMode == "private" &&
		h.ReadonlyRootfs && !h.Privileged && len(h.CapAdd) == 0 && slices.Equal(h.CapDrop, []string{"ALL"}) &&
		slices.Equal(h.SecurityOpt, []string{"no-new-privileges"}) && h.LogConfig.Type == "none" && h.RestartPolicy.Name == "no" &&
		h.Memory == 512<<20 && h.MemorySwap == h.Memory && h.NanoCpus == 500_000_000 && h.PidsLimit == 48
}
