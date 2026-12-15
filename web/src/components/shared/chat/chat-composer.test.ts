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
 * Tests for per-file attachment upload results in the composer (#1045).
 *
 * The server takes each file on its own merits, so a batch can come back part
 * stored and part refused. The composer has to keep what was stored and name
 * what was not — collapsing the answer into a single "upload failed" throws
 * away both halves of it.
 */

import { describe, it, expect, vi, beforeAll, beforeEach, afterEach } from 'vitest';
import '@shoelace-style/shoelace/dist/components/textarea/textarea.js';
import { cssDeclaration, elementStyleRules } from '../../pages/__fixtures__/css-rules.js';

/* eslint-disable @typescript-eslint/no-explicit-any */

const apiFetch = vi.fn(() => Promise.resolve(new Response('{}', { status: 200 })));
const showToast = vi.fn();

vi.mock('../../../client/api.js', async (importOriginal) => {
  const actual = await importOriginal<typeof import('../../../client/api.js')>();
  return { ...actual, apiFetch };
});
vi.mock('../../../utils/toast.js', () => ({ showToast }));

/** The hub's upload limits as GET /api/v1/settings/public publishes them. */
let publicUploads: Record<string, number> | undefined;
vi.mock('../../../client/server-feature-flags.js', () => ({
  getPublicSettings: () => Promise.resolve(publicUploads ? { uploads: publicUploads } : null),
}));

let ATTACHMENT_ACCEPT: string;
let PASTE_TO_ATTACHMENT_THRESHOLD: number;

/** A composer with a file already chosen in its hidden input. */
function createComposer(): any {
  const el = document.createElement('scion-chat-composer') as any;
  el.conversationMode = true;
  el.projectId = 'proj-1';
  return el;
}

/** Drive the file picker's change handler with a set of files. */
async function selectFiles(el: any, names: string[]): Promise<void> {
  const files = names.map((name) => new File(['content'], name));
  await el.handleFileSelected({ target: { files } });
}

function respondWith(status: number, body: unknown): void {
  apiFetch.mockResolvedValue(new Response(JSON.stringify(body), { status }));
}

const STORED = {
  id: 'att-1',
  name: 'compose.yaml',
  mime: 'text/plain',
  size: 12,
  url: '/api/v1/chat/attachments/att-1',
};

beforeAll(async () => {
  const mod = await import('./chat-composer.js');
  ATTACHMENT_ACCEPT = (mod as any).ATTACHMENT_ACCEPT;
  PASTE_TO_ATTACHMENT_THRESHOLD = (mod as any).PASTE_TO_ATTACHMENT_THRESHOLD;
});

afterEach(() => {
  vi.clearAllMocks();
  publicUploads = undefined;
  document.body.innerHTML = '';
});

describe('composer — upload limits from the hub', () => {
  it('names the hub limit for a file over it and does not send it', async () => {
    publicUploads = { maxAttachmentSize: 1024 };
    const el = createComposer();
    const big = new File(['x'], 'big.log');
    Object.defineProperty(big, 'size', { value: 2048 });

    await el.uploadFiles([big]);

    expect(apiFetch).not.toHaveBeenCalled();
    expect(el.uploadFailures).toEqual([
      { name: 'big.log', error: 'exceeds the maximum size of 1 KiB' },
    ]);
  });

  it('sends accepted files and records pre-send size failures for oversized ones', async () => {
    publicUploads = { maxAttachmentSize: 1024 };
    const el = createComposer();
    respondWith(201, { attachments: [STORED], failures: [] });
    const ok = new File(['hello'], 'compose.yaml');
    const big = new File(['x'], 'huge.bin');
    Object.defineProperty(big, 'size', { value: 2048 });

    await el.uploadFiles([ok, big]);

    expect(apiFetch).toHaveBeenCalledTimes(1);
    expect(el.pendingFiles).toEqual([STORED]);
    expect(el.uploadFailures).toEqual([
      { name: 'huge.bin', error: 'exceeds the maximum size of 1 KiB' },
    ]);
  });

  it('renders raster images as thumbnails but never renders SVG or HTML inline in pending files', async () => {
    const el = createComposer();
    document.body.appendChild(el);
    try {
      el.pendingFiles = [
        {
          id: 'att-png',
          name: 'shot.png',
          mime: 'image/png',
          size: 100,
          url: '/api/v1/chat/attachments/att-png',
        },
        {
          id: 'att-svg',
          name: 'diagram.svg',
          mime: 'image/svg+xml',
          size: 100,
          url: '/api/v1/chat/attachments/att-svg',
        },
        {
          id: 'att-html',
          name: 'report.html',
          mime: 'text/html',
          size: 100,
          url: '/api/v1/chat/attachments/att-html',
        },
      ];
      await el.updateComplete;

      const rows = Array.from(el.shadowRoot?.querySelectorAll('.pending-file') ?? []);
      expect(rows).toHaveLength(3);
      expect(rows[0].querySelector('img')?.getAttribute('src')).toBe(
        '/api/v1/chat/attachments/att-png'
      );
      expect(rows[1].querySelector('img')).toBeNull();
      expect(rows[1].querySelector('sl-icon[name="file-earmark"]')).not.toBeNull();
      expect(rows[2].querySelector('img')).toBeNull();
      expect(rows[2].querySelector('sl-icon[name="file-earmark"]')).not.toBeNull();
    } finally {
      el.remove();
    }
  });
});

describe('composer — partial upload results', () => {
  it('keeps the stored files and records the refused ones', async () => {
    const el = createComposer();
    respondWith(201, {
      attachments: [STORED],
      failures: [{ name: 'bad.exe', error: 'files with a .exe extension are not accepted' }],
    });

    await selectFiles(el, ['compose.yaml', 'bad.exe']);

    expect(el.pendingFiles).toHaveLength(1);
    expect(el.pendingFiles[0].name).toBe('compose.yaml');
    expect(el.uploadFailures).toEqual([
      { name: 'bad.exe', error: 'files with a .exe extension are not accepted' },
    ]);
  });

  it('records failures from a batch where nothing was stored', async () => {
    const el = createComposer();
    respondWith(400, {
      attachments: [],
      failures: [{ name: 'a.exe', error: 'not accepted' }],
    });

    await selectFiles(el, ['a.exe']);

    expect(el.pendingFiles).toHaveLength(0);
    expect(el.uploadFailures).toHaveLength(1);
  });

  it('does not raise a composer-error when the failures are per file', async () => {
    const el = createComposer();
    respondWith(400, { attachments: [], failures: [{ name: 'a.exe', error: 'not accepted' }] });
    const errors: string[] = [];
    el.addEventListener('composer-error', (e: CustomEvent<{ message: string }>) =>
      errors.push(e.detail.message)
    );

    await selectFiles(el, ['a.exe']);

    expect(errors).toEqual([]);
  });

  it('still raises a composer-error when the whole request failed', async () => {
    const el = createComposer();
    respondWith(503, { message: 'Attachments not available' });
    const errors: string[] = [];
    el.addEventListener('composer-error', (e: CustomEvent<{ message: string }>) =>
      errors.push(e.detail.message)
    );

    await selectFiles(el, ['compose.yaml']);

    expect(errors).toEqual(['Attachments not available']);
  });

  it('clears earlier failures on the next successful upload', async () => {
    const el = createComposer();
    respondWith(400, { attachments: [], failures: [{ name: 'a.exe', error: 'not accepted' }] });
    await selectFiles(el, ['a.exe']);
    expect(el.uploadFailures).toHaveLength(1);

    respondWith(201, { attachments: [STORED], failures: [] });
    await selectFiles(el, ['compose.yaml']);

    expect(el.uploadFailures).toEqual([]);
  });
});

describe('composer — failure rendering', () => {
  async function mount(): Promise<any> {
    const el = createComposer();
    document.body.appendChild(el);
    await el.updateComplete;
    return el;
  }

  it('names each refused file and its reason', async () => {
    const el = await mount();
    el.uploadFailures = [
      { name: 'bad.exe', error: 'files with a .exe extension are not accepted' },
      { name: 'huge.log', error: 'file exceeds the maximum size of 10485760 bytes' },
    ];
    await el.updateComplete;

    const rows = [...el.shadowRoot.querySelectorAll('.upload-failure')];
    expect(rows).toHaveLength(2);
    expect(rows[0]?.textContent).toContain('bad.exe');
    expect(rows[0]?.textContent).toContain('.exe extension are not accepted');
    expect(rows[1]?.textContent).toContain('huge.log');
  });

  it('shows nothing when every file was accepted', async () => {
    const el = await mount();

    expect(el.shadowRoot.querySelector('.upload-failures')).toBeNull();
  });

  it('dismisses the row that was clicked and keeps the rest', async () => {
    const el = await mount();
    el.uploadFailures = [
      { name: 'a.exe', error: 'not accepted' },
      { name: 'b.sh', error: 'not accepted' },
      { name: 'c.bat', error: 'not accepted' },
    ];
    await el.updateComplete;

    const dismissRows = [...el.shadowRoot.querySelectorAll('.dismiss-btn')];
    (dismissRows[1] as HTMLButtonElement).click();
    await el.updateComplete;

    expect(el.uploadFailures.map((f: { name: string }) => f.name)).toEqual(['a.exe', 'c.bat']);
    expect(el.shadowRoot.querySelectorAll('.upload-failure')).toHaveLength(2);
  });

  it('clears the surface once the last row is dismissed', async () => {
    const el = await mount();
    el.uploadFailures = [{ name: 'bad.exe', error: 'not accepted' }];
    await el.updateComplete;

    (el.shadowRoot.querySelector('.dismiss-btn') as HTMLButtonElement).click();
    await el.updateComplete;

    expect(el.uploadFailures).toEqual([]);
    expect(el.shadowRoot.querySelector('.upload-failures')).toBeNull();
  });
});

describe('composer — whole-request error messages', () => {
  it('reads the reason out of the hub error envelope', async () => {
    const el = createComposer();
    respondWith(503, {
      error: { code: 'SERVICE_UNAVAILABLE', message: 'Attachments not available' },
    });
    const errors: string[] = [];
    el.addEventListener('composer-error', (e: CustomEvent<{ message: string }>) =>
      errors.push(e.detail.message)
    );

    await selectFiles(el, ['compose.yaml']);

    expect(errors).toEqual(['Attachments not available']);
  });

  it('falls back to a generic message when the body carries no reason', async () => {
    const el = createComposer();
    respondWith(500, {});
    const errors: string[] = [];
    el.addEventListener('composer-error', (e: CustomEvent<{ message: string }>) =>
      errors.push(e.detail.message)
    );

    await selectFiles(el, ['compose.yaml']);

    expect(errors).toEqual(['Upload failed']);
  });
});

describe('composer — file picker filter', () => {
  it('ATTACHMENT_ACCEPT is empty so the picker offers all files', () => {
    expect(ATTACHMENT_ACCEPT).toBe('');
  });

  it('does not restrict the file input with an accept attribute', async () => {
    const el = createComposer();
    document.body.appendChild(el);
    await el.updateComplete;

    const input = el.shadowRoot.querySelector('input[type="file"]');
    expect(input).toBeTruthy();
    // No accept attribute — the server enforces the deny-list.
    expect(input?.hasAttribute('accept')).toBe(false);
  });
});

// ── Paste-to-attachment auto-conversion ──────────────────────────────────

/** Build a minimal paste event with the given plain text on the clipboard. */
function makePasteEvent(text: string, imageFiles?: File[]): ClipboardEvent {
  const items: DataTransferItem[] = [];
  if (imageFiles) {
    for (const f of imageFiles) {
      items.push({ kind: 'file', type: f.type, getAsFile: () => f, getAsString: () => {} } as any);
    }
  }
  if (text) {
    items.push({
      kind: 'string',
      type: 'text/plain',
      getAsFile: () => null,
      getAsString: (cb: (s: string) => void) => cb(text),
    } as any);
  }

  const clipboardData = {
    items,
    getData: (format: string) => (format === 'text/plain' ? text : ''),
  } as any;

  const event = new Event('paste', { bubbles: true, cancelable: true }) as any;
  event.clipboardData = clipboardData;
  // Add a working preventDefault that sets defaultPrevented.
  let prevented = false;
  event.preventDefault = () => {
    prevented = true;
  };
  Object.defineProperty(event, 'defaultPrevented', { get: () => prevented });
  return event as ClipboardEvent;
}

describe('composer — paste-to-attachment', () => {
  it('lets short pastes fall through to the textarea', () => {
    const el = createComposer();
    const shortText = 'a'.repeat(PASTE_TO_ATTACHMENT_THRESHOLD - 1);
    const event = makePasteEvent(shortText);

    el.handlePaste(event);

    expect(event.defaultPrevented).toBe(false);
    expect(apiFetch).not.toHaveBeenCalled();
    expect(showToast).not.toHaveBeenCalled();
  });

  it('converts pastes over the threshold into a text attachment upload', async () => {
    const el = createComposer();
    respondWith(201, {
      attachments: [
        {
          id: 'att-paste',
          name: 'pasted-text.txt',
          mime: 'text/plain',
          size: 1501,
          url: '/api/v1/chat/attachments/att-paste',
        },
      ],
      failures: [],
    });
    const longText = 'x'.repeat(PASTE_TO_ATTACHMENT_THRESHOLD + 1);
    const event = makePasteEvent(longText);

    el.handlePaste(event);

    expect(event.defaultPrevented).toBe(true);
    // uploadFiles is async — wait for the microtask to flush.
    await vi.waitFor(() => expect(apiFetch).toHaveBeenCalledTimes(1));

    // The uploaded FormData should contain a File with the pasted text.
    const call = apiFetch.mock.calls[0];
    expect(call[0]).toBe('/api/v1/chat/attachments');
    const body = call[1].body as FormData;
    const uploaded = body.get('files') as File;
    expect(uploaded).toBeInstanceOf(File);
    expect(uploaded.type).toBe('text/plain');
    expect(uploaded.name).toMatch(/^pasted-text-.*\.txt$/);
    const content = await uploaded.text();
    expect(content).toBe(longText);

    // Toast was shown.
    expect(showToast).toHaveBeenCalledWith('Large paste converted to text attachment', 'primary');
  });

  it('gives image pastes precedence over text conversion', async () => {
    const el = createComposer();
    respondWith(201, { attachments: [], failures: [] });
    const imageFile = new File(['img'], 'screenshot.png', { type: 'image/png' });
    const longText = 'x'.repeat(PASTE_TO_ATTACHMENT_THRESHOLD + 500);
    const event = makePasteEvent(longText, [imageFile]);

    el.handlePaste(event);

    expect(event.defaultPrevented).toBe(true);
    // Wait for the image upload to complete so it doesn't leak into later tests.
    await vi.waitFor(() => expect(apiFetch).toHaveBeenCalledTimes(1));
    // The upload was for the image, not the text — no toast.
    expect(showToast).not.toHaveBeenCalled();
  });

  it('skips paste-to-attachment in edit mode', () => {
    const el = createComposer();
    el.editMessage = { messageId: 'msg-1', content: 'original' };
    const longText = 'y'.repeat(PASTE_TO_ATTACHMENT_THRESHOLD + 100);
    const event = makePasteEvent(longText);

    el.handlePaste(event);

    expect(event.defaultPrevented).toBe(false);
    expect(apiFetch).not.toHaveBeenCalled();
    expect(showToast).not.toHaveBeenCalled();
  });

  it('does not convert pastes at exactly the threshold', () => {
    const el = createComposer();
    const exactText = 'a'.repeat(PASTE_TO_ATTACHMENT_THRESHOLD);
    const event = makePasteEvent(exactText);

    el.handlePaste(event);

    expect(event.defaultPrevented).toBe(false);
    expect(apiFetch).not.toHaveBeenCalled();
  });

  it('lets large paste fall through when at attachment limit', () => {
    const el = createComposer();
    // Simulate 10 pending files
    el.pendingFiles = Array.from({ length: 10 }, (_, i) => ({
      id: `att-${i}`,
      name: `file-${i}.txt`,
      mime: 'text/plain',
      size: 100,
      url: `/att/${i}`,
    }));
    const longText = 'z'.repeat(PASTE_TO_ATTACHMENT_THRESHOLD + 1);
    const event = makePasteEvent(longText);

    el.handlePaste(event);

    expect(event.defaultPrevented).toBe(false);
    expect(apiFetch).not.toHaveBeenCalled();
    expect(showToast).not.toHaveBeenCalled();
  });
});

// ── Caret-end focus hardening (reply target set before sl-textarea upgrades) ──

/**
 * `focusTextareaCaretEnd()` (triggered by a `replyTo` change) reaches into
 * `<sl-textarea>`'s shadow DOM for the native `<textarea>`. If that lookup
 * runs before `<sl-textarea>` has finished its own first render, the shadow
 * DOM is still empty and the lookup returns null, silently dropping focus.
 * No code path sets `replyTo` that early today (see chat-thread.test.ts's
 * reply-focus suite for the real flow), but the composer hardens against it:
 * retry once after the child's own `updateComplete`, and fall back to
 * focusing the `<sl-textarea>` host if the inner textarea still can't be
 * found.
 */
describe('composer — caret-end focus hardening when sl-textarea is not yet upgraded', () => {
  async function mountBare(): Promise<any> {
    const el = document.createElement('scion-chat-composer') as any;
    document.body.appendChild(el);
    await el.updateComplete;
    const slTextarea = el.shadowRoot.querySelector('sl-textarea');
    await slTextarea.updateComplete;
    return { el, slTextarea };
  }

  afterEach(() => {
    document.body.innerHTML = '';
  });

  it('retries after the child upgrades instead of dropping focus, keeping the caret at the end', async () => {
    const { el, slTextarea } = await mountBare();
    const textarea = slTextarea.shadowRoot.querySelector('textarea') as HTMLTextAreaElement;

    // Simulate an in-progress draft the user already typed, caret left at
    // the start — a real input event so `el.text` matches the DOM value and
    // Lit's `live()` binding won't itself reset the caret on the next render.
    textarea.value = 'draft so far';
    textarea.selectionStart = textarea.selectionEnd = 0;
    textarea.dispatchEvent(new Event('input', { bubbles: true, composed: true }));
    await el.updateComplete;

    const realGetTextareaElement = el.getTextareaElement.bind(el);
    let calls = 0;
    // First lookup simulates <sl-textarea> not having rendered its shadow
    // DOM yet; later lookups behave normally.
    el.getTextareaElement = (): HTMLTextAreaElement | null => {
      calls++;
      return calls === 1 ? null : realGetTextareaElement();
    };

    el.replyTo = { messageId: 'm1', senderName: 'Ann', content: 'hi' };
    await el.updateComplete;

    await vi.waitFor(() => {
      expect(slTextarea.shadowRoot?.activeElement).toBe(textarea);
      expect(textarea.selectionStart).toBe('draft so far'.length);
      expect(textarea.selectionEnd).toBe('draft so far'.length);
    });
    // Confirms the retry branch, not just the first-try success path, ran.
    expect(calls).toBeGreaterThanOrEqual(2);
  });

  it('falls back to focusing the sl-textarea host if the inner textarea never appears', async () => {
    const { el, slTextarea } = await mountBare();
    el.getTextareaElement = (): null => null;

    el.replyTo = { messageId: 'm1', senderName: 'Ann', content: 'hi' };
    await el.updateComplete;

    await vi.waitFor(() => {
      expect(el.shadowRoot.activeElement).toBe(slTextarea);
    });
  });
});

describe('isComposing', () => {
  afterEach(() => {
    document.body.innerHTML = '';
    vi.unstubAllGlobals();
  });

  function stubTouchPrimary(touch: boolean): void {
    vi.stubGlobal(
      'matchMedia',
      vi.fn((query: string) => ({
        matches: touch && query.includes('pointer: coarse'),
        media: query,
        addEventListener: () => {},
        removeEventListener: () => {},
      }))
    );
  }

  async function mountFocused(): Promise<any> {
    const el = createComposer();
    document.body.appendChild(el);
    await el.updateComplete;
    Object.defineProperty(el.shadowRoot, 'activeElement', {
      configurable: true,
      get: () => el.shadowRoot.querySelector('sl-textarea'),
    });
    return el;
  }

  it('is true with draft text on any device', async () => {
    stubTouchPrimary(false);
    const el = createComposer();
    document.body.appendChild(el);
    await el.updateComplete;
    expect(el.isComposing).toBe(false);
    el.text = '   ';
    expect(el.isComposing).toBe(false);
    el.text = 'half a thought';
    expect(el.isComposing).toBe(true);
  });

  it('on desktop, focus alone is not composing (it stays after every send)', async () => {
    stubTouchPrimary(false);
    const el = await mountFocused();
    expect(el.isComposing).toBe(false);
  });

  it('on touch, focus means the keyboard is up, so it counts', async () => {
    stubTouchPrimary(true);
    const el = await mountFocused();
    expect(el.isComposing).toBe(true);
  });
});

/**
 * A DM belongs to no project: the hub accepts only a project-less upload
 * there and refuses a project-scoped one at send ("attachment … is not
 * available in this conversation", ptone/scion#5084). The composer can hold a
 * projectId in a DM (an agent DM carries the agent's project, a DM opened in a
 * project scope carries that project), so the upload must leave it out.
 */
describe('composer — upload project scope', () => {
  /** The FormData of the single upload request made so far. */
  function uploadForm(): FormData {
    const call = apiFetch.mock.calls.find((c: any[]) => c[0] === '/api/v1/chat/attachments') as
      | any[]
      | undefined;
    expect(call).toBeTruthy();
    return (call![1] as RequestInit).body as FormData;
  }

  for (const [label, projectId] of [
    ['an agent DM (agent project)', 'proj-agent'],
    ['a DM opened in a project scope', 'proj-scope'],
    ['a DM with no project', ''],
  ] as const) {
    it(`sends no project_id in ${label}`, async () => {
      const el = document.createElement('scion-chat-composer') as any;
      el.conversationMode = 'dm';
      el.projectId = projectId;
      respondWith(201, { attachments: [STORED], failures: [] });

      await selectFiles(el, ['compose.yaml']);

      const form = uploadForm();
      expect(form.has('project_id')).toBe(false);
      expect(form.getAll('files')).toHaveLength(1);
      expect(el.pendingFiles.map((f: { id: string }) => f.id)).toEqual(['att-1']);
    });
  }

  it('sends the project_id in a group or topic conversation', async () => {
    const el = document.createElement('scion-chat-composer') as any;
    el.conversationMode = 'thread';
    el.projectId = 'proj-1';
    respondWith(201, { attachments: [STORED], failures: [] });

    await selectFiles(el, ['compose.yaml']);

    expect(uploadForm().get('project_id')).toBe('proj-1');
  });

  it('treats a dm: conversation key as a DM even without conversationMode', async () => {
    const el = document.createElement('scion-chat-composer') as any;
    el.conversationMode = '';
    el.conversationKey = 'dm:user:u1:user:u2';
    el.projectId = 'proj-scope';
    respondWith(201, { attachments: [STORED], failures: [] });

    await selectFiles(el, ['compose.yaml']);

    expect(uploadForm().has('project_id')).toBe(false);
  });

  it('a topic key with thread mode still sends the project_id', async () => {
    const el = document.createElement('scion-chat-composer') as any;
    el.conversationMode = 'thread';
    el.conversationKey = 'topic-a';
    el.projectId = 'proj-1';
    respondWith(201, { attachments: [STORED], failures: [] });

    await selectFiles(el, ['compose.yaml']);

    expect(uploadForm().get('project_id')).toBe('proj-1');
  });
});

/**
 * The composer is reused across conversations. What was pending in one
 * conversation must not be sent in the next: a topic upload carries the
 * topic's project, which a DM refuses at send.
 */
describe('composer — conversation switch', () => {
  // Drafts live in localStorage; each test starts and ends with none.
  beforeEach(() => localStorage.clear());
  afterEach(() => localStorage.clear());

  /** Mount a composer open on topic A. */
  async function mountTopic(): Promise<any> {
    const el = document.createElement('scion-chat-composer') as any;
    el.conversationMode = 'thread';
    el.conversationKey = 'topic-a';
    el.projectId = 'proj-1';
    document.body.appendChild(el);
    await el.updateComplete;
    return el;
  }

  /** Switch the mounted composer to DM B. */
  async function switchToDM(el: any): Promise<void> {
    el.conversationMode = 'dm';
    el.conversationKey = 'dm:user:u1:user:u2';
    await el.updateComplete;
  }

  function uploadCalls(): any[][] {
    return apiFetch.mock.calls.filter((c: any[]) => c[0] === '/api/v1/chat/attachments');
  }

  it('drops topic uploads on a switch; the next DM upload has no project_id', async () => {
    const el = await mountTopic();
    respondWith(201, {
      attachments: [STORED],
      failures: [{ name: 'bad.exe', error: 'not accepted' }],
    });
    await selectFiles(el, ['compose.yaml', 'bad.exe']);
    expect((uploadCalls()[0][1].body as FormData).get('project_id')).toBe('proj-1');
    expect(el.pendingFiles).toHaveLength(1);
    expect(el.uploadFailures).toHaveLength(1);

    await switchToDM(el);
    expect(el.pendingFiles).toEqual([]);
    expect(el.uploadFailures).toEqual([]);

    respondWith(201, { attachments: [{ ...STORED, id: 'att-2' }], failures: [] });
    await selectFiles(el, ['compose.yaml']);
    expect((uploadCalls()[1][1].body as FormData).has('project_id')).toBe(false);
    expect(el.pendingFiles.map((f: { id: string }) => f.id)).toEqual(['att-2']);
  });

  it('does not send an artifact picked in topic A in DM B', async () => {
    const el = await mountTopic();
    el.handleArtifactsPicked(
      new CustomEvent('artifact-picker-select', {
        detail: {
          artifacts: [{ id: 'art-a', ref: 'scion://artifact/art-a', title: 'Notes', version: 1 }],
        },
      })
    );
    await el.updateComplete;
    expect(el.pendingArtifacts).toHaveLength(1);

    await switchToDM(el);
    expect(el.pendingArtifacts).toEqual([]);

    el.text = 'hello';
    const sent: any[] = [];
    el.addEventListener('chat-send', (e: CustomEvent) => sent.push(e.detail));
    el.handleSend();
    expect(sent).toHaveLength(1);
    expect(sent[0]).not.toHaveProperty('artifactRefs');
    expect(sent[0]).not.toHaveProperty('plain');
    expect(sent[0].attachmentIds).toEqual([]);
  });

  /** Make the next apiFetch call wait until the returned settle function runs. */
  function deferUpload(): (settle: () => Response | Error) => void {
    let resolve!: (r: Response) => void;
    let reject!: (e: Error) => void;
    apiFetch.mockImplementationOnce(
      () =>
        new Promise<Response>((res, rej) => {
          resolve = res;
          reject = rej;
        })
    );
    return (settle) => {
      const out = settle();
      if (out instanceof Error) reject(out);
      else resolve(out);
    };
  }

  function storedWithFailure(): Response {
    const body = { attachments: [STORED], failures: [{ name: 'bad.exe', error: 'not accepted' }] };
    return new Response(JSON.stringify(body), { status: 201 });
  }

  function requestError(): Response {
    return new Response(JSON.stringify({ message: 'Attachments not available' }), { status: 503 });
  }

  function networkError(): Error {
    return new Error('network down');
  }

  const LATE_OUTCOMES: Array<[string, () => Response | Error]> = [
    ['stored files and per-file failures', storedWithFailure],
    ['a whole-request error', requestError],
    ['a network error', networkError],
  ];

  for (const [label, outcome] of LATE_OUTCOMES) {
    it(`drops ${label} from an upload that settles after a switch`, async () => {
      const el = await mountTopic();
      const errors: string[] = [];
      el.addEventListener('composer-error', (e: CustomEvent<{ message: string }>) =>
        errors.push(e.detail.message)
      );
      const settle = deferUpload();

      const upload = el.uploadFiles([new File(['content'], 'compose.yaml')]);
      await vi.waitFor(() => expect(uploadCalls()).toHaveLength(1));
      expect(el.uploading).toBe(true);

      await switchToDM(el);
      expect(el.uploading).toBe(false);

      settle(outcome);
      await upload;
      await el.updateComplete;

      expect(el.pendingFiles).toEqual([]);
      expect(el.uploadFailures).toEqual([]);
      expect(errors).toEqual([]);
      expect(el.uploading).toBe(false);
    });
  }

  it('a topic send that fails after a switch restores nothing into the DM', async () => {
    const { chatDraftStorageKey } = await import('../../../client/chat-drafts.js');
    const el = await mountTopic();
    respondWith(201, { attachments: [STORED], failures: [] });
    await selectFiles(el, ['compose.yaml']);
    el.handleArtifactsPicked(
      new CustomEvent('artifact-picker-select', {
        detail: {
          artifacts: [{ id: 'art-a', ref: 'scion://artifact/art-a', title: 'Notes', version: 1 }],
        },
      })
    );
    el.text = 'for the topic';
    const sent: any[] = [];
    el.addEventListener('chat-send', (e: CustomEvent) => sent.push(e.detail));
    el.handleSend();
    expect(sent).toHaveLength(1);
    expect(sent[0].attachmentIds).toEqual(['att-1']);

    await switchToDM(el);
    sent[0].onError('boom');
    await el.updateComplete;

    expect(el.pendingFiles).toEqual([]);
    expect(el.pendingArtifacts).toEqual([]);
    expect(el.text).toBe('');
    // The text is kept as the topic's draft, under the usual draft rules.
    expect(localStorage.getItem(chatDraftStorageKey('topic-a'))).toBe('for the topic');
    expect(localStorage.getItem(chatDraftStorageKey('dm:user:u1:user:u2'))).toBeNull();
  });

  it("a topic send that fails after a switch leaves the DM's own upload alone", async () => {
    const el = await mountTopic();
    el.text = 'for the topic';
    const sent: any[] = [];
    el.addEventListener('chat-send', (e: CustomEvent) => sent.push(e.detail));
    el.handleSend();

    await switchToDM(el);
    respondWith(201, { attachments: [{ ...STORED, id: 'att-dm' }], failures: [] });
    await selectFiles(el, ['dm.txt']);
    sent[0].onError('boom');
    await el.updateComplete;

    expect(el.pendingFiles.map((f: { id: string }) => f.id)).toEqual(['att-dm']);
    expect(el.text).toBe('');
  });

  it('a schedule that fails after a switch restores nothing into the DM', async () => {
    const { chatDraftStorageKey } = await import('../../../client/chat-drafts.js');
    const el = await mountTopic();
    el.text = 'send this later';
    const scheduled: any[] = [];
    el.addEventListener('chat-schedule', (e: CustomEvent) => scheduled.push(e.detail));
    el.doSchedule('2026-10-15T09:00:00Z');
    expect(scheduled).toHaveLength(1);
    expect(el.text).toBe('');

    await switchToDM(el);
    el.text = 'typed in the DM';
    scheduled[0].onError('boom');
    await el.updateComplete;

    expect(el.text).toBe('typed in the DM');
    expect(el.pendingFiles).toEqual([]);
    expect(el.pendingArtifacts).toEqual([]);
    expect(localStorage.getItem(chatDraftStorageKey('topic-a'))).toBe('send this later');
    expect(localStorage.getItem(chatDraftStorageKey('dm:user:u1:user:u2'))).toBeNull();
  });

  it('a send that fails after switching away and back restores everything', async () => {
    const el = await mountTopic();
    respondWith(201, { attachments: [STORED], failures: [] });
    await selectFiles(el, ['compose.yaml']);
    el.handleArtifactsPicked(
      new CustomEvent('artifact-picker-select', {
        detail: {
          artifacts: [{ id: 'art-a', ref: 'scion://artifact/art-a', title: 'Notes', version: 1 }],
        },
      })
    );
    el.text = 'for the topic';
    const sent: any[] = [];
    el.addEventListener('chat-send', (e: CustomEvent) => sent.push(e.detail));
    el.handleSend();

    await switchToDM(el);
    el.conversationMode = 'thread';
    el.conversationKey = 'topic-a';
    await el.updateComplete;
    sent[0].onError('boom');
    await el.updateComplete;

    expect(el.pendingFiles.map((f: { id: string }) => f.id)).toEqual(['att-1']);
    expect(el.pendingArtifacts).toHaveLength(1);
    expect(el.text).toBe('for the topic');
  });

  it('a topic send that fails without a switch restores files and artifacts', async () => {
    const el = await mountTopic();
    respondWith(201, { attachments: [STORED], failures: [] });
    await selectFiles(el, ['compose.yaml']);
    el.handleArtifactsPicked(
      new CustomEvent('artifact-picker-select', {
        detail: {
          artifacts: [{ id: 'art-a', ref: 'scion://artifact/art-a', title: 'Notes', version: 1 }],
        },
      })
    );
    el.text = 'for the topic';
    const sent: any[] = [];
    el.addEventListener('chat-send', (e: CustomEvent) => sent.push(e.detail));
    el.handleSend();
    expect(el.pendingFiles).toEqual([]);

    sent[0].onError('boom');
    await el.updateComplete;

    expect(el.pendingFiles.map((f: { id: string }) => f.id)).toEqual(['att-1']);
    expect(el.pendingArtifacts).toHaveLength(1);
    expect(el.text).toBe('for the topic');
  });

  it("keeps the indicator on while a DM upload runs after topic A's settles", async () => {
    const el = await mountTopic();
    const settleA = deferUpload();
    const uploadA = el.uploadFiles([new File(['a'], 'a.txt')]);
    await vi.waitFor(() => expect(uploadCalls()).toHaveLength(1));

    await switchToDM(el);
    const settleB = deferUpload();
    const uploadB = el.uploadFiles([new File(['b'], 'b.txt')]);
    await vi.waitFor(() => expect(uploadCalls()).toHaveLength(2));
    expect(el.uploading).toBe(true);

    settleA(() => new Response(JSON.stringify({ attachments: [STORED] }), { status: 201 }));
    await uploadA;
    el.requestUpdate();
    await el.updateComplete;
    expect(el.uploading).toBe(true);
    expect(el.shadowRoot?.querySelectorAll('.upload-progress')).toHaveLength(1);
    expect(el.shadowRoot?.querySelector('.upload-progress')?.textContent).toContain('Uploading...');
    expect(el.shadowRoot?.querySelector('.send-btn')?.hasAttribute('disabled')).toBe(true);
    expect(el.pendingFiles).toEqual([]);

    const bodyB = JSON.stringify({ attachments: [{ ...STORED, id: 'att-b' }] });
    settleB(() => new Response(bodyB, { status: 201 }));
    await uploadB;
    await el.updateComplete;
    expect(el.uploading).toBe(false);
    expect(el.shadowRoot?.querySelectorAll('.upload-progress')).toHaveLength(0);
    expect(el.shadowRoot?.querySelector('.send-btn')?.hasAttribute('disabled')).toBe(false);
    expect(el.pendingFiles.map((f: { id: string }) => f.id)).toEqual(['att-b']);
  });

  it('still applies an upload that settles without a switch', async () => {
    const el = await mountTopic();
    const settle = deferUpload();
    const upload = el.uploadFiles([new File(['content'], 'compose.yaml')]);
    await vi.waitFor(() => expect(uploadCalls()).toHaveLength(1));

    settle(() => new Response(JSON.stringify({ attachments: [STORED] }), { status: 201 }));
    await upload;

    expect(el.pendingFiles.map((f: { id: string }) => f.id)).toEqual(['att-1']);
    expect(el.uploading).toBe(false);
  });
});

describe('composer — reply target warning', () => {
  it('renders the inline warning in the reply bar without blocking send', async () => {
    const el = createComposer();
    el.replyTo = { messageId: 'm-1', senderName: 'gone-bot', content: 'please review' };
    el.replyTargetWarning =
      "@gone-bot was deleted — mention a live agent with @ or this reply won't be delivered.";
    document.body.appendChild(el);
    await el.updateComplete;

    const warning = el.shadowRoot?.querySelector('.reply-warning');
    expect(warning?.textContent).toContain(
      "@gone-bot was deleted — mention a live agent with @ or this reply won't be delivered."
    );
    expect(warning?.querySelector('sl-icon')?.getAttribute('name')).toBe('exclamation-triangle');

    // Warning is non-blocking: typing text and sending still emits chat-send.
    const sent: any[] = [];
    el.addEventListener('chat-send', (e: CustomEvent) => sent.push(e.detail));
    el.text = '@live-bot please pick this up';
    await el.updateComplete;
    const sendBtn = el.shadowRoot?.querySelector('sl-button.send-btn') as
      | (HTMLElement & { disabled?: boolean })
      | null;
    expect(sendBtn?.disabled).toBeFalsy();
    el.handleSend();
    expect(sent).toHaveLength(1);
    expect(sent[0].replyToId).toBe('m-1');
  });

  it('omits the warning element when replyTargetWarning is empty', async () => {
    const el = createComposer();
    el.replyTo = { messageId: 'm-2', senderName: 'live-bot', content: 'ready' };
    el.replyTargetWarning = '';
    document.body.appendChild(el);
    await el.updateComplete;

    expect(el.shadowRoot?.querySelector('.reply-bar')).not.toBeNull();
    expect(el.shadowRoot?.querySelector('.reply-warning')).toBeNull();
  });
});

describe('composer — large uploads (hub.large_uploads)', () => {
  afterEach(async () => {
    const { setFeatureFlag } = await import('../../../utils/feature-flags.js');
    setFeatureFlag('hub.large_uploads', false);
    publicUploads = undefined;
  });

  it('uses chunked upload path with progress and cancel when hub.large_uploads is enabled', async () => {
    const { setFeatureFlag } = await import('../../../utils/feature-flags.js');
    setFeatureFlag('hub.large_uploads', true);

    const el = createComposer();
    el.projectId = 'proj-large';
    el.conversationMode = 'thread';
    el.conversationKey = 'topic:proj-large:t1';
    document.body.appendChild(el);
    await el.updateComplete;

    // 9 MiB file (> default 8 MiB chunkBytes) triggers chunked session
    const big = new File([new Uint8Array(9 * 1024 * 1024)], 'big.bin', {
      type: 'application/octet-stream',
    });

    const paths: string[] = [];
    apiFetch.mockImplementation((url: string, init?: RequestInit) => {
      const method = (init?.method ?? 'GET').toUpperCase();
      paths.push(`${method} ${url}`);
      if (url === '/api/v1/chat/attachments/uploads' && method === 'POST') {
        return Promise.resolve(
          new Response(
            JSON.stringify({
              id: 'upl_c1',
              transport: 'hub_chunked',
              chunkBytes: 8 * 1024 * 1024,
              maxBytes: 1024 * 1024 * 1024,
              received: 0,
              expiresAt: new Date(Date.now() + 3600_000).toISOString(),
            }),
            { status: 201, headers: { 'Content-Type': 'application/json' } }
          )
        );
      }
      if (url.startsWith('/api/v1/chat/attachments/uploads/upl_c1?offset=') && method === 'PUT') {
        const off = Number(new URL(url, 'http://hub.test').searchParams.get('offset'));
        const chunk = init?.body as Blob;
        return Promise.resolve(
          new Response(
            JSON.stringify({
              received: off + chunk.size,
              expiresAt: new Date(Date.now() + 3600_000).toISOString(),
            }),
            { status: 200, headers: { 'Content-Type': 'application/json' } }
          )
        );
      }
      if (url === '/api/v1/chat/attachments/uploads/upl_c1/complete' && method === 'POST') {
        return Promise.resolve(
          new Response(
            JSON.stringify({
              id: 'att-large-1',
              name: 'big.bin',
              mime: 'application/octet-stream',
              size: big.size,
              url: '/api/v1/chat/attachments/att-large-1',
            }),
            { status: 200, headers: { 'Content-Type': 'application/json' } }
          )
        );
      }
      return Promise.resolve(new Response('{}', { status: 500 }));
    });

    await el.uploadFiles([big]);
    await el.updateComplete;

    expect(paths).toEqual([
      'POST /api/v1/chat/attachments/uploads',
      'PUT /api/v1/chat/attachments/uploads/upl_c1?offset=0',
      'PUT /api/v1/chat/attachments/uploads/upl_c1?offset=8388608',
      'POST /api/v1/chat/attachments/uploads/upl_c1/complete',
    ]);
    expect(el.pendingFiles).toEqual([
      {
        id: 'att-large-1',
        name: 'big.bin',
        mime: 'application/octet-stream',
        size: big.size,
        url: '/api/v1/chat/attachments/att-large-1',
      },
    ]);
    expect(el.uploading).toBe(false);
  });

  it('cancels an in-flight large upload via the Cancel button and sends DELETE', async () => {
    const { setFeatureFlag } = await import('../../../utils/feature-flags.js');
    setFeatureFlag('hub.large_uploads', true);

    const el = createComposer();
    el.projectId = 'proj-large';
    el.conversationMode = 'thread';
    el.conversationKey = 'topic:proj-large:t2';
    document.body.appendChild(el);
    await el.updateComplete;

    const big = new File([new Uint8Array(9 * 1024 * 1024)], 'cancel-me.bin', {
      type: 'application/octet-stream',
    });

    let deleteCalled = false;
    let putStarted!: () => void;
    const putStartedPromise = new Promise<void>((r) => {
      putStarted = r;
    });

    apiFetch.mockImplementation(async (url: string, init?: RequestInit) => {
      const method = (init?.method ?? 'GET').toUpperCase();
      if (url === '/api/v1/chat/attachments/uploads' && method === 'POST') {
        return new Response(
          JSON.stringify({
            id: 'upl_cancel',
            transport: 'hub_chunked',
            chunkBytes: 8 * 1024 * 1024,
            maxBytes: 1024 * 1024 * 1024,
            received: 0,
            expiresAt: new Date(Date.now() + 3600_000).toISOString(),
          }),
          { status: 201, headers: { 'Content-Type': 'application/json' } }
        );
      }
      if (method === 'PUT') {
        putStarted();
        return await new Promise<Response>((_resolve, reject) => {
          init?.signal?.addEventListener('abort', () =>
            reject(new DOMException('Aborted', 'AbortError'))
          );
        });
      }
      if (method === 'DELETE' && url === '/api/v1/chat/attachments/uploads/upl_cancel') {
        deleteCalled = true;
        return new Response(null, { status: 204 });
      }
      return new Response('{}', { status: 500 });
    });

    const errors: string[] = [];
    el.addEventListener('composer-error', (e: CustomEvent<{ message: string }>) =>
      errors.push(e.detail.message)
    );

    const uploadPromise = el.uploadFiles([big]);
    await putStartedPromise;
    await el.updateComplete;

    const cancelBtn = el.shadowRoot?.querySelector('.upload-cancel-btn') as HTMLElement | null;
    expect(cancelBtn).not.toBeNull();
    cancelBtn!.click();

    await uploadPromise;
    await el.updateComplete;

    expect(deleteCalled).toBe(true);
    expect(errors).toEqual([]);
    expect(el.pendingFiles).toEqual([]);
    expect(el.uploading).toBe(false);
  });

  it('surfaces composer-error when hub.attachment_artifacts is off (artifact_attachments_required)', async () => {
    const { setFeatureFlag } = await import('../../../utils/feature-flags.js');
    setFeatureFlag('hub.large_uploads', true);
    publicUploads = { maxAttachmentSize: 1024 * 1024 * 1024 };

    const el = createComposer();
    el.projectId = 'proj-large';
    el.conversationMode = 'thread';
    el.conversationKey = 'topic:proj-large:t3';
    document.body.appendChild(el);
    await el.updateComplete;

    // 110 MiB exceeds the 100 MiB legacy multipart fallback ceiling, so no legacy fallback is attempted.
    const big = new File(['x'], 'big.bin');
    Object.defineProperty(big, 'size', { value: 110 * 1024 * 1024 });
    apiFetch.mockImplementation(() =>
      Promise.resolve(
        new Response(
          JSON.stringify({
            error: {
              code: 'artifact_attachments_required',
              message:
                'Large chat attachments require hub.attachment_artifacts and configured artifact storage',
            },
          }),
          { status: 409, headers: { 'Content-Type': 'application/json' } }
        )
      )
    );

    const errors: string[] = [];
    el.addEventListener('composer-error', (e: CustomEvent<{ message: string }>) =>
      errors.push(e.detail.message)
    );

    await el.uploadFiles([big]);
    expect(errors).toEqual([
      'Large chat attachments require hub.attachment_artifacts and configured artifact storage',
    ]);
  });

  it('pre-send size check on the large path uses the effective chat max (not 100 MiB clamp) and reports oversize files immediately', async () => {
    const { setFeatureFlag } = await import('../../../utils/feature-flags.js');
    setFeatureFlag('hub.large_uploads', true);
    const oneGiB = 1024 * 1024 * 1024;
    publicUploads = { maxAttachmentSize: oneGiB };

    const el = createComposer();
    el.projectId = 'proj-large';
    el.conversationMode = 'thread';
    el.conversationKey = 'topic:proj-large:t4';
    document.body.appendChild(el);
    await el.updateComplete;

    // Over 1 GiB → rejected immediately before any network call
    const tooBig = new File(['x'], 'huge.bin');
    Object.defineProperty(tooBig, 'size', { value: oneGiB + 1 });
    await el.uploadFiles([tooBig]);
    expect(apiFetch).not.toHaveBeenCalled();
    expect(el.uploadFailures).toEqual([
      { name: 'huge.bin', error: 'exceeds the maximum size of 1 GiB' },
    ]);

    // 150 MiB (over 100 MiB legacy clamp, under 1 GiB) → NOT rejected by pre-send check; starts chunked upload
    const medium = new File(['x'], 'model-150m.bin');
    Object.defineProperty(medium, 'size', { value: 150 * 1024 * 1024 });
    let sawUploadStart = false;
    apiFetch.mockImplementation((url: string, init?: RequestInit) => {
      if (url === '/api/v1/chat/attachments/uploads' && (init?.method ?? 'GET') === 'POST') {
        sawUploadStart = true;
        return Promise.resolve(
          new Response(
            JSON.stringify({
              error: { code: 'experiment_disabled', message: 'disabled' },
            }),
            { status: 404, headers: { 'Content-Type': 'application/json' } }
          )
        );
      }
      return Promise.resolve(new Response('{}', { status: 500 }));
    });
    await el.uploadFiles([medium]);
    expect(sawUploadStart).toBe(true);
  });

  it('falls back to legacy multipart for 3 × 5 MiB when hub.attachment_artifacts is off, and rejects >10 MiB pre-send', async () => {
    const { setFeatureFlag } = await import('../../../utils/feature-flags.js');
    setFeatureFlag('hub.large_uploads', true);
    const fiveMiB = 5 * 1024 * 1024;
    const tenMiB = 10 * 1024 * 1024;
    publicUploads = { maxAttachmentSize: tenMiB };

    const el = createComposer();
    el.projectId = 'proj-legacy-fallback';
    el.conversationMode = 'thread';
    el.conversationKey = 'topic:proj-legacy-fallback:t1';
    document.body.appendChild(el);
    await el.updateComplete;

    const sized = (bytes: number, name: string): File => {
      const f = new File(['x'], name, { type: 'application/octet-stream' });
      Object.defineProperty(f, 'size', { value: bytes });
      return f;
    };

    // 3 × 5 MiB = 15 MiB > 8 MiB chunkBytes → chunked start returns 409 artifact_attachments_required → legacy POST succeeds
    apiFetch.mockImplementation((url: string, init?: RequestInit) => {
      const method = (init?.method ?? 'GET').toUpperCase();
      if (url === '/api/v1/chat/attachments/uploads' && method === 'POST') {
        return Promise.resolve(
          new Response(
            JSON.stringify({
              error: {
                code: 'artifact_attachments_required',
                message: 'Large chat attachments require hub.attachment_artifacts',
              },
            }),
            { status: 409, headers: { 'Content-Type': 'application/json' } }
          )
        );
      }
      if (url === '/api/v1/chat/attachments' && method === 'POST') {
        return Promise.resolve(
          new Response(
            JSON.stringify({
              attachments: [
                {
                  id: 'att-1',
                  name: 'a.bin',
                  mime: 'application/octet-stream',
                  size: fiveMiB,
                  url: '/u/1',
                },
                {
                  id: 'att-2',
                  name: 'b.bin',
                  mime: 'application/octet-stream',
                  size: fiveMiB,
                  url: '/u/2',
                },
                {
                  id: 'att-3',
                  name: 'c.bin',
                  mime: 'application/octet-stream',
                  size: fiveMiB,
                  url: '/u/3',
                },
              ],
              failures: [],
            }),
            { status: 201, headers: { 'Content-Type': 'application/json' } }
          )
        );
      }
      return Promise.resolve(new Response('{}', { status: 500 }));
    });

    await el.uploadFiles([
      sized(fiveMiB, 'a.bin'),
      sized(fiveMiB, 'b.bin'),
      sized(fiveMiB, 'c.bin'),
    ]);
    expect(el.uploadFailures).toEqual([]);
    expect(el.pendingFiles.map((f: { id: string }) => f.id)).toEqual(['att-1', 'att-2', 'att-3']);

    // One file over the 10 MiB legacy limit → immediate per-file error
    apiFetch.mockClear();
    await el.uploadFiles([sized(tenMiB + 1, 'over.bin')]);
    expect(apiFetch).not.toHaveBeenCalled();
    expect(el.uploadFailures).toEqual([
      { name: 'over.bin', error: 'exceeds the maximum size of 10 MiB' },
    ]);
  });

  it('gives overlapping upload batches independent abort controllers so cancelling one leaves the other running', async () => {
    const { setFeatureFlag } = await import('../../../utils/feature-flags.js');
    setFeatureFlag('hub.large_uploads', true);

    const el = createComposer();
    el.projectId = 'proj-large';
    el.conversationMode = 'thread';
    el.conversationKey = 'topic:proj-large:overlap';
    document.body.appendChild(el);
    await el.updateComplete;

    const fileA = new File([new Uint8Array(9 * 1024 * 1024)], 'batch-a.bin', {
      type: 'application/octet-stream',
    });
    const fileB = new File([new Uint8Array(9 * 1024 * 1024)], 'batch-b.bin', {
      type: 'application/octet-stream',
    });

    const deletedIds: string[] = [];
    let putAStarted!: () => void;
    const putAStartedPromise = new Promise<void>((r) => {
      putAStarted = r;
    });
    let putBStarted!: () => void;
    const putBStartedPromise = new Promise<void>((r) => {
      putBStarted = r;
    });
    let releaseB!: () => void;
    const releaseBPromise = new Promise<void>((r) => {
      releaseB = r;
    });

    apiFetch.mockImplementation(async (url: string, init?: RequestInit) => {
      const method = (init?.method ?? 'GET').toUpperCase();
      if (url === '/api/v1/chat/attachments/uploads' && method === 'POST') {
        const rawBody = typeof init?.body === 'string' ? init.body : '{}';
        const body = JSON.parse(rawBody) as { name?: string };
        const sid = body.name === 'batch-a.bin' ? 'upl_a' : 'upl_b';
        return new Response(
          JSON.stringify({
            id: sid,
            transport: 'hub_chunked',
            chunkBytes: 8 * 1024 * 1024,
            maxBytes: 1024 * 1024 * 1024,
            received: 0,
            expiresAt: new Date(Date.now() + 3600_000).toISOString(),
          }),
          { status: 201, headers: { 'Content-Type': 'application/json' } }
        );
      }
      if (url.startsWith('/api/v1/chat/attachments/uploads/upl_a?offset=') && method === 'PUT') {
        putAStarted();
        return await new Promise<Response>((_resolve, reject) => {
          init?.signal?.addEventListener('abort', () =>
            reject(new DOMException('Aborted', 'AbortError'))
          );
        });
      }
      if (url.startsWith('/api/v1/chat/attachments/uploads/upl_b?offset=') && method === 'PUT') {
        const off = Number(new URL(url, 'http://hub.test').searchParams.get('offset'));
        const chunk = init?.body as Blob;
        if (off === 0) {
          putBStarted();
          await releaseBPromise;
          if (init?.signal?.aborted) {
            throw new DOMException('Aborted', 'AbortError');
          }
        }
        return new Response(
          JSON.stringify({
            received: off + chunk.size,
            expiresAt: new Date(Date.now() + 3600_000).toISOString(),
          }),
          { status: 200, headers: { 'Content-Type': 'application/json' } }
        );
      }
      if (url === '/api/v1/chat/attachments/uploads/upl_b/complete' && method === 'POST') {
        return new Response(
          JSON.stringify({
            id: 'att-b',
            name: 'batch-b.bin',
            mime: 'application/octet-stream',
            size: fileB.size,
            url: '/api/v1/chat/attachments/att-b',
          }),
          { status: 200, headers: { 'Content-Type': 'application/json' } }
        );
      }
      if (method === 'DELETE' && url.startsWith('/api/v1/chat/attachments/uploads/')) {
        deletedIds.push(url.split('/').pop()!);
        return new Response(null, { status: 204 });
      }
      return new Response('{}', { status: 500 });
    });

    // Start two overlapping batches.
    const uploadA = el.uploadFiles([fileA]);
    const uploadB = el.uploadFiles([fileB]);
    await Promise.all([putAStartedPromise, putBStartedPromise]);
    await el.updateComplete;

    // Both batches have their own Cancel button.
    const cancelButtons = Array.from(
      el.shadowRoot?.querySelectorAll('.upload-cancel-btn') ?? []
    ) as HTMLElement[];
    expect(cancelButtons).toHaveLength(2);

    // Cancel batch A only; batch B must keep running and remain uploading.
    cancelButtons[0].click();
    await uploadA;
    await el.updateComplete;

    expect(deletedIds).toEqual(['upl_a']);
    expect(el.uploading).toBe(true);

    // Let batch B finish and verify it attaches cleanly without being aborted.
    releaseB();
    await uploadB;
    await el.updateComplete;

    expect(deletedIds).toEqual(['upl_a']);
    expect(el.uploading).toBe(false);
    expect(el.pendingFiles).toEqual([
      {
        id: 'att-b',
        name: 'batch-b.bin',
        mime: 'application/octet-stream',
        size: fileB.size,
        url: '/api/v1/chat/attachments/att-b',
      },
    ]);
  });

  it('aborts in-flight chunked batches on conversation switch and on unmount (el.remove)', async () => {
    const { setFeatureFlag } = await import('../../../utils/feature-flags.js');
    setFeatureFlag('hub.large_uploads', true);

    async function runAbortScenario(
      sessionId: string,
      trigger: (el: ReturnType<typeof createComposer>) => Promise<void> | void
    ): Promise<void> {
      const el = createComposer();
      el.projectId = 'proj-large';
      el.conversationMode = 'thread';
      el.conversationKey = `topic:proj-large:${sessionId}`;
      document.body.appendChild(el);
      await el.updateComplete;

      const big = new File([new Uint8Array(9 * 1024 * 1024)], `${sessionId}.bin`, {
        type: 'application/octet-stream',
      });

      const deletedIds: string[] = [];
      let putStarted!: () => void;
      const putStartedPromise = new Promise<void>((r) => {
        putStarted = r;
      });

      apiFetch.mockImplementation(async (url: string, init?: RequestInit) => {
        const method = (init?.method ?? 'GET').toUpperCase();
        if (url === '/api/v1/chat/attachments/uploads' && method === 'POST') {
          return new Response(
            JSON.stringify({
              id: sessionId,
              transport: 'hub_chunked',
              chunkBytes: 8 * 1024 * 1024,
              maxBytes: 1024 * 1024 * 1024,
              received: 0,
              expiresAt: new Date(Date.now() + 3600_000).toISOString(),
            }),
            { status: 201, headers: { 'Content-Type': 'application/json' } }
          );
        }
        if (method === 'PUT') {
          putStarted();
          return await new Promise<Response>((_resolve, reject) => {
            init?.signal?.addEventListener('abort', () =>
              reject(new DOMException('Aborted', 'AbortError'))
            );
          });
        }
        if (method === 'DELETE' && url === `/api/v1/chat/attachments/uploads/${sessionId}`) {
          deletedIds.push(sessionId);
          return new Response(null, { status: 204 });
        }
        return new Response('{}', { status: 500 });
      });

      const uploadPromise = el.uploadFiles([big]);
      await putStartedPromise;
      await el.updateComplete;
      expect((el as unknown as { _uploadBatches: unknown[] })._uploadBatches).toHaveLength(1);

      await trigger(el);
      await uploadPromise;
      await el.updateComplete;

      expect(deletedIds).toEqual([sessionId]);
      expect((el as unknown as { _uploadBatches: unknown[] })._uploadBatches).toEqual([]);
      expect(el.uploading).toBe(false);
    }

    // 1. Conversation switch aborts in-flight chunked batch.
    await runAbortScenario('upl_switch', async (el) => {
      el.conversationKey = 'dm:other';
      await el.updateComplete;
    });

    // 2. Unmounting (el.remove()) aborts in-flight chunked batch.
    await runAbortScenario('upl_unmount', (el) => {
      el.remove();
    });
  });

  it('appends per-file failures across overlapping batches instead of clobbering them', async () => {
    const { setFeatureFlag } = await import('../../../utils/feature-flags.js');
    setFeatureFlag('hub.large_uploads', true);

    const el = createComposer();
    el.projectId = 'proj-large';
    el.conversationMode = 'thread';
    el.conversationKey = 'topic:proj-large:overlap-failures';
    document.body.appendChild(el);
    await el.updateComplete;

    const fileA = new File([new Uint8Array(9 * 1024 * 1024)], 'bad-a.bin', {
      type: 'application/octet-stream',
    });
    const fileB = new File([new Uint8Array(9 * 1024 * 1024)], 'good-b.bin', {
      type: 'application/octet-stream',
    });
    const fileC = new File([new Uint8Array(9 * 1024 * 1024)], 'bad-c.bin', {
      type: 'application/octet-stream',
    });

    let releaseB!: () => void;
    const releaseBPromise = new Promise<void>((r) => {
      releaseB = r;
    });
    let releaseC!: () => void;
    const releaseCPromise = new Promise<void>((r) => {
      releaseC = r;
    });
    let bStarted!: () => void;
    const bStartedPromise = new Promise<void>((r) => {
      bStarted = r;
    });
    let cStarted!: () => void;
    const cStartedPromise = new Promise<void>((r) => {
      cStarted = r;
    });

    apiFetch.mockImplementation(async (url: string, init?: RequestInit) => {
      const method = (init?.method ?? 'GET').toUpperCase();
      if (url === '/api/v1/chat/attachments/uploads' && method === 'POST') {
        const rawBody = typeof init?.body === 'string' ? init.body : '{}';
        const body = JSON.parse(rawBody) as { name?: string };
        if (body.name === 'bad-a.bin') {
          return new Response(
            JSON.stringify({
              error: { code: 'disallowed_media_type', message: 'bad-a disallowed' },
            }),
            { status: 415, headers: { 'Content-Type': 'application/json' } }
          );
        }
        if (body.name === 'bad-c.bin') {
          cStarted();
          await releaseCPromise;
          return new Response(
            JSON.stringify({
              error: { code: 'disallowed_media_type', message: 'bad-c disallowed' },
            }),
            { status: 415, headers: { 'Content-Type': 'application/json' } }
          );
        }
        return new Response(
          JSON.stringify({
            id: 'upl_good_b',
            transport: 'hub_chunked',
            chunkBytes: 8 * 1024 * 1024,
            maxBytes: 1024 * 1024 * 1024,
            received: 0,
            expiresAt: new Date(Date.now() + 3600_000).toISOString(),
          }),
          { status: 201, headers: { 'Content-Type': 'application/json' } }
        );
      }
      if (
        url.startsWith('/api/v1/chat/attachments/uploads/upl_good_b?offset=') &&
        method === 'PUT'
      ) {
        const off = Number(new URL(url, 'http://hub.test').searchParams.get('offset'));
        const chunk = init?.body as Blob;
        if (off === 0) {
          bStarted();
          await releaseBPromise;
        }
        return new Response(
          JSON.stringify({
            received: off + chunk.size,
            expiresAt: new Date(Date.now() + 3600_000).toISOString(),
          }),
          { status: 200, headers: { 'Content-Type': 'application/json' } }
        );
      }
      if (url === '/api/v1/chat/attachments/uploads/upl_good_b/complete' && method === 'POST') {
        return new Response(
          JSON.stringify({
            id: 'att-good-b',
            name: 'good-b.bin',
            mime: 'application/octet-stream',
            size: fileB.size,
            url: '/api/v1/chat/attachments/att-good-b',
          }),
          { status: 200, headers: { 'Content-Type': 'application/json' } }
        );
      }
      return new Response('{}', { status: 500 });
    });

    // Start overlapping batches B (succeeds), A (fails first), and C (fails last).
    const uploadB = el.uploadFiles([fileB]);
    await bStartedPromise;
    const uploadC = el.uploadFiles([fileC]);
    await cStartedPromise;
    const uploadA = el.uploadFiles([fileA]);

    // A settles with a failure while B and C are still in flight.
    await uploadA;
    expect(el.uploadFailures).toEqual([{ name: 'bad-a.bin', error: 'bad-a disallowed' }]);

    // B succeeds: must preserve A's failure rather than clearing it.
    releaseB();
    await uploadB;
    expect(el.pendingFiles.map((f: { id: string }) => f.id)).toEqual(['att-good-b']);
    expect(el.uploadFailures).toEqual([{ name: 'bad-a.bin', error: 'bad-a disallowed' }]);

    // C fails: must append to A's failure rather than replacing it.
    releaseC();
    await uploadC;
    expect(el.uploadFailures).toEqual([
      { name: 'bad-a.bin', error: 'bad-a disallowed' },
      { name: 'bad-c.bin', error: 'bad-c disallowed' },
    ]);
  });
});

describe('composer — attachment filename deduplication (#10709)', () => {
  /** Extract uploaded File names from FormData passed to apiFetch. */
  function uploadedFileNamesFromCall(callIndex: number): string[] {
    const call = apiFetch.mock.calls[callIndex] as unknown as [string, RequestInit];
    const fd = call[1].body as FormData;
    return fd.getAll('files').map((entry) => (entry as File).name);
  }

  function mockEchoUpload(): void {
    let seq = 0;
    apiFetch.mockImplementation((_url: string, init?: RequestInit) => {
      const fd = init?.body as FormData;
      const files = fd.getAll('files') as File[];
      const attachments = files.map((file) => {
        seq += 1;
        return {
          id: `att-${seq}`,
          name: file.name,
          mime: file.type || 'application/octet-stream',
          size: file.size,
          url: `/api/v1/chat/attachments/att-${seq}`,
        };
      });
      return Promise.resolve(
        new Response(JSON.stringify({ attachments, failures: [] }), { status: 201 })
      );
    });
  }

  function makeImagePasteEvent(file: File): ClipboardEvent {
    return {
      preventDefault: vi.fn(),
      clipboardData: {
        items: [{ type: file.type, getAsFile: () => file }],
        getData: () => '',
      },
    } as unknown as ClipboardEvent;
  }

  it('renames repeated pasted image.png files to unique names before upload', async () => {
    mockEchoUpload();
    const el = createComposer();

    for (let i = 0; i < 3; i++) {
      const file = new File([`png-${i}`], 'image.png', { type: 'image/png' });
      el.handlePaste(makeImagePasteEvent(file));
      await vi.waitFor(() => {
        expect(el.pendingFiles).toHaveLength(i + 1);
      });
    }

    expect(uploadedFileNamesFromCall(0)).toEqual(['image.png']);
    expect(uploadedFileNamesFromCall(1)).toEqual(['image (2).png']);
    expect(uploadedFileNamesFromCall(2)).toEqual(['image (3).png']);
    expect(el.pendingFiles.map((f: { name: string }) => f.name)).toEqual([
      'image.png',
      'image (2).png',
      'image (3).png',
    ]);
  });

  it('deduplicates colliding and case-insensitive names in a dropped batch', async () => {
    mockEchoUpload();
    const el = createComposer();

    const dropEvent = {
      preventDefault: vi.fn(),
      dataTransfer: {
        files: [
          new File(['1'], 'image.png', { type: 'image/png' }),
          new File(['2'], 'image.png', { type: 'image/png' }),
          new File(['3'], 'IMAGE.PNG', { type: 'image/png' }),
        ],
      },
    } as unknown as DragEvent;

    el.handleDrop(dropEvent);
    await vi.waitFor(() => {
      expect(el.pendingFiles).toHaveLength(3);
    });

    expect(uploadedFileNamesFromCall(0)).toEqual(['image.png', 'image (2).png', 'IMAGE (3).PNG']);
  });

  it('deduplicates names that collide after hub delivered-name mapping', async () => {
    mockEchoUpload();
    const el = createComposer();
    el.pendingFiles = [
      {
        id: 'att-existing',
        name: 'my file.png',
        mime: 'image/png',
        size: 10,
        url: '/api/v1/chat/attachments/att-existing',
      },
    ];

    await el.uploadFiles([new File(['2'], 'my_file.png', { type: 'image/png' })]);

    expect(uploadedFileNamesFromCall(0)).toEqual(['my_file (2).png']);
  });

  it('deduplicates concurrent rapid pastes while the first upload is still in flight', async () => {
    let releaseFirst!: () => void;
    const firstGate = new Promise<void>((resolve) => {
      releaseFirst = resolve;
    });
    let callNum = 0;

    apiFetch.mockImplementation(async (_url: string, init?: RequestInit) => {
      callNum += 1;
      const myCall = callNum;
      const fd = init?.body as FormData;
      const files = fd.getAll('files') as File[];
      if (myCall === 1) {
        await firstGate;
      }
      return new Response(
        JSON.stringify({
          attachments: files.map((file, idx) => ({
            id: `att-${myCall}-${idx}`,
            name: file.name,
            mime: file.type,
            size: file.size,
            url: `/api/v1/chat/attachments/att-${myCall}-${idx}`,
          })),
          failures: [],
        }),
        { status: 201 }
      );
    });

    const el = createComposer();
    const first = el.uploadFiles([new File(['a'], 'image.png', { type: 'image/png' })]);
    await vi.waitFor(() => expect(apiFetch).toHaveBeenCalledTimes(1));

    const second = el.uploadFiles([new File(['b'], 'image.png', { type: 'image/png' })]);

    await second;
    releaseFirst();
    await first;

    expect(apiFetch).toHaveBeenCalledTimes(2);
    const uploadedNames = [uploadedFileNamesFromCall(0)[0], uploadedFileNamesFromCall(1)[0]].sort();
    expect(uploadedNames).toEqual(['image (2).png', 'image.png']);
  });

  it('keeps non-colliding file names unchanged', async () => {
    mockEchoUpload();
    const el = createComposer();

    await el.uploadFiles([
      new File(['a'], 'report.pdf', { type: 'application/pdf' }),
      new File(['b'], 'diagram.png', { type: 'image/png' }),
    ]);

    expect(uploadedFileNamesFromCall(0)).toEqual(['report.pdf', 'diagram.png']);
  });
});

describe('composer - textarea max-height and vertical scrolling (#650)', () => {
  it('caps desktop composer textarea height and enables vertical scrolling', () => {
    const rules = elementStyleRules('scion-chat-composer');
    const desktopTextarea = rules.get('sl-textarea::part(textarea)');
    expect(desktopTextarea).toBeDefined();
    expect(cssDeclaration(desktopTextarea, 'max-height')).toBeTruthy();
    expect(cssDeclaration(desktopTextarea, 'overflow-y')).toBe('auto');

    const desktopAdjuster = rules.get('sl-textarea::part(textarea-adjuster)');
    expect(cssDeclaration(desktopAdjuster, 'max-height')).toBeTruthy();
  });

  it('preserves mobile/coarse-pointer composer cap and adjuster cap', () => {
    const rules = elementStyleRules('scion-chat-composer');
    const mobile = '@media (max-width: 768px), (pointer: coarse)';
    const mobileTextarea = rules.get(`${mobile} sl-textarea::part(textarea)`);
    expect(cssDeclaration(mobileTextarea, 'max-height')).toContain('--composer-field-cap');
    expect(cssDeclaration(mobileTextarea, 'overflow-y')).toBe('auto');

    const mobileLh = rules.get(`${mobile} @supports (height: 1lh) sl-textarea::part(textarea)`);
    expect(cssDeclaration(mobileLh, 'max-height')).toContain('1lh');

    const mobileAdjuster = rules.get(`${mobile} sl-textarea::part(textarea-adjuster)`);
    expect(cssDeclaration(mobileAdjuster, 'max-height')).toContain('--composer-field-cap');
  });

  it('renders an inner textarea and adjuster part when holding long multi-line text', async () => {
    const el = createComposer();
    el.editMessage = {
      messageId: 'msg-long',
      content: Array.from({ length: 80 }, (_, i) => `log line ${i + 1}: detail`).join('\n'),
    };
    document.body.appendChild(el);
    await el.updateComplete;

    const slTextarea = el.shadowRoot?.querySelector('sl-textarea') as
      | (HTMLElement & { updateComplete?: Promise<unknown> })
      | null;
    expect(slTextarea).not.toBeNull();
    await slTextarea?.updateComplete;

    const innerTextarea = slTextarea?.shadowRoot?.querySelector('textarea[part="textarea"]');
    const adjuster = slTextarea?.shadowRoot?.querySelector('[part="textarea-adjuster"]');
    expect(innerTextarea).not.toBeNull();
    expect(adjuster).not.toBeNull();
  });
});
