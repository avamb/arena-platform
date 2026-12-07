import { beforeEach, describe, expect, it } from 'vitest';
import type { PageLocale } from '../lib/locale.ts';
import { applyDocumentChrome } from '../lib/render.ts';
import { renderContactFooter } from '../lib/contact.ts';
import { renderMyTicketsFooter } from '../lib/my-tickets.ts';
import { initTracking } from '../lib/tracking.ts';

const PATHS = ['/legal/terms', '/legal/privacy', '/legal/data-deletion', '/security', '/help/tickets'];

const CASES: Array<[PageLocale, string, string[]]> = [
  ['en', '', ['Terms and conditions', 'Privacy policy', 'Data deletion', 'Security', 'Buyer help']],
  ['ru', '/ru', ['Условия использования', 'Политика конфиденциальности', 'Удаление данных', 'Безопасность', 'Помощь покупателям']],
  ['cs', '', ['Obchodní podmínky', 'Zásady ochrany osobních údajů', 'Smazání údajů', 'Bezpečnost', 'Pomoc pro kupující']],
  ['he', '', ['תנאי שימוש', 'מדיניות פרטיות', 'מחיקת נתונים', 'אבטחה', 'עזרה לקונים']],
  ['es', '/es', ['Términos y condiciones', 'Política de privacidad', 'Eliminación de datos', 'Seguridad', 'Ayuda al comprador']],
];

const links = () => [...document.querySelectorAll<HTMLAnchorElement>('#asa-footer-links a')];

describe('footer', () => {
  beforeEach(() => {
    document.body.innerHTML = '<footer><nav id="asa-footer-links"></nav><p id="asa-footer-text"></p></footer>';
  });

  it.each(CASES)('links to the legal and help pages in %s', (locale, prefix, labels) => {
    applyDocumentChrome(locale);
    expect(links().map((a) => a.getAttribute('href'))).toEqual(PATHS.map((p) => `https://arenasoldout.com${prefix}${p}`));
    expect(links().map((a) => a.textContent)).toEqual(labels);
    expect(links().every((a) => a.target === '_blank' && a.rel === 'noopener')).toBe(true);
  });

  it('replaces the links when the language changes', () => {
    applyDocumentChrome('en');
    applyDocumentChrome('ru');
    expect(links()).toHaveLength(PATHS.length);
  });

  const contact = () =>
    renderContactFooter({ apiBase: '', slug: 'teatro', locale: 'en', form: { available: true } as never });
  const cookies = () => initTracking({ enabled: true, locale: 'en' });
  const mine = () => renderMyTicketsFooter('teatro', 'en', '');
  const chrome = () => applyDocumentChrome('en');

  it.each([
    [[chrome, contact, mine, cookies]],
    [[cookies, contact, chrome, mine]],
    [[mine, cookies, chrome, contact, chrome, cookies, contact, mine]],
  ])('keeps one row in one order whatever renders first (%#)', (steps) => {
    steps.forEach((step) => step());
    const row = [...document.getElementById('asa-footer-links')!.children];
    expect(row.map((el) => el.textContent)).toEqual([
      'My tickets',
      ...CASES[0][2],
      'Write to the organizer',
      'Cookie settings',
    ]);
    expect(row.slice(-2).map((el) => el.id)).toEqual(['asa-footer-contact', 'asa-footer-cookies']);
    expect(row.slice(-2).map((el) => el.querySelector('button')?.className)).toEqual(['asa-footer__btn', 'asa-footer__btn']);
    initTracking({ enabled: false, locale: 'en' });
  });

  it('writes the company line with the current year', () => {
    applyDocumentChrome('he');
    expect(document.getElementById('asa-footer-text')?.textContent).toBe(
      `© 2019–${new Date().getFullYear()} ArenaSoldOut.com · ABH TEAM OÜ · EU`,
    );
  });
});
