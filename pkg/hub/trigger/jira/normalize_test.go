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

func TestNormalize_UnsupportedEventAndSiteChecks(t *testing.T) {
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

	t.Run("empty ExpectedSiteHost fails closed and never produces Handled=true", func(t *testing.T) {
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
		res, err := Normalize(body, Options{Now: now})
		require.Error(t, err)
		assert.True(t, errors.Is(err, ErrMissingExpectedSiteHost))
		assert.False(t, res.Handled)
	})

	t.Run("non-https issue.self is rejected as site_mismatch", func(t *testing.T) {
		body := []byte(fmt.Sprintf(`{
			"webhookEvent": "jira:issue_created",
			"timestamp": %d,
			"issue": {
				"id": "10001",
				"key": "ENG-1",
				"self": "http://acme.atlassian.net/rest/api/3/issue/10001",
				"fields": {"summary": "Insecure self"}
			}
		}`, ts))
		res, err := Normalize(body, Options{
			Now:              now,
			ExpectedSiteHost: "acme.atlassian.net",
		})
		require.NoError(t, err)
		assert.False(t, res.Handled)
		assert.Equal(t, IgnoreReasonSiteMismatch, res.IgnoredReason)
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

func TestNormalize_TruncationAndHostileInputBounds(t *testing.T) {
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

	t.Run("hostile delivery ID is rejected with content-free ErrInvalidDeliveryID", func(t *testing.T) {
		raw := []byte(fmt.Sprintf(`{
			"webhookEvent": "jira:issue_created",
			"timestamp": %d,
			"issue": {"id": "10001", "key": "ENG-1", "self": "https://acme.atlassian.net/rest/api/3/issue/10001"}
		}`, ts))
		hugeDelivery := strings.Repeat("d", 50*1024)
		_, err := Normalize(raw, Options{
			Now:              now,
			ExpectedSiteHost: "acme.atlassian.net",
			DeliveryID:       hugeDelivery,
		})
		require.Error(t, err)
		assert.True(t, errors.Is(err, ErrInvalidDeliveryID))
		assert.NotContains(t, err.Error(), hugeDelivery[:32])
	})

	t.Run("hostile issue.id is rejected with content-free ErrInvalidIssueID", func(t *testing.T) {
		for _, badID := range []string{
			strings.Repeat("9", 100*1024),
			"ENG-42",
			"10001/../admin",
		} {
			raw, err := json.Marshal(map[string]any{
				"webhookEvent": EventIssueCreated,
				"timestamp":    ts,
				"issue": map[string]any{
					"id":   badID,
					"key":  "ENG-1",
					"self": "https://acme.atlassian.net/rest/api/3/issue/10001",
				},
			})
			require.NoError(t, err)
			_, err = Normalize(raw, Options{Now: now, ExpectedSiteHost: "acme.atlassian.net"})
			require.Error(t, err, "badID=%q should fail", badID[:min(len(badID), 20)])
			assert.True(t, errors.Is(err, ErrInvalidIssueID))
		}
	})

	t.Run("hostile oversized labels, status, self path, accountId, and retry stay strictly within all bounds", func(t *testing.T) {
		labels := make([]string, 2000)
		for i := range labels {
			labels[i] = fmt.Sprintf("lbl-%04d-%s", i, strings.Repeat("x", 200))
		}
		raw, err := json.Marshal(map[string]any{
			"webhookEvent": EventIssueCreated,
			"timestamp":    ts,
			"user": map[string]any{
				"accountId":   strings.Repeat("u", 100*1024),
				"displayName": strings.Repeat("n", 50*1024),
				"accountType": strings.Repeat("t", 10*1024),
			},
			"issue": map[string]any{
				"id":   "10042",
				"key":  "ENG-" + strings.Repeat("9", 10*1024),
				"self": "https://acme.atlassian.net/rest/api/3/issue/" + strings.Repeat("p", 100*1024),
				"fields": map[string]any{
					"summary": strings.Repeat("s", 10*1024),
					"status":  map[string]any{"id": strings.Repeat("1", 5000), "name": strings.Repeat("S", 50*1024)},
					"labels":  labels,
					"project": map[string]any{"id": "10000", "key": "ENG", "name": strings.Repeat("P", 10*1024)},
				},
			},
		})
		require.NoError(t, err)

		res, err := Normalize(raw, Options{
			Now:              now,
			ExpectedSiteHost: "acme.atlassian.net",
			CloudID:          "cloud-1",
			DeliveryID:       "deliv-hostile-1",
			Retry:            "not-a-number-or-huge",
		})
		require.NoError(t, err)
		assert.True(t, res.Handled)
		assert.True(t, res.Event.Truncated)

		attrsJSON, err := json.Marshal(res.Event.Attributes)
		require.NoError(t, err)
		listsJSON, err := json.Marshal(res.Event.Lists)
		require.NoError(t, err)

		assert.LessOrEqual(t, len(attrsJSON), DefaultMaxAttributesBytes)
		assert.LessOrEqual(t, len(listsJSON), DefaultMaxListsBytes)
		assert.LessOrEqual(t, len(res.Event.Subject), MaxSubjectBytes)
		assert.LessOrEqual(t, len(res.Event.DeliveryID), MaxDeliveryBytes)
		assert.LessOrEqual(t, len(res.Event.Payload), DefaultMaxPayloadBytes)
		assert.Equal(t, len(res.Event.Payload), res.Event.PayloadBytes)
		assert.True(t, json.Valid(res.Event.Payload))
		_, hasRetry := res.Event.Attributes["retry"]
		assert.False(t, hasRetry, "invalid retry header must be omitted")
	})

	t.Run("payload ceiling fails closed when maxPayloadBytes cannot fit minimal envelope", func(t *testing.T) {
		raw := []byte(fmt.Sprintf(`{
			"webhookEvent": "jira:issue_created",
			"timestamp": %d,
			"issue": {"id": "10001", "key": "ENG-1", "self": "https://acme.atlassian.net/rest/api/3/issue/10001"}
		}`, ts))
		_, err := Normalize(raw, Options{
			Now:              now,
			ExpectedSiteHost: "acme.atlassian.net",
			MaxPayloadBytes:  16,
		})
		require.Error(t, err)
		assert.True(t, errors.Is(err, ErrPayloadCeilingExceeded))
	})

	t.Run("attributes and lists ceilings fail closed on impossibly small ceilings", func(t *testing.T) {
		raw := []byte(fmt.Sprintf(`{
			"webhookEvent": "jira:issue_created",
			"timestamp": %d,
			"issue": {
				"id": "10001",
				"key": "ENG-1",
				"self": "https://acme.atlassian.net/rest/api/3/issue/10001",
				"fields": {"labels": ["alpha"], "project": {"id": "10000", "key": "ENG"}}
			}
		}`, ts))
		_, err := Normalize(raw, Options{
			Now:                now,
			ExpectedSiteHost:   "acme.atlassian.net",
			MaxAttributesBytes: 10,
		})
		require.Error(t, err)
		assert.True(t, errors.Is(err, ErrAttributesCeilingExceeded))

		_, err = Normalize(raw, Options{
			Now:              now,
			ExpectedSiteHost: "acme.atlassian.net",
			MaxListsBytes:    1,
		})
		require.Error(t, err)
		assert.True(t, errors.Is(err, ErrListsCeilingExceeded))
	})

	t.Run("angle-bracket 16 KiB comment body and description preserve text and author under payload bound", func(t *testing.T) {
		ltBody := strings.Repeat("<", DefaultMaxTextBytes)

		commentRaw, err := json.Marshal(map[string]any{
			"webhookEvent": EventCommentCreated,
			"timestamp":    ts,
			"comment": map[string]any{
				"id": "20050",
				"author": map[string]any{
					"accountId":   "acct-alice",
					"displayName": "Alice",
					"accountType": "atlassian",
				},
				"body": ltBody,
			},
			"issue": map[string]any{
				"id":   "10042",
				"key":  "ENG-42",
				"self": "https://acme.atlassian.net/rest/api/3/issue/10042",
				"fields": map[string]any{
					"summary": "Angle brackets",
					"project": map[string]any{"id": "10000", "key": "ENG"},
				},
			},
		})
		require.NoError(t, err)

		// Default 64 KiB cap preserves full 16 KiB text without HTML-escaping bloat.
		res, err := Normalize(commentRaw, Options{Now: now, ExpectedSiteHost: "acme.atlassian.net"})
		require.NoError(t, err)
		assert.True(t, res.Handled)
		assert.LessOrEqual(t, res.Event.PayloadBytes, DefaultMaxPayloadBytes)
		var decoded map[string]any
		require.NoError(t, json.Unmarshal(res.Event.Payload, &decoded))
		commentObj, ok := decoded["comment"].(map[string]any)
		require.True(t, ok)
		assert.NotEmpty(t, commentObj["body_text"])
		assert.NotNil(t, commentObj["author"])

		// Tight 4 KiB cap exercises Tier 1 shrinking: trims body_text rather than dropping it.
		resTight, err := Normalize(commentRaw, Options{
			Now:              now,
			ExpectedSiteHost: "acme.atlassian.net",
			MaxPayloadBytes:  4096,
		})
		require.NoError(t, err)
		assert.True(t, resTight.Handled)
		assert.True(t, resTight.Event.Truncated)
		assert.LessOrEqual(t, resTight.Event.PayloadBytes, 4096)
		var decodedTight map[string]any
		require.NoError(t, json.Unmarshal(resTight.Event.Payload, &decodedTight))
		commentTight, ok := decodedTight["comment"].(map[string]any)
		require.True(t, ok)
		assert.NotEmpty(t, commentTight["body_text"])
		assert.NotNil(t, commentTight["author"])

		// Same check for issue_created description.
		issueRaw, err := json.Marshal(map[string]any{
			"webhookEvent": EventIssueCreated,
			"timestamp":    ts,
			"user": map[string]any{
				"accountId":   "acct-alice",
				"displayName": "Alice",
				"accountType": "atlassian",
			},
			"issue": map[string]any{
				"id":   "10042",
				"key":  "ENG-42",
				"self": "https://acme.atlassian.net/rest/api/3/issue/10042",
				"fields": map[string]any{
					"summary":     "Angle brackets description",
					"description": ltBody,
					"project":     map[string]any{"id": "10000", "key": "ENG"},
				},
			},
		})
		require.NoError(t, err)

		resDesc, err := Normalize(issueRaw, Options{Now: now, ExpectedSiteHost: "acme.atlassian.net"})
		require.NoError(t, err)
		assert.True(t, resDesc.Handled)
		assert.LessOrEqual(t, resDesc.Event.PayloadBytes, DefaultMaxPayloadBytes)
		var decodedDesc map[string]any
		require.NoError(t, json.Unmarshal(resDesc.Event.Payload, &decodedDesc))
		assert.NotEmpty(t, decodedDesc["description_text"])

		resDescTight, err := Normalize(issueRaw, Options{
			Now:              now,
			ExpectedSiteHost: "acme.atlassian.net",
			MaxPayloadBytes:  4096,
		})
		require.NoError(t, err)
		assert.True(t, resDescTight.Handled)
		assert.True(t, resDescTight.Event.Truncated)
		assert.LessOrEqual(t, resDescTight.Event.PayloadBytes, 4096)
		var decodedDescTight map[string]any
		require.NoError(t, json.Unmarshal(resDescTight.Event.Payload, &decodedDescTight))
		assert.NotEmpty(t, decodedDescTight["description_text"])
	})

	t.Run("more than 100 distinct ADF mentions caps at 100 and oversized changelog label is capped at 128 bytes", func(t *testing.T) {
		mentionNodes := make([]any, 0, 120)
		for i := 0; i < 120; i++ {
			mentionNodes = append(mentionNodes, map[string]any{
				"type":  "mention",
				"attrs": map[string]any{"id": fmt.Sprintf("acct-%03d", i), "text": fmt.Sprintf("@U%d", i)},
			})
		}
		commentRaw, err := json.Marshal(map[string]any{
			"webhookEvent": EventCommentCreated,
			"timestamp":    ts,
			"comment": map[string]any{
				"id": "20060",
				"body": map[string]any{
					"version": 1,
					"type":    "doc",
					"content": []any{
						map[string]any{"type": "paragraph", "content": mentionNodes},
					},
				},
			},
			"issue": map[string]any{
				"id":   "10042",
				"key":  "ENG-42",
				"self": "https://acme.atlassian.net/rest/api/3/issue/10042",
				"fields": map[string]any{
					"project": map[string]any{"id": "10000", "key": "ENG"},
				},
			},
		})
		require.NoError(t, err)

		res, err := Normalize(commentRaw, Options{Now: now, ExpectedSiteHost: "acme.atlassian.net"})
		require.NoError(t, err)
		assert.True(t, res.Handled)
		assert.True(t, res.Event.Truncated)
		assert.Len(t, res.Event.Lists["mentions"], maxListItems)

		longLabel := strings.Repeat("z", 200)
		updateRaw, err := json.Marshal(map[string]any{
			"webhookEvent": EventIssueUpdated,
			"timestamp":    ts,
			"issue": map[string]any{
				"id":   "10042",
				"key":  "ENG-42",
				"self": "https://acme.atlassian.net/rest/api/3/issue/10042",
				"fields": map[string]any{
					"project": map[string]any{"id": "10000", "key": "ENG"},
				},
			},
			"changelog": map[string]any{
				"items": []any{
					map[string]any{
						"field":      "labels",
						"fieldId":    "labels",
						"fromString": "",
						"toString":   longLabel,
					},
				},
			},
		})
		require.NoError(t, err)

		resUpd, err := Normalize(updateRaw, Options{Now: now, ExpectedSiteHost: "acme.atlassian.net"})
		require.NoError(t, err)
		assert.True(t, resUpd.Handled)
		assert.True(t, resUpd.Event.Truncated)
		require.Len(t, resUpd.Event.Lists["labels_added"], 1)
		assert.Equal(t, maxListElementBytes, len(resUpd.Event.Lists["labels_added"][0]))
	})
}

func TestNormalize_ChangelogPrefersFieldID(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	ts := now.Add(-time.Minute).UnixMilli()

	// Custom fields whose display names collide with "status" and "labels" must
	// not be misread as system fields when fieldId distinguishes them.
	raw := []byte(fmt.Sprintf(`{
		"webhookEvent": "jira:issue_updated",
		"timestamp": %d,
		"user": {"accountId": "acct-1", "accountType": "atlassian"},
		"issue": {
			"id": "10001",
			"key": "ENG-1",
			"self": "https://acme.atlassian.net/rest/api/3/issue/10001",
			"fields": {"project": {"id": "10000", "key": "ENG"}}
		},
		"changelog": {
			"items": [
				{"field": "status", "fieldId": "customfield_10050", "fromString": "FakeOld", "toString": "FakeNew"},
				{"field": "labels", "fieldId": "customfield_10051", "fromString": "fake1", "toString": "fake2"},
				{"field": "Status Display", "fieldId": "status", "fromString": "To Do", "toString": "Done"}
			]
		}
	}`, ts))

	res, err := Normalize(raw, Options{Now: now, ExpectedSiteHost: "acme.atlassian.net"})
	require.NoError(t, err)
	assert.True(t, res.Handled)
	assert.Equal(t, "To Do", res.Event.Attributes["status_from"])
	assert.Equal(t, "Done", res.Event.Attributes["status_to"])
	assert.Empty(t, res.Event.Lists["labels_added"])
	assert.Empty(t, res.Event.Lists["labels_removed"])
	assert.Equal(t, []string{"customfield_10050", "customfield_10051", "status"}, res.Event.Lists["changed_fields"])
}

func TestNormalize_ASASelfActorEndToEnd(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	ts := now.Add(-time.Minute).UnixMilli()

	asaID := "712020:asa-scion-pool-1"
	asaSet := map[string]struct{}{asaID: {}}
	actorCheck := NewActorIdentity(asaID)

	rawASA := []byte(fmt.Sprintf(`{
		"webhookEvent": "comment_created",
		"timestamp": %d,
		"comment": {
			"id": "20099",
			"author": {
				"accountId": %q,
				"displayName": "Scion Pool ASA",
				"accountType": "app"
			},
			"body": "Automated status update from agent."
		},
		"issue": {
			"id": "10042",
			"key": "ENG-42",
			"self": "https://acme.atlassian.net/rest/api/3/issue/10042",
			"fields": {"project": {"id": "10000", "key": "ENG"}}
		}
	}`, ts, asaID))

	res, err := Normalize(rawASA, Options{
		Now:              now,
		ExpectedSiteHost: "acme.atlassian.net",
		CloudID:          "cloud-1",
	})
	require.NoError(t, err)
	require.True(t, res.Handled)
	assert.Equal(t, asaID, res.Actor.ID)
	assert.Equal(t, "app", res.Actor.Type)
	assert.True(t, res.IsSelfActor(asaSet))
	assert.True(t, actorCheck.IsSelf(context.Background(), res.Event.Sender))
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
		Resolve: func(context.Context) (map[string]struct{}, error) {
			return map[string]struct{}{"712020:dynamic-asa": {}}, nil
		},
	}
	assert.True(t, dynamicID.IsSelf(context.Background(), source.Principal{ID: "712020:dynamic-asa"}))
	assert.False(t, dynamicID.IsSelf(context.Background(), source.Principal{ID: "712020:asa-1"}))

	failingID := &ActorIdentity{
		Resolve: func(context.Context) (map[string]struct{}, error) {
			return nil, errors.New("store unavailable")
		},
	}
	assert.True(t, failingID.IsSelf(context.Background(), source.Principal{ID: "human-1"}), "Resolve error must fail closed (treat as self/drop)")

	var nilActor *ActorIdentity
	assert.False(t, nilActor.IsSelf(context.Background(), source.Principal{ID: "712020:asa-1"}))
}

func TestEventNormalizerAdapter(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	ts := now.Add(-time.Second).UnixMilli()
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
	}`, ts))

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

	// Site mismatch surfaces ErrSiteMismatch wrapping source.ErrSkip{Reason: "site_mismatch"}
	// with empty Event.SourceID so RouteDeps short-circuits without touching the DB.
	mismatchBody := []byte(fmt.Sprintf(`{
		"webhookEvent": "jira:issue_created",
		"timestamp": %d,
		"issue": {"id": "10001", "key": "ENG-10", "self": "https://other.atlassian.net/rest/api/3/issue/10001"}
	}`, ts))
	ev, err = n.Normalize(context.Background(), d, mismatchBody, source.Target{})
	require.Error(t, err)
	assert.False(t, ev.Handled)
	assert.Empty(t, ev.SourceID, "unhandled site_mismatch event must leave SourceID empty")
	assert.True(t, errors.Is(err, ErrSiteMismatch))
	var skipErr source.ErrSkip
	require.True(t, errors.As(err, &skipErr))
	assert.Equal(t, IgnoreReasonSiteMismatch, skipErr.Reason)

	// Missing issue.self also surfaces ErrSiteMismatch with empty Event.SourceID.
	missingSelfBody := []byte(fmt.Sprintf(`{
		"webhookEvent": "jira:issue_created",
		"timestamp": %d,
		"issue": {"id": "1"}
	}`, ts))
	ev, err = n.Normalize(context.Background(), d, missingSelfBody, source.Target{})
	require.Error(t, err)
	assert.False(t, ev.Handled)
	assert.Empty(t, ev.SourceID, "unhandled missing-self site_mismatch event must leave SourceID empty")
	assert.True(t, errors.Is(err, ErrSiteMismatch))

	// Non-https issue.self also surfaces ErrSiteMismatch with empty Event.SourceID.
	httpSelfBody := []byte(fmt.Sprintf(`{
		"webhookEvent": "jira:issue_created",
		"timestamp": %d,
		"issue": {"id": "1", "self": "http://acme.atlassian.net/rest/api/2/issue/1"}
	}`, ts))
	ev, err = n.Normalize(context.Background(), d, httpSelfBody, source.Target{})
	require.Error(t, err)
	assert.False(t, ev.Handled)
	assert.Empty(t, ev.SourceID, "unhandled non-https site_mismatch event must leave SourceID empty")
	assert.True(t, errors.Is(err, ErrSiteMismatch))

	// Unsupported event surfaces ErrUnsupportedEvent wrapping source.ErrSkip{Reason: "unsupported_event"}
	// with empty Event.SourceID.
	unsupportedBody := []byte(fmt.Sprintf(`{"webhookEvent": "worklog_created", "timestamp": %d}`, ts))
	ev, err = n.Normalize(context.Background(), d, unsupportedBody, source.Target{})
	require.Error(t, err)
	assert.False(t, ev.Handled)
	assert.Empty(t, ev.SourceID, "unhandled unsupported_event must leave SourceID empty")
	assert.True(t, errors.Is(err, ErrUnsupportedEvent))
	require.True(t, errors.As(err, &skipErr))
	assert.Equal(t, IgnoreReasonUnsupportedEvent, skipErr.Reason)

	_, err = n.Normalize(context.Background(), d, "wrong-type", source.Target{})
	assert.True(t, errors.Is(err, ErrUnsupportedPayload))
}

func TestStaleTimestampErrorTypeForLogClassification(t *testing.T) {
	assert.True(t, errors.Is(ErrTimestampTooOld, ErrStaleTimestamp))
	assert.True(t, errors.Is(ErrTimestampTooFarInFuture, ErrStaleTimestamp))
	assert.Equal(t, "jira.staleTimestampError", fmt.Sprintf("%T", ErrStaleTimestamp))
}
