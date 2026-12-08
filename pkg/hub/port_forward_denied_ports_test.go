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

package hub

import (
	"fmt"
	"slices"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/autoexpose"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/conduit/localpolicy"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDeniedExposedPorts_MatchesAutoexposeDefault(t *testing.T) {
	hubPorts := make([]int, 0, len(deniedExposedPorts))
	for port, reason := range deniedExposedPorts {
		assert.NotEmpty(t, reason, "deniedExposedPorts[%d] must have a non-empty reason", port)
		hubPorts = append(hubPorts, port)
	}
	slices.Sort(hubPorts)

	autoexposePorts := slices.Clone(autoexpose.DefaultDeniedPorts)
	slices.Sort(autoexposePorts)
	deduped := slices.Compact(slices.Clone(autoexposePorts))
	assert.Equal(t, deduped, autoexposePorts, "autoexpose.DefaultDeniedPorts must not contain duplicate ports")

	localPolicyPorts := slices.Clone(localpolicy.ReservedPorts)
	slices.Sort(localPolicyPorts)
	dedupedLocal := slices.Compact(slices.Clone(localPolicyPorts))
	assert.Equal(t, dedupedLocal, localPolicyPorts, "localpolicy.ReservedPorts must not contain duplicate ports")

	assert.Equal(t, hubPorts, autoexposePorts,
		"hub deniedExposedPorts and autoexpose.DefaultDeniedPorts must contain the exact same ports")
	assert.Equal(t, hubPorts, localPolicyPorts,
		"hub deniedExposedPorts and localpolicy.ReservedPorts must contain the exact same ports")
	assert.Contains(t, hubPorts, 18381, "startup listener port 18381 must be denied")
}

func TestValidateExposedPort_DeniesReservedPorts(t *testing.T) {
	for _, port := range []int{9810, 18380, 18381} {
		t.Run(fmt.Sprintf("port_%d", port), func(t *testing.T) {
			err := validateExposedPort(port, "127.0.0.1")
			require.Error(t, err)
			assert.Contains(t, err.Error(), "reserved")
		})
	}
}
