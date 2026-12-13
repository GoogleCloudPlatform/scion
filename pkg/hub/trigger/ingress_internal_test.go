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

package trigger

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func TestWebhookDedupKey(t *testing.T) {
	epHubToken := &store.WebhookEndpoint{AuthMode: store.WebhookAuthModeHubToken}
	epHMAC := &store.WebhookEndpoint{AuthMode: store.WebhookAuthModeHMAC}
	epDefault := &store.WebhookEndpoint{}

	authA := HubTokenAuthResult{Authenticated: true, Allowed: true, Sender: "user:alice"}
	authB := HubTokenAuthResult{Authenticated: true, Allowed: true, Sender: "agent:bot-1"}

	t.Run("hub_token scopes by authenticated sender with unit separator", func(t *testing.T) {
		keyA := webhookDedupKey(epHubToken, authA, "deliv-1")
		keyB := webhookDedupKey(epHubToken, authB, "deliv-1")
		assert.Equal(t, "user:alice\x1fdeliv-1", keyA)
		assert.Equal(t, "agent:bot-1\x1fdeliv-1", keyB)
		assert.NotEqual(t, keyA, keyB)
	})

	t.Run("non-hub_token auth modes return delivery byte-identical", func(t *testing.T) {
		assert.Equal(t, "deliv-1", webhookDedupKey(epHMAC, authA, "deliv-1"))
		assert.Equal(t, "deliv-1", webhookDedupKey(epDefault, authA, "deliv-1"))
		assert.Equal(t, "deliv-1", webhookDedupKey(nil, authA, "deliv-1"))
	})

	t.Run("empty delivery returns empty key", func(t *testing.T) {
		assert.Empty(t, webhookDedupKey(epHubToken, authA, ""))
		assert.Empty(t, webhookDedupKey(epHMAC, authA, ""))
	})

	t.Run("control characters in delivery or sender are rejected by helper and header validation", func(t *testing.T) {
		assert.Empty(t, webhookDedupKey(epHubToken, authA, "bad\x1fdeliv"))
		assert.Empty(t, webhookDedupKey(epHubToken, authA, "bad\x00deliv"))
		assert.Empty(t, webhookDedupKey(epHubToken, authA, "bad\ndeliv"))
		assert.Empty(t, webhookDedupKey(epHubToken, HubTokenAuthResult{Sender: "user:a\x1fb"}, "deliv-1"))
		assert.Empty(t, webhookDedupKey(epHubToken, HubTokenAuthResult{Sender: "user:a\x00b"}, "deliv-1"))

		for _, bad := range []string{"bad\x1fdeliv", "bad\x00deliv", "bad\ndeliv"} {
			hdr := http.Header{}
			hdr.Set(HeaderDelivery, bad)
			err := validateSignedRoutingHeaders(hdr, bad, "", "")
			require.Error(t, err, "header validation must reject control character in %q", bad)
		}
	})
}
