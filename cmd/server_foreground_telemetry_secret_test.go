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

package cmd

import (
	"context"
	"errors"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// telemetrySecretTestBackend models GCPBackend's split between DB-backed
// metadata (GetMeta, FetchValues) and Get's SM-only recovery fallback when no
// Hub DB record exists.
type telemetrySecretTestBackend struct {
	secret.SecretBackend
	hubID      string
	dbMeta     *secret.SecretMeta
	dbMetaErr  error
	fetchVal   string
	fetchErr   error
	smOnlyVal  string // value returned by Get when dbMeta == nil (SM-only secret)
	getCalls   int
	fetchCalls int
}

func (b *telemetrySecretTestBackend) HubID() string { return b.hubID }

func (b *telemetrySecretTestBackend) Get(_ context.Context, name, scope, scopeID string) (*secret.SecretWithValue, error) {
	b.getCalls++
	if b.dbMeta != nil && b.dbMeta.Name == name && b.dbMeta.Scope == scope && b.dbMeta.ScopeID == scopeID {
		if b.fetchErr != nil {
			return nil, b.fetchErr
		}
		return &secret.SecretWithValue{SecretMeta: *b.dbMeta, Value: b.fetchVal}, nil
	}
	if b.smOnlyVal != "" && name == "scion-telemetry-gcp-credentials" && scope == secret.ScopeHub && scopeID == b.hubID {
		return &secret.SecretWithValue{
			SecretMeta: secret.SecretMeta{
				Name:       name,
				Scope:      scope,
				ScopeID:    scopeID,
				SecretType: store.SecretTypeInternal,
			},
			Value: b.smOnlyVal,
		}, nil
	}
	return nil, store.ErrNotFound
}

func (b *telemetrySecretTestBackend) GetMeta(_ context.Context, name, scope, scopeID string) (*secret.SecretMeta, error) {
	if b.dbMetaErr != nil {
		return nil, b.dbMetaErr
	}
	if b.dbMeta != nil && b.dbMeta.Name == name && b.dbMeta.Scope == scope && b.dbMeta.ScopeID == scopeID {
		cp := *b.dbMeta
		return &cp, nil
	}
	return nil, store.ErrNotFound
}

func (b *telemetrySecretTestBackend) FetchValues(_ context.Context, metas []secret.SecretMeta) (map[string]secret.FetchResult, error) {
	b.fetchCalls++
	out := make(map[string]secret.FetchResult, len(metas))
	for _, m := range metas {
		if b.dbMeta == nil || b.dbMeta.ID != m.ID || b.dbMeta.Name != m.Name || b.dbMeta.Scope != m.Scope || b.dbMeta.ScopeID != m.ScopeID {
			out[m.ID] = secret.FetchResult{Err: store.ErrNotFound}
			continue
		}
		if b.fetchErr != nil {
			out[m.ID] = secret.FetchResult{Err: b.fetchErr}
			continue
		}
		out[m.ID] = secret.FetchResult{Value: b.fetchVal}
	}
	return out, nil
}

func TestTelemetryGCPProjectFromSecret(t *testing.T) {
	const (
		hubID  = "hub-test-1"
		saJSON = `{"type":"service_account","project_id":"telemetry-proj-123"}`
	)

	deliverableMeta := func() *secret.SecretMeta {
		return &secret.SecretMeta{
			ID:         "sec-telemetry-1",
			Name:       "scion-telemetry-gcp-credentials",
			Scope:      secret.ScopeHub,
			ScopeID:    hubID,
			SecretType: store.SecretTypeFile,
			Target:     "~/.scion/telemetry-gcp-credentials.json",
			Version:    1,
		}
	}

	t.Run("ignores Secret Manager secret with no hub DB record", func(t *testing.T) {
		sb := &telemetrySecretTestBackend{
			hubID:     hubID,
			smOnlyVal: saJSON,
		}
		got := telemetryGCPProjectFromSecret(context.Background(), sb, hubID)
		if got != "" {
			t.Fatalf("telemetryGCPProjectFromSecret() = %q, want empty string for SM-only secret without DB record", got)
		}
		if sb.getCalls != 0 {
			t.Fatalf("expected Get not to be called (must use DB-backed GetMeta/FetchValues), got %d calls", sb.getCalls)
		}
	})

	t.Run("derives project ID from deliverable DB-backed hub file secret", func(t *testing.T) {
		sb := &telemetrySecretTestBackend{
			hubID:    hubID,
			dbMeta:   deliverableMeta(),
			fetchVal: saJSON,
		}
		got := telemetryGCPProjectFromSecret(context.Background(), sb, hubID)
		if got != "telemetry-proj-123" {
			t.Fatalf("telemetryGCPProjectFromSecret() = %q, want %q", got, "telemetry-proj-123")
		}
		if sb.getCalls != 0 {
			t.Fatalf("expected Get not to be called, got %d calls", sb.getCalls)
		}
		if sb.fetchCalls != 1 {
			t.Fatalf("expected 1 FetchValues call, got %d", sb.fetchCalls)
		}
	})

	t.Run("ignores non-deliverable DB records that agents cannot use", func(t *testing.T) {
		cases := []struct {
			name string
			meta *secret.SecretMeta
		}{
			{
				name: "environment secret with always injection mode",
				meta: &secret.SecretMeta{
					ID:            "sec-env",
					Name:          "scion-telemetry-gcp-credentials",
					Scope:         secret.ScopeHub,
					ScopeID:       hubID,
					SecretType:    store.SecretTypeEnvironment,
					InjectionMode: store.InjectionModeAlways,
					Target:        "scion-telemetry-gcp-credentials",
				},
			},
			{
				name: "file secret with non-canonical target",
				meta: &secret.SecretMeta{
					ID:         "sec-wrong-target",
					Name:       "scion-telemetry-gcp-credentials",
					Scope:      secret.ScopeHub,
					ScopeID:    hubID,
					SecretType: store.SecretTypeFile,
					Target:     "/etc/other-creds.json",
				},
			},
			{
				name: "on_demand secret",
				meta: &secret.SecretMeta{
					ID:         "sec-ondemand",
					Name:       "scion-telemetry-gcp-credentials",
					Scope:      secret.ScopeHub,
					ScopeID:    hubID,
					SecretType: store.SecretTypeOnDemand,
					Target:     "scion-telemetry-gcp-credentials",
				},
			},
			{
				name: "internal secret",
				meta: &secret.SecretMeta{
					ID:         "sec-internal",
					Name:       "scion-telemetry-gcp-credentials",
					Scope:      secret.ScopeHub,
					ScopeID:    hubID,
					SecretType: store.SecretTypeInternal,
				},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				sb := &telemetrySecretTestBackend{
					hubID:    hubID,
					dbMeta:   tc.meta,
					fetchVal: saJSON,
				}
				got := telemetryGCPProjectFromSecret(context.Background(), sb, hubID)
				if got != "" {
					t.Fatalf("telemetryGCPProjectFromSecret() = %q, want empty string", got)
				}
				if sb.fetchCalls != 0 {
					t.Fatalf("expected FetchValues not to be called for non-deliverable metadata, got %d calls", sb.fetchCalls)
				}
			})
		}
	})

	t.Run("returns empty when FetchValues fails", func(t *testing.T) {
		sb := &telemetrySecretTestBackend{
			hubID:    hubID,
			dbMeta:   deliverableMeta(),
			fetchErr: errors.New("secret manager unavailable"),
		}
		if got := telemetryGCPProjectFromSecret(context.Background(), sb, hubID); got != "" {
			t.Fatalf("telemetryGCPProjectFromSecret() = %q, want empty string on fetch error", got)
		}
	})

	t.Run("returns empty for nil backend", func(t *testing.T) {
		if got := telemetryGCPProjectFromSecret(context.Background(), nil, hubID); got != "" {
			t.Fatalf("telemetryGCPProjectFromSecret(nil) = %q, want empty string", got)
		}
	})
}
