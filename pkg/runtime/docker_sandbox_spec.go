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
	"path"
	"regexp"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
)

// sbxSpec is what the docker-sandbox runtime launches, translated from the
// container run arguments buildCommonRunArgs builds for every local runtime
// (parseSbxSpec). Translating that one argument list, rather than building a
// second one, keeps the mount layout, the env assembly and its precedence,
// and the bind source checks identical to the Docker runtime's.
type sbxSpec struct {
	// Name is the sandbox name (the container name buildCommonRunArgs
	// emitted with --name).
	Name string
	// Image is the agent image, used as the sandbox template (sbx create -t).
	Image string
	// Workdir is the in-sandbox working directory (--workdir), or "".
	Workdir string
	// Env holds the agent environment in emission order, as KEY=VALUE or as
	// a bare KEY whose value is copied from the broker's environment.
	Env []string
	// Mounts are the bind mounts (-v), in emission order.
	Mounts []sbxMount
	// Masks are the in-sandbox paths buildCommonRunArgs shadows with an
	// empty tmpfs (--mount type=tmpfs,destination=...). sbx cannot mount a
	// tmpfs at create time, so the runtime mounts these as root inside the
	// sandbox before sciontool starts, and checks them.
	Masks []string
	// Labels are the scion labels (--label). sbx has no labels, so the
	// runtime keeps them in its broker-side records.
	Labels map[string]string
	// Command is the shell command line the agent's PID 1 runs in a
	// container (the argument of the trailing `sh -c`).
	Command string
}

// sbxMount is one bind mount of an sbxSpec.
type sbxMount struct {
	Source   string
	Target   string
	ReadOnly bool
}

// arg renders m as an sbx create workspace argument: SOURCE:TARGET, with a
// :ro suffix when read-only.
func (m sbxMount) arg() string {
	s := m.Source + ":" + m.Target
	if m.ReadOnly {
		s += ":ro"
	}
	return s
}

// errSbxUnsupported marks a container option the docker-sandbox runtime
// cannot honour. The start is refused rather than run with weaker isolation
// or a different layout than the one Scion built.
var errSbxUnsupported = errors.New("not supported on the docker-sandbox runtime")

// sbxUnsupported returns a typed container_config launch failure for an
// option the sandbox cannot honour.
func sbxUnsupported(format string, a ...any) error {
	return newLaunchFailure(api.LaunchCodeContainerConfig, api.LaunchStepLaunching, "",
		fmt.Errorf("%s: %w", fmt.Sprintf(format, a...), errSbxUnsupported))
}

// sbxNamePattern is the sandbox name rule sbx enforces: 2 to 63 ASCII
// letters, digits, hyphens or periods, where each dot-separated part starts
// and ends with a letter or digit.
var sbxNamePattern = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?(\.[A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?)*$`)

// validSbxName reports whether name is a sandbox name sbx accepts.
func validSbxName(name string) bool {
	return len(name) >= 2 && len(name) <= 63 && sbxNamePattern.MatchString(name) && name != "default"
}

// parseSbxSpec translates args, as built by buildCommonRunArgs with
// RuntimeName set to the docker-sandbox runtime, into an sbxSpec. Every
// option it does not know, and every option the sandbox cannot honour (a
// named volume, a FUSE mount, an extra capability or device, a network mode
// or an extra hosts entry), refuses the start.
func parseSbxSpec(args []string) (*sbxSpec, error) {
	if len(args) < 3 || args[0] != "run" {
		return nil, fmt.Errorf("docker-sandbox: unexpected container arguments")
	}
	spec := &sbxSpec{Labels: map[string]string{}}
	i := 1
	// Flags that take no value: buildCommonRunArgs starts with run -d -i.
	for i < len(args) && (args[i] == "-d" || args[i] == "-i" || args[i] == "-t") {
		i++
	}
	for i < len(args) {
		flag := args[i]
		if !strings.HasPrefix(flag, "-") {
			break
		}
		if i+1 >= len(args) {
			return nil, fmt.Errorf("docker-sandbox: option %s has no value", flag)
		}
		val := args[i+1]
		i += 2
		switch flag {
		case "--name":
			spec.Name = val
		case "--workdir":
			spec.Workdir = val
		case "-e":
			spec.Env = append(spec.Env, val)
		case "--label":
			k, v, _ := strings.Cut(val, "=")
			spec.Labels[k] = v
		case "-v":
			m, err := parseSbxBind(val)
			if err != nil {
				return nil, err
			}
			spec.Mounts = append(spec.Mounts, m)
		case "--mount":
			target, ok := tmpfsMountTarget(val)
			if !ok {
				return nil, sbxUnsupported("mount %q", val)
			}
			spec.Masks = append(spec.Masks, target)
		case "--network":
			return nil, sbxUnsupported("network mode %q", val)
		case "--add-host":
			return nil, sbxUnsupported("extra hosts entry %q", val)
		case "--cap-add", "--device":
			// Only a FUSE (gcsfuse) volume asks for these.
			return nil, sbxUnsupported("FUSE volumes (%s %s)", flag, val)
		default:
			return nil, sbxUnsupported("container option %s", flag)
		}
	}
	if i >= len(args) {
		return nil, fmt.Errorf("docker-sandbox: no image in container arguments")
	}
	spec.Image = args[i]
	cmd := args[i+1:]
	if len(cmd) != 3 || cmd[0] != "sh" || cmd[1] != "-c" {
		return nil, fmt.Errorf("docker-sandbox: unexpected container command")
	}
	spec.Command = cmd[2]
	if !validSbxName(spec.Name) {
		return nil, sbxUnsupported("sandbox name %q (sbx takes 2 to 63 letters, digits, hyphens or periods)", spec.Name)
	}
	return spec, nil
}

// parseSbxBind parses a -v value, SOURCE:TARGET with an optional :ro
// suffix. buildCommonRunArgs has already checked every bind source; a
// source that is not an absolute path is a named volume, which sbx does not
// have.
func parseSbxBind(val string) (sbxMount, error) {
	ro := false
	rest := val
	if strings.HasSuffix(rest, ":ro") {
		ro = true
		rest = strings.TrimSuffix(rest, ":ro")
	}
	src, tgt, ok := strings.Cut(rest, ":")
	if !ok || strings.Contains(tgt, ":") || tgt == "" {
		return sbxMount{}, sbxUnsupported("bind mount %q", val)
	}
	if !path.IsAbs(src) {
		return sbxMount{}, newLaunchFailure(api.LaunchCodeUnsupportedVolumeType, api.LaunchStepLaunching, "",
			fmt.Errorf("named volume %q: %w", src, errSbxUnsupported))
	}
	if !path.IsAbs(tgt) {
		return sbxMount{}, sbxUnsupported("bind mount target %q", tgt)
	}
	return sbxMount{Source: src, Target: path.Clean(tgt), ReadOnly: ro}, nil
}

// tmpfsMountTarget returns the destination of a --mount value of the form
// buildCommonRunArgs emits for its masks, type=tmpfs,destination=PATH.
func tmpfsMountTarget(val string) (string, bool) {
	var typ, dst string
	for _, kv := range strings.Split(val, ",") {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			return "", false
		}
		switch k {
		case "type":
			typ = v
		case "destination", "dst", "target":
			dst = v
		default:
			return "", false
		}
	}
	if typ != "tmpfs" || !path.IsAbs(dst) {
		return "", false
	}
	return path.Clean(dst), true
}
