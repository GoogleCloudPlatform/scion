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
	"encoding/json"
)

const (
	maxChangelogItems       = 50
	maxChangelogFieldBytes  = 128
	maxChangelogValueBytes  = 1024
	maxProjectedLabels      = 100
	maxProjectedLabelBytes  = 128
	maxProjectedScalarBytes = 256
)

type projectedPayload struct {
	WebhookEvent    string              `json:"webhookEvent"`
	Timestamp       int64               `json:"timestamp"`
	Issue           *projectedIssue     `json:"issue,omitempty"`
	DescriptionText string              `json:"description_text,omitempty"`
	Comment         *projectedComment   `json:"comment,omitempty"`
	Changelog       *projectedChangelog `json:"changelog,omitempty"`
}

type projectedIssue struct {
	ID     string                `json:"id"`
	Key    string                `json:"key,omitempty"`
	Self   string                `json:"self,omitempty"`
	Fields *projectedIssueFields `json:"fields,omitempty"`
}

type projectedIssueFields struct {
	Summary   string            `json:"summary,omitempty"`
	Status    *projectedNamed   `json:"status,omitempty"`
	IssueType *projectedNamed   `json:"issuetype,omitempty"`
	Priority  *projectedNamed   `json:"priority,omitempty"`
	Labels    []string          `json:"labels,omitempty"`
	Assignee  *projectedUser    `json:"assignee,omitempty"`
	Reporter  *projectedUser    `json:"reporter,omitempty"`
	Project   *projectedProject `json:"project,omitempty"`
}

type projectedNamed struct {
	ID   string `json:"id,omitempty"`
	Name string `json:"name,omitempty"`
}

type projectedProject struct {
	ID   string `json:"id,omitempty"`
	Key  string `json:"key,omitempty"`
	Name string `json:"name,omitempty"`
}

type projectedUser struct {
	AccountID   string `json:"accountId,omitempty"`
	DisplayName string `json:"displayName,omitempty"`
	AccountType string `json:"accountType,omitempty"`
}

type projectedComment struct {
	ID           string         `json:"id,omitempty"`
	Author       *projectedUser `json:"author,omitempty"`
	UpdateAuthor *projectedUser `json:"updateAuthor,omitempty"`
	BodyText     string         `json:"body_text,omitempty"`
}

type projectedChangelog struct {
	Items []projectedChangelogItem `json:"items,omitempty"`
}

type projectedChangelogItem struct {
	Field      string `json:"field"`
	FromString string `json:"fromString,omitempty"`
	ToString   string `json:"toString,omitempty"`
}

// marshalBoundedPayload encodes p into JSON guaranteed to fit within maxBytes,
// progressively shrinking prose, changelog items, labels, summary, and optional
// fields while tracking truncation. If the minimal encoded payload still
// exceeds maxBytes, it fails closed with ErrPayloadCeilingExceeded.
func marshalBoundedPayload(p *projectedPayload, maxBytes int, alreadyTruncated bool) ([]byte, bool, error) {
	if maxBytes <= 0 {
		maxBytes = DefaultMaxPayloadBytes
	}
	truncated := alreadyTruncated

	encoded, err := json.Marshal(p)
	if err != nil {
		return nil, truncated, err
	}
	if len(encoded) <= maxBytes {
		return encoded, truncated, nil
	}

	// Tier 1: shrink comment body_text or description_text.
	if p.Comment != nil && p.Comment.BodyText != "" {
		for len(encoded) > maxBytes && len(p.Comment.BodyText) > 0 {
			nextLen := len(p.Comment.BodyText) / 2
			if len(encoded)-maxBytes >= len(p.Comment.BodyText) {
				nextLen = 0
			}
			p.Comment.BodyText, _ = truncateUTF8Bytes(p.Comment.BodyText, nextLen)
			truncated = true
			encoded, err = json.Marshal(p)
			if err != nil {
				return nil, truncated, err
			}
		}
	}
	if len(encoded) > maxBytes && p.DescriptionText != "" {
		for len(encoded) > maxBytes && len(p.DescriptionText) > 0 {
			nextLen := len(p.DescriptionText) / 2
			if len(encoded)-maxBytes >= len(p.DescriptionText) {
				nextLen = 0
			}
			p.DescriptionText, _ = truncateUTF8Bytes(p.DescriptionText, nextLen)
			truncated = true
			encoded, err = json.Marshal(p)
			if err != nil {
				return nil, truncated, err
			}
		}
	}

	// Tier 2: shrink changelog items.
	if len(encoded) > maxBytes && p.Changelog != nil && len(p.Changelog.Items) > 0 {
		for len(encoded) > maxBytes && len(p.Changelog.Items) > 0 {
			p.Changelog.Items = p.Changelog.Items[:len(p.Changelog.Items)/2]
			if len(p.Changelog.Items) == 0 {
				p.Changelog = nil
			}
			truncated = true
			encoded, err = json.Marshal(p)
			if err != nil {
				return nil, truncated, err
			}
		}
	}

	// Tier 3: shrink labels.
	if len(encoded) > maxBytes && p.Issue != nil && p.Issue.Fields != nil && len(p.Issue.Fields.Labels) > 0 {
		for len(encoded) > maxBytes && len(p.Issue.Fields.Labels) > 0 {
			p.Issue.Fields.Labels = p.Issue.Fields.Labels[:len(p.Issue.Fields.Labels)/2]
			truncated = true
			encoded, err = json.Marshal(p)
			if err != nil {
				return nil, truncated, err
			}
		}
	}

	// Tier 4: shrink summary.
	if len(encoded) > maxBytes && p.Issue != nil && p.Issue.Fields != nil && p.Issue.Fields.Summary != "" {
		for len(encoded) > maxBytes && len(p.Issue.Fields.Summary) > 0 {
			p.Issue.Fields.Summary, _ = truncateUTF8Bytes(p.Issue.Fields.Summary, len(p.Issue.Fields.Summary)/2)
			truncated = true
			encoded, err = json.Marshal(p)
			if err != nil {
				return nil, truncated, err
			}
		}
	}

	// Tier 5: drop optional nested objects and issue.self if maxBytes is very small.
	if len(encoded) > maxBytes && p.Comment != nil {
		p.Comment = nil
		truncated = true
		encoded, err = json.Marshal(p)
		if err != nil {
			return nil, truncated, err
		}
	}
	if len(encoded) > maxBytes && p.Issue != nil && p.Issue.Fields != nil {
		p.Issue.Fields = nil
		truncated = true
		encoded, err = json.Marshal(p)
		if err != nil {
			return nil, truncated, err
		}
	}
	if len(encoded) > maxBytes && p.Issue != nil && p.Issue.Self != "" {
		p.Issue.Self = ""
		truncated = true
		encoded, err = json.Marshal(p)
		if err != nil {
			return nil, truncated, err
		}
	}

	if len(encoded) > maxBytes {
		return nil, true, ErrPayloadCeilingExceeded
	}
	return encoded, truncated, nil
}
