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
 * Scoped Light & Dark Live Preview Card (`<scion-branding-preview>`) for
 * `/admin/branding`.
 *
 * Scopes all preview tokens via inline CSS custom properties on each preview
 * pane element only — never mutates `document.documentElement` or live Hub
 * branding until the admin clicks Save.
 *
 * Accessibility:
 * - No `aria-live` region on the preview panes or contrast summary so dragging
 *   a color picker does not trigger noisy screen-reader announcements.
 * - Contrast status badges always carry explicit text + icon (never color alone).
 * - Decorative mock controls inside the preview panes are non-interactive so
 *   keyboard focus is never trapped in fake buttons or inputs.
 */

import { LitElement, html, css, nothing, type TemplateResult } from 'lit';
import { customElement, property } from 'lit/decorators.js';

import { DEFAULT_BRAND_SUBTITLE } from '../../client/branding.js';
import {
  defaultBrandingFormState,
  validateAssetUrlInput,
  validateFontSansInput,
  type BrandCorners,
  type BrandingFormState,
} from './admin-branding-state.js';
import {
  compositeAlphaHex,
  resolveBrandingPalette,
  type BrandingSemanticTokens,
  type ResolvedBrandingPalette,
} from './admin-branding-contrast.js';

const SYSTEM_FONT_SANS_FALLBACK =
  "ui-sans-serif, system-ui, -apple-system, BlinkMacSystemFont, 'Segoe UI', Roboto, 'Helvetica Neue', Arial, sans-serif";
const DEFAULT_FONT_SANS_STACK = `'Inter', ${SYSTEM_FONT_SANS_FALLBACK}`;

const CURATED_FONT_FAMILIES: Readonly<Record<string, string>> = {
  'ibm-plex-sans': 'IBM Plex Sans',
  'plus-jakarta-sans': 'Plus Jakarta Sans',
  'dm-sans': 'DM Sans',
  'source-sans-3': 'Source Sans 3',
};

/** Resolves a `font_sans` draft value to a safe CSS `font-family` stack. */
export function resolvePreviewFontStack(fontSans: string): string {
  const trimmed = fontSans.trim();
  if (!trimmed || trimmed === 'default') return DEFAULT_FONT_SANS_STACK;
  if (trimmed === 'system') return SYSTEM_FONT_SANS_FALLBACK;
  if (validateFontSansInput(trimmed) !== null) return DEFAULT_FONT_SANS_STACK;
  const normalized = trimmed.replace(/\s+/g, ' ');
  const family = CURATED_FONT_FAMILIES[normalized] ?? normalized;
  return `'${family}', ${SYSTEM_FONT_SANS_FALLBACK}`;
}

/** Resolves a `corners` preset to preview radius token values matching `branding_palette.go`. */
export function resolvePreviewRadii(corners: BrandCorners): {
  sm: string;
  base: string;
  lg: string;
} {
  switch (corners) {
    case 'square':
      return { sm: '0', base: '0', lg: '0' };
    case 'rounded':
      return { sm: '0.375rem', base: '0.75rem', lg: '1rem' };
    default:
      return { sm: '0.25rem', base: '0.5rem', lg: '0.75rem' };
  }
}

@customElement('scion-branding-preview')
export class ScionBrandingPreview extends LitElement {
  @property({ attribute: false })
  draft: BrandingFormState = defaultBrandingFormState();

  @property({ attribute: false })
  resolved: ResolvedBrandingPalette = resolveBrandingPalette({});

  static override styles = css`
    :host {
      display: block;
      margin-bottom: 1.5rem;
    }

    .preview-card {
      background: var(--scion-surface, #ffffff);
      border: 1px solid var(--scion-border, #e2e8f0);
      border-radius: var(--scion-radius-lg, 0.75rem);
      padding: 1.25rem 1.5rem;
    }

    .preview-header {
      display: flex;
      align-items: center;
      justify-content: space-between;
      gap: 0.75rem;
      margin-bottom: 1rem;
      padding-bottom: 0.75rem;
      border-bottom: 1px solid var(--scion-border, #e2e8f0);
      flex-wrap: wrap;
    }

    .preview-title-group {
      display: flex;
      flex-direction: column;
      gap: 0.125rem;
    }

    .preview-title {
      font-size: 1rem;
      font-weight: 600;
      color: var(--scion-text, #1e293b);
      margin: 0;
    }

    .preview-caption {
      font-size: 0.75rem;
      color: var(--scion-text-muted, #64748b);
    }

    /* Non-live contrast summary pill (avoid sl-badge role="status" live-region chatter) */
    .contrast-pill {
      display: inline-flex;
      align-items: center;
      gap: 0.375rem;
      padding: 0.1875rem 0.625rem;
      border-radius: 9999px;
      font-size: 0.75rem;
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

    .contrast-pill--warning {
      background: var(--scion-warning-bg, #fffbeb);
      color: var(--scion-warning-text, #92400e);
      border-color: var(--scion-warning-border, #fcd34d);
    }

    .contrast-pill--danger {
      background: var(--scion-error-bg, #fef2f2);
      color: var(--scion-error-text, #991b1b);
      border-color: var(--scion-error-border, #fca5a5);
    }

    .preview-grid {
      display: grid;
      grid-template-columns: repeat(2, minmax(0, 1fr));
      gap: 1rem;
    }

    @media (max-width: 860px) {
      .preview-grid {
        grid-template-columns: 1fr;
      }
    }

    .preview-pane-wrapper {
      display: flex;
      flex-direction: column;
      gap: 0.375rem;
      min-width: 0;
    }

    .pane-label-row {
      display: flex;
      align-items: center;
      justify-content: space-between;
      gap: 0.5rem;
      font-size: 0.75rem;
      font-weight: 600;
      color: var(--scion-text-secondary, #475569);
    }

    .pane-label-left {
      display: inline-flex;
      align-items: center;
      gap: 0.375rem;
    }

    .pane-readout {
      font-family: var(--scion-font-mono, monospace);
      font-size: 0.6875rem;
      font-weight: 400;
      color: var(--scion-text-muted, #64748b);
    }

    .preview-pane {
      background: var(--preview-bg, var(--scion-bg, #f8fafc));
      color: var(--preview-text, var(--scion-text, #1e293b));
      border: 1px solid var(--preview-border, var(--scion-border, #e2e8f0));
      border-radius: var(--preview-radius-lg, var(--scion-radius-lg, 0.75rem));
      font-family: var(--preview-font-sans, var(--scion-font-sans, sans-serif));
      overflow: hidden;
      display: flex;
      flex-direction: column;
      min-width: 0;
    }

    .mock-app-shell {
      display: grid;
      grid-template-columns: 8.75rem minmax(0, 1fr);
      flex: 1;
      min-width: 0;
    }

    @media (max-width: 500px) {
      .mock-app-shell {
        grid-template-columns: 1fr;
      }

      .mock-sidebar {
        border-right: none;
        border-bottom: 1px solid var(--preview-border, var(--scion-border, #e2e8f0));
      }
    }

    .mock-sidebar {
      background: var(--preview-surface, var(--scion-surface, #ffffff));
      border-right: 1px solid var(--preview-border, var(--scion-border, #e2e8f0));
      padding: 0.625rem 0.5rem;
      display: flex;
      flex-direction: column;
      gap: 0.5rem;
      min-width: 0;
    }

    .mock-brand {
      display: inline-flex;
      align-items: center;
      gap: 0.4375rem;
      padding: 0.125rem 0.25rem;
      min-width: 0;
    }

    .mock-logo {
      height: 1.25rem;
      max-width: 5.5rem;
      object-fit: contain;
      flex-shrink: 0;
    }

    .mock-monogram {
      width: 1.375rem;
      height: 1.375rem;
      border-radius: var(--preview-radius-sm, var(--scion-radius-sm, 0.25rem));
      background: var(--preview-primary, var(--scion-primary, #3b82f6));
      color: var(--preview-primary-text, var(--scion-primary-text, #ffffff));
      display: inline-flex;
      align-items: center;
      justify-content: center;
      font-size: 0.6875rem;
      font-weight: 700;
      flex-shrink: 0;
    }

    .mock-brand-text {
      display: flex;
      flex-direction: column;
      min-width: 0;
    }

    .mock-brand-name {
      font-size: 0.8125rem;
      font-weight: 700;
      color: var(--preview-text, var(--scion-text, #1e293b));
      white-space: nowrap;
      overflow: hidden;
      text-overflow: ellipsis;
    }

    .mock-brand-subtitle {
      font-size: 0.625rem;
      color: var(--preview-text-muted, var(--scion-text-muted, #64748b));
      white-space: nowrap;
      overflow: hidden;
      text-overflow: ellipsis;
    }

    .mock-nav-group {
      font-size: 0.625rem;
      font-weight: 600;
      text-transform: uppercase;
      letter-spacing: 0.04em;
      color: var(--preview-text-muted, var(--scion-text-muted, #64748b));
      padding: 0.125rem 0.375rem 0;
    }

    .mock-nav-list {
      display: flex;
      flex-direction: column;
      gap: 0.1875rem;
    }

    .mock-nav-item {
      display: flex;
      align-items: center;
      gap: 0.375rem;
      padding: 0.25rem 0.4375rem;
      border-radius: var(--preview-radius-sm, var(--scion-radius-sm, 0.25rem));
      font-size: 0.75rem;
      font-weight: 500;
      color: var(--preview-text-secondary, var(--scion-text-secondary, #475569));
    }

    .mock-nav-item--active {
      background: var(--preview-primary-tint, var(--scion-primary-tint, #eff6ff));
      color: var(--preview-primary, var(--scion-primary, #3b82f6));
      font-weight: 600;
    }

    .mock-nav-item--hover {
      background: var(--preview-bg-subtle, var(--scion-bg-subtle, #f1f5f9));
      color: var(--preview-text, var(--scion-text, #1e293b));
    }

    .mock-nav-dot {
      width: 0.375rem;
      height: 0.375rem;
      border-radius: 50%;
      background: currentColor;
      opacity: 0.65;
      flex-shrink: 0;
    }

    .mock-main {
      display: flex;
      flex-direction: column;
      min-width: 0;
    }

    .mock-topbar {
      background: var(--preview-surface, var(--scion-surface, #ffffff));
      border-bottom: 1px solid var(--preview-border, var(--scion-border, #e2e8f0));
      padding: 0.4375rem 0.75rem;
      display: flex;
      align-items: center;
      justify-content: space-between;
      gap: 0.5rem;
      min-width: 0;
    }

    .mock-topbar-title {
      font-size: 0.75rem;
      font-weight: 600;
      color: var(--preview-text, var(--scion-text, #1e293b));
      white-space: nowrap;
      overflow: hidden;
      text-overflow: ellipsis;
    }

    .mock-search {
      padding: 0.1875rem 0.5rem;
      font-size: 0.6875rem;
      color: var(--preview-text-muted, var(--scion-text-muted, #64748b));
      background: var(--preview-bg-subtle, var(--scion-bg-subtle, #f1f5f9));
      border: 1px solid var(--preview-border, var(--scion-border, #e2e8f0));
      border-radius: var(--preview-radius-sm, var(--scion-radius-sm, 0.25rem));
      white-space: nowrap;
    }

    .mock-body {
      padding: 0.75rem;
      display: flex;
      flex-direction: column;
      gap: 0.5rem;
      flex: 1;
    }

    .mock-surface-card {
      background: var(--preview-surface, var(--scion-surface, #ffffff));
      border: 1px solid var(--preview-border, var(--scion-border, #e2e8f0));
      border-radius: var(--preview-radius, var(--scion-radius, 0.5rem));
      padding: 0.625rem 0.75rem;
      display: flex;
      flex-direction: column;
      gap: 0.4375rem;
    }

    .mock-card-head {
      display: flex;
      align-items: baseline;
      justify-content: space-between;
      gap: 0.5rem;
    }

    .mock-heading {
      font-size: 0.8125rem;
      font-weight: 600;
      color: var(--preview-text, var(--scion-text, #1e293b));
      margin: 0;
    }

    .mock-card-meta {
      font-size: 0.6875rem;
      font-family: var(--scion-font-mono, monospace);
      color: var(--preview-text-muted, var(--scion-text-muted, #64748b));
    }

    .mock-copy {
      font-size: 0.71875rem;
      line-height: 1.4;
      color: var(--preview-text-secondary, var(--scion-text-secondary, #475569));
      margin: 0;
    }

    .mock-raised {
      background: var(--preview-surface-raised, var(--scion-surface-raised, #ffffff));
      border: 1px solid var(--preview-border, var(--scion-border, #e2e8f0));
      border-radius: var(--preview-radius-sm, var(--scion-radius-sm, 0.25rem));
      padding: 0.375rem 0.5rem;
      display: flex;
      align-items: center;
      justify-content: space-between;
      gap: 0.5rem;
      font-size: 0.6875rem;
    }

    .mock-raised-label {
      color: var(--preview-text, var(--scion-text, #1e293b));
      font-weight: 600;
    }

    .mock-raised-meta {
      color: var(--preview-text-muted, var(--scion-text-muted, #64748b));
    }

    .mock-controls {
      display: flex;
      align-items: center;
      gap: 0.375rem;
      flex-wrap: wrap;
    }

    .mock-primary-btn {
      display: inline-flex;
      align-items: center;
      justify-content: center;
      padding: 0.25rem 0.625rem;
      font-size: 0.71875rem;
      font-weight: 600;
      background: var(--preview-primary, var(--scion-primary, #3b82f6));
      color: var(--preview-primary-text, var(--scion-primary-text, #ffffff));
      border-radius: var(--preview-radius-sm, var(--scion-radius-sm, 0.25rem));
      white-space: nowrap;
    }

    .mock-primary-hover-btn {
      display: inline-flex;
      align-items: center;
      justify-content: center;
      padding: 0.25rem 0.5rem;
      font-size: 0.6875rem;
      font-weight: 600;
      background: var(--preview-primary-hover, var(--scion-primary-hover, #2563eb));
      color: var(--preview-primary-text, var(--scion-primary-text, #ffffff));
      border-radius: var(--preview-radius-sm, var(--scion-radius-sm, 0.25rem));
      white-space: nowrap;
    }

    .mock-secondary-btn {
      display: inline-flex;
      align-items: center;
      justify-content: center;
      padding: 0.1875rem 0.5rem;
      font-size: 0.71875rem;
      font-weight: 500;
      background: var(--preview-bg-subtle, var(--scion-bg-subtle, #f1f5f9));
      color: var(--preview-text, var(--scion-text, #1e293b));
      border: 1px solid var(--preview-border, var(--scion-border, #e2e8f0));
      border-radius: var(--preview-radius-sm, var(--scion-radius-sm, 0.25rem));
      white-space: nowrap;
    }

    .mock-link {
      font-size: 0.71875rem;
      font-weight: 500;
      color: var(--preview-primary, var(--scion-primary, #3b82f6));
      text-decoration: underline;
    }

    .mock-badges {
      display: flex;
      flex-wrap: wrap;
      gap: 0.3125rem;
    }

    .mock-status-pill {
      display: inline-flex;
      align-items: center;
      padding: 0.125rem 0.4375rem;
      border-radius: 9999px;
      font-size: 0.65625rem;
      font-weight: 600;
      white-space: nowrap;
    }

    .mock-status-pill--success {
      background: var(--preview-badge-success-bg, var(--scion-badge-success-bg, #dcfce7));
      color: var(--preview-badge-success-text, var(--scion-badge-success-text, #166534));
    }

    .mock-status-pill--warning {
      background: var(--preview-badge-warning-bg, var(--scion-badge-warning-bg, #fef3c7));
      color: var(--preview-badge-warning-text, var(--scion-badge-warning-text, #92400e));
    }

    .mock-status-pill--danger {
      background: var(--preview-badge-danger-bg, var(--scion-badge-danger-bg, #fee2e2));
      color: var(--preview-badge-danger-text, var(--scion-badge-danger-text, #991b1b));
    }

    .mock-status-pill--primary {
      background: var(--preview-badge-primary-bg, var(--scion-badge-primary-bg, #dbeafe));
      color: var(--preview-badge-primary-text, var(--scion-badge-primary-text, #1e40af));
    }

    .mock-status-pill--neutral {
      background: var(--preview-badge-neutral-bg, var(--scion-badge-neutral-bg, #e2e8f0));
      color: var(--preview-badge-neutral-text, var(--scion-badge-neutral-text, #1e293b));
    }

    .mock-callout {
      background: var(--preview-callout-bg, var(--scion-warning-bg, #fffbeb));
      border: 1px solid var(--preview-callout-border, var(--scion-warning-border, #fcd34d));
      color: var(--preview-callout-text, var(--scion-warning-text, #92400e));
      border-radius: var(--preview-radius-sm, var(--scion-radius-sm, 0.25rem));
      padding: 0.375rem 0.5625rem;
      font-size: 0.6875rem;
      display: flex;
      align-items: center;
      gap: 0.375rem;
    }

    .mock-footer {
      padding: 0.4375rem 0.875rem;
      border-top: 1px solid var(--preview-border, var(--scion-border, #e2e8f0));
      background: var(--preview-bg-subtle, var(--scion-bg-subtle, #f1f5f9));
      font-size: 0.6875rem;
      color: var(--preview-text-muted, var(--scion-text-muted, #64748b));
      text-align: center;
    }
  `;

  private validLogoSrc(raw: string): string {
    const trimmed = raw.trim();
    if (!trimmed) return '';
    if (validateAssetUrlInput(trimmed) !== null) return '';
    return trimmed;
  }

  private paneStyleString(mode: 'light' | 'dark', tokens: BrandingSemanticTokens): string {
    const radii = resolvePreviewRadii(this.draft.corners);
    const fontStack = resolvePreviewFontStack(this.draft.font_sans);
    const scales = this.resolved.scales;
    const primaryTint =
      mode === 'light'
        ? scales.primary['50']
        : compositeAlphaHex(tokens.primary, 0.18, tokens.surface);

    const badge = (name: 'primary' | 'neutral' | 'success' | 'warning' | 'danger') => {
      const sc = scales[name];
      const lightBgKey = name === 'neutral' ? '200' : '100';
      return mode === 'light'
        ? { bg: sc[lightBgKey], text: sc['800'] }
        : { bg: compositeAlphaHex(sc['500'], 0.2, tokens.surface), text: sc['300'] };
    };
    const bSuccess = badge('success');
    const bWarning = badge('warning');
    const bDanger = badge('danger');
    const bPrimary = badge('primary');
    const bNeutral = badge('neutral');

    const calloutBg =
      mode === 'light'
        ? scales.warning['50']
        : compositeAlphaHex(scales.warning['500'], 0.15, tokens.surface);
    const calloutBorder =
      mode === 'light'
        ? scales.warning['300']
        : compositeAlphaHex(scales.warning['400'], 0.4, tokens.surface);
    const calloutText = mode === 'light' ? scales.warning['800'] : scales.warning['300'];

    return [
      `--preview-bg: ${tokens.bg}`,
      `--preview-bg-subtle: ${tokens.bg_subtle}`,
      `--preview-surface: ${tokens.surface}`,
      `--preview-surface-raised: ${tokens.surface_raised}`,
      `--preview-text: ${tokens.text}`,
      `--preview-text-secondary: ${tokens.text_secondary}`,
      `--preview-text-muted: ${tokens.text_muted}`,
      `--preview-border: ${tokens.border}`,
      `--preview-primary: ${tokens.primary}`,
      `--preview-primary-hover: ${tokens.primary_hover}`,
      `--preview-primary-active: ${tokens.primary_active}`,
      `--preview-primary-text: ${tokens.primary_text}`,
      `--preview-primary-tint: ${primaryTint}`,
      `--preview-badge-success-bg: ${bSuccess.bg}`,
      `--preview-badge-success-text: ${bSuccess.text}`,
      `--preview-badge-warning-bg: ${bWarning.bg}`,
      `--preview-badge-warning-text: ${bWarning.text}`,
      `--preview-badge-danger-bg: ${bDanger.bg}`,
      `--preview-badge-danger-text: ${bDanger.text}`,
      `--preview-badge-primary-bg: ${bPrimary.bg}`,
      `--preview-badge-primary-text: ${bPrimary.text}`,
      `--preview-badge-neutral-bg: ${bNeutral.bg}`,
      `--preview-badge-neutral-text: ${bNeutral.text}`,
      `--preview-callout-bg: ${calloutBg}`,
      `--preview-callout-border: ${calloutBorder}`,
      `--preview-callout-text: ${calloutText}`,
      `--preview-radius-sm: ${radii.sm}`,
      `--preview-radius: ${radii.base}`,
      `--preview-radius-lg: ${radii.lg}`,
      `--preview-font-sans: ${fontStack}`,
    ].join('; ');
  }

  private renderSummaryBadge(): TemplateResult {
    if (!this.resolved.hasCustomPalette) {
      return html`
        <span class="contrast-pill contrast-pill--neutral" data-preview-contrast-summary="stock">
          <sl-icon name="info-circle" aria-hidden="true"></sl-icon>
          Stock palette defaults
        </span>
      `;
    }
    if (this.resolved.syntaxErrors.length > 0) {
      return html`
        <span class="contrast-pill contrast-pill--warning" data-preview-contrast-summary="invalid">
          <sl-icon name="exclamation-triangle" aria-hidden="true"></sl-icon>
          Invalid color format
        </span>
      `;
    }
    if (this.resolved.summary.allPass) {
      return html`
        <span class="contrast-pill contrast-pill--success" data-preview-contrast-summary="pass">
          <sl-icon name="check-circle" aria-hidden="true"></sl-icon>
          WCAG AA Pass (${this.resolved.summary.passed}/${this.resolved.summary.total})
        </span>
      `;
    }
    const n = this.resolved.summary.failed;
    return html`
      <span class="contrast-pill contrast-pill--danger" data-preview-contrast-summary="fail">
        <sl-icon name="exclamation-triangle" aria-hidden="true"></sl-icon>
        WCAG AA Fail (${n} ${n === 1 ? 'issue' : 'issues'})
      </span>
    `;
  }

  private renderPane(mode: 'light' | 'dark'): TemplateResult {
    const tokens = mode === 'light' ? this.resolved.light : this.resolved.dark;
    const brandName = this.draft.name.trim() || 'Scion';
    const customName = brandName !== 'Scion';
    const rawSubtitle = this.draft.subtitle.trim();
    const subtitle = rawSubtitle || (customName ? '' : DEFAULT_BRAND_SUBTITLE);

    const lightLogo = this.validLogoSrc(this.draft.logo.light);
    const darkLogo = this.validLogoSrc(this.draft.logo.dark);
    const logoSrc = mode === 'light' ? lightLogo || darkLogo : darkLogo || lightLogo;
    const isCustomBrand = customName || Boolean(lightLogo) || Boolean(darkLogo);
    const showAttribution = isCustomBrand && this.draft.attribution !== 'hidden';
    const monogram = (Array.from(brandName)[0] ?? 'S').toUpperCase();

    return html`
      <div class="preview-pane-wrapper">
        <div class="pane-label-row">
          <span class="pane-label-left">
            <sl-icon name=${mode === 'light' ? 'sun' : 'moon'} aria-hidden="true"></sl-icon>
            ${mode === 'light' ? 'Light Mode' : 'Dark Mode'}
          </span>
          <span class="pane-readout">primary: ${tokens.primary} · bg: ${tokens.bg}</span>
        </div>
        <div
          class="preview-pane"
          data-preview-pane=${mode}
          style=${this.paneStyleString(mode, tokens)}
        >
          <div class="mock-app-shell">
            <div class="mock-sidebar">
              <div class="mock-brand">
                ${logoSrc
                  ? html`<img
                      class="mock-logo"
                      src=${logoSrc}
                      alt="${brandName} ${mode} logo preview"
                      referrerpolicy="no-referrer"
                    />`
                  : html`<span class="mock-monogram" aria-hidden="true">${monogram}</span>`}
                <div class="mock-brand-text">
                  <span class="mock-brand-name" data-preview-brand-name>${brandName}</span>
                  ${subtitle
                    ? html`<span class="mock-brand-subtitle" data-preview-subtitle
                        >${subtitle}</span
                      >`
                    : nothing}
                </div>
              </div>
              <div class="mock-nav-group" aria-hidden="true">Workspace</div>
              <div class="mock-nav-list" aria-hidden="true">
                <div class="mock-nav-item mock-nav-item--active">
                  <span class="mock-nav-dot"></span>Projects
                </div>
                <div class="mock-nav-item mock-nav-item--hover">
                  <span class="mock-nav-dot"></span>Agents
                </div>
                <div class="mock-nav-item"><span class="mock-nav-dot"></span>Brokers</div>
              </div>
              <div class="mock-nav-group" aria-hidden="true">Admin</div>
              <div class="mock-nav-list" aria-hidden="true">
                <div class="mock-nav-item"><span class="mock-nav-dot"></span>Appearance</div>
                <div class="mock-nav-item"><span class="mock-nav-dot"></span>Settings</div>
              </div>
            </div>

            <div class="mock-main" aria-hidden="true">
              <div class="mock-topbar">
                <span class="mock-topbar-title">Projects / core-api</span>
                <span class="mock-search">Filter agents…</span>
              </div>

              <div class="mock-body">
                <div class="mock-surface-card">
                  <div class="mock-card-head">
                    <p class="mock-heading">Agent Fleet</p>
                    <span class="mock-card-meta">3 active</span>
                  </div>
                  <p class="mock-copy">
                    Surfaces, borders, and text hierarchy automatically adapt from your palette.
                  </p>
                  <div class="mock-raised">
                    <span class="mock-raised-label">build-worker-01</span>
                    <span class="mock-raised-meta">Raised surface</span>
                  </div>
                  <div class="mock-controls">
                    <span class="mock-primary-btn">Create Agent</span>
                    <span class="mock-primary-hover-btn">Hover</span>
                    <span class="mock-secondary-btn">Logs</span>
                    <span class="mock-link">View details</span>
                  </div>
                </div>

                <div class="mock-badges" data-preview-status-badges>
                  <span class="mock-status-pill mock-status-pill--success">Running</span>
                  <span class="mock-status-pill mock-status-pill--warning">Degraded</span>
                  <span class="mock-status-pill mock-status-pill--danger">Failed</span>
                  <span class="mock-status-pill mock-status-pill--primary">Queued</span>
                  <span class="mock-status-pill mock-status-pill--neutral">Idle</span>
                </div>

                <div class="mock-callout" data-preview-callout>
                  <sl-icon name="exclamation-triangle" aria-hidden="true"></sl-icon>
                  <span>Broker quota at 85% — harmonized status callout sample.</span>
                </div>
              </div>
            </div>
          </div>

          ${showAttribution
            ? html`<div class="mock-footer" data-preview-attribution>Powered by Scion</div>`
            : nothing}
        </div>
      </div>
    `;
  }

  override render(): TemplateResult {
    return html`
      <section class="preview-card" aria-labelledby="branding-preview-heading">
        <div class="preview-header">
          <div class="preview-title-group">
            <h2 id="branding-preview-heading" class="preview-title">Live Preview</h2>
            <span class="preview-caption">
              Scoped Light and Dark preview of unsaved changes. Live Hub styling updates only after
              saving.
            </span>
          </div>
          ${this.renderSummaryBadge()}
        </div>

        <div class="preview-grid">${this.renderPane('light')} ${this.renderPane('dark')}</div>
      </section>
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-branding-preview': ScionBrandingPreview;
  }
}
