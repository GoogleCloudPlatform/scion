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

import { afterEach, beforeAll, describe, expect, it, vi } from 'vitest';
import type { Agent } from '../../shared/types.js';
import type {
  MentionMember,
  ScionMentionAutocomplete,
} from '../shared/chat/mention-autocomplete.js';
import type { ScionReviewNoteDialog } from './review-note-dialog.js';

describe('scion-review-note-dialog @mention autocomplete', () => {
  beforeAll(async () => {
    await import('./review-note-dialog.js');
  });

  afterEach(() => {
    document.body.innerHTML = '';
  });

  const sampleAgents: Agent[] = [
    {
      id: 'a-1',
      slug: 'review-bot',
      name: 'Review Bot',
      projectId: 'p-1',
      phase: 'running',
    } as Agent,
  ];

  const sampleMembers: MentionMember[] = [
    {
      id: 'u-1',
      name: 'Alice Reader',
      email: 'alice@example.com',
      kind: 'user',
    },
  ];

  it('gives autocomplete keydown priority over Enter (save) and Escape (cancel)', async () => {
    const dlg = document.createElement('scion-review-note-dialog') as ScionReviewNoteDialog;
    dlg.mentionsEnabled = true;
    dlg.agents = sampleAgents;
    dlg.members = sampleMembers;
    document.body.appendChild(dlg);
    await dlg.updateComplete;

    let resolved: string | null | undefined;
    const promise = dlg.ask({ number: 0, note: '', quote: '', context: '' }).then((v) => {
      resolved = v;
    });
    await dlg.updateComplete;

    const ta = dlg.shadowRoot!.querySelector('textarea')!;
    let ac!: ScionMentionAutocomplete;
    await vi.waitFor(() => {
      const el = dlg.shadowRoot!.querySelector(
        'scion-mention-autocomplete'
      ) as ScionMentionAutocomplete | null;
      expect(el).toBeTruthy();
      ac = el!;
    });
    expect(ac.placement).toBe('auto');

    // Type "@rev" to open autocomplete dropdown.
    ta.value = 'Check @rev';
    ta.setSelectionRange(ta.value.length, ta.value.length);
    ta.dispatchEvent(new Event('input', { bubbles: true }));
    await ac.updateComplete;
    expect(ac.active).toBe(true);

    // Dropdown uses fixed positioning in placement="auto" so <sl-dialog> cannot clip it.
    const dropdown = ac.shadowRoot!.querySelector<HTMLElement>('.dropdown');
    expect(dropdown).toBeTruthy();
    expect(dropdown!.style.position).toBe('fixed');

    // Press Enter: accepts @review-bot and does NOT save/close the dialog.
    ta.dispatchEvent(
      new KeyboardEvent('keydown', { key: 'Enter', bubbles: true, cancelable: true })
    );
    await dlg.updateComplete;
    await ac.updateComplete;
    expect(resolved).toBeUndefined();
    expect(ta.value).toBe('Check @review-bot ');
    expect(ac.active).toBe(false);

    // Re-open autocomplete with "@ali" and press Escape: dismisses dropdown, keeps dialog open.
    ta.value = 'Check @review-bot @ali';
    ta.setSelectionRange(ta.value.length, ta.value.length);
    ta.dispatchEvent(new Event('input', { bubbles: true }));
    await ac.updateComplete;
    expect(ac.active).toBe(true);

    ta.dispatchEvent(
      new KeyboardEvent('keydown', { key: 'Escape', bubbles: true, cancelable: true })
    );
    await dlg.updateComplete;
    await ac.updateComplete;
    expect(resolved).toBeUndefined();
    expect(ac.active).toBe(false);

    // Now Enter with dropdown closed saves the note.
    ta.dispatchEvent(
      new KeyboardEvent('keydown', { key: 'Enter', bubbles: true, cancelable: true })
    );
    await promise;
    expect(resolved).toBe('Check @review-bot @ali');
  });

  it('omits autocomplete when mentionsEnabled is false', async () => {
    const dlg = document.createElement('scion-review-note-dialog') as ScionReviewNoteDialog;
    dlg.mentionsEnabled = false;
    document.body.appendChild(dlg);
    await dlg.updateComplete;
    expect(dlg.shadowRoot!.querySelector('scion-mention-autocomplete')).toBeNull();
  });

  it('refreshes open trigger when async members arrive and keeps Escape-dismissed trigger closed', async () => {
    const dlg = document.createElement('scion-review-note-dialog') as ScionReviewNoteDialog;
    dlg.mentionsEnabled = true;
    dlg.agents = [];
    dlg.members = [];
    document.body.appendChild(dlg);
    await dlg.updateComplete;

    void dlg.ask({ number: 0, note: '', quote: '', context: '' });
    await dlg.updateComplete;

    const ta = dlg.shadowRoot!.querySelector('textarea')!;
    let ac!: ScionMentionAutocomplete;
    await vi.waitFor(() => {
      const el = dlg.shadowRoot!.querySelector(
        'scion-mention-autocomplete'
      ) as ScionMentionAutocomplete | null;
      expect(el).toBeTruthy();
      ac = el!;
    });

    // Type "@zoe" before Zoe has been loaded into members.
    ta.value = 'Looping in @zoe';
    ta.setSelectionRange(ta.value.length, ta.value.length);
    ta.dispatchEvent(new Event('input', { bubbles: true }));
    await ac.updateComplete;
    expect(ac.active).toBe(false);

    // Async search resolves and updates dlg.members without another input event.
    dlg.members = [
      {
        id: 'u-zoe',
        name: 'Zoe Invited',
        email: 'zoe@example.com',
        kind: 'user',
      },
    ];
    await dlg.updateComplete;
    await ac.updateComplete;
    expect(ac.active).toBe(true);

    // Pressing Enter accepts @zoe-invited.
    ta.dispatchEvent(
      new KeyboardEvent('keydown', { key: 'Enter', bubbles: true, cancelable: true })
    );
    await dlg.updateComplete;
    await ac.updateComplete;
    expect(ta.value).toBe('Looping in @zoe-invited ');
    expect(ac.active).toBe(false);

    // Re-trigger "@zoe", dismiss with Escape, then push a new members array:
    // the explicitly dismissed trigger must stay closed.
    ta.value = 'Ping @zoe';
    ta.setSelectionRange(ta.value.length, ta.value.length);
    ta.dispatchEvent(new Event('input', { bubbles: true }));
    await ac.updateComplete;
    expect(ac.active).toBe(true);

    ta.dispatchEvent(
      new KeyboardEvent('keydown', { key: 'Escape', bubbles: true, cancelable: true })
    );
    await ac.updateComplete;
    expect(ac.active).toBe(false);

    dlg.members = [
      ...dlg.members,
      { id: 'u-extra', name: 'Zoe Extra', email: 'zoe2@example.com', kind: 'user' },
    ];
    await dlg.updateComplete;
    await ac.updateComplete;
    expect(ac.active).toBe(false);
  });

  it('stops Escape propagation so sl-dialog does not close when dismissing autocomplete', async () => {
    const dlg = document.createElement('scion-review-note-dialog') as ScionReviewNoteDialog;
    dlg.mentionsEnabled = true;
    dlg.agents = sampleAgents;
    dlg.members = sampleMembers;
    document.body.appendChild(dlg);
    await dlg.updateComplete;

    void dlg.ask({ number: 0, note: '', quote: '', context: '' });
    await dlg.updateComplete;

    const slDialog = dlg.shadowRoot!.querySelector('sl-dialog')!;
    let dialogSawEscape = false;
    slDialog.addEventListener('keydown', (e: Event) => {
      if ((e as KeyboardEvent).key === 'Escape') {
        dialogSawEscape = true;
      }
    });

    const ta = dlg.shadowRoot!.querySelector('textarea')!;
    let ac!: ScionMentionAutocomplete;
    await vi.waitFor(() => {
      const el = dlg.shadowRoot!.querySelector(
        'scion-mention-autocomplete'
      ) as ScionMentionAutocomplete | null;
      expect(el).toBeTruthy();
      ac = el!;
    });

    ta.value = 'Check @rev';
    ta.setSelectionRange(ta.value.length, ta.value.length);
    ta.dispatchEvent(new Event('input', { bubbles: true }));
    await ac.updateComplete;
    expect(ac.active).toBe(true);

    ta.dispatchEvent(
      new KeyboardEvent('keydown', { key: 'Escape', bubbles: true, cancelable: true })
    );
    await ac.updateComplete;
    expect(ac.active).toBe(false);
    expect(dialogSawEscape).toBe(false);
  });
});
