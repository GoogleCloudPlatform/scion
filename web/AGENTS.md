# Scion Web Frontend - Agent Instructions

This document provides instructions for AI agents working on the Scion Web Frontend.

## Design Documents

Before making changes, review the relevant design documentation:

- **[Web Frontend Design](../.design/hosted/web-frontend-design.md)** - Architecture, technology stack, component patterns

## Experimental features

New experimental user-facing features must be launched behind a registered experiment (`pkg/experiments/registry.go`) and classified in `pkg/hub/test_admin_policy.go`; see `docs-site/src/content/docs/reference/experiments.md`. In `web/src/utils/feature-flags.ts`, insert new `*_FLAG` constants in alphabetical order with any `*Enabled()` helper directly below its flag (and keep `DEFAULT_ON_FLAGS` sorted alphabetically); `web/src/utils/feature-flags.test.ts` enforces this to avoid EOF merge conflicts. Browser-side flag values are user-editable and only affect presentation; if an experiment changes hub behaviour, register it with the server layer and check it in the hub (`requireExperiment` / `experimentEnabled`, updating `routeRegistrationExperiments` in `pkg/hub/experiments_helpers_test.go` and—when `LayerWeb` is also set—`pkg/hub/experiments_test.go` for routes gated in `New()`). Because `GET /api/v1/experiments` and project-page API shapes are locked by `TestPerfBudget_AgentEndpoints` (`pkg/hub/perf_budget_test.go`) and `web/e2e-perf/budgets/fixture.test.mjs`, registering or changing any `LayerWeb` experiment or project-page endpoint field requires refreshing `web/e2e-perf/budgets/fixture-schema.json` and updating `web/e2e-perf/budgets/fixture.mjs` (see `docs-repo/agents/sandbox-go-toolchain.md`); adding a `UATScope` also requires updating `FALLBACK_SCOPES` in `web/src/components/shared/token-list.ts`. Do not add ad-hoc `scion:feature:` string literals or new booleans to `/api/v1/settings/public`.

## Architecture Overview

The web frontend is a **client-side SPA** built with Lit web components. There is no Node.js server at runtime. The Go `scion` binary serves the compiled client assets and handles all server-side concerns (OAuth, sessions, SSE real-time events, API routing) via `pkg/hub/web.go` and `pkg/hub/events.go`.

Node.js and npm are used **only at build time** to compile and bundle client assets via Vite.

## Development Workflow

### Building and Running

```bash
cd web
npm install    # First time only, or after package.json changes

# Build client assets
npm run build

# Run the Go server with dev auth (from repository root)
scion server start --enable-hub --enable-web --dev-auth \
  --web-assets-dir ./web/dist/client
```

Dev auth bypasses OAuth and auto-creates a session with admin privileges. The `--web-assets-dir` flag loads assets from disk so you can rebuild and refresh without restarting the server.

### Using Vite Dev Server

For client-side development with hot module reload:

```bash
npm run dev
```

Note: The Vite dev server only serves client assets. API calls and SSE require the Go server to be running.

### Common Commands

| Command | Purpose |
|---------|---------|
| `npm run dev` | Start Vite dev server with hot reload |
| `npm run build` | Build client assets for production |
| `npm run build:dev` | Build client assets in development mode |
| `npm run test:move-sourcemaps` | Test `scripts/move-sourcemaps.mjs`, which the builds run to move source maps from `dist/client` (embedded and served) to `dist/sourcemaps` (not served) |
| `npm run lint` | Check for linting errors |
| `npm run lint:fix` | Auto-fix linting errors |
| `npm run format` | Format code with Prettier |
| `npm run typecheck` | Run TypeScript type checking |
| `npm run test` | Run Vitest test suite |

### Verifying Changes

After making changes, verify:

1. **Type checking passes:** `npm run typecheck`
2. **Linting passes:** `npm run lint`
3. **Tests pass:** `npm run test`
4. **Client builds:** `npm run build` followed by `npm run check:orphans` and `node scripts/check-bundle-budget.mjs` (or root `make web-budget`; both read `web/dist/client/.vite/manifest.json`—`web/bundle-budget.json` enforces `assets/main.js` raw and gzip limits, `entryClosure` gzip size, and chunk-structure rules, so any gzip overage fails the gate; lazy route closures such as `profile-shell`/`profile-nav` have no size limit). Keep route/redirect helpers imported by `src/client/main.ts` in zero-dep `src/client/*-routes.ts` leaf modules rather than `*-tabs.ts` dynamic-import registries so lazy chunks do not pull into `assets/main.js`'s `entryClosure`.

The full Vitest suite takes about 10 to 18 minutes in an agent container, more than a 10-minute foreground tool limit. Fresh `clone-per-agent` checkouts start without `web/node_modules` (run `npm ci` in `web/` first), and scratch `git worktree` checkouts omit untracked `node_modules` (symlink `web/node_modules` from the main checkout only when `cmp web/package-lock.json <main>/web/package-lock.json` succeeds, otherwise run `npm ci` in the worktree; never run `npm ci` or `npm install` through the link—it empties the main checkout's `node_modules`, so `rm web/node_modules` first). For fast lint iteration without wading through pre-existing warnings, run `npx eslint --quiet <touched-files>` (and `npx prettier --write` / `--check`) before final `npm run lint`. Run Vitest from `web/` (`cd web && npx vitest run ...`), not `npm --prefix web exec -- vitest` from the repo root (which skips `web/vitest.config.ts`). Run the touched test files first (`npx vitest run <files>`) and start the full suite in the background; in cgroup-capped containers on high-`nproc` hosts, cap workers (`npx vitest run --maxWorkers=2`) to avoid worker starvation. When moving or renaming UI panels, routes, selectors, or `web/src/client/` state, grep `web/e2e/`, `web/e2e-perf/`, `src/client/*.test.ts`, and cross-directory `vi.mock('<module>')` copies, and run full Vitest plus matching Playwright suites on route or `main.ts` edits. When retiring fields in `web/src/shared/types.ts` (not additive optional fields), run full Vitest (`--maxWorkers=2`), and when changing `admin-server-config` or page layouts, check sibling `admin-server-config` fixture builders and grep `web/e2e/` for layout-sensitive specs. When adding date/time formatting in `web/src/`, run `npx vitest run src/utils/format-scan.test.ts` (route formatting through `utils/time.ts`); when adding or removing files in `web/public/`, also run Go `TestRootLevelStaticFile_ListMatchesPublicDir` (`pkg/hub/web_test.go`). Use `vi.waitFor` (not fixed `setTimeout`) around dynamic `import()`, and in test files using `import type` with dynamic imports register the component in each `describe`'s `beforeAll` so `-t` isolation passes. Place cross-language Go/TS fixtures read by web tests under `pkg/<pkg>/testdata/` so they match `.github/workflows/ci.yml`'s `web_checks` regex (enforced by `web/src/utils/ci-web-checks-filter.test.ts`). When editing CSS or tokens, include `npx vitest run src/styles/theme.test.ts src/components/shared/chat/chat-theme-tokens.test.ts` alongside touched component tests (they scan all of `web/src/` for bare color/border-radius literals and undefined `--scion-*` tokens). When adding or editing `web/e2e/<suite>/`, invoke suite-scoped Playwright configs explicitly (`npx playwright test -c e2e/<suite>/playwright.config.ts`), run `npm run lint:e2e`, and register new suites in `web/eslint.config.mjs`, `web/e2e/tsconfig.eslint.json`, and (for CI suites) `matrix.suite` in `.github/workflows/web-e2e.yml`. `web/e2e/chat-mobile/playwright.config.ts` defaults to `workers: 1` across all 4 viewport projects; in agent containers pass targeted spec files and scale `--workers` to the container's core count (e.g., `--workers=2` on 2-core containers) to avoid multi-hour runs without triggering timing flakes. In containers where Vite's `webServer` hits `EMFILE` (`fs.inotify.max_user_instances`), run Playwright with `CHOKIDAR_USEPOLLING=1` (and set `server: { watch: null }` in Vite-backed `web/e2e/*/serve.mjs` scripts). Keep scratch Playwright configs/specs outside `web/` (or delete them before running Vitest) so they do not trip `web/src/utils/playwright-forbid-only.test.ts`, and do not overlap Playwright, full Vitest, or Go `pkg/hub` shard compiles on 2-core containers. Changes touching always-mounted shell components (`header.ts`, `nav.ts`, `app-shell.ts`) or repeated project-page items (e.g., eager `<sl-dropdown>` or `<sl-tooltip>`) can trip DOM count budgets; run `npm run test:e2e:perf-budgets` locally (~1 min in-container with system Chromium). When flipping any `LayerWeb` or browser-visible experiment to default-ON, proactively run `npm run test:e2e:perf-budgets`, run full Vitest, and grep `web/e2e/` for the flag name and affected selectors/labels before opening the upstream PR (see `docs-repo/agents/sandbox-go-toolchain.md` for Go-side experiment-flip guards). Repo-scanning tests in `web/src/utils/*.test.ts` also run on Windows CI, so normalize `node:path` `relative()` paths to `/` (`.split(sep).join('/')`). `npm run format:check` checks only `web/src/**`; run `npx prettier --check <touched-files>` for edits outside `web/src/` (such as `web/e2e-perf/`, where `npm run lint:e2e-perf` covers lint). `npm run typecheck` excludes `web/src/components/triggers/**/*.test.ts` and `web/e2e-perf/budgets/budgets.pw.ts`, so run Vitest to verify test-mock shapes. Vitest v4 rejects `--reporter=basic`; use `--reporter=verbose` when confirming named test failures during mutation checks. When running scratch Playwright configs/specs outside `web/`, set `NODE_PATH=/workspace/web/node_modules` (CJS) or add a minimal `{"type":"module"}` `package.json` + `node_modules` symlink (ESM). In detached git worktrees that build `./cmd/scion`, copy `web/dist` (`cp -a`) rather than symlinking it (`go:embed` rejects symlinked directories).

## Project Structure

```
web/
├── src/
│   ├── client/              # Browser-side code
│   │   ├── main.ts          # Client entry point, routing setup
│   │   ├── state.ts         # State manager with SSE subscriptions
│   │   └── sse-client.ts    # SSE client for real-time updates
│   ├── components/          # Lit web components
│   │   ├── index.ts         # Component exports
│   │   ├── app-shell.ts     # Main application shell (sidebar, header, content)
│   │   ├── shared/          # Reusable UI components
│   │   │   ├── index.ts         # Shared component exports
│   │   │   ├── nav.ts           # Sidebar navigation
│   │   │   ├── header.ts       # Top header bar with user menu
│   │   │   ├── breadcrumb.ts   # Breadcrumb navigation
│   │   │   ├── debug-panel.ts  # Debug panel component
│   │   │   └── status-badge.ts # Status indicator badges
│   │   └── pages/           # Page components
│   │       ├── home.ts          # Dashboard page
│   │       ├── login.ts         # OAuth login page
│   │       ├── agents.ts       # Agents list page
│   │       ├── agent-detail.ts # Agent details page
│   │       ├── projects.ts       # Projects list page
│   │       ├── project-detail.ts # Project details page
│   │       ├── terminal.ts     # Terminal/session page (xterm.js)
│   │       ├── unauthorized.ts # 401/403 page
│   │       └── not-found.ts    # 404 page
│   ├── styles/              # CSS theme and utilities
│   │   ├── theme.css        # CSS custom properties, light/dark mode
│   │   └── utilities.css    # Utility classes
│   └── shared/              # Shared types between components
│       └── types.ts         # Type definitions (User, Project, Agent, etc.)
├── public/                  # Static assets
│   └── assets/              # Built client assets (CSS, JS)
├── dist/                    # Build output (gitignored)
├── vite.config.ts           # Vite build configuration
├── tsconfig.json            # TypeScript configuration
└── package.json
```

## Technology Stack

- **Components:** Lit 3.x with TypeScript decorators
- **UI Library:** Shoelace 2.x
- **Build:** Vite for client-side bundling
- **Routing:** Client-side via History API (click interception in `main.ts`)
- **Terminal:** xterm.js for terminal sessions
- **Server:** Go (`scion` binary with `--enable-web`)

### Shoelace component registration

Shoelace components, themes and icons ship in the client bundle; the SPA shell loads nothing from a CDN. Every `sl-*` component the app renders must be registered by an import in `src/client/main.ts` (`import '@shoelace-style/shoelace/dist/components/<name>/<name>.js';`). An unregistered tag renders as an unknown, unstyled element, in dev and production alike. `src/client/shoelace-registration.test.ts` fails when a tag used in `src/` has no such import. Standalone Playwright fixtures (`web/e2e/*/fixture.ts`) do not load `src/client/main.ts` and must manually import any newly rendered `sl-*` components.

## Icon Reference

All icons use the Shoelace `<sl-icon>` component, which provides [Bootstrap Icons](https://icons.getbootstrap.com/). Use these consistently when building new UI features.

**Important:** Only icons listed in the `USED_ICONS` array in `scripts/copy-shoelace-icons.mjs` are included in production builds. When you add a new `<sl-icon name="...">` reference, you **must** also add the icon name to that array, then run `npm run copy:shoelace-icons`. Icons will render in dev mode but appear blank in production if this step is missed. Scope decorative `sl-icon` CSS rules to direct children (`> sl-icon`) or a class so nested `<sl-button>` prefix icons are not restyled.

### Resource Type Icons

| Resource Type | Icon Name | Usage |
|---------------|-----------|-------|
| **Agents** | `cpu` | Agent lists, detail pages, breadcrumbs, group members |
| **Projects** | `folder` | Navigation, dashboard, breadcrumbs |
| **Brokers** | `hdd-rack` | Navigation, broker lists, broker detail |
| **Users** | `people` | Navigation, user lists, user groups |
| **Groups** | `diagram-3` | Navigation, group lists, group detail |
| **Settings** | `gear` | Navigation, project settings |
| **Dashboard** | `house` | Navigation |
| **Console** | `grid-1x2` | Header mode switcher |
| **Skills** | `book` | Navigation, profile nav, skill list, detail header, create page, injected-skills panel |
| **Triggers** | `lightning-charge` | Project detail button, triggers page header, trigger and webhook lists (also used for the agent thinking state and the chat composer) |

### Project Variant Icons

| Variant | Icon Name | Usage |
|---------|-----------|-------|
| **Git-backed project** | `diagram-3` | Project lists, project detail header |
| **Hub-managed workspace** | `folder-fill` | Project lists, project detail header |
| **Empty state** | `folder2-open` | No-projects placeholder |

### Profile & Config Icons

| Resource Type | Icon Name | Usage |
|---------------|-----------|-------|
| **Environment Variables** | `terminal` | Profile nav, env var pages, dashboard |
| **Secrets** | `shield-lock` | Profile nav, secrets pages |

### Individual vs. Collection Icons

| Context | Icon Name | Usage |
|---------|-----------|-------|
| **Single user** | `person` | Group member lists |
| **User avatar** | `person-circle` | Header, profile nav |
| **User collection** | `people` | Navigation, admin pages |

### Common Action Icons

| Action | Icon Name | Usage |
|--------|-----------|-------|
| **Create/Add** | `plus-lg` | Create agent, add items |
| **Create project** | `folder-plus` | Create project action |
| **Back/Return** | `arrow-left-circle` | Return links |
| **Recent activity** | `clock-history` | Dashboard activity section |

## Page Title Registration

The `PAGE_TITLES` map in `web/src/components/app-shell.ts` controls the h1 header text displayed on each page. It maps route paths to display titles (e.g. `'/health': 'Health'`).

**When adding a new route, you MUST add an entry to PAGE_TITLES (or handle it in the pattern matches of getPageTitle()).** If a route is missing from both, the page header will display "Page Not Found" even though the page itself renders correctly. This is a common pitfall — the page works but the header is wrong, which confuses users.

## Key Patterns

### Creating Lit Components

Components use standard Lit patterns with TypeScript decorators:

```typescript
import { LitElement, html, css } from 'lit';
import { customElement, property } from 'lit/decorators.js';

@customElement('my-component')
export class MyComponent extends LitElement {
  @property({ type: String })
  myProp = 'default';

  static override styles = css`
    :host { display: block; }
  `;

  override render() {
    return html`<div>${this.myProp}</div>`;
  }
}
```

For in-app links in Lit templates, use plain `<a href="/...">` (`src/client/main.ts` intercepts clicks); do not add `@click` + `preventDefault()` + `navigateTo()`.

### Using Shoelace Components

```typescript
render() {
  return html`
    <sl-button variant="primary" @click=${() => this.handleClick()}>
      <sl-icon slot="prefix" name="plus-lg"></sl-icon>
      Create Agent
    </sl-button>

    <sl-badge variant="success">Running</sl-badge>
  `;
}
```

**ARIA state on an `sl-*` host is not exposed.** Shoelace sets the inner control's ARIA itself (for `sl-button`, only `role` and `aria-disabled`; `sl-radio-group` names its inner `<fieldset role="radiogroup">` from its `label` property via `aria-labelledby="label"`, so pass `label` and hide `::part(form-control-label)` visually as `profile-decisions.ts` does when no visible heading is wanted) and does not forward the host's, so `aria-pressed`, `aria-expanded`, `aria-checked` or `aria-label` on the host reaches no screen reader (enforced by `src/client/shoelace-aria-and-env.test.ts`). Shoelace 2.x form controls (`sl-input`, `sl-select`) are also not form-associated, so `<label for=...>` does not name them—use the `label` attribute. For toggle state use a native element, as `chat-space-rail.ts` does. Assert accessibility state through the accessibility tree (Playwright `getByRole('button', { pressed: true })`, `getByRole('radiogroup', { name })`), not through the host attribute: a test that checks the attribute passes while the control exposes nothing. Likewise, HappyDOM/Vitest does not register Shoelace overlays (`sl-dropdown`, `sl-menu`, `sl-dialog`) or simulate real slot assignment and animations; verify overlay keyboard and focus flows in Playwright against upgraded elements rather than adding production fallbacks for un-upgraded unit tests (for `sl-alert` toasts in Vitest, mock `utils/toast.js`).

**Guard dialog and drawer lifecycle handlers against bubbled popup events.** Shoelace `sl-select`, `sl-dropdown`, `sl-tooltip`, `sl-details`, and `sl-alert` emit bubbling, composed `sl-show` / `sl-after-show` / `sl-hide` / `sl-after-hide` events; on any `<sl-dialog>` or `<sl-drawer>` listener for these events, check `if (e.target !== e.currentTarget) return;` so closing a nested popup does not close or reset the outer container. On a custom element wrapping an `<sl-dialog>` in its shadow root (or re-dispatching the event), Shadow DOM retargeting makes `e.target === e.currentTarget` always true—check `e.composedPath()[0]` against `e.currentTarget` or the inner `SL-DIALOG` instead. New `<sl-dialog>` components must wire `DialogKeyboardController` and `keyboardSafeDialogStyles` (fast check: `npx vitest run src/components/shared/dialog-keyboard-guard.test.ts`). Suspend `<sl-dialog>` (`?open=${!overlay}`) while a sibling full-screen overlay is active so the two focus traps do not fight.

### Theme Variables

Use CSS custom properties with the `--scion-` prefix for consistent theming:

```css
:host {
  background: var(--scion-surface);
  color: var(--scion-text);
  border: 1px solid var(--scion-border);
  border-radius: var(--scion-radius);
}
```

### Dark Mode

Dark mode is handled automatically via CSS custom properties. The theme toggle in the navigation saves the preference to localStorage. Components should use the semantic color variables (e.g., `--scion-surface`, `--scion-text`) which automatically adjust for dark mode.

## Testing Real-Time (SSE) Events

Test scripts for validating real-time event delivery are in `web/test-scripts/`. These were used during the initial validation of the SSE pipeline and remain useful for regression testing.

| Script | Purpose |
|--------|---------|
| `sse-curl-test.sh` | Server-side SSE validation with curl (no browser) |
| `realtime-lifecycle-test.js` | Full browser test with Playwright screenshots |
| `screenshot-debug.js` | Debug tool for blank/broken pages |

### Quick SSE smoke test (no browser needed)

```bash
TOKEN=<dev-token> PROJECT_ID=<uuid> ./web/test-scripts/sse-curl-test.sh
```

### Full browser lifecycle test

```bash
PROJECT_ID=<uuid> TOKEN=<dev-token> node web/test-scripts/realtime-lifecycle-test.js
```

## Containerized / Sandboxed Environments

When working in a containerized or sandboxed agent environment (e.g., scion agents), keep these points in mind:

- **Vite dev server is available.** You can run `npm run dev` to start the Vite dev server for client-side development and visual inspection. API calls and SSE will not work without the Go backend.
- **Use `--dev-auth` for local testing.** When a Go server is available, `--dev-auth` bypasses OAuth and lets the dev-token holder sign in with a dev sign-in link (see [Browser authentication](#browser-authentication)), which is the simplest way to test the frontend end-to-end.
- **Go server** the golang server can be started as a background process, but OAuth flows cannot be used in a container.

### Tool pitfalls in sandboxed environments

- **Testing with Vitest.** Run `npm run test` to execute the Vitest test suite. Use the specific verification commands listed in [Common Commands](#common-commands) (`npm run typecheck`, `npm run lint`, `npm run test`) for full verification.
- **Never use `npx tsc`.** There is a completely unrelated npm package called `tsc` (v2.x) that `npx` will download and run instead of TypeScript's compiler. Always use `npm run typecheck` which invokes the correct local TypeScript binary via the project's package.json script.
- **TypeScript may not be installed globally.** Do not assume `tsc` or `./node_modules/.bin/tsc` are available. The project's `npm run typecheck` script is the only reliable way to type-check.
- **For CSS-only changes**, if `npm run typecheck` is unavailable, `npm run build` is the next best verification — Vite will surface any import or syntax errors during bundling.

## Tips for End-to-End Web Validation

These tips were collected during validation work and are useful for agents debugging or testing the web frontend against the Go backend.

### Server startup

- **Combined mode** runs the Hub API on the web port (default 8080). When `--enable-hub` and `--enable-web` are both set, there is no separate listener on port 9810. All API routes are at `http://localhost:8080/api/v1/`.
- **Runtime broker** must be enabled (`--enable-runtime-broker`) and linked to the project as a provider before agents can be created. With the co-located broker, use `POST /api/v1/projects/{id}/providers` with `{"brokerId":"<id>"}` to link.
- **Dev token** is printed in the server startup logs. Use it as `Authorization: Bearer scion_dev_...` for API calls.
- **`--web-assets-dir`** loads assets from disk so you can rebuild the frontend (`npm run build`) and refresh the browser without restarting the Go server.

### API gotchas

- **Agent status updates** use `POST /api/v1/agents/{id}/status`, not `PATCH`. The handler only accepts POST.
- **Agent creation response** wraps the agent under an `"agent"` key: `{ "agent": { "id": "...", ... }, "warnings": [...] }`.
- **SSE endpoint** (`/events?sub=...`) requires a session cookie, not a Bearer token. A Bearer request gets no session cookie. To get one with curl, request a dev sign-in code with `POST /auth/dev-launch` and the dev token, redeem it with a same-origin form POST and cookie jar (`curl -c jar.txt -X POST -H "Origin: http://localhost:8080" --data-urlencode "code=<code>" "http://localhost:8080/auth/dev-signin"`), then pass the jar with `-b jar.txt`.

### SSE event format

The SSE stream uses a single event type `update` with the subject embedded in the data payload:

```
event: update
data: {"subject":"project.xxx.agent.created","data":{"agentId":"...","projectId":"..."}}
```

The client `SSEClient` listens for `event: update` and the `StateManager` parses the `subject` field to route events. If the event type is changed or the subject is used as the SSE event type directly, the client will silently drop events.

### Browser testing with Playwright

- Use `waitUntil: 'domcontentloaded'` instead of `'networkidle'` — the SSE connection keeps the network perpetually active, so `networkidle` will time out.
- Chromium needs `--no-sandbox --disable-setuid-sandbox` flags in containerized environments.
- Agent containers have no Playwright browser bundle, and set `PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH=/usr/bin/chromium` automatically. Every Playwright config in `web/` (including `web/playwright.config.ts` / `e2e/harness/global-setup.ts`, `web/e2e/*/playwright*.config.ts`, and `web/e2e-perf/budgets/playwright.config.ts`) resolves Chromium via `web/playwright-chromium.ts` (`CHROMIUM_EXECUTABLE` -> `TERMINAL_OWNER_CHROMIUM` -> `PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH`), falling back to Playwright's installed browser bundle when none is set. In Chromium-only containers, pass `--project=chromium` or `E2E_BROWSERS=chromium` on multi-engine suites (e.g., `web/e2e/artifacts-review/`; grep `web/e2e/` for suite configs), and keep real-hub suites at `--workers=1` (as `web/playwright.config.ts` defaults) to avoid `409 revision_conflict` races. Wait for async loads to settle before asserting element absence or negative visibility.
- Console logging via `page.on('console', ...)` is essential for debugging SSE connection state — the `[SSE] Connected` log confirms the EventSource opened.
- To validate real-time updates: take a screenshot, make an API call, wait 2-3 seconds, take another screenshot. Compare visually.
- Mocked Playwright suites (`web/e2e/chat-mobile/`) intercept `/auth/me` and skip server-side `pageData.user` hydration; cover boot-time user preferences or feature flags with a real-hub Playwright spec.
- jsdom/HappyDOM cannot catch CSS animation cascade (`getComputedStyle`), browser input sanitization, native undo stacks, accessibility-tree exposure (`Accessibility.getFullAXTree`), or how trusted pointer, wheel and pinch input reaches passive listeners and `preventDefault`; cover masking/exact-bytes inputs, CSS-cascade contracts and input-handling changes with real-Chromium Playwright assertions that drive trusted input (`page.mouse`, or CDP `Input.dispatchMouseEvent`; ctrl+wheel emulates pinch), not synthetic `dispatchEvent` calls.
- With `@axe-core/playwright`, `AxeBuilder.include(['host', 'child'])` is treated as an iframe path and scans 0 shadow-DOM nodes—use a single host selector or `{ fromShadowDom: [...] }` and assert `results.passes.length > 0`. Note also that `axe-core` puts single-character contrast failures in `results.incomplete` rather than `results.violations` and skips disabled controls.
- Because `scion-app-shell` scrolls inside `<main>` rather than `document.body`, `page.screenshot({ fullPage: true })` clips at viewport height—size the viewport to fit tall pages or screenshot the inner page element. Avoid `position: sticky` inside `position: fixed` + `:host { display: contents }` shadow-root overlays (WebKit CI fails where Chromium-only containers pass; use a flex shell instead).
- Mocked Playwright scripts targeting `/admin/*` must mock `/api/v1/system/status` (`{ complete: true }`) and `/api/v1/auth/admin-status` (`{ isAdmin: true }`) to avoid redirects to `/onboarding` or `/`.
- For real-hub Playwright suites on a base commit with an unrelated Go compile break, `E2E_PREBUILT=1` (copying `/usr/local/bin/scion` to gitignored `build/scion`, removed afterward) tests freshly built `web/dist/client` without rebuilding Go.
- Because Playwright CI configs set `retries: CI ? 1 : 0`, checking only failed jobs (`conclusion == "failure"`) misses retried flakes; scan passing job logs for retry/flaky lines when measuring Playwright flake rates.

### Common failure modes

- **Blank page**: Check that web assets are built (`npm run build`) and the `--web-assets-dir` flag points to `web/dist/client`. Use `screenshot-debug.js` to see console errors and 404s.
- **SSE events not updating UI**: Check the SSE event type. The client only listens for `event: update`. If the server sends events with the subject as the type, they are silently dropped.
- **Agent delete not reflected**: The `onAgentsUpdated()` handler in `project-detail.ts` must run even when the state manager's agent map is empty (after the last agent is deleted).

## Browser-Based QA with Chrome DevTools MCP

When using the Chrome DevTools MCP tools (`take_screenshot`, `take_snapshot`, `click`, `fill`, etc.) to validate the web UI, follow these guidelines.

### Starting the Go server

1. **Settings must exist first.** The server requires `image_registry` in `~/.scion/settings.json` with `schema_version`. Create this before starting:
   ```json
   {
     "schema_version": "1",
     "image_registry": "dummy.registry.io"
   }
   ```
   Without `schema_version`, the settings file is silently ignored and the server exits with `image_registry is not configured`.

2. **Run the server with `&` in a regular Bash call**, not with `run_in_background`. Background tasks can be hard to retrieve output from. Instead:
   ```bash
   /tmp/scion-test server start --enable-hub --enable-web --dev-auth \
     --web-assets-dir ./web/dist/client --foreground 2>&1 &
   sleep 4
   ss -tlnp | grep 8080  # verify it's listening
   ```

3. **Load the dev token from its file.** Startup output shows the dev token file path instead of its value, as a command you can run:
   ```bash
   export SCION_DEV_TOKEN=$(cat '/home/user/.scion/dev-token')
   ```

4. **Build assets before starting the server**: Run `npm install && npm run build` in `web/` first. The server serves from `web/dist/client`.

### Browser authentication

- **Sign in with a dev sign-in link.** Dev auth no longer creates a session on the first page load; a request without a session goes to `/login`. Get a single-use link with `POST /auth/dev-launch` and the dev token (`Authorization: Bearer scion_dev_...`), then open the returned `signInPath` and click "Continue to sign in" (or submit a same-origin `POST /auth/dev-signin` with form-encoded `code`; see `pkg/hub/web_devsignin.go`, and `signInWithDevLink` in `web/e2e/harness/auth.ts` for a scripted version). On a fresh server home, every page then redirects to `/onboarding` until onboarding is completed.
- **For API calls via curl**, send the dev token as `Authorization: Bearer scion_dev_...` on each request. A request that carries an Authorization header gets no session, so no `scion_sess` cookie comes back.

### Taking screenshots and snapshots

- **Prefer `take_snapshot` (a11y tree) over `take_screenshot`** for finding element UIDs to interact with. Screenshots are for visual validation; snapshots give you the clickable UIDs.
- **Resize the viewport early.** The default headless viewport (800x600) is too small for most pages. Resize to at least 1024x800, or 1280x800 for full table views:
  ```
  resize_page(width=1280, height=800)
  ```
- **Save screenshots to `.scratch/`** with numbered, descriptive filenames (e.g., `01-initial-page.png`, `07-token-reveal.png`) to create a clear audit trail.
- **Read screenshots back** with the `Read` tool to visually inspect them — the tool renders images inline.

### Interacting with dialogs

- **Native `confirm()`/`alert()` dialogs block clicks.** When a component uses `confirm()` (e.g., revoke/delete actions), the `click` call will time out. This is expected. After the timeout error, call `handle_dialog` with `action: "accept"` (or `"dismiss"`) to proceed.
- **Shoelace `<sl-dialog>` modals** are part of the DOM and work normally with `click`/`fill` — they don't trigger the native dialog handler.

### Filling forms in Lit/Shoelace components

- **Use `fill` for `<sl-input>` fields** — it dispatches the correct input events.
- **Use `click` on `<sl-checkbox>` elements** — they toggle on click.
- **`<sl-select>` with a single option** may auto-select; verify via snapshot before filling.
- **After form submission**, take a snapshot to confirm the dialog closed and the list updated.

### Recommended QA workflow

1. Build assets (`npm run build`) and start the server
2. Resize viewport to 1280x800
3. Navigate to the target page, screenshot the initial state
4. Test the primary flow (e.g., create → reveal → list → revoke → delete)
5. Screenshot after each state transition
6. Test dark mode (click the theme toggle) and screenshot
7. Test mobile (resize to 480x800) and screenshot
8. All screenshots go in `.scratch/` for review
