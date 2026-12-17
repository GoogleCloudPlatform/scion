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
 * Single-flight lazy loader for the HTML artifact review panel and iframe
 * bridge. Mirrors review-editor-loader.ts so artifact-detail.ts keeps
 * artifact-review/* (and Milkdown) out of its static closure and type graph.
 */

export type HTMLReviewThemeChoice = 'system' | 'light' | 'dark';
export type HTMLHighlightStyle = 'durable' | 'local' | 'untagged';

export interface HTMLHighlightRect {
  x: number;
  y: number;
  width: number;
  height: number;
}

export interface HTMLSelectionPoint {
  x: number;
  y: number;
}

export interface HTMLSelectionEvent {
  selectionKind: 'element';
  file: string;
  tag: string;
  excerpt: string;
  rects: HTMLHighlightRect[];
  elementPath?: number[] | undefined;
  point?: HTMLSelectionPoint | undefined;
  nearestTag?: string | undefined;
  nearestTagExcerpt?: string | undefined;
}

export interface HTMLTextSelectionEvent {
  cleared?: boolean | undefined;
  tooLong?: boolean | undefined;
  multiBlock?: boolean | undefined;
  scalarLength?: number | undefined;
  file?: string | undefined;
  elementPath?: number[] | undefined;
  quote?: string | undefined;
  prefix?: string | undefined;
  suffix?: string | undefined;
  startOffset?: number | undefined;
  endOffset?: number | undefined;
  nearestTag?: string | undefined;
  excerpt?: string | undefined;
  rects: HTMLHighlightRect[];
  anchorRect?: HTMLHighlightRect | undefined;
}

export interface HTMLGeometryEvent {
  tag: string;
  file?: string | undefined;
  rects: HTMLHighlightRect[];
  missing?: boolean | undefined;
  ambiguous?: boolean | undefined;
  verifiedText?: string | undefined;
  highlightStyle?: HTMLHighlightStyle | undefined;
}

export interface HTMLBlockTextEvent {
  tag: string;
  file?: string | undefined;
  text: string;
  rects: HTMLHighlightRect[];
  missing?: boolean | undefined;
  ambiguous?: boolean | undefined;
}

export interface HTMLLocateRequest {
  tag?: string | undefined;
  elementPath?: number[] | undefined;
  startOffset?: number | undefined;
  endOffset?: number | undefined;
  scrollIntoView?: boolean | undefined;
}

export interface HTMLReviewBridgeCallbacks {
  onReady?: (file: string, capabilities: string[]) => void;
  onSelection?: (sel: HTMLSelectionEvent) => void;
  onTextSelection?: (sel: HTMLTextSelectionEvent) => void;
  onGeometry?: (geom: HTMLGeometryEvent) => void;
  onBlockText?: (ev: HTMLBlockTextEvent) => void;
  onCancelled?: () => void;
}

export interface HTMLReviewBridgeLike {
  setAllowedFiles(files: Iterable<string>): void;
  attach(iframe: HTMLIFrameElement, themeChoice?: HTMLReviewThemeChoice): boolean;
  setTheme(choice: HTMLReviewThemeChoice): void;
  enable(): void;
  disable(): void;
  arm(): void;
  cancel(): void;
  locate(target: string | HTMLLocateRequest, scrollIntoView?: boolean): void;
  requestBlockText(tag: string): void;
  destroy(): void;
}

export interface HTMLReviewPanelElement extends HTMLElement {
  readonly hasPendingWork: boolean;
  handleFrameSelection(sel: HTMLSelectionEvent): Promise<void>;
  handleTextSelectionAction(sel: HTMLTextSelectionEvent): Promise<void>;
  handleBlockTextForVerification(ev: HTMLBlockTextEvent): void;
  handleGeometryFeedback(ev: HTMLGeometryEvent): void;
  requestLeave(reason?: 'collapse' | 'version' | 'navigate'): Promise<boolean>;
}

const panelModule = import.meta.glob('./html-review-panel.ts');
const bridgeModule = import.meta.glob('./html-review-bridge.ts');

export interface LoadedHTMLReview {
  createBridge(callbacks: HTMLReviewBridgeCallbacks): HTMLReviewBridgeLike;
  clampFloatingButtonPosition(
    anchorRect: HTMLHighlightRect,
    frameWidth: number,
    frameHeight: number
  ): { left: number; top: number } | null;
}

let pending: Promise<LoadedHTMLReview> | null = null;

/** Lazily loads the HTML review panel + bridge chunk (never Milkdown). */
export function loadHTMLReview(): Promise<LoadedHTMLReview> {
  if (!pending) {
    const loadPanel = panelModule['./html-review-panel.ts'];
    const loadBridge = bridgeModule['./html-review-bridge.ts'];
    const p =
      typeof loadPanel === 'function' && typeof loadBridge === 'function'
        ? Promise.all([loadPanel(), loadBridge()]).then(([, mod]) => {
            const m = mod as {
              HTMLReviewBridge: new (cb: HTMLReviewBridgeCallbacks) => HTMLReviewBridgeLike;
              clampFloatingButtonPosition: (
                anchorRect: HTMLHighlightRect,
                frameWidth: number,
                frameHeight: number
              ) => { left: number; top: number } | null;
            };
            return {
              createBridge: (cb: HTMLReviewBridgeCallbacks) => new m.HTMLReviewBridge(cb),
              clampFloatingButtonPosition: m.clampFloatingButtonPosition,
            };
          })
        : Promise.reject(new Error('HTML review module missing'));
    pending = p;
    p.catch(() => {
      if (pending === p) pending = null;
    });
  }
  return pending;
}
