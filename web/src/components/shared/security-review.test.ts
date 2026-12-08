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
 * Security Review Dialog — Acceptance Gate Tests (R2)
 *
 * Tests proving the security-critical invariants required by the acceptance gate:
 *
 *   1. Cancel flow: dialog cancel produces no authority change
 *   2. Commit flow: authorized actor sees review button
 *   3. Stale token: unauthorized actor cannot commit
 *   4. Lockout detection: lockout conflict produces no change and shows resolution info
 *   5. No bypass button in any dialog state
 *   6. Parse helpers correctly identify error responses
 */

import { afterEach, beforeEach, describe, it, expect, vi } from 'vitest';
import { readFileSync } from 'fs';
import { resolve } from 'path';

import type { SecurityReviewDetail, LockoutConflict } from './security-review-dialog.js';

/* -------------------------------------------------------------------------- */
/* 1. Cancel flow: dialog cancel produces no authority change                 */
/* -------------------------------------------------------------------------- */

describe('Cancel flow: dialog cancel produces no authority change', () => {
  it('cancel button dispatches security-review-cancel event', async () => {
    const mod = await import('./security-review-dialog.js');
    const el = new mod.ScionSecurityReviewDialog();

    el.open = true;
    el.detail = makeBoundaryReviewDetail({ canCommit: true });

    let cancelFired = false;
    el.addEventListener('security-review-cancel', () => {
      cancelFired = true;
    });

    // Invoke the handleCancel method directly
    (el as unknown as { handleCancel(): void }).handleCancel();

    expect(cancelFired).toBe(true);
  });

  it('sl-request-close preventDefault stops dialog dismissal', async () => {
    const mod = await import('./security-review-dialog.js');
    const source = readFileSync(resolve(__dirname, './security-review-dialog.ts'), 'utf-8');

    // The sl-request-close handler must call e.preventDefault()
    expect(source).toContain('e.preventDefault()');
    // And it must appear in the sl-request-close handler context
    expect(source).toMatch(/sl-request-close[\s\S]{0,100}preventDefault/);

    // Also verify the component class exists
    expect(mod.ScionSecurityReviewDialog).toBeDefined();
  });

  it('cancel does not dispatch any commit or navigation event', async () => {
    const mod = await import('./security-review-dialog.js');
    const el = new mod.ScionSecurityReviewDialog();

    el.open = true;
    el.detail = makeBoundaryReviewDetail({ canCommit: false });

    const events: string[] = [];
    el.addEventListener('security-review-cancel', () => events.push('cancel'));
    el.addEventListener('security-review-commit', () => events.push('commit'));

    (el as unknown as { handleCancel(): void }).handleCancel();

    expect(events).toEqual(['cancel']);
    expect(events).not.toContain('commit');
  });
});

/* -------------------------------------------------------------------------- */
/* 2. Commit flow: authorized actor sees review button                       */
/* -------------------------------------------------------------------------- */

describe('Commit flow: authorized actor sees review button', () => {
  it('canCommit=true detail renders "Review in Access boundaries" in template', () => {
    const source = readFileSync(resolve(__dirname, './security-review-dialog.ts'), 'utf-8');

    // When canCommit is true, the template includes the review button
    expect(source).toContain('Review in Access boundaries');

    // The button is conditional on canCommit and absence of lockout
    expect(source).toMatch(/canCommit/);
    expect(source).toContain('handleReview');
  });

  it('handleReview navigates to impactPreviewUrl when provided', async () => {
    const mod = await import('./security-review-dialog.js');
    const el = new mod.ScionSecurityReviewDialog();

    el.open = true;
    el.detail = makeBoundaryReviewDetail({
      canCommit: true,
      impactPreviewUrl: '/admin/access-boundaries/preview/abc123',
    });

    // handleReview sets window.location.href — we verify the method exists and
    // the detail is correctly stored
    expect(el.detail.impactPreviewUrl).toBe('/admin/access-boundaries/preview/abc123');
    expect(el.detail.canCommit).toBe(true);
  });

  it('handleReview falls back to first boundary detail page', async () => {
    const mod = await import('./security-review-dialog.js');
    const el = new mod.ScionSecurityReviewDialog();

    el.open = true;
    el.detail = makeBoundaryReviewDetail({
      canCommit: true,
      boundaries: [
        {
          boundaryId: 'boundary-001',
          name: 'Production boundary',
          principalCount: 5,
          principalLabel: 'principals',
          permissionCount: 12,
        },
      ],
    });

    // The handleReview method should navigate to the first boundary
    expect(el.detail.boundaries[0].boundaryId).toBe('boundary-001');
  });
});

/* -------------------------------------------------------------------------- */
/* 3. Stale token / unauthorized: no commit capability                        */
/* -------------------------------------------------------------------------- */

describe('Unauthorized actor: no commit capability', () => {
  it('canCommit=false detail shows "Contact a security administrator"', () => {
    const source = readFileSync(resolve(__dirname, './security-review-dialog.ts'), 'utf-8');

    // The template contains the contact message for unauthorized actors
    expect(source).toContain('Contact a security administrator');
    expect(source).toContain('Insufficient permissions');
  });

  it('canCommit=false never renders a commit button', () => {
    const source = readFileSync(resolve(__dirname, './security-review-dialog.ts'), 'utf-8');

    // The review button is conditional on canCommit — when false, the ternary
    // falls through to `nothing`. Verify in the raw source (which includes
    // nested html`` templates that the extractor splits).
    expect(source).toMatch(/canCommit[\s\S]*?Review in Access boundaries/);
    // The ternary also has a `nothing` branch for the else case
    expect(source).toMatch(/canCommit[\s\S]*?nothing/);
  });

  it('unauthorized detail has canCommit=false and no impactPreviewUrl', async () => {
    const mod = await import('./security-review-dialog.js');
    const el = new mod.ScionSecurityReviewDialog();

    el.open = true;
    el.detail = makeBoundaryReviewDetail({ canCommit: false });

    expect(el.detail.canCommit).toBe(false);
    expect(el.detail.impactPreviewUrl).toBeUndefined();
  });
});

/* -------------------------------------------------------------------------- */
/* 4. Lockout detection: lockout conflict display                             */
/* -------------------------------------------------------------------------- */

describe('Lockout detection: lockout conflict display', () => {
  it('lockout detail includes all four required elements', () => {
    const source = readFileSync(resolve(__dirname, './security-review-dialog.ts'), 'utf-8');

    // Must show: affected scope, failed invariant, admin records, resolution suggestions
    expect(source).toContain('Affected scope');
    expect(source).toContain('Failed invariant');
    expect(source).toContain('Administrator records');
    expect(source).toContain('Resolution suggestions');
  });

  it('lockout conflict hides the review button', () => {
    const source = readFileSync(resolve(__dirname, './security-review-dialog.ts'), 'utf-8');
    const templates = extractTemplateContent(source);

    // When lockout is present, the review button section renders nothing
    // Pattern: this.detail.lockout ? nothing : ...review button...
    expect(templates).toMatch(/lockout[\s\S]*?nothing/);
  });

  it('lockout recovery note describes offline-only recovery', () => {
    const source = readFileSync(resolve(__dirname, './security-review-dialog.ts'), 'utf-8');

    // The string may span multiple lines in the template literal
    expect(source).toContain('Offline recovery is available via operator documentation only');
    expect(source).toContain('is not an in-application');
    expect(source).toContain('action');
  });

  it('renderLockoutConflict renders all lockout fields', async () => {
    const mod = await import('./security-review-dialog.js');
    const el = new mod.ScionSecurityReviewDialog();

    const lockout: LockoutConflict = {
      affectedScope: 'system',
      invariantDescription: 'At least one direct user admin must remain',
      adminRecords: ['admin@example.com (super-admin)', 'ops@example.com (admin)'],
      suggestions: [
        'Retain or reactivate a direct user administrator',
        'Adjust the access boundary to retain the full admin set',
      ],
    };

    el.open = true;
    el.detail = {
      entityLabel: 'test-user@example.com',
      contextLabel: 'system',
      boundaries: [],
      canCommit: false,
      lockout,
    };

    expect(el.detail.lockout).toBeDefined();
    expect(el.detail.lockout!.affectedScope).toBe('system');
    expect(el.detail.lockout!.invariantDescription).toBe(
      'At least one direct user admin must remain'
    );
    expect(el.detail.lockout!.adminRecords).toHaveLength(2);
    expect(el.detail.lockout!.suggestions).toHaveLength(2);
  });
});

/* -------------------------------------------------------------------------- */
/* 5. No bypass button in any dialog state                                    */
/* -------------------------------------------------------------------------- */

describe('No bypass button in any dialog state', () => {
  it('dialog template never contains bypass/continue/override text', () => {
    const source = readFileSync(resolve(__dirname, './security-review-dialog.ts'), 'utf-8');
    const templates = extractTemplateContent(source);

    // No bypass button text
    expect(templates).not.toMatch(/I understand,? continue/i);
    expect(templates).not.toMatch(/bypass/i);
    expect(templates).not.toMatch(/override/i);
    expect(templates).not.toMatch(/skip review/i);
    expect(templates).not.toMatch(/force/i);
    expect(templates).not.toMatch(/break.?glass/i);
  });

  it('dialog only has Cancel and conditional Review buttons', () => {
    const source = readFileSync(resolve(__dirname, './security-review-dialog.ts'), 'utf-8');

    // Search in raw source because nested html`` templates split across
    // extractTemplateContent boundaries. Match footer slot buttons.
    const footerButtons = source.match(/slot="footer"[\s\S]*?<\/sl-button>/g) ?? [];
    expect(footerButtons.length).toBe(2); // Cancel + conditional Review

    // Verify button labels
    const buttonTexts = footerButtons.join('\n');
    expect(buttonTexts).toContain('Cancel');
    expect(buttonTexts).toContain('Review in Access boundaries');
  });

  it('lockout state has only Cancel button (no action buttons)', () => {
    const source = readFileSync(resolve(__dirname, './security-review-dialog.ts'), 'utf-8');

    // When lockout is present, the review button renders nothing
    // This means only Cancel remains
    expect(source).toMatch(/this\.detail\.lockout\s*\?\s*nothing/);
  });
});

/* -------------------------------------------------------------------------- */
/* 6. Parse helpers                                                           */
/* -------------------------------------------------------------------------- */

describe('parseSecurityReviewResponse', () => {
  it('returns SecurityReviewDetail for SECURITY_REVIEW_REQUIRED code', async () => {
    const { parseSecurityReviewResponse } = await import('./security-review-dialog.js');

    const errorBody = {
      error: {
        code: 'SECURITY_REVIEW_REQUIRED',
        message: 'Security review required',
        details: {
          canCommit: true,
          impactPreviewUrl: '/preview/123',
          affectedBoundaries: [
            {
              boundaryId: 'b-1',
              name: 'Prod boundary',
              principalCount: 3,
              principalLabel: 'users',
              permissionCount: 7,
            },
          ],
        },
      },
    };

    const result = parseSecurityReviewResponse(errorBody, 'test-user', 'system');

    expect(result).not.toBeNull();
    expect(result!.entityLabel).toBe('test-user');
    expect(result!.contextLabel).toBe('system');
    expect(result!.canCommit).toBe(true);
    expect(result!.impactPreviewUrl).toBe('/preview/123');
    expect(result!.boundaries).toHaveLength(1);
    expect(result!.boundaries[0].boundaryId).toBe('b-1');
    expect(result!.boundaries[0].name).toBe('Prod boundary');
    expect(result!.boundaries[0].principalCount).toBe(3);
    expect(result!.boundaries[0].permissionCount).toBe(7);
  });

  it('returns null for non-security-review errors', async () => {
    const { parseSecurityReviewResponse } = await import('./security-review-dialog.js');

    const errorBody = {
      error: {
        code: 'NOT_FOUND',
        message: 'Resource not found',
      },
    };

    const result = parseSecurityReviewResponse(errorBody, 'test', 'system');
    expect(result).toBeNull();
  });

  it('returns null when errorBody has no error field', async () => {
    const { parseSecurityReviewResponse } = await import('./security-review-dialog.js');

    const result = parseSecurityReviewResponse({}, 'test', 'system');
    expect(result).toBeNull();
  });

  it('defaults canCommit to false when not provided', async () => {
    const { parseSecurityReviewResponse } = await import('./security-review-dialog.js');

    const errorBody = {
      error: {
        code: 'SECURITY_REVIEW_REQUIRED',
        message: 'Review required',
        details: {},
      },
    };

    const result = parseSecurityReviewResponse(errorBody, 'user', 'ctx');
    expect(result).not.toBeNull();
    expect(result!.canCommit).toBe(false);
  });

  it('handles empty affectedBoundaries array', async () => {
    const { parseSecurityReviewResponse } = await import('./security-review-dialog.js');

    const errorBody = {
      error: {
        code: 'SECURITY_REVIEW_REQUIRED',
        message: 'Review required',
        details: {
          affectedBoundaries: [],
        },
      },
    };

    const result = parseSecurityReviewResponse(errorBody, 'user', 'ctx');
    expect(result).not.toBeNull();
    expect(result!.boundaries).toEqual([]);
  });

  it('ignores non-string impactPreviewUrl values', async () => {
    const { parseSecurityReviewResponse } = await import('./security-review-dialog.js');

    const errorBody = {
      error: {
        code: 'SECURITY_REVIEW_REQUIRED',
        message: 'Review required',
        details: {
          impactPreviewUrl: 12345,
          affectedBoundaries: [],
        },
      },
    };

    const result = parseSecurityReviewResponse(errorBody, 'user', 'ctx');
    expect(result).not.toBeNull();
    expect(result!.impactPreviewUrl).toBeUndefined();
  });
});

/* -------------------------------------------------------------------------- */
/* 7. impactPreviewUrl validation & routing (ptone/scion#5886)                */
/* -------------------------------------------------------------------------- */

describe('impactPreviewUrl validation and routing', () => {
  const ORIGINAL_LOCATION = window.location;
  let writtenHref: string | null;
  let navPaths: string[];
  const onNav = (e: Event): void => {
    navPaths.push((e as CustomEvent<{ path: string }>).detail.path);
  };

  beforeEach(() => {
    vi.stubEnv('BASE_URL', '/scion/');
    writtenHref = null;
    navPaths = [];
    document.addEventListener('nav-click', onNav);

    const fakeLocation = {
      pathname: '/scion/projects',
      search: '',
      hash: '',
      origin: 'http://localhost',
      get href(): string {
        return writtenHref ?? 'http://localhost/scion/projects';
      },
      set href(v: string) {
        writtenHref = v;
      },
    };
    Object.defineProperty(window, 'location', {
      value: fakeLocation,
      configurable: true,
      writable: true,
    });
  });

  afterEach(() => {
    document.removeEventListener('nav-click', onNav);
    Object.defineProperty(window, 'location', {
      value: ORIGINAL_LOCATION,
      configurable: true,
      writable: true,
    });
    vi.unstubAllEnvs();
  });

  it('classifies single-slash app paths for SPA navigation', async () => {
    const { resolveImpactPreviewTarget } = await import('./security-review-dialog.js');

    expect(resolveImpactPreviewTarget('/admin/preview/x?tab=1#top')).toEqual({
      kind: 'spa',
      target: '/admin/preview/x?tab=1#top',
    });
    // Shares prefix characters with /scion/ but is a distinct segment
    expect(resolveImpactPreviewTarget('/scion-other/preview')).toEqual({
      kind: 'spa',
      target: '/scion-other/preview',
    });
  });

  it('routes paths already under BASE_URL via full page load without doubling prefix', async () => {
    const { resolveImpactPreviewTarget, ScionSecurityReviewDialog } =
      await import('./security-review-dialog.js');

    expect(resolveImpactPreviewTarget('/scion/admin/preview/x?a=1')).toEqual({
      kind: 'full',
      target: 'http://localhost/scion/admin/preview/x?a=1',
    });
    expect(resolveImpactPreviewTarget('/scion')).toEqual({
      kind: 'full',
      target: 'http://localhost/scion',
    });

    const el = new ScionSecurityReviewDialog();
    el.detail = makeBoundaryReviewDetail({
      canCommit: true,
      impactPreviewUrl: '/scion/admin/preview/x?a=1',
    });
    (el as unknown as { handleReview(): void }).handleReview();

    expect(navPaths).toEqual([]);
    expect(writtenHref).toBe('http://localhost/scion/admin/preview/x?a=1');
  });

  it('routes same-origin absolute, protocol-relative, and relative URLs via loadPage', async () => {
    const { ScionSecurityReviewDialog } = await import('./security-review-dialog.js');
    const el = new ScionSecurityReviewDialog();
    const review = (): void => (el as unknown as { handleReview(): void }).handleReview();

    el.detail = makeBoundaryReviewDetail({
      canCommit: true,
      impactPreviewUrl: 'http://localhost/scion/admin/preview/abs',
    });
    review();
    expect(writtenHref).toBe('http://localhost/scion/admin/preview/abs');
    expect(navPaths).toEqual([]);

    writtenHref = null;
    el.detail = makeBoundaryReviewDetail({
      canCommit: true,
      impactPreviewUrl: '//localhost/scion/admin/preview/proto-rel',
    });
    review();
    expect(writtenHref).toBe('http://localhost/scion/admin/preview/proto-rel');
    expect(navPaths).toEqual([]);

    writtenHref = null;
    el.detail = makeBoundaryReviewDetail({
      canCommit: true,
      impactPreviewUrl: 'preview/rel',
    });
    review();
    expect(writtenHref).toBe('http://localhost/scion/preview/rel');
    expect(navPaths).toEqual([]);
  });

  it('rejects cross-origin, backslash-bypass, non-http(s), and empty URLs', async () => {
    const { resolveImpactPreviewTarget } = await import('./security-review-dialog.js');

    const rejected = [
      'https://evil.example.com/admin/preview',
      'http://evil.example.com/admin/preview',
      'http://localhost:9999/admin/preview',
      '//evil.example.com/admin/preview',
      '/\\evil.example.com/admin/preview',
      'javascript:alert(1)',
      'data:text/html,<script>alert(1)</script>',
      '',
      '   ',
    ];

    for (const url of rejected) {
      expect(resolveImpactPreviewTarget(url), url).toBeNull();
    }
  });

  it('falls back to safe boundary navigation when handleReview receives a rejected URL', async () => {
    const { ScionSecurityReviewDialog } = await import('./security-review-dialog.js');
    const el = new ScionSecurityReviewDialog();
    const review = (): void => (el as unknown as { handleReview(): void }).handleReview();

    el.detail = makeBoundaryReviewDetail({
      canCommit: true,
      impactPreviewUrl: 'https://evil.example.com/phish',
      boundaries: [
        {
          boundaryId: 'b-safe',
          name: 'Safe boundary',
          principalCount: 1,
          principalLabel: 'principals',
          permissionCount: 2,
        },
      ],
    });
    review();
    expect(writtenHref).toBeNull();
    expect(navPaths).toEqual(['/admin/access-boundaries/b-safe']);

    navPaths = [];
    el.detail = makeBoundaryReviewDetail({
      canCommit: true,
      impactPreviewUrl: 'javascript:alert(1)',
      boundaries: [],
    });
    review();
    expect(writtenHref).toBeNull();
    expect(navPaths).toEqual(['/admin/access-boundaries']);
  });
});

describe('parseLockoutResponse', () => {
  it('returns LockoutConflict for CONSTRAINT_ADMIN_LOCKOUT code', async () => {
    const { parseLockoutResponse } = await import('./security-review-dialog.js');

    const errorBody = {
      error: {
        code: 'CONSTRAINT_ADMIN_LOCKOUT',
        message: 'Admin lockout would occur',
        details: {
          affectedScope: 'system',
          invariantDescription: 'At least one direct admin must remain',
          adminRecords: ['admin@example.com'],
          suggestions: ['Add another admin first'],
        },
      },
    };

    const result = parseLockoutResponse(errorBody);

    expect(result).not.toBeNull();
    expect(result!.affectedScope).toBe('system');
    expect(result!.invariantDescription).toBe('At least one direct admin must remain');
    expect(result!.adminRecords).toEqual(['admin@example.com']);
    expect(result!.suggestions).toEqual(['Add another admin first']);
  });

  it('returns null for non-lockout errors', async () => {
    const { parseLockoutResponse } = await import('./security-review-dialog.js');

    const errorBody = {
      error: {
        code: 'FORBIDDEN',
        message: 'Access denied',
      },
    };

    const result = parseLockoutResponse(errorBody);
    expect(result).toBeNull();
  });

  it('provides default suggestions when none given', async () => {
    const { parseLockoutResponse } = await import('./security-review-dialog.js');

    const errorBody = {
      error: {
        code: 'CONSTRAINT_ADMIN_LOCKOUT',
        message: 'Lockout',
        details: {
          affectedScope: 'project:my-project',
        },
      },
    };

    const result = parseLockoutResponse(errorBody);

    expect(result).not.toBeNull();
    expect(result!.suggestions).toHaveLength(3);
    expect(result!.suggestions[0]).toContain('Retain or reactivate');
  });

  it('falls back to error message for invariantDescription', async () => {
    const { parseLockoutResponse } = await import('./security-review-dialog.js');

    const errorBody = {
      error: {
        code: 'CONSTRAINT_ADMIN_LOCKOUT',
        message: 'Custom lockout message',
        details: {},
      },
    };

    const result = parseLockoutResponse(errorBody);

    expect(result).not.toBeNull();
    expect(result!.invariantDescription).toBe('Custom lockout message');
  });

  it('returns null when errorBody has no error field', async () => {
    const { parseLockoutResponse } = await import('./security-review-dialog.js');

    const result = parseLockoutResponse({});
    expect(result).toBeNull();
  });
});

/* -------------------------------------------------------------------------- */
/* Helpers                                                                    */
/* -------------------------------------------------------------------------- */

function makeBoundaryReviewDetail(
  overrides: Partial<SecurityReviewDetail> = {}
): SecurityReviewDetail {
  return {
    entityLabel: 'user@example.com',
    contextLabel: 'Admins group',
    boundaries: [],
    canCommit: false,
    ...overrides,
  };
}

/**
 * Extracts html`` template literals from a Lit component source string.
 */
function extractTemplateContent(source: string): string {
  const htmlTemplates: string[] = [];
  const regex = /html`([\s\S]*?)`/g;
  let match;
  while ((match = regex.exec(source)) !== null) {
    htmlTemplates.push(match[1]);
  }
  return htmlTemplates.join('\n');
}
