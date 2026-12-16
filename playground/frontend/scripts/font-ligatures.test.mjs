import { describe, expect, it } from 'vitest';
import { readFileSync, readdirSync } from 'node:fs';
import { join } from 'node:path';
import { cutToNames, describeIconFont } from './font-ligatures.mjs';
import { scanIcons } from './icon-scan.mjs';

const fonts = join(import.meta.dirname, '..', 'public', 'assets', 'fonts');
const shipped = () => {
  const name = readdirSync(fonts).find((f) => /^material-symbols-[0-9a-f]+\.woff2$/.test(f));
  return describeIconFont(readFileSync(join(fonts, name)));
};

describe('the icon font that ships', () => {
  it('draws exactly the names the source draws, and no other', () => {
    expect(shipped().names).toEqual([...scanIcons().icons].sort());
  });

  it('has one glyph for each icon, one for each letter those names are typed with, and .notdef', () => {
    const font = shipped();
    const letters = new Set(font.names.join(''));
    expect(font.icons).toBeLessThanOrEqual(font.names.length);
    expect(font.letters).toBe(letters.size);
    expect(font.glyphs).toBe(1 + font.icons + font.letters);
    expect(font.other).toBe(0);
  });

  it('is cut to the scan: nothing missing, nothing stray', () => {
    expect(cutToNames(shipped(), scanIcons().icons)).toEqual({ problems: [], aliases: [] });
  });
});

describe('cutToNames', () => {
  const font = () => shipped();

  it('says which wanted name the font cannot draw', () => {
    const { problems } = cutToNames(font(), [...font().names, 'rocket_launch']);
    expect(problems).toEqual(['the font cannot draw: rocket_launch']);
  });

  it('says which icon the font carries that nothing draws', () => {
    const all = font().names;
    const { problems } = cutToNames(font(), all.filter((n) => n !== 'logout'));
    expect(problems).toEqual(['the font carries icon(s) nothing draws: logout']);
  });
});
