import { readFileSync } from 'node:fs';
import { join } from 'node:path';
import { afterEach, describe, expect, it } from 'vitest';
import { normalizeCatalog, type CounterPromo } from '../lib/api';
import { closeCounterPromo, openCounterPromo } from '../lib/counter_promo';
import { EINAT_THEME } from '../lib/theme';
import { productCard, type Ctx } from '../views/common';
import { productView } from '../views/product';

const wire = JSON.parse(readFileSync(join(__dirname, '../../mock/fixtures/shop.json'), 'utf8'));
const promo: CounterPromo = { partner_name: 'Концертный зал', conditions: 'Один код на заказ <b>x</b>', valid_until: '2027-03-31T00:00:00Z' };

function ctx(counter: unknown): Ctx {
  const shop = normalizeCatalog({ ...wire, settings: { ...wire.settings, counter_promo: counter } });
  return { org: 'einatwinery', base: '/einatwinery', shop, theme: EINAT_THEME, cart: [] };
}

afterEach(() => {
  closeCounterPromo();
  document.body.innerHTML = '';
});

describe('counter promo mark', () => {
  it('shows on a card and on the product page when a promo runs', () => {
    const c = ctx(promo);
    const p = c.shop.products[0];
    expect(c.shop.settings.counter_promo?.partner_name).toBe('Концертный зал');
    expect(productCard(c, p, { sectionId: 's' } as never)).toContain('data-counter-promo');
    expect(productCard(c, p, { sectionId: 's' } as never)).toContain('Концертный зал');
    expect(productView(c, p)).toContain('data-counter-promo');
  });
  it('is absent for null and for a settings answer without the field', () => {
    for (const v of [null, undefined]) {
      const c = ctx(v);
      expect(c.shop.settings.counter_promo).toBeNull();
      expect(productCard(c, c.shop.products[0], { sectionId: 's' } as never)).not.toContain('counter-promo');
      expect(productView(c, c.shop.products[0])).not.toContain('counter-promo');
    }
  });
});

describe('counter promo window', () => {
  function open(): HTMLButtonElement {
    document.body.innerHTML = '<button id="b">mark</button>';
    const b = document.getElementById('b') as HTMLButtonElement;
    b.focus();
    openCounterPromo(b, promo);
    return b;
  }
  it('opens as a dialog with plain-text conditions, the date and the letter note', () => {
    open();
    const d = document.querySelector('[role="dialog"]') as HTMLElement;
    expect(d.getAttribute('aria-modal')).toBe('true');
    expect(d.textContent).toContain('Один код на заказ <b>x</b>');
    expect(d.querySelector('b')).toBeNull();
    expect(d.textContent).toContain('до 31 марта 2027');
    expect(d.textContent).toContain('письме о заказе');
    expect(document.activeElement?.hasAttribute('data-counter-promo-close')).toBe(true);
    expect(d.textContent?.toLowerCase()).not.toContain('вино');
  });
  it('Esc closes and returns the focus', () => {
    const b = open();
    document.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true }));
    expect(document.querySelector('[role="dialog"]')).toBeNull();
    expect(document.activeElement).toBe(b);
  });
  it('the close button closes and returns the focus', () => {
    const b = open();
    (document.querySelector('[data-counter-promo-close]') as HTMLElement).click();
    expect(document.querySelector('[role="dialog"]')).toBeNull();
    expect(document.activeElement).toBe(b);
  });
  it('prints no doubled full stops after the partner name and the date', () => {
    document.body.innerHTML = '<button id="b"></button>';
    openCounterPromo(document.getElementById('b') as HTMLElement, { ...promo, partner_name: 'Test Partner.' });
    const text = document.querySelector('[role="dialog"]')?.textContent ?? '';
    expect(text).toContain('Партнёр: Test Partner.');
    expect(text).toContain('Действует до 31 марта 2027 г.');
    expect(text).not.toContain('..');
  });
  it('shows the partner as a safe link only when the promo has a site', () => {
    document.body.innerHTML = '<button id="b"></button>';
    const b = document.getElementById('b') as HTMLElement;
    openCounterPromo(b, promo);
    expect(document.querySelector('[role="dialog"] a')).toBeNull();
    closeCounterPromo();
    openCounterPromo(b, { ...promo, partner_url: 'https://partner.example/a?x=1&y="2"' });
    const a = document.querySelector('[role="dialog"] a') as HTMLAnchorElement;
    expect(a.getAttribute('href')).toBe('https://partner.example/a?x=1&y="2"');
    expect(a.getAttribute('target')).toBe('_blank');
    expect(a.getAttribute('rel')).toBe('noopener noreferrer');
    expect(a.textContent).toBe('Концертный зал');
    closeCounterPromo();
    openCounterPromo(b, { ...promo, partner_url: 'javascript:alert(1)' });
    expect(document.querySelector('[role="dialog"] a')).toBeNull();
  });
  it('normalizes partner_url from the settings answer', () => {
    expect(ctx({ ...promo, partner_url: 'https://partner.example' }).shop.settings.counter_promo?.partner_url).toBe('https://partner.example');
    expect(ctx({ ...promo, partner_url: '' }).shop.settings.counter_promo?.partner_url).toBeNull();
    expect(ctx(promo).shop.settings.counter_promo?.partner_url).toBeNull();
  });
  it('omits the date when valid_until is null', () => {
    document.body.innerHTML = '<button id="b"></button>';
    openCounterPromo(document.getElementById('b') as HTMLElement, { ...promo, valid_until: null });
    expect(document.querySelector('[role="dialog"]')?.textContent).not.toContain('Действует до');
  });
});
