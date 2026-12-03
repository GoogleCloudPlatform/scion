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
 * Git Remote Display component
 *
 * Renders a git remote URL with trailing decorator icons:
 * - Workspace mode: folder (shared), diagram-3 (worktree per agent), or robot (clone per agent)
 *
 * Projects without a git remote render a plain-text mode: linked, empty
 * directory per agent, or hub-managed (shared) workspace.
 * - GitHub App status badge
 *
 * Used in both project detail and project list views.
 */

import { LitElement, html, css, nothing } from 'lit';
import { customElement, property } from 'lit/decorators.js';

import type { Project } from '../../shared/types.js';
import {
  isClonePerAgentWorkspace,
  isEmptyPerAgentWorkspace,
  isWorktreeWorkspace,
} from '../../shared/types.js';
import {
  getScmProviderEntry,
  parseScmRemote,
  scmRepoDisplayPath,
  scmRepoWebUrl,
  type ScmProvider,
} from '../../shared/scm.js';
import { FEATURE_FLAGS_CHANGED_EVENT, scmMultiProviderEnabled } from '../../utils/feature-flags.js';

const GITHUB_WEB_HOST = getScmProviderEntry('github').webHost;
const GITHUB_HOST_PATTERN = GITHUB_WEB_HOST.replace(/\./g, '\\.');
const LEGACY_GITHUB_SSH_RE = new RegExp(`^git@${GITHUB_HOST_PATTERN}:(.+?)(?:\\.git)?$`);
const LEGACY_GITHUB_HTTPS_RE = new RegExp(
  `^https?:\\/\\/(${GITHUB_HOST_PATTERN}\\/.+?)(?:\\.git)?$`
);
const LEGACY_GITHUB_BARE_RE = new RegExp(`^(${GITHUB_HOST_PATTERN}\\/.+?)(?:\\.git)?$`);

@customElement('scion-git-remote-display')
export class ScionGitRemoteDisplay extends LitElement {
  @property({ type: Object })
  project: Project | null = null;

  /** When true, prevents click events from propagating (useful inside clickable cards). */
  @property({ type: Boolean, attribute: 'stop-propagation' })
  stopPropagation = false;

  static override styles = css`
    :host {
      display: inline;
      font-family: var(--sl-font-mono, monospace);
      font-size: inherit;
      color: inherit;
    }

    .git-remote-display {
      display: inline;
    }

    a {
      color: inherit;
      text-decoration: none;
      transition: color var(--scion-transition-fast, 150ms ease);
    }

    a:hover {
      color: var(--scion-primary, #3b82f6);
      text-decoration: underline;
    }

    .decorator-icon {
      font-size: 0.875rem;
      vertical-align: middle;
      opacity: 0.7;
      margin-left: 0.375rem;
    }
  `;

  private boundOnFeatureFlagsChanged = (): void => {
    this.requestUpdate();
  };

  override connectedCallback(): void {
    super.connectedCallback();
    if (typeof window !== 'undefined') {
      window.addEventListener(FEATURE_FLAGS_CHANGED_EVENT, this.boundOnFeatureFlagsChanged);
    }
  }

  override disconnectedCallback(): void {
    super.disconnectedCallback();
    if (typeof window !== 'undefined') {
      window.removeEventListener(FEATURE_FLAGS_CHANGED_EVENT, this.boundOnFeatureFlagsChanged);
    }
  }

  private static legacyGitHubLink(remote: string): { url: string; display: string } | null {
    const sshMatch = remote.match(LEGACY_GITHUB_SSH_RE);
    if (sshMatch) {
      return {
        url: `https://${GITHUB_WEB_HOST}/${sshMatch[1]}`,
        display: `${GITHUB_WEB_HOST}/${sshMatch[1]}`,
      };
    }
    const httpsMatch = remote.match(LEGACY_GITHUB_HTTPS_RE);
    if (httpsMatch) return { url: `https://${httpsMatch[1]}`, display: httpsMatch[1] };
    const bareMatch = remote.match(LEGACY_GITHUB_BARE_RE);
    if (bareMatch) return { url: `https://${bareMatch[1]}`, display: bareMatch[1] };
    return null;
  }

  static remoteLink(
    remote: string
  ): { url: string; display: string; provider: ScmProvider } | null {
    if (!scmMultiProviderEnabled()) {
      const gh = ScionGitRemoteDisplay.legacyGitHubLink(remote);
      return gh ? { ...gh, provider: 'github' } : null;
    }

    const trimmed = remote.trim();
    if (!trimmed) return null;

    let parsed = parseScmRemote(trimmed);
    // Support bare host/path strings (e.g. "github.com/org/repo" or "gitlab.com/grp/repo")
    if (
      !parsed.ok &&
      parsed.error === 'invalid_remote' &&
      !trimmed.includes('://') &&
      !trimmed.includes(':')
    ) {
      parsed = parseScmRemote(`https://${trimmed}`);
    }
    if (!parsed.ok || !parsed.repo.provider) return null;

    const url = scmRepoWebUrl(parsed.repo);
    if (!url) return null;
    return {
      url,
      display: scmRepoDisplayPath(parsed.repo),
      provider: parsed.repo.provider,
    };
  }

  static gitHubLink(remote: string): { url: string; display: string } | null {
    if (!scmMultiProviderEnabled()) {
      return ScionGitRemoteDisplay.legacyGitHubLink(remote);
    }
    const link = ScionGitRemoteDisplay.remoteLink(remote);
    if (!link || link.provider !== 'github') return null;
    return { url: link.url, display: link.display };
  }

  private handleLinkClick(e: Event) {
    if (this.stopPropagation) e.stopPropagation();
  }

  override render() {
    if (!this.project) return nothing;

    const project = this.project;

    if (!project.gitRemote) {
      if (project.projectType === 'linked') return html`Linked project`;
      return html`${isEmptyPerAgentWorkspace(project)
        ? 'Empty directory per agent'
        : 'Hub-managed workspace'}`;
    }

    const remoteLink = ScionGitRemoteDisplay.remoteLink(project.gitRemote);
    const urlContent = remoteLink
      ? html`<a
          href="${remoteLink.url}"
          target="_blank"
          rel="noopener noreferrer"
          @click=${this.handleLinkClick}
          >${remoteLink.display}</a
        >`
      : project.gitRemote;

    // Unlabelled or unknown git modes get a clone per agent, matching the
    // hub's ResolveProjectSharingMode.
    const workspaceModeIcon = isClonePerAgentWorkspace(project)
      ? html`<sl-tooltip content="Clone per agent"
          ><sl-icon name="robot" class="decorator-icon"></sl-icon
        ></sl-tooltip>`
      : isWorktreeWorkspace(project)
        ? html`<sl-tooltip content="Worktree per agent"
            ><sl-icon name="diagram-3-fill" class="decorator-icon"></sl-icon
          ></sl-tooltip>`
        : html`<sl-tooltip content="Shared workspace"
            ><sl-icon name="folder-fill" class="decorator-icon"></sl-icon
          ></sl-tooltip>`;

    const isGitHubRemote = !remoteLink || remoteLink.provider === 'github';
    const githubIcon =
      project.githubInstallationId != null && isGitHubRemote
        ? html`<sl-tooltip content="GitHub App installed"
            ><sl-icon name="github" class="decorator-icon"></sl-icon
          ></sl-tooltip>`
        : nothing;

    return html`<span class="git-remote-display"
      >${urlContent}${workspaceModeIcon}${githubIcon}</span
    >`;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-git-remote-display': ScionGitRemoteDisplay;
  }
}
