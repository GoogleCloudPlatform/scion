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

import * as fs from 'node:fs';
import * as os from 'node:os';
import * as path from 'node:path';

export interface DesktopsE2EState {
  pid: number;
  hubUrl: string;
  controlUrl: string;
  devToken: string;
  eligibleProjectId: string;
  ineligibleProjectId: string;
  desktopBrokerId: string;
  agentOnlyBrokerId: string;
  aliceEmail: string;
  bobEmail: string;
  aliceUserId: string;
  bobUserId: string;
  aliceStorageState: string;
  bobStorageState: string;
  tmpDir: string;
}

export const STATE_FILE = path.join(os.tmpdir(), 'scion-e2e-desktops-state.json');

export function writeState(state: DesktopsE2EState): void {
  fs.writeFileSync(STATE_FILE, JSON.stringify(state, null, 2), { mode: 0o600 });
}

export function readState(): DesktopsE2EState {
  return JSON.parse(fs.readFileSync(STATE_FILE, 'utf8')) as DesktopsE2EState;
}
