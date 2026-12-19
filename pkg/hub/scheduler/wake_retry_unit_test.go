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

package scheduler

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestWakeRetryBackoff(t *testing.T) {
	assert.Equal(t, 30*time.Second, WakeRetryBackoff(0))
	assert.Equal(t, 30*time.Second, WakeRetryBackoff(1))
	assert.Equal(t, 60*time.Second, WakeRetryBackoff(2))
	assert.Equal(t, 120*time.Second, WakeRetryBackoff(3))
	assert.Equal(t, 240*time.Second, WakeRetryBackoff(4))
	assert.Equal(t, 5*time.Minute, WakeRetryBackoff(5))
	assert.Equal(t, 5*time.Minute, WakeRetryBackoff(10))
}

func TestWakeCapacityError_Format(t *testing.T) {
	err := &WakeCapacityError{
		AgentSlug:       "worker-1",
		RuntimeBrokerID: "broker-a",
		Count:           4,
		Limit:           4,
		Code:            "quota_exceeded",
		Message:         "broker limit reached",
	}
	assert.Equal(t, "failed to wake agent worker-1: quota_exceeded: broker limit reached", err.Error())
	assert.True(t, strings.HasPrefix(err.Error(), "failed to wake agent "))
}
