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
import {
  buildDesktopStreamWebSocketUrl,
  buildDesktopViewerPath,
  buildProjectDesktopsPath,
  parseProjectDesktopsRoute,
} from './desktop-routes.js';

describe('desktop-routes', () => {
  it('parses project desktops list route', () => {
    expect(parseProjectDesktopsRoute('/projects/proj-1/desktops')).toEqual({
      projectId: 'proj-1',
      desktopId: null,
    });
    expect(parseProjectDesktopsRoute('/projects/proj%201/desktops?foo=bar')).toEqual({
      projectId: 'proj 1',
      desktopId: null,
    });
  });

  it('parses desktop viewer detail route', () => {
    expect(parseProjectDesktopsRoute('/projects/proj-1/desktops/desk-42')).toEqual({
      projectId: 'proj-1',
      desktopId: 'desk-42',
    });
  });

  it('returns nulls for unrelated or malformed routes', () => {
    expect(parseProjectDesktopsRoute('/projects/proj-1')).toEqual({
      projectId: null,
      desktopId: null,
    });
    expect(parseProjectDesktopsRoute('/projects/%E0%A4%A/desktops')).toEqual({
      projectId: null,
      desktopId: null,
    });
  });

  it('builds SPA paths and same-origin authenticated WebSocket stream URLs', () => {
    expect(buildProjectDesktopsPath('proj 1')).toBe('/projects/proj%201/desktops');
    expect(buildDesktopViewerPath('proj-1', 'desk-1')).toBe('/projects/proj-1/desktops/desk-1');
    expect(buildDesktopStreamWebSocketUrl('desk-1', 'http://127.0.0.1:8080')).toBe(
      'ws://127.0.0.1:8080/api/v1/desktops/desk-1/stream?scion_obs_marker=1'
    );
    expect(
      buildDesktopStreamWebSocketUrl('desk-1', 'https://hub.example.com', '/proxy/scion')
    ).toBe('wss://hub.example.com/proxy/scion/api/v1/desktops/desk-1/stream?scion_obs_marker=1');
  });
});
