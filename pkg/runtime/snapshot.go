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

package runtime

import (
	"context"
	"errors"
)

var (
	// ErrSnapshotTargetGone is returned (wrapped) by SnapshotTagger.CreateTag
	// or Reverter.Revert when the target runtime entry does not exist.
	ErrSnapshotTargetGone = errors.New("snapshot target no longer exists")

	// ErrTagAlreadyExists is returned (wrapped) by SnapshotTagger.CreateTag
	// when a tag with the requested name already exists in the atespace.
	ErrTagAlreadyExists = errors.New("snapshot tag already exists")

	// ErrTagNotFound is returned (wrapped) by SnapshotTagger.GetTag,
	// SnapshotTagger.DeleteTag, or Run(SourceTag) when the named tag cannot be
	// found or is not accessible from the caller's atespace.
	ErrTagNotFound = errors.New("snapshot tag not found")

	// ErrRevertPrecondition is returned (wrapped) by Reverter.Revert when the
	// runtime rejects the revert due to actor state or snapshot availability
	// (e.g. suspended without a node-local snapshot or no durable checkpoint).
	ErrRevertPrecondition = errors.New("actor cannot be reverted in its current state")
)

// SnapshotTagInfo describes a reusable runtime snapshot tag.
type SnapshotTagInfo struct {
	Atespace  string `json:"atespace"`
	Name      string `json:"name"`
	Published bool   `json:"published"`
	Template  string `json:"template,omitempty"`
	State     string `json:"state,omitempty"`
}

// CreateSnapshotTagOptions configures SnapshotTagger.CreateTag.
type CreateSnapshotTagOptions struct {
	// Name is the DNS-1123 tag name to create in the actor's atespace.
	Name string
	// Published marks the tag TAG_SCOPE_PUBLISHED so other atespaces may fork
	// from it via "<atespace>/<name>".
	Published bool
	// SkipPrepare skips calling POST /scion/v1/prepare-snapshot before
	// suspending and tagging. Production callers leave this false so tagged
	// snapshots wake up in awaiting-bootstrap with no leaked per-actor
	// credentials or tmux state.
	SkipPrepare bool
}

// SnapshotTagger is an optional runtime capability for creating and managing
// reusable named snapshot tags from warm actors (Substrate CreateTag / GetTag /
// ListTags / DeleteTag).
type SnapshotTagger interface {
	SnapshotTagSupported() bool
	CreateTag(ctx context.Context, ref RunRef, opts CreateSnapshotTagOptions) (*SnapshotTagInfo, error)
	GetTag(ctx context.Context, projectID, tagRef string) (*SnapshotTagInfo, error)
	ListTags(ctx context.Context, projectID string) ([]SnapshotTagInfo, error)
	DeleteTag(ctx context.Context, projectID, tagName string) error
}

// AsSnapshotTagger returns rt as a SnapshotTagger when it implements it and
// SnapshotTagSupported() is true.
func AsSnapshotTagger(rt Runtime) (SnapshotTagger, bool) {
	if rt == nil {
		return nil, false
	}
	t, ok := rt.(SnapshotTagger)
	if !ok || !t.SnapshotTagSupported() {
		return nil, false
	}
	return t, true
}

// Reverter is an optional runtime capability for reverting an actor back to its
// last durable tagged or suspended checkpoint in place without deleting the
// actor (Substrate RevertActor).
type Reverter interface {
	RevertSupported() bool
	Revert(ctx context.Context, ref RunRef) error
}

// AsReverter returns rt as a Reverter when it implements it and
// RevertSupported() is true.
func AsReverter(rt Runtime) (Reverter, bool) {
	if rt == nil {
		return nil, false
	}
	r, ok := rt.(Reverter)
	if !ok || !r.RevertSupported() {
		return nil, false
	}
	return r, true
}
