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

package cmd

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
)

func TestBuildWebhookSampleCurl_ParityAndVerifierRoundTrip(t *testing.T) {
	sampleBytes, err := os.ReadFile(filepath.Join("..", "pkg", "hub", "trigger", "testdata", "webhook-sample-curl-snippets.json"))
	require.NoError(t, err)
	var sampleFixture struct {
		URL      string              `json:"url"`
		Snippets map[string][]string `json:"snippets"`
	}
	require.NoError(t, json.Unmarshal(sampleBytes, &sampleFixture))

	senderBytes, err := os.ReadFile(filepath.Join("..", "pkg", "hub", "trigger", "testdata", "webhook-sender-snippets.json"))
	require.NoError(t, err)
	var senderFixture struct {
		URL      string              `json:"url"`
		Secret   string              `json:"secret"`
		Snippets map[string][]string `json:"snippets"`
	}
	require.NoError(t, json.Unmarshal(senderBytes, &senderFixture))

	// 1. CLI builder matches shared sample-curl fixture byte-for-byte for all 4 modes.
	cases := []struct {
		key      string
		authMode string
		sigMode  string
	}{
		{key: "scion_v1", authMode: "hmac", sigMode: "scion_v1"},
		{key: "github_v1", authMode: "hmac", sigMode: "github_v1"},
		{key: "stripe_v1", authMode: "hmac", sigMode: "stripe_v1"},
		{key: "hub_token", authMode: "hub_token", sigMode: "scion_v1"},
	}
	require.Len(t, sampleFixture.Snippets, len(cases))

	for _, tc := range cases {
		want := strings.Join(sampleFixture.Snippets[tc.key], "\n")
		got := buildWebhookSampleCurl(tc.authMode, tc.sigMode, sampleFixture.URL)
		assert.Equal(t, want, got, "CLI buildWebhookSampleCurl mismatch for mode %s", tc.key)
		assert.NotContains(t, got, "whsec_", "sample curl must never contain a secret")
		assert.NotContains(t, got, senderFixture.Secret, "sample curl must never embed a literal secret")
	}

	// 2. Every HMAC sample snippet equals the creation snippet modulo $SECRET.
	for _, mode := range []string{"scion_v1", "github_v1", "stripe_v1"} {
		creationLines := senderFixture.Snippets[mode]
		sampleLines := sampleFixture.Snippets[mode]
		// Creation has [HOOK_URL, SECRET="<one-time-secret>", rest...];
		// Sample has [# export SECRET="<your-signing-secret>", HOOK_URL, rest...].
		require.Equal(t, `# export SECRET="<your-signing-secret>"`, sampleLines[0])
		require.Equal(t, creationLines[0], sampleLines[1])
		assert.Equal(t, creationLines[2:], sampleLines[2:],
			"sample curl for %s must equal creation snippet modulo $SECRET", mode)
	}

	// 3. Round-trip every HMAC mode's openssl signing line through the real production verifiers.
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not available")
	}
	if _, err := exec.LookPath("openssl"); err != nil {
		t.Skip("openssl not available")
	}
	if _, err := exec.LookPath("awk"); err != nil {
		t.Skip("awk not available")
	}

	sigLineRe := regexp.MustCompile(`^(SIG="\$\([^\n]*openssl[^\n]*\)")$`)
	runSig := func(mode string, env []string) string {
		t.Helper()
		var sigLine string
		for _, line := range sampleFixture.Snippets[mode] {
			if m := sigLineRe.FindStringSubmatch(line); len(m) == 2 {
				sigLine = m[1]
				break
			}
		}
		require.NotEmpty(t, sigLine, "missing SIG= line for %s", mode)
		c := exec.Command("bash", "-c", sigLine+"\nprintf '%s' \"$SIG\"")
		c.Env = append(os.Environ(), env...)
		out, err := c.CombinedOutput()
		require.NoError(t, err, "openssl failed for %s: %s", mode, string(out))
		return strings.TrimSpace(string(out))
	}

	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	ts := strconv.FormatInt(now.Unix(), 10)
	secret := "test-sample-curl-secret-9790"
	delivery := "9E9EC071-E9D4-47F0-9629-A3D2AD96424C"

	// scion_v1
	scionBody := `{"status":"ok","commit":"abc1234"}`
	scionSig := runSig("scion_v1", []string{
		"SECRET=" + secret, "TS=" + ts, "DELIVERY=" + delivery, "EVENT=", "SUBJECT=", "BODY=" + scionBody,
	})
	scionReq := httptest.NewRequest(http.MethodPost, "/api/v1/hooks/550e8400-e29b-41d4-a716-446655440000", strings.NewReader(scionBody))
	scionReq.Header.Set("Content-Type", "application/json")
	scionReq.Header.Set(trigger.HeaderSignature, "t="+ts+",v1="+scionSig)
	scionReq.Header.Set(trigger.HeaderDelivery, delivery)
	vScion := &trigger.ScionV1Verifier{Now: now, ReplayWindow: trigger.ReplayWindow}
	require.NoError(t, vScion.Precheck(scionReq))
	_, err = vScion.Verify(scionReq, []byte(scionBody), []string{secret})
	assert.NoError(t, err, "scion_v1 sample curl signature must verify")

	// github_v1
	ghBody := `{"action":"opened","repository":{"full_name":"org/repo"}}`
	ghSig := runSig("github_v1", []string{"SECRET=" + secret, "BODY=" + ghBody})
	ghReq := httptest.NewRequest(http.MethodPost, "/api/v1/hooks/550e8400-e29b-41d4-a716-446655440000", strings.NewReader(ghBody))
	ghReq.Header.Set("Content-Type", "application/json")
	ghReq.Header.Set("X-Hub-Signature-256", "sha256="+ghSig)
	ghReq.Header.Set("X-GitHub-Event", "issues")
	ghReq.Header.Set("X-GitHub-Delivery", delivery)
	vGH := &trigger.GitHubV1Verifier{}
	require.NoError(t, vGH.Precheck(ghReq))
	_, err = vGH.Verify(ghReq, []byte(ghBody), []string{secret})
	assert.NoError(t, err, "github_v1 sample curl signature must verify")

	// stripe_v1
	stripeBody := `{"id":"evt_123","type":"invoice.payment_succeeded","data":{"object":{"id":"in_456"}}}`
	stripeSig := runSig("stripe_v1", []string{"SECRET=" + secret, "TS=" + ts, "BODY=" + stripeBody})
	stripeReq := httptest.NewRequest(http.MethodPost, "/api/v1/hooks/550e8400-e29b-41d4-a716-446655440000", strings.NewReader(stripeBody))
	stripeReq.Header.Set("Content-Type", "application/json")
	stripeReq.Header.Set("Stripe-Signature", "t="+ts+",v1="+stripeSig)
	vStripe := &trigger.StripeV1Verifier{Now: now, ReplayWindow: trigger.ReplayWindow}
	require.NoError(t, vStripe.Precheck(stripeReq))
	_, err = vStripe.Verify(stripeReq, []byte(stripeBody), []string{secret})
	assert.NoError(t, err, "stripe_v1 sample curl signature must verify")
}

func TestTriggerWebhookGet_PrintsSampleCurl(t *testing.T) {
	ep := &hubclient.WebhookEndpoint{
		ID:            "ep-get-1",
		ProjectID:     "proj-1",
		Name:          "deploy-hook",
		Status:        "active",
		URL:           "https://hub.example.com/api/v1/hooks/ep-get-1",
		AuthMode:      "hmac",
		SignatureMode: "scion_v1",
		SecretVersion: 2,
		CreatedAt:     time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC),
	}
	out := captureStdout(t, func() {
		printWebhookEndpointDetail(ep)
	})
	assert.Contains(t, out, "Sample curl:")
	assert.Contains(t, out, `# export SECRET="<your-signing-secret>"`)
	assert.Contains(t, out, `HOOK_URL="https://hub.example.com/api/v1/hooks/ep-get-1"`)
	assert.Contains(t, out, `X-Scion-Signature: t=${TS},v1=${SIG}`)
}

func TestBuildWebhookSampleCurl_EscapesHookURL(t *testing.T) {
	tricky := "https://hub.example.com/hooks/a\"$(id)`uname`\\b"
	wantLine := `HOOK_URL="https://hub.example.com/hooks/a\"\$(id)\` + "`uname\\" + "`\\\\b\""

	for _, tc := range []struct {
		auth string
		sig  string
	}{
		{"hmac", "scion_v1"},
		{"hmac", "github_v1"},
		{"hmac", "stripe_v1"},
		{"hub_token", "scion_v1"},
	} {
		out := buildWebhookSampleCurl(tc.auth, tc.sig, tricky)
		lines := strings.Split(out, "\n")
		require.GreaterOrEqual(t, len(lines), 2)
		assert.Equal(t, wantLine, lines[1], "mode %s/%s must shell-escape HOOK_URL", tc.auth, tc.sig)
	}

	if _, err := exec.LookPath("bash"); err == nil {
		c := exec.Command("bash", "-c", wantLine+"\nprintf '%s' \"$HOOK_URL\"")
		got, err := c.CombinedOutput()
		require.NoError(t, err, string(got))
		assert.Equal(t, tricky, string(got))
	}
}
