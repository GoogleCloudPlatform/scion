/**
 * Copyright 2026 Google LLC
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

/**
 * TypeScript contract types for Project Desktops (Phase 1.2), matching
 * `pkg/hub/desktops/handlers.go` and `pkg/desktop/input_gate.go`.
 */

export type DesktopRole = 'owner' | 'operator' | 'viewer';

export type DesktopControlState = 'active' | 'paused' | 'transferring' | 'unavailable';

export interface DesktopParticipant {
  desktop_id?: string;
  principal_id: string;
  principal_kind: string;
  display_name?: string;
  role: DesktopRole;
  grant_source?: string;
  created_at?: string;
}

export interface DesktopControlAck {
  control_generation: number;
  paused: boolean;
  applied: boolean;
  released_modifiers?: string[];
  released_keysyms?: number[];
  released_buttons?: number;
  discarded_queued: number;
  acked_at?: string;
}

export interface DesktopSummary {
  id: string;
  project_id: string;
  name: string;
  status: string;
  control_state: DesktopControlState;
  broker_id?: string;
  target_id?: string;
  allocation_id?: string;
  session_generation: number;
  control_generation: number;
  active_operator_id?: string;
  active_operator_kind?: string;
  active_operator_display_name?: string;
  /** Stable neutral tab label of the driving tab ("Maya Chen · Tab 2"). */
  active_operator_tab_label?: string;
  /**
   * Connection id of the driving tab, disclosed only to the same authenticated
   * human so a sibling tab can offer Move Control Here.
   */
  active_driving_connection_id?: string;
  pending_operator_id?: string;
  pending_operator_kind?: string;
  control_paused: boolean;
  frame_ready: boolean;
  gray_screen_detected: boolean;
  /** True for a view-only desktop; absent (treated as false) on older hubs. */
  watch_only?: boolean;
  /** True for a saved record whose source is an unverified fixed console: masked, never streamed. */
  source_unverified?: boolean;
  viewer_count: number;
  stream_path: string;
  participants: DesktopParticipant[];
  control_ack?: DesktopControlAck;
  /** Pending Ask for Control requests while a human drives; absent when none. */
  control_requests?: DesktopControlRequest[];
  /** Why the caller's own recent requests are no longer pending; absent when none. */
  control_request_outcomes?: DesktopControlRequestOutcome[];
}

/** Settled outcome of one of the caller's own Ask for Control requests. */
export interface DesktopControlRequestOutcome {
  request_id: string;
  requester_connection_id: string;
  reason: 'declined' | 'canceled' | 'expired';
  at?: string;
}

/** One pending Ask for Control request, bound to the requester's exact tab. */
export interface DesktopControlRequest {
  request_id: string;
  requester_principal_id: string;
  requester_connection_id: string;
  requester_display_name: string;
  requester_tab_label: string;
  requester_role: DesktopRole;
  session_generation: number;
  control_generation: number;
  created_at?: string;
}

/** One live eligible tab the current driver may pass control to. */
export interface PassRecipient {
  principal_id: string;
  connection_id: string;
  tab_label: string;
  display_name: string;
  role: DesktopRole;
  connected_at?: string;
}

export interface PassRecipientsResponse {
  desktop_id: string;
  allocation_id: string;
  control_generation: number;
  recipients: PassRecipient[];
}

export interface DesktopListResponse {
  desktops: DesktopSummary[];
}

export interface ObservationMarker {
  type: 'scion.observation_marker';
  allocation_id: string;
  connection_id: string;
  observation_seq: number;
  session_generation: number;
  control_generation: number;
  width: number;
  height: number;
  correlation_token: string;
}

export interface AckObservationPayload {
  connection_id: string;
  correlation_token: string;
  observation_seq: number;
  session_generation: number;
  control_generation: number;
  width: number;
  height: number;
}

export interface DesktopApiErrorBody {
  error?: {
    code?: string;
    message?: string;
  };
}

const UUID_LIKE_RE = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;
const EMAIL_LIKE_RE = /^[^\s@]+@[^\s@]+\.[^\s@]+$/;

/**
 * True when a display name is really a private identifier (UUID- or
 * email-shaped, as a whole or as one whitespace-separated token). Mirrors
 * `desktop.SanitizeDisplayName` on the Hub so a stale or older server never
 * leaks one through the client.
 */
function looksLikePrivateIdentifier(name: string): boolean {
  if (UUID_LIKE_RE.test(name) || EMAIL_LIKE_RE.test(name)) return true;
  return name.split(/\s+/).some((tok) => UUID_LIKE_RE.test(tok) || EMAIL_LIKE_RE.test(tok));
}

/**
 * Returns a human-readable display label (display name or agent slug) for a
 * desktop principal, falling back to neutral "Participant" / "Agent" if empty,
 * UUID-shaped or email-shaped so raw identifiers never appear in visible UI
 * or tooltips.
 */
export function formatPrincipalDisplayName(
  displayName: string | undefined | null,
  principalKind?: string
): string {
  const trimmed = (displayName ?? '').trim();
  if (trimmed && !looksLikePrivateIdentifier(trimmed)) {
    return trimmed;
  }
  return principalKind?.toLowerCase() === 'agent' ? 'Agent' : 'Participant';
}

/**
 * Resolves the display label for a desktop's active operator using
 * `active_operator_display_name` first, then the matching participant record,
 * and finally neutral "Agent" / "Participant".
 */
export function formatActiveOperatorName(desktop: DesktopSummary): string {
  if (desktop.active_operator_display_name) {
    return formatPrincipalDisplayName(
      desktop.active_operator_display_name,
      desktop.active_operator_kind
    );
  }
  const match = desktop.participants?.find((p) => p.principal_id === desktop.active_operator_id);
  return formatPrincipalDisplayName(
    match?.display_name,
    match?.principal_kind ?? desktop.active_operator_kind
  );
}

/** Formats a DesktopRole into its canonical display label. */
export function formatDesktopRole(role: string): string {
  switch (role.toLowerCase()) {
    case 'owner':
      return 'Owner';
    case 'operator':
      return 'Operator';
    case 'viewer':
      return 'Viewer';
    default:
      return role || 'Viewer';
  }
}
