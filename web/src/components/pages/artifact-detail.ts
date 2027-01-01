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
 * Artifact page
 *
 * Shows an artifact's title, owner and versions, and renders the entry of
 * the version shown: markdown in a sandboxed preview frame
 * (<scion-artifact-markdown-frame>), text read-only in <scion-code-editor>,
 * raster images with <img>, and HTML bundles in a sandboxed frame served
 * under a short-lived view capability. Other types are offered as a
 * download. Tabs list the version's files and the artifact's versions;
 * Edit publishes a changed entry as a new version and Upload new version
 * publishes new files. Review opens a markdown entry with a CriticMarkup
 * toolbar and saves the marked-up copy as a version of kind review; while
 * the current version is a review the page shows it as pending, and a
 * review's preview can show its marks, the text with every mark rejected
 * (Clean) or accepted (Accepted). Edit, Review and Upload new version are
 * shown only when the hub reports canPublish; for a caller with canReview
 * (a review grant, ptone/scion#4538) only Review is shown. Share is shown
 * for canManage. Retention… (the Retention and access dialog: expiry,
 * revoke links, remove grants) is shown for canShare without canManage (a
 * steward), and Delete… for canRetire (ptone/scion#4535). With the
 * experiment web.artifact_manage_access on (ptone/scion#7107), one Manage
 * access button, shown for canShare, replaces Share and Retention…; it
 * opens the Share dialog in manage mode, with each section decided from
 * the same flags. Move… and Delete… are unchanged. An artifact whose owner
 * was deleted has the Owner deleted badge and its owner struck through;
 * the meta row shows when it expires.
 * Route: /projects/{projectId}/artifacts/{artifactId}[/v/{seq}]
 */

import { LitElement, html, css, nothing } from 'lit';
import type { PropertyValues, TemplateResult } from 'lit';
import { customElement, property, query, state } from 'lit/decorators.js';

import type { Agent, PageData } from '../../shared/types.js';
import { apiFetch, extractApiError } from '../../client/api.js';
import { loadRecentUsers, searchUsers, type DirectoryUser } from '../../client/user-directory.js';
import type { MentionMember } from '../shared/chat/mention-autocomplete.js';
import { current, projectTrail, projectsRoot, type Named } from '../../client/crumbs.js';
import { dispatchPageTitle } from '../../client/page-title.js';
import { projectLabelNow, resolveProjectLabel } from '../../client/project-label.js';
import {
  addLeaveGuard,
  navigateTo,
  replaceSearch,
  stripBasePath,
} from '../../client/navigation.js';
import { ACCOUNT_TEARDOWN_EVENT } from '../../utils/auth.js';
import { clearAllAutoConfirmStorage } from '../../client/app-autoconfirm-storage.js';
import {
  ARTIFACT_MANAGE_ACCESS_FLAG,
  ARTIFACTS_APPS_FLAG,
  ARTIFACTS_HTML_REVIEWS_FLAG,
  ARTIFACTS_OPEN_REVIEW_CHECK_FLAG,
  ARTIFACTS_REVIEW_DRAFTS_FLAG,
  ARTIFACTS_REVIEW_MENTIONS_FLAG,
  ARTIFACTS_REVIEW_REQUESTS_FLAG,
  CODE_SPAN_MENTIONS_FLAG,
  FEATURE_FLAGS_CHANGED_EVENT,
  artifactsLiveRefreshEnabled,
  isFeatureEnabled,
} from '../../utils/feature-flags.js';
import {
  loadHTMLReview,
  type ComputeHTMLOverlayInput,
  type HTMLHighlightRect,
  type HTMLHighlightStyle,
  type HTMLLocateRequest,
  type HTMLOverlayBubble,
  type HTMLOverlayBubbleItem,
  type HTMLOverlayModel,
  type HTMLReviewBridgeLike,
  type HTMLReviewPanelElement,
  type HTMLReviewPanelStateSnapshot,
  type HTMLReviewThemeChoice,
  type HTMLSelectionEvent,
  type HTMLTextSelectionEvent,
  type HTMLVisibleLayoutEvent,
} from '../artifact-review/html-review-loader.js';
import {
  describeCompactAppFeedback,
  loadArtifactAppModule,
  type AppLiveReadinessController,
  type AppLiveReadinessState,
  type ArtifactAppController,
  type ArtifactAppStateSnapshot,
} from '../artifact-app/app-loader.js';
import type { AppLoadResponse } from '../../client/artifacts-app.js';
import { formatInstant, formatRelative } from '../../utils/time.js';
import { DialogKeyboardController, keyboardSafeDialogStyles } from '../shared/dialog-keyboard.js';
import { touchMenuItemStyles } from '../shared/touch-styles.js';
import { ReviewHeartbeat } from '../../client/review-heartbeat.js';
import {
  ReviewDraftController,
  draftStatusText,
  formatDraftTime,
  type DraftSnapshot,
} from '../../client/review-draft.js';
import { showToast } from '../../utils/toast.js';
import { copyToClipboard, copyWithToast, showCopyFailedToast } from '../../utils/clipboard.js';
import {
  countRunes,
  DraftConflictError,
  MAX_INLINE_TEXT_BYTES,
  MAX_REVIEW_REQUEST_NOTE_RUNES,
  artifactArchiveUrl,
  artifactDownloadUrl,
  artifactFileUrl,
  artifactOriginOf,
  artifactPagePath,
  baseName,
  checkArtifactMentions,
  deleteReviewDraft,
  discardReasonText,
  dismissReviewRequest,
  DismissReviewRequestError,
  downloadTextFile,
  formatBytes,
  getReviewDraft,
  isInlineType,
  isRemoteFile,
  listGrants,
  listReviewRequests,
  listVersions,
  mintView,
  newTabViewUrl,
  parseArtifactPagePath,
  PublishError,
  publishErrorMessage,
  publishFiles,
  rendererFor,
  ReviewOpenError,
  ReviewWakeOfferError,
  safeReviewDownloadName,
  subscribeArtifactChanges,
  withdrawReviewRequest,
  WithdrawReviewRequestError,
} from '../../client/artifacts.js';
import type {
  Artifact,
  ArtifactChangeEvent,
  ArtifactChangesSubscription,
  ArtifactFile,
  ArtifactOrigin,
  ArtifactResponse,
  ArtifactRenderer,
  ArtifactVersion,
  CarriedReviewDraft,
  DiscardedVersion,
  FinalizeGrant,
  PendingPublish,
  PublishFile,
  ReviewDeliveryInfo,
  ReviewDraft,
  ReviewOpenEntry,
  ReviewRequestInfo,
  ViewResponse,
} from '../../client/artifacts.js';
import type { WakeOffer } from '../../client/wake-offer.js';
import { principalLabel, principalName, shortId } from '../../client/principal-names.js';
import { chatConversationPath } from '../../client/chat-routes.js';
import { getLanguageFromPath } from '../shared/code-editor.js';
import type { ScionCodeEditor } from '../shared/code-editor.js';
import type { CriticView } from '../shared/artifact-markdown-frame.js';
import {
  countCritic,
  criticToolBlocked,
  criticToolEdit,
  diffNewCriticComments,
  projectCritic,
} from '../../utils/critic.js';
import type { CriticCounts, CriticTool } from '../../utils/critic.js';
import {
  findOutOfMarkEdits,
  revertAllOutOfMarkEdits,
  revertOutOfMarkEdit,
} from '../../utils/critic-unmarked.js';
import type { OutOfMarkEdit } from '../../utils/critic-unmarked.js';
import '../shared/artifact-markdown-frame.js';
import {
  HtmlLinkBridge,
  renderUntrustedViewFrame,
  untrustedViewFrameStyles,
} from '../shared/untrusted-view-frame.js';
import { isStandaloneMode, STANDALONE_DISPLAY_QUERY } from '../../client/viewport.js';
import type { StandaloneArtifactViewTarget } from '../shared/artifact-standalone-view.js';
import '../shared/detail-header.js';
import '../shared/artifact-publish-dialog.js';
import '../shared/artifact-move-dialog.js';
import '../shared/artifact-transfer-dialog.js';
import '../shared/artifact-share-dialog.js';
import '../shared/artifact-request-review-dialog.js';
import '../shared/artifact-review-submit-dialog.js';
import type { ScionReviewSubmitDialog } from '../shared/artifact-review-submit-dialog.js';
import { extractProseMentionTokens } from '../shared/chat/prose-mentions.js';
import {
  canRequestArtifactReview,
  capabilitiesFrom,
  showManageAccess,
} from '../shared/artifact-access-sections.js';
import type { AccessCapabilities } from '../shared/artifact-access-sections.js';
import '../shared/artifact-delete-dialog.js';
import { ownerDeletedBadge, ownerDeletedStyles } from '../shared/artifact-owner-deleted.js';
import '../shared/code-editor.js';
import type { ArtifactPreviewOpenDetail } from '../../client/artifact-preview.js';
import type { PreviewTarget } from '../shared/chat/chat-file-preview.js';
import './not-found.js';
import { loadReviewEditor, preloadReviewEditor } from '../artifact-review/review-editor-loader.js';
import { showConfirm } from '../shared/confirm-dialog.js';
import { countTopLevelBlocks } from '../../utils/markdown-blocks.js';
import type {
  ReviewChangeDetail,
  ReviewEditorElement,
} from '../artifact-review/review-editor-loader.js';

type Tab = 'preview' | 'files' | 'history';

/** How often a return to the tab may re-read the version list (ptone/scion#6851). */
const VERSIONS_RECHECK_MS = 30_000;

/** Per-artifact sessionStorage prefix for the Live toggle preference (ptone/scion#12794). */
const LIVE_STORAGE_KEY_PREFIX = 'scion:artifact:live:v1:';
/** Settle delay after all deferral guards clear before applying a queued live reload. */
const LIVE_SETTLE_DELAY_MS = 300;
const LIVE_RECONNECT_INITIAL_MS = 1000;
const LIVE_RECONNECT_MAX_MS = 30_000;
const LIVE_MAX_AGE_RECONNECT_MIN_MS = 250;
const LIVE_MAX_AGE_RECONNECT_MAX_MS = 750;

function readLiveRefreshPref(artifactId: string): boolean {
  if (!artifactId) return false;
  try {
    return window.sessionStorage.getItem(`${LIVE_STORAGE_KEY_PREFIX}${artifactId}`) === '1';
  } catch {
    return false;
  }
}

function writeLiveRefreshPref(artifactId: string, enabled: boolean): void {
  if (!artifactId) return;
  try {
    const key = `${LIVE_STORAGE_KEY_PREFIX}${artifactId}`;
    if (enabled) {
      window.sessionStorage.setItem(key, '1');
    } else {
      window.sessionStorage.removeItem(key);
    }
  } catch {
    // sessionStorage unavailable; preference remains in-memory for this mount.
  }
}

function clearAllLiveRefreshStorage(): void {
  try {
    const storage = window.sessionStorage;
    for (const key of Object.keys(storage)) {
      if (key.startsWith(LIVE_STORAGE_KEY_PREFIX)) {
        storage.removeItem(key);
      }
    }
  } catch {
    // sessionStorage unavailable; ignore.
  }
}

function isTerminalAppRequest(state: string): boolean {
  return state === 'completed' || state === 'failed' || state === 'expired' || state === 'canceled';
}

/** A version kind as the page shows it (ptone/scion#6852). */
export function versionKindLabel(kind: string): string {
  if (kind === 'publish') return 'Publish';
  if (kind === 'review') return 'Review';
  if (kind === 'attachment') return 'Attachment';
  return kind;
}

/**
 * Formats a user-facing notice from the hub's post-finalize reviewDelivery
 * outcome when the owning agent was suspended (ptone/scion#8946).
 */
export function reviewDeliveryNotice(delivery: ReviewDeliveryInfo): {
  message: string;
  variant: 'primary' | 'warning';
} {
  const name = delivery.agentSlug ? `@${delivery.agentSlug}` : 'The owning agent';
  const detail = delivery.message ? `: ${delivery.message}` : '';
  switch (delivery.status) {
    case 'auto_waking':
      return {
        message: `Review saved. Waking ${name} to deliver the review.`,
        variant: 'primary',
      };
    case 'woken':
      return {
        message: `Review saved. ${name} was woken and notified.`,
        variant: 'primary',
      };
    case 'waking':
      return {
        message: `Review saved. ${name} is starting; the review notice will be sent when it is ready, if the start completes.`,
        variant: 'primary',
      };
    case 'wake_refused':
      return {
        message: `Review saved, but ${name} could not be woken${detail}. The agent was not notified.`,
        variant: 'warning',
      };
    case 'wake_failed':
      return {
        message: `Review saved, but waking or notifying ${name} failed${detail}. The agent was not notified.`,
        variant: 'warning',
      };
    case 'suspended':
    default:
      return {
        message: `Review saved. ${name} is suspended and was not notified.`,
        variant: 'warning',
      };
  }
}

export type ReviewWakeChoice = 'wake' | 'submit' | 'cancel';

/**
 * Prompts the user when submitting a review of a user-suspended agent's
 * artifact (ptone/scion#8946).
 * - "Wake and submit" (or Enter outside buttons/inputs): resolves `'wake'`.
 * - "Submit without waking": resolves `'submit'`.
 * - Escape, close button, or any other dismissal: resolves `'cancel'` so
 *   dismissing the dialog never submits the review (matching chat's wake
 *   dialog dismissal semantics).
 */
export function confirmReviewWake(offer: WakeOffer): Promise<ReviewWakeChoice> {
  const name = offer.agentSlug ? `@${offer.agentSlug}` : 'This agent';
  return new Promise<ReviewWakeChoice>((resolve) => {
    const dialog = document.createElement('sl-dialog');
    dialog.label = 'Agent is suspended';

    let resolved = false;
    function cleanup(result: ReviewWakeChoice): void {
      if (resolved) return;
      resolved = true;
      dialog.open = false;
      dialog.addEventListener(
        'sl-after-hide',
        () => {
          dialog.remove();
          resolve(result);
        },
        { once: true }
      );
    }

    // Intercept close requests so overlay clicks stay open (matching
    // confirm-dialog.ts) while Escape / close button cancel without submitting.
    dialog.addEventListener('sl-request-close', (e: Event) => {
      e.preventDefault();
      const detail = (e as CustomEvent<{ source: string }>).detail;
      if (detail?.source === 'overlay') {
        return;
      }
      cleanup('cancel');
    });

    // Guard against any unexpected hide without a button click.
    dialog.addEventListener(
      'sl-after-hide',
      () => {
        if (resolved) return;
        resolved = true;
        dialog.remove();
        resolve('cancel');
      },
      { once: true }
    );

    const body = document.createElement('div');
    body.style.whiteSpace = 'pre-line';
    body.textContent = `${name} is suspended. Wake it to deliver this review?`;
    dialog.appendChild(body);

    const submitBtn = document.createElement('sl-button');
    submitBtn.slot = 'footer';
    submitBtn.setAttribute('variant', 'default');
    submitBtn.textContent = 'Submit without waking';
    submitBtn.addEventListener('click', () => cleanup('submit'));
    dialog.appendChild(submitBtn);

    const wakeBtn = document.createElement('sl-button');
    wakeBtn.slot = 'footer';
    wakeBtn.setAttribute('variant', 'primary');
    wakeBtn.textContent = 'Wake and submit';
    wakeBtn.style.marginInlineStart = '0.5rem';
    wakeBtn.addEventListener('click', () => cleanup('wake'));
    dialog.appendChild(wakeBtn);

    dialog.addEventListener('keydown', (e: KeyboardEvent) => {
      if (e.key === 'Enter') {
        const tag = (e.target as HTMLElement)?.tagName?.toLowerCase();
        if (
          tag === 'textarea' ||
          tag === 'input' ||
          tag === 'sl-textarea' ||
          tag === 'sl-input' ||
          tag === 'button' ||
          tag === 'sl-button'
        ) {
          return;
        }
        e.preventDefault();
        cleanup('wake');
      }
    });

    if (document.documentElement.classList.contains('sl-theme-dark')) {
      dialog.classList.add('sl-theme-dark');
    }
    dialog.style.setProperty('--sl-panel-background-color', 'var(--scion-surface-raised)');
    dialog.style.setProperty('--sl-panel-border-color', 'var(--scion-border)');
    body.style.color = 'var(--scion-text)';

    document.body.appendChild(dialog);
    requestAnimationFrame(() => {
      dialog.open = true;
    });
  });
}

/**
 * text with CRLF and lone CR line endings as LF: the form the editor works
 * in (its selection offsets count one character per line break), and the
 * one the hub compares reviews in.
 */
function lfText(text: string | null): string {
  return (text ?? '').replace(/\r\n?/g, '\n');
}

/**
 * Describes a review's marks for the banner: comments, suggestions and
 * highlights, leaving out the kinds it has none of ("2 comments and 3
 * suggestions", "1 highlight"), or "marks" when it has none.
 */
export function describeMarks(c: CriticCounts): string {
  const parts = (
    [
      [c.comments, 'comment'],
      [c.suggestions, 'suggestion'],
      [c.highlights, 'highlight'],
    ] as const
  )
    .filter(([n]) => n > 0)
    .map(([n, word]) => `${n} ${word}${n === 1 ? '' : 's'}`);
  if (parts.length === 0) return 'marks';
  if (parts.length === 1) return parts[0];
  return `${parts.slice(0, -1).join(', ')} and ${parts[parts.length - 1]}`;
}

/** Viewports at least this wide show comment notes in a margin. */
export const WIDE_NOTES_QUERY = '(min-width: 1100px)';

/** Viewports at or below this width collapse extra review header actions into the overflow menu. */
export const NARROW_REVIEW_QUERY = '(max-width: 640px)';

/** Where the graphical review page remembers the chosen view. */
export const REVIEW_VIEW_KEY = 'scion:artifact-review-view';

/** How long a refusal hint stays up without a new edit. */
export const REVIEW_HINT_MS = 8000;

/**
 * Markdown over either of these (UTF-8 bytes, top-level blocks) opens
 * Review in the Source view, with a notice: the graphical view takes a
 * while to open for such documents. The reviewer can still switch to it,
 * after a confirmation.
 */
export const LARGE_REVIEW_BYTES = 200_000;
export const LARGE_REVIEW_BLOCKS = 4_000;

/**
 * Markdown over either of these is too large for the graphical view: it
 * is not offered, since opening it could use more memory than the page
 * has.
 */
export const MAX_GRAPHICAL_BYTES = 500_000;
export const MAX_GRAPHICAL_BLOCKS = 10_000;

/** How a document's size bears on the graphical review page. */
export type ReviewSize = 'normal' | 'large' | 'too-large';

/** The views of the graphical review page. */
export type ReviewView = 'graphical' | 'source';

/** Hints of the graphical review page (editor refusals and notices). */
export type ReviewHint =
  | 'format'
  | 'code'
  | 'image'
  | 'list-table'
  | 'break'
  | 'paste-multi'
  | 'earlier'
  | 'moved'
  | 'unmarked-source'
  | 'composing'
  | 'code-run'
  | 'generic'
  | 'load-failed'
  | 'large'
  | 'too-large';

/** Text of each hint: a bold first sentence and a second one. */
export const REVIEW_HINT_TEXT: Record<ReviewHint, { title: string; body: string }> = {
  format: {
    title: "Formatting can't be suggested here.",
    body: 'Use the Source view to change bold, italic, headings or lists.',
  },
  code: { title: "Code blocks can't take suggestions.", body: 'Edit code in the Source view.' },
  image: {
    title: 'Images can be added by publishing a new version.',
    body: 'A review can only use images already in this version.',
  },
  'list-table': {
    title: "List and table structure can't be changed in a suggestion.",
    body: 'You can edit the text in them; use the Source view to add, remove or move items, rows or columns.',
  },
  break: {
    title: "Paragraph breaks can't be suggested here yet.",
    body: 'Use the Source view to split or join paragraphs.',
  },
  'paste-multi': {
    title: "Pasting several paragraphs isn't supported here yet.",
    body: 'Paste one paragraph at a time, or use the Source view.',
  },
  earlier: {
    title: 'This suggestion is from an earlier review.',
    body: 'You can comment on it.',
  },
  moved: {
    title: 'This edit would move an earlier comment.',
    body: 'Edit around it, or use the Source view.',
  },
  'unmarked-source': {
    title:
      'Existing marks are read-only in the graphical view while text outside marks has changed.',
    body: 'You can change them in Source.',
  },
  composing: {
    title: "Finish the text you're typing first.",
    body: 'Then save or switch views again.',
  },
  'code-run': {
    title: 'That edit would change code that continues on the lines next to it.',
    body: 'Use the Source view to change backticks here.',
  },
  generic: {
    title: "That change can't be recorded as a suggestion.",
    body: 'Use the Source view.',
  },
  'load-failed': {
    title: 'The graphical view could not be loaded.',
    body: 'It opened in the Source view.',
  },
  large: {
    title: 'This document is large, so it opened in the Source view.',
    body: '',
  },
  'too-large': {
    title: 'This document is too large for the graphical view.',
    body: '',
  },
};

/** The confirmation before the graphical view opens a large document. */
export const LARGE_REVIEW_CONFIRM =
  'Opening the graphical view may take a few seconds for a document this size. Continue?';

/** The view toggle's tooltip when the graphical view is not offered. */
export const TOO_LARGE_TOOLTIP = 'Too large for the graphical view.';

/** The view toggle's tooltip while the document's size is being checked. */
export const SIZING_TOOLTIP = 'Checking the document size...';

/**
 * The size class of text for the graphical review page. Bytes are exact;
 * blocks are counted by the app's Markdown lexer, which is close to the
 * editor's own count but not always equal (approximate by design), and only
 * for text within MAX_GRAPHICAL_BYTES. A count that fails counts as large:
 * the Source view opens, and the reviewer can still switch.
 */
export async function reviewSize(
  text: string,
  countBlocks: (md: string) => Promise<number> = countTopLevelBlocks
): Promise<ReviewSize> {
  const bytes = new TextEncoder().encode(text).length;
  if (bytes > MAX_GRAPHICAL_BYTES) return 'too-large';
  let blocks: number;
  try {
    blocks = await countBlocks(text);
  } catch {
    return 'large';
  }
  if (blocks > MAX_GRAPHICAL_BLOCKS) return 'too-large';
  return bytes > LARGE_REVIEW_BYTES || blocks > LARGE_REVIEW_BLOCKS ? 'large' : 'normal';
}

/** The view a reviewer last chose; graphical unless they chose source. */
export function storedReviewView(): ReviewView {
  try {
    return window.localStorage.getItem(REVIEW_VIEW_KEY) === 'source' ? 'source' : 'graphical';
  } catch {
    return 'graphical';
  }
}

function storeReviewView(v: ReviewView): void {
  try {
    window.localStorage.setItem(REVIEW_VIEW_KEY, v);
  } catch {
    // Storage unavailable: the choice lasts for this page only.
  }
}

/** How long the Review preview waits after typing before it re-renders. */
export const REVIEW_PREVIEW_DELAY_MS = 250;

/** Longest delay setTimeout honours. */
const MAX_TIMER_MS = 2 ** 31 - 1;

/**
 * The most extra version pages loadVersions reads in one go while the
 * pages hold only discarded versions.
 */
const MAX_EXTRA_VERSION_PAGES = 5;

@customElement('scion-page-artifact-detail')
export class ScionPageArtifactDetail extends LitElement {
  readonly _dialogKeyboard = new DialogKeyboardController(this);

  @property({ type: Object })
  pageData: PageData | null = null;

  @state() private projectId = '';
  @state() private projectNamed: Named | null = null;
  private resolvedProjectId = '';
  @state() private artifactId = '';
  /** Version in the URL; 0 shows the current version. */
  @state() private seq = 0;
  /** Where the page was opened from (ptone/scion#6847); see artifactOriginOf. */
  private origin: ArtifactOrigin = 'project';
  /** A Refresh is reloading the page in place (ptone/scion#6851). */
  @state() private refreshing = false;
  /** Viewer-controlled Live hot-reload toggle (ptone/scion#12794; default Off). */
  @state() private liveEnabled = false;
  /** Coalesced max(seq) waiting to reload once deferral guards clear. */
  @state() private pendingLiveReloadSeq = 0;
  /** Mirrored interactive-app state from <scion-artifact-standalone-view> when open. */
  @state() private standaloneAppState: ArtifactAppStateSnapshot | null = null;
  private liveSub: ArtifactChangesSubscription | null = null;
  private liveSubArtifactId = '';
  private liveRevoked = false;
  private liveReconnectTimer: ReturnType<typeof setTimeout> | null = null;
  private liveReconnectAttempt = 0;
  private liveSettleTimer: ReturnType<typeof setTimeout> | null = null;
  private pendingAppVersionTransition: {
    prevSeq: number;
    nextSeq: number;
    resetReason: string;
  } | null = null;
  /**
   * The newest version seq the page has seen (ptone/scion#6851): the one
   * page property every source feeds through noteSeq (an artifact load, a
   * version list; the review heartbeat of ptone/scion#6849 later), so the
   * page shows one answer to "is there a newer version".
   */
  @state() private newestSeqSeen = 0;
  @state() private loading = true;
  @state() private notFound = false;
  @state() private error: string | null = null;
  @state() private data: ArtifactResponse | null = null;
  @state() private entry: ArtifactFile | null = null;
  @state() private text: string | null = null;
  /** Owner and publisher display names by "kind:id"; missing while unknown. */
  @state() private names = new Map<string, string>();
  @state() private copied = false;
  @state() private tab: Tab = 'preview';
  @state() private versions: ArtifactVersion[] = [];
  /** Discarded versions listed beside versions (ptone/scion#4577). */
  @state() private discarded: DiscardedVersion[] = [];
  /** Discarded-version groups shown expanded, by their newest seq. */
  @state() private expandedGaps = new Set<number>();
  @state() private versionsNext = 0;
  /** A loadVersions call is reading pages; Load more waits for it. */
  @state() private versionsLoading = false;
  /** The load generation of the loadVersions call in flight. */
  private versionsLoadingGen = -1;
  @state() private versionsError: string | null = null;
  @state() private view: ViewResponse | null = null;
  @state() private viewError: string | null = null;
  @state() private viewExpired = false;
  @state() private htmlReviewOpen = false;
  @state() private htmlReviewReady = false;
  @state() private htmlReviewArmed = false;
  @state() private htmlHelperReady = false;
  @state() private htmlHasVisibleLayout = false;
  @state() private htmlReviewExpanded = false;
  @state() private appExpanded = false;
  @state() private htmlFullscreen = false;
  @state() private htmlShowFeedback = true;
  @state() private htmlMobileRailOpen = false;
  @state() private htmlCurrentFile = '';
  @state() private htmlReviewTheme: HTMLReviewThemeChoice = 'system';
  @state() private htmlHighlightRects: HTMLHighlightRect[] = [];
  @state() private htmlHighlightStyle: HTMLHighlightStyle = 'durable';
  @state() private htmlTextSelection: HTMLTextSelectionEvent | null = null;
  @state() private htmlFloatingPos: { left: number; top: number } | null = null;
  @state() private htmlVisibleLayout: HTMLVisibleLayoutEvent | null = null;
  @state() private htmlOverlayModel: HTMLOverlayModel = { marks: [], bubbles: [] };
  @state() private htmlPanelState: HTMLReviewPanelStateSnapshot = {
    canComment: false,
    busy: false,
    openThreads: [],
    validTargets: [],
    pendingItems: [],
    activeThreadId: null,
  };
  @state() private htmlSelectedThreadId: string | null = null;
  @state() private htmlSelectedPendingId: string | null = null;
  @state() private htmlHoveredThreadId: string | null = null;
  @state() private htmlHoveredPendingId: string | null = null;
  @state() private htmlPreviewBubbleId: string | null = null;
  @state() private htmlReviewLaunchError: string | null = null;
  @state() private appLaunchError: string | null = null;
  @state() private htmlTargetFile: ArtifactFile | null = null;
  private htmlReviewIntentExpanded = false;
  private htmlReviewIntentFile: string | null = null;
  private htmlReviewIntentThread: string | null = null;
  private htmlReviewIntentConsumed = false;
  private appIntentExpanded = false;
  private appIntentFile: string | null = null;
  private appIntentConsumed = false;
  private htmlBridge: HTMLReviewBridgeLike | null = null;
  @state() private appState: ArtifactAppStateSnapshot | null = null;
  private appController: ArtifactAppController | null = null;
  private appMountGen = 0;
  @state() private liveReadiness: AppLiveReadinessState | null = null;
  private liveReadinessController: AppLiveReadinessController | null = null;
  private liveReadinessGen = 0;
  private htmlClampFn:
    | ((
        anchorRect: HTMLHighlightRect,
        frameWidth: number,
        frameHeight: number
      ) => { left: number; top: number } | null)
    | null = null;
  private htmlComputeOverlayFn: ((input: ComputeHTMLOverlayInput) => HTMLOverlayModel) | null =
    null;
  private htmlClampPopoverFn:
    | ((
        bubbleLeft: number,
        bubbleTop: number,
        frameWidth: number,
        frameHeight: number,
        popoverWidth?: number,
        popoverHeight?: number
      ) => { left: number; top: number })
    | null = null;
  private htmlFrameEl: HTMLIFrameElement | null = null;
  private htmlReviewGen = 0;
  private htmlDrawerReturnFocusEl: HTMLElement | null = null;
  private htmlDrawerScrollSnapshot: {
    scrollEl: Element | null;
    scrollTop: number;
    windowY: number;
  } | null = null;
  private htmlSheetViewportCleanup: (() => void) | null = null;
  private viewTimer: ReturnType<typeof setTimeout> | null = null;
  /**
   * Generations of the page load and of the view mint. An answer that
   * arrives after a newer load or mint started is dropped, so a slow
   * earlier request cannot overwrite a newer result.
   */
  private loadGen = 0;
  private viewGen = 0;
  @state() private editing = false;
  @state() private editText = '';
  @state() private editNote = '';
  @state() private editBusy = false;
  @state() private editError: string | null = null;
  /**
   * The open reviews an edit publish was refused over (409 review_open,
   * ptone/scion#6849); while set, the Wait / Publish anyway dialog is open.
   */
  @state() private reviewOpen: { reviews: ReviewOpenEntry[]; truncated: boolean } | null = null;
  /** The heartbeat of the open review, while Review mode is open. */
  private heartbeat: ReviewHeartbeat | null = null;
  /** Durable review draft autosave controller while Review mode is open. */
  private draftController: ReviewDraftController | null = null;
  @state() private draftSnapshot: DraftSnapshot | null = null;
  /** The caller's private saved review draft discovered on page load (Phase 3). */
  @state() private savedDraft: ReviewDraft | null = null;
  /** Read-only earlier review text kept after moving a stale review to the current version. */
  @state() private carriedReview: { base: number; body: string; entry: string } | null = null;
  @state() private draftCancelOpen = false;
  @state() private draftCancelBusy = false;
  @state() private draftConflictBusy = false;
  @state() private draftDiscardTarget: { base: number; rev: number } | null = null;
  @state() private draftDiscardBusy = false;
  @state() private draftDiscardConflict = false;
  @state() private draftDiscardError: string | null = null;
  @state() private draftAbandonOpen = false;
  @state() private draftAbandonBusy = false;
  @state() private draftAbandonConflict = false;
  @state() private draftAbandonError: string | null = null;
  @state() private staleDraft: { draft: ReviewDraft; currentSeq: number } | null = null;
  @state() private staleDraftBusy = false;
  @state() private staleDraftError: string | null = null;
  @state() private staleReviewError = false;
  @state() private reviewLoadingDraft = false;
  private draftLoadGen = 0;
  private removeLeaveGuard: (() => void) | null = null;
  @state() private publishOpen = false;
  @state() private shareOpen = false;
  /** The Move dialog is open (ptone/scion#4583). */
  @state() private moveOpen = false;
  /** The Transfer ownership dialog is open (experiment hub.artifacts_transfer). */
  @state() private transferOpen = false;
  /** The Retention and access dialog is open. */
  @state() private retentionOpen = false;
  /** The Manage access dialog is open (experiment web.artifact_manage_access). */
  @state() private accessOpen = false;
  /** The Delete artifact confirmation is open. */
  @state() private deleteOpen = false;
  /** The Request review dialog is open. */
  @state() private requestReviewOpen = false;
  /** Review requests for the publisher panel (experiment hub.artifacts_review_requests). */
  @state() private reviewRequests: ReviewRequestInfo[] = [];
  /** Readable agents & users for @mention autocomplete in review comments. */
  @state() private mentionAgents: Agent[] = [];
  @state() private mentionMembers: MentionMember[] = [];
  private mentionRosterLoaded = false;
  private mentionSearchTimer: ReturnType<typeof setTimeout> | null = null;
  @state() private reviewRequestsError: string | null = null;
  @state() private withdrawingRequestIds = new Set<string>();
  private reviewRequestsGen = 0;
  /** The Dismiss review request dialog state. */
  @state() private dismissRequestOpen = false;
  @state() private dismissRequestNote = '';
  @state() private dismissRequestBusy = false;
  @state() private dismissRequestError: string | null = null;
  /** The file currently open in the shared file viewer from the Files tab. */
  @state() private previewFile: PreviewTarget | null = null;
  private htmlLinkBridge = new HtmlLinkBridge({
    getIframe: () =>
      this.standaloneView
        ? null
        : (this.htmlFrameEl ??
          (this.shadowRoot?.querySelector('.untrusted iframe') as HTMLIFrameElement | null)),
    isPreviewOpen: () => this.previewFile !== null,
    onOpenAttachment: (id) => {
      void this.openPreviewTarget({ kind: 'attachment', id });
    },
  });
  private previewOpenGen = 0;
  /** Whether the app is running as an installed standalone PWA (ptone/scion#11723). */
  @state() private standaloneMode = false;
  /** Full-screen in-app artifact view active in standalone mode. */
  @state() private standaloneView: StandaloneArtifactViewTarget | null = null;
  private standaloneOpenGen = 0;
  private standaloneFullscreenConsumed = false;
  private standaloneQuery: MediaQueryList | null = null;
  private onStandaloneChange = (): void => {
    this.standaloneMode = isStandaloneMode();
  };
  /**
   * The hub's cross-project sharing setting, from the grants response (read
   * only for a caller who manages the artifact). The hub refuses every move
   * while it is off, so Move… is offered only while it is on.
   */
  @state() private crossProjectSharing = false;
  /** The version a failed Edit publish left pending; the next attempt resumes it. */
  private editPending: PendingPublish | null = null;
  @state() private reviewing = false;
  @state() private reviewText = '';
  @state() private reviewNote = '';
  @state() private reviewBusy = false;
  @state() private reviewError: string | null = null;
  /** How a review's marks are shown in its preview. */
  @state() private criticView: Exclude<CriticView, 'off'> = 'marks';
  private reviewPending: PendingPublish | null = null;
  private previewTimer: ReturnType<typeof setTimeout> | null = null;
  /** Why the last toolbar action did not apply; cleared by the next edit. */
  @state() private reviewHint: string | null = null;
  /** The viewport is wide enough for comment notes in a margin. */
  @state() private wideViewport = false;
  private wideQuery: MediaQueryList | null = null;
  private onWideChange = (e: MediaQueryListEvent): void => {
    this.wideViewport = e.matches;
  };
  /** The viewport is narrow enough to move extra review actions into the overflow menu. */
  @state() private narrowReviewViewport = false;
  private narrowReviewQuery: MediaQueryList | null = null;
  private onNarrowReviewChange = (e: MediaQueryListEvent): void => {
    this.narrowReviewViewport = e.matches;
  };
  /**
   * The reviewer's text of a review the hub discarded as stale, shown
   * read-only so marks can be copied into a review of the current version.
   */
  @state() private discardedReview: string | null = null;
  /** Why Review mode was left (shown on the page after it closes). */
  @state() private reviewNotice: string | null = null;
  @state() private reviewNoticeVariant: 'primary' | 'warning' = 'warning';

  @query('.html-review-workspace') private htmlWorkspace?: HTMLElement;
  @query('.untrusted') private untrustedFrame?: HTMLElement;
  @query('scion-code-editor.review-editor') private reviewEditor?: ScionCodeEditor;
  @query('scion-review-editor') private graphicalEditor?: ReviewEditorElement;
  @query('.g-sticky') private stickyBlock?: HTMLElement;
  /**
   * Height of the sticky review toolbar and hint strip, measured as they
   * wrap and grow, so the editor scrolls the caret clear of them.
   */
  @state() private stickyInset = 0;
  private stickyObserver: ResizeObserver | null = null;
  private stickyObserved: HTMLElement | null = null;
  /** The active view of the review page (Graphical or Source). */
  @state() private reviewView: ReviewView = 'graphical';
  /** The editor chunk: not requested, loading, loaded, or failed. */
  @state() private editorLoad: 'idle' | 'loading' | 'ready' | 'failed' = 'idle';
  /** The size class of the text under review; null while it is worked out. */
  @state() private reviewSize: ReviewSize | null = null;
  /** The reviewer confirmed opening this large document in the graphical view. */
  private largeConfirmed = false;
  /** Counts reviews started, so a size worked out for an earlier one is dropped. */
  private reviewRuns = 0;
  /** A choice of the graphical view is being sized or confirmed (one at a time). */
  @state() private choosingGraphical = false;
  /** Counts choices of the graphical view, so a stale one cannot release a newer one. */
  private choiceToken = 0;
  /** The too-large size came from the block count (the bytes are within the ceiling). */
  private tooLargeByBlocks = false;
  /** The hint shown under the toolbar of the graphical review page. */
  @state() private graphicalHint: ReviewHint | null = null;
  /** The base version seq of the current review draft (used to guard baseContent). */
  @state() private reviewBaseSeq: number | null = null;
  /** 0-based index of the active out-of-mark edit in the warning bar (ptone/scion#7506). */
  @state() private activeOutOfMarkIndex = 0;
  private hintTimer: ReturnType<typeof setTimeout> | null = null;
  private preloaded = false;

  static override styles = [
    keyboardSafeDialogStyles,
    touchMenuItemStyles,
    untrustedViewFrameStyles,
    ownerDeletedStyles,
    css`
      :host {
        display: block;
        padding: 1.5rem;
        max-width: 1200px;
        margin: 0 auto;
      }
      .meta {
        display: flex;
        flex-wrap: wrap;
        align-items: center;
        gap: 0.5rem 1.25rem;
        font-size: 0.8125rem;
        color: var(--sl-color-neutral-600);
      }
      .owner-meta {
        display: inline-flex;
        align-items: center;
        gap: 0.25rem;
      }
      .owner-agent-link {
        display: inline-flex;
        align-items: center;
        gap: 0.25rem;
        color: var(--scion-primary);
        text-decoration: none;
      }
      .owner-agent-link:hover,
      .owner-agent-link:focus-visible {
        text-decoration: underline;
      }
      .owner-agent-name {
        display: inline-flex;
        align-items: center;
        gap: 0.25rem;
      }
      .owner-agent-icon {
        font-size: 0.875rem;
        flex-shrink: 0;
      }
      .attachment-provenance {
        display: inline-flex;
        align-items: center;
        gap: 0.25rem;
      }
      .attachment-provenance .provenance-link {
        color: var(--scion-primary);
        text-decoration: underline;
      }
      .meta code,
      .ref code {
        font-family: var(--scion-font-mono, monospace);
        font-size: 0.75rem;
      }
      .ref {
        display: inline-flex;
        align-items: center;
        gap: 0.25rem;
      }
      .version-info .v-state.current {
        color: var(--sl-color-success-700);
      }
      .version-menu sl-menu {
        --auto-size-available-width: calc(100vw - 1.5rem);
        max-width: calc(100vw - 1.5rem);
        box-sizing: border-box;
      }
      .version-menu sl-menu-item::part(base) {
        white-space: normal;
      }
      .version-menu sl-menu-item::part(label) {
        min-width: 0;
        white-space: normal;
        overflow-wrap: anywhere;
      }
      .menu-note {
        display: block;
        font-size: 0.75rem;
        color: var(--sl-color-neutral-500);
        max-width: min(22rem, 100%);
        white-space: nowrap;
        overflow: hidden;
        text-overflow: ellipsis;
      }
      .entry-bar {
        display: flex;
        align-items: center;
        justify-content: space-between;
        flex-wrap: wrap;
        gap: 0.5rem 0.75rem;
        margin-bottom: 0.5rem;
        font-size: 0.8125rem;
        color: var(--sl-color-neutral-600);
        max-width: 100%;
      }
      .entry-bar > span:first-child {
        min-width: 0;
        max-width: 100%;
        overflow-wrap: anywhere;
      }
      .entry-bar .buttons {
        display: flex;
        align-items: center;
        flex-wrap: wrap;
        gap: 0.45rem;
        min-width: 0;
        max-width: 100%;
      }
      .html-review-layout {
        display: grid;
        grid-template-columns: minmax(0, 1fr) minmax(18rem, 24rem);
        gap: 1rem;
        align-items: start;
      }
      @media (max-width: 960px) {
        .html-review-layout {
          grid-template-columns: minmax(0, 1fr);
        }
      }
      /* Expanded in-place HTML review & interactive app layout (ptone/scion#12091, ptone/scion#12746, ptone/scion#12913) */
      :host([html-review-expanded]),
      :host([app-expanded]) {
        display: flex;
        flex-direction: column;
        flex: 1;
        height: 100%;
        width: 100%;
        max-width: none;
        padding: 0;
        margin: 0;
        box-sizing: border-box;
        min-height: 0;
        overflow: hidden;
      }
      :host([html-review-expanded]) scion-detail-header,
      :host([html-review-expanded]) scion-breadcrumb,
      :host([html-review-expanded]) .notice,
      :host([html-review-expanded]) .review-banner,
      :host([html-review-expanded]) .review-notice,
      :host([html-review-expanded]) .reviewer-request-banner,
      :host([html-review-expanded]) .review-requests-panel,
      :host([html-review-expanded]) sl-tab-group::part(nav),
      :host([app-expanded]) scion-detail-header,
      :host([app-expanded]) scion-breadcrumb,
      :host([app-expanded]) .notice:not(.expired),
      :host([app-expanded]) .review-banner,
      :host([app-expanded]) .review-notice,
      :host([app-expanded]) .reviewer-request-banner,
      :host([app-expanded]) .review-requests-panel,
      :host([app-expanded]) sl-tab-group::part(nav) {
        display: none;
      }
      :host([html-review-expanded]) sl-tab-group,
      :host([html-review-expanded]) sl-tab-group::part(base),
      :host([html-review-expanded]) sl-tab-group::part(body),
      :host([html-review-expanded]) sl-tab-panel[active],
      :host([html-review-expanded]) sl-tab-panel[active]::part(base),
      :host([app-expanded]) sl-tab-group,
      :host([app-expanded]) sl-tab-group::part(base),
      :host([app-expanded]) sl-tab-group::part(body),
      :host([app-expanded]) sl-tab-panel[active],
      :host([app-expanded]) sl-tab-panel[active]::part(base) {
        flex: 1;
        display: flex;
        flex-direction: column;
        min-height: 0;
        height: 100%;
        padding: 0;
        margin: 0;
      }
      .html-review-workspace.expanded,
      .html-review-workspace:fullscreen {
        display: flex;
        flex-direction: column;
        flex: 1;
        min-height: 0;
        height: 100%;
        width: 100%;
        background: var(--scion-bg);
      }
      .html-review-workspace:fullscreen {
        overflow: hidden;
      }
      .html-review-workspace:fullscreen .entry-bar {
        padding: 0.45rem 0.75rem;
        margin-bottom: 0;
        border-bottom: 1px solid var(--scion-border);
        background: var(--scion-surface);
        flex-shrink: 0;
      }
      .html-expanded-toolbar {
        display: flex;
        align-items: center;
        justify-content: space-between;
        gap: 0.5rem 0.75rem;
        padding: 0.45rem 0.75rem;
        border-bottom: 1px solid var(--scion-border);
        background: var(--scion-surface);
        flex-shrink: 0;
        flex-wrap: wrap;
        max-width: 100%;
        box-sizing: border-box;
        z-index: 20;
      }
      .html-expanded-meta {
        display: flex;
        align-items: center;
        gap: 0.5rem;
        min-width: 0;
        max-width: 100%;
        flex-wrap: wrap;
        font-size: 0.8125rem;
        color: var(--scion-text-secondary);
      }
      .html-expanded-meta > span {
        min-width: 0;
        max-width: 100%;
        overflow-wrap: anywhere;
      }
      .html-expanded-title {
        font-weight: 600;
        color: var(--scion-text);
        white-space: nowrap;
        overflow: hidden;
        text-overflow: ellipsis;
        max-width: min(24rem, 100%);
        min-width: 0;
      }
      .html-expanded-sandbox {
        display: inline-flex;
        align-items: center;
        gap: 0.25rem;
        font-size: 0.75rem;
        padding: 0.1rem 0.45rem;
        border-radius: var(--scion-radius-sm);
        background: var(--sl-color-warning-50);
        color: var(--sl-color-warning-800);
        border: 1px solid var(--sl-color-warning-300);
      }
      .html-expanded-actions {
        display: flex;
        align-items: center;
        gap: 0.45rem;
        flex-wrap: wrap;
        min-width: 0;
        max-width: 100%;
      }
      .html-toggle-btn {
        display: inline-flex;
        align-items: center;
        gap: 0.3rem;
        font: inherit;
        font-size: 0.75rem;
        font-weight: 500;
        padding: 0.28rem 0.6rem;
        border-radius: var(--scion-radius-sm);
        border: 1px solid var(--scion-border);
        background: var(--scion-surface);
        color: var(--scion-text);
        cursor: pointer;
        line-height: 1.25;
      }
      .html-toggle-btn[aria-pressed='true'] {
        border-color: var(--scion-primary);
        color: var(--scion-primary);
        background: var(--scion-primary-tint);
      }
      .html-toggle-btn:focus-visible {
        outline: 2px solid var(--scion-primary);
        outline-offset: 2px;
      }
      .app-mode-toggle:hover {
        border-color: var(--scion-border-hover);
        background: var(--scion-action-hover-primary-bg);
      }
      .live-toggle,
      .live-available-btn {
        display: inline-flex;
        align-items: center;
        gap: 0.35rem;
        font: inherit;
        font-size: 0.8125rem;
        font-weight: 500;
        padding: 0.25rem 0.6rem;
        min-height: 1.875rem;
        border-radius: var(--scion-radius-sm);
        border: 1px solid var(--scion-border);
        background: var(--scion-surface);
        color: var(--scion-text);
        cursor: pointer;
        line-height: 1.25;
      }
      .live-toggle[aria-pressed='true'] {
        border-color: var(--scion-status-success);
        background: var(--scion-success-bg);
        color: var(--scion-success-text);
      }
      .live-toggle:focus-visible,
      .live-available-btn:focus-visible {
        outline: 2px solid var(--scion-primary);
        outline-offset: 2px;
      }
      .live-dot {
        width: 0.45rem;
        height: 0.45rem;
        border-radius: 50%;
        background: var(--scion-text-muted);
        flex-shrink: 0;
      }
      .live-toggle[aria-pressed='true'] .live-dot {
        background: var(--scion-status-success);
      }
      .live-available-btn {
        border-color: var(--scion-primary);
        color: var(--scion-primary);
        background: var(--scion-primary-tint);
      }
      .live-available-btn:disabled {
        opacity: 0.6;
        cursor: not-allowed;
      }
      .app-mode-toggle.mode-comment-paused {
        border-color: var(--scion-border);
        color: var(--scion-text-muted);
        background: var(--scion-bg);
      }
      .app-mode-toggle.mode-unavailable {
        border-color: var(--scion-border);
        color: var(--scion-text-muted);
      }
      .app-mode-toggle[aria-expanded='true'] {
        border-color: var(--scion-primary);
        background: var(--scion-primary);
        color: var(--scion-primary-text);
      }
      .app-mode-toggle[aria-expanded='true']:hover {
        border-color: var(--scion-primary-hover);
        background: var(--scion-primary-hover);
      }
      .app-toolbar-controls {
        display: inline-flex;
        align-items: center;
        flex-wrap: wrap;
        gap: 0.35rem;
        min-width: 0;
        max-width: 100%;
      }
      .app-confirm-off-btn {
        display: inline-flex;
        align-items: center;
        gap: 0.25rem;
        font: inherit;
        font-size: 0.75rem;
        font-weight: 600;
        line-height: 1.25;
        padding: 0.25rem 0.5rem;
        min-height: 1.875rem;
        border-radius: var(--scion-radius-sm);
        border: 1px solid var(--scion-warning-border);
        background: var(--scion-warning-bg);
        color: var(--scion-warning-text);
        cursor: pointer;
        white-space: nowrap;
        flex-shrink: 0;
      }
      .app-confirm-off-btn:hover {
        background: var(--scion-action-hover-warning-bg);
        border-color: var(--scion-warning-border);
      }
      .app-confirm-off-btn:focus-visible {
        outline: 2px solid var(--scion-primary);
        outline-offset: 2px;
      }
      .app-reconnect-btn {
        display: inline-flex;
        align-items: center;
        gap: 0.25rem;
        font: inherit;
        font-size: 0.75rem;
        font-weight: 600;
        line-height: 1.25;
        padding: 0.25rem 0.5rem;
        min-height: 1.875rem;
        border-radius: var(--scion-radius-sm);
        border: 1px solid var(--scion-warning-border);
        background: var(--scion-warning-bg);
        color: var(--scion-warning-text);
        cursor: pointer;
        white-space: nowrap;
        flex-shrink: 0;
      }
      .app-reconnect-btn:hover {
        background: var(--scion-action-hover-warning-bg);
        border-color: var(--scion-warning-border);
      }
      .app-reconnect-btn:focus-visible {
        outline: 2px solid var(--scion-primary);
        outline-offset: 2px;
      }
      .app-reconnect-btn:disabled {
        opacity: 0.6;
        cursor: not-allowed;
      }
      .app-compact-status {
        display: inline-flex;
        align-items: center;
        gap: 0.25rem;
        min-width: 0;
        max-width: min(14rem, 100%);
        padding: 0.2rem 0.5rem;
        border-radius: var(--scion-radius-full);
        border: 1px solid var(--scion-border);
        background: var(--scion-surface);
        color: var(--scion-text-muted);
        font-size: 0.75rem;
        font-weight: 500;
        line-height: 1.25;
      }
      .app-compact-status > sl-icon {
        flex-shrink: 0;
      }
      .app-compact-status-text {
        min-width: 0;
        overflow: hidden;
        text-overflow: ellipsis;
        white-space: nowrap;
      }
      .app-compact-status.progress {
        border-color: var(--scion-primary);
        background: var(--scion-primary-tint);
        color: var(--scion-primary);
      }
      .app-compact-status.success {
        border-color: var(--scion-success-border);
        background: var(--scion-success-bg);
        color: var(--scion-success-text);
      }
      .app-compact-status.error {
        border-color: var(--scion-warning-border);
        background: var(--scion-warning-bg);
        color: var(--scion-warning-text);
      }
      .html-review-layout.expanded,
      .html-review-workspace.expanded .html-frame-stage,
      .html-review-workspace:fullscreen .html-frame-stage {
        display: flex;
        flex: 1;
        min-height: 0;
        height: 100%;
        gap: 0;
        align-items: stretch;
        position: relative;
        overflow: hidden;
      }
      .html-review-layout.expanded .untrusted,
      .html-review-workspace.expanded .untrusted,
      .html-review-workspace:fullscreen .untrusted {
        flex: 1;
        min-width: 0;
        min-height: 0;
        height: 100%;
        border-radius: 0;
        border-left: none;
        border-top: none;
        border-bottom: none;
      }
      .html-review-layout.expanded .untrusted-frame-wrap,
      .html-review-workspace.expanded .untrusted-frame-wrap,
      .html-review-workspace:fullscreen .untrusted-frame-wrap {
        flex: 1;
        min-height: 0;
        height: 100%;
      }
      .html-review-layout.expanded .untrusted iframe,
      .html-review-workspace.expanded .untrusted iframe,
      .html-review-workspace:fullscreen .untrusted iframe {
        height: 100%;
      }
      .html-review-workspace.expanded scion-app-panel,
      .html-review-workspace:fullscreen scion-app-panel {
        flex-shrink: 0;
        max-height: 45vh;
        overflow: auto;
        padding: 0 0.75rem 0.75rem;
      }
      .html-review-rail {
        min-width: 0;
      }
      .html-review-layout.expanded .html-review-rail {
        width: 22rem;
        min-width: 20rem;
        max-width: 24rem;
        flex-shrink: 0;
        height: 100%;
        min-height: 0;
        display: flex;
        flex-direction: column;
        overflow: hidden;
        background: var(--scion-surface);
      }
      .html-rail-sheet-toggle {
        display: none;
      }
      .html-rail-sheet-header {
        display: none;
      }
      .html-rail-sheet-backdrop {
        display: none;
      }
      @media (max-width: 960px) {
        .html-rail-sheet-toggle {
          display: inline-flex;
        }
        .html-review-layout .html-review-rail,
        .html-review-layout.expanded .html-review-rail {
          display: none;
        }
        .html-review-layout .html-review-rail.sheet-open,
        .html-review-layout.expanded .html-review-rail.sheet-open {
          display: flex;
          flex-direction: column;
          position: fixed;
          top: var(--scion-html-sheet-top, 0px);
          right: 0;
          height: var(--scion-html-sheet-height, 100dvh);
          max-height: 100dvh;
          width: min(22rem, 92vw);
          min-width: 0;
          max-width: 92vw;
          z-index: 40;
          background: var(--scion-surface);
          box-shadow: var(--scion-shadow-md);
          border-left: 1px solid var(--scion-border);
          overflow: hidden;
        }
        .html-review-layout .html-review-rail.sheet-open scion-html-review-panel,
        .html-review-layout.expanded .html-review-rail.sheet-open scion-html-review-panel {
          flex: 1;
          min-height: 0;
          overflow: hidden;
        }
        .html-review-layout .html-rail-sheet-header,
        .html-review-layout.expanded .html-rail-sheet-header {
          display: flex;
          flex-shrink: 0;
          align-items: center;
          justify-content: space-between;
          padding: 0.45rem 0.75rem;
          border-bottom: 1px solid var(--scion-border);
          background: var(--scion-surface);
          font-size: 0.8125rem;
          font-weight: 600;
        }
        .html-review-layout .html-rail-sheet-backdrop,
        .html-review-layout.expanded .html-rail-sheet-backdrop {
          display: block;
          position: fixed;
          inset: 0;
          z-index: 35;
          background: color-mix(in srgb, var(--scion-text) 35%, transparent);
        }
      }
      .html-highlight-layer {
        position: absolute;
        inset: 0;
        pointer-events: none;
        overflow: hidden;
        z-index: 4;
      }
      .html-highlight-box {
        position: absolute;
        border: 2px solid var(--scion-primary);
        border-radius: var(--scion-radius-sm);
        pointer-events: none;
        box-sizing: border-box;
      }
      .html-highlight-box.local {
        border-style: dashed;
      }
      .html-highlight-box.untagged {
        border-style: dashed;
        border-color: var(--scion-border-hover);
      }
      .html-mark-box {
        position: absolute;
        pointer-events: none;
        box-sizing: border-box;
        border-radius: var(--scion-radius-sm);
        transition:
          background-color 120ms ease,
          border-color 120ms ease,
          box-shadow 120ms ease;
      }
      .html-mark-box.text {
        background: color-mix(in srgb, var(--scion-primary) 18%, transparent);
        border-bottom: 2px solid color-mix(in srgb, var(--scion-primary) 65%, transparent);
      }
      .html-mark-box.text.private {
        background: color-mix(in srgb, var(--sl-color-warning-500) 20%, transparent);
        border-bottom: 2px dashed var(--sl-color-warning-600);
      }
      .html-mark-box.untagged {
        border: 2px dashed var(--scion-primary);
        background: color-mix(in srgb, var(--scion-primary) 7%, transparent);
      }
      .html-mark-box.untagged.private {
        border-color: var(--sl-color-warning-600);
        background: color-mix(in srgb, var(--sl-color-warning-500) 10%, transparent);
      }
      .html-mark-box.tagged {
        border: 1px solid color-mix(in srgb, var(--scion-primary) 35%, transparent);
      }
      .html-mark-box.tagged.private {
        border: 1px dashed var(--sl-color-warning-600);
      }
      .html-mark-box.emphasized-hover {
        border: 2px solid var(--scion-primary);
        background: color-mix(in srgb, var(--scion-primary) 22%, transparent);
      }
      .html-mark-box.emphasized-selected {
        border: 2px solid var(--scion-primary);
        background: color-mix(in srgb, var(--scion-primary) 28%, transparent);
        box-shadow: 0 0 0 2px color-mix(in srgb, var(--scion-primary) 25%, transparent);
      }
      .html-comment-bubble {
        position: absolute;
        pointer-events: auto;
        z-index: 6;
        display: inline-flex;
        align-items: center;
        gap: 0.2rem;
        font: inherit;
        font-size: 0.6875rem;
        font-weight: 600;
        line-height: 1;
        padding: 0.22rem 0.45rem;
        border-radius: 9999px;
        border: 1px solid var(--scion-primary);
        background: var(--scion-surface);
        color: var(--scion-primary);
        box-shadow: var(--scion-shadow-md);
        cursor: pointer;
        white-space: nowrap;
      }
      .html-comment-bubble.private-only {
        border-style: dashed;
        border-color: var(--sl-color-warning-600);
        background: var(--sl-color-warning-50);
        color: var(--sl-color-warning-800);
      }
      .html-comment-bubble.emphasized-hover,
      .html-comment-bubble.emphasized-selected,
      .html-comment-bubble:hover {
        background: var(--scion-primary);
        color: var(--scion-surface);
      }
      .html-comment-bubble.private-only.emphasized-hover,
      .html-comment-bubble.private-only.emphasized-selected,
      .html-comment-bubble.private-only:hover {
        background: var(--sl-color-warning-600);
        color: var(--scion-surface);
      }
      .html-comment-bubble:focus-visible {
        outline: 2px solid var(--scion-primary);
        outline-offset: 2px;
      }
      .html-bubble-private-pill {
        display: inline-flex;
        align-items: center;
        gap: 0.15rem;
        padding-left: 0.2rem;
        border-left: 1px solid currentColor;
        font-size: 0.625rem;
      }
      .html-bubble-popover {
        position: absolute;
        pointer-events: auto;
        z-index: 8;
        width: 16rem;
        max-width: calc(100% - 1rem);
        max-height: 13rem;
        overflow-y: auto;
        border: 1px solid var(--scion-border);
        border-radius: var(--scion-radius);
        background: var(--scion-surface);
        color: var(--scion-text);
        box-shadow: var(--scion-shadow-md);
        padding: 0.5rem 0.6rem;
        display: flex;
        flex-direction: column;
        gap: 0.4rem;
        font-size: 0.75rem;
      }
      .html-bubble-popover[data-popover-mode='preview'] {
        pointer-events: none;
      }
      .html-bubble-popover-title {
        font-weight: 600;
        color: var(--scion-text);
        border-bottom: 1px solid var(--scion-border);
        padding-bottom: 0.25rem;
        display: flex;
        justify-content: space-between;
        align-items: center;
        gap: 0.4rem;
      }
      .html-bubble-preview-item {
        display: flex;
        flex-direction: column;
        gap: 0.12rem;
      }
      .html-bubble-preview-author {
        font-weight: 600;
        font-size: 0.6875rem;
        color: var(--scion-text-secondary);
      }
      .html-bubble-preview-author.private {
        color: var(--sl-color-warning-800);
      }
      .html-bubble-preview-snippet {
        color: var(--scion-text);
        overflow-wrap: anywhere;
      }
      .html-floating-add-btn {
        position: absolute;
        pointer-events: auto;
        z-index: 5;
        font: inherit;
        font-size: 0.75rem;
        font-weight: 600;
        padding: 0.3rem 0.65rem;
        border-radius: var(--scion-radius-sm);
        border: 1px solid var(--scion-primary);
        background: var(--scion-surface);
        color: var(--scion-primary);
        box-shadow: var(--scion-shadow-md);
        cursor: pointer;
      }
      .html-floating-add-btn:hover {
        background-color: var(--scion-surface);
        background-image: linear-gradient(var(--scion-primary-tint), var(--scion-primary-tint));
      }
      .html-floating-add-btn:focus-visible {
        outline: 2px solid var(--scion-primary);
        outline-offset: 2px;
      }
      .image-frame {
        border: 1px solid var(--scion-border, #e2e8f0);
        border-radius: var(--scion-radius, 0.5rem);
        padding: 1rem;
        background: var(--scion-surface, #ffffff);
        text-align: center;
      }
      .image-frame img {
        max-width: 100%;
        height: auto;
      }
      .notice {
        margin-bottom: 0.75rem;
      }
      table {
        width: 100%;
        border-collapse: collapse;
        font-size: 0.875rem;
      }
      th {
        text-align: left;
        font-weight: 600;
        font-size: 0.75rem;
        text-transform: uppercase;
        letter-spacing: 0.03em;
        color: var(--sl-color-neutral-600);
        padding: 0.5rem 0.75rem;
        border-bottom: 1px solid var(--scion-border, #e2e8f0);
      }
      td {
        padding: 0.5rem 0.75rem;
        border-bottom: 1px solid var(--scion-border, #e2e8f0);
        vertical-align: middle;
      }
      td.muted,
      .muted {
        color: var(--sl-color-neutral-600);
      }
      td.actions-cell {
        text-align: right;
        white-space: nowrap;
      }
      .file-path {
        display: inline-flex;
        align-items: center;
        gap: 0.4rem;
        word-break: break-all;
      }
      .summary {
        font-size: 0.8125rem;
        color: var(--sl-color-neutral-600);
        margin: 0.5rem 0;
      }
      .files-header {
        display: flex;
        flex-wrap: wrap;
        align-items: center;
        justify-content: space-between;
        gap: 0.5rem;
      }
      .archive {
        display: flex;
        align-items: center;
        gap: 0.5rem;
        font-size: 0.8125rem;
        color: var(--sl-color-neutral-600);
      }
      .single-version {
        text-align: center;
        padding: 1.5rem;
        color: var(--sl-color-neutral-600);
      }
      .single-version .buttons {
        display: flex;
        gap: 0.5rem;
        justify-content: center;
        margin-top: 0.5rem;
      }
      .more {
        text-align: center;
        margin-top: 0.75rem;
      }
      .edit-bar {
        font-size: 0.8125rem;
        color: var(--sl-color-neutral-600);
        margin-bottom: 0.5rem;
      }
      .edit-footer {
        display: flex;
        flex-wrap: wrap;
        gap: 0.5rem;
        align-items: flex-end;
        margin-top: 0.75rem;
      }
      .edit-footer sl-input {
        flex: 1;
        min-width: 12rem;
      }
      sl-tab-group {
        margin-bottom: 0.5rem;
      }
      .review-banner::part(base) {
        align-items: center;
      }
      .reviewer-request-banner {
        margin-bottom: 0.75rem;
      }
      .reviewer-request-row {
        display: flex;
        flex-wrap: wrap;
        align-items: center;
        justify-content: space-between;
        gap: 0.75rem;
      }
      .reviewer-request-text {
        flex: 1;
        min-width: 12rem;
      }
      .reviewer-request-note {
        margin-top: 0.25rem;
        font-size: 0.8125rem;
        color: var(--scion-text-secondary);
      }
      .reviewer-request-reason {
        margin-top: 0.25rem;
        font-size: 0.8125rem;
        color: var(--scion-text-secondary);
      }
      .reviewer-request-actions {
        display: flex;
        flex-wrap: wrap;
        gap: 0.5rem;
      }
      .dismiss-note-meta {
        display: flex;
        justify-content: space-between;
        align-items: center;
        margin-top: 0.35rem;
        font-size: 0.75rem;
        color: var(--scion-text-muted);
      }
      .dismiss-note-over {
        color: var(--scion-status-danger);
        font-weight: 500;
      }
      .review-requests-panel {
        margin-bottom: 0.75rem;
        border: 1px solid var(--scion-border);
        border-radius: var(--scion-radius);
        background: var(--scion-surface);
        overflow: hidden;
      }
      .review-requests-header {
        display: flex;
        align-items: center;
        justify-content: space-between;
        gap: 0.5rem;
        padding: 0.55rem 0.85rem;
        border-bottom: 1px solid var(--scion-border);
        background: var(--scion-bg-subtle);
      }
      .review-requests-title {
        display: flex;
        align-items: center;
        gap: 0.5rem;
        margin: 0;
        font-size: 0.875rem;
        font-weight: 600;
        color: var(--scion-text);
      }
      .review-requests-error {
        margin: 0.5rem 0.85rem;
      }
      .review-requests-list {
        list-style: none;
        margin: 0;
        padding: 0;
      }
      .review-request-row {
        display: flex;
        flex-wrap: wrap;
        align-items: flex-start;
        justify-content: space-between;
        gap: 0.5rem 0.75rem;
        padding: 0.6rem 0.85rem;
        border-bottom: 1px solid var(--scion-border);
        font-size: 0.8125rem;
      }
      .review-request-row:last-child {
        border-bottom: none;
      }
      .rr-main {
        flex: 1;
        min-width: 14rem;
      }
      .rr-top {
        display: flex;
        flex-wrap: wrap;
        align-items: center;
        gap: 0.375rem;
      }
      .rr-reviewer {
        font-weight: 600;
        color: var(--scion-text);
      }
      .rr-meta {
        margin-top: 0.2rem;
        font-size: 0.75rem;
        color: var(--scion-text-muted);
      }
      .rr-dismiss-note {
        margin-top: 0.25rem;
        font-size: 0.8125rem;
        color: var(--scion-text-secondary);
      }
      .rr-actions {
        display: flex;
        align-items: center;
        gap: 0.5rem;
      }
      .discarded-review {
        margin-bottom: 0.75rem;
      }
      .discarded-review pre {
        max-height: 12rem;
        overflow: auto;
        white-space: pre-wrap;
        font-family: var(--scion-font-mono, monospace);
        font-size: 0.75rem;
        margin: 0 0 0.5rem;
      }
      sl-badge.kind-review::part(base) {
        background: var(--scion-review-note-bg, #ede9fe);
        color: var(--scion-review-note-text, #6d28d9);
        border-color: var(--sl-color-violet-200, #ddd6fe);
      }
      sl-badge.kind-publish::part(base) {
        background: var(--sl-color-sky-100, #e0f2fe);
        color: var(--sl-color-sky-800, #075985);
        border-color: var(--sl-color-sky-200, #bae6fd);
      }
      .history-note {
        font-size: 0.8125rem;
        color: var(--sl-color-neutral-600);
        margin: 0.5rem 0;
      }
      .help-panel {
        max-width: 24rem;
        padding: 0.75rem 1rem;
        font-size: 0.8125rem;
        line-height: 1.5;
        background: var(--sl-panel-background-color, #fff);
        border: 1px solid var(--scion-border, #e2e8f0);
        border-radius: var(--scion-radius, 0.5rem);
        box-shadow: var(--sl-shadow-medium);
      }
      .help-panel code {
        font-family: var(--scion-font-mono, monospace);
        font-size: 0.75rem;
        word-break: break-all;
      }
      sl-alert {
        margin-bottom: 0.75rem;
      }
      /* Graphical review page. */
      sl-badge.reviewing::part(base) {
        background: var(--sl-color-violet-100, #ede9fe);
        color: var(--sl-color-violet-700, #6d28d9);
        border-color: var(--sl-color-violet-200, #ddd6fe);
      }
      .graphical-review {
        margin-bottom: 0.25rem;
      }
      /* The review tools and the hint under them stay in view while the
         document scrolls under them, at every width. The z-index lifts them
         over the document only: Shoelace's dialogs, drawers, popups and
         tooltips stack far above. */
      /* Sticky offsets count from inside the scroll container's padding
         (the app shell's .content: 1.5rem, 1rem at 640px and below), so
         the block rises by that padding to meet the top edge and the text
         does not show above it. */
      .g-sticky {
        position: sticky;
        top: -1.5rem;
        z-index: 2;
        background: var(--scion-bg, #f8fafc);
      }
      .g-toolbar {
        display: flex;
        flex-wrap: wrap;
        align-items: center;
        gap: 0.5rem;
        padding: 0.45rem 0.6rem;
        background: var(--scion-surface, #fff);
        border: 1px solid var(--scion-border, #e2e8f0);
        border-radius: calc(var(--scion-radius) * 0.9) calc(var(--scion-radius) * 0.9) 0 0;
      }
      .g-toolbar .sep {
        width: 1px;
        align-self: stretch;
        background: var(--scion-border, #e2e8f0);
      }
      .g-toolbar .spacer {
        flex: 1;
      }
      .g-toolbar .hint {
        font-size: 0.8125rem;
        color: var(--sl-color-warning-700, #b45309);
      }
      .draft-status-wrap {
        display: inline-flex;
        align-items: center;
        gap: 0.35rem;
        font-size: 0.8125rem;
        color: var(--sl-color-neutral-600);
        white-space: nowrap;
      }
      .draft-status-wrap.warning {
        color: var(--sl-color-warning-700, #b45309);
      }
      .oom-alert-body {
        display: flex;
        flex-wrap: wrap;
        align-items: center;
        justify-content: space-between;
        gap: 0.5rem 0.75rem;
      }
      .oom-alert-actions {
        display: flex;
        flex-wrap: wrap;
        align-items: center;
        gap: 0.4rem;
      }
      .oom-nav {
        display: inline-flex;
        align-items: center;
        gap: 0.25rem;
      }
      .oom-counter {
        font-size: 0.8125rem;
        font-weight: 600;
        font-variant-numeric: tabular-nums;
        padding: 0 0.2rem;
      }
      .draft-status-wrap.danger {
        color: var(--sl-color-danger-700, #b91c1c);
      }
      .review-action-wrap {
        display: inline-flex;
        align-items: center;
        gap: 0.35rem;
      }
      .draft-chip-trigger {
        appearance: none;
        background: transparent;
        border: 0;
        padding: 0;
        margin-left: 0.35rem;
        cursor: pointer;
        display: inline-flex;
        align-items: center;
        vertical-align: middle;
      }
      .draft-chip-trigger:focus-visible {
        outline: 2px solid var(--sl-color-primary-600);
        outline-offset: 2px;
        border-radius: var(--scion-radius-sm);
      }
      .carried-review {
        margin-bottom: 0.75rem;
      }
      .carried-review pre {
        margin: 0 0 0.5rem;
        padding: 0.75rem;
        overflow-x: auto;
        white-space: pre-wrap;
        word-break: break-word;
        background: var(--scion-bg);
        border: 1px solid var(--scion-border);
        border-radius: var(--scion-radius-sm);
        font-family: var(--scion-font-mono, monospace);
        font-size: 0.8125rem;
      }
      .carried-actions {
        display: flex;
        flex-wrap: wrap;
        gap: 0.5rem;
      }
      .stale-review-actions {
        margin-top: 0.5rem;
      }
      .view-toggle::part(form-control-label) {
        position: absolute;
        width: 1px;
        height: 1px;
        overflow: hidden;
        clip: rect(0 0 0 0);
      }
      .hint-strip {
        display: flex;
        gap: 0.6rem;
        align-items: flex-start;
        border: 1px solid var(--scion-border, #e2e8f0);
        border-top: 3px solid var(--sl-color-neutral-500, #64748b);
        border-radius: calc(var(--scion-radius) * 0.7);
        margin: 0.45rem 0.6rem;
        padding: 0.5rem 0.75rem;
        font-size: 0.8125rem;
        background: var(--scion-surface, #fff);
        color: var(--scion-text, #334155);
      }
      .hint-strip.warning {
        border-top-color: var(--sl-color-warning-600, #d97706);
      }
      .hint-strip .hint-icon {
        font-size: 1.05rem;
        margin-top: 0.1rem;
        color: var(--sl-color-neutral-500, #64748b);
      }
      .hint-strip .hint-text {
        flex: 1;
        min-width: 0;
      }
      .hint-actions {
        margin-top: 0.3rem;
      }
      .g-work {
        border: 1px solid var(--scion-border, #e2e8f0);
        border-top: none;
        border-radius: 0 0 calc(var(--scion-radius) * 0.9) calc(var(--scion-radius) * 0.9);
        background: var(--scion-surface, #fff);
        min-height: 20rem;
      }
      .g-work scion-code-editor {
        display: block;
      }
      .skeleton {
        padding: 1.2rem 2rem;
      }
      .skeleton div {
        height: 0.8rem;
        border-radius: calc(var(--scion-radius) * 0.6);
        background: var(--scion-border, #e2e8f0);
        margin-bottom: 0.7rem;
      }
      .help-panel p {
        margin: 0 0 0.5rem;
      }
      .help-panel .help-sub {
        font-size: 0.6875rem;
        text-transform: uppercase;
        letter-spacing: 0.04em;
        color: var(--sl-color-neutral-600);
        margin-top: 0.5rem;
      }
      .help-panel table {
        border-collapse: collapse;
        margin: 0.2rem 0;
      }
      .help-panel td {
        padding: 0.1rem 0.75rem 0.1rem 0;
      }
      .help-panel kbd {
        font-family: var(--scion-font-mono, monospace);
        font-size: 0.6875rem;
        border: 1px solid var(--scion-border, #cbd5e1);
        border-bottom-width: 2px;
        border-radius: var(--scion-radius-sm);
        padding: 0 0.3rem;
      }
      .draft-status-icon {
        display: none;
      }
      .g-tools {
        display: contents;
      }
      .g-review-actions {
        display: inline-flex;
        align-items: center;
        gap: 0.35rem;
        flex-shrink: 0;
      }
      @media (max-width: 900px) {
        .g-review-actions .lbl {
          position: absolute;
          width: 1px;
          height: 1px;
          overflow: hidden;
          clip: rect(0 0 0 0);
          white-space: nowrap;
        }
        .g-review-actions sl-button::part(base) {
          padding-inline: 0.45rem;
        }
        .g-review-actions sl-button::part(prefix) {
          padding-inline-end: 0;
        }
        .g-review-actions sl-button::part(label) {
          padding: 0;
        }
      }
      @media (max-width: 640px) {
        :host {
          padding-inline: 0.25rem;
        }
        .g-sticky {
          top: -1rem;
        }
        .g-toolbar {
          display: flex;
          flex-wrap: wrap;
          align-items: center;
          gap: 0.375rem;
          padding: 0.5rem;
        }
        .g-tools {
          display: inline-flex;
          align-items: center;
          gap: 0.375rem;
          margin-right: auto;
        }
        .g-toolbar .draft-status-wrap {
          display: inline-flex;
          align-items: center;
          gap: 0.25rem;
          min-width: 0;
        }
        .g-toolbar .sep,
        .g-toolbar .spacer,
        .g-toolbar .help-dropdown {
          display: none;
        }
        .g-toolbar .draft-status-wrap.empty {
          display: none;
        }
        .g-toolbar .draft-status-icon {
          display: inline-flex;
          align-items: center;
          justify-content: center;
          min-width: 1.5rem;
          min-height: 2.75rem;
          font-size: 0.95rem;
          color: var(--sl-color-neutral-500);
        }
        .g-toolbar .draft-status-wrap.warning .draft-status-icon,
        .g-toolbar .draft-status-wrap.danger .draft-status-icon {
          color: inherit;
        }
        /* Visually hidden, still announced by screen readers via aria-live. */
        .g-toolbar .draft-status {
          position: absolute;
          width: 1px;
          height: 1px;
          overflow: hidden;
          clip: rect(0 0 0 0);
          white-space: nowrap;
        }
        .g-toolbar sl-button::part(base) {
          padding-inline: 0.5rem;
          justify-content: center;
        }
        .g-toolbar sl-button::part(prefix) {
          padding-inline-end: 0;
        }
        .g-toolbar sl-button::part(label) {
          padding: 0;
        }
        /* Keep only Comment, Close, and the overflow menu on one row on narrow
           screens; view switch, Save Draft, and Submit live inside the menu. */
        .g-review-actions {
          display: inline-flex;
          align-items: center;
          gap: 0.375rem;
          flex-shrink: 0;
        }
        .g-review-actions sl-icon-button::part(base) {
          padding: 0;
        }
        /* Match standalone icon/text buttons to the bordered default button style. */
        .g-review-actions sl-icon-button::part(base),
        .g-toolbar sl-button.draft-download-btn::part(base) {
          box-sizing: border-box;
          background-color: var(--sl-color-neutral-0);
          border: solid var(--sl-input-border-width) var(--sl-input-border-color);
          border-radius: var(--sl-input-border-radius-small);
          color: var(--sl-color-neutral-700);
        }
        .g-review-actions sl-icon-button::part(base):hover,
        .g-toolbar sl-button.draft-download-btn::part(base):hover {
          background-color: var(--sl-color-primary-50);
          border-color: var(--sl-color-primary-300);
          color: var(--sl-color-primary-700);
        }
        .g-review-actions sl-icon-button::part(base):active,
        .g-toolbar sl-button.draft-download-btn::part(base):active {
          background-color: var(--sl-color-primary-100);
          border-color: var(--sl-color-primary-400);
          color: var(--sl-color-primary-700);
        }
        /* Visually hidden, still the buttons' accessible names. */
        .g-toolbar .lbl {
          position: absolute;
          width: 1px;
          height: 1px;
          overflow: hidden;
          clip: rect(0 0 0 0);
          white-space: nowrap;
        }
      }
      /* Review toolbar controls share a consistent 44x44px minimum touch
         target on narrow viewports and touch screens (ptone/scion#11079). */
      @media (max-width: 640px), (pointer: coarse) {
        .g-toolbar sl-button,
        .g-toolbar sl-radio-button {
          --sl-input-height-small: 2.75rem;
        }
        .g-toolbar sl-button::part(base),
        .g-toolbar sl-radio-button::part(button),
        .g-toolbar sl-icon-button::part(base) {
          box-sizing: border-box;
          min-width: 2.75rem;
          min-height: 2.75rem;
          display: inline-flex;
          align-items: center;
          justify-content: center;
        }
        .g-toolbar sl-icon-button::part(base) {
          height: 2.75rem;
        }
        .review-actions-overflow sl-menu-item::part(base) {
          box-sizing: border-box;
          min-height: 2.75rem;
        }
      }
      .download-state,
      .error-state,
      .loading-state {
        text-align: center;
        padding: 3rem;
        color: var(--sl-color-neutral-500);
      }
      .error-state > sl-icon {
        font-size: 2rem;
        color: var(--sl-color-danger-500);
        margin-bottom: 0.5rem;
      }
      sl-dialog::part(panel) {
        width: min(34rem, calc(100vw - 2rem));
      }
      sl-dialog.stale-draft-dialog::part(panel) {
        width: min(38rem, calc(100vw - 2rem));
      }
      sl-dialog p {
        margin: 0 0 0.75rem;
        font-size: 0.875rem;
        line-height: 1.5;
      }
      sl-dialog p:last-of-type {
        margin-bottom: 0;
      }
      .dialog-footer {
        display: flex;
        flex-wrap: wrap;
        align-items: center;
        justify-content: flex-end;
        gap: 0.5rem;
        width: 100%;
      }
      .dialog-footer-start {
        display: flex;
        flex-wrap: wrap;
        align-items: center;
        gap: 0.5rem;
        margin-inline-end: auto;
      }
      .dialog-footer-actions {
        display: flex;
        flex-wrap: wrap;
        align-items: center;
        justify-content: flex-end;
        gap: 0.5rem;
        margin-inline-start: auto;
      }
      @media (max-width: 480px) {
        .dialog-footer {
          flex-direction: column-reverse;
          align-items: stretch;
        }
        .dialog-footer-start,
        .dialog-footer-actions {
          flex-direction: column-reverse;
          align-items: stretch;
          margin-inline: 0;
        }
      }
    `,
  ];

  override connectedCallback(): void {
    super.connectedCallback();
    this.htmlLinkBridge.attach();
    this.standaloneMode = isStandaloneMode();
    // Comment notes go in a margin when the viewport is at least 1100px
    // wide, under their reference otherwise (approved mock).
    if (typeof window.matchMedia === 'function') {
      this.wideQuery = window.matchMedia(WIDE_NOTES_QUERY);
      this.wideViewport = this.wideQuery.matches;
      this.wideQuery.addEventListener?.('change', this.onWideChange);
      this.narrowReviewQuery = window.matchMedia(NARROW_REVIEW_QUERY);
      this.narrowReviewViewport = this.narrowReviewQuery.matches;
      this.narrowReviewQuery.addEventListener?.('change', this.onNarrowReviewChange);
      this.standaloneQuery = window.matchMedia(STANDALONE_DISPLAY_QUERY);
      this.standaloneQuery.addEventListener?.('change', this.onStandaloneChange);
    }
    const pagePath = this.pageData?.path || window.location.pathname + window.location.search;
    this.origin = artifactOriginOf(pagePath);
    const parsed = parseArtifactPagePath(pagePath);
    if (parsed) {
      this.projectId = parsed.projectId;
      this.artifactId = parsed.id;
      this.seq = parsed.seq;
    }
    const qIdx = pagePath.indexOf('?');
    if (qIdx >= 0) {
      const params = new URLSearchParams(pagePath.slice(qIdx + 1));
      if (params.get('review') === 'expanded') {
        this.htmlReviewIntentExpanded = true;
        this.htmlReviewIntentFile = params.get('file');
        const rawThread = params.get('thread');
        this.htmlReviewIntentThread =
          rawThread &&
          /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i.test(rawThread)
            ? rawThread
            : null;
      } else if (params.get('app') === 'expanded') {
        this.appIntentExpanded = true;
        this.appIntentFile = params.get('file');
      }
    }
    if (!this.artifactId) {
      this.loading = false;
      this.notFound = true;
      return;
    }
    document.addEventListener('visibilitychange', this.onVisibility);
    document.addEventListener('fullscreenchange', this.onFullscreenChange);
    window.addEventListener(ACCOUNT_TEARDOWN_EVENT, this.onAccountTeardown);
    window.addEventListener(FEATURE_FLAGS_CHANGED_EVENT, this.onFeatureFlagsChanged);
    this.removeLeaveGuard = addLeaveGuard(() => this.onLeaveGuard());
    this.versionsCheckedAt = Date.now();
    this.syncProjectLabel();
    void this.load();
  }

  protected override willUpdate(changed: PropertyValues): void {
    super.willUpdate(changed);
    if (changed.has('projectId') || changed.has('data')) {
      this.syncProjectLabel();
    }
  }

  private syncProjectLabel(): void {
    if (this.notFound || this.data?.scopeDeleted || this.origin === 'artifacts') {
      this.projectNamed = null;
      this.resolvedProjectId = '';
      return;
    }
    const id = (this.homeProject ?? '').trim();
    if (!id) {
      this.projectNamed = null;
      this.resolvedProjectId = '';
      return;
    }
    if (id === this.resolvedProjectId) return;
    this.resolvedProjectId = id;
    this.projectNamed = projectLabelNow(id);
    void resolveProjectLabel(id).then((resolved) => {
      if (this.isConnected && (this.homeProject ?? '').trim() === id) {
        this.projectNamed = resolved;
      }
    });
  }

  private get versionPath(): string {
    const id = `/api/v1/artifacts/${encodeURIComponent(this.artifactId)}`;
    return this.seq > 0 ? `${id}/versions/${this.seq}` : id;
  }

  private async load(): Promise<void> {
    const gen = ++this.loadGen;
    this.viewGen++;
    this.loading = true;
    this.error = null;
    this.notFound = false;
    this.text = null;
    this.view = null;
    this.viewError = null;
    this.viewExpired = false;
    this.htmlReviewLaunchError = null;
    this.appLaunchError = null;
    this.htmlTargetFile = null;
    this.teardownArtifactApp('reset');
    this.setAppExpanded(false);
    this.teardownHtmlReview();
    this.previewOpenGen++;
    this.previewFile = null;
    this.standaloneOpenGen++;
    this.standaloneView = null;
    this.standaloneAppState = null;
    this.liveRevoked = false;
    this.pendingLiveReloadSeq = 0;
    this.pendingAppVersionTransition = null;
    this.cancelLiveSettleTimer();
    this.closeLiveSubscription();
    this.liveReadinessGen++;
    this.liveReadinessController?.reset();
    this.liveReadiness = null;
    this.liveEnabled = false;
    this.crossProjectSharing = false;
    this.savedDraft = null;
    if (this.viewTimer) clearTimeout(this.viewTimer);
    this.viewTimer = null;
    try {
      const res = await apiFetch(this.versionPath);
      if (gen !== this.loadGen) return;
      if (res.status === 404) {
        this.notFound = true;
        return;
      }
      if (!res.ok) {
        throw new Error(await extractApiError(res, `HTTP ${res.status}`));
      }
      const data = (await res.json()) as ArtifactResponse;
      if (gen !== this.loadGen) return;
      this.data = data;
      this.noteSeq(data.artifact.currentSeq);
      const version = data.version;
      if (!version || !this.isAppBundleCandidate(version)) {
        this.liveEnabled = readLiveRefreshPref(this.artifactId);
      } else if (readLiveRefreshPref(this.artifactId)) {
        void this.restoreInteractiveAppLivePref(version, data.artifact, gen);
      }
      this.syncLiveSubscription();
      dispatchPageTitle(this, data.artifact.title, 'Artifacts');
      this.entry = version?.files.find((f) => f.path === version.entryPath) ?? null;
      this.resolveNames();
      void this.loadVersions(0, gen);
      if (data.canManage) void this.loadCrossProjectSharing(gen);
      if (this.reviewDraftsEnabled && (data.canPublish || data.canReview)) {
        void this.loadSavedDraft(gen);
      } else {
        this.savedDraft = null;
      }
      if (this.reviewRequestsEnabled && data.canPublish) {
        void this.loadReviewRequests(gen);
      } else {
        this.reviewRequests = [];
        this.reviewRequestsError = null;
      }
      const kind = this.entry ? rendererFor(this.entry.mediaType) : 'download';
      if (this.htmlReviewIntentExpanded && !this.htmlReviewIntentConsumed && gen === this.loadGen) {
        this.htmlReviewIntentConsumed = true;
        if (!isFeatureEnabled(ARTIFACTS_HTML_REVIEWS_FLAG)) {
          this.htmlReviewLaunchError =
            'HTML reviews are not enabled on this server. This review link cannot be opened.';
          return;
        }
        if (this.seq <= 0 || !version || kind !== 'html') {
          this.htmlReviewLaunchError =
            'The requested artifact version is not an available HTML review publish.';
          return;
        }
        if (this.htmlReviewIntentFile !== null) {
          const requested = this.htmlReviewIntentFile;
          const matched = version.files.find(
            (file) =>
              file.path === requested &&
              !isRemoteFile(file) &&
              file.mediaType.toLowerCase() === 'text/html'
          );
          if (!matched) {
            this.htmlReviewLaunchError = `The requested HTML file (${requested}) is not available in v${version.seq}.`;
            return;
          }
          this.htmlTargetFile = matched;
          this.htmlCurrentFile = matched.path;
        } else {
          this.htmlCurrentFile = version.entryPath;
        }
        void this.loadView(version.seq).then(() => {
          if (gen !== this.loadGen || !this.view || this.viewError || this.htmlReviewLaunchError) {
            return;
          }
          void this.toggleHtmlReview(version, true);
        });
        return;
      }
      if (this.appIntentExpanded && !this.appIntentConsumed && gen === this.loadGen) {
        this.appIntentConsumed = true;
        if (!isFeatureEnabled(ARTIFACTS_APPS_FLAG)) {
          this.appLaunchError =
            'Interactive apps are not enabled on this server. This app link cannot be opened.';
          return;
        }
        if (!version || kind !== 'html' || !this.isAppBundleCandidate(version)) {
          this.appLaunchError =
            'The requested artifact version is not an available interactive app publish.';
          return;
        }
        if (this.appIntentFile !== null) {
          const requested = this.appIntentFile;
          const matched = version.files.find(
            (file) =>
              file.path === requested &&
              !isRemoteFile(file) &&
              file.mediaType.toLowerCase() === 'text/html'
          );
          if (!matched) {
            this.appLaunchError = `The requested HTML file (${requested}) is not available in v${version.seq}.`;
            return;
          }
          this.htmlTargetFile = matched;
          this.htmlCurrentFile = matched.path;
        } else {
          this.htmlCurrentFile = version.entryPath;
        }
        void this.loadView(version.seq).then(() => {
          if (gen !== this.loadGen || !this.view || this.viewError || this.appLaunchError) {
            return;
          }
          this.setAppExpanded(true);
        });
        return;
      }
      if ((kind === 'markdown' || kind === 'text') && this.entry) {
        if (this.entry.size <= MAX_INLINE_TEXT_BYTES) {
          await this.loadText(this.entry, gen);
        }
      }
      if (kind === 'html' && version && gen === this.loadGen) {
        void this.loadView(version.seq);
      } else if (
        gen === this.loadGen &&
        version &&
        this.entry &&
        isInlineType(this.entry.mediaType) &&
        this.wantsStandaloneFullscreen()
      ) {
        this.openStandaloneRaw(version.seq, this.entry);
      }
      if (gen === this.loadGen && this.canReview && !this.preloaded) {
        this.preloaded = true;
        preloadReviewEditor();
      }
    } catch (err) {
      if (gen !== this.loadGen) return;
      console.error('Failed to load artifact:', err);
      this.error = err instanceof Error ? err.message : 'Failed to load artifact';
    } finally {
      if (gen === this.loadGen) this.loading = false;
    }
  }

  /** Reloads the artifact and its versions in place (ptone/scion#6851). */
  private refresh = (): void => {
    if (this.refreshing || this.editing || this.reviewing || this.publishOpen) return;
    this.cancelLiveSettleTimer();
    this.refreshing = true;
    this.versionsCheckedAt = Date.now();
    void this.refreshInPlace().finally(() => {
      this.refreshing = false;
    });
  };

  /**
   * Refresh's reload (ptone/scion#6851): the page stays on screen. The
   * artifact and, for a text entry, its text are read first and applied
   * together, so the version shown and its text never come from different
   * loads. The result is dropped when an edit, a review or an upload started
   * while it ran (their buttons are disabled meanwhile), or a newer load
   * began. When invoked by automatic Live reload (`auto: true`), interactive-app
   * and HTML-review deferral guards are also re-checked so a dialog or gesture
   * opened mid-flight safely re-queues the reload. A failure is reported in a
   * toast; the page keeps what it showed.
   */
  private async refreshInPlace(opts: { auto?: boolean } = {}): Promise<void> {
    const auto = Boolean(opts.auto);
    const gen = ++this.loadGen;
    const prevSeq = this.data?.version?.seq ?? 0;
    // Dropped once anything that publishes from the shown version started.
    const stale = (): boolean => {
      if (gen !== this.loadGen || this.editing || this.reviewing || this.publishOpen) {
        return true;
      }
      if (auto && this.isLiveReloadDeferred({ ignoreRefreshing: true })) {
        this.pendingLiveReloadSeq = Math.max(this.pendingLiveReloadSeq, this.latestSeq);
        return true;
      }
      return false;
    };
    try {
      const res = await apiFetch(this.versionPath);
      if (stale()) return;
      if (res.status === 404) {
        this.notFound = true;
        return;
      }
      if (!res.ok) throw new Error(await extractApiError(res, `HTTP ${res.status}`));
      const data = (await res.json()) as ArtifactResponse;
      if (stale()) return;
      const version = data.version;
      const entry = version?.files.find((f) => f.path === version.entryPath) ?? null;
      const kind = entry ? rendererFor(entry.mediaType) : 'download';
      let text: string | null = null;
      const inline = entry !== null && entry.size <= MAX_INLINE_TEXT_BYTES;
      if ((kind === 'markdown' || kind === 'text') && inline) {
        const r = await apiFetch(artifactFileUrl(this.artifactId, version!.seq, entry.path, true));
        if (!r.ok) throw new Error(await extractApiError(r, `HTTP ${r.status}`));
        text = await r.text();
        if (stale()) return;
      }
      const nextSeq = version?.seq ?? 0;
      const versionChanged = prevSeq > 0 && nextSeq > 0 && nextSeq !== prevSeq;
      if (versionChanged && kind === 'html' && version && this.isAppBundleCandidate(version)) {
        const wasAutoConfirm = Boolean(
          this.appState?.autoConfirm || this.standaloneAppState?.autoConfirm
        );
        const resetReason = wasAutoConfirm
          ? `Confirmation turned back on after update to v${nextSeq}.`
          : '';
        this.pendingAppVersionTransition = { prevSeq, nextSeq, resetReason };
        this.appController?.invalidate('version_reload');
      } else if (versionChanged) {
        this.pendingAppVersionTransition = null;
        this.teardownArtifactApp('version_reload');
      }
      // Apply the version, its entry and its text together.
      this.data = data;
      this.noteSeq(data.artifact.currentSeq);
      if (this.pendingLiveReloadSeq > 0 && nextSeq >= this.pendingLiveReloadSeq) {
        this.pendingLiveReloadSeq = 0;
      }
      this.syncLiveSubscription();
      dispatchPageTitle(this, data.artifact.title, 'Artifacts');
      this.entry = entry;
      this.text = text;
      this.resolveNames();
      void this.loadVersions(0, gen);
      if (data.canManage) void this.loadCrossProjectSharing(gen);
      if (this.reviewDraftsEnabled && (data.canPublish || data.canReview)) {
        void this.loadSavedDraft(gen);
      } else {
        this.savedDraft = null;
      }
      if (this.reviewRequestsEnabled && data.canPublish) {
        void this.loadReviewRequests(gen);
      } else {
        this.reviewRequests = [];
        this.reviewRequestsError = null;
      }
      if (kind === 'html' && version) {
        void this.loadView(version.seq);
      } else {
        this.viewGen++;
        if (this.viewTimer) clearTimeout(this.viewTimer);
        this.viewTimer = null;
        this.view = null;
        this.viewError = null;
        this.viewExpired = false;
        if (this.standaloneView?.kind === 'raw' && version && entry) {
          this.standaloneView = {
            kind: 'raw',
            title: data.artifact.title,
            path: entry.path,
            rawUrl: artifactFileUrl(this.artifactId, version.seq, entry.path),
            streamUrl: artifactFileUrl(this.artifactId, version.seq, entry.path, true),
            mediaType: entry.mediaType,
          };
        }
      }
    } catch (err) {
      if (gen !== this.loadGen) return;
      console.error('Failed to refresh artifact:', err);
      const message = err instanceof Error ? err.message : 'Failed to refresh';
      showToast(`Could not refresh: ${message}`, 'danger');
    }
  }

  /** When the version list was last read by a Refresh or a return to the tab. */
  private versionsCheckedAt = 0;

  /**
   * Visibility lifecycle (ptone/scion#6851, #12794):
   * - Going hidden immediately closes the live SSE stream and cancels any
   *   pending reconnect/settle timers.
   * - Returning to visible reopens the live SSE stream (catching up missed
   *   versions via ?afterSeq) and re-reads the version list at most every 30 s.
   */
  private onVisibility = (): void => {
    if (document.visibilityState === 'hidden') {
      this.closeLiveSubscription();
      this.cancelLiveSettleTimer();
      return;
    }
    if (document.visibilityState !== 'visible' || !this.data || this.loading) return;
    this.syncLiveSubscription();
    this.syncDeferredLiveReloadTimer();
    if (this.editing || this.reviewing || this.refreshing) return;
    if (Date.now() - this.versionsCheckedAt < VERSIONS_RECHECK_MS) return;
    this.versionsCheckedAt = Date.now();
    void this.loadVersions(0, this.loadGen);
    if (this.reviewDraftsEnabled && (this.canPublish || this.canReviewOnly)) {
      void this.loadSavedDraft(this.loadGen);
    }
    if (this.reviewRequestsEnabled && this.canPublish) {
      void this.loadReviewRequests(this.loadGen);
    }
  };

  private onFeatureFlagsChanged = (): void => {
    this.syncLiveSubscription();
    this.requestUpdate();
  };

  private get canShowLiveToggle(): boolean {
    return (
      artifactsLiveRefreshEnabled() &&
      Boolean(this.data?.artifact.id) &&
      this.seq === 0 &&
      this.data?.artifact.scopeKind !== 'attachment'
    );
  }

  private get liveAvailableSeq(): number {
    if (!artifactsLiveRefreshEnabled()) return 0;
    if (!this.data || this.data.artifact.scopeKind === 'attachment') return 0;
    const viewedSeq = this.data.version?.seq ?? 0;
    return viewedSeq > 0 && this.latestSeq > viewedSeq ? this.latestSeq : 0;
  }

  private canStreamLiveChanges(): boolean {
    return (
      this.isConnected &&
      this.canShowLiveToggle &&
      !this.liveRevoked &&
      (this.data?.artifact.id ?? '') === this.artifactId &&
      typeof document !== 'undefined' &&
      document.visibilityState === 'visible'
    );
  }

  private syncLiveSubscription(): void {
    if (!this.canStreamLiveChanges()) {
      this.closeLiveSubscription();
      return;
    }
    const artifactId = this.data!.artifact.id;
    if (this.liveSub && this.liveSubArtifactId === artifactId) {
      return;
    }
    this.closeLiveSubscription();
    const afterSeq = this.latestSeq;
    this.liveSubArtifactId = artifactId;
    this.liveSub = subscribeArtifactChanges(
      artifactId,
      afterSeq,
      (ev) => this.handleLiveChangeEvent(artifactId, ev),
      () => this.handleLiveStreamError(artifactId)
    );
  }

  private closeLiveSubscription(): void {
    if (this.liveReconnectTimer !== null) {
      clearTimeout(this.liveReconnectTimer);
      this.liveReconnectTimer = null;
    }
    if (this.liveSub) {
      const sub = this.liveSub;
      this.liveSub = null;
      this.liveSubArtifactId = '';
      sub.close();
    }
  }

  private handleLiveChangeEvent(artifactId: string, ev: ArtifactChangeEvent): void {
    if (!this.isConnected || artifactId !== this.artifactId) return;
    if (ev.type === 'init') {
      this.liveReconnectAttempt = 0;
      if (typeof ev.currentSeq === 'number' && ev.currentSeq > 0) {
        this.noteSeq(ev.currentSeq);
        this.onLiveSeqObserved(ev.currentSeq);
      }
      return;
    }
    if (ev.type === 'version') {
      this.liveReconnectAttempt = 0;
      if (typeof ev.currentSeq === 'number' && ev.currentSeq > 0) {
        this.noteSeq(ev.currentSeq);
        this.onLiveSeqObserved(ev.currentSeq);
      }
      return;
    }
    if (ev.type === 'reconnect') {
      this.closeLiveSubscription();
      if (!this.canStreamLiveChanges()) return;
      const jitter =
        LIVE_MAX_AGE_RECONNECT_MIN_MS +
        Math.floor(Math.random() * (LIVE_MAX_AGE_RECONNECT_MAX_MS - LIVE_MAX_AGE_RECONNECT_MIN_MS));
      this.liveReconnectTimer = setTimeout(() => {
        this.liveReconnectTimer = null;
        this.syncLiveSubscription();
      }, jitter);
      return;
    }
    if (ev.type === 'revoked') {
      this.liveRevoked = true;
      this.closeLiveSubscription();
    }
  }

  private handleLiveStreamError(artifactId: string): void {
    if (!this.isConnected || artifactId !== this.artifactId || this.liveRevoked) return;
    this.closeLiveSubscription();
    if (!this.canStreamLiveChanges()) return;
    const delay = Math.min(
      LIVE_RECONNECT_MAX_MS,
      LIVE_RECONNECT_INITIAL_MS * Math.pow(2, this.liveReconnectAttempt)
    );
    this.liveReconnectAttempt++;
    this.liveReconnectTimer = setTimeout(() => {
      this.liveReconnectTimer = null;
      this.syncLiveSubscription();
    }, delay);
  }

  private isAppStateBlockingLiveReload(app: ArtifactAppStateSnapshot | null): boolean {
    if (!app) return false;
    if (app.pendingProposal !== null) return true;
    if (app.submitting) return true;
    if (app.modifyComposerOpen || app.modifySubmitting) return true;
    if (app.activeRequest !== null && !isTerminalAppRequest(app.activeRequest.state)) {
      return true;
    }
    if (app.reviewGestureBlocking) return true;
    return false;
  }

  private isHtmlReviewDraftBlocking(): boolean {
    const panel = this.shadowRoot?.querySelector(
      'scion-html-review-panel'
    ) as HTMLReviewPanelElement | null;
    if (panel?.hasPendingWork) return true;
    if (this.htmlPanelState.hasPendingWork) return true;
    if (this.htmlPanelState.pendingItems.length > 0) return true;
    return false;
  }

  private isLiveReloadDeferred(opts: { ignoreRefreshing?: boolean } = {}): boolean {
    if (
      (!opts.ignoreRefreshing && this.refreshing) ||
      this.editing ||
      this.reviewing ||
      this.publishOpen
    ) {
      return true;
    }
    if (this.htmlReviewArmed || Boolean(this.htmlTextSelection)) {
      return true;
    }
    if (this.isHtmlReviewDraftBlocking()) {
      return true;
    }
    if (this.isAppStateBlockingLiveReload(this.appState)) {
      return true;
    }
    if (this.isAppStateBlockingLiveReload(this.standaloneAppState)) {
      return true;
    }
    return false;
  }

  private onLiveSeqObserved(seq: number): void {
    const viewedSeq = this.data?.version?.seq ?? 0;
    if (seq <= viewedSeq) return;
    if (this.seq > 0) return;
    if (!this.liveEnabled) return;
    // Coalesce pending versions directly to the latest seq (never step sequentially).
    this.pendingLiveReloadSeq = Math.max(this.pendingLiveReloadSeq, seq);
    if (this.isLiveReloadDeferred()) {
      this.cancelLiveSettleTimer();
      return;
    }
    if (this.liveSettleTimer !== null) {
      this.scheduleLiveSettleReload();
      return;
    }
    void this.triggerAutoLiveReload();
  }

  private cancelLiveSettleTimer(): void {
    if (this.liveSettleTimer !== null) {
      clearTimeout(this.liveSettleTimer);
      this.liveSettleTimer = null;
    }
  }

  private scheduleLiveSettleReload(): void {
    this.cancelLiveSettleTimer();
    this.liveSettleTimer = setTimeout(() => {
      this.liveSettleTimer = null;
      const viewedSeq = this.data?.version?.seq ?? 0;
      if (
        !this.isConnected ||
        !this.liveEnabled ||
        this.seq > 0 ||
        this.pendingLiveReloadSeq <= viewedSeq ||
        this.isLiveReloadDeferred() ||
        (typeof document !== 'undefined' && document.visibilityState !== 'visible')
      ) {
        return;
      }
      void this.triggerAutoLiveReload();
    }, LIVE_SETTLE_DELAY_MS);
  }

  private syncDeferredLiveReloadTimer(): void {
    const viewedSeq = this.data?.version?.seq ?? 0;
    if (!this.liveEnabled || this.seq > 0 || this.pendingLiveReloadSeq <= viewedSeq) {
      if (this.pendingLiveReloadSeq > 0 && this.pendingLiveReloadSeq <= viewedSeq) {
        this.pendingLiveReloadSeq = 0;
      }
      this.cancelLiveSettleTimer();
      return;
    }
    if (typeof document !== 'undefined' && document.visibilityState !== 'visible') {
      this.cancelLiveSettleTimer();
      return;
    }
    if (this.isLiveReloadDeferred()) {
      this.cancelLiveSettleTimer();
      return;
    }
    if (this.liveSettleTimer === null) {
      this.scheduleLiveSettleReload();
    }
  }

  private async triggerAutoLiveReload(): Promise<void> {
    if (this.isLiveReloadDeferred()) return;
    this.cancelLiveSettleTimer();
    this.refreshing = true;
    this.versionsCheckedAt = Date.now();
    try {
      await this.refreshInPlace({ auto: true });
    } finally {
      this.refreshing = false;
    }
  }

  private get isLiveReadinessBusy(): boolean {
    const phase = this.liveReadiness?.phase;
    return phase === 'checking' || phase === 'resuming' || phase === 'waking';
  }

  private async ensureLiveReadinessController(): Promise<AppLiveReadinessController> {
    if (this.liveReadinessController) {
      return this.liveReadinessController;
    }
    const loaded = await loadArtifactAppModule();
    if (!this.liveReadinessController) {
      this.liveReadinessController = loaded.createLiveReadinessController({
        onStateChange: (state) => {
          this.liveReadiness = state;
        },
        onLoadObserved: (res: AppLoadResponse) => {
          this.appController?.syncLoadResponse(res);
          const standalone = this.shadowRoot?.querySelector('scion-artifact-standalone-view') as
            | (HTMLElement & { syncAppLoadResponse?: (r: AppLoadResponse) => void })
            | null;
          standalone?.syncAppLoadResponse?.(res);
        },
        onReadyLive: (target, persist) => {
          if (
            !this.isConnected ||
            target.artifactId !== this.artifactId ||
            target.seq !== (this.data?.version?.seq ?? 0)
          ) {
            return;
          }
          this.liveEnabled = true;
          if (persist) {
            writeLiveRefreshPref(this.artifactId, true);
          }
          const viewedSeq = this.data?.version?.seq ?? 0;
          if (this.latestSeq > viewedSeq) {
            this.onLiveSeqObserved(this.latestSeq);
          }
        },
      });
    }
    return this.liveReadinessController;
  }

  private syncLiveFromAppSnapshot(snap: ArtifactAppStateSnapshot | null): void {
    if (!this.liveEnabled || !snap || !snap.appVersionDetected) return;
    if (!snap.appEnabled || snap.ownerAvailability !== 'available' || snap.ownerWaking) {
      this.liveEnabled = false;
      this.pendingLiveReloadSeq = 0;
      this.cancelLiveSettleTimer();
    }
  }

  private async restoreInteractiveAppLivePref(
    v: ArtifactVersion,
    artifact: Artifact,
    loadGen: number
  ): Promise<void> {
    const rGen = ++this.liveReadinessGen;
    try {
      const ctrl = await this.ensureLiveReadinessController();
      if (
        !this.isConnected ||
        loadGen !== this.loadGen ||
        rGen !== this.liveReadinessGen ||
        this.artifactId !== artifact.id
      ) {
        return;
      }
      await ctrl.restoreSavedPreference({
        artifactId: artifact.id,
        seq: v.seq,
        ownerRef: artifact.ownerKind === 'agent' ? artifact.ownerRef : '',
        ownerDisplayName:
          this.appState?.ownerDisplayName || this.standaloneAppState?.ownerDisplayName || undefined,
      });
    } catch {
      // Leave Live off if the interactive app module fails to load.
    }
  }

  private async requestInteractiveAppLive(v: ArtifactVersion, artifact: Artifact): Promise<void> {
    const rGen = ++this.liveReadinessGen;
    try {
      const ctrl = await this.ensureLiveReadinessController();
      if (
        !this.isConnected ||
        rGen !== this.liveReadinessGen ||
        this.artifactId !== artifact.id ||
        (this.data?.version?.seq ?? 0) !== v.seq
      ) {
        return;
      }
      await ctrl.requestLive({
        artifactId: artifact.id,
        seq: v.seq,
        ownerRef: artifact.ownerKind === 'agent' ? artifact.ownerRef : '',
        ownerDisplayName:
          this.appState?.ownerDisplayName || this.standaloneAppState?.ownerDisplayName || undefined,
      });
    } catch {
      // Leave Live off if the interactive app module fails to load.
    }
  }

  private onToggleLive = (): void => {
    if (!this.canShowLiveToggle) return;
    if (this.liveEnabled) {
      this.liveReadinessController?.cancel();
      this.liveEnabled = false;
      writeLiveRefreshPref(this.artifactId, false);
      this.pendingLiveReloadSeq = 0;
      this.cancelLiveSettleTimer();
      return;
    }
    const v = this.data?.version;
    const artifact = this.data?.artifact;
    if (v && artifact && this.isAppBundleCandidate(v)) {
      if (this.isLiveReadinessBusy) return;
      void this.requestInteractiveAppLive(v, artifact);
      return;
    }
    this.liveEnabled = true;
    writeLiveRefreshPref(this.artifactId, true);
    const viewedSeq = v?.seq ?? 0;
    if (this.latestSeq > viewedSeq) {
      this.onLiveSeqObserved(this.latestSeq);
    }
  };

  private onLiveReloadClick = (): void => {
    if (this.seq > 0) {
      const available = this.liveAvailableSeq;
      if (available > 0) this.goToVersion(available);
      return;
    }
    this.refresh();
  };

  private onStandaloneAppStateChange = (
    e: CustomEvent<{ state: ArtifactAppStateSnapshot | null }>
  ): void => {
    const snap = e.detail?.state ?? null;
    this.standaloneAppState = snap;
    this.syncLiveFromAppSnapshot(snap);
    if (snap && snap.observedCurrentSeq > 0) {
      this.noteSeq(snap.observedCurrentSeq);
      this.onLiveSeqObserved(snap.observedCurrentSeq);
    }
  };

  private renderLiveControls(): TemplateResult | typeof nothing {
    if (!artifactsLiveRefreshEnabled()) return nothing;
    if (!this.data || this.data.artifact.scopeKind === 'attachment') return nothing;
    const availableSeq = this.liveAvailableSeq;
    const viewedSeq = this.data.version?.seq ?? 0;
    const isQueued = this.liveEnabled && this.seq === 0 && this.pendingLiveReloadSeq > viewedSeq;
    if (!this.canShowLiveToggle && availableSeq <= 0) return nothing;
    return html`
      ${this.canShowLiveToggle
        ? html`<button
            type="button"
            class="live-toggle"
            aria-pressed=${this.liveEnabled ? 'true' : 'false'}
            ?disabled=${this.isLiveReadinessBusy}
            data-testid="artifact-live-toggle"
            @click=${this.onToggleLive}
          >
            <span class="live-dot" aria-hidden="true"></span>
            Live
          </button>`
        : nothing}
      ${availableSeq > 0
        ? html`<button
            type="button"
            class="live-available-btn"
            data-testid="artifact-live-available"
            ?disabled=${this.seq === 0 && this.refreshing}
            @click=${this.onLiveReloadClick}
          >
            ${isQueued ? `v${availableSeq} queued` : `v${availableSeq} available`}
          </button>`
        : nothing}
    `;
  }

  /** Loads the caller's private review draft for this artifact (Phase 3). */
  private async loadSavedDraft(gen: number): Promise<void> {
    if (!this.reviewDraftsEnabled || !this.artifactId) return;
    const draftGen = this.draftLoadGen;
    try {
      const res = await getReviewDraft(this.artifactId);
      if (gen !== this.loadGen || draftGen !== this.draftLoadGen) return;
      this.noteSeq(res.currentSeq);
      this.savedDraft = res.draft;
    } catch {
      if (gen === this.loadGen && draftGen === this.draftLoadGen) this.savedDraft = null;
    }
  }

  private async loadText(file: ArtifactFile, gen: number): Promise<void> {
    const seq = this.data?.version?.seq ?? 0;
    const res = await apiFetch(artifactFileUrl(this.artifactId, seq, file.path, true));
    if (!res.ok) {
      throw new Error(await extractApiError(res, `HTTP ${res.status}`));
    }
    const text = await res.text();
    if (gen === this.loadGen) this.text = text;
  }

  private async loadView(seq: number): Promise<void> {
    const gen = ++this.viewGen;
    if (this.viewTimer) clearTimeout(this.viewTimer);
    this.viewTimer = null;
    try {
      const view = await mintView(this.artifactId, seq);
      if (gen !== this.viewGen) return;
      this.view = view;
      this.viewExpired = false;
      this.viewError = null;
      if (this.standaloneView?.kind === 'html' && this.data && this.entry) {
        const owner = this.label(this.data.artifact.ownerKind, this.data.artifact.ownerRef);
        const v = this.data.version;
        const transition =
          v && this.pendingAppVersionTransition?.nextSeq === v.seq
            ? this.pendingAppVersionTransition
            : null;
        const app =
          v && this.isAppBundleCandidate(v)
            ? {
                artifactId: this.data.artifact.id,
                seq: v.seq,
                isCurrentVersion: v.seq === this.data.artifact.currentSeq,
                viewerId: this.pageData?.user?.id ?? '',
                allowedFiles: v.files
                  .filter((x) => !isRemoteFile(x) && x.mediaType.toLowerCase() === 'text/html')
                  .map((x) => x.path),
                themeChoice: this.htmlReviewTheme,
                ...(transition
                  ? {
                      previousSeq: transition.prevSeq,
                      autoConfirmResetReason: transition.resetReason,
                    }
                  : {}),
              }
            : undefined;
        this.standaloneView = {
          kind: 'html',
          title: this.data.artifact.title,
          path: this.entry.path,
          url: view.url,
          owner,
          artifactId: this.data.artifact.id,
          ...(v ? { seq: v.seq } : {}),
          ...(app ? { app } : {}),
        };
      } else if (this.entry && this.wantsStandaloneFullscreen()) {
        this.openStandaloneHtml(this.entry);
      }
      // The view URL stops working when it expires: say so then, and mint a
      // new one only when the reader asks, so a page in use is not reloaded.
      const left = Date.parse(view.expiresAt) - Date.now();
      // setTimeout fires at once for delays over 2^31-1 ms; views last far
      // less than that, so a longer delay is simply not scheduled.
      if (Number.isFinite(left) && left <= MAX_TIMER_MS) {
        this.viewTimer = setTimeout(
          () => {
            this.viewExpired = true;
            this.teardownArtifactApp('capability_expired');
            this.clearHtmlReviewOverlays();
            this.htmlBridge?.destroy();
            this.htmlBridge = null;
            this.htmlHelperReady = false;
            this.htmlHasVisibleLayout = false;
            if (this.standaloneView?.kind === 'html') {
              this.standaloneOpenGen++;
              this.standaloneView = null;
            }
          },
          Math.max(0, left)
        );
      }
    } catch (err) {
      if (gen !== this.viewGen) return;
      this.viewError = err instanceof Error ? err.message : 'Could not open the view';
    }
  }

  override disconnectedCallback(): void {
    document.removeEventListener('visibilitychange', this.onVisibility);
    document.removeEventListener('fullscreenchange', this.onFullscreenChange);
    this.htmlFullscreen = false;
    window.removeEventListener(ACCOUNT_TEARDOWN_EVENT, this.onAccountTeardown);
    window.removeEventListener(FEATURE_FLAGS_CHANGED_EVENT, this.onFeatureFlagsChanged);
    this.closeLiveSubscription();
    this.cancelLiveSettleTimer();
    this.liveReadinessGen++;
    this.liveReadinessController?.reset();
    this.liveReadiness = null;
    this.standaloneAppState = null;
    this.removeLeaveGuard?.();
    this.removeLeaveGuard = null;
    this.loadGen++;
    this.viewGen++;
    this.draftLoadGen++;
    this.disposeDraftController();
    this.teardownArtifactApp('unmount');
    this.setAppExpanded(false);
    this.teardownHtmlReview();
    this.htmlLinkBridge.detach();
    super.disconnectedCallback();
    this.heartbeat?.stop();
    this.heartbeat = null;
    if (this.viewTimer) clearTimeout(this.viewTimer);
    this.viewTimer = null;
    if (this.previewTimer) clearTimeout(this.previewTimer);
    this.previewTimer = null;
    if (this.mentionSearchTimer) clearTimeout(this.mentionSearchTimer);
    this.mentionSearchTimer = null;
    this.clearHint();
    this.wideQuery?.removeEventListener?.('change', this.onWideChange);
    this.wideQuery = null;
    this.narrowReviewQuery?.removeEventListener?.('change', this.onNarrowReviewChange);
    this.narrowReviewQuery = null;
    this.standaloneQuery?.removeEventListener?.('change', this.onStandaloneChange);
    this.standaloneQuery = null;
    this.stickyObserver?.disconnect();
    this.stickyObserver = null;
    this.stickyObserved = null;
  }

  override updated(changed: PropertyValues<this>): void {
    super.updated(changed);
    this.observeSticky();
    // reviewing and artifactId are private state, so they are not keys of
    // PropertyValues<this>. A new artifactId moves a running heartbeat.
    const c = changed as PropertyValues;
    if (c.has('reviewing') || c.has('artifactId')) this.syncHeartbeat();
    if (
      c.has('refreshing') ||
      c.has('editing') ||
      c.has('reviewing') ||
      c.has('publishOpen') ||
      c.has('htmlReviewArmed') ||
      c.has('htmlTextSelection') ||
      c.has('htmlPanelState') ||
      c.has('appState') ||
      c.has('standaloneAppState') ||
      c.has('liveEnabled') ||
      c.has('pendingLiveReloadSeq') ||
      c.has('data')
    ) {
      this.syncDeferredLiveReloadTimer();
    }
  }

  /**
   * Starts the review heartbeat when Review mode opens and stops it (ending
   * the session on the hub) when it closes, whichever way it closes: Save,
   * Cancel, a reload, or leaving the page. Only while the open-review
   * check is on (ptone/scion#6849); the hub decides the check itself.
   */
  private syncHeartbeat(): void {
    const want =
      this.reviewing && isFeatureEnabled(ARTIFACTS_OPEN_REVIEW_CHECK_FLAG) && !!this.artifactId;
    // A heartbeat for another artifact (the page was reused for a new one
    // while reviewing) ends its session before a new one starts.
    if (this.heartbeat && this.heartbeat.artifactId !== this.artifactId) {
      this.heartbeat.stop();
      this.heartbeat = null;
    }
    if (want && !this.heartbeat) {
      this.heartbeat = new ReviewHeartbeat({
        artifactId: this.artifactId,
        state: () => ({ base: this.data?.version?.seq ?? 0, text: this.reviewText }),
      });
      this.heartbeat.start();
    } else if (!want && this.heartbeat) {
      this.heartbeat.stop();
      this.heartbeat = null;
    }
  }

  /** Measures the sticky review block whenever a new one renders. */
  private observeSticky(): void {
    const block = this.stickyBlock ?? null;
    if (block === this.stickyObserved) return;
    this.stickyObserver?.disconnect();
    this.stickyObserved = block;
    if (!block || typeof ResizeObserver === 'undefined') return;
    this.stickyObserver ??= new ResizeObserver((entries) => {
      const last = entries[entries.length - 1];
      if (last) this.stickyInset = last.target.getBoundingClientRect().height;
    });
    this.stickyObserver.observe(block);
  }

  private async loadVersions(before = 0, gen = this.loadGen): Promise<void> {
    // One call at a time per load: a Load more while pages are still being
    // read would fetch and append the same pages twice.
    if (this.versionsLoading && this.versionsLoadingGen === gen) return;
    this.versionsLoading = true;
    this.versionsLoadingGen = gen;
    try {
      // A page walks ready and discarded versions together, so after a long
      // run of discarded versions it can hold no ready one. Keep reading
      // (a few pages at most) until one arrives, so the version picker and
      // the review state see a ready version.
      let next = before;
      for (let extra = 0; ; extra++) {
        const page = await listVersions(this.artifactId, next);
        if (gen !== this.loadGen) return;
        this.versions = next > 0 ? [...this.versions, ...page.versions] : page.versions;
        for (const x of page.versions) if (x.state === 'ready') this.noteSeq(x.seq);
        const discarded = page.discarded ?? [];
        this.discarded = next > 0 ? [...this.discarded, ...discarded] : discarded;
        this.versionsNext = page.nextBefore ?? 0;
        if (
          page.versions.length > 0 ||
          this.versionsNext <= 0 ||
          extra >= MAX_EXTRA_VERSION_PAGES
        ) {
          break;
        }
        next = this.versionsNext;
      }
      this.resolveNames();
      this.versionsError = null;
    } catch (err) {
      if (gen !== this.loadGen) return;
      this.versionsError = err instanceof Error ? err.message : 'Could not load versions';
    } finally {
      if (this.versionsLoadingGen === gen) this.versionsLoading = false;
    }
  }

  /** Looks up the names of the owner, former owner, and the versions' publishers. */
  private resolveNames(): void {
    const refs: [string, string][] = [];
    const a = this.data?.artifact;
    if (a) {
      refs.push([a.ownerKind, a.ownerRef]);
      if (a.formerOwnerKind && a.formerOwnerRef) {
        refs.push([a.formerOwnerKind, a.formerOwnerRef]);
      }
    }
    for (const v of this.versions) {
      if (v.createdByKind && v.createdByRef) refs.push([v.createdByKind, v.createdByRef]);
    }
    const me = this.pageData?.user?.id;
    for (const [kind, ref] of refs) {
      const key = `${kind}:${ref}`;
      if (this.names.has(key) || (kind === 'user' && ref === me)) continue;
      void principalName(kind, ref).then((name) => {
        if (name && this.isConnected && !this.names.has(key)) {
          this.names = new Map(this.names).set(key, name);
        }
      });
    }
  }

  /** How a principal is shown: "You", "<name> (agent)", a name, or a short id. */
  private label(kind: string, ref: string): string {
    return principalLabel(
      kind,
      ref,
      this.names.get(`${kind}:${ref}`) ?? '',
      this.pageData?.user?.id
    );
  }

  private async copyRef(): Promise<void> {
    const ref = this.data?.artifact.ref;
    if (!ref) return;
    if (await copyToClipboard(ref)) {
      this.copied = true;
      setTimeout(() => (this.copied = false), 1500);
    } else {
      // Clipboard unavailable; the ref stays visible on the page.
      showCopyFailedToast();
    }
  }

  private get homeProject(): string {
    return this.data?.artifact.scopeRef || this.projectId;
  }

  private goToVersion(seq: number): void {
    const current = this.data?.artifact.currentSeq ?? 0;
    navigateTo(
      artifactPagePath(
        { id: this.artifactId, scopeRef: this.homeProject },
        seq === current ? 0 : seq,
        this.origin
      )
    );
  }

  /** The version shown is the current one, so a new version can build on it. */
  private get showsCurrent(): boolean {
    const v = this.data?.version;
    return !!v && v.seq === this.data!.artifact.currentSeq;
  }

  /**
   * The caller may publish new versions (GET's canPublish, the hub's own
   * write decision). Edit, Review and Upload new version all publish a
   * version, so all are hidden without it.
   */
  private get canPublish(): boolean {
    return !!this.data?.canPublish;
  }

  /**
   * The caller may publish reviews only (GET's canReview: a review grant,
   * ptone/scion#4538). It is offered Review, and not Edit or Upload new
   * version.
   */
  private get canReviewOnly(): boolean {
    return !this.canPublish && !!this.data?.canReview;
  }

  /** The entry of the current version is text the page can edit in place. */
  private get entryEditable(): boolean {
    const f = this.entry;
    if (!f || !this.showsCurrent || this.text === null) return false;
    const kind = rendererFor(f.mediaType);
    return (kind === 'markdown' || kind === 'text') && f.size <= MAX_INLINE_TEXT_BYTES;
  }

  /** A deleted owner: the name struck through, and the "(agent)" tag outside it (mock S1, S3). */
  private goneOwner(kind: string, ref: string): TemplateResult {
    const name = this.names.get(`${kind}:${ref}`) || shortId(ref);
    return html`<span class="owner-gone">${name}</span>${kind === 'agent' ? ' (agent)' : ''}`;
  }

  /**
   * Renders the artifact owner in the header metadata strip:
   * - deleted owner: struck-through non-link display (ptone/scion#4529);
   * - live agent owner: robot icon before the agent name, linked to the agent
   *   detail page when ownerRef is present (ptone/scion#10981);
   * - human / other owner: plain principal label.
   */
  private renderOwner(a: Artifact): TemplateResult {
    if (a.ownerDeleted) return this.goneOwner(a.ownerKind, a.ownerRef);
    if (a.ownerKind === 'agent') {
      const ref = (a.ownerRef ?? '').trim();
      const icon = html`<sl-icon
        class="owner-agent-icon"
        name="robot"
        aria-hidden="true"
      ></sl-icon>`;
      if (!ref) {
        return html`<span class="owner-agent-name">${icon}Unknown</span> (agent)`;
      }
      const name = this.names.get(`agent:${a.ownerRef}`) || shortId(ref);
      return html`<a
          class="owner-agent-link"
          href=${`/agents/${encodeURIComponent(ref)}`}
          aria-label=${`${name} (agent)`}
          >${icon}${name}</a
        >${' (agent)'}`;
    }
    return html`${this.label(a.ownerKind, a.ownerRef)}`;
  }

  /** Delete… is offered exactly when the hub reports canRetire. */
  private get canRetire(): boolean {
    return this.data?.canRetire === true;
  }

  /** Transfer… is offered exactly when the hub reports canTransfer. */
  private get canTransfer(): boolean {
    return this.data?.canTransfer === true;
  }

  /** Display label for the artifact's home project. */
  private get currentProjectName(): string {
    const id = this.homeProject.trim();
    if (!id) return '';
    const resolved = this.projectNamed?.id === id ? this.projectNamed : projectLabelNow(id);
    return resolved.label || id;
  }

  /** Formats the former owner in the header's "Transferred from …" meta item. */
  private formerOwnerLabel(kind: string, ref: string): string {
    if (kind === 'agent') {
      const name = this.names.get(`${kind}:${ref}`) || shortId(ref);
      return `agent ${name}`;
    }
    return this.label(kind, ref);
  }

  /**
   * Retention… is offered to a caller who may change the expiry, revoke
   * links and remove grants but is not offered Share: canShare without
   * canManage (a steward).
   */
  private get canRetention(): boolean {
    return !!this.data?.canShare && !this.data?.canManage;
  }

  /**
   * One Manage access button and dialog replace Share and Retention…
   * (experiment web.artifact_manage_access, ptone/scion#7107).
   */
  private get manageAccess(): boolean {
    return isFeatureEnabled(ARTIFACT_MANAGE_ACCESS_FLAG);
  }

  /** The capability flags the Manage access dialog reads. */
  private get accessCaps(): AccessCapabilities {
    return capabilitiesFrom(this.data);
  }

  /**
   * Where a delete returns to: the Artifacts list when the page was opened
   * from it (ptone/scion#6847) or the home project was deleted, the home
   * project's Files section otherwise.
   */
  private get backTargetHref(): string {
    if (this.data?.scopeDeleted || this.origin === 'artifacts') {
      return '/artifacts';
    }
    return `/projects/${encodeURIComponent(this.homeProject)}#files`;
  }

  /** Ancestor breadcrumb trail (Projects / {project} or Artifacts). */
  private parentCrumbs(allowPending: boolean) {
    if (this.data?.scopeDeleted || this.origin === 'artifacts') {
      return [{ label: 'Artifacts', href: '/artifacts' }];
    }
    const id = this.homeProject.trim();
    if (!id) {
      return [projectsRoot()];
    }
    const resolved = this.projectNamed?.id === id ? this.projectNamed : projectLabelNow(id);
    const project: Named = allowPending ? resolved : { id: resolved.id, label: resolved.label };
    return projectTrail(project, 'files');
  }

  /** Loaded breadcrumb trail, adding the version crumb on `/v/:seq`. */
  private headerCrumbs() {
    const a = this.data!.artifact;
    const parent = this.parentCrumbs(true);
    if (this.seq > 0) {
      const latestHref = artifactPagePath(
        { id: this.artifactId || a.id, scopeRef: this.homeProject },
        0,
        this.origin
      );
      return [
        ...parent,
        { label: a.title, href: latestHref, truncate: true },
        current(`Version ${this.seq}`, false),
      ];
    }
    return [...parent, current(a.title)];
  }

  /** After a delete: say so, and go back to where the artifact was listed (mock S8). */
  private onDeleted(deleted: Artifact): void {
    this.deleteOpen = false;
    const target = this.backTargetHref;
    showToast(`Deleted “${deleted.title}”.`, 'success');
    navigateTo(target);
  }

  /** How many versions the artifact has, when every page of them is loaded. */
  private get knownVersionCount(): number | null {
    if (this.versionsNext !== 0 || this.versionsError || this.versions.length === 0) return null;
    return this.versions.length;
  }

  private get canEdit(): boolean {
    return this.canPublish && this.entryEditable;
  }

  /**
   * Review is offered for a markdown entry of the current version, to a
   * caller that may publish or may review only.
   */
  private get canReview(): boolean {
    return (
      (this.canPublish || this.canReviewOnly) &&
      this.entryEditable &&
      !!this.entry &&
      rendererFor(this.entry.mediaType) === 'markdown'
    );
  }

  /** Why Start review is unavailable for the current view, or null when canReview holds. */
  private get reviewUnavailableReason(): string | null {
    if (this.canReview) return null;
    if (!this.canPublish && !this.canReviewOnly) {
      return 'You no longer have permission to review this artifact.';
    }
    if (!this.showsCurrent) {
      return 'Switch to the latest version to start a review.';
    }
    if (!this.entry) {
      return 'File content could not be loaded for review.';
    }
    if (rendererFor(this.entry.mediaType) !== 'markdown') {
      return 'Inline review isn’t supported for this file type (markdown only).';
    }
    if (this.entry.size > MAX_INLINE_TEXT_BYTES) {
      return 'This file is too large for inline review.';
    }
    return 'File content could not be loaded for review.';
  }

  /**
   * The newest version the page has seen (newestSeqSeen): the artifact's
   * current one, or a newer one a version list or another source reported
   * (ptone/scion#6851).
   */
  private get latestSeq(): number {
    return Math.max(this.newestSeqSeen, this.data?.artifact.currentSeq ?? 0);
  }

  /** Notes a version seq the page has seen to exist (see newestSeqSeen). */
  noteSeq(seq: number): void {
    if (seq > this.newestSeqSeen) this.newestSeqSeen = seq;
  }

  /** The artifact's newest version seen is a review (whichever version is shown). */
  private get currentIsReview(): boolean {
    const v = this.data?.version;
    if (!this.data || !v) return false;
    const seq = this.latestSeq;
    if (v.seq === seq) return v.kind === 'review';
    return this.versions.find((x) => x.seq === seq)?.kind === 'review';
  }

  /** The version shown is a review. */
  private get isReview(): boolean {
    return this.data?.version?.kind === 'review';
  }

  /** The current version is a review the owner has not answered yet. */
  private get reviewOnLatestNow(): boolean {
    return this.isReview && this.showsCurrent && this.data!.version!.seq === this.latestSeq;
  }

  /**
   * The text a review must keep outside its marks: the shown version's
   * entry, with its own marks rejected when it is itself a review.
   */
  private get reviewBaseline(): string {
    const text = this.text ?? '';
    return this.isReview ? projectCritic(text, 'clean') : text;
  }

  /** Durable review drafts are on (experiment hub.artifacts_review_drafts). */
  private get reviewDraftsEnabled(): boolean {
    return isFeatureEnabled(ARTIFACTS_REVIEW_DRAFTS_FLAG);
  }

  /** Artifact review requests are on (experiment hub.artifacts_review_requests). */
  private get reviewRequestsEnabled(): boolean {
    return isFeatureEnabled(ARTIFACTS_REVIEW_REQUESTS_FLAG);
  }

  /** Open review request addressed to the signed-in viewer, when the gate is on. */
  private get requestedOfMe(): ReviewRequestInfo | null {
    if (!this.reviewRequestsEnabled) return null;
    return this.data?.reviewState?.requestedOfMe ?? null;
  }

  /** Whether the signed-in viewer has a saved review draft on this artifact. */
  private get hasMyDraft(): boolean {
    if (!this.reviewDraftsEnabled) return false;
    return this.savedDraft !== null || (this.data?.reviewState?.myDraft ?? null) !== null;
  }

  /**
   * Number of open-request reviewers who currently hold a saved draft on this
   * artifact (publishers only, per [D: draft-author-visibility] = (b)).
   */
  private get draftsInProgressCount(): number {
    if (!this.reviewDraftsEnabled || !this.canPublish) return 0;
    return this.data?.reviewState?.draftsInProgress ?? 0;
  }

  private clearMyDraftState(): void {
    this.savedDraft = null;
    if (this.data?.reviewState?.myDraft) {
      this.data = {
        ...this.data,
        reviewState: {
          ...this.data.reviewState,
          myDraft: null,
        },
      };
    }
  }

  /** Whether the viewer may open the Request review dialog on this artifact. */
  private get canRequestReview(): boolean {
    return canRequestArtifactReview(
      this.reviewRequestsEnabled,
      this.canPublish,
      this.data?.artifact.currentSeq,
      this.entry?.mediaType
    );
  }

  /** Loads review requests for the publisher panel (ptone/scion#9307). */
  private async loadReviewRequests(gen = this.loadGen): Promise<void> {
    if (!this.reviewRequestsEnabled || !this.canPublish || !this.artifactId) {
      this.reviewRequests = [];
      this.reviewRequestsError = null;
      return;
    }
    const reqGen = ++this.reviewRequestsGen;
    this.reviewRequestsError = null;
    try {
      const res = await listReviewRequests(this.artifactId);
      if (gen !== this.loadGen || reqGen !== this.reviewRequestsGen) return;
      this.reviewRequests = res.requests;
    } catch (err) {
      if (gen !== this.loadGen || reqGen !== this.reviewRequestsGen) return;
      this.reviewRequestsError =
        err instanceof Error ? err.message : 'Could not load review requests';
    }
  }

  /** Whether the signed-in user may withdraw this open review request (matches hub withdrawAuthority). */
  private canWithdrawRequest(rr: ReviewRequestInfo): boolean {
    if (rr.state !== 'open') return false;
    if (this.data?.canManage || this.data?.canShare) return true;
    const uid = this.pageData?.user?.id ?? '';
    const a = this.data?.artifact;
    if (uid && a && a.ownerKind === 'user' && a.ownerRef === uid) return true;
    if (uid && rr.requester.kind === 'user' && rr.requester.ref === uid) return true;
    return false;
  }

  private async withdrawRequest(rr: ReviewRequestInfo): Promise<void> {
    if (!this.artifactId || this.withdrawingRequestIds.has(rr.id)) return;
    const nextBusy = new Set(this.withdrawingRequestIds);
    nextBusy.add(rr.id);
    this.withdrawingRequestIds = nextBusy;
    this.reviewRequestsError = null;
    try {
      await withdrawReviewRequest(this.artifactId, rr.id);
      if (this.data?.reviewState?.requestedOfMe?.id === rr.id) {
        this.data = {
          ...this.data,
          reviewState: {
            ...this.data.reviewState,
            requestedOfMe: null,
          },
        };
      }
      await this.loadReviewRequests();
    } catch (err) {
      const alreadyClosed =
        err instanceof WithdrawReviewRequestError &&
        (err.status === 404 || err.status === 409 || err.code === 'request_closed');
      if (alreadyClosed) {
        showToast('This review request was already closed.', 'primary');
        await this.loadReviewRequests();
        return;
      }
      this.reviewRequestsError =
        err instanceof Error ? err.message : 'Could not withdraw review request';
    } finally {
      const cleared = new Set(this.withdrawingRequestIds);
      cleared.delete(rr.id);
      this.withdrawingRequestIds = cleared;
    }
  }

  private openDismissRequestDialog = (): void => {
    this.dismissRequestNote = '';
    this.dismissRequestError = null;
    this.dismissRequestBusy = false;
    this.dismissRequestOpen = true;
  };

  private closeDismissRequestDialog(): void {
    if (this.dismissRequestBusy) return;
    this.dismissRequestOpen = false;
    this.dismissRequestError = null;
  }

  private async confirmDismissRequest(): Promise<void> {
    if (!this.artifactId || this.dismissRequestBusy) return;
    if (countRunes(this.dismissRequestNote) > MAX_REVIEW_REQUEST_NOTE_RUNES) return;
    this.dismissRequestBusy = true;
    this.dismissRequestError = null;
    try {
      await dismissReviewRequest(this.artifactId, this.dismissRequestNote.trim() || undefined);
      this.dismissRequestOpen = false;
      this.dismissRequestNote = '';
      if (this.data) {
        this.data = {
          ...this.data,
          reviewState: {
            ...(this.data.reviewState ?? { requestedOfMe: null }),
            requestedOfMe: null,
          },
        };
      }
      if (this.canPublish) void this.loadReviewRequests();
    } catch (err) {
      const alreadyClosed =
        err instanceof DismissReviewRequestError &&
        (err.status === 404 || err.status === 409 || err.code === 'request_closed');
      if (alreadyClosed) {
        this.dismissRequestOpen = false;
        this.dismissRequestNote = '';
        this.dismissRequestError = null;
        if (this.data) {
          this.data = {
            ...this.data,
            reviewState: {
              ...(this.data.reviewState ?? { requestedOfMe: null }),
              requestedOfMe: null,
            },
          };
        }
        this.reviewNotice = 'This review request was already closed.';
        this.reviewNoticeVariant = 'primary';
        if (this.canPublish) void this.loadReviewRequests();
        return;
      }
      this.dismissRequestError =
        err instanceof Error ? err.message : 'Could not dismiss review request';
    } finally {
      this.dismissRequestBusy = false;
    }
  }

  private disposeDraftController(): void {
    this.draftController?.dispose();
    this.draftController = null;
    this.draftSnapshot = null;
  }

  private onAccountTeardown = (): void => {
    clearAllAutoConfirmStorage();
    clearAllLiveRefreshStorage();
    this.closeLiveSubscription();
    this.cancelLiveSettleTimer();
    this.liveEnabled = false;
    this.liveRevoked = false;
    this.liveReconnectAttempt = 0;
    this.pendingLiveReloadSeq = 0;
    this.pendingAppVersionTransition = null;
    this.standaloneAppState = null;
    this.draftLoadGen++;
    this.disposeDraftController();
    this.teardownArtifactApp('identity_change');
    this.setAppExpanded(false);
    this.teardownHtmlReview();
    this.clearPreviewTimer();
    this.releaseChoice();
    this.reviewing = false;
    this.reviewText = '';
    this.reviewNote = '';
    this.discardedReview = null;
    this.carriedReview = null;
    this.savedDraft = null;
    this.draftCancelOpen = false;
    this.draftDiscardTarget = null;
    this.draftDiscardConflict = false;
    this.draftAbandonOpen = false;
    this.draftAbandonBusy = false;
    this.draftAbandonConflict = false;
    this.draftAbandonError = null;
    this.staleDraft = null;
    this.staleReviewError = false;
    this.requestReviewOpen = false;
    this.reviewRequestsGen++;
    this.reviewRequests = [];
    this.reviewRequestsError = null;
    this.withdrawingRequestIds = new Set();
    this.dismissRequestOpen = false;
    this.dismissRequestNote = '';
    this.dismissRequestError = null;
  };

  private onLeaveGuard(): boolean {
    if (this.reviewing && this.reviewDraftsEnabled && this.draftController?.hasUnsavedChanges) {
      this.draftCancelOpen = true;
      return false;
    }
    if (this.htmlReviewOpen) {
      const panel = this.shadowRoot?.querySelector(
        'scion-html-review-panel'
      ) as HTMLReviewPanelElement | null;
      if (panel?.hasPendingWork) {
        if (this.isNarrowHtmlReviewViewport() && !this.htmlMobileRailOpen) {
          this.openHtmlMobileRail();
        }
        void panel.requestLeave('navigate');
        return false;
      }
    }
    return true;
  }

  private startReview = (): void => {
    if (this.reviewDraftsEnabled) {
      void this.startReviewWithDraft();
      return;
    }
    this.enterReviewSession({
      body: lfText(this.text),
      note: '',
      rev: 0,
      savedAt: null,
      carried: null,
    });
  };

  private async startReviewWithDraft(): Promise<void> {
    if (this.reviewLoadingDraft) return;
    if (!this.artifactId) return;
    const gen = ++this.draftLoadGen;
    this.reviewLoadingDraft = true;
    this.staleDraft = null;
    this.staleDraftError = null;
    try {
      const res = await getReviewDraft(this.artifactId);
      if (gen !== this.draftLoadGen) return;
      this.noteSeq(res.currentSeq);
      this.savedDraft = res.draft;
      const draft = res.draft;
      if (draft && draft.base < res.currentSeq) {
        this.staleDraft = { draft, currentSeq: res.currentSeq };
        return;
      }
      // If the page is currently showing an older version (e.g. Resume clicked
      // from History while viewing a prior version), load the current version first.
      if (!this.showsCurrent || this.data?.version?.seq !== res.currentSeq || this.text === null) {
        this.seq = 0;
        await this.load();
        if (gen !== this.draftLoadGen) return;
      }
      if (!this.data?.version || !this.canReview) return;
      if (draft && draft.base === this.data.version.seq) {
        this.enterReviewSession({
          body: draft.body,
          note: draft.note,
          rev: draft.rev,
          savedAt: draft.savedAt,
          carried: draft.carried,
          carriedEntry: draft.entry,
          carriedPersisted: draft.carried !== null,
        });
        return;
      }
      this.enterReviewSession({
        body: lfText(this.text),
        note: '',
        rev: 0,
        savedAt: null,
        carried: null,
      });
    } catch {
      if (gen !== this.draftLoadGen || !this.data?.version || !this.canReview) return;
      // Do not block reviewing if GET fails; a subsequent PUT will surface any 409 safely.
      this.enterReviewSession({
        body: lfText(this.text),
        note: '',
        rev: 0,
        savedAt: null,
        carried: null,
      });
    } finally {
      if (gen === this.draftLoadGen) this.reviewLoadingDraft = false;
    }
  }

  private enterReviewSession(init: {
    body: string;
    note: string;
    rev: number;
    savedAt: string | null;
    carried: CarriedReviewDraft | null;
    carriedEntry?: string;
    carriedPersisted?: boolean;
  }): void {
    this.disposeDraftController();
    this.reviewText = init.body;
    this.reviewHint = null;
    this.reviewNotice = null;
    this.reviewNoticeVariant = 'warning';
    this.discardedReview = null;
    this.staleReviewError = false;
    const v = this.data?.version;
    this.carriedReview = init.carried
      ? {
          base: init.carried.base,
          body: init.carried.body,
          entry: init.carriedEntry ?? v?.entryPath ?? '',
        }
      : null;
    this.reviewNote = init.note;
    this.reviewError = null;
    this.draftCancelOpen = false;
    this.staleDraft = null;
    this.reviewing = true;
    this.reviewBaseSeq = v?.seq ?? null;
    if (this.reviewDraftsEnabled && v && this.artifactId) {
      this.draftController = new ReviewDraftController({
        artifactId: this.artifactId,
        base: v.seq,
        entry: v.entryPath,
        initialBody: init.body,
        initialNote: init.note,
        initialRev: init.rev,
        initialSavedAt: init.savedAt,
        carried: init.carried,
        ...(init.carriedPersisted !== undefined ? { carriedPersisted: init.carriedPersisted } : {}),
        readState: () => ({ body: this.reviewText, note: this.reviewNote }),
        onChange: (snap) => {
          this.draftSnapshot = snap;
          if (snap.status === 'saved' && snap.rev > 0 && snap.savedAt && this.draftController) {
            const ack = this.draftController.lastAcknowledged;
            this.savedDraft = {
              rev: snap.rev,
              base: this.draftController.currentBase,
              entry: this.draftController.currentEntry,
              body: ack.body,
              note: ack.note,
              carried: this.draftController.currentCarried,
              savedAt: snap.savedAt,
              createdAt: this.savedDraft?.createdAt ?? snap.savedAt,
            };
          }
        },
      });
      this.draftSnapshot = this.draftController.getSnapshot();
    }
    this.clearHint();
    this.reviewView = storedReviewView();
    this.reviewSize = null;
    this.largeConfirmed = false;
    this.releaseChoice();
    void this.sizeReview(this.reviewText, ++this.reviewRuns);
  }

  /**
   * Works out the size class of the text under review, then opens the
   * remembered view: a large document opens in the Source view with a
   * notice, and a too large one cannot use the graphical view. The view
   * this picks is not stored, so the reviewer's own choice stays for other
   * documents.
   */
  private async sizeReview(text: string, run: number): Promise<void> {
    const size = await reviewSize(text);
    if (run !== this.reviewRuns || !this.reviewing) return;
    this.setReviewSize(size, text);
    if (size === 'too-large') {
      this.reviewView = 'source';
      this.showHint('too-large');
    } else if (size === 'large' && this.reviewView === 'graphical') {
      this.reviewView = 'source';
      this.showHint('large');
    }
    if (this.reviewView === 'graphical') void this.ensureEditor();
  }

  /**
   * A view chosen with the toggle. The graphical view is sized by the text
   * as it is now (Source view edits can make it larger): a large document
   * opens after a confirmation (once per review), and a too large one does
   * not open at all.
   */
  private chooseReviewView(next: ReviewView): void {
    if (next !== 'graphical') {
      this.setReviewView(next);
      return;
    }
    // Not while the text is still being sized (a review starting or
    // restarting), and one choice at a time: another click while one is
    // sized or confirmed does nothing (no second confirmation).
    if (this.reviewSize === null || this.choosingGraphical) return;
    const token = ++this.choiceToken;
    this.choosingGraphical = true;
    void this.chooseGraphical().finally(() => {
      if (token === this.choiceToken) this.choosingGraphical = false;
    });
  }

  /** Ends any choice of the graphical view still pending (Cancel, a new or restarted review). */
  private releaseChoice(): void {
    this.choiceToken++;
    this.choosingGraphical = false;
  }

  /** Records the size class of text, and whether a too-large one came from its blocks. */
  private setReviewSize(size: ReviewSize, text: string): void {
    this.reviewSize = size;
    this.tooLargeByBlocks =
      size === 'too-large' && new TextEncoder().encode(text).length <= MAX_GRAPHICAL_BYTES;
  }

  /** chooseReviewView('graphical'), sized by the current text. */
  private async chooseGraphical(): Promise<void> {
    const run = this.reviewRuns;
    for (;;) {
      const text = this.reviewText;
      // Bytes first, without waiting: over the ceiling nothing else matters.
      if (new TextEncoder().encode(text).length > MAX_GRAPHICAL_BYTES) {
        this.setReviewSize('too-large', text);
        this.showHint('too-large');
        return;
      }
      const size = await reviewSize(text);
      if (run !== this.reviewRuns || !this.reviewing) return;
      // Edited while it was being sized: size the text as it is now.
      if (this.reviewText !== text) continue;
      this.setReviewSize(size, text);
      if (size === 'too-large') {
        this.showHint('too-large');
        return;
      }
      if (size === 'large' && !this.largeConfirmed) {
        const ok = await showConfirm(LARGE_REVIEW_CONFIRM, {
          title: 'Large document',
          confirmText: 'Open graphical view',
          variant: 'primary',
        });
        if (!ok || run !== this.reviewRuns || !this.reviewing) return;
        // Edited while the question was open: size it again.
        if (this.reviewText !== text) continue;
        this.largeConfirmed = true;
      }
      this.setReviewView('graphical');
      return;
    }
  }

  /**
   * After a pause in typing in the Source view: the toggle follows the
   * byte ceiling (disabled over it). Bytes only, so typing in a large
   * document does not wait for a block count; blocks are counted when the
   * graphical view is chosen. A too-large size that came from the block
   * count is kept until the blocks are counted again, here: the toggle is
   * disabled, so this is the only place that can find the text smaller.
   * The view and the hints are left as they are.
   */
  private refreshReviewSize(text: string): void {
    const bytes = new TextEncoder().encode(text).length;
    if (bytes > MAX_GRAPHICAL_BYTES) {
      this.setReviewSize('too-large', text);
    } else if (this.reviewSize === 'too-large' && this.tooLargeByBlocks) {
      const run = this.reviewRuns;
      void reviewSize(text).then((size) => {
        if (run !== this.reviewRuns || !this.reviewing || this.reviewText !== text) return;
        this.setReviewSize(size, text);
      });
    } else if (this.reviewSize === 'too-large') {
      this.setReviewSize(bytes > LARGE_REVIEW_BYTES ? 'large' : 'normal', text);
    }
  }

  /** Artifact review @mentions are on (experiment hub.artifacts_review_mentions). */
  private get reviewMentionsEnabled(): boolean {
    return isFeatureEnabled(ARTIFACTS_REVIEW_MENTIONS_FLAG);
  }

  /** Whether @mention autocomplete should load candidates for the active review format. */
  private get activeReviewMentionsEnabled(): boolean {
    if (this.htmlReviewOpen) {
      return this.canPublish || this.canReviewOnly;
    }
    return this.reviewMentionsEnabled;
  }

  /** Preloads readable agents and recent hub users for @mention autocomplete. */
  private async ensureMentionRoster(): Promise<void> {
    if (!this.activeReviewMentionsEnabled || this.mentionRosterLoaded) return;
    this.mentionRosterLoaded = true;
    const toMember = (u: DirectoryUser): MentionMember => ({
      id: u.id,
      name: u.displayName || u.email || u.id,
      email: u.email ?? '',
      ...(u.avatarUrl ? { avatarUrl: u.avatarUrl } : {}),
      kind: 'user',
    });
    const activeOrInvited = (u: DirectoryUser): boolean =>
      !u.status || u.status === 'active' || u.status === 'invited';

    const agentUrl = this.projectId
      ? `/api/v1/projects/${encodeURIComponent(this.projectId)}/agents`
      : '/api/v1/agents';
    const [agentsRes, recentRes] = await Promise.allSettled([
      apiFetch(agentUrl).then(async (res) => {
        if (!res.ok) return [] as Agent[];
        const body = (await res.json()) as { agents?: Agent[] } | Agent[];
        return Array.isArray(body) ? body : (body.agents ?? []);
      }),
      loadRecentUsers(),
    ]);
    if (agentsRes.status === 'fulfilled') {
      this.mentionAgents = agentsRes.value;
    }
    if (recentRes.status === 'fulfilled' && recentRes.value) {
      this.mentionMembers = recentRes.value.users.filter(activeOrInvited).map(toMember);
    }
  }

  private onMentionSearch(query: string): void {
    if (!this.activeReviewMentionsEnabled) return;
    const q = query.trim();
    if (!q) return;
    if (this.mentionSearchTimer !== null) {
      clearTimeout(this.mentionSearchTimer);
    }
    this.mentionSearchTimer = setTimeout(() => {
      this.mentionSearchTimer = null;
      void searchUsers(q, { limit: 10 })
        .then((users) => {
          const existing = new Map(this.mentionMembers.map((m) => [m.id, m]));
          let changed = false;
          for (const u of users) {
            if (u.status && u.status !== 'active' && u.status !== 'invited') continue;
            if (!existing.has(u.id)) {
              existing.set(u.id, {
                id: u.id,
                name: u.displayName || u.email || u.id,
                email: u.email ?? '',
                ...(u.avatarUrl ? { avatarUrl: u.avatarUrl } : {}),
                kind: 'user',
              });
              changed = true;
            }
          }
          if (changed) {
            this.mentionMembers = Array.from(existing.values());
          }
        })
        .catch(() => {
          // Best-effort supplement; preloaded recent users remain available.
        });
    }, 200);
  }

  /** Loads the editor chunk; on failure, falls back to the source view. */
  private async ensureEditor(): Promise<void> {
    if (this.reviewMentionsEnabled) {
      void this.ensureMentionRoster();
    }
    if (this.editorLoad === 'ready') return;
    this.editorLoad = 'loading';
    try {
      await loadReviewEditor();
      this.editorLoad = 'ready';
    } catch (err) {
      console.error('Failed to load the review editor:', err);
      this.editorFailed();
    }
  }

  private editorFailed(): void {
    this.editorLoad = 'failed';
    this.reviewView = 'source';
    this.showHint('load-failed');
  }

  private showHint(hint: ReviewHint): void {
    this.clearHint();
    this.graphicalHint = hint;
    this.hintTimer = setTimeout(() => {
      this.hintTimer = null;
      this.graphicalHint = null;
    }, REVIEW_HINT_MS);
  }

  private clearHint(): void {
    if (this.hintTimer) clearTimeout(this.hintTimer);
    this.hintTimer = null;
    this.graphicalHint = null;
  }

  /**
   * Takes the graphical editor's current text into reviewText. Returns
   * false (and shows the hint) when the editor cannot write its document,
   * so the caller stops and leaves the older text unused.
   */
  private takeGraphicalText(): boolean {
    const ed = this.graphicalEditor;
    if (!ed) return true;
    const t = ed.flush();
    if (t === null) {
      // While an input method composition runs, its text is not written yet.
      this.showHint(ed.isComposing() ? 'composing' : 'generic');
      return false;
    }
    this.reviewText = t;
    return true;
  }

  /** Switches between the graphical and source views, remembering the choice. */
  private setReviewView(next: ReviewView): void {
    if (next === this.reviewView) return;
    if (next === 'source') {
      if (!this.takeGraphicalText()) return;
    } else {
      void this.ensureEditor();
    }
    if (this.graphicalHint !== 'load-failed' || next === 'graphical') this.clearHint();
    this.reviewView = next;
    storeReviewView(next);
  }

  /** Ctrl+Alt+M (and Cmd+Alt+M) comments in the source view too. */
  private onReviewKeydown = (e: KeyboardEvent): void => {
    if (this.reviewView !== 'source') return;
    if (!(e.ctrlKey || e.metaKey) || !e.altKey || e.code !== 'KeyM') return;
    e.preventDefault();
    this.applyTool('comment');
  };

  private applyTool(tool: CriticTool): void {
    const editor = this.reviewEditor;
    const sel = editor?.getSelection();
    if (!editor || !sel) return;
    // Selection offsets are into the editor's content: check against it.
    const blocked = criticToolBlocked(tool, sel, editor.getContent());
    if (blocked) {
      this.reviewHint = blocked;
      return;
    }
    const edit = criticToolEdit(tool, sel);
    if (!edit) return;
    editor.replaceRange(edit.from, edit.to, edit.insert, edit.selectFrom, edit.selectTo);
  }

  private async saveDraftNow(): Promise<void> {
    if (!this.draftController) return;
    if (this.reviewView === 'graphical' && !this.takeGraphicalText()) return;
    this.draftController.notifyChange();
    await this.draftController.saveNow();
  }

  @query('scion-review-submit-dialog') private reviewSubmitDialog?: ScionReviewSubmitDialog;

  private async saveReview(): Promise<void> {
    const v = this.data?.version;
    const f = this.entry;
    if (!v || !f) return;
    if (this.reviewView === 'graphical' && !this.takeGraphicalText()) return;
    this.reviewBusy = true;
    this.reviewError = null;
    const draftCtrl = this.reviewDraftsEnabled ? this.draftController : null;
    try {
      if (draftCtrl) {
        await draftCtrl.quiesce();
        if (!this.isConnected || !this.reviewing || this.draftController !== draftCtrl) return;
      }

      let submitGrants: FinalizeGrant[] | undefined;
      let suppressMentionNotifications = false;
      if (this.reviewMentionsEnabled) {
        const newComments = diffNewCriticComments(this.text ?? '', this.reviewText);
        const codeSpanMentions = isFeatureEnabled(CODE_SPAN_MENTIONS_FLAG);
        const seenHandles = new Set<string>();
        const handles: string[] = [];
        for (const comment of newComments) {
          for (const token of extractProseMentionTokens(comment, { codeSpanMentions })) {
            const lower = token.toLowerCase();
            if (!seenHandles.has(lower)) {
              seenHandles.add(lower);
              handles.push(token);
            }
          }
        }
        if (handles.length > 0) {
          const check = await checkArtifactMentions(this.artifactId, {
            handles: handles.slice(0, 50),
          });
          if (check.recipients.length > 0 || check.unresolved.length > 0) {
            const dialog = this.reviewSubmitDialog;
            if (dialog) {
              const choice = await dialog.prompt(check);
              if (!choice) {
                if (draftCtrl && this.draftController === draftCtrl) {
                  draftCtrl.resumeFromQuiesce();
                }
                return;
              }
              if (choice.grants.length > 0) submitGrants = choice.grants;
              suppressMentionNotifications = choice.suppressMentionNotifications;
            }
          }
        }
      }

      const files: PublishFile[] = v.files
        .filter((x) => !isRemoteFile(x))
        .map((x) =>
          x.path === f.path
            ? { path: x.path, data: new Blob([this.reviewText], { type: f.mediaType }) }
            : { path: x.path, size: x.size, sha256: x.sha256 }
        );
      const baseReq = {
        artifactId: this.artifactId,
        kind: 'review' as const,
        base: v.seq,
        entry: v.entryPath,
        note: this.reviewNote.trim() || undefined,
        files,
        resume: this.reviewPending,
        grants: submitGrants,
        suppressMentionNotifications,
      };
      const offerWake = this.data?.artifact.ownerKind === 'agent';
      let finalized: ArtifactResponse;
      try {
        finalized = await publishFiles({ ...baseReq, offerWake });
      } catch (err) {
        if (!(err instanceof ReviewWakeOfferError)) throw err;
        this.reviewPending = err.pending;
        const choice = await confirmReviewWake(err.offer);
        if (choice === 'cancel') {
          if (draftCtrl && this.draftController === draftCtrl) {
            draftCtrl.resumeFromQuiesce();
          }
          return;
        }
        finalized = await publishFiles({
          ...baseReq,
          resume: err.pending,
          offerWake: false,
          wake: choice === 'wake',
        });
      }
      let nextNotice: string | null = null;
      let nextVariant: 'primary' | 'warning' = 'warning';
      if (finalized.reviewDelivery) {
        const d = reviewDeliveryNotice(finalized.reviewDelivery);
        nextNotice = d.message;
        nextVariant = d.variant;
      }
      if (draftCtrl && this.draftController === draftCtrl) {
        const delResult = await draftCtrl.deleteAfterSubmit();
        this.disposeDraftController();
        if (delResult === 'deleted') {
          this.savedDraft = null;
        } else if (delResult === 'conflict') {
          const conflictMsg =
            'Your review was saved. A newer draft from another device or tab was kept.';
          nextNotice = nextNotice ? `${nextNotice} ${conflictMsg}` : conflictMsg;
          nextVariant = 'warning';
        }
      }
      if (nextNotice) {
        this.reviewNotice = nextNotice;
        this.reviewNoticeVariant = nextVariant;
      }
      // Fulfilment is server-side in FinalizeVersion (which does not return
      // reviewState); clear the reviewer banner immediately before
      // showCurrentVersion() refetches the artifact without a page reload.
      if (this.data?.reviewState?.requestedOfMe) {
        this.data = {
          ...this.data,
          reviewState: {
            ...this.data.reviewState,
            requestedOfMe: null,
          },
        };
      }
      this.reviewPending = null;
      this.reviewing = false;
      this.carriedReview = null;
      this.staleReviewError = false;
      if (this.isConnected) {
        this.showCurrentVersion();
      }
    } catch (err) {
      if (draftCtrl && this.draftController === draftCtrl) {
        draftCtrl.resumeFromQuiesce();
      }
      if (this.reviewDraftsEnabled && err instanceof PublishError && err.code === 'stale_review') {
        // Keep the buffer, draft rev, and beforeunload guard intact without
        // sending DELETE (design-delta §2.1 & §6 A3).
        this.reviewPending = null;
        this.staleReviewError = true;
        this.reviewError =
          'Your review was not saved: a newer version was published, or is being published. Your draft and edits are kept intact.';
        return;
      }
      this.reviewError = publishErrorMessage(err);
      this.reviewPending = err instanceof PublishError ? err.pending : null;
      if (err instanceof PublishError && err.code === 'stale_review') {
        // The review was discarded. Restart it from the current version's
        // text (keeping the old buffer would let a save drop marks that
        // others added meanwhile); the discarded text stays readable.
        this.reviewPending = null;
        void this.reloadForReview(this.reviewText);
      }
    } finally {
      this.reviewBusy = false;
    }
  }

  /**
   * Reloads the artifact after a stale review and restarts Review mode on
   * the current version, keeping discarded (the reviewer's text) read-only.
   * When the current version cannot be reviewed here, Review mode closes
   * with a notice.
   */
  private async reloadForReview(discarded: string): Promise<void> {
    this.seq = 0;
    this.versions = [];
    this.discarded = [];
    this.expandedGaps = new Set();
    this.versionsNext = 0;
    this.clearPreviewTimer();
    // A size or confirmation still pending is for the text being
    // discarded: drop it, and keep the graphical editor hidden until the
    // reloaded text is sized.
    this.reviewRuns++;
    this.reviewSize = null;
    this.releaseChoice();
    await this.load();
    if (!this.reviewing) return;
    // discarded is the buffer of the review just refused. After a second
    // stale review it replaces the first: it holds the reviewer's latest
    // work, which already started from the text of the earlier one.
    // A failed reload leaves no text, so canReview is false then too.
    if (!this.canReview) {
      this.reviewing = false;
      this.reviewNotice = this.staleReviewNotice();
      this.reviewNoticeVariant = 'warning';
      this.discardedReview = discarded;
      return;
    }
    this.reviewText = lfText(this.text);
    this.discardedReview = discarded;
    // The review restarted on the current version: the heartbeat follows.
    this.heartbeat?.rebase();
    // The current version may be larger: size it as a new review does.
    this.reviewSize = null;
    this.largeConfirmed = false;
    void this.sizeReview(this.reviewText, ++this.reviewRuns);
  }

  /**
   * The notice when Review mode closes after a stale review because the
   * reloaded current version cannot be reviewed here: it could not be
   * loaded, the caller may no longer publish versions, or it is not a
   * markdown entry the page can review.
   */
  private staleReviewNotice(): string {
    if (this.error || this.notFound) {
      return 'Your review was not saved and the current version could not be loaded; your text is below.';
    }
    if (!this.canPublish && !this.canReviewOnly) {
      return 'Your review was not saved: you can no longer publish versions of this artifact. Your text is below.';
    }
    return 'Your review was not saved: a newer version was published, and it cannot be reviewed here. Your text is below.';
  }

  private clearPreviewTimer(): void {
    if (this.previewTimer) clearTimeout(this.previewTimer);
    this.previewTimer = null;
  }

  /** Leaves Review mode immediately (keeps any saved hub draft untouched). */
  private closeReviewMode(): void {
    this.clearPreviewTimer();
    this.releaseChoice();
    this.disposeDraftController();
    this.draftCancelOpen = false;
    this.draftAbandonOpen = false;
    this.draftAbandonBusy = false;
    this.draftAbandonConflict = false;
    this.draftAbandonError = null;
    this.reviewing = false;
    this.discardedReview = null;
    this.carriedReview = null;
    this.staleReviewError = false;
  }

  /** Leaves Review mode without submitting; asks when there are unsaved draft changes. */
  private cancelReview = (): void => {
    if (!this.reviewDraftsEnabled || !this.draftController) {
      this.closeReviewMode();
      return;
    }
    if (this.reviewView === 'graphical' && !this.takeGraphicalText()) return;
    if (this.draftController.hasUnsavedChanges) {
      this.draftCancelOpen = true;
      return;
    }
    this.closeReviewMode();
  };

  private async cancelSaveAndClose(): Promise<void> {
    if (!this.draftController) {
      this.closeReviewMode();
      return;
    }
    this.draftCancelBusy = true;
    try {
      const ok = await this.draftController.saveNow();
      this.draftCancelOpen = false;
      if (ok) this.closeReviewMode();
    } finally {
      this.draftCancelBusy = false;
    }
  }

  private cancelDiscardChanges = (): void => {
    // Reverts unacknowledged edits and closes Review mode without deleting
    // any previously saved draft on the hub (design-delta §2.1).
    if (this.draftController) {
      const ack = this.draftController.lastAcknowledged;
      this.reviewText = ack.body;
      this.reviewNote = ack.note;
    }
    this.closeReviewMode();
  };

  private async resolveConflictKeep(): Promise<void> {
    if (!this.draftController || this.draftConflictBusy) return;
    this.draftConflictBusy = true;
    try {
      await this.draftController.resolveConflictKeep();
    } finally {
      this.draftConflictBusy = false;
    }
  }

  private async resolveConflictLoad(): Promise<void> {
    if (!this.draftController || this.draftConflictBusy) return;
    this.draftConflictBusy = true;
    try {
      const loaded = await this.draftController.resolveConflictLoad();
      if (loaded) {
        this.reviewText = loaded.body;
        this.reviewNote = loaded.note;
        this.reviewBaseSeq = loaded.base;
        this.carriedReview = loaded.carried
          ? { base: loaded.carried.base, body: loaded.carried.body, entry: loaded.entry }
          : null;
        this.savedDraft = loaded;
        this.refreshReviewSize(loaded.body);
      }
    } catch (err) {
      showToast(
        `Could not load the newer draft: ${err instanceof Error ? err.message : 'request failed'}`,
        'danger'
      );
    } finally {
      this.draftConflictBusy = false;
    }
  }

  private downloadCurrentReview = (): void => {
    const v = this.data?.version;
    if (!v) return;
    if (this.reviewView === 'graphical') {
      const ed = this.graphicalEditor;
      const flushed = ed?.flush();
      if (flushed !== null && flushed !== undefined) this.reviewText = flushed;
    }
    downloadTextFile(safeReviewDownloadName(v.entryPath, v.seq), this.reviewText);
  };

  private draftChipTooltip(d: ReviewDraft): string {
    const formatted = formatDraftTime(d.savedAt);
    return formatted ? `Your saved review draft, saved ${formatted}` : 'Your saved review draft';
  }

  private openAbandonReviewDialog = (): void => {
    if (this.reviewBusy || this.draftAbandonOpen) return;
    this.draftAbandonError = null;
    this.draftAbandonConflict = false;
    this.draftAbandonOpen = true;
  };

  private closeAbandonReviewDialog(): void {
    this.draftAbandonOpen = false;
    this.draftAbandonConflict = false;
    this.draftAbandonError = null;
    this.draftController?.resumeFromQuiesce();
  }

  private async confirmAbandonReview(): Promise<void> {
    if (!this.draftAbandonOpen || this.draftAbandonBusy || this.draftAbandonConflict) return;
    this.draftAbandonBusy = true;
    this.draftAbandonError = null;
    const draftCtrl = this.draftController;
    const abandonGen = this.draftLoadGen;
    try {
      if (draftCtrl) {
        await draftCtrl.quiesce();
        if (
          !this.reviewing ||
          this.draftController !== draftCtrl ||
          this.draftLoadGen !== abandonGen
        ) {
          return;
        }
      }
      const rev = draftCtrl ? draftCtrl.currentRev : (this.savedDraft?.rev ?? 0);
      if (rev > 0) {
        await deleteReviewDraft(this.artifactId, { rev });
        if (!this.reviewing || this.draftLoadGen !== abandonGen) return;
        this.clearMyDraftState();
      }
      this.closeReviewMode();
    } catch (err) {
      if (!this.reviewing || this.draftLoadGen !== abandonGen) return;
      if (err instanceof DraftConflictError) {
        this.draftAbandonConflict = true;
        this.draftAbandonError =
          'This draft was updated on another device or tab. Close this dialog to choose whether to load the newer draft or keep yours before abandoning.';
        draftCtrl?.noteConflict(err);
        void this.loadSavedDraft(this.loadGen);
      } else {
        this.draftAbandonError =
          err instanceof Error ? err.message : 'Could not abandon the review';
      }
    } finally {
      this.draftAbandonBusy = false;
    }
  }

  private openDiscardDraftDialog(): void {
    if (!this.savedDraft) return;
    this.draftDiscardError = null;
    this.draftDiscardConflict = false;
    this.draftDiscardTarget = { base: this.savedDraft.base, rev: this.savedDraft.rev };
  }

  private closeDiscardDraftDialog(): void {
    this.draftDiscardTarget = null;
    this.draftDiscardConflict = false;
    this.draftDiscardError = null;
  }

  private async confirmDiscardDraft(): Promise<void> {
    const target = this.draftDiscardTarget;
    if (!target || this.draftDiscardBusy || this.draftDiscardConflict) return;
    this.draftDiscardBusy = true;
    this.draftDiscardError = null;
    try {
      await deleteReviewDraft(this.artifactId, { rev: target.rev });
      this.clearMyDraftState();
      this.closeDiscardDraftDialog();
    } catch (err) {
      if (err instanceof DraftConflictError) {
        this.draftDiscardConflict = true;
        this.draftDiscardError =
          'This draft was updated on another device or tab. Close this dialog and review the latest draft before discarding.';
        void this.loadSavedDraft(this.loadGen);
      } else {
        this.draftDiscardError =
          err instanceof Error ? err.message : 'Could not discard the saved draft';
      }
    } finally {
      this.draftDiscardBusy = false;
    }
  }

  /**
   * Moves a stale-base saved draft to the current version (v3 §7.4):
   * restarts Review mode on the current version's text with the earlier
   * review text kept read-only as `carried`. Nothing is written to the hub
   * until the reviewer edits the new review, so abandoning the move loses
   * nothing.
   */
  private async moveStaleDraftToCurrent(): Promise<void> {
    const stale = this.staleDraft;
    if (!stale || this.staleDraftBusy) return;
    this.staleDraftBusy = true;
    this.staleDraftError = null;
    try {
      if (
        !this.showsCurrent ||
        this.data?.version?.seq !== stale.currentSeq ||
        this.text === null
      ) {
        this.seq = 0;
        await this.load();
      }
      this.staleDraft = null;
      if (!this.canReview || !this.data?.version) {
        this.reviewNotice = this.staleReviewNotice();
        this.reviewNoticeVariant = 'warning';
        this.carriedReview = {
          base: stale.draft.base,
          body: stale.draft.body,
          entry: stale.draft.entry,
        };
        return;
      }
      this.enterReviewSession({
        body: lfText(this.text),
        note: stale.draft.note,
        rev: stale.draft.rev,
        savedAt: null,
        carried: { base: stale.draft.base, body: stale.draft.body },
        carriedEntry: stale.draft.entry,
        carriedPersisted: false,
      });
    } catch (err) {
      this.staleDraftError =
        err instanceof Error ? err.message : 'Could not load the current version';
    } finally {
      this.staleDraftBusy = false;
    }
  }

  /**
   * Moves an active review whose submit was refused with `stale_review` onto
   * the current version while keeping the reviewer's earlier text read-only.
   * Persists any pending edits on the old base first so abandoning the moved
   * session cannot silently drop unsaved work.
   */
  private async moveCurrentReviewToLatest(): Promise<void> {
    const v = this.data?.version;
    if (!v || this.reviewBusy) return;
    if (this.reviewView === 'graphical' && !this.takeGraphicalText()) return;
    const oldBase = v.seq;
    const oldEntry = v.entryPath;
    const draftCtrl = this.draftController;
    this.reviewBusy = true;
    try {
      if (draftCtrl) {
        draftCtrl.notifyChange();
        const saved = await draftCtrl.saveNow();
        if (!this.reviewing || this.draftController !== draftCtrl) return;
        if (!saved || draftCtrl.isDirty) {
          this.reviewError =
            'Could not save your pending edits to your draft before moving. Save or download your review before moving to the current version.';
          return;
        }
      }
      const oldBody = this.reviewText;
      const oldNote = this.reviewNote;
      const oldRev = draftCtrl?.currentRev ?? this.savedDraft?.rev ?? 0;
      const draftGen = this.draftLoadGen;
      this.seq = 0;
      await this.load();
      if (!this.reviewing || draftGen !== this.draftLoadGen) return;
      if (!this.canReview || !this.data?.version) {
        this.closeReviewMode();
        this.reviewNotice = this.staleReviewNotice();
        this.reviewNoticeVariant = 'warning';
        this.carriedReview = { base: oldBase, body: oldBody, entry: oldEntry };
        return;
      }
      this.enterReviewSession({
        body: lfText(this.text),
        note: oldNote,
        rev: oldRev,
        savedAt: null,
        carried: { base: oldBase, body: oldBody },
        carriedEntry: oldEntry,
        carriedPersisted: false,
      });
    } catch (err) {
      if (!this.reviewing) return;
      this.reviewError = err instanceof Error ? err.message : 'Could not load the current version';
    } finally {
      this.reviewBusy = false;
    }
  }

  private async discardStaleDraft(): Promise<void> {
    const stale = this.staleDraft;
    if (!stale || this.staleDraftBusy) return;
    this.staleDraftBusy = true;
    this.staleDraftError = null;
    try {
      await deleteReviewDraft(this.artifactId, { rev: stale.draft.rev });
      this.clearMyDraftState();
      this.staleDraft = null;
      if (
        !this.showsCurrent ||
        this.data?.version?.seq !== stale.currentSeq ||
        this.text === null
      ) {
        this.seq = 0;
        await this.load();
      }
      if (!this.canReview || !this.data?.version) return;
      this.enterReviewSession({
        body: lfText(this.text),
        note: '',
        rev: 0,
        savedAt: null,
        carried: null,
      });
    } catch (err) {
      this.staleDraftError =
        err instanceof Error ? err.message : 'Could not discard the saved draft';
    } finally {
      this.staleDraftBusy = false;
    }
  }

  private async copyCarried(): Promise<void> {
    if (!this.carriedReview) return;
    await copyWithToast(this.carriedReview.body);
  }

  private dismissCarried = (): void => {
    this.carriedReview = null;
    this.draftController?.clearCarried();
  };

  private async copyDiscarded(): Promise<void> {
    if (this.discardedReview === null) return;
    // On failure the text stays visible and selectable.
    await copyWithToast(this.discardedReview);
  }

  /** Records an edit of the review text; size thresholds refresh after a pause. */
  private onReviewInput(text: string): void {
    this.reviewText = text;
    this.reviewHint = null;
    this.draftController?.notifyChange();
    if (this.previewTimer) clearTimeout(this.previewTimer);
    this.previewTimer = setTimeout(() => {
      this.previewTimer = null;
      this.refreshReviewSize(this.reviewText);
    }, REVIEW_PREVIEW_DELAY_MS);
  }

  /** The version a review shown on the page was made against, when known. */
  private get reviewedSeq(): number | null {
    const v = this.data?.version;
    if (!v || v.kind !== 'review') return null;
    return this.versions.find((x) => x.seq < v.seq)?.seq ?? null;
  }

  /** The margin note of a preview in view mode, for the version reviewed as base. */
  private criticSideNote(base: number | null): string {
    if (this.criticView !== 'clean' || base === null) return '';
    return `Clean: all marks rejected. Matches the version under review (v${base}).`;
  }

  private startEdit = (): void => {
    this.editText = this.text ?? '';
    this.editNote = '';
    this.editError = null;
    this.editing = true;
  };

  private async publishEdit(force = false): Promise<void> {
    const v = this.data?.version;
    const f = this.entry;
    if (!v || !f) return;
    this.editBusy = true;
    this.editError = null;
    this.reviewOpen = null;
    try {
      const files: PublishFile[] = v.files
        .filter((x) => !isRemoteFile(x))
        .map((x) =>
          x.path === f.path
            ? { path: x.path, data: new Blob([this.editText], { type: f.mediaType }) }
            : { path: x.path, size: x.size, sha256: x.sha256 }
        );
      const res = await publishFiles({
        artifactId: this.artifactId,
        entry: v.entryPath,
        note: this.editNote.trim() || undefined,
        files,
        resume: this.editPending,
        force,
      });
      this.editPending = null;
      for (const w of res.warnings ?? []) showToast(w, 'warning');
      this.showCurrentVersion();
    } catch (err) {
      if (err instanceof ReviewOpenError) {
        // Nothing was created: ask whether to wait or publish anyway. The
        // edit stays in the editor while the dialog is open.
        this.reviewOpen = { reviews: err.reviews, truncated: err.truncated };
        return;
      }
      this.editError = publishErrorMessage(err);
      if (err instanceof PublishError) this.editPending = err.pending;
    } finally {
      this.editBusy = false;
    }
  }

  private onPublished = (): void => {
    this.publishOpen = false;
    this.showCurrentVersion();
  };

  /**
   * Shows the artifact's current version after a publish. The router does
   * nothing when the target is the page already shown, so in that case the
   * page reloads itself.
   */
  private showCurrentVersion(): void {
    const target = artifactPagePath(
      { id: this.artifactId, scopeRef: this.homeProject },
      0,
      this.origin
    );
    this.editing = false;
    this.reviewing = false;
    if (stripBasePath(window.location.pathname) + window.location.search !== target) {
      navigateTo(target);
      return;
    }
    this.seq = 0;
    this.tab = 'preview';
    this.versions = [];
    this.discarded = [];
    this.expandedGaps = new Set();
    this.versionsNext = 0;
    void this.load();
  }

  override render(): TemplateResult | typeof nothing {
    if (this.loading) {
      return html`
        <scion-breadcrumb .crumbs=${this.parentCrumbs(true)}></scion-breadcrumb>
        <div class="loading-state"><sl-spinner></sl-spinner></div>
      `;
    }
    if (this.notFound) {
      return html`${this.renderReviewNotice()}<scion-page-404></scion-page-404>`;
    }
    if (this.error) {
      return html`
        <scion-breadcrumb .crumbs=${this.parentCrumbs(false)}></scion-breadcrumb>
        ${this.renderReviewNotice()}
        <div class="error-state">
          <sl-icon name="exclamation-triangle"></sl-icon>
          <p>${this.error}</p>
          <sl-button size="small" @click=${(): void => void this.load()}>Retry</sl-button>
        </div>
      `;
    }
    if (!this.data) return nothing;
    if (this.htmlReviewLaunchError || this.appLaunchError) {
      return html`
        <scion-breadcrumb .crumbs=${this.parentCrumbs(false)}></scion-breadcrumb>
        <div
          class="error-state"
          role="alert"
          ?data-html-review-launch-error=${Boolean(this.htmlReviewLaunchError)}
          ?data-app-launch-error=${Boolean(this.appLaunchError)}
        >
          <sl-icon name="exclamation-triangle"></sl-icon>
          <p>${this.htmlReviewLaunchError ?? this.appLaunchError}</p>
        </div>
      `;
    }
    return html`
      ${this.renderHeader()}
      ${this.editing
        ? this.renderEditor()
        : this.reviewing
          ? this.renderGraphicalReview()
          : html`${this.renderReviewNotice()}${this.renderReviewerRequestBanner()}${this.renderReviewBanner()}${this.renderReviewRequestsPanel()}${this.renderTabs()}`}
      <scion-artifact-publish-dialog
        .artifactId=${this.artifactId}
        ?open=${this.publishOpen}
        @artifact-published=${this.onPublished}
        @artifact-publish-closed=${(): void => {
          this.publishOpen = false;
        }}
      ></scion-artifact-publish-dialog>
      ${this.manageAccess && showManageAccess(this.accessCaps)
        ? html`<scion-artifact-share-dialog
            class="access-dialog"
            .artifact=${this.data.artifact}
            .currentUserId=${this.pageData?.user?.id ?? ''}
            .mode=${'manage'}
            .capabilities=${this.accessCaps}
            ?canRequestReview=${this.canRequestReview}
            ?open=${this.accessOpen}
            @artifact-changed=${(e: CustomEvent<Artifact>): void => {
              if (this.data) this.data = { ...this.data, artifact: e.detail };
            }}
            @artifact-review-requested=${(): void => {
              void this.loadReviewRequests();
            }}
            @artifact-share-closed=${(): void => {
              this.accessOpen = false;
            }}
          ></scion-artifact-share-dialog>`
        : nothing}
      ${!this.manageAccess && this.data?.canManage
        ? html`<scion-artifact-share-dialog
            .artifact=${this.data.artifact}
            .currentUserId=${this.pageData?.user?.id ?? ''}
            .mode=${'share'}
            ?canRequestReview=${this.canRequestReview}
            ?open=${this.shareOpen}
            @artifact-changed=${(e: CustomEvent<Artifact>): void => {
              if (this.data) this.data = { ...this.data, artifact: e.detail };
            }}
            @artifact-review-requested=${(): void => {
              void this.loadReviewRequests();
            }}
            @artifact-share-closed=${(): void => {
              this.shareOpen = false;
            }}
          ></scion-artifact-share-dialog>`
        : nothing}
      ${!this.manageAccess && this.canRetention
        ? html`<scion-artifact-share-dialog
            class="retention-dialog"
            .artifact=${this.data.artifact}
            .currentUserId=${this.pageData?.user?.id ?? ''}
            .mode=${'retention'}
            .shareAuthority=${this.data.shareAuthority ?? ''}
            ?open=${this.retentionOpen}
            @artifact-changed=${(e: CustomEvent<Artifact>): void => {
              if (this.data) this.data = { ...this.data, artifact: e.detail };
            }}
            @artifact-share-closed=${(): void => {
              this.retentionOpen = false;
            }}
          ></scion-artifact-share-dialog>`
        : nothing}
      ${this.canRetire
        ? html`<scion-artifact-delete-dialog
            .artifact=${this.data.artifact}
            ?open=${this.deleteOpen}
            ?countsAvailable=${!!this.data.canShare}
            .versionCount=${this.knownVersionCount}
            @artifact-deleted=${(e: CustomEvent<Artifact>): void => this.onDeleted(e.detail)}
            @artifact-delete-closed=${(): void => {
              this.deleteOpen = false;
            }}
          ></scion-artifact-delete-dialog>`
        : nothing}
      ${this.data?.canManage
        ? html`<scion-artifact-move-dialog
            .artifact=${this.data.artifact}
            ?open=${this.moveOpen}
            ?homeDeleted=${this.data.scopeDeleted === true}
            @artifact-moved=${(e: CustomEvent<Artifact>): void => this.onMoved(e.detail)}
            @artifact-move-closed=${(): void => {
              this.moveOpen = false;
            }}
          ></scion-artifact-move-dialog>`
        : nothing}
      ${this.canTransfer || this.transferOpen
        ? html`<scion-artifact-transfer-dialog
            .artifact=${this.data.artifact}
            .ownerName=${this.names.get(
              `${this.data.artifact.ownerKind}:${this.data.artifact.ownerRef}`
            ) || shortId(this.data.artifact.ownerRef)}
            .projectName=${this.currentProjectName}
            .shareAuthority=${this.data.shareAuthority ?? ''}
            ?open=${this.transferOpen}
            @artifact-changed=${(e: CustomEvent<ArtifactResponse>): void =>
              this.onTransferred(e.detail)}
            @artifact-reloaded=${(e: CustomEvent<ArtifactResponse>): void =>
              this.onTransferReloaded(e.detail)}
            @artifact-transfer-closed=${(): void => {
              this.transferOpen = false;
            }}
          ></scion-artifact-transfer-dialog>`
        : nothing}
      ${this.canRequestReview
        ? html`<scion-artifact-request-review-dialog
            .artifact=${this.data.artifact}
            .currentUserId=${this.pageData?.user?.id ?? ''}
            .canAdminister=${!!(this.data.canManage || this.data.canShare)}
            ?open=${this.requestReviewOpen}
            @artifact-review-requested=${(): void => {
              void this.loadReviewRequests();
            }}
            @artifact-request-review-closed=${(): void => {
              this.requestReviewOpen = false;
            }}
          ></scion-artifact-request-review-dialog>`
        : nothing}
      ${this.renderDraftDialogs()} ${this.renderDismissRequestDialog()}
      ${this.reviewMentionsEnabled
        ? html`<scion-review-submit-dialog></scion-review-submit-dialog>`
        : nothing}
      <scion-chat-file-preview
        .target=${this.previewFile}
        .currentUserId=${this.pageData?.user?.id ?? ''}
        @chat-file-preview-close=${(): void => {
          this.previewOpenGen++;
          this.previewFile = null;
          this.htmlLinkBridge.notifyPreviewClosed();
        }}
      ></scion-chat-file-preview>
      <scion-artifact-standalone-view
        .target=${this.standaloneView}
        .reviewEnabled=${this.canReviewStandaloneHtml}
        .reviewActive=${this.htmlReviewOpen}
        .liveRefreshEnabled=${this.canShowLiveToggle}
        .liveRefreshActive=${this.liveEnabled}
        .liveBusy=${this.isLiveReadinessBusy}
        .liveReadinessPhase=${this.liveReadiness?.phase ?? 'idle'}
        .availableSeq=${this.liveAvailableSeq}
        .deferredReload=${this.liveEnabled &&
        this.seq === 0 &&
        this.pendingLiveReloadSeq > (this.data?.version?.seq ?? 0)}
        .refreshing=${this.refreshing}
        @live-toggle=${this.onToggleLive}
        @live-reload=${this.onLiveReloadClick}
        @standalone-app-state-change=${this.onStandaloneAppStateChange}
        @artifact-open-preview=${(e: CustomEvent<ArtifactPreviewOpenDetail>): void => {
          this.closeStandaloneView();
          this.onArtifactOpenPreview(e.detail);
        }}
        @standalone-view-review=${this.onStandaloneReview}
        @standalone-view-close=${this.closeStandaloneView}
      ></scion-artifact-standalone-view>
      ${this.liveReadiness?.dialogOpen
        ? html`<scion-app-resume-dialog
            ?open=${true}
            .readiness=${this.liveReadiness}
            @app-resume-confirm=${(): void => void this.liveReadinessController?.confirmResume()}
            @app-resume-recheck=${(): void => void this.liveReadinessController?.recheck()}
            @app-resume-cancel=${(): void => this.liveReadinessController?.cancel()}
          ></scion-app-resume-dialog>`
        : nothing}
    `;
  }

  /** Reads whether cross-project sharing is on; any failure leaves it off. */
  private async loadCrossProjectSharing(gen: number): Promise<void> {
    try {
      const { crossProjectSharing } = await listGrants(this.artifactId);
      if (gen === this.loadGen) this.crossProjectSharing = crossProjectSharing;
    } catch {
      // Move… stays hidden; the Share dialog reports its own load errors.
    }
  }

  /** After a move the artifact lives under its new home project: open it there. */
  private onMoved(moved: Artifact): void {
    this.moveOpen = false;
    navigateTo(artifactPagePath(moved, 0, this.origin));
  }

  /** Applies the hub's recomputed ArtifactResponse after ownership transfer. */
  private onTransferred(updated: ArtifactResponse): void {
    this.transferOpen = false;
    this.applyTransferResponse(updated);
    showToast(`Transferred ownership of “${updated.artifact.title}”.`, 'success');
  }

  /** Applies a reloaded ArtifactResponse (e.g. after 409 owner_changed). */
  private onTransferReloaded(updated: ArtifactResponse): void {
    this.applyTransferResponse(updated);
  }

  private applyTransferResponse(updated: ArtifactResponse): void {
    const version = this.showsCurrent ? updated.version : (this.data?.version ?? updated.version);
    this.data = version ? { ...updated, version } : { ...updated };
    this.resolveNames();
  }

  private versionLabel(v: ArtifactVersion | undefined): string {
    if (!v) return 'none';
    return v.seq === this.latestSeq ? `v${v.seq} (current)` : `v${v.seq}`;
  }

  /** "Review by Alice", or the kind alone when the author is not known (ptone/scion#6852). */
  private kindAndAuthor(v: ArtifactVersion): string {
    const by = this.createdBy(v);
    return by ? `${versionKindLabel(v.kind)} by ${by}` : versionKindLabel(v.kind);
  }

  /**
   * Provenance line for a version published from a chat attachment by
   * reference (ptone/scion#4598, #4599). The link to the conversation is
   * shown only when `sourceMessageId` and a routable `sourceConversationKey`
   * are present (already viewer-scoped by the backend).
   */
  private renderAttachmentProvenance(v: ArtifactVersion): TemplateResult | typeof nothing {
    if (!v.sourceAttachmentId) return nothing;
    const convPath =
      v.sourceMessageId && v.sourceConversationKey
        ? chatConversationPath({
            conversationKey: v.sourceConversationKey,
            ...(v.sourceProjectId ? { projectId: v.sourceProjectId } : {}),
          })
        : null;
    if (convPath && v.sourceMessageId) {
      const href = `${convPath}#msg-${encodeURIComponent(v.sourceMessageId)}`;
      return html`<span class="attachment-provenance">
        <sl-icon name="paperclip"></sl-icon>
        Published from an attachment in
        <a class="provenance-link" href=${href}>a conversation</a>
      </span>`;
    }
    return html`<span class="attachment-provenance">
      <sl-icon name="paperclip"></sl-icon>
      Published from an attachment in a conversation
    </span>`;
  }

  /**
   * The shown version's facts in the header (ptone/scion#6852): its number,
   * whether it is the current version, its kind and author, and its date.
   */
  private renderVersionInfo(v: ArtifactVersion): TemplateResult {
    const latest = this.latestSeq;
    const state = v.seq === latest ? 'current' : `older, current is v${latest}`;
    return html`<span class="version-info">
      Version: <strong class="v-seq">v${v.seq}</strong> ·
      <span class=${v.seq === latest ? 'v-state current' : 'v-state older'}>${state}</span> ·
      <span class="v-kind">${this.kindAndAuthor(v)}</span> ·
      <span class="v-date">${formatInstant(v.createdAt)}</span>
    </span>`;
  }

  private renderVersionMenu(): TemplateResult {
    const v = this.data!.version;
    const draft = this.reviewDraftsEnabled ? this.savedDraft : null;
    return html`
      <sl-dropdown class="version-menu" hoist>
        <sl-button slot="trigger" size="small" caret> Version ${this.versionLabel(v)} </sl-button>
        <sl-menu
          @sl-select=${(e: CustomEvent<{ item: { value: string } }>): void => {
            const val = e.detail.item.value;
            if (val === 'draft:resume') {
              void this.startReviewWithDraft();
            } else if (val === 'draft:discard') {
              this.openDiscardDraftDialog();
            } else {
              this.goToVersion(Number(val));
            }
          }}
        >
          ${this.versionsError
            ? html`<sl-menu-item disabled>${this.versionsError}</sl-menu-item>`
            : this.versions.map(
                (x) => html`
                  <sl-menu-item value=${String(x.seq)} ?checked=${x.seq === v?.seq} type="checkbox">
                    ${this.versionLabel(x)} · ${this.kindAndAuthor(x)} ·
                    ${formatInstant(x.createdAt)}
                    ${draft && x.seq === draft.base
                      ? html`<sl-tooltip slot="suffix" content=${this.draftChipTooltip(draft)}>
                          <sl-badge class="draft-chip-badge" pill variant="warning">Draft</sl-badge>
                        </sl-tooltip>`
                      : nothing}
                    ${x.note ? html`<span class="menu-note">${x.note}</span>` : nothing}
                  </sl-menu-item>
                `
              )}
          ${draft
            ? html`<sl-divider></sl-divider>
                <sl-menu-item class="version-menu-draft-resume" value="draft:resume">
                  <sl-icon slot="prefix" name="chat-text"></sl-icon>
                  Resume draft (v${draft.base})
                </sl-menu-item>
                <sl-menu-item class="version-menu-draft-discard" value="draft:discard">
                  <sl-icon slot="prefix" name="trash"></sl-icon>
                  Discard draft
                </sl-menu-item>`
            : nothing}
        </sl-menu>
      </sl-dropdown>
    `;
  }

  private renderHeader(): TemplateResult {
    const { artifact: a, version: v } = this.data!;
    const f = this.entry;
    const ownFiles = v ? v.files.filter((x) => !isRemoteFile(x)) : [];
    // Every action needs a version, edit rights or (for Share) the right
    // to manage the artifact; all are hidden while editing or reviewing.
    const accessActions = this.manageAccess
      ? showManageAccess(this.accessCaps)
      : !!this.data?.canManage || this.canRetention;
    const hasActions =
      !this.editing &&
      !this.reviewing &&
      (!!v ||
        this.canEdit ||
        this.canReview ||
        this.canRequestReview ||
        accessActions ||
        this.canTransfer ||
        this.canRetire);
    // A deleted home project has no page: go back to the artifacts list
    // instead (ptone/scion#4588).
    return html`
      <scion-detail-header heading=${a.title}>
        <scion-breadcrumb slot="back" .crumbs=${this.headerCrumbs()}></scion-breadcrumb>
        <sl-icon slot="icon" name="file-earmark-richtext"></sl-icon>
        ${this.currentIsReview
          ? html`<sl-badge variant="warning" pill>
              <sl-icon name="chat-dots"></sl-icon>&nbsp;Review on latest
            </sl-badge>`
          : nothing}
        ${this.requestedOfMe
          ? html`<sl-badge class="review-requested-badge" variant="primary" pill>
              <sl-icon name="person-check"></sl-icon>&nbsp;Review requested
            </sl-badge>`
          : nothing}
        ${this.hasMyDraft
          ? html`<sl-badge class="review-in-draft-badge" variant="neutral" pill>
              <sl-icon name="pencil"></sl-icon>&nbsp;Review in draft
            </sl-badge>`
          : nothing}
        ${this.draftsInProgressCount > 0
          ? html`<sl-badge class="drafts-in-progress-badge" variant="neutral" pill>
              <sl-icon name="pencil-square"></sl-icon>&nbsp;${this.draftsInProgressCount === 1
                ? '1 review in draft'
                : `${this.draftsInProgressCount} reviews in draft`}
            </sl-badge>`
          : nothing}
        ${a.ownerDeleted ? ownerDeletedBadge(a.ownerKind) : nothing}
        ${this.reviewing
          ? html`<sl-badge class="reviewing" pill>
              <sl-icon name="chat-text"></sl-icon>&nbsp;Reviewing
            </sl-badge>`
          : nothing}
        <div slot="meta" class="meta">
          <span class="owner-meta">Owner: ${this.renderOwner(a)}</span>
          ${a.formerOwnerKind && a.formerOwnerRef && a.transferredAt
            ? html`<span class="transferred-from">
                Transferred from ${this.formerOwnerLabel(a.formerOwnerKind, a.formerOwnerRef)} ·
                ${formatInstant(a.transferredAt)}
              </span>`
            : nothing}
          ${v ? this.renderVersionInfo(v) : nothing}
          ${v?.sourceAttachmentId ? this.renderAttachmentProvenance(v) : nothing}
          ${a.key ? html`<span>Key: <code>${a.key}</code></span>` : nothing}
          <span>Updated: ${formatInstant(a.updatedAt)}</span>
          <span class="expires"
            ><sl-icon name="clock"></sl-icon> Expires:
            ${a.expiresAt ? formatInstant(a.expiresAt) : 'Never'}</span
          >
          <span class="ref">
            <code>${v ? v.ref : a.ref}</code>
            <sl-tooltip content=${this.copied ? 'Copied' : 'Copy reference'}>
              <sl-icon-button
                name="clipboard"
                label="Copy reference"
                @click=${(): void => void this.copyRef()}
              ></sl-icon-button>
            </sl-tooltip>
          </span>
        </div>
        ${hasActions
          ? html`
              <div slot="actions" class="header-actions">
                <sl-tooltip content="Reload the artifact and its versions">
                  <sl-button
                    size="small"
                    class="refresh"
                    ?loading=${this.refreshing}
                    @click=${this.refresh}
                  >
                    <sl-icon slot="prefix" name="arrow-clockwise"></sl-icon>
                    Refresh
                  </sl-button>
                </sl-tooltip>
                ${this.renderLiveControls()} ${v ? this.renderVersionMenu() : nothing}
                ${this.canEdit
                  ? html`<sl-button
                      size="small"
                      ?disabled=${this.refreshing}
                      @click=${this.startEdit}
                    >
                      <sl-icon slot="prefix" name="pencil"></sl-icon>
                      Edit
                    </sl-button>`
                  : nothing}
                ${this.canReview
                  ? this.reviewDraftsEnabled && this.savedDraft
                    ? html`<span class="review-action-wrap">
                        <sl-button
                          size="small"
                          class="review-btn resume-draft-btn"
                          ?disabled=${this.refreshing || this.reviewLoadingDraft}
                          @click=${this.startReview}
                        >
                          <sl-icon slot="prefix" name="chat-text"></sl-icon>
                          Resume draft
                        </sl-button>
                        <sl-tooltip content=${this.draftChipTooltip(this.savedDraft)}>
                          <sl-badge class="review-draft-badge" pill variant="warning"
                            >Draft</sl-badge
                          >
                        </sl-tooltip>
                      </span>`
                    : html`<sl-button
                        size="small"
                        class="review-btn"
                        ?disabled=${this.refreshing || this.reviewLoadingDraft}
                        @click=${this.startReview}
                      >
                        <sl-icon slot="prefix" name="chat-text"></sl-icon>
                        Review
                      </sl-button>`
                  : nothing}
                ${this.canRequestReview
                  ? html`<sl-button
                      size="small"
                      class="request-review-btn"
                      ?disabled=${this.refreshing}
                      @click=${(): void => {
                        this.requestReviewOpen = true;
                      }}
                    >
                      <sl-icon slot="prefix" name="person-check"></sl-icon>
                      Request review
                    </sl-button>`
                  : nothing}
                ${this.manageAccess && showManageAccess(this.accessCaps)
                  ? html`<sl-button
                      size="small"
                      class="manage-access"
                      @click=${(): void => {
                        this.accessOpen = true;
                      }}
                    >
                      <sl-icon slot="prefix" name="shield-lock"></sl-icon>
                      Manage access
                    </sl-button>`
                  : nothing}
                ${this.manageAccess
                  ? nothing
                  : this.data!.canManage
                    ? html`<sl-button
                        size="small"
                        @click=${(): void => {
                          this.shareOpen = true;
                        }}
                      >
                        <sl-icon slot="prefix" name="person-plus"></sl-icon>
                        Share
                      </sl-button>`
                    : nothing}
                ${!this.manageAccess && this.canRetention
                  ? html`<sl-button
                      size="small"
                      class="retention"
                      @click=${(): void => {
                        this.retentionOpen = true;
                      }}
                    >
                      <sl-icon slot="prefix" name="clock"></sl-icon>
                      Retention…
                    </sl-button>`
                  : nothing}
                ${this.data!.canManage && this.crossProjectSharing
                  ? html`<sl-button
                      size="small"
                      @click=${(): void => {
                        this.moveOpen = true;
                      }}
                    >
                      <sl-icon slot="prefix" name="folder-symlink"></sl-icon>
                      Move…
                    </sl-button>`
                  : nothing}
                ${this.canTransfer
                  ? html`<sl-button
                      size="small"
                      class="transfer"
                      @click=${(): void => {
                        this.transferOpen = true;
                      }}
                    >
                      <sl-icon slot="prefix" name="arrow-left-right"></sl-icon>
                      Transfer…
                    </sl-button>`
                  : nothing}
                ${this.canRetire
                  ? html`<sl-button
                      size="small"
                      class="delete"
                      variant="danger"
                      outline
                      @click=${(): void => {
                        this.deleteOpen = true;
                      }}
                    >
                      <sl-icon slot="prefix" name="trash"></sl-icon>
                      Delete…
                    </sl-button>`
                  : nothing}
                ${v && f && ownFiles.length === 1
                  ? html`<sl-button
                      size="small"
                      href=${artifactDownloadUrl(this.artifactId, v.seq, f.path)}
                      download=${baseName(f.path)}
                    >
                      <sl-icon slot="prefix" name="download"></sl-icon>
                      Download
                    </sl-button>`
                  : nothing}
              </div>
            `
          : nothing}
      </scion-detail-header>
    `;
  }

  private renderTabs(): TemplateResult {
    return html`
      <sl-tab-group
        @sl-tab-show=${(e: CustomEvent<{ name: string }>): void => {
          this.tab = e.detail.name as Tab;
        }}
      >
        <sl-tab slot="nav" panel="preview" ?active=${this.tab === 'preview'}>Preview</sl-tab>
        <sl-tab slot="nav" panel="files" ?active=${this.tab === 'files'}>Files</sl-tab>
        <sl-tab slot="nav" panel="history" ?active=${this.tab === 'history'}>History</sl-tab>
        <sl-tab-panel name="preview">${this.renderEntry()}</sl-tab-panel>
        <sl-tab-panel name="files">${this.renderFiles()}</sl-tab-panel>
        <sl-tab-panel name="history">${this.renderHistory()}</sl-tab-panel>
      </sl-tab-group>
    `;
  }

  private wantsStandaloneFullscreen(): boolean {
    if (!this.standaloneMode || this.standaloneFullscreenConsumed) return false;
    if (!window.location.search) return false;
    return new URLSearchParams(window.location.search).get('fullscreen') === '1';
  }

  private async openStandaloneTarget(target: StandaloneArtifactViewTarget): Promise<void> {
    const gen = this.loadGen;
    const openGen = ++this.standaloneOpenGen;
    try {
      await import('../shared/artifact-standalone-view.js');
    } catch {
      return;
    }
    if (gen !== this.loadGen || openGen !== this.standaloneOpenGen) return;
    this.standaloneView = target;
  }

  private openStandaloneRaw(seq: number, f: ArtifactFile): void {
    void this.openStandaloneTarget({
      kind: 'raw',
      title: this.data?.artifact.title ?? f.path,
      path: f.path,
      rawUrl: artifactFileUrl(this.artifactId, seq, f.path),
      streamUrl: artifactFileUrl(this.artifactId, seq, f.path, true),
      mediaType: f.mediaType,
    });
  }

  private openStandaloneHtml(f: ArtifactFile): void {
    if (!this.view || !this.data) return;
    this.appController?.cancelPendingProposal('mode_change');
    const owner = this.label(this.data.artifact.ownerKind, this.data.artifact.ownerRef);
    const v = this.data.version;
    const app =
      v && this.isAppBundleCandidate(v)
        ? {
            artifactId: this.data.artifact.id,
            seq: v.seq,
            isCurrentVersion: v.seq === this.data.artifact.currentSeq,
            viewerId: this.pageData?.user?.id ?? '',
            allowedFiles: v.files
              .filter((x) => !isRemoteFile(x) && x.mediaType.toLowerCase() === 'text/html')
              .map((x) => x.path),
            themeChoice: this.htmlReviewTheme,
          }
        : undefined;
    void this.openStandaloneTarget({
      kind: 'html',
      title: this.data.artifact.title,
      path: f.path,
      url: this.view.url,
      owner,
      artifactId: this.data.artifact.id,
      ...(v ? { seq: v.seq } : {}),
      ...(app ? { app } : {}),
    });
  }

  private get canReviewStandaloneHtml(): boolean {
    return (
      this.standaloneView?.kind === 'html' &&
      isFeatureEnabled(ARTIFACTS_HTML_REVIEWS_FLAG) &&
      !this.viewExpired &&
      Boolean(this.data?.version) &&
      Boolean(this.entry && rendererFor(this.entry.mediaType) === 'html')
    );
  }

  private closeStandaloneView = (): void => {
    this.standaloneFullscreenConsumed = true;
    this.standaloneOpenGen++;
    this.standaloneView = null;
    this.standaloneAppState = null;
    if (window.location.search) {
      const params = new URLSearchParams(window.location.search);
      if (params.has('fullscreen')) {
        params.delete('fullscreen');
        replaceSearch(params);
      }
    }
  };

  private onStandaloneReview = (
    e?: CustomEvent<{ artifactId?: string; seq?: number; path?: string }>
  ): void => {
    const target = this.standaloneView?.kind === 'html' ? this.standaloneView : null;
    const expectedArtifactId = e?.detail?.artifactId ?? target?.artifactId;
    const expectedSeq = e?.detail?.seq ?? target?.seq;
    const expectedPath = e?.detail?.path ?? target?.path;
    this.closeStandaloneView();
    if (!isFeatureEnabled(ARTIFACTS_HTML_REVIEWS_FLAG) || this.viewExpired) return;
    const art = this.data?.artifact;
    const v = this.data?.version;
    const entry = this.entry;
    if (!art || !v || !entry || rendererFor(entry.mediaType) !== 'html') return;
    if (
      (expectedArtifactId !== undefined && art.id !== expectedArtifactId) ||
      (expectedSeq !== undefined && v.seq !== expectedSeq) ||
      (expectedPath !== undefined && entry.path !== expectedPath)
    ) {
      return;
    }
    this.tab = 'preview';
    const tabGroup = this.shadowRoot?.querySelector('sl-tab-group') as
      | (HTMLElement & { show?: (panel: string) => void })
      | null;
    tabGroup?.show?.('preview');
    void this.openHtmlReview(v);
  };

  private entryAction(f: ArtifactFile, seq: number): TemplateResult {
    const href = artifactFileUrl(this.artifactId, seq, f.path);
    // Inline types open in a new tab on normal browsers (on an object-storage
    // hub the redirect is cross-origin, so download= would be ignored anyway);
    // in standalone PWA mode they open in-app with a Back control so the user
    // is never stranded in a chrome-less window (ptone/scion#11723).
    // Attachment types download under their base name.
    if (isInlineType(f.mediaType)) {
      if (this.standaloneMode) {
        return html`<sl-button
          size="small"
          class="standalone-open-raw"
          @click=${(): void => this.openStandaloneRaw(seq, f)}
        >
          <sl-icon slot="prefix" name="box-arrow-up-right"></sl-icon>
          Open raw
        </sl-button>`;
      }
      return html`<sl-button size="small" href=${href} target="_blank" rel="noopener noreferrer">
        <sl-icon slot="prefix" name="box-arrow-up-right"></sl-icon>
        Open raw
      </sl-button>`;
    }
    return html`<sl-button
      size="small"
      href=${artifactDownloadUrl(this.artifactId, seq, f.path)}
      download=${baseName(f.path)}
    >
      <sl-icon slot="prefix" name="download"></sl-icon>
      Download
    </sl-button>`;
  }

  private renderEntry(): TemplateResult {
    const v = this.data?.version;
    const f = this.entry;
    if (!v || !f) {
      return html`<div class="download-state">This artifact has no published content.</div>`;
    }
    const kind: ArtifactRenderer = rendererFor(f.mediaType);
    if (kind === 'html') {
      return this.renderHtmlView(v, f);
    }
    const href = artifactFileUrl(this.artifactId, v.seq, f.path);
    const inline = isInlineType(f.mediaType);
    const showMarks = this.isReview && (kind === 'markdown' || kind === 'text');
    const bar = html`
      <div class="entry-bar">
        <span
          >${f.path} ·
          ${formatBytes(f.size)}${this.isReview
            ? this.reviewedSeq !== null
              ? ` · review of v${this.reviewedSeq}`
              : ' · review'
            : ''}</span
        >
        <span class="buttons">
          ${showMarks ? this.renderCriticToggle() : nothing} ${this.entryAction(f, v.seq)}
        </span>
      </div>
    `;
    if (kind === 'image') {
      return html`${bar}
        <div class="image-frame"><img src=${href} alt=${this.data!.artifact.title} /></div>`;
    }
    if ((kind === 'markdown' || kind === 'text') && this.text !== null) {
      return kind === 'markdown'
        ? html`${bar}<scion-artifact-markdown-frame
              .content=${this.text}
              .artifactId=${this.artifactId}
              .seq=${v.seq}
              .entryPath=${f.path}
              .files=${v.files}
              .projectId=${this.previewProjectId}
              .critic=${showMarks ? this.criticView : 'off'}
              .marginNotes=${this.wideViewport}
              .noteAuthor=${showMarks ? this.createdBy(v) : ''}
              .sideNote=${showMarks ? this.criticSideNote(this.reviewedSeq) : ''}
              .targetFragment=${typeof window !== 'undefined'
                ? window.location.hash.replace(/^#/, '')
                : ''}
              @artifact-open-preview=${(e: CustomEvent<ArtifactPreviewOpenDetail>): void => {
                this.onArtifactOpenPreview(e.detail);
              }}
            ></scion-artifact-markdown-frame>`
        : html`${bar}<scion-code-editor
              .content=${showMarks && this.criticView !== 'marks'
                ? projectCritic(this.text, this.criticView)
                : this.text}
              .language=${getLanguageFromPath(f.path)}
              readonly
            ></scion-code-editor>`;
    }
    const tooLarge = (kind === 'markdown' || kind === 'text') && f.size > MAX_INLINE_TEXT_BYTES;
    return html`${bar}
      <div class="download-state">
        <sl-icon name="file-earmark-text" style="font-size: 2rem;"></sl-icon>
        <p>
          ${tooLarge
            ? `This file is too large to show here (${formatBytes(f.size)}). Use ${inline ? 'Open raw' : 'Download'} to open it.`
            : 'This file type is not shown in the browser. Use Download to open it.'}
        </p>
      </div>`;
  }

  private onFullscreenChange = (): void => {
    const fsEl = this.shadowRoot?.fullscreenElement ?? document.fullscreenElement;
    this.htmlFullscreen = Boolean(this.htmlWorkspace && fsEl === this.htmlWorkspace);
  };

  private fullScreen = (): void => {
    if (this.standaloneMode && this.entry) {
      this.openStandaloneHtml(this.entry);
      return;
    }
    if (this.htmlFullscreen) {
      void document.exitFullscreen?.();
      return;
    }
    const v = this.data?.version;
    if (v && this.isAppBundleCandidate(v)) {
      void (this.htmlWorkspace ?? this.untrustedFrame)?.requestFullscreen?.();
      return;
    }
    void this.untrustedFrame?.requestFullscreen?.();
  };

  private resolvedHtmlFrameUrl(v: ArtifactVersion): string {
    if (!this.view) return '';
    if (!this.htmlTargetFile || this.htmlTargetFile.path === v.entryPath) {
      return this.view.url;
    }
    const marker = '/api/v1/artifacts/view/';
    const idx = this.view.url.indexOf(marker);
    if (idx < 0) return this.view.url;
    const rest = this.view.url.slice(idx + marker.length);
    const slash = rest.indexOf('/');
    if (slash < 0) return this.view.url;
    const prefix = this.view.url.slice(0, idx + marker.length + slash + 1);
    const encoded = this.htmlTargetFile.path
      .split('/')
      .map((seg) => encodeURIComponent(seg))
      .join('/');
    return prefix + encoded;
  }

  private htmlOpenInNewTabHref(v: ArtifactVersion): string {
    if (!this.data) {
      return newTabViewUrl(this.view);
    }
    if (this.htmlReviewOpen) {
      const base = artifactPagePath(this.data.artifact, v.seq, this.origin);
      const params = new URLSearchParams();
      params.set('review', 'expanded');
      const activeFile = this.htmlCurrentFile || this.htmlTargetFile?.path || v.entryPath;
      if (activeFile && activeFile !== v.entryPath) {
        params.set('file', activeFile);
      }
      const threadId = this.htmlPanelState.activeThreadId;
      if (
        threadId &&
        /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i.test(threadId)
      ) {
        params.set('thread', threadId);
      }
      return `${base}?${params.toString()}`;
    }
    if (this.isAppBundleCandidate(v)) {
      const base = artifactPagePath(this.data.artifact, this.seq > 0 ? v.seq : 0, this.origin);
      const params = new URLSearchParams();
      params.set('app', 'expanded');
      const activeFile = this.htmlCurrentFile || this.htmlTargetFile?.path || v.entryPath;
      if (activeFile && activeFile !== v.entryPath) {
        params.set('file', activeFile);
      }
      return `${base}?${params.toString()}`;
    }
    return newTabViewUrl(this.view);
  }

  private get isImmersiveExpanded(): boolean {
    return this.htmlReviewExpanded || this.appExpanded;
  }

  private dispatchImmersiveMode(active: boolean): void {
    this.dispatchEvent(
      new CustomEvent('scion-immersive-mode', {
        detail: { active },
        bubbles: true,
        composed: true,
      })
    );
  }

  private setAppExpanded(next: boolean, restoreFocus = false): void {
    const v = this.data?.version;
    const active = next && Boolean(v && this.isAppBundleCandidate(v));
    if (this.appExpanded === active) return;
    const wasImmersive = this.isImmersiveExpanded;
    this.appExpanded = active;
    if (active) {
      this.setAttribute('app-expanded', '');
      window.addEventListener('keydown', this.onAppExpandedKeyDown);
    } else {
      this.removeAttribute('app-expanded');
      window.removeEventListener('keydown', this.onAppExpandedKeyDown);
    }
    const nowImmersive = this.isImmersiveExpanded;
    if (wasImmersive !== nowImmersive) {
      this.dispatchImmersiveMode(nowImmersive);
    }
    if (!active && restoreFocus) {
      void this.updateComplete.then(() => {
        const target =
          (this.shadowRoot?.querySelector('.html-open-new-tab') as HTMLElement | null) ??
          this.getAppFocusReturnTarget();
        target?.focus();
      });
    }
  }

  private onAppExpandedKeyDown = (e: KeyboardEvent): void => {
    if (!this.appExpanded || this.htmlReviewOpen || e.key !== 'Escape') return;
    if (this.appState?.pendingProposal) return;
    if (this.appState?.panelOpen) {
      e.preventDefault();
      this.onAppPanelClose();
      return;
    }
    e.preventDefault();
    this.setAppExpanded(false, true);
  };

  private setHtmlReviewExpanded(next: boolean, restoreFocus = false): void {
    const active = next && this.htmlReviewOpen;
    if (this.htmlReviewExpanded === active) return;
    const wasImmersive = this.isImmersiveExpanded;
    this.htmlReviewExpanded = active;
    if (!active) {
      this.closeHtmlMobileRail(false);
    }
    if (active) {
      this.setAttribute('html-review-expanded', '');
    } else {
      this.removeAttribute('html-review-expanded');
    }
    const nowImmersive = this.isImmersiveExpanded;
    if (wasImmersive !== nowImmersive) {
      this.dispatchImmersiveMode(nowImmersive);
    }
    if (typeof requestAnimationFrame === 'function') {
      requestAnimationFrame(() => {
        this.recomputeHtmlOverlay();
        this.htmlBridge?.requestVisibleLayout();
      });
    } else {
      this.recomputeHtmlOverlay();
      this.htmlBridge?.requestVisibleLayout();
    }
    if (!active && restoreFocus) {
      void this.updateComplete.then(() => {
        const expandBtn = this.shadowRoot?.querySelector(
          '.html-expand-toggle'
        ) as HTMLElement | null;
        expandBtn?.focus();
      });
    }
  }

  private toggleHtmlShowFeedback = (): void => {
    this.htmlShowFeedback = !this.htmlShowFeedback;
    if (!this.htmlShowFeedback) {
      this.htmlPreviewBubbleId = null;
    }
    this.recomputeHtmlOverlay();
  };

  private isNarrowHtmlReviewViewport(): boolean {
    return (
      typeof window !== 'undefined' &&
      typeof window.matchMedia === 'function' &&
      window.matchMedia('(max-width: 960px)').matches
    );
  }

  private findMainScrollContainer(): Element | null {
    if (typeof document === 'undefined') return null;
    const shell = document.querySelector('scion-app-shell');
    const shellMain = shell?.shadowRoot?.querySelector('main');
    if (shellMain) return shellMain;
    return this.closest('main');
  }

  private startHtmlSheetViewportTracking(): void {
    this.stopHtmlSheetViewportTracking();
    if (typeof window === 'undefined') return;
    const vv = window.visualViewport;
    if (!vv) return;
    const sync = (): void => {
      if (!this.htmlMobileRailOpen || !this.isConnected) return;
      if (Number.isFinite(vv.height) && vv.height > 0) {
        this.style.setProperty('--scion-html-sheet-height', `${Math.round(vv.height)}px`);
      }
      if (Number.isFinite(vv.offsetTop)) {
        this.style.setProperty('--scion-html-sheet-top', `${Math.round(vv.offsetTop)}px`);
      }
    };
    sync();
    vv.addEventListener('resize', sync);
    vv.addEventListener('scroll', sync);
    this.htmlSheetViewportCleanup = () => {
      vv.removeEventListener('resize', sync);
      vv.removeEventListener('scroll', sync);
      this.style.removeProperty('--scion-html-sheet-height');
      this.style.removeProperty('--scion-html-sheet-top');
    };
  }

  private stopHtmlSheetViewportTracking(): void {
    if (this.htmlSheetViewportCleanup) {
      this.htmlSheetViewportCleanup();
      this.htmlSheetViewportCleanup = null;
    }
  }

  private openHtmlMobileRail(triggerEl?: HTMLElement | null): void {
    this.appController?.cancelPendingProposal('mode_change');
    if (!this.htmlMobileRailOpen) {
      const candidate =
        triggerEl ??
        ((this.shadowRoot?.activeElement instanceof HTMLElement
          ? this.shadowRoot.activeElement
          : null) ||
          (typeof document !== 'undefined' && document.activeElement instanceof HTMLElement
            ? document.activeElement
            : null));
      this.htmlDrawerReturnFocusEl = candidate;
      const scrollEl = this.findMainScrollContainer();
      this.htmlDrawerScrollSnapshot = {
        scrollEl,
        scrollTop: scrollEl ? scrollEl.scrollTop : 0,
        windowY: typeof window !== 'undefined' ? window.scrollY : 0,
      };
    }
    this.htmlMobileRailOpen = true;
    this.startHtmlSheetViewportTracking();
  }

  private closeHtmlMobileRail(restoreFocus = true): void {
    const wasOpen = this.htmlMobileRailOpen;
    this.htmlMobileRailOpen = false;
    this.stopHtmlSheetViewportTracking();
    if (!wasOpen) return;
    const snap = this.htmlDrawerScrollSnapshot;
    const returnEl = this.htmlDrawerReturnFocusEl;
    this.htmlDrawerScrollSnapshot = null;
    this.htmlDrawerReturnFocusEl = null;

    void this.updateComplete.then(() => {
      if (snap) {
        if (snap.scrollEl && snap.scrollEl.isConnected) {
          snap.scrollEl.scrollTop = snap.scrollTop;
        }
        if (typeof window !== 'undefined' && window.scrollY !== snap.windowY) {
          window.scrollTo(window.scrollX, snap.windowY);
        }
      }
      if (!restoreFocus) return;
      if (returnEl && returnEl.isConnected && returnEl.offsetParent !== null) {
        returnEl.focus({ preventScroll: true });
        return;
      }
      const fallback =
        (this.shadowRoot?.querySelector('.html-rail-sheet-toggle') as HTMLElement | null) ??
        (this.shadowRoot?.querySelector('.html-toolbar-add-comment') as HTMLElement | null);
      fallback?.focus({ preventScroll: true });
    });
  }

  private async awaitHtmlDiscussionLayout(): Promise<void> {
    await this.updateComplete;
    await new Promise<void>((resolve) => {
      if (typeof requestAnimationFrame === 'function') {
        requestAnimationFrame(() => resolve());
      } else {
        queueMicrotask(() => resolve());
      }
    });
  }

  private async activateHtmlTextSelectionComment(e: Event): Promise<void> {
    if (!e.isTrusted) return;
    if (!this.htmlPanelState.canComment || this.viewExpired) return;
    const sel = this.htmlTextSelection;
    if (!sel || sel.cleared) return;
    const snapshot: HTMLTextSelectionEvent = { ...sel };
    const expectedGen = this.htmlReviewGen;
    const expectedArtifactId = this.data?.artifact.id ?? '';
    const expectedSeq = this.data?.version?.seq ?? 0;
    const expectedFile =
      this.htmlCurrentFile || this.htmlTargetFile?.path || this.data?.version?.entryPath || '';
    const triggerEl = e.currentTarget instanceof HTMLElement ? e.currentTarget : null;

    // Snapshot before clearing; cancel element picking synchronously so repeated
    // activations cannot invoke handleTextSelectionAction twice.
    this.htmlTextSelection = null;
    this.htmlFloatingPos = null;
    this.htmlReviewArmed = false;
    this.htmlBridge?.cancel();

    const needsReveal = this.isNarrowHtmlReviewViewport() && !this.htmlMobileRailOpen;
    if (needsReveal) {
      this.openHtmlMobileRail(triggerEl);
      await this.awaitHtmlDiscussionLayout();
    }

    // Recheck mount, review state, version, file, and write permission after waiting.
    if (
      !this.isConnected ||
      !this.htmlReviewOpen ||
      this.viewExpired ||
      this.htmlReviewGen !== expectedGen ||
      (this.data?.artifact.id ?? '') !== expectedArtifactId ||
      (this.data?.version?.seq ?? 0) !== expectedSeq
    ) {
      return;
    }
    const currentFile =
      this.htmlCurrentFile || this.htmlTargetFile?.path || this.data?.version?.entryPath || '';
    if (currentFile !== expectedFile || (snapshot.file && snapshot.file !== currentFile)) {
      return;
    }
    if (!this.htmlPanelState.canComment) {
      return;
    }
    const panel = this.shadowRoot?.querySelector(
      'scion-html-review-panel'
    ) as HTMLReviewPanelElement | null;
    if (!panel || !panel.isConnected) return;
    await panel.updateComplete;
    await panel.handleTextSelectionAction(snapshot);
  }

  private onHtmlToolbarAddComment = (e: Event): void => {
    if (!e.isTrusted) return;
    if (!this.htmlPanelState.canComment || this.viewExpired) return;
    if (this.htmlTextSelection && !this.htmlTextSelection.cleared) {
      void this.activateHtmlTextSelectionComment(e);
      return;
    }
    if (this.htmlHelperReady) {
      this.onHtmlArmToggle();
      return;
    }
    const triggerEl = e.currentTarget instanceof HTMLElement ? e.currentTarget : null;
    void this.openHtmlPageComment(triggerEl);
  };

  private async openHtmlPageComment(triggerEl: HTMLElement | null): Promise<void> {
    if (!this.htmlPanelState.canComment || this.viewExpired) return;
    const expectedGen = this.htmlReviewGen;
    const expectedArtifactId = this.data?.artifact.id ?? '';
    const expectedSeq = this.data?.version?.seq ?? 0;
    if (this.isNarrowHtmlReviewViewport() && !this.htmlMobileRailOpen) {
      this.openHtmlMobileRail(triggerEl);
      await this.awaitHtmlDiscussionLayout();
    }
    if (
      !this.isConnected ||
      !this.htmlReviewOpen ||
      this.viewExpired ||
      this.htmlReviewGen !== expectedGen ||
      (this.data?.artifact.id ?? '') !== expectedArtifactId ||
      (this.data?.version?.seq ?? 0) !== expectedSeq ||
      !this.htmlPanelState.canComment
    ) {
      return;
    }
    const panel = this.shadowRoot?.querySelector(
      'scion-html-review-panel'
    ) as HTMLReviewPanelElement | null;
    if (!panel || !panel.isConnected) return;
    await panel.updateComplete;
    await panel.openPageComment();
  }

  private onHtmlToolbarSubmit = (e: Event): void => {
    if (!e.isTrusted) return;
    const triggerEl = e.currentTarget instanceof HTMLElement ? e.currentTarget : null;
    void this.openHtmlSubmitDialog(triggerEl);
  };

  private async openHtmlSubmitDialog(triggerEl: HTMLElement | null): Promise<void> {
    if (!this.htmlPanelState.canComment || this.viewExpired) return;
    const expectedGen = this.htmlReviewGen;
    const expectedArtifactId = this.data?.artifact.id ?? '';
    const expectedSeq = this.data?.version?.seq ?? 0;
    if (this.isNarrowHtmlReviewViewport() && !this.htmlMobileRailOpen) {
      this.openHtmlMobileRail(triggerEl);
      await this.awaitHtmlDiscussionLayout();
    }
    if (
      !this.isConnected ||
      !this.htmlReviewOpen ||
      this.viewExpired ||
      this.htmlReviewGen !== expectedGen ||
      (this.data?.artifact.id ?? '') !== expectedArtifactId ||
      (this.data?.version?.seq ?? 0) !== expectedSeq ||
      !this.htmlPanelState.canComment
    ) {
      return;
    }
    const panel = this.shadowRoot?.querySelector(
      'scion-html-review-panel'
    ) as HTMLReviewPanelElement | null;
    if (!panel || !panel.isConnected) return;
    await panel.updateComplete;
    await panel.openSubmitDialog();
  }

  private onHtmlBubbleActivate(bubble: HTMLOverlayBubble): void {
    this.htmlPreviewBubbleId = null;
    if (bubble.items.length > 1) {
      if (this.isNarrowHtmlReviewViewport()) {
        this.openHtmlMobileRail();
      }
      const panel = this.shadowRoot?.querySelector(
        'scion-html-review-panel'
      ) as HTMLReviewPanelElement | null;
      void panel?.openTargetScope({
        groupKey: bubble.groupKey,
        targetLabel: bubble.targetLabel,
        threadIds: [...bubble.threadIds],
        pendingIds: [...bubble.pendingIds],
      });
      return;
    }
    const only = bubble.items[0];
    if (only) {
      this.activateHtmlBubbleItem(only);
    }
  }

  private activateHtmlBubbleItem(item: HTMLOverlayBubbleItem): void {
    this.htmlPreviewBubbleId = null;
    if (this.isNarrowHtmlReviewViewport()) {
      this.openHtmlMobileRail();
    }
    const panel = this.shadowRoot?.querySelector(
      'scion-html-review-panel'
    ) as HTMLReviewPanelElement | null;
    if (item.kind === 'thread') {
      this.htmlSelectedThreadId = item.id;
      this.htmlSelectedPendingId = null;
      this.recomputeHtmlOverlay();
      void panel?.selectThreadById(item.id);
    } else if (item.threadId) {
      this.htmlSelectedThreadId = item.threadId;
      this.htmlSelectedPendingId = item.id;
      this.recomputeHtmlOverlay();
      void panel?.selectThreadById(item.threadId);
    } else {
      this.htmlSelectedThreadId = null;
      this.htmlSelectedPendingId = item.id;
      this.recomputeHtmlOverlay();
      panel?.focusPendingItem(item.id);
    }
  }

  private renderHtmlBubblePopover(bubble: HTMLOverlayBubble): TemplateResult | typeof nothing {
    const rect = this.htmlFrameEl?.getBoundingClientRect();
    const fw = rect?.width || this.htmlFrameEl?.offsetWidth || 640;
    const fh = rect?.height || this.htmlFrameEl?.offsetHeight || 480;
    const pos = this.htmlClampPopoverFn
      ? this.htmlClampPopoverFn(bubble.left, bubble.top, fw, fh)
      : { left: Math.max(6, bubble.left - 268), top: Math.max(6, bubble.top) };
    const shown = bubble.items.slice(0, 3);
    const extra = Math.max(0, bubble.items.length - shown.length);

    return html`
      <div
        class="html-bubble-popover"
        role="tooltip"
        aria-label=${`Comments on ${bubble.targetLabel}`}
        data-popover-mode="preview"
        style=${`left:${Math.round(pos.left)}px;top:${Math.round(pos.top)}px;`}
      >
        <div class="html-bubble-popover-title">
          <span>${bubble.targetLabel}</span>
        </div>
        ${shown.map(
          (item) => html`
            <div class="html-bubble-preview-item">
              <span class="html-bubble-preview-author ${item.kind === 'pending' ? 'private' : ''}">
                ${item.authorLabel}${item.quoteChanged ? ' · Original text changed' : ''}
              </span>
              <span class="html-bubble-preview-snippet">${item.snippet}</span>
            </div>
          `
        )}
        ${extra > 0
          ? html`<span class="html-bubble-preview-author">+${extra} more</span>`
          : nothing}
      </div>
    `;
  }

  private renderHtmlOverlay(): TemplateResult | undefined {
    if (!this.htmlReviewOpen || this.viewExpired) return undefined;
    const hasPersistent =
      this.htmlOverlayModel.marks.length > 0 || this.htmlOverlayModel.bubbles.length > 0;
    const hasTransient = this.htmlHighlightRects.length > 0 || this.htmlFloatingPos !== null;
    if (!hasPersistent && !hasTransient) return undefined;

    const previewBubble = this.htmlPreviewBubbleId
      ? (this.htmlOverlayModel.bubbles.find((b) => b.id === this.htmlPreviewBubbleId) ?? null)
      : null;

    return html`<div class="html-highlight-layer">
      ${this.htmlOverlayModel.marks.map((mark) =>
        mark.rects.map(
          (r) =>
            html`<div
              class="html-mark-box ${mark.kind} ${mark.isPrivateOnly
                ? 'private'
                : ''} ${mark.emphasized !== 'none' ? `emphasized-${mark.emphasized}` : ''}"
              data-mark-kind=${mark.kind}
              data-mark-private=${mark.isPrivateOnly ? 'true' : 'false'}
              data-mark-emphasis=${mark.emphasized}
              aria-hidden="true"
              style=${`left:${Math.round(r.x)}px;top:${Math.round(r.y)}px;width:${Math.round(r.width)}px;height:${Math.round(r.height)}px;`}
            ></div>`
        )
      )}
      ${this.htmlOverlayModel.bubbles.map((b) => {
        const privateOnly = b.sharedCount === 0 && b.privateCount > 0;
        const label =
          b.sharedCount > 0 && b.privateCount > 0
            ? `${b.sharedCount} open, ${b.privateCount} private pending on ${b.targetLabel}`
            : privateOnly
              ? `${b.privateCount} private pending on ${b.targetLabel}`
              : `${b.sharedCount} open on ${b.targetLabel}`;
        return html`<button
          type="button"
          class="html-comment-bubble ${privateOnly ? 'private-only' : ''} ${b.emphasized !== 'none'
            ? `emphasized-${b.emphasized}`
            : ''}"
          data-bubble-id=${b.id}
          data-shared-count=${String(b.sharedCount)}
          data-private-count=${String(b.privateCount)}
          aria-label=${label}
          style=${`left:${Math.round(b.left)}px;top:${Math.round(b.top)}px;`}
          @mouseenter=${(): void => {
            this.htmlPreviewBubbleId = b.id;
          }}
          @mouseleave=${(): void => {
            if (this.htmlPreviewBubbleId === b.id) this.htmlPreviewBubbleId = null;
          }}
          @focus=${(): void => {
            this.htmlPreviewBubbleId = b.id;
          }}
          @blur=${(): void => {
            if (this.htmlPreviewBubbleId === b.id) this.htmlPreviewBubbleId = null;
          }}
          @click=${(): void => this.onHtmlBubbleActivate(b)}
        >
          <sl-icon name=${privateOnly ? 'lock' : 'chat-left-text'}></sl-icon>
          ${b.sharedCount > 0 ? html`<span>${b.sharedCount}</span>` : nothing}
          ${b.privateCount > 0
            ? html`<span class=${b.sharedCount > 0 ? 'html-bubble-private-pill' : ''}>
                ${b.sharedCount > 0
                  ? html`<sl-icon name="lock"></sl-icon>`
                  : nothing}${b.privateCount}
              </span>`
            : nothing}
        </button>`;
      })}
      ${previewBubble ? this.renderHtmlBubblePopover(previewBubble) : nothing}
      ${!this.htmlHasVisibleLayout
        ? this.htmlHighlightRects.map(
            (r) =>
              html`<div
                class="html-highlight-box ${this.htmlHighlightStyle}"
                aria-hidden="true"
                style=${`left:${Math.round(r.x)}px;top:${Math.round(r.y)}px;width:${Math.round(r.width)}px;height:${Math.round(r.height)}px;`}
              ></div>`
          )
        : nothing}
      ${this.htmlFloatingPos && this.htmlTextSelection
        ? html`<button
            type="button"
            class="html-floating-add-btn"
            style=${`left:${Math.round(this.htmlFloatingPos.left)}px;top:${Math.round(this.htmlFloatingPos.top)}px;`}
            @click=${this.onHtmlFloatingAddComment}
            @keydown=${(e: KeyboardEvent) => {
              if (e.key === 'Escape') {
                this.htmlTextSelection = null;
                this.htmlFloatingPos = null;
              }
            }}
          >
            Add comment
          </button>`
        : nothing}
    </div>`;
  }

  private renderHtmlView(v: ArtifactVersion, f: ArtifactFile): TemplateResult {
    const count = v.files.filter((x) => !isRemoteFile(x)).length;
    const owner = this.label(this.data!.artifact.ownerKind, this.data!.artifact.ownerRef);
    const activeFilePath = this.htmlCurrentFile || this.htmlTargetFile?.path || f.path;
    const canComment = this.htmlPanelState.canComment;
    const pendingCount = this.htmlPanelState.pendingItems.length;
    const openCount = this.htmlPanelState.openThreads.length;

    if (this.viewError) {
      return html`<div class="error-state">
        <sl-icon name="exclamation-triangle"></sl-icon>
        <p>${this.viewError}</p>
        <sl-button size="small" @click=${(): void => void this.loadView(v.seq)}>Retry</sl-button>
      </div>`;
    }
    if (!this.view) {
      return html`<div class="loading-state"><sl-spinner></sl-spinner></div>`;
    }
    return html`
      ${this.view.remoteImages && !this.htmlReviewExpanded && !this.appExpanded
        ? html`<sl-alert class="notice" variant="warning" open>
            <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
            Remote images are not loaded in HTML artifacts; include them in the bundle.
          </sl-alert>`
        : nothing}
      ${this.viewExpired
        ? html`<sl-alert class="notice expired" variant="neutral" open>
            <sl-icon slot="icon" name="clock-history"></sl-icon>
            This view has expired.
            <sl-button size="small" @click=${(): void => void this.loadView(v.seq)}
              >Reload view</sl-button
            >
          </sl-alert>`
        : nothing}
      <div
        class="html-review-workspace ${this.htmlReviewExpanded || this.appExpanded
          ? 'expanded'
          : ''}"
      >
        ${this.htmlReviewExpanded
          ? html`
              <div
                class="html-expanded-toolbar"
                role="toolbar"
                aria-label="Expanded HTML review toolbar"
              >
                <div class="html-expanded-meta">
                  <span class="html-expanded-title">${this.data!.artifact.title}</span>
                  <span>v${v.seq} · ${activeFilePath}</span>
                  <span>Published by ${owner}</span>
                  <span class="html-expanded-sandbox">
                    <sl-icon name="shield-lock"></sl-icon>
                    Sandboxed
                  </span>
                </div>
                <div class="html-expanded-actions">
                  ${this.renderAppModeControl(v)}
                  ${canComment
                    ? html`<sl-button
                        size="small"
                        class="html-toolbar-add-comment"
                        variant=${this.htmlReviewArmed ? 'primary' : 'default'}
                        ?disabled=${this.htmlPanelState.busy || this.viewExpired}
                        @click=${this.onHtmlToolbarAddComment}
                      >
                        <sl-icon slot="prefix" name="plus-lg"></sl-icon>
                        ${this.htmlReviewArmed
                          ? 'Click an element…'
                          : this.htmlHelperReady
                            ? 'Add comment'
                            : 'Add page comment'}
                      </sl-button>`
                    : nothing}
                  <button
                    type="button"
                    class="html-toggle-btn html-show-feedback-toggle"
                    aria-pressed=${this.htmlShowFeedback ? 'true' : 'false'}
                    @click=${this.toggleHtmlShowFeedback}
                  >
                    <sl-icon name=${this.htmlShowFeedback ? 'eye' : 'eye-slash'}></sl-icon>
                    Show feedback
                  </button>
                  ${canComment && pendingCount > 0
                    ? html`<sl-button
                        size="small"
                        variant="primary"
                        class="html-expanded-submit"
                        ?disabled=${this.htmlPanelState.busy}
                        @click=${this.onHtmlToolbarSubmit}
                      >
                        Submit ${pendingCount}
                      </sl-button>`
                    : nothing}
                  <button
                    type="button"
                    class="html-toggle-btn html-rail-sheet-toggle"
                    aria-pressed=${this.htmlMobileRailOpen ? 'true' : 'false'}
                    @click=${(e: Event): void => {
                      if (this.htmlMobileRailOpen) {
                        this.closeHtmlMobileRail(true);
                      } else {
                        this.openHtmlMobileRail(
                          e.currentTarget instanceof HTMLElement ? e.currentTarget : null
                        );
                      }
                    }}
                  >
                    <sl-icon name="chat-left-text"></sl-icon>
                    Discussion (${openCount + pendingCount})
                  </button>
                  ${this.standaloneMode
                    ? html`<sl-button
                        size="small"
                        class="standalone-open-view"
                        @click=${(): void => this.openStandaloneHtml(f)}
                      >
                        <sl-icon slot="prefix" name="box-arrow-up-right"></sl-icon>
                        Open in full view
                      </sl-button>`
                    : html`<sl-button
                        size="small"
                        class="html-open-new-tab"
                        href=${this.htmlOpenInNewTabHref(v)}
                        target="_blank"
                        rel="noopener noreferrer"
                      >
                        <sl-icon slot="prefix" name="box-arrow-up-right"></sl-icon>
                        Open in new tab
                      </sl-button>`}
                  <sl-button
                    size="small"
                    class="html-exit-expanded"
                    @click=${(): void => this.setHtmlReviewExpanded(false, true)}
                  >
                    <sl-icon slot="prefix" name="arrows-angle-contract"></sl-icon>
                    Exit expanded view
                  </sl-button>
                </div>
              </div>
            `
          : this.appExpanded
            ? html`
                <div
                  class="html-expanded-toolbar app-expanded-toolbar"
                  role="toolbar"
                  aria-label="Expanded app toolbar"
                >
                  <div class="html-expanded-meta">
                    <span class="html-expanded-title">${this.data!.artifact.title}</span>
                    <span>v${v.seq} · ${activeFilePath}</span>
                    <span>Published by ${owner}</span>
                    <span class="html-expanded-sandbox">
                      <sl-icon name="shield-lock"></sl-icon>
                      Sandboxed
                    </span>
                  </div>
                  <div class="html-expanded-actions">
                    ${this.renderLiveControls()} ${this.renderAppModeControl(v)}
                    ${!this.standaloneMode
                      ? html`<sl-button
                          size="small"
                          class="html-fullscreen-btn"
                          @click=${this.fullScreen}
                        >
                          <sl-icon
                            slot="prefix"
                            name=${this.htmlFullscreen
                              ? 'arrows-angle-contract'
                              : 'arrows-fullscreen'}
                          ></sl-icon>
                          ${this.htmlFullscreen ? 'Exit full screen' : 'Full screen'}
                        </sl-button>`
                      : nothing}
                    <sl-button
                      size="small"
                      class="app-exit-expanded"
                      @click=${(): void => this.setAppExpanded(false, true)}
                    >
                      <sl-icon slot="prefix" name="arrows-angle-contract"></sl-icon>
                      Exit expanded view
                    </sl-button>
                  </div>
                </div>
              `
            : html`
                <div class="entry-bar">
                  <span
                    >${activeFilePath} ·
                    ${count === 1 ? '1 file' : `bundle of ${count} files`}</span
                  >
                  ${this.viewExpired
                    ? nothing
                    : html`<span class="buttons">
                        ${this.renderAppModeControl(v)}
                        ${isFeatureEnabled(ARTIFACTS_HTML_REVIEWS_FLAG)
                          ? html`<sl-button
                              size="small"
                              variant=${this.htmlReviewOpen ? 'primary' : 'default'}
                              class="html-review-toggle"
                              @click=${(): void => void this.toggleHtmlReview(v)}
                            >
                              <sl-icon slot="prefix" name="chat-left-text"></sl-icon>
                              ${this.htmlReviewOpen ? 'Review on' : 'Review'}
                            </sl-button>`
                          : nothing}
                        ${this.htmlReviewOpen && canComment
                          ? html`<sl-button
                              size="small"
                              class="html-toolbar-add-comment"
                              variant=${this.htmlReviewArmed ? 'primary' : 'default'}
                              ?disabled=${this.htmlPanelState.busy || this.viewExpired}
                              @click=${this.onHtmlToolbarAddComment}
                            >
                              <sl-icon slot="prefix" name="plus-lg"></sl-icon>
                              ${this.htmlReviewArmed
                                ? 'Click an element…'
                                : this.htmlHelperReady
                                  ? 'Add comment'
                                  : 'Add page comment'}
                            </sl-button>`
                          : nothing}
                        ${this.htmlReviewOpen
                          ? html`<button
                                type="button"
                                class="html-toggle-btn html-show-feedback-toggle"
                                aria-pressed=${this.htmlShowFeedback ? 'true' : 'false'}
                                @click=${this.toggleHtmlShowFeedback}
                              >
                                <sl-icon
                                  name=${this.htmlShowFeedback ? 'eye' : 'eye-slash'}
                                ></sl-icon>
                                Show feedback
                              </button>
                              ${canComment && pendingCount > 0
                                ? html`<sl-button
                                    size="small"
                                    variant="primary"
                                    class="html-toolbar-submit"
                                    ?disabled=${this.htmlPanelState.busy}
                                    @click=${this.onHtmlToolbarSubmit}
                                  >
                                    Submit ${pendingCount}
                                  </sl-button>`
                                : nothing}
                              <button
                                type="button"
                                class="html-toggle-btn html-rail-sheet-toggle"
                                aria-pressed=${this.htmlMobileRailOpen ? 'true' : 'false'}
                                @click=${(e: Event): void => {
                                  if (this.htmlMobileRailOpen) {
                                    this.closeHtmlMobileRail(true);
                                  } else {
                                    this.openHtmlMobileRail(
                                      e.currentTarget instanceof HTMLElement
                                        ? e.currentTarget
                                        : null
                                    );
                                  }
                                }}
                              >
                                <sl-icon name="chat-left-text"></sl-icon>
                                Discussion (${openCount + pendingCount})
                              </button>
                              <sl-button
                                size="small"
                                class="html-expand-toggle"
                                @click=${(): void => this.setHtmlReviewExpanded(true)}
                              >
                                <sl-icon slot="prefix" name="arrows-angle-expand"></sl-icon>
                                Expand review
                              </sl-button>`
                          : nothing}
                        ${this.standaloneMode
                          ? html`<sl-button
                              size="small"
                              class="standalone-open-view"
                              @click=${(): void => this.openStandaloneHtml(f)}
                            >
                              <sl-icon slot="prefix" name="box-arrow-up-right"></sl-icon>
                              Open in full view
                            </sl-button>`
                          : html`${!this.htmlReviewOpen
                                ? html`<sl-button
                                    size="small"
                                    class="html-fullscreen-btn"
                                    @click=${this.fullScreen}
                                  >
                                    <sl-icon
                                      slot="prefix"
                                      name=${this.htmlFullscreen
                                        ? 'arrows-angle-contract'
                                        : 'arrows-fullscreen'}
                                    ></sl-icon>
                                    ${this.htmlFullscreen ? 'Exit full screen' : 'Full screen'}
                                  </sl-button>`
                                : nothing}
                              <sl-button
                                size="small"
                                class="html-open-new-tab"
                                href=${this.htmlOpenInNewTabHref(v)}
                                target="_blank"
                                rel="noopener noreferrer"
                              >
                                <sl-icon slot="prefix" name="box-arrow-up-right"></sl-icon>
                                Open in new tab
                              </sl-button>`}
                      </span>`}
                </div>
              `}
        <div
          class=${this.htmlReviewOpen
            ? `html-review-layout ${this.htmlReviewExpanded ? 'expanded' : ''}`
            : 'html-frame-stage'}
        >
          ${renderUntrustedViewFrame({
            url: this.resolvedHtmlFrameUrl(v),
            title: this.data!.artifact.title,
            owner,
            onLoad: this.onHtmlFrameLoad,
            overlay: this.renderHtmlOverlay(),
          })}
          ${this.htmlReviewOpen && this.htmlMobileRailOpen
            ? html`<div
                class="html-rail-sheet-backdrop"
                @click=${(): void => {
                  this.closeHtmlMobileRail(true);
                }}
              ></div>`
            : nothing}
          ${this.htmlReviewOpen && this.htmlReviewReady
            ? html`<div class="html-review-rail ${this.htmlMobileRailOpen ? 'sheet-open' : ''}">
                <div class="html-rail-sheet-header">
                  <span>Discussion</span>
                  <button
                    type="button"
                    class="html-toggle-btn"
                    aria-label="Close discussion sheet"
                    @click=${(): void => {
                      this.closeHtmlMobileRail(true);
                    }}
                  >
                    <sl-icon name="x-lg"></sl-icon>
                  </button>
                </div>
                <scion-html-review-panel
                  .artifactId=${this.data!.artifact.id}
                  .viewedSeq=${v.seq}
                  .entryPath=${v.entryPath}
                  .ownerLabel=${owner}
                  .armed=${this.htmlReviewArmed}
                  .helperReady=${this.htmlHelperReady}
                  .hasVisibleLayout=${this.htmlHasVisibleLayout}
                  ?expanded=${this.htmlReviewExpanded}
                  .initialThreadId=${this.htmlReviewIntentThread ?? ''}
                  .themeChoice=${this.htmlReviewTheme}
                  .activeTextSelection=${this.htmlTextSelection}
                  .mentionsEnabled=${this.canPublish || this.canReviewOnly}
                  .appVersion=${Boolean(this.appState?.appVersionDetected)}
                  .agents=${this.mentionAgents}
                  .members=${this.mentionMembers}
                  @mention-search=${(e: CustomEvent<{ query: string }>): void => {
                    this.onMentionSearch(e.detail.query);
                  }}
                  @html-review-state=${this.onHtmlPanelState}
                  @html-review-hover=${this.onHtmlPanelHover}
                  @html-review-select=${this.onHtmlPanelSelect}
                  @html-review-arm-toggle=${this.onHtmlArmToggle}
                  @html-review-locate=${this.onHtmlLocate}
                  @html-review-request-block-text=${this.onHtmlRequestBlockText}
                  @html-review-navigate-version=${this.onHtmlNavigateVersion}
                  @html-review-theme=${this.onHtmlTheme}
                  @html-review-close=${this.teardownHtmlReview}
                ></scion-html-review-panel>
              </div>`
            : nothing}
        </div>
        ${this.appState?.panelOpen
          ? html`<scion-app-panel
              .artifactId=${this.data!.artifact.id}
              .viewedSeq=${v.seq}
              .isCurrentVersion=${v.seq === this.data!.artifact.currentSeq}
              .ownerDisplayName=${this.appState.ownerDisplayName}
              .ownerAvailability=${this.appState.ownerAvailability}
              .ownerWaking=${this.appState.ownerWaking || this.liveReadiness?.phase === 'waking'}
              .liveChecking=${this.liveReadiness?.phase === 'checking'}
              .ownerResuming=${this.liveReadiness?.phase === 'resuming'}
              .actions=${this.appState.actions}
              .appEnabled=${this.appState.appEnabled}
              .bridgeReady=${this.appState.bridgeReady}
              .bridgeTimedOut=${this.appState.bridgeTimedOut}
              .appSupported=${this.appState.appSupported}
              .diagnostic=${this.appState.diagnostic}
              .bindingExpired=${this.appState.bindingExpired}
              .sessionRecovering=${this.appState.sessionRecovering}
              .sessionRecoveryError=${this.appState.sessionRecoveryError}
              .activeRequest=${this.appState.activeRequest}
              .polling=${this.appState.polling}
              .statusError=${this.appState.statusError}
              .stateDeclared=${this.appState.stateDeclared}
              .autoConfirm=${this.appState.autoConfirm}
              .autoConfirmPausedReason=${this.appState.autoConfirmPausedReason}
              .canModify=${this.appState.canModify}
              .modifyComposerOpen=${this.appState.modifyComposerOpen}
              .modifySubmitting=${this.appState.modifySubmitting}
              .modifyError=${this.appState.modifyError}
              .availableSeq=${this.latestSeq > v.seq ? this.latestSeq : 0}
              .liveRefreshEnabled=${this.canShowLiveToggle}
              .liveRefreshActive=${this.liveEnabled}
              .deferredReload=${this.liveEnabled &&
              this.seq === 0 &&
              this.pendingLiveReloadSeq > v.seq}
              .refreshing=${this.refreshing}
              @app-panel-close=${this.onAppPanelClose}
              @app-panel-retry=${(): void => void this.appController?.refreshActiveRequestStatus()}
              @app-panel-refresh-session=${(): void => void this.appController?.refreshBinding()}
              @app-panel-autoconfirm-change=${(e: CustomEvent<{ enabled: boolean }>): void =>
                this.appController?.setAutoConfirm(Boolean(e.detail?.enabled))}
              @app-modify-open=${(): void => this.appController?.openModifyComposer()}
              @app-modify-close=${(): void => this.appController?.closeModifyComposer()}
              @app-modify-submit=${(e: CustomEvent<{ instructions: string }>): void =>
                void this.appController?.submitModifyRequest(e.detail?.instructions ?? '')}
              @app-live-toggle=${this.onToggleLive}
              @app-live-reload=${this.onLiveReloadClick}
            ></scion-app-panel>`
          : nothing}
        ${this.appState?.pendingProposal
          ? html`<scion-app-confirm-dialog
              ?open=${true}
              .proposal=${this.appState.pendingProposal}
              .submitting=${this.appState.submitting}
              .unavailableRetry=${this.appState.unavailableRetry}
              .errorMessage=${this.appState.dialogError}
              .returnFocusTo=${this.getAppFocusReturnTarget()}
              @app-confirm-submit=${(): void => void this.appController?.confirmProposal()}
              @app-confirm-retry=${(): void => void this.appController?.manualRetryProposal()}
              @app-confirm-cancel=${(): void =>
                this.appController?.cancelPendingProposal('user_declined')}
            ></scion-app-confirm-dialog>`
          : nothing}
      </div>
    `;
  }

  private clearHtmlReviewOverlays(): void {
    this.htmlHighlightRects = [];
    this.htmlHighlightStyle = 'durable';
    this.htmlTextSelection = null;
    this.htmlFloatingPos = null;
    this.htmlVisibleLayout = null;
    this.htmlOverlayModel = { marks: [], bubbles: [] };
    this.htmlSelectedThreadId = null;
    this.htmlSelectedPendingId = null;
    this.htmlHoveredThreadId = null;
    this.htmlHoveredPendingId = null;
    this.htmlPreviewBubbleId = null;
    const panel = this.shadowRoot?.querySelector(
      'scion-html-review-panel'
    ) as HTMLReviewPanelElement | null;
    panel?.clearTargetScope(false);
  }

  private recomputeHtmlOverlay(): void {
    if (!this.htmlReviewOpen || !this.htmlComputeOverlayFn || !this.htmlVisibleLayout) {
      this.htmlOverlayModel = { marks: [], bubbles: [] };
      return;
    }
    const v = this.data?.version;
    if (!v) {
      this.htmlOverlayModel = { marks: [], bubbles: [] };
      return;
    }
    const rect = this.htmlFrameEl?.getBoundingClientRect();
    const frameWidth = rect?.width || this.htmlFrameEl?.offsetWidth || 0;
    const frameHeight = rect?.height || this.htmlFrameEl?.offsetHeight || 0;
    const currentFile = this.htmlCurrentFile || this.htmlTargetFile?.path || v.entryPath;
    const next = this.htmlComputeOverlayFn({
      layout: this.htmlVisibleLayout,
      currentFile,
      viewedSeq: v.seq,
      validTargets: this.htmlPanelState.validTargets,
      openThreads: this.htmlPanelState.openThreads,
      pendingItems: this.htmlPanelState.pendingItems,
      frameWidth,
      frameHeight,
      selectedThreadId: this.htmlSelectedThreadId,
      selectedPendingId: this.htmlSelectedPendingId,
      hoveredThreadId: this.htmlHoveredThreadId,
      hoveredPendingId: this.htmlHoveredPendingId,
      showFeedback: this.htmlShowFeedback,
      appVersion: Boolean(this.appState?.appVersionDetected),
    });
    this.htmlOverlayModel = next;
    if (this.htmlPreviewBubbleId && !next.bubbles.some((b) => b.id === this.htmlPreviewBubbleId)) {
      this.htmlPreviewBubbleId = null;
    }
  }

  private onHtmlKeyDown = (e: KeyboardEvent): void => {
    if (!this.htmlReviewOpen || e.key !== 'Escape') return;
    // Let open modal dialogs handle Escape first.
    const panel = this.shadowRoot?.querySelector('scion-html-review-panel');
    const panelOpenDialog = panel?.shadowRoot?.querySelector(
      'scion-review-note-dialog, scion-review-submit-dialog'
    );
    if (panelOpenDialog?.shadowRoot?.querySelector('sl-dialog[open]')) {
      return;
    }
    if (this.htmlPreviewBubbleId) {
      e.preventDefault();
      this.htmlPreviewBubbleId = null;
      return;
    }
    if (this.htmlMobileRailOpen) {
      e.preventDefault();
      this.closeHtmlMobileRail(true);
      return;
    }
    if (this.htmlReviewArmed || this.htmlTextSelection) {
      e.preventDefault();
      this.htmlReviewArmed = false;
      this.htmlTextSelection = null;
      this.htmlFloatingPos = null;
      this.htmlBridge?.cancel();
      return;
    }
    if (this.appState?.pendingProposal) {
      return;
    }
    if (this.htmlReviewExpanded) {
      e.preventDefault();
      this.setHtmlReviewExpanded(false, true);
      return;
    }
    if (this.htmlSelectedThreadId || this.htmlSelectedPendingId) {
      e.preventDefault();
      this.htmlSelectedThreadId = null;
      this.htmlSelectedPendingId = null;
      this.recomputeHtmlOverlay();
    }
  };

  private teardownHtmlReview = (): void => {
    window.removeEventListener('keydown', this.onHtmlKeyDown);
    this.stopHtmlSheetViewportTracking();
    this.htmlMobileRailOpen = false;
    this.htmlDrawerReturnFocusEl = null;
    this.htmlDrawerScrollSnapshot = null;
    if (this.htmlReviewExpanded) {
      const wasImmersive = this.isImmersiveExpanded;
      this.htmlReviewExpanded = false;
      this.removeAttribute('html-review-expanded');
      const nowImmersive = this.isImmersiveExpanded;
      if (wasImmersive !== nowImmersive) {
        this.dispatchImmersiveMode(nowImmersive);
      }
    }
    this.htmlReviewGen++;
    this.htmlReviewOpen = false;
    this.htmlReviewArmed = false;
    this.htmlHelperReady = false;
    this.htmlHasVisibleLayout = false;
    this.htmlCurrentFile = '';
    this.htmlPanelState = {
      canComment: false,
      busy: false,
      openThreads: [],
      validTargets: [],
      pendingItems: [],
      activeThreadId: null,
    };
    this.clearHtmlReviewOverlays();
    this.appController?.setReviewGestureBlocking(false);
    this.appController?.cancelPendingProposal('mode_change');
    this.appController?.setReviewBridge(null, false);
    this.htmlBridge?.destroy();
    this.htmlBridge = null;
  };

  private async toggleHtmlReview(v: ArtifactVersion, startExpanded = false): Promise<void> {
    if (this.htmlReviewOpen) {
      const panel = this.shadowRoot?.querySelector(
        'scion-html-review-panel'
      ) as HTMLReviewPanelElement | null;
      if (panel?.hasPendingWork) {
        if (this.isNarrowHtmlReviewViewport() && !this.htmlMobileRailOpen) {
          this.openHtmlMobileRail();
          await this.awaitHtmlDiscussionLayout();
        }
        const allow = await panel.requestLeave('collapse');
        if (!allow) return;
      }
      this.teardownHtmlReview();
      return;
    }
    await this.openHtmlReview(v, startExpanded);
  }

  private async openHtmlReview(v: ArtifactVersion, startExpanded = false): Promise<void> {
    if (this.htmlReviewOpen) {
      if (startExpanded && !this.htmlReviewExpanded) {
        this.setHtmlReviewExpanded(true);
      }
      return;
    }
    const gen = ++this.htmlReviewGen;
    this.htmlReviewOpen = true;
    this.htmlShowFeedback = true;
    this.htmlCurrentFile = this.htmlTargetFile?.path || v.entryPath;
    window.addEventListener('keydown', this.onHtmlKeyDown);
    if (startExpanded) {
      this.setHtmlReviewExpanded(true);
    }
    void this.ensureMentionRoster();
    const loaded = await loadHTMLReview();
    if (gen !== this.htmlReviewGen || !this.htmlReviewOpen) return;
    this.htmlReviewReady = true;
    this.htmlClampFn = loaded.clampFloatingButtonPosition;
    this.htmlComputeOverlayFn = loaded.computeHTMLOverlay;
    this.htmlClampPopoverFn = loaded.clampPopoverPosition;
    const bridge = loaded.createBridge({
      onReady: (file, caps) => {
        this.htmlHelperReady = true;
        if (file) this.htmlCurrentFile = file;
        this.htmlHasVisibleLayout = caps.includes('visible-layout');
      },
      onVisibleLayout: (ev) => {
        this.htmlHasVisibleLayout = true;
        this.htmlCurrentFile = ev.file;
        this.htmlVisibleLayout = ev;
        this.recomputeHtmlOverlay();
      },
      onVisibleLayoutRejected: () => {
        this.htmlVisibleLayout = null;
        this.htmlPreviewBubbleId = null;
        this.recomputeHtmlOverlay();
      },
      onSelection: (sel) => {
        this.appController?.setReviewGestureBlocking(true, 'review_selection');
        const wasArmed = this.htmlReviewArmed;
        if (!this.htmlPanelState.canComment || this.viewExpired) {
          this.htmlReviewArmed = false;
          return;
        }
        // On narrow viewports with a closed drawer, require explicit host arming
        // so an unsolicited iframe selection message cannot open the drawer or composer.
        if (!wasArmed && this.isNarrowHtmlReviewViewport() && !this.htmlMobileRailOpen) {
          return;
        }
        this.htmlReviewArmed = false;
        this.htmlTextSelection = null;
        this.htmlFloatingPos = null;
        this.htmlHighlightStyle = sel.tag ? 'durable' : 'untagged';
        this.htmlHighlightRects = sel.rects;
        void this.handleHtmlElementSelection(sel, wasArmed);
      },
      onTextSelection: (sel) => {
        if (sel.cleared) {
          this.htmlTextSelection = null;
          this.htmlFloatingPos = null;
          this.appController?.setReviewGestureBlocking(this.htmlReviewArmed);
          return;
        }
        this.appController?.setReviewGestureBlocking(true, 'review_text_selection');
        this.htmlTextSelection = sel;
        if (sel.anchorRect && this.htmlFrameEl && this.htmlClampFn) {
          const rect = this.htmlFrameEl.getBoundingClientRect();
          this.htmlFloatingPos = this.htmlClampFn(sel.anchorRect, rect.width, rect.height);
        } else {
          this.htmlFloatingPos = null;
        }
      },
      onGeometry: (geom) => {
        if (geom.missing || geom.ambiguous) {
          this.htmlHighlightRects = [];
        } else {
          this.htmlHighlightStyle = geom.highlightStyle ?? (geom.tag ? 'durable' : 'untagged');
          this.htmlHighlightRects = geom.rects;
        }
        const panel = this.shadowRoot?.querySelector(
          'scion-html-review-panel'
        ) as HTMLReviewPanelElement | null;
        panel?.handleGeometryFeedback(geom);
      },
      onBlockText: (ev) => {
        const panel = this.shadowRoot?.querySelector(
          'scion-html-review-panel'
        ) as HTMLReviewPanelElement | null;
        panel?.handleBlockTextForVerification(ev);
      },
      onCancelled: () => {
        this.htmlReviewArmed = false;
        this.htmlHighlightRects = [];
        this.htmlTextSelection = null;
        this.htmlFloatingPos = null;
      },
    });
    bridge.setAllowedFiles(
      v.files
        .filter((x) => !isRemoteFile(x) && x.mediaType.toLowerCase() === 'text/html')
        .map((x) => x.path)
    );
    this.htmlBridge = bridge;
    const iframe =
      this.htmlFrameEl ??
      (this.shadowRoot?.querySelector('.untrusted iframe') as HTMLIFrameElement | null);
    if (iframe) {
      this.htmlFrameEl = iframe;
      const canShareAppPort =
        this.isAppBundleCandidate(v) &&
        !this.appState?.bridgeTimedOut &&
        !(this.appState?.bridgeReady && !this.appState.reviewSupported);
      if (canShareAppPort) {
        this.appController?.cancelPendingProposal('mode_change');
        if (this.appController) {
          this.appController.setReviewBridge(bridge, true);
          bridge.enable();
        } else {
          void this.mountArtifactApp(iframe, v);
        }
      } else {
        this.appController?.cancelPendingProposal('mode_change');
        bridge.attach(iframe, this.htmlReviewTheme);
      }
    }
  }

  private onHtmlPanelState = (e: Event): void => {
    const detail = (e as CustomEvent<HTMLReviewPanelStateSnapshot>).detail;
    if (!detail) return;
    this.htmlPanelState = detail;
    this.recomputeHtmlOverlay();
  };

  private onHtmlPanelHover = (e: Event): void => {
    const detail = (e as CustomEvent<{ threadId: string | null; pendingId: string | null }>).detail;
    if (!detail) return;
    this.htmlHoveredThreadId = detail.threadId;
    this.htmlHoveredPendingId = detail.pendingId;
    this.recomputeHtmlOverlay();
  };

  private onHtmlPanelSelect = (e: Event): void => {
    const detail = (e as CustomEvent<{ threadId: string | null; pendingId: string | null }>).detail;
    if (!detail) return;
    // Clear hover state on selection so unmounting the clicked card (which does not
    // dispatch mouseleave in Firefox) transitions emphasis cleanly to selected.
    this.htmlHoveredThreadId = null;
    this.htmlHoveredPendingId = null;
    this.htmlSelectedThreadId = detail.threadId;
    this.htmlSelectedPendingId = detail.pendingId;
    this.recomputeHtmlOverlay();
  };

  private async handleHtmlElementSelection(
    sel: HTMLSelectionEvent,
    wasArmed: boolean
  ): Promise<void> {
    if (!this.htmlPanelState.canComment || this.viewExpired) return;
    const expectedGen = this.htmlReviewGen;
    const expectedArtifactId = this.data?.artifact.id ?? '';
    const expectedSeq = this.data?.version?.seq ?? 0;
    const expectedFile =
      this.htmlCurrentFile || this.htmlTargetFile?.path || this.data?.version?.entryPath || '';
    if (wasArmed && this.isNarrowHtmlReviewViewport() && !this.htmlMobileRailOpen) {
      this.openHtmlMobileRail();
      await this.awaitHtmlDiscussionLayout();
    }
    if (
      !this.isConnected ||
      !this.htmlReviewOpen ||
      this.viewExpired ||
      this.htmlReviewGen !== expectedGen ||
      (this.data?.artifact.id ?? '') !== expectedArtifactId ||
      (this.data?.version?.seq ?? 0) !== expectedSeq ||
      !this.htmlPanelState.canComment
    ) {
      return;
    }
    const currentFile =
      this.htmlCurrentFile || this.htmlTargetFile?.path || this.data?.version?.entryPath || '';
    if (currentFile !== expectedFile || (sel.file && sel.file !== currentFile)) {
      return;
    }
    const panel = this.shadowRoot?.querySelector(
      'scion-html-review-panel'
    ) as HTMLReviewPanelElement | null;
    if (!panel || !panel.isConnected) return;
    await panel.updateComplete;
    await panel.handleFrameSelection(sel);
  }

  private onHtmlFloatingAddComment = (e: Event): void => {
    void this.activateHtmlTextSelectionComment(e);
  };

  private onHtmlFrameLoad = (e: Event): void => {
    const iframe = e.target as HTMLIFrameElement | null;
    if (!iframe) return;
    this.htmlFrameEl = iframe;
    this.htmlHelperReady = false;
    this.htmlHasVisibleLayout = false;
    this.clearHtmlReviewOverlays();
    const v = this.data?.version;
    if (v && this.isAppBundleCandidate(v)) {
      void this.mountArtifactApp(iframe, v);
      return;
    }
    this.teardownArtifactApp('non_app_frame');
    if (this.htmlReviewOpen && this.htmlBridge) {
      this.htmlBridge.attach(iframe, this.htmlReviewTheme);
    }
  };

  private isAppBundleCandidate(v: ArtifactVersion): boolean {
    if (!isFeatureEnabled(ARTIFACTS_APPS_FLAG)) return false;
    return v.files.some((f) => !isRemoteFile(f) && f.path === 'scion-app.json');
  }

  private renderAppModeControl(v: ArtifactVersion) {
    const app = this.appState;
    if (!app || (!app.appVersionDetected && !app.bridgeTimedOut && !app.diagnostic)) {
      return nothing;
    }
    const commentGestureActive = this.htmlReviewArmed || Boolean(this.htmlTextSelection);
    let modeState = 'use';
    let modeClass = 'mode-use';
    let label = 'App panel';
    if (commentGestureActive) {
      modeState = 'comment-paused';
      modeClass = 'mode-comment-paused';
      label = 'App panel (Commenting)';
    } else if (app.bridgeTimedOut || app.diagnostic) {
      modeState = 'unavailable';
      modeClass = 'mode-unavailable';
      label = 'App panel · Unavailable';
    } else if (!app.isCurrentVersion) {
      modeState = 'history-only';
      modeClass = 'mode-unavailable';
      label = `App panel · History (v${v.seq})`;
    } else if (!app.appEnabled) {
      modeState = 'unavailable';
      modeClass = 'mode-unavailable';
      label = 'App panel';
    }
    const title = app.panelOpen ? 'Hide Scion app panel' : 'Show Scion app panel';
    const compactFeedback = describeCompactAppFeedback(app, this.liveReadiness?.phase);

    return html`<span class="app-toolbar-controls" data-app-toolbar-controls>
      <button
        type="button"
        class="html-toggle-btn app-mode-toggle ${modeClass}"
        aria-expanded=${app.panelOpen ? 'true' : 'false'}
        title=${title}
        data-app-mode-indicator=${modeState}
        @click=${this.onToggleAppPanel}
      >
        <sl-icon name="sliders"></sl-icon>
        <span>${label}</span>
        <sl-icon name=${app.panelOpen ? 'chevron-up' : 'chevron-down'}></sl-icon>
      </button>
      ${app.autoConfirm && app.appEnabled && app.isCurrentVersion
        ? html`<button
            type="button"
            class="app-confirm-off-btn"
            title="Confirmation is off. Click to turn confirmation on."
            aria-label="Confirm: Off — turn confirmation on"
            data-app-toolbar-confirm-off
            @click=${this.onRestoreConfirmOn}
          >
            <sl-icon name="shield-exclamation"></sl-icon>
            <span>Confirm: Off</span>
          </button>`
        : nothing}
      ${compactFeedback
        ? html`<span
            class="app-compact-status ${compactFeedback.variant}"
            role=${compactFeedback.variant === 'error' ? 'alert' : 'status'}
            aria-live="polite"
            title=${compactFeedback.detail}
            data-app-compact-status
            data-status-kind=${compactFeedback.variant}
          >
            <sl-icon name=${compactFeedback.icon}></sl-icon>
            <span class="app-compact-status-text">${compactFeedback.label}</span>
          </span>`
        : nothing}
      ${compactFeedback?.actionKind === 'reconnect' && compactFeedback.actionLabel
        ? html`<button
            type="button"
            class="app-reconnect-btn"
            title=${compactFeedback.detail}
            aria-label=${`${compactFeedback.actionLabel} app session`}
            data-app-toolbar-reconnect
            ?disabled=${app.sessionRecovering}
            @click=${this.onReconnectAppSession}
          >
            <sl-icon name="arrow-clockwise"></sl-icon>
            <span>${compactFeedback.actionLabel}</span>
          </button>`
        : nothing}
    </span>`;
  }

  private onRestoreConfirmOn = (): void => {
    this.appController?.setAutoConfirm(false);
  };

  private onReconnectAppSession = (): void => {
    void this.appController?.refreshBinding();
  };

  private getAppFocusReturnTarget(): HTMLElement | null {
    return (
      (this.shadowRoot?.querySelector('.app-mode-toggle') as HTMLElement | null) ??
      (this.shadowRoot?.querySelector('.html-review-toggle') as HTMLElement | null) ??
      (this.shadowRoot?.querySelector(
        '.entry-bar button, .entry-bar sl-button'
      ) as HTMLElement | null)
    );
  }

  private onToggleAppPanel = (): void => {
    if (!this.appController || !this.appState) return;
    if (this.appState.panelOpen) {
      this.appController.closePanel();
    } else {
      this.appController.openPanel();
      void this.updateComplete.then(async () => {
        const panel = this.shadowRoot?.querySelector('scion-app-panel') as
          | (HTMLElement & { updateComplete?: Promise<unknown> })
          | null;
        if (!panel) return;
        if (panel.updateComplete) {
          await panel.updateComplete;
        }
        if (panel.isConnected && typeof panel.scrollIntoView === 'function') {
          panel.scrollIntoView({ behavior: 'smooth', block: 'nearest' });
        }
      });
    }
  };

  private onAppPanelClose = (): void => {
    this.appController?.closePanel();
    void this.updateComplete.then(() => {
      this.getAppFocusReturnTarget()?.focus();
    });
  };

  private async mountArtifactApp(iframe: HTMLIFrameElement, v: ArtifactVersion): Promise<void> {
    const gen = ++this.appMountGen;
    const artifactId = this.data?.artifact.id ?? '';
    const currentSeq = this.data?.artifact.currentSeq ?? 0;
    if (!artifactId) return;
    const loaded = await loadArtifactAppModule();
    if (gen !== this.appMountGen || !this.isConnected || this.viewExpired) return;
    if ((this.data?.artifact.id ?? '') !== artifactId || (this.data?.version?.seq ?? 0) !== v.seq) {
      return;
    }
    if (!this.appController) {
      this.appController = loaded.createController((snap) => {
        const prevTimedOut = this.appState?.bridgeTimedOut ?? false;
        this.appState = snap;
        this.syncLiveFromAppSnapshot(snap);
        if (snap.observedCurrentSeq > 0) {
          this.noteSeq(snap.observedCurrentSeq);
          this.onLiveSeqObserved(snap.observedCurrentSeq);
        }
        if (
          snap.bridgeTimedOut &&
          !prevTimedOut &&
          this.htmlReviewOpen &&
          this.htmlBridge &&
          this.htmlFrameEl &&
          !this.htmlHelperReady
        ) {
          // Older review-only helper (scion-review-helper.js) never acknowledges
          // scion.app.v1:bootstrap. Detach the dead shared port and fall back to
          // standalone scion.review.v1 bootstrap so HTML review keeps working cleanly.
          this.appController?.setReviewBridge(null, false);
          this.htmlBridge.attach(this.htmlFrameEl, this.htmlReviewTheme);
        }
      });
    }
    const transition =
      this.pendingAppVersionTransition?.nextSeq === v.seq ? this.pendingAppVersionTransition : null;
    if (transition && !this.standaloneView) {
      this.pendingAppVersionTransition = null;
    }
    await this.appController.mount(iframe, {
      artifactId,
      seq: v.seq,
      isCurrentVersion: v.seq === currentSeq,
      viewerId: this.pageData?.user?.id ?? '',
      allowedFiles: v.files
        .filter((x) => !isRemoteFile(x) && x.mediaType.toLowerCase() === 'text/html')
        .map((x) => x.path),
      themeChoice: this.htmlReviewTheme,
      reviewBridge: this.htmlReviewOpen ? this.htmlBridge : null,
      reviewEnabled: this.htmlReviewOpen,
      ...(transition
        ? {
            previousSeq: transition.prevSeq,
            autoConfirmResetReason: transition.resetReason,
          }
        : {}),
    });
  }

  private teardownArtifactApp(reason: string): void {
    this.appMountGen++;
    if (this.appController) {
      this.appController.invalidate(reason);
    }
    this.appState = null;
  }

  private onHtmlArmToggle = (): void => {
    this.htmlReviewArmed = !this.htmlReviewArmed;
    this.appController?.setReviewGestureBlocking(
      this.htmlReviewArmed || Boolean(this.htmlTextSelection),
      'review_arm'
    );
    if (this.htmlReviewArmed) {
      this.htmlBridge?.arm();
    } else {
      this.htmlBridge?.cancel();
    }
  };

  private onHtmlLocate = (e: Event): void => {
    const detail = (e as CustomEvent<HTMLLocateRequest>).detail;
    if (!detail || (!detail.tag && (!detail.elementPath || detail.elementPath.length === 0))) {
      this.htmlHighlightRects = [];
      this.htmlBridge?.locate('', false);
      return;
    }
    this.htmlBridge?.locate(detail);
  };

  private onHtmlRequestBlockText = (e: Event): void => {
    const detail = (e as CustomEvent<{ tag: string }>).detail;
    if (detail?.tag) {
      this.htmlBridge?.requestBlockText(detail.tag);
    }
  };

  private onHtmlNavigateVersion = (e: Event): void => {
    const detail = (e as CustomEvent<{ seq: number }>).detail;
    if (detail && detail.seq > 0) {
      this.goToVersion(detail.seq);
    }
  };

  private onHtmlTheme = (e: Event): void => {
    const detail = (e as CustomEvent<{ theme: HTMLReviewThemeChoice }>).detail;
    if (!detail?.theme) return;
    this.htmlReviewTheme = detail.theme;
    this.htmlBridge?.setTheme(detail.theme);
    this.appController?.setTheme(detail.theme);
  };

  private canPreviewFile(f: ArtifactFile, v: ArtifactVersion): boolean {
    const kind = rendererFor(f.mediaType);
    if (kind === 'download') return false;
    if (kind === 'html') return f.path === v.entryPath;
    return true;
  }

  private get previewProjectId(): string {
    return this.data && this.data.artifact.scopeKind === 'project' && !this.data.scopeDeleted
      ? this.data.artifact.scopeRef
      : '';
  }

  private onArtifactOpenPreview(detail: ArtifactPreviewOpenDetail): void {
    if (detail.kind === 'attachment') {
      void this.openPreviewTarget({ kind: 'attachment', id: detail.id });
      return;
    }
    const projectId = this.previewProjectId;
    if (!projectId) return;
    void this.openPreviewTarget({
      kind: 'path',
      projectId,
      containerPath: detail.containerPath,
      location: detail.location,
      name: detail.name,
    });
  }

  /**
   * Lazily load `<scion-chat-file-preview>` on first preview click so
   * `chat-file-preview` stays out of the artifact page's static closure and
   * Rollup keeps `artifact-preview.ts` / `untrusted-view-frame.ts` separate
   * from `chat-file-preview` (preserving `review-editor`'s `chunkImports`
   * boundary in `bundle-budget.json`).
   */
  private async openPreviewTarget(target: PreviewTarget): Promise<void> {
    const gen = this.loadGen;
    const openGen = ++this.previewOpenGen;
    const artifactId = this.artifactId;
    try {
      await import('../shared/chat/chat-file-preview.js');
    } catch {
      return;
    }
    if (gen !== this.loadGen || openGen !== this.previewOpenGen || artifactId !== this.artifactId) {
      return;
    }
    this.previewFile = target;
  }

  private async openFilePreview(seq: number, path: string): Promise<void> {
    await this.openPreviewTarget({
      kind: 'artifact',
      id: this.artifactId,
      seq,
      name: baseName(path),
      filePath: path,
    });
  }

  private renderFiles(): TemplateResult {
    const v = this.data?.version;
    if (!v) return html`<div class="download-state">This artifact has no published content.</div>`;
    const own = v.files.filter((x) => !isRemoteFile(x));
    const remote = v.files.filter(isRemoteFile);
    const fetched = remote.filter((x) => x.fetchStatus === 'ok').length;
    const total = own.reduce((n, x) => n + x.size, 0);
    return html`
      <div class="files-header">
        <div class="summary">
          ${own.length} ${own.length === 1 ? 'file' : 'files'} · ${formatBytes(total)} · version
          ${v.seq}
          ${remote.length > 0
            ? html` · remote images fetched when published: ${fetched}
              ${remote.length > fetched
                ? html`, could not be fetched: ${remote.length - fetched}`
                : nothing}`
            : nothing}
        </div>
        ${this.renderArchive(v.seq)}
      </div>
      <table>
        <thead>
          <tr>
            <th>Path</th>
            <th>Size</th>
            <th>Type</th>
            <th></th>
          </tr>
        </thead>
        <tbody>
          ${own.map((x) => {
            const href = artifactFileUrl(this.artifactId, v.seq, x.path);
            return html`
              <tr>
                <td>
                  <span class="file-path">
                    <sl-icon name="file-earmark"></sl-icon>
                    ${x.path}
                    ${x.path === v.entryPath
                      ? html`<sl-badge pill variant="primary">entry</sl-badge>`
                      : nothing}
                  </span>
                </td>
                <td class="muted">${formatBytes(x.size)}</td>
                <td class="muted">${x.mediaType}</td>
                <td class="actions-cell">
                  ${this.canPreviewFile(x, v)
                    ? html`<sl-icon-button
                        name="eye"
                        label=${`View ${x.path}`}
                        @click=${(): void => {
                          void this.openFilePreview(v.seq, x.path);
                        }}
                      ></sl-icon-button>`
                    : html`<sl-icon-button
                        name="eye"
                        label="Not shown in the browser"
                        disabled
                      ></sl-icon-button>`}
                  ${isInlineType(x.mediaType)
                    ? this.standaloneMode
                      ? html`<sl-icon-button
                          name="box-arrow-up-right"
                          class="standalone-open-raw-file"
                          label=${`Open raw ${x.path}`}
                          @click=${(): void => this.openStandaloneRaw(v.seq, x)}
                        ></sl-icon-button>`
                      : html`<sl-icon-button
                          name="box-arrow-up-right"
                          label=${`Open raw ${x.path}`}
                          href=${href}
                          target="_blank"
                          rel="noopener noreferrer"
                        ></sl-icon-button>`
                    : nothing}
                  <sl-icon-button
                    name="download"
                    label=${`Download ${x.path}`}
                    href=${artifactDownloadUrl(this.artifactId, v.seq, x.path)}
                    download=${baseName(x.path)}
                  ></sl-icon-button>
                </td>
              </tr>
            `;
          })}
        </tbody>
      </table>
    `;
  }

  /**
   * Download all (.zip) on the Files tab (ptone/scion#7106). It is shown
   * only when the hub's version response says whether the zip is
   * available, so the hub alone decides; the browser's download manager
   * shows progress and allows cancel.
   */
  private renderArchive(seq: number): TemplateResult | typeof nothing {
    const archive = this.data?.archive;
    if (!archive) return nothing;
    if (!archive.available) {
      const why =
        archive.reason === 'unsupported_name'
          ? 'A file name cannot be stored in a zip; download files individually'
          : 'Too large for one archive; download files individually';
      return html`<div class="archive">
        <sl-button size="small" disabled>
          <sl-icon slot="prefix" name="download"></sl-icon>
          Download all (.zip)
        </sl-button>
        <span class="archive-note">${why}</span>
      </div>`;
    }
    return html`<div class="archive">
      <sl-button size="small" href=${artifactArchiveUrl(this.artifactId, seq)} download="">
        <sl-icon slot="prefix" name="download"></sl-icon>
        Download all (.zip)
      </sl-button>
    </div>`;
  }

  private createdBy(v: ArtifactVersion): string {
    if (!v.createdByKind) return '';
    return this.label(v.createdByKind, v.createdByRef ?? '');
  }

  /**
   * The History rows: the ready versions and, between them by number, the
   * discarded ones (ptone/scion#4577). Consecutive discarded versions
   * collapse into one muted row that expands to each one's reason and
   * time; they have no actions.
   */
  private historyRows(shown: number | undefined): TemplateResult[] {
    const rows: TemplateResult[] = [];
    let d = 0;
    const gapsAbove = (seq: number): void => {
      const group: DiscardedVersion[] = [];
      for (; d < this.discarded.length && this.discarded[d].seq > seq; d++) {
        group.push(this.discarded[d]);
      }
      if (group.length > 0) rows.push(...this.renderDiscardedGroup(group));
    };
    for (const x of this.versions) {
      gapsAbove(x.seq);
      rows.push(this.renderVersionRow(x, shown));
    }
    gapsAbove(0);
    return rows;
  }

  private renderDiscardedGroup(group: DiscardedVersion[]): TemplateResult[] {
    const newest = group[0].seq;
    const oldest = group[group.length - 1].seq;
    const range = group.length === 1 ? `v${newest}` : `v${oldest}–v${newest}`;
    const reasons = new Set(group.map((g) => g.reason));
    const summary =
      reasons.size === 1
        ? `discarded: ${discardReasonText(group[0].reason)}`
        : `${group.length} discarded`;
    const open = this.expandedGaps.has(newest);
    const toggle = (): void => {
      const next = new Set(this.expandedGaps);
      if (open) next.delete(newest);
      else next.add(newest);
      this.expandedGaps = next;
    };
    const rows = [
      html`<tr class="discarded-group muted">
        <td colspan="7">
          <span class="discarded-range">${range}</span> · ${summary}
          <sl-button size="small" variant="text" @click=${toggle}
            >${open ? 'Hide' : 'Details'}</sl-button
          >
        </td>
      </tr>`,
    ];
    if (open) {
      for (const g of group) {
        rows.push(
          html`<tr class="discarded-version muted">
            <td>v${g.seq}</td>
            <td colspan="6">
              discarded: ${discardReasonText(g.reason)} · ${formatInstant(g.createdAt)}
            </td>
          </tr>`
        );
      }
    }
    return rows;
  }

  private renderVersionRow(x: ArtifactVersion, shown: number | undefined): TemplateResult {
    const draft = this.reviewDraftsEnabled ? this.savedDraft : null;
    const hasDraft = !!draft && x.seq === draft.base;
    return html`
      <tr>
        <td>
          <strong>v${x.seq}</strong>
          ${x.seq === this.latestSeq
            ? html`<sl-badge pill variant="success">current</sl-badge>`
            : nothing}
          ${hasDraft
            ? html`<sl-dropdown class="draft-chip-menu" placement="bottom-start">
                <button
                  type="button"
                  slot="trigger"
                  class="draft-chip-trigger"
                  aria-label="Saved review draft actions"
                >
                  <sl-tooltip content=${this.draftChipTooltip(draft)}>
                    <sl-badge class="draft-chip-badge" pill variant="warning">Draft</sl-badge>
                  </sl-tooltip>
                </button>
                <sl-menu
                  @sl-select=${(e: CustomEvent<{ item: { value: string } }>): void => {
                    const action = e.detail.item.value;
                    if (action === 'resume') void this.startReviewWithDraft();
                    else if (action === 'discard') this.openDiscardDraftDialog();
                  }}
                >
                  <sl-menu-item class="draft-chip-resume" value="resume">
                    <sl-icon slot="prefix" name="chat-text"></sl-icon>
                    Resume
                  </sl-menu-item>
                  <sl-menu-item class="draft-chip-discard" value="discard">
                    <sl-icon slot="prefix" name="trash"></sl-icon>
                    Discard draft
                  </sl-menu-item>
                </sl-menu>
              </sl-dropdown>`
            : nothing}
        </td>
        <td>
          <sl-badge pill class=${`kind-${x.kind}`} variant="primary">${x.kind}</sl-badge>
        </td>
        <td>${this.createdBy(x)}</td>
        <td class="muted">${formatInstant(x.createdAt)}</td>
        <td>${x.note ?? ''}</td>
        <td class="muted">${x.fileCount}</td>
        <td class="actions-cell">
          ${x.seq === shown
            ? nothing
            : html`<sl-icon-button
                name="eye"
                label=${`View v${x.seq}`}
                @click=${(): void => this.goToVersion(x.seq)}
              ></sl-icon-button>`}
          ${x.fileCount === 1 && x.entryPath
            ? html`<sl-icon-button
                name="download"
                label=${`Download v${x.seq}`}
                href=${artifactDownloadUrl(this.artifactId, x.seq, x.entryPath)}
                download=${baseName(x.entryPath)}
              ></sl-icon-button>`
            : nothing}
        </td>
      </tr>
    `;
  }

  private renderHistory(): TemplateResult {
    if (this.versionsError) {
      return html`<div class="error-state">
        <sl-icon name="exclamation-triangle"></sl-icon>
        <p>${this.versionsError}</p>
        <sl-button size="small" @click=${(): void => void this.loadVersions()}>Retry</sl-button>
      </div>`;
    }
    const shown = this.data?.version?.seq;
    return html`
      <table>
        <thead>
          <tr>
            <th>Version</th>
            <th>Kind</th>
            <th>Published by</th>
            <th>When</th>
            <th>Note</th>
            <th>Files</th>
            <th></th>
          </tr>
        </thead>
        <tbody>
          ${this.historyRows(shown)}
        </tbody>
      </table>
      ${this.versions.some((x) => x.kind === 'review')
        ? html`<div class="history-note">
            A review is a version with marks. Publishing after a review resolves it and clears the
            badge.
          </div>`
        : nothing}
      ${this.versionsNext > 0
        ? html`<div class="more">
            <sl-button
              size="small"
              ?disabled=${this.versionsLoading}
              @click=${(): void => void this.loadVersions(this.versionsNext)}
              >Load more</sl-button
            >
          </div>`
        : nothing}
      ${this.versions.length === 1
        ? html`<div class="single-version">
            Only one version so far.
            ${this.canPublish
              ? html`<div class="buttons">
                  <sl-button
                    size="small"
                    variant="primary"
                    ?disabled=${this.refreshing}
                    @click=${(): void => {
                      this.publishOpen = true;
                    }}
                  >
                    <sl-icon slot="prefix" name="upload"></sl-icon>
                    Upload new version
                  </sl-button>
                  ${this.canEdit
                    ? html`<sl-button
                        size="small"
                        ?disabled=${this.refreshing}
                        @click=${this.startEdit}
                      >
                        <sl-icon slot="prefix" name="pencil"></sl-icon>
                        Edit
                      </sl-button>`
                    : nothing}
                </div>`
              : nothing}
          </div>`
        : this.canPublish
          ? html`<div class="more">
              <sl-button
                size="small"
                ?disabled=${this.refreshing}
                @click=${(): void => {
                  this.publishOpen = true;
                }}
              >
                <sl-icon slot="prefix" name="upload"></sl-icon>
                Upload new version
              </sl-button>
            </div>`
          : nothing}
    `;
  }

  /** The Marks / Clean / Accepted switch of a review's preview. */
  private renderCriticToggle(): TemplateResult {
    return html`<sl-radio-group
      size="small"
      label="Show marks"
      class="critic-toggle"
      value=${this.criticView}
      @sl-change=${(e: Event): void => {
        this.criticView = (e.target as HTMLElement & { value: string }).value as
          | 'marks'
          | 'clean'
          | 'accept';
      }}
    >
      <sl-radio-button value="marks">Marks</sl-radio-button>
      <sl-radio-button value="clean">Clean</sl-radio-button>
      <sl-radio-button value="accept">Accepted</sl-radio-button>
    </sl-radio-group>`;
  }

  /** Banner shown when the signed-in viewer has an open review request (ptone/scion#9306). */
  private renderReviewerRequestBanner(): TemplateResult | typeof nothing {
    const req = this.requestedOfMe;
    if (!req) return nothing;
    const requester =
      req.requester.displayName || this.label(req.requester.kind || 'user', req.requester.ref);
    const latest = this.latestSeq;
    const versionContext =
      latest > req.requestedSeq
        ? `requested on v${req.requestedSeq} · latest v${latest}`
        : `v${req.requestedSeq}`;
    const unavailableReason = this.canReview ? null : this.reviewUnavailableReason;
    return html`<sl-alert class="reviewer-request-banner" variant="primary" open>
      <sl-icon slot="icon" name="person-check"></sl-icon>
      <div class="reviewer-request-row">
        <div class="reviewer-request-text">
          <strong>${requester}</strong> asked you to review this (${versionContext}).
          ${req.note ? html`<div class="reviewer-request-note">“${req.note}”</div>` : nothing}
          ${unavailableReason
            ? html`<div class="reviewer-request-reason">${unavailableReason}</div>`
            : nothing}
        </div>
        <div class="reviewer-request-actions">
          ${this.canReview
            ? html`<sl-button
                size="small"
                variant="primary"
                class="banner-start-review-btn"
                ?disabled=${this.refreshing || this.reviewLoadingDraft}
                @click=${this.startReview}
              >
                Start review
              </sl-button>`
            : nothing}
          <sl-button
            size="small"
            class="banner-dismiss-request-btn"
            @click=${this.openDismissRequestDialog}
          >
            Dismiss…
          </sl-button>
        </div>
      </div>
    </sl-alert>`;
  }

  private reviewRequestStateBadge(state: string): {
    label: string;
    variant: 'primary' | 'success' | 'neutral';
  } {
    switch (state) {
      case 'open':
        return { label: 'Open', variant: 'primary' };
      case 'fulfilled':
        return { label: 'Fulfilled', variant: 'success' };
      case 'dismissed':
        return { label: 'Dismissed', variant: 'neutral' };
      case 'withdrawn':
        return { label: 'Withdrawn', variant: 'neutral' };
      case 'expired':
        return { label: 'Expired', variant: 'neutral' };
      default:
        return { label: state, variant: 'neutral' };
    }
  }

  /** Publisher panel listing open and recent closed review requests (ptone/scion#9307). */
  private renderReviewRequestsPanel(): TemplateResult | typeof nothing {
    if (!this.reviewRequestsEnabled || !this.canPublish) return nothing;
    if (this.reviewRequests.length === 0 && !this.reviewRequestsError) return nothing;
    const openCount = this.reviewRequests.filter((r) => r.state === 'open').length;
    const latest = this.latestSeq;
    return html`<section class="review-requests-panel" aria-label="Review requests">
      <div class="review-requests-header">
        <h3 class="review-requests-title">
          <sl-icon name="person-check"></sl-icon>
          Review requests
          ${openCount > 0
            ? html`<sl-badge class="rr-open-count" variant="primary" pill
                >${openCount} open</sl-badge
              >`
            : nothing}
        </h3>
      </div>
      ${this.reviewRequestsError
        ? html`<sl-alert class="review-requests-error" variant="danger" open role="alert">
            <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
            ${this.reviewRequestsError}
          </sl-alert>`
        : nothing}
      ${this.reviewRequests.length > 0
        ? html`<ul class="review-requests-list">
            ${this.reviewRequests.map((rr) => {
              const reviewer = rr.reviewer.displayName || this.label('user', rr.reviewer.ref);
              const badge = this.reviewRequestStateBadge(rr.state);
              const versionText =
                latest > rr.requestedSeq
                  ? `requested on v${rr.requestedSeq} · latest v${latest}`
                  : `requested on v${rr.requestedSeq}`;
              const resolvedIsPublish =
                rr.resolvedKind === 'publish' ||
                (rr.resolvedSeq !== undefined &&
                  this.versions.find((ver) => ver.seq === rr.resolvedSeq)?.kind === 'publish');
              const fulfilledText =
                rr.state === 'fulfilled' && rr.resolvedSeq
                  ? resolvedIsPublish
                    ? ` · Reviewed on v${rr.resolvedSeq}`
                    : ` · reviewed in v${rr.resolvedSeq}`
                  : '';
              return html`<li
                class="review-request-row"
                data-request-id=${rr.id}
                data-state=${rr.state}
              >
                <div class="rr-main">
                  <div class="rr-top">
                    <span class="rr-reviewer">${reviewer}</span>
                    <sl-badge class="rr-state-badge" variant=${badge.variant} pill
                      >${badge.label}</sl-badge
                    >
                    ${rr.state === 'open' && rr.inDraft
                      ? html`<sl-badge class="rr-in-draft" variant="neutral" pill
                          >in draft</sl-badge
                        >`
                      : nothing}
                    ${rr.state === 'open' && rr.reviewerCanReview === false
                      ? html`<sl-badge class="rr-no-access" variant="warning" pill
                          >no access</sl-badge
                        >`
                      : nothing}
                  </div>
                  <div class="rr-meta">
                    <span class="rr-version">${versionText}${fulfilledText}</span>
                  </div>
                  ${rr.responseNote
                    ? html`<div class="rr-dismiss-note">“${rr.responseNote}”</div>`
                    : nothing}
                </div>
                ${this.canWithdrawRequest(rr)
                  ? html`<div class="rr-actions">
                      <sl-button
                        size="small"
                        class="rr-withdraw-btn"
                        ?loading=${this.withdrawingRequestIds.has(rr.id)}
                        @click=${(): void => void this.withdrawRequest(rr)}
                      >
                        Withdraw
                      </sl-button>
                    </div>`
                  : nothing}
              </li>`;
            })}
          </ul>`
        : nothing}
    </section>`;
  }

  /** Dialog for dismissing the viewer's open review request with an optional note. */
  private renderDismissRequestDialog(): TemplateResult | typeof nothing {
    if (!this.dismissRequestOpen) return nothing;
    const runes = countRunes(this.dismissRequestNote);
    const tooLong = runes > MAX_REVIEW_REQUEST_NOTE_RUNES;
    return html`<sl-dialog
      class="dismiss-request-dialog"
      label="Dismiss review request"
      open
      @sl-request-close=${(e: Event): void => {
        if (e.target !== e.currentTarget) return;
        if (this.dismissRequestBusy) e.preventDefault();
        else this.closeDismissRequestDialog();
      }}
      @sl-after-hide=${(e: Event): void => {
        if (e.target === e.currentTarget && this.dismissRequestOpen) {
          this.closeDismissRequestDialog();
        }
      }}
    >
      ${this.dismissRequestError
        ? html`<sl-alert variant="danger" open role="alert">
            <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
            ${this.dismissRequestError}
          </sl-alert>`
        : nothing}
      <sl-textarea
        class="dismiss-request-note"
        size="small"
        rows="3"
        label="Note (optional)"
        placeholder="Add an optional note…"
        .value=${this.dismissRequestNote}
        ?disabled=${this.dismissRequestBusy}
        @sl-input=${(e: Event): void => {
          this.dismissRequestNote = (e.target as HTMLTextAreaElement).value;
        }}
      ></sl-textarea>
      <div class="dismiss-note-meta">
        <span>The author will see your note.</span>
        <span class=${tooLong ? 'dismiss-note-over' : ''}>
          ${runes} / ${MAX_REVIEW_REQUEST_NOTE_RUNES}
        </span>
      </div>
      <div slot="footer" class="dialog-footer">
        <sl-button
          size="small"
          class="dismiss-request-cancel"
          ?disabled=${this.dismissRequestBusy}
          @click=${(): void => this.closeDismissRequestDialog()}
        >
          Cancel
        </sl-button>
        <sl-button
          size="small"
          variant="primary"
          class="dismiss-request-confirm"
          ?disabled=${tooLong}
          ?loading=${this.dismissRequestBusy}
          @click=${(): void => void this.confirmDismissRequest()}
        >
          Dismiss
        </sl-button>
      </div>
    </sl-dialog>`;
  }

  /** Says who reviewed and what, while the current version is a review. */
  private renderReviewBanner(): TemplateResult | typeof nothing {
    const v = this.data?.version;
    if (!v || !this.reviewOnLatestNow) return nothing;
    const a = this.data!.artifact;
    const counts = this.text !== null ? countCritic(this.text) : null;
    const base = this.versions.find((x) => x.seq < v.seq);
    const what = counts ? describeMarks(counts) : 'marks';
    const owner = this.label(a.ownerKind, a.ownerRef);
    // The hub tells an agent owner about reviews by others only.
    const notified =
      a.ownerKind === 'agent' &&
      !(v.createdByKind === a.ownerKind && v.createdByRef === a.ownerRef);
    return html`<sl-alert class="review-banner" variant="warning" open>
      <sl-icon slot="icon" name="chat-dots"></sl-icon>
      <strong>Review on latest version.</strong>
      ${this.createdBy(v) || 'A reviewer'} left ${what}${base ? ` on v${base.seq}` : ''}.
      ${notified ? `${owner} was notified; ` : ''}the badge clears when a new version is published.
    </sl-alert>`;
  }

  /** The reviewer's discarded text, read-only with Copy. */
  private renderDiscarded(): TemplateResult | typeof nothing {
    if (this.discardedReview === null) return nothing;
    return html`<sl-details class="discarded-review" summary="Your discarded review (read-only)">
      <pre>${this.discardedReview}</pre>
      <sl-button size="small" @click=${(): void => void this.copyDiscarded()}>
        <sl-icon slot="prefix" name="clipboard"></sl-icon>
        Copy
      </sl-button>
    </sl-details>`;
  }

  /** The reviewer's earlier draft text kept read-only after moving to a newer version (v3 §7.4). */
  private renderCarriedReview(): TemplateResult | typeof nothing {
    const c = this.carriedReview;
    if (!c) return nothing;
    return html`<sl-details
      class="carried-review"
      open
      summary=${`Your earlier review of v${c.base} (read-only)`}
    >
      <pre>${c.body}</pre>
      <div class="carried-actions">
        <sl-button
          size="small"
          class="carried-copy-btn"
          @click=${(): void => void this.copyCarried()}
        >
          <sl-icon slot="prefix" name="clipboard"></sl-icon>
          Copy
        </sl-button>
        <sl-button
          size="small"
          class="carried-download-btn"
          @click=${(): void => downloadTextFile(safeReviewDownloadName(c.entry, c.base), c.body)}
        >
          <sl-icon slot="prefix" name="download"></sl-icon>
          Download
        </sl-button>
        <sl-button
          size="small"
          variant="text"
          class="carried-dismiss-btn"
          @click=${this.dismissCarried}
        >
          Dismiss
        </sl-button>
      </div>
    </sl-details>`;
  }

  /** Why Review mode closed, with the discarded or carried text, outside Review mode. */
  private renderReviewNotice(): TemplateResult | typeof nothing {
    if (!this.reviewNotice) return nothing;
    const icon = this.reviewNoticeVariant === 'primary' ? 'info-circle' : 'exclamation-triangle';
    return html`<sl-alert class="review-notice" variant=${this.reviewNoticeVariant} open>
        <sl-icon slot="icon" name=${icon}></sl-icon>
        ${this.reviewNotice}
      </sl-alert>
      ${this.renderCarriedReview()} ${this.renderDiscarded()}`;
  }

  /**
   * The hint strip under the graphical review toolbar: an always-mounted
   * live region (role=status), filled when there is a hint, so screen
   * readers announce each one.
   */
  private renderGraphicalHint(): TemplateResult {
    return html`<div class="hint-region" role="status" aria-live="polite">
      ${this.renderHintStrip()}
    </div>`;
  }

  /** The current hint, inside the live region. */
  private renderHintStrip(): TemplateResult | typeof nothing {
    const hint = this.graphicalHint;
    if (!hint) {
      if (this.reviewView === 'source' && this.reviewHint) {
        return html`<div class="hint-strip warning">
          <sl-icon class="hint-icon" name="exclamation-triangle"></sl-icon>
          <div class="hint-text">${this.reviewHint}</div>
          <sl-icon-button
            name="x-lg"
            label="Close"
            @click=${(): void => {
              this.reviewHint = null;
            }}
          ></sl-icon-button>
        </div>`;
      }
      return nothing;
    }
    const t = REVIEW_HINT_TEXT[hint];
    const icon =
      hint === 'image'
        ? 'image'
        : hint === 'load-failed'
          ? 'exclamation-triangle'
          : hint === 'unmarked-source' || hint === 'large' || hint === 'too-large'
            ? 'info-circle'
            : 'slash-circle';
    const action =
      hint === 'image' ||
      hint === 'load-failed' ||
      hint === 'earlier' ||
      hint === 'large' ||
      hint === 'too-large'
        ? nothing
        : html`<div class="hint-actions">
            <sl-button size="small" @click=${(): void => this.setReviewView('source')}>
              <sl-icon slot="prefix" name="code-slash"></sl-icon>
              Open Source view
            </sl-button>
          </div>`;
    return html`<div class="hint-strip ${hint === 'load-failed' ? 'warning' : ''}">
      <sl-icon class="hint-icon" name=${icon}></sl-icon>
      <div class="hint-text"><strong>${t.title}</strong> ${t.body}${action}</div>
      <sl-icon-button
        name="x-lg"
        label="Close"
        @click=${(): void => this.clearHint()}
      ></sl-icon-button>
    </div>`;
  }

  /** Jumps to and highlights the i-th out-of-mark edit (ptone/scion#7506). */
  private jumpToOutOfMarkEdit(index: number, edits: readonly OutOfMarkEdit[]): void {
    if (edits.length === 0) return;
    const idx = ((index % edits.length) + edits.length) % edits.length;
    this.activeOutOfMarkIndex = idx;
    const edit = edits[idx];
    if (this.reviewView === 'graphical') {
      this.graphicalEditor?.revealOutOfMarkEdit(idx);
    } else {
      this.reviewEditor?.revealRange(edit.sourceFrom, edit.sourceTo, idx);
    }
  }

  /** Reverts a single out-of-mark edit while preserving all marks and comments. */
  private revertSingleOutOfMarkEdit(edit: OutOfMarkEdit): void {
    const before = this.reviewText;
    if (this.reviewView === 'graphical' && !this.takeGraphicalText()) return;
    let target: OutOfMarkEdit | undefined = edit;
    if (this.reviewText !== before) {
      const freshEdits = findOutOfMarkEdits(this.reviewText, this.reviewBaseline);
      target =
        freshEdits.find(
          (e) =>
            e.cleanFrom === edit.cleanFrom &&
            e.cleanTo === edit.cleanTo &&
            e.kind === edit.kind &&
            e.expected === edit.expected &&
            e.actual === edit.actual
        ) ??
        freshEdits.find(
          (e) => e.kind === edit.kind && e.expected === edit.expected && e.actual === edit.actual
        );
      if (!target) {
        this.refreshReviewSize(this.reviewText);
        this.draftController?.notifyChange();
        if (freshEdits.length === 0) {
          this.activeOutOfMarkIndex = 0;
        } else if (this.activeOutOfMarkIndex >= freshEdits.length) {
          this.activeOutOfMarkIndex = freshEdits.length - 1;
        }
        return;
      }
    }
    const next = revertOutOfMarkEdit(this.reviewText, target);
    this.reviewText = next;
    this.refreshReviewSize(next);
    this.draftController?.notifyChange();
    const remaining = findOutOfMarkEdits(next, this.reviewBaseline);
    if (remaining.length === 0) {
      this.activeOutOfMarkIndex = 0;
    } else if (this.activeOutOfMarkIndex >= remaining.length) {
      this.activeOutOfMarkIndex = remaining.length - 1;
    }
  }

  /** Reverts all out-of-mark edits at once while preserving all marks and comments. */
  private revertAllOutOfMark(edits: readonly OutOfMarkEdit[]): void {
    if (edits.length === 0) return;
    const before = this.reviewText;
    if (this.reviewView === 'graphical' && !this.takeGraphicalText()) return;
    const freshEdits =
      this.reviewText !== before ? findOutOfMarkEdits(this.reviewText, this.reviewBaseline) : edits;
    const next =
      freshEdits.length > 0
        ? revertAllOutOfMarkEdits(this.reviewText, freshEdits)
        : this.reviewText;
    this.reviewText = next;
    this.refreshReviewSize(next);
    this.activeOutOfMarkIndex = 0;
    this.draftController?.notifyChange();
  }

  /** Warning bar shown when text outside CriticMarkup marks differs from baseline (#7506). */
  private renderOutOfMarkAlert(edits: readonly OutOfMarkEdit[]): TemplateResult | typeof nothing {
    if (edits.length === 0) return nothing;
    const activeIdx = Math.max(0, Math.min(this.activeOutOfMarkIndex, edits.length - 1));
    const current = edits[activeIdx];
    return html`<sl-alert variant="warning" open class="oom-alert">
      <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
      <div class="oom-alert-body">
        <span>
          Text outside marks has changed. Undo those edits: a review may only add marks.
        </span>
        <div class="oom-alert-actions">
          <div class="oom-nav">
            <sl-button
              size="small"
              class="oom-jump-btn"
              @click=${(): void => this.jumpToOutOfMarkEdit(activeIdx, edits)}
            >
              <sl-icon slot="prefix" name="flag-fill"></sl-icon>
              Line ${current.line}
            </sl-button>
            <span class="oom-counter" aria-live="polite">${activeIdx + 1} of ${edits.length}</span>
            ${edits.length > 1
              ? html`<sl-button
                    size="small"
                    class="oom-prev-btn"
                    title="Previous out-of-mark edit"
                    @click=${(): void => this.jumpToOutOfMarkEdit(activeIdx - 1, edits)}
                  >
                    <sl-icon name="chevron-up" label="Previous out-of-mark edit"></sl-icon>
                  </sl-button>
                  <sl-button
                    size="small"
                    class="oom-next-btn"
                    title="Next out-of-mark edit"
                    @click=${(): void => this.jumpToOutOfMarkEdit(activeIdx + 1, edits)}
                  >
                    <sl-icon name="chevron-down" label="Next out-of-mark edit"></sl-icon>
                  </sl-button>`
              : nothing}
          </div>
          <sl-button
            size="small"
            variant="danger"
            outline
            class="oom-revert-all-btn"
            @click=${(): void => this.revertAllOutOfMark(edits)}
          >
            <sl-icon slot="prefix" name="arrow-counterclockwise"></sl-icon>
            Revert all out-of-mark edits
          </sl-button>
        </div>
      </div>
    </sl-alert>`;
  }

  /**
   * Review page: one wide editor with a Graphical and Source toggle.
   * Source is the CriticMarkup code editor and tool buttons.
   */
  private renderGraphicalReview(): TemplateResult | typeof nothing {
    const v = this.data?.version;
    const f = this.entry;
    if (!v || !f) return nothing;
    const counts = countCritic(this.reviewText);
    const marks = counts.suggestions + counts.comments + counts.highlights;
    const outOfMarkEdits = findOutOfMarkEdits(this.reviewText, this.reviewBaseline);
    const marksOnly = outOfMarkEdits.length === 0;
    const activeOomIdx =
      outOfMarkEdits.length === 0
        ? -1
        : Math.max(0, Math.min(this.activeOutOfMarkIndex, outOfMarkEdits.length - 1));
    const graphical = this.reviewView === 'graphical';
    return html`
      <div class="edit-bar">
        Reviewing ${f.path}, based on
        v${v.seq}.${graphical ? ' Your edits are recorded as suggestions.' : ''}
        ${this.reviewDraftsEnabled ? 'Submit Review' : 'Save review'} publishes a new version as a
        review; v${v.seq} stays as it is.
      </div>
      <div class="graphical-review" @keydown=${this.onReviewKeydown}>
        <div class="g-sticky">
          <div
            class="g-toolbar ${graphical ? 'view-graphical' : 'view-source'}"
            role="toolbar"
            aria-label="Review tools"
          >
            <div class="g-tools">
              ${graphical
                ? html`<sl-tooltip content="Comment on the selection (Ctrl+Alt+M)">
                    <sl-button
                      size="small"
                      class="comment"
                      ?disabled=${this.editorLoad !== 'ready'}
                      @click=${(): void => void this.graphicalEditor?.comment()}
                    >
                      <sl-icon slot="prefix" name="chat-text"></sl-icon>
                      <span class="lbl">Comment</span>
                    </sl-button>
                  </sl-tooltip>`
                : html`<sl-tooltip content="Comment on the selection (Ctrl+Alt+M)">
                      <sl-button size="small" @click=${(): void => this.applyTool('comment')}>
                        <sl-icon slot="prefix" name="chat-text"></sl-icon>
                        <span class="lbl">Comment</span>
                      </sl-button>
                    </sl-tooltip>
                    <sl-tooltip content="Suggest a replacement for the selection">
                      <sl-button size="small" @click=${(): void => this.applyTool('suggest')}>
                        <sl-icon slot="prefix" name="arrow-left-right"></sl-icon>
                        <span class="lbl">Suggest</span>
                      </sl-button>
                    </sl-tooltip>
                    <sl-tooltip content="Suggest an insertion after the selection">
                      <sl-button size="small" @click=${(): void => this.applyTool('insert')}>
                        <sl-icon slot="prefix" name="plus-circle"></sl-icon>
                        <span class="lbl">Insert</span>
                      </sl-button>
                    </sl-tooltip>
                    <sl-tooltip content="Suggest deleting the selection">
                      <sl-button size="small" @click=${(): void => this.applyTool('delete')}>
                        <sl-icon slot="prefix" name="dash-circle"></sl-icon>
                        <span class="lbl">Delete</span>
                      </sl-button>
                    </sl-tooltip>`}
            </div>
            <span class="spacer"></span>
            ${this.renderDraftStatus()}
            ${this.narrowReviewViewport
              ? nothing
              : html`<sl-tooltip
                  content=${this.reviewSize === 'too-large'
                    ? TOO_LARGE_TOOLTIP
                    : this.reviewSize === null || this.choosingGraphical
                      ? SIZING_TOOLTIP
                      : 'Undo history is kept per view and resets when you switch'}
                >
                  <sl-radio-group
                    size="small"
                    label="View"
                    class="view-toggle"
                    value=${this.reviewView}
                    @sl-change=${(e: Event): void => {
                      const group = e.target as HTMLElement & { value: string };
                      this.chooseReviewView(group.value as ReviewView);
                      // A refused switch puts the control back.
                      if (group.value !== this.reviewView) group.value = this.reviewView;
                    }}
                  >
                    <sl-radio-button
                      value="graphical"
                      ?disabled=${this.reviewSize === null ||
                      this.reviewSize === 'too-large' ||
                      this.choosingGraphical}
                    >
                      <sl-icon slot="prefix" name="file-earmark-richtext"></sl-icon>
                      <span class="lbl">Graphical</span>
                    </sl-radio-button>
                    <sl-radio-button value="source">
                      <sl-icon slot="prefix" name="code-slash"></sl-icon>
                      <span class="lbl">Source</span>
                    </sl-radio-button>
                  </sl-radio-group>
                </sl-tooltip>`}
            <sl-dropdown class="help-dropdown" placement="bottom-end" distance="4">
              <sl-icon-button
                slot="trigger"
                name="question-circle"
                label="About reviews and shortcuts"
              ></sl-icon-button>
              <div class="help-panel">
                <p>
                  Edit the text directly: typing, deleting and replacing are recorded as
                  suggestions. Select text and choose Comment to leave a note. A review may change
                  nothing outside its marks.
                </p>
                <div class="help-sub">Shortcuts</div>
                <table>
                  <tr>
                    <td>Comment</td>
                    <td><kbd>Ctrl+Alt+M</kbd></td>
                  </tr>
                  <tr>
                    <td>Edit the selected comment</td>
                    <td><kbd>Enter</kbd></td>
                  </tr>
                  <tr>
                    <td>Open the link at the cursor</td>
                    <td><kbd>Ctrl+Enter</kbd> / <kbd>Cmd+Enter</kbd></td>
                  </tr>
                  <tr>
                    <td>Focus the link card’s Open button</td>
                    <td><kbd>Tab</kbd></td>
                  </tr>
                </table>
                <div class="help-sub">Changes that need the Source view</div>
                <p>
                  Formatting, headings, lists, tables, code blocks and paragraph breaks are edited
                  in the Source view.
                </p>
              </div>
            </sl-dropdown>
            ${this.renderStickyReviewActions(marks, marksOnly)}
          </div>
          ${this.renderGraphicalHint()}
        </div>
        <div class="g-work">
          ${graphical
            ? this.editorLoad === 'ready' && this.reviewSize !== null
              ? html`<scion-review-editor
                  .content=${this.reviewText}
                  .baseContent=${this.text !== null &&
                  (this.reviewBaseSeq === null || this.reviewBaseSeq === v.seq)
                    ? lfText(this.text)
                    : undefined}
                  .artifactId=${this.artifactId}
                  .seq=${v.seq}
                  .entryPath=${f.path}
                  .files=${v.files}
                  .projectId=${this.previewProjectId}
                  .noteAuthor=${this.createdBy(v)}
                  .scrollInset=${this.stickyInset}
                  .outOfMarkEdits=${outOfMarkEdits}
                  .activeOutOfMarkIndex=${activeOomIdx}
                  ?mentionsEnabled=${this.reviewMentionsEnabled}
                  .mentionAgents=${this.mentionAgents}
                  .mentionMembers=${this.mentionMembers}
                  @mention-search=${(e: CustomEvent<{ query: string }>): void => {
                    this.onMentionSearch(e.detail.query);
                  }}
                  @review-select-unmarked=${(e: CustomEvent<{ index: number }>): void => {
                    this.activeOutOfMarkIndex = e.detail.index;
                  }}
                  @review-revert-unmarked=${(
                    e: CustomEvent<{ edit: OutOfMarkEdit; index: number }>
                  ): void => {
                    this.revertSingleOutOfMarkEdit(e.detail.edit);
                  }}
                  @review-change=${(e: CustomEvent<ReviewChangeDetail>): void => {
                    this.reviewText = e.detail.text;
                    this.draftController?.notifyChange();
                    // A change sent after typing pauses closes the hint. One
                    // sent because focus left the editor keeps it, even when it
                    // carries an edit made just before: focus leaves on the
                    // press of a toolbar or hint button, and the strip closing
                    // then would move the button from under the pointer before
                    // the click. A later change sent after a pause, or the
                    // view switch, also closes it.
                    if (e.detail.blur) return;
                    if (this.graphicalHint !== 'load-failed') this.clearHint();
                  }}
                  @review-hint=${(e: CustomEvent<{ kind: ReviewHint }>): void =>
                    this.showHint(e.detail.kind)}
                  @artifact-open-preview=${(e: CustomEvent<ArtifactPreviewOpenDetail>): void => {
                    this.onArtifactOpenPreview(e.detail);
                  }}
                  @review-load-failed=${(): void => this.editorFailed()}
                ></scion-review-editor>`
              : html`<div
                  class="skeleton"
                  role="status"
                  aria-busy="true"
                  aria-label="Loading the editor"
                >
                  <div style="width:40%;height:1.3rem"></div>
                  <div style="width:92%"></div>
                  <div style="width:85%"></div>
                  <div style="width:60%"></div>
                  <div style="width:30%;height:1rem;margin-top:1.4rem"></div>
                  <div style="width:88%"></div>
                  <div style="width:70%"></div>
                </div>`
            : html`<scion-code-editor
                class="review-editor"
                .content=${this.reviewText}
                .language=${getLanguageFromPath(f.path)}
                .outOfMarkEdits=${outOfMarkEdits}
                .activeOutOfMarkIndex=${activeOomIdx}
                @review-select-unmarked=${(e: CustomEvent<{ index: number }>): void => {
                  this.activeOutOfMarkIndex = e.detail.index;
                }}
                @review-revert-unmarked=${(
                  e: CustomEvent<{ edit: OutOfMarkEdit; index: number }>
                ): void => {
                  this.revertSingleOutOfMarkEdit(e.detail.edit);
                }}
                @content-changed=${(e: CustomEvent<{ content: string }>): void =>
                  this.onReviewInput(e.detail.content)}
              ></scion-code-editor>`}
        </div>
      </div>
      ${this.renderOutOfMarkAlert(outOfMarkEdits)}
      ${this.reviewError
        ? html`<sl-alert variant="danger" open>
            <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
            ${this.reviewError}
            ${this.staleReviewError
              ? html`<div class="stale-review-actions">
                  <sl-button
                    size="small"
                    variant="primary"
                    class="move-review-btn"
                    ?loading=${this.reviewBusy}
                    @click=${(): void => void this.moveCurrentReviewToLatest()}
                  >
                    Move my review to the current version
                  </sl-button>
                </div>`
              : nothing}
          </sl-alert>`
        : nothing}
      ${this.renderCarriedReview()} ${this.renderDiscarded()}
      ${this.renderReviewFooter(marks, marksOnly)}
    `;
  }

  private renderDraftStatus(): TemplateResult | typeof nothing {
    if (!this.reviewDraftsEnabled || !this.draftSnapshot) return nothing;
    const text = draftStatusText(this.draftSnapshot);
    const st = this.draftSnapshot.status;
    const tone =
      st === 'no_access' || st === 'too_large'
        ? 'danger'
        : st === 'retrying' || st === 'conflict' || st === 'too_many_drafts'
          ? 'warning'
          : '';
    const icon =
      st === 'no_access' || st === 'too_large'
        ? 'exclamation-octagon'
        : st === 'retrying' || st === 'conflict' || st === 'too_many_drafts'
          ? 'exclamation-triangle'
          : st === 'saving'
            ? 'arrow-repeat'
            : st === 'saved'
              ? 'check-circle'
              : st === 'unsaved'
                ? 'clock'
                : null;
    const showDownload = st === 'too_large' || st === 'no_access';
    const emptyClass = !text && !showDownload ? 'empty' : '';
    return html`
      <span class="draft-status-wrap ${tone} ${emptyClass}">
        ${text && icon
          ? html`<sl-tooltip content=${text}>
              <span class="draft-status-icon" tabindex="0" aria-label=${text}>
                <sl-icon name=${icon}></sl-icon>
              </span>
            </sl-tooltip>`
          : nothing}
        <span class="draft-status" role="status" aria-live="polite">${text}</span>
        ${showDownload
          ? html`<sl-tooltip content="Download">
              <sl-button
                size="small"
                variant="text"
                class="draft-download-btn"
                @click=${this.downloadCurrentReview}
              >
                <sl-icon slot="prefix" name="download"></sl-icon>
                <span class="lbl">Download</span>
              </sl-button>
            </sl-tooltip>`
          : nothing}
      </span>
    `;
  }

  private reviewActionState(
    marks: number,
    marksOnly: boolean
  ): { submitDisabled: boolean; saveDraftDisabled: boolean } {
    const submitDisabled =
      marks === 0 ||
      !marksOnly ||
      this.reviewText === lfText(this.text) ||
      (this.reviewDraftsEnabled && (this.draftSnapshot?.inFlight ?? false));
    const saveDraftDisabled = this.reviewBusy || !(this.draftController?.canSaveNow ?? false);
    return { submitDisabled, saveDraftDisabled };
  }

  private renderStickyReviewActions(marks: number, marksOnly: boolean): TemplateResult {
    const { submitDisabled, saveDraftDisabled } = this.reviewActionState(marks, marksOnly);
    const narrow = this.narrowReviewViewport;
    const graphicalDisabled =
      this.reviewSize === null || this.reviewSize === 'too-large' || this.choosingGraphical;
    const saveDraftLoading = this.draftSnapshot?.inFlight ?? false;
    const showOverflow = this.reviewDraftsEnabled || narrow;
    return html`
      <span class="sep"></span>
      <div class="g-review-actions ${this.reviewDraftsEnabled ? '' : 'legacy'}">
        <sl-tooltip content="Cancel">
          <sl-button
            size="small"
            class="cancel-review-btn"
            ?disabled=${this.reviewBusy}
            @click=${this.cancelReview}
          >
            <sl-icon slot="prefix" name="x-lg"></sl-icon>
            <span class="lbl">Cancel</span>
          </sl-button>
        </sl-tooltip>
        ${!narrow && this.reviewDraftsEnabled
          ? html`<sl-tooltip content="Save Draft">
                <sl-button
                  size="small"
                  class="save-draft-btn"
                  ?loading=${saveDraftLoading}
                  ?disabled=${saveDraftDisabled}
                  @click=${(): void => void this.saveDraftNow()}
                >
                  <sl-icon slot="prefix" name="floppy"></sl-icon>
                  <span class="lbl">Save Draft</span>
                </sl-button>
              </sl-tooltip>
              <sl-tooltip content="Submit Review">
                <sl-button
                  size="small"
                  variant="primary"
                  class="submit-review-btn"
                  ?loading=${this.reviewBusy}
                  ?disabled=${submitDisabled}
                  @click=${(): void => void this.saveReview()}
                >
                  <sl-icon slot="prefix" name="send"></sl-icon>
                  <span class="lbl">Submit Review</span>
                </sl-button>
              </sl-tooltip>`
          : !narrow
            ? html`<sl-tooltip content="Save review">
                <sl-button
                  size="small"
                  variant="primary"
                  class="submit-review-btn"
                  ?loading=${this.reviewBusy}
                  ?disabled=${submitDisabled}
                  @click=${(): void => void this.saveReview()}
                >
                  <sl-icon slot="prefix" name="floppy"></sl-icon>
                  <span class="lbl">Save review</span>
                </sl-button>
              </sl-tooltip>`
            : nothing}
        ${showOverflow
          ? html`<sl-dropdown
              class="review-actions-overflow"
              placement="bottom-end"
              distance="4"
              hoist
            >
              <sl-icon-button
                slot="trigger"
                class="review-actions-overflow-btn"
                name="three-dots-vertical"
                label="More review actions"
                ?disabled=${this.reviewBusy}
              ></sl-icon-button>
              <sl-menu
                @sl-select=${(
                  e: CustomEvent<{ item: HTMLElement & { value: string; checked?: boolean } }>
                ): void => {
                  const item = e.detail.item;
                  const val = item.value;
                  if (val === 'view:graphical' || val === 'view:source') {
                    const targetView: ReviewView =
                      val === 'view:graphical' ? 'graphical' : 'source';
                    this.chooseReviewView(targetView);
                    // Keep checkbox state in sync if the view was already active or refused.
                    item.checked = this.reviewView === targetView;
                  } else if (val === 'save-draft') {
                    if (!saveDraftDisabled && !saveDraftLoading) void this.saveDraftNow();
                  } else if (val === 'submit-review') {
                    if (!submitDisabled && !this.reviewBusy) void this.saveReview();
                  } else if (val === 'abandon') {
                    if (!this.reviewBusy) this.openAbandonReviewDialog();
                  }
                }}
              >
                ${narrow
                  ? html`<sl-menu-label>View</sl-menu-label>
                      <sl-menu-item
                        type="checkbox"
                        class="view-graphical-menu-item"
                        value="view:graphical"
                        ?checked=${this.reviewView === 'graphical'}
                        ?disabled=${graphicalDisabled}
                      >
                        <sl-icon slot="prefix" name="file-earmark-richtext"></sl-icon>
                        Graphical
                      </sl-menu-item>
                      <sl-menu-item
                        type="checkbox"
                        class="view-source-menu-item"
                        value="view:source"
                        ?checked=${this.reviewView === 'source'}
                      >
                        <sl-icon slot="prefix" name="code-slash"></sl-icon>
                        Source
                      </sl-menu-item>
                      <sl-divider></sl-divider>
                      ${this.reviewDraftsEnabled
                        ? html`<sl-menu-item
                              class="save-draft-menu-item"
                              value="save-draft"
                              ?loading=${saveDraftLoading}
                              ?disabled=${saveDraftDisabled}
                            >
                              <sl-icon slot="prefix" name="floppy"></sl-icon>
                              Save Draft
                            </sl-menu-item>
                            <sl-menu-item
                              class="submit-review-menu-item"
                              value="submit-review"
                              ?loading=${this.reviewBusy}
                              ?disabled=${submitDisabled}
                            >
                              <sl-icon slot="prefix" name="send"></sl-icon>
                              Submit Review
                            </sl-menu-item>
                            <sl-divider></sl-divider>`
                        : html`<sl-menu-item
                            class="submit-review-menu-item"
                            value="submit-review"
                            ?loading=${this.reviewBusy}
                            ?disabled=${submitDisabled}
                          >
                            <sl-icon slot="prefix" name="floppy"></sl-icon>
                            Save review
                          </sl-menu-item>`}`
                  : nothing}
                ${this.reviewDraftsEnabled
                  ? html`<sl-menu-item
                      class="abandon-review-menu-item"
                      value="abandon"
                      ?disabled=${this.reviewBusy}
                    >
                      <sl-icon slot="prefix" name="trash"></sl-icon>
                      Abandon review
                    </sl-menu-item>`
                  : nothing}
              </sl-menu>
            </sl-dropdown>`
          : nothing}
      </div>
    `;
  }

  private renderReviewFooter(marks: number, marksOnly: boolean): TemplateResult {
    const { submitDisabled, saveDraftDisabled } = this.reviewActionState(marks, marksOnly);
    return html`
      <div class="edit-footer">
        <sl-input
          size="small"
          placeholder="Note for this review (optional)"
          .value=${this.reviewNote}
          @sl-input=${(e: Event): void => {
            this.reviewNote = (e.target as HTMLInputElement).value;
            this.draftController?.notifyChange();
          }}
        ></sl-input>
        <sl-button
          size="small"
          class="cancel-review-btn"
          ?disabled=${this.reviewBusy}
          @click=${this.cancelReview}
          >Cancel</sl-button
        >
        ${this.reviewDraftsEnabled
          ? html`<sl-button
                size="small"
                variant="danger"
                outline
                class="abandon-review-btn"
                ?disabled=${this.reviewBusy}
                @click=${this.openAbandonReviewDialog}
              >
                <sl-icon slot="prefix" name="trash"></sl-icon>
                Abandon review
              </sl-button>
              <sl-button
                size="small"
                class="save-draft-btn"
                ?loading=${this.draftSnapshot?.inFlight ?? false}
                ?disabled=${saveDraftDisabled}
                @click=${(): void => void this.saveDraftNow()}
              >
                <sl-icon slot="prefix" name="floppy"></sl-icon>
                Save Draft
              </sl-button>
              <sl-button
                size="small"
                variant="primary"
                class="submit-review-btn"
                ?loading=${this.reviewBusy}
                ?disabled=${submitDisabled}
                @click=${(): void => void this.saveReview()}
              >
                <sl-icon slot="prefix" name="send"></sl-icon>
                Submit Review
              </sl-button>`
          : html`<sl-button
              size="small"
              variant="primary"
              class="submit-review-btn"
              ?loading=${this.reviewBusy}
              ?disabled=${submitDisabled}
              @click=${(): void => void this.saveReview()}
            >
              <sl-icon slot="prefix" name="floppy"></sl-icon>
              Save review
            </sl-button>`}
      </div>
    `;
  }

  private renderDraftDialogs(): TemplateResult | typeof nothing {
    if (!this.reviewDraftsEnabled) return nothing;
    const conflict = this.draftSnapshot?.conflict ?? null;
    const stale = this.staleDraft;
    return html`
      ${this.draftCancelOpen
        ? html`<sl-dialog
            class="draft-cancel-dialog"
            label="Unsaved review changes"
            open
            @sl-request-close=${(e: Event): void => {
              if (this.draftCancelBusy) e.preventDefault();
              else this.draftCancelOpen = false;
            }}
          >
            <p>
              Save your changes to your draft before closing, or discard them? Discarding reverts to
              your last saved draft and does not delete it.
            </p>
            <div slot="footer" class="dialog-footer">
              <div class="dialog-footer-start">
                <sl-button
                  size="small"
                  class="draft-cancel-discard"
                  variant="danger"
                  outline
                  ?disabled=${this.draftCancelBusy}
                  @click=${this.cancelDiscardChanges}
                  >Discard changes</sl-button
                >
              </div>
              <div class="dialog-footer-actions">
                <sl-button
                  size="small"
                  class="draft-cancel-back"
                  ?disabled=${this.draftCancelBusy}
                  @click=${(): void => {
                    this.draftCancelOpen = false;
                  }}
                  >Back to review</sl-button
                >
                <sl-button
                  size="small"
                  class="draft-cancel-save"
                  variant="primary"
                  autofocus
                  ?loading=${this.draftCancelBusy}
                  @click=${(): void => void this.cancelSaveAndClose()}
                  >Save draft and close</sl-button
                >
              </div>
            </div>
          </sl-dialog>`
        : nothing}
      ${conflict && !this.draftAbandonOpen
        ? html`<sl-dialog
            class="draft-conflict-dialog"
            label="This review was changed on another device or tab"
            open
            @sl-request-close=${(e: Event): void => {
              // Autosave stays paused until the reviewer makes an explicit choice.
              e.preventDefault();
            }}
          >
            <p>
              <strong>This review was changed on another device or tab</strong>${conflict.savedAt
                ? html` (saved ${formatRelative(conflict.savedAt)})`
                : nothing}.
              Autosave is paused until you choose how to continue.
            </p>
            <div slot="footer" class="dialog-footer">
              <div class="dialog-footer-start">
                <sl-button
                  size="small"
                  class="draft-conflict-download"
                  ?disabled=${this.draftConflictBusy}
                  @click=${this.downloadCurrentReview}
                >
                  <sl-icon slot="prefix" name="download"></sl-icon>
                  Download this one
                </sl-button>
              </div>
              <div class="dialog-footer-actions">
                <sl-button
                  size="small"
                  class="draft-conflict-keep"
                  variant="warning"
                  ?loading=${this.draftConflictBusy}
                  @click=${(): void => void this.resolveConflictKeep()}
                  >Keep this one</sl-button
                >
                <sl-button
                  size="small"
                  class="draft-conflict-load"
                  variant="primary"
                  ?loading=${this.draftConflictBusy}
                  @click=${(): void => void this.resolveConflictLoad()}
                  >Load the newer draft</sl-button
                >
              </div>
            </div>
          </sl-dialog>`
        : nothing}
      ${stale
        ? html`<sl-dialog
            class="stale-draft-dialog"
            label="Saved draft is for an older version"
            open
            @sl-request-close=${(e: Event): void => {
              if (this.staleDraftBusy) e.preventDefault();
              else this.staleDraft = null;
            }}
          >
            <p>
              You have a saved draft review of version ${stale.draft.base}, but version
              ${stale.currentSeq} has been published since. Move your review to version
              ${stale.currentSeq} to keep your earlier text read-only alongside it, download a copy,
              or discard the older draft.
            </p>
            ${this.staleDraftError
              ? html`<sl-alert variant="danger" open>
                  <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
                  ${this.staleDraftError}
                </sl-alert>`
              : nothing}
            <div slot="footer" class="dialog-footer">
              <div class="dialog-footer-start">
                <sl-button
                  size="small"
                  class="stale-draft-download"
                  ?disabled=${this.staleDraftBusy}
                  @click=${(): void =>
                    downloadTextFile(
                      safeReviewDownloadName(stale.draft.entry, stale.draft.base),
                      stale.draft.body
                    )}
                >
                  <sl-icon slot="prefix" name="download"></sl-icon>
                  Download draft
                </sl-button>
                <sl-button
                  size="small"
                  class="stale-draft-discard"
                  variant="danger"
                  outline
                  ?loading=${this.staleDraftBusy}
                  @click=${(): void => void this.discardStaleDraft()}
                  >Discard draft</sl-button
                >
              </div>
              <div class="dialog-footer-actions">
                <sl-button
                  size="small"
                  class="stale-draft-cancel"
                  ?disabled=${this.staleDraftBusy}
                  @click=${(): void => {
                    this.staleDraft = null;
                  }}
                  >Cancel</sl-button
                >
                <sl-button
                  size="small"
                  class="stale-draft-move"
                  variant="primary"
                  autofocus
                  ?loading=${this.staleDraftBusy}
                  @click=${(): void => void this.moveStaleDraftToCurrent()}
                  >Move my review to v${stale.currentSeq}</sl-button
                >
              </div>
            </div>
          </sl-dialog>`
        : nothing}
      ${this.draftDiscardTarget
        ? html`<sl-dialog
            class="draft-discard-dialog"
            label="Discard saved draft?"
            open
            @sl-request-close=${(e: Event): void => {
              if (this.draftDiscardBusy) e.preventDefault();
              else this.closeDiscardDraftDialog();
            }}
          >
            <p>
              Delete your saved review draft of version ${this.draftDiscardTarget.base}? This can't
              be undone.
            </p>
            ${this.draftDiscardError
              ? html`<sl-alert variant="danger" open>
                  <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
                  ${this.draftDiscardError}
                </sl-alert>`
              : nothing}
            <div slot="footer" class="dialog-footer">
              <sl-button
                size="small"
                class="draft-discard-cancel"
                ?disabled=${this.draftDiscardBusy}
                @click=${(): void => {
                  this.closeDiscardDraftDialog();
                }}
                >${this.draftDiscardConflict ? 'Close' : 'Cancel'}</sl-button
              >
              <sl-button
                size="small"
                class="draft-discard-confirm"
                variant="danger"
                ?disabled=${this.draftDiscardConflict}
                ?loading=${this.draftDiscardBusy}
                @click=${(): void => void this.confirmDiscardDraft()}
                >Discard draft</sl-button
              >
            </div>
          </sl-dialog>`
        : nothing}
      ${this.draftAbandonOpen
        ? html`<sl-dialog
            class="draft-abandon-dialog"
            label="Abandon review?"
            open
            @sl-request-close=${(e: Event): void => {
              if (e.target !== e.currentTarget) return;
              if (this.draftAbandonBusy) e.preventDefault();
              else this.closeAbandonReviewDialog();
            }}
          >
            <p>
              ${(this.draftController
                ? (this.draftSnapshot?.rev ?? this.draftController.currentRev)
                : (this.savedDraft?.rev ?? 0)) > 0
                ? "Delete your saved review draft and discard any unsaved changes without submitting? This can't be undone."
                : "Discard your review edits and exit Review mode without submitting? This can't be undone."}
            </p>
            ${this.draftAbandonError
              ? html`<sl-alert variant="danger" open>
                  <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
                  ${this.draftAbandonError}
                </sl-alert>`
              : nothing}
            <div slot="footer" class="dialog-footer">
              <sl-button
                size="small"
                class="draft-abandon-cancel"
                ?disabled=${this.draftAbandonBusy}
                @click=${(): void => {
                  this.closeAbandonReviewDialog();
                }}
                >${this.draftAbandonConflict ? 'Close' : 'Cancel'}</sl-button
              >
              <sl-button
                size="small"
                class="draft-abandon-confirm"
                variant="danger"
                ?disabled=${this.draftAbandonConflict}
                ?loading=${this.draftAbandonBusy}
                @click=${(): void => void this.confirmAbandonReview()}
                >Abandon review</sl-button
              >
            </div>
          </sl-dialog>`
        : nothing}
    `;
  }

  private renderEditor(): TemplateResult {
    const v = this.data!.version!;
    const f = this.entry!;
    return html`
      <div class="edit-bar">
        Editing ${f.path}, based on v${v.seq}. Publishing saves a new version; v${v.seq} stays as it
        is.
      </div>
      <scion-code-editor
        .content=${this.editText}
        .language=${getLanguageFromPath(f.path)}
        @content-changed=${(e: CustomEvent<{ content: string }>): void => {
          this.editText = e.detail.content;
        }}
      ></scion-code-editor>
      ${this.editError
        ? html`<sl-alert variant="danger" open>
            <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
            ${this.editError}
          </sl-alert>`
        : nothing}
      <div class="edit-footer">
        <sl-input
          size="small"
          placeholder="Note for this version (optional)"
          .value=${this.editNote}
          @sl-input=${(e: Event): void => {
            this.editNote = (e.target as HTMLInputElement).value;
          }}
        ></sl-input>
        <sl-button
          size="small"
          ?disabled=${this.editBusy}
          @click=${(): void => {
            this.editing = false;
          }}
          >Cancel</sl-button
        >
        <sl-button
          size="small"
          variant="primary"
          ?loading=${this.editBusy}
          ?disabled=${this.editText === this.text}
          @click=${(): void => void this.publishEdit()}
          >Publish new version</sl-button
        >
      </div>
      ${this.renderReviewOpenDialog()}
    `;
  }

  /**
   * The dialog shown when the hub refused an edit publish because someone
   * is reviewing the current version (ptone/scion#6849). Wait closes it and
   * keeps the edit; Publish anyway publishes with force.
   */
  private renderReviewOpenDialog(): TemplateResult | typeof nothing {
    const open = this.reviewOpen;
    if (!open) return nothing;
    const [first, ...rest] = open.reviews;
    const others = rest.length + (open.truncated ? 1 : 0);
    const who = !first
      ? 'Someone is'
      : others === 0
        ? `${first.reviewer} is`
        : `${first.reviewer} and ${open.truncated ? 'others' : `${others} ${others === 1 ? 'other' : 'others'}`} are`;
    const wait = (): void => {
      this.reviewOpen = null;
    };
    return html`
      <sl-dialog
        class="review-open-dialog"
        label="Publish over an open review?"
        open
        @sl-request-close=${(e: Event): void => {
          // Escape and the overlay mean Wait, unless a publish is running.
          if (this.editBusy) e.preventDefault();
          else wait();
        }}
      >
        <p class="review-open-who">
          <sl-icon name="exclamation-triangle"></sl-icon>
          <strong>${who} reviewing this version.</strong>
        </p>
        <ul class="review-open-list">
          ${open.reviews.map(
            (r) =>
              html`<li>
                ${r.reviewer}${r.lastActivityAt
                  ? html` — last active ${formatRelative(r.lastActivityAt)}`
                  : nothing}${r.unsavedChanges ? ', unsaved changes' : ''}
              </li>`
          )}
          ${open.truncated ? html`<li>and others</li>` : nothing}
        </ul>
        <p>
          If you publish now, their review can't be saved on this version. They keep their text.
          Your edit stays in the editor if you wait.
        </p>
        <div slot="footer" class="dialog-footer">
          <sl-button
            size="small"
            class="review-open-force"
            variant="warning"
            ?loading=${this.editBusy}
            @click=${(): void => void this.publishEdit(true)}
            >Publish anyway</sl-button
          >
          <sl-button
            size="small"
            class="review-open-wait"
            variant="primary"
            autofocus
            @click=${wait}
            >Wait</sl-button
          >
        </div>
      </sl-dialog>
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-page-artifact-detail': ScionPageArtifactDetail;
  }
}
