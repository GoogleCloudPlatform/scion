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
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime/substrate"
	"github.com/GoogleCloudPlatform/scion/pkg/substratecaps"
	"github.com/GoogleCloudPlatform/scion/pkg/substrateenv"
	ateapipb "github.com/GoogleCloudPlatform/scion/third_party/ateapipb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// substrateServeEntrypointVersion is folded into the template's
// content-address (substrate-runtime.md §3) so a change to the
// `sciontool substrate-serve` protocol forces a new template rather than
// silently reusing a golden snapshot built against the old one.
//   - v2: absolute "/usr/local/bin/sciontool" Command hardening.
//   - v3: MintActorJwt bootstrap authentication protocol (ActorMetadataDataSource
//     projection + bootstrap verifier env vars, fail-closed default).
const substrateServeEntrypointVersion = "substrate-serve/v3"

// bootstrapTemplateAuth captures the non-secret, cluster-wide bootstrap
// authentication configuration baked into an ActorTemplate (substrate-runtime.md
// §3, §5.2). Both buildActorTemplate and substrateTemplateName take this value
// so any change to auth mode, issuer, audience, or public JWKS produces a new
// content-addressed template rather than reusing a stale golden snapshot.
type bootstrapTemplateAuth struct {
	Mode     string
	Issuer   string
	Audience string
	JWKSJSON string
}

func normalizeBootstrapTemplateAuth(auth bootstrapTemplateAuth) bootstrapTemplateAuth {
	if auth.Mode == "" {
		auth.Mode = config.SubstrateBootstrapAuthActorJWT
	}
	if auth.Mode == config.SubstrateBootstrapAuthActorJWT && auth.Audience == "" {
		auth.Audience = substrateenv.BootstrapJWTAudienceDefault
	}
	return auth
}

func bootstrapAuthCacheKey(auth bootstrapTemplateAuth) string {
	auth = normalizeBootstrapTemplateAuth(auth)
	if auth.Mode == config.SubstrateBootstrapAuthFirstWins {
		return "auth(mode=" + auth.Mode + ")"
	}
	jwksHash := sha256.Sum256([]byte(auth.JWKSJSON))
	return fmt.Sprintf("auth(mode=%s,iss=%s,aud=%s,jwks=%s)",
		auth.Mode, auth.Issuer, auth.Audience, hex.EncodeToString(jwksHash[:]))
}

// substrateServePort is the TCP port substrate-serve listens on inside the
// actor: the --addr flag's default (":80") in
// cmd/sciontool/commands/substrate_serve.go. buildActorTemplate's Command
// passes no --addr, so the control server always binds this port, which is
// also the port the inbound router targets by default.
const substrateServePort = 80

// substrateWakeupProbeTimeoutSeconds is how long Substrate keeps polling the
// wakeup probe before it fails the wakeup and moves the actor to
// ACTOR_STATE_CRASHED. Substrate's own default is 30s. 120s is deliberately
// conservative:
//
//   - On a cold boot (the golden actor, or any actor started without a
//     snapshot), substrate-serve runs the rootfs fixup and the self-binary
//     integrity check synchronously before it starts listening (see
//     runSubstrateServe). On a slow or busy worker that, plus process start,
//     can approach 30s, and a false failure there fails the whole template.
//   - On a restore, the listener is part of the checkpointed memory, so the
//     first poll normally answers and this bound is never approached.
//   - A broken image (for example a sciontool without substrate-serve, which
//     exits at once) still fails within two minutes: inside
//     defaultTemplateReadyTimeout (10m) for the golden actor, and inside
//     defaultHealthzTimeout (5m), the client-side wait that runs after
//     ResumeActor returns.
const substrateWakeupProbeTimeoutSeconds = 120

// substrateWakeupProbe returns the wakeup probe for the agent container: GET
// substrateHealthzPath on substrateServePort. healthz needs no auth and
// always answers 200 once the control server is up, whatever lifecycle state
// it reports (pkg/sciontool/substrate's HealthzResponse), so the probe
// passes on both a fresh golden boot ("awaiting-bootstrap") and a resumed,
// bootstrapped actor ("running" or "init-failed"). It gates each wakeup on
// substrate-serve actually serving: the probe is polled on every wakeup,
// including a cold boot, and a miss within the timeout crashes the actor
// (ateapi.proto, WakeupProbe). The golden actor's cold boot is
// gated the same way, so an image whose entrypoint exits fails template
// creation rather than producing a golden that cannot be restored.
// Substrate's API guide further states that when every container declares
// a probe, the golden snapshot is taken once the probe has answered,
// instead of after a fixed warm-up delay.
//
// A fresh value on every call, so no caller can mutate a shared probe and
// change what substrateTemplateName hashes without changing its input.
func substrateWakeupProbe() *ateapipb.WakeupProbe {
	return &ateapipb.WakeupProbe{
		HttpGet: &ateapipb.HttpGetAction{
			Path: substrateHealthzPath,
			Port: substrateServePort,
		},
		TimeoutSeconds: substrateWakeupProbeTimeoutSeconds,
	}
}

// substrateWakeupProbeCacheKey renders the wakeup probe into a stable string
// for substrateTemplateName's hash input, from the same value
// buildActorTemplate sets, so a change to the probe's path, port or timeout
// always produces a new template name.
func substrateWakeupProbeCacheKey() string {
	p := substrateWakeupProbe()
	return fmt.Sprintf("wakeup(path=%s,port=%d,timeout=%d)",
		p.GetHttpGet().GetPath(), p.GetHttpGet().GetPort(), p.GetTimeoutSeconds())
}

// substrateContainerCapabilitiesAdd lists the Linux capabilities
// buildActorTemplate grants on top of Substrate's default set. It is
// substratecaps.Names() — the single source of truth shared with
// checkPrivilegeDropFeasible (cmd/sciontool/commands), so the template and
// the /bootstrap precondition that verifies it can never drift apart — see
// package substratecaps's doc comment for why a leaf package, and
// substratecaps.Required for what each capability is for and the evidence
// behind it. This is also the hash input for substrateTemplateName
// (below), so any future change here also changes the template's
// content-address, forcing a new golden template instead of silently
// reusing one built without the capabilities a code change just added or
// removed.
var substrateContainerCapabilitiesAdd = substratecaps.Names()

// substrateTemplateNamePrefix identifies ActorTemplates created and managed
// by Scion. Template GC only considers templates with this prefix inside a
// scion-prefixed atespace.
const substrateTemplateNamePrefix = "scion-"

// defaultTemplateReadyTimeout bounds how long Run waits for a newly created
// ActorTemplate's golden snapshot to become ready, when
// V1SubstrateConfig.TemplateReadyTimeout is unset.
const defaultTemplateReadyTimeout = 10 * time.Minute

// templateReadyPollInterval is how often Run re-polls GetActorTemplate
// while waiting for the golden snapshot.
const templateReadyPollInterval = 5 * time.Second

// substrateDefaultMemoryLimit is the actor memory limit used when neither
// resources.limits.memory nor resources.requests.memory is set. Substrate v1
// requires both a CPU and a memory limit on every ActorTemplate.
const substrateDefaultMemoryLimit = "4Gi"

// substrateDefaultCPULimit is the actor CPU limit used when neither
// resources.limits.cpu nor resources.requests.cpu is set (matching
// config.BuiltinDefaultResources).
const substrateDefaultCPULimit = "2"

// substrateTemplateName computes the content-addressed ActorTemplate name
// (substrate-runtime.md §3). Same inputs always produce the same name,
// so concurrent Runs for the same effective template converge on one
// CreateActorTemplate instead of racing to create distinct ones.
//
// The hash covers every input that changes what buildActorTemplate
// produces: image digest, worker selector, snapshot storage location, the
// *effective* resource limits (resolved the same way buildActorTemplate
// resolves them, so a change to a default never silently reuses an old
// golden template), the snapshot fidelity and golden-snapshot mode, the
// container's added capabilities, the entrypoint version, the container's
// wakeup probe, and the conditional egress trust bundle inputs (appended
// only when non-empty) — every template-content input listed in
// substrate-runtime.md §3. All of these are template content, so changing
// any of them in settings — or in this runtime's own code — must not
// silently reuse a stale golden template.
func substrateTemplateName(imageDigest string, sc config.V1SubstrateConfig, resources *api.ResourceSpec, auth bootstrapTemplateAuth) string {
	h := sha256.New()
	// hash.Hash.Write never returns an error (see the hash.Hash doc
	// comment), so the error from Fprintf is deliberately discarded rather
	// than checked.
	_, _ = fmt.Fprintf(h, "v1|%s|%s|%s|%s|%s|%s|%s|%s|%s|%s",
		imageDigest,
		workerSelectorCacheKey(sc.WorkerSelector),
		sc.SnapshotStorage,
		substrateLimitsCacheKey(resources),
		ateapipb.SnapshotFidelity_SNAPSHOT_FIDELITY_MEMORY,
		ateapipb.GoldenSnapshotMode_GOLDEN_SNAPSHOT_MODE_ENABLED,
		strings.Join(substrateContainerCapabilitiesAdd, ","),
		substrateServeEntrypointVersion,
		substrateWakeupProbeCacheKey(),
		bootstrapAuthCacheKey(auth),
	)
	// Projected trust bundles (and the exact TrustBundleVarNames env vars set
	// on the container) are appended as their own hash-input segments ONLY
	// when trust-bundle projection is enabled: buildActorTemplate's output
	// genuinely differs (a trust_bundle data source and the CA env vars).
	// When unset (off), nothing is appended so the content-address remains
	// unchanged.
	if trustBundles := substrate.ResolvedEgressTrustBundles(sc); len(trustBundles) > 0 {
		_, _ = fmt.Fprintf(h, "|%s|%s",
			strings.Join(trustBundles, ","),
			strings.Join(substrateenv.TrustBundleVarNames, ","),
		)
	}
	sum := hex.EncodeToString(h.Sum(nil))
	return substrateTemplateNamePrefix + sum[:12]
}

// workerSelectorCacheKey renders a worker-selector match-labels map into a
// stable string for substrateTemplateName's hash input: sorted by key, so
// map iteration order never changes the hash.
func workerSelectorCacheKey(m map[string]string) string {
	if len(m) == 0 {
		return ""
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for i, k := range keys {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(k)
		b.WriteByte('=')
		b.WriteString(m[k])
	}
	return b.String()
}

// substrateLimitsCacheKey renders the effective template limits for
// substrateTemplateName's hash input. An unparsable quantity hashes as its
// raw text; buildActorTemplate rejects it before any template is created.
func substrateLimitsCacheKey(resources *api.ResourceSpec) string {
	limits, err := substrateTemplateLimits(resources)
	if err != nil {
		cpu, mem := substrateLimitQuantities(resources)
		return fmt.Sprintf("limits(cpu=%s,mem=%s)", cpu, mem)
	}
	return fmt.Sprintf("limits(cpu_m=%d,mem_b=%d)", limits.GetCpuMillicores(), limits.GetMemoryBytes())
}

func substrateLimitQuantitiesWithSource(resources *api.ResourceSpec) (cpu, cpuSrc, mem, memSrc string) {
	if resources != nil {
		if resources.Limits.CPU != "" {
			cpu, cpuSrc = resources.Limits.CPU, "resources.limits.cpu"
		} else if resources.Requests.CPU != "" {
			cpu, cpuSrc = resources.Requests.CPU, "resources.requests.cpu"
		}
		if resources.Limits.Memory != "" {
			mem, memSrc = resources.Limits.Memory, "resources.limits.memory"
		} else if resources.Requests.Memory != "" {
			mem, memSrc = resources.Requests.Memory, "resources.requests.memory"
		}
	}
	if cpu == "" {
		cpu, cpuSrc = substrateDefaultCPULimit, "default"
	}
	if mem == "" {
		mem, memSrc = substrateDefaultMemoryLimit, "default"
	}
	return cpu, cpuSrc, mem, memSrc
}

// substrateLimitQuantities picks the CPU and memory quantity strings a
// template is sized by: the limit when set, else the request, else the
// substrate default.
func substrateLimitQuantities(resources *api.ResourceSpec) (cpu, mem string) {
	cpu, _, mem, _ = substrateLimitQuantitiesWithSource(resources)
	return cpu, mem
}

// substrateTemplateLimits converts resources into Substrate v1's required
// template limits (cpu_millicores and memory_bytes, both > 0). Invalid
// quantities or out-of-range limits return a *ResourceLimitsError so the
// runtime broker surfaces them as a 400 validation_error (and async
// container_config) rather than an opaque 500 runtime_error.
func substrateTemplateLimits(resources *api.ResourceSpec) (*ateapipb.Resources, error) {
	cpuText, cpuSrc, memText, memSrc := substrateLimitQuantitiesWithSource(resources)
	cpu, err := resource.ParseQuantity(cpuText)
	if err != nil {
		return nil, NewResourceLimitsError("substrate: invalid CPU quantity %s (from %s): expected a Kubernetes quantity such as 500m or 2", quoteResourceValue(cpuText), cpuSrc)
	}
	mem, err := resource.ParseQuantity(memText)
	if err != nil {
		return nil, NewResourceLimitsError("substrate: invalid memory quantity %s (from %s): expected a Kubernetes quantity such as 512Mi or 4Gi", quoteResourceValue(memText), memSrc)
	}
	cpuMilli, memBytes := cpu.MilliValue(), mem.Value()
	if cpuMilli <= 0 || memBytes <= 0 {
		return nil, NewResourceLimitsError("substrate: actor CPU (%s, from %s) and memory (%s, from %s) limits must both be greater than zero", quoteResourceValue(cpuText), cpuSrc, quoteResourceValue(memText), memSrc)
	}
	if cpuMilli > 999999 {
		return nil, NewResourceLimitsError("substrate: actor CPU limit %s (from %s) exceeds Substrate's maximum of 999999 millicores", quoteResourceValue(cpuText), cpuSrc)
	}
	return &ateapipb.Resources{CpuMillicores: cpuMilli, MemoryBytes: memBytes}, nil
}

// substrateTrustBundleMountPath is the fixed, non-secret mount path for the
// projected system-info volume. Kept as an alias of
// substrateenv.SystemInfoMountPath so buildActorTemplate and sciontool always
// agree on the exact mount path.
const substrateTrustBundleMountPath = substrateenv.SystemInfoMountPath

// substrateTrustBundleFileName is the projected file's name within the
// system-info volume (SystemInfoDataSource.TrustBundle.Path is relative to
// the volume root), so its absolute path is
// substrateTrustBundleMountPath + "/" + substrateTrustBundleFileName.
const substrateTrustBundleFileName = "trust-bundle.pem"

// substrateTrustBundleFile is the bundle's full absolute path once mounted,
// used for every CA-related env var below.
const substrateTrustBundleFile = substrateTrustBundleMountPath + "/" + substrateTrustBundleFileName

// buildActorTemplate constructs the ActorTemplate for CreateActorTemplate
// (substrate-runtime.md §3), shaped for Substrate v1: template-level
// resource limits (required), MEMORY snapshot fidelity with golden
// snapshots enabled, and no sandbox config (the WorkerPool selected by
// worker_selector supplies the sandbox class).
//
// Env carries no secrets and no per-agent config, ever (substrate-runtime.md
// §3; that is pushed after the actor starts, via POST /scion/v1/bootstrap) —
// the only Env this function ever sets is cluster-wide public verification
// config (MintActorJwt issuer/audience/public JWKS or the explicit
// first-bootstrap-wins opt-in) and the fixed CA-bundle paths when
// egress_trust_bundle or egress_trust_bundles is set.
func buildActorTemplate(atespace, templateName, imageDigest string, sc config.V1SubstrateConfig, resources *api.ResourceSpec, auth bootstrapTemplateAuth) (*ateapipb.ActorTemplate, error) {
	limits, err := substrateTemplateLimits(resources)
	if err != nil {
		return nil, err
	}
	auth = normalizeBootstrapTemplateAuth(auth)

	var containerEnv []*ateapipb.EnvVar
	var systemInfoSources []*ateapipb.SystemInfoDataSource

	// Egress-gateway trust bundle(s) (opt-in, default off).
	if trustBundles := substrate.ResolvedEgressTrustBundles(sc); len(trustBundles) > 0 {
		systemInfoSources = append(systemInfoSources, &ateapipb.SystemInfoDataSource{
			TrustBundle: &ateapipb.TrustBundleDataSource{
				Names: trustBundles,
				Path:  substrateTrustBundleFileName,
			},
		})
		// Every entry in substrateenv.TrustBundleVarNames is a fixed,
		// non-secret path into the projected bundle — never per-agent config
		// or a secret. The names come from substrateenv.TrustBundleVarNames,
		// the single source of truth shared with pkg/sciontool/substrate's
		// runExec and pkg/sciontool/initenv.
		//
		// SSL_CERT_DIR=/run/ate keeps Go and Python `ssl` scoped to the
		// projected bundle directory rather than silently falling back to the
		// image trust store; when system-roots.ate.dev is projected alongside
		// egress-mitm.ate.dev, trust-bundle.pem includes both MITM and public
		// WebPKI roots (see deploy/substrate/README.md).
		for _, name := range substrateenv.TrustBundleVarNames {
			value := substrateTrustBundleFile
			if name == "SSL_CERT_DIR" {
				value = substrateTrustBundleMountPath
			}
			containerEnv = append(containerEnv, &ateapipb.EnvVar{Name: name, Value: value})
		}
	}

	// Bootstrap authentication wiring (substrate-runtime.md §5.2):
	//   - actor_jwt (default): project per-actor identity fields
	//     (atespace, name, uid) via atelet's read-only ActorMetadataDataSource
	//     (regenerated on every Run/Restore, never snapshotted) and supply the
	//     cluster's public OIDC issuer, expected bootstrap audience, and
	//     canonical public JWKS in container Env.
	//   - first_bootstrap_wins: explicitly opt substrate-serve into the legacy
	//     fallback verifier via EnvBootstrapAllowFirstWins.
	switch auth.Mode {
	case config.SubstrateBootstrapAuthActorJWT:
		if auth.Issuer == "" || auth.Audience == "" || auth.JWKSJSON == "" {
			return nil, fmt.Errorf("substrate: actor_jwt bootstrap template auth requires issuer, audience, and public JWKS")
		}
		systemInfoSources = append(systemInfoSources, &ateapipb.SystemInfoDataSource{
			ActorMetadata: &ateapipb.ActorMetadataDataSource{
				Items: []*ateapipb.ActorMetadataItem{
					{Field: ateapipb.ActorMetadataField_ACTOR_METADATA_FIELD_ATESPACE, Path: substrateenv.ActorMetadataAtespaceRelPath},
					{Field: ateapipb.ActorMetadataField_ACTOR_METADATA_FIELD_NAME, Path: substrateenv.ActorMetadataNameRelPath},
					{Field: ateapipb.ActorMetadataField_ACTOR_METADATA_FIELD_UID, Path: substrateenv.ActorMetadataUIDRelPath},
				},
			},
		})
		containerEnv = append(containerEnv,
			&ateapipb.EnvVar{Name: substrateenv.EnvBootstrapJWTIssuer, Value: auth.Issuer},
			&ateapipb.EnvVar{Name: substrateenv.EnvBootstrapJWTAudience, Value: auth.Audience},
			&ateapipb.EnvVar{Name: substrateenv.EnvBootstrapJWTJWKS, Value: auth.JWKSJSON},
		)
	case config.SubstrateBootstrapAuthFirstWins:
		containerEnv = append(containerEnv,
			&ateapipb.EnvVar{Name: substrateenv.EnvBootstrapAllowFirstWins, Value: "1"},
		)
	default:
		return nil, fmt.Errorf("substrate: unsupported bootstrap_auth mode %q", auth.Mode)
	}

	var systemInfoVolumes []*ateapipb.Volume
	var systemInfoMounts []*ateapipb.VolumeMount
	if len(systemInfoSources) > 0 {
		systemInfoVolumes = []*ateapipb.Volume{
			{
				Name: "system-info",
				SystemInfo: &ateapipb.SystemInfoVolumeSource{
					DataSources: systemInfoSources,
				},
			},
		}
		systemInfoMounts = []*ateapipb.VolumeMount{
			{Name: "system-info", MountPath: substrateTrustBundleMountPath},
		}
	}

	snapshotConfig := &ateapipb.SnapshotConfig{
		PreferredFidelity: ateapipb.SnapshotFidelity_SNAPSHOT_FIDELITY_MEMORY,
		GoldenSnapshotConfig: &ateapipb.GoldenSnapshotConfig{
			Mode: ateapipb.GoldenSnapshotMode_GOLDEN_SNAPSHOT_MODE_ENABLED,
		},
	}
	if sc.SnapshotStorage != "" {
		// Accepted by Substrate only with its PerTemplateSnapshotLocation
		// preview gate; unset uses the ate-api server's --snapshot-location.
		snapshotConfig.StorageLocation = sc.SnapshotStorage
	}

	tmpl := &ateapipb.ActorTemplate{
		Metadata: &ateapipb.ResourceMetadata{Atespace: atespace, Name: templateName},
		Containers: []*ateapipb.Container{
			{
				Name:  "scion-agent",
				Image: imageDigest,
				// Absolute, never a bare name: this is PID 1's own launch
				// argv, resolved before this binary's own code executes at
				// all. A bare "sciontool" would be looked up against the
				// container's PATH, which includes the workload-owned
				// npm-global directory ahead of any trusted system directory
				// — see the rootexec package doc comment.
				// /usr/local/bin/sciontool is where the image installs it
				// (image-build/scion-base/Dockerfile).
				Command: []string{"/usr/local/bin/sciontool", "substrate-serve"},
				Env:     containerEnv, // no secrets and no per-agent config, ever (substrate-runtime.md §3)
				VolumeMounts: append([]*ateapipb.VolumeMount{
					{Name: "workspace", MountPath: "/workspace"},
				}, systemInfoMounts...),
				// Substrate always starts the actor process as UID 0 / GID 0
				// with a minimal default capability set (AUDIT_WRITE, KILL,
				// NET_BIND_SERVICE) that does not include any of
				// substratecaps.Required. scion never runs the harness or
				// exec as root, and dropping from root to the scion user —
				// via the supervisor's and the exec endpoint's own
				// syscall.Credential drops — as well as RunInit's chowns
				// right after that drop, all need capabilities this default
				// set doesn't grant. See substratecaps.Required for exactly
				// which ones and why; all four are inside Substrate v1's
				// capability allowlist. A direct credential drop grants the
				// dropped-to process none of them, so nothing scion-owned
				// ever runs privileged.
				SecurityContext: &ateapipb.SecurityContext{
					Capabilities: &ateapipb.Capabilities{
						// Clone, not the package-level slice itself: any
						// caller that mutated tmpl...Capabilities.Add in
						// place would otherwise corrupt
						// substrateContainerCapabilitiesAdd for every future
						// template built in this process.
						Add: slices.Clone(substrateContainerCapabilitiesAdd),
					},
				},
				// Gates every wakeup, including the golden actor's first
				// boot, on substrate-serve answering healthz. See
				// substrateWakeupProbe.
				WakeupProbe: substrateWakeupProbe(),
			},
		},
		Volumes: append([]*ateapipb.Volume{
			{Name: "workspace", DurableDir: &ateapipb.DurableDirVolumeSource{}},
		}, systemInfoVolumes...),
		SnapshotConfig: snapshotConfig,
		Resources:      &ateapipb.ResourceRequirements{Limits: limits},
	}

	if len(sc.WorkerSelector) > 0 {
		tmpl.WorkerSelector = &ateapipb.Selector{MatchLabels: sc.WorkerSelector}
	}

	return tmpl, nil
}

// templateReadyTimeout resolves V1SubstrateConfig.TemplateReadyTimeout,
// falling back to defaultTemplateReadyTimeout when unset or unparsable.
func templateReadyTimeout(sc config.V1SubstrateConfig) time.Duration {
	if sc.TemplateReadyTimeout == "" {
		return defaultTemplateReadyTimeout
	}
	d, err := time.ParseDuration(sc.TemplateReadyTimeout)
	if err != nil || d <= 0 {
		return defaultTemplateReadyTimeout
	}
	return d
}

// templateCheckpointError wraps an error returned by launchHooks.checkpoint
// inside ensureActorTemplate so SubstrateRuntime.Run can return it without
// passing it through redact (which flattens sentinel errors).
type templateCheckpointError struct {
	err error
}

func (e *templateCheckpointError) Error() string { return e.err.Error() }
func (e *templateCheckpointError) Unwrap() error { return e.err }

// ensureActorTemplate gets the ActorTemplate named templateName in atespace,
// creating it if missing, then waits for its golden snapshot to become
// ready — creating a template boots a golden actor and snapshots it
// (substrate-runtime.md §3), so Run must not proceed to CreateActor until
// that snapshot is ready. now and sleepCtx let tests drive the wait without
// wall-clock delays; sleepCtx honors ctx cancellation so aborted async
// launches exit promptly instead of sleeping out a full poll interval.
func ensureActorTemplate(
	ctx context.Context,
	client ateapipb.ControlClient,
	atespace, templateName string,
	tmpl *ateapipb.ActorTemplate,
	timeout time.Duration,
	now func() time.Time,
	sleepCtx func(context.Context, time.Duration) error,
	hooks launchHooks,
) error {
	if now == nil {
		now = time.Now
	}
	if sleepCtx == nil {
		sleepCtx = sleepWithContext
	}

	cleanupFailedTemplate := func(existing *ateapipb.ActorTemplate, msg string) error {
		// templateName is deterministic (substrateTemplateName hashes
		// the image/config/resources shape), so leaving the failed
		// template in place would make every future Run for this same
		// shape find the SAME broken template via GetActorTemplate
		// above and never attempt CreateActorTemplate again — sticky
		// until an operator manually intervenes. Best-effort cleanup:
		// a failed delete here doesn't change the outcome (Run already
		// fails either way), and the next Run's own GetActorTemplate
		// will simply find the same broken template again and retry
		// this same cleanup.
		if _, delErr := client.DeleteActorTemplate(ctx, &ateapipb.DeleteActorTemplateRequest{
			ActorTemplate: &ateapipb.ObjectRef{Atespace: atespace, Name: templateName},
			Options:       deleteOptionsForUID(existing.GetMetadata().GetUid()),
		}); delErr != nil && status.Code(delErr) != codes.NotFound && status.Code(delErr) != codes.Aborted && status.Code(delErr) != codes.FailedPrecondition {
			runtimeLog().Warn("substrate: failed to clean up a failed golden-snapshot template",
				"atespace", atespace, "template", templateName, "error", delErr)
		}
		return fmt.Errorf("substrate: actor template %s/%s golden snapshot failed: %s", atespace, templateName, msg)
	}

	existing, err := client.GetActorTemplate(ctx, &ateapipb.GetActorTemplateRequest{
		ActorTemplate: &ateapipb.ObjectRef{Atespace: atespace, Name: templateName},
	})
	reportedProgress := false
	if err != nil {
		if status.Code(err) != codes.NotFound {
			return fmt.Errorf("substrate: get actor template %s/%s: %w", atespace, templateName, err)
		}
		// Checkpoint immediately before CreateActorTemplate so an already-
		// aborted async launch does not kick off a cold golden build.
		if err := hooks.checkpoint(ctx, CheckpointStepActorTemplate); err != nil {
			return &templateCheckpointError{err: err}
		}
		// Report progress before CreateActorTemplate because Substrate's
		// CreateActorTemplate may block while building the golden snapshot and
		// return an already-ready template without entering the poll loop.
		hooks.progress(api.LaunchStepActorTemplate)
		reportedProgress = true
		created, err := client.CreateActorTemplate(ctx, &ateapipb.CreateActorTemplateRequest{ActorTemplate: tmpl})
		if err != nil && status.Code(err) != codes.AlreadyExists {
			return fmt.Errorf("substrate: create actor template %s/%s: %w", atespace, templateName, err)
		}
		existing = created
	}

	if templateIsReady(existing) {
		return nil
	}
	if msg := templateErrorMessage(existing); msg != "" {
		return cleanupFailedTemplate(existing, msg)
	}

	// Report progress once when joining a golden snapshot build started by
	// another concurrent launch (CreateActorTemplate branch above already
	// reported it).
	if !reportedProgress {
		hooks.progress(api.LaunchStepActorTemplate)
	}

	deadline := now().Add(timeout)
	for {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("substrate: actor template %s/%s wait aborted: %w", atespace, templateName, err)
		}
		if now().After(deadline) {
			return fmt.Errorf("substrate: actor template %s/%s did not become ready within %s", atespace, templateName, timeout)
		}
		if err := sleepCtx(ctx, templateReadyPollInterval); err != nil {
			return fmt.Errorf("substrate: actor template %s/%s wait aborted: %w", atespace, templateName, err)
		}

		existing, err = client.GetActorTemplate(ctx, &ateapipb.GetActorTemplateRequest{
			ActorTemplate: &ateapipb.ObjectRef{Atespace: atespace, Name: templateName},
		})
		if err != nil {
			return fmt.Errorf("substrate: poll actor template %s/%s: %w", atespace, templateName, err)
		}
		if templateIsReady(existing) {
			return nil
		}
		if msg := templateErrorMessage(existing); msg != "" {
			return cleanupFailedTemplate(existing, msg)
		}
	}
}

// templateIsReady reports whether tmpl's golden snapshot has been taken
// (GoldenSnapshotStatus.golden_tag is set).
func templateIsReady(tmpl *ateapipb.ActorTemplate) bool {
	return tmpl != nil &&
		tmpl.GetStatus() != nil &&
		tmpl.GetStatus().GetGoldenSnapshotStatus() != nil &&
		tmpl.GetStatus().GetGoldenSnapshotStatus().GetGoldenTag() != nil &&
		tmpl.GetStatus().GetGoldenSnapshotStatus().GetGoldenTag().GetName() != ""
}

// templateErrorMessage returns the golden-snapshot error message, if any.
func templateErrorMessage(tmpl *ateapipb.ActorTemplate) string {
	if tmpl == nil || tmpl.GetStatus() == nil || tmpl.GetStatus().GetGoldenSnapshotStatus() == nil {
		return ""
	}
	return tmpl.GetStatus().GetGoldenSnapshotStatus().GetErrorMessage()
}
