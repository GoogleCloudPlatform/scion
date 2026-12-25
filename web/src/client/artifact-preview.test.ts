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
 * Markdown preview document of the artifact page: where images load from,
 * the frame's policy, and the URL forms shared with the hub's tests.
 */

import { readFileSync } from 'fs';
import { join } from 'path';
import { describe, expect, it, vi } from 'vitest';

import {
  artifactLinkTarget,
  PREVIEW_CSP,
  PREVIEW_SANDBOX,
  imageSource,
  previewDocument,
  resolveBundlePath,
  rewriteImages,
} from './artifact-preview.js';
import type { ArtifactFile } from './artifacts.js';
import { getMarkdownRenderer } from '../utils/markdown.js';

const ID = '5f1c2d3e-0000-4000-8000-000000000001';
const REMOTE = `_remote/${'a'.repeat(64)}`;

function file(path: string, extra: Partial<ArtifactFile> = {}): ArtifactFile {
  return { path, size: 1, sha256: 'ab', mediaType: 'image/png', ...extra };
}

function remote(sourceUrl: string, fetchStatus = 'ok', path = REMOTE): ArtifactFile {
  return file(path, { origin: 'remote', sourceUrl, fetchStatus });
}

function inertFragment(htmlText: string): DocumentFragment {
  const tpl = document.createElement('template');
  tpl.innerHTML = htmlText;
  return tpl.content;
}

function imgs(htmlText: string): Element[] {
  const tpl = document.createElement('template');
  tpl.innerHTML = htmlText;
  return Array.from(tpl.content.querySelectorAll('img, .image-placeholder'));
}

describe('resolveBundlePath', () => {
  it('resolves against the entry folder', () => {
    expect(resolveBundlePath('docs/index.md', 'img/a.png')).toBe('docs/img/a.png');
    expect(resolveBundlePath('docs/index.md', './img/a.png?x=1#y')).toBe('docs/img/a.png');
    expect(resolveBundlePath('docs/index.md', '../top.png')).toBe('top.png');
    expect(resolveBundlePath('index.md', 'a%20b.png')).toBe('a b.png');
  });
  it('refuses paths that leave the bundle or are rooted', () => {
    expect(resolveBundlePath('index.md', '../a.png')).toBeNull();
    expect(resolveBundlePath('docs/index.md', '../../a.png')).toBeNull();
    expect(resolveBundlePath('index.md', '/api/v1/agents')).toBeNull();
    expect(resolveBundlePath('index.md', '\\a.png')).toBeNull();
    expect(resolveBundlePath('index.md', 'a%2fb.png')).toBeNull();
    expect(resolveBundlePath('index.md', '%E0%A4%A.png')).toBeNull();
    expect(resolveBundlePath('index.md', '')).toBeNull();
  });
});

describe('imageSource', () => {
  const files = [file('index.md'), file('img/a.png'), remote('https://h.example/a.png')];
  it('finds files of the version, never remote rows by path', () => {
    expect(imageSource('img/a.png', 'index.md', files)).toEqual({
      kind: 'file',
      path: 'img/a.png',
    });
    expect(imageSource('img/b.png', 'index.md', files)).toEqual({ kind: 'missing' });
    expect(imageSource(REMOTE, 'index.md', files)).toEqual({ kind: 'missing' });
  });
  it('matches absolute URLs to remote rows by the parsed URL', () => {
    expect(imageSource('https://h.example/a.png', 'index.md', files)).toEqual({
      kind: 'remote',
      path: REMOTE,
    });
    expect(imageSource('HTTPS://H.EXAMPLE:443/a.png', 'index.md', files)).toEqual({
      kind: 'remote',
      path: REMOTE,
    });
    expect(imageSource('https://h.example/b.png', 'index.md', files)).toEqual({
      kind: 'not-fetched',
    });
    expect(imageSource('javascript:alert(1)', 'index.md', files)).toEqual({ kind: 'not-fetched' });
    expect(imageSource('ftp://h.example/a.png', 'index.md', files)).toEqual({
      kind: 'not-fetched',
    });
  });
  it('reports a failed fetch', () => {
    expect(
      imageSource('https://h.example/x.png', 'index.md', [
        remote('https://h.example/x.png', 'failed'),
      ])
    ).toEqual({ kind: 'failed' });
  });
  it('keeps data images', () => {
    expect(imageSource('data:image/png;base64,AA==', 'index.md', files)).toEqual({ kind: 'data' });
  });
});

describe('rewriteImages', () => {
  const ctx = {
    id: ID,
    seq: 2,
    entryPath: 'docs/index.md',
    files: [
      file('docs/index.md'),
      file('docs/img/a.png'),
      file('docs/other.md'),
      remote('https://h.example/ok.png'),
      remote('https://h.example/bad.png', 'failed', `_remote/${'b'.repeat(64)}`),
    ],
  };

  it('points images at the version files with stream=1, and replaces the rest', () => {
    const out = rewriteImages(
      inertFragment(
        '<p><img src="img/a.png" alt="a" srcset="https://evil.example/x.png 2x">' +
          '<img src="https://h.example/ok.png" alt="ok">' +
          '<img src="https://h.example/bad.png" alt="bad">' +
          '<img src="https://h.example/none.png" alt="none">' +
          '<img src="/api/v1/agents" alt="rooted">' +
          '<img src="data:image/png;base64,AA==" alt="d"></p>'
      ),
      ctx
    );
    const els = imgs(out);
    expect(els[0].getAttribute('src')).toBe(
      `/api/v1/artifacts/${ID}/versions/2/files/docs/img/a.png?stream=1`
    );
    expect(els[0].hasAttribute('srcset')).toBe(false);
    expect(els[1].getAttribute('src')).toBe(
      `/api/v1/artifacts/${ID}/versions/2/files/_remote/${'a'.repeat(64)}?stream=1`
    );
    expect(els[2].className).toBe('image-placeholder failed');
    expect(els[2].textContent).toBe('Image could not be fetched: bad');
    expect(els[3].className).toBe('image-placeholder not-fetched');
    expect(els[3].textContent).toBe('Image not fetched: none');
    expect(els[4].className).toBe('image-placeholder missing');
    expect(els[5].getAttribute('src')).toBe('data:image/png;base64,AA==');
  });

  it('points relative links at version files and disarms the others', () => {
    const tpl = document.createElement('template');
    tpl.innerHTML = rewriteImages(
      inertFragment(
        '<a href="other.md">o</a><a href="nope.md">n</a><a href="https://x.example/">x</a><a href="#s">s</a>'
      ),
      ctx
    );
    const links = Array.from(tpl.content.querySelectorAll('a'));
    expect(links[0].getAttribute('href')).toBe(
      `/api/v1/artifacts/${ID}/versions/2/files/docs/other.md`
    );
    expect(links[1].hasAttribute('href')).toBe(false);
    expect(links[2].getAttribute('href')).toBe('https://x.example/');
    expect(links[3].hasAttribute('href')).toBe(false);
  });

  it('rewrites an inert fragment from renderInertFragment without adopting into document', async () => {
    const renderer = await getMarkdownRenderer();
    const adoptSpy = vi.spyOn(document, 'adoptNode');
    try {
      const fragment = renderer.renderInertFragment(
        '![a](img/a.png) ![none](https://h.example/none.png) [other](other.md)'
      );
      const out = rewriteImages(fragment, ctx);
      expect(adoptSpy).not.toHaveBeenCalled();
      const els = imgs(out);
      expect(els[0].getAttribute('src')).toBe(
        `/api/v1/artifacts/${ID}/versions/2/files/docs/img/a.png?stream=1`
      );
      expect(els[1].className).toBe('image-placeholder not-fetched');
      expect(els[1].textContent).toBe('Image not fetched: none');
      expect(out).toContain(`href="/api/v1/artifacts/${ID}/versions/2/files/docs/other.md"`);
    } finally {
      adoptSpy.mockRestore();
    }
  });
});

describe('artifactLinkTarget (shared by the preview and the review editor)', () => {
  const ctx = { id: ID, seq: 2, entryPath: 'docs/index.md', files: [file('docs/other.md')] };
  const none = [
    'javascript:alert(1)',
    'JaVaScRiPt:alert(1)',
    'java\tscript:alert(1)',
    ' javascript:alert(1)',
    'data:text/html,x',
    'vbscript:x',
    'blob:https://h.example/x',
    'file:///etc/passwd',
    '//evil.example/x',
    '\\\\evil.example\\x',
    'tel:+15551234',
    'ftp://h.example/f',
    'nope.md',
    '../../outside.md',
    '#',
    '',
  ];
  for (const href of none) {
    it(`gives ${JSON.stringify(href)} no target`, () => {
      expect(artifactLinkTarget(href, ctx)).toEqual({ kind: 'none' });
    });
  }
  it('keeps http, https and mailto, opens version files, and reads fragments', () => {
    expect(artifactLinkTarget('https://x.example', ctx)).toEqual({
      kind: 'external',
      href: 'https://x.example/',
    });
    expect(artifactLinkTarget('HTTP://x.example/a', ctx)).toEqual({
      kind: 'external',
      href: 'http://x.example/a',
    });
    expect(artifactLinkTarget('mailto:a@b.example', ctx)).toEqual({
      kind: 'external',
      href: 'mailto:a@b.example',
    });
    expect(artifactLinkTarget('other.md', ctx)).toEqual({
      kind: 'file',
      href: `/api/v1/artifacts/${ID}/versions/2/files/docs/other.md`,
    });
    expect(artifactLinkTarget('#part-two', ctx)).toEqual({ kind: 'fragment', id: 'part-two' });
  });
  it('strips what the URL parser strips, and nothing more', () => {
    // C0 controls and spaces around the value, tabs and line breaks inside.
    expect(artifactLinkTarget('\u0001 \x1fhttps://x.example/a\tb\u0000 ', ctx)).toEqual({
      kind: 'external',
      href: 'https://x.example/ab',
    });
    // Other whitespace is part of the value, as for the browser: a relative
    // link to a file the version does not have.
    expect(artifactLinkTarget('\u00a0https://x.example/', ctx)).toEqual({ kind: 'none' });
    expect(artifactLinkTarget('\ufeffjavascript:alert(1)', ctx)).toEqual({ kind: 'none' });
    expect(new URL('\u00a0https://x.example/', 'https://base.example/').host).toBe('base.example');
  });
  it('the preview shows tel: and ftp: links and fragments as text, and keeps https', () => {
    const tpl = document.createElement('template');
    tpl.innerHTML = rewriteImages(
      inertFragment(
        '<a href="tel:+15551234">t</a><a href="ftp://h.example/f">f</a><a href="#s">s</a><a href="https://x.example/">x</a>'
      ),
      ctx
    );
    const links = Array.from(tpl.content.querySelectorAll('a'));
    expect(links.map((a) => a.getAttribute('href'))).toEqual([
      null,
      null,
      null,
      'https://x.example/',
    ]);
  });
  it('the preview keeps any data image (the review editor shows raster types only, on purpose)', () => {
    const out = rewriteImages(
      inertFragment('<img src="data:image/svg+xml;base64,PHN2Zy8+" alt="s">'),
      ctx
    );
    expect(imgs(out)[0].getAttribute('src')).toBe('data:image/svg+xml;base64,PHN2Zy8+');
  });
});

describe('previewDocument', () => {
  it('carries the policy and keeps theme values from breaking out of the style', () => {
    const doc = previewDocument('<p>hi</p>', { text: 'red;}</style><script>', link: '#123456' });
    expect(doc).toContain(`<meta http-equiv="Content-Security-Policy" content="${PREVIEW_CSP}">`);
    expect(doc).not.toContain('<script>');
    expect(doc).toContain('color:#1e293b');
    expect(doc).toContain('color:#123456');
  });
  it('allows images from the hub only and never scripts', () => {
    expect(PREVIEW_CSP).toBe("default-src 'none'; img-src 'self' data:; style-src 'unsafe-inline'");
    expect(PREVIEW_SANDBOX.split(' ')).not.toContain('allow-scripts');
  });
  it('applies custom dark-mode review and error theme tokens to CriticMarkup and failed image placeholders', () => {
    const doc = previewDocument('<mark class="critic-hl">hi</mark>', {
      reviewHlBg: '#713f12',
      reviewInsBg: '#14532d',
      reviewInsText: '#bbf7d0',
      reviewDelBg: '#7f1d1d',
      reviewDelText: '#fecaca',
      reviewNoteBlockText: '#e1d5ff',
      reviewNoteBlockBg: '#3b1c66',
      reviewNoteLine: '#a78bfa',
      errorBg: 'rgba(239, 68, 68, 0.15)',
      errorText: '#fca5a5',
      errorBorder: 'rgba(248, 113, 113, 0.4)',
    });
    expect(doc).toContain('mark.critic-hl{background:#713f12;color:inherit}');
    expect(doc).toContain(
      'ins.critic-ins{color:#bbf7d0;background:#14532d;text-decoration:underline}'
    );
    expect(doc).toContain(
      'del.critic-del{color:#fecaca;background:#7f1d1d;text-decoration:line-through}'
    );
    expect(doc).toContain('color:#e1d5ff;background:#3b1c66;border-left:3px solid #a78bfa');
    expect(doc).toContain(
      '.image-placeholder.failed{border-color:rgba(248, 113, 113, 0.4);color:#fca5a5;background:rgba(239, 68, 68, 0.15)}'
    );
  });
  it('forwards radius tokens and rejects unsafe radius values', () => {
    const square = previewDocument('<pre><code>x</code></pre>', { radiusSm: '0', radius: '0' });
    expect(square).toContain('border-radius:0;border:1px solid');
    expect(square).toContain('pre{background:#f8fafc;border:1px solid #e2e8f0;border-radius:0;');
    const injected = previewDocument('<pre><code>x</code></pre>', {
      radiusSm: '0;}</style><script>',
      radius: '12px',
    });
    expect(injected).not.toContain('<script>');
    expect(injected).toContain('border-radius:0.25rem;border:1px solid');
    expect(injected).toContain('border-radius:12px;padding:1rem');
  });
  it('sets color-scheme from the theme and rejects invalid values', () => {
    const light = previewDocument('<p>hi</p>');
    expect(light).toContain('color-scheme:light;background:#ffffff;color:#1e293b');
    const dark = previewDocument('<p>hi</p>', {
      colorScheme: 'dark',
      surface: '#1e293b',
      text: '#f1f5f9',
    });
    expect(dark).toContain('color-scheme:dark;background:#1e293b;color:#f1f5f9');
    const injected = previewDocument('<p>hi</p>', {
      colorScheme: 'dark;}</style><script>',
    });
    expect(injected).not.toContain('<script>');
    expect(injected).toContain('color-scheme:light;background:#ffffff;color:#1e293b');
  });
  it('forwards rootFontSize and rejects unsafe values', () => {
    const fallback = previewDocument('<p>hi</p>');
    expect(fallback).toContain('html{font-size:100%}');
    const scaled = previewDocument('<p>hi</p>', { rootFontSize: '17.6px' });
    expect(scaled).toContain('html{font-size:17.6px}');
    const injected = previewDocument('<p>hi</p>', {
      rootFontSize: '17.6px;}</style><script>',
    });
    expect(injected).not.toContain('<script>');
    expect(injected).toContain('html{font-size:100%}');
  });
});

/**
 * The URL forms the hub accepts, with the URL it fetched each as. The hub
 * stores that URL as sourceUrl; the preview must find the row from the
 * image as the browser reads it.
 */
describe('remote image URL forms shared with the hub', () => {
  interface Case {
    raw: string;
    kind: 'markdown' | 'attribute';
    want: string;
  }
  const cases = JSON.parse(
    readFileSync(join(__dirname, '../../../pkg/artifacts/testdata/remote_image_urls.json'), 'utf-8')
  ) as Case[];
  const accepted = cases.filter((c) => c.want !== '');

  it('has cases of both kinds', () => {
    expect(accepted.some((c) => c.kind === 'markdown')).toBe(true);
    expect(accepted.some((c) => c.kind === 'attribute')).toBe(true);
  });

  for (const c of accepted) {
    it(`${c.kind} ${JSON.stringify(c.raw)}`, async () => {
      const ctx = {
        id: ID,
        seq: 1,
        entryPath: 'index.md',
        files: [file('index.md'), remote(c.want)],
      };
      let fragment: DocumentFragment;
      if (c.kind === 'markdown') {
        const renderer = await getMarkdownRenderer();
        fragment = renderer.renderInertFragment(`![x](${c.raw})`);
      } else {
        fragment = inertFragment(`<img alt="x" src="${c.raw}">`);
      }
      const [el] = imgs(rewriteImages(fragment, ctx));
      expect(el.getAttribute('src')).toBe(
        `/api/v1/artifacts/${ID}/versions/1/files/${REMOTE}?stream=1`
      );
    });
  }
});

describe('attachment links and chat-style auto-linking in markdown artifacts', () => {
  const ATT_ID = '11111111-2222-3333-4444-555555555555';
  const ATT_ID_UPPER = '11111111-2222-3333-4444-55555555555A';
  const ctxWithProject = {
    id: ID,
    seq: 1,
    entryPath: 'doc.md',
    files: [file('doc.md')],
    projectId: 'proj-1',
  };
  const ctxWithoutProject = {
    id: ID,
    seq: 1,
    entryPath: 'doc.md',
    files: [file('doc.md')],
  };

  it('recognizes canonical scion://attachment/<uuid> and rejects malformed or other scion:// schemes', () => {
    expect(artifactLinkTarget(`scion://attachment/${ATT_ID}`, ctxWithProject)).toEqual({
      kind: 'attachment',
      id: ATT_ID,
    });
    expect(artifactLinkTarget(`scion://attachment/${ATT_ID_UPPER}`, ctxWithProject)).toEqual({
      kind: 'attachment',
      id: ATT_ID_UPPER.toLowerCase(),
    });
    for (const bad of [
      'scion://attachment/not-a-uuid',
      `scion://attachment/${ATT_ID}/extra`,
      `scion://attachment/${ATT_ID}?download=1`,
      `scion://attachment/${ATT_ID}#frag`,
      `scion://artifact/${ATT_ID}`,
      'scion://other/123',
    ]) {
      expect(artifactLinkTarget(bad, ctxWithProject)).toEqual({ kind: 'none' });
    }
  });

  it('keeps explicit attachment links with allowScionAttachmentLinks and strips malformed ones at sanitizer layer', async () => {
    const renderer = await getMarkdownRenderer();
    const md = [
      `[Screenshot](scion://attachment/${ATT_ID})`,
      `[BadTrail](scion://attachment/${ATT_ID}/.. )`,
      `[BadQuery](scion://attachment/${ATT_ID}?x=1)`,
      `[Artifact](scion://artifact/${ATT_ID})`,
    ].join(' ');
    const fragment = renderer.renderInertFragment(md, { allowScionAttachmentLinks: true });
    const out = rewriteImages(fragment, ctxWithProject);
    const tpl = document.createElement('template');
    tpl.innerHTML = out;
    const links = Array.from(tpl.content.querySelectorAll('a'));
    const good = links.find((a) => a.textContent === 'Screenshot');
    expect(good).toBeDefined();
    expect(good!.getAttribute('href')).toBe('#');
    expect(good!.hasAttribute('target')).toBe(false);
    expect(good!.getAttribute('data-scion-attachment-id')).toBe(ATT_ID);
    expect(good!.classList.contains('scion-attachment-link')).toBe(true);

    for (const label of ['BadTrail', 'BadQuery', 'Artifact']) {
      const el = links.find((a) => a.textContent === label);
      expect(el?.hasAttribute('href')).toBe(false);
      expect(el?.hasAttribute('data-scion-attachment-id')).toBe(false);
    }

    // Default render (without allowScionAttachmentLinks) strips scion://attachment hrefs.
    const defaultFrag = renderer.renderInertFragment(`[Screenshot](scion://attachment/${ATT_ID})`);
    const defaultLink = defaultFrag.querySelector('a');
    expect(defaultLink?.hasAttribute('href')).toBe(false);
  });

  it('auto-links bare attachment refs, GitHub refs, and container paths with chat skip rules', async () => {
    const renderer = await getMarkdownRenderer();
    const md = [
      `See scion://attachment/${ATT_ID} and ptone/scion#12561 and /scion-volumes/shared/report.md and /workspace/src/main.go.`,
      '',
      `Inline code: \`scion://attachment/${ATT_ID}\` and \`ptone/scion#99\` and \`/workspace/Makefile\` and \`https://example.com/workspace/a.md\`.`,
      '',
      '```',
      `scion://attachment/${ATT_ID}`,
      'ptone/scion#42',
      '/workspace/code.ts',
      '```',
    ].join('\n');

    const frag = renderer.renderInertFragment(md, { allowScionAttachmentLinks: true });
    const out = rewriteImages(frag, ctxWithProject);
    const tpl = document.createElement('template');
    tpl.innerHTML = out;

    // Prose links:
    const attLinks = Array.from(tpl.content.querySelectorAll('a[data-scion-attachment-id]'));
    expect(attLinks).toHaveLength(1);
    expect(attLinks[0].getAttribute('data-scion-attachment-id')).toBe(ATT_ID);

    const ghLinks = Array.from(tpl.content.querySelectorAll('a[href^="https://github.com/"]'));
    expect(ghLinks).toHaveLength(1);
    expect(ghLinks[0].getAttribute('href')).toBe('https://github.com/ptone/scion/issues/12561');
    expect(ghLinks[0].getAttribute('target')).toBe('_blank');
    expect(ghLinks[0].getAttribute('rel')).toBe('noopener noreferrer');

    // Container paths: 2 in prose + 1 in inline code (`Makefile`), NOT the one inside https:// URL, NOT in pre block.
    const pathLinks = Array.from(tpl.content.querySelectorAll('a[data-scion-file-path]'));
    expect(pathLinks.map((a) => a.getAttribute('data-scion-file-path'))).toEqual([
      '/scion-volumes/shared/report.md',
      '/workspace/src/main.go',
      '/workspace/Makefile',
    ]);

    // Nothing inside <pre> is linked.
    expect(tpl.content.querySelectorAll('pre a')).toHaveLength(0);
  });

  it('suppresses container path auto-linking when projectId is absent', async () => {
    const renderer = await getMarkdownRenderer();
    const frag = renderer.renderInertFragment(
      'Check /scion-volumes/shared/report.md and /workspace/a.ts and ptone/scion#12561',
      { allowScionAttachmentLinks: true }
    );
    const out = rewriteImages(frag, ctxWithoutProject);
    const tpl = document.createElement('template');
    tpl.innerHTML = out;
    expect(tpl.content.querySelectorAll('a[data-scion-file-path]')).toHaveLength(0);
    expect(tpl.content.querySelectorAll('a[href^="https://github.com/"]')).toHaveLength(1);
  });

  it('auto-links inside CriticMarkup insertions, highlights, and notes', async () => {
    const renderer = await getMarkdownRenderer();
    const md = `{++scion://attachment/${ATT_ID}++} {==ptone/scion#12561==}{>>/workspace/a.md<<}`;
    const frag = renderer.renderInertFragment(md, {
      criticMarks: true,
      allowScionAttachmentLinks: true,
    });
    const out = rewriteImages(frag, ctxWithProject);
    const tpl = document.createElement('template');
    tpl.innerHTML = out;
    expect(tpl.content.querySelector('ins.critic-ins a[data-scion-attachment-id]')).not.toBeNull();
    expect(
      tpl.content.querySelector(
        'mark.critic-hl a[href="https://github.com/ptone/scion/issues/12561"]'
      )
    ).not.toBeNull();
    expect(
      tpl.content.querySelector('.critic-note a[data-scion-file-path="/workspace/a.md"]')
    ).not.toBeNull();
  });

  it('preserves relative links and images under allowScionAttachmentLinks and matches default sanitizer parity', async () => {
    const renderer = await getMarkdownRenderer();
    const bundleCtx = {
      id: ID,
      seq: 1,
      entryPath: 'index.md',
      files: [
        file('index.md'),
        file('docs/readme.md'),
        file('sub/page.md'),
        file('a1.md'),
        file('report.v2.md'),
        file('images/a.png'),
      ],
    };

    const md = [
      '[Readme](docs/readme.md)',
      '[Sub](sub/page.md)',
      '[A1](a1.md)',
      '[V2](report.v2.md)',
      '![Img](images/a.png)',
      '[HyphenScheme](java-script:x)',
      `[ValidAtt](scion://attachment/${ATT_ID})`,
      '[BadAtt](scion://attachment/not-a-uuid)',
    ].join(' ');

    const frag = renderer.renderInertFragment(md, { allowScionAttachmentLinks: true });
    const out = rewriteImages(frag, bundleCtx);
    const tpl = document.createElement('template');
    tpl.innerHTML = out;

    const hrefOf = (label: string) =>
      Array.from(tpl.content.querySelectorAll('a'))
        .find((a) => a.textContent === label)
        ?.getAttribute('href') ?? null;

    expect(hrefOf('Readme')).toBe(`/api/v1/artifacts/${ID}/versions/1/files/docs/readme.md`);
    expect(hrefOf('Sub')).toBe(`/api/v1/artifacts/${ID}/versions/1/files/sub/page.md`);
    expect(hrefOf('A1')).toBe(`/api/v1/artifacts/${ID}/versions/1/files/a1.md`);
    expect(hrefOf('V2')).toBe(`/api/v1/artifacts/${ID}/versions/1/files/report.v2.md`);
    expect(hrefOf('HyphenScheme')).toBeNull();
    expect(hrefOf('BadAtt')).toBeNull();

    const validAtt = Array.from(tpl.content.querySelectorAll('a')).find(
      (a) => a.textContent === 'ValidAtt'
    );
    expect(validAtt?.getAttribute('data-scion-attachment-id')).toBe(ATT_ID);

    const img = tpl.content.querySelector('img');
    expect(img?.getAttribute('src')).toBe(
      `/api/v1/artifacts/${ID}/versions/1/files/images/a.png?stream=1`
    );

    // Parity against default DOMPurify URI allowlist for non-attachment URIs.
    const parityCorpus = [
      'docs/readme.md',
      'sub/page.md',
      'a1.md',
      'report.v2.md',
      'images/a.png',
      'https://example.com/path',
      'mailto:user@example.com',
      'java-script:x',
      'javascript:alert(1)',
      'vbscript:msgbox(1)',
      'data:text/html,<script>alert(1)</script>',
      'scion://artifact/' + ATT_ID,
      'scion://attachment/not-a-uuid',
    ];
    for (const uri of parityCorpus) {
      const defLink = renderer.renderInertFragment(`[x](${uri})`).querySelector('a');
      const optLink = renderer
        .renderInertFragment(`[x](${uri})`, { allowScionAttachmentLinks: true })
        .querySelector('a');
      expect(optLink?.getAttribute('href') ?? null, `parity for ${uri}`).toBe(
        defLink?.getAttribute('href') ?? null
      );
    }
  });
});
