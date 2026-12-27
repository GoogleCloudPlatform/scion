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
	"context"
	"errors"
	"fmt"

	"github.com/GoogleCloudPlatform/scion/pkg/desktop/budget"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/brokersettings"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// SettingsBudgetResolver resolves a broker's shared budget from its broker
// settings document (desktopBudget, pkg/hub/brokersettings). A broker with
// no settings row or no desktopBudget has no shared budget (nil). The
// settings document is written only through the broker settings API, never
// by heartbeats, so a heartbeat cannot change the budget.
func SettingsBudgetResolver(st store.Store) BudgetResolver {
	return func(ctx context.Context, brokerID string) (*budget.BrokerBudget, error) {
		doc, err := brokerSettings(ctx, st, brokerID)
		if err != nil {
			return nil, err
		}
		return brokersettings.DesktopBudgetModel(doc.DesktopBudget), nil
	}
}

// SettingsBudgetVersion keys per-broker readiness on the broker settings
// revision, which every settings write bumps: removing and re-adding the
// same budget, or adding one on another hub replica, reconciles the broker
// again before it admits.
func SettingsBudgetVersion(st store.Store) func(ctx context.Context, brokerID string) (string, error) {
	return func(ctx context.Context, brokerID string) (string, error) {
		rec, err := st.GetBrokerSettings(ctx, brokerID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return "0", nil
			}
			return "", fmt.Errorf("brokerbudget: read settings revision of broker %s: %w", brokerID, err)
		}
		return fmt.Sprint(rec.Revision), nil
	}
}

// SettingsDrainChecker reads the operator drain (desktopDrain) from the
// broker settings document through the admission transaction's store, so
// the drain and the charge are decided on one snapshot. desktopDrain drains
// the desktop workload only: an agent launch on the same broker is not
// refused by it (agents drain through the Runtime Broker's own drain).
func SettingsDrainChecker() DrainChecker {
	return func(ctx context.Context, tx store.Store, brokerID string, kind budget.WorkloadKind) (bool, error) {
		if kind != budget.KindDesktop {
			return false, nil
		}
		doc, err := brokerSettings(ctx, tx, brokerID)
		if err != nil {
			return false, err
		}
		return doc.DesktopDrain, nil
	}
}

// brokerSettings returns brokerID's settings document, or the zero document
// when the broker has none.
func brokerSettings(ctx context.Context, st store.Store, brokerID string) (store.BrokerSettings, error) {
	rec, err := st.GetBrokerSettings(ctx, brokerID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return store.BrokerSettings{}, nil
		}
		return store.BrokerSettings{}, fmt.Errorf("brokerbudget: read settings of broker %s: %w", brokerID, err)
	}
	return rec.Settings, nil
}
