import { beforeEach, describe, expect, it, vi } from 'vitest';
import { LANG_STORAGE_KEY, renderLanguageSwitcher, switchLanguage } from '../lib/lang-switcher.ts';
import { withOrgDefault } from '../lib/locale.ts';
import { applyDocumentChrome } from '../lib/render.ts';

const select = () => document.getElementById('asa-lang') as HTMLSelectElement;

describe('language switcher', () => {
  beforeEach(() => {
    localStorage.clear();
    document.body.innerHTML = '<header><select id="asa-lang"></select></header>';
  });

  it('lists the page languages once, each in its own name', () => {
    renderLanguageSwitcher('en');
    renderLanguageSwitcher('en');
    expect([...select().options].map((o) => [o.value, o.textContent])).toEqual([
      ['en', 'English'],
      ['ru', 'Русский'],
      ['cs', 'Čeština'],
      ['es', 'Español'],
      ['he', 'עברית'],
    ]);
  });

  it('selects the page language, also after the organization default applies', () => {
    applyDocumentChrome('en');
    expect(select().value).toBe('en');
    expect(select().getAttribute('aria-label')).toBe('Language');
    applyDocumentChrome(withOrgDefault('en', false, 'ru'));
    expect(select().value).toBe('ru');
    expect(select().getAttribute('aria-label')).toBe('Язык');
  });

  it('remembers the choice and keeps the other parameters and the hash', () => {
    const assign = vi.fn();
    switchLanguage('cs', { href: 'https://tickets.example/org/ev?utm_source=a&lang=ru#contact', assign });
    expect(localStorage.getItem(LANG_STORAGE_KEY)).toBe('cs');
    expect(LANG_STORAGE_KEY).toBe('arena.tickets.lang');
    expect(assign).toHaveBeenCalledWith('https://tickets.example/org/ev?utm_source=a&lang=cs#contact');
  });
});
