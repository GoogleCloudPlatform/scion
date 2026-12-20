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

//go:build !no_sqlite

package hub

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/retention"
	"github.com/GoogleCloudPlatform/scion/pkg/util/logging"
)

func TestLowVolumeRetention_RegisteredSingleton(t *testing.T) {
	srv, _ := testServer(t)
	srv.scheduler = NewScheduler(srv.store, logging.Subsystem("hub.scheduler"))
	srv.registerSchedulerHandlers()

	var handler *RecurringHandler
	for i := range srv.scheduler.recurring {
		if srv.scheduler.recurring[i].Name == retention.LowVolumeJobName {
			handler = &srv.scheduler.recurring[i]
			break
		}
	}
	require.NotNil(t, handler, "low-volume-retention must be registered in registerSchedulerHandlers")
	assert.Equal(t, retention.LowVolumeSweepIntervalMinutes, handler.Interval)
	assert.True(t, handler.Singleton, "low-volume-retention must be registered via RegisterRecurringSingleton")
}
