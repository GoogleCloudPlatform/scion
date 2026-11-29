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

package github

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger/source"
)

type fakeCommentPoster struct {
	gotToken string
	gotOpts  CommentPostOptions
	result   PostedComment
	err      error
	calls    int
}

func (f *fakeCommentPoster) PostCommentIdempotent(_ context.Context, installationToken string, opts CommentPostOptions) (PostedComment, error) {
	f.calls++
	f.gotToken = installationToken
	f.gotOpts = opts
	return f.result, f.err
}

func TestCommentAction_KindAndValidate(t *testing.T) {
	act := &CommentAction{}
	if got := act.Kind(); got != ActionKindComment {
		t.Fatalf("Kind() = %q, want %q", got, ActionKindComment)
	}

	normalized, err := act.Validate(context.Background(), source.ActionValidateRequest{
		ProjectID: "proj-1",
		Payload:   `{"body":"hello world"}`,
	})
	if err != nil {
		t.Fatalf("Validate valid payload: %v", err)
	}
	if !strings.Contains(normalized, `"target":"event"`) {
		t.Fatalf("expected default target=event in normalized payload, got %s", normalized)
	}

	badPayloads := []string{
		`{not-json`,
		`{"body":""}`,
		`{"body":"hello","target":"other"}`,
		`{"body":"hello\u0000world"}`,
	}
	for _, raw := range badPayloads {
		if _, err := act.Validate(context.Background(), source.ActionValidateRequest{Payload: raw}); err == nil {
			t.Errorf("Validate(%s) expected error, got nil", raw)
		}
	}
}

func TestCommentAction_FireMintsAndPostsWithoutLoggingBodyOrToken(t *testing.T) {
	var logBuf bytes.Buffer
	orig := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(orig) })

	const secretBody = "SECRET_BODY_SHOULD_NEVER_LOG_9461"
	const secretToken = "ghs_secret_install_token_9461"

	var mintedTarget source.Target
	var mintedScope source.CredentialScope
	minter := &TokenMinter{
		MintFunc: func(_ context.Context, target source.Target, scope source.CredentialScope) (source.Credential, error) {
			mintedTarget = target
			mintedScope = scope
			return source.Credential{
				Token:     secretToken,
				ExpiresAt: time.Now().UTC().Add(time.Hour),
			}, nil
		},
	}

	poster := &fakeCommentPoster{
		result: PostedComment{
			ID:           4201,
			HTMLURL:      "https://github.com/acme/widgets/issues/7#issuecomment-4201",
			Deduplicated: true,
		},
	}
	act := &CommentAction{Poster: poster}

	now := time.Date(2026, 11, 29, 0, 0, 0, 0, time.UTC)
	res, err := act.Fire(context.Background(), source.ActionFireRequest{
		ProjectID: "proj-stored",
		TriggerID: "trig-1",
		FireID:    "fire-1",
		Payload:   `{"body":"` + secretBody + `","target":"event","replyInThread":true}`,
		Event: source.Event{
			ID:         "ev-1",
			Type:       "github.pull_request_review_comment.created",
			ReceivedAt: now,
			Attributes: map[string]string{
				"repo":       "acme/widgets",
				"repo_owner": "acme",
				"repo_name":  "widgets",
				"number":     "7",
				"comment_id": "99",
			},
		},
		Target: source.Target{
			ProjectID:      "proj-stored",
			InstallationID: "12345",
			Resource:       "acme/widgets",
		},
		Attempts: 2,
		Minter:   minter,
	})
	if err != nil {
		t.Fatalf("Fire() unexpected error: %v", err)
	}
	if res.Status != "fired" || res.ResultRef != "4201" || !res.Deduplicated {
		t.Fatalf("unexpected result: %+v", res)
	}
	if res.Metadata["repo"] != "acme/widgets" || res.Metadata["number"] != "7" || res.Metadata["html_url"] != poster.result.HTMLURL {
		t.Fatalf("unexpected metadata: %+v", res.Metadata)
	}
	if mintedTarget.ProjectID != "proj-stored" || mintedTarget.InstallationID != "12345" {
		t.Fatalf("unexpected minted target: %+v", mintedTarget)
	}
	if mintedScope.Permissions["issues"] != "write" || mintedScope.Permissions["metadata"] != "read" {
		t.Fatalf("unexpected minted scope: %+v", mintedScope.Permissions)
	}
	if poster.gotToken != secretToken || poster.gotOpts.Owner != "acme" || poster.gotOpts.Repo != "widgets" ||
		poster.gotOpts.IssueNumber != 7 || poster.gotOpts.ReviewCommentID != 99 || poster.gotOpts.FireID != "fire-1" ||
		poster.gotOpts.Attempts != 2 || poster.gotOpts.Body != secretBody {
		t.Fatalf("unexpected poster args: opts=%+v", poster.gotOpts)
	}
	if strings.Contains(logBuf.String(), secretBody) || strings.Contains(logBuf.String(), secretToken) {
		t.Fatalf("secret body or token leaked to logs: %s", logBuf.String())
	}
}

func TestCommentAction_FireMintAndPostErrorsClassifiedWithoutLeakingSecrets(t *testing.T) {
	var logBuf bytes.Buffer
	orig := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(orig) })

	const secretBody = "SECRET_ERR_BODY_9461"
	const secretToken = "ghs_secret_err_tok_9461"

	mintErr := errors.New("write not permitted")
	act := &CommentAction{
		Poster: &fakeCommentPoster{},
		ClassifyMintError: func(_ context.Context, _ source.ActionFireRequest, err error) (source.ActionFireResult, bool) {
			if errors.Is(err, mintErr) {
				return source.ActionFireResult{Status: "refused", Error: "github write not permitted"}, true
			}
			return source.ActionFireResult{}, false
		},
	}

	res, err := act.Fire(context.Background(), source.ActionFireRequest{
		ProjectID: "proj-1",
		FireID:    "fire-mint-err",
		Payload:   `{"body":"` + secretBody + `"}`,
		Event: source.Event{
			Type: "github.issue_comment.created",
			Attributes: map[string]string{
				"repo":   "acme/widgets",
				"number": "12",
			},
		},
		Target: source.Target{ProjectID: "proj-1"},
		Minter: &TokenMinter{MintFunc: func(context.Context, source.Target, source.CredentialScope) (source.Credential, error) {
			return source.Credential{}, mintErr
		}},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.Status != "refused" || res.Error != "github write not permitted" {
		t.Fatalf("unexpected mint refusal result: %+v", res)
	}

	postErr := errors.New("api refused")
	act.Poster = &fakeCommentPoster{err: postErr}
	act.ClassifyPostError = func(_ context.Context, _ source.ActionFireRequest, _ CommentTarget, err error) (source.ActionFireResult, bool) {
		if errors.Is(err, postErr) {
			return source.ActionFireResult{Status: "failed", Error: "github comment refused"}, true
		}
		return source.ActionFireResult{}, false
	}
	res, err = act.Fire(context.Background(), source.ActionFireRequest{
		ProjectID: "proj-1",
		FireID:    "fire-post-err",
		Payload:   `{"body":"` + secretBody + `"}`,
		Event: source.Event{
			Type: "github.issue_comment.created",
			Attributes: map[string]string{
				"repo":   "acme/widgets",
				"number": "12",
			},
		},
		Target: source.Target{ProjectID: "proj-1"},
		Minter: &TokenMinter{MintFunc: func(context.Context, source.Target, source.CredentialScope) (source.Credential, error) {
			return source.Credential{Token: secretToken}, nil
		}},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.Status != "failed" || res.Error != "github comment refused" {
		t.Fatalf("unexpected post failure result: %+v", res)
	}
	if strings.Contains(logBuf.String(), secretBody) || strings.Contains(logBuf.String(), secretToken) {
		t.Fatalf("secret body or token leaked to logs: %s", logBuf.String())
	}
}
