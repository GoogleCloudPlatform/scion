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

package storage

import (
	"context"
	"sync"
)

// Constructor builds a Storage backend from configuration.
type Constructor func(ctx context.Context, cfg Config) (Storage, error)

var (
	registryMu sync.RWMutex
	registry   = map[Provider]Constructor{}
)

// RegisterProvider registers a storage backend constructor for p.
// Backend subpackages (such as pkg/storage/s3) call RegisterProvider in init()
// so binaries that do not blank-import the subpackage (such as cmd/sciontool)
// avoid pulling in its SDK dependencies.
func RegisterProvider(p Provider, fn Constructor) {
	registryMu.Lock()
	defer registryMu.Unlock()
	if fn == nil {
		delete(registry, p)
		return
	}
	registry[p] = fn
}

func lookupProvider(p Provider) (Constructor, bool) {
	registryMu.RLock()
	defer registryMu.RUnlock()
	fn, ok := registry[p]
	return fn, ok
}
