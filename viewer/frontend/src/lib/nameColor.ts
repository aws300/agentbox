/**
 * A person's colour and initials, from their NAME (`Avatar` draws them).
 *
 *     nameColor('Nash Li')   // an `hsl()` that carries white text at 4.5:1
 *     initialsOf('Nash Li')  // 'NL'
 *
 * A module of its own so it is tested without a component: `nameColor.test.ts` holds that the
 * same name gives the same colour, many names spread round the wheel, known names get the
 * colours the template gives them, and white reads on every one.
 */

/**
 * FNV-1a, 32-bit: order-sensitive and deterministic, so a name is the same colour on every
 * reload, for every reader, in every app that carries this function.
 */
const fnv1a = (str: string): number => {
  let h = 0x811c9dc5;
  for (let i = 0; i < str.length; i++) {
    h ^= str.charCodeAt(i);
    h = Math.imul(h, 0x01000193);
  }
  return h >>> 0;
};

/** Six hues round the wheel; a name lands on one and is moved up to 15 degrees off it. */
const HUE_ANCHORS = [31, 343, 214, 167, 280, 10] as const;
const SATURATION = 62;

/** WCAG relative luminance of an `hsl()` colour. */
const luminance = (hue: number, saturation: number, lightness: number): number => {
  const s = saturation / 100;
  const l = lightness / 100;
  const a = s * Math.min(l, 1 - l);
  const channel = (n: number): number => {
    const k = (n + hue / 30) % 12;
    const c = l - a * Math.max(-1, Math.min(k - 3, 9 - k, 1));
    return c <= 0.04045 ? c / 12.92 : ((c + 0.055) / 1.055) ** 2.4;
  };
  return 0.2126 * channel(0) + 0.7152 * channel(8) + 0.0722 * channel(4);
};

/** The lightest shade of a hue that still carries white initials at 4.5:1. */
const lightnessFor = (hue: number): number => {
  let lightness = 58;
  while (lightness > 20 && 1.05 / (luminance(hue, SATURATION, lightness) + 0.05) < 4.6) lightness -= 1;
  return lightness;
};

/**
 * A name's colour: stable, and legible under white. The template's function, unchanged, so a
 * person is the same colour here as in every console built from it.
 */
export const nameColor = (name: string): string => {
  if (!name) return 'var(--ink-3)';
  const hash = fnv1a(name);
  const anchor = HUE_ANCHORS[(hash >>> 16) % HUE_ANCHORS.length]!;
  const jitter = ((hash & 0xff) % 31) - 15;
  const hue = (anchor + jitter + 360) % 360;
  return `hsl(${hue} ${SATURATION}% ${lightnessFor(hue)}%)`;
};

/**
 * Initials: the last two characters of a CJK name (its given name, which is what the person is
 * called), the first letters of the first two words otherwise.
 */
export const initialsOf = (name: string): string => {
  if (!name) return '?';
  const cjk = name.match(/[一-龥]+/g);
  if (cjk) return cjk.length > 1 ? cjk.at(-2)!.slice(-1) + cjk.at(-1)!.slice(-1) : cjk[0]!.slice(-2);
  const words = name.trim().split(/\s+/);
  return (words.length > 1 ? words[0]!.charAt(0) + words[1]!.charAt(0) : name.slice(0, 2)).toUpperCase();
};

