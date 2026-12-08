// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

/**
 * Page script policy smoke (ptone/scion#5912): the shell's theme script
 * still runs, before the page is painted, under a page policy that allows
 * only the app's own scripts; the page runs with no enforced policy
 * violation; and the browser policy report endpoint accepts a report.
 */

import { execFileSync } from 'node:child_process';
import { createHash } from 'node:crypto';
import * as fs from 'node:fs';
import * as http from 'node:http';
import * as https from 'node:https';
import * as os from 'node:os';
import * as path from 'node:path';

import { expect, test, type Page } from '@playwright/test';

import { createAdminSession } from '../harness/auth.js';
import { readHubState, type HubState } from '../harness/hub.js';
import { stateFile } from './state.js';

function hubState(): HubState {
  const state = readHubState(stateFile());
  if (!state) throw new Error('no hub state; did global-setup run?');
  return state;
}

/** What the init script records about the page. */
interface PolicyProbe {
  /** Whether data-theme was set while the document had no body yet. */
  themeSetBeforeBody: boolean | null;
  /** Enforced policy violations seen by the page. */
  enforced: string[];
  /** All require-trusted-types-for violations (enforced or report-only). */
  trustedTypes: string[];
}

/** Observed Reporting API csp-violation report captured in the browser. */
interface ObservedCSPReport {
  type: string;
  url: string;
  body: {
    effectiveDirective?: string | undefined;
    blockedURL?: string | undefined;
    disposition?: string | undefined;
    documentURL?: string | undefined;
    sourceFile?: string | undefined;
    sample?: string | undefined;
  };
}

/** Structured csp_violation log record written by the hub's pkg/cspreport handler. */
interface LoggedCSPViolation {
  msg?: string;
  directive?: string;
  sink?: string;
  blocked_uri?: string;
  source_file?: string;
  line?: number;
  document_path?: string;
  sample?: string;
  [key: string]: unknown;
}

declare global {
  interface Window {
    __policyProbe?: PolicyProbe;
    __observedCSPReports?: ObservedCSPReport[];
  }
}

/**
 * Records, from before any page script runs, when the theme attribute is
 * set and every enforced policy violation. Report-only violations are
 * expected and ignored here.
 */
async function installProbe(page: Page): Promise<void> {
  await page.addInitScript(() => {
    const probe: PolicyProbe = { themeSetBeforeBody: null, enforced: [], trustedTypes: [] };
    window.__policyProbe = probe;
    document.addEventListener('securitypolicyviolation', (e) => {
      const entry = `${e.disposition}:${e.effectiveDirective} ${e.blockedURI} ${e.sourceFile}:${e.lineNumber}`;
      if (e.disposition === 'enforce') {
        probe.enforced.push(
          `${e.effectiveDirective} ${e.blockedURI} ${e.sourceFile}:${e.lineNumber}`
        );
      }
      if (e.effectiveDirective === 'require-trusted-types-for') {
        probe.trustedTypes.push(entry);
      }
    });
    // Observed on the document, since the html element may not exist yet.
    new MutationObserver((_records, observer) => {
      if (document.documentElement?.hasAttribute('data-theme')) {
        probe.themeSetBeforeBody = document.body === null;
        observer.disconnect();
      }
    }).observe(document, { subtree: true, attributes: true, attributeFilter: ['data-theme'] });
  });
}

/** Collects console messages that report a blocked (enforced) resource. */
function collectBlocked(page: Page): string[] {
  const blocked: string[] = [];
  page.on('console', (msg) => {
    const text = msg.text();
    if (/Content Security Policy|Refused to/i.test(text) && !/\[Report Only\]/i.test(text)) {
      blocked.push(text);
    }
  });
  return blocked;
}

for (const scheme of ['dark', 'light'] as const) {
  test(`theme script runs before paint (${scheme}) with no enforced policy violation`, async ({
    browser,
  }) => {
    const state = hubState();
    const context = await browser.newContext({ baseURL: state.baseURL, colorScheme: scheme });
    const page = await context.newPage();
    await installProbe(page);
    const blocked = collectBlocked(page);

    const response = await page.goto('/login', { waitUntil: 'domcontentloaded' });
    expect(response?.status()).toBe(200);
    const headers = response?.headers() ?? {};
    const policy = headers['content-security-policy'] ?? '';
    const scriptSrc = policy.split(';').find((d) => d.trim().startsWith('script-src')) ?? '';
    expect(scriptSrc).toMatch(/'nonce-[A-Za-z0-9_-]+'/);
    expect(scriptSrc).not.toContain("'unsafe-inline'");
    expect(headers['content-security-policy-report-only']).toBe(
      "require-trusted-types-for 'script'; report-to csp"
    );

    // The theme script ran: without it the attribute is never set.
    await expect(page.locator('html')).toHaveAttribute('data-theme', scheme);
    if (scheme === 'dark') {
      await expect(page.locator('html')).toHaveClass(/sl-theme-dark/);
    }
    // The app itself started (its bundled scripts are allowed).
    await expect(page.locator('scion-login-page')).toBeAttached();
    await page.waitForFunction(() => customElements.get('scion-login-page') !== undefined);

    const probe = await page.evaluate(() => window.__policyProbe);
    expect(probe?.themeSetBeforeBody).toBe(true);
    expect(probe?.enforced).toEqual([]);
    expect(blocked).toEqual([]);

    // Positive control: an inline script without the nonce is blocked, and
    // the probe sees it, so the empty lists above are not vacuous.
    await page.evaluate(() => {
      const el = document.createElement('script');
      el.textContent = 'window.__inlineRan = true;';
      document.head.append(el);
    });
    await expect
      .poll(() => page.evaluate(() => window.__policyProbe?.enforced.length ?? 0))
      .toBe(1);
    const ran = await page.evaluate(
      () => (window as unknown as { __inlineRan?: boolean }).__inlineRan === true
    );
    expect(ran).toBe(false);
    await context.close();
  });
}

test('endpoint smoke: POST /api/v1/csp-reports accepts a hand-written report', async ({
  browser,
}) => {
  const state = hubState();
  const context = await browser.newContext({ baseURL: state.baseURL });
  const page = await context.newPage();
  await page.goto('/login', { waitUntil: 'domcontentloaded' });
  const status = await page.evaluate(async () => {
    const res = await fetch('/api/v1/csp-reports', {
      method: 'POST',
      headers: { 'Content-Type': 'application/reports+json' },
      credentials: 'omit',
      body: JSON.stringify([
        {
          type: 'csp-violation',
          body: {
            effectiveDirective: 'require-trusted-types-for',
            blockedURL: 'trusted-types-sink',
          },
        },
      ]),
    });
    return res.status;
  });
  expect(status).toBe(204);
  await context.close();
});

test('chat and terminal pages render with Trusted Types enforced and zero violations', async ({
  browser,
}) => {
  const state = hubState();
  const session = await createAdminSession(state.baseURL);
  const context = await browser.newContext({
    baseURL: state.baseURL,
    storageState: session.storageStatePath,
  });
  const page = await context.newPage();
  await installProbe(page);
  const blocked = collectBlocked(page);

  // Enforce require-trusted-types-for 'script' on HTML document responses while
  // keeping the hub's real CSP and report-only headers intact.
  await page.route('**/*', async (route) => {
    if (route.request().resourceType() !== 'document') {
      await route.continue();
      return;
    }
    const response = await route.fetch();
    const headers = { ...response.headers() };
    const existing = headers['content-security-policy'] ?? '';
    headers['content-security-policy'] = existing
      ? `${existing}; require-trusted-types-for 'script'`
      : "require-trusted-types-for 'script'";
    await route.fulfill({ response, headers });
  });

  /** Finds all `<sl-icon>` elements across open shadow roots that have rendered an `<svg>`. */
  const countLoadedIcons = (): Promise<number> =>
    page.evaluate(() => {
      let loaded = 0;
      const walk = (root: Document | ShadowRoot): void => {
        for (const el of root.querySelectorAll('*')) {
          if (el.tagName === 'SL-ICON' && el.shadowRoot?.querySelector('svg[part~="svg"]')) {
            loaded++;
          }
          if (el.shadowRoot) walk(el.shadowRoot);
        }
      };
      walk(document);
      return loaded;
    });

  // 1. Chat page: loads Shoelace icons + app shell with Trusted Types enforced.
  const chatResp = await page.goto('/chat', { waitUntil: 'domcontentloaded' });
  expect(chatResp?.status()).toBe(200);
  await expect.poll(countLoadedIcons, { timeout: 15_000 }).toBeGreaterThan(0);

  let probe = await page.evaluate(() => window.__policyProbe);
  expect(probe?.enforced).toEqual([]);
  expect(probe?.trustedTypes).toEqual([]);
  expect(blocked).toEqual([]);

  // 2. Terminal workspace page: loads terminal-workspace chunk, bulk action icon
  //    buttons, and Shoelace icons with Trusted Types enforced.
  const termResp = await page.goto('/terminals', { waitUntil: 'domcontentloaded' });
  expect(termResp?.status()).toBe(200);
  await expect(page.locator('.terminal-bulk-reconnect sl-icon')).toBeAttached({ timeout: 15_000 });
  await expect
    .poll(
      () =>
        page.evaluate(() => {
          const icon = document.querySelector('.terminal-bulk-reconnect sl-icon');
          return Boolean(icon?.shadowRoot?.querySelector('svg[part~="svg"]'));
        }),
      { timeout: 15_000 }
    )
    .toBe(true);

  probe = await page.evaluate(() => window.__policyProbe);
  expect(probe?.enforced).toEqual([]);
  expect(probe?.trustedTypes).toEqual([]);
  expect(blocked).toEqual([]);

  // 3. Positive control: plain-string innerHTML is rejected with TypeError and
  //    recorded by the probe, proving Trusted Types is enforced with no default policy.
  const threwTypeError = await page.evaluate(() => {
    try {
      document.createElement('div').innerHTML = '<span>blocked</span>';
      return false;
    } catch (err) {
      return err instanceof TypeError;
    }
  });
  expect(threwTypeError).toBe(true);
  await expect
    .poll(() => page.evaluate(() => window.__policyProbe?.trustedTypes.length ?? 0))
    .toBeGreaterThan(0);

  await context.close();
});

interface LoopbackTLSProxy {
  baseURL: string;
  close(): Promise<void>;
}

/**
 * Starts a loopback HTTPS reverse proxy in front of the throwaway HTTP hub.
 * Chromium's Reporting API (`Reporting-Endpoints`) only activates on HTTPS
 * origins; forwarding transparently over loopback TLS lets the real browser
 * deliver its own `application/reports+json` reports to the real hub with all
 * response headers untouched.
 */
async function startLoopbackTLSProxy(targetBaseURL: string): Promise<LoopbackTLSProxy> {
  const target = new URL(targetBaseURL);
  const certDir = fs.mkdtempSync(path.join(os.tmpdir(), 'scion-e2e-pp-tls-'));
  fs.chmodSync(certDir, 0o700);
  const keyPath = path.join(certDir, 'key.pem');
  const certPath = path.join(certDir, 'cert.pem');
  execFileSync(
    'openssl',
    [
      'req',
      '-x509',
      '-newkey',
      'rsa:2048',
      '-keyout',
      keyPath,
      '-out',
      certPath,
      '-days',
      '1',
      '-nodes',
      '-subj',
      '/CN=127.0.0.1',
      '-addext',
      'subjectAltName=IP:127.0.0.1,DNS:localhost',
    ],
    { stdio: 'ignore' }
  );

  const server = https.createServer(
    { key: fs.readFileSync(keyPath), cert: fs.readFileSync(certPath) },
    (req, res) => {
      const headers: http.OutgoingHttpHeaders = { ...req.headers, host: target.host };
      const upstream = http.request(
        {
          hostname: target.hostname,
          port: target.port,
          method: req.method,
          path: req.url,
          headers,
        },
        (upRes) => {
          res.writeHead(upRes.statusCode ?? 502, upRes.headers);
          upRes.pipe(res);
        }
      );
      upstream.on('error', (err) => {
        if (!res.headersSent) {
          res.writeHead(502, { 'Content-Type': 'text/plain' });
        }
        res.end(`proxy upstream error: ${err.message}`);
      });
      req.pipe(upstream);
    }
  );

  await new Promise<void>((resolve, reject) => {
    server.once('error', reject);
    server.listen(0, '127.0.0.1', () => resolve());
  });
  const addr = server.address();
  if (!addr || typeof addr !== 'object') {
    server.close();
    fs.rmSync(certDir, { recursive: true, force: true });
    throw new Error('failed to determine loopback TLS proxy port');
  }

  return {
    baseURL: `https://127.0.0.1:${addr.port}`,
    close: async (): Promise<void> => {
      server.closeAllConnections();
      await new Promise<void>((resolve) => server.close(() => resolve()));
      fs.rmSync(certDir, { recursive: true, force: true });
    },
  };
}

/** Reads every JSON `csp_violation` log record written to the hub log file. */
function readCSPViolationRecords(logFile: string): LoggedCSPViolation[] {
  if (!fs.existsSync(logFile)) return [];
  const records: LoggedCSPViolation[] = [];
  for (const line of fs.readFileSync(logFile, 'utf-8').split('\n')) {
    if (!line.startsWith('{')) continue;
    try {
      const parsed = JSON.parse(line) as LoggedCSPViolation;
      if (parsed.msg === 'csp_violation') {
        records.push(parsed);
      }
    } catch {
      // Ignore non-JSON lines.
    }
  }
  return records;
}

/** Creates a project and publishes a Markdown artifact so its file preview page renders. */
async function createFilePreviewFixture(state: HubState): Promise<{ path: string }> {
  const adminRequest = async (
    method: string,
    urlPath: string,
    body?: unknown,
    raw?: { data: Buffer; headers: Record<string, string> }
  ): Promise<unknown> => {
    const headers: Record<string, string> = { Authorization: `Bearer ${state.devToken}` };
    let payload: string | Buffer | undefined;
    if (raw) {
      Object.assign(headers, raw.headers);
      payload = raw.data;
    } else if (body !== undefined) {
      headers['Content-Type'] = 'application/json';
      payload = JSON.stringify(body);
    }
    const res = await fetch(new URL(urlPath, state.baseURL), {
      method,
      headers,
      ...(payload !== undefined ? { body: payload } : {}),
    });
    const text = await res.text();
    if (res.status < 200 || res.status >= 300) {
      throw new Error(`${method} ${urlPath} answered ${res.status}: ${text.slice(0, 300)}`);
    }
    try {
      return JSON.parse(text) as unknown;
    } catch {
      return text;
    }
  };

  const proj = (await adminRequest('POST', '/api/v1/projects', {
    name: 'policy-report-preview',
  })) as { id?: string; project?: { id?: string } };
  const projectId = proj.project?.id ?? proj.id;
  if (!projectId) throw new Error('create project returned no id');

  const content = Buffer.from(
    '# Policy Report Preview\n\nTrusted Types reporting check.\n',
    'utf-8'
  );
  const sha256 = createHash('sha256').update(content).digest('hex');
  const created = (await adminRequest('POST', '/api/v1/artifacts', {
    scope: projectId,
    title: 'Policy Preview Note',
    entry: 'note.md',
    files: [{ path: 'note.md', size: content.length, sha256 }],
  })) as {
    artifact: { id: string };
    version: { seq: number };
    upload: { required?: string[] };
  };
  const artifactId = created.artifact.id;
  if (created.upload.required?.includes('note.md')) {
    await adminRequest(
      'PUT',
      `/api/v1/artifacts/${encodeURIComponent(artifactId)}/versions/${created.version.seq}/files/note.md`,
      undefined,
      {
        data: content,
        headers: {
          'Content-Type': 'application/octet-stream',
          'X-Content-SHA256': sha256,
        },
      }
    );
  }
  await adminRequest(
    'POST',
    `/api/v1/artifacts/${encodeURIComponent(artifactId)}/versions/${created.version.seq}/finalize`
  );
  return { path: `/projects/${projectId}/artifacts/${artifactId}` };
}

test('real browser generates and delivers Trusted Types reports on chat and file preview pages', async ({
  browser,
}) => {
  const state = hubState();
  const logFile = state.logFile;
  if (!logFile) {
    throw new Error('hub state has no logFile; did page-policy global-setup configure logFile?');
  }

  const session = await createAdminSession(state.baseURL);
  const preview = await createFilePreviewFixture(state);
  const proxy = await startLoopbackTLSProxy(state.baseURL);

  const context = await browser.newContext({
    baseURL: proxy.baseURL,
    storageState: session.storageStatePath,
    ignoreHTTPSErrors: true,
  });

  try {
    const cases: Array<{
      name: string;
      path: string;
      queryAndFragment: string;
      waitForElement: string;
      /** Sink triggered by the test and observed by ReportingObserver. */
      triggeredSink: string;
      /**
       * Allowed sink names on the logged server record. Pages that are already
       * Trusted Types clean log `triggeredSink`; a page that still emits its own
       * violation during render (e.g. `HTMLIFrameElement srcdoc`) may be logged
       * first and cause Dedupe to collapse the follow-up trigger on the same path.
       */
      allowedLoggedSinks: string[];
      secretSample: string;
      forbiddenTokens: string[];
      trigger: (page: Page) => Promise<void>;
    }> = [
      {
        name: 'signed-in chat page',
        path: '/chat',
        queryAndFragment: '?token=chat-secret-query#chat-secret-frag',
        waitForElement: 'scion-page-chat',
        triggeredSink: 'Element innerHTML',
        allowedLoggedSinks: ['Element innerHTML'],
        secretSample: 'tt-chat-secret-6124',
        forbiddenTokens: ['tt-chat-secret-6124', 'chat-secret-query', 'chat-secret-frag'],
        trigger: (p) =>
          p.evaluate(() => {
            const el = document.createElement('div');
            el.innerHTML = '<span>tt-chat-secret-6124</span>';
          }),
      },
      {
        name: 'file preview page',
        path: preview.path,
        queryAndFragment: '?token=preview-secret-query#preview-secret-frag',
        waitForElement: 'scion-page-artifact-detail',
        triggeredSink: 'Worker constructor',
        allowedLoggedSinks: ['Worker constructor', 'HTMLIFrameElement srcdoc'],
        // Keep the Worker URL under 40 chars so Chromium does not truncate
        // the sentinel out of ReportingObserver's `sample` field.
        secretSample: 'tt-file-6124',
        forbiddenTokens: ['tt-file-6124', 'preview-secret-query', 'preview-secret-frag'],
        trigger: (p) =>
          p.evaluate(() => {
            try {
              const worker = new Worker('/tt-w.js?s=tt-file-6124');
              worker.terminate();
            } catch {
              // Report-only policy does not throw, but tolerate any worker load failure.
            }
          }),
      },
    ];

    for (const tc of cases) {
      const page = await context.newPage();
      await page.addInitScript(() => {
        const observed: ObservedCSPReport[] = [];
        window.__observedCSPReports = observed;
        new ReportingObserver(
          (reports) => {
            for (const report of reports) {
              if (report.type !== 'csp-violation') continue;
              const body = report.body as ObservedCSPReport['body'];
              observed.push({
                type: report.type,
                url: report.url,
                body: {
                  effectiveDirective: body.effectiveDirective,
                  blockedURL: body.blockedURL,
                  disposition: body.disposition,
                  documentURL: body.documentURL,
                  sourceFile: body.sourceFile,
                  sample: body.sample,
                },
              });
            }
          },
          { types: ['csp-violation'], buffered: true }
        ).observe();
      });

      const response = await page.goto(`${tc.path}${tc.queryAndFragment}`, {
        waitUntil: 'domcontentloaded',
      });
      expect(response?.status(), `${tc.name} status`).toBe(200);
      const headers = response?.headers() ?? {};
      expect(headers['content-security-policy-report-only'], `${tc.name} CSPRO header`).toBe(
        "require-trusted-types-for 'script'; report-to csp"
      );
      expect(headers['reporting-endpoints'], `${tc.name} Reporting-Endpoints header`).toBe(
        'csp="/api/v1/csp-reports"'
      );

      await expect(page.locator(tc.waitForElement)).toBeAttached({ timeout: 15_000 });
      await page.waitForFunction(
        (tag) => customElements.get(tag) !== undefined,
        tc.waitForElement,
        { timeout: 15_000 }
      );

      await tc.trigger(page);

      // Cross-check 1: ReportingObserver in the real browser saw the violation
      // including the sink prefix and raw secret payload, proving the report was
      // generated by the browser's policy engine and that omitting `sample` on
      // the server is not vacuous.
      await expect
        .poll(
          () =>
            page.evaluate(
              (secret) =>
                (window.__observedCSPReports ?? []).find(
                  (r) =>
                    r.body.effectiveDirective === 'require-trusted-types-for' &&
                    (r.body.sample ?? '').includes(secret)
                ) ?? null,
              tc.secretSample
            ),
          {
            timeout: 10_000,
            message: `${tc.name}: ReportingObserver did not observe the expected require-trusted-types-for report`,
          }
        )
        .not.toBeNull();

      const observed = await page.evaluate(
        (secret) =>
          (window.__observedCSPReports ?? []).find(
            (r) =>
              r.body.effectiveDirective === 'require-trusted-types-for' &&
              (r.body.sample ?? '').includes(secret)
          ),
        tc.secretSample
      );
      expect(observed?.body.blockedURL).toBe('trusted-types-sink');
      expect(observed?.body.disposition).toBe('report');
      expect(observed?.body.sample).toContain(`${tc.triggeredSink}|`);
      expect(observed?.body.sample).toContain(tc.secretSample);

      // Cross-check 2: the browser delivered the report to POST /api/v1/csp-reports
      // and the hub logged the reduced csp_violation record without `sample`.
      // Reporting API delivery is best-effort/asynchronous, so wait with a bounded
      // poll and an actionable failure message.
      await expect
        .poll(
          () =>
            readCSPViolationRecords(logFile).find(
              (rec) =>
                rec.directive === 'require-trusted-types-for' && rec.document_path === tc.path
            ) ?? null,
          {
            timeout: 15_000,
            message:
              `${tc.name}: timed out waiting for browser-delivered csp_violation log record ` +
              `(document_path=${tc.path}) in ${logFile}; Reporting API delivery is best-effort`,
          }
        )
        .not.toBeNull();

      const logged = readCSPViolationRecords(logFile).find(
        (rec) => rec.directive === 'require-trusted-types-for' && rec.document_path === tc.path
      )!;
      expect(logged.msg).toBe('csp_violation');
      expect(logged.directive).toBe('require-trusted-types-for');
      expect(tc.allowedLoggedSinks).toContain(logged.sink);
      expect(logged.blocked_uri).toBe('trusted-types-sink');
      expect(logged.document_path).toBe(tc.path);
      expect(typeof logged.source_file).toBe('string');
      expect(logged.source_file).not.toContain('?');
      expect(logged.source_file).not.toContain('#');
      expect('sample' in logged).toBe(false);

      const serialized = JSON.stringify(logged);
      for (const token of tc.forbiddenTokens) {
        expect(serialized, `${tc.name}: logged record must not leak ${token}`).not.toContain(token);
      }

      await page.close();
    }
  } finally {
    await context.close();
    await proxy.close();
  }
});
