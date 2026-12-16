/**
 * What the build does to the stylesheet's TEXT, after Tailwind has generated it and before Vite
 * bundles, minifies and names it (`sheetText` in `vite.config.ts`): take the comments out, ship
 * Tailwind's internal custom properties under a shorter prefix (`--tw-…` becomes `--v-…`), and
 * every other property no script names under one or two characters. Tested by
 * `build/sheet.test.mjs`.
 *
 * ── Why not two regular expressions ─────────────────────────────────────────
 *
 * Both jobs are one-liners if a sheet is plain text: `css.replace(/\/\*[\s\S]*?\*\//g, '')` and
 * `css.replaceAll('--tw-', '--v-')`. Neither is safe on a generated sheet, because a CSS string
 * and an unquoted `url()` carry arbitrary text. A comment opener is ordinary content inside
 * `content: "/* "` and inside a percent-encoded data URI, and a regex that meets one eats from
 * there to the next closer, wherever that is; the result parses, ships and renders wrong. So the
 * sheet is walked once: a quoted string and a `url(...)` come back marked verbatim and are copied
 * through untouched, and only what is left (code) is rewritten.
 *
 * A comment yields NO span, which is what the CSS tokenizer does with one: it is consumed and
 * produces no token, not a space. So the code on either side lands in the same span, and a
 * comment cannot hide a rename target by splitting it in two.
 *
 * ── Why the rename is safe, and what keeps it safe ───────────────────────────
 *
 * `--tw-` names are not an interface. They are the plumbing behind Tailwind's composite
 * utilities (`--tw-border-style`, `--tw-duration`, `--tw-gradient-from`), registered with
 * `@property` at the head of the sheet and read back with `var()` in the rules below it. A custom
 * property is only ever resolved by name, so renaming every declaration and every `var()` in one
 * sheet is a pure rename, as long as NOTHING outside the sheet names one. Two things hold that:
 *
 *   · this module refuses a sheet that already has a `--v-` property, since the rename could then
 *     fold two different names into one;
 *   · the build refuses if `--tw-` or `--v-` is written anywhere under `src/` outside the sheet,
 *     and `scripts/check-css.mjs` refuses if `--tw-` survives anywhere in what shipped. An
 *     `el.style.setProperty('--tw-…')` would otherwise set a property nothing reads, with a green
 *     build.
 *
 * What it buys is mostly not bytes (a repeated literal is what a compressor is good at): the
 * shipped sheet does not name the framework that made it.
 */

export const TW_PREFIX = '--tw-';
export const SHORT_PREFIX = '--v-';

/**
 * Split a stylesheet into code and verbatim spans, dropping comments.
 * Returns `[{ code: boolean, text: string }]`; adjacent spans of one kind are merged.
 */
export function cssSpans(css, source = 'the sheet') {
  const spans = [];
  let comments = 0;
  const push = (text, code) => {
    const last = spans.at(-1);
    if (last && last.code === code) last.text += text;
    else spans.push({ code, text });
  };

  let i = 0;
  while (i < css.length) {
    const c = css[i];

    /* A quoted string: up to its unescaped closing quote, delimiters included. */
    if (c === '"' || c === "'") {
      let j = i + 1;
      while (j < css.length) {
        if (css[j] === '\\') {
          j += 2;
          continue;
        }
        if (css[j] === c) {
          j += 1;
          break;
        }
        j += 1;
      }
      push(css.slice(i, j), false);
      i = j;
      continue;
    }

    /* An UNQUOTED `url(...)`, whose contents are not a string and so are not covered above. The
       test on the character before keeps this from firing on an identifier that merely ends in
       those letters. A quoted url falls to the branch above once `url(` has been taken as code. */
    if ((c === 'u' || c === 'U') && /^url\(/i.test(css.slice(i, i + 4)) && !/[\w-]/.test(css[i - 1] ?? '')) {
      const quoted = /^\s*["']/.test(css.slice(i + 4, i + 12));
      if (!quoted) {
        const end = css.indexOf(')', i + 4);
        if (end === -1) throw new Error(`${source} has an unterminated url( at offset ${i}`);
        push(css.slice(i, end + 1), false);
        i = end + 1;
        continue;
      }
    }

    if (c === '/' && css[i + 1] === '*') {
      const end = css.indexOf('*/', i + 2);
      if (end === -1) {
        throw new Error(`${source} has an unterminated comment at offset ${i}: everything after it is already dead`);
      }
      comments += 1;
      i = end + 2;
      continue;
    }

    push(c, true);
    i += 1;
  }
  return { spans, comments };
}

/**
 * The sheet with no comment in it and, when `rename` is set, with `--tw-` shipped as `--v-`.
 *
 * `comments` is how many were dropped and `renamed` how many occurrences were rewritten, so the
 * caller can say what it did and a test can hold it to a number.
 */
export function shrinkSheet(css, { rename = true, source = 'the sheet' } = {}) {
  const { spans, comments } = cssSpans(css, source);
  let renamed = 0;
  if (rename) {
    if (spans.some((span) => span.code && span.text.includes(SHORT_PREFIX))) {
      throw new Error(
        `${source} already has a ${SHORT_PREFIX} custom property. Renaming ${TW_PREFIX} onto that prefix could `
        + 'fold two different names into one. Rename that property, or change SHORT_PREFIX in build/sheet.mjs.',
      );
    }
  }
  const code = spans
    .map((span) => {
      if (!span.code || !rename) return span.text;
      renamed += span.text.split(TW_PREFIX).length - 1;
      return span.text.replaceAll(TW_PREFIX, SHORT_PREFIX);
    })
    .join('');
  return { code, comments, renamed };
}

/**
 * ── The OTHER custom properties: one or two characters each ─────────────────
 *
 * Every other property the sheet uses, the design language's tokens (`--surface`, `--line-2`) and
 * Tailwind's theme properties (`--spacing`, `--text-xs--line-height`), ships under a short name,
 * `--a`, `--b`, …, the same way a class does.
 *
 * The difference from `--tw-`, and the whole risk: these names ARE an interface. A script may
 * set one (`lib/popper.ts` writes `--popper-pin`) and a script may hand one to the page in a
 * string (`nameColor` returns `var(--ink-3)`). A property renamed in the sheet and still named
 * in a script is one nothing reads, with a green build. So the rule is drawn from the scripts:
 *
 *   a property a script NAMES keeps its name; every other property in the sheet is renamed.
 *
 * "Names" is read from each script AFTER its classes have been rewritten, so a property that
 * appears only inside a class (`ease-[var(--ease-out-quart)]`) does not count: that text is not
 * in the shipped script, it is a rule in the sheet, and the rule is renamed with the rest.
 *
 * One thing the rule cannot follow, and so the build refuses it: a name ASSEMBLED from parts
 * (`'--ink-' + n`, `` `--radius-${size}` ``, `'--' + name`). The whole name is never written, so
 * nothing here could keep it. Write the names out.
 *
 * The map is made from the sheet alone (its own counts, ties by name), so the same sheet always
 * gets the same names, and the file's hash, taken after this, is of what ships.
 */

const PROPERTY = /--[A-Za-z_][\w-]*/g;

/**
 * The custom properties the scripts name, and any they assemble from parts.
 * `sources` is `[{ file, code }]`, the code as it will be built (classes already rewritten).
 */
export function scriptProperties(sources) {
  const names = new Set();
  const assembled = [];
  for (const { file, code } of sources) {
    for (const [token] of code.matchAll(PROPERTY)) {
      if (token.endsWith('-')) assembled.push({ file, token });
      else names.add(token);
    }
    /* `'--' + name` and `` `--${name}` ``: the two dashes alone, about to be joined to something. */
    for (const [token] of code.matchAll(/(['"`])--(?:\1\s*\+|\$\{)/g)) assembled.push({ file, token });
  }
  return { names, assembled };
}

/** `a`, `b`, … `Z`, `aa`, … — the class names' alphabet, for the same reason: case matters. */
function* shortNames() {
  const first = 'abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ';
  const rest = `${first}0123456789`;
  for (const a of first) yield a;
  for (const a of first) for (const b of rest) yield a + b;
  for (const a of first) for (const b of rest) for (const c of rest) yield a + b + c;
}

/**
 * Rename every custom property in the sheet that is not in `keep` and is not already under the
 * short prefix. Returns the code and the map of original name to shipped name.
 */
export function compressProperties(css, { keep = new Set(), source = 'the sheet' } = {}) {
  const { spans } = cssSpans(css, source);
  const counts = new Map();
  const present = new Set();
  for (const span of spans) {
    if (!span.code) continue;
    for (const [token] of span.text.matchAll(PROPERTY)) {
      present.add(token);
      if (token.startsWith(SHORT_PREFIX) || keep.has(token)) continue;
      counts.set(token, (counts.get(token) ?? 0) + 1);
    }
  }
  const order = [...counts].sort((a, b) => b[1] - a[1] || (a[0] < b[0] ? -1 : a[0] > b[0] ? 1 : 0));
  const names = shortNames();
  const map = new Map();
  for (const [token] of order) {
    let short;
    /* Never a name the sheet already uses for something else, and never `--v`, which reads as
       the prefix with nothing after it. */
    do short = `--${names.next().value}`;
    while (present.has(short) || keep.has(short) || short === '--v');
    map.set(token, short);
  }
  const code = spans
    .map((span) => (span.code ? span.text.replace(PROPERTY, (token) => map.get(token) ?? token) : span.text))
    .join('');
  return { code, map };
}

