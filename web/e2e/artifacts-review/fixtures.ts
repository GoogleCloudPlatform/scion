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
 * Fixtures of the review editor suite: a project, artifacts published
 * through the hub API as the dev-auth admin, and the experiments the suite
 * needs (for the zip download, hub.artifact_archive), switched on for the
 * suite's throwaway hub only and reset afterwards.
 */

import { createHash } from 'node:crypto';
import { inflateRawSync } from 'node:zlib';

import { expect } from '@playwright/test';
import type { Locator, Page } from '@playwright/test';

import { signInWithDevLink } from '../harness/auth.js';
import { readHubState } from '../harness/hub.js';
import type { HubState } from '../harness/hub.js';
import { solidPng } from '../artifacts-access/render-fixtures.js';
import { stateFile } from './state.js';

export const EXPERIMENTS = ['hub.artifact_archive'] as const;

export function hub(): HubState {
  const state = readHubState(stateFile());
  if (!state) throw new Error('no hub state; did global-setup run?');
  return state;
}

export interface ApiResult {
  status: number;
  body: unknown;
}

/** A request as the hub admin (the dev token). */
export async function admin(
  method: string,
  urlPath: string,
  data?: unknown,
  raw?: { body: Buffer; headers: Record<string, string> }
): Promise<ApiResult> {
  const h = hub();
  const headers: Record<string, string> = { Authorization: `Bearer ${h.devToken}` };
  let body: string | Buffer | undefined;
  if (raw) {
    Object.assign(headers, raw.headers);
    body = raw.body;
  } else if (data !== undefined) {
    headers['Content-Type'] = 'application/json';
    body = JSON.stringify(data);
  }
  const res = await fetch(new URL(urlPath, h.baseURL), {
    method,
    headers,
    ...(body !== undefined ? { body } : {}),
  });
  const text = await res.text();
  let parsed: unknown = text;
  try {
    parsed = JSON.parse(text);
  } catch {
    // not JSON
  }
  return { status: res.status, body: parsed };
}

async function ok(r: Promise<ApiResult>, what: string): Promise<ApiResult> {
  const res = await r;
  if (res.status < 200 || res.status >= 300) {
    throw new Error(`${what} answered ${res.status}: ${JSON.stringify(res.body).slice(0, 300)}`);
  }
  return res;
}

/** Switches the suite's experiments on (value true) or resets them (null). */
export async function setExperiments(value: boolean | null): Promise<void> {
  const read = await ok(admin('GET', '/api/v1/admin/experiments'), 'GET experiments');
  const revision = (read.body as { revision: number }).revision;
  const overrides = Object.fromEntries(EXPERIMENTS.map((n) => [n, value]));
  await ok(
    admin('PUT', '/api/v1/admin/experiments', { overrides, expected_revision: revision }),
    'PUT experiments'
  );
}

export async function createProject(name: string): Promise<string> {
  const res = await ok(admin('POST', '/api/v1/projects', { name }), 'create project');
  const body = res.body as { id?: string; project?: { id?: string } };
  const id = body.project?.id ?? body.id;
  if (!id) throw new Error(`create project: no id in ${JSON.stringify(body).slice(0, 200)}`);
  return id;
}

export interface Published {
  id: string;
  seq: number;
}

/**
 * Publishes files as a new artifact in project (no artifactId) or a new
 * version of artifactId, through the hub's create, upload and finalize.
 */
export async function publish(opts: {
  project?: string;
  artifactId?: string;
  title?: string;
  note?: string;
  entry: string;
  files: Record<string, Buffer>;
  force?: boolean;
}): Promise<Published> {
  const manifest = Object.entries(opts.files).map(([path, data]) => ({
    path,
    size: data.length,
    sha256: createHash('sha256').update(data).digest('hex'),
  }));
  const req: Record<string, unknown> = { entry: opts.entry, files: manifest };
  if (opts.title) req.title = opts.title;
  if (opts.note) req.note = opts.note;
  if (opts.force) req.force = true;
  if (!opts.artifactId && opts.project) req.scope = opts.project;
  const created = await ok(
    admin(
      'POST',
      opts.artifactId
        ? `/api/v1/artifacts/${encodeURIComponent(opts.artifactId)}/versions`
        : '/api/v1/artifacts',
      req
    ),
    'create version'
  );
  const c = created.body as {
    artifact: { id: string };
    version: { seq: number };
    upload: { required?: string[] };
  };
  for (const path of c.upload.required ?? []) {
    const data = opts.files[path];
    const m = manifest.find((x) => x.path === path)!;
    await ok(
      admin(
        'PUT',
        `/api/v1/artifacts/${encodeURIComponent(c.artifact.id)}/versions/${c.version.seq}/files/${path
          .split('/')
          .map(encodeURIComponent)
          .join('/')}`,
        undefined,
        {
          body: data,
          headers: { 'Content-Type': 'application/octet-stream', 'X-Content-SHA256': m.sha256 },
        }
      ),
      `upload ${path}`
    );
  }
  await ok(
    admin(
      'POST',
      `/api/v1/artifacts/${encodeURIComponent(c.artifact.id)}/versions/${c.version.seq}/finalize`
    ),
    'finalize'
  );
  return { id: c.artifact.id, seq: c.version.seq };
}

/** The entry text of an artifact's current version, as the hub serves it. */
export async function currentText(artifactId: string, entry: string): Promise<string> {
  const res = await ok(
    admin('GET', `/api/v1/artifacts/${encodeURIComponent(artifactId)}/files/${entry}`),
    'read entry'
  );
  return typeof res.body === 'string' ? res.body : JSON.stringify(res.body);
}

/** The kind and seq of an artifact's current version. */
export async function currentVersion(artifactId: string): Promise<{ seq: number; kind: string }> {
  const res = await ok(admin('GET', `/api/v1/artifacts/${encodeURIComponent(artifactId)}`), 'get');
  const v = (res.body as { version: { seq: number; kind: string } }).version;
  return { seq: v.seq, kind: v.kind };
}

/** A small PNG built from bytes in code (nothing binary is committed). */
export const DOT_PNG = solidPng(3, 2, [200, 40, 40]);

/** The artifact page of an artifact. */
export function artifactPage(project: string, id: string): string {
  return `/projects/${encodeURIComponent(project)}/artifacts/${encodeURIComponent(id)}`;
}

/**
 * Signs the browser in as the dev admin from a dev sign-in link, which then
 * opens the artifact page (a dev-auth hub signs no browser in without one).
 */
export async function openArtifact(page: Page, project: string, id: string): Promise<void> {
  const h = hub();
  await signInWithDevLink(page, h.baseURL, h.devToken, artifactPage(project, id));
  await expect(page.locator('scion-page-artifact-detail')).toBeAttached({ timeout: 30_000 });
  await expect(page.locator('scion-page-artifact-detail scion-detail-header').first()).toBeVisible({
    timeout: 30_000,
  });
}

/** Starts Review on the artifact page and waits for the graphical editor. */
export async function startGraphicalReview(page: Page): Promise<void> {
  await page
    .locator('scion-page-artifact-detail .header-actions sl-button', { hasText: 'Review' })
    .click();
  await expect(page.locator('scion-review-editor .ProseMirror')).toBeVisible({ timeout: 30_000 });
}

/** The editor's current text (what Save review would publish). */
export async function editorText(page: Page): Promise<string> {
  return page
    .locator('scion-review-editor')
    .evaluate((el) => (el as HTMLElement & { flush(): string | null }).flush() ?? '');
}

/**
 * Scrolls an element inside a sandboxed HTML review iframe into view and waits
 * for two animation frames on the parent page so Chromium commits the parent
 * scroll container's compositor frame and updates the OOPIF hit-test rect
 * before dispatching pointer input.
 */
export async function scrollFrameTargetIntoView(page: Page, target: Locator): Promise<void> {
  await target.scrollIntoViewIfNeeded();
  await page.evaluate(
    () =>
      new Promise<void>((resolve) =>
        requestAnimationFrame(() => requestAnimationFrame(() => resolve()))
      )
  );
}

/**
 * Records uncaught page errors and review-editor console errors into errors.
 * Matches journey.pw.ts and mobile.pw.ts so report-only CSP reports (#6367)
 * and expected HTTP conflict console logs are not treated as editor errors.
 */
export function collectPageErrors(page: Page, errors: string[]): void {
  page.on('pageerror', (e) => errors.push(`pageerror: ${e.message}`));
  page.on('console', (m) => {
    if (m.type() !== 'error') return;
    if (m.text().includes('review editor') || m.location().url.includes('review-editor')) {
      errors.push(`console: ${m.text()}`);
    }
  });
}

/**
 * The entries of a zip, by name, read from its central directory: enough
 * for the archives the hub writes (stored or deflated, no zip64).
 */
export function readZip(zip: Buffer): Map<string, Buffer> {
  let eocd = -1;
  for (let i = zip.length - 22; i >= 0; i--) {
    if (zip.readUInt32LE(i) === 0x06054b50) {
      eocd = i;
      break;
    }
  }
  if (eocd < 0) throw new Error('not a zip: no end of central directory');
  const count = zip.readUInt16LE(eocd + 10);
  let p = zip.readUInt32LE(eocd + 16);
  const out = new Map<string, Buffer>();
  for (let n = 0; n < count; n++) {
    if (zip.readUInt32LE(p) !== 0x02014b50) throw new Error('bad central directory entry');
    const method = zip.readUInt16LE(p + 10);
    const compressed = zip.readUInt32LE(p + 20);
    const size = zip.readUInt32LE(p + 24);
    const nameLen = zip.readUInt16LE(p + 28);
    const extraLen = zip.readUInt16LE(p + 30);
    const commentLen = zip.readUInt16LE(p + 32);
    const local = zip.readUInt32LE(p + 42);
    const name = zip.subarray(p + 46, p + 46 + nameLen).toString('utf8');
    const start = local + 30 + zip.readUInt16LE(local + 26) + zip.readUInt16LE(local + 28);
    const raw = zip.subarray(start, start + compressed);
    let data: Buffer;
    if (method === 0) data = Buffer.from(raw);
    else if (method === 8) data = inflateRawSync(raw);
    else throw new Error(`entry ${name}: method ${method}`);
    if (data.length !== size) throw new Error(`entry ${name}: ${data.length} bytes, want ${size}`);
    out.set(name, data);
    p += 46 + nameLen + extraLen + commentLen;
  }
  return out;
}
