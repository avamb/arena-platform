import { describe, it, expect } from 'vitest';
import { render } from 'svelte/server';
import MiniCart from './components/MiniCart.svelte';
import SessionList from './components/SessionList.svelte';
import widgetSource from './ArenaTickets.svelte?raw';
import { CHECKOUT_I18N } from './lib/checkout.js';
import type { CartLineItem } from './lib/cart.js';

const line = { tierId: 't1', tierName: 'A', quantity: 2, priceAmount: 2500, currency: 'EUR' } as unknown as CartLineItem;

function bar(quote: { total: number; fee: number; currency: string } | null): string {
  return render(MiniCart, {
    props: { lines: [line], locale: 'en', onOpen: () => {}, cta: 'Pay', serviceFeePercent: '1.00', quote },
  }).body;
}

describe('cart bar with a platform quote (promo or mailing tick)', () => {
  it('shows the quoted total and fee, not subtotal + fee', () => {
    // 50.00 - 10.00 discount, fee 0.40 on the discounted base
    const html = bar({ total: 4040, fee: 40, currency: 'EUR' });
    expect(html).toContain('€40.40<');
    expect(html).toContain('€0.40<');
    expect(html).not.toContain('€50.50<');
  });
  it('without a quote it is subtotal + fee as before', () => {
    expect(bar(null)).toContain('€50.50<');
  });
  it('shows two €5 tickets with a one percent fee', () => {
    const html = render(MiniCart, {
      props: { lines: [{ ...line, priceAmount: 500 }], locale: 'en', onOpen: () => {}, cta: 'Pay', serviceFeePercent: '1.00' },
    }).body;
    expect(html).toContain('€10.10<');
    expect(html).toContain('€0.10<');
  });
  it('the widget lifts the quote of the sheet into both bars', () => {
    expect(widgetSource.match(/quote=\{miniQuote\}/g)?.length).toBe(2);
    expect(widgetSource).toContain('sheetQuote(promo.quote, marketingQ, marketingTicked, cartKey, promo.code)');
  });
});

const tier = { id: 't1', name: 'Parterre', currency: 'EUR', price_amount: 2500, current_price: 2500, pricing_mode: 'fixed' };
function legend(fee: string | undefined, locale = 'en', current_price = 2500): string {
  const session = { id: 's1', schema_url: 'x.svg', tiers: [{ ...tier, current_price }], service_fee_percent: fee, start_at: '2026-12-19T17:00:00Z' };
  return render(SessionList, {
    props: { sessions: [session], selectedSession: session, onSelectSession: () => {}, locale, tierColors: new Map([['t1', '#f00']]) },
  }).body;
}

describe('seated legend names the service fee', () => {
  it('keeps cents and whole amounts', () => {
    expect(legend('1.00', 'en', 505)).toContain('5.05 EUR');
    expect(legend('1.00')).toContain('25.00 EUR');
  });
  it('adds one line when the session has a charge', () => {
    const html = legend('1.50');
    expect(html).toContain('legend-fee-note');
    expect(html).toContain('+ service fee 1.5%');
  });
  it('no line without a charge', () => {
    expect(legend('0.00')).not.toContain('legend-fee-note');
    expect(legend(undefined)).not.toContain('legend-fee-note');
  });
  it('all five locales have the line', () => {
    for (const l of ['en', 'ru', 'cs', 'he', 'es'] as const) expect(CHECKOUT_I18N[l].legend_fee_note).toContain('{pct}');
  });
  it('the back from payment without a hold cancels the order, read strictly', () => {
    expect(widgetSource).toContain('leavePayment(leaving, !!holdView.holdToken, backToPicker)');
    expect(widgetSource).not.toContain('cancelOrderOnLeave');
  });
});
