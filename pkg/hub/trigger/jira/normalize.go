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

package jira

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger/source"
)

// Compile-time assertion that EventNormalizer implements source.Normalizer.
var _ source.Normalizer = (*EventNormalizer)(nil)

// ParseEnvelope decodes the top-level Jira webhook envelope (webhookEvent and
// timestamp in milliseconds) and checks freshness against now.
//
// Errors:
//   - ErrMissingClock when now is zero
//   - ErrInvalidPayload when body is not a single valid UTF-8 JSON object
//   - ErrMissingWebhookEvent when webhookEvent is absent or blank
//   - ErrMissingTimestamp when timestamp is absent or not a positive integer
//   - ErrTimestampTooOld (wraps ErrStaleTimestamp) when now - timestamp > 6h
//   - ErrTimestampTooFarInFuture (wraps ErrStaleTimestamp) when timestamp - now > 5m
//
// Unsupported webhookEvent names do NOT return an error; Envelope.Supported is
// false so callers can answer HTTP 202 ignored.
func ParseEnvelope(body []byte, now time.Time) (Envelope, error) {
	if now.IsZero() {
		return Envelope{}, ErrMissingClock
	}
	root, err := decodeJSONObject(body)
	if err != nil {
		return Envelope{}, err
	}
	return parseEnvelopeFromMap(root, now)
}

// CheckFreshness validates that a Jira millisecond timestamp falls within
// [now - MaxPastAge, now + MaxFutureSkew]. Exact boundary values are accepted.
func CheckFreshness(timestampMs int64, now time.Time) error {
	if now.IsZero() {
		return ErrMissingClock
	}
	if timestampMs <= 0 {
		return ErrMissingTimestamp
	}
	eventTime := time.UnixMilli(timestampMs).UTC()
	nowUTC := now.UTC()
	if nowUTC.Sub(eventTime) > MaxPastAge {
		return ErrTimestampTooOld
	}
	if eventTime.Sub(nowUTC) > MaxFutureSkew {
		return ErrTimestampTooFarInFuture
	}
	return nil
}

func parseEnvelopeFromMap(root map[string]any, now time.Time) (Envelope, error) {
	webhookEvent, ok := root["webhookEvent"].(string)
	webhookEvent = strings.TrimSpace(webhookEvent)
	if !ok || webhookEvent == "" {
		return Envelope{}, ErrMissingWebhookEvent
	}

	tsMs, ok := parsePositiveInt64(root["timestamp"])
	if !ok {
		return Envelope{}, ErrMissingTimestamp
	}
	if err := CheckFreshness(tsMs, now); err != nil {
		return Envelope{}, err
	}

	return Envelope{
		WebhookEvent: webhookEvent,
		TimestampMs:  tsMs,
		OccurredAt:   time.UnixMilli(tsMs).UTC(),
		Supported:    IsSupportedEvent(webhookEvent),
	}, nil
}

// Normalize parses, validates freshness and site host, and normalises a Jira
// Cloud webhook JSON body into a provider-neutral source.Event wrapped in Result.
//
// Unsupported events return Result{Handled: false, IgnoredReason:
// IgnoreReasonUnsupportedEvent} with nil error. Site host mismatches against
// opts.ExpectedSiteHost return Result{Handled: false, IgnoredReason:
// IgnoreReasonSiteMismatch} with nil error.
func Normalize(body []byte, opts Options) (Result, error) {
	if opts.Now.IsZero() {
		return Result{}, ErrMissingClock
	}
	root, err := decodeJSONObject(body)
	if err != nil {
		return Result{}, err
	}
	env, err := parseEnvelopeFromMap(root, opts.Now)
	if err != nil {
		return Result{}, err
	}

	eventType, action, supported := canonicalEventType(env.WebhookEvent)
	if !supported {
		return Result{
			Handled:       false,
			IgnoredReason: IgnoreReasonUnsupportedEvent,
			WebhookEvent:  env.WebhookEvent,
			Event: source.Event{
				Handled:    false,
				SourceKind: SourceKind,
				SourceID:   opts.CloudID,
				OccurredAt: env.OccurredAt,
				ReceivedAt: opts.Now.UTC(),
			},
		}, nil
	}

	issueMap, _ := root["issue"].(map[string]any)
	issueSelf := strings.TrimSpace(mapString(issueMap, "self"))
	siteHost := extractHostFromURL(issueSelf)

	if expected := normalizeHost(opts.ExpectedSiteHost); expected != "" {
		if siteHost == "" || !strings.EqualFold(siteHost, expected) {
			return Result{
				Handled:       false,
				IgnoredReason: IgnoreReasonSiteMismatch,
				WebhookEvent:  env.WebhookEvent,
				SiteHost:      siteHost,
				Event: source.Event{
					Handled:    false,
					SourceKind: SourceKind,
					SourceID:   opts.CloudID,
					OccurredAt: env.OccurredAt,
					ReceivedAt: opts.Now.UTC(),
				},
			}, nil
		}
	}

	issueID := strings.TrimSpace(mapString(issueMap, "id"))
	if issueID == "" {
		return Result{}, ErrMissingIssueID
	}
	issueKey := strings.TrimSpace(mapString(issueMap, "key"))

	fieldsMap, _ := issueMap["fields"].(map[string]any)

	// Routing key: issue.fields.project.id / .key with fallback to issue.key prefix.
	var (
		projectID              string
		projectKey             string
		projectName            string
		projectNeedsResolution bool
	)
	if projMap, ok := fieldsMap["project"].(map[string]any); ok && projMap != nil {
		projectID = strings.TrimSpace(mapString(projMap, "id"))
		projectKey = strings.TrimSpace(mapString(projMap, "key"))
		projectName = strings.TrimSpace(mapString(projMap, "name"))
	}
	if projectKey == "" {
		projectKey = issueKeyPrefix(issueKey)
	}
	if projectID == "" {
		projectNeedsResolution = true
	}

	// Issue fields.
	statusMap, _ := fieldsMap["status"].(map[string]any)
	statusName := strings.TrimSpace(mapString(statusMap, "name"))
	statusID := strings.TrimSpace(mapString(statusMap, "id"))

	issueTypeMap, _ := fieldsMap["issuetype"].(map[string]any)
	issueTypeName := strings.TrimSpace(mapString(issueTypeMap, "name"))
	issueTypeID := strings.TrimSpace(mapString(issueTypeMap, "id"))

	priorityMap, _ := fieldsMap["priority"].(map[string]any)
	priorityName := strings.TrimSpace(mapString(priorityMap, "name"))
	priorityID := strings.TrimSpace(mapString(priorityMap, "id"))

	assignee := parseUser(fieldsMap["assignee"])
	reporter := parseUser(fieldsMap["reporter"])

	rawSummary := strings.TrimSpace(normalizeNewlines(mapString(fieldsMap, "summary")))
	summary, summaryTrunc := truncateUTF8Runes(rawSummary, opts.maxSummaryRunes())
	truncated := summaryTrunc

	labels := extractStringSliceDedup(fieldsMap["labels"])

	// Actor identity:
	// - comment_created: comment.author (fallback to top-level user)
	// - comment_updated: comment.updateAuthor if present, else comment.author, else top-level user
	// - issue events: top-level user
	isCommentEvent := env.WebhookEvent == EventCommentCreated || env.WebhookEvent == EventCommentUpdated
	commentMap, _ := root["comment"].(map[string]any)
	commentID := strings.TrimSpace(mapString(commentMap, "id"))
	commentAuthor := parseUser(commentMap["author"])
	commentUpdateAuthor := parseUser(commentMap["updateAuthor"])
	topUser := parseUser(root["user"])

	var actorUser *projectedUser
	switch env.WebhookEvent {
	case EventCommentCreated:
		actorUser = firstNonEmptyUser(commentAuthor, topUser)
	case EventCommentUpdated:
		actorUser = firstNonEmptyUser(commentUpdateAuthor, commentAuthor, topUser)
	default:
		actorUser = topUser
	}

	var actor source.Principal
	if actorUser != nil {
		actor = source.Principal{
			ID:    actorUser.AccountID,
			Type:  actorUser.AccountType,
			Login: actorUser.DisplayName,
		}
	}

	// Changelog parsing (status_from/status_to, labels_added/removed, changed_fields).
	var (
		statusFrom     string
		statusTo       string
		labelsAdded    []string
		labelsRemoved  []string
		changedFields  []string
		projectedItems []projectedChangelogItem
	)
	if clMap, ok := root["changelog"].(map[string]any); ok && clMap != nil {
		if rawItems, ok := clMap["items"].([]any); ok && len(rawItems) > 0 {
			seenField := make(map[string]struct{})
			seenAdded := make(map[string]struct{})
			seenRemoved := make(map[string]struct{})

			for _, rawItem := range rawItems {
				itemMap, ok := rawItem.(map[string]any)
				if !ok || itemMap == nil {
					continue
				}
				field := strings.TrimSpace(mapString(itemMap, "field"))
				fromStr := mapString(itemMap, "fromString")
				toStr := mapString(itemMap, "toString")

				if field != "" {
					if _, exists := seenField[field]; !exists {
						seenField[field] = struct{}{}
						changedFields = append(changedFields, field)
					}
					if field == "status" {
						statusFrom = strings.TrimSpace(fromStr)
						statusTo = strings.TrimSpace(toStr)
					}
					if field == "labels" {
						added, removed := diffSpaceSeparatedLabels(fromStr, toStr)
						for _, l := range added {
							if _, exists := seenAdded[l]; !exists {
								seenAdded[l] = struct{}{}
								labelsAdded = append(labelsAdded, l)
							}
						}
						for _, l := range removed {
							if _, exists := seenRemoved[l]; !exists {
								seenRemoved[l] = struct{}{}
								labelsRemoved = append(labelsRemoved, l)
							}
						}
					}
				}

				if len(projectedItems) < maxChangelogItems {
					pField, ft := truncateUTF8Bytes(field, maxChangelogFieldBytes)
					pFrom, frt := truncateUTF8Bytes(fromStr, maxChangelogValueBytes)
					pTo, tt := truncateUTF8Bytes(toStr, maxChangelogValueBytes)
					if ft || frt || tt {
						truncated = true
					}
					projectedItems = append(projectedItems, projectedChangelogItem{
						Field:      pField,
						FromString: pFrom,
						ToString:   pTo,
					})
				} else {
					truncated = true
				}
			}
		}
	}

	// ADF-to-plain-text rendering & mention extraction:
	// - Comment events: render comment.body and extract mentions from it.
	// - Issue created: render issue.fields.description and extract mentions from it.
	var (
		commentText     string
		descriptionText string
		mentions        []string
	)
	if isCommentEvent && commentMap != nil {
		var textTrunc bool
		commentText, mentions, textTrunc = ExtractADF(commentMap["body"], opts.maxTextBytes())
		if textTrunc {
			truncated = true
		}
	} else if env.WebhookEvent == EventIssueCreated && fieldsMap != nil {
		var textTrunc bool
		descriptionText, mentions, textTrunc = ExtractADF(fieldsMap["description"], opts.maxTextBytes())
		if textTrunc {
			truncated = true
		}
	}

	// Build bounded Attributes map (only non-empty values).
	deliveryID := strings.ToLower(strings.TrimSpace(opts.DeliveryID))
	attrs := make(map[string]string)
	setAttr := func(k, v string) {
		if v != "" {
			attrs[k] = v
		}
	}
	siteAttr := siteHost
	if siteAttr == "" {
		siteAttr = normalizeHost(opts.ExpectedSiteHost)
	}
	setAttr("site", siteAttr)
	setAttr("cloud_id", strings.TrimSpace(opts.CloudID))
	setAttr("project_id", projectID)
	setAttr("project_key", projectKey)
	setAttr("issue_id", issueID)
	setAttr("issue_key", issueKey)
	setAttr("issue_type", issueTypeName)
	setAttr("status", statusName)
	setAttr("status_from", statusFrom)
	setAttr("status_to", statusTo)
	setAttr("priority", priorityName)
	if assignee != nil {
		setAttr("assignee_account_id", assignee.AccountID)
	}
	if reporter != nil {
		setAttr("reporter_account_id", reporter.AccountID)
	}
	setAttr("actor_account_id", actor.ID)
	setAttr("actor_account_type", actor.Type)
	if isCommentEvent {
		setAttr("comment_id", commentID)
	}
	setAttr("summary", summary)
	setAttr("delivery", deliveryID)
	setAttr("retry", strings.TrimSpace(opts.Retry))

	// Build Lists map (only non-empty slices).
	lists := make(map[string][]string)
	if len(labels) > 0 {
		lists["labels"] = labels
	}
	if len(labelsAdded) > 0 {
		lists["labels_added"] = labelsAdded
	}
	if len(labelsRemoved) > 0 {
		lists["labels_removed"] = labelsRemoved
	}
	if len(changedFields) > 0 {
		lists["changed_fields"] = changedFields
	}
	if len(mentions) > 0 {
		lists["mentions"] = mentions
	}

	// Build bounded projected payload.
	projFields := &projectedIssueFields{
		Summary:  summary,
		Assignee: assignee,
		Reporter: reporter,
	}
	if statusID != "" || statusName != "" {
		projFields.Status = &projectedNamed{ID: statusID, Name: statusName}
	}
	if issueTypeID != "" || issueTypeName != "" {
		projFields.IssueType = &projectedNamed{ID: issueTypeID, Name: issueTypeName}
	}
	if priorityID != "" || priorityName != "" {
		projFields.Priority = &projectedNamed{ID: priorityID, Name: priorityName}
	}
	if len(labels) > 0 {
		projLabels := make([]string, 0, min(len(labels), maxProjectedLabels))
		for i, l := range labels {
			if i >= maxProjectedLabels {
				truncated = true
				break
			}
			cl, lt := truncateUTF8Bytes(l, maxProjectedLabelBytes)
			if lt {
				truncated = true
			}
			projLabels = append(projLabels, cl)
		}
		projFields.Labels = projLabels
	}
	if projectID != "" || projectKey != "" || projectName != "" {
		pName, nt := truncateUTF8Bytes(projectName, maxProjectedScalarBytes)
		if nt {
			truncated = true
		}
		projFields.Project = &projectedProject{
			ID:   projectID,
			Key:  projectKey,
			Name: pName,
		}
	}

	proj := &projectedPayload{
		WebhookEvent: env.WebhookEvent,
		Timestamp:    env.TimestampMs,
		Issue: &projectedIssue{
			ID:     issueID,
			Key:    issueKey,
			Self:   issueSelf,
			Fields: projFields,
		},
		DescriptionText: descriptionText,
	}
	if isCommentEvent && (commentID != "" || commentText != "" || commentAuthor != nil || commentUpdateAuthor != nil) {
		proj.Comment = &projectedComment{
			ID:           commentID,
			Author:       commentAuthor,
			UpdateAuthor: commentUpdateAuthor,
			BodyText:     commentText,
		}
	}
	if len(projectedItems) > 0 {
		proj.Changelog = &projectedChangelog{Items: projectedItems}
	}

	payloadBytes, truncated, err := marshalBoundedPayload(proj, opts.maxPayloadBytes(), truncated)
	if err != nil {
		return Result{}, err
	}

	var headers map[string]string
	if len(opts.Headers) > 0 {
		headers = make(map[string]string, len(opts.Headers))
		for k, v := range opts.Headers {
			headers[k] = v
		}
	}

	ev := source.Event{
		Handled:      true,
		SourceKind:   SourceKind,
		SourceID:     strings.TrimSpace(opts.CloudID),
		DeliveryID:   deliveryID,
		DedupKey:     DedupKey(deliveryID),
		Type:         eventType,
		Action:       action,
		Resource:     projectKey,
		Subject:      "issue/" + issueID,
		OccurredAt:   env.OccurredAt,
		ReceivedAt:   opts.Now.UTC(),
		Attributes:   attrs,
		Lists:        lists,
		Headers:      headers,
		Payload:      payloadBytes,
		PayloadBytes: len(payloadBytes),
		Truncated:    truncated,
		Sender:       actor,
	}

	return Result{
		Handled:                  true,
		Event:                    ev,
		WebhookEvent:             env.WebhookEvent,
		SiteHost:                 siteHost,
		JiraProjectID:            projectID,
		JiraProjectKey:           projectKey,
		ProjectIDNeedsResolution: projectNeedsResolution,
		Actor:                    actor,
	}, nil
}

// EventNormalizer adapts Normalize to the provider-neutral source.Normalizer
// interface.
type EventNormalizer struct {
	// OptionsFn resolves per-delivery normalisation options. When nil, Options is used.
	OptionsFn func(ctx context.Context, d source.Delivery) Options
	// Options holds static normalisation options used when OptionsFn is nil.
	Options Options
}

// Normalize converts a verified Jira delivery into a source.Event.
// payload may be []byte (raw JSON body), Result, or *Result.
func (n *EventNormalizer) Normalize(ctx context.Context, d source.Delivery, payload any, _ source.Target) (source.Event, error) {
	switch p := payload.(type) {
	case Result:
		return p.Event, nil
	case *Result:
		if p == nil {
			return source.Event{}, ErrUnsupportedPayload
		}
		return p.Event, nil
	case []byte:
		var opts Options
		if n != nil {
			if n.OptionsFn != nil {
				opts = n.OptionsFn(ctx, d)
			} else {
				opts = n.Options
			}
		}
		if opts.Now.IsZero() && !d.ReceivedAt.IsZero() {
			opts.Now = d.ReceivedAt
		}
		if opts.DeliveryID == "" {
			opts.DeliveryID = d.ID
		}
		if opts.Retry == "" && d.Headers != nil {
			opts.Retry = d.Headers[HeaderWebhookRetry]
		}
		if opts.Headers == nil && len(d.Headers) > 0 {
			opts.Headers = d.Headers
		}
		res, err := Normalize(p, opts)
		if err != nil {
			return source.Event{}, err
		}
		return res.Event, nil
	default:
		return source.Event{}, ErrUnsupportedPayload
	}
}

func decodeJSONObject(raw []byte) (map[string]any, error) {
	if !utf8.Valid(raw) || bytes.ContainsRune(raw, '\x00') {
		return nil, ErrInvalidPayload
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, ErrInvalidPayload
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	var val any
	if err := dec.Decode(&val); err != nil {
		return nil, ErrInvalidPayload
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, ErrInvalidPayload
	}
	obj, ok := val.(map[string]any)
	if !ok || obj == nil {
		return nil, ErrInvalidPayload
	}
	return obj, nil
}

func parsePositiveInt64(v any) (int64, bool) {
	switch n := v.(type) {
	case json.Number:
		s := strings.TrimSpace(n.String())
		if s == "" || strings.ContainsAny(s, ".eE") {
			return 0, false
		}
		parsed, err := strconv.ParseInt(s, 10, 64)
		if err != nil || parsed <= 0 {
			return 0, false
		}
		return parsed, true
	case int64:
		if n <= 0 {
			return 0, false
		}
		return n, true
	default:
		return 0, false
	}
}

func extractHostFromURL(rawURL string) string {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return ""
	}
	u, err := url.Parse(rawURL)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return ""
	}
	return normalizeHostPort(u.Scheme, u.Host)
}

func normalizeHost(siteOrHost string) string {
	s := strings.TrimSpace(siteOrHost)
	if s == "" {
		return ""
	}
	if strings.Contains(s, "://") {
		return extractHostFromURL(s)
	}
	s = strings.TrimSuffix(s, "/")
	return normalizeHostPort("https", s)
}

func normalizeHostPort(scheme, host string) string {
	host = strings.ToLower(strings.TrimSpace(host))
	if scheme == "https" && strings.HasSuffix(host, ":443") {
		host = strings.TrimSuffix(host, ":443")
	} else if scheme == "http" && strings.HasSuffix(host, ":80") {
		host = strings.TrimSuffix(host, ":80")
	}
	return host
}

func issueKeyPrefix(issueKey string) string {
	issueKey = strings.TrimSpace(issueKey)
	idx := strings.IndexByte(issueKey, '-')
	if idx <= 0 {
		return ""
	}
	return issueKey[:idx]
}

func parseUser(v any) *projectedUser {
	m, ok := v.(map[string]any)
	if !ok || m == nil {
		return nil
	}
	accountID := strings.TrimSpace(mapString(m, "accountId"))
	displayName := strings.TrimSpace(mapString(m, "displayName"))
	accountType := strings.TrimSpace(mapString(m, "accountType"))
	if accountID == "" && displayName == "" && accountType == "" {
		return nil
	}
	return &projectedUser{
		AccountID:   accountID,
		DisplayName: displayName,
		AccountType: accountType,
	}
}

func firstNonEmptyUser(users ...*projectedUser) *projectedUser {
	for _, u := range users {
		if u != nil && u.AccountID != "" {
			return u
		}
	}
	for _, u := range users {
		if u != nil {
			return u
		}
	}
	return nil
}

func extractStringSliceDedup(v any) []string {
	arr, ok := v.([]any)
	if !ok || len(arr) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(arr))
	var out []string
	for _, elem := range arr {
		s, ok := elem.(string)
		if !ok {
			continue
		}
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		if _, exists := seen[s]; exists {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	return out
}

func diffSpaceSeparatedLabels(fromStr, toStr string) (added, removed []string) {
	fromFields := strings.Fields(fromStr)
	toFields := strings.Fields(toStr)

	fromSet := make(map[string]struct{}, len(fromFields))
	for _, l := range fromFields {
		fromSet[l] = struct{}{}
	}
	toSet := make(map[string]struct{}, len(toFields))
	for _, l := range toFields {
		toSet[l] = struct{}{}
	}

	seenAdd := make(map[string]struct{})
	for _, l := range toFields {
		if _, inFrom := fromSet[l]; !inFrom {
			if _, dup := seenAdd[l]; !dup {
				seenAdd[l] = struct{}{}
				added = append(added, l)
			}
		}
	}

	seenRem := make(map[string]struct{})
	for _, l := range fromFields {
		if _, inTo := toSet[l]; !inTo {
			if _, dup := seenRem[l]; !dup {
				seenRem[l] = struct{}{}
				removed = append(removed, l)
			}
		}
	}
	return added, removed
}
