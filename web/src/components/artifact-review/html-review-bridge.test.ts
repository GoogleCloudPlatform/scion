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

import { describe, expect, it, vi } from 'vitest';

import { HTML_REVIEW_PROTOCOL, HTMLReviewBridge } from './html-review-bridge.js';
import type { HTMLSelectionEvent } from './html-review-bridge.js';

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
});
