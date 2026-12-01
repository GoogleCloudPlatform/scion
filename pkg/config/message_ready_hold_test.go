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

package config

import (
	"testing"
	"time"
)

func TestConvertV1ToGlobalConfig_MessageReadyHoldParsing(t *testing.T) {
	t.Run("valid_duration_parsed", func(t *testing.T) {
		gc := ConvertV1ServerToGlobalConfig(&V1ServerConfig{
			Hub: &V1ServerHubConfig{MessageReadyHold: "3m"},
		})
		if gc.Hub.MessageReadyHold != 3*time.Minute {
			t.Fatalf("expected MessageReadyHold=3m, got %v", gc.Hub.MessageReadyHold)
		}
	})

	t.Run("unparsable_ignored_leaves_zero_for_default", func(t *testing.T) {
		gc := ConvertV1ServerToGlobalConfig(&V1ServerConfig{
			Hub: &V1ServerHubConfig{MessageReadyHold: "not-a-duration"},
		})
		if gc.Hub.MessageReadyHold != 0 {
			t.Fatalf("expected MessageReadyHold=0 on invalid duration, got %v", gc.Hub.MessageReadyHold)
		}
	})
}
