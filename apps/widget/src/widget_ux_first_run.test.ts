/**
 * UX first run (2026-12-08, tasks 32 and 33): a cancelled date, the way back
 * from a reopened payment, and the total with the service charge on the
 * first screen.
 */

import { describe, it, expect } from 'vitest';
import { render } from 'svelte/server';
import MiniCart from './components/MiniCart.svelte';
import widgetSource from './ArenaTickets.svelte?raw';
import { cancelledNoticeText } from './lib/session-label.js';
import { CHECKOUT_I18N } from './lib/checkout.js';
import type { CartLineItem } from './lib/cart.js';

const line = (qty: number): CartLineItem =>
  ({ tierId: 't1', tierName: 'Входной билет', quantity: qty, priceAmount: 2500, currency: 'EUR' }) as unknown as CartLineItem;

function bar(lines: CartLineItem[], serviceFeePercent: string | null): string {
  return render(MiniCart, {
    props: { lines, locale: 'en', onOpen: () => {}, cta: 'Continue to payment', serviceFeePercent },
  }).body;
}

describe('first screen: the bar shows the total the payment page asks for', () => {
  it('one ticket 25.00 with a 1% charge: 25.25 and the fee named', () => {
    const html = bar([line(1)], '1.00');
    expect(html).toContain('€25.25');
    expect(html).not.toContain('>€25<');
    expect(html).toContain('incl. service fee €0.25');
  });

  it('three tickets: the fee is floored on the whole subtotal like the platform does', () => {
    // 3 x 25.00 = 75.00; 1.25 % = 0.9375 -> 0.93
    const html = bar([line(3)], '1.25');
    expect(html).toContain('€75.93');
    expect(html).toContain('€0.93');
  });

  it('no charge on the channel: the bar is as it was', () => {
    const html = bar([line(1)], null);
    expect(html).toContain('€25');
    expect(html).not.toContain('service fee');
  });

  it('every locale has the fee sub-line with its placeholder', () => {
    for (const locale of ['en', 'ru', 'cs', 'he', 'es'] as const) {
      expect(CHECKOUT_I18N[locale].cart_fee_included).toContain('{fee}');
    }
  });

  it('the widget gives both bars the session service_fee_percent', () => {
    expect(widgetSource.match(/serviceFeePercent=\{selectedSession\.service_fee_percent\}/g)?.length).toBeGreaterThanOrEqual(3);
  });
});

describe('a cancelled date', () => {
  it('names the date in the notice', () => {
    const text = cancelledNoticeText(
      'This date has been cancelled.',
      { start_at: '2026-12-19T17:00:00Z', end_at: '2026-12-19T19:00:00Z', timezone: 'Europe/Tallinn' },
      'en',
    );
    expect(text).toContain('This date has been cancelled.');
    expect(text).toContain('19:00');
    expect(text).toContain('Sat');
  });

  it('keeps the bare notice when no date is known', () => {
    expect(cancelledNoticeText('Cancelled.', null)).toBe('Cancelled.');
  });

  it('tells the host page there is nothing to buy (data-sales-closed)', () => {
    expect(widgetSource).toContain("host.setAttribute('data-sales-closed', '')");
    expect(widgetSource).toMatch(/cancelledNoticeText\(t\.session_cancelled_notice, cancelledDate, normLocale\)/);
  });
});

describe('payment screen: a way back', () => {
  it('"Back" is offered even with no cart in this tab (a reopened payment)', () => {
    expect(widgetSource).toContain('onBack={!statusOnly ? backToCart : undefined}');
    expect(widgetSource).not.toContain('onBack={!statusOnly && cart.lines.length > 0 ? backToContacts : undefined}');
  });
});

describe('the cart sheet keeps the buyer form', () => {
  it('the widget owns the draft and hands it to the sheet', () => {
    expect(widgetSource).toContain('const buyerDraft = emptyBuyerDraft();');
    expect(widgetSource).toMatch(/\{buyerDraft\}/);
  });
});
