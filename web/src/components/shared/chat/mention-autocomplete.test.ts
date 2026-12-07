import { afterEach, describe, expect, it } from 'vitest';
import {
  ScionMentionAutocomplete,
  clipTopAbove,
  dropdownMaxHeight,
} from './mention-autocomplete.js';

describe('mention candidate deduplication', () => {
  it('keeps the agent mention slug while removing a member with the same normalized slug', () => {
    const autocomplete = new ScionMentionAutocomplete();
    autocomplete.agents = [
      { id: 'agent-1', name: 'Coder One', slug: 'Coder One' },
    ] as typeof autocomplete.agents;
    autocomplete.members = [
      { id: 'member-1', name: 'Coder One', email: 'coder@example.com', kind: 'agent' },
    ];

    const candidates = autocomplete['matchCandidates']('');

    expect(candidates).toHaveLength(1);
    expect(candidates[0].slug).toBe('Coder One');
  });
});

describe('mention dropdown fit', () => {
  afterEach(() => {
    document.body.innerHTML = '';
  });

  it('fills the room between the composer and the clipping edge above it', () => {
    // 300 - 4px gap - 8px margin - 100 = 188.
    expect(dropdownMaxHeight(300, 100)).toBe(188);
  });

  it('keeps at least one touch-sized row when the room is cramped', () => {
    expect(dropdownMaxHeight(110, 100)).toBe(44);
  });

  it('finds the nearest clipping ancestor across a shadow root', () => {
    const clip = document.createElement('div');
    clip.style.overflowY = 'hidden';
    clip.getBoundingClientRect = () => ({ top: 120 }) as DOMRect;
    const plain = document.createElement('div');
    plain.getBoundingClientRect = () => ({ top: 400 }) as DOMRect;
    const host = document.createElement('div');
    const root = host.attachShadow({ mode: 'open' });
    const anchor = document.createElement('span');
    root.appendChild(anchor);
    plain.appendChild(host);
    clip.appendChild(plain);
    document.body.appendChild(clip);

    // The unclipped ancestor is passed over; the clipping one bounds the room.
    expect(clipTopAbove(anchor)).toBe(120);
  });

  it('is bounded only by the viewport when nothing clips', () => {
    const anchor = document.createElement('span');
    document.body.appendChild(anchor);
    expect(clipTopAbove(anchor)).toBe(window.visualViewport?.offsetTop ?? 0);
  });

  it('repositions and caps maxHeight when visualViewport resizes while open', async () => {
    const origVV = Object.getOwnPropertyDescriptor(window, 'visualViewport');
    const vv = Object.assign(new EventTarget(), {
      offsetTop: 0,
      height: 800,
      width: 390,
      scale: 1,
    });
    Object.defineProperty(window, 'visualViewport', { configurable: true, get: () => vv });

    try {
      const el = document.createElement('scion-mention-autocomplete') as ScionMentionAutocomplete;
      el.agents = Array.from({ length: 8 }, (_, i) => ({
        id: `a-${i}`,
        name: `Agent ${i}`,
        slug: `agent-${i}`,
      })) as typeof el.agents;
      el.getBoundingClientRect = () =>
        ({ top: 700, bottom: 700, left: 0, right: 300, width: 300, height: 0 }) as DOMRect;
      document.body.appendChild(el);
      await el.updateComplete;

      const ta = document.createElement('textarea');
      ta.value = '@';
      document.body.appendChild(ta);

      el.handleInput('@', 1, ta);
      await el.updateComplete;

      const dropdown = el.shadowRoot!.querySelector<HTMLElement>('.dropdown')!;
      expect(dropdown).toBeTruthy();
      // 700 - 4 gap - 8 margin - 0 clipTop = 688.
      expect(dropdown.style.maxHeight).toBe('688px');
      expect(dropdown.style.bottom).toBe('calc(100% + 4px)');

      // Simulate mobile keyboard shrinking visualViewport below the anchor.
      vv.height = 420;
      vv.dispatchEvent(new Event('resize'));

      // effectiveAnchorTop = min(700, 420) = 420; extraLift = 280.
      // maxHeight = 420 - 4 - 8 - 0 = 408px; bottom = calc(100% + 284px).
      expect(dropdown.style.maxHeight).toBe('408px');
      expect(dropdown.style.bottom).toBe('calc(100% + 284px)');

      // Simulate visualViewport vertical pan (offsetTop > 0).
      vv.offsetTop = 60;
      vv.dispatchEvent(new Event('scroll'));

      // vvBottom = 480; effectiveAnchorTop = 480; extraLift = 220; clipTop = 60.
      // maxHeight = 480 - 4 - 8 - 60 = 408px; bottom = calc(100% + 224px).
      expect(dropdown.style.maxHeight).toBe('408px');
      expect(dropdown.style.bottom).toBe('calc(100% + 224px)');

      // Dismissing detaches listeners cleanly.
      el.dismiss();
      await el.updateComplete;
      expect(el.shadowRoot!.querySelector('.dropdown')).toBeNull();
    } finally {
      if (origVV) {
        Object.defineProperty(window, 'visualViewport', origVV);
      } else {
        delete (window as unknown as Record<string, unknown>).visualViewport;
      }
    }
  });
});
