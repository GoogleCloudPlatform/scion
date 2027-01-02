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
 * The sanitizer inside renderFragment removes disallowed markup.
 *
 * marked shows raw HTML in markdown as text, so disallowed tags normally never reach
 * the sanitizer. Here marked is replaced by a pass-through, so each case goes
 * through the real renderFragment path (the real DOMPurify instance, its
 * configuration and the link hook) exactly as written. Suite-wide DOMPurify
 * sanitization in the test DOM is enabled by web/vitest.setup.ts and guarded
 * by sanitizer-setup.test.ts.
 */

import { describe, it, expect, vi, beforeAll } from 'vitest';
import { DISALLOWED_CASES, disallowedLeft, roundTrip } from './__fixtures__/disallowed-markup.js';

vi.mock('marked', () => ({
  marked: {
    use: (): void => undefined,
    parse: (source: string): string => source,
  },
}));

import { getMarkdownRenderer, type MarkdownRenderer } from './markdown.js';

let renderer: MarkdownRenderer;

beforeAll(async () => {
  renderer = await getMarkdownRenderer();
});

describe('disallowedLeft', () => {
  function check(html: string): string[] {
    const tpl = document.createElement('template');
    tpl.innerHTML = html;
    return disallowedLeft(tpl.content);
  }

  it('reports a srcdoc attribute on any element', () => {
    expect(check('<div srcdoc="x"></div>')).toEqual(['div[srcdoc]']);
  });

  it('reports script and non-image data URLs in a data attribute on any element', () => {
    expect(check('<div data="javascript:alert(1)"></div>')).toEqual(['div[data=javascript:]']);
    expect(check('<div data="data:text/html,x"></div>')).toEqual(['div[data=data:]']);
  });

  it('leaves data-* attributes and ordinary content alone', () => {
    expect(
      check('<div data-x="javascript:alert(1)" data-y="data:text/html,x"><p>ok</p></div>')
    ).toEqual([]);
  });
});

describe('renderFragment removes disallowed markup', () => {
  for (const { name, html, mutation } of DISALLOWED_CASES) {
    it(name, () => {
      if (!mutation) {
        // The checker itself must see the case before sanitizing.
        const raw = document.createElement('template');
        raw.innerHTML = html;
        expect(disallowedLeft(raw.content), 'unsanitized input').not.toEqual([]);
      }

      const fragment = renderer.renderFragment(html);
      expect(disallowedLeft(fragment)).toEqual([]);
      // Still clean if the nodes are ever serialized and parsed again.
      expect(disallowedLeft(roundTrip(fragment)), 'after a round trip').toEqual([]);
    });
  }

  it('keeps ordinary content and sets link target and rel', () => {
    const fragment = renderer.renderFragment(
      '<p>ok <a href="https://example.com/x" target="_self">x</a> <img src="/x.png" alt="a"></p>'
    );
    const a = fragment.querySelector('a');
    expect(a?.getAttribute('href')).toBe('https://example.com/x');
    expect(a?.getAttribute('target')).toBe('_blank');
    expect(a?.getAttribute('rel')).toBe('noopener noreferrer');
    expect(fragment.querySelector('img')?.getAttribute('src')).toBe('/x.png');
  });

  it('replaces disallowed off-origin images safely with links or plain text', () => {
    const fragment = renderer.renderFragment(
      '<img src="https://elsewhere.example/a.png" onerror="alert(1)" alt="alt">' +
        '<img srcset="https://elsewhere.example/hi.png 2x" alt="hi">' +
        '<img srcset="javascript:alert(1) 2x" alt="bad">' +
        '<img src="/x.png" onerror="alert(1)">',
      { sameOriginImagesOnly: true }
    );
    expect(disallowedLeft(fragment)).toEqual([]);
    expect(Array.from(fragment.querySelectorAll('img')).map((i) => i.getAttribute('src'))).toEqual([
      '/x.png',
    ]);
    const links = Array.from(fragment.querySelectorAll('a'));
    expect(links.map((a) => [a.getAttribute('href'), a.textContent])).toEqual([
      ['https://elsewhere.example/a.png', 'alt'],
      ['https://elsewhere.example/hi.png', 'hi'],
    ]);
    for (const a of links) {
      expect(a.getAttribute('target')).toBe('_blank');
      expect(a.getAttribute('rel')).toBe('noopener noreferrer');
    }
    expect(fragment.textContent).toContain('bad');
  });

  it('enforces strict scion://artifact hrefs on raw HTML when allowScionArtifactLinks is true', () => {
    const id = '00000000-0000-4000-8000-000000000000';
    const good = renderer.renderFragment(`<a href="scion://artifact/${id}@2">ok</a>`, {
      allowScionArtifactLinks: true,
    });
    expect(good.querySelector('a')?.getAttribute('href')).toBe(`scion://artifact/${id}@2`);

    // Raw HTML tricks that bypass Markdown URL encoding (leading/trailing
    // whitespace, embedded tab/newline, uppercase scheme/host, non-anchor src).
    const badRawHtml = [
      `<a href="  scion://artifact/${id}  ">padded</a>`,
      `<a href="\tscion://artifact/${id}">leading-tab</a>`,
      `<a href="sci\ton://artifact/${id}">embedded-tab</a>`,
      `<a href="scion://artifact/${id}\n">trailing-newline</a>`,
      `<a href="SCION://artifact/${id}">upper-scheme</a>`,
      `<a href="scion://ARTIFACT/${id}">upper-host</a>`,
      `<a href="scion://attachment/${id}">attachment</a>`,
      `<a href="scion://other/${id}">other</a>`,
      `<a href="javascript:alert(1)">js</a>`,
      `<a href="java\tscript:alert(1)">js-tab</a>`,
      `<a href="data:text/html,&lt;script&gt;alert(1)&lt;/script&gt;">data</a>`,
      `<a href="vbscript:msgbox(1)">vbs</a>`,
    ];
    for (const raw of badRawHtml) {
      const frag = renderer.renderFragment(raw, { allowScionArtifactLinks: true });
      const a = frag.querySelector('a');
      expect(a?.hasAttribute('href'), `href stripped for ${raw}`).toBe(false);
    }

    const imgFrag = renderer.renderFragment(`<img src="scion://artifact/${id}" alt="nope">`, {
      allowScionArtifactLinks: true,
    });
    expect(imgFrag.querySelector('img')?.hasAttribute('src')).toBe(false);
  });

  it('rejects Unicode whitespace/format-padded, control-char, mixed-case, and non-<a href> scion:// URIs', () => {
    const id = '00000000-0000-4000-8000-000000000000';
    const validUri = `scion://artifact/${id}`;

    // All Unicode whitespace and format characters that DOMPurify or JS trim()
    // may strip, including U+202F and U+FEFF plus U+2000-U+200F, U+180E, etc.
    const unicodeChars: Array<[string, string]> = [
      ['U+00A0', '\u00A0'],
      ['U+1680', '\u1680'],
      ['U+180E', '\u180E'],
      ...Array.from({ length: 16 }, (_, i): [string, string] => {
        const cp = 0x2000 + i;
        return [`U+${cp.toString(16).toUpperCase()}`, String.fromCharCode(cp)];
      }),
      ['U+2028', '\u2028'],
      ['U+2029', '\u2029'],
      ['U+202F', '\u202F'],
      ['U+205F', '\u205F'],
      ['U+3000', '\u3000'],
      ['U+FEFF', '\uFEFF'],
    ];

    for (const [label, ch] of unicodeChars) {
      const variants = [
        [`leading ${label}`, `<a href="${ch}${validUri}">x</a>`],
        [`trailing ${label}`, `<a href="${validUri}${ch}">x</a>`],
        [`in-scheme ${label}`, `<a href="sci${ch}on://artifact/${id}">x</a>`],
        [`leading ${label} uppercase`, `<a href="${ch}SCION://artifact/${id}">x</a>`],
        [`leading ${label} mixed-case`, `<a href="${ch}ScIoN://ArTiFaCt/${id}@2">x</a>`],
      ] as const;

      for (const [desc, raw] of variants) {
        const frag = renderer.renderInertFragment(raw, { allowScionArtifactLinks: true });
        const a = frag.querySelector('a');
        expect(a?.hasAttribute('href'), `${desc}: href should be stripped`).toBe(false);
      }
    }

    // Tab, newline, and CR inside the scheme (plain and with leading U+FEFF/U+202F)
    const schemeControlCases = [
      `<a href="sci\ton://artifact/${id}">tab</a>`,
      `<a href="sci\non://artifact/${id}">lf</a>`,
      `<a href="sci\ron://artifact/${id}">cr</a>`,
      `<a href="sc\ti\no\rn://artifact/${id}">mixed-ctrl</a>`,
      `<a href="\uFEFFsci\ton://artifact/${id}">bom-tab</a>`,
      `<a href="\u202Fsci\non://artifact/${id}">nnbsp-lf</a>`,
      `<a href="ScIoN://ArTiFaCt/${id}">mixed-case</a>`,
      `<a href="\u202Fscion://ARTIFACT/${id}">nnbsp-upper-host</a>`,
    ];
    for (const raw of schemeControlCases) {
      const frag = renderer.renderInertFragment(raw, { allowScionArtifactLinks: true });
      const a = frag.querySelector('a');
      expect(a?.hasAttribute('href'), `href stripped for ${JSON.stringify(raw)}`).toBe(false);
    }

    // Non-<a href> elements and attributes (plain and with leading U+FEFF / U+202F)
    const nonAnchorCases: Array<{ desc: string; html: string; selector: string; attr: string }> = [
      {
        desc: 'img[src] with U+FEFF',
        html: `<img src="\uFEFF${validUri}" alt="x">`,
        selector: 'img',
        attr: 'src',
      },
      {
        desc: 'img[src] with U+202F',
        html: `<img src="\u202F${validUri}" alt="x">`,
        selector: 'img',
        attr: 'src',
      },
      {
        desc: 'form[action] plain',
        html: `<form action="${validUri}"><button>go</button></form>`,
        selector: 'form',
        attr: 'action',
      },
      {
        desc: 'form[action] with U+FEFF',
        html: `<form action="\uFEFF${validUri}"><button>go</button></form>`,
        selector: 'form',
        attr: 'action',
      },
      {
        desc: 'form[action] with U+202F',
        html: `<form action="\u202F${validUri}"><button>go</button></form>`,
        selector: 'form',
        attr: 'action',
      },
      {
        desc: 'button[formaction] with U+FEFF',
        html: `<button formaction="\uFEFF${validUri}">go</button>`,
        selector: 'button',
        attr: 'formaction',
      },
      {
        desc: 'svg a[href] plain',
        html: `<svg><a href="${validUri}"><text>x</text></a></svg>`,
        selector: 'svg a',
        attr: 'href',
      },
      {
        desc: 'svg a[href] with U+FEFF',
        html: `<svg><a href="\uFEFF${validUri}"><text>x</text></a></svg>`,
        selector: 'svg a',
        attr: 'href',
      },
      {
        desc: 'svg a[href] with U+202F',
        html: `<svg><a href="\u202F${validUri}"><text>x</text></a></svg>`,
        selector: 'svg a',
        attr: 'href',
      },
      {
        desc: 'svg a[xlink:href] plain',
        html: `<svg><a xlink:href="${validUri}"><text>x</text></a></svg>`,
        selector: 'svg a',
        attr: 'xlink:href',
      },
      {
        desc: 'svg a[xlink:href] with U+FEFF',
        html: `<svg><a xlink:href="\uFEFF${validUri}"><text>x</text></a></svg>`,
        selector: 'svg a',
        attr: 'xlink:href',
      },
      {
        desc: 'a[xlink:href] with U+FEFF',
        html: `<a xlink:href="\uFEFF${validUri}">x</a>`,
        selector: 'a',
        attr: 'xlink:href',
      },
    ];
    for (const { desc, html, selector, attr } of nonAnchorCases) {
      const frag = renderer.renderInertFragment(html, { allowScionArtifactLinks: true });
      const el = frag.querySelector(selector);
      expect(el?.hasAttribute(attr) ?? false, `${desc}: ${attr} should be stripped`).toBe(false);
    }

    // Valid canonical <a href> still survives on render, renderFragment, and renderInertFragment
    expect(
      renderer
        .renderInertFragment(`<a href="${validUri}">ok</a>`, {
          allowScionArtifactLinks: true,
        })
        .querySelector('a')
        ?.getAttribute('href')
    ).toBe(validUri);
  });
});
