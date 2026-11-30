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

package jira

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger/source"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCheckFreshnessAndEnvelopeBoundaries(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	makeBody := func(event string, ts int64) []byte {
		return []byte(fmt.Sprintf(`{"webhookEvent":%q,"timestamp":%d}`, event, ts))
	}

	t.Run("exact past boundary (6h) is fresh; 6h + 1ms is stale", func(t *testing.T) {
		exactPast := now.Add(-MaxPastAge).UnixMilli()
		env, err := ParseEnvelope(makeBody(EventIssueCreated, exactPast), now)
		require.NoError(t, err)
		assert.True(t, env.Supported)
		assert.Equal(t, now.Add(-MaxPastAge), env.OccurredAt)

		tooOld := now.Add(-MaxPastAge - time.Millisecond).UnixMilli()
		_, err = ParseEnvelope(makeBody(EventIssueCreated, tooOld), now)
		require.Error(t, err)
		assert.True(t, errors.Is(err, ErrStaleTimestamp))
		assert.True(t, errors.Is(err, ErrTimestampTooOld))
		assert.False(t, errors.Is(err, ErrTimestampTooFarInFuture))
	})

	t.Run("exact future boundary (5m) is fresh; 5m + 1ms is rejected", func(t *testing.T) {
		exactFuture := now.Add(MaxFutureSkew).UnixMilli()
		env, err := ParseEnvelope(makeBody(EventIssueCreated, exactFuture), now)
		require.NoError(t, err)
		assert.True(t, env.Supported)

		tooFuture := now.Add(MaxFutureSkew + time.Millisecond).UnixMilli()
		_, err = ParseEnvelope(makeBody(EventIssueCreated, tooFuture), now)
		require.Error(t, err)
		assert.True(t, errors.Is(err, ErrStaleTimestamp))
		assert.True(t, errors.Is(err, ErrTimestampTooFarInFuture))
		assert.False(t, errors.Is(err, ErrTimestampTooOld))
	})

	t.Run("missing clock fails closed", func(t *testing.T) {
		_, err := ParseEnvelope(makeBody(EventIssueCreated, now.UnixMilli()), time.Time{})
		require.Error(t, err)
		assert.True(t, errors.Is(err, ErrMissingClock))

		_, err = Normalize(makeBody(EventIssueCreated, now.UnixMilli()), Options{})
		require.Error(t, err)
		assert.True(t, errors.Is(err, ErrMissingClock))
	})

	t.Run("malformed JSON, trailing data, NUL byte, non-object", func(t *testing.T) {
		bad := [][]byte{
			{},
			[]byte("not json"),
			[]byte("[]"),
			[]byte(`{"webhookEvent":"jira:issue_created","timestamp":1} {"extra":true}`),
			[]byte("{\"webhookEvent\":\"jira:issue_created\",\"timestamp\":1}\x00"),
			{0xff, 0xfe, 0xfd},
		}
		for _, b := range bad {
			_, err := ParseEnvelope(b, now)
			require.Error(t, err)
			assert.True(t, errors.Is(err, ErrInvalidPayload))
		}
	})

	t.Run("missing webhookEvent or invalid timestamp", func(t *testing.T) {
		_, err := ParseEnvelope([]byte(`{"timestamp":1780315200000}`), now)
		assert.True(t, errors.Is(err, ErrMissingWebhookEvent))

		for _, body := range []string{
			`{"webhookEvent":"jira:issue_created"}`,
			`{"webhookEvent":"jira:issue_created","timestamp":"1780315200000"}`,
			`{"webhookEvent":"jira:issue_created","timestamp":1780315200000.5}`,
			`{"webhookEvent":"jira:issue_created","timestamp":0}`,
			`{"webhookEvent":"jira:issue_created","timestamp":-100}`,
		} {
			_, err := ParseEnvelope([]byte(body), now)
			assert.True(t, errors.Is(err, ErrMissingTimestamp), "body=%s got=%v", body, err)
		}
	})
}

func TestNormalize_UnsupportedEventAndSiteMismatch(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	ts := now.Add(-time.Minute).UnixMilli()

	t.Run("unsupported event returns Handled=false with nil error", func(t *testing.T) {
		body := []byte(fmt.Sprintf(`{"webhookEvent":"comment_deleted","timestamp":%d,"issue":{"id":"10001"}}`, ts))
		res, err := Normalize(body, Options{
			Now:              now,
			ExpectedSiteHost: "acme.atlassian.net",
			CloudID:          "cloud-uuid-1",
		})
		require.NoError(t, err)
		assert.False(t, res.Handled)
		assert.False(t, res.Event.Handled)
		assert.Equal(t, IgnoreReasonUnsupportedEvent, res.IgnoredReason)
		assert.Equal(t, "comment_deleted", res.WebhookEvent)
	})

	t.Run("site mismatch returns Handled=false with IgnoreReasonSiteMismatch and no panic", func(t *testing.T) {
		body := []byte(fmt.Sprintf(`{
			"webhookEvent": "jira:issue_created",
			"timestamp": %d,
			"issue": {
				"id": "10001",
				"key": "ENG-1",
				"self": "https://evil.atlassian.net/rest/api/3/issue/10001",
				"fields": {"summary": "Spoofed"}
			}
		}`, ts))
		res, err := Normalize(body, Options{
			Now:              now,
			ExpectedSiteHost: "https://acme.atlassian.net",
			CloudID:          "cloud-uuid-1",
		})
		require.NoError(t, err)
		assert.False(t, res.Handled)
		assert.Equal(t, IgnoreReasonSiteMismatch, res.IgnoredReason)
		assert.Equal(t, "evil.atlassian.net", res.SiteHost)
	})

	t.Run("missing issue.self when ExpectedSiteHost is set returns site_mismatch", func(t *testing.T) {
		body := []byte(fmt.Sprintf(`{
			"webhookEvent": "jira:issue_created",
			"timestamp": %d,
			"issue": {"id": "10001", "key": "ENG-1"}
		}`, ts))
		res, err := Normalize(body, Options{
			Now:              now,
			ExpectedSiteHost: "acme.atlassian.net",
		})
		require.NoError(t, err)
		assert.False(t, res.Handled)
		assert.Equal(t, IgnoreReasonSiteMismatch, res.IgnoredReason)
	})

	t.Run("case-insensitive host match with explicit https:// and default port", func(t *testing.T) {
		body := []byte(fmt.Sprintf(`{
			"webhookEvent": "jira:issue_deleted",
			"timestamp": %d,
			"issue": {
				"id": "10001",
				"key": "ENG-1",
				"self": "https://ACME.Atlassian.Net:443/rest/api/3/issue/10001",
				"fields": {"project": {"id": "10000", "key": "ENG"}}
			}
		}`, ts))
		res, err := Normalize(body, Options{
			Now:              now,
			ExpectedSiteHost: "https://acme.atlassian.net/",
		})
		require.NoError(t, err)
		assert.True(t, res.Handled)
		assert.Equal(t, "acme.atlassian.net", res.SiteHost)
	})
}

func TestNormalize_TruncationBounds(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	ts := now.Add(-time.Minute).UnixMilli()

	t.Run("summary truncated to 256 runes UTF-8 safely", func(t *testing.T) {
		longSummary := strings.Repeat("🔥", 300)
		raw, err := json.Marshal(map[string]any{
			"webhookEvent": EventIssueCreated,
			"timestamp":    ts,
			"issue": map[string]any{
				"id":   "10001",
				"key":  "ENG-1",
				"self": "https://acme.atlassian.net/rest/api/3/issue/10001",
				"fields": map[string]any{
					"summary": longSummary,
					"project": map[string]any{"id": "10000", "key": "ENG"},
				},
			},
		})
		require.NoError(t, err)

		res, err := Normalize(raw, Options{Now: now, ExpectedSiteHost: "acme.atlassian.net"})
		require.NoError(t, err)
		assert.True(t, res.Handled)
		assert.True(t, res.Event.Truncated)
		assert.Equal(t, DefaultMaxSummaryRunes, utf8.RuneCountInString(res.Event.Attributes["summary"]))
		assert.True(t, utf8.ValidString(res.Event.Attributes["summary"]))
	})

	t.Run("payload shrunk to stay within 64 KiB with Truncated=true", func(t *testing.T) {
		items := make([]map[string]any, 50)
		for i := range items {
			items[i] = map[string]any{
				"field":      fmt.Sprintf("customfield_%d", i),
				"fromString": strings.Repeat("a", 1500),
				"toString":   strings.Repeat("b", 1500),
			}
		}
		raw, err := json.Marshal(map[string]any{
			"webhookEvent": EventIssueUpdated,
			"timestamp":    ts,
			"issue": map[string]any{
				"id":   "10002",
				"key":  "ENG-2",
				"self": "https://acme.atlassian.net/rest/api/3/issue/10002",
				"fields": map[string]any{
					"summary": "Huge changelog",
					"project": map[string]any{"id": "10000", "key": "ENG"},
				},
			},
			"changelog": map[string]any{"items": items},
		})
		require.NoError(t, err)

		res, err := Normalize(raw, Options{Now: now, ExpectedSiteHost: "acme.atlassian.net"})
		require.NoError(t, err)
		assert.True(t, res.Handled)
		assert.True(t, res.Event.Truncated)
		assert.LessOrEqual(t, len(res.Event.Payload), DefaultMaxPayloadBytes)
		assert.Equal(t, len(res.Event.Payload), res.Event.PayloadBytes)
		assert.True(t, json.Valid(res.Event.Payload))
	})
}

func TestActorIdentityAndSelfActor(t *testing.T) {
	asaSet := map[string]struct{}{
		"712020:asa-1": {},
		"712020:asa-2": {},
	}

	assert.True(t, IsSelfActor("712020:asa-1", asaSet))
	assert.True(t, IsSelfActor(" 712020:asa-2 ", asaSet))
	assert.False(t, IsSelfActor("5b10ac8d82e05b22cc7d4ef5", asaSet))
	assert.False(t, IsSelfActor("", asaSet))
	assert.False(t, IsSelfActor("712020:asa-1", nil))

	staticID := NewActorIdentity("712020:asa-1", "", "712020:asa-2")
	assert.True(t, staticID.IsSelf(context.Background(), source.Principal{ID: "712020:asa-1", Type: "app"}))
	assert.False(t, staticID.IsSelf(context.Background(), source.Principal{ID: "human-1", Type: "atlassian"}))

	dynamicID := &ActorIdentity{
		Resolve: func(context.Context) map[string]struct{} {
			return map[string]struct{}{"712020:dynamic-asa": {}}
		},
	}
	assert.True(t, dynamicID.IsSelf(context.Background(), source.Principal{ID: "712020:dynamic-asa"}))
	assert.False(t, dynamicID.IsSelf(context.Background(), source.Principal{ID: "712020:asa-1"}))

	var nilActor *ActorIdentity
	assert.False(t, nilActor.IsSelf(context.Background(), source.Principal{ID: "712020:asa-1"}))

	res := Result{Actor: source.Principal{ID: "712020:asa-1"}}
	assert.True(t, res.IsSelfActor(asaSet))
}

func TestEventNormalizerAdapter(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	body := []byte(fmt.Sprintf(`{
		"webhookEvent": "jira:issue_created",
		"timestamp": %d,
		"user": {"accountId": "acct-1", "displayName": "Alice", "accountType": "atlassian"},
		"issue": {
			"id": "10001",
			"key": "ENG-10",
			"self": "https://acme.atlassian.net/rest/api/3/issue/10001",
			"fields": {
				"summary": "Adapter test",
				"project": {"id": "10000", "key": "ENG"}
			}
		}
	}`, now.Add(-time.Second).UnixMilli()))

	n := &EventNormalizer{
		Options: Options{
			ExpectedSiteHost: "acme.atlassian.net",
			CloudID:          "cloud-123",
		},
	}
	d := source.Delivery{
		ID:         "deliv-abc",
		ReceivedAt: now,
		Headers: map[string]string{
			HeaderWebhookIdentifier: "DELIV-ABC",
			HeaderWebhookRetry:      "1",
		},
	}

	ev, err := n.Normalize(context.Background(), d, body, source.Target{})
	require.NoError(t, err)
	assert.True(t, ev.Handled)
	assert.Equal(t, TypeIssueCreated, ev.Type)
	assert.Equal(t, "issue/10001", ev.Subject)
	assert.Equal(t, "jira:deliv-abc", ev.DedupKey)
	assert.Equal(t, "1", ev.Attributes["retry"])
	assert.Equal(t, "cloud-123", ev.SourceID)

	_, err = n.Normalize(context.Background(), d, "wrong-type", source.Target{})
	assert.True(t, errors.Is(err, ErrUnsupportedPayload))
}
