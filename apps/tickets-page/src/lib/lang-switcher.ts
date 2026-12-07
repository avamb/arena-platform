import type { PageLocale } from './locale.ts';
import { t } from './i18n.ts';

/** localStorage key of the buyer's explicit language choice. */
export const LANG_STORAGE_KEY = 'arena.tickets.lang';

/** Each language is named in itself, whatever the page language is. */
const LANGUAGES: ReadonlyArray<[PageLocale, string]> = [
  ['en', 'English'],
  ['ru', 'Русский'],
  ['cs', 'Čeština'],
  ['es', 'Español'],
  ['he', 'עברית'],
];

/** Remembers the choice and opens the same address with `?lang=`; the other
 * query parameters and the hash stay. */
export function switchLanguage(
  lang: string,
  loc: Pick<Location, 'href' | 'assign'> = window.location,
): void {
  try {
    window.localStorage.setItem(LANG_STORAGE_KEY, lang);
  } catch {
    /* blocked storage: the address still carries the choice */
  }
  const url = new URL(loc.href);
  url.searchParams.set('lang', lang);
  loc.assign(url.toString());
}

/** Fills the header's <select> and selects the page language. Safe to call
 * again on every render. */
export function renderLanguageSwitcher(locale: PageLocale): void {
  const select = document.getElementById('asa-lang') as HTMLSelectElement | null;
  if (!select) return;
  if (select.options.length === 0) {
    for (const [code, name] of LANGUAGES) {
      const option = new Option(name, code);
      option.lang = code;
      select.add(option);
    }
    select.onchange = () => switchLanguage(select.value);
    // A page restored by "Back" keeps the option picked before leaving it.
    window.addEventListener('pageshow', () => {
      select.value = document.documentElement.lang;
    });
  }
  select.value = locale;
  select.setAttribute('aria-label', t(locale).languageLabel);
}
