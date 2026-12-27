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
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/brokercontrol"
	"github.com/GoogleCloudPlatform/scion/pkg/util"
)

// namedVolumePattern matches a container runtime's named volume (Docker and
// Podman: a name with no path separator). A named volume lives in the
// runtime's own storage, not at a host path, so it cannot reach a Runtime
// Broker control file.
var namedVolumePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]+$`)

// isNamedVolume reports whether a bind source is a named volume rather than
// a host path.
func isNamedVolume(src string) bool {
	return !filepath.IsAbs(src) && namedVolumePattern.MatchString(src)
}

// logControlPathRefusal records the operator-facing detail of a refused
// mount source; the error returned to the requester carries no resolved
// host path.
func logControlPathRefusal(err error) {
	var re *brokercontrol.RefusalError
	if errors.As(err, &re) {
		runtimeLog().Warn("Refused a mount source that reaches Runtime Broker control files",
			"code", brokercontrol.ErrorCode, "detail", re.Detail())
	}
}

// checkBindSource is the last check on every host-path bind before it is
// emitted: the source may not reach a named Runtime Broker control path or
// contain the Scion global directory. Where a source inside the global
// directory may come from is decided earlier, by the code that knows what
// kind of mount it is (configured volumes: checkConfiguredVolumeSource;
// workspace and home: their own guards; auth files and development binaries:
// checkHostFileSource). It returns the resolved source, which is what must
// be mounted. Named volumes are returned unchanged.
func checkBindSource(src string) (string, error) {
	if isNamedVolume(src) {
		return src, nil
	}
	resolved, err := brokercontrol.CheckNamed(src)
	if err != nil {
		logControlPathRefusal(err)
		return "", err
	}
	return resolved, nil
}

// checkConfiguredVolumeSource applies the control-path check to a configured
// volume (settings, profiles, templates, harness configs, shared dirs, the
// Hub's inline config): inside the Scion global directory only the
// agent-data subtrees of brokercontrol.VolumeAllowed are allowed, plus
// immutable app snapshot cache directories when readOnly is true.
func checkConfiguredVolumeSource(src string, readOnly bool) error {
	if isNamedVolume(src) {
		return nil
	}
	allow := brokercontrol.VolumeAllowed
	if readOnly {
		allow = brokercontrol.VolumeAllowedReadOnly
	}
	if _, err := brokercontrol.Check(src, allow); err != nil {
		logControlPathRefusal(err)
		return err
	}
	return nil
}

// checkHostFileSource applies the control-path check to a host path that is
// copied or bound into an agent and never legitimately comes from the Scion
// global directory (harness auth files, development binaries). It returns
// the resolved source.
func checkHostFileSource(src string) (string, error) {
	resolved, err := brokercontrol.Check(src, nil)
	if err != nil {
		logControlPathRefusal(err)
		return "", err
	}
	return resolved, nil
}

// volumeEnvRefuser returns the host-env refusal predicate for volume path
// expansion. Server-reserved names are always refused; when
// githubTokenInstallationOnly is true, blocked GitHub token env keys are
// refused as well so broker host credentials cannot leak into agent-visible
// mount paths or refusal logs.
func volumeEnvRefuser(githubTokenInstallationOnly bool) func(string) bool {
	if !githubTokenInstallationOnly {
		return util.IsAgentRefusedHostEnvName
	}
	return func(name string) bool {
		return util.IsAgentRefusedHostEnvName(name) || api.IsBlockedInstallationGitHubEnvKey(name)
	}
}

// expandVolumeEnv expands environment variables in a volume path (e.g.
// ${GOPATH}, $HOME). Mount paths are visible to the agent, so names refused
// by refuse (defaulting to util.IsAgentRefusedHostEnvName) expand to empty.
func expandVolumeEnv(path string, refuse func(string) bool) string {
	if refuse == nil {
		refuse = util.IsAgentRefusedHostEnvName
	}
	expanded, _, refused := util.ExpandEnvRefusing(path, refuse)
	for _, name := range refused {
		if util.IsAgentRefusedHostEnvName(name) {
			slog.Warn("volume path: host environment variable is reserved and is not expanded", "variable", name)
		} else {
			slog.Warn("volume path: host environment variable is not passed to installation-only GitHub token agents", "variable", name)
		}
	}
	return expanded
}

// expandHostSource expands a configured volume source on the host side the
// way buildCommonRunArgs does: environment variables, then a leading "~".
func expandHostSource(path string, refuse func(string) bool) string {
	expanded := expandVolumeEnv(path, refuse)
	hostHome, _ := os.UserHomeDir()
	if strings.HasPrefix(expanded, "~/") {
		return filepath.Join(hostHome, expanded[2:])
	}
	if expanded == "~" {
		return hostHome
	}
	return expanded
}

// VolumeControlPathError preserves the safe volume index and target of a
// control-path refusal.
type VolumeControlPathError struct {
	index  int
	target string
	cause  error
}

func (e *VolumeControlPathError) Error() string {
	return fmt.Sprintf("volumes[%d] (target %s): %v", e.index, e.target, e.cause)
}

func (e *VolumeControlPathError) Unwrap() error { return e.cause }

// ErrInvalidVolumeConfig identifies an invalid image mount or pull policy.
// The wrapped validation detail is for broker logs only.
var ErrInvalidVolumeConfig = errors.New("invalid volume configuration")

// checkImageVolumeConfig validates OCI image mounts and pull_policy usage
// without rejecting legacy mounts that omit unrelated fields.
func checkImageVolumeConfig(index int, v api.VolumeMount, runtimeKind string) error {
	if v.IsOCIImage() {
		if RealizeVolume(v, runtimeKind) != RealizeOCIImage {
			return unsupportedVolumeTypeError(index, v, runtimeKind)
		}
	} else if v.PullPolicy == "" {
		return nil
	}
	if err := v.Validate(); err != nil {
		return fmt.Errorf("%w: volumes[%d]: %w", ErrInvalidVolumeConfig, index, err)
	}
	return nil
}

// checkImageVolumeLaunch rejects unsupported or invalid OCI image volumes at
// runtime entry points before creating resources.
func checkImageVolumeLaunch(vols []api.VolumeMount, runtimeKind string) error {
	for i, v := range vols {
		if err := checkImageVolumeConfig(i, v, runtimeKind); err != nil {
			code := api.LaunchCodeContainerConfig
			if errors.Is(err, ErrUnsupportedVolumeType) {
				code = api.LaunchCodeUnsupportedVolumeType
			}
			return newLaunchFailure(code, api.LaunchStepLaunching, "", err)
		}
	}
	return nil
}

// CheckVolumeSources applies the configured-volume control-path check to
// every host-path volume in vols for the default bind-runtime semantics, with
// each source expanded as it will be when the agent's container is created.
// Callers that know the target runtime should use CheckVolumeSourcesForRuntime
// or CheckVolumeSourcesWithPolicy.
func CheckVolumeSources(vols []api.VolumeMount) error {
	return CheckVolumeSourcesWithPolicy(vols, "", false)
}

// CheckVolumeSourcesForRuntime is CheckVolumeSources for a specific runtime
// kind, using default host-env expansion policy.
func CheckVolumeSourcesForRuntime(vols []api.VolumeMount, runtimeKind string) error {
	return CheckVolumeSourcesWithPolicy(vols, runtimeKind, false)
}

// CheckVolumeSourcesWithPolicy applies the configured-volume checks to vols
// for runtimeKind, using RealizeVolume to decide how each entry is realized
// and applying the agent's GitHubTokenInstallationOnly policy to host-env
// expansion of volume sources. It is for configuration time: a caller about
// to persist or start an agent configuration refuses unsupported volume types
// and control-path mounts here, before anything is written or run.
func CheckVolumeSourcesWithPolicy(vols []api.VolumeMount, runtimeKind string, githubTokenInstallationOnly bool) error {
	refuse := volumeEnvRefuser(githubTokenInstallationOnly)
	for i, v := range vols {
		if err := checkImageVolumeConfig(i, v, runtimeKind); err != nil {
			return err
		}
		switch RealizeVolume(v, runtimeKind) {
		case RealizeNamed, RealizeFUSE, RealizeCSI, RealizeOCIImage:
			continue
		case RealizeUnsupported:
			if !isNonBindRuntime(runtimeKind) {
				return unsupportedVolumeTypeError(i, v, runtimeKind)
			}
			continue
		case RealizeHostBind:
			if v.Target == "/workspace" {
				// The workspace mount is resolved, filtered and validated where
				// the workspace is decided (ValidateWorkspaceSource, which
				// includes the control-path check), and every bind is checked
				// again when the container is created.
				continue
			}
			if err := checkConfiguredVolumeSource(expandHostSource(v.Source, refuse), v.ReadOnly); err != nil {
				return &VolumeControlPathError{index: i, target: v.Target, cause: err}
			}
		}
	}
	return nil
}

// CheckWorkspaceVolumeSources applies the named control-path check and the
// global-directory floor (checkBindSource, no allow list) to a volume at
// /workspace in vols using default bind-runtime semantics.
func CheckWorkspaceVolumeSources(vols []api.VolumeMount) error {
	return CheckWorkspaceVolumeSourcesForRuntime(vols, "")
}

// CheckWorkspaceVolumeSourcesForRuntime applies the workspace volume checks
// for runtimeKind using RealizeVolume. It is for a request that is about to
// be persisted (the Runtime Broker's create and start handlers): which
// workspace shapes are allowed is decided later, where the workspace is
// resolved, but an unsupported volume type on a bind runtime or a workspace
// that reaches a control path is refused before anything is written.
func CheckWorkspaceVolumeSourcesForRuntime(vols []api.VolumeMount, runtimeKind string) error {
	for i, v := range vols {
		if v.Target != "/workspace" {
			continue
		}
		if err := checkImageVolumeConfig(i, v, runtimeKind); err != nil {
			return err
		}
		switch RealizeVolume(v, runtimeKind) {
		case RealizeNamed, RealizeFUSE, RealizeCSI, RealizeOCIImage:
			continue
		case RealizeHostBind:
			if _, err := checkBindSource(expandHostSource(v.Source, nil)); err != nil {
				return &VolumeControlPathError{index: i, target: v.Target, cause: err}
			}
		case RealizeUnsupported:
			if !isNonBindRuntime(runtimeKind) {
				return unsupportedVolumeTypeError(i, v, runtimeKind)
			}
			// On non-bind runtimes (e.g. Kubernetes), a /workspace entry with
			// a host Source is still synced from the broker host, so check
			// non-empty sources against broker control paths.
			if v.Source != "" {
				if _, err := checkBindSource(expandHostSource(v.Source, nil)); err != nil {
					return &VolumeControlPathError{index: i, target: v.Target, cause: err}
				}
			}
		}
	}
	return nil
}
