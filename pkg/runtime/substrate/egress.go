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

package substrate

import (
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/envpolicy"
	"github.com/GoogleCloudPlatform/scion/pkg/substrateenv"
	"golang.org/x/net/idna"
	"golang.org/x/net/publicsuffix"
	"k8s.io/apimachinery/pkg/util/validation"
)

// egressAllowCatchAllValues are exact egress_allow entries (compared after
// trim/lowercase/one-trailing-dot-strip) that would authorize traffic to
// any destination. Not load-bearing for correctness on its own — a
// catch-all also fails the public-hostname grammar below — but gives a
// clearer error than "not a valid hostname" for the obvious spellings.
var egressAllowCatchAllValues = map[string]bool{
	"all":       true,
	"*":         true,
	"0.0.0.0/0": true,
	"::/0":      true,
}

// egressAllowBlockedHostSuffixes are hostname suffixes that always resolve
// inside the cluster, via mDNS, or to loopback, regardless of what CIDR
// range backs them at any given moment. Kept as a second layer on top of
// the public-suffix check below: every one of these is already rejected by
// requiring an ICANN-managed public suffix (none of
// "svc"/"cluster.local"/"internal"/"local"/"localhost" is one), but an
// explicit list doesn't depend on the public suffix list never changing to
// include one.
var egressAllowBlockedHostSuffixes = []string{
	".svc",
	".cluster.local",
	".internal",
	".local",
	".localhost",
}

// egressAllowBlockedHostNames are exact hostnames (after normalization)
// that resolve to loopback/local via convention rather than a suffix rule.
var egressAllowBlockedHostNames = map[string]bool{
	// The traditional /etc/hosts loopback alias on many Linux
	// distributions; resolved locally regardless of DNS.
	"localhost.localdomain": true,
}

// egressAllowLabelPattern matches one ASCII LDH-only DNS label: a letter or
// digit, optionally followed by up to 61 letters/digits/hyphens and ending
// in a letter or digit (RFC 1035 label syntax, lowercase since entries are
// normalized before this runs). Applied to the IDNA-converted ASCII form,
// so an internationalized label appears here as its "xn--..." punycode
// encoding. Rejects empty labels (from "..", e.g. a double trailing dot
// surviving normalization's single-dot strip) and leading/trailing
// hyphens.
var egressAllowLabelPattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// egressAllowMaxLength is the maximum length, in characters, of a fully
// qualified domain name in presentation form (RFC 1035 §3.1 / RFC 1123
// §2.1's 255-octet wire-format limit, minus the root label and length-octet
// accounting, works out to 253 characters of dotted text without a trailing
// dot). Counted against the exact string NormalizeEgressAllowEntry returns
// — including a leading "*." wildcard prefix, since that's what's actually
// sent — not just the hostname portion: idna.Lookup doesn't set
// VerifyDNSLength, so nothing else in this file enforces it, and an
// over-length entry that passed validation here would only fail later,
// inside Substrate's own CreateActorEgressPolicy call, which would break
// the invariant that whatever validates here is guaranteed sendable.
const egressAllowMaxLength = 253

// egressAllowSpecialUseTLDs are top-level domains that ARE, or overlap
// with, an ICANN-listed public-suffix entry but are carved out by their own
// RFC for a special-use purpose rather than ordinary public hosts — so the
// generic ICANN-suffix check in egressAllowSuffixOK would not, on its own,
// reject them. Checked, and rejected, before either of that function's two
// numbered rules run.
var egressAllowSpecialUseTLDs = map[string]string{
	// "arpa" is itself a real, ICANN-managed IANA infrastructure TLD, so
	// rule 1 alone would accept it — but everything actually delegated
	// under it is special-use by convention, not a public host:
	// "home.arpa" (RFC 8375, a private local-network zone),
	// "in-addr.arpa"/"ip6.arpa" (reverse DNS).
	"arpa": "the \"arpa\" top-level domain is reserved for special-use and reverse-DNS zones, not public hosts",
	// "onion" appears in the PSL's ICANN section (so rule 1 alone would
	// accept it too), but RFC 7686 reserves it for Tor hidden-service
	// addresses: compliant resolvers return NXDOMAIN for it, and only
	// Tor-aware software resolves it at all — never the public DNS.
	"onion": "the \"onion\" top-level domain is a special-use name for Tor hidden services (RFC 7686), not resolvable via the public DNS",
}

// Validate rejects a substrate configuration block that is malformed or
// would let a Substrate actor reach the router, other in-cluster services,
// or "everything" through its EgressPolicy. It checks:
//
//   - the removed sandbox_class / sandbox_config_name keys;
//   - router_endpoint (https:// URL) and router_connect_endpoint (host:port);
//   - egress_allow (public hosts; see ValidateEgressAllow),
//     egress_trust_bundle / egress_trust_bundles, egress_default_protocol, and
//     egress_rules (including credential_uri / actor_jwt / placeholder_env).
//
// Threat model: the bootstrap nonce fallback (substrate-runtime.md §5.2)
// trusts whichever caller reaches the control server's /bootstrap endpoint
// first. The NetworkPolicy restricting router ingress to the broker
// namespace is the primary defense against an unauthorized bootstrap; this
// validation is the second layer, keeping a legitimately-bootstrapped actor
// from being able to reach the router (and thereby bootstrap or exec
// against *other* actors) or other in-cluster services via its own egress,
// regardless of what an operator puts in egress_allow.
//
// s is the substrate-specific config block (config.V1SubstrateConfig); the
// type itself stays in pkg/config (config parsing stays in config), but the
// substrate-specific validation rules live here with the runtime they gate.
func Validate(s *config.V1SubstrateConfig) error {
	if s == nil {
		return nil
	}
	const prefix = "runtimes.<name>.substrate."
	if s.SandboxClass != "" {
		return fmt.Errorf("%ssandbox_class is no longer supported by Substrate v1.0.0: the sandbox class comes from the WorkerPool's spec.sandboxClasses[].configRef, selected with worker_selector; remove sandbox_class", prefix)
	}
	if s.SandboxConfigName != "" {
		return fmt.Errorf("%ssandbox_config_name is no longer supported by Substrate v1.0.0: the sandbox configuration comes from the WorkerPool's spec.sandboxClasses[].configRef, selected with worker_selector; remove sandbox_config_name", prefix)
	}
	if s.RouterEndpoint != "" {
		if err := ValidateRouterEndpoint(s.RouterEndpoint); err != nil {
			return fmt.Errorf("%srouter_endpoint: %w", prefix, err)
		}
	}
	if strings.TrimSpace(s.RouterConnectEndpoint) != "" {
		if err := ValidateRouterConnectEndpoint(s.RouterConnectEndpoint); err != nil {
			return fmt.Errorf("%srouter_connect_endpoint: %w", prefix, err)
		}
	}
	if err := ValidateEgressAllow(s.EgressAllow); err != nil {
		return fmt.Errorf("%segress_allow: %w", prefix, err)
	}
	if err := ValidateEgressTrustBundle(s.EgressTrustBundle); err != nil {
		return fmt.Errorf("%segress_trust_bundle: %w", prefix, err)
	}
	if err := ValidateEgressTrustBundles(s.EgressTrustBundles); err != nil {
		return fmt.Errorf("%segress_trust_bundles: %w", prefix, err)
	}
	if s.EgressTrustBundle != "" && len(s.EgressTrustBundles) > 0 {
		return fmt.Errorf("%segress_trust_bundle and %segress_trust_bundles are mutually exclusive; set only one", prefix, prefix)
	}
	if err := ValidateEgressDefaultProtocol(s); err != nil {
		return fmt.Errorf("%segress_default_protocol: %w", prefix, err)
	}
	if err := ValidateEgressRules(s); err != nil {
		return fmt.Errorf("%segress_rules: %w", prefix, err)
	}
	if err := validateTrustBundleProtocolCompatibility(s); err != nil {
		return fmt.Errorf("%segress_trust_bundles: %w", prefix, err)
	}
	if err := ValidateBootstrapAuth(s.BootstrapAuth); err != nil {
		return fmt.Errorf("%sbootstrap_auth: %w", prefix, err)
	}
	if err := ValidateActorJWTIssuer(s.ActorJWTIssuer); err != nil {
		return fmt.Errorf("%sactor_jwt_issuer: %w", prefix, err)
	}
	if s.APIEndpoint != "" && EffectiveBootstrapAuth(*s) == config.SubstrateBootstrapAuthActorJWT {
		if _, err := ResolveActorJWTIssuer(s); err != nil {
			return fmt.Errorf("%sactor_jwt_issuer: %w", prefix, err)
		}
	}
	if err := ValidateImageDigestResolution(s.ImageDigestResolution); err != nil {
		return fmt.Errorf("%simage_digest_resolution: %w", prefix, err)
	}
	if err := ValidateImageDigestAllowedRegistries(s.ImageDigestAllowedRegistries); err != nil {
		return fmt.Errorf("%simage_digest_allowed_registries: %w", prefix, err)
	}
	if err := ValidateImageDigestCacheTTL(s.ImageDigestCacheTTL); err != nil {
		return fmt.Errorf("%simage_digest_cache_ttl: %w", prefix, err)
	}
	if err := ValidateStateNamespace(s.StateNamespace); err != nil {
		return fmt.Errorf("%sstate_namespace: %w", prefix, err)
	}
	if err := validateTemplateGCInterval(s.TemplateGCInterval); err != nil {
		return fmt.Errorf("%stemplate_gc_interval: %w", prefix, err)
	}
	if err := validateNonNegativeDuration(s.TemplateGCTTL); err != nil {
		return fmt.Errorf("%stemplate_gc_ttl: %w", prefix, err)
	}
	if s.TemplateGCMaxCount < 0 {
		return fmt.Errorf("%stemplate_gc_max_count: must be non-negative (got %d)", prefix, s.TemplateGCMaxCount)
	}
	if s.SourceTag != "" {
		if err := api.ValidateSubstrateTagRef(s.SourceTag); err != nil {
			return fmt.Errorf("%ssource_tag: %w", prefix, err)
		}
	}
	return nil
}

// ValidateStateNamespace accepts an empty string (default: pod's own
// namespace) or a valid Kubernetes Namespace name (DNS-1123 label: 1..63
// lowercase alphanumeric characters or '-', starting and ending with an
// alphanumeric character).
func ValidateStateNamespace(ns string) error {
	if ns == "" {
		return nil
	}
	if len(ns) > 63 {
		return fmt.Errorf("state_namespace %q exceeds 63 characters", ns)
	}
	for i := 0; i < len(ns); i++ {
		c := ns[i]
		isLower := c >= 'a' && c <= 'z'
		isDigit := c >= '0' && c <= '9'
		if isLower || isDigit {
			continue
		}
		if c == '-' && i > 0 && i < len(ns)-1 {
			continue
		}
		return fmt.Errorf("state_namespace %q must be a valid Kubernetes DNS-1123 label (lowercase alphanumeric and '-', starting and ending with an alphanumeric character)", ns)
	}
	return nil
}

// MinTemplateGCInterval is the shortest non-zero interval allowed for
// periodic ActorTemplate GC sweeps so a misconfiguration cannot spin
// cluster-wide list RPCs against ate-api-server.
const MinTemplateGCInterval = time.Minute

// validateTemplateGCInterval accepts "" (use default), "0s" (disable GC), or
// any Go duration >= MinTemplateGCInterval.
func validateTemplateGCInterval(raw string) error {
	if raw == "" {
		return nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return fmt.Errorf("invalid duration %q: %w", raw, err)
	}
	if d < 0 {
		return fmt.Errorf("duration %q must be non-negative", raw)
	}
	if d > 0 && d < MinTemplateGCInterval {
		return fmt.Errorf("duration %q must be 0s (disabled) or at least %s", raw, MinTemplateGCInterval)
	}
	return nil
}

// validateNonNegativeDuration accepts "" (use default) or any Go duration
// string that parses to >= 0 ("0s" disables the corresponding policy).
func validateNonNegativeDuration(raw string) error {
	if raw == "" {
		return nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return fmt.Errorf("invalid duration %q: %w", raw, err)
	}
	if d < 0 {
		return fmt.Errorf("duration %q must be non-negative", raw)
	}
	return nil
}

// ImageDigestResolution modes accepted by V1SubstrateConfig.ImageDigestResolution.
const (
	// ImageDigestResolutionResolve resolves registry-qualified image tags to
	// immutable sha256 digests via OCI Distribution v2 before creating an
	// ActorTemplate. This is the default when ImageDigestResolution is empty.
	ImageDigestResolutionResolve = "resolve"
	// ImageDigestResolutionStrict disables tag-to-digest resolution and fails
	// closed unless the image is already pinned by a valid @sha256:<64 hex>
	// digest.
	ImageDigestResolutionStrict = "strict"
)

// ValidateImageDigestResolution rejects values other than "", "resolve", and
// "strict".
func ValidateImageDigestResolution(mode string) error {
	switch mode {
	case "", ImageDigestResolutionResolve, ImageDigestResolutionStrict:
		return nil
	default:
		return fmt.Errorf("%q is not supported; valid values are %q (default) and %q",
			mode, ImageDigestResolutionResolve, ImageDigestResolutionStrict)
	}
}

// MaxImageDigestCacheTTL bounds V1SubstrateConfig.ImageDigestCacheTTL so a
// typo cannot pin mutable tags indefinitely in broker memory.
const MaxImageDigestCacheTTL = 24 * time.Hour

// ValidateImageDigestCacheTTL validates V1SubstrateConfig.ImageDigestCacheTTL:
// empty (uses DefaultImageDigestCacheTTL) or a non-negative Go duration string
// up to MaxImageDigestCacheTTL ("0s" disables caching).
func ValidateImageDigestCacheTTL(raw string) error {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	d, err := time.ParseDuration(trimmed)
	if err != nil {
		return fmt.Errorf("%q is not a valid Go duration (e.g. \"5m\", \"0s\"): %w", raw, err)
	}
	if d < 0 {
		return fmt.Errorf("%q must not be negative", raw)
	}
	if d > MaxImageDigestCacheTTL {
		return fmt.Errorf("%q exceeds maximum allowed TTL (%s)", raw, MaxImageDigestCacheTTL)
	}
	return nil
}

// ValidateImageDigestAllowedRegistries validates every entry in
// V1SubstrateConfig.ImageDigestAllowedRegistries via
// NormalizeRegistryAllowEntry.
func ValidateImageDigestAllowedRegistries(entries []string) error {
	for _, raw := range entries {
		if _, err := NormalizeRegistryAllowEntry(raw); err != nil {
			return err
		}
	}
	return nil
}

// NormalizeRegistryAllowEntry validates raw as a public container registry
// hostname (exact host[:port] or single-label wildcard "*.domain.tld[:port]")
// using the same public-FQDN grammar as NormalizeEgressAllowEntry so IP
// literals, catch-alls, localhost, and cluster-internal DNS suffixes are
// refused. Returns "", nil for blank entries.
func NormalizeRegistryAllowEntry(raw string) (string, error) {
	e := strings.TrimSpace(raw)
	e = strings.ToLower(e)
	if e == "" {
		return "", nil
	}
	if strings.Contains(e, "://") || strings.ContainsAny(e, "/?# \t\r\n") {
		return "", fmt.Errorf("registry allowlist entry %q must be a hostname or host:port without a scheme, path, or whitespace", raw)
	}
	host := e
	port := ""
	if strings.Contains(e, ":") {
		var err error
		host, port, err = net.SplitHostPort(e)
		if err != nil || host == "" {
			return "", fmt.Errorf("registry allowlist entry %q is not a valid host:port", raw)
		}
		n, perr := strconv.ParseUint(port, 10, 16)
		if perr != nil || n == 0 || strconv.FormatUint(n, 10) != port {
			return "", fmt.Errorf("registry allowlist entry %q has invalid port %q (must be 1..65535)", raw, port)
		}
	}
	normHost, err := NormalizeEgressAllowEntry(host)
	if err != nil {
		return "", fmt.Errorf("registry allowlist entry %q: %w", raw, err)
	}
	if normHost == "" {
		return "", fmt.Errorf("registry allowlist entry %q has an empty hostname", raw)
	}
	if normHost == "index.docker.io" || normHost == "registry-1.docker.io" {
		normHost = "docker.io"
	}
	if port != "" && port != "443" {
		return normHost + ":" + port, nil
	}
	return normHost, nil
}

// RegistryAllowCovers reports whether registry ("host" or "host:port", never
// carrying a scheme or path) is covered by any entry in entries.
func RegistryAllowCovers(entries []string, registry string) bool {
	regHost, regPort := splitRegistryHostPort(strings.ToLower(strings.TrimSpace(registry)))
	regHost = strings.TrimSuffix(regHost, ".")
	if regHost == "index.docker.io" || regHost == "registry-1.docker.io" {
		regHost = "docker.io"
	}
	if regPort == "443" {
		regPort = ""
	}
	for _, rawEntry := range entries {
		entry, err := NormalizeRegistryAllowEntry(rawEntry)
		if err != nil || entry == "" {
			continue
		}
		entryHost, entryPort := splitRegistryHostPort(entry)
		if entryPort != regPort {
			continue
		}
		if egressAllowEntryCovers(entryHost, regHost) {
			return true
		}
	}
	return false
}

// splitRegistryHostPort splits a normalized registry authority into host and
// port, normalizing the default HTTPS port "443" to "".
func splitRegistryHostPort(authority string) (host, port string) {
	if strings.Contains(authority, ":") {
		if h, p, err := net.SplitHostPort(authority); err == nil {
			if p == "443" {
				p = ""
			}
			return h, p
		}
	}
	return authority, ""
}

// ValidateRouterEndpoint requires router_endpoint to be an https:// URL with
// a non-empty host. Substrate v1 serves atenet-router over TLS 1.3 mTLS only,
// so plaintext http:// (or scheme-less) router URLs fail closed at validation
// rather than risking a plaintext downgrade of bootstrap/exec traffic.
func ValidateRouterEndpoint(raw string) error {
	trimmed := strings.TrimSpace(raw)
	u, err := url.Parse(trimmed)
	if err != nil || !strings.EqualFold(u.Scheme, "https") || u.Hostname() == "" {
		return fmt.Errorf("%q must use https:// with a host (plaintext http:// is not supported)", raw)
	}
	return nil
}

// ValidateRouterConnectEndpoint requires router_connect_endpoint to be a
// "host:port" address without a URL scheme, with a non-empty host and a
// numeric port in 1..65535.
func ValidateRouterConnectEndpoint(raw string) error {
	trimmed := strings.TrimSpace(raw)
	if strings.Contains(trimmed, "://") {
		return fmt.Errorf("%q must be host:port without a URL scheme", raw)
	}
	host, port, err := net.SplitHostPort(trimmed)
	if err != nil || host == "" {
		return fmt.Errorf("%q must be a valid host:port with a non-empty host", raw)
	}
	if strings.ContainsAny(host, "/?# \t\r\n") {
		return fmt.Errorf("%q host %q must not contain a URL path, query, or whitespace", raw, host)
	}
	n, perr := strconv.ParseUint(port, 10, 16)
	if perr != nil || n == 0 {
		return fmt.Errorf("%q has invalid port %q (must be 1..65535)", raw, port)
	}
	return nil
}

const (
	// EgressMITMTrustBundle is Substrate's well-known egress gateway MITM CA
	// trust bundle name (docs/guides/egress-trust-bundle.md in
	// agent-substrate/substrate). Required for https (MITM) egress rules.
	EgressMITMTrustBundle = "egress-mitm.ate.dev"
	// SystemRootsTrustBundle is Substrate's well-known public WebPKI root CA
	// trust bundle name. Project alongside EgressMITMTrustBundle when an actor
	// mixes https (MITM) and tls_passthrough egress rules.
	SystemRootsTrustBundle = "system-roots.ate.dev"

	// EgressProtocolHTTPS selects gateway-intercepted (MITM) HTTPS egress
	// rules on atenet-egress.
	EgressProtocolHTTPS = "https"
	// EgressProtocolTLSPassthrough selects SNI-filtered TLS passthrough egress
	// rules without gateway decryption.
	EgressProtocolTLSPassthrough = "tls_passthrough"

	// DefaultEgressPlaceholderValue is the default non-secret placeholder
	// injected into a PlaceholderEnv actor environment variable when
	// V1SubstrateCredentialHeader.PlaceholderValue is unset.
	DefaultEgressPlaceholderValue = "scion-egress-injected"
)

// Substrate EgressPolicy / CredentialHeader admission bounds matching
// third_party/ateapipb/ateapi.proto and
// agent-substrate/substrate/cmd/ateapi/internal/apivalidation/egress_policy.go.
const (
	maxEgressRuleHostnames    = 256
	maxEgressRulePorts        = 16
	maxEgressReplaceHeaders   = 16
	maxActorJWTAudiences      = 16
	maxActorJWTAudienceLength = 512
	minActorJWTExpirationSec  = 300
	maxActorJWTExpirationSec  = 3600
	egressDefaultPublicPort   = 443
	maxEgressPolicyRulesLimit = 256
)

var (
	// httpHeaderNamePattern matches RFC 9110 HTTP token characters, matching
	// Substrate's formatPattern_ate_http_header_name (non-empty).
	httpHeaderNamePattern = regexp.MustCompile(`^[-A-Za-z0-9!#$%&'*+.^_` + "`" + `|~]+$`)
	// httpHeaderValuePattern rejects ASCII control characters except HTAB,
	// matching Substrate's formatPattern_ate_http_header_value.
	httpHeaderValuePattern = regexp.MustCompile(`^[^\x00-\x08\x0A-\x1F\x7F]*$`)
	// placeholderEnvNamePattern matches valid POSIX environment variable names.
	placeholderEnvNamePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

	reservedPlaceholderEnvNames = map[string]bool{
		"PATH":    true,
		"HOME":    true,
		"USER":    true,
		"LOGNAME": true,
		"SHELL":   true,
		"PWD":     true,
		"TERM":    true,
		"LANG":    true,
	}
)

func isSupportedTrustBundleName(name string) bool {
	return name == EgressMITMTrustBundle || name == SystemRootsTrustBundle
}

// ValidateEgressTrustBundle rejects an egress_trust_bundle value that is not
// empty (off) and not one of Substrate's built-in trust bundle names
// ("egress-mitm.ate.dev" or "system-roots.ate.dev"). Failing fast here with an
// error naming the supported values avoids an opaque actor-start failure in
// atelet later.
func ValidateEgressTrustBundle(name string) error {
	if name == "" || isSupportedTrustBundleName(name) {
		return nil
	}
	return fmt.Errorf("egress_trust_bundle %q is not supported; supported Substrate trust bundle names are %q and %q",
		name, EgressMITMTrustBundle, SystemRootsTrustBundle)
}

// ValidateEgressTrustBundles validates an explicit list of Substrate trust
// bundle names (egress_trust_bundles), rejecting empty elements, unknown names,
// and duplicates.
func ValidateEgressTrustBundles(names []string) error {
	seen := make(map[string]struct{}, len(names))
	for i, name := range names {
		if !isSupportedTrustBundleName(name) {
			return fmt.Errorf("egress_trust_bundles[%d] %q is not supported; supported Substrate trust bundle names are %q and %q",
				i, name, EgressMITMTrustBundle, SystemRootsTrustBundle)
		}
		if _, dup := seen[name]; dup {
			return fmt.Errorf("egress_trust_bundles[%d] %q is duplicated", i, name)
		}
		seen[name] = struct{}{}
	}
	return nil
}

// ResolvedEgressTrustBundles returns the canonically sorted trust bundle names
// to project into the ActorTemplate's system-info TrustBundleDataSource.Names,
// or nil when trust-bundle projection is off. Sorting makes golden template
// hashing independent of list order in settings.yaml (Substrate treats
// TrustBundleDataSource.Names as an unordered set).
//
// When the legacy single-string EgressTrustBundle is set to
// "egress-mitm.ate.dev" and the runtime mixes https with tls_passthrough rules
// (via EgressDefaultProtocol or EgressRules), "system-roots.ate.dev" is
// appended automatically so passthrough TLS connections validate against
// public WebPKI roots alongside MITM-intercepted connections.
func ResolvedEgressTrustBundles(sc config.V1SubstrateConfig) []string {
	if len(sc.EgressTrustBundles) > 0 {
		out := slices.Clone(sc.EgressTrustBundles)
		slices.Sort(out)
		return out
	}
	if sc.EgressTrustBundle == "" {
		return nil
	}
	if sc.EgressTrustBundle == EgressMITMTrustBundle && configUsesTLSPassthrough(sc) {
		return []string{EgressMITMTrustBundle, SystemRootsTrustBundle}
	}
	return []string{sc.EgressTrustBundle}
}

// HasEgressMITMTrustBundle reports whether the runtime's resolved trust bundle
// list includes Substrate's MITM gateway CA ("egress-mitm.ate.dev").
func HasEgressMITMTrustBundle(sc config.V1SubstrateConfig) bool {
	if len(sc.EgressTrustBundles) > 0 {
		return slices.Contains(sc.EgressTrustBundles, EgressMITMTrustBundle)
	}
	return sc.EgressTrustBundle == EgressMITMTrustBundle
}

// EffectiveDefaultEgressProtocol returns the default TLS protocol for public
// egress hosts (and https:// hub endpoints) not covered by an explicit
// egress_rules entry: EgressDefaultProtocol when explicitly set, otherwise
// "https" when "egress-mitm.ate.dev" is projected, else "tls_passthrough".
func EffectiveDefaultEgressProtocol(sc config.V1SubstrateConfig) string {
	if sc.EgressDefaultProtocol != "" {
		return sc.EgressDefaultProtocol
	}
	if HasEgressMITMTrustBundle(sc) {
		return EgressProtocolHTTPS
	}
	return EgressProtocolTLSPassthrough
}

// EffectiveRuleProtocol returns the resolved TLS protocol for one
// V1SubstrateEgressRule: its explicit Protocol if set, else "https" when
// ReplaceHeaders is non-empty, else EffectiveDefaultEgressProtocol(sc).
func EffectiveRuleProtocol(sc config.V1SubstrateConfig, rule config.V1SubstrateEgressRule) string {
	if rule.Protocol != "" {
		return rule.Protocol
	}
	if len(rule.ReplaceHeaders) > 0 {
		return EgressProtocolHTTPS
	}
	return EffectiveDefaultEgressProtocol(sc)
}

func configUsesTLSPassthrough(sc config.V1SubstrateConfig) bool {
	if sc.EgressDefaultProtocol == EgressProtocolTLSPassthrough {
		return true
	}
	for _, r := range sc.EgressRules {
		if r.Protocol == EgressProtocolTLSPassthrough {
			return true
		}
	}
	return false
}

// ValidateEgressDefaultProtocol validates V1SubstrateConfig.EgressDefaultProtocol.
func ValidateEgressDefaultProtocol(s *config.V1SubstrateConfig) error {
	if s == nil || s.EgressDefaultProtocol == "" {
		return nil
	}
	switch s.EgressDefaultProtocol {
	case EgressProtocolHTTPS:
		if !HasEgressMITMTrustBundle(*s) {
			return fmt.Errorf("%q requires %q in egress_trust_bundle or egress_trust_bundles",
				EgressProtocolHTTPS, EgressMITMTrustBundle)
		}
		return nil
	case EgressProtocolTLSPassthrough:
		return nil
	default:
		return fmt.Errorf("%q is not supported; use %q or %q",
			s.EgressDefaultProtocol, EgressProtocolHTTPS, EgressProtocolTLSPassthrough)
	}
}

func validateTrustBundleProtocolCompatibility(s *config.V1SubstrateConfig) error {
	if s == nil || len(s.EgressTrustBundles) == 0 {
		return nil
	}
	if HasEgressMITMTrustBundle(*s) && configUsesTLSPassthrough(*s) && !slices.Contains(s.EgressTrustBundles, SystemRootsTrustBundle) {
		return fmt.Errorf("combining %q with %s egress rules requires %q in egress_trust_bundles so passthrough TLS connections validate public certificates",
			EgressMITMTrustBundle, EgressProtocolTLSPassthrough, SystemRootsTrustBundle)
	}
	return nil
}

// ValidateCredentialURI validates a Substrate credential provider URI matching
// ateapi's validCredentialURI admission rule:
// "ate-secret://<provider-class>/<provider-name>/<tail>", with a DNS-1123
// subdomain host (no port, no userinfo), no query or fragment, no
// percent-encoding or whitespace/control chars, no trailing slash, and at
// least two non-empty path segments.
func ValidateCredentialURI(raw string) error {
	if raw == "" {
		return fmt.Errorf("credential_uri must not be empty")
	}
	if !strings.HasPrefix(raw, "ate-secret://") {
		return fmt.Errorf("credential_uri %q must use the ate-secret:// scheme", raw)
	}
	if strings.Contains(raw, "%") {
		return fmt.Errorf("credential_uri %q must not contain percent-encoding", raw)
	}
	if strings.ContainsAny(raw, "?#") {
		return fmt.Errorf("credential_uri %q must not include a query or fragment", raw)
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] <= 0x20 || raw[i] == 0x7f {
			return fmt.Errorf("credential_uri %q must not contain whitespace or control characters", raw)
		}
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("credential_uri %q is not a valid URI: %w", raw, err)
	}
	if u.Scheme != "ate-secret" || u.Host == "" || u.Host != u.Hostname() {
		return fmt.Errorf("credential_uri %q must name a provider host without a port", raw)
	}
	if u.User != nil {
		return fmt.Errorf("credential_uri %q must not include userinfo", raw)
	}
	if u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return fmt.Errorf("credential_uri %q must not include a query or fragment", raw)
	}
	if errs := validation.IsDNS1123Subdomain(u.Host); len(errs) != 0 {
		return fmt.Errorf("credential_uri %q has invalid provider host %q: %s", raw, u.Host, strings.Join(errs, "; "))
	}
	escapedPath := u.EscapedPath()
	if escapedPath != u.Path {
		return fmt.Errorf("credential_uri %q must not contain percent-encoded or special path characters", raw)
	}
	if !strings.HasPrefix(escapedPath, "/") || strings.HasSuffix(escapedPath, "/") {
		return fmt.Errorf("credential_uri %q path must start with '/' and must not end with '/'", raw)
	}
	parts := strings.Split(strings.TrimPrefix(escapedPath, "/"), "/")
	if len(parts) < 2 {
		return fmt.Errorf("credential_uri %q must have at least two path segments (ate-secret://<provider-class>/<provider-name>/<tail>)", raw)
	}
	for _, part := range parts {
		if part == "" {
			return fmt.Errorf("credential_uri %q must not contain empty path segments", raw)
		}
	}
	return nil
}

// ValidateEgressRules validates V1SubstrateConfig.EgressRules against both
// Scion's public-FQDN security boundary and Substrate's EgressPolicy admission
// rules.
func ValidateEgressRules(s *config.V1SubstrateConfig) error {
	if s == nil || len(s.EgressRules) == 0 {
		return nil
	}

	type coalescedBucket struct {
		protocol   string
		port       int
		effectsKey string
	}
	claimedHostPort := make(map[string]int) // "host|port" -> rule index
	placeholders := make(map[string]string) // env name -> effective placeholder value
	bucketHostCounts := make(map[coalescedBucket]int)

	for i, rule := range s.EgressRules {
		if len(rule.Hostnames) == 0 {
			return fmt.Errorf("[%d].hostnames must contain at least one public hostname", i)
		}
		if len(rule.Hostnames) > maxEgressRuleHostnames {
			return fmt.Errorf("[%d].hostnames has %d entries, exceeding Substrate's maximum of %d per rule", i, len(rule.Hostnames), maxEgressRuleHostnames)
		}

		// Validate protocol explicitly before resolving effective protocol.
		if rule.Protocol != "" && rule.Protocol != EgressProtocolHTTPS && rule.Protocol != EgressProtocolTLSPassthrough {
			return fmt.Errorf("[%d].protocol %q is not supported; use %q or %q (cleartext http is not permitted for public egress rules)",
				i, rule.Protocol, EgressProtocolHTTPS, EgressProtocolTLSPassthrough)
		}
		effProto := EffectiveRuleProtocol(*s, rule)
		if effProto == EgressProtocolHTTPS && !HasEgressMITMTrustBundle(*s) {
			return fmt.Errorf("[%d]: %s egress rules require %q in egress_trust_bundle or egress_trust_bundles",
				i, EgressProtocolHTTPS, EgressMITMTrustBundle)
		}

		// Validate ports (optional; defaults to [443]).
		ports := rule.Ports
		if len(ports) == 0 {
			ports = []int{egressDefaultPublicPort}
		}
		if len(ports) > maxEgressRulePorts {
			return fmt.Errorf("[%d].ports has %d entries, exceeding Substrate's maximum of %d", i, len(ports), maxEgressRulePorts)
		}
		seenPorts := make(map[int]struct{}, len(ports))
		for j, p := range ports {
			if p < 1 || p > 65535 {
				return fmt.Errorf("[%d].ports[%d] %d is out of range (must be 1..65535)", i, j, p)
			}
			if _, dup := seenPorts[p]; dup {
				return fmt.Errorf("[%d].ports[%d] %d is duplicated", i, j, p)
			}
			seenPorts[p] = struct{}{}
		}

		// Validate hostnames with the same public-FQDN grammar as egress_allow.
		seenHosts := make(map[string]struct{}, len(rule.Hostnames))
		for j, rawHost := range rule.Hostnames {
			if strings.TrimSpace(rawHost) == "" {
				return fmt.Errorf("[%d].hostnames[%d] must not be empty", i, j)
			}
			normalized, err := NormalizeEgressAllowEntry(rawHost)
			if err != nil {
				return fmt.Errorf("[%d].hostnames[%d]: %w", i, j, err)
			}
			if _, dup := seenHosts[normalized]; dup {
				return fmt.Errorf("[%d].hostnames[%d] %q is duplicated within the same rule", i, j, normalized)
			}
			seenHosts[normalized] = struct{}{}

			for _, p := range ports {
				key := fmt.Sprintf("%s|%d", normalized, p)
				if prevIdx, exists := claimedHostPort[key]; exists {
					return fmt.Errorf("[%d].hostnames[%d] %q on port %d ties with egress_rules[%d]", i, j, normalized, p, prevIdx)
				}
				claimedHostPort[key] = i
			}
		}

		// Validate replace_headers.
		if len(rule.ReplaceHeaders) > 0 {
			if effProto != EgressProtocolHTTPS {
				return fmt.Errorf("[%d].replace_headers is only supported on %s rules, not %s",
					i, EgressProtocolHTTPS, effProto)
			}
			if len(rule.ReplaceHeaders) > maxEgressReplaceHeaders {
				return fmt.Errorf("[%d].replace_headers has %d entries, exceeding Substrate's maximum of %d",
					i, len(rule.ReplaceHeaders), maxEgressReplaceHeaders)
			}
			seenHeaders := make(map[string]struct{}, len(rule.ReplaceHeaders))
			for j, hdr := range rule.ReplaceHeaders {
				if err := validateCredentialHeader(i, j, hdr, seenHeaders, placeholders); err != nil {
					return err
				}
			}
		}

		effectsKey := canonicalReplaceHeadersKey(rule.ReplaceHeaders)
		for _, p := range ports {
			bucketHostCounts[coalescedBucket{
				protocol:   effProto,
				port:       p,
				effectsKey: effectsKey,
			}] += len(seenHosts)
		}
	}

	coalescedRules := 0
	for _, hostCount := range bucketHostCounts {
		coalescedRules += (hostCount + maxEgressRuleHostnames - 1) / maxEgressRuleHostnames
	}
	if coalescedRules > maxEgressPolicyRulesLimit {
		return fmt.Errorf("configured egress_rules coalesce to %d rules across ports and effects, exceeding Substrate's maximum of %d",
			coalescedRules, maxEgressPolicyRulesLimit)
	}

	return nil
}

// canonicalReplaceHeadersKey returns a deterministic identity string for a
// rule's gateway-side replace_headers effects (ignoring broker-only placeholder
// env fields), matching buildRuleEffects grouping in pkg/runtime.
func canonicalReplaceHeadersKey(headers []config.V1SubstrateCredentialHeader) string {
	if len(headers) == 0 {
		return ""
	}
	sorted := slices.Clone(headers)
	slices.SortFunc(sorted, func(a, b config.V1SubstrateCredentialHeader) int {
		return strings.Compare(strings.ToLower(a.Header), strings.ToLower(b.Header))
	})
	var b strings.Builder
	for _, h := range sorted {
		fmt.Fprintf(&b, "%d:%s|%d:%s|%d:%s|",
			len(h.Header), h.Header,
			len(h.Prefix), h.Prefix,
			len(h.CredentialURI), h.CredentialURI)
		if h.ActorJWT != nil {
			auds := slices.Clone(h.ActorJWT.Audiences)
			slices.Sort(auds)
			fmt.Fprintf(&b, "jwt:%d:%d:", h.ActorJWT.ExpirationSeconds, len(auds))
			for _, a := range auds {
				fmt.Fprintf(&b, "%d:%s,", len(a), a)
			}
		}
		b.WriteByte(';')
	}
	return b.String()
}

func validateCredentialHeader(ruleIdx, hdrIdx int, hdr config.V1SubstrateCredentialHeader, seenHeaders map[string]struct{}, placeholders map[string]string) error {
	loc := fmt.Sprintf("[%d].replace_headers[%d]", ruleIdx, hdrIdx)
	if hdr.Header == "" {
		return fmt.Errorf("%s.header is required", loc)
	}
	if !httpHeaderNamePattern.MatchString(hdr.Header) {
		return fmt.Errorf("%s.header %q is not a valid HTTP header name", loc, hdr.Header)
	}
	normHeader := strings.ToLower(hdr.Header)
	if _, dup := seenHeaders[normHeader]; dup {
		return fmt.Errorf("%s.header %q is duplicated (HTTP header names are case-insensitive)", loc, hdr.Header)
	}
	seenHeaders[normHeader] = struct{}{}

	if hdr.Prefix != "" && !httpHeaderValuePattern.MatchString(hdr.Prefix) {
		return fmt.Errorf("%s.prefix contains invalid HTTP header control characters", loc)
	}

	hasURI := hdr.CredentialURI != ""
	hasJWT := hdr.ActorJWT != nil
	if hasURI == hasJWT {
		if hasURI {
			return fmt.Errorf("%s must set exactly one of credential_uri or actor_jwt, not both", loc)
		}
		return fmt.Errorf("%s must set either credential_uri or actor_jwt", loc)
	}
	if hasURI {
		if err := ValidateCredentialURI(hdr.CredentialURI); err != nil {
			return fmt.Errorf("%s: %w", loc, err)
		}
	}
	if hasJWT {
		if err := validateActorJWTSource(loc, hdr.ActorJWT); err != nil {
			return err
		}
	}

	if hdr.PlaceholderEnv == "" {
		if hdr.PlaceholderValue != "" {
			return fmt.Errorf("%s.placeholder_value requires placeholder_env to be set", loc)
		}
		return nil
	}
	if err := validatePlaceholderEnvName(hdr.PlaceholderEnv); err != nil {
		return fmt.Errorf("%s.placeholder_env: %w", loc, err)
	}
	if hdr.PlaceholderValue != "" && !httpHeaderValuePattern.MatchString(hdr.PlaceholderValue) {
		return fmt.Errorf("%s.placeholder_value contains invalid control characters", loc)
	}
	effVal := hdr.PlaceholderValue
	if effVal == "" {
		effVal = DefaultEgressPlaceholderValue
	}
	if prev, exists := placeholders[hdr.PlaceholderEnv]; exists && prev != effVal {
		return fmt.Errorf("%s.placeholder_env %q has conflicting placeholder values across rules (%q vs %q)",
			loc, hdr.PlaceholderEnv, prev, effVal)
	}
	placeholders[hdr.PlaceholderEnv] = effVal
	return nil
}

func validateActorJWTSource(loc string, jwt *config.V1SubstrateActorJWTSource) error {
	if len(jwt.Audiences) == 0 {
		return fmt.Errorf("%s.actor_jwt.audiences must contain at least one audience", loc)
	}
	if len(jwt.Audiences) > maxActorJWTAudiences {
		return fmt.Errorf("%s.actor_jwt.audiences has %d entries, exceeding Substrate's maximum of %d",
			loc, len(jwt.Audiences), maxActorJWTAudiences)
	}
	seenAud := make(map[string]struct{}, len(jwt.Audiences))
	for k, aud := range jwt.Audiences {
		if aud == "" {
			return fmt.Errorf("%s.actor_jwt.audiences[%d] must not be empty", loc, k)
		}
		if len(aud) > maxActorJWTAudienceLength {
			return fmt.Errorf("%s.actor_jwt.audiences[%d] exceeds %d characters", loc, k, maxActorJWTAudienceLength)
		}
		if _, dup := seenAud[aud]; dup {
			return fmt.Errorf("%s.actor_jwt.audiences[%d] %q is duplicated", loc, k, aud)
		}
		seenAud[aud] = struct{}{}
	}
	if jwt.ExpirationSeconds < minActorJWTExpirationSec || jwt.ExpirationSeconds > maxActorJWTExpirationSec {
		return fmt.Errorf("%s.actor_jwt.expiration_seconds %d must be between %d and %d",
			loc, jwt.ExpirationSeconds, minActorJWTExpirationSec, maxActorJWTExpirationSec)
	}
	return nil
}

func validatePlaceholderEnvName(name string) error {
	if !placeholderEnvNamePattern.MatchString(name) {
		return fmt.Errorf("%q is not a valid environment variable name", name)
	}
	if strings.HasPrefix(name, "SCION_") {
		return fmt.Errorf("%q uses the reserved SCION_ prefix", name)
	}
	if slices.Contains(substrateenv.TrustBundleVarNames, name) {
		return fmt.Errorf("%q is reserved for the projected egress trust bundle", name)
	}
	if reservedPlaceholderEnvNames[name] || envpolicy.HookDenied(name) {
		return fmt.Errorf("%q is a reserved runtime or hook-denied environment variable", name)
	}
	return nil
}

// EgressPlaceholderEnv returns the map of placeholder environment variables
// configured across sc.EgressRules[].ReplaceHeaders[]. Each entry's real
// secret value is withheld from /scion/v1/bootstrap and replaced with the
// returned non-secret placeholder so client SDKs emit the target header for
// atenet-egress to replace while raw secrets stay out of actor memory.
func EgressPlaceholderEnv(sc config.V1SubstrateConfig) map[string]string {
	var out map[string]string
	for _, rule := range sc.EgressRules {
		for _, hdr := range rule.ReplaceHeaders {
			if hdr.PlaceholderEnv == "" {
				continue
			}
			val := hdr.PlaceholderValue
			if val == "" {
				val = DefaultEgressPlaceholderValue
			}
			if out == nil {
				out = make(map[string]string)
			}
			out[hdr.PlaceholderEnv] = val
		}
	}
	return out
}

// ValidateEgressAllow is allowlist-first: it accepts only public FQDNs —
// no IP addresses or CIDRs at all (Substrate's own HostnameRule.patterns,
// which is what these entries feed, explicitly rejects IP addresses;
// CIDRRule support is future work). The full public-suffix
// acceptance rule is isolated in egressAllowSuffixOK; see its doc comment
// for the exact checks (a special-use-TLD block ahead of everything else,
// an ICANN-listed-TLD check, at least one label beneath the domain's own
// matched suffix — ICANN or PRIVATE — and, for a wildcard entry only, a
// third check against wildcard PSL rules).
//
// A "last label is alphabetic" check is not enough on its own: it looks
// like a TLD but doesn't confirm the TLD is actually delegated on the
// public Internet — it would let through Kubernetes' own `pod`/`svc` DNS
// zones, `home.arpa` (RFC 8375), and made-up zones like `lan`/`corp`, all
// of which resolve inside a cluster or a local network rather than the
// public Internet. This matters concretely: `169-254-169-254.default.pod`
// resolves to the GKE metadata server on any cluster, no cluster-specific
// knowledge required. Checking the actual public suffix list catches all
// of these, since none of "pod"/"svc"/"lan"/"corp"/"kom" is a real
// top-level domain, ICANN-managed or otherwise.
//
// Requiring the domain's own matched suffix to be ICANN-managed rejects
// "pod"/"svc"/"lan"/"corp" as needed, but would also reject legitimate
// hostnames on multi-tenant platforms whose PSL entry is in the PRIVATE
// section rather than ICANN's — "storage.googleapis.com" (Google Cloud)
// and "foo.github.io" (GitHub Pages) both fail an "ICANN suffix only"
// check, since "googleapis.com" and "github.io" are PRIVATE PSL entries.
// Splitting the check in two avoids that: the top-level domain alone must
// be ICANN-listed (a real TLD), but the "at least one label beneath the
// suffix" check is evaluated against whichever suffix — ICANN or PRIVATE —
// actually matches the full domain. That accepts real hostnames on
// private-suffix platforms while still rejecting the bare platform domain
// itself ("googleapis.com", "*.googleapis.com", "*.github.io") and every
// made-up or in-cluster zone ("pod", "svc", "lan", "corp", the typo "kom").
//
// A wildcard entry over a remainder that isn't itself a public suffix, but
// where every single-label child of it IS one (a PSL *wildcard* rule, like
// "*.run.app" or "*.compute.amazonaws.com"), is also rejected — that grants
// every tenant on the platform, the same class of problem a bare wildcard
// over "googleapis.com" is. TLD-ness itself is decided from
// publicsuffix.PublicSuffix("x."+tld)'s icann flag, not
// publicsuffix.PublicSuffix(tld)'s, because several real ccTLDs ("ck",
// "er", "fk", "jm", "kh", "mm", "np", "pg") have only a wildcard rule in
// the PSL and no bare-TLD rule, so checking the bare label alone gives a
// false rejection for every host under them. ".onion" (RFC 7686, Tor
// hidden services) is rejected the same way ".arpa" is, via
// egressAllowSpecialUseTLDs: like "arpa", "onion" is itself ICANN-listed,
// so the generic ICANN check alone would not catch it. A single-label
// wildcard remainder ("*.com", "*.co", "*.bd") reaches the public-suffix
// check and gets that check's message, rather than being intercepted
// earlier by a "not fully qualified" single-label message, which would be
// misleading for a wildcard over a bare TLD.
//
// Residual risk, not closed by this or any DNS-name-shape check: an
// ICANN-valid public hostname can still be configured (by its owner, or by
// an attacker exploiting DNS rebinding) to resolve to a private or
// in-cluster IP address — services like nip.io/sslip.io do this
// deliberately and by design, and a wildcard entry over one of them
// authorizes every address it might ever hand out. Only a check performed
// by the egress proxy itself, after DNS resolution, against the address it
// actually connects to, can close that; no client-side allowlist over the
// name alone can.
//
// A leading "*." wildcard label is accepted, but the remainder after it
// must independently satisfy the same rule — "*.com", "*.co", "*.bd", and
// "*.co.uk" are all rejected (the remainder is itself a public suffix with
// no label beneath it, or the remainder's own children are all public
// suffixes via a PSL wildcard rule, as with
// "*.run.app"/"*.compute.amazonaws.com"/"*.compute-1.amazonaws.com"/
// "*.kawasaki.jp"), while "*.example.com" passes ("example.com" has
// "example" beneath the "com" suffix, and "com" has no PSL wildcard rule).
//
// Entries are also capped at egressAllowMaxLength characters, counting a
// wildcard prefix if present, matching the standard DNS presentation-form
// limit.
//
// The existing in-cluster/loopback/local hostname suffix and exact-name
// blocklists (egressAllowBlockedHostSuffixes, egressAllowBlockedHostNames)
// remain as a second layer on top of the public-suffix check — redundant
// against everything the public suffix list already excludes, but not
// dependent on it staying that way.
//
// Empty entries are ignored. The returned error names the offending entry
// as originally written, before normalization.
func ValidateEgressAllow(entries []string) error {
	for _, raw := range entries {
		if _, err := NormalizeEgressAllowEntry(raw); err != nil {
			return err
		}
	}
	return nil
}

// NormalizeEgressAllowEntry validates raw as an egress_allow entry and
// returns the canonical string to send in the actor's EgressPolicy
// (returns "", nil for an empty/whitespace-only entry, which callers
// should skip). This function is deliberately both the validator and the
// normalizer: the string it returns is exactly the string that passed
// every check, so what's validated and what's sent cannot drift apart.
// ValidateEgressAllow and pkg/runtime.substrateEgressHostnames both call
// this; neither should reimplement or bypass it.
func NormalizeEgressAllowEntry(raw string) (string, error) {
	e := strings.TrimSpace(raw)
	e = strings.ToLower(e)
	e = strings.TrimSuffix(e, ".") // at most one trailing dot; see the doc on egressAllowLabelPattern for why a second one isn't stripped too.
	if e == "" {
		return "", nil
	}

	if egressAllowCatchAllValues[e] || isBareWildcard(e) {
		return "", fmt.Errorf("egress_allow entry %q is a catch-all and is not permitted; name a specific public hostname instead", raw)
	}
	if strings.ContainsAny(e, "[]%") {
		return "", fmt.Errorf("egress_allow entry %q contains an unsupported character (brackets or a zone id) and is not permitted", raw)
	}
	if looksLikeIPAttempt(e) {
		return "", fmt.Errorf("egress_allow entry %q: IP/CIDR egress rules not currently supported", raw)
	}

	rest, wildcard := strings.CutPrefix(e, "*.")
	ascii, err := validatePublicHostname(raw, rest, wildcard)
	if err != nil {
		return "", err
	}
	final := ascii
	if wildcard {
		final = "*." + ascii
	}
	// Enforce the total length against the exact string about to be
	// returned (and sent), including a wildcard prefix — not just the
	// hostname portion — so what's validated matches what's sendable, same
	// as everywhere else in this function.
	if len(final) > egressAllowMaxLength {
		return "", fmt.Errorf("egress_allow entry %q is %d characters long, over the %d-character limit for a DNS name", raw, len(final), egressAllowMaxLength)
	}
	return final, nil
}

// EgressAllowCovers reports whether host (a bare, already-lowercased
// hostname — never a URL, never carrying a leading wildcard) is covered by
// any entry in normalizedEntries, each of which must already be the
// canonical form NormalizeEgressAllowEntry returns (this function does not
// re-normalize them). An entry covers host either by an exact match, or —
// when the entry has a leading "*." — when host has exactly one more label
// than the wildcard's own remainder and ends with it: "*.example.com"
// covers "api.example.com" but not "example.com" itself (no label to
// consume) or "a.b.example.com" (more than one extra label) — the same
// single-level shape a TLS wildcard certificate matches, chosen because it
// is the narrowest, least surprising reading of what an operator who wrote
// "*.example.com" meant to authorize.
func EgressAllowCovers(normalizedEntries []string, host string) bool {
	for _, entry := range normalizedEntries {
		if egressAllowEntryCovers(entry, host) {
			return true
		}
	}
	return false
}

func egressAllowEntryCovers(normalizedEntry, host string) bool {
	if normalizedEntry == host {
		return true
	}
	remainder, isWildcard := strings.CutPrefix(normalizedEntry, "*.")
	if !isWildcard {
		return false
	}
	label, ok := strings.CutSuffix(host, "."+remainder)
	return ok && label != "" && !strings.Contains(label, ".")
}

// egressAllowSuffixOK is THE public-suffix acceptance rule. Deliberately
// isolated in its own small function — nothing else in this file depends
// on its internals — so this specific rule can be swapped out on its own
// if it needs to change again.
//
// ascii is the candidate hostname (already IDNA-converted to ASCII, with
// any leading "*." wildcard already stripped by the caller); labels is
// strings.Split(ascii, "."); wildcard reports whether the caller had a
// leading "*." (i.e. this is validating the remainder of a wildcard entry,
// not a bare hostname).
//
// egressAllowSpecialUseTLDs is checked first, unconditionally: some
// ICANN-listed labels ("arpa", "onion") are carved out for a special use
// other than ordinary public hosts, which rule 1 below would not catch on
// its own since they genuinely are ICANN-listed.
//
// Two checks after that, both required:
//
//  1. The top-level domain (the last label) must itself be an
//     ICANN-managed public suffix. Checked as
//     publicsuffix.PublicSuffix("x."+lastLabel), not
//     publicsuffix.PublicSuffix(lastLabel): several real ccTLDs — "ck",
//     "er", "fk", "jm", "kh", "mm", "np", "pg" — have only a wildcard rule
//     ("*.ck") in the PSL, no bare-TLD rule, so PublicSuffix("ck") alone
//     falls through to the unmanaged default and wrongly reports
//     icann==false. Prepending a throwaway label makes the wildcard rule
//     match, so the check works the same way for a wildcard-only ccTLD as
//     for an ordinary one. This is what rejects Kubernetes' own DNS zones
//     ("pod", "svc"), special-use and made-up zones ("lan", "corp"), and
//     typos ("kom") — none of these is a real top-level domain at all,
//     ICANN-managed or otherwise, whether checked bare or with a prepended
//     label.
//  2. The domain must have at least one label beneath its OWN matched
//     public suffix — which may be a PRIVATE-section entry, not only an
//     ICANN one. The public suffix list's PRIVATE section exists
//     precisely for multi-tenant platforms where each subdomain is
//     operated by a different, mutually untrusting party: "googleapis.com"
//     (Google Cloud) and "github.io" (GitHub Pages) are both PRIVATE
//     entries. Treating rule 1 alone as sufficient would accept
//     "googleapis.com" or "*.googleapis.com" as if the whole platform were
//     a single hostname; requiring a label beneath the actual (possibly
//     private) suffix accepts "storage.googleapis.com" and
//     "foo.github.io" — real, specific hostnames on those platforms — while
//     still rejecting the bare platform domain and any wildcard directly
//     over it.
//
// A third check applies only when wildcard is true: some PSL suffixes are
// *wildcard* rules rather than bare ones — "run.app",
// "compute.amazonaws.com", "compute-1.amazonaws.com", "kawasaki.jp" are
// none of them a public suffix by themselves (so rule 2 lets them through:
// "run.app" is a perfectly good specific host, one label under the "app"
// TLD), but every single label prepended to one of them IS its own public
// suffix — the exact multi-tenant-platform shape rule 2 exists to catch —
// so a wildcard entry over the bare remainder ("*.run.app") would grant
// every tenant on the platform, not one specific host, the same problem a
// bare wildcard over "googleapis.com"/"github.io" would be if rule 2 didn't
// already catch those directly. Detected the same way rule 1 detects a
// wildcard-only ccTLD: prepend a throwaway label and ask whether the whole
// thing still comes back as the public suffix.
func egressAllowSuffixOK(ascii string, labels []string, wildcard bool) (ok bool, reason string) {
	lastLabel := labels[len(labels)-1]
	if reason, special := egressAllowSpecialUseTLDs[lastLabel]; special {
		return false, reason
	}

	if _, icann := publicsuffix.PublicSuffix("x." + lastLabel); !icann {
		return false, fmt.Sprintf("top-level domain %q is not a recognized ICANN-managed public suffix — likely a private, unmanaged, or made-up zone (e.g. a Kubernetes DNS zone like \"pod\"/\"svc\", or a typo)", lastLabel)
	}

	suffix, _ := publicsuffix.PublicSuffix(ascii)
	if ascii == suffix {
		return false, fmt.Sprintf("the entry is itself a public suffix (%q) — whether ICANN-managed or a private multi-tenant platform suffix such as \"googleapis.com\"/\"github.io\" — not a specific hostname beneath one", suffix)
	}

	if wildcard {
		probe := "x." + ascii
		if s, _ := publicsuffix.PublicSuffix(probe); s == probe {
			return false, fmt.Sprintf("%q is a wildcard public-suffix rule (every subdomain beneath it is a separate, mutually untrusting tenant, the same shape as \"googleapis.com\"/\"github.io\") — a wildcard egress_allow entry over it would grant every tenant on the platform, not a specific hostname beneath one", ascii)
		}
	}

	return true, ""
}

// validatePublicHostname validates hostname (already lowercased/trimmed,
// and with any leading "*." wildcard label already removed by the caller)
// against the public-FQDN grammar, returning its canonical ASCII form.
// wildcard reports whether the caller had a leading "*." — see
// egressAllowSuffixOK's doc for why that changes the suffix check, and the
// single-label case just below for why it changes that check too: a bare
// single-label entry like "com" is rejected as "not fully qualified", since
// a resolver could fold it into a search-domain suffix — but a *wildcard*
// single-label remainder like "*.com" has no such ambiguity (there's
// nothing to search-domain-expand under a wildcard), so it's let through to
// egressAllowSuffixOK, which rejects it for the more specific and more
// accurate reason that "com" is itself a public suffix.
func validatePublicHostname(raw, hostname string, wildcard bool) (string, error) {
	ascii, err := idna.Lookup.ToASCII(hostname)
	if err != nil {
		return "", fmt.Errorf("egress_allow entry %q is not a valid hostname (or valid internationalized domain name): %w", raw, err)
	}

	labels := strings.Split(ascii, ".")
	if len(labels) < 2 && !wildcard {
		return "", fmt.Errorf("egress_allow entry %q is a single-label hostname, which can resolve through a cluster or local DNS search domain; use a fully-qualified hostname", raw)
	}
	for _, label := range labels {
		if !egressAllowLabelPattern.MatchString(label) {
			return "", fmt.Errorf("egress_allow entry %q has an invalid DNS label %q (labels must be ASCII letters, digits, and hyphens, and must not start or end with a hyphen, or be empty)", raw, label)
		}
	}

	if ok, reason := egressAllowSuffixOK(ascii, labels, wildcard); !ok {
		return "", fmt.Errorf("egress_allow entry %q: %s", raw, reason)
	}

	for _, blockedSuffix := range egressAllowBlockedHostSuffixes {
		if strings.HasSuffix(ascii, blockedSuffix) {
			return "", fmt.Errorf("egress_allow entry %q targets an in-cluster or local DNS suffix (%q) and is not permitted", raw, blockedSuffix)
		}
	}
	if egressAllowBlockedHostNames[ascii] {
		return "", fmt.Errorf("egress_allow entry %q is a well-known loopback/local alias and is not permitted", raw)
	}

	return ascii, nil
}

// isBareWildcard reports whether entry consists only of '*' and '.'
// characters (e.g. "*", "**", "*.*", ".*"), which match everything or close
// to it. A legitimate single-label wildcard such as "*.example.com" is not
// bare — it has a non-wildcard, non-dot suffix.
func isBareWildcard(entry string) bool {
	if !strings.Contains(entry, "*") {
		return false
	}
	return strings.Trim(entry, "*.") == ""
}

// looksLikeIPAttempt reports whether entry is an IP address or CIDR,
// canonical or not — anything from a clean net/netip-parseable address to
// an inet_aton-style mixed-radix spelling ("0x7f.0.0.1", "10.0x0.0.1").
// ValidateEgressAllow rejects all of these outright (see its doc); this is
// what routes an entry to that rejection instead of the hostname grammar.
//
// Deliberately narrow: it does NOT treat a bare string of hex-alphabet
// characters as an IP attempt just because every character happens to be
// in [0-9a-f]. Only an explicit "0x" prefix counts as hex; an unprefixed
// token must be pure decimal digits. Real, unrelated public hostnames
// whose labels spell hex-legal words — "cafe.de", "dead.beef.com",
// "abc.de", "fab.be", "adcb.ae" — are never mistaken for an IP address
// this way (a broader character-class-only pattern would reject all of
// these as false positives).
func looksLikeIPAttempt(entry string) bool {
	if strings.Contains(entry, "/") {
		if _, err := netip.ParsePrefix(entry); err == nil {
			return true
		}
	} else if _, err := netip.ParseAddr(entry); err == nil {
		return true
	}
	return allPartsNumericOrHex(strings.Split(entry, "."))
}

// allPartsNumericOrHex reports whether every dot-separated part is a plain
// decimal number or a "0x"-prefixed hex number — the per-part shapes
// inet_aton-style parsers accept (including the 1-4 part shorthand forms,
// and octal-looking decimal digit runs, which this treats as decimal since
// Go has no octal-vs-decimal ambiguity to resolve here — either shape is
// rejected as non-canonical regardless).
func allPartsNumericOrHex(parts []string) bool {
	if len(parts) == 0 {
		return false
	}
	for _, p := range parts {
		if p == "" || !isNumericOrHexToken(p) {
			return false
		}
	}
	return true
}

func isNumericOrHexToken(s string) bool {
	if rest, ok := strings.CutPrefix(s, "0x"); ok {
		return rest != "" && isAllHexDigits(rest)
	}
	return isAllDigits(s)
}

// IsIPLiteralHost reports whether host is an IP address, or would be read
// as one by a URL parser or inet_aton-style resolver, rather than as a DNS
// name: either net/netip parses it (IPv4, IPv6, IPv6 with a zone), or its
// last label is a number in the WHATWG URL Standard's "ends in a number"
// sense — all decimal digits, or "0x" followed by zero or more hex digits.
// That second test is what catches the short and mixed-radix forms
// netip.ParseAddr does not accept ("127.1", "0x7f000001", "0177.0.0.1",
// "2130706433"). One trailing dot is ignored and case does not matter.
//
// Only the LAST label is examined, so a hostname with digits in an earlier
// label ("api2.example.com", "1.example.com") is not an IP literal.
// Unprefixed hex-alphabet labels are not numbers either: "cafe.de" and
// "dead.beef" are hostnames.
//
// It is for hosts that skip NormalizeEgressAllowEntry — the operator's
// trusted hub host in pkg/runtime. Tenant and egress_allow entries already
// refuse every one of these shapes: looksLikeIPAttempt catches the
// all-numeric forms, and the public-suffix check refuses a hostname whose
// last label is a number, since no public suffix is numeric.
func IsIPLiteralHost(host string) bool {
	if _, err := netip.ParseAddr(host); err == nil {
		return true
	}
	h := strings.TrimSuffix(strings.ToLower(host), ".")
	last := h[strings.LastIndex(h, ".")+1:]
	if last == "" {
		return false
	}
	if rest, ok := strings.CutPrefix(last, "0x"); ok {
		return isAllHexDigits(rest)
	}
	return isAllDigits(last)
}

func isAllDigits(s string) bool {
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func isAllHexDigits(s string) bool {
	for _, r := range s {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return true
}
