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

package messaging

import (
	"fmt"

	"github.com/GoogleCloudPlatform/scion/pkg/messages"
)

// ValidateStructured validates a StructuredMessage by mapping it to the
// messaging.Message envelope types and running the content/addressee
// validator.
func ValidateStructured(msg *messages.StructuredMessage) error {
	if msg == nil {
		return fmt.Errorf("message must not be nil")
	}

	// The message type must be from the closed enum.
	if err := messages.ValidateType(msg.Type); err != nil {
		return err
	}

	// Metadata limits.
	if len(msg.Metadata) > messages.MaxMetadataEntries {
		return fmt.Errorf("too many metadata entries: %d (max %d)",
			len(msg.Metadata), messages.MaxMetadataEntries)
	}
	for k, v := range msg.Metadata {
		if len(k) > messages.MaxMetadataKeySize {
			return fmt.Errorf("metadata key exceeds maximum size of %d bytes",
				messages.MaxMetadataKeySize)
		}
		if len(v) > messages.MaxMetadataValueSize {
			return fmt.Errorf("metadata value for key %q exceeds maximum size of %d bytes",
				k, messages.MaxMetadataValueSize)
		}
	}

	// Body must not be empty unless attachments are present.
	// Attachment-only messages (e.g. image uploads from chat v2) have an empty
	// Msg field but carry content via StructuredMessage.Attachments. A decision
	// prompt or command request may leave out its intro: its stored body is the
	// markdown fallback rendered from its structured payload.
	if msg.Msg == "" && len(msg.Attachments) == 0 &&
		msg.Type != messages.TypeDecisionPrompt &&
		msg.Type != messages.TypeCommandRequest {
		return fmt.Errorf("msg field is required")
	}

	// Sender must be set.
	if msg.Sender == "" {
		return fmt.Errorf("sender is required")
	}

	// ---- Convert to new types and validate through new choke point ----

	// Validation does not need real persisted identifiers — empty means omit.
	newMsg, addrs, err := EnvelopeFromStructured(msg, PersistedIdentity{})
	if err != nil {
		return fmt.Errorf("structured envelope conversion failed: %w", err)
	}

	// Shape/content validation only — ConversationID is checked later by
	// ValidateAttributed, after the conversation attribution layer has had
	// the chance to set a real one. See DEF-41.
	if err := validateMessageContent(newMsg); err != nil {
		return err
	}

	if len(addrs) > 0 {
		if err := ValidateAddressees(addrs, newMsg); err != nil {
			return err
		}
	}

	return nil
}
