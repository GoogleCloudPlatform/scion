/**
 * Section-level change detection for the admin settings saves
 * (ptone/scion#3922). A page keeps the payload it would send right after it
 * loaded (the baseline) and the revision of each settings section; a save
 * then sends only the sections the user changed, each whole, with
 * expected_revisions so the hub refuses a section another admin changed
 * since the page loaded (409 revision_conflict) instead of overwriting it.
 *
 * Payload paths are koanf paths: a nested key path such as
 * server.hub.public_url is the koanf key, as the hub's section registry
 * names them (GET /api/v1/admin/server-config/schema, sectionPathsFromSchema).
 */

type Json = unknown;

function isPlainObject(v: unknown): v is Record<string, unknown> {
  return typeof v === 'object' && v !== null && !Array.isArray(v);
}

/**
 * The leaves of a payload, keyed by dotted path. Descent stops at a path that
 * is itself a koanf path of a section (so a list such as admin_emails, or a
 * map section such as runtimes, is one leaf) and at any value that is not a
 * plain object. Undefined-valued leaves are skipped the way JSON.stringify
 * omits undefined object keys.
 */
export function payloadLeaves(
  payload: Record<string, unknown>,
  koanfPaths: ReadonlySet<string>
): Map<string, Json> {
  const out = new Map<string, Json>();
  const walk = (value: unknown, path: string): void => {
    if (path !== '' && value === undefined) return;
    if (path !== '' && (koanfPaths.has(path) || !isPlainObject(value))) {
      out.set(path, value);
      return;
    }
    if (!isPlainObject(value)) return;
    for (const [k, v] of Object.entries(value)) {
      walk(v, path === '' ? k : `${path}.${k}`);
    }
  };
  walk(payload, '');
  return out;
}

/**
 * The section a leaf belongs to: the section whose koanf path is the leaf, a
 * prefix of it, or (for a leaf above its koanf paths) below it; the longest
 * match wins. null when no section claims it.
 */
export function sectionOfPath(
  path: string,
  sectionKoanfPaths: Record<string, readonly string[]>
): string | null {
  let best: string | null = null;
  let bestLen = -1;
  for (const [section, paths] of Object.entries(sectionKoanfPaths)) {
    for (const kp of paths) {
      const match = kp === path || path.startsWith(`${kp}.`) || kp.startsWith(`${path}.`);
      if (match && kp.length > bestLen) {
        best = section;
        bestLen = kp.length;
      }
    }
  }
  return best;
}

/** Sets value at a dotted path, creating the parent objects. */
function setAtPath(target: Record<string, unknown>, path: string, value: unknown): void {
  const segs = path.split('.');
  let node = target;
  for (const seg of segs.slice(0, -1)) {
    if (!isPlainObject(node[seg])) node[seg] = {};
    node = node[seg] as Record<string, unknown>;
  }
  const last = segs[segs.length - 1];
  if (last !== undefined) node[last] = value;
}

/**
 * Stable JSON for comparison (object keys sorted at every level), matching
 * JSON.stringify's treatment of undefined: undefined object keys are omitted
 * and undefined array elements serialize as null.
 */
function stable(value: unknown): string {
  if (Array.isArray(value)) {
    return `[${Array.from(value, (item) => (item === undefined ? 'null' : stable(item))).join(',')}]`;
  }
  if (isPlainObject(value)) {
    return `{${Object.keys(value)
      .filter((k) => value[k] !== undefined)
      .sort()
      .map((k) => `${JSON.stringify(k)}:${stable(value[k])}`)
      .join(',')}}`;
  }
  return JSON.stringify(value);
}

/**
 * The revision to send for each section, from GET section_metadata: the
 * stored revision for a section with a row (source "db"), 0 for a section
 * with no row (create-only: a row created meanwhile conflicts).
 */
export function revisionsFromMetadata(
  metadata: Record<string, { source?: string; revision?: number }> | null | undefined
): Record<string, number> {
  const out: Record<string, number> = {};
  for (const [section, meta] of Object.entries(metadata ?? {})) {
    if (!meta) continue;
    out[section] = meta.source === 'db' && typeof meta.revision === 'number' ? meta.revision : 0;
  }
  return out;
}

export interface DirtyPayload {
  /** The leaves of every changed section (whole) and every changed unmapped leaf. */
  payload: Record<string, unknown>;
  /** Changed sections, sorted. */
  sections: string[];
  /** Revision per changed section that has a known revision. */
  expectedRevisions: Record<string, number>;
}

/**
 * Compares the payload a save would send with the baseline taken at load,
 * section by section, and returns only the changed sections (each with all
 * of its current leaves) plus their expected revisions.
 */
export function dirtySectionsPayload(
  current: Record<string, unknown>,
  baseline: Record<string, unknown>,
  sectionKoanfPaths: Record<string, readonly string[]>,
  revisions: Record<string, number>
): DirtyPayload {
  const koanf = new Set(Object.values(sectionKoanfPaths).flat());
  const now = payloadLeaves(current, koanf);
  const before = payloadLeaves(baseline, koanf);

  const bySection = new Map<string | null, { now: Map<string, Json>; before: Map<string, Json> }>();
  const bucket = (s: string | null) => {
    let b = bySection.get(s);
    if (!b) {
      b = { now: new Map(), before: new Map() };
      bySection.set(s, b);
    }
    return b;
  };
  for (const [p, v] of now) bucket(sectionOfPath(p, sectionKoanfPaths)).now.set(p, v);
  for (const [p, v] of before) bucket(sectionOfPath(p, sectionKoanfPaths)).before.set(p, v);

  const payload: Record<string, unknown> = {};
  const sections: string[] = [];
  for (const [section, b] of bySection) {
    if (section === null) {
      // Leaves no section claims: send each one that changed or appeared.
      // A leaf that disappeared since load is not sent (it has no value to
      // send); the page's payload builder never drops an unmapped leaf
      // today, so this does not arise.
      for (const [p, v] of b.now) {
        if (!b.before.has(p) || stable(b.before.get(p)) !== stable(v)) setAtPath(payload, p, v);
      }
      continue;
    }
    const changed =
      b.now.size !== b.before.size ||
      [...b.now].some(([p, v]) => !b.before.has(p) || stable(b.before.get(p)) !== stable(v));
    if (!changed) continue;
    sections.push(section);
    for (const [p, v] of b.now) setAtPath(payload, p, v);
  }
  sections.sort();
  const expectedRevisions: Record<string, number> = {};
  for (const s of sections) {
    const rev = revisions[s];
    if (typeof rev === 'number') expectedRevisions[s] = rev;
  }
  return { payload, sections, expectedRevisions };
}

/**
 * DB-only top-level payload sections that have no `koanf_paths` in the schema
 * registry (`GET /api/v1/admin/server-config/schema`), so their top-level key
 * in a filtered payload is the section name itself.
 */
const DB_ONLY_PAYLOAD_SECTIONS: ReadonlySet<string> = new Set([
  'agent_limits',
  'artifacts',
  'home_storage',
]);

/**
 * Filters a server-config PUT payload down to the dotted koanf keys/prefixes
 * owned by the active page scope (`allowedKeys`).
 *
 * - Keeps any value whose dotted path matches an entry in `allowedKeys`
 *   (exact match `path === key` or descendant `path.startsWith(key + '.')`).
 * - Drops empty intermediate plain objects created by filtering out all of
 *   their children, while preserving an explicit empty object at an allowed
 *   key (e.g. `runtimes: {}`, `profiles: {}`, `harness_configs: {}`).
 * - Filters `expected_revisions` so only sections that still have at least
 *   one key in the filtered payload are included.
 */
export function filterPayloadToScope(
  payload: Record<string, unknown>,
  allowedKeys: readonly string[],
  sectionKoanfPaths?: Record<string, readonly string[]> | null
): Record<string, unknown> {
  const exactOrPrefix = (path: string): boolean =>
    allowedKeys.some((k) => path === k || path.startsWith(`${k}.`));
  const hasDescendant = (path: string): boolean =>
    allowedKeys.some((k) => k.startsWith(`${path}.`));

  const filterObj = (
    obj: Record<string, unknown>,
    prefix: string
  ): Record<string, unknown> | undefined => {
    const out: Record<string, unknown> = {};
    for (const [k, v] of Object.entries(obj)) {
      if (prefix === '' && k === 'expected_revisions') continue;
      if (v === undefined) continue;
      const path = prefix === '' ? k : `${prefix}.${k}`;
      if (exactOrPrefix(path)) {
        out[k] = v;
        continue;
      }
      if (hasDescendant(path) && isPlainObject(v)) {
        const sub = filterObj(v, path);
        if (sub && Object.keys(sub).length > 0) {
          out[k] = sub;
        }
      }
    }
    return out;
  };

  const filtered = filterObj(payload, '') ?? {};

  const rawRevs = payload.expected_revisions;
  if (isPlainObject(rawRevs)) {
    const keptSections = new Set<string>();
    if (sectionKoanfPaths) {
      const koanf = new Set(Object.values(sectionKoanfPaths).flat());
      for (const leafPath of payloadLeaves(filtered, koanf).keys()) {
        const sec = sectionOfPath(leafPath, sectionKoanfPaths);
        if (sec) keptSections.add(sec);
      }
    }
    // DB-only top-level sections have no KoanfPaths in the schema registry.
    for (const topKey of Object.keys(filtered)) {
      if (DB_ONLY_PAYLOAD_SECTIONS.has(topKey)) {
        keptSections.add(topKey);
      }
    }
    const filteredRevs: Record<string, number> = {};
    for (const [sec, rev] of Object.entries(rawRevs as Record<string, number>)) {
      if (
        keptSections.has(sec) ||
        (!sectionKoanfPaths && allowedKeys.some((k) => k === sec || k.startsWith(`${sec}.`)))
      ) {
        filteredRevs[sec] = rev;
      }
    }
    if (Object.keys(filteredRevs).length > 0) {
      filtered.expected_revisions = filteredRevs;
    }
  }

  return filtered;
}
