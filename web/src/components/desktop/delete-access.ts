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
 * Whether to show a desktop's Delete button. Only the desktop owner or a hub
 * admin may delete; the hub enforces this itself, so this only decides what
 * the UI shows. Fail-closed: an unknown user, unknown participant list or
 * unknown admin status hides the button.
 */

import { loadAdminStatus } from '../../client/admin-status.js';
import type { DesktopParticipant } from './types.js';

export function isDesktopOwner(
  userId: string | undefined,
  participants: DesktopParticipant[] | undefined
): boolean {
  if (!userId || !participants) return false;
  return participants.some(
    (p) => p.principal_id === userId && p.principal_kind === 'human' && p.role === 'owner'
  );
}

/** True when the signed-in user is a hub admin (not in "View as member" mode). */
export async function isHubAdmin(userId: string | undefined): Promise<boolean> {
  if (!userId) return false;
  const status = await loadAdminStatus(userId);
  return status?.isAdmin === true && status.viewAsMember !== true;
}
