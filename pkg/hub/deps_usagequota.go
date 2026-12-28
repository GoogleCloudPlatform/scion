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

import (
	"context"
	"log/slog"
	"net/http"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/usagequota"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/util/logging"
)

// usageQuotaDeps implements usagequota.Deps as a live view over *Server.
type usageQuotaDeps struct {
	s *Server
}

var _ usagequota.Deps = usageQuotaDeps{}

func (d usageQuotaDeps) Store() store.Store { return d.s.store }

func (d usageQuotaDeps) ExperimentEnabled(name string) bool { return d.s.experimentEnabled(name) }

func (d usageQuotaDeps) RequireQuotaUpdate(w http.ResponseWriter, r *http.Request) (usagequota.CallerIdentity, bool) {
	user, ok := d.s.requireWritePermissionForQuota(w, r, "quota.update", "update")
	if !ok {
		return usagequota.CallerIdentity{}, false
	}
	return usagequota.CallerIdentity{
		UserID: user.ID(),
		Email:  user.Email(),
	}, true
}

func (d usageQuotaDeps) RecordWeightAudit(ctx context.Context, actor usagequota.CallerIdentity, before, after *store.QuotaWeightRevision) {
	attrs := []slog.Attr{
		slog.String("actor_id", actor.UserID),
		slog.String("actor_email", actor.Email),
	}
	if before != nil {
		attrs = append(attrs,
			slog.Int64("before_revision", before.Revision),
			slog.String("before_input", usagequota.FormatQuotaMillisDecimal(before.InputWeightMillis)),
			slog.String("before_output", usagequota.FormatQuotaMillisDecimal(before.OutputWeightMillis)),
			slog.String("before_cache_read", usagequota.FormatQuotaMillisDecimal(before.CacheReadWeightMillis)),
			slog.String("before_cache_write", usagequota.FormatQuotaMillisDecimal(before.CacheWriteWeightMillis)),
		)
	}
	if after != nil {
		attrs = append(attrs,
			slog.Int64("after_revision", after.Revision),
			slog.String("after_input", usagequota.FormatQuotaMillisDecimal(after.InputWeightMillis)),
			slog.String("after_output", usagequota.FormatQuotaMillisDecimal(after.OutputWeightMillis)),
			slog.String("after_cache_read", usagequota.FormatQuotaMillisDecimal(after.CacheReadWeightMillis)),
			slog.String("after_cache_write", usagequota.FormatQuotaMillisDecimal(after.CacheWriteWeightMillis)),
		)
	}
	logging.Subsystem("hub.audit").LogAttrs(ctx, slog.LevelInfo, "quota_weights.updated", attrs...)
}

func (s *Server) ensureUsageQuotaInitialized() {
	s.usageQuotaOnce.Do(func() {
		if s.usageQuotaHandlers == nil {
			s.usageQuotaHandlers = usagequota.NewHandlers(usageQuotaDeps{s})
		}
	})
}

func (s *Server) usageQuotaArea() *usagequota.Handlers {
	s.ensureUsageQuotaInitialized()
	return s.usageQuotaHandlers
}

func (s *Server) operationalQuotasEnabled() bool {
	return usagequota.Enabled(s.experimentEnabled)
}

func (s *Server) handleAdminQuotaWeights(w http.ResponseWriter, r *http.Request) {
	s.usageQuotaArea().HandleQuotaWeights(w, r)
}
