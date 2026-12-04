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
	"reflect"
	"testing"
	"time"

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

func TestHookStore_TriggerHooksGatedByFaultSwitch(t *testing.T) {
	ctx := context.Background()
	listErr := errors.New("injected list triggers")
	updateErr := errors.New("injected update trigger")
	inner := &HookStore{
		OnListTriggers: func(_ context.Context, _ store.TriggerFilter, _ store.ListOptions) (*store.ListResult[store.Trigger], error) {
			return &store.ListResult[store.Trigger]{}, nil
		},
		OnUpdateTrigger: func(_ context.Context, _ *store.Trigger, _ store.TriggerFieldMask, _ int, _ bool, _ *store.InitiatorAttribution) error {
			return nil
		},
	}
	sw := &hubtestutil.StoreFaultSwitch{}
	h := &HookStore{
		Store: inner,
		Fault: sw,
		OnListTriggers: func(_ context.Context, _ store.TriggerFilter, _ store.ListOptions) (*store.ListResult[store.Trigger], error) {
			return nil, listErr
		},
		OnUpdateTrigger: func(_ context.Context, _ *store.Trigger, _ store.TriggerFieldMask, _ int, _ bool, _ *store.InitiatorAttribution) error {
			return updateErr
		},
	}
	if _, err := h.ListTriggers(ctx, store.TriggerFilter{}, store.ListOptions{}); err != nil {
		t.Fatalf("ListTriggers before Arm: got %v, want nil", err)
	}
	if err := h.UpdateTrigger(ctx, &store.Trigger{}, store.TriggerFieldMask{}, 0, false, nil); err != nil {
		t.Fatalf("UpdateTrigger before Arm: got %v, want nil", err)
	}
	sw.Arm()
	if _, err := h.ListTriggers(ctx, store.TriggerFilter{}, store.ListOptions{}); !errors.Is(err, listErr) {
		t.Fatalf("ListTriggers after Arm: got %v, want %v", err, listErr)
	}
	if err := h.UpdateTrigger(ctx, &store.Trigger{}, store.TriggerFieldMask{}, 0, false, nil); !errors.Is(err, updateErr) {
		t.Fatalf("UpdateTrigger after Arm: got %v, want %v", err, updateErr)
	}
}

func TestHookStore_TriggerUnsetHooksDelegateVerbatim(t *testing.T) {
	ctx := context.Background()
	wantFilter := store.TriggerFilter{ProjectID: "proj-1", Status: store.TriggerStatusActive}
	wantOpts := store.ListOptions{Limit: 17, Cursor: "cur-1"}
	wantRes := &store.ListResult[store.Trigger]{
		Items:      []store.Trigger{{ID: "tr-1", ProjectID: "proj-1"}},
		NextCursor: "cur-2",
	}
	wantTrigger := &store.Trigger{ID: "tr-1", ProjectID: "proj-1"}
	wantMask := store.TriggerFieldMask{Actions: true}
	wantAttr := &store.InitiatorAttribution{
		InitiatorPrincipalKind: store.DelegationPrincipalUser,
		InitiatorPrincipalID:   "user-1",
	}

	var gotFilter store.TriggerFilter
	var gotOpts store.ListOptions
	var gotTrigger *store.Trigger
	var gotMask store.TriggerFieldMask
	var gotPrevRev int
	var gotPrevRevKnown bool
	var gotAttr *store.InitiatorAttribution

	inner := &HookStore{
		OnListTriggers: func(_ context.Context, filter store.TriggerFilter, opts store.ListOptions) (*store.ListResult[store.Trigger], error) {
			gotFilter = filter
			gotOpts = opts
			return wantRes, nil
		},
		OnUpdateTrigger: func(_ context.Context, tr *store.Trigger, fields store.TriggerFieldMask, prevRev int, prevRevKnown bool, attr *store.InitiatorAttribution) error {
			gotTrigger = tr
			gotMask = fields
			gotPrevRev = prevRev
			gotPrevRevKnown = prevRevKnown
			gotAttr = attr
			return nil
		},
	}

	h := &HookStore{Store: inner}

	res, err := h.ListTriggers(ctx, wantFilter, wantOpts)
	if err != nil {
		t.Fatalf("ListTriggers unset hook: unexpected err %v", err)
	}
	if res != wantRes || !reflect.DeepEqual(gotFilter, wantFilter) || !reflect.DeepEqual(gotOpts, wantOpts) {
		t.Fatalf("ListTriggers did not delegate verbatim: got (%+v, %+v, %+v)", res, gotFilter, gotOpts)
	}

	if err := h.UpdateTrigger(ctx, wantTrigger, wantMask, 7, true, wantAttr); err != nil {
		t.Fatalf("UpdateTrigger unset hook: unexpected err %v", err)
	}
	if gotTrigger != wantTrigger || gotMask != wantMask || gotPrevRev != 7 || !gotPrevRevKnown || gotAttr != wantAttr || *gotAttr != *wantAttr {
		t.Fatalf("UpdateTrigger did not delegate verbatim: got (%p, %+v, %d, %v, %p/%+v)", gotTrigger, gotMask, gotPrevRev, gotPrevRevKnown, gotAttr, gotAttr)
	}
}

func TestHookStore_DBNowHook(t *testing.T) {
	ctx := context.Background()
	innerTime := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	pinnedTime := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

	inner := &HookStore{
		OnDBNow: func(_ context.Context) (time.Time, error) {
			return innerTime, nil
		},
	}

	sw := &hubtestutil.StoreFaultSwitch{}
	h := &HookStore{
		Store: inner,
		Fault: sw,
		OnDBNow: func(_ context.Context) (time.Time, error) {
			return pinnedTime, nil
		},
	}

	got, err := h.DBNow(ctx)
	if err != nil || !got.Equal(innerTime) {
		t.Fatalf("DBNow before Arm: got (%v, %v), want (%v, nil)", got, err, innerTime)
	}

	sw.Arm()
	got, err = h.DBNow(ctx)
	if err != nil || !got.Equal(pinnedTime) {
		t.Fatalf("DBNow after Arm: got (%v, %v), want (%v, nil)", got, err, pinnedTime)
	}

	unset := &HookStore{Store: inner}
	got, err = unset.DBNow(ctx)
	if err != nil || !got.Equal(innerTime) {
		t.Fatalf("DBNow unset hook: got (%v, %v), want (%v, nil)", got, err, innerTime)
	}
}
