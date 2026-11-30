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

// Package convjob implements the standalone storage-to-storage Track 2
// trajectory converter job (`sciontool trajectory convert`, contract-v3 §C).
// It has no Hub client, no Hub token, and is never imported by pkg/hub or
// pkg/runtimebroker (AC8).
//
// # Scale Tests
//
// Heavy synthetic scale tests (500+ MiB raw RSS measurement and 12k x 64 KiB
// hostile session-ID process isolation) are skipped in default `go test` runs
// and in `-short` mode. Smaller variants run by default to preserve bounded-RSS
// and hostile-run isolation coverage. To run the full scale tests explicitly:
//
//	SCION_TRAJECTORY_SCALE_TESTS=1 go test -buildvcs=false -v -run 'TestRealClaudeConverter_(500MBRawPeakRSS|Hostile12kSessionIDsProcessIsolation)' ./pkg/trajectory/convjob/...
package convjob

import (
	"context"
	"fmt"
	"net/url"
	"path/filepath"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/storage"
)

// StorageTarget is a parsed --storage URL pointing at a hub namespace inside
// either a GCS bucket or a local filesystem storage root.
type StorageTarget struct {
	Provider storage.Provider
	Bucket   string
	LocalDir string
	HubID    string
	// BaseURI is the scheme+authority prefix used to build trajectory_gcs_uri
	// values (e.g. "gs://my-bucket" or location-independent "local://").
	BaseURI string
}

// ParseStorageURL parses a --storage URL of the form:
//   - gs://<bucket>/<hub_id>/
//   - file:///path/to/root/<hub_id>/
func ParseStorageURL(raw string) (StorageTarget, error) {
	if strings.TrimSpace(raw) == "" {
		return StorageTarget{}, fmt.Errorf("--storage URL is required")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return StorageTarget{}, fmt.Errorf("invalid --storage URL %q: %w", raw, err)
	}
	switch u.Scheme {
	case "gs":
		bucket := strings.TrimSpace(u.Host)
		if bucket == "" {
			return StorageTarget{}, fmt.Errorf("gs:// storage URL must include a bucket name: %q", raw)
		}
		hubID := strings.Trim(u.Path, "/")
		if hubID == "" || strings.Contains(hubID, "/") {
			return StorageTarget{}, fmt.Errorf("gs:// storage URL must have form gs://<bucket>/<hub_id>/: %q", raw)
		}
		return StorageTarget{
			Provider: storage.ProviderGCS,
			Bucket:   bucket,
			HubID:    hubID,
			BaseURI:  "gs://" + bucket,
		}, nil

	case "file":
		if u.Host != "" && u.Host != "localhost" {
			return StorageTarget{}, fmt.Errorf("file:// storage URL must not specify remote host %q", u.Host)
		}
		cleanPath := filepath.Clean(u.Path)
		if cleanPath == "" || cleanPath == "/" || cleanPath == "." {
			return StorageTarget{}, fmt.Errorf("file:// storage URL must include root path and <hub_id>: %q", raw)
		}
		hubID := filepath.Base(cleanPath)
		rootDir := filepath.Dir(cleanPath)
		if hubID == "" || hubID == "." || hubID == "/" || rootDir == "" {
			return StorageTarget{}, fmt.Errorf("file:// storage URL must have form file:///path/<hub_id>/: %q", raw)
		}
		return StorageTarget{
			Provider: storage.ProviderLocal,
			LocalDir: rootDir,
			HubID:    hubID,
			// Location-independent URI so converting the same storage from
			// different host/container mount paths produces byte-identical
			// usage_records chunks.
			BaseURI: "local://",
		}, nil

	default:
		return StorageTarget{}, fmt.Errorf("unsupported --storage scheme %q (expected gs:// or file://)", u.Scheme)
	}
}

// OpenStorage opens a pkg/storage.Storage client for target.
func OpenStorage(ctx context.Context, target StorageTarget) (storage.Storage, error) {
	switch target.Provider {
	case storage.ProviderGCS:
		return storage.NewGCS(ctx, storage.Config{
			Provider: storage.ProviderGCS,
			Bucket:   target.Bucket,
		})
	case storage.ProviderLocal:
		return storage.NewLocal(storage.Config{
			Provider:  storage.ProviderLocal,
			Bucket:    "",
			LocalPath: target.LocalDir,
		})
	default:
		return nil, fmt.Errorf("unsupported storage provider %q", target.Provider)
	}
}
