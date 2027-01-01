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

package api

import (
	"context"
	"fmt"
	"log/slog"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/firewallpolicy"
)

// ParseDuration strictly parses a non-negative Go duration string with no
// silent whitespace trimming. An empty string returns (0, nil) meaning
// unset/no limit; "0" and zero-valued durations (e.g. "0s") also return
// (0, nil) meaning an explicit no-limit. Negative, whitespace-padded,
// whitespace-only, and malformed strings return a non-nil error.
func ParseDuration(s string) (time.Duration, error) {
	if s == "" {
		return 0, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, fmt.Errorf("invalid duration %q: %w", s, err)
	}
	if d < 0 {
		return 0, fmt.Errorf("invalid duration %q: must be non-negative", s)
	}
	return d, nil
}

// ServiceSpec defines a sidecar process to run alongside the main harness.
type ServiceSpec struct {
	Name       string            `json:"name" yaml:"name"`
	Command    []string          `json:"command" yaml:"command"`
	Restart    string            `json:"restart,omitempty" yaml:"restart,omitempty"`
	Env        map[string]string `json:"env,omitempty" yaml:"env,omitempty"`
	ReadyCheck *ReadyCheck       `json:"ready_check,omitempty" yaml:"ready_check,omitempty"`
}

// ReadyCheck defines a readiness gate for a service.
type ReadyCheck struct {
	Type    string `json:"type" yaml:"type"`       // "tcp", "http", "delay"
	Target  string `json:"target" yaml:"target"`   // "localhost:9222", "http://localhost:8080/health", "3s"
	Timeout string `json:"timeout" yaml:"timeout"` // max wait before giving up
}

// MCPTransport identifies the transport protocol an MCP server uses.
type MCPTransport string

const (
	MCPTransportStdio          MCPTransport = "stdio"
	MCPTransportSSE            MCPTransport = "sse"
	MCPTransportStreamableHTTP MCPTransport = "streamable-http"
)

// MCPScope identifies whether an MCP server is registered globally or per-project
// in the harness's native config. Harnesses that do not distinguish project
// scope (Gemini, OpenCode) treat "project" as "global".
type MCPScope string

const (
	MCPScopeGlobal  MCPScope = "global"
	MCPScopeProject MCPScope = "project"
)

// MCPServerConfig is the universal, harness-agnostic MCP server description.
// Template authors define MCP servers once in scion-agent.yaml's mcp_servers
// block; the container-side provisioner translates this into each harness's
// native format (.claude.json, .gemini/settings.json, opencode.json, etc.).
type MCPServerConfig struct {
	Transport MCPTransport      `json:"transport" yaml:"transport"`
	Command   string            `json:"command,omitempty" yaml:"command,omitempty"`
	Args      []string          `json:"args,omitempty" yaml:"args,omitempty"`
	Env       map[string]string `json:"env,omitempty" yaml:"env,omitempty"`
	URL       string            `json:"url,omitempty" yaml:"url,omitempty"`
	Headers   map[string]string `json:"headers,omitempty" yaml:"headers,omitempty"`
	Scope     MCPScope          `json:"scope,omitempty" yaml:"scope,omitempty"`
	Disabled  bool              `json:"disabled,omitempty" yaml:"disabled,omitempty"`
}

// ValidateMCPServers validates an MCP server map per the rules in
// .design/template-mcp-servers.md.
func ValidateMCPServers(servers map[string]MCPServerConfig) error {
	for name, srv := range servers {
		if name == "" {
			return fmt.Errorf("mcp_servers: empty server name")
		}
		if !isValidMCPName(name) {
			return fmt.Errorf("mcp_servers[%q]: invalid name (must be alphanumeric with hyphens or underscores)", name)
		}
		switch srv.Transport {
		case MCPTransportStdio:
			if srv.Command == "" {
				return fmt.Errorf("mcp_servers[%q]: transport %q requires command", name, srv.Transport)
			}
			if srv.URL != "" {
				return fmt.Errorf("mcp_servers[%q]: transport %q does not allow url", name, srv.Transport)
			}
			if len(srv.Headers) > 0 {
				return fmt.Errorf("mcp_servers[%q]: transport %q does not allow headers", name, srv.Transport)
			}
		case MCPTransportSSE, MCPTransportStreamableHTTP:
			if srv.URL == "" {
				return fmt.Errorf("mcp_servers[%q]: transport %q requires url", name, srv.Transport)
			}
			if srv.Command != "" {
				return fmt.Errorf("mcp_servers[%q]: transport %q does not allow command", name, srv.Transport)
			}
			if len(srv.Args) > 0 {
				return fmt.Errorf("mcp_servers[%q]: transport %q does not allow args", name, srv.Transport)
			}
			if len(srv.Env) > 0 {
				return fmt.Errorf("mcp_servers[%q]: transport %q does not allow env", name, srv.Transport)
			}
		case "":
			return fmt.Errorf("mcp_servers[%q]: missing required field: transport", name)
		default:
			return fmt.Errorf("mcp_servers[%q]: invalid transport %q (must be %q, %q, or %q)",
				name, srv.Transport, MCPTransportStdio, MCPTransportSSE, MCPTransportStreamableHTTP)
		}
		switch srv.Scope {
		case "", MCPScopeGlobal, MCPScopeProject:
			// valid (empty defaults to global at provisioning time)
		default:
			return fmt.Errorf("mcp_servers[%q]: invalid scope %q (must be %q or %q)",
				name, srv.Scope, MCPScopeGlobal, MCPScopeProject)
		}
	}
	return nil
}

// isValidMCPName accepts alphanumeric names with optional hyphens or underscores
// (no leading/trailing punctuation). Mirrors slug rules used elsewhere but
// permits underscores too, since MCP server names commonly use them.
func isValidMCPName(s string) bool {
	if s == "" {
		return false
	}
	for i, c := range s {
		switch {
		case c >= 'a' && c <= 'z':
		case c >= 'A' && c <= 'Z':
		case c >= '0' && c <= '9':
		case (c == '-' || c == '_') && i > 0 && i < len(s)-1:
		default:
			return false
		}
	}
	return true
}

// ValidateServices validates a slice of ServiceSpec entries.
func ValidateServices(services []ServiceSpec) error {
	seen := make(map[string]bool, len(services))
	for i, svc := range services {
		if svc.Name == "" {
			return fmt.Errorf("services[%d]: missing required field: name", i)
		}
		if seen[svc.Name] {
			return fmt.Errorf("services[%d]: duplicate service name: %q", i, svc.Name)
		}
		seen[svc.Name] = true

		if len(svc.Command) == 0 {
			return fmt.Errorf("services[%d] (%s): missing required field: command", i, svc.Name)
		}

		switch svc.Restart {
		case "", "no", "on-failure", "always":
			// valid
		default:
			return fmt.Errorf("services[%d] (%s): invalid restart policy: %q (must be \"no\", \"on-failure\", or \"always\")", i, svc.Name, svc.Restart)
		}

		if svc.ReadyCheck != nil {
			switch svc.ReadyCheck.Type {
			case "tcp", "http", "delay":
				// valid
			default:
				return fmt.Errorf("services[%d] (%s): invalid ready_check type: %q (must be \"tcp\", \"http\", or \"delay\")", i, svc.Name, svc.ReadyCheck.Type)
			}
			if svc.ReadyCheck.Target == "" {
				return fmt.Errorf("services[%d] (%s): ready_check missing required field: target", i, svc.Name)
			}
			if svc.ReadyCheck.Timeout == "" {
				return fmt.Errorf("services[%d] (%s): ready_check missing required field: timeout", i, svc.Name)
			}
		}
	}
	return nil
}

// AgentGCPIdentity is the GCP identity applied to an agent, as shown by
// scion list --format json.
type AgentGCPIdentity struct {
	// Mode is the metadata mode: "block", "passthrough" or "assign".
	Mode string `json:"mode"`
	// ServiceAccountID is the registered service account, set for "assign".
	ServiceAccountID string `json:"serviceAccountId,omitempty"`
	// ServiceAccountEmail is the service account email, set for "assign".
	ServiceAccountEmail string `json:"serviceAccountEmail,omitempty"`
	// DisplayName is the registered service account's display name, when
	// the caller can read the registration. Empty otherwise.
	DisplayName string `json:"displayName,omitempty"`
}

type AgentK8sMetadata struct {
	Cluster   string `json:"cluster"`
	Namespace string `json:"namespace"`
	PodName   string `json:"podName"`
	SyncedAt  string `json:"syncedAt,omitempty"`
	// UID is the pod's Kubernetes-assigned unique identifier, distinct from
	// PodName. Populated by KubernetesRuntime.List when available; empty for
	// any other backend, or for a Kubernetes pod fetched through a path
	// that does not set it.
	UID string `json:"uid,omitempty"`
}

// AgentKubernetesIdentity holds the broker-resolved Kubernetes pod identity
// reported at launch for an agent running on a Kubernetes runtime.
// Display-only; treated as untrusted broker input and never used for authorization.
type AgentKubernetesIdentity struct {
	Namespace          string `json:"namespace,omitempty"`
	ServiceAccountName string `json:"serviceAccountName,omitempty"`
	GCPServiceAccount  string `json:"gcpServiceAccount,omitempty"`
	MetadataMode       string `json:"metadataMode,omitempty"`
}

// Clone returns a shallow copy of id, or nil when id is nil.
func (id *AgentKubernetesIdentity) Clone() *AgentKubernetesIdentity {
	if id == nil {
		return nil
	}
	cp := *id
	return &cp
}

// SharedDir defines a project-level shared directory available to all agents.
type SharedDir struct {
	Name        string `json:"name" yaml:"name" koanf:"name"`
	ReadOnly    bool   `json:"read_only,omitempty" yaml:"read_only,omitempty" koanf:"read_only"`
	InWorkspace bool   `json:"in_workspace,omitempty" yaml:"in_workspace,omitempty" koanf:"in_workspace"`
}

// ValidateSharedDirs validates a slice of SharedDir entries.
func ValidateSharedDirs(dirs []SharedDir) error {
	seen := make(map[string]bool, len(dirs))
	for i, d := range dirs {
		if d.Name == "" {
			return fmt.Errorf("shared_dirs[%d]: missing required field: name", i)
		}
		if !isValidSlug(d.Name) {
			return fmt.Errorf("shared_dirs[%d]: invalid name %q (must be lowercase alphanumeric with hyphens, e.g. \"build-cache\")", i, d.Name)
		}
		if seen[d.Name] {
			return fmt.Errorf("shared_dirs[%d]: duplicate name %q", i, d.Name)
		}
		seen[d.Name] = true
	}
	return nil
}

// isValidSlug checks that a name is a valid slug: lowercase alphanumeric with hyphens,
// starting and ending with alphanumeric, at least 1 character.
func isValidSlug(s string) bool {
	if len(s) == 0 {
		return false
	}
	for i, c := range s {
		if c >= 'a' && c <= 'z' || c >= '0' && c <= '9' {
			continue
		}
		if c == '-' && i > 0 && i < len(s)-1 {
			continue
		}
		return false
	}
	return true
}

type VolumeMount struct {
	Source   string `json:"source" yaml:"source" koanf:"source"`
	Target   string `json:"target" yaml:"target" koanf:"target"`
	ReadOnly bool   `json:"read_only,omitempty" yaml:"read_only,omitempty" koanf:"read_only"`
	// Type discriminates the volume kind:
	//   "local" (default)   — host bind mount; requires Source.
	//   "gcs"               — GCS FUSE mount; requires Bucket.
	//   "nfs"               — literal NFS protocol mount; requires Server, Source.
	//   "cloudrun-volume"   — Cloud Run managed volume; requires VolumeName.
	//   "gke-shared-volume" — GKE-provided shared volume (e.g. Filestore CSI PVC); requires VolumeName.
	//   "image"             — Kubernetes read-only OCI image volume (KEP-4639); decoded ReadOnly defaults to true.
	Type       string `json:"type,omitempty" yaml:"type,omitempty" koanf:"type"`
	Bucket     string `json:"bucket,omitempty" yaml:"bucket,omitempty" koanf:"bucket"`                // GCS bucket name
	Prefix     string `json:"prefix,omitempty" yaml:"prefix,omitempty" koanf:"prefix"`                // GCS object prefix
	Mode       string `json:"mode,omitempty" yaml:"mode,omitempty" koanf:"mode"`                      // Mount options
	Server     string `json:"server,omitempty" yaml:"server,omitempty" koanf:"server"`                // NFS: server host/IP
	VolumeName string `json:"volume_name,omitempty" yaml:"volume_name,omitempty" koanf:"volume_name"` // Cloud Run / GKE volume name
	PullPolicy string `json:"pull_policy,omitempty" yaml:"pull_policy,omitempty" koanf:"pull_policy"` // Image: inherits container policy if omitted
}

// IsOCIImage matches the runtime discriminator without rewriting the volume.
func (v VolumeMount) IsOCIImage() bool {
	return strings.ToLower(strings.TrimSpace(v.Type)) == "image"
}

// Validate checks that a VolumeMount has the required fields and valid values.
func (v VolumeMount) Validate() error {
	if v.Target == "" {
		return fmt.Errorf("volume mount missing required field: target")
	}

	if v.IsOCIImage() {
		return validateOCIImageVolumeMount(v)
	}
	if v.PullPolicy != "" {
		return fmt.Errorf("volume mount for target %q sets pull_policy, which is only supported for type \"image\"", v.Target)
	}

	switch strings.ToLower(v.Type) {
	case "", "local":
		if v.Source == "" {
			return fmt.Errorf("local volume mount for target %q missing required field: source", v.Target)
		}
	case "gcs":
		if v.Bucket == "" {
			return fmt.Errorf("GCS volume mount for target %q missing required field: bucket", v.Target)
		}
	case "nfs":
		if v.Server == "" {
			return fmt.Errorf("NFS volume mount for target %q missing required field: server", v.Target)
		}
		if v.Source == "" {
			return fmt.Errorf("NFS volume mount for target %q missing required field: source (server export path)", v.Target)
		}
	case "cloudrun-volume":
		if v.VolumeName == "" {
			return fmt.Errorf("cloudrun-volume mount for target %q missing required field: volume_name", v.Target)
		}
	case "gke-shared-volume":
		if v.VolumeName == "" {
			return fmt.Errorf("gke-shared-volume mount for target %q missing required field: volume_name", v.Target)
		}
	default:
		return fmt.Errorf("volume mount for target %q has invalid type %q (must be \"local\", \"gcs\", \"nfs\", \"cloudrun-volume\", \"gke-shared-volume\", or \"image\")", v.Target, v.Type)
	}

	return nil
}

// Matches the OCI reference pattern in the v1 JSON schemas.
var ociImageVolumeSource = regexp.MustCompile(
	`^((localhost(:[0-9]+)?|[A-Za-z0-9]+([.-][A-Za-z0-9]+)*:[0-9]+|[A-Za-z0-9]+(-[A-Za-z0-9]+)*(\.[A-Za-z0-9]+(-[A-Za-z0-9]+)*)+(:[0-9]+)?)/)?` +
		`[a-z0-9]+(([/._]|__|-+)[a-z0-9]+)*` +
		`(:[A-Za-z0-9_][A-Za-z0-9_.-]{0,127})?(@sha256:[a-f0-9]{64})?$`)

func validateOCIImageVolumeMount(v VolumeMount) error {
	if strings.TrimSpace(v.Source) == "" {
		return fmt.Errorf("image volume mount for target %q missing required field: source (OCI image reference)", v.Target)
	}
	if !ociImageVolumeSource.MatchString(v.Source) {
		return fmt.Errorf("image volume mount for target %q has invalid source: expected an image name with optional tag and optional @sha256:<64 lowercase hex digits>; must not contain whitespace or control characters", v.Target)
	}
	if strings.IndexFunc(v.Target, unicode.IsControl) >= 0 {
		return fmt.Errorf("image volume mount target %q must not contain control characters", v.Target)
	}
	if !path.IsAbs(v.Target) {
		return fmt.Errorf("image volume mount target %q must be an absolute path", v.Target)
	}
	if slices.Contains(strings.Split(v.Target, "/"), "..") {
		return fmt.Errorf("image volume mount target %q must not contain \"..\" segments", v.Target)
	}
	cleanTarget := path.Clean(v.Target)
	if cleanTarget == "/" {
		return fmt.Errorf("image volume mount target %q cannot mount at filesystem root", v.Target)
	}
	if cleanTarget == "/workspace" {
		return fmt.Errorf("image volume mount target %q cannot mount at /workspace", v.Target)
	}
	if !v.ReadOnly {
		return fmt.Errorf("image volume mount for target %q must set read_only: true (Kubernetes OCI image volumes are always read-only)", v.Target)
	}
	switch v.PullPolicy {
	case "", "Always", "IfNotPresent", "Never":
	default:
		return fmt.Errorf("image volume mount for target %q has invalid pull_policy %q (must be \"Always\", \"IfNotPresent\", or \"Never\")", v.Target, v.PullPolicy)
	}
	return nil
}

// validMessageModesOrder lists the agent message modes in canonical order.
// They match the hub's store.MessageModes() (TestValidateMessageMode_MatchesStore pins that).
var validMessageModesOrder = []string{
	"none", "owner", "direct", "tree", "project", "hub",
}

// retiredMessageModeHints maps retired message mode names to their replacements
// for actionable error messages. Retired names are never accepted as aliases.
var retiredMessageModeHints = map[string]string{
	"lineage": "owner",
	"branch":  "direct",
}

// ValidMessageModes returns a copy of the valid agent message modes in canonical order.
func ValidMessageModes() []string {
	out := make([]string, len(validMessageModesOrder))
	copy(out, validMessageModesOrder)
	return out
}

// RetiredMessageModeHint reports whether mode is a retired message mode name
// and returns its replacement identifier.
func RetiredMessageModeHint(mode string) (string, bool) {
	repl, ok := retiredMessageModeHints[mode]
	return repl, ok
}

// ValidateMessageMode returns an error when mode is set and is not one of the
// six agent message modes. An empty mode is valid (unset).
func ValidateMessageMode(mode string) error {
	if mode == "" {
		return nil
	}
	if !slices.Contains(validMessageModesOrder, mode) {
		if repl, retired := RetiredMessageModeHint(mode); retired {
			return fmt.Errorf("invalid message_mode %q (%q was renamed to %q): must be one of %s",
				mode, mode, repl, strings.Join(validMessageModesOrder, ", "))
		}
		return fmt.Errorf("invalid message_mode %q: must be one of %s",
			mode, strings.Join(validMessageModesOrder, ", "))
	}
	return nil
}

// ValidateVolumes validates a slice of VolumeMount entries.
func ValidateVolumes(volumes []VolumeMount) error {
	for i, v := range volumes {
		if err := v.Validate(); err != nil {
			return fmt.Errorf("volumes[%d]: %w", i, err)
		}
	}
	return nil
}

type KubernetesConfig struct {
	Context            string `json:"context,omitempty" yaml:"context,omitempty"`
	Namespace          string `json:"namespace,omitempty" yaml:"namespace,omitempty"`
	RuntimeClassName   string `json:"runtimeClassName,omitempty" yaml:"runtimeClassName,omitempty"`
	ServiceAccountName string `json:"serviceAccountName,omitempty" yaml:"serviceAccountName,omitempty"` // For Workload Identity
	// PriorityClassName sets spec.priorityClassName on the agent pod. Must
	// name a PriorityClass that already exists on the cluster — Scion does
	// not create one. Validated as a DNS-1123 subdomain. Unset means today's
	// behaviour (no priorityClassName, so the pod schedules at priority 0
	// and is an ordinary preemption target). Overrides the runtime-level
	// default set by runtimes.<name>.priority_class_name, if any.
	PriorityClassName     string            `json:"priorityClassName,omitempty" yaml:"priorityClassName,omitempty"`
	Resources             *K8sResources     `json:"resources,omitempty" yaml:"resources,omitempty"`
	NodeSelector          map[string]string `json:"nodeSelector,omitempty" yaml:"nodeSelector,omitempty"`
	Tolerations           []K8sToleration   `json:"tolerations,omitempty" yaml:"tolerations,omitempty"`
	ImagePullPolicy       string            `json:"imagePullPolicy,omitempty" yaml:"imagePullPolicy,omitempty"`                   // Always, IfNotPresent, Never
	SharedDirStorageClass string            `json:"shared_dir_storage_class,omitempty" yaml:"shared_dir_storage_class,omitempty"` // Storage class for shared dir PVCs (must support RWX)
	SharedDirSize         string            `json:"shared_dir_size,omitempty" yaml:"shared_dir_size,omitempty"`                   // Default size per shared dir PVC (e.g. "10Gi")
	// SafeToEvict, when explicitly false, adds the
	// cluster-autoscaler.kubernetes.io/safe-to-evict: "false" annotation to
	// the agent pod. On GKE Autopilot this requests extended run duration;
	// on other clusters it stops the cluster autoscaler from scaling the
	// node down while the pod runs. Only false has an effect: nil and true
	// both leave the pod unannotated. Overrides the profile's and the
	// runtime entry's safe_to_evict, if any. Ignored on non-Kubernetes
	// runtimes.
	SafeToEvict *bool `json:"safeToEvict,omitempty" yaml:"safeToEvict,omitempty"`
}

// SubstrateConfig holds Substrate-specific template or agent configuration.
type SubstrateConfig struct {
	// SourceTag names an existing Substrate Tag to fork the actor from instead
	// of booting from the blank ActorTemplate golden snapshot. Accepts either a
	// short tag name ("warm-main") resolved in the project's own atespace, or a
	// cross-atespace reference ("<atespace>/<tag>") pointing to a published
	// (TAG_SCOPE_PUBLISHED) tag. Ignored on non-Substrate runtimes and on
	// resume.
	SourceTag string `json:"source_tag,omitempty" yaml:"source_tag,omitempty"`
}

// K8sToleration mirrors corev1.Toleration for use in agent configuration
// without requiring Kubernetes API imports in config consumers.
type K8sToleration struct {
	Key      string `json:"key,omitempty" yaml:"key,omitempty" koanf:"key"`
	Operator string `json:"operator,omitempty" yaml:"operator,omitempty" koanf:"operator"` // Exists or Equal
	Value    string `json:"value,omitempty" yaml:"value,omitempty" koanf:"value"`
	Effect   string `json:"effect,omitempty" yaml:"effect,omitempty" koanf:"effect"` // NoSchedule, PreferNoSchedule, NoExecute
}

type K8sResources struct {
	Requests map[string]string `json:"requests,omitempty" yaml:"requests,omitempty"`
	Limits   map[string]string `json:"limits,omitempty" yaml:"limits,omitempty"`
}

// ResourceSpec defines compute resource requirements for an agent container.
// It follows Kubernetes resource model conventions.
type ResourceSpec struct {
	Requests ResourceList `json:"requests,omitempty" yaml:"requests,omitempty" koanf:"requests"`
	Limits   ResourceList `json:"limits,omitempty" yaml:"limits,omitempty" koanf:"limits"`
	Disk     string       `json:"disk,omitempty" yaml:"disk,omitempty" koanf:"disk"`
}

// ResourceList is a set of resource name/quantity pairs.
type ResourceList struct {
	CPU    string `json:"cpu,omitempty" yaml:"cpu,omitempty" koanf:"cpu"`
	Memory string `json:"memory,omitempty" yaml:"memory,omitempty" koanf:"memory"`
}

// AgentHubConfig holds hub connection settings that can be specified per-agent
// or per-template in scion-agent.yaml. When set, these take highest priority
// for the agent's hub endpoint, overriding project settings and server config.
type AgentHubConfig struct {
	Endpoint string `json:"endpoint,omitempty" yaml:"endpoint,omitempty"`
}

// TelemetryConfig holds telemetry/observability settings at the agent/template level.
// These are merged with settings-level telemetry config (last write wins).
type TelemetryConfig struct {
	Enabled   *bool                     `json:"enabled,omitempty" yaml:"enabled,omitempty"`
	Cloud     *TelemetryCloudConfig     `json:"cloud,omitempty" yaml:"cloud,omitempty"`
	Hub       *TelemetryHubConfig       `json:"hub,omitempty" yaml:"hub,omitempty"`
	Local     *TelemetryLocalConfig     `json:"local,omitempty" yaml:"local,omitempty"`
	Filter    *TelemetryFilterConfig    `json:"filter,omitempty" yaml:"filter,omitempty"`
	Retention *TelemetryRetentionConfig `json:"retention,omitempty" yaml:"retention,omitempty"`
	Resource  map[string]string         `json:"resource,omitempty" yaml:"resource,omitempty"`
}

// TelemetryRetentionConfig holds Hub DB usage-ledger retention settings.
// Pointer *int fields distinguish unset (use compiled default) from explicit 0
// (opt-in unlimited retention). Consumed only by the Hub; not emitted to agent
// container environment variables by TelemetryConfigToEnv.
type TelemetryRetentionConfig struct {
	UsageEventsDays   *int   `json:"usage_events_days,omitempty" yaml:"usage_events_days,omitempty"`
	HourlyRollupsDays *int   `json:"hourly_rollups_days,omitempty" yaml:"hourly_rollups_days,omitempty"`
	DailyRollupsDays  *int   `json:"daily_rollups_days,omitempty" yaml:"daily_rollups_days,omitempty"`
	ScopeCountersDays *int   `json:"scope_counters_days,omitempty" yaml:"scope_counters_days,omitempty"`
	GroupRollupsDays  *int   `json:"group_rollups_days,omitempty" yaml:"group_rollups_days,omitempty"`
	BudgetStateDays   *int   `json:"budget_state_days,omitempty" yaml:"budget_state_days,omitempty"`
	MeterHealthDays   *int   `json:"meter_health_days,omitempty" yaml:"meter_health_days,omitempty"`
	SweepInterval     string `json:"sweep_interval,omitempty" yaml:"sweep_interval,omitempty"`
	BatchSize         *int   `json:"batch_size,omitempty" yaml:"batch_size,omitempty"`
}

// TelemetryCloudConfig holds cloud OTLP forwarding settings.
type TelemetryCloudConfig struct {
	Enabled      *bool             `json:"enabled,omitempty" yaml:"enabled,omitempty"`
	Endpoint     string            `json:"endpoint,omitempty" yaml:"endpoint,omitempty"`
	Protocol     string            `json:"protocol,omitempty" yaml:"protocol,omitempty"`
	Headers      map[string]string `json:"headers,omitempty" yaml:"headers,omitempty"`
	TLS          *TelemetryTLS     `json:"tls,omitempty" yaml:"tls,omitempty"`
	Batch        *TelemetryBatch   `json:"batch,omitempty" yaml:"batch,omitempty"`
	Provider     string            `json:"provider,omitempty" yaml:"provider,omitempty"`
	GCPProjectID *string           `json:"gcp_project_id,omitempty" yaml:"gcp_project_id,omitempty"`
	CloudLogging *bool             `json:"cloud_logging,omitempty" yaml:"cloud_logging,omitempty"`
	// Logs is a log-only OTLP destination for the agents' logs, which takes
	// the logs in place of the destination above.
	Logs *TelemetryLogs `json:"logs,omitempty" yaml:"logs,omitempty"`
}

// TelemetryLogs is a log-only OTLP destination for the agents' logs, such as
// Grafana Loki.
type TelemetryLogs struct {
	Endpoint string            `json:"endpoint,omitempty" yaml:"endpoint,omitempty"`
	Protocol string            `json:"protocol,omitempty" yaml:"protocol,omitempty"`
	Headers  map[string]string `json:"headers,omitempty" yaml:"headers,omitempty"`
	Insecure *bool             `json:"insecure,omitempty" yaml:"insecure,omitempty"`
}

// TelemetryTLS holds TLS settings for OTLP export.
type TelemetryTLS struct {
	Enabled            *bool  `json:"enabled,omitempty" yaml:"enabled,omitempty"`
	InsecureSkipVerify *bool  `json:"insecure_skip_verify,omitempty" yaml:"insecure_skip_verify,omitempty"`
	CAFile             string `json:"ca_file,omitempty" yaml:"ca_file,omitempty"`
	// CertFile and KeyFile are paths, inside the agent container, to a
	// PEM-encoded client certificate and key for OTLP mTLS. Set both or neither.
	CertFile string `json:"cert_file,omitempty" yaml:"cert_file,omitempty"`
	KeyFile  string `json:"key_file,omitempty" yaml:"key_file,omitempty"`
}

// TelemetryBatch holds batch export settings.
type TelemetryBatch struct {
	MaxSize int    `json:"max_size,omitempty" yaml:"max_size,omitempty"`
	Timeout string `json:"timeout,omitempty" yaml:"timeout,omitempty"`
}

// TelemetryHubConfig holds Hub telemetry reporting settings.
type TelemetryHubConfig struct {
	Enabled        *bool  `json:"enabled,omitempty" yaml:"enabled,omitempty"`
	ReportInterval string `json:"report_interval,omitempty" yaml:"report_interval,omitempty"`
}

// TelemetryLocalConfig holds local debug telemetry output settings. The keys
// are accepted so existing configs still load, but no component reads them
// (ptone/scion#4103).
type TelemetryLocalConfig struct {
	Enabled *bool  `json:"enabled,omitempty" yaml:"enabled,omitempty"`
	File    string `json:"file,omitempty" yaml:"file,omitempty"`
	Console *bool  `json:"console,omitempty" yaml:"console,omitempty"`
}

// TelemetryFilterConfig holds event filtering and sampling settings.
// RespectDebugMode is accepted but not read (ptone/scion#4103).
type TelemetryFilterConfig struct {
	Enabled          *bool                      `json:"enabled,omitempty" yaml:"enabled,omitempty"`
	RespectDebugMode *bool                      `json:"respect_debug_mode,omitempty" yaml:"respect_debug_mode,omitempty"`
	Events           *TelemetryEventsConfig     `json:"events,omitempty" yaml:"events,omitempty"`
	Attributes       *TelemetryAttributesConfig `json:"attributes,omitempty" yaml:"attributes,omitempty"`
	Sampling         *TelemetrySamplingConfig   `json:"sampling,omitempty" yaml:"sampling,omitempty"`
}

// TelemetryEventsConfig holds event include/exclude lists.
type TelemetryEventsConfig struct {
	Include []string `json:"include,omitempty" yaml:"include,omitempty"`
	Exclude []string `json:"exclude,omitempty" yaml:"exclude,omitempty"`
}

// TelemetryAttributesConfig holds attribute redaction and hashing lists.
type TelemetryAttributesConfig struct {
	Redact []string `json:"redact,omitempty" yaml:"redact,omitempty"`
	Hash   []string `json:"hash,omitempty" yaml:"hash,omitempty"`
}

// TelemetrySamplingConfig holds sampling rate settings.
type TelemetrySamplingConfig struct {
	Default *float64           `json:"default,omitempty" yaml:"default,omitempty"`
	Rates   map[string]float64 `json:"rates,omitempty" yaml:"rates,omitempty"`
}

type ScionConfig struct {
	Harness       string            `json:"harness,omitempty" yaml:"harness,omitempty"`
	HarnessConfig string            `json:"harness_config,omitempty" yaml:"harness_config,omitempty"`
	ConfigDir     string            `json:"config_dir,omitempty" yaml:"config_dir,omitempty"`
	Env           map[string]string `json:"env,omitempty" yaml:"env,omitempty"`
	Volumes       []VolumeMount     `json:"volumes,omitempty" yaml:"volumes,omitempty"`
	Detached      *bool             `json:"detached" yaml:"detached"`
	CommandArgs   []string          `json:"command_args,omitempty" yaml:"command_args,omitempty"`
	TaskFlag      string            `json:"task_flag,omitempty" yaml:"task_flag,omitempty"`
	Model         string            `json:"model,omitempty" yaml:"model,omitempty"`
	ThinkingLevel *int              `json:"thinking_level,omitempty" yaml:"thinking_level,omitempty"`
	// MessageMode is the template's initial message mode for agents created
	// from it (none, lineage, branch, project, hub; see ValidateMessageMode).
	// A job key: only the hub reads it, from the template's AgentConfig
	// snapshot, when an agent is created without an explicit mode
	// (ptone/scion#4222).
	MessageMode string `json:"message_mode,omitempty" yaml:"message_mode,omitempty"`
	// GitIdentity configures structured git commit attribution for agents
	// created from this template ("default", "custom", or "delegator").
	// Overrides project-level git_identity; explicit GIT_AUTHOR_* /
	// GIT_COMMITTER_* env vars still take precedence.
	GitIdentity      *GitIdentityConfig `json:"git_identity,omitempty" yaml:"git_identity,omitempty"`
	Kubernetes       *KubernetesConfig  `json:"kubernetes,omitempty" yaml:"kubernetes,omitempty"`
	Substrate        *SubstrateConfig   `json:"substrate,omitempty" yaml:"substrate,omitempty"`
	AuthSelectedType string             `json:"auth_selectedType,omitempty" yaml:"auth_selectedType,omitempty"`
	Resources        *ResourceSpec      `json:"resources,omitempty" yaml:"resources,omitempty"`
	Image            string             `json:"image,omitempty" yaml:"image,omitempty"`
	Services         []ServiceSpec      `json:"services,omitempty" yaml:"services,omitempty"`
	// MCPServers is the universal MCP server map. Keys are server names; values
	// are the transport-agnostic config translated by each harness's
	// container-side provisioner into native format.
	MCPServers    map[string]MCPServerConfig `json:"mcp_servers,omitempty" yaml:"mcp_servers,omitempty"`
	MaxTurns      *int                       `json:"max_turns,omitempty" yaml:"max_turns,omitempty"`             // nil inherits, 0 is no limit (limits.go)
	MaxModelCalls *int                       `json:"max_model_calls,omitempty" yaml:"max_model_calls,omitempty"` // nil inherits, 0 is no limit (limits.go)
	MaxDuration   string                     `json:"max_duration,omitempty" yaml:"max_duration,omitempty"`
	Hub           *AgentHubConfig            `json:"hub,omitempty" yaml:"hub,omitempty"`
	Telemetry     *TelemetryConfig           `json:"telemetry,omitempty" yaml:"telemetry,omitempty"`

	// Persistence is the agent's environment lifetime (persistent or
	// ephemeral; empty is persistent). The hub resolves it at create and
	// stamps it on the agent; the broker takes it from the dispatch
	// (StartOptions.Persistence), never from a merged config.
	Persistence Persistence `json:"persistence,omitempty" yaml:"persistence,omitempty"`

	// CloneDepth sets the git clone depth for a clone-per-agent
	// workspace: "full" or a positive integer. It overrides a profile's
	// clone_depth. Empty keeps the profile value, else the default
	// shallow clone of depth 1.
	CloneDepth CloneDepth `json:"clone_depth,omitempty" yaml:"clone_depth,omitempty"`

	// SparsePaths restricts a clone-per-agent workspace to a cone-mode sparse
	// checkout of the listed repository-relative directory paths (plus root
	// files per git sparse-checkout cone mode). Overrides a profile's
	// sparse_paths. Empty keeps the profile value, else a full working tree.
	// Note: sparse-checkout is a working-tree/performance/scope-focus feature,
	// not an access-control boundary for agents with git remote access.
	SparsePaths []string `json:"sparse_paths,omitempty" yaml:"sparse_paths,omitempty"`

	Secrets []RequiredSecret `json:"secrets,omitempty" yaml:"secrets,omitempty"`

	// Skills declares skill references to resolve at provision time.
	Skills []SkillReference `json:"skills,omitempty" yaml:"skills,omitempty" koanf:"skills"`

	// AgentPlugins declares Agent Plugins bundles to install natively into the
	// harness (experiment hub.agent_plugins). Phase 1 resolves only
	// template-relative paths.
	AgentPlugins []AgentPluginReference `json:"agent_plugins,omitempty" yaml:"agent_plugins,omitempty" koanf:"agent_plugins"`

	// Avatar declares an optional template-level agent avatar: either a pinned
	// installed pack entry or a bundled single-portrait manifest. Resolved by
	// the Hub at agent creation when Hub agent avatars are enabled (Off wins
	// globally).
	Avatar *TemplateAvatarConfig `json:"avatar,omitempty" yaml:"avatar,omitempty"`

	// Agnostic template fields
	AgentInstructions    string `json:"agent_instructions,omitempty" yaml:"agent_instructions,omitempty"`
	SystemPrompt         string `json:"system_prompt,omitempty" yaml:"system_prompt,omitempty"`
	DefaultHarnessConfig string `json:"default_harness_config,omitempty" yaml:"default_harness_config,omitempty"`

	// Container user (absorbed from harness-config)
	User string `json:"user,omitempty" yaml:"user,omitempty"`

	// Agent operational parameters (creation-time record)
	Task   string `json:"task,omitempty" yaml:"task,omitempty"`
	Branch string `json:"branch,omitempty" yaml:"branch,omitempty"`

	// ExplicitWorkspace records that /workspace is a user-provided --workspace
	// path, bind-mounted directly with no git worktree/branch, even when inside a
	// repo. Persisted so resume/restart honors the same contract as first start.
	//
	// Also true for a broker-provisioned worktree-per-agent workspace
	// (tryProvisionWorktree sets opts.Workspace too, so it takes the same
	// branch in ProvisionAgent): both cases mount from a Volumes-derived path
	// rather than GetAgent's managed <agentDir>/workspace recovery. RepoRoot
	// resolution, not this flag, is what tells the two cases apart — see
	// pkg/agent's repository root record (readRepoRootRecord). That value is deliberately
	// not a field on ScionConfig (populated by unmarshaling templates, hub
	// inline config, and --config files) nor on AgentInfo (persisted in
	// agentHome, which the container can write) — see
	// ContextWithProvisionedWorktreeRepoRoot below.
	ExplicitWorkspace bool `json:"explicit_workspace,omitempty" yaml:"explicit_workspace,omitempty"`

	// EmptyPerAgentWorkspace records that the agent's workspace is its
	// private, non-git agents/<slug>/workspace directory (design #2703).
	// Persisted so a restart or resume that arrives without the mode (e.g.
	// a dropped or undecodable request body) can never fall back to legacy
	// workspace resolution or an enclosing repo root, and so delete skips
	// worktree/branch cleanup for it.
	EmptyPerAgentWorkspace bool `json:"empty_per_agent_workspace,omitempty" yaml:"empty_per_agent_workspace,omitempty"`

	// ClearedFields lists the config paths the agent's owner cleared after
	// the agent was created, so the inherited value applies again
	// (ptone/scion#3906). The Hub records it on the agent's live inline
	// config and sends it with every start; a Runtime Broker removes each
	// path from the agent's persisted config after merging the inline
	// config over it (see ClearableConfigPath and ApplyClearedFields), and
	// never writes the list itself to disk. It is wire-only: it is ignored
	// if a template sets it (yaml:"-", and config.MergeScionConfig does not
	// carry it). A broker that ignores it starts the agent exactly as before
	// the field existed.
	ClearedFields []string `json:"cleared_fields,omitempty" yaml:"-"`

	// ChangedFields lists the provision-rendered config keys (see
	// RerenderableConfigKeys) the agent's owner changed after the agent was
	// created. Like ClearedFields, the Hub records it on the agent's live
	// inline config and sends it with every start; a Runtime Broker that
	// advertises the changedFields capability re-renders the files
	// provisioning wrote for each listed key (and for each cleared one,
	// see RerenderConfigKeys) before the start, and never writes the list
	// itself to disk. It is wire-only: it is ignored if a template sets it
	// (yaml:"-", and config.MergeScionConfig does not carry it). A broker
	// that ignores it starts the agent exactly as before the field existed.
	ChangedFields []string `json:"changed_fields,omitempty" yaml:"-"`

	// Info contains persisted metadata about the agent
	Info *AgentInfo `json:"-" yaml:"-"`
}

// ParseMaxDuration strictly parses c.MaxDuration via ParseDuration. It returns
// (0, nil) when c is nil or c.MaxDuration is empty ("") or zero ("0", "0s"),
// (d, nil) for a positive duration, and a non-nil error for negative,
// whitespace-padded, whitespace-only, or malformed values.
func (c *ScionConfig) ParseMaxDuration() (time.Duration, error) {
	if c == nil {
		return 0, nil
	}
	return ParseDuration(c.MaxDuration)
}

func (c *ScionConfig) IsDetached() bool {
	if c.Detached == nil {
		return true
	}
	return *c.Detached
}

type AuthConfig struct {
	// GCP shared fields — used across vertex-ai harnesses and have
	// special handling. These remain as first-class fields because they
	// participate in multi-source fallback resolution (e.g.
	// GOOGLE_CLOUD_PROJECT | GCP_PROJECT | ANTHROPIC_VERTEX_PROJECT_ID)
	// and are referenced by ResolveAuth for vertex-ai credential translation.
	GoogleAppCredentials string
	GoogleCloudProject   string
	GoogleCloudRegion    string

	// GCP metadata server mode ("block", "passthrough", "assign").
	// When "assign", a GCP service account is available via the metadata
	// server and ADC file secrets are not required for vertex-ai auth.
	GCPMetadataMode string

	// Auth mode selection
	SelectedType string

	// EnvVars holds config-driven auth env vars gathered from harness
	// config metadata (auth.types[*].required_env). These flow through
	// the auth pipeline as the sole source of per-provider credentials,
	// enabling harnesses to declare auth requirements without Go code changes.
	EnvVars map[string]string

	// Files holds config-driven file-based auth credentials gathered from
	// harness config metadata (auth.types[*].required_files). Each entry
	// maps a field name (e.g. "ClaudeAuthFile") to the host path of the
	// credential file. These replace the former per-provider file fields.
	Files map[string]string
}

// ResolvedAuth represents the single best auth method selected by a harness's
// ResolveAuth method. It contains everything needed to inject credentials into
// an agent container.
type ResolvedAuth struct {
	Method  string            // e.g. "anthropic-api-key", "vertex-ai", "passthrough"
	EnvVars map[string]string // env vars to inject into container
	Files   []FileMapping     // files to copy/mount into container
}

// FileMapping describes a credential file that needs to be propagated from the
// host into an agent container.
type FileMapping struct {
	SourcePath    string // absolute host path
	ContainerPath string // target path in container (~ = home placeholder)
}

// AgentDecisionState constants describe an agent's aggregate decision-prompt
// state: whether it has any open (pending) decision waiting for a human, or
// only answered (decided) decisions.
const (
	AgentDecisionStateOpen     = "open"
	AgentDecisionStateAnswered = "answered"
)

// AgentDecisionSummary summarizes an agent's active decision-prompt state:
// open (pending) vs answered (decided) decisions.
type AgentDecisionSummary struct {
	// State is AgentDecisionStateOpen ("open") when OpenCount > 0, or
	// AgentDecisionStateAnswered ("answered") when OpenCount == 0 and
	// AnsweredCount > 0.
	State         string `json:"state"`
	OpenCount     int    `json:"openCount"`
	AnsweredCount int    `json:"answeredCount"`
}

// AgentInfo contains metadata about a scion agent.
// It supports both local/solo mode and hosted/distributed mode.
type AgentInfo struct {
	// Identity fields
	ID          string `json:"id,omitempty"`          // Hub UUID (database primary key, globally unique)
	Slug        string `json:"slug,omitempty"`        // URL-safe slug identifier (unique per project)
	ContainerID string `json:"containerId,omitempty"` // Runtime container ID (ephemeral, runtime-assigned)
	RunID       string `json:"runId,omitempty"`       // Per-run identity from the LabelRunID label; empty for pre-run-ID entries (ptone/scion#2550). The run that owns the agent's files (ptone/scion#2675) is recorded in the host-owned per-agent host state file, not here (ptone/scion#4771); List never fills RunID from agent-info.json, so on the wire it is always the label
	Name        string `json:"name"`                  // Human-friendly display name
	Template    string `json:"template"`
	// TemplateHash is the broker's content-addressed template cache directory
	// key (templatecache.EntryKey, always v2); when set, Template is a display
	// name only and is never looked up by name. It can differ from
	// TemplateContentHash (the Hub's stored template content hash).
	TemplateHash string `json:"templateHash,omitempty"`
	// TemplateContentHash is the Hub-level template content hash applied to
	// this agent (matching AppliedConfig.TemplateHash and the template hash
	// reported by `scion reincarnate --dry-run --json`).
	TemplateContentHash string `json:"templateContentHash,omitempty"`
	HarnessConfig       string `json:"harnessConfig,omitempty"` // Resolved harness-config name
	// HarnessConfigContentHash is the Hub-level harness-config content hash
	// applied to this agent (matching AppliedConfig.HarnessConfigHash and the
	// harnessConfig hash reported by `scion reincarnate --dry-run --json`).
	HarnessConfigContentHash string `json:"harnessConfigContentHash,omitempty"`
	// HarnessConfigRevision records the broker-computed local directory
	// revision (config.ComputeHarnessConfigRevision) of the harness-config
	// this agent was provisioned from. Distinct from HarnessConfigContentHash
	// (the Hub's stored bundle ContentHash). Empty when no local directory was
	// hashed.
	HarnessConfigRevision string `json:"harnessConfigRevision,omitempty"`
	// HarnessConfigSource records which resolution branch supplied the
	// harness-config (config.HarnessConfigSource: hub-hydrated,
	// template-bundled, broker-local, builtin, unresolved). Provenance only;
	// Start always sets it, so empty means an older broker (ptone/scion#620).
	HarnessConfigSource string `json:"harnessConfigSource,omitempty"`
	HarnessAuth         string `json:"harnessAuth,omitempty"` // Resolved harness auth method (api-key, oauth-token, auth-file, vertex-ai, bedrock)
	// Harness and Model are the resolved harness name and effective model
	// (set by Start and populated in Hub list responses from the stored
	// agent config).
	Harness string `json:"harness,omitempty"`
	Model   string `json:"model,omitempty"`
	// ConfigResolved marks an AgentInfo returned by one of Start's return
	// paths that resolved the agent's configuration (WP1 slice 3 addendum
	// v14 section 5). Never on the wire: the broker reads it in-process to
	// decide whether to echo its build. False on the already-running
	// return and on every listing.
	ConfigResolved bool `json:"-"`

	// Project association
	Project string `json:"project"` // Project name (standard field)
	// ProjectID depends on where the AgentInfo came from. In agent-info.json
	// (written at provision time) it is the local project-id marker read
	// from the project directory. The Docker, Podman, Apple and Kubernetes
	// List fill it from the container's scion.project_id label, which
	// carries the Hub project ID; Cloud Run Sandbox List fills it from its
	// state entry, which records the same value, and Cloud Run List from
	// the instance's GCP-sanitized scion_project_id label (a Hub project ID
	// is unchanged by the sanitizing). The two sources can differ; callers
	// that need the Hub project ID should read the scion.project_id label
	// (ptone/scion#3020).
	ProjectID   string `json:"projectId,omitempty"`
	ProjectPath string `json:"projectPath,omitempty"` // Filesystem path (solo mode)

	// Metadata
	Labels      map[string]string `json:"labels,omitempty"`
	Annotations map[string]string `json:"annotations,omitempty"`

	// Status fields
	ContainerStatus string       `json:"containerStatus,omitempty"` // Container status (e.g., Up 2 hours)
	Phase           string       `json:"phase,omitempty"`           // Lifecycle phase (created, provisioning, running, stopped, error)
	Activity        string       `json:"activity,omitempty"`        // Runtime activity (working, thinking, executing, waiting_for_input, completed)
	InitRunID       string       `json:"initRunId,omitempty"`       // Per-run nonce written by sciontool init alongside Activity (ptone/scion#10319)
	ExitCode        *int         `json:"exitCode,omitempty"`        // Structured exit code from runtime (nil = unknown)
	ExitReason      string       `json:"exitReason,omitempty"`      // Terminal reason (see state.ExitReason), e.g. "crashed", "preempted", "oom_killed"; "signaled" is agent-reported
	SuspendReason   string       `json:"suspendReason,omitempty"`   // Why a suspended agent was suspended (see state.SuspendReason): user, self, idle, stalled or budget_exhausted
	SuspendPolicy   string       `json:"suspendPolicy,omitempty"`   // Automatic suspension policy ("auto" or "never")
	DeletionState   string       `json:"deletionState,omitempty"`   // Active/held/failed deletion state from Hub
	DeletionCode    string       `json:"deletionCode,omitempty"`    // Deletion failure/hold code from Hub (e.g. capture_pending)
	DeletionError   string       `json:"deletionError,omitempty"`   // Deletion error/hold summary from Hub
	Detail          *AgentDetail `json:"detail,omitempty"`          // Freeform context about the current activity
	// StalledFromActivity is the activity the agent had when the Hub marked
	// it stalled; empty when it is not stalled (Hub agents only).
	StalledFromActivity string `json:"stalledFromActivity,omitempty"`
	// StallReason records why the agent entered stalled (for example
	// "session_start_timeout"); empty when not stalled or no specific reason.
	StallReason string `json:"stallReason,omitempty"`
	// Launch is the Hub's view of the agent's current or most recent launch
	// (Hub agents only).
	Launch *AgentLaunch `json:"launch,omitempty"`

	// Runtime configuration
	Image              string            `json:"image,omitempty"`
	Generation         int               `json:"generation,omitempty"`         // Reincarnation generation (starts at 1; 0 when unknown)
	LastReincarnatedAt *time.Time        `json:"lastReincarnatedAt,omitempty"` // Most recent completed reincarnation timestamp (Hub agents only)
	Detached           bool              `json:"detached,omitempty"`
	Runtime            string            `json:"runtime,omitempty"`
	Profile            string            `json:"profile,omitempty"`
	Kubernetes         *AgentK8sMetadata `json:"kubernetes,omitempty"`
	// SubstrateActorUID carries the server-assigned Substrate actor UID from
	// SubstrateRuntime.List so in-process ownership reconciliation and
	// handle reconstruction match the exact actor instance rather than only
	// atespace/name. Never serialized.
	SubstrateActorUID string `json:"-"`
	// VanishedPodReport marks an entry a Kubernetes runtime List() reports
	// for an agent pod already removed by a preemption or eviction, rather
	// than for a pod that still exists (see runtime.IsVanishedPodReport).
	// Never serialized.
	VanishedPodReport bool `json:"-"`
	// GCPIdentity is the GCP identity the Hub applied to the agent. Set
	// only for agents listed through a Hub; nil when none is recorded.
	GCPIdentity *AgentGCPIdentity `json:"gcpIdentity,omitempty"`
	// Authority is the agent's authority state as the Hub computed it.
	// Set only for agents listed through a Hub that was asked for it.
	Authority *AgentAuthority `json:"authority,omitempty"`
	// Decisions summarizes the agent's active pending-question (decision) state
	// ("open" when any pending decision exists, "answered" when only decided
	// decisions exist). Nil when the agent has no open or answered decisions,
	// when web.decisions is off, or from Hubs that predate the field.
	Decisions *AgentDecisionSummary `json:"decisions,omitempty"`
	// ResolvedHarness is the underlying harness type the Hub resolved for
	// the agent (for example "claude" or "generic"). Set for agents listed
	// through a Hub that was asked for capabilities (scion list --format json).
	ResolvedHarness string `json:"resolvedHarness,omitempty"`
	// HarnessCapabilities describes the feature matrix of ResolvedHarness
	// (including Resume.Support and Resume.Reason, which reflect Hub suspend
	// eligibility and allow agents that name no harness). Set for agents
	// listed through a Hub that was asked for capabilities.
	HarnessCapabilities *HarnessAdvancedCapabilities `json:"harnessCapabilities,omitempty"`
	// WorkspacePlacement is where the start that produced this info placed
	// the agent's workspace: WorkspacePlacementExport or
	// WorkspacePlacementLocal. Empty when this info did not come from a
	// start that resolved the workspace (a listing, or an agent found
	// already running).
	WorkspacePlacement string `json:"workspacePlacement,omitempty"`
	// ResolvedImageDigest is the sha256 image digest resolved or inspected by
	// the runtime when launching this agent (e.g. "sha256:..."). Empty when
	// unavailable.
	ResolvedImageDigest string `json:"resolvedImageDigest,omitempty"`
	// ReportedRuntime carries build provenance and capability tokens reported
	// by sciontool on the current run's initial startup status update.
	ReportedRuntime *AgentReportedRuntime `json:"reportedRuntime,omitempty"`
	// ReportedImageDigest is the resolved sha256 image digest recorded on the
	// Hub for the current run.
	ReportedImageDigest string `json:"reportedImageDigest,omitempty"`
	// StartupWarnings holds non-fatal startup warnings reported by sciontool
	// for the current run.
	StartupWarnings []string `json:"startupWarnings,omitempty"`
	Warnings        []string `json:"warnings,omitempty"`
	// HubOnlyEnvWarnings carries only the warnings for broker-local values
	// of hub-only env keys (TZ) that the broker dropped for a hub-dispatched
	// agent. They are also included in Warnings; this field lets the broker
	// relay just these to the hub without leaking its other local warnings.
	HubOnlyEnvWarnings []string `json:"hubOnlyEnvWarnings,omitempty"`
	// RelayedWarnings carries start warnings meant for the user that the
	// broker relays to the hub alongside HubOnlyEnvWarnings, for example a GCP
	// metadata mode that is not enforced under the agent's network mode. They
	// are also included in Warnings.
	RelayedWarnings []string `json:"relayedWarnings,omitempty"`
	// Effective run limits resolved by Start for this run (after filling
	// defaults and clamping to any Hub LimitCeilings). Not persisted to
	// scion-agent.json.
	EffectiveMaxTurns      int                      `json:"effectiveMaxTurns,omitempty"`
	EffectiveMaxModelCalls int                      `json:"effectiveMaxModelCalls,omitempty"`
	EffectiveMaxDuration   string                   `json:"effectiveMaxDuration,omitempty"`
	EffectiveRunDeadline   string                   `json:"effectiveRunDeadline,omitempty"`
	LimitsClampedBy        []string                 `json:"limitsClampedBy,omitempty"`
	KubernetesIdentity     *AgentKubernetesIdentity `json:"kubernetesIdentity,omitempty"`
	// StartNotice is a fact about this start for the agent's status
	// message, for example the repository git config keys left out of the
	// agent's private copy. The broker reports it with a successful launch.
	// It is also in Warnings and RelayedWarnings.
	StartNotice string `json:"startNotice,omitempty"`

	// ExplicitImage and ExplicitImagePullPolicy record the image /
	// kubernetes.imagePullPolicy that the INLINE config (--config), not a
	// template, explicitly set at provision time — deliberately not a
	// template's contribution, since a template is re-read live on every
	// Start and so needs no persisted copy; only the inline config, which
	// has no live source to re-derive from on a later restart, does. A
	// restart whose own request supplies no inline image/pull-policy of its
	// own — including one that passes --harness-auth or an unrelated
	// --config field — falls back to these fields, so a value pinned via
	// --config at create time is not silently replaced by a Hub settings or
	// file-default value that was only ever meant to apply when nothing more
	// specific was set (ptone/scion#2156).
	ExplicitImage           string `json:"explicitImage,omitempty"`
	ExplicitImagePullPolicy string `json:"explicitImagePullPolicy,omitempty"`

	// Timestamps
	Created           time.Time `json:"created,omitempty"`           // When the agent was created
	Updated           time.Time `json:"updated,omitempty"`           // Last modification timestamp
	LastSeen          time.Time `json:"lastSeen,omitempty"`          // Last heartbeat/status report
	LastActivityEvent time.Time `json:"lastActivityEvent,omitempty"` // Last meaningful activity change
	DeletedAt         time.Time `json:"deletedAt,omitempty"`         // When the agent was soft-deleted

	// Ownership & access
	CreatedBy string   `json:"createdBy,omitempty"` // User/system that created the agent
	OwnerID   string   `json:"ownerId,omitempty"`   // Current owner user ID
	Ancestry  []string `json:"ancestry,omitempty"`  // Ordered ancestor chain [root, ..., parent] for transitive access

	// Hosted/distributed mode fields
	RuntimeBrokerID   string `json:"runtimeBrokerId,omitempty"`   // ID of the Runtime Broker managing this agent
	RuntimeBrokerName string `json:"runtimeBrokerName,omitempty"` // Name of the Runtime Broker
	RuntimeBrokerType string `json:"runtimeBrokerType,omitempty"` // Type: docker, kubernetes, apple
	RuntimeState      string `json:"runtimeState,omitempty"`      // Low-level runtime state
	HubEndpoint       string `json:"hubEndpoint,omitempty"`       // Scion Hub URL if connected
	WebPTYEnabled     bool   `json:"webPtyEnabled,omitempty"`     // Whether web terminal access is available
	TaskSummary       string `json:"taskSummary,omitempty"`       // Current task description (for dashboard)
	// ProvisionedOnly: the agent was provisioned but not started. The Hub
	// computes it (ptone/scion#2929); local List sets it for a
	// container-less agent in phase "created" (ptone/scion#2875). No omitempty: an explicit false lets a
	// client that merges responses clear a previously seen true.
	ProvisionedOnly bool `json:"provisionedOnly"`

	// Optimistic locking
	StateVersion int64 `json:"stateVersion,omitempty"` // Version for concurrent update detection
}

// AgentLaunch is the Hub's view of an agent's current or most recent launch.
type AgentLaunch struct {
	ID        string `json:"id"`
	State     string `json:"state"`  // "active" | "ended"
	Active    bool   `json:"active"` // the launch is in flight
	Kind      string `json:"kind"`   // create | start | restart
	Step      string `json:"step,omitempty"`
	Error     string `json:"error,omitempty"` // launch error code, e.g. image_pull_failed
	Cause     string `json:"cause,omitempty"` // runtime cause code behind a runtime_error, e.g. runtime_forbidden
	EndReason string `json:"endReason,omitempty"`
	// PriorPhase is the effective resting phase a start or restart launch
	// began from (empty for a create launch).
	PriorPhase string `json:"priorPhase,omitempty"`
	// ResumePhase is the resume memory of a failed start (ptone/scion#4669):
	// the resting phase the agent is treated as being in for a later start or
	// resume (store.EffectiveRestingPhase), set only when it differs from the
	// agent's phase.
	ResumePhase string `json:"resumePhase,omitempty"`
	// Deadline and RemainingSeconds are present only while the launch is
	// active. RemainingSeconds is never negative.
	Deadline         *time.Time `json:"deadline,omitempty"`
	RemainingSeconds *int       `json:"remainingSeconds,omitempty"`
}

// AgentDetail provides freeform context about the current activity.
type AgentDetail struct {
	ToolName    string `json:"toolName,omitempty"`
	Message     string `json:"message,omitempty"`
	TaskSummary string `json:"taskSummary,omitempty"`
}

// RequiredSecret declares a secret that must be available for an agent to start.
// Declared in templates (scion-agent.yaml), settings harness configs, or settings profiles.
type RequiredSecret struct {
	Key         string `json:"key" yaml:"key" koanf:"key"`
	Description string `json:"description,omitempty" yaml:"description,omitempty" koanf:"description"`
	Type        string `json:"type,omitempty" yaml:"type,omitempty" koanf:"type"`       // "environment" (default), "file"
	Target      string `json:"target,omitempty" yaml:"target,omitempty" koanf:"target"` // Projection target (defaults to Key for env type)
	// AlternativeEnvKeys lists env var names that can satisfy this secret
	// requirement as an alternative. If any of these env vars are present,
	// the file secret is not required. For example, GOOGLE_APPLICATION_CREDENTIALS
	// can substitute for a gcloud-adc file secret.
	AlternativeEnvKeys []string `json:"alternative_env_keys,omitempty" yaml:"alternative_env_keys,omitempty" koanf:"alternative_env_keys"`
}

// SkillReference declares a skill dependency in a template's scion-agent.yaml.
type SkillReference struct {
	URI      string `json:"uri" yaml:"uri" koanf:"uri"`
	As       string `json:"as,omitempty" yaml:"as,omitempty" koanf:"as"`
	Optional bool   `json:"optional,omitempty" yaml:"optional,omitempty" koanf:"optional"`
	// Scope indicates the injection source of this skill reference.
	// Valid values: "hub", "user", "project", "template", "platform", "" (empty = lowest precedence).
	// Used for destination-name collision resolution: higher-scope skills win.
	Scope string `json:"scope,omitempty" yaml:"scope,omitempty" koanf:"scope"`
}

// AgentPluginReference declares an Agent Plugins bundle to install natively.
// Phase 1: Path is template-relative only (relative to the directory of the
// template whose scion-agent.yaml declares it).
type AgentPluginReference struct {
	Path     string `json:"path" yaml:"path" koanf:"path"`
	Optional bool   `json:"optional,omitempty" yaml:"optional,omitempty" koanf:"optional"`
	// Scope is annotated by MergeScionConfig ("template"); informational in Phase 1.
	Scope string `json:"scope,omitempty" yaml:"scope,omitempty" koanf:"scope"`
}

// SkillInjectionEntry is the API representation of one injected-skills list entry.
type SkillInjectionEntry struct {
	ID           string `json:"id,omitempty"` // set on read, not required on write
	SkillURI     string `json:"skillUri"`
	SkillAs      string `json:"skillAs,omitempty"`
	Optional     bool   `json:"optional,omitempty"`
	AllowProgeny bool   `json:"allowProgeny,omitempty"` // Allow creator's progeny agents to access (user scope only)
	SortOrder    int    `json:"sortOrder,omitempty"`
	// Enriched fields (populated when URI maps to a known skill bank entry):
	SkillName string `json:"skillName,omitempty"`
	SkillSlug string `json:"skillSlug,omitempty"`
}

// SkillInjectionList is the list response wrapper for injected-skills endpoints.
type SkillInjectionList struct {
	Entries []SkillInjectionEntry `json:"entries"`
}

// HubSkillInjectionSetting is the value stored in hub_settings["injected_skills"].
type HubSkillInjectionSetting struct {
	System      []SkillReference `json:"system"`       // seeded from binary, immutable
	UserDefined []SkillReference `json:"user_defined"` // admin-managed
}

// SecretKeyInfo provides metadata about a required secret key, including
// a human-readable description and the source that declared it.
type SecretKeyInfo struct {
	Description string `json:"description,omitempty"`
	Source      string `json:"source"`         // "harness", "template", "settings"
	Type        string `json:"type,omitempty"` // "environment" (default), "file"
}

// ResolvedSecret represents a secret that has been resolved from the Hub
// and is ready for projection into an agent container.
type ResolvedSecret struct {
	Name             string    `json:"name"`                       // Secret key name
	Type             string    `json:"type"`                       // environment, file
	Target           string    `json:"target"`                     // Projection target (env var name or file path)
	Value            string    `json:"value"`                      // Decrypted secret value
	Source           string    `json:"source"`                     // Scope that provided this secret (user, project, runtime_broker)
	Ref              string    `json:"ref,omitempty"`              // External secret reference (e.g., "gcpsm:projects/123/secrets/name")
	UpdatedAt        time.Time `json:"updatedAt,omitzero"`         // Hub secret last-modified timestamp
	Version          int       `json:"version,omitempty"`          // Hub secret version
	PreserveIfNewer  bool      `json:"preserveIfNewer,omitempty"`  // Preserve newer valid in-container file on resume
	RefreshWriteback bool      `json:"refreshWriteback,omitempty"` // Layer 2 key-scoped CAS auth-refresh write-back enabled
}

// EnvKind classifies the origin and delivery channel of an environment
// variable in the dispatch request. Used by the env classification system
// (#127, P3a) to determine how each value should be delivered to the
// sandbox (plain env var, fetched secret, or dispatch-injected secret).
//
// Three states govern classification lookup:
//  1. Key present in a non-nil EnvClassifications map → that kind.
//  2. Key absent from a non-nil map → unclassified → secret (fail-closed + loud).
//  3. Map entirely nil → classification unavailable (version skew). Distinct
//     from state 2 — must NOT be treated as "all secret".
type EnvKind string

const (
	// EnvKindPlain is a non-sensitive operational value delivered via
	// --env KEY=VALUE. Examples: SCION_MODEL, SCION_HUB_NAME, SCION_LOG_LEVEL.
	EnvKindPlain EnvKind = "plain"

	// EnvKindSecretFetchable is a value stored in the hub's secret store,
	// deliverable via SCION_SECRET_KEYS and the P2 fetch endpoint.
	// Examples: user-stored API keys, project-scoped GITHUB_TOKEN.
	EnvKindSecretFetchable EnvKind = "secret-fetchable"

	// EnvKindSecretInjected is a value produced at dispatch time that
	// exists in no store. Delivery channel is TBD (P3b).
	// Examples: GITHUB_TOKEN from GitHub App, SCION_GIT_CLONE_URL.
	EnvKindSecretInjected EnvKind = "secret-injected"

	// EnvKindSecretBootstrap is a credential that bootstraps the secret
	// delivery channel itself, so it cannot be delivered through that
	// channel. P3b performs no routing for these keys — they are already
	// handled by their own delivery mechanism. This kind says nothing
	// about whether the value reaches argv; see the per-key notes at
	// each classification site.
	//
	// Exactly two values today:
	//
	//   SCION_AUTH_TOKEN — authorises the secret fetch (X-Scion-Agent-Token).
	//     NOT in argv: diverted to ~/.scion/scion-token by
	//     pkg/agent/run.go:761-777 (temp+rename, 0600), then deleted from
	//     opts.Env at :777 before buildAgentEnv at :870. Read by
	//     pkg/hubsync/sync.go:1329. See §3.4.
	//
	//   SCION_TRANSPORT_TOKEN — Google-signed OIDC token for IAP transport.
	//     IN argv: no diversion exists. Accepted exposure. 1h lifetime,
	//     NOT boundable (GenerateIdTokenRequest has no Lifetime field,
	//     unlike GenerateAccessTokenRequest which sets 300s). See §3.4.1.
	//
	EnvKindSecretBootstrap EnvKind = "secret-bootstrap"
)

// ClassifyEnvKey looks up the classification for a key in a classifications
// map, implementing the three-state lookup described on EnvKind:
//
//   - Non-nil map, key present: returns (kind, true).
//   - Non-nil map, key absent: returns ("", false) — caller must treat as
//     unclassified (default secret + loud error).
//   - Nil map: returns ("", false) — caller must distinguish this from the
//     absent-key case via a separate nil check on the map. The nil case
//     means classification data is unavailable (e.g. old hub), not that
//     every key is unclassified.
//
// This function does NOT implement the fail-closed default or the loud
// path — those are the caller's responsibility and belong in P3b's
// consumption logic. P3a only records and tests.
func ClassifyEnvKey(classifications map[string]EnvKind, key string) (EnvKind, bool) {
	if classifications == nil {
		return "", false
	}
	kind, ok := classifications[key]
	return kind, ok
}

// GitCloneConfig specifies how to clone a git repository into the workspace.
// When present, the runtime skips local worktree creation and workspace
// mounting — sciontool clones the repo inside the container at startup.
type GitCloneConfig struct {
	URL         string   `json:"url"`                   // HTTPS clone URL (without credentials)
	Branch      string   `json:"branch,omitempty"`      // Branch to clone (default: main)
	Depth       *int     `json:"depth,omitempty"`       // Clone depth (nil/omitted = shallow depth 1, 0 = full clone, >0 = that depth)
	SparsePaths []string `json:"sparsePaths,omitempty"` // Cone-mode sparse-checkout directory paths for clone-per-agent workspaces

	// TokenRemote is the project's recorded git remote (the hub's
	// project.GitRemote, host/owner/repo), set by the hub on every dispatch
	// from the project record, never from the clone URL or a label. The
	// project's git token is offered to the clone only when URL is https and
	// names this remote's host and owner/repo (provision.CloneTokenAllowed);
	// when it is empty no token is offered. Brokers and runtimes relay it
	// unchanged: to the agent container and to the Kubernetes provisioning
	// init container as EnvGitTokenRemote.
	TokenRemote string `json:"tokenRemote,omitempty"`
}

// ProvisionGitSSH carries a project's verified SSH private key, pinned
// known_hosts lines, and bound project remote over the authenticated
// Hub-to-Broker dispatch channel for an SSH project remote (design §3.9.3,
// P7b). Key material is held in memory only and redacted in String, GoString,
// and LogValue so it never leaks into logs or formatted errors.
type ProvisionGitSSH struct {
	Key        string `json:"key"`         // OpenSSH private key PEM; never logged
	KnownHosts string `json:"known_hosts"` // known_hosts lines for the bound remote host only
	Remote     string `json:"remote"`      // bound project.GitRemote; broker fails closed when empty or unbound
	Version    int    `json:"version"`     // row key_version, for diagnostics only
}

// String implements fmt.Stringer with the private key redacted.
func (p ProvisionGitSSH) String() string {
	return fmt.Sprintf("ProvisionGitSSH{Key:[REDACTED], KnownHostsLen:%d, Remote:%q, Version:%d}", len(p.KnownHosts), p.Remote, p.Version)
}

// GoString implements fmt.GoStringer with the private key redacted.
func (p ProvisionGitSSH) GoString() string {
	return fmt.Sprintf("api.ProvisionGitSSH{Key:\"[REDACTED]\", KnownHostsLen:%d, Remote:%q, Version:%d}", len(p.KnownHosts), p.Remote, p.Version)
}

// LogValue implements slog.LogValuer with the private key redacted.
func (p ProvisionGitSSH) LogValue() slog.Value {
	return slog.GroupValue(
		slog.Bool("has_key", p.Key != ""),
		slog.Int("known_hosts_bytes", len(p.KnownHosts)),
		slog.String("remote", p.Remote),
		slog.Int("version", p.Version),
	)
}

// EnvGitTokenRemote is the container environment variable that carries
// GitCloneConfig.TokenRemote to sciontool (init's in-container clone and the
// provision init container's clone). Without it no git token is offered to
// the clone.
const EnvGitTokenRemote = "SCION_GIT_TOKEN_REMOTE"

// EnvBrokerCapabilities is the broker-owned container environment variable
// listing comma-separated capability tokens advertised by the Runtime Broker
// to sciontool inside the agent container. Caller-supplied values are stripped
// at the broker start choke point before injection.
const EnvBrokerCapabilities = "SCION_BROKER_CAPABILITIES"

// EnvBrokerVersion is the broker-owned container environment variable carrying
// the Runtime Broker's build version token (bounded version.Short()) to
// sciontool. Caller-supplied values are stripped at the broker start choke
// point before injection.
const EnvBrokerVersion = "SCION_BROKER_VERSION"

// EnvImageVersion and EnvImageRevision are baked into scion-base images at
// build time (from the VERSION and GIT_COMMIT build args) so sciontool can
// report the container rootfs build provenance separately from its own binary
// version.
const (
	EnvImageVersion  = "SCION_IMAGE_VERSION"
	EnvImageRevision = "SCION_IMAGE_REVISION"
)

// AgentReportedRuntime carries build provenance and capability tokens reported
// by sciontool on an agent's initial startup status update.
type AgentReportedRuntime struct {
	ImageVersion     string   `json:"imageVersion,omitempty"`     // from SCION_IMAGE_VERSION
	ImageRevision    string   `json:"imageRevision,omitempty"`    // from SCION_IMAGE_REVISION
	SciontoolVersion string   `json:"sciontoolVersion,omitempty"` // version.Short()
	Capabilities     []string `json:"capabilities,omitempty"`     // sorted sciontool capability tokens
}

type gitCloneContextKey struct{}

// ContextWithGitClone returns a new context with the GitCloneConfig attached.
func ContextWithGitClone(ctx context.Context, gc *GitCloneConfig) context.Context {
	return context.WithValue(ctx, gitCloneContextKey{}, gc)
}

// GitCloneFromContext retrieves the GitCloneConfig from the context, or nil if not set.
func GitCloneFromContext(ctx context.Context) *GitCloneConfig {
	gc, _ := ctx.Value(gitCloneContextKey{}).(*GitCloneConfig)
	return gc
}

type recordedOriginContextKey struct{}

// ContextWithRecordedOrigin attaches the broker-recorded origin URL (the hub
// project's repository), used to pin the git-lfs endpoint for a linked-checkout
// worktree whose GitClone was cleared on the linked route. Prefer this over the
// live remote.origin.url, which an agent can rewrite.
func ContextWithRecordedOrigin(ctx context.Context, url string) context.Context {
	return context.WithValue(ctx, recordedOriginContextKey{}, url)
}

// RecordedOriginFromContext returns the broker-recorded origin URL, or "" if unset.
func RecordedOriginFromContext(ctx context.Context) string {
	s, _ := ctx.Value(recordedOriginContextKey{}).(string)
	return s
}

type freshProvisionContextKey struct{}

// ContextWithFreshProvision returns a new context marking this dispatch as a
// fresh provision: an agent directory left over from a same-named agent may
// be wiped and re-cloned. Set only for a create dispatch
// (GoogleCloudPlatform/scion#1931) — start and restart never carry this, so
// GetAgent preserves an existing populated workspace on those paths.
func ContextWithFreshProvision(ctx context.Context) context.Context {
	return context.WithValue(ctx, freshProvisionContextKey{}, true)
}

// IsFreshProvisionFromContext returns true if the context marks this
// dispatch as a fresh provision.
func IsFreshProvisionFromContext(ctx context.Context) bool {
	v, _ := ctx.Value(freshProvisionContextKey{}).(bool)
	return v
}

type runIDContextKey struct{}

// ContextWithRunID returns a new context carrying the run ID of the start
// that is provisioning the agent (ptone/scion#2550), so provisioning can
// record it in the host state file as the run that owns the agent's files
// (ptone/scion#2675, ptone/scion#4771). An empty runID returns ctx unchanged.
func ContextWithRunID(ctx context.Context, runID string) context.Context {
	if runID == "" {
		return ctx
	}
	return context.WithValue(ctx, runIDContextKey{}, runID)
}

// RunIDFromContext returns the run ID set by ContextWithRunID, or "".
func RunIDFromContext(ctx context.Context) string {
	v, _ := ctx.Value(runIDContextKey{}).(string)
	return v
}

type sharedWorkspaceContextKey struct{}

// ContextWithSharedWorkspace returns a new context with the shared workspace flag attached.
func ContextWithSharedWorkspace(ctx context.Context) context.Context {
	return context.WithValue(ctx, sharedWorkspaceContextKey{}, true)
}

// IsSharedWorkspaceFromContext returns true if the context indicates shared workspace mode.
func IsSharedWorkspaceFromContext(ctx context.Context) bool {
	v, _ := ctx.Value(sharedWorkspaceContextKey{}).(bool)
	return v
}

type gitTokenRemoteContextKey struct{}

// ContextWithGitTokenRemote attaches the project's recorded git remote of a
// shared-plain workspace (StartOptions.SharedWorkspaceClone.TokenRemote, as
// the hub sent it). Provisioning scopes the agent's git credential helper to
// this remote's host (provision.TokenRemoteCredentialScope), never to the
// clone-url label or the workspace's own git config.
func ContextWithGitTokenRemote(ctx context.Context, remote string) context.Context {
	return context.WithValue(ctx, gitTokenRemoteContextKey{}, remote)
}

// GitTokenRemoteFromContext returns the remote ContextWithGitTokenRemote
// attached, or "" when there is none.
func GitTokenRemoteFromContext(ctx context.Context) string {
	s, _ := ctx.Value(gitTokenRemoteContextKey{}).(string)
	return s
}

type hubProjectIDContextKey struct{}

// ContextWithHubProjectID attaches the Hub-supplied project ID of a broker
// dispatch. Agent-dir resolution uses it, not the project-id marker inside
// the project directory, to locate a
// shared-workspace project's broker-side external agents root.
func ContextWithHubProjectID(ctx context.Context, projectID string) context.Context {
	if projectID == "" {
		return ctx
	}
	return context.WithValue(ctx, hubProjectIDContextKey{}, projectID)
}

// HubProjectIDFromContext returns the Hub-supplied project ID attached by
// ContextWithHubProjectID, or "" (e.g. a local CLI start).
func HubProjectIDFromContext(ctx context.Context) string {
	v, _ := ctx.Value(hubProjectIDContextKey{}).(string)
	return v
}

type forceDeleteContextKey struct{}

// ContextWithForceDelete marks ctx as a forced agent delete (ptone/scion#5597).
func ContextWithForceDelete(ctx context.Context) context.Context {
	return context.WithValue(ctx, forceDeleteContextKey{}, true)
}

// IsForceDeleteFromContext reports whether ctx was marked by ContextWithForceDelete.
func IsForceDeleteFromContext(ctx context.Context) bool {
	v, _ := ctx.Value(forceDeleteContextKey{}).(bool)
	return v
}

type deleteRuntimeImageContextKey struct{}

// ContextWithDeleteRuntimeImage attaches the image of the runtime entry a
// delete resolved (the broker's resolveDeleteTarget), so a delete-time agent
// home ownership repair can run its helper on that image without listing
// the runtime again.
func ContextWithDeleteRuntimeImage(ctx context.Context, image string) context.Context {
	if image == "" {
		return ctx
	}
	return context.WithValue(ctx, deleteRuntimeImageContextKey{}, image)
}

// DeleteRuntimeImageFromContext returns the image attached by
// ContextWithDeleteRuntimeImage, or "".
func DeleteRuntimeImageFromContext(ctx context.Context) string {
	v, _ := ctx.Value(deleteRuntimeImageContextKey{}).(string)
	return v
}

type emptyPerAgentWorkspaceContextKey struct{}

// ContextWithEmptyPerAgentWorkspace returns a new context marking the agent's
// workspace as empty-per-agent (design #2703): a private, initially empty,
// non-git directory at <projectDir>/agents/<slug>/workspace.
func ContextWithEmptyPerAgentWorkspace(ctx context.Context) context.Context {
	return context.WithValue(ctx, emptyPerAgentWorkspaceContextKey{}, true)
}

// IsEmptyPerAgentWorkspaceFromContext returns true if the context marks the
// agent's workspace as empty-per-agent.
func IsEmptyPerAgentWorkspaceFromContext(ctx context.Context) bool {
	v, _ := ctx.Value(emptyPerAgentWorkspaceContextKey{}).(bool)
	return v
}

type githubAppContextKey struct{}

// ContextWithGitHubApp returns a new context with the GitHub App enabled flag attached.
func ContextWithGitHubApp(ctx context.Context) context.Context {
	return context.WithValue(ctx, githubAppContextKey{}, true)
}

// IsGitHubAppFromContext returns true if the context indicates GitHub App is enabled.
func IsGitHubAppFromContext(ctx context.Context) bool {
	v, _ := ctx.Value(githubAppContextKey{}).(bool)
	return v
}

type brokerModeContextKey struct{}

// ContextWithBrokerMode returns a new context with broker mode flag attached.
func ContextWithBrokerMode(ctx context.Context) context.Context {
	return context.WithValue(ctx, brokerModeContextKey{}, true)
}

// IsBrokerModeFromContext returns true if the context indicates broker mode.
func IsBrokerModeFromContext(ctx context.Context) bool {
	v, _ := ctx.Value(brokerModeContextKey{}).(bool)
	return v
}

type hostedModeContextKey struct{}

// ContextWithHostedMode returns a new context flagged as served by a hosted
// Runtime Broker (StartOptions.HostedMode).
func ContextWithHostedMode(ctx context.Context) context.Context {
	return context.WithValue(ctx, hostedModeContextKey{}, true)
}

// IsHostedModeFromContext returns true if the context indicates a hosted
// Runtime Broker.
func IsHostedModeFromContext(ctx context.Context) bool {
	v, _ := ctx.Value(hostedModeContextKey{}).(bool)
	return v
}

type reprovisionContextKey struct{}

// ContextWithReprovision returns a new context flagged as a reincarnation
// reprovision (design: /scion-volumes/scratchpad/projects/agent-migrate/design.md
// §3.4). Provisioning uses this to force-overwrite content that a normal
// provision call leaves alone once present (e.g. a platform skill directory
// whose embedded content changed in a newer broker binary), while still
// preserving the agent's home directory and workspace/worktree as a whole.
func ContextWithReprovision(ctx context.Context) context.Context {
	return context.WithValue(ctx, reprovisionContextKey{}, true)
}

// IsReprovisionFromContext returns true if the context indicates a
// reincarnation reprovision rather than a normal (first-time or restart)
// provision.
func IsReprovisionFromContext(ctx context.Context) bool {
	v, _ := ctx.Value(reprovisionContextKey{}).(bool)
	return v
}

// ReincarnateEligible implements the eligibility predicate of design §3.4
// Amendment A23, extended for empty-per-agent (miller79/scion#167): a
// `scion reincarnate` reprovision is safe to attempt for a workspace that is
// clone-per-agent (a real GitClone), an explicit mount (no GitClone, but a
// non-empty Workspace), or empty-per-agent (the agent's private
// <agentDir>/workspace directory, reused in place). Both the Hub (deciding
// whether to accept a reincarnate request, using AppliedConfig.GitClone,
// AppliedConfig.Workspace and the project's empty-per-agent mode) and the
// broker (deciding whether Manager.Reprovision may run, using the equivalent
// StartOptions fields) call this one helper so the two gates cannot drift
// apart.
//
// Neither side treats this as sufficient on its own: the Hub additionally
// excludes worktree-per-agent projects (which it can detect from the project
// record but this helper cannot, since GitClone is also set for
// worktree-per-agent agents — see design §3.4 Amendment A4) and gates
// empty-per-agent on a local-disk runtime and the broker's
// ReprovisionEmptyPerAgent capability; the broker additionally requires the
// workspace to already exist on disk — Reprovision never creates, clones,
// pulls, resets, or removes a workspace.
func ReincarnateEligible(hasGitClone bool, workspace string, emptyPerAgent bool) bool {
	return hasGitClone || workspace != "" || emptyPerAgent
}

// IsLocalDiskRuntime reports whether a runtime keeps an empty-per-agent
// workspace as a directory on the broker's own disk, so same-broker
// reincarnation can reuse it in place (miller79/scion#167). It is the one
// allow-list behind both the Hub's reincarnate gate and the broker's
// Manager.Reprovision guard. The values are runtime Name()s ("docker",
// "podman", "container", "docker-sandbox", whose sandboxes bind-mount the
// broker-local workspace like a container), plus "apple", which some brokers
// record as a profile Type for the Apple container runtime. Kubernetes, cloud
// runtimes, and empty or unknown values are refused (fail closed).
func IsLocalDiskRuntime(name string) bool {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "docker", "podman", "container", "apple", "docker-sandbox":
		return true
	default:
		return false
	}
}

type provisionedWorktreeRepoRootContextKey struct{}

// ContextWithProvisionedWorktreeRepoRoot records that the workspace at hand
// (opts.Workspace) is a broker-provisioned worktree-per-agent checkout —
// created by runtimebroker's tryProvisionWorktree, not by a user's
// --workspace override — whose git repo root is repoRoot. Modelled on
// ContextWithGitClone / ContextWithSharedWorkspace: broker-local, never on
// the wire.
//
// pkg/agent/run.go's Start consumes it (ProvisionedWorktreeRepoRootFromContext,
// via resolveStartRepoRoot) to set RunConfig.RepoRoot directly, rather than
// from the agent directory's recorded repository root — a broker-provisioned
// worktree is authoritative for this dispatch. This doc is the canonical
// statement of that rationale; other
// call sites point back here.
//
// The value is never a ScionConfig field (populated by unmarshaling
// templates, hub inline config, and --config files) or an AgentInfo field
// (agent-info.json lives in agentHome, which the container can write). The
// broker persists it in a broker-owned file under agentDir instead — see
// pkg/agent's repository root record (writeRepoRootRecord/readRepoRootRecord)
// — and run.go independently validates it against the real filesystem
// (provision.ValidateWorktreeForBase) before trusting it either way.
func ContextWithProvisionedWorktreeRepoRoot(ctx context.Context, repoRoot string) context.Context {
	return context.WithValue(ctx, provisionedWorktreeRepoRootContextKey{}, repoRoot)
}

// ProvisionedWorktreeRepoRootFromContext returns the repo root recorded by
// ContextWithProvisionedWorktreeRepoRoot, or "" if none was set (including
// every non-broker dispatch and every broker dispatch that is not a
// provisioned worktree — e.g. clone-per-agent or a user --workspace
// override).
func ProvisionedWorktreeRepoRootFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	v, _ := ctx.Value(provisionedWorktreeRepoRootContextKey{}).(string)
	return v
}

type harnessConfigPathContextKey struct{}

// ContextWithHarnessConfigPath records a pre-resolved local directory for the
// agent's harness-config (e.g. one hydrated from the Hub's storage backend).
// Provisioning uses it directly instead of searching the local filesystem.
func ContextWithHarnessConfigPath(ctx context.Context, path string) context.Context {
	return context.WithValue(ctx, harnessConfigPathContextKey{}, path)
}

// HarnessConfigPathFromContext returns the pre-resolved harness-config directory
// from the context, or "" if none was set.
func HarnessConfigPathFromContext(ctx context.Context) string {
	v, _ := ctx.Value(harnessConfigPathContextKey{}).(string)
	return v
}

type templateNameContextKey struct{}

// ContextWithTemplateName records the human-friendly template slug for the
// agent being provisioned. It is used for naming only (agent-info.json and
// labels) and never to locate or load a template.
func ContextWithTemplateName(ctx context.Context, name string) context.Context {
	return context.WithValue(ctx, templateNameContextKey{}, name)
}

// TemplateNameFromContext returns the template slug recorded by
// ContextWithTemplateName, or "" if none was set.
func TemplateNameFromContext(ctx context.Context) string {
	v, _ := ctx.Value(templateNameContextKey{}).(string)
	return v
}

type templateContentHashContextKey struct{}

// ContextWithTemplateContentHash records the Hub-level template content hash
// applied to the agent being provisioned, for recording in agent-info.json.
func ContextWithTemplateContentHash(ctx context.Context, hash string) context.Context {
	return context.WithValue(ctx, templateContentHashContextKey{}, hash)
}

// TemplateContentHashFromContext returns the Hub-level template content hash
// recorded by ContextWithTemplateContentHash, or "" if none was set.
func TemplateContentHashFromContext(ctx context.Context) string {
	v, _ := ctx.Value(templateContentHashContextKey{}).(string)
	return v
}

type harnessConfigContentHashContextKey struct{}

// ContextWithHarnessConfigContentHash records the Hub-level harness-config
// content hash applied to the agent being provisioned, for recording in
// agent-info.json.
func ContextWithHarnessConfigContentHash(ctx context.Context, hash string) context.Context {
	return context.WithValue(ctx, harnessConfigContentHashContextKey{}, hash)
}

// HarnessConfigContentHashFromContext returns the Hub-level harness-config
// content hash recorded by ContextWithHarnessConfigContentHash, or "" if none
// was set.
func HarnessConfigContentHashFromContext(ctx context.Context) string {
	v, _ := ctx.Value(harnessConfigContentHashContextKey{}).(string)
	return v
}

// HubAgentDefaults carries the Hub's operational agent_defaults limit/resource
// fields to a runtime broker, for application at the broker's LOW-precedence
// defaults tier.
//
// These four fields need no Hub-side resolution (unlike default_template and
// default_harness_config, which the Hub must resolve so it can stamp IDs and
// hashes), so they deliberately do NOT travel in AppliedConfig / InlineConfig.
// Anything the Hub stamps into InlineConfig arrives at the broker as
// top-of-chain and would outrank a template that sets max_turns explicitly —
// the exact precedence inversion this channel exists to avoid.
//
// The zero value means "the Hub supplied no defaults"; callers leave the
// pointer nil in that case so an unset field is indistinguishable on the wire
// from a Hub that predates the field. See design §3.2.3.
//
// AutoExposePorts is the Hub's auto-expose-ports default
// (SCION_AUTO_EXPOSE_PORTS). It is the lowest env tier: buildAgentEnv applies
// it only when no higher tier (hub-resolved env, template, harness-config
// env, scion-agent.json) left the key set. It is sent on start and restart as
// well as create, so a change to the Hub default reaches an agent at its next
// start.
//
// Resources and the three limit fields are also sent on start and restart:
// the broker applies them per start and never persists them into
// scion-agent.json (ptone/scion#4561, ptone/scion#623). A broker on this
// version that talks to an older Hub gets resources only on create, and the
// limits only on create (so after a restart the broker's own settings.yaml
// limit defaults apply instead).
type HubAgentDefaults struct {
	MaxTurns        int           `json:"maxTurns,omitempty"`
	MaxModelCalls   int           `json:"maxModelCalls,omitempty"`
	MaxDuration     string        `json:"maxDuration,omitempty"`
	Resources       *ResourceSpec `json:"resources,omitempty"`
	AutoExposePorts *bool         `json:"autoExposePorts,omitempty"`
	// Experiments lists the hub experiments that change what a broker does
	// for this dispatch and are enabled on the hub (for example
	// experiments.K8sNFSHome). The hub sends only names that are on; an
	// absent name is off.
	Experiments []string `json:"experiments,omitempty"`
	// Telemetry is the hub's default telemetry config. It is a DEFAULT,
	// not policy: the broker applies it at Start in base position, above
	// the broker settings telemetry applied at Start and below the agent's
	// own config telemetry (requester inline telemetry from older hubs,
	// and the stored config). Templates contribute no telemetry once
	// environment keys are ignored in templates (ptone/scion#4524). It is
	// applied per start and never persisted into scion-agent.json, so a
	// later hub change reaches the agent at its next start
	// (ptone/scion#4218). Note that ProvisionAgent already folds broker
	// settings telemetry into the stored config on create, so those
	// fields rank as agent config here (ptone/scion#4241).
	Telemetry *TelemetryConfig `json:"telemetry,omitempty"`
	// ImageTag is the tag the hub's image_tag setting selects for the
	// bundled scion-* images (ptone/scion#6625), already resolved and
	// expanded by the hub ("version", or an unset value on a release build,
	// becomes the hub's version). The hub sends it only when a tag applies:
	// a set value while hub.image_tag_setting is on, or the version default
	// while hub.image_tag_version_default is on. The broker applies it with config.RewriteImageTag and
	// config.RewriteImageRef to the image it resolves, before the
	// image_registry rewrite; an absent value leaves the image unchanged,
	// which is also what a broker that predates the field does.
	ImageTag string `json:"imageTag,omitempty"`
	// ImageDigests maps bundled scion-* image names (e.g. "scion-claude",
	// "scion-base") to immutable sha256:<64-hex> digests loaded from the
	// Hub's deploy-time manifest (ptone/scion#6858 Phase 4). Sent only when
	// hub.image_digest_pinning is enabled and a valid manifest is loaded;
	// omitted otherwise so older brokers and default dispatches are
	// unaffected.
	ImageDigests map[string]string `json:"imageDigests,omitempty"`
	// CreateKSA authorizes the broker to create the conventional Kubernetes
	// ServiceAccount (<gsa-account-id>) on GCP identity mode "assign" start
	// when the broker's own create_service_accounts setting is also enabled
	// (ptone/scion#7966). The Hub sets it only when
	// hub.k8s_workload_identity_setup is on and the assigned GCP service
	// account was minted by the Hub (Managed == true), never for BYO
	// accounts.
	CreateKSA bool `json:"createKSA,omitempty"`
	// LimitCeilings carries the Hub's operational agent_limits ceilings
	// (ptone/scion#9371). Applied per start on the broker after
	// FillDefaultLimits and never persisted to scion-agent.json.
	LimitCeilings *LimitCeilings `json:"limitCeilings,omitempty"`
	// MappedKubernetesServiceAccount is the Hub-managed Kubernetes
	// ServiceAccount name mapped to this dispatch's assigned GCP service
	// account (from broker_settings.kubernetesServiceAccountMappings;
	// ptone/scion#12041). When non-empty, it overrides any host-file
	// runtime_target.kubernetes_service_account_mappings entry for the same
	// GSA on this dispatch.
	MappedKubernetesServiceAccount string `json:"mappedKubernetesServiceAccount,omitempty"`
	// HomeStorage carries the Hub's live operational home_storage override
	// (ptone/scion#12085). Applied per start on Kubernetes Runtime Brokers:
	// for pending agents (first start) it overrides the broker's
	// server.project_storage.homes and homes_options (while the broker still
	// validates its own Layer-0 NFS share and pv_name); for already-recorded
	// NFS agents it keeps the recorded share/claim/subpath/leaf and applies
	// only operational timing/skeleton knobs on next start. Older brokers
	// ignore the unknown JSON field.
	HomeStorage *HubHomeStorageOverride `json:"homeStorage,omitempty"`
	// ResourceCeiling is the CPU and memory the Hub charged this dispatch
	// against its Runtime Broker's shared budget (ptone/scion#12807). The
	// broker compares the resource request it resolves at start (its own
	// settings default_resources, profile and harness-override tiers
	// included, which the Hub cannot see) against it and refuses the launch
	// before anything runs when the request exceeds it or cannot be parsed
	// (LaunchCodeResourceCeilingExceeded). Sent only for a dispatch the Hub
	// admitted against a shared budget; omitted otherwise.
	ResourceCeiling *ResourceCeiling `json:"resourceCeiling,omitempty"`
}

// ResourceCeiling bounds the resource request a Runtime Broker may resolve
// for one dispatch: CPU in millicores and memory in MiB, the units of the
// Hub's shared budget ledger. A request is measured per dimension as its
// requests value when set, else its limits value (the Kubernetes rule),
// and an unset dimension measures zero.
type ResourceCeiling struct {
	CPUMillis int64 `json:"cpuMillis,omitempty"`
	MemoryMiB int64 `json:"memoryMiB,omitempty"`
}

// IsEmpty reports whether no ceiling is set. Safe on a nil receiver.
func (c *ResourceCeiling) IsEmpty() bool {
	return c == nil || (c.CPUMillis <= 0 && c.MemoryMiB <= 0)
}

// HubHomeStorageOverride carries the Hub's live operational home_storage
// setting to a Runtime Broker per dispatch. Zero/empty fields inherit the
// broker's configured value or built-in default.
type HubHomeStorageOverride struct {
	Homes                  string `json:"homes,omitempty"`
	Leaf                   string `json:"leaf,omitempty"`
	StopGraceSeconds       int    `json:"stopGraceSeconds,omitempty"`
	TerminationWaitSeconds int    `json:"terminationWaitSeconds,omitempty"`
	SkeletonMaxBytes       int64  `json:"skeletonMaxBytes,omitempty"`
}

// IsEmpty reports whether no home storage override field is set.
func (h *HubHomeStorageOverride) IsEmpty() bool {
	if h == nil {
		return true
	}
	return h.Homes == "" && h.Leaf == "" &&
		h.StopGraceSeconds == 0 && h.TerminationWaitSeconds == 0 && h.SkeletonMaxBytes == 0
}

// ResolvedImageTag returns the hub-resolved image tag, or "" when the hub
// sent none. Safe on a nil receiver.
func (d *HubAgentDefaults) ResolvedImageTag() string {
	if d == nil {
		return ""
	}
	return d.ImageTag
}

// ResolvedImageDigests returns the hub-resolved deploy-time image digest map,
// or nil when the hub sent none. Safe on a nil receiver.
func (d *HubAgentDefaults) ResolvedImageDigests() map[string]string {
	if d == nil || len(d.ImageDigests) == 0 {
		return nil
	}
	return d.ImageDigests
}

// ExperimentEnabled reports whether the hub sent name as enabled.
func (d *HubAgentDefaults) ExperimentEnabled(name string) bool {
	if d == nil {
		return false
	}
	for _, e := range d.Experiments {
		if e == name {
			return true
		}
	}
	return false
}

// TelemetryDefault returns the hub's default telemetry config, or nil when
// the hub sent none. Safe on a nil receiver.
func (d *HubAgentDefaults) TelemetryDefault() *TelemetryConfig {
	if d == nil {
		return nil
	}
	return d.Telemetry
}

// IsEmpty reports whether no default carries a value. An empty set is not put
// on the wire, which is what keeps file-mode dispatch byte-identical to the
// pre-change behaviour (the file-mode snapshot leaves these fields zero).
func (d *HubAgentDefaults) IsEmpty() bool {
	if d == nil {
		return true
	}
	return d.MaxTurns == 0 && d.MaxModelCalls == 0 && d.MaxDuration == "" && d.Resources == nil &&
		d.AutoExposePorts == nil && len(d.Experiments) == 0 && d.Telemetry == nil && d.ImageTag == "" &&
		len(d.ImageDigests) == 0 && !d.CreateKSA && d.LimitCeilings.IsEmpty() && d.MappedKubernetesServiceAccount == "" &&
		d.HomeStorage.IsEmpty() && d.ResourceCeiling.IsEmpty()
}

// EnvAutoExposePorts is the env key that enables in-container port
// auto-exposure (read by sciontool's autoexpose.ConfigFromEnv).
const EnvAutoExposePorts = "SCION_AUTO_EXPOSE_PORTS"

// DefaultEnv returns the env entries the Hub defaults contribute at the
// lowest env tier, or nil when there are none. Callers apply each entry only
// when the key is otherwise unset.
func (d *HubAgentDefaults) DefaultEnv() map[string]string {
	if d == nil || d.AutoExposePorts == nil {
		return nil
	}
	return map[string]string{EnvAutoExposePorts: strconv.FormatBool(*d.AutoExposePorts)}
}

type hubAgentDefaultsContextKey struct{}

// ContextWithHubAgentDefaults records the Hub's operational agent_defaults on
// the context so provisioning can apply them at its own low-precedence tier.
// Modelled on ContextWithBrokerMode / ContextWithHarnessConfigPath: the value
// rides the context rather than growing ProvisionAgent's already-long
// parameter list.
func ContextWithHubAgentDefaults(ctx context.Context, d *HubAgentDefaults) context.Context {
	return context.WithValue(ctx, hubAgentDefaultsContextKey{}, d)
}

// HubAgentDefaultsFromContext returns the Hub's operational agent_defaults from
// the context, or nil if the Hub sent none (local mode, file-mode Hub, or a Hub
// that predates the field).
func HubAgentDefaultsFromContext(ctx context.Context) *HubAgentDefaults {
	if ctx == nil {
		return nil
	}
	v, _ := ctx.Value(hubAgentDefaultsContextKey{}).(*HubAgentDefaults)
	return v
}

// PriorStatus records the agent's last known activity status from the Hub
// before a start, resume, or restart dispatch (ptone/scion#8900). It is used
// to build status-aware resume/restart notices without overwriting prompt.md
// or setting SCION_INITIAL_TASK=1.
type PriorStatus struct {
	Activity string    `json:"activity,omitempty"`
	Summary  string    `json:"summary,omitempty"`
	At       time.Time `json:"at,omitempty"`
}

type StartOptions struct {
	Name                     string
	Task                     string
	TaskIsFallback           bool // Task was populated from stored config fallback (AppliedConfig.Task), not an explicit user prompt
	PriorStatus              *PriorStatus
	WakeForMessage           bool                                           // start was triggered by a waking message
	OnDeferredResumePrepare  func(wake, standalone string, ready ReadySpec) `json:"-"` // broker hook: register unarmed entry before Runtime.Run; nil outside the broker
	OnDeferredResume         func(wake, standalone string)                  `json:"-"` // broker hook: arm TTL timer after Runtime.Run succeeds; nil outside the broker
	OnDeferredResumeCancel   func()                                         `json:"-"` // broker hook: drop pending entry on Run failure or memory restore; nil outside the broker
	Template                 string
	TemplateName             string // Human-friendly template slug (overrides Template for labels when hydration replaces Template with a cache path)
	TemplateContentHash      string // Hub-level template content hash applied to this agent (for agent-info.json)
	Profile                  string
	HarnessConfig            string
	HarnessConfigPath        string // Resolved local dir for the harness-config (set when hydrated from the Hub); bypasses on-disk FindHarnessConfigDir lookup
	HarnessConfigID          string // Hub harness-config record ID of the hydrated HarnessConfigPath (set with it by the broker); empty otherwise
	HarnessConfigContentHash string // Hub-level harness-config content hash applied to this agent (for agent-info.json)
	HarnessAuth              string // Late-binding override for auth_selected_type (api-key, oauth-token, auth-file, vertex-ai, bedrock)
	Image                    string
	SourceTag                string // Explicit Substrate Tag ref override ("<tag>" or "<atespace>/<tag>") for fresh actor launch
	ProjectPath              string
	Env                      map[string]string
	ResolvedSecrets          []ResolvedSecret
	BrokerMode               bool // When true, auth gathering skips local sources (broker env + filesystem)
	// HostedMode is true when the Runtime Broker serving this start runs
	// on a hosted server (not workstation mode). Member-written config is
	// then checked by pkg/hostedguard. Unlike BrokerMode, which is true for
	// every Hub dispatch, it is false on a workstation.
	HostedMode bool
	// RecordedOriginURL is the broker-recorded origin for the project (the hub
	// project's repository), captured from GitClone before the linked-checkout
	// route clears GitClone. It is threaded to worktree creation so the git-lfs
	// endpoint is pinned from this trusted origin rather than the live,
	// agent-writable remote.origin.url. Empty when there is no recorded origin.
	RecordedOriginURL string
	// TrustedHubEndpoint is the broker's own operator-derived resolution of
	// the hub endpoint — set only in BrokerMode, only from the request
	// HubEndpoint, the hub connection endpoint, or this broker's configured
	// HubEndpoint (never from ResolvedEnv/Config.Env, which a project or
	// template creator controls). It is empty when none
	// of those operator tiers produced a value, even if Env's own
	// SCION_HUB_ENDPOINT is non-empty. Runtime.Run's substrate egress
	// allowlist is the one consumer that must read this field instead of
	// Env["SCION_HUB_ENDPOINT"] — see pkg/agent/run.go and
	// pkg/runtime/substrate_egress.go.
	TrustedHubEndpoint string
	// InitFirewall is the broker's operator-derived egress firewall policy
	// (extra allowed domains and SSH opt-in). Set only by the broker from
	// operator-controlled configuration, never from Env, templates,
	// harness-configs, or secrets. Forwarded verbatim to RunConfig.InitFirewall
	// and rendered only into the netns-setup container's argv when
	// SCION_INIT_FIREWALL is effective.
	InitFirewall    firewallpolicy.Policy
	Detached        *bool
	Resume          bool
	NoAuth          bool
	Branch          string
	Workspace       string
	GitClone        *GitCloneConfig // When set, skip workspace creation; sciontool clones inside container
	SharedWorkspace bool            // When true, workspace is a shared git clone (git-workspace hybrid); skip worktree, configure credential helper
	// HubProjectID is the Hub-supplied project ID of a broker dispatch (set
	// by the broker from the request, never from agent or workspace state).
	// It locates a shared-workspace project's broker-side external agents
	// root; see config.AgentsRootForProject. Empty for local CLI starts.
	HubProjectID string `json:"-"`
	// SharedWorkspaceClone holds the clone settings of a shared-plain git
	// project's workspace. Set only with SharedWorkspace and without
	// GitClone. It does not change how the workspace is mounted or created:
	// only the Kubernetes runtime uses it, through RunConfig.GitCloneForInit,
	// so the workspace-provision init container clones into an NFS-backed
	// shared workspace that has not been cloned yet.
	SharedWorkspaceClone *GitCloneConfig
	// GitSSH carries the project's verified SSH key and pinned known_hosts for
	// an SSH project remote, sent by the Hub when the git.project_ssh_key
	// experiment is enabled (design §3.9.3). Held in memory only.
	GitSSH *ProvisionGitSSH `json:"-"`
	// FreshProvision marks this dispatch as a create, not a start or restart:
	// GetAgent wipes and re-clones an existing populated workspace only when
	// this is set, so a same-named leftover agent directory is not confused
	// with a start/restart that must preserve un-pushed work
	// (GoogleCloudPlatform/scion#1931).
	FreshProvision    bool
	TelemetryOverride *bool        // Explicit telemetry override from CLI flags (--enable-telemetry / --disable-telemetry)
	InlineConfig      *ScionConfig // Inline config from --config flag, merged over template config
	SharedDirs        []SharedDir  // Project-level shared directories (from Hub, merged with settings)
	ExtraHosts        []string     // Extra --add-host entries for container networking (e.g. "example.com:host-gateway")

	// AppSnapshot carries the bound Scion Application snapshot to mount RO at
	// /scion-volumes/<mountName> along with its materialized host directory
	// (ptone/scion#11027).
	AppSnapshot        *AppSnapshotMount
	AppSnapshotHostDir string

	// EmptyPerAgentWorkspace gives the agent a private, initially empty,
	// non-git workspace at <projectDir>/agents/<slug>/workspace (design
	// #2703). Mutually exclusive with Workspace, GitClone and SharedWorkspace.
	EmptyPerAgentWorkspace bool

	// ProjectPreStartHookScript is the project-owner-supplied shell script
	// inlined from the project's active ProjectPreStartHook at agent-create
	// time. If non-empty, the broker writes it to pre-start.d/30-project-custom
	// before the agent container starts.
	ProjectPreStartHookScript string

	// HomeFiles are create-only files written under .scion/ in the agent home
	// directory during fresh provisioning before the harness starts. Ignored on
	// resume, start, restart, and reprovision.
	HomeFiles []HomeFile

	// GitHubTokenInstallationOnly, set by the Hub on create/start/restart for
	// agents with GitHubTokenPreference == "installation" (Stage 2 §5.1a),
	// instructs the broker/agent env builder to refuse broker-host env
	// passthrough and non-Hub config/bundle/settings injection for blocked
	// GitHub token env keys (api.IsBlockedInstallationGitHubEnvKey). Only the
	// Hub-minted installation token carried in ResolvedEnv may supply
	// GITHUB_TOKEN.
	GitHubTokenInstallationOnly bool

	// Checkpoint, when set, is called by the runtime immediately before each
	// resource-creating call (an async launch's pre-create gate, design
	// t1-async-create-v11.md §3.8.3). A non-nil error stops the launch
	// before that resource is created, and the runtime returns it (wrapped).
	// step names the resource about to be created (e.g. "secrets",
	// "pod_create"). Nil (the synchronous path) means no gate.
	Checkpoint func(ctx context.Context, step string) error
	// OnResourceCreated, when set, is called by the runtime after each true
	// create of a launch-owned runtime resource, with the created object's
	// identity (design §3.8.4), so an aborted launch can delete exactly what
	// it created. Nil (the synchronous path) means nothing is recorded.
	// Setting it also makes the caller the owner of a failed or cancelled
	// start's cleanup: the runtime then skips its own start cleanup and
	// leaves the reported resources to the caller. Set both hooks together.
	OnResourceCreated func(ResourceHandle)
	// Progress, when set, is called by the runtime when an async launch
	// reaches a new step (a LaunchStep* value) between resource-creating
	// calls, e.g. while a pod is scheduled or its container is created
	// (design wave 3 §3 E-b, ptone/scion#4670). message is fixed text for
	// the step and never carries runtime detail. The hook must not block:
	// the runtime calls it inline. Nil (the synchronous path) means no
	// progress is reported.
	Progress func(step, message string)

	// TrackRuntimeStart begins broker-owned evidence tracking for the actual
	// runtime launch. Its completion callback records whether that launch failed.
	// Set only by a broker dispatch; never serialized.
	TrackRuntimeStart func(runID string) func(failed bool) `json:"-"`

	// ObserveResourceCreated, when set, is also called after each true
	// create of a launch resource (on the synchronous path as well). It
	// only observes: unlike OnResourceCreated it never changes who cleans
	// up a failed start. See runtime.RunConfig.ObserveResourceCreated.
	ObserveResourceCreated func(ResourceHandle)

	// RunID is the per-run identity minted by the hub for this create/start
	// dispatch (ptone/scion#2550). It is applied to the runtime entry as the
	// LabelRunID label. When empty (local/CLI mode, or an older hub) the
	// agent manager mints a UUID itself, so every new entry carries one.
	RunID string

	// ResolvedKubernetesServiceAccountName is the Kubernetes ServiceAccount
	// resolved by the broker from the operator-configured GSA mapping;
	// applied over the template and persisted config at start, when
	// non-empty. It is not part of InlineConfig because it must also apply
	// when starting or restarting an existing agent, whose Kubernetes config
	// otherwise comes only from the template chain and the persisted config,
	// not from InlineConfig.
	ResolvedKubernetesServiceAccountName string

	// KubernetesBlockIdentity is set by the broker when the dispatch's GCP
	// identity mode resolved to "block" on the Kubernetes runtime
	// (ptone/scion#4034). The pod then runs as its ServiceAccountName, or as
	// the namespace's default ServiceAccount when that is empty, replacing
	// any template or persisted serviceAccountName, with the Kubernetes API
	// token not mounted and a node selector for Workload Identity nodes.
	// Like ResolvedKubernetesServiceAccountName it is never persisted, so it
	// is recomputed on every dispatch.
	KubernetesBlockIdentity *KubernetesBlockIdentity

	// CloudRunIdentity is set by the broker when the dispatch targets the
	// Cloud Run runtime and the hub sent the hub.cloudrun_native_identity
	// experiment: the instance then runs as its ServiceAccount. Nil keeps
	// the runtime's configured account. It is per dispatch and never
	// persisted, so it is recomputed on every start.
	CloudRunIdentity *CloudRunIdentity `json:"-"`

	// Persistence is the agent's stamped persistence, sent by the hub on
	// every dispatch. Ephemeral gives the agent a fresh home and workspace
	// at every start on a runtime that supports it; other runtimes refuse
	// it. It is per dispatch and never persisted.
	Persistence Persistence `json:"-"`

	// ResolvedPlacement is the Kubernetes placement (node selector,
	// tolerations, runtime class) the agent runtime server resolved for this
	// start from its settings (ptone/scion#5085), and PlacementResolved
	// records that the server ran that resolution (ResolvedPlacement may
	// then be nil: nothing configured, or not a Kubernetes runtime).
	// Manager.Start applies it over the agent's own kubernetes block with
	// config.ApplyPlacement. Never persisted: recomputed on every start.
	ResolvedPlacement *ResolvedPlacement `json:"-"`
	PlacementResolved bool               `json:"-"`

	// HostCredentialFiles is set by a co-located workstation broker whose
	// host-credential policy allows it (hub on loopback, dev auth,
	// use_host_credentials on). In broker mode the agent manager then reads
	// the harness-declared credential files from the broker user's home and
	// adds them as file secrets, unless a resolved secret with the same name
	// or target already exists. Like KubernetesBlockIdentity it is never
	// persisted, so it is recomputed on every dispatch.
	HostCredentialFiles bool

	// HubIssuedToken is the agent token the hub issued for this start, set
	// only by the runtime broker: the create request's dedicated agent token,
	// or on start and restart the resolved env SCION_AUTH_TOKEN that the hub
	// classified as secret-bootstrap. In BrokerMode it is the agent's only
	// hub credential; a SCION_AUTH_TOKEN from any other source is dropped.
	// Like HostCredentialFiles it is never persisted.
	HubIssuedToken string `json:"-"`

	// RerenderKeys are the provision-rendered config keys
	// (RerenderableConfigKeys) whose files this start renders again before
	// the container starts, from the hub inline config's ChangedFields and
	// ClearedFields (RerenderConfigKeys). A key whose rendered result is
	// unchanged since its last render is not written again. Set by the
	// Runtime Broker; never persisted.
	RerenderKeys []string

	// TemplateEnvSource is a local template path (hydrated by the broker on a
	// start or restart of an agent with a Hub template) used only to compute
	// the template env fallback (ptone/scion#4524). Unlike Template, it never
	// affects image, harness-config or agent config resolution.
	TemplateEnvSource string

	// MoveReincarnationID, on the provision of a forced move (the
	// fresh-agent-dir expectation), is the move's reincarnation ID. The
	// provision writes it into the agent directory it creates, as the move
	// marker, before anything else; a rollback delete removes only
	// directories marked with it.
	MoveReincarnationID string

	// WorkspaceSource, when set to WorkspaceSourceMoveBundle ("move-bundle"),
	// instructs a marker-guarded fresh provision to leave the workspace
	// directory empty (no clone, no worktree, no empty-repo init) while
	// rendering $HOME normally so move-bundle/import can populate it.
	WorkspaceSource string

	// ResetHome, on a reprovision only (Manager.Reprovision), moves the
	// agent's existing home aside after every precondition has passed, so
	// the reprovision composes a fresh home (a harness switch,
	// ptone/scion#7757). ResetHomeID names the reset: it is recorded in the
	// agent directory and names the moved-aside directory. It must match
	// ValidResetHomeID.
	ResetHome   bool
	ResetHomeID string
}

// KubernetesBlockIdentity describes how a GCP identity "block" pod runs on
// the Kubernetes runtime. See StartOptions.KubernetesBlockIdentity.
type KubernetesBlockIdentity struct {
	// ServiceAccountName is the operator-configured block ServiceAccount,
	// or empty for the namespace's default ServiceAccount.
	ServiceAccountName string
}

// CloudRunIdentity is the broker-resolved instance identity for one Cloud Run
// dispatch. Nil = gate off / not Cloud Run: the runtime uses its configured
// account. Non-nil with an empty ServiceAccount is invalid and the runtime
// refuses it (fail closed). See StartOptions.CloudRunIdentity.
type CloudRunIdentity struct {
	// ServiceAccount is the account the instance runs as (the assigned
	// account, the block account, or a flat instance's configured account).
	ServiceAccount string
	// Mode is the GCP identity mode as resolved, before the metadata env
	// rewrite: "assign", "block" or "passthrough".
	Mode string
}

// ResourceHandle identifies one runtime resource created during a launch
// (design t1-async-create-v11.md §3.8.4), reported by the runtime via
// StartOptions.OnResourceCreated after each true create. UID is the
// identity a cleanup deletes by: the Kubernetes object UID, the
// container ID for container runtimes, or, for Cloud Run instances and
// sandboxes, the launch's run ID (scion.run_id), checked against the
// resource's run label (a sandbox's: its state entry's) before deleting.
// Namespace is empty for runtimes that have no namespaces.
type ResourceHandle struct {
	Kind      string // one of the ResourceKind* constants
	Namespace string
	Name      string
	UID       string
}

// LabelRunID is the runtime label carrying an entry's per-run identity
// (StartOptions.RunID, AgentInfo.RunID). A delete carrying a run ID only
// targets the entry with that label (ptone/scion#2550).
const LabelRunID = "scion.run_id"

// LabelRuntimeBrokerID is the reserved runtime label naming the flat
// Runtime Broker instance that owns a runtime object (ptone/scion#3274).
// Only the owning instance sets it, before the object becomes visible;
// caller, template or agent labels never set or replace it.
const LabelRuntimeBrokerID = "scion.runtime_broker_id"

// LabelAgentID is the runtime label carrying an agent's immutable Hub agent
// ID. A start sets it on the main object, and the Kubernetes runtime copies
// it from the run labels onto every per-launch child object.
const LabelAgentID = "agent_id"

// Error-detail keys a runtime broker sets on a start or restart failure
// that happened inside Manager.Start (ptone/scion#2550). By then the broker
// has acted: Start may already have removed the previous same-name entry
// (and restart has stopped it) and may have created a new entry labelled
// with the requested run. The hub must therefore not revert its run ID to
// the previous one. An error without DetailStartAttempted is a rejection
// from before Manager.Start, or from a broker that predates the marker.
const (
	// BrokerErrorDetailStartAttempted is true when the failure came from
	// Manager.Start.
	BrokerErrorDetailStartAttempted = "startAttempted"
	// BrokerErrorDetailRunID carries the run ID the failed start used,
	// when it had one.
	BrokerErrorDetailRunID = "runId"
	// BrokerErrorDetailCurrentRunID carries the run the runtime holds for
	// the agent after the failed start, from one re-list of every runtime
	// on the broker (scoped to the request's project) on the failure path:
	// the scion.run_id of the agent's single container entry, or "" when it
	// is unlabelled or entries of several runs exist (so a delete falls back
	// to the by-name resolution). It is absent when no container entry is
	// left on any runtime, or when the re-list failed; the hub then keeps
	// the run it minted. When present, the hub records it in place of the
	// run it minted, so its next delete targets what actually exists.
	BrokerErrorDetailCurrentRunID = "currentRunId"
)

// BrokerErrorCodeRunMismatch is the broker error code of the 404 a stop or
// delete naming a run gets when another run holds the agent's name
// (ptone/scion#2550). Its details carry BrokerErrorDetailRunID (the run the
// stop or delete named) and, when known, BrokerErrorDetailCurrentRunID (the
// run that holds the name: the runtime entry's, or an in-flight launch's).
// On a delete, a non-empty currentRunId that differs from runId means the
// hub must not finalize the agent's row: that run is still on the broker
// (ptone/scion#3080). Without one, the delete's 404 is "not found" as before.
const BrokerErrorCodeRunMismatch = "run_mismatch"

// Error-detail keys a runtime broker sets on a runtime_unavailable 503 that
// refuses a dispatch because the Hub's stored profiles cannot resolve its
// runtime profile (ptone/scion#4955): a requested or saved profile the
// stored profiles lack, an active_profile that does not resolve, or a
// stored profile whose runtime is not defined. The Hub writes its own
// client text for it, naming the profile; the broker's text is not relayed.
// The wire code stays runtime_unavailable, so every Hub classification of
// that code is unchanged.
const (
	// BrokerErrorDetailReason is the refusal's reason; see
	// BrokerErrorReasonProfileUnresolved.
	BrokerErrorDetailReason = "reason"
	// BrokerErrorDetailProfile is the profile that does not resolve; ""
	// when the dispatch needed the default profile and active_profile is
	// unset.
	BrokerErrorDetailProfile = "profile"
	// BrokerErrorReasonProfileUnresolved is the BrokerErrorDetailReason
	// value for a stored-profile miss.
	BrokerErrorReasonProfileUnresolved = "profile_unresolved"
)

// ResourceHandle.Kind values.
const (
	ResourceKindSecret              = "secret"
	ResourceKindSecretProviderClass = "secretproviderclass"
	ResourceKindPod                 = "pod"
	ResourceKindContainer           = "container"
	// ResourceKindSandbox is a cloudrun-sandbox sandbox; its handle's UID
	// is the launch's run ID, not a container ID.
	ResourceKindSandbox = "sandbox"
	// ResourceKindCloudRunInstance is a Cloud Run Instances API instance;
	// its handle's Namespace is the runtime's parent
	// (projects/<p>/locations/<l>), Name the instance ID and UID the
	// launch's run ID.
	ResourceKindCloudRunInstance = "cloudrun_instance"
	// ResourceKindSubstrateActor is an Agent Substrate actor; its handle's
	// Namespace is the atespace, Name the actor name, and UID the
	// server-assigned actor UID from CreateActor.
	ResourceKindSubstrateActor = "substrate_actor"
)

type StatusEvent struct {
	AgentID   string `json:"agent_id"`
	Status    string `json:"status"`
	Message   string `json:"message,omitempty"`
	Timestamp string `json:"timestamp"`
}

// Visibility constants for resource access control (skills, templates, harness configs).
const (
	VisibilityPrivate = "private" // Only the owner can access
	VisibilityTeam    = "team"    // Team members can access
	VisibilityPublic  = "public"  // Anyone can access (read-only)
)

// ProjectInfo contains metadata about a project (project/agent group).
// It supports both local/solo mode and hosted/distributed mode.
type ProjectInfo struct {
	// Identity fields
	ID   string `json:"id,omitempty"` // UUID (hosted) or empty (solo)
	Name string `json:"name"`         // Human-friendly display name
	Slug string `json:"slug"`         // URL-safe identifier

	// Location
	Path string `json:"path,omitempty"` // Filesystem path (solo mode)

	// Timestamps
	Created time.Time `json:"created,omitempty"` // When the project was created
	Updated time.Time `json:"updated,omitempty"` // Last modification timestamp

	// Ownership
	CreatedBy string `json:"createdBy,omitempty"` // User/system that created the project
	OwnerID   string `json:"ownerId,omitempty"`   // Current owner user ID

	// Metadata
	Labels      map[string]string `json:"labels,omitempty"`
	Annotations map[string]string `json:"annotations,omitempty"`

	// Hosted mode fields
	HubEndpoint string `json:"hubEndpoint,omitempty"` // Scion Hub URL if registered

	// Statistics (computed, not persisted)
	AgentCount int `json:"agentCount,omitempty"` // Number of agents in this project
}

// ProjectID returns the hosted-format project ID (<uuid>__<slug>) if available,
// otherwise returns the Name or Slug as a fallback.
func (g *ProjectInfo) ProjectID() string {
	if g.ID != "" && g.Slug != "" {
		return g.ID + ProjectIDSeparator + g.Slug
	}
	if g.Slug != "" {
		return g.Slug
	}
	return g.Name
}
