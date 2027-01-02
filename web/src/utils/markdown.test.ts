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
 * markdown — unit tests.
 *
 * Validates the shared markdown renderer, particularly the raw HTML
 * escaping fix for miller79/scion#10.
 */

import { describe, it, expect, beforeAll, vi } from 'vitest';
import { getMarkdownRenderer, type MarkdownRenderer } from './markdown.js';

let renderer: MarkdownRenderer;

beforeAll(async () => {
  renderer = await getMarkdownRenderer();
});

// ---------------------------------------------------------------------------
// Raw HTML escaping (miller79/scion#10)
// ---------------------------------------------------------------------------

describe('markdown renderer: raw HTML escaping', () => {
  it('escapes <template> in prose so it is visible', () => {
    const result = renderer.render('Use -t <template> to begin');
    expect(result).toContain('&lt;template&gt;');
    expect(result).not.toContain('<template>');
  });

  it('preserves content after a <template> tag in prose', () => {
    const result = renderer.render(
      'First line\n\nUse -t <template> for the template flag.\n\nThird paragraph.'
    );
    expect(result).toContain('Third paragraph');
    expect(result).toContain('&lt;template&gt;');
  });

  it('escapes other HTML tags in prose', () => {
    const result = renderer.render('Use <div> and <span> carefully');
    expect(result).toContain('&lt;div&gt;');
    expect(result).toContain('&lt;span&gt;');
    expect(result).not.toContain('<div>');
    expect(result).not.toContain('<span>');
  });

  it('keeps <template> in inline code escaped (already handled by marked)', () => {
    const result = renderer.render('The `<template>` flag');
    expect(result).toContain('<code>');
    expect(result).toContain('&lt;template&gt;');
  });

  it('keeps <template> in fenced code blocks escaped (already handled by marked)', () => {
    const result = renderer.render('```\nUse -t <template> here\n```');
    expect(result).toContain('&lt;template&gt;');
  });
});

// ---------------------------------------------------------------------------
// General rendering
// ---------------------------------------------------------------------------

describe('markdown renderer: general rendering', () => {
  it('renders basic markdown to HTML', () => {
    const result = renderer.render('**bold** and *italic*');
    expect(result).toContain('<strong>bold</strong>');
    expect(result).toContain('<em>italic</em>');
  });
});

// ---------------------------------------------------------------------------
// Per-call breaks option (ptone/scion#3158)
// ---------------------------------------------------------------------------

describe('markdown renderer: per-call breaks option', () => {
  const bulletWithLabel = '- Status: done\n**Next:** open PR';

  it('keeps breaks disabled by default', () => {
    const html = renderer.render(bulletWithLabel);
    expect(html).not.toContain('<br>');
    expect(html).toContain('<li>Status: done');
    expect(html).toContain('<strong>Next:</strong> open PR</li>');
  });

  it('renders single newlines as <br> when breaks: true is passed', () => {
    const html = renderer.render(bulletWithLabel, { breaks: true });
    expect(html).toContain('<li>Status: done<br><strong>Next:</strong> open PR</li>');

    const fragment = renderer.renderFragment(bulletWithLabel, { breaks: true });
    const li = fragment.querySelector('li');
    expect(li?.querySelector('br')).not.toBeNull();
    expect(li?.querySelector('strong')?.textContent).toBe('Next:');
  });

  it('does not leak breaks: true into subsequent default calls', () => {
    const withBreaks = renderer.render(bulletWithLabel, { breaks: true });
    expect(withBreaks).toContain('<br>');

    const afterDefault = renderer.render(bulletWithLabel);
    expect(afterDefault).not.toContain('<br>');

    const afterExplicitFalse = renderer.renderFragment(bulletWithLabel, { breaks: false });
    expect(afterExplicitFalse.querySelector('br')).toBeNull();
  });

  it('does not insert <br> inside fenced code blocks when breaks: true', () => {
    const fenced = '```ts\nconst a = 1;\nconst b = 2;\n```';
    const fragment = renderer.renderFragment(fenced, { breaks: true });
    const code = fragment.querySelector('pre code');
    expect(code).not.toBeNull();
    expect(code?.querySelector('br')).toBeNull();
    expect(code?.textContent).toBe('const a = 1;\nconst b = 2;\n');
  });

  it('preserves block quotes when breaks: true', () => {
    const quote = '> line one\n> line two';
    const fragment = renderer.renderFragment(quote, { breaks: true });
    const bq = fragment.querySelector('blockquote');
    expect(bq).not.toBeNull();
    expect(bq?.querySelector('p')).not.toBeNull();
    expect(bq?.querySelector('br')).not.toBeNull();
  });

  it('still escapes and sanitizes raw HTML when breaks: true', () => {
    const input =
      'Use <template> and <script>alert(1)</script>\n<img src="x" onerror="alert(1)">\n[click](javascript:alert(1))';
    const html = renderer.render(input, { breaks: true });
    expect(html).toContain('&lt;template&gt;');
    expect(html).toContain('&lt;script&gt;');
    expect(html).toContain('&lt;img');
    expect(html).toContain('<br>');
    expect(html).not.toContain('<script>');
    expect(html).not.toContain('<img');
    expect(html).not.toContain('javascript:');

    const fragment = renderer.renderFragment(input, { breaks: true });
    expect(fragment.querySelector('script')).toBeNull();
    expect(fragment.querySelector('template')).toBeNull();
    expect(fragment.querySelector('img')).toBeNull();
    expect(fragment.querySelector('[onerror]')).toBeNull();
    expect(fragment.querySelector('a')?.getAttribute('href')).toBeNull();
    expect(fragment.querySelector('br')).not.toBeNull();
    expect(fragment.textContent).toContain('<template>');
  });
});

// ---------------------------------------------------------------------------
// Inert fragment rendering (ptone/scion#6674)
// ---------------------------------------------------------------------------

describe('markdown renderer: renderInertFragment', () => {
  function serialize(fragment: DocumentFragment): string {
    const tpl = document.createElement('template');
    tpl.content.append(fragment);
    return tpl.innerHTML;
  }

  it('returns the sanitized fragment without adopting it into document', () => {
    const adoptSpy = vi.spyOn(document, 'adoptNode');
    try {
      const fragment = renderer.renderInertFragment('![pic](https://elsewhere.example/a.png)');
      expect(adoptSpy).not.toHaveBeenCalled();
      expect(fragment.isConnected).toBe(false);
      const img = fragment.querySelector('img');
      expect(img).not.toBeNull();
      expect(img?.getAttribute('src')).toBe('https://elsewhere.example/a.png');

      renderer.renderFragment('![pic](https://elsewhere.example/a.png)');
      expect(adoptSpy).toHaveBeenCalledTimes(1);
    } finally {
      adoptSpy.mockRestore();
    }
  });

  it('allows rewriting nodes before adopting into document or serializing', () => {
    const fragment = renderer.renderInertFragment(
      '![pic](img/a.png) and [docs](https://x.example)'
    );
    const img = fragment.querySelector('img');
    img?.setAttribute('src', '/api/v1/artifacts/id/versions/1/files/img/a.png?stream=1');

    const html = serialize(fragment);
    expect(html).toContain('src="/api/v1/artifacts/id/versions/1/files/img/a.png?stream=1"');
    expect(html).toContain('href="https://x.example"');
    expect(html).toContain('rel="noopener noreferrer"');
  });

  it('can be adopted into the page document by callers that want live nodes', () => {
    const fragment = renderer.renderInertFragment('hello **there**');
    const adopted = document.adoptNode(fragment);
    expect(adopted.ownerDocument).toBe(document);
    expect(adopted.querySelector('strong')?.ownerDocument).toBe(document);
  });

  it('applies sameOriginImagesOnly and criticMarks options', () => {
    const adoptSpy = vi.spyOn(document, 'adoptNode');
    try {
      const sameOrigin = renderer.renderInertFragment(
        '![remote](https://elsewhere.example/a.png) ![local](/x.png)',
        { sameOriginImagesOnly: true }
      );
      expect(sameOrigin.querySelectorAll('img')).toHaveLength(1);
      expect(sameOrigin.querySelector('img')?.getAttribute('src')).toBe('/x.png');
      expect(sameOrigin.querySelector('a')?.getAttribute('href')).toBe(
        'https://elsewhere.example/a.png'
      );

      const critic = renderer.renderInertFragment('Keep {++this++}{>>note<<}', {
        criticMarks: true,
        criticAuthor: 'Ada',
      });
      expect(critic.querySelector('ins.critic-ins')?.textContent).toBe('this');
      expect(critic.querySelector('.critic-note')?.textContent).toContain('Ada');
      expect(adoptSpy).not.toHaveBeenCalled();
    } finally {
      adoptSpy.mockRestore();
    }
  });
});

// ---------------------------------------------------------------------------
// Opt-in scion://artifact/ link allowlisting (ptone/scion#13515)
// ---------------------------------------------------------------------------

describe('markdown renderer: allowScionArtifactLinks', () => {
  const ART_ID = '00000000-0000-4000-8000-000000000000';
  const ART_ID_UPPER = '5F1C2D3E-0000-4000-8000-0000000000AA';

  it('strips scion://artifact hrefs by default across render, renderFragment, and renderInertFragment', () => {
    const md = `**[Review the guide](scion://artifact/${ART_ID}@2)**`;
    expect(renderer.render(md)).not.toContain('scion://artifact/');
    expect(renderer.renderFragment(md).querySelector('a')?.hasAttribute('href')).toBe(false);
    expect(renderer.renderInertFragment(md).querySelector('a')?.hasAttribute('href')).toBe(false);
  });

  it('keeps well-formed scion://artifact hrefs when allowScionArtifactLinks is enabled', () => {
    const md = [
      `**[Review the guide](scion://artifact/${ART_ID}@2)**`,
      `[Current](scion://artifact/${ART_ID})`,
      `[UpperUuid](scion://artifact/${ART_ID_UPPER}@12)`,
      `[Docs](https://example.com/guide)`,
    ].join(' ');

    for (const frag of [
      renderer.renderInertFragment(md, { allowScionArtifactLinks: true }),
      renderer.renderFragment(md, { allowScionArtifactLinks: true }),
    ]) {
      const links = Array.from(frag.querySelectorAll('a'));
      const byText = (label: string) => links.find((a) => a.textContent === label);

      expect(byText('Review the guide')?.getAttribute('href')).toBe(`scion://artifact/${ART_ID}@2`);
      expect(byText('Current')?.getAttribute('href')).toBe(`scion://artifact/${ART_ID}`);
      expect(byText('UpperUuid')?.getAttribute('href')).toBe(`scion://artifact/${ART_ID_UPPER}@12`);
      expect(byText('Docs')?.getAttribute('href')).toBe('https://example.com/guide');
      expect(byText('Docs')?.getAttribute('target')).toBe('_blank');
      expect(byText('Docs')?.getAttribute('rel')).toBe('noopener noreferrer');
    }

    const html = renderer.render(`**[Review the guide](scion://artifact/${ART_ID}@2)**`, {
      allowScionArtifactLinks: true,
    });
    expect(html).toContain(`href="scion://artifact/${ART_ID}@2"`);
  });

  it('strips non-artifact scion:// paths, malformed refs, case/whitespace/encoding tricks, and unsafe schemes', () => {
    const badUris = [
      // Other scion:// paths
      `scion://attachment/${ART_ID}`,
      `scion://other/${ART_ID}`,
      'scion://artifact/',
      'scion://',
      // Malformed / unparsed artifact refs
      'scion://artifact/not-a-uuid',
      `scion://artifact/${ART_ID}@0`,
      `scion://artifact/${ART_ID}@01`,
      `scion://artifact/${ART_ID}@-1`,
      `scion://artifact/${ART_ID}@2x`,
      `scion://artifact/${ART_ID}@1000000000`,
      `scion://artifact/${ART_ID}/extra`,
      `scion://artifact/${ART_ID}/..`,
      `scion://artifact/${ART_ID}?x=1`,
      `scion://artifact/${ART_ID}#frag`,
      // Case tricks on scheme or host
      `SCION://artifact/${ART_ID}`,
      `scion://ARTIFACT/${ART_ID}`,
      `ScIoN://Artifact/${ART_ID}@2`,
      // Whitespace / control-char tricks
      `scion://artifact/${ART_ID}\t`,
      `scion://artifact/${ART_ID}\n`,
      // Encoding tricks
      'scion://artifact/%300000000-0000-4000-8000-000000000000',
      `scion://artifact/${ART_ID}%402`,
      `scion://artifact/${ART_ID}%20`,
      // Unsafe schemes
      'javascript:alert(1)',
      'JAVASCRIPT:alert(1)',
      'data:text/html,<script>alert(1)</script>',
      'vbscript:msgbox(1)',
    ];

    for (const uri of badUris) {
      const md = `[bad](<${uri}>)`;
      const frag = renderer.renderInertFragment(md, { allowScionArtifactLinks: true });
      const a = frag.querySelector('a');
      if (a) {
        expect(a.hasAttribute('href'), `href should be stripped for ${JSON.stringify(uri)}`).toBe(
          false
        );
      }
      const html = renderer.render(md, { allowScionArtifactLinks: true });
      expect(html, `render() should not keep href for ${JSON.stringify(uri)}`).not.toContain(
        'href='
      );
    }
  });

  it('never keeps scion://artifact URIs on non-anchor elements such as images', () => {
    const md = `![pic](scion://artifact/${ART_ID})`;
    const frag = renderer.renderInertFragment(md, { allowScionArtifactLinks: true });
    const img = frag.querySelector('img');
    expect(img?.hasAttribute('src')).toBe(false);

    const html = renderer.render(md, { allowScionArtifactLinks: true });
    expect(html).not.toContain('scion://artifact/');
  });

  it('maintains parity with default DOMPurify allowlist for non-artifact URIs', () => {
    const corpus = [
      'https://example.com/path',
      'http://example.com',
      'mailto:user@example.com',
      'docs/readme.md',
      'java-script:x',
      'javascript:alert(1)',
      'vbscript:msgbox(1)',
      'data:text/html,<script>alert(1)</script>',
      `scion://attachment/${ART_ID}`,
      'scion://artifact/not-a-uuid',
    ];
    for (const uri of corpus) {
      const defLink = renderer.renderInertFragment(`[x](${uri})`).querySelector('a');
      const optLink = renderer
        .renderInertFragment(`[x](${uri})`, { allowScionArtifactLinks: true })
        .querySelector('a');
      expect(optLink?.getAttribute('href') ?? null, `parity for ${uri}`).toBe(
        defLink?.getAttribute('href') ?? null
      );
    }
  });
});
