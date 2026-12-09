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

package hub

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRedactAndBoundCommandOutput_Patterns(t *testing.T) {
	pemKey := "-----BEGIN RSA PRIVATE KEY-----\nMIIEpAIBAAKCAQEAtestkeydata12345\n-----END RSA PRIVATE KEY-----"
	ghp := "ghp_1234567890abcdef1234567890abcdef1234"
	gho := "gho_abcdef1234567890abcdef1234567890abcd"
	ghs := "ghs_9876543210fedcba9876543210fedcba9876"
	ghPat := "github_pat_11AAAAAA0123456789_abcdefghijklmnop"
	awsAKIA := "AKIAIOSFODNN7EXAMPLE"
	awsASIA := "ASIAIOSFODNN7EXAMPLE"
	googleTok := "ya29.a0AfH6SMB_example_google_oauth_token_12345"
	slackBot := "xoxb-1234567890-abcdefghij-secret"
	slackUser := "xoxp-1234567890-abcdefghij-secret"
	jwtTok := "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.dozjgNryP4J3jVmNHl0w5N_XgL0n3I9PlFUP0THsR8U"
	bearerTok := "super-secret-bearer-token-9999"

	input := strings.Join([]string{
		"ok line",
		pemKey,
		"github: " + ghp + " " + gho + " " + ghs + " " + ghPat,
		"aws: " + awsAKIA + " " + awsASIA,
		"gcp: " + googleTok,
		"slack: " + slackBot + " " + slackUser,
		"jwt: " + jwtTok,
		"Authorization: Bearer " + bearerTok,
		"DB_PASSWORD=my-db-pass",
		`api_secret: "quoted-secret-val"`,
		`{"access_token": "json-tok-val"}`,
	}, "\n")

	tail, count := redactAndBoundCommandOutput([]byte(input))
	assert.GreaterOrEqual(t, count, 14)
	assert.Contains(t, tail, "ok line")
	assert.Contains(t, tail, "[REDACTED]")
	assert.Contains(t, tail, "Authorization: Bearer [REDACTED]")
	assert.Contains(t, tail, "DB_PASSWORD=[REDACTED]")
	assert.Contains(t, tail, "api_secret: [REDACTED]")
	assert.Contains(t, tail, `"access_token": [REDACTED]`)

	for _, secret := range []string{
		"MIIEpAIBAAKCAQEAtestkeydata12345",
		ghp, gho, ghs, ghPat,
		awsAKIA, awsASIA,
		googleTok,
		slackBot, slackUser,
		jwtTok,
		bearerTok,
		"my-db-pass",
		"quoted-secret-val",
		"json-tok-val",
	} {
		assert.NotContains(t, tail, secret, "secret %q must be redacted", secret)
	}
}

func TestRedactAndBoundCommandOutput_TruncatedPEMAndNoDoubleCount(t *testing.T) {
	input := "GITHUB_TOKEN=ghp_1234567890abcdef1234567890abcdef1234\n" +
		"Authorization: Bearer eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxIn0.sig123456\n" +
		"-----BEGIN OPENSSH PRIVATE KEY-----\ntruncated-key-body-without-end"

	tail, count := redactAndBoundCommandOutput([]byte(input))
	assert.Equal(t, 3, count, "each secret should be counted once")
	assert.NotContains(t, tail, "ghp_")
	assert.NotContains(t, tail, "eyJ")
	assert.NotContains(t, tail, "truncated-key-body-without-end")
	assert.Contains(t, tail, "GITHUB_TOKEN=[REDACTED]")
	assert.Contains(t, tail, "Authorization: Bearer [REDACTED]")
}

func TestRedactAndBoundCommandOutput_UTF8BoundaryAndBoundarySecret(t *testing.T) {
	// Multi-byte UTF-8 rune ("é" = 2 bytes, "€" = 3 bytes, "🚀" = 4 bytes).
	// Place a secret straddling the 4096-byte boundary from the end so
	// redaction must happen BEFORE slicing.
	prefix := strings.Repeat("🚀", 1200) // 4800 bytes
	secret := "ghp_boundarysecret1234567890abcdef1234"
	suffix := strings.Repeat("€", 1360) // 4080 bytes -> secret sits just before/at the 4 KiB boundary
	raw := []byte(prefix + secret + suffix)

	tail, count := redactAndBoundCommandOutput(raw)
	require.Equal(t, 1, count)
	assert.LessOrEqual(t, len(tail), commandOutputShareMaxBytes)
	assert.True(t, utf8.ValidString(tail), "tail must be valid UTF-8")
	assert.NotContains(t, tail, "boundarysecret")
	assert.NotContains(t, tail, "ghp_")
	assert.True(t, strings.HasSuffix(tail, "€€€"), "tail should preserve the end of output")
}

func TestRedactAndBoundCommandOutput_LeadingKeyFragmentPGPAndCLIFlags(t *testing.T) {
	// 1. Tail capture starting mid-PEM key (END without BEGIN).
	leadingFrag := "AAAAB3NzaC1yc2EAAAADAQABAAABAQCheadcutbody\n-----END RSA PRIVATE KEY-----\nsafe trailing line"
	tail, count := redactAndBoundCommandOutput([]byte(leadingFrag))
	assert.Equal(t, 1, count)
	assert.NotContains(t, tail, "headcutbody")
	assert.NotContains(t, tail, "END RSA PRIVATE KEY")
	assert.Equal(t, "[REDACTED]\nsafe trailing line", tail)

	// 2. PGP private key block.
	pgp := "before\n-----BEGIN PGP PRIVATE KEY BLOCK-----\nlQOYBFtestpgpsecretbody\n-----END PGP PRIVATE KEY BLOCK-----\nafter"
	tail, count = redactAndBoundCommandOutput([]byte(pgp))
	assert.Equal(t, 1, count)
	assert.NotContains(t, tail, "lQOYBFtestpgpsecretbody")
	assert.Equal(t, "before\n[REDACTED]\nafter", tail)

	// 3. Space-separated CLI flags (--password, --token, --secret) and no Bearer double-count.
	cliInput := strings.Join([]string{
		"mysql -u root --password hunter2 --host db",
		`curl --api-token "tok-val-999" --client-secret mysec123`,
		"token: Bearer super-secret-bearer-token-9999",
	}, "\n")
	tail, count = redactAndBoundCommandOutput([]byte(cliInput))
	assert.Equal(t, 4, count, "expected 4 redactions (3 CLI flags + 1 Bearer, no double-count)")
	assert.Contains(t, tail, "--password [REDACTED] --host db")
	assert.Contains(t, tail, "--api-token [REDACTED] --client-secret [REDACTED]")
	assert.Contains(t, tail, "token: Bearer [REDACTED]")
	assert.NotContains(t, tail, "hunter2")
	assert.NotContains(t, tail, "tok-val-999")
	assert.NotContains(t, tail, "mysec123")
	assert.NotContains(t, tail, "super-secret-bearer-token-9999")
}

func TestRedactAndBoundCommandOutput_ANSIProviderKeysAndURLCreds(t *testing.T) {
	// ANSI colour codes wrapped around and inside a token must be stripped before matching.
	ansiTok := "\x1b[31mghp_\x1b[1m1234567890abcdef123456\x1b[0m"
	ghu := "ghu_1234567890abcdef1234567890abcdef1234"
	glpat := "glpat-abcdef1234567890XYZ"
	skKey := "sk-proj-abcdefghijklmnopqrstuvwxyz123456"
	aizaKey := "AIzaSyDaGmWKa4JsXZ-HjGw7ISLn_3namBGewQe"
	urlCred := "https://alice:superpass123@git.example.com/org/repo.git"

	input := strings.Join([]string{
		"colored: " + ansiTok,
		"ghu: " + ghu,
		"glpat: " + glpat,
		"openai: " + skKey,
		"google: " + aizaKey,
		"remote: " + urlCred,
		"STRIPE_API_KEY=raw_api_key_val_999",
		"CLOUD_ACCESS_KEY=raw_access_key_val_888",
	}, "\n")

	tail, count := redactAndBoundCommandOutput([]byte(input))
	assert.Equal(t, 8, count)
	assert.Contains(t, tail, "remote: https://[REDACTED]@git.example.com/org/repo.git")
	assert.Contains(t, tail, "STRIPE_API_KEY=[REDACTED]")
	assert.Contains(t, tail, "CLOUD_ACCESS_KEY=[REDACTED]")
	for _, secret := range []string{
		"1234567890abcdef123456",
		ghu, glpat, skKey, aizaKey,
		"superpass123",
		"raw_api_key_val_999",
		"raw_access_key_val_888",
	} {
		assert.NotContains(t, tail, secret, "secret %q must be redacted", secret)
	}
}

func TestRedactCommandOutput_URLUserInfo(t *testing.T) {
	tests := []struct {
		name      string
		in        string
		want      string
		wantCount int
	}{
		{
			name:      "empty",
			in:        "",
			want:      "",
			wantCount: 0,
		},
		{
			name:      "legitimate_url_preserved",
			in:        "fetching https://git.example.com/org/repo.git",
			want:      "fetching https://git.example.com/org/repo.git",
			wantCount: 0,
		},
		{
			name:      "ipv6_host_and_port_preserved",
			in:        "connecting to https://[::1]:8443/org/repo",
			want:      "connecting to https://[::1]:8443/org/repo",
			wantCount: 0,
		},
		{
			name:      "ipv6_host_with_userinfo",
			in:        "connecting to https://alice:FAKE_PASS_99@[::1]:8443/org/repo",
			want:      "connecting to https://[REDACTED]@[::1]:8443/org/repo",
			wantCount: 1,
		},
		{
			name:      "user_and_password",
			in:        "remote https://alice:FAKE_PASS_99@git.example.com/org/repo",
			want:      "remote https://[REDACTED]@git.example.com/org/repo",
			wantCount: 1,
		},
		{
			name:      "bare_token_userinfo",
			in:        "remote https://FAKE_TOKEN_99@git.example.com/org/repo",
			want:      "remote https://[REDACTED]@git.example.com/org/repo",
			wantCount: 1,
		},
		{
			name:      "slash_in_password",
			in:        "remote https://alice:FAKE/PASS99@git.example.com/org/repo",
			want:      "remote https://[REDACTED]",
			wantCount: 1,
		},
		{
			name:      "at_in_password",
			in:        "remote https://alice:FAKE@PASS99@git.example.com/org/repo",
			want:      "remote https://[REDACTED]@git.example.com/org/repo",
			wantCount: 1,
		},
		{
			name:      "at_and_slash_in_password",
			in:        "remote https://alice:FAKE@ss/PASS99@git.example.com/org/repo",
			want:      "remote https://[REDACTED]",
			wantCount: 1,
		},
		{
			name:      "question_mark_in_password_with_token_param",
			in:        "remote https://alice:FAKE_PASS?token=foo@git.example.com/org/repo",
			want:      "remote https://[REDACTED]",
			wantCount: 1,
		},
		{
			name:      "query_token_without_userinfo",
			in:        "curl https://git.example.com/org/repo?access_token=FAKE_QUERY_TOK",
			want:      "curl https://git.example.com/org/repo?access_token=[REDACTED]",
			wantCount: 1,
		},
		{
			name:      "fragment_token_without_userinfo",
			in:        "curl https://git.example.com/org/repo#access_token=FAKE_FRAG_TOK",
			want:      "curl https://git.example.com/org/repo#access_token=[REDACTED]",
			wantCount: 1,
		},
		{
			name:      "already_redacted_no_recount",
			in:        "remote https://[REDACTED]@git.example.com/org/repo",
			want:      "remote https://[REDACTED]@git.example.com/org/repo",
			wantCount: 0,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, count := redactCommandOutput(tc.in)
			assert.Equal(t, tc.want, got)
			assert.Equal(t, tc.wantCount, count)
		})
	}
}
