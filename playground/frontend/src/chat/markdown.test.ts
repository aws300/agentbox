import { describe, expect, it } from 'vitest';
import { MAX_COLUMNS, MAX_DEPTH, MAX_ROWS, MAX_SOURCE, linkHref, parseInline, parseMarkdown, type Block, type Inline } from './markdown';

/** A tree as one short string, so a case reads as "this text is that shape". */
const inl = (nodes: Inline[]): string =>
  nodes
    .map((n) => {
      switch (n.kind) {
        case 'text':
          return n.text;
        case 'code':
          return `<c>${n.text}</c>`;
        case 'link':
          return `<a ${n.href}>${inl(n.children)}</a>`;
        case 'strong':
          return `<b>${inl(n.children)}</b>`;
        case 'em':
          return `<i>${inl(n.children)}</i>`;
      }
    })
    .join('');

const blk = (nodes: Block[]): string =>
  nodes
    .map((b) => {
      switch (b.kind) {
        case 'para':
          return `P(${inl(b.children)})`;
        case 'heading':
          return `H${b.level}(${inl(b.children)})`;
        case 'fence':
          return `F${b.open ? '~' : ''}[${b.lang}](${b.text})`;
        case 'list':
          return `${b.ordered ? `OL${b.start}` : 'UL'}{${b.items.map((item) => blk(item)).join(';')}}`;
        case 'rows':
          return `T[${b.align.join(',')}](${[b.head, ...b.body].map((row) => row.map(inl).join('|')).join('/')})`;
      }
    })
    .join(' ');

const md = (text: string): string => blk(parseMarkdown(text));

/** Every link anywhere in a tree. */
function links(blocks: Block[]): string[] {
  const found: string[] = [];
  const inlines = (nodes: Inline[]): void => {
    for (const n of nodes) {
      if (n.kind === 'link') found.push(n.href);
      if (n.kind === 'link' || n.kind === 'strong' || n.kind === 'em') inlines(n.children);
    }
  };
  const walk = (nodes: Block[]): void => {
    for (const b of nodes) {
      if (b.kind === 'para' || b.kind === 'heading') inlines(b.children);
      else if (b.kind === 'list') b.items.forEach(walk);
      else if (b.kind === 'rows') [b.head, ...b.body].forEach((row) => row.forEach(inlines));
    }
  };
  walk(blocks);
  return found;
}

/** All the characters a tree would draw, in order: what the reader can see of the source. */
function drawn(blocks: Block[]): string {
  const inlines = (nodes: Inline[]): string =>
    nodes.map((n) => (n.kind === 'text' || n.kind === 'code' ? n.text : inlines(n.children))).join('');
  const walk = (nodes: Block[]): string =>
    nodes
      .map((b) => {
        if (b.kind === 'para' || b.kind === 'heading') return inlines(b.children);
        if (b.kind === 'fence') return b.text;
        if (b.kind === 'list') return b.items.map(walk).join('\n');
        return [b.head, ...b.body].map((row) => row.map(inlines).join(' ')).join('\n');
      })
      .join('\n');
  return walk(blocks);
}

describe('text within a line', () => {
  it('reads strong, emphasised and code', () => {
    expect(inl(parseInline('a **b** and *c* and `d`'))).toBe('a <b>b</b> and <i>c</i> and <c>d</c>');
    expect(inl(parseInline('__b__ _c_'))).toBe('<b>b</b> <i>c</i>');
    expect(inl(parseInline('***both***'))).toBe('<b><i>both</i></b>');
    expect(inl(parseInline('**a *b* c**'))).toBe('<b>a <i>b</i> c</b>');
  });

  it('leaves arithmetic, snake_case and lone marks alone', () => {
    expect(inl(parseInline('2 * 3 * 4'))).toBe('2 * 3 * 4');
    expect(inl(parseInline('box_execute_command and a_b_c'))).toBe('box_execute_command and a_b_c');
    expect(inl(parseInline('a ** b'))).toBe('a ** b');
    expect(inl(parseInline('****'))).toBe('****');
  });

  it('shows an unfinished construct as the text it is', () => {
    expect(inl(parseInline('a **bold'))).toBe('a **bold');
    expect(inl(parseInline('a *em'))).toBe('a *em');
    expect(inl(parseInline('a `code'))).toBe('a `code');
    expect(inl(parseInline('a ``code` more'))).toBe('a ``code` more');
    expect(inl(parseInline('see [the page'))).toBe('see [the page');
    expect(inl(parseInline('see [the page]'))).toBe('see [the page]');
    expect(inl(parseInline('see [the page]('))).toBe('see [the page](');
    expect(inl(parseInline('**a *b** c'))).toBe('<b>a *b</b> c');
  });

  it('keeps what a code span holds exactly, and lets a backslash escape a mark', () => {
    expect(inl(parseInline('`**x** <b> [a](b)`'))).toBe('<c>**x** <b> [a](b)</c>');
    expect(inl(parseInline('`` a ` b ``'))).toBe('<c>a ` b</c>');
    expect(inl(parseInline('\\*not\\* \\`code\\` \\[x\\]'))).toBe('*not* `code` [x]');
    expect(inl(parseInline('C:\\path\\name'))).toBe('C:\\path\\name');
  });

  it('reads links to http(s) addresses', () => {
    expect(inl(parseInline('[AWS](https://aws.amazon.com/)'))).toBe('<a https://aws.amazon.com/>AWS</a>');
    expect(inl(parseInline('[**AWS** docs](http://example.com/a_(b)) end'))).toBe('<a http://example.com/a_(b)><b>AWS</b> docs</a> end');
    expect(inl(parseInline('[a](https://example.com/x "a title")'))).toBe('<a https://example.com/x>a</a>');
    expect(inl(parseInline('<https://example.com/a>'))).toBe('<a https://example.com/a>https://example.com/a</a>');
    expect(inl(parseInline('see https://example.com/a?b=1&c=2. Then'))).toBe('see <a https://example.com/a?b=1&c=2>https://example.com/a?b=1&c=2</a>. Then');
    expect(inl(parseInline('(https://example.com/a)'))).toBe('(<a https://example.com/a>https://example.com/a</a>)');
    expect(inl(parseInline('见 https://example.com/a。好'))).toBe('见 <a https://example.com/a>https://example.com/a</a>。好');
    expect(inl(parseInline('[1] [2](https://example.com/2)'))).toBe('[1] <a https://example.com/2>2</a>');
  });

  it('puts no link inside a link', () => {
    expect(inl(parseInline('[see https://b.example/ now](https://a.example/)'))).toBe('<a https://a.example/>see https://b.example/ now</a>');
    expect(inl(parseInline('[[x](https://b.example/)](https://a.example/)'))).toBe('<a https://a.example/>[x](https://b.example/)</a>');
  });
});

describe('blocks', () => {
  it('reads paragraphs and keeps their line breaks', () => {
    expect(md('one\ntwo\n\nthree')).toBe('P(one\ntwo) P(three)');
    expect(md('')).toBe('');
    expect(md('\n\n  \n')).toBe('');
  });

  it('reads headings', () => {
    expect(md('# One\n## Two **b**\n###### Six ##')).toBe('H1(One) H2(Two <b>b</b>) H6(Six)');
    expect(md('#hashtag\n####### seven\n#')).toBe('P(#hashtag\n####### seven\n#)');
    expect(md('text\n## Heading\nmore')).toBe('P(text) H2(Heading) P(more)');
  });

  it('reads fenced code as written', () => {
    expect(md('```python\nprint("**hi**")\n  <b>\n```\nafter')).toBe('F[python](print("**hi**")\n  <b>) P(after)');
    expect(md('~~~\n```\n~~~')).toBe('F[](```)');
    expect(md('````\n```\n````')).toBe('F[](```)');
  });

  it('draws a fence that is still open as code', () => {
    expect(md('before\n```js\nlet a = 1;')).toBe('P(before) F~[js](let a = 1;)');
    expect(md('```')).toBe('F~[]()');
    expect(md('``')).toBe('P(``)');
  });

  it('reads bullet and numbered lists', () => {
    expect(md('- a\n- **b**\n- c')).toBe('UL{P(a);P(<b>b</b>);P(c)}');
    expect(md('* a\n+ b')).toBe('UL{P(a);P(b)}');
    expect(md('3. a\n4. b')).toBe('OL3{P(a);P(b)}');
    expect(md('1) a\n2) b')).toBe('OL1{P(a);P(b)}');
    expect(md('intro:\n- a\n- b\n\nafter')).toBe('P(intro:) UL{P(a);P(b)} P(after)');
    expect(md('- a\n1. b')).toBe('UL{P(a)} OL1{P(b)}');
  });

  it('reads nested lists, loose items and code inside an item', () => {
    expect(md('- a\n  - b\n  - c\n- d')).toBe('UL{P(a) UL{P(b);P(c)};P(d)}');
    expect(md('1. a\n   - b\n2. c')).toBe('OL1{P(a) UL{P(b)};P(c)}');
    expect(md('1. a\n  - b\n2. c')).toBe('OL1{P(a) UL{P(b)};P(c)}');
    expect(md('1. a\n\n2. b')).toBe('OL1{P(a);P(b)}');
    expect(md('1. run:\n   ```sh\n   ls -la\n   ```\n2. done')).toBe('OL1{P(run:) F[sh](ls -la);P(done)}');
    expect(md('- a\n  more\n\n  second')).toBe('UL{P(a\nmore) P(second)}');
  });

  it('does not take a sentence for a list', () => {
    expect(md('**bold** start')).toBe('P(<b>bold</b> start)');
    expect(md('-5 degrees\n1986 was a year\n3.14 is pi')).toBe('P(-5 degrees\n1986 was a year\n3.14 is pi)');
    expect(md('It ended in\n1986. A good year')).toBe('P(It ended in\n1986. A good year)');
    expect(md('---')).toBe('P(---)');
  });

  it('reads pipe grids', () => {
    expect(md('| a | b |\n|---|:-:|\n| 1 | **2** |\n| 3 | 4 |')).toBe('T[start,center](a|b/1|<b>2</b>/3|4)');
    expect(md('a | b\n--- | ---:\n1 | 2')).toBe('T[start,end](a|b/1|2)');
    expect(md('| a | b |\n|---|---|\n| 1 |\n| 1 | 2 | 3 |')).toBe('T[start,start](a|b/1|/1|2)');
    expect(md('| a \\| b | `c` |\n|---|---|')).toBe('T[start,start](a | b|<c>c</c>)');
    expect(md('text\n| a |\n|---|\n| 1 |\n\nafter')).toBe('P(text) T[start](a/1) P(after)');
  });

  it('shows half a grid as text', () => {
    expect(md('| a | b |')).toBe('P(| a | b |)');
    expect(md('| a | b |\n|---|')).toBe('P(| a | b |\n|---|)');
    expect(md('| a | b |\n|---|--')).toBe('T[start,start](a|b)');
    expect(md('| a | b |\n| 1 | 2 |')).toBe('P(| a | b |\n| 1 | 2 |)');
    expect(md('a | b\n===')).toBe('P(a | b\n===)');
  });

  it('leaves what it does not read as text', () => {
    expect(md('> quoted\n\n![alt](https://example.com/a.png)\n\n&lt;b&gt; &#x3c;')).toBe(
      'P(> quoted) P(<a https://example.com/a.png>alt</a>) P(&lt;b&gt; &#x3c;)',
    );
    expect(md('Term\n: definition\n\n[^1]: note')).toBe('P(Term\n: definition) P([^1]: note)');
  });

  it('reads CRLF text and a tab that sets a line in', () => {
    expect(md('# A\r\n\r\n- a\r\n\t- b\r\n')).toBe('H1(A) UL{P(a) UL{P(b)}}');
  });
});

describe('addresses', () => {
  it('lets through absolute http(s) addresses only', () => {
    expect(linkHref('https://example.com/a?b=c#d')).toBe('https://example.com/a?b=c#d');
    expect(linkHref('HTTP://EXAMPLE.com')).toBe('http://example.com/');
    for (const bad of [
      'javascript:alert(1)',
      'JaVaScRiPt:alert(1)',
      ' javascript:alert(1)',
      'java\tscript:alert(1)',
      'java\nscript:alert(1)',
      '\u0001javascript:alert(1)',
      'javascript://example.com/%0aalert(1)',
      'data:text/html,<script>alert(1)</script>',
      'DATA:text/html;base64,PHNjcmlwdD4=',
      'vbscript:msgbox(1)',
      'file:///etc/passwd',
      'blob:https://example.com/1',
      'ftp://example.com/',
      'mailto:a@example.com',
      '//example.com/a',
      '/relative',
      'relative',
      '#fragment',
      'https:example.com',
      'https:/example.com',
      'https:\\\\example.com',
      'https://',
      'https:///example.com',
      'https://user:pass@example.com/',
      'https://example.com@evil.example/',
      'https://exa mple.com/',
      'https://example.com/\u200b',
      'https://example.com/\u202e',
      'http\u0000s://example.com',
      `https://example.com/${'a'.repeat(3000)}`,
      '',
    ]) {
      expect(linkHref(bad), JSON.stringify(bad)).toBe('');
    }
  });
});

describe('hostile text', () => {
  it('never makes anything of HTML but its characters', () => {
    const text = [
      '<script>alert(1)</script>',
      '<img src=x onerror=alert(1)>',
      '**<iframe src="javascript:alert(1)"></iframe>**',
      '<a href="javascript:alert(1)">x</a>',
      '| <svg onload=alert(1)> | b |',
      '|---|---|',
      '| <b>c</b> | </td></table><script>1</script> |',
      '- <style>*{display:none}</style>',
      '# <h1 onclick=x>',
      '`<script>`',
      '```html',
      '<script>alert(2)</script>',
      '```',
    ].join('\n');
    const tree = parseMarkdown(text);
    expect(links(tree)).toEqual([]);
    /* Every hostile string is still there to be read, as characters. */
    const seen = drawn(tree);
    for (const piece of ['<script>alert(1)</script>', '<img src=x onerror=alert(1)>', '<iframe src="javascript:alert(1)"></iframe>', '<svg onload=alert(1)>', '</td></table><script>1</script>', '<style>*{display:none}</style>', '<h1 onclick=x>', '<script>alert(2)</script>']) {
      expect(seen, piece).toContain(piece);
    }
    /* And the tree is made of the five kinds of piece this file names and nothing else. */
    const kinds = new Set<string>();
    JSON.stringify(tree, (key, value: unknown) => {
      if (key === 'kind') kinds.add(String(value));
      return value;
    });
    for (const kind of kinds) expect(['para', 'heading', 'fence', 'list', 'rows', 'text', 'strong', 'em', 'code']).toContain(kind);
  });

  it('makes no link of a script address, however it is written', () => {
    const cases = [
      '[x](javascript:alert(1))',
      '[x](JAVASCRIPT:alert(1))',
      '[x]( javascript:alert(1))',
      '[x](java\tscript:alert(1))',
      '[x](\u0001javascript:alert(1))',
      '[x](javascript&colon;alert(1))',
      '[x](&#106;avascript:alert(1))',
      '[x](data:text/html,<script>alert(1)</script>)',
      '[x](vbscript:msgbox(1))',
      '[x](//evil.example/)',
      '[x](/v1/artifacts/1)',
      '[x](https://good.example@evil.example/)',
      '[x](https://evil.example\\@good.example/)',
      '[x](<javascript:alert(1)>)',
      '<javascript:alert(1)>',
      '[x]: javascript:alert(1)\n\n[x]',
      '[x](https://a.example/ "t" onclick="alert(1)")',
    ];
    for (const text of cases) {
      const tree = parseMarkdown(text);
      expect(links(tree), text).toEqual([]);
      expect(drawn(tree), text).not.toBe('');
    }
    /* What is let through is http(s) by the time it is an address. */
    const mixed = parseMarkdown(cases.join('\n\n') + '\n\n[ok](https://ok.example/a) http://b.example/');
    expect(links(mixed)).toEqual(['https://ok.example/a', 'http://b.example/']);
  });

  it('draws a grid that is too wide or too long as text', () => {
    const wide = `|${' c |'.repeat(MAX_COLUMNS + 1)}\n|${'---|'.repeat(MAX_COLUMNS + 1)}\n|${' 1 |'.repeat(MAX_COLUMNS + 1)}`;
    expect(parseMarkdown(wide).map((b) => b.kind)).toEqual(['para']);
    const widest = `|${' c |'.repeat(MAX_COLUMNS)}\n|${'---|'.repeat(MAX_COLUMNS)}`;
    expect(parseMarkdown(widest).map((b) => b.kind)).toEqual(['rows']);

    const row = '| 1 | 2 |\n';
    const fits = parseMarkdown(`| a | b |\n|---|---|\n${row.repeat(MAX_ROWS)}`);
    expect(fits.map((b) => b.kind)).toEqual(['rows']);
    const long = parseMarkdown(`| a | b |\n|---|---|\n${row.repeat(MAX_ROWS + 1)}\nafter`);
    expect(long.map((b) => b.kind)).toEqual(['para', 'para']);
    expect(drawn(long)).toContain('| a | b |\n|---|---|\n| 1 | 2 |');
  });

  it('reads a huge grid, a huge line and deep nesting in bounded time', () => {
    const started = Date.now();
    const cases = [
      `| a | b |\n|---|---|\n${'| x | y |\n'.repeat(19_000)}`,
      `${'|'.repeat(50_000)}\n${'|-'.repeat(25_000)}`,
      '['.repeat(50_000),
      `${'['.repeat(20_000)}${']'.repeat(20_000)}(https://example.com/)`,
      '[a]('.repeat(20_000),
      '*a '.repeat(30_000) + '_b '.repeat(30_000),
      '**a*'.repeat(30_000),
      '*'.repeat(100_000),
      Array.from({ length: 600 }, (_, n) => `${'`'.repeat(n + 1)}x`).join(' '),
      '`a '.repeat(50_000),
      'https://'.repeat(20_000),
      `https://example.com/${'('.repeat(100_000)}`,
      '\\'.repeat(100_000),
      '<'.repeat(100_000),
      Array.from({ length: 400 }, (_, n) => `${'  '.repeat(n)}- item`).join('\n'),
      '- '.repeat(40_000),
      '> '.repeat(40_000),
      '#'.repeat(100_000),
      '```\n'.repeat(30_000),
      'a\n'.repeat(60_000),
    ];
    for (const text of cases) {
      expect(text.length).toBeLessThanOrEqual(MAX_SOURCE);
      const tree = parseMarkdown(text);
      expect(Array.isArray(tree)).toBe(true);
      for (const href of links(tree)) expect(href).toMatch(/^https?:\/\//);
    }
    expect(Date.now() - started).toBeLessThan(4000);
  });

  it('stops nesting at a fixed depth', () => {
    const deepest = (blocks: Block[]): number =>
      Math.max(0, ...blocks.map((b) => (b.kind === 'list' ? 1 + Math.max(0, ...b.items.map(deepest)) : 0)));
    const stairs = Array.from({ length: 40 }, (_, n) => `${'  '.repeat(n)}- item ${n}`).join('\n');
    const tree = parseMarkdown(stairs);
    expect(deepest(tree)).toBe(MAX_DEPTH);
    expect(drawn(tree)).toContain('item 39');

    const depth = (nodes: Inline[]): number =>
      Math.max(0, ...nodes.map((n) => (n.kind === 'text' || n.kind === 'code' ? 0 : 1 + depth(n.children))));
    const nested = `${Array.from({ length: 30 }, (_, n) => (n % 2 ? '*a ' : '**b ')).join('')}x${Array.from({ length: 30 }, (_, n) => (n % 2 ? '**' : '*')).join(' ')}`;
    expect(depth(parseInline(nested))).toBeLessThanOrEqual(MAX_DEPTH);
  });

  it('does not read a text beyond the largest size at all', () => {
    const text = `# heading\n\n[x](https://example.com/)\n${'a'.repeat(MAX_SOURCE)}`;
    expect(parseMarkdown(text)).toEqual([{ kind: 'para', children: [{ kind: 'text', text }] }]);
  });
});

describe('a text that arrives in pieces', () => {
  const answer = [
    '## Result',
    '',
    'The render is **done** in *3.2 s*; see `out.png` and [the docs](https://docs.example.com/a_(b)).',
    '',
    '1. Wrote `scene.py`',
    '   - with a **red** cube',
    '2. Ran:',
    '   ```sh',
    '   blender -b -P scene.py',
    '   ```',
    '',
    '| Setting | Value |',
    '|---|---:|',
    '| Samples | 16 |',
    '| Size | 640×360 |',
    '',
    'Source: https://example.com/report.',
    '<script>alert(1)</script>',
  ].join('\n');

  it('reads the whole answer', () => {
    expect(md(answer)).toBe(
      [
        'H2(Result)',
        'P(The render is <b>done</b> in <i>3.2 s</i>; see <c>out.png</c> and <a https://docs.example.com/a_(b)>the docs</a>.)',
        'OL1{P(Wrote <c>scene.py</c>) UL{P(with a <b>red</b> cube)};P(Ran:) F[sh](blender -b -P scene.py)}',
        'T[start,end](Setting|Value/Samples|16/Size|640×360)',
        'P(Source: <a https://example.com/report>https://example.com/report</a>.\n<script>alert(1)</script>)',
      ].join(' '),
    );
  });

  it('reads every prefix, and never changes a block once the next one has begun', () => {
    let before: Block[] = [];
    for (let end = 0; end <= answer.length; end++) {
      const tree = parseMarkdown(answer.slice(0, end));
      for (const href of links(tree)) expect(href).toMatch(/^https:\/\//);
      /* All but the last two blocks of the previous prefix are the same in this one: what was
         drawn stays as it is, and only the end of the text is still moving. (Two, because a
         line that begins a block also ends the paragraph before it.) */
      const settled = Math.max(0, before.length - 2);
      expect(tree.slice(0, settled), `prefix ${end}`).toEqual(before.slice(0, settled));
      before = tree;
    }
    expect(blk(before)).toBe(md(answer));
  });

  it('is the same tree however the text was cut', () => {
    const whole = parseMarkdown(answer);
    expect(parseMarkdown(answer)).toEqual(whole);
    expect(parseMarkdown(answer.replace(/\n/g, '\r\n'))).toEqual(whole);
  });
});
