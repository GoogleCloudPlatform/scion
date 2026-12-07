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
 * ptone/scion#10050; A1 preset picker, ptone/scion#10797).
 *
 * Registers the `chat` source kind (`sourceIdMode: 'none'`, generated typed-facts
 * field palette, `presetIds: ['chat.content_router']`) and its neutral
 * form-authoring preset pane (`<scion-chat-preset-form>`), gated on
 * `hub.chat_triggers`. No source card, entry points, or binding UI are
 * registered here (conversation bindings remain CLI/API-only).
 */

import { html } from 'lit';
import { CHAT_TRIGGERS_FLAG, isFeatureEnabled } from '../../../utils/feature-flags.js';
import {
  registerFormAuthoring,
  registerSourceKind,
  type SourceFieldPalette,
} from '../source-extensions.js';
import chatFieldPalette from './field-palette.json';
import { CHAT_PRESET_IDS, CHAT_SOURCE_KIND } from './types.js';

export { CHAT_PRESET_IDS, CHAT_SOURCE_KIND };

/**
 * Registers the `chat` trigger source kind and preset form authoring pane.
 * Idempotent: safe to re-invoke in tests after clearing registries.
 */
export function registerChatExtensions(): void {
  const palette: SourceFieldPalette = chatFieldPalette;

  registerSourceKind(CHAT_SOURCE_KIND, {
    label: 'Chat',
    sourceIdMode: 'none',
    defaultTypes: ['chat.message.text'],
    presetIds: CHAT_PRESET_IDS,
    fieldPalette: palette,
    supportsMessageHistory: true,
    isEnabled: () => isFeatureEnabled(CHAT_TRIGGERS_FLAG),
  });

  registerFormAuthoring(CHAT_SOURCE_KIND, {
    label: 'Preset',
    isEnabled: () => isFeatureEnabled(CHAT_TRIGGERS_FLAG),
    load: () => import('./chat-preset-form.js'),
    render: (ctx) => html`
      <scion-chat-preset-form
        .projectId=${ctx.projectId}
        .presetId=${ctx.presetId ?? ''}
        .initialForm=${ctx.initialForm}
        .onFormChange=${ctx.onChange}
      ></scion-chat-preset-form>
    `,
  });
}

registerChatExtensions();
