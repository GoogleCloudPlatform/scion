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
	"fmt"
	"github.com/google/uuid"
	"strconv"
	"strings"
	"time"

	"entgo.io/ent/dialect"
	"entgo.io/ent/dialect/sql"
	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	entschema "github.com/GoogleCloudPlatform/scion/pkg/ent/schema"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/user"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/userdeletion"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// sortOpt returns the ent ordering option for the given sort direction,
// defaulting to descending (newest first) to match the legacy SQLite store.
func sortOpt(dir string) sql.OrderTermOption {
	if dir == "asc" {
		return sql.OrderAsc()
	}
	return sql.OrderDesc()
}

// userNameSortOrder orders users by their displayed name — trimmed display_name
// when non-empty, falling back to email — case-insensitively and consistently
// across SQLite and PostgreSQL. Name sort defaults to ascending unless "desc"
// is requested.
func userNameSortOrder(dir string) user.OrderOption {
	dirSQL := "ASC"
	if dir == "desc" {
		dirSQL = "DESC"
	}
	return func(s *sql.Selector) {
		expr := fmt.Sprintf(
			"LOWER(COALESCE(NULLIF(TRIM(%s), ''), %s)) %s",
			s.C(user.FieldDisplayName),
			s.C(user.FieldEmail),
			dirSQL,
		)
		s.OrderExpr(sql.Raw(expr))
	}
}

// UserStore implements store.UserStore using Ent ORM.
type UserStore struct {
	client *ent.Client
}

// NewUserStore creates a new Ent-backed UserStore.
func NewUserStore(client *ent.Client) *UserStore {
	return &UserStore{client: client}
}

// normalizeEmail lower-cases an email so that the plain unique index on the
// email column enforces case-insensitive uniqueness. The legacy SQLite schema
// used UNIQUE COLLATE NOCASE; Postgres has no NOCASE collation, so we normalize
// at the port layer instead of relying on a functional lower(email) index that
// ent codegen + AutoMigrate cannot emit across both dialects.
func normalizeEmail(email string) string {
	return strings.ToLower(strings.TrimSpace(email))
}

// storePrefsToEnt converts a store.UserPreferences to the ent schema type.
func storePrefsToEnt(p *store.UserPreferences) *entschema.UserPreferences {
	if p == nil {
		return nil
	}
	var phrases []string
	if len(p.VoiceHotwordPhrases) > 0 {
		phrases = append([]string(nil), p.VoiceHotwordPhrases...)
	}
	var presets map[string]string
	if len(p.VoicePresets) > 0 {
		presets = make(map[string]string, len(p.VoicePresets))
		for k, v := range p.VoicePresets {
			presets[k] = v
		}
	}
	var presence *entschema.PresencePreference
	if p.Presence != nil && p.Presence.Visibility != "" {
		presence = &entschema.PresencePreference{
			Visibility: string(p.Presence.Visibility),
		}
	}
	return &entschema.UserPreferences{
		DefaultTemplate:             p.DefaultTemplate,
		Theme:                       p.Theme,
		Timezone:                    p.Timezone,
		PreselectRecommendedChoices: p.PreselectRecommendedChoices,
		VoiceMode:                   p.VoiceMode,
		VoiceHotwordPhrases:         phrases,
		VoiceTurnDetection:          p.VoiceTurnDetection,
		VoicePresets:                presets,
		Presence:                    presence,
		VoiceConfirmBeforeSending:   cloneBoolPtr(p.VoiceConfirmBeforeSending),
		VoicePrefRevision:           p.VoicePrefRevision,
	}
}

// entPrefsToStore converts an ent schema UserPreferences to the store type.
func entPrefsToStore(p *entschema.UserPreferences) *store.UserPreferences {
	if p == nil {
		return nil
	}
	var phrases []string
	if len(p.VoiceHotwordPhrases) > 0 {
		phrases = append([]string(nil), p.VoiceHotwordPhrases...)
	}
	var presets map[string]string
	if len(p.VoicePresets) > 0 {
		presets = make(map[string]string, len(p.VoicePresets))
		for k, v := range p.VoicePresets {
			presets[k] = v
		}
	}
	var presence *store.PresencePreference
	if p.Presence != nil && p.Presence.Visibility != "" {
		presence = &store.PresencePreference{
			Visibility: store.PresenceVisibility(p.Presence.Visibility),
		}
	}
	return &store.UserPreferences{
		DefaultTemplate:             p.DefaultTemplate,
		Theme:                       p.Theme,
		Timezone:                    p.Timezone,
		PreselectRecommendedChoices: p.PreselectRecommendedChoices,
		VoiceMode:                   p.VoiceMode,
		VoiceHotwordPhrases:         phrases,
		VoiceTurnDetection:          p.VoiceTurnDetection,
		VoicePresets:                presets,
		Presence:                    presence,
		VoiceConfirmBeforeSending:   cloneBoolPtr(p.VoiceConfirmBeforeSending),
		VoicePrefRevision:           p.VoicePrefRevision,
	}
}

// entUserToStore converts an Ent User entity to a store.User model.
func entUserToStore(u *ent.User) *store.User {
	su := &store.User{
		ID:                 u.ID.String(),
		Email:              u.Email,
		DisplayName:        u.DisplayName,
		AvatarURL:          u.AvatarURL,
		Role:               string(u.Role),
		Status:             string(u.Status),
		InvitedBy:          u.InvitedBy,
		InviteNote:         u.InviteNote,
		Preferences:        entPrefsToStore(u.Preferences),
		SessionGeneration:  u.SessionGeneration,
		Kind:               string(u.Kind),
		ExpiresAt:          u.ExpiresAt,
		IssuedBy:           u.IssuedBy,
		Purpose:            u.Purpose,
		IssuanceID:         u.IssuanceID,
		IssuerCredentialID: u.IssuerCredentialID,
		FederatedEmail:     u.FederatedEmail,
		HomeIssuer:         u.HomeIssuer,
		SCIMManaged:        u.ScimManaged,
		Created:            u.Created,
		Updated:            u.Updated,
	}
	su.IssuerDelegationID = u.IssuerDelegationID
	if u.ScimExternalID != nil {
		su.SCIMExternalID = *u.ScimExternalID
	}
	if u.LastLogin != nil {
		su.LastLogin = *u.LastLogin
	}
	if u.LastSeen != nil {
		su.LastSeen = *u.LastSeen
	}
	return su
}

// CreateUser creates a new user record. It refuses every test identity
// kind and any email in a reserved test identity domain: only
// CreateTestFixtureUser and CreateTestAdminUser write those. It refuses
// the federated kind, its fields, the pending status and any address of
// the federated synthetic shape with store.ErrFederatedAccountRefused:
// only CreateFederatedUser writes those.
func (s *UserStore) CreateUser(ctx context.Context, u *store.User) error {
	if u.Kind == store.UserKindFederated || u.FederatedEmail != nil || u.HomeIssuer != nil ||
		u.Status == store.UserStatusPending || store.IsFederatedSyntheticEmail(u.Email) {
		return store.ErrFederatedAccountRefused
	}
	if (u.Kind != "" && u.Kind != store.UserKindHuman) || u.ExpiresAt != nil || u.IssuedBy != nil || u.Purpose != nil ||
		u.IssuanceID != nil || u.IssuerCredentialID != nil || u.IssuerDelegationID != nil || store.IsReservedTestIdentityEmail(u.Email) {
		return store.ErrTestFixtureKindRefused
	}
	return s.createUser(ctx, u, nil)
}

// CreateTestFixtureUser creates a hub-issued test fixture user. See
// store.UserStore.CreateTestFixtureUser for the required fields.
func (s *UserStore) CreateTestFixtureUser(ctx context.Context, u *store.User) error {
	if u.Kind != store.UserKindTestFixture {
		return fmt.Errorf("%w: kind must be %s", store.ErrInvalidInput, store.UserKindTestFixture)
	}
	if u.ExpiresAt == nil || u.ExpiresAt.IsZero() {
		return fmt.Errorf("%w: a test fixture user requires an expiry", store.ErrInvalidInput)
	}
	if u.IssuedBy == nil || strings.TrimSpace(*u.IssuedBy) == "" {
		return fmt.Errorf("%w: a test fixture user requires an issuer", store.ErrInvalidInput)
	}
	if store.TestIdentityEmailKind(u.Email) != store.UserKindTestFixture {
		return fmt.Errorf("%w: a test fixture user requires an email in %s", store.ErrInvalidInput, store.TestFixtureEmailDomain)
	}
	if u.IssuanceID != nil || u.IssuerCredentialID != nil {
		return fmt.Errorf("%w: issuance and issuer credential IDs are for admin-kind test identities", store.ErrInvalidInput)
	}
	if u.Role != store.UserRoleMember && u.Role != store.UserRoleViewer {
		return fmt.Errorf("%w: a test fixture user must have the member or viewer role", store.ErrInvalidInput)
	}
	if u.IssuerDelegationID != nil && strings.TrimSpace(*u.IssuerDelegationID) == "" {
		return fmt.Errorf("%w: an issuer delegation ID must not be empty", store.ErrInvalidInput)
	}
	return s.createUser(ctx, u, func(create *ent.UserCreate) {
		create.SetKind(user.KindTestFixture).
			SetExpiresAt(*u.ExpiresAt).
			SetIssuedBy(*u.IssuedBy)
		if u.Purpose != nil {
			create.SetPurpose(*u.Purpose)
		}
		if u.IssuerDelegationID != nil {
			create.SetIssuerDelegationID(*u.IssuerDelegationID)
		}
	})
}

// CountLiveTestFixtureUsers counts test fixture users that expire after
// now, for one issuer when issuedBy is non-empty.
func (s *UserStore) CountLiveTestFixtureUsers(ctx context.Context, issuedBy string, now time.Time) (int, error) {
	q := s.client.User.Query().Where(user.KindEQ(user.KindTestFixture), user.ExpiresAtGT(now))
	if issuedBy != "" {
		q = q.Where(user.IssuedByEQ(issuedBy))
	}
	n, err := q.Count(ctx)
	if err != nil {
		return 0, mapError(err)
	}
	return n, nil
}

// validateTestAdminUser checks the fields CreateTestAdminUser requires.
func validateTestAdminUser(u *store.User) error {
	if !store.IsTestAdminKind(u.Kind) {
		return fmt.Errorf("%w: kind must be %s or %s", store.ErrInvalidInput, store.UserKindTestHubAdmin, store.UserKindTestSuperAdmin)
	}
	if u.ExpiresAt == nil || u.ExpiresAt.IsZero() {
		return fmt.Errorf("%w: an admin-kind test identity requires an expiry", store.ErrInvalidInput)
	}
	if u.IssuedBy == nil || strings.TrimSpace(*u.IssuedBy) == "" {
		return fmt.Errorf("%w: an admin-kind test identity requires an issuer", store.ErrInvalidInput)
	}
	if u.IssuanceID == nil || strings.TrimSpace(*u.IssuanceID) == "" {
		return fmt.Errorf("%w: an admin-kind test identity requires an issuance ID", store.ErrInvalidInput)
	}
	if u.IssuerCredentialID != nil && strings.TrimSpace(*u.IssuerCredentialID) == "" {
		return fmt.Errorf("%w: an empty issuer credential ID must be omitted", store.ErrInvalidInput)
	}
	if u.IssuerDelegationID != nil && strings.TrimSpace(*u.IssuerDelegationID) == "" {
		return fmt.Errorf("%w: an issuer delegation ID must not be empty", store.ErrInvalidInput)
	}
	if store.TestIdentityEmailKind(u.Email) != u.Kind {
		return fmt.Errorf("%w: a %s user requires an email in %s", store.ErrInvalidInput, u.Kind, store.TestAdminEmailDomain(u.Kind))
	}
	if u.Role != store.TestAdminRole(u.Kind) {
		return fmt.Errorf("%w: a %s user must have the %s role", store.ErrInvalidInput, u.Kind, store.TestAdminRole(u.Kind))
	}
	return nil
}

// createTestAdminRow writes the user row of CreateTestAdminUser. The
// caller validated u (validateTestAdminUser) and runs it inside the
// transaction that also creates the identity's binding.
func (s *UserStore) createTestAdminRow(ctx context.Context, u *store.User) error {
	return s.createUser(ctx, u, func(create *ent.UserCreate) {
		create.SetKind(user.Kind(u.Kind)).
			SetExpiresAt(testAdminExpiry(*u.ExpiresAt)).
			SetIssuedBy(*u.IssuedBy).
			SetIssuanceID(*u.IssuanceID)
		if u.Purpose != nil {
			create.SetPurpose(*u.Purpose)
		}
		if u.IssuerCredentialID != nil {
			create.SetIssuerCredentialID(*u.IssuerCredentialID)
		}
		if u.IssuerDelegationID != nil {
			create.SetIssuerDelegationID(*u.IssuerDelegationID)
		}
	})
}

// testAdminKinds are the ent values of the admin test identity kinds.
var testAdminKinds = []user.Kind{user.KindTestHubAdmin, user.KindTestSuperAdmin}

// CountLiveTestAdminUsers counts admin-kind test identities that expire
// after now: of one kind when kind is non-empty, of one issuer when
// issuedBy is non-empty.
func (s *UserStore) CountLiveTestAdminUsers(ctx context.Context, kind, issuedBy string, now time.Time) (int, error) {
	q := s.client.User.Query().Where(user.ExpiresAtGT(now))
	switch {
	case kind == "":
		q = q.Where(user.KindIn(testAdminKinds...))
	case store.IsTestAdminKind(kind):
		q = q.Where(user.KindEQ(user.Kind(kind)))
	default:
		return 0, fmt.Errorf("%w: %q is not an admin test identity kind", store.ErrInvalidInput, kind)
	}
	if issuedBy != "" {
		q = q.Where(user.IssuedByEQ(issuedBy))
	}
	n, err := q.Count(ctx)
	if err != nil {
		return 0, mapError(err)
	}
	return n, nil
}

// ListTestAdminUsers returns every admin-kind test identity, oldest first.
func (s *UserStore) ListTestAdminUsers(ctx context.Context) ([]store.User, error) {
	rows, err := s.client.User.Query().
		Where(user.KindIn(testAdminKinds...)).
		Order(user.ByCreated(sql.OrderAsc()), user.ByID()).
		All(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	out := make([]store.User, 0, len(rows))
	for _, r := range rows {
		out = append(out, *entUserToStore(r))
	}
	return out, nil
}

// ListTestFixtureUsers returns test fixture users, newest first: for one
// issuer when issuedBy is non-empty, only live ones when liveAt is non-zero,
// and at most limit when limit is positive.
func (s *UserStore) ListTestFixtureUsers(ctx context.Context, issuedBy string, liveAt time.Time, limit int) ([]store.User, error) {
	q := s.client.User.Query().Where(user.KindEQ(user.KindTestFixture))
	if issuedBy != "" {
		q = q.Where(user.IssuedByEQ(issuedBy))
	}
	if !liveAt.IsZero() {
		q = q.Where(user.ExpiresAtGT(liveAt))
	}
	q = q.Order(user.ByCreated(sql.OrderDesc()), user.ByID())
	if limit > 0 {
		q = q.Limit(limit)
	}
	rows, err := q.All(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	out := make([]store.User, 0, len(rows))
	for _, r := range rows {
		out = append(out, *entUserToStore(r))
	}
	return out, nil
}

// LockTestFixtureIssuance takes the transaction-scoped issuance advisory
// lock on PostgreSQL. SQLite serializes writers, so it is a no-op there.
func (s *UserStore) LockTestFixtureIssuance(ctx context.Context) error {
	if s.client.Driver().Dialect() != dialect.Postgres {
		return nil
	}
	var res sql.Result
	if err := s.client.Driver().Exec(ctx, "SELECT pg_advisory_xact_lock($1)", []any{int64(store.LockTestIdentityIssuance)}, &res); err != nil {
		return fmt.Errorf("lock test identity issuance: %w", err)
	}
	return nil
}

// createUser is the shared create core of CreateUser and
// CreateTestFixtureUser. extra, when non-nil, sets the test-fixture
// fields; CreateUser never passes it.
func (s *UserStore) createUser(ctx context.Context, u *store.User, extra func(*ent.UserCreate)) error {
	uid, err := parseUUID(u.ID)
	if err != nil {
		return err
	}
	// Every create path reaches here with its kind set (a human row may
	// leave it empty).
	u.SCIMExternalID = strings.TrimSpace(u.SCIMExternalID)
	if err := checkSCIMHumanOnly(u.Kind == "" || u.Kind == store.UserKindHuman, u); err != nil {
		return err
	}

	if u.Created.IsZero() {
		u.Created = time.Now()
	}
	u.Email = normalizeEmail(u.Email)

	// deleting is written only by MarkUserDeleting, merged only by
	// MarkUserMerged, and the ID of a user with a deletion tombstone is
	// never reused (ptone/scion#2143, ptone/scion#12661).
	if u.Status == store.UserStatusDeleting {
		return store.ErrUserDeleting
	}
	if u.Status == store.UserStatusMerged {
		return store.ErrUserMerged
	}
	tombstoned, err := s.client.UserDeletion.Query().Where(userdeletion.UserIDEQ(uid)).Exist(ctx)
	if err != nil {
		return mapError(err)
	}
	if tombstoned {
		return store.ErrAlreadyExists
	}

	create := s.client.User.Create().
		SetID(uid).
		SetEmail(u.Email).
		SetDisplayName(u.DisplayName).
		SetCreated(u.Created)

	if u.AvatarURL != "" {
		create.SetAvatarURL(u.AvatarURL)
	}
	// Role and Status fall back to the schema defaults (member/active) when the
	// caller leaves them empty, matching how the enum validation expects a
	// non-empty value.
	if u.Role != "" {
		create.SetRole(user.Role(u.Role))
	}
	if u.Status != "" {
		create.SetStatus(user.Status(u.Status))
	}
	if u.InvitedBy != nil {
		create.SetInvitedBy(*u.InvitedBy)
	}
	if u.InviteNote != nil {
		create.SetInviteNote(*u.InviteNote)
	}
	if u.Preferences != nil {
		create.SetPreferences(storePrefsToEnt(u.Preferences))
	}
	if !u.LastLogin.IsZero() {
		create.SetLastLogin(u.LastLogin)
	}
	if !u.LastSeen.IsZero() {
		create.SetLastSeen(u.LastSeen)
	}
	// SCIM external ID: store SQL NULL whenever empty so non-SCIM users
	// coexist freely under the UNIQUE index on both SQLite and Postgres.
	if u.SCIMExternalID != "" {
		create.SetScimExternalID(u.SCIMExternalID)
	}
	create.SetScimManaged(u.SCIMManaged)
	// updated is the time of the latest write; a caller's value is ignored.
	create.SetUpdated(time.Now().UTC())
	if extra != nil {
		extra(create)
	}

	created, err := create.Save(ctx)
	if err != nil {
		return mapError(err)
	}

	u.Created = created.Created
	u.Updated = created.Updated
	return nil
}

// checkSCIMHumanOnly refuses a SCIM externalId or the SCIM-managed flag on a
// row that is not a human user: SCIM provisions human accounts only, never a
// federated account or a hub-issued test identity.
func checkSCIMHumanOnly(human bool, u *store.User) error {
	if !human && (u.SCIMExternalID != "" || u.SCIMManaged) {
		return fmt.Errorf("%w: SCIM provisioning fields are for human users only", store.ErrInvalidInput)
	}
	return nil
}

// GetUser retrieves a user by ID.
func (s *UserStore) GetUser(ctx context.Context, id string) (*store.User, error) {
	uid, err := parseGetID(id)
	if err != nil {
		return nil, err
	}

	u, err := s.client.User.Get(ctx, uid)
	if err != nil {
		return nil, mapError(err)
	}
	return entUserToStore(u), nil
}

// GetUserByEmail retrieves a user by email using a case-insensitive match,
// preserving the COLLATE NOCASE semantics of the legacy SQLite schema. It
// never returns a federated account, even for its synthetic address.
func (s *UserStore) GetUserByEmail(ctx context.Context, email string) (*store.User, error) {
	u, err := s.client.User.Query().
		Where(user.EmailEqualFold(normalizeEmail(email)), notFederated()).
		Only(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	return entUserToStore(u), nil
}

// GetUserBySCIMExternalID retrieves a human user by their SCIM externalId.
// Federated accounts and hub-issued test identities are strictly excluded.
func (s *UserStore) GetUserBySCIMExternalID(ctx context.Context, externalID string) (*store.User, error) {
	extID := strings.TrimSpace(externalID)
	if extID == "" {
		return nil, store.ErrNotFound
	}
	u, err := s.client.User.Query().
		Where(
			user.ScimExternalIDEQ(extID),
			user.KindEQ(user.KindHuman),
		).
		Only(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	return entUserToStore(u), nil
}

// UpdateUser updates an existing user. The write runs in a transaction (or the
// caller's) that holds the user row, so the voice confirmation preference and
// its revision can be pinned against a concurrent or stale writer.
func (s *UserStore) UpdateUser(ctx context.Context, u *store.User) error {
	return withEntTx(ctx, s.client, func(c *ent.Client) error {
		return (&UserStore{client: c}).updateUser(ctx, u)
	})
}

// pinVoiceConfirmPrefs returns the preferences to store for a generic user
// write. The confirmation preference and its monotonic revision are only
// changed by a writer that holds the row and advances the revision (the
// preferences handler); any other write, including one built from a stale
// snapshot or a wholesale rewrite, keeps the stored values, so a revision can
// never be reused and a preference can never be reverted.
func pinVoiceConfirmPrefs(stored *entschema.UserPreferences, in *store.UserPreferences) *store.UserPreferences {
	var storedRev int64
	var storedVal *bool
	if stored != nil {
		storedRev, storedVal = stored.VoicePrefRevision, cloneBoolPtr(stored.VoiceConfirmBeforeSending)
	}
	if in != nil && in.VoicePrefRevision > storedRev {
		return in
	}
	if in == nil && storedRev == 0 && storedVal == nil {
		return nil
	}
	out := store.UserPreferences{}
	if in != nil {
		out = *in
	}
	out.VoiceConfirmBeforeSending = storedVal
	out.VoicePrefRevision = storedRev
	return &out
}

// lockedStoredPrefs reads the user's stored preferences, taking the row lock
// on PostgreSQL (SQLite serializes writers already).
func lockedStoredPrefs(ctx context.Context, client *ent.Client, uid uuid.UUID) (*entschema.UserPreferences, error) {
	q := client.User.Query().Where(user.IDEQ(uid))
	if client.Driver().Dialect() == dialect.Postgres {
		q = q.ForUpdate()
	}
	row, err := q.Select(user.FieldPreferences).Only(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	return row.Preferences, nil
}

func (s *UserStore) updateUser(ctx context.Context, u *store.User) error {
	uid, err := parseUUID(u.ID)
	if err != nil {
		return err
	}
	storedPrefs, err := lockedStoredPrefs(ctx, s.client, uid)
	if err != nil {
		return err
	}
	prefsToWrite := pinVoiceConfirmPrefs(storedPrefs, u.Preferences)

	u.Email = normalizeEmail(u.Email)

	// kind is Immutable, so no update can change it. The email must also
	// stay in the reserved domain of the row's kind: a human row cannot
	// move into any test identity domain, and a test identity row cannot
	// leave its own. A federated row keeps its synthetic email and the
	// viewer role, and is never invited; no other row takes a federated
	// synthetic address or the pending status.
	current, err := s.client.User.Query().Where(user.IDEQ(uid)).Select(user.FieldKind, user.FieldEmail, user.FieldStatus).Only(ctx)
	if err != nil {
		return mapError(err)
	}
	// A user being deleted keeps its status until the deletion completes
	// and removes the row (ptone/scion#2143): UpdateUser never writes
	// deleting (MarkUserDeleting does) and never changes a deleting row.
	// The update below repeats the status test in its WHERE clause, so a
	// caller that read the row before MarkUserDeleting committed cannot
	// write another status over it. That window lies between two
	// statements of this call, so no conformance case reaches it; the
	// conformance suite covers the refusal of a row already deleting.
	if current.Status == user.StatusDeleting || u.Status == store.UserStatusDeleting {
		return store.ErrUserDeleting
	}
	if current.Status == user.StatusMerged || u.Status == store.UserStatusMerged {
		return store.ErrUserMerged
	}
	if current.Kind == user.KindFederated {
		if u.Email != current.Email || u.Status == store.UserStatusInvited ||
			(u.Role != "" && u.Role != store.UserRoleViewer) ||
			u.InvitedBy != nil || u.InviteNote != nil {
			return store.ErrFederatedAccountRefused
		}
	} else {
		if store.IsFederatedSyntheticEmail(u.Email) || u.Status == store.UserStatusPending {
			return store.ErrFederatedAccountRefused
		}
		wantKind := string(current.Kind)
		if current.Kind == user.KindHuman {
			wantKind = ""
		}
		if store.TestIdentityEmailKind(u.Email) != wantKind {
			return store.ErrTestFixtureKindRefused
		}
	}
	u.SCIMExternalID = strings.TrimSpace(u.SCIMExternalID)
	if err := checkSCIMHumanOnly(current.Kind == user.KindHuman, u); err != nil {
		return err
	}

	update := s.client.User.UpdateOneID(uid).
		Where(user.StatusNEQ(user.StatusDeleting), user.StatusNEQ(user.StatusMerged)).
		SetEmail(u.Email).
		SetDisplayName(u.DisplayName)

	if u.AvatarURL != "" {
		update.SetAvatarURL(u.AvatarURL)
	} else {
		update.ClearAvatarURL()
	}
	if u.Role != "" {
		update.SetRole(user.Role(u.Role))
	}
	if u.Status != "" {
		update.SetStatus(user.Status(u.Status))
	}
	if u.InvitedBy != nil {
		update.SetInvitedBy(*u.InvitedBy)
	} else {
		update.ClearInvitedBy()
	}
	if u.InviteNote != nil {
		update.SetInviteNote(*u.InviteNote)
	} else {
		update.ClearInviteNote()
	}
	if prefsToWrite != nil {
		update.SetPreferences(storePrefsToEnt(prefsToWrite))
	} else {
		update.ClearPreferences()
	}
	if !u.LastLogin.IsZero() {
		update.SetLastLogin(u.LastLogin)
	} else {
		update.ClearLastLogin()
	}
	if !u.LastSeen.IsZero() {
		update.SetLastSeen(u.LastSeen)
	} else {
		update.ClearLastSeen()
	}
	if u.SCIMExternalID != "" {
		update.SetScimExternalID(u.SCIMExternalID)
	} else {
		update.ClearScimExternalID()
	}
	update.SetScimManaged(u.SCIMManaged)
	// updated is the time of this write; a caller's value (often the one it
	// read back) is ignored, so a read-modify-write never freezes it.
	now := time.Now().UTC()
	update.SetUpdated(now)

	if err := update.Exec(ctx); err != nil {
		if ent.IsNotFound(err) {
			// The row read above does not match any more: it was
			// deleted, marked deleting, or marked merged in between.
			row, qerr := s.client.User.Get(ctx, uid)
			if qerr != nil {
				if ent.IsNotFound(qerr) {
					return store.ErrNotFound
				}
				return mapError(qerr)
			}
			if row.Status == user.StatusMerged {
				return store.ErrUserMerged
			}
			return store.ErrUserDeleting
		}
		return mapError(err)
	}
	u.Updated = &now
	return nil
}

// MarkUserDeleting sets the user's status to deleting (ptone/scion#2143).
// It is the only write of that status. Refuses to mutate a merged tombstone.
func (s *UserStore) MarkUserDeleting(ctx context.Context, id string) error {
	uid, err := parseUUID(id)
	if err != nil {
		return err
	}
	n, err := s.client.User.Update().
		Where(user.IDEQ(uid), user.StatusNEQ(user.StatusMerged)).
		SetStatus(user.StatusDeleting).
		Save(ctx)
	if err != nil {
		return mapError(err)
	}
	if n == 0 {
		row, qerr := s.client.User.Get(ctx, uid)
		if qerr != nil {
			return mapError(qerr)
		}
		if row.Status == user.StatusMerged {
			return store.ErrUserMerged
		}
		return store.ErrNotFound
	}
	return nil
}

// MarkUserMerged atomically CAS-transitions the user to a merged tombstone
// (ptone/scion#12661): sets status = 'merged', email =
// "merged+<id>@merged.invalid", and increments session_generation in a single
// statement guarded on status NOT IN ('merged', 'deleting'), and hard-deletes
// any presence leases/state for the source-merged user.
func (s *UserStore) MarkUserMerged(ctx context.Context, id string) error {
	uid, err := parseUUID(id)
	if err != nil {
		return err
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	tombstoneEmail := fmt.Sprintf("merged+%s@merged.invalid", uid.String())
	n, err := s.client.User.Update().
		Where(
			user.IDEQ(uid),
			user.StatusNEQ(user.StatusMerged),
			user.StatusNEQ(user.StatusDeleting),
		).
		SetStatus(user.StatusMerged).
		SetEmail(tombstoneEmail).
		AddSessionGeneration(1).
		SetUpdated(now).
		Save(ctx)
	if err != nil {
		return mapError(err)
	}
	if n == 0 {
		row, qerr := s.client.User.Get(ctx, uid)
		if qerr != nil {
			return mapError(qerr)
		}
		if row.Status == user.StatusMerged {
			return store.ErrUserMerged
		}
		if row.Status == user.StatusDeleting {
			return store.ErrUserDeleting
		}
		return store.ErrNotFound
	}
	if err := deleteUserPresenceDataTx(ctx, s.client, uid); err != nil {
		return err
	}
	return nil
}

// UpdateUserLastLogin sets only the last_login timestamp for a user.
func (s *UserStore) UpdateUserLastLogin(ctx context.Context, id string, t time.Time) error {
	uid, err := parseUUID(id)
	if err != nil {
		return err
	}
	if err := s.client.User.UpdateOneID(uid).SetLastLogin(t).Exec(ctx); err != nil {
		return mapError(err)
	}
	return nil
}

// UpdateUserLastSeen sets only the last_seen timestamp for a user.
func (s *UserStore) UpdateUserLastSeen(ctx context.Context, id string, t time.Time) error {
	uid, err := parseUUID(id)
	if err != nil {
		return err
	}
	if err := s.client.User.UpdateOneID(uid).SetLastSeen(t).Exec(ctx); err != nil {
		return mapError(err)
	}
	return nil
}

// LockUserRow locks the user row until the surrounding transaction ends.
// On PostgreSQL it runs
//
//	SELECT id FROM users WHERE id = $1 FOR UPDATE      (exclusive)
//	SELECT id FROM users WHERE id = $1 FOR KEY SHARE   (shared)
//
// so a user delete and an agent create or restore for that user serialize
// under READ COMMITTED (ptone/scion#2769). The shared mode is FOR KEY SHARE,
// not FOR SHARE: it conflicts only with FOR UPDATE (which the delete takes,
// and which DELETE takes too), so plain UPDATEs of the user row, which take
// FOR NO KEY UPDATE (last seen, profile edits, session revoke), do not wait
// for an open create or restore transaction. On SQLite all writes are already
// database-serialized, so it issues a plain read (the same dialect check as
// ProjectStore.LockProjectForMembership).
func (s *UserStore) LockUserRow(ctx context.Context, id string, exclusive bool) error {
	uid, err := parseGetID(id)
	if err != nil {
		return err
	}

	q := s.client.User.Query().Where(user.IDEQ(uid))
	if s.client.Driver().Dialect() == dialect.Postgres {
		if exclusive {
			q = q.ForUpdate()
		} else {
			q = q.ForShare(lockKeyShare)
		}
	}

	exists, err := q.Exist(ctx)
	if err != nil {
		return fmt.Errorf("lock user row: %w", mapError(err))
	}
	if !exists {
		return store.ErrNotFound
	}
	return nil
}

// lockKeyShare turns ForShare into SELECT ... FOR KEY SHARE (the generated
// UserQuery has no lock-strength option of its own).
func lockKeyShare(o *sql.LockOptions) {
	o.Strength = sql.LockKeyShare
}

// DeleteUser removes a user by ID. Refuses to delete a merged tombstone.
func (s *UserStore) DeleteUser(ctx context.Context, id string) error {
	uid, err := parseUUID(id)
	if err != nil {
		return err
	}
	current, err := s.client.User.Get(ctx, uid)
	if err != nil {
		return mapError(err)
	}
	if current.Status == user.StatusMerged {
		return store.ErrUserMerged
	}
	// The user's decision answers keep their name and email snapshots but
	// lose the user id (design choices v4, O2).
	if err := clearDecisionAnswerUser(ctx, s.client, uid.String()); err != nil {
		return err
	}
	n, err := s.client.User.Delete().
		Where(user.IDEQ(uid), user.StatusNEQ(user.StatusMerged)).
		Exec(ctx)
	if err != nil {
		return mapError(err)
	}
	if n == 0 {
		row, qerr := s.client.User.Get(ctx, uid)
		if qerr != nil {
			return mapError(qerr)
		}
		if row.Status == user.StatusMerged {
			return store.ErrUserMerged
		}
		return store.ErrNotFound
	}
	// Hard-delete ephemeral presence leases and materialized state (ptone/scion#12774).
	if err := deleteUserPresenceDataTx(ctx, s.client, uid); err != nil {
		return err
	}
	return nil
}

// ListUsers returns users matching the filter criteria. Pagination is
// offset-based to match the legacy SQLite store: the cursor is the integer
// offset of the next page. Federated accounts are never listed: they are
// not hub users, and the startup and reconciliation loops that walk this
// list (hub role grants, admin reconciliation) must never see them.
func (s *UserStore) ListUsers(ctx context.Context, filter store.UserFilter, opts store.ListOptions) (*store.ListResult[store.User], error) {
	query := s.client.User.Query().Where(notFederated())

	if filter.Role != "" {
		query.Where(user.RoleEQ(user.Role(filter.Role)))
	}
	if filter.Status != "" {
		query.Where(user.StatusEQ(user.Status(filter.Status)))
	}
	if filter.ExcludeStatus != "" {
		query.Where(user.StatusNEQ(user.Status(filter.ExcludeStatus)))
	}
	if filter.Search != "" {
		query.Where(user.Or(
			user.EmailContainsFold(filter.Search),
			user.DisplayNameContainsFold(filter.Search),
		))
	}

	var totalCount int
	if !opts.SkipTotalCount {
		var err error
		totalCount, err = query.Clone().Count(ctx)
		if err != nil {
			return nil, err
		}
	}

	limit := opts.Limit
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}

	offset := 0
	if opts.Cursor != "" {
		if parsed, err := strconv.Atoi(opts.Cursor); err == nil && parsed > 0 {
			offset = parsed
		}
	}

	// Map the sort field to an ordering, whitelisting the supported columns.
	var order user.OrderOption
	switch opts.SortBy {
	case "name":
		// Sort by displayed name (display_name falling back to email),
		// case-insensitively, defaulting to ascending.
		order = userNameSortOrder(opts.SortDir)
	case "lastSeen":
		// Never-seen users (last_seen IS NULL) sort last in both directions.
		// Postgres would otherwise put NULLs first under DESC (SQLite puts
		// them last), so "most recently seen first" could list only users
		// who have never signed in.
		order = user.ByLastSeen(sortOpt(opts.SortDir), sql.OrderNullsLast())
	default: // "created" and unspecified
		order = user.ByCreated(sortOpt(opts.SortDir))
	}

	users, err := query.
		Order(order, user.ByID(sql.OrderAsc())).
		Limit(limit + 1).
		Offset(offset).
		All(ctx)
	if err != nil {
		return nil, err
	}

	items := make([]store.User, 0, len(users))
	for _, u := range users {
		items = append(items, *entUserToStore(u))
	}

	result := &store.ListResult[store.User]{
		Items:      items,
		TotalCount: totalCount,
	}
	if len(items) > limit {
		result.Items = items[:limit]
		result.NextCursor = strconv.Itoa(offset + limit)
	}
	return result, nil
}

// IsUserInvitedOrActive returns true if a User record exists with the given
// email and status in ("invited", "active"). Used by the invite_only
// authorization gate as a replacement for IsEmailAllowListed. A federated
// account never matches.
func (s *UserStore) IsUserInvitedOrActive(ctx context.Context, email string) (bool, error) {
	return s.client.User.Query().
		Where(
			user.EmailEqualFold(normalizeEmail(email)),
			user.StatusIn(user.StatusInvited, user.StatusActive),
			notFederated(),
		).
		Exist(ctx)
}

// IncrementSessionGeneration atomically increments the user's
// session_generation counter, invalidating all existing sessions.
func (s *UserStore) IncrementSessionGeneration(ctx context.Context, userID string) error {
	uid, err := parseUUID(userID)
	if err != nil {
		return err
	}
	return s.client.User.UpdateOneID(uid).
		AddSessionGeneration(1).
		Exec(ctx)
}

func cloneBoolPtr(b *bool) *bool {
	if b == nil {
		return nil
	}
	v := *b
	return &v
}
