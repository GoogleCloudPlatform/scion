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
	"slices"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
)

func TestValidateEgressAllow_AcceptsPublicHostnames(t *testing.T) {
	cases := [][]string{
		nil,
		{},
		{""},
		{"api.example.com"},
		{"*.example.com"},
		{"registry.npmjs.org", "pypi.org", "*.pypi.org"},
		{"  api.example.com  "}, // surrounding whitespace trimmed
	}
	for _, entries := range cases {
		if err := ValidateEgressAllow(entries); err != nil {
			t.Errorf("ValidateEgressAllow(%v) = %v, want nil", entries, err)
		}
	}
}

func TestValidateEgressAllow_RejectsCatchAlls(t *testing.T) {
	cases := []string{
		"all", "ALL", "All",
		"*",
		"0.0.0.0/0",
		"::/0",
		"**",
		"*.*",
	}
	for _, entry := range cases {
		err := ValidateEgressAllow([]string{entry})
		if err == nil {
			t.Errorf("ValidateEgressAllow([%q]) = nil, want a catch-all rejection", entry)
			continue
		}
		if !strings.Contains(err.Error(), entry) {
			t.Errorf("ValidateEgressAllow([%q]) error = %v, want it to name the offending entry", entry, err)
		}
	}
}

// TestValidateEgressAllow_RejectsAllIPAndCIDR confirms ValidateEgressAllow
// rejects every IP address and CIDR, canonical or not, public or private,
// with no exceptions — Substrate's own HostnameRule.patterns (which is where
// every egress_allow entry that passes validation ends up) explicitly
// rejects IP addresses, so an entry that validated as an "allowed IP" could
// never actually be sent in the first place. CIDRRule support is future
// work.
func TestValidateEgressAllow_RejectsAllIPAndCIDR(t *testing.T) {
	cases := []string{
		// Accepted by an earlier, overlap-based version of this validator
		// that only rejected a CIDR/IP overlapping a private/in-cluster
		// range — this validator rejects them regardless, since there is no
		// "allowed IP" category at all.
		"35.190.0.0/16",
		"8.8.8.8",
		"2001:db8::/32",
		"2001:4860:4860::8888",
		"1.1.1.0/24",
		// Rejected under that earlier, overlap-based version for
		// overlapping a private/in-cluster range — rejected here too, for
		// the blanket reason.
		"10.0.0.0/8",
		"10.1.2.0/24",
		"172.16.0.0/12",
		"192.168.0.0/16",
		"192.168.1.1",
		"100.64.0.0/10",
		"169.254.0.0/16",
		"127.0.0.1",
		"127.0.0.0/8",
		"fc00::/7",
		"fe80::/10",
		"::1",
		"::1/128",
		"8.0.0.0/6",
		"0.0.0.0/8",
		"::",
		"240.0.0.0/4",
		"2002::/16",
		"64:ff9b::/96",
		// Canonical per net/netip but still an IP address, including
		// IPv4-embedding IPv6 transition ranges.
		"::127.0.0.1",
		"::7f00:1",
		"64:ff9b:1::1",
		"64:ff9b:1::/48",
		"2001::1",
		"2001::/32",
		// IPv4-mapped IPv6, superset/subset forms — still IP-shaped and
		// still rejected, independent of any overlap between them.
		"10.0.0.0/7",
		"1.0.0.0/1",
		"::ffff:10.0.0.1",
		"::ffff:10.0.0.0/104",
		// inet_aton short, hex, octal and single-integer spellings that
		// net/netip does not parse but resolvers and URL parsers read as
		// IPv4. (A hostname whose LAST label is a number — "foo.123" — is
		// refused too, by the public-suffix rule; see KnownBypasses.)
		"127.1",
		"10.1",
		"0x7f000001",
		"0X7F000001",
		"0x7f.0.0.1",
		"0177.0.0.1",
		"017700000001",
		"2130706433",
		"127.1.",
	}
	for _, entry := range cases {
		err := ValidateEgressAllow([]string{entry})
		if err == nil {
			t.Errorf("ValidateEgressAllow([%q]) = nil, want an IP/CIDR rejection", entry)
			continue
		}
		if !strings.Contains(err.Error(), "IP/CIDR egress rules not currently supported") {
			t.Errorf("ValidateEgressAllow([%q]) error = %v, want it to contain the exact IP/CIDR message", entry, err)
		}
	}
}

// TestNormalizeEgressAllowEntry_ZonedIPv6Refused covers the zoned IPv6
// forms on the tenant path (NormalizeEgressAllowEntry is what
// addTenantHost in pkg/runtime calls): bracketed with a percent-encoded
// zone, and bare with a raw zone. Both are refused, by the
// unsupported-character check ahead of the IP test.
func TestNormalizeEgressAllowEntry_ZonedIPv6Refused(t *testing.T) {
	for _, entry := range []string{"[fe80::1%25eth0]", "fe80::1%eth0"} {
		got, err := NormalizeEgressAllowEntry(entry)
		if err == nil {
			t.Errorf("NormalizeEgressAllowEntry(%q) = %q, nil; want a refusal", entry, got)
			continue
		}
		if got != "" {
			t.Errorf("NormalizeEgressAllowEntry(%q) returned %q alongside its error, want \"\"", entry, got)
		}
	}
}

// TestIsIPLiteralHost pins the IP-literal predicate the trusted hub host
// check in pkg/runtime uses. The false rows are the positive control —
// hostnames with digits in a non-final label, or hex-alphabet labels
// without a "0x" prefix, are hostnames, because only the last label is
// examined.
func TestIsIPLiteralHost(t *testing.T) {
	for _, host := range []string{
		"127.0.0.1", "::1", "fe80::1%eth0",
		"127.1", "10.1", "0x7f000001", "0X7F000001", "0x7f.0.0.1",
		"0177.0.0.1", "017700000001", "2130706433", "127.1.",
		"foo.123", "foo.0x7f", "foo.0x",
	} {
		if !IsIPLiteralHost(host) {
			t.Errorf("IsIPLiteralHost(%q) = false, want true", host)
		}
	}
	for _, host := range []string{
		"", ".", "example.com", "example.com.", "api2.example.com",
		"1.example.com", "10.0.0.1.example.com", "cafe.de", "dead.beef",
		"hub.scion-system.svc.cluster.local", "0x7f.example.com",
	} {
		if IsIPLiteralHost(host) {
			t.Errorf("IsIPLiteralHost(%q) = true, want false", host)
		}
	}
}

// TestValidateEgressAllow_IPRejectionNamesTheExactMessage double-checks that
// these three entries, which are public IPs (see
// TestValidateEgressAllow_NoFalsePositives, which does not include them),
// are rejected with this exact message.
func TestValidateEgressAllow_IPRejectionNamesTheExactMessage(t *testing.T) {
	const wantMsg = "IP/CIDR egress rules not currently supported"
	for _, entry := range []string{"8.8.8.8", "2001:4860:4860::8888", "1.1.1.0/24"} {
		err := ValidateEgressAllow([]string{entry})
		if err == nil {
			t.Fatalf("ValidateEgressAllow([%q]) = nil, want a rejection", entry)
		}
		if !strings.Contains(err.Error(), wantMsg) {
			t.Errorf("ValidateEgressAllow([%q]) error = %v, want it to contain %q", entry, err, wantMsg)
		}
	}
}

func TestValidateEgressAllow_RejectsInClusterHostSuffixes(t *testing.T) {
	cases := []string{
		"atenet-router.ate-system.svc",
		"api.ate-system.svc.cluster.local",
		"foo.cluster.local",
		"metadata.internal",
		"ATENET-ROUTER.ATE-SYSTEM.SVC", // case-insensitive
	}
	for _, entry := range cases {
		err := ValidateEgressAllow([]string{entry})
		if err == nil {
			t.Errorf("ValidateEgressAllow([%q]) = nil, want an in-cluster-suffix rejection", entry)
			continue
		}
		if !strings.Contains(err.Error(), entry) {
			t.Errorf("ValidateEgressAllow([%q]) error = %v, want it to name the offending entry", entry, err)
		}
	}
}

func TestValidateEgressAllow_NamesTheOffendingEntryAmongValidOnes(t *testing.T) {
	entries := []string{"api.example.com", "registry.npmjs.org", "foo.pod", "pypi.org"}
	err := ValidateEgressAllow(entries)
	if err == nil {
		t.Fatal("ValidateEgressAllow() = nil, want an error for the embedded non-public-suffix entry")
	}
	if !strings.Contains(err.Error(), "foo.pod") {
		t.Errorf("error = %v, want it to name foo.pod specifically, not the whole list", err)
	}
}

func TestV1SubstrateConfig_Validate(t *testing.T) {
	var nilCfg *config.V1SubstrateConfig
	if err := Validate(nilCfg); err != nil {
		t.Errorf("Validate((*V1SubstrateConfig)(nil)) = %v, want nil", err)
	}

	ok := &config.V1SubstrateConfig{EgressAllow: []string{"api.example.com"}}
	if err := Validate(ok); err != nil {
		t.Errorf("Validate() with a clean egress_allow = %v, want nil", err)
	}

	bad := &config.V1SubstrateConfig{EgressAllow: []string{"all"}}
	err := Validate(bad)
	if err == nil {
		t.Fatal("Validate() with egress_allow: [all] = nil, want an error")
	}
	if !strings.Contains(err.Error(), "egress_allow") {
		t.Errorf("error = %v, want it to name the egress_allow field", err)
	}
}

// TestValidateEgressTrustBundle covers ValidateEgressTrustBundle's three
// required cases directly: empty OK, the one supported name OK, anything
// else rejected naming the supported value.
func TestValidateEgressTrustBundle(t *testing.T) {
	if err := ValidateEgressTrustBundle(""); err != nil {
		t.Errorf("ValidateEgressTrustBundle(\"\") = %v, want nil (off)", err)
	}
	if err := ValidateEgressTrustBundle("egress-mitm.ate.dev"); err != nil {
		t.Errorf("ValidateEgressTrustBundle(%q) = %v, want nil", "egress-mitm.ate.dev", err)
	}

	err := ValidateEgressTrustBundle("my-own-bundle")
	if err == nil {
		t.Fatal("ValidateEgressTrustBundle(\"my-own-bundle\") = nil, want an error")
	}
	if !strings.Contains(err.Error(), "my-own-bundle") {
		t.Errorf("error = %v, want it to name the offending value", err)
	}
	if !strings.Contains(err.Error(), "egress-mitm.ate.dev") {
		t.Errorf("error = %v, want it to name the supported value", err)
	}
}

// TestV1SubstrateConfig_Validate_EgressTrustBundle exercises the field
// through Validate (not just the standalone validator function), the same
// way TestV1SubstrateConfig_Validate does for egress_allow above.
func TestV1SubstrateConfig_Validate_EgressTrustBundle(t *testing.T) {
	empty := &config.V1SubstrateConfig{}
	if err := Validate(empty); err != nil {
		t.Errorf("Validate() with EgressTrustBundle unset = %v, want nil", err)
	}

	ok := &config.V1SubstrateConfig{EgressTrustBundle: "egress-mitm.ate.dev"}
	if err := Validate(ok); err != nil {
		t.Errorf("Validate() with EgressTrustBundle = %q, want nil, got %v", ok.EgressTrustBundle, err)
	}

	bad := &config.V1SubstrateConfig{EgressTrustBundle: "not-the-real-bundle"}
	err := Validate(bad)
	if err == nil {
		t.Fatal("Validate() with an unsupported EgressTrustBundle = nil, want an error")
	}
	if !strings.Contains(err.Error(), "egress_trust_bundle") {
		t.Errorf("error = %v, want it to name the egress_trust_bundle field", err)
	}
	if !strings.Contains(err.Error(), "egress-mitm.ate.dev") {
		t.Errorf("error = %v, want it to name the one supported value", err)
	}
}

func TestValidateStateNamespace(t *testing.T) {
	valid := []string{"", "a", "default", "scion-broker", "scion-broker-state", strings.Repeat("a", 63)}
	for _, ns := range valid {
		if err := ValidateStateNamespace(ns); err != nil {
			t.Errorf("ValidateStateNamespace(%q) = %v, want nil", ns, err)
		}
		if err := Validate(&config.V1SubstrateConfig{StateNamespace: ns}); err != nil {
			t.Errorf("Validate(StateNamespace=%q) = %v, want nil", ns, err)
		}
	}

	invalid := []string{
		"UPPER",
		"has_underscore",
		"has.dot",
		"-leading-dash",
		"trailing-dash-",
		"with space",
		"../escape",
		"ns/sub",
		strings.Repeat("a", 64),
	}
	for _, ns := range invalid {
		if err := ValidateStateNamespace(ns); err == nil {
			t.Errorf("ValidateStateNamespace(%q) = nil, want error", ns)
		}
		err := Validate(&config.V1SubstrateConfig{StateNamespace: ns})
		if err == nil {
			t.Errorf("Validate(StateNamespace=%q) = nil, want error", ns)
			continue
		}
		if !strings.Contains(err.Error(), "state_namespace") {
			t.Errorf("Validate(StateNamespace=%q) error = %v, want it to name state_namespace", ns, err)
		}
	}
}

// TestValidateEgressAllow_RejectsBypasses covers a set of bypasses a naive
// validator could miss: each of these must be rejected, never nil, from
// ValidateEgressAllow.
func TestValidateEgressAllow_RejectsBypasses(t *testing.T) {
	cases := []struct {
		name  string
		entry string
	}{
		// Fix step 1: trailing-dot FQDNs defeat suffix matching.
		{"trailing dot on .svc.cluster.local", "atenet-router.ate-system.svc.cluster.local."},
		{"trailing dot, uppercase .SVC", "foo.SVC."},

		// Fix step 5: Kubernetes short names via the cluster DNS search path.
		{"router short name", "atenet-router.ate-system"},
		{"api short name", "api.ate-system"},
		{"kubernetes default short name", "kubernetes.default"},

		// Fix step 4: single-label hostnames.
		{"GCE metadata alias", "metadata"},
		{"bare cluster domain", "cluster.local"}, // also caught by the .local suffix

		// Fix step 6: unspecified addresses.
		{"0.0.0.0/8 range", "0.0.0.0/8"},
		{"IPv6 unspecified", "::"},

		// Fix step 2/3: non-canonical IP spellings.
		{"hex IP alias", "0x7f000001"},
		{"decimal IP alias", "2130706433"},
		{"partial dotted-quad", "127.1"},
		{"bracketed IPv6", "[::1]"},
		{"IPv6 with zone id", "fe80::1%eth0"},
		{"host:port", "10.0.0.1:443"},

		// Reserved / IPv4-in-IPv6 transition ranges.
		{"Class E reserved", "240.0.0.0/4"},
		{"6to4", "2002::/16"},
		{"NAT64", "64:ff9b::/96"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := ValidateEgressAllow([]string{tc.entry}); err == nil {
				t.Errorf("ValidateEgressAllow([%q]) = nil, want a rejection (%s)", tc.entry, tc.name)
			}
		})
	}
}

// TestValidateEgressAllow_TrailingDotNormalization confirms normalization
// doesn't over-reject: a trailing dot on an otherwise-fine public hostname
// is stripped, not treated as an error, and case is folded too.
func TestValidateEgressAllow_TrailingDotNormalization(t *testing.T) {
	cases := []string{
		"api.example.com.",
		"API.EXAMPLE.COM",
		"  api.example.com  ",
	}
	for _, entry := range cases {
		if err := ValidateEgressAllow([]string{entry}); err != nil {
			t.Errorf("ValidateEgressAllow([%q]) = %v, want nil", entry, err)
		}
	}
}

// TestValidateEgressAllow_PunycodeTLD confirms a legitimate IDNA punycode
// ccTLD (xn--p1ai is Russia's Cyrillic ".рф") passes the public-suffix
// check like any other real, ICANN-delegated TLD.
func TestValidateEgressAllow_PunycodeTLD(t *testing.T) {
	if err := ValidateEgressAllow([]string{"example.xn--p1ai"}); err != nil {
		t.Errorf("ValidateEgressAllow([example.xn--p1ai]) = %v, want nil (punycode TLD)", err)
	}
}

// TestValidateEgressAllow_RejectsWildcardOverPublicSuffix is the explicit
// wildcard rule: a leading "*." is allowed, but the remainder must
// independently pass the same public-suffix rule. "*.com", "*.co", "*.bd",
// and "*.co.uk" are rejected because their remainder is itself a public
// suffix with nothing beneath it; "*.example.com" passes because
// "example.com" has "example" beneath the "com" suffix.
//
// The single-label cases ("*.com", "*.co", "*.bd") also lock in the correct
// rejection reason: a naive implementation could intercept these earlier
// with the single-label "not fully qualified" check instead of ever
// reaching the public-suffix check, which would name the wrong reason.
// Asserting the "itself a public suffix" reason here (like the sibling
// TestValidateEgressAllow_PrivateSuffixPlatformRejectionReason already does
// for the bare, non-wildcard form) is what would catch that drift.
func TestValidateEgressAllow_RejectsWildcardOverPublicSuffix(t *testing.T) {
	for _, entry := range []string{"*.com", "*.co", "*.bd", "*.co.uk"} {
		err := ValidateEgressAllow([]string{entry})
		if err == nil {
			t.Errorf("ValidateEgressAllow([%q]) = nil, want a rejection (wildcard over a bare public suffix)", entry)
			continue
		}
		if !strings.Contains(err.Error(), "itself a public suffix") {
			t.Errorf("ValidateEgressAllow([%q]) error = %v, want it to reject because the remainder IS its own suffix", entry, err)
		}
	}
	if err := ValidateEgressAllow([]string{"*.example.com"}); err != nil {
		t.Errorf("ValidateEgressAllow([*.example.com]) = %v, want nil", err)
	}
}

// TestValidateEgressAllow_RejectsWildcardOverWildcardSuffix: a wildcard
// entry is rejected not only when its remainder is itself a bare public
// suffix (the check above), but also when the remainder isn't itself a
// public suffix yet every single-label child of it IS one, via a PSL
// *wildcard* rule — "run.app", "compute.amazonaws.com",
// "compute-1.amazonaws.com", and "kawasaki.jp" are all real PSL wildcard
// rules, so "foo.run.app" (say) is a specific, single-tenant host, but
// "*.run.app" would grant every tenant on the platform, the same class of
// over-grant a bare "*.googleapis.com" would be if "googleapis.com" weren't
// already caught as a bare suffix. "*.github.io" and "*.googleapis.com"
// stay rejected too (via the bare-suffix check, not this one).
func TestValidateEgressAllow_RejectsWildcardOverWildcardSuffix(t *testing.T) {
	cases := []string{
		"*.run.app",
		"*.compute.amazonaws.com",
		"*.compute-1.amazonaws.com",
		"*.kawasaki.jp",
		"*.github.io",
		"*.googleapis.com",
	}
	for _, entry := range cases {
		if err := ValidateEgressAllow([]string{entry}); err == nil {
			t.Errorf("ValidateEgressAllow([%q]) = nil, want a rejection (wildcard over a PSL wildcard rule)", entry)
		}
	}
}

// TestValidateEgressAllow_RejectsWildcardOverWildcardSuffixReason
// spot-checks the rejection reason for the entries that are rejected
// specifically because of the wildcard-over-wildcard-PSL-rule check (not
// because the remainder is itself a bare public suffix — that's a
// different message, covered by TestValidateEgressAllow_RejectsWildcardOverPublicSuffix).
func TestValidateEgressAllow_RejectsWildcardOverWildcardSuffixReason(t *testing.T) {
	cases := []string{"*.run.app", "*.compute.amazonaws.com", "*.compute-1.amazonaws.com", "*.kawasaki.jp"}
	for _, entry := range cases {
		err := ValidateEgressAllow([]string{entry})
		if err == nil {
			t.Fatalf("ValidateEgressAllow([%q]) = nil, want a rejection", entry)
		}
		if !strings.Contains(err.Error(), "wildcard public-suffix rule") {
			t.Errorf("ValidateEgressAllow([%q]) error = %v, want it to name the wildcard-PSL-rule reason", entry, err)
		}
	}
}

// TestValidateEgressAllow_AcceptsWildcardOnlyCcTLDs: several real ccTLDs
// ("ck", "er", "fk", "jm", "kh", "mm", "np", "pg") have only a wildcard
// rule in the PSL, no bare-TLD rule, so a naive
// publicsuffix.PublicSuffix(tld) check wrongly reports them as unmanaged.
// "www.ck" is a PSL *exception* to the "*.ck" wildcard rule (a normal,
// directly-registrable host, not itself a further public suffix);
// "foo.com.np" and "example.com.jm" are ordinary hosts one label under
// their platform's own wildcard-matched suffix ("com.np", "com.jm").
func TestValidateEgressAllow_AcceptsWildcardOnlyCcTLDs(t *testing.T) {
	cases := []string{"www.ck", "foo.com.np", "example.com.jm"}
	for _, entry := range cases {
		if err := ValidateEgressAllow([]string{entry}); err != nil {
			t.Errorf("ValidateEgressAllow([%q]) = %v, want nil (wildcard-only ccTLD)", entry, err)
		}
	}
}

// TestValidateEgressAllow_RejectsOnion: ".onion" (RFC 7686, Tor
// hidden-service addresses) is rejected the same way ".arpa" is, via
// egressAllowSpecialUseTLDs — "onion" is itself listed in the PSL's ICANN
// section, so the generic ICANN-suffix check alone would not catch it.
func TestValidateEgressAllow_RejectsOnion(t *testing.T) {
	for _, entry := range []string{"foo.onion", "*.onion"} {
		err := ValidateEgressAllow([]string{entry})
		if err == nil {
			t.Errorf("ValidateEgressAllow([%q]) = nil, want a rejection (special-use .onion)", entry)
			continue
		}
		// "onion" alone would trivially match: it's already in the quoted
		// entry itself ("foo.onion", "*.onion"), so it wouldn't actually
		// confirm the special-use check fired rather than some unrelated
		// rejection. Check for the reason text instead.
		if !strings.Contains(err.Error(), "Tor hidden services") {
			t.Errorf("ValidateEgressAllow([%q]) error = %v, want it to name the onion special case", entry, err)
		}
	}
}

// buildHostnameOfLength returns a syntactically valid hostname (LDH labels,
// each at most 63 characters, ending in ".com") whose ASCII presentation
// form is exactly total characters long — used to probe
// egressAllowMaxLength's boundary precisely, rather than approximately.
func buildHostnameOfLength(total int) string {
	const tld = "com"
	remaining := total - len(tld) - 1 // -1 for the dot immediately before "com"
	var parts []string
	for remaining > 0 {
		n := remaining
		if n > 63 {
			n = 63
		}
		parts = append(parts, strings.Repeat("a", n))
		remaining -= n
		if remaining > 0 {
			remaining-- // the dot that will separate this label from the next
		}
	}
	parts = append(parts, tld)
	return strings.Join(parts, ".")
}

// TestValidateEgressAllow_LengthLimit: the total length of the exact string
// that would be sent (including a wildcard prefix, if any) is capped at
// egressAllowMaxLength (253) characters, the standard DNS presentation-form
// limit. idna.Lookup does not enforce this on its own (it doesn't set
// VerifyDNSLength), so nothing else in this validator does either — an
// over-length entry would otherwise pass local validation and only fail
// later, inside Substrate's own CreateActorEgressPolicy call.
func TestValidateEgressAllow_LengthLimit(t *testing.T) {
	at := buildHostnameOfLength(253)
	if got := len(at); got != 253 {
		t.Fatalf("buildHostnameOfLength(253) has length %d, want 253 (test bug)", got)
	}
	if err := ValidateEgressAllow([]string{at}); err != nil {
		t.Errorf("ValidateEgressAllow([<253-char hostname>]) = %v, want nil (at the limit)", err)
	}

	over := buildHostnameOfLength(256)
	if got := len(over); got != 256 {
		t.Fatalf("buildHostnameOfLength(256) has length %d, want 256 (test bug)", got)
	}
	err := ValidateEgressAllow([]string{over})
	if err == nil {
		t.Fatal("ValidateEgressAllow([<256-char hostname>]) = nil, want a rejection (over the limit)")
	}
	if !strings.Contains(err.Error(), "253-character limit") {
		t.Errorf("error = %v, want it to name the length limit", err)
	}

	// A wildcard prefix counts toward the limit too: a 252-char hostname is
	// fine bare (253 total isn't reached), but "*." pushes a 252-char
	// remainder's total to 254 — over the limit — since the length check
	// is against the string actually sent, wildcard prefix included.
	remainder := buildHostnameOfLength(252)
	wildcardEntry := "*." + remainder
	if got := len(wildcardEntry); got != 254 {
		t.Fatalf("len(%q) = %d, want 254 (test bug)", wildcardEntry, got)
	}
	if err := ValidateEgressAllow([]string{wildcardEntry}); err == nil {
		t.Error("ValidateEgressAllow([<252-char remainder with *. prefix>]) = nil, want a rejection (254 chars sent, over the limit)")
	}
}

// TestValidateEgressAllow_KnownBypasses is the consolidated regression
// suite: every bypass this validator has ever needed to close, in one
// table, so the full history stays locked in against whatever the
// validator becomes next rather than being scattered across many small test
// functions.
//
// Each row also asserts wantReason, a substring of the actual rejection
// message: checking only err != nil would not catch a row silently
// drifting onto a different rejection rule than the one it's meant to
// exercise — a wildcard's single-label remainder, for instance, could be
// rejected correctly but by the wrong rule, with a misleading message.
// Every wantReason below is the reason the code actually produces today,
// confirmed against a real run of the validator, not assumed from the
// row's own label.
func TestValidateEgressAllow_KnownBypasses(t *testing.T) {
	const (
		reasonCatchAll        = "catch-all"
		reasonIPCIDR          = "IP/CIDR"
		reasonUnsupportedChar = "unsupported character"
		reasonNotICANN        = "ICANN-managed public suffix"
		reasonSingleLabel     = "single-label hostname"
		reasonInvalidLabel    = "invalid DNS label"
		reasonNotValidHost    = "valid hostname"
		// reasonArpa and reasonOnion are message-specific, not just the bare
		// TLD name: "arpa"/"onion" alone would trivially match, since
		// they're already part of the quoted entry itself (e.g.
		// "home.arpa", "foo.onion"), which wouldn't actually confirm the
		// special-use check fired rather than some unrelated rejection.
		reasonArpa           = "reserved for special-use"
		reasonItselfSuffix   = "itself a public suffix"
		reasonWildcardSuffix = "wildcard public-suffix rule"
		reasonOnion          = "Tor hidden services"
		reasonTooLong        = "253-character limit"
	)
	cases := []struct {
		name       string
		entry      string
		wantReason string
	}{
		// --- Catch-alls and in-cluster suffixes ---
		{"catch-all: all", "all", reasonCatchAll},
		{"catch-all: bare wildcard *", "*", reasonCatchAll},
		{"catch-all: 0.0.0.0/0", "0.0.0.0/0", reasonCatchAll},
		{"catch-all: ::/0", "::/0", reasonCatchAll},
		{"IP/CIDR: 10.0.0.0/8", "10.0.0.0/8", reasonIPCIDR},
		{"IP/CIDR: bare IP in 192.168/16", "192.168.1.1", reasonIPCIDR},
		{"in-cluster suffix: .svc", "atenet-router.ate-system.svc", reasonNotICANN},
		{"in-cluster suffix: .cluster.local", "api.ate-system.svc.cluster.local", reasonNotICANN},
		{"in-cluster suffix: .internal", "metadata.internal", reasonNotICANN},

		// --- Trailing dots, Kubernetes short names via the cluster DNS
		// search path, non-canonical IP spellings ---
		{"trailing dot on .svc.cluster.local", "atenet-router.ate-system.svc.cluster.local.", reasonNotICANN},
		{"trailing dot, uppercase .SVC", "foo.SVC.", reasonNotICANN},
		{"Kubernetes short name: router", "atenet-router.ate-system", reasonNotICANN},
		{"Kubernetes short name: api", "api.ate-system", reasonNotICANN},
		{"Kubernetes short name: kubernetes.default", "kubernetes.default", reasonNotICANN},
		{"single-label GCE metadata alias", "metadata", reasonSingleLabel},
		{"bare cluster.local domain", "cluster.local", reasonNotICANN},
		{"IP/CIDR: 0.0.0.0/8", "0.0.0.0/8", reasonIPCIDR},
		{"IP/CIDR: IPv6 unspecified ::", "::", reasonIPCIDR},
		{"IP/CIDR: hex IP alias", "0x7f000001", reasonIPCIDR},
		{"IP/CIDR: decimal IP alias", "2130706433", reasonIPCIDR},
		{"IP/CIDR: partial dotted-quad", "127.1", reasonIPCIDR},
		{"unsupported character: bracketed IPv6", "[::1]", reasonUnsupportedChar},
		{"unsupported character: IPv6 zone id", "fe80::1%eth0", reasonUnsupportedChar},
		{"invalid hostname: host:port", "10.0.0.1:443", reasonNotValidHost},
		{"IP/CIDR: Class E reserved", "240.0.0.0/4", reasonIPCIDR},
		{"IP/CIDR: 6to4", "2002::/16", reasonIPCIDR},
		{"IP/CIDR: NAT64 (well-known prefix)", "64:ff9b::/96", reasonIPCIDR},

		// --- Double trailing dots, mixed-radix IP spellings, IDN
		// look-alikes, .localhost/localdomain ---
		{"double trailing dot: .svc", "foo.svc..", reasonInvalidLabel},
		{"double trailing dot: full router FQDN", "atenet-router.ate-system.svc.cluster.local..", reasonInvalidLabel},
		{"double trailing dot: kubernetes.default", "kubernetes.default..", reasonInvalidLabel},
		{"IP/CIDR: mixed hex/decimal loopback a", "0x7f.0.0.1", reasonIPCIDR},
		{"IP/CIDR: mixed hex/decimal loopback b", "0x7f.1", reasonIPCIDR},
		{"IP/CIDR: mixed hex/decimal loopback c", "127.0.0.0x1", reasonIPCIDR},
		{"IP/CIDR: mixed hex/decimal private", "10.0x0.0.1", reasonIPCIDR},
		{"IP/CIDR: all-hex-per-octet unspecified", "0x0.0x0.0x0.0x0", reasonIPCIDR},
		{"IDN look-alike: ideographic full stop", "kubernetes.default。svc", reasonNotICANN},
		{"IDN look-alike: fullwidth letters", "foo.ＳＶＣ", reasonNotICANN},
		{"in-cluster/local suffix: .localhost", "foo.localhost", reasonNotICANN},
		{"exact name: localhost.localdomain", "localhost.localdomain", reasonNotICANN},
		{"IP/CIDR: too many dotted parts, all numeric", "1.2.3.4.5", reasonIPCIDR},
		{"numeric last label (not a real TLD)", "foo.123", reasonNotICANN},
		{"hex-shaped last label (not a real TLD)", "foo.0x7f", reasonNotICANN},
		{"invalid hostname: space in label", "git hub.com", reasonNotValidHost},

		// --- Kubernetes pod-IP DNS names and other TLD-shaped-but-not-public
		// zones; IP/CIDR entirely ---
		{"pod DNS name encoding the GCE metadata IP", "169-254-169-254.default.pod", reasonNotICANN},
		{"pod DNS name encoding loopback", "127-0-0-1.default.pod", reasonNotICANN},
		{"pod DNS name in a real namespace", "10-0-0-1.kube-system.pod", reasonNotICANN},
		{"wildcard pod DNS name (every IPv4 via default ns)", "*.default.pod", reasonNotICANN},
		{"RFC 8375 home.arpa local zone", "foo.home.arpa", reasonArpa},
		{".lan local zone (not a real TLD)", "foo.lan", reasonNotICANN},
		{".corp made-up zone (not a real TLD)", "foo.corp", reasonNotICANN},
		// Rejected by the TLD check, not the suffix blocklist: the
		// ICANN-public-suffix check (rule 1) always fires first for these,
		// so the blocklist below it is never actually reached.
		{".local zone (rejected by the TLD check, not the suffix blocklist)", "foo.local", reasonNotICANN},
		{".internal zone (rejected by the TLD check, not the suffix blocklist)", "foo.internal", reasonNotICANN},
		{"typo TLD: .kom (not a real TLD)", "example.kom", reasonNotICANN},
		{"IP/CIDR: bare public IP", "8.8.8.8", reasonIPCIDR},
		{"IP/CIDR: bare public IPv6", "2001:4860:4860::8888", reasonIPCIDR},
		{"IP/CIDR: public CIDR", "1.1.1.0/24", reasonIPCIDR},

		// --- The whole .arpa TLD, and a bare/wildcarded PRIVATE-suffix
		// platform domain with nothing beneath it ---
		{"special-use TLD: bare home.arpa", "home.arpa", reasonArpa},
		{"special-use TLD: foo.home.arpa", "foo.home.arpa", reasonArpa},
		{"special-use TLD: reverse DNS in-addr.arpa", "1.0.0.10.in-addr.arpa", reasonArpa},
		{"PRIVATE-suffix platform domain, bare: googleapis.com", "googleapis.com", reasonItselfSuffix},
		{"PRIVATE-suffix platform domain, wildcard: *.googleapis.com", "*.googleapis.com", reasonItselfSuffix},
		{"PRIVATE-suffix platform domain, wildcard: *.github.io", "*.github.io", reasonItselfSuffix},

		// --- Wildcard over a PSL wildcard rule; special-use .onion; length
		// cap. (The wildcard-only-ccTLD false-positive fix is an accept,
		// not a reject, so it's covered separately in
		// TestValidateEgressAllow_AcceptsWildcardOnlyCcTLDs; the
		// single-label wildcard message fix is covered in
		// TestValidateEgressAllow_RejectsWildcardOverPublicSuffix.) ---
		{"wildcard over a PSL wildcard rule: *.run.app", "*.run.app", reasonWildcardSuffix},
		{"wildcard over a PSL wildcard rule: *.compute.amazonaws.com", "*.compute.amazonaws.com", reasonWildcardSuffix},
		{"wildcard over a PSL wildcard rule: *.compute-1.amazonaws.com", "*.compute-1.amazonaws.com", reasonWildcardSuffix},
		{"wildcard over a PSL wildcard rule: *.kawasaki.jp", "*.kawasaki.jp", reasonWildcardSuffix},
		{"special-use TLD: onion hidden service", "foo.onion", reasonOnion},
		{"special-use TLD: wildcard over onion", "*.onion", reasonOnion},
		{"256-character hostname, over the DNS length limit", buildHostnameOfLength(256), reasonTooLong},

		// --- A single-label wildcard over a bare in-cluster/local label is
		// rejected structurally (today, via rule 1 — none of these is any
		// kind of PSL TLD at all), not merely because the suffix blocklist
		// happens to also list it. The blocklist's
		// HasSuffix(ascii, ".svc") check would not, on its own, match a
		// bare "svc" (no leading dot's worth of a suffix to match
		// against); rule 2 (ascii == its own matched suffix) would still
		// catch it even if rule 1 didn't, since a single label is always
		// its own public suffix — see egressAllowSuffixOK's doc. ---
		{"wildcard over a bare in-cluster label: *.svc", "*.svc", reasonNotICANN},
		{"wildcard over a bare in-cluster label: *.local", "*.local", reasonNotICANN},
		{"wildcard over a bare in-cluster label: *.localhost", "*.localhost", reasonNotICANN},
		{"wildcard over a bare in-cluster label: *.internal", "*.internal", reasonNotICANN},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateEgressAllow([]string{tc.entry})
			if err == nil {
				t.Fatalf("ValidateEgressAllow([%q]) = nil, want a rejection (%s)", tc.entry, tc.name)
			}
			if !strings.Contains(err.Error(), tc.wantReason) {
				t.Errorf("ValidateEgressAllow([%q]) error = %v, want it to contain %q", tc.entry, err, tc.wantReason)
			}
		})
	}
}

// TestValidateEgressAllow_TLDNotICANNRejectionReason spot-checks the
// rejection REASON (not just that an error occurred) for a sample of the
// Kubernetes pod-DNS-name and made-up-zone rows. These must be rejected
// specifically because their top-level domain fails the ICANN-public-suffix
// check, not for some unrelated reason (e.g. the hyphens in the
// pod-IP-encoding labels must not trip the LDH grammar check instead —
// hyphens are valid mid-label).
func TestValidateEgressAllow_TLDNotICANNRejectionReason(t *testing.T) {
	cases := []string{
		"169-254-169-254.default.pod",
		"10-0-0-1.kube-system.pod",
		"foo.lan",
		"foo.corp",
		"example.kom",
	}
	for _, entry := range cases {
		err := ValidateEgressAllow([]string{entry})
		if err == nil {
			t.Fatalf("ValidateEgressAllow([%q]) = nil, want a rejection", entry)
		}
		if !strings.Contains(err.Error(), "ICANN-managed public suffix") {
			t.Errorf("ValidateEgressAllow([%q]) error = %v, want it to reject for failing the public-suffix check specifically", entry, err)
		}
	}
}

// TestValidateEgressAllow_ArpaRejectionReason spot-checks the rejection
// reason for the ".arpa" special case, which is rejected before the
// generic ICANN-suffix check ever runs (see egressAllowSuffixOK's doc
// comment: "arpa" IS itself ICANN-listed, so the generic check alone would
// not catch it).
func TestValidateEgressAllow_ArpaRejectionReason(t *testing.T) {
	cases := []string{"home.arpa", "foo.home.arpa", "1.0.0.10.in-addr.arpa"}
	for _, entry := range cases {
		err := ValidateEgressAllow([]string{entry})
		if err == nil {
			t.Fatalf("ValidateEgressAllow([%q]) = nil, want a rejection", entry)
		}
		// "arpa" alone would trivially match: it's already in the quoted
		// entry itself (every case here ends in ".arpa"), so it wouldn't
		// actually confirm the special-use check fired rather than some
		// unrelated rejection. Check for the reason text instead.
		if !strings.Contains(err.Error(), "reserved for special-use") {
			t.Errorf("ValidateEgressAllow([%q]) error = %v, want it to name the arpa special case", entry, err)
		}
	}
}

// TestValidateEgressAllow_PrivateSuffixPlatformRejectionReason spot-checks
// the rejection reason for a bare or wildcarded PRIVATE-suffix platform
// domain (googleapis.com, github.io): rejected because the domain IS its
// own matched suffix, with nothing beneath it — not because the suffix
// isn't ICANN-managed (it doesn't need to be).
func TestValidateEgressAllow_PrivateSuffixPlatformRejectionReason(t *testing.T) {
	cases := []string{"googleapis.com", "*.googleapis.com", "*.github.io"}
	for _, entry := range cases {
		err := ValidateEgressAllow([]string{entry})
		if err == nil {
			t.Fatalf("ValidateEgressAllow([%q]) = nil, want a rejection", entry)
		}
		if !strings.Contains(err.Error(), "itself a public suffix") {
			t.Errorf("ValidateEgressAllow([%q]) error = %v, want it to reject because the entry IS its own suffix", entry, err)
		}
	}
}

// TestValidateEgressAllow_NoFalsePositives is the explicit "no false
// positives" list: real, unrelated public hostnames that must not be
// mistaken for anything this validator rejects — hex-alphabet domains,
// PRIVATE-PSL-suffix platform hostnames with a label beneath the platform's
// own suffix, wildcard-only ccTLDs, and the length boundary. The three
// IP/CIDR entries (8.8.8.8, 2001:4860:4860::8888, 1.1.1.0/24) are
// deliberately absent from this list: this validator rejects bare IPs and
// CIDRs outright — see TestValidateEgressAllow_IPRejectionNamesTheExactMessage,
// which asserts the rejection.
func TestValidateEgressAllow_NoFalsePositives(t *testing.T) {
	cases := []string{
		"api.anthropic.com",
		"github.com",
		"registry.npmjs.org",
		"my-host.example.com",
		"*.github.com",
		"GitHub.COM.", // uppercase + trailing dot
		"xn--80ak6aa92e.com",
		"foo.xn--p1ai", // IDNA punycode TLD
		// Real hostnames on PRIVATE-PSL-suffix multi-tenant platforms, with
		// a label beneath the platform's own suffix.
		"storage.googleapis.com",
		"foo.github.io",
		// Real, unrelated domains whose labels happen to spell
		// hex-alphabet words. Must not be mistaken for an IP address.
		"cafe.de",
		"dead.beef.com",
		"abc.de",
		"fab.be",
		"adcb.ae",
		// Real ccTLDs whose only PSL rule is a wildcard, not a bare-TLD
		// rule.
		"www.ck",
		"foo.com.np",
		"example.com.jm",
		// Right at the length limit, not over it.
		buildHostnameOfLength(253),
	}
	for _, entry := range cases {
		if err := ValidateEgressAllow([]string{entry}); err != nil {
			t.Errorf("ValidateEgressAllow([%q]) = %v, want nil (no false positive)", entry, err)
		}
	}
}

// TestValidateEgressAllow_LocalhostForms dedicates coverage to every
// "localhost"-shaped rejection, beyond what the combined bypass table
// already exercises.
func TestValidateEgressAllow_LocalhostForms(t *testing.T) {
	cases := []string{
		"localhost",
		"LOCALHOST",
		"localhost.",
		"foo.localhost",
		"FOO.LOCALHOST",
		"localhost.localdomain",
		"LOCALHOST.LOCALDOMAIN",
	}
	for _, entry := range cases {
		if err := ValidateEgressAllow([]string{entry}); err == nil {
			t.Errorf("ValidateEgressAllow([%q]) = nil, want a rejection (localhost form)", entry)
		}
	}
}

// TestEgressAllowCovers exercises the exact-match and single-level wildcard
// coverage rule directly, independent of substrateEgressHostnames' own
// caller.
func TestEgressAllowCovers(t *testing.T) {
	cases := []struct {
		name    string
		entries []string
		host    string
		want    bool
	}{
		{"exact match", []string{"example.com"}, "example.com", true},
		{"no match", []string{"example.com"}, "other.com", false},
		{"wildcard covers one label under", []string{"*.example.com"}, "api.example.com", true},
		{"wildcard does not cover the bare suffix itself", []string{"*.example.com"}, "example.com", false},
		{"wildcard does not cover two labels under", []string{"*.example.com"}, "a.b.example.com", false},
		{"wildcard does not cover an unrelated suffix", []string{"*.example.com"}, "api.example.org", false},
		// Label-boundary regression cases: egressAllowEntryCovers checks
		// strings.CutSuffix(host, "."+remainder), not a bare
		// strings.HasSuffix(host, remainder) — the leading dot is what
		// makes "evilexample.com" (which ends in the literal characters
		// "example.com" but has no label boundary before them) distinct
		// from "api.example.com". Without the dot, a mutation that drops
		// it would let a wildcard or exact entry cover a same-suffix
		// domain it was never meant to.
		{"wildcard does not cover a suffix look-alike with no label boundary", []string{"*.example.com"}, "evilexample.com", false},
		{"exact entry does not cover a suffix look-alike with no label boundary", []string{"hub.example.com"}, "evilhub.example.com", false},
		{"first of several entries matches", []string{"example.com", "other.com"}, "example.com", true},
		{"second of several entries matches", []string{"other.com", "example.com"}, "example.com", true},
		{"empty entry list covers nothing", nil, "example.com", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := EgressAllowCovers(tc.entries, tc.host); got != tc.want {
				t.Errorf("EgressAllowCovers(%v, %q) = %v, want %v", tc.entries, tc.host, got, tc.want)
			}
		})
	}
}

func TestValidate_DeprecatedSandboxFields(t *testing.T) {
	for _, sc := range []*config.V1SubstrateConfig{
		{SandboxClass: "gvisor"},
		{SandboxConfigName: "gvisor-config"},
	} {
		err := Validate(sc)
		if err == nil {
			t.Fatalf("Validate(%+v) = nil, want a deprecation error", sc)
		}
		for _, want := range []string{"spec.sandboxClasses[].configRef", "worker_selector", "WorkerPool"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("Validate(%+v) error = %q, want it to name %q", sc, err, want)
			}
		}
	}
}

func TestValidate_RouterEndpointRequiresHTTPS(t *testing.T) {
	for _, okURL := range []string{
		"",
		"https://atenet-router.ate-system.svc",
		"https://atenet-router.ate-system.svc:443",
		"HTTPS://atenet-router.ate-system.svc",
	} {
		if err := Validate(&config.V1SubstrateConfig{RouterEndpoint: okURL}); err != nil {
			t.Errorf("Validate(RouterEndpoint=%q) = %v, want nil", okURL, err)
		}
	}
	for _, badURL := range []string{
		"http://atenet-router.ate-system.svc:80",
		"http://atenet-router.ate-system.svc",
		"atenet-router.ate-system.svc:443",
		"https://",
		"ftp://atenet-router.ate-system.svc",
	} {
		err := Validate(&config.V1SubstrateConfig{RouterEndpoint: badURL})
		if err == nil || !strings.Contains(err.Error(), "router_endpoint") || !strings.Contains(err.Error(), "https://") {
			t.Errorf("Validate(RouterEndpoint=%q) = %v, want error naming router_endpoint and https://", badURL, err)
		}
	}
}

func TestValidate_RouterConnectEndpoint(t *testing.T) {
	for _, okAddr := range []string{
		"",
		"   ",
		"atenet-router.ate-system.svc:8444",
		"  atenet-router.ate-system.svc:8444  ",
		"[fd00::1]:8444",
		"127.0.0.1:1",
		"atenet-router.ate-system.svc:65535",
	} {
		if err := Validate(&config.V1SubstrateConfig{RouterConnectEndpoint: okAddr}); err != nil {
			t.Errorf("Validate(RouterConnectEndpoint=%q) = %v, want nil", okAddr, err)
		}
	}
	for _, badAddr := range []string{
		"https://atenet-router.ate-system.svc:8444",
		"http://atenet-router.ate-system.svc:8444",
		"https://atenet-router.ate-system.svc",
		"atenet-router.ate-system.svc",
		":8444",
		"[]:8444",
		"atenet-router.ate-system.svc:",
		"atenet-router.ate-system.svc:0",
		"atenet-router.ate-system.svc:65536",
		"atenet-router.ate-system.svc:-1",
		"atenet-router.ate-system.svc:+8444",
		"atenet-router.ate-system.svc:abc",
		"atenet-router.ate-system.svc/path:8444",
	} {
		err := Validate(&config.V1SubstrateConfig{RouterConnectEndpoint: badAddr})
		if err == nil || !strings.Contains(err.Error(), "router_connect_endpoint") {
			t.Errorf("Validate(RouterConnectEndpoint=%q) = %v, want error naming router_connect_endpoint", badAddr, err)
		}
	}
}

func TestValidate_BootstrapAuthAndActorJWTIssuer(t *testing.T) {
	for _, sc := range []*config.V1SubstrateConfig{
		{},
		{BootstrapAuth: config.SubstrateBootstrapAuthActorJWT},
		{BootstrapAuth: config.SubstrateBootstrapAuthFirstWins},
		{BootstrapAuth: config.SubstrateBootstrapAuthFirstWins, APIEndpoint: "custom.example.com:443"},
		{BootstrapAuth: config.SubstrateBootstrapAuthActorJWT, APIEndpoint: "api.ate-system.svc:443"},
		{BootstrapAuth: config.SubstrateBootstrapAuthActorJWT, APIEndpoint: "custom.example.com:443", ActorJWTIssuer: "https://idp.example.com"},
		{BootstrapAuth: config.SubstrateBootstrapAuthActorJWT, ActorJWTIssuer: "https://idp.ate-system.svc"},
	} {
		if err := Validate(sc); err != nil {
			t.Errorf("Validate(%+v) = %v, want nil", sc, err)
		}
	}

	if err := Validate(&config.V1SubstrateConfig{BootstrapAuth: "invalid"}); err == nil || !strings.Contains(err.Error(), "bootstrap_auth") {
		t.Errorf("Validate(invalid bootstrap_auth) = %v, want error naming bootstrap_auth", err)
	}
	if err := Validate(&config.V1SubstrateConfig{ActorJWTIssuer: "http://idp.ate-system.svc"}); err == nil || !strings.Contains(err.Error(), "actor_jwt_issuer") {
		t.Errorf("Validate(http actor_jwt_issuer) = %v, want error naming actor_jwt_issuer", err)
	}
	if err := Validate(&config.V1SubstrateConfig{APIEndpoint: "custom.example.com:443"}); err == nil || !strings.Contains(err.Error(), "actor_jwt_issuer") {
		t.Errorf("Validate(uninferrable api_endpoint under default actor_jwt) = %v, want error naming actor_jwt_issuer", err)
	}
}

func TestValidate_ImageDigestSettings(t *testing.T) {
	t.Run("image_digest_resolution", func(t *testing.T) {
		for _, ok := range []string{"", "resolve", "strict"} {
			if err := Validate(&config.V1SubstrateConfig{ImageDigestResolution: ok}); err != nil {
				t.Errorf("Validate(ImageDigestResolution=%q) = %v, want nil", ok, err)
			}
		}
		for _, bad := range []string{"off", "never", "auto", "always", "Strict", " resolve "} {
			err := Validate(&config.V1SubstrateConfig{ImageDigestResolution: bad})
			if err == nil || !strings.Contains(err.Error(), "image_digest_resolution") {
				t.Errorf("Validate(ImageDigestResolution=%q) = %v, want error naming image_digest_resolution", bad, err)
			}
		}
	})

	t.Run("image_digest_cache_ttl", func(t *testing.T) {
		for _, ok := range []string{"", "0s", "30s", "5m", "1h", "24h"} {
			if err := Validate(&config.V1SubstrateConfig{ImageDigestCacheTTL: ok}); err != nil {
				t.Errorf("Validate(ImageDigestCacheTTL=%q) = %v, want nil", ok, err)
			}
		}
		for _, bad := range []string{"-1s", "25h", "abc", "5d"} {
			err := Validate(&config.V1SubstrateConfig{ImageDigestCacheTTL: bad})
			if err == nil || !strings.Contains(err.Error(), "image_digest_cache_ttl") {
				t.Errorf("Validate(ImageDigestCacheTTL=%q) = %v, want error naming image_digest_cache_ttl", bad, err)
			}
		}
	})

	t.Run("image_digest_allowed_registries", func(t *testing.T) {
		okList := []string{
			"us-docker.pkg.dev",
			"*.gcr.io",
			"ghcr.io",
			"registry.example.com:5000",
			"*.example.com:443",
		}
		if err := Validate(&config.V1SubstrateConfig{ImageDigestAllowedRegistries: okList}); err != nil {
			t.Errorf("Validate(ImageDigestAllowedRegistries=%v) = %v, want nil", okList, err)
		}
		for _, bad := range []string{
			"all",
			"*",
			"169.254.169.254",
			"10.0.0.1:5000",
			"localhost:5000",
			"registry.ate-system.svc.cluster.local",
			"registry.example.com:0",
			"registry.example.com:70000",
			"registry.example.com:abc",
			"*.com",
		} {
			err := Validate(&config.V1SubstrateConfig{ImageDigestAllowedRegistries: []string{bad}})
			if err == nil || !strings.Contains(err.Error(), "image_digest_allowed_registries") {
				t.Errorf("Validate(ImageDigestAllowedRegistries=[%q]) = %v, want error naming image_digest_allowed_registries", bad, err)
			}
		}
	})
}

func TestRegistryAllowCovers(t *testing.T) {
	cases := []struct {
		name      string
		allow     []string
		authority string
		want      bool
	}{
		{"exact host", []string{"us-docker.pkg.dev"}, "us-docker.pkg.dev", true},
		{"exact host with port mismatch", []string{"registry.example.com:5000"}, "registry.example.com", false},
		{"exact host with port match", []string{"registry.example.com:5000"}, "registry.example.com:5000", true},
		{"host without port does not match non-default port", []string{"registry.example.com"}, "registry.example.com:5000", false},
		{"wildcard one label", []string{"*.gcr.io"}, "us.gcr.io", true},
		{"wildcard does not match bare", []string{"*.gcr.io"}, "gcr.io", false},
		{"wildcard does not match two labels", []string{"*.gcr.io"}, "a.b.gcr.io", false},
		{"wildcard with port match", []string{"*.example.com:5000"}, "reg.example.com:5000", true},
		{"wildcard with port mismatch", []string{"*.example.com:5000"}, "reg.example.com:5001", false},
		{"case insensitive", []string{"GCR.IO"}, "gcr.io", true},
		{"registry-1.docker.io covers itself", []string{"registry-1.docker.io"}, "registry-1.docker.io", true},
		{"registry-1.docker.io covers docker.io", []string{"registry-1.docker.io"}, "docker.io", true},
		{"docker.io covers registry-1.docker.io", []string{"docker.io"}, "registry-1.docker.io", true},
		{"trailing dot on registry host", []string{"us-docker.pkg.dev"}, "us-docker.pkg.dev.", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := RegistryAllowCovers(tc.allow, tc.authority); got != tc.want {
				t.Errorf("RegistryAllowCovers(%v, %q) = %v, want %v", tc.allow, tc.authority, got, tc.want)
			}
		})
	}
}

func TestValidateEgressTrustBundles_DualAndMutualExclusion(t *testing.T) {
	if err := ValidateEgressTrustBundle(SystemRootsTrustBundle); err != nil {
		t.Errorf("ValidateEgressTrustBundle(%q) = %v, want nil", SystemRootsTrustBundle, err)
	}
	if err := ValidateEgressTrustBundles([]string{EgressMITMTrustBundle, SystemRootsTrustBundle}); err != nil {
		t.Errorf("ValidateEgressTrustBundles(dual) = %v, want nil", err)
	}
	for _, bad := range [][]string{
		{""},
		{"unknown.ate.dev"},
		{EgressMITMTrustBundle, EgressMITMTrustBundle},
		{SystemRootsTrustBundle, SystemRootsTrustBundle},
	} {
		if err := ValidateEgressTrustBundles(bad); err == nil {
			t.Errorf("ValidateEgressTrustBundles(%v) = nil, want error", bad)
		}
	}

	// Mutually exclusive with EgressTrustBundle.
	err := Validate(&config.V1SubstrateConfig{
		EgressTrustBundle:  EgressMITMTrustBundle,
		EgressTrustBundles: []string{EgressMITMTrustBundle, SystemRootsTrustBundle},
	})
	if err == nil || !strings.Contains(err.Error(), "mutually exclusive") {
		t.Errorf("Validate(both trust bundle fields) = %v, want mutual-exclusion error", err)
	}
}

func TestResolvedEgressTrustBundles_AutoDualAndExplicit(t *testing.T) {
	tests := []struct {
		name string
		sc   config.V1SubstrateConfig
		want []string
	}{
		{
			name: "unset returns nil",
			sc:   config.V1SubstrateConfig{},
			want: nil,
		},
		{
			name: "pure MITM stays exclusive",
			sc:   config.V1SubstrateConfig{EgressTrustBundle: EgressMITMTrustBundle},
			want: []string{EgressMITMTrustBundle},
		},
		{
			name: "legacy MITM + tls_passthrough default auto-adds system-roots",
			sc: config.V1SubstrateConfig{
				EgressTrustBundle:     EgressMITMTrustBundle,
				EgressDefaultProtocol: EgressProtocolTLSPassthrough,
			},
			want: []string{EgressMITMTrustBundle, SystemRootsTrustBundle},
		},
		{
			name: "legacy MITM + per-host tls_passthrough auto-adds system-roots",
			sc: config.V1SubstrateConfig{
				EgressTrustBundle: EgressMITMTrustBundle,
				EgressRules: []config.V1SubstrateEgressRule{
					{Hostnames: []string{"github.com"}, Protocol: EgressProtocolTLSPassthrough},
				},
			},
			want: []string{EgressMITMTrustBundle, SystemRootsTrustBundle},
		},
		{
			name: "explicit egress_trust_bundles preserved",
			sc: config.V1SubstrateConfig{
				EgressTrustBundles: []string{EgressMITMTrustBundle, SystemRootsTrustBundle},
			},
			want: []string{EgressMITMTrustBundle, SystemRootsTrustBundle},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := ResolvedEgressTrustBundles(tc.sc)
			if !slices.Equal(got, tc.want) {
				t.Errorf("ResolvedEgressTrustBundles() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestValidateCredentialURI(t *testing.T) {
	valid := []string{
		"ate-secret://k8s.io/default/ns1/example-api/token",
		"ate-secret://k8s.io/default/ns1/example-api/tls.crt",
		"ate-secret://secretmanager.googleapis.com/projects/my-proj/secrets/my-key/versions/latest",
		"ate-secret://vault.example.com/kv/data",
	}
	for _, uri := range valid {
		if err := ValidateCredentialURI(uri); err != nil {
			t.Errorf("ValidateCredentialURI(%q) = %v, want nil", uri, err)
		}
	}

	invalid := []string{
		"",
		"https://k8s.io/default/ns1/secret/key",
		"ATE-SECRET://k8s.io/default/ns1/secret/key",
		"ate-secret:k8s.io/default/ns1/secret/key",
		"ate-secret:///default/ns1/secret/key",
		"ate-secret://k8s.io:50051/default/ns1/secret/key",
		"ate-secret://k8s.io:/default/ns1/secret/key",
		"ate-secret://user@k8s.io/default/ns1/secret/key",
		"ate-secret://@k8s.io/default/ns1/secret/key",
		"ate-secret://k8s.io/default/ns1/secret/key?cluster=remote",
		"ate-secret://k8s.io/default/ns1/secret/key?",
		"ate-secret://k8s.io/default/ns1/secret/key#frag",
		"ate-secret://k8s.io/default/ns1/secret/key#",
		"ate-secret://k8s.io/default/ns1/secret/tok%2Fen",
		"ate-secret://k8s.io/default/ns1/secret/tok%41en",
		"ate-secret://k8s.io/default/ns1/secret/tok en",
		"ate-secret://k8s.io/default/ns1/secret/key/",
		"ate-secret://k8s.io/onlyone",
		"ate-secret://k8s.io/default//secret/key",
		"ate-secret://UPPER.IO/default/ns1/secret/key",
		"ate-secret://k8s.io/default/ns1/secret/key\n",
	}
	for _, uri := range invalid {
		if err := ValidateCredentialURI(uri); err == nil {
			t.Errorf("ValidateCredentialURI(%q) = nil, want error", uri)
		}
	}
}

func TestValidate_EgressRulesAndProtocolCompatibility(t *testing.T) {
	validDual := func(rules ...config.V1SubstrateEgressRule) *config.V1SubstrateConfig {
		return &config.V1SubstrateConfig{
			EgressTrustBundles:    []string{EgressMITMTrustBundle, SystemRootsTrustBundle},
			EgressDefaultProtocol: EgressProtocolTLSPassthrough,
			EgressRules:           rules,
		}
	}

	// Valid mixed credential-injection + actor JWT + passthrough config.
	ok := validDual(
		config.V1SubstrateEgressRule{
			Hostnames: []string{"api.anthropic.com"},
			Protocol:  EgressProtocolHTTPS,
			ReplaceHeaders: []config.V1SubstrateCredentialHeader{
				{
					Header:         "x-api-key",
					CredentialURI:  "ate-secret://k8s.io/default/creds/anthropic/api-key",
					PlaceholderEnv: "ANTHROPIC_API_KEY",
				},
			},
		},
		config.V1SubstrateEgressRule{
			Hostnames: []string{"api.github.com", "github.com"},
			ReplaceHeaders: []config.V1SubstrateCredentialHeader{
				{
					Header:           "Authorization",
					Prefix:           "Bearer ",
					CredentialURI:    "ate-secret://k8s.io/default/creds/github/token",
					PlaceholderEnv:   "GITHUB_TOKEN",
					PlaceholderValue: "placeholder-gh",
				},
				{
					Header: "X-Actor-Token",
					Prefix: "Bearer ",
					ActorJWT: &config.V1SubstrateActorJWTSource{
						Audiences:         []string{"https://api.github.com"},
						ExpirationSeconds: 900,
					},
				},
			},
		},
		config.V1SubstrateEgressRule{
			Hostnames: []string{"registry.npmjs.org"},
			Protocol:  EgressProtocolTLSPassthrough,
			Ports:     []int{443, 8443},
		},
	)
	if err := Validate(ok); err != nil {
		t.Fatalf("Validate(valid mixed config) = %v, want nil", err)
	}

	// Shared placeholder_env across two rules with identical effective value is valid.
	sharedPlaceholder := validDual(
		config.V1SubstrateEgressRule{
			Hostnames: []string{"api.github.com"},
			ReplaceHeaders: []config.V1SubstrateCredentialHeader{
				{Header: "Authorization", Prefix: "Bearer ", CredentialURI: "ate-secret://k8s.io/default/ns/gh/tok", PlaceholderEnv: "GITHUB_TOKEN"},
			},
		},
		config.V1SubstrateEgressRule{
			Hostnames: []string{"uploads.github.com"},
			ReplaceHeaders: []config.V1SubstrateCredentialHeader{
				{Header: "Authorization", Prefix: "Bearer ", CredentialURI: "ate-secret://k8s.io/default/ns/gh/tok", PlaceholderEnv: "GITHUB_TOKEN"},
			},
		},
	)
	if err := Validate(sharedPlaceholder); err != nil {
		t.Fatalf("Validate(shared placeholder_env) = %v, want nil", err)
	}

	// Invalid cases.
	badCases := []struct {
		name    string
		cfg     *config.V1SubstrateConfig
		wantSub string
	}{
		{
			name: "egress_default_protocol https without MITM trust bundle",
			cfg: &config.V1SubstrateConfig{
				EgressDefaultProtocol: EgressProtocolHTTPS,
			},
			wantSub: "egress-mitm.ate.dev",
		},
		{
			name: "egress_default_protocol http rejected",
			cfg: &config.V1SubstrateConfig{
				EgressDefaultProtocol: "http",
			},
			wantSub: "egress_default_protocol",
		},
		{
			name: "explicit egress_trust_bundles missing system-roots when mixing tls_passthrough",
			cfg: &config.V1SubstrateConfig{
				EgressTrustBundles:    []string{EgressMITMTrustBundle},
				EgressDefaultProtocol: EgressProtocolTLSPassthrough,
			},
			wantSub: SystemRootsTrustBundle,
		},
		{
			name: "explicit egress_trust_bundles missing system-roots with per-host tls_passthrough",
			cfg: &config.V1SubstrateConfig{
				EgressTrustBundles: []string{EgressMITMTrustBundle},
				EgressRules: []config.V1SubstrateEgressRule{
					{Hostnames: []string{"registry.npmjs.org"}, Protocol: EgressProtocolTLSPassthrough},
				},
			},
			wantSub: SystemRootsTrustBundle,
		},
		{
			name: "https rule without MITM trust bundle",
			cfg: &config.V1SubstrateConfig{
				EgressTrustBundle: SystemRootsTrustBundle,
				EgressRules: []config.V1SubstrateEgressRule{
					{Hostnames: []string{"api.anthropic.com"}, Protocol: EgressProtocolHTTPS},
				},
			},
			wantSub: EgressMITMTrustBundle,
		},
		{
			name:    "empty hostnames",
			cfg:     validDual(config.V1SubstrateEgressRule{Protocol: EgressProtocolHTTPS}),
			wantSub: "hostnames",
		},
		{
			name:    "in-cluster hostname rejected",
			cfg:     validDual(config.V1SubstrateEgressRule{Hostnames: []string{"atenet-router.ate-system.svc.cluster.local"}, Protocol: EgressProtocolHTTPS}),
			wantSub: "hostnames[0]",
		},
		{
			name:    "IP address rejected",
			cfg:     validDual(config.V1SubstrateEgressRule{Hostnames: []string{"169.254.169.254"}, Protocol: EgressProtocolHTTPS}),
			wantSub: "hostnames[0]",
		},
		{
			name:    "cleartext http protocol rejected",
			cfg:     validDual(config.V1SubstrateEgressRule{Hostnames: []string{"api.example.com"}, Protocol: "http"}),
			wantSub: "cleartext http",
		},
		{
			name: "replace_headers on tls_passthrough rejected",
			cfg: validDual(config.V1SubstrateEgressRule{
				Hostnames: []string{"api.example.com"},
				Protocol:  EgressProtocolTLSPassthrough,
				ReplaceHeaders: []config.V1SubstrateCredentialHeader{
					{Header: "Authorization", CredentialURI: "ate-secret://k8s.io/default/ns/sec/tok"},
				},
			}),
			wantSub: "replace_headers",
		},
		{
			name: "cross-rule host+port tie rejected",
			cfg: validDual(
				config.V1SubstrateEgressRule{Hostnames: []string{"api.example.com"}, Protocol: EgressProtocolHTTPS},
				config.V1SubstrateEgressRule{Hostnames: []string{"API.EXAMPLE.COM."}, Protocol: EgressProtocolTLSPassthrough},
			),
			wantSub: "ties with",
		},
		{
			name: "duplicate header case-insensitive rejected",
			cfg: validDual(config.V1SubstrateEgressRule{
				Hostnames: []string{"api.example.com"},
				ReplaceHeaders: []config.V1SubstrateCredentialHeader{
					{Header: "Authorization", CredentialURI: "ate-secret://k8s.io/default/ns/sec/a"},
					{Header: "authorization", CredentialURI: "ate-secret://k8s.io/default/ns/sec/b"},
				},
			}),
			wantSub: "duplicated",
		},
		{
			name: "invalid header name rejected",
			cfg: validDual(config.V1SubstrateEgressRule{
				Hostnames: []string{"api.example.com"},
				ReplaceHeaders: []config.V1SubstrateCredentialHeader{
					{Header: ":authority", CredentialURI: "ate-secret://k8s.io/default/ns/sec/a"},
				},
			}),
			wantSub: "HTTP header name",
		},
		{
			name: "control char in prefix rejected",
			cfg: validDual(config.V1SubstrateEgressRule{
				Hostnames: []string{"api.example.com"},
				ReplaceHeaders: []config.V1SubstrateCredentialHeader{
					{Header: "Authorization", Prefix: "Bearer \r\nInjected: yes", CredentialURI: "ate-secret://k8s.io/default/ns/sec/a"},
				},
			}),
			wantSub: "prefix",
		},
		{
			name: "neither credential_uri nor actor_jwt rejected",
			cfg: validDual(config.V1SubstrateEgressRule{
				Hostnames: []string{"api.example.com"},
				ReplaceHeaders: []config.V1SubstrateCredentialHeader{
					{Header: "Authorization"},
				},
			}),
			wantSub: "credential_uri or actor_jwt",
		},
		{
			name: "both credential_uri and actor_jwt rejected",
			cfg: validDual(config.V1SubstrateEgressRule{
				Hostnames: []string{"api.example.com"},
				ReplaceHeaders: []config.V1SubstrateCredentialHeader{
					{
						Header:        "Authorization",
						CredentialURI: "ate-secret://k8s.io/default/ns/sec/a",
						ActorJWT:      &config.V1SubstrateActorJWTSource{Audiences: []string{"aud"}, ExpirationSeconds: 600},
					},
				},
			}),
			wantSub: "not both",
		},
		{
			name: "actor_jwt expiration out of range",
			cfg: validDual(config.V1SubstrateEgressRule{
				Hostnames: []string{"api.example.com"},
				ReplaceHeaders: []config.V1SubstrateCredentialHeader{
					{
						Header:   "Authorization",
						ActorJWT: &config.V1SubstrateActorJWTSource{Audiences: []string{"aud"}, ExpirationSeconds: 60},
					},
				},
			}),
			wantSub: "expiration_seconds",
		},
		{
			name: "placeholder_value without placeholder_env rejected",
			cfg: validDual(config.V1SubstrateEgressRule{
				Hostnames: []string{"api.example.com"},
				ReplaceHeaders: []config.V1SubstrateCredentialHeader{
					{Header: "x-api-key", CredentialURI: "ate-secret://k8s.io/default/ns/sec/a", PlaceholderValue: "dummy"},
				},
			}),
			wantSub: "placeholder_value requires placeholder_env",
		},
		{
			name: "SCION_ placeholder_env rejected",
			cfg: validDual(config.V1SubstrateEgressRule{
				Hostnames: []string{"api.example.com"},
				ReplaceHeaders: []config.V1SubstrateCredentialHeader{
					{Header: "x-api-key", CredentialURI: "ate-secret://k8s.io/default/ns/sec/a", PlaceholderEnv: "SCION_RUNTIME"},
				},
			}),
			wantSub: "SCION_",
		},
		{
			name: "trust-bundle placeholder_env rejected",
			cfg: validDual(config.V1SubstrateEgressRule{
				Hostnames: []string{"api.example.com"},
				ReplaceHeaders: []config.V1SubstrateCredentialHeader{
					{Header: "x-api-key", CredentialURI: "ate-secret://k8s.io/default/ns/sec/a", PlaceholderEnv: "REQUESTS_CA_BUNDLE"},
				},
			}),
			wantSub: "projected egress trust bundle",
		},
		{
			name: "hook-denied placeholder_env rejected",
			cfg: validDual(config.V1SubstrateEgressRule{
				Hostnames: []string{"api.example.com"},
				ReplaceHeaders: []config.V1SubstrateCredentialHeader{
					{Header: "x-api-key", CredentialURI: "ate-secret://k8s.io/default/ns/sec/a", PlaceholderEnv: "LD_PRELOAD"},
				},
			}),
			wantSub: "reserved runtime or hook-denied",
		},
		{
			name: "conflicting placeholder_value across rules rejected",
			cfg: validDual(
				config.V1SubstrateEgressRule{
					Hostnames: []string{"api.github.com"},
					ReplaceHeaders: []config.V1SubstrateCredentialHeader{
						{Header: "Authorization", CredentialURI: "ate-secret://k8s.io/default/ns/sec/a", PlaceholderEnv: "GITHUB_TOKEN", PlaceholderValue: "val-a"},
					},
				},
				config.V1SubstrateEgressRule{
					Hostnames: []string{"github.com"},
					ReplaceHeaders: []config.V1SubstrateCredentialHeader{
						{Header: "Authorization", CredentialURI: "ate-secret://k8s.io/default/ns/sec/a", PlaceholderEnv: "GITHUB_TOKEN", PlaceholderValue: "val-b"},
					},
				},
			),
			wantSub: "conflicting placeholder values",
		},
		{
			name: "out-of-range port rejected",
			cfg: validDual(config.V1SubstrateEgressRule{
				Hostnames: []string{"api.example.com"},
				Ports:     []int{0},
			}),
			wantSub: "out of range",
		},
	}

	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			err := Validate(tc.cfg)
			if err == nil {
				t.Fatalf("Validate(%s) = nil, want error containing %q", tc.name, tc.wantSub)
			}
			if !strings.Contains(err.Error(), tc.wantSub) {
				t.Errorf("Validate(%s) error = %q, want substring %q", tc.name, err.Error(), tc.wantSub)
			}
		})
	}
}

func TestValidateEgressRules_LimitsAndCoalescing(t *testing.T) {
	t.Run("single rule exceeding 256 hostnames rejected", func(t *testing.T) {
		hosts := make([]string, 257)
		for i := range hosts {
			hosts[i] = fmt.Sprintf("h%03d.example.com", i)
		}
		cfg := config.V1SubstrateConfig{
			EgressRules: []config.V1SubstrateEgressRule{
				{Hostnames: hosts, Protocol: EgressProtocolTLSPassthrough},
			},
		}
		if err := Validate(&cfg); err == nil || !strings.Contains(err.Error(), "256") {
			t.Fatalf("Validate() = %v, want error mentioning 256 hostnames limit", err)
		}
	})

	t.Run("150 separate two-port passthrough rules coalesce to 2 rules and pass", func(t *testing.T) {
		rules := make([]config.V1SubstrateEgressRule, 150)
		for i := range rules {
			rules[i] = config.V1SubstrateEgressRule{
				Hostnames: []string{fmt.Sprintf("svc%03d.example.com", i)},
				Protocol:  EgressProtocolTLSPassthrough,
				Ports:     []int{443, 8443},
			}
		}
		cfg := config.V1SubstrateConfig{EgressRules: rules}
		if err := Validate(&cfg); err != nil {
			t.Fatalf("Validate() = %v, want nil (150 rules coalesce to 2 buckets)", err)
		}
	})

	t.Run("257 distinct port buckets rejected", func(t *testing.T) {
		rules := make([]config.V1SubstrateEgressRule, 257)
		for i := range rules {
			rules[i] = config.V1SubstrateEgressRule{
				Hostnames: []string{"api.example.com"},
				Protocol:  EgressProtocolTLSPassthrough,
				Ports:     []int{1000 + i},
			}
		}
		cfg := config.V1SubstrateConfig{EgressRules: rules}
		if err := Validate(&cfg); err == nil || !strings.Contains(err.Error(), "256") {
			t.Fatalf("Validate() = %v, want error exceeding 256 coalesced rules", err)
		}
	})

	t.Run("ResolvedEgressTrustBundles returns canonical sorted order", func(t *testing.T) {
		got := ResolvedEgressTrustBundles(config.V1SubstrateConfig{
			EgressTrustBundles: []string{SystemRootsTrustBundle, EgressMITMTrustBundle},
		})
		want := []string{EgressMITMTrustBundle, SystemRootsTrustBundle}
		if !slices.Equal(got, want) {
			t.Errorf("ResolvedEgressTrustBundles() = %v, want canonical %v", got, want)
		}
	})
}

func TestValidate_TemplateGCSettings(t *testing.T) {
	for _, okCfg := range []*config.V1SubstrateConfig{
		{},
		{TemplateGCInterval: "0s", TemplateGCTTL: "0s", TemplateGCMaxCount: 0},
		{TemplateGCInterval: "1m", TemplateGCTTL: "1m", TemplateGCMaxCount: 1},
		{TemplateGCInterval: "15m", TemplateGCTTL: "24h", TemplateGCMaxCount: 5},
		{TemplateGCInterval: "1h30m", TemplateGCTTL: "48h", TemplateGCMaxCount: 1},
	} {
		if err := Validate(okCfg); err != nil {
			t.Errorf("Validate(%+v) = %v, want nil", okCfg, err)
		}
	}

	for _, tc := range []struct {
		name    string
		cfg     *config.V1SubstrateConfig
		wantSub string
	}{
		{"invalid interval", &config.V1SubstrateConfig{TemplateGCInterval: "not-a-duration"}, "template_gc_interval"},
		{"negative interval", &config.V1SubstrateConfig{TemplateGCInterval: "-5m"}, "template_gc_interval"},
		{"sub-minute interval 1ns", &config.V1SubstrateConfig{TemplateGCInterval: "1ns"}, "template_gc_interval"},
		{"sub-minute interval 1ms", &config.V1SubstrateConfig{TemplateGCInterval: "1ms"}, "template_gc_interval"},
		{"sub-minute interval 30s", &config.V1SubstrateConfig{TemplateGCInterval: "30s"}, "template_gc_interval"},
		{"sub-minute interval 59s", &config.V1SubstrateConfig{TemplateGCInterval: "59s"}, "template_gc_interval"},
		{"invalid ttl", &config.V1SubstrateConfig{TemplateGCTTL: "tomorrow"}, "template_gc_ttl"},
		{"negative ttl", &config.V1SubstrateConfig{TemplateGCTTL: "-1h"}, "template_gc_ttl"},
		{"negative max_count", &config.V1SubstrateConfig{TemplateGCMaxCount: -1}, "template_gc_max_count"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := Validate(tc.cfg)
			if err == nil || !strings.Contains(err.Error(), tc.wantSub) {
				t.Errorf("Validate(%+v) = %v, want error naming %q", tc.cfg, err, tc.wantSub)
			}
		})
	}
}
