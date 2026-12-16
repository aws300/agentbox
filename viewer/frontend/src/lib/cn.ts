/**
 * The two places a class string may be written outside a `class` attribute.
 *
 * The build renames every class token to a short name (`build/classes.mjs`), and it renames only
 * what it finds in three places: a JSX attribute named `class` or ending in `Class`, an argument
 * of `cn(...)`, and a template literal tagged `tw`. A class string anywhere else (a plain
 * constant, a record of variants) keeps its long name while the stylesheet's rule is renamed, so
 * the element loses its style; `scripts/check-classes.mjs` fails the build output when that
 * happens. The README has the contract in full, with examples.
 */

export type ClassValue = string | false | null | undefined | ClassValue[] | { [name: string]: unknown };

/**
 * Join class values: strings, arrays (nested), and objects whose truthy keys are taken. Falsy
 * values are dropped.
 *
 *     cn('shrink-0', props.danger && 'text-fail-ink', props.class)
 *
 * It does NOT merge conflicting utilities, as the template's `cn` does with `tailwind-merge`:
 * merging needs a parser of Tailwind's grammar (about 25 kB in the bundle) and cannot work on
 * compressed names, since `a` and `b` say nothing about which property they set. So a component
 * here never puts a default beside a value the caller may override: it takes the caller's value
 * INSTEAD of its default, `props.padClass ?? 'p-4'`.
 */
export function cn(...inputs: ClassValue[]): string {
  let out = '';
  const add = (value: ClassValue): void => {
    if (!value) return;
    if (typeof value === 'string') out += (out && ' ') + value;
    else if (Array.isArray(value)) value.forEach(add);
    else for (const key in value) if (value[key]) out += (out && ' ') + key;
  };
  inputs.forEach(add);
  return out;
}

/**
 * Mark a string as classes so the build can rename them: `tw\`size-8 rounded-full\``.
 *
 * It returns its string unchanged, and the build removes the tag once it has renamed the
 * tokens, so it costs nothing at run time. Use it where a class string is held in a constant or
 * a record, which is the one shape the other two positions cannot reach.
 */
export function tw(strings: TemplateStringsArray, ...values: unknown[]): string {
  return strings.reduce((out, part, i) => out + part + (i < values.length ? String(values[i]) : ''), '');
}
