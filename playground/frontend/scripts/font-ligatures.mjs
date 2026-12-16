/**
 * What is IN an icon font: the names it can draw and how many glyphs it carries, read from the
 * WOFF2 file itself, in Node, with nothing installed.
 *
 * Why this exists. The icon font is cut by `scripts/subset-icons.py` to the names
 * `scripts/icon-scan.mjs` finds in the source, and the build compares a fresh scan with the list
 * the cut RECORDED (`src/generated/icon-font.ts`). That proves the list is right. It does not
 * prove the FILE is: a subsetter that kept more than it was asked for, or a font swapped under
 * the same name, would ship glyphs nobody draws and pass. The claim worth checking is about the
 * bytes that are served, so this reads them:
 *
 *   · every name the font can draw (its ligatures, spelled back out through its `cmap`);
 *   · how many glyphs it has, and how many of those are icons, input letters, or neither.
 *
 * `check-css.mjs` then asserts the names are EXACTLY the scanned ones and that there is no
 * glyph left over. A Material Symbols icon is drawn by typing its name: the font's `GSUB` table
 * replaces the run of letter glyphs `l o g o u t` with one icon glyph. So a cut font holds one
 * glyph per icon, one per letter those names use (they are the ligatures' INPUT, and cannot go),
 * and `.notdef`. Anything beyond that is an icon nobody asked for.
 *
 * Only what that needs is parsed: the WOFF2 container (a table directory and ONE Brotli stream),
 * `maxp` for the glyph count, `cmap` for which glyph a character is, and `GSUB`'s ligature
 * lookups. `glyf` and `loca` are stored transformed in WOFF2 and are not read at all.
 */

import { brotliDecompressSync } from 'node:zlib';

/** The 63 table tags WOFF2 abbreviates to an index (W3C WOFF2, "Known Table Tags"). */
const KNOWN_TAGS = [
  'cmap', 'head', 'hhea', 'hmtx', 'maxp', 'name', 'OS/2', 'post', 'cvt ', 'fpgm', 'glyf', 'loca', 'prep',
  'CFF ', 'VORG', 'EBDT', 'EBLC', 'gasp', 'hdmx', 'kern', 'LTSH', 'PCLT', 'VDMX', 'vhea', 'vmtx', 'BASE',
  'GDEF', 'GPOS', 'GSUB', 'EBSC', 'JSTF', 'MATH', 'CBDT', 'CBLC', 'COLR', 'CPAL', 'SVG ', 'sbix', 'acnt',
  'avar', 'bdat', 'bloc', 'bsln', 'cvar', 'fdsc', 'feat', 'fmtx', 'fvar', 'gvar', 'hsty', 'just', 'lcar',
  'mort', 'morx', 'opbd', 'prop', 'trak', 'Zapf', 'Silf', 'Glat', 'Gloc', 'Feat', 'Sill',
];

/** The tables of a WOFF2 file, by tag, each as it is stored (a transformed table is NOT undone). */
export function woff2Tables(file) {
  if (file.toString('latin1', 0, 4) !== 'wOF2') throw new Error('not a WOFF2 file');
  const numTables = file.readUInt16BE(12);
  const compressedSize = file.readUInt32BE(20);
  let at = 48;

  /* UIntBase128: seven bits a byte, most significant first, the top bit says "more". */
  const base128 = () => {
    let value = 0;
    for (let i = 0; i < 5; i += 1) {
      const byte = file[at++];
      value = value * 128 + (byte & 0x7f);
      if (!(byte & 0x80)) return value;
    }
    throw new Error('a UIntBase128 in the table directory does not end');
  };

  const entries = [];
  for (let i = 0; i < numTables; i += 1) {
    const flags = file[at++];
    const index = flags & 0x3f;
    const version = flags >> 6;
    let tag;
    if (index === 63) {
      tag = file.toString('latin1', at, at + 4);
      at += 4;
    } else tag = KNOWN_TAGS[index];
    const origLength = base128();
    /* `glyf` and `loca` are transformed at version 0 and plain at 3; every other table is plain
       at 0. A transformed table states its stored length separately. */
    const transformed = tag === 'glyf' || tag === 'loca' ? version === 0 : version !== 0;
    const length = transformed ? base128() : origLength;
    entries.push({ tag, length });
  }

  const data = brotliDecompressSync(file.subarray(at, at + compressedSize));
  const tables = new Map();
  let offset = 0;
  for (const { tag, length } of entries) {
    tables.set(tag, data.subarray(offset, offset + length));
    offset += length;
  }
  return tables;
}

/** `cmap`: glyph id → the character that types it. Format 4 or 12, the two this font can carry. */
function charOfGlyph(cmap) {
  const byGlyph = new Map();
  const put = (glyph, code) => {
    /* A glyph may be reached by two characters (an icon by two private-use code points). The
       lowest wins, which for an input letter is the letter. */
    if (glyph && (!byGlyph.has(glyph) || code < byGlyph.get(glyph))) byGlyph.set(glyph, code);
  };
  const count = cmap.readUInt16BE(2);
  for (let i = 0; i < count; i += 1) {
    const sub = cmap.readUInt32BE(4 + i * 8 + 4);
    const format = cmap.readUInt16BE(sub);
    if (format === 4) {
      const segments = cmap.readUInt16BE(sub + 6) / 2;
      const ends = sub + 14;
      const starts = ends + segments * 2 + 2;
      const deltas = starts + segments * 2;
      const ranges = deltas + segments * 2;
      for (let s = 0; s < segments; s += 1) {
        const start = cmap.readUInt16BE(starts + s * 2);
        const end = cmap.readUInt16BE(ends + s * 2);
        const delta = cmap.readUInt16BE(deltas + s * 2);
        const range = cmap.readUInt16BE(ranges + s * 2);
        if (start === 0xffff) continue;
        for (let code = start; code <= end; code += 1) {
          let glyph;
          if (range === 0) glyph = (code + delta) & 0xffff;
          else {
            const raw = cmap.readUInt16BE(ranges + s * 2 + range + (code - start) * 2);
            glyph = raw ? (raw + delta) & 0xffff : 0;
          }
          put(glyph, code);
        }
      }
    } else if (format === 12) {
      const groups = cmap.readUInt32BE(sub + 12);
      for (let g = 0; g < groups; g += 1) {
        const base = sub + 16 + g * 12;
        const start = cmap.readUInt32BE(base);
        const end = cmap.readUInt32BE(base + 4);
        const first = cmap.readUInt32BE(base + 8);
        for (let code = start; code <= end; code += 1) put(first + (code - start), code);
      }
    }
  }
  return byGlyph;
}

/** The glyphs a Coverage table lists, in coverage order. */
function coverage(table, at) {
  const format = table.readUInt16BE(at);
  const count = table.readUInt16BE(at + 2);
  const glyphs = [];
  if (format === 1) for (let i = 0; i < count; i += 1) glyphs.push(table.readUInt16BE(at + 4 + i * 2));
  else {
    for (let i = 0; i < count; i += 1) {
      const start = table.readUInt16BE(at + 4 + i * 6);
      const end = table.readUInt16BE(at + 6 + i * 6);
      for (let glyph = start; glyph <= end; glyph += 1) glyphs.push(glyph);
    }
  }
  return glyphs;
}

/** Every ligature in `GSUB`: the glyphs typed, and the glyph they become. */
function ligatures(gsub) {
  const out = [];
  const lookups = gsub.readUInt16BE(8);
  const lookupCount = gsub.readUInt16BE(lookups);
  for (let i = 0; i < lookupCount; i += 1) {
    const lookup = lookups + gsub.readUInt16BE(lookups + 2 + i * 2);
    const type = gsub.readUInt16BE(lookup);
    const subtables = gsub.readUInt16BE(lookup + 4);
    for (let s = 0; s < subtables; s += 1) {
      let at = lookup + gsub.readUInt16BE(lookup + 6 + s * 2);
      let kind = type;
      /* Type 7 is an extension: the real subtable is elsewhere, at a 32-bit offset. */
      if (kind === 7) {
        kind = gsub.readUInt16BE(at + 2);
        at += gsub.readUInt32BE(at + 4);
      }
      if (kind !== 4) continue;
      const firsts = coverage(gsub, at + gsub.readUInt16BE(at + 2));
      const sets = gsub.readUInt16BE(at + 4);
      for (let set = 0; set < sets; set += 1) {
        const setAt = at + gsub.readUInt16BE(at + 6 + set * 2);
        const members = gsub.readUInt16BE(setAt);
        for (let m = 0; m < members; m += 1) {
          const lig = setAt + gsub.readUInt16BE(setAt + 2 + m * 2);
          const glyph = gsub.readUInt16BE(lig);
          const components = gsub.readUInt16BE(lig + 2);
          const typed = [firsts[set]];
          for (let c = 0; c < components - 1; c += 1) typed.push(gsub.readUInt16BE(lig + 4 + c * 2));
          out.push({ typed, glyph });
        }
      }
    }
  }
  return out;
}

/**
 * What the font holds.
 *
 * `names`   every name it can draw, sorted;
 * `glyphs`  how many glyphs there are in all;
 * `icons`   how many of them a name becomes (two names may share one);
 * `letters` how many are the input of a name (the letters those names are spelled with);
 * `other`   the rest, less `.notdef`: glyphs no name draws and no name is typed with. Zero in a
 *           font cut to its names.
 */
export function describeIconFont(file) {
  const tables = woff2Tables(file);
  for (const tag of ['maxp', 'cmap', 'GSUB']) if (!tables.has(tag)) throw new Error(`the font has no ${tag} table`);
  const glyphs = tables.get('maxp').readUInt16BE(4);
  const chars = charOfGlyph(tables.get('cmap'));

  const glyphOf = new Map();
  const icons = new Set();
  const letters = new Set();
  for (const { typed, glyph } of ligatures(tables.get('GSUB'))) {
    const spelled = typed.map((g) => (chars.has(g) ? String.fromCodePoint(chars.get(g)) : '�')).join('');
    glyphOf.set(spelled, glyph);
    icons.add(glyph);
    for (const g of typed) letters.add(g);
  }
  return {
    names: [...glyphOf.keys()].sort(),
    glyphOf,
    glyphs,
    icons: icons.size,
    letters: letters.size,
    other: glyphs - 1 - icons.size - letters.size,
  };
}

/**
 * Is the font cut to exactly these names? Returns the reasons it is not; none means it is.
 *
 *   · every wanted name can be drawn;
 *   · every icon glyph is one a wanted name draws: no outline nobody asked for;
 *   · no glyph is left over that is neither an icon, nor a letter a name is typed with, nor
 *     `.notdef`.
 *
 * A name that is NOT wanted but draws a glyph that is (an alias: the font spells `done` and
 * `check` to one outline) costs a few bytes of `GSUB` and no outline. It is reported in
 * `aliases`, not as a failure: the subsetter keeps every spelling of a glyph it keeps.
 */
export function cutToNames(font, wanted) {
  const want = new Set(wanted);
  const problems = [];
  const missing = [...want].filter((name) => !font.glyphOf.has(name));
  if (missing.length) problems.push(`the font cannot draw: ${missing.join(', ')}`);

  const drawn = new Set([...want].map((name) => font.glyphOf.get(name)).filter((g) => g !== undefined));
  const strays = font.names.filter((name) => !want.has(name) && !drawn.has(font.glyphOf.get(name)));
  if (strays.length) problems.push(`the font carries icon(s) nothing draws: ${strays.join(', ')}`);
  if (font.other > 0) problems.push(`the font carries ${font.other} glyph(s) that are neither an icon, an input letter nor .notdef`);

  const aliases = font.names.filter((name) => !want.has(name) && drawn.has(font.glyphOf.get(name)));
  return { problems, aliases };
}
