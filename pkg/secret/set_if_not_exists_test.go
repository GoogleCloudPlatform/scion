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
	"fmt"
	"sync"
	"sync/atomic"
	"testing"

	smpb "cloud.google.com/go/secretmanager/apiv1/secretmanagerpb"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestLocalBackend_SetIfNotExists(t *testing.T) {
	backend, _ := createTestBackend(t)
	ctx := context.Background()

	in1 := &SetSecretInput{
		Name:          "artifact_link_token_kek",
		Value:         "first-value",
		SecretType:    store.SecretTypeInternal,
		Scope:         store.ScopeHub,
		ScopeID:       backend.HubID(),
		InjectionMode: store.InjectionModeAsNeeded,
	}
	created, meta, err := backend.SetIfNotExists(ctx, in1)
	if err != nil {
		t.Fatalf("first SetIfNotExists failed: %v", err)
	}
	if !created || meta == nil {
		t.Fatalf("first SetIfNotExists = (%v, %v), want (true, non-nil)", created, meta)
	}

	in2 := *in1
	in2.Value = "second-value"
	created, _, err = backend.SetIfNotExists(ctx, &in2)
	if err != nil {
		t.Fatalf("second SetIfNotExists failed: %v", err)
	}
	if created {
		t.Fatal("second SetIfNotExists unexpectedly reported created=true")
	}

	sv, err := backend.Get(ctx, in1.Name, in1.Scope, in1.ScopeID)
	if err != nil {
		t.Fatalf("Get failed: %v", err)
	}
	if sv.Value != "first-value" {
		t.Fatalf("Get value = %q, want %q", sv.Value, "first-value")
	}
}

func TestLocalBackend_SetIfNotExists_Concurrent(t *testing.T) {
	backend, _ := createTestBackend(t)
	ctx := context.Background()

	const workers = 8
	var createdCount atomic.Int32
	var winningVal atomic.Value
	var wg sync.WaitGroup
	start := make(chan struct{})

	for i := range workers {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			<-start
			val := fmt.Sprintf("kek-value-%d", id)
			created, _, err := backend.SetIfNotExists(ctx, &SetSecretInput{
				Name:          "artifact_link_token_kek",
				Value:         val,
				SecretType:    store.SecretTypeInternal,
				Scope:         store.ScopeHub,
				ScopeID:       backend.HubID(),
				InjectionMode: store.InjectionModeAsNeeded,
			})
			if err != nil {
				t.Errorf("worker %d SetIfNotExists error: %v", id, err)
				return
			}
			if created {
				createdCount.Add(1)
				winningVal.Store(val)
			}
		}(i)
	}
	close(start)
	wg.Wait()

	if got := createdCount.Load(); got != 1 {
		t.Fatalf("createdCount = %d, want exactly 1", got)
	}
	sv, err := backend.Get(ctx, "artifact_link_token_kek", store.ScopeHub, backend.HubID())
	if err != nil {
		t.Fatalf("Get failed: %v", err)
	}
	if want := winningVal.Load().(string); sv.Value != want {
		t.Fatalf("stored value = %q, want winner %q", sv.Value, want)
	}
}

type countingSMClient struct {
	*mockSMClient
	addVersionCalls   atomic.Int32
	forceAlreadyExist atomic.Bool
}

func (c *countingSMClient) CreateSecret(ctx context.Context, req *smpb.CreateSecretRequest) (*smpb.Secret, error) {
	if c.forceAlreadyExist.Load() {
		return nil, status.Error(codes.AlreadyExists, "secret already exists")
	}
	return c.mockSMClient.CreateSecret(ctx, req)
}

func (c *countingSMClient) AddSecretVersion(ctx context.Context, req *smpb.AddSecretVersionRequest) (*smpb.SecretVersion, error) {
	c.addVersionCalls.Add(1)
	return c.mockSMClient.AddSecretVersion(ctx, req)
}

func TestGCPBackend_SetIfNotExists(t *testing.T) {
	backend, mockSM := createTestGCPBackend(t)
	counting := &countingSMClient{mockSMClient: mockSM}
	backend.smClient = counting
	ctx := context.Background()

	in1 := &SetSecretInput{
		Name:          "artifact_link_token_kek",
		Value:         "first-gcp-kek",
		SecretType:    store.SecretTypeInternal,
		Scope:         store.ScopeHub,
		ScopeID:       backend.HubID(),
		InjectionMode: store.InjectionModeAsNeeded,
	}
	created, meta, err := backend.SetIfNotExists(ctx, in1)
	if err != nil {
		t.Fatalf("first SetIfNotExists failed: %v", err)
	}
	if !created || meta == nil {
		t.Fatalf("first SetIfNotExists = (%v, %v), want (true, non-nil)", created, meta)
	}
	if got := counting.addVersionCalls.Load(); got != 1 {
		t.Fatalf("AddSecretVersion calls = %d, want 1", got)
	}

	// Second call sees existing DB metadata and returns without touching SM.
	in2 := *in1
	in2.Value = "second-gcp-kek"
	created, _, err = backend.SetIfNotExists(ctx, &in2)
	if err != nil {
		t.Fatalf("second SetIfNotExists failed: %v", err)
	}
	if created {
		t.Fatal("second SetIfNotExists unexpectedly reported created=true")
	}
	if got := counting.addVersionCalls.Load(); got != 1 {
		t.Fatalf("AddSecretVersion calls after second call = %d, want 1", got)
	}
	sv, err := backend.Get(ctx, in1.Name, in1.Scope, in1.ScopeID)
	if err != nil {
		t.Fatalf("Get failed: %v", err)
	}
	if sv.Value != "first-gcp-kek" {
		t.Fatalf("Get value = %q, want %q", sv.Value, "first-gcp-kek")
	}
}

func TestGCPBackend_SetIfNotExists_AlreadyExistsRaceDoesNotAddVersion(t *testing.T) {
	backend, mockSM := createTestGCPBackend(t)
	counting := &countingSMClient{mockSMClient: mockSM}
	counting.forceAlreadyExist.Store(true)
	backend.smClient = counting
	ctx := context.Background()

	created, meta, err := backend.SetIfNotExists(ctx, &SetSecretInput{
		Name:          "artifact_link_token_kek",
		Value:         "racing-kek",
		SecretType:    store.SecretTypeInternal,
		Scope:         store.ScopeHub,
		ScopeID:       backend.HubID(),
		InjectionMode: store.InjectionModeAsNeeded,
	})
	if err != nil {
		t.Fatalf("SetIfNotExists on AlreadyExists returned error: %v", err)
	}
	if created || meta != nil {
		t.Fatalf("SetIfNotExists on AlreadyExists = (%v, %v), want (false, nil)", created, meta)
	}
	if got := counting.addVersionCalls.Load(); got != 0 {
		t.Fatalf("AddSecretVersion calls on AlreadyExists = %d, want 0", got)
	}
}

func TestGCPBackend_SetIfNotExists_Concurrent(t *testing.T) {
	backend, mockSM := createTestGCPBackend(t)
	counting := &countingSMClient{mockSMClient: mockSM}
	backend.smClient = counting
	ctx := context.Background()

	const workers = 8
	var createdCount atomic.Int32
	var winningVal atomic.Value
	var wg sync.WaitGroup
	start := make(chan struct{})

	for i := range workers {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			<-start
			val := fmt.Sprintf("gcp-kek-%d", id)
			created, _, err := backend.SetIfNotExists(ctx, &SetSecretInput{
				Name:          "artifact_link_token_kek",
				Value:         val,
				SecretType:    store.SecretTypeInternal,
				Scope:         store.ScopeHub,
				ScopeID:       backend.HubID(),
				InjectionMode: store.InjectionModeAsNeeded,
			})
			if err != nil {
				t.Errorf("worker %d SetIfNotExists error: %v", id, err)
				return
			}
			if created {
				createdCount.Add(1)
				winningVal.Store(val)
			}
		}(i)
	}
	close(start)
	wg.Wait()

	if got := createdCount.Load(); got != 1 {
		t.Fatalf("createdCount = %d, want 1", got)
	}
	if got := counting.addVersionCalls.Load(); got != 1 {
		t.Fatalf("AddSecretVersion calls = %d, want 1", got)
	}
	sv, err := backend.Get(ctx, "artifact_link_token_kek", store.ScopeHub, backend.HubID())
	if err != nil {
		t.Fatalf("Get failed: %v", err)
	}
	if want := winningVal.Load().(string); sv.Value != want {
		t.Fatalf("stored value = %q, want winner %q", sv.Value, want)
	}
}
