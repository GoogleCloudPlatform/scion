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

package schemas_test

import (
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/filterquery"
	"github.com/GoogleCloudPlatform/scion/pkg/filterquery/schemas"
)

func TestTriggerSchemasRegistration(t *testing.T) {
	views := map[string]bool{}
	for _, s := range schemas.All() {
		views[s.View] = true
	}
	for _, want := range []string{"trigger_events", "trigger_fires"} {
		if !views[want] {
			t.Errorf("schemas.All() missing %q schema", want)
		}
	}

	// Spot-check key kinds and execution classes for trigger_events.
	evChecks := []struct {
		name string
		kind filterquery.KeyKind
		exec filterquery.Exec
	}{
		{"status", filterquery.KindEnum, filterquery.ExecServer},
		{"type", filterquery.KindString, filterquery.ExecClient},
		{"source", filterquery.KindString, filterquery.ExecServer},
		{"subject", filterquery.KindString, filterquery.ExecClient},
		{"since", filterquery.KindEnum, filterquery.ExecServer},
		{"is", filterquery.KindFlagSet, filterquery.ExecClient},
	}
	for _, tc := range evChecks {
		k, ok := schemas.TriggerEvents.LookupKey(tc.name)
		if !ok {
			t.Fatalf("TriggerEvents missing key %q", tc.name)
		}
		if k.Kind != tc.kind || k.Exec != tc.exec {
			t.Errorf("TriggerEvents[%q] = (%v, %v), want (%v, %v)", tc.name, k.Kind, k.Exec, tc.kind, tc.exec)
		}
	}

	// Spot-check key kinds and execution classes for trigger_fires.
	fireChecks := []struct {
		name string
		kind filterquery.KeyKind
		exec filterquery.Exec
	}{
		{"status", filterquery.KindEnum, filterquery.ExecServer},
		{"rule", filterquery.KindRef, filterquery.ExecServer},
		{"event", filterquery.KindRef, filterquery.ExecServer},
		{"source", filterquery.KindString, filterquery.ExecClient},
		{"since", filterquery.KindEnum, filterquery.ExecServer},
		{"dialect", filterquery.KindEnum, filterquery.ExecClient},
	}
	for _, tc := range fireChecks {
		k, ok := schemas.TriggerFires.LookupKey(tc.name)
		if !ok {
			t.Fatalf("TriggerFires missing key %q", tc.name)
		}
		if k.Kind != tc.kind || k.Exec != tc.exec {
			t.Errorf("TriggerFires[%q] = (%v, %v), want (%v, %v)", tc.name, k.Kind, k.Exec, tc.kind, tc.exec)
		}
	}
}

func TestTriggerSchemasParseAndValidate(t *testing.T) {
	t.Run("trigger_events valid server keys", func(t *testing.T) {
		q, err := filterquery.Parse(`status:processed source:webhook since:24h`, schemas.TriggerEvents.HasKey)
		if err != nil {
			t.Fatalf("unexpected parse error: %v", err)
		}
		if verr := schemas.TriggerEvents.Validate(q); verr != nil {
			t.Fatalf("unexpected validate error: %v", verr)
		}
	})

	t.Run("trigger_events invalid status rejected", func(t *testing.T) {
		q, err := filterquery.Parse(`status:bogus`, schemas.TriggerEvents.HasKey)
		if err != nil {
			t.Fatalf("unexpected parse error: %v", err)
		}
		verr := schemas.TriggerEvents.Validate(q)
		if verr == nil || verr.Code != filterquery.ErrCodeValue {
			t.Errorf("Validate(status:bogus) = %v, want ErrCodeValue", verr)
		}
	})

	t.Run("trigger_events invalid since rejected", func(t *testing.T) {
		q, err := filterquery.Parse(`since:30d`, schemas.TriggerEvents.HasKey)
		if err != nil {
			t.Fatalf("unexpected parse error: %v", err)
		}
		verr := schemas.TriggerEvents.Validate(q)
		if verr == nil || verr.Code != filterquery.ErrCodeValue {
			t.Errorf("Validate(since:30d) = %v, want ErrCodeValue", verr)
		}
	})

	t.Run("trigger_fires valid server keys", func(t *testing.T) {
		q, err := filterquery.Parse(`status:fired rule:deploy-bot event:00000000-0000-0000-0000-000000000001 since:7d`, schemas.TriggerFires.HasKey)
		if err != nil {
			t.Fatalf("unexpected parse error: %v", err)
		}
		if verr := schemas.TriggerFires.Validate(q); verr != nil {
			t.Fatalf("unexpected validate error: %v", verr)
		}
	})

	t.Run("trigger_fires invalid status rejected", func(t *testing.T) {
		q, err := filterquery.Parse(`status:unknown`, schemas.TriggerFires.HasKey)
		if err != nil {
			t.Fatalf("unexpected parse error: %v", err)
		}
		verr := schemas.TriggerFires.Validate(q)
		if verr == nil || verr.Code != filterquery.ErrCodeValue {
			t.Errorf("Validate(status:unknown) = %v, want ErrCodeValue", verr)
		}
	})
}
