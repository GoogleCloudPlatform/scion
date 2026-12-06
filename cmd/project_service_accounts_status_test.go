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

package cmd

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/clitime"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// `scion project service-accounts show` and the MAPPED list column
// (ptone/scion#4018). The Hub is an httptest server.

const saStatusCLIBody = `{
  "account":{"id":"sa-1","displayName":"Worker","scope":"project","email":"worker@example.com"},
  "verification":{"status":"verified","verified":true,"verifiedAt":"2026-10-10T10:00:00Z"},
  "mappings":[
    {"brokerId":"b1","brokerName":"b","profile":"gke","state":"mapped"},
    {"brokerId":"b1","brokerName":"b","profile":"gke-2","state":"not_mapped"},
    {"brokerId":"b1","brokerName":"b","profile":"gke-3","state":"not_reported"}
  ],
  "workloadIdentityBinding":{"state":"unknown","reason":"not checked"},
  "defaultFor":[{"kind":"project"},{"kind":"profile","profile":"gke-2"},{"kind":"hub"}],
  "agents":{"count":3,"names":["a1","a2"]},
  "nextStep":{"code":"not_mapped","brokerName":"b","profile":"gke-2","message":"No Kubernetes service account mapping on profile gke-2 of broker b."}
}`

// saPathHub is saCLIHub that records the request path instead of the query.
func saPathHub(t *testing.T, body string) *string {
	t.Helper()
	seen := new(string)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*seen = r.URL.EscapedPath()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)

	tmpHome := t.TempDir()
	_ = os.Setenv("HOME", tmpHome)
	_ = os.Unsetenv("SCION_HUB_ENDPOINT")
	projectDir := filepath.Join(tmpHome, "project", ".scion")
	require.NoError(t, os.MkdirAll(projectDir, 0755))
	data, err := json.Marshal(map[string]interface{}{
		"project_id": "proj-local",
		"hub":        map[string]interface{}{"enabled": true, "endpoint": srv.URL, "projectId": "scion-proj-1"},
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(projectDir, "settings.json"), data, 0644))
	projectPath = projectDir
	useHubForTest(t, srv.URL)
	return seen
}

func TestPrintSAStatus_AllSections(t *testing.T) {
	restore := clitime.SetNow(func() time.Time { return time.Date(2026, 10, 10, 12, 0, 0, 0, time.UTC) })
	defer restore()

	var st hubclient.GCPServiceAccountStatus
	require.NoError(t, json.Unmarshal([]byte(saStatusCLIBody), &st))
	var buf bytes.Buffer
	printSAStatus(&buf, &st)
	out := buf.String()

	for _, want := range []string{
		"Service account: Worker",
		"Email:  worker@example.com",
		"Scope:  project",
		"Status: verified (checked 2h ago)",
		"b/gke                           mapped",
		"b/gke-2                         not mapped",
		"b/gke-3                         not reported",
		"Workload Identity binding:\n  unknown (not checked)",
		"  project default\n  profile gke-2\n  hub default",
		"Agents using it (3):\n  a1\n  a2\n  ... and 1 more",
		"Next step:\n  No Kubernetes service account mapping on profile gke-2 of broker b.",
	} {
		assert.Contains(t, out, want)
	}
}

func TestPrintSAStatus_MappingDetails(t *testing.T) {
	restore := clitime.SetNow(func() time.Time { return time.Date(2026, 10, 10, 12, 0, 0, 0, time.UTC) })
	defer restore()

	const body = `{
  "account":{"id":"sa-1","scope":"project","email":"worker@example.com"},
  "verification":{"status":"verified","verified":true},
  "mappings":[
    {"brokerId":"b1","brokerName":"b","profile":"gke","state":"mapped","kubernetesServiceAccount":"worker-ksa","namespace":"agents","source":"mapped","reportedAt":"2026-10-10T11:55:00Z"},
    {"brokerId":"b1","brokerName":"b","profile":"gke-2","state":"mapped","kubernetesServiceAccount":"found-ksa","namespace":"team","source":"discovered"},
    {"brokerId":"b1","brokerName":"b","profile":"gke-3","state":"unknown","unknownReason":"report_incomplete","incomplete":true,"incompleteReason":"list_failed","reportedAt":"2026-10-10T11:58:00Z"},
    {"brokerId":"b1","brokerName":"b","profile":"gke-6","state":"unknown","unknownReason":"report_stale","reportedAt":"2026-10-10T11:00:00Z"},
    {"brokerId":"b1","brokerName":"b","profile":"gke-7","state":"unknown","unknownReason":"report_old_version"},
    {"brokerId":"b1","brokerName":"b","profile":"gke-8","state":"unknown","unknownReason":"report_missing"},
    {"brokerId":"b1","brokerName":"b","profile":"gke-9","state":"unknown","unknownReason":"report_incomplete"},
    {"brokerId":"b1","brokerName":"b","profile":"gke-4","state":"unknown","unknownReason":"ambiguous_mapping","ambiguous":true},
    {"brokerId":"b1","brokerName":"b","profile":"gke-10","state":"unknown","unknownReason":"runtime_unrecognized"},
    {"brokerId":"b1","brokerName":"b","profile":"gke-creatable","state":"creatable","kubernetesServiceAccount":"worker","namespace":"agents","source":"created"},
    {"brokerId":"b1","brokerName":"b","profile":"gke-5","state":"mapped"}
  ],
  "workloadIdentityBinding":{"state":"unknown"},
  "defaultFor":[],
  "agents":{"count":0,"names":[]},
  "nextStep":{"code":"none","message":"Nothing missing."}
}`
	var st hubclient.GCPServiceAccountStatus
	require.NoError(t, json.Unmarshal([]byte(body), &st))
	var buf bytes.Buffer
	printSAStatus(&buf, &st)
	out := buf.String()

	for _, want := range []string{
		"b/gke                           mapped (KSA worker-ksa, namespace agents, mapped); reported 5m ago\n",
		"b/gke-2                         mapped (KSA found-ksa, namespace team, discovered)\n",
		"b/gke-3                         unknown; report incomplete: list failed; reported 2m ago\n",
		"b/gke-6                         unknown; report stale; reported 1h ago\n",
		"b/gke-7                         unknown; the broker's report is too old a version to tell\n",
		"b/gke-8                         unknown; no stored report from the broker\n",
		// Incomplete without a named reason still says so.
		"b/gke-9                         unknown; report incomplete: unknown reason\n",
		// An ambiguous mapping is said once, not again as its unknown reason.
		"b/gke-4                         unknown; ambiguous: more than one Kubernetes service account is annotated with it\n",
		// A reason code without its own text is shown as-is.
		"b/gke-10                        unknown; runtime unrecognized\n",
		"b/gke-creatable                 KSA created at start (KSA worker, namespace agents, created)\n",
		// An older broker's entry names only the state.
		"b/gke-5                         mapped\n",
	} {
		assert.Contains(t, out, want)
	}
}

func TestPrintSAStatus_EmptySections(t *testing.T) {
	st := &hubclient.GCPServiceAccountStatus{}
	st.Account.Email = "worker@example.com"
	st.Verification.Status = "failed"
	st.Verification.Error = "permission denied"
	st.WorkloadIdentityBinding.State = "unknown"
	st.NextStep.Message = "Not verified."
	var buf bytes.Buffer
	printSAStatus(&buf, st)
	out := buf.String()

	assert.Contains(t, out, "Service account: worker@example.com", "falls back to the email without a name")
	assert.Contains(t, out, "Status: failed\n  Error:  permission denied")
	assert.Contains(t, out, "no Kubernetes broker profiles in this project")
	assert.Contains(t, out, "Default for:\n  none")
	assert.Contains(t, out, "Agents using it (0):\n  none")
	assert.NotContains(t, out, "bound (", "never claims a binding")
}

func TestPrintSAStatus_WorkloadIdentityTargetsAndStaleness(t *testing.T) {
	restore := clitime.SetNow(func() time.Time { return time.Date(2026, 10, 10, 12, 0, 0, 0, time.UTC) })
	defer restore()

	const mintedBody = `{
  "account":{"id":"sa-1","scope":"project","email":"scion-worker@p.iam.gserviceaccount.com"},
  "verification":{"status":"verified","verified":true},
  "mappings":[],
  "workloadIdentityBinding":{
    "state":"not_bound",
    "reason":"1 of 2 targets bound; 3 Kubernetes targets report no pool; 1 target from stale broker report",
    "targets":[
      {"pool":"p1.svc.id.goog","namespace":"agents","ksa":"scion-worker","member":"serviceAccount:p1.svc.id.goog[agents/scion-worker]","profiles":["a/gke"],"state":"bound","lastHeartbeat":"2026-10-10T11:58:00Z"},
      {"pool":"p2.svc.id.goog","namespace":"team","ksa":"scion-worker","member":"serviceAccount:p2.svc.id.goog[team/scion-worker]","profiles":["old/gke\nfake"],"state":"not_bound","stale":true,"staleReason":"broker_no_longer_reports","manualStep":"gcloud iam service-accounts add-iam-policy-binding 'scion-worker@p.iam.gserviceaccount.com' --role roles/iam.workloadIdentityUser --member 'serviceAccount:p2.svc.id.goog[team/scion-worker]'"},
      {"ksa":"scion-worker","profiles":["nopool/k8s"],"state":"unknown","reason":"no_workload_identity_pool"},
      {"ksa":"scion-worker","profiles":["legacy/k8s"],"state":"unknown","reason":"broker_too_old"},
      {"ksa":"scion-worker","profiles":["flat-k8s"],"state":"unknown","reason":"flat_broker_pool_unreported"}
    ]
  },
  "defaultFor":[],
  "agents":{"count":0,"names":[]},
  "nextStep":{"code":"not_bound","message":"Workload Identity role roles/iam.workloadIdentityUser is not granted on this account for serviceAccount:p2.svc.id.goog[team/scion-worker] (old/gke fake)."}
}`
	var st hubclient.GCPServiceAccountStatus
	require.NoError(t, json.Unmarshal([]byte(mintedBody), &st))
	var buf bytes.Buffer
	printSAStatus(&buf, &st)
	out := buf.String()

	for _, want := range []string{
		"Workload Identity binding:\n  not bound (1 of 2 targets bound; 3 Kubernetes targets report no pool; 1 target from stale broker report)\n",
		"  stored targets (from broker heartbeats):\n",
		"    bound      serviceAccount:p1.svc.id.goog[agents/scion-worker] (a/gke); broker heartbeat 2m ago\n",
		"    not bound  serviceAccount:p2.svc.id.goog[team/scion-worker] (old/gke fake); stored target: the broker no longer reports Workload Identity targets\n",
		"               to grant it by hand: gcloud iam service-accounts add-iam-policy-binding 'scion-worker@p.iam.gserviceaccount.com' --role roles/iam.workloadIdentityUser --member 'serviceAccount:p2.svc.id.goog[team/scion-worker]'\n",
		"    unknown    nopool/k8s; no Workload Identity pool reported\n",
		"    unknown    legacy/k8s; broker too old to report Workload Identity targets\n",
		"    unknown    flat-k8s; flat broker does not report a Workload Identity pool yet\n",
	} {
		assert.Contains(t, out, want)
	}

	var byo hubclient.GCPServiceAccountStatus
	byo.Account.Email = "byo@other.iam.gserviceaccount.com"
	byo.Verification.Status = "verified"
	byo.WorkloadIdentityBinding.State = "unknown"
	byo.WorkloadIdentityBinding.Reason = "not minted by this hub"
	byo.NextStep.Message = "Nothing missing."
	buf.Reset()
	printSAStatus(&buf, &byo)
	assert.Contains(t, buf.String(), "Workload Identity binding:\n  unknown (not minted by this hub)\n")
	assert.NotContains(t, buf.String(), "stored targets")
}

func TestProjectSAShow_AsksForTheStatusOfTheReference(t *testing.T) {
	orig := saveSACLIState()
	defer orig.restore()

	seen := saPathHub(t, saStatusCLIBody)
	outputJSONFlag = false

	out := captureStdout(t, func() {
		require.NoError(t, runSAShow(nil, []string{"Worker SA"}))
	})
	assert.Equal(t, "/api/v1/projects/scion-proj-1/gcp-service-accounts/Worker%20SA/status", *seen,
		"the reference is resolved by the Hub in the linked Scion project")
	assert.Contains(t, out, "Next step:")
}

func TestProjectSAList_MappedColumn(t *testing.T) {
	orig := saveSACLIState()
	defer orig.restore()

	saCLIHub(t, `{"items":[
	  {"id":"sa-1","scope":"project","email":"one@example.com","verified":true,
	   "mapping":{"mappedProfiles":1,"reportedProfiles":2,"unreportedProfiles":0}},
	  {"id":"sa-2","scope":"project","email":"two@example.com","verified":false,
	   "mapping":{"mappedProfiles":0,"reportedProfiles":0,"unreportedProfiles":1}},
	  {"id":"sa-3","scope":"project","email":"three@example.com","verified":false}
	]}`)
	outputJSONFlag = false

	out := captureStdout(t, func() {
		require.NoError(t, runSAList(nil, nil))
	})
	lines := strings.Split(out, "\n")
	require.GreaterOrEqual(t, len(lines), 5, out)
	assert.True(t, strings.HasSuffix(strings.TrimSpace(lines[1]), "MAPPED"), lines[1])
	assert.True(t, strings.HasSuffix(strings.TrimSpace(lines[3]), "yes       1/2"), lines[3])
	assert.True(t, strings.HasSuffix(strings.TrimSpace(lines[4]), "no        -"), lines[4])
	assert.True(t, strings.HasSuffix(strings.TrimSpace(lines[5]), "no        -"), lines[5])
}

func TestProjectSAShow_NotFoundHintsAtOlderHub(t *testing.T) {
	orig := saveSACLIState()
	defer orig.restore()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":{"code":"not_found","message":"not found"}}`))
	}))
	defer srv.Close()
	saPathHub(t, "{}")
	// Repoint the linked project at the 404 server.
	data, err := json.Marshal(map[string]interface{}{
		"project_id": "proj-local",
		"hub":        map[string]interface{}{"enabled": true, "endpoint": srv.URL, "projectId": "scion-proj-1"},
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(projectPath, "settings.json"), data, 0644))
	useHubForTest(t, srv.URL)

	err = runSAShow(nil, []string{"sa-1"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "does not support this command")
}
