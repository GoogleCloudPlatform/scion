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

import "context"

// LogGCPServiceAccountEvent logs a registry audit event. A nil receiver is
// safe (see LogMaterialSelectionEvent for why that matters).
func (l *LogAuditLogger) LogGCPServiceAccountEvent(ctx context.Context, e *GCPServiceAccountAuditEvent) error {
	if l == nil || e == nil {
		return nil
	}
	l.logger().LogAttrs(ctx, gcpServiceAccountAuditLevel(e), "GCP service account audit event", gcpServiceAccountAuditAttrs(e)...)
	return nil
}
