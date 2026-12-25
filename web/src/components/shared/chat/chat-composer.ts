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
 * Chat composer component.
 *
 * Textarea with:
 * - Character counter (rune-aware via Intl.Segmenter where available)
 * - 2000 character limit with visual feedback (AC10)
 * - Always sends formatted
 * - Sends via `chat-send` custom event: {text, interrupt, mentions}
 * - @-mention autocomplete integration (Phase 4)
 * - The composer knows nothing about the network
 * - Send on Enter (Shift+Enter for newline); on touch-primary devices Enter
 *   inserts a newline instead, since there is no Shift+Enter combo
 * - Right-click send button for "Send with interruption" and, when
 *   `scheduleSendEnabled` is set, "Schedule send…" (`chat-schedule` event)
 */

import { LitElement, html, css, nothing } from 'lit';
import {
  syncSingleSelectMenuChecked,
  type SlCheckboxMenuItem,
} from '../../../utils/menu-checkbox.js';
import type { TemplateResult } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';
import { guard } from 'lit/directives/guard.js';
import { live } from 'lit/directives/live.js';
import type { Agent, ResolvedAgentAvatar } from '../../../shared/types.js';
import '../avatars/agent-avatar.js';
import { resolveRenderableAvatar } from '../avatars/resolve.js';
import type { MentionAcceptDetail } from './mention-autocomplete.js';
import { blurElement, focusElement } from '../focus-moved.js';
import './mention-autocomplete.js';
import { showToast } from '../../../utils/toast.js';
import { LongPressController } from './long-press.js';
import type { ActionSheetItem, ActionSheetSelectDetail } from './chat-action-sheet.js';
import './chat-action-sheet.js';
import type { ScheduleConfirmDetail } from './chat-schedule-dialog.js';
import './chat-schedule-dialog.js';
import { TOUCH_PRIMARY_QUERY } from '../../../utils/input-modality.js';
import { chatDraftStorageKey } from '../../../client/chat-drafts.js';
import { saveDraftForConversation } from './chat-wake.js';
import { ATTACHMENT_ARTIFACTS_FLAG, MAX_MESSAGE_ARTIFACTS } from '../../../client/artifacts.js';
import { isFeatureEnabled } from '../../../utils/feature-flags.js';
import type { ArtifactPickerSelectDetail, PendingArtifact } from './artifact-picker.js';
import './artifact-picker.js';
import { findDefaultAgent } from './default-agent.js';
import { hasStandaloneMentionToken } from './prose-mentions.js';
import { deduplicateAttachmentFiles } from './attachment-name.js';

/** The touch presentation of the send button's right-click menu. */
const SEND_SHEET_INTERRUPT: ActionSheetItem = {
  id: 'send-interrupt',
  label: 'Send with interruption',
  icon: 'lightning-charge',
};

/** Maximum message length in rune count. */
const MAX_MESSAGE_LENGTH = 2000;

const GRAPHEME_SEGMENTER =
  typeof Intl !== 'undefined' && 'Segmenter' in Intl
    ? new Intl.Segmenter('en', { granularity: 'grapheme' })
    : null;

/** Pastes exceeding this rune count are auto-converted to text attachments. */
export const PASTE_TO_ATTACHMENT_THRESHOLD = 1000;

/** Uploaded attachment info returned from the server. */
export interface UploadedAttachment {
  id: string;
  name: string;
  mime: string;
  size: number;
  url: string;
}

/**
 * A file the server refused. Uploads are per-file, so a batch can come back
 * part stored and part rejected and the composer has to say which is which.
 */
export interface UploadFailure {
  name: string;
  error: string;
}

/**
 * Raster image MIME types that may be rendered inline as `<img>` thumbnails
 * (mirrors chat-message.ts's IMAGE_MIMES and Go's IsImageMime).
 * `image/svg+xml` is deliberately excluded: SVG is strictly download-only
 * (ptone/scion#1098).
 */
const INLINE_IMAGE_MIMES = new Set(['image/jpeg', 'image/png', 'image/gif', 'image/webp']);

/**
 * What the file picker offers. An empty string means "all files" — the
 * server enforces a deny-list of dangerous executable extensions (.exe,
 * .bat, .sh, etc.) and dangerous MIME types, so the frontend no longer needs
 * to duplicate that logic. Keeping a restrictive accept list here caused file
 * types the server would happily store (e.g. .tar.gz) to be un-selectable in
 * the file picker (#1156).
 */
export const ATTACHMENT_ACCEPT = '';

/** Event detail for the chat-send custom event. */
export interface ChatSendDetail {
  text: string;
  interrupt: boolean;
  onSuccess: () => void;
  /** Restore composer state on send failure. */
  onError?: (errorMsg: string) => void;
  mentions: string[];
  /** W7: Attachment IDs to include with the message. */
  attachmentIds: string[];
  /**
   * Artifact references picked in the composer (scion://artifact/<id>),
   * sent in the message metadata (ptone/scion#3224).
   */
  artifactRefs?: string[];
  /** Phase-3: Reply-to message ID. */
  replyToId?: string;
  /** Reply-to content for RE_msg_starting metadata. */
  replyToContent?: string;
}

/**
 * Event detail for the chat-schedule custom event: send `text` at `fireAt`
 * (a UTC ISO instant) instead of now.
 */
export interface ChatScheduleDetail {
  text: string;
  fireAt: string;
  replyToId?: string;
  wake?: boolean;
  onSuccess: () => void;
  /** Restore composer state when scheduling fails. */
  onError?: (errorMsg: string) => void;
}

/** Reply-to target context passed from the parent thread. */
export interface ComposerReplyTo {
  messageId: string;
  senderName: string;
  content: string;
  sender?: string;
  senderId?: string;
}

/** Composer draft state saved before an optimistic clear. */
interface ComposerSnapshot {
  /** The conversation the state was taken in. */
  conversationKey: string;
  text: string;
  runeCount: number;
  acceptedMentions: Set<string>;
  mentionRanges: MentionRange[];
  pendingFiles: UploadedAttachment[];
  pendingArtifacts: PendingArtifact[];
  replyTo: ComposerReplyTo | null;
}

/** Event detail for the chat-edit custom event (Phase 3). */
export interface ChatEditDetail {
  messageId: string;
  text: string;
}

/** Member info for human mention in v2 mode. */
export interface MemberInfo {
  id: string;
  name: string;
  email: string;
  avatarUrl?: string;
  kind: 'user' | 'agent';
  /** Agent slug, when the roster carries it. */
  slug?: string;
  /** Resolved agent avatar metadata from the Hub API, when present. */
  avatar?: ResolvedAgentAvatar | undefined;
}

/**
 * A span of `this.text` occupied by an accepted mention token, `@slug `
 * (including the trailing space inserted on accept). `start`/`end` are
 * indices into `this.text`, kept in sync as the surrounding text changes.
 */
interface MentionRange {
  start: number;
  end: number;
  slug: string;
}

/**
 * Whether the primary input mechanism does not support hover — i.e. touch is
 * the primary way of interacting with this device. Mice and trackpads
 * support hover; fingers do not. This is more accurate than `ontouchstart`
 * presence checks, which also flag laptops with touchscreens where a mouse
 * or trackpad is still the primary input.
 */
let _isPrimaryInputTouchCached: boolean | undefined;
function isPrimaryInputTouch(): boolean {
  if (_isPrimaryInputTouchCached === undefined) {
    _isPrimaryInputTouchCached =
      typeof window !== 'undefined' && window.matchMedia('(hover: none)').matches;
  }
  return _isPrimaryInputTouchCached;
}

/**
 * Count "runes" (user-perceived characters) in a string.
 * Uses Intl.Segmenter where available, falls back to spread length.
 */
function countRunes(text: string): number {
  if (GRAPHEME_SEGMENTER) {
    let count = 0;
    // eslint-disable-next-line @typescript-eslint/no-unused-vars
    for (const _ of GRAPHEME_SEGMENTER.segment(text)) count++;
    return count;
  }
  // Fallback: spread into an array (handles surrogate pairs but not all grapheme clusters)
  return [...text].length;
}

@customElement('scion-chat-composer')
export class ScionChatComposer extends LitElement {
  // Let capable browsers size the input during their normal layout pass.
  // Older engines retain Shoelace's JS autosizing behavior.
  private readonly nativeTextareaSizing =
    typeof CSS !== 'undefined' && CSS.supports('field-sizing', 'content');

  /** Whether the send button should be disabled (e.g. while sending). */
  @property({ type: Boolean })
  disabled = false;

  /** Agents available for @-mention (passed from parent). */
  @property({ type: Array })
  agents: Agent[] = [];

  /**
   * Optional override for agents offered by `@` mention autocomplete (e.g.
   * filtered to conversation participants). Falls back to `agents` when unset.
   */
  @property({ attribute: false })
  mentionAgents: Agent[] | undefined = undefined;

  /**
   * Optional override for members offered by `@` mention autocomplete (e.g.
   * humans plus participant agents only). Falls back to `members` when unset.
   */
  @property({ attribute: false })
  mentionMembers: MemberInfo[] | undefined = undefined;

  // ---- Wave-2 v2 properties ----

  /** Members available for @-mention in v2 mode. */
  @property({ type: Array })
  members: MemberInfo[] = [];

  /** Default agent slug for this thread (v2 mode). */
  @property()
  defaultAgent = '';

  /** Conversation mode: 'thread' or 'dm' (v2 mode). */
  @property()
  conversationMode: 'thread' | 'dm' | '' = '';

  /** DM peer name (v2 DM mode). */
  @property()
  peerName = '';

  /** Project ID for upload authz scope (v2 mode). */
  @property()
  projectId = '';

  /** Project display name for the attachment visibility line (v2 mode). */
  @property()
  projectName = '';

  /** The signed-in user's id; the artifact picker shows their artifacts as "You". */
  @property()
  currentUserId = '';

  // ---- Phase-3 properties ----

  /** Reply-to context: shows a reply preview bar above the input. */
  @property({ type: Object })
  replyTo: ComposerReplyTo | null = null;

  /** Optional non-blocking inline warning displayed in the reply bar (e.g. deleted reply target). */
  @property({ type: String })
  replyTargetWarning = '';

  /** Edit mode: populates the textarea with existing content. */
  @property({ type: Object })
  editMessage: { messageId: string; content: string } | null = null;

  @state() private text = '';
  @state() private runeCount = 0;

  /** Whether the right-click send context menu is visible. */
  @state() private showSendContextMenu = false;

  /**
   * Whether the send menu offers "Schedule send…". The parent sets it when
   * the scheduled-send experiment is on and the conversation supports it.
   */
  @property({ type: Boolean })
  scheduleSendEnabled = false;

  /**
   * Whether the Schedule send dialog offers the opt-in wake checkbox (topics
   * and agent DMs, never user-to-user DMs).
   */
  @property({ type: Boolean })
  wakeAvailable = false;

  /** Whether the Schedule send dialog is open. */
  @state() private showScheduleDialog = false;

  /** Whether the send menu is open as an action sheet (a long-press on Send). */
  @state() private showSendSheet = false;

  /** "Send with interruption" was chosen from the sheet; sent once it has closed. */
  private sendInterruptOnSheetClose = false;

  /** "Schedule send…" was chosen from the sheet; its dialog opens once the sheet has closed. */
  private scheduleOnSheetClose = false;

  private readonly sendLongPress = new LongPressController(this);

  /** W7: Pending file uploads before send. */
  @state() private pendingFiles: UploadedAttachment[] = [];

  /** W7: Upload in progress. */
  @state() private uploading = false;

  /** Active chunked chat attachment upload batches, each with its own AbortController. */
  @state() private _uploadBatches: Array<{
    id: number;
    label: string;
    percent: number;
    controller: AbortController;
  }> = [];

  private _nextUploadBatchId = 0;

  /** Active legacy upload IDs for the current conversation. */
  @state() private _legacyUploadIds: number[] = [];

  /** Filenames currently in flight, keyed by upload batch ID, for collision deduplication. */
  private _inFlightUploadNames = new Map<number, string[]>();

  /** Artifacts picked with "Attach artifact", sent as references. */
  @state() private pendingArtifacts: PendingArtifact[] = [];

  /** Whether the "Attach artifact" picker is open. */
  @state() private artifactPickerOpen = false;

  /** Files the last upload refused, shown until dismissed or superseded. */
  @state() private uploadFailures: UploadFailure[] = [];

  /** Whether a drag is currently over the composer drop zone. */
  @state() private dragOver = false;

  /** Conversation key used for draft persistence. */
  @property({ type: String })
  conversationKey = '';

  /** Set of accepted mention slugs. Filtered to those still present on send. */
  private acceptedMentions = new Set<string>();

  /**
   * Ranges of `this.text` occupied by an *accepted* (resolved) mention —
   * `@slug ` including its trailing space, as inserted on accept. Backspace/
   * Delete at the edges of one of these ranges removes the whole token in a
   * single keystroke (#1912). Edits that land inside a range invalidate it —
   * it is no longer a clean resolved mention, so it reverts to plain text
   * that deletes one character at a time like any other typed text.
   */
  private mentionRanges: MentionRange[] = [];

  /** Reset per-message mention bookkeeping (ranges + accepted set). */
  private resetMentionTracking(): void {
    this.mentionRanges = [];
    this.acceptedMentions.clear();
  }

  /** Phase-3 + Phase-4: Handle editMessage and conversationKey changes. */
  override updated(changedProperties: Map<string, unknown>): void {
    super.updated(changedProperties);
    if (changedProperties.has('editMessage') && this.editMessage) {
      this.text = this.editMessage.content;
      this.runeCount = countRunes(this.editMessage.content);
      // Edited content is historical plain text, not a just-accepted
      // mention — it must not be atomically deletable.
      this.resetMentionTracking();
      this.focusTextarea();
    }
    // A new reply target (including switching from one message to another)
    // must move focus into the textarea, caret at the end of the draft, so
    // the user can start typing the reply immediately. Clearing `replyTo`
    // (cancel/send) must not re-steal focus, hence the truthy check.
    if (changedProperties.has('replyTo') && this.replyTo) {
      this.focusTextareaCaretEnd();
    }
    if (changedProperties.has('conversationKey')) {
      // Save the draft for the OLD conversation immediately before switching.
      const oldKey = changedProperties.get('conversationKey') as string;
      if (oldKey) {
        this.flushDraft(oldKey);
      }
      // Reset text so stale content from the old conversation is not carried over.
      this.text = '';
      this.runeCount = 0;
      // Uploads and picked artifacts belong to the conversation they were
      // made in: a topic upload carries the topic's project, which a DM
      // refuses at send. Drafts keep only text, so they are dropped rather
      // than carried over.
      this.abortAllUploads();
      this.pendingFiles = [];
      this.uploadFailures = [];
      this.pendingArtifacts = [];
      this.resetMentionTracking();
      this.restoreDraft();
    }
  }

  /** Debounce timer for saving drafts to localStorage. */
  private _draftTimer: ReturnType<typeof setTimeout> | null = null;

  /**
   * The draft text this composer last read from or wrote to storage for its
   * conversation ('' for none). A flush only writes when `text` differs from
   * it, so an entry written elsewhere (e.g. text handed over from the quick
   * message dialog) is not overwritten or removed by a composer that never
   * changed its draft.
   */
  private _persistedText = '';

  static override styles = css`
    :host {
      display: block;
    }

    /* The rows are spaced by the context rows' own gap and bottom padding
       and by the footer's top margin, not a gap here, so that context rows
       which have shrunk away (see the end of the styles) leave no gap. */
    .composer {
      display: flex;
      flex-direction: column;
      /* The vertical padding halves in a tight keyboard frame (see the
         tight-frame rules below). */
      --composer-pad-block: calc(0.75rem - 0.375rem * var(--scion-chat-tight, 0));
      padding: var(--composer-pad-block) 1rem;
      /* Clear the home indicator (the page uses viewport-fit=cover). While
         the on-screen keyboard is open the composer sits on the keyboard,
         not the screen edge, so the inset is dropped: --scion-kb-open is 1
         then (set on the root by client/viewport.ts) and 0 otherwise. */
      padding-bottom: max(
        var(--composer-pad-block),
        calc(env(safe-area-inset-bottom, 0px) * (1 - var(--scion-kb-open, 0)))
      );
      border-top: 1px solid var(--scion-border, #e2e8f0);
      /* Clear a landscape phone's notch and rounded corners (the page uses
         viewport-fit=cover) on whichever sides this column meets the screen
         edge. Each inset is a transparent border, so the row's background still
         paints to the screen edge and only its content moves in. The chat page
         sets --chat-inset-left and --chat-inset-right for the edges the
         conversation touches; both are 0 everywhere else. */
      border-left: var(--chat-inset-left, 0px) solid transparent;
      border-right: var(--chat-inset-right, 0px) solid transparent;
      background: var(--scion-surface, #ffffff);
    }

    .input-row {
      display: flex;
      align-items: flex-end;
      gap: 0.5rem;
    }

    .textarea-wrapper {
      flex: 1;
      position: relative;
    }

    sl-textarea::part(base) {
      font-size: var(--chat-fs-lg);
      border-radius: var(--scion-radius-lg);
      background: var(--scion-surface-raised, #ffffff);
      border-color: var(--scion-border, #e2e8f0);
    }

    sl-textarea::part(textarea) {
      resize: none;
      color: var(--scion-text, #1e293b);
      /* Bound desktop composer growth so long drafts or pasted logs scroll
         inside the field rather than expanding past the viewport; also
         overrides Shoelace's overflow-y: hidden for resize="auto". */
      max-height: min(40vh, 20rem);
      overflow-y: auto;
    }

    sl-textarea::part(textarea-adjuster) {
      max-height: min(40vh, 20rem);
    }

    @supports (field-sizing: content) {
      sl-textarea::part(textarea) {
        field-sizing: content;
        min-width: 0;
      }
    }

    sl-textarea::part(form-control) {
      color: var(--scion-text, #1e293b);
    }

    /* On a phone or tablet the field grows with the draft only so far, then
       scrolls inside itself. Uncapped, a long draft outgrows a frame the open
       keyboard has shrunk: the caret ends up below the frame, and iOS pans
       the page to reveal it, which pushes the header off the top and leaves
       an empty band above the keyboard.
       The cap is --composer-field-room, which the thread works out and
       writes on this element (see composer-room.ts for how: it is a
       continuous, growing function of the frame height, whatever chrome is
       showing). Before the thread has measured, or without one, a simple
       curve of the frame applies instead.
       The floor is exactly one line: the line plus the field's 0.5em top
       and bottom padding. Shoelace's line height is 1.4, which gives the
       2.4em fallback for engines without the lh unit; the lh rule is in
       @supports, since a var() in it would otherwise win the cascade and
       drop the cap where lh is unknown.
       The overflow also overrides Shoelace's own overflow-y: hidden for
       resize="auto". */
    @media (max-width: 768px), (pointer: coarse) {
      .textarea-wrapper {
        touch-action: auto;
      }

      sl-textarea::part(textarea),
      sl-textarea::part(textarea-adjuster) {
        --composer-field-cap: var(
          --composer-field-room,
          calc(var(--scion-app-height, 100dvh) * 0.15 + 2.65rem)
        );
        max-height: max(2.4em, var(--composer-field-cap));
      }

      sl-textarea::part(textarea) {
        overflow-y: auto;
        touch-action: auto;
      }

      @supports (height: 1lh) {
        sl-textarea::part(textarea),
        sl-textarea::part(textarea-adjuster) {
          max-height: max(calc(1lh + 1em), var(--composer-field-cap));
        }
      }
    }

    /* In a tight keyboard frame inside the chat shell (it publishes
       --scion-chat-tight, --scion-chat-tight-position and
       --scion-chat-tight-visibility from the state client/viewport.ts sets;
       nothing else does), the composer gives the draft and the thread as
       much room as it can: the destination chip and the footer row (the
       character counter) leave the flow, and the padding tightens. They are
       taken out of flow and hidden (visibility: hidden also takes them out
       of the tab order and the accessibility tree) rather than removed, so
       their height stays measurable: tightSavings() reports what they free,
       and the field's cap adds it back, so crossing the tight threshold
       never moves the field. All of it is back as soon as the keyboard
       closes. Each fallback is the element's own value (the footer row's
       are in its own rule below). */
    :host > sl-dropdown {
      position: var(--scion-chat-tight-position, static);
      visibility: var(--scion-chat-tight-visibility, visible);
    }

    :host > .destination-chip {
      position: var(--scion-chat-tight-position, relative);
      visibility: var(--scion-chat-tight-visibility, visible);
    }

    /* Stop iOS/Android focus-zoom: the composer's inner native textarea
       computes at 16px or more on a coarse (touch) pointer, even though
       the Shoelace font-size custom property (set app-wide in critical
       CSS) only reaches ::part(base), not the inner textarea itself. */
    @media (pointer: coarse) {
      sl-textarea::part(textarea) {
        font-size: max(16px, var(--chat-fs-lg));
      }
    }

    @media (max-width: 768px) {
      /* The attach button is a 44px square, the same size as Send at the
         other end of the row, so both entry points have full touch targets
         with the field between them. The icon stays at its size, centred. */
      .attach-btn::part(base) {
        width: 44px;
        height: 44px;
        min-height: 44px;
        padding: 0;
        justify-content: center;
      }

      /* Icon-only on mobile: a square accent button, freeing the width the
         text label used for the textarea. The label stays in the DOM
         (visually hidden, not removed) so the accessible name is still
         "Send" / "Save Edit" without a separate aria-label. */
      .send-btn::part(base) {
        width: 44px;
        height: 44px;
        min-height: 44px;
        padding: 0;
        justify-content: center;
      }

      .send-btn::part(prefix) {
        margin-inline-end: 0;
      }

      /* The label slot wrapper keeps its own padding even though the
         slotted content (the clip-rect-hidden span) collapses to 1x1 —
         without this, the icon sits visibly off-centre in the square
         button instead of in the middle of it. */
      .send-btn::part(label) {
        padding: 0;
      }

      .send-btn sl-icon {
        font-size: 20px;
      }

      .send-btn .send-label {
        position: absolute;
        width: 1px;
        height: 1px;
        overflow: hidden;
        clip: rect(0, 0, 0, 0);
        white-space: nowrap;
      }
    }

    .send-container {
      position: relative;
      flex-shrink: 0;
    }

    .send-btn {
      flex-shrink: 0;
    }

    /* Long-press on Send opens its menu; keep iOS's callout and text
       selection from claiming the press. */
    @media (hover: none) {
      .send-btn {
        -webkit-touch-callout: none;
        -webkit-user-select: none;
        user-select: none;
      }
    }

    .send-context-overlay {
      position: fixed;
      inset: 0;
      z-index: 99;
    }

    .send-context-menu {
      position: absolute;
      bottom: 100%;
      right: 0;
      margin-bottom: 0.25rem;
      background: var(--scion-surface, #ffffff);
      border: 1px solid var(--scion-border, #e2e8f0);
      border-radius: var(--scion-radius);
      box-shadow: 0 4px 12px rgba(0, 0, 0, 0.12);
      min-width: 180px;
      padding: 0.25rem 0;
      z-index: 100;
    }

    .send-context-item {
      display: flex;
      align-items: center;
      gap: 0.5rem;
      padding: 0.375rem 0.75rem;
      font-size: var(--chat-fs-md);
      cursor: pointer;
      color: var(--scion-text, #1e293b);
      white-space: nowrap;
    }

    .send-context-item:hover {
      background: var(--scion-bg-subtle, #f1f5f9);
    }

    .send-context-item.disabled {
      cursor: default;
      opacity: 0.5;
    }

    .send-context-item.disabled:hover {
      background: none;
    }

    .composer-context {
      display: flex;
      flex-direction: column;
      justify-content: flex-end;
    }

    .composer-context-rows {
      display: flex;
      flex-direction: column;
      gap: 0.375rem;
      padding-bottom: 0.375rem;
    }

    .footer-row {
      /* Leave space for the draft and a message row above the keyboard.
         tightSavings() reads this margin even when the footer is hidden. */
      margin-top: calc(0.375rem - 0.25rem * var(--scion-chat-kb-open, 0));
      display: flex;
      position: var(--scion-chat-tight-position, static);
      visibility: var(--scion-chat-tight-visibility, visible);
      align-items: center;
      justify-content: space-between;
      gap: 0.5rem;
    }

    .options {
      display: flex;
      align-items: center;
      gap: 0.75rem;
    }

    .options label {
      display: flex;
      align-items: center;
      gap: 0.25rem;
      font-size: var(--chat-fs-base);
      color: var(--scion-text-muted, #64748b);
      cursor: pointer;
      white-space: nowrap;
    }

    .char-counter {
      font-size: var(--chat-fs-sm);
      color: var(--scion-text-muted, #64748b);
      white-space: nowrap;
    }

    .char-counter.warn {
      color: var(--scion-warning-600, #d97706);
    }

    .char-counter.over {
      color: var(--scion-danger-600, #dc2626);
      font-weight: 600;
    }

    /* Destination chip (v2) */
    .destination-chip {
      display: flex;
      align-items: center;
      gap: 0.375rem;
      padding: 0.25rem 0.75rem;
      font-size: var(--chat-fs-base);
      color: var(--scion-text-muted, #64748b);
      background: var(--scion-bg-subtle, #f1f5f9);
      border-radius: var(--scion-radius) var(--scion-radius) 0 0;
      border: 1px solid var(--scion-border, #e2e8f0);
      border-bottom: none;
      /* Keep the tab over the composer's content, which moves in by the
         chat page's side insets (see .composer). */
      margin: 0 calc(1rem + var(--chat-inset-right, 0px)) 0 calc(1rem + var(--chat-inset-left, 0px));
      margin-bottom: -1px;
      position: relative;
      z-index: 1;
    }

    .destination-chip .arrow {
      font-weight: 700;
      color: var(--scion-primary, #3b82f6);
    }

    .destination-chip .agent-name {
      font-weight: 600;
      color: var(--scion-text, #1e293b);
    }

    .destination-chip .hint {
      font-style: italic;
      opacity: 0.8;
    }

    .destination-avatar,
    .agent-menu-avatar {
      flex-shrink: 0;
      display: inline-flex;
      align-items: center;
      vertical-align: middle;
    }

    .destination-avatar-fallback {
      flex-shrink: 0;
      font-size: var(--chat-fs-base);
      line-height: 1;
    }

    .agent-menu-avatar-fallback {
      flex-shrink: 0;
      font-size: 1.1em;
      line-height: 1;
    }

    .destination-chip.clickable {
      cursor: pointer;
      transition: background 0.15s;
    }

    .destination-chip.clickable:hover {
      background: var(--scion-border, #e2e8f0);
    }

    .chip-chevron {
      font-size: var(--chat-fs-xs);
      margin-left: auto;
      opacity: 0.6;
    }

    .destination-chip.dm {
      background: var(--scion-primary-tint, #eff6ff);
    }

    /* In a narrow composer the chip keeps to one line: a long agent name is
       cut with an ellipsis (the full name is in its title) rather than
       wrapping the tab into a block over the messages. */
    @media (max-width: 768px) {
      :host > sl-dropdown {
        max-width: 100%;
      }

      .destination-chip {
        min-width: 0;
        white-space: nowrap;
      }

      .destination-chip > * {
        flex: none;
      }

      .destination-chip > .agent-name {
        flex: 0 1 auto;
        min-width: 0;
        overflow: hidden;
        text-overflow: ellipsis;
      }
    }

    /* W7: File upload styles */
    .pending-artifacts {
      display: flex;
      gap: 0.375rem;
      flex-wrap: wrap;
    }
    .pending-artifact {
      display: inline-flex;
      align-items: center;
      gap: 0.375rem;
      padding: 0.125rem 0.25rem 0.125rem 0.5rem;
      border: 1px solid var(--sl-color-primary-200, #bfdbfe);
      background: var(--sl-color-primary-50, #eff6ff);
      border-radius: var(--scion-radius);
      font-size: var(--chat-fs-sm);
      max-width: 100%;
    }
    .pending-artifact .artifact-name {
      font-weight: 600;
      overflow: hidden;
      text-overflow: ellipsis;
      white-space: nowrap;
    }
    .pending-artifact .artifact-version {
      color: var(--scion-text-muted, #64748b);
      flex: none;
    }
    .pending-artifact .remove-artifact {
      font-size: 0.75rem;
    }
    .attach-btn {
      flex-shrink: 0;
    }

    .attach-btn::part(base) {
      font-size: var(--chat-fs-2xl);
    }

    .pending-files {
      display: flex;
      flex-wrap: wrap;
      gap: 0.375rem;
      padding: 0 0.25rem;
    }

    .pending-file {
      display: inline-flex;
      align-items: center;
      gap: 0.25rem;
      padding: 0.25rem 0.5rem;
      background: var(--scion-bg-subtle, #f1f5f9);
      border: 1px solid var(--scion-border, #e2e8f0);
      border-radius: calc(var(--scion-radius) * 0.75);
      font-size: var(--chat-fs-sm);
      color: var(--scion-text, #1e293b);
      max-width: 200px;
    }

    .pending-file img {
      width: 24px;
      height: 24px;
      object-fit: cover;
      border-radius: var(--scion-radius-sm);
    }

    .pending-file .file-name {
      overflow: hidden;
      text-overflow: ellipsis;
      white-space: nowrap;
      flex: 1;
    }

    .pending-file .remove-btn {
      cursor: pointer;
      color: var(--scion-text-muted, #94a3b8);
      padding: 0;
      line-height: 1;
      background: none;
      border: none;
      font-size: var(--chat-fs-lg);
    }

    .pending-file .remove-btn:hover {
      color: var(--scion-danger-600, #dc2626);
    }

    .attachment-visibility {
      flex: 1 0 100%;
      display: flex;
      align-items: center;
      gap: 0.25rem;
      font-size: var(--chat-fs-xs);
      color: var(--scion-text-muted);
    }

    .upload-failures {
      display: flex;
      flex-direction: column;
      gap: 0.125rem;
      padding: 0.25rem;
    }

    .upload-failure {
      display: flex;
      align-items: center;
      gap: 0.25rem;
      font-size: var(--chat-fs-sm);
      color: var(--scion-danger-600, #dc2626);
    }

    .upload-failure .failure-name {
      font-weight: 600;
    }

    .upload-failure .dismiss-btn {
      margin-left: auto;
      cursor: pointer;
      color: var(--scion-text-muted, #94a3b8);
      padding: 0;
      line-height: 1;
      background: none;
      border: none;
      font-size: var(--chat-fs-lg);
    }

    .upload-progress {
      display: flex;
      align-items: center;
      gap: 0.5rem;
      font-size: var(--chat-fs-sm);
      color: var(--scion-text-muted, #64748b);
      padding: 0 0.25rem;
    }

    /* ---- Phase-3: Reply preview bar ---- */
    /* While the keyboard is open inside the chat shell (it publishes
       --scion-chat-kb-open) the bar is one line with less padding. Keying
       this to the keyboard rather than to a frame size keeps the bar the
       same height whatever the frame, so the field's cap stays monotonic. */
    .reply-bar {
      display: flex;
      flex-direction: column;
      align-items: stretch;
      gap: 0.25rem;
      padding: calc(0.375rem - 0.25rem * var(--scion-chat-kb-open, 0)) 0.75rem;
      background: var(--scion-bg, #f8fafc);
      border-left: 3px solid var(--scion-primary-400, #60a5fa);
      border-radius: 0 var(--scion-radius-sm) var(--scion-radius-sm) 0;
      font-size: var(--chat-fs-base);
      color: var(--scion-text-secondary, #475569);
    }

    .reply-bar.has-warning {
      border-left-color: var(--scion-warning-400, #fbbf24);
    }

    .reply-bar-main {
      display: flex;
      align-items: center;
      gap: 0.5rem;
    }

    .reply-warning {
      display: flex;
      align-items: center;
      gap: 0.375rem;
      font-size: var(--chat-fs-xs);
      color: var(--scion-warning-600, #d97706);
    }

    .reply-warning sl-icon {
      flex-shrink: 0;
      font-size: var(--chat-fs-sm);
    }

    /* The sender and a one-line excerpt: on two lines normally, side by
       side while the keyboard is open, where the excerpt's basis drops from
       the full width (which wraps it under the sender) to 0. */
    .reply-bar .reply-info {
      flex: 1;
      overflow: hidden;
      display: flex;
      flex-wrap: wrap;
      column-gap: 0.375rem;
    }

    /* While the keyboard is open the sender takes at most half the bar and
       is cut with an ellipsis, so a long name never wraps the bar back to
       two lines. Its colour is primary-600 in the light theme and
       primary-300 in the dark one, for AA contrast on the bar in both. */
    .reply-bar .reply-sender {
      font-weight: 600;
      color: var(--scion-primary-hover, #2563eb);
      max-width: calc(100% - 50% * var(--scion-chat-kb-open, 0));
      min-width: 0;
      overflow: hidden;
      text-overflow: ellipsis;
      white-space: nowrap;
    }

    .reply-bar .reply-content {
      flex: 1 1 calc(100% * (1 - var(--scion-chat-kb-open, 0)));
      min-width: 0;
      overflow: hidden;
      text-overflow: ellipsis;
      white-space: nowrap;
      display: block;
    }

    .reply-bar sl-icon-button::part(base) {
      padding: 0.125rem;
      font-size: var(--chat-fs-base);
      color: var(--scion-neutral-400, #94a3b8);
    }

    /* ---- Phase-3: Edit mode bar ---- */
    .edit-bar {
      display: flex;
      align-items: center;
      gap: 0.5rem;
      padding: calc(0.375rem - 0.25rem * var(--scion-chat-kb-open, 0)) 0.75rem;
      background: var(--scion-warning-50, #fffbeb);
      border-left: 3px solid var(--scion-warning-400, #fbbf24);
      border-radius: 0 var(--scion-radius-sm) var(--scion-radius-sm) 0;
      font-size: var(--chat-fs-base);
      color: var(--scion-neutral-600, #475569);
    }

    .edit-bar .edit-info {
      flex: 1;
      font-weight: 600;
    }

    .edit-bar sl-icon-button::part(base) {
      padding: 0.125rem;
      font-size: var(--chat-fs-base);
      color: var(--scion-neutral-400, #94a3b8);
    }

    /* Drop zone overlay */
    .composer-wrapper {
      position: relative;
    }

    .drop-zone-overlay {
      position: absolute;
      inset: 0;
      z-index: 50;
      display: flex;
      align-items: center;
      justify-content: center;
      background: color-mix(in srgb, var(--scion-primary, #3b82f6) 8%, transparent);
      border: 2px dashed var(--scion-primary, #3b82f6);
      border-radius: var(--scion-radius-lg);
      pointer-events: none;
    }

    .drop-zone-overlay span {
      font-size: var(--chat-fs-lg);
      font-weight: 600;
      color: var(--scion-primary, #3b82f6);
    }

    /* (These rules come last so they override the base rules above.)
       On a phone or tablet the column can never push the field out of the
       frame: when there is not room for everything, the composer shrinks,
       and inside it the rows above the input row (a reply or edit bar,
       attachments, upload failures) give way together, clipped from the
       top, while the input row keeps its height. Their wrapper has no
       padding or border, so it can give way entirely. */
    @media (max-width: 768px), (pointer: coarse) {
      :host {
        display: flex;
        flex-direction: column;
        min-height: 0;
      }

      .composer-wrapper {
        display: flex;
        flex-direction: column;
        flex: 0 1 auto;
        min-height: 0;
      }

      .composer {
        flex: 0 1 auto;
        min-height: 0;
      }

      /* Clipped from the top when it has to give way: nothing in it
         paints or takes taps outside it. The composer's top padding moves
         inside it while it shows, so a cancel target can use that space
         (see below) without reaching past the clip. */
      .composer-context {
        flex: 0 1 auto;
        min-height: 0;
        overflow: hidden;
      }

      .composer:has(> .composer-context) {
        padding-top: 0;
      }

      .composer-context-rows {
        flex: none;
        padding-top: 0.75rem;
      }

      .input-row {
        flex-shrink: 0;
      }

      /* Attachments are one row that scrolls sideways, whatever the frame,
         so the row's height never changes as the frame does. */
      .pending-files {
        flex-wrap: nowrap;
        overflow-x: auto;
        overflow-y: hidden;
        scrollbar-width: none;
      }

      .pending-file {
        flex: none;
      }

      .attachment-visibility {
        flex: 0 0 auto;
        white-space: nowrap;
      }

      /* A reply or edit bar's cancel button is a 44px square target with
         the icon at its usual size. The bar (always the first row) is at
         least 44px less the space above it in the wrapper (the composer's
         0.75rem top padding, which stays whole here even in a tight frame)
         and below it (the rows' 0.375rem gap), and the button reaches into
         both with negative margins: the whole target is inside the
         wrapper's clip, over nothing else interactive. padding-top
         re-centres the icon on the bar. */
      .reply-bar,
      .edit-bar {
        min-height: calc(44px - 1.125rem);
        box-sizing: border-box;
      }

      .reply-bar sl-icon-button,
      .edit-bar sl-icon-button {
        flex: none;
        display: inline-flex;
        align-items: center;
        justify-content: center;
        box-sizing: border-box;
        width: 44px;
        height: 44px;
        margin: -0.75rem -0.75rem -0.375rem 0;
        padding-top: 0.375rem;
      }
    }

    /* Touch targets: an attachment's remove button is 44px square on a
       coarse pointer, inside its chip. */
    @media (pointer: coarse) {
      .pending-file {
        min-height: 44px;
        box-sizing: border-box;
      }

      .pending-file .remove-btn {
        min-width: 44px;
        min-height: 44px;
        margin: -0.25rem -0.5rem -0.25rem 0;
      }
    }
  `;

  override connectedCallback(): void {
    super.connectedCallback();
    this.restoreDraft();
  }

  override disconnectedCallback(): void {
    super.disconnectedCallback();
    this.abortAllUploads();
    // Flush any pending draft so it is not lost when the component unmounts.
    this.flushDraft(this.conversationKey);
  }

  /** Restore a draft from localStorage for the current conversationKey. */
  private restoreDraft(): void {
    this._persistedText = '';
    if (!this.conversationKey) return;
    try {
      const key = chatDraftStorageKey(this.conversationKey);
      const saved = localStorage.getItem(key);
      this._persistedText = saved ?? '';
      if (saved !== null) {
        this.text = saved;
        this.runeCount = countRunes(this.text);
      }
    } catch {
      // localStorage may throw in private browsing mode — silently ignore.
    }
  }

  /** Save the current draft to localStorage (debounced). */
  private saveDraft(): void {
    if (!this.conversationKey) return;
    if (this._draftTimer !== null) clearTimeout(this._draftTimer);
    this._draftTimer = setTimeout(() => {
      try {
        const key = chatDraftStorageKey(this.conversationKey);
        if (this.text) {
          localStorage.setItem(key, this.text);
        } else {
          localStorage.removeItem(key);
        }
        this._persistedText = this.text;
      } catch {
        // localStorage may throw in private browsing mode — silently ignore.
      }
      this._draftTimer = null;
    }, 500);
  }

  /** Clear the draft from localStorage for the current conversationKey. */
  private clearDraft(): void {
    if (this._draftTimer !== null) {
      clearTimeout(this._draftTimer);
      this._draftTimer = null;
    }
    if (!this.conversationKey) return;
    try {
      localStorage.removeItem(chatDraftStorageKey(this.conversationKey));
      this._persistedText = '';
    } catch {
      // localStorage may throw in private browsing mode — silently ignore.
    }
  }

  /**
   * Immediately persist the current draft text under the given key.
   * Cancels any pending debounced save so it is not double-written. (#1152)
   *
   * Writes only when `text` differs from what this composer last persisted
   * (see `_persistedText`): an unchanged composer leaves the stored entry
   * alone, while a composer whose text was cleared (sent, edit saved or
   * cancelled) still removes it.
   */
  private flushDraft(key: string): void {
    if (this._draftTimer !== null) {
      clearTimeout(this._draftTimer);
      this._draftTimer = null;
    }
    if (!key) return;
    try {
      if (this.text === this._persistedText) return;
      const storageKey = chatDraftStorageKey(key);
      if (this.text) {
        localStorage.setItem(storageKey, this.text);
      } else {
        localStorage.removeItem(storageKey);
      }
      this._persistedText = this.text;
    } catch {
      // localStorage may throw in private browsing mode — silently ignore.
    }
  }

  override render() {
    const isOverLimit = this.runeCount > MAX_MESSAGE_LENGTH;
    const isNearLimit = this.runeCount > MAX_MESSAGE_LENGTH * 0.9;
    const hasContent =
      this.text.trim().length > 0 ||
      this.pendingFiles.length > 0 ||
      this.pendingArtifacts.length > 0;
    const inEditMode = !!this.editMessage;
    const canSend = hasContent && !isOverLimit && !this.disabled && !this.uploading;

    const counterClass = isOverLimit ? 'over' : isNearLimit ? 'warn' : '';

    // Phase-3: Send button label changes in edit mode.
    const sendLabel = inEditMode ? 'Save Edit' : 'Send';
    const sendIcon = inEditMode ? 'check-lg' : 'send';
    const sendVariant = inEditMode ? 'warning' : 'primary';

    return html`
      ${guard(
        [
          this.conversationMode,
          this.peerName,
          this.defaultAgent,
          this.members,
          this.agents,
          this.projectId,
          this.replyTo,
        ],
        () => (this.conversationMode ? this.renderDestinationChip() : nothing)
      )}
      <div
        class="composer-wrapper"
        @dragover=${this.handleDragOver}
        @dragenter=${this.handleDragEnter}
        @dragleave=${this.handleDragLeave}
        @drop=${this.handleDrop}
      >
        ${this.dragOver
          ? html`<div class="drop-zone-overlay"><span>Drop files here</span></div>`
          : nothing}
        <div class="composer">
          ${this.renderContextRows()}
          <div class="input-row">
            ${this.conversationMode && !inEditMode
              ? html`
                  ${this.renderAttachMenu()}
                  <input
                    type="file"
                    multiple
                    style="display:none"
                    @change=${this.handleFileSelected}
                  />
                `
              : nothing}
            <div
              class="textarea-wrapper"
              @touchstart=${this.stopTouch}
              @touchmove=${this.stopTouch}
              @touchend=${this.stopTouch}
              @touchcancel=${this.stopTouch}
            >
              <scion-mention-autocomplete
                .agents=${this.mentionAgents ?? this.agents}
                .members=${this.mentionMembers ?? this.members}
                .excludedAgent=${this.excludedMentionAgent()}
                @mention-accept=${this.handleMentionAccept}
              ></scion-mention-autocomplete>
              <sl-textarea
                enterkeyhint="enter"
                placeholder=${inEditMode ? 'Edit your message...' : 'Send a message...'}
                size="small"
                rows="1"
                resize=${this.nativeTextareaSizing ? 'none' : 'auto'}
                .value=${live(this.text)}
                @sl-input=${this.handleInput}
                @keydown=${this.handleKeydown}
                @paste=${this.handlePaste}
                ?disabled=${this.disabled}
              ></sl-textarea>
            </div>
            <div class="send-container">
              <sl-button
                class="send-btn"
                size="small"
                variant=${sendVariant}
                ?disabled=${!canSend}
                @click=${this.handleSend}
                @pointerdown=${this.handleSendPointerDown}
                @contextmenu=${this.handleSendContextMenu}
              >
                <sl-icon slot="prefix" name=${sendIcon}></sl-icon>
                <span class="send-label">${sendLabel}</span>
              </sl-button>
              ${this.showSendContextMenu && !inEditMode
                ? html`
                    <div class="send-context-overlay" @click=${this.closeSendContextMenu}></div>
                    <div class="send-context-menu">
                      <div class="send-context-item" @click=${this.handleSendWithInterrupt}>
                        <sl-icon name="lightning-charge"></sl-icon>
                        Send with interruption
                      </div>
                      ${this.scheduleSendEnabled ? this.renderScheduleMenuItem() : nothing}
                    </div>
                  `
                : nothing}
              ${this.scheduleSendEnabled
                ? html`<scion-chat-schedule-dialog
                    .open=${this.showScheduleDialog}
                    .wakeAvailable=${this.wakeAvailable}
                    @schedule-confirm=${this.handleScheduleConfirm}
                    @schedule-cancel=${this.handleScheduleCancel}
                  ></scion-chat-schedule-dialog>`
                : nothing}
              <scion-action-sheet
                heading="Send options"
                .items=${this.sendSheetItems()}
                .open=${this.showSendSheet && !inEditMode}
                @action-sheet-select=${this.handleSendSheetSelect}
                @action-sheet-close=${this.handleSendSheetClose}
              ></scion-action-sheet>
            </div>
          </div>
          <div class="footer-row">
            ${this.runeCount > 0 || isNearLimit
              ? html`
                  <span class="char-counter ${counterClass}">
                    ${this.runeCount} / ${MAX_MESSAGE_LENGTH}
                  </span>
                `
              : nothing}
          </div>
        </div>
      </div>
    `;
  }

  /**
   * The rows above the input row: a reply or edit bar, attachments, upload
   * failures and progress. They sit in one wrapper so that on a phone or
   * tablet they can give way together (see the end of the styles): the
   * wrapper has no padding or border of its own, so it can shrink to
   * nothing, clipping from the top.
   */
  private renderContextRows(): TemplateResult | typeof nothing {
    const inEditMode = !!this.editMessage;
    if (
      !this.replyTo &&
      !inEditMode &&
      this.pendingFiles.length === 0 &&
      this.pendingArtifacts.length === 0 &&
      this.uploadFailures.length === 0 &&
      !this.uploading
    ) {
      return nothing;
    }
    return html`
      <div class="composer-context">
        <div class="composer-context-rows">
          ${this.replyTo ? this.renderReplyBar() : nothing}
          ${inEditMode ? this.renderEditBar() : nothing}
          ${this.pendingArtifacts.length > 0 ? this.renderPendingArtifacts() : nothing}
          ${this.pendingFiles.length > 0 ? this.renderPendingFiles() : nothing}
          ${this.uploadFailures.length > 0 ? this.renderUploadFailures() : nothing}
          ${this._uploadBatches.map(
            (batch) =>
              html`<div class="upload-progress" role="status" data-upload-batch=${batch.id}>
                <span
                  >${this._uploadBatches.length > 1
                    ? `Uploading ${batch.label}... ${batch.percent}%`
                    : `Uploading... ${batch.percent}%`}</span
                >
                <sl-button
                  size="small"
                  variant="text"
                  class="upload-cancel-btn"
                  data-upload-batch=${batch.id}
                  @click=${() => this.cancelUpload(batch.id)}
                  >Cancel</sl-button
                >
              </div>`
          )}
          ${this._legacyUploadIds.length > 0
            ? html`<div class="upload-progress" role="status">
                <span>Uploading...</span>
              </div>`
            : nothing}
        </div>
      </div>
    `;
  }

  // ---- Phase-3: Reply and edit bar renderers ----

  /** Render the reply preview bar above the composer input. */
  private renderReplyBar() {
    if (!this.replyTo) return nothing;
    return html`
      <div class="reply-bar${this.replyTargetWarning ? ' has-warning' : ''}">
        <div class="reply-bar-main">
          <div class="reply-info">
            <span class="reply-sender">${this.replyTo.senderName}</span>
            <span class="reply-content">${this.replyTo.content}</span>
          </div>
          <sl-icon-button
            name="x-lg"
            label="Cancel reply"
            @click=${this.cancelReply}
          ></sl-icon-button>
        </div>
        ${this.replyTargetWarning
          ? html`
              <div class="reply-warning" role="status">
                <sl-icon name="exclamation-triangle"></sl-icon>
                <span>${this.replyTargetWarning}</span>
              </div>
            `
          : nothing}
      </div>
    `;
  }

  /** Render the edit mode bar above the composer input. */
  private renderEditBar() {
    return html`
      <div class="edit-bar">
        <span class="edit-info">Editing message</span>
        <sl-icon-button name="x-lg" label="Cancel edit" @click=${this.cancelEdit}></sl-icon-button>
      </div>
    `;
  }

  private cancelReply(): void {
    // `replyTo` is owned by the parent and pushed down as a property. Clearing
    // it here would be undone the moment the parent re-renders for any reason
    // (an inbound message, a typing tick), so ask the parent to clear instead.
    this.dispatchEvent(new CustomEvent('chat-cancel-reply', { bubbles: true, composed: true }));
    this.focusTextarea();
  }

  private cancelEdit(): void {
    // `text`/`runeCount` are local state and stay here; `editMessage` belongs
    // to the parent (see cancelReply).
    this.text = '';
    this.runeCount = 0;
    this.resetMentionTracking();
    this.dispatchEvent(new CustomEvent('chat-cancel-edit', { bubbles: true, composed: true }));
    this.focusTextarea();
  }

  /** Render the destination chip showing where the message will go. */
  private renderDestinationChip() {
    if (this.conversationMode === 'dm') {
      return html`
        <div class="destination-chip dm">
          <span class="arrow">&rarr;</span>
          <span class="agent-name" title=${'@' + this.peerName}>@${this.peerName}</span>
        </div>
      `;
    }

    const replyTarget = this.resolveReplyTargetAgent();
    if (replyTarget) {
      return html`
        <div class="destination-chip reply-target">
          <span class="arrow">&rarr;</span>
          ${replyTarget.avatar
            ? html`<scion-agent-avatar
                class="destination-avatar"
                family=${replyTarget.avatar.family}
                body=${replyTarget.avatar.body}
                finish=${replyTarget.avatar.finish}
                placement="list"
                size="18"
                state="static"
                phase-seed=${replyTarget.id || replyTarget.name}
              ></scion-agent-avatar>`
            : html`<span class="destination-avatar-fallback">🤖</span>`}
          <span class="agent-name" title=${replyTarget.name}>${replyTarget.name}</span>
          <span class="hint">(reply target)</span>
        </div>
      `;
    }

    // Thread mode: clickable chip to set/change default agent
    const agentMembers = this.members.filter((m) => m.kind === 'agent');
    const hasAgents = agentMembers.length > 0;

    if (this.defaultAgent) {
      const defaultMember = this.defaultAgentMember();
      const defaultName = defaultMember?.name || this.defaultAgent;
      const resolvedAvatar = this.resolveMemberAvatar(defaultMember);
      return html`
        <sl-dropdown>
          <div class="destination-chip clickable" slot="trigger">
            <span class="arrow">&rarr;</span>
            ${resolvedAvatar
              ? html`<scion-agent-avatar
                  class="destination-avatar"
                  family=${resolvedAvatar.family}
                  version=${resolvedAvatar.version ?? ''}
                  body=${resolvedAvatar.body}
                  finish=${resolvedAvatar.finish}
                  .manifest=${resolvedAvatar.manifest ?? null}
                  placement="list"
                  size="18"
                  state="static"
                  phase-seed=${defaultMember?.id || defaultName}
                ></scion-agent-avatar>`
              : html`<span class="destination-avatar-fallback">🤖</span>`}
            <span class="agent-name" title=${defaultName}>${defaultName}</span>
            <span class="hint">(thread default)</span>
            ${hasAgents
              ? html`<sl-icon name="chevron-down" class="chip-chevron"></sl-icon>`
              : nothing}
          </div>
          ${hasAgents ? this.renderAgentMenu(agentMembers) : nothing}
        </sl-dropdown>
      `;
    }

    // Thread mode with no default
    return html`
      <sl-dropdown>
        <div class="destination-chip clickable" slot="trigger">
          <span class="arrow">&rarr;</span>
          <span class="hint">no agent</span>
          ${hasAgents
            ? html`<sl-icon name="chevron-down" class="chip-chevron"></sl-icon>`
            : nothing}
        </div>
        ${hasAgents ? this.renderAgentMenu(agentMembers) : nothing}
      </sl-dropdown>
    `;
  }

  /**
   * Resolve the reply-target agent override for the destination chip,
   * mirroring the server rule in `pkg/hub/handlers_chat_v2.go`
   * (`resolveReplyTarget`):
   * - Applies only when replying to an agent message (`sender` starts with
   *   `"agent:"`) that carries a non-empty `senderId`.
   * - Does not apply when `projectId` is empty, or when the resolved agent
   *   belongs to a different project (foreign-project agents fall through to
   *   the thread default).
   * - Applies for live project agents (including agents that left the
   *   conversation) and for deleted/missing agents (which override the thread
   *   default as unreachable rather than falling back to it).
   */
  private resolveReplyTargetAgent(): {
    id: string;
    name: string;
    avatar: ReturnType<typeof resolveRenderableAvatar>;
  } | null {
    const reply = this.replyTo;
    if (!reply?.sender?.startsWith('agent:')) return null;
    const senderId = reply.senderId?.trim() ?? '';
    if (!senderId) return null;
    if (!this.projectId) return null;

    const agentSlug = reply.sender.slice('agent:'.length);
    const matchedAgent = this.agents.find((a) => a.id === senderId);
    if (matchedAgent?.projectId && matchedAgent.projectId !== this.projectId) {
      return null;
    }

    const matchedMember = this.members.find((m) => m.kind === 'agent' && m.id === senderId);
    const name = matchedMember?.name || matchedAgent?.name || reply.senderName || agentSlug;
    const avatar = matchedMember
      ? this.resolveMemberAvatar(matchedMember)
      : resolveRenderableAvatar(matchedAgent?.avatar);

    return {
      id: matchedMember?.id || matchedAgent?.id || senderId,
      name,
      avatar,
    };
  }

  /**
   * The agent member the thread default names. The stored value may be an
   * agent ID (a promoted DM stores the UUID), a slug, or a display name, so
   * all three are matched, ID first.
   */
  private defaultAgentMember(): MemberInfo | undefined {
    const agents = this.members.filter((m) => m.kind === 'agent');
    return findDefaultAgent(this.defaultAgent, agents, (m) => m.name);
  }

  /**
   * Effective recipient agent reference to omit from `@`-mention suggestions in
   * group conversations, where that agent already receives the message (either
   * the reply-target agent when replying to an agent message, or the thread's
   * default recipient otherwise). Direct conversations and threads with no
   * effective recipient return empty.
   */
  private excludedMentionAgent(): string {
    if (this.conversationMode !== 'thread' || this.isDirectMessage()) {
      return '';
    }
    const replyTarget = this.resolveReplyTargetAgent();
    if (replyTarget) {
      return replyTarget.id;
    }
    return this.defaultAgent;
  }

  /**
   * Resolve a renderable avatar for an agent member using already-fetched
   * member or agent roster metadata (never triggers network fetches).
   */
  private resolveMemberAvatar(member: MemberInfo | undefined) {
    if (!member) return null;
    const raw =
      member.avatar ??
      this.agents.find((a) => a.id === member.id || (member.slug && a.slug === member.slug))
        ?.avatar;
    return resolveRenderableAvatar(raw);
  }

  /** Render the dropdown menu for selecting a default agent. */
  private renderAgentMenu(agentMembers: MemberInfo[]) {
    const current = this.defaultAgentMember();
    return html`
      <sl-menu @sl-select=${this.handleAgentMenuSelect}>
        <sl-menu-label style="padding: 0 var(--sl-spacing-medium);"
          >Set thread default agent</sl-menu-label
        >
        ${agentMembers.map((m) => {
          const resolvedAvatar = this.resolveMemberAvatar(m);
          return html`
            <sl-menu-item type="checkbox" value=${m.name} ?checked=${current === m}>
              ${resolvedAvatar
                ? html`<scion-agent-avatar
                    slot="prefix"
                    class="agent-menu-avatar"
                    family=${resolvedAvatar.family}
                    version=${resolvedAvatar.version ?? ''}
                    body=${resolvedAvatar.body}
                    finish=${resolvedAvatar.finish}
                    .manifest=${resolvedAvatar.manifest ?? null}
                    placement="list"
                    size="18"
                    state="static"
                    phase-seed=${m.id || m.name}
                  ></scion-agent-avatar>`
                : html`<span slot="prefix" class="agent-menu-avatar-fallback">🤖</span>`}
              ${m.name}
            </sl-menu-item>
          `;
        })}
        <sl-divider></sl-divider>
        <sl-menu-item type="checkbox" value="__clear__" ?checked=${!this.defaultAgent}>
          <sl-icon slot="prefix" name="x-circle"></sl-icon>
          No agent
        </sl-menu-item>
      </sl-menu>
    `;
  }

  /** Handle agent selection from the dropdown menu. */
  private handleAgentMenuSelect(e: Event): void {
    const detail = (e as CustomEvent<{ item?: SlCheckboxMenuItem }>).detail;
    const item = detail?.item;
    const value = item?.getAttribute('value') || '';
    const newDefault = value === '__clear__' ? '' : value;
    const currentValue = this.defaultAgentMember()?.name ?? (this.defaultAgent ? '' : '__clear__');
    syncSingleSelectMenuChecked(item, value === currentValue);

    if (newDefault === this.defaultAgent) return;
    // Picking the agent that is already the default (stored by ID or slug)
    // is not a change.
    if (newDefault && newDefault === this.defaultAgentMember()?.name) return;

    this.dispatchEvent(
      new CustomEvent('default-agent-change', {
        detail: { defaultAgent: newDefault },
        bubbles: true,
        composed: true,
      })
    );
  }

  /**
   * Keep touches inside the composer input from bubbling to `.v2-panels` swipe
   * handlers (defense-in-depth alongside editable-target filtering in chat.ts).
   * Passive: nothing here calls preventDefault.
   */
  private stopTouch = {
    handleEvent: (e: TouchEvent): void => e.stopPropagation(),
    passive: true,
  };

  private handleInput(e: Event): void {
    const target = e.target as HTMLInputElement;
    const oldText = this.text;
    const newText = target.value;
    const caretAfterEdit = this.getTextareaElement()?.selectionStart ?? newText.length;
    this.reconcileMentionRangesForEdit(oldText, newText, caretAfterEdit);
    this.text = newText;
    this.runeCount = countRunes(this.text);

    // Persist draft with debounce.
    this.saveDraft();

    // Dispatch typing event so the parent can send a typing indicator
    if (this.text.length > 0) {
      this.dispatchEvent(new CustomEvent('chat-typing', { bubbles: true, composed: true }));
    }

    // Feed the mention autocomplete component.
    this.notifyMentionAutocompleteOfTextChange();
  }

  /** Tell the mention-autocomplete component about the current text/cursor. */
  private notifyMentionAutocompleteOfTextChange(): void {
    const autocomplete = this.shadowRoot?.querySelector('scion-mention-autocomplete') as
      | import('./mention-autocomplete.js').ScionMentionAutocomplete
      | null;
    const textarea = this.getTextareaElement();
    if (autocomplete && textarea) {
      autocomplete.handleInput(this.text, textarea.selectionStart ?? this.text.length, textarea);
    }
  }

  /**
   * Keep `mentionRanges` in sync with an arbitrary text edit (typing,
   * pasting, selecting-and-replacing, or a native backspace/delete that we
   * did not intercept as an atomic mention delete).
   *
   * Ranges entirely before or after the edited region are unaffected or
   * shifted by the length delta. A range that overlaps the edited region is
   * no longer a clean `@slug ` token — it has been hand-edited — so it is
   * dropped from `mentionRanges` (it loses atomic delete). Its slug is
   * *not* removed from `acceptedMentions` here: only an atomic delete
   * (`deleteMentionRange`) does that. The send-time
   * `trimmed.includes('@slug')` filter in `doSend` already de-routes text
   * that no longer reads `@slug` for any other reason (R1 in #1912 round 2).
   */
  private reconcileMentionRangesForEdit(
    oldText: string,
    newText: string,
    caretAfterEdit: number
  ): void {
    if (this.mentionRanges.length === 0 || oldText === newText) return;

    const maxPrefix = Math.min(oldText.length, newText.length);
    let prefixLen = 0;
    while (prefixLen < maxPrefix && oldText[prefixLen] === newText[prefixLen]) prefixLen++;

    const delta = newText.length - oldText.length;

    // A plain greedy common-prefix/suffix diff can misplace the edit when an
    // inserted or trailing character happens to match the adjacent range's
    // boundary character (e.g. typing "@" right before an accepted "@slug "
    // mention: the prefix match greedily swallows that shared "@", putting
    // the edit *inside* the range instead of outside it). Anchor the diff to
    // where the caret actually ended up: the edit cannot start later than
    // that, less any inserted length, so it never creeps past the real edit
    // point into an adjacent range.
    const caretCap = Math.max(0, caretAfterEdit - Math.max(delta, 0));
    prefixLen = Math.min(prefixLen, caretCap);

    const maxSuffix = maxPrefix - prefixLen;
    let suffixLen = 0;
    while (
      suffixLen < maxSuffix &&
      oldText[oldText.length - 1 - suffixLen] === newText[newText.length - 1 - suffixLen]
    ) {
      suffixLen++;
    }

    const editStart = prefixLen;
    const editOldEnd = oldText.length - suffixLen;

    const survivors: MentionRange[] = [];
    for (const range of this.mentionRanges) {
      if (range.end <= editStart) {
        survivors.push(range);
      } else if (range.start >= editOldEnd) {
        survivors.push({ ...range, start: range.start + delta, end: range.end + delta });
      }
      // else: the edit landed inside this range — drop it from tracking.
    }
    this.mentionRanges = survivors;
  }

  private handleKeydown(e: KeyboardEvent): void {
    // Backspace/Delete right at the edge of an accepted mention removes the
    // whole token atomically, ahead of the mention autocomplete's own key
    // handling (which does not claim these keys).
    if ((e.key === 'Backspace' || e.key === 'Delete') && this.tryAtomicMentionDelete(e)) {
      return;
    }

    // Let the mention autocomplete handle keys first.
    const autocomplete = this.shadowRoot?.querySelector('scion-mention-autocomplete') as
      | import('./mention-autocomplete.js').ScionMentionAutocomplete
      | null;
    if (autocomplete?.handleKeydown(e)) {
      return; // consumed by autocomplete
    }

    // On touch devices there is no Shift+Enter combo to insert a newline, so
    // Enter is left to its default textarea behavior there instead of sending.
    if (e.key === 'Enter' && !e.shiftKey && !e.isComposing && !isPrimaryInputTouch()) {
      e.preventDefault();
      this.handleSend();
    }
  }

  /**
   * If the caret sits at the edge of an accepted-mention range with no
   * active selection, delete the whole range in one keystroke: Backspace at
   * the range's end, Delete at its start. Returns true if it handled the
   * key (and called preventDefault), so the caller should not fall through
   * to default text-editing behavior.
   */
  private tryAtomicMentionDelete(e: KeyboardEvent): boolean {
    if (e.shiftKey || e.altKey || e.metaKey || e.ctrlKey || e.isComposing) return false;
    if (this.mentionRanges.length === 0) return false;

    const textarea = this.getTextareaElement();
    if (!textarea) return false;

    const selStart = textarea.selectionStart ?? this.text.length;
    const selEnd = textarea.selectionEnd ?? this.text.length;
    if (selStart !== selEnd) return false; // a real selection deletes normally

    const isBackspace = e.key === 'Backspace';
    const range = this.mentionRanges.find((r) =>
      isBackspace ? r.end === selStart : r.start === selStart
    );
    if (!range) return false;

    e.preventDefault();
    this.deleteMentionRange(range);
    return true;
  }

  /** Remove an accepted-mention range from `this.text` in one shot. */
  private deleteMentionRange(range: MentionRange): void {
    const before = this.text.slice(0, range.start);
    const after = this.text.slice(range.end);
    this.text = before + after;
    this.runeCount = countRunes(this.text);

    const delta = range.start - range.end; // negative: text got shorter
    this.mentionRanges = this.mentionRanges
      .filter((r) => r !== range)
      .map((r) =>
        r.start >= range.end ? { ...r, start: r.start + delta, end: r.end + delta } : r
      );

    // Drop the slug from send-time routing unless the text still literally
    // reads `@slug` elsewhere (e.g. a second mention of the same agent, or a
    // hand-edited remnant that lost its tracked range but kept the text).
    // This mirrors the send-time `trimmed.includes('@slug')` filter exactly,
    // so an atomic delete never de-routes an agent the send-time check would
    // still route (and vice versa).
    if (!this.text.includes('@' + range.slug)) {
      this.acceptedMentions.delete(range.slug);
    }

    this.saveDraft();

    const cursorPos = range.start;
    void this.updateComplete.then(() => {
      const ta = this.getTextareaElement();
      if (ta) {
        ta.setSelectionRange(cursorPos, cursorPos);
      }
      // An atomic delete bypasses the native input event the mention
      // autocomplete component normally listens to. Tell it directly so its
      // own bookkeeping (e.g. a dismissed-trigger position) doesn't go stale
      // relative to the new text, and it stays closed rather than reopening on
      // stale state (#1912).
      this.notifyMentionAutocompleteOfTextChange();
    });
  }

  private handleMentionAccept(e: CustomEvent<MentionAcceptDetail>): void {
    const { slug, triggerStart } = e.detail;
    const textarea = this.getTextareaElement();
    if (!textarea) return;

    // Compute what to replace: from @-trigger to current cursor position.
    const cursorPos = textarea.selectionStart ?? this.text.length;
    const before = this.text.slice(0, triggerStart);
    const after = this.text.slice(cursorPos);
    const insertion = `@${slug} `;

    this.text = before + insertion + after;
    this.runeCount = countRunes(this.text);

    // Shift any existing mention ranges that sit after the replaced region
    // (there's an accepted mention later in the text and this one was
    // inserted before it). The replaced region itself — the `@partial` query
    // just typed — cannot already contain a range: an accepted mention's
    // trailing space would have blocked the trigger from being found there.
    const delta = insertion.length - (cursorPos - triggerStart);
    this.mentionRanges = this.mentionRanges.map((r) =>
      r.start >= cursorPos ? { ...r, start: r.start + delta, end: r.end + delta } : r
    );

    // Track the newly accepted mention, including its trailing space, so
    // Backspace/Delete at its edges can remove it atomically (#1912).
    this.mentionRanges.push({ start: triggerStart, end: triggerStart + insertion.length, slug });
    this.acceptedMentions.add(slug);

    // Restore cursor position after the inserted text. The value itself is
    // already driven by `this.text` via the `live()`-bound textarea — no
    // need (and no longer safe) to also poke the native element's `.value`
    // directly here; doing so bypassed both Lit's and sl-textarea's own
    // dirty-checking and is what made later keystrokes stop visibly
    // updating the input until an unrelated re-render forced a resync
    // (#1912, and the reason #1689 removed the old liveMentionOverride).
    const newCursorPos = triggerStart + insertion.length;
    void this.updateComplete.then(() => {
      const ta = this.getTextareaElement();
      if (ta) {
        ta.setSelectionRange(newCursorPos, newCursorPos);
        focusElement(ta);
      }
    });
  }

  /**
   * The paperclip as a menu while artifacts are enabled: Upload file, or
   * Attach artifact (opens the picker). The picker itself is rendered here
   * too, so it shares the composer's lifetime.
   */
  private renderAttachMenu() {
    const full = this.pendingArtifacts.length >= MAX_MESSAGE_ARTIFACTS;
    return html`
      <sl-dropdown class="attach-menu" placement="top-start" hoist>
        <sl-icon-button
          slot="trigger"
          class="attach-btn"
          name="paperclip"
          label="Attach"
          ?disabled=${this.disabled || this.uploading}
        ></sl-icon-button>
        <sl-menu
          @sl-select=${(e: CustomEvent<{ item: { value: string } }>) =>
            this.handleAttachMenuSelect(e)}
        >
          <sl-menu-item value="file">
            <sl-icon slot="prefix" name="upload"></sl-icon>
            Upload file
          </sl-menu-item>
          <sl-menu-item value="artifact" ?disabled=${full}>
            <sl-icon slot="prefix" name="file-earmark-richtext"></sl-icon>
            Attach artifact…
          </sl-menu-item>
        </sl-menu>
      </sl-dropdown>
      <scion-artifact-picker
        .open=${this.artifactPickerOpen}
        .projectId=${this.projectId}
        .currentUserId=${this.currentUserId}
        .remaining=${MAX_MESSAGE_ARTIFACTS - this.pendingArtifacts.length}
        .attachedIds=${this.pendingArtifacts.map((a) => a.id)}
        @artifact-picker-select=${(e: CustomEvent<ArtifactPickerSelectDetail>) =>
          this.handleArtifactsPicked(e)}
        @artifact-picker-close=${() => {
          this.artifactPickerOpen = false;
        }}
      ></scion-artifact-picker>
    `;
  }

  private handleAttachMenuSelect(e: CustomEvent<{ item: { value: string } }>): void {
    if (e.detail.item.value === 'artifact') {
      this.artifactPickerOpen = true;
    } else {
      this.handleAttachClick();
    }
  }

  private handleArtifactsPicked(e: CustomEvent<ArtifactPickerSelectDetail>): void {
    const have = new Set(this.pendingArtifacts.map((a) => a.id));
    const added = e.detail.artifacts.filter((a) => !have.has(a.id));
    this.pendingArtifacts = [...this.pendingArtifacts, ...added].slice(0, MAX_MESSAGE_ARTIFACTS);
  }

  private removePendingArtifact(id: string): void {
    this.pendingArtifacts = this.pendingArtifacts.filter((a) => a.id !== id);
  }

  /** Render the picked artifacts as removable chips, next to file attachments. */
  private renderPendingArtifacts() {
    return html`
      <div class="pending-artifacts">
        ${this.pendingArtifacts.map(
          (a) => html`
            <div class="pending-artifact" title=${a.ref}>
              <sl-icon name="file-earmark-richtext"></sl-icon>
              <span class="artifact-name">${a.title}</span>
              <span class="artifact-version">· v${a.version}</span>
              <sl-icon-button
                class="remove-artifact"
                name="x-lg"
                label="Remove ${a.title}"
                @click=${() => this.removePendingArtifact(a.id)}
              ></sl-icon-button>
            </div>
          `
        )}
      </div>
    `;
  }

  /** Visibility notice shown under pending attachment chips (ptone/scion#4598, #4599). */
  private attachmentVisibilityText(): string {
    if (this.isDirectMessage()) {
      return this.peerName
        ? `Visible to you and ${this.peerName}`
        : 'Visible to you and the other participant';
    }
    const project = this.projectName || this.projectId;
    if (project) {
      return `Visible to everyone in ${project}`;
    }
    return 'Visible to members of this conversation';
  }

  /** Render the pending uploaded files as previews/chips. */
  private renderPendingFiles() {
    return html`
      <div class="pending-files">
        ${this.pendingFiles.map(
          (file, idx) => html`
            <div class="pending-file">
              ${INLINE_IMAGE_MIMES.has(file.mime.split(';')[0].trim().toLowerCase())
                ? html`<img src=${file.url} alt=${file.name} />`
                : html`<sl-icon name="file-earmark" style="font-size:var(--chat-fs-lg)"></sl-icon>`}
              <span class="file-name" title=${file.name}>${file.name}</span>
              <button class="remove-btn" @click=${() => this.removePendingFile(idx)}>
                &times;
              </button>
            </div>
          `
        )}
        ${isFeatureEnabled(ATTACHMENT_ARTIFACTS_FLAG)
          ? html`<div class="attachment-visibility">${this.attachmentVisibilityText()}</div>`
          : nothing}
      </div>
    `;
  }

  /**
   * Render the files the server would not take. A rejected file is not an
   * error about the message — the rest of the batch is still attached — so it
   * belongs next to the attachments rather than in a toast that replaces them.
   */
  private renderUploadFailures(): TemplateResult {
    return html`
      <div class="upload-failures">
        ${this.uploadFailures.map(
          (failure, index) => html`
            <div class="upload-failure">
              <sl-icon name="exclamation-triangle" style="font-size:var(--chat-fs-base)"></sl-icon>
              <span class="failure-name">${failure.name}</span>
              <span class="failure-reason">${failure.error}</span>
              <button
                class="dismiss-btn"
                aria-label="Dismiss ${failure.name}"
                @click=${(): void => this.dismissUploadFailure(index)}
              >
                &times;
              </button>
            </div>
          `
        )}
      </div>
    `;
  }

  /**
   * Dismiss one row. The × sits on the row, so it has to clear that row —
   * clearing the list would silently throw away the failures the user has not
   * read yet, which is the thing this surface exists to prevent.
   */
  private dismissUploadFailure(index: number): void {
    this.uploadFailures = this.uploadFailures.filter((_, i) => i !== index);
  }

  /** Open the hidden file input. */
  private handleAttachClick(): void {
    const input = this.shadowRoot?.querySelector('input[type="file"]') as HTMLInputElement | null;
    if (input) {
      input.value = '';
      input.click();
    }
  }

  /** Handle file selection from the file picker. */
  private async handleFileSelected(e: Event): Promise<void> {
    const input = e.target as HTMLInputElement;
    const files = input.files;
    if (!files || files.length === 0) return;
    await this.uploadFiles(Array.from(files));
  }

  private syncUploadingState(): void {
    this.uploading = this._uploadBatches.length > 0 || this._legacyUploadIds.length > 0;
  }

  private recordUploadFailures(newFailures: UploadFailure[]): void {
    if (newFailures.length === 0) return;
    this.uploadFailures = [...this.uploadFailures, ...newFailures];
  }

  private abortAllUploads(): void {
    for (const batch of this._uploadBatches) {
      batch.controller.abort();
    }
    this._uploadBatches = [];
    this._legacyUploadIds = [];
    this._inFlightUploadNames.clear();
    this.uploading = false;
  }

  /** Names already queued or currently uploading in this composer. */
  private getOccupiedAttachmentNames(): string[] {
    const names = this.pendingFiles.map((f) => f.name);
    for (const batchNames of this._inFlightUploadNames.values()) {
      names.push(...batchNames);
    }
    return names;
  }

  /** Cancel an in-progress large attachment upload batch (by ID, or latest if omitted). */
  private cancelUpload(batchId?: number): void {
    if (batchId !== undefined) {
      this._uploadBatches.find((b) => b.id === batchId)?.controller.abort();
      return;
    }
    this._uploadBatches[this._uploadBatches.length - 1]?.controller.abort();
  }

  /**
   * Upload one or more files to the attachment endpoint.
   * Shared by the file picker, paste handler, and drag-and-drop handler.
   */
  async uploadFiles(files: File[]): Promise<void> {
    if (files.length === 0) return;

    // Enforce max attachments.
    if (this.pendingFiles.length + files.length > 10) {
      this.dispatchEvent(
        new CustomEvent('composer-error', {
          detail: { message: 'Maximum 10 attachments per message' },
          bubbles: true,
          composed: true,
        })
      );
      return;
    }

    // The composer is reused across conversations. An upload that settles
    // after a switch belongs to the conversation it was made in, so its
    // result is dropped rather than attached to the one now open.
    const uploadKey = this.conversationKey;
    const switchedAway = (): boolean => this.conversationKey !== uploadKey;

    // Clear stale failures from a previous completed upload when no other
    // batch is currently in flight; overlapping batches append instead of
    // replacing each other's failures.
    if (this._uploadBatches.length === 0 && this._legacyUploadIds.length === 0) {
      this.uploadFailures = [];
    }

    // Give colliding files unique names before upload (case-insensitively and
    // after the hub's delivered-name reduction) so repeated clipboard pastes
    // like Windows' `image.png` are not rejected at send time (#10709).
    const dedupedFiles = deduplicateAttachmentFiles(files, this.getOccupiedAttachmentNames());
    const batchId = ++this._nextUploadBatchId;
    this._inFlightUploadNames.set(
      batchId,
      dedupedFiles.map((f) => f.name)
    );

    if (isFeatureEnabled('hub.large_uploads')) {
      const controller = new AbortController();
      const label =
        dedupedFiles.length === 1 ? dedupedFiles[0].name : `${dedupedFiles.length} files`;
      this._uploadBatches = [
        ...this._uploadBatches,
        { id: batchId, label, percent: 0, controller },
      ];
      this.syncUploadingState();
      try {
        const [{ uploadChatAttachments }, { getUploadLimits, formatUploadSize }] =
          await Promise.all([
            import('../../../client/chunked-upload.js'),
            import('../../../client/upload-limits.js'),
          ]);
        const limits = await getUploadLimits();
        if (switchedAway()) return;

        // Pre-send check against the hub's effective chat attachment limit
        // (the chunked / artifact limit, not the 100 MiB legacy clamp).
        const failures: UploadFailure[] = [];
        const accepted: File[] = [];
        for (const file of dedupedFiles) {
          if (file.size > limits.maxAttachmentSize) {
            failures.push({
              name: file.name,
              error: `exceeds the maximum size of ${formatUploadSize(limits.maxAttachmentSize)}`,
            });
          } else {
            accepted.push(file);
          }
        }

        if (accepted.length === 0) {
          this.recordUploadFailures(failures);
          return;
        }

        const result = await uploadChatAttachments(accepted, {
          ...(!this.isDirectMessage() ? { projectId: this.projectId } : {}),
          legacyMaxFileSize: limits.maxAttachmentSize,
          onProgress: (sent, total) => {
            if (switchedAway()) return;
            const pct = total > 0 ? Math.min(100, Math.round((sent / total) * 100)) : 100;
            this._uploadBatches = this._uploadBatches.map((b) =>
              b.id === batchId ? { ...b, percent: pct } : b
            );
          },
          signal: controller.signal,
        });
        if (switchedAway()) return;

        this.recordUploadFailures([...failures, ...result.failures]);
        if (result.attachments.length > 0) {
          this.pendingFiles = [...this.pendingFiles, ...result.attachments];
        }
      } catch (err) {
        if (switchedAway()) return;
        if (err instanceof Error && err.name === 'UploadCancelledError') {
          return;
        }
        this.dispatchEvent(
          new CustomEvent('composer-error', {
            detail: { message: err instanceof Error ? err.message : 'Upload failed' },
            bubbles: true,
            composed: true,
          })
        );
      } finally {
        this._inFlightUploadNames.delete(batchId);
        this._uploadBatches = this._uploadBatches.filter((b) => b.id !== batchId);
        if (!switchedAway()) {
          this.syncUploadingState();
        }
      }
      return;
    }

    const legacyId = batchId;
    this._legacyUploadIds = [...this._legacyUploadIds, legacyId];
    this.syncUploadingState();
    try {
      const { apiFetch } = await import('../../../client/api.js');
      const { getUploadLimits, formatUploadSize } =
        await import('../../../client/upload-limits.js');
      const limits = await getUploadLimits();
      if (switchedAway()) return;

      // A file over the hub's per-file limit is named with that limit here,
      // before anything is sent.
      const failures: UploadFailure[] = [];
      const accepted: File[] = [];
      for (const file of dedupedFiles) {
        if (file.size > limits.maxAttachmentSize) {
          failures.push({
            name: file.name,
            error: `exceeds the maximum size of ${formatUploadSize(limits.maxAttachmentSize)}`,
          });
        } else {
          accepted.push(file);
        }
      }

      if (accepted.length === 0) {
        this.recordUploadFailures(failures);
        return;
      }

      const formData = new FormData();
      // A DM belongs to no project, and the hub accepts only project-less
      // uploads there. The composer can still hold a projectId in a DM (an
      // agent DM carries the agent's project, a DM opened from a project
      // scope carries that project), so the field is left out for a DM.
      if (!this.isDirectMessage()) {
        formData.append('project_id', this.projectId);
      }
      for (const file of accepted) {
        formData.append('files', file);
      }

      const res = await apiFetch('/api/v1/chat/attachments', {
        method: 'POST',
        body: formData,
      });

      const data = (await res.json().catch(() => ({}))) as {
        attachments?: UploadedAttachment[];
        failures?: UploadFailure[];
        // The hub's error helper nests the reason under `error`; a plain
        // `message` is read too so a handler that answers flat is not silently
        // reduced to "Upload failed".
        error?: { message?: string };
        message?: string;
      };
      if (switchedAway()) return;

      // The server reports per file: some may be stored while others are
      // refused. Anything it did take is attached, and the refusals are named
      // rather than collapsed into one "upload failed".
      const batchFailures = [...failures, ...(data.failures ?? [])];
      this.recordUploadFailures(batchFailures);
      if (data.attachments?.length) {
        this.pendingFiles = [...this.pendingFiles, ...data.attachments];
      }

      // A failure with no per-file detail is about the request itself.
      if (!res.ok && batchFailures.length === 0) {
        this.dispatchEvent(
          new CustomEvent('composer-error', {
            detail: { message: data.error?.message || data.message || 'Upload failed' },
            bubbles: true,
            composed: true,
          })
        );
      }
    } catch (err) {
      if (switchedAway()) return;
      this.dispatchEvent(
        new CustomEvent('composer-error', {
          detail: { message: err instanceof Error ? err.message : 'Upload failed' },
          bubbles: true,
          composed: true,
        })
      );
    } finally {
      // Remove only this upload's own ID so a settle from an earlier
      // conversation cannot corrupt an active upload in the current one.
      this._inFlightUploadNames.delete(batchId);
      this._legacyUploadIds = this._legacyUploadIds.filter((id) => id !== legacyId);
      if (!switchedAway()) this.syncUploadingState();
    }
  }

  /**
   * Whether the open conversation is a DM: the parent says so, or the key
   * is a DM key. Either is enough, so a DM is never treated as a topic.
   */
  private isDirectMessage(): boolean {
    return this.conversationMode === 'dm' || this.conversationKey.startsWith('dm:');
  }

  /** Handle paste events — extract images from clipboard and upload. */
  private handlePaste(e: ClipboardEvent): void {
    const items = e.clipboardData?.items;
    if (!items) return;

    const imageFiles: File[] = [];
    for (const item of Array.from(items)) {
      if (item.type.startsWith('image/')) {
        const file = item.getAsFile();
        if (file) imageFiles.push(file);
      }
    }

    if (imageFiles.length > 0) {
      e.preventDefault();
      void this.uploadFiles(imageFiles);
      return;
    }

    // Auto-convert large text pastes to attachment (skip in edit mode —
    // edits don't support attachments).
    if (!this.editMessage) {
      const pastedText = e.clipboardData?.getData('text/plain');
      if (pastedText && countRunes(pastedText) > PASTE_TO_ATTACHMENT_THRESHOLD) {
        // Don't convert if already at attachment limit — let text enter textarea.
        if (this.pendingFiles.length >= 10) {
          return;
        }
        e.preventDefault();
        const blob = new Blob([pastedText], { type: 'text/plain' });
        const timestamp = new Date().toISOString().replace(/[:.]/g, '-').slice(0, 19);
        const file = new File([blob], `pasted-text-${timestamp}.txt`, { type: 'text/plain' });
        void this.uploadFiles([file]);
        showToast('Large paste converted to text attachment', 'primary');
      }
    }
  }

  /** Prevent default on dragover to allow drop. */
  private handleDragOver(e: DragEvent): void {
    e.preventDefault();
  }

  /** Show the drop zone overlay on drag enter. */
  private handleDragEnter(e: DragEvent): void {
    e.preventDefault();
    this.dragOver = true;
  }

  /** Hide the drop zone overlay on drag leave. */
  private handleDragLeave(e: DragEvent): void {
    // Only hide if we're leaving the composer-wrapper, not entering a child.
    const wrapper = e.currentTarget as HTMLElement;
    const related = e.relatedTarget as Node | null;
    if (related && wrapper.contains(related)) return;
    this.dragOver = false;
  }

  /** Handle file drop — extract files and upload. */
  private handleDrop(e: DragEvent): void {
    e.preventDefault();
    this.dragOver = false;
    const files = e.dataTransfer?.files;
    if (files && files.length > 0) {
      void this.uploadFiles(Array.from(files));
    }
  }

  /** Remove a pending file from the list. */
  private removePendingFile(index: number): void {
    this.pendingFiles = this.pendingFiles.filter((_, i) => i !== index);
  }

  private handleSend(): void {
    this.doSend(false);
  }

  /** Send the current message with the given interrupt flag. */
  private doSend(interrupt: boolean): void {
    if (!this.hasSendableContent()) return;
    const trimmed = this.text.trim();

    // Phase-3: If in edit mode, dispatch chat-edit instead of chat-send.
    if (this.editMessage) {
      this.dispatchEvent(
        new CustomEvent<ChatEditDetail>('chat-edit', {
          detail: {
            messageId: this.editMessage.messageId,
            text: trimmed,
          },
          bubbles: true,
          composed: true,
        })
      );
      this.text = '';
      this.runeCount = 0;
      this.resetMentionTracking();
      this.dispatchEvent(new CustomEvent('chat-cancel-edit', { bubbles: true, composed: true }));
      this.settleFocusAfterSend();
      return;
    }

    // Filter accepted mentions to those still literally present in the text.
    const mentions = [...this.acceptedMentions].filter((slug) => trimmed.includes(`@${slug}`));

    // W7: Collect attachment IDs from pending uploads.
    const attachmentIds = this.pendingFiles.map((f) => f.id);
    const artifactRefs = this.pendingArtifacts.map((a) => a.ref);

    // Save state for error recovery before clearing.
    const saved = this.snapshotComposer();

    // Phase-3: Build detail with optional replyToId.
    const detail: ChatSendDetail = {
      text: trimmed,
      interrupt,
      mentions,
      attachmentIds,
      ...(artifactRefs.length > 0 ? { artifactRefs } : {}),
      onSuccess: () => {
        // Input already cleared — nothing to do.
      },
      onError: () => {
        // Restore composer state so the user can retry.
        this.restoreComposer(saved);
      },
    };
    if (this.replyTo) {
      detail.replyToId = this.replyTo.messageId;
      if (this.replyTo.content) {
        detail.replyToContent = this.replyTo.content;
      }
    }

    // Optimistic clear — input empties immediately so the user can type the
    // next message without waiting for the network round-trip.
    // Note: reply-to state is NOT cleared here. The parent (chat-thread)
    // owns composerReplyTo and manages it: clearing on success, restoring
    // on failure. Dispatching chat-cancel-reply here would clear the
    // parent's state prematurely, making it unrecoverable on send failure.
    this.text = '';
    this.runeCount = 0;
    this.resetMentionTracking();
    this.pendingFiles = [];
    this.pendingArtifacts = [];
    this.clearDraft();
    this.settleFocusAfterSend();

    this.dispatchEvent(
      new CustomEvent<ChatSendDetail>('chat-send', {
        detail,
        bubbles: true,
        composed: true,
      })
    );
  }

  /**
   * The draft state a send or schedule clears optimistically, so a failure
   * can put it back (restoreComposer).
   */
  private snapshotComposer(): ComposerSnapshot {
    return {
      conversationKey: this.conversationKey,
      text: this.text,
      runeCount: this.runeCount,
      acceptedMentions: new Set(this.acceptedMentions),
      mentionRanges: [...this.mentionRanges],
      pendingFiles: [...this.pendingFiles],
      pendingArtifacts: [...this.pendingArtifacts],
      replyTo: this.replyTo,
    };
  }

  /**
   * Restore a snapshot after a failed send or schedule. A failure that
   * lands after a conversation switch must not put the old conversation's
   * state into the one now open: its text becomes that conversation's draft
   * (unless it already has one), and its uploads and artifacts, which belong
   * to it, are not restored.
   */
  private restoreComposer(saved: ComposerSnapshot): void {
    if (saved.conversationKey !== this.conversationKey) {
      saveDraftForConversation(saved.conversationKey, saved.text);
      return;
    }
    this.text = saved.text;
    this.runeCount = saved.runeCount;
    this.acceptedMentions = saved.acceptedMentions;
    this.mentionRanges = saved.mentionRanges;
    this.pendingFiles = saved.pendingFiles;
    this.pendingArtifacts = saved.pendingArtifacts;
    if (saved.replyTo) {
      this.replyTo = saved.replyTo;
    }
    // A failed send must not pop the keyboard back up on touch; the user
    // taps to retry or edit instead.
    this.settleFocusAfterSend();
  }

  /**
   * After a send (successful or failed) or a saved edit, touch devices
   * blur the composer so the on-screen keyboard retracts instead of
   * staying up over the thread the user is waiting to read. Desktop keeps
   * today's re-focus, since Enter still sends there and the user is likely
   * to keep typing.
   */
  private settleFocusAfterSend(): void {
    if (isPrimaryInputTouch()) {
      this.blurTextarea();
    } else {
      this.focusTextarea();
    }
  }

  /** Blur the composer's textarea, retracting the on-screen keyboard. */
  private blurTextarea(): void {
    const slTextarea = this.shadowRoot?.querySelector('sl-textarea');
    blurElement(slTextarea);
  }

  /**
   * Whether the user is mid-composition, used to hold off server-pushed
   * navigation that would pull the conversation out from under them: there
   * is draft text, or — on a touch-primary device only — focus is inside the
   * composer, which there means the on-screen keyboard is up. On desktop the
   * textarea keeps focus after every send, so focus alone says nothing.
   */
  get isComposing(): boolean {
    if (this.text.trim().length > 0) return true;
    const touchPrimary =
      typeof window !== 'undefined' && !!window.matchMedia?.(TOUCH_PRIMARY_QUERY).matches;
    return touchPrimary && this.shadowRoot?.activeElement != null;
  }

  /** Focus the textarea after send/cancel. */
  private focusTextarea(): void {
    void this.updateComplete.then(() => {
      requestAnimationFrame(() => {
        const slTextarea = this.shadowRoot?.querySelector('sl-textarea');
        if (slTextarea) {
          // preventScroll: this is not the fix for the off-screen-panel
          // horizontal drift (overflow:clip + inert on the panels is), but it
          // stops the message list from jumping when this runs while the
          // composer's panel isn't the one on screen.
          focusElement(slTextarea, { preventScroll: true });
        }
      });
    });
  }

  /**
   * Focus the textarea with the caret placed after the last character of the
   * current draft. Used for entry points (e.g. Reply) that must not disturb
   * the existing draft text but still need the caret at a predictable spot
   * so typing continues the message rather than landing mid-draft.
   */
  private focusTextareaCaretEnd(): void {
    void this.updateComplete.then(() => {
      requestAnimationFrame(() => {
        void this.applyCaretEndFocus();
      });
    });
  }

  /**
   * Does the actual work for `focusTextareaCaretEnd()`. If `<sl-textarea>`
   * has not finished its own first render yet — e.g. `replyTo` is already
   * set on initial mount, before the child element has upgraded —
   * `getTextareaElement()` returns null because its shadow DOM doesn't exist
   * yet. In that case, wait once for the child's own `updateComplete` (if it
   * exposes one) and retry before giving up. If the inner textarea is still
   * unavailable, fall back to focusing the `<sl-textarea>` host so focus is
   * not silently dropped.
   */
  private async applyCaretEndFocus(): Promise<void> {
    let ta = this.getTextareaElement();
    if (!ta) {
      const slTextarea = this.shadowRoot?.querySelector('sl-textarea');
      const pendingUpdate = (slTextarea as { updateComplete?: Promise<unknown> } | null)
        ?.updateComplete;
      if (pendingUpdate) {
        await pendingUpdate;
      }
      ta = this.getTextareaElement();
    }
    if (ta) {
      const end = ta.value.length;
      ta.setSelectionRange(end, end);
      focusElement(ta, { preventScroll: true });
      return;
    }
    const slTextarea = this.shadowRoot?.querySelector('sl-textarea');
    if (slTextarea) {
      focusElement(slTextarea, { preventScroll: true });
    }
  }

  /** Text or attachments, within the length limit, while the composer is enabled. */
  private hasSendableContent(): boolean {
    const hasContent =
      this.text.trim() !== '' || this.pendingFiles.length > 0 || this.pendingArtifacts.length > 0;
    return hasContent && this.runeCount <= MAX_MESSAGE_LENGTH && !this.disabled;
  }

  /** Is there something sendable, so the send menu has an action to offer? */
  private canOfferSendMenu(): boolean {
    return this.hasSendableContent() && !this.editMessage;
  }

  /**
   * Show the send menu: the popup for a right-click, the action sheet for
   * the browser's own touch long-press (Android fires `contextmenu` for it).
   */
  private handleSendContextMenu(e: MouseEvent): void {
    const fromTouchPress = this.sendLongPress.pressing;
    if (this.sendLongPress.contextMenu(e)) return;
    e.preventDefault();
    if (!this.hasSendableContent()) return;
    if (fromTouchPress) {
      if (this.canOfferSendMenu()) this.showSendSheet = true;
      return;
    }
    this.showSendContextMenu = true;
  }

  /**
   * A touch long-press on Send opens the send menu as an action sheet. The
   * long-press swallows the press's own click, so it never also sends.
   */
  private readonly handleSendPointerDown = (e: PointerEvent): void => {
    if (!this.canOfferSendMenu()) {
      this.sendLongPress.cancel();
      return;
    }
    this.sendLongPress.pointerDown(e, () => {
      if (!this.canOfferSendMenu()) return;
      this.showSendContextMenu = false;
      this.showSendSheet = true;
    });
  };

  private readonly handleSendSheetSelect = (e: CustomEvent<ActionSheetSelectDetail>): void => {
    if (e.detail.id === 'send-interrupt') this.sendInterruptOnSheetClose = true;
    if (e.detail.id === 'schedule-send' && !this.scheduleBlockedReason()) {
      this.scheduleOnSheetClose = true;
    }
  };

  /**
   * The send sheet's items: "Send with interruption", and "Schedule send…"
   * when the parent enables it (disabled while it cannot be used, like the
   * popup's item).
   */
  private sendSheetItems(): ActionSheetItem[] {
    if (!this.scheduleSendEnabled) return [SEND_SHEET_INTERRUPT];
    return [
      SEND_SHEET_INTERRUPT,
      {
        id: 'schedule-send',
        label: 'Schedule send…',
        icon: 'clock',
        disabled: this.scheduleBlockedReason() !== '',
      },
    ];
  }

  /**
   * The sheet has closed, by a choice, Cancel, Esc or the backdrop. The
   * send runs only now: closing the dialog hands focus back to whatever
   * had it before (often the textarea), and sending first would let that
   * restore undo the send's touch blur and bring the keyboard back up.
   * Cancel sends nothing and leaves the draft and focus as they were.
   */
  private readonly handleSendSheetClose = (): void => {
    this.showSendSheet = false;
    if (this.scheduleOnSheetClose) {
      this.scheduleOnSheetClose = false;
      this.showScheduleDialog = true;
      return;
    }
    if (!this.sendInterruptOnSheetClose) return;
    this.sendInterruptOnSheetClose = false;
    this.doSend(true);
  };

  /** Send the message with interruption from the context menu. */
  private handleSendWithInterrupt(): void {
    this.showSendContextMenu = false;
    this.doSend(true);
  }

  /** Close the send context menu. */
  private closeSendContextMenu(): void {
    this.showSendContextMenu = false;
  }

  /**
   * Why "Schedule send…" is unavailable right now, or '' when it is
   * available: there must be text to schedule, not an edit in progress,
   * and no staged attachments or artifact references (they cannot be
   * scheduled).
   */
  private scheduleBlockedReason(): string {
    if (this.editMessage) return 'Finish or cancel the edit first';
    if (this.pendingFiles.length > 0) return 'Attachments cannot be scheduled';
    if (this.pendingArtifacts.length > 0) return 'Artifact references cannot be scheduled';
    if (!this.text.trim()) return 'Type a message to schedule';
    return '';
  }

  /** The "Schedule send…" menu item, disabled with a reason when unavailable. */
  private renderScheduleMenuItem(): TemplateResult {
    const reason = this.scheduleBlockedReason();
    const blocked = reason !== '';
    return html`
      <div
        class="send-context-item schedule-send-item ${blocked ? 'disabled' : ''}"
        aria-disabled=${blocked ? 'true' : 'false'}
        title=${reason}
        @click=${this.handleScheduleMenuItem}
      >
        <sl-icon name="clock"></sl-icon>
        Schedule send…
      </div>
    `;
  }

  private readonly handleScheduleMenuItem = (): void => {
    if (this.scheduleBlockedReason()) return;
    this.showSendContextMenu = false;
    this.showScheduleDialog = true;
  };

  private readonly handleScheduleCancel = (): void => {
    this.showScheduleDialog = false;
  };

  private readonly handleScheduleConfirm = (e: CustomEvent<ScheduleConfirmDetail>): void => {
    this.showScheduleDialog = false;
    this.doSchedule(e.detail.fireAt, e.detail.wake);
  };

  /**
   * Schedule the current text for `fireAt`: clears the composer like a send
   * and dispatches `chat-schedule`; the parent restores it via onError.
   */
  private doSchedule(fireAt: string, wake?: boolean): void {
    if (this.editMessage || this.pendingFiles.length > 0 || this.pendingArtifacts.length > 0)
      return;
    const trimmed = this.text.trim();
    if (!trimmed) return;

    const saved = this.snapshotComposer();

    const detail: ChatScheduleDetail = {
      text: trimmed,
      fireAt,
      onSuccess: () => {
        // Input already cleared — nothing to do.
      },
      onError: () => {
        this.restoreComposer(saved);
      },
    };
    if (this.replyTo) {
      detail.replyToId = this.replyTo.messageId;
    }
    if (wake) {
      detail.wake = true;
    }

    this.text = '';
    this.runeCount = 0;
    this.resetMentionTracking();
    this.clearDraft();
    this.settleFocusAfterSend();

    this.dispatchEvent(
      new CustomEvent<ChatScheduleDetail>('chat-schedule', {
        detail,
        bubbles: true,
        composed: true,
      })
    );
  }

  /**
   * Put text back into the composer: the text of a cancelled scheduled
   * message (`onlyIfEmpty`, so a draft is never replaced) or of a failed
   * one (Copy to composer, appended to a draft on a new line). Nothing
   * happens while a message is being edited. Returns whether the text was
   * placed.
   */
  restoreText(text: string, { onlyIfEmpty = false }: { onlyIfEmpty?: boolean } = {}): boolean {
    if (!text || this.editMessage || this.disabled) return false;
    const hasDraft =
      this.text.trim() !== '' || this.pendingFiles.length > 0 || this.pendingArtifacts.length > 0;
    if (onlyIfEmpty && hasDraft) return false;
    this.text = this.text.trim() === '' ? text : `${this.text.replace(/\s+$/, '')}\n${text}`;
    this.runeCount = countRunes(this.text);
    this.saveDraft();
    return true;
  }

  /**
   * Pre-fill resolved `@slug ` tokens at the start of the draft (e.g. from
   * "Reply all"), registering each in `mentionRanges` + `acceptedMentions`
   * while preserving existing draft text and any already-present mentions.
   *
   * When `opts.leadIn` is supplied (e.g. `'cc '` for agent-authored replies so
   * the message does not start with a leading `@mention`), the prefix starts
   * with `leadIn` without including `leadIn` in `mentionRanges`. If the draft
   * already begins with `leadIn`, it is not repeated.
   */
  seedMentions(slugs: readonly string[], opts: { leadIn?: string } = {}): void {
    const leadIn = opts.leadIn ?? '';
    const uniqueSlugs: string[] = [];
    const seenLower = new Set<string>();
    for (const raw of slugs) {
      const slug = raw.trim();
      if (!slug) continue;
      const lower = slug.toLowerCase();
      if (seenLower.has(lower)) continue;
      seenLower.add(lower);
      uniqueSlugs.push(slug);
    }
    if (uniqueSlugs.length === 0) {
      this.focusTextareaCaretEnd();
      return;
    }

    const missingSlugs: string[] = [];
    for (const slug of uniqueSlugs) {
      this.acceptedMentions.add(slug);
      if (!hasStandaloneMentionToken(this.text, slug)) {
        missingSlugs.push(slug);
      }
    }

    if (missingSlugs.length > 0) {
      const mentionText = missingSlugs.map((s) => `@${s} `).join('');
      const hasLeadIn = leadIn !== '' && this.text.startsWith(leadIn);

      if (hasLeadIn) {
        let insertAt = leadIn.length;
        for (;;) {
          const nextRange = this.mentionRanges.find((r) => r.start === insertAt);
          if (!nextRange) break;
          insertAt = nextRange.end;
        }
        this.text = this.text.slice(0, insertAt) + mentionText + this.text.slice(insertAt);

        const shifted = this.mentionRanges.map((r) =>
          r.start >= insertAt
            ? { ...r, start: r.start + mentionText.length, end: r.end + mentionText.length }
            : r
        );
        const insertedRanges: MentionRange[] = [];
        let offset = insertAt;
        for (const slug of missingSlugs) {
          const tokenLen = slug.length + 2; // `@${slug} `
          insertedRanges.push({ start: offset, end: offset + tokenLen, slug });
          offset += tokenLen;
        }
        this.mentionRanges = [...shifted, ...insertedRanges];
      } else {
        const prefix = `${leadIn}${mentionText}`;
        this.text = `${prefix}${this.text}`;
        const shifted = this.mentionRanges.map((r) => ({
          ...r,
          start: r.start + prefix.length,
          end: r.end + prefix.length,
        }));
        const insertedRanges: MentionRange[] = [];
        let offset = leadIn.length;
        for (const slug of missingSlugs) {
          const tokenLen = slug.length + 2; // `@${slug} `
          insertedRanges.push({ start: offset, end: offset + tokenLen, slug });
          offset += tokenLen;
        }
        this.mentionRanges = [...insertedRanges, ...shifted];
      }

      this.runeCount = countRunes(this.text);
      this.saveDraft();
    } else if (
      leadIn !== '' &&
      !this.text.startsWith(leadIn) &&
      this.text.trimStart().startsWith('@')
    ) {
      // Prepend `leadIn` even when every slug is already present so a leading `@mention` does not override the reply-target agent on the hub.
      this.text = `${leadIn}${this.text}`;
      this.mentionRanges = this.mentionRanges.map((r) => ({
        ...r,
        start: r.start + leadIn.length,
        end: r.end + leadIn.length,
      }));
      this.runeCount = countRunes(this.text);
      this.saveDraft();
    }

    void this.updateComplete.then(async () => {
      const slTextarea = this.shadowRoot?.querySelector('sl-textarea') as {
        updateComplete?: Promise<unknown>;
      } | null;
      if (slTextarea?.updateComplete) {
        await slTextarea.updateComplete;
      }
      const ta = this.getTextareaElement();
      if (ta) {
        const end = ta.value.length;
        ta.setSelectionRange(end, end);
      }
      this.notifyMentionAutocompleteOfTextChange();
    });
    this.focusTextareaCaretEnd();
  }

  /**
   * The text field's border-box height in CSS px, or null before it
   * renders. Read by the thread to work out how much room the field has
   * (composer-room.ts).
   */
  fieldHeight(): number | null {
    const field = this.getTextareaElement();
    return field ? field.getBoundingClientRect().height : null;
  }

  /**
   * The height in CSS px the tight-frame compaction frees (see the
   * tight-frame styles): the destination chip and footer row, taken out of
   * flow but still measurable, plus the padding it trims. 0 outside a tight
   * frame. Read by the thread, which adds it back to the field's cap so
   * crossing the tight threshold never moves the field (composer-room.ts).
   */
  tightSavings(): number {
    const root = this.shadowRoot;
    if (!root) return 0;
    const outOfFlow = (el: Element | null | undefined): el is HTMLElement =>
      !!el && getComputedStyle(el).position === 'absolute';
    let saved = 0;
    const chip = [...root.children].find(
      (el) => el.localName === 'sl-dropdown' || el.classList.contains('destination-chip')
    );
    if (outOfFlow(chip)) saved += chip.getBoundingClientRect().height;
    const footer = root.querySelector('.footer-row');
    if (outOfFlow(footer)) {
      saved +=
        footer.getBoundingClientRect().height +
        (parseFloat(getComputedStyle(footer).marginTop) || 0);
    }
    // The padding the tight frame trims: measured against its usual
    // 0.75rem, top (in the context rows while they show) and bottom.
    const tight = parseFloat(getComputedStyle(this).getPropertyValue('--scion-chat-tight')) || 0;
    const column = root.querySelector('.composer');
    if (tight > 0 && column) {
      const rem = parseFloat(getComputedStyle(document.documentElement).fontSize) || 16;
      const rows = root.querySelector('.composer-context-rows');
      const top = parseFloat(getComputedStyle(rows ?? column).paddingTop) || 0;
      const bottom = parseFloat(getComputedStyle(column).paddingBottom) || 0;
      saved += 0.75 * rem - top + (0.75 * rem - bottom);
    }
    return saved;
  }

  /**
   * How much of the composer is cut off when the frame is too short for it,
   * in CSS px: the context rows' height their wrapper clips away, plus any
   * content past the composer's own box. 0 while everything shows. Read by
   * the thread so it sizes the field from the composer's natural height,
   * not the clipped one (composer-room.ts).
   */
  clippedHeight(): number {
    const root = this.shadowRoot;
    if (!root) return 0;
    let clipped = Math.max(0, this.scrollHeight - this.clientHeight);
    const wrapper = root.querySelector('.composer-context');
    const rows = root.querySelector('.composer-context-rows');
    if (wrapper && rows) {
      clipped += Math.max(
        0,
        rows.getBoundingClientRect().height - wrapper.getBoundingClientRect().height
      );
    }
    return clipped;
  }

  /**
   * The field's border-box height in CSS px for `lines` lines of draft: the
   * lines at the field's line height plus its vertical padding. Read by the
   * thread for the field's two-line floor (composer-room.ts).
   */
  fieldLinesHeight(lines: number): number {
    const field = this.getTextareaElement();
    if (!field) return 0;
    const style = getComputedStyle(field);
    const lineHeight = parseFloat(style.lineHeight) || 1.4 * parseFloat(style.fontSize) || 0;
    return (
      lines * lineHeight +
      (parseFloat(style.paddingTop) || 0) +
      (parseFloat(style.paddingBottom) || 0)
    );
  }

  /**
   * Get the underlying HTMLTextAreaElement from the sl-textarea shadow DOM.
   */
  private getTextareaElement(): HTMLTextAreaElement | null {
    const slTextarea = this.shadowRoot?.querySelector('sl-textarea');
    if (!slTextarea) return null;
    // Shoelace sl-textarea wraps a native <textarea> inside its shadow root.
    return (slTextarea.shadowRoot?.querySelector('textarea') as HTMLTextAreaElement) ?? null;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-chat-composer': ScionChatComposer;
  }
}
