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
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/util"
)

const (
	// k8sGitSSHVolume is the Kubernetes Secret volume name for project SSH git
	// key material (tmpfs-backed by kubelet).
	k8sGitSSHVolume = "scion-git-ssh"

	// labelGitSSHStagingDir is the broker-owned container label recording the
	// host tmpfs staging directory path so Stop and Delete can remove it even
	// after a broker restart when the in-memory tracker is empty.
	labelGitSSHStagingDir = "scion.git_ssh_staging_dir"

	// containerGitSSHSourceDir is the read-only bind-mount path inside
	// Docker/Podman containers backed by the broker's host tmpfs directory.
	// sciontool init copies it into containerGitSSHDir (/run/scion/mem/...) so
	// readers use only the in-container tmpfs copy.
	containerGitSSHSourceDir = k8sFileStagingRoot + "/git-ssh-src"

	// containerGitSSHDir is the in-memory path inside Docker/Podman containers
	// where sciontool init writes git-ssh/{id,known_hosts,remote} below the
	// tmpfs mounted at k8sMemDir (/run/scion/mem).
	containerGitSSHDir = k8sHarnessSecretsDir + "/git-ssh"

	// k8sGitSSHDir is the mount path of k8sGitSSHVolume inside Kubernetes
	// agent and workspace-provision init containers.
	k8sGitSSHDir = k8sFileStagingRoot + "/git-ssh"
)

// hasGitSSH reports whether g carries a project SSH git private key that must
// be delivered to the container in memory.
func hasGitSSH(g *api.ProvisionGitSSH) bool {
	return g != nil && strings.TrimSpace(g.Key) != ""
}

// stageHostGitSSHDir writes g into a fresh 0700 directory on host tmpfs
// ($XDG_RUNTIME_DIR on tmpfs/ramfs or sticky tmpfs /dev/shm; never disk or
// container env). If no host tmpfs is available, it returns a typed
// git_ssh_unsupported_by_runtime launch failure.
func stageHostGitSSHDir(runtimeName string, g *api.ProvisionGitSSH) (string, error) {
	dir, err := util.WriteHostTmpfsGitSSHDir(g.Key, g.KnownHosts, g.Remote)
	if err != nil {
		if errors.Is(err, util.ErrNoHostTmpfs) {
			return "", newGitSSHUnsupportedByRuntimeFailure(runtimeName)
		}
		return "", fmt.Errorf("%s: stage host tmpfs git ssh key: %w", runtimeName, err)
	}
	return dir, nil
}

// hostGitSSHTracker remembers host tmpfs staging directories keyed by container
// ID and name so Stop and Delete remove them promptly. Across a broker restart
// (when the in-memory map is empty), CleanupOrInspect falls back to reading
// labelGitSSHStagingDir from the container via `<cmd> inspect` and validates
// the path via util.RemoveHostTmpfsGitSSHDir before removing it.
type hostGitSSHTracker struct {
	mu   sync.Mutex
	dirs map[string]string
}

func (t *hostGitSSHTracker) Track(id, name, dir string) {
	if dir == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.dirs == nil {
		t.dirs = make(map[string]string)
	}
	if id != "" {
		t.dirs[id] = dir
	}
	if name != "" {
		t.dirs[name] = dir
	}
}

func (t *hostGitSSHTracker) take(idOrName string) (string, bool) {
	if idOrName == "" {
		return "", false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	dir, ok := t.dirs[idOrName]
	if ok {
		for k, v := range t.dirs {
			if v == dir {
				delete(t.dirs, k)
			}
		}
	}
	return dir, ok
}

// CleanupOrInspect removes the host tmpfs staging directory for idOrName. It
// uses the in-memory tracker when available; otherwise (e.g. after a broker
// restart) it inspects labelGitSSHStagingDir on the container and removes the
// directory only after util.RemoveHostTmpfsGitSSHDir verifies its prefix,
// mode, ownership, and tmpfs residency.
func (t *hostGitSSHTracker) CleanupOrInspect(ctx context.Context, command, idOrName string) {
	if dir, ok := t.take(idOrName); ok && dir != "" {
		_ = os.RemoveAll(dir)
		return
	}
	if command == "" || idOrName == "" {
		return
	}
	tmpl := fmt.Sprintf(`{{index .Config.Labels %q}}`, labelGitSSHStagingDir)
	out, err := runSimpleCommand(ctx, command, "inspect", "--format", tmpl, idOrName)
	if err != nil {
		return
	}
	dir := strings.TrimSpace(out)
	if dir == "" || dir == "<no value>" {
		return
	}
	util.RemoveHostTmpfsGitSSHDir(dir)
}

// newGitSSHUnsupportedByRuntimeFailure returns a typed LaunchFailure when a
// runtime cannot deliver project SSH git keys to in-memory storage (never
// writing to persistent disk and never falling back to host SSH).
func newGitSSHUnsupportedByRuntimeFailure(runtimeName string) error {
	return newLaunchFailure(
		api.LaunchCodeGitSSHUnsupportedByRuntime,
		api.LaunchStepLaunching,
		"",
		fmt.Errorf("%s: project SSH git keys are not supported on this runtime", runtimeName),
	)
}
