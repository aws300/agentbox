import tailwindcss from '@tailwindcss/vite';
import { fileRoutes } from 'filesystem-routing/vite';
import { defineConfig } from 'vitest/config';
import { minifySync } from 'vite';
import solid from '@solidjs/vite-plugin';
import { Features, transform as transformCss } from 'lightningcss';
import path from 'node:path';
import fs from 'node:fs';
import crypto from 'node:crypto';
import { spawnSync } from 'node:child_process';
import { pathToFileURL } from 'node:url';
import { assignNames, countClasses, rewriteSource, rewriteStylesheet, sourceFiles } from './build/classes.mjs';
import { SHORT_PREFIX, TW_PREFIX, compressProperties, scriptProperties, shrinkSheet } from './build/sheet.mjs';

/**
 * This frontend's build: SolidJS 2, file-system routing, Tailwind 4, the cut icon font, and a
 * build that compresses every class name and custom property.
 *
 * Three things here are particular to an app, all at the foot of the file: the dev server's
 * proxy to a local backend, and for the tests a setup file and Solid's browser build. The rest
 * is the same in `viewer/frontend` and `playground/frontend`: a fix to the build is made in both.
 *
 * The toolchain pins (`target`, `cssTarget`, `minify`) belong to that shared build; do not
 * change them in one app only. This file
 * is outside the TypeScript program: it imports `node:*` and `@types/node` is not a dependency.
 */

const ROOT = import.meta.dirname;
const SRC = path.join(ROOT, 'src');

/**
 * `MANGLE=0 npx vite build` builds with the original class names: to read the output while
 * debugging a style, and to measure what the compression is worth.
 */
const MANGLE = process.env.MANGLE !== '0';

/**
 * State shared between the build's passes, on `globalThis` and not in a closure: the config is
 * evaluated more than once in one build (the client environment, the ssr one, the prerender), so
 * a closure variable is a different variable in each. The map is a pure function of the files
 * under `src/`, so every pass computes the same one; the state is how `finishDocument` at the end
 * learns what the sheet's transform did.
 */
const STATE = Symbol.for('agentbox.frontend.classes');
const shared = globalThis as unknown as Record<
  symbol,
  {
    map: Map<string, string>;
    counts: Map<string, number>;
    /** The custom properties the scripts name (they keep their names in the sheet). */
    scriptProps: Set<string>;
    /** What the sheet's other custom properties ship as; filled when the sheet is transformed. */
    properties: Map<string, string>;
  }
>;

/**
 * Compressed class names, in two plugins because the work happens at two points of the build.
 *
 * `classSource` renames the classes in the source BEFORE the JSX compiler sees it, so Solid's
 * templates and the `cn(...)` strings carry the short names. Its `buildStart` is the pre-pass: it
 * counts every class in every file under `src/` with the same walk the rewrite uses and hands the
 * counts to `assignNames`. It runs once per environment; both get the same map from the same files.
 *
 * `classSheet` renames the stylesheet's selectors. Tailwind scans the ORIGINAL sources from disk
 * and emits rules for the original names; this plugin is a second `pre` transform listed AFTER
 * `tailwindcss()`, so it receives the generated sheet before Vite bundles, minifies and hashes it.
 *
 * It must be a transform and not `generateBundle`: a CSS asset's file name is hashed before
 * `generateBundle` runs, from the sheet as Tailwind wrote it. One more `flex` somewhere changes
 * the map without changing Tailwind's output, so a sheet renamed later would ship under the
 * previous build's name, and `/assets/` is served as immutable.
 */
function classSource() {
  return {
    name: 'scratch-class-source',
    apply: 'build' as const,
    enforce: 'pre' as const,
    buildStart() {
      const counts = countClasses(sourceFiles(SRC), ROOT);
      const map = assignNames(counts);

      /* Which custom properties the SCRIPTS name, read from each script as it will be built: its
         classes already rewritten, so a property that appears only inside a class does not
         count (`build/sheet.mjs`, "The other custom properties"). Those keep their names in the
         sheet; a name assembled from parts cannot be kept by anyone, and stops the build. */
      const scripts = sourceFiles(SRC).map((file) => {
        const rel = path.relative(ROOT, file);
        const code = fs.readFileSync(file, 'utf8');
        return { file: rel, code: MANGLE ? (rewriteSource(code, rel, map)?.code ?? code) : code };
      });
      const { names: scriptProps, assembled } = scriptProperties(scripts);
      if (MANGLE && assembled.length) {
        throw new Error(
          'A custom property name is assembled from parts in '
          + `${assembled.map((a) => `${a.file} (${a.token})`).join(', ')}. The build renames every property `
          + 'in the stylesheet that no script names, and a name that is never written whole cannot be kept. '
          + 'Write the names out.',
        );
      }
      /* `buildStart` runs once for each environment (the client, then the prerender), and only
         the client transforms the sheet. What it found is carried over, or the record written
         after the prerender would say that no property was renamed. */
      shared[STATE] = { counts, map, scriptProps, properties: shared[STATE]?.properties ?? new Map() };
    },
    transform: {
      filter: { id: /\.tsx?(?:\?.*)?$/ },
      handler(code: string, id: string) {
        const file = id.split('?')[0]!;
        if (!MANGLE || !file.startsWith(SRC + path.sep)) return null;
        return rewriteSource(code, path.relative(ROOT, file), shared[STATE]!.map);
      },
    },
  };
}

function classSheet() {
  return {
    name: 'scratch-class-sheet',
    apply: 'build' as const,
    enforce: 'pre' as const,
    transform: {
      filter: { id: /\.css(?:\?.*)?$/ },
      handler(code: string, id: string) {
        const file = id.split('?')[0]!;
        if (!MANGLE || !file.startsWith(SRC + path.sep)) return null;
        return { code: rewriteStylesheet(code, path.relative(ROOT, file), shared[STATE]!.map).code, map: null };
      },
    },
  };
}

/**
 * The sheet's TEXT, between Tailwind and Vite (`build/sheet.mjs` does the work): no comment in it,
 * Tailwind's internal custom properties under a shorter prefix (`--tw-…` ships as `--v-…`), and
 * every other property no script names under one or two characters. A `pre` transform after
 * `tailwindcss()`, for `classSheet`'s reason: the file's hashed name must be taken from what ships.
 *
 * Comments go in both builds, Tailwind's `/*!` banner included. The banner is the notice the MIT
 * licence asks to travel with the software, so `finishDocument` ships it as
 * `third-party-notices.txt` beside the document, with the licence in full.
 *
 * The renames happen only in the compressed build (`MANGLE=0` is the build to read). They are
 * safe while nothing outside the sheet names a renamed property: `buildStart` refuses `--tw-` or
 * `--v-` written in a script under `src/`, and `scripts/check-css.mjs` refuses `--tw-` in anything
 * that shipped.
 *
 * `css.lightningcss.exclude` below tells the minifier not to compile `light-dark()`: compiling it
 * adds two helper properties beside every `color-scheme`, used or not. The sheet does not use the
 * function, and `check-css` fails if it ever does (it would then ship uncompiled).
 */
function sheetText() {
  return {
    name: 'scratch-sheet-text',
    apply: 'build' as const,
    enforce: 'pre' as const,
    buildStart() {
      if (!MANGLE) return;
      const named = sourceFiles(SRC).filter((file) => /--(?:tw|v)-/.test(fs.readFileSync(file, 'utf8')));
      if (named.length) {
        throw new Error(
          `${TW_PREFIX} or ${SHORT_PREFIX} is written in ${named.map((f) => path.relative(ROOT, f)).join(', ')}. `
          + `The build ships ${TW_PREFIX} as ${SHORT_PREFIX} in the stylesheet only, so a script that names one `
          + 'would set or read a property nothing else uses. (A comment counts: this is a text search.)',
        );
      }
    },
    transform: {
      filter: { id: /\.css(?:\?.*)?$/ },
      handler(code: string, id: string) {
        const file = id.split('?')[0]!;
        if (!file.startsWith(SRC + path.sep)) return null;
        const source = path.relative(ROOT, file);
        const out = shrinkSheet(code, { rename: MANGLE, source });
        if (!MANGLE) return out.code === code ? null : { code: out.code, map: null };
        /* Every other custom property the scripts do not name, under a short name. */
        const state = shared[STATE]!;
        const short = compressProperties(out.code, { keep: state.scriptProps, source });
        state.properties = short.map;
        return { code: short.code, map: null };
      },
    },
  };
}

/** What `third-party-notices.txt` says: whose code is inside the shipped sheet, and on what terms. */
function thirdPartyNotices(): string {
  const pkg = path.join(ROOT, 'node_modules', 'tailwindcss');
  const version = (JSON.parse(fs.readFileSync(path.join(pkg, 'package.json'), 'utf8')) as { version: string }).version;
  const licence = fs.readFileSync(path.join(pkg, 'LICENSE'), 'utf8').trim();
  return [
    'Third-party notices',
    '',
    "This site's stylesheet contains parts of the software below (its base styles and the",
    'utilities generated from it). The notice that software asks to travel with it is kept here',
    'rather than as a comment at the head of the stylesheet.',
    '',
    `tailwindcss v${version} | MIT License | https://tailwindcss.com`,
    '',
    licence,
    '',
  ].join('\n');
}

/**
 * The finished document. The document is a component, so Vite's `transformIndexHtml` never runs;
 * this `buildApp` hook, ordered `post` and listed after `solid()`, runs once the prerender has
 * written `dist/client/index.html`, the only point at which the file exists. It:
 *
 *   - merges in-page scripts that stand together into one, minifies it with Vite's minifier and
 *     moves it to `assets/prepaint-<hash>.js`, a classic script in the same place, so the document
 *     ships no script of its own (`script-src 'self'`, no hash, no nonce) and the parser still runs
 *     it before the first paint;
 *   - minifies an inline `<style>` with Lightning CSS;
 *   - drops HTML comments and the whitespace BETWEEN tags (scripts and styles are cut out first
 *     and put back after; no text in the prerendered markup depends on that whitespace);
 *   - requires exactly one entry script;
 *   - writes `dist/classes.json` beside `dist/client/`, so it is never served: the map this build
 *     used (or with `MANGLE=0` the list of classes), which `scripts/check-classes.mjs` reads;
 *   - writes `dist/client/third-party-notices.txt`.
 */
function finishDocument() {
  return {
    name: 'scratch-finish-document',
    buildApp: {
      order: 'post' as const,
      handler(builder: { config: { root: string; base?: string } }) {
        const dist = path.resolve(builder.config.root, 'dist');
        const base = builder.config.base ?? '/';
        const index = path.join(dist, 'client', 'index.html');
        if (!fs.existsSync(index)) throw new Error('No dist/client/index.html after the prerender.');

        const blocks: string[] = [];
        const html = fs
          .readFileSync(index, 'utf8')
          /* In-page scripts that stand together (the mode and the launch's, both before the
             launch's markup) become one script, so one file and one request, run in the order written. */
          .replace(/<script>([\s\S]*?)<\/script>(?:\s|<!--[\s\S]*?-->)*(?=<script>)/g, (_m, body: string) => `<script>${body};\n</script>\u0001`)
          .replace(/<\/script>\u0001<script>/g, '')
          .replace(/<(script|style)([^>]*)>([\s\S]*?)<\/\1>/g, (_m, tag: string, attrs: string, body: string) => {
            let out = body;
            if (body.trim() && tag === 'script') {
              const result = minifySync('inline.js', body);
              if (result.errors.length) throw new Error(`An inline script does not parse: ${result.errors[0]!.message}`);
              /* To a file named by its content's hash, a classic script in the same place. */
              const code = `${result.code.trim()}\n`;
              const name = `prepaint-${crypto.createHash('sha256').update(code).digest('hex').slice(0, 8)}.js`;
              fs.writeFileSync(path.join(dist, 'client', 'assets', name), code);
              blocks.push(`<script src="${base}assets/${name}"></script>`);
              return `\u0000${blocks.length - 1}\u0000`;
            } else if (body.trim()) {
              out = transformCss({ filename: 'inline.css', code: Buffer.from(body), minify: true }).code.toString();
            }
            blocks.push(`<${tag}${attrs}>${out}</${tag}>`);
            return `\u0000${blocks.length - 1}\u0000`;
          })
          .replace(/<!--[\s\S]*?-->/g, '')
          .replace(/>\s+</g, '><')
          .trim()
          .replace(/\u0000(\d+)\u0000/g, (_m, i: string) => blocks[Number(i)]!);
        /* Exactly one entry script, not render-blocking: the first paint is the launch, drawn
           before the bundle has run (`Document.tsx`). */
        const entry = /<script type="module" src="[^"]*\/assets\/app-[^"]+\.js"><\/script>/g;
        const found = html.match(entry) ?? [];
        if (found.length !== 1) throw new Error(`Expected one entry script in index.html, found ${found.length}.`);
        fs.writeFileSync(index, html);

        const state = shared[STATE];
        const record = MANGLE
          ? {
              mangled: true,
              map: Object.fromEntries(state?.map ?? []),
              /* The custom properties: what each ships as, and the ones a script names. */
              properties: Object.fromEntries(state?.properties ?? []),
              scriptProperties: [...(state?.scriptProps ?? [])].sort(),
            }
          : { mangled: false, classes: [...(state?.counts.keys() ?? [])].sort() };
        fs.writeFileSync(path.join(dist, 'classes.json'), `${JSON.stringify(record, null, 1)}\n`);

        /* The licence notice `sheetText` took out of the sheet, served beside the document. */
        fs.writeFileSync(path.join(dist, 'client', 'third-party-notices.txt'), thirdPartyNotices());
      },
    },
  };
}

/**
 * The icon font, cut to the glyphs this app draws (the template's `iconFont()` plugin): a fresh
 * scan of the source on every build, compared with what the checked-in font was cut for, and
 * Python (`scripts/subset-icons.py`) only when they differ. `configResolved`, with a guard on
 * `globalThis`, so it runs once per build however many times the config is evaluated.
 */
function iconFont() {
  const FLAG = Symbol.for('agentbox.frontend.iconFont.done');
  const store = globalThis as Record<symbol, boolean>;
  return {
    name: 'scratch-icon-font',
    async configResolved() {
      if (store[FLAG]) return;
      store[FLAG] = true;
      const meta = path.join(ROOT, 'src', 'generated', 'icon-font.ts');
      const pinned = path.join(
        ROOT, 'node_modules', '@fontsource-variable', 'material-symbols-outlined',
        'files', 'material-symbols-outlined-latin-wght-normal.woff2',
      );
      /* A computed specifier, so the scanner is imported from where it is and not bundled into
         the temporary module the config is compiled into (its project root would move with it). */
      const scannerUrl = pathToFileURL(path.join(ROOT, 'scripts', 'icon-scan.mjs')).href;
      const { scanIcons } = (await import(scannerUrl)) as { scanIcons: () => { icons: string[] | null } };
      const scanned = scanIcons();

      let recorded: { file?: string; source?: string; icons?: string[] } = {};
      if (fs.existsSync(meta)) {
        const text = fs.readFileSync(meta, 'utf8');
        try {
          recorded = JSON.parse(text.slice(text.indexOf('{'), text.lastIndexOf('}') + 1));
        } catch {
          /* Left empty: the comparison below then asks for a re-cut, which rewrites it. */
        }
      }

      const reasons: string[] = [];
      if (!recorded.file) reasons.push('src/generated/icon-font.ts is missing or unreadable');
      else if (!fs.existsSync(path.join(ROOT, 'public', 'assets', 'fonts', recorded.file))) {
        reasons.push(`public/assets/fonts/${recorded.file} is missing`);
      }
      if (!scanned.icons) reasons.push('scripts/material-symbols-glyphs.txt is missing');
      else {
        const was = new Set(recorded.icons ?? []);
        const now = new Set(scanned.icons);
        const added = scanned.icons.filter((name) => !was.has(name));
        const gone = (recorded.icons ?? []).filter((name) => !now.has(name));
        if (added.length) reasons.push(`icons added: ${added.join(', ')}`);
        if (gone.length) reasons.push(`icons no longer used: ${gone.join(', ')}`);
      }
      if (fs.existsSync(pinned)) {
        const hash = crypto.createHash('sha256').update(fs.readFileSync(pinned)).digest('hex').slice(0, 12);
        if (recorded.source && recorded.source !== hash) reasons.push(`the pinned font changed (${recorded.source} → ${hash})`);
      }

      if (!reasons.length) {
        console.log(`icon font — ${recorded.icons?.length ?? 0} names, ${recorded.file} (in step with the source)`);
        return;
      }
      console.log(`icon font — re-cutting: ${reasons.join('; ')}`);
      const python = process.env.PYTHON ?? 'python3';
      const run = spawnSync(python, [path.join('scripts', 'subset-icons.py')], { cwd: ROOT, stdio: 'inherit' });
      if (run.error || run.status !== 0) {
        /* Fail rather than ship the previous font: a glyph the font lacks renders as its NAME. */
        throw new Error(
          `The icon font is out of step with the source (${reasons.join('; ')}) and it could not be re-cut.\n\n`
          + `    pip install fonttools brotli\n    ${python} scripts/subset-icons.py\n\n`
          + 'Then commit `public/assets/fonts/`, `src/generated/` and `scripts/material-symbols-glyphs.txt`.',
        );
      }
    },
  };
}

export default defineConfig({
  /* An ABSOLUTE base, `VITE_BASE=/repo/` for a sub-path: a relative one breaks on a nested route. */
  base: process.env.VITE_BASE ?? '/',
  plugins: [
    iconFont(),
    /* Before `solid()`: the JSX compiler must see the renamed classes. */
    classSource(),
    solid({ start: { devtools: false }, extensions: ['.jsx', '.tsx'] }),
    fileRoutes({ types: true }),
    tailwindcss(),
    /* After `tailwindcss()`, which is also `pre`: it renames the sheet Tailwind just generated. */
    classSheet(),
    /* After `tailwindcss()` too: no comment in the sheet (`finishDocument` ships the notice as
       a file), and `--tw-` shipped as `--v-`. */
    sheetText(),
    /* After the prerender. */
    finishDocument(),
  ],
  resolve: {
    alias: {
      '@': path.resolve(ROOT, './src'),
      /* Under the test runner only: Solid's BROWSER build. The tests run in Node, where
         `solid-js` resolves to its server build: a signal there is a plain value and nothing
         re-runs, so a test of anything reactive (`auth/latest.test.ts`) would be testing a
         different library from the one that ships. */
      ...(process.env.VITEST ? { 'solid-js': path.resolve(ROOT, 'node_modules/solid-js/dist/solid.js') } : {}),
    },
  },
  server: {
    host: '::',
    port: 3000,
    /* `vite dev` only. The app calls the backend on its own origin unless told otherwise
       (`src/config.ts`), and in a deployment the gateway routes those paths; here this does,
       to a backend run locally (`BACKEND=http://host:port` for one somewhere else). The pattern
       is an RPC path, `/<package>.v<N>.<Service>/<Method>`, so no page and no asset matches. */
    proxy: {
      '^/[a-z][a-z0-9_.]*\\.v[0-9]+\\.[A-Za-z]+/': { target: process.env.BACKEND ?? 'http://localhost:8080' },
    },
  },
  test: {
    environment: 'node',
    /* Stand-ins for the storage and location the auth tests read; see the file. */
    setupFiles: ['./vitest-setup.ts'],
    /* Fresh modules for each file: two of the auth tests mock `@/config` with opposite values,
       and with shared module state the one that imports the real module first wins. */
    isolate: true,
    include: ['build/**/*.test.mjs', 'scripts/**/*.test.mjs', 'src/**/*.test.ts'],
  },
  /* `light-dark()` is not compiled, because the sheet does not use it; see `sheetText`. */
  css: { lightningcss: { exclude: Features.LightDark } },
  build: {
    target: 'esnext',
    minify: 'oxc',
    /* Older than `target`, or Lightning CSS deletes the prefixes Safari before 18 needs. */
    cssTarget: ['chrome111', 'safari16.4', 'firefox113'],
    cssMinify: 'lightningcss',
    assetsDir: 'assets',
    assetsInlineLimit: 0,
    rollupOptions: {
      output: {
        /* Not `virtual_solid-ssr-entry-client-<hash>`, a build-tool internal, in a public URL. */
        entryFileNames: 'assets/app-[hash].js',
        chunkFileNames: 'assets/[name]-[hash].js',
        assetFileNames: (asset: { names?: readonly string[]; name?: string }) => {
          const source = asset.names?.[0] ?? asset.name ?? '';
          if (/solid-ssr-entry-client/.test(source) && source.endsWith('.css')) return 'assets/app-[hash][extname]';
          return 'assets/[name]-[hash][extname]';
        },
      },
    },
  },
});
