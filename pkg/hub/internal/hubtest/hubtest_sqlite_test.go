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

package hubtest_test

import (
	"context"
	"errors"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubtest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNew_DefaultSQLiteStoreAndFault(t *testing.T) {
	env := hubtest.New(t)
	require.NotNil(t, env.Store)
	require.NoError(t, env.Store.Ping(context.Background()))

	wantErr := errors.New("sqlite fault")
	envFault := hubtest.New(t, hubtest.WithStoreFault(func(h *hubstorefakes.HookStore) {
		h.OnPing = func(context.Context) error { return wantErr }
	}))
	assert.ErrorIs(t, envFault.Store.Ping(context.Background()), wantErr)
}
