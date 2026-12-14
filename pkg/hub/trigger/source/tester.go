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

package source

import (
	"context"
	"encoding/json"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/hubfire"
)

// Sample describes one editable sample event offered by a trigger source for
// dry-run simulation (test-events-and-simulate-design §3.2).
type Sample struct {
	Name    string          `json:"name"`
	Title   string          `json:"title"`
	Type    string          `json:"type,omitempty"`
	Subject string          `json:"subject,omitempty"`
	Payload json.RawMessage `json:"payload"`
}

// Instance identifies one concrete trigger source instance (for example a
// webhook endpoint or an app installation) passed to Tester.
// Config carries opaque source-specific configuration so pkg/hub/trigger/source
// remains provider- and store-free.
type Instance struct {
	ProjectID    string
	Kind         string
	ID           string
	Name         string
	MaxBodyBytes int
	Config       any
}

// Tester lets a trigger source kind offer sample events and synthesize a
// normalised dry-run event without touching the wire or persisting state
// (test-events-and-simulate-design §3.2).
type Tester interface {
	// Samples returns the editable sample events for inst, with source-level
	// routing hints applied so Type and Subject reflect what live ingress derives.
	Samples(ctx context.Context, inst Instance) ([]Sample, error)
	// Synthesize builds the normalised FireEvent for a dry run from a (possibly
	// edited) sample using the same Normalizer / routing hints as live ingress,
	// without enqueuing or persisting anything.
	Synthesize(ctx context.Context, inst Instance, s Sample) (*hubfire.FireEvent, error)
	// Live reports whether live test delivery is supported for inst.
	Live(inst Instance) bool
}
