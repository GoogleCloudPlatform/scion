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

package provider_test

import (
	"context"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/systemone/provider"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type stubAttestedAdapter struct {
	name            string
	version         string
	defaultEndpoint string
	recs            []provider.BatchAttestation
}

func (s *stubAttestedAdapter) Name() string            { return s.name }
func (s *stubAttestedAdapter) Version() string         { return s.version }
func (s *stubAttestedAdapter) DefaultEndpoint() string { return s.defaultEndpoint }
func (s *stubAttestedAdapter) Capabilities(provider.InstanceView) (provider.Capabilities, error) {
	return provider.Capabilities{MaxQuestionsPerRequest: 64}, nil
}
func (s *stubAttestedAdapter) Validate(provider.InstanceView, provider.RuleSpec) error { return nil }
func (s *stubAttestedAdapter) Invoke(context.Context, provider.Transport, provider.InstanceView, provider.ModelRequest) (provider.ModelResult, error) {
	return provider.ModelResult{}, nil
}
func (s *stubAttestedAdapter) BatchAttestations() []provider.BatchAttestation { return s.recs }

func TestBatchAttestationLookupAndFailClosedOptions(t *testing.T) {
	key := provider.BatchAttestationKey{
		Adapter:        "stub",
		AdapterVersion: "0.1.0",
		Model:          "model-v1",
		Endpoint:       "https://api.example.com",
		Location:       "",
	}
	adapter := &stubAttestedAdapter{
		name:            "stub",
		version:         "0.1.0",
		defaultEndpoint: "https://api.example.com",
		recs: []provider.BatchAttestation{{
			Key:            key,
			MaxQuestions:   16,
			ManifestSHA256: "deadbeef",
		}},
	}

	// Exact match succeeds (including empty endpoint falling back to DefaultEndpoint and non-shaping OptionSecretScope).
	rec, ok := provider.LookupBatchAttestation(adapter, provider.InstanceView{
		Model:   "model-v1",
		Options: map[string]string{provider.OptionSecretScope: provider.SecretScopeHub},
	})
	require.True(t, ok)
	assert.Equal(t, 16, rec.MaxQuestions)

	// Canonical endpoint normalization matches uppercase/trailing-slash equivalent.
	_, ok = provider.LookupBatchAttestation(adapter, provider.InstanceView{
		Model:    "model-v1",
		Endpoint: "HTTPS://API.EXAMPLE.COM/",
	})
	assert.True(t, ok, "canonical equivalent of default endpoint must match")

	// I-2: custom endpoint runs singleton until attested.
	_, ok = provider.LookupBatchAttestation(adapter, provider.InstanceView{
		Model:    "model-v1",
		Endpoint: "https://custom.example.com",
	})
	assert.False(t, ok, "custom endpoint must fail closed to singleton")

	// I-2: different location runs singleton until attested.
	_, ok = provider.LookupBatchAttestation(adapter, provider.InstanceView{
		Model:    "model-v1",
		Location: "us-central1",
	})
	assert.False(t, ok, "unattested location must fail closed to singleton")

	// R2: unknown extra option (e.g. quota_project) changes OptionsDigest -> fail-closed (singleton).
	_, ok = provider.LookupBatchAttestation(adapter, provider.InstanceView{
		Model:   "model-v1",
		Options: map[string]string{"quota_project": "my-proj"},
	})
	assert.False(t, ok, "unknown extra option must fail closed to singleton")

	// Model change invalidates attestation.
	_, ok = provider.LookupBatchAttestation(adapter, provider.InstanceView{Model: "model-v2"})
	assert.False(t, ok)

	// Adapter version bump invalidates attestation.
	bumped := &stubAttestedAdapter{
		name:            "stub",
		version:         "0.2.0",
		defaultEndpoint: "https://api.example.com",
		recs:            adapter.recs,
	}
	_, ok = provider.LookupBatchAttestation(bumped, provider.InstanceView{Model: "model-v1"})
	assert.False(t, ok)

	// Served version mismatch note is in the closed note set.
	assert.True(t, provider.IsValidNote(provider.NoteServedVersionMismatch))
	assert.Contains(t, provider.AllNotes(), provider.NoteServedVersionMismatch)
}
