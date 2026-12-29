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

import './scion-status-check-card.js';
import type { AppActionContract } from '../../../client/artifacts-app.js';

export interface StatusCheckRecentRow {
  key: string;
  label: string;
  state: string;
  createdAtText?: string | undefined;
}

export interface StatusCheckResultField {
  key: string;
  value: string;
}

export interface StatusCheckSelectedResult {
  label?: string | undefined;
  state: string;
  statusText?: string | undefined;
  fields: StatusCheckResultField[];
  errorMessage?: string | undefined;
  timedOut?: boolean | undefined;
  canInspectAgain?: boolean | undefined;
}

export interface StatusCheckCardModel {
  title: string;
  version: number;
  owner: string;
  actionLabel: string;
  availability: string;
  phase:
    | 'idle'
    | 'loading'
    | 'review'
    | 'submitting'
    | 'pending'
    | 'completed'
    | 'failed'
    | 'canceled'
    | 'expired'
    | 'timeout'
    | 'unknown'
    | 'denied'
    | 'unavailable';
  canRun: boolean;
  canRecover: boolean;
  allowSkipConfirmation?: boolean | undefined;
  skipConfirmationActive: boolean;
  reviewOpen: boolean;
  reviewInputSummary?: string | undefined;
  recentChecks: StatusCheckRecentRow[];
  recentChecksLoaded: boolean;
  recentChecksLoading: boolean;
  recentChecksEmptyMessage?: string | undefined;
  recentChecksError?: string | undefined;
  recentChecksNotice?: string | undefined;
  selectedCheckKey?: string | undefined;
  selectedResult: StatusCheckSelectedResult | null;
  statusMessage?: string | undefined;
  liveAnnouncement?: string | undefined;
  accessDenied?: boolean | undefined;
  reauthMessage?: string | undefined;
}

export interface ScionStatusCheckCardElement extends HTMLElement {
  readonly kitVersion: string;
  model: StatusCheckCardModel;
  setModel(value: StatusCheckCardModel): void;
}

interface StatusCheckKitGlobal {
  readonly version: string;
  readonly tagName: string;
  readonly supportedActionName: string;
  matchZeroInputStatusAction(actions: readonly AppActionContract[]): AppActionContract | null;
  validateResultOutput(
    result: unknown,
    outputSchema: AppActionContract['output']
  ): StatusCheckResultField[] | null;
}

function getKit(): StatusCheckKitGlobal {
  const g = globalThis as unknown as { __scionStatusCheckCardKit?: StatusCheckKitGlobal };
  if (!g.__scionStatusCheckCardKit) {
    throw new Error('scion-status-check-card kit failed to initialize');
  }
  return g.__scionStatusCheckCardKit;
}

export const SCION_STATUS_CHECK_CARD_VERSION: string = getKit().version;
export const SCION_STATUS_CHECK_CARD_TAG: string = getKit().tagName;
export const SCION_STATUS_CHECK_ACTION_NAME: string = getKit().supportedActionName;

export function matchZeroInputStatusAction(
  actions: readonly AppActionContract[]
): AppActionContract | null {
  return getKit().matchZeroInputStatusAction(actions);
}

export function validateStatusCheckOutput(
  result: unknown,
  outputSchema: AppActionContract['output']
): StatusCheckResultField[] | null {
  return getKit().validateResultOutput(result, outputSchema);
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-status-check-card': ScionStatusCheckCardElement;
  }
}
