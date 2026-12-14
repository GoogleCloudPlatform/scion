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

package cmd

import (
	"errors"
	"log/slog"
	"os"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	scionruntime "github.com/GoogleCloudPlatform/scion/pkg/runtime"
)

// maintenanceRegistryOnlyNote is appended to a missing-registry message when
// SCION_MAINTENANCE_IMAGE_REGISTRY is set: it no longer supplies the agent
// image registry (ptone/scion#3916).
const maintenanceRegistryOnlyNote = config.EnvMaintenanceImageRegistry + " now applies only to maintenance builds; set " +
	config.EnvImageRegistry + " or image_registry in settings.yaml"

// maintenanceOnlyRegistrySet reports whether SCION_MAINTENANCE_IMAGE_REGISTRY
// is set, so a missing-registry message names its replacement.
func maintenanceOnlyRegistrySet() bool {
	return strings.TrimSpace(os.Getenv(config.EnvMaintenanceImageRegistry)) != ""
}

// brokerRegistryMissingError is the error of a broker start with no image
// registry. It is used by the standalone broker and by hosted servers, which
// have no setup wizard, so it does not mention one. It names both the
// setting and the env var, and how to set the env var for an interactive
// run (an export) and for a service (its environment file), where an export
// in a shell has no effect (ptone/scion#7183).
func brokerRegistryMissingError() error {
	msg := "image_registry is not configured, but the runtime broker requires it.\n\n" +
		"The runtime broker pulls container images to run agents. Without a registry,\n" +
		"image pulls will fail. To fix this, set one of:\n\n" +
		"  Option 1: image_registry in settings.yaml, for example with\n" +
		"            scion config set --global image_registry <your-registry>\n" +
		"  Option 2: the " + config.EnvImageRegistry + " environment variable: in a shell,\n" +
		"            export " + config.EnvImageRegistry + "=<your-registry>; for a service, add\n" +
		"            " + config.EnvImageRegistry + "=<your-registry> to its environment file\n" +
		"            (such as hub.env for a hub run by systemd)\n\n"
	if suggestion := imageRegistrySuggestionForBuild(); suggestion != "" {
		msg += "For public release images, use " + suggestion + ".\n"
	}
	msg += "For images in this host's local image store, use localhost/scion.\n" +
		"Then start or restart the server or broker.\n\n"
	if maintenanceOnlyRegistrySet() {
		msg += maintenanceRegistryOnlyNote + ".\n\n"
	}
	msg += "See image-build/README.md for instructions on building and pushing images.\n" +
		"For images that match a release, run image-build/scripts/build-release-images.sh <version>\n" +
		"(image-build/README.md#build-images-for-a-release); a release build of scion pulls the images\n" +
		"tagged with its own version unless image_tag is set (image_tag: latest opts out)"
	return errors.New(msg)
}

// runtimeTypeRequiresImageRegistry reports whether a broker running runtimeType
// needs image_registry configured at startup.
//
// Runtimes that pull short-form container images rewritten via
// AgentManager.Start -> config.RewriteImageRegistry (docker, podman, container,
// kubernetes, cloudrun, cloudrun-instances) require image_registry so pulls do
// not fail with opaque 404s at dispatch time.
//
// Runtimes where registry rewriting does not apply skip the startup gate:
//   - substrate: SubstrateRuntime.Run requires digest-pinned images (@sha256:...)
//     where RewriteImageRegistry is a no-op for fully qualified references and
//     tag rewriting cannot satisfy digest pinning.
//   - cloudrun-sandbox: CloudRunSandboxRuntime runs the sandbox launcher's own
//     omni-image (rootfs /) and never pulls cfg.Image.
//
// Unknown or empty runtime types fail closed (return true).
func runtimeTypeRequiresImageRegistry(runtimeType string) bool {
	switch strings.ToLower(strings.TrimSpace(runtimeType)) {
	case "substrate", "cloudrun-sandbox":
		return false
	default:
		return true
	}
}

// brokerRuntimeRequiresImageRegistry reports whether the broker's configured
// runtime(s) in vs require image_registry at startup, along with the resolved
// runtime type(s) for logging.
//
// For a flat Runtime Broker host (server.broker.instances non-empty), the gate
// applies if any configured instance uses a runtime that requires
// image_registry. Otherwise it inspects the active profile's resolved runtime
// (applying Cloud Run environment overrides when applicable).
func brokerRuntimeRequiresImageRegistry(vs *config.VersionedSettings) (bool, string) {
	if vs != nil && vs.Server != nil && vs.Server.Broker != nil && len(vs.Server.Broker.Instances) > 0 {
		var skipped []string
		for _, inst := range vs.Server.Broker.Instances {
			rtType := ""
			if inst.RuntimeTarget != nil {
				rtType = inst.RuntimeTarget.Type
			}
			if runtimeTypeRequiresImageRegistry(rtType) {
				return true, strings.ToLower(strings.TrimSpace(rtType))
			}
			skipped = append(skipped, strings.ToLower(strings.TrimSpace(rtType)))
		}
		return false, strings.Join(skipped, ",")
	}

	rtType := "auto"
	if vs != nil {
		if _, resolved, err := vs.ResolveRuntime(""); err == nil && resolved != "" {
			rtType = resolved
		}
	}
	if overridden, ok := scionruntime.CloudRunEnvOverride(rtType); ok {
		if overridden == "cloudrun-instances" && scionruntime.SandboxLauncherAvailable() {
			rtType = "cloudrun-sandbox"
		} else {
			rtType = overridden
		}
	}
	norm := strings.ToLower(strings.TrimSpace(rtType))
	return runtimeTypeRequiresImageRegistry(norm), norm
}

// requireImageRegistryForBrokerAt is requireImageRegistryForBroker with the
// settings resolved for projectPath (see config.LoadEffectiveSettings)
// instead of the project found from the working directory.
func requireImageRegistryForBrokerAt(projectPath string) error {
	if config.ImageRegistryFromEnv() != "" {
		return nil
	}
	vs, _, err := config.LoadEffectiveSettings(projectPath)
	if err != nil {
		slog.Debug("Failed to load settings while checking image registry", "error", err)
		return brokerRegistryMissingError()
	}
	if vs != nil && vs.SettingsImageRegistry("") != "" {
		return nil
	}
	if required, rt := brokerRuntimeRequiresImageRegistry(vs); !required {
		slog.Info("Skipping image_registry startup check; runtime does not require registry rewriting", "runtime", rt)
		return nil
	}
	return brokerRegistryMissingError()
}

// flatInstanceImageRegistries returns the agent_defaults.image_registry of
// each flat Runtime Broker instance configured on this host, keyed by
// instance, for the startup warning about values a saved hub value beats.
func flatInstanceImageRegistries() map[string]string {
	globalDir, err := config.GetGlobalDir()
	if err != nil {
		return nil
	}
	vs, err := config.LoadVersionedSettings(globalDir)
	if err != nil || vs == nil || vs.Server == nil || vs.Server.Broker == nil {
		return nil
	}
	out := map[string]string{}
	for _, inst := range vs.Server.Broker.Instances {
		if inst.AgentDefaults != nil && strings.TrimSpace(inst.AgentDefaults.ImageRegistry) != "" {
			out[inst.Key] = inst.AgentDefaults.ImageRegistry
		}
	}
	return out
}
