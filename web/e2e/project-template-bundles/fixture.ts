// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

import '../../src/styles/theme.css';
import '@shoelace-style/shoelace/dist/themes/light.css';
import { setBasePath } from '@shoelace-style/shoelace/dist/utilities/base-path.js';
setBasePath('/shoelace');

import '@shoelace-style/shoelace/dist/components/alert/alert.js';
import '@shoelace-style/shoelace/dist/components/badge/badge.js';
import '@shoelace-style/shoelace/dist/components/button/button.js';
import '@shoelace-style/shoelace/dist/components/button-group/button-group.js';
import '@shoelace-style/shoelace/dist/components/checkbox/checkbox.js';
import '@shoelace-style/shoelace/dist/components/details/details.js';
import '@shoelace-style/shoelace/dist/components/dialog/dialog.js';
import '@shoelace-style/shoelace/dist/components/divider/divider.js';
import '@shoelace-style/shoelace/dist/components/dropdown/dropdown.js';
import '@shoelace-style/shoelace/dist/components/icon/icon.js';
import '@shoelace-style/shoelace/dist/components/icon-button/icon-button.js';
import '@shoelace-style/shoelace/dist/components/input/input.js';
import '@shoelace-style/shoelace/dist/components/menu/menu.js';
import '@shoelace-style/shoelace/dist/components/menu-item/menu-item.js';
import '@shoelace-style/shoelace/dist/components/option/option.js';
import '@shoelace-style/shoelace/dist/components/radio-button/radio-button.js';
import '@shoelace-style/shoelace/dist/components/radio-group/radio-group.js';
import '@shoelace-style/shoelace/dist/components/select/select.js';
import '@shoelace-style/shoelace/dist/components/spinner/spinner.js';
import '@shoelace-style/shoelace/dist/components/tab/tab.js';
import '@shoelace-style/shoelace/dist/components/tab-group/tab-group.js';
import '@shoelace-style/shoelace/dist/components/tab-panel/tab-panel.js';
import '@shoelace-style/shoelace/dist/components/tag/tag.js';
import '@shoelace-style/shoelace/dist/components/textarea/textarea.js';
import '@shoelace-style/shoelace/dist/components/tooltip/tooltip.js';

import {
  PROJECT_APPLICATIONS_FLAG,
  PROJECT_TEMPLATE_BUNDLES_FLAG,
  setFeatureFlag,
} from '../../src/utils/feature-flags.js';
import '../../src/components/pages/project-detail.js';
import '../../src/components/pages/project-create.js';
import '../../src/components/pages/settings.js';
import type { PageData } from '../../src/shared/types.js';

const params = new URLSearchParams(window.location.search);
const page = params.get('page') || 'detail';
const flagOn = params.get('flag') !== 'off';
const appFlagOn = params.get('appFlag') === 'on';
const role = params.get('role') || 'owner';
const projectId = params.get('projectId') || 'proj-p5-1';

setFeatureFlag(PROJECT_TEMPLATE_BUNDLES_FLAG, flagOn);
setFeatureFlag(PROJECT_APPLICATIONS_FLAG, appFlagOn);

// Mirror main.ts SPA navigation listener for nav-click events in the fixture.
document.addEventListener('nav-click', (e: Event) => {
  const path = (e as CustomEvent<{ path?: string }>).detail?.path;
  if (path) {
    window.history.pushState({}, '', path);
  }
});

const pageData: PageData = {
  path:
    page === 'create'
      ? '/projects/new'
      : page === 'settings'
        ? '/settings'
        : `/projects/${projectId}`,
  title: page === 'create' ? 'New Project' : page === 'settings' ? 'Hub Resources' : 'Project',
  user: {
    id: 'e2e-user',
    email: 'e2e-user@example.com',
    name: 'E2E User',
    role: role === 'admin' ? 'admin' : 'member',
  },
};

if (page === 'create') {
  const el = document.createElement('scion-page-project-create') as HTMLElement & {
    pageData: PageData | null;
  };
  el.pageData = pageData;
  document.body.append(el);
} else if (page === 'settings') {
  const el = document.createElement('scion-page-settings') as HTMLElement & {
    pageData: PageData | null;
  };
  el.pageData = pageData;
  document.body.append(el);
} else {
  const el = document.createElement('scion-page-project-detail') as HTMLElement & {
    projectId: string;
    pageData: PageData | null;
  };
  el.projectId = projectId;
  el.pageData = pageData;
  document.body.append(el);
}
