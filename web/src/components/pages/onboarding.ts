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

import { LitElement, html, css, nothing, type TemplateResult } from 'lit';
import { customElement, state } from 'lit/decorators.js';

import {
  TestHubBannerController,
  renderTestHubBanner,
  standaloneTestHubBannerStyles,
  testHubBannerStyles,
} from '../shared/test-hub-banner.js';

import { apiFetch, extractApiError } from '../../client/api.js';
import { getBrandName } from '../../client/branding.js';
import { observeBranding } from '../shared/brand-mark.js';
import { dispatchMembershipChanged } from '../../utils/membership-events.js';
import { loadPage } from '../../client/navigation.js';
import type { HarnessConfig } from '../../shared/types.js';
import { isFeatureEnabled, WELCOME_PROJECT_FLAG } from '../../utils/feature-flags.js';
import '../shared/dir-browser.js';

const ONBOARDING_STATUS_KEY = 'onboardingStatus';
const ONBOARDING_IMAGE_PULL_KEY = 'onboardingImagePull';
const IMAGE_PULL_POLL_INTERVAL_MS = 10_000;
const IMAGE_PULL_MAX_DURATION_MS = 30 * 60_000;
const TOTAL_STEPS = 6;

/**
 * Shown when the server has no embedded runtime broker. A workstation server
 * started without an image registry skips its broker, and the broker cannot
 * start in place once the registry is saved, so the fix is a restart.
 */
export const BROKER_RESTART_HINT = "Run 'scion server restart' to start the broker.";

interface OnboardingStatus {
  initialized: boolean;
  identitySet: boolean;
  runtimeOK: boolean;
  harnessesSeeded: boolean;
  hasWorkspace: boolean;
  complete: boolean;
  embeddedBrokerID?: string;
  imageRegistry?: string;
  /** Layer imageRegistry comes from: node_env, hub_db, file or default. */
  imageRegistrySource?: string;
  /** The value the wizard may pre-fill and save; never a node env. */
  imageRegistrySaveable?: string;
  /** Channel-aware default registry suggested by the hub when none is configured (empty for nightly). */
  imageRegistrySuggestion?: string;
  /** Effective hub-scope image tag (e.g. release version), or omitted for :latest. */
  imageTag?: string;
  gitVersion?: string;
  gitVersionOK?: boolean;
  gcloudADCAvailable?: boolean;
  autoInjectGcloudADC?: boolean;
}

/** Default registry suggested when nothing is configured. */
const DEFAULT_REGISTRY_SUGGESTION = 'ghcr.io/homebrew-scion';

/**
 * How the registry step starts from the server's setup status
 * (ptone/scion#3916): `effective` is the registry the hub resolves, `input`
 * pre-fills the field and is what a save stores, and `fromNodeEnv` is true
 * when SCION_IMAGE_REGISTRY on the server sets it, in which case nothing
 * needs saving. The field never pre-fills a node env value, so a save
 * cannot copy one server's environment into the shared setting. A hub that
 * does not report the saveable value falls back to `imageRegistry`.
 */
export function registryPrefill(
  status: Pick<
    OnboardingStatus,
    'imageRegistry' | 'imageRegistrySource' | 'imageRegistrySaveable' | 'imageRegistrySuggestion'
  > | null
): { effective: string; input: string; fromNodeEnv: boolean } {
  const effective = status?.imageRegistry ?? '';
  const reportsSaveable = status?.imageRegistrySource !== undefined;
  const saveable = reportsSaveable ? (status?.imageRegistrySaveable ?? '') : effective;
  const suggestion =
    status?.imageRegistrySuggestion !== undefined
      ? status.imageRegistrySuggestion
      : DEFAULT_REGISTRY_SUGGESTION;
  return {
    effective,
    input: saveable || suggestion,
    fromNodeEnv: status?.imageRegistrySource === 'node_env',
  };
}

/**
 * Formats the example image reference shown in the registry step preview.
 * Uses the hub's effective image tag (e.g. a release version like
 * `v0.4.0-preview.3`) when reported, falling back to `latest` for dev
 * builds or hubs that do not report `imageTag`.
 */
export function registryPreviewImage(registryInput: string, imageTag?: string): string {
  const registry = registryInput.trim() || 'your-registry';
  const tag = imageTag?.trim() || 'latest';
  return `${registry}/scion-claude:${tag}`;
}

/** One vendored skill pin of the welcome project manifest. */
export interface WelcomeSkillPin {
  repo: string;
  ref: string;
  sha: string;
}

/** The welcome project manifest: every installed byte traces to these shas. */
export interface WelcomeManifest {
  agent_team_repo: string;
  agent_team_sha: string;
  skills: WelcomeSkillPin[];
  templates: string[];
  files_sha256: string;
}

/** POST /api/v1/system/welcome/preview response. */
export interface WelcomePreview {
  preview_id: string;
  expires_at: string;
  source: { repo: string; path: string; sha: string };
  manifest: WelcomeManifest;
  file_count: number;
}

/** POST /api/v1/system/welcome/install and /skip response. */
export interface WelcomeResult {
  state: string;
  project_id?: string;
  /** The project as actually created ("welcome-1" when "welcome" is taken). */
  project_slug?: string;
  project_name?: string;
  agent_id?: string;
}

/** The name to show for the created welcome project. */
export function welcomeProjectLabel(result: WelcomeResult | null): string {
  return result?.project_name || result?.project_slug || 'welcome';
}

/**
 * Phases of the Welcome project step: off (not shown), loading (preview
 * running), preview (shas shown, Continue or Skip), installing, failed
 * (reason shown, only Next) and done (the workspace step follows).
 */
export type WelcomePhase = 'off' | 'loading' | 'preview' | 'installing' | 'failed' | 'done';

/** The sentence shown after install for a coordinator that was not started. */
export function welcomeResultNote(result: WelcomeResult | null): string {
  switch (result?.state) {
    case 'pending_credentials':
      return 'The coordinator was not started: no credentials are set up for its harness yet.';
    case 'pending_broker':
      return 'The coordinator was not started: no runtime broker is running.';
    default:
      return '';
  }
}

export interface ImagePullState {
  status: 'queued' | 'pulling' | 'done' | 'exists' | 'error';
  error?: string;
}

interface PersistedImagePull {
  jobId?: string;
  harnessIds: string[];
  startedAt: number;
}

export interface ImageStatusPill {
  cssClass: 'done' | 'pulling' | 'error' | 'queued';
  label: string;
  needsPull: boolean;
}

/**
 * Maps a harness image's status, source, and optional active pull state to the
 * Step 5 pill presentation and whether the image still needs a pull.
 */
export function resolveImageStatusPill(
  imageStatus: string | undefined,
  source?: string,
  pullState?: ImagePullState
): ImageStatusPill {
  if (pullState) {
    if (pullState.status === 'pulling') {
      return { cssClass: 'pulling', label: 'pulling', needsPull: true };
    }
    if (pullState.status === 'queued') {
      return { cssClass: 'queued', label: 'queued', needsPull: true };
    }
    if (pullState.status === 'done' || pullState.status === 'exists') {
      return { cssClass: 'done', label: '✓ ready', needsPull: false };
    }
    if (pullState.status === 'error') {
      return { cssClass: 'error', label: '⚠ error', needsPull: true };
    }
  }
  if (imageStatus === 'valid') {
    if (source === 'local') {
      return { cssClass: 'done', label: '✓ ready', needsPull: false };
    }
    return { cssClass: 'pulling', label: '↓ available', needsPull: true };
  }
  if (imageStatus === 'invalid' || imageStatus === 'missing') {
    return { cssClass: 'error', label: '✗ not found', needsPull: true };
  }
  if (imageStatus === 'error') {
    return { cssClass: 'error', label: '⚠ error', needsPull: true };
  }
  return { cssClass: 'queued', label: '? unknown', needsPull: true };
}

function imageRepoName(ref: string): string {
  const lastSlash = ref.lastIndexOf('/');
  const tail = lastSlash >= 0 ? ref.slice(lastSlash + 1) : ref;
  const atIdx = tail.indexOf('@');
  const withoutDigest = atIdx >= 0 ? tail.slice(0, atIdx) : tail;
  const colonIdx = withoutDigest.indexOf(':');
  return colonIdx >= 0 ? withoutDigest.slice(0, colonIdx) : withoutDigest;
}

/**
 * Matches a fully qualified image name from a pull SSE event (e.g.
 * `ghcr.io/homebrew-scion/scion-claude:v0.4.0`) back to its HarnessConfig.
 */
export function matchHarnessForPullImage(
  image: string,
  candidates: HarnessConfig[]
): HarnessConfig | undefined {
  const exact = candidates.find((hc) => hc.config?.image === image);
  if (exact) return exact;

  const targetRepo = imageRepoName(image);
  if (!targetRepo) return undefined;

  const byRepo = candidates.find((hc) => {
    const cfgImg = hc.config?.image;
    return cfgImg ? imageRepoName(cfgImg) === targetRepo : false;
  });
  if (byRepo) return byRepo;

  return candidates.find(
    (hc) => targetRepo === `scion-${hc.slug}` || targetRepo === `scion-${hc.harness}`
  );
}

interface DiagnosticResult {
  name: string;
  status: 'pass' | 'warn' | 'fail';
  message: string;
}

interface SystemCheckResponse {
  results: DiagnosticResult[];
  ready: boolean;
  gitVersion?: string;
  gitVersionOK?: boolean;
}

interface RuntimeResponse {
  detected: string;
  configured: string;
  available: boolean;
  availableRuntimes?: string[];
}

@customElement('scion-page-onboarding')
export class ScionPageOnboarding extends LitElement {
  @state() private currentStep = 0;
  @state() private loading = true;
  @state() private stepLoading = false;
  /** The last harness config list request failed; the step offers a retry. */
  @state() private harnessLoadFailed = false;
  @state() private error: string | null = null;

  // Step 0: Identity
  @state() private displayName = '';
  @state() private email = '';

  // Step 1: System Check
  @state() private checkResults: DiagnosticResult[] = [];
  @state() private checkReady = false;

  // Step 2: Runtime
  @state() private detectedRuntime = '';
  @state() private configuredRuntime = '';
  @state() private selectedRuntime = '';
  @state() private availableRuntimes: string[] = [];

  // Step 2b: Apple DNS warning (non-blocking)
  @state() private dnsWarning: string | null = null;

  // Step 3: Registry
  @state() private imageRegistry = '';
  @state() private registryInput = '';
  @state() private imageTag = '';
  /** The server's SCION_IMAGE_REGISTRY sets the registry; no save needed. */
  @state() private registryFromNodeEnv = false;
  @state() private registrySaving = false;
  /** Set after a registry save when the server reports no embedded broker. */
  @state() private brokerRestartNeeded = false;

  // Step 4: Harnesses + Images (merged)
  @state() private harnessConfigs: HarnessConfig[] = [];
  @state() private selectedHarnesses = new Set<string>();
  @state() private imageCheckStatuses = new Map<
    string,
    { imageStatus: string; source?: string | undefined; checking?: boolean | undefined }
  >();
  @state() private imagePullStates = new Map<string, ImagePullState>();
  @state() private imagePulling = false;
  @state() private imageRechecking = false;
  @state() private pullIndex = 0;
  @state() private pullTotal = 0;
  @state() private gitVersion = '';
  @state() private gitVersionOK = true;
  @state() private gcloudADCAvailable = false;
  @state() private autoInjectGcloudADC = false;
  private imageEventSource: EventSource | null = null;
  private imagePullPollId: number | null = null;
  private imagePullTrackedIds = new Set<string>();
  private imagePullStartedAt = 0;
  private imagePullGeneration = 0;
  private imagePullPollPromise: Promise<void> | null = null;
  private imagePullPollStopOnError = false;

  // Step 5: Welcome project (hub.welcome_project), shown before the workspace
  @state() private welcomePhase: WelcomePhase = 'off';
  @state() private welcomePreview: WelcomePreview | null = null;
  @state() private welcomeError: string | null = null;
  @state() private welcomeResult: WelcomeResult | null = null;

  // Step 6: Workspace
  @state() private workspaceMode: 'choose' | 'hub' | 'linked' = 'choose';
  @state() private wsProjectName = '';
  @state() private wsLocalPath = '';
  @state() private wsPathValidation: {
    resolved: string;
    exists: boolean;
    isDir: boolean;
    isGit: boolean;
    isManaged: boolean;
    alreadyLinked: boolean;
    error?: string;
  } | null = null;
  @state() private wsValidatingPath = false;
  @state() private wsCreating = false;
  @state() private wsEmbeddedBrokerID = '';

  /** The test-hub banner's status (shared/test-hub-banner.ts). */
  private _testHubBanner = new TestHubBannerController(this, { standalone: true });

  constructor() {
    super();
    observeBranding(this);
  }

  static override styles = css`
    ${testHubBannerStyles}
    ${standaloneTestHubBannerStyles}

    :host {
      display: flex;
      align-items: center;
      justify-content: center;
      min-height: 100vh;
      background: var(--scion-bg, #f8fafc);
      font-family: var(--scion-font-sans, system-ui, -apple-system, sans-serif);
    }

    .wizard {
      background: var(--scion-surface, #ffffff);
      border: 1px solid var(--scion-border, #e2e8f0);
      border-radius: var(--scion-radius-lg, 0.75rem);
      padding: 2.5rem;
      max-width: 36rem;
      width: 100%;
      box-shadow: 0 1px 3px rgba(0, 0, 0, 0.1);
    }

    .progress {
      margin-bottom: 2rem;
    }

    .step-label {
      font-size: 0.8rem;
      color: var(--scion-text-muted, #64748b);
      margin-bottom: 0.5rem;
    }

    h1 {
      font-size: 1.5rem;
      font-weight: 700;
      color: var(--scion-text, #1e293b);
      margin: 0 0 0.5rem 0;
    }

    h2 {
      font-size: 1.25rem;
      font-weight: 600;
      color: var(--scion-text, #1e293b);
      margin: 0 0 0.25rem 0;
    }

    p {
      color: var(--scion-text-muted, #64748b);
      margin: 0 0 1.5rem 0;
      line-height: 1.5;
    }

    .form-group {
      margin-bottom: 1.25rem;
    }

    .form-group label {
      display: block;
      font-size: 0.875rem;
      font-weight: 500;
      color: var(--scion-text, #1e293b);
      margin-bottom: 0.375rem;
    }

    .footer {
      display: flex;
      justify-content: space-between;
      align-items: center;
      margin-top: 2rem;
      padding-top: 1.5rem;
      border-top: 1px solid var(--scion-border, #e2e8f0);
    }

    .footer-right {
      display: flex;
      gap: 0.5rem;
    }

    .error-banner {
      background: var(--sl-color-danger-50, #fef2f2);
      color: var(--sl-color-danger-700, #b91c1c);
      border: 1px solid var(--sl-color-danger-200, #fecaca);
      border-radius: var(--scion-radius, 0.5rem);
      padding: 0.75rem 1rem;
      margin-bottom: 1rem;
      font-size: 0.875rem;
    }

    .welcome-manifest {
      font-size: 0.875rem;
      color: var(--scion-text, #1e293b);
      margin: 0 0 1.5rem 0;
      padding-left: 1.25rem;
    }

    .welcome-manifest code {
      font-size: 0.8rem;
      word-break: break-all;
    }

    .warning-banner {
      background: var(--sl-color-warning-50, #fefce8);
      color: var(--sl-color-warning-700, #a16207);
      border: 1px solid var(--sl-color-warning-200, #fef08a);
      border-radius: var(--scion-radius, 0.5rem);
      padding: 0.75rem 1rem;
      margin-bottom: 1rem;
      font-size: 0.875rem;
      white-space: pre-line;
    }

    .check-results {
      display: flex;
      flex-direction: column;
      gap: 0.75rem;
      margin-bottom: 1rem;
    }

    .check-item {
      display: flex;
      align-items: center;
      gap: 0.75rem;
      padding: 0.75rem 1rem;
      border-radius: var(--scion-radius, 0.5rem);
      border: 1px solid var(--scion-border, #e2e8f0);
    }

    .check-item .name {
      font-weight: 500;
      color: var(--scion-text, #1e293b);
      min-width: 5rem;
    }

    .check-item .message {
      color: var(--scion-text-muted, #64748b);
      font-size: 0.875rem;
      flex: 1;
    }

    .pill {
      display: inline-block;
      font-size: 0.75rem;
      font-weight: 600;
      padding: 0.125rem 0.5rem;
      border-radius: 9999px;
      text-transform: uppercase;
      letter-spacing: 0.025em;
    }

    .pill.pass {
      background: var(--sl-color-success-100, #dcfce7);
      color: var(--sl-color-success-700, #15803d);
    }

    .pill.warn {
      background: var(--sl-color-warning-100, #fef9c3);
      color: var(--sl-color-warning-700, #a16207);
    }

    .pill.fail {
      background: var(--sl-color-danger-100, #fee2e2);
      color: var(--sl-color-danger-700, #b91c1c);
    }

    .runtime-info {
      padding: 1rem;
      border-radius: var(--scion-radius, 0.5rem);
      border: 1px solid var(--scion-border, #e2e8f0);
      margin-bottom: 1.25rem;
    }

    .runtime-detected {
      font-size: 0.875rem;
      color: var(--scion-text-muted, #64748b);
      margin-bottom: 0.25rem;
    }

    .runtime-detected strong {
      color: var(--scion-text, #1e293b);
    }

    .harness-list {
      display: flex;
      flex-direction: column;
      gap: 0.75rem;
      margin-bottom: 1rem;
    }

    .harness-item {
      display: flex;
      align-items: center;
      gap: 0.75rem;
      padding: 0.75rem 1rem;
      border-radius: var(--scion-radius, 0.5rem);
      border: 1px solid var(--scion-border, #e2e8f0);
    }

    .harness-item .harness-name {
      font-weight: 500;
      color: var(--scion-text, #1e293b);
    }

    .placeholder-content {
      text-align: center;
      padding: 2rem 1rem;
    }

    .placeholder-content sl-icon {
      font-size: 2.5rem;
      color: var(--scion-text-muted, #64748b);
      margin-bottom: 1rem;
    }

    .done-content {
      text-align: center;
      padding: 1rem 0;
    }

    .done-content sl-icon {
      font-size: 3rem;
      color: var(--sl-color-success-500, #22c55e);
      margin-bottom: 1rem;
    }

    .loading-state {
      display: flex;
      flex-direction: column;
      align-items: center;
      gap: 1rem;
      padding: 2rem 0;
    }

    .loading-state sl-spinner {
      font-size: 2rem;
    }

    .pull-summary {
      margin-bottom: 1rem;
      display: flex;
      flex-direction: column;
      gap: 0.5rem;
    }

    .pull-summary-text {
      font-size: 0.875rem;
      color: var(--scion-text-muted, #64748b);
    }

    .image-list {
      display: flex;
      flex-direction: column;
      gap: 0.5rem;
      margin-bottom: 1.25rem;
    }

    .image-item {
      display: flex;
      align-items: center;
      gap: 0.75rem;
      padding: 0.625rem 1rem;
      border-radius: var(--scion-radius, 0.5rem);
      border: 1px solid var(--scion-border, #e2e8f0);
      font-size: 0.875rem;
    }

    .image-item .image-name {
      flex: 1;
      font-family: monospace;
      color: var(--scion-text, #1e293b);
    }

    .image-status {
      display: inline-flex;
      align-items: center;
      gap: 0.25rem;
      font-size: 0.75rem;
      font-weight: 600;
      padding: 0.125rem 0.5rem;
      border-radius: 9999px;
      text-transform: uppercase;
      letter-spacing: 0.025em;
    }

    .image-status.queued {
      background: var(--sl-color-neutral-100, #f1f5f9);
      color: var(--sl-color-neutral-600, #475569);
    }

    .image-status.pulling {
      background: var(--sl-color-primary-100, #dbeafe);
      color: var(--sl-color-primary-700, #1d4ed8);
    }

    .image-status.done,
    .image-status.exists {
      background: var(--sl-color-success-100, #dcfce7);
      color: var(--sl-color-success-700, #15803d);
    }

    .image-status.error {
      background: var(--sl-color-danger-100, #fee2e2);
      color: var(--sl-color-danger-700, #b91c1c);
    }

    .image-status sl-spinner {
      font-size: 0.75rem;
    }

    .image-pull-error {
      flex-basis: 100%;
      font-size: 0.8125rem;
      color: var(--sl-color-danger-700, #b91c1c);
      margin-top: 0.25rem;
    }

    .image-actions {
      display: flex;
      gap: 0.5rem;
      margin-bottom: 1rem;
    }

    .ws-cards {
      display: flex;
      flex-direction: column;
      gap: 0.75rem;
      margin-bottom: 1.25rem;
    }

    .ws-card {
      display: flex;
      align-items: center;
      gap: 0.75rem;
      padding: 1rem;
      border-radius: var(--scion-radius, 0.5rem);
      border: 1px solid var(--scion-border, #e2e8f0);
      cursor: pointer;
      transition: border-color 0.15s;
    }

    .ws-card:hover {
      border-color: var(--scion-primary, #3b82f6);
    }

    .ws-card sl-icon {
      font-size: 1.5rem;
      color: var(--scion-primary, #3b82f6);
      flex-shrink: 0;
    }

    .ws-card .ws-card-text {
      flex: 1;
    }

    .ws-card .ws-card-title {
      font-weight: 600;
      color: var(--scion-text, #1e293b);
      font-size: 0.9375rem;
    }

    .ws-card .ws-card-desc {
      font-size: 0.8125rem;
      color: var(--scion-text-muted, #64748b);
      margin-top: 0.125rem;
    }

    .ws-validation {
      font-size: 0.8125rem;
      margin-top: 0.375rem;
      padding: 0.5rem 0.75rem;
      border-radius: var(--scion-radius, 0.5rem);
    }

    .ws-validation.valid {
      background: var(--sl-color-success-50, #f0fdf4);
      border: 1px solid var(--sl-color-success-200, #bbf7d0);
      color: var(--sl-color-success-700, #15803d);
    }

    .ws-validation.warning {
      background: var(--sl-color-warning-50, #fefce8);
      border: 1px solid var(--sl-color-warning-200, #fef08a);
      color: var(--sl-color-warning-700, #a16207);
    }

    .ws-validation.error {
      background: var(--sl-color-danger-50, #fef2f2);
      border: 1px solid var(--sl-color-danger-200, #fecaca);
      color: var(--sl-color-danger-700, #b91c1c);
    }
  `;

  override connectedCallback(): void {
    super.connectedCallback();
    void this.initialize();
  }

  override disconnectedCallback(): void {
    super.disconnectedCallback();
    this.detachImagePullWatch();
  }

  private async initialize(): Promise<void> {
    try {
      const stored = sessionStorage.getItem(ONBOARDING_STATUS_KEY);
      let status: OnboardingStatus | null = null;

      if (stored) {
        try {
          status = JSON.parse(stored) as OnboardingStatus;
        } catch {
          /* ignore parse errors */
        }
      }

      if (!status) {
        const res = await apiFetch('/api/v1/system/status');
        if (res.ok) {
          status = (await res.json()) as OnboardingStatus;
          sessionStorage.setItem(ONBOARDING_STATUS_KEY, JSON.stringify(status));
        }
      }

      const prefill = registryPrefill(status ?? null);
      this.imageRegistry = prefill.effective;
      this.registryInput = prefill.input;
      this.registryFromNodeEnv = prefill.fromNodeEnv;
      this.imageTag = status?.imageTag ?? '';
      if (status?.gitVersion !== undefined) this.gitVersion = status.gitVersion;
      if (status?.gitVersionOK !== undefined) this.gitVersionOK = status.gitVersionOK;
      if (status?.gcloudADCAvailable) this.gcloudADCAvailable = true;
      if (status?.autoInjectGcloudADC) this.autoInjectGcloudADC = true;

      // Resume: advance past completed steps only if user has previously started
      const previouslyStarted = sessionStorage.getItem('onboardingStarted') === 'true';
      if (status && previouslyStarted) {
        if (status.identitySet && this.currentStep === 0) this.currentStep = 1;
        if (status.runtimeOK && this.currentStep <= 2)
          this.currentStep = Math.max(this.currentStep, 3);
        if (status.harnessesSeeded && this.currentStep <= 3)
          this.currentStep = Math.max(this.currentStep, 4);
      }
      // A resume that lands on the harness step loads its list like every
      // other way into the step.
      if (this.currentStep === 4) await this.enterHarnessStep();

      // Prefill identity from current user
      try {
        const meRes = await apiFetch('/api/v1/auth/me');
        if (meRes.ok) {
          const me = (await meRes.json()) as { displayName?: string; email?: string };
          if (me.displayName) this.displayName = me.displayName;
          if (me.email) this.email = me.email;
        }
      } catch {
        /* ignore */
      }
    } finally {
      this.loading = false;
    }
  }

  override render() {
    if (this.loading) {
      return html`
        ${renderTestHubBanner(this._testHubBanner.status)}
        <div class="wizard">
          <div class="loading-state">
            <sl-spinner></sl-spinner>
            <p>Loading...</p>
          </div>
        </div>
      `;
    }

    return html`
      ${renderTestHubBanner(this._testHubBanner.status)}
      <div class="wizard">
        ${this.currentStep < TOTAL_STEPS
          ? html`
              <div class="progress">
                <div class="step-label">Step ${this.currentStep + 1} of ${TOTAL_STEPS}</div>
                <sl-progress-bar
                  value=${Math.round((this.currentStep / TOTAL_STEPS) * 100)}
                ></sl-progress-bar>
              </div>
            `
          : nothing}
        ${this.error ? html`<div class="error-banner">${this.error}</div>` : nothing}
        ${this.dnsWarning ? html`<div class="warning-banner">${this.dnsWarning}</div>` : nothing}
        ${this.brokerRestartNeeded
          ? html`<div class="warning-banner">
              The runtime broker is not running. ${BROKER_RESTART_HINT}
            </div>`
          : nothing}
        ${this.renderStep()}
      </div>
    `;
  }

  private renderStep() {
    switch (this.currentStep) {
      case 0:
        return this.renderIdentity();
      case 1:
        return this.renderSystemCheck();
      case 2:
        return this.renderRuntime();
      case 3:
        return this.renderRegistry();
      case 4:
        return this.renderHarnessesAndImages();
      case 5:
        return this.welcomeStepActive()
          ? this.renderWelcomeProject()
          : this.renderWorkspacePlaceholder();
      case 6:
        return this.renderDone();
      default:
        return nothing;
    }
  }

  // ── Step 0: Welcome / Identity ──

  private renderIdentity() {
    return html`
      <h1>Welcome to ${getBrandName()}</h1>
      <p>Let's get your workstation set up. First, tell us who you are.</p>

      <div class="form-group">
        <label>Display Name</label>
        <sl-input
          placeholder="Your name"
          value=${this.displayName}
          @sl-input=${(e: Event) => {
            this.displayName = (e.target as HTMLInputElement).value;
          }}
        ></sl-input>
      </div>

      <div class="form-group">
        <label>Email</label>
        <sl-input
          type="email"
          placeholder="you@example.com"
          value=${this.email}
          @sl-input=${(e: Event) => {
            this.email = (e.target as HTMLInputElement).value;
          }}
        ></sl-input>
      </div>

      <div class="footer">
        <div></div>
        <div class="footer-right">
          <sl-button
            variant="primary"
            ?loading=${this.stepLoading}
            @click=${this.handleIdentityNext}
            >Next</sl-button
          >
        </div>
      </div>
    `;
  }

  private async handleIdentityNext(): Promise<void> {
    if (!this.displayName.trim() && !this.email.trim()) {
      this.error = 'Please enter at least a display name or email.';
      return;
    }

    this.error = null;
    this.stepLoading = true;
    try {
      const res = await apiFetch('/api/v1/system/identity', {
        method: 'PUT',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ displayName: this.displayName.trim(), email: this.email.trim() }),
      });
      if (!res.ok) {
        this.error = await extractApiError(res, 'Failed to save identity');
        return;
      }
      sessionStorage.setItem('onboardingStarted', 'true');
      this.currentStep = 1;
      void this.loadSystemCheck();
    } finally {
      this.stepLoading = false;
    }
  }

  // ── Step 1: System Check ──

  private renderSystemCheck() {
    return html`
      <h2>System Check</h2>
      <p>Verifying your environment is ready.</p>

      ${this.stepLoading
        ? html`
            <div class="loading-state">
              <sl-spinner></sl-spinner>
              <p>Running checks...</p>
            </div>
          `
        : html`
            <div class="check-results">
              ${this.checkResults.map(
                (r) => html`
                  <div class="check-item">
                    <span class="pill ${r.status}">${r.status}</span>
                    <span class="name">${r.name}</span>
                    <span class="message">${r.message}</span>
                  </div>
                `
              )}
              ${!this.gitVersionOK && this.gitVersion
                ? html`
                    <div class="check-item">
                      <span class="pill warn">warn</span>
                      <span class="name">Git version</span>
                      <span class="message">
                        Git 2.48+ is required for agent worktrees. Detected: ${this.gitVersion}. Run
                        <code>brew install git</code> to upgrade.
                      </span>
                    </div>
                  `
                : nothing}
            </div>
          `}

      <div class="footer">
        <sl-button
          variant="text"
          @click=${() => {
            this.currentStep = 0;
          }}
          >Back</sl-button
        >
        <div class="footer-right">
          <sl-button
            variant="default"
            ?loading=${this.stepLoading}
            @click=${() => {
              void this.loadSystemCheck();
            }}
          >
            Re-check
          </sl-button>
          <sl-button
            variant="primary"
            ?disabled=${!this.checkReady || this.stepLoading}
            @click=${() => {
              this.currentStep = 2;
              void this.loadRuntime();
            }}
            >Next</sl-button
          >
        </div>
      </div>
    `;
  }

  private async loadSystemCheck(): Promise<void> {
    this.stepLoading = true;
    this.error = null;
    try {
      const res = await apiFetch('/api/v1/system/check');
      if (!res.ok) {
        this.error = await extractApiError(res, 'System check failed');
        return;
      }
      const data = (await res.json()) as SystemCheckResponse;
      this.checkResults = data.results;
      this.checkReady = data.ready;
      if (data.gitVersion !== undefined) {
        this.gitVersion = data.gitVersion;
      } else if (data.gitVersionOK !== undefined) {
        this.gitVersion = '';
      }
      if (data.gitVersionOK !== undefined) {
        this.gitVersionOK = data.gitVersionOK;
      }
      if (data.gitVersion !== undefined || data.gitVersionOK !== undefined) {
        this.updateCachedOnboardingGitVersion(this.gitVersion, this.gitVersionOK);
      }
    } catch {
      this.error = 'Failed to connect to the server.';
    } finally {
      this.stepLoading = false;
    }
  }

  private updateCachedOnboardingGitVersion(gitVersion: string, gitVersionOK: boolean): void {
    const stored = sessionStorage.getItem(ONBOARDING_STATUS_KEY);
    if (!stored) return;
    try {
      const status = JSON.parse(stored) as OnboardingStatus;
      status.gitVersion = gitVersion;
      status.gitVersionOK = gitVersionOK;
      sessionStorage.setItem(ONBOARDING_STATUS_KEY, JSON.stringify(status));
    } catch {
      /* ignore parse errors */
    }
  }

  // ── Step 2: Runtime ──

  private renderRuntime() {
    return html`
      <h2>Container Runtime</h2>
      <p>Select the container runtime for your workstation.</p>

      ${this.stepLoading
        ? html`
            <div class="loading-state">
              <sl-spinner></sl-spinner>
              <p>Detecting runtime...</p>
            </div>
          `
        : html`
            <div class="runtime-info">
              <div class="runtime-detected">
                Detected: <strong>${this.detectedRuntime || 'none'}</strong>
              </div>
              ${this.configuredRuntime
                ? html`
                    <div class="runtime-detected">
                      Currently configured: <strong>${this.configuredRuntime}</strong>
                    </div>
                  `
                : nothing}
            </div>

            <div class="form-group">
              <label>Runtime</label>
              <sl-select
                value=${this.selectedRuntime}
                @sl-change=${(e: Event) => {
                  this.selectedRuntime = (e.target as HTMLSelectElement).value;
                }}
              >
                ${this.renderRuntimeOption('docker', 'Docker')}
                ${this.renderRuntimeOption('podman', 'Podman')}
                ${this.renderRuntimeOption('container', 'Container (Apple Virtualization)')}
              </sl-select>
            </div>
          `}

      <div class="footer">
        <sl-button
          variant="text"
          @click=${() => {
            this.currentStep = 1;
          }}
          >Back</sl-button
        >
        <div class="footer-right">
          <sl-button
            variant="primary"
            ?loading=${this.stepLoading}
            ?disabled=${!this.selectedRuntime}
            @click=${this.handleRuntimeNext}
            >Next</sl-button
          >
        </div>
      </div>
    `;
  }

  private async loadRuntime(): Promise<void> {
    this.stepLoading = true;
    this.error = null;
    try {
      const res = await apiFetch('/api/v1/system/runtime');
      if (!res.ok) {
        this.error = await extractApiError(res, 'Failed to load runtime info');
        return;
      }
      const data = (await res.json()) as RuntimeResponse;
      this.detectedRuntime = data.detected;
      this.configuredRuntime = data.configured;
      this.availableRuntimes = data.availableRuntimes ?? [];
      this.selectedRuntime = data.configured || data.detected || 'docker';
    } catch {
      this.error = 'Failed to connect to the server.';
    } finally {
      this.stepLoading = false;
    }
  }

  private renderRuntimeOption(value: string, label: string) {
    const isAvailable = this.availableRuntimes.includes(value);
    const isDetected = this.detectedRuntime === value;
    let suffix = '';
    if (isDetected) {
      suffix = ' (detected)';
    } else if (!isAvailable) {
      suffix = ' (not detected)';
    }
    return html`<sl-option value=${value} ?disabled=${!isAvailable}>${label}${suffix}</sl-option>`;
  }

  private async handleRuntimeNext(): Promise<void> {
    this.error = null;
    this.dnsWarning = null;
    this.stepLoading = true;
    try {
      const res = await apiFetch('/api/v1/system/runtime', {
        method: 'PUT',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ runtime: this.selectedRuntime }),
      });
      if (!res.ok) {
        this.error = await extractApiError(res, 'Failed to save runtime');
        return;
      }

      if (this.selectedRuntime === 'container') {
        this.dnsWarning =
          'Apple Container requires a DNS rule for agent connectivity. Run once (and after each reboot):\n' +
          '  sudo container system dns create host.containers.internal --localhost 203.0.113.1\n' +
          'See: https://googlecloudplatform.github.io/scion/local/apple-container/';
      }

      this.currentStep = 3;
    } finally {
      this.stepLoading = false;
    }
  }

  // ── Step 3: Registry ──

  private renderRegistry() {
    if (this.registryFromNodeEnv) {
      return this.renderRegistryFromNodeEnv();
    }
    return html`
      <h2>Image Registry</h2>
      <p>
        Enter the container image registry where Scion images are hosted. This is required to pull
        harness images.
      </p>
      <div class="form-group">
        <label>Registry URL</label>
        <sl-input
          placeholder="e.g. us-central1-docker.pkg.dev/my-project/scion"
          value=${this.registryInput}
          @sl-input=${(e: Event) => {
            this.registryInput = (e.target as HTMLInputElement).value;
          }}
        ></sl-input>
      </div>
      <p style="font-size:0.8125rem;color:var(--scion-text-muted,#64748b);">
        Images like <code>${registryPreviewImage(this.registryInput, this.imageTag)}</code> will be
        pulled during setup.
      </p>
      <div class="footer">
        <sl-button
          variant="text"
          @click=${() => {
            this.currentStep = 2;
          }}
          >Back</sl-button
        >
        <div class="footer-right">
          <sl-button
            variant="default"
            @click=${() => {
              void this.enterHarnessStep();
            }}
            >Skip for now</sl-button
          >
          <sl-button
            variant="primary"
            ?loading=${this.registrySaving}
            ?disabled=${!this.registryInput.trim()}
            @click=${this.handleSaveRegistryAndNext}
            >Next</sl-button
          >
        </div>
      </div>
    `;
  }

  /** The registry step when SCION_IMAGE_REGISTRY on the server sets it. */
  private renderRegistryFromNodeEnv() {
    return html`
      <h2>Image Registry</h2>
      <p>
        The server's <code>SCION_IMAGE_REGISTRY</code> environment variable sets the registry:
        <code>${this.imageRegistry}</code>. It overrides any saved value on this server, so nothing
        needs to be saved here.
      </p>
      <div class="footer">
        <sl-button
          variant="text"
          @click=${() => {
            this.currentStep = 2;
          }}
          >Back</sl-button
        >
        <div class="footer-right">
          <sl-button
            variant="primary"
            @click=${() => {
              void this.enterHarnessStep();
            }}
            >Next</sl-button
          >
        </div>
      </div>
    `;
  }

  private async handleSaveRegistryAndNext(): Promise<void> {
    await this.handleSaveRegistry();
    if (!this.error) {
      void this.enterHarnessStep();
    }
  }

  // ── Step 4: Harnesses + Images (merged) ──

  private renderHarnessesAndImages() {
    const registry = this.imageRegistry || this.registryInput;
    const selectedList = this.harnessConfigs.filter((hc) => this.selectedHarnesses.has(hc.slug));
    const needsPull = selectedList.filter((hc) => {
      const cs = this.imageCheckStatuses.get(hc.id);
      const status = cs?.imageStatus ?? hc.imageStatus ?? 'unknown';
      const source = cs?.source;
      return resolveImageStatusPill(status, source, this.imagePullStates.get(hc.id)).needsPull;
    });
    return html`
      <h2>AI Harnesses</h2>
      <p>Select harnesses and ensure container images are ready.</p>

      ${this.stepLoading
        ? html`
            <div class="loading-state">
              <sl-spinner></sl-spinner>
              <p>Loading harness configurations...</p>
            </div>
          `
        : html`
            ${this.imagePulling && this.pullTotal > 0
              ? html`
                  <div class="pull-summary">
                    <div class="pull-summary-text">
                      Pulling image ${this.pullIndex} of ${this.pullTotal}...
                    </div>
                    <sl-progress-bar
                      value=${Math.round((this.pullIndex / this.pullTotal) * 100)}
                    ></sl-progress-bar>
                  </div>
                `
              : nothing}
            ${this.harnessLoadFailed
              ? html`
                  <div style="margin-bottom:1rem;">
                    <sl-button
                      variant="default"
                      size="small"
                      class="harness-load-retry"
                      @click=${() => void this.loadHarnessConfigs()}
                      >Retry</sl-button
                    >
                  </div>
                `
              : nothing}

            <div class="harness-list">
              ${this.harnessConfigs.map((hc) => {
                const cs = this.imageCheckStatuses.get(hc.id);
                const pullState = this.imagePullStates.get(hc.id);
                const imageStatus = cs?.imageStatus ?? hc.imageStatus ?? 'unknown';
                const source = cs?.source;
                const checking = cs?.checking ?? false;
                const pill = resolveImageStatusPill(imageStatus, source, pullState);
                const imageName = hc.config?.image ?? '';
                const displayName = hc.displayName || hc.name;

                return html`
                  <div class="harness-item" style="flex-wrap:wrap;">
                    <sl-checkbox
                      ?checked=${this.selectedHarnesses.has(hc.slug)}
                      @sl-change=${(e: Event) => {
                        const checked = (e.target as HTMLInputElement).checked;
                        const next = new Set(this.selectedHarnesses);
                        if (checked) {
                          next.add(hc.slug);
                        } else {
                          next.delete(hc.slug);
                        }
                        this.selectedHarnesses = next;
                      }}
                    >
                      <span class="harness-name">${displayName}</span>
                    </sl-checkbox>
                    <span
                      style="flex:1;font-family:monospace;font-size:0.8125rem;color:var(--scion-text-muted,#64748b);text-align:right;"
                    >
                      ${imageName}
                    </span>
                    ${pullState?.status === 'pulling'
                      ? html`<span class="image-status pulling"
                          ><sl-spinner></sl-spinner> pulling</span
                        >`
                      : checking
                        ? html`<span class="image-status pulling"
                            ><sl-spinner></sl-spinner> checking</span
                          >`
                        : html`<span class="image-status ${pill.cssClass}">${pill.label}</span>`}
                    ${pullState?.status === 'error' && pullState.error
                      ? html`<div class="image-pull-error">${pullState.error}</div>`
                      : nothing}
                  </div>
                `;
              })}
            </div>

            ${this.selectedHarnesses.size > 0
              ? html`
                  <div class="image-actions" style="margin-top:1rem;display:flex;gap:0.5rem;">
                    ${needsPull.length > 0
                      ? html`
                          <sl-button
                            variant="primary"
                            size="small"
                            ?loading=${this.imagePulling}
                            ?disabled=${this.imagePulling || !registry}
                            @click=${this.handlePullSelected}
                            >Pull selected</sl-button
                          >
                        `
                      : nothing}
                    <sl-button
                      variant="default"
                      size="small"
                      ?loading=${this.imageRechecking}
                      ?disabled=${this.imagePulling || this.imageRechecking}
                      @click=${this.handleRecheckImages}
                      >Re-check</sl-button
                    >
                  </div>
                `
              : nothing}

            <p style="font-size:0.8125rem;color:var(--scion-text-muted,#64748b);margin-top:1rem;">
              Additional harnesses can be imported and configured from Hub settings after
              onboarding.
            </p>
          `}
      ${this.gcloudADCAvailable
        ? html`
            <div
              style="margin-top:1rem;padding:0.75rem 1rem;border:1px solid var(--sl-color-neutral-200);border-radius:var(--sl-border-radius-medium);background:var(--sl-color-neutral-50);"
            >
              <sl-checkbox
                ?checked=${this.autoInjectGcloudADC}
                @sl-change=${(e: Event) => {
                  this.autoInjectGcloudADC = (e.target as HTMLInputElement).checked;
                }}
              >
                Automatically inject gcloud credentials into agent containers
              </sl-checkbox>
              <p
                style="font-size:0.75rem;color:var(--scion-text-muted,#64748b);margin:0.25rem 0 0 1.75rem;"
              >
                Detected: ~/.config/gcloud/application_default_credentials.json
              </p>
            </div>
          `
        : nothing}

      <div class="footer">
        <sl-button
          variant="text"
          @click=${() => {
            this.detachImagePullWatch();
            this.currentStep = 3;
          }}
          >Back</sl-button
        >
        <div class="footer-right">
          <sl-button
            variant="default"
            @click=${() => {
              this.detachImagePullWatch();
              void this.enterStepAfterHarnesses();
            }}
          >
            Skip for now
          </sl-button>
          <sl-button
            variant="primary"
            ?loading=${this.stepLoading}
            ?disabled=${this.selectedHarnesses.size === 0}
            @click=${this.handleHarnessesNext}
            >Next</sl-button
          >
        </div>
      </div>
    `;
  }

  /**
   * Shows the harness step and loads the hub's harness configs it lists.
   * Every way into the step goes through here, including a resume.
   */
  private enterHarnessStep(): Promise<void> {
    this.currentStep = 4;
    return this.loadHarnessConfigs();
  }

  private async loadHarnessConfigs(): Promise<void> {
    this.stepLoading = true;
    this.error = null;
    this.harnessLoadFailed = false;
    try {
      const res = await apiFetch('/api/v1/harness-configs?scope=global&status=active');
      if (res.ok) {
        const data = (await res.json()) as { harnessConfigs: HarnessConfig[] };
        this.harnessConfigs = data.harnessConfigs ?? [];
        const preselected = new Set<string>();
        for (const hc of this.harnessConfigs) {
          if (hc.imageStatus === 'valid') {
            preselected.add(hc.slug);
          }
        }
        if (this.selectedHarnesses.size === 0) {
          this.selectedHarnesses = preselected;
        }
        this.resumePersistedImagePull();
        void this.checkStaleImageStatuses();
      } else {
        this.harnessLoadFailed = true;
        const message = await extractApiError(res, 'Failed to load harness configurations');
        this.error = `${message} (HTTP ${res.status}). Retry, or check the server log.`;
      }
    } catch {
      this.harnessLoadFailed = true;
      this.error = 'Failed to load harness configurations. Retry, or check the server log.';
    } finally {
      this.stepLoading = false;
    }
  }

  private async checkStaleImageStatuses(): Promise<void> {
    const staleConfigs = this.harnessConfigs.filter((hc) => {
      if (!hc.config?.image) return false;
      if (this.imagePullTrackedIds.has(hc.id)) return false;
      if (this.imageCheckStatuses.get(hc.id)?.checking) return false;
      if (hc.imageStatus === 'unknown' || !hc.imageStatus) return true;
      // Persisted harness-config rows omit image source (local vs registry),
      // so re-check valid configs when source has not been resolved yet.
      if (hc.imageStatus === 'valid' && !this.imageCheckStatuses.get(hc.id)?.source) {
        return true;
      }
      if (hc.imageStatusCheckedAt) {
        const checkedAt = new Date(hc.imageStatusCheckedAt).getTime();
        return Date.now() - checkedAt > 5 * 60 * 1000;
      }
      return true;
    });

    const batchSize = 4;
    for (let i = 0; i < staleConfigs.length; i += batchSize) {
      const batch = staleConfigs.slice(i, i + batchSize);
      await Promise.all(batch.map((hc) => this.checkImageStatus(hc)));
    }
  }

  private async checkImageStatus(hc: HarnessConfig): Promise<void> {
    const next = new Map(this.imageCheckStatuses);
    next.set(hc.id, { imageStatus: hc.imageStatus ?? 'unknown', checking: true });
    this.imageCheckStatuses = next;

    try {
      const res = await apiFetch(`/api/v1/harness-configs/${hc.id}/check-image`, {
        method: 'POST',
      });
      if (res.ok) {
        const data = (await res.json()) as { image_status: string; source?: string };
        const updated = new Map(this.imageCheckStatuses);
        updated.set(hc.id, {
          imageStatus: data.image_status,
          source: data.source,
          checking: false,
        });
        this.imageCheckStatuses = updated;
      } else {
        const updated = new Map(this.imageCheckStatuses);
        updated.set(hc.id, { imageStatus: 'error', checking: false });
        this.imageCheckStatuses = updated;
      }
    } catch {
      const updated = new Map(this.imageCheckStatuses);
      updated.set(hc.id, { imageStatus: 'error', checking: false });
      this.imageCheckStatuses = updated;
    }
  }

  private async handleHarnessesNext(): Promise<void> {
    this.error = null;
    this.stepLoading = true;
    try {
      const res = await apiFetch('/api/v1/system/init', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ harnesses: [...this.selectedHarnesses] }),
      });
      if (!res.ok) {
        this.error = await extractApiError(res, 'Failed to initialize harnesses');
        return;
      }
      // Save gcloud ADC injection preference if the option was shown.
      // auto_inject_gcloud_adc is a file-only workstation setting, so it goes
      // through the workstation-settings endpoint, which writes settings.yaml
      // on every DB driver. The admin server-config PUT is DB-backed whenever
      // the hub has operational settings and has no home for this key.
      if (this.gcloudADCAvailable) {
        const adcRes = await apiFetch('/api/v1/system/workstation-settings', {
          method: 'PATCH',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({
            auto_inject_gcloud_adc: this.autoInjectGcloudADC,
          }),
        });
        if (!adcRes.ok) {
          this.error = await extractApiError(
            adcRes,
            'Failed to save the gcloud credentials preference'
          );
          return;
        }
      }
      this.detachImagePullWatch();
      await this.enterStepAfterHarnesses();
    } finally {
      this.stepLoading = false;
    }
  }

  // ── Step 5: Welcome project ──

  /**
   * Moves past the harness step. With hub.welcome_project on, the Welcome
   * project step runs first: its preview downloads and pins the templates.
   */
  private async enterStepAfterHarnesses(): Promise<void> {
    this.currentStep = 5;
    if (this.welcomePhase !== 'off' || !isFeatureEnabled(WELCOME_PROJECT_FLAG)) return;
    await this.loadWelcomePreview();
  }

  private welcomeStepActive(): boolean {
    return this.welcomePhase !== 'off' && this.welcomePhase !== 'done';
  }

  private async loadWelcomePreview(): Promise<void> {
    this.welcomePhase = 'loading';
    this.welcomeError = null;
    try {
      const res = await apiFetch('/api/v1/system/welcome/preview', { method: 'POST' });
      if (res.ok) {
        this.welcomePreview = (await res.json()) as WelcomePreview;
        this.welcomePhase = 'preview';
        return;
      }
      if (res.status === 409 || res.status === 404) {
        // Already run (or not offered by this hub): go on to the workspace.
        this.welcomePhase = 'done';
        return;
      }
      this.welcomeError = await extractApiError(res, 'The welcome project could not be prepared');
      this.welcomePhase = 'failed';
    } catch {
      this.welcomeError = 'The welcome project could not be prepared';
      this.welcomePhase = 'failed';
    }
  }

  private async handleWelcomeContinue(): Promise<void> {
    if (!this.welcomePreview) return;
    this.welcomePhase = 'installing';
    this.welcomeError = null;
    try {
      const res = await apiFetch('/api/v1/system/welcome/install', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ preview_id: this.welcomePreview.preview_id }),
      });
      if (!res.ok) {
        this.welcomeError = await extractApiError(
          res,
          'The welcome project could not be installed'
        );
        this.welcomePhase = 'failed';
        return;
      }
      this.welcomeResult = (await res.json()) as WelcomeResult;
      if (this.welcomeResult.project_id) {
        dispatchMembershipChanged({ kind: 'project', id: this.welcomeResult.project_id });
      }
      this.welcomePhase = 'done';
    } catch {
      this.welcomeError = 'The welcome project could not be installed';
      this.welcomePhase = 'failed';
    }
  }

  private async handleWelcomeSkip(): Promise<void> {
    this.welcomeError = null;
    try {
      const res = await apiFetch('/api/v1/system/welcome/skip', { method: 'POST' });
      if (!res.ok && res.status !== 409) {
        this.welcomeError = await extractApiError(res, 'Skipping the welcome project failed');
        return;
      }
      this.welcomePhase = 'done';
    } catch {
      this.welcomeError = 'Skipping the welcome project failed';
    }
  }

  private renderWelcomeProject(): TemplateResult {
    const pv = this.welcomePreview;
    return html`
      <h2>Welcome project</h2>
      <p>
        ${getBrandName()} can set up a "welcome" project with the latest agent-team templates and a
        coordinator agent that greets you in chat.
      </p>
      ${this.welcomePhase === 'loading'
        ? html`<div class="loading-state">
            <sl-spinner></sl-spinner>
            <p>Downloading and checking the templates...</p>
          </div>`
        : nothing}
      ${this.welcomePhase === 'failed'
        ? html`<div class="error-banner">
            ${this.welcomeError ?? 'The welcome project could not be set up'}
          </div>`
        : nothing}
      ${pv && (this.welcomePhase === 'preview' || this.welcomePhase === 'installing')
        ? html`
            <p>These exact versions will be installed:</p>
            <ul class="welcome-manifest">
              <li>
                Templates from ${pv.source.repo}/${pv.source.path} at
                <code>${pv.source.sha}</code>: ${pv.manifest.templates.join(', ')}
              </li>
              ${pv.manifest.skills.map(
                (s) =>
                  html`<li>
                    Skill from ${s.repo}${s.ref ? html` (${s.ref})` : nothing} at
                    <code>${s.sha}</code>
                  </li>`
              )}
            </ul>
            ${this.welcomeError
              ? html`<div class="error-banner">${this.welcomeError}</div>`
              : nothing}
          `
        : nothing}
      <div class="footer">
        <div></div>
        <div class="footer-right">
          ${this.welcomePhase === 'failed'
            ? html`<sl-button
                variant="primary"
                @click=${(): void => {
                  this.welcomePhase = 'done';
                }}
                >Next</sl-button
              >`
            : html`
                <sl-button
                  variant="default"
                  ?disabled=${this.welcomePhase === 'loading' || this.welcomePhase === 'installing'}
                  @click=${this.handleWelcomeSkip}
                  >Skip</sl-button
                >
                <sl-button
                  variant="primary"
                  ?disabled=${this.welcomePhase !== 'preview'}
                  ?loading=${this.welcomePhase === 'installing'}
                  @click=${this.handleWelcomeContinue}
                  >Continue</sl-button
                >
              `}
        </div>
      </div>
    `;
  }

  private async handlePullSelected(): Promise<void> {
    if (this.imagePulling) return;
    this.error = null;
    const selectedList = this.harnessConfigs.filter((hc) => this.selectedHarnesses.has(hc.slug));
    const targets = selectedList.filter((hc) => {
      const cs = this.imageCheckStatuses.get(hc.id);
      const status = cs?.imageStatus ?? hc.imageStatus ?? 'unknown';
      const source = cs?.source;
      return resolveImageStatusPill(status, source, this.imagePullStates.get(hc.id)).needsPull;
    });

    if (targets.length === 0) {
      this.imagePulling = false;
      return;
    }

    this.imagePulling = true;
    const nextPullStates = new Map(this.imagePullStates);
    for (const hc of targets) {
      nextPullStates.set(hc.id, { status: 'pulling' });
    }
    this.imagePullStates = nextPullStates;

    const clearPendingPullStates = () => {
      const cleared = new Map(this.imagePullStates);
      for (const hc of targets) {
        if (cleared.get(hc.id)?.status === 'pulling') {
          cleared.delete(hc.id);
        }
      }
      this.imagePullStates = cleared;
    };

    try {
      const res = await apiFetch('/api/v1/system/images/pull', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ harnesses: targets.map((hc) => hc.slug) }),
      });
      if (res.status === 409) {
        // A pull is already running on the hub — attach to it instead of
        // surfacing a bare 409 error.
        const persisted = this.readPersistedImagePull();
        this.attachToImagePull(persisted?.jobId ?? null, targets, persisted?.startedAt);
        return;
      }
      if (!res.ok) {
        this.error = await extractApiError(res, 'Failed to start image pull');
        clearPendingPullStates();
        this.imagePulling = false;
        return;
      }
      const data = (await res.json()) as { jobId: string };
      this.attachToImagePull(data.jobId, targets);
    } catch {
      this.error = 'Failed to connect to the server.';
      clearPendingPullStates();
      this.imagePulling = false;
    }
  }

  private attachToImagePull(
    jobId: string | null,
    targets: HarnessConfig[],
    startedAt = Date.now()
  ): void {
    this.cleanupImageEvents();
    this.imagePullGeneration++;
    this.imagePullPollPromise = null;
    this.imagePullPollStopOnError = false;

    this.imagePulling = true;
    this.imagePullStartedAt = startedAt;
    this.imagePullTrackedIds = new Set(targets.map((hc) => hc.id));

    const nextPullStates = new Map(this.imagePullStates);
    for (const hc of targets) {
      const existing = nextPullStates.get(hc.id);
      if (existing?.status !== 'done' && existing?.status !== 'exists') {
        nextPullStates.set(hc.id, { status: 'pulling' });
      }
    }
    this.imagePullStates = nextPullStates;

    this.writePersistedImagePull({
      ...(jobId ? { jobId } : {}),
      harnessIds: [...this.imagePullTrackedIds],
      startedAt,
    });

    if (jobId) {
      this.subscribeToImageJob(jobId);
    }

    // Immediately re-check statuses after subscribing to catch events that
    // completed before the SSE stream opened (or before a reload/409 attach).
    void this.pollPullStatuses({ stopOnError: false });

    this.imagePullPollId = window.setInterval(() => {
      if (Date.now() - this.imagePullStartedAt >= IMAGE_PULL_MAX_DURATION_MS) {
        void this.handlePullMaxDurationExceeded();
        return;
      }
      void this.pollPullStatuses({ stopOnError: false });
    }, IMAGE_PULL_POLL_INTERVAL_MS);
  }

  private subscribeToImageJob(jobId: string): void {
    const url = `/events?sub=${encodeURIComponent('system.images.' + jobId)}`;
    const es = new EventSource(url);
    this.imageEventSource = es;

    es.addEventListener('update', (event: Event) => {
      if (this.imageEventSource !== es) return;
      try {
        const wrapper = JSON.parse((event as MessageEvent<string>).data) as {
          subject: string;
          data?: Record<string, unknown>;
        };
        const d = wrapper.data;
        if (!d) return;

        if (d['image']) {
          const fullImageName = d['image'] as string;
          const status = d['status'] as string;

          if (
            status !== 'queued' &&
            typeof d['index'] === 'number' &&
            typeof d['total'] === 'number'
          ) {
            this.pullIndex = d['index'];
            this.pullTotal = d['total'];
          }

          const trackedConfigs = this.harnessConfigs.filter((hc) =>
            this.imagePullTrackedIds.has(hc.id)
          );
          const matched =
            matchHarnessForPullImage(fullImageName, trackedConfigs) ??
            matchHarnessForPullImage(fullImageName, this.harnessConfigs);

          if (matched) {
            const nextPull = new Map(this.imagePullStates);
            if (status === 'queued') {
              nextPull.set(matched.id, { status: 'queued' });
            } else if (status === 'pulling') {
              nextPull.set(matched.id, { status: 'pulling' });
            } else if (status === 'done' || status === 'exists') {
              nextPull.set(matched.id, { status });
              const nextCheck = new Map(this.imageCheckStatuses);
              nextCheck.set(matched.id, {
                imageStatus: 'valid',
                source: 'local',
                checking: false,
              });
              this.imageCheckStatuses = nextCheck;
            } else if (status === 'error') {
              const errMsg = (d['error'] as string) || 'Failed to pull image.';
              nextPull.set(matched.id, { status: 'error', error: errMsg });
            }
            this.imagePullStates = nextPull;
          }

          if (
            (status === 'done' || status === 'exists' || status === 'error') &&
            this.checkIfTrackedPullsComplete()
          ) {
            this.finishPull();
          }
        } else if (d['status'] === 'error') {
          this.error = (d['error'] as string) || 'An error occurred during image pull.';
          const nextPull = new Map(this.imagePullStates);
          for (const id of this.imagePullTrackedIds) {
            const st = nextPull.get(id)?.status;
            if (st === 'pulling' || st === 'queued') {
              nextPull.delete(id);
            }
          }
          this.imagePullStates = nextPull;
          this.finishPull();
        }
      } catch (err) {
        console.error('[Onboarding] Failed to parse image event:', err);
      }
    });

    // Heartbeats confirm the SSE stream is alive during long downloads.
    es.addEventListener('heartbeat', () => {
      /* keep stream open */
    });

    es.onerror = () => {
      if (this.imageEventSource !== es) return;
      es.close();
      this.imageEventSource = null;
      // Stream dropped — immediately re-check image statuses so the UI reflects
      // real local state (and keep polling if images are still downloading).
      void this.pollPullStatuses({ stopOnError: true });
    };
  }

  private isStalePollFor(gen: number, harnessId: string): boolean {
    if (gen !== this.imagePullGeneration || !this.imagePulling) return true;
    if (!this.imagePullTrackedIds.has(harnessId)) return true;
    const st = this.imagePullStates.get(harnessId)?.status;
    return st === 'done' || st === 'exists' || st === 'error';
  }

  private async pollPullStatuses(opts: { stopOnError: boolean }): Promise<void> {
    if (!this.imagePulling || this.imagePullTrackedIds.size === 0) return;
    const gen = this.imagePullGeneration;
    if (this.imagePullPollPromise) {
      if (!opts.stopOnError) return;
      if (this.imagePullPollStopOnError) {
        return this.imagePullPollPromise;
      }
      await this.imagePullPollPromise;
      if (gen !== this.imagePullGeneration || !this.imagePulling) return;
      return this.pollPullStatuses(opts);
    }

    this.imagePullPollStopOnError = opts.stopOnError;
    const run = this.runPollPullStatuses(gen, opts);
    this.imagePullPollPromise = run;
    try {
      await run;
    } finally {
      if (this.imagePullPollPromise === run) {
        this.imagePullPollPromise = null;
        this.imagePullPollStopOnError = false;
      }
    }
  }

  private async runPollPullStatuses(gen: number, opts: { stopOnError: boolean }): Promise<void> {
    const pending = this.harnessConfigs.filter((hc) => !this.isStalePollFor(gen, hc.id));

    await Promise.all(
      pending.map(async (hc) => {
        try {
          const res = await apiFetch(`/api/v1/harness-configs/${hc.id}/check-image`, {
            method: 'POST',
          });
          if (this.isStalePollFor(gen, hc.id)) return;
          if (!res.ok) {
            if (opts.stopOnError) {
              this.markPullCheckError(hc.id, 'Failed to check image status.');
            }
            return;
          }
          const data = (await res.json()) as {
            image_status: string;
            source?: string;
            error?: string;
          };
          if (this.isStalePollFor(gen, hc.id)) return;

          const updatedCheck = new Map(this.imageCheckStatuses);
          updatedCheck.set(hc.id, {
            imageStatus: data.image_status,
            source: data.source,
            checking: false,
          });
          this.imageCheckStatuses = updatedCheck;

          if (data.image_status === 'valid' && data.source === 'local') {
            const nextPull = new Map(this.imagePullStates);
            nextPull.set(hc.id, { status: 'done' });
            this.imagePullStates = nextPull;
          } else if (
            data.image_status === 'error' ||
            data.image_status === 'invalid' ||
            data.image_status === 'missing'
          ) {
            const nextPull = new Map(this.imagePullStates);
            nextPull.set(hc.id, {
              status: 'error',
              error: data.error || 'Image pull failed or image not found.',
            });
            this.imagePullStates = nextPull;
          }
        } catch {
          if (this.isStalePollFor(gen, hc.id)) return;
          if (opts.stopOnError) {
            this.markPullCheckError(hc.id, 'Connection lost while checking image status.');
          }
        }
      })
    );

    if (
      gen === this.imagePullGeneration &&
      this.imagePulling &&
      this.checkIfTrackedPullsComplete()
    ) {
      this.finishPull();
    }
  }

  private markPullCheckError(harnessId: string, message: string): void {
    const updatedCheck = new Map(this.imageCheckStatuses);
    updatedCheck.set(harnessId, { imageStatus: 'error', checking: false });
    this.imageCheckStatuses = updatedCheck;

    const nextPull = new Map(this.imagePullStates);
    nextPull.set(harnessId, { status: 'error', error: message });
    this.imagePullStates = nextPull;
  }

  private async handlePullMaxDurationExceeded(): Promise<void> {
    const gen = this.imagePullGeneration;
    await this.pollPullStatuses({ stopOnError: true });
    if (gen !== this.imagePullGeneration || !this.imagePulling) return;
    this.error = 'Image pull timed out. Click Re-check to verify image status.';
    const nextPull = new Map(this.imagePullStates);
    for (const id of this.imagePullTrackedIds) {
      const st = nextPull.get(id)?.status;
      if (st === 'pulling' || st === 'queued') {
        nextPull.delete(id);
      }
    }
    this.imagePullStates = nextPull;
    this.finishPull();
  }

  private checkIfTrackedPullsComplete(): boolean {
    if (this.imagePullTrackedIds.size === 0) return true;
    for (const id of this.imagePullTrackedIds) {
      const st = this.imagePullStates.get(id)?.status;
      if (st !== 'done' && st !== 'exists' && st !== 'error') {
        return false;
      }
    }
    return true;
  }

  private detachImagePullWatch(): void {
    this.imagePullGeneration++;
    this.imagePulling = false;
    this.pullIndex = 0;
    this.pullTotal = 0;
    this.imagePullTrackedIds.clear();
    this.imagePullPollPromise = null;
    this.imagePullPollStopOnError = false;
    this.cleanupImageEvents();
  }

  private finishPull(): void {
    this.clearPersistedImagePull();
    this.detachImagePullWatch();
  }

  private resumePersistedImagePull(): void {
    if (this.imagePulling) return;
    const persisted = this.readPersistedImagePull();
    if (!persisted) return;

    if (Date.now() - persisted.startedAt >= IMAGE_PULL_MAX_DURATION_MS) {
      this.clearPersistedImagePull();
      return;
    }

    const targets = this.harnessConfigs.filter((hc) => persisted.harnessIds.includes(hc.id));
    if (targets.length === 0) {
      this.clearPersistedImagePull();
      return;
    }

    const nextSelected = new Set(this.selectedHarnesses);
    for (const hc of targets) {
      nextSelected.add(hc.slug);
    }
    this.selectedHarnesses = nextSelected;
    this.attachToImagePull(persisted.jobId ?? null, targets, persisted.startedAt);
  }

  private readPersistedImagePull(): PersistedImagePull | null {
    const raw = sessionStorage.getItem(ONBOARDING_IMAGE_PULL_KEY);
    if (!raw) return null;
    try {
      const parsed = JSON.parse(raw) as Partial<PersistedImagePull>;
      if (!Array.isArray(parsed.harnessIds) || typeof parsed.startedAt !== 'number') {
        return null;
      }
      return {
        ...(typeof parsed.jobId === 'string' && parsed.jobId ? { jobId: parsed.jobId } : {}),
        harnessIds: parsed.harnessIds.filter((id): id is string => typeof id === 'string'),
        startedAt: parsed.startedAt,
      };
    } catch {
      return null;
    }
  }

  private writePersistedImagePull(pull: PersistedImagePull): void {
    try {
      sessionStorage.setItem(ONBOARDING_IMAGE_PULL_KEY, JSON.stringify(pull));
    } catch {
      /* ignore storage errors */
    }
  }

  private clearPersistedImagePull(): void {
    sessionStorage.removeItem(ONBOARDING_IMAGE_PULL_KEY);
  }

  private async handleRecheckImages(): Promise<void> {
    this.imageRechecking = true;
    this.imagePullStates = new Map();
    try {
      await this.recheckAllImageStatuses();
    } finally {
      this.imageRechecking = false;
    }
  }

  private async recheckAllImageStatuses(): Promise<void> {
    const batchSize = 4;
    for (let i = 0; i < this.harnessConfigs.length; i += batchSize) {
      const batch = this.harnessConfigs.slice(i, i + batchSize);
      await Promise.all(batch.map((hc) => this.checkImageStatus(hc)));
    }
  }

  private cleanupImageEvents(): void {
    if (this.imagePullPollId != null) {
      window.clearInterval(this.imagePullPollId);
      this.imagePullPollId = null;
    }
    if (this.imageEventSource) {
      this.imageEventSource.close();
      this.imageEventSource = null;
    }
  }

  private async handleSaveRegistry(): Promise<void> {
    this.error = null;
    this.registrySaving = true;
    try {
      const res = await apiFetch('/api/v1/system/registry', {
        method: 'PUT',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ image_registry: this.registryInput.trim() }),
      });
      if (!res.ok) {
        this.error = await extractApiError(res, 'Failed to save registry');
        return;
      }
      this.imageRegistry = this.registryInput.trim();
      this.imageCheckStatuses = new Map();
      this.imagePullStates = new Map();
      this.finishPull();
      await this.checkBrokerAfterRegistrySave();
    } catch {
      this.error = 'Failed to connect to the server.';
    } finally {
      this.registrySaving = false;
    }
  }

  /**
   * After the registry is saved, ask the server whether its embedded broker is
   * running. A workstation server started without a registry has none, and
   * needs a restart to start it. A failed status read leaves the hint unset.
   */
  private async checkBrokerAfterRegistrySave(): Promise<void> {
    const brokerID = await this.fetchEmbeddedBrokerID();
    if (brokerID === null) return;
    if (brokerID) {
      this.wsEmbeddedBrokerID = brokerID;
      this.brokerRestartNeeded = false;
    } else {
      this.brokerRestartNeeded = true;
    }
  }

  /**
   * Reads the server's embedded broker ID from the system status: '' when the
   * server has no embedded broker, null when the status could not be read.
   */
  private async fetchEmbeddedBrokerID(): Promise<string | null> {
    try {
      const res = await apiFetch('/api/v1/system/status');
      if (!res.ok) return null;
      const data = (await res.json()) as OnboardingStatus;
      return data.embeddedBrokerID ?? '';
    } catch {
      return null;
    }
  }

  // ── Step 5: First Workspace ──

  private renderWorkspacePlaceholder() {
    if (this.workspaceMode === 'hub') return this.renderWsHub();
    if (this.workspaceMode === 'linked') return this.renderWsLinked();
    return this.renderWsChoose();
  }

  private renderWsChoose() {
    return html`
      <h2>First Workspace</h2>
      <p>Create your first project to get started.</p>

      <div class="ws-cards">
        <div
          class="ws-card"
          @click=${() => {
            this.workspaceMode = 'hub';
          }}
        >
          <sl-icon name="cloud"></sl-icon>
          <div class="ws-card-text">
            <div class="ws-card-title">Hub-managed project</div>
            <div class="ws-card-desc">
              A workspace managed by the Hub. No git repository required.
            </div>
          </div>
        </div>
        <div
          class="ws-card"
          @click=${() => {
            loadPage('/projects/new');
          }}
        >
          <sl-icon name="git"></sl-icon>
          <div class="ws-card-text">
            <div class="ws-card-title">Link a git repo</div>
            <div class="ws-card-desc">
              Connect to an existing git repository for source-controlled workspaces.
            </div>
          </div>
        </div>
        <div
          class="ws-card"
          @click=${() => {
            this.workspaceMode = 'linked';
            void this.loadWsBrokerID();
          }}
        >
          <sl-icon name="folder-symlink"></sl-icon>
          <div class="ws-card-text">
            <div class="ws-card-title">Add local directory</div>
            <div class="ws-card-desc">
              Link a local directory. It stays where it is and is operated on in place.
            </div>
          </div>
        </div>
      </div>

      <div class="footer">
        <sl-button
          variant="text"
          @click=${() => {
            void this.enterHarnessStep();
          }}
          >Back</sl-button
        >
        <div class="footer-right">
          <sl-button
            variant="default"
            @click=${() => {
              this.currentStep = 6;
            }}
            >Skip for now</sl-button
          >
        </div>
      </div>
    `;
  }

  private renderWsHub() {
    return html`
      <h2>Create Hub Workspace</h2>
      <p>Give your project a name.</p>

      <div class="form-group">
        <label>Project Name</label>
        <sl-input
          placeholder="my-project"
          .value=${this.wsProjectName}
          @sl-input=${(e: Event) => {
            this.wsProjectName = (e.target as HTMLInputElement).value;
          }}
        ></sl-input>
      </div>

      <div class="footer">
        <sl-button
          variant="text"
          @click=${() => {
            this.workspaceMode = 'choose';
          }}
          >Back</sl-button
        >
        <div class="footer-right">
          <sl-button
            variant="default"
            @click=${() => {
              this.currentStep = 6;
            }}
            >Skip for now</sl-button
          >
          <sl-button
            variant="primary"
            ?loading=${this.wsCreating}
            ?disabled=${!this.wsProjectName.trim()}
            @click=${this.handleWsHubCreate}
            >Create & Continue</sl-button
          >
        </div>
      </div>
    `;
  }

  private async handleWsHubCreate(): Promise<void> {
    this.error = null;
    this.wsCreating = true;
    try {
      const res = await apiFetch('/api/v1/projects', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ name: this.wsProjectName.trim() }),
      });
      if (!res.ok) {
        this.error = await extractApiError(res, 'Failed to create project');
        return;
      }
      const data = (await res.json().catch(() => null)) as {
        project?: { id: string };
        id?: string;
      } | null;
      const projectId = data?.project?.id || data?.id;
      // A 200 names a project that already existed; only a new one changes membership.
      if (projectId && res.status !== 200) {
        dispatchMembershipChanged({ kind: 'project', id: projectId });
      }
      this.currentStep = 6;
    } catch {
      this.error = 'Failed to connect to the server.';
    } finally {
      this.wsCreating = false;
    }
  }

  private renderWsLinked() {
    const pathOk =
      this.wsPathValidation &&
      !this.wsPathValidation.error &&
      this.wsPathValidation.exists &&
      this.wsPathValidation.isDir;

    return html`
      <h2>Add Local Directory</h2>
      <p>Browse to or enter the path of a local directory.</p>

      <div class="form-group">
        <label>Project Name</label>
        <sl-input
          placeholder="my-project"
          .value=${this.wsProjectName}
          @sl-input=${(e: Event) => {
            this.wsProjectName = (e.target as HTMLInputElement).value;
          }}
        ></sl-input>
      </div>

      <div class="form-group">
        <label>Directory</label>
        <scion-dir-browser
          @path-selected=${(e: CustomEvent<{ path: string }>) => {
            this.wsLocalPath = e.detail.path;
            if (!this.wsProjectName.trim()) {
              const segments = e.detail.path.replace(/\/+$/, '').split('/');
              const derived = segments[segments.length - 1] || '';
              if (derived && !/^[a-zA-Z]:$/.test(derived)) {
                this.wsProjectName = derived;
              }
            }
            void this.wsValidatePath(e.detail.path);
          }}
        ></scion-dir-browser>
      </div>

      ${this.wsLocalPath
        ? html`
            <div class="form-group">
              <label>Selected Path</label>
              <sl-input readonly .value=${this.wsLocalPath}></sl-input>
            </div>
          `
        : nothing}
      ${this.wsValidatingPath
        ? html`<div class="ws-validation valid" style="display:flex;align-items:center;gap:0.5rem;">
            <sl-spinner style="font-size:0.875rem;"></sl-spinner> Validating…
          </div>`
        : this.wsPathValidation
          ? html`
              ${this.wsPathValidation.error
                ? html`<div class="ws-validation error">${this.wsPathValidation.error}</div>`
                : !this.wsPathValidation.exists
                  ? html`<div class="ws-validation error">Path does not exist.</div>`
                  : !this.wsPathValidation.isDir
                    ? html`<div class="ws-validation error">Not a directory.</div>`
                    : html`<div class="ws-validation valid">
                          Path is valid: ${this.wsPathValidation.resolved}
                        </div>
                        ${this.wsPathValidation.isGit
                          ? html`<div class="ws-validation warning" style="margin-top:0.25rem;">
                              This is a git repository.
                            </div>`
                          : nothing}
                        ${this.wsPathValidation.alreadyLinked
                          ? html`<div class="ws-validation warning" style="margin-top:0.25rem;">
                              Already linked to another project.
                            </div>`
                          : nothing} `}
            `
          : nothing}

      <div class="footer">
        <sl-button
          variant="text"
          @click=${() => {
            this.workspaceMode = 'choose';
          }}
          >Back</sl-button
        >
        <div class="footer-right">
          <sl-button
            variant="default"
            @click=${() => {
              this.currentStep = 6;
            }}
            >Skip for now</sl-button
          >
          <sl-button
            variant="primary"
            ?loading=${this.wsCreating}
            ?disabled=${!pathOk || !this.wsProjectName.trim()}
            @click=${this.handleWsLinkedCreate}
            >Create & Continue</sl-button
          >
        </div>
      </div>
    `;
  }

  private async loadWsBrokerID(): Promise<void> {
    if (this.wsEmbeddedBrokerID) return;
    const brokerID = await this.fetchEmbeddedBrokerID();
    if (brokerID) this.wsEmbeddedBrokerID = brokerID;
  }

  private async wsValidatePath(path: string): Promise<void> {
    this.wsValidatingPath = true;
    this.wsPathValidation = null;
    try {
      const res = await apiFetch('/api/v1/system/fs/validate-path', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ path }),
      });
      if (!res.ok) return;
      this.wsPathValidation = (await res.json()) as typeof this.wsPathValidation;
    } catch {
      /* ignore */
    } finally {
      this.wsValidatingPath = false;
    }
  }

  private async handleWsLinkedCreate(): Promise<void> {
    if (!this.wsEmbeddedBrokerID) {
      this.error = `No embedded broker available. ${BROKER_RESTART_HINT}`;
      return;
    }
    this.error = null;
    this.wsCreating = true;
    try {
      const projRes = await apiFetch('/api/v1/projects', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ name: this.wsProjectName.trim() }),
      });
      if (!projRes.ok) {
        this.error = await extractApiError(projRes, 'Failed to create project');
        return;
      }
      const projData = (await projRes.json()) as { project?: { id: string }; id?: string };
      const projectId = projData.project?.id || projData.id;
      if (!projectId) {
        this.error = 'No project ID in response';
        return;
      }
      // A new project exists from here, even if linking the directory fails.
      // A 200 names a project that already existed.
      if (projRes.status !== 200) dispatchMembershipChanged({ kind: 'project', id: projectId });

      const provRes = await apiFetch(`/api/v1/projects/${projectId}/providers`, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({
          brokerId: this.wsEmbeddedBrokerID,
          localPath: this.wsPathValidation!.resolved,
        }),
      });
      if (!provRes.ok) {
        this.error = await extractApiError(
          provRes,
          'Project created but failed to link directory. You can retry.'
        );
        return;
      }
      this.currentStep = 6;
    } catch {
      this.error = 'Failed to connect to the server.';
    } finally {
      this.wsCreating = false;
    }
  }

  // ── Step 7: Done ──

  private renderDone() {
    sessionStorage.setItem('onboardingComplete', 'true');
    sessionStorage.removeItem(ONBOARDING_STATUS_KEY);
    sessionStorage.removeItem('onboardingStarted');

    return html`
      <div class="done-content">
        <sl-icon name="check-circle"></sl-icon>
        <h1>You're All Set</h1>
        <p>Your workstation is configured and ready to use.</p>
        ${this.welcomeResult?.project_id
          ? html`
              ${welcomeResultNote(this.welcomeResult)
                ? html`<p>${welcomeResultNote(this.welcomeResult)}</p>`
                : html`<p>
                    The coordinator's greeting is waiting in the chat of project
                    "${welcomeProjectLabel(this.welcomeResult)}".
                  </p>`}
              <sl-button
                variant="default"
                @click=${(): void => {
                  loadPage(`/projects/${this.welcomeResult?.project_id ?? ''}`);
                }}
              >
                Open project "${welcomeProjectLabel(this.welcomeResult)}"
              </sl-button>
            `
          : nothing}
        <sl-button
          variant="primary"
          size="large"
          @click=${() => {
            loadPage('/');
          }}
        >
          Go to Dashboard
        </sl-button>
      </div>
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-page-onboarding': ScionPageOnboarding;
  }
}
