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

//go:build !no_sqlite

package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/brokeridentity"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

const (
	hostIdentityX = "host-x@proj.iam.gserviceaccount.com"
	hostIdentityY = "host-y@proj.iam.gserviceaccount.com"
)

// getBrokerHostIdentity reads the broker detail as user and returns its
// hostIdentity object, or nil.
func getBrokerHostIdentity(t *testing.T, srv *Server, user *store.User, id string) *store.HostIdentityStatus {
	t.Helper()
	rec := doRequestAsUser(t, srv, user, http.MethodGet, "/api/v1/runtime-brokers/"+id, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var resp struct {
		HostIdentity *store.HostIdentityStatus `json:"hostIdentity"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	return resp.HostIdentity
}

func recordObservation(t *testing.T, srv *Server, id, outcome, email string) {
	t.Helper()
	srv.recordHostObservation(context.Background(), id, store.HostIdentityObservation{Outcome: outcome, Email: email, ObservedAt: time.Now()})
}

func TestHostIdentityState_DetectionRecorded(t *testing.T) {
	t.Parallel()
	f := newOwnedBrokerFixture(t, false, "host-detection")
	f.update(t, gcpHostBody(hostIdentityX, "proj"))
	stale := f.row(t)

	recordObservation(t, f.srv, f.id, store.HostObservationPresent, hostIdentityY)

	f.requireGCPHost(t, hostIdentityX, "proj")
	hi := getBrokerHostIdentity(t, f.srv, f.owner, f.id)
	require.NotNil(t, hi)
	assert.Equal(t, HostIdentityMismatch, hi.State)
	assert.Equal(t, hostIdentityY, hi.ObservedEmail)
	assert.NotNil(t, hi.ObservedAt)

	// A heartbeat-style write of a copy read earlier leaves the observation.
	stale.Status = store.BrokerStatusOnline
	stale.LastHeartbeat = time.Now()
	require.NoError(t, f.s.UpdateRuntimeBroker(context.Background(), stale))
	hi = getBrokerHostIdentity(t, f.srv, f.owner, f.id)
	require.NotNil(t, hi)
	assert.Equal(t, HostIdentityMismatch, hi.State)
}

func TestHostIdentityState_EmbeddedFlatRecordsObservation(t *testing.T) {
	t.Parallel()
	f := newFlatRegFixture(t, true)
	ctx := context.Background()
	row := registerColocatedFlatRow(t, f, EmbeddedFlatRegistrationOptions{
		HostIdentity: &store.HostIdentityObservation{Outcome: store.HostObservationPresent, Email: hostIdentityX, ObservedAt: time.Now()},
	})

	b, err := f.s.GetRuntimeBroker(ctx, row.ID)
	require.NoError(t, err)
	require.NotNil(t, b.HostObservation)
	assert.Equal(t, hostIdentityX, b.HostObservation.Email)
	assert.Empty(t, b.GCPHostServiceAccountEmail, "the observation is never written to the GCP host fields")
	assert.Equal(t, HostIdentityUnsetDetected, hostIdentityState(b))
}

func TestHostIdentityState_PinnedAbsent(t *testing.T) {
	prev := healthSummaryBrokerLimit
	healthSummaryBrokerLimit = 1
	t.Cleanup(func() { healthSummaryBrokerLimit = prev })

	srv, s := testServer(t)
	ctx := context.Background()
	// Store order is newest first: the pinned broker is created first and
	// would fall past the cap without problem-first ordering.
	createSummaryBroker(t, s, &store.RuntimeBroker{ID: tid("hs-pinned-absent"), Name: "hs-pinned-absent", LastHeartbeat: time.Now()})
	_, err := s.SetRuntimeBrokerGCPHost(ctx, tid("hs-pinned-absent"), hostIdentityX, "proj")
	require.NoError(t, err)
	recordObservation(t, srv, tid("hs-pinned-absent"), store.HostObservationAbsent, "")
	time.Sleep(2 * time.Millisecond)
	createSummaryBroker(t, s, &store.RuntimeBroker{ID: tid("hs-pinned-ok"), Name: "hs-pinned-ok", LastHeartbeat: time.Now()})

	list, raw := getHealthSummaryBrokers(t, srv)
	require.Len(t, list.Items, 1)
	assert.Equal(t, tid("hs-pinned-absent"), list.Items[0].ID)
	require.NotNil(t, list.Items[0].HostIdentity)
	assert.Equal(t, HostIdentityPinnedAbsent, list.Items[0].HostIdentity.State, "distinct from mismatch")
	assert.JSONEq(t, `{"state":"pinned_absent"}`, string(raw[tid("hs-pinned-absent")]["host_identity"]), "no account names in the summary")

	rr := doRequest(t, srv, http.MethodGet, "/api/v1/admin/health/summary", nil)
	require.Equal(t, http.StatusOK, rr.Code)
	var resp HealthSummaryResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &resp))
	found := false
	for _, it := range resp.Attention {
		if it.Kind == HealthAttentionBrokerHostIdentity && it.Subject.ID == tid("hs-pinned-absent") {
			found = true
			assert.NotContains(t, it.Message, hostIdentityX)
		}
	}
	assert.True(t, found, "an attention item names the broker")
}

func TestHostIdentityState_UpdateResolves(t *testing.T) {
	t.Parallel()
	f := newOwnedBrokerFixture(t, false, "host-update-resolves")
	f.update(t, gcpHostBody(hostIdentityX, "proj"))
	recordObservation(t, f.srv, f.id, store.HostObservationPresent, hostIdentityY)
	require.Equal(t, HostIdentityMismatch, getBrokerHostIdentity(t, f.srv, f.owner, f.id).State)

	f.update(t, gcpHostBody(hostIdentityY, "proj"))

	assert.Equal(t, HostIdentityMatch, getBrokerHostIdentity(t, f.srv, f.owner, f.id).State, "no new observation needed")
}

func TestHostIdentityState_Visibility(t *testing.T) {
	t.Parallel()
	f := newOwnedBrokerFixture(t, false, "host-visibility")
	f.update(t, gcpHostBody(hostIdentityX, "proj"))
	recordObservation(t, f.srv, f.id, store.HostObservationPresent, hostIdentityY)

	owner := getBrokerHostIdentity(t, f.srv, f.owner, f.id)
	require.NotNil(t, owner)
	assert.Equal(t, hostIdentityY, owner.ObservedEmail, "a caller allowed to update the broker sees the observed account")

	reader := newHubMemberUser(t, f.s, "host-visibility-reader")
	other := getBrokerHostIdentity(t, f.srv, reader, f.id)
	require.NotNil(t, other)
	assert.Equal(t, HostIdentityMismatch, other.State)
	assert.Empty(t, other.ObservedEmail, "other readers see only the state")
	assert.Nil(t, other.ObservedAt)

	// A remote broker that was never observed has no hostIdentity.
	remote := newOwnedBrokerFixture(t, false, "host-visibility-remote")
	assert.Nil(t, getBrokerHostIdentity(t, remote.srv, remote.owner, remote.id))
}

func TestHostIdentityState_Unknown(t *testing.T) {
	t.Parallel()
	f := newOwnedBrokerFixture(t, false, "host-unknown")
	f.update(t, gcpHostBody(hostIdentityX, "proj"))
	recordObservation(t, f.srv, f.id, store.HostObservationUnavailable, "")

	hi := getBrokerHostIdentity(t, f.srv, f.owner, f.id)
	require.NotNil(t, hi)
	assert.Equal(t, HostIdentityUnknown, hi.State)
	assert.False(t, hostIdentityIsProblem(hi.State))
}

func TestHostIdentityState_EmbeddedFlatCloudRunWritesGCPHostAndSkipsObservation(t *testing.T) {
	f := newFlatRegFixture(t, true)
	setFlatExperiments(t, f.srv, true, true)
	ctx := context.Background()

	target := cloudRunTargetFor("embedded-cr")
	id := &brokeridentity.Identity{
		SchemaVersion:   brokeridentity.SchemaVersion,
		InstanceKey:     "local-cr",
		RuntimeBrokerID: tid("embedded-flat-cr-row"),
		RuntimeTarget:   *target,
		ExecutionScope: brokeridentity.ExecutionScope{
			Type:     config.RuntimeTargetTypeCloudRun,
			CloudRun: &brokeridentity.CloudRunScope{ProjectNumber: "123456789012", Region: "us-central1"},
		},
	}
	instFor := func(sa string) config.V1RuntimeBrokerInstanceConfig {
		return config.V1RuntimeBrokerInstanceConfig{
			Key:  "local-cr",
			Name: "local-cr",
			RuntimeTarget: &config.V1RuntimeTargetConfig{
				Type:           config.RuntimeTargetTypeCloudRun,
				DisplayName:    "Embedded Cloud Run",
				ProjectID:      "cr-proj-a",
				Region:         "us-central1",
				ServiceAccount: sa,
			},
		}
	}
	obs := &store.HostIdentityObservation{
		Outcome:    store.HostObservationPresent,
		Email:      "hub-vm-host@hub-proj.iam.gserviceaccount.com",
		ObservedAt: time.Now(),
	}

	const (
		saInitial = "agents-init@cr-proj-a.iam.gserviceaccount.com"
		saNext    = "agents-next@cr-proj-b.iam.gserviceaccount.com"
		saPinned  = "pinned-admin@cr-proj-pin.iam.gserviceaccount.com"
	)

	// 1. Initial activation writes runtime_target.service_account + project via
	// SetRuntimeBrokerGCPHostDetected and does NOT record HostObservation.
	row, err := f.srv.RegisterEmbeddedFlatRuntimeBroker(ctx, id, instFor(saInitial), EmbeddedFlatRegistrationOptions{
		Endpoint:     "http://localhost:9800",
		HostIdentity: obs,
	})
	require.NoError(t, err)
	assert.Equal(t, saInitial, row.GCPHostServiceAccountEmail)
	assert.Equal(t, "cr-proj-a", row.GCPHostProjectID)
	assert.Equal(t, store.GCPHostSourceDetected, row.GCPHostSource)
	assert.Nil(t, row.HostObservation, "cloudrun embedded flat rows must not record host metadata observation")
	assert.Equal(t, HostIdentityUnobserved, hostIdentityState(row))

	// 2. Pre-seed a stale pre-I5a HostObservation on the cloudrun row (as an
	// older Hub binary recorded before I5a) and re-activate with a changed
	// service_account: activation refreshes the detected GCP host pair AND
	// clears the stale HostObservation back to unobserved instead of leaving a
	// permanent mismatch.
	require.NoError(t, f.s.RecordRuntimeBrokerHostObservation(ctx, row.ID, *obs))
	staleRow, err := f.s.GetRuntimeBroker(ctx, row.ID)
	require.NoError(t, err)
	require.Equal(t, HostIdentityMismatch, hostIdentityState(staleRow), "precondition: pre-I5a observation causes mismatch")

	row, err = f.srv.RegisterEmbeddedFlatRuntimeBroker(ctx, id, instFor(saNext), EmbeddedFlatRegistrationOptions{
		Endpoint:     "http://localhost:9800",
		HostIdentity: obs,
	})
	require.NoError(t, err)
	assert.Equal(t, saNext, row.GCPHostServiceAccountEmail)
	assert.Equal(t, "cr-proj-b", row.GCPHostProjectID)
	assert.Equal(t, store.GCPHostSourceDetected, row.GCPHostSource)
	assert.Nil(t, row.HostObservation, "re-activation must clear pre-I5a HostObservation on cloudrun rows")
	assert.Equal(t, HostIdentityUnobserved, hostIdentityState(row))

	// 3. Admin-pinned set value (GCPHostSourceAdmin) wins over config and logs a warning.
	_, err = f.s.SetRuntimeBrokerGCPHost(ctx, row.ID, saPinned, "cr-proj-pin")
	require.NoError(t, err)

	var logBuf bytes.Buffer
	origLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(origLogger) })

	row, err = f.srv.RegisterEmbeddedFlatRuntimeBroker(ctx, id, instFor(saNext), EmbeddedFlatRegistrationOptions{
		Endpoint:     "http://localhost:9800",
		HostIdentity: obs,
	})
	require.NoError(t, err)
	assert.Equal(t, saPinned, row.GCPHostServiceAccountEmail)
	assert.Equal(t, "cr-proj-pin", row.GCPHostProjectID)
	assert.Equal(t, store.GCPHostSourceAdmin, row.GCPHostSource)
	assert.Contains(t, logBuf.String(), saNext, "warning must note the configured vs admin-pinned difference")

	// 4. Admin-pinned cleared value (GCPHostSourceAdmin with empty pair) also wins and logs a warning.
	_, err = f.s.SetRuntimeBrokerGCPHost(ctx, row.ID, "", "")
	require.NoError(t, err)
	logBuf.Reset()

	row, err = f.srv.RegisterEmbeddedFlatRuntimeBroker(ctx, id, instFor(saNext), EmbeddedFlatRegistrationOptions{
		Endpoint:     "http://localhost:9800",
		HostIdentity: obs,
	})
	require.NoError(t, err)
	assert.Empty(t, row.GCPHostServiceAccountEmail)
	assert.Empty(t, row.GCPHostProjectID)
	assert.Equal(t, store.GCPHostSourceAdmin, row.GCPHostSource)
	assert.Contains(t, logBuf.String(), saNext, "warning must note the configured vs admin-cleared difference")
	assert.Nil(t, row.HostObservation)

	// 5. Non-cloudrun embedded flat rows keep recording HostObservation unchanged.
	dockerTarget := &api.RuntimeTargetDescriptor{ID: tid("docker-target-embedded"), Type: config.RuntimeTargetTypeDocker, DisplayName: "Embedded Docker"}
	dockerID := &brokeridentity.Identity{
		SchemaVersion:   brokeridentity.SchemaVersion,
		InstanceKey:     "local-docker",
		RuntimeBrokerID: tid("embedded-flat-docker-row"),
		RuntimeTarget:   *dockerTarget,
		ExecutionScope: brokeridentity.ExecutionScope{
			Type:   config.RuntimeTargetTypeDocker,
			Docker: &brokeridentity.DockerScope{DaemonID: "daemon-1", Endpoint: "unix:///var/run/docker.sock"},
		},
	}
	dockerInst := config.V1RuntimeBrokerInstanceConfig{
		Key:  "local-docker",
		Name: "local-docker",
		RuntimeTarget: &config.V1RuntimeTargetConfig{
			Type:        config.RuntimeTargetTypeDocker,
			DisplayName: "Embedded Docker",
		},
	}
	dockerRow, err := f.srv.RegisterEmbeddedFlatRuntimeBroker(ctx, dockerID, dockerInst, EmbeddedFlatRegistrationOptions{
		Endpoint:     "http://localhost:9800",
		HostIdentity: obs,
	})
	require.NoError(t, err)
	require.NotNil(t, dockerRow.HostObservation, "non-cloudrun embedded flat rows must still record HostObservation")
	assert.Equal(t, obs.Email, dockerRow.HostObservation.Email)
}

func TestHostIdentityState_EmbeddedFlatKubernetesGCPHost(t *testing.T) {
	f := newFlatRegFixture(t, true)
	ctx := context.Background()

	k8sTarget := &api.RuntimeTargetDescriptor{
		ID:          tid("k8s-target-embedded-gsa"),
		Type:        config.RuntimeTargetTypeKubernetes,
		DisplayName: "Embedded Kubernetes",
	}
	k8sID := &brokeridentity.Identity{
		SchemaVersion:   brokeridentity.SchemaVersion,
		InstanceKey:     "kubernetes",
		RuntimeBrokerID: tid("embedded-flat-k8s-gsa-row"),
		RuntimeTarget:   *k8sTarget,
		ExecutionScope: brokeridentity.ExecutionScope{
			Type: config.RuntimeTargetTypeKubernetes,
			Kubernetes: &brokeridentity.KubernetesScope{
				ClusterUID: "cluster-uid-12484",
				Namespace:  "agents",
			},
		},
	}
	instFor := func(gsa string) config.V1RuntimeBrokerInstanceConfig {
		return config.V1RuntimeBrokerInstanceConfig{
			Key:  "kubernetes",
			Name: "Kubernetes",
			RuntimeTarget: &config.V1RuntimeTargetConfig{
				Type:              config.RuntimeTargetTypeKubernetes,
				DisplayName:       "Embedded Kubernetes",
				Namespace:         "agents",
				GCPServiceAccount: gsa,
			},
		}
	}

	const (
		hubPodSA     = "tfha-gke-h3-hub@example-project.iam.gserviceaccount.com"
		agentSAInit  = "tfha-gke-h3-agent@example-project.iam.gserviceaccount.com"
		agentSANext  = "tfha-gke-h4-agent@other-project.iam.gserviceaccount.com"
		adminPinned  = "admin-pinned-sa@pinned-project.iam.gserviceaccount.com"
		computeDefSA = "123456789012-compute@developer.gserviceaccount.com"
		appspotDefSA = "example-project@appspot.gserviceaccount.com"
	)
	hubObs := &store.HostIdentityObservation{
		Outcome:    store.HostObservationPresent,
		Email:      hubPodSA,
		ObservedAt: time.Now(),
	}

	// 1. Unconfigured gcp_service_account MUST NEVER populate
	// gcpHostServiceAccountEmail from the Hub pod's HostIdentity observation.
	row, err := f.srv.RegisterEmbeddedFlatRuntimeBroker(ctx, k8sID, instFor(""), EmbeddedFlatRegistrationOptions{
		Endpoint:     "http://localhost:9800",
		HostIdentity: hubObs,
	})
	require.NoError(t, err)
	assert.Empty(t, row.GCPHostServiceAccountEmail, "Hub pod HostIdentity must never populate gcpHostServiceAccountEmail")
	assert.Empty(t, row.GCPHostProjectID)
	require.NotNil(t, row.HostObservation)
	assert.Equal(t, hubPodSA, row.HostObservation.Email)

	// Passthrough Check 2 fails closed when gcpHostServiceAccountEmail is unset.
	adminUser := &store.User{
		ID:          tid("k8s-gsa-admin"),
		Email:       "k8s-gsa-admin@example.com",
		DisplayName: "K8s Admin",
		Role:        "admin",
		Status:      "active",
		Created:     time.Now(),
	}
	require.NoError(t, f.s.CreateUser(ctx, adminUser))
	adminCtx := contextWithIdentity(ctx, NewAuthenticatedUser(adminUser.ID, adminUser.Email, adminUser.DisplayName, adminUser.Role, ""))
	denial := f.srv.evaluatePassthroughIdentity(adminCtx, nil, row, "", SurfacePassthroughCreate)
	require.NotNil(t, denial, "passthrough must fail closed when gcpHostServiceAccountEmail is unset")
	assert.Contains(t, denial.msg, "gcpHostServiceAccountEmail")

	// 2. Default Compute Engine and App Engine SAs are refused and leave
	// gcpHostServiceAccountEmail unset.
	for _, badSA := range []string{computeDefSA, appspotDefSA, "not-an-sa@example.com"} {
		row, err = f.srv.RegisterEmbeddedFlatRuntimeBroker(ctx, k8sID, instFor(badSA), EmbeddedFlatRegistrationOptions{
			Endpoint:     "http://localhost:9800",
			HostIdentity: hubObs,
		})
		require.NoError(t, err)
		assert.Empty(t, row.GCPHostServiceAccountEmail, "invalid/default SA %q must be refused", badSA)
		assert.Empty(t, row.GCPHostProjectID)
	}

	// 3. Configured gcp_service_account matching the Hub pod's own observed
	// HostIdentity.Email (case-insensitive) is refused.
	row, err = f.srv.RegisterEmbeddedFlatRuntimeBroker(ctx, k8sID, instFor(strings.ToUpper(hubPodSA)), EmbeddedFlatRegistrationOptions{
		Endpoint:     "http://localhost:9800",
		HostIdentity: hubObs,
	})
	require.NoError(t, err)
	assert.Empty(t, row.GCPHostServiceAccountEmail, "configured SA matching Hub pod HostIdentity must be refused")
	assert.Empty(t, row.GCPHostProjectID)

	// 4. Valid explicit agent GSA populates gcpHostServiceAccountEmail and
	// gcpHostProjectId via SetRuntimeBrokerGCPHostDetected, and clears the
	// stale Hub pod HostObservation so no false HostIdentityMismatch is raised.
	row, err = f.srv.RegisterEmbeddedFlatRuntimeBroker(ctx, k8sID, instFor(agentSAInit), EmbeddedFlatRegistrationOptions{
		Endpoint:     "http://localhost:9800",
		HostIdentity: hubObs,
	})
	require.NoError(t, err)
	assert.Equal(t, agentSAInit, row.GCPHostServiceAccountEmail)
	assert.Equal(t, "example-project", row.GCPHostProjectID)
	assert.Equal(t, store.GCPHostSourceDetected, row.GCPHostSource)
	assert.Nil(t, row.HostObservation, "stale Hub pod observation must be cleared when agent GSA is populated")
	assert.Equal(t, HostIdentityUnobserved, hostIdentityState(row))

	// hostIdentityIsHubOwn remains true for embedded flat Kubernetes brokers
	// (unchanged; changing it requires a separate security design review).
	assert.True(t, f.srv.hostIdentityIsHubOwn(row), "hostIdentityIsHubOwn must stay true for embedded flat Kubernetes brokers")

	// Passthrough Check 3 (EvaluateActAs) remains enforced: denied when caller
	// lacks actAs on agentSAInit, and allowed when caller holds actAs.
	enforceSAAssign(f.srv, store.NewFakeCallerPermissionChecker())
	denial = f.srv.evaluatePassthroughIdentity(adminCtx, nil, row, "", SurfacePassthroughCreate)
	require.NotNil(t, denial, "passthrough Check 3 must deny when caller lacks actAs")
	assert.NotContains(t, denial.msg, "Set gcpHostServiceAccountEmail", "Check 2 must pass once agent GSA is populated")

	enforceSAAssign(f.srv, store.NewFakeCallerPermissionChecker().AllowTarget(agentSAInit))
	assert.Nil(t, f.srv.evaluatePassthroughIdentity(adminCtx, nil, row, "", SurfacePassthroughCreate),
		"passthrough must succeed for Hub admin with actAs on populated agent GSA")

	// Reset checker to deny-all before testing PATCH enforcement below.
	enforceSAAssign(f.srv, store.NewFakeCallerPermissionChecker())

	// 5. Re-registration with a new valid agent GSA updates the detected pair.
	row, err = f.srv.RegisterEmbeddedFlatRuntimeBroker(ctx, k8sID, instFor(agentSANext), EmbeddedFlatRegistrationOptions{
		Endpoint:     "http://localhost:9800",
		HostIdentity: hubObs,
	})
	require.NoError(t, err)
	assert.Equal(t, agentSANext, row.GCPHostServiceAccountEmail)
	assert.Equal(t, "other-project", row.GCPHostProjectID)
	assert.Equal(t, store.GCPHostSourceDetected, row.GCPHostSource)

	// 6. Admin-pinned set value (GCPHostSourceAdmin) wins over configured
	// runtime_target.gcp_service_account.
	_, err = f.s.SetRuntimeBrokerGCPHost(ctx, row.ID, adminPinned, "pinned-project")
	require.NoError(t, err)

	row, err = f.srv.RegisterEmbeddedFlatRuntimeBroker(ctx, k8sID, instFor(agentSAInit), EmbeddedFlatRegistrationOptions{
		Endpoint:     "http://localhost:9800",
		HostIdentity: hubObs,
	})
	require.NoError(t, err)
	assert.Equal(t, adminPinned, row.GCPHostServiceAccountEmail)
	assert.Equal(t, "pinned-project", row.GCPHostProjectID)
	assert.Equal(t, store.GCPHostSourceAdmin, row.GCPHostSource)

	// 7. Admin-pinned cleared value (GCPHostSourceAdmin with empty pair) also
	// wins over configured runtime_target.gcp_service_account.
	_, err = f.s.SetRuntimeBrokerGCPHost(ctx, row.ID, "", "")
	require.NoError(t, err)

	row, err = f.srv.RegisterEmbeddedFlatRuntimeBroker(ctx, k8sID, instFor(agentSAInit), EmbeddedFlatRegistrationOptions{
		Endpoint:     "http://localhost:9800",
		HostIdentity: hubObs,
	})
	require.NoError(t, err)
	assert.Empty(t, row.GCPHostServiceAccountEmail)
	assert.Empty(t, row.GCPHostProjectID)
	assert.Equal(t, store.GCPHostSourceAdmin, row.GCPHostSource)

	// 8. hostSAClaimWriteAllowed remains enforced on HTTP PATCH for the
	// embedded flat Kubernetes broker when caller lacks actAs.
	patchRec := doRequest(t, f.srv, http.MethodPatch, "/api/v1/runtime-brokers/"+row.ID, map[string]any{
		"gcpHostServiceAccountEmail": agentSAInit,
		"gcpHostProjectId":           "example-project",
	})
	assert.Equal(t, http.StatusForbidden, patchRec.Code, "PATCH must still enforce hostSAClaimWriteAllowed / EvaluateActAs: %s", patchRec.Body.String())
}
