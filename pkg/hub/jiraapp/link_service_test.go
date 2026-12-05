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

package jiraapp

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

type fakeLinkStore struct {
	mu       sync.Mutex
	projects map[string]store.Project
	asas     map[string]store.JiraServiceAccount
	links    map[string]store.JiraProjectLink
	bindings map[string]map[string]store.JiraProjectBinding // projectID -> jiraProjectID -> binding
	nextID   int
}

func newFakeLinkStore() *fakeLinkStore {
	return &fakeLinkStore{
		projects: make(map[string]store.Project),
		asas:     make(map[string]store.JiraServiceAccount),
		links:    make(map[string]store.JiraProjectLink),
		bindings: make(map[string]map[string]store.JiraProjectBinding),
	}
}

func (f *fakeLinkStore) addProject(id, name, slug string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.projects[id] = store.Project{ID: id, Name: name, Slug: slug}
}

func (f *fakeLinkStore) addASA(sa store.JiraServiceAccount) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.asas[sa.ID] = sa
}

func (f *fakeLinkStore) GetProject(_ context.Context, id string) (*store.Project, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p, ok := f.projects[id]
	if !ok {
		return nil, store.ErrNotFound
	}
	return &p, nil
}

func (f *fakeLinkStore) ListProjects(_ context.Context, _ store.ProjectFilter, _ store.ListOptions) (*store.ListResult[store.Project], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	items := make([]store.Project, 0, len(f.projects))
	for _, p := range f.projects {
		items = append(items, p)
	}
	return &store.ListResult[store.Project]{Items: items, TotalCount: len(items)}, nil
}

func (f *fakeLinkStore) CreateJiraServiceAccount(_ context.Context, sa *store.JiraServiceAccount) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.asas[sa.ID] = *sa
	return nil
}

func (f *fakeLinkStore) GetJiraServiceAccount(_ context.Context, id string) (*store.JiraServiceAccount, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	a, ok := f.asas[id]
	if !ok {
		return nil, store.ErrNotFound
	}
	return &a, nil
}

func (f *fakeLinkStore) GetJiraServiceAccountByName(_ context.Context, name string) (*store.JiraServiceAccount, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, a := range f.asas {
		if a.Name == name {
			cp := a
			return &cp, nil
		}
	}
	return nil, store.ErrNotFound
}

func (f *fakeLinkStore) GetJiraServiceAccountByAccountID(_ context.Context, accountID string) (*store.JiraServiceAccount, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, a := range f.asas {
		if a.AccountID == accountID {
			cp := a
			return &cp, nil
		}
	}
	return nil, store.ErrNotFound
}

func (f *fakeLinkStore) ListJiraServiceAccounts(_ context.Context) ([]store.JiraServiceAccount, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]store.JiraServiceAccount, 0, len(f.asas))
	for _, a := range f.asas {
		out = append(out, a)
	}
	return out, nil
}

func (f *fakeLinkStore) UpdateJiraServiceAccount(_ context.Context, sa *store.JiraServiceAccount, _ time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.asas[sa.ID] = *sa
	return nil
}

func (f *fakeLinkStore) UpdateJiraServiceAccountStatus(_ context.Context, id string, upd store.JiraServiceAccountStatusUpdate) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	a, ok := f.asas[id]
	if !ok {
		return false, store.ErrNotFound
	}
	checkedAt := upd.CheckedAt.UTC().Truncate(time.Microsecond)
	if a.Status.CheckedAt != nil && !checkedAt.After(a.Status.CheckedAt.UTC().Truncate(time.Microsecond)) {
		return false, nil
	}
	nextStatus := upd.Status
	nextStatus.CheckedAt = &checkedAt
	if upd.PreserveMCPStatus {
		if a.Status.MCPOK != nil {
			v := *a.Status.MCPOK
			nextStatus.MCPOK = &v
		} else {
			nextStatus.MCPOK = nil
		}
		if a.Status.MCPReadOK != nil {
			v := *a.Status.MCPReadOK
			nextStatus.MCPReadOK = &v
		} else {
			nextStatus.MCPReadOK = nil
		}
		nextStatus.MCPErrorCode = a.Status.MCPErrorCode
	}
	if upd.PreserveState {
		nextStatus.State = a.Status.State
	}
	a.Status = nextStatus
	if upd.DisplayName != nil {
		a.DisplayName = *upd.DisplayName
	}
	if upd.GrantedScopes != nil {
		a.GrantedScopes = append([]string(nil), (*upd.GrantedScopes)...)
	}
	f.asas[id] = a
	return true, nil
}

func (f *fakeLinkStore) DeleteJiraServiceAccount(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, l := range f.links {
		if l.ServiceAccountID == id {
			return store.ErrJiraServiceAccountInUse
		}
	}
	delete(f.asas, id)
	return nil
}

func (f *fakeLinkStore) CreateJiraProjectLink(_ context.Context, link *store.JiraProjectLink) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, exists := f.links[link.ProjectID]; exists {
		return store.ErrJiraProjectLinkExists
	}
	if asa, ok := f.asas[link.ServiceAccountID]; ok {
		if reqScope := strings.TrimSpace(link.RequiredScope); reqScope != "" && !slices.Contains(asa.GrantedScopes, reqScope) {
			return store.ErrJiraAccessLevelNotAllowed
		}
	}
	cp := *link
	cp.RequiredScope = ""
	f.links[link.ProjectID] = cp
	return nil
}

func (f *fakeLinkStore) GetJiraProjectLink(_ context.Context, projectID string) (*store.JiraProjectLink, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	l, ok := f.links[projectID]
	if !ok {
		return nil, store.ErrNotFound
	}
	cp := l
	if l.Status.Bindings != nil {
		cp.Status.Bindings = make(map[string]string, len(l.Status.Bindings))
		for k, v := range l.Status.Bindings {
			cp.Status.Bindings[k] = v
		}
	}
	return &cp, nil
}

func (f *fakeLinkStore) ListJiraProjectLinks(_ context.Context) ([]store.JiraProjectLink, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]store.JiraProjectLink, 0, len(f.links))
	for _, l := range f.links {
		out = append(out, l)
	}
	return out, nil
}

func (f *fakeLinkStore) ListJiraProjectLinksByASA(_ context.Context, asaID string) ([]store.JiraProjectLink, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]store.JiraProjectLink, 0)
	for _, l := range f.links {
		if l.ServiceAccountID == asaID {
			out = append(out, l)
		}
	}
	return out, nil
}

func (f *fakeLinkStore) DeleteJiraProjectLink(_ context.Context, projectID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.links[projectID]; !ok {
		return store.ErrNotFound
	}
	delete(f.links, projectID)
	delete(f.bindings, projectID)
	return nil
}

func (f *fakeLinkStore) ForceDeleteJiraServiceAccount(_ context.Context, asaID string) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.asas[asaID]; !ok {
		return nil, store.ErrNotFound
	}
	var deleted []string
	for pid, l := range f.links {
		if l.ServiceAccountID == asaID {
			deleted = append(deleted, pid)
			delete(f.links, pid)
			delete(f.bindings, pid)
		}
	}
	delete(f.asas, asaID)
	sort.Strings(deleted)
	return deleted, nil
}

func (f *fakeLinkStore) GetJiraProjectBinding(_ context.Context, projectID, jiraProjectID string) (*store.JiraProjectBinding, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	b, ok := f.bindings[projectID][jiraProjectID]
	if !ok {
		return nil, store.ErrNotFound
	}
	return &b, nil
}

func (f *fakeLinkStore) ListJiraProjectBindings(_ context.Context, projectID string) ([]store.JiraProjectBinding, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]store.JiraProjectBinding, 0, len(f.bindings[projectID]))
	for _, b := range f.bindings[projectID] {
		out = append(out, b)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].JiraProjectKey < out[j].JiraProjectKey })
	return out, nil
}

func (f *fakeLinkStore) ListAllJiraProjectBindings(_ context.Context) ([]store.JiraProjectBinding, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]store.JiraProjectBinding, 0)
	for _, m := range f.bindings {
		for _, b := range m {
			out = append(out, b)
		}
	}
	return out, nil
}

func (f *fakeLinkStore) ListJiraProjectBindingsForJiraProject(_ context.Context, cloudID, jiraProjectID string) ([]store.JiraProjectBinding, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]store.JiraProjectBinding, 0)
	for _, m := range f.bindings {
		for _, b := range m {
			if b.CloudID == cloudID && b.JiraProjectID == jiraProjectID {
				out = append(out, b)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ProjectID < out[j].ProjectID })
	return out, nil
}

func (f *fakeLinkStore) ListJiraProjectBindingsByCloud(_ context.Context, cloudID string) ([]store.JiraProjectBinding, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]store.JiraProjectBinding, 0)
	for _, m := range f.bindings {
		for _, b := range m {
			if b.CloudID == cloudID {
				out = append(out, b)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ProjectID < out[j].ProjectID })
	return out, nil
}

func (f *fakeLinkStore) MutateJiraProjectLink(_ context.Context, projectID string, op store.JiraProjectLinkMutation) (*store.JiraProjectLinkMutationResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	cur, ok := f.links[projectID]
	if !ok {
		return nil, store.ErrNotFound
	}
	if op.ExpectedServiceAccountID != "" && cur.ServiceAccountID != op.ExpectedServiceAccountID {
		return nil, store.ErrJiraLinkServiceAccountChanged
	}
	setMatches := func(expected []string) bool {
		curMap := f.bindings[projectID]
		expSet := make(map[string]struct{}, len(expected))
		for _, id := range expected {
			expSet[id] = struct{}{}
		}
		if len(curMap) != len(expSet) {
			return false
		}
		for id := range curMap {
			if _, ok := expSet[id]; !ok {
				return false
			}
		}
		return true
	}
	bumpChecked := func(prev *time.Time, req time.Time) time.Time {
		c := req.UTC().Truncate(time.Microsecond)
		if c.IsZero() {
			c = time.Now().UTC().Truncate(time.Microsecond)
		}
		if prev != nil && !c.After(prev.UTC().Truncate(time.Microsecond)) {
			return prev.UTC().Truncate(time.Microsecond).Add(time.Microsecond)
		}
		return c
	}
	applyProofs := func(proofASA string, checkedAt time.Time, proofs []store.JiraBindingProofResult, enforceMonotonic bool) error {
		for _, pr := range proofs {
			b, ok := f.bindings[projectID][pr.JiraProjectID]
			if !ok || b.CloudID != pr.CloudID {
				continue
			}
			rc := checkedAt.UTC().Truncate(time.Microsecond)
			if b.CheckedAt != nil && !rc.After(b.CheckedAt.UTC().Truncate(time.Microsecond)) {
				if enforceMonotonic {
					return store.ErrVersionConflict
				}
				continue
			}
			b.CheckedAt = &rc
			if pr.Succeeded {
				b.VerifiedServiceAccountID = proofASA
				b.VerifiedAt = rc
				b.LastErrorCode = ""
				if pr.JiraProjectKey != "" {
					b.JiraProjectKey = pr.JiraProjectKey
				}
			} else {
				b.LastErrorCode = pr.LastErrorCode
			}
			f.bindings[projectID][pr.JiraProjectID] = b
		}
		return nil
	}

	switch op.Kind {
	case store.JiraLinkMutationBind:
		if f.bindings[projectID] == nil {
			f.bindings[projectID] = make(map[string]store.JiraProjectBinding)
		}
		bindASA := op.Binding.VerifiedServiceAccountID
		if bindASA == "" {
			bindASA = cur.ServiceAccountID
		}
		var bOut store.JiraProjectBinding
		created := false
		updated := false
		if existing, exists := f.bindings[projectID][op.Binding.JiraProjectID]; exists {
			needsUpdate := existing.CloudID != op.Binding.CloudID ||
				existing.VerifiedServiceAccountID != bindASA ||
				existing.LastErrorCode != ""
			if needsUpdate {
				rc := op.CheckedAt.UTC().Truncate(time.Microsecond)
				if existing.CheckedAt != nil && !rc.After(existing.CheckedAt.UTC().Truncate(time.Microsecond)) {
					return nil, store.ErrVersionConflict
				}
				existing.CloudID = op.Binding.CloudID
				existing.JiraProjectKey = op.Binding.JiraProjectKey
				existing.VerifiedAt = op.Binding.VerifiedAt
				existing.VerifiedServiceAccountID = bindASA
				existing.LastErrorCode = ""
				existing.CheckedAt = &rc
				f.bindings[projectID][existing.JiraProjectID] = existing
				bOut = existing
				updated = true
			} else {
				bOut = existing
			}
		} else {
			f.nextID++
			bOut = *op.Binding
			if bOut.ID == "" {
				bOut.ID = fmt.Sprintf("bind-%d", f.nextID)
			}
			bOut.VerifiedServiceAccountID = bindASA
			rc := bumpChecked(nil, op.CheckedAt)
			bOut.CheckedAt = &rc
			f.bindings[projectID][bOut.JiraProjectID] = bOut
			created = true
		}
		if created || updated {
			cur.Updated = cur.Updated.UTC().Truncate(time.Microsecond).Add(time.Microsecond)
			f.links[projectID] = cur
		}
		cpLink := cur
		return &store.JiraProjectLinkMutationResult{Link: &cpLink, Binding: &bOut, Created: created, Updated: updated}, nil

	case store.JiraLinkMutationUnbind:
		if _, exists := f.bindings[projectID][op.JiraProjectID]; !exists {
			return nil, store.ErrNotFound
		}
		delete(f.bindings[projectID], op.JiraProjectID)
		cur.Updated = cur.Updated.UTC().Truncate(time.Microsecond).Add(time.Microsecond)
		f.links[projectID] = cur
		cpLink := cur
		return &store.JiraProjectLinkMutationResult{Link: &cpLink}, nil

	case store.JiraLinkMutationVerify:
		if op.CheckBindingSet && !setMatches(op.ExpectedBindingIDs) {
			return nil, store.ErrVersionConflict
		}
		proofASA := op.ProofServiceAccountID
		if proofASA == "" {
			proofASA = cur.ServiceAccountID
		}
		if err := applyProofs(proofASA, op.CheckedAt, op.BindingProofs, true); err != nil {
			return nil, err
		}
		cpLink := cur
		return &store.JiraProjectLinkMutationResult{Link: &cpLink}, nil

	case store.JiraLinkMutationAssign:
		if _, exists := f.asas[op.ServiceAccountID]; !exists {
			return nil, store.ErrNotFound
		}
		if !cur.Updated.UTC().Truncate(time.Microsecond).Equal(op.ExpectedUpdated.UTC().Truncate(time.Microsecond)) {
			return nil, store.ErrVersionConflict
		}
		if op.CheckBindingSet && !setMatches(op.ExpectedBindingIDs) {
			return nil, store.ErrVersionConflict
		}
		cur.ServiceAccountID = op.ServiceAccountID
		cur.AccessLevel = op.AccessLevel
		cur.Updated = cur.Updated.UTC().Truncate(time.Microsecond).Add(time.Microsecond)
		f.links[projectID] = cur
		if err := applyProofs(op.ServiceAccountID, op.CheckedAt, op.BindingProofs, false); err != nil {
			return nil, err
		}
		cpLink := cur
		return &store.JiraProjectLinkMutationResult{Link: &cpLink}, nil
	}
	return nil, store.ErrInvalidInput
}

type fakeMinter struct {
	mu      sync.Mutex
	calls   []string // "asaID:accessLevel"
	mintErr map[string]error
}

func (m *fakeMinter) MintForASA(_ context.Context, asaID, accessLevel string) (MintedToken, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls = append(m.calls, asaID+":"+accessLevel)
	if err := m.mintErr[asaID]; err != nil {
		return MintedToken{}, err
	}
	return MintedToken{AccessToken: "tok-" + asaID + "-" + accessLevel}, nil
}

type fakeProber struct {
	mu       sync.Mutex
	projects map[string]map[string]JiraProject // token -> keyOrID -> JiraProject
	errFn    func(accessToken, keyOrID string) error
	calls    []string // "token:keyOrID"
}

func (p *fakeProber) GetProject(_ context.Context, _, accessToken, keyOrID string) (JiraProject, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls = append(p.calls, accessToken+":"+keyOrID)
	if p.errFn != nil {
		if err := p.errFn(accessToken, keyOrID); err != nil {
			return JiraProject{}, err
		}
	}
	if byKey, ok := p.projects[accessToken]; ok {
		if jp, found := byKey[keyOrID]; found {
			return jp, nil
		}
	}
	return JiraProject{}, &Error{Code: ErrCodeProjectNotVisible, StatusCode: 404, Message: "not visible"}
}

func TestLinkService_AssignBindReassignVerifyUnbind(t *testing.T) {
	st := newFakeLinkStore()
	st.addProject("proj-1", "Project One", "project-one")
	st.addASA(store.JiraServiceAccount{
		ID:            "asa-rw",
		Name:          "eng-rw",
		ClientID:      "secret-client-id-never-exposed",
		AccountID:     "712020:rw",
		DisplayName:   "Eng RW",
		GrantedScopes: []string{"read:jira-work", "write:jira-work", "read:jira-user"},
		MCPKeyPresent: true,
		Status:        store.JiraServiceAccountStatus{State: store.JiraASAStateOK},
	})
	st.addASA(store.JiraServiceAccount{
		ID:                "asa-ro",
		Name:              "eng-ro",
		ClientID:          "ro-client-id",
		AccountID:         "712020:ro",
		DisplayName:       "Eng RO",
		GrantedScopes:     []string{"read:jira-work", "read:jira-user"},
		MCPReadKeyPresent: true,
		Status:            store.JiraServiceAccountStatus{State: store.JiraASAStateOK},
	})

	minter := &fakeMinter{mintErr: map[string]error{}}
	prober := &fakeProber{
		projects: map[string]map[string]JiraProject{
			"tok-asa-rw-read": {
				"ENG":   {ID: "10001", Key: "ENG", Name: "Engineering"},
				"10001": {ID: "10001", Key: "ENG", Name: "Engineering"},
				"OPS":   {ID: "10002", Key: "OPS", Name: "Operations"},
				"10002": {ID: "10002", Key: "OPS", Name: "Operations"},
			},
			"tok-asa-ro-read": {
				// asa-ro can see ENG (10001) but NOT OPS (10002).
				"ENG":   {ID: "10001", Key: "ENG", Name: "Engineering"},
				"10001": {ID: "10001", Key: "ENG", Name: "Engineering"},
			},
		},
	}

	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	tick := now
	svc := NewLinkService(LinkServiceConfig{
		Store:  st,
		Minter: minter,
		Client: prober,
		SiteConfigFunc: func(context.Context) SiteConfig {
			return SiteConfig{SiteURL: "https://acme.atlassian.net", CloudID: "cloud-1", MCPEnabled: true}
		},
		Now: func() time.Time {
			tick = tick.Add(time.Second)
			return tick
		},
	})

	ctx := context.Background()

	// 1. Bind before assign -> jira_link_not_assigned.
	_, err := svc.BindProject(ctx, BindProjectInput{ProjectID: "proj-1", JiraProjectKey: "ENG"})
	require.Error(t, err)
	assert.Equal(t, ErrCodeLinkNotAssigned, ErrorCodeOf(err))

	// 2. Assign read_write with RO ASA (lacks write:jira-work) -> access_level_not_allowed.
	_, err = svc.AssignLink(ctx, AssignLinkInput{
		ProjectID:        "proj-1",
		ServiceAccountID: "asa-ro",
		AccessLevel:      store.JiraAccessLevelReadWrite,
	})
	require.Error(t, err)
	assert.Equal(t, ErrCodeAccessLevelNotAllowed, ErrorCodeOf(err))

	// 3. Assign read_write with RW ASA succeeds.
	link, err := svc.AssignLink(ctx, AssignLinkInput{
		ProjectID:        "proj-1",
		ServiceAccountID: "asa-rw",
		AccessLevel:      store.JiraAccessLevelReadWrite,
		CreatedBy:        "admin",
	})
	require.NoError(t, err)
	assert.Equal(t, "asa-rw", link.ServiceAccountID)

	// 4. Bind ENG and OPS; verify minter used AccessLevelRead for access proof.
	res1, err := svc.BindProject(ctx, BindProjectInput{ProjectID: "proj-1", JiraProjectKey: "ENG", CreatedBy: "pm"})
	require.NoError(t, err)
	assert.True(t, res1.Created)
	assert.Equal(t, "10001", res1.Binding.JiraProjectID)
	assert.Equal(t, "asa-rw", res1.Binding.VerifiedServiceAccountID)
	assert.Contains(t, minter.calls, "asa-rw:read")

	// Duplicate bind returns existing row (created=false, updated=false).
	res1Dup, err := svc.BindProject(ctx, BindProjectInput{ProjectID: "proj-1", JiraProjectKey: "ENG"})
	require.NoError(t, err)
	assert.False(t, res1Dup.Created)
	assert.False(t, res1Dup.Updated)
	assert.Equal(t, res1.Binding.ID, res1Dup.Binding.ID)

	res2, err := svc.BindProject(ctx, BindProjectInput{ProjectID: "proj-1", JiraProjectKey: "OPS"})
	require.NoError(t, err)
	assert.True(t, res2.Created)

	// Invisible project fails with jira_project_not_visible and is not stored.
	_, err = svc.BindProject(ctx, BindProjectInput{ProjectID: "proj-1", JiraProjectKey: "SEC"})
	require.Error(t, err)
	assert.Equal(t, ErrCodeProjectNotVisible, ErrorCodeOf(err))

	// 5. Reassign with stale OCC timestamp -> ErrVersionConflict.
	curLink, err := st.GetJiraProjectLink(ctx, "proj-1")
	require.NoError(t, err)
	stale := curLink.Updated.Add(-time.Minute)
	_, err = svc.AssignLink(ctx, AssignLinkInput{
		ProjectID:        "proj-1",
		ServiceAccountID: "asa-ro",
		AccessLevel:      store.JiraAccessLevelRead,
		ExpectedUpdated:  &stale,
	})
	assert.ErrorIs(t, err, store.ErrVersionConflict)

	// 6. Reassign to asa-ro (access=read) re-proves ENG (ok) and OPS (fails).
	// Failing binding OPS is KEPT with last_error_code=jira_project_not_visible
	// and verified_service_account_id still asa-rw -> derived state reproof_required.
	updatedLink, err := svc.AssignLink(ctx, AssignLinkInput{
		ProjectID:        "proj-1",
		ServiceAccountID: "asa-ro",
		AccessLevel:      store.JiraAccessLevelRead,
		ExpectedUpdated:  &curLink.Updated,
	})
	require.NoError(t, err)
	assert.Equal(t, "asa-ro", updatedLink.ServiceAccountID)

	bindings, err := st.ListJiraProjectBindings(ctx, "proj-1")
	require.NoError(t, err)
	assert.Len(t, bindings, 2, "failing binding must be kept")

	rmAfterReassign, err := svc.BuildProjectJiraReadModel(ctx, "proj-1", ProjectReadModelOptions{})
	require.NoError(t, err)
	assert.Equal(t, DerivedLinkStateOK, rmAfterReassign.Status.State, "ENG is ok so link derives ok")
	assert.True(t, rmAfterReassign.EffectiveReady)
	assert.Equal(t, ErrCodeProjectNotVisible, rmAfterReassign.Status.Bindings["10002"])
	assert.NotContains(t, rmAfterReassign.Status.Bindings, "10001")

	// 7. VerifyProject re-proves with asa-ro; 10002 still carries last_error_code.
	vRes, err := svc.VerifyProject(ctx, "proj-1")
	require.NoError(t, err)
	bByID := map[string]store.JiraProjectBinding{}
	for _, b := range vRes.Bindings {
		bByID[b.JiraProjectID] = b
	}
	assert.Equal(t, ErrCodeProjectNotVisible, bByID["10002"].LastErrorCode)
	assert.Empty(t, bByID["10001"].LastErrorCode)

	// 8. Unbind 10002 leaves only ENG (ok).
	_, err = svc.UnbindProject(ctx, "proj-1", "10002")
	require.NoError(t, err)
	rmAfterUnbind, err := svc.BuildProjectJiraReadModel(ctx, "proj-1", ProjectReadModelOptions{})
	require.NoError(t, err)
	assert.Equal(t, DerivedLinkStateOK, rmAfterUnbind.Status.State)
	assert.Empty(t, rmAfterUnbind.Status.Bindings)

	// 9. Unassign removes link and bindings; ASA remains.
	require.NoError(t, svc.UnassignLink(ctx, "proj-1"))
	_, err = st.GetJiraProjectLink(ctx, "proj-1")
	assert.ErrorIs(t, err, store.ErrNotFound)
	_, err = st.GetJiraServiceAccount(ctx, "asa-ro")
	require.NoError(t, err)
}

func TestLinkService_ReadModelsAndSharedProjects(t *testing.T) {
	st := newFakeLinkStore()
	st.addProject("p-self", "Self Project", "self")
	st.addProject("p-vis", "Visible Peer", "vis")
	st.addProject("p-hid1", "Hidden Peer 1", "hid1")
	st.addProject("p-hid2", "Hidden Peer 2", "hid2")

	st.addASA(store.JiraServiceAccount{
		ID:                "asa-1",
		Name:              "shared-asa",
		ClientID:          "never-leak-this-client-id",
		AccountID:         "712020:shared",
		DisplayName:       "Shared Bot",
		GrantedScopes:     []string{"read:jira-work", "write:jira-work"},
		MCPKeyPresent:     true,
		MCPReadKeyPresent: false,
		Status:            store.JiraServiceAccountStatus{State: store.JiraASAStateOK},
	})

	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	for _, pid := range []string{"p-self", "p-vis", "p-hid1", "p-hid2"} {
		lvl := store.JiraAccessLevelRead
		if pid == "p-self" {
			lvl = store.JiraAccessLevelReadWrite
		}
		require.NoError(t, st.CreateJiraProjectLink(context.Background(), &store.JiraProjectLink{
			ProjectID:        pid,
			ServiceAccountID: "asa-1",
			AccessLevel:      lvl,
			Status:           store.JiraProjectLinkStatus{State: store.JiraLinkStateOK, CheckedAt: &now},
			Created:          now,
			Updated:          now,
		}))
	}

	svc := NewLinkService(LinkServiceConfig{
		Store: st,
		SiteConfigFunc: func(context.Context) SiteConfig {
			return SiteConfig{SiteURL: "https://acme.atlassian.net", CloudID: "cloud-1", MCPEnabled: true}
		},
	})

	// p-self has read_write and asa-1 has MCPKeyPresent=true -> MCPAvailable=true.
	rm, err := svc.BuildProjectJiraReadModel(context.Background(), "p-self", ProjectReadModelOptions{
		CanReadProject: func(projectID string) bool { return projectID == "p-vis" },
		CanBind:        true,
		CanAssign:      false,
	})
	require.NoError(t, err)
	assert.True(t, rm.SiteConfigured)
	assert.True(t, rm.CloudIDResolved)
	assert.True(t, rm.Linked)
	assert.True(t, rm.MCPAvailable)
	assert.True(t, rm.EffectiveReady)
	assert.True(t, rm.CanBind)
	assert.False(t, rm.CanAssign)
	assert.Equal(t, []string{"Visible Peer"}, rm.SharedWith)
	assert.Equal(t, 2, rm.SharedWithHiddenCount)
	require.NotNil(t, rm.ServiceAccount)
	assert.Equal(t, "shared-asa", rm.ServiceAccount.Name)
	assert.Equal(t, "Shared Bot", rm.ServiceAccount.DisplayName)
	assert.Equal(t, "712020:shared", rm.ServiceAccount.AccountID)

	// Security assertion: serialized JSON must NEVER contain client_id.
	raw, err := json.Marshal(rm)
	require.NoError(t, err)
	assert.NotContains(t, string(raw), "never-leak-this-client-id")
	assert.NotContains(t, string(raw), "client_id")

	// p-vis has access_level=read and asa-1 has MCPReadKeyPresent=false -> MCPAvailable=false.
	rmRead, err := svc.BuildProjectJiraReadModel(context.Background(), "p-vis", ProjectReadModelOptions{})
	require.NoError(t, err)
	assert.False(t, rmRead.MCPAvailable)
	assert.Empty(t, rmRead.SharedWith)
	assert.Equal(t, 3, rmRead.SharedWithHiddenCount)

	// Admin overview lists all 4 linked projects sorted by name.
	overview, err := svc.BuildAdminLinksOverview(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 4, overview.Total)
	assert.Equal(t, "Hidden Peer 1", overview.Links[0].ProjectName)
	assert.Equal(t, "Visible Peer", overview.Links[3].ProjectName)

	// Assigned projects helper returns all 4 sorted by name.
	assigned, err := svc.ListAssignedProjectsForASA(context.Background(), "asa-1")
	require.NoError(t, err)
	require.Len(t, assigned, 4)
	assert.Equal(t, "Hidden Peer 1", assigned[0].Name)
}

// O1: Transient/ASA-level errors during VerifyProject return as request errors
// and never flip existing bindings to binding_lost.
func TestLinkService_TransientErrorDoesNotMarkBindingLost(t *testing.T) {
	st := newFakeLinkStore()
	st.addProject("p1", "Proj 1", "p1")
	st.addASA(store.JiraServiceAccount{
		ID:            "asa-1",
		Name:          "eng",
		AccountID:     "712020:1",
		GrantedScopes: []string{"read:jira-work"},
		Status:        store.JiraServiceAccountStatus{State: store.JiraASAStateOK},
	})
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	require.NoError(t, st.CreateJiraProjectLink(context.Background(), &store.JiraProjectLink{
		ProjectID:        "p1",
		ServiceAccountID: "asa-1",
		AccessLevel:      store.JiraAccessLevelRead,
		Status:           store.JiraProjectLinkStatus{State: store.JiraLinkStateOK, CheckedAt: &now},
		Created:          now,
		Updated:          now,
	}))
	_, err := st.MutateJiraProjectLink(context.Background(), "p1", store.JiraProjectLinkMutation{
		Kind: store.JiraLinkMutationBind,
		Binding: &store.JiraProjectBinding{
			ProjectID:      "p1",
			CloudID:        "cloud-1",
			JiraProjectID:  "10001",
			JiraProjectKey: "ENG",
			VerifiedAt:     now,
		},
	})
	require.NoError(t, err)

	for _, errCode := range []string{ErrCodeUpstreamError, ErrCodeTimeout, ErrCodeNetwork, ErrCodeASAAuthFailed} {
		t.Run(errCode, func(t *testing.T) {
			prober := &fakeProber{
				errFn: func(_, _ string) error {
					return &Error{Code: errCode, StatusCode: 503, Message: "transient"}
				},
			}
			svc := NewLinkService(LinkServiceConfig{
				Store:  st,
				Minter: &fakeMinter{mintErr: map[string]error{}},
				Client: prober,
				SiteConfigFunc: func(context.Context) SiteConfig {
					return SiteConfig{SiteURL: "https://acme.atlassian.net", CloudID: "cloud-1"}
				},
				Now: func() time.Time { return now.Add(time.Minute) },
			})

			_, err := svc.VerifyProject(context.Background(), "p1")
			require.Error(t, err)
			assert.Equal(t, errCode, ErrorCodeOf(err))

			link, getErr := st.GetJiraProjectLink(context.Background(), "p1")
			require.NoError(t, getErr)
			assert.Equal(t, store.JiraLinkStateOK, link.Status.State, "transient error must not flip link to binding_lost")
			assert.Empty(t, link.Status.Bindings)
		})
	}
}

// Option B + rev3-O2: site mismatch is derived at read time (never stored),
// old-site bindings are never re-proved against the new site, and
// bind/unbind/verify cannot clear derived site_mismatch for old-cloud bindings.
func TestLinkService_DerivedSiteMismatchSkipsOldSiteProofAndImmutableByWriters(t *testing.T) {
	ctx := context.Background()
	st := newFakeLinkStore()
	st.addProject("p1", "Proj 1", "p1")
	st.addASA(store.JiraServiceAccount{
		ID:            "asa-1",
		Name:          "eng",
		AccountID:     "712020:1",
		GrantedScopes: []string{"read:jira-work"},
		Status:        store.JiraServiceAccountStatus{State: store.JiraASAStateOK},
	})
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	require.NoError(t, st.CreateJiraProjectLink(ctx, &store.JiraProjectLink{
		ProjectID:        "p1",
		ServiceAccountID: "asa-1",
		AccessLevel:      store.JiraAccessLevelRead,
		Status:           store.JiraProjectLinkStatus{State: store.JiraLinkStateOK, CheckedAt: &now},
		Created:          now,
		Updated:          now,
	}))
	// Old-site binding (cloud-old) and new-site binding (cloud-new, invisible to ASA).
	_, err := st.MutateJiraProjectLink(ctx, "p1", store.JiraProjectLinkMutation{
		Kind: store.JiraLinkMutationBind,
		Binding: &store.JiraProjectBinding{
			ProjectID: "p1", CloudID: "cloud-old", JiraProjectID: "10000", JiraProjectKey: "OLD", VerifiedAt: now,
		},
		CheckedAt: now,
	})
	require.NoError(t, err)
	_, err = st.MutateJiraProjectLink(ctx, "p1", store.JiraProjectLinkMutation{
		Kind: store.JiraLinkMutationBind,
		Binding: &store.JiraProjectBinding{
			ProjectID: "p1", CloudID: "cloud-new", JiraProjectID: "10002", JiraProjectKey: "NEW", VerifiedAt: now,
		},
		CheckedAt: now,
	})
	require.NoError(t, err)

	prober := &fakeProber{projects: map[string]map[string]JiraProject{
		"tok-asa-1-read": {
			"OLD": {ID: "10000", Key: "OLD"},
		},
	}}
	tick := now
	svc := NewLinkService(LinkServiceConfig{
		Store:  st,
		Minter: &fakeMinter{mintErr: map[string]error{}},
		Client: prober,
		SiteConfigFunc: func(context.Context) SiteConfig {
			return SiteConfig{SiteURL: "https://new.atlassian.net", CloudID: "cloud-new"}
		},
		Now: func() time.Time {
			tick = tick.Add(time.Minute)
			return tick
		},
	})

	// Verify skips 10000 (cloud-old) and probes only 10002 (cloud-new -> 404).
	res, err := svc.VerifyProject(ctx, "p1")
	require.NoError(t, err)
	bMap := map[string]store.JiraProjectBinding{}
	for _, b := range res.Bindings {
		bMap[b.JiraProjectID] = b
	}
	assert.Equal(t, ErrCodeProjectNotVisible, bMap["10002"].LastErrorCode)
	assert.Empty(t, bMap["10000"].LastErrorCode)
	assert.Equal(t, []string{"tok-asa-1-read:10002"}, prober.calls)

	// Read model flags 10000 as site_mismatch and 10002 as proof_failed;
	// neither binding is ok, so link derived state is the most severe (site_mismatch).
	rm, err := svc.BuildProjectJiraReadModel(ctx, "p1", ProjectReadModelOptions{})
	require.NoError(t, err)
	assert.Equal(t, DerivedLinkStateSiteMismatch, rm.Status.State)
	assert.False(t, rm.EffectiveReady)
	byID := map[string]ProjectBindingView{}
	for _, b := range rm.Bindings {
		byID[b.JiraProjectID] = b
	}
	assert.Equal(t, DerivedBindingStateSiteMismatch, byID["10000"].State)
	assert.True(t, byID["10000"].SiteMismatch)
	assert.Empty(t, byID["10000"].LastErrorCode)
	assert.Equal(t, DerivedBindingStateProofFailed, byID["10002"].State)
	assert.False(t, byID["10002"].SiteMismatch)
	assert.Equal(t, ErrCodeProjectNotVisible, byID["10002"].LastErrorCode)

	// Unbinding 10002 leaves only 10000 (cloud-old): read model now derives site_mismatch.
	_, err = svc.UnbindProject(ctx, "p1", "10002")
	require.NoError(t, err)
	rmAfterUnbind, err := svc.BuildProjectJiraReadModel(ctx, "p1", ProjectReadModelOptions{})
	require.NoError(t, err)
	assert.Equal(t, DerivedLinkStateSiteMismatch, rmAfterUnbind.Status.State)
	assert.False(t, rmAfterUnbind.EffectiveReady)

	// VerifyProject cannot clear derived site_mismatch for old-cloud binding 10000.
	_, err = svc.VerifyProject(ctx, "p1")
	require.NoError(t, err)
	rmAfterVerify, err := svc.BuildProjectJiraReadModel(ctx, "p1", ProjectReadModelOptions{})
	require.NoError(t, err)
	assert.Equal(t, DerivedLinkStateSiteMismatch, rmAfterVerify.Status.State)
	assert.False(t, rmAfterVerify.EffectiveReady)

	// Re-binding OLD on cloud-new updates 10000 in place -> derived state becomes ok.
	bindRes, err := svc.BindProject(ctx, BindProjectInput{ProjectID: "p1", JiraProjectKey: "OLD"})
	require.NoError(t, err)
	assert.False(t, bindRes.Created)
	assert.True(t, bindRes.Updated)
	assert.Equal(t, "cloud-new", bindRes.Binding.CloudID)
	assert.Equal(t, store.JiraLinkStateOK, bindRes.DerivedStatus.State)

	rmAfterRebind, err := svc.BuildProjectJiraReadModel(ctx, "p1", ProjectReadModelOptions{})
	require.NoError(t, err)
	assert.Equal(t, store.JiraLinkStateOK, rmAfterRebind.Status.State)
	assert.True(t, rmAfterRebind.EffectiveReady)
	require.Len(t, rmAfterRebind.Bindings, 1)
	assert.False(t, rmAfterRebind.Bindings[0].SiteMismatch)
}

// DisconnectSite enforces 409/force and persists site config without modifying links.
func TestLinkService_DisconnectSiteEnforcesForceAndWritesNoLinkState(t *testing.T) {
	ctx := context.Background()
	st := newFakeLinkStore()
	st.addProject("p1", "Proj 1", "p1")
	st.addASA(store.JiraServiceAccount{
		ID: "asa-1", Name: "eng", AccountID: "712020:1",
		Status: store.JiraServiceAccountStatus{State: store.JiraASAStateOK},
	})
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	require.NoError(t, st.CreateJiraProjectLink(ctx, &store.JiraProjectLink{
		ProjectID:        "p1",
		ServiceAccountID: "asa-1",
		AccessLevel:      store.JiraAccessLevelRead,
		Status:           store.JiraProjectLinkStatus{State: store.JiraLinkStateOK, CheckedAt: &now},
	}))
	_, err := st.MutateJiraProjectLink(ctx, "p1", store.JiraProjectLinkMutation{
		Kind: store.JiraLinkMutationBind,
		Binding: &store.JiraProjectBinding{
			ProjectID: "p1", CloudID: "cloud-1", JiraProjectID: "10001", JiraProjectKey: "ENG", VerifiedAt: now,
		},
	})
	require.NoError(t, err)

	site := SiteConfig{SiteURL: "https://acme.atlassian.net", CloudID: "cloud-1"}
	svc := NewLinkService(LinkServiceConfig{
		Store:          st,
		SiteConfigFunc: func(context.Context) SiteConfig { return site },
		Now:            func() time.Time { return now },
	})

	// Without force -> ErrSiteHasLinks, persist not called.
	persisted := false
	blocking, err := svc.DisconnectSite(ctx, false, nil, func(_ context.Context) error {
		persisted = true
		return nil
	})
	require.ErrorIs(t, err, ErrSiteHasLinks)
	require.Len(t, blocking, 1)
	assert.False(t, persisted)

	// With force -> persists disconnected site, writes no link state, read model derives site_mismatch.
	_, err = svc.DisconnectSite(ctx, true, nil, func(_ context.Context) error {
		site = SiteConfig{}
		persisted = true
		return nil
	})
	require.NoError(t, err)
	assert.True(t, persisted)

	storedLink, err := st.GetJiraProjectLink(ctx, "p1")
	require.NoError(t, err)
	assert.Equal(t, store.JiraLinkStateOK, storedLink.Status.State, "stored link state is untouched on disconnect")

	rm, err := svc.BuildProjectJiraReadModel(ctx, "p1", ProjectReadModelOptions{})
	require.NoError(t, err)
	assert.Equal(t, DerivedLinkStateSiteMismatch, rm.Status.State)
	assert.False(t, rm.EffectiveReady)
	require.Len(t, rm.Bindings, 1)
	assert.True(t, rm.Bindings[0].SiteMismatch)
}
