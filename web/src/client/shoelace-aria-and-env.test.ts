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
 * Static guards for two browser/a11y invariants across `web/src`:
 *
 * 1. `shoelace-dead-host-aria`: Shoelace `sl-*` shadow hosts do not forward
 *    ARIA state attributes (`aria-pressed`, `aria-expanded`, `aria-checked`,
 *    `aria-selected`) to their inner interactive elements, so placing them on
 *    an `<sl-*>` host reaches no assistive technology (see `web/AGENTS.md`).
 *    Use a native element (e.g. `<button>`) for toggle state instead.
 *
 * 2. `browser-no-unguarded-process-env`: Client modules execute in the browser
 *    where `process` is undefined at runtime unless guarded with
 *    `typeof process !== 'undefined'`.
 *
 * Justified exceptions may use a reason-required inline suppression comment on
 * the same line or the immediately preceding line:
 *   `// scion-a11y-ignore: <reason>`
 * A bare `// scion-a11y-ignore` without a non-empty reason fails the check.
 */

import { describe, it, expect } from 'vitest';
import { readFileSync, readdirSync, statSync } from 'node:fs';
import { join, relative, resolve, sep } from 'node:path';
import ts from 'typescript';

/** `web/src`, relative to this file (`web/src/client/`). */
const srcDir = resolve(__dirname, '..');

const DEAD_HOST_ARIA_RE = /\b(aria-pressed|aria-expanded|aria-checked|aria-selected)\s*=/g;
const IGNORE_DIRECTIVE_RE = /\/\/\s*scion-a11y-ignore\b(.*)/;

export interface Finding {
  rule: 'shoelace-dead-host-aria' | 'browser-no-unguarded-process-env' | 'bare-ignore-directive';
  file: string;
  line: number;
  message: string;
}

function sourceFiles(dir: string): string[] {
  const out: string[] = [];
  for (const name of readdirSync(dir)) {
    const full = join(dir, name);
    if (statSync(full).isDirectory()) {
      out.push(...sourceFiles(full));
    } else if (/\.ts$/.test(name) && !/\.test\.ts$/.test(name)) {
      out.push(full);
    }
  }
  return out.sort();
}

function normalizeRelPath(filePath: string): string {
  return relative(srcDir, filePath).split(sep).join('/');
}

function lineOf(sf: ts.SourceFile, pos: number): number {
  return sf.getLineAndCharacterOfPosition(pos).line + 1;
}

/**
 * Extract the raw markup of a template literal with its `${...}` interpolation
 * bodies blanked to spaces (preserving `\n`) so character indices map 1:1 to
 * `baseOffset + index` in `rawSrc` and nested expressions cannot leak into the
 * enclosing template's tag scan.
 */
function maskTemplateMarkup(
  sf: ts.SourceFile,
  rawSrc: string,
  node: ts.NoSubstitutionTemplateLiteral | ts.TemplateExpression
): { baseOffset: number; text: string } {
  if (ts.isNoSubstitutionTemplateLiteral(node)) {
    const start = node.getStart(sf) + 1;
    const end = node.end > start && rawSrc[node.end - 1] === '`' ? node.end - 1 : node.end;
    return { baseOffset: start, text: rawSrc.slice(start, end) };
  }

  const start = node.head.getStart(sf) + 1;
  const spans = node.templateSpans;
  const lastLiteral = spans[spans.length - 1]!.literal;
  const end =
    lastLiteral.end > start && rawSrc[lastLiteral.end - 1] === '`'
      ? lastLiteral.end - 1
      : lastLiteral.end;

  const parts: string[] = [rawSrc.slice(start, node.head.end)];
  let prevEnd = node.head.end;
  for (let i = 0; i < spans.length; i++) {
    const literal = spans[i]!.literal;
    const litStart = literal.getStart(sf);
    if (litStart > prevEnd) {
      parts.push(rawSrc.slice(prevEnd, litStart).replace(/[^\n]/g, ' '));
    }
    const litEnd = i === spans.length - 1 ? end : literal.end;
    parts.push(rawSrc.slice(litStart, litEnd));
    prevEnd = litEnd;
  }

  return { baseOffset: start, text: parts.join('') };
}

/**
 * Extract `<sl-*>` opening tags from masked template markup, skipping `${...}`
 * interpolations and quoted attribute values so `>` inside expressions does
 * not terminate the tag early.
 */
function extractShoelaceOpeningTags(
  templateText: string
): Array<{ tagName: string; start: number; rawTag: string }> {
  const tags: Array<{ tagName: string; start: number; rawTag: string }> = [];
  const re = /<(sl-[a-z][a-z0-9-]*)(?=[\s>/])/g;
  let m: RegExpExecArray | null;
  while ((m = re.exec(templateText)) !== null) {
    const tagName = m[1]!;
    const start = m.index;
    let i = start + m[0].length;
    let braceDepth = 0;
    let quote: string | null = null;
    while (i < templateText.length) {
      const ch = templateText[i]!;
      if (quote) {
        if (ch === '\\') {
          i += 2;
          continue;
        }
        if (ch === quote) quote = null;
      } else {
        if (ch === '"' || ch === "'") {
          quote = ch;
        } else if (ch === '$' && templateText[i + 1] === '{') {
          braceDepth++;
          i += 2;
          continue;
        } else if (ch === '{' && braceDepth > 0) {
          braceDepth++;
        } else if (ch === '}' && braceDepth > 0) {
          braceDepth--;
        } else if (ch === '>' && braceDepth === 0) {
          i++;
          break;
        }
      }
      i++;
    }
    const rawTag = templateText.slice(start, i);
    tags.push({ tagName, start, rawTag });
  }
  return tags;
}

/**
 * Parse `// scion-a11y-ignore` directives from the raw source lines.
 * Returns:
 * - `suppressedLines`: 1-based line numbers covered by a valid suppression
 *   (the directive's own line and the immediately following line)
 * - `bareViolations`: findings for any bare `// scion-a11y-ignore` lacking a
 *   `: <reason>` explanation.
 */
function parseSuppressions(
  relPath: string,
  rawLines: string[]
): { suppressedLines: Set<number>; bareViolations: Finding[] } {
  const suppressedLines = new Set<number>();
  const bareViolations: Finding[] = [];

  for (let i = 0; i < rawLines.length; i++) {
    const lineNum = i + 1;
    const match = IGNORE_DIRECTIVE_RE.exec(rawLines[i]!);
    if (!match) continue;
    const rest = match[1] ?? '';
    const reasonMatch = /^\s*:\s*(\S.*)$/.exec(rest);
    if (!reasonMatch) {
      bareViolations.push({
        rule: 'bare-ignore-directive',
        file: relPath,
        line: lineNum,
        message: 'scion-a11y-ignore requires a non-empty reason (`// scion-a11y-ignore: <reason>`)',
      });
      continue;
    }
    suppressedLines.add(lineNum);
    suppressedLines.add(lineNum + 1);
    // Also cover an attribute on the immediately preceding line when the
    // directive sits inside a multi-line Lit interpolation (`aria-expanded=${\n // scion-a11y-ignore: ...`).
    if (lineNum > 1 && /\$\{\s*$/.test(rawLines[i - 1]!)) {
      suppressedLines.add(lineNum - 1);
    }
  }

  return { suppressedLines, bareViolations };
}

function unwrapParens(expr: ts.Expression): ts.Expression {
  let cur = expr;
  while (ts.isParenthesizedExpression(cur)) cur = cur.expression;
  return cur;
}

function isTypeofProcess(expr: ts.Expression): boolean {
  const e = unwrapParens(expr);
  if (!ts.isTypeOfExpression(e)) return false;
  const target = unwrapParens(e.expression);
  return ts.isIdentifier(target) && target.text === 'process';
}

function isUndefinedLiteral(expr: ts.Expression): boolean {
  const e = unwrapParens(expr);
  return (ts.isStringLiteral(e) || ts.isNoSubstitutionTemplateLiteral(e)) && e.text === 'undefined';
}

function isTypeofProcessComparison(left: ts.Expression, right: ts.Expression): boolean {
  return (
    (isTypeofProcess(left) && isUndefinedLiteral(right)) ||
    (isUndefinedLiteral(left) && isTypeofProcess(right))
  );
}

/** True when `expr` evaluating truthy guarantees `typeof process !== 'undefined'`. */
function guaranteesProcessDefined(expr: ts.Expression): boolean {
  const e = unwrapParens(expr);
  if (ts.isBinaryExpression(e)) {
    const op = e.operatorToken.kind;
    if (op === ts.SyntaxKind.AmpersandAmpersandToken) {
      return guaranteesProcessDefined(e.left) || guaranteesProcessDefined(e.right);
    }
    if (
      op === ts.SyntaxKind.ExclamationEqualsEqualsToken ||
      op === ts.SyntaxKind.ExclamationEqualsToken
    ) {
      return isTypeofProcessComparison(e.left, e.right);
    }
  }
  if (ts.isPrefixUnaryExpression(e) && e.operator === ts.SyntaxKind.ExclamationToken) {
    return guaranteesProcessUndefined(e.operand);
  }
  return false;
}

/** True when `expr` evaluating falsy guarantees `typeof process !== 'undefined'`. */
function guaranteesProcessUndefined(expr: ts.Expression): boolean {
  const e = unwrapParens(expr);
  if (ts.isBinaryExpression(e)) {
    const op = e.operatorToken.kind;
    if (op === ts.SyntaxKind.BarBarToken) {
      return guaranteesProcessUndefined(e.left) || guaranteesProcessUndefined(e.right);
    }
    if (op === ts.SyntaxKind.EqualsEqualsEqualsToken || op === ts.SyntaxKind.EqualsEqualsToken) {
      return isTypeofProcessComparison(e.left, e.right);
    }
  }
  if (ts.isPrefixUnaryExpression(e) && e.operator === ts.SyntaxKind.ExclamationToken) {
    return guaranteesProcessDefined(e.operand);
  }
  return false;
}

function isProcessEnvAccess(node: ts.Node): node is ts.PropertyAccessExpression {
  if (!ts.isPropertyAccessExpression(node) || node.name.text !== 'env') return false;
  const target = unwrapParens(node.expression);
  return ts.isIdentifier(target) && target.text === 'process';
}

/**
 * True if `node` sits inside an enclosing `if`, ternary (`?:`), or short-circuit
 * (`&&` / `||`) branch guarded by a `typeof process !== 'undefined'` check.
 */
function isGuardedByTypeofProcess(node: ts.Node): boolean {
  let current: ts.Node = node;
  while (current.parent) {
    const parent = current.parent;
    if (ts.isIfStatement(parent)) {
      if (current === parent.thenStatement && guaranteesProcessDefined(parent.expression)) {
        return true;
      }
      if (current === parent.elseStatement && guaranteesProcessUndefined(parent.expression)) {
        return true;
      }
    } else if (ts.isConditionalExpression(parent)) {
      if (current === parent.whenTrue && guaranteesProcessDefined(parent.condition)) {
        return true;
      }
      if (current === parent.whenFalse && guaranteesProcessUndefined(parent.condition)) {
        return true;
      }
    } else if (ts.isBinaryExpression(parent)) {
      const op = parent.operatorToken.kind;
      if (
        op === ts.SyntaxKind.AmpersandAmpersandToken &&
        current === parent.right &&
        guaranteesProcessDefined(parent.left)
      ) {
        return true;
      }
      if (
        op === ts.SyntaxKind.BarBarToken &&
        current === parent.right &&
        guaranteesProcessUndefined(parent.left)
      ) {
        return true;
      }
    }
    current = parent;
  }
  return false;
}

export function scanSource(relPath: string, rawSrc: string): Finding[] {
  const hasSlAriaCandidate =
    rawSrc.includes('<sl-') &&
    (rawSrc.includes('aria-pressed') ||
      rawSrc.includes('aria-expanded') ||
      rawSrc.includes('aria-checked') ||
      rawSrc.includes('aria-selected'));
  const hasProcessEnv = rawSrc.includes('process.env') || rawSrc.includes('process?.env');
  const hasIgnore = rawSrc.includes('scion-a11y-ignore');
  if (!hasSlAriaCandidate && !hasProcessEnv && !hasIgnore) return [];

  const rawLines = rawSrc.split('\n');
  const { suppressedLines, bareViolations } = hasIgnore
    ? parseSuppressions(relPath, rawLines)
    : { suppressedLines: new Set<number>(), bareViolations: [] };
  const findings: Finding[] = [...bareViolations];

  if (!hasSlAriaCandidate && !hasProcessEnv) return findings;

  const sf = ts.createSourceFile(relPath, rawSrc, ts.ScriptTarget.Latest, true, ts.ScriptKind.TS);

  const visit = (node: ts.Node): void => {
    // 1. shoelace-dead-host-aria (template literal markup only, excluding type literals)
    if (
      hasSlAriaCandidate &&
      (ts.isNoSubstitutionTemplateLiteral(node) || ts.isTemplateExpression(node)) &&
      !ts.isLiteralTypeNode(node.parent)
    ) {
      const { baseOffset, text } = maskTemplateMarkup(sf, rawSrc, node);
      for (const tag of extractShoelaceOpeningTags(text)) {
        const tagLine = lineOf(sf, baseOffset + tag.start);
        DEAD_HOST_ARIA_RE.lastIndex = 0;
        let m: RegExpExecArray | null;
        while ((m = DEAD_HOST_ARIA_RE.exec(tag.rawTag)) !== null) {
          const attrLine = lineOf(sf, baseOffset + tag.start + m.index);
          if (suppressedLines.has(tagLine) || suppressedLines.has(attrLine)) continue;
          findings.push({
            rule: 'shoelace-dead-host-aria',
            file: relPath,
            line: attrLine,
            message: `<${tag.tagName}> does not forward ${m[1]} to its inner control; use a native element for toggle state`,
          });
        }
      }
    }

    // 2. browser-no-unguarded-process-env
    if (hasProcessEnv && isProcessEnvAccess(node)) {
      const lineNum = lineOf(sf, node.getStart(sf));
      if (!suppressedLines.has(lineNum) && !isGuardedByTypeofProcess(node)) {
        findings.push({
          rule: 'browser-no-unguarded-process-env',
          file: relPath,
          line: lineNum,
          message: `unguarded process.env in browser module; guard with typeof process !== 'undefined'`,
        });
      }
    }

    ts.forEachChild(node, visit);
  };

  visit(sf);
  return findings;
}

describe('Shoelace dead host ARIA & browser process.env guard', () => {
  describe('shoelace-dead-host-aria fixtures', () => {
    it('flags aria-pressed on <sl-button>', () => {
      const src = `
        const tpl = html\`
          <sl-button variant="primary" aria-pressed=\${this.selected}>Option A</sl-button>
        \`;
      `;
      const findings = scanSource('fixture.ts', src);
      expect(findings).toHaveLength(1);
      expect(findings[0]).toMatchObject({
        rule: 'shoelace-dead-host-aria',
        line: 3,
      });
      expect(findings[0]!.message).toContain('aria-pressed');
    });

    it('flags aria-expanded on <sl-icon-button>', () => {
      const src = `
        const tpl = html\`
          <sl-icon-button
            name="arrows-angle-expand"
            label="Expand agents"
            aria-expanded=\${this.expanded ? 'true' : 'false'}
          ></sl-icon-button>
        \`;
      `;
      const findings = scanSource('fixture.ts', src);
      expect(findings).toHaveLength(1);
      expect(findings[0]).toMatchObject({
        rule: 'shoelace-dead-host-aria',
        line: 6,
      });
      expect(findings[0]!.message).toContain('aria-expanded');
    });

    it('flags aria-checked and aria-selected on any <sl-*> host', () => {
      const src = `
        const tpl = html\`
          <sl-checkbox aria-checked="true">Accept</sl-checkbox>
          <sl-tab aria-selected=\${this.active}>Tab 1</sl-tab>
        \`;
      `;
      const findings = scanSource('fixture.ts', src);
      expect(findings).toHaveLength(2);
      expect(findings.map((f) => f.rule)).toEqual([
        'shoelace-dead-host-aria',
        'shoelace-dead-host-aria',
      ]);
      expect(findings[0]!.message).toContain('aria-checked');
      expect(findings[1]!.message).toContain('aria-selected');
    });

    it('passes native <button aria-pressed> and <button aria-expanded>', () => {
      const src = `
        const tpl = html\`
          <button type="button" aria-pressed=\${this.selected}>Option A</button>
          <button type="button" aria-expanded=\${this.open}>Toggle</button>
        \`;
      `;
      expect(scanSource('fixture.ts', src)).toEqual([]);
    });

    it('passes aria-disabled and aria-label on <sl-button>', () => {
      const src = `
        const tpl = html\`
          <sl-button aria-disabled="true" aria-label="Save">Save</sl-button>
        \`;
      `;
      expect(scanSource('fixture.ts', src)).toEqual([]);
    });

    it('ignores attribute text inside comments and non-template string literals', () => {
      const src = `
        // <sl-button aria-pressed="true">commented out</sl-button>
        /* <sl-icon-button aria-expanded="false"></sl-icon-button> */
        const single = '<sl-button aria-pressed="true">string</sl-button>';
        const double = "<sl-checkbox aria-checked='true'></sl-checkbox>";
      `;
      expect(scanSource('fixture.ts', src)).toEqual([]);
    });

    it('does not desync after regex literals containing slashes, quotes, or backticks (ptone/scion#9894)', () => {
      const src = [
        'const leadingSlash = /^\\//;',
        'const quoteOrTick = /[\'"`]/;',
        'const tpl = html`<sl-button aria-pressed="true">After regex</sl-button>`;',
        'const mode = process.env.NODE_ENV;',
      ].join('\n');
      const findings = scanSource('fixture.ts', src);
      expect(findings).toHaveLength(2);
      expect(findings[0]).toMatchObject({ rule: 'shoelace-dead-host-aria', line: 3 });
      expect(findings[1]).toMatchObject({ rule: 'browser-no-unguarded-process-env', line: 4 });
    });

    it('still scans unclosed template literals and nested template interpolations', () => {
      const unclosed = 'const tpl = html`<sl-button aria-pressed="true">Unclosed</sl-button>';
      const unclosedFindings = scanSource('fixture.ts', unclosed);
      expect(unclosedFindings).toHaveLength(1);
      expect(unclosedFindings[0]).toMatchObject({ rule: 'shoelace-dead-host-aria', line: 1 });

      const nested = `
        const tpl = html\`
          <div>\${cond ? html\`<sl-button aria-expanded="true">Inner</sl-button>\` : nothing}</div>
        \`;
      `;
      const nestedFindings = scanSource('fixture.ts', nested);
      expect(nestedFindings).toHaveLength(1);
      expect(nestedFindings[0]).toMatchObject({ rule: 'shoelace-dead-host-aria', line: 3 });
    });
  });

  describe('browser-no-unguarded-process-env fixtures', () => {
    it('flags unguarded process.env in client code and template interpolations', () => {
      const src = `
        const mode = process.env.NODE_ENV;
        const tpl = html\`<div>\${process.env.API_URL}</div>\`;
      `;
      const findings = scanSource('fixture.ts', src);
      expect(findings).toHaveLength(2);
      expect(findings[0]).toMatchObject({ rule: 'browser-no-unguarded-process-env', line: 2 });
      expect(findings[1]).toMatchObject({ rule: 'browser-no-unguarded-process-env', line: 3 });
    });

    it('passes typeof process !== "undefined" guards (inline, block, and negated)', () => {
      const src = `
        const a = typeof process !== 'undefined' ? process.env.NODE_ENV : 'production';
        const b = typeof process !== "undefined" && process.env.DEBUG;
        let c = '';
        if (typeof process !== 'undefined') {
          c = process.env.SCION_FOO ?? '';
        }
        const d = typeof process === 'undefined' ? 'production' : process.env.NODE_ENV;
        let e = '';
        if (typeof process === 'undefined') {
          e = 'fallback';
        } else {
          e = process.env.SCION_BAR ?? '';
        }
        const f = typeof process === 'undefined' || process.env.SCION_BAZ;
        // process.env.COMMENTED
        const text = 'process.env.LITERAL';
      `;
      expect(scanSource('fixture.ts', src)).toEqual([]);
    });

    it('flags process.env after a closed sibling guard or in the unguarded branch (ptone/scion#9894)', () => {
      const src = `
        if (typeof process !== 'undefined') {
          void process.env.OK;
        }
        const sibling = process.env.LEAKED_AFTER_BLOCK;
        if (typeof process !== 'undefined') {
          void 0;
        } else {
          void process.env.LEAKED_IN_ELSE;
        }
        const badTernary = typeof process !== 'undefined' ? 'ok' : process.env.LEAKED_TERNARY;
        const badOrder = process.env.LEAKED_LHS && typeof process !== 'undefined';
        const sameLine = (typeof process !== 'undefined' ? process.env.OK : '') + process.env.LEAKED_TAIL;
      `;
      const findings = scanSource('fixture.ts', src);
      expect(findings.map((f) => ({ rule: f.rule, line: f.line }))).toEqual([
        { rule: 'browser-no-unguarded-process-env', line: 5 },
        { rule: 'browser-no-unguarded-process-env', line: 9 },
        { rule: 'browser-no-unguarded-process-env', line: 11 },
        { rule: 'browser-no-unguarded-process-env', line: 12 },
        { rule: 'browser-no-unguarded-process-env', line: 13 },
      ]);
    });
  });

  describe('inline suppression directives', () => {
    it('allows scion-a11y-ignore with a non-empty reason', () => {
      const src = `
        // scion-a11y-ignore: custom Shoelace wrapper forwards aria-expanded internally
        const tpl = html\`<sl-button aria-expanded="true">Custom</sl-button>\`;
        const tpl2 = html\`
          <sl-input
            aria-expanded=\${
              // scion-a11y-ignore: pre-existing combobox tracked for follow-up
              this.open ? 'true' : 'false'
            }
          ></sl-input>
        \`;
        // scion-a11y-ignore: build-time Vite define replaces this token
        const envVal = process.env.VITE_TOKEN;
      `;
      expect(scanSource('fixture.ts', src)).toEqual([]);
    });

    it('fails bare scion-a11y-ignore without a reason', () => {
      const src = `
        // scion-a11y-ignore
        const tpl = html\`<sl-button aria-pressed="true">Bad</sl-button>\`;
        // scion-a11y-ignore:
        const envVal = process.env.FOO;
      `;
      const findings = scanSource('fixture.ts', src);
      expect(findings.filter((f) => f.rule === 'bare-ignore-directive')).toHaveLength(2);
      expect(findings.filter((f) => f.rule === 'shoelace-dead-host-aria')).toHaveLength(1);
      expect(findings.filter((f) => f.rule === 'browser-no-unguarded-process-env')).toHaveLength(1);
    });
  });

  describe('repository scan', () => {
    it('scans web/src and reports zero violations', () => {
      const files = sourceFiles(srcDir);
      expect(files.length).toBeGreaterThan(100);

      const allFindings: string[] = [];
      for (const file of files) {
        const rel = normalizeRelPath(file);
        const findings = scanSource(rel, readFileSync(file, 'utf8'));
        for (const f of findings) {
          allFindings.push(`${f.file}:${f.line} [${f.rule}] ${f.message}`);
        }
      }
      expect(allFindings).toEqual([]);
    });
  });
});
