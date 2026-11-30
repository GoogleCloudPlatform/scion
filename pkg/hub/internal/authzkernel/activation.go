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

package authzkernel

import (
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// SetZeroBound stands in for a stored activation bound that is set but
// holds the zero time. It is the earliest non-zero instant, so the kernel
// sees a time condition rather than an unset bound.
var SetZeroBound = time.Time{}.Add(time.Nanosecond)

// CandidateActivationBounds converts a store RoleBinding's optional
// activation bounds to the kernel's value form, where a zero time means
// unset. A bound that is set but zero maps to SetZeroBound, so the kernel
// agrees with the store's membership reads: a set-but-zero ExpiresAt is
// already expired, and any set bound fails closed on a zero evaluation
// time. Every conversion from store.RoleBinding to CandidateBinding uses
// this, so all activation checks in pkg/hub apply one rule.
//
// A nil binding gets bounds that no evaluation time satisfies (NotBefore
// and ExpiresAt both SetZeroBound: active would need now >= SetZeroBound
// and now < SetZeroBound), so it is never active. Zero bounds would read
// as unbounded, which is active.
func CandidateActivationBounds(b *store.RoleBinding) (notBefore, expiresAt time.Time) {
	if b == nil {
		return SetZeroBound, SetZeroBound
	}
	if b.NotBefore != nil {
		notBefore = *b.NotBefore
		if notBefore.IsZero() {
			notBefore = SetZeroBound
		}
	}
	if b.ExpiresAt != nil {
		expiresAt = *b.ExpiresAt
		if expiresAt.IsZero() {
			expiresAt = SetZeroBound
		}
	}
	return notBefore, expiresAt
}

// BindingActivationOK applies the same activation-window evaluation the
// kernel uses (EvaluateActivation via CandidateBinding). EvaluateActivation
// fails closed when Now is zero and the binding carries a time condition.
// A nil binding is never active.
func BindingActivationOK(b *store.RoleBinding, now time.Time) bool {
	if b == nil {
		return false
	}
	cb := &CandidateBinding{BindingID: b.ID}
	cb.NotBefore, cb.ExpiresAt = CandidateActivationBounds(b)
	return EvaluateActivation(cb, now).Active
}
