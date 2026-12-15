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
	"strconv"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/storage"
)

// StorageTarget is a parsed --storage URL pointing at a hub namespace inside
// a GCS bucket, an S3-compatible bucket, or a local filesystem storage root.
type StorageTarget struct {
	Provider       storage.Provider
	Bucket         string
	Region         string
	Endpoint       string
	ForcePathStyle bool
	LocalDir       string
	HubID          string
	// BaseURI is the scheme+authority prefix used to build trajectory_gcs_uri
	// values (e.g. "gs://my-bucket", "s3://my-bucket", or location-independent
	// "local://").
	BaseURI string
}

// ParseStorageURL parses a --storage URL of the form:
//   - gs://<bucket>/<hub_id>/
//   - s3://<bucket>/<hub_id>/[?region=...&endpoint=...&force_path_style=true]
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

	case "s3":
		if u.User != nil {
			return StorageTarget{}, fmt.Errorf("s3:// storage URL must not include embedded credentials")
		}
		bucket := strings.TrimSpace(u.Host)
		if bucket == "" {
			return StorageTarget{}, fmt.Errorf("s3:// storage URL must include a bucket name: %q", raw)
		}
		hubID := strings.Trim(u.Path, "/")
		if hubID == "" || strings.Contains(hubID, "/") {
			return StorageTarget{}, fmt.Errorf("s3:// storage URL must have form s3://<bucket>/<hub_id>/: %q", raw)
		}
		target := StorageTarget{
			Provider: storage.ProviderS3,
			Bucket:   bucket,
			HubID:    hubID,
			BaseURI:  "s3://" + bucket,
		}
		if u.RawQuery != "" {
			q, err := url.ParseQuery(u.RawQuery)
			if err != nil {
				return StorageTarget{}, fmt.Errorf("invalid s3:// storage URL query: %w", err)
			}
			for k, vals := range q {
				if len(vals) != 1 || strings.TrimSpace(vals[0]) == "" {
					return StorageTarget{}, fmt.Errorf("s3:// storage URL query parameter %q must have a single non-empty value", k)
				}
				v := strings.TrimSpace(vals[0])
				switch k {
				case "region":
					target.Region = v
				case "endpoint":
					target.Endpoint = v
				case "force_path_style":
					b, err := strconv.ParseBool(v)
					if err != nil {
						return StorageTarget{}, fmt.Errorf("invalid s3:// storage URL query parameter force_path_style=%q: %w", v, err)
					}
					target.ForcePathStyle = b
				default:
					return StorageTarget{}, fmt.Errorf("unsupported s3:// storage URL query parameter %q", k)
				}
			}
		}
		return target, nil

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
		return StorageTarget{}, fmt.Errorf("unsupported --storage scheme %q (expected gs://, s3://, or file://)", u.Scheme)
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
	case storage.ProviderS3:
		stor, err := storage.New(ctx, storage.Config{
			Provider:       storage.ProviderS3,
			Bucket:         target.Bucket,
			Region:         target.Region,
			Endpoint:       target.Endpoint,
			ForcePathStyle: target.ForcePathStyle,
		})
		if err != nil {
			if strings.Contains(err.Error(), "unsupported storage provider") {
				return nil, fmt.Errorf("%w (rebuild sciontool with -tags sciontool_s3 or blank-import pkg/storage/s3 to enable s3:// storage)", err)
			}
			return nil, err
		}
		return stor, nil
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
