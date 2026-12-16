/**
 * A small reader of the Markdown an agent writes: text in, a tree out. `Markdown.tsx` draws the
 * tree as elements and text nodes; nothing here or there makes markup out of a string, so
 * whatever the text holds (`<script>`, an entity, an attribute) can only ever be drawn as the
 * characters it is.
 *
 * What is read: headings (`#` to `######`), paragraphs, strong and emphasised text, code spans,
 * fenced code, bullet and numbered lists (nested), pipe tables, and links to `http(s)` addresses
 * (`[words](address)`, `<address>`, a bare address; an image is a link to it, never fetched).
 * Everything else stays text, and so does a
 * construct that is not finished: the text arrives in pieces and is read again from the start on
 * each one, so an opening `**`, half a link or the first row of a grid of cells stand as written until the
 * rest is there. A code fence still open is the exception: it is drawn as code from its first
 * line, since what follows it can only be code.
 *
 * The text comes from a model and from the pages and tools it read, so the work is bounded:
 * every scan moves forward only, nesting stops at a fixed depth, a grid of cells has a largest size,
 * and a text beyond `MAX_SOURCE` is not read at all. What is over a bound is drawn as text.
 */

export type Inline =
  | { kind: 'text'; text: string }
  | { kind: 'strong'; children: Inline[] }
  | { kind: 'em'; children: Inline[] }
  | { kind: 'code'; text: string }
  | { kind: 'link'; href: string; children: Inline[] };

export type Align = 'start' | 'center' | 'end';

export type Block =
  | { kind: 'para'; children: Inline[] }
  | { kind: 'heading'; level: number; children: Inline[] }
  /** `open`: the closing fence has not arrived (yet). */
  | { kind: 'fence'; lang: string; text: string; open: boolean }
  | { kind: 'list'; ordered: boolean; start: number; items: Block[][] }
  | { kind: 'rows'; align: Align[]; head: Inline[][]; body: Inline[][][] };

/** Longer than this, a text is one paragraph of plain text. */
export const MAX_SOURCE = 200_000;
/** Lists inside lists, and emphasis inside emphasis, deeper than this are text. */
export const MAX_DEPTH = 6;
/** A wider or longer grid of cells than this is not one: the lines stay text. */
export const MAX_COLUMNS = 24;
export const MAX_ROWS = 200;
/** A longer address is not a link. */
const MAX_HREF = 2048;

const plain = (text: string): Inline[] => (text ? [{ kind: 'text', text }] : []);

/* ── Links ───────────────────────────────────────────────────────────────────── */

/* Anything a URL parser would trim or drop before it reads the scheme (spaces, tabs, line
   breaks, other controls) and the characters nobody sees that make one address look like another. */
function hasUnsafe(raw: string): boolean {
  for (let i = 0; i < raw.length; i++) {
    const c = raw.charCodeAt(i);
    if (
      c <= 0x20 || c === 0x5c || (c >= 0x7f && c <= 0xa0) || c === 0xad
      || (c >= 0x200b && c <= 0x200f) || (c >= 0x2028 && c <= 0x202f) || (c >= 0x2060 && c <= 0x2064)
      || c === 0x3000 || c === 0xfeff
    ) return true;
  }
  return false;
}

/**
 * The address a link may carry, or `''` when the text is not one: an absolute `http://` or
 * `https://` address, written without spaces, controls or a backslash, with no user name in
 * front of the host. Whatever else it is (`javascript:`, `data:`, a relative path, a scheme
 * hidden behind a tab), it is not a link and its text is shown instead.
 */
export function linkHref(raw: string): string {
  if (raw.length > MAX_HREF || hasUnsafe(raw) || !/^https?:\/\/[^/]/i.test(raw)) return '';
  try {
    const url = new URL(raw);
    if (url.protocol !== 'https:' && url.protocol !== 'http:') return '';
    if (url.username || url.password || !url.hostname) return '';
    return url.href;
  } catch {
    return '';
  }
}

/* ── Text within a line ──────────────────────────────────────────────────────── */

const isSpace = (ch: string): boolean => ch === '' || ch === ' ' || ch === '\n' || ch === '\t' || ch === '\r';
const WORD = /[\p{L}\p{N}]/u;
const isWord = (ch: string): boolean => ch !== '' && WORD.test(ch);
const ESCAPABLE = '\\`*_{}[]()<>#+-.!|~';
/* What may end a bare address but is far more often the sentence's own. */
const TRAILING = '.,;:!?\'"*_~';

/** For each `[`, where its `]` is: one pass with a stack, so no bracket is searched for twice. */
function matchBrackets(s: string): Map<number, number> {
  const pairs = new Map<number, number>();
  const open: number[] = [];
  for (let i = 0; i < s.length; i++) {
    const ch = s[i];
    if (ch === '\\') i++;
    else if (ch === '[') open.push(i);
    else if (ch === ']') {
      const from = open.pop();
      if (from !== undefined) pairs.set(from, i);
    }
  }
  return pairs;
}

/** The address in `(…)` that starts at `s[from]`, and the index after its `)`. */
function readDestination(s: string, from: number): { raw: string; end: number } | undefined {
  if (s[from] !== '(') return undefined;
  const limit = Math.min(s.length, from + MAX_HREF + 2);
  let depth = 0;
  let i = from + 1;
  for (; i < limit; i++) {
    const ch = s[i]!;
    if (ch === '(') depth++;
    else if (ch === ')') {
      if (depth === 0) return { raw: s.slice(from + 1, i), end: i + 1 };
      depth--;
    } else if (ch === ' ' || ch === '\n') break;
  }
  /* An address, a space, a title in quotes, `)`: the title is read past and not used. */
  if (s[i] !== ' ') return undefined;
  const raw = s.slice(from + 1, i);
  while (s[i] === ' ') i++;
  const quote = s[i];
  if (quote !== '"' && quote !== "'") return undefined;
  const close = s.indexOf(quote, i + 1);
  if (close < 0 || close - i > 512 || s[close + 1] !== ')' || s.slice(i, close).includes('\n')) return undefined;
  return { raw, end: close + 2 };
}

interface Opener {
  /** `*` or `_`, once or twice. */
  mark: string;
  /** Where its own characters stand in the output, as text, until it is closed. */
  at: number;
}

/**
 * The text of a paragraph, a heading, a list item or a cell. One pass, left to right. `depth`
 * counts the links this text is inside of: a link's words are read the same way, and hold no
 * link of their own.
 */
export function parseInline(source: string, depth = 0): Inline[] {
  const s = source;
  const out: Inline[] = [];
  let buffer = '';
  const flush = (): void => {
    if (buffer) {
      out.push({ kind: 'text', text: buffer });
      buffer = '';
    }
  };

  /* Emphasis: the openers still waiting, by mark, so a closer finds its opener without a
     search; `waiting` is how many there are, and bounds how deep emphasis nests. */
  const openers: Record<string, Opener[]> = { '*': [], '**': [], _: [], __: [] };
  let waiting = 0;
  const close = (mark: string): boolean => {
    const mine = openers[mark]!;
    const opener = mine[mine.length - 1];
    if (!opener) return false;
    flush();
    if (opener.at === out.length - 1) return false;
    mine.pop();
    waiting--;
    /* Openers after this one were never closed: they stay the text they already are. */
    for (const key in openers) {
      const others = openers[key]!;
      while (others.length && others[others.length - 1]!.at > opener.at) {
        others.pop();
        waiting--;
      }
    }
    const children = joinText(out.splice(opener.at + 1));
    out.pop();
    out.push({ kind: mark.length === 2 ? 'strong' : 'em', children });
    return true;
  };
  const delimiter = (mark: string, canOpen: boolean, canClose: boolean): void => {
    if (canClose && close(mark)) return;
    if (canOpen && waiting < MAX_DEPTH) {
      flush();
      out.push({ kind: 'text', text: mark });
      openers[mark]!.push({ mark, at: out.length - 1 });
      waiting++;
      return;
    }
    buffer += mark;
  };

  /* Code spans: where every run of backquotes is, by its length, found in one pass the first
     time one is met. A span's end is the next run of the same length, and the scan only moves
     forward, so each list is walked once. */
  let runs: Map<number, { at: number[]; next: number }> | undefined;
  const closerOf = (run: number, after: number): number => {
    if (!runs) {
      runs = new Map();
      for (let j = 0; j < s.length; j++) {
        if (s[j] !== '`') continue;
        let k = j;
        while (s[k] === '`') k++;
        const entry = runs.get(k - j);
        if (entry) entry.at.push(j);
        else runs.set(k - j, { at: [j], next: 0 });
        j = k;
      }
    }
    const entry = runs.get(run);
    if (!entry) return -1;
    while (entry.next < entry.at.length && entry.at[entry.next]! < after) entry.next++;
    return entry.next < entry.at.length ? entry.at[entry.next]! : -1;
  };
  const brackets = depth === 0 && s.includes('](') ? matchBrackets(s) : undefined;

  let i = 0;
  while (i < s.length) {
    const ch = s[i]!;

    if (ch === '\\' && i + 1 < s.length && ESCAPABLE.includes(s[i + 1]!)) {
      buffer += s[i + 1];
      i += 2;
      continue;
    }

    if (ch === '`') {
      let end = i;
      while (s[end] === '`') end++;
      const run = end - i;
      const found = closerOf(run, end);
      if (found < 0) {
        buffer += s.slice(i, end);
        i = end;
        continue;
      }
      let text = s.slice(end, found).replace(/\n/g, ' ');
      if (text.length > 2 && text.startsWith(' ') && text.endsWith(' ') && text.trim()) text = text.slice(1, -1);
      flush();
      out.push({ kind: 'code', text });
      i = found + run;
      continue;
    }

    if (ch === '*' || ch === '_') {
      let end = i;
      while (s[end] === ch) end++;
      const run = end - i;
      const before = i > 0 ? s[i - 1]! : '';
      const after = end < s.length ? s[end]! : '';
      let canOpen = !isSpace(after);
      let canClose = !isSpace(before);
      /* An underscore inside a word is the word's own: snake_case_names stay whole. */
      if (ch === '_') {
        canOpen &&= !isWord(before);
        canClose &&= !isWord(after);
      }
      if (run > 3 || (!canOpen && !canClose)) buffer += s.slice(i, end);
      else if (run === 3) {
        /* Strong and emphasised at once: opened as two, closed in the other order. */
        const closing = canClose && openers[ch]!.length > 0;
        delimiter(closing ? ch : ch + ch, canOpen, canClose);
        delimiter(closing ? ch + ch : ch, canOpen, canClose);
      } else delimiter(run === 2 ? ch + ch : ch, canOpen, canClose);
      i = end;
      continue;
    }

    if (ch === '[' && brackets) {
      const end = brackets.get(i);
      const destination = end === undefined ? undefined : readDestination(s, end + 1);
      const href = destination ? linkHref(destination.raw) : '';
      if (end !== undefined && destination && href && end > i + 1) {
        /* An image is not fetched: a page that loads an address a model wrote tells that address
           who is reading. Its words are a link to it instead. */
        if (buffer.endsWith('!')) buffer = buffer.slice(0, -1);
        flush();
        out.push({ kind: 'link', href, children: parseInline(s.slice(i + 1, end), depth + 1) });
        i = destination.end;
        continue;
      }
    }

    if (ch === '<' && depth === 0 && (s.startsWith('<https://', i) || s.startsWith('<http://', i))) {
      const end = s.indexOf('>', i);
      const raw = end < 0 ? '' : s.slice(i + 1, end);
      const href = raw ? linkHref(raw) : '';
      if (href) {
        flush();
        out.push({ kind: 'link', href, children: plain(raw) });
        i = end + 1;
        continue;
      }
    }

    /* A bare address. Not where a link's own address stands (`](`): that one is a link by the
       rules above or not at all, and half of it is not an address while the rest arrives. */
    if (
      ch === 'h' && depth === 0 && !isWord(i > 0 ? s[i - 1]! : '') && !(s[i - 1] === '(' && s[i - 2] === ']')
      && (s.startsWith('https://', i) || s.startsWith('http://', i))
    ) {
      let end = i;
      const limit = Math.min(s.length, i + MAX_HREF);
      let parens = 0;
      for (; end < limit; end++) {
        const c = s[end]!;
        if (c <= ' ' || c === '<' || c === '>' || c === '"' || c === '`' || c === '|' || c === '\\' || c === ']') break;
        /* Full-width punctuation ends a sentence, not an address. */
        if ((c >= '\u3000' && c <= '\u303f') || (c >= '\uff00' && c <= '\uffef')) break;
        if (c === '(') parens++;
        else if (c === ')') {
          if (parens === 0) break;
          parens--;
        }
      }
      while (end > i && TRAILING.includes(s[end - 1]!)) end--;
      const raw = s.slice(i, end);
      const href = linkHref(raw);
      if (href) {
        flush();
        out.push({ kind: 'link', href, children: plain(raw) });
        i = end;
        continue;
      }
    }

    buffer += ch;
    i++;
  }
  flush();
  return joinText(out);
}

/** Neighbouring pieces of text as one: an opener that was never closed joins the words round it. */
function joinText(nodes: Inline[]): Inline[] {
  const joined: Inline[] = [];
  for (const node of nodes) {
    const last = joined[joined.length - 1];
    if (node.kind === 'text' && last?.kind === 'text') joined[joined.length - 1] = { kind: 'text', text: last.text + node.text };
    else joined.push(node);
  }
  return joined;
}

/* ── Lines ───────────────────────────────────────────────────────────────────── */

const indentOf = (line: string): number => {
  let n = 0;
  while (line[n] === ' ') n++;
  return n;
};
const isBlank = (line: string): boolean => line.trim() === '';

interface Fence {
  mark: string;
  size: number;
  lang: string;
  indent: number;
}

/** A line that opens fenced code: three or more backquotes or tildes, then at most a word. */
function fenceOpen(line: string): Fence | undefined {
  const indent = indentOf(line);
  const mark = line[indent];
  if (indent > 3 || (mark !== '`' && mark !== '~')) return undefined;
  let end = indent;
  while (line[end] === mark) end++;
  const size = end - indent;
  if (size < 3) return undefined;
  const info = line.slice(end).trim();
  if (mark === '`' && info.includes('`')) return undefined;
  return { mark, size, lang: (info.split(/\s/, 1)[0] ?? '').slice(0, 32), indent };
}

function fenceClose(line: string, fence: Fence): boolean {
  const indent = indentOf(line);
  if (indent > 3) return false;
  let end = indent;
  while (line[end] === fence.mark) end++;
  return end - indent >= fence.size && isBlank(line.slice(end));
}

interface Heading {
  level: number;
  text: string;
}

function headingOf(line: string): Heading | undefined {
  const indent = indentOf(line);
  if (indent > 3) return undefined;
  let end = indent;
  while (line[end] === '#') end++;
  const level = end - indent;
  if (level < 1 || level > 6 || line[end] !== ' ') return undefined;
  let text = line.slice(end).trim();
  /* A closing run of `#`, when it stands apart from the words. */
  let tail = text.length;
  while (tail > 0 && text[tail - 1] === '#') tail--;
  if (tail < text.length && (tail === 0 || text[tail - 1] === ' ')) text = text.slice(0, tail).trim();
  return text ? { level, text } : undefined;
}

interface Marker {
  indent: number;
  ordered: boolean;
  start: number;
  /** Where the item's own text begins, as a column of the line. */
  content: number;
}

function markerOf(line: string): Marker | undefined {
  const indent = indentOf(line);
  let end = indent;
  let ordered = false;
  let start = 1;
  const ch = line[end];
  if (ch === '-' || ch === '*' || ch === '+') end++;
  else {
    while (end - indent < 9 && line[end]! >= '0' && line[end]! <= '9') end++;
    if (end === indent || (line[end] !== '.' && line[end] !== ')')) return undefined;
    ordered = true;
    start = Number(line.slice(indent, end));
    end++;
  }
  if (end < line.length && line[end] !== ' ') return undefined;
  return { indent, ordered, start, content: end + 1 };
}

/** The cells of one line of a grid, or nothing when the line has no bar. A `\|` is a bar in a cell. */
function cellsOf(line: string): string[] | undefined {
  if (!line.includes('|')) return undefined;
  const text = line.trim();
  const cells: string[] = [];
  let cell = '';
  for (let i = 0; i < text.length; i++) {
    const ch = text[i]!;
    if (ch === '\\' && text[i + 1] === '|') {
      cell += '|';
      i++;
    } else if (ch === '|') {
      cells.push(cell.trim());
      cell = '';
      if (cells.length > MAX_COLUMNS + 2) return undefined;
    } else cell += ch;
  }
  cells.push(cell.trim());
  if (text.startsWith('|')) cells.shift();
  if (text.endsWith('|') && !text.endsWith('\\|')) cells.pop();
  return cells.length > 0 && cells.length <= MAX_COLUMNS ? cells : undefined;
}

/** The second line of a grid (`| --- | :-: |`): how each column is set, or nothing. */
function alignmentsOf(line: string, columns: number): Align[] | undefined {
  const cells = cellsOf(line);
  if (!cells || cells.length !== columns) return undefined;
  const align: Align[] = [];
  for (const cell of cells) {
    const left = cell.startsWith(':');
    const right = cell.length > 1 && cell.endsWith(':');
    const dashes = cell.slice(left ? 1 : 0, right ? -1 : undefined);
    if (!dashes || dashes.replace(/-/g, '') !== '') return undefined;
    align.push(right ? (left ? 'center' : 'end') : 'start');
  }
  return align;
}

/** Does `lines[i]` begin something other than a paragraph? */
function startsBlock(lines: string[], i: number, inParagraph: boolean): boolean {
  const line = lines[i]!;
  if (fenceOpen(line) || headingOf(line)) return true;
  const marker = markerOf(line);
  if (marker && marker.indent <= 3) {
    /* Inside a paragraph only a list that plainly is one: "1986. A year" is a sentence. */
    const empty = isBlank(line.slice(marker.content));
    if (!inParagraph || (!empty && (!marker.ordered || marker.start === 1))) return true;
  }
  const cells = cellsOf(line);
  return !!cells && i + 1 < lines.length && !!alignmentsOf(lines[i + 1]!, cells.length);
}

function parseBlocks(lines: string[], depth: number): Block[] {
  const blocks: Block[] = [];
  let i = 0;
  while (i < lines.length) {
    const line = lines[i]!;
    if (isBlank(line)) {
      i++;
      continue;
    }

    const fence = fenceOpen(line);
    if (fence) {
      const body: string[] = [];
      let open = true;
      for (i++; i < lines.length; i++) {
        if (fenceClose(lines[i]!, fence)) {
          open = false;
          i++;
          break;
        }
        const row = lines[i]!;
        body.push(row.slice(Math.min(fence.indent, indentOf(row))));
      }
      blocks.push({ kind: 'fence', lang: fence.lang, text: body.join('\n'), open });
      continue;
    }

    const heading = headingOf(line);
    if (heading) {
      blocks.push({ kind: 'heading', level: heading.level, children: parseInline(heading.text) });
      i++;
      continue;
    }

    const first = markerOf(line);
    if (first && first.indent <= 3 && depth < MAX_DEPTH) {
      const items: Block[][] = [];
      while (i < lines.length) {
        const marker = markerOf(lines[i]!);
        if (!marker || marker.ordered !== first.ordered || marker.indent > first.indent + 1) break;
        /* What belongs to the item: lines set in as far as its text, or by two at least. */
        const inner = Math.min(marker.content, marker.indent + 2);
        const own = [lines[i]!.slice(marker.content)];
        let blanks = 0;
        for (i++; i < lines.length; i++) {
          const next = lines[i]!;
          if (isBlank(next)) {
            blanks++;
            continue;
          }
          const indent = indentOf(next);
          if (indent < inner) break;
          for (; blanks > 0; blanks--) own.push('');
          own.push(next.slice(Math.min(indent, marker.content)));
        }
        items.push(parseBlocks(own, depth + 1));
        if (blanks > 1 || (blanks === 1 && i < lines.length && !markerOf(lines[i]!))) break;
      }
      blocks.push({ kind: 'list', ordered: first.ordered, start: first.start, items });
      continue;
    }

    const head = cellsOf(line);
    const align = head && i + 1 < lines.length ? alignmentsOf(lines[i + 1]!, head.length) : undefined;
    if (head && align) {
      const rows: string[][] = [];
      let end = i + 2;
      for (; end < lines.length; end++) {
        const cells = isBlank(lines[end]!) ? undefined : cellsOf(lines[end]!);
        if (!cells) break;
        rows.push(cells);
      }
      if (rows.length <= MAX_ROWS) {
        blocks.push({
          kind: 'rows',
          align,
          head: head.map((cell) => parseInline(cell)),
          body: rows.map((cells) => align.map((_, column) => parseInline(cells[column] ?? ''))),
        });
      } else {
        /* Too long to be drawn as a grid: its lines, as they were written. */
        blocks.push({ kind: 'para', children: plain(lines.slice(i, end).join('\n')) });
      }
      i = end;
      continue;
    }

    const text = [line.trim()];
    for (i++; i < lines.length; i++) {
      if (isBlank(lines[i]!) || (depth < MAX_DEPTH && startsBlock(lines, i, true))) break;
      text.push(lines[i]!.trim());
    }
    blocks.push({ kind: 'para', children: parseInline(text.join('\n')) });
  }
  return blocks;
}

/** The blocks of `text`, in order. The same text always gives the same tree. */
export function parseMarkdown(text: string): Block[] {
  if (text.length > MAX_SOURCE) return [{ kind: 'para', children: plain(text) }];
  const lines = text.split('\n').map((line) => {
    const row = line.endsWith('\r') ? line.slice(0, -1) : line;
    /* A tab that sets a line in counts as four columns. */
    return row.startsWith('\t') || row.startsWith(' ') ? row.replace(/^[ \t]+/, (lead) => lead.replace(/\t/g, '    ')) : row;
  });
  return parseBlocks(lines, 0);
}
