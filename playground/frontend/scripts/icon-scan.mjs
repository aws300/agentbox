#!/usr/bin/env node
/**
 * Every Material Symbols glyph name this app can draw, derived from the source rather than
 * from a hand-kept list.
 *
 * WHY THIS IS A SCAN AND NOT A LIST
 * ─────────────────────────────────
 * `design-lite` and the sign-in portal carry a literal `ICONS = [...]`: a handful of hand-written
 * HTML documents. A Solid console names icons in props, object fields, `<Icon name>` sites and
 * mock fixtures, a couple of hundred places, and a literal list over that rots in the worst way: a
 * glyph the font does not carry renders its own NAME as text, wide, with a green build.
 *
 * This file is the same in every frontend of this repository (`viewer/frontend` and
 * `playground/frontend`): what differs between apps is their source, which it reads, and
 * at most the extra JSON directories an app lists beside it (`EXTRA_SOURCES`), not this file. Nothing checks that the copies agree, so they are kept in step by hand; an older copy
 * that reads quoted words, comments included, cuts a manual's example names (`folder`,
 * `database`) into the font. `icon-scan.test.mjs` holds it to that (a manual's example names
 * nothing).
 *
 * So the list is computed, every build. `vite.config.ts`'s `iconFont()` plugin calls this,
 * compares the answer with what the checked-in font was cut for, and only re-cuts when they
 * differ. That is what keeps Python off the critical path of an ordinary build (see
 * `scripts/subset-icons.py`) while still making a stale font impossible to ship.
 *
 * THE STRATEGY: A NAME COUNTS ONLY WHERE AN ICON IS NAMED
 * ───────────────────────────────────────────────────────
 * Every glyph this app draws goes through ONE sink, `<Icon name={…}>` in `components/ui/Icon.tsx`,
 * and everything that reaches that sink is — by the convention the template already follows — held
 * in something whose NAME ends in `icon`/`icons`: an `icon="…"` prop, an `emptyIcon` prop, an
 * `icon: '…'` field in a navigation list or a mock fixture, a `notificationIcon` lookup map. So
 * the scan parses each file (Vite's own oxc parser, see `parse` below) and takes a string as a
 * candidate only in these places:
 *
 *   1. a JSX attribute that is a known sink (`ICON_SINKS`: `<Icon name>`, `<MenuRow trailing>`) or
 *      whose own name ends in `icon`/`icons` — `icon`, `emptyIcon`, `data-icon`;
 *   2. an object property with such a key — `{ icon: 'search' }`, and `"icon": "search"` in JSON;
 *   3. a `const`/`let`/function with such a name — `const variantIcon = { error: 'error' }`,
 *      `const TREND_ICONS = ['trending_up', 'trending_down']`, `function fileIcon(kind) { … }`;
 *   4. a parameter with such a name: its default, and the argument a call in the same file passes
 *      for it — `const emptyCard = (icon: string, …) => …` makes `emptyCard('folder_off', …)` count;
 *   5. an assignment to such a name — `icon = 'check'`, `row.icon = 'check'`.
 *
 * Inside one of those the scan follows VALUES and nothing else: both arms of a ternary and of
 * `??`/`||`/`&&` (never the condition), array elements, object property values (never the keys),
 * and what a function returns (never an `if` test or a `case` label). It does not look inside a
 * call's arguments, so `icon: t('nav.home')` contributes nothing.
 *
 * What it therefore never reads: comments, test files, the locale catalogues, CSS, and every
 * string that is not in one of the five places — an `id: 'note'`, a `variant="circle"`, a
 * `typeof x === 'function'`, a JSON key or a `"state": "percent"`.
 *
 * DECLARING A NAME THE SCAN CANNOT REACH
 * ──────────────────────────────────────
 * One way, and it is rule 3 above: write the names in a `const` whose name ends in `Icon`/`Icons`
 * (or `_ICON`/`_ICONS`), next to the code that picks one.
 *
 *     const DIRECTION_ICONS = ['arrow_back', 'arrow_forward'] as const;   // found: both are cut
 *     <Icon name={DIRECTION_ICONS[index]} />
 *
 * That covers a name assembled at runtime (`` `arrow_${dir}` `` is invisible here exactly as a
 * computed class name is invisible to Tailwind's scanner — list the results in such a `const`), a
 * name that arrives through a prop or a field NOT named for an icon, and a name the backend sends.
 * Prefer naming the prop or the field `…Icon` in the first place; then nothing needs declaring.
 * There is deliberately no comment directive and no separate safelist file: a second list is a
 * list that rots, and the `const` is the code.
 *
 * WHY ONLY THOSE PLACES
 * ─────────────────────
 * The cut list is a CHECKED-IN artefact that every build and test run compares with a fresh scan,
 * so a false positive is a build failure waiting for an ordinary word: a scan of every quoted
 * `snake_case` token would take `title`, `select`, `filter`, `note` or `details` in a string, a
 * locale key or a comment for an icon, and stop the build on "icon font is out of step".
 *
 * THE INVENTORY IS RENDERABLE NAMES, NOT GLYPH NAMES
 * ──────────────────────────────────────────────────
 * An icon is drawn by a ligature substitution, and the pinned font has 4,271 ligature sequences
 * against 4,013 glyphs: `smartphone` substitutes to a glyph called `mobile`, `phone` to `call`,
 * `draft` to `note`, `location_on` to `place`. Most names equal their glyph, so resolving against
 * the glyph order would throw away every alias invisibly, and an alias a console draws would render
 * as a word. What this returns are NAMES, and `subset-icons.py` maps them to glyphs before cutting:
 * do not pass these straight to a subsetter.
 *
 * WHAT IT CANNOT SEE
 * ──────────────────
 * A name written nowhere the five rules look: anything a build step discovers by reading source
 * text has to be written where that step looks, and the section above says where.
 *
 * A file the parser rejects is an ERROR here, not a skipped file: skipping would be a silent false
 * negative, and the build is about to fail on the same syntax anyway.
 *
 * Run it directly to see the answer:
 *
 *     node scripts/icon-scan.mjs           # the resolved glyph list, one per line
 *     node scripts/icon-scan.mjs --json    # { glyphs, candidates, dropped }
 */

import { existsSync, readFileSync, readdirSync } from 'node:fs';
import { dirname, join, relative, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';
/* Vite's re-export of the oxc parser it builds with: no new dependency, and this file and the
   compiler cannot disagree about what is a comment or a string. */
import { parseSync } from 'vite';

const ROOT = resolve(dirname(fileURLToPath(import.meta.url)), '..');

/** The full glyph inventory of the pinned package, written by `scripts/subset-icons.py`. */
export const GLYPH_INVENTORY = join(ROOT, 'scripts', 'material-symbols-glyphs.txt');

/**
 * Where a glyph name can be written, and where it deliberately cannot.
 *
 * `src/` is the app. `public/mock/` is the mock server's fixtures, which carry `"icon"` fields
 * that reach the page as props — a fixture is source as far as this question goes.
 *
 * `src/generated/` is EXCLUDED, and that is load-bearing: `src/generated/icon-font.ts` records the
 * cut list under a key called `icons`, so scanning it would make the set self-perpetuating (a
 * glyph removed from the app would be cut forever, and the font would never shrink).
 *
 * The locale catalogues (`src/locales/`, `public/assets/locales/`) are excluded too. They hold
 * prose and its keys; an icon name is not translated, so nothing there can name one, and a
 * section that happens to be called `icon` must not turn its wording into glyphs.
 *
 * Test files are excluded: what a test writes is not drawn by the app.
 */
const SOURCES = [
  { dir: 'src', exts: ['.ts', '.tsx', '.json'] },
  { dir: join('public', 'mock'), exts: ['.json'] },
];
const EXCLUDED_DIRS = [join('src', 'generated'), join('src', 'locales')];

/**
 * More directories of JSON an app ships with icon fields in (a console's scene packs), read as
 * `public/mock/` is. An app names them in `scripts/icon-sources.json` beside this file, so this
 * file stays the same in every app; the template has no such file, so none:
 *
 *     { "json": ["public/packs"] }
 */
export const EXTRA_SOURCES = join('scripts', 'icon-sources.json');

/** `SOURCES` and the app's extra JSON directories (`EXTRA_SOURCES`), for an app at `root`. */
function sourcesOf(root) {
  const file = join(root, EXTRA_SOURCES);
  if (!existsSync(file)) return SOURCES;
  const extra = JSON.parse(readFileSync(file, 'utf8')).json;
  if (!Array.isArray(extra) || !extra.every((dir) => typeof dir === 'string')) {
    throw new Error(`${EXTRA_SOURCES}: "json" must be a list of directories, e.g. ["public/packs"]`);
  }
  return [...SOURCES, ...extra.map((dir) => ({ dir, exts: ['.json'] }))];
}
const TEST_FILE = /\.(test|spec)\.[cm]?[jt]sx?$/;
const TEST_DIR = /^__(tests|mocks)__$/;

/**
 * The shape of a glyph name: one lowercase `snake_case` word, two characters minimum — which is
 * what keeps the font's single-letter glyphs (the ASCII the ligature names are spelled with) out
 * of the candidate set. A URL, a class list or a sentence in an icon position fails this and is
 * not a candidate at all.
 */
const NAME = /^[a-z][a-z0-9_]+$/;

/**
 * "Named for an icon": the whole name is `icon`/`icons`, or it ENDS in one — `emptyIcon`,
 * `data-icon`, `leading_icon`, `variantIcon`, `TREND_ICONS`.
 *
 * Ends, not contains, and the difference is the false positives this file exists to remove:
 * `iconOnly`, `iconSize="label"` and `iconClass="block"` are about an icon without naming one.
 */
const ICON_NAMED = /(?:^|[-_])icons?$|Icons?$|(?:^|_)ICONS?$/;
const iconNamed = (name) => typeof name === 'string' && ICON_NAMED.test(name);

/**
 * Props that carry a glyph name without being named for it, by component.
 *
 * `Icon`'s `name` is the sink itself. `MenuRow`'s `trailing` is the one other prop in the shared
 * layer that is handed straight to `<Icon name>`. A NEW component should call its prop `…Icon`
 * and need no entry here; this table is for the shared components that already exist, so that
 * this file can stay byte-identical across the apps that copy it.
 */
const ICON_SINKS = { Icon: ['name'], MenuRow: ['trailing'] };

/** A function-like node: the three shapes `(icon) => …` can be written in. */
const isFunction = (node) =>
  node?.type === 'ArrowFunctionExpression'
  || node?.type === 'FunctionExpression'
  || node?.type === 'FunctionDeclaration';

/** `icon`, `icon = 'x'`, and `...icons` as parameters all bind one identifier. */
function paramName(param) {
  if (param?.type === 'AssignmentPattern') return paramName(param.left);
  if (param?.type === 'RestElement') return paramName(param.argument);
  return param?.type === 'Identifier' ? param.name : null;
}

/** An object or JSX key as text, or `null` for a computed one. */
function keyName(key, computed) {
  if (computed) return null;
  if (key.type === 'Identifier' || key.type === 'JSXIdentifier') return key.name;
  if (key.type === 'Literal' && typeof key.value === 'string') return key.value;
  if (key.type === 'JSXNamespacedName') return `${key.namespace.name}:${key.name.name}`;
  return null;
}

/**
 * The candidate icon names one TypeScript/TSX source writes. Exported for the tests.
 *
 * `file` is only used to pick the grammar (`.tsx` allows JSX) and to name the file in an error.
 */
export function iconNamesInSource(file, text) {
  const parsed = parseSync(file, text);
  if (parsed.errors.length) {
    throw new Error(`icon-scan: cannot parse ${file}: ${parsed.errors[0].message}`);
  }
  const names = new Set();
  const add = (value) => {
    if (typeof value === 'string' && NAME.test(value)) names.add(value);
  };

  /** Follow the VALUES of an expression that is in an icon position. See the header. */
  const collect = (node) => {
    if (!node) return;
    switch (node.type) {
      case 'Literal':
        add(node.value);
        break;
      case 'TemplateLiteral':
        /* A template literal with no substitution is a string like any other; one WITH a
           substitution is a runtime name, which has to be declared (see the header). */
        if (node.expressions.length === 0) add(node.quasis[0].value.cooked);
        break;
      case 'JSXExpressionContainer':
      case 'ParenthesizedExpression':
      case 'TSAsExpression':
      case 'TSSatisfiesExpression':
      case 'TSNonNullExpression':
        collect(node.expression);
        break;
      case 'ConditionalExpression':
        collect(node.consequent);
        collect(node.alternate);
        break;
      case 'LogicalExpression':
        collect(node.left);
        collect(node.right);
        break;
      case 'SequenceExpression':
        collect(node.expressions.at(-1));
        break;
      case 'AssignmentPattern':
        collect(node.right);
        break;
      case 'SpreadElement':
        collect(node.argument);
        break;
      case 'ArrayExpression':
        node.elements.forEach(collect);
        break;
      case 'ObjectExpression':
        for (const property of node.properties) {
          collect(property.type === 'SpreadElement' ? property.argument : property.value);
        }
        break;
      case 'MemberExpression':
        /* `{ up: 'north', down: 'south' }[dir]` — the names are in the object. */
        collect(node.object);
        break;
      case 'ArrowFunctionExpression':
      case 'FunctionExpression':
      case 'FunctionDeclaration':
        if (node.body?.type === 'BlockStatement') collectReturns(node.body);
        else collect(node.body);
        break;
      default:
        /* Identifiers, calls, JSX: nothing here names an icon. A call's ARGUMENTS in particular
           are not followed — `icon: t('nav.home')` passes a translation key, not a glyph. */
        break;
    }
  };

  /** What a function body returns — its `return` arguments, not its tests or `case` labels. */
  const collectReturns = (node) => {
    if (!node || typeof node !== 'object') return;
    if (Array.isArray(node)) {
      node.forEach(collectReturns);
      return;
    }
    if (node.type === 'ReturnStatement') {
      collect(node.argument);
      return;
    }
    /* Statements only: an expression cannot contain a `return` of THIS function, and a nested
       function's returns are its own. */
    if (isFunction(node)) return;
    if (!/Statement$|^SwitchCase$|^CatchClause$/.test(node.type ?? '')) return;
    for (const [key, child] of Object.entries(node)) {
      if (key === 'test' || key === 'discriminant') continue;
      collectReturns(child);
    }
  };

  /* Rule 4 needs to know, at a call, which argument positions the callee names for an icon. Only
     functions declared by name in THIS file are known; that is the template's `emptyCard(icon, …)`
     shape. A function imported from elsewhere takes its icon as a prop or a field instead. */
  const iconParams = new Map();
  const noteFunction = (name, fn) => {
    const positions = fn.params.flatMap((param, index) => (iconNamed(paramName(param)) ? [index] : []));
    if (positions.length) iconParams.set(name, positions);
  };
  const visit = (node, enter) => {
    if (!node || typeof node !== 'object') return;
    if (Array.isArray(node)) {
      for (const child of node) visit(child, enter);
      return;
    }
    if (typeof node.type === 'string') enter(node);
    for (const [key, child] of Object.entries(node)) {
      if (key !== 'type' && child && typeof child === 'object') visit(child, enter);
    }
  };
  visit(parsed.program, (node) => {
    if (node.type === 'FunctionDeclaration' && node.id) noteFunction(node.id.name, node);
    else if (node.type === 'VariableDeclarator' && node.id.type === 'Identifier' && isFunction(node.init)) {
      noteFunction(node.id.name, node.init);
    }
  });

  visit(parsed.program, (node) => {
    switch (node.type) {
      case 'JSXOpeningElement': {
        /* `<Icon>` and `<ui.Icon>` are the same component. */
        const element = node.name.type === 'JSXMemberExpression' ? node.name.property.name : node.name.name;
        const sinks = (Object.hasOwn(ICON_SINKS, element) && ICON_SINKS[element]) || [];
        for (const attribute of node.attributes) {
          if (attribute.type !== 'JSXAttribute') continue;
          const name = keyName(attribute.name, false);
          if (sinks.includes(name) || iconNamed(name)) collect(attribute.value);
        }
        break;
      }
      case 'Property':
        if (iconNamed(keyName(node.key, node.computed))) collect(node.value);
        break;
      case 'VariableDeclarator':
        if (node.id.type === 'Identifier' && iconNamed(node.id.name)) collect(node.init);
        break;
      case 'FunctionDeclaration':
        if (node.id && iconNamed(node.id.name)) collect(node);
        break;
      case 'AssignmentPattern':
        if (iconNamed(paramName(node.left))) collect(node.right);
        break;
      case 'AssignmentExpression': {
        const target = node.left.type === 'MemberExpression'
          ? keyName(node.left.property, node.left.computed)
          : paramName(node.left);
        if (iconNamed(target)) collect(node.right);
        break;
      }
      case 'CallExpression':
        if (node.callee.type === 'Identifier' && iconParams.has(node.callee.name)) {
          for (const index of iconParams.get(node.callee.name)) collect(node.arguments[index]);
        }
        break;
      default:
        break;
    }
  });
  return [...names].sort();
}

/**
 * The candidate icon names one JSON document writes: every string under a key named for an icon
 * — `"icon": "search"`, `"icons": ["add", "remove"]`. Keys are never names, and neither is a
 * string under any other key. Exported for the tests.
 */
export function iconNamesInJson(text) {
  const names = new Set();
  const descend = (value, inIcon) => {
    if (typeof value === 'string') {
      if (inIcon && NAME.test(value)) names.add(value);
    } else if (Array.isArray(value)) {
      for (const item of value) descend(item, inIcon);
    } else if (value && typeof value === 'object') {
      for (const [key, item] of Object.entries(value)) descend(item, inIcon || iconNamed(key));
    }
  };
  descend(JSON.parse(text), false);
  return [...names].sort();
}

function walk(root, dir, exts, out) {
  if (!existsSync(dir)) return out;
  for (const entry of readdirSync(dir, { withFileTypes: true })) {
    const abs = join(dir, entry.name);
    if (entry.isDirectory()) {
      if (entry.name === 'node_modules' || entry.name.startsWith('.')) continue;
      if (TEST_DIR.test(entry.name) || EXCLUDED_DIRS.includes(relative(root, abs))) continue;
      walk(root, abs, exts, out);
    } else if (exts.some((ext) => entry.name.endsWith(ext)) && !TEST_FILE.test(entry.name)) {
      out.push(abs);
    }
  }
  return out;
}

/**
 * Every file the scan reads, in a stable order so the candidate list is stable.
 *
 * `root` is the app directory; it defaults to this app and is a parameter so the tests can point
 * the scan at a fixture tree.
 */
export function scannedFiles(root = ROOT) {
  const files = [];
  for (const { dir, exts } of sourcesOf(root)) walk(root, resolve(root, dir), exts, files);
  return files.sort();
}

/** The inventory as a Set, or `null` when it has not been generated yet. */
export function glyphUniverse() {
  if (!existsSync(GLYPH_INVENTORY)) return null;
  const names = readFileSync(GLYPH_INVENTORY, 'utf8')
    .split('\n')
    .map((line) => line.trim())
    .filter((line) => line.length > 0 && !line.startsWith('#'));
  return new Set(names);
}

/**
 * Scan the tree.
 *
 * Returns `icons` (sorted — the names to cut for), `candidates` (every string written in an icon
 * position that has the shape of a name, sorted) and `dropped` (the candidates the font cannot
 * render: a brand mark such as `github`, which `Icon` paints from an SVG — or a misspelt name,
 * which will render as a word). `icons` is `null` when the inventory is missing — the caller
 * cannot resolve anything then and must run `subset-icons.py`, which writes it.
 */
export function scanIcons(root = ROOT) {
  const universe = glyphUniverse();
  const candidates = new Set();
  for (const file of scannedFiles(root)) {
    const text = readFileSync(file, 'utf8');
    const names = file.endsWith('.json') ? iconNamesInJson(text) : iconNamesInSource(file, text);
    for (const name of names) candidates.add(name);
  }
  const sortedCandidates = [...candidates].sort();
  if (!universe) return { icons: null, candidates: sortedCandidates, dropped: [] };
  return {
    icons: sortedCandidates.filter((name) => universe.has(name)),
    candidates: sortedCandidates,
    dropped: sortedCandidates.filter((name) => !universe.has(name)),
  };
}

if (process.argv[1] && resolve(process.argv[1]) === resolve(fileURLToPath(import.meta.url))) {
  const result = scanIcons();
  if (!result.icons) {
    process.stderr.write(
      `${GLYPH_INVENTORY} is missing — run \`python3 scripts/subset-icons.py\`, which writes it.\n`,
    );
    process.exit(1);
  }
  process.stdout.write(
    process.argv.includes('--json')
      ? `${JSON.stringify({ icons: result.icons, candidates: result.candidates.length, dropped: result.dropped.length })}\n`
      : `${result.icons.join('\n')}\n`,
  );
}
