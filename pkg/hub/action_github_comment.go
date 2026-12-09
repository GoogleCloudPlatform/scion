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
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/githubapp"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/hubfire"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/firepayload"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/permissions"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	githubtrigger "github.com/GoogleCloudPlatform/scion/pkg/hub/trigger/github"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger/source"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/triggertemplate"
	"github.com/GoogleCloudPlatform/scion/pkg/util/logging"
)

const (
	githubTriggerCommentPermission = "github_trigger.comment"

	// TriggerTemplateSlotGitHubCommentBody is the PhasePre template slot for
	// github.comment action bodies (§7.1).
	TriggerTemplateSlotGitHubCommentBody = firepayload.TriggerTemplateSlotGitHubCommentBody

	// TriggerTemplateSlotGitHubAckCommentBody is the PhasePost template slot for
	// dispatch_agent ackComment bodies (§7.1, §7.2).
	TriggerTemplateSlotGitHubAckCommentBody = "github.ackComment.body"

	githubCommentTargetEvent = githubtrigger.CommentTargetEvent

	githubCommentAuditEventType = "trigger.fire.github_comment"

	githubReviewCommentEventPrefix = githubtrigger.ReviewCommentEventPrefix

	unmatchedCommandRateWindow    = time.Minute
	unmatchedCommandBucketIdleTTL = 10 * time.Minute
	unmatchedCommandMaxEntries    = 10000
)

var (
	errGitHubCommentNotAssociated = errors.New("project does not have an authorized GitHub App association")
	errGitHubCommentInvalid       = githubtrigger.ErrInvalidCommentPayload
)

func init() {
	slots := []triggertemplate.Slot{
		{
			Name:     TriggerTemplateSlotGitHubCommentBody,
			Phase:    triggertemplate.PhasePre,
			MaxBytes: githubtrigger.MaxCommentBodyBytes,
			Accept:   githubtrigger.ValidateCommentBodyUTF8NoNUL,
			Frame:    false,
		},
		{
			Name:     TriggerTemplateSlotGitHubAckCommentBody,
			Phase:    triggertemplate.PhasePost,
			MaxBytes: githubtrigger.MaxCommentBodyBytes,
			Accept:   githubtrigger.ValidateCommentBodyUTF8NoNUL,
			Frame:    false,
		},
	}
	for _, slot := range slots {
		if err := triggertemplate.Register(slot); err != nil {
			panic(err)
		}
	}
}

// GitHubCommentActionPayload is an alias for githubtrigger.CommentActionPayload,
// the stored JSON payload for a github.comment trigger action (§7.1).
type GitHubCommentActionPayload = githubtrigger.CommentActionPayload

// newGitHubCommentFireAction constructs the generic providerFireAction adapter
// wrapping GitHub's source.ProviderAction (githubtrigger.CommentAction).
func (s *Server) newGitHubCommentFireAction() *providerFireAction {
	return &providerFireAction{
		srv:                    s,
		action:                 s.GitHubSourceCommentAction(),
		sourceKind:             store.TriggerSourceKindGitHub,
		permission:             githubTriggerCommentPermission,
		resourceType:           permissions.ResourceGitHubTrigger,
		authzAction:            Action(permissions.ActionComment),
		templateSlot:           TriggerTemplateSlotGitHubCommentBody,
		subjectToPreFireGuards: true,
		sanitizedReasons: []string{
			"invalid github.comment payload",
			"github comment refused",
			"github rate limited",
			"github comment failed",
			"github write not permitted",
			"github permission not permitted",
			"github association not authorized",
			"github app identity unknown",
			"github own app event",
			"stale event",
			"comment rate limited",
		},
		sanitizedFallback: "github comment failed",
		sourceEnabled: func(context.Context) bool {
			return s.githubTriggersEnabled()
		},
		validateProject: func(ctx context.Context, project *store.Project) error {
			authorized, err := s.hasAuthorizedGitHubAssociationCached(ctx, project)
			if err != nil {
				return err
			}
			if !authorized {
				return errGitHubCommentNotAssociated
			}
			return nil
		},
		extractBodySlot: func(rawPayload string) (string, []string, error) {
			var p GitHubCommentActionPayload
			if err := json.Unmarshal([]byte(rawPayload), &p); err != nil {
				return "", nil, err
			}
			return p.Body, p.UntrustedVars, nil
		},
		replaceRenderedBody: func(rawPayload, renderedBody string) (string, error) {
			var p GitHubCommentActionPayload
			if err := json.Unmarshal([]byte(rawPayload), &p); err != nil {
				return "", err
			}
			p.Body = renderedBody
			b, err := json.Marshal(p)
			if err != nil {
				return "", err
			}
			return string(b), nil
		},
		wrapPayloadErr: func(err error) error {
			if errors.Is(err, errGitHubCommentInvalid) {
				return err
			}
			return fmt.Errorf("%w: %v", errGitHubCommentInvalid, err)
		},
		validateEventTarget: func(ev *hubfire.FireEvent, rawPayload string) error {
			var p GitHubCommentActionPayload
			if err := json.Unmarshal([]byte(rawPayload), &p); err != nil {
				return err
			}
			_, err := extractGitHubCommentTarget(ev.Type, ev.Attributes, p.ReplyInThread)
			return err
		},
		resolveTarget: func(_ context.Context, project *store.Project) (source.Target, error) {
			return githubTargetFromStoredProject(project)
		},
		minter:            s.GitHubSourceIdentityMinter,
		allowRate:         s.AllowGitHubComment,
		isRateLimited:     func(err error) bool { return errors.Is(err, ErrGitHubCommentRateLimited) },
		rateLimitedReason: "comment rate limited",
		emitAudit: func(ctx context.Context, req hubfire.FireRequest, res source.ActionFireResult) {
			var eventID string
			if req.Event != nil {
				eventID = req.Event.ID
			}
			commentID, _ := strconv.ParseInt(res.ResultRef, 10, 64)
			number, _ := strconv.Atoi(res.Metadata["number"])
			emitGitHubCommentAudit(ctx, githubCommentAuditParams{
				ProjectID: req.ProjectID,
				TriggerID: req.Authority.DefinitionID,
				FireID:    req.Authority.FireID,
				EventID:   eventID,
				Repo:      res.Metadata["repo"],
				Number:    number,
				CommentID: commentID,
				HTMLURL:   res.Metadata["html_url"],
			})
		},
	}
}

// validateGitHubCommentReplyInThreadMatchTypes enforces §7.1: replyInThread is
// only valid when every match type is a pull_request_review_comment event.
func validateGitHubCommentReplyInThreadMatchTypes(replyInThread bool, matchTypes []string) error {
	if !replyInThread {
		return nil
	}
	if len(matchTypes) == 0 {
		return fmt.Errorf("%w: replyInThread requires match.types to contain only %s* event types", errGitHubCommentInvalid, githubReviewCommentEventPrefix)
	}
	for _, mt := range matchTypes {
		if !strings.HasPrefix(mt, githubReviewCommentEventPrefix) {
			return fmt.Errorf("%w: replyInThread is only supported with %s* match types (got %q)", errGitHubCommentInvalid, githubReviewCommentEventPrefix, mt)
		}
	}
	return nil
}

// githubBotSenderRefusal enforces the drain-time own-App guard (Stage 3 §5.7)
// and returns both the sanitized refusal and its structured audit reason:
//   - when performed_via_app_id matches the configured App ID, refuse as an
//     own-App event regardless of sender_type (matching ingress IsOwnAppActor);
//   - while the App's bot login is unknown (GET /app failed and
//     server.github_app.app_slug is unset), non-object-creating GitHub events
//     from Bot senders cannot be checked against <slug>[bot] at ingress, so
//     dispatch_agent and github.comment fires fail closed;
//   - once the App's bot login is known (via GET /app recovery or app_slug),
//     re-check queued events against <slug>[bot] so an App-authored event
//     enqueued during the unknown window is still refused on drain.
func (s *Server) githubBotSenderRefusal(ctx context.Context, ev *hubfire.FireEvent) (*FireRefusal, string) {
	if s == nil || ev == nil || ev.SourceKind != store.TriggerSourceKindGitHub {
		return nil, ""
	}
	if appID := s.githubAppConfiguredID(); appID > 0 {
		if rawAppID := strings.TrimSpace(ev.Attributes["performed_via_app_id"]); rawAppID != "" {
			if performedViaAppID, err := strconv.ParseInt(rawAppID, 10, 64); err == nil && performedViaAppID == appID {
				return &FireRefusal{Reason: "github own app event"}, "github_own_app_event"
			}
		}
	}
	senderType := strings.TrimSpace(ev.Attributes["sender_type"])
	if !strings.EqualFold(senderType, "Bot") {
		return nil, ""
	}
	botLogin := s.GitHubAppBotLogin(ctx)
	if botLogin == "" {
		return &FireRefusal{Reason: "github app identity unknown"}, "github_app_identity_unknown"
	}
	slug := strings.TrimSuffix(botLogin, "[bot]")
	if githubtrigger.IsOwnAppSender(senderType, ev.Attributes["sender"], slug) {
		return &FireRefusal{Reason: "github own app event"}, "github_own_app_event"
	}
	return nil, ""
}

// authorizeGitHubCommentFire verifies the frozen effect ceiling and live
// github_trigger.comment authorization for the recorded revision principal.
func (s *Server) authorizeGitHubCommentFire(
	ctx context.Context,
	projectID string,
	auth FireAuthority,
	identity Identity,
) error {
	return s.authorizeProviderFire(
		ctx,
		projectID,
		store.TriggerActionGitHubComment,
		githubTriggerCommentPermission,
		permissions.ResourceGitHubTrigger,
		Action(permissions.ActionComment),
		auth,
		identity,
	)
}

func extractGitHubCommentTarget(eventType string, attrs map[string]string, replyInThread bool) (githubtrigger.CommentTarget, error) {
	return githubtrigger.ExtractCommentTarget(eventType, attrs, replyInThread)
}

func buildGitHubCommentTemplateVars(ev *hubfire.FireEvent, project *store.Project) triggertemplate.Vars {
	return buildProviderActionTemplateVars(ev, project)
}

// postGitHubTriggerComment runs the shared §7.1 comment posting sequence:
// per-project rate bucket -> mint installation token ({issues: write, metadata: read})
// -> marker-idempotent post -> failure classification & project status update.
// Returns (comment, nil) on success or (nil, terminalOutcome) on refusal/skip/failure.
func (s *Server) postGitHubTriggerComment(
	ctx context.Context,
	project *store.Project,
	opts githubapp.PostCommentOptions,
) (*githubapp.IssueComment, *hubfire.FireOutcome) {
	if err := s.AllowGitHubComment(project.ID); err != nil {
		if errors.Is(err, ErrGitHubCommentRateLimited) {
			return nil, &hubfire.FireOutcome{
				Status: hubfire.FireStatusSkipped,
				Error:  "comment rate limited",
			}
		}
		return nil, &hubfire.FireOutcome{
			Status: hubfire.FireStatusFailed,
			Error:  "github comment failed",
		}
	}

	commentPerms := githubapp.TokenPermissions{
		Issues:   "write",
		Metadata: "read",
	}
	token, _, err := s.MintGitHubAppTokenWithPermissions(ctx, project, commentPerms)
	if err != nil {
		if res, handled := classifyGitHubCommentMintError(err); handled {
			return nil, &hubfire.FireOutcome{
				Status: hubfire.FireStatus(res.Status),
				Error:  res.Error,
			}
		}
		slog.WarnContext(ctx, "github.comment installation token mint failed",
			"project_id", project.ID,
			"fire_id", opts.FireID,
			"error", err)
		return nil, &hubfire.FireOutcome{
			Status: hubfire.FireStatusFailed,
			Error:  "github comment failed",
		}
	}

	comment, err := s.PostGitHubCommentIdempotent(ctx, token, opts)
	if err != nil {
		res := s.classifyGitHubCommentPostError(ctx, project.ID, opts.FireID, opts.Owner+"/"+opts.Repo, opts.IssueNumber, err)
		return nil, &hubfire.FireOutcome{
			Status: hubfire.FireStatus(res.Status),
			Error:  res.Error,
		}
	}
	return comment, nil
}

type githubCommentAuditParams struct {
	ProjectID        string
	TriggerID        string
	FireID           string
	EventID          string
	Repo             string
	Number           int
	CommentID        int64
	HTMLURL          string
	UnmatchedCommand bool
	ActorID          string
	ExecutorKind     string
	ExecutorID       string
}

// emitGitHubCommentAudit emits the content-free trigger.fire.github_comment
// audit record (§7.1, §8.3). Comment bodies are never logged or audited.
func isPayloadOutOfLineRenderErr(err error) bool {
	var re *triggertemplate.RenderError
	return errors.As(err, &re) && re.Reason == triggertemplate.ErrPayloadOutOfLine.Error()
}

func emitGitHubCommentAudit(ctx context.Context, p githubCommentAuditParams) {
	attrs := []slog.Attr{
		slog.String("event_type", githubCommentAuditEventType),
		slog.String("project", p.ProjectID),
		slog.String("project_id", p.ProjectID),
		slog.String("repo", p.Repo),
		slog.Int("number", p.Number),
		slog.Int64("comment_id", p.CommentID),
	}
	if p.TriggerID != "" {
		attrs = append(attrs, slog.String("trigger", p.TriggerID), slog.String("trigger_id", p.TriggerID))
	}
	if p.FireID != "" {
		attrs = append(attrs, slog.String("fire", p.FireID), slog.String("fire_id", p.FireID))
	}
	if p.EventID != "" {
		attrs = append(attrs, slog.String("event_id", p.EventID))
	}
	if p.HTMLURL != "" {
		attrs = append(attrs, slog.String("html_url", p.HTMLURL))
	}
	if p.UnmatchedCommand {
		attrs = append(attrs, slog.Bool("unmatched_command", true))
	}
	if p.ActorID != "" {
		attrs = append(attrs, slog.String("actor_id", p.ActorID))
	}
	if p.ExecutorKind != "" {
		attrs = append(attrs, slog.String("executor_kind", p.ExecutorKind))
	}
	if p.ExecutorID != "" {
		attrs = append(attrs, slog.String("executor_id", p.ExecutorID))
	}
	logging.Subsystem("hub.audit").LogAttrs(ctx, slog.LevelInfo, githubCommentAuditEventType, attrs...)
}

type unmatchedCommandKey struct {
	projectID string
	subject   string
}

// unmatchedCommandRateLimiter enforces 1 unmatched-command reply per minute
// per (project, subject) (§8.3). Its zero value is ready to use.
type unmatchedCommandRateLimiter struct {
	mu         sync.Mutex
	lastSent   map[unmatchedCommandKey]time.Time
	lastSweep  time.Time
	now        func() time.Time
	maxEntries int
}

func (l *unmatchedCommandRateLimiter) clock() time.Time {
	if l.now != nil {
		return l.now()
	}
	return timeNow()
}

func (l *unmatchedCommandRateLimiter) capLimit() int {
	if l.maxEntries > 0 {
		return l.maxEntries
	}
	return unmatchedCommandMaxEntries
}

func (l *unmatchedCommandRateLimiter) allow(projectID, subject string) bool {
	projectID = strings.TrimSpace(projectID)
	subject = strings.TrimSpace(subject)
	if projectID == "" || subject == "" {
		return false
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	now := l.clock()
	if l.lastSent == nil {
		l.lastSent = make(map[unmatchedCommandKey]time.Time)
		l.lastSweep = now
	}
	l.sweepLocked(now)

	key := unmatchedCommandKey{projectID: projectID, subject: subject}
	if prev, ok := l.lastSent[key]; ok && now.Sub(prev) < unmatchedCommandRateWindow {
		return false
	}
	l.lastSent[key] = now
	return true
}

func (l *unmatchedCommandRateLimiter) sweepLocked(now time.Time) {
	capLimit := l.capLimit()
	atCap := len(l.lastSent) >= capLimit
	if !atCap && now.Sub(l.lastSweep) < unmatchedCommandBucketIdleTTL {
		return
	}
	l.lastSweep = now

	for k, ts := range l.lastSent {
		if now.Sub(ts) >= unmatchedCommandBucketIdleTTL {
			delete(l.lastSent, k)
		}
	}
	if len(l.lastSent) < capLimit {
		return
	}

	keys := make([]unmatchedCommandKey, 0, len(l.lastSent))
	for k := range l.lastSent {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b unmatchedCommandKey) int {
		if c := l.lastSent[a].Compare(l.lastSent[b]); c != 0 {
			return c
		}
		if a.projectID != b.projectID {
			return strings.Compare(a.projectID, b.projectID)
		}
		return strings.Compare(a.subject, b.subject)
	})
	drop := len(keys) / 2
	if drop == 0 && len(keys) > 0 {
		drop = 1
	}
	for _, k := range keys[:drop] {
		delete(l.lastSent, k)
	}
}

// handleUnmatchedGitHubCommand implements Stage 3 §8.3: when a GitHub event in
// a project has attributes.command set, all candidate rules were evaluated with
// fire_count == 0 (no rule matched and no skipped/refused fires), and the
// project setting unmatched_command_reply is enabled, post one guidance comment
// as the hub through the shared comment path.
func (s *Server) handleUnmatchedGitHubCommand(ctx context.Context, ev *store.TriggerEvent, attempts int) {
	if s == nil || s.store == nil || ev == nil {
		return
	}
	if ev.SourceKind != store.TriggerSourceKindGitHub || !s.githubTriggersEnabled() {
		return
	}
	command := strings.TrimSpace(ev.Attributes["command"])
	if command == "" {
		return
	}
	// Never reply to bots (§8.3) or stale events (§4.4).
	if strings.EqualFold(strings.TrimSpace(ev.Attributes["sender_type"]), "Bot") {
		return
	}
	if ev.Attributes["stale"] == "true" {
		return
	}

	project, err := s.store.GetProject(ctx, ev.ProjectID)
	if err != nil || project == nil {
		return
	}
	replyEnabled, customText := readProjectGitHubTriggerSettings(project.Annotations)
	if !replyEnabled {
		return
	}

	target, err := extractGitHubCommentTarget(ev.Type, ev.Attributes, false)
	if err != nil {
		return
	}

	subject := strings.TrimSpace(ev.Subject)
	if subject == "" {
		subject = fmt.Sprintf("%s#%d", target.RepoFullName, target.Number)
	}
	if attempts <= 1 {
		if !s.unmatchedCommandLimiter.allow(project.ID, subject) {
			return
		}
	}

	projectName := project.Name
	if projectName == "" {
		projectName = project.ID
	}
	suffix := strings.TrimSpace(customText)
	if suffix == "" {
		suffix = "Available commands are listed in the project's Triggers page."
	}
	body := fmt.Sprintf("No automation in project **%s** handles `/%s` here. %s", projectName, command, suffix)

	if attempts <= 0 {
		attempts = 1
	}
	fireID := "unmatched-" + ev.ID
	comment, outcome := s.postGitHubTriggerComment(ctx, project, githubapp.PostCommentOptions{
		Owner:       target.Owner,
		Repo:        target.Repo,
		IssueNumber: target.Number,
		Body:        body,
		FireID:      fireID,
		Attempts:    attempts,
		Since:       ev.ReceivedAt,
	})
	if outcome != nil {
		slog.WarnContext(ctx, "unmatched GitHub command reply did not post",
			"project_id", project.ID,
			"event_id", ev.ID,
			"status", outcome.Status,
			"error", outcome.Error)
		return
	}

	actorID := ""
	if project.Annotations != nil {
		actorID = strings.TrimSpace(project.Annotations[AnnotationGitHubTriggersUpdatedBy])
	}
	emitGitHubCommentAudit(ctx, githubCommentAuditParams{
		ProjectID:        project.ID,
		FireID:           fireID,
		EventID:          ev.ID,
		Repo:             target.RepoFullName,
		Number:           target.Number,
		CommentID:        comment.ID,
		HTMLURL:          comment.HTMLURL,
		UnmatchedCommand: true,
		ActorID:          actorID,
		ExecutorKind:     trigger.ExecutorKindTriggerDrainer,
		ExecutorID:       trigger.ExecutorIDPrefixTriggerEvent + ev.ID,
	})
}

const githubAckCommentFailedAuditEventType = "trigger.fire.github_ack_comment_failed"

// parseGitHubAckCommentPayload validates the dispatch_agent ackComment
// payload structure and parses its body against the PhasePost
// github.ackComment.body slot (§7.1, §7.2). Untrusted-variable derivation or
// coverage checking is performed by the dispatch_agent caller.
func parseGitHubAckCommentPayload(ack *DispatchAgentAckComment) (*triggertemplate.Template, error) {
	if ack == nil {
		return nil, nil
	}
	if ack.Body == "" {
		return nil, &dispatchAgentValidationError{
			status:  http.StatusBadRequest,
			code:    ErrCodeValidationError,
			message: "action.ackComment.body is required when ackComment is set",
		}
	}
	if len(ack.Body) > githubtrigger.MaxCommentBodyBytes {
		return nil, &dispatchAgentValidationError{
			status:  http.StatusBadRequest,
			code:    ErrCodeValidationError,
			message: fmt.Sprintf("action.ackComment.body exceeds %d-byte limit", githubtrigger.MaxCommentBodyBytes),
		}
	}
	if err := githubtrigger.ValidateCommentBodyUTF8NoNUL(ack.Body); err != nil {
		return nil, &dispatchAgentValidationError{
			status:  http.StatusBadRequest,
			code:    ErrCodeValidationError,
			message: fmt.Sprintf("invalid action.ackComment.body: %v", err),
		}
	}
	tmpl, err := parseTemplateSlot(ack.Body, TriggerTemplateSlotGitHubAckCommentBody)
	if err != nil {
		return nil, err
	}
	return tmpl, nil
}

// postDispatchAgentAckComment renders and posts the post-fire GitHub
// acknowledgement comment for a fired dispatch_agent trigger through the shared
// github.comment code path (§7.1, §7.2, app-shaped-source-seams §2.1).
// Failures never alter the dispatch outcome and are recorded visibly via audit
// and slog without ever logging the comment body.
func (s *Server) postDispatchAgentAckComment(
	ctx context.Context,
	req hubfire.FireRequest,
	da *dispatchAgentAuthorized,
	agent *store.Agent,
) {
	if s == nil || req.Event == nil || da == nil || da.payload.AckComment == nil {
		return
	}
	var agentID, agentName string
	if agent != nil {
		agentID = agent.ID
		agentName = agent.Name
		if agentName == "" {
			agentName = agent.Slug
		}
	}

	metrics := serverTriggerMetrics{srv: s}
	recordAckFailure := func(status hubfire.FireStatus, reason string) {
		metrics.RecordProviderActionPost(store.TriggerActionGitHubComment, ProviderActionPostStatusAckFailed)
		slog.WarnContext(ctx, "dispatch_agent ackComment did not post",
			"project_id", req.ProjectID,
			"trigger_id", req.Authority.DefinitionID,
			"fire_id", req.Authority.FireID,
			"event_id", req.Event.ID,
			"agent_id", agentID,
			"status", status,
			"reason", reason)
		logging.Subsystem("hub.audit").LogAttrs(ctx, slog.LevelWarn, githubAckCommentFailedAuditEventType,
			slog.String("event_type", githubAckCommentFailedAuditEventType),
			slog.String("project", req.ProjectID),
			slog.String("project_id", req.ProjectID),
			slog.String("trigger", req.Authority.DefinitionID),
			slog.String("trigger_id", req.Authority.DefinitionID),
			slog.String("fire", req.Authority.FireID),
			slog.String("fire_id", req.Authority.FireID),
			slog.String("event_id", req.Event.ID),
			slog.String("agent_id", agentID),
			slog.String("status", string(status)),
			slog.String("reason", reason),
		)
	}

	if da.project == nil {
		recordAckFailure(hubfire.FireStatusFailed, "github comment failed")
		return
	}
	if authErr := s.authorizeGitHubCommentFire(ctx, req.ProjectID, da.auth, da.identity); authErr != nil {
		slog.WarnContext(ctx, "dispatch_agent ackComment refused at authorization",
			"fire_id", req.Authority.FireID,
			"trigger_id", req.Authority.DefinitionID,
			"project_id", req.ProjectID,
			"principal_kind", da.auth.PrincipalKind,
			"principal_id", da.auth.PrincipalID,
			"authorization_revision", da.auth.Revision,
			"error", authErr)
		recordAckFailure(hubfire.FireStatusRefused, "github.comment refused")
		return
	}

	postVars := triggertemplate.MapVars{
		"result.agent_id":   agentID,
		"result.agent_name": agentName,
		"result.agent_url":  s.AgentWebURL(agentID),
		"result.fire_id":    req.Authority.FireID,
	}
	vars := triggertemplate.ChainVars(postVars, buildGitHubCommentTemplateVars(req.Event, da.project))

	tmpl, err := triggertemplate.ValidateSlot(da.payload.AckComment.Body, TriggerTemplateSlotGitHubAckCommentBody, da.payload.UntrustedVars)
	if err != nil {
		recordAckFailure(hubfire.FireStatusRefused, "invalid ackComment template")
		return
	}
	renderedBody, _, renderErr := tmpl.Render(vars, da.payload.UntrustedVars)
	if renderErr != nil {
		if isPayloadOutOfLineRenderErr(renderErr) {
			recordAckFailure(hubfire.FireStatusRefused, triggertemplate.ErrPayloadOutOfLine.Error())
			return
		}
		recordAckFailure(hubfire.FireStatusRefused, "ackComment render failed")
		return
	}

	if _, err := extractGitHubCommentTarget(req.Event.Type, req.Event.Attributes, false); err != nil {
		recordAckFailure(hubfire.FireStatusFailed, "github comment failed")
		return
	}

	if err := s.AllowGitHubComment(da.project.ID); err != nil {
		if errors.Is(err, ErrGitHubCommentRateLimited) {
			recordAckFailure(hubfire.FireStatusSkipped, "comment rate limited")
			return
		}
		recordAckFailure(hubfire.FireStatusFailed, "github comment failed")
		return
	}

	storedTarget, err := githubTargetFromStoredProject(da.project)
	if err != nil {
		recordAckFailure(hubfire.FireStatusFailed, "github comment failed")
		return
	}

	renderedPayload, err := json.Marshal(GitHubCommentActionPayload{
		Body:   renderedBody,
		Target: githubCommentTargetEvent,
	})
	if err != nil {
		recordAckFailure(hubfire.FireStatusFailed, "github comment failed")
		return
	}

	attempts := req.Attempts
	if attempts <= 0 {
		attempts = 1
	}

	ackFireID := req.Authority.FireID + ":ack"
	res, fireErr := s.GitHubSourceCommentAction().Fire(ctx, source.ActionFireRequest{
		ProjectID: req.ProjectID,
		TriggerID: req.Authority.DefinitionID,
		FireID:    ackFireID,
		Payload:   string(renderedPayload),
		Event:     fireEventToSourceEvent(req.Event),
		Target:    storedTarget,
		Attempts:  attempts,
		Minter:    s.GitHubSourceIdentityMinter(),
	})
	if fireErr != nil || res.Status != "fired" {
		st := hubfire.FireStatusFailed
		if res.Status == "refused" {
			st = hubfire.FireStatusRefused
		}
		reason := res.Error
		if reason == "" {
			reason = "github comment failed"
		}
		recordAckFailure(st, reason)
		return
	}

	metrics.RecordProviderActionPost(store.TriggerActionGitHubComment, ProviderActionPostStatusAckPosted)
	commentID, _ := strconv.ParseInt(res.ResultRef, 10, 64)
	number, _ := strconv.Atoi(res.Metadata["number"])
	emitGitHubCommentAudit(ctx, githubCommentAuditParams{
		ProjectID: req.ProjectID,
		TriggerID: req.Authority.DefinitionID,
		FireID:    req.Authority.FireID,
		EventID:   req.Event.ID,
		Repo:      res.Metadata["repo"],
		Number:    number,
		CommentID: commentID,
		HTMLURL:   res.Metadata["html_url"],
	})
}

func (s *Server) authorizeGitHubCommentAuthoringPermission(
	w http.ResponseWriter,
	r *http.Request,
	projectID string,
) bool {
	ctx := r.Context()
	identity := GetIdentityFromContext(ctx)
	if identity == nil {
		Unauthorized(w)
		return false
	}
	res := Resource{
		Type:       permissions.ResourceGitHubTrigger,
		ID:         projectID,
		ParentType: permissions.ResourceProject,
		ParentID:   projectID,
	}
	switch identity.Type() {
	case "user", "dev", "federated_user":
		userIdent, ok := identity.(UserIdentity)
		if !ok || s.authzService == nil {
			writeForbidden(w, "You don't have permission to post GitHub comments through triggers in this project")
			return false
		}
		decision := s.authzService.Decide(ctx, AuthzRequest{
			Principal:  principalContextForIdentity(userIdent),
			Credential: credentialContextForIdentity(userIdent),
			Resource:   res,
			Action:     Action(permissions.ActionComment),
			Permission: githubTriggerCommentPermission,
		})
		if !decision.Allowed {
			logAuthzDenial(r, identity, res, Action(permissions.ActionComment), decision.Reason)
			writeForbidden(w, "You don't have permission to post GitHub comments through triggers in this project")
			return false
		}
		return true

	case "agent":
		// Design rev 1.12 §8.1: in Stage 3, github_trigger.comment has no agent
		// scope, so agents cannot author github.comment triggers or ackComment.
		logAuthzDenial(r, identity, res, Action(permissions.ActionComment), "agent callers cannot author github.comment triggers or ackComment")
		writeForbidden(w, "Agent callers cannot author github.comment triggers or ackComment")
		return false

	default:
		logAuthzDenial(r, identity, res, Action(permissions.ActionComment), "identity type may not author github.comment triggers")
		writeForbidden(w, "")
		return false
	}
}

// authorizeTriggerGitHubCommentAuthoring enforces Stage 3 §7.1 / §8.1 authoring
// checks for a github.comment trigger action: source must be github, caller must
// hold github_trigger.comment (users via authz policy + UAT scope/boundary;
// agents via AgentRoleFull + delegation ceiling), replyInThread requires
// pull_request_review_comment match types, and githubCommentAction.Validate
// compiles and bounds the template and checks the project's GitHub association.
func (s *Server) authorizeTriggerGitHubCommentAuthoring(
	w http.ResponseWriter,
	r *http.Request,
	projectID string,
	sourceKind string,
	matchTypes []string,
	spec *TriggerActionSpec,
) (string, bool) {
	ctx := r.Context()
	identity := GetIdentityFromContext(ctx)
	if identity == nil {
		Unauthorized(w)
		return "", false
	}
	if sourceKind != store.TriggerSourceKindGitHub {
		ValidationError(w, "github.comment action requires a github trigger source", nil)
		return "", false
	}
	if !s.authorizeGitHubCommentAuthoringPermission(w, r, projectID) {
		return "", false
	}

	if err := validateGitHubCommentReplyInThreadMatchTypes(spec.ReplyInThread, matchTypes); err != nil {
		ValidationError(w, err.Error(), nil)
		return "", false
	}

	raw, err := json.Marshal(GitHubCommentActionPayload{
		Body:          spec.Body,
		Target:        spec.Target,
		ReplyInThread: spec.ReplyInThread,
		UntrustedVars: spec.UntrustedVars,
	})
	if err != nil {
		InternalError(w)
		return "", false
	}

	action := s.newGitHubCommentFireAction()
	normalized, err := action.Validate(ctx, identity, projectID, string(raw))
	if err != nil {
		switch {
		case errors.Is(err, errGitHubCommentNotAssociated):
			writeError(w, http.StatusConflict, ErrCodeGitHubNotAssociated,
				"project does not have an authorized GitHub App association", nil)
		case errors.Is(err, errGitHubCommentInvalid):
			ValidationError(w, err.Error(), nil)
		case errors.Is(err, store.ErrNotFound), errors.Is(err, store.ErrInvalidInput):
			NotFound(w, "Project")
		default:
			writeErrorFromErr(w, err, "")
		}
		return "", false
	}
	return normalized, true
}
