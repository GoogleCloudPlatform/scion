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

import "strings"

// ParseProvider normalizes a raw provider string (trimmed, lowercased) to a
// Provider value. An empty or whitespace-only string returns "".
func ParseProvider(raw string) Provider {
	return Provider(strings.ToLower(strings.TrimSpace(raw)))
}

// IsRemoteObjectProvider reports whether p is a remote, HA-eligible object
// storage provider shared across Hub replicas and capable of issuing HTTP(S)
// signed URLs usable by remote brokers and clients.
func IsRemoteObjectProvider(p Provider) bool {
	switch p {
	case ProviderGCS, ProviderS3:
		return true
	default:
		return false
	}
}

// IsHAEligibleProvider reports whether raw names a storage provider eligible
// for hosted HA deployments.
func IsHAEligibleProvider(raw string) bool {
	return IsRemoteObjectProvider(ParseProvider(raw))
}

// SupportsRemoteSignedURLs reports whether stor is non-nil and backed by a
// remote object storage provider that issues HTTP(S) signed URLs usable by
// remote brokers and clients.
func SupportsRemoteSignedURLs(stor Storage) bool {
	return stor != nil && IsRemoteObjectProvider(stor.Provider())
}

// URIScheme returns the canonical URI scheme for p ("gs", "s3", "file", "az").
// Empty or unrecognized providers fall back to "gs" for legacy safety; callers
// should pass stor.Provider().
func URIScheme(p Provider) string {
	switch p {
	case ProviderGCS:
		return "gs"
	case ProviderS3:
		return "s3"
	case ProviderLocal:
		return "file"
	case ProviderAzure:
		return "az"
	default:
		return "gs"
	}
}
