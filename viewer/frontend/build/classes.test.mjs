// @vitest-environment node
/**
 * The class contract, case by case: what is renamed, and (the half that matters as much) what is
 * left alone. Every test reads the TOKENS the walk finds, so a case that is left alone is an
 * empty list rather than a string that happens to look right.
 */
import { describe, expect, it } from 'vitest';
import { assignNames, classSites, rewriteSource, rewriteStylesheet, shortNames } from './classes.mjs';

const found = (code) => classSites(code, 'fixture.tsx').sites.map((s) => s.token);

describe('renamed: the three positions', () => {
  it('a class attribute, as a string', () => {
    expect(found('<div class="flex items-center" />')).toEqual(['flex', 'items-center']);
  });

  it('a prop whose name ends in Class', () => {
    expect(found('<Popover triggerClass="flex -mb-0.5" padClass={`p-3`} />')).toEqual(['flex', '-mb-0.5', 'p-3']);
  });

  it('the arguments of cn', () => {
    expect(found("const c = cn('a-1 b-2', 'c-3');")).toEqual(['a-1', 'b-2', 'c-3']);
  });

  it('a template literal tagged tw, in a record', () => {
    expect(found('const SIZES = { sm: tw`size-8`, lg: tw`size-12 text-base` };')).toEqual([
      'size-8',
      'size-12',
      'text-base',
    ]);
  });
});

describe('renamed: value positions inside them', () => {
  it('both branches of a conditional', () => {
    expect(found("<i class={on() ? 'text-ink' : 'text-ink-3'} />")).toEqual(['text-ink', 'text-ink-3']);
  });

  it('the right operand of &&', () => {
    expect(found("cn('base', open() && 'rotate-180')")).toEqual(['base', 'rotate-180']);
  });

  it('both operands of || and ??', () => {
    expect(found("cn(props.a || 'p-4', props.b ?? 'inline-block')")).toEqual(['p-4', 'inline-block']);
    expect(found("cn('x-1' ?? 'x-2')")).toEqual(['x-1', 'x-2']);
  });

  it('the elements of an array, nested', () => {
    expect(found("<b class={['a-1', ['b-2', on && 'c-3']]} />")).toEqual(['a-1', 'b-2', 'c-3']);
  });

  it('the string keys of an object passed to cn, not its values', () => {
    expect(found("cn({ 'is-on bg-fill': on(), 'is-off': 'not-a-class' })")).toEqual(['is-on', 'bg-fill', 'is-off']);
  });

  it('a template literal in a class position, except tokens touching an interpolation', () => {
    expect(found('<i class={`p-3 size-${n} ${a}b-1 c-2 d-${x}e f-4`} />')).toEqual(['p-3', 'c-2', 'f-4']);
  });

  it('through parentheses and type assertions', () => {
    expect(found("<i class={('a-1' as string)!} />")).toEqual(['a-1']);
  });
});

describe('left alone', () => {
  it('the test of a conditional', () => {
    expect(found("<i class={mode === 'dark-1' ? 'yes-1' : 'no-1'} />")).toEqual(['yes-1', 'no-1']);
  });

  it('the left operand of &&', () => {
    expect(found("cn(('flag-1' as string) && 'on-1')")).toEqual(['on-1']);
  });

  it('the operands of a comparison', () => {
    expect(found("cn(a === 'x-1', b !== 'y-2')")).toEqual([]);
  });

  it('a member-access key', () => {
    expect(found("cn(SIZES['sm-1'], SIZES.lg)")).toEqual([]);
  });

  it('the arguments of any other call', () => {
    expect(found("<p class={t('page.hello')} title={t('x-y')}>{t('a-b')}</p>")).toEqual([]);
  });

  it('strings outside a class position', () => {
    expect(found("const mode = 'flex-1'; <div title=\"p-3\" data-x='a-b' style={{ 'font-size': '18px' }} />")).toEqual([]);
  });

  it('a plain record of class strings, which is why tw exists', () => {
    expect(found("const SIZES = { sm: 'size-8' };")).toEqual([]);
  });

  it('a class attribute on a namespaced or member name is still only `class`', () => {
    expect(found('<i classname="no-1" klass="no-2" class:list="no-3" />')).toEqual([]);
  });
});

describe('refused', () => {
  it('an escape in a class string', () => {
    expect(() => found("cn('a-1\\u0020b-2')")).toThrow(/escape/);
  });

  it('an identifier key in a class object', () => {
    expect(() => found('cn({ active: on })')).toThrow(/string literals/);
  });

  it('a computed key in a class object', () => {
    expect(() => found("cn({ [name]: on })")).toThrow(/string literals/);
  });
});

describe('offsets are UTF-16, so text before a class can be any script', () => {
  it('a Chinese string before the class', () => {
    const code = "const zh = '你好，世界';\nconst c = <p class=\"text-lg font-semibold\" />;";
    const out = rewriteSource(code, 'fixture.tsx', new Map([['text-lg', 'a'], ['font-semibold', 'b']]));
    expect(out.code).toBe("const zh = '你好，世界';\nconst c = <p class=\"a b\" />;");
  });
});

describe('the rewrite', () => {
  it('renames every site and removes the tw tag', () => {
    const map = new Map([['size-8', 'a'], ['rounded-full', 'b'], ['p-4', 'c']]);
    const out = rewriteSource("const S = tw`size-8 rounded-full`; <i class={cn(S, x ?? 'p-4')} />", 'f.tsx', map);
    expect(out.code).toBe("const S = `a b`; <i class={cn(S, x ?? 'c')} />");
  });

  it('refuses a class the pre-pass did not count', () => {
    expect(() => rewriteSource('<i class="unknown-1" />', 'f.tsx', new Map())).toThrow(/pre-pass/);
  });
});

describe('the names', () => {
  it('start with a letter, then letters and digits, shortest first', () => {
    const names = shortNames();
    const first = Array.from({ length: 120 }, () => names.next().value);
    expect(first.slice(0, 3)).toEqual(['a', 'b', 'c']);
    expect(first.every((n) => /^[a-zA-Z][a-zA-Z0-9]*$/.test(n))).toBe(true);
    expect(first.filter((n) => n.length === 1)).toHaveLength(52);
  });

  it('never start with "ad", in any case', () => {
    const names = shortNames();
    const many = Array.from({ length: 4000 }, () => names.next().value);
    expect(many.filter((n) => /^ad/i.test(n))).toEqual([]);
    expect(new Set(many).size).toBe(many.length);
  });

  it('go to the most-written class first, ties by name, deterministically', () => {
    const counts = new Map([['zeta-1', 3], ['alpha-1', 3], ['beta-1', 9], ['gamma-1', 1]]);
    expect([...assignNames(counts)]).toEqual([
      ['beta-1', 'a'],
      ['alpha-1', 'b'],
      ['zeta-1', 'c'],
      ['gamma-1', 'd'],
    ]);
  });
});

describe('the stylesheet', () => {
  const map = new Map([['flex', 'a'], ['has-[:checked]:text-ink', 'b'], ['group', 'c'], ['size-11!', 'd']]);

  it('renames class selectors, inside :has() and :where() too, and keeps an unmapped one', () => {
    const css = '.flex{display:flex}.has-\\[\\:checked\\]\\:text-ink:has(:checked){color:red}'
      + ':where(.dark,.dark *) .group:hover{color:blue}.size-11\\!{width:44px!important}';
    const { code, kept } = rewriteStylesheet(css, 'a.css', map);
    expect(code).toMatch(/\.a \{/);
    expect(code).toContain('.b:has(:checked)');
    expect(code).toContain('.c:hover');
    expect(code).toMatch(/\.d \{/);
    expect(code).toMatch(/\.dark/);
    expect(kept).toEqual(['dark']);
  });

  it('fails when a class it keeps is also a generated short name', () => {
    expect(() => rewriteStylesheet('.a{color:red}.flex{display:flex}', 'a.css', new Map([['flex', 'a']]))).toThrow(
      /RESERVED_NAMES/,
    );
  });
});
