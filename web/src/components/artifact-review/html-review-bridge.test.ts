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

import { readFileSync } from 'node:fs';
import { dirname, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';
import { runInNewContext } from 'node:vm';
import { describe, expect, it, vi } from 'vitest';

import {
  clampFloatingButtonPosition,
  findQuoteInBlockText,
  HTML_REVIEW_PROTOCOL,
  HTMLReviewBridge,
  resolveHostThemeTokens,
} from './html-review-bridge.js';
import type {
  HTMLSelectionEvent,
  HTMLTextSelectionEvent,
  HTMLVisibleLayoutEvent,
} from './html-review-bridge.js';

describe('HTMLReviewBridge', () => {
  it('bootstraps MessageChannel, validates protocol/mountId/file/rects, and destroys cleanly', async () => {
    let transferredPort: MessagePort | null = null;
    let bootstrapMsg: Record<string, unknown> | null = null;

    const fakeIframe = {
      contentWindow: {
        postMessage(msg: Record<string, unknown>, targetOrigin: string, transfer?: Transferable[]) {
          expect(targetOrigin).toBe('*');
          bootstrapMsg = msg;
          transferredPort = (transfer?.[0] as MessagePort) ?? null;
        },
      },
    } as unknown as HTMLIFrameElement;

    const selections: HTMLSelectionEvent[] = [];
    const readySpy = vi.fn();
    const bridge = new HTMLReviewBridge({
      onReady: readySpy,
      onSelection: (sel) => selections.push(sel),
    });
    bridge.setAllowedFiles(['index.html']);

    expect(bridge.attach(fakeIframe, 'dark')).toBe(true);
    expect(bootstrapMsg).not.toBeNull();
    expect(bootstrapMsg!.type).toBe(`${HTML_REVIEW_PROTOCOL}:bootstrap`);
    expect(bootstrapMsg!.theme).toBe('dark');
    expect(typeof bootstrapMsg!.mountId).toBe('string');
    expect((bootstrapMsg!.mountId as string).length).toBe(32);
    expect(transferredPort).not.toBeNull();

    const port = transferredPort!;
    port.start();

    // Wrong mountId is rejected.
    port.postMessage({
      protocol: HTML_REVIEW_PROTOCOL,
      mountId: 'wrong-id',
      generation: bootstrapMsg!.generation,
      type: 'ready',
      file: 'index.html',
      capabilities: ['element-tag'],
    });

    // Valid ready message is accepted.
    port.postMessage({
      protocol: HTML_REVIEW_PROTOCOL,
      mountId: bootstrapMsg!.mountId,
      generation: bootstrapMsg!.generation,
      type: 'ready',
      file: 'index.html',
      capabilities: ['element-tag'],
    });

    // SEC-2: Unknown fields and oversized payloads are rejected.
    port.postMessage({
      protocol: HTML_REVIEW_PROTOCOL,
      mountId: bootstrapMsg!.mountId,
      generation: bootstrapMsg!.generation,
      type: 'selection',
      selectionKind: 'element',
      file: 'index.html',
      tag: 'hero',
      excerpt: 'ok',
      rects: [],
      extraEvilField: true,
    });
    port.postMessage({
      protocol: HTML_REVIEW_PROTOCOL,
      mountId: bootstrapMsg!.mountId,
      generation: bootstrapMsg!.generation,
      type: 'selection',
      selectionKind: 'element',
      file: 'index.html',
      tag: 'hero',
      excerpt: 'x'.repeat(20000),
      rects: [],
    });

    // Prototype-key message types must be dropped cleanly without throwing.
    port.postMessage({
      protocol: HTML_REVIEW_PROTOCOL,
      mountId: bootstrapMsg!.mountId,
      generation: bootstrapMsg!.generation,
      type: 'constructor',
    });
    port.postMessage({
      protocol: HTML_REVIEW_PROTOCOL,
      mountId: bootstrapMsg!.mountId,
      generation: bootstrapMsg!.generation,
      type: 'toString',
    });

    // Unlisted file is rejected.
    port.postMessage({
      protocol: HTML_REVIEW_PROTOCOL,
      mountId: bootstrapMsg!.mountId,
      generation: bootstrapMsg!.generation,
      type: 'selection',
      selectionKind: 'element',
      file: 'evil.html',
      tag: 'hero',
      excerpt: 'nope',
      rects: [{ x: 1, y: 2, width: 10, height: 10 }],
    });

    // Valid selection with one nonfinite rect filters out only the bad rect.
    port.postMessage({
      protocol: HTML_REVIEW_PROTOCOL,
      mountId: bootstrapMsg!.mountId,
      generation: bootstrapMsg!.generation,
      type: 'selection',
      selectionKind: 'element',
      file: 'index.html',
      tag: 'pricing-annual',
      excerpt: 'Annual Plan',
      rects: [
        { x: 10, y: 20, width: 200, height: 100 },
        { x: Number.NaN, y: 0, width: 10, height: 10 },
      ],
    });

    await vi.waitFor(() => {
      expect(readySpy).toHaveBeenCalledWith('index.html', ['element-tag']);
      expect(selections).toHaveLength(1);
    });
    expect(selections[0]).toEqual({
      selectionKind: 'element',
      file: 'index.html',
      tag: 'pricing-annual',
      excerpt: 'Annual Plan',
      rects: [{ x: 10, y: 20, width: 200, height: 100 }],
    });

    // Unconditional teardown drops subsequent messages.
    bridge.destroy();
    port.postMessage({
      protocol: HTML_REVIEW_PROTOCOL,
      mountId: bootstrapMsg!.mountId,
      generation: bootstrapMsg!.generation,
      type: 'selection',
      selectionKind: 'element',
      file: 'index.html',
      tag: 'hero',
      excerpt: 'after destroy',
      rects: [],
    });
    await new Promise((r) => setTimeout(r, 20));
    expect(selections).toHaveLength(1);
    port.close();
  });

  it('strips control and bidi formatting characters from excerpts and rejects unsafe file/tag values', async () => {
    let transferredPort: MessagePort | null = null;
    let bootstrapMsg: Record<string, unknown> | null = null;

    const fakeIframe = {
      contentWindow: {
        postMessage(
          msg: Record<string, unknown>,
          _targetOrigin: string,
          transfer?: Transferable[]
        ) {
          bootstrapMsg = msg;
          transferredPort = (transfer?.[0] as MessagePort) ?? null;
        },
      },
    } as unknown as HTMLIFrameElement;

    const selections: HTMLSelectionEvent[] = [];
    const bridge = new HTMLReviewBridge({
      onSelection: (sel) => selections.push(sel),
    });

    expect(bridge.attach(fakeIframe, 'light')).toBe(true);
    const port = transferredPort!;
    port.start();

    const base = {
      protocol: HTML_REVIEW_PROTOCOL,
      mountId: bootstrapMsg!.mountId,
      generation: bootstrapMsg!.generation,
      type: 'selection',
      selectionKind: 'element',
      rects: [{ x: 1, y: 2, width: 30, height: 15 }],
    };

    // Unsafe file or tag with control/bidi characters is rejected even without allowedFiles.
    port.postMessage({ ...base, file: 'index\u202E.html', tag: 'hero', excerpt: 'bad file bidi' });
    port.postMessage({ ...base, file: 'index.html\u0000', tag: 'hero', excerpt: 'bad file nul' });
    port.postMessage({ ...base, file: 'index.html', tag: 'hero\u2066', excerpt: 'bad tag bidi' });
    port.postMessage({ ...base, file: 'index.html', tag: 'hero\u0007', excerpt: 'bad tag ctrl' });

    // Excerpt containing U+202E, U+2066, U+200B, and NUL is cleaned before delivery.
    port.postMessage({
      ...base,
      file: 'index.html',
      tag: 'hero-title',
      excerpt: 'Hello\u202E \u2066World\u200B!\u0000',
    });

    // Valid multi-line excerpt passes cleanly with normalized whitespace.
    port.postMessage({
      ...base,
      file: 'index.html',
      tag: 'pricing-card',
      excerpt: 'Annual\tPlan\n$99/yr',
    });

    await vi.waitFor(() => {
      expect(selections).toHaveLength(2);
    });
    expect(selections[0]).toEqual({
      selectionKind: 'element',
      file: 'index.html',
      tag: 'hero-title',
      excerpt: 'Hello World!',
      rects: [{ x: 1, y: 2, width: 30, height: 15 }],
    });
    expect(selections[1]).toEqual({
      selectionKind: 'element',
      file: 'index.html',
      tag: 'pricing-card',
      excerpt: 'Annual Plan $99/yr',
      rects: [{ x: 1, y: 2, width: 30, height: 15 }],
    });

    bridge.destroy();
    port.close();
  });

  it('rejects stale mounts after re-attach, oversized nested values, and unexpected transferred ports', async () => {
    const ports: MessagePort[] = [];
    const bootstraps: Record<string, unknown>[] = [];

    const fakeIframe = {
      contentWindow: {
        postMessage(
          msg: Record<string, unknown>,
          _targetOrigin: string,
          transfer?: Transferable[]
        ) {
          bootstraps.push(msg);
          if (transfer?.[0]) {
            ports.push(transfer[0] as MessagePort);
          }
        },
      },
    } as unknown as HTMLIFrameElement;

    const selections: HTMLSelectionEvent[] = [];
    const bridge = new HTMLReviewBridge({
      onSelection: (sel) => selections.push(sel),
    });

    // Attach generation 1, then re-attach generation 2.
    expect(bridge.attach(fakeIframe, 'light')).toBe(true);
    expect(bridge.attach(fakeIframe, 'light')).toBe(true);
    expect(ports).toHaveLength(2);
    const stalePort = ports[0];
    const activePort = ports[1];
    stalePort.start();
    activePort.start();

    // Message on stale mount port (gen 1) must be dropped.
    stalePort.postMessage({
      protocol: HTML_REVIEW_PROTOCOL,
      mountId: bootstraps[0].mountId,
      generation: bootstraps[0].generation,
      type: 'selection',
      selectionKind: 'element',
      file: 'index.html',
      tag: 'stale-card',
      excerpt: 'from stale mount',
      rects: [],
    });

    // Stale generation sent on active port must also be dropped.
    activePort.postMessage({
      protocol: HTML_REVIEW_PROTOCOL,
      mountId: bootstraps[1].mountId,
      generation: bootstraps[0].generation,
      type: 'selection',
      selectionKind: 'element',
      file: 'index.html',
      tag: 'stale-gen',
      excerpt: 'wrong generation',
      rects: [],
    });

    // Deeply nested value (> depth 4) must be rejected.
    activePort.postMessage({
      protocol: HTML_REVIEW_PROTOCOL,
      mountId: bootstraps[1].mountId,
      generation: bootstraps[1].generation,
      type: 'selection',
      selectionKind: 'element',
      file: 'index.html',
      tag: 'deep-nest',
      excerpt: 'ok',
      rects: [[[[[{ x: 1 }]]]]],
    });

    // Unexpected transferred MessagePort on MessagePort must be rejected.
    const extraChannel = new MessageChannel();
    activePort.postMessage(
      {
        protocol: HTML_REVIEW_PROTOCOL,
        mountId: bootstraps[1].mountId,
        generation: bootstraps[1].generation,
        type: 'selection',
        selectionKind: 'element',
        file: 'index.html',
        tag: 'transferred-port',
        excerpt: 'ok',
        rects: [],
      },
      [extraChannel.port2]
    );

    // Valid message on active port (gen 2) succeeds, proving all prior ones were dropped.
    activePort.postMessage({
      protocol: HTML_REVIEW_PROTOCOL,
      mountId: bootstraps[1].mountId,
      generation: bootstraps[1].generation,
      type: 'selection',
      selectionKind: 'element',
      file: 'index.html',
      tag: 'active-card',
      excerpt: 'valid',
      rects: [],
    });

    await vi.waitFor(() => {
      expect(selections).toHaveLength(1);
    });
    expect(selections[0].tag).toBe('active-card');

    extraChannel.port1.close();
    bridge.destroy();
    stalePort.close();
    activePort.close();
  });

  it('handles untagged element selections, text ranges with emoji scalar offsets, and rejects invalid paths/offsets', async () => {
    let transferredPort: MessagePort | null = null;
    let bootstrapMsg: Record<string, unknown> | null = null;

    const fakeIframe = {
      contentWindow: {
        postMessage(
          msg: Record<string, unknown>,
          _targetOrigin: string,
          transfer?: Transferable[]
        ) {
          bootstrapMsg = msg;
          transferredPort = (transfer?.[0] as MessagePort) ?? null;
        },
      },
    } as unknown as HTMLIFrameElement;

    const selections: HTMLSelectionEvent[] = [];
    const textSelections: HTMLTextSelectionEvent[] = [];
    const bridge = new HTMLReviewBridge({
      onSelection: (s) => selections.push(s),
      onTextSelection: (ts) => textSelections.push(ts),
    });
    bridge.setAllowedFiles(['index.html']);
    expect(bridge.attach(fakeIframe, 'light')).toBe(true);
    expect(bootstrapMsg!.tokens).toBeDefined();

    const port = transferredPort!;
    port.start();
    const env = {
      protocol: HTML_REVIEW_PROTOCOL,
      mountId: bootstrapMsg!.mountId,
      generation: bootstrapMsg!.generation,
    };

    // Untagged element with elementPath > 64 is rejected.
    port.postMessage({
      ...env,
      type: 'selection',
      selectionKind: 'element',
      file: 'index.html',
      tag: '',
      elementPath: Array.from({ length: 65 }, () => 0),
      excerpt: 'too deep',
      rects: [],
    });

    // Valid untagged element with bounded path, relative point, and nearestTag.
    port.postMessage({
      ...env,
      type: 'selection',
      selectionKind: 'element',
      file: 'index.html',
      tag: '',
      elementPath: [1, 2, 0],
      point: { x: 0.4, y: 0.6 },
      nearestTag: 'pricing-annual',
      nearestTagExcerpt: 'Annual Plan',
      excerpt: 'Monthly note',
      rects: [{ x: 10, y: 20, width: 100, height: 30 }],
    });

    // Text selection with mismatched scalar offset length is rejected.
    port.postMessage({
      ...env,
      type: 'textSelection',
      file: 'index.html',
      elementPath: [1, 0],
      quote: '🚀 ok',
      prefix: 'Hi ',
      suffix: '!',
      startOffset: 3,
      endOffset: 9, // wrong: '🚀 ok' is 4 Unicode scalars, not 6
      rects: [{ x: 10, y: 20, width: 40, height: 14 }],
    });

    // Valid text selection with multi-byte emoji preserves exact quote and half-open scalar offsets.
    port.postMessage({
      ...env,
      type: 'textSelection',
      file: 'index.html',
      elementPath: [1, 0],
      quote: '🚀 ok',
      prefix: 'Hi ',
      suffix: '!',
      startOffset: 3,
      endOffset: 7,
      nearestTag: 'hero',
      rects: [{ x: 10, y: 20, width: 40, height: 14 }],
      anchorRect: { x: 10, y: 20, width: 40, height: 14 },
    });

    await vi.waitFor(() => {
      expect(selections).toHaveLength(1);
      expect(textSelections).toHaveLength(1);
    });
    expect(selections[0].elementPath).toEqual([1, 2, 0]);
    expect(selections[0].point).toEqual({ x: 0.4, y: 0.6 });
    expect(selections[0].nearestTag).toBe('pricing-annual');
    expect(textSelections[0].quote).toBe('🚀 ok');
    expect(textSelections[0].startOffset).toBe(3);
    expect(textSelections[0].endOffset).toBe(7);

    bridge.destroy();
    port.close();
  });

  it('verifies quotes with prefix/suffix disambiguation and clamps floating button bounds', () => {
    expect(findQuoteInBlockText('Hello 🚀 world!', '🚀 world', 'Hello ', '!')).toEqual({
      startOffset: 6,
      endOffset: 13,
    });
    // Repeated quote disambiguated by prefix/suffix.
    expect(
      findQuoteInBlockText('one month then one month later', 'one month', 'then ', ' later')
    ).toEqual({
      startOffset: 15,
      endOffset: 24,
    });
    // Ambiguous repeated quote without context returns null.
    expect(findQuoteInBlockText('one month and one month', 'one month', '', '')).toBeNull();
    // Changed quote returns null without matching unrelated words.
    expect(findQuoteInBlockText('two months total', 'one month', '', '')).toBeNull();

    // Floating button clamps within frame bounds and falls back to null when frame is too small.
    const pos = clampFloatingButtonPosition({ x: 450, y: 380, width: 80, height: 20 }, 500, 400);
    expect(pos).not.toBeNull();
    expect(pos!.left).toBeLessThanOrEqual(500 - 132 - 8);
    expect(pos!.top).toBeLessThan(380); // placed above when bottom overflows
    expect(
      clampFloatingButtonPosition({ x: 10, y: 10, width: 20, height: 20 }, 100, 40)
    ).toBeNull();

    // Shared theme token resolver returns a plain token map (empty when scheme differs from host).
    expect(typeof resolveHostThemeTokens('light')).toBe('object');
    expect(typeof resolveHostThemeTokens('dark')).toBe('object');
  });

  it('accepts valid visibleLayout snapshots and rejects >100 total rects, bad capabilities, NUL bytes, and invalid files (INV-1, INV-2)', async () => {
    let transferredPort: MessagePort | null = null;
    let bootstrapMsg: Record<string, unknown> | null = null;

    const fakeIframe = {
      contentWindow: {
        postMessage(
          msg: Record<string, unknown>,
          _targetOrigin: string,
          transfer?: Transferable[]
        ) {
          bootstrapMsg = msg;
          transferredPort = (transfer?.[0] as MessagePort) ?? null;
        },
      },
    } as unknown as HTMLIFrameElement;

    const readyEvents: Array<{ file: string; caps: string[] }> = [];
    const layouts: HTMLVisibleLayoutEvent[] = [];
    const bridge = new HTMLReviewBridge({
      onReady: (file, caps) => readyEvents.push({ file, caps }),
      onVisibleLayout: (ev) => layouts.push(ev),
    });
    bridge.setAllowedFiles(['index.html']);
    expect(bridge.attach(fakeIframe, 'system')).toBe(true);

    const port = transferredPort!;
    port.start();
    const env = {
      protocol: HTML_REVIEW_PROTOCOL,
      mountId: bootstrapMsg!.mountId,
      generation: bootstrapMsg!.generation,
    };

    // Reject ready with control char capability.
    port.postMessage({
      ...env,
      type: 'ready',
      file: 'index.html',
      capabilities: ['visible-layout', 'bad\u0007cap'],
    });

    // Reject ready with > 32 capabilities.
    port.postMessage({
      ...env,
      type: 'ready',
      file: 'index.html',
      capabilities: Array.from({ length: 33 }, (_, i) => `cap-${i}`),
    });

    // Valid ready with visible-layout capability.
    port.postMessage({
      ...env,
      type: 'ready',
      file: 'index.html',
      capabilities: ['element-tag', 'visible-layout'],
    });

    // Reject visibleLayout with > 100 total rects across nested tags + blocks + lines.
    port.postMessage({
      ...env,
      type: 'visibleLayout',
      file: 'index.html',
      tags: Array.from({ length: 50 }, (_, i) => ({
        tag: `t${i}`,
        rect: { x: 0, y: i, width: 10, height: 10 },
      })),
      blocks: [
        {
          elementPath: [1, 0],
          rect: { x: 0, y: 0, width: 100, height: 100 },
          text: 'hello',
          lines: Array.from({ length: 50 }, (_, i) => ({
            start: 0,
            end: 5,
            x: 0,
            y: i,
            width: 50,
            height: 10,
          })),
        },
      ],
      ambiguousTags: [],
    });

    // Reject visibleLayout with invalid file outside allowedFiles.
    port.postMessage({
      ...env,
      type: 'visibleLayout',
      file: '../etc/passwd',
      tags: [],
      blocks: [],
      ambiguousTags: [],
    });

    // Reject visibleLayout with NUL byte in text.
    port.postMessage({
      ...env,
      type: 'visibleLayout',
      file: 'index.html',
      tags: [],
      blocks: [
        {
          elementPath: [1, 0],
          rect: { x: 0, y: 0, width: 50, height: 20 },
          text: 'bad\0text',
        },
      ],
      ambiguousTags: [],
    });

    // Reject visibleLayout with unknown field on nested tag item.
    port.postMessage({
      ...env,
      type: 'visibleLayout',
      file: 'index.html',
      tags: [
        {
          tag: 'pricing-annual',
          rect: { x: 0, y: 0, width: 50, height: 20 },
          extraField: 'nope',
        },
      ],
      blocks: [],
      ambiguousTags: [],
    });

    // Valid visibleLayout passes.
    port.postMessage({
      ...env,
      type: 'visibleLayout',
      file: 'index.html',
      tags: [{ tag: 'pricing-annual', rect: { x: 10, y: 20, width: 200, height: 80 } }],
      blocks: [
        {
          elementPath: [1, 2],
          rect: { x: 10, y: 120, width: 200, height: 40 },
          nearestTag: 'pricing-annual',
          text: 'Annual pricing copy',
          lines: [{ start: 0, end: 19, x: 10, y: 120, width: 180, height: 18 }],
        },
      ],
      ambiguousTags: ['dup-tag'],
    });

    await vi.waitFor(() => {
      expect(readyEvents).toHaveLength(1);
      expect(layouts).toHaveLength(1);
    });
    expect(readyEvents[0].caps).toEqual(['element-tag', 'visible-layout']);
    expect(layouts[0].tags).toHaveLength(1);
    expect(layouts[0].blocks[0].lines).toHaveLength(1);
    expect(layouts[0].ambiguousTags).toEqual(['dup-tag']);

    // Worst-case helper-max snapshot (20 tags + 30 blocks x 136 chars, path depth 10,
    // 1 line each = 80 total rects, 4080 chars <= 4096 helper cap) fits under 32 KiB.
    port.postMessage({
      ...env,
      type: 'visibleLayout',
      file: 'index.html',
      tags: Array.from({ length: 20 }, (_, i) => ({
        tag: `card-${i}`,
        rect: { x: 10, y: i * 20, width: 200, height: 18 },
        elementPath: [1, 0, i],
      })),
      blocks: Array.from({ length: 30 }, (_, i) => ({
        elementPath: [1, 0, 0, 0, 0, 0, 0, 0, 0, i],
        rect: { x: 10, y: i * 20, width: 300, height: 18 },
        nearestTag: `card-${i % 20}`,
        text: 'a'.repeat(136),
        lines: [{ start: 0, end: 136, x: 10, y: i * 20, width: 300, height: 18 }],
      })),
      ambiguousTags: [],
    });

    await vi.waitFor(() => {
      expect(layouts).toHaveLength(2);
    });
    expect(layouts[1].tags).toHaveLength(20);
    expect(layouts[1].blocks).toHaveLength(30);

    bridge.destroy();
    port.close();
  });

  it('accepts dense-table visibleLayout snapshots above 32 KiB estimate while rejecting and warning on over-budget payloads', async () => {
    let transferredPort: MessagePort | null = null;
    let bootstrapMsg: Record<string, unknown> | null = null;

    const fakeIframe = {
      contentWindow: {
        postMessage(
          msg: Record<string, unknown>,
          _targetOrigin: string,
          transfer?: Transferable[]
        ) {
          bootstrapMsg = msg;
          transferredPort = (transfer?.[0] as MessagePort) ?? null;
        },
      },
    } as unknown as HTMLIFrameElement;

    const layouts: HTMLVisibleLayoutEvent[] = [];
    const rejectedReasons: Array<'budget' | 'invalid'> = [];
    const selections: HTMLSelectionEvent[] = [];
    const warnSpy = vi.spyOn(console, 'warn').mockImplementation(() => {});

    try {
      const bridge = new HTMLReviewBridge({
        onVisibleLayout: (ev) => layouts.push(ev),
        onVisibleLayoutRejected: (reason) => rejectedReasons.push(reason),
        onSelection: (sel) => selections.push(sel),
      });
      bridge.setAllowedFiles(['index.html']);
      expect(bridge.attach(fakeIframe, 'system')).toBe(true);

      const port = transferredPort!;
      port.start();
      const env = {
        protocol: HTML_REVIEW_PROTOCOL,
        mountId: bootstrapMsg!.mountId,
        generation: bootstrapMsg!.generation,
      };

      // Dense dashboard table snapshot: 7 tags + 30 blocks + 60 lines (97 <= 100 rects,
      // 3000 text chars <= 4096 helper cap, ~14 KiB JSON, ~34 KiB structured-clone estimate).
      const denseTablePayload = {
        ...env,
        type: 'visibleLayout',
        file: 'index.html',
        tags: Array.from({ length: 7 }, (_, i) => ({
          tag: i === 0 ? 'regional-units-north' : `regional-units-${i}`,
          rect: { x: 120, y: 200 + i * 56, width: 88, height: 52 },
          elementPath: [1, 0, 2, 1, 0, 1, i, 2],
        })),
        blocks: Array.from({ length: 30 }, (_, i) => ({
          elementPath: [1, 0, 2, 1, 0, 1, Math.floor(i / 5), i % 5, 0, 1],
          rect: { x: 120 + (i % 5) * 90, y: 200 + Math.floor(i / 5) * 56, width: 88, height: 52 },
          nearestTag: i === 0 ? 'regional-units-north' : `regional-units-${i % 7}`,
          text: `North region metric row ${i}: ${'140 '.repeat(18)}`.slice(0, 100),
          lines: [
            {
              start: 0,
              end: 50,
              x: 120 + (i % 5) * 90,
              y: 200 + Math.floor(i / 5) * 56,
              width: 84,
              height: 20,
            },
            {
              start: 50,
              end: 100,
              x: 120 + (i % 5) * 90,
              y: 222 + Math.floor(i / 5) * 56,
              width: 84,
              height: 20,
            },
          ],
        })),
        ambiguousTags: [],
      };
      expect(JSON.stringify(denseTablePayload).length).toBeLessThan(20 * 1024);
      port.postMessage(denseTablePayload);

      // Oversized visibleLayout payload (> 96 KiB budget) must still be rejected with a warning.
      port.postMessage({
        ...env,
        type: 'visibleLayout',
        file: 'index.html',
        tags: [],
        blocks: [
          {
            elementPath: [1, 0],
            rect: { x: 0, y: 0, width: 100, height: 20 },
            text: 'x'.repeat(50000),
          },
        ],
        ambiguousTags: [],
      });

      // Non-visibleLayout messages must keep the 32 KiB MAX_MESSAGE_BYTES bound and warn.
      port.postMessage({
        ...env,
        type: 'selection',
        selectionKind: 'element',
        file: 'index.html',
        tag: 'regional-units-north',
        excerpt: 'x'.repeat(20000),
        rects: [],
      });

      await vi.waitFor(() => {
        expect(layouts).toHaveLength(1);
        expect(rejectedReasons).toEqual(['budget']);
        expect(warnSpy).toHaveBeenCalledTimes(2);
      });
      expect(layouts[0].tags.some((t) => t.tag === 'regional-units-north')).toBe(true);
      expect(layouts[0].blocks).toHaveLength(30);
      expect(selections).toHaveLength(0);
      expect(warnSpy.mock.calls[0]?.[0]).toContain('visibleLayout');
      expect(warnSpy.mock.calls[1]?.[0]).toContain('selection');

      bridge.destroy();
      port.close();
    } finally {
      warnSpy.mockRestore();
    }
  });

  it('caches UTF-16 offset table in scion-review-helper.js scalarToUtf16Offset for surrogate-pair strings', () => {
    const here = dirname(fileURLToPath(import.meta.url));
    const helperSrc = readFileSync(
      resolve(here, '../../../../pkg/artifacts/testdata/html-review/scion-review-helper.js'),
      'utf8'
    );
    const match = helperSrc.match(
      /function scalarToUtf16Offset\(scalars, scalarIdx\)\s*\{[\s\S]*?\n {2}\}/
    );
    expect(match).not.toBeNull();
    const fn = runInNewContext(`(${match![0]})`) as (
      scalars: string[] & { _offsets?: number[] },
      scalarIdx: number
    ) => number;

    const scalars = Array.from('Hi 🚀 ok 🎉!') as string[] & { _offsets?: number[] };
    expect(scalars._offsets).toBeUndefined();
    expect(fn(scalars, 0)).toBe(0);
    expect(scalars._offsets).toBeDefined();
    const cachedRef = scalars._offsets;
    expect(fn(scalars, 3)).toBe(3);
    expect(fn(scalars, 4)).toBe(5);
    expect(fn(scalars, 8)).toBe(9);
    expect(fn(scalars, 9)).toBe(11);
    expect(fn(scalars, scalars.length)).toBe('Hi 🚀 ok 🎉!'.length);
    expect(fn(scalars, -5)).toBe(0);
    expect(fn(scalars, 999)).toBe('Hi 🚀 ok 🎉!'.length);
    expect(scalars._offsets).toBe(cachedRef);
  });

  it('preserves pending visibleLayout timer across keyup and selectionchange in scion-review-helper.js', () => {
    vi.useFakeTimers();
    try {
      const here = dirname(fileURLToPath(import.meta.url));
      const helperSrc = readFileSync(
        resolve(here, '../../../../pkg/artifacts/testdata/html-review/scion-review-helper.js'),
        'utf8'
      );

      const windowListeners = new Map<string, Array<(e: unknown) => void>>();
      const docListeners = new Map<string, Array<(e: unknown) => void>>();
      const addTo =
        (map: Map<string, Array<(e: unknown) => void>>) =>
        (type: string, fn: (e: unknown) => void) => {
          const list = map.get(type) ?? [];
          list.push(fn);
          map.set(type, list);
        };
      const removeFrom =
        (map: Map<string, Array<(e: unknown) => void>>) =>
        (type: string, fn: (e: unknown) => void) => {
          const list = map.get(type);
          if (!list) return;
          const idx = list.indexOf(fn);
          if (idx >= 0) list.splice(idx, 1);
        };

      const fakeParent = {};
      const fakeBody = {
        nodeType: 1,
        tagName: 'BODY',
        children: [] as unknown[],
        parentElement: null as unknown,
        hasAttribute: () => false,
        getAttribute: () => null,
        isContentEditable: false,
      };
      const fakeDocEl = {
        nodeType: 1,
        tagName: 'HTML',
        clientWidth: 1200,
        clientHeight: 844,
        children: [fakeBody],
        parentElement: null,
        hasAttribute: () => false,
        getAttribute: () => null,
        isContentEditable: false,
        setAttribute: () => {},
        removeAttribute: () => {},
        style: { setProperty: () => {}, removeProperty: () => {} },
      };
      fakeBody.parentElement = fakeDocEl;

      const fakeRow = {
        nodeType: 1,
        tagName: 'TR',
        parentElement: fakeBody,
        children: [],
        hasAttribute: (k: string) => k === 'data-review-id',
        getAttribute: (k: string) => (k === 'data-review-id' ? 'site-tickets-ridge' : null),
        isContentEditable: false,
        getBoundingClientRect: () => ({ left: 100, top: 665, width: 80, height: 24 }),
      };
      fakeBody.children = [fakeRow];

      let mutationCb: (() => void) | null = null;
      class FakeMutationObserver {
        constructor(cb: () => void) {
          mutationCb = cb;
        }
        observe() {}
        disconnect() {
          mutationCb = null;
        }
      }

      const fakeDocument = {
        documentElement: fakeDocEl,
        body: fakeBody,
        activeElement: fakeBody,
        addEventListener: addTo(docListeners),
        removeEventListener: removeFrom(docListeners),
        querySelectorAll: (sel: string) => (sel === '[data-review-id]' ? [fakeRow] : []),
        createTreeWalker: () => ({ nextNode: () => null }),
      };
      const fakeWindow = {
        parent: fakeParent,
        innerWidth: 1200,
        innerHeight: 844,
        location: { pathname: '/index.html' },
        addEventListener: addTo(windowListeners),
        removeEventListener: removeFrom(windowListeners),
        getSelection: () => null,
        getComputedStyle: () => ({ display: 'table-row', visibility: 'visible' }),
      };

      runInNewContext(helperSrc, {
        window: fakeWindow,
        document: fakeDocument,
        MutationObserver: FakeMutationObserver,
        NodeFilter: {
          SHOW_ELEMENT: 1,
          SHOW_TEXT: 4,
          FILTER_ACCEPT: 1,
          FILTER_REJECT: 2,
          FILTER_SKIP: 3,
        },
        setTimeout,
        clearTimeout,
        Date,
      });

      const posted: Array<Record<string, unknown>> = [];
      const fakePort = {
        onmessage: null as ((e: unknown) => void) | null,
        start: () => {},
        close: () => {},
        postMessage: (msg: Record<string, unknown>) => posted.push(msg),
      };

      for (const fn of windowListeners.get('message') ?? []) {
        fn({
          source: fakeParent,
          data: { type: `${HTML_REVIEW_PROTOCOL}:bootstrap`, mountId: 'm1', generation: 1 },
          ports: [fakePort],
        });
      }

      expect(posted.filter((m) => m.type === 'visibleLayout')).toHaveLength(1);
      expect(mutationCb).not.toBeNull();

      // Advance past throttle window, then simulate quick Enter: DOM mutation on keydown
      // schedules layoutTimer, followed immediately by keyup before layoutTimer fires.
      vi.advanceTimersByTime(100);
      mutationCb!();
      for (const fn of docListeners.get('keyup') ?? []) {
        fn({ key: 'Enter' });
      }
      vi.advanceTimersByTime(200);
      expect(posted.filter((m) => m.type === 'visibleLayout')).toHaveLength(2);

      // Same check when selectionchange fires while layoutTimer is pending.
      vi.advanceTimersByTime(100);
      mutationCb!();
      for (const fn of docListeners.get('selectionchange') ?? []) {
        fn({});
      }
      vi.advanceTimersByTime(200);
      expect(posted.filter((m) => m.type === 'visibleLayout')).toHaveLength(3);
    } finally {
      vi.useRealTimers();
    }
  });
});
