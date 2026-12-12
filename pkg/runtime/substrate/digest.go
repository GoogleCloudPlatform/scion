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
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
	"golang.org/x/sync/singleflight"
)

const (
	// DefaultImageDigestCacheTTL is the default in-memory TTL for resolved
	// tag-to-digest mappings when V1SubstrateConfig.ImageDigestCacheTTL is
	// unset.
	DefaultImageDigestCacheTTL = 5 * time.Minute

	defaultDigestResolveTimeout = 15 * time.Second
	maxDigestCacheEntries       = 1024
	maxTokenResponseBytes       = 1 << 20 // 1 MiB
	maxManifestFallbackBytes    = 4 << 20 // 4 MiB
	maxRegistryRedirects        = 3
)

// ociManifestAcceptHeader lists the OCI and Docker v2 manifest / index media
// types accepted during tag-to-digest HEAD/GET resolution.
const ociManifestAcceptHeader = "application/vnd.oci.image.index.v1+json, " +
	"application/vnd.oci.image.manifest.v1+json, " +
	"application/vnd.docker.distribution.manifest.list.v2+json, " +
	"application/vnd.docker.distribution.manifest.v2+json"

var (
	// sha256DigestPattern matches a canonical lowercase OCI sha256 digest.
	sha256DigestPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	// ociRepoSegmentPattern matches one OCI distribution repository path
	// component (OCI Distribution Spec v1.1).
	ociRepoSegmentPattern = regexp.MustCompile(`^[a-z0-9]+(?:(?:[._]|__|[-]+)[a-z0-9]+)*$`)
	// ociTagPattern matches a valid OCI/Docker image tag.
	ociTagPattern = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$`)

	// nonPublicExtraPrefixes blocks non-global IPv4/IPv6 ranges that Go's
	// netip.Addr.IsGlobalUnicast and IsPrivate do not cover on their own:
	// "this network" (0.0.0.0/8), CGNAT (RFC 6598), benchmarking (RFC 2544 /
	// 5180), documentation (RFC 5737 / 3849 / 9637), IETF protocol assignments
	// (RFC 6890), 6to4 and relay anycast (RFC 3056 / 7526), Teredo (RFC 4380),
	// ORCHID (RFC 4843 / 7343), Discard-Only (RFC 6666), NAT64 (RFC 6052 /
	// 8215), IPv4-translated (RFC 2765), deprecated IPv4-compatible IPv6
	// (::/96) and site-local IPv6 (fec0::/10), and Class E reserved (240.0.0.0/4).
	nonPublicExtraPrefixes = []netip.Prefix{
		netip.MustParsePrefix("0.0.0.0/8"),       // "This network" (RFC 1122)
		netip.MustParsePrefix("100.64.0.0/10"),   // Shared Address Space / CGNAT (RFC 6598)
		netip.MustParsePrefix("192.0.0.0/24"),    // IETF Protocol Assignments
		netip.MustParsePrefix("192.0.2.0/24"),    // TEST-NET-1
		netip.MustParsePrefix("192.88.99.0/24"),  // 6to4 Relay Anycast (RFC 7526)
		netip.MustParsePrefix("198.18.0.0/15"),   // Benchmarking (RFC 2544)
		netip.MustParsePrefix("198.51.100.0/24"), // TEST-NET-2
		netip.MustParsePrefix("203.0.113.0/24"),  // TEST-NET-3
		netip.MustParsePrefix("240.0.0.0/4"),     // Reserved for future use
		netip.MustParsePrefix("::/96"),           // Deprecated IPv4-compatible IPv6
		netip.MustParsePrefix("::ffff:0:0:0/96"), // IPv4-translated (RFC 2765)
		netip.MustParsePrefix("64:ff9b::/96"),    // NAT64 well-known prefix (RFC 6052)
		netip.MustParsePrefix("64:ff9b:1::/48"),  // NAT64 local-use prefix (RFC 8215)
		netip.MustParsePrefix("100::/64"),        // Discard-Only (RFC 6666)
		netip.MustParsePrefix("2001::/32"),       // Teredo (RFC 4380)
		netip.MustParsePrefix("2001:2::/48"),     // IPv6 Benchmarking (RFC 5180)
		netip.MustParsePrefix("2001:10::/28"),    // ORCHID (RFC 4843)
		netip.MustParsePrefix("2001:20::/28"),    // ORCHIDv2 (RFC 7343)
		netip.MustParsePrefix("2001:db8::/32"),   // IPv6 documentation (RFC 3849)
		netip.MustParsePrefix("2002::/16"),       // 6to4 (RFC 3056)
		netip.MustParsePrefix("3fff::/20"),       // IPv6 documentation (RFC 9637)
		netip.MustParsePrefix("fec0::/10"),       // Deprecated IPv6 site-local (RFC 3879)
	}
)

// DigestErrorKind classifies why image digest validation or tag-to-digest
// resolution failed. Each value is an ASCII alphanumeric enum suitable for
// runtime.LaunchFailure.Reason.
type DigestErrorKind string

const (
	DigestErrInvalidReference        DigestErrorKind = "InvalidImageReference"
	DigestErrInvalidDigest           DigestErrorKind = "InvalidDigest"
	DigestErrUnpinned                DigestErrorKind = "UnpinnedImage"
	DigestErrBareImage               DigestErrorKind = "BareImageName"
	DigestErrRegistryDisallowed      DigestErrorKind = "RegistryDisallowed"
	DigestErrUnsafeRegistry          DigestErrorKind = "UnsafeRegistry"
	DigestErrNotFound                DigestErrorKind = "TagNotFound"
	DigestErrUnauthorized            DigestErrorKind = "RegistryAuthFailed"
	DigestErrInvalidRegistryResponse DigestErrorKind = "InvalidDigestResponse"
	DigestErrRegistryUnavailable     DigestErrorKind = "RegistryUnavailable"
)

// DigestResolutionError is returned by DigestResolver.Resolve and
// ParseImageReference when an image reference cannot be validated or resolved
// to a pinned sha256 digest.
type DigestResolutionError struct {
	Kind       DigestErrorKind
	Image      string
	StatusCode int
	Err        error
}

func (e *DigestResolutionError) Error() string {
	if e.Err != nil {
		return e.Err.Error()
	}
	return fmt.Sprintf("substrate: digest resolution failed (%s)", e.Kind)
}

func (e *DigestResolutionError) Unwrap() error { return e.Err }

// ParsedImageRef is the parsed representation of a container image reference.
// When Pinned is true, Registry, Repository, and Tag are left unset because
// already-pinned references bypass registry lookup.
type ParsedImageRef struct {
	Raw        string
	Registry   string // lowercase registry authority ("host" or "host:port"); empty for bare or pinned refs
	Repository string // repository path after registry (unset when Pinned or Bare)
	Tag        string // tag ("latest" default when unpinned and untagged; unset when Pinned or Bare)
	Digest     string // "sha256:<64 hex>" when Pinned is true
	Pinned     bool   // true iff Raw carries a valid @sha256:<64 hex> digest
	Bare       bool   // true iff Raw is unpinned and has no explicit registry host
}

// ParseImageReference parses and validates an image reference for Substrate.
//
// Already digest-pinned references (<name>@sha256:<64 lowercase hex>) are
// validated syntactically without requiring a dotted registry host so existing
// pinned references pass through without any registry lookup.
//
// Unpinned references without an explicit registry host (e.g.
// "scion-gemini-cli:latest") are marked Bare=true rather than implicitly
// targeting docker.io, because bare short-form names in Scion are local-only
// until rewritten by image_registry.
func ParseImageReference(raw string) (ParsedImageRef, error) {
	if raw == "" {
		return ParsedImageRef{}, &DigestResolutionError{
			Kind:  DigestErrInvalidReference,
			Image: raw,
			Err:   fmt.Errorf("substrate: image reference must not be empty"),
		}
	}
	if strings.TrimSpace(raw) != raw || hasUnsafeImageRefChars(raw) {
		return ParsedImageRef{}, &DigestResolutionError{
			Kind:  DigestErrInvalidReference,
			Image: raw,
			Err:   fmt.Errorf("substrate: image reference %q contains invalid characters", config.RedactImageRegistry(raw)),
		}
	}

	if namePart, digestPart, hasAt := strings.Cut(raw, "@"); hasAt {
		if namePart == "" || strings.Contains(digestPart, "@") || strings.HasSuffix(namePart, "/") || strings.HasSuffix(namePart, ":") {
			return ParsedImageRef{}, &DigestResolutionError{
				Kind:  DigestErrInvalidDigest,
				Image: raw,
				Err:   fmt.Errorf("substrate: image %q has a malformed digest reference; expected <image>@sha256:<64 lowercase hex chars>", config.RedactImageRegistry(raw)),
			}
		}
		if err := validatePinnedNamePart(namePart); err != nil {
			return ParsedImageRef{}, &DigestResolutionError{
				Kind:  DigestErrInvalidReference,
				Image: raw,
				Err:   fmt.Errorf("substrate: image reference %q %w", config.RedactImageRegistry(raw), err),
			}
		}
		if !sha256DigestPattern.MatchString(digestPart) {
			return ParsedImageRef{}, &DigestResolutionError{
				Kind:  DigestErrInvalidDigest,
				Image: raw,
				Err:   fmt.Errorf("substrate: image %q does not have a valid sha256 digest (@sha256:<64 lowercase hex chars>)", config.RedactImageRegistry(raw)),
			}
		}
		return ParsedImageRef{
			Raw:    raw,
			Digest: digestPart,
			Pinned: true,
		}, nil
	}

	first, rest, hasSlash := strings.Cut(raw, "/")
	if !hasSlash || (!strings.ContainsAny(first, ".:") && !strings.EqualFold(first, "localhost")) {
		return ParsedImageRef{
			Raw:  raw,
			Bare: true,
		}, nil
	}

	regHost, regPort, err := parseRegistryAuthority(first)
	if err != nil {
		return ParsedImageRef{}, &DigestResolutionError{
			Kind:  DigestErrInvalidReference,
			Image: raw,
			Err:   fmt.Errorf("substrate: image reference %q %w", config.RedactImageRegistry(raw), err),
		}
	}
	if regHost == "index.docker.io" || regHost == "registry-1.docker.io" {
		regHost = "docker.io"
	}
	registry := regHost
	if regPort != "" {
		registry = regHost + ":" + regPort
	}

	repo := rest
	tag := "latest"
	if colonIdx := strings.LastIndex(rest, ":"); colonIdx >= 0 {
		possibleTag := rest[colonIdx+1:]
		if !strings.Contains(possibleTag, "/") {
			if possibleTag == "" {
				return ParsedImageRef{}, &DigestResolutionError{
					Kind:  DigestErrInvalidReference,
					Image: raw,
					Err:   fmt.Errorf("substrate: image reference %q has an empty tag", config.RedactImageRegistry(raw)),
				}
			}
			repo = rest[:colonIdx]
			tag = possibleTag
		}
	}

	if !isValidOCIRepository(repo) {
		return ParsedImageRef{}, &DigestResolutionError{
			Kind:  DigestErrInvalidReference,
			Image: raw,
			Err:   fmt.Errorf("substrate: image reference %q has an invalid repository path", config.RedactImageRegistry(raw)),
		}
	}
	if !ociTagPattern.MatchString(tag) {
		return ParsedImageRef{}, &DigestResolutionError{
			Kind:  DigestErrInvalidReference,
			Image: raw,
			Err:   fmt.Errorf("substrate: image reference %q has an invalid tag", config.RedactImageRegistry(raw)),
		}
	}
	if registry == "docker.io" && !strings.Contains(repo, "/") {
		repo = "library/" + repo
	}

	return ParsedImageRef{
		Raw:        raw,
		Registry:   registry,
		Repository: repo,
		Tag:        tag,
	}, nil
}

// IsValidDigestPinnedImage reports whether image is syntactically valid and
// pinned by a canonical sha256 digest (@sha256:<64 lowercase hex chars>).
func IsValidDigestPinnedImage(image string) bool {
	ref, err := ParseImageReference(image)
	return err == nil && ref.Pinned
}

func hasUnsafeImageRefChars(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c <= 0x20 || c >= 0x7f {
			return true
		}
		switch c {
		case '?', '#', '\\', '"', '\'':
			return true
		}
	}
	return false
}

func validatePinnedNamePart(namePart string) error {
	// Strip optional ":tag" from the final path segment (never confusing a
	// registry ":port" in the first segment for a tag).
	pathPart := namePart
	lastSlash := strings.LastIndex(namePart, "/")
	if lastColon := strings.LastIndex(namePart, ":"); lastColon > lastSlash {
		possibleTag := namePart[lastColon+1:]
		if lastSlash < 0 {
			// e.g. "gcr.io:5000" (registry with port and no repository) or
			// "alpine:latest" (bare image with tag). A registry host:port
			// carries a dot/localhost before ':' and numeric port; reject a
			// bare host:port with no repository path.
			hostPart := namePart[:lastColon]
			if strings.Contains(hostPart, ".") || strings.EqualFold(hostPart, "localhost") {
				return fmt.Errorf("is missing a repository path")
			}
		}
		if possibleTag == "" || !ociTagPattern.MatchString(possibleTag) {
			return fmt.Errorf("has an invalid tag")
		}
		pathPart = namePart[:lastColon]
	}

	repoPart := pathPart
	if first, rest, hasSlash := strings.Cut(pathPart, "/"); hasSlash && (strings.ContainsAny(first, ".:") || strings.EqualFold(first, "localhost")) {
		if rest == "" {
			return fmt.Errorf("contains invalid path segments")
		}
		if _, _, err := parseRegistryAuthority(first); err != nil {
			return err
		}
		repoPart = rest
	}
	if !isValidOCIRepository(repoPart) {
		return fmt.Errorf("has an invalid repository path")
	}
	return nil
}

// parseRegistryAuthority validates raw as a syntactically valid OCI registry
// authority ("host", "host:port", "[ipv6]", or "[ipv6]:port") and returns the
// normalized lowercase host (with at most one trailing dot removed and IPv6
// literals bracketed) and port (with default HTTPS port "443" normalized to
// ""). Unlike validatePublicRegistryAuthority, this allows private, loopback,
// and IP literal authorities so already-pinned references to private registries
// remain accepted and unpinned local/private references reach
// validateRegistryTarget cleanly.
func parseRegistryAuthority(raw string) (host, port string, err error) {
	lower := strings.ToLower(raw)
	if lower == "" {
		return "", "", fmt.Errorf("has an invalid registry host")
	}

	if strings.HasPrefix(lower, "[") {
		var addrStr string
		if strings.HasSuffix(lower, "]") {
			addrStr = lower[1 : len(lower)-1]
		} else {
			h, p, splitErr := net.SplitHostPort(lower)
			if splitErr != nil {
				return "", "", fmt.Errorf("has an invalid registry host")
			}
			if !isValidRegistryPort(p) {
				return "", "", fmt.Errorf("has an invalid registry port")
			}
			addrStr = h
			port = p
		}
		addr, parseErr := netip.ParseAddr(addrStr)
		if parseErr != nil || !addr.Is6() || addr.Zone() != "" {
			return "", "", fmt.Errorf("has an invalid registry host")
		}
		if port == "443" {
			port = ""
		}
		return "[" + addr.String() + "]", port, nil
	}

	hostPart := lower
	if strings.Contains(lower, ":") {
		h, p, splitErr := net.SplitHostPort(lower)
		if splitErr != nil {
			return "", "", fmt.Errorf("has an invalid registry host")
		}
		if !isValidRegistryPort(p) {
			return "", "", fmt.Errorf("has an invalid registry port")
		}
		hostPart = h
		port = p
	}

	if hostPart == "" || strings.HasSuffix(hostPart, "..") {
		return "", "", fmt.Errorf("has an invalid registry host")
	}
	if addr, parseErr := netip.ParseAddr(hostPart); parseErr == nil {
		if !addr.Is4() {
			return "", "", fmt.Errorf("has an invalid registry host")
		}
		if port == "443" {
			port = ""
		}
		return addr.String(), port, nil
	}

	trimmedHost := strings.TrimSuffix(hostPart, ".")
	if trimmedHost == "" {
		return "", "", fmt.Errorf("has an invalid registry host")
	}
	if trimmedHost != hostPart {
		if addr, parseErr := netip.ParseAddr(trimmedHost); parseErr == nil && addr.Is4() {
			return "", "", fmt.Errorf("has an invalid registry host")
		}
	}
	if !isValidRegistryHostname(trimmedHost) {
		return "", "", fmt.Errorf("has an invalid registry host")
	}
	if port == "443" {
		port = ""
	}
	return trimmedHost, port, nil
}

func isValidRegistryPort(port string) bool {
	n, err := strconv.ParseUint(port, 10, 16)
	return err == nil && n > 0 && strconv.FormatUint(n, 10) == port
}

func isValidRegistryHostname(host string) bool {
	if host == "" || len(host) > 253 {
		return false
	}
	for _, label := range strings.Split(host, ".") {
		if len(label) == 0 || len(label) > 63 {
			return false
		}
		if label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for i := 0; i < len(label); i++ {
			c := label[i]
			isLower := c >= 'a' && c <= 'z'
			isDigit := c >= '0' && c <= '9'
			if !isLower && !isDigit && c != '-' {
				return false
			}
		}
	}
	return true
}

func isValidOCIRepository(repo string) bool {
	if repo == "" || len(repo) > 255 {
		return false
	}
	for _, seg := range strings.Split(repo, "/") {
		if !ociRepoSegmentPattern.MatchString(seg) {
			return false
		}
	}
	return true
}

// RegistryCredential holds Basic credentials for an OCI registry or its token
// realm.
type RegistryCredential struct {
	Username string
	Password string
	// FromGCPADC marks a credential minted via GCP Application Default
	// Credentials, which must only ever be sent to verified GCP registry hosts.
	FromGCPADC bool
}

// DigestResolverOptions configures NewDigestResolverWithOptions. Production
// callers use NewDigestResolver; tests inject custom HTTP clients, clocks,
// credential lookups, or allowUnsafeHostForTest to target httptest servers.
type DigestResolverOptions struct {
	AllowedRegistries []string
	CacheTTL          time.Duration
	// DisableCache turns off caching even when CacheTTL is 0 (in contrast to
	// CacheTTL == 0 meaning "use DefaultImageDigestCacheTTL" when DisableCache
	// is false).
	DisableCache           bool
	ResolveTimeout         time.Duration
	HTTPClient             *http.Client
	Now                    func() time.Time
	DockerConfigPath       string
	GCPTokenFunc           func(ctx context.Context) (string, error)
	AllowUnsafeHostForTest bool
}

type digestCacheEntry struct {
	digest    string
	expiresAt time.Time
}

// DigestResolver resolves registry-qualified container image tags to immutable
// sha256 digests using the OCI Distribution v2 manifest API, with SSRF
// hardening, optional registry allowlisting, registry credentials (Docker
// config + GCP ADC), singleflight deduplication, and bounded TTL caching.
type DigestResolver struct {
	allowedRegistries      []string
	cacheTTL               time.Duration
	resolveTimeout         time.Duration
	httpClient             *http.Client
	now                    func() time.Time
	dockerConfigPath       string
	gcpTokenFunc           func(ctx context.Context) (string, error)
	allowUnsafeHostForTest bool

	gcpTSMu sync.Mutex
	gcpTS   oauth2.TokenSource

	cacheMu sync.Mutex
	cache   map[string]digestCacheEntry
	sf      singleflight.Group
}

// NewDigestResolver builds a production DigestResolver from sc.
func NewDigestResolver(sc config.V1SubstrateConfig) *DigestResolver {
	ttl := DefaultImageDigestCacheTTL
	disableCache := false
	if trimmed := strings.TrimSpace(sc.ImageDigestCacheTTL); trimmed != "" {
		if d, err := time.ParseDuration(trimmed); err == nil && d >= 0 {
			if d == 0 {
				disableCache = true
				ttl = 0
			} else {
				ttl = d
			}
		}
	}
	return NewDigestResolverWithOptions(DigestResolverOptions{
		AllowedRegistries: sc.ImageDigestAllowedRegistries,
		CacheTTL:          ttl,
		DisableCache:      disableCache,
	})
}

// NewDigestResolverWithOptions constructs a DigestResolver with explicit
// options (primarily for tests and custom wiring).
func NewDigestResolverWithOptions(opts DigestResolverOptions) *DigestResolver {
	normalizedAllow := make([]string, 0, len(opts.AllowedRegistries))
	for _, raw := range opts.AllowedRegistries {
		if norm, err := NormalizeRegistryAllowEntry(raw); err == nil && norm != "" {
			normalizedAllow = append(normalizedAllow, norm)
		}
	}

	ttl := opts.CacheTTL
	if opts.DisableCache {
		ttl = 0
	} else if ttl <= 0 {
		ttl = DefaultImageDigestCacheTTL
	}

	resolveTimeout := opts.ResolveTimeout
	if resolveTimeout <= 0 {
		resolveTimeout = defaultDigestResolveTimeout
	}

	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	client := opts.HTTPClient
	if client == nil {
		client = newSafeRegistryHTTPClient(resolveTimeout)
	}

	return &DigestResolver{
		allowedRegistries:      normalizedAllow,
		cacheTTL:               ttl,
		resolveTimeout:         resolveTimeout,
		httpClient:             client,
		now:                    nowFn,
		dockerConfigPath:       opts.DockerConfigPath,
		gcpTokenFunc:           opts.GCPTokenFunc,
		allowUnsafeHostForTest: opts.AllowUnsafeHostForTest,
		cache:                  make(map[string]digestCacheEntry),
	}
}

// Resolve ensures image is pinned by a valid sha256 digest, resolving
// registry-qualified mutable tags via OCI Distribution v2 when needed.
// Returns the canonical digest-pinned reference and the "sha256:..." digest.
func (r *DigestResolver) Resolve(ctx context.Context, image string) (pinnedImage, digest string, err error) {
	ref, err := ParseImageReference(image)
	if err != nil {
		return "", "", err
	}
	if ref.Pinned {
		return ref.Raw, ref.Digest, nil
	}
	if ref.Bare {
		return "", "", &DigestResolutionError{
			Kind:  DigestErrBareImage,
			Image: image,
			Err:   fmt.Errorf("substrate: bare image %q has no registry host to resolve a digest from", config.RedactImageRegistry(image)),
		}
	}

	if err := r.validateRegistryTarget(ref.Registry, image); err != nil {
		return "", "", err
	}

	cacheKey := ref.Registry + "/" + ref.Repository + ":" + ref.Tag
	if d, ok := r.cacheGet(cacheKey); ok {
		return ref.Registry + "/" + ref.Repository + "@" + d, d, nil
	}

	if err := ctx.Err(); err != nil {
		return "", "", &DigestResolutionError{
			Kind:  DigestErrRegistryUnavailable,
			Image: image,
			Err:   fmt.Errorf("substrate: resolving digest for %q canceled: %w", config.RedactImageRegistry(image), err),
		}
	}

	// Singleflight deduplicates concurrent lookups for the same uncached tag.
	// Detach from the caller's cancellation inside the shared lookup so one
	// caller aborting does not fail sibling waiters; bound with resolveTimeout.
	ch := r.sf.DoChan(cacheKey, func() (any, error) {
		if d, ok := r.cacheGet(cacheKey); ok {
			return d, nil
		}
		lookupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), r.resolveTimeout)
		defer cancel()
		d, resolveErr := r.resolveLive(lookupCtx, ref)
		if resolveErr != nil {
			return "", resolveErr
		}
		r.cacheSet(cacheKey, d)
		return d, nil
	})

	select {
	case <-ctx.Done():
		return "", "", &DigestResolutionError{
			Kind:  DigestErrRegistryUnavailable,
			Image: image,
			Err:   fmt.Errorf("substrate: resolving digest for %q canceled: %w", config.RedactImageRegistry(image), ctx.Err()),
		}
	case res := <-ch:
		if res.Err != nil {
			return "", "", res.Err
		}
		d := res.Val.(string)
		return ref.Registry + "/" + ref.Repository + "@" + d, d, nil
	}
}

func (r *DigestResolver) validateRegistryTarget(registry, rawImage string) error {
	if !r.allowUnsafeHostForTest {
		if err := validatePublicRegistryAuthority(registry); err != nil {
			return &DigestResolutionError{
				Kind:  DigestErrUnsafeRegistry,
				Image: rawImage,
				Err:   fmt.Errorf("substrate: registry host %q is not a valid public registry hostname: %w", registry, err),
			}
		}
	}
	if len(r.allowedRegistries) > 0 && !RegistryAllowCovers(r.allowedRegistries, registry) {
		return &DigestResolutionError{
			Kind:  DigestErrRegistryDisallowed,
			Image: rawImage,
			Err:   fmt.Errorf("substrate: registry %q is not in image_digest_allowed_registries", registry),
		}
	}
	return nil
}

func validatePublicRegistryAuthority(authority string) error {
	norm, err := NormalizeRegistryAllowEntry(authority)
	if err != nil {
		return err
	}
	if norm == "" || strings.HasPrefix(norm, "*.") {
		return fmt.Errorf("registry authority %q must be a concrete public hostname", authority)
	}
	return nil
}

func (r *DigestResolver) cacheGet(key string) (string, bool) {
	if r.cacheTTL <= 0 {
		return "", false
	}
	now := r.now()
	r.cacheMu.Lock()
	defer r.cacheMu.Unlock()
	entry, ok := r.cache[key]
	if !ok {
		return "", false
	}
	if !now.Before(entry.expiresAt) {
		delete(r.cache, key)
		return "", false
	}
	return entry.digest, true
}

func (r *DigestResolver) cacheSet(key, digest string) {
	if r.cacheTTL <= 0 {
		return
	}
	now := r.now()
	r.cacheMu.Lock()
	defer r.cacheMu.Unlock()
	if len(r.cache) >= maxDigestCacheEntries {
		for k, v := range r.cache {
			if !now.Before(v.expiresAt) {
				delete(r.cache, k)
			}
		}
	}
	if len(r.cache) >= maxDigestCacheEntries {
		var oldestKey string
		var oldestExp time.Time
		for k, v := range r.cache {
			if oldestKey == "" || v.expiresAt.Before(oldestExp) {
				oldestKey = k
				oldestExp = v.expiresAt
			}
		}
		if oldestKey != "" {
			delete(r.cache, oldestKey)
		}
	}
	r.cache[key] = digestCacheEntry{
		digest:    digest,
		expiresAt: now.Add(r.cacheTTL),
	}
}

func (r *DigestResolver) resolveLive(ctx context.Context, ref ParsedImageRef) (string, error) {
	apiHost := ref.Registry
	if apiHost == "docker.io" {
		apiHost = "registry-1.docker.io"
	}
	manifestURL := fmt.Sprintf("https://%s/v2/%s/manifests/%s", apiHost, ref.Repository, ref.Tag)

	resp, err := r.doManifestRequest(ctx, http.MethodHead, manifestURL, "")
	if err != nil {
		return "", classifyTransportError(ref.Raw, err)
	}
	authHeader := ""
	if resp.StatusCode == http.StatusUnauthorized {
		wwwAuthValues := resp.Header.Values("Www-Authenticate")
		drainAndClose(resp.Body)

		authHeader, err = r.authenticateChallenge(ctx, ref, wwwAuthValues)
		if err != nil {
			return "", err
		}
		resp, err = r.doManifestRequest(ctx, http.MethodHead, manifestURL, authHeader)
		if err != nil {
			return "", classifyTransportError(ref.Raw, err)
		}
	}

	switch resp.StatusCode {
	case http.StatusOK:
		digest := strings.TrimSpace(resp.Header.Get("Docker-Content-Digest"))
		drainAndClose(resp.Body)
		if sha256DigestPattern.MatchString(digest) {
			return digest, nil
		}
		if digest != "" {
			return "", &DigestResolutionError{
				Kind:       DigestErrInvalidRegistryResponse,
				Image:      ref.Raw,
				StatusCode: resp.StatusCode,
				Err:        fmt.Errorf("substrate: registry returned invalid Docker-Content-Digest %q for %q", digest, config.RedactImageRegistry(ref.Raw)),
			}
		}
		// Some registries omit Docker-Content-Digest on HEAD; fall back to a
		// bounded GET below.
		return r.resolveViaManifestGET(ctx, ref, manifestURL, authHeader)
	case http.StatusMethodNotAllowed:
		drainAndClose(resp.Body)
		return r.resolveViaManifestGET(ctx, ref, manifestURL, authHeader)
	default:
		statusCode := resp.StatusCode
		drainAndClose(resp.Body)
		return "", classifyRegistryHTTPStatus(ref.Raw, statusCode)
	}
}

func (r *DigestResolver) resolveViaManifestGET(ctx context.Context, ref ParsedImageRef, manifestURL, authHeader string) (string, error) {
	resp, err := r.doManifestRequest(ctx, http.MethodGet, manifestURL, authHeader)
	if err != nil {
		return "", classifyTransportError(ref.Raw, err)
	}
	if resp.StatusCode == http.StatusUnauthorized && authHeader == "" {
		wwwAuthValues := resp.Header.Values("Www-Authenticate")
		drainAndClose(resp.Body)

		authHeader, err = r.authenticateChallenge(ctx, ref, wwwAuthValues)
		if err != nil {
			return "", err
		}
		resp, err = r.doManifestRequest(ctx, http.MethodGet, manifestURL, authHeader)
		if err != nil {
			return "", classifyTransportError(ref.Raw, err)
		}
	}
	defer drainAndClose(resp.Body)

	if resp.StatusCode != http.StatusOK {
		return "", classifyRegistryHTTPStatus(ref.Raw, resp.StatusCode)
	}
	if digest := strings.TrimSpace(resp.Header.Get("Docker-Content-Digest")); digest != "" {
		if sha256DigestPattern.MatchString(digest) {
			return digest, nil
		}
		return "", &DigestResolutionError{
			Kind:       DigestErrInvalidRegistryResponse,
			Image:      ref.Raw,
			StatusCode: resp.StatusCode,
			Err:        fmt.Errorf("substrate: registry returned invalid Docker-Content-Digest %q for %q", digest, config.RedactImageRegistry(ref.Raw)),
		}
	}

	if !isAcceptedManifestContentType(resp.Header.Get("Content-Type")) {
		return "", &DigestResolutionError{
			Kind:       DigestErrInvalidRegistryResponse,
			Image:      ref.Raw,
			StatusCode: resp.StatusCode,
			Err:        fmt.Errorf("substrate: registry returned unexpected Content-Type %q without Docker-Content-Digest for %q", resp.Header.Get("Content-Type"), config.RedactImageRegistry(ref.Raw)),
		}
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxManifestFallbackBytes+1))
	if err != nil {
		return "", classifyTransportError(ref.Raw, err)
	}
	if len(body) == 0 || len(body) > maxManifestFallbackBytes {
		return "", &DigestResolutionError{
			Kind:       DigestErrInvalidRegistryResponse,
			Image:      ref.Raw,
			StatusCode: resp.StatusCode,
			Err:        fmt.Errorf("substrate: registry manifest body size %d is out of bounds for %q", len(body), config.RedactImageRegistry(ref.Raw)),
		}
	}
	sum := sha256.Sum256(body)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

func isAcceptedManifestContentType(ct string) bool {
	mediaType, _, _ := strings.Cut(strings.ToLower(strings.TrimSpace(ct)), ";")
	mediaType = strings.TrimSpace(mediaType)
	switch mediaType {
	case "application/vnd.oci.image.index.v1+json",
		"application/vnd.oci.image.manifest.v1+json",
		"application/vnd.docker.distribution.manifest.list.v2+json",
		"application/vnd.docker.distribution.manifest.v2+json":
		return true
	default:
		return false
	}
}

func (r *DigestResolver) doManifestRequest(ctx context.Context, method, manifestURL, authHeader string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, manifestURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", ociManifestAcceptHeader)
	if authHeader != "" {
		req.Header.Set("Authorization", authHeader)
	}
	return r.httpClient.Do(req)
}

func (r *DigestResolver) authenticateChallenge(ctx context.Context, ref ParsedImageRef, wwwAuthValues []string) (string, error) {
	var challenges []authChallenge
	for _, hdr := range wwwAuthValues {
		challenges = append(challenges, parseWWWAuthenticateChallenges(hdr)...)
	}
	if len(challenges) == 0 {
		return "", &DigestResolutionError{
			Kind:       DigestErrUnauthorized,
			Image:      ref.Raw,
			StatusCode: http.StatusUnauthorized,
			Err:        fmt.Errorf("substrate: registry returned 401 without a WWW-Authenticate challenge for %q", config.RedactImageRegistry(ref.Raw)),
		}
	}

	cred, hasCred := r.lookupCredential(ctx, ref.Registry)

	// Prefer Bearer token exchange whenever a usable Bearer challenge is
	// advertised, even if Basic appears earlier in the WWW-Authenticate header
	// list: OCI registries often advertise Basic alongside Bearer while
	// requiring scoped Bearer JWTs on /v2/<repo>/manifests/<tag>.
	for _, ch := range challenges {
		if ch.scheme != "bearer" {
			continue
		}
		realm := ch.params["realm"]
		if realm == "" {
			continue
		}
		token, err := r.exchangeBearerToken(ctx, ref, realm, ch.params, cred, hasCred)
		if err != nil {
			return "", err
		}
		return "Bearer " + token, nil
	}
	for _, ch := range challenges {
		if ch.scheme == "basic" && hasCred {
			encoded := base64.StdEncoding.EncodeToString([]byte(cred.Username + ":" + cred.Password))
			return "Basic " + encoded, nil
		}
	}

	return "", &DigestResolutionError{
		Kind:       DigestErrUnauthorized,
		Image:      ref.Raw,
		StatusCode: http.StatusUnauthorized,
		Err:        fmt.Errorf("substrate: registry authentication required for %q", config.RedactImageRegistry(ref.Raw)),
	}
}

func (r *DigestResolver) exchangeBearerToken(ctx context.Context, ref ParsedImageRef, realm string, params map[string]string, cred RegistryCredential, hasCred bool) (string, error) {
	parsedRealm, err := url.Parse(realm)
	if err != nil || !strings.EqualFold(parsedRealm.Scheme, "https") || parsedRealm.Host == "" || parsedRealm.User != nil {
		return "", &DigestResolutionError{
			Kind:  DigestErrUnsafeRegistry,
			Image: ref.Raw,
			Err:   fmt.Errorf("substrate: registry token realm %q is not a valid https URL without userinfo", config.RedactImageRegistry(realm)),
		}
	}
	realmAuthority := strings.ToLower(parsedRealm.Host)
	if !r.allowUnsafeHostForTest {
		if err := validatePublicRegistryAuthority(realmAuthority); err != nil {
			return "", &DigestResolutionError{
				Kind:  DigestErrUnsafeRegistry,
				Image: ref.Raw,
				Err:   fmt.Errorf("substrate: registry token realm host %q is not a valid public hostname: %w", realmAuthority, err),
			}
		}
	}

	q := parsedRealm.Query()
	for _, k := range []string{"service", "scope"} {
		if v := params[k]; v != "" {
			q.Set(k, v)
		}
	}
	parsedRealm.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, parsedRealm.String(), nil)
	if err != nil {
		return "", classifyTransportError(ref.Raw, err)
	}
	if hasCred && r.canSendCredentialToRealm(ref.Registry, realmAuthority, cred) {
		encoded := base64.StdEncoding.EncodeToString([]byte(cred.Username + ":" + cred.Password))
		req.Header.Set("Authorization", "Basic "+encoded)
	}

	resp, err := r.httpClient.Do(req)
	if err != nil {
		return "", classifyTransportError(ref.Raw, err)
	}
	defer drainAndClose(resp.Body)

	if resp.StatusCode != http.StatusOK {
		return "", classifyRegistryHTTPStatus(ref.Raw, resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxTokenResponseBytes))
	if err != nil {
		return "", classifyTransportError(ref.Raw, err)
	}
	var tokenResp struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(body, &tokenResp); err != nil {
		return "", &DigestResolutionError{
			Kind:       DigestErrInvalidRegistryResponse,
			Image:      ref.Raw,
			StatusCode: resp.StatusCode,
			Err:        fmt.Errorf("substrate: registry token endpoint returned malformed JSON for %q", config.RedactImageRegistry(ref.Raw)),
		}
	}
	tok := tokenResp.Token
	if tok == "" {
		tok = tokenResp.AccessToken
	}
	if tok == "" {
		return "", &DigestResolutionError{
			Kind:       DigestErrUnauthorized,
			Image:      ref.Raw,
			StatusCode: http.StatusUnauthorized,
			Err:        fmt.Errorf("substrate: registry token endpoint returned an empty token for %q", config.RedactImageRegistry(ref.Raw)),
		}
	}
	return tok, nil
}

func (r *DigestResolver) canSendCredentialToRealm(registry, realmAuthority string, cred RegistryCredential) bool {
	regHost, regPort := normalizedAuthorityHostPort(registry)
	realmHost, realmPort := normalizedAuthorityHostPort(realmAuthority)
	if cred.FromGCPADC {
		if r.allowUnsafeHostForTest && regHost == realmHost && regPort == realmPort {
			return true
		}
		return isGCPRegistryHost(regHost) && regPort == "" && isGCPRegistryHost(realmHost) && realmPort == ""
	}
	if regHost == realmHost && regPort == realmPort {
		return true
	}
	if (regHost == "docker.io" || regHost == "registry-1.docker.io") && regPort == "" && realmHost == "auth.docker.io" && realmPort == "" {
		return true
	}
	if isGCPRegistryHost(regHost) && regPort == "" && isGCPRegistryHost(realmHost) && realmPort == "" {
		return true
	}
	return false
}

func (r *DigestResolver) lookupCredential(ctx context.Context, registry string) (RegistryCredential, bool) {
	if u, p, ok := r.lookupDockerConfigCredential(registry); ok {
		return RegistryCredential{Username: u, Password: p}, true
	}
	regHost, regPort := splitRegistryHostPort(strings.ToLower(registry))
	if (isGCPRegistryHost(regHost) && regPort == "") || (r.allowUnsafeHostForTest && r.gcpTokenFunc != nil) {
		if tok, err := r.gcpAccessToken(ctx); err == nil && tok != "" {
			return RegistryCredential{
				Username:   "oauth2accesstoken",
				Password:   tok,
				FromGCPADC: true,
			}, true
		}
	}
	return RegistryCredential{}, false
}

func (r *DigestResolver) gcpAccessToken(ctx context.Context) (string, error) {
	if r.gcpTokenFunc != nil {
		return r.gcpTokenFunc(ctx)
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}

	r.gcpTSMu.Lock()
	ts := r.gcpTS
	r.gcpTSMu.Unlock()

	if ts != nil {
		tok, err := ts.Token()
		if err == nil && tok != nil && tok.AccessToken != "" {
			return tok.AccessToken, nil
		}
	}

	// Prefer read-only storage scope (supported by both GCR and Artifact
	// Registry and included in default GKE node scopes); fall back to
	// cloud-platform for ADC/WIF sources restricted to cloud-platform.
	// google.DefaultTokenSource retains the passed context for all future
	// token refreshes inside the cached oauth2.TokenSource, so passing a
	// per-request ctx would break refreshes once that request finishes.
	// Bind an explicit HTTPClient timeout so a wedged token endpoint cannot
	// block a singleflight slot indefinitely.
	tokenClientCtx := context.WithValue(context.Background(), oauth2.HTTPClient, &http.Client{
		Timeout: 10 * time.Second,
	})
	for _, scope := range []string{
		"https://www.googleapis.com/auth/devstorage.read_only",
		"https://www.googleapis.com/auth/cloud-platform",
	} {
		candidate, err := google.DefaultTokenSource(tokenClientCtx, scope)
		if err != nil {
			continue
		}
		tok, err := candidate.Token()
		if err != nil || tok == nil || tok.AccessToken == "" {
			continue
		}
		r.gcpTSMu.Lock()
		r.gcpTS = candidate
		r.gcpTSMu.Unlock()
		return tok.AccessToken, nil
	}
	return "", errors.New("no GCP Application Default Credentials available")
}

func (r *DigestResolver) lookupDockerConfigCredential(registry string) (username, password string, ok bool) {
	cfgPath := r.dockerConfigPath
	if cfgPath == "" {
		if dir := strings.TrimSpace(os.Getenv("DOCKER_CONFIG")); dir != "" {
			cfgPath = filepath.Join(dir, "config.json")
		} else if home, err := os.UserHomeDir(); err == nil && home != "" {
			cfgPath = filepath.Join(home, ".docker", "config.json")
		}
	}
	if cfgPath == "" {
		return "", "", false
	}
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		return "", "", false
	}
	var doc struct {
		Auths map[string]struct {
			Auth     string `json:"auth"`
			Username string `json:"username"`
			Password string `json:"password"`
		} `json:"auths"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil || len(doc.Auths) == 0 {
		return "", "", false
	}

	want := normalizeDockerAuthKey(registry)
	for key, entry := range doc.Auths {
		if normalizeDockerAuthKey(key) != want {
			continue
		}
		if entry.Username != "" || entry.Password != "" {
			return entry.Username, entry.Password, true
		}
		if entry.Auth != "" {
			decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(entry.Auth))
			if err != nil {
				continue
			}
			if u, p, found := strings.Cut(string(decoded), ":"); found {
				return u, p, true
			}
		}
	}
	return "", "", false
}

func normalizeDockerAuthKey(key string) string {
	k := strings.TrimSpace(strings.ToLower(key))
	k = strings.TrimPrefix(k, "https://")
	k = strings.TrimPrefix(k, "http://")
	if host, _, hasSlash := strings.Cut(k, "/"); hasSlash {
		k = host
	}
	host, port := splitRegistryHostPort(k)
	host = strings.TrimSuffix(host, ".")
	if host == "index.docker.io" || host == "registry-1.docker.io" {
		host = "docker.io"
	}
	if port != "" {
		return host + ":" + port
	}
	return host
}

// isGCPRegistryHost reports whether host (lowercase, port stripped) is a
// Google Container Registry or Artifact Registry Docker hostname.
func isGCPRegistryHost(host string) bool {
	if host == "gcr.io" {
		return true
	}
	if label, ok := strings.CutSuffix(host, ".gcr.io"); ok && label != "" && !strings.Contains(label, ".") {
		return true
	}
	if prefix, ok := strings.CutSuffix(host, "-docker.pkg.dev"); ok && prefix != "" && !strings.Contains(prefix, ".") {
		return true
	}
	return false
}

type authChallenge struct {
	scheme string
	params map[string]string
}

// parseWWWAuthenticateChallenges parses an RFC 7235 WWW-Authenticate header
// into one or more challenges with lowercased scheme and parameter names,
// handling quoted parameter values containing commas or spaces.
func parseWWWAuthenticateChallenges(header string) []authChallenge {
	var out []authChallenge
	s := strings.TrimSpace(header)
	for len(s) > 0 {
		// Read scheme token.
		i := 0
		for i < len(s) && s[i] != ' ' && s[i] != '\t' && s[i] != ',' {
			i++
		}
		scheme := strings.ToLower(s[:i])
		s = strings.TrimLeft(s[i:], " \t")
		if scheme == "" {
			if len(s) > 0 && s[0] == ',' {
				s = strings.TrimLeft(s[1:], " \t")
			}
			continue
		}
		params := make(map[string]string)
		for len(s) > 0 {
			// Check whether the next token is a new challenge scheme rather
			// than a key=value parameter.
			eqIdx := indexUnquoted(s, '=')
			spIdx := indexUnquotedSpace(s)
			if eqIdx < 0 || (spIdx >= 0 && spIdx < eqIdx) {
				break
			}
			key := strings.ToLower(strings.TrimSpace(s[:eqIdx]))
			s = strings.TrimLeft(s[eqIdx+1:], " \t")
			var val string
			if len(s) > 0 && s[0] == '"' {
				s = s[1:]
				var b strings.Builder
				for len(s) > 0 {
					if s[0] == '\\' && len(s) > 1 {
						b.WriteByte(s[1])
						s = s[2:]
						continue
					}
					if s[0] == '"' {
						s = s[1:]
						break
					}
					b.WriteByte(s[0])
					s = s[1:]
				}
				val = b.String()
			} else {
				end := 0
				for end < len(s) && s[end] != ',' && s[end] != ' ' && s[end] != '\t' {
					end++
				}
				val = s[:end]
				s = s[end:]
			}
			if key != "" {
				params[key] = val
			}
			s = strings.TrimLeft(s, " \t")
			for len(s) > 0 && s[0] == ',' {
				s = strings.TrimLeft(s[1:], " \t")
			}
		}
		out = append(out, authChallenge{scheme: scheme, params: params})
	}
	return out
}

func indexUnquoted(s string, target byte) int {
	inQuotes := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '\\' && inQuotes && i+1 < len(s) {
			i++
			continue
		}
		if c == '"' {
			inQuotes = !inQuotes
			continue
		}
		if !inQuotes && c == target {
			return i
		}
	}
	return -1
}

func indexUnquotedSpace(s string) int {
	inQuotes := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '\\' && inQuotes && i+1 < len(s) {
			i++
			continue
		}
		if c == '"' {
			inQuotes = !inQuotes
			continue
		}
		if !inQuotes && (c == ' ' || c == '\t') {
			return i
		}
	}
	return -1
}

func classifyRegistryHTTPStatus(rawImage string, statusCode int) error {
	redacted := config.RedactImageRegistry(rawImage)
	switch statusCode {
	case http.StatusNotFound:
		return &DigestResolutionError{
			Kind:       DigestErrNotFound,
			Image:      rawImage,
			StatusCode: statusCode,
			Err:        fmt.Errorf("substrate: image or tag %q was not found in registry (HTTP 404)", redacted),
		}
	case http.StatusUnauthorized, http.StatusForbidden:
		return &DigestResolutionError{
			Kind:       DigestErrUnauthorized,
			Image:      rawImage,
			StatusCode: statusCode,
			Err:        fmt.Errorf("substrate: registry refused authentication for %q (HTTP %d)", redacted, statusCode),
		}
	default:
		return &DigestResolutionError{
			Kind:       DigestErrRegistryUnavailable,
			Image:      rawImage,
			StatusCode: statusCode,
			Err:        fmt.Errorf("substrate: registry returned HTTP %d while resolving digest for %q", statusCode, redacted),
		}
	}
}

var (
	errBlockedPrivateIP       = errors.New("resolved to a non-public IP address")
	errUnsafeRegistryRedirect = errors.New("redirected to an unsafe URL")
)

func drainAndClose(body io.ReadCloser) {
	if body == nil {
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(body, 4096))
	_ = body.Close()
}

func classifyTransportError(rawImage string, err error) error {
	redacted := config.RedactImageRegistry(rawImage)
	if errors.Is(err, errBlockedPrivateIP) || errors.Is(err, errUnsafeRegistryRedirect) {
		return &DigestResolutionError{
			Kind:  DigestErrUnsafeRegistry,
			Image: rawImage,
			Err:   fmt.Errorf("substrate: registry host for %q %w", redacted, err),
		}
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) && dnsErr.IsNotFound {
		return &DigestResolutionError{
			Kind:  DigestErrNotFound,
			Image: rawImage,
			Err:   fmt.Errorf("substrate: registry host for %q could not be resolved in DNS: %w", redacted, err),
		}
	}
	return &DigestResolutionError{
		Kind:  DigestErrRegistryUnavailable,
		Image: rawImage,
		Err:   fmt.Errorf("substrate: failed to contact registry for %q: %w", redacted, err),
	}
}

// newSafeRegistryHTTPClient constructs an HTTP client hardened against SSRF:
// TLS 1.2+, HTTPS-only validated redirects (stripping Authorization across
// hosts), and a custom DialContext that resolves DNS and connects directly to
// a verified public global unicast IP (blocking loopback, RFC1918, link-local
// metadata 169.254.169.254, CGNAT, and DNS rebinding).
func newSafeRegistryHTTPClient(timeout time.Duration) *http.Client {
	dialer := &net.Dialer{
		Timeout:   timeout,
		KeepAlive: 30 * time.Second,
	}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			return safePublicDialContext(ctx, dialer, net.DefaultResolver, network, addr)
		},
		TLSClientConfig: &tls.Config{
			MinVersion: tls.VersionTLS12,
		},
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          16,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
	return &http.Client{
		Timeout:   timeout,
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return checkRegistryRedirect(req, via, false)
		},
	}
}

func checkRegistryRedirect(req *http.Request, via []*http.Request, skipPublicHostCheck bool) error {
	if len(via) >= maxRegistryRedirects {
		return fmt.Errorf("stopped after %d redirects", maxRegistryRedirects)
	}
	if !strings.EqualFold(req.URL.Scheme, "https") || req.URL.User != nil {
		return fmt.Errorf("%w: non-https or userinfo URL", errUnsafeRegistryRedirect)
	}
	if !skipPublicHostCheck {
		if err := validatePublicRegistryAuthority(strings.ToLower(req.URL.Host)); err != nil {
			return fmt.Errorf("%w: %w", errUnsafeRegistryRedirect, err)
		}
	}
	// Go's net/http copies Authorization from via[0] on every redirect hop
	// when subdomain/port rules match. Preserve Authorization ONLY if every
	// hop in the chain (via[0..n] and req) has the exact same normalized
	// (host, port) as via[0].
	if len(via) > 0 {
		origHost, origPort := normalizedAuthorityHostPort(via[0].URL.Host)
		sameOrigin := true
		for _, prev := range via[1:] {
			h, p := normalizedAuthorityHostPort(prev.URL.Host)
			if h != origHost || p != origPort {
				sameOrigin = false
				break
			}
		}
		reqHost, reqPort := normalizedAuthorityHostPort(req.URL.Host)
		if !sameOrigin || reqHost != origHost || reqPort != origPort {
			req.Header.Del("Authorization")
		}
	}
	return nil
}

func normalizedAuthorityHostPort(authority string) (host, port string) {
	host, port = splitRegistryHostPort(strings.ToLower(strings.TrimSpace(authority)))
	host = strings.TrimSuffix(host, ".")
	if port == "443" {
		port = ""
	}
	return host, port
}

type ipResolver interface {
	LookupIPAddr(ctx context.Context, host string) ([]net.IPAddr, error)
}

func safePublicDialContext(ctx context.Context, dialer *net.Dialer, resolver ipResolver, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	if ip, parseErr := netip.ParseAddr(host); parseErr == nil {
		if !isPublicGlobalIP(ip) {
			return nil, fmt.Errorf("%w: %s", errBlockedPrivateIP, ip)
		}
		return dialer.DialContext(ctx, network, net.JoinHostPort(ip.Unmap().String(), port))
	}

	ips, err := resolver.LookupIPAddr(ctx, host)
	if err != nil {
		return nil, err
	}
	if len(ips) == 0 {
		return nil, &net.DNSError{Err: "no addresses found", Name: host, IsNotFound: true}
	}

	var allowed []netip.Addr
	for _, ipAddr := range ips {
		parsed, ok := netip.AddrFromSlice(ipAddr.IP)
		if !ok {
			continue
		}
		parsed = parsed.Unmap()
		if !isPublicGlobalIP(parsed) {
			// Fail closed if ANY resolved record points at a private, loopback,
			// link-local, or reserved IP (blocks mixed-record DNS rebinding).
			return nil, fmt.Errorf("%w: %s", errBlockedPrivateIP, parsed)
		}
		allowed = append(allowed, parsed)
	}
	if len(allowed) == 0 {
		return nil, fmt.Errorf("%w", errBlockedPrivateIP)
	}

	var lastErr error
	for i, ip := range allowed {
		attemptCtx := ctx
		var cancel context.CancelFunc
		if remainingIPs := len(allowed) - i; remainingIPs > 1 {
			perAttempt := 5 * time.Second
			if deadline, ok := ctx.Deadline(); ok {
				if share := time.Until(deadline) / time.Duration(remainingIPs); share > 0 && share < perAttempt {
					perAttempt = share
				}
			}
			attemptCtx, cancel = context.WithTimeout(ctx, perAttempt)
		}
		conn, dialErr := dialer.DialContext(attemptCtx, network, net.JoinHostPort(ip.String(), port))
		if cancel != nil {
			cancel()
		}
		if dialErr == nil {
			return conn, nil
		}
		lastErr = dialErr
	}
	return nil, lastErr
}

// isPublicGlobalIP reports whether addr is a globally routable public IP
// address, rejecting loopback, link-local (including 169.254.169.254),
// RFC1918/ULA private space, CGNAT (100.64.0.0/10), multicast, unspecified,
// and reserved/documentation ranges.
func isPublicGlobalIP(addr netip.Addr) bool {
	if !addr.IsValid() || addr.Zone() != "" {
		return false
	}
	addr = addr.Unmap()
	if !addr.IsGlobalUnicast() || addr.IsPrivate() || addr.IsLoopback() ||
		addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() ||
		addr.IsMulticast() || addr.IsUnspecified() || addr.IsInterfaceLocalMulticast() {
		return false
	}
	for _, prefix := range nonPublicExtraPrefixes {
		if prefix.Contains(addr) {
			return false
		}
	}
	return true
}
