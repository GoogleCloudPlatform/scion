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

package secret

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"testing"

	smpb "cloud.google.com/go/secretmanager/apiv1/secretmanagerpb"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// versionedMockSMClient implements SMClient + smVersionManager with per-version
// state tracking so tests can verify DisablePriorVersions and Delete behavior.
type versionedMockSMClient struct {
	mu          sync.Mutex
	secrets     map[string]*smpb.Secret
	versions    map[string][]*mockSMVersion
	failDisable map[string]error // version resource name -> injected error
}

type mockSMVersion struct {
	name  string
	num   int64
	state smpb.SecretVersion_State
	data  []byte
}

func newVersionedMockSMClient() *versionedMockSMClient {
	return &versionedMockSMClient{
		secrets:     make(map[string]*smpb.Secret),
		versions:    make(map[string][]*mockSMVersion),
		failDisable: make(map[string]error),
	}
}

func (m *versionedMockSMClient) CreateSecret(_ context.Context, req *smpb.CreateSecretRequest) (*smpb.Secret, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	fullName := fmt.Sprintf("%s/secrets/%s", req.Parent, req.SecretId)
	if _, exists := m.secrets[fullName]; exists {
		return nil, status.Errorf(codes.AlreadyExists, "secret %s already exists", fullName)
	}
	sec := &smpb.Secret{
		Name:        fullName,
		Replication: req.Secret.Replication,
		Labels:      req.Secret.Labels,
	}
	m.secrets[fullName] = sec
	return sec, nil
}

func (m *versionedMockSMClient) AddSecretVersion(_ context.Context, req *smpb.AddSecretVersionRequest) (*smpb.SecretVersion, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if _, exists := m.secrets[req.Parent]; !exists {
		return nil, status.Errorf(codes.NotFound, "secret %s not found", req.Parent)
	}
	nextNum := int64(len(m.versions[req.Parent]) + 1)
	vName := fmt.Sprintf("%s/versions/%d", req.Parent, nextNum)
	cp := append([]byte(nil), req.Payload.Data...)
	m.versions[req.Parent] = append(m.versions[req.Parent], &mockSMVersion{
		name:  vName,
		num:   nextNum,
		state: smpb.SecretVersion_ENABLED,
		data:  cp,
	})
	return &smpb.SecretVersion{
		Name:  vName,
		State: smpb.SecretVersion_ENABLED,
	}, nil
}

func (m *versionedMockSMClient) AccessSecretVersion(_ context.Context, req *smpb.AccessSecretVersionRequest) (*smpb.AccessSecretVersionResponse, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	parent, verPart, ok := strings.Cut(req.Name, "/versions/")
	if !ok {
		return nil, status.Errorf(codes.InvalidArgument, "invalid version name %q", req.Name)
	}
	list := m.versions[parent]
	if len(list) == 0 {
		return nil, status.Errorf(codes.NotFound, "secret %s not found", parent)
	}
	if verPart == "latest" {
		// Real GCP Secret Manager: versions/latest is an alias to the most
		// recently created SecretVersion regardless of state. Accessing it
		// when that version is DISABLED or DESTROYED fails with
		// FAILED_PRECONDITION (it never falls back to an older ENABLED version).
		latest := list[len(list)-1]
		if latest.state != smpb.SecretVersion_ENABLED {
			return nil, status.Errorf(codes.FailedPrecondition, "version %s is not enabled", latest.name)
		}
		return &smpb.AccessSecretVersionResponse{
			Name:    latest.name,
			Payload: &smpb.SecretPayload{Data: append([]byte(nil), latest.data...)},
		}, nil
	}
	wantNum, err := strconv.ParseInt(verPart, 10, 64)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid version %q", verPart)
	}
	for _, v := range list {
		if v.num == wantNum {
			if v.state != smpb.SecretVersion_ENABLED {
				return nil, status.Errorf(codes.FailedPrecondition, "version %s is not enabled", v.name)
			}
			return &smpb.AccessSecretVersionResponse{
				Name:    v.name,
				Payload: &smpb.SecretPayload{Data: append([]byte(nil), v.data...)},
			}, nil
		}
	}
	return nil, status.Errorf(codes.NotFound, "version %s not found", req.Name)
}

func (m *versionedMockSMClient) DeleteSecret(_ context.Context, req *smpb.DeleteSecretRequest) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if _, exists := m.secrets[req.Name]; !exists {
		return status.Errorf(codes.NotFound, "secret %s not found", req.Name)
	}
	delete(m.secrets, req.Name)
	delete(m.versions, req.Name)
	return nil
}

func (m *versionedMockSMClient) GetSecret(_ context.Context, req *smpb.GetSecretRequest) (*smpb.Secret, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	sec, exists := m.secrets[req.Name]
	if !exists {
		return nil, status.Errorf(codes.NotFound, "secret %s not found", req.Name)
	}
	return sec, nil
}

func (m *versionedMockSMClient) ListSecretVersions(_ context.Context, req *smpb.ListSecretVersionsRequest) ([]*smpb.SecretVersion, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if _, exists := m.secrets[req.Parent]; !exists {
		return nil, status.Errorf(codes.NotFound, "secret %s not found", req.Parent)
	}
	var out []*smpb.SecretVersion
	for _, v := range m.versions[req.Parent] {
		if req.Filter == "state:ENABLED" && v.state != smpb.SecretVersion_ENABLED {
			continue
		}
		out = append(out, &smpb.SecretVersion{
			Name:  v.name,
			State: v.state,
		})
	}
	return out, nil
}

func (m *versionedMockSMClient) DisableSecretVersion(_ context.Context, req *smpb.DisableSecretVersionRequest) (*smpb.SecretVersion, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if err, fail := m.failDisable[req.Name]; fail {
		return nil, err
	}
	parent, _, ok := strings.Cut(req.Name, "/versions/")
	if !ok {
		return nil, status.Errorf(codes.InvalidArgument, "invalid version name %q", req.Name)
	}
	for _, v := range m.versions[parent] {
		if v.name == req.Name {
			if v.state != smpb.SecretVersion_ENABLED {
				return nil, status.Errorf(codes.FailedPrecondition, "version %s already not enabled", req.Name)
			}
			v.state = smpb.SecretVersion_DISABLED
			return &smpb.SecretVersion{Name: v.name, State: v.state}, nil
		}
	}
	return nil, status.Errorf(codes.NotFound, "version %s not found", req.Name)
}

func (m *versionedMockSMClient) Close() error { return nil }

func TestGCPBackend_DisablePriorVersions(t *testing.T) {
	ctx := context.Background()
	s, err := newTestStore(":memory:")
	if err != nil {
		t.Fatalf("newTestStore: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })

	// LocalBackend overwrites in place and does not implement PriorVersionDisabler.
	var localBackend SecretBackend = NewLocalBackend(s, "hub-local", "")
	if _, ok := localBackend.(PriorVersionDisabler); ok {
		t.Fatalf("LocalBackend should not implement PriorVersionDisabler")
	}

	mock := newVersionedMockSMClient()
	b := NewGCPBackendWithClient(s, mock, "test-proj", "hub-12345678")

	projectID := tid("proj-ssh-versions")
	var lastMeta *SecretMeta
	for i := 1; i <= 3; i++ {
		_, meta, err := b.Set(ctx, &SetSecretInput{
			Name:       store.ProjectGitSSHKeySecretName,
			Value:      fmt.Sprintf("envelope-v%d", i),
			SecretType: store.SecretTypeInternal,
			Scope:      ScopeProject,
			ScopeID:    projectID,
		})
		if err != nil {
			t.Fatalf("Set v%d: %v", i, err)
		}
		lastMeta = meta
	}

	smPath := b.smSecretPath(b.gcpSecretName(store.ProjectGitSSHKeySecretName, ScopeProject, projectID))

	// All 3 versions exist and are enabled before DisablePriorVersions.
	disabled, err := b.DisablePriorVersions(ctx, store.ProjectGitSSHKeySecretName, ScopeProject, projectID, lastMeta.BackendVersion)
	if err != nil {
		t.Fatalf("DisablePriorVersions: %v", err)
	}
	if disabled != 2 {
		t.Fatalf("disabled = %d, want 2", disabled)
	}

	// Versions 1 and 2 must be DISABLED; version 3 must remain ENABLED.
	vers := mock.versions[smPath]
	if len(vers) != 3 {
		t.Fatalf("version count = %d, want 3", len(vers))
	}
	if vers[0].state != smpb.SecretVersion_DISABLED || vers[1].state != smpb.SecretVersion_DISABLED {
		t.Fatalf("prior versions states = (%v, %v), want both DISABLED", vers[0].state, vers[1].state)
	}
	if vers[2].state != smpb.SecretVersion_ENABLED {
		t.Fatalf("latest version state = %v, want ENABLED", vers[2].state)
	}

	// Get still reads the latest enabled version.
	got, err := b.Get(ctx, store.ProjectGitSSHKeySecretName, ScopeProject, projectID)
	if err != nil {
		t.Fatalf("Get after DisablePriorVersions: %v", err)
	}
	if got.Value != "envelope-v3" {
		t.Fatalf("Get value = %q, want %q", got.Value, "envelope-v3")
	}

	// Calling DisablePriorVersions again when only 1 version is enabled is a no-op.
	disabled, err = b.DisablePriorVersions(ctx, store.ProjectGitSSHKeySecretName, ScopeProject, projectID, lastMeta.BackendVersion)
	if err != nil || disabled != 0 {
		t.Fatalf("idempotent DisablePriorVersions = (%d, %v), want (0, nil)", disabled, err)
	}

	// Partial failure: add v4 and v5, fail disabling v3, verify v4 is still disabled and error is returned.
	for i := 4; i <= 5; i++ {
		_, meta, err := b.Set(ctx, &SetSecretInput{
			Name:       store.ProjectGitSSHKeySecretName,
			Value:      fmt.Sprintf("envelope-v%d", i),
			SecretType: store.SecretTypeInternal,
			Scope:      ScopeProject,
			ScopeID:    projectID,
		})
		if err != nil {
			t.Fatalf("Set v%d: %v", i, err)
		}
		lastMeta = meta
	}
	v3Name := smPath + "/versions/3"
	mock.failDisable[v3Name] = status.Error(codes.Internal, "transient sm error")

	disabled, err = b.DisablePriorVersions(ctx, store.ProjectGitSSHKeySecretName, ScopeProject, projectID, lastMeta.BackendVersion)
	if err == nil {
		t.Fatalf("expected error from partial failure, got nil")
	}
	if disabled != 1 {
		t.Fatalf("disabled = %d, want 1 (v4 disabled despite v3 error)", disabled)
	}
	if mock.versions[smPath][3].state != smpb.SecretVersion_DISABLED {
		t.Fatalf("v4 state = %v, want DISABLED", mock.versions[smPath][3].state)
	}
	if mock.versions[smPath][4].state != smpb.SecretVersion_ENABLED {
		t.Fatalf("v5 state = %v, want ENABLED", mock.versions[smPath][4].state)
	}

	// Delete removes the entire secret container and all versions.
	if err := b.Delete(ctx, store.ProjectGitSSHKeySecretName, ScopeProject, projectID); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, exists := mock.secrets[smPath]; exists {
		t.Fatalf("secret container %s still exists after Delete", smPath)
	}
	if _, exists := mock.versions[smPath]; exists {
		t.Fatalf("secret versions for %s still exist after Delete", smPath)
	}

	// DisablePriorVersions on a deleted/non-existent secret returns (0, nil).
	disabled, err = b.DisablePriorVersions(ctx, store.ProjectGitSSHKeySecretName, ScopeProject, projectID, lastMeta.BackendVersion)
	if err != nil || disabled != 0 {
		t.Fatalf("DisablePriorVersions after Delete = (%d, %v), want (0, nil)", disabled, err)
	}

	// PermissionDenied is wrapped as *PermissionError.
	if _, _, err := b.Set(ctx, &SetSecretInput{
		Name:       store.ProjectGitSSHKeySecretName,
		Value:      "v1",
		SecretType: store.SecretTypeInternal,
		Scope:      ScopeProject,
		ScopeID:    projectID,
	}); err != nil {
		t.Fatalf("re-Set v1: %v", err)
	}
	_, metaV2, err := b.Set(ctx, &SetSecretInput{
		Name:       store.ProjectGitSSHKeySecretName,
		Value:      "v2",
		SecretType: store.SecretTypeInternal,
		Scope:      ScopeProject,
		ScopeID:    projectID,
	})
	if err != nil {
		t.Fatalf("re-Set v2: %v", err)
	}
	mock.failDisable = map[string]error{
		smPath + "/versions/1": status.Error(codes.PermissionDenied, "denied"),
	}
	_, err = b.DisablePriorVersions(ctx, store.ProjectGitSSHKeySecretName, ScopeProject, projectID, metaV2.BackendVersion)
	var permErr *PermissionError
	if !errors.As(err, &permErr) {
		t.Fatalf("expected *PermissionError, got %T: %v", err, err)
	}
}

func TestGCPBackend_DisablePriorVersions_EmptyKeepVersionIsNoOp(t *testing.T) {
	ctx := context.Background()
	st, err := newTestStore(":memory:")
	if err != nil {
		t.Fatalf("newTestStore: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	mock := newVersionedMockSMClient()
	b := NewGCPBackendWithClient(st, mock, "test-proj", "hub-1")

	projectID := tid("proj-empty-keep")
	for i := 1; i <= 3; i++ {
		if _, _, err := b.Set(ctx, &SetSecretInput{
			Name:       store.ProjectGitSSHKeySecretName,
			Value:      fmt.Sprintf("envelope-v%d", i),
			SecretType: store.SecretTypeInternal,
			Scope:      ScopeProject,
			ScopeID:    projectID,
		}); err != nil {
			t.Fatalf("Set v%d: %v", i, err)
		}
	}

	disabled, err := b.DisablePriorVersions(ctx, store.ProjectGitSSHKeySecretName, ScopeProject, projectID, "")
	if err != nil || disabled != 0 {
		t.Fatalf("DisablePriorVersions(empty keepVersion) = (%d, %v), want (0, nil)", disabled, err)
	}

	smPath := b.smSecretPath(b.gcpSecretName(store.ProjectGitSSHKeySecretName, ScopeProject, projectID))
	for i, v := range mock.versions[smPath] {
		if v.state != smpb.SecretVersion_ENABLED {
			t.Errorf("v%d state = %v, want ENABLED (empty keepVersion must disable nothing)", i+1, v.state)
		}
	}
}

func TestGCPBackend_DisablePriorVersions_ConcurrentInterleavingKeepsCommittedVersion(t *testing.T) {
	ctx := context.Background()
	st, err := newTestStore(":memory:")
	if err != nil {
		t.Fatalf("newTestStore: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	mock := newVersionedMockSMClient()
	b := NewGCPBackendWithClient(st, mock, "test-proj", "hub-1")

	projectID := tid("proj-interleave")
	// Write versions 1..9 as prior history.
	for i := 1; i <= 9; i++ {
		_, _, err := b.Set(ctx, &SetSecretInput{
			Name:       store.ProjectGitSSHKeySecretName,
			Value:      fmt.Sprintf("envelope-v%d", i),
			SecretType: store.SecretTypeInternal,
			Scope:      ScopeProject,
			ScopeID:    projectID,
		})
		if err != nil {
			t.Fatalf("Set v%d: %v", i, err)
		}
	}

	// Concurrent rotation interleaving: request A writes v10, request B writes v11.
	_, metaA, err := b.Set(ctx, &SetSecretInput{
		Name:       store.ProjectGitSSHKeySecretName,
		Value:      "envelope-A-v10",
		SecretType: store.SecretTypeInternal,
		Scope:      ScopeProject,
		ScopeID:    projectID,
	})
	if err != nil {
		t.Fatalf("Set A v10: %v", err)
	}
	if metaA == nil || !strings.HasSuffix(metaA.BackendVersion, "/versions/10") {
		t.Fatalf("metaA.BackendVersion = %q, want suffix /versions/10", metaA.BackendVersion)
	}
	_, metaB, err := b.Set(ctx, &SetSecretInput{
		Name:       store.ProjectGitSSHKeySecretName,
		Value:      "envelope-B-v11",
		SecretType: store.SecretTypeInternal,
		Scope:      ScopeProject,
		ScopeID:    projectID,
	})
	if err != nil {
		t.Fatalf("Set B v11: %v", err)
	}
	if metaB == nil || !strings.HasSuffix(metaB.BackendVersion, "/versions/11") {
		t.Fatalf("metaB.BackendVersion = %q, want suffix /versions/11", metaB.BackendVersion)
	}

	// Request A wins CAS and disables only versions strictly older than v10.
	disabled, err := b.DisablePriorVersions(ctx, store.ProjectGitSSHKeySecretName, ScopeProject, projectID, metaA.BackendVersion)
	if err != nil {
		t.Fatalf("DisablePriorVersions(v10): %v", err)
	}
	if disabled != 9 {
		t.Fatalf("disabled = %d, want 9 (v1..v9)", disabled)
	}

	smPath := b.smSecretPath(b.gcpSecretName(store.ProjectGitSSHKeySecretName, ScopeProject, projectID))
	vers := mock.versions[smPath]
	for i := 0; i < 9; i++ {
		if vers[i].state != smpb.SecretVersion_DISABLED {
			t.Errorf("v%d state = %v, want DISABLED", i+1, vers[i].state)
		}
	}
	// v10 (the version committed by A) MUST remain ENABLED alongside v11.
	if vers[9].state != smpb.SecretVersion_ENABLED {
		t.Fatalf("v10 state = %v, want ENABLED", vers[9].state)
	}
	if vers[10].state != smpb.SecretVersion_ENABLED {
		t.Fatalf("v11 state = %v, want ENABLED", vers[10].state)
	}
}
