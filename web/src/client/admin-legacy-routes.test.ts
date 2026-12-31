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

import { describe, expect, it } from 'vitest';

import {
  INTEGRATION_TAB_IDS,
  INTEGRATION_TAB_ID_LIST,
  isIntegrationTabId,
  legacyArtifactBuildPacksRedirect,
  legacyIntegrationRedirect,
  legacyMonitoringRedirect,
} from './admin-legacy-routes.js';
import { INTEGRATION_TABS } from '../components/pages/admin-integrations-tabs.js';

describe('admin-legacy-routes', () => {
  it('keeps INTEGRATION_TAB_IDS in exact sync with INTEGRATION_TABS', () => {
    const tabIds = INTEGRATION_TABS.map((tab) => tab.id);
    expect(tabIds).toEqual([...INTEGRATION_TAB_ID_LIST]);
    expect(INTEGRATION_TAB_IDS.size).toBe(tabIds.length);
    for (const id of tabIds) {
      expect(isIntegrationTabId(id)).toBe(true);
    }
    expect(isIntegrationTabId('unknown')).toBe(false);
  });

  it('redirects legacy integration routes and leaves registered tab ids untouched', () => {
    expect(legacyIntegrationRedirect('/admin/skill-registries')).toBe(
      '/admin/integrations/skill-registries'
    );
    expect(legacyIntegrationRedirect('/admin/skill-registries/reg-1')).toBe(
      '/admin/integrations/skill-registries/reg-1'
    );
    expect(legacyIntegrationRedirect('/admin/skill-registries/%E0')).toBeNull();
    expect(legacyIntegrationRedirect('/admin/integrations/telegram')).toBe(
      '/admin/integrations/chat/telegram'
    );
    expect(legacyIntegrationRedirect('/admin/integrations/%E0')).toBeNull();
    for (const id of INTEGRATION_TAB_ID_LIST) {
      expect(legacyIntegrationRedirect(`/admin/integrations/${id}`)).toBeNull();
    }
    expect(legacyIntegrationRedirect('/admin/integrations')).toBeNull();
  });

  it('redirects legacy monitoring routes', () => {
    expect(legacyMonitoringRedirect('/health')).toBe('/admin/monitoring/health');
    expect(legacyMonitoringRedirect('/admin/health')).toBe('/admin/monitoring/health');
    expect(legacyMonitoringRedirect('/metrics')).toBe('/admin/monitoring/metrics');
    expect(legacyMonitoringRedirect('/admin/metrics')).toBe('/admin/monitoring/metrics');
    expect(legacyMonitoringRedirect('/admin/diagnostics')).toBe('/admin/monitoring/diagnostics');
    expect(legacyMonitoringRedirect('/admin/monitoring/health')).toBeNull();
  });

  it('redirects legacy artifact build-packs route only when eligible', () => {
    expect(legacyArtifactBuildPacksRedirect('/admin/artifact-build-packs', true)).toBe(
      '/settings?tab=artifact-kits'
    );
    expect(legacyArtifactBuildPacksRedirect('/admin/artifact-build-packs', false)).toBeNull();
    expect(legacyArtifactBuildPacksRedirect('/settings', true)).toBeNull();
  });
});
