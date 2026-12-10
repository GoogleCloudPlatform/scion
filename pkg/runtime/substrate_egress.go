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
	"encoding/hex"
	"fmt"
	"log/slog"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/harness"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime/substrate"
	ateapipb "github.com/GoogleCloudPlatform/scion/third_party/ateapipb"
	"google.golang.org/protobuf/proto"
)

// hardcodedModelEgressHosts are the harness model API hosts this runtime
// hardcodes (substrate-runtime.md §7): direct Anthropic API access, and the
// Google OAuth2 token endpoint every GCP-authenticated call (including
// Vertex) needs regardless of region. This deliberately does NOT include a
// "*.googleapis.com" wildcard: that covers every Google API — GCS, Compute,
// BigQuery, and hundreds more — not just the ones this runtime actually
// calls, and would let an actor exfiltrate to any GCS bucket or any
// project's Google API. The Vertex AI endpoint itself is added separately,
// by substrateEgressHostnames, derived from the agent's own configured
// region (see addVertexAIHost) rather than hardcoded here, since the
// correct host depends on the resolved Vertex region. The configured telemetry
// endpoint host is likewise added as its own rule from the actual env var
// in play, not assumed from this list — see the telemetry section below.
var hardcodedModelEgressHosts = []string{
	"api.anthropic.com",
	"oauth2.googleapis.com",
}

// addVertexAIHost adds the Vertex AI regional endpoint host
// ("<region>-aiplatform.googleapis.com", or the bare "aiplatform.googleapis.com"
// for the global/unset region) when harness.ResolveVertexAIHost determines
// Vertex AI auth is in play from the untranslated harness settings and runtime
// env (or legacy CLAUDE_CODE_USE_VERTEX/ANTHROPIC_VERTEX_PROJECT_ID/
// CLOUD_ML_REGION vars). Added via add (not addTenantHost): the region is
// agent/template-configurable, but once validated by ResolveVertexAIHost and
// substrate.NormalizeEgressAllowEntry the result always terminates in the
// fixed ".googleapis.com" suffix — a tenant can only choose which Google-owned
// regional endpoint is reached, never redirect to infrastructure outside
// Google's own, so this needs no egress_allow coverage gate, the same trust
// basis as the other entries in hardcodedModelEgressHosts. An invalid region
// is a config error, not a silent skip: returning one here must fail Run
// closed (see its caller), since silently dropping the Vertex host would leave
// a Vertex-configured agent unable to reach its model API at all, an
// availability failure that's easier to diagnose as a refused Run than as an
// opaque egress timeout.
//
// This covers ONLY the Claude harness's Vertex AI integration (plus explicit
// vertex-ai selections) — see substrate-runtime.md §7. A harness with its own
// model-API host (Vertex-backed or otherwise) needs the same two-part
// treatment — a validated, fixed-Google-suffix host via add(), or a tenant
// host via addTenantHost's coverage gate — added here when that harness is
// wired for substrate.
func addVertexAIHost(add func(string), cfg RunConfig, env map[string]string) error {
	var harnessName string
	if cfg.Harness != nil {
		harnessName = cfg.Harness.Name()
	}
	var resolvedFiles []api.FileMapping
	if cfg.ResolvedAuth != nil {
		resolvedFiles = cfg.ResolvedAuth.Files
	}
	stagedEnv, _, _ := collectPresentAuthCredentials(cfg, nil)
	host, ok, err := harness.ResolveVertexAIHostWithStaged(harnessName, env, stagedEnv, resolvedFiles)
	if err != nil {
		return err
	}
	if !ok {
		return nil
	}
	normalized, err := substrate.NormalizeEgressAllowEntry(host)
	if err != nil {
		return fmt.Errorf("constructed Vertex AI host %q failed validation: %w", host, err)
	}
	add(normalized)
	return nil
}

// substrateEgressHostnames collects the hostname patterns for the actor's
// EgressPolicy (substrate-runtime.md §7): the hub endpoint host, the git
// clone host, the hardcoded harness model hosts, and egress_allow from
// settings. Duplicates are removed; empty/unresolvable hosts are skipped
// rather than failing Run — a missing hub or git host here means the
// operator will see egress-denied failures on the cluster, which is
// diagnosable, rather than Run refusing to create the actor at all.
//
// Every host added below falls into one of two trust sources, and each is
// handled accordingly:
//
//   - Operator-config: cfg.TrustedHubEndpoint (captured broker/operator-side
//     before an agent/template env override can change it — see RunConfig's
//     own doc comment and pkg/agent/run.go) and hardcodedModelEgressHosts (a
//     fixed literal in this binary, never derived from any input). Neither
//     is validated as a public hostname: an in-cluster hub (e.g.
//     "hub.scion-system.svc.cluster.local") is a legitimate, common
//     deployment shape that substrate.NormalizeEgressAllowEntry's
//     public-hostname grammar would reject outright (it deliberately
//     excludes "svc"/"cluster.local" and every other non-ICANN suffix — see
//     that function's own doc comment). The FINAL env's own
//     SCION_HUB_ENDPOINT/SCION_HUB_URL — which an agent/template override
//     can still change — is read only to detect and log a mismatch against
//     the trusted host; it is never itself added.
//   - Tenant-controllable: cfg.GitClone.URL/SCION_GIT_CLONE_URL (the
//     workload's own configured git remote) and every OTEL_*/SCION_OTEL_*
//     endpoint (agent/template env this function reads from the same env
//     map the actor's own bootstrap payload is built from — see
//     buildBootstrapEnv's callers). Each of these goes through
//     addTenantHost, which admits a tenant host ONLY if an operator
//     egress_allow entry covers it (substrate.EgressAllowCovers: an exact
//     match, or a wildcard entry one label above it) — that coverage gate
//     is the PRIMARY control, so a tenant value can never add a host the
//     operator has not already allowed. As defense-in-depth, the host must
//     first pass the same substrate.NormalizeEgressAllowEntry validator
//     operator-configured egress_allow entries use below, which also
//     rejects every IP-literal/CIDR form (loopback, link-local including
//     the cloud metadata address, private, and any other numeric address)
//     via its own looksLikeIPAttempt check.
func substrateEgressHostnames(cfg RunConfig, env map[string]string, sc config.V1SubstrateConfig) ([]string, error) {
	seen := make(map[string]struct{})
	var hosts []string
	add := func(h string) {
		h = strings.TrimSpace(h)
		if h == "" {
			return
		}
		if _, ok := seen[h]; ok {
			return
		}
		seen[h] = struct{}{}
		hosts = append(hosts, h)
	}
	// operatorEgressAllow is every sc.EgressAllow entry, normalized, computed
	// up front so addTenantHost can check coverage against it. Entries that
	// fail to normalize are skipped here the same way the sc.EgressAllow
	// loop below skips them: substrate.Validate(r.cfg), called at the top of
	// Run before this is ever reached, already rejects a config with an
	// invalid entry, so this is unreachable in practice, not a second
	// enforcement point.
	var operatorEgressAllow []string
	for _, h := range sc.EgressAllow {
		if normalized, err := substrate.NormalizeEgressAllowEntry(h); err == nil && normalized != "" {
			operatorEgressAllow = append(operatorEgressAllow, normalized)
		}
	}
	// operatorEgressRules443 collects normalized hostnames from sc.EgressRules
	// whose effective port set includes 443. Checking this before adding a
	// tenant-derived host to the default port-443 host list serves two goals:
	//   1. A tenant host covered by a port-443 egress_rules entry does not
	//      emit a misleading "not covered by egress_allow" warning;
	//   2. A tenant host covered by a wildcard egress_rules entry (for example
	//      "*.example.com" with https + replace_headers) is NOT emitted as an
	//      exact-match default-protocol rule, which would otherwise outrank
	//      the wildcard rule in Substrate's rule precedence and bypass its
	//      protocol or credential-injection effects.
	var operatorEgressRules443 []string
	for _, rule := range sc.EgressRules {
		if !ruleIncludesPort(rule, substratePublicEgressPort) {
			continue
		}
		for _, h := range rule.Hostnames {
			if normalized, err := substrate.NormalizeEgressAllowEntry(h); err == nil && normalized != "" {
				operatorEgressRules443 = append(operatorEgressRules443, normalized)
			}
		}
	}

	// addTenantHost admits h (a hostname derived from tenant-controllable
	// input) only if it is both a well-formed public hostname (the same
	// grammar an operator's own egress_allow entry must pass) AND covered by
	// an operator egress_allow or port-443 egress_rules entry — an exact
	// match, or a wildcard entry whose remainder it is one label under
	// (substrate.EgressAllowCovers).
	// Well-formedness alone is not enough: an attacker-chosen but otherwise
	// ordinary-looking public hostname (a service like nip.io/sslip.io that
	// resolves an embedded IP octet on request, or any domain the tenant
	// simply registers themselves) would pass the grammar check while still
	// letting the tenant point their own git-clone remote or telemetry
	// endpoint at an address of their choosing — the cloud metadata address
	// chief among them. Requiring operator coverage means only a host the
	// operator has already agreed to allow ever gets a tenant-controlled
	// vote toward being added; everything else is dropped, not added,
	// naming the host and how to allow it. Only the bare host is logged,
	// matching NormalizeEgressAllowEntry's own callers elsewhere: never the
	// userinfo, query, or full URL a caller derived it from, either of which
	// could carry a credential.
	//
	// This function can therefore never WIDEN the resulting policy beyond
	// what sc.EgressAllow and sc.EgressRules already grant on their own.
	addTenantHost := func(h string) {
		h = strings.TrimSpace(h)
		if h == "" {
			return
		}
		normalized, err := substrate.NormalizeEgressAllowEntry(h)
		if err != nil {
			slog.Warn("substrate: dropping invalid tenant-derived egress host", "host", h, "error", err)
			return
		}
		if substrate.EgressAllowCovers(operatorEgressRules443, normalized) {
			// Already governed by an explicit operator port-443 egress_rules
			// entry (exact or wildcard); do not emit a separate default rule
			// that could shadow a wildcard's protocol or replace_headers.
			return
		}
		if !substrate.EgressAllowCovers(operatorEgressAllow, normalized) {
			slog.Warn("substrate: dropping tenant-derived egress host not covered by egress_allow",
				"host", normalized, "hint", "add this host (or a wildcard covering it) to runtimes.<name>.substrate.egress_allow to permit it")
			return
		}
		add(normalized)
	}

	// The trusted hub host — resolved from cfg.TrustedHubEndpoint, which
	// RunConfig's own doc comment guarantees is broker/operator-controlled
	// (captured before an agent/template config's own SCION_HUB_ENDPOINT
	// env entry can override it — see pkg/agent/run.go) — is the only hub
	// host ever added, and is never run through addTenantHost/
	// NormalizeEgressAllowEntry: an in-cluster hub (e.g.
	// "hub.scion-system.svc.cluster.local") is legitimate precisely because
	// it comes from the operator, and that validator's public-hostname
	// grammar would reject it outright. If the FINAL env's own
	// SCION_HUB_ENDPOINT/SCION_HUB_URL host (env, not cfg.TrustedHubEndpoint
	// — this is deliberately the value an agent/template override can have
	// changed) differs from the trusted host, the override is never added:
	// widening egress to match an agent-chosen value (the cloud metadata
	// address, the in-cluster Kubernetes API, or any other host) would
	// defeat the whole point of resolving a trusted value separately. The
	// agent's own hub calls may still fail in that case — fail closed, not
	// a wider allowlist — logged here with both hosts, never a scheme,
	// userinfo, path, or query.
	trustedHubHost := hostFromURL(cfg.TrustedHubEndpoint)
	if trustedHubHost != "" {
		if substrate.IsIPLiteralHost(trustedHubHost) {
			// An IP-literal host, added unvalidated (see the comment above
			// on why the trusted hub host skips NormalizeEgressAllowEntry),
			// including the short and mixed-radix inet_aton spellings
			// ("127.1", "0x7f000001", "2130706433") netip alone misses,
			// would otherwise reach CreateActorEgressPolicy as a rule
			// hostname and fail only there, with an opaque control-plane
			// error — Substrate's egress rules explicitly do not support
			// IP addresses, only hostname patterns (see
			// ValidateEgressAllow's own doc comment). Fail here instead,
			// as a clear config error naming the offending value, rather
			// than let that failure surface three layers down.
			return nil, fmt.Errorf("substrate: trusted hub endpoint %q resolves to IP address %q; configure the hub endpoint with a DNS hostname — substrate's egress policy supports hostname patterns only, not IP addresses", cfg.TrustedHubEndpoint, trustedHubHost)
		}
		add(trustedHubHost)
	}
	if finalHubHost := hostFromURLEnv(env, "SCION_HUB_ENDPOINT", "SCION_HUB_URL"); finalHubHost != "" && finalHubHost != trustedHubHost {
		slog.Warn("substrate: ignoring agent env hub endpoint that does not match the operator-configured hub",
			"trusted_host", trustedHubHost, "env_host", finalHubHost)
	}

	if cfg.GitClone != nil && cfg.GitClone.URL != "" {
		if h := hostFromURL(cfg.GitClone.URL); h != "" {
			addTenantHost(h)
		} else {
			// hostFromURL returns "" for a URL it cannot extract a hostname
			// from — notably an scp-style git remote ("git@host:org/r.git",
			// no "://"), which url.Parse does not accept as a URL at all.
			// This fails closed (no host is added, so the agent's own git
			// clone may fail with egress-denied rather than being silently
			// widened), but with no log line until now, that failure mode
			// was indistinguishable from any other unrelated egress-denied
			// outcome.
			slog.Warn("substrate: could not extract a hostname from the configured git clone URL; no egress host added for it", "hint", "scp-style remotes (git@host:org/repo.git) are not supported here — use an https:// URL")
		}
	} else if h := hostFromURLEnv(env, "SCION_GIT_CLONE_URL"); h != "" {
		addTenantHost(h)
	}

	// The configured telemetry endpoint host (substrate-runtime.md §7). No
	// wildcard covers a default here (hardcodedModelEgressHosts carries no
	// "*.googleapis.com" entry): a self-hosted OTLP collector, the hub's
	// own endpoint, or the GCP default Cloud Trace exporter all need their
	// own explicit coverage. Checked independently, not via a single
	// hostFromURLEnv call, because a deployment could point different
	// signals at different collectors.
	for _, key := range []string{
		"SCION_OTEL_ENDPOINT",                // pkg/sciontool/telemetry, pkg/util/logging: scion's own var.
		"SCION_OTEL_LOG_ENDPOINT",            // pkg/sciontool/telemetry: the log-only destination (telemetry.cloud.logs).
		"OTEL_EXPORTER_OTLP_ENDPOINT",        // OTel SDK standard var, if a harness sets it directly.
		"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", // OTel SDK per-signal override.
	} {
		if h := hostFromURLEnv(env, key); h != "" {
			addTenantHost(h)
		}
	}

	// ANTHROPIC_VERTEX_BASE_URL (or any other model base-URL override a
	// harness forwards) is NOT a fixed Google host the way
	// addVertexAIHost's constructed endpoint is: it is a URL an
	// agent/template can set outright, so its host goes through
	// addTenantHost's coverage gate like the git-clone and telemetry hosts
	// above, never add().
	if h := hostFromURLEnv(env, "ANTHROPIC_VERTEX_BASE_URL"); h != "" {
		addTenantHost(h)
	}

	for _, h := range hardcodedModelEgressHosts {
		if !substrate.EgressAllowCovers(operatorEgressRules443, h) {
			add(h)
		}
	}
	if err := addVertexAIHost(func(h string) {
		if !substrate.EgressAllowCovers(operatorEgressRules443, h) {
			add(h)
		}
	}, cfg, env); err != nil {
		return nil, err
	}

	// operatorEgressAllow already holds every sc.EgressAllow entry in the
	// exact normalized form ValidateEgressAllow validated it in, so this
	// sends exactly that string, not a re-normalized or merely trimmed one
	// — see operatorEgressAllow's own doc comment for why that matters.
	// Skip entries already covered by an explicit port-443 egress_rules entry
	// (exact or wildcard) so an exact egress_allow host cannot shadow a
	// wildcard egress_rules entry's protocol or replace_headers effects.
	for _, h := range operatorEgressAllow {
		if !substrate.EgressAllowCovers(operatorEgressRules443, h) {
			add(h)
		}
	}

	sort.Strings(hosts)
	return hosts, nil
}

// hostFromURLEnv returns the hostname portion of the first non-empty env
// value found among keys, or "" if none are set or parseable.
func hostFromURLEnv(env map[string]string, keys ...string) string {
	for _, k := range keys {
		if v := env[k]; v != "" {
			if h := hostFromURL(v); h != "" {
				return h
			}
		}
	}
	return ""
}

// hostFromURL extracts the normalized (lowercase, no trailing dot) hostname
// from a URL string, tolerating bare host[:port] values (no scheme) as well
// as full URLs.
func hostFromURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	candidate := raw
	if !strings.Contains(candidate, "://") {
		candidate = "https://" + candidate
	}
	u, err := url.Parse(candidate)
	if err != nil || u.Hostname() == "" {
		return ""
	}
	return strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
}

// substrateEgressGroupKey is one (protocol, port, canonical effects) bucket of
// an egress policy. Rules without effects share effectsKey == "" and are
// grouped solely by (protocol, port); rules with distinct replace_headers
// effects get separate HttpsRule entries so Substrate applies the right
// credential injection per host set.
type substrateEgressGroupKey struct {
	protocol   string // "http", "https" or "tls_passthrough"
	port       int32
	effectsKey string
}

type substrateEgressOwner struct {
	protocol     string
	effectsKey   string
	fromExplicit bool
}

const (
	substrateEgressProtoHTTP           = "http"
	substrateEgressProtoHTTPS          = substrate.EgressProtocolHTTPS
	substrateEgressProtoTLSPassthrough = substrate.EgressProtocolTLSPassthrough
)

// substrateEgressProtocolOrder fixes the order rules are emitted in, so the
// policy is deterministic.
var substrateEgressProtocolOrder = map[string]int{
	substrateEgressProtoHTTP:           0,
	substrateEgressProtoHTTPS:          1,
	substrateEgressProtoTLSPassthrough: 2,
}

// substratePublicEgressPort is the port public hosts are reached on.
const substratePublicEgressPort = 443

// substrateMaxEgressPolicyRules and substrateMaxEgressRuleHostnames match
// Substrate's EgressPolicy.rules and per-rule hostnames admission caps
// (third_party/ateapipb/ateapi.proto).
const (
	substrateMaxEgressPolicyRules   = 256
	substrateMaxEgressRuleHostnames = 256
)

func ruleIncludesPort(rule config.V1SubstrateEgressRule, target int) bool {
	if len(rule.Ports) == 0 {
		return target == substratePublicEgressPort
	}
	return slices.Contains(rule.Ports, target)
}

func buildRuleEffects(headers []config.V1SubstrateCredentialHeader) (*ateapipb.HttpRuleEffects, string, error) {
	if len(headers) == 0 {
		return nil, "", nil
	}
	sorted := slices.Clone(headers)
	sort.Slice(sorted, func(i, j int) bool {
		return strings.ToLower(sorted[i].Header) < strings.ToLower(sorted[j].Header)
	})
	pbHeaders := make([]*ateapipb.CredentialHeader, 0, len(sorted))
	for _, h := range sorted {
		ch := &ateapipb.CredentialHeader{
			Header:        h.Header,
			Prefix:        h.Prefix,
			CredentialUri: h.CredentialURI,
		}
		if h.ActorJWT != nil {
			auds := slices.Clone(h.ActorJWT.Audiences)
			sort.Strings(auds)
			ch.ActorJwt = &ateapipb.ActorJwtSource{
				Audiences:         auds,
				ExpirationSeconds: h.ActorJWT.ExpirationSeconds,
			}
		}
		pbHeaders = append(pbHeaders, ch)
	}
	effects := &ateapipb.HttpRuleEffects{ReplaceHeaders: pbHeaders}
	keyBytes, err := proto.MarshalOptions{Deterministic: true}.Marshal(effects)
	if err != nil {
		return nil, "", fmt.Errorf("substrate: marshal egress rule effects: %w", err)
	}
	return effects, hex.EncodeToString(keyBytes), nil
}

// buildEgressPolicy builds the CreateActorEgressPolicyRequest for actor
// atespace/actorName (substrate-runtime.md §7) as Substrate v1 protocol- and
// port-aware rules. "default" is the only permitted egress policy resource
// name, and v1 denies any traffic no rule matches.
//
//   - Explicit operator egress_rules (sc.EgressRules) are applied first with
//     their per-host protocol ("https" vs "tls_passthrough"), explicit port(s)
//     (default 443), and optional HttpRuleEffects (replace_headers with
//     ate-secret:// URIs or actor_jwt).
//   - The trusted hub endpoint (trustedHubEndpoint, operator-controlled)
//     gets an explicit-port rule matching its scheme: Http for http://, the
//     effective default TLS protocol on its own port for https:// (unless an
//     explicit TLS egress_rules entry already governs that exact (host, port)).
//   - Remaining public hosts (hostnames, from substrateEgressHostnames) are
//     emitted on 443 using substrate.EffectiveDefaultEgressProtocol(sc)
//     ("https" when "egress-mitm.ate.dev" is projected unless overridden by
//     egress_default_protocol, else "tls_passthrough"), skipping any
//     (host, 443) already claimed by an explicit egress_rules entry.
//
// Rules are grouped by (protocol, port, canonical effects) with no hostname
// repeated on the same port: Substrate rejects two rules with the same pattern
// on the same port at admission.
func buildEgressPolicy(atespace, actorName string, hostnames []string, trustedHubEndpoint string, sc config.V1SubstrateConfig) (*ateapipb.CreateActorEgressPolicyRequest, error) {
	publicProtocol := substrate.EffectiveDefaultEgressProtocol(sc)

	groups := make(map[substrateEgressGroupKey][]string)
	effectsByKey := make(map[string]*ateapipb.HttpRuleEffects)
	owner := make(map[string]substrateEgressOwner) // "host|port" -> owner

	add := func(protocol, host string, port int32, effects *ateapipb.HttpRuleEffects, effectsKey string, fromExplicit bool) error {
		host = strings.TrimSpace(host)
		if host == "" {
			return nil
		}
		key := fmt.Sprintf("%s|%d", host, port)
		if prev, ok := owner[key]; ok {
			if fromExplicit {
				return fmt.Errorf("substrate: egress host %q port %d is declared by multiple egress_rules entries", host, port)
			}
			if prev.fromExplicit {
				// Explicit operator egress_rules entry takes precedence over
				// default-protocol rules on the same (host, port), except when
				// a cleartext http:// hub conflicts with a TLS rule.
				if protocol == substrateEgressProtoHTTP && prev.protocol != substrateEgressProtoHTTP {
					return fmt.Errorf("substrate: egress host %q port %d is configured as both %s and %s", host, port, prev.protocol, protocol)
				}
				return nil
			}
			if prev.protocol == protocol && prev.effectsKey == effectsKey {
				return nil
			}
			return fmt.Errorf("substrate: egress host %q port %d is configured as both %s and %s", host, port, prev.protocol, protocol)
		}
		owner[key] = substrateEgressOwner{
			protocol:     protocol,
			effectsKey:   effectsKey,
			fromExplicit: fromExplicit,
		}
		g := substrateEgressGroupKey{protocol: protocol, port: port, effectsKey: effectsKey}
		groups[g] = append(groups[g], host)
		if effects != nil {
			effectsByKey[effectsKey] = effects
		}
		return nil
	}

	// Step A: explicit operator egress_rules (per-host protocol, ports, and
	// optional credential-injection effects). Track explicit patterns per port
	// so Step B/C never emit an exact default rule that shadows a wildcard
	// explicit rule on that port.
	explicitRulesByPort := make(map[int32][]string)
	for i, rule := range sc.EgressRules {
		protoName := substrate.EffectiveRuleProtocol(sc, rule)
		if protoName != substrateEgressProtoHTTPS && protoName != substrateEgressProtoTLSPassthrough {
			return nil, fmt.Errorf("substrate: egress_rules[%d] has unsupported protocol %q", i, protoName)
		}
		if len(rule.ReplaceHeaders) > 0 && protoName != substrateEgressProtoHTTPS {
			return nil, fmt.Errorf("substrate: egress_rules[%d] replace_headers requires %s protocol, not %s", i, substrateEgressProtoHTTPS, protoName)
		}
		effects, effectsKey, err := buildRuleEffects(rule.ReplaceHeaders)
		if err != nil {
			return nil, err
		}
		ports := rule.Ports
		if len(ports) == 0 {
			ports = []int{substratePublicEgressPort}
		}
		for _, rawHost := range rule.Hostnames {
			normalized, err := substrate.NormalizeEgressAllowEntry(rawHost)
			if err != nil {
				return nil, fmt.Errorf("substrate: egress_rules[%d] invalid host %q: %w", i, rawHost, err)
			}
			if normalized == "" {
				continue
			}
			for _, p := range ports {
				if p < 1 || p > 65535 {
					return nil, fmt.Errorf("substrate: egress_rules[%d] has invalid port %d (must be 1..65535)", i, p)
				}
				explicitRulesByPort[int32(p)] = append(explicitRulesByPort[int32(p)], normalized)
				if err := add(protoName, normalized, int32(p), effects, effectsKey, true); err != nil {
					return nil, err
				}
			}
		}
	}

	// Step B: trusted hub endpoint.
	hubHost, hubPort, hubProtocol, err := trustedHubEgress(trustedHubEndpoint, publicProtocol)
	if err != nil {
		return nil, err
	}
	if hubHost != "" {
		// If the trusted hub is an https:// endpoint already covered by an
		// explicit egress_rules pattern on that port (exact or wildcard), let
		// the explicit rule govern it without shadowing. Cleartext http://
		// hubs still go through add() so conflicts with a TLS rule on the same
		// (host, port) fail closed.
		if hubProtocol == substrateEgressProtoHTTP || !substrate.EgressAllowCovers(explicitRulesByPort[hubPort], hubHost) {
			if err := add(hubProtocol, hubHost, hubPort, nil, "", false); err != nil {
				return nil, err
			}
		}
	}

	// Step C: default port-443 public hosts.
	for _, h := range hostnames {
		if h == hubHost && (hubProtocol != publicProtocol || hubPort != substratePublicEgressPort) {
			// The hub's own explicit-port rule above replaces the default
			// public 443 rule for it.
			continue
		}
		if substrate.EgressAllowCovers(explicitRulesByPort[substratePublicEgressPort], h) {
			// Already governed by an explicit port-443 egress_rules entry
			// (exact or wildcard); never emit an exact default rule that
			// would outrank a wildcard's protocol or replace_headers effects.
			continue
		}
		if err := add(publicProtocol, h, substratePublicEgressPort, nil, "", false); err != nil {
			return nil, err
		}
	}

	keys := make([]substrateEgressGroupKey, 0, len(groups))
	for k := range groups {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].protocol != keys[j].protocol {
			return substrateEgressProtocolOrder[keys[i].protocol] < substrateEgressProtocolOrder[keys[j].protocol]
		}
		if keys[i].port != keys[j].port {
			return keys[i].port < keys[j].port
		}
		return keys[i].effectsKey < keys[j].effectsKey
	})

	rules := make([]*ateapipb.EgressRule, 0, len(keys))
	for _, k := range keys {
		hosts := groups[k]
		sort.Strings(hosts)
		for start := 0; start < len(hosts); start += substrateMaxEgressRuleHostnames {
			end := min(start+substrateMaxEgressRuleHostnames, len(hosts))
			chunk := hosts[start:end]
			ports := &ateapipb.Ports{Numbers: []int32{k.port}}
			switch k.protocol {
			case substrateEgressProtoHTTP:
				rules = append(rules, &ateapipb.EgressRule{Http: &ateapipb.HttpRule{Hostnames: chunk, Ports: ports}})
			case substrateEgressProtoHTTPS:
				var effects *ateapipb.HttpRuleEffects
				if raw := effectsByKey[k.effectsKey]; raw != nil {
					effects = proto.Clone(raw).(*ateapipb.HttpRuleEffects)
				}
				rules = append(rules, &ateapipb.EgressRule{Https: &ateapipb.HttpsRule{Hostnames: chunk, Ports: ports, Effects: effects}})
			case substrateEgressProtoTLSPassthrough:
				rules = append(rules, &ateapipb.EgressRule{TlsPassthrough: &ateapipb.TlsPassthroughRule{Hostnames: chunk, Ports: ports}})
			default:
				return nil, fmt.Errorf("substrate: unsupported egress protocol %q", k.protocol)
			}
		}
	}
	if len(rules) > substrateMaxEgressPolicyRules {
		return nil, fmt.Errorf("substrate: egress policy has %d rules, exceeding Substrate's maximum of %d", len(rules), substrateMaxEgressPolicyRules)
	}

	return &ateapipb.CreateActorEgressPolicyRequest{
		Actor: &ateapipb.ObjectRef{Atespace: atespace, Name: actorName},
		EgressPolicy: &ateapipb.EgressPolicy{
			Metadata: &ateapipb.ResourceMetadata{Atespace: atespace, Name: "default"},
			Rules:    rules,
		},
	}, nil
}

// trustedHubEgress resolves the trusted hub endpoint into its normalized
// egress host, explicit port and protocol: http:// is cleartext Http
// (default port 80); https:// (or no scheme) is publicProtocol (default
// port 443). Returns an empty host and nil error when the endpoint is
// unset, and returns an error when the URL cannot be parsed or carries a
// non-numeric or out-of-range port (must be 1..65535).
func trustedHubEgress(endpoint, publicProtocol string) (host string, port int32, protocol string, err error) {
	raw := strings.TrimSpace(endpoint)
	if raw == "" {
		return "", 0, "", nil
	}
	candidate := raw
	if !strings.Contains(candidate, "://") {
		candidate = "https://" + candidate
	}
	u, parseErr := url.Parse(candidate)
	if parseErr != nil {
		return "", 0, "", fmt.Errorf("substrate: invalid trusted hub endpoint %q: %w", endpoint, parseErr)
	}
	host = strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if host == "" {
		return "", 0, "", nil
	}
	protocol, port = publicProtocol, substratePublicEgressPort
	if strings.EqualFold(u.Scheme, "http") {
		protocol, port = substrateEgressProtoHTTP, 80
	}
	if p := u.Port(); p != "" {
		n, perr := strconv.ParseInt(p, 10, 32)
		if perr != nil || n < 1 || n > 65535 {
			return "", 0, "", fmt.Errorf("substrate: trusted hub endpoint %q has invalid port %q (must be 1..65535)", endpoint, p)
		}
		port = int32(n)
	}
	return host, port, protocol, nil
}
