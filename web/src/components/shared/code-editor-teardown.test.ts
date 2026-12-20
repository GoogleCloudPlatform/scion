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

import { afterEach, describe, expect, it, vi } from 'vitest';

import './code-editor.js';
import type { ScionCodeEditor } from './code-editor.js';

describe('ScionCodeEditor teardown lifecycle', () => {
  afterEach(() => {
    document.body.innerHTML = '';
    vi.restoreAllMocks();
  });

  it('does not mount an orphaned CodeMirror EditorView or leak selectionchange listeners when disconnected before init finishes', async () => {
    const first = document.createElement('scion-code-editor') as ScionCodeEditor;
    first.content = 'first document\n';
    document.body.appendChild(first);
    // Disconnect immediately while initEditor() is still awaiting dynamic imports.
    first.remove();

    // Let any in-flight dynamic imports and microtasks from the first editor finish.
    for (let i = 0; i < 10; i++) {
      await new Promise((r) => setTimeout(r, 10));
    }

    expect(first.shadowRoot?.querySelector('.cm-editor')).toBeNull();

    // Mount a second editor and change its selection/focus. If the first editor
    // leaked a document selectionchange listener on a detached ShadowRoot,
    // HappyDOM throws TypeError in ShadowRoot.activeElement (getRootNode).
    const second = document.createElement('scion-code-editor') as ScionCodeEditor;
    second.content = 'second document\n';
    document.body.appendChild(second);

    await vi.waitFor(() => {
      expect(second.shadowRoot?.querySelector('.cm-content')).not.toBeNull();
    });

    expect(() => {
      second.replaceRange(0, 0, '{>>comment<<}', 3, 10);
    }).not.toThrow();
    expect(second.getContent()).toBe('{>>comment<<}second document\n');
  });

  it('aborts an in-flight async initEditor() after updateComplete when disconnected before CodeMirror mounts', async () => {
    const first = document.createElement('scion-code-editor') as ScionCodeEditor;
    first.content = 'in-flight document\n';
    document.body.appendChild(first);
    // Allow connectedCallback's updateComplete continuation to enter initEditor().
    await first.updateComplete;
    first.remove();

    for (let i = 0; i < 10; i++) {
      await new Promise((r) => setTimeout(r, 10));
    }

    expect(first.shadowRoot?.querySelector('.cm-editor')).toBeNull();

    const second = document.createElement('scion-code-editor') as ScionCodeEditor;
    second.content = 'live document\n';
    document.body.appendChild(second);

    await vi.waitFor(() => {
      expect(second.shadowRoot?.querySelector('.cm-content')).not.toBeNull();
    });

    expect(() => {
      second.replaceRange(0, 0, '{++ok++}', 0, 8);
    }).not.toThrow();
    expect(second.getContent()).toBe('{++ok++}live document\n');
  });
});
