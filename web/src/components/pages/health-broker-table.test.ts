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
 * Health dashboard runtime broker table (ptone/scion#3582).
 */

import { describe, it, expect, afterEach } from 'vitest';

import {
  ScionHealthBrokerTable,
  agentsCell,
  brokerHasProblem,
  healthCauses,
  healthCell,
  sortBrokers,
  storageCell,
  type HealthSummaryBroker,
  type HealthSummaryBrokerList,
} from './health-broker-table.js';
import { elementStyleRules } from './__fixtures__/css-rules.js';
import { contrast, over, resolver, themeTokens } from './__fixtures__/theme-contrast.js';

function broker(over: Partial<HealthSummaryBroker> = {}): HealthSummaryBroker {
  return {
    id: 'b1',
    name: 'alpha',
    version: '1.2.3',
    status: 'online',
    last_heartbeat: null,
    runtime: { type: 'docker', profile: 'docker' },
    workspace_storage: { backend: 'local' },
    agents: { running: 2, attention: 0 },
    ...over,
  };
}

function list(items: HealthSummaryBroker[], over: Partial<HealthSummaryBrokerList> = {}) {
  return { items, total: items.length, truncated: false, ...over };
}

const mounted: HTMLElement[] = [];

async function mount(
  brokers: HealthSummaryBrokerList | null,
  hubVersion = ''
): Promise<ShadowRoot> {
  const el = document.createElement('scion-health-broker-table') as ScionHealthBrokerTable;
  el.brokers = brokers;
  el.hubVersion = hubVersion;
  document.body.appendChild(el);
  mounted.push(el);
  await el.updateComplete;
  return el.shadowRoot as ShadowRoot;
}

function rows(root: ShadowRoot): HTMLTableRowElement[] {
  return [...root.querySelectorAll<HTMLTableRowElement>('tbody tr')];
}

function cell(row: Element, cls: string): string {
  return (row.querySelector(`td.${cls}`)?.textContent ?? '').replace(/\s+/g, ' ').trim();
}

afterEach(() => {
  while (mounted.length) mounted.pop()?.remove();
});

describe('scion-health-broker-table cells', () => {
  it('links the name to the broker detail page', async () => {
    const root = await mount(list([broker({ id: 'b/1', name: 'alpha' })]));
    const a = rows(root)[0]?.querySelector('td.name a');
    expect(a?.textContent?.trim()).toBe('alpha');
    expect(a?.getAttribute('href')).toBe('/brokers/b%2F1');
  });

  it('shows a dash when the broker reported no runtime', async () => {
    // A known hub version, so the only possible "unknown" would be the runtime cell's.
    const root = await mount(list([broker({ runtime: null })]), '1.2.3');
    expect(cell(rows(root)[0]!, 'runtime')).toBe('—');
    expect(root.textContent).not.toMatch(/unknown/);
    expect(root.textContent).not.toMatch(/✗/);
  });

  it('shows the runtime type of the default profile', async () => {
    const root = await mount(list([broker({ runtime: { type: 'kubernetes', profile: 'gke' } })]));
    expect(cell(rows(root)[0]!, 'runtime')).toBe('kubernetes');
  });

  it('shows never for a broker that never sent a heartbeat', async () => {
    const root = await mount(list([broker({ last_heartbeat: null })]));
    expect(cell(rows(root)[0]!, 'heartbeat')).toBe('never');
  });

  it('shows a relative age for a reported heartbeat', async () => {
    const root = await mount(
      list([broker({ last_heartbeat: new Date(Date.now() - 30_000).toISOString() })])
    );
    expect(cell(rows(root)[0]!, 'heartbeat')).toMatch(/ago$/);
  });

  it('shows NFS only on NFS-backed brokers', async () => {
    const root = await mount(
      list([
        broker({ id: 'l', name: 'a-local', workspace_storage: { backend: 'local' } }),
        broker({
          id: 'n',
          name: 'b-nfs',
          workspace_storage: { backend: 'nfs', nfs_healthy: true },
        }),
        broker({ id: 'u', name: 'c-unreported', workspace_storage: null }),
      ])
    );
    const byId = new Map(rows(root).map((r) => [r.dataset.brokerId, cell(r, 'storage')]));
    expect(byId.get('l')).toBe('local');
    expect(byId.get('n')).toBe('NFS ✓');
    expect(byId.get('u')).toBe('');
    const nfsRows = rows(root).filter((r) => /NFS/.test(r.textContent ?? ''));
    expect(nfsRows.map((r) => r.dataset.brokerId)).toEqual(['n']);
  });

  it('marks an unhealthy NFS share', () => {
    expect(
      storageCell(broker({ workspace_storage: { backend: 'nfs', nfs_healthy: false } }))
    ).toEqual({ text: 'NFS ✗', tone: 'bad' });
    expect(storageCell(broker({ workspace_storage: { backend: 'nfs' } }))).toEqual({
      text: 'NFS',
      tone: 'plain',
    });
  });

  it('shows running / needing attention, version and status', async () => {
    const root = await mount(list([broker({ agents: { running: 4, attention: 1 }, version: '' })]));
    const r = rows(root)[0]!;
    expect(cell(r, 'agents .counts')).toBe('4 / 1');
    const td = r.querySelector('td.agents')!;
    // Screen readers get the counts spelled out; the visual "4 / 1" is hidden from them.
    expect(td.querySelector('.counts')?.getAttribute('aria-hidden')).toBe('true');
    expect(td.querySelector('.visually-hidden')?.textContent?.trim()).toBe(
      '4 running, 1 needing attention'
    );
    expect(td.getAttribute('title')).toBe('4 running, 1 needing attention');
    expect(td.querySelector('.attention')?.classList.contains('tone-warn')).toBe(true);
    expect(cell(r, 'version')).toBe('—');
    expect(cell(r, 'status')).toBe('online');
  });
});

describe('scion-health-broker-table neutral values', () => {
  it('shows a dash in the agents cell when agents are not reported', async () => {
    const root = await mount(list([broker({ agents: undefined })]));
    expect(cell(rows(root)[0]!, 'agents')).toBe('—');
  });

  it('keeps the dash when agents is an empty object', async () => {
    const root = await mount(list([broker({ agents: {} })]));
    expect(cell(rows(root)[0]!, 'agents')).toBe('—');
  });

  it('shows zero attention without a warning tone', async () => {
    const root = await mount(list([broker({ agents: { running: 0, attention: 0 } })]));
    const r = rows(root)[0]!;
    expect(cell(r, 'agents .counts')).toBe('0 / 0');
    expect(r.querySelector('td.agents .attention')?.classList.contains('tone-warn')).toBe(false);
  });

  it('agentsCell needs both counts', () => {
    expect(agentsCell(broker({ agents: { running: 3 } }))).toBeNull();
    expect(agentsCell(broker({ agents: { running: 3, attention: 2 } }))).toEqual({
      running: 3,
      attention: 2,
      title: '3 running, 2 needing attention',
    });
  });

  it('shows a degraded broker as a problem with a warning status', async () => {
    const root = await mount(
      list([broker({ id: 'a', name: 'a' }), broker({ id: 'd', name: 'z', status: 'degraded' })])
    );
    expect(rows(root)[0]?.dataset.brokerId).toBe('d');
    expect(rows(root)[0]?.querySelector('td.status .tone-warn')?.textContent?.trim()).toBe(
      'degraded'
    );
  });

  it('renders no empty title attributes', async () => {
    const root = await mount(list([broker({ runtime: null, last_heartbeat: null })]));
    const r = rows(root)[0]!;
    expect(r.querySelector('td.runtime')?.hasAttribute('title')).toBe(false);
    expect(r.querySelector('td.heartbeat')?.hasAttribute('title')).toBe(false);
  });

  it('titles the runtime with its profile and the heartbeat with its instant', async () => {
    const at = '2026-10-06T11:59:30Z';
    const root = await mount(
      list([broker({ runtime: { type: 'docker', profile: 'fast' }, last_heartbeat: at })])
    );
    const r = rows(root)[0]!;
    expect(r.querySelector('td.runtime')?.getAttribute('title')).toBe('profile fast');
    expect(r.querySelector('td.heartbeat')?.getAttribute('title')).toBe(at);
  });
});

describe('scion-health-broker-table health', () => {
  it('shows a failing default runtime as degraded with its cause, while online', async () => {
    const root = await mount(
      list([broker({ health: { status: 'degraded', checks: { runtime: 'unavailable' } } })])
    );
    const r = rows(root)[0]!;
    expect(cell(r, 'health')).toBe('degraded: runtime unavailable');
    expect(r.querySelector('td.health .tone-warn')).not.toBeNull();
    expect(cell(r, 'status')).toBe('online');
    expect(r.querySelector('td.health')?.getAttribute('title')).toBe('runtime: unavailable');
  });

  it('shows not reported for an older broker, never healthy', async () => {
    for (const health of [null, undefined]) {
      const root = await mount(list([broker({ health })]));
      const r = rows(root)[0]!;
      expect(cell(r, 'health')).toBe('not reported');
      expect(r.querySelector('td.health .muted')).not.toBeNull();
      expect(r.querySelector('td.health .pill')).toBeNull();
      expect(r.querySelector('td.health')?.hasAttribute('title')).toBe(false);
    }
  });

  it('shows a healthy broker as healthy', async () => {
    const root = await mount(
      list([broker({ health: { status: 'healthy', checks: { docker: 'available' } } })])
    );
    const r = rows(root)[0]!;
    expect(cell(r, 'health')).toBe('healthy');
    expect(r.querySelector('td.health .tone-ok')).not.toBeNull();
  });

  it("greys an offline broker's health as last reported", async () => {
    const root = await mount(
      list([
        broker({
          status: 'offline',
          health: { status: 'degraded', checks: { runtime: 'unavailable' } },
        }),
      ])
    );
    const r = rows(root)[0]!;
    expect(cell(r, 'health')).toBe('last reported: degraded: runtime unavailable');
    expect(r.querySelector('td.health .muted.stale')).not.toBeNull();
    expect(r.querySelector('td.health .pill')).toBeNull();
  });

  it('marks an unhealthy report and lists every failing check by name', () => {
    const c = healthCell(
      broker({
        health: {
          status: 'unhealthy',
          checks: {
            runtime: 'unavailable',
            nfs_mounts: 'unhealthy',
            docker: 'available',
          },
        },
      })
    );
    expect(c.text).toBe('unhealthy: nfs_mounts unhealthy, runtime unavailable');
    expect(c.tone).toBe('bad');
    expect(c.title).toBe('docker: available\nnfs_mounts: unhealthy\nruntime: unavailable');
  });

  it('shows a degraded report without failing checks as its status alone', () => {
    expect(healthCell(broker({ health: { status: 'degraded' } })).text).toBe('degraded');
    expect(
      healthCauses({ status: 'healthy', checks: { nfs_mounts: 'healthy', layout: 'ok' } })
    ).toEqual([]);
  });

  it('does not treat unknown check values or unknown status as unhealthy', async () => {
    expect(
      healthCauses({
        status: 'degraded',
        checks: { docker: 'available', layout: 'unknown', runtime: 'unavailable' },
      })
    ).toEqual(['runtime unavailable']);
    expect(healthCauses({ status: 'healthy', checks: { layout: 'unknown' } })).toEqual([]);
    expect(
      brokerHasProblem(broker({ health: { status: 'healthy', checks: { layout: 'unknown' } } }))
    ).toBe(false);
    expect(brokerHasProblem(broker({ health: { status: 'unknown' } }))).toBe(false);

    const root = await mount(
      list([
        broker({
          id: 'u1',
          name: 'alpha',
          health: { status: 'healthy', checks: { docker: 'available', layout: 'unknown' } },
        }),
        broker({
          id: 'u2',
          name: 'beta',
          health: { status: 'unknown', checks: { layout: 'unknown' } },
        }),
      ])
    );
    const [r1, r2] = rows(root);
    expect(cell(r1!, 'health')).toBe('healthy');
    expect(r1!.querySelector('td.health .tone-ok')).not.toBeNull();
    expect(r1!.querySelector('td.health .health-hint')).toBeNull();
    expect(r1!.querySelector('td.health')?.getAttribute('title')).toBe(
      'docker: available\nlayout: not reported'
    );

    expect(cell(r2!, 'health')).toBe('not reported');
    expect(r2!.querySelector('td.health .muted')).not.toBeNull();
    expect(r2!.querySelector('td.health .tone-warn')).toBeNull();
    expect(r2!.querySelector('td.health .tone-bad')).toBeNull();
  });

  it('shows a scion doctor hint when the layout check is degraded', async () => {
    const root = await mount(
      list([
        broker({
          id: 'd1',
          name: 'alpha',
          health: { status: 'degraded', checks: { docker: 'available', layout: 'degraded' } },
        }),
        broker({
          id: 'ok1',
          name: 'beta',
          health: { status: 'healthy', checks: { docker: 'available', layout: 'ok' } },
        }),
      ])
    );
    const [rDegraded, rOk] = rows(root);
    expect(rDegraded!.dataset.brokerId).toBe('d1');
    expect(rDegraded!.querySelector('td.health .tone-warn')?.textContent?.trim()).toBe(
      'degraded: layout degraded'
    );
    expect(rDegraded!.querySelector('td.health .health-hint')?.textContent).toMatch(
      /Run\s+scion doctor\s+on the broker host/
    );
    expect(rDegraded!.querySelector('td.health')?.getAttribute('title')).toContain(
      'Run scion doctor on the broker host'
    );

    expect(rOk!.dataset.brokerId).toBe('ok1');
    expect(cell(rOk!, 'health')).toBe('healthy');
    expect(rOk!.querySelector('td.health .health-hint')).toBeNull();
    expect(rOk!.querySelector('td.health')?.getAttribute('title')).toBe(
      'docker: available\nlayout: ok'
    );
  });

  it('counts a degraded or unhealthy report as a problem, not a missing one', () => {
    expect(brokerHasProblem(broker({ health: { status: 'degraded' } }))).toBe(true);
    expect(brokerHasProblem(broker({ health: { status: 'unhealthy' } }))).toBe(true);
    expect(brokerHasProblem(broker({ health: { status: 'healthy' } }))).toBe(false);
    expect(brokerHasProblem(broker({ health: null }))).toBe(false);
    const sorted = sortBrokers([
      broker({ id: '1', name: 'alpha' }),
      broker({
        id: '2',
        name: 'zulu',
        health: { status: 'degraded', checks: { runtime: 'unavailable' } },
      }),
    ]);
    expect(sorted.map((b) => b.name)).toEqual(['zulu', 'alpha']);
  });

  it('places the Health column between Runtime and Workspace storage', async () => {
    const root = await mount(list([broker()]));
    const heads = [...root.querySelectorAll('thead th')].map((th) => th.textContent?.trim());
    expect(heads).toEqual([
      'Name',
      'Status',
      'Runtime',
      'Health',
      'Workspace storage',
      'Agents',
      'Version',
      'Last heartbeat',
    ]);
  });
});

describe('scion-health-broker-table ordering and truncation', () => {
  it('sorts problems first, then by name', () => {
    const sorted = sortBrokers([
      broker({ id: '1', name: 'delta' }),
      broker({ id: '2', name: 'charlie', status: 'offline' }),
      broker({ id: '3', name: 'alpha' }),
      broker({ id: '4', name: 'bravo', workspace_storage: { backend: 'nfs', nfs_healthy: false } }),
    ]);
    expect(sorted.map((b) => b.name)).toEqual(['bravo', 'charlie', 'alpha', 'delta']);
  });

  it('shows the truncation note only when truncated', async () => {
    const items = [broker({ id: '1' }), broker({ id: '2', name: 'beta' })];
    let root = await mount(list(items, { total: 140, truncated: true }));
    expect(root.querySelector('.note')?.textContent?.trim()).toBe('Showing 2 of 140');
    root = await mount(list(items));
    expect(root.querySelector('.note')).toBeNull();
  });

  it('shows an empty state with no brokers', async () => {
    for (const value of [null, list([])]) {
      const root = await mount(value);
      expect(root.querySelector('table')).toBeNull();
      expect(root.textContent).toMatch(/No runtime brokers registered/);
    }
  });
});

describe('scion-health-broker-table layout', () => {
  for (const n of [1, 2, 13]) {
    it(`renders ${n} broker(s) as rows of one table`, async () => {
      const items = Array.from({ length: n }, (_, i) =>
        broker({ id: `b${i}`, name: `broker-${String(i).padStart(2, '0')}` })
      );
      const root = await mount(list(items));
      expect(root.querySelectorAll('table')).toHaveLength(1);
      expect(rows(root)).toHaveLength(n);
      for (const r of rows(root)) expect(r.querySelectorAll('td')).toHaveLength(8);
      // No per-broker card that could grow to fill the row on its own.
      expect(root.querySelector('.broker-card, .broker-grid')).toBeNull();
    });
  }

  it('has no growing flex items and lets long names wrap', () => {
    const rules = elementStyleRules('scion-health-broker-table');
    for (const body of rules.values()) expect(body).not.toMatch(/flex(-grow)?:\s*1/);
    expect(rules.get('td.name') ?? '').toMatch(/overflow-wrap:\s*anywhere/);
  });

  it('uses theme tokens only, with no hex fallbacks', () => {
    const rules = elementStyleRules('scion-health-broker-table');
    for (const body of rules.values()) {
      expect(body).not.toMatch(/#[0-9a-f]{3,8}\b/i);
      for (const m of body.matchAll(/var\((--[\w-]+)/g)) expect(m[1]).toMatch(/^--scion-/);
    }
  });
});

// ---------------------------------------------------------------------------
// Contrast: resolve the colour tokens the table uses from theme.css, in the
// light theme and the dark theme, and check WCAG AA (4.5:1) against the card
// surface. Translucent badge backgrounds are composited onto the surface.
// ---------------------------------------------------------------------------

describe('scion-health-broker-table contrast', () => {
  const { light, dark } = themeTokens();
  const pairs: Array<[string, string | null]> = [
    ['--scion-text', null],
    ['--scion-text-muted', null],
    ['--scion-badge-success-text', '--scion-badge-success-bg'],
    ['--scion-badge-danger-text', '--scion-badge-danger-bg'],
    ['--scion-badge-warning-text', '--scion-badge-warning-bg'],
    ['--scion-badge-neutral-text', '--scion-badge-neutral-bg'],
  ];

  for (const [theme, vars] of [
    ['light', light],
    ['dark', dark],
  ] as const) {
    it(`passes AA in the ${theme} theme`, () => {
      const get = resolver(vars);
      const surface = get('--scion-surface');
      for (const [fg, bg] of pairs) {
        const back = bg ? over(get(bg), surface) : surface;
        const ratio = contrast(over(get(fg), back), back);
        expect(ratio, `${fg} on ${bg ?? '--scion-surface'}`).toBeGreaterThanOrEqual(4.5);
      }
    });
  }
});

describe('scion-health-broker-table version against the hub (ptone/scion#5972)', () => {
  it('marks a mismatched version and names the hub version', async () => {
    const root = await mount(
      list([
        broker({ id: 'old', name: 'old', version: 'v1.2.0', version_status: 'mismatch' }),
        broker({ id: 'new', name: 'new', version: 'v1.3.0', version_status: 'match' }),
        broker({ id: 'unrep', name: 'unrep', version: '', version_status: 'unknown' }),
      ]),
      'v1.3.0'
    );
    expect(root.querySelector('.hub-version-note')?.textContent?.replace(/\s+/g, ' ').trim()).toBe(
      'Hub: v1.3.0'
    );
    const status = (id: string): string | null | undefined =>
      root
        .querySelector(`tr[data-broker-id="${id}"] td.version [data-version-status]`)
        ?.getAttribute('data-version-status');
    expect(status('old')).toBe('mismatch');
    expect(status('new')).toBe('match');
    expect(status('unrep')).toBe('unknown');
  });

  it('shows the mixed and unknown hub copy', async () => {
    let root = await mount(list([broker({ version_status: 'unknown' })]), 'mixed');
    expect(root.querySelector('.hub-version-note')?.textContent).toContain(
      'mixed versions (upgrade in progress)'
    );
    root = await mount(list([broker({})]), '');
    expect(root.querySelector('.hub-version-note')?.textContent?.replace(/\s+/g, ' ').trim()).toBe(
      'Hub: unknown'
    );
    expect(
      root.querySelector('td.version [data-version-status]')?.getAttribute('data-version-status')
    ).toBe('unknown');
  });

  it('sorts an online mismatched or unknown-version broker with the problem rows when hub version is single known', () => {
    expect(brokerHasProblem(broker({ version_status: 'mismatch' }), 'v1.3.0')).toBe(true);
    expect(brokerHasProblem(broker({ version: '', version_status: 'unknown' }), 'v1.3.0')).toBe(
      true
    );
    expect(
      brokerHasProblem(broker({ version: 'unknown', version_status: 'unknown' }), 'v1.3.0')
    ).toBe(true);
    expect(brokerHasProblem(broker({ version: '', version_status: 'unknown' }), 'mixed')).toBe(
      false
    );
    expect(brokerHasProblem(broker({ version: '', version_status: 'unknown' }), '')).toBe(false);
    expect(brokerHasProblem(broker({ version: '', version_status: 'unknown' }), 'unknown')).toBe(
      false
    );
    expect(brokerHasProblem(broker({ version_status: 'unknown' }))).toBe(false);
    expect(brokerHasProblem(broker({ version_status: 'match' }), 'v1.3.0')).toBe(false);
    const sorted = sortBrokers(
      [
        broker({ id: 'a', name: 'a', version_status: 'match' }),
        broker({ id: 'u', name: 'u', version: 'unknown', version_status: 'unknown' }),
        broker({ id: 'z', name: 'z', version_status: 'mismatch' }),
      ],
      'v1.3.0'
    );
    expect(sorted.map((b) => b.id)).toEqual(['u', 'z', 'a']);
  });
});

describe('scion-health-broker-table storage layout mismatch', () => {
  /** The storage cell's markup without Lit's comment markers. */
  function storageMarkup(row: Element): string {
    return (row.querySelector('td.storage')?.innerHTML ?? '')
      .replace(/<!--[\s\S]*?-->/g, '')
      .replace(/\s+/g, ' ')
      .trim();
  }

  it('renders a row without differences as before', async () => {
    const root = await mount(
      list([
        broker({ id: 'a', name: 'a', workspace_storage: { backend: 'nfs', nfs_healthy: true } }),
        broker({
          id: 'b',
          name: 'b',
          workspace_storage: { backend: 'nfs', nfs_healthy: true, layout_mismatch: [] },
        }),
      ])
    );
    const [a, b] = rows(root);
    expect(cell(a, 'storage')).toBe('NFS ✓');
    expect(storageMarkup(b)).toBe(storageMarkup(a));
    expect(root.querySelector('.layout-mismatch')).toBeNull();
  });

  it('shows a layout mismatch pill with the redacted differences', async () => {
    const lines = [
      'nfs server: hub "filer", broker "user:pw123@filer"',
      'homes: hub "nfs", broker "local"',
    ];
    const root = await mount(
      list([
        broker({
          workspace_storage: { backend: 'nfs', nfs_healthy: true, layout_mismatch: lines },
        }),
      ])
    );
    const pill = root.querySelector('td.storage .layout-mismatch') as HTMLElement;
    expect(pill.textContent?.trim()).toBe('layout mismatch');
    expect(pill.classList.contains('tone-warn')).toBe(true);
    expect(pill.title).toBe(
      'nfs server: hub "filer", broker "***@filer"\nhomes: hub "nfs", broker "local"'
    );
    expect(root.querySelector('td.storage .visually-hidden')?.textContent).toContain(
      'homes: hub "nfs", broker "local"'
    );
    expect(root.querySelector('td.storage')?.innerHTML).not.toContain('pw123');
  });

  it('redacts a difference whose value contains an escaped quote', async () => {
    const root = await mount(
      list([
        broker({
          workspace_storage: {
            backend: 'nfs',
            nfs_healthy: true,
            layout_mismatch: ['nfs server: hub "filer", broker "user:p\\"w@filer"'],
          },
        }),
      ])
    );
    const pill = root.querySelector('td.storage .layout-mismatch') as HTMLElement;
    expect(pill.title).toBe('nfs server: hub "filer", broker "***@filer"');
    const hidden = root.querySelector('td.storage .visually-hidden')?.textContent ?? '';
    expect(hidden).toContain('nfs server: hub "filer", broker "***@filer"');
    expect(hidden).not.toContain('user:p');
    expect(pill.title).not.toContain('user:p');
    expect(root.querySelector('td.storage')?.innerHTML).not.toContain('user:p');
  });

  it('leaves problem detection and order unchanged', () => {
    const mismatched = broker({
      id: 'm',
      name: 'b-mismatch',
      workspace_storage: { backend: 'nfs', nfs_healthy: true, layout_mismatch: ['x'] },
    });
    expect(brokerHasProblem(mismatched)).toBe(false);
    const plain = broker({ id: 'p', name: 'a-plain' });
    expect(sortBrokers([mismatched, plain]).map((b) => b.id)).toEqual(['p', 'm']);
  });
});
