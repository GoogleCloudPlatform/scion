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

import { defineConfig, type Plugin } from 'vite';
import { readFileSync } from 'fs';
import { createRequire } from 'node:module';
import { resolve } from 'path';

// Ship the license from the installed font package alongside the font.
// Files in public/ would require a new root-level route in the Hub.
function googleSansLicensePlugin(): Plugin {
    return {
        name: 'google-sans-license',
        apply: 'build',
        buildStart() {
            const license = createRequire(import.meta.url).resolve('@fontsource-variable/google-sans/LICENSE');
            this.emitFile({
                type: 'asset',
                fileName: 'assets/google-sans-LICENSE.txt',
                source: readFileSync(license),
            });
        },
    };
}

/**
 * When running behind the Scion hub proxy, the proxy strips the
 * base-path prefix from incoming requests before forwarding them
 * to Vite. But Vite's `base` config makes it expect the prefix on
 * all incoming requests. This middleware re-adds the prefix so
 * Vite can function with its `base` set correctly (which ensures
 * HTML asset URLs and dynamic-import paths all include the prefix
 * for the browser).
 *
 * Flow:
 *   Browser → hub/.../proxy/src/main.ts
 *   Hub proxy strips prefix → Vite receives /src/main.ts
 *   This middleware prepends prefix → /api/v1/.../proxy/src/main.ts
 *   Vite (base = prefix) serves the file normally.
 */
function proxyPrefixRestorePlugin(): Plugin {
    const proxyBase = process.env.PROXY_BASE_PATH; // e.g. /api/v1/agents/.../proxy/
    if (!proxyBase) {
        return { name: 'proxy-prefix-restore-noop' };
    }

    // Strip trailing slash for prefix matching
    const prefix = proxyBase.replace(/\/$/, '');

    return {
        name: 'proxy-prefix-restore',
        configureServer(server) {
            // Must run before Vite's own middleware (use unshift-style
            // by returning a function from configureServer — Vite calls
            // the returned function *after* its internal middleware is
            // installed). Instead, we hook via server.middlewares.use
            // at plugin apply time which runs *before* Vite internals.
            server.middlewares.use((req, _res, next) => {
                // If the URL already has the prefix (shouldn't happen
                // through the hub proxy, but guard against double-prefix)
                if (req.url?.startsWith(prefix)) {
                    next();
                    return;
                }
                // Re-add the prefix so Vite's base-path routing works
                req.url = prefix + (req.url || '/');
                // Also fix req.originalUrl if present
                if (req.originalUrl && !req.originalUrl.startsWith(prefix)) {
                    req.originalUrl = prefix + req.originalUrl;
                }
                next();
            });
        },
    };
}

/**
 * Vite plugin that returns empty JSON arrays for /api/* routes
 * when running without the Go backend. This lets page components
 * render their empty states instead of JSON parse errors.
 */
function mockApiPlugin(): Plugin {
    const proxyBase = process.env.PROXY_BASE_PATH;
    // When behind proxy, mock API paths are prefixed
    const apiPrefix = proxyBase ? proxyBase.replace(/\/$/, '') + '/api/v1/' : '/api/v1/';
    const authMePrefix = proxyBase ? proxyBase.replace(/\/$/, '') + '/auth/me' : '/auth/me';
    const authProvidersPrefix = proxyBase ? proxyBase.replace(/\/$/, '') + '/auth/providers' : '/auth/providers';
    const authDebugPrefix = proxyBase ? proxyBase.replace(/\/$/, '') + '/auth/debug' : '/auth/debug';

    return {
        name: 'mock-api',
        configureServer(server) {
            server.middlewares.use((req, res, next) => {
                if (req.url === authMePrefix) {
                    res.setHeader('Content-Type', 'application/json');
                    res.statusCode = 200;
                    res.end(JSON.stringify({
                        id: 'dev-user',
                        email: 'dev@scion.local',
                        displayName: 'Dev User',
                    }));
                    return;
                }
                if (req.url === authProvidersPrefix) {
                    res.setHeader('Content-Type', 'application/json');
                    res.statusCode = 200;
                    res.end(JSON.stringify({ google: true, github: true }));
                    return;
                }
                if (req.url === authDebugPrefix) {
                    res.statusCode = 404;
                    res.end();
                    return;
                }
                if (req.url?.startsWith(apiPrefix)) {
                    res.setHeader('Content-Type', 'application/json');
                    res.statusCode = 200;
                    res.end('[]');
                    return;
                }
                next();
            });
        },
    };
}

const proxyBase = process.env.PROXY_BASE_PATH;

/**
 * @lezer packages that are not a language parser. common and highlight are
 * part of the editor core; lr (the LR parser runtime) is used only by the
 * language parsers, so it gets its own chunk that the first language pulls in.
 */
const LEZER_SHARED: Record<string, string> = {
    common: 'codemirror',
    highlight: 'codemirror',
    lr: 'lezer-lr',
};

/**
 * The chunk name for an @lezer package or a CodeMirror language package, or
 * undefined for anything else: node_modules/@codemirror/lang-go and
 * node_modules/@lezer/go both map to 'lang-go'.
 */
function codemirrorChunk(id: string): string | undefined {
    const lang = id.match(/node_modules\/@codemirror\/lang-([^/]+)\//);
    if (lang) {
        return `lang-${lang[1]}`;
    }
    const lezer = id.match(/node_modules\/@lezer\/([^/]+)\//);
    if (lezer) {
        return LEZER_SHARED[lezer[1]] ?? `lang-${lezer[1]}`;
    }
    return undefined;
}

/**
 * Packages placed in named chunks, from bundle-budget.json (manualChunks),
 * where the bundle check reads the same list: for example the graphical
 * review editor's Milkdown, ProseMirror and remark stack.
 */
const PACKAGE_CHUNKS: [string, RegExp][] = Object.entries(
    (JSON.parse(readFileSync(resolve(__dirname, 'bundle-budget.json'), 'utf-8')) as {
        manualChunks?: Record<string, string>;
    }).manualChunks ?? {}
)
    .filter(([name]) => !name.startsWith('$'))
    .map(([name, pattern]) => [name, new RegExp(pattern)]);

/** The named package chunk of a module, or undefined. */
function packageChunk(id: string): string | undefined {
    return PACKAGE_CHUNKS.find(([, re]) => re.test(id))?.[0];
}

/**
 * Milkdown's plugin factories (@milkdown/utils), and withMeta, which only
 * labels a plugin for Milkdown's inspector: each returns a plugin object
 * and has no other effect, so Rollup may drop a call whose plugin nothing
 * uses. Milkdown's presets are one module each, and without this every
 * command, keymap and input rule they define stays in the review editor's
 * chunk. Rollup matches these names in every module, so add a name only
 * after checking that no package uses it for a call with an effect; and
 * any plugin the editor needs must be reached by a use, not by a side
 * effect, or it is dropped. bundle-budget.json requiredStrings checks that
 * the editor's rendering and input modules are in the built chunk.
 */
const MILKDOWN_PLUGIN_FACTORIES = [
    '$command',
    '$ctx',
    '$inputRule',
    '$markAttr',
    '$markSchema',
    '$node',
    '$nodeAttr',
    '$nodeSchema',
    '$pasteRule',
    '$prose',
    '$remark',
    '$useKeymap',
    'withMeta',
];

export default defineConfig({
    root: '.',
    publicDir: 'public',
    // Set base to the proxy path so HTML asset URLs and dynamic imports
    // use the full proxy prefix. The proxyPrefixRestorePlugin re-adds
    // the prefix to incoming requests (which the hub proxy strips).
    //
    // IMPORTANT: PROXY_BASE_PATH must NEVER be set in production/CI builds.
    // It is a dev-only env var for previewing the Vite dev server through
    // the hub's port proxy. In production, base must be '/' so the Go
    // server can serve the built assets at the site root.
    base: proxyBase || '/',
    // SPA mode: serve index.html for all unmatched routes (history API fallback)
    appType: 'spa',
    plugins: [proxyPrefixRestorePlugin(), mockApiPlugin(), googleSansLicensePlugin()],
    build: {
        outDir: 'dist/client',
        emptyOutDir: true,
        rollupOptions: {
            input: {
                main: resolve(__dirname, 'src/client/main.ts'),
                'atif-parse-worker': resolve(__dirname, 'src/utils/atif-parse-worker.ts'),
                'voice-audio-worklet': resolve(__dirname, 'src/client/voice-audio-worklet.ts'),
            },
            // Milkdown's plugin factories build a plugin object and nothing
            // else, so a plugin the review editor does not use (the presets'
            // commands, keymaps and input rules) is left out of its chunk.
            treeshake: {
                manualPureFunctions: MILKDOWN_PLUGIN_FACTORIES,
            },
            output: {
                // Use consistent naming for SSR compatibility
                entryFileNames: 'assets/[name].js',
                chunkFileNames: 'assets/[name]-[hash].js',
                assetFileNames: 'assets/[name]-[hash].[ext]',
                manualChunks(id) {
                    if (id.includes('node_modules/@shoelace-style')) {
                        return 'shoelace';
                    }
                    if (id.includes('node_modules/lit') || id.includes('node_modules/@lit')) {
                        return 'lit';
                    }
                    // Each CodeMirror language (its @codemirror/lang-* package and
                    // its @lezer parser) gets its own lang-<name> chunk, loaded only
                    // when an editor needs it (languageFor in code-editor.ts). The
                    // shared editor core stays in one codemirror chunk.
                    const cmChunk = codemirrorChunk(id);
                    if (cmChunk) {
                        return cmChunk;
                    }
                    // Rollup's CommonJS interop helpers, used by packages of
                    // several lazy chunks (the terminal's and the review
                    // editor's): their own small chunk, so no lazy chunk loads
                    // another just for them.
                    if (id.includes('commonjsHelpers')) {
                        return 'commonjs-helpers';
                    }
                    // Key names, used by both CodeMirror and the review editor's
                    // ProseMirror keymaps: its own small chunk, so neither editor
                    // chunk has to load the other.
                    if (id.includes('node_modules/w3c-keyname/')) {
                        return 'w3c-keyname';
                    }
                    if (id.includes('node_modules/@codemirror') || id.includes('node_modules/@lezer')) {
                        return 'codemirror';
                    }
                    // Package chunks listed in bundle-budget.json, such as the
                    // graphical review editor's stack (loaded only when a review
                    // opens in the graphical view, review-editor-loader.ts).
                    const named = packageChunk(id);
                    if (named) {
                        return named;
                    }
                    if (id.includes('node_modules/marked') || id.includes('node_modules/dompurify')) {
                        return 'markdown';
                    }
                    if (id.includes('node_modules/@xterm')) {
                        // Basename without extension for stable chunk names
                        const match = id.match(/@xterm\/([^/]+)/);
                        return match ? `xterm` : 'xterm';
                    }
                },
            },
        },
        // 'hidden' writes the .map files but no sourceMappingURL comment.
        // npm run build then moves them to dist/sourcemaps (outside the
        // embedded dist/client) with scripts/move-sourcemaps.mjs, so they are
        // neither served nor embedded; CI keeps them as a workflow artifact.
        sourcemap: 'hidden',
        // Write .vite/manifest.json: the hub reads it to give the files Vite
        // fingerprinted (chunks, their CSS and assets) the long cache
        // lifetime, while the unhashed entry (assets/main.js) stays no-cache.
        manifest: true,
        // CodeMirror and xterm are lazy-loaded, so large chunks are acceptable
        chunkSizeWarningLimit: 800,
        // Ensure Lit components are properly bundled
        target: 'esnext',
        minify: 'esbuild',
    },
    server: {
        port: 3000,
        strictPort: true,
    },
    resolve: {
        alias: {
            '@': resolve(__dirname, 'src'),
        },
    },
    // Ensure decorators work correctly
    esbuild: {
        target: 'esnext',
    },
    // Optimize Lit dependency
    optimizeDeps: {
        include: ['lit'],
    },
});
