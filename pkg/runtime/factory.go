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
	"io"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/k8s"
	"github.com/GoogleCloudPlatform/scion/pkg/util"
	"github.com/GoogleCloudPlatform/scion/pkg/util/cloudrunenv"
)

// GetRuntime returns the appropriate Runtime implementation based on environment,
// agent configuration (if available via GetAgentSettings), and project/global settings.
func GetRuntime(projectPath string, profileName string) Runtime {
	return selectRuntime(projectPath, profileName).build()
}

// GetRuntimeWithRecord is GetRuntime that also returns the runtime's build
// record (Kubernetes placement defaults, ptone/scion#5085), taken from the
// same settings read the runtime was built from. The record is carried with
// the runtime and is not consulted when the runtime is built.
//
//   - Present is true for every runtime built here except an ErrorRuntime,
//     whose record is the zero value.
//   - EntryName is the runtimes key the resolved profile names, set only
//     when that key exists in the overlay-inclusive global view
//     (config.LoadGlobalSettingsWithOverlay) and, unless the settings
//     overlay supplies the runtimes section, the project's own settings do
//     not define the same key (a project-local same-name entry records "").
//     When resolution fell back to a runtime type or auto-detection, or the
//     global view cannot be read, it is "".
//   - KubeconfigContext is a Kubernetes client's raw kubeconfig
//     current-context at build (k8s.Client.RawCurrentContext), not its
//     CurrentContext; "" when the client is in-cluster.
//
// A runtime resolved before the co-located settings overlay is installed
// (the agent runtime's startup default) records its entry from the file
// view, since the overlay does not exist yet.
func GetRuntimeWithRecord(projectPath, profileName string) (Runtime, config.RuntimeBuildRecord) {
	sel := selectRuntime(projectPath, profileName)
	rt := sel.build()
	return rt, sel.record(rt)
}

// runtimeSelection is what GetRuntime resolved from settings, before the
// runtime is constructed.
type runtimeSelection struct {
	vs          *config.VersionedSettings
	projectDir  string
	profileName string
	rtConfig    config.V1RuntimeConfig
	runtimeType string
	// entryName is the runtimes key the resolved profile names, or "" when
	// settings did not resolve the profile.
	entryName string
	// hardenedResolved reports whether selectRuntime already resolved
	// rtConfig.Hardened from operator global settings for a Docker runtime.
	hardenedResolved bool
	// err, when set, is why no runtime may be built: build returns an
	// ErrorRuntime carrying it instead of falling back.
	err error
}

// record returns the build record of rt, built from s (see
// GetRuntimeWithRecord).
func (s runtimeSelection) record(rt Runtime) config.RuntimeBuildRecord {
	if _, isErr := rt.(*ErrorRuntime); isErr || rt == nil {
		return config.RuntimeBuildRecord{}
	}
	rec := config.RuntimeBuildRecord{Present: true, EntryName: globalEntryName(s.projectDir, s.entryName)}
	if kr, ok := rt.(*KubernetesRuntime); ok && kr.Client != nil {
		// "" for an in-cluster client: neither the sentinel branch nor the
		// deferred loader's in-cluster fallback has a kubeconfig context.
		rec.KubeconfigContext = kr.Client.RawCurrentContext
	}
	return rec
}

// globalEntryName returns name when it may be recorded as the global
// runtimes entry a runtime was built from, else "" (see
// GetRuntimeWithRecord). It only reads settings.
func globalEntryName(projectDir, name string) string {
	if name == "" {
		return ""
	}
	gvs, _, err := config.LoadGlobalSettingsWithOverlay()
	if err != nil || gvs == nil {
		return ""
	}
	if _, ok := gvs.Runtimes[name]; !ok {
		return ""
	}
	if config.GetGlobalSettingsOverlay().SuppliesRuntimes() {
		// The overlay replaces the runtimes section in the project-merged
		// view too, so no project-local entry can shadow this one.
		return name
	}
	if config.ProjectSettingsDefinesRuntime(projectDir, name) {
		return ""
	}
	return name
}

// selectRuntime resolves the runtime type and configuration GetRuntime
// builds, from one settings read.
func selectRuntime(projectPath string, profileName string) runtimeSelection {
	projectDir, _ := config.GetResolvedProjectDir(projectPath)
	vs, warnings, loadErr := config.LoadEffectiveSettings(projectDir)
	config.PrintDeprecationWarnings(warnings)
	if loadErr != nil {
		util.Debugf("GetRuntime: failed to load effective settings: %v", loadErr)
		return runtimeSelection{projectDir: projectDir, profileName: profileName, err: loadErr}
	}

	util.Debugf("GetRuntime: projectPath=%q, profileName=%q, projectDir=%q, hasSettings=%v", projectPath, profileName, projectDir, vs != nil)

	var rtConfig config.V1RuntimeConfig
	var runtimeType string
	var entryName string

	if vs != nil {
		var err error
		rtConfig, runtimeType, err = vs.ResolveRuntime(profileName)
		if err == nil {
			// ResolveRuntime("") resolves vs.ActiveProfile.
			resolvedProfile := profileName
			if resolvedProfile == "" {
				resolvedProfile = vs.ActiveProfile
			}
			entryName = vs.Profiles[resolvedProfile].Runtime
		}
		var sre *config.StoredProfileRuntimeNotFoundError
		if err != nil && profileName != "" && errors.As(err, &sre) {
			// A named profile from the hub's stored profiles whose runtime
			// is not defined: the stored settings are authoritative, so
			// neither the legacy runtime-type nor the auto-detect fallback
			// applies (ptone/scion#4889). An empty profileName (the
			// default profile, as at broker startup) keeps the fallback.
			util.Debugf("GetRuntime: stored profile's runtime is not defined: %v", err)
			return runtimeSelection{vs: vs, projectDir: projectDir, profileName: profileName, err: err}
		}
		if err != nil {
			util.Debugf("GetRuntime: ResolveRuntime failed: %v", err)
			// If profile resolution fails, we might be passed a direct runtime type
			// Fallback to legacy behavior for now if profileName matches a known type
			if profileName == "docker" || profileName == "podman" || profileName == "kubernetes" || profileName == "k8s" || profileName == "container" || profileName == "remote" || profileName == "local" || profileName == "cloudrun" || profileName == "cloudrun-instances" || profileName == "cloudrun-sandbox" || profileName == "substrate" || profileName == dockerSandboxRuntimeName {
				runtimeType = profileName
				util.Debugf("GetRuntime: using profileName as runtimeType: %s", runtimeType)
			} else {
				// Final fallback to auto-detection
				runtimeType = "auto"
				util.Debugf("GetRuntime: fallback to auto-detection")
			}
		} else {
			util.Debugf("GetRuntime: resolved runtime from settings: %s", runtimeType)
		}
	} else {
		runtimeType = "auto"
		util.Debugf("GetRuntime: no settings found, using auto-detection")
	}

	// Normalize runtime names
	if runtimeType == "remote" {
		runtimeType = "kubernetes"
	}

	if runtimeType == "local" || runtimeType == "auto" {
		util.Debugf("GetRuntime: auto-detecting for OS=%s", runtime.GOOS)
		if runtime.GOOS == "darwin" {
			if _, err := exec.LookPath("podman"); err == nil {
				runtimeType = "podman"
				util.Debugf("GetRuntime: detected 'podman' on macOS")
			} else if p := findPodmanNonStandardPath(); p != "" {
				runtimeType = "podman"
				util.Debugf("GetRuntime: found podman at non-standard path %s on macOS", p)
			} else if _, err := exec.LookPath("docker"); err == nil {
				runtimeType = "docker"
				util.Debugf("GetRuntime: detected 'docker' on macOS")
			} else if _, err := exec.LookPath("container"); err == nil {
				runtimeType = "container"
				util.Debugf("GetRuntime: detected 'container' CLI on macOS (Apple Container)")
			} else {
				runtimeType = "docker"
				util.Debugf("GetRuntime: no runtime detected on macOS, defaulting to docker")
			}
		} else {
			// On Linux, check for Cloud Run environment first. On Cloud Run
			// the docker daemon is never available even when the CLI binary
			// is present in the image, so cloudrun must take precedence.

			// Cloud Run Instance detection: CLOUD_RUN_INSTANCE is set on Instances
			// (unlike K_SERVICE, which is NOT set). Probe the sandbox binary to
			// distinguish cloudrun-sandbox from cloudrun-instances.
			if _, overridden := CloudRunEnvOverride(runtimeType); overridden && cloudrunenv.IsInstance() {
				if SandboxLauncherAvailable() {
					runtimeType = "cloudrun-sandbox"
					util.Debugf("GetRuntime: Cloud Run Instance detected with sandbox launcher, using cloudrun-sandbox runtime")
				} else {
					runtimeType = "cloudrun-instances"
					util.Debugf("GetRuntime: Cloud Run Instance detected without sandbox launcher, using cloudrun-instances runtime")
				}
			} else if _, overridden := CloudRunEnvOverride(runtimeType); overridden && cloudrunenv.IsService() {
				runtimeType = "cloudrun"
				util.Debugf("GetRuntime: Cloud Run environment detected (K_SERVICE set), using cloudrun runtime")
			} else if _, err := exec.LookPath("podman"); err == nil {
				runtimeType = "podman"
				util.Debugf("GetRuntime: detected 'podman' on Linux")
			} else if _, err := exec.LookPath("docker"); err == nil {
				runtimeType = "docker"
				util.Debugf("GetRuntime: detected 'docker' on Linux")
			} else {
				runtimeType = "docker"
				util.Debugf("GetRuntime: no container runtime found on Linux, defaulting to docker")
			}
		}
	}

	if runtimeType == "remote" {
		runtimeType = "kubernetes"
	}

	if !isKnownRuntimeType(runtimeType) {
		err := fmt.Errorf("unsupported runtime type %q", runtimeType)
		util.Debugf("GetRuntime: %v", err)
		return runtimeSelection{vs: vs, projectDir: projectDir, profileName: profileName, err: err}
	}

	// AllowedNamespaces and Hardened are operator-only: never trust a
	// project-merged value. Populate them strictly from global settings for
	// the resolved runtime entry.
	var hardenedResolved bool
	if runtimeType == "kubernetes" || runtimeType == "k8s" {
		rtConfig.AllowedNamespaces = resolveOperatorAllowedNamespaces(entryName)
	}
	if runtimeType == "docker" {
		hardened, herr := ResolveOperatorHardened(entryName)
		if herr != nil {
			util.Debugf("GetRuntime: %v", herr)
			return runtimeSelection{vs: vs, projectDir: projectDir, profileName: profileName, err: herr}
		}
		rtConfig.Hardened = hardened
		hardenedResolved = true
	}

	util.Debugf("GetRuntime: final runtime type: %s", runtimeType)

	return runtimeSelection{
		vs:               vs,
		projectDir:       projectDir,
		profileName:      profileName,
		rtConfig:         rtConfig,
		runtimeType:      runtimeType,
		entryName:        entryName,
		hardenedResolved: hardenedResolved,
	}
}

// build constructs the runtime s selected. It is GetRuntime's construction
// step, unchanged.
func (s runtimeSelection) build() Runtime {
	if s.err != nil {
		return &ErrorRuntime{Err: s.err}
	}
	vs, profileName, rtConfig, runtimeType := s.vs, s.profileName, s.rtConfig, s.runtimeType

	switch runtimeType {
	case "container":
		return NewAppleContainerRuntime()
	case "docker":
		// On Cloud Run (Instances or Services) the docker daemon is unavailable.
		// Apply the shared CloudRunEnvOverride rule used by request-time volume checks.
		if _, overridden := CloudRunEnvOverride(runtimeType); overridden {
			if cloudrunenv.IsInstance() {
				if SandboxLauncherAvailable() {
					util.Debugf("GetRuntime: Cloud Run Instance detected with sandbox launcher (docker override), using cloudrun-sandbox runtime")
					return NewCloudRunSandboxRuntime(rtConfig.CloudRunSandbox)
				}
				util.Debugf("GetRuntime: Cloud Run Instance detected without sandbox launcher (docker override), using cloudrun-instances runtime")
				instCfg := rtConfig.CloudRunInstances
				if instCfg == nil {
					rt, err := NewCloudRunRuntime(&config.CloudRunConfig{})
					if err != nil {
						util.Debugf("GetRuntime: failed to create cloudrun runtime for auto-detected instance (docker override): %v", err)
						return &ErrorRuntime{Err: err}
					}
					return rt
				}
				rt, err := NewCloudRunRuntimeFromInstances(instCfg)
				if err != nil {
					util.Debugf("GetRuntime: failed to create cloudrun-instances runtime (docker override): %v", err)
					return &ErrorRuntime{Err: err}
				}
				return rt
			}
			// On Cloud Run Services the docker daemon is unavailable regardless of
			// whether the CLI binary exists in the container image.
			if cloudrunenv.IsService() {
				util.Debugf("GetRuntime: Cloud Run environment detected (K_SERVICE set), docker daemon unavailable — using cloudrun runtime")
				cfg := rtConfig.CloudRun
				if cfg == nil {
					cfg = &config.CloudRunConfig{}
				}
				rt, err := NewCloudRunRuntime(cfg)
				if err != nil {
					util.Debugf("GetRuntime: failed to create cloudrun runtime for K_SERVICE fallback: %v", err)
					return &ErrorRuntime{Err: err}
				}
				return rt
			}
		}
		if _, err := exec.LookPath("docker"); err != nil {
			util.Debugf("GetRuntime: docker binary not found, returning DockerRuntime (will fail on use)")
		}
		dr := NewDockerRuntime()
		if rtConfig.Host != "" {
			dr.Host = rtConfig.Host
		}
		if s.hardenedResolved {
			dr.Hardened = rtConfig.Hardened
		} else {
			hardened, herr := ResolveOperatorHardened(s.entryName)
			if herr != nil {
				return &ErrorRuntime{Err: herr}
			}
			dr.Hardened = hardened
		}
		return dr
	case "podman":
		podmanCmd := ""
		if runtime.GOOS == "darwin" {
			if _, err := exec.LookPath("podman"); err != nil {
				podmanCmd = findPodmanNonStandardPath()
			}
		}
		pr := NewPodmanRuntime(podmanCmd)
		if rtConfig.Host != "" {
			if p, ok := pr.(*PodmanRuntime); ok {
				p.Host = rtConfig.Host
			}
		}
		return pr
	case "kubernetes", "k8s":
		rt, err := NewKubernetesRuntimeFromConfig(os.Getenv("KUBECONFIG"), rtConfig)
		if err != nil {
			return &ErrorRuntime{Err: err}
		}
		return rt
	case "cloudrun":
		cfg := rtConfig.CloudRun
		if cfg == nil && cloudrunenv.IsService() {
			// Auto-detected Cloud Run environment with no explicit config
			// from settings. Create a default config; project/region will
			// be discovered from GCP metadata when API calls are made.
			cfg = &config.CloudRunConfig{}
		}
		rt, err := NewCloudRunRuntime(cfg)
		if err != nil {
			util.Debugf("GetRuntime: failed to create cloudrun runtime: %v", err)
			return &ErrorRuntime{Err: err}
		}
		return rt
	case "cloudrun-instances":
		instCfg := rtConfig.CloudRunInstances
		if instCfg == nil {
			// Auto-detected Cloud Run Instance without explicit config.
			// Fall back to the base CloudRunRuntime which auto-discovers
			// project/region from GCP metadata.
			rt, err := NewCloudRunRuntime(&config.CloudRunConfig{})
			if err != nil {
				util.Debugf("GetRuntime: failed to create cloudrun runtime for auto-detected instance: %v", err)
				return &ErrorRuntime{Err: err}
			}
			return rt
		}
		rt, err := NewCloudRunRuntimeFromInstances(instCfg)
		if err != nil {
			util.Debugf("GetRuntime: failed to create cloudrun-instances runtime: %v", err)
			return &ErrorRuntime{Err: err}
		}
		return rt
	case "cloudrun-sandbox":
		rt := NewCloudRunSandboxRuntime(rtConfig.CloudRunSandbox)
		return rt
	case dockerSandboxRuntimeName:
		// No auto-detect branch: docker-sandbox is only selected
		// explicitly, by a profile's runtime type.
		return NewDockerSandboxRuntime()
	case "substrate":
		// No auto-detect branch: substrate is only ever selected explicitly
		// by profile (substrate-runtime.md §2), so this case is unreachable via
		// the "local"/"auto" detection above.
		//
		// The runtime definition itself must be operator-only: project-merged
		// settings (vs) may select an operator-defined substrate profile by
		// name, but must never define or override its runtime block. See
		// ValidateOperatorOnlySubstrateProfile's doc comment for why.
		if verr := ValidateOperatorOnlySubstrateProfile(vs, profileName); verr != nil {
			util.Debugf("GetRuntime: substrate profile failed operator-only validation: %v", verr)
			return &ErrorRuntime{Err: substrateProfileInvalid(verr)}
		}
		// NewSubstrateRuntime already tags its deterministic config
		// validation failures with ErrSubstrateProfileInvalid; construct-time
		// dependency failures (Kubernetes client build, substrate.Dial) are
		// passed through untagged so they surface as a plain degraded
		// ErrorRuntime, not a startup refusal. Do not wrap err here.
		rt, err := NewSubstrateRuntime(rtConfig.Substrate)
		if err != nil {
			util.Debugf("GetRuntime: failed to create substrate runtime: %v", err)
			return &ErrorRuntime{Err: err}
		}
		return rt
	}

	// Unreachable for selections produced by selectRuntime; fail closed rather
	// than falling back to an unconfigured DockerRuntime.
	return &ErrorRuntime{Err: fmt.Errorf("unsupported runtime type %q", runtimeType)}
}

// kubernetesIsGKE reports whether client.IsGKE() auto-detection should run:
// skipped when rtConfig.GKE already decides the outcome explicitly, since
// IsGKE() calls Discovery().ServerVersion(), a network round trip that
// serves no purpose once the config has already made the call. Extracted
// from the GetRuntime kubernetes case so the short-circuit can be
// unit-tested against a fake client without constructing a real cluster
// connection.
func kubernetesIsGKE(rtConfig config.V1RuntimeConfig, client *k8s.Client) bool {
	return !rtConfig.GKE && client.IsGKE()
}

// NewKubernetesRuntimeFromConfig builds a Kubernetes runtime from an
// explicit kubeconfig path (empty: the default loading rules, then in-cluster
// config) and a runtime config entry: it creates the client for
// rtConfig.Context, verifies the connection, then applies the namespace,
// GKE (explicit or auto-detected), listing and priority class settings. It
// is the body of GetRuntime's kubernetes case, which wraps its error in an
// ErrorRuntime; it has no side effects beyond building the client, so it is
// safe to call more than once per process (a flat Runtime Broker host builds
// one runtime per configured Kubernetes instance).
func NewKubernetesRuntimeFromConfig(kubeconfigPath string, rtConfig config.V1RuntimeConfig) (*KubernetesRuntime, error) {
	k8sClient, err := k8s.NewClientWithContext(kubeconfigPath, rtConfig.Context)
	if err != nil {
		return nil, err
	}
	return NewKubernetesRuntimeFromClient(k8sClient, rtConfig)
}

// NewKubernetesRuntimeFromClient builds a Kubernetes runtime on an already
// constructed client: it verifies the connection, applies rtConfig's
// namespace, GKE (explicit or auto-detected), listing and priority class
// settings, and resolves HomeStorageBackend from global settings via the
// shared config.ResolveHomeStorage helper (so both GetRuntime and flat-host
// callers see the same home-storage capability). Its only error is the
// connection check's.
func NewKubernetesRuntimeFromClient(k8sClient *k8s.Client, rtConfig config.V1RuntimeConfig) (*KubernetesRuntime, error) {
	if err := k8sClient.Verify(); err != nil {
		return nil, err
	}
	rt := NewKubernetesRuntime(k8sClient)
	applyKubernetesRuntimeConfig(rt, rtConfig, kubernetesIsGKE(rtConfig, k8sClient))
	rt.HomeStorageBackend = resolveKubernetesHomeStorageBackend()
	return rt, nil
}

// resolveKubernetesHomeStorageBackend resolves the Kubernetes home storage
// backend from global settings via config.VersionedSettings.ResolveHomeStorage
// (which handles both server.project_storage.homes and legacy
// server.home_storage.backend; per-profile, per-runtime, per-instance, and
// project overrides are intentionally ignored per OQ2-A).
func resolveKubernetesHomeStorageBackend() string {
	gs, _, err := config.LoadGlobalSettingsWithOverlayFor(context.Background())
	if err != nil || gs == nil {
		return ""
	}
	if gs.ResolveHomeStorage().Backend == config.HomeStorageBackendNFS {
		return HomeStorageNFS
	}
	return ""
}

// resolveOperatorAllowedNamespaces returns runtimes.<entryName>.allowed_namespaces
// strictly from the broker's global settings (including any Hub DB overlay),
// never from a project's .scion/settings.yaml.
func resolveOperatorAllowedNamespaces(entryName string) []string {
	if entryName == "" {
		return nil
	}
	gvs, _, err := config.LoadGlobalSettingsWithOverlay()
	if err != nil || gvs == nil {
		return nil
	}
	rt, ok := gvs.Runtimes[entryName]
	if !ok || len(rt.AllowedNamespaces) == 0 {
		return nil
	}
	return slices.Clone(rt.AllowedNamespaces)
}

// isKnownRuntimeType reports whether runtimeType is one of the canonical
// runtime types constructed by runtimeSelection.build.
func isKnownRuntimeType(runtimeType string) bool {
	switch runtimeType {
	case "container", "docker", dockerSandboxRuntimeName, "podman", "kubernetes", "k8s",
		"cloudrun", "cloudrun-instances", "cloudrun-sandbox", "substrate":
		return true
	default:
		return false
	}
}

// isGlobalDockerRuntimeEntry reports whether a global runtime entry strictly
// targets the Docker runtime (explicit type "docker", or implicit map key
// "docker" when type is omitted).
func isGlobalDockerRuntimeEntry(name string, rt config.V1RuntimeConfig) bool {
	t := rt.Type
	if t == "" {
		t = name
	}
	return t == "docker"
}

// isGlobalDockerRuntimeEntryFold reports whether a global runtime entry
// targets Docker using trimmed, case-insensitive matching. Used only on the
// fail-closed scan of resolveOperatorHardened (where Hardened is true) so a
// non-canonical global hardened entry still protects fallback paths without
// letting a non-canonical unhardened entry opt out of hardening.
func isGlobalDockerRuntimeEntryFold(name string, rt config.V1RuntimeConfig) bool {
	t := strings.TrimSpace(rt.Type)
	if t == "" {
		t = strings.TrimSpace(name)
	}
	return strings.EqualFold(t, "docker")
}

// ResolveOperatorHardened returns whether the resolved Docker runtime must run
// in hardened mode, strictly from operator-configured global settings or the
// Hub DB overlay (excluding embedded defaults and retained built-ins), never
// from a project's .scion/settings.yaml.
//
// If entryName matches a Docker runtime entry explicitly configured by the
// operator, that entry's Hardened setting applies so operators can define both
// hardened and non-hardened Docker runtime entries explicitly. Otherwise
// (empty entryName from direct/auto-detected selection, a project-only runtime
// alias absent from operator settings, an entry inherited only from embedded
// defaults or retained built-ins, or a project entry that redefines a
// non-Docker global entry such as kubernetes/podman/container as type: docker),
// if any operator-defined Docker runtime entry enables hardened: true, this
// fails closed to true so an untrusted project cannot downgrade
// operator-enforced hardening. Returns an error if operator settings cannot be
// loaded.
func ResolveOperatorHardened(entryName string) (bool, error) {
	runtimes, err := config.LoadExplicitOperatorRuntimes()
	if err != nil {
		return false, fmt.Errorf("resolving operator hardened Docker policy: %w", err)
	}
	if entryName != "" {
		if rt, ok := runtimes[entryName]; ok && isGlobalDockerRuntimeEntry(entryName, rt) {
			return rt.Hardened, nil
		}
	}
	for name, rt := range runtimes {
		if rt.Hardened && isGlobalDockerRuntimeEntryFold(name, rt) {
			return true, nil
		}
	}
	return false, nil
}

// applyKubernetesRuntimeConfig applies rtConfig's Kubernetes-specific fields
// to rt: the namespace override, GKE mode (explicit or auto-detected),
// cross-namespace listing, and the runtime-level default PriorityClassName
// (settings runtimes.<name>.priority_class_name; see KubernetesRuntime.PriorityClassName
// and buildPod for how a template/agent-config value can override it).
// isGKE is the already-computed auto-detection result from the constructed
// client, passed as a plain bool so this function has no cluster dependency
// and can be unit-tested without a real or fake Kubernetes client.
func applyKubernetesRuntimeConfig(rt *KubernetesRuntime, rtConfig config.V1RuntimeConfig, isGKE bool) {
	if rtConfig.Namespace != "" {
		rt.DefaultNamespace = rtConfig.Namespace
	}
	rt.GKEMode = rtConfig.GKE
	if !rt.GKEMode && isGKE {
		rt.GKEAutoDetected = true
		util.Debugf("GetRuntime: auto-detected GKE cluster, enabling Autopilot scheduling tolerance")
	}
	rt.ListAllNamespaces = rtConfig.ListAllNamespaces
	if len(rtConfig.AllowedNamespaces) > 0 {
		rt.AllowedNamespaces = slices.Clone(rtConfig.AllowedNamespaces)
	}
	rt.PriorityClassName = rtConfig.PriorityClassName
}

func findPodmanNonStandardPath() string {
	for _, p := range []string{
		"/opt/podman/bin/podman",
		"/usr/local/bin/podman",
		"/usr/bin/podman",
	} {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return ""
}

type ErrorRuntime struct {
	Err error
}

func (e *ErrorRuntime) Name() string {
	return "error"
}

func (e *ErrorRuntime) ExecUser() string {
	return "scion"
}

func (e *ErrorRuntime) Run(ctx context.Context, config RunConfig) (string, error) {
	return "", e.Err
}

func (e *ErrorRuntime) Stop(ctx context.Context, ref RunRef) error {
	return e.Err
}

func (e *ErrorRuntime) Delete(ctx context.Context, ref RunRef) error {
	return e.Err
}

func (e *ErrorRuntime) List(ctx context.Context, labelFilter map[string]string) ([]api.AgentInfo, error) {
	return nil, e.Err
}

func (e *ErrorRuntime) GetLogs(ctx context.Context, id string) (string, error) {
	return "", e.Err
}

func (e *ErrorRuntime) Attach(ctx context.Context, id string) error {
	return e.Err
}

func (e *ErrorRuntime) ImageExists(ctx context.Context, image string) (bool, error) {
	return false, e.Err
}

func (e *ErrorRuntime) ImageID(ctx context.Context, image string) (string, error) {
	return "", e.Err
}

func (e *ErrorRuntime) RemoveImage(ctx context.Context, image string) error {
	return e.Err
}

func (e *ErrorRuntime) PullImage(ctx context.Context, image string) error {
	return e.Err
}

func (e *ErrorRuntime) Exec(ctx context.Context, id string, cmd []string) (string, error) {
	return "", e.Err
}

func (e *ErrorRuntime) ExecWithStdin(ctx context.Context, id string, cmd []string, stdin io.Reader) (string, error) {
	return "", e.Err
}

func (e *ErrorRuntime) GetWorkspacePath(ctx context.Context, id string) (string, error) {
	return "", e.Err
}
