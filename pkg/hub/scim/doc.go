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

// Package scim implements a pure Go standard library SCIM 2.0 (RFC 7643 and
// RFC 7644) protocol codec with zero Hub, Store, or Ent dependencies.
//
// It provides strongly typed core User and Group representations, discovery
// document builders (ServiceProviderConfig, ResourceTypes, Schemas), a bounded
// recursive-descent RFC 7644 filter parser, PATCH normalization compatible with
// Microsoft Entra ID, Okta, and Google Cloud Identity quirks, attribute
// projection, pagination parsing, and SCIM HTTP wire helpers.
//
// # V1 Protocol Capabilities
//
// The advertised V1 ServiceProviderConfig declares:
//   - patch.supported: true (case-insensitive ops, pathless and path-based,
//     Entra stringified booleans, Entra and Okta group member remove forms)
//   - filter.supported: true (bounded to MaxFilterBytes, MaxFilterDepth, and
//     MaxFilterNodes, maxResults = MaxPageSize)
//   - bulk.supported: false
//   - changePassword.supported: false
//   - sort.supported: false
//   - etag.supported: false
//   - Flat User group memberships only (nested Group members are rejected with
//     HTTP 400 invalidValue)
package scim
