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

package config

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

func TestNormalizeAllowedCloneHosts(t *testing.T) {
	t.Run("nil and empty return nil", func(t *testing.T) {
		got, err := NormalizeAllowedCloneHosts(nil)
		require.NoError(t, err)
		assert.Nil(t, got)

		got, err = NormalizeAllowedCloneHosts([]string{})
		require.NoError(t, err)
		assert.Nil(t, got)
	})

	t.Run("valid entries normalized and deduplicated", func(t *testing.T) {
		in := []string{
			"  GitHub.com  ",
			"github.com.",
			"github.com/",
			"GHE.Corp.Internal:8443",
			"github.com/My-Org/",
			"gitlab.com/Group/SubGroup",
			"10.0.0.5",
			"10.0.0.5:2222/Team",
			"[2001:0db8::1]",
			"[2001:db8::1]:2222/Org",
		}
		got, err := NormalizeAllowedCloneHosts(in)
		require.NoError(t, err)
		assert.Equal(t, []string{
			"github.com",
			"ghe.corp.internal:8443",
			"github.com/my-org",
			"gitlab.com/group/subgroup",
			"10.0.0.5",
			"10.0.0.5:2222/team",
			"[2001:db8::1]",
			"[2001:db8::1]:2222/org",
		}, got)
	})

	invalidCases := []struct {
		name  string
		entry string
	}{
		{"empty", ""},
		{"whitespace only", "   "},
		{"embedded space", "github.com /org"},
		{"control char", "github.com\n"},
		{"https scheme", "https://github.com"},
		{"ssh scheme", "ssh://github.com/org"},
		{"userinfo", "git@github.com"},
		{"wildcard subdomain", "*.github.com"},
		{"query string", "github.com/org?foo=bar"},
		{"fragment", "github.com/org#frag"},
		{"backslash", `github.com\org`},
		{"percent encoding", "github.com/org%2fname"},
		{"port zero", "github.com:0"},
		{"port too high", "github.com:65536"},
		{"port leading zero", "github.com:0443"},
		{"port non-numeric", "github.com:ssh"},
		{"empty port", "github.com:"},
		{"unbracketed ipv6", "2001:db8::1"},
		{"single-char host", "c"},
		{"leading dash host", "-github.com"},
		{"leading dot host", ".github.com"},
		{"double dot host", "github..com"},
		{"owner dot segment", "github.com/./org"},
		{"owner dotdot segment", "github.com/org/../other"},
		{"owner double slash", "github.com/org//sub"},
	}
	for _, tc := range invalidCases {
		t.Run("invalid_"+tc.name, func(t *testing.T) {
			_, err := NormalizeAllowedCloneHosts([]string{tc.entry})
			require.Error(t, err, "entry %q should fail validation", tc.entry)
			assert.Contains(t, err.Error(), AllowedCloneHostsKey+"[0]")
		})
	}
}

func TestCheckCloneHostAllowed_UnsetAllowsAll(t *testing.T) {
	urls := []string{
		"https://github.com/acme/repo.git",
		"https://evil.example.com/any/repo.git",
		"ssh://git@internal.corp:2222/team/repo.git",
		"git@gitlab.com:group/repo.git",
		"git://git.kernel.org/pub/scm/linux/kernel/git/torvalds/linux.git",
	}
	for _, u := range urls {
		assert.NoError(t, CheckCloneHostAllowed(u, nil), u)
		assert.NoError(t, CheckCloneHostAllowed(u, []string{}), u)
	}
}

func TestCheckCloneHostAllowed_HostAndURLForms(t *testing.T) {
	allowlist, err := NormalizeAllowedCloneHosts([]string{
		"github.com",
		"ghe.corp.internal:2222",
		"mirror.corp.internal:443",
		"[2001:db8::1]",
		"[2001:db8::2]:2222",
	})
	require.NoError(t, err)

	allowed := []string{
		"https://github.com/acme/repo.git",
		"https://GITHUB.COM/Acme/Repo.git",
		"https://github.com./acme/repo.git",
		"https://github.com:443/acme/repo.git",
		"https://user@github.com/acme/repo.git",
		"ssh://git@github.com/acme/repo.git",
		"ssh://git@github.com:22/acme/repo.git",
		"git@github.com:acme/repo.git",
		"git@GITHUB.COM:acme/repo.git",
		"git@github.com.:acme/repo.git",
		"git://github.com/acme/repo.git",
		"git://github.com:9418/acme/repo.git",
		"ssh://git@ghe.corp.internal:2222/team/repo.git",
		"https://mirror.corp.internal/team/repo.git",
		"https://mirror.corp.internal:443/team/repo.git",
		"https://[2001:0db8::1]/team/repo.git",
		"git@[2001:0db8::1]:team/repo.git",
		"ssh://git@[2001:0db8::2]:2222/team/repo.git",
	}
	for _, u := range allowed {
		assert.NoError(t, CheckCloneHostAllowed(u, allowlist), "expected allowed: %s", u)
	}

	refused := []struct {
		name         string
		url          string
		wantHost     string
		mustNotLease string
	}{
		{
			name:     "unlisted host",
			url:      "https://gitlab.com/acme/repo.git",
			wantHost: "gitlab.com",
		},
		{
			name:     "lookalike prefix hyphen",
			url:      "https://evil-github.com/acme/repo.git",
			wantHost: "evil-github.com",
		},
		{
			name:     "lookalike suffix domain",
			url:      "https://github.com.evil.com/acme/repo.git",
			wantHost: "github.com.evil.com",
		},
		{
			name:     "subdomain not matched by apex",
			url:      "https://sub.github.com/acme/repo.git",
			wantHost: "sub.github.com",
		},
		{
			name:         "userinfo confusion with allowed host",
			url:          "https://github.com@evil.com/acme/repo.git",
			wantHost:     "evil.com",
			mustNotLease: "github.com@",
		},
		{
			name:         "userinfo credentials not echoed",
			url:          "https://alice:super-secret-token@evil.example/acme/repo.git",
			wantHost:     "evil.example",
			mustNotLease: "super-secret-token",
		},
		{
			name:     "ambiguous multi-at https userinfo targeting allowed host",
			url:      "https://user@evil.example@github.com/acme/repo.git",
			wantHost: "",
		},
		{
			name:     "ambiguous multi-at https userinfo with password",
			url:      "https://user:pass@evil.example@github.com/acme/repo.git",
			wantHost: "",
		},
		{
			name:     "ambiguous percent-encoded at in https userinfo",
			url:      "https://user%40evil.example@github.com/acme/repo.git",
			wantHost: "",
		},
		{
			name:     "percent-encoded at in https host",
			url:      "https://github.com%40evil.example/acme/repo.git",
			wantHost: "",
		},
		{
			name:     "ambiguous multi-at ssh userinfo targeting allowed host",
			url:      "ssh://user@evil.example@github.com/acme/repo.git",
			wantHost: "",
		},
		{
			name:     "ambiguous percent-encoded at in ssh userinfo",
			url:      "ssh://user%40evil.example@github.com/acme/repo.git",
			wantHost: "",
		},
		{
			name:     "ambiguous multi-at scp userinfo targeting allowed host",
			url:      "git@evil.example@github.com:acme/repo.git",
			wantHost: "",
		},
		{
			name:     "ambiguous percent-encoded at in scp userinfo",
			url:      "git%40evil.example@github.com:acme/repo.git",
			wantHost: "",
		},
		{
			name:     "ambiguous multi-at git scheme userinfo",
			url:      "git://user@evil.example@github.com/acme/repo.git",
			wantHost: "",
		},
		{
			name:     "percent-encoded slash lowercase in ssh userinfo",
			url:      "ssh://evil.example%2f@github.com/acme/repo.git",
			wantHost: "",
		},
		{
			name:     "percent-encoded slash uppercase in ssh userinfo",
			url:      "ssh://evil.example%2F@github.com/acme/repo.git",
			wantHost: "",
		},
		{
			name:     "port plus percent-encoded slash in ssh userinfo",
			url:      "ssh://evil.example:2222%2f@github.com/acme/repo.git",
			wantHost: "",
		},
		{
			name:     "percent-encoded colon and slash in ssh userinfo",
			url:      "ssh://evil.example%3a2222%2f@github.com/acme/repo.git",
			wantHost: "",
		},
		{
			name:     "percent-encoded newline in ssh userinfo",
			url:      "ssh://evil.example%0a@github.com/acme/repo.git",
			wantHost: "",
		},
		{
			name:     "percent-encoded crlf in https userinfo",
			url:      "https://user%0d%0a@github.com/acme/repo.git",
			wantHost: "",
		},
		{
			name:     "percent-encoded null in https userinfo",
			url:      "https://user%00@github.com/acme/repo.git",
			wantHost: "",
		},
		{
			name:     "percent-encoded slash in git scheme userinfo",
			url:      "git://evil.example%2f@github.com/acme/repo.git",
			wantHost: "",
		},
		{
			name:     "percent-encoded backslash in https userinfo",
			url:      "https://evil.example%5c@github.com/acme/repo.git",
			wantHost: "",
		},
		{
			name:     "double-encoded at in https userinfo",
			url:      "https://user%2540evil.example@github.com/acme/repo.git",
			wantHost: "",
		},
		{
			name:     "percent-encoded char in scp userinfo",
			url:      "evil%2f@github.com:acme/repo.git",
			wantHost: "",
		},
		{
			name:     "space in authority",
			url:      "https://user name@github.com/acme/repo.git",
			wantHost: "",
		},
		{
			name:     "bare at with empty userinfo",
			url:      "https://@github.com/acme/repo.git",
			wantHost: "",
		},
		{
			name:     "empty username with password",
			url:      "https://:token@github.com/acme/repo.git",
			wantHost: "",
		},
		{
			name:     "extra colon in https userinfo",
			url:      "https://user:pass:extra@github.com/acme/repo.git",
			wantHost: "",
		},
		{
			name:     "colon in ssh userinfo",
			url:      "ssh://user:pass@github.com/acme/repo.git",
			wantHost: "",
		},
		{
			name:     "empty port in https authority",
			url:      "https://github.com:/acme/repo.git",
			wantHost: "",
		},
		{
			name:     "empty port in ssh authority",
			url:      "ssh://git@github.com:/acme/repo.git",
			wantHost: "",
		},
		{
			name:     "query in ssh authority targeting unlisted host",
			url:      "ssh://github.com?@evil.example/o/r",
			wantHost: "",
		},
		{
			name:     "fragment in ssh authority targeting unlisted host",
			url:      "ssh://github.com#@evil.example/o/r",
			wantHost: "",
		},
		{
			name:     "query with port in ssh authority targeting unlisted host",
			url:      "ssh://github.com?x@evil.example:2222/o/r",
			wantHost: "",
		},
		{
			name:     "fragment with port in ssh authority targeting unlisted host",
			url:      "ssh://github.com#x@evil.example:2222/o/r",
			wantHost: "",
		},
		{
			name:     "query in git authority targeting unlisted host",
			url:      "git://github.com?@evil.example/o/r",
			wantHost: "",
		},
		{
			name:     "fragment in git authority targeting unlisted host",
			url:      "git://github.com#@evil.example/o/r",
			wantHost: "",
		},
		{
			name:     "query in https URL refused",
			url:      "https://github.com/acme/repo.git?ref=main",
			wantHost: "",
		},
		{
			name:     "fragment in https URL refused",
			url:      "https://github.com/acme/repo.git#section",
			wantHost: "",
		},
		{
			name:     "userinfo in git scheme URL refused",
			url:      "git://reader@github.com/acme/repo.git",
			wantHost: "",
		},
		{
			name:     "trailing dot on IPv4 literal refused",
			url:      "https://10.0.0.5./acme/repo.git",
			wantHost: "",
		},
		{
			name:     "single-segment path refused",
			url:      "https://github.com/repo.git",
			wantHost: "",
		},
		{
			name:     "tilde home path segment refused",
			url:      "ssh://git@github.com/~alice/repo.git",
			wantHost: "",
		},
		{
			name:     "leading dash path segment refused",
			url:      "https://github.com/-acme/repo.git",
			wantHost: "",
		},
		{
			name:     "leading slash in scp path refused",
			url:      "git@github.com:/acme/repo.git",
			wantHost: "",
		},
		{
			name:     "double slash in path refused",
			url:      "https://github.com/acme//repo.git",
			wantHost: "",
		},
		{
			name:     "scp lookalike host",
			url:      "git@evil-github.com:acme/repo.git",
			wantHost: "evil-github.com",
		},
		{
			name:     "non-default https port on bare host entry",
			url:      "https://github.com:8443/acme/repo.git",
			wantHost: "github.com:8443",
		},
		{
			name:     "non-default ssh port on bare host entry",
			url:      "ssh://git@github.com:2222/acme/repo.git",
			wantHost: "github.com:2222",
		},
		{
			name:     "wrong port on explicit-port entry",
			url:      "ssh://git@ghe.corp.internal:22/team/repo.git",
			wantHost: "ghe.corp.internal",
		},
		{
			name:     "ssh rejected when entry pins port 443",
			url:      "ssh://git@mirror.corp.internal/team/repo.git",
			wantHost: "mirror.corp.internal",
		},
		{
			name:     "backslash authority confusion",
			url:      `https://github.com\@evil.com/acme/repo.git`,
			wantHost: "",
		},
		{
			name:     "uppercase scheme refused",
			url:      "HTTPS://github.com/acme/repo.git",
			wantHost: "",
		},
		{
			name:     "http scheme refused",
			url:      "http://github.com/acme/repo.git",
			wantHost: "",
		},
		{
			name:     "remote helper refused",
			url:      "ext::sh -c echo github.com/acme/repo",
			wantHost: "",
		},
	}
	for _, tc := range refused {
		t.Run(tc.name, func(t *testing.T) {
			err := CheckCloneHostAllowed(tc.url, allowlist)
			require.Error(t, err, "expected refused: %s", tc.url)
			assert.True(t, errors.Is(err, ErrCloneHostNotAllowed))
			if tc.wantHost != "" {
				if tc.wantHost != "" {
					assert.Contains(t, err.Error(), tc.wantHost)
				}
			}
			if tc.mustNotLease != "" {
				assert.NotContains(t, err.Error(), tc.mustNotLease)
			}
		})
	}
}

func TestCheckCloneHostAllowed_OwnerRestriction(t *testing.T) {
	allowlist, err := NormalizeAllowedCloneHosts([]string{
		"github.com/acme",
		"gitlab.com/corp/platform",
	})
	require.NoError(t, err)

	allowed := []string{
		"https://github.com/acme/widgets.git",
		"https://GITHUB.COM/ACME/Widgets",
		"git@github.com:acme/widgets.git",
		"ssh://git@github.com:22/acme/widgets.git",
		"https://gitlab.com/corp/platform/service.git",
		"https://gitlab.com/corp/platform/nested/service.git",
		"git@gitlab.com:corp/platform/service.git",
	}
	for _, u := range allowed {
		assert.NoError(t, CheckCloneHostAllowed(u, allowlist), "expected allowed: %s", u)
	}

	refused := []struct {
		name     string
		url      string
		wantHost string
	}{
		{"different owner", "https://github.com/other/widgets.git", "github.com"},
		{"owner prefix without segment boundary", "https://github.com/acme-evil/widgets.git", "github.com"},
		{"owner in repo position", "https://github.com/other/acme.git", "github.com"},
		{"root repo named like owner", "https://github.com/acme.git", ""},
		{"owner path only", "https://github.com/acme/", ""},
		{"scp different owner", "git@github.com:other/widgets.git", "github.com"},
		{"path traversal dotdot", "https://github.com/acme/../other/widgets.git", ""},
		{"encoded path traversal", "https://github.com/acme/%2e%2e/other/widgets.git", ""},
		{"encoded slash traversal", "https://github.com/acme/..%2fother/widgets.git", ""},
		{"ssh query path traversal", "ssh://git@github.com/acme/repo?/../other", ""},
		{"ssh fragment path traversal", "ssh://git@github.com/acme/repo#/../../other", ""},
		{"gitlab sibling subgroup", "https://gitlab.com/corp/platform-other/service.git", "gitlab.com"},
		{"gitlab parent group only", "https://gitlab.com/corp/service.git", "gitlab.com"},
	}
	for _, tc := range refused {
		t.Run(tc.name, func(t *testing.T) {
			err := CheckCloneHostAllowed(tc.url, allowlist)
			require.Error(t, err, "expected refused: %s", tc.url)
			assert.True(t, errors.Is(err, ErrCloneHostNotAllowed))
			if tc.wantHost != "" {
				assert.Contains(t, err.Error(), tc.wantHost)
			}
		})
	}
}

func TestAllowedCloneHosts_YAMLConfigRoundTrip(t *testing.T) {
	var v1 V1ServerConfig
	raw := "hub:\n  allowed_clone_hosts:\n    - github.com/acme\n    - ghe.corp.internal:8443\n"
	require.NoError(t, yaml.Unmarshal([]byte(raw), &v1))
	require.NotNil(t, v1.Hub)
	assert.Equal(t, []string{"github.com/acme", "ghe.corp.internal:8443"}, v1.Hub.AllowedCloneHosts)
}
