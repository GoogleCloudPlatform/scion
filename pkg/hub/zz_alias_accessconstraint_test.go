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
// github.com/GoogleCloudPlatform/scion/pkg/hub/authz/accessconstraint
// by hack/pkgmove, so existing references in package hub keep compiling.

import (
	"context"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/authz/accessconstraint"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

type (
	adminUserInfo = accessconstraint.AdminUserInfo
)

const (
	correlationIDKey = accessconstraint.CorrelationIDKey
)

func checkConstraintAdminLockout(p0 context.Context, p1 store.Store, p2 time.Time, p3 string, p4 string, p5 accessconstraint.AdminRemoval) error {
	return accessconstraint.CheckConstraintAdminLockout(p0, p1, p2, p3, p4, p5)
}

func classifyFromImpacted(p0 []accessconstraint.ImpactedPrincipal) string {
	return accessconstraint.ClassifyFromImpacted(p0)
}

func constraintAllowsPermissionStore(p0 *store.AccessConstraint, p1 string) bool {
	return accessconstraint.ConstraintAllowsPermissionStore(p0, p1)
}

func constraintsBlockUser(p0 []*store.AccessConstraint, p1 accessconstraint.AdminUserInfo) bool {
	return accessconstraint.ConstraintsBlockUser(p0, p1)
}

func correlationIDFromContext(p0 context.Context) string {
	return accessconstraint.CorrelationIDFromContext(p0)
}

func invertClassification(p0 string) string {
	return accessconstraint.InvertClassification(p0)
}

func resolveConstraintAdminUsers(p0 context.Context, p1 store.Store, p2 time.Time, p3 string, p4 string) ([]accessconstraint.AdminUserInfo, error) {
	return accessconstraint.ResolveConstraintAdminUsers(p0, p1, p2, p3, p4)
}

func resolveConstraintAdmins(p0 context.Context, p1 store.Store, p2 time.Time, p3 string, p4 string) ([]accessconstraint.AdminUserInfo, map[string]bool, error) {
	return accessconstraint.ResolveConstraintAdmins(p0, p1, p2, p3, p4)
}

func sortedCopy(p0 []string) []string {
	return accessconstraint.SortedCopy(p0)
}

func timeBoundEqual(p0 *time.Time, p1 *time.Time) bool {
	return accessconstraint.TimeBoundEqual(p0, p1)
}

func toSet(p0 []string) map[string]struct{} {
	return accessconstraint.ToSet(p0)
}
