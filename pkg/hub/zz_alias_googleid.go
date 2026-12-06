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

package hub

// Aliases for symbols moved to
// github.com/GoogleCloudPlatform/scion/pkg/hub/internal/googleid
// by hack/pkgmove, so existing references in package hub keep compiling.

import (
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/googleid"
)

type (
	CacheOption                         = googleid.CacheOption
	GoogleCredentialType                = googleid.GoogleCredentialType
	GoogleCredentialValidator           = googleid.GoogleCredentialValidator
	GoogleValidatorCacheMetricsRecorder = googleid.GoogleValidatorCacheMetricsRecorder
	GoogleValidatorCacheResult          = googleid.GoogleValidatorCacheResult
	ValidatedGoogleIdentity             = googleid.ValidatedGoogleIdentity
)

const (
	GoogleCredentialAccessToken     = googleid.GoogleCredentialAccessToken
	GoogleCredentialIDToken         = googleid.GoogleCredentialIDToken
	GoogleValidatorCacheHit         = googleid.GoogleValidatorCacheHit
	GoogleValidatorCacheMiss        = googleid.GoogleValidatorCacheMiss
	GoogleValidatorCacheNegativeHit = googleid.GoogleValidatorCacheNegativeHit
	googleIssuerBare                = googleid.GoogleIssuerBare
	googleIssuerHTTPS               = googleid.GoogleIssuerHTTPS
)

var (
	NewCachingGoogleCredentialValidator = googleid.NewCachingGoogleCredentialValidator
	NewGoogleCredentialValidator        = googleid.NewGoogleCredentialValidator
	WithCacheMaxEntries                 = googleid.WithCacheMaxEntries
	WithCacheMaxTTL                     = googleid.WithCacheMaxTTL
	WithCacheMetrics                    = googleid.WithCacheMetrics
	WithCacheNegativeTTL                = googleid.WithCacheNegativeTTL
)

func canonicalizeGoogleIssuer(p0 string) string {
	return googleid.CanonicalizeGoogleIssuer(p0)
}

func googleSAProject(p0 string) (string, bool) {
	return googleid.GoogleSAProject(p0)
}

func googleValidatorCacheResults() []googleid.GoogleValidatorCacheResult {
	return googleid.GoogleValidatorCacheResults()
}

func isAuthoritativeEmailDomain(p0 string, p1 string) bool {
	return googleid.IsAuthoritativeEmailDomain(p0, p1)
}

func isGoogleServiceAccount(p0 string) bool {
	return googleid.IsGoogleServiceAccount(p0)
}
