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

// Package jira provides pure, side-effect-free verification, freshness checks,
// normalisation, ADF-to-plain-text rendering, and self-actor detection for
// Jira Cloud admin-registered webhooks.
//
// It is a strict leaf package importing only the Go standard library and
// pkg/hub/trigger/source (no DB, no network I/O, no hidden clock reads).
//
// # Supported Webhook Events
//
// Five Jira Cloud webhook event types are normalised into canonical Scion
// trigger events:
//   - jira:issue_created -> jira.issue.created
//   - jira:issue_updated -> jira.issue.updated
//   - jira:issue_deleted -> jira.issue.deleted
//   - comment_created    -> jira.comment.created
//   - comment_updated    -> jira.comment.updated
//
// Any other webhookEvent returns Result{Handled: false, IgnoredReason:
// IgnoreReasonUnsupportedEvent} with a nil error so ingress can respond with
// HTTP 202 ignored rather than 400.
//
// # Signature Verification & Secret Rotation
//
// Jira Cloud admin webhooks sign the raw request body with HMAC-SHA256 in the
// X-Hub-Signature header ("sha256=<lowercase-hex>", NOT GitHub's
// X-Hub-Signature-256). VerifySignature and VerifyRequest accept a SecretSet
// containing the current secret plus an optional previous secret with an
// explicit expiry timestamp to support 24-hour rotation overlap.
//
// Because source.SecretSource only expresses a single secret, WireVerifier
// implements source.WireVerifier while also offering an optional SecretsFn
// callback returning a SecretSet for rotation-aware verification.
package jira
