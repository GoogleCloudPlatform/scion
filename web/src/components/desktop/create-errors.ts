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
 * Maps a New Linux Desktop create failure to actionable, safe copy keyed on
 * the typed Hub error code (`pkg/hub/desktops`). Raw Hub messages carry
 * internal IDs (for example the Runtime Broker ID), so they are never shown.
 */

export interface CreateFailure {
  status: number;
  code: string;
  /** True when the attempt may have committed and the same request may resume it. */
  uncertain: boolean;
}

export interface CreateErrorCopy {
  heading: string;
  detail: string;
}

const CHOOSE_ANOTHER_BROKER =
  'Choose a different eligible Runtime Broker, or leave the broker blank for automatic placement.';

const UNCERTAIN: CreateErrorCopy = {
  heading: 'Result uncertain',
  detail:
    'The desktop may or may not have been created. Retry this request to find out; retrying it never creates a second desktop.',
};

const BY_CODE: Record<string, CreateErrorCopy> = {
  desktop_isolated_provider_required: {
    heading: 'No eligible isolated provider',
    detail: `That Runtime Broker has no isolated desktop provider. ${CHOOSE_ANOTHER_BROKER}`,
  },
  broker_not_linked: {
    heading: 'Runtime Broker is not linked to this project',
    detail: 'Choose a Runtime Broker linked to this project, or leave the broker blank.',
  },
  no_eligible_broker: {
    heading: 'No eligible Runtime Broker',
    detail:
      'No Runtime Broker linked to this project can host desktops. Ask a project admin to link a desktop-enabled broker.',
  },
  broker_not_found: {
    heading: 'Runtime Broker not found',
    detail: 'Check the Runtime Broker ID, or leave the broker blank for automatic placement.',
  },
  desktop_budget_exhausted: {
    heading: 'Desktop budget is full',
    detail: 'Wait for desktop capacity to free up, then try again.',
  },
  desktop_capacity_exhausted: {
    heading: 'Runtime Broker is at desktop capacity',
    detail: `Wait for desktop capacity to free up. ${CHOOSE_ANOTHER_BROKER}`,
  },
  broker_create_uncertain: UNCERTAIN,
  broker_draining: {
    heading: 'Runtime Broker is not accepting new desktops',
    detail: `Retry this request later. ${CHOOSE_ANOTHER_BROKER}`,
  },
  broker_unavailable: {
    heading: 'Runtime Broker unavailable',
    detail: 'Retry this request in a moment.',
  },
  broker_create_failed: {
    heading: 'The Runtime Broker could not start the desktop',
    detail: 'Try again, or choose a different eligible Runtime Broker.',
  },
  desktop_workload_unsupported: {
    heading: 'Runtime Broker does not accept Desktops',
    detail: CHOOSE_ANOTHER_BROKER,
  },
  desktop_workload_disabled: {
    heading: 'Runtime Broker does not accept Desktops',
    detail: CHOOSE_ANOTHER_BROKER,
  },
  desktop_source_unverified: {
    heading: 'Runtime Broker desktop source is unavailable',
    detail: CHOOSE_ANOTHER_BROKER,
  },
  project_binding_mismatch: {
    heading: 'Runtime Broker desktop source is unavailable',
    detail: CHOOSE_ANOTHER_BROKER,
  },
  binding_retired: {
    heading: 'Runtime Broker desktop source is unavailable',
    detail: CHOOSE_ANOTHER_BROKER,
  },
  project_desktops_not_eligible: {
    heading: 'Project is not eligible for Desktops',
    detail: 'Ask a project admin to enable Desktops for this project.',
  },
  participant_not_eligible: {
    heading: 'You cannot create desktops in this project',
    detail: 'Ask a project admin for access.',
  },
  request_id_conflict: {
    heading: 'This request no longer matches',
    detail: 'Start a new desktop instead.',
  },
  desktop_deleted: {
    heading: 'The desktop from this request was deleted',
    detail: 'Start a new desktop instead.',
  },
  invalid_input: {
    heading: 'Desktop name is required',
    detail: 'Enter a name for the desktop.',
  },
};

/** Safe, actionable copy for a create failure. */
export function describeCreateError(err: CreateFailure): CreateErrorCopy {
  const known = BY_CODE[err.code];
  if (known) return known;
  if (err.status === 401) {
    return { heading: 'Sign-in required', detail: 'Sign in again, then retry this request.' };
  }
  if (err.status === 403) {
    return {
      heading: 'Not allowed',
      detail: 'You do not have permission to create this desktop.',
    };
  }
  if (err.uncertain) return UNCERTAIN;
  return { heading: 'Desktop could not be created', detail: 'Try again.' };
}
