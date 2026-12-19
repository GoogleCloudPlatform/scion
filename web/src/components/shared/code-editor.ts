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
 * Code Editor Component
 *
 * Thin wrapper around CodeMirror 6 that provides syntax-highlighted editing.
 * The CodeMirror bundle is lazily loaded on first use.
 */

import { LitElement, html, css, nothing } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';
import { styleMap } from 'lit/directives/style-map.js';
import type { OutOfMarkEdit } from '../../utils/critic-unmarked.js';
// Type-only imports: erased at build time, so CodeMirror stays in its own
// lazily loaded chunk.
import type * as CMView from '@codemirror/view';
import type { EditorView } from '@codemirror/view';
import type * as CMState from '@codemirror/state';
import type { Compartment, Extension } from '@codemirror/state';
import type * as CMCommands from '@codemirror/commands';
import type * as CMLanguage from '@codemirror/language';
import type * as CMSearch from '@codemirror/search';
import type * as CMAutocomplete from '@codemirror/autocomplete';

// ────────────────────────────────────────────────────────────
// Language mode mapping
// ────────────────────────────────────────────────────────────

/** Map file extensions to CodeMirror language identifiers. */
const EXTENSION_LANGUAGE_MAP: Record<string, string> = {
  '.md': 'markdown',
  '.json': 'json',
  '.yaml': 'yaml',
  '.yml': 'yaml',
  '.toml': 'toml',
  '.sh': 'shell',
  '.bash': 'shell',
  '.zsh': 'shell',
  '.go': 'go',
  '.ts': 'typescript',
  '.tsx': 'typescript',
  '.js': 'javascript',
  '.jsx': 'javascript',
  '.mjs': 'javascript',
  '.cjs': 'javascript',
  '.py': 'python',
  '.rs': 'rust',
  '.html': 'html',
  '.htm': 'html',
  '.css': 'css',
  '.scss': 'css',
};

/** Determine the language mode from a file path. */
export function getLanguageFromPath(filePath: string): string {
  const ext = filePath.includes('.') ? '.' + filePath.split('.').pop()!.toLowerCase() : '';
  return EXTENSION_LANGUAGE_MAP[ext] || 'plaintext';
}

// ────────────────────────────────────────────────────────────
// Lazy-loaded CodeMirror setup
// ────────────────────────────────────────────────────────────

/** The CodeMirror modules loadCodeMirror resolves to. Types only. */
interface CMModules {
  view: typeof CMView;
  state: typeof CMState;
  commands: typeof CMCommands;
  language: typeof CMLanguage;
  search: typeof CMSearch;
  autocomplete: typeof CMAutocomplete;
}

let cmPromise: Promise<CMModules> | null = null;

async function loadCodeMirror(): Promise<CMModules> {
  if (!cmPromise) {
    cmPromise = (async () => {
      const [view, state, commands, language, search, autocomplete] = await Promise.all([
        import('@codemirror/view'),
        import('@codemirror/state'),
        import('@codemirror/commands'),
        import('@codemirror/language'),
        import('@codemirror/search'),
        import('@codemirror/autocomplete'),
      ]);
      return { view, state, commands, language, search, autocomplete };
    })();
  }
  return cmPromise;
}

/**
 * Language support per language id (the ids getLanguageFromPath returns).
 * Each entry is a dynamic import, so every language is its own lazily loaded
 * chunk (lang-<name>, see vite.config.ts) and opening a file fetches only
 * the language it needs.
 */
const LANGUAGE_LOADERS: Record<string, () => Promise<Extension>> = {
  javascript: async () => (await import('@codemirror/lang-javascript')).javascript({ jsx: true }),
  typescript: async () =>
    (await import('@codemirror/lang-javascript')).javascript({ jsx: true, typescript: true }),
  json: async () => (await import('@codemirror/lang-json')).json(),
  markdown: async () => (await import('@codemirror/lang-markdown')).markdown(),
  yaml: async () => (await import('@codemirror/lang-yaml')).yaml(),
  go: async () => (await import('@codemirror/lang-go')).go(),
  python: async () => (await import('@codemirror/lang-python')).python(),
  rust: async () => (await import('@codemirror/lang-rust')).rust(),
  html: async () => (await import('@codemirror/lang-html')).html(),
  css: async () => (await import('@codemirror/lang-css')).css(),
};

/**
 * The CodeMirror extension for a language id, matched case-insensitively
 * ('Go' and 'go' are the same). A language without support (plaintext,
 * shell, toml, ...) resolves to no extension without importing anything; a
 * failed import also resolves to no extension (plain text), so the editor
 * still works. Never rejects.
 */
export async function languageFor(language: string): Promise<Extension> {
  const id = language.toLowerCase();
  // Own keys only, so an id such as 'constructor' is not looked up on
  // Object.prototype.
  if (!Object.hasOwn(LANGUAGE_LOADERS, id)) return [];
  const load = LANGUAGE_LOADERS[id];
  try {
    return await load();
  } catch (err) {
    console.warn(`Failed to load ${language} syntax highlighting:`, err);
    return [];
  }
}

// ────────────────────────────────────────────────────────────
// Component
// ────────────────────────────────────────────────────────────

/** The part of a CodeMirror EditorView the selection methods use. */
interface SelectionView {
  state: {
    selection: { main: { from: number; to: number } };
    sliceDoc(from: number, to: number): string;
  };
  dispatch(spec: {
    changes: { from: number; to: number; insert: string };
    selection: { anchor: number; head: number };
    scrollIntoView: boolean;
  }): void;
  focus(): void;
}

@customElement('scion-code-editor')
export class ScionCodeEditor extends LitElement {
  /** Initial content to load into the editor. */
  @property({ type: String })
  content = '';

  /** Language mode for syntax highlighting (e.g. 'markdown', 'json'). */
  @property({ type: String })
  language = 'plaintext';

  /** Whether the editor is read-only. */
  @property({ type: Boolean })
  readonly = false;

  /** Out-of-mark edits to highlight and flag in the right margin (ptone/scion#7506). */
  @property({ attribute: false })
  outOfMarkEdits: OutOfMarkEdit[] = [];

  /** 0-based index of the active out-of-mark edit, or -1. */
  @property({ type: Number })
  activeOutOfMarkIndex = -1;

  @state() private loading = true;
  @state() private error: string | null = null;
  @state() private flagTops: Array<number | null> = [];
  @state() private openOomIndex: number | null = null;

  private editorView: EditorView | null = null;
  private contentInitialized = false;
  /** Holds the language extension, reconfigured once the language loads. */
  private languageCompartment: Compartment | null = null;
  /** Holds out-of-mark highlight decorations, reconfigured when edits change. */
  private highlightCompartment: Compartment | null = null;
  /** Cached CodeMirror view module for building decorations synchronously after load. */
  private cmViewMod: typeof CMView | null = null;
  /** Cached CaretWidget subclass for deletion-point decorations. */
  private caretWidgetCtor: (new (active: boolean) => CMView.WidgetType) | null = null;
  /** Scroll container (.cm-scroller) currently observed for flag alignment. */
  private scrollTarget: HTMLElement | null = null;
  /** Pending animation frame for post-scroll flag re-measurement. */
  private measureRaf: number | null = null;
  /** Bumped per language request; only the latest request may apply. */
  private languageRequest = 0;
  /** Bumped on each connect/disconnect/init so stale async inits never mount after teardown. */
  private initGeneration = 0;

  private readonly handleEditorScroll = (): void => {
    if (this.outOfMarkEdits.length > 0) {
      this.measureFlagTops();
    }
  };

  static override styles = css`
    :host {
      display: block;
      position: relative;
    }

    .editor-container {
      position: relative;
      border: 1px solid var(--scion-border, #e2e8f0);
      border-radius: var(--scion-radius, 0.5rem);
      overflow: hidden;
      min-height: 200px;
    }

    .editor-container.has-oom .cm-content {
      padding-right: 2.75rem;
    }

    .editor-container .cm-oom-span {
      background: var(--sl-color-danger-100, #fee2e2);
      border-bottom: 2px wavy var(--sl-color-danger-600, #dc2626);
      border-radius: var(--scion-radius-sm);
    }

    .editor-container .cm-oom-span-active {
      background: var(--sl-color-danger-200, #fecaca);
      outline: 2px solid var(--sl-color-danger-600, #dc2626);
    }

    .editor-container .cm-oom-caret {
      display: inline-block;
      width: 0;
      height: 1.1em;
      vertical-align: text-bottom;
      border-left: 2px solid var(--sl-color-danger-600, #dc2626);
      margin: 0 1px;
    }

    .editor-container .cm-oom-caret-active {
      border-left-width: 3px;
    }

    .oom-margin {
      position: absolute;
      top: 0;
      right: 0.35rem;
      bottom: 0;
      width: 2.25rem;
      pointer-events: none;
      z-index: 4;
    }

    .oom-flag {
      position: absolute;
      right: 0;
      pointer-events: auto;
      display: inline-flex;
      align-items: center;
      justify-content: center;
      min-width: 1.75rem;
      min-height: 1.75rem;
      padding: 0.2rem 0.35rem;
      border: 1px solid var(--sl-color-danger-300, #fca5a5);
      border-radius: var(--scion-radius-sm);
      background: var(--sl-color-danger-50, #fef2f2);
      color: var(--sl-color-danger-600, #dc2626);
      font: inherit;
      font-size: 0.75rem;
      font-weight: 600;
      line-height: 1;
      cursor: pointer;
    }

    .oom-flag:hover,
    .oom-flag.active {
      background: var(--sl-color-danger-600, #dc2626);
      border-color: var(--sl-color-danger-700, #b91c1c);
      color: var(--sl-color-neutral-0, #fff);
    }

    .oom-flag:focus-visible {
      outline: 2px solid var(--sl-color-danger-600, #dc2626);
      outline-offset: 2px;
    }

    @media (pointer: coarse) {
      .editor-container.has-oom .cm-content {
        padding-right: 3rem;
      }
      .oom-flag {
        min-width: 2rem;
        min-height: 2rem;
      }
    }

    sl-popup.oom-popup {
      z-index: 11;
    }

    .oom-card {
      display: flex;
      flex-direction: column;
      gap: 0.45rem;
      max-width: min(22rem, calc(100vw - 2rem));
      background: var(--scion-surface, #fff);
      color: var(--scion-text, #0f172a);
      border: 1px solid var(--sl-color-danger-300, #fca5a5);
      border-radius: calc(var(--scion-radius) * 0.9);
      box-shadow: var(--sl-shadow-medium, 0 4px 16px rgba(15, 23, 42, 0.16));
      padding: 0.55rem 0.75rem;
      font-size: 0.8125rem;
      line-height: 1.4;
    }

    .oom-card-title {
      display: flex;
      align-items: center;
      gap: 0.35rem;
      font-weight: 600;
      color: var(--sl-color-danger-700, #b91c1c);
      font-size: 0.75rem;
    }

    .oom-card-detail {
      font-family: var(--scion-font-mono, ui-monospace, monospace);
      font-size: 0.75rem;
      color: var(--scion-text-muted, #64748b);
      overflow-wrap: anywhere;
    }

    .oom-card-actions {
      display: flex;
      align-items: center;
      justify-content: flex-end;
      gap: 0.4rem;
    }

    .oom-revert-btn {
      display: inline-flex;
      align-items: center;
      gap: 0.3rem;
      padding: 0.25rem 0.6rem;
      border: 1px solid var(--sl-color-danger-600, #dc2626);
      border-radius: var(--scion-radius-sm);
      background: var(--sl-color-danger-600, #dc2626);
      color: var(--sl-color-neutral-0, #fff);
      font: inherit;
      font-size: 0.75rem;
      font-weight: 600;
      cursor: pointer;
    }

    .oom-revert-btn:hover {
      background: var(--sl-color-danger-700, #b91c1c);
      border-color: var(--sl-color-danger-700, #b91c1c);
    }

    .editor-container .cm-editor {
      height: 100%;
      min-height: 200px;
      max-height: calc(var(--scion-app-height, 100dvh) - 16rem);
      font-size: 0.875rem;
      font-family: var(
        --scion-font-mono,
        'SF Mono',
        'Fira Code',
        'Fira Mono',
        Menlo,
        Consolas,
        monospace
      );
    }

    /* 16px or more on a touch screen: iOS Safari zooms in on an editable
       area under 16px when it takes focus and keeps the zoom after the
       keyboard closes, which hides pinned chrome such as the artifact
       review toolbar. CodeMirror's own panel fields (search, replace, go
       to line) are 70% of the editor's size in its base theme
       (.cm-textfield), so they take the same floor; these selectors
       outrank the theme's scoped ones. */
    @media (pointer: coarse) {
      .editor-container .cm-editor {
        font-size: max(16px, 0.875rem);
      }
      .editor-container .cm-editor .cm-textfield,
      .editor-container .cm-editor .cm-panel input {
        font-size: max(16px, 70%);
      }
    }

    .editor-container .cm-editor.cm-focused {
      outline: none;
    }

    .editor-container .cm-scroller {
      overflow: auto;
    }

    .loading-state {
      display: flex;
      align-items: center;
      justify-content: center;
      padding: 3rem;
      color: var(--scion-text-muted, #64748b);
    }

    .loading-state sl-spinner {
      font-size: 1.5rem;
      margin-right: 0.75rem;
    }

    .error-state {
      padding: 1rem;
      color: var(--sl-color-danger-600, #dc2626);
      font-size: 0.875rem;
    }
  `;

  override connectedCallback(): void {
    super.connectedCallback();
    const generation = ++this.initGeneration;
    void this.updateComplete.then(() => {
      if (!this.isConnected || generation !== this.initGeneration) return;
      void this.initEditor();
    });
  }

  override disconnectedCallback(): void {
    super.disconnectedCallback();
    this.initGeneration++;
    this.languageRequest++;
    this.detachScrollListener();
    if (this.editorView) {
      this.editorView.destroy();
      this.editorView = null;
    }
  }

  private detachScrollListener(): void {
    if (this.scrollTarget) {
      this.scrollTarget.removeEventListener('scroll', this.handleEditorScroll);
      this.scrollTarget = null;
    }
    if (this.measureRaf !== null) {
      cancelAnimationFrame(this.measureRaf);
      this.measureRaf = null;
    }
  }

  private scheduleMeasureFlagTops(): void {
    if (this.measureRaf !== null) return;
    this.measureRaf = requestAnimationFrame(() => {
      this.measureRaf = null;
      this.measureFlagTops();
    });
  }

  override updated(changed: Map<string, unknown>): void {
    // If content changes externally after initialization (e.g. file reload),
    // replace the editor content.
    if (changed.has('content') && this.editorView && this.contentInitialized) {
      const currentContent = this.editorView.state.doc.toString();
      if (currentContent !== this.content) {
        this.editorView.dispatch({
          changes: { from: 0, to: currentContent.length, insert: this.content },
        });
      }
    }
    if (changed.has('language') && !changed.has('readonly') && this.editorView) {
      void this.applyLanguage(languageFor(this.language));
    }
    if (changed.has('readonly') && this.editorView) {
      this.editorView.dispatch({
        effects: (this.editorView.state.facet as unknown) ? [] : [], // readOnly is set via reconfigure
      });
      // Rebuild the editor if readonly changes — simpler than dynamic reconfiguration
      void this.initEditor();
    }
    if (changed.has('outOfMarkEdits') || changed.has('activeOutOfMarkIndex')) {
      if (this.openOomIndex !== null && this.openOomIndex >= this.outOfMarkEdits.length) {
        this.openOomIndex = null;
      }
      this.syncOutOfMarkDecorations();
    }
    if (this.openOomIndex !== null) {
      const popup = this.shadowRoot?.querySelector('sl-popup.oom-popup') as
        | (HTMLElement & { anchor?: Element | string })
        | null;
      const anchor = this.shadowRoot?.querySelector(
        `.oom-flag[data-flag-index="${this.openOomIndex}"]`
      );
      if (popup && anchor && popup.anchor !== anchor) {
        popup.anchor = anchor;
      }
    }
  }

  /**
   * The current selection as offsets into the content, with its text, or
   * null before the editor has loaded.
   */
  getSelection(): { from: number; to: number; text: string } | null {
    const view = this.editorView as SelectionView | null;
    if (!view) return null;
    const { from, to } = view.state.selection.main;
    return { from, to, text: view.state.sliceDoc(from, to) };
  }

  /**
   * Replaces the content between from and to with insert, then selects
   * [selectFrom, selectTo) of the result (offsets into the new content)
   * and focuses the editor. A content-changed event follows as for typing.
   */
  replaceRange(
    from: number,
    to: number,
    insert: string,
    selectFrom: number,
    selectTo: number
  ): void {
    const view = this.editorView as SelectionView | null;
    if (!view) return;
    view.dispatch({
      changes: { from, to, insert },
      selection: { anchor: selectFrom, head: selectTo },
      scrollIntoView: true,
    });
    view.focus();
  }

  /** Get the current editor content. */
  getContent(): string {
    return this.editorView?.state.doc.toString() ?? this.content;
  }

  /** Selects and scrolls [from, to] into view (ptone/scion#7506). */
  revealRange(from: number, to: number, openIndex?: number): void {
    if (openIndex !== undefined && openIndex >= 0 && openIndex < this.outOfMarkEdits.length) {
      this.openOomIndex = openIndex;
    }
    const view = this.editorView;
    if (!view) return;
    const len = view.state.doc.length;
    const a = Math.max(0, Math.min(from, len));
    const b = Math.max(a, Math.min(to, len));
    view.dispatch({
      selection: { anchor: a, head: b },
      scrollIntoView: true,
    });
    view.focus();
    this.measureFlagTops();
    this.scheduleMeasureFlagTops();
  }

  private getCaretWidgetCtor(cmView: typeof CMView): new (active: boolean) => CMView.WidgetType {
    if (!this.caretWidgetCtor) {
      this.caretWidgetCtor = class CaretWidget extends cmView.WidgetType {
        constructor(private readonly active: boolean) {
          super();
        }
        override eq(other: CMView.WidgetType): boolean {
          return other instanceof CaretWidget && other.active === this.active;
        }
        override toDOM(): HTMLElement {
          const el = document.createElement('span');
          el.className = this.active ? 'cm-oom-caret cm-oom-caret-active' : 'cm-oom-caret';
          el.setAttribute('aria-hidden', 'true');
          return el;
        }
      };
    }
    return this.caretWidgetCtor;
  }

  private buildOutOfMarkExtension(): Extension {
    const cmView = this.cmViewMod;
    const view = this.editorView;
    if (!cmView || !view || this.outOfMarkEdits.length === 0) return [];
    const CaretWidget = this.getCaretWidgetCtor(cmView);
    const docLen = view.state.doc.length;
    const ranges: CMState.Range<CMView.Decoration>[] = [];
    this.outOfMarkEdits.forEach((edit, idx) => {
      const from = Math.max(0, Math.min(edit.sourceFrom, docLen));
      const to = Math.max(from, Math.min(edit.sourceTo, docLen));
      const active = idx === this.activeOutOfMarkIndex;
      if (to > from) {
        ranges.push(
          cmView.Decoration.mark({
            class: active ? 'cm-oom-span cm-oom-span-active' : 'cm-oom-span',
          }).range(from, to)
        );
      } else {
        ranges.push(
          cmView.Decoration.widget({ widget: new CaretWidget(active), side: 0 }).range(from)
        );
      }
    });
    const decoSet = cmView.Decoration.set(ranges, true);
    return cmView.EditorView.decorations.of(decoSet);
  }

  private syncOutOfMarkDecorations(): void {
    if (this.editorView && this.highlightCompartment) {
      this.editorView.dispatch({
        effects: this.highlightCompartment.reconfigure(this.buildOutOfMarkExtension()),
      });
    }
    this.measureFlagTops();
  }

  private measureFlagTops(): void {
    const count = this.outOfMarkEdits.length;
    if (count === 0) {
      if (this.flagTops.length > 0) this.flagTops = [];
      return;
    }
    const view = this.editorView;
    const containerRect = this.shadowRoot
      ?.querySelector('.editor-container')
      ?.getBoundingClientRect();
    const scroller = view?.scrollDOM ?? null;
    const scrollerRect = scroller?.getBoundingClientRect();
    const scrollerOffset =
      containerRect && scrollerRect && scrollerRect.height > 0 && containerRect.height > 0
        ? scrollerRect.top - containerRect.top
        : 0;
    const viewportHeight = scroller?.clientHeight || containerRect?.height || 0;
    const scrollTop = scroller?.scrollTop ?? 0;

    const tops: Array<number | null> = [];
    let prevBottom = -Infinity;
    for (let i = 0; i < count; i++) {
      const edit = this.outOfMarkEdits[i];
      let y: number | null = i * 32 + 8;
      if (view) {
        try {
          const pos = Math.max(0, Math.min(edit.sourceFrom, view.state.doc.length));
          const block = view.lineBlockAt(pos);
          if (block.top > 0 || block.height > 0 || scrollTop > 0) {
            const rawY = Math.round(scrollerOffset + block.top - scrollTop + 4);
            const aboveViewport = rawY + 28 < scrollerOffset;
            const belowViewport = viewportHeight > 0 && rawY > scrollerOffset + viewportHeight;
            if (aboveViewport || belowViewport) {
              y = null;
            } else {
              const minY = Math.round(scrollerOffset + 4);
              const maxY =
                viewportHeight > 0
                  ? Math.max(minY, Math.round(scrollerOffset + viewportHeight - 32))
                  : Infinity;
              y = Math.min(Math.max(minY, rawY), maxY);
            }
          }
        } catch {
          // Keep fallback y in headless environments.
        }
      }
      if (y !== null) {
        if (y < prevBottom + 4) y = prevBottom + 4;
        if (viewportHeight > 0 && y > scrollerOffset + viewportHeight - 4) {
          y = null;
        } else {
          prevBottom = y + 28;
        }
      }
      tops.push(y);
    }
    if (tops.length !== this.flagTops.length || tops.some((v, idx) => v !== this.flagTops[idx])) {
      this.flagTops = tops;
    }
  }

  private onFlagClick(index: number): void {
    this.openOomIndex = this.openOomIndex === index ? null : index;
    this.dispatchEvent(
      new CustomEvent('review-select-unmarked', {
        detail: { index },
        bubbles: true,
        composed: true,
      })
    );
    const edit = this.outOfMarkEdits[index];
    if (this.openOomIndex !== null && edit) {
      this.revealRange(edit.sourceFrom, edit.sourceTo);
    }
  }

  private onRevertFlag(index: number): void {
    const edit = this.outOfMarkEdits[index];
    if (!edit) return;
    this.openOomIndex = null;
    this.dispatchEvent(
      new CustomEvent('review-revert-unmarked', {
        detail: { edit, index },
        bubbles: true,
        composed: true,
      })
    );
  }

  private oomSummary(edit: OutOfMarkEdit): { title: string; detail: string } {
    const clip = (s: string): string => {
      const oneLine = s.replace(/\n/g, '↵');
      return oneLine.length > 48 ? `${oneLine.slice(0, 47)}…` : oneLine;
    };
    if (edit.kind === 'deleted') {
      return {
        title: `Deleted text outside marks (line ${edit.line})`,
        detail: `Removed: "${clip(edit.expected)}"`,
      };
    }
    if (edit.kind === 'inserted') {
      return {
        title: `Added text outside marks (line ${edit.line})`,
        detail: `Added: "${clip(edit.actual)}"`,
      };
    }
    return {
      title: `Changed text outside marks (line ${edit.line})`,
      detail: `"${clip(edit.expected)}" → "${clip(edit.actual)}"`,
    };
  }

  /**
   * Puts a requested language extension into the editor once it has loaded.
   * Only the latest request applies: a slower earlier import (the language
   * changed meanwhile, or the editor was rebuilt or removed) is dropped.
   */
  private async applyLanguage(extension: Promise<Extension>): Promise<void> {
    const request = ++this.languageRequest;
    const view = this.editorView;
    const ext = await extension;
    if (request !== this.languageRequest || !view || view !== this.editorView) return;
    if (!this.languageCompartment) return;
    view.dispatch({ effects: this.languageCompartment.reconfigure(ext) });
  }

  private async initEditor(): Promise<void> {
    if (!this.isConnected) return;
    const generation = ++this.initGeneration;
    this.loading = true;
    this.error = null;
    // Start the language chunk download alongside the editor core; the
    // editor shows plain text until it arrives.
    const language = this.language;
    const languageReady = languageFor(language);

    try {
      const cm = await loadCodeMirror();
      if (!this.isConnected || generation !== this.initGeneration) return;
      const {
        EditorView,
        keymap,
        lineNumbers,
        highlightActiveLine,
        highlightActiveLineGutter,
        drawSelection,
        rectangularSelection,
        highlightSpecialChars,
        dropCursor,
      } = cm.view;
      const { EditorState, Compartment } = cm.state;
      const { defaultKeymap, history, historyKeymap, indentWithTab } = cm.commands;
      const {
        syntaxHighlighting,
        defaultHighlightStyle,
        indentOnInput,
        bracketMatching,
        foldGutter,
        foldKeymap,
      } = cm.language;
      const { searchKeymap, highlightSelectionMatches } = cm.search;
      const { autocompletion, completionKeymap, closeBrackets, closeBracketsKeymap } =
        cm.autocomplete;

      // Detect dark mode from document theme or system preference
      const isDark =
        document.documentElement.getAttribute('data-theme') === 'dark' ||
        document.documentElement.classList.contains('sl-theme-dark') ||
        document.documentElement.classList.contains('dark') ||
        (!document.documentElement.getAttribute('data-theme') &&
          window.matchMedia('(prefers-color-scheme: dark)').matches);

      // Build a dark-mode-aware highlight style
      const { HighlightStyle } = cm.language;
      const { tags } = await import('@lezer/highlight');
      if (!this.isConnected || generation !== this.initGeneration) return;

      const darkHighlightStyle = HighlightStyle.define([
        { tag: tags.keyword, color: '#c678dd' },
        { tag: [tags.name, tags.deleted, tags.character, tags.macroName], color: '#e06c75' },
        { tag: [tags.propertyName], color: '#61afef' },
        { tag: [tags.function(tags.variableName), tags.labelName], color: '#61afef' },
        { tag: [tags.color, tags.constant(tags.name), tags.standard(tags.name)], color: '#d19a66' },
        { tag: [tags.definition(tags.name), tags.separator], color: '#abb2bf' },
        {
          tag: [
            tags.typeName,
            tags.className,
            tags.number,
            tags.changed,
            tags.annotation,
            tags.modifier,
            tags.self,
            tags.namespace,
          ],
          color: '#e5c07b',
        },
        {
          tag: [
            tags.operator,
            tags.operatorKeyword,
            tags.url,
            tags.escape,
            tags.regexp,
            tags.special(tags.string),
          ],
          color: '#56b6c2',
        },
        { tag: [tags.meta, tags.comment], color: '#7f848e' },
        { tag: tags.strong, fontWeight: 'bold' },
        { tag: tags.emphasis, fontStyle: 'italic' },
        { tag: tags.strikethrough, textDecoration: 'line-through' },
        { tag: tags.link, color: '#61afef', textDecoration: 'underline' },
        { tag: tags.heading, fontWeight: 'bold', color: '#e06c75' },
        { tag: [tags.atom, tags.bool, tags.special(tags.variableName)], color: '#d19a66' },
        { tag: [tags.processingInstruction, tags.string, tags.inserted], color: '#98c379' },
        { tag: tags.invalid, color: '#ffffff', backgroundColor: '#e06c75' },
      ]);

      // Load language support
      const extensions = [
        lineNumbers(),
        highlightActiveLineGutter(),
        highlightSpecialChars(),
        history(),
        foldGutter(),
        drawSelection(),
        dropCursor(),
        EditorState.allowMultipleSelections.of(true),
        indentOnInput(),
        syntaxHighlighting(isDark ? darkHighlightStyle : defaultHighlightStyle, { fallback: true }),
        bracketMatching(),
        closeBrackets(),
        autocompletion(),
        rectangularSelection(),
        highlightActiveLine(),
        highlightSelectionMatches(),
        keymap.of([
          ...closeBracketsKeymap,
          ...defaultKeymap,
          ...searchKeymap,
          ...historyKeymap,
          ...foldKeymap,
          ...completionKeymap,
          indentWithTab,
        ]),
        EditorView.lineWrapping,
        // Theme: match our design system colors
        EditorView.theme({
          '&': {
            backgroundColor: 'var(--scion-surface, #ffffff)',
            color: 'var(--scion-text, #1e293b)',
          },
          '.cm-gutters': {
            backgroundColor: 'var(--scion-bg-subtle, #f8fafc)',
            color: 'var(--scion-text-muted, #64748b)',
            borderRight: '1px solid var(--scion-border, #e2e8f0)',
          },
          '.cm-activeLineGutter': {
            backgroundColor: isDark
              ? 'rgba(255, 255, 255, 0.05)'
              : 'var(--sl-color-primary-50, #eff6ff)',
          },
          '.cm-activeLine': {
            backgroundColor: isDark
              ? 'rgba(255, 255, 255, 0.05)'
              : 'var(--sl-color-primary-50, #eff6ff)',
          },
          '&.cm-focused .cm-cursor': {
            borderLeftColor: isDark
              ? 'var(--sl-color-primary-400, #60a5fa)'
              : 'var(--sl-color-primary-600, #2563eb)',
          },
          '&.cm-focused .cm-selectionBackground, ::selection': {
            backgroundColor: isDark
              ? 'rgba(97, 175, 239, 0.25)'
              : 'var(--sl-color-primary-100, #dbeafe)',
          },
          '.cm-selectionMatch': {
            backgroundColor: isDark
              ? 'rgba(229, 192, 123, 0.2)'
              : 'var(--sl-color-warning-100, #fef3c7)',
          },
          '.cm-matchingBracket': isDark
            ? { backgroundColor: 'rgba(97, 175, 239, 0.3)', color: '#ffffff !important' }
            : {},
        }),
      ];

      // Language support arrives through the compartment once loaded.
      const languageCompartment = new Compartment();
      extensions.push(languageCompartment.of([]));

      // Out-of-mark edit highlights (ptone/scion#7506).
      const highlightCompartment = new Compartment();
      extensions.push(highlightCompartment.of([]));

      // Read-only mode
      if (this.readonly) {
        extensions.push(EditorState.readOnly.of(true));
        extensions.push(EditorView.editable.of(false));
      }

      // Change listener: dispatch content-changed event and re-align flags on layout/viewport updates
      extensions.push(
        EditorView.updateListener.of(
          (update: {
            docChanged: boolean;
            geometryChanged: boolean;
            viewportChanged: boolean;
            state: { doc: { toString(): string } };
          }) => {
            if (update.docChanged) {
              this.dispatchEvent(
                new CustomEvent('content-changed', {
                  detail: { content: update.state.doc.toString() },
                  bubbles: true,
                  composed: true,
                })
              );
            }
            if (
              this.outOfMarkEdits.length > 0 &&
              (update.geometryChanged || update.viewportChanged)
            ) {
              this.measureFlagTops();
            }
          }
        )
      );

      // Destroy previous editor if exists
      this.detachScrollListener();
      if (this.editorView) {
        this.editorView.destroy();
        this.editorView = null;
      }

      const container = this.shadowRoot?.querySelector('.editor-mount');
      if (!container || !this.isConnected || generation !== this.initGeneration) return;

      // Clear mount point
      container.replaceChildren();

      this.editorView = new EditorView({
        state: EditorState.create({
          doc: this.content,
          extensions,
        }),
        parent: container,
      });
      this.scrollTarget = this.editorView.scrollDOM;
      this.scrollTarget.addEventListener('scroll', this.handleEditorScroll, { passive: true });
      this.languageCompartment = languageCompartment;
      this.highlightCompartment = highlightCompartment;
      this.cmViewMod = cm.view;

      this.contentInitialized = true;
      this.syncOutOfMarkDecorations();
      void this.applyLanguage(
        language === this.language ? languageReady : languageFor(this.language)
      );
    } catch (err) {
      if (!this.isConnected || generation !== this.initGeneration) return;
      console.error('Failed to initialize code editor:', err);
      this.error = 'Failed to load editor';
    } finally {
      if (generation === this.initGeneration) {
        this.loading = false;
      }
    }
  }

  override render() {
    if (this.error) {
      return html`<div class="error-state">${this.error}</div>`;
    }

    const hasOom = this.outOfMarkEdits.length > 0;
    const openEdit =
      this.openOomIndex !== null ? (this.outOfMarkEdits[this.openOomIndex] ?? null) : null;
    const openFlagVisible =
      this.openOomIndex !== null &&
      (this.openOomIndex >= this.flagTops.length || this.flagTops[this.openOomIndex] !== null);
    const openFlagAnchor =
      this.openOomIndex !== null && openFlagVisible
        ? this.renderRoot.querySelector(`.oom-flag[data-flag-index="${this.openOomIndex}"]`)
        : null;
    const openSummary = openEdit ? this.oomSummary(openEdit) : null;

    return html`
      <div class="editor-container ${hasOom ? 'has-oom' : ''}">
        ${this.loading
          ? html`
              <div class="loading-state">
                <sl-spinner></sl-spinner>
                Loading editor...
              </div>
            `
          : ''}
        <div class="editor-mount" style="${this.loading ? 'display:none' : ''}"></div>
        ${hasOom
          ? html`<div class="oom-margin" role="region" aria-label="Out-of-mark edit flags">
              ${this.outOfMarkEdits.map((edit, idx) => {
                const top = idx < this.flagTops.length ? this.flagTops[idx] : idx * 32 + 8;
                if (top === null) return nothing;
                const active = idx === this.activeOutOfMarkIndex;
                return html`<button
                  type="button"
                  class="oom-flag ${active ? 'active' : ''}"
                  data-flag-index=${idx}
                  style=${styleMap({ top: `${top}px` })}
                  aria-label=${`Out-of-mark edit ${idx + 1} of ${this.outOfMarkEdits.length} on line ${edit.line}`}
                  aria-current=${active ? 'location' : nothing}
                  @click=${(): void => this.onFlagClick(idx)}
                >
                  <sl-icon name="flag-fill" aria-hidden="true"></sl-icon>
                </button>`;
              })}
            </div>`
          : nothing}
      </div>
      ${openEdit && openSummary && openFlagVisible
        ? html`<sl-popup
            class="oom-popup"
            active
            placement="left-start"
            distance="6"
            flip
            shift
            .anchor=${openFlagAnchor ?? undefined}
          >
            <div class="oom-card" role="dialog" aria-label="Out-of-mark edit">
              <div class="oom-card-title">
                <sl-icon name="flag-fill" aria-hidden="true"></sl-icon>
                ${openSummary.title}
              </div>
              <div class="oom-card-detail">${openSummary.detail}</div>
              <div class="oom-card-actions">
                <button
                  type="button"
                  class="oom-revert-btn"
                  @click=${(): void => this.onRevertFlag(this.openOomIndex!)}
                >
                  <sl-icon name="arrow-counterclockwise" aria-hidden="true"></sl-icon>
                  Revert
                </button>
              </div>
            </div>
          </sl-popup>`
        : nothing}
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-code-editor': ScionCodeEditor;
  }
}
