#!/usr/bin/env node
/**
 * The CSS gate, on what shipped (`dist/client/`):
 *
 *     npx vite build && node scripts/check-css.mjs
 *
 *   - the icon font: the served file is a real woff2 of a plausible size, cut from the package
 *     that is installed, with no stale cut beside it; a fresh scan of the source agrees with the
 *     names it was cut for, and the file itself draws exactly those names (a name the font lacks
 *     renders as a WORD, with every other gate green). Fix: `python3 scripts/subset-icons.py`;
 *   - a size tripwire on the sheet, against a Tailwind scan that has escaped `src/`;
 *   - `backdrop-filter` paired with `-webkit-backdrop-filter` in every rule block, and every
 *     prefixed property the source writes still present after minification: what a wrong
 *     `build.cssTarget` breaks silently, since Lightning CSS drops a prefix no target needs;
 *   - the custom-property renames (`build/sheet.mjs`) complete and one to one, no `--tw-` left,
 *     no `light-dark()`, no comment in the sheet, and the licence notice shipped as a file.
 *
 * Which classes have rules is `scripts/check-classes.mjs`'s, from the build's own map: a
 * compressed sheet has no literal selector text (`.gap-3{`) to look for.
 */
import { createHash } from 'node:crypto';
import { existsSync, readFileSync, readdirSync, statSync } from 'node:fs';
import { join } from 'node:path';
import { scanIcons } from './icon-scan.mjs';
import { cutToNames, describeIconFont } from './font-ligatures.mjs';

const dist = process.argv[2] ?? join('dist', 'client');
const assets = join(dist, 'assets');
const SOURCE_SHEET = join('src', 'styles', 'index.css');

if (!existsSync(assets)) {
  console.error(`No ${assets}/ — build first: npx vite build`);
  process.exit(1);
}
const sheets = readdirSync(assets).filter((f) => f.endsWith('.css'));

/* Whether this is the compressed build, and everything it shipped that is not a stylesheet. The
   build writes `classes.json` beside `client/`; `mangled` there is what `MANGLE` was. */
const record = join(dist, '..', 'classes.json');
const built = existsSync(record) ? JSON.parse(readFileSync(record, 'utf8')) : { mangled: true };
const mangled = built.mangled === true;
const others = [join(dist, 'index.html'), ...readdirSync(assets).filter((f) => f.endsWith('.js')).map((f) => join(assets, f))];
if (!sheets.length) {
  console.error(`No .css in ${assets}/ — the built sheet is what this gate reads.`);
  process.exit(1);
}

/* About ten times this app's sheet: a tripwire for a scan that has escaped `src/` (that makes a
   sheet of about a megabyte), not a budget. `check-classes` prints the real figure. */
const SHEET_CEILING = 200_000;

/* A cut of a handful of names is about 2 kB, the whole font 750 kB. The range catches "the whole
   font came back" and "the file is a stub". */
const SUBSET_RANGE = [1_000, 120_000];

const failures = [];
let checks = 0;

/* ── The icon font ── */
const FONT_PINNED = join(
  'node_modules', '@fontsource-variable', 'material-symbols-outlined',
  'files', 'material-symbols-outlined-latin-wght-normal.woff2',
);
const FONT_DIR = join('public', 'assets', 'fonts');
const FONT_META = join('src', 'generated', 'icon-font.ts');
const FONT_FACE = join('src', 'generated', 'icon-font.css');

if (!existsSync(FONT_META)) failures.push(`${FONT_META} is missing — run scripts/subset-icons.py`);
else {
  const text = readFileSync(FONT_META, 'utf8');
  let meta = null;
  try {
    meta = JSON.parse(text.slice(text.indexOf('{'), text.lastIndexOf('}') + 1));
  } catch {
    failures.push(`${FONT_META} does not contain a readable object — re-run scripts/subset-icons.py`);
  }
  if (meta) {
    checks += 1;
    if (!existsSync(FONT_PINNED)) failures.push(`${FONT_PINNED} is missing — the served font cannot be traced to a version`);
    else {
      const hash = createHash('sha256').update(readFileSync(FONT_PINNED)).digest('hex').slice(0, 12);
      if (hash !== meta.source) failures.push(`the font was cut from ${meta.source} but the package is ${hash} — re-run scripts/subset-icons.py`);
    }
    checks += 1;
    const served = join(FONT_DIR, meta.file ?? '');
    if (!existsSync(served)) failures.push(`${served} does not exist — re-run scripts/subset-icons.py`);
    else {
      const bytes = readFileSync(served);
      if (bytes.subarray(0, 4).toString('latin1') !== 'wOF2') failures.push(`${served} is not a woff2`);
      else if (bytes.length < SUBSET_RANGE[0] || bytes.length > SUBSET_RANGE[1]) {
        failures.push(`${served} is ${bytes.length} bytes, outside ${SUBSET_RANGE.join('–')}`);
      } else console.log(`font — ${bytes.length} bytes, ${meta.icons?.length ?? '?'} names, cut from ${meta.source}`);
    }
    checks += 1;
    const strays = readdirSync(FONT_DIR).filter((n) => /^material-symbols.*\.woff2$/.test(n) && n !== meta.file);
    if (strays.length) failures.push(`${FONT_DIR} still holds ${strays.join(', ')} beside ${meta.file}`);
    checks += 1;
    if (!existsSync(FONT_FACE) || !readFileSync(FONT_FACE, 'utf8').includes(meta.file)) {
      failures.push(`${FONT_FACE} does not reference ${meta.file} — re-run scripts/subset-icons.py`);
    }
    checks += 1;
    const scanned = scanIcons();
    if (!scanned.icons) failures.push('scripts/material-symbols-glyphs.txt is missing — re-run scripts/subset-icons.py');
    else {
      const cut = new Set(meta.icons ?? []);
      const missing = scanned.icons.filter((n) => !cut.has(n));
      const unused = (meta.icons ?? []).filter((n) => !scanned.icons.includes(n));
      if (missing.length) failures.push(`the source draws icon(s) the font was not cut for: ${missing.join(', ')}`);
      if (unused.length) console.log(`       ${unused.length} cut name(s) nothing draws: ${unused.join(', ')}`);
      if (!missing.length && !unused.length) console.log(`icons — the cut matches a fresh scan (${scanned.icons.length} names)`);

      /* And the FILE, not only the list the cut recorded: `font-ligatures.mjs` reads the served
         WOFF2 and says which names it can draw and what each glyph is for. A subsetter that kept
         more than it was asked for, or a font swapped under the recorded name, fails here. */
      checks += 1;
      const font = describeIconFont(readFileSync(served));
      const { problems, aliases } = cutToNames(font, scanned.icons);
      for (const problem of problems) failures.push(`${meta.file}: ${problem}`);
      if (!problems.length) {
        console.log(
          `icons — the served font holds ${font.glyphs} glyphs: ${font.icons} icon(s), ${font.letters} letter(s) their names are typed with, .notdef, and nothing else`,
        );
      }
      if (aliases.length) console.log(`       ${aliases.length} more name(s) draw the same glyphs: ${aliases.join(', ')}`);
    }
  }
}

/* ── The sheet ── */
const sourcePrefixed = new Set();
for (const m of readFileSync(SOURCE_SHEET, 'utf8').matchAll(/(-(?:webkit|moz|ms|o)-[a-z-]+)\s*:/g)) sourcePrefixed.add(m[1]);

for (const name of sheets) {
  const css = readFileSync(join(assets, name), 'utf8');
  const { size } = statSync(join(assets, name));
  console.log(`${name} — ${size} bytes`);

  checks += 1;
  if (size > SHEET_CEILING) failures.push(`${name}: ${size} bytes, over the ${SHEET_CEILING}-byte tripwire — check source() in ${SOURCE_SHEET}`);
  else console.log(`  ✓ under the ${SHEET_CEILING}-byte tripwire`);

  const before = failures.length;
  for (const block of css.split('}')) {
    const body = block.slice(block.lastIndexOf('{') + 1);
    const plain = (body.match(/(?:^|[;\s])backdrop-filter\s*:/g) ?? []).length;
    const webkit = (body.match(/-webkit-backdrop-filter\s*:/g) ?? []).length;
    if (plain !== webkit) failures.push(`${name}: ${plain} backdrop-filter against ${webkit} prefixed, in …${block.slice(-80)}`);
  }
  checks += 1;
  if (failures.length === before) {
    console.log(`  ✓ ${(css.match(/-webkit-backdrop-filter\s*:/g) ?? []).length} backdrop-filter declaration(s), each paired`);
  }

  /* The framework's internal properties ship under the short prefix (`build/sheet.mjs`), in the
     compressed build. `--tw-` anywhere in what shipped means the rename missed something, and a
     property renamed in the sheet but named in a script is one nothing reads. The original
     prefix is expected, and looked for, only in a `MANGLE=0` build. */
  if (mangled) {
    checks += 1;
    const leaks = [name, ...others].filter((f) => readFileSync(f === name ? join(assets, name) : f, 'utf8').includes('--tw-'));
    if (leaks.length) failures.push(`--tw- survives in ${leaks.join(', ')}: the build ships it as --v-`);
    else console.log(`  ✓ ${(css.match(/--v-/g) ?? []).length} internal property reference(s), all under --v-; no --tw- in the sheet, the script or the document`);
  } else console.log('  (MANGLE=0: the internal properties keep their --tw- prefix)');

  /* Every OTHER custom property ships under a short name, unless a script names it
     (`build/sheet.mjs`, "The other custom properties"). Three things have to hold, and each is
     a way the rename could have gone half-way:
       · every property in the sheet is one the build assigned, one a script names, or `--v-…`;
       · no original name the build renamed is written in the script or the document, where it
         would set or read a property the sheet no longer has;
       · the map is one to one. */
  if (mangled && built.properties) {
    const assignedProps = new Set(Object.values(built.properties));
    const scriptNames = new Set(built.scriptProperties ?? []);
    const inSheet = new Set(css.match(/--[A-Za-z_][\w-]*/g) ?? []);
    checks += 1;
    const unknownProps = [...inSheet].filter((n) => !assignedProps.has(n) && !scriptNames.has(n) && !n.startsWith('--v-'));
    if (unknownProps.length) failures.push(`${name}: custom propert(ies) the build neither renamed nor kept for a script: ${unknownProps.join(', ')}`);
    checks += 1;
    const renamed = Object.keys(built.properties);
    const stale = [];
    for (const file of others) {
      const text = readFileSync(file, 'utf8');
      for (const original of renamed) {
        if (new RegExp(`${original.replace(/[-]/g, '\\-')}(?![\\w-])`).test(text)) stale.push(`${original} in ${file}`);
      }
    }
    if (stale.length) failures.push(`a renamed custom property is still named outside the sheet: ${stale.slice(0, 6).join('; ')}`);
    checks += 1;
    if (assignedProps.size !== renamed.length) failures.push('two custom properties were given one short name');
    if (!unknownProps.length && !stale.length && assignedProps.size === renamed.length) {
      const keptHere = [...scriptNames].filter((n) => inSheet.has(n));
      console.log(`  ✓ ${renamed.length} custom properties under short names; ${keptHere.length} kept because a script names them (${keptHere.join(', ')})`);
    }
  }

  /* Lightning CSS is told not to compile `light-dark()` (`css.lightningcss.exclude` in
     `vite.config.ts`), because compiling it puts two helper properties beside every
     `color-scheme` declaration. So the function must not be used: it would ship as written, and
     the browsers at the bottom of `cssTarget` do not have it. */
  checks += 1;
  if (/--lightningcss-/.test(css)) failures.push(`${name}: carries Lightning CSS's light-dark() helper properties; check css.lightningcss.exclude`);
  else if (/light-dark\(/.test(css)) failures.push(`${name}: uses light-dark(), which this build does not compile; remove the exclusion in vite.config.ts or the function`);
  else console.log('  ✓ no light-dark(), and none of its helper properties');

  /* No comment of any kind. Tailwind heads what it generates with a `/*!` banner that a
     minifier keeps; the build takes it out and ships the notice as `third-party-notices.txt`
     (`sheetText` in `vite.config.ts`). A comment in the sheet means that transform stopped
     matching. */
  checks += 1;
  const comment = css.match(/\/\*[\s\S]*?\*\//);
  if (comment) failures.push(`${name}: the sheet ships a comment: ${comment[0].slice(0, 80)}`);
  else console.log('  ✓ no comment in the sheet');

  const missing = [...sourcePrefixed].filter((prop) => !css.includes(`${prop}:`));
  checks += sourcePrefixed.size;
  if (missing.length) failures.push(`${name}: the source writes ${missing.join(', ')} and the output has none — check build.cssTarget`);
  else console.log(`  ✓ all ${sourcePrefixed.size} prefixed properties the source writes survived minification`);
}

/* ── The notice that left the sheet ── */
{
  const notices = join(assets, '..', 'third-party-notices.txt');
  checks += 1;
  if (!existsSync(notices)) failures.push('dist/client/third-party-notices.txt is missing: the sheet has no banner, so the notice must ship as a file');
  else {
    const text = readFileSync(notices, 'utf8');
    if (!/tailwindcss v\d/.test(text) || !/MIT License/.test(text) || !/Permission is hereby granted/.test(text)) {
      failures.push('third-party-notices.txt does not carry Tailwind\'s name, version and licence text');
    } else console.log(`third-party-notices.txt — ${text.length} bytes, names ${text.match(/tailwindcss v[\d.]+/)[0]} and carries its licence`);
  }
}

console.log(`\n${checks} assertion(s) over ${sheets.length} sheet(s).`);
if (failures.length) {
  console.error(`\n${failures.length} failure(s):`);
  for (const f of failures) console.error(`  ✗ ${f}`);
  process.exit(1);
}
console.log('CSS gate passed.');
