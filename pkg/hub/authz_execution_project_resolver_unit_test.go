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
	"context"
	"log/slog"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubtestutil"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type unitStubSourceResolver struct {
	user *store.User
	err  error
}

func (s unitStubSourceResolver) ResolveExecutionSource(context.Context, *store.Agent) (*store.User, error) {
	return s.user, s.err
}

// The execution-project stage resolves its source user through the recorded
// provenance chain unless a test injects a resolver.
func TestProvenanceRootSourceResolverInstalled(t *testing.T) {
	s, err := hubtestutil.OpenMigratedTestStore(t)
	require.NoError(t, err)
	seams := authzSeams{
		Classifier: withStoreStubClassifier{},
		Attestor:   withStoreStubAttestor{},
		Callers:    withStoreStubCallers{},
		Identities: withStoreStubIdentities{},
	}
	a := newAuthzServiceWithSeams(s, slog.Default(), seams, authzWiring{})
	r, ok := a.executionSourceResolver().(provenanceRootSourceResolver)
	require.True(t, ok, "resolver is %T", a.executionSourceResolver())
	assert.Same(t, a, r.a)

	stub := unitStubSourceResolver{}
	a.sourceResolver = stub
	assert.Equal(t, stub, a.executionSourceResolver())
}
