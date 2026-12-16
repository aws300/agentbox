import { describe, expect, it } from 'vitest';
import { cssSpans, shrinkSheet } from './sheet.mjs';

describe('shrinkSheet: comments', () => {
  it('drops a comment, including the kind a minifier keeps', () => {
    const out = shrinkSheet('/*! tailwindcss v4 | MIT License */a{color:red}/* note */b{color:blue}');
    expect(out.code).toBe('a{color:red}b{color:blue}');
    expect(out.comments).toBe(2);
  });

  it('leaves a comment opener inside a string alone', () => {
    const css = 'a:before{content:"/* not a comment */"}b{color:red}';
    expect(shrinkSheet(css).code).toBe(css);
  });

  it('leaves a comment opener inside an unquoted url alone', () => {
    const css = 'a{background:url(data:image/svg+xml,%3Csvg%3E/*x*/%3C/svg%3E)}';
    expect(shrinkSheet(css).code).toBe(css);
  });

  it('puts nothing where a comment was, so it cannot split a name in two', () => {
    expect(shrinkSheet('a{--tw-/**/content:""}').code).toBe('a{--v-content:""}');
  });

  it('refuses a comment that never ends', () => {
    expect(() => shrinkSheet('a{color:red}/* oops')).toThrow(/unterminated comment/);
  });
});

describe('shrinkSheet: the prefix', () => {
  it('renames a registration, a declaration and every var() that reads it', () => {
    const out = shrinkSheet('@property --tw-content{syntax:"*";inherits:false}a{--tw-content:"";content:var(--tw-content)}');
    expect(out.code).toBe('@property --v-content{syntax:"*";inherits:false}a{--v-content:"";content:var(--v-content)}');
    expect(out.renamed).toBe(3);
  });

  it('does not touch the prefix inside a string or a url', () => {
    const css = 'a:before{content:"--tw-x"}b{background:url(--tw-y.svg)}';
    const out = shrinkSheet(css);
    expect(out.code).toBe(css);
    expect(out.renamed).toBe(0);
  });

  it('leaves other custom properties as they are', () => {
    const css = ':root{--ink:#111;--twilight:1}a{color:var(--ink)}';
    expect(shrinkSheet(css).code).toBe(css);
  });

  it('refuses a sheet that already has the short prefix', () => {
    expect(() => shrinkSheet('a{--v-own:1;--tw-content:""}')).toThrow(/already has a --v- custom property/);
  });

  it('keeps the original names when told not to rename, and still drops comments', () => {
    const out = shrinkSheet('/*! banner */a{--tw-content:""}', { rename: false });
    expect(out.code).toBe('a{--tw-content:""}');
    expect(out.renamed).toBe(0);
  });
});

describe('cssSpans', () => {
  it('treats a quoted url as code followed by a string', () => {
    const { spans } = cssSpans('a{background:url("x.svg")}');
    expect(spans.map((s) => [s.code, s.text])).toEqual([[true, 'a{background:url('], [false, '"x.svg"'], [true, ')}']]);
  });

  it('does not mistake an identifier ending in url for a url token', () => {
    const { spans } = cssSpans('a{--my-url:1;color:red}');
    expect(spans).toEqual([{ code: true, text: 'a{--my-url:1;color:red}' }]);
  });
});

import { compressProperties, scriptProperties } from './sheet.mjs';

describe('compressProperties', () => {
  it('renames a declaration and every var() that reads it, most used first', () => {
    const out = compressProperties(':root{--surface:#fff;--ink:#111}a{color:var(--ink);background:var(--surface);border-color:var(--ink)}');
    expect(out.code).toBe(':root{--b:#fff;--a:#111}a{color:var(--a);background:var(--b);border-color:var(--a)}');
    expect([...out.map]).toEqual([['--ink', '--a'], ['--surface', '--b']]);
  });

  it('takes a name whole: a longer name that starts the same is another property', () => {
    const out = compressProperties(':root{--ink:#111;--ink-2:#444}a{color:var(--ink-2)}');
    expect(out.map.get('--ink')).not.toBe(out.map.get('--ink-2'));
    expect(out.code).toBe(`:root{${out.map.get('--ink')}:#111;${out.map.get('--ink-2')}:#444}a{color:var(${out.map.get('--ink-2')})}`);
  });

  it('keeps a property a script names, and leaves the short prefix alone', () => {
    const css = '@property --v-content{syntax:"*";inherits:false}:root{--ink-3:#777;--line:#eee}a{color:var(--ink-3);content:var(--v-content);border-color:var(--line)}';
    const out = compressProperties(css, { keep: new Set(['--ink-3']) });
    expect(out.code).toBe('@property --v-content{syntax:"*";inherits:false}:root{--ink-3:#777;--a:#eee}a{color:var(--ink-3);content:var(--v-content);border-color:var(--a)}');
    expect([...out.map.keys()]).toEqual(['--line']);
  });

  it('does not touch a name inside a string or a url', () => {
    const css = 'a:before{content:"--ink"}b{background:url(--ink.svg)}';
    expect(compressProperties(css).code).toBe(css);
  });

  it('never hands out a name the sheet or a script already uses', () => {
    /* `--a` is in the sheet and `--b` is a script's: neither may be given to something else.
       The sheet's own `--a` is renamed like any other property, to the first name that is free. */
    const out = compressProperties(':root{--a:1;--surface:2}', { keep: new Set(['--b']) });
    expect([...out.map]).toEqual([['--a', '--c'], ['--surface', '--d']]);
    expect(out.code).toBe(':root{--c:1;--d:2}');
  });

  it('gives the same sheet the same names every time', () => {
    const css = ':root{--x:1;--y:2;--z:3}a{top:var(--y);left:var(--y);right:var(--z)}';
    expect(compressProperties(css).code).toBe(compressProperties(css).code);
    expect([...compressProperties(css).map.keys()]).toEqual(['--y', '--z', '--x']);
  });
});

describe('scriptProperties', () => {
  it('finds the properties a script names', () => {
    const { names, assembled } = scriptProperties([
      { file: 'a.ts', code: "el.style.setProperty('--popper-pin', '4px'); const c = 'var(--ink-3)';" },
    ]);
    expect([...names].sort()).toEqual(['--ink-3', '--popper-pin']);
    expect(assembled).toEqual([]);
  });

  it('reports a name assembled from parts, which nothing could keep', () => {
    const cases = ["const v = '--ink-' + n;", 'const v = `--radius-${size}`;', "const v = '--' + name;", 'const v = `--${name}`;'];
    for (const code of cases) expect(scriptProperties([{ file: 'a.ts', code }]).assembled.length, code).toBe(1);
  });
});
