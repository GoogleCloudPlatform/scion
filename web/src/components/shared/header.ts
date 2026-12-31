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
 * Header Component
 *
 * The brand, rail control and account menu stay in the same order in
 * Console, Profile, Chat and Terminals. The mode switch uses labels above
 * 1100px, icons at medium widths and a dropdown at 768px and below.
 *
 * The notification tray is always present in the DOM with a hidden
 * trigger; it is opened programmatically from either the inline bell
 * (wide) or the user dropdown (medium/narrow). Chat has no tray: the chat
 * mode selector carries the unread conversation count instead.
 */

import { LitElement, html, css, nothing, type TemplateResult } from 'lit';
import { syncSingleSelectMenuChecked, type SlCheckboxMenuItem } from '../../utils/menu-checkbox.js';
import { customElement, property, state } from 'lit/decorators.js';

import type { Project, User } from '../../shared/types.js';
import {
  FEATURE_FLAGS_CHANGED_EVENT,
  isFeatureEnabled,
  voiceModeEnabled,
} from '../../utils/feature-flags.js';
import { TouchPrimaryController } from '../../utils/input-modality.js';
import { apiFetch } from '../../client/api.js';
import { onCurrentUserUpdated } from '../../client/current-user.js';
import { openInNewTab } from '../../client/navigation.js';
import {
  TERMINAL_SESSION_COUNT_EVENT,
  getTerminalWorkspaceSnapshot,
  type TerminalSessionCountDetail,
  type TerminalSessionSummary,
} from '../../client/terminal-workspace-events.js';
import { TRAY_COUNT_EVENT, type TrayCountDetail } from '../../client/tray-count-events.js';
import {
  CHAT_UNREAD_COUNT_EVENT,
  chatUnread,
  type ChatUnreadCountDetail,
} from '../../client/chat-unread.js';
import {
  GRAPH_PALETTE_AVAILABILITY_EVENT,
  GRAPH_PALETTE_OPEN_REQUEST_EVENT,
  isGraphPaletteAvailable,
} from '../../client/graph-palette-events.js';
import { touchMenuItemStyles } from './touch-styles.js';
import { getBranding, getBrandName } from '../../client/branding.js';
import {
  brandMarkStyles,
  observeBranding,
  renderBrandLogoImages,
  renderCompactBrandMark,
} from './brand-mark.js';
import { isMacPlatform } from '../../utils/platform.js';
import { hasOpenModalDescendant } from './open-modal.js';
import {
  areViewModeShortcutsEnabled,
  isInHiddenSubtree,
  isViewModeShortcutsStorageEvent,
  VIEW_MODE_SHORTCUTS_CHANGED_EVENT,
  viewModeAriaKeyshortcuts,
  viewModeForShortcut,
  viewModeShortcutLabel,
  type ViewModeTarget,
} from '../../client/view-mode-shortcuts.js';

/** Appends a shortcut hint to a tooltip label, e.g. "Chat · ⌘2". */
function withHint(label: string, hint: { label: string } | null): string {
  return hint ? `${label} · ${hint.label}` : label;
}

// ---------------------------------------------------------------------------
// Project-context helpers for the dashboard <-> chat mode switch.
//
// These are pure functions exported for testing -- they map URL paths to
// the project identifier that should carry across the view toggle.
// ---------------------------------------------------------------------------

/** Extract a project ID from a dashboard-style path (`/projects/:id/...`). */
export function projectIdFromDashboardPath(path: string): string | null {
  const m = path.match(/^\/projects\/([^/?#]+)/);
  // `/projects/new` is the creation form, not a project-scoped page.
  return m && m[1] !== 'new' ? m[1] : null;
}

/** Extract a project ID from a legacy chat space path (`/chat/space/:id/...`). */
export function projectIdFromChatSpacePath(path: string): string | null {
  const m = path.match(/^\/chat\/space\/([^/?#]+)/);
  return m ? m[1] : null;
}

/**
 * Extract a project slug from a readable chat path (`/chat/:slug` or
 * `/chat/:slug/:threadId`). Returns null for space, dm, and bare `/chat`
 * paths -- those are handled by dedicated helpers or have no project context.
 */
export function slugFromChatPath(path: string): string | null {
  if (/^\/chat\/space\//.test(path)) return null;
  if (/^\/chat\/dm\//.test(path)) return null;
  const m = path.match(/^\/chat\/([^/?#]+)/);
  return m ? m[1] : null;
}

/** URL for the Scion documentation site, opened by the Help button. */
const DOCS_URL = 'https://googlecloudplatform.github.io/scion/overview/';

/** Feature flag gating the chat mode (and therefore the mode switch). */
const NATIVE_CHAT_FLAG = 'web.native_chat';

// Header instances in the app shell and retained terminal workspace share one
// document-level mode memory so switching views restores the same last paths.
const rememberedModePaths = {
  dashboard: '/',
  chat: '/chat',
};

type HeaderTerminalsMenuMod = typeof import('./header-terminals-menu.js');
let cachedTerminalsMenuMod: HeaderTerminalsMenuMod | null = null;
let terminalsMenuModPromise: Promise<HeaderTerminalsMenuMod> | null = null;

/** Single-flight lazy loader for the wide Terminals dropdown menu helper. */
export function preloadHeaderTerminalsMenu(): Promise<HeaderTerminalsMenuMod> {
  return (terminalsMenuModPromise ??= import('./header-terminals-menu.js').then((m) => {
    cachedTerminalsMenuMod = m;
    return m;
  }));
}

let notificationTrayLoaded = false;
let notificationTrayLoadPromise: Promise<unknown> | null = null;
let voiceMicButtonLoadPromise: Promise<unknown> | null = null;

function ensureVoiceMicButtonLoaded(): void {
  voiceMicButtonLoadPromise ??= import('./voice-mic-button.js');
}

/**
 * Single-flight lazy loader for `<scion-notification-tray>` (ptone/scion#10290).
 * Keeps the tray component out of the initial entry bundle (`assets/main.js`)
 * while upgrading the mounted element as soon as the header connects for a
 * signed-in user or when the user clicks the bell button.
 */
export function preloadNotificationTray(): Promise<unknown> {
  if (notificationTrayLoaded || customElements.get('scion-notification-tray')) {
    notificationTrayLoaded = true;
    return Promise.resolve();
  }
  if (!notificationTrayLoadPromise) {
    const load = import('./notification-tray.js')
      .then((mod) => {
        notificationTrayLoaded = true;
        return mod;
      })
      .catch((err) => {
        if (notificationTrayLoadPromise === load) notificationTrayLoadPromise = null;
        throw err;
      });
    notificationTrayLoadPromise = load;
  }
  return notificationTrayLoadPromise;
}

@customElement('scion-header')
export class ScionHeader extends LitElement {
  /**
   * Current authenticated user
   */
  @property({ type: Object })
  user: User | null = null;

  /**
   * Current page path
   */
  @property({ type: String })
  currentPath = '/';

  /**
   * Page title to display
   */
  @property({ type: String })
  pageTitle = 'Overview';

  /**
   * Whether the current view has a rail or drawer to toggle
   */
  @property({ type: Boolean })
  showMobileMenu = false;

  @property({ type: Boolean })
  railCollapsed = false;

  @property()
  railLabel = 'sidebar';

  /**
   * Set by TerminalWorkspaceRoot when narrow phoneChrome owns the single
   * visible Voice Mode toolbar control while the phone drawer is closed.
   */
  @property({ type: Boolean })
  suppressVoiceControl = false;

  @state()
  private isDark = false;

  @state()
  private terminalSessionCount = 0;

  @state()
  private terminalSessions: readonly TerminalSessionSummary[] = [];

  @state()
  private terminalFocusedAgentId: string | null = null;

  @state()
  private terminalsMenuMounted = false;

  @state()
  private narrowTerminalsMounted = false;

  @state()
  private terminalsMenuOpenScope: string | null = null;

  @state()
  private terminalsMenuMod: HeaderTerminalsMenuMod | null = cachedTerminalsMenuMod;

  private unsubscribeTerminalsMenu: (() => void) | null = null;

  /** Whether a graph view on screen offers the "Jump to agent" palette. */
  @state()
  private graphPaletteAvailable = false;

  /** Unacknowledged notification count, from the notification tray's count events. */
  @state()
  private notificationCount = 0;

  /** Unread chat conversations, from the page-wide unread counter. */
  @state()
  private chatUnreadCount = chatUnread.count;

  /** The user id that notificationCount belongs to. */
  private countsUserId: string | null = null;

  /** Whether the Cmd/Ctrl+1/2/3 view-mode shortcuts are on (profile setting). */
  @state()
  private viewModeShortcutsEnabled = true;

  /** Whether the device's primary pointer is touch — hides keyboard-shortcut affordances on the palette button. */
  private touchPrimary = new TouchPrimaryController(this);

  constructor() {
    super();
    observeBranding(this);
  }

  static override styles = css`
    ${touchMenuItemStyles}
    ${brandMarkStyles}

    .header-brand-logo {
      max-height: 24px;
      max-width: 140px;
      object-fit: contain;
    }

    :host {
      display: grid;
      /* The actions column gets a max-content floor so it can never be sized
         below what it holds. With minmax(0, 1fr) it could collapse toward
         zero while its flex contents kept full width, and because it is
         justify-self:end the overflow spilled leftward across the centre
         column — landing the unread badges on top of the "Terminals" label.
         The title column keeps the 0 floor and truncates instead, since it
         is the one element here that can lose characters harmlessly. */
      grid-template-columns: minmax(0, 1fr) auto minmax(max-content, 1fr);
      align-items: center;
      /* The page uses viewport-fit=cover, so the header runs under a notch
         or status bar. The top inset is padding on top of the content
         height (content-box, stated explicitly so the header never loses
         its 60px row to the inset), and the side insets (landscape) widen
         the inline padding. Every inset is 0 on devices without one. A shell
         that already clears the left inset beside the header (a sidebar)
         sets --scion-header-inset-left to 0px so it is not applied twice. */
      box-sizing: content-box;
      height: var(--scion-header-height, 60px);
      padding: env(safe-area-inset-top, 0px) max(1.5rem, env(safe-area-inset-right, 0px)) 0
        max(1.5rem, var(--scion-header-inset-left, env(safe-area-inset-left, 0px)));
      background: var(--scion-surface, #ffffff);
      border-bottom: 1px solid var(--scion-border, #e2e8f0);
    }

    /* Left column                                                         */
    .header-left {
      display: flex;
      align-items: center;
      gap: 1rem;
      /* A flex item defaults to min-width:auto and refuses to shrink below
         its content, which would push the squeeze onto the other columns. */
      min-width: 0;
    }

    .mobile-menu-btn {
      display: flex;
      padding: 0.5rem;
      background: transparent;
      border: none;
      border-radius: calc(var(--scion-radius, 0.5rem) * 0.75);
      cursor: pointer;
      color: var(--scion-text, #1e293b);
    }

    .mobile-menu-btn:hover {
      background: var(--scion-bg-subtle, #f1f5f9);
    }

    .page-title {
      position: absolute;
      width: 1px;
      height: 1px;
      overflow: hidden;
      clip-path: inset(50%);
    }
    .logo {
      overflow: hidden;
      display: flex;
      align-items: center;
      gap: 0.5rem;
      /* Lets the title truncate instead of forcing .header-left (and, past
         it, both dropdowns) wider than the viewport at narrow widths —
         same reasoning as .header-left's own min-width: 0 above. */
      min-width: 0;
    }

    .logo small {
      display: block;
      white-space: nowrap;
      overflow: hidden;
      text-overflow: ellipsis;
      color: var(--scion-text-muted);
      font-size: 0.75rem;
    }
    .logo-icon {
      font-size: 1.5rem;
      line-height: 1;
    }

    .logo-text {
      min-width: 0;
    }

    .logo-text strong {
      display: block;
      font-size: 1.125rem;
      overflow: hidden;
      text-overflow: ellipsis;
      white-space: nowrap;
    }

    /* ------------------------------------------------------------------ */
    /* Wide center column: segmented mode switch (visible >1100px)           */
    /* ------------------------------------------------------------------ */
    .wide-center {
      display: flex;
      justify-content: center;
    }

    /* ------------------------------------------------------------------ */
    /* Mode switch (segmented control) -- used in wide + medium tiers       */
    /* ------------------------------------------------------------------ */
    .mode-switch {
      display: flex;
      align-items: center;
      gap: 0.25rem;
      padding: 0.25rem;
      border: 1px solid var(--scion-border, #e2e8f0);
      border-radius: var(--scion-radius, 0.5rem);
      background: var(--scion-bg-subtle, #f1f5f9);
    }

    .mode-switch button {
      font-family: inherit;
      display: inline-flex;
      align-items: center;
      gap: 0.375rem;
      padding: 0.5rem 0.75rem;
      border: none;
      border-radius: calc(var(--scion-radius, 0.5rem) * 0.75);
      background: transparent;
      color: var(--scion-text-muted, #64748b);
      cursor: pointer;
      font-size: 0.875rem;
      font-weight: 500;
      transition:
        background 0.15s ease,
        color 0.15s ease;
    }

    .mode-switch button:hover {
      background: var(--scion-surface, #ffffff);
      color: var(--scion-text, #1e293b);
    }

    .mode-switch button.active {
      background: var(--scion-primary, #3b82f6);
      color: var(--scion-primary-text, #ffffff);
    }

    .mode-switch button.active:hover {
      background: var(--scion-primary-hover, #2563eb);
    }

    .mode-switch button sl-icon {
      font-size: 1.125rem;
    }

    .mode-label {
      font-size: 0.875rem;
      font-weight: 500;
    }

    .terminals-split,
    .terminals-split > sl-tooltip,
    .terminals-dropdown {
      display: inline-flex;
      align-items: stretch;
    }
    .terminals-split > sl-tooltip > button {
      border-radius: calc(var(--scion-radius, 0.5rem) * 0.75) 0 0
        calc(var(--scion-radius, 0.5rem) * 0.75);
      padding-right: 0.625rem;
    }
    .mode-switch button.terminals-menu-trigger {
      padding: 0.5rem 0.4375rem;
      border-radius: 0 calc(var(--scion-radius, 0.5rem) * 0.75)
        calc(var(--scion-radius, 0.5rem) * 0.75) 0;
      border-left: 1px solid var(--scion-border, #e2e8f0);
      gap: 0;
    }
    .mode-switch button.terminals-menu-trigger.active {
      border-left-color: color-mix(in srgb, var(--scion-primary-text, #ffffff) 28%, transparent);
    }
    .mode-switch button.terminals-menu-trigger sl-icon {
      font-size: 0.75rem;
    }

    /* ------------------------------------------------------------------ */
    /* Chat unread badge: overlays the top-right of the mode icon. It is    */
    /* absolutely positioned, so it never adds height to the 60px header,   */
    /* and its right edge stays inside the gap before the "Chat" label so   */
    /* it never covers the word. A wider "99+" grows leftward over the icon. */
    /* ------------------------------------------------------------------ */
    .mode-icon {
      position: relative;
      display: inline-flex;
    }

    .chat-unread-badge {
      position: absolute;
      top: -7px;
      right: -4px;
      box-sizing: border-box;
      min-width: 16px;
      height: 16px;
      padding: 0 4px;
      border-radius: var(--scion-radius-full, 9999px);
      background: var(--sl-color-danger-600, #dc2626);
      box-shadow: 0 0 0 1px var(--scion-surface, #ffffff);
      color: var(--sl-color-neutral-0, #fff);
      font-size: 10px;
      font-weight: 600;
      line-height: 16px;
      text-align: center;
      white-space: nowrap;
      pointer-events: none;
    }

    /* Right column                                                        */
    .header-right {
      display: flex;
      align-items: center;
      gap: 0.75rem;
      justify-self: end;
      grid-column: 3;
      position: relative;
    }

    /* ------------------------------------------------------------------ */
    /* Palette button -- first child of .header-right, visible at every tier */
    /* ------------------------------------------------------------------ */
    /*
     * A plain native <button>, not <sl-icon-button>: Shoelace's icon button
     * does not forward host-level ARIA attributes (aria-haspopup,
     * aria-keyshortcuts) to the inner <button part="base"> that actually
     * takes focus and carries the accessible role, so they never reach the
     * accessibility tree. A real <button> carries its own attributes
     * directly. Sized/styled like .mode-trigger below, minus its border.
     */
    .palette-button {
      display: inline-flex;
      align-items: center;
      justify-content: center;
      width: 2rem;
      height: 2rem;
      padding: 0;
      border: none;
      border-radius: calc(var(--scion-radius, 0.5rem) * 0.75);
      background: transparent;
      color: var(--scion-text-muted, #64748b);
      cursor: pointer;
      transition:
        background 0.15s ease,
        color 0.15s ease;
    }

    /* Scoped to hover-capable devices, the same as .palette-option:hover in
       quick-palette.ts and for the same reason: on touch, :hover sticks
       after a tap until the next tap lands elsewhere — it would still be
       showing when the palette closes and focus returns to this button. */
    @media (hover: hover) {
      .palette-button:hover {
        background: var(--scion-bg-subtle, #f1f5f9);
        color: var(--scion-text, #1e293b);
      }
    }

    .palette-button sl-icon {
      font-size: 1.125rem;
    }

    /* A tap target of at least 44x44 on touch, where the compact 2rem
       (32px) desktop sizing above does not meet the minimum. Desktop keeps
       the compact sizing to match the other header icon buttons. */
    @media (hover: none) and (pointer: coarse) {
      .palette-button,
      .mode-trigger,
      .mode-switch button.terminals-menu-trigger {
        min-width: 44px;
        min-height: 44px;
      }

      .theme-switch-row {
        min-height: 44px;
      }
    }

    .wide-right {
      display: flex;
    }

    .compact-right {
      display: none;
      align-items: center;
      gap: 0.75rem;
    }

    /* In compact mode segments, hide the text labels (icon-only) */
    .compact-mode-segments .mode-label {
      display: none;
    }

    .compact-mode-dropdown {
      display: none;
    }

    /* ------------------------------------------------------------------ */
    /* Mode-selector dropdown trigger (compact narrow tier)                 */
    /* ------------------------------------------------------------------ */
    .mode-trigger {
      display: inline-flex;
      align-items: center;
      gap: 0.375rem;
      padding: 0.375rem 0.625rem;
      border: 1px solid var(--scion-border, #e2e8f0);
      border-radius: calc(var(--scion-radius, 0.5rem) * 0.75);
      background: transparent;
      color: var(--scion-text, #1e293b);
      cursor: pointer;
      font-size: 0.875rem;
      font-weight: 500;
      transition:
        background 0.15s ease,
        border-color 0.15s ease;
    }

    .mode-trigger:hover {
      background: var(--scion-bg-subtle, #f1f5f9);
      border-color: var(--scion-text-muted, #64748b);
    }

    .mode-trigger sl-icon {
      font-size: 1.125rem;
    }

    .mode-trigger .caret {
      font-size: 0.75rem;
      color: var(--scion-text-muted, #64748b);
    }

    .mode-dropdown-label {
      font-size: 0.875rem;
      font-weight: 500;
    }

    /* ------------------------------------------------------------------ */
    /* Account menu */
    /* ------------------------------------------------------------------ */

    .user-trigger {
      position: relative;
      display: grid;
      place-items: center;
      width: 2.25rem;
      height: 2.25rem;
      padding: 0;
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius-full, 9999px);
      background: var(--scion-bg-subtle);
      color: var(--scion-text);
      font: inherit;
      font-size: 0.875rem;
      font-weight: 600;
      cursor: pointer;
    }
    .user-trigger img {
      position: absolute;
      width: 100%;
      height: 100%;
      object-fit: cover;
      border-radius: inherit;
    }
    .account-name {
      padding: 0.5rem 1rem;
      max-width: 14rem;
      overflow: hidden;
      text-overflow: ellipsis;
      white-space: nowrap;
    }

    .theme-switch-row {
      display: flex;
      align-items: center;
      justify-content: space-between;
      gap: 0.75rem;
      width: 100%;
      padding: 0.5rem 1rem;
      border: none;
      background: transparent;
      font: inherit;
      font-size: 0.875rem;
      color: var(--scion-text, #1e293b);
      cursor: pointer;
      text-align: left;
    }

    .theme-switch-row:hover {
      background: var(--scion-bg-subtle, #f1f5f9);
    }

    .theme-switch-row:focus-visible {
      outline: 2px solid var(--scion-primary, #3b82f6);
      outline-offset: -2px;
      background: var(--scion-bg-subtle, #f1f5f9);
    }

    .theme-switch-label,
    .theme-switch {
      pointer-events: none;
    }

    .theme-switch {
      display: flex;
      align-items: center;
      gap: 0.375rem;
    }

    .theme-switch sl-icon {
      font-size: 0.9rem;
      color: var(--scion-text-muted, #64748b);
      transition: color 0.2s ease;
    }

    .theme-switch sl-icon.active-icon {
      color: var(--scion-primary, #3b82f6);
    }

    .toggle-track {
      position: relative;
      display: inline-block;
      width: 36px;
      height: 20px;
      background: var(--scion-border, #e2e8f0);
      border-radius: var(--scion-radius-full, 9999px);
      transition: background 0.2s ease;
    }

    .theme-switch-row:hover .toggle-track {
      background: var(--scion-text-muted, #94a3b8);
    }

    .toggle-track.dark,
    .theme-switch-row:hover .toggle-track.dark {
      background: var(--scion-primary, #3b82f6);
    }

    .toggle-knob {
      position: absolute;
      top: 2px;
      left: 2px;
      width: 16px;
      height: 16px;
      background: var(--scion-primary-text, #ffffff);
      border-radius: 50%;
      transition: transform 0.2s ease;
      pointer-events: none;
    }

    .toggle-track.dark .toggle-knob {
      transform: translateX(16px);
    }

    /* Small red dot indicating unread messages or notifications */
    .trigger-badge {
      position: absolute;
      top: 2px;
      right: 2px;
      width: 8px;
      height: 8px;
      border-radius: 50%;
      background: var(--scion-status-danger, #ef4444);
      pointer-events: none;
    }

    /* ------------------------------------------------------------------ */
    /* Icon badge wrapper + count badge for wide-layout icon buttons        */
    /* ------------------------------------------------------------------ */
    .icon-badge-wrapper {
      position: relative;
      display: inline-flex;
    }
    .icon-badge-wrapper .trigger-badge {
      min-width: 16px;
      width: auto;
      height: 16px;
      padding: 0 4px;
      border-radius: var(--scion-radius-full, 9999px);
      background: var(--sl-color-danger-600, #dc2626);
      color: var(--sl-color-neutral-0, #fff);
      font-size: 10px;
      font-weight: 600;
      line-height: 16px;
      text-align: center;
    }

    /* ------------------------------------------------------------------ */
    /* Menu-item count badge (e.g. "3" next to Messages)                   */
    /* ------------------------------------------------------------------ */
    .count-badge {
      display: inline-flex;
      align-items: center;
      justify-content: center;
      min-width: 18px;
      height: 18px;
      padding: 0 5px;
      border-radius: var(--scion-radius-full, 9999px);
      background: var(--scion-primary, #3b82f6);
      color: var(--scion-primary-text, #ffffff);
      font-size: 0.6875rem;
      font-weight: 700;
      line-height: 1;
    }

    /* Mode-selector shortcut hint (e.g. "⌘2") */
    .mode-shortcut {
      margin-left: 0.5rem;
      font-family: inherit;
      font-size: 0.75rem;
      color: var(--scion-text-muted, #64748b);
    }

    /* ------------------------------------------------------------------ */
    /* Sign-in link (when user is null)                                     */
    /* ------------------------------------------------------------------ */
    .sign-in-link {
      display: inline-flex;
      align-items: center;
      gap: 0.5rem;
      padding: 0.5rem 1rem;
      border-radius: var(--scion-radius, 0.5rem);
      background: var(--scion-primary, #3b82f6);
      color: var(--scion-primary-text, #ffffff);
      text-decoration: none;
      font-size: 0.875rem;
      font-weight: 500;
      transition: background 0.15s ease;
    }

    .sign-in-link:hover {
      background: var(--scion-primary-hover, #2563eb);
    }

    /* ------------------------------------------------------------------ */
    /* Tray container: zero-size absolute wrapper so hidden tray elements   */
    /* don't contribute flex items or gap in .header-right.                 */
    /* ------------------------------------------------------------------ */
    .tray-container {
      position: absolute;
      width: 0;
      height: 0;
      overflow: visible;
      pointer-events: none;
    }

    .tray-container > * {
      pointer-events: auto;
    }

    /* ================================================================== */
    /* Tier 2: Medium (<=1100px) -- icon-only segments + user dropdown      */
    /* ================================================================== */
    @media (max-width: 1100px) {
      :host {
        grid-template-columns: 1fr auto;
      }

      .wide-center {
        display: none;
      }

      .wide-right {
        display: none;
      }

      .compact-right {
        display: flex;
      }

      .header-right {
        grid-column: auto;
      }

      .compact-mode-segments {
        display: flex;
      }

      .compact-mode-dropdown {
        display: none;
      }

      /* Hide the mode dropdown label at this tier too */
      .mode-dropdown-label {
        display: none;
      }
    }

    /* ================================================================== */
    /* Tier 3: Narrow/mobile (<=768px) -- full dropdown                    */
    /* ================================================================== */
    @media (max-width: 768px) {
      .header-right {
        gap: 0.25rem;
      }
      .header-brand-logo {
        max-width: 100%;
      }
      .header-left {
        gap: 0.375rem;
      }
      :host {
        grid-template-columns: minmax(0, 1fr) auto;
      }

      .compact-mode-segments {
        display: none;
      }

      .compact-mode-dropdown {
        display: flex;
      }
    }

    @media (max-width: 360px) {
      .header-right {
        gap: 0.125rem;
      }
    }

    @media (max-width: 420px) {
      .logo-text {
        position: absolute;
        width: 1px;
        height: 1px;
        overflow: hidden;
        clip-path: inset(50%);
      }
    }
  `;

  // =========================================================================
  // Render
  // =========================================================================

  override render(): TemplateResult {
    const brand = getBranding();
    const subtitle = brand?.subtitle ? html`<small>${brand.subtitle}</small>` : nothing;
    return html`
      <div class="header-left">
        ${this.showMobileMenu
          ? html`
              <button
                class="mobile-menu-btn"
                @click=${(): void => this.handleMobileMenuClick()}
                aria-expanded=${this.mobile.matches ? nothing : String(!this.railCollapsed)}
                aria-label=${this.menuLabel()}
                title=${this.menuLabel()}
              >
                <sl-icon name="list" style="font-size: 1.25rem;"></sl-icon>
              </button>
            `
          : ''}
        <div class="logo">
          ${brand?.logoLight || brand?.logoDark
            ? html`<div class="brand-logo-wrap">
                ${renderBrandLogoImages('header-brand-logo')}${subtitle}
              </div>`
            : html`<div class="logo-icon">${renderCompactBrandMark()}</div>
                <div class="logo-text"><strong>${getBrandName()}</strong>${subtitle}</div>`}
        </div>
        ${this.isChatView() || this.isTerminalView()
          ? html`<h1 class="page-title">${this.pageTitle}</h1>`
          : nothing}
      </div>

      <!-- Wide center column: segmented mode switch with labels (>1100px) -->
      <div class="wide-center">${this.renderModeSwitch('.wide-center')}</div>

      <div class="header-right">
        ${this.renderVoiceToolbarControl()} ${this.renderPaletteButton()}
        <!-- Wide layout (>1100px): notification bell -->
        <div class="wide-right header-actions">
          ${this.user
            ? html`
                <sl-tooltip content="Notifications">
                  <span class="icon-badge-wrapper">
                    <sl-icon-button
                      name="bell"
                      label="Notifications"
                      @click=${(): void => this.openNotificationTray()}
                    ></sl-icon-button>
                    ${this.notificationCount > 0
                      ? html`<span class="trigger-badge">${this.notificationCount}</span>`
                      : nothing}
                  </span>
                </sl-tooltip>
              `
            : nothing}
        </div>
        <!-- Compact layout (<=1100px): mode segments/dropdown -->
        <div class="compact-right">
          <div class="compact-mode-segments">
            ${this.renderModeSwitch('.compact-mode-segments')}
          </div>
          <div class="compact-mode-dropdown">${this.renderModeDropdown()}</div>
        </div>
        ${this.user
          ? this.renderUserDropdown()
          : html`
              <sl-icon-button
                name=${this.isDark ? 'sun' : 'moon'}
                label=${this.isDark ? 'Switch to light mode' : 'Switch to dark mode'}
                @click=${this.toggleTheme}
              ></sl-icon-button>
              <a href="/auth/login" class="sign-in-link">
                <sl-icon name="box-arrow-in-right"></sl-icon>
                Sign in
              </a>
            `}

        <!-- Tray components: triggers hidden, panels open programmatically -->
        <div class="tray-container">
          <scion-notification-tray .user=${this.user}></scion-notification-tray>
        </div>
      </div>
    `;
  }

  // =========================================================================
  // Palette button -- opens a graph view's "Jump to agent" palette from the
  // header while one is on screen. The chat and terminal views have none
  // here: each opens its palette from a labelled button pinned to the bottom
  // of its own list column (the chat page's spaces rail, and on phones its
  // members column too; TerminalWorkspaceRoot.buildRailFooter).
  // =========================================================================

  /**
   * The header's palette button. Renders as a single element shared by every
   * responsive tier (positioned via `.header-right`'s own flex layout, see
   * the render() call site) rather than duplicated per tier. Visible on
   * every width when signed in while a graph view offers its palette:
   * narrow screens need it most since they have no keyboard shortcut, but
   * desktop keeps it too, both to discover the shortcut (via the tooltip)
   * and for a pointer/trackpad user who would rather click than reach for a
   * chord.
   */
  private renderPaletteButton(): TemplateResult | typeof nothing {
    if (!this.user) return nothing;
    if (this.isChatView() || this.isTerminalView() || !this.graphPaletteAvailable) return nothing;

    const isTouch = this.touchPrimary.isTouch;
    const isMac = isMacPlatform();
    const shortcutLabel = isMac ? '⌘K' : 'Ctrl+K';
    const ariaKeyshortcuts = isMac ? 'Meta+K' : 'Control+K';

    return html`
      <sl-tooltip content=${`Jump to agent (${shortcutLabel})`} ?disabled=${isTouch}>
        <button
          type="button"
          class="palette-button"
          aria-label="Open Jump to agent"
          aria-haspopup="dialog"
          aria-keyshortcuts=${isTouch ? nothing : ariaKeyshortcuts}
          @click=${this.handlePaletteButtonClick}
        >
          <sl-icon name="compass" aria-hidden="true"></sl-icon>
        </button>
      </sl-tooltip>
    `;
  }

  /**
   * iOS and macOS Safari do not focus a `<button>` on click, so without this
   * the deep active element the graph palette host captures as "what to
   * restore focus to" would be whatever was focused before the click — which
   * could be a text field, popping the on-screen keyboard back open the
   * instant the palette closes. Focusing the button explicitly first, before
   * dispatching, makes capture reliably see this button instead.
   */
  private handlePaletteButtonClick(e: Event): void {
    const btn = e.currentTarget as HTMLElement;
    btn.focus({ preventScroll: true });
    this.dispatchEvent(
      new CustomEvent(GRAPH_PALETTE_OPEN_REQUEST_EVENT, { bubbles: true, composed: true })
    );
  }

  // =========================================================================
  // Mode switch (segmented control) -- wide + medium tiers
  // =========================================================================

  /**
   * Inline segmented control for switching between Console / Chat /
   * Terminals modes. Used in the wide center column (with labels) and in the
   * compact medium tier (icon-only via CSS), both with the Terminals chevron
   * split-button.
   */
  private renderModeSwitch(scope: string): TemplateResult {
    const chatEnabled = isFeatureEnabled(NATIVE_CHAT_FLAG);
    const voiceEnabled = voiceModeEnabled();

    const isChat = this.isChatView();
    const isVoice = this.isVoiceView();
    const isTerminal = this.isTerminalView();
    const terminalsLabel = `Terminals (${this.terminalSessionCount})`;
    const dashboardHint = this.modeShortcutHint('dashboard');
    const chatHint = this.modeShortcutHint('chat');
    const terminalsHint = this.modeShortcutHint('terminals');

    return html`
      <div class="mode-switch" role="group" aria-label="Switch view">
        <sl-tooltip content=${withHint('Console', dashboardHint)}>
          <button
            class=${!isChat && !isVoice && !isTerminal ? 'active' : ''}
            data-mode="dashboard"
            @click=${(): void => {
              void this.handleModeSwitch('dashboard');
            }}
            aria-label="Console"
            aria-keyshortcuts=${dashboardHint?.aria ?? nothing}
          >
            <sl-icon name="grid-1x2"></sl-icon>
            <span class="mode-label">Console</span>
          </button>
        </sl-tooltip>
        ${chatEnabled
          ? html`
              <sl-tooltip content=${withHint(this.chatLabel(), chatHint)}>
                <button
                  class=${isChat ? 'active' : ''}
                  data-mode="chat"
                  @click=${(): void => {
                    void this.handleModeSwitch('chat');
                  }}
                  aria-label=${this.chatLabel()}
                  aria-keyshortcuts=${chatHint?.aria ?? nothing}
                >
                  <span class="mode-icon">
                    <sl-icon name="chat-dots"></sl-icon>
                    ${this.renderChatUnreadBadge()}
                  </span>
                  <span class="mode-label">Chat</span>
                </button>
              </sl-tooltip>
            `
          : ''}
        ${voiceEnabled
          ? html`
              <sl-tooltip content="Live Assistant">
                <button
                  class=${isVoice ? 'active' : ''}
                  data-mode="voice"
                  @click=${(): void => {
                    void this.handleModeSwitch('voice');
                  }}
                  aria-label="Live Assistant"
                >
                  <sl-icon name="voice-cadence"></sl-icon>
                  <span class="mode-label">Live</span>
                </button>
              </sl-tooltip>
            `
          : ''}
        <div class="terminals-split">
          <sl-tooltip content=${withHint(terminalsLabel, terminalsHint)}>
            <button
              class=${isTerminal ? 'active' : ''}
              data-mode="terminals"
              @click=${(): void => {
                void this.handleModeSwitch('terminals');
              }}
              aria-label=${terminalsLabel}
              aria-keyshortcuts=${terminalsHint?.aria ?? nothing}
            >
              <sl-icon name="terminal"></sl-icon>
              <span class="mode-label">Terminals</span>
            </button>
          </sl-tooltip>
          ${this.renderTerminalsDropdown(isTerminal, scope)}
        </div>
      </div>
    `;
  }

  private terminalsMenuCtx(): {
    currentPath: string;
    userId: string;
    sessions: readonly TerminalSessionSummary[];
    focusedAgentId: string | null;
  } {
    return {
      currentPath: this.currentPath,
      userId: this.user?.id ?? '',
      sessions: this.terminalSessions,
      focusedAgentId: this.terminalFocusedAgentId,
    };
  }

  private renderTerminalsDropdown(isTerminal: boolean, scope: string): TemplateResult {
    const mod = this.terminalsMenuMounted ? this.terminalsMenuMod : null;
    if (mod) {
      return mod.renderMountedTerminalsDropdown({
        ...this.terminalsMenuCtx(),
        isTerminal,
        open: this.terminalsMenuOpenScope === scope,
        root: this.shadowRoot,
        setOpen: (open: boolean): void => {
          if (open) this.terminalsMenuOpenScope = scope;
          else if (this.terminalsMenuOpenScope === scope) this.terminalsMenuOpenScope = null;
        },
      });
    }
    return html`<button
      type="button"
      class="terminals-menu-trigger ${isTerminal ? 'active' : ''}"
      title="Open terminals menu"
      aria-label="Open terminals menu"
      aria-haspopup="menu"
      aria-expanded="false"
      @click=${(): void => {
        void this.openTerminalsMenu(scope, 'none');
      }}
      @keydown=${(e: KeyboardEvent): void => {
        const k = e.key;
        const focus =
          k === 'Enter' || k === ' ' || k === 'ArrowDown' || k === 'Home'
            ? 'first'
            : k === 'ArrowUp' || k === 'End'
              ? 'last'
              : null;
        if (!focus) return;
        e.preventDefault();
        void this.openTerminalsMenu(scope, focus);
      }}
    >
      <sl-icon name="chevron-down" aria-hidden="true"></sl-icon>
    </button>`;
  }

  private async ensureTerminalsMenuMod(): Promise<HeaderTerminalsMenuMod | null> {
    const mod = this.terminalsMenuMod ?? (await preloadHeaderTerminalsMenu());
    if (!this.isConnected) return null;
    this.terminalsMenuMod = mod;
    mod.ensureTerminalsMenuStyles(this.shadowRoot);
    this.unsubscribeTerminalsMenu ??= mod.subscribeCurrentAgentChanges(
      this.handleCurrentAgentChanged
    );
    return mod;
  }

  private async openTerminalsMenu(
    scope: string,
    focusTarget: 'none' | 'first' | 'last'
  ): Promise<void> {
    const mod = await this.ensureTerminalsMenuMod();
    if (!mod) return;
    this.terminalsMenuMounted = true;
    this.terminalsMenuOpenScope = scope;
    await this.updateComplete;
    mod.syncTerminalsTriggerAria(this.shadowRoot);
    mod.openMountedTerminalsDropdown(this.shadowRoot, scope, focusTarget);
  }

  private async openNarrowTerminals(): Promise<void> {
    if (this.isTerminalView()) return;
    const mod = await this.ensureTerminalsMenuMod();
    if (mod) this.narrowTerminalsMounted = true;
  }

  // =========================================================================
  // Mode-selector dropdown -- narrow tier
  // =========================================================================

  /**
   * Dropdown for switching between Console / Chat / Terminals modes.
   */
  private renderModeDropdown(): TemplateResult {
    const chatEnabled = isFeatureEnabled(NATIVE_CHAT_FLAG);
    const voiceEnabled = voiceModeEnabled();

    const { icon, label } = this.getCurrentMode();
    const isChat = this.isChatView();
    const isVoice = this.isVoiceView();
    const isTerminal = this.isTerminalView();

    return html`
      <sl-dropdown
        @sl-show=${(): void => {
          void this.openNarrowTerminals();
        }}
      >
        <button
          slot="trigger"
          class="mode-trigger"
          aria-label=${this.chatUnreadShown() > 0
            ? `Switch view mode, ${this.chatUnreadPhrase()}`
            : 'Switch view mode'}
        >
          <span class="mode-icon">
            <sl-icon name=${icon}></sl-icon>
            ${chatEnabled ? this.renderChatUnreadBadge() : nothing}
          </span>
          <span class="mode-dropdown-label">${label}</span>
          <sl-icon class="caret" name="chevron-down"></sl-icon>
        </button>
        <sl-menu
          @sl-select=${(e: CustomEvent<{ item: SlCheckboxMenuItem }>): void =>
            this.handleModeSelect(e)}
        >
          <sl-menu-item
            type="checkbox"
            value="dashboard"
            ?checked=${!isChat && !isVoice && !isTerminal}
          >
            <sl-icon slot="prefix" name="grid-1x2"></sl-icon>
            Console ${this.renderMenuShortcutHint('dashboard')}
          </sl-menu-item>
          ${chatEnabled
            ? html`
                <sl-menu-item type="checkbox" value="chat" ?checked=${isChat}>
                  <sl-icon slot="prefix" name="chat-dots"></sl-icon>
                  Chat
                  ${this.chatUnreadShown() > 0
                    ? html`<span
                        slot="suffix"
                        class="count-badge chat-count"
                        aria-label=${this.chatUnreadPhrase()}
                        >${formatBadgeCount(this.chatUnreadShown())}</span
                      >`
                    : ''}
                  ${this.renderMenuShortcutHint('chat')}
                </sl-menu-item>
              `
            : ''}
          ${voiceEnabled
            ? html`
                <sl-menu-item type="checkbox" value="voice" ?checked=${isVoice}>
                  <sl-icon slot="prefix" name="voice-cadence"></sl-icon>
                  Live ${this.renderLiveCount()}
                </sl-menu-item>
              `
            : ''}
          <sl-menu-item type="checkbox" value="terminals" ?checked=${isTerminal}>
            <sl-icon slot="prefix" name="terminal"></sl-icon>
            Terminals
            ${this.terminalSessionCount > 0
              ? html`<span slot="suffix" class="count-badge">${this.terminalSessionCount}</span>`
              : ''}
            ${this.renderMenuShortcutHint('terminals')}
          </sl-menu-item>
          ${!isTerminal && this.narrowTerminalsMounted && this.terminalsMenuMod
            ? this.terminalsMenuMod.renderNarrowTerminalsSection(this.terminalsMenuCtx())
            : nothing}
        </sl-menu>
      </sl-dropdown>
    `;
  }

  /** The unread conversation count to show: none when signed out. */
  private chatUnreadShown(): number {
    return this.user ? this.chatUnreadCount : 0;
  }

  /** "3 unread conversations", for accessible labels. */
  private chatUnreadPhrase(): string {
    const n = this.chatUnreadShown();
    return `${n} unread conversation${n === 1 ? '' : 's'}`;
  }

  /** Pending Live count (lazy element; renders nothing at zero). */
  private renderLiveCount(): TemplateResult {
    ensureVoiceMicButtonLoaded(); // also registers the count element
    return html`<scion-voice-live-count slot="suffix"></scion-voice-live-count>`;
  }

  /** The chat selector's accessible label and tooltip. */
  private chatLabel(): string {
    return this.chatUnreadShown() > 0 ? `Chat, ${this.chatUnreadPhrase()}` : 'Chat';
  }

  /** The count badge over the chat icon, or nothing at zero. */
  private renderChatUnreadBadge(): TemplateResult | typeof nothing {
    const n = this.chatUnreadShown();
    if (n <= 0) return nothing;
    return html`<span class="chat-unread-badge" aria-hidden="true">${formatBadgeCount(n)}</span>`;
  }

  /** Shortcut hint shown at the end of a mode-selector menu item. */
  private renderMenuShortcutHint(mode: ViewModeTarget): TemplateResult | typeof nothing {
    const hint = this.modeShortcutHint(mode);
    if (!hint) return nothing;
    return html`<kbd slot="suffix" class="mode-shortcut">${hint.label}</kbd>`;
  }

  /** Icon and label for the currently active mode. */
  private getCurrentMode(): { icon: string; label: string } {
    if (this.isChatView()) return { icon: 'chat-dots', label: 'Chat' };
    if (this.isVoiceView()) return { icon: 'voice-cadence', label: 'Live' };
    if (this.isTerminalView()) return { icon: 'terminal', label: 'Terminals' };
    return { icon: 'grid-1x2', label: 'Console' };
  }

  /** Handle mode selection from the dropdown menu. */
  private handleModeSelect(e: CustomEvent<{ item: SlCheckboxMenuItem }>): void {
    const item = e.detail.item;
    const value = item.value;
    if (value === 'dashboard' || value === 'chat' || value === 'voice' || value === 'terminals') {
      const currentMode = this.isChatView()
        ? 'chat'
        : this.isVoiceView()
          ? 'voice'
          : this.isTerminalView()
            ? 'terminals'
            : 'dashboard';
      syncSingleSelectMenuChecked(item, value === currentMode);
      void this.handleModeSwitch(value);
    } else {
      this.terminalsMenuMod?.selectNarrowTerminalValue(value);
    }
  }

  // =========================================================================
  // Account menu shared by all widths
  // =========================================================================

  /**
   * Dropdown consolidating notifications, profile, help, and
   * sign-out into a single avatar button.
   */
  private renderUserDropdown(): TemplateResult {
    const hasUnread = !this.wide.matches && this.notificationCount > 0;

    return html`
      <sl-dropdown class="user-dropdown">
        <button slot="trigger" class="user-trigger" aria-label="Account menu">
          ${(this.user?.name || this.user?.email || '?').trim().slice(0, 1).toUpperCase()}
          ${this.user?.avatar
            ? html`<img
                src=${this.user.avatar}
                alt=""
                referrerpolicy="no-referrer"
                @error=${(e: Event) => {
                  (e.currentTarget as HTMLImageElement).hidden = true;
                }}
                @load=${(e: Event) => {
                  (e.currentTarget as HTMLImageElement).hidden = false;
                }}
              />`
            : nothing}
          ${hasUnread ? html`<span class="trigger-badge"></span>` : ''}
        </button>
        <sl-menu
          @sl-select=${(e: CustomEvent<{ item: { value: string } }>): void =>
            this.handleUserMenuSelect(e)}
        >
          <div class="account-name">${this.user?.name || this.user?.email}</div>
          ${this.wide.matches
            ? nothing
            : html`<sl-menu-item value="notifications">
                <sl-icon slot="prefix" name="bell"></sl-icon>
                Notifications
                ${this.notificationCount > 0
                  ? html`<span slot="suffix" class="count-badge">${this.notificationCount}</span>`
                  : ''}
              </sl-menu-item>`}

          <sl-divider></sl-divider>

          <sl-menu-item value="profile">
            <sl-icon slot="prefix" name="person"></sl-icon>
            Profile
          </sl-menu-item>
          <sl-menu-item value="help">
            <sl-icon slot="prefix" name="question-circle"></sl-icon>
            Help
          </sl-menu-item>
          <button
            type="button"
            role="menuitemcheckbox"
            class="theme-switch-row"
            aria-checked=${String(this.isDark)}
            aria-label="Theme, toggle dark mode"
            @click=${(e: Event): void => {
              e.stopPropagation();
              this.toggleTheme();
            }}
            @keydown=${(e: KeyboardEvent): void => {
              if (e.key === 'Enter' || e.key === ' ') {
                // Handle Enter/Space natively on the button without sl-menu
                // double-triggering click or emitting sl-select.
                e.stopPropagation();
              }
            }}
          >
            <span class="theme-switch-label" aria-hidden="true">Theme</span>
            <span class="theme-switch" aria-hidden="true">
              <sl-icon
                name="sun"
                class=${this.isDark ? '' : 'active-icon'}
                aria-hidden="true"
              ></sl-icon>
              <span class="toggle-track ${this.isDark ? 'dark' : ''}">
                <span class="toggle-knob"></span>
              </span>
              <sl-icon
                name="moon"
                class=${this.isDark ? 'active-icon' : ''}
                aria-hidden="true"
              ></sl-icon>
            </span>
          </button>
          <sl-divider></sl-divider>

          <sl-menu-item value="logout">
            <sl-icon slot="prefix" name="box-arrow-right"></sl-icon>
            Sign Out
          </sl-menu-item>
        </sl-menu>
      </sl-dropdown>
    `;
  }

  /** Route user-dropdown menu selections to the correct handler. */
  private handleUserMenuSelect(e: CustomEvent<{ item: { value: string } }>): void {
    const value = e.detail.item.value;

    switch (value) {
      case 'notifications':
        // Close dropdown first, then open the tray after a frame
        this.closeUserDropdown();
        requestAnimationFrame(() => this.openNotificationTray());
        break;

      case 'profile':
        this.dispatchEvent(
          new CustomEvent('nav-click', {
            detail: { path: '/profile' },
            bubbles: true,
            composed: true,
          })
        );
        break;

      case 'help':
        openInNewTab(DOCS_URL, 'noopener,noreferrer');
        break;

      case 'logout':
        this.handleLogout();
        break;
    }
  }

  /** Programmatically close the user dropdown. */
  private closeUserDropdown(): void {
    const dropdown = this.shadowRoot?.querySelector('.user-dropdown') as
      | { hide: () => void }
      | null
      | undefined;
    dropdown?.hide();
  }

  // =========================================================================
  // Tray integration
  // =========================================================================

  // ----------------------------------------------------------------------
  // COUPLING: notification-tray.ts (.bell-btn)
  // If the tray renames this selector, update the references in
  // openNotificationTray() and hideTrayTriggers() below. The badge count
  // arrives through TRAY_COUNT_EVENT.
  // TODO: Add a public toggle() method to the tray component so the header
  // does not need to pierce its shadow DOM.
  // ----------------------------------------------------------------------

  /**
   * Loads `<scion-notification-tray>` lazily and hides its internal trigger
   * button as soon as the upgraded element completes its first render.
   */
  private async ensureNotificationTrayLoaded(): Promise<void> {
    if (!notificationTrayLoaded && !customElements.get('scion-notification-tray')) {
      try {
        await preloadNotificationTray();
      } catch {
        return;
      }
    } else {
      notificationTrayLoaded = true;
    }
    if (!this.isConnected) return;
    await this.updateComplete;
    const tray = this.shadowRoot?.querySelector('scion-notification-tray') as
      | (HTMLElement & { updateComplete?: Promise<boolean> })
      | null;
    if (tray?.updateComplete) {
      await tray.updateComplete;
    }
    if (this.isConnected) {
      this.hideTrayTriggers();
    }
  }

  /**
   * Programmatically open the notification tray by clicking its (hidden)
   * trigger button. This reuses the tray's own toggle logic, including the
   * click-outside handler and data refresh.
   */
  private openNotificationTray(): void {
    const clickTrayBtn = (): void => {
      const tray = this.shadowRoot?.querySelector('scion-notification-tray');
      if (!tray) return;
      const btn = tray.shadowRoot?.querySelector('.bell-btn') as HTMLElement | null;
      btn?.click();
    };
    if (notificationTrayLoaded || customElements.get('scion-notification-tray')) {
      notificationTrayLoaded = true;
      clickTrayBtn();
      return;
    }
    void this.ensureNotificationTrayLoaded().then(() => {
      if (this.isConnected) clickTrayBtn();
    });
  }

  /**
   * Hide the tray trigger button from layout, focus and the accessibility
   * tree, while leaving them functional for programmatic clicks (a
   * synthetic `.click()` still fires on a `display: none` element). The
   * panels (siblings of the buttons in the tray's shadow DOM) are
   * unaffected — the header's own icon buttons are the only visible,
   * properly-sized trigger for these actions.
   */
  private hideTrayTriggers(): void {
    const hide = (el: HTMLElement | null): void => {
      if (!el) return;
      el.style.display = 'none';
    };

    const notifTray = this.shadowRoot?.querySelector('scion-notification-tray');

    hide(notifTray?.shadowRoot?.querySelector('.bell-btn') as HTMLElement | null);
  }

  /**
   * Sets the bell badge count from the tray's count event. The tray
   * dispatches one whenever its list changes, so the badge follows the
   * tray's list, however long a fetch takes.
   */
  private readonly handleTrayCount = (event: Event): void => {
    const detail = (event as CustomEvent<TrayCountDetail>).detail;
    if (!detail) return;
    if (detail.source === 'notifications') this.notificationCount = Math.max(0, detail.count);
  };

  /** Follows the page-wide unread conversation count. */
  private readonly handleChatUnreadCount = (event: Event): void => {
    const count = (event as CustomEvent<ChatUnreadCountDetail>).detail?.count ?? 0;
    this.chatUnreadCount = Math.max(0, count);
  };

  private readonly handleVoiceExperimentChanged = (): void => {
    this.requestUpdate();
  };

  private renderVoiceToolbarControl(): TemplateResult | typeof nothing {
    if (!voiceModeEnabled() || this.suppressVoiceControl) return nothing;
    ensureVoiceMicButtonLoaded();
    return html`<scion-voice-mic-button
      ?suppress-stop=${this.isVoiceView()}
    ></scion-voice-mic-button>`;
  }

  // =========================================================================
  // View helpers
  // =========================================================================

  /**
   * Whether the header is rendering above the chat view.
   */
  private isChatView(): boolean {
    const path = this.currentPath || window.location.pathname;
    return path.startsWith('/chat');
  }

  private isVoiceView(): boolean {
    const path = (this.currentPath || window.location.pathname).split('?')[0];
    return path === '/voice' || path === '/voice/';
  }

  private isTerminalView(): boolean {
    // Strip the query string first: `currentPath` is the router's raw path
    // argument, which — for the multi-pane URL form (`/terminals?lv=1&...`)
    // — still carries it, and `=== '/terminals'` would otherwise never
    // match a bare multi-pane URL at all.
    const path = (this.currentPath || window.location.pathname).split('?')[0];
    return path === '/terminals' || path.startsWith('/terminals/');
  }

  // =========================================================================
  // Mode switch navigation
  // =========================================================================

  /**
   * Navigate to the given mode, preserving project context when possible.
   *
   * Dashboard -> Chat:  /projects/:id/... -> /chat/space/:id
   * Chat -> Dashboard:  /chat/space/:id/... -> /projects/:id
   *                     /chat/:slug/...     -> (resolve slug) -> /projects/:id
   *                     /chat/dm/...        -> / (no project context)
   *
   * Uses the same nav-click event as the sidebar so the router handles it
   * identically in both the app and chat shells.
   */
  private async handleModeSwitch(
    targetMode: 'dashboard' | 'chat' | 'voice' | 'terminals'
  ): Promise<void> {
    const currentPath = this.currentPath || window.location.pathname;
    let target: string;

    if (targetMode === 'terminals') {
      target = '/terminals';
    } else if (targetMode === 'voice') {
      target = '/voice';
    } else if (targetMode === 'chat') {
      if (rememberedModePaths.chat && rememberedModePaths.chat.startsWith('/chat')) {
        target = rememberedModePaths.chat;
      } else {
        // Dashboard -> Chat: carry the project ID into a space URL.
        const projectId = projectIdFromDashboardPath(currentPath);
        target = projectId ? `/chat/space/${encodeURIComponent(projectId)}` : '/chat';
      }
    } else {
      if (rememberedModePaths.dashboard && !rememberedModePaths.dashboard.startsWith('/chat')) {
        target = rememberedModePaths.dashboard;
      } else {
        // Chat -> Dashboard: resolve project ID from the chat URL.
        const projectId = projectIdFromChatSpacePath(currentPath);
        if (projectId) {
          target = `/projects/${encodeURIComponent(projectId)}`;
        } else {
          const slug = slugFromChatPath(currentPath);
          if (slug) {
            const resolvedId = await this.resolveProjectIdBySlug(slug);
            target = resolvedId ? `/projects/${encodeURIComponent(resolvedId)}` : '/';
          } else {
            target = '/';
          }
        }
      }
    }

    // Guard: component may have disconnected during async slug resolution.
    if (!this.isConnected) return;

    this.dispatchEvent(
      new CustomEvent('nav-click', {
        detail: { path: target },
        bubbles: true,
        composed: true,
      })
    );
  }

  /**
   * Look up a project by slug via the projects API, returning the project ID
   * or an empty string when the slug cannot be resolved.
   */
  private async resolveProjectIdBySlug(slug: string): Promise<string> {
    try {
      const res = await apiFetch(`/api/v1/projects?slug=${encodeURIComponent(slug)}&limit=1`);
      if (res.ok) {
        const data = (await res.json()) as { projects?: Project[] };
        return data.projects?.[0]?.id ?? '';
      }
    } catch {
      // Slug resolution is best-effort; fall back to the top-level view.
    }
    return '';
  }

  // =========================================================================
  // Lifecycle
  // =========================================================================

  override connectedCallback(): void {
    super.connectedCallback();
    this.wide.addEventListener?.('change', this.onBreakpoint);
    this.mobile.addEventListener?.('change', this.onBreakpoint);
    const saved = localStorage.getItem('scion-theme');
    const prefersDark = window.matchMedia('(prefers-color-scheme: dark)').matches;
    this.isDark = saved ? saved === 'dark' : prefersDark;

    // Ensure the root element reflects the resolved theme so that Shoelace
    // components and CSS custom properties pick up the correct mode.
    const root = document.documentElement;
    if (this.isDark) {
      root.setAttribute('data-theme', 'dark');
      root.classList.add('sl-theme-dark');
    } else {
      root.setAttribute('data-theme', 'light');
      root.classList.remove('sl-theme-dark');
    }
    const terminalSnap = getTerminalWorkspaceSnapshot();
    this.terminalSessionCount = terminalSnap.count;
    this.terminalSessions = terminalSnap.sessions;
    this.terminalFocusedAgentId = terminalSnap.focusedAgentId;
    window.addEventListener(
      TERMINAL_SESSION_COUNT_EVENT,
      this.handleTerminalSessionCount as EventListener
    );
    if (this.terminalsMenuMod && (this.terminalsMenuMounted || this.narrowTerminalsMounted)) {
      this.unsubscribeTerminalsMenu ??= this.terminalsMenuMod.subscribeCurrentAgentChanges(
        this.handleCurrentAgentChanged
      );
    }
    this.graphPaletteAvailable = isGraphPaletteAvailable();
    window.addEventListener(GRAPH_PALETTE_AVAILABILITY_EVENT, this.handleGraphPaletteAvailability);
    this.rememberModePath();

    // The trays sit in this shadow root; their composed count events reach
    // the host.
    this.addEventListener(TRAY_COUNT_EVENT, this.handleTrayCount);
    this.chatUnreadCount = chatUnread.count;
    window.addEventListener(CHAT_UNREAD_COUNT_EVENT, this.handleChatUnreadCount);
    window.addEventListener(FEATURE_FLAGS_CHANGED_EVENT, this.handleVoiceExperimentChanged);

    this.viewModeShortcutsEnabled = areViewModeShortcutsEnabled();
    window.addEventListener(VIEW_MODE_SHORTCUTS_CHANGED_EVENT, this.handleViewModeShortcutsChanged);
    window.addEventListener('storage', this.handleViewModeShortcutsStorage);
    window.addEventListener('keydown', this.handleViewModeShortcut, true);
    this.unsubscribeCurrentUser = onCurrentUserUpdated((u) => {
      if (this.user && this.user.id === u.id) {
        this.user = { ...this.user, name: u.displayName };
      }
    });

    if (this.user) {
      void this.ensureNotificationTrayLoaded();
    }
  }

  private unsubscribeCurrentUser: (() => void) | null = null;

  override disconnectedCallback(): void {
    this.wide.removeEventListener?.('change', this.onBreakpoint);
    this.mobile.removeEventListener?.('change', this.onBreakpoint);
    super.disconnectedCallback();
    this.unsubscribeCurrentUser?.();
    this.unsubscribeCurrentUser = null;
    window.removeEventListener(
      TERMINAL_SESSION_COUNT_EVENT,
      this.handleTerminalSessionCount as EventListener
    );
    this.unsubscribeTerminalsMenu?.();
    this.unsubscribeTerminalsMenu = null;
    window.removeEventListener(
      GRAPH_PALETTE_AVAILABILITY_EVENT,
      this.handleGraphPaletteAvailability
    );
    this.removeEventListener(TRAY_COUNT_EVENT, this.handleTrayCount);
    window.removeEventListener(CHAT_UNREAD_COUNT_EVENT, this.handleChatUnreadCount);
    window.removeEventListener(FEATURE_FLAGS_CHANGED_EVENT, this.handleVoiceExperimentChanged);
    window.removeEventListener(
      VIEW_MODE_SHORTCUTS_CHANGED_EVENT,
      this.handleViewModeShortcutsChanged
    );
    window.removeEventListener('storage', this.handleViewModeShortcutsStorage);
    window.removeEventListener('keydown', this.handleViewModeShortcut, true);
  }

  override firstUpdated(): void {
    // Give the tray components a frame to finish their first render so
    // their shadow DOMs are ready, then hide their trigger buttons.
    requestAnimationFrame(() => {
      this.hideTrayTriggers();
    });
  }

  override willUpdate(changedProperties: Map<string, unknown>): void {
    if (changedProperties.has('user')) this.resetCountsOnUserChange();
  }

  override updated(changedProperties: Map<string, unknown>): void {
    if (changedProperties.has('currentPath')) this.rememberModePath();
    if (changedProperties.has('user') && this.user) {
      void this.ensureNotificationTrayLoaded();
    }
    if (this.terminalsMenuMounted) {
      queueMicrotask(() => this.terminalsMenuMod?.syncTerminalsTriggerAria(this.shadowRoot));
    }
  }

  /**
   * Clears the bell count when the signed-in user id changes, so the badge
   * never shows the previous user's count. The tray clears its list in its
   * own next update, a render later than this one; clearing here keeps that
   * render from pairing the new user with the old count. The tray's count
   * events then fill the badge in. A new user object with the same id keeps
   * the count. (The chat count is page-wide and hidden while signed out.)
   */
  private resetCountsOnUserChange(): void {
    const id = this.user?.id ?? null;
    if (id === this.countsUserId) return;
    this.countsUserId = id;
    this.notificationCount = 0;
  }

  // =========================================================================
  // Event handlers
  // =========================================================================

  private readonly handleTerminalSessionCount = (
    event: CustomEvent<Partial<TerminalSessionCountDetail>>
  ): void => {
    const detail = event.detail;
    const count = Math.max(0, detail?.count ?? 0);
    this.terminalSessionCount = count;
    if (detail && Array.isArray(detail.sessions)) {
      this.terminalSessions = detail.sessions;
    } else if (count === 0) {
      this.terminalSessions = [];
    }
    if (detail && 'focusedAgentId' in detail) {
      this.terminalFocusedAgentId = detail.focusedAgentId ?? null;
    } else if (count === 0) {
      this.terminalFocusedAgentId = null;
    }
  };

  private readonly handleCurrentAgentChanged = (): void => {
    this.requestUpdate();
  };

  private readonly handleGraphPaletteAvailability = (): void => {
    this.graphPaletteAvailable = isGraphPaletteAvailable();
  };

  private readonly handleViewModeShortcutsChanged = (): void => {
    this.viewModeShortcutsEnabled = areViewModeShortcutsEnabled();
  };

  /** Picks up the preference when another tab of this browser changes it. */
  private readonly handleViewModeShortcutsStorage = (e: StorageEvent): void => {
    if (!isViewModeShortcutsStorageEvent(e)) return;
    this.viewModeShortcutsEnabled = areViewModeShortcutsEnabled();
  };

  /**
   * Cmd+1/2/3 (macOS) or Ctrl+1/2/3 switches view mode exactly as the mode
   * switch does. Registered on window in the capture phase so it runs
   * before a focused text field or terminal sees the key; a handled chord
   * is neither typed nor sent to the terminal. Does nothing when the
   * preference is off, when this header is hidden (another header is on
   * screen), when the requested mode is not offered, or while a modal
   * dialog is open, so the browser or the dialog keeps the key. A held
   * chord switches once.
   */
  private readonly handleViewModeShortcut = (e: KeyboardEvent): void => {
    if (e.defaultPrevented) return;
    if (!this.viewModeShortcutsEnabled) return;
    const mode = viewModeForShortcut(e, isMacPlatform());
    if (!mode || !this.isModeOffered(mode)) return;
    if (isInHiddenSubtree(this)) return;
    // An open dialog keeps the key, so a half-filled form is not left behind.
    if (hasOpenModalDescendant(document, null)) return;
    e.preventDefault();
    e.stopPropagation();
    if (e.repeat) return;
    void this.handleModeSwitch(mode);
  };

  /** Whether the mode switch currently offers `mode`. */
  private isModeOffered(mode: ViewModeTarget): boolean {
    if (mode === 'chat') return isFeatureEnabled(NATIVE_CHAT_FLAG);
    return true;
  }

  /**
   * Shortcut hint for a mode, or null when hints should not show: the
   * preference is off, or the primary pointer is touch.
   */
  private modeShortcutHint(mode: ViewModeTarget): { label: string; aria: string } | null {
    if (!this.viewModeShortcutsEnabled || this.touchPrimary.isTouch) return null;
    const isMac = isMacPlatform();
    return {
      label: viewModeShortcutLabel(mode, isMac),
      aria: viewModeAriaKeyshortcuts(mode, isMac),
    };
  }

  private rememberModePath(): void {
    const path = this.currentPath || window.location.pathname;
    if (path.startsWith('/chat')) {
      // Drop a `#msg-…` jump target: coming back to chat should land where
      // the user left off, not replay the jump that first opened the thread.
      rememberedModePaths.chat = path.split('#')[0];
    } else if (path !== '/terminals' && !path.startsWith('/terminals/')) {
      rememberedModePaths.dashboard = path || '/';
    }
  }

  private toggleTheme(): void {
    this.isDark = !this.isDark;
    const root = document.documentElement;
    const newTheme = this.isDark ? 'dark' : 'light';

    root.setAttribute('data-theme', newTheme);

    if (this.isDark) {
      root.classList.add('sl-theme-dark');
    } else {
      root.classList.remove('sl-theme-dark');
    }

    localStorage.setItem('scion-theme', newTheme);

    this.dispatchEvent(
      new CustomEvent('theme-change', {
        detail: { theme: newTheme },
        bubbles: true,
        composed: true,
      })
    );
  }

  /**
   * Handle mobile menu button click
   */
  private readonly wide = window.matchMedia('(min-width: 1101px)');
  private readonly mobile = window.matchMedia('(max-width: 768px)');
  private readonly onBreakpoint = (): void => this.requestUpdate();

  private menuLabel(): string {
    return this.mobile.matches
      ? this.railLabel === 'sidebar'
        ? 'Open navigation menu'
        : 'Toggle ' + this.railLabel
      : `${this.railCollapsed ? 'Expand' : 'Collapse'} ${this.railLabel}`;
  }

  private handleMobileMenuClick(): void {
    this.dispatchEvent(
      new CustomEvent(
        this.railLabel === 'sidebar' && !this.mobile.matches
          ? 'sidebar-toggle'
          : 'mobile-menu-toggle',
        {
          bubbles: true,
          composed: true,
        }
      )
    );
  }

  /**
   * Handle logout action
   */
  private handleLogout(): void {
    this.dispatchEvent(
      new CustomEvent('logout', {
        bubbles: true,
        composed: true,
      })
    );
  }
}

/** A badge count, capped so the badge stays narrow. */
export function formatBadgeCount(n: number): string {
  return n > 99 ? '99+' : String(n);
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-header': ScionHeader;
  }
}
