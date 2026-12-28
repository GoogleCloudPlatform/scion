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

import { execFileSync, spawn } from 'node:child_process';
import * as crypto from 'node:crypto';
import * as fs from 'node:fs';
import * as os from 'node:os';
import * as path from 'node:path';
import { fileURLToPath } from 'node:url';
import { request } from '@playwright/test';

import { writeState, type DesktopsE2EState } from './state.js';

interface ReadyPayload {
  hubUrl: string;
  controlUrl: string;
  sessionSecret: string;
  devToken: string;
  eligibleProjectId: string;
  ineligibleProjectId: string;
  desktopBrokerId: string;
  agentOnlyBrokerId: string;
  aliceEmail: string;
  bobEmail: string;
}

function generateTestLoginToken(sessionSecret: string, subject: string): string {
  const signingKey = crypto
    .createHash('sha256')
    .update(`scion-hub-signing-key:user_signing_key:${sessionSecret}`)
    .digest();
  const now = Math.floor(Date.now() / 1000);
  const header = Buffer.from(JSON.stringify({ alg: 'HS256', typ: 'JWT' })).toString('base64url');
  const payload = Buffer.from(
    JSON.stringify({
      iss: 'scion-hub',
      sub: subject,
      aud: 'scion-test-login',
      iat: now,
      nbf: now,
      exp: now + 300,
      jti: crypto.randomBytes(16).toString('base64url'),
    })
  ).toString('base64url');
  const sig = crypto
    .createHmac('sha256', signingKey)
    .update(`${header}.${payload}`)
    .digest('base64url');
  return `${header}.${payload}.${sig}`;
}

async function signInAndSaveState(
  hubUrl: string,
  sessionSecret: string,
  email: string,
  displayName: string,
  role: 'admin' | 'member',
  storageStatePath: string
): Promise<string> {
  const ctx = await request.newContext({ baseURL: hubUrl });
  try {
    const token = generateTestLoginToken(sessionSecret, email);
    const loginRes = await ctx.post('/api/v1/auth/test-login', {
      headers: {
        Authorization: `Bearer ${token}`,
        'Content-Type': 'application/json',
      },
      data: { email, displayName, role },
    });
    if (!loginRes.ok()) {
      throw new Error(
        `test-login failed for ${email}: ${loginRes.status()} ${await loginRes.text()}`
      );
    }
    const meRes = await ctx.get('/auth/me');
    if (!meRes.ok()) {
      throw new Error(`/auth/me failed for ${email}: ${meRes.status()} ${await meRes.text()}`);
    }
    const me = (await meRes.json()) as { id: string };
    await ctx.storageState({ path: storageStatePath });
    return me.id;
  } finally {
    await ctx.dispose();
  }
}

export default async function globalSetup(): Promise<void> {
  const here = path.dirname(fileURLToPath(import.meta.url));
  const webRoot = path.resolve(here, '../..');
  const repoRoot = path.resolve(webRoot, '..');
  const assetsDir = path.join(webRoot, 'dist/client');
  const binPath = path.join(repoRoot, 'build/e2e-desktop-hub');

  if (!fs.existsSync(path.join(assetsDir, 'assets/main.js'))) {
    throw new Error(`Built web assets missing at ${assetsDir}; run 'npm run build' in web/ first.`);
  }

  if (!fs.existsSync(binPath)) {
    fs.mkdirSync(path.dirname(binPath), { recursive: true });
    execFileSync('go', ['build', '-buildvcs=false', '-o', binPath, './hack/e2e/desktop-hub'], {
      cwd: repoRoot,
      stdio: 'inherit',
    });
  }

  const tmpDir = fs.mkdtempSync(path.join(os.tmpdir(), 'scion-desktops-e2e-'));
  const child = spawn(binPath, ['--web-assets-dir', assetsDir], {
    cwd: repoRoot,
    stdio: ['ignore', 'pipe', 'pipe'],
  });

  const ready = await new Promise<ReadyPayload>((resolve, reject) => {
    let stdoutBuf = '';
    let stderrBuf = '';
    const timer = setTimeout(() => {
      child.kill('SIGKILL');
      reject(new Error(`e2e-desktop-hub startup timed out. stderr:\n${stderrBuf}`));
    }, 30_000);

    child.stderr.on('data', (chunk: Buffer) => {
      stderrBuf += chunk.toString('utf8');
    });
    child.on('exit', (code) => {
      clearTimeout(timer);
      reject(new Error(`e2e-desktop-hub exited early (${String(code)}). stderr:\n${stderrBuf}`));
    });
    child.stdout.on('data', (chunk: Buffer) => {
      stdoutBuf += chunk.toString('utf8');
      const nl = stdoutBuf.indexOf('\n');
      if (nl >= 0) {
        const line = stdoutBuf.slice(0, nl).trim();
        clearTimeout(timer);
        try {
          resolve(JSON.parse(line) as ReadyPayload);
        } catch (err) {
          reject(new Error(`Invalid ready JSON: ${line} (${String(err)})`));
        }
      }
    });
  });

  const aliceStorageState = path.join(tmpDir, 'alice-state.json');
  const bobStorageState = path.join(tmpDir, 'bob-state.json');

  const aliceUserId = await signInAndSaveState(
    ready.hubUrl,
    ready.sessionSecret,
    ready.aliceEmail,
    'Alice Owner',
    'admin',
    aliceStorageState
  );
  const bobUserId = await signInAndSaveState(
    ready.hubUrl,
    ready.sessionSecret,
    ready.bobEmail,
    'Bob Participant',
    'member',
    bobStorageState
  );

  // Grant Alice and Bob membership on the eligible project so SEC-7 effective
  // project membership checks admit both (Hub admin role never bypasses SEC-7).
  const adminCtx = await request.newContext({
    baseURL: ready.hubUrl,
    extraHTTPHeaders: {
      Authorization: `Bearer ${ready.devToken}`,
      'Content-Type': 'application/json',
    },
  });
  try {
    const rolesRes = await adminCtx.get(
      `/api/v1/projects/${ready.eligibleProjectId}/members/assignable-roles`
    );
    if (!rolesRes.ok()) {
      throw new Error(`assignable-roles failed: ${rolesRes.status()} ${await rolesRes.text()}`);
    }
    const rolesBody = (await rolesRes.json()) as {
      items: Array<{ id: string; name: string }>;
    };
    const memberRole = rolesBody.items.find((r) => r.name === 'project-member');
    if (!memberRole) {
      throw new Error('project-member role not found in assignable-roles');
    }
    for (const [label, userId] of [
      ['Alice', aliceUserId],
      ['Bob', bobUserId],
    ] as const) {
      const addRes = await adminCtx.post(`/api/v1/projects/${ready.eligibleProjectId}/members`, {
        data: {
          principalType: 'user',
          principalId: userId,
          roleDefinitionId: memberRole.id,
        },
      });
      if (!addRes.ok()) {
        throw new Error(
          `add ${label} to eligible project failed: ${addRes.status()} ${await addRes.text()}`
        );
      }
    }
  } finally {
    await adminCtx.dispose();
  }

  const state: DesktopsE2EState = {
    pid: child.pid!,
    hubUrl: ready.hubUrl,
    controlUrl: ready.controlUrl,
    devToken: ready.devToken,
    eligibleProjectId: ready.eligibleProjectId,
    ineligibleProjectId: ready.ineligibleProjectId,
    desktopBrokerId: ready.desktopBrokerId,
    agentOnlyBrokerId: ready.agentOnlyBrokerId,
    aliceEmail: ready.aliceEmail,
    bobEmail: ready.bobEmail,
    aliceUserId,
    bobUserId,
    aliceStorageState,
    bobStorageState,
    tmpDir,
  };
  writeState(state);
}
