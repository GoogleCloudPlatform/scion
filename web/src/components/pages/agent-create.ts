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
 * Unified agent creation page component
 *
 * Single-surface form for creating and starting a new agent: an identity
 * section (name, project, template, harness config, broker, task,
 * notify) and an "Additional Options" disclosure that embeds the shared
 * <scion-agent-config-form> (ptone/scion#3974). The form sends only the
 * fields the user set; everything else is resolved by the hub, and the
 * inherited values the page can read are shown as source-labelled
 * placeholders (resolveInheritedPlaceholders).
 */

import { LitElement, html, css, nothing } from 'lit';
import { customElement, state } from 'lit/decorators.js';
import { autoResizeTextareaStyles } from '../shared/styles.js';

import type {
  AgentLaunch,
  AgentPhase,
  Project,
  RuntimeBroker,
  Template,
} from '../../shared/types.js';

interface HarnessConfigEntry {
  id: string;
  name: string;
  slug: string;
  displayName?: string;
  harness: string;
  scope: string;
}

import { isAgentLaunching, isIncompleteCreate, isSharedWorkspace } from '../../shared/types.js';
import { agentParentTrail, current, type Named } from '../../client/crumbs.js';
import { projectDisplayName, projectLabelNow } from '../../client/project-label.js';
import '../shared/breadcrumb.js';
import { isTargetKubernetesOnly } from '../../shared/runtime-kind.js';
import { runtimeTargetLabel } from '../../shared/runtime-target.js';
import { KNOWN_HARNESS_NAMES, harnessDisplayName } from '../../shared/harness-utils.js';
import { AGENT_CREATE_TRIGGERS, defaultTriggersHint } from '../../shared/notification-triggers.js';
import {
  resolveInheritedPlaceholders,
  type AgentConfigPlaceholder,
  type HubPublicDefaults,
  type ProjectCreateDefaults,
} from '../../shared/agent-config-inherited.js';
import { GcpIdentityState } from '../../shared/gcp-identity-state.js';
import { assignStatusTarget } from '../../shared/gcp-sa-assign-status.js';
import { GCPServiceAccountsLoader } from '../../client/gcp-sa-accounts-loader.js';
import { apiFetch, apiFetchAllPages, parseApiError } from '../../client/api.js';
import { formatBudgetRefusalMessage } from '../../shared/agent-launch-labels.js';
import { showPendingSecretsStartHint } from '../../client/pending-secrets.js';
import { getPublicSettings } from '../../client/server-feature-flags.js';
import {
  execContainersEnabled,
  FEATURE_FLAGS_CHANGED_EVENT,
  neverSuspendEnabled,
  projectTemplateOverridesEnabled,
} from '../../utils/feature-flags.js';
import { navigateTo } from '../../client/navigation.js';
import { showToast } from '../../utils/toast.js';
import { showResponseWarnings, showResponseBodyWarnings } from '../../client/response-warnings.js';
import type { AgentLimitCeilings, ScionAgentConfigForm } from '../shared/agent-config-form.js';
import '../shared/agent-config-form.js';
import '../shared/status-badge.js';

@customElement('scion-page-agent-create')
export class ScionPageAgentCreate extends LitElement {
  // ── Data from API ───────────────────────────────────────────────────
  @state() private projects: Project[] = [];
  @state() private brokers: RuntimeBroker[] = [];
  @state() private templates: Template[] = [];
  /** The template list failed to load; the rest of the form still loads. */
  @state() private templatesLoadFailed = false;
  @state() private harnessConfigs: HarnessConfigEntry[] = [];

  // ── UI State ────────────────────────────────────────────────────────
  @state() private loading = true;
  @state() private submitting = false;
  @state() private error: string | null = null;
  @state() private errorLinks: Array<{ label: string; href: string }> = [];
  @state() private advancedOpen = false;

  // ── Default Section Fields ──────────────────────────────────────────
  @state() private name = '';
  @state() private projectId = '';
  @state() private templateId = '';
  /**
   * The harness config the user picked; '' leaves it to the hub's order
   * (project, then template default_harness_config, then hub), shown as
   * the picker's placeholder. Only a pick is sent (ptone/scion#3914).
   */
  @state() private harness = '';
  @state() private customHarness = '';
  @state() private brokerId = '';
  /** Whether the user explicitly chose a broker in the dropdown. */
  private brokerUserSelected = false;
  @state() private task = '';
  @state() private notify = true;
  @state() private neverSuspend = false;

  // ── Additional Options ──────────────────────────────────────────
  /** The hub's public settings, for the hub-tier placeholders. */
  @state() private hubSettings: HubPublicDefaults = {};
  /** The selected project's settings, for the project-tier placeholders. */
  @state() private projectSettings: ProjectCreateDefaults | null = null;
  /** Active Hub run-limit ceilings from resolved project settings, if any. */
  @state() private limitCeilings: AgentLimitCeilings | null = null;
  @state() private telemetryLockedByHub = false;

  /**
   * The GCP identity picker's state. Owned here, so submit can validate and
   * build gcp_identity from it, and rendered by the shared form.
   */
  readonly gcp = new GcpIdentityState();

  // ── Internal ────────────────────────────────────────────────────────

  /** The form data has loaded at least once. */
  private loadedOnce = false;

  /** Whether the projectId was explicitly passed via URL query param */
  private projectFromUrl = false;

  /** Harness prefill requested via URL query param (applied once feature flags allow). */
  private pendingUrlHarness = '';

  /** Cached resolved project settings (defaults, ceilings, telemetry lock) keyed by projectId */
  private projectResolvedCache: Map<
    string,
    {
      project: ProjectCreateDefaults;
      ceilings: AgentLimitCeilings | null;
      telemetryLockedByHub: boolean;
    }
  > = new Map();

  /** The effective Runtime Broker: explicitly chosen, or the previewed Automatic target. */
  private get selectedBroker(): RuntimeBroker | undefined {
    if (this.brokerId) {
      return this.brokers.find((b) => b.id === this.brokerId);
    }
    return this.automaticBrokerPreview.broker;
  }

  /**
   * Previews which broker the Hub will select when the dropdown is left on
   * "Automatic" (no explicit runtimeBrokerId sent in the create request).
   */
  private get automaticBrokerPreview(): { broker: RuntimeBroker | undefined; label: string } {
    const project = this.selectedProject;
    if (project?.defaultRuntimeBrokerId) {
      const projectDefault = this.brokers.find((b) => b.id === project.defaultRuntimeBrokerId);
      if (projectDefault) {
        return {
          broker: projectDefault,
          label: `Automatic — ${projectDefault.name} (project default)`,
        };
      }
    }

    const hubDefaultRef = (this.hubSettings.defaultRuntimeBroker ?? '').trim();
    if (hubDefaultRef) {
      const lower = hubDefaultRef.toLowerCase();
      const hubBroker = this.brokers.find(
        (b) =>
          b.status === 'online' &&
          (b.id === hubDefaultRef ||
            (b.name && b.name.toLowerCase() === lower) ||
            (b.slug && b.slug.toLowerCase() === lower))
      );
      if (hubBroker) {
        return {
          broker: hubBroker,
          label: `Automatic — ${hubBroker.name} (hub default)`,
        };
      }
    }

    const onlineBrokers = this.brokers.filter((b) => b.status === 'online');
    if (onlineBrokers.length === 1) {
      return {
        broker: onlineBrokers[0],
        label: `Automatic — ${onlineBrokers[0].name} (only online broker)`,
      };
    }

    return {
      broker: undefined,
      label: 'Automatic (select a broker if multiple are online)',
    };
  }

  /**
   * Whether the currently selected Runtime Broker is reliably known to resolve
   * to a Kubernetes runtime. The GCP identity hint then says what Block means
   * there, and the service accounts' mapping state is asked for that target.
   */
  private get targetRuntimeIsKubernetesOnly(): boolean {
    return isTargetKubernetesOnly(this.selectedBroker);
  }

  /** The currently selected project */
  private get selectedProject(): Project | undefined {
    return this.projects.find((p) => p.id === this.projectId);
  }

  /** The project matching the URL-provided projectId, used for back-navigation */
  private get sourceProject(): Project | undefined {
    if (!this.projectFromUrl) return undefined;
    return this.projects.find((p) => p.id === this.projectId);
  }

  /** The selected template, if any. */
  private get selectedTemplate(): Template | undefined {
    return this.templates.find((t) => t.id === this.templateId);
  }

  /** Hint text displayed below the Template field when templates loaded cleanly. */
  private get templateHint(): string {
    const description = this.selectedTemplate?.description?.trim();
    return description || 'Agent configuration template.';
  }

  /** Inherited values for the form's unset fields, from what this page fetched. */
  private get placeholders(): Record<string, AgentConfigPlaceholder> {
    const broker = this.selectedBroker;
    const effectiveTemplateSlug =
      this.selectedTemplate?.slug ||
      this.selectedTemplate?.name ||
      this.projectSettings?.defaultTemplate ||
      this.hubSettings?.defaultTemplate;
    return resolveInheritedPlaceholders({
      template: this.selectedTemplate,
      templateSlug: effectiveTemplateSlug,
      templateOverridesEnabled: projectTemplateOverridesEnabled(),
      projectSettings: this.projectSettings,
      hubSettings: this.hubSettings,
      broker: broker ? { id: broker.id, name: broker.name || broker.id } : null,
      gcpServiceAccounts: this.gcp.gcpServiceAccounts,
    });
  }

  private unsubscribeGcp: (() => void) | null = null;

  private readonly boundOnFeatureFlagsChanged = (): void => {
    if (this.pendingUrlHarness === 'shell' && execContainersEnabled() && !this.harness) {
      this.harness = 'shell';
      this.pendingUrlHarness = '';
    }
    this.syncGcpTarget();
    this.requestUpdate();
  };

  private syncGcpTarget(): void {
    const broker = this.selectedBroker;
    this.gcp.setTarget(
      this.targetRuntimeIsKubernetesOnly,
      broker
        ? {
            brokerId: broker.id,
            brokerLabel: broker.name || broker.id,
          }
        : null
    );
  }

  private get form(): ScionAgentConfigForm | null {
    return this.shadowRoot?.querySelector('scion-agent-config-form') ?? null;
  }

  // ═══════════════════════════════════════════════════════════════════
  // Styles
  // ═══════════════════════════════════════════════════════════════════

  static override styles = [
    autoResizeTextareaStyles,
    css`
      :host {
        display: block;
      }

      .page-header {
        margin-bottom: 1.5rem;
      }

      .page-header h1 {
        font-size: 1.5rem;
        font-weight: 700;
        color: var(--scion-text, #1e293b);
        margin: 0 0 0.25rem 0;
        display: flex;
        align-items: center;
        gap: 0.75rem;
      }

      .page-header h1 sl-icon {
        color: var(--scion-primary, #3b82f6);
        font-size: 1.5rem;
      }

      .page-header p {
        color: var(--scion-text-muted, #64748b);
        margin: 0;
        font-size: 0.875rem;
      }

      .page-header .project-subtitle {
        color: var(--scion-text-secondary, #475569);
        margin: 0.25rem 0 0 0;
        font-size: 0.875rem;
        font-weight: 500;
      }

      .form-card {
        background: var(--scion-surface, #ffffff);
        border: 1px solid var(--scion-border, #e2e8f0);
        border-radius: var(--scion-radius-lg, 0.75rem);
        padding: 1.5rem;
        max-width: 960px;
      }

      .form-field {
        margin-bottom: 1.25rem;
      }

      .form-field label {
        display: block;
        font-size: 0.875rem;
        font-weight: 600;
        color: var(--scion-text, #1e293b);
        margin-bottom: 0.375rem;
      }

      .form-field .hint {
        font-size: 0.75rem;
        color: var(--scion-text-muted, #64748b);
        margin-top: 0.25rem;
      }

      .form-field sl-input,
      .form-field sl-select,
      .form-field sl-textarea {
        width: 100%;
      }

      .form-field sl-select::part(combobox) {
        cursor: pointer;
      }

      .form-field sl-select::part(expand-icon) {
        font-size: 1.25rem;
        color: var(--scion-text-secondary, #475569);
        border-left: 1px solid var(--scion-border, #e2e8f0);
        padding: 0 0.625rem;
        margin-left: 0.5rem;
        background: var(--scion-bg-subtle, #f1f5f9);
        border-radius: 0 var(--scion-radius, 0.5rem) var(--scion-radius, 0.5rem) 0;
      }

      .notify-field {
        display: flex;
        align-items: center;
        gap: 0.5rem;
        margin-bottom: 1.25rem;
      }

      .notify-field .source-label {
        font-size: 0.75rem;
        color: var(--scion-text-muted, #64748b);
      }

      .notify-field sl-checkbox::part(label) {
        font-size: 0.875rem;
        color: var(--scion-text, #1e293b);
      }

      .help-badge {
        display: inline-flex;
        align-items: center;
        justify-content: center;
        width: 18px;
        height: 18px;
        border-radius: 50%;
        background: var(--scion-text-muted, #64748b);
        color: var(--scion-surface, #ffffff);
        font-size: 0.6875rem;
        font-weight: 700;
        cursor: help;
        flex-shrink: 0;
      }

      .form-actions {
        display: flex;
        gap: 0.75rem;
        margin-top: 1.5rem;
        padding-top: 1.5rem;
        border-top: 1px solid var(--scion-border, #e2e8f0);
      }

      .error-banner {
        background: var(--sl-color-danger-50, #fef2f2);
        border: 1px solid var(--sl-color-danger-200, #fecaca);
        border-radius: var(--scion-radius, 0.5rem);
        padding: 0.75rem 1rem;
        margin-bottom: 1.25rem;
        display: flex;
        align-items: flex-start;
        gap: 0.5rem;
        color: var(--sl-color-danger-700, #b91c1c);
        font-size: 0.875rem;
      }

      .error-banner sl-icon {
        flex-shrink: 0;
        margin-top: 0.125rem;
      }

      .error-links a {
        color: inherit;
        font-weight: 600;
      }

      .loading-state {
        display: flex;
        flex-direction: column;
        align-items: center;
        justify-content: center;
        padding: 4rem 2rem;
        color: var(--scion-text-muted, #64748b);
      }

      .loading-state sl-spinner {
        font-size: 2rem;
        margin-bottom: 1rem;
      }

      /* ── Additional Options Disclosure ───────────────────────────── */

      sl-details::part(base) {
        border: 1px solid var(--scion-border, #e2e8f0);
        border-radius: var(--scion-radius, 0.5rem);
      }

      sl-details::part(header) {
        font-size: 0.9375rem;
        font-weight: 600;
        color: var(--scion-text, #1e293b);
        padding: 0.875rem 1rem;
      }

      sl-details::part(content) {
        padding: 0 1rem 1rem 1rem;
      }
    `,
  ];

  // ═══════════════════════════════════════════════════════════════════
  // Lifecycle
  // ═══════════════════════════════════════════════════════════════════

  override connectedCallback(): void {
    super.connectedCallback();

    this.unsubscribeGcp = this.gcp.subscribe(() => this.requestUpdate());

    if (typeof window !== 'undefined') {
      window.addEventListener(FEATURE_FLAGS_CHANGED_EVENT, this.boundOnFeatureFlagsChanged);
      const params = new URLSearchParams(window.location.search);

      const projectParam = params.get('projectId');
      if (projectParam) {
        this.projectId = projectParam;
        this.projectFromUrl = true;
      }

      if (params.get('advanced') === '1') {
        this.advancedOpen = true;
      }

      const harnessParam = params.get('harness');
      if (harnessParam === 'shell') {
        if (execContainersEnabled()) {
          this.harness = 'shell';
        } else {
          this.pendingUrlHarness = 'shell';
        }
      }
    }

    void this.loadFormData();
  }

  override disconnectedCallback(): void {
    super.disconnectedCallback();
    this.form?.clearSecrets();
    this.unsubscribeGcp?.();
    this.unsubscribeGcp = null;
    if (typeof window !== 'undefined') {
      window.removeEventListener(FEATURE_FLAGS_CHANGED_EVENT, this.boundOnFeatureFlagsChanged);
    }
  }

  override willUpdate(changedProperties: Map<string, unknown>): void {
    super.willUpdate(changedProperties);
    // Hand the GCP identity state the current target whenever the broker
    // selection or the broker list changes: its hint describes Block on a
    // Kubernetes target and per-broker defaults on Runtime Brokers. Whether an
    // explicit identity is sent is gated separately by gcpIdentityUserSet.
    if (
      changedProperties.has('brokerId') ||
      changedProperties.has('brokers') ||
      changedProperties.has('projectId') ||
      changedProperties.has('hubSettings')
    ) {
      this.syncGcpTarget();
      // The accounts' mapping state is for one target: ask again when it
      // changes (ptone/scion#4391). Not before the first load has started.
      void this.gcpAccounts.targetChanged();
    }
  }

  override updated(changedProperties: Map<string, unknown>): void {
    super.updated(changedProperties);
    if (changedProperties.has('error') && this.error) {
      this.scrollIntoView({ behavior: 'smooth', block: 'start' });
    }
  }

  /** Completes once this page and the embedded form have rendered. */
  protected override async getUpdateComplete(): Promise<boolean> {
    const done = await super.getUpdateComplete();
    await this.form?.updateComplete;
    return done;
  }

  // ═══════════════════════════════════════════════════════════════════
  // Data Loading
  // ═══════════════════════════════════════════════════════════════════

  private async loadFormData(): Promise<void> {
    this.loading = true;
    this.error = null;

    try {
      // Build the templates URL — add scope filtering when a project is known
      // (e.g. from a URL query param) to reduce the result set.
      const tmplParams = new URLSearchParams({ status: 'active', limit: '100' });
      if (this.projectId) {
        tmplParams.set('projectId', this.projectId);
      }
      const tmplUrl = `/api/v1/templates?${tmplParams.toString()}`;

      const initialProjectId = this.projectId;
      const [projectsRes, brokersRes, templates, publicSettings, harnessConfigsRes] =
        await Promise.all([
          // Not `mine=true`: on the server that resolves to projects where the
          // caller holds the project-owner role specifically, but creating an
          // agent does not require ownership — project-member carries
          // agent.create, and POST /api/v1/agents authorizes against the target
          // project, not against ownership. Asking for owned projects hid every
          // project a member belongs to from this picker, so members could not
          // create an agent anywhere even though the API would have allowed it.
          // The unfiltered list is already scoped to what the caller may read.
          apiFetch('/api/v1/projects?limit=100'),
          initialProjectId
            ? apiFetch(
                `/api/v1/runtime-brokers?projectId=${encodeURIComponent(initialProjectId)}`,
                { authErrors: 'caller' }
              )
            : Promise.resolve(null),
          // Caught on its own: a failed template page leaves the template
          // list empty with an inline error instead of failing the form.
          apiFetchAllPages<Template>(tmplUrl, 'templates').then(
            (list) => {
              this.templatesLoadFailed = false;
              return list;
            },
            (err: unknown) => {
              console.error('Failed to load templates:', err);
              this.templatesLoadFailed = true;
              return [] as Template[];
            }
          ),
          getPublicSettings(),
          apiFetch('/api/v1/harness-configs?status=active&limit=100'),
        ]);

      if (projectsRes.ok) {
        const data = (await projectsRes.json()) as { projects?: Project[] } | Project[];
        const projects = Array.isArray(data) ? data : data.projects || [];
        this.projects = projects.sort((a, b) => (a.name || '').localeCompare(b.name || ''));
      }

      if (brokersRes && brokersRes.ok) {
        const data = (await brokersRes.json()) as { brokers?: RuntimeBroker[] } | RuntimeBroker[];
        this.brokers = Array.isArray(data) ? data : data.brokers || [];
      }

      this.templates = templates;

      if (publicSettings) {
        this.hubSettings = publicSettings;
      }

      if (harnessConfigsRes.ok) {
        const data = (await harnessConfigsRes.json()) as {
          harnessConfigs?: HarnessConfigEntry[];
        };
        this.harnessConfigs = (data.harnessConfigs || []).sort((a, b) =>
          (a.displayName || a.name).localeCompare(b.displayName || b.name)
        );
      }

      // Auto-select first project if none selected
      if (!this.projectId && this.projects.length > 0) {
        this.projectId = this.projects[0].id;
      }

      // Load project-scoped brokers when projectId was not known upfront;
      // otherwise reset selection to Automatic without overwriting loaded brokers.
      if (!initialProjectId && this.projectId) {
        await this.loadBrokersForProject();
      } else {
        this.brokerId = '';
        this.brokerUserSelected = false;
      }

      // Auto-select template based on project settings, then fallback
      if (!this.templateId) {
        await this.selectDefaultTemplate();
      }

      // Load GCP service accounts for selected project
      if (this.projectId) {
        await this.loadGCPServiceAccounts();
      }

      // Project settings, for the inherited placeholders
      if (this.projectId) {
        await this.loadProjectSettings();
      }

      // Reload harness configs scoped to the selected project
      if (this.projectId) {
        await this.loadHarnessConfigs();
      }
    } catch (err) {
      console.error('Failed to load form data:', err);
      this.error = 'Failed to load form data. Please try again.';
    } finally {
      this.loading = false;
      this.loadedOnce = true;
    }
  }

  /**
   * Loads the selected project's settings, shown as inherited placeholders.
   * The hub applies them itself when a field is left unset, so the form
   * never copies them into a field's value.
   */
  private async loadProjectSettings(): Promise<void> {
    const isStale = this.projectLoadGuard();
    this.projectSettings = null;
    this.limitCeilings = null;
    this.telemetryLockedByHub = false;
    const resolved = await this.fetchProjectResolved(this.projectId);
    if (isStale()) return;
    this.projectSettings = resolved?.project ?? null;
    this.limitCeilings = resolved?.ceilings ?? null;
    this.telemetryLockedByHub = resolved?.telemetryLockedByHub ?? false;
  }

  /**
   * Loads the runtime brokers linked to the currently selected project and
   * resets broker selection to Automatic.
   */
  private async loadBrokersForProject(): Promise<void> {
    const isStale = this.projectLoadGuard();
    this.brokerId = '';
    this.brokerUserSelected = false;
    if (!this.projectId) {
      this.brokers = [];
      return;
    }
    try {
      const res = await apiFetch(
        `/api/v1/runtime-brokers?projectId=${encodeURIComponent(this.projectId)}`,
        { authErrors: 'caller' }
      );
      if (isStale()) return;
      if (res.ok) {
        const data = (await res.json()) as { brokers?: RuntimeBroker[] } | RuntimeBroker[];
        this.brokers = Array.isArray(data) ? data : data.brokers || [];
      } else {
        this.brokers = [];
      }
    } catch {
      if (!isStale()) {
        this.brokers = [];
      }
    }
  }

  /**
   * Returns templates visible to the selected project: project-scoped templates
   * for the current project plus global templates.
   */
  private get filteredTemplates(): Template[] {
    const visible = this.projectId
      ? this.templates.filter(
          (t) =>
            t.scope === 'global' ||
            t.scope === 'user' ||
            (t.scope === 'project' && t.scopeId === this.projectId)
        )
      : this.templates;

    const byName = (a: Template, b: Template) =>
      (a.displayName || a.name).localeCompare(b.displayName || b.name);

    const user = visible.filter((t) => t.scope === 'user').sort(byName);
    const project = visible.filter((t) => t.scope === 'project').sort(byName);
    const global = visible.filter((t) => t.scope === 'global').sort(byName);
    const rest = visible
      .filter((t) => t.scope !== 'user' && t.scope !== 'project' && t.scope !== 'global')
      .sort(byName);
    return [...user, ...project, ...global, ...rest];
  }

  /**
   * Select the default template for the current project. The harness config
   * is not pre-filled: the hub resolves it when the user leaves it unset,
   * and the picker shows that inherited value as its placeholder.
   */
  private async selectDefaultTemplate(): Promise<void> {
    const isStale = this.projectLoadGuard();
    const visible = this.filteredTemplates;

    const settings = this.projectId ? await this.fetchProjectSettings(this.projectId) : null;
    if (isStale()) return;

    const byRef = (ref: string) => visible.find((t) => t.name === ref || t.slug === ref);
    const match =
      (settings?.defaultTemplate ? byRef(settings.defaultTemplate) : undefined) ??
      // Hub-level default template fallback: try before the generic 'default' slug.
      (this.hubSettings.defaultTemplate ? byRef(this.hubSettings.defaultTemplate) : undefined) ??
      visible.find((t) => t.slug === 'default' || t.name === 'default') ??
      visible[0];
    this.templateId = match?.id ?? '';
  }

  /**
   * Incremented on every project switch. Project-scoped loaders capture it
   * (with the project id) through projectLoadGuard and drop their results
   * when a switch happened while they were waiting, so a slow response for
   * the previous project cannot overwrite the current project's template,
   * limits or harness configs.
   */
  private projectLoadSeq = 0;

  /** Returns a check that is true once the project changed since the call. */
  private projectLoadGuard(): () => boolean {
    const seq = this.projectLoadSeq;
    const projectId = this.projectId;
    return () => seq !== this.projectLoadSeq || this.projectId !== projectId;
  }

  private async loadHarnessConfigs(): Promise<void> {
    const isStale = this.projectLoadGuard();
    try {
      const url = this.projectId
        ? `/api/v1/harness-configs?status=active&projectId=${encodeURIComponent(this.projectId)}&limit=100`
        : '/api/v1/harness-configs?status=active&limit=100';
      const res = await apiFetch(url);
      if (res.ok) {
        const data = (await res.json()) as { harnessConfigs?: HarnessConfigEntry[] };
        if (isStale()) return;
        this.harnessConfigs = (data.harnessConfigs || []).sort((a, b) =>
          (a.displayName || a.name).localeCompare(b.displayName || b.name)
        );
        this.dropUnavailableHarnessPick();
      }
    } catch (err) {
      console.error('Failed to load harness configs:', err);
    }
  }

  /**
   * Clears a picked harness config the reloaded list no longer offers (for
   * example a project-scoped config of the previous project). Kept, it would
   * be sent while the picker shows the inherited placeholder. A custom
   * ("Other...") name is the user's own and is kept.
   */
  private dropUnavailableHarnessPick(): void {
    if (!this.harness || this.harness === '__other__') return;
    if (this.harness === 'shell' && execContainersEnabled()) return;
    const names: readonly string[] =
      this.harnessConfigs.length > 0
        ? this.harnessConfigs.map((hc) => hc.name)
        : KNOWN_HARNESS_NAMES;
    if (!names.includes(this.harness)) this.harness = '';
  }

  /**
   * Loads the project's accounts with their mapping state on the chosen
   * Kubernetes target, and asks again when the target changes. Its guard
   * also drops a slow load for a previous project (ptone/scion#2548): project
   * switches fire the load unawaited.
   */
  private readonly gcpAccounts = new GCPServiceAccountsLoader({
    projectId: () => this.projectId,
    target: () =>
      assignStatusTarget(this.targetRuntimeIsKubernetesOnly, this.selectedBroker?.id ?? '', ''),
    accounts: () => this.gcp.gcpServiceAccounts,
    setAccounts: (accounts) => this.gcp.setAccounts(accounts),
  });

  private async loadGCPServiceAccounts(): Promise<void> {
    // Recomputing defaults from scratch (initial load, or a project change).
    // This runs synchronously, before any await, so it is always performed
    // by the newest load.
    this.gcp.reset();

    const isStale = await this.gcpAccounts.load();
    if (!isStale) return;

    // The project's default identity: applied to the displayed value only
    // when the user has not already picked while the fetches were in flight.
    const settings = await this.fetchProjectSettings(this.projectId);
    if (isStale()) return;
    this.gcp.applyProjectDefaults(settings);
  }

  private async fetchProjectSettings(projectId: string): Promise<ProjectCreateDefaults | null> {
    const resolved = await this.fetchProjectResolved(projectId);
    return resolved?.project ?? null;
  }

  /**
   * Fetches `/api/v1/projects/{id}/settings/resolved` once per project (falling
   * back to `/settings` on older hubs where `/settings/resolved` is unavailable)
   * and returns project defaults, active run-limit ceilings, and whether
   * telemetry is locked by the hub operator.
   */
  private async fetchProjectResolved(projectId: string): Promise<{
    project: ProjectCreateDefaults;
    ceilings: AgentLimitCeilings | null;
    telemetryLockedByHub: boolean;
  } | null> {
    if (!projectId) return null;

    const cached = this.projectResolvedCache.get(projectId);
    if (cached !== undefined) return cached;

    try {
      const resolvedRes = await apiFetch(`/api/v1/projects/${projectId}/settings/resolved`);
      if (resolvedRes.ok) {
        const resolved = (await resolvedRes.json()) as {
          project?: ProjectCreateDefaults;
          settings?: Record<string, { lockedBy?: string | null; ceiling?: number | string | null }>;
        } | null;
        const s = resolved?.settings ?? {};
        const ceilings: AgentLimitCeilings = {};
        const turns = s['scion.io/default-max-turns']?.ceiling;
        if (typeof turns === 'number' && turns > 0) ceilings.max_turns = turns;
        const calls = s['scion.io/default-max-model-calls']?.ceiling;
        if (typeof calls === 'number' && calls > 0) ceilings.max_model_calls = calls;
        const dur = s['scion.io/default-max-duration']?.ceiling;
        if (typeof dur === 'string' && dur.trim() !== '') ceilings.max_duration = dur.trim();
        const entry = {
          project: resolved?.project ?? {},
          ceilings:
            ceilings.max_turns || ceilings.max_model_calls || ceilings.max_duration
              ? ceilings
              : null,
          telemetryLockedByHub: s['scion.io/telemetry-enabled']?.lockedBy === 'hub',
        };
        this.projectResolvedCache.set(projectId, entry);
        return entry;
      }
      const res = await apiFetch(`/api/v1/projects/${projectId}/settings`);
      if (res.ok) {
        const data = (await res.json()) as ProjectCreateDefaults;
        const entry = { project: data, ceilings: null, telemetryLockedByHub: false };
        this.projectResolvedCache.set(projectId, entry);
        return entry;
      }
    } catch {
      // Non-critical
    }
    return null;
  }

  // ═══════════════════════════════════════════════════════════════════
  // Form Helpers
  // ═══════════════════════════════════════════════════════════════════

  private slugify(text: string): string {
    return text
      .toLowerCase()
      .trim()
      .replace(/[^a-z0-9]+/g, '-')
      .replace(/^-+|-+$/g, '');
  }

  private onTemplateChange(e: Event): void {
    const select = e.target as HTMLElement & { value: string };
    this.templateId = select.value;
  }

  /** Resolved harness config name for submission */
  private get resolvedHarness(): string {
    return this.harness === '__other__' ? this.customHarness.trim() : this.harness;
  }

  /** Whether the selected harness config is the built-in shell execution container. */
  private get isShellHarness(): boolean {
    return this.resolvedHarness === 'shell';
  }

  /** Placeholder for the harness picker: the inherited harness config, when known. */
  private get harnessPlaceholder(): string {
    const p = this.placeholders.harnessConfig;
    return p?.value ? `${p.value} (${p.source})` : 'Inherited';
  }

  /** Hint text when a picked harness matches or differs from the template's default */
  private get templateHarnessHint(): string {
    if (!this.resolvedHarness) return '';
    const configName = this.selectedTemplate?.defaultHarnessConfig;
    if (!configName) return '';

    if (configName === this.resolvedHarness) {
      return 'Matches selected template.';
    }
    return `Template suggests: ${configName}`;
  }

  // ═══════════════════════════════════════════════════════════════════
  // Submit
  // ═══════════════════════════════════════════════════════════════════

  /**
   * Create the agent and start it, then navigate to the agent detail page.
   */
  private async handleSubmit(_e: Event): Promise<void> {
    if (!this.name.trim()) {
      this.error = 'Agent name is required.';
      return;
    }
    if (!this.projectId) {
      this.error = 'Please select a project.';
      return;
    }
    // "Other..." needs a name; without one the form would quietly submit
    // the inherited harness config instead.
    if (this.harness === '__other__' && !this.customHarness.trim()) {
      this.error = 'Enter a custom harness config name, or pick another harness config.';
      return;
    }

    // The submit-time guards read the live target, even if no update has
    // handed it to the identity state yet.
    this.syncGcpTarget();

    // The form's validation includes the GCP identity rules. The form is
    // rendered once the page has loaded; the identity state is checked
    // directly otherwise.
    const form = this.form;
    const errors = form ? form.validate() : [this.gcp.validate()].filter((e): e is string => !!e);
    if (errors.length > 0) {
      this.error = errors.join(' ');
      return;
    }

    this.submitting = true;
    this.error = null;
    this.errorLinks = [];

    try {
      const body: Record<string, unknown> = {
        name: this.slugify(this.name),
        projectId: this.projectId,
        notify: this.notify,
        // Opt in to the hub's asynchronous agent launch path; a broker without
        // async launch support falls back to answering synchronously.
        acceptAsyncLaunch: true,
      };

      if (this.templateId && !this.isShellHarness) body.template = this.templateId;
      // Only a picked harness config; unset, the hub applies its own order.
      if (this.resolvedHarness) body.harnessConfig = this.resolvedHarness;
      if (this.brokerUserSelected && this.brokerId !== '') body.runtimeBrokerId = this.brokerId;
      if (this.task.trim() && !this.isShellHarness) body.task = this.task.trim();
      if (neverSuspendEnabled() && this.neverSuspend) body.suspendPolicy = 'never';

      // Additional Options: only what the user set. Everything else
      // (including gcp_identity with no explicit pick) is left to the hub's
      // own precedence instead of being pinned client-side.
      if (form) {
        Object.assign(body, form.collectTopLevel());
        const config = form.collectConfigPatch();
        if (Object.keys(config).length > 0) body.config = config;
        const secrets = form.collectSecrets();
        if (secrets.length > 0) body.secrets = secrets;
      } else {
        const gcpIdentity = this.gcp.toRequest();
        if (gcpIdentity) body.gcp_identity = gcpIdentity;
      }

      const response = await apiFetch('/api/v1/agents', {
        method: 'POST',
        authErrors: 'caller',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(body),
      });

      if (!response.ok) {
        const apiErr = await parseApiError(response, `HTTP ${response.status}`);
        if (apiErr.code === 'missing_env_vars') {
          this.errorLinks = [
            ...(this.projectId
              ? [{ label: 'Project Settings', href: `/projects/${this.projectId}/settings` }]
              : []),
            { label: 'Profile Secrets', href: '/profile/secrets' },
          ];
        }
        if (
          (response.status === 429 && apiErr.code === 'budget_exhausted') ||
          (response.status === 403 && apiErr.code === 'budget_unmeasured')
        ) {
          throw new Error(
            formatBudgetRefusalMessage(response.status, apiErr.code, apiErr.details, apiErr.message)
          );
        }
        throw new Error(apiErr.message);
      }

      const result = (await response.json()) as {
        agent?: {
          id: string;
          status?: string;
          phase?: AgentPhase;
          launch?: AgentLaunch;
          runtimeBrokerId?: string;
          runtimeBrokerName?: string;
        };
        id?: string;
        warnings?: string[];
        brokerSelectionTier?: 'explicit' | 'project_default' | 'hub_default' | 'auto';
      };
      // The hub's create warnings (for example, a token issued without
      // the artifact scopes); the toast stack outlives the navigation. The
      // start response may repeat one; `shownWarnings` toasts it once.
      const shownWarnings = new Set<string>();
      showResponseWarnings(result, shownWarnings);
      const agent = result.agent;
      const agentId = agent?.id || result.id;

      const tier = result.brokerSelectionTier;
      if (tier && tier !== 'explicit') {
        const tierLabels: Record<Exclude<typeof tier, 'explicit'>, string> = {
          project_default: 'project default',
          hub_default: 'hub default',
          auto: 'auto-selected',
        };
        const tierLabel = tierLabels[tier];
        if (tierLabel) {
          const resolvedName =
            agent?.runtimeBrokerName ||
            this.brokers.find((b) => b.id === agent?.runtimeBrokerId)?.name ||
            agent?.runtimeBrokerId ||
            '';
          const toastMsg = resolvedName
            ? `Broker selected: ${resolvedName} (${tierLabel})`
            : `Broker selected (${tierLabel})`;
          showToast(toastMsg, 'primary');
        }
      }

      if (!agentId) {
        throw new Error('No agent ID in response');
      }

      // Clear create-time secrets from memory as soon as the create succeeds.
      form?.clearSecrets();

      // Start the agent unless the create response shows it already started.
      // An async launch the hub accepted is the hub's to finish: while it
      // runs, and after it failed (the hub refuses that start with 409
      // agent_create_incomplete), the agent page shows its progress or
      // failure instead.
      const startedPhases = ['running', 'provisioning', 'cloning', 'starting'];
      const alreadyStarted = agent?.phase ? startedPhases.includes(agent.phase) : false;
      const hubLaunch = !!agent && (isAgentLaunching(agent) || isIncompleteCreate(agent));
      // The pending secrets hint follows a create that started the agent or
      // whose launch the hub is running, and a successful explicit start;
      // not an incomplete create or a failed start.
      let started = alreadyStarted || (!!agent && isAgentLaunching(agent));
      if (!alreadyStarted && !hubLaunch) {
        // The agent exists, so a failed start, including a rejected fetch,
        // is reported and its page still opens, where the user can start
        // it again without creating a second agent. The toast stack
        // outlives the navigation.
        let startError: string | null = null;
        try {
          const startResp = await apiFetch(`/api/v1/agents/${agentId}/start`, {
            method: 'POST',
            authErrors: 'caller',
          });
          if (!startResp.ok) {
            const fallback = `HTTP ${startResp.status}`;
            const startApiErr = await parseApiError(startResp, fallback);
            startError =
              (startResp.status === 429 && startApiErr.code === 'budget_exhausted') ||
              (startResp.status === 403 && startApiErr.code === 'budget_unmeasured')
                ? formatBudgetRefusalMessage(
                    startResp.status,
                    startApiErr.code,
                    startApiErr.details,
                    startApiErr.message
                  )
                : startApiErr.message;
          } else {
            await showResponseBodyWarnings(startResp, shownWarnings);
            started = true;
          }
        } catch (startErr) {
          startError =
            startErr instanceof Error && startErr.message ? startErr.message : 'Request failed';
        }
        if (startError !== null) {
          console.warn('Agent created but failed to start:', startError);
          showToast(`Agent was created but did not start: ${startError}`, 'danger');
        }
      }
      if (started) void showPendingSecretsStartHint();

      // Navigate to agent detail page
      navigateTo(`/agents/${agentId}`);
    } catch (err) {
      console.error('Failed to create agent:', err);
      this.error = err instanceof Error ? err.message : 'Failed to create agent';
    } finally {
      this.submitting = false;
    }
  }

  // ═══════════════════════════════════════════════════════════════════
  // Render
  // ═══════════════════════════════════════════════════════════════════

  private parentCrumbs(allowPending: boolean) {
    if (this.sourceProject) {
      const named: Named = {
        id: this.sourceProject.id,
        label: projectDisplayName(this.sourceProject, this.sourceProject.id),
      };
      return agentParentTrail(named);
    }
    if (this.projectFromUrl && this.projectId.trim()) {
      const cached = projectLabelNow(this.projectId);
      return agentParentTrail(allowPending ? cached : { id: cached.id, label: cached.label });
    }
    return agentParentTrail(null);
  }

  override render() {
    // After the first load the form stays mounted during a reload, so the
    // user's Additional Options edits (kept in the form) survive it.
    if (this.loading && !this.loadedOnce) {
      return html`
        <scion-breadcrumb .crumbs=${this.parentCrumbs(true)}></scion-breadcrumb>
        <div class="loading-state">
          <sl-spinner></sl-spinner>
          <p>Loading...</p>
        </div>
      `;
    }

    const crumbs = [...this.parentCrumbs(false), current('New agent', false)];

    return html`
      <scion-breadcrumb .crumbs=${crumbs}></scion-breadcrumb>

      <div class="page-header">
        <h1>
          <sl-icon name="plus-circle"></sl-icon>
          Create Agent
        </h1>
        <p>Configure and start a new AI agent.</p>
        ${this.projectFromUrl && this.sourceProject
          ? html`<p class="project-subtitle">Project: ${this.sourceProject.name}</p>`
          : nothing}
      </div>

      <div class="form-card">
        ${this.error
          ? html`
              <div class="error-banner">
                <sl-icon name="exclamation-triangle"></sl-icon>
                <span>${this.error}</span>
                ${this.errorLinks.length > 0
                  ? html`<span class="error-links"
                      >&nbsp;&mdash;
                      ${this.errorLinks.map(
                        (link, i) =>
                          html`${i > 0 ? html` or ` : nothing}<a href=${link.href}
                              >${link.label}</a
                            >`
                      )}</span
                    >`
                  : nothing}
              </div>
            `
          : ''}

        <!-- ═══════ Default Section ═══════ -->
        ${this.renderDefaultSection()}

        <!-- ═══════ Additional Options Disclosure ═══════ -->
        <sl-details
          summary="Additional Options"
          ?open=${this.advancedOpen}
          @sl-show=${(e: Event) => {
            if (e.target !== e.currentTarget) return;
            this.advancedOpen = true;
            // Show the General tab when the disclosure opens: a tab group
            // initialized while hidden inside sl-details may show none.
            requestAnimationFrame(() => this.form?.showTab('general'));
          }}
          @sl-hide=${(e: Event) => {
            if (e.target !== e.currentTarget) return;
            this.advancedOpen = false;
          }}
        >
          <scion-agent-config-form
            mode="create"
            .placeholders=${this.placeholders}
            .limitCeilings=${this.limitCeilings}
            .gcpIdentity=${this.gcp}
            ?branchAvailable=${!!this.selectedProject?.gitRemote &&
            !isSharedWorkspace(this.selectedProject)}
            ?hideSkills=${this.isShellHarness}
            ?hideMcp=${this.isShellHarness}
            ?telemetryLockedByHub=${this.telemetryLockedByHub}
            ?disabled=${this.submitting}
          ></scion-agent-config-form>
        </sl-details>

        <!-- ═══════ Form Actions ═══════ -->
        <div class="form-actions">
          <sl-button
            variant="primary"
            ?loading=${this.submitting}
            ?disabled=${this.submitting}
            @click=${(e: Event) => this.handleSubmit(e)}
          >
            <sl-icon slot="prefix" name="play-circle"></sl-icon>
            Start
          </sl-button>
          <sl-button
            variant="text"
            ?disabled=${this.submitting}
            @click=${() => {
              const dest = this.sourceProject ? `/projects/${this.sourceProject.id}` : '/agents';
              navigateTo(dest);
            }}
          >
            Cancel
          </sl-button>
        </div>
      </div>
    `;
  }

  // ── Default Section ───────────────────────────────────────────────

  private renderDefaultSection() {
    return html`
      <!-- Agent Name -->
      <div class="form-field">
        <label for="name">Agent Name</label>
        <sl-input
          id="name"
          placeholder="my-agent"
          .value=${this.name}
          @sl-input=${(e: Event) => {
            this.name = (e.target as HTMLElement & { value: string }).value;
          }}
          required
        ></sl-input>
      </div>

      <!-- Project (hidden when projectFromUrl) -->
      ${!this.projectFromUrl
        ? html`
            <div class="form-field">
              <label for="project">Project</label>
              <sl-select
                id="project"
                placeholder="Select a project..."
                .value=${this.projectId}
                @sl-change=${(e: Event) => {
                  this.projectId = (e.target as HTMLElement & { value: string }).value;
                  this.projectLoadSeq++;
                  void this.loadBrokersForProject();
                  void this.selectDefaultTemplate();
                  void this.loadHarnessConfigs();
                  void this.loadGCPServiceAccounts();
                  void this.loadProjectSettings();
                }}
                required
              >
                ${this.projects.map((p) => html`<sl-option value=${p.id}>${p.name}</sl-option>`)}
              </sl-select>
              <div class="hint">The project workspace for this agent.</div>
            </div>
          `
        : nothing}

      <!-- Template (hidden for shell execution containers, which take no template) -->
      ${!this.isShellHarness
        ? html`
            <div class="form-field">
              <label for="template">Template</label>
              <sl-select
                id="template"
                placeholder="Select a template..."
                .value=${this.templateId}
                @sl-change=${(e: Event) => this.onTemplateChange(e)}
              >
                ${this.filteredTemplates.map(
                  (t) =>
                    html`<sl-option value=${t.id}
                      >${t.displayName || t.name}${t.scope === 'project'
                        ? ' (project)'
                        : t.scope === 'user'
                          ? ' (user)'
                          : t.scope === 'global'
                            ? ' (global)'
                            : ''}${t.description ? ` - ${t.description}` : ''}</sl-option
                    >`
                )}
              </sl-select>
              ${this.templatesLoadFailed
                ? html`<div class="hint" style="color: var(--sl-color-danger-600);">
                    Could not load templates. Reload the page to try again.
                  </div>`
                : html`<div class="hint">${this.templateHint}</div>`}
            </div>
          `
        : nothing}

      <!-- Harness Config -->
      <div class="form-field">
        <label for="harness">Harness Config</label>
        <sl-select
          id="harness"
          placeholder=${this.harnessPlaceholder}
          clearable
          .value=${this.harness}
          @sl-change=${(e: Event) => {
            this.harness = (e.target as HTMLElement & { value: string }).value ?? '';
            if (this.harness !== '__other__') {
              this.customHarness = '';
            }
          }}
        >
          ${this.harnessConfigs.length > 0
            ? this.harnessConfigs.map(
                (hc) => html`
                  <sl-option value=${hc.name}>
                    ${hc.displayName || hc.name}
                    ${hc.harness ? html` <small>(${hc.harness})</small>` : ''}
                  </sl-option>
                `
              )
            : KNOWN_HARNESS_NAMES.map(
                (name) => html` <sl-option value=${name}>${harnessDisplayName(name)}</sl-option> `
              )}
          ${execContainersEnabled() && !this.harnessConfigs.some((hc) => hc.name === 'shell')
            ? html`<sl-option value="shell">Execution container <small>(shell)</small></sl-option>`
            : nothing}
          <sl-option value="__other__">Other...</sl-option>
        </sl-select>
        <div class="hint">
          ${this.isShellHarness
            ? 'A shell-only execution container with no LLM harness. Keep credentials in $HOME, never in /workspace.'
            : this.templateHarnessHint
              ? this.templateHarnessHint
              : 'The LLM harness configuration to use. Leave unset to inherit it.'}
        </div>
      </div>

      <!-- Custom Harness Config Name (conditional) -->
      ${this.harness === '__other__'
        ? html`
            <div class="form-field">
              <label for="custom-harness">Custom Harness Config Name</label>
              <sl-input
                id="custom-harness"
                placeholder="e.g. my-custom-harness"
                .value=${this.customHarness}
                @sl-input=${(e: Event) => {
                  this.customHarness = (e.target as HTMLElement & { value: string }).value;
                }}
                required
              ></sl-input>
              <div class="hint">
                Name of the harness config directory (from .scion/harness-configs/).
              </div>
            </div>
          `
        : nothing}

      <!-- Runtime Broker -->
      <div class="form-field">
        <label for="broker">Runtime Broker</label>
        <sl-select
          id="broker"
          placeholder="Select a broker..."
          .value=${this.brokerId}
          @sl-change=${(e: Event) => {
            const value = (e.target as HTMLElement & { value: string }).value ?? '';
            this.brokerId = value;
            this.brokerUserSelected = value !== '';
          }}
        >
          <sl-option value="">${this.automaticBrokerPreview.label}</sl-option>
          ${this.brokers.map((b) => {
            const target = runtimeTargetLabel(b);
            const label = target
              ? `${b.name} — ${target} (${b.status})`
              : `${b.name} (${b.status})`;
            return html`<sl-option value=${b.id} ?disabled=${b.status === 'offline'}>
              ${label}
            </sl-option>`;
          })}
        </sl-select>
        <div class="hint">The compute node that will run this agent.</div>
      </div>

      <!-- Task (hidden for shell execution containers, which refuse initial tasks) -->
      ${!this.isShellHarness
        ? html`
            <div class="form-field">
              <label for="task">Task</label>
              <sl-textarea
                id="task"
                placeholder="Describe what this agent should work on..."
                .value=${this.task}
                @sl-input=${(e: Event) => {
                  this.task = (e.target as HTMLElement & { value: string }).value;
                }}
                rows="4"
                resize="auto"
              ></sl-textarea>
              <div class="hint">The task or prompt to start the agent with.</div>
            </div>
          `
        : nothing}

      <!-- Notify -->
      <div class="notify-field">
        <sl-checkbox
          ?checked=${this.notify}
          @sl-change=${(e: Event) => {
            this.notify = (e.target as HTMLInputElement).checked;
          }}
        >
          Notify me on important agent state changes
        </sl-checkbox>
        <sl-tooltip content=${defaultTriggersHint(AGENT_CREATE_TRIGGERS)} hoist>
          <span class="help-badge">?</span>
        </sl-tooltip>
      </div>

      ${neverSuspendEnabled()
        ? html`
            <!-- Never Suspend -->
            <div class="notify-field">
              <sl-checkbox
                data-testid="never-suspend-checkbox"
                ?checked=${this.neverSuspend}
                @sl-change=${(e: Event) => {
                  this.neverSuspend = (e.target as HTMLInputElement).checked;
                }}
              >
                Never suspend
              </sl-checkbox>
              <sl-tooltip
                content="Skip automatic idle/stalled and bulk suspends. Manual suspend requires force; stop and membership-loss holds are unaffected."
                hoist
              >
                <span class="help-badge">?</span>
              </sl-tooltip>
            </div>
          `
        : nothing}
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-page-agent-create': ScionPageAgentCreate;
  }
}
