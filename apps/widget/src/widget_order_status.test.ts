/**
 * Guards the three defects the first production purchases exposed on the
 * paid-order panel (2026-09-20).
 *
 * The widget's suites assert on pure functions and on the component SOURCE
 * (imported with `?raw`) rather than rendering Svelte — these follow that
 * idiom, plus a real assertion over the i18n table.
 */

import { describe, it, expect } from 'vitest';
import { render } from 'svelte/server';
import OrderStatus from './components/OrderStatus.svelte';
import orderStatusSource from './components/OrderStatus.svelte?raw';
import widgetSource from './ArenaTickets.svelte?raw';
import { CHECKOUT_I18N, SUPPORTED_LOCALES } from './lib/checkout.js';

describe('paid order panel', () => {
  it('shows the in-memory address only when the server confirms sending', () => {
    const show = (ticket_email_masked?: string) => render(OrderStatus, {
      props: {
        buyerEmail: 'alice@example.com',
        status: {
          status: 'paid', checkout_token: 'order', checkout_session_id: 'session',
          items: [], tickets: [{ ticket_id: 'ticket' }], ticket_email_masked,
        },
      },
    }).body;
    expect(show('a•••@example.com')).toContain('alice@example.com');
    expect(show()).not.toContain('alice@example.com');
    for (const locale of SUPPORTED_LOCALES) expect(CHECKOUT_I18N[locale].tickets_sent).toBeTruthy();
  });

  // The API returns pdf_url as a root-relative path. Resolved against the
  // PAGE origin it hit the hosted page's own router, which answered "event
  // not found" — so the buyer's download silently went nowhere.
  it('resolves the PDF link against the API, not the page', () => {
    expect(orderStatusSource).toContain('href={pdfHref(ticket.pdf_url)}');
    expect(orderStatusSource).not.toContain('href={ticket.pdf_url}');
    // …and the widget has to hand the component the base to resolve with.
    expect(widgetSource).toContain('apiBase={resolvedApiBase}');
  });

  // A general-admission ticket has no seat, and the label used to fall back
  // to the ticket UUID — an internal identifier no buyer should ever see.
  it('never falls back to the ticket UUID for a seatless ticket', () => {
    expect(orderStatusSource).not.toContain("|| ticket.ticket_id");
    expect(orderStatusSource).toContain('{#if seatLabel(ticket)}');
  });

  // The panel was a dead end: the widget stays mounted on it, so a buyer
  // could not start a second purchase for the same event without reloading.
  it('offers a way back to the picker, and only once the order is paid', () => {
    expect(orderStatusSource).toContain('data-testid="buy-more"');
    expect(orderStatusSource).toContain('{t.buy_more}');
    expect(widgetSource).toContain("onDone={!statusOnly && orderStatus.status === 'paid' ? handleDone : undefined}");
    // Leaving the panel must also refresh what is on sale, or the picker
    // would still offer the places this buyer has just bought.
    expect(widgetSource).toContain('function handleDone');
    expect(widgetSource).toMatch(/function handleDone[\s\S]*resolveAndLoadFromFeed/);
  });

  it('localizes that action in every supported locale', () => {
    for (const locale of SUPPORTED_LOCALES) {
      const label = CHECKOUT_I18N[locale]?.buy_more;
      expect(label, `buy_more missing for ${locale}`).toBeTruthy();
      if (locale !== 'en') {
        // An untranslated copy of the English string is the usual way a new
        // key ships half-done.
        expect(label, `buy_more not translated for ${locale}`).not.toBe(CHECKOUT_I18N.en.buy_more);
      }
    }
  });
});

// The seats of an ended hold are not taken again: the expired order needs a way
// back to the picker, and a recovered one a way on and a way out.
describe('expired order after "Reclaim seats"', () => {
  it('a final refusal (409, 400) offers the picker with fresh availability instead of the same button', () => {
    expect(widgetSource).toContain('recoverRefused = refused?.status === 409 || refused?.status === 400');
    expect(widgetSource).toContain('onChooseAgain={!statusOnly && recoverRefused ? chooseAgainAfterExpiry : undefined}');
    expect(widgetSource).toMatch(/function chooseAgainAfterExpiry[\s\S]*?handleRetry\(\)[\s\S]*?resolveAndLoadFromFeed/);
    expect(orderStatusSource).toMatch(/\{#if onChooseAgain\}[\s\S]*?data-testid="choose-seats-again"[\s\S]*?\{:else if onRecover\}/);
  });

  it('says "seats" only when the refusal was about numbered seats', () => {
    expect(widgetSource).toContain("all.filter((c) => !c.seat_key.startsWith('ga|'))");
    expect(widgetSource).toContain("recoverSeats = refused?.code === 'reservation.seats_conflict' && (conflicts.length > 0 || all.length === 0)");
    expect(widgetSource).toContain('chooseSeats={recoverSeats}');
    expect(orderStatusSource).toContain('{chooseSeats ? t.recover_choose_again : t.recover_choose_tickets}');
  });

  it('a recovered order shows "continue / cancel" at once', () => {
    const recover = widgetSource.slice(widgetSource.indexOf('async function handleRecover'), widgetSource.indexOf('function chooseAgainAfterExpiry'));
    expect(recover).toMatch(/orderUnpaidAfterMs = 0;[\s\S]*getCheckoutStatus/);
  });

  it('localizes the new words in every supported locale', () => {
    for (const key of ['recover_seats_gone', 'recover_choose_again', 'recover_choose_tickets'] as const) {
      for (const locale of SUPPORTED_LOCALES) {
        const label = CHECKOUT_I18N[locale]?.[key];
        expect(label, `${key} missing for ${locale}`).toBeTruthy();
        if (locale !== 'en') expect(label, `${key} not translated for ${locale}`).not.toBe(CHECKOUT_I18N.en[key]);
      }
    }
  });
});

// A pending order seen after Back, a restored tab or a return without payment
// was an endless "Processing your order…" spinner with no way on or out.
describe('pending order that is not paid yet', () => {
  it('offers "Continue payment" and "Cancel and choose seats", without a spinner', () => {
    expect(orderStatusSource).toContain('data-testid="order-unpaid"');
    expect(orderStatusSource).toContain('{t.unpaid_continue}');
    expect(orderStatusSource).toContain('data-testid="choose-other-seats"');
    const unpaid = orderStatusSource.slice(
      orderStatusSource.indexOf('data-testid="order-unpaid"'),
      orderStatusSource.indexOf("{:else if status.status === 'pending'}"),
    );
    expect(unpaid).not.toContain('spinner');
  });

  it('without a payment page never promises to continue, and offers the tickets again', () => {
    expect(orderStatusSource).toContain('{paymentUrl ? t.unpaid_note : t.unpaid_note_ended}');
    expect(orderStatusSource).toContain('{paymentUrl ? t.unpaid_choose_seats : t.recover_choose_tickets}');
  });

  it('never on a status-only widget, and the pending status keeps being asked', () => {
    expect(widgetSource).toContain('unpaidAfterMs={statusOnly ? null : orderUnpaidAfterMs}');
    expect(widgetSource).toContain('onChooseSeats={statusOnly ? undefined : leaveUnpaidOrder}');
    expect(widgetSource).toMatch(/function leaveUnpaidOrder[\s\S]*?cancelUnpaidOrder\(leaving, resolvedApiBase, hold !== null\)/);
    expect(widgetSource).toContain('PENDING_POLL_MS');
  });

  it('a token from a closed tab is resumed only while the order is pending', () => {
    expect(widgetSource).toMatch(/function resumeFromOtherTab[\s\S]*s\.status === 'pending'[\s\S]*=== 404 \? 'drop' : 'keep'[\s\S]*clearDurableCheckoutToken\(normFeedToken, tokenScope, undefined, token\)/);
  });

  it('the shared copy is cleared only when it holds the order being forgotten', () => {
    expect(widgetSource).toMatch(/function forgetCheckoutToken\(owner: string \| null\): void \{[\s\S]*?if \(owner\) clearDurableCheckoutToken\(normFeedToken, tokenScope, undefined, owner\)/);
    // Every caller names its order.
    expect(widgetSource).not.toContain('forgetCheckoutToken()');
    expect(widgetSource).not.toMatch(/clearDurableCheckoutToken\(normFeedToken, tokenScope\)/);
  });

  it('a cancel goes back to the picker only on "cancelled", from the unpaid view and from the payment screen', () => {
    expect(widgetSource).toMatch(/function leaveUnpaidOrder[\s\S]*?cancelUnpaidOrder\(leaving, resolvedApiBase, hold !== null\)/);
    expect(widgetSource).toContain('orderActionError = cancelRefusedText(answer);');
    expect(widgetSource).toContain("if (answer === 'in_progress') return t.unpaid_payment_open;");
    expect(widgetSource).toContain('return `${s.status_checking} ${s.try_later}`;');
    // The payment screen's Back: one strict path, with and without a hold.
    const cart = widgetSource.slice(widgetSource.indexOf('function backToCart'), widgetSource.indexOf('function leavePayment'));
    expect(cart).toContain('leavePayment(leaving, !!holdView.holdToken, backToPicker)');
    expect(cart).not.toContain('cancelOrderOnLeave');
    const leave = widgetSource.slice(widgetSource.indexOf('function leavePayment'), widgetSource.indexOf('function restartPayment'));
    expect(leave).toContain('leavePaymentScreen(leaving, resolvedApiBase, keepHold, () => checkoutToken === leaving');
    expect(leave).toMatch(/status: \(\) => \{[\s\S]*?void finishPayment\(\)/);
    expect(leave).toContain('paymentBackError = cancelRefusedText(answer);');
    expect(widgetSource).toContain('data-testid="payment-back-error"');
    // Back to the contacts with a hold: the token is dropped only after "cancelled".
    const contacts = widgetSource.slice(
      widgetSource.indexOf('function backToContacts'),
      widgetSource.indexOf('function backToCart'),
    );
    expect(contacts).not.toContain('postCheckoutCancel');
    const beforeCall = contacts.slice(0, contacts.indexOf('leavePayment(leaving, true, () => {'));
    expect(contacts).toContain('leavePayment(leaving, true, () => {');
    expect(beforeCall).not.toContain('forgetCheckoutToken(');
    expect(beforeCall).not.toContain('checkoutToken = null');
    expect(contacts).toMatch(/leavePayment\(leaving, true, \(\) => \{[\s\S]*?forgetCheckoutToken\(leaving\)[\s\S]*?cartSheetOpen = true/);
    expect(widgetSource).toContain('announceOnce(`paid:${token}`)');
  });

  it('localizes the new words in every supported locale', () => {
    for (const key of ['unpaid_title', 'unpaid_note', 'unpaid_note_ended', 'unpaid_continue', 'unpaid_choose_seats', 'unpaid_payment_open'] as const) {
      for (const locale of SUPPORTED_LOCALES) {
        const label = CHECKOUT_I18N[locale]?.[key];
        expect(label, `${key} missing for ${locale}`).toBeTruthy();
        if (locale !== 'en') expect(label, `${key} not translated for ${locale}`).not.toBe(CHECKOUT_I18N.en[key]);
      }
    }
  });
});
