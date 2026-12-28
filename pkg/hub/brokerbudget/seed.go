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

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// LimitDefinitionSpecs are the two budget limit definitions, as the hub
// seeds them (pkg/hub seedLimitDefinitions). DefaultValue is 0: capacity is
// configured per broker, not read from the definition.
var LimitDefinitionSpecs = []store.LimitDefinition{
	{
		Name:         store.LimitBrokerBudgetCPUMillis,
		ResourceType: store.LimitResourceTypeBrokerBudget,
		Unit:         store.LimitUnitCPUMillis,
		Description:  "Shared CPU budget ledger per runtime broker, in millicores (desktops and agents on a mixed broker; capacity is configured per broker, ptone/scion#12807)",
		System:       true,
	},
	{
		Name:         store.LimitBrokerBudgetMemoryMiB,
		ResourceType: store.LimitResourceTypeBrokerBudget,
		Unit:         store.LimitUnitMemoryMiB,
		Description:  "Shared memory budget ledger per runtime broker, in MiB (desktops and agents on a mixed broker; capacity is configured per broker, ptone/scion#12807)",
		System:       true,
	},
}

// SeedLimitDefinitions idempotently creates the budget limit definitions.
// An existing compatible row is left untouched; an existing row that is not
// the ledger's (checkDefinitionCompatible) is ErrLimitDefinitionIncompatible
// and nothing is written for it. A concurrent seed by another Hub replica is
// not an error.
func SeedLimitDefinitions(ctx context.Context, st store.Store) error {
	for _, spec := range LimitDefinitionSpecs {
		existing, err := st.GetLimitDefinitionByName(ctx, spec.Name)
		if err == nil {
			if err := checkDefinitionCompatible(*existing, spec); err != nil {
				return err
			}
			continue
		}
		if !errors.Is(err, store.ErrNotFound) {
			return fmt.Errorf("brokerbudget: check limit definition %s: %w", spec.Name, err)
		}
		def := spec
		if _, err := st.CreateLimitDefinition(ctx, &def); err != nil && !errors.Is(err, store.ErrAlreadyExists) {
			return fmt.Errorf("brokerbudget: seed limit definition %s: %w", spec.Name, err)
		}
	}
	return nil
}

// IsBudgetLimit reports whether limitName is one of the broker budget
// ledger definitions, for readers that must not treat their rows as
// per-user or per-project counts.
func IsBudgetLimit(limitName string) bool {
	return limitName == store.LimitBrokerBudgetCPUMillis || limitName == store.LimitBrokerBudgetMemoryMiB
}
