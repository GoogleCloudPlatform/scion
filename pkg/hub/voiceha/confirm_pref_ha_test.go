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

package voiceha

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"sync"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type prefState struct {
	Value *bool
	Rev   int64
}

func readPrefState(t *testing.T, h *HubProc, u HumanUser) prefState {
	t.Helper()
	st, raw := h.DoJSON(http.MethodGet, "/api/v1/users/"+u.ID, u.Token, nil, nil)
	require.Equal(t, http.StatusOK, st, string(raw))
	var body struct {
		Preferences *struct {
			Confirm *bool `json:"voiceConfirmBeforeSending"`
			Rev     int64 `json:"voicePrefRevision"`
		} `json:"preferences"`
	}
	require.NoError(t, json.Unmarshal(raw, &body), string(raw))
	if body.Preferences == nil {
		return prefState{}
	}
	return prefState{Value: body.Preferences.Confirm, Rev: body.Preferences.Rev}
}

func patchPrefs(h *HubProc, u HumanUser, prefs map[string]any) int {
	st, _ := h.DoJSON(http.MethodPatch, "/api/v1/users/"+u.ID, u.Token,
		map[string]string{"Origin": h.BaseURL}, map[string]any{"preferences": prefs})
	return st
}

// Two Hub processes sharing one database race preference writers: a revision
// is never handed out twice, so a stale expected revision always loses, and
// the counter keeps climbing across opt-outs, resets and unrelated edits.
func TestVoiceConfirmPref_TwoProcessRevisionsNeverReused(t *testing.T) {
	home := t.TempDir()
	backend := DBBackend{Dialect: "sqlite", DBPath: filepath.Join(home, "hub.db")}
	hubA := StartHub(t, StartHubConfig{Name: "hub-A-pref", Backend: backend, Home: home})
	cs, _ := backend.OpenCompositeStore(t)
	user := CreateHumanUser(t, cs, testSessionSecret, "pref-voiceha@example.com", "Pref", store.UserRoleMember)
	hubA.EnableVoiceMode()
	// Hub B starts after the experiment is persisted so it loads it at boot.
	hubB := StartHub(t, StartHubConfig{Name: "hub-B-pref", Backend: backend, Home: home})
	hubB.WaitForVoiceModeEnabled(user.Token)

	assert.Zero(t, readPrefState(t, hubA, user).Rev)

	// Racing writers all hold revision 0: exactly one may win.
	const writers = 8
	codes := make([]int, writers)
	var wg sync.WaitGroup
	for i := 0; i < writers; i++ {
		h := hubA
		if i%2 == 1 {
			h = hubB
		}
		wg.Add(1)
		go func(i int, h *HubProc) {
			defer wg.Done()
			codes[i] = patchPrefs(h, user, map[string]any{
				"voiceConfirmBeforeSending": false, "voiceConfirmExpectedRevision": 0,
				"voiceConfirmOptOutAck": "voice-confirm-off-v1",
			})
		}(i, h)
	}
	wg.Wait()
	// Cross-process SQLite can also answer SQLITE_BUSY (a refused write that
	// changed nothing); every loser must be a conflict or such a refusal.
	wins := 0
	for _, c := range codes {
		switch {
		case c == http.StatusOK:
			wins++
		case c == http.StatusConflict || c >= http.StatusInternalServerError:
		default:
			t.Errorf("unexpected status %d in %v", c, codes)
		}
	}
	assert.Equal(t, 1, wins, "codes=%v", codes)
	got := readPrefState(t, hubB, user)
	require.NotNil(t, got.Value)
	assert.False(t, *got.Value)
	assert.Equal(t, int64(1), got.Rev)

	// Unrelated edit on the other process still advances the counter.
	require.Equal(t, http.StatusOK, patchPrefs(hubB, user, map[string]any{"theme": "dark"}))
	assert.Equal(t, int64(2), readPrefState(t, hubA, user).Rev)

	// Reset to the default (absent => on) keeps climbing; a writer holding the
	// pre-reset revision is refused even though the value would match.
	require.Equal(t, http.StatusOK, patchPrefs(hubA, user, map[string]any{
		"voiceConfirmBeforeSending": nil, "voiceConfirmExpectedRevision": 2}))
	after := readPrefState(t, hubB, user)
	assert.Nil(t, after.Value)
	assert.Equal(t, int64(3), after.Rev)
	assert.Equal(t, http.StatusConflict, patchPrefs(hubB, user, map[string]any{
		"voiceConfirmBeforeSending": nil, "voiceConfirmExpectedRevision": 2}))
	assert.Equal(t, int64(3), readPrefState(t, hubA, user).Rev)
}
