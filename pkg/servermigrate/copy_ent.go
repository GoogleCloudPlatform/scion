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

package servermigrate

import (
	"context"
	"fmt"

	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/entc"
)

func copyEntTable(ctx context.Context, srcClient, dstClient *ent.Client, tp TablePlan, maxRows int, logf func(string, ...any)) (entc.CopyStats, error) {
	if tp.Entity == nil {
		return entc.CopyStats{}, fmt.Errorf("table %s has EntCopy strategy but nil Entity metadata", tp.Name)
	}
	effectiveMax := maxRows
	if effectiveMax <= 0 {
		effectiveMax = entc.DefaultMaxRows
	}
	clamped := entc.RowsPerStmt(len(tp.Entity.Columns), maxRows)
	if clamped < effectiveMax && logf != nil {
		logf("%s: batch clamped %d->%d", tp.Name, effectiveMax, clamped)
	}
	return entc.CopyEntityTable(ctx, srcClient, dstClient, *tp.Entity, maxRows)
}
