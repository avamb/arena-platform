/**
 * A paid order survives a reload in the same tab for one hour: the record in
 * lib/store.ts, the words, the paid / under-review views and the wiring of
 * ArenaTickets.svelte (pinned in the source; tests/paid-reload.e2e.ts drives it
 * in a browser).
 */

import { beforeEach, describe, expect, it } from 'vitest';
import { render } from 'svelte/server';
import widgetRaw from './ArenaTickets.svelte?raw';
import OrderStatus from './components/OrderStatus.svelte';
import { ERROR_I18N } from './lib/errorI18n.js';
import { shownTicketsEmail } from './lib/ticketsEmail.js';
import type { CheckoutStatusResponse } from './lib/checkout.js';
import {
  PAID_ORDER_MAX_AGE_MS,
  clearPaidOrder,
  paidOrderKey,
  paidOrderToken,
  restorePaidOrder,
  savePaidOrder,
  searchWithoutCheckoutToken,
} from './lib/store.js';

const widgetSource = widgetRaw.replace(/\r\n/g, '\n');

function memoryStorage(): Storage {
  const m = new Map<string, string>();
  return {
    getItem: (k) => m.get(k) ?? null,
    setItem: (k, v) => void m.set(k, v),
    removeItem: (k) => void m.delete(k),
    clear: () => m.clear(),
    key: (i) => [...m.keys()][i] ?? null,
    get length() {
      return m.size;
    },
  };
}

const MOUNT = { feed: 'feed-1', scope: 'event-a', sessionId: 'session-1' };

describe('the record of a paid order', () => {
  let storage: Storage;
  beforeEach(() => {
    storage = memoryStorage();
  });

  it('holds the token, the time and the dates only, under the feed and the scope', () => {
    savePaidOrder('tok', MOUNT, 'session-9', storage, 1_000);
    expect(paidOrderKey(MOUNT)).toBe('arena_paid_order:feed-1:event-a');
    expect(storage.length).toBe(1);
    expect(JSON.parse(storage.getItem(paidOrderKey(MOUNT))!)).toEqual({ token: 'tok', paid_at: 1_000, sessions: ['session-1', 'session-9'] });
  });

  it('belongs to the page\'s date and to the order\'s own; a page without a date shows any', () => {
    const at = (sessionId: string): string | null => restorePaidOrder({ ...MOUNT, sessionId }, storage, 0);
    // Paid from the link of S1; the bank's return address lost the date.
    savePaidOrder('tok', { ...MOUNT, sessionId: '' }, 'S1', storage, 0);
    expect([at('S1'), at('S2'), at('')]).toEqual(['tok', null, 'tok']);
    clearPaidOrder(MOUNT, storage);
    // The buyer switched to S2 inside the page of S1.
    savePaidOrder('tok', { ...MOUNT, sessionId: 'S1' }, 'S2', storage, 0);
    expect([at('S1'), at('S2'), at('S3'), at('')]).toEqual(['tok', 'tok', null, 'tok']);
    // A page of another date leaves the record in place.
    expect(storage.length).toBe(1);
    clearPaidOrder(MOUNT, storage);
    // An older platform names no date, and neither did the page: no dated page can tell.
    savePaidOrder('tok', { ...MOUNT, sessionId: '' }, undefined, storage, 0);
    expect([at('S1'), at('')]).toEqual([null, 'tok']);
  });

  it('names its token at any age and for any date, for the return address', () => {
    expect(paidOrderToken(MOUNT, storage)).toBeNull();
    savePaidOrder('tok', MOUNT, null, storage, 0);
    expect(paidOrderToken({ ...MOUNT, sessionId: 'other' }, storage)).toBe('tok');
    storage.setItem(paidOrderKey(MOUNT), 'not json');
    expect(paidOrderToken(MOUNT, storage)).toBeNull();
  });

  it('is read back for one hour, then removed', () => {
    savePaidOrder('tok', MOUNT, null, storage, 1_000);
    expect(PAID_ORDER_MAX_AGE_MS).toBe(3_600_000);
    expect(restorePaidOrder(MOUNT, storage, 1_000 + PAID_ORDER_MAX_AGE_MS - 1)).toBe('tok');
    expect(restorePaidOrder(MOUNT, storage, 1_000 + PAID_ORDER_MAX_AGE_MS)).toBeNull();
    expect(storage.length).toBe(0);
  });

  it('saving the same order again does not extend the hour, another order replaces it', () => {
    savePaidOrder('tok', MOUNT, null, storage, 1_000);
    savePaidOrder('tok', MOUNT, null, storage, 2_000_000);
    expect(restorePaidOrder(MOUNT, storage, 1_000 + PAID_ORDER_MAX_AGE_MS)).toBeNull();
    savePaidOrder('tok', MOUNT, null, storage, 1_000);
    savePaidOrder('tok-2', MOUNT, null, storage, 2_000);
    expect(restorePaidOrder(MOUNT, storage, 2_000)).toBe('tok-2');
  });

  it('is never shown for another event, date or feed', () => {
    savePaidOrder('tok', MOUNT, null, storage, 0);
    for (const other of [{ scope: 'event-b' }, { sessionId: 'session-2' }, { feed: 'feed-2' }]) {
      expect(restorePaidOrder({ ...MOUNT, ...other }, storage, 0), JSON.stringify(other)).toBeNull();
    }
    expect(restorePaidOrder(MOUNT, storage, 0)).toBe('tok');
  });

  it('a broken record and one from the future are removed', () => {
    const now = 5_000;
    for (const raw of ['not json', 'null', '{}', '{"token":"tok"}', '{"token":" ","paid_at":1}', '{"token":"tok","paid_at":"1"}', '{"token":"tok","paid_at":5001}']) {
      storage.setItem(paidOrderKey(MOUNT), raw);
      expect(restorePaidOrder(MOUNT, storage, now), raw).toBeNull();
      expect(storage.length, raw).toBe(0);
    }
  });

  it('clears, or clears only the named order', () => {
    savePaidOrder('tok', MOUNT, null, storage, 0);
    clearPaidOrder(MOUNT, storage, 'other');
    expect(restorePaidOrder(MOUNT, storage, 0)).toBe('tok');
    clearPaidOrder(MOUNT, storage, 'tok');
    expect(storage.length).toBe(0);
    savePaidOrder('tok', MOUNT, null, storage, 0);
    clearPaidOrder(MOUNT, storage);
    expect(storage.length).toBe(0);
  });

  it('a missing or throwing storage is a no-op', () => {
    const fail = (): never => {
      throw new Error('blocked');
    };
    const blocked = { getItem: fail, setItem: fail, removeItem: fail } as unknown as Storage;
    for (const s of [null, blocked]) {
      expect(() => savePaidOrder('tok', MOUNT, null, s)).not.toThrow();
      expect(restorePaidOrder(MOUNT, s)).toBeNull();
      expect(paidOrderToken(MOUNT, s)).toBeNull();
      expect(() => clearPaidOrder(MOUNT, s)).not.toThrow();
      expect(() => clearPaidOrder(MOUNT, s, 'tok')).not.toThrow();
    }
  });
});

describe('the token in the address', () => {
  it('only this order\'s checkout_token goes, the rest keeps its exact text', () => {
    expect(searchWithoutCheckoutToken('?a=1%202&checkout_token=tok&b=x+y&c', 'tok')).toBe('?a=1%202&b=x+y&c');
    expect(searchWithoutCheckoutToken('?checkout_token=tok', 'tok')).toBe('');
    expect(searchWithoutCheckoutToken('?checkout_token=other&a=1', 'tok')).toBeNull();
    expect(searchWithoutCheckoutToken('?a=1', 'tok')).toBeNull();
  });
});

describe('the address the tickets went to', () => {
  it('is shown in full only when its own mask is the platform\'s', () => {
    expect(shownTicketsEmail('a•••@gmail.com', ' Anna@Gmail.com ')).toBe('Anna@Gmail.com');
    expect(shownTicketsEmail('а•••@пример.рф', 'анна@пример.рф')).toBe('анна@пример.рф');
    for (const typed of ['', 'boris@gmail.com', 'anna@mail.ru', 'gmail.com', '@gmail.com']) {
      expect(shownTicketsEmail('a•••@gmail.com', typed), typed).toBe('a•••@gmail.com');
    }
  });
});

describe('the new words', () => {
  it('are there in all seven languages', () => {
    expect(Object.keys(ERROR_I18N).sort()).toEqual(['cs', 'de', 'en', 'es', 'fr', 'he', 'ru']);
    for (const key of ['under_review_title', 'under_review_text', 'tickets_sent', 'tickets_preparing'] as const) {
      for (const [lang, w] of Object.entries(ERROR_I18N)) {
        expect(w[key], `${key} ${lang}`).toBeTruthy();
        if (lang !== 'en') expect(w[key], `${key} ${lang}`).not.toBe(ERROR_I18N.en![key]);
      }
    }
    for (const [lang, w] of Object.entries(ERROR_I18N)) {
      expect(w.tickets_sent.split('{email}'), lang).toHaveLength(2);
    }
  });

  it('under review: asks not to pay for THIS order again, so another purchase is not forbidden', () => {
    const thisOrder: Record<string, string> = {
      en: 'this order', ru: 'этот заказ', cs: 'Tuto objednávku', he: 'ההזמנה הזאת', es: 'este pedido', de: 'diese Bestellung', fr: 'cette commande',
    };
    for (const [lang, w] of Object.entries(ERROR_I18N)) expect(w.under_review_text, lang).toContain(thisOrder[lang]!);
  });
});

describe('OrderStatus', () => {
  const status = (over: Partial<CheckoutStatusResponse>): CheckoutStatusResponse =>
    ({ status: 'paid', checkout_token: 'tok', checkout_session_id: 'cs', order_number: 4242, items: [], tickets: [], ...over });
  const html = (over: Partial<CheckoutStatusResponse>, props: Record<string, unknown> = {}): string =>
    render(OrderStatus, { props: { status: status(over), ...props } }).body;
  const ticket = { ticket_id: 't-1', human_code: 'AB-12', pdf_url: '/v1/pdf' };

  it('names the address only when the platform sent one', () => {
    expect(html({ tickets: [ticket] })).not.toContain('tickets-email');
    const sent = html({ tickets: [ticket], tickets_email: 'a•••@gmail.com' });
    expect(sent).toMatch(/data-testid="tickets-email"[^>]*>Tickets sent to .*<bdi>a•••@gmail\.com<\/bdi>/);
    expect(html({ tickets: [ticket], tickets_email: 'a•••@gmail.com' }, { typedEmail: 'anna@gmail.com' })).toContain('<bdi>anna@gmail.com</bdi>');
  });

  it('says that the tickets are being prepared only while there are none', () => {
    expect(html({})).toContain('tickets-preparing');
    expect(html({ tickets: [ticket] })).not.toContain('tickets-preparing');
  });

  it('leaves out a ticket with nothing to show, and the heading when none is left', () => {
    const some = html({ tickets: [ticket, { ticket_id: 't-2' }] });
    expect(some.match(/<li/g)).toHaveLength(1);
    const none = html({ tickets: [{ ticket_id: 't-2' }] });
    expect(none).not.toContain('<li');
    expect(none).not.toContain('Your tickets');
    expect(html({ tickets: [{ ticket_id: 't-3', row: '1', number: '2' }] }).match(/<li/g)).toHaveLength(1);
  });

  it('under review: a calm panel with the order number, and a button only when it is offered', () => {
    const over = { status: 'pending', under_review: true, payment_url: 'https://pay.example' } as const;
    const plain = html(over, { unpaidAfterMs: 0, onChooseSeats: () => {} });
    expect(plain).toContain('data-testid="order-under-review"');
    expect(plain).toContain('4242');
    expect(plain).not.toMatch(/spinner|continue-payment|order-unpaid|choose-other-seats|<button/);
    expect(html(over, { onDone: () => {} })).toContain('data-testid="buy-more"');
  });
});

describe('ArenaTickets.svelte', () => {
  const load = widgetSource.slice(
    widgetSource.indexOf('async function loadOrderStatus'),
    widgetSource.indexOf('async function resumeFromOtherTab'),
  );

  it('on mount: address, unfinished order, paid record, durable copy, picker', () => {
    const mount = widgetSource.slice(widgetSource.indexOf('const urlToken ='), widgetSource.indexOf('async function resolveAndLoadFromFeed'));
    const at = ['paidOrderToken(paidOrderMount) === urlToken', 'if (resumeToken) {', 'if (!normFeedToken || statusOnly) return;', 'restorePaidOrder(paidOrderMount)', 'const durableToken = restoreDurableCheckoutToken(', 'void resolveAndLoadFromFeed(normFeedToken)'].map((s) => mount.indexOf(s));
    expect(at).not.toContain(-1);
    expect([...at].sort((a, b) => a - b)).toEqual(at);
  });

  it('a new checkout clears the record; a status-only widget never writes one', () => {
    expect(widgetSource).toMatch(/function rememberCheckoutToken\(token: string\): void \{\n\s*clearPaidOrder\(paidOrderMount\);/);
    expect(load).toContain('!statusOnly && normFeedToken && ownTokens.has(token)) savePaidOrder(token, paidOrderMount, orderStatus.event?.session_id)');
    expect(widgetSource.match(/savePaidOrder\(/g)).toHaveLength(1);
    // Started here, or found stored under this widget's own scope: this tab's copy,
    // the shared copy (a return in a new tab), a closed tab's order.
    expect(widgetSource.match(/ownTokens\.add\(\w+\)/g)).toEqual([
      'ownTokens.add(token)',
      'ownTokens.add(storedToken)',
      'ownTokens.add(sharedToken)',
      'ownTokens.add(token)',
      // Paid on this very page.
      'ownTokens.add(checkoutToken)',
    ]);
  });

  it('an order paid on this very page is this widget\'s before its status is read', () => {
    expect(widgetSource).toMatch(/async function finishPayment\(\)[^\n]*\{[\s\S]{0,300}?ownTokens\.add\(checkoutToken\);\n\s*await loadOrderStatus\(checkoutToken\);/);
  });

  it('a restored order is never announced as a purchase, and a refusal drops it before any recovery', () => {
    expect(load).toMatch(/if \(restoredPaid\) \{\n\s*if \(announceOnce\(`restored:\$\{token\}`\)\) dispatchWidgetEvent\(host, ARENA_EVENTS\.ORDER_RESTORED[\s\S]*?\} else if \(announceOnce\(`paid:/);
    const refused = load.slice(load.indexOf('} catch (err) {'));
    expect(refused.indexOf('dropRestoredPaid(token)')).toBeGreaterThan(refused.indexOf('isLostAnswer(err)'));
    expect(refused.indexOf('dropRestoredPaid(token)')).toBeLessThan(refused.indexOf('postCheckoutRecover'));
  });

  it('names the event of the status answer only when the feed\'s event is not loaded, and with no page address', () => {
    expect(widgetSource).toContain('event ?? (orderStatus?.event ? { id: orderStatus.event.event_id, name: orderStatus.event.name } : null)');
    expect(widgetSource).toContain('event={orderEvent}');
  });

  it('the typed address stays in memory and belongs to one order', () => {
    expect(widgetSource).toContain("typedEmail={submittedEmail?.token === checkoutToken ? submittedEmail?.email : ''}");
    expect(widgetSource).not.toMatch(/Storage[^\n]*submittedEmail/);
  });
});
