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
	"bytes"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var update = flag.Bool("update", false, "rewrite the golden files under testdata")

type goldenSnapshot struct {
	Handled                  bool                `json:"handled"`
	IgnoredReason            string              `json:"ignored_reason,omitempty"`
	WebhookEvent             string              `json:"webhook_event"`
	SiteHost                 string              `json:"site_host"`
	JiraProjectID            string              `json:"jira_project_id"`
	JiraProjectKey           string              `json:"jira_project_key"`
	ProjectIDNeedsResolution bool                `json:"project_id_needs_resolution"`
	SourceKind               string              `json:"source_kind"`
	SourceID                 string              `json:"source_id"`
	DeliveryID               string              `json:"delivery_id"`
	DedupKey                 string              `json:"dedup_key"`
	Type                     string              `json:"type"`
	Action                   string              `json:"action"`
	Resource                 string              `json:"resource"`
	Subject                  string              `json:"subject"`
	OccurredAt               string              `json:"occurred_at"`
	ActorID                  string              `json:"actor_id"`
	ActorType                string              `json:"actor_type"`
	ActorLogin               string              `json:"actor_login"`
	PayloadBytes             int                 `json:"payload_bytes"`
	Truncated                bool                `json:"truncated"`
	Attributes               map[string]string   `json:"attributes"`
	Lists                    map[string][]string `json:"lists"`
	ProjectedPayload         map[string]any      `json:"projected_payload"`
}

var supportedCanonicalTypes = []string{
	TypeIssueCreated,
	TypeIssueUpdated,
	TypeIssueDeleted,
	TypeCommentCreated,
	TypeCommentUpdated,
}

func renderGoldenSnapshot(t *testing.T, res Result) []byte {
	t.Helper()
	projObj, err := decodeJSONObject(res.Event.Payload)
	require.NoError(t, err)

	snap := goldenSnapshot{
		Handled:                  res.Handled,
		IgnoredReason:            res.IgnoredReason,
		WebhookEvent:             res.WebhookEvent,
		SiteHost:                 res.SiteHost,
		JiraProjectID:            res.JiraProjectID,
		JiraProjectKey:           res.JiraProjectKey,
		ProjectIDNeedsResolution: res.ProjectIDNeedsResolution,
		SourceKind:               res.Event.SourceKind,
		SourceID:                 res.Event.SourceID,
		DeliveryID:               res.Event.DeliveryID,
		DedupKey:                 res.Event.DedupKey,
		Type:                     res.Event.Type,
		Action:                   res.Event.Action,
		Resource:                 res.Event.Resource,
		Subject:                  res.Event.Subject,
		OccurredAt:               res.Event.OccurredAt.UTC().Format(time.RFC3339),
		ActorID:                  res.Actor.ID,
		ActorType:                res.Actor.Type,
		ActorLogin:               res.Actor.Login,
		PayloadBytes:             res.Event.PayloadBytes,
		Truncated:                res.Event.Truncated,
		Attributes:               res.Event.Attributes,
		Lists:                    res.Event.Lists,
		ProjectedPayload:         projObj,
	}

	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	require.NoError(t, enc.Encode(snap))
	return buf.Bytes()
}

func TestNormalize_GoldenFixturesAndSupportedEventCoverage(t *testing.T) {
	matches, err := filepath.Glob(filepath.Join("testdata", "*.payload.json"))
	require.NoError(t, err)
	require.NotEmpty(t, matches, "expected Jira webhook fixtures in testdata/")
	sort.Strings(matches)

	// Fixed reference clock 1 minute after the fixture timestamps (2026-06-01T12:00:00Z).
	fixedNow := time.Date(2026, 6, 1, 12, 1, 0, 0, time.UTC)

	coveredTypes := make(map[string]bool)

	for _, payloadPath := range matches {
		base := strings.TrimSuffix(filepath.Base(payloadPath), ".payload.json")
		deliveryID := "WH-" + strings.ReplaceAll(base, "_", "-")

		t.Run(base, func(t *testing.T) {
			raw, err := os.ReadFile(payloadPath)
			require.NoError(t, err)

			opts := Options{
				Now:              fixedNow,
				ExpectedSiteHost: "acme.atlassian.net",
				CloudID:          "11111111-2222-3333-4444-555555555555",
				DeliveryID:       deliveryID,
				Retry:            "1",
			}

			res, err := Normalize(raw, opts)
			require.NoError(t, err)
			require.True(t, res.Handled)

			// Determinism: a second normalisation is byte-identical.
			res2, err := Normalize(raw, opts)
			require.NoError(t, err)
			assert.Equal(t, string(res.Event.Payload), string(res2.Event.Payload))
			assert.LessOrEqual(t, res.Event.PayloadBytes, DefaultMaxPayloadBytes)

			got := renderGoldenSnapshot(t, res)
			got2 := renderGoldenSnapshot(t, res2)
			assert.Equal(t, string(got), string(got2))

			goldenPath := filepath.Join("testdata", base+".golden.json")
			if *update {
				require.NoError(t, os.WriteFile(goldenPath, got, 0o644))
			}
			want, err := os.ReadFile(goldenPath)
			require.NoError(t, err, "missing golden file %s; run with -update", goldenPath)
			assert.Equal(t, string(want), string(got))

			coveredTypes[res.Event.Type] = true
		})
	}

	for _, wantType := range supportedCanonicalTypes {
		assert.True(t, coveredTypes[wantType], "missing golden fixture coverage for %s", wantType)
	}
}
