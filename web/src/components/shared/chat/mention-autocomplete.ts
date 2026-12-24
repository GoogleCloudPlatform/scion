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
 * Mention autocomplete dropdown component.
 *
 * Provides @-mention suggestions for agent names in the chat composer.
 *
 * Design decisions (from design doc §4.5):
 * - Trigger: `@` at a word boundary (start of input or preceded by whitespace)
 * - Source: the `agents` and `members` the parent passes in (chat's member
 *   roster: a space's members, or the hub view's users and the agent store's
 *   hub list) — no network call
 * - Matching: case-insensitive subsequence over slug and name; exact-prefix ranked first
 * - Keys: Up/Down navigate, Enter/Tab accept, Esc dismiss
 * - Insert: plain text `@<slug> ` — no chips, no hidden markup
 * - Code fence guard: `@` inside fenced code blocks does NOT trigger (AC17)
 * - Dropdown capped at 8 items
 *
 * Rejected approaches (design doc):
 * - contenteditable with mention chips — too complex, breaks IME
 * - New /mention-candidates endpoint — GET /agents already has everything
 */

import { LitElement, html, css, nothing } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';
import type { Agent } from '../../../shared/types.js';
import { findDefaultAgent } from './default-agent.js';
import {
  agentMentionSlug,
  buildAmbiguousHumanHandles,
  isMentionableHandle,
  toMentionSlug,
  userMentionSlug,
} from './prose-mentions.js';

/** Maximum items shown in the dropdown. */
const MAX_DROPDOWN_ITEMS = 8;

/** Gap kept between the dropdown's top and whatever clips it, in px. */
const DROPDOWN_TOP_MARGIN_PX = 8;
/** The dropdown never shrinks below one touch-sized row. */
const DROPDOWN_MIN_HEIGHT_PX = 44;
/** The dropdown's gap above the composer (matches the inline `bottom`). */
const DROPDOWN_GAP_PX = 4;

/**
 * The top edge, in viewport px, of the region the dropdown can draw in when
 * it opens upwards from `el`: the lowest top of any ancestor that clips its
 * content (crossing shadow roots), and never above the visible viewport,
 * which is shorter while an on-screen keyboard is open.
 */
export function clipTopAbove(el: Element): number {
  let top = window.visualViewport?.offsetTop ?? 0;
  let node: Element | null = el;
  while (node) {
    const parent: Element | null =
      node.parentElement ?? ((node.getRootNode() as ShadowRoot).host || null);
    if (!parent) break;
    const overflow = getComputedStyle(parent).overflowY;
    if (overflow && overflow !== 'visible') {
      top = Math.max(top, parent.getBoundingClientRect().top);
    }
    node = parent;
  }
  return top;
}

/**
 * The tallest the upward dropdown can be so it stays wholly inside the
 * region above the composer.
 */
export function dropdownMaxHeight(anchorTop: number, clipTop: number): number {
  return Math.max(
    DROPDOWN_MIN_HEIGHT_PX,
    Math.floor(anchorTop - DROPDOWN_GAP_PX - DROPDOWN_TOP_MARGIN_PX - clipTop)
  );
}

/** Detail emitted when the user accepts a mention. */
export interface MentionAcceptDetail {
  slug: string;
  /** The start index of the `@` trigger in the textarea value. */
  triggerStart: number;
  /** Typed principal identity when the candidate carries a stable ID. */
  principal?: { kind: 'agent' | 'user'; ref: string };
}

/** Human member for mention autocomplete (v2). */
export interface MentionMember {
  id: string;
  name: string;
  email: string;
  avatarUrl?: string;
  kind: 'user' | 'agent';
  slug?: string;
}

/** A unified candidate for the dropdown. */
interface MentionCandidate {
  /** Token inserted after `@` on selection (display slug or email). */
  slug: string;
  /** Primary display label for the candidate. */
  name: string;
  /** Secondary subtitle line (e.g. email for disambiguated humans, display name otherwise). */
  subtitle?: string | undefined;
  /** Lowercased email for query matching (humans). */
  email?: string | undefined;
  /** Canonical display-name slug for query matching even when `slug` falls back to email. */
  displaySlug?: string | undefined;
  /** True when the candidate is shown as `Name` + `email` and inserts `@email`. */
  disambiguated?: boolean | undefined;
  kind: 'agent' | 'user';
  ref?: string | undefined;
  avatarUrl: string | undefined;
}

@customElement('scion-mention-autocomplete')
export class ScionMentionAutocomplete extends LitElement {
  /** All agents available for mentioning. Set by the parent. */
  @property({ type: Array })
  agents: Agent[] = [];

  /** Human members available for mentioning (v2). Set by the parent. */
  @property({ type: Array })
  members: MentionMember[] = [];

  /**
   * Agent reference (ID, slug, or display name) to exclude from suggestion
   * candidates, such as the current default recipient in a group conversation.
   * Excluded agents still participate in human handle disambiguation.
   */
  @property({ type: String })
  excludedAgent = '';

  /**
   * Dropdown placement mode:
   * - `'above'` (default): opens upward relative to the host (chat composer).
   * - `'below'`: opens downward using fixed viewport positioning (dialog-safe).
   * - `'auto'`: uses fixed viewport positioning, opening below when space
   *   allows and flipping above otherwise (never clipped by `<sl-dialog>`).
   */
  @property({ type: String }) placement: 'above' | 'below' | 'auto' = 'above';

  /** Whether the autocomplete is currently active. */
  @state() active = false;

  /** Matched candidates (already filtered + ranked). */
  @state() private candidates: MentionCandidate[] = [];

  /** Index of the highlighted candidate. */
  @state() private highlightIndex = 0;

  /** Horizontal offset for the dropdown (pixels from left of host). */
  @state() private dropdownLeft = 0;

  /**
   * The highlight last moved by arrow key, so the list scrolls it into view.
   * A hover moves the highlight too, but onto a row already in view.
   */
  private highlightFromKeyboard = false;

  /** Internal tracking of the trigger position. */
  private triggerStart = -1;

  /**
   * Start offset of a trigger the user explicitly dismissed, or null.
   *
   * Without this, Escape only holds until the next keystroke: handleInput runs
   * on every input event and re-derives `active` from text that still contains
   * the `@`, so the dropdown reopens on the next character typed.
   */
  private dismissedTriggerStart: number | null = null;

  /**
   * The query string at the time the user dismissed the dropdown.
   * Used together with dismissedTriggerStart so that backspacing past the
   * dismissed query or pasting new content at the same trigger position
   * re-opens the dropdown instead of staying permanently dismissed.
   */
  private dismissedQuery: string | null = null;

  /** The query string from the most recent handleInput call (for dismiss). */
  private currentQuery = '';

  /** Cached mirror div for caret position measurement (O2 fix). */
  private mirrorDiv: HTMLDivElement | null = null;

  /** Cached marker span inside the mirror div. */
  private mirrorMarker: HTMLSpanElement | null = null;

  /** Last known textarea width used for the cached mirror div. */
  private mirrorWidth = 0;

  /** Pending rAF id for visual-viewport repositioning after layout settles. */
  private viewportRafId: number | null = null;

  /** Whether viewport resize/scroll listeners are currently attached. */
  private listeningToViewport = false;

  /** Bound listener for visualViewport and window resize/scroll events. */
  private readonly handleViewportChange = (): void => {
    this.updateDropdownPosition();
    if (this.viewportRafId !== null) {
      cancelAnimationFrame(this.viewportRafId);
    }
    this.viewportRafId = requestAnimationFrame(() => {
      this.viewportRafId = null;
      this.updateDropdownPosition();
    });
  };

  static override styles = css`
    :host {
      display: block;
      position: relative;
    }

    .dropdown {
      position: absolute;
      z-index: 100;
      background: var(--scion-surface, #ffffff);
      border: 1px solid var(--scion-border, #e2e8f0);
      border-radius: var(--scion-radius);
      box-shadow: 0 4px 12px rgba(0, 0, 0, 0.12);
      max-width: 280px;
      min-width: 200px;
      /* Capped to the room above the composer (see updated()); the list
         scrolls rather than running under whatever sits above it. */
      overflow-x: hidden;
      overflow-y: auto;
      overscroll-behavior: contain;
      box-sizing: border-box;
    }

    .dropdown-item {
      display: flex;
      flex-direction: column;
      padding: 0.375rem 0.75rem;
      cursor: pointer;
      font-size: var(--chat-fs-md);
      transition: background 0.1s;
    }

    .dropdown-item:hover,
    .dropdown-item.highlighted {
      background: var(--scion-primary-tint, #eff6ff);
    }

    .dropdown-item .slug {
      font-weight: 600;
      color: var(--scion-text, #1e293b);
    }

    .dropdown-item .name {
      font-size: var(--chat-fs-sm);
      color: var(--scion-text-muted, #64748b);
      overflow: hidden;
      text-overflow: ellipsis;
      white-space: nowrap;
    }

    /* A touch-sized row on touch screens and phones. */
    @media (pointer: coarse), (max-width: 768px) {
      .dropdown-item {
        min-height: 44px;
        justify-content: center;
        box-sizing: border-box;
      }
    }

    .no-results {
      padding: 0.5rem 0.75rem;
      font-size: var(--chat-fs-base);
      color: var(--scion-text-muted, #64748b);
      font-style: italic;
    }
  `;

  override disconnectedCallback(): void {
    super.disconnectedCallback();
    this.detachViewportListeners();
    this.removeMirrorDiv();
  }

  private attachViewportListeners(): void {
    if (this.listeningToViewport) return;
    this.listeningToViewport = true;
    window.visualViewport?.addEventListener('resize', this.handleViewportChange);
    window.visualViewport?.addEventListener('scroll', this.handleViewportChange);
    window.addEventListener('resize', this.handleViewportChange);
  }

  private detachViewportListeners(): void {
    if (this.viewportRafId !== null) {
      cancelAnimationFrame(this.viewportRafId);
      this.viewportRafId = null;
    }
    if (!this.listeningToViewport) return;
    this.listeningToViewport = false;
    window.visualViewport?.removeEventListener('resize', this.handleViewportChange);
    window.visualViewport?.removeEventListener('scroll', this.handleViewportChange);
    window.removeEventListener('resize', this.handleViewportChange);
  }

  /**
   * Position and cap the open dropdown above the input, constrained to the
   * visual viewport and any clipping ancestor above it.
   */
  private updateDropdownPosition(): void {
    const dropdown = this.shadowRoot?.querySelector<HTMLElement>('.dropdown');
    if (!dropdown) return;
    const rect = this.getBoundingClientRect();
    const vv = window.visualViewport;
    const vvTop = vv ? vv.offsetTop : 0;
    const vvHeight = vv && vv.height > 0 ? vv.height : window.innerHeight || 600;
    const vvWidth = vv && vv.width > 0 ? vv.width : window.innerWidth || 800;
    const vvBottom = vvTop + vvHeight;

    if (this.placement !== 'above') {
      dropdown.style.position = 'fixed';
      dropdown.style.zIndex = '1000';
      const spaceBelow = Math.max(0, vvBottom - rect.bottom - DROPDOWN_GAP_PX - 8);
      const spaceAbove = Math.max(0, rect.top - vvTop - DROPDOWN_GAP_PX - 8);
      const placeBelow =
        this.placement === 'below' || spaceBelow >= 160 || spaceBelow >= spaceAbove;
      const clampedLeft = Math.max(
        8,
        Math.min(rect.left + this.dropdownLeft, Math.max(8, vvWidth - 288))
      );
      dropdown.style.left = `${clampedLeft}px`;
      if (placeBelow) {
        dropdown.style.top = `${rect.bottom + DROPDOWN_GAP_PX}px`;
        dropdown.style.bottom = 'auto';
        dropdown.style.maxHeight = `${Math.max(80, Math.min(280, spaceBelow))}px`;
      } else {
        dropdown.style.top = 'auto';
        dropdown.style.bottom = `${Math.max(8, vvBottom - rect.top + DROPDOWN_GAP_PX)}px`;
        dropdown.style.maxHeight = `${Math.max(80, Math.min(280, spaceAbove))}px`;
      }
      return;
    }

    dropdown.style.position = '';
    dropdown.style.top = '';
    dropdown.style.zIndex = '';
    const anchorTop = rect.top;
    const effectiveAnchorTop = Math.min(anchorTop, vvBottom);
    const extraLift = Math.max(0, anchorTop - effectiveAnchorTop);
    dropdown.style.bottom = `calc(100% + ${DROPDOWN_GAP_PX + extraLift}px)`;
    dropdown.style.left = `${this.dropdownLeft}px`;
    dropdown.style.maxHeight = `${dropdownMaxHeight(effectiveAnchorTop, clipTopAbove(this))}px`;
  }

  /** Keep an open dropdown in sync when candidate inputs or exclusions change. */
  override willUpdate(changed: Map<string, unknown>): void {
    if (
      this.active &&
      (changed.has('excludedAgent') || changed.has('agents') || changed.has('members'))
    ) {
      const matched = this.matchCandidates(this.currentQuery);
      if (matched.length === 0) {
        this.dismiss();
      } else {
        this.candidates = matched;
        if (this.highlightIndex >= matched.length) {
          this.highlightIndex = 0;
        }
      }
    }
  }

  /** Fit the open dropdown into the room above the composer. */
  override updated(changed: Map<string, unknown>): void {
    const dropdown = this.shadowRoot?.querySelector<HTMLElement>('.dropdown');
    if (!dropdown) {
      this.detachViewportListeners();
      return;
    }
    this.attachViewportListeners();
    this.updateDropdownPosition();
    // A new candidate list starts at its top.
    if (changed.has('candidates')) {
      dropdown.scrollTop = 0;
      return;
    }
    if (!changed.has('highlightIndex') || !this.highlightFromKeyboard) return;
    this.highlightFromKeyboard = false;
    // Keep the keyboard-highlighted row in view in a capped, scrolling list.
    // Scrolled by hand: scrollIntoView would also scroll the clipping
    // ancestors the dropdown has just been fitted inside.
    const highlighted = dropdown.querySelector<HTMLElement>('.dropdown-item.highlighted');
    if (highlighted) {
      const view = dropdown.getBoundingClientRect();
      const row = highlighted.getBoundingClientRect();
      const viewTop = view.top + dropdown.clientTop;
      const viewBottom = viewTop + dropdown.clientHeight;
      if (row.top < viewTop) {
        dropdown.scrollTop -= viewTop - row.top;
      } else if (row.bottom > viewBottom) {
        dropdown.scrollTop += row.bottom - viewBottom;
      }
    }
  }

  /** Remove the cached mirror div from the DOM (cleanup). */
  private removeMirrorDiv(): void {
    if (this.mirrorDiv && this.mirrorDiv.parentNode) {
      this.mirrorDiv.parentNode.removeChild(this.mirrorDiv);
    }
    this.mirrorDiv = null;
    this.mirrorMarker = null;
    this.mirrorWidth = 0;
  }

  override render() {
    if (!this.active || this.candidates.length === 0) return nothing;

    return html`
      <div
        class="dropdown"
        style="bottom: calc(100% + 4px); left: ${this.dropdownLeft}px;"
        @mousedown=${this.handleMouseDown}
      >
        ${this.candidates.map(
          (candidate, i) => html`
            <div
              class="dropdown-item ${i === this.highlightIndex ? 'highlighted' : ''}"
              data-index=${i}
              @click=${() => this.acceptCandidate(i)}
              @mouseenter=${() => {
                this.highlightIndex = i;
              }}
            >
              <span class="slug">
                <sl-icon
                  name="${candidate.kind === 'agent' ? 'cpu' : 'person'}"
                  style="font-size: var(--chat-fs-sm); vertical-align: -1px; margin-right: 0.125rem;"
                ></sl-icon>
                ${candidate.disambiguated ? candidate.name : `@${candidate.slug}`}
              </span>
              ${candidate.disambiguated
                ? candidate.subtitle
                  ? html`<span class="name">${candidate.subtitle}</span>`
                  : nothing
                : candidate.slug !== candidate.name
                  ? html`<span class="name">${candidate.name}</span>`
                  : nothing}
            </div>
          `
        )}
      </div>
    `;
  }

  /**
   * Called by the parent composer on every input event.
   * Determines whether to open/update/close the autocomplete.
   *
   * @param text Full textarea value
   * @param cursorPos Current cursor position in the textarea
   * @param textarea The textarea element (for caret measurement)
   */
  handleInput(text: string, cursorPos: number, textarea: HTMLTextAreaElement): void {
    // Find the @ trigger working backwards from cursor.
    const triggerInfo = this.findTrigger(text, cursorPos);

    if (!triggerInfo) {
      // The trigger is gone, so a previous dismissal no longer applies.
      this.dismissedTriggerStart = null;
      this.dismissedQuery = null;
      this.dismiss();
      return;
    }

    this.triggerStart = triggerInfo.start;
    const query = text.slice(triggerInfo.start + 1, cursorPos);
    this.currentQuery = query;

    // A trigger the user dismissed stays dismissed while the query is a
    // continuation of the dismissed text. Backspacing past or typing something
    // different clears the dismissal so the dropdown reopens.
    if (
      triggerInfo.start === this.dismissedTriggerStart &&
      this.dismissedQuery !== null &&
      query.startsWith(this.dismissedQuery)
    ) {
      return;
    }
    this.dismissedTriggerStart = null;
    this.dismissedQuery = null;

    // Filter and rank agents + members.
    const matched = this.matchCandidates(query);

    if (matched.length === 0) {
      this.dismiss();
      return;
    }

    this.candidates = matched;
    this.highlightIndex = 0;
    this.active = true;

    // Position the dropdown near the caret.
    this.positionDropdown(textarea, triggerInfo.start);
  }

  /**
   * Called by the parent on keydown. Returns true if the event was consumed.
   */
  handleKeydown(e: KeyboardEvent): boolean {
    if (!this.active) return false;

    switch (e.key) {
      case 'ArrowDown':
        e.preventDefault();
        this.highlightFromKeyboard = true;
        this.highlightIndex = (this.highlightIndex + 1) % this.candidates.length;
        return true;

      case 'ArrowUp':
        e.preventDefault();
        this.highlightFromKeyboard = true;
        this.highlightIndex =
          (this.highlightIndex - 1 + this.candidates.length) % this.candidates.length;
        return true;

      case 'Enter':
      case 'Tab':
        e.preventDefault();
        this.acceptCandidate(this.highlightIndex);
        return true;

      case 'Escape':
        e.preventDefault();
        e.stopPropagation();
        this.dismiss(true);
        return true;

      default:
        return false;
    }
  }

  /**
   * Dismiss the dropdown.
   *
   * @param userInitiated when true the current trigger is remembered so input
   *   handling does not immediately reopen it. Internal dismissals (no trigger,
   *   no matches) must not set it, or a later legitimate trigger is swallowed.
   */
  dismiss(userInitiated = false): void {
    if (userInitiated && this.triggerStart >= 0) {
      this.dismissedTriggerStart = this.triggerStart;
      // Store the current query so only continuations stay dismissed.
      // The query was last derived by handleInput from the textarea text;
      // re-derive it from the candidates' source would be fragile, so we
      // read it from the textarea via the trigger position. The parent always
      // calls handleInput (which sets triggerStart) before a keydown can
      // reach dismiss(), so the textarea still has the relevant content.
      // However, dismiss() has no direct access to the textarea text — so
      // instead we track currentQuery as it is computed in handleInput.
      this.dismissedQuery = this.currentQuery;
    }
    this.active = false;
    if (this.candidates.length > 0) this.candidates = [];
    this.highlightIndex = 0;
    this.triggerStart = -1;
  }

  // ---------------------------------------------------------------------------
  // Private
  // ---------------------------------------------------------------------------

  /**
   * Find the @ trigger position, working backwards from cursorPos.
   * Returns null if no valid trigger is found.
   *
   * Rules:
   * - The `@` must be at position 0 or preceded by whitespace (word boundary).
   * - The `@` must NOT be inside a fenced code block (AC17).
   */
  private findTrigger(text: string, cursorPos: number): { start: number } | null {
    // Walk backwards from cursor to find @.
    for (let i = cursorPos - 1; i >= 0; i--) {
      const ch = text[i];

      // If we hit whitespace before finding @, no trigger.
      if (/\s/.test(ch)) return null;

      if (ch === '@') {
        // Must be at word boundary: start of text or preceded by whitespace.
        if (i > 0 && !/\s/.test(text[i - 1])) return null;

        // Code fence guard (AC17): check if this @ is inside a fenced code block.
        if (this.isInsideCodeFence(text, i)) return null;

        return { start: i };
      }
    }
    return null;
  }

  /**
   * Checks whether a position in the text is inside a fenced code block.
   * Fences are exactly triple backticks (```) at the start of a line,
   * optionally followed by a language tag — but NOT four or more backticks
   * (which are inline constructs, not fence delimiters) (O3 fix).
   */
  private isInsideCodeFence(text: string, pos: number): boolean {
    const before = text.slice(0, pos);
    // Match exactly triple backticks at line start, not followed by another backtick.
    const fencePattern = /^```(?!`)/gm;
    let count = 0;
    while (fencePattern.exec(before) !== null) {
      count++;
    }
    // Inside a fence if count is odd (opened but not closed).
    return count % 2 === 1;
  }

  /**
   * Match agents and human members against a query string using case-insensitive
   * subsequence matching over slug, name, email, and email local part.
   * Exact-prefix matches ranked first. Agents appear first, then humans.
   * Colliding or non-mentionable humans are kept (never dropped), shown as
   * `Name` with `email` subtitle, and insert `@email` on selection.
   */
  private matchCandidates(query: string): MentionCandidate[] {
    const allCandidates: MentionCandidate[] = [];
    const agentEntries: Array<{
      id: string;
      slug: string;
      name: string;
      candidate: MentionCandidate;
    }> = [];
    const agentSlugs = new Set<string>();
    const agentSlugList: string[] = [];

    for (const agent of this.agents || []) {
      const rawSlug = agentMentionSlug(agent);
      const normSlug = toMentionSlug(rawSlug);
      if (normSlug) {
        agentSlugs.add(normSlug);
        agentSlugList.push(normSlug);
      }
      if (agent.name) agentSlugList.push(agent.name);
      const candidate: MentionCandidate = {
        slug: rawSlug,
        name: agent.name || '',
        kind: 'agent',
        ref: agent.id || undefined,
        avatarUrl: undefined,
      };
      allCandidates.push(candidate);
      agentEntries.push({
        id: agent.id || '',
        slug: agent.slug || rawSlug,
        name: agent.name || '',
        candidate,
      });
    }

    const ambiguousHandles = buildAmbiguousHumanHandles(this.members || [], agentSlugList);
    const seenHumanKeys = new Set<string>();

    for (const member of this.members || []) {
      if (member.kind === 'agent') {
        const slug = userMentionSlug(member);
        if (slug && !agentSlugs.has(slug)) {
          agentSlugs.add(slug);
          const candidate: MentionCandidate = {
            slug,
            name: member.name || member.email,
            kind: 'agent',
            ref: member.id || undefined,
            avatarUrl: member.avatarUrl,
          };
          allCandidates.push(candidate);
          agentEntries.push({
            id: member.id || '',
            slug: member.slug || slug,
            name: member.name || member.email,
            candidate,
          });
        }
        continue;
      }

      const email = (member.email || '').trim().toLowerCase();
      const displayName = (member.name || '').trim();
      const humanKey = member.id ? `id:${member.id}` : email ? `email:${email}` : '';
      if (humanKey && seenHumanKeys.has(humanKey)) continue;
      if (humanKey) seenHumanKeys.add(humanKey);

      const displaySlug = displayName ? toMentionSlug(displayName) : '';
      const isUniqueMentionable =
        displaySlug !== '' &&
        isMentionableHandle(displaySlug) &&
        !ambiguousHandles.has(displaySlug);

      if (isUniqueMentionable) {
        allCandidates.push({
          slug: displaySlug,
          name: displayName || email,
          email: email || undefined,
          displaySlug,
          kind: 'user',
          ref: member.id || undefined,
          avatarUrl: member.avatarUrl,
        });
      } else if (email) {
        allCandidates.push({
          slug: email,
          name: displayName || email,
          subtitle: displayName ? email : undefined,
          email,
          displaySlug: displaySlug || undefined,
          disambiguated: Boolean(displayName),
          kind: 'user',
          ref: member.id || undefined,
          avatarUrl: member.avatarUrl,
        });
      } else if (displaySlug) {
        allCandidates.push({
          slug: displaySlug,
          name: displayName,
          displaySlug,
          kind: 'user',
          ref: member.id || undefined,
          avatarUrl: member.avatarUrl,
        });
      }
    }

    const excludedRef = this.excludedAgent.trim();
    if (excludedRef) {
      const targetSlug = toMentionSlug(excludedRef);
      const excludedEntry =
        findDefaultAgent(excludedRef, agentEntries, (e) => e.name) ??
        (targetSlug
          ? agentEntries.find(
              (e) =>
                toMentionSlug(e.slug) === targetSlug ||
                toMentionSlug(e.candidate.slug) === targetSlug
            )
          : undefined);
      if (excludedEntry) {
        const idx = allCandidates.indexOf(excludedEntry.candidate);
        if (idx >= 0) allCandidates.splice(idx, 1);
      }
    }

    if (query === '') {
      return allCandidates.slice(0, MAX_DROPDOWN_ITEMS);
    }

    const lowerQuery = query.toLowerCase();
    const prefixMatches: MentionCandidate[] = [];
    const subsequenceMatches: MentionCandidate[] = [];

    for (const candidate of allCandidates) {
      const fields = [candidate.slug.toLowerCase(), candidate.name.toLowerCase()];
      if (candidate.displaySlug) {
        fields.push(candidate.displaySlug.toLowerCase());
      }
      if (candidate.email) {
        fields.push(candidate.email);
        const at = candidate.email.indexOf('@');
        if (at > 0) fields.push(candidate.email.slice(0, at));
      }

      if (fields.some((f) => f.startsWith(lowerQuery))) {
        prefixMatches.push(candidate);
      } else if (fields.some((f) => this.isSubsequence(lowerQuery, f))) {
        subsequenceMatches.push(candidate);
      }
    }

    // Agents first, then humans, within each tier
    const sortByKind = (a: MentionCandidate, b: MentionCandidate) =>
      a.kind === 'agent' && b.kind !== 'agent'
        ? -1
        : a.kind !== 'agent' && b.kind === 'agent'
          ? 1
          : 0;
    prefixMatches.sort(sortByKind);
    subsequenceMatches.sort(sortByKind);

    return [...prefixMatches, ...subsequenceMatches].slice(0, MAX_DROPDOWN_ITEMS);
  }

  /** Check if `sub` is a subsequence of `str`. */
  private isSubsequence(sub: string, str: string): boolean {
    let si = 0;
    for (let i = 0; i < str.length && si < sub.length; i++) {
      if (str[i] === sub[si]) si++;
    }
    return si === sub.length;
  }

  /** Dispatch the accept event and close the dropdown. */
  private acceptCandidate(index: number): void {
    // An accepted mention ends this trigger; a later @ must work normally.
    this.dismissedTriggerStart = null;
    this.dismissedQuery = null;
    const candidate = this.candidates[index];
    if (!candidate) return;

    this.dispatchEvent(
      new CustomEvent<MentionAcceptDetail>('mention-accept', {
        detail: {
          slug: candidate.slug,
          triggerStart: this.triggerStart,
          ...(candidate.ref ? { principal: { kind: candidate.kind, ref: candidate.ref } } : {}),
        },
        bubbles: true,
        composed: true,
      })
    );

    this.dismiss();
  }

  /** Styles copied from the textarea onto the mirror div. */
  private static readonly MIRROR_STYLES = [
    'font-family',
    'font-size',
    'font-weight',
    'line-height',
    'letter-spacing',
    'word-spacing',
    'padding-top',
    'padding-right',
    'padding-bottom',
    'padding-left',
    'border-width',
    'box-sizing',
    'white-space',
    'word-wrap',
    'overflow-wrap',
  ] as const;

  /**
   * Position the dropdown near the caret using a mirrored-div measurement.
   * The mirror div is cached and reused across keystrokes; it is only
   * recreated when the textarea dimensions change (O2 fix).
   */
  private positionDropdown(textarea: HTMLTextAreaElement, triggerPos: number): void {
    const currentWidth = textarea.offsetWidth;

    // Create or recreate the mirror div if needed.
    if (!this.mirrorDiv || !this.mirrorDiv.parentNode || this.mirrorWidth !== currentWidth) {
      this.removeMirrorDiv();

      const mirror = document.createElement('div');
      const computed = window.getComputedStyle(textarea);

      mirror.style.position = 'absolute';
      mirror.style.visibility = 'hidden';
      mirror.style.whiteSpace = 'pre-wrap';
      mirror.style.wordWrap = 'break-word';
      mirror.style.width = `${currentWidth}px`;

      for (const prop of ScionMentionAutocomplete.MIRROR_STYLES) {
        mirror.style.setProperty(prop, computed.getPropertyValue(prop));
      }

      const marker = document.createElement('span');
      marker.textContent = '@';

      mirror.appendChild(document.createTextNode(''));
      mirror.appendChild(marker);

      document.body.appendChild(mirror);

      this.mirrorDiv = mirror;
      this.mirrorMarker = marker;
      this.mirrorWidth = currentWidth;
    }

    // Update the text content before the marker.
    const textBefore = textarea.value.slice(0, triggerPos);
    this.mirrorDiv.firstChild!.textContent = textBefore;

    // Measure position relative to the host element.
    const markerRect = this.mirrorMarker!.getBoundingClientRect();
    const hostRect = this.getBoundingClientRect();

    this.dropdownLeft = Math.max(0, markerRect.left - hostRect.left);
  }

  /**
   * Prevent the textarea from losing focus when clicking the dropdown.
   */
  private handleMouseDown(e: Event): void {
    e.preventDefault();
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-mention-autocomplete': ScionMentionAutocomplete;
  }
}
