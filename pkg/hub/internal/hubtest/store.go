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

package hubtest

import (
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// openDefaultStore opens the default store for New when WithStore is not
// passed. Under default build tags, store_sqlite.go overrides this in init()
// to open a migrated in-memory SQLite store via hubtestutil.OpenMigratedTestStore.
// Under -tags no_sqlite, this fallback skips the calling test.
var openDefaultStore = func(t testing.TB) store.Store {
	t.Helper()
	t.Skip("hubtest default SQLite store is unavailable under -tags no_sqlite; pass hubtest.WithStore")
	return nil
}
