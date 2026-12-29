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

import { describe, it, expect } from 'vitest';
import { describeCreateError } from './create-errors.js';

describe('describeCreateError', () => {
  // Codes and statuses are the ones pkg/hub/desktops writes for a create.
  it.each([
    [
      422,
      'desktop_isolated_provider_required',
      'No eligible isolated provider',
      /different eligible Runtime Broker/,
    ],
    [
      403,
      'broker_not_linked',
      'Runtime Broker is not linked to this project',
      /linked to this project/,
    ],
    [422, 'no_eligible_broker', 'No eligible Runtime Broker', /link a desktop-enabled broker/],
    [409, 'desktop_budget_exhausted', 'Desktop budget is full', /Wait for desktop capacity/],
    [502, 'broker_create_uncertain', 'Result uncertain', /Retry this request/],
  ])('%i %s is labelled "%s" with an action', (status, code, heading, action) => {
    const copy = describeCreateError({
      status,
      code,
      uncertain: code === 'broker_create_uncertain',
    });
    expect(copy.heading).toBe(heading);
    expect(copy.detail).toMatch(action);
  });

  it('a 403 broker_not_linked is not mislabelled as an ineligible project', () => {
    expect(
      describeCreateError({ status: 403, code: 'broker_not_linked', uncertain: false }).heading
    ).not.toMatch(/Project is not eligible/);
  });

  it('a 422 isolated-provider refusal is not mislabelled as a broker that rejects Desktops', () => {
    expect(
      describeCreateError({
        status: 422,
        code: 'desktop_isolated_provider_required',
        uncertain: false,
      }).heading
    ).not.toMatch(/does not accept Desktops/);
  });

  it.each([
    [0, 'network_error'],
    [0, 'response_unreadable'],
    [0, 'response_invalid'],
    [503, ''],
    [504, 'gateway_timeout'],
    [429, ''],
  ])('an uncertain %i %s is labelled Result uncertain', (status, code) => {
    expect(describeCreateError({ status, code, uncertain: true }).heading).toBe('Result uncertain');
  });

  it('an unknown definitive error gets generic copy, never the raw Hub message', () => {
    const copy = describeCreateError({ status: 400, code: 'weird', uncertain: false });
    expect(copy.heading).toBe('Desktop could not be created');
  });
});
