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

import { readState, STATE_FILE } from './state.js';

export default function globalTeardown(): void {
  if (!fs.existsSync(STATE_FILE)) return;
  try {
    const state = readState();
    if (state.pid > 0) {
      try {
        process.kill(state.pid, 'SIGTERM');
      } catch {
        // Process already exited.
      }
    }
    if (state.tmpDir && fs.existsSync(state.tmpDir)) {
      fs.rmSync(state.tmpDir, { recursive: true, force: true });
    }
  } finally {
    try {
      fs.rmSync(STATE_FILE, { force: true });
    } catch {
      // Ignore cleanup errors.
    }
  }
}
