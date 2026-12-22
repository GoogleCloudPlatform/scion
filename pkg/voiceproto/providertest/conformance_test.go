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

package providertest

import (
	"context"
	"fmt"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
)

// tagRoutedSim lets the transcript-routed simulator serve the audio-routed
// conformance suite by naming the transcript after the received audio tag.
type tagRoutedSim struct{ *voiceproto.SimProvider }

func (p tagRoutedSim) PlanUtterance(ctx context.Context, req voiceproto.UtteranceRequest) (voiceproto.ProviderPlan, error) {
	if tag, ok := TagOf(req.AudioPCM16); ok {
		req.Transcript = fmt.Sprintf("tag-%08x", tag)
	}
	return p.SimProvider.PlanUtterance(ctx, req)
}

// The simulator is the reference implementation of the Provider contract.
func TestProviderConformance_Simulator(t *testing.T) {
	ProviderConformance(t, func(t *testing.T) Subject {
		sim := voiceproto.NewSimProvider()
		for _, tag := range []uint32{TagTurn1, TagTurn2} {
			target, project, _ := Target(tag)
			sim.RegisterUtteranceRoute(fmt.Sprintf("tag-%08x", tag), voiceproto.ProviderToolCall{
				TargetHint: target, ProjectHint: project, Body: "routed from audio",
			})
		}
		return Subject{Provider: tagRoutedSim{sim}}
	})
}
