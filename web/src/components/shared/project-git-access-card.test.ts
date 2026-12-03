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

import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest';

vi.mock('../../utils/toast.js', () => ({
  showToast: vi.fn(),
}));

import './project-git-access-card.js';
import type {
  ProjectGitSSHKey,
  ScanSSHHostKeysResponse,
  ScionProjectGitAccessCard,
} from './project-git-access-card.js';

function jsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

function makeKey(overrides: Partial<ProjectGitSSHKey> = {}): ProjectGitSSHKey {
  return {
    project_id: 'proj-1',
    public_key: 'ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITestKeyPublicMaterial scion-project',
    fingerprint: 'SHA256:AbCdEfGhIjKlMnOpQrStUvWxYz0123456789abcdef0',
    key_type: 'ssh-ed25519',
    version: 1,
    created_by: 'be67fbc9-c869-5d43-b15d-c28ca3e8d355',
    created_at: '2026-11-30T10:00:00Z',
    ...overrides,
  };
}

async function flush(): Promise<void> {
  await new Promise((r) => setTimeout(r, 0));
}

describe('scion-project-git-access-card', () => {
  let fetchMock: ReturnType<typeof vi.fn<typeof fetch>>;
  let el: ScionProjectGitAccessCard | null = null;

  beforeEach(() => {
    fetchMock = vi.fn<typeof fetch>();
    vi.stubGlobal('fetch', fetchMock);
  });

  afterEach(() => {
    el?.remove();
    el = null;
    vi.unstubAllGlobals();
    vi.restoreAllMocks();
  });

  async function mount(opts: {
    projectId?: string;
    gitRemote?: string;
    canEdit?: boolean;
  }): Promise<ScionProjectGitAccessCard> {
    const node = document.createElement(
      'scion-project-git-access-card'
    ) as ScionProjectGitAccessCard;
    node.projectId = opts.projectId ?? 'proj-1';
    node.gitRemote = opts.gitRemote ?? 'git@github.com:org/repo.git';
    node.canEdit = opts.canEdit ?? true;
    document.body.appendChild(node);
    el = node;
    await vi.waitFor(async () => {
      await node.updateComplete;
      expect(node.shadowRoot?.querySelector('[data-testid="git-access-loading"]')).toBeNull();
    });
    return node;
  }

  it('hides the card when the server returns 404 route not found (experiment off)', async () => {
    fetchMock.mockResolvedValueOnce(
      jsonResponse({ error: { code: 'not_found', message: 'route not found' } }, 404)
    );

    const node = await mount({ canEdit: true });
    expect(node.shadowRoot?.querySelector('[data-testid="project-git-access-card"]')).toBeNull();
  });

  it('renders empty state with admin actions when no key is configured', async () => {
    fetchMock.mockResolvedValueOnce(
      jsonResponse({ error: { code: 'not_found', message: 'Project SSH key not found' } }, 404)
    );

    const node = await mount({ canEdit: true });
    expect(node.shadowRoot?.querySelector('[data-testid="git-access-ssh-empty"]')).not.toBeNull();
    expect(node.shadowRoot?.querySelector('[data-testid="generate-ssh-key-btn"]')).not.toBeNull();
    expect(node.shadowRoot?.querySelector('[data-testid="upload-ssh-key-btn"]')).not.toBeNull();
  });

  it('renders read-only view with no mutating controls for non-admins', async () => {
    fetchMock.mockResolvedValueOnce(
      jsonResponse(
        makeKey({
          known_hosts: 'git.internal.example ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIHostKey',
          known_hosts_source: 'pinned',
        })
      )
    );

    const node = await mount({ canEdit: false });
    const sr = node.shadowRoot!;

    expect(sr.querySelector('[data-testid="ssh-public-key"]')?.textContent).toContain(
      'ssh-ed25519'
    );
    expect(sr.querySelector('[data-testid="copy-public-key-btn"]')).not.toBeNull();
    expect(sr.querySelector('[data-testid="known-hosts-source-badge"]')?.textContent).toContain(
      'Pinned'
    );
    expect(sr.querySelector('[data-testid="git-access-readonly-note"]')).not.toBeNull();

    // No mutating controls
    expect(sr.querySelector('[data-testid="generate-ssh-key-btn"]')).toBeNull();
    expect(sr.querySelector('[data-testid="upload-ssh-key-btn"]')).toBeNull();
    expect(sr.querySelector('[data-testid="rotate-ssh-key-btn"]')).toBeNull();
    expect(sr.querySelector('[data-testid="remove-ssh-key-btn"]')).toBeNull();
    expect(sr.querySelector('[data-testid="scan-host-key-btn"]')).toBeNull();
    expect(sr.querySelector('[data-testid="paste-known-hosts-btn"]')).toBeNull();
    expect(sr.querySelector('[data-testid="clear-known-hosts-btn"]')).toBeNull();
  });

  it('generates a new SSH key and copies the public key', async () => {
    const generated = makeKey();
    fetchMock
      .mockResolvedValueOnce(
        jsonResponse({ error: { code: 'not_found', message: 'Project SSH key not found' } }, 404)
      )
      .mockResolvedValueOnce(jsonResponse(generated, 201));

    const writeText = vi.fn().mockResolvedValue(undefined);
    Object.defineProperty(navigator, 'clipboard', {
      value: { writeText },
      configurable: true,
    });

    const node = await mount({ canEdit: true });
    const sr = node.shadowRoot!;

    const genBtn = sr.querySelector<HTMLElement>('[data-testid="generate-ssh-key-btn"]')!;
    genBtn.click();

    await vi.waitFor(async () => {
      await node.updateComplete;
      expect(sr.querySelector('[data-testid="git-access-ssh-configured"]')).not.toBeNull();
    });

    const [, putInit] = fetchMock.mock.calls[1] as [string, RequestInit];
    expect(putInit.method).toBe('PUT');
    expect(JSON.parse(putInit.body as string)).toEqual({ generate: true, expected_version: 0 });
    expect(sr.querySelector('[data-testid="ssh-key-fingerprint"]')?.textContent?.trim()).toBe(
      generated.fingerprint
    );
    expect(sr.querySelector('[data-testid="ssh-key-created"]')?.textContent).not.toContain(
      'be67fbc9-c869-5d43-b15d-c28ca3e8d355'
    );
    expect(sr.querySelector('[data-testid="known-hosts-source-badge"]')?.textContent).toContain(
      'Bundled SaaS keys'
    );

    const copyBtn = sr.querySelector<HTMLElement>('[data-testid="copy-public-key-btn"]')!;
    copyBtn.click();
    await flush();
    await node.updateComplete;

    expect(writeText).toHaveBeenCalledWith(generated.public_key);
    expect(copyBtn.textContent).toContain('Copied');
  });

  it('uploads a private key, clears the input while pending and on cancel, sends key only in body, and never echoes key bytes on error', async () => {
    const fakeSecretText =
      '-----BEGIN OPENSSH PRIVATE KEY-----\nSUPER_SECRET_SENTINEL\n-----END OPENSSH PRIVATE KEY-----';
    let resolvePut!: (res: Response) => void;
    const pendingPut = new Promise<Response>((resolve) => {
      resolvePut = resolve;
    });

    fetchMock
      .mockResolvedValueOnce(
        jsonResponse({ error: { code: 'not_found', message: 'Project SSH key not found' } }, 404)
      )
      .mockReturnValueOnce(pendingPut);

    const node = await mount({ canEdit: true });
    const sr = node.shadowRoot!;

    // Cancel path: pasting then clicking Cancel clears the field without calling fetch.
    sr.querySelector<HTMLElement>('[data-testid="upload-ssh-key-btn"]')!.click();
    await node.updateComplete;
    const textarea = sr.querySelector<HTMLTextAreaElement>(
      '[data-testid="ssh-private-key-input"]'
    )!;
    textarea.value = fakeSecretText;
    textarea.dispatchEvent(new Event('sl-input', { bubbles: true }));
    await node.updateComplete;

    sr.querySelector<HTMLElement>('[data-testid="ssh-key-dialog-cancel"]')!.click();
    await node.updateComplete;
    expect(textarea.value).toBe('');
    expect(sr.textContent).not.toContain('SUPER_SECRET_SENTINEL');
    expect(fetchMock).toHaveBeenCalledTimes(1);

    // Submit path: input clears immediately while the PUT is still in-flight.
    sr.querySelector<HTMLElement>('[data-testid="upload-ssh-key-btn"]')!.click();
    await node.updateComplete;
    textarea.value = fakeSecretText;
    textarea.dispatchEvent(new Event('sl-input', { bubbles: true }));
    await node.updateComplete;

    sr.querySelector<HTMLElement>('[data-testid="ssh-key-dialog-submit"]')!.click();
    await node.updateComplete;

    // Still pending: textarea must already be cleared.
    expect(textarea.value).toBe('');
    expect(fetchMock).toHaveBeenCalledTimes(2);
    const [putUrl, putInit] = fetchMock.mock.calls[1] as [string, RequestInit];
    expect(putUrl).not.toContain('SUPER_SECRET_SENTINEL');
    expect(JSON.parse(putInit.body as string)).toEqual({
      private_key: fakeSecretText,
      expected_version: 0,
    });

    // Resolve with 400 and ensure key material is never echoed.
    resolvePut(
      jsonResponse({ error: { code: 'validation_error', message: 'invalid SSH private key' } }, 400)
    );
    await vi.waitFor(async () => {
      await node.updateComplete;
      expect(sr.querySelector('[data-testid="ssh-key-dialog-error"]')).not.toBeNull();
    });

    expect(textarea.value).toBe('');
    expect(sr.textContent).not.toContain('SUPER_SECRET_SENTINEL');
    expect(sr.querySelector('[data-testid="ssh-key-dialog-error"]')?.textContent).toContain(
      'invalid SSH private key'
    );
  });

  it('rotates an existing key using expected_version and displays rotated metadata', async () => {
    const initial = makeKey({ version: 2 });
    const rotated = makeKey({
      version: 3,
      fingerprint: 'SHA256:RotatedFingerprint1111111111111111111111111',
      rotated_at: '2026-12-01T12:00:00Z',
    });
    fetchMock
      .mockResolvedValueOnce(jsonResponse(initial))
      .mockResolvedValueOnce(jsonResponse(rotated));

    const node = await mount({ canEdit: true });
    const sr = node.shadowRoot!;

    sr.querySelector<HTMLElement>('[data-testid="rotate-ssh-key-btn"]')!.click();
    await node.updateComplete;

    sr.querySelector<HTMLElement>('[data-testid="ssh-key-dialog-submit"]')!.click();
    await vi.waitFor(async () => {
      await node.updateComplete;
      expect(sr.querySelector('[data-testid="ssh-key-fingerprint"]')?.textContent?.trim()).toBe(
        rotated.fingerprint
      );
    });

    const [, putInit] = fetchMock.mock.calls[1] as [string, RequestInit];
    expect(JSON.parse(putInit.body as string)).toEqual({ generate: true, expected_version: 2 });
    expect(sr.querySelector('[data-testid="ssh-key-rotated"]')).not.toBeNull();
  });

  it('removes a key only after confirmation dialog', async () => {
    fetchMock
      .mockResolvedValueOnce(jsonResponse(makeKey()))
      .mockResolvedValueOnce(new Response(null, { status: 204 }));

    const node = await mount({ canEdit: true });
    const sr = node.shadowRoot!;

    sr.querySelector<HTMLElement>('[data-testid="remove-ssh-key-btn"]')!.click();
    await node.updateComplete;
    expect(fetchMock).toHaveBeenCalledTimes(1);

    sr.querySelector<HTMLElement>('[data-testid="confirm-remove-ssh-key-btn"]')!.click();
    await vi.waitFor(async () => {
      await node.updateComplete;
      expect(sr.querySelector('[data-testid="git-access-ssh-empty"]')).not.toBeNull();
    });

    const [, delInit] = fetchMock.mock.calls[1] as [string, RequestInit];
    expect(delInit.method).toBe('DELETE');
  });

  it('scans host keys without auto-pinning, then pins on explicit confirm', async () => {
    const initial = makeKey({ version: 1 });
    const scanResp: ScanSSHHostKeysResponse = {
      host: 'git.example.com',
      port: 22,
      keys: [
        {
          key_type: 'ssh-ed25519',
          fingerprint: 'SHA256:ScannedHostFingerprint222222222222222222222',
          public_key: 'ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIScannedHostKey',
          known_hosts_line: 'git.example.com ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIScannedHostKey',
        },
      ],
      known_hosts: 'git.example.com ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIScannedHostKey',
    };
    fetchMock
      .mockResolvedValueOnce(jsonResponse(initial))
      .mockResolvedValueOnce(jsonResponse(scanResp))
      .mockResolvedValueOnce(
        jsonResponse({
          project_id: 'proj-1',
          version: 2,
          known_hosts: scanResp.known_hosts,
          known_hosts_source: 'scanned',
        })
      );

    const node = await mount({ canEdit: true, gitRemote: 'git@git.example.com:org/repo.git' });
    const sr = node.shadowRoot!;

    sr.querySelector<HTMLElement>('[data-testid="scan-host-key-btn"]')!.click();
    await node.updateComplete;

    // Pre-filled from gitRemote
    const hostInput = sr.querySelector<HTMLInputElement>('[data-testid="scan-host-input"]')!;
    expect(hostInput.value).toBe('git.example.com');

    sr.querySelector<HTMLElement>('[data-testid="run-scan-btn"]')!.click();
    await vi.waitFor(async () => {
      await node.updateComplete;
      expect(sr.querySelector('[data-testid="scanned-keys-list"]')).not.toBeNull();
    });

    // No TOFU: only GET and POST /scan have been called so far, NOT PUT /ssh-known-hosts.
    expect(fetchMock).toHaveBeenCalledTimes(2);
    expect(sr.querySelector('[data-testid="scanned-keys-list"]')?.textContent).toContain(
      'SHA256:ScannedHostFingerprint222222222222222222222'
    );

    // Explicit confirm triggers PUT
    sr.querySelector<HTMLElement>('[data-testid="confirm-scan-pin-btn"]')!.click();
    await vi.waitFor(async () => {
      await node.updateComplete;
      expect(sr.querySelector('[data-testid="known-hosts-source-badge"]')?.textContent).toContain(
        'Pinned (scanned)'
      );
    });

    const [putUrl, putInit] = fetchMock.mock.calls[2] as [string, RequestInit];
    expect(putUrl).toContain('/git/ssh-known-hosts');
    expect(putInit.method).toBe('PUT');
    expect(JSON.parse(putInit.body as string)).toEqual({
      known_hosts: scanResp.known_hosts,
      source: 'scanned',
      expected_version: 1,
    });
  });

  it('reloads key and shows conflict alert on 409 version conflict', async () => {
    const stale = makeKey({ version: 1 });
    const fresh = makeKey({
      version: 2,
      fingerprint: 'SHA256:FreshAfterConflict3333333333333333333333333',
    });
    fetchMock
      .mockResolvedValueOnce(jsonResponse(stale))
      .mockResolvedValueOnce(
        jsonResponse(
          { error: { code: 'conflict', message: 'project ssh key version conflict' } },
          409
        )
      )
      .mockResolvedValueOnce(jsonResponse(fresh));

    const node = await mount({ canEdit: true });
    const sr = node.shadowRoot!;

    sr.querySelector<HTMLElement>('[data-testid="rotate-ssh-key-btn"]')!.click();
    await node.updateComplete;

    sr.querySelector<HTMLElement>('[data-testid="ssh-key-dialog-submit"]')!.click();
    await vi.waitFor(async () => {
      await node.updateComplete;
      expect(sr.querySelector('[data-testid="git-access-conflict-alert"]')).not.toBeNull();
    });

    expect(sr.querySelector('[data-testid="ssh-key-fingerprint"]')?.textContent?.trim()).toBe(
      fresh.fingerprint
    );
  });

  it('pins known_hosts via paste dialog and clears the pin back to bundled keys', async () => {
    const initial = makeKey({ version: 1 });
    const pinnedLine = 'git.corp.example ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIPastedHostKey';
    fetchMock
      .mockResolvedValueOnce(jsonResponse(initial))
      .mockResolvedValueOnce(
        jsonResponse({
          project_id: 'proj-1',
          version: 2,
          known_hosts: pinnedLine,
          known_hosts_source: 'pinned',
        })
      )
      .mockResolvedValueOnce(
        jsonResponse({
          project_id: 'proj-1',
          version: 3,
          known_hosts: '',
          known_hosts_source: '',
        })
      );

    const node = await mount({ canEdit: true });
    const sr = node.shadowRoot!;

    sr.querySelector<HTMLElement>('[data-testid="paste-known-hosts-btn"]')!.click();
    await node.updateComplete;

    const textarea = sr.querySelector<HTMLTextAreaElement>('[data-testid="known-hosts-textarea"]')!;
    textarea.value = pinnedLine;
    textarea.dispatchEvent(new Event('sl-input', { bubbles: true }));
    await node.updateComplete;

    sr.querySelector<HTMLElement>('[data-testid="save-known-hosts-btn"]')!.click();
    await vi.waitFor(async () => {
      await node.updateComplete;
      expect(sr.querySelector('[data-testid="known-hosts-source-badge"]')?.textContent).toContain(
        'Pinned'
      );
    });
    expect(sr.querySelector('[data-testid="known-hosts-value"]')?.textContent).toContain(
      pinnedLine
    );

    sr.querySelector<HTMLElement>('[data-testid="clear-known-hosts-btn"]')!.click();
    await node.updateComplete;
    // Must not PUT before confirmation dialog is confirmed.
    expect(fetchMock).toHaveBeenCalledTimes(2);
    expect(sr.querySelector('[data-testid="clear-known-hosts-dialog"]')?.hasAttribute('open')).toBe(
      true
    );

    sr.querySelector<HTMLElement>('[data-testid="confirm-clear-known-hosts-btn"]')!.click();
    await vi.waitFor(async () => {
      await node.updateComplete;
      expect(sr.querySelector('[data-testid="known-hosts-source-badge"]')?.textContent).toContain(
        'Bundled SaaS keys'
      );
    });
  });

  it('closes dialogs and shows an error when the key is deleted concurrently during known_hosts save', async () => {
    const initial = makeKey({ version: 1 });
    const pinnedLine = 'github.com ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIPastedHostKey';
    fetchMock
      .mockResolvedValueOnce(jsonResponse(initial))
      .mockResolvedValueOnce(
        jsonResponse({ error: { code: 'not_found', message: 'Project SSH key not found' } }, 404)
      )
      .mockResolvedValueOnce(
        jsonResponse({ error: { code: 'not_found', message: 'Project SSH key not found' } }, 404)
      );

    const node = await mount({ canEdit: true });
    const sr = node.shadowRoot!;

    sr.querySelector<HTMLElement>('[data-testid="paste-known-hosts-btn"]')!.click();
    await node.updateComplete;
    const textarea = sr.querySelector<HTMLTextAreaElement>('[data-testid="known-hosts-textarea"]')!;
    textarea.value = pinnedLine;
    textarea.dispatchEvent(new Event('sl-input', { bubbles: true }));
    await node.updateComplete;

    sr.querySelector<HTMLElement>('[data-testid="save-known-hosts-btn"]')!.click();
    await vi.waitFor(async () => {
      await node.updateComplete;
      expect(sr.querySelector('[data-testid="git-access-error-alert"]')).not.toBeNull();
    });

    expect(sr.querySelector('[data-testid="paste-known-hosts-dialog"]')?.hasAttribute('open')).toBe(
      false
    );
    expect(sr.querySelector('[data-testid="git-access-ssh-empty"]')).not.toBeNull();
    expect(sr.querySelector('[data-testid="git-access-error-alert"]')?.textContent).toContain(
      'removed concurrently'
    );
  });

  it('clears scanned results when host or port is edited and warns on remote host mismatch', async () => {
    const initial = makeKey({ version: 1 });
    const scanResp: ScanSSHHostKeysResponse = {
      host: 'git.example.com',
      port: 22,
      keys: [
        {
          key_type: 'ssh-ed25519',
          fingerprint: 'SHA256:ScannedHostFingerprint222222222222222222222',
          public_key: 'ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIScannedHostKey',
          known_hosts_line: 'git.example.com ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIScannedHostKey',
        },
      ],
      known_hosts: 'git.example.com ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIScannedHostKey',
    };
    fetchMock
      .mockResolvedValueOnce(jsonResponse(initial))
      .mockResolvedValueOnce(jsonResponse(scanResp))
      .mockResolvedValueOnce(jsonResponse(scanResp));

    const node = await mount({ canEdit: true, gitRemote: 'git@git.example.com:org/repo.git' });
    const sr = node.shadowRoot!;

    sr.querySelector<HTMLElement>('[data-testid="scan-host-key-btn"]')!.click();
    await node.updateComplete;

    // Matching host: no mismatch warning.
    expect(sr.querySelector('[data-testid="scan-host-mismatch-warning"]')).toBeNull();

    sr.querySelector<HTMLElement>('[data-testid="run-scan-btn"]')!.click();
    await vi.waitFor(async () => {
      await node.updateComplete;
      expect(sr.querySelector('[data-testid="scanned-keys-list"]')).not.toBeNull();
    });

    // Editing host clears previous scan results and shows mismatch warning.
    const hostInput = sr.querySelector<HTMLInputElement>('[data-testid="scan-host-input"]')!;
    hostInput.value = 'other.example.com';
    hostInput.dispatchEvent(new Event('sl-input', { bubbles: true }));
    await node.updateComplete;

    expect(sr.querySelector('[data-testid="scanned-keys-list"]')).toBeNull();
    expect(sr.querySelector('[data-testid="confirm-scan-pin-btn"]')?.hasAttribute('disabled')).toBe(
      true
    );
    expect(sr.querySelector('[data-testid="scan-host-mismatch-warning"]')).not.toBeNull();

    // Restore matching host, re-scan, then edit port: port edit also clears scanResult and warns.
    hostInput.value = 'git.example.com';
    hostInput.dispatchEvent(new Event('sl-input', { bubbles: true }));
    await node.updateComplete;
    expect(sr.querySelector('[data-testid="scan-host-mismatch-warning"]')).toBeNull();

    sr.querySelector<HTMLElement>('[data-testid="run-scan-btn"]')!.click();
    await vi.waitFor(async () => {
      await node.updateComplete;
      expect(sr.querySelector('[data-testid="scanned-keys-list"]')).not.toBeNull();
    });

    const portInput = sr.querySelector<HTMLInputElement>('[data-testid="scan-port-input"]')!;
    portInput.value = '2222';
    portInput.dispatchEvent(new Event('sl-input', { bubbles: true }));
    await node.updateComplete;

    expect(sr.querySelector('[data-testid="scanned-keys-list"]')).toBeNull();
    expect(sr.querySelector('[data-testid="confirm-scan-pin-btn"]')?.hasAttribute('disabled')).toBe(
      true
    );
    expect(sr.querySelector('[data-testid="scan-host-mismatch-warning"]')).not.toBeNull();

    // Paste dialog also warns when pasted host/port differs from remote, and handles comma-separated host lists.
    sr.querySelector<HTMLElement>('[data-testid="paste-known-hosts-btn"]')!.click();
    await node.updateComplete;
    const pasteArea = sr.querySelector<HTMLTextAreaElement>(
      '[data-testid="known-hosts-textarea"]'
    )!;
    pasteArea.value = 'other.example.com ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOtherKey';
    pasteArea.dispatchEvent(new Event('sl-input', { bubbles: true }));
    await node.updateComplete;
    expect(sr.querySelector('[data-testid="paste-host-mismatch-warning"]')).not.toBeNull();

    pasteArea.value = 'git.example.com ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIMatchKey';
    pasteArea.dispatchEvent(new Event('sl-input', { bubbles: true }));
    await node.updateComplete;
    expect(sr.querySelector('[data-testid="paste-host-mismatch-warning"]')).toBeNull();

    // Comma-separated host list containing the remote host does not falsely warn.
    pasteArea.value = 'git.example.com,192.0.2.1 ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIMatchKey';
    pasteArea.dispatchEvent(new Event('sl-input', { bubbles: true }));
    await node.updateComplete;
    expect(sr.querySelector('[data-testid="paste-host-mismatch-warning"]')).toBeNull();

    // Comma-separated host list with [host]:port where port mismatches warns.
    pasteArea.value =
      '[git.example.com]:2222,192.0.2.1 ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIMatchKey';
    pasteArea.dispatchEvent(new Event('sl-input', { bubbles: true }));
    await node.updateComplete;
    expect(sr.querySelector('[data-testid="paste-host-mismatch-warning"]')).not.toBeNull();

    // Comma-separated host list with [host]:22 matches default port 22.
    pasteArea.value =
      '192.0.2.1,[git.example.com]:22 ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIMatchKey';
    pasteArea.dispatchEvent(new Event('sl-input', { bubbles: true }));
    await node.updateComplete;
    expect(sr.querySelector('[data-testid="paste-host-mismatch-warning"]')).toBeNull();
  });

  describe('provider HTTPS tokens and independent experiment gating', () => {
    async function mountWithFlags(opts: {
      showSSHKey: boolean;
      showProviderTokens: boolean;
      canEdit?: boolean;
    }): Promise<ScionProjectGitAccessCard> {
      const node = document.createElement(
        'scion-project-git-access-card'
      ) as ScionProjectGitAccessCard;
      node.projectId = 'proj-1';
      node.gitRemote = 'https://gitlab.com/grp/repo.git';
      node.canEdit = opts.canEdit ?? true;
      node.showSSHKey = opts.showSSHKey;
      node.showProviderTokens = opts.showProviderTokens;
      document.body.appendChild(node);
      el = node;
      await vi.waitFor(async () => {
        await node.updateComplete;
        expect(node.shadowRoot?.querySelector('[data-testid="git-access-loading"]')).toBeNull();
        expect(
          node.shadowRoot?.querySelector('[data-testid="provider-tokens-loading"]')
        ).toBeNull();
      });
      return node;
    }

    it('renders nothing and makes zero fetches when both experiments are off', async () => {
      const node = await mountWithFlags({ showSSHKey: false, showProviderTokens: false });
      expect(node.shadowRoot?.querySelector('[data-testid="project-git-access-card"]')).toBeNull();
      expect(fetchMock).not.toHaveBeenCalled();
    });

    it('renders only SSH subsection when git.project_ssh_key is on and scm.multi_provider is off', async () => {
      fetchMock.mockResolvedValueOnce(jsonResponse(makeKey()));

      const node = await mountWithFlags({ showSSHKey: true, showProviderTokens: false });
      const sr = node.shadowRoot!;
      expect(sr.querySelector('[data-testid="git-access-ssh-configured"]')).not.toBeNull();
      expect(sr.querySelector('[data-testid="git-access-provider-tokens"]')).toBeNull();
      expect(fetchMock).toHaveBeenCalledTimes(1);
      expect(fetchMock.mock.calls[0]?.[0] as string).toContain('/git/ssh-key');
    });

    it('renders only provider tokens subsection when scm.multi_provider is on and git.project_ssh_key is off (admin)', async () => {
      fetchMock.mockResolvedValueOnce(
        jsonResponse({
          secrets: [
            { key: 'GITHUB_TOKEN', value: 'NEVER_DISPLAY_THIS_FAKE_VAL' },
            { key: 'GL_GRP__REPO' },
            { key: 'AZURE_DEVOPS_EXT_PAT' },
            { key: 'ADO_ORG__PROJ' },
            { key: 'UNRELATED_KEY' },
          ],
        })
      );

      const node = await mountWithFlags({
        showSSHKey: false,
        showProviderTokens: true,
        canEdit: true,
      });
      const sr = node.shadowRoot!;

      // Only /secrets was fetched; /git/ssh-key was not.
      expect(fetchMock).toHaveBeenCalledTimes(1);
      expect(fetchMock.mock.calls[0]?.[0] as string).toBe('/api/v1/projects/proj-1/secrets');

      // SSH subsection is absent; provider tokens subsection is present.
      expect(sr.querySelector('[data-testid="git-access-ssh-configured"]')).toBeNull();
      expect(sr.querySelector('[data-testid="git-access-ssh-empty"]')).toBeNull();
      expect(sr.querySelector('[data-testid="git-access-provider-tokens"]')).not.toBeNull();

      // Metadata-only: never renders any secret value.
      expect(sr.textContent).not.toContain('NEVER_DISPLAY_THIS_FAKE_VAL');

      expect(
        sr.querySelector('[data-testid="provider-token-badge-github"]')?.textContent?.trim()
      ).toBe('GITHUB_TOKEN');
      expect(
        sr.querySelector('[data-testid="provider-token-badge-gitlab"]')?.textContent?.trim()
      ).toBe('GL_GRP__REPO');
      expect(
        sr.querySelector('[data-testid="provider-token-badge-azuredevops"]')?.textContent?.trim()
      ).toBe('AZURE_DEVOPS_EXT_PAT + ADO_ORG__PROJ');
      expect(
        sr.querySelector('[data-testid="provider-token-badge-bitbucket"]')?.textContent?.trim()
      ).toBe('Not set');

      // Admin sees Manage secrets button and clicking it dispatches manage-secrets.
      const manageBtn = sr.querySelector<HTMLElement>(
        '[data-testid="manage-provider-secrets-btn"]'
      );
      expect(manageBtn).not.toBeNull();
      const onManage = vi.fn();
      node.addEventListener('manage-secrets', onManage);
      manageBtn!.click();
      expect(onManage).toHaveBeenCalledTimes(1);
    });

    it('renders read-only provider tokens view for non-admin without manage button', async () => {
      fetchMock.mockResolvedValueOnce(
        jsonResponse({
          secrets: [{ key: 'BITBUCKET_TOKEN' }],
        })
      );

      const node = await mountWithFlags({
        showSSHKey: false,
        showProviderTokens: true,
        canEdit: false,
      });
      const sr = node.shadowRoot!;

      expect(sr.querySelector('[data-testid="manage-provider-secrets-btn"]')).toBeNull();
      expect(sr.querySelector('[data-testid="provider-tokens-readonly-note"]')).not.toBeNull();
      expect(
        sr.querySelector('[data-testid="provider-token-badge-bitbucket"]')?.textContent?.trim()
      ).toBe('BITBUCKET_TOKEN');
    });

    it('handles 403 on project secrets gracefully for non-admin without error banner', async () => {
      fetchMock.mockResolvedValueOnce(
        jsonResponse({ error: { code: 'forbidden', message: 'access denied' } }, 403)
      );

      const node = await mountWithFlags({
        showSSHKey: false,
        showProviderTokens: true,
        canEdit: false,
      });
      const sr = node.shadowRoot!;

      expect(sr.querySelector('[data-testid="provider-tokens-error"]')).toBeNull();
      expect(
        sr.querySelector('[data-testid="provider-tokens-readonly-note"]')?.textContent
      ).toContain('does not include viewing project secret metadata');
      expect(
        sr.querySelector('[data-testid="provider-token-badge-github"]')?.textContent?.trim()
      ).toBe('Unavailable');
    });

    it('renders both subsections when both experiments are on, and keeps provider tokens visible if SSH returns 404 route not found', async () => {
      fetchMock.mockImplementation((input: string | URL | Request) => {
        const url =
          typeof input === 'string' ? input : input instanceof URL ? input.pathname : input.url;
        if (url.endsWith('/git/ssh-key')) {
          return Promise.resolve(jsonResponse(makeKey()));
        }
        if (url.endsWith('/secrets')) {
          return Promise.resolve(jsonResponse({ secrets: [{ key: 'GITLAB_TOKEN' }] }));
        }
        return Promise.resolve(jsonResponse({}, 404));
      });

      const node = await mountWithFlags({
        showSSHKey: true,
        showProviderTokens: true,
        canEdit: true,
      });
      const sr = node.shadowRoot!;
      expect(sr.querySelector('[data-testid="git-access-ssh-configured"]')).not.toBeNull();
      expect(sr.querySelector('[data-testid="git-access-provider-tokens"]')).not.toBeNull();
      expect(
        sr.querySelector('[data-testid="provider-token-badge-gitlab"]')?.textContent?.trim()
      ).toBe('GITLAB_TOKEN');

      // Now simulate server-side SSH experiment off (404 route not found):
      // SSH hides, provider tokens stay visible.
      el?.remove();
      el = null;
      fetchMock.mockImplementation((input: string | URL | Request) => {
        const url =
          typeof input === 'string' ? input : input instanceof URL ? input.pathname : input.url;
        if (url.endsWith('/git/ssh-key')) {
          return Promise.resolve(
            jsonResponse({ error: { code: 'not_found', message: 'route not found' } }, 404)
          );
        }
        if (url.endsWith('/secrets')) {
          return Promise.resolve(jsonResponse({ secrets: [{ key: 'GITLAB_TOKEN' }] }));
        }
        return Promise.resolve(jsonResponse({}, 404));
      });

      const node2 = await mountWithFlags({
        showSSHKey: true,
        showProviderTokens: true,
        canEdit: true,
      });
      const sr2 = node2.shadowRoot!;
      expect(sr2.querySelector('[data-testid="project-git-access-card"]')).not.toBeNull();
      expect(sr2.querySelector('[data-testid="git-access-ssh-configured"]')).toBeNull();
      expect(sr2.querySelector('[data-testid="git-access-ssh-empty"]')).toBeNull();
      expect(sr2.querySelector('[data-testid="git-access-provider-tokens"]')).not.toBeNull();
    });
  });
});
