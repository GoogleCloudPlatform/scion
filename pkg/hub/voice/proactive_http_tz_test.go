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

package voice

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	_ "time/tzdata" // IANA zones below must not depend on the host's zoneinfo

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

type prefsTZContractStore struct {
	ProactiveStore
	prefs *store.VoiceProactivePreferences
}

func cloneProactivePrefs(in *store.VoiceProactivePreferences) *store.VoiceProactivePreferences {
	if in == nil {
		return nil
	}
	cp := *in
	if in.QuietStartMinute != nil {
		v := *in.QuietStartMinute
		cp.QuietStartMinute = &v
	}
	if in.QuietEndMinute != nil {
		v := *in.QuietEndMinute
		cp.QuietEndMinute = &v
	}
	cp.AllowedProjectIDs = append([]string(nil), in.AllowedProjectIDs...)
	cp.AllowedAgentIDs = append([]string(nil), in.AllowedAgentIDs...)
	cp.MutedAgentIDs = append([]string(nil), in.MutedAgentIDs...)
	cp.AllowedCategories = append([]string(nil), in.AllowedCategories...)
	return &cp
}

func (s *prefsTZContractStore) GetPreferences(_ context.Context, ownerUserID string) (*store.VoiceProactivePreferences, error) {
	if s.prefs == nil {
		return &store.VoiceProactivePreferences{
			OwnerUserID:       ownerUserID,
			DeliveryMode:      store.VoiceProactiveDeliveryCardsOnly,
			ProjectScope:      store.VoiceProactiveProjectScopeNone,
			AgentScope:        store.VoiceProactiveAgentScopeAllInProjects,
			AllowedProjectIDs: []string{},
			AllowedAgentIDs:   []string{},
			MutedAgentIDs:     []string{},
			AllowedCategories: []string{
				store.VoiceProactiveCategoryBlocker,
				store.VoiceProactiveCategoryCompletion,
				store.VoiceProactiveCategoryDecision,
			},
			Revision: 0,
		}, nil
	}
	return cloneProactivePrefs(s.prefs), nil
}

func (s *prefsTZContractStore) SavePreferences(_ context.Context, prefs *store.VoiceProactivePreferences, expectedRevision int64) (*store.VoiceProactivePreferences, error) {
	var curRev int64
	if s.prefs != nil {
		curRev = s.prefs.Revision
	}
	if curRev != expectedRevision {
		return nil, store.ErrRevisionConflict
	}
	next := cloneProactivePrefs(prefs)
	next.Revision = curRev + 1
	s.prefs = next
	return cloneProactivePrefs(next), nil
}

func (s *prefsTZContractStore) CancelPendingSpeechForUser(_ context.Context, _ string, _ time.Time) error {
	return nil
}

type prefsTZContractDeps struct {
	ProactiveDeps
	store  *prefsTZContractStore
	userID string
	wakes  []ProactiveWakeEvent
}

func (d *prefsTZContractDeps) ExperimentEnabled() bool          { return true }
func (d *prefsTZContractDeps) CheckOrigin(_ *http.Request) bool { return true }
func (d *prefsTZContractDeps) AdmitUserRequest(_ *http.Request) AdmitResult {
	return AdmitResult{Status: http.StatusOK, Snapshot: AuthSnapshot{UserID: d.userID}}
}
func (d *prefsTZContractDeps) Store() ProactiveStore { return d.store }
func (d *prefsTZContractDeps) WithTx(_ context.Context, fn func(store.Store, ProactiveStore) error) error {
	return fn(nil, d.store)
}
func (d *prefsTZContractDeps) PublishWake(_ context.Context, _ string, ev ProactiveWakeEvent) {
	d.wakes = append(d.wakes, ev)
}

func TestHandlePreferences_QuietTimezoneHTTPContract(t *testing.T) {
	newHandler := func(initial *store.VoiceProactivePreferences) (*ProactiveHTTPHandler, *prefsTZContractStore) {
		st := &prefsTZContractStore{prefs: cloneProactivePrefs(initial)}
		deps := &prefsTZContractDeps{
			store:  st,
			userID: uuid.NewString(),
		}
		return NewProactiveHTTPHandler(deps), st
	}

	doGet := func(t *testing.T, h *ProactiveHTTPHandler) proactivePreferencesResponse {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/voice/proactive/preferences", nil)
		rec := httptest.NewRecorder()
		h.HandlePreferences(rec, req)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var resp proactivePreferencesResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		return resp
	}

	doPut := func(t *testing.T, h *ProactiveHTTPHandler, body map[string]any) *httptest.ResponseRecorder {
		t.Helper()
		raw, err := json.Marshal(body)
		require.NoError(t, err)
		req := httptest.NewRequest(http.MethodPut, "/api/v1/voice/proactive/preferences", bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.HandlePreferences(rec, req)
		return rec
	}

	basePutBody := func(rev int64, tz string) map[string]any {
		return map[string]any{
			"enabled":             true,
			"delivery_mode":       store.VoiceProactiveDeliverySpoken,
			"project_scope":       store.VoiceProactiveProjectScopeAll,
			"agent_scope":         store.VoiceProactiveAgentScopeAllInProjects,
			"allowed_project_ids": []string{},
			"allowed_agent_ids":   []string{},
			"muted_agent_ids":     []string{},
			"allowed_categories":  []string{store.VoiceProactiveCategoryBlocker},
			"quiet_hours_enabled": true,
			"quiet_start_minute":  22 * 60,
			"quiet_end_minute":    7 * 60,
			"quiet_timezone":      tz,
			"expected_revision":   rev,
		}
	}

	t.Run("GET_default_unset_stays_unset_and_unverified", func(t *testing.T) {
		h, _ := newHandler(nil)
		resp := doGet(t, h)
		require.Equal(t, "", resp.QuietTimezone)
		require.False(t, resp.TimezoneVerified)
	})

	t.Run("GET_reflects_stored_verified_and_unverified_zones", func(t *testing.T) {
		hVerified, _ := newHandler(&store.VoiceProactivePreferences{
			QuietTimezone: "America/New_York",
			Revision:      1,
		})
		resp := doGet(t, hVerified)
		require.Equal(t, "America/New_York", resp.QuietTimezone)
		require.True(t, resp.TimezoneVerified)

		for _, unverified := range []string{"", "Not/AZone", "Local", "UTC+5"} {
			h, _ := newHandler(&store.VoiceProactivePreferences{
				QuietTimezone: unverified,
				Revision:      1,
			})
			got := doGet(t, h)
			require.Equal(t, unverified, got.QuietTimezone)
			require.False(t, got.TimezoneVerified, "zone=%q", unverified)
		}
	})

	t.Run("PUT_trims_valid_timezone_and_marks_verified", func(t *testing.T) {
		h, _ := newHandler(nil)
		rec := doPut(t, h, basePutBody(0, "  America/New_York \t "))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		var putResp proactivePreferencesResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &putResp))
		require.Equal(t, "America/New_York", putResp.QuietTimezone)
		require.True(t, putResp.TimezoneVerified)
		require.Equal(t, int64(1), putResp.Revision)
		require.NotNil(t, putResp.QuietStartMinute)
		require.Equal(t, 22*60, *putResp.QuietStartMinute)
		require.NotNil(t, putResp.QuietEndMinute)
		require.Equal(t, 7*60, *putResp.QuietEndMinute)

		getResp := doGet(t, h)
		require.Equal(t, "America/New_York", getResp.QuietTimezone)
		require.True(t, getResp.TimezoneVerified)
	})

	t.Run("PUT_whitespace_only_saves_empty_unset_unverified", func(t *testing.T) {
		h, _ := newHandler(nil)
		rec := doPut(t, h, basePutBody(0, "   \t  "))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		var resp proactivePreferencesResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		require.Equal(t, "", resp.QuietTimezone)
		require.False(t, resp.TimezoneVerified)
	})

	t.Run("PUT_accepts_short_unverified_zones_with_timezone_verified_false", func(t *testing.T) {
		for _, raw := range []string{"Not/AZone", "Local", " local ", "UTC+5"} {
			h, _ := newHandler(nil)
			rec := doPut(t, h, basePutBody(0, raw))
			require.Equal(t, http.StatusOK, rec.Code, "zone=%q body=%s", raw, rec.Body.String())

			var resp proactivePreferencesResponse
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
			require.Equal(t, strings.TrimSpace(raw), resp.QuietTimezone)
			require.False(t, resp.TimezoneVerified, "zone=%q", raw)
		}
	})

	t.Run("PUT_rejects_timezone_exceeding_64_bytes_after_trim", func(t *testing.T) {
		h, st := newHandler(&store.VoiceProactivePreferences{
			QuietTimezone: "UTC",
			Revision:      2,
		})
		overlong := strings.Repeat("a", maxProactiveTimezoneLen+1)
		rec := doPut(t, h, basePutBody(2, overlong))
		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		require.Contains(t, rec.Body.String(), "invalid_request")
		// Stored preferences remain unchanged.
		require.Equal(t, "UTC", st.prefs.QuietTimezone)
		require.Equal(t, int64(2), st.prefs.Revision)

		// Exactly 64 bytes after trimming surrounding whitespace is accepted
		// (though unverified if not a real IANA zone).
		exact64 := "  " + strings.Repeat("b", maxProactiveTimezoneLen) + "  "
		recOK := doPut(t, h, basePutBody(2, exact64))
		require.Equal(t, http.StatusOK, recOK.Code, recOK.Body.String())
		var resp proactivePreferencesResponse
		require.NoError(t, json.Unmarshal(recOK.Body.Bytes(), &resp))
		require.Equal(t, strings.Repeat("b", maxProactiveTimezoneLen), resp.QuietTimezone)
		require.False(t, resp.TimezoneVerified)
	})

	t.Run("PUT_rejects_out_of_range_quiet_minutes", func(t *testing.T) {
		h, _ := newHandler(nil)
		for _, tc := range []struct {
			name       string
			start, end int
		}{
			{"start_negative", -1, 420},
			{"start_1440", 1440, 420},
			{"end_negative", 1320, -1},
			{"end_1440", 1320, 1440},
		} {
			t.Run(tc.name, func(t *testing.T) {
				body := basePutBody(0, "UTC")
				body["quiet_start_minute"] = tc.start
				body["quiet_end_minute"] = tc.end
				rec := doPut(t, h, body)
				require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
				require.Contains(t, rec.Body.String(), "invalid_request")
			})
		}
	})

	t.Run("PUT_stale_revision_returns_409_without_overwriting_timezone", func(t *testing.T) {
		h, st := newHandler(&store.VoiceProactivePreferences{
			QuietTimezone: "Europe/London",
			Revision:      5,
		})
		rec := doPut(t, h, basePutBody(4, "America/New_York"))
		require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
		require.Contains(t, rec.Body.String(), "revision_conflict")
		require.Equal(t, "Europe/London", st.prefs.QuietTimezone)
		require.Equal(t, int64(5), st.prefs.Revision)
	})
}
