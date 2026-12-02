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

package opsettings

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseRuleProposalsDoc_DefaultsAndValidation(t *testing.T) {
	doc, err := ParseRuleProposalsDoc(json.RawMessage(`{}`))
	require.NoError(t, err)
	eff, err := doc.Resolve()
	require.NoError(t, err)
	assert.Equal(t, DefaultRuleProposalsMaxPendingPerAgent, eff.MaxPendingPerAgent)
	assert.Equal(t, DefaultRuleProposalsExpiryTTL, eff.ExpiryTTL)

	doc2, err := ParseRuleProposalsDoc(json.RawMessage(`{"max_pending_per_agent":25,"expiry_ttl":"12h"}`))
	require.NoError(t, err)
	eff2, err := doc2.Resolve()
	require.NoError(t, err)
	assert.Equal(t, 25, eff2.MaxPendingPerAgent)
	assert.Equal(t, 12*time.Hour, eff2.ExpiryTTL)

	_, err = ParseRuleProposalsDoc(json.RawMessage(`{"max_pending_per_agent":0}`))
	assert.Error(t, err)

	_, err = ParseRuleProposalsDoc(json.RawMessage(`{"expiry_ttl":"10s"}`))
	assert.Error(t, err)

	_, err = ParseRuleProposalsDoc(json.RawMessage(`{"unknown_field":true}`))
	assert.Error(t, err)
}
