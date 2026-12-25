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
 * The message link passes (artifact references, @mentions, entity references,
 * GitHub refs) build their links over the text nodes of the rendered markup
 * (ptone/scion#3745). These tests use the real markdown renderer, so the
 * markup is what marked and DOMPurify actually produce.
 */

import { describe, it, expect, beforeEach, afterEach } from 'vitest';

await import('./chat-message.js');
type ScionChatMessage = import('./chat-message.js').ScionChatMessage;

declare global {
  interface Window {
    __SCION_FEATURES__?: Record<string, boolean>;
  }
}

const UUID = '123e4567-e89b-12d3-a456-426614174000';

/** Mount an agent's message and wait for its markdown to render. */
async function mountMessage(
  body: string,
  members: Array<{ name: string; email: string; kind: 'user' | 'agent' }> = [],
  projectId = ''
): Promise<{ el: ScionChatMessage; content: HTMLElement }> {
  const el = document.createElement('scion-chat-message') as ScionChatMessage;
  el.body = body;
  el.fromAgent = true;
  el.senderIsAgent = true;
  el.members = members;
  if (projectId) {
    (el as ScionChatMessage & { projectId?: string }).projectId = projectId;
  }
  document.body.appendChild(el);
  let content: HTMLElement | null = null;
  for (let i = 0; i < 50 && !content; i++) {
    await el.updateComplete;
    content = el.shadowRoot?.querySelector<HTMLElement>('.md-content') ?? null;
    if (!content) await new Promise((resolve) => setTimeout(resolve, 5));
  }
  if (!content) throw new Error('the message did not render its markdown');
  return { el, content };
}

async function mount(
  body: string,
  members: Array<{ name: string; email: string; kind: 'user' | 'agent' }> = []
): Promise<HTMLElement> {
  const { content } = await mountMessage(body, members);
  return content;
}

function mentionSlugs(root: Element): string[] {
  return Array.from(root.querySelectorAll('.mention')).map((m) => m.getAttribute('data-mention')!);
}

beforeEach(() => {
  document.body.innerHTML = '';
  window.__SCION_FEATURES__ = {};
});

afterEach(() => {
  document.body.innerHTML = '';
  delete window.__SCION_FEATURES__;
});

describe('scion-chat-message links inside markup', () => {
  it('links references inside emphasis, list and table markup', async () => {
    const content = await mount(
      '**@alice** _/workspace/a.md_ *commit abc1234*\n\n- ptone/scion#4\n\n| x |\n|---|\n| @bob gs://bkt/t.md |'
    );

    expect(content.querySelector('strong .mention')?.getAttribute('data-mention')).toBe('alice');
    expect(content.querySelector('em .path-link')?.getAttribute('data-file-path')).toBe(
      '/workspace/a.md'
    );
    expect(content.querySelector('em a[href="/commits/abc1234"]')?.textContent).toBe('abc1234');
    expect(content.querySelector('li .gh-ref-link')?.getAttribute('href')).toBe(
      'https://github.com/ptone/scion/issues/4'
    );
    expect(content.querySelector('td .mention')?.getAttribute('data-mention')).toBe('bob');
    expect(content.querySelector('td .gcs-link')?.getAttribute('data-gcs-uri')).toBe(
      'gs://bkt/t.md'
    );
  });

  it("styles an @name in a link's text but does not link a path or ref inside it again", async () => {
    const content = await mount('[@alice /workspace/a.md ptone/scion#1](https://example.com/x)');

    const link = content.querySelector('a[href="https://example.com/x"]')!;
    expect(mentionSlugs(link)).toEqual(['alice']);
    expect(link.querySelector('a')).toBeNull();
    expect(link.textContent).toBe('@alice /workspace/a.md ptone/scion#1');
  });

  it('leaves code alone, except that a path in inline code still links', async () => {
    const content = await mount(
      '`@alice /workspace/a.ts ptone/scion#2`\n\n```\n@bob /workspace/b.ts sess_abcd1234\n```'
    );

    const inline = Array.from(content.querySelectorAll('code')).find((c) => !c.closest('pre'))!;
    expect(inline.querySelector('.mention, .gh-ref-link')).toBeNull();
    expect(inline.querySelector('.path-link')?.getAttribute('data-file-path')).toBe(
      '/workspace/a.ts'
    );
    expect(content.querySelector('pre')!.querySelector('a, span')).toBeNull();
  });

  it('keeps a version suffix part of the artifact link, not a mention', async () => {
    const content = await mount(`see scion://artifact/${UUID}@2 and @alice`);

    const link = content.querySelector('.artifact-link')!;
    expect(link.textContent).toBe(`scion://artifact/${UUID}@2`);
    expect(link.getAttribute('data-artifact-seq')).toBe('2');
    expect(link.querySelector('.mention')).toBeNull();
    expect(mentionSlugs(content)).toEqual(['alice']);
  });

  it('keeps @ inside a gs:// object path as part of the link, not a mention', async () => {
    const content = await mount(
      'see gs://bkt/a:@b and gs://bkt/dir/a,@bob and gs://bkt/workspace/x=@carol.md and `gs://bkt/c:@dan` and @alice'
    );

    const gcsLinks = Array.from(content.querySelectorAll('.gcs-link'));
    expect(gcsLinks.map((a) => a.getAttribute('data-gcs-uri'))).toEqual([
      'gs://bkt/a:@b',
      'gs://bkt/dir/a,@bob',
      'gs://bkt/workspace/x=@carol.md',
      'gs://bkt/c:@dan',
    ]);
    expect(gcsLinks.map((a) => a.textContent)).toEqual([
      'gs://bkt/a:@b',
      'gs://bkt/dir/a,@bob',
      'gs://bkt/workspace/x=@carol.md',
      'gs://bkt/c:@dan',
    ]);
    for (const link of gcsLinks) {
      expect(link.querySelector('.mention')).toBeNull();
    }
    expect(content.querySelector('.path-link')).toBeNull();
    expect(mentionSlugs(content)).toEqual(['alice']);
  });

  it('does not link entity tails inside a rejected gs:// URI', async () => {
    const body = 'see gs://bkt/workspace/x.md?v=1 and gs://bkt/sess_abcd1234#x now';
    const content = await mount(body);

    expect(content.querySelectorAll('.gcs-link')).toHaveLength(0);
    expect(content.querySelectorAll('.path-link')).toHaveLength(0);
    expect(content.querySelector('a[href="/sessions/sess_abcd1234"]')).toBeNull();
    expect(content.textContent?.trim()).toBe(body);
  });

  it('preserves original casing and whitespace before session and commit links', async () => {
    const content = await mount(`Session   ${UUID} and Commit  abc1234`);

    expect(content.querySelector(`a[href="/sessions/${UUID}"]`)?.textContent).toBe(UUID);
    expect(content.querySelector('a[href="/commits/abc1234"]')?.textContent).toBe('abc1234');
    expect(content.textContent?.trim()).toBe(`Session   ${UUID} and Commit  abc1234`);
  });

  it('leaves a link title and an image alt that contain ">" and references as they are', async () => {
    const content = await mount(
      '[t](https://example.com "a>@bob sess_abcd1234") ' +
        '![alt >@dan /workspace/i.md](/i.png "t>@erin") @carol'
    );

    const link = content.querySelector('a[href="https://example.com"]')!;
    expect(link.getAttribute('title')).toBe('a>@bob sess_abcd1234');
    expect(link.textContent).toBe('t');
    const img = content.querySelector('img')!;
    expect(img.getAttribute('alt')).toBe('alt >@dan /workspace/i.md');
    expect(img.getAttribute('title')).toBe('t>@erin');
    // Only the mention in the text is styled, and nothing else was linked.
    expect(mentionSlugs(content)).toEqual(['carol']);
    expect(content.querySelectorAll('.entity-link')).toHaveLength(0);
  });
});

describe('scion-chat-message text that looks like HTML', () => {
  it('shows tag-like text as text and still links the references in it', async () => {
    const content = await mount(
      '<b>@alice</b> <a href="https://example.com">/workspace/a.md</a> <span class="mention">x</span>'
    );

    expect(content.querySelector('b, span.mention:not([data-mention])')).toBeNull();
    expect(content.querySelector('a[href="https://example.com"]')).toBeNull();
    expect(content.textContent).toContain('<b>@alice</b>');
    expect(content.textContent).toContain('<span class="mention">x</span>');
    expect(mentionSlugs(content)).toEqual(['alice']);
    expect(content.querySelector('.path-link')?.getAttribute('data-file-path')).toBe(
      '/workspace/a.md'
    );
  });

  it('reads entity and ampersand text as the text it is', async () => {
    const content = await mount(
      'a &amp; b @x&y /workspace/a&b.md /workspace/c.md&d gs://bkt/o&q gs://bkt/p& r'
    );

    // The markdown entity is text by now: one '&', not markup.
    expect(content.textContent).toContain('a & b');
    expect(mentionSlugs(content)).toEqual(['x']);
    expect(
      Array.from(content.querySelectorAll('.path-link')).map((a) =>
        a.getAttribute('data-file-path')
      )
    ).toEqual(['/workspace/c.md']);
    // An object followed by '&' and more text is a param-like continuation,
    // never linked; '&' followed by a space is not.
    expect(
      Array.from(content.querySelectorAll('.gcs-link')).map((a) => a.getAttribute('data-gcs-uri'))
    ).toEqual(['gs://bkt/p']);
  });

  it('links a commit or session id after a no-break space', async () => {
    const content = await mount(`commit\u00a0abc1234 and session\u00a0${UUID}`);

    expect(content.querySelector('a[href="/commits/abc1234"]')?.textContent).toBe('abc1234');
    expect(content.querySelector(`a[href="/sessions/${UUID}"]`)?.textContent).toBe(UUID);
    expect(content.textContent?.trim()).toBe(`commit\u00a0abc1234 and session\u00a0${UUID}`);
  });
});

describe('scion-chat-message email mention resolution (ptone/scion#8133)', () => {
  const roster = [
    { name: 'Alice Smith', email: 'alice@example.com', kind: 'user' as const },
    { name: '', email: 'grace@example.com', kind: 'user' as const },
  ];

  it('renders @<email> for a known Scion user as that user mention', async () => {
    const content = await mount(
      'Ask @alice@example.com or **@ALICE@EXAMPLE.COM** and @grace@example.com.',
      roster
    );

    const spans = Array.from(content.querySelectorAll('.mention'));
    expect(spans.map((s) => s.getAttribute('data-mention'))).toEqual([
      'alice-smith',
      'alice-smith',
      'grace@example.com',
    ]);
    expect(spans.map((s) => s.textContent)).toEqual([
      '@alice-smith',
      '@alice-smith',
      '@grace@example.com',
    ]);
    expect(content.querySelector('a[href^="mailto:"]')).toBeNull();
    expect(content.textContent?.trim()).toBe(
      'Ask @alice-smith or @alice-smith and @grace@example.com.'
    );
  });

  it('leaves @<email> for an unknown address as plain text with no mention or mailto highlight', async () => {
    const content = await mount(
      'Reach @unknown@example.com or (@nobody+tag@sub.example.org) about this.',
      roster
    );

    expect(content.querySelectorAll('.mention')).toHaveLength(0);
    expect(content.querySelectorAll('a[href^="mailto:"]')).toHaveLength(0);
    expect(content.textContent?.trim()).toBe(
      'Reach @unknown@example.com or (@nobody+tag@sub.example.org) about this.'
    );
  });

  it('leaves plain user@example.com in prose unaffected by mention conversion or highlighting', async () => {
    const content = await mount(
      'Send feedback to user@example.com or alice@example.com directly.',
      roster
    );

    expect(content.querySelectorAll('.mention')).toHaveLength(0);
    const mailtos = Array.from(content.querySelectorAll('a[href^="mailto:"]'));
    expect(mailtos.map((a) => a.getAttribute('href'))).toEqual([
      'mailto:user@example.com',
      'mailto:alice@example.com',
    ]);
    expect(mailtos.map((a) => a.textContent)).toEqual(['user@example.com', 'alice@example.com']);
  });

  it('leaves email addresses inside inline code spans and fenced code blocks untouched when hub.code_span_mentions is off', async () => {
    window.__SCION_FEATURES__ = { 'hub.code_span_mentions': false };
    try {
      const content = await mount(
        'Use `@alice@example.com` or `@unknown@example.com`:\n\n```\n@alice@example.com\nuser@example.com\n```',
        roster
      );

      expect(content.querySelectorAll('.mention')).toHaveLength(0);
      expect(content.querySelectorAll('a[href^="mailto:"]')).toHaveLength(0);
      const codes = Array.from(content.querySelectorAll('code')).filter((c) => !c.closest('pre'));
      expect(codes.map((c) => c.textContent)).toEqual([
        '@alice@example.com',
        '@unknown@example.com',
      ]);
      expect(content.querySelector('pre')?.textContent).toContain(
        '@alice@example.com\nuser@example.com'
      );
    } finally {
      delete window.__SCION_FEATURES__;
    }
  });
});

describe('scion-chat-message Markdown links and images to shared-file paths (ptone/scion#12779)', () => {
  it('rewrites Markdown links to /scion-volumes and /workspace files like bare paths and keeps the label', async () => {
    const { el, content } = await mountMessage(
      'Bare: /scion-volumes/demo/evidence/menu.png and ' +
        'MD shared: [the menu screenshot](/scion-volumes/demo/evidence/menu.png) and ' +
        'MD workspace: [main entry](/workspace/src/main.go) and ' +
        'MD in-workspace mount: [mount file](/workspace/.scion-volumes/demo/notes.md) and ' +
        'MD known extensionless: [build file](/workspace/Makefile)'
    );

    const links = Array.from(content.querySelectorAll<HTMLAnchorElement>('a.path-link'));
    expect(links.map((a) => a.getAttribute('data-file-path'))).toEqual([
      '/scion-volumes/demo/evidence/menu.png',
      '/scion-volumes/demo/evidence/menu.png',
      '/workspace/src/main.go',
      '/workspace/.scion-volumes/demo/notes.md',
      '/workspace/Makefile',
    ]);
    expect(links.map((a) => a.textContent)).toEqual([
      '/scion-volumes/demo/evidence/menu.png',
      'the menu screenshot',
      'main entry',
      'mount file',
      'build file',
    ]);
    for (const a of links) {
      expect(a.getAttribute('href')).toBe('#');
      expect(a.hasAttribute('target')).toBe(false);
      expect(a.hasAttribute('rel')).toBe(false);
      expect(a.classList.contains('entity-link')).toBe(true);
    }

    // Clicking both the bare path and the Markdown link dispatches path-link-click with the same path.
    const clicked: string[] = [];
    el.addEventListener('path-link-click', (e) => {
      clicked.push((e as CustomEvent<{ path: string }>).detail.path);
    });
    links[0]!.click();
    links[1]!.click();
    links[2]!.click();
    expect(clicked).toEqual([
      '/scion-volumes/demo/evidence/menu.png',
      '/scion-volumes/demo/evidence/menu.png',
      '/workspace/src/main.go',
    ]);

    // Middle-click (auxclick) is prevented so it does not open "#" in a new tab.
    const auxEv = new MouseEvent('auxclick', { bubbles: true, cancelable: true, button: 1 });
    links[1]!.dispatchEvent(auxEv);
    expect(auxEv.defaultPrevented).toBe(true);
  });

  it('does not link directory or extensionless unknown file Markdown targets to the viewer', async () => {
    const content = await mount(
      '[dir1](/scion-volumes/demo) ' +
        '[dir2](/scion-volumes/demo/) ' +
        '[subdir](/scion-volumes/demo/subdir) ' +
        '[wsroot](/workspace) ' +
        '[wsroot2](/workspace/) ' +
        '[unknown](/workspace/unknownfile)'
    );

    expect(content.querySelectorAll('.path-link')).toHaveLength(0);
    expect(content.querySelectorAll('[data-file-path]')).toHaveLength(0);
  });

  it('leaves external https and ordinary relative links unchanged', async () => {
    const content = await mount(
      '[ext](https://example.com/scion-volumes/demo/menu.png) ' +
        '[rel](/projects/proj-1/settings) ' +
        '[rel2](./docs/guide.md)'
    );

    expect(content.querySelectorAll('.path-link')).toHaveLength(0);
    const ext = content.querySelector<HTMLAnchorElement>(
      'a[href="https://example.com/scion-volumes/demo/menu.png"]'
    );
    expect(ext).not.toBeNull();
    expect(ext!.getAttribute('target')).toBe('_blank');
    expect(ext!.getAttribute('rel')).toBe('noopener noreferrer');
    expect(content.querySelector('a[href="/projects/proj-1/settings"]')).not.toBeNull();
    expect(content.querySelector('a[href="./docs/guide.md"]')).not.toBeNull();
  });

  it('renders raster shared-path images through the preview API when projectId is set and opens viewer on click', async () => {
    const { el, content } = await mountMessage(
      '![menu screenshot](/scion-volumes/demo/evidence/menu.png) ' +
        '![ws diagram](/workspace/docs/arch.webp)',
      [],
      'proj-123'
    );

    const imgs = Array.from(content.querySelectorAll<HTMLImageElement>('img'));
    expect(imgs).toHaveLength(2);
    expect(imgs[0]!.getAttribute('src')).toBe(
      '/api/v1/projects/proj-123/shared-dirs/demo/files/evidence/menu.png?view=true'
    );
    expect(imgs[0]!.getAttribute('alt')).toBe('menu screenshot');
    expect(imgs[0]!.getAttribute('loading')).toBe('lazy');
    expect(imgs[0]!.getAttribute('data-file-path')).toBe('/scion-volumes/demo/evidence/menu.png');

    expect(imgs[1]!.getAttribute('src')).toBe(
      '/api/v1/projects/proj-123/workspace/files/docs/arch.webp?view=true'
    );
    expect(imgs[1]!.getAttribute('data-file-path')).toBe('/workspace/docs/arch.webp');

    const clicked: string[] = [];
    el.addEventListener('path-link-click', (e) => {
      clicked.push((e as CustomEvent<{ path: string }>).detail.path);
    });
    imgs[0]!.click();
    imgs[1]!.click();
    expect(clicked).toEqual(['/scion-volumes/demo/evidence/menu.png', '/workspace/docs/arch.webp']);
  });

  it('degrades shared-path images gracefully when projectId is missing or extension is non-raster (e.g. svg)', async () => {
    const noProj = await mount('![menu screenshot](/scion-volumes/demo/evidence/menu.png)');
    expect(noProj.querySelector('img')).toBeNull();
    const fallbackLink = noProj.querySelector<HTMLAnchorElement>('a.path-link');
    expect(fallbackLink).not.toBeNull();
    expect(fallbackLink!.getAttribute('data-file-path')).toBe(
      '/scion-volumes/demo/evidence/menu.png'
    );
    expect(fallbackLink!.textContent).toBe('menu screenshot');

    // SVG must never be rendered as an inline <img> even when projectId is set.
    const { content: svgContent } = await mountMessage(
      '![vector logo](/scion-volumes/demo/logo.svg)',
      [],
      'proj-123'
    );
    expect(svgContent.querySelector('img')).toBeNull();
    const svgLink = svgContent.querySelector<HTMLAnchorElement>('a.path-link');
    expect(svgLink).not.toBeNull();
    expect(svgLink!.getAttribute('data-file-path')).toBe('/scion-volumes/demo/logo.svg');
    expect(svgLink!.textContent).toBe('vector logo');

    // Image nested inside a Markdown link without projectId degrades to text (no nested <a>).
    const nested = await mount(
      '[![menu](/scion-volumes/demo/menu.png)](/scion-volumes/demo/menu.png)'
    );
    expect(nested.querySelector('img')).toBeNull();
    const outer = nested.querySelector<HTMLAnchorElement>('a.path-link');
    expect(outer).not.toBeNull();
    expect(outer!.querySelector('a')).toBeNull();
    expect(outer!.textContent).toBe('menu');
  });

  it('rejects path traversal, encoded variants, unsafe schemes, outside prefixes, and mismatched labels', async () => {
    const { content } = await mountMessage(
      [
        '[t1](/scion-volumes/demo/../../etc/passwd.txt)',
        '[t2](/scion-volumes/../etc/passwd.txt)',
        '[t3](/workspace/../secret.txt)',
        '[t4](/workspace/.scion-volumes/demo/../../secret.txt)',
        '[e1](/scion-volumes/demo/%2e%2e/secret.txt)',
        '[e2](/workspace/%2E%2E/secret.txt)',
        '[e3](/scion-volumes/demo/a%2fb.png)',
        '[e4](/scion-volumes/demo/a%5cb.png)',
        '[q1](/scion-volumes/demo/x.png?download=1)',
        '[f1](/scion-volumes/demo/x.png#frag)',
        '[js](javascript:alert(1))',
        '[data](data:text/html,<script>alert(1)</script>)',
        '[etc](/etc/passwd.txt)',
        '[tmp](/tmp/report.md)',
        '![img-trav](/scion-volumes/demo/../../secret.png)',
        '![img-enc](/scion-volumes/demo/%2e%2e/secret.png)',
        '![img-js](javascript:alert(1))',
        '![img-etc](/etc/secret.png)',
        '[/scion-volumes/demo/fake.png](https://example.com/real)',
        '[/scion-volumes/demo/label.png](/scion-volumes/demo/target.png)',
      ].join('\n\n'),
      [],
      'proj-123'
    );

    // Only the final link (whose target is a valid shared-file path) should become a .path-link.
    const pathLinks = Array.from(content.querySelectorAll<HTMLAnchorElement>('a.path-link'));
    expect(pathLinks).toHaveLength(1);
    expect(pathLinks[0]!.getAttribute('data-file-path')).toBe('/scion-volumes/demo/target.png');
    expect(pathLinks[0]!.textContent).toBe('/scion-volumes/demo/label.png');

    // The link whose label looks like a path but targets https://example.com/real stays external.
    const extLabelLink = content.querySelector<HTMLAnchorElement>(
      'a[href="https://example.com/real"]'
    );
    expect(extLabelLink).not.toBeNull();
    expect(extLabelLink!.classList.contains('path-link')).toBe(false);
    expect(extLabelLink!.querySelector('.path-link')).toBeNull();

    // javascript: and data: links must not retain dangerous hrefs.
    expect(content.querySelector('a[href^="javascript:"]')).toBeNull();
    expect(content.querySelector('a[href^="data:"]')).toBeNull();

    // None of the invalid/traversal/outside images may resolve to the preview API.
    const apiImgs = Array.from(content.querySelectorAll<HTMLImageElement>('img')).filter((img) =>
      (img.getAttribute('src') ?? '').startsWith('/api/v1/projects/')
    );
    expect(apiImgs).toHaveLength(0);
    // Traversal / encoded container-path images must not fire requests against /scion-volumes/.
    const rawSharedImgs = Array.from(content.querySelectorAll<HTMLImageElement>('img')).filter(
      (img) => (img.getAttribute('src') ?? '').startsWith('/scion-volumes/')
    );
    expect(rawSharedImgs).toHaveLength(0);
  });

  it('degrades gracefully without building a URL when projectId is unsafe', async () => {
    const { content } = await mountMessage(
      '![menu](/scion-volumes/demo/menu.png)',
      [],
      '../other-project'
    );
    expect(content.querySelector('img')).toBeNull();
    const fallback = content.querySelector<HTMLAnchorElement>('a.path-link');
    expect(fallback).not.toBeNull();
    expect(fallback!.getAttribute('data-file-path')).toBe('/scion-volumes/demo/menu.png');
  });

  it('re-renders degraded shared-path images once projectId resolves asynchronously', async () => {
    const { el, content } = await mountMessage('![menu](/scion-volumes/demo/menu.png)');
    expect(content.querySelector('img')).toBeNull();
    expect(content.querySelector('a.path-link')).not.toBeNull();

    (el as ScionChatMessage & { projectId: string }).projectId = 'proj-async';
    await el.updateComplete;
    await new Promise((resolve) => setTimeout(resolve, 10));
    await el.updateComplete;

    const updated = el.shadowRoot!.querySelector<HTMLElement>('.md-content')!;
    const img = updated.querySelector<HTMLImageElement>('img');
    expect(img).not.toBeNull();
    expect(img!.getAttribute('src')).toBe(
      '/api/v1/projects/proj-async/shared-dirs/demo/files/menu.png?view=true'
    );
  });
});
