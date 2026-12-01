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

package store

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFederatedWorkloadMarkerEmail(t *testing.T) {
	const issuer = "https://accounts.google.com/"
	const sub = "112233445566778899001"

	marker, err := FederatedWorkloadMarkerEmail(issuer, sub)
	require.NoError(t, err)

	sum := sha256.Sum256([]byte(sub))
	want := "fed+wl-" + hex.EncodeToString(sum[:20]) + "@accounts.google.com.invalid"
	assert.Equal(t, want, marker)

	// Determinism across trailing slashes and whitespace around subject.
	marker2, err := FederatedWorkloadMarkerEmail("https://accounts.google.com", "  "+sub+"  ")
	require.NoError(t, err)
	assert.Equal(t, marker, marker2)

	// Inside synthetic shape and recognized as workload marker.
	assert.True(t, IsFederatedSyntheticEmail(marker))
	assert.True(t, IsFederatedWorkloadMarker(marker))
	assert.True(t, IsFederatedWorkloadMarker(strings.ToUpper(marker)))

	// Different subjects produce different markers (and subjects are case-sensitive).
	other, err := FederatedWorkloadMarkerEmail(issuer, "repo:Org/Repo:ref:refs/heads/main")
	require.NoError(t, err)
	otherLower, err := FederatedWorkloadMarkerEmail(issuer, "repo:org/repo:ref:refs/heads/main")
	require.NoError(t, err)
	assert.NotEqual(t, marker, other)
	assert.NotEqual(t, other, otherLower, "subject hashing must be case-sensitive")

	// No collision with FederatedSyntheticEmail(uuid, ...).
	uid := uuid.NewString()
	synth, err := FederatedSyntheticEmail(uid, issuer)
	require.NoError(t, err)
	assert.True(t, IsFederatedSyntheticEmail(synth))
	assert.False(t, IsFederatedWorkloadMarker(synth))
	assert.NotEqual(t, marker, synth)

	// Edge cases for IsFederatedWorkloadMarker.
	assert.False(t, IsFederatedWorkloadMarker("fed+wl-@accounts.google.com.invalid"))
	assert.False(t, IsFederatedWorkloadMarker("fed+wl-abc@accounts.google.com"))
	assert.False(t, IsFederatedWorkloadMarker("alice@example.com"))
	assert.False(t, IsFederatedWorkloadMarker("not-an-email"))

	// Invalid inputs to FederatedWorkloadMarkerEmail.
	_, err = FederatedWorkloadMarkerEmail(issuer, "   ")
	assert.ErrorIs(t, err, ErrInvalidInput)
	_, err = FederatedWorkloadMarkerEmail("not a url", sub)
	assert.ErrorIs(t, err, ErrInvalidInput)
}

func TestUser_IsFederatedWorkload(t *testing.T) {
	marker, err := FederatedWorkloadMarkerEmail("https://accounts.google.com", "12345")
	require.NoError(t, err)
	personEmail := "alice@example.com"

	assert.False(t, (*User)(nil).IsFederatedWorkload())
	assert.False(t, (&User{Kind: UserKindHuman, FederatedEmail: &marker}).IsFederatedWorkload())
	assert.False(t, (&User{Kind: UserKindFederated}).IsFederatedWorkload())
	assert.False(t, (&User{Kind: UserKindFederated, FederatedEmail: &personEmail}).IsFederatedWorkload())
	assert.True(t, (&User{Kind: UserKindFederated, FederatedEmail: &marker}).IsFederatedWorkload())
}
