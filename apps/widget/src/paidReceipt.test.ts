// @vitest-environment jsdom
import { afterEach, beforeEach, expect, it, vi } from 'vitest';
vi.mock('svelte', async () => await import('../node_modules/svelte/src/index-client.js'));
import './ArenaTickets.svelte';
import { paidReceipt } from './lib/paidReceipt.js';
import { checkoutTokenKey, clearCheckoutToken, restoreCheckoutToken, saveCheckoutToken } from './lib/store.js';
import { emptyBuyerDraft } from './lib/checkout.js';
vi.mock('./lib/checkout.js', async importOriginal => {
  const lib = await importOriginal<typeof import('./lib/checkout.js')>();
  return { ...lib, emptyBuyerDraft: vi.fn(lib.emptyBuyerDraft) };
});

const paid = {
  status: 'paid', order_number: 712, ticket_email_masked: 'a•••@example.com',
  tickets: [{ ticket_id: 'ticket', pdf_url: '/ticket.pdf' }],
};
const sale = vi.fn();
const restored = vi.fn();
const status = vi.fn(async () => Response.json(paid));
let navigation = 'reload';

beforeEach(() => {
  navigation = 'reload';
  vi.stubGlobal('performance', { getEntriesByType: () => [{ type: navigation }], now: () => Date.now() });
  vi.stubGlobal('fetch', vi.fn(async (url: string) => {
    if (url.split('?')[0]?.endsWith('/checkout/order')) return status();
    return Response.json({ event: { id: 'show', name: 'Festival', sessions: [
      { id: 'date', start_at: '2035-09-10T18:00:00Z', tiers: [
        { id: 'ga', name: 'Balcony', price_amount: 500, currency: 'EUR', available: 10 },
      ] },
    ] } });
  }));
});
afterEach(() => {
  vi.useRealTimers();
  vi.restoreAllMocks();
  status.mockReset();
  history.replaceState(null, '', '/');
  document.body.replaceChildren();
  sessionStorage.clear();
  localStorage.clear();
  vi.unstubAllGlobals();
  vi.clearAllMocks();
});

function open(event = 'show') {
  const widget = document.createElement('arena-tickets');
  widget.setAttribute('feed-token', 'feed');
  widget.setAttribute('event-id', event);
  widget.addEventListener('arena:order_paid', sale);
  widget.addEventListener('arena:receipt_restored', restored);
  document.body.replaceChildren(widget);
  return widget;
}

async function picker(widget: HTMLElement) {
  await vi.waitFor(() => expect(widget.shadowRoot?.textContent).toContain('Balcony'));
  expect(widget.shadowRoot?.querySelector('.status-paid')).toBeNull();
}

it('confirms payment, restores only the receipt on reload, and leaves it on Buy more', async () => {
  sessionStorage.setItem(checkoutTokenKey('show'), 'order');
  const first = open();
  await vi.waitFor(() => expect(first.shadowRoot?.querySelector('.status-paid')).toBeTruthy());
  expect(sessionStorage.getItem(checkoutTokenKey('show'))).toBeNull();
  expect(JSON.stringify(sessionStorage)).not.toContain('@');
  expect(JSON.stringify(localStorage)).not.toContain('order');
  const again = open();
  await vi.waitFor(() => expect(again.shadowRoot?.querySelector('.status-paid')).toBeTruthy());
  const root = again.shadowRoot!;
  expect(root.querySelector('[data-testid=order-ref]')?.textContent).toBe('712');
  expect(root.querySelector('a[href$="ticket.pdf"]')).toBeTruthy();
  expect(root.querySelector('[data-testid=tickets-sent]')?.textContent).toContain('Tickets sent to a•••@example.com');
  expect(sale).toHaveBeenCalledTimes(1);
  expect(restored).toHaveBeenCalledTimes(1);
  root.querySelector<HTMLButtonElement>('[data-testid=buy-more]')!.click();
  await picker(open());
});

it('keeps the return URL usable on reload when writes fail', async () => {
  vi.spyOn(Storage.prototype, 'setItem').mockImplementation(() => { throw new Error('blocked'); });
  history.replaceState(null, '', '/?checkout_token=order');
  const first = open();
  await vi.waitFor(() => expect(first.shadowRoot?.querySelector('.status-paid')).toBeTruthy());
  expect(location.search).toBe('?checkout_token=order');
  const again = open();
  await vi.waitFor(() => expect(again.shadowRoot?.querySelector('.status-paid')).toBeTruthy());
});

it('drops the fallback URL on Buy more when writes silently fail', async () => {
  vi.spyOn(Storage.prototype, 'setItem').mockImplementation(() => {});
  history.replaceState(null, '', '/?lang=en&checkout_token=order');
  const first = open();
  await vi.waitFor(() => expect(first.shadowRoot?.querySelector('.status-paid')).toBeTruthy());
  expect(location.search).toContain('checkout_token');
  first.shadowRoot!.querySelector<HTMLButtonElement>('[data-testid=buy-more]')!.click();
  expect(location.search).toBe('?lang=en');
  await picker(open());
});

it('tolerates a throwing sessionStorage getter', () => {
  vi.spyOn(window, 'sessionStorage', 'get').mockImplementation(() => { throw new Error('blocked'); });
  saveCheckoutToken('order');
  expect(restoreCheckoutToken()).toBeNull();
  clearCheckoutToken();
});

it('uses the mask when the draft belongs to another checkout', async () => {
  vi.mocked(emptyBuyerDraft).mockReturnValueOnce({ ...emptyBuyerDraft(), email: 'other@example.com' });
  history.replaceState(null, '', '/?checkout_token=order');
  const widget = open();
  await vi.waitFor(() => expect(widget.shadowRoot?.querySelector('[data-testid=tickets-sent]')?.textContent).toContain(paid.ticket_email_masked));
});

it('recognizes the same bank link on another visit in this tab', async () => {
  navigation = 'navigate';
  paidReceipt('feed', 'show', '').save('order');
  history.replaceState(null, '', '/?checkout_token=order');
  open();
  await vi.waitFor(() => expect(restored).toHaveBeenCalledOnce());
  expect(sale).not.toHaveBeenCalled();
});

it('counts at most four background reads even when the PDF arrives first', async () => {
  vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] });
  status.mockImplementation(async () => Response.json({
    ...paid, tickets: status.mock.calls.length === 1 ? [] : paid.tickets, ticket_email_masked: undefined,
  }));
  history.replaceState(null, '', '/?checkout_token=order');
  const widget = open();
  await vi.advanceTimersByTimeAsync(40000);
  expect(widget.shadowRoot?.querySelector('a[href$="ticket.pdf"]')).toBeTruthy();
  expect(status).toHaveBeenCalledTimes(5);
});

it('isolates feed, date and unscoped page paths', () => {
  paidReceipt('feed', 'show', 'day').save('order');
  expect(paidReceipt('other', 'show', 'day').restore()).toBeNull();
  expect(paidReceipt('feed', 'show', 'night').restore()).toBeNull();
  paidReceipt('feed', '', '').save('order');
  history.replaceState(null, '', '/next');
  expect(paidReceipt('feed', '', '').restore()).toBeNull();
});

it('uses a bank return first and removes only its token after payment', async () => {
  history.replaceState(null, '', '/?session=day&checkout_token=order');
  paidReceipt('feed', 'show', '').save('older');
  const first = open();
  await vi.waitFor(() => expect(first.shadowRoot?.querySelector('.status-paid')).toBeTruthy());
  expect(location.search).toBe('?session=day');
  expect(sale).toHaveBeenCalledTimes(1);
  expect(paidReceipt('feed', 'show', '').restore()).toBe('order');
});

it('waits for the ticket letter without another purchase event', async () => {
  sessionStorage.setItem(checkoutTokenKey('show'), 'order');
  status.mockResolvedValueOnce(Response.json({ ...paid, tickets: [], ticket_email_masked: undefined }));
  const widget = open();
  await vi.waitFor(() => expect(widget.shadowRoot?.querySelector('[data-testid=tickets-sent]')).toBeTruthy(), { timeout: 3500 });
  expect(sale).toHaveBeenCalledTimes(1);
});

it('keeps a normal visit and another event on the picker', async () => {
  paidReceipt('feed', 'show', '').save('order');
  await picker(open('another'));
  navigation = 'navigate';
  await picker(open());
  expect(status).not.toHaveBeenCalled();
});

it.each(['refunded', '404'])('drops a %s receipt', async result => {
  const receipt = paidReceipt('feed', 'show', '');
  receipt.save('order');
  status.mockResolvedValueOnce(result === '404' ? new Response(null, { status: 404 }) : Response.json({ status: result }));
  await picker(open());
  expect(receipt.restore()).toBeNull();
});

it.each(['network', '503'])('retries %s on Back without replaying the sale', async failure => {
  navigation = 'back_forward';
  paidReceipt('feed', 'show', '').save('order');
  if (failure === 'network') status.mockRejectedValueOnce(new TypeError('offline'));
  else status.mockResolvedValueOnce(new Response(null, { status: 503 }));
  const widget = open();
  await vi.waitFor(() => expect(widget.shadowRoot?.querySelector('.status-paid')).toBeTruthy(), { timeout: 3500 });
  expect(status).toHaveBeenCalledTimes(2);
  expect(sale).not.toHaveBeenCalled();
});
