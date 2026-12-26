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

package hubclient

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
)

// Conflict resolution policies for colliding user-scoped resource keys during
// a duplicate-user merge.
const (
	UserMergeConflictKeepTarget   = "keep_target"
	UserMergeConflictRenameSource = "rename_source"
)

// LinkedIdentity is the Hub API representation of a linked external identity
// returned by GET /api/v1/users/me/identities,
// GET /api/v1/admin/users/{userId}/identities, and
// PUT /api/v1/users/me/identities/{id}/primary.
type LinkedIdentity struct {
	ID               string     `json:"id"`
	Provider         string     `json:"provider"`
	Email            string     `json:"email"`
	EmailVerified    bool       `json:"emailVerified"`
	HostedDomain     string     `json:"hostedDomain,omitempty"`
	DisplayName      string     `json:"displayName,omitempty"`
	AvatarURL        string     `json:"avatarUrl,omitempty"`
	IsPrimary        bool       `json:"isPrimary"`
	IsCurrentSession bool       `json:"isCurrentSession,omitempty"`
	CreatedAt        time.Time  `json:"createdAt"`
	LastLoginAt      *time.Time `json:"lastLoginAt,omitempty"`
}

// ListIdentitiesResponse is the JSON body for listing linked external
// identities.
type ListIdentitiesResponse struct {
	Identities []LinkedIdentity `json:"identities"`
}

// LinkIdentityStartRequest is the optional JSON body for
// POST /api/v1/users/me/identities/link/start.
type LinkIdentityStartRequest struct {
	RedirectAfter string `json:"redirectAfter,omitempty"`
}

// LinkIdentityStartResponse is the JSON body for
// POST /api/v1/users/me/identities/link/start.
type LinkIdentityStartResponse struct {
	AuthorizeURL string `json:"authorizeUrl"`
}

// UnlinkIdentityRequest is the optional JSON body for
// DELETE /api/v1/users/me/identities/{id} and
// DELETE /api/v1/admin/users/{userId}/identities/{id}.
type UnlinkIdentityRequest struct {
	NewPrimaryIdentityID string `json:"newPrimaryIdentityId,omitempty"`
}

// UnlinkIdentityResponse is the JSON body returned after unlinking an identity.
type UnlinkIdentityResponse struct {
	UnlinkedIdentityID        string `json:"unlinkedIdentityId"`
	NewPrimaryIdentityID      string `json:"newPrimaryIdentityId,omitempty"`
	RoleDemoted               bool   `json:"roleDemoted,omitempty"`
	CurrentSessionInvalidated bool   `json:"currentSessionInvalidated,omitempty"`
}

// UserMergeSummary is the safe summary of a source or target user in merge
// preview responses.
type UserMergeSummary struct {
	ID          string `json:"id"`
	Email       string `json:"email"`
	DisplayName string `json:"displayName,omitempty"`
	Role        string `json:"role"`
	Status      string `json:"status"`
}

// UserMergeCategoryCounts holds per-category source entity counts surfaced in
// a dry-run merge preview.
type UserMergeCategoryCounts struct {
	Identities              int `json:"identities"`
	CredentialsRevoked      int `json:"credentialsRevoked"`
	GroupMemberships        int `json:"groupMemberships"`
	OwnedGroups             int `json:"ownedGroups"`
	RoleBindings            int `json:"roleBindings"`
	PolicyBindings          int `json:"policyBindings"`
	AccessConstraints       int `json:"accessConstraints"`
	EntitlementBindings     int `json:"entitlementBindings"`
	UsageReservations       int `json:"usageReservations"`
	VisitorExclusions       int `json:"visitorExclusions"`
	Agents                  int `json:"agents"`
	Projects                int `json:"projects"`
	DelegationEdges         int `json:"delegationEdges"`
	DelegationGrantsRevoked int `json:"delegationGrantsRevoked"`
	AgentHolds              int `json:"agentHolds"`
	Automations             int `json:"automations"`
	Secrets                 int `json:"secrets"`
	EnvVars                 int `json:"envVars"`
	Templates               int `json:"templates"`
	Skills                  int `json:"skills"`
	HarnessConfigs          int `json:"harnessConfigs"`
	SkillInjections         int `json:"skillInjections"`
	Conversations           int `json:"conversations"`
	Messages                int `json:"messages"`
	Notifications           int `json:"notifications"`
	DecisionsAndRequests    int `json:"decisionsAndRequests"`
	SingleRowTables         int `json:"singleRowTables"`
	VoiceRecords            int `json:"voiceRecords"`
}

// UserMergeKeyConflict describes a colliding user-scoped resource key/slug.
type UserMergeKeyConflict struct {
	Category          string `json:"category"`
	Key               string `json:"key"`
	DefaultResolution string `json:"defaultResolution"`
}

// UserMergeSingleRowConflict describes a single-row per-user table present on
// both source and target.
type UserMergeSingleRowConflict struct {
	Table        string `json:"table"`
	SourceActive bool   `json:"sourceActive,omitempty"`
	Warning      string `json:"warning"`
}

// AdminUserMergePreviewRequest is the JSON body for
// POST /api/v1/admin/users/merge/preview.
type AdminUserMergePreviewRequest struct {
	SourceUserID string `json:"sourceUserId"`
	TargetUserID string `json:"targetUserId"`
}

// AdminUserMergeCommitRequest is the JSON body for
// POST /api/v1/admin/users/merge/commit.
type AdminUserMergeCommitRequest struct {
	SourceUserID        string            `json:"sourceUserId"`
	TargetUserID        string            `json:"targetUserId"`
	PreviewHash         string            `json:"previewHash"`
	ConflictResolutions map[string]string `json:"conflictResolutions,omitempty"`
}

// UserMergePreviewResponse is the structured dry-run preview returned by
// POST /api/v1/admin/users/merge/preview.
type UserMergePreviewResponse struct {
	Source                 UserMergeSummary             `json:"source"`
	Target                 UserMergeSummary             `json:"target"`
	CountsByCategory       UserMergeCategoryCounts      `json:"countsByCategory"`
	KeyConflicts           []UserMergeKeyConflict       `json:"keyConflicts"`
	SingleRowConflicts     []UserMergeSingleRowConflict `json:"singleRowConflicts"`
	RunningAgentIDs        []string                     `json:"runningAgentIds,omitempty"`
	AdminPromotionExpected bool                         `json:"adminPromotionExpected,omitempty"`
	ResolutionDefaults     map[string]string            `json:"resolutionDefaults"`
	PreviewHash            string                       `json:"previewHash"`
	ExpiresAt              time.Time                    `json:"expiresAt"`
}

// UserMergeManifest summarizes all mutations applied by a committed merge.
type UserMergeManifest struct {
	Moved                       map[string]int               `json:"moved,omitempty"`
	Deduplicated                map[string]int               `json:"deduplicated,omitempty"`
	Dropped                     map[string]int               `json:"dropped,omitempty"`
	Renamed                     map[string]map[string]string `json:"renamed,omitempty"`
	Revoked                     map[string]int               `json:"revoked,omitempty"`
	DroppedSecretKeys           []string                     `json:"droppedSecretKeys,omitempty"`
	HistoricalDMConversationIDs []string                     `json:"historicalDmConversationIds,omitempty"`
}

// UserMergeCommitResponse is the JSON body returned by
// POST /api/v1/admin/users/merge/commit.
type UserMergeCommitResponse struct {
	MergeID       string             `json:"mergeId"`
	SourceUserID  string             `json:"sourceUserId"`
	TargetUserID  string             `json:"targetUserId"`
	Mode          string             `json:"mode"`
	PreviewHash   string             `json:"previewHash"`
	AdminPromoted bool               `json:"adminPromoted,omitempty"`
	Manifest      *UserMergeManifest `json:"manifest"`
	MergedAt      time.Time          `json:"mergedAt"`
}

// UserMergeRecord is a durable audit record returned by
// GET /api/v1/admin/users/merges.
type UserMergeRecord struct {
	ID                    string     `json:"id"`
	SourceUserID          string     `json:"sourceUserId"`
	TargetUserID          string     `json:"targetUserId"`
	InitiatedByUserID     string     `json:"initiatedByUserId"`
	InitiatedByIdentityID string     `json:"initiatedByIdentityId,omitempty"`
	Mode                  string     `json:"mode"`
	Status                string     `json:"status"`
	SourceEmailSnapshot   string     `json:"sourceEmailSnapshot"`
	TargetEmailSnapshot   string     `json:"targetEmailSnapshot"`
	PreviewHash           string     `json:"previewHash"`
	ManifestJSON          string     `json:"manifestJson"`
	MergedAt              time.Time  `json:"mergedAt"`
	RolledBackAt          *time.Time `json:"rolledBackAt,omitempty"`
	RolledBackByUserID    string     `json:"rolledBackByUserId,omitempty"`
}

// ListUserMergesOptions configures pagination for GET /api/v1/admin/users/merges.
type ListUserMergesOptions struct {
	Cursor string
	Limit  int
}

// ListUserMergesResponse is the JSON body for GET /api/v1/admin/users/merges.
type ListUserMergesResponse struct {
	Merges     []UserMergeRecord `json:"merges"`
	NextCursor string            `json:"nextCursor,omitempty"`
	TotalCount int               `json:"totalCount"`
}

// ListMyIdentities lists the caller's linked external identities.
func (s *userService) ListMyIdentities(ctx context.Context) (*ListIdentitiesResponse, error) {
	resp, err := s.c.get(ctx, "/api/v1/users/me/identities", nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[ListIdentitiesResponse](resp)
}

// StartIdentityLink starts an interactive Google identity link flow via
// POST /api/v1/users/me/identities/link/start.
func (s *userService) StartIdentityLink(ctx context.Context, req *LinkIdentityStartRequest) (*LinkIdentityStartResponse, error) {
	if req == nil {
		req = &LinkIdentityStartRequest{}
	}
	resp, err := s.c.post(ctx, "/api/v1/users/me/identities/link/start", req, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[LinkIdentityStartResponse](resp)
}

// SetPrimaryIdentity promotes one of the caller's linked identities to primary.
func (s *userService) SetPrimaryIdentity(ctx context.Context, identityID string) (*LinkedIdentity, error) {
	resp, err := s.c.put(ctx, "/api/v1/users/me/identities/"+url.PathEscape(identityID)+"/primary", nil, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[LinkedIdentity](resp)
}

// UnlinkMyIdentity unlinks one of the caller's linked identities.
func (s *userService) UnlinkMyIdentity(ctx context.Context, identityID string, req *UnlinkIdentityRequest) (*UnlinkIdentityResponse, error) {
	path := "/api/v1/users/me/identities/" + url.PathEscape(identityID)
	var (
		resp *http.Response
		err  error
	)
	if req != nil && req.NewPrimaryIdentityID != "" {
		resp, err = s.c.transport.DeleteJSON(ctx, path, req, nil)
	} else {
		resp, err = s.c.delete(ctx, path, nil)
	}
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[UnlinkIdentityResponse](resp)
}

// AdminListUserIdentities lists a user's linked external identities (admin).
func (s *userService) AdminListUserIdentities(ctx context.Context, userID string) (*ListIdentitiesResponse, error) {
	resp, err := s.c.get(ctx, "/api/v1/admin/users/"+url.PathEscape(userID)+"/identities", nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[ListIdentitiesResponse](resp)
}

// AdminUnlinkUserIdentity force-unlinks an identity from a user (admin).
func (s *userService) AdminUnlinkUserIdentity(ctx context.Context, userID, identityID string, req *UnlinkIdentityRequest) (*UnlinkIdentityResponse, error) {
	path := "/api/v1/admin/users/" + url.PathEscape(userID) + "/identities/" + url.PathEscape(identityID)
	var (
		resp *http.Response
		err  error
	)
	if req != nil && req.NewPrimaryIdentityID != "" {
		resp, err = s.c.transport.DeleteJSON(ctx, path, req, nil)
	} else {
		resp, err = s.c.delete(ctx, path, nil)
	}
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[UnlinkIdentityResponse](resp)
}

// AdminPreviewUserMerge computes a dry-run duplicate-user merge preview.
func (s *userService) AdminPreviewUserMerge(ctx context.Context, req *AdminUserMergePreviewRequest) (*UserMergePreviewResponse, error) {
	resp, err := s.c.post(ctx, "/api/v1/admin/users/merge/preview", req, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[UserMergePreviewResponse](resp)
}

// AdminCommitUserMerge executes a duplicate-user merge using a verified
// preview hash. Uses postNoRetry to avoid re-sending a non-idempotent commit.
func (s *userService) AdminCommitUserMerge(ctx context.Context, req *AdminUserMergeCommitRequest) (*UserMergeCommitResponse, error) {
	resp, err := s.c.postNoRetry(ctx, "/api/v1/admin/users/merge/commit", req, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[UserMergeCommitResponse](resp)
}

// AdminListUserMerges lists completed duplicate-user merge audit records.
func (s *userService) AdminListUserMerges(ctx context.Context, opts *ListUserMergesOptions) (*ListUserMergesResponse, error) {
	var query url.Values
	if opts != nil {
		if opts.Cursor != "" || opts.Limit > 0 {
			query = make(url.Values)
			if opts.Cursor != "" {
				query.Set("cursor", opts.Cursor)
			}
			if opts.Limit > 0 {
				query.Set("limit", strconv.Itoa(opts.Limit))
			}
		}
	}
	resp, err := s.c.getWithQuery(ctx, "/api/v1/admin/users/merges", query, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[ListUserMergesResponse](resp)
}
