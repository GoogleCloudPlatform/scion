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
 * Repo-scanning recurrence guard for keyboard-safe mobile dialogs
 * (`ptone/scion#10858`).
 *
 * Every Lit component under `web/src` that renders `<sl-dialog>` with a
 * text-entry control must wire both `DialogKeyboardController` and
 * `keyboardSafeDialogStyles` (either directly or via a shared stylesheet such
 * as `resourceStyles`, `dismissDialogStyles`, or `decisionsPageSharedStyles`),
 * and every `resourceStyles` consumer that renders `<sl-dialog>` must also
 * instantiate `DialogKeyboardController` so it is not left half-wired with
 * mobile CSS but no `visualViewport` tracking.
 */

import { describe, it, expect } from 'vitest';
import { readFileSync, readdirSync, statSync } from 'node:fs';
import { join, relative, resolve, sep } from 'node:path';

/** `web/src`, relative to this file (`web/src/components/shared/`). */
const srcDir = resolve(__dirname, '../..');

/**
 * Explicit allowlist of non-test `.ts` files under `web/src` (normalized to
 * forward-slash relative paths) that intentionally do not instantiate
 * `DialogKeyboardController` locally despite matching `<sl-dialog` + a
 * text-entry control. Every entry must carry a clear justification.
 */
const ALLOWLIST: Record<string, string> = {
  // Pure render-helper modules (not LitElement classes) for `/admin/pricing`.
  // Their host page (`components/pages/admin-pricing.ts`) wires both
  // `DialogKeyboardController` and `keyboardSafeDialogStyles`.
  'components/pages/admin-pricing-dialogs.ts':
    'render-helper module; host admin-pricing.ts wires DialogKeyboardController and keyboardSafeDialogStyles',
  'components/pages/admin-pricing-import.ts':
    'render-helper module; host admin-pricing.ts wires DialogKeyboardController and keyboardSafeDialogStyles',

  // Pure render-helper module (not a LitElement class). Exports
  // `decisionsPageSharedStyles` (which embeds `keyboardSafeDialogStyles`) and
  // `renderBulkDismissDialog`; its host pages (`profile-decisions.ts` and
  // `project-decisions.ts`) wire `DialogKeyboardController` directly.
  'components/shared/decisions-views.ts':
    'render-helper module; hosts wire DialogKeyboardController',

  // Implements its own bottom-anchored `--palette-vvh` visualViewport layout
  // for the command palette rather than the shared `sl-dialog` helper.
  'components/shared/palette/quick-palette.ts': 'custom --palette-vvh visualViewport layout',
};

const DIALOG_TAG_RE = /<sl-dialog\b/;
const TEXT_ENTRY_RE = /<(sl-input|sl-textarea|input|textarea)\b|\bcontenteditable\b/i;
const CONTROLLER_RE = /\bDialogKeyboardController\b/;
const KEYBOARD_STYLES_RE =
  /\b(keyboardSafeDialogStyles|resourceStyles|dismissDialogStyles|decisionsPageSharedStyles)\b/;
const RESOURCE_STYLES_RE = /\bresourceStyles\b/;

function sourceFiles(dir: string): string[] {
  const out: string[] = [];
  for (const name of readdirSync(dir)) {
    const fullPath = join(dir, name);
    if (statSync(fullPath).isDirectory()) {
      out.push(...sourceFiles(fullPath));
    } else if (/\.ts$/.test(name) && !/\.test\.ts$/.test(name) && !/\.d\.ts$/.test(name)) {
      out.push(fullPath);
    }
  }
  return out;
}

/**
 * Strip block comments and line comments (matching `shoelace-registration.test.ts`)
 * so doc-comment examples (e.g. in `dialog-keyboard.ts`) are not counted.
 */
function stripComments(text: string): string {
  return text.replace(/\/\*[\s\S]*?\*\//g, ' ').replace(/(^|\s)\/\/[^\n]*/g, '$1');
}

function toRelPath(absPath: string): string {
  return relative(srcDir, absPath).split(sep).join('/');
}

interface DialogAuditFinding {
  file: string;
  reasons: string[];
}

function auditSource(relPath: string, rawText: string): DialogAuditFinding | null {
  const text = stripComments(rawText);
  const hasDialog = DIALOG_TAG_RE.test(text);
  if (!hasDialog) return null;

  const hasTextEntry = TEXT_ENTRY_RE.test(text);
  const usesResourceStyles = RESOURCE_STYLES_RE.test(text);
  const hasController = CONTROLLER_RE.test(text);
  const hasKeyboardStyles = KEYBOARD_STYLES_RE.test(text);

  const reasons: string[] = [];

  if (hasTextEntry) {
    if (!hasController) reasons.push('missing DialogKeyboardController');
    if (!hasKeyboardStyles) {
      reasons.push(
        'missing keyboardSafeDialogStyles (or shared stylesheet embedding it: resourceStyles, dismissDialogStyles, decisionsPageSharedStyles)'
      );
    }
  } else if (usesResourceStyles && !hasController) {
    reasons.push(
      'uses resourceStyles (which embeds keyboardSafeDialogStyles) with <sl-dialog> but is missing DialogKeyboardController'
    );
  }

  if (reasons.length === 0) return null;
  return { file: relPath, reasons };
}

describe('Dialog keyboard-safe recurrence guard', () => {
  it('detects unwired text-entry dialogs, missing styles, and half-wired resourceStyles hosts (sanity)', () => {
    const missingBoth = auditSource(
      'components/example/new-dialog.ts',
      `<sl-dialog><sl-textarea label="Reason"></sl-textarea></sl-dialog>`
    );
    expect(missingBoth?.reasons).toEqual([
      'missing DialogKeyboardController',
      'missing keyboardSafeDialogStyles (or shared stylesheet embedding it: resourceStyles, dismissDialogStyles, decisionsPageSharedStyles)',
    ]);

    const missingStyles = auditSource(
      'components/example/ctrl-only.ts',
      `new DialogKeyboardController(this); html\`<sl-dialog><sl-input></sl-input></sl-dialog>\``
    );
    expect(missingStyles?.reasons).toEqual([
      'missing keyboardSafeDialogStyles (or shared stylesheet embedding it: resourceStyles, dismissDialogStyles, decisionsPageSharedStyles)',
    ]);

    const halfWiredResource = auditSource(
      'components/example/res-host.ts',
      `static styles = [resourceStyles]; html\`<sl-dialog><p>Details</p></sl-dialog>\``
    );
    expect(halfWiredResource?.reasons).toEqual([
      'uses resourceStyles (which embeds keyboardSafeDialogStyles) with <sl-dialog> but is missing DialogKeyboardController',
    ]);

    const properlyWired = auditSource(
      'components/example/good-dialog.ts',
      `static styles = [keyboardSafeDialogStyles]; readonly _k = new DialogKeyboardController(this); html\`<sl-dialog><sl-input></sl-input></sl-dialog>\``
    );
    expect(properlyWired).toBeNull();

    const isContentEditableNonTextDialog = auditSource(
      'components/example/non-text-dialog.ts',
      `const editable = el.isContentEditable === true; html\`<sl-dialog><p>Confirm?</p></sl-dialog>\``
    );
    expect(isContentEditableNonTextDialog).toBeNull();

    const contentEditableAttrDialog = auditSource(
      'components/example/editable-attr-dialog.ts',
      `html\`<sl-dialog><div contenteditable="true"></div></sl-dialog>\``
    );
    expect(contentEditableAttrDialog?.reasons).toEqual([
      'missing DialogKeyboardController',
      'missing keyboardSafeDialogStyles (or shared stylesheet embedding it: resourceStyles, dismissDialogStyles, decisionsPageSharedStyles)',
    ]);
  });

  it('finds wired text-entry dialogs and resourceStyles dialog hosts across web/src', () => {
    let wiredTextDialogs = 0;
    let wiredResourceDialogs = 0;

    for (const file of sourceFiles(srcDir)) {
      const text = stripComments(readFileSync(file, 'utf8'));
      if (!DIALOG_TAG_RE.test(text)) continue;
      if (TEXT_ENTRY_RE.test(text) && CONTROLLER_RE.test(text) && KEYBOARD_STYLES_RE.test(text)) {
        wiredTextDialogs++;
      }
      if (RESOURCE_STYLES_RE.test(text) && CONTROLLER_RE.test(text)) {
        wiredResourceDialogs++;
      }
    }

    expect(wiredTextDialogs).toBeGreaterThan(40);
    expect(wiredResourceDialogs).toBeGreaterThan(10);
  });

  it('wires DialogKeyboardController and keyboardSafeDialogStyles in every text-entry <sl-dialog> and resourceStyles dialog host', () => {
    const violations: string[] = [];

    for (const file of sourceFiles(srcDir)) {
      const relPath = toRelPath(file);
      if (relPath in ALLOWLIST) continue;
      const finding = auditSource(relPath, readFileSync(file, 'utf8'));
      if (finding) {
        violations.push(`${finding.file}: ${finding.reasons.join('; ')}`);
      }
    }

    expect(violations).toEqual([]);
  });

  it('keeps ALLOWLIST free of stale entries', () => {
    const allRelPaths = new Set(sourceFiles(srcDir).map(toRelPath));
    const stale: string[] = [];

    for (const relPath of Object.keys(ALLOWLIST)) {
      if (!allRelPaths.has(relPath)) {
        stale.push(`${relPath}: file does not exist`);
        continue;
      }
      const finding = auditSource(relPath, readFileSync(resolve(srcDir, relPath), 'utf8'));
      if (!finding) {
        stale.push(`${relPath}: no longer needs an allowlist entry`);
      }
    }

    expect(stale).toEqual([]);
  });
});
