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
 * Hub Admin Branding Page (/admin/branding)
 *
 * Configures Hub-wide UI branding settings (`server.hub.branding.*`):
 * Identity & Attribution, Shape & Typography, Logos & Icons (URL or
 * client-side file-to-data: upload with 128 KiB / 512 KiB budget meter),
 * and Accent Color. Saves via dirty-diff PUT to `/api/v1/admin/server-config`
 * with CAS `expected_revisions`, preserves untouched CLI `palette.*` keys,
 * and triggers live SPA reload on save/reset.
 */

import { LitElement, html, css, nothing, type TemplateResult } from 'lit';
import { customElement, state } from 'lit/decorators.js';
import { DialogKeyboardController, keyboardSafeDialogStyles } from '../shared/dialog-keyboard.js';

import { apiFetch, extractApiError } from '../../client/api.js';
import { setCustomHarnessIcons } from '../../client/branding.js';
import {
  buildLiveHarnessIconsMap,
  fetchHarnessIconsCollection,
  isSafeHarnessIconUrl,
  type PackageHarnessIconDefault,
} from '../../shared/harness-icon-upload.js';
import { loadAdminStatus } from '../../client/admin-status.js';
import { getPublicSettings, invalidatePublicSettings } from '../../client/server-feature-flags.js';
import { stateManager } from '../../client/state.js';
import { KNOWN_HARNESS_NAMES, harnessDisplayName } from '../../shared/harness-utils.js';
import { hasAnyPermission } from '../../lib/admin-permissions.js';
import {
  classifySettingsError,
  fieldErrorMessages,
  genericSaveErrorText,
  sectionPathsFromSchema,
  type SettingsFieldError,
  type SettingsSaveError,
} from '../../shared/settings-save-errors.js';
import { revisionsFromMetadata } from '../../shared/settings-dirty.js';
import {
  renderConflictNotice,
  renderFieldErrorMessages,
  renderLayer0Notice,
  renderSectionErrorSummary,
  settingsErrorStyles,
} from '../shared/settings-error-views.js';
import {
  ASSET_SLOTS,
  BRANDING_KOANF_PREFIX,
  BRANDING_PRESETS,
  CUSTOM_FONT_SENTINEL,
  DEFAULT_ACCENT_PICKER_COLOR,
  buildAgentAvatarOptions,
  isValidAgentAvatarSelection,
  FONT_SANS_OPTIONS,
  HARNESS_ICON_SLOT_DEF,
  HEX_COLOR_RE,
  MAX_BRAND_HARNESS_ICONS,
  MAX_BRAND_NAME_RUNES,
  MAX_BRAND_SHORT_NAME_RUNES,
  MAX_BRAND_SUBTITLE_RUNES,
  MAX_BRAND_TOTAL_BYTES,
  brandingFromConfig,
  buildBrandingDiff,
  buildFileModeResetPayload,
  cloneBrandingFormState,
  clonePaletteFormState,
  countPaletteOverrides,
  defaultBrandingFormState,
  defaultPaletteFormState,
  defaultScaleStepFormMap,
  formatKiB,
  getSlotValue,
  hasAnyConfiguredBranding,
  hasPaletteFormOverrides,
  isBrandingDirty,
  isCuratedOrBuiltinFont,
  isPaletteRelPathLocked,
  isValidBrandHarnessKey,
  matchBrandingPreset,
  resolveUploadMime,
  paletteFormToRawConfig,
  parseDataUriInfo,
  setSlotValue,
  totalDataUriBytes,
  validateAccentColorInput,
  validateAssetFile,
  validateAssetUrlInput,
  validateFontSansInput,
  type AssetSlotDef,
  type BrandAgentAvatars,
  type BrandCorners,
  type BrandPaletteMode,
  type BrandingFormState,
  type BrandingPresetDef,
  type PaletteFormState,
  type RawBrandingConfig,
} from './admin-branding-state.js';
import {
  SCALE_NAMES,
  SCALE_STEPS,
  SEMANTIC_KEYS,
  formatContrastRatio,
  resolveBrandingPalette,
  type ContrastPairBadge,
  type ResolvedBrandingPalette,
  type ScaleName,
  type ScaleStep,
  type SemanticTokenKey,
} from './admin-branding-contrast.js';
import './admin-branding-preview.js';
import './admin-branding-palette.js';
import '../shared/avatars/agent-avatar.js';
import {
  compileAvatarPackManifest,
  ensureAvatarCatalogLoaded,
  getCompiledAvatarPack,
  refreshAvatarCatalog,
  type AvatarPackManifest,
  type AvatarPackStageResult,
  type CompiledAvatarPack,
  type InstalledAvatarPack,
} from '../shared/avatars/manifest.js';
import type {
  PaletteOpenChangeDetail,
  PaletteScaleChangeDetail,
  PaletteScaleClearDetail,
  PaletteSemanticChangeDetail,
} from './admin-branding-palette.js';

interface PresetUndoBackup {
  prevAccent: string;
  prevPaletteMode: BrandPaletteMode;
  prevPalette: PaletteFormState;
  clearedCount: number;
  presetName: string;
}

const PRESET_RESOLVED_MAP: ReadonlyMap<string, ResolvedBrandingPalette> = new Map(
  BRANDING_PRESETS.map((pr) => [
    pr.id,
    resolveBrandingPalette({ accentColor: pr.accent, paletteMode: pr.mode }),
  ])
);

interface SectionMetadataInfo {
  source?: string;
  revision?: number;
  updated_at?: string;
  updated_by?: string;
  origin?: string;
}

interface ServerConfigBrandingResponse {
  server?: {
    hub?: {
      branding?: RawBrandingConfig | null;
    };
  };
  settings_tier?: 'db' | 'file';
  section_metadata?: Record<string, SectionMetadataInfo>;
}

interface NormalizeAssetApiResponse {
  dataUrl?: string;
  mediaType?: string;
  bytes?: number;
  width?: number;
  height?: number;
  error?: { message?: string };
}

/**
 * Assigns a varied, shuffled palette ID from `paletteIds` to each body in
 * `bodyIds`. Repeats shuffled rounds so every palette is evenly represented and
 * adjacent bodies never share the same palette when `paletteIds.length > 1`.
 */
export function assignVariedPackPalettes(
  bodyIds: readonly string[],
  paletteIds: readonly string[],
  random: () => number = Math.random
): Record<string, string> {
  const result: Record<string, string> = {};
  if (bodyIds.length === 0 || paletteIds.length === 0) {
    return result;
  }
  if (paletteIds.length === 1) {
    const only = paletteIds[0];
    for (const bodyId of bodyIds) {
      result[bodyId] = only;
    }
    return result;
  }

  let round: string[] = [];
  let roundIdx = 0;
  let lastPalette = '';

  const nextRound = (): string[] => {
    const copy = [...paletteIds];
    for (let i = copy.length - 1; i > 0; i--) {
      const j = Math.floor(random() * (i + 1));
      [copy[i], copy[j]] = [copy[j], copy[i]];
    }
    if (lastPalette && copy[0] === lastPalette && copy.length > 1) {
      [copy[0], copy[1]] = [copy[1], copy[0]];
    }
    return copy;
  };

  for (const bodyId of bodyIds) {
    if (roundIdx >= round.length) {
      round = nextRound();
      roundIdx = 0;
    }
    const chosen = round[roundIdx++];
    result[bodyId] = chosen;
    lastPalette = chosen;
  }
  return result;
}

@customElement('scion-page-admin-branding')
export class ScionPageAdminBranding extends LitElement {
  readonly _dialogKeyboard = new DialogKeyboardController(this);
  @state() private loading = true;
  @state() private saving = false;
  @state() private resetting = false;
  @state() private error: string | null = null;
  @state() private successMessage: string | null = null;
  @state() private saveError: SettingsSaveError | null = null;

  @state() private canEdit = false;
  @state() private permissionsLoaded = false;

  @state() private draft: BrandingFormState = defaultBrandingFormState();
  @state() private baseline: BrandingFormState = defaultBrandingFormState();
  @state() private advancedPaletteOpen = false;
  @state() private autoOpenErrorScales: ReadonlySet<ScaleName> = new Set();
  @state() private customFontMode = false;

  @state() private settingsTier: 'db' | 'file' | undefined = undefined;
  @state() private sectionMetadata: SectionMetadataInfo | null = null;

  @state() private resetDialogOpen = false;
  @state() private resetError: string | null = null;
  @state() private harnessIconDialogOpen = false;
  @state() private harnessIconDialogSelection = '';
  @state() private harnessIconDialogCustomKey = '';
  @state() private harnessIconDialogDataUrl = '';
  @state() private harnessIconDialogBytes = 0;
  @state() private harnessIconDialogUploading = false;
  @state() private harnessIconDialogError: string | null = null;
  @state() private availableHarnessNames: string[] = [...KNOWN_HARNESS_NAMES];
  @state() private packageHarnessDefaults: Record<string, PackageHarnessIconDefault> = {};
  private harnessNamesLoaded = false;
  @state() private slotUploadErrors: Record<string, string> = {};
  @state() private slotUploading: Record<string, boolean> = {};
  @state() private presetMenuOpen = false;
  @state() private presetUndoBackup: PresetUndoBackup | null = null;

  @state() private installedAvatarPacks: InstalledAvatarPack[] = [];
  @state() private packImportJson = '';
  @state() private packStageResult: AvatarPackStageResult | null = null;
  @state() private packBusy = false;
  @state() private packError: string | null = null;
  @state() private packMessage: string | null = null;

  @state() private previewPack: InstalledAvatarPack | null = null;
  @state() private previewPackCompiled: CompiledAvatarPack | null = null;
  @state() private previewPackManifest: AvatarPackManifest | null = null;
  @state() private previewPackLoading = false;
  @state() private previewPackError: string | null = null;
  @state() private previewPackFinishes: Record<string, string> = {};

  private previewPackRequestSeq = 0;

  private brandingRevision: number | null = null;
  private sectionKoanfPathsPromise: Promise<Record<string, string[]> | undefined> | null = null;
  private successMessageTimer: ReturnType<typeof setTimeout> | null = null;
  private preAdoptAccent: string | null = null;
  private presetListenersAttached = false;

  private attachPresetListeners(): void {
    if (this.presetListenersAttached) return;
    document.addEventListener('click', this.handleDocumentClick);
    document.addEventListener('keydown', this.handleDocumentKeydown);
    this.presetListenersAttached = true;
  }

  private detachPresetListeners(): void {
    if (!this.presetListenersAttached) return;
    document.removeEventListener('click', this.handleDocumentClick);
    document.removeEventListener('keydown', this.handleDocumentKeydown);
    this.presetListenersAttached = false;
  }

  private setPresetMenuOpen(
    open: boolean,
    opts?: { focusTrigger?: boolean; focusOption?: 'selected' | 'first' | 'last' }
  ): void {
    this.presetMenuOpen = open;
    if (open) {
      this.attachPresetListeners();
      const target = opts?.focusOption ?? 'selected';
      void this.updateComplete.then(() => {
        const options = Array.from(
          this.shadowRoot?.querySelectorAll<HTMLButtonElement>('[data-preset-option]') ?? []
        );
        if (options.length === 0) return;
        let idx = 0;
        if (target === 'last') {
          idx = options.length - 1;
        } else if (target === 'selected') {
          const selectedIdx = options.findIndex(
            (btn) => btn.getAttribute('aria-selected') === 'true'
          );
          idx = selectedIdx >= 0 ? selectedIdx : 0;
        }
        options[idx]?.focus();
      });
    } else {
      this.detachPresetListeners();
      if (opts?.focusTrigger) {
        void this.updateComplete.then(() => {
          this.shadowRoot?.querySelector<HTMLButtonElement>('[data-preset-trigger]')?.focus();
        });
      }
    }
  }

  private readonly handleDocumentClick = (e: MouseEvent): void => {
    if (!this.presetMenuOpen) return;
    const path = e.composedPath();
    const dropdown = this.shadowRoot?.querySelector('[data-preset-dropdown]');
    if (dropdown && !path.includes(dropdown)) {
      this.setPresetMenuOpen(false);
    }
  };

  private readonly handleDocumentKeydown = (e: KeyboardEvent): void => {
    if (this.presetMenuOpen && e.key === 'Escape') {
      e.preventDefault();
      this.setPresetMenuOpen(false, { focusTrigger: true });
    }
  };

  private handlePresetTriggerKeydown(e: KeyboardEvent, disabled: boolean): void {
    if (disabled) return;
    if (e.key === 'ArrowDown') {
      e.preventDefault();
      this.setPresetMenuOpen(true, { focusOption: this.presetMenuOpen ? 'first' : 'selected' });
    } else if (e.key === 'ArrowUp') {
      e.preventDefault();
      this.setPresetMenuOpen(true, { focusOption: 'last' });
    } else if (e.key === 'Escape' && this.presetMenuOpen) {
      e.preventDefault();
      this.setPresetMenuOpen(false, { focusTrigger: true });
    }
  }

  private handlePresetMenuKeydown(e: KeyboardEvent): void {
    const options = Array.from(
      this.shadowRoot?.querySelectorAll<HTMLButtonElement>('[data-preset-option]') ?? []
    );
    if (options.length === 0) return;

    const active = this.shadowRoot?.activeElement as HTMLButtonElement | null;
    const currentIdx = active ? options.indexOf(active) : -1;

    switch (e.key) {
      case 'ArrowDown': {
        e.preventDefault();
        const nextIdx = currentIdx < 0 ? 0 : (currentIdx + 1) % options.length;
        options[nextIdx]?.focus();
        break;
      }
      case 'ArrowUp': {
        e.preventDefault();
        const prevIdx =
          currentIdx < 0 ? options.length - 1 : (currentIdx - 1 + options.length) % options.length;
        options[prevIdx]?.focus();
        break;
      }
      case 'Home': {
        e.preventDefault();
        options[0]?.focus();
        break;
      }
      case 'End': {
        e.preventDefault();
        options[options.length - 1]?.focus();
        break;
      }
      case 'Escape': {
        e.preventDefault();
        e.stopPropagation();
        this.setPresetMenuOpen(false, { focusTrigger: true });
        break;
      }
      case 'Tab': {
        this.setPresetMenuOpen(false);
        break;
      }
    }
  }

  static override styles = css`
    ${keyboardSafeDialogStyles}

    ${settingsErrorStyles}

    :host {
      display: block;
      padding-bottom: 5rem;
    }

    .header {
      display: flex;
      align-items: flex-start;
      justify-content: space-between;
      gap: 1rem;
      margin-bottom: 0.5rem;
      flex-wrap: wrap;
    }

    .header-left {
      display: flex;
      align-items: center;
      gap: 0.75rem;
    }

    .header sl-icon {
      color: var(--scion-primary, #3b82f6);
      font-size: 1.5rem;
    }

    .header h1 {
      font-size: 1.5rem;
      font-weight: 700;
      color: var(--scion-text, #1e293b);
      margin: 0;
    }

    .header-description {
      color: var(--scion-text-muted, #64748b);
      font-size: 0.875rem;
      margin: 0 0 0.75rem 0;
    }

    .provenance-caption {
      font-size: 0.75rem;
      color: var(--scion-text-muted, #64748b);
      margin: 0 0 1.25rem 0;
      display: flex;
      align-items: center;
      gap: 0.5rem;
      flex-wrap: wrap;
    }

    .section {
      background: var(--scion-surface, #ffffff);
      border: 1px solid var(--scion-border, #e2e8f0);
      border-radius: var(--scion-radius-lg, 0.75rem);
      padding: 1.5rem;
      margin-bottom: 1.5rem;
    }

    .section-header {
      display: flex;
      align-items: center;
      justify-content: space-between;
      gap: 1rem;
      margin: 0 0 1rem 0;
      padding-bottom: 0.75rem;
      border-bottom: 1px solid var(--scion-border, #e2e8f0);
      flex-wrap: wrap;
    }

    .section-title {
      font-size: 1rem;
      font-weight: 600;
      color: var(--scion-text, #1e293b);
      margin: 0;
    }

    .form-grid {
      display: grid;
      grid-template-columns: 1fr 1fr;
      gap: 1.25rem;
    }

    @media (max-width: 768px) {
      .form-grid {
        grid-template-columns: 1fr;
      }
    }

    .form-field {
      display: flex;
      flex-direction: column;
      gap: 0.375rem;
    }

    .form-field.full-width {
      grid-column: 1 / -1;
    }

    .field-label-row {
      display: flex;
      align-items: center;
      justify-content: space-between;
      gap: 0.5rem;
      min-height: 1.5rem;
    }

    .field-label-row label,
    .field-label-text {
      font-size: 0.8125rem;
      font-weight: 500;
      color: var(--scion-text, #1e293b);
    }

    .hint {
      font-size: 0.75rem;
      color: var(--scion-text-muted, #64748b);
    }

    .loading-container {
      display: flex;
      justify-content: center;
      align-items: center;
      padding: 4rem;
    }

    .status-message {
      font-size: 0.875rem;
      padding: 0.75rem 1rem;
      border-radius: var(--scion-radius, 0.5rem);
      margin-bottom: 1rem;
    }

    .status-message.success {
      background: var(--scion-success-bg, #dcfce7);
      color: var(--scion-success-text, #166534);
      border: 1px solid var(--scion-success-border, #86efac);
    }

    .status-message.error {
      background: var(--scion-error-bg, #fef2f2);
      color: var(--scion-error-text, #991b1b);
      border: 1px solid var(--scion-error-border, #fca5a5);
    }

    .readonly-banner {
      margin-bottom: 1rem;
    }

    sl-input::part(base),
    sl-select::part(combobox) {
      font-size: 0.875rem;
      border-color: var(--scion-border, #e2e8f0);
      background: var(--scion-surface, #ffffff);
    }

    @media (pointer: coarse) {
      sl-input::part(base),
      sl-select::part(combobox) {
        font-size: max(16px, 0.875rem);
      }
    }

    sl-input::part(input) {
      color: var(--scion-text, #1e293b);
    }

    /* Hide Shoelace control internal label when we render our own label row with reset action */
    .sr-control-label::part(form-control-label) {
      position: absolute;
      width: 1px;
      height: 1px;
      padding: 0;
      margin: -1px;
      overflow: hidden;
      clip: rect(0, 0, 0, 0);
      white-space: nowrap;
      border: 0;
    }

    .sr-only {
      position: absolute;
      width: 1px;
      height: 1px;
      padding: 0;
      margin: -1px;
      overflow: hidden;
      clip: rect(0, 0, 0, 0);
      white-space: nowrap;
      border: 0;
    }

    .dimension-hint {
      display: inline-block;
      margin-left: 0.375rem;
      padding: 0.0625rem 0.5rem;
      font-size: 0.6875rem;
      font-weight: 500;
      color: var(--scion-text-muted, #64748b);
      background: var(--scion-surface, #ffffff);
      border: 1px solid var(--scion-border, #e2e8f0);
      border-radius: 9999px;
    }

    .corner-option {
      display: inline-flex;
      align-items: center;
      gap: 0.375rem;
    }

    .corner-glyph {
      width: 1rem;
      height: 1rem;
      flex-shrink: 0;
    }

    .custom-font-input {
      margin-top: 0.5rem;
    }

    /* Asset budget meter */
    .budget-meter {
      display: flex;
      flex-direction: column;
      gap: 0.375rem;
      padding: 0.75rem 1rem;
      margin-bottom: 1.25rem;
      border: 1px solid var(--scion-border, #e2e8f0);
      border-radius: var(--scion-radius, 0.5rem);
      background: var(--scion-bg, #f8fafc);
    }

    .budget-meter-header {
      display: flex;
      align-items: center;
      justify-content: space-between;
      gap: 0.5rem;
      font-size: 0.8125rem;
      color: var(--scion-text, #1e293b);
      flex-wrap: wrap;
    }

    .budget-meter sl-progress-bar {
      --height: 0.5rem;
    }

    .budget-meter.over-limit sl-progress-bar {
      --indicator-color: var(--scion-danger-500, #ef4444);
    }

    .budget-meter.near-limit sl-progress-bar {
      --indicator-color: var(--scion-warning-500, #f59e0b);
    }

    .asset-subsection-title {
      font-size: 0.8125rem;
      font-weight: 600;
      text-transform: uppercase;
      letter-spacing: 0.04em;
      color: var(--scion-text-muted, #64748b);
      margin: 1rem 0 0.75rem 0;
    }

    .asset-subsection-title:first-of-type {
      margin-top: 0;
    }

    .asset-list {
      display: flex;
      flex-direction: column;
      gap: 1rem;
    }

    .asset-row {
      display: grid;
      grid-template-columns: auto 1fr;
      gap: 1rem;
      align-items: start;
      padding: 0.875rem;
      border: 1px solid var(--scion-border, #e2e8f0);
      border-radius: var(--scion-radius, 0.5rem);
      background: var(--scion-bg, #f8fafc);
    }

    @media (max-width: 640px) {
      .asset-row {
        grid-template-columns: 1fr;
      }
    }

    /* Split light/dark logo swatch using real theme classes (.sl-theme-light / .sl-theme-dark) */
    .logo-swatch {
      display: grid;
      grid-template-columns: 1fr 1fr;
      width: 112px;
      height: 48px;
      border: 1px solid var(--scion-border, #e2e8f0);
      border-radius: var(--scion-radius-sm, 0.25rem);
      overflow: hidden;
      flex-shrink: 0;
    }

    .logo-swatch-half {
      display: flex;
      align-items: center;
      justify-content: center;
      padding: 0.25rem;
      background: var(--scion-surface, #ffffff);
      color: var(--scion-text-muted, #64748b);
    }

    .logo-swatch-half img {
      max-width: 100%;
      max-height: 36px;
      object-fit: contain;
    }

    .icon-swatch {
      width: 48px;
      height: 48px;
      display: flex;
      align-items: center;
      justify-content: center;
      border: 1px solid var(--scion-border, #e2e8f0);
      border-radius: var(--scion-radius-sm, 0.25rem);
      background: var(--scion-surface, #ffffff);
      color: var(--scion-text-muted, #64748b);
      flex-shrink: 0;
    }

    .icon-swatch img {
      width: 32px;
      height: 32px;
      object-fit: contain;
    }

    .asset-controls {
      display: flex;
      flex-direction: column;
      gap: 0.375rem;
      min-width: 0;
    }

    .asset-input-row {
      display: flex;
      align-items: center;
      gap: 0.5rem;
      flex-wrap: wrap;
    }

    .asset-input-row sl-input {
      flex: 1;
      min-width: 12rem;
    }

    .data-uri-chip {
      display: flex;
      align-items: center;
      justify-content: space-between;
      gap: 0.75rem;
      padding: 0.5rem 0.75rem;
      border: 1px solid var(--scion-border, #e2e8f0);
      border-radius: var(--scion-radius, 0.5rem);
      background: var(--scion-surface, #ffffff);
      flex-wrap: wrap;
    }

    .data-uri-meta {
      display: inline-flex;
      align-items: center;
      gap: 0.5rem;
      font-size: 0.8125rem;
      color: var(--scion-text, #1e293b);
    }

    .data-uri-actions {
      display: inline-flex;
      align-items: center;
      gap: 0.375rem;
      flex-wrap: wrap;
    }

    /* Accent color row */
    .color-input-row {
      display: flex;
      align-items: center;
      gap: 0.75rem;
      max-width: 24rem;
    }

    .color-picker-native {
      width: 2.5rem;
      height: 2.5rem;
      padding: 0.125rem;
      border: 1px solid var(--scion-border, #e2e8f0);
      border-radius: var(--scion-radius, 0.5rem);
      background: var(--scion-surface, #ffffff);
      cursor: pointer;
      flex-shrink: 0;
    }

    .color-picker-native:disabled {
      opacity: 0.5;
      cursor: not-allowed;
    }

    .color-input-row sl-input {
      flex: 1;
    }

    /* Generated 11-step OKLCH primary swatch strip */
    .ramp-container {
      margin-top: 1rem;
      display: flex;
      flex-direction: column;
      gap: 0.375rem;
    }

    .ramp-header {
      display: flex;
      align-items: center;
      justify-content: space-between;
      gap: 0.5rem;
      font-size: 0.75rem;
      font-weight: 500;
      color: var(--scion-text-secondary, #475569);
    }

    .ramp-strip {
      display: grid;
      grid-template-columns: repeat(11, minmax(0, 1fr));
      gap: 0.25rem;
    }

    @media (max-width: 640px) {
      .ramp-strip {
        grid-template-columns: repeat(6, minmax(0, 1fr));
      }
    }

    .ramp-swatch {
      display: flex;
      flex-direction: column;
      align-items: center;
      gap: 0.25rem;
      min-width: 0;
    }

    .ramp-swatch-chip {
      width: 100%;
      height: 1.75rem;
      border-radius: var(--scion-radius-sm, 0.25rem);
      border: 1px solid var(--scion-border, #e2e8f0);
      background: var(--swatch-color, var(--scion-primary, #3b82f6));
    }

    .ramp-swatch-step {
      font-size: 0.6875rem;
      font-family: var(--scion-font-mono, monospace);
      color: var(--scion-text-muted, #64748b);
    }

    /* WCAG 2.1 AA live contrast badges */
    .contrast-section {
      margin-top: 1rem;
      display: grid;
      grid-template-columns: 1fr 1fr;
      gap: 0.875rem;
    }

    @media (max-width: 768px) {
      .contrast-section {
        grid-template-columns: 1fr;
      }
    }

    .contrast-group {
      padding: 0.75rem;
      border: 1px solid var(--scion-border, #e2e8f0);
      border-radius: var(--scion-radius, 0.5rem);
      background: var(--scion-bg, #f8fafc);
      display: flex;
      flex-direction: column;
      gap: 0.5rem;
    }

    .contrast-group-title {
      display: inline-flex;
      align-items: center;
      gap: 0.375rem;
      font-size: 0.75rem;
      font-weight: 600;
      color: var(--scion-text-secondary, #475569);
    }

    .contrast-badge-list {
      display: flex;
      flex-direction: column;
      gap: 0.375rem;
    }

    .contrast-row {
      display: flex;
      align-items: center;
      justify-content: space-between;
      gap: 0.5rem;
      font-size: 0.75rem;
      color: var(--scion-text, #1e293b);
      flex-wrap: wrap;
    }

    .contrast-pair-meta {
      display: inline-flex;
      align-items: center;
      gap: 0.375rem;
      min-width: 0;
    }

    .contrast-swatch-dot {
      display: inline-flex;
      align-items: center;
      justify-content: center;
      width: 1.25rem;
      height: 1.25rem;
      border-radius: var(--scion-radius-sm, 0.25rem);
      border: 1px solid var(--scion-border, #e2e8f0);
      background: var(--pair-bg, var(--scion-surface, #ffffff));
      color: var(--pair-fg, var(--scion-text, #1e293b));
      font-size: 0.625rem;
      font-weight: 700;
      flex-shrink: 0;
    }

    /* Non-live contrast pills (avoid sl-badge role="status" live-region chatter on color drags) */
    .contrast-pill {
      display: inline-flex;
      align-items: center;
      gap: 0.25rem;
      padding: 0.125rem 0.5rem;
      border-radius: 9999px;
      font-size: 0.6875rem;
      font-weight: 600;
      line-height: 1.3;
      white-space: nowrap;
      border: 1px solid var(--scion-border, #e2e8f0);
      background: var(--scion-bg-subtle, #f1f5f9);
      color: var(--scion-text-secondary, #475569);
    }

    .contrast-pill--success {
      background: var(--scion-success-bg, #dcfce7);
      color: var(--scion-success-text, #166534);
      border-color: var(--scion-success-border, #86efac);
    }

    .contrast-pill--danger {
      background: var(--scion-error-bg, #fef2f2);
      color: var(--scion-error-text, #991b1b);
      border-color: var(--scion-error-border, #fca5a5);
    }

    .contrast-advisory {
      margin-top: 1rem;
      padding: 0.75rem 1rem;
      border-radius: var(--scion-radius, 0.5rem);
      border: 1px solid var(--scion-warning-border, #fcd34d);
      background: var(--scion-warning-bg, #fffbeb);
      color: var(--scion-warning-text, #92400e);
      font-size: 0.8125rem;
    }

    .contrast-advisory-header {
      display: flex;
      align-items: center;
      gap: 0.5rem;
    }

    .contrast-advisory ul {
      margin: 0.375rem 0 0 1.25rem;
      padding: 0;
      font-size: 0.8125rem;
    }

    /* Sticky save bar */
    .sticky-save-bar {
      position: sticky;
      bottom: 0;
      z-index: 20;
      display: flex;
      align-items: center;
      justify-content: space-between;
      gap: 1rem;
      padding: 0.875rem 1.25rem;
      background: var(--scion-surface-raised, #ffffff);
      border: 1px solid var(--scion-border, #e2e8f0);
      border-radius: var(--scion-radius-lg, 0.75rem);
      box-shadow: var(--scion-shadow-md, 0 4px 12px rgba(0, 0, 0, 0.08));
      flex-wrap: wrap;
    }

    .sticky-save-status {
      font-size: 0.875rem;
      color: var(--scion-text-secondary, #475569);
      display: flex;
      align-items: center;
      gap: 0.5rem;
    }

    .sticky-save-actions {
      display: flex;
      align-items: center;
      gap: 0.5rem;
    }

    .dialog-footer {
      display: flex;
      justify-content: flex-end;
      gap: 0.5rem;
      margin-top: 1rem;
    }

    .badge-subsection {
      margin-top: 1.25rem;
      padding-top: 1.25rem;
      border-top: 1px solid var(--scion-border);
      display: flex;
      flex-direction: column;
      gap: 0.75rem;
    }

    .badge-subsection-header {
      display: flex;
      align-items: center;
      justify-content: space-between;
      gap: 1rem;
      flex-wrap: wrap;
    }

    .badge-subsection-title {
      margin: 0;
      font-size: 0.9375rem;
      font-weight: 600;
      color: var(--scion-text);
    }

    .harness-icons-list {
      display: flex;
      flex-direction: column;
      gap: 0.5rem;
    }

    .harness-icon-row {
      display: flex;
      align-items: center;
      justify-content: space-between;
      gap: 0.75rem;
      padding: 0.625rem 0.75rem;
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius);
      background: var(--scion-bg-subtle);
    }

    .harness-icon-row-main {
      display: flex;
      align-items: center;
      gap: 0.75rem;
      min-width: 0;
    }

    .harness-icon-preview {
      display: block;
      width: 24px;
      height: 24px;
      object-fit: contain;
      flex: none;
      border-radius: var(--scion-radius-sm);
      background: var(--scion-surface);
      border: 1px solid var(--scion-border);
      padding: 2px;
    }

    .harness-icon-meta {
      display: flex;
      flex-direction: column;
      gap: 0.125rem;
      min-width: 0;
    }

    .harness-icon-label {
      font-weight: 500;
      color: var(--scion-text);
    }

    .harness-icon-sub {
      font-size: 0.75rem;
      color: var(--scion-text-muted);
    }

    .harness-icon-dialog-body {
      display: flex;
      flex-direction: column;
      gap: 0.875rem;
    }

    .harness-icon-upload-row {
      display: flex;
      align-items: center;
      gap: 0.75rem;
      flex-wrap: wrap;
    }

    .harness-icon-dialog-preview {
      display: block;
      width: 32px;
      height: 32px;
      object-fit: contain;
      border-radius: var(--scion-radius-sm);
      border: 1px solid var(--scion-border);
      background: var(--scion-surface);
      padding: 2px;
    }

    .reset-btn::part(base) {
      font-size: 0.875rem;
      padding: 0.125rem;
      color: var(--scion-text-muted, #64748b);
    }

    .reset-btn::part(base):hover {
      color: var(--scion-text, #1e293b);
    }

    /* Legacy compatibility / opt-in banner */
    .compat-banner {
      display: flex;
      align-items: flex-start;
      justify-content: space-between;
      gap: 0.875rem;
      flex-wrap: wrap;
      padding: 0.8125rem 0.9375rem;
      border-radius: var(--scion-radius, 0.5rem);
      margin-bottom: 1rem;
      font-size: 0.8125rem;
    }

    .compat-banner--legacy {
      background: var(--scion-warning-bg, #fffbeb);
      border: 1px solid var(--scion-warning-border, #fcd34d);
      color: var(--scion-warning-text, #92400e);
    }

    .compat-banner--adopted {
      background: var(--scion-badge-primary-bg, #dbeafe);
      border: 1px solid var(--scion-border-active, #3b82f6);
      color: var(--scion-badge-primary-text, #1e40af);
    }

    .compat-banner-body {
      flex: 1;
      min-width: 14rem;
    }

    .compat-banner-body strong {
      display: block;
      margin-bottom: 0.1875rem;
    }

    .compat-banner-body p {
      margin: 0;
      font-size: 0.78125rem;
    }

    .compat-actions {
      display: flex;
      align-items: center;
      gap: 0.5rem;
      flex-shrink: 0;
    }

    /* Accent picker + Preset dropdown side-by-side */
    .color-controls-grid {
      display: grid;
      grid-template-columns: minmax(15rem, 19.5rem) minmax(0, 1fr);
      gap: 1rem;
      align-items: start;
      margin-bottom: 1.125rem;
    }

    @media (max-width: 740px) {
      .color-controls-grid {
        grid-template-columns: 1fr;
      }
    }

    .preset-dropdown {
      position: relative;
    }

    .preset-trigger {
      width: 100%;
      min-height: 2.5rem;
      padding: 0.3125rem 0.625rem;
      border: 1px solid var(--scion-border, #e2e8f0);
      border-radius: var(--scion-radius, 0.5rem);
      background: var(--scion-surface, #ffffff);
      color: var(--scion-text, #1e293b);
      display: flex;
      align-items: center;
      justify-content: space-between;
      gap: 0.625rem;
      cursor: pointer;
      text-align: left;
      font-family: inherit;
      font-size: 0.8125rem;
    }

    .preset-trigger:hover:not(:disabled) {
      border-color: var(--scion-border-hover, #cbd5e1);
    }

    .preset-trigger[aria-expanded='true'] {
      border-color: var(--scion-border-active, #3b82f6);
    }

    .preset-trigger:disabled {
      opacity: 0.6;
      cursor: not-allowed;
    }

    .preset-trigger-left {
      display: flex;
      align-items: center;
      gap: 0.5rem;
      min-width: 0;
    }

    .preset-name {
      font-weight: 600;
      white-space: nowrap;
      overflow: hidden;
      text-overflow: ellipsis;
    }

    .preset-hex {
      font-family: var(--scion-font-mono, monospace);
      font-size: 0.71875rem;
      color: var(--scion-text-muted, #64748b);
    }

    .preset-trigger-right {
      display: flex;
      align-items: center;
      gap: 0.5rem;
      flex-shrink: 0;
    }

    .preset-swatches {
      display: inline-flex;
      align-items: center;
      gap: 0.375rem;
    }

    .swatch-mode-group {
      display: inline-flex;
      align-items: center;
      gap: 0.1875rem;
      padding: 0.125rem 0.3125rem;
      border-radius: var(--scion-radius-sm, 0.25rem);
      border: 1px solid var(--scion-border, #e2e8f0);
      background: var(--scion-bg, #f8fafc);
    }

    .swatch-mode-group--dark {
      background: var(--scion-neutral-900, #0f172a);
      border-color: var(--scion-neutral-700, #334155);
    }

    .swatch-mode-tag {
      font-size: 0.5625rem;
      font-weight: 700;
      color: var(--scion-text-muted, #64748b);
      margin-right: 0.0625rem;
    }

    .swatch-mode-group--dark .swatch-mode-tag {
      color: var(--scion-neutral-400, #94a3b8);
    }

    .sw-chip {
      width: 0.75rem;
      height: 0.75rem;
      border-radius: var(--scion-radius-sm, 0.25rem);
      border: 1px solid var(--scion-border, #e2e8f0);
      background: var(--sw-color, var(--scion-primary, #3b82f6));
      flex-shrink: 0;
    }

    .swatch-mode-group--dark .sw-chip {
      border-color: var(--scion-neutral-700, #334155);
    }

    .sw-status-triad {
      display: inline-flex;
      gap: 0.125rem;
      margin-left: 0.125rem;
      padding-left: 0.1875rem;
      border-left: 1px solid var(--scion-border, #e2e8f0);
    }

    .swatch-mode-group--dark .sw-status-triad {
      border-left-color: var(--scion-neutral-700, #334155);
    }

    .sw-dot {
      width: 0.4375rem;
      height: 0.4375rem;
      border-radius: 50%;
      background: var(--sw-color, var(--scion-primary, #3b82f6));
    }

    .preset-menu {
      position: absolute;
      top: calc(100% + 0.25rem);
      left: 0;
      right: 0;
      z-index: 40;
      background: var(--scion-surface, #ffffff);
      border: 1px solid var(--scion-border, #e2e8f0);
      border-radius: var(--scion-radius, 0.5rem);
      box-shadow: var(--scion-shadow-lg, 0 10px 25px rgb(0 0 0 / 0.14));
      padding: 0.25rem;
      max-height: 22.5rem;
      overflow-y: auto;
    }

    .preset-option {
      width: 100%;
      border: none;
      background: transparent;
      padding: 0.5rem 0.625rem;
      border-radius: var(--scion-radius-sm, 0.25rem);
      display: flex;
      align-items: center;
      justify-content: space-between;
      gap: 0.625rem;
      cursor: pointer;
      text-align: left;
      font-family: inherit;
      color: var(--scion-text, #1e293b);
    }

    .preset-option:hover {
      background: var(--scion-bg-subtle, #f1f5f9);
    }

    .preset-option.selected {
      background: var(--scion-primary-tint, #eff6ff);
    }

    .preset-option-meta {
      display: flex;
      flex-direction: column;
      min-width: 0;
    }

    .preset-option-title {
      font-size: 0.8125rem;
      font-weight: 600;
      display: flex;
      align-items: center;
      gap: 0.375rem;
    }

    .preset-option-desc {
      font-size: 0.6875rem;
      color: var(--scion-text-muted, #64748b);
    }

    .undo-notice {
      margin-top: 0.5rem;
      padding: 0.5rem 0.75rem;
      border-radius: var(--scion-radius-sm, 0.25rem);
      background: var(--scion-bg-subtle, #f1f5f9);
      border: 1px solid var(--scion-border, #e2e8f0);
      font-size: 0.75rem;
      color: var(--scion-text-secondary, #475569);
      display: flex;
      align-items: center;
      justify-content: space-between;
      gap: 0.625rem;
    }

    /* Multi-scale derived strip */
    .multi-ramp-rows {
      display: flex;
      flex-direction: column;
      gap: 0.375rem;
    }

    .multi-ramp-row {
      display: grid;
      grid-template-columns: 4.5rem minmax(0, 1fr);
      align-items: center;
      gap: 0.625rem;
    }

    .multi-ramp-label {
      font-size: 0.71875rem;
      font-weight: 600;
      color: var(--scion-text-secondary, #475569);
      text-transform: capitalize;
    }

    .multi-ramp-cells {
      display: grid;
      grid-template-columns: repeat(11, minmax(0, 1fr));
      gap: 0.1875rem;
    }

    .multi-ramp-cell {
      height: 1.25rem;
      border-radius: var(--scion-radius-sm, 0.25rem);
      border: 1px solid var(--scion-border, #e2e8f0);
      background: var(--swatch-color, var(--scion-primary, #3b82f6));
    }

    .multi-ramp-axis {
      display: grid;
      grid-template-columns: 4.5rem minmax(0, 1fr);
      gap: 0.625rem;
      margin-top: 0.25rem;
    }

    .multi-ramp-axis-labels {
      display: grid;
      grid-template-columns: repeat(11, minmax(0, 1fr));
      gap: 0.1875rem;
      text-align: center;
      font-size: 0.625rem;
      font-family: var(--scion-font-mono, monospace);
      color: var(--scion-text-muted, #64748b);
    }

    .mode-pill {
      display: inline-flex;
      align-items: center;
      padding: 0.125rem 0.5rem;
      border-radius: 9999px;
      font-size: 0.6875rem;
      font-weight: 600;
      background: var(--scion-bg-subtle, #f1f5f9);
      color: var(--scion-text-secondary, #475569);
      border: 1px solid var(--scion-border, #e2e8f0);
    }

    .mode-pill--derived {
      background: var(--scion-badge-primary-bg, #dbeafe);
      color: var(--scion-badge-primary-text, #1e40af);
    }

    .mode-pill--legacy {
      background: var(--scion-warning-bg, #fffbeb);
      color: var(--scion-warning-text, #92400e);
      border-color: var(--scion-warning-border, #fcd34d);
    }

    .avatar-packs-panel {
      margin-top: 1.25rem;
      padding-top: 1.25rem;
      border-top: 1px solid var(--scion-border);
      display: flex;
      flex-direction: column;
      gap: 1rem;
    }

    .avatar-packs-heading {
      margin: 0;
      font-size: 0.9375rem;
      font-weight: 600;
      color: var(--scion-text);
    }

    .avatar-packs-list {
      display: flex;
      flex-direction: column;
      gap: 0.5rem;
    }

    .avatar-pack-row {
      display: flex;
      align-items: center;
      justify-content: space-between;
      gap: 0.75rem;
      padding: 0.625rem 0.75rem;
      background: var(--scion-surface);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius);
      flex-wrap: wrap;
    }

    .avatar-pack-info {
      display: flex;
      flex-direction: column;
      gap: 0.125rem;
      min-width: 0;
    }

    .avatar-pack-title {
      font-weight: 600;
      font-size: 0.875rem;
      color: var(--scion-text);
    }

    .avatar-pack-meta {
      font-size: 0.75rem;
      color: var(--scion-text-muted);
    }

    .avatar-pack-actions {
      display: flex;
      align-items: center;
      gap: 0.5rem;
    }

    .avatar-pack-import {
      display: flex;
      flex-direction: column;
      gap: 0.625rem;
      padding: 0.875rem;
      background: var(--scion-bg-subtle);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius);
    }

    .avatar-pack-preview-grid {
      display: flex;
      flex-wrap: wrap;
      gap: 0.625rem;
      padding: 0.5rem 0;
    }

    .avatar-pack-preview-card {
      display: flex;
      flex-direction: column;
      align-items: center;
      gap: 0.25rem;
      padding: 0.5rem;
      background: var(--scion-surface);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius);
      font-size: 0.75rem;
      color: var(--scion-text-secondary);
    }

    .avatar-pack-preview-dialog {
      --width: min(46rem, 92vw);
    }

    .avatar-pack-sheet-meta {
      display: flex;
      align-items: center;
      gap: 0.5rem;
      flex-wrap: wrap;
      font-size: 0.8125rem;
      color: var(--scion-text-muted);
      margin-bottom: 0.75rem;
    }

    .avatar-pack-sheet-description {
      margin: 0 0 0.875rem 0;
      font-size: 0.8125rem;
      color: var(--scion-text-secondary);
    }

    .avatar-pack-sheet-grid {
      display: grid;
      grid-template-columns: repeat(auto-fill, minmax(6.5rem, 1fr));
      gap: 0.75rem;
      max-height: 60vh;
      overflow-y: auto;
      padding: 0.25rem;
    }

    .avatar-pack-sheet-card {
      display: flex;
      flex-direction: column;
      align-items: center;
      gap: 0.25rem;
      padding: 0.625rem 0.5rem;
      background: var(--scion-bg-subtle);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius);
      text-align: center;
    }

    .avatar-pack-sheet-name {
      font-size: 0.75rem;
      font-weight: 600;
      color: var(--scion-text);
      line-height: 1.25;
      word-break: break-word;
    }

    .avatar-pack-sheet-palette {
      font-size: 0.6875rem;
      color: var(--scion-text-muted);
      line-height: 1.2;
    }

    .avatar-pack-sheet-status {
      display: flex;
      align-items: center;
      justify-content: center;
      gap: 0.625rem;
      padding: 2.5rem 1rem;
      color: var(--scion-text-muted);
      font-size: 0.875rem;
    }

    .avatar-pack-sheet-empty {
      padding: 2rem 1rem;
      text-align: center;
      color: var(--scion-text-muted);
      font-size: 0.875rem;
      background: var(--scion-bg-subtle);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius);
    }

    .avatar-pack-sheet-footer {
      display: flex;
      align-items: center;
      justify-content: space-between;
      gap: 0.75rem;
      width: 100%;
      flex-wrap: wrap;
    }

    .avatar-pack-sheet-footer-actions {
      display: flex;
      align-items: center;
      gap: 0.5rem;
      margin-left: auto;
    }
  `;

  // --- Lifecycle ---

  override connectedCallback(): void {
    super.connectedCallback();
    void this.initialize();
    void this.loadPackageHarnessDefaults();
  }

  override disconnectedCallback(): void {
    super.disconnectedCallback();
    this.detachPresetListeners();
    if (this.successMessageTimer !== null) {
      clearTimeout(this.successMessageTimer);
      this.successMessageTimer = null;
    }
  }

  private async initialize(): Promise<void> {
    await Promise.all([this.loadPermissions(), this.loadData(true), this.loadAvatarPacks()]);
  }

  private async loadAvatarPacks(): Promise<void> {
    try {
      const res = await apiFetch('/api/v1/admin/avatar-packs');
      if (!res.ok) return;
      const data = (await res.json()) as { packs?: InstalledAvatarPack[] };
      this.installedAvatarPacks = Array.isArray(data.packs) ? data.packs : [];
    } catch {
      // Non-fatal: built-in Pocket Bots remains selectable.
    }
  }

  private async handleStageAvatarPack(): Promise<void> {
    const raw = this.packImportJson.trim();
    if (!raw) {
      this.packError = 'Paste or upload a versioned avatar pack manifest JSON first.';
      return;
    }
    this.packBusy = true;
    this.packError = null;
    this.packMessage = null;
    this.packStageResult = null;
    try {
      const res = await apiFetch('/api/v1/admin/avatar-packs/stage', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: raw,
      });
      const data = (await res.json()) as AvatarPackStageResult;
      this.packStageResult = data;
      if (!res.ok || !data.valid) {
        const first = data.errors?.[0];
        this.packError = first
          ? `Validation failed (${first.path}): ${first.message}`
          : 'Avatar pack validation failed.';
      }
    } catch {
      this.packError = 'Failed to stage avatar pack.';
    } finally {
      this.packBusy = false;
    }
  }

  private async handleInstallStagedPack(): Promise<void> {
    const stageId = this.packStageResult?.stageId;
    if (!stageId) return;
    this.packBusy = true;
    this.packError = null;
    this.packMessage = null;
    try {
      const res = await apiFetch('/api/v1/admin/avatar-packs/install', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ stageId }),
      });
      if (!res.ok) {
        this.packError = await extractApiError(res, 'Failed to install avatar pack');
        return;
      }
      const data = (await res.json()) as { idempotent?: boolean; pack?: InstalledAvatarPack };
      this.packMessage = data.idempotent
        ? `Pack ${data.pack?.packId ?? ''}@${data.pack?.contentVersion ?? ''} was already installed (identical content).`
        : `Installed pack ${data.pack?.displayName ?? ''} (${data.pack?.packId ?? ''}@${data.pack?.contentVersion ?? ''}).`;
      this.packStageResult = null;
      this.packImportJson = '';
      await Promise.all([this.loadAvatarPacks(), refreshAvatarCatalog()]);
    } catch {
      this.packError = 'Failed to install avatar pack.';
    } finally {
      this.packBusy = false;
    }
  }

  private async handleDeleteAvatarPack(packId: string, version: string): Promise<void> {
    this.packBusy = true;
    this.packError = null;
    this.packMessage = null;
    try {
      const res = await apiFetch(
        `/api/v1/admin/avatar-packs/${encodeURIComponent(packId)}?version=${encodeURIComponent(version)}`,
        { method: 'DELETE' }
      );
      if (!res.ok) {
        this.packError = await extractApiError(res, 'Failed to delete avatar pack');
        return;
      }
      this.packMessage = `Removed ${packId}@${version}. Existing assignments are preserved and fall back gracefully.`;
      await Promise.all([this.loadAvatarPacks(), refreshAvatarCatalog()]);
    } catch {
      this.packError = 'Failed to delete avatar pack.';
    } finally {
      this.packBusy = false;
    }
  }

  private async handleAvatarPackFileSelect(e: Event): Promise<void> {
    const input = e.target as HTMLInputElement;
    const file = input.files?.[0];
    if (!file) return;
    this.packImportJson = await file.text();
    input.value = '';
    await this.handleStageAvatarPack();
  }

  private async handleOpenPackPreview(pack: InstalledAvatarPack): Promise<void> {
    const seq = ++this.previewPackRequestSeq;
    this.previewPack = pack;
    this.previewPackCompiled = null;
    this.previewPackManifest = null;
    this.previewPackError = null;
    this.previewPackFinishes = {};

    if (!pack.manifest && pack.bodies.length === 0) {
      this.previewPackLoading = false;
      return;
    }

    if (pack.manifest) {
      const compiled = compileAvatarPackManifest(pack.manifest, pack.builtin);
      if (compiled) {
        this.previewPackCompiled = compiled;
        this.previewPackManifest = pack.manifest;
        this.previewPackFinishes = assignVariedPackPalettes(compiled.bodyIds, compiled.paletteIds);
        this.previewPackLoading = false;
        return;
      }
    }

    const cached = getCompiledAvatarPack(pack.packId, pack.contentVersion);
    if (cached && cached.contentVersion === pack.contentVersion) {
      this.previewPackCompiled = cached;
      this.previewPackFinishes = assignVariedPackPalettes(cached.bodyIds, cached.paletteIds);
      this.previewPackLoading = false;
      return;
    }

    this.previewPackLoading = true;
    try {
      await ensureAvatarCatalogLoaded();
      if (seq !== this.previewPackRequestSeq) return;

      const hydrated = getCompiledAvatarPack(pack.packId, pack.contentVersion);
      if (hydrated && hydrated.contentVersion === pack.contentVersion) {
        this.previewPackCompiled = hydrated;
        this.previewPackFinishes = assignVariedPackPalettes(hydrated.bodyIds, hydrated.paletteIds);
        return;
      }

      const res = await apiFetch(
        `/api/v1/avatars/packs/${encodeURIComponent(pack.packId)}/export?version=${encodeURIComponent(pack.contentVersion)}`
      );
      if (seq !== this.previewPackRequestSeq) return;
      if (!res.ok) {
        this.previewPackError = await extractApiError(res, 'Failed to load avatar pack preview');
        return;
      }
      const manifest = (await res.json()) as AvatarPackManifest;
      if (seq !== this.previewPackRequestSeq) return;
      if (!Array.isArray(manifest.bodies) || manifest.bodies.length === 0) {
        return;
      }
      const compiled = compileAvatarPackManifest(manifest, pack.builtin);
      if (!compiled) {
        this.previewPackError = 'Avatar pack manifest could not be rendered.';
        return;
      }
      this.previewPackCompiled = compiled;
      this.previewPackManifest = manifest;
      this.previewPackFinishes = assignVariedPackPalettes(compiled.bodyIds, compiled.paletteIds);
    } catch {
      if (seq === this.previewPackRequestSeq) {
        this.previewPackError = 'Failed to load avatar pack preview.';
      }
    } finally {
      if (seq === this.previewPackRequestSeq) {
        this.previewPackLoading = false;
      }
    }
  }

  private handleShufflePackPreviewColors(): void {
    const compiled = this.previewPackCompiled;
    if (!compiled || compiled.bodyIds.length === 0 || compiled.paletteIds.length <= 1) {
      return;
    }
    this.previewPackFinishes = assignVariedPackPalettes(compiled.bodyIds, compiled.paletteIds);
  }

  private handleClosePackPreview(): void {
    this.previewPackRequestSeq++;
    this.previewPack = null;
    this.previewPackCompiled = null;
    this.previewPackManifest = null;
    this.previewPackLoading = false;
    this.previewPackError = null;
    this.previewPackFinishes = {};
  }

  private async loadPermissions(): Promise<void> {
    const status = await loadAdminStatus(stateManager.getCurrentUserId());
    this.canEdit = hasAnyPermission(status, ['hub.config.update']);
    this.permissionsLoaded = true;
  }

  // --- Schema & Error Classification ---

  private sectionKoanfPaths(): Promise<Record<string, string[]> | undefined> {
    this.sectionKoanfPathsPromise ??= (async () => {
      try {
        const res = await apiFetch('/api/v1/admin/server-config/schema');
        return res.ok ? sectionPathsFromSchema(await res.json()) : undefined;
      } catch {
        return undefined;
      }
    })();
    return this.sectionKoanfPathsPromise;
  }

  private async classifySaveError(res: Response): Promise<SettingsSaveError> {
    let body: unknown;
    try {
      body = await res.json();
    } catch {
      body = undefined;
    }
    const ctx = { defaultSection: 'branding' };
    const err = classifySettingsError(res.status, body, ctx);
    if (err.kind !== 'validation') return err;
    const sectionKoanfPaths = await this.sectionKoanfPaths();
    return classifySettingsError(res.status, body, { ...ctx, sectionKoanfPaths });
  }

  // --- Data Loading ---

  private async loadData(showSpinner = true): Promise<void> {
    if (showSpinner) {
      this.loading = true;
    }
    this.error = null;
    try {
      const res = await apiFetch('/api/v1/admin/server-config');
      if (!res.ok) {
        this.error = await extractApiError(res, 'Failed to load branding configuration');
        return;
      }
      const data = (await res.json()) as ServerConfigBrandingResponse;
      const rawBranding = data.server?.hub?.branding ?? null;
      const loaded = brandingFromConfig(rawBranding);
      this.baseline = cloneBrandingFormState(loaded);
      this.draft = cloneBrandingFormState(loaded);
      this.autoOpenErrorScales = new Set();
      this.setPresetMenuOpen(false);
      this.presetUndoBackup = null;
      this.preAdoptAccent = null;
      this.customFontMode = !isCuratedOrBuiltinFont(loaded.font_sans);

      this.settingsTier = data.settings_tier;
      this.sectionMetadata = data.section_metadata?.branding ?? null;
      this.brandingRevision =
        data.settings_tier === 'db'
          ? (revisionsFromMetadata(data.section_metadata).branding ?? 0)
          : null;
      this.slotUploadErrors = {};
    } catch {
      this.error = 'Failed to connect to server';
    } finally {
      this.loading = false;
    }
  }

  private fieldErrors(relPath: string): string[] {
    if (this.saveError?.kind !== 'validation') return [];
    return fieldErrorMessages(this.saveError.fieldErrors, `${BRANDING_KOANF_PREFIX}.${relPath}`);
  }

  // --- Client-Side Validation ---

  private clientFieldErrors(lockedSet: ReadonlySet<string>): Record<string, string> {
    const errs: Record<string, string> = {};
    const isLocked = (relPath: string): boolean => isPaletteRelPathLocked(lockedSet, relPath);

    if (this.customFontMode && this.draft.font_sans.trim() === '' && !isLocked('font_sans')) {
      errs.font_sans = 'Enter a Google Fonts family name or select a preset.';
    } else {
      const fontErr = validateFontSansInput(this.draft.font_sans);
      if (fontErr && !isLocked('font_sans')) errs.font_sans = fontErr;
    }

    const accentErr = validateAccentColorInput(this.draft.accent_color);
    if (accentErr && !isLocked('accent_color')) errs.accent_color = accentErr;

    for (const slot of ASSET_SLOTS) {
      if (isLocked(slot.key)) continue;
      const val = getSlotValue(this.draft, slot);
      const urlErr = validateAssetUrlInput(val);
      if (urlErr) errs[slot.key] = urlErr;
    }

    if (totalDataUriBytes(this.draft) > MAX_BRAND_TOTAL_BYTES) {
      errs._totalBytes = 'Total embedded asset size exceeds the 512 KiB limit.';
    }

    for (const mode of ['light', 'dark'] as const) {
      for (const key of SEMANTIC_KEYS) {
        const relPath = `palette.${mode}.${key}`;
        if (isLocked(relPath)) continue;
        const val = this.draft.palette[mode][key];
        const hexErr = validateAccentColorInput(val);
        if (hexErr) errs[relPath] = hexErr;
      }
    }

    for (const scale of SCALE_NAMES) {
      for (const step of SCALE_STEPS) {
        const relPath = `palette.${scale}.${step}`;
        if (isLocked(relPath)) continue;
        const val = this.draft.palette[scale][step];
        const hexErr = validateAccentColorInput(val);
        if (hexErr) errs[relPath] = hexErr;
      }
    }

    return errs;
  }

  private paletteServerErrors(): Record<string, string[]> {
    const out: Record<string, string[]> = {};
    if (this.saveError?.kind !== 'validation') return out;
    const prefix = `${BRANDING_KOANF_PREFIX}.`;
    for (const entry of this.saveError.fieldErrors) {
      const rawKey = entry.key ?? entry.path;
      if (!rawKey || !entry.message) continue;
      const rel = rawKey.startsWith(prefix) ? rawKey.slice(prefix.length) : rawKey;
      if (rel === 'palette' || rel.startsWith('palette.')) {
        if (!out[rel]) out[rel] = [];
        out[rel].push(entry.message);
      }
    }
    return out;
  }

  // --- Save / Discard / Reset ---

  private showSuccess(message: string): void {
    this.successMessage = message;
    if (this.successMessageTimer !== null) {
      clearTimeout(this.successMessageTimer);
    }
    this.successMessageTimer = setTimeout(() => {
      this.successMessage = null;
      this.successMessageTimer = null;
    }, 4000);
  }

  private handleDiscard(): void {
    this.draft = cloneBrandingFormState(this.baseline);
    this.customFontMode = !isCuratedOrBuiltinFont(this.baseline.font_sans);
    this.saveError = null;
    this.error = null;
    this.slotUploadErrors = {};
    this.autoOpenErrorScales = new Set();
    this.setPresetMenuOpen(false);
    this.presetUndoBackup = null;
    this.preAdoptAccent = null;
  }

  private async handleSave(): Promise<void> {
    if (!this.canEdit || this.saving) return;
    this.error = null;
    this.saveError = null;
    this.successMessage = null;
    this.autoOpenErrorScales = new Set();

    const lockedSet = new Set<string>();
    const clientErrs = this.clientFieldErrors(lockedSet);
    if (Object.keys(clientErrs).length > 0) {
      return;
    }

    const diff = buildBrandingDiff(this.draft, this.baseline, lockedSet);
    if (Object.keys(diff).length === 0) {
      this.showSuccess('No changes to save');
      return;
    }

    this.saving = true;
    try {
      const body: Record<string, unknown> = {
        server: { hub: { branding: diff } },
      };
      if (this.brandingRevision !== null) {
        body.expected_revisions = { branding: this.brandingRevision };
      }

      const res = await apiFetch('/api/v1/admin/server-config', {
        method: 'PUT',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(body),
      });

      if (!res.ok) {
        const err = await this.classifySaveError(res);
        if (err.kind === 'generic') {
          this.error = genericSaveErrorText(err, 'Failed to save branding settings');
        } else {
          this.saveError = err;
          if (err.kind === 'validation') {
            this.autoExpandPaletteErrors(err.fieldErrors);
          }
        }
        return;
      }

      invalidatePublicSettings();
      await getPublicSettings();
      await this.loadData(false);
      this.syncLiveHarnessIcons();
      this.showSuccess('Branding settings saved and applied live');
    } catch {
      this.error = 'Failed to connect to server';
    } finally {
      this.saving = false;
    }
  }

  private autoExpandPaletteErrors(fieldErrors: readonly SettingsFieldError[]): void {
    const prefix = `${BRANDING_KOANF_PREFIX}.`;
    const scaleSet = new Set<ScaleName>();
    let hasPaletteErr = false;
    for (const entry of fieldErrors) {
      const rawKey = entry.key ?? entry.path;
      if (!rawKey) continue;
      const rel = rawKey.startsWith(prefix) ? rawKey.slice(prefix.length) : rawKey;
      if (rel === 'palette' || rel.startsWith('palette.')) {
        hasPaletteErr = true;
        const parts = rel.split('.');
        if (parts.length >= 2 && (SCALE_NAMES as readonly string[]).includes(parts[1])) {
          scaleSet.add(parts[1] as ScaleName);
        }
      }
    }
    if (hasPaletteErr) {
      this.advancedPaletteOpen = true;
      this.autoOpenErrorScales = scaleSet;
    }
  }

  private canResetAll(): boolean {
    if (!this.canEdit || this.resetting || this.saving) return false;
    if (this.settingsTier === 'db') {
      return this.sectionMetadata?.origin === 'managed';
    }
    return hasAnyConfiguredBranding(this.baseline, hasPaletteFormOverrides(this.baseline.palette));
  }

  private async handleConfirmResetAll(): Promise<void> {
    if (!this.canEdit || this.resetting) return;
    this.resetting = true;
    this.error = null;
    this.resetError = null;
    this.saveError = null;
    this.successMessage = null;

    try {
      let res: Response;
      if (this.settingsTier === 'file') {
        const clearPayload = buildFileModeResetPayload(
          new Set<string>(),
          hasPaletteFormOverrides(this.baseline.palette)
        );
        res = await apiFetch('/api/v1/admin/server-config', {
          method: 'PUT',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({ server: { hub: { branding: clearPayload } } }),
        });
      } else {
        res = await apiFetch('/api/v1/admin/server-config/sections/branding', {
          method: 'DELETE',
        });
      }

      if (!res.ok) {
        this.resetError = await extractApiError(res, 'Failed to reset branding settings');
        return;
      }

      this.resetDialogOpen = false;
      this.resetError = null;
      invalidatePublicSettings();
      await getPublicSettings();
      await this.loadData(false);
      this.syncLiveHarnessIcons();
      this.showSuccess('Appearance reset to defaults');
    } catch {
      this.resetError = 'Failed to connect to server';
    } finally {
      this.resetting = false;
    }
  }

  // --- Field Mutations ---

  private updateField<K extends keyof BrandingFormState>(
    key: K,
    value: BrandingFormState[K]
  ): void {
    this.draft = { ...this.draft, [key]: value };
  }

  private updateSlot(slot: AssetSlotDef, value: string): void {
    this.draft = setSlotValue(this.draft, slot, value);
    if (this.slotUploadErrors[slot.key]) {
      const next = { ...this.slotUploadErrors };
      delete next[slot.key];
      this.slotUploadErrors = next;
    }
  }

  private handleFontSelectChange(value: string): void {
    if (value === CUSTOM_FONT_SENTINEL) {
      this.customFontMode = true;
      if (isCuratedOrBuiltinFont(this.draft.font_sans)) {
        this.updateField('font_sans', '');
      }
    } else {
      this.customFontMode = false;
      this.updateField('font_sans', value || 'default');
    }
  }

  private triggerFilePicker(slotKey: string): void {
    const input = this.shadowRoot?.querySelector<HTMLInputElement>(
      `input[type="file"][data-slot="${slotKey}"]`
    );
    if (input) {
      input.value = '';
      input.click();
    }
  }

  private async handleFileSelected(slot: AssetSlotDef, e: Event): Promise<void> {
    const input = e.target as HTMLInputElement;
    const file = input.files?.[0];
    if (!file) return;

    const currentSlotInfo = parseDataUriInfo(getSlotValue(this.draft, slot));
    const otherBytes = totalDataUriBytes(this.draft) - (currentSlotInfo?.decodedBytes ?? 0);
    const validationErr = validateAssetFile(file, slot, otherBytes);
    if (validationErr) {
      this.slotUploadErrors = { ...this.slotUploadErrors, [slot.key]: validationErr };
      return;
    }

    const nextErrs = { ...this.slotUploadErrors };
    delete nextErrs[slot.key];
    this.slotUploadErrors = nextErrs;
    this.slotUploading = { ...this.slotUploading, [slot.key]: true };

    try {
      const formData = new FormData();
      formData.append('slot', slot.slotName);
      const declaredMime = resolveUploadMime(file.name, file.type, slot);
      if (declaredMime) {
        formData.append('declared_mime', declaredMime);
      }
      formData.append('file', file, file.name);

      const res = await apiFetch('/api/v1/admin/branding/normalize-asset', {
        method: 'POST',
        body: formData,
      });
      const payload = (await res.json().catch(() => ({}))) as NormalizeAssetApiResponse;
      if (!res.ok) {
        const msg =
          payload.error?.message || `Failed to normalise uploaded image (HTTP ${res.status}).`;
        this.slotUploadErrors = { ...this.slotUploadErrors, [slot.key]: msg };
        return;
      }
      const dataUrl = payload.dataUrl ?? '';
      const storedBytes = payload.bytes ?? parseDataUriInfo(dataUrl)?.decodedBytes ?? 0;
      if (!dataUrl) {
        this.slotUploadErrors = {
          ...this.slotUploadErrors,
          [slot.key]: 'Hub returned an empty normalised image.',
        };
        return;
      }
      if (otherBytes + storedBytes > MAX_BRAND_TOTAL_BYTES) {
        const remaining = Math.max(0, MAX_BRAND_TOTAL_BYTES - otherBytes);
        this.slotUploadErrors = {
          ...this.slotUploadErrors,
          [slot.key]: `Normalised asset (${formatKiB(storedBytes)}) exceeds the 512 KiB total embedded asset budget (${formatKiB(remaining)} remaining).`,
        };
        return;
      }
      this.updateSlot(slot, dataUrl);
    } catch {
      this.slotUploadErrors = {
        ...this.slotUploadErrors,
        [slot.key]: 'Failed to upload image for normalisation.',
      };
    } finally {
      const nextUploading = { ...this.slotUploading };
      delete nextUploading[slot.key];
      this.slotUploading = nextUploading;
    }
  }

  private async loadPackageHarnessDefaults(): Promise<void> {
    try {
      const col = await fetchHarnessIconsCollection();
      if (col) {
        this.packageHarnessDefaults = col.packageDefaults ?? {};
      }
    } catch {
      // Keep empty package defaults on error.
    }
  }

  private syncLiveHarnessIcons(): void {
    const next: Record<string, string> = {};
    for (const k of Object.keys(this.packageHarnessDefaults)) {
      if (
        isValidBrandHarnessKey(k) &&
        Object.prototype.hasOwnProperty.call(this.packageHarnessDefaults, k)
      ) {
        const u = this.packageHarnessDefaults[k]?.url;
        if (isSafeHarnessIconUrl(u)) {
          next[k] = u;
        }
      }
    }
    for (const k of Object.keys(this.baseline.harness_icons)) {
      if (isValidBrandHarnessKey(k)) {
        next[k] = `/brand/harness/${k}`;
      }
    }
    setCustomHarnessIcons(Object.keys(next).length > 0 ? next : null);
    void fetchHarnessIconsCollection()
      .then((col) => {
        if (!col) return;
        this.packageHarnessDefaults = col.packageDefaults ?? {};
        const merged = buildLiveHarnessIconsMap(col);
        setCustomHarnessIcons(Object.keys(merged).length > 0 ? merged : null);
      })
      .catch(() => {
        // Keep optimistic live map on error.
      });
  }

  private openHarnessIconDialog(preselectKey?: string): void {
    const normalizedPreselect = (preselectKey ?? '').trim().toLowerCase();
    if (normalizedPreselect && isValidBrandHarnessKey(normalizedPreselect)) {
      if (this.availableHarnessNames.includes(normalizedPreselect)) {
        this.harnessIconDialogSelection = normalizedPreselect;
        this.harnessIconDialogCustomKey = '';
      } else {
        this.harnessIconDialogSelection = CUSTOM_FONT_SENTINEL;
        this.harnessIconDialogCustomKey = normalizedPreselect;
      }
    } else {
      this.harnessIconDialogSelection = '';
      this.harnessIconDialogCustomKey = '';
    }
    this.harnessIconDialogDataUrl = '';
    this.harnessIconDialogBytes = 0;
    this.harnessIconDialogUploading = false;
    this.harnessIconDialogError = null;
    this.harnessIconDialogOpen = true;
    if (!this.harnessNamesLoaded) {
      this.harnessNamesLoaded = true;
      void this.loadAvailableHarnessNames();
    }
  }

  private closeHarnessIconDialog(): void {
    this.harnessIconDialogOpen = false;
    this.harnessIconDialogError = null;
  }

  private async loadAvailableHarnessNames(): Promise<void> {
    try {
      const res = await apiFetch('/api/v1/harness-configs', { authErrors: 'caller' });
      if (!res.ok) return;
      const body = (await res.json().catch(() => null)) as {
        harnessConfigs?: Array<{ harness?: string; name?: string }>;
      } | null;
      const items = body?.harnessConfigs;
      if (!Array.isArray(items) || items.length === 0) return;
      const seen = new Set<string>(KNOWN_HARNESS_NAMES);
      const merged: string[] = [...KNOWN_HARNESS_NAMES];
      for (const item of items) {
        const candidate = (item.harness || '').trim().toLowerCase();
        if (candidate && isValidBrandHarnessKey(candidate) && !seen.has(candidate)) {
          seen.add(candidate);
          merged.push(candidate);
        }
      }
      this.availableHarnessNames = merged;
    } catch {
      // Keep fallback KNOWN_HARNESS_NAMES on error.
    }
  }

  private effectiveHarnessIconKey(): string {
    if (this.harnessIconDialogSelection === CUSTOM_FONT_SENTINEL) {
      return this.harnessIconDialogCustomKey.trim().toLowerCase();
    }
    return this.harnessIconDialogSelection.trim().toLowerCase();
  }

  private async handleHarnessIconFileSelected(e: Event): Promise<void> {
    const input = e.target as HTMLInputElement;
    const file = input.files?.[0];
    if (!file) return;

    const validationErr = validateAssetFile(file, HARNESS_ICON_SLOT_DEF);
    if (validationErr) {
      this.harnessIconDialogError = validationErr;
      return;
    }

    this.harnessIconDialogError = null;
    this.harnessIconDialogUploading = true;

    try {
      const formData = new FormData();
      formData.append('slot', HARNESS_ICON_SLOT_DEF.slotName);
      const declaredMime = resolveUploadMime(file.name, file.type, HARNESS_ICON_SLOT_DEF);
      if (declaredMime) {
        formData.append('declared_mime', declaredMime);
      }
      formData.append('file', file, file.name);

      const res = await apiFetch('/api/v1/admin/branding/normalize-asset', {
        method: 'POST',
        body: formData,
      });
      const payload = (await res.json().catch(() => ({}))) as NormalizeAssetApiResponse;
      if (!res.ok) {
        this.harnessIconDialogError =
          payload.error?.message || `Failed to normalise uploaded image (HTTP ${res.status}).`;
        return;
      }
      const dataUrl = payload.dataUrl ?? '';
      const storedBytes = payload.bytes ?? parseDataUriInfo(dataUrl)?.decodedBytes ?? 0;
      if (!dataUrl) {
        this.harnessIconDialogError = 'Hub returned an empty normalised image.';
        return;
      }
      const key = this.effectiveHarnessIconKey();
      const existingDataUrl =
        key && Object.prototype.hasOwnProperty.call(this.draft.harness_icons, key)
          ? this.draft.harness_icons[key]
          : undefined;
      const existingBytes = existingDataUrl
        ? (parseDataUriInfo(existingDataUrl)?.decodedBytes ?? 0)
        : 0;
      const otherBytes = totalDataUriBytes(this.draft) - existingBytes;
      if (otherBytes + storedBytes > MAX_BRAND_TOTAL_BYTES) {
        const remaining = Math.max(0, MAX_BRAND_TOTAL_BYTES - otherBytes);
        this.harnessIconDialogError = `Normalised asset (${formatKiB(storedBytes)}) exceeds the 512 KiB total embedded asset budget (${formatKiB(remaining)} remaining).`;
        return;
      }
      this.harnessIconDialogDataUrl = dataUrl;
      this.harnessIconDialogBytes = storedBytes;
    } catch {
      this.harnessIconDialogError = 'Failed to upload image for normalisation.';
    } finally {
      this.harnessIconDialogUploading = false;
      input.value = '';
    }
  }

  private handleConfirmAddHarnessIcon(): void {
    const key = this.effectiveHarnessIconKey();
    if (!isValidBrandHarnessKey(key)) {
      this.harnessIconDialogError =
        'Harness identifier must be 1–64 lowercase letters, digits, hyphens, or underscores starting with a letter or digit.';
      return;
    }
    if (!this.harnessIconDialogDataUrl) {
      this.harnessIconDialogError = 'Upload an image before adding.';
      return;
    }
    const existingKeys = Object.keys(this.draft.harness_icons);
    const hasExisting = Object.prototype.hasOwnProperty.call(this.draft.harness_icons, key);
    if (!hasExisting && existingKeys.length >= MAX_BRAND_HARNESS_ICONS) {
      this.harnessIconDialogError = `Cannot exceed ${MAX_BRAND_HARNESS_ICONS} custom harness icons.`;
      return;
    }
    const existingBytes = hasExisting
      ? (parseDataUriInfo(this.draft.harness_icons[key])?.decodedBytes ?? 0)
      : 0;
    const newBytes =
      this.harnessIconDialogBytes ||
      (parseDataUriInfo(this.harnessIconDialogDataUrl)?.decodedBytes ?? 0);
    const otherBytes = totalDataUriBytes(this.draft) - existingBytes;
    if (otherBytes + newBytes > MAX_BRAND_TOTAL_BYTES) {
      const remaining = Math.max(0, MAX_BRAND_TOTAL_BYTES - otherBytes);
      this.harnessIconDialogError = `Adding this icon (${formatKiB(newBytes)}) exceeds the 512 KiB total embedded asset budget (${formatKiB(remaining)} remaining).`;
      return;
    }

    this.draft = {
      ...this.draft,
      harness_icons: {
        ...this.draft.harness_icons,
        [key]: this.harnessIconDialogDataUrl,
      },
    };
    this.saveError = null;
    this.closeHarnessIconDialog();
  }

  private removeHarnessIcon(key: string): void {
    if (!Object.prototype.hasOwnProperty.call(this.draft.harness_icons, key)) return;
    const next = { ...this.draft.harness_icons };
    delete next[key];
    this.draft = { ...this.draft, harness_icons: next };
    this.saveError = null;
  }

  private async handleSwitchToUrl(slot: AssetSlotDef): Promise<void> {
    this.updateSlot(slot, '');
    await this.updateComplete;
    const input = this.shadowRoot?.querySelector<HTMLElement>(`sl-input[data-field="${slot.key}"]`);
    input?.focus();
  }

  private updatePaletteSemantic(
    mode: 'light' | 'dark',
    key: SemanticTokenKey,
    value: string
  ): void {
    this.draft = {
      ...this.draft,
      palette: {
        ...this.draft.palette,
        [mode]: {
          ...this.draft.palette[mode],
          [key]: value,
        },
      },
    };
    this.presetUndoBackup = null;
  }

  private updatePaletteScaleStep(scale: ScaleName, step: ScaleStep, value: string): void {
    this.draft = {
      ...this.draft,
      palette: {
        ...this.draft.palette,
        [scale]: {
          ...this.draft.palette[scale],
          [step]: value,
        },
      },
    };
    this.presetUndoBackup = null;
  }

  private clearPaletteScale(scale: ScaleName): void {
    this.draft = {
      ...this.draft,
      palette: {
        ...this.draft.palette,
        [scale]: defaultScaleStepFormMap(),
      },
    };
    this.presetUndoBackup = null;
  }

  private clearAllPaletteOverrides(): void {
    this.draft = {
      ...this.draft,
      palette: defaultPaletteFormState(),
    };
    this.presetUndoBackup = null;
  }

  private handleAccentChange(value: string): void {
    const trimmed = value.trim();
    const freshStockHub =
      this.baseline.accent_color.trim() === '' &&
      !hasPaletteFormOverrides(this.baseline.palette) &&
      this.baseline.palette_mode === '';
    const nextMode =
      HEX_COLOR_RE.test(trimmed) && freshStockHub ? 'derived' : this.draft.palette_mode;
    this.draft = {
      ...this.draft,
      accent_color: value,
      palette_mode: nextMode,
    };
    this.presetUndoBackup = null;
    this.preAdoptAccent = null;
  }

  private handleResetAccent(): void {
    const clearMode = !hasPaletteFormOverrides(this.draft.palette);
    this.draft = {
      ...this.draft,
      accent_color: '',
      palette_mode: clearMode ? '' : this.draft.palette_mode,
    };
    this.presetUndoBackup = null;
    this.preAdoptAccent = null;
  }

  private handleSelectPreset(preset: BrandingPresetDef): void {
    const prevOvCount = countPaletteOverrides(this.draft.palette);
    if (prevOvCount > 0) {
      this.presetUndoBackup = {
        prevAccent: this.draft.accent_color,
        prevPaletteMode: this.draft.palette_mode,
        prevPalette: clonePaletteFormState(this.draft.palette),
        clearedCount: prevOvCount,
        presetName: preset.name,
      };
    } else {
      this.presetUndoBackup = null;
    }
    this.preAdoptAccent = null;
    this.draft = {
      ...this.draft,
      accent_color: preset.accent,
      palette_mode: preset.mode,
      palette: defaultPaletteFormState(),
    };
    this.setPresetMenuOpen(false, { focusTrigger: true });
  }

  private handleUndoPresetOverrides(): void {
    if (!this.presetUndoBackup) return;
    const { prevAccent, prevPaletteMode, prevPalette } = this.presetUndoBackup;
    this.draft = {
      ...this.draft,
      accent_color: prevAccent,
      palette_mode: prevPaletteMode,
      palette: clonePaletteFormState(prevPalette),
    };
    this.presetUndoBackup = null;
  }

  private handleAdoptDerivedMode(): void {
    const hasSeed =
      HEX_COLOR_RE.test(this.draft.accent_color.trim()) ||
      HEX_COLOR_RE.test(this.draft.palette.light.primary.trim()) ||
      HEX_COLOR_RE.test(this.draft.palette.dark.primary.trim());
    if (!hasSeed) {
      this.preAdoptAccent = this.draft.accent_color;
    } else {
      this.preAdoptAccent = null;
    }
    this.draft = {
      ...this.draft,
      palette_mode: 'derived',
      accent_color: hasSeed ? this.draft.accent_color : DEFAULT_ACCENT_PICKER_COLOR,
    };
  }

  private handleRevertLegacyMode(): void {
    const restoredAccent =
      this.preAdoptAccent !== null ? this.preAdoptAccent : this.draft.accent_color;
    this.preAdoptAccent = null;
    this.draft = {
      ...this.draft,
      palette_mode: this.baseline.palette_mode === 'accent_only' ? 'accent_only' : '',
      accent_color: restoredAccent,
    };
  }

  // --- Render Helpers ---

  private renderPerKeyReset(label: string, visible: boolean, onReset: () => void) {
    if (!visible || !this.canEdit) return nothing;
    return html`
      <sl-tooltip content="Reset ${label} to default">
        <sl-icon-button
          class="reset-btn"
          name="arrow-counterclockwise"
          label="Reset ${label} to default"
          @click=${onReset}
        ></sl-icon-button>
      </sl-tooltip>
    `;
  }

  private renderCornerGlyph(kind: BrandCorners): TemplateResult {
    const rx = kind === 'square' ? 0 : kind === 'rounded' ? 6 : 3;
    return html`
      <svg class="corner-glyph" viewBox="0 0 16 16" aria-hidden="true">
        <rect
          x="2"
          y="2"
          width="12"
          height="12"
          rx=${rx}
          fill="none"
          stroke="currentColor"
          stroke-width="1.5"
        />
      </svg>
    `;
  }

  private renderAssetSlot(slot: AssetSlotDef, clientErrs: Record<string, string>): TemplateResult {
    const value = getSlotValue(this.draft, slot);
    const dataInfo = parseDataUriInfo(value);
    const uploadErr = this.slotUploadErrors[slot.key];
    const uploading = Boolean(this.slotUploading[slot.key]);
    const urlErr = clientErrs[slot.key];
    const serverErrs = this.fieldErrors(slot.key);
    const disabled = !this.canEdit || this.saving;

    const previewSrc = value && !urlErr ? value : '';
    const preview =
      slot.group === 'logo'
        ? html`
            <div class="logo-swatch">
              <div class="logo-swatch-half sl-theme-light">
                ${previewSrc
                  ? html`<img
                      src=${previewSrc}
                      alt="${slot.label} on light"
                      referrerpolicy="no-referrer"
                    />`
                  : html`<sl-icon name="image" aria-hidden="true"></sl-icon>`}
              </div>
              <div class="logo-swatch-half sl-theme-dark">
                ${previewSrc
                  ? html`<img
                      src=${previewSrc}
                      alt="${slot.label} on dark"
                      referrerpolicy="no-referrer"
                    />`
                  : html`<sl-icon name="image" aria-hidden="true"></sl-icon>`}
              </div>
            </div>
          `
        : html`
            <div class="icon-swatch">
              ${previewSrc
                ? html`<img src=${previewSrc} alt="${slot.label}" referrerpolicy="no-referrer" />`
                : html`<sl-icon name="image" aria-hidden="true"></sl-icon>`}
            </div>
          `;

    const control = html`
      <input
        type="file"
        hidden
        data-slot=${slot.key}
        accept=${slot.accept}
        ?disabled=${disabled}
        @change=${(e: Event) => void this.handleFileSelected(slot, e)}
      />
      ${dataInfo
        ? html`
            <div class="data-uri-chip" data-data-uri-chip=${slot.key}>
              <span class="data-uri-meta">
                <sl-badge variant="primary" pill>Embedded</sl-badge>
                <span>${dataInfo.mediaType} · ${formatKiB(dataInfo.decodedBytes)}</span>
              </span>
              <span class="data-uri-actions">
                <sl-button
                  size="small"
                  variant="default"
                  ?loading=${uploading}
                  ?disabled=${disabled || uploading}
                  @click=${() => this.triggerFilePicker(slot.key)}
                >
                  <sl-icon slot="prefix" name="upload"></sl-icon>
                  Replace <span class="sr-only">${slot.label} </span>file
                </sl-button>
                <sl-button
                  size="small"
                  variant="default"
                  ?disabled=${disabled}
                  @click=${() => void this.handleSwitchToUrl(slot)}
                >
                  <sl-icon slot="prefix" name="link"></sl-icon>
                  Switch <span class="sr-only">${slot.label} </span>to URL
                </sl-button>
                <sl-button
                  size="small"
                  variant="text"
                  ?disabled=${disabled}
                  @click=${() => this.updateSlot(slot, '')}
                >
                  Clear<span class="sr-only"> ${slot.label}</span>
                </sl-button>
              </span>
            </div>
          `
        : html`
            <div class="asset-input-row">
              <sl-input
                class="sr-control-label"
                label=${slot.label}
                data-field=${slot.key}
                .value=${value}
                placeholder="https://cdn.example.com/... or /path/to/asset"
                ?disabled=${disabled}
                @sl-input=${(e: Event) =>
                  this.updateSlot(slot, (e.target as HTMLInputElement).value)}
              ></sl-input>
              <sl-button
                size="medium"
                variant="default"
                data-upload-btn=${slot.key}
                ?loading=${uploading}
                ?disabled=${disabled || uploading}
                @click=${() => this.triggerFilePicker(slot.key)}
              >
                <sl-icon slot="prefix" name="upload"></sl-icon>
                Upload<span class="sr-only"> ${slot.label}</span>
              </sl-button>
            </div>
          `}
    `;

    return html`
      <div class="asset-row" data-asset-slot=${slot.key}>
        ${preview}
        <div class="asset-controls">
          <div class="field-label-row">
            <span class="field-label-text">
              ${slot.label}
              ${slot.dimensionHint
                ? html`<span class="dimension-hint">${slot.dimensionHint}</span>`
                : nothing}
            </span>
            ${this.renderPerKeyReset(slot.label, value !== '', () => this.updateSlot(slot, ''))}
          </div>
          ${control}
          <span class="hint">${slot.hint}</span>
          ${uploadErr
            ? html`<span class="field-error" data-client-error=${slot.key}>${uploadErr}</span>`
            : nothing}
          ${urlErr
            ? html`<span class="field-error" data-client-error=${slot.key}>${urlErr}</span>`
            : nothing}
          ${renderFieldErrorMessages(serverErrs, slot.key)}
        </div>
      </div>
    `;
  }

  private renderContrastPairRow(pair: ContrastPairBadge): TemplateResult {
    const badgeVariant = !pair.enforced ? 'neutral' : pair.pass ? 'success' : 'danger';
    const statusText = !pair.enforced ? 'Stock' : pair.pass ? 'AA Pass' : 'AA Fail';
    const iconName = !pair.enforced
      ? 'info-circle'
      : pair.pass
        ? 'check-circle'
        : 'exclamation-triangle';
    return html`
      <div class="contrast-row" data-contrast-pair=${pair.id}>
        <span class="contrast-pair-meta">
          <span
            class="contrast-swatch-dot"
            style="--pair-fg: ${pair.fgHex}; --pair-bg: ${pair.bgHex}"
            aria-hidden="true"
            >Aa</span
          >
          <span>${pair.label}</span>
        </span>
        <span
          class="contrast-pill contrast-pill--${badgeVariant}"
          data-contrast-status=${statusText.toLowerCase()}
        >
          <sl-icon name=${iconName} aria-hidden="true"></sl-icon>
          ${statusText} · ${formatContrastRatio(pair.ratio)}
        </span>
      </div>
    `;
  }

  private renderSwatchStrip(resolved: ResolvedBrandingPalette): TemplateResult {
    const l = resolved.light;
    const d = resolved.dark;
    const s = resolved.scales;
    return html`
      <span class="preset-swatches" aria-hidden="true">
        <span class="swatch-mode-group" title="Light palette: bg, surface, text, primary + status">
          <span class="swatch-mode-tag">L</span>
          <span class="sw-chip" style="--sw-color: ${l.bg}"></span>
          <span class="sw-chip" style="--sw-color: ${l.surface}"></span>
          <span class="sw-chip" style="--sw-color: ${l.text}"></span>
          <span class="sw-chip" style="--sw-color: ${l.primary}"></span>
          <span class="sw-status-triad">
            <span class="sw-dot" style="--sw-color: ${s.success['500']}"></span>
            <span class="sw-dot" style="--sw-color: ${s.warning['500']}"></span>
            <span class="sw-dot" style="--sw-color: ${s.danger['500']}"></span>
          </span>
        </span>
        <span
          class="swatch-mode-group swatch-mode-group--dark"
          title="Dark palette: bg, surface, text, primary + status"
        >
          <span class="swatch-mode-tag">D</span>
          <span class="sw-chip" style="--sw-color: ${d.bg}"></span>
          <span class="sw-chip" style="--sw-color: ${d.surface}"></span>
          <span class="sw-chip" style="--sw-color: ${d.text}"></span>
          <span class="sw-chip" style="--sw-color: ${d.primary}"></span>
          <span class="sw-status-triad">
            <span class="sw-dot" style="--sw-color: ${s.success['400']}"></span>
            <span class="sw-dot" style="--sw-color: ${s.warning['400']}"></span>
            <span class="sw-dot" style="--sw-color: ${s.danger['400']}"></span>
          </span>
        </span>
      </span>
    `;
  }

  private renderLegacyCompatBanner(): TemplateResult | typeof nothing {
    const baseIsLegacy =
      (this.baseline.palette_mode === '' || this.baseline.palette_mode === 'accent_only') &&
      (this.baseline.accent_color.trim() !== '' || hasPaletteFormOverrides(this.baseline.palette));
    const draftIsLegacy =
      (this.draft.palette_mode === '' || this.draft.palette_mode === 'accent_only') &&
      (this.draft.accent_color.trim() !== '' || hasPaletteFormOverrides(this.draft.palette));
    const ovCount = countPaletteOverrides(this.draft.palette);

    if (draftIsLegacy) {
      return html`
        <div class="compat-banner compat-banner--legacy" data-legacy-compat-banner="legacy">
          <div class="compat-banner-body">
            <strong>Legacy Palette Mode Active</strong>
            <p>
              Neutrals and status colors remain on stock defaults until you adopt whole-palette
              derivation.${ovCount > 0
                ? html` <strong
                      >${ovCount} manual ${ovCount === 1 ? 'override' : 'overrides'}</strong
                    >
                    will remain active on top of derived values.`
                : nothing}
            </p>
          </div>
          ${this.canEdit
            ? html`
                <div class="compat-actions">
                  <sl-button
                    variant="primary"
                    size="small"
                    data-adopt-derived-btn
                    ?disabled=${this.saving}
                    @click=${() => this.handleAdoptDerivedMode()}
                  >
                    Preview Derived Palette
                  </sl-button>
                </div>
              `
            : nothing}
        </div>
      `;
    }

    if (baseIsLegacy && this.draft.palette_mode === 'derived') {
      return html`
        <div class="compat-banner compat-banner--adopted" data-legacy-compat-banner="adopted">
          <div class="compat-banner-body">
            <strong>Previewing Whole-Palette Derivation (Unsaved)</strong>
            <p>
              Neutrals and status colors are now harmonized with your
              accent.${ovCount > 0
                ? html` <strong
                      >${ovCount} manual ${ovCount === 1 ? 'override' : 'overrides'}</strong
                    >
                    remain active on top of derived values.`
                : nothing}
              Save to adopt, or keep legacy accent-only rendering.
            </p>
          </div>
          ${this.canEdit
            ? html`
                <div class="compat-actions">
                  <sl-button
                    variant="default"
                    size="small"
                    data-revert-legacy-btn
                    ?disabled=${this.saving}
                    @click=${() => this.handleRevertLegacyMode()}
                  >
                    Keep Legacy Accent-Only
                  </sl-button>
                </div>
              `
            : nothing}
        </div>
      `;
    }

    return nothing;
  }

  private renderPresetDropdown(resolved: ResolvedBrandingPalette): TemplateResult {
    const matched = matchBrandingPreset(this.draft);
    const ovCount = countPaletteOverrides(this.draft.palette);
    const triggerName = matched
      ? matched.name
      : this.draft.palette_mode === '' || this.draft.palette_mode === 'accent_only'
        ? 'Custom (Legacy Accent-Only)'
        : ovCount > 0
          ? `Custom (+${ovCount} ${ovCount === 1 ? 'override' : 'overrides'})`
          : 'Custom';
    const triggerHex = matched
      ? matched.accent || 'stock'
      : this.draft.accent_color.trim() || 'stock';
    const disabled = !this.canEdit || this.saving;

    return html`
      <div class="form-field">
        <div class="field-label-row">
          <span class="field-label-text">Palette Preset</span>
          <span class="dimension-hint">Light (L) &amp; Dark (D) swatches</span>
        </div>
        <div class="preset-dropdown" data-preset-dropdown>
          <button
            type="button"
            class="preset-trigger"
            data-preset-trigger
            aria-haspopup="listbox"
            aria-controls="branding-preset-menu"
            aria-expanded=${this.presetMenuOpen ? 'true' : 'false'}
            ?disabled=${disabled}
            @click=${(e: Event) => {
              e.stopPropagation();
              if (!disabled) this.setPresetMenuOpen(!this.presetMenuOpen);
            }}
            @keydown=${(e: KeyboardEvent) => this.handlePresetTriggerKeydown(e, disabled)}
          >
            <span class="preset-trigger-left">
              <span class="preset-name" data-preset-trigger-name>${triggerName}</span>
              <span class="preset-hex">${triggerHex}</span>
            </span>
            <span class="preset-trigger-right">
              ${this.renderSwatchStrip(resolved)}
              <sl-icon name="chevron-down" aria-hidden="true"></sl-icon>
            </span>
          </button>
          ${this.presetMenuOpen
            ? html`
                <div
                  id="branding-preset-menu"
                  class="preset-menu"
                  role="listbox"
                  aria-label="Palette presets"
                  data-preset-menu
                  @keydown=${(e: KeyboardEvent) => this.handlePresetMenuKeydown(e)}
                >
                  ${BRANDING_PRESETS.map((pr) => {
                    const prResolved = PRESET_RESOLVED_MAP.get(pr.id) ?? resolved;
                    const isSelected = matched?.id === pr.id;
                    return html`
                      <button
                        type="button"
                        class="preset-option ${isSelected ? 'selected' : ''}"
                        role="option"
                        aria-selected=${isSelected ? 'true' : 'false'}
                        data-preset-option=${pr.id}
                        @click=${() => this.handleSelectPreset(pr)}
                      >
                        <span class="preset-option-meta">
                          <span class="preset-option-title">
                            <span>${pr.name}</span>
                            <span class="preset-hex">${pr.accent || 'stock'}</span>
                          </span>
                          <span class="preset-option-desc">${pr.description}</span>
                        </span>
                        ${this.renderSwatchStrip(prResolved)}
                      </button>
                    `;
                  })}
                </div>
              `
            : nothing}
        </div>
        ${this.presetUndoBackup
          ? html`
              <div class="undo-notice" data-preset-undo-notice>
                <span>
                  Applied "${this.presetUndoBackup.presetName}" and cleared
                  ${this.presetUndoBackup.clearedCount} manual
                  ${this.presetUndoBackup.clearedCount === 1 ? 'override' : 'overrides'}.
                </span>
                <sl-button
                  size="small"
                  variant="default"
                  data-preset-undo-btn
                  @click=${() => this.handleUndoPresetOverrides()}
                >
                  Undo
                </sl-button>
              </div>
            `
          : nothing}
      </div>
    `;
  }

  private renderAccentContrastPanel(resolved: ResolvedBrandingPalette): TemplateResult {
    const failedChecks = resolved.checks.filter((c) => !c.pass);
    const modeLabel = resolved.isDerived
      ? 'Whole-palette derivation'
      : resolved.hasCustomPalette
        ? 'Legacy accent-only'
        : 'Stock defaults';
    const modeClass = resolved.isDerived
      ? 'mode-pill--derived'
      : resolved.hasCustomPalette
        ? 'mode-pill--legacy'
        : '';

    return html`
      <div class="ramp-container" data-primary-ramp>
        <div class="ramp-header">
          <span>
            ${resolved.isDerived
              ? 'Derived 5-Scale Palette (OKLCH 50–950)'
              : resolved.hasCustomPalette
                ? 'Active Palette Scales (Primary Derived, Others Stock)'
                : 'Stock Palette Scales (50–950)'}
          </span>
          <span class="mode-pill ${modeClass}" data-palette-mode-pill>${modeLabel}</span>
          <span>
            Light primary: <code>${resolved.light.primary}</code> · Dark primary:
            <code>${resolved.dark.primary}</code>
          </span>
        </div>
        <div class="multi-ramp-rows">
          ${SCALE_NAMES.map(
            (scaleName) => html`
              <div class="multi-ramp-row" data-ramp-row=${scaleName}>
                <span class="multi-ramp-label">${scaleName}</span>
                <div class="multi-ramp-cells">
                  ${SCALE_STEPS.map((step) => {
                    const hexVal = resolved.scales[scaleName][step];
                    if (scaleName === 'primary') {
                      return html`
                        <span
                          class="multi-ramp-cell"
                          data-ramp-step=${step}
                          style="--swatch-color: ${hexVal}"
                          title="${scaleName}-${step}: ${hexVal}"
                        >
                          <span class="sr-only">${hexVal}</span>
                        </span>
                      `;
                    }
                    return html`
                      <span
                        class="multi-ramp-cell"
                        data-scale-step="${scaleName}.${step}"
                        style="--swatch-color: ${hexVal}"
                        title="${scaleName}-${step}: ${hexVal}"
                      ></span>
                    `;
                  })}
                </div>
              </div>
            `
          )}
        </div>
        <div class="multi-ramp-axis" aria-hidden="true">
          <span></span>
          <div class="multi-ramp-axis-labels">
            ${SCALE_STEPS.map((step) => html`<span>${step}</span>`)}
          </div>
        </div>
      </div>

      <div class="contrast-section" data-accent-contrast-badges>
        <div class="contrast-group" data-contrast-group="light">
          <span class="contrast-group-title">
            <sl-icon name="sun" aria-hidden="true"></sl-icon>
            Light Mode Contrast (min 4.50:1)
          </span>
          <div class="contrast-badge-list">
            ${resolved.keyPairs.light.map((pair) => this.renderContrastPairRow(pair))}
          </div>
        </div>
        <div class="contrast-group" data-contrast-group="dark">
          <span class="contrast-group-title">
            <sl-icon name="moon" aria-hidden="true"></sl-icon>
            Dark Mode Contrast (min 4.50:1)
          </span>
          <div class="contrast-badge-list">
            ${resolved.keyPairs.dark.map((pair) => this.renderContrastPairRow(pair))}
          </div>
        </div>
      </div>

      ${resolved.hasCustomPalette && failedChecks.length > 0
        ? html`
            <div class="contrast-advisory" data-contrast-advisory>
              <div class="contrast-advisory-header">
                <sl-icon name="exclamation-triangle" aria-hidden="true"></sl-icon>
                <span>
                  <strong>WCAG 2.1 AA contrast warning (advisory):</strong>
                  ${failedChecks.length} ${failedChecks.length === 1 ? 'pair is' : 'pairs are'}
                  below the minimum contrast threshold. Server validation enforces WCAG 2.1 AA on
                  save.
                </span>
              </div>
              <ul>
                ${failedChecks
                  .slice(0, 5)
                  .map((c) => html`<li><code>${c.path}</code>: ${c.message}</li>`)}
              </ul>
            </div>
          `
        : nothing}
    `;
  }

  // --- Main Render ---

  override render() {
    if (this.loading) {
      return html`
        <div class="loading-container">
          <sl-spinner style="font-size: 2rem;"></sl-spinner>
        </div>
      `;
    }

    const lockedSet = new Set<string>();
    const dirty = isBrandingDirty(this.draft, this.baseline, lockedSet);
    const clientErrs = this.clientFieldErrors(lockedSet);
    const hasClientErrs = Object.keys(clientErrs).length > 0;
    const totalBytes = totalDataUriBytes(this.draft);
    const budgetPct = Math.min(100, Math.round((totalBytes / MAX_BRAND_TOTAL_BYTES) * 100));
    const budgetClass =
      totalBytes > MAX_BRAND_TOTAL_BYTES ? 'over-limit' : budgetPct >= 80 ? 'near-limit' : '';

    const resolvedPalette = resolveBrandingPalette({
      accentColor: this.draft.accent_color,
      paletteMode: this.draft.palette_mode,
      palette: paletteFormToRawConfig(this.draft.palette),
    });

    const fontSelectValue = this.customFontMode
      ? CUSTOM_FONT_SENTINEL
      : isCuratedOrBuiltinFont(this.draft.font_sans)
        ? this.draft.font_sans || 'default'
        : CUSTOM_FONT_SENTINEL;

    const accentPickerVal = HEX_COLOR_RE.test(this.draft.accent_color.trim())
      ? this.draft.accent_color.trim().toLowerCase()
      : DEFAULT_ACCENT_PICKER_COLOR;

    const logoSlots = ASSET_SLOTS.filter((s) => s.group === 'logo');
    const iconSlots = ASSET_SLOTS.filter((s) => s.group === 'icons');

    return html`
      <div class="header">
        <div class="header-left">
          <sl-icon name="palette"></sl-icon>
          <h1>Appearance</h1>
        </div>
        <sl-button
          variant="danger"
          size="small"
          data-reset-all-btn
          ?disabled=${!this.canResetAll()}
          @click=${() => {
            this.resetError = null;
            this.resetDialogOpen = true;
          }}
        >
          <sl-icon slot="prefix" name="arrow-counterclockwise"></sl-icon>
          Reset appearance to all defaults
        </sl-button>
      </div>

      <p class="header-description">
        Customize Hub-wide product identity, corners, typography, logos, icons, and accent color.
        Changes apply live without restarting the Hub.
      </p>

      ${this.sectionMetadata
        ? html`
            <div class="provenance-caption" data-provenance>
              <sl-badge variant="neutral" pill>
                ${this.sectionMetadata.origin === 'managed'
                  ? 'Managed in database'
                  : this.sectionMetadata.source === 'db'
                    ? 'Seeded defaults'
                    : this.settingsTier === 'file'
                      ? 'File-backed (settings.yaml)'
                      : 'Stock defaults'}
              </sl-badge>
              ${typeof this.sectionMetadata.revision === 'number' &&
              this.sectionMetadata.revision > 0
                ? html`<span>Revision ${this.sectionMetadata.revision}</span>`
                : nothing}
            </div>
          `
        : nothing}
      ${this.permissionsLoaded && !this.canEdit
        ? html`
            <sl-alert class="readonly-banner" variant="neutral" open data-readonly-banner>
              <sl-icon slot="icon" name="info-circle"></sl-icon>
              You have read-only access to branding settings. Updating branding requires the
              <code>hub.config.update</code> permission.
            </sl-alert>
          `
        : nothing}
      ${this.saveError?.kind === 'conflict'
        ? renderConflictNotice(this.saveError, () => {
            this.saveError = null;
            void this.loadData();
          })
        : nothing}
      ${this.saveError?.kind === 'layer0' ? renderLayer0Notice(this.saveError) : nothing}
      ${this.saveError?.kind === 'validation'
        ? renderSectionErrorSummary(this.saveError.fieldErrors, 'branding')
        : nothing}
      ${this.error
        ? html`<div class="status-message error" role="alert">${this.error}</div>`
        : nothing}
      ${this.successMessage
        ? html`<div class="status-message success" role="status">${this.successMessage}</div>`
        : nothing}

      <!-- Scoped Light & Dark Live Preview -->
      <scion-branding-preview
        .draft=${this.draft}
        .resolved=${resolvedPalette}
      ></scion-branding-preview>

      <!-- Group 1: Identity & Attribution -->
      <section class="section" aria-labelledby="branding-identity-heading">
        <div class="section-header">
          <h2 id="branding-identity-heading" class="section-title">Identity &amp; Attribution</h2>
        </div>

        <div class="form-grid">
          <div class="form-field">
            <div class="field-label-row">
              <span class="field-label-text">Product Name</span>
              ${this.renderPerKeyReset('Product Name', this.draft.name !== '', () =>
                this.updateField('name', '')
              )}
            </div>
            <sl-input
              class="sr-control-label"
              label="Product Name"
              data-field="name"
              .value=${this.draft.name}
              placeholder="Scion"
              maxlength=${MAX_BRAND_NAME_RUNES}
              ?disabled=${!this.canEdit || this.saving}
              @sl-input=${(e: Event) =>
                this.updateField('name', (e.target as HTMLInputElement).value)}
            ></sl-input>
            <span class="hint"
              >1–64 characters. Shown in the sidebar, header, and browser tab title.</span
            >
            ${renderFieldErrorMessages(this.fieldErrors('name'), 'name')}
          </div>

          <div class="form-field">
            <div class="field-label-row">
              <span class="field-label-text">Short Name</span>
              ${this.renderPerKeyReset('Short Name', this.draft.short_name !== '', () =>
                this.updateField('short_name', '')
              )}
            </div>
            <sl-input
              class="sr-control-label"
              label="Short Name"
              data-field="short_name"
              .value=${this.draft.short_name}
              placeholder=${this.draft.name || 'Scion'}
              maxlength=${MAX_BRAND_SHORT_NAME_RUNES}
              ?disabled=${!this.canEdit || this.saving}
              @sl-input=${(e: Event) =>
                this.updateField('short_name', (e.target as HTMLInputElement).value)}
            ></sl-input>
            <span class="hint"
              >1–24 characters. Used in the PWA manifest; defaults to Product Name.</span
            >
            ${renderFieldErrorMessages(this.fieldErrors('short_name'), 'short_name')}
          </div>

          <div class="form-field full-width">
            <div class="field-label-row">
              <span class="field-label-text">Subtitle</span>
              ${this.renderPerKeyReset('Subtitle', this.draft.subtitle !== '', () =>
                this.updateField('subtitle', '')
              )}
            </div>
            <sl-input
              class="sr-control-label"
              label="Subtitle"
              data-field="subtitle"
              .value=${this.draft.subtitle}
              placeholder="Optional tagline"
              maxlength=${MAX_BRAND_SUBTITLE_RUNES}
              ?disabled=${!this.canEdit || this.saving}
              @sl-input=${(e: Event) =>
                this.updateField('subtitle', (e.target as HTMLInputElement).value)}
            ></sl-input>
            <span class="hint">
              Up to 80 characters. The stock tagline is hidden when Product Name is customized and
              Subtitle is empty.
            </span>
            ${renderFieldErrorMessages(this.fieldErrors('subtitle'), 'subtitle')}
          </div>

          <div class="form-field full-width">
            <div class="field-label-row">
              <span class="field-label-text">Scion Attribution</span>
              ${this.renderPerKeyReset(
                'Scion Attribution',
                this.draft.attribution !== 'shown',
                () => this.updateField('attribution', 'shown')
              )}
            </div>
            <sl-radio-group
              class="sr-control-label"
              label="Scion Attribution"
              data-field="attribution"
              .value=${this.draft.attribution}
              @sl-change=${(e: Event) =>
                this.updateField(
                  'attribution',
                  (e.target as HTMLInputElement).value === 'hidden' ? 'hidden' : 'shown'
                )}
            >
              <sl-radio-button value="shown" ?disabled=${!this.canEdit || this.saving}>
                Shown
              </sl-radio-button>
              <sl-radio-button value="hidden" ?disabled=${!this.canEdit || this.saving}>
                Hidden
              </sl-radio-button>
            </sl-radio-group>
            <span class="hint">
              Shown on login, invite, status pages, and expanded sidebar footers when custom
              branding is active.
            </span>
            ${renderFieldErrorMessages(this.fieldErrors('attribution'), 'attribution')}
          </div>
        </div>
      </section>

      <!-- Group 2: Shape & Typography -->
      <section class="section" aria-labelledby="branding-shape-heading">
        <div class="section-header">
          <h2 id="branding-shape-heading" class="section-title">Shape &amp; Typography</h2>
        </div>

        <div class="form-grid">
          <div class="form-field">
            <div class="field-label-row">
              <span class="field-label-text">Corner Style</span>
              ${this.renderPerKeyReset('Corner Style', this.draft.corners !== 'default', () =>
                this.updateField('corners', 'default')
              )}
            </div>
            <sl-radio-group
              class="sr-control-label"
              label="Corner Style"
              data-field="corners"
              .value=${this.draft.corners}
              @sl-change=${(e: Event) => {
                const v = (e.target as HTMLInputElement).value;
                this.updateField('corners', v === 'square' || v === 'rounded' ? v : 'default');
              }}
            >
              <sl-radio-button value="default" ?disabled=${!this.canEdit || this.saving}>
                <span class="corner-option"> ${this.renderCornerGlyph('default')} Default </span>
              </sl-radio-button>
              <sl-radio-button value="square" ?disabled=${!this.canEdit || this.saving}>
                <span class="corner-option"> ${this.renderCornerGlyph('square')} Square </span>
              </sl-radio-button>
              <sl-radio-button value="rounded" ?disabled=${!this.canEdit || this.saving}>
                <span class="corner-option"> ${this.renderCornerGlyph('rounded')} Rounded </span>
              </sl-radio-button>
            </sl-radio-group>
            <span class="hint">
              Adjusts cards, buttons, inputs, and dialogs. Pill badges and circular avatars remain
              rounded.
            </span>
            ${renderFieldErrorMessages(this.fieldErrors('corners'), 'corners')}
          </div>

          <div class="form-field">
            <div class="field-label-row">
              <span class="field-label-text">Sans-Serif Font</span>
              ${this.renderPerKeyReset(
                'Sans-Serif Font',
                this.draft.font_sans !== 'default' && this.draft.font_sans !== '',
                () => {
                  this.customFontMode = false;
                  this.updateField('font_sans', 'default');
                }
              )}
            </div>
            <sl-select
              class="sr-control-label"
              label="Sans-Serif Font"
              data-field="font_sans_select"
              .value=${fontSelectValue}
              hoist
              ?disabled=${!this.canEdit || this.saving}
              @sl-change=${(e: Event) =>
                this.handleFontSelectChange((e.target as HTMLSelectElement).value)}
            >
              ${FONT_SANS_OPTIONS.map(
                (opt) => html`<sl-option value=${opt.value}>${opt.label}</sl-option>`
              )}
              <sl-option value=${CUSTOM_FONT_SENTINEL}>Custom Google Font…</sl-option>
            </sl-select>
            ${this.customFontMode
              ? html`
                  <sl-input
                    class="sr-control-label custom-font-input"
                    label="Custom Google Font family"
                    data-field="font_sans_custom"
                    .value=${this.draft.font_sans}
                    placeholder="e.g. Lato, Open Sans, Work Sans"
                    maxlength="64"
                    ?disabled=${!this.canEdit || this.saving}
                    @sl-input=${(e: Event) =>
                      this.updateField('font_sans', (e.target as HTMLInputElement).value)}
                  ></sl-input>
                `
              : nothing}
            <span class="hint">
              Use "System OS Sans" for air-gapped environments (no external CDN). Monospace
              (JetBrains Mono) stays fixed.
            </span>
            ${clientErrs.font_sans
              ? html`<span class="field-error" data-client-error="font_sans"
                  >${clientErrs.font_sans}</span
                >`
              : nothing}
            ${renderFieldErrorMessages(this.fieldErrors('font_sans'), 'font_sans')}
          </div>
        </div>
      </section>

      <!-- Group 3: Agent Avatars -->
      <section class="section" aria-labelledby="branding-avatars-heading">
        <div class="section-header">
          <h2 id="branding-avatars-heading" class="section-title">Agent Avatars</h2>
        </div>

        <div class="form-grid">
          <div class="form-field">
            <div class="field-label-row">
              <span class="field-label-text">Avatar Style</span>
              ${this.renderPerKeyReset('Avatar Style', this.draft.agent_avatars !== 'off', () =>
                this.updateField('agent_avatars', 'off')
              )}
            </div>
            <sl-select
              class="sr-control-label"
              label="Avatar Style"
              data-field="agent_avatars"
              .value=${this.draft.agent_avatars}
              hoist
              ?disabled=${!this.canEdit || this.saving}
              @sl-change=${(e: Event) => {
                const v = (e.target as HTMLSelectElement).value;
                const next: BrandAgentAvatars = isValidAgentAvatarSelection(v) ? v : 'off';
                this.updateField('agent_avatars', next);
              }}
            >
              ${buildAgentAvatarOptions(
                this.installedAvatarPacks
                  .filter((p) => p.kind === 'family')
                  .map((p) => ({ packId: p.packId, displayName: p.displayName }))
              ).map((opt) => html`<sl-option value=${opt.value}>${opt.label}</sl-option>`)}
            </sl-select>
            <span class="hint">
              Choose Off for stock icons, a named avatar family, or Mix across installed families.
              Existing agent assignments are retained if you turn avatars off.
            </span>
            ${renderFieldErrorMessages(this.fieldErrors('agent_avatars'), 'agent_avatars')}
          </div>

          <div class="form-field">
            <div class="field-label-row">
              <span class="field-label-text">Animate Agent Avatars</span>
              ${this.renderPerKeyReset(
                'Animate Agent Avatars',
                this.draft.agent_avatar_motion !== 'enabled',
                () => this.updateField('agent_avatar_motion', 'enabled')
              )}
            </div>
            <sl-radio-group
              class="sr-control-label"
              label="Animate Agent Avatars"
              data-field="agent_avatar_motion"
              .value=${this.draft.agent_avatar_motion}
              @sl-change=${(e: Event) =>
                this.updateField(
                  'agent_avatar_motion',
                  (e.target as HTMLInputElement).value === 'disabled' ? 'disabled' : 'enabled'
                )}
            >
              <sl-radio-button value="enabled" ?disabled=${!this.canEdit || this.saving}>
                Enabled
              </sl-radio-button>
              <sl-radio-button value="disabled" ?disabled=${!this.canEdit || this.saving}>
                Disabled
              </sl-radio-button>
            </sl-radio-group>
            <span class="hint">
              Controls animated rail loops independently of the avatar style above. Respects browser
              reduced-motion preferences.
            </span>
            ${renderFieldErrorMessages(
              this.fieldErrors('agent_avatar_motion'),
              'agent_avatar_motion'
            )}
          </div>
        </div>

        ${this.renderPortableAvatarPacks()}
      </section>

      <!-- Group 4: Logos & Icons -->
      <section class="section" aria-labelledby="branding-assets-heading">
        <div class="section-header">
          <h2 id="branding-assets-heading" class="section-title">Logos &amp; Icons</h2>
        </div>

        <div class="budget-meter ${budgetClass}" data-asset-budget>
          <div class="budget-meter-header">
            <span>Embedded asset budget (<code>data:</code> uploads)</span>
            <strong>${formatKiB(totalBytes)} / 512.0 KiB</strong>
          </div>
          <sl-progress-bar
            value=${budgetPct}
            label="Embedded asset storage budget"
          ></sl-progress-bar>
          <span class="hint">
            Upload images up to 4 MiB; raster uploads are resized and converted to PNG by the hub
            (max 128 KiB stored per slot, 512 KiB total). External <code>https://</code> and
            same-origin <code>/</code> paths do not count toward this budget.
          </span>
          ${clientErrs._totalBytes
            ? html`<span class="field-error">${clientErrs._totalBytes}</span>`
            : nothing}
        </div>

        <div class="asset-subsection-title">Logos</div>
        <div class="asset-list">
          ${logoSlots.map((slot) => this.renderAssetSlot(slot, clientErrs))}
        </div>

        <div class="asset-subsection-title">Favicon &amp; PWA Icons</div>
        <div class="asset-list">
          ${iconSlots.map((slot) => this.renderAssetSlot(slot, clientErrs))}
        </div>
      </section>

      <!-- Agent Badges -->
      ${this.renderAgentBadgesSection()}

      <!-- Group 4: Colors -->
      <section class="section" aria-labelledby="branding-colors-heading">
        <div class="section-header">
          <h2 id="branding-colors-heading" class="section-title">Colors</h2>
        </div>

        ${this.renderLegacyCompatBanner()}
        ${renderFieldErrorMessages(this.fieldErrors('palette_mode'), 'palette_mode')}

        <div class="color-controls-grid">
          <div class="form-field">
            <div class="field-label-row">
              <span class="field-label-text">Accent Color</span>
              ${this.renderPerKeyReset('Accent Color', this.draft.accent_color !== '', () =>
                this.handleResetAccent()
              )}
            </div>
            <div class="color-input-row">
              <input
                type="color"
                class="color-picker-native"
                aria-label="Accent color picker"
                .value=${accentPickerVal}
                ?disabled=${!this.canEdit || this.saving}
                @input=${(e: Event) =>
                  this.handleAccentChange((e.target as HTMLInputElement).value)}
              />
              <sl-input
                class="sr-control-label"
                label="Accent Color"
                data-field="accent_color"
                .value=${this.draft.accent_color}
                placeholder=${DEFAULT_ACCENT_PICKER_COLOR}
                maxlength="7"
                ?disabled=${!this.canEdit || this.saving}
                @sl-input=${(e: Event) =>
                  this.handleAccentChange((e.target as HTMLInputElement).value)}
              ></sl-input>
            </div>
            <span class="hint">
              Hex color in <code>#RRGGBB</code> format. Derives WCAG 2.1 AA compliant light and dark
              palettes on save.
            </span>
            ${clientErrs.accent_color
              ? html`<span class="field-error" data-client-error="accent_color"
                  >${clientErrs.accent_color}</span
                >`
              : nothing}
            ${renderFieldErrorMessages(this.fieldErrors('accent_color'), 'accent_color')}
          </div>

          ${this.renderPresetDropdown(resolvedPalette)}
        </div>

        ${this.renderAccentContrastPanel(resolvedPalette)}
        <scion-branding-palette-editor
          .palette=${this.draft.palette}
          .resolved=${resolvedPalette}
          .disabled=${!this.canEdit || this.saving}
          .open=${this.advancedPaletteOpen}
          .errorScales=${this.autoOpenErrorScales}
          .serverFieldErrors=${this.paletteServerErrors()}
          .clientErrors=${clientErrs}
          @palette-semantic-change=${(e: CustomEvent<PaletteSemanticChangeDetail>) =>
            this.updatePaletteSemantic(e.detail.mode, e.detail.key, e.detail.value)}
          @palette-scale-change=${(e: CustomEvent<PaletteScaleChangeDetail>) =>
            this.updatePaletteScaleStep(e.detail.scale, e.detail.step, e.detail.value)}
          @palette-scale-clear=${(e: CustomEvent<PaletteScaleClearDetail>) =>
            this.clearPaletteScale(e.detail.scale)}
          @palette-clear-all=${() => this.clearAllPaletteOverrides()}
          @palette-open-change=${(e: CustomEvent<PaletteOpenChangeDetail>) => {
            this.advancedPaletteOpen = e.detail.open;
          }}
        ></scion-branding-palette-editor>
      </section>

      <!-- Sticky Save Bar -->
      ${this.canEdit
        ? html`
            <div class="sticky-save-bar" data-save-bar>
              <div class="sticky-save-status">
                ${dirty
                  ? html`<sl-badge variant="warning" pill>Unsaved changes</sl-badge>
                      <span>Save to apply branding live across the Hub.</span>`
                  : html`<span>All changes saved.</span>`}
              </div>
              <div class="sticky-save-actions">
                <sl-button
                  variant="default"
                  size="small"
                  data-discard-btn
                  ?disabled=${!dirty || this.saving}
                  @click=${() => this.handleDiscard()}
                >
                  Discard changes
                </sl-button>
                <sl-button
                  variant="primary"
                  size="small"
                  data-save-btn
                  ?loading=${this.saving}
                  ?disabled=${!dirty || this.saving || hasClientErrs}
                  @click=${() => void this.handleSave()}
                >
                  Save Branding
                </sl-button>
              </div>
            </div>
          `
        : nothing}

      <!-- Reset Appearance Confirmation Dialog -->
      <sl-dialog
        label="Reset appearance to all defaults"
        data-reset-dialog
        ?open=${this.resetDialogOpen}
        @sl-request-close=${(e: Event) => {
          if (this.resetting) {
            e.preventDefault();
            return;
          }
          this.resetDialogOpen = false;
          this.resetError = null;
        }}
      >
        <p>
          ${this.settingsTier === 'file'
            ? 'This clears all editable branding settings in settings.yaml and restores stock Scion defaults immediately.'
            : 'This removes managed branding overrides from the database and reverts to deployment/bootstrap defaults immediately.'}
        </p>
        ${this.resetError
          ? html`<div class="status-message error" role="alert" data-reset-error>
              ${this.resetError}
            </div>`
          : nothing}
        <div class="dialog-footer" slot="footer">
          <sl-button
            variant="default"
            ?disabled=${this.resetting}
            @click=${() => {
              this.resetDialogOpen = false;
              this.resetError = null;
            }}
          >
            Cancel
          </sl-button>
          <sl-button
            variant="danger"
            data-confirm-reset-btn
            ?loading=${this.resetting}
            @click=${() => void this.handleConfirmResetAll()}
          >
            Reset Branding
          </sl-button>
        </div>
      </sl-dialog>

      ${this.renderAvatarPackPreviewDialog()}

      <!-- Add Custom Harness Icon Dialog -->
      ${this.renderAddHarnessIconDialog()}
    `;
  }

  private renderAvatarPackPreviewDialog(): TemplateResult {
    const pack = this.previewPack;
    const compiled = this.previewPackCompiled;
    const bodyIds = compiled?.bodyIds ?? [];
    const paletteIds = compiled?.paletteIds ?? [];
    const canShuffle = !this.previewPackLoading && bodyIds.length > 0 && paletteIds.length > 1;

    return html`
      <sl-dialog
        class="avatar-pack-preview-dialog"
        data-avatar-pack-preview-dialog
        label=${pack ? `${pack.displayName} — Avatar Pack Preview` : 'Avatar Pack Preview'}
        ?open=${pack !== null}
        @sl-request-close=${(e: Event) => {
          if (e.target !== e.currentTarget) return;
          this.handleClosePackPreview();
        }}
        @sl-hide=${(e: Event) => {
          if (e.target !== e.currentTarget) return;
          this.handleClosePackPreview();
        }}
      >
        ${pack
          ? html`
              <div class="avatar-pack-sheet-meta">
                <span class="mode-pill">${pack.packId}@${pack.contentVersion}</span>
                ${pack.builtin
                  ? html`<span class="mode-pill">Built-in</span>`
                  : html`<span class="mode-pill">${pack.kind}</span>`}
                <span>
                  ${compiled ? bodyIds.length : pack.bodies.length} bodies ×
                  ${compiled ? paletteIds.length : pack.palettes.length} palettes
                  ${pack.author ? ` · ${pack.author}` : ''}
                  ${pack.license ? ` · ${pack.license}` : ''}
                </span>
              </div>
              ${pack.description
                ? html`<p class="avatar-pack-sheet-description">${pack.description}</p>`
                : nothing}
              ${this.previewPackLoading
                ? html`
                    <div class="avatar-pack-sheet-status" data-preview-pack-loading>
                      <sl-spinner></sl-spinner>
                      <span>Loading pack preview…</span>
                    </div>
                  `
                : this.previewPackError
                  ? html`
                      <div class="status-message error" role="alert" data-preview-pack-error>
                        ${this.previewPackError}
                      </div>
                    `
                  : bodyIds.length === 0
                    ? html`
                        <div class="avatar-pack-sheet-empty" data-preview-pack-empty>
                          This pack does not define any avatar bodies to preview.
                        </div>
                      `
                    : html`
                        <div class="avatar-pack-sheet-grid" data-testid="avatar-pack-sheet-grid">
                          ${bodyIds.map((bodyId) => {
                            const bodyDef = compiled!.bodies[bodyId];
                            const finishId =
                              this.previewPackFinishes[bodyId] || bodyDef?.defaultFinish || '';
                            const paletteLabel = compiled!.palettes[finishId]?.label || finishId;
                            return html`
                              <div class="avatar-pack-sheet-card" data-preview-body=${bodyId}>
                                <scion-agent-avatar
                                  family=${compiled!.packId}
                                  version=${compiled!.contentVersion}
                                  body=${bodyId}
                                  finish=${finishId}
                                  .manifest=${this.previewPackManifest}
                                  placement="hero"
                                  variant="shaded"
                                  size="68"
                                  state="static"
                                ></scion-agent-avatar>
                                <span class="avatar-pack-sheet-name">
                                  ${bodyDef?.name || bodyId}
                                </span>
                                ${paletteLabel
                                  ? html`<span class="avatar-pack-sheet-palette">
                                      ${paletteLabel}
                                    </span>`
                                  : nothing}
                              </div>
                            `;
                          })}
                        </div>
                      `}
            `
          : nothing}
        <div class="avatar-pack-sheet-footer" slot="footer">
          ${canShuffle
            ? html`
                <sl-button
                  size="small"
                  variant="default"
                  data-shuffle-pack-preview-btn
                  @click=${() => this.handleShufflePackPreviewColors()}
                >
                  <sl-icon slot="prefix" name="arrow-repeat"></sl-icon>
                  Shuffle colors
                </sl-button>
              `
            : nothing}
          <div class="avatar-pack-sheet-footer-actions">
            <sl-button
              size="small"
              variant="primary"
              data-close-pack-preview-btn
              @click=${() => this.handleClosePackPreview()}
            >
              Close
            </sl-button>
          </div>
        </div>
      </sl-dialog>
    `;
  }

  private renderAgentBadgesSection(): TemplateResult {
    const entries = Object.entries(this.draft.harness_icons).sort(([a], [b]) => a.localeCompare(b));
    const disabled = !this.canEdit || this.saving;
    const atCap = entries.length >= MAX_BRAND_HARNESS_ICONS;

    return html`
      <section
        class="section"
        aria-labelledby="branding-agent-badges-heading"
        data-agent-badges-section
      >
        <div class="section-header">
          <h2 id="branding-agent-badges-heading" class="section-title">Agent Badges</h2>
        </div>

        <div class="form-grid">
          <div class="form-field">
            <div class="field-label-row">
              <span class="field-label-text">Harness Badge</span>
              ${this.renderPerKeyReset(
                'Harness Badge',
                this.draft.agent_harness_badge !== 'off',
                () => this.updateField('agent_harness_badge', 'off')
              )}
            </div>
            <sl-radio-group
              class="sr-control-label"
              label="Harness Badge"
              data-field="agent_harness_badge"
              .value=${this.draft.agent_harness_badge}
              @sl-change=${(e: Event) =>
                this.updateField(
                  'agent_harness_badge',
                  (e.target as HTMLInputElement).value === 'on' ? 'on' : 'off'
                )}
            >
              <sl-radio-button value="off" ?disabled=${disabled}>Off</sl-radio-button>
              <sl-radio-button value="on" ?disabled=${disabled}>On</sl-radio-button>
            </sl-radio-group>
            <span class="hint">
              Show a harness vendor mark on agent cards, table rows, and graph nodes.
            </span>
            ${renderFieldErrorMessages(
              this.fieldErrors('agent_harness_badge'),
              'agent_harness_badge'
            )}
          </div>

          <div class="form-field">
            <div class="field-label-row">
              <span class="field-label-text">Model Badge</span>
              ${this.renderPerKeyReset('Model Badge', this.draft.agent_model_badge !== 'off', () =>
                this.updateField('agent_model_badge', 'off')
              )}
            </div>
            <sl-radio-group
              class="sr-control-label"
              label="Model Badge"
              data-field="agent_model_badge"
              .value=${this.draft.agent_model_badge}
              @sl-change=${(e: Event) =>
                this.updateField(
                  'agent_model_badge',
                  (e.target as HTMLInputElement).value === 'on' ? 'on' : 'off'
                )}
            >
              <sl-radio-button value="off" ?disabled=${disabled}>Off</sl-radio-button>
              <sl-radio-button value="on" ?disabled=${disabled}>On</sl-radio-button>
            </sl-radio-group>
            <span class="hint">
              Show the configured model size (S, M, L, XL) on agent cards, table rows, and graph
              nodes.
            </span>
            ${renderFieldErrorMessages(this.fieldErrors('agent_model_badge'), 'agent_model_badge')}
          </div>
        </div>

        <section
          class="badge-subsection"
          aria-labelledby="branding-custom-badge-images-heading"
          data-custom-harness-icons-section
        >
          <div class="badge-subsection-header">
            <h3 id="branding-custom-badge-images-heading" class="badge-subsection-title">
              Custom Images
            </h3>
            <sl-button
              variant="default"
              size="small"
              data-add-harness-icon-btn
              ?disabled=${disabled || atCap}
              @click=${() => this.openHarnessIconDialog()}
            >
              <sl-icon slot="prefix" name="plus-lg"></sl-icon>
              Add custom harness icon
            </sl-button>
          </div>
          <span class="hint">
            Upload custom badge icons for built-in or custom harnesses (up to
            ${MAX_BRAND_HARNESS_ICONS} entries, counted toward the 512 KiB embedded asset budget).
            Custom icons replace the default single-letter vendor mark wherever agent badges appear.
          </span>
          ${renderFieldErrorMessages(this.fieldErrors('harness_icons'), 'harness_icons')}
          ${entries.length === 0
            ? html`<p class="hint" data-harness-icons-empty>No custom harness icons configured.</p>`
            : html`
                <div class="harness-icons-list" data-harness-icons-list>
                  ${entries.map(([key, dataUrl]) => {
                    const info = parseDataUriInfo(dataUrl);
                    const hasPkgDefault = Object.prototype.hasOwnProperty.call(
                      this.packageHarnessDefaults,
                      key
                    );
                    return html`
                      <div class="harness-icon-row" data-harness-icon-row=${key}>
                        <div class="harness-icon-row-main">
                          ${info
                            ? html`
                                <img
                                  class="harness-icon-preview"
                                  src=${dataUrl}
                                  width="24"
                                  height="24"
                                  referrerpolicy="no-referrer"
                                  alt=${harnessDisplayName(key)}
                                />
                              `
                            : nothing}
                          <div class="harness-icon-meta">
                            <span class="harness-icon-label">${harnessDisplayName(key)}</span>
                            <span class="harness-icon-sub">
                              <code>${key}</code>${info ? ` · ${formatKiB(info.decodedBytes)}` : ''}
                              ${hasPkgDefault
                                ? html` ·
                                    <span data-overrides-package-default=${key}
                                      >Overrides package default</span
                                    >`
                                : nothing}
                            </span>
                          </div>
                        </div>
                        <sl-button
                          variant="danger"
                          outline
                          size="small"
                          data-delete-harness-icon=${key}
                          ?disabled=${disabled}
                          @click=${() => this.removeHarnessIcon(key)}
                        >
                          ${hasPkgDefault ? 'Reset to package default' : 'Delete'}
                        </sl-button>
                      </div>
                    `;
                  })}
                </div>
              `}
          ${(() => {
            const nonOverridden = Object.entries(this.packageHarnessDefaults)
              .filter(
                ([k]) =>
                  Object.prototype.hasOwnProperty.call(this.packageHarnessDefaults, k) &&
                  !Object.prototype.hasOwnProperty.call(this.draft.harness_icons, k)
              )
              .sort(([a], [b]) => a.localeCompare(b));
            if (nonOverridden.length === 0) return nothing;
            return html`
              <div class="harness-icons-list" data-package-harness-defaults-section>
                <h4 class="section-subtitle">Package-supplied defaults</h4>
                ${nonOverridden.map(([key, def]) => {
                  const safeUrl = isSafeHarnessIconUrl(def.url) ? def.url : '';
                  return html`
                    <div class="harness-icon-row" data-package-harness-default-row=${key}>
                      <div class="harness-icon-row-main">
                        ${safeUrl
                          ? html`
                              <img
                                class="harness-icon-preview"
                                src=${safeUrl}
                                width="24"
                                height="24"
                                referrerpolicy="no-referrer"
                                alt=${harnessDisplayName(key)}
                              />
                            `
                          : nothing}
                        <div class="harness-icon-meta">
                          <span class="harness-icon-label">${harnessDisplayName(key)}</span>
                          <span class="harness-icon-sub">
                            <code>${key}</code> · Supplied by
                            <a href="/settings/harness-configs/${encodeURIComponent(def.configId)}"
                              >${def.configName}</a
                            >
                            (${def.logoPath})
                          </span>
                        </div>
                      </div>
                      <sl-button
                        variant="default"
                        size="small"
                        data-override-package-default=${key}
                        ?disabled=${disabled || atCap}
                        @click=${() => this.openHarnessIconDialog(key)}
                      >
                        Override
                      </sl-button>
                    </div>
                  `;
                })}
              </div>
            `;
          })()}
        </section>
      </section>
    `;
  }

  private renderAddHarnessIconDialog(): TemplateResult {
    const isCustom = this.harnessIconDialogSelection === CUSTOM_FONT_SENTINEL;
    const effectiveKey = this.effectiveHarnessIconKey();
    const keyValid = isValidBrandHarnessKey(effectiveKey);
    const canSubmit =
      keyValid && Boolean(this.harnessIconDialogDataUrl) && !this.harnessIconDialogUploading;

    return html`
      <sl-dialog
        label="Add custom harness icon"
        data-harness-icon-dialog
        ?open=${this.harnessIconDialogOpen}
        @sl-request-close=${(e: Event) => {
          if (e.target !== e.currentTarget) return;
          if (this.harnessIconDialogUploading) {
            e.preventDefault();
            return;
          }
          this.closeHarnessIconDialog();
        }}
      >
        <div class="harness-icon-dialog-body">
          <sl-select
            label="Harness"
            placeholder="Select a harness"
            data-harness-icon-select
            hoist
            .value=${this.harnessIconDialogSelection}
            @sl-change=${(e: Event) => {
              this.harnessIconDialogSelection = (e.target as HTMLInputElement).value;
              this.harnessIconDialogError = null;
            }}
          >
            ${this.availableHarnessNames.map(
              (name) =>
                html`<sl-option value=${name}>${harnessDisplayName(name)} (${name})</sl-option>`
            )}
            <sl-option value=${CUSTOM_FONT_SENTINEL}>Custom harness name…</sl-option>
          </sl-select>

          ${isCustom
            ? html`
                <sl-input
                  label="Custom harness identifier"
                  placeholder="e.g. my-harness"
                  help-text="Lowercase letters, digits, hyphens, or underscores (1–64 chars)."
                  data-harness-icon-custom-input
                  .value=${this.harnessIconDialogCustomKey}
                  @sl-input=${(e: Event) => {
                    this.harnessIconDialogCustomKey = (e.target as HTMLInputElement).value;
                    this.harnessIconDialogError = null;
                  }}
                ></sl-input>
              `
            : nothing}

          <div class="harness-icon-upload-row">
            <input
              type="file"
              hidden
              data-harness-icon-file-input
              accept=${HARNESS_ICON_SLOT_DEF.accept}
              @change=${(e: Event) => void this.handleHarnessIconFileSelected(e)}
            />
            <sl-button
              variant="default"
              size="small"
              data-harness-icon-upload-btn
              ?loading=${this.harnessIconDialogUploading}
              ?disabled=${this.harnessIconDialogUploading}
              @click=${() => {
                const input = this.shadowRoot?.querySelector<HTMLInputElement>(
                  'input[data-harness-icon-file-input]'
                );
                input?.click();
              }}
            >
              <sl-icon slot="prefix" name="upload"></sl-icon>
              Upload image
            </sl-button>
            ${this.harnessIconDialogDataUrl && parseDataUriInfo(this.harnessIconDialogDataUrl)
              ? html`
                  <img
                    class="harness-icon-dialog-preview"
                    src=${this.harnessIconDialogDataUrl}
                    width="32"
                    height="32"
                    referrerpolicy="no-referrer"
                    alt="Uploaded harness icon preview"
                  />
                  <span class="hint">
                    ${formatKiB(
                      this.harnessIconDialogBytes ||
                        (parseDataUriInfo(this.harnessIconDialogDataUrl)?.decodedBytes ?? 0)
                    )}
                  </span>
                `
              : html`<span class="hint"
                  >SVG, PNG, JPEG, WebP, or GIF (resized to 64×64 PNG).</span
                >`}
          </div>

          ${this.harnessIconDialogError
            ? html`<div class="status-message error" role="alert" data-harness-icon-error>
                ${this.harnessIconDialogError}
              </div>`
            : nothing}
        </div>

        <div class="dialog-footer" slot="footer">
          <sl-button
            variant="default"
            ?disabled=${this.harnessIconDialogUploading}
            @click=${() => this.closeHarnessIconDialog()}
          >
            Cancel
          </sl-button>
          <sl-button
            variant="primary"
            data-confirm-harness-icon-btn
            ?disabled=${!canSubmit}
            @click=${() => this.handleConfirmAddHarnessIcon()}
          >
            Add icon
          </sl-button>
        </div>
      </sl-dialog>
    `;
  }

  private renderPortableAvatarPacks(): TemplateResult {
    const staged = this.packStageResult;
    const stagedManifest = staged?.valid ? staged.manifest : undefined;

    return html`
      <div class="avatar-packs-panel" data-testid="portable-avatar-packs">
        <h3 class="avatar-packs-heading">Installed Avatar Packs</h3>

        ${this.packMessage
          ? html`<div class="status-message success" role="status">${this.packMessage}</div>`
          : nothing}
        ${this.packError
          ? html`<div class="status-message error" role="alert">${this.packError}</div>`
          : nothing}

        <div class="avatar-packs-list">
          ${this.installedAvatarPacks.map(
            (pack) => html`
              <div class="avatar-pack-row" data-pack-id=${pack.packId}>
                <div class="avatar-pack-info">
                  <span class="avatar-pack-title">
                    ${pack.displayName}
                    <span class="mode-pill">${pack.packId}@${pack.contentVersion}</span>
                    ${pack.builtin
                      ? html`<span class="mode-pill">Built-in</span>`
                      : html`<span class="mode-pill">${pack.kind}</span>`}
                  </span>
                  <span class="avatar-pack-meta">
                    ${pack.bodies.length} bodies × ${pack.palettes.length} palettes
                    ${pack.author ? ` · ${pack.author}` : ''}
                    ${pack.license ? ` · ${pack.license}` : ''}
                  </span>
                </div>
                <div class="avatar-pack-actions">
                  <sl-button
                    size="small"
                    variant="default"
                    data-preview-pack-btn
                    @click=${() => void this.handleOpenPackPreview(pack)}
                  >
                    <sl-icon slot="prefix" name="eye"></sl-icon>
                    Preview
                  </sl-button>
                  <sl-button
                    size="small"
                    variant="default"
                    href=${`/api/v1/avatars/packs/${encodeURIComponent(pack.packId)}/export?version=${encodeURIComponent(pack.contentVersion)}`}
                    download=${`${pack.packId}-${pack.contentVersion}.scion-avatar-pack.json`}
                  >
                    <sl-icon slot="prefix" name="download"></sl-icon>
                    Export
                  </sl-button>
                  ${!pack.builtin && this.canEdit
                    ? html`
                        <sl-button
                          size="small"
                          variant="danger"
                          outline
                          ?disabled=${this.packBusy}
                          @click=${() =>
                            void this.handleDeleteAvatarPack(pack.packId, pack.contentVersion)}
                        >
                          <sl-icon slot="prefix" name="trash"></sl-icon>
                          Remove
                        </sl-button>
                      `
                    : nothing}
                </div>
              </div>
            `
          )}
        </div>

        ${this.canEdit
          ? html`
              <div class="avatar-pack-import" data-testid="avatar-pack-import">
                <div class="field-label-row">
                  <span class="field-label-text"
                    >Import Avatar Pack (Stage → Preview → Install)</span
                  >
                  <label>
                    <input
                      type="file"
                      accept=".json,application/json"
                      style="display:none"
                      ?disabled=${this.packBusy}
                      @change=${(e: Event) => void this.handleAvatarPackFileSelect(e)}
                    />
                    <sl-button
                      size="small"
                      variant="default"
                      ?disabled=${this.packBusy}
                      @click=${(e: Event) => {
                        const label = (e.currentTarget as HTMLElement).closest('label');
                        label?.querySelector<HTMLInputElement>('input[type="file"]')?.click();
                      }}
                    >
                      <sl-icon slot="prefix" name="upload"></sl-icon>
                      Upload JSON
                    </sl-button>
                  </label>
                </div>
                <textarea
                  aria-label="Avatar pack manifest JSON"
                  rows="4"
                  placeholder="Paste a format_version: 1 avatar pack manifest JSON..."
                  style="width:100%;font-family:var(--scion-font-mono);font-size:0.75rem;padding:0.5rem;border:1px solid var(--scion-border);border-radius:var(--scion-radius);background:var(--scion-surface);color:var(--scion-text);box-sizing:border-box;"
                  .value=${this.packImportJson}
                  ?disabled=${this.packBusy}
                  @input=${(e: Event) => {
                    this.packImportJson = (e.target as HTMLTextAreaElement).value;
                    this.packStageResult = null;
                  }}
                ></textarea>
                <div class="avatar-pack-actions">
                  <sl-button
                    size="small"
                    variant="default"
                    ?loading=${this.packBusy}
                    @click=${() => void this.handleStageAvatarPack()}
                  >
                    Validate &amp; Preview
                  </sl-button>
                  ${staged?.valid && staged.stageId
                    ? html`
                        <sl-button
                          size="small"
                          variant="primary"
                          ?loading=${this.packBusy}
                          @click=${() => void this.handleInstallStagedPack()}
                        >
                          <sl-icon slot="prefix" name="check-circle"></sl-icon>
                          ${staged.duplicate ? 'Confirm Idempotent Install' : 'Install Pack'}
                        </sl-button>
                      `
                    : nothing}
                </div>
                ${stagedManifest
                  ? html`
                      <div data-testid="avatar-pack-stage-preview">
                        <span class="avatar-pack-meta">
                          Preview: <strong>${stagedManifest.display_name}</strong>
                          (${stagedManifest.pack_id}@${stagedManifest.content_version},
                          ${stagedManifest.bodies.length} bodies × ${stagedManifest.palettes.length}
                          palettes)
                        </span>
                        <div class="avatar-pack-preview-grid">
                          ${stagedManifest.bodies.slice(0, 8).map(
                            (b) => html`
                              <div class="avatar-pack-preview-card">
                                <scion-agent-avatar
                                  family=${stagedManifest.pack_id}
                                  version=${stagedManifest.content_version}
                                  body=${b.id}
                                  finish=${b.default_palette}
                                  .manifest=${stagedManifest}
                                  placement="conversation"
                                  size="48"
                                  state="static"
                                ></scion-agent-avatar>
                                <span>${b.name}</span>
                              </div>
                            `
                          )}
                        </div>
                      </div>
                    `
                  : nothing}
              </div>
            `
          : nothing}
      </div>
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-page-admin-branding': ScionPageAdminBranding;
  }
}
