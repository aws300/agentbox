#!/usr/bin/env node
/**
 * The class gate: reads what SHIPPED (`dist/client/`) and the map the build used
 * (`dist/classes.json`), and fails when the compressed names and the stylesheet disagree.
 *
 *     npx vite build && node scripts/check-classes.mjs
 *
 * What each check protects, and what to do when it fails:
 *
 *   (a) No ORIGINAL class name survives as a whole token in the shipped script or markup. This is
 *       the one way the contract fails silently: a class string written outside `class=`, `cn()`
 *       and `tw` keeps its long name while its rule is renamed, and the element loses its style.
 *       Fix: write that string in one of the three positions (a constant or a record: `tw`).
 *       Only names containing `-`, `:` or `[` fail; a bare word such as `grid` is also a word the
 *       framework's runtime writes, so those are listed, not failed.
 *   (b) Every class selector in the shipped sheet is a name the build assigned, or one in ALLOWED
 *       below. Anything else is a rule nothing matches, most often a utility Tailwind read in a
 *       COMMENT under `src/`. Fix: reword the comment, or, for a word in code, exclude it with
 *       `@source not inline(…)` in `src/styles/index.css`.
 *   (c) No inline `<style>` in the document uses a class selector: nothing renames a stylesheet
 *       held in a string. Fix: select by id or element.
 *   (d) Every class the source writes has a rule in the sheet. A class with no rule is a typo or
 *       a utility Tailwind does not have, and it draws nothing.
 *   (s) The document carries NO script of its own (every `<script>` has a `src`, no `on…`
 *       attribute), so the page can be served under `script-src 'self'`; and the pre-paint script
 *       (`assets/prepaint-*.js`: the mode and the address's skeleton, `Document.tsx`) is a
 *       classic script BEFORE the launch's markup, so the first paint is in the reader's mode.
 *   (e) The sizes of what ships, raw, gzip -9 and brotli: the document, the sheet, the script and
 *       the fonts. Given a second build with `MANGLE=0` (by default `dist-unmangled/`), the
 *       difference too:
 *
 *           MANGLE=0 npx vite build && rm -rf dist-unmangled && mv dist dist-unmangled
 *           npx vite build && node scripts/check-classes.mjs
 *
 *       Two directories by hand because the prerender writes `dist/client/index.html` by a fixed
 *       path whatever `--outDir` says.
 *
 * `node scripts/check-classes.mjs --sizes <dir>` only prints the sizes of a `dist/client` built
 * by anything (the template's, for comparison).
 */
import { existsSync, readFileSync, readdirSync } from 'node:fs';
import { join } from 'node:path';
import { brotliCompressSync, constants, gzipSync } from 'node:zlib';
import { transform } from 'lightningcss';

/** Classes the sheet may hold that the build did not assign, each with its reason. */
const ALLOWED = {
  dark: 'the mode, set on <html> by stores/theme.ts when the bundle is evaluated; never written in markup',
  light: 'the other mode, set the same way: the sheet paints a dark ground for a dark system while NEITHER is set',
};

const args = process.argv.slice(2);
const flag = (name) => {
  const i = args.indexOf(name);
  return i >= 0 ? args[i + 1] : undefined;
};

/** Every file under `dir`, recursively, as paths relative to it. */
function files(dir, prefix = '') {
  if (!existsSync(dir)) return [];
  return readdirSync(dir, { withFileTypes: true }).flatMap((entry) =>
    entry.isDirectory() ? files(join(dir, entry.name), `${prefix}${entry.name}/`) : [`${prefix}${entry.name}`],
  );
}

function sizes(client) {
  const all = files(client);
  const pick = (test) => all.filter(test).map((f) => readFileSync(join(client, f)));
  const measure = (buffers) => {
    const raw = Buffer.concat(buffers);
    return {
      raw: raw.length,
      gzip: buffers.reduce((n, b) => n + gzipSync(b, { level: 9 }).length, 0),
      brotli: buffers.reduce(
        (n, b) => n + brotliCompressSync(b, { params: { [constants.BROTLI_PARAM_QUALITY]: 11 } }).length,
        0,
      ),
      count: buffers.length,
    };
  };
  return {
    'index.html': measure(pick((f) => f === 'index.html')),
    css: measure(pick((f) => f.endsWith('.css'))),
    js: measure(pick((f) => f.endsWith('.js'))),
    fonts: { raw: pick((f) => f.endsWith('.woff2')).reduce((n, b) => n + b.length, 0), gzip: 0, brotli: 0, count: pick((f) => f.endsWith('.woff2')).length },
  };
}

function printSizes(title, these, against) {
  console.log(`\n${title}`);
  const pad = (s, n) => String(s).padStart(n);
  console.log(`  ${'file'.padEnd(12)}${pad('raw', 10)}${pad('gzip -9', 10)}${pad('brotli', 10)}`);
  for (const [name, s] of Object.entries(these)) {
    const row = name === 'fonts' ? [s.raw, '(woff2)', ''] : [s.raw, s.gzip, s.brotli];
    let line = `  ${`${name}${s.count > 1 ? ` ×${s.count}` : ''}`.padEnd(12)}${row.map((v) => pad(v, 10)).join('')}`;
    if (against && name !== 'fonts') {
      const o = against[name];
      const d = (a, b) => `${a - b >= 0 ? '+' : ''}${a - b}`;
      line += `   vs MANGLE=0: ${d(s.raw, o.raw)} / ${d(s.gzip, o.gzip)} / ${d(s.brotli, o.brotli)}`;
    }
    console.log(line);
  }
}

/** The class names in a stylesheet, unescaped, as Lightning CSS reads them. */
function classesIn(css, filename) {
  const found = new Set();
  const walk = (node) => {
    if (!node || typeof node !== 'object') return;
    if (Array.isArray(node)) return node.forEach(walk);
    if (node.type === 'class' && typeof node.name === 'string') found.add(node.name);
    else Object.values(node).forEach(walk);
  };
  transform({ filename, code: Buffer.from(css), visitor: { Selector: (s) => (walk(s), s) } });
  return found;
}

const sizesOnly = flag('--sizes');
if (sizesOnly) {
  printSizes(sizesOnly, sizes(sizesOnly));
  process.exit(0);
}

const dist = args.find((a) => !a.startsWith('--') && a !== flag('--compare')) ?? 'dist';
const client = join(dist, 'client');
const recordFile = join(dist, 'classes.json');
if (!existsSync(join(client, 'index.html')) || !existsSync(recordFile)) {
  console.error(`No ${client}/index.html or ${recordFile} — build first: npx vite build`);
  process.exit(1);
}

const record = JSON.parse(readFileSync(recordFile, 'utf8'));
const written = record.mangled ? Object.keys(record.map) : record.classes;
const assigned = new Set(record.mangled ? Object.values(record.map) : record.classes);
const failures = [];

const shipped = files(client);
const html = readFileSync(join(client, 'index.html'), 'utf8');
const scripts = shipped.filter((f) => f.endsWith('.js')).map((f) => [f, readFileSync(join(client, f), 'utf8')]);
const sheets = shipped.filter((f) => f.endsWith('.css')).map((f) => [f, readFileSync(join(client, f), 'utf8')]);

console.log(`${record.mangled ? 'mangled' : 'MANGLE=0'} build — ${written.length} classes written in src/`);

/* (a) */
if (record.mangled) {
  /* A class is delimited by quotes or whitespace in a string, and in Solid's compiled templates
     by `=` and `>` too: a constant class the compiler inlines lands as `<p class=text-ink-2>`,
     unquoted. */
  const before = '[\\s"\'`=]';
  const after = '[\\s"\'`>]';
  const survivors = [];
  const words = [];
  for (const original of written) {
    const escaped = original.replace(/[.*+?^${}()|[\]\\]/g, '\\$&');
    const pattern = new RegExp(`(?:^|${before})${escaped}(?=$|${after})`);
    const where = [['index.html', html], ...scripts].filter(([, text]) => pattern.test(text)).map(([f]) => f);
    if (!where.length) continue;
    if (/[-:[]/.test(original)) survivors.push(`${original} (in ${where.join(', ')})`);
    else words.push(original);
  }
  if (survivors.length) {
    failures.push(
      `${survivors.length} original class name(s) survive in the shipped code, so their rules were renamed and they `
      + `were not; write them in class=, cn() or tw\`\`:\n      ${survivors.join('\n      ')}`,
    );
  } else console.log('  ✓ (a) no unambiguous original class name survives in the script or the markup');
  if (words.length) console.log(`    (bare words also present as text, not failed: ${words.join(', ')})`);
}

/* (b) */
const inSheets = new Set();
for (const [name, css] of sheets) for (const c of classesIn(css, name)) inSheets.add(c);
const unknown = [...inSheets].filter((c) => !assigned.has(c) && !Object.hasOwn(ALLOWED, c));
if (unknown.length) {
  failures.push(
    `the sheet has rules for ${unknown.length} class(es) no markup writes (a utility named in a comment under src/?): `
    + unknown.join(', '),
  );
} else {
  console.log(
    `  ✓ (b) all ${inSheets.size} class selectors in the sheet are assigned names`
    + `${Object.keys(ALLOWED).filter((c) => inSheets.has(c)).map((c) => ` or allowed (${c})`).join('')}`,
  );
}
/* (c) */
const inline = [...html.matchAll(/<style[^>]*>([\s\S]*?)<\/style>/g)].map((m) => m[1]);
const inlineClasses = inline.flatMap((css, i) => [...classesIn(css, `inline-${i}.css`)]);
if (inlineClasses.length) {
  failures.push(`an inline <style> in index.html uses class selector(s) nothing renames: ${inlineClasses.join(', ')}`);
} else console.log(`  ✓ (c) ${inline.length} inline <style> block(s), no class selector in any`);

/* (d) */
const reverse = record.mangled ? new Map(Object.entries(record.map).map(([k, v]) => [v, k])) : null;
const orphans = [...assigned].filter((c) => !inSheets.has(c)).map((c) => reverse?.get(c) ?? c);
if (orphans.length) {
  failures.push(`${orphans.length} class(es) written in src/ have no rule in the sheet (a typo?): ${orphans.join(', ')}`);
} else console.log(`  ✓ (d) every one of the ${assigned.size} classes written in src/ has a rule`);

/* (s) */
{
  const scripts = [...html.matchAll(/<script\b([^>]*)>([\s\S]*?)<\/script>/g)];
  const inlineScripts = scripts.filter(([, attrs, body]) => !/\bsrc=/.test(attrs) || body.trim());
  const handlers = [...html.matchAll(/<[a-z][^>]*\son[a-z]+=/gi)];
  const entry = scripts.filter(([, attrs]) => /type="module"/.test(attrs) && /\/assets\/app-[^"]+\.js/.test(attrs));
  if (inlineScripts.length) failures.push(`index.html carries ${inlineScripts.length} inline <script>: ${inlineScripts[0][0].slice(0, 90)}…`);
  if (handlers.length) failures.push(`index.html carries an inline event handler: ${handlers[0][0].slice(0, 90)}…`);
  /* The pre-paint script: a classic script from a file, BEFORE the launch's markup, so the mode
     and the skeleton are named when the launch is first painted. */
  const prepaint = scripts.findIndex(([, attrs]) => /src="[^"]*\/assets\/prepaint-[^"]+\.js"/.test(attrs) && !/type="module"|\b(async|defer)\b/.test(attrs));
  const at = (re) => html.search(re);
  if (entry.length !== 1) failures.push(`index.html has ${entry.length} entry script(s), expected one`);
  if (prepaint < 0) failures.push('index.html has no pre-paint script (assets/prepaint-*.js, classic): the first paint has no mode and no launch');
  else if (at(/<script src="[^"]*\/assets\/prepaint-/) > at(/id="launch"/)) failures.push('the pre-paint script stands after the launch, which can then be painted before its mode and its skeleton are named');
  if (!inlineScripts.length && !handlers.length && entry.length === 1 && prepaint >= 0) {
    console.log(`  ✓ (s) no inline script in the document; ${scripts.length} script(s), each from a file, the pre-paint one before the launch`);
  }
}

/* (e) */
const compareDir = flag('--compare') ?? 'dist-unmangled';
const compare = existsSync(join(compareDir, 'client', 'index.html')) ? sizes(join(compareDir, 'client')) : null;
printSizes(`sizes of ${client}`, sizes(client), record.mangled ? compare : null);
if (!compare && record.mangled) console.log(`  (no ${compareDir}/ to compare with; see the header for how to make one)`);

if (failures.length) {
  console.error(`\n${failures.length} failure(s):`);
  for (const f of failures) console.error(`  ✗ ${f}`);
  process.exit(1);
}
console.log('\nClass gate passed.');
