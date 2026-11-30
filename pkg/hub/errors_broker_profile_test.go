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
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/require"
)

// profileUnresolvedBody is a broker runtime_unavailable body for a
// stored-profile miss (ptone/scion#4955).
func profileUnresolvedBody(profileJSON string) string {
	return `{"error":{"code":"runtime_unavailable","message":"requested runtime profile cannot be resolved: agent \"a\": profile \"gone\" not found in the hub's stored profiles (available profiles: x)","details":{"reason":"profile_unresolved","profile":` + profileJSON + `}}}`
}

func decodeHubError(t *testing.T, rec *httptest.ResponseRecorder) (code, message string) {
	t.Helper()
	var body struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body), rec.Body.String())
	return body.Error.Code, body.Error.Message
}

// A profile_unresolved refusal on an existing agent keeps the code and the
// 503, names the profile in the hub's own text with saved/provisioned-profile
// recovery guidance (restore or reincarnate, not "choose an available
// profile"), drops the retry-later wording and the Retry-After, and does not
// relay the broker's message (ptone/scion#5686).
func TestWriteBrokerRuntimeUnavailable_ProfileUnresolvedNamesProfile(t *testing.T) {
	rec := httptest.NewRecorder()
	err := &brokerStatusError{StatusCode: http.StatusServiceUnavailable, Body: profileUnresolvedBody(`"gone"`), RetryAfter: "30"}
	require.True(t, writeBrokerRuntimeUnavailable(rec, err, "docker"))

	require.Equal(t, http.StatusServiceUnavailable, rec.Code)
	require.Empty(t, rec.Header().Get("Retry-After"), "a stored-profile miss is not transient")
	code, msg := decodeHubError(t, rec)
	require.Equal(t, brokerCodeRuntimeUnavailable, code)
	require.Contains(t, msg, `Runtime profile "gone" cannot be resolved`)
	require.Contains(t, msg, "not configured for this broker")
	require.Contains(t, msg, "restore the profile")
	require.Contains(t, msg, "reincarnate")
	require.NotContains(t, msg, "choose an available profile")
	require.NotContains(t, msg, "hub's stored profiles")
	require.NotContains(t, strings.ToLower(msg), "retry later")
	require.NotContains(t, msg, "available profiles: x", "the broker's message must not be relayed")
}

// An unset active_profile (explicitly empty profile "") gets the
// default-profile text tailored for an existing agent (ptone/scion#5686).
func TestWriteBrokerRuntimeUnavailable_ProfileUnresolvedDefaultProfile(t *testing.T) {
	rec := httptest.NewRecorder()
	err := &brokerStatusError{StatusCode: http.StatusServiceUnavailable, Body: profileUnresolvedBody(`""`), RetryAfter: "30"}
	require.True(t, writeBrokerRuntimeUnavailable(rec, err, "docker"))

	require.Empty(t, rec.Header().Get("Retry-After"))
	_, msg := decodeHubError(t, rec)
	require.Contains(t, msg, "active_profile is unset or is not configured for this broker")
	require.Contains(t, msg, "reincarnate")
	require.NotContains(t, msg, "give the agent an explicit profile")
	require.NotContains(t, msg, "hub's stored profiles")
}

// A profile detail that is missing, not a string, or too long is not echoed
// and gets neutral text rather than "active_profile is unset"
// (ptone/scion#5685).
func TestWriteBrokerRuntimeUnavailable_ProfileUnresolvedBadProfileDetail(t *testing.T) {
	missingKeyBody := `{"error":{"code":"runtime_unavailable","message":"requested runtime profile cannot be resolved","details":{"reason":"profile_unresolved"}}}`
	cases := []struct {
		name string
		body string
	}{
		{name: "number", body: profileUnresolvedBody(`42`)},
		{name: "null", body: profileUnresolvedBody(`null`)},
		{name: "too_long", body: profileUnresolvedBody(`"` + strings.Repeat("p", maxRelayedProfileNameLen+1) + `"`)},
		{name: "missing_key", body: missingKeyBody},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			err := &brokerStatusError{StatusCode: http.StatusServiceUnavailable, Body: tc.body, RetryAfter: "30"}
			require.True(t, writeBrokerRuntimeUnavailable(rec, err, "docker"))
			require.Equal(t, http.StatusServiceUnavailable, rec.Code)
			require.Empty(t, rec.Header().Get("Retry-After"))
			code, msg := decodeHubError(t, rec)
			require.Equal(t, brokerCodeRuntimeUnavailable, code)
			require.Contains(t, msg, "The agent's runtime profile cannot be resolved on its runtime broker")
			require.Contains(t, msg, "restore the profile")
			require.Contains(t, msg, "reincarnate")
			require.NotContains(t, msg, "active_profile is unset")
			require.NotContains(t, msg, "choose an available profile")
			require.NotContains(t, msg, "ppp")
		})
	}

	t.Run("exact_max_len_relayed", func(t *testing.T) {
		exact := strings.Repeat("p", maxRelayedProfileNameLen)
		rec := httptest.NewRecorder()
		err := &brokerStatusError{StatusCode: http.StatusServiceUnavailable, Body: profileUnresolvedBody(`"` + exact + `"`)}
		require.True(t, writeBrokerRuntimeUnavailable(rec, err, "docker"))
		_, msg := decodeHubError(t, rec)
		require.Contains(t, msg, `Runtime profile "`+exact+`" cannot be resolved`)
	})
}

// Create-time profile_unresolved relays use create-appropriate wording
// ("choose an available profile" / "give the agent an explicit profile")
// whether or not broker.Profiles is populated, and use neutral text when the
// profile detail is missing, non-string, or too long (ptone/scion#5685, #5686).
func TestWriteCreateBrokerRuntimeUnavailable_ProfileUnresolvedMessages(t *testing.T) {
	brokerWithProfiles := &store.RuntimeBroker{
		Profiles: []store.BrokerProfile{
			{Name: "local", Type: "docker", Available: true},
		},
	}
	missingKeyBody := `{"error":{"code":"runtime_unavailable","message":"requested runtime profile cannot be resolved","details":{"reason":"profile_unresolved"}}}`

	t.Run("named_profile_without_broker_profiles", func(t *testing.T) {
		rec := httptest.NewRecorder()
		err := &brokerStatusError{StatusCode: http.StatusServiceUnavailable, Body: profileUnresolvedBody(`"gone"`), RetryAfter: "30"}
		require.True(t, writeCreateBrokerRuntimeUnavailable(rec, err, "", nil))
		require.Equal(t, http.StatusServiceUnavailable, rec.Code)
		require.Empty(t, rec.Header().Get("Retry-After"))
		code, msg := decodeHubError(t, rec)
		require.Equal(t, brokerCodeRuntimeUnavailable, code)
		require.Contains(t, msg, `Runtime profile "gone" cannot be resolved`)
		require.Contains(t, msg, "choose an available profile")
		require.NotContains(t, msg, "reincarnate")
		require.NotContains(t, msg, "available profiles:")
	})

	t.Run("named_profile_with_broker_profiles", func(t *testing.T) {
		rec := httptest.NewRecorder()
		err := &brokerStatusError{StatusCode: http.StatusServiceUnavailable, Body: profileUnresolvedBody(`"gone"`)}
		require.True(t, writeCreateBrokerRuntimeUnavailable(rec, err, "", brokerWithProfiles))
		_, msg := decodeHubError(t, rec)
		require.Contains(t, msg, `Runtime profile "gone" cannot be resolved`)
		require.Contains(t, msg, "choose an available profile")
		require.Contains(t, msg, "(available profiles: local)")
	})

	t.Run("unset_default_profile", func(t *testing.T) {
		rec := httptest.NewRecorder()
		err := &brokerStatusError{StatusCode: http.StatusServiceUnavailable, Body: profileUnresolvedBody(`""`)}
		require.True(t, writeCreateBrokerRuntimeUnavailable(rec, err, "", nil))
		_, msg := decodeHubError(t, rec)
		require.Contains(t, msg, "active_profile is unset or is not configured for this broker")
		require.Contains(t, msg, "give the agent an explicit profile")
		require.NotContains(t, msg, "reincarnate")
	})

	for _, tc := range []struct {
		name string
		body string
	}{
		{name: "bad_number", body: profileUnresolvedBody(`42`)},
		{name: "bad_null", body: profileUnresolvedBody(`null`)},
		{name: "too_long", body: profileUnresolvedBody(`"` + strings.Repeat("p", maxRelayedProfileNameLen+1) + `"`)},
		{name: "missing_key", body: missingKeyBody},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			err := &brokerStatusError{StatusCode: http.StatusServiceUnavailable, Body: tc.body}
			require.True(t, writeCreateBrokerRuntimeUnavailable(rec, err, "", brokerWithProfiles))
			require.Equal(t, http.StatusServiceUnavailable, rec.Code)
			require.Empty(t, rec.Header().Get("Retry-After"))
			code, msg := decodeHubError(t, rec)
			require.Equal(t, brokerCodeRuntimeUnavailable, code)
			require.Contains(t, msg, "The agent's runtime profile cannot be resolved on its runtime broker")
			require.Contains(t, msg, "choose an available profile")
			require.Contains(t, msg, "(available profiles: local)")
			require.NotContains(t, msg, "active_profile is unset")
			require.NotContains(t, msg, "reincarnate")
			require.NotContains(t, msg, "ppp")
		})
	}
}

// Without the reason, or with another reason, the generic retryable relay
// is unchanged.
func TestWriteBrokerRuntimeUnavailable_OtherReasonKeepsGenericRelay(t *testing.T) {
	for _, body := range []string{
		`{"error":{"code":"runtime_unavailable","message":"runtime \"kubernetes\" is not available on this broker"}}`,
		`{"error":{"code":"runtime_unavailable","message":"x","details":{"reason":"something_else","profile":"gone"}}}`,
	} {
		rec := httptest.NewRecorder()
		err := &brokerStatusError{StatusCode: http.StatusServiceUnavailable, Body: body, RetryAfter: "12"}
		require.True(t, writeBrokerRuntimeUnavailable(rec, err, "kubernetes"))
		require.Equal(t, "12", rec.Header().Get("Retry-After"))
		_, msg := decodeHubError(t, rec)
		require.Equal(t, brokerRuntimeUnavailableMessage("kubernetes"), msg)
	}
}

// The reason does not change the hub's classification of the answer as
// the broker's runtime_unavailable.
func TestBrokerProfileUnresolved_StillRuntimeUnavailable(t *testing.T) {
	err := &brokerStatusError{StatusCode: http.StatusServiceUnavailable, Body: profileUnresolvedBody(`"gone"`)}
	require.True(t, isBrokerRuntimeUnavailable(err))
	require.True(t, isStartRefusedBeforeCreate(err))
	require.True(t, shouldRevertRun(err))
	require.True(t, reincarnationStartLeftNoContainer(err))
	require.True(t, startDidNotHappen(err))
	require.True(t, startRefusedBeforeRun(err))
	require.False(t, isConfirmedStartNotActedOnError(err))
	detail, ok := brokerProfileUnresolved(err)
	require.True(t, ok)
	require.Equal(t, brokerProfileUnresolvedDetail{Profile: "gone"}, detail)
}
