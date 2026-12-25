/** Reading the order status again after a failed read (lib/statusRetry.ts). */

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { render } from 'svelte/server';
import widgetSource from '../ArenaTickets.svelte?raw';
import OrderStatus from '../components/OrderStatus.svelte';
import { ApiError } from '../api.js';
import type { CheckoutStatusResponse } from './checkout.js';
import { ERROR_I18N } from './errorI18n.js';
import { isLostAnswer, retryPauseMs, retryWhenVisible } from './statusRetry.js';
import { withTimeout } from './timeout.js';

/** The page as the module sees it. */
let page: EventTarget & { visibilityState: string };
function show(state: 'visible' | 'hidden'): void {
  page.visibilityState = state;
  page.dispatchEvent(new Event('visibilitychange'));
}

beforeEach(() => {
  vi.useFakeTimers();
  page = Object.assign(new EventTarget(), { visibilityState: 'visible' });
  vi.stubGlobal('document', page);
});
afterEach(() => {
  vi.useRealTimers();
  vi.unstubAllGlobals();
});

describe('which failed reads say nothing about the order', () => {
  it('network, timeout, 5xx, 408, 425 and 429 do', () => {
    expect(isLostAnswer(new TypeError('Failed to fetch'))).toBe(true);
    for (const status of [500, 502, 503, 504, 408, 425, 429]) {
      expect(isLostAnswer(new ApiError('x', { status })), String(status)).toBe(true);
    }
  });
  it('401 and 404 (and other refusals) are definite', () => {
    for (const status of [400, 401, 403, 404]) {
      expect(isLostAnswer(new ApiError('x', { status })), String(status)).toBe(false);
    }
  });
  it('a read that never answers fails after its time', async () => {
    const read = withTimeout(20_000, () => new Promise<never>(() => {})).catch((e: unknown) => e);
    await vi.advanceTimersByTimeAsync(20_000);
    expect(isLostAnswer(await read)).toBe(true);
  });
});

describe('the pauses', () => {
  it('grow to 15 s and stay there', () => {
    expect([1, 2, 3, 4, 5, 6, 50].map(retryPauseMs)).toEqual([1000, 2000, 4000, 8000, 15000, 15000, 15000]);
  });
  it('run once after the pause, and never after a cancel', () => {
    const run = vi.fn();
    retryWhenVisible(run, 1000);
    vi.advanceTimersByTime(999);
    expect(run).not.toHaveBeenCalled();
    vi.advanceTimersByTime(60_000);
    expect(run).toHaveBeenCalledTimes(1);
    retryWhenVisible(run, 1000)();
    vi.advanceTimersByTime(60_000);
    show('visible');
    vi.advanceTimersByTime(60_000);
    expect(run).toHaveBeenCalledTimes(1);
  });
  it('a hidden page asks nothing; a visible one asks at once', () => {
    const run = vi.fn();
    retryWhenVisible(run, 1000);
    show('hidden');
    vi.advanceTimersByTime(600_000);
    expect(run).not.toHaveBeenCalled();
    show('visible');
    vi.advanceTimersByTime(0);
    expect(run).toHaveBeenCalledTimes(1);
  });
});

describe('the view', () => {
  const props = { status: { status: 'pending', items: [], tickets: [] } as unknown as CheckoutStatusResponse, checking: true };

  it('says the payment is being checked, with the button only when it is offered', () => {
    const first = render(OrderStatus, { props }).body;
    expect(first).toContain(ERROR_I18N.en!.status_checking);
    expect(first).not.toContain('check-again');
    const later = render(OrderStatus, { props: { ...props, locale: 'ru', onCheckAgain: () => {} } }).body;
    expect(later).toContain(ERROR_I18N.ru!.status_checking);
    expect(later).toContain(ERROR_I18N.ru!.check_again);
  });

  it('"Start a new order" keeps the warning next to it, in every language', () => {
    expect(render(OrderStatus, { props: { ...props, onCheckAgain: () => {} } }).body).not.toContain('start-new-order');
    const labels = Object.entries(ERROR_I18N).map(([lang, w]) => {
      const html = render(OrderStatus, { props: { ...props, locale: lang, onStartNew: () => {} } }).body;
      expect(html, lang).toContain(w.status_checking);
      expect(w.start_new, lang).toBeTruthy();
      expect(html, lang).toContain(w.start_new);
      return w.start_new;
    });
    expect(new Set(labels).size).toBe(7);
  });

  it('has its words in every language, about e-mail and never about a failure', () => {
    const mail = /e-mail|correo|электронную почту|אימייל/i;
    for (const [lang, w] of Object.entries(ERROR_I18N)) {
      expect(w.status_checking, lang).toMatch(mail);
      expect(w.status_checking, lang).not.toMatch(/fail|error|ошибк|не прош|selh|chyb|fehl|échou|נכשל|שגיאה/i);
      expect(w.check_again, lang).toBeTruthy();
      if (lang !== 'en') expect(w.status_checking).not.toBe(ERROR_I18N.en!.status_checking);
    }
  });
});

// The component cannot be mounted here (Svelte's server build): the wiring is pinned in the source,
// tests/checkout-exit.e2e.ts drives it in a browser.
describe('ArenaTickets.svelte', () => {
  const src = widgetSource.replace(/\r\n/g, '\n');
  const load = src.slice(src.indexOf('async function loadOrderStatus'), src.indexOf('async function resumeFromOtherTab'));

  it('a lost answer keeps the token and the status stage', () => {
    const lost = load.slice(load.indexOf('const askLater'), load.indexOf('const read'));
    expect(lost).toContain('statusRetry = {');
    expect(lost).toContain('loadOrderStatus(token, resume, fromBank)');
    expect(lost).not.toMatch(/forgetCheckoutToken|loadError|stage =/);
    expect(load).toMatch(/if \(isLostAnswer\(err\)\) \{\n\s*askLater\(\);\n\s*return;/);
  });

  it('a lost answer of the recovery after 401 is the same, and the recovery has a time limit', () => {
    expect(load).toMatch(/withTimeout\(STATUS_READ_TIMEOUT_MS, \(\) => postCheckoutRecover\(token, resolvedApiBase\)\)/);
    expect(load).toMatch(/if \(isLostAnswer\(recoveryErr\)\) \{\n\s*askLater\(\);\n\s*return;/);
  });

  it('a new order is offered only when nobody came back from the bank or paid here', () => {
    expect(load).toContain('mayBePaid ||= fromBank;');
    expect(load).toMatch(/leave: !mayBePaid && !statusOnly && Date\.now\(\) - since >= LEAVE_UNREAD_AFTER_MS/);
    expect(src).toMatch(/async function finishPayment\(\)[\s\S]{0,200}mayBePaid = true;/);
  });

  it('401 and 404 keep their own ways', () => {
    expect(load).toContain('postCheckoutRecover(token, resolvedApiBase)');
    expect(load).toMatch(/apiErr\?\.status === 404\) \{\n\s*forgetCheckoutToken\(token\)/);
  });
});
