import { createEffect, createRoot, createSignal } from 'solid-js';
import { en, type Dict } from '@/locales/en';
import { zh } from '@/locales/zh';

/**
 * i18n: a locale signal, `t('section.key')`, and the choice kept across reloads.
 *
 *     t('profile.logOut')    // in the current language; a key not in `en.ts` does not compile
 *     setLocale('zh')        // re-renders every `t()`, sets `<html lang>`, kept in `app-settings`
 *
 * The template's store has the same keys and lookup, plus a fetched catalogue for every language
 * but English, a `tr()` for code that runs with no store, and a settings store the locale lives
 * in; bring those across when the dictionaries outgrow the bundle.
 */

/** Every `section.key` that names a message. `t('page')` does not compile: a section is not a message. */
export type MessageKey = { [S in keyof Dict]: `${S & string}.${keyof Dict[S] & string}` }[keyof Dict];

export interface LocaleOption {
  code: 'en' | 'zh';
  /** In the language itself, and never translated: a reader looking for Chinese scans for 简体中文. */
  label: string;
  /** The BCP 47 tag for `<html lang>`, which is not the same thing as the short code. */
  tag: string;
}

export const LOCALES: readonly LocaleOption[] = [
  { code: 'en', label: 'English', tag: 'en-US' },
  { code: 'zh', label: '简体中文', tag: 'zh-CN' },
];

const DICTS: Record<LocaleOption['code'], Dict> = { en, zh };

/**
 * Persisted the way the template persists it: the `language` field of the JSON under
 * `app-settings`. Written by MERGING into whatever is there, so a project that grows a settings
 * store later finds the language where that store keeps it and nothing else is lost.
 */
const SETTINGS_KEY = 'app-settings';

function readSettings(): Record<string, unknown> {
  try {
    const parsed: unknown = JSON.parse(localStorage.getItem(SETTINGS_KEY) ?? '{}');
    return parsed && typeof parsed === 'object' ? (parsed as Record<string, unknown>) : {};
  } catch {
    /* No storage (the prerender runs in Node) or a hand-edited value: English. */
    return {};
  }
}

function readLocale(): LocaleOption['code'] {
  const saved = readSettings().language;
  return LOCALES.some((l) => l.code === saved) ? (saved as LocaleOption['code']) : 'en';
}

function createI18n() {
  const [locale, setLocaleSignal] = createSignal(readLocale());

  const setLocale = (code: LocaleOption['code']): void => {
    setLocaleSignal(code);
    try {
      localStorage.setItem(SETTINGS_KEY, JSON.stringify({ ...readSettings(), language: code }));
    } catch {
      /* Storage refused (a private window with a quota of 0): the choice holds until reload. */
    }
  };

  /** Split on the first dot and index twice. Every key comes from `en`, so a miss cannot happen. */
  const t = (key: MessageKey): string => {
    const dot = key.indexOf('.');
    const section = DICTS[locale()][key.slice(0, dot) as keyof Dict] as Record<string, string>;
    return section[key.slice(dot + 1)] ?? key;
  };

  /* `<html lang>` follows the locale: a screen reader picks its voice from it, and Chrome offers
     to translate a page whose `lang` disagrees with its text. Guarded, because the document is
     prerendered in Node. */
  createEffect(
    () => LOCALES.find((l) => l.code === locale())?.tag ?? 'en-US',
    (tag) => {
      if (typeof document !== 'undefined') document.documentElement.lang = tag;
    },
  );

  return { locale, setLocale, t };
}

export const { locale, setLocale, t } = createRoot(createI18n);
