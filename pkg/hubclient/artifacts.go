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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/artifacts"
)

// errArtifactRedirect is returned when an artifact file redirect target is invalid.
var errArtifactRedirect = errors.New("artifact file: invalid redirect")

// ArtifactService handles artifact operations (/api/v1/artifacts).
type ArtifactService interface {
	// Publish uploads one file as a new artifact and returns it with its
	// first version.
	Publish(ctx context.Context, req *PublishArtifactRequest) (*ArtifactResponse, error)

	// PublishFromAttachment publishes an existing message attachment as an
	// artifact version by reference with no bytes uploaded (ptone/scion#4599).
	PublishFromAttachment(ctx context.Context, req *PublishFromAttachmentRequest) (*ArtifactResponse, error)

	// Get returns an artifact and its current version.
	Get(ctx context.Context, id string) (*ArtifactResponse, error)

	// List returns one page of the artifacts the caller owns, is granted,
	// or that are shared to a project it is a member of, newest first.
	// opts may be nil.
	List(ctx context.Context, opts *ListArtifactsOptions) (*ArtifactListResponse, error)

	// OpenFile opens a file of version seq of an artifact (0 = the current
	// version). The caller must close the returned reader.
	OpenFile(ctx context.Context, id string, seq int, filePath string) (io.ReadCloser, error)

	// CreateVersion starts a two-step publish. With id "" it posts to the
	// collection: a new artifact, or a new version of the caller's
	// artifact with req.Key in the scope. With an id it appends a version
	// to that artifact. The response lists the files to upload.
	CreateVersion(ctx context.Context, id string, req *CreateVersionRequest) (*PendingVersionResponse, error)

	// UploadFile uploads one file of pending version seq.
	UploadFile(ctx context.Context, id string, seq int, filePath string, content io.Reader, size int64, sha256 string) error

	// FinalizeVersion makes pending version seq ready and current.
	FinalizeVersion(ctx context.Context, id string, seq int) (*ArtifactResponse, error)

	// FinalizeAppVersion makes pending version seq ready and current with
	// explicit interactive app opt-in ({"app": true}).
	FinalizeAppVersion(ctx context.Context, id string, seq int) (*ArtifactResponse, error)

	// FinalizeReview finalizes pending review version seq, naming base, the
	// version the review was started from. The hub refuses it with 409
	// stale_review unless base is still the current version.
	FinalizeReview(ctx context.Context, id string, seq, base int) (*ArtifactResponse, error)

	// ListVersions returns the ready versions of an artifact, newest
	// first, without their files.
	ListVersions(ctx context.Context, id string) ([]ArtifactVersion, error)

	// ListVersionHistory returns the ready versions of an artifact, as
	// ListVersions does, and the discarded ones (versions that stopped
	// being pending without becoming ready), both newest first.
	ListVersionHistory(ctx context.Context, id string) ([]ArtifactVersion, []ArtifactDiscardedVersion, error)

	// GetVersion returns an artifact with version seq and its files.
	GetVersion(ctx context.Context, id string, seq int) (*ArtifactResponse, error)

	// CreateLink creates a share link for an artifact, lasting ttlHours
	// (0 = the hub's default). Only users may create links.
	CreateLink(ctx context.Context, id string, ttlHours int) (*ArtifactLinkCreated, error)

	// ListLinks returns an artifact's unexpired share links (without
	// their tokens).
	ListLinks(ctx context.Context, id string) ([]ArtifactLink, error)

	// RevokeLink revokes one share link.
	RevokeLink(ctx context.Context, id, linkID string) error

	// Delete deletes an artifact (a soft delete: its grants and share
	// links end with it, and its bytes are removed later).
	Delete(ctx context.Context, id string) error

	// MintView mints a short-lived view capability for version seq of an
	// artifact whose entry is HTML (POST /api/v1/artifacts/{id}/versions/{seq}/view)
	// and returns its path and expiry. It requires read access.
	MintView(ctx context.Context, id string, seq int) (*ArtifactView, error)

	// ListGrants lists an artifact's grants (GET /api/v1/artifacts/{id}/grants).
	// The hub serves it to the artifact's administrators only.
	ListGrants(ctx context.Context, id string) (*ArtifactGrantList, error)

	// PutGrant adds a grant or changes the permission of the subject's
	// existing grant (POST /api/v1/artifacts/{id}/grants). With
	// req.Notify, the result says whether the user was told.
	PutGrant(ctx context.Context, id string, req *ArtifactGrantRequest) (*ArtifactGrantResult, error)

	// ListBuildPacks lists active Hub-wide and project-private HTML artifact
	// build packs visible to the caller in projectID.
	ListBuildPacks(ctx context.Context, projectID string, opts *ListArtifactBuildPacksOptions) (*ArtifactBuildPackListResponse, error)

	// DownloadBuildPackSource downloads the raw .scion-build-pack.tgz bytes and
	// server-reported SHA-256 digest for an active build pack version.
	DownloadBuildPackSource(ctx context.Context, projectID, scope, packID, version string) ([]byte, string, error)

	// DeleteGrant removes a grant (DELETE /api/v1/artifacts/{id}/grants/{grantId}).
	DeleteGrant(ctx context.Context, id, grantID string) error

	// Transfer transfers ownership of an agent-owned artifact to another
	// eligible agent in the same project (POST /api/v1/artifacts/{id}/transfer).
	Transfer(ctx context.Context, id string, req *ArtifactTransferRequest) (*ArtifactTransferResponse, error)

	// TransferTargets lists eligible target agents for ownership transfer
	// (GET /api/v1/artifacts/{id}/transfer-targets).
	TransferTargets(ctx context.Context, id string) (*ArtifactTransferTargetsResponse, error)

	// RequestReview requests or reminds a review of artifact id from one or
	// more users (POST /api/v1/artifacts/{id}/review-requests).
	RequestReview(ctx context.Context, id string, req *ArtifactReviewRequestsInput) (*ArtifactReviewRequestsResponse, error)

	// ListReviewRequests lists review requests on artifact id
	// (GET /api/v1/artifacts/{id}/review-requests).
	ListReviewRequests(ctx context.Context, id string) (*ArtifactListReviewRequestsResponse, error)

	// WithdrawReviewRequest withdraws an open review request on artifact id
	// (POST /api/v1/artifacts/{id}/review-requests/{rid}/withdraw).
	WithdrawReviewRequest(ctx context.Context, id, requestID string) (*ArtifactWithdrawReviewRequestResponse, error)

	// DismissReviewRequest dismisses the caller's open review request on
	// artifact id with an optional note (POST /api/v1/artifacts/{id}/review-request/dismiss).
	DismissReviewRequest(ctx context.Context, id, note string) (*ArtifactDismissReviewRequestResponse, error)

	// ListReviewDrafts lists metadata for the caller's own saved review drafts
	// on artifacts they can still read and review
	// (GET /api/v1/artifacts/review-drafts). Draft bodies and notes are never
	// included.
	ListReviewDrafts(ctx context.Context) (*ArtifactReviewDraftListResponse, error)

	// GetReviewDraft returns the caller's saved review draft for artifact id
	// (GET /api/v1/artifacts/{id}/review-draft). Draft is nil when none exists.
	GetReviewDraft(ctx context.Context, id string) (*ArtifactReviewDraftResponse, error)

	// DeleteReviewDraft deletes the caller's saved review draft for artifact id
	// (DELETE /api/v1/artifacts/{id}/review-draft). When expectRev > 0, passes
	// ?rev=<expectRev> for optimistic concurrency control.
	DeleteReviewDraft(ctx context.Context, id string, expectRev int) error

	// BackfillAttachments runs the admin-only legacy local-disk chat attachment
	// backfill into the artifact service (POST /api/v1/admin/attachments/backfill,
	// ptone/scion#4600).
	BackfillAttachments(ctx context.Context, req *AttachmentsBackfillRequest) (*AttachmentsBackfillResult, error)

	// HTML artifact interactive discussion operations (ptone/scion#11659).
	GetHTMLDiscussion(ctx context.Context, id string, seq int) (*HTMLDiscussionResponse, error)
	GetHTMLDiscussionFiltered(ctx context.Context, id string, seq int, opts HTMLDiscussionListOptions) (*HTMLDiscussionResponse, error)
	GetHTMLThread(ctx context.Context, id, threadID string, seq int) (*HTMLThreadDetailResponse, error)
	GetHTMLCommentsByIDs(ctx context.Context, id string, seq int, commentIDs []string) (*HTMLCommentsLookupResponse, error)
	CheckArtifactMentions(ctx context.Context, id string, principals []artifacts.MentionPrincipalRef) (*artifacts.MentionsCheckResponse, error)
	CreateHTMLPending(ctx context.Context, id string, req *CreateHTMLPendingRequest) (*HTMLPendingItem, error)
	SubmitHTMLDiscussion(ctx context.Context, id string, req *SubmitHTMLDiscussionRequest) (*SubmitHTMLDiscussionResponse, error)
	AssociateHTMLThreadTag(ctx context.Context, id, threadID string, req *AssociateHTMLThreadTagRequest) (*AssociateHTMLThreadTagResponse, error)

	// Interactive artifact app operations (ptone/scion#12159, ptone/scion#12473, ptone/scion#12474).
	GetAppRequest(ctx context.Context, id, requestID string) (*ArtifactAppRequest, error)
	RespondAppRequest(ctx context.Context, id, requestID string, req *ArtifactAppRespondRequest) (*ArtifactAppRespondReceipt, error)
	GetAppState(ctx context.Context, id string) (*ArtifactAppState, error)
	PutAppState(ctx context.Context, id string, stateJSON json.RawMessage) (*ArtifactAppState, error)
	SetAppHandler(ctx context.Context, id string, req *SetAppHandlerRequest) (*ArtifactAppHandler, error)
	ListAppHandlers(ctx context.Context, id string) (*ListAppHandlersResponse, error)
	DeleteAppHandler(ctx context.Context, id, action string) (*DeleteAppHandlerResponse, error)
	TestAppHandler(ctx context.Context, id string, req *TestAppHandlerRequest) (*TestAppHandlerResponse, error)
}

// ArtifactLink describes a share link. It never carries the token.
type ArtifactLink struct {
	ID        string    `json:"id"`
	CreatedAt time.Time `json:"createdAt"`
	ExpiresAt time.Time `json:"expiresAt"`
	CreatedBy string    `json:"createdBy,omitempty"`
}

// ArtifactLinkCreated answers CreateLink. URL is the hub-relative path of
// the link; ShareURL, present only when the hub has a content host
// (server.hub.content_url), is the absolute link on it. They are the
// only places its token appears.
type ArtifactLinkCreated struct {
	Link                    ArtifactLink `json:"link"`
	URL                     string       `json:"url"`
	ShareURL                string       `json:"shareUrl,omitempty"`
	ClampedToArtifactExpiry bool         `json:"clampedToArtifactExpiry,omitempty"`
}

// CreateVersionRequest mirrors the hub's version manifest.
type CreateVersionRequest struct {
	Title     string         `json:"title,omitempty"`
	Key       string         `json:"key,omitempty"`
	Scope     string         `json:"scope,omitempty"`
	Kind      string         `json:"kind,omitempty"`
	Entry     string         `json:"entry"`
	Note      string         `json:"note,omitempty"`
	Files     []ManifestFile `json:"files"`
	ExpiresIn string         `json:"expiresIn,omitempty"`
	App       bool           `json:"app,omitempty"`
}

// ManifestFile is one file of a version manifest.
type ManifestFile struct {
	Path      string `json:"path"`
	Size      int64  `json:"size"`
	SHA256    string `json:"sha256"`
	MediaType string `json:"mediaType,omitempty"`
}

// PendingVersionResponse mirrors the hub's answer to CreateVersion.
type PendingVersionResponse struct {
	Artifact Artifact         `json:"artifact"`
	Version  *ArtifactVersion `json:"version"`
	Upload   struct {
		Required []string `json:"required"`
	} `json:"upload"`
}

// PublishArtifactRequest describes a single-file publish.
type PublishArtifactRequest struct {
	// Name is the file name (no directories); it becomes the entry path.
	Name string
	// Title is the artifact title; the hub defaults it to Name.
	Title string
	// Scope is the home project id; the hub defaults it to the caller's
	// project (agents). Users must set it.
	Scope string
	// Content is the file's bytes.
	Content io.Reader
	// Size is the content length in bytes, or -1 when unknown.
	Size int64
	// SHA256 is the hex digest of Content. When set, the hub rejects a
	// body that does not match.
	SHA256 string
	// ContentType is the declared media type; the hub prefers the type
	// implied by Name's extension.
	ContentType string
	// ExpiresIn optionally sets the artifact's retention at publish time
	// (e.g. "720h", "30d", or "never").
	ExpiresIn string
}

// PublishFromAttachmentRequest is the JSON body of POST /api/v1/artifacts when
// publishing an existing attachment as an artifact by reference.
type PublishFromAttachmentRequest struct {
	FromAttachment string `json:"fromAttachment"`
	Title          string `json:"title,omitempty"`
	ScopeRef       string `json:"scopeRef,omitempty"`
	Key            string `json:"key,omitempty"`
	Note           string `json:"note,omitempty"`
	ExpiresIn      string `json:"expiresIn,omitempty"`
}

// ListArtifactsOptions filters and pages List.
type ListArtifactsOptions struct {
	// Query is a unified filter query (see docs reference/filter-queries.md:
	// `is:`, `project:`, `-` negation, or plain title/key text). Subject to the
	// dialect limits (512 bytes raw, 200 runes text, 20 distinct project values);
	// invalid queries return 400 invalid_filter_query.
	Query string
	// ReviewOnLatest keeps artifacts whose current version is a review.
	ReviewOnLatest bool
	// Requested keeps artifacts where the caller has an open review request.
	Requested bool
	// Drafts keeps artifacts where the caller has a saved review draft.
	Drafts bool
	// OwnedOnly keeps artifacts the caller owns.
	OwnedOnly bool
	// Owner narrows to artifacts owned by a specific principal (e.g.
	// "me" or "agent:<id>"). When set, it takes precedence over OwnedOnly.
	Owner string
	// Limit is the page size (0 = the hub's default).
	Limit int
	// Cursor is the NextCursor of the previous page.
	Cursor string
	// Scope keeps artifacts homed in this project (a project id) or
	// shared with it.
	Scope string
	// Shared keeps only artifacts shared with the caller (or, with Scope,
	// with that project) from elsewhere.
	Shared bool
}

// ArtifactListResponse mirrors the hub's list response body.
type ArtifactListResponse struct {
	Artifacts []ArtifactListItem `json:"artifacts"`
	// NextCursor is empty on the last page.
	NextCursor string `json:"nextCursor,omitempty"`
}

// ArtifactListItem is one listed artifact.
type ArtifactListItem struct {
	Artifact
	ReviewOnLatest  bool `json:"reviewOnLatest"`
	ReviewRequested bool `json:"reviewRequested,omitempty"`
	ReviewInDraft   bool `json:"reviewInDraft,omitempty"`
	// Access is why the caller sees the artifact: "owned", "project" or
	// "shared".
	Access string `json:"access,omitempty"`
	// SharedWithScope is true, in a list narrowed with Scope, for an
	// artifact homed elsewhere and shared with that project.
	SharedWithScope bool `json:"sharedWithScope,omitempty"`
	// ScopeDeleted is true when the artifact's home project no longer
	// exists.
	ScopeDeleted bool `json:"scopeDeleted,omitempty"`
}

// ArtifactView is a minted view capability: URL is the hub-relative path of
// the version's entry under the capability, valid until ExpiresAt. ViewURL,
// present only when the hub has a content host (server.hub.content_url), is
// the absolute view URL on it.
type ArtifactView struct {
	URL       string    `json:"url"`
	ViewURL   string    `json:"viewUrl,omitempty"`
	ExpiresAt time.Time `json:"expiresAt"`
	// RemoteImages is true when the entry references absolute http(s)
	// images, which the view does not load.
	RemoteImages bool `json:"remoteImages,omitempty"`
}

// ArtifactGrant is one grant on an artifact.
type ArtifactGrant struct {
	ID string `json:"id"`
	// SubjectKind is "principal" (SubjectRef "user:<id>" or "agent:<id>")
	// or "scope" (SubjectRef a project id).
	SubjectKind string `json:"subjectKind"`
	SubjectRef  string `json:"subjectRef"`
	// Permission is "read", "review", "write" or "admin".
	Permission string `json:"permission"`
	// Home marks the grant to the artifact's home project.
	Home      bool      `json:"home,omitempty"`
	CreatedAt time.Time `json:"createdAt"`
	CreatedBy string    `json:"createdBy,omitempty"`
}

// ArtifactGrantList is the body of GET /api/v1/artifacts/{id}/grants.
type ArtifactGrantList struct {
	Grants []ArtifactGrant `json:"grants"`
	// CrossProjectSharing reports whether grants to other projects are
	// allowed on this hub.
	CrossProjectSharing bool `json:"crossProjectSharing"`
}

// ArtifactGrantRequest is the body of POST /api/v1/artifacts/{id}/grants.
type ArtifactGrantRequest struct {
	SubjectKind string `json:"subjectKind"`
	SubjectRef  string `json:"subjectRef"`
	Permission  string `json:"permission"`
	// Notify asks the hub to tell the user subject about the grant (Ask
	// for review). It never blocks the grant.
	Notify bool `json:"notify,omitempty"`
}

// ArtifactGrantResult is the response of POST /api/v1/artifacts/{id}/grants.
type ArtifactGrantResult struct {
	Grant ArtifactGrant `json:"grant"`
	// Notified is true when the request asked for notify and the user was
	// told.
	Notified bool `json:"notified,omitempty"`
	// NotifySkipped says why a request that asked for notify did not tell
	// the user: self, not_permitted, unavailable, not_raised or
	// rate_limited.
	NotifySkipped string `json:"notifySkipped,omitempty"`
}

// ArtifactResponse mirrors the hub's artifact response body.
type ArtifactResponse struct {
	Artifact    Artifact             `json:"artifact"`
	Version     *ArtifactVersion     `json:"version,omitempty"`
	Warnings    []string             `json:"warnings,omitempty"`
	CanTransfer bool                 `json:"canTransfer,omitempty"`
	ReviewState *ArtifactReviewState `json:"reviewState,omitempty"`
}

// ArtifactTransferRequest is the body of POST /api/v1/artifacts/{id}/transfer.
type ArtifactTransferRequest struct {
	To          string `json:"to"`
	ExpectOwner string `json:"expectOwner"`
	ClearKey    bool   `json:"clearKey,omitempty"`
}

// ArtifactTransferNoticeResult reports whether best-effort transfer notices
// were delivered.
type ArtifactTransferNoticeResult struct {
	NewOwner    bool `json:"newOwner"`
	FormerOwner bool `json:"formerOwner"`
}

// ArtifactTransferResponse is the body of POST /api/v1/artifacts/{id}/transfer.
type ArtifactTransferResponse struct {
	Artifact ArtifactResponse             `json:"artifact"`
	Notified ArtifactTransferNoticeResult `json:"notified"`
}

// ArtifactTransferCandidate is one eligible target agent returned by
// GET /api/v1/artifacts/{id}/transfer-targets.
type ArtifactTransferCandidate struct {
	ID    string `json:"id"`
	Slug  string `json:"slug"`
	Name  string `json:"name"`
	Phase string `json:"phase"`
}

// ArtifactTransferTargetsResponse is the body of
// GET /api/v1/artifacts/{id}/transfer-targets.
type ArtifactTransferTargetsResponse struct {
	Agents    []ArtifactTransferCandidate `json:"agents"`
	Truncated bool                        `json:"truncated"`
}

// ArtifactReviewDraftSummary mirrors reviewState.myDraft on ArtifactResponse.
type ArtifactReviewDraftSummary struct {
	Base    int       `json:"base"`
	SavedAt time.Time `json:"savedAt"`
}

// ArtifactReviewState mirrors reviewState on ArtifactResponse.
type ArtifactReviewState struct {
	ReviewOnLatest   bool                        `json:"reviewOnLatest"`
	RequestedOfMe    *ArtifactReviewRequest      `json:"requestedOfMe,omitempty"`
	MyDraft          *ArtifactReviewDraftSummary `json:"myDraft,omitempty"`
	DraftsInProgress int                         `json:"draftsInProgress,omitempty"`
}

// ArtifactReviewRequestPrincipal identifies a reviewer or requester.
type ArtifactReviewRequestPrincipal struct {
	Kind        string `json:"kind,omitempty"`
	Ref         string `json:"ref"`
	DisplayName string `json:"displayName,omitempty"`
}

// ArtifactReviewRequest mirrors ReviewRequestInfo from the hub.
type ArtifactReviewRequest struct {
	ID                string                         `json:"id"`
	Reviewer          ArtifactReviewRequestPrincipal `json:"reviewer"`
	Requester         ArtifactReviewRequestPrincipal `json:"requester"`
	RequestedSeq      int                            `json:"requestedSeq"`
	Note              string                         `json:"note,omitempty"`
	Access            string                         `json:"access"`
	State             string                         `json:"state"`
	ResponseNote      string                         `json:"responseNote,omitempty"`
	ResolvedSeq       *int                           `json:"resolvedSeq,omitempty"`
	ResolvedKind      string                         `json:"resolvedKind,omitempty"`
	CreatedAt         time.Time                      `json:"createdAt"`
	RemindedAt        *time.Time                     `json:"remindedAt,omitempty"`
	ResolvedAt        *time.Time                     `json:"resolvedAt,omitempty"`
	ReviewerCanReview *bool                          `json:"reviewerCanReview,omitempty"`
	InDraft           bool                           `json:"inDraft,omitempty"`
}

// ArtifactListReviewRequestsResponse mirrors GET /api/v1/artifacts/{id}/review-requests.
type ArtifactListReviewRequestsResponse struct {
	Requests []ArtifactReviewRequest `json:"requests"`
	// Scope is "all" for callers who can publish or "self" for other
	// readable callers who see only requests addressed to themselves.
	Scope string `json:"scope,omitempty"`
}

// ArtifactWithdrawReviewRequestResponse mirrors POST /api/v1/artifacts/{id}/review-requests/{rid}/withdraw.
type ArtifactWithdrawReviewRequestResponse struct {
	Request ArtifactReviewRequest `json:"request"`
}

// ArtifactReviewRequestsInput is the body of POST /api/v1/artifacts/{id}/review-requests.
type ArtifactReviewRequestsInput struct {
	Reviewers []string `json:"reviewers"`
	Delegator bool     `json:"delegator,omitempty"`
	Note      string   `json:"note,omitempty"`
}

// ArtifactReviewRequestResult is one reviewer's outcome in ArtifactReviewRequestsResponse.
type ArtifactReviewRequestResult struct {
	Reviewer      string                 `json:"reviewer"`
	Outcome       string                 `json:"outcome"`
	Code          string                 `json:"code,omitempty"`
	Access        string                 `json:"access,omitempty"`
	Request       *ArtifactReviewRequest `json:"request,omitempty"`
	Notified      bool                   `json:"notified"`
	NotifySkipped string                 `json:"notifySkipped,omitempty"`
}

// ArtifactReviewRequestsResponse mirrors the body of POST /api/v1/artifacts/{id}/review-requests.
type ArtifactReviewRequestsResponse struct {
	Requests []ArtifactReviewRequestResult `json:"requests"`
}

// ArtifactDismissReviewRequestResponse mirrors the body of POST /api/v1/artifacts/{id}/review-request/dismiss.
type ArtifactDismissReviewRequestResponse struct {
	Request        ArtifactReviewRequest `json:"request"`
	AuthorNotified bool                  `json:"authorNotified"`
}

// Artifact describes an artifact.
type Artifact struct {
	ID         string     `json:"id"`
	Ref        string     `json:"ref"`
	ScopeKind  string     `json:"scopeKind"`
	ScopeRef   string     `json:"scopeRef"`
	OwnerKind  string     `json:"ownerKind"`
	OwnerRef   string     `json:"ownerRef"`
	Key        string     `json:"key,omitempty"`
	Title      string     `json:"title"`
	CurrentSeq int        `json:"currentSeq"`
	ExpiresAt  *time.Time `json:"expiresAt,omitempty"`
	CreatedAt  time.Time  `json:"createdAt"`
	UpdatedAt  time.Time  `json:"updatedAt"`
	// OwnerDeleted is true when the hub found the artifact's owner gone.
	OwnerDeleted    bool       `json:"ownerDeleted,omitempty"`
	FormerOwnerKind string     `json:"formerOwnerKind,omitempty"`
	FormerOwnerRef  string     `json:"formerOwnerRef,omitempty"`
	TransferredAt   *time.Time `json:"transferredAt,omitempty"`
}

// ArtifactVersion describes one version of an artifact.
type ArtifactVersion struct {
	Seq                   int            `json:"seq"`
	Ref                   string         `json:"ref"`
	Kind                  string         `json:"kind"`
	EntryPath             string         `json:"entryPath"`
	Note                  string         `json:"note,omitempty"`
	TotalBytes            int64          `json:"totalBytes"`
	FileCount             int            `json:"fileCount"`
	CreatedByKind         string         `json:"createdByKind,omitempty"`
	CreatedByRef          string         `json:"createdByRef,omitempty"`
	CreatedAt             time.Time      `json:"createdAt"`
	State                 string         `json:"state"`
	Files                 []ArtifactFile `json:"files"`
	SourceAttachmentID    string         `json:"sourceAttachmentId,omitempty"`
	SourceMessageID       string         `json:"sourceMessageId,omitempty"`
	SourceConversationKey string         `json:"sourceConversationKey,omitempty"`
	SourceProjectID       string         `json:"sourceProjectId,omitempty"`
}

// ArtifactDiscardedVersion is a discarded version as the versions list
// shows it: its number, state, reason code and the time its number was
// taken (ptone/scion#4577).
type ArtifactDiscardedVersion struct {
	Seq       int       `json:"seq"`
	State     string    `json:"state"`
	Reason    string    `json:"reason"`
	CreatedAt time.Time `json:"createdAt"`
}

// ArtifactFile describes one file of a version.
type ArtifactFile struct {
	Path      string `json:"path"`
	Size      int64  `json:"size"`
	SHA256    string `json:"sha256"`
	MediaType string `json:"mediaType"`
	// Origin is "remote" for an image the hub fetched at publish time;
	// SourceURL and FetchStatus describe that fetch.
	Origin      string `json:"origin,omitempty"`
	SourceURL   string `json:"sourceUrl,omitempty"`
	FetchStatus string `json:"fetchStatus,omitempty"`
}

type artifactService struct {
	c *client
	// objectClient fetches the signed object-store URL a file read
	// redirects to. It carries no hub credentials. Nil means a default
	// client.
	objectClient *http.Client
}

// Publish implements ArtifactService. It is sent once, never retried,
// because a replay would create a second artifact.
func (s *artifactService) Publish(ctx context.Context, req *PublishArtifactRequest) (*ArtifactResponse, error) {
	q := url.Values{}
	q.Set("name", req.Name)
	if req.Title != "" {
		q.Set("title", req.Title)
	}
	if req.Scope != "" {
		q.Set("scope", req.Scope)
	}
	if req.ExpiresIn != "" {
		q.Set("expires_in", req.ExpiresIn)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost,
		s.c.transport.BaseURL+"/api/v1/artifacts?"+q.Encode(), req.Content)
	if err != nil {
		return nil, fmt.Errorf("create publish request: %w", err)
	}
	if err := applyArtifactBodySize(httpReq, req.Size); err != nil {
		return nil, fmt.Errorf("prepare publish body: %w", err)
	}
	ct := req.ContentType
	if ct == "" {
		ct = "application/octet-stream"
	}
	httpReq.Header.Set("Content-Type", ct)
	if req.SHA256 != "" {
		httpReq.Header.Set("X-Content-SHA256", req.SHA256)
	}
	resp, err := s.longTransport().DoNoRetry(ctx, httpReq)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[ArtifactResponse](resp)
}

// PublishFromAttachment implements ArtifactService. It is sent once, never
// retried, because a replay would create a second artifact.
func (s *artifactService) PublishFromAttachment(ctx context.Context, req *PublishFromAttachmentRequest) (*ArtifactResponse, error) {
	resp, err := s.longTransport().PostNoRetry(ctx, "/api/v1/artifacts", req, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[ArtifactResponse](resp)
}

// Get implements ArtifactService.
func (s *artifactService) Get(ctx context.Context, id string) (*ArtifactResponse, error) {
	resp, err := s.c.get(ctx, "/api/v1/artifacts/"+url.PathEscape(id), nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[ArtifactResponse](resp)
}

// List implements ArtifactService.
func (s *artifactService) List(ctx context.Context, opts *ListArtifactsOptions) (*ArtifactListResponse, error) {
	q := url.Values{}
	q.Set("mine", "1")
	if opts != nil {
		if opts.Query != "" {
			q.Set("q", opts.Query)
		}
		if opts.ReviewOnLatest {
			q.Set("review_on_latest", "1")
		}
		if opts.Requested {
			q.Set("requested", "1")
		}
		if opts.Drafts {
			q.Set("drafts", "1")
		}
		if opts.Owner != "" {
			q.Set("owner", opts.Owner)
		} else if opts.OwnedOnly {
			q.Set("owner", "me")
		}
		if opts.Limit > 0 {
			q.Set("limit", strconv.Itoa(opts.Limit))
		}
		if opts.Cursor != "" {
			q.Set("cursor", opts.Cursor)
		}
		if opts.Scope != "" {
			q.Set("scope", opts.Scope)
		}
		if opts.Shared {
			q.Set("shared", "1")
		}
	}
	resp, err := s.c.getWithQuery(ctx, "/api/v1/artifacts", q, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[ArtifactListResponse](resp)
}

// OpenFile implements ArtifactService. The hub either streams the bytes or
// redirects to a short-lived signed object-store URL. The redirect is
// followed here, by a client without hub credentials, so neither the hub
// token nor transport credentials are sent to the object store.
func (s *artifactService) OpenFile(ctx context.Context, id string, seq int, filePath string) (io.ReadCloser, error) {
	p := "/api/v1/artifacts/" + url.PathEscape(id)
	if seq > 0 {
		p += "/versions/" + strconv.Itoa(seq)
	}
	p += "/files/" + escapePathSegments(filePath)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.c.transport.BaseURL+p, nil)
	if err != nil {
		return nil, fmt.Errorf("create file request: %w", err)
	}
	resp, err := s.longTransport().DoNoRetry(ctx, req)
	if err != nil {
		return nil, err
	}
	switch {
	case resp.StatusCode == http.StatusOK:
		return resp.Body, nil
	case resp.StatusCode >= 300 && resp.StatusCode < 400:
		loc, lerr := resp.Location()
		_ = resp.Body.Close()
		if lerr != nil {
			return nil, fmt.Errorf("artifact file redirect without a usable Location: %w", lerr)
		}
		return s.fetchObject(ctx, loc.String())
	default:
		if err := apiclient.CheckResponse(resp); err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("artifact file: unexpected status %d", resp.StatusCode)
	}
}

// fetchObject downloads signedURL, an object-store URL, with a client that
// carries no credential and follows no further redirect. Only https is
// followed, unless the hub itself is reached over plain http (a local
// development hub), matching fetchRedirect's contract.
func (s *artifactService) fetchObject(ctx context.Context, signedURL string) (io.ReadCloser, error) {
	return s.c.fetchObject(ctx, signedURL, s.objectClient)
}

// fetchObject downloads signedURL, an object-store URL, with a client that
// carries no credential and follows no further redirect. Only https is
// followed, unless the hub itself is reached over plain http (a local
// development hub), matching fetchRedirect's contract.
func (c *client) fetchObject(ctx context.Context, signedURL string, customClient *http.Client) (io.ReadCloser, error) {
	u, err := url.Parse(signedURL)
	allowHTTP := strings.HasPrefix(c.transport.BaseURL, "http://")
	if err != nil || (u.Scheme != "https" && (u.Scheme != "http" || !allowHTTP)) || u.Host == "" {
		return nil, errArtifactRedirect
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("create object request: %w", err)
	}
	hc := customClient
	if hc == nil {
		// No whole-exchange timeout: the caller's context bounds it.
		// An object-store URL follows no further redirect.
		hc = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	} else {
		// Ensure the custom client also does not follow subsequent redirects.
		clientCopy := *hc
		clientCopy.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		hc = &clientCopy
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch artifact object: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("fetch artifact object: unexpected status %s", resp.Status)
	}
	return resp.Body, nil
}

func artifactPath(id string) string { return "/api/v1/artifacts/" + url.PathEscape(id) }

type combinedReadCloser struct {
	io.Reader
	io.Closer
}

func artifactNoBodyGetBody() (io.ReadCloser, error) {
	return http.NoBody, nil
}

// applyArtifactBodySize configures req.ContentLength from size and converts
// verified empty bodies to http.NoBody so net/http sends Content-Length: 0 on
// the wire instead of falling back to Transfer-Encoding: chunked (which Cloud
// Run's GFE rejects with HTTP 411).
//
// When size == 0 with a non-nil body whose length was not inferred by
// http.NewRequestWithContext (for example, an empty *os.File or io.NopCloser),
// it checks for EOF before replacing the body so a caller that left Size unset
// on a non-empty reader never loses bytes. When size < 0 (unknown length), a
// regular 0-byte *os.File is still normalized to http.NoBody via Stat without
// blocking, while opaque unknown-length streams clamp req.ContentLength to -1
// (never forwarding invalid values < -1) without issuing a blocking read.
func applyArtifactBodySize(req *http.Request, size int64) error {
	if size > 0 {
		req.ContentLength = size
		return nil
	}
	if size < 0 {
		if req.Body == nil || req.Body == http.NoBody {
			req.Body = http.NoBody
			req.ContentLength = 0
			req.TransferEncoding = nil
			req.GetBody = artifactNoBodyGetBody
			return nil
		}
		if f, ok := req.Body.(*os.File); ok {
			if fi, err := f.Stat(); err == nil && fi.Mode().IsRegular() && fi.Size() == 0 {
				_ = f.Close()
				req.Body = http.NoBody
				req.ContentLength = 0
				req.TransferEncoding = nil
				req.GetBody = artifactNoBodyGetBody
				return nil
			}
		}
		if req.ContentLength == 0 {
			req.ContentLength = -1
		}
		return nil
	}
	// size == 0
	if req.ContentLength > 0 {
		return nil
	}
	if req.Body == nil || req.Body == http.NoBody {
		req.Body = http.NoBody
		req.ContentLength = 0
		req.TransferEncoding = nil
		req.GetBody = artifactNoBodyGetBody
		return nil
	}
	var peek [1]byte
	n, err := io.ReadAtLeast(req.Body, peek[:], 1)
	if errors.Is(err, io.EOF) && n == 0 {
		_ = req.Body.Close()
		req.Body = http.NoBody
		req.ContentLength = 0
		req.TransferEncoding = nil
		req.GetBody = artifactNoBodyGetBody
		return nil
	}
	if err != nil {
		_ = req.Body.Close()
		return err
	}
	req.Body = combinedReadCloser{
		Reader: io.MultiReader(bytes.NewReader(peek[:n]), req.Body),
		Closer: req.Body,
	}
	return nil
}

// longTransport is the client's transport without its whole-exchange
// timeout. Publishing, uploading, finalizing and reading file bytes can
// legitimately take longer than that timeout (large files, or the hub
// fetching a markdown entry's remote images before it answers), so these
// calls are bounded by the caller's context instead. A publish that timed
// out on the client while the hub completed it would invite a retry that
// creates a second artifact or version.
func (s *artifactService) longTransport() *apiclient.Transport {
	return s.c.longTransport()
}

func (c *client) longTransport() *apiclient.Transport {
	t := *c.transport
	hc := http.Client{}
	if t.HTTPClient != nil {
		hc = *t.HTTPClient
	}
	hc.Timeout = 0
	t.HTTPClient = &hc
	return &t
}

// CreateVersion implements ArtifactService. It is sent once, never retried,
// because a replay would start a second version.
func (s *artifactService) CreateVersion(ctx context.Context, id string, req *CreateVersionRequest) (*PendingVersionResponse, error) {
	p := "/api/v1/artifacts"
	if id != "" {
		p = artifactPath(id) + "/versions"
	}
	resp, err := s.longTransport().PostNoRetry(ctx, p, req, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[PendingVersionResponse](resp)
}

// UploadFile implements ArtifactService.
func (s *artifactService) UploadFile(ctx context.Context, id string, seq int, filePath string, content io.Reader, size int64, sha256 string) error {
	p := artifactPath(id) + "/versions/" + strconv.Itoa(seq) + "/files/" + escapePathSegments(filePath)
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, s.c.transport.BaseURL+p, content)
	if err != nil {
		return fmt.Errorf("create upload request: %w", err)
	}
	if err := applyArtifactBodySize(req, size); err != nil {
		return fmt.Errorf("prepare upload body: %w", err)
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	if sha256 != "" {
		req.Header.Set("X-Content-SHA256", sha256)
	}
	resp, err := s.longTransport().DoNoRetry(ctx, req)
	if err != nil {
		return err
	}
	return apiclient.CheckResponse(resp)
}

// FinalizeVersion implements ArtifactService.
func (s *artifactService) FinalizeVersion(ctx context.Context, id string, seq int) (*ArtifactResponse, error) {
	resp, err := s.longTransport().PostNoRetry(ctx, artifactPath(id)+"/versions/"+strconv.Itoa(seq)+"/finalize", nil, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[ArtifactResponse](resp)
}

// FinalizeReview implements ArtifactService.
func (s *artifactService) FinalizeReview(ctx context.Context, id string, seq, base int) (*ArtifactResponse, error) {
	resp, err := s.longTransport().PostNoRetry(ctx, artifactPath(id)+"/versions/"+strconv.Itoa(seq)+"/finalize",
		map[string]int{"base": base}, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[ArtifactResponse](resp)
}

// ListVersions implements ArtifactService.
func (s *artifactService) ListVersions(ctx context.Context, id string) ([]ArtifactVersion, error) {
	versions, _, err := s.ListVersionHistory(ctx, id)
	return versions, err
}

// ListVersionHistory implements ArtifactService.
func (s *artifactService) ListVersionHistory(ctx context.Context, id string) ([]ArtifactVersion, []ArtifactDiscardedVersion, error) {
	var all []ArtifactVersion
	var discarded []ArtifactDiscardedVersion
	before := 0
	for {
		p := artifactPath(id) + "/versions"
		if before > 0 {
			p += "?before=" + strconv.Itoa(before)
		}
		resp, err := s.c.get(ctx, p, nil)
		if err != nil {
			return nil, nil, err
		}
		page, err := apiclient.DecodeRequired[struct {
			Versions   []ArtifactVersion          `json:"versions"`
			Discarded  []ArtifactDiscardedVersion `json:"discarded"`
			NextBefore int                        `json:"nextBefore"`
		}](resp)
		if err != nil {
			return nil, nil, err
		}
		all = append(all, page.Versions...)
		discarded = append(discarded, page.Discarded...)
		if page.NextBefore <= 0 || (before > 0 && page.NextBefore >= before) {
			return all, discarded, nil
		}
		before = page.NextBefore
	}
}

// GetVersion implements ArtifactService.
func (s *artifactService) GetVersion(ctx context.Context, id string, seq int) (*ArtifactResponse, error) {
	resp, err := s.c.get(ctx, artifactPath(id)+"/versions/"+strconv.Itoa(seq), nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[ArtifactResponse](resp)
}

// CreateLink implements ArtifactService. It is sent once, never retried,
// because a replay would create a second link.
func (s *artifactService) CreateLink(ctx context.Context, id string, ttlHours int) (*ArtifactLinkCreated, error) {
	body := map[string]int{}
	if ttlHours > 0 {
		body["ttlHours"] = ttlHours
	}
	resp, err := s.c.postNoRetry(ctx, artifactPath(id)+"/links", body, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[ArtifactLinkCreated](resp)
}

// ListLinks implements ArtifactService.
func (s *artifactService) ListLinks(ctx context.Context, id string) ([]ArtifactLink, error) {
	resp, err := s.c.get(ctx, artifactPath(id)+"/links", nil)
	if err != nil {
		return nil, err
	}
	out, err := apiclient.DecodeRequired[struct {
		Links []ArtifactLink `json:"links"`
	}](resp)
	if err != nil {
		return nil, err
	}
	return out.Links, nil
}

// RevokeLink implements ArtifactService.
func (s *artifactService) RevokeLink(ctx context.Context, id, linkID string) error {
	resp, err := s.c.delete(ctx, artifactPath(id)+"/links/"+url.PathEscape(linkID), nil)
	if err != nil {
		return err
	}
	return apiclient.CheckResponse(resp)
}

// Delete implements ArtifactService.
func (s *artifactService) Delete(ctx context.Context, id string) error {
	resp, err := s.c.delete(ctx, artifactPath(id), nil)
	if err != nil {
		return err
	}
	return apiclient.CheckResponse(resp)
}

// MintView implements ArtifactService. It is sent once, never retried:
// each call mints a new capability.
func (s *artifactService) MintView(ctx context.Context, id string, seq int) (*ArtifactView, error) {
	resp, err := s.c.postNoRetry(ctx, artifactPath(id)+"/versions/"+strconv.Itoa(seq)+"/view", nil, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[ArtifactView](resp)
}

// ListGrants implements ArtifactService.
func (s *artifactService) ListGrants(ctx context.Context, id string) (*ArtifactGrantList, error) {
	resp, err := s.c.get(ctx, artifactPath(id)+"/grants", nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[ArtifactGrantList](resp)
}

// PutGrant implements ArtifactService. Adding or changing a grant is
// idempotent for the same subject and permission, but it is sent once, as
// the other mutating artifact calls are.
func (s *artifactService) PutGrant(ctx context.Context, id string, req *ArtifactGrantRequest) (*ArtifactGrantResult, error) {
	resp, err := s.c.postNoRetry(ctx, artifactPath(id)+"/grants", req, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[ArtifactGrantResult](resp)
}

// DeleteGrant implements ArtifactService.
func (s *artifactService) DeleteGrant(ctx context.Context, id, grantID string) error {
	resp, err := s.c.delete(ctx, artifactPath(id)+"/grants/"+url.PathEscape(grantID), nil)
	if err != nil {
		return err
	}
	return apiclient.CheckResponse(resp)
}

// Transfer implements ArtifactService. Sent once without retries.
func (s *artifactService) Transfer(ctx context.Context, id string, req *ArtifactTransferRequest) (*ArtifactTransferResponse, error) {
	resp, err := s.c.postNoRetry(ctx, artifactPath(id)+"/transfer", req, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[ArtifactTransferResponse](resp)
}

// TransferTargets implements ArtifactService.
func (s *artifactService) TransferTargets(ctx context.Context, id string) (*ArtifactTransferTargetsResponse, error) {
	resp, err := s.c.get(ctx, artifactPath(id)+"/transfer-targets", nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[ArtifactTransferTargetsResponse](resp)
}

// RequestReview implements ArtifactService.
func (s *artifactService) RequestReview(ctx context.Context, id string, req *ArtifactReviewRequestsInput) (*ArtifactReviewRequestsResponse, error) {
	resp, err := s.c.postNoRetry(ctx, artifactPath(id)+"/review-requests", req, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[ArtifactReviewRequestsResponse](resp)
}

// ListReviewRequests implements ArtifactService.
func (s *artifactService) ListReviewRequests(ctx context.Context, id string) (*ArtifactListReviewRequestsResponse, error) {
	resp, err := s.c.transport.Get(ctx, artifactPath(id)+"/review-requests", nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[ArtifactListReviewRequestsResponse](resp)
}

// WithdrawReviewRequest implements ArtifactService.
func (s *artifactService) WithdrawReviewRequest(ctx context.Context, id, requestID string) (*ArtifactWithdrawReviewRequestResponse, error) {
	resp, err := s.c.postNoRetry(ctx, artifactPath(id)+"/review-requests/"+url.PathEscape(requestID)+"/withdraw", nil, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[ArtifactWithdrawReviewRequestResponse](resp)
}

// DismissReviewRequest implements ArtifactService.
func (s *artifactService) DismissReviewRequest(ctx context.Context, id, note string) (*ArtifactDismissReviewRequestResponse, error) {
	body := struct {
		Note string `json:"note,omitempty"`
	}{Note: note}
	resp, err := s.c.postNoRetry(ctx, artifactPath(id)+"/review-request/dismiss", body, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[ArtifactDismissReviewRequestResponse](resp)
}

// ArtifactReviewDraftListResponse is the response of ListReviewDrafts
// (GET /api/v1/artifacts/review-drafts).
type ArtifactReviewDraftListResponse struct {
	Drafts []ArtifactReviewDraftListItem `json:"drafts"`
}

// ArtifactReviewDraftListItem is one metadata-only entry in
// ArtifactReviewDraftListResponse.
type ArtifactReviewDraftListItem struct {
	ArtifactID string    `json:"artifactId"`
	Title      string    `json:"title,omitempty"`
	ScopeRef   string    `json:"scopeRef,omitempty"`
	CurrentSeq int       `json:"currentSeq"`
	Rev        int       `json:"rev"`
	Base       int       `json:"base"`
	Entry      string    `json:"entry"`
	HasCarried bool      `json:"hasCarried,omitempty"`
	SavedAt    time.Time `json:"savedAt"`
	CreatedAt  time.Time `json:"createdAt"`
}

// ArtifactReviewDraftResponse is the response of GetReviewDraft
// (GET /api/v1/artifacts/{id}/review-draft).
type ArtifactReviewDraftResponse struct {
	Draft      *ArtifactReviewDraft `json:"draft"`
	CurrentSeq int                  `json:"currentSeq"`
}

// ArtifactReviewDraft is the caller's saved review draft for one artifact.
type ArtifactReviewDraft struct {
	Rev       int                         `json:"rev"`
	Base      int                         `json:"base"`
	Entry     string                      `json:"entry"`
	Body      string                      `json:"body"`
	Note      string                      `json:"note"`
	Carried   *ArtifactCarriedReviewDraft `json:"carried"`
	SavedAt   time.Time                   `json:"savedAt"`
	CreatedAt time.Time                   `json:"createdAt"`
}

// ArtifactCarriedReviewDraft holds read-only earlier review text kept when a
// draft was moved from an older base version.
type ArtifactCarriedReviewDraft struct {
	Base int    `json:"base"`
	Body string `json:"body"`
}

// ListReviewDrafts implements ArtifactService.
func (s *artifactService) ListReviewDrafts(ctx context.Context) (*ArtifactReviewDraftListResponse, error) {
	resp, err := s.c.get(ctx, "/api/v1/artifacts/review-drafts", nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[ArtifactReviewDraftListResponse](resp)
}

// GetReviewDraft implements ArtifactService.
func (s *artifactService) GetReviewDraft(ctx context.Context, id string) (*ArtifactReviewDraftResponse, error) {
	resp, err := s.c.get(ctx, artifactPath(id)+"/review-draft", nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[ArtifactReviewDraftResponse](resp)
}

// DeleteReviewDraft implements ArtifactService.
func (s *artifactService) DeleteReviewDraft(ctx context.Context, id string, expectRev int) error {
	p := artifactPath(id) + "/review-draft"
	if expectRev > 0 {
		p += "?rev=" + strconv.Itoa(expectRev)
	}
	resp, err := s.c.delete(ctx, p, nil)
	if err != nil {
		return err
	}
	return apiclient.CheckResponse(resp)
}

// AttachmentsBackfillRequest is the request body for
// POST /api/v1/admin/attachments/backfill (ptone/scion#4600).
type AttachmentsBackfillRequest struct {
	DryRun    bool `json:"dry_run"`
	BatchSize int  `json:"batch_size,omitempty"`
}

// AttachmentsBackfillItemError reports one per-attachment or per-link error
// encountered during backfill without aborting the run.
type AttachmentsBackfillItemError struct {
	AttachmentID string `json:"attachment_id"`
	MessageID    string `json:"message_id,omitempty"`
	Error        string `json:"error"`
}

// AttachmentsBackfillResult summarizes one run (or dry-run) of the legacy
// chat attachment backfill into the artifact service (ptone/scion#4600).
type AttachmentsBackfillResult struct {
	DryRun                 bool                           `json:"dry_run"`
	AttachmentsScanned     int                            `json:"attachments_scanned"`
	AttachmentsBackfilled  int                            `json:"attachments_backfilled"`
	MessagesLinked         int                            `json:"messages_linked"`
	ArtifactsCreated       int                            `json:"artifacts_created"`
	Bytes                  int64                          `json:"bytes"`
	AlreadyBackfilled      int                            `json:"already_backfilled"`
	Skipped                int                            `json:"skipped"`
	SkippedUnlinkedStale   int                            `json:"skipped_unlinked_stale"`
	SkippedUnlinkedRecent  int                            `json:"skipped_unlinked_recent"`
	SkippedMissing         int                            `json:"skipped_missing"`
	SkippedDeletedMessages int                            `json:"skipped_deleted_messages"`
	Failed                 int                            `json:"failed"`
	Errors                 []AttachmentsBackfillItemError `json:"errors,omitempty"`
}

// BackfillAttachments implements ArtifactService.
func (s *artifactService) BackfillAttachments(ctx context.Context, req *AttachmentsBackfillRequest) (*AttachmentsBackfillResult, error) {
	if req == nil {
		req = &AttachmentsBackfillRequest{}
	}
	resp, err := s.c.post(ctx, "/api/v1/admin/attachments/backfill", req, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[AttachmentsBackfillResult](resp)
}
