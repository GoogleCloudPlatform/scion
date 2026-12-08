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
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	policytroubleshooterpb "cloud.google.com/go/policytroubleshooter/iam/apiv3/iampb"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/gcp"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	gax "github.com/googleapis/gax-go/v2"
)

func newCountingChecker() *countingChecker {
	return &countingChecker{
		inner: store.NewFakeCallerPermissionChecker(),
	}
}

var (
	cacheCaller = store.Principal{
		Kind:                store.PrincipalAgent,
		ID:                  "agent-1",
		ServiceAccountEmail: "caller@proj.iam.gserviceaccount.com",
	}

	cacheTargetSA = &store.GCPServiceAccount{
		ID:        "sa-1",
		Email:     "target@proj.iam.gserviceaccount.com",
		ProjectID: "proj",
	}

	cacheTargetSA2 = &store.GCPServiceAccount{
		ID:        "sa-2",
		Email:     "target2@proj.iam.gserviceaccount.com",
		ProjectID: "proj",
	}
)

// fakePTClient is a scriptable PTClient for tests.
type fakePTClient struct {
	resp *policytroubleshooterpb.TroubleshootIamPolicyResponse
	err  error
	// captured records the last request for assertions.
	captured *policytroubleshooterpb.TroubleshootIamPolicyRequest
}

var (
	testCaller = store.Principal{
		Kind:                store.PrincipalAgent,
		ID:                  "agent-1",
		ServiceAccountEmail: "agent@my-project.iam.gserviceaccount.com",
	}

	testTargetSA = &store.GCPServiceAccount{
		ID:        "sa-1",
		Email:     "target@target-project.iam.gserviceaccount.com",
		ProjectID: "target-project",
	}

	testHubSAEmail = "hub-sa@hub-project.iam.gserviceaccount.com"
)

func (f *fakePTClient) TroubleshootIamPolicy(
	_ context.Context,
	req *policytroubleshooterpb.TroubleshootIamPolicyRequest,
	_ ...gax.CallOption,
) (*policytroubleshooterpb.TroubleshootIamPolicyResponse, error) {
	f.captured = req
	return f.resp, f.err
}

// countingChecker wraps a FakeCallerPermissionChecker and tracks call counts
// per target SA email.
type countingChecker struct {
	mu    sync.Mutex
	inner *store.FakeCallerPermissionChecker
	calls int
}

func (c *countingChecker) CanActAs(ctx context.Context, caller store.Principal, targetSA *store.GCPServiceAccount) (store.ActAsResult, error) {
	c.mu.Lock()
	c.calls++
	c.mu.Unlock()
	return c.inner.CanActAs(ctx, caller, targetSA)
}

func (c *countingChecker) callCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls
}

// Staying pkg/hub test helpers retained while remaining GCP tests migrate in
// follow-up waves (T2–T4).

func profileSAMappingDecision(broker *store.RuntimeBroker, profileName, account string, now time.Time) SAMappingDecision {
	return profileSAMappingDecisionWithCreate(broker, profileName, account, false, now)
}

func profileSAMappingDecisionOn(brokerName string, profile *store.BrokerProfile, account string, now time.Time) SAMappingDecision {
	return profileSAMappingDecisionOnWithCreate(brokerName, profile, account, false, false, "", now)
}

func kubernetesIdentityNotMapped(broker *store.RuntimeBroker, profileName string, gcpID *store.GCPIdentityConfig, now time.Time) *identityNotMappedPrecheck {
	return kubernetesIdentityNotMappedWithCreate(broker, profileName, gcpID, false, now)
}

func kubernetesProfileMappingDecision(p kubernetesProfileMappings, account string, now time.Time) SAMappingDecision {
	return p.DecisionFor(account, false, now)
}

func mappingViewWarningsAt(v projectSAMappingView, sas []*store.GCPServiceAccount, now time.Time) []string {
	return v.WarningsAtWithExperiment(sas, false, now)
}

func gcpSAProfileMappings(email string, profiles []kubernetesProfileMappings, now time.Time) []GCPServiceAccountProfileMapping {
	return gcpSAProfileMappingsFor(email, false, profiles, now)
}

func saRemovePath(projectID, saID string) string {
	return fmt.Sprintf("/api/v1/projects/%s/gcp-service-accounts/%s", projectID, saID)
}

type wiReadStubAdmin struct {
	readCalls    []string
	readRoles    []string
	membersFn    func(call int, saEmail, role string) ([]string, error)
	membersCtxFn func(ctx context.Context, call int, saEmail, role string) ([]string, error)
	writeCalls   int
	writeErr     error
}

func (a *wiReadStubAdmin) CreateServiceAccount(context.Context, string, string, string, string) (string, string, error) {
	return "", "", errors.New("unexpected CreateServiceAccount")
}

func (a *wiReadStubAdmin) DeleteServiceAccount(context.Context, string) error {
	return errors.New("unexpected DeleteServiceAccount")
}

func (a *wiReadStubAdmin) SetIAMPolicy(context.Context, string, string, string) error {
	return errors.New("unexpected SetIAMPolicy")
}

func (a *wiReadStubAdmin) AddRoleMembers(context.Context, string, string, []string) error {
	a.writeCalls++
	return a.writeErr
}

func (a *wiReadStubAdmin) RoleMembers(ctx context.Context, saEmail, role string) ([]string, error) {
	a.readCalls = append(a.readCalls, saEmail)
	a.readRoles = append(a.readRoles, role)
	if a.membersCtxFn != nil {
		return a.membersCtxFn(ctx, len(a.readCalls), saEmail, role)
	}
	if a.membersFn != nil {
		return a.membersFn(len(a.readCalls), saEmail, role)
	}
	return nil, nil
}

func withWIBindingClock(t *testing.T, start time.Time) *time.Time {
	t.Helper()
	now := start
	prev := gcp.GcpSAWIBindingNow
	gcp.GcpSAWIBindingNow = func() time.Time { return now }
	t.Cleanup(func() { gcp.GcpSAWIBindingNow = prev })
	return &now
}
