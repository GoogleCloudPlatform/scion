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

package runtimebroker

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"os"
	"strings"

	gcemetadata "cloud.google.com/go/compute/metadata"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/metadata"
	"github.com/GoogleCloudPlatform/scion/pkg/util/cloudrunenv"
)

const redactedEnvValue = "<redacted>"

var safeEnvLogKeys = map[string]struct{}{
	"SCION_AGENT_ID":          {},
	"SCION_AGENT_SLUG":        {},
	"SCION_BROKER_ID":         {},
	"SCION_BROKER_NAME":       {},
	"SCION_CREATOR":           {},
	"SCION_DEBUG":             {},
	"SCION_LOG_LEVEL":         {},
	"SCION_LAUNCH_ID":         {},
	"SCION_PROJECT_ID":        {},
	"SCION_PROJECT_PATH":      {},
	"SCION_HUB_EXPERIMENTS":   {},
	"SCION_HUB_ENDPOINT":      {},
	"SCION_HUB_URL":           {},
	"SCION_TELEMETRY_ENABLED": {},
}

// startOperation identifies which dispatch path is asking for a hub
// endpoint, so resolveEffectiveHubEndpoint selects its ranking explicitly
// rather than inferring one from request shape. There is no usable zero
// value: buildStartContext rejects an empty Operation, and
// resolveEffectiveHubEndpoint rejects any value it does not recognize.
type startOperation string

const (
	// opCreate: the request-level HubEndpoint (the Hub's endpoint, carried
	// on the create request) ranks first.
	opCreate startOperation = "create"
	// opHTTPStart and opHTTPRestart: the broker's HTTP startAgent and
	// restartAgent handlers. The Hub sends its endpoint as the same
	// request-level HubEndpoint field these requests carry, resolved with
	// the same ranking as opCreate.
	opHTTPStart   startOperation = "http-start"
	opHTTPRestart startOperation = "http-restart"
)

// valid reports whether op is one of the defined operations, so a caller can
// reject an empty or unrecognized value before any side effect rather than
// only inside resolveEffectiveHubEndpoint.
func (op startOperation) valid() bool {
	switch op {
	case opCreate, opHTTPStart, opHTTPRestart:
		return true
	default:
		return false
	}
}

// hubEndpointInputs bundles resolveEffectiveHubEndpoint's inputs by name, so
// each value is bound to a named field at the call site rather than by
// position.
type hubEndpointInputs struct {
	Op startOperation
	// ReqHubEndpoint is the request-level HubEndpoint field, ranked first by
	// opCreate, opHTTPStart, and opHTTPRestart alike.
	ReqHubEndpoint string
	// ConnectionHubEndpoint is the endpoint named by the request's
	// X-Scion-Hub-Connection header, when present.
	ConnectionHubEndpoint string
	// BrokerHubEndpoint is this broker's own configured HubEndpoint.
	BrokerHubEndpoint    string
	ResolvedEnv          map[string]string
	ProjectPath          string
	ContainerHubEndpoint string
	// ContainerHubEndpointConfigured is ServerConfig.ContainerHubEndpointConfigured.
	ContainerHubEndpointConfigured bool
	// ColocatedPublicHubEndpoint is the hub's public URL when colocated
	// containers cannot reach it (see ServerConfig.ColocatedPublicHubEndpoint).
	// A resolved endpoint equal to it is replaced by the dispatch runtime's
	// ColocatedRuntimeHubEndpoints entry.
	ColocatedPublicHubEndpoint string
	// ColocatedRuntimeHubEndpoints is ServerConfig.ColocatedRuntimeHubEndpoints.
	ColocatedRuntimeHubEndpoints map[string]string
	RuntimeName                  string
	HubListenPort                int
	// FlatCloudRun is set for a flat cloudrun Runtime Broker instance
	// (amendment P5-CR): its agents get ContainerHubEndpoint, the URL the
	// flat host validated at activation, and nothing else.
	FlatCloudRun bool
}

// resolveEffectiveHubEndpoint resolves the hub endpoint to stamp into a
// dispatched agent for the given operation, then applies the cloudrun-family
// runtime overrides that follow endpoint resolution on every operation.
//
// The second return value, trusted, reports whether that endpoint is
// operator-derived — see resolveHubEndpointForCreate's own doc comment for
// exactly which tiers count. buildStartContext uses it to decide
// api.StartOptions.TrustedHubEndpoint, the one value Substrate's egress
// allowlist may trust (pkg/agent/run.go, pkg/runtime/substrate_egress.go).
// This return value changes nothing about the endpoint itself: the value
// this function returns and delivers into the agent's own SCION_HUB_ENDPOINT
// env is identical whether or not it is trusted.
func resolveEffectiveHubEndpoint(ctx context.Context, in hubEndpointInputs) (endpoint string, trusted bool, err error) {
	// A flat cloudrun instance's agents get only the endpoint its host
	// resolved from its own configuration and validated at activation
	// (ContainerHubEndpoint): no request-level, connection, resolved-env or
	// project-settings tier applies, and the K_SERVICE derivation below
	// never runs. An endpoint that fails the activation rules here refuses
	// the start; it is never replaced by a derived one.
	if in.FlatCloudRun {
		if !in.Op.valid() {
			return "", false, fmt.Errorf("resolveEffectiveHubEndpoint: unknown start operation %q", in.Op)
		}
		if err := ValidateFlatCloudRunHubEndpoint(in.ContainerHubEndpoint); err != nil {
			return "", false, fmt.Errorf("cannot resolve hub endpoint for a flat Cloud Run instance: %w", err)
		}
		return in.ContainerHubEndpoint, true, nil
	}
	switch in.Op {
	case opCreate, opHTTPStart, opHTTPRestart:
		endpoint, trusted = resolveHubEndpointForCreate(
			in.ReqHubEndpoint,
			in.ConnectionHubEndpoint,
			in.BrokerHubEndpoint,
			in.ResolvedEnv,
			in.ProjectPath,
			containerHubOverride{
				Endpoint:   in.ContainerHubEndpoint,
				Configured: in.ContainerHubEndpointConfigured,
			},
			colocatedRewrite{
				PublicHubEndpoint:   in.ColocatedPublicHubEndpoint,
				RuntimeHubEndpoints: in.ColocatedRuntimeHubEndpoints,
			},
			in.RuntimeName,
		)
	default:
		return "", false, fmt.Errorf("resolveEffectiveHubEndpoint: unknown start operation %q", in.Op)
	}

	// On the cloudrun-sandbox runtime, sandboxes cannot reach the hub's
	// public IAP-fronted URL (they hold no IAP credential). The hub is on the
	// same Instance, listening on 0.0.0.0, and reachable via the launcher's
	// link-local address. Override the endpoint so the sandbox's sciontool
	// init (and the metadata emulator's FetchGCPToken) can reach the hub.
	// This overrides whatever the resolution above produced, on every
	// operation. The override itself is infra-derived (GCE metadata / the
	// broker's own listen port), so it is always trusted.
	if in.RuntimeName == "cloudrun-sandbox" {
		sandboxEndpoint, serr := cloudrunSandboxHubEndpoint(in.HubListenPort)
		if serr != nil {
			return "", false, fmt.Errorf("cannot resolve hub endpoint for sandbox: %w", serr)
		}
		return sandboxEndpoint, true, nil
	}
	// On the docker-sandbox runtime the agent runs in a microVM, where
	// localhost is the VM itself. sbx routes host.docker.internal to the
	// host's loopback interface through its proxy (with a network rule the
	// runtime adds for the port), so a Hub on this host's loopback, or on
	// the bridge alias the broker's default container runtime uses, is
	// reached at host.docker.internal on the same port. The rewrite keeps
	// the endpoint's origin, so trust is unchanged.
	if in.RuntimeName == dockerSandboxRuntimeName {
		return dockerSandboxHubEndpoint(endpoint), trusted, nil
	}
	// On the cloudrun (CRI) runtime, standalone instances run on separate VMs
	// (potentially in different regions) and cannot reach the broker's
	// localhost endpoint. Unlike cloudrun-sandbox (co-located with the hub,
	// reachable via link-local), CRI instances need the hub's public Cloud
	// Run service URL. Resolve it from the K_SERVICE env var and GCE
	// metadata — also infra-derived, so also always trusted.
	if in.RuntimeName == "cloudrun" && isLocalhostEndpoint(endpoint) {
		criEndpoint, cerr := cloudrunInstancesHubEndpoint(ctx)
		if cerr != nil {
			return "", false, fmt.Errorf("cannot resolve hub endpoint for Cloud Run instance: %w", cerr)
		}
		return criEndpoint, true, nil
	}
	return endpoint, trusted, nil
}

// resolveHubEndpointForCreate resolves the hub endpoint through five tiers,
// in priority order: the request-level HubEndpoint, the hub connection
// endpoint, this broker's own configured HubEndpoint, the resolved env
// (ResolvedEnv, i.e. hub-side AppliedConfig.Env — creator-controlled), and
// finally project settings. All five tiers feed the returned endpoint,
// which is what SCION_HUB_ENDPOINT delivers to the agent.
//
// trusted reports whether that endpoint came from an OPERATOR-DERIVED tier:
// only the first three (the request HubEndpoint, the connection endpoint,
// or this broker's own configured HubEndpoint) — never the resolved-env
// tier, which a project or template creator controls, and never project
// settings either, since for a hub-managed project that file's own content
// is itself hub-resolved, the same tenant-reachable path the resolved-env
// tier already excludes. Once either of those last two tiers supplies the
// endpoint, trusted stays false for exactly that result, even though the
// endpoint itself is no longer empty and is still delivered to the agent.
// The final localhost/connection-endpoint substitution and the
// container-bridge override below only ever replace the endpoint with
// another operator-derived value (the connection endpoint or a rewrite of
// the broker's own bridge address, or the operator's explicitly configured
// container_hub_endpoint), so neither one can turn a trusted result into an
// untrusted one or vice versa.
func resolveHubEndpointForCreate(reqHubEndpoint, connectionHubEndpoint, brokerHubEndpoint string, resolvedEnv map[string]string, projectPath string, container containerHubOverride, colocated colocatedRewrite, runtimeName string) (endpoint string, trusted bool) {
	hubEndpoint := reqHubEndpoint
	trusted = hubEndpoint != ""
	if hubEndpoint == "" {
		hubEndpoint = connectionHubEndpoint
		trusted = hubEndpoint != ""
	}
	if hubEndpoint == "" {
		hubEndpoint = brokerHubEndpoint
		trusted = hubEndpoint != ""
	}
	if hubEndpoint == "" {
		// hubEndpointFromResolvedEnv is the one tier that is NOT
		// operator-derived: it reads ResolvedEnv, the hub-resolved
		// AppliedConfig.Env a project or template creator controls. A
		// value from here must never be trusted for egress, so trusted
		// stays false even though hubEndpoint itself is no longer empty.
		hubEndpoint = hubEndpointFromResolvedEnv(resolvedEnv)
	}
	if hubEndpoint == "" {
		// hubEndpointFromProjectSettings is also excluded from trust: for a
		// hub-managed project this file's content is itself hub-resolved,
		// the same degenerate precondition (every earlier tier empty) that
		// makes the resolved-env tier untrustworthy above. trusted stays
		// false even though hubEndpoint itself is no longer empty; only the
		// delivered (non-egress) SCION_HUB_ENDPOINT value uses this tier.
		hubEndpoint = hubEndpointFromProjectSettings(projectPath)
	}
	// A localhost endpoint from a remote hub dispatch refers to the hub
	// machine's loopback, not this broker's. When we have a non-localhost
	// connection endpoint (the URL this broker used to reach the hub),
	// prefer it since it is known to be reachable from this broker. This
	// substitutes an operator-derived value, so it always sets trusted.
	if isLocalhostEndpoint(hubEndpoint) && connectionHubEndpoint != "" && !isLocalhostEndpoint(connectionHubEndpoint) {
		hubEndpoint = connectionHubEndpoint
		trusted = true
	}
	return applyContainerBridgeOverride(hubEndpoint, container, colocated, runtimeName), trusted
}

func hubEndpointFromResolvedEnv(resolvedEnv map[string]string) string {
	if ep, ok := resolvedEnv["SCION_HUB_ENDPOINT"]; ok && ep != "" {
		return ep
	}
	if ep, ok := resolvedEnv["SCION_HUB_URL"]; ok && ep != "" {
		return ep
	}
	return ""
}

// hubEndpointFromProjectSettings returns the hub endpoint from the project's
// settings file. It does not look at hub.enabled: the broker is
// authoritative about hub connectivity, so a project that set
// hub.enabled=false on this host still gets its endpoint.
func hubEndpointFromProjectSettings(projectPath string) string {
	if projectPath == "" {
		return ""
	}
	settingsDir := resolveProjectSettingsDir(projectPath)
	if settingsDir != projectPath {
		if ignored := config.GetSettingsPath(projectPath); ignored != "" {
			slog.Warn("Ignoring a settings file at the workspace root; project settings are read from the project's .scion directory",
				"path", ignored, "settings_dir", settingsDir)
		}
	}
	projectSettings, err := config.LoadProjectSettingsFromDir(settingsDir)
	if err != nil {
		return ""
	}
	return projectSettings.GetHubEndpoint()
}

// bridgeHostnames are the special Docker/Podman hostnames that resolve to the
// host's gateway. When the ContainerHubEndpoint uses one of these, the localhost
// endpoint's port must be grafted onto it; a real public domain is used as-is.
var bridgeHostnames = map[string]struct{}{
	"host.docker.internal": {},
	podmanHostAlias:        {},
}

// podmanHostAlias is the hostname Podman maps to the host in every
// container's /etc/hosts.
const podmanHostAlias = "host.containers.internal"

// containerHubOverride is the broker's container Hub endpoint and whether the
// operator set it explicitly (server.broker.container_hub_endpoint) rather
// than the server computing it at start-up.
type containerHubOverride struct {
	// Endpoint is ServerConfig.ContainerHubEndpoint.
	Endpoint string
	// Configured is ServerConfig.ContainerHubEndpointConfigured.
	Configured bool
}

// colocatedRewrite is the colocated hub's public URL that this host does not
// serve (e.g. an IAP-fronted Cloud Run URL), with the URL each local
// container runtime reaches the hub at instead.
type colocatedRewrite struct {
	// PublicHubEndpoint is ServerConfig.ColocatedPublicHubEndpoint.
	PublicHubEndpoint string
	// RuntimeHubEndpoints is ServerConfig.ColocatedRuntimeHubEndpoints.
	RuntimeHubEndpoints map[string]string
}

// applyContainerBridgeOverride replaces endpoint with a container-reachable
// URL when a non-Kubernetes container cannot reach endpoint itself:
//   - on the docker and podman runtimes only, when endpoint equals
//     colocated.PublicHubEndpoint, it is replaced wholesale by the dispatch
//     runtime's colocated.RuntimeHubEndpoints entry (kept when there is
//     none). This does not depend on containerHubEndpoint, which follows
//     the broker's default runtime.
//   - on the docker and podman runtimes only, when the operator configured
//     container.Endpoint explicitly, any other non-loopback endpoint is
//     replaced by it wholesale: a colocated or private-network broker can
//     give its agents an internal Hub URL while remote brokers keep the
//     public one. A computed container.Endpoint never replaces a
//     non-loopback endpoint.
//   - when endpoint is a loopback URL, it is replaced by container.Endpoint.
//
// Other runtimes (cloudrun, Apple container) keep the public URL: they do
// not run on this host's Docker bridge.
func applyContainerBridgeOverride(endpoint string, container containerHubOverride, colocated colocatedRewrite, runtimeName string) string {
	containerHubEndpoint := container.Endpoint
	if isKubernetesRuntimeName(runtimeName) {
		return endpoint
	}
	if isBridgeContainerRuntimeName(runtimeName) && sameEndpoint(endpoint, colocated.PublicHubEndpoint) {
		if target := colocated.RuntimeHubEndpoints[runtimeName]; target != "" {
			return target
		}
		return endpoint
	}
	if containerHubEndpoint == "" || endpoint == "" {
		return endpoint
	}
	if !isLocalhostEndpoint(endpoint) {
		if container.Configured && isBridgeContainerRuntimeName(runtimeName) {
			return containerHubEndpoint
		}
		return endpoint
	}
	bridgeURL, err := url.Parse(containerHubEndpoint)
	if err != nil {
		return containerHubEndpoint
	}
	// When the override target is a public domain (colocated Docker routing
	// agents at the Caddy domain) rather than a bridge hostname, use it
	// wholesale. The domain's scheme/port (https, implicit 443) must be
	// preserved, not replaced with the localhost endpoint's port (e.g. combo
	// web port 8080).
	if _, isBridge := bridgeHostnames[bridgeURL.Hostname()]; !isBridge {
		return containerHubEndpoint
	}
	// Otherwise the override target is a bridge hostname (host.docker.internal).
	// Preserve the port from the actual endpoint rather than using the
	// pre-computed containerHubEndpoint wholesale. The containerHubEndpoint
	// is computed once at server startup and may have a different port
	// (e.g. standalone hub port 9810) than the endpoint being overridden
	// (e.g. combo-mode web port 8080).
	epURL, err := url.Parse(endpoint)
	if err != nil {
		return containerHubEndpoint
	}
	port := epURL.Port()
	if port == "" {
		// No explicit port in endpoint; fall back to the pre-computed value.
		return containerHubEndpoint
	}
	bridgeURL.Host = net.JoinHostPort(bridgeURL.Hostname(), port)
	return bridgeURL.String()
}

// isBridgeContainerRuntimeName reports whether runtimeName runs agents as
// local containers on this host's Docker-style bridge network, where a
// host-gateway alias reaches the colocated hub.
func isBridgeContainerRuntimeName(runtimeName string) bool {
	return runtimeName == "docker" || runtimeName == "podman"
}

// sameEndpoint reports whether a and b name the same URL, ignoring a
// trailing slash and letter case. An empty b never matches.
func sameEndpoint(a, b string) bool {
	if b == "" {
		return false
	}
	return strings.EqualFold(strings.TrimRight(a, "/"), strings.TrimRight(b, "/"))
}

// colocatedExtraHosts returns --add-host entries needed when the hub and
// broker are co-located on the same machine. Docker bridge containers cannot
// reach the host's own public domain via hairpin NAT (e.g. on GCE), so we
// map the domain to host-gateway to route through the Docker bridge. Podman's
// native host.containers.internal gets no entry. A docker-sandbox sandbox gets
// none either: sbx has no /etc/hosts entries, and its host proxy resolves
// host.docker.internal and every other name on the host.
func colocatedExtraHosts(hubEndpoint string, isColocated bool, runtimeName string) []string {
	if !isColocated || isKubernetesRuntimeName(runtimeName) || runtimeName == dockerSandboxRuntimeName || hubEndpoint == "" || isLocalhostEndpoint(hubEndpoint) {
		return nil
	}
	u, err := url.Parse(hubEndpoint)
	if err != nil {
		return nil
	}
	host := u.Hostname()
	if host == "" || net.ParseIP(host) != nil {
		return nil
	}
	// Podman maps host.containers.internal to the host itself, so it needs
	// no --add-host flag on any Podman version (host-gateway arrived in
	// Podman 4.7; older versions reject it).
	if runtimeName == "podman" && strings.EqualFold(host, podmanHostAlias) {
		return nil
	}
	return []string{host + ":host-gateway"}
}

// dockerSandboxRuntimeName is the docker-sandbox runtime's name.
const dockerSandboxRuntimeName = "docker-sandbox"

// dockerSandboxHubEndpoint returns endpoint with a loopback or bridge-alias
// host replaced by host.docker.internal, keeping its scheme, port and path.
// Any other endpoint is returned unchanged.
func dockerSandboxHubEndpoint(endpoint string) string {
	u, err := url.Parse(endpoint)
	if err != nil || u.Host == "" {
		return endpoint
	}
	host := u.Hostname()
	_, bridge := bridgeHostnames[strings.ToLower(host)]
	if !bridge && host != "localhost" && host != "127.0.0.1" && host != "::1" {
		return endpoint
	}
	if port := u.Port(); port != "" {
		u.Host = net.JoinHostPort("host.docker.internal", port)
	} else {
		u.Host = "host.docker.internal"
	}
	return u.String()
}

// cloudrunSandboxHubEndpoint computes the hub endpoint for a sandbox on the
// cloudrun-sandbox runtime. Sandboxes cannot reach the hub's public IAP-fronted
// URL (no IAP credential), but the hub is on the same Instance, listening on
// 0.0.0.0, and reachable from the sandbox via the launcher's link-local address.
//
// When SCION_METADATA_BIND_ADDRESS is set to an explicit IP, that value is used
// directly instead of scanning interfaces. This is required on Cloud Run
// Instances that have multiple 169.254.x.x addresses, where auto-discovery is
// ambiguous. The value "link-local" triggers auto-discovery, same as empty.
//
// hubListenPort is the port the co-located hub HTTP server is listening on,
// plumbed from the server's configuration (--web-port or --port). This is the
// actual listen port, not parsed from an external URL which may have an
// implicit port (443 via HTTPS).
//
// Returns an error if link-local discovery fails (and no explicit address is
// set) or hubListenPort is zero (non-colocated broker) — the agent start must
// fail rather than fall back to a URL that will 302 from the IAP edge.
func cloudrunSandboxHubEndpoint(hubListenPort int) (string, error) {
	if hubListenPort == 0 {
		return "", fmt.Errorf("cloudrun-sandbox hub endpoint: hub listen port is not " +
			"configured (non-colocated broker cannot serve sandboxes)")
	}

	// SCION_METADATA_BIND_ADDRESS may specify an explicit link-local IP
	// when auto-discovery is ambiguous (multiple 169.254.x.x addresses on
	// Cloud Run Instances). The same address the metadata server binds to
	// is reachable by sandboxes — use it as the hub endpoint host.
	//
	// "link-local" means "auto-discover", same as empty. Any other non-empty
	// value is treated as an explicit IP.
	var linkLocal string
	if addr := os.Getenv("SCION_METADATA_BIND_ADDRESS"); addr != "" && addr != "link-local" {
		linkLocal = addr
	} else {
		var err error
		linkLocal, err = metadata.DiscoverLinkLocalAddress()
		if err != nil {
			return "", fmt.Errorf("cloudrun-sandbox hub endpoint: %w", err)
		}
	}

	return fmt.Sprintf("http://%s", net.JoinHostPort(linkLocal, fmt.Sprintf("%d", hubListenPort))), nil
}

// cloudrunInstancesHubEndpoint computes the external hub endpoint for agents
// running on the cloudrun (Cloud Run Instances) runtime. Unlike cloudrun-sandbox
// (where the sandbox is co-located on the same Instance and can use a link-local
// address), CRI agents run on standalone VMs in potentially different regions
// and need the hub's public Cloud Run service URL.
//
// The URL is constructed from:
//   - K_SERVICE (env var set by Cloud Run, giving the service name)
//   - Numeric project ID (from GCE metadata server)
//   - Zone → region (from GCE metadata server, stripped to region)
//
// Returns an error if any of these cannot be resolved — the agent start must
// fail rather than fall back to a localhost URL that will never be reachable
// from a standalone CRI instance.
func cloudrunInstancesHubEndpoint(ctx context.Context) (string, error) {
	return resolveCloudRunServiceURL(
		cloudrunenv.ServiceName(),
		func() (string, error) { return gcemetadata.NumericProjectIDWithContext(ctx) },
		func() (string, error) { return gcemetadata.ZoneWithContext(ctx) },
	)
}

// resolveCloudRunServiceURL constructs a Cloud Run service URL from the service
// name, numeric project ID, and zone. The zone is converted to a region by
// stripping the trailing segment (e.g. "us-central1-1" → "us-central1").
// Extracted from cloudrunInstancesHubEndpoint for testability.
func resolveCloudRunServiceURL(kService string, numericProjectIDFn func() (string, error), zoneFn func() (string, error)) (string, error) {
	if kService == "" {
		return "", fmt.Errorf("cloudrun hub endpoint: K_SERVICE not set (not running on Cloud Run)")
	}
	numericProjectID, err := numericProjectIDFn()
	if err != nil {
		return "", fmt.Errorf("cloudrun hub endpoint: numeric project ID: %w", err)
	}
	zone, err := zoneFn()
	if err != nil {
		return "", fmt.Errorf("cloudrun hub endpoint: zone: %w", err)
	}
	region := zone
	if idx := strings.LastIndex(zone, "-"); idx > 0 {
		region = zone[:idx]
	}
	return fmt.Sprintf("https://%s-%s.%s.run.app", kService, numericProjectID, region), nil
}

func redactEnvValueForLog(key, value string) string {
	if _, ok := safeEnvLogKeys[key]; ok {
		return value
	}
	return redactedEnvValue
}
