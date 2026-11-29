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

package telemetrycontract

import (
	"fmt"
	"strings"
)

// MaxHubIDBytes bounds hub IDs accepted on telemetry and trajectory wire
// surfaces (such as /healthz hub_id and trajectory origin_hub_id).
const MaxHubIDBytes = 128

// ValidateHubID validates a hub identifier: 1..MaxHubIDBytes bytes of
// [A-Za-z0-9._:-], excluding "." and "..", with no leading or trailing
// whitespace.
func ValidateHubID(id string) error {
	if id == "" || len(id) > MaxHubIDBytes {
		return fmt.Errorf("hub ID length %d outside 1..%d", len(id), MaxHubIDBytes)
	}
	if strings.TrimSpace(id) != id {
		return fmt.Errorf("hub ID must not have leading or trailing whitespace")
	}
	if id == "." || id == ".." {
		return fmt.Errorf("hub ID %q is not permitted", id)
	}
	for _, c := range id {
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && !strings.ContainsRune("._:-", c) {
			return fmt.Errorf("hub ID contains %q; want [A-Za-z0-9._:-]", c)
		}
	}
	return nil
}
