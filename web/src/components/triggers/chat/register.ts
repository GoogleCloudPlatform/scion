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
 * Conversation chat source provider registration for Project Triggers (R4-3,
 * ptone/scion#10050).
 *
 * Registers ONLY the `chat` source kind with its generated typed-facts field
 * palette, gated on `hub.chat_triggers`. No source card, form pane, entry
 * points, or binding UI are registered here (conversation bindings remain
 * CLI/API-only).
 */

import { CHAT_TRIGGERS_FLAG, isFeatureEnabled } from '../../../utils/feature-flags.js';
import { registerSourceKind, type SourceFieldPalette } from '../source-extensions.js';
import chatFieldPalette from './field-palette.json';

export const CHAT_SOURCE_KIND = 'chat';

/**
 * Registers the `chat` trigger source kind.
 * Idempotent: safe to re-invoke in tests after clearing registries.
 */
export function registerChatExtensions(): void {
  const palette: SourceFieldPalette = chatFieldPalette;

  registerSourceKind(CHAT_SOURCE_KIND, {
    label: 'Chat',
    sourceIdMode: 'none',
    fieldPalette: palette,
    isEnabled: () => isFeatureEnabled(CHAT_TRIGGERS_FLAG),
  });
}

registerChatExtensions();
