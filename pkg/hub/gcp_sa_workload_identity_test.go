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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

const wiTestGSA = "scion-foo@hub-proj.iam.gserviceaccount.com"

// Bound and failed Workload Identity binding audit events emit the IAM
// member in the JSON log record; a no-pool entry omits member because none
// was computed.
func TestWorkloadIdentityAuditEvent_BoundMemberEmitted(t *testing.T) {
	buf := captureAuditLogs(t)
	s := &Server{auditLogger: NewLogAuditLogger("[Test]", false)}
	sa := &store.GCPServiceAccount{ID: "sa-1", Email: wiTestGSA}

	svc := s.gcpSvc()
	svc.LogWorkloadIdentityBindingsAudit(context.Background(), "proj-1", sa, []api.WorkloadIdentityBinding{
		{
			Member:   "serviceAccount:p1.svc.id.goog[agents/scion-foo]",
			Profiles: []string{"a/gke"},
			State:    api.WorkloadIdentityBindingBound,
		},
		{
			Member:   "serviceAccount:nope.svc.id.goog[agents/scion-foo]",
			Profiles: []string{"b/gke"},
			State:    api.WorkloadIdentityBindingSkipped,
			Reason:   api.WorkloadIdentityReasonPoolNotFound,
		},
		{
			Profiles: []string{"old/k8s"},
			State:    api.WorkloadIdentityBindingSkipped,
			Reason:   api.WorkloadIdentityReasonNoPool,
		},
	})

	var recs []map[string]any
	for _, r := range auditRecords(t, buf) {
		if r["msg"] == "GCP token audit event" {
			recs = append(recs, r)
		}
	}
	require.Len(t, recs, 3)

	assert.Equal(t, string(GCPTokenEventWIBinding), recs[0]["event_type"])
	assert.Equal(t, true, recs[0]["success"])
	assert.Equal(t, "proj-1", recs[0]["project_id"])
	assert.Equal(t, wiTestGSA, recs[0]["sa_email"])
	assert.Equal(t, "sa-1", recs[0]["sa_id"])
	assert.Equal(t, "serviceAccount:p1.svc.id.goog[agents/scion-foo]", recs[0]["member"])
	assert.NotContains(t, recs[0], "fail_reason")

	assert.Equal(t, false, recs[1]["success"])
	assert.Equal(t, "serviceAccount:nope.svc.id.goog[agents/scion-foo]", recs[1]["member"])
	assert.Equal(t, "pool_not_found serviceAccount:nope.svc.id.goog[agents/scion-foo]", recs[1]["fail_reason"])

	assert.Equal(t, false, recs[2]["success"])
	assert.NotContains(t, recs[2], "member")
	assert.Equal(t, "no_workload_identity_pool old/k8s", recs[2]["fail_reason"])
}
