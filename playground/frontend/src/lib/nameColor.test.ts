import { describe, expect, it } from 'vitest';
import { initialsOf, nameColor } from './nameColor';

/** WCAG contrast of white on an `hsl(H S% L%)` colour, computed here and not with the module's
 *  own arithmetic: a test that asked the module to grade itself would pass on any mistake. */
const whiteOn = (hsl: string): number => {
  const [h, s, l] = hsl.match(/[\d.]+/g)!.map(Number) as [number, number, number];
  const c = (1 - Math.abs((2 * l) / 100 - 1)) * (s / 100);
  const x = c * (1 - Math.abs(((h / 60) % 2) - 1));
  const m = l / 100 - c / 2;
  const [r, g, b] = (h < 60 ? [c, x, 0] : h < 120 ? [x, c, 0] : h < 180 ? [0, c, x] : h < 240 ? [0, x, c] : h < 300 ? [x, 0, c] : [c, 0, x])
    .map((v) => v + m)
    .map((v) => (v <= 0.04045 ? v / 12.92 : ((v + 0.055) / 1.055) ** 2.4)) as [number, number, number];
  return 1.05 / (0.2126 * r + 0.7152 * g + 0.0722 * b + 0.05);
};

/** Two hundred different names, made the same way on every run. */
const NAMES = Array.from({ length: 200 }, (_, i) => `${['Ada', 'Bo', 'Chen', 'Dara', 'Eli', 'Fen', 'Gus', 'Hana'][i % 8]} ${String.fromCharCode(65 + (i % 26))}${i}`);

describe('nameColor', () => {
  it('is the colour of the NAME: the same name, the same colour, every time', () => {
    for (const name of NAMES.slice(0, 20)) expect(nameColor(name)).toBe(nameColor(name));
  });

  it('is not one colour: different names land on different colours', () => {
    const colours = new Set(NAMES.map(nameColor));
    expect(colours.size).toBeGreaterThan(60);
    /* and they spread over the wheel, not round one hue */
    const sixths = new Set([...colours].map((c) => Math.floor(Number(c.match(/[\d.]+/)![0]) / 60)));
    expect(sixths.size).toBeGreaterThanOrEqual(4);
  });

  it('gives the names the template uses the colours the template gives them', () => {
    expect(nameColor('Nash Li')).toBe('hsl(347 62% 53%)');
    expect(nameColor('Li Nanxi')).toBe('hsl(274 62% 57%)');
    expect(nameColor('Mira K')).toBe('hsl(181 62% 31%)');
    expect(nameColor('Arun R')).toBe('hsl(25 62% 42%)');
  });

  it('gives the four sample people four different colours', () => {
    expect(new Set(['Nash Li', 'Li Nanxi', 'Mira K', 'Arun R'].map(nameColor)).size).toBe(4);
  });

  it('carries white initials at 4.5:1 or better on every colour it makes', () => {
    for (const name of NAMES) expect(whiteOn(nameColor(name)), name).toBeGreaterThanOrEqual(4.5);
  });

  it('answers a missing name with a token, not with a colour of its own', () => {
    expect(nameColor('')).toBe('var(--ink-3)');
  });
});

describe('initialsOf', () => {
  it('takes them from the name', () => {
    expect(initialsOf('Nash Li')).toBe('NL');
    expect(initialsOf('Li Nanxi')).toBe('LN');
    expect(initialsOf('mira')).toBe('MI');
    expect(initialsOf('李南溪')).toBe('南溪');
    expect(initialsOf('')).toBe('?');
  });
});
