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

package hubstorefakes

import (
	"context"
	"errors"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubtestutil"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func TestHookStore_NilFaultAlwaysActive(t *testing.T) {
	ctx := context.Background()
	wantErr := errors.New("injected get user")
	inner := &HookStore{
		OnGetUser: func(_ context.Context, id string) (*store.User, error) {
			return &store.User{ID: id}, nil
		},
	}
	h := &HookStore{
		Store: inner,
		OnGetUser: func(_ context.Context, _ string) (*store.User, error) {
			return nil, wantErr
		},
	}
	if _, err := h.GetUser(ctx, "u1"); !errors.Is(err, wantErr) {
		t.Fatalf("GetUser with nil Fault: got err %v, want %v", err, wantErr)
	}
}

func TestHookStore_FaultSwitchGatesHook(t *testing.T) {
	ctx := context.Background()
	wantErr := errors.New("injected ping")
	inner := &HookStore{
		OnPing: func(_ context.Context) error { return nil },
	}
	sw := &hubtestutil.StoreFaultSwitch{}
	h := &HookStore{
		Store: inner,
		Fault: sw,
		OnPing: func(_ context.Context) error {
			return wantErr
		},
	}
	if err := h.Ping(ctx); err != nil {
		t.Fatalf("Ping before Arm: got err %v, want nil", err)
	}
	sw.Arm()
	if err := h.Ping(ctx); !errors.Is(err, wantErr) {
		t.Fatalf("Ping after Arm: got err %v, want %v", err, wantErr)
	}
}

func TestHookStore_UnsetHookDelegates(t *testing.T) {
	ctx := context.Background()
	inner := &HookStore{
		OnGetAgent: func(_ context.Context, id string) (*store.Agent, error) {
			return &store.Agent{ID: id}, nil
		},
	}
	h := &HookStore{Store: inner}
	got, err := h.GetAgent(ctx, "a1")
	if err != nil || got == nil || got.ID != "a1" {
		t.Fatalf("GetAgent unset hook: got (%+v, %v), want (ID=a1, nil)", got, err)
	}
}

func TestHookStore_WithTxHook(t *testing.T) {
	ctx := context.Background()
	inner := &HookStore{
		OnWithTx: func(ctx context.Context, fn func(tx store.Store) error) error {
			return fn(&HookStore{
				OnDeleteAgent: func(_ context.Context, _ string) error { return nil },
			})
		},
	}
	wantErr := errors.New("injected tx delete")
	h := &HookStore{
		Store: inner,
		OnWithTx: func(ctx context.Context, fn func(tx store.Store) error) error {
			return inner.WithTx(ctx, func(tx store.Store) error {
				return fn(&HookStore{
					Store: tx,
					OnDeleteAgent: func(_ context.Context, _ string) error {
						return wantErr
					},
				})
			})
		},
	}
	err := h.WithTx(ctx, func(tx store.Store) error {
		return tx.DeleteAgent(ctx, "a1")
	})
	if !errors.Is(err, wantErr) {
		t.Fatalf("WithTx wrapped DeleteAgent: got %v, want %v", err, wantErr)
	}
}
