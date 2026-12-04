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
import type { Project } from '../shared/types.js';
import {
  canMigrateProjectWorkspace,
  describeWorkspaceMigrationError,
  isProjectSharedPlainHubManaged,
  isValidPreserveAsSlug,
  presentPreflightCheck,
} from './workspace-migration.js';

function makeProject(overrides: Partial<Project> = {}): Project {
  return {
    id: 'proj-1',
    name: 'Test Project',
    slug: 'test-project',
    path: '/workspace',
    status: 'active',
    agentCount: 0,
    projectType: 'hub-managed',
    _capabilities: { actions: ['read', 'update'] },
    ...overrides,
  };
}

describe('workspace-migration visibility helpers', () => {
  it('returns false when experiment flag is off', () => {
    expect(canMigrateProjectWorkspace(makeProject(), false)).toBe(false);
  });

  it('returns true for hub-managed non-git shared-plain project with update capability', () => {
    const project = makeProject();
    expect(isProjectSharedPlainHubManaged(project)).toBe(true);
    expect(canMigrateProjectWorkspace(project, true)).toBe(true);
  });

  it('returns true for hub-managed git shared-workspace project with update capability', () => {
    const project = makeProject({
      gitRemote: 'https://github.com/org/repo',
      labels: { 'scion.dev/workspace-mode': 'shared' },
    });
    expect(isProjectSharedPlainHubManaged(project)).toBe(true);
    expect(canMigrateProjectWorkspace(project, true)).toBe(true);
  });

  it('returns false for clone-per-agent, empty-per-agent, and worktree-per-agent projects', () => {
    expect(
      canMigrateProjectWorkspace(
        makeProject({
          gitRemote: 'https://github.com/org/repo',
          labels: { 'scion.dev/workspace-mode': 'per-agent' },
        }),
        true
      )
    ).toBe(false);

    expect(
      canMigrateProjectWorkspace(
        makeProject({
          labels: { 'scion.dev/workspace-mode': 'per-agent' },
        }),
        true
      )
    ).toBe(false);

    expect(
      canMigrateProjectWorkspace(
        makeProject({
          gitRemote: 'https://github.com/org/repo',
          labels: { 'scion.dev/workspace-mode': 'worktree-per-agent' },
        }),
        true
      )
    ).toBe(false);
  });

  it('returns false for linked projects (by projectType or origin label)', () => {
    expect(canMigrateProjectWorkspace(makeProject({ projectType: 'linked' }), true)).toBe(false);
    expect(
      canMigrateProjectWorkspace(
        makeProject({ labels: { 'scion.dev/project-origin': 'linked' } }),
        true
      )
    ).toBe(false);
  });

  it('returns false when caller lacks project.update capability', () => {
    expect(
      canMigrateProjectWorkspace(makeProject({ _capabilities: { actions: ['read'] } }), true)
    ).toBe(false);
  });
});

describe('presentPreflightCheck & describeWorkspaceMigrationError', () => {
  it('maps known check codes with fix kinds', () => {
    expect(presentPreflightCheck('remote_unreachable').fixKind).toBe('credentials');
    expect(presentPreflightCheck('credentials_unverified').fixKind).toBe('credentials');
    expect(presentPreflightCheck('preserve_dir_conflict').fixKind).toBe('rename');
    expect(presentPreflightCheck('agents_transitioning').fixKind).toBe('retry');
    expect(presentPreflightCheck('workspace_git_inspect_skipped').title).toBe(
      'Workspace git status could not be verified'
    );
  });

  it('humanizes unknown check codes generically', () => {
    const info = presentPreflightCheck('future_custom_gate');
    expect(info.title).toBe('Future custom gate');
    expect(info.fixKind).toBeUndefined();
  });

  it('maps known and unknown error codes', () => {
    expect(describeWorkspaceMigrationError('rollback_failed')).toContain('rollback');
    expect(describeWorkspaceMigrationError('custom_new_error')).toContain('Custom new error');
  });

  it('validates preserveAs slugs', () => {
    expect(isValidPreserveAsSlug('orig-workspace')).toBe(true);
    expect(isValidPreserveAsSlug('orig-workspace-2')).toBe(true);
    expect(isValidPreserveAsSlug('Orig_Workspace')).toBe(false);
    expect(isValidPreserveAsSlug('-leading-hyphen')).toBe(false);
    expect(isValidPreserveAsSlug('')).toBe(false);
  });
});
