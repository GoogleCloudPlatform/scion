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

package entadapter

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// execRetentionDeleteBatch executes a bounded single-statement DELETE query
// with dialect-aware placeholder rebinding (SQLite `?` -> Postgres `$1..$N`)
// and returns the number of deleted rows.
func execRetentionDeleteBatch(ctx context.Context, client *ent.Client, query string, args []any, batchSize int) (int64, error) {
	if batchSize <= 0 {
		return 0, fmt.Errorf("%w: batch_size must be positive, got %d", store.ErrInvalidInput, batchSize)
	}
	drv := client.Driver()
	rebound := usageRebindSQL(drv.Dialect(), query)
	var res sql.Result
	if err := drv.Exec(ctx, rebound, args, &res); err != nil {
		return 0, mapError(err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, mapError(err)
	}
	return n, nil
}
