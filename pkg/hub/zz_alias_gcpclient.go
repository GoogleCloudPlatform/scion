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
// github.com/GoogleCloudPlatform/scion/pkg/hub/internal/gcpclient
// by hack/pkgmove, so existing references in package hub keep compiling.

import (
	"context"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/gcpclient"
)

type (
	CachedCallerPermissionChecker = gcpclient.CachedCallerPermissionChecker
	CachedGCPTokenGenerator       = gcpclient.CachedGCPTokenGenerator
	GCPAccessToken                = gcpclient.GCPAccessToken
	GCPIDToken                    = gcpclient.GCPIDToken
	GCPServiceAccountAdmin        = gcpclient.GCPServiceAccountAdmin
	GCPTokenGenerator             = gcpclient.GCPTokenGenerator
	IAMAdminClient                = gcpclient.IAMAdminClient
	IAMTokenGenerator             = gcpclient.IAMTokenGenerator
	PTClient                      = gcpclient.PTClient
	PolicyTroubleshooterChecker   = gcpclient.PolicyTroubleshooterChecker
)

const (
	MechanismPolicyTroubleshooter    = gcpclient.MechanismPolicyTroubleshooter
	SAAssignCheckOff                 = gcpclient.SAAssignCheckOff
	SurfaceHubDefault                = gcpclient.SurfaceHubDefault
	SurfacePassthroughProjectDefault = gcpclient.SurfacePassthroughProjectDefault
	saAssignHubModeRemedy            = gcpclient.SAAssignHubModeRemedy
)

var (
	NewCachedCallerPermissionChecker = gcpclient.NewCachedCallerPermissionChecker
	NewCachedGCPTokenGenerator       = gcpclient.NewCachedGCPTokenGenerator
	NewIAMAdminClient                = gcpclient.NewIAMAdminClient
	NewIAMTokenGenerator             = gcpclient.NewIAMTokenGenerator
	NewPolicyTroubleshooterChecker   = gcpclient.NewPolicyTroubleshooterChecker
	ResolveGCPProjectID              = gcpclient.ResolveGCPProjectID
)

func isWorkloadIdentityPoolNotFoundError(p0 error) bool {
	return gcpclient.IsWorkloadIdentityPoolNotFoundError(p0)
}

func retryIAMGrant(p0 context.Context, p1 func() error) error {
	return gcpclient.RetryIAMGrant(p0, p1)
}
