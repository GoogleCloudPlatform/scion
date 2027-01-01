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
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger/source"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestJiraTester_LiveAlwaysFalse(t *testing.T) {
	tester := JiraTester{}
	assert.False(t, tester.Live(source.Instance{}))
	assert.False(t, tester.Live(source.Instance{
		ProjectID: "proj-1",
		Kind:      SourceKind,
		ID:        "cloud-1",
		Config:    TesterConfig{SiteHost: "acme.atlassian.net", CloudID: "cloud-1"},
	}))
	assert.False(t, tester.Live(source.Instance{
		ProjectID: "proj-1",
		Kind:      SourceKind,
		ID:        "cloud-1",
		Config:    &TesterConfig{SiteHost: "https://acme.atlassian.net"},
	}))
}

func TestJiraTester_SamplesAndSynthesizeRoundTrip(t *testing.T) {
	fixedNow := time.Date(2026, 6, 15, 14, 30, 0, 0, time.UTC)
	tester := JiraTester{Now: func() time.Time { return fixedNow }}

	inst := source.Instance{
		ProjectID: "proj-1",
		Kind:      SourceKind,
		ID:        "11111111-2222-3333-4444-555555555555",
	}

	goldenMatches, err := filepath.Glob(filepath.Join("testdata", "*.payload.json"))
	require.NoError(t, err)
	sort.Strings(goldenMatches)
	require.Len(t, goldenMatches, 7, "expected 7 golden payload fixtures in testdata/")

	wantNames := make([]string, 0, len(goldenMatches))
	for _, p := range goldenMatches {
		wantNames = append(wantNames, strings.TrimSuffix(filepath.Base(p), ".payload.json"))
	}

	samples, err := tester.Samples(context.Background(), inst)
	require.NoError(t, err)
	require.Len(t, samples, len(wantNames))

	coveredTypes := make(map[string]bool, len(samples))

	for i, s := range samples {
		assert.Equal(t, wantNames[i], s.Name)
		assert.NotEmpty(t, s.Title)
		assert.NotEmpty(t, s.Type)
		assert.True(t, strings.HasPrefix(s.Subject, "issue/"), "sample %q subject %q", s.Name, s.Subject)
		require.True(t, json.Valid(s.Payload), "sample %q payload must be valid JSON", s.Name)
		coveredTypes[s.Type] = true

		// Round-trip the returned sample directly through Synthesize.
		ev, err := tester.Synthesize(context.Background(), inst, s)
		require.NoError(t, err, "sample %q", s.Name)
		assert.Empty(t, ev.ID)
		assert.True(t, ev.ReceivedAt.IsZero())
		assert.Equal(t, "proj-1", ev.ProjectID)
		assert.Equal(t, SourceKind, ev.SourceKind)
		assert.Equal(t, inst.ID, ev.SourceID)
		assert.Equal(t, s.Type, ev.Type)
		assert.Equal(t, s.Subject, ev.Subject)
		assert.Equal(t, fixedNow, ev.OccurredAt)
		assert.NotEmpty(t, ev.Attributes["issue_id"])
		assert.NotEmpty(t, ev.Attributes["issue_key"])
		assert.NotEmpty(t, ev.Attributes["project_key"])
		assert.Equal(t, "issue/"+ev.Attributes["issue_id"], ev.Subject)
		assert.Equal(t, inst.ID, ev.Attributes["cloud_id"])
		assert.Equal(t, "dry-run", ev.Attributes["delivery"])
		assert.Equal(t, len(ev.Payload), ev.PayloadBytes)
		assert.NotEmpty(t, ev.Payload)
		assert.LessOrEqual(t, ev.PayloadBytes, DefaultMaxPayloadBytes)

		// Synthesize by name alone (empty Payload) must produce the same result.
		evByName, err := tester.Synthesize(context.Background(), inst, source.Sample{Name: s.Name})
		require.NoError(t, err, "by-name sample %q", s.Name)
		assert.Equal(t, ev.Type, evByName.Type)
		assert.Equal(t, ev.Subject, evByName.Subject)
		assert.Equal(t, ev.Attributes, evByName.Attributes)
		assert.Equal(t, ev.Lists, evByName.Lists)
		assert.Equal(t, ev.Payload, evByName.Payload)
	}

	for _, wantType := range supportedCanonicalTypes {
		assert.True(t, coveredTypes[wantType], "missing sample coverage for %s", wantType)
	}

	// Empty Sample defaults to the first golden sample.
	evDefault, err := tester.Synthesize(context.Background(), inst, source.Sample{})
	require.NoError(t, err)
	assert.Equal(t, samples[0].Type, evDefault.Type)
	assert.Equal(t, samples[0].Subject, evDefault.Subject)
}

func TestJiraTester_CustomSiteHostAndEditedPayload(t *testing.T) {
	fixedNow := time.Date(2026, 6, 15, 14, 30, 0, 0, time.UTC)
	tester := JiraTester{Now: func() time.Time { return fixedNow }}

	for _, tc := range []struct {
		name string
		cfg  any
	}{
		{
			name: "value TesterConfig",
			cfg:  TesterConfig{SiteHost: "https://custom-org.atlassian.net/", CloudID: "cloud-custom"},
		},
		{
			name: "pointer TesterConfig",
			cfg:  &TesterConfig{SiteHost: "custom-org.atlassian.net", CloudID: "cloud-custom"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inst := source.Instance{
				ProjectID: "proj-2",
				Kind:      SourceKind,
				ID:        "ignored-when-config-sets-cloud-id",
				Config:    tc.cfg,
			}

			samples, err := tester.Samples(context.Background(), inst)
			require.NoError(t, err)
			require.NotEmpty(t, samples)

			var issueCreatedSample source.Sample
			for _, s := range samples {
				if s.Name == "issue_created__adf_mentions" {
					issueCreatedSample = s
					break
				}
			}
			require.NotEmpty(t, issueCreatedSample.Name)
			assert.Contains(t, string(issueCreatedSample.Payload), "https://custom-org.atlassian.net/rest/api/3/issue/10042")

			// Edit the sample payload (new issue id, key, summary, and labels).
			edited := map[string]any{}
			require.NoError(t, json.Unmarshal(issueCreatedSample.Payload, &edited))
			issue := edited["issue"].(map[string]any)
			issue["id"] = "99999"
			issue["key"] = "OPS-99"
			issue["self"] = "https://custom-org.atlassian.net/rest/api/3/issue/99999"
			fields := issue["fields"].(map[string]any)
			fields["summary"] = "Edited dry-run summary"
			fields["labels"] = []string{"p0", "oncall"}
			editedRaw, err := json.Marshal(edited)
			require.NoError(t, err)

			ev, err := tester.Synthesize(context.Background(), inst, source.Sample{
				Name:    issueCreatedSample.Name,
				Payload: editedRaw,
			})
			require.NoError(t, err)
			assert.Equal(t, "proj-2", ev.ProjectID)
			assert.Equal(t, "cloud-custom", ev.SourceID)
			assert.Equal(t, TypeIssueCreated, ev.Type)
			assert.Equal(t, "issue/99999", ev.Subject)
			assert.Equal(t, "OPS-99", ev.Attributes["issue_key"])
			assert.Equal(t, "Edited dry-run summary", ev.Attributes["summary"])
			assert.Equal(t, []string{"p0", "oncall"}, ev.Lists["labels"])

			// Mismatched site host in payload fails closed with ErrSiteMismatch.
			issue["self"] = "https://acme.atlassian.net/rest/api/3/issue/99999"
			mismatchRaw, err := json.Marshal(edited)
			require.NoError(t, err)
			_, err = tester.Synthesize(context.Background(), inst, source.Sample{Payload: mismatchRaw})
			require.Error(t, err)
			assert.True(t, errors.Is(err, ErrSiteMismatch), "got %v", err)
			var skip source.ErrSkip
			assert.True(t, errors.As(err, &skip))
			assert.Equal(t, IgnoreReasonSiteMismatch, skip.Reason)
		})
	}
}

func TestJiraTester_ValidationAndBounds(t *testing.T) {
	fixedNow := time.Date(2026, 6, 15, 14, 30, 0, 0, time.UTC)
	tester := JiraTester{Now: func() time.Time { return fixedNow }}
	inst := source.Instance{
		ProjectID: "proj-1",
		Kind:      SourceKind,
		ID:        "cloud-1",
	}

	// Unknown sample name rejected.
	_, err := tester.Synthesize(context.Background(), inst, source.Sample{Name: "no_such_sample"})
	assert.True(t, errors.Is(err, ErrUnknownSample), "got %v", err)

	// Invalid Config type rejected.
	badCfgInst := inst
	badCfgInst.Config = "not-a-tester-config"
	_, err = tester.Samples(context.Background(), badCfgInst)
	assert.True(t, errors.Is(err, ErrInvalidTesterConfig), "got %v", err)
	_, err = tester.Synthesize(context.Background(), badCfgInst, source.Sample{})
	assert.True(t, errors.Is(err, ErrInvalidTesterConfig), "got %v", err)

	// Non-https SiteHost rejected fail-closed.
	badHostInst := inst
	badHostInst.Config = TesterConfig{SiteHost: "http://insecure.atlassian.net"}
	_, err = tester.Samples(context.Background(), badHostInst)
	assert.True(t, errors.Is(err, ErrMissingExpectedSiteHost), "got %v", err)

	// Payload exceeding 64 KiB rejected before JSON parse.
	oversized := []byte(`{"x":"` + strings.Repeat("a", DefaultMaxPayloadBytes) + `"}`)
	_, err = tester.Synthesize(context.Background(), inst, source.Sample{Payload: oversized})
	assert.True(t, errors.Is(err, ErrPayloadTooLarge), "got %v", err)

	// Respects smaller inst.MaxBodyBytes cap.
	smallInst := inst
	smallInst.MaxBodyBytes = 64
	_, err = tester.Synthesize(context.Background(), smallInst, source.Sample{
		Payload: json.RawMessage(`{"webhookEvent":"jira:issue_deleted","timestamp":` + strings.Repeat("1", 100) + `}`),
	})
	assert.True(t, errors.Is(err, ErrPayloadTooLarge), "got %v", err)

	// Malformed JSON and non-object JSON rejected.
	_, err = tester.Synthesize(context.Background(), inst, source.Sample{Payload: json.RawMessage(`{bad`)})
	assert.True(t, errors.Is(err, ErrInvalidPayload), "got %v", err)
	_, err = tester.Synthesize(context.Background(), inst, source.Sample{Payload: json.RawMessage(`[1,2,3]`)})
	assert.True(t, errors.Is(err, ErrInvalidPayload), "got %v", err)

	// Unsupported webhookEvent returns ErrUnsupportedEvent (wrapping source.ErrSkip).
	unsupported := json.RawMessage(`{"webhookEvent":"sprint_started","timestamp":1781533800000}`)
	_, err = tester.Synthesize(context.Background(), inst, source.Sample{Payload: unsupported})
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrUnsupportedEvent), "got %v", err)
	var skip source.ErrSkip
	assert.True(t, errors.As(err, &skip))
	assert.Equal(t, IgnoreReasonUnsupportedEvent, skip.Reason)

	// Stale timestamp rejected with ErrStaleTimestamp.
	stale := json.RawMessage(`{"webhookEvent":"jira:issue_deleted","timestamp":1700000000000,"issue":{"id":"10042","self":"https://acme.atlassian.net/rest/api/3/issue/10042"}}`)
	_, err = tester.Synthesize(context.Background(), inst, source.Sample{Payload: stale})
	assert.True(t, errors.Is(err, ErrStaleTimestamp), "got %v", err)

	// Cancelled context returns ctx.Err().
	cancelledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = tester.Samples(cancelledCtx, inst)
	assert.True(t, errors.Is(err, context.Canceled), "got %v", err)
	_, err = tester.Synthesize(cancelledCtx, inst, source.Sample{})
	assert.True(t, errors.Is(err, context.Canceled), "got %v", err)
}
