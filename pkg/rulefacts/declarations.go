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

package rulefacts

import "github.com/GoogleCloudPlatform/scion/pkg/celengine"

// Naming selects the outer CEL variable naming convention for a consumer (v1 §3.1, §4.1).
type Naming string

const (
	// NamingPolicy declares top-level policy roots (message, sender/recipient per
	// scope, conversation, mentions, delivery).
	NamingPolicy Naming = "policy"

	// NamingTrigger declares the top-level trigger event root (event, carrying
	// event.actor, event.target, and event.message with event.message.context).
	NamingTrigger Naming = "trigger"
)

// Declarations returns the CEL top-level variable declarations for the given
// scope and consumer naming convention, derived directly from Schema (v1 §4.1,
// R3 design §3.1).
//
// For canonical scopes under NamingPolicy, structured objects are declared as
// per-scope declared object types ("<scope>.<Object>") matching TypeSet(scope).
// NamingTrigger keeps `event` as map(string, dyn) (carrying typed object values
// for message/actor/target alongside open maps).
//
// Consumer-owned variables (such as chain.* or trigger.*) are not part of this
// contract and are appended by each consumer.
func Declarations(scope Scope, outer Naming) []celengine.Variable {
	if !scope.Valid() {
		return nil
	}
	switch outer {
	case NamingTrigger:
		if scope != ScopeTriggerChat && scope != ScopeTriggerAgent {
			return nil
		}
		return []celengine.Variable{
			{Name: "event", Type: celengine.Map(celengine.String(), celengine.Dyn())},
		}

	case NamingPolicy:
		// Derive top-level roots strictly from Schema visibility for scope,
		// emitting per-scope declared object types matching TypeSet(scope).
		rootOrder := []string{"message", "sender", "recipient", "conversation", "mentions", "delivery"}
		vars := make([]celengine.Variable, 0, len(rootOrder))
		for _, root := range rootOrder {
			f, ok := Schema.Lookup(root)
			if !ok || !f.Visible.Has(scope) {
				continue
			}
			vars = append(vars, celengine.Variable{
				Name: root,
				Type: f.Type.toScopedCELType(scope),
			})
		}
		return vars

	default:
		return nil
	}
}
