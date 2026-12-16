/**
 * Compressed class names: `flex items-center gap-3` ships as `a b c`, in the markup, the
 * script and the stylesheet alike. `vite.config.ts` wires these functions into the build;
 * `build/classes.test.mjs` tests them without one.
 *
 * ── The contract ─────────────────────────────────────────────────────────────
 *
 * A class is written in exactly three places, and nowhere else:
 *
 *   1. a JSX attribute named `class`, or whose name ends in `Class` (a prop that carries classes
 *      to a component: `triggerClass`, `padClass`);
 *   2. an argument of `cn(...)`;
 *   3. a template literal tagged `tw`.
 *
 * Inside those it follows VALUES, never decisions: the whole expression; both branches of a
 * conditional but not its test; the right of `&&`; both sides of `||` and `??`; the elements of
 * an array; the string keys of an object (whose values are the conditions). It never enters a
 * comparison, a member access (`SIZES[props.size]`) or the arguments of any other call
 * (`t('page.hello')`), and in a template literal it leaves alone a token that touches an
 * interpolation, because `size-${n}` is half a class.
 *
 * ── Why positions, and not every string that looks like a class ─────────────
 *
 * Renaming every string that matches a class in the sheet would also rename `'grid'` in
 * `display: 'grid'`, `'auto'` in a mode, a translation key, an icon name. A rename keyed to a
 * SYNTACTIC position cannot touch a string that is not a class, and the same walk counts the
 * classes and rewrites them, so the two cannot disagree.
 *
 * The cost: a class string outside those positions (a plain constant, a record of variants) keeps
 * its long name while its rule is renamed, and the element loses its style. That is what `tw` is
 * for, and `scripts/check-classes.mjs` fails a build in which an unambiguous original name (one
 * with `-`, `:` or `[`) survives in the shipped script or markup.
 *
 * ── What is refused outright ─────────────────────────────────────────────────
 *
 * A class position the walk can see but cannot rewrite safely is an ERROR, not a skip: a string
 * with an escape (its source text is not its value), an identifier or computed key in a class
 * object (`{ active: on }`). Skipping one would leave that occurrence long while every other
 * occurrence of the class is renamed, so the build stops and names the file and line.
 */
import { readFileSync, readdirSync } from 'node:fs';
import { join, relative } from 'node:path';
import MagicString from 'magic-string';
import { parseSync } from 'oxc-parser';
import { transform as transformCss } from 'lightningcss';

/** A JSX attribute that carries classes. */
const CLASS_ATTRIBUTE = /^class$|Class$/;

/**
 * Never generated. Content blockers hide elements by class with rules like `.ad`, `.ads` and
 * `.adv`, so a short name starting with `ad`, in any case, could make an element vanish for some
 * readers. `dark` and `light` are set on the root from script and never renamed, so a short name
 * equal to one would put every element carrying it under that mode's rules.
 */
const RESERVED = /^ad/i;
const RESERVED_NAMES = new Set(['dark', 'light']);

const FIRST = 'abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ';
const REST = `${FIRST}0123456789`;

/** Short names in order: every one-character name, then every two-character one, and so on. */
export function* shortNames() {
  for (let length = 1; ; length += 1) {
    const index = new Array(length).fill(0);
    for (;;) {
      const name = index.map((n, i) => (i === 0 ? FIRST : REST)[n]).join('');
      if (!RESERVED.test(name) && !RESERVED_NAMES.has(name)) yield name;
      let i = length - 1;
      while (i >= 0 && index[i] === (i === 0 ? FIRST : REST).length - 1) index[i--] = 0;
      if (i < 0) break;
      index[i] += 1;
    }
  }
}

/**
 * Where the classes are in one source file: `[{ start, end, token }]` at exact UTF-16 offsets,
 * plus the `tw` tags (`[start, end]`) the rewrite removes. Throws on a position it refuses.
 */
export function classSites(code, filename) {
  const parsed = parseSync(filename, code);
  if (parsed.errors.length) throw new Error(`${filename}: cannot parse: ${parsed.errors[0].message}`);

  const sites = [];
  const tags = [];
  const where = (offset) => {
    const before = code.slice(0, offset).split('\n');
    return `${filename}:${before.length}:${before.at(-1).length + 1}`;
  };
  const refuse = (node, why) => {
    throw new Error(`${where(node.start)}: ${why}. See the class contract in build/classes.mjs.`);
  };

  /** Each whitespace-separated token of `text`, which starts at `offset` in the file. */
  const tokens = (text, offset, keep = () => true) => {
    for (const m of text.matchAll(/\S+/g)) {
      if (keep(m.index, m[0])) sites.push({ start: offset + m.index, end: offset + m.index + m[0].length, token: m[0] });
    }
  };

  const string = (node) => {
    const body = node.raw.slice(1, -1);
    if (body !== node.value) refuse(node, 'a class string may not contain an escape');
    tokens(body, node.start + 1);
  };

  const template = (node) => {
    const last = node.quasis.length - 1;
    node.quasis.forEach((quasi, i) => {
      const { raw, cooked } = quasi.value;
      if (raw !== cooked) refuse(quasi, 'a class template may not contain an escape');
      const offset = quasi.start + 1;
      if (code.slice(offset, offset + raw.length) !== raw) refuse(quasi, 'template text not where the parser said');
      /* A token flush against `${` or `}` is glued to an interpolation: half a class. */
      tokens(raw, offset, (at, token) => !(i > 0 && at === 0) && !(i < last && at + token.length === raw.length));
    });
  };

  /** A value in a class position. Calls to `cn` and `tw` templates are left to the outer walk. */
  const value = (node) => {
    if (!node) return;
    switch (node.type) {
      case 'Literal':
        if (typeof node.value === 'string') string(node);
        break;
      case 'TemplateLiteral':
        template(node);
        break;
      case 'ConditionalExpression':
        value(node.consequent);
        value(node.alternate);
        break;
      case 'LogicalExpression':
        if (node.operator !== '&&') value(node.left);
        value(node.right);
        break;
      case 'ArrayExpression':
        for (const element of node.elements) value(element?.type === 'SpreadElement' ? element.argument : element);
        break;
      case 'ObjectExpression':
        for (const property of node.properties) {
          if (property.type !== 'Property') refuse(property, 'a class object may not be spread');
          else if (property.computed || property.key.type !== 'Literal' || typeof property.key.value !== 'string') {
            refuse(property, "a class object's keys must be string literals, `{ 'is-on': on }`");
          } else string(property.key);
        }
        break;
      case 'JSXExpressionContainer':
      case 'ParenthesizedExpression':
      case 'TSAsExpression':
      case 'TSSatisfiesExpression':
      case 'TSNonNullExpression':
        value(node.expression);
        break;
      case 'SequenceExpression':
        value(node.expressions.at(-1));
        break;
      default:
        /* An identifier, a member access, any other call, a comparison: not a class here. */
        break;
    }
  };

  const visit = (node) => {
    if (!node || typeof node !== 'object') return;
    if (Array.isArray(node)) {
      node.forEach(visit);
      return;
    }
    if (node.type === 'JSXAttribute' && node.name.type === 'JSXIdentifier' && CLASS_ATTRIBUTE.test(node.name.name)) {
      value(node.value);
    } else if (node.type === 'CallExpression' && node.callee.type === 'Identifier' && node.callee.name === 'cn') {
      node.arguments.forEach(value);
    } else if (node.type === 'TaggedTemplateExpression' && node.tag.type === 'Identifier' && node.tag.name === 'tw') {
      template(node.quasi);
      tags.push([node.tag.start, node.quasi.start]);
    }
    for (const [key, child] of Object.entries(node)) {
      if (key !== 'type' && child && typeof child === 'object') visit(child);
    }
  };
  visit(parsed.program);

  sites.sort((a, b) => a.start - b.start);
  return { sites, tags };
}

/** Every `.ts`/`.tsx` under `dir`, sorted, tests excluded: the files the pre-pass counts. */
export function sourceFiles(dir) {
  const out = [];
  const walk = (current) => {
    for (const entry of readdirSync(current, { withFileTypes: true })) {
      const abs = join(current, entry.name);
      if (entry.isDirectory()) walk(abs);
      else if (/\.tsx?$/.test(entry.name) && !/\.(test|spec)\.tsx?$/.test(entry.name) && !entry.name.endsWith('.d.ts')) {
        out.push(abs);
      }
    }
  };
  walk(dir);
  return out.sort((a, b) => (a < b ? -1 : a > b ? 1 : 0));
}

/** How often each class token is written, over `files`. */
export function countClasses(files, root) {
  const counts = new Map();
  for (const file of files) {
    const { sites } = classSites(readFileSync(file, 'utf8'), relative(root, file));
    for (const { token } of sites) counts.set(token, (counts.get(token) ?? 0) + 1);
  }
  return counts;
}

/**
 * The map, original → short. The most-written class gets the shortest name; ties go by the
 * original name, compared by code unit rather than by locale, so the map is the same on every
 * machine and in both of the build's passes (the client bundle and the prerender).
 */
export function assignNames(counts) {
  const order = [...counts].sort((a, b) => b[1] - a[1] || (a[0] < b[0] ? -1 : a[0] > b[0] ? 1 : 0));
  const names = shortNames();
  return new Map(order.map(([token]) => [token, names.next().value]));
}

/** Rewrite one source file's classes through `map`, and drop its `tw` tags. */
export function rewriteSource(code, filename, map) {
  const { sites, tags } = classSites(code, filename);
  if (!sites.length && !tags.length) return null;
  const s = new MagicString(code);
  for (const { start, end, token } of sites) {
    const short = map.get(token);
    /* The pre-pass read the same file with the same walk, so a miss means the file on disk and
       the code being built are not the same text: a plugin before this one changed it. */
    if (!short) throw new Error(`${filename}: class "${token}" was not counted by the pre-pass`);
    s.overwrite(start, end, short);
  }
  /* `tw` returns its string unchanged, so the tag is dead weight once the tokens are renamed:
     `tw\`a b\`` becomes the template literal it tagged. */
  for (const [start, end] of tags) s.remove(start, end);
  return { code: s.toString(), map: s.generateMap({ hires: true, source: filename }) };
}

/** Rename every class component of a lightningcss selector tree, `:has()`/`:where()` included. */
function renameSelector(node, map, seen, kept) {
  if (!node || typeof node !== 'object') return;
  if (Array.isArray(node)) {
    for (const child of node) renameSelector(child, map, seen, kept);
    return;
  }
  if (node.type === 'class' && typeof node.name === 'string' && !seen.has(node)) {
    seen.add(node);
    const short = map.get(node.name);
    if (short) node.name = short;
    else kept.add(node.name);
    return;
  }
  for (const value of Object.values(node)) renameSelector(value, map, seen, kept);
}

/**
 * Rename the class selectors of a stylesheet through `map`. A class the map does not hold stays
 * as it is and is reported in `kept` (one set from script, like `dark`, or a rule no markup
 * asks for). If a kept class is ALSO a generated short name, two different classes would share
 * one name in the shipped page, so that is an error.
 */
export function rewriteStylesheet(css, filename, map) {
  const seen = new WeakSet();
  const kept = new Set();
  const { code } = transformCss({
    filename,
    code: Buffer.from(css),
    visitor: {
      Selector(selector) {
        renameSelector(selector, map, seen, kept);
        return selector;
      },
    },
  });
  const shorts = new Set(map.values());
  const clash = [...kept].filter((name) => shorts.has(name));
  if (clash.length) {
    throw new Error(
      `${filename}: the class(es) ${clash.join(', ')} are not renamed (nothing in src/ writes them in a class `
      + 'position) and are also generated short names. Add them to RESERVED_NAMES in build/classes.mjs.',
    );
  }
  return { code: code.toString(), kept: [...kept].sort() };
}
