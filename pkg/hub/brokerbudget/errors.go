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

package brokerbudget

import (
	"errors"
	"fmt"

	"github.com/GoogleCloudPlatform/scion/pkg/desktop/budget"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// Refusals of Admit. Each is a fail-closed decision: none of them lets a
// desktop be placed on capacity the ledger cannot account for.
var (
	// ErrCapacityUnknown: the broker has no shared budget (a desktop asked
	// for one), the budget is invalid, or it could not be resolved.
	ErrCapacityUnknown = errors.New("brokerbudget: broker capacity unknown")
	// ErrLimitDefinitionMissing: a budget limit definition is not seeded.
	ErrLimitDefinitionMissing = errors.New("brokerbudget: budget limit definition missing")
	// ErrLimitDefinitionIncompatible: a row with a budget definition's name
	// exists but is not the ledger's (not a system row, or another resource
	// type or unit). It is surfaced, never adopted.
	ErrLimitDefinitionIncompatible = errors.New("brokerbudget: incompatible limit definition with a budget definition name")
	// ErrReconcilePending: the ledger has not reconciled its rows against
	// the desktop and agent records since this Hub started, so it admits
	// nothing yet.
	ErrReconcilePending = errors.New("brokerbudget: startup reconciliation pending")
	// ErrEnforcementDisabled: broker quota enforcement is switched off.
	// Unlike the count-only quota, the shared budget never admits
	// unchecked.
	ErrEnforcementDisabled = errors.New("brokerbudget: quota enforcement disabled")
	// ErrBrokerDraining: the broker refuses new work; accepted work is
	// unaffected and a retry of an existing charge still replays.
	ErrBrokerDraining = errors.New("brokerbudget: broker is draining")
	// ErrReservationConflict: the launch identity is already charged in a
	// way this request cannot be a retry of (another broker, a partial
	// pair, or an explicit request above the admitted charge).
	ErrReservationConflict = errors.New("brokerbudget: conflicting reservation for launch identity")
)

// ExceededError is the refusal of an admission that does not fit. It unwraps
// to store.ErrQuotaExceeded.
type ExceededError struct {
	BrokerID  string
	Kind      budget.WorkloadKind
	Dimension Dimension
	// Class is true when the class partition or count ceiling refused,
	// false when the shared pool did.
	Class bool
	// Used is the active total before this request, Requested its amount
	// and Limit the bound they were compared with.
	Used, Requested, Limit int64
}

func (e *ExceededError) Error() string {
	scope := "shared budget"
	if e.Class {
		scope = string(e.Kind) + " ceiling"
	}
	return fmt.Sprintf("brokerbudget: broker %s %s %s exhausted: used %d + requested %d > %d",
		e.BrokerID, scope, e.Dimension, e.Used, e.Requested, e.Limit)
}

// Unwrap makes errors.Is(err, store.ErrQuotaExceeded) true.
func (e *ExceededError) Unwrap() error { return store.ErrQuotaExceeded }
