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

//go:build !no_sqlite

package hub

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/voice"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func patchConfirmPref(t *testing.T, srv *Server, u *store.User, prefs map[string]any) int {
	t.Helper()
	rec := doRequestAsUser(t, srv, u, http.MethodPatch, "/api/v1/users/"+u.ID, map[string]any{"preferences": prefs})
	return rec.Code
}

func confirmPrefState(t *testing.T, s store.Store, id string) (*bool, int64) {
	t.Helper()
	u, err := s.GetUser(context.Background(), id)
	require.NoError(t, err)
	if u.Preferences == nil {
		return nil, 0
	}
	return u.Preferences.VoiceConfirmBeforeSending, u.Preferences.VoicePrefRevision
}

func TestVoiceConfirmPref_SelfWritesRevisionAckAndAudit(t *testing.T) {
	ctx := context.Background()
	srv, s, admin, member := voiceAdminTestServer(t)
	setServerExperimentDefault(t, srv, experiments.VoiceMode, true)

	// Absent resolves to on; nothing stored yet.
	v, rev := confirmPrefState(t, s, member.ID)
	assert.Nil(t, v)
	assert.Zero(t, rev)
	assert.True(t, store.EffectiveVoiceConfirmBeforeSending(&store.UserPreferences{}))

	// Opt-out without acknowledgment, without revision, and with stale revision all fail unchanged.
	assert.Equal(t, http.StatusBadRequest, patchConfirmPref(t, srv, member, map[string]any{
		"voiceConfirmBeforeSending": false, "voiceConfirmExpectedRevision": 0}))
	assert.Equal(t, http.StatusBadRequest, patchConfirmPref(t, srv, member, map[string]any{
		"voiceConfirmBeforeSending": false, "voiceConfirmOptOutAck": voice.OptOutAckToken}))
	assert.Equal(t, http.StatusConflict, patchConfirmPref(t, srv, member, map[string]any{
		"voiceConfirmBeforeSending": false, "voiceConfirmExpectedRevision": 7, "voiceConfirmOptOutAck": voice.OptOutAckToken}))
	// Malformed values.
	for _, bad := range []any{"off", 0, map[string]any{}, []any{true}} {
		assert.Equal(t, http.StatusBadRequest, patchConfirmPref(t, srv, member, map[string]any{
			"voiceConfirmBeforeSending": bad, "voiceConfirmExpectedRevision": 0}), "%v", bad)
	}
	v, rev = confirmPrefState(t, s, member.ID)
	assert.Nil(t, v)
	assert.Zero(t, rev, "failed writes must not bump the revision")

	// Acknowledged opt-out succeeds and bumps the revision.
	require.Equal(t, http.StatusOK, patchConfirmPref(t, srv, member, map[string]any{
		"voiceConfirmBeforeSending": false, "voiceConfirmExpectedRevision": 0, "voiceConfirmOptOutAck": voice.OptOutAckToken}))
	v, rev = confirmPrefState(t, s, member.ID)
	require.NotNil(t, v)
	assert.False(t, *v)
	assert.EqualValues(t, 1, rev)

	// Unrelated edit leaves the value and still bumps the revision.
	require.Equal(t, http.StatusOK, patchConfirmPref(t, srv, member, map[string]any{"voiceMode": "toggle_talk"}))
	v, rev = confirmPrefState(t, s, member.ID)
	require.NotNil(t, v)
	assert.False(t, *v)
	assert.EqualValues(t, 2, rev)

	// Returning to on needs no acknowledgment but needs the current revision.
	require.Equal(t, http.StatusOK, patchConfirmPref(t, srv, member, map[string]any{
		"voiceConfirmBeforeSending": true, "voiceConfirmExpectedRevision": 2}))
	// Reset (null) bumps again; the counter is never reused.
	require.Equal(t, http.StatusOK, patchConfirmPref(t, srv, member, map[string]any{
		"voiceConfirmBeforeSending": nil, "voiceConfirmExpectedRevision": 3}))
	v, rev = confirmPrefState(t, s, member.ID)
	assert.Nil(t, v)
	assert.EqualValues(t, 4, rev)
	// Replaying an old revision conflicts.
	assert.Equal(t, http.StatusConflict, patchConfirmPref(t, srv, member, map[string]any{
		"voiceConfirmBeforeSending": true, "voiceConfirmExpectedRevision": 3}))

	// Mandatory audit has booleans only.
	audits, _, err := s.ListMutationAudits(ctx, store.MutationAuditFilter{TargetID: member.ID, Limit: 100})
	require.NoError(t, err)
	var found int
	for _, a := range audits {
		if a.MutationType == "voice.confirm_before_sending.updated" {
			found++
			assert.Equal(t, member.ID, a.ActorPrincipalID)
			assert.Regexp(t, `^\{"confirm_before_sending":(true|false)\}$`, a.BeforeSummary)
			assert.Regexp(t, `^\{"confirm_before_sending":(true|false)\}$`, a.AfterSummary)
		}
	}
	assert.Equal(t, 3, found)

	// Cross-user (admin) write denied, value unchanged, bounded denial audit.
	rec := doRequestAsUser(t, srv, admin, http.MethodPatch, "/api/v1/users/"+member.ID, map[string]any{
		"preferences": map[string]any{"voiceConfirmBeforeSending": false, "voiceConfirmExpectedRevision": 4, "voiceConfirmOptOutAck": voice.OptOutAckToken}})
	assert.Equal(t, http.StatusForbidden, rec.Code)
	v, rev = confirmPrefState(t, s, member.ID)
	assert.Nil(t, v)
	assert.EqualValues(t, 4, rev)
}

func TestVoiceConfirmPref_LiveDisabledRejectsAllWrites(t *testing.T) {
	srv, s, _, member := voiceAdminTestServer(t)
	setServerExperimentDefault(t, srv, experiments.VoiceMode, true)
	require.Equal(t, http.StatusOK, patchConfirmPref(t, srv, member, map[string]any{
		"voiceConfirmBeforeSending": false, "voiceConfirmExpectedRevision": 0, "voiceConfirmOptOutAck": voice.OptOutAckToken}))
	setServerExperimentDefault(t, srv, experiments.VoiceMode, false)

	for _, p := range []map[string]any{
		{"voiceConfirmBeforeSending": true, "voiceConfirmExpectedRevision": 1},
		{"voiceConfirmBeforeSending": nil, "voiceConfirmExpectedRevision": 1},
		{"voiceConfirmBeforeSending": false, "voiceConfirmExpectedRevision": 1, "voiceConfirmOptOutAck": voice.OptOutAckToken},
	} {
		assert.Equal(t, http.StatusConflict, patchConfirmPref(t, srv, member, p), "%v", p)
	}
	// Preserved across unrelated updates.
	require.Equal(t, http.StatusOK, patchConfirmPref(t, srv, member, map[string]any{"theme": "dark"}))
	v, rev := confirmPrefState(t, s, member.ID)
	require.NotNil(t, v)
	assert.False(t, *v)
	assert.EqualValues(t, 2, rev)
}

func TestVoiceConfirmPref_TokenAndNonSelfDenied_AuditBounded(t *testing.T) {
	ctx := context.Background()
	srv, s, admin, member := voiceAdminTestServer(t)
	setServerExperimentDefault(t, srv, experiments.VoiceMode, true)
	voiceConfirmDeniedAudit = voice.NewDeniedWriteAuditLimiter(2, 1<<40, 3, 8)

	memberUAT := mintHubConfigToken(t, srv, member.ID, hubBoundary(), "user:read")
	rec := doRequestWithToken(t, srv, memberUAT, http.MethodPatch, "/api/v1/users/"+member.ID, map[string]any{
		"preferences": map[string]any{"voiceConfirmBeforeSending": false, "voiceConfirmExpectedRevision": 0, "voiceConfirmOptOutAck": voice.OptOutAckToken}})
	assert.Equal(t, http.StatusForbidden, rec.Code)

	for i := 0; i < 10; i++ {
		rec = doRequestAsUser(t, srv, admin, http.MethodPatch, "/api/v1/users/"+member.ID, map[string]any{
			"preferences": map[string]any{"voiceConfirmBeforeSending": false, "voiceConfirmExpectedRevision": 0, "voiceConfirmOptOutAck": voice.OptOutAckToken}})
		assert.Equal(t, http.StatusForbidden, rec.Code)
	}
	v, rev := confirmPrefState(t, s, member.ID)
	assert.Nil(t, v)
	assert.Zero(t, rev)

	audits, _, err := s.ListMutationAudits(ctx, store.MutationAuditFilter{TargetID: member.ID, Limit: 100})
	require.NoError(t, err)
	var denied int
	for _, a := range audits {
		if a.MutationType == "voice.confirm_before_sending.write_denied" {
			denied++
			assert.NotContains(t, strings.ToLower(a.AfterSummary), "ack")
			assert.NotEmpty(t, a.ActorPrincipalID)
		}
	}
	assert.LessOrEqual(t, denied, 3, "global ceiling bounds denied-write audit volume")
	assert.GreaterOrEqual(t, denied, 1)
}

func TestVoiceConfirmPref_NotVisibleToOthers(t *testing.T) {
	srv, _, admin, member := voiceAdminTestServer(t)
	setServerExperimentDefault(t, srv, experiments.VoiceMode, true)
	require.Equal(t, http.StatusOK, patchConfirmPref(t, srv, member, map[string]any{
		"voiceConfirmBeforeSending": false, "voiceConfirmExpectedRevision": 0, "voiceConfirmOptOutAck": voice.OptOutAckToken}))

	read := func(viewer *store.User) string {
		rec := doRequestAsUser(t, srv, viewer, http.MethodGet, "/api/v1/users/"+member.ID, nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		return rec.Body.String()
	}
	self := read(member)
	assert.Contains(t, self, "voiceConfirmBeforeSending")
	for _, body := range []string{read(admin)} {
		assert.NotContains(t, body, "voiceConfirmBeforeSending")
		assert.NotContains(t, body, "voicePrefRevision")
	}
	// List view too.
	rec := doRequestAsUser(t, srv, admin, http.MethodGet, "/api/v1/users", nil)
	require.Equal(t, http.StatusOK, rec.Code)
	var generic any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &generic))
	assert.NotContains(t, rec.Body.String(), "voiceConfirmBeforeSending")
	assert.NotContains(t, rec.Body.String(), "voicePrefRevision")
}

// The production Hub store must expose the atomic authority read; otherwise the
// spoken flow would be permanently "unknown" and never send.
func TestVoiceConfirmPref_ServerStoreProvidesAuthorityRead(t *testing.T) {
	srv, _, _, member := voiceAdminTestServer(t)
	setServerExperimentDefault(t, srv, experiments.VoiceMode, true)
	reader, ok := srv.store.(store.VoiceConfirmAuthorityReader)
	require.True(t, ok, "server store must implement VoiceConfirmAuthorityReader")
	a, err := reader.ReadVoiceConfirmAuthority(context.Background(), member.ID)
	require.NoError(t, err)
	assert.Zero(t, a.PrefRevision)
	assert.GreaterOrEqual(t, a.PolicyRevision, int64(0))
}
