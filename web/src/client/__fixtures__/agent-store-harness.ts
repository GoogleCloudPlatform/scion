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
 * Test harness for the agent store: a fake EventSource the feed's real
 * SSE client connects through, an in-memory agent-list server honouring
 * `limit`/`cursor` (and `sort=updated` in the hub's order, with `totalCount`),
 * and a store wired to both with a real `StateManager` feed per connection.
 */

import { vi } from 'vitest';
import type { Agent } from '../../shared/types.js';
import type { ApiFetchOptions } from '../api.js';
import { AgentStore } from '../agent-store.js';
import type { AgentStoreOptions } from '../agent-store.js';
import { StateManager } from '../state.js';

type Listener = (event: Event) => void;

/** Stands in for `EventSource`: opened, fed and dropped by the test. */
export class FakeEventSource {
  static instances: FakeEventSource[] = [];

  readonly url: string;
  readyState = 0;
  closed = false;
  onopen: Listener | null = null;
  onerror: Listener | null = null;
  onmessage: Listener | null = null;
  private readonly listeners = new Map<string, Set<Listener>>();

  constructor(url: string | URL) {
    this.url = String(url);
    FakeEventSource.instances.push(this);
  }

  addEventListener(type: string, listener: Listener): void {
    let set = this.listeners.get(type);
    if (!set) {
      set = new Set();
      this.listeners.set(type, set);
    }
    set.add(listener);
  }

  removeEventListener(type: string, listener: Listener): void {
    this.listeners.get(type)?.delete(listener);
  }

  close(): void {
    this.closed = true;
    this.readyState = 2;
  }

  /** The browser's open signal. */
  open(): void {
    this.readyState = 1;
    this.onopen?.(new Event('open'));
  }

  /** Deliver one hub update on this stream. */
  emit(subject: string, data: unknown): void {
    const event = new MessageEvent('update', { data: JSON.stringify({ subject, data }) });
    for (const listener of Array.from(this.listeners.get('update') ?? [])) listener(event);
  }

  /** A live connection failing. */
  drop(): void {
    this.onerror?.(new Event('error'));
  }

  /** Subjects this stream subscribed to. */
  get subjects(): string[] {
    return new URL(this.url, 'http://localhost').searchParams.getAll('sub');
  }

  static latestOpen(): FakeEventSource {
    const live = FakeEventSource.instances.filter((es) => !es.closed);
    const latest = live[live.length - 1];
    if (!latest) throw new Error('no open EventSource');
    return latest;
  }
}

export function agent(id: string, extra: Partial<Agent> = {}): Agent {
  return {
    id,
    name: id,
    projectId: 'p1',
    template: 'default',
    phase: 'running',
    activity: 'idle',
    ...extra,
  };
}

interface Gate {
  promise: Promise<void>;
  release: () => void;
}

function gate(): Gate {
  let release = (): void => {};
  const promise = new Promise<void>((resolve) => {
    release = resolve;
  });
  return { promise, release };
}

function abortable(signal: AbortSignal | null | undefined): Promise<never> {
  return new Promise<never>((_resolve, reject) => {
    const fail = (): void => reject(new DOMException('aborted', 'AbortError'));
    if (signal?.aborted) fail();
    signal?.addEventListener('abort', fail);
  });
}

export interface AgentServer {
  /** Rows the server holds, in list order. Mutable. */
  agents: Agent[];
  /** Every request path, in order. */
  requests: string[];
  /** Status for the next responses; 200 serves pages. */
  status: number;
  /** Status for a sorted (probe) request, by path; undefined falls back to `status`. */
  sortedStatus?: ((path: string) => number | undefined) | undefined;
  /** `totalCount` of sorted pages, when set; otherwise the rows they page through. */
  totalCount?: number | undefined;
  /** Scope capabilities sent with each page. */
  scopeCapabilities?: Agent['_capabilities'];
  fetch: ReturnType<typeof vi.fn<(path: string, options: ApiFetchOptions) => Promise<Response>>>;
  /** How a project list page renders a row (the hub's omits `_messageability`). */
  projectRow?: (agent: Agent) => Agent;
  /**
   * The server-side filters a list request applies (ownership, label), from
   * its query parameters; unset lists every row of the scope.
   */
  listFilter?: ((agent: Agent, params: URLSearchParams) => boolean) | undefined;
  /** Hold every request until the returned release is called. */
  pause(): () => void;
  /**
   * Hold single-agent reads until the returned release is called. With
   * `ignoreAbort`, a held read still answers after its signal aborts, as a
   * response already on the wire would.
   */
  holdAgentReads(options?: { ignoreAbort?: boolean }): () => void;
  /** Walks started: unsorted list requests without a cursor, optionally for one path prefix. */
  walks(pathPrefix?: string): number;
  /** Probe requests (`sort=updated`), every page, optionally for one path prefix. */
  probes(pathPrefix?: string): number;
  /**
   * A broker heartbeat: set `updated` and `lastSeen` on every row (or the
   * given ids) to `at`, leaving the last activity time alone, as the hub does.
   */
  heartbeat(at: string, ids?: readonly string[]): void;
  /** Single-agent requests (`/api/v1/agents/{id}`), optionally for one id. */
  agentFetches(id?: string): number;
}

const SINGLE_AGENT = /^\/api\/v1\/agents\/([^/?]+)$/;

function isSorted(path: string): boolean {
  return new URL(path, 'http://localhost').searchParams.has('sort');
}

function ms(value: string | undefined): number {
  const parsed = value ? Date.parse(value) : NaN;
  return Number.isNaN(parsed) ? 0 : parsed;
}

/** The keys of a `view=compact` list item, as the hub's compact view emits them. */
export const COMPACT_KEYS = [
  'id',
  'slug',
  'name',
  'template',
  'projectId',
  'project',
  'projectSlug',
  'labels',
  'phase',
  'activity',
  'suspendReason',
  'suspendPolicy',
  'containerStatus',
  'message',
  'messageMode',
  'ancestry',
  'createdBy',
  'created',
  'updated',
  'lastActivityEvent',
  '_capabilities',
  '_messageability',
  'harness',
  'harnessVendor',
  'modelSize',
  'avatar',
  // Always sent by the hub (null when no delete is active or failed); rows
  // here that leave it out stand for a listing without the deletion view.
  'deletion',
] as const;

/** The compact keys the hub always emits; it omits the others when empty. */
const ALWAYS_EMITTED: ReadonlySet<string> = new Set([
  'id',
  'slug',
  'name',
  'projectId',
  'messageMode',
  'created',
  'updated',
  'lastActivityEvent',
  'deletion',
]);

/**
 * Whether `value` is empty as the store reads it (absent, null, or an empty
 * string, list or map), the values Go's `omitempty` drops.
 */
function isEmpty(value: unknown): boolean {
  if (value === undefined || value === null || value === '') return true;
  if (Array.isArray(value)) return value.length === 0;
  return typeof value === 'object' && Object.keys(value).length === 0;
}

/**
 * A row as the compact view lists it: its compact keys, and the creator's
 * name, with the empty values the hub omits left out.
 */
function compactRow(a: Agent): Agent {
  const row: Record<string, unknown> = {};
  const full = a as unknown as Record<string, unknown>;
  for (const key of COMPACT_KEYS) {
    const value = full[key];
    if (value === undefined || (!ALWAYS_EMITTED.has(key) && isEmpty(value))) continue;
    row[key] = value;
  }
  const creatorName = a.appliedConfig?.creatorName;
  if (creatorName) row.creatorName = creatorName;
  return row as unknown as Agent;
}

/**
 * The hub's `sort=updated` order, newest first: the last activity time when
 * set, else `updated`; ties on `created`, then id, both descending. A Go zero
 * time (`0001-01-01T00:00:00Z`) is how the hub writes an unset activity time.
 */
function compareUpdatedKey(a: Agent, b: Agent): number {
  const activity = (x: Agent): number =>
    x.lastActivityEvent?.startsWith('0001') ? 0 : ms(x.lastActivityEvent);
  const key = (x: Agent): number => activity(x) || ms(x.updated);
  return (
    key(b) - key(a) || ms(b.created) - ms(a.created) || (a.id < b.id ? 1 : a.id > b.id ? -1 : 0)
  );
}

export function createAgentServer(initial: Agent[] = []): AgentServer {
  let held: Gate | null = null;
  let heldReads: { gate: Gate; ignoreAbort: boolean } | null = null;
  const server: AgentServer = {
    agents: [...initial],
    requests: [],
    status: 200,
    fetch: vi.fn(async (path: string, options: ApiFetchOptions): Promise<Response> => {
      server.requests.push(path);
      const signal = options.signal;
      if (held) await Promise.race([held.promise, abortable(signal)]);
      if (signal?.aborted) throw new DOMException('aborted', 'AbortError');
      const url = new URL(path, 'http://localhost');
      const sorted = url.searchParams.get('sort') === 'updated';
      const compact = url.searchParams.get('view') === 'compact';
      const status = (sorted ? server.sortedStatus?.(path) : undefined) ?? server.status;
      const single = SINGLE_AGENT.exec(url.pathname)?.[1];
      if (single !== undefined && heldReads) {
        const reads = heldReads;
        await (reads.ignoreAbort
          ? reads.gate.promise
          : Promise.race([reads.gate.promise, abortable(signal)]));
        if (!reads.ignoreAbort && signal?.aborted) {
          throw new DOMException('aborted', 'AbortError');
        }
      }
      if (single !== undefined) {
        const found = server.agents.find((a) => a.id === decodeURIComponent(single));
        const ok = status >= 200 && status < 300 && found !== undefined;
        return {
          ok,
          status: ok ? 200 : found ? status : 404,
          json: () => Promise.resolve(found ? { ...found } : { error: 'not found' }),
        } as unknown as Response;
      }
      const limit = Number(url.searchParams.get('limit') ?? '50');
      const offset = Number(url.searchParams.get('cursor') ?? '0');
      const project = /^\/api\/v1\/projects\/([^/]+)\/agents$/.exec(url.pathname)?.[1];
      const scoped = project
        ? server.agents.filter((a) => a.projectId === decodeURIComponent(project))
        : server.agents;
      const filter = server.listFilter;
      const filtered = filter ? scoped.filter((a) => filter(a, url.searchParams)) : scoped;
      const rows = sorted ? [...filtered].sort(compareUpdatedKey) : filtered;
      const page = rows.slice(offset, offset + limit);
      const end = offset + page.length;
      const body = {
        // A copy, as a response would be: no object shared with the rows held.
        agents: page.map((a) => {
          const listed = project && server.projectRow ? server.projectRow(a) : a;
          return structuredClone(compact ? compactRow(listed) : listed);
        }),
        ...(end < rows.length ? { nextCursor: String(end) } : {}),
        ...(sorted ? { totalCount: server.totalCount ?? rows.length } : {}),
        ...(server.scopeCapabilities ? { _capabilities: server.scopeCapabilities } : {}),
      };
      return {
        ok: status >= 200 && status < 300,
        status,
        json: () => Promise.resolve(body),
      } as unknown as Response;
    }),
    holdAgentReads: (options = {}) => {
      const g = gate();
      heldReads = { gate: g, ignoreAbort: options.ignoreAbort ?? false };
      return () => {
        if (heldReads?.gate === g) heldReads = null;
        g.release();
      };
    },
    pause: () => {
      const g = gate();
      held = g;
      return () => {
        if (held === g) held = null;
        g.release();
      };
    },
    walks: (pathPrefix = '') =>
      server.requests.filter(
        (p) =>
          p.startsWith(pathPrefix) &&
          !p.includes('cursor=') &&
          !isSorted(p) &&
          !SINGLE_AGENT.test(new URL(p, 'http://localhost').pathname)
      ).length,
    probes: (pathPrefix = '') =>
      server.requests.filter((p) => p.startsWith(pathPrefix) && isSorted(p)).length,
    heartbeat: (at, ids) => {
      server.agents = server.agents.map((a) =>
        ids === undefined || ids.includes(a.id) ? { ...a, updated: at, lastSeen: at } : a
      );
    },
    agentFetches: (id) =>
      server.requests.filter((p) => {
        const match = SINGLE_AGENT.exec(new URL(p, 'http://localhost').pathname)?.[1];
        return match !== undefined && (id === undefined || decodeURIComponent(match) === id);
      }).length,
  };
  return server;
}

/** Stands in for `document`'s visibility. */
export class FakeVisibility extends EventTarget {
  visibilityState: 'visible' | 'hidden' = 'visible';

  set(state: 'visible' | 'hidden'): void {
    this.visibilityState = state;
    this.dispatchEvent(new Event('visibilitychange'));
  }
}

export interface Harness {
  store: AgentStore;
  server: AgentServer;
  /** Every feed the store created, oldest first. */
  feeds: StateManager[];
  /** Where window-level triggers are dispatched. */
  events: EventTarget;
  /** The page visibility the store's probes follow; visible at start. */
  visibility: FakeVisibility;
  /** The feed's current stream. */
  stream: () => FakeEventSource;
  /** Open the feed's current stream and let waiting walks proceed. */
  connect: () => Promise<void>;
  /** Deliver `project.<projectId>.agent.<type>` and flush the feed. */
  emitAgent: (type: string, data: Record<string, unknown>, projectId?: string) => Promise<void>;
}

/** Let promise chains and zero-delay timers run under fake timers. */
export async function settle(): Promise<void> {
  for (let i = 0; i < 20; i++) await vi.advanceTimersByTimeAsync(0);
}

/**
 * A store over an in-memory server with a real `StateManager` feed. Call
 * after `vi.useFakeTimers()`; stubs `EventSource` globally. Probe jitter is
 * zero unless `random` is passed, so a probe fires exactly every interval.
 */
export function createHarness(
  initial: Agent[] = [],
  options: Partial<AgentStoreOptions> = {}
): Harness {
  FakeEventSource.instances = [];
  vi.stubGlobal('EventSource', FakeEventSource);
  const server = createAgentServer(initial);
  const feeds: StateManager[] = [];
  const events = new EventTarget();
  const visibility = new FakeVisibility();
  const store = new AgentStore({
    fetch: server.fetch,
    visibility,
    random: (): number => 0.5,
    feedFactory: (): StateManager => {
      const feed = new StateManager();
      feeds.push(feed);
      return feed;
    },
    events,
    ...options,
  });
  const stream = (): FakeEventSource => FakeEventSource.latestOpen();
  return {
    store,
    server,
    feeds,
    events,
    visibility,
    stream,
    connect: async (): Promise<void> => {
      stream().open();
      await settle();
    },
    emitAgent: async (type, data, projectId = 'p1'): Promise<void> => {
      stream().emit(`project.${projectId}.agent.${type}`, data);
      await vi.advanceTimersByTimeAsync(100);
      await settle();
    },
  };
}
