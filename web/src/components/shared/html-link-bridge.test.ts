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

import { afterEach, describe, expect, it, vi } from 'vitest';
import {
  HTML_LINK_POST_CLOSE_COOLDOWN_MS,
  HTML_LINK_PROTOCOL,
  HTML_LINK_RATE_LIMIT_MAX,
  HTML_LINK_RATE_LIMIT_WINDOW_MS,
  HtmlLinkBridge,
} from './html-link-bridge.js';

const UUID = '11111111-2222-3333-4444-555555555555';
const UUID_UPPER = '11111111-2222-3333-4444-55555555555A';

function makeFakeIframe() {
  const postMessage = vi.fn();
  const contentWindow = { postMessage } as unknown as Window;
  const iframe = { contentWindow } as unknown as HTMLIFrameElement;
  return { iframe, contentWindow, postMessage };
}

function sendMsg(opts: {
  source: MessageEventSource | null;
  origin: string;
  data: unknown;
}): void {
  const event = new MessageEvent('message', {
    source: opts.source,
    origin: opts.origin,
    data: opts.data,
  });
  window.dispatchEvent(event);
}

describe('HtmlLinkBridge (scion.links.v1)', () => {
  const bridges: HtmlLinkBridge[] = [];
  afterEach(() => {
    for (const b of bridges.splice(0)) b.detach();
  });

  it('accepts a valid scion.links.v1 open-attachment message, normalizes UUID, and sends zero reply', () => {
    const { iframe, contentWindow, postMessage } = makeFakeIframe();
    const opened: string[] = [];
    const bridge = new HtmlLinkBridge({
      getIframe: () => iframe,
      onOpenAttachment: (id) => opened.push(id),
      isUserActive: () => true,
    });
    bridges.push(bridge);
    bridge.attach();

    sendMsg({
      source: contentWindow,
      origin: 'null',
      data: {
        protocol: HTML_LINK_PROTOCOL,
        type: 'open-attachment',
        attachmentId: UUID_UPPER,
      },
    });

    expect(opened).toEqual([UUID_UPPER.toLowerCase()]);
    expect(postMessage).not.toHaveBeenCalled();
  });

  it('fails closed when navigator.userActivation is undefined (default isUserActive)', () => {
    const { iframe, contentWindow } = makeFakeIframe();
    const opened: string[] = [];
    const origDesc = Object.getOwnPropertyDescriptor(navigator, 'userActivation');
    Object.defineProperty(navigator, 'userActivation', {
      configurable: true,
      get: () => undefined,
    });
    try {
      const bridge = new HtmlLinkBridge({
        getIframe: () => iframe,
        onOpenAttachment: (id) => opened.push(id),
      });
      bridges.push(bridge);
      bridge.attach();

      sendMsg({
        source: contentWindow,
        origin: 'null',
        data: {
          protocol: HTML_LINK_PROTOCOL,
          type: 'open-attachment',
          attachmentId: UUID,
        },
      });
      expect(opened).toEqual([]);
    } finally {
      if (origDesc) {
        Object.defineProperty(navigator, 'userActivation', origDesc);
      } else {
        delete (navigator as unknown as Record<string, unknown>).userActivation;
      }
    }
  });

  it('rejects wrong source, null source, non-null origin, extra/proto keys, non-plain objects, and malformed UUIDs', () => {
    const { iframe, contentWindow } = makeFakeIframe();
    const otherWindow = {} as unknown as Window;
    const opened: string[] = [];
    const bridge = new HtmlLinkBridge({
      getIframe: () => iframe,
      onOpenAttachment: (id) => opened.push(id),
      isUserActive: () => true,
    });
    bridges.push(bridge);
    bridge.attach();

    const valid = { protocol: HTML_LINK_PROTOCOL, type: 'open-attachment', attachmentId: UUID };

    // Wrong source / null source
    sendMsg({ source: otherWindow, origin: 'null', data: valid });
    sendMsg({ source: null, origin: 'null', data: valid });
    // Wrong origin
    sendMsg({ source: contentWindow, origin: 'https://example.com', data: valid });
    sendMsg({ source: contentWindow, origin: '', data: valid });
    // Non-plain / extra keys / prototype pollution
    sendMsg({ source: contentWindow, origin: 'null', data: null });
    sendMsg({ source: contentWindow, origin: 'null', data: [] });
    sendMsg({
      source: contentWindow,
      origin: 'null',
      data: { ...valid, extra: true },
    });
    class Custom {
      protocol = HTML_LINK_PROTOCOL;
      type = 'open-attachment';
      attachmentId = UUID;
    }
    sendMsg({ source: contentWindow, origin: 'null', data: new Custom() });
    // Wrong protocol / type
    sendMsg({
      source: contentWindow,
      origin: 'null',
      data: { protocol: 'scion.review.v1', type: 'open-attachment', attachmentId: UUID },
    });
    sendMsg({
      source: contentWindow,
      origin: 'null',
      data: { protocol: HTML_LINK_PROTOCOL, type: 'other', attachmentId: UUID },
    });
    // Malformed UUIDs
    for (const badId of [
      'not-a-uuid',
      `${UUID}/../x`,
      `${UUID}?x=1`,
      '11111111-2222-3333-4444-55555555555',
      123,
    ]) {
      sendMsg({
        source: contentWindow,
        origin: 'null',
        data: { protocol: HTML_LINK_PROTOCOL, type: 'open-attachment', attachmentId: badId },
      });
    }

    expect(opened).toEqual([]);

    // Null-prototype plain object is accepted
    const nullProto = Object.assign(Object.create(null), valid);
    sendMsg({ source: contentWindow, origin: 'null', data: nullProto });
    expect(opened).toEqual([UUID]);
  });

  it('enforces user activation, single-open guard, post-close cooldown, and sliding-window rate limit', () => {
    const { iframe, contentWindow } = makeFakeIframe();
    const opened: string[] = [];
    let userActive = false;
    let previewOpen = false;
    let clock = 1000;

    const bridge = new HtmlLinkBridge({
      getIframe: () => iframe,
      onOpenAttachment: (id) => opened.push(id),
      isUserActive: () => userActive,
      isPreviewOpen: () => previewOpen,
      now: () => clock,
    });
    bridges.push(bridge);
    bridge.attach();

    const fire = () =>
      sendMsg({
        source: contentWindow,
        origin: 'null',
        data: { protocol: HTML_LINK_PROTOCOL, type: 'open-attachment', attachmentId: UUID },
      });

    // Inactive userActivation -> dropped
    fire();
    expect(opened).toHaveLength(0);

    // Active, but preview already open -> dropped
    userActive = true;
    previewOpen = true;
    fire();
    expect(opened).toHaveLength(0);

    // Preview closes -> cooldown blocks immediate reopen
    previewOpen = false;
    bridge.notifyPreviewClosed();
    clock += HTML_LINK_POST_CLOSE_COOLDOWN_MS - 1;
    fire();
    expect(opened).toHaveLength(0);

    // After cooldown -> allowed up to rate limit max
    clock += 1;
    for (let i = 0; i < HTML_LINK_RATE_LIMIT_MAX + 2; i++) {
      fire();
      clock += 10;
    }
    expect(opened).toHaveLength(HTML_LINK_RATE_LIMIT_MAX);

    // After sliding window expires -> allowed again
    clock += HTML_LINK_RATE_LIMIT_WINDOW_MS;
    fire();
    expect(opened).toHaveLength(HTML_LINK_RATE_LIMIT_MAX + 1);
  });
});
