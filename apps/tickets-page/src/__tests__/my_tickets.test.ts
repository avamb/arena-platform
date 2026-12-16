import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import {
  mountMyTickets,
  renderMyTicketsFooter,
  seatLabel,
  takeLinkToken,
  type MyTicketsOptions,
  type MyTicketsOrder,
} from '../lib/my-tickets.ts';
import { t } from '../lib/i18n.ts';

const API = 'https://api.example';

/** A tab's sessionStorage. */
function memoryStore(): Storage {
  const m = new Map<string, string>();
  return {
    getItem: (k: string) => m.get(k) ?? null,
    setItem: (k: string, v: string) => void m.set(k, v),
    removeItem: (k: string) => void m.delete(k),
    clear: () => m.clear(),
    key: () => null,
    length: 0,
  };
}

const json = (status: number, body: unknown) => new Response(JSON.stringify(body), { status });

const order = (over: Partial<MyTicketsOrder> = {}): MyTicketsOrder => ({
  order_id: 'o1',
  order_number: 1001,
  status: 'paid',
  session_cancelled: false,
  event: { name: 'Gala', start_at: '2026-12-19T19:00:00Z', timezone: 'Asia/Jerusalem', venue_name: 'Hall' },
  tickets: [
    { ticket_id: 't1', status: 'active', sector: 'A', row: '3', number: '12', tier_name: 'VIP' },
    { ticket_id: 't2', status: 'refunded', sector: null, row: null, number: null, tier_name: 'Standard' },
  ],
  ...over,
});

const ordersAnswer = (page = 1, total = 1, orders = [order()]) =>
  json(200, { orders, pagination: { page, total_pages: total } });

let fetchMock: ReturnType<typeof vi.fn>;
let store: Storage;
let main: HTMLElement;

function mount(over: Partial<MyTicketsOptions> = {}): void {
  mountMyTickets(main, {
    apiBase: API,
    orgSlug: 'teatro',
    orgName: 'Teatro',
    config: { feed_token: 'feed1' },
    locale: 'ru',
    linkToken: null,
    store,
    origin: 'https://tickets.example',
    ...over,
  });
}

const buttonByText = (text: string) =>
  Array.from(main.querySelectorAll('button')).find((b) => b.textContent === text) as HTMLButtonElement | undefined;

const saveSession = () =>
  store.setItem('arena.mytickets.session:teatro', JSON.stringify({ session_token: 'sess', expires_at: '2099-01-01T00:00:00Z' }));

function submit(email: string): void {
  (main.querySelector('input[type="email"]') as HTMLInputElement).value = email;
  main.querySelector('form')!.dispatchEvent(new Event('submit', { cancelable: true }));
}

beforeEach(() => {
  document.head.innerHTML = '';
  document.body.innerHTML = '<main></main><footer><div class="asa-footer__in"><nav id="asa-footer-links"></nav><p id="asa-footer-text"></p></div></footer>';
  main = document.querySelector('main')!;
  store = memoryStore();
  fetchMock = vi.fn();
  vi.stubGlobal('fetch', fetchMock);
});

afterEach(() => {
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
  delete window.turnstile;
});

describe('takeLinkToken', () => {
  it('takes #t= out of the address and keeps it for this organizer only', () => {
    const history = { replaceState: vi.fn() };
    expect(takeLinkToken('teatro', 'https://x.test/teatro/my-tickets?lang=ru#t=abc', store, history)).toBe('abc');
    expect(history.replaceState).toHaveBeenCalledWith(null, '', '/teatro/my-tickets?lang=ru');
    expect(takeLinkToken('teatro', 'https://x.test/teatro/my-tickets', store, history)).toBe('abc');
    expect(takeLinkToken('other', 'https://x.test/other/my-tickets', store, history)).toBeNull();
  });

  it('falls back to ?t=', () => {
    const history = { replaceState: vi.fn() };
    expect(takeLinkToken(null, 'https://x.test/my-tickets?t=old&lang=en', store, history)).toBe('old');
    expect(history.replaceState).toHaveBeenCalledWith(null, '', '/my-tickets?lang=en');
  });
});

describe('the form', () => {
  it('names the organizer and sends the request with page_url', async () => {
    fetchMock.mockResolvedValue(json(202, { status: 'check_email' }));
    mount();
    expect(main.textContent).toContain('Билеты организатора «Teatro».');
    submit('anna@example.com');
    await vi.waitFor(() => expect(main.textContent).toContain('Ссылка работает 30 минут'));
    const [url, init] = fetchMock.mock.calls[0] as [string, RequestInit];
    expect(url).toBe(`${API}/v1/public/feeds/feed1/my-tickets/link`);
    expect(JSON.parse(init.body as string)).toEqual({
      email: 'anna@example.com',
      locale: 'ru',
      page_url: 'https://tickets.example/teatro/my-tickets',
    });
    expect(main.querySelector('form')).toBeNull();
  });

  it('uses Turnstile with action my_tickets when there is a site key', async () => {
    const render = vi.fn((_el: HTMLElement, o: Record<string, unknown>) => {
      (o.callback as (v: string) => void)('captcha-ok');
      return 'w1';
    });
    window.turnstile = { render, reset: vi.fn() };
    fetchMock.mockResolvedValue(json(202, {}));
    mount({ config: { feed_token: 'feed1', turnstile_site_key: 'key' } });
    await vi.waitFor(() => expect(render).toHaveBeenCalled());
    expect(render.mock.calls[0][1]).toMatchObject({ sitekey: 'key', action: 'my_tickets' });
    submit('anna@example.com');
    await vi.waitFor(() => expect(fetchMock).toHaveBeenCalled());
    expect(JSON.parse((fetchMock.mock.calls[0][1] as RequestInit).body as string).turnstile_token).toBe('captcha-ok');
  });

  it('on the bare page reads the config and sends no page_url', async () => {
    const render = vi.fn((_el: HTMLElement, o: Record<string, unknown>) => {
      (o.callback as (v: string) => void)('captcha-ok');
      return 'w1';
    });
    window.turnstile = { render, reset: vi.fn() };
    fetchMock
      .mockResolvedValueOnce(json(200, { turnstile_site_key: 'key' }))
      .mockResolvedValueOnce(json(202, {}));
    mount({ orgSlug: null, config: undefined });
    await vi.waitFor(() => expect(render).toHaveBeenCalled());
    expect(fetchMock.mock.calls[0][0]).toBe(`${API}/v1/public/my-tickets/config`);
    expect(render.mock.calls[0][1]).toMatchObject({ sitekey: 'key', action: 'my_tickets' });
    expect(main.textContent).toContain(t('ru').myTicketsBareIntro);
    submit('anna@example.com');
    await vi.waitFor(() => expect(main.textContent).toContain(t('ru').myTicketsSent));
    const [url, init] = fetchMock.mock.calls[1] as [string, RequestInit];
    expect(url).toBe(`${API}/v1/public/my-tickets/link`);
    expect(JSON.parse(init.body as string)).toEqual({ email: 'anna@example.com', locale: 'ru', turnstile_token: 'captcha-ok' });
  });

  it('on the bare page offers a retry when the config request fails', async () => {
    fetchMock.mockResolvedValueOnce(json(503, {})).mockResolvedValueOnce(json(200, {}));
    mount({ orgSlug: null, config: undefined });
    await vi.waitFor(() => expect(buttonByText(t('ru').errorRetry)).toBeDefined());
    expect(main.textContent).toContain(t('ru').myTicketsError);
    expect(main.querySelector('form')).toBeNull();
    buttonByText(t('ru').errorRetry)!.click();
    await vi.waitFor(() => expect(main.querySelector('form')).not.toBeNull());
  });

  it('on the bare page follows a dead link with the form', async () => {
    fetchMock.mockResolvedValueOnce(json(410, {})).mockResolvedValueOnce(json(200, {}));
    mount({ orgSlug: null, config: undefined, linkToken: 'abc' });
    buttonByText('Показать билеты')!.click();
    await vi.waitFor(() => expect(main.querySelector('form')).not.toBeNull());
    expect(main.textContent).toContain(t('ru').myTicketsLinkDead);
  });
});

describe('the link landing', () => {
  it('exchanges the token only on the button press, then lists the orders', async () => {
    fetchMock
      .mockResolvedValueOnce(json(200, { session_token: 'sess', expires_at: '2099-01-01T00:00:00Z' }))
      .mockResolvedValueOnce(ordersAnswer());
    mount({ linkToken: 'abc' });
    expect(fetchMock).not.toHaveBeenCalled();
    buttonByText('Показать билеты')!.click();
    await vi.waitFor(() => expect(main.textContent).toContain('Gala'));
    expect(JSON.parse((fetchMock.mock.calls[0][1] as RequestInit).body as string)).toEqual({ token: 'abc' });
    expect((fetchMock.mock.calls[1][1] as RequestInit).headers).toEqual({ Authorization: 'Bearer sess' });
    // 19:00 UTC is 21:00 in the event's zone.
    expect(main.textContent).toContain('21:00');
    expect(main.textContent).toContain('Заказ № 1001');
    expect(main.textContent).toContain('Сектор A, ряд 3, место 12');
    expect(main.textContent).toContain('Standard');
    expect(main.textContent).toContain('Возвращён');
    expect(main.querySelectorAll('.asa-mytickets__tickets button')).toHaveLength(1);
  });

  it('shows the form after 410', async () => {
    fetchMock.mockResolvedValue(json(410, { error: { code: 'my_tickets.link_invalid' } }));
    mount({ linkToken: 'abc' });
    buttonByText('Показать билеты')!.click();
    await vi.waitFor(() => expect(main.querySelector('form')).not.toBeNull());
    expect(main.textContent).toContain('Ссылка больше не работает');
  });
});

describe('the list', () => {
  it('lets the buyer select and pay for a product on an eligible order', async () => {
    saveSession();
    fetchMock
      .mockResolvedValueOnce(ordersAnswer(1, 1, [order({ shop_topup_available: true }), order({ order_id: 'o2' })]))
      .mockResolvedValueOnce(json(200, {
        currency: 'ILS',
        offers: [{
          product_id: 'p1', variant_id: 'v1', product_title: 'Product', variant_title: 'Small',
          price_minor: 0, max_qty: 2, max_per_product: 2,
        }],
      }))
      .mockResolvedValueOnce(json(201, { status: 'paid', payment_url: '' }));
    mount();
    await vi.waitFor(() => expect(buttonByText('Докупить товар')).toBeDefined());
    expect(Array.from(main.querySelectorAll('button')).filter((b) => b.textContent === 'Докупить товар')).toHaveLength(1);
    buttonByText('Докупить товар')!.click();
    await vi.waitFor(() => expect(buttonByText('Перейти к оплате')?.disabled).toBe(true));
    const qty = main.querySelector<HTMLInputElement>('input[type=number]')!;
    qty.value = '2';
    qty.dispatchEvent(new Event('input', { bubbles: true }));
    buttonByText('Перейти к оплате')!.click();
    await vi.waitFor(() => expect(main.textContent).toContain('Оплата получена.'));
    const [url, init] = fetchMock.mock.calls[2] as [string, RequestInit];
    expect(url).toBe(`${API}/v1/public/my-tickets/orders/o1/shop-topup`);
    expect(init.headers).toMatchObject({ Authorization: 'Bearer sess' });
    expect(JSON.parse(init.body as string)).toMatchObject({
      items: [{ variant_id: 'v1', qty: 2 }],
      expected_subtotal_minor: 0,
    });
  });

  it('loads more pages', async () => {
    saveSession();
    fetchMock
      .mockResolvedValueOnce(ordersAnswer(1, 2))
      .mockResolvedValueOnce(ordersAnswer(2, 2, [order({ order_id: 'o2', order_number: 1002 })]));
    mount();
    await vi.waitFor(() => expect(buttonByText('Показать ещё')!.hidden).toBe(false));
    buttonByText('Показать ещё')!.click();
    await vi.waitFor(() => expect(main.textContent).toContain('1002'));
    expect(main.textContent).toContain('1001');
    expect(fetchMock.mock.calls[1][0]).toBe(`${API}/v1/public/my-tickets/orders?page=2`);
    expect(buttonByText('Показать ещё')!.hidden).toBe(true);
  });

  it('downloads the PDF from the API base only, with the bearer token', async () => {
    saveSession();
    fetchMock
      .mockResolvedValueOnce(ordersAnswer())
      .mockResolvedValueOnce(new Response('%PDF', { status: 200 }));
    const createObjectURL = vi.fn(() => 'blob:x');
    Object.assign(URL, { createObjectURL, revokeObjectURL: vi.fn() });
    const click = vi.spyOn(HTMLAnchorElement.prototype, 'click').mockImplementation(() => {});
    mount();
    await vi.waitFor(() => expect(buttonByText('Скачать PDF')).toBeDefined());
    buttonByText('Скачать PDF')!.click();
    await vi.waitFor(() => expect(click).toHaveBeenCalled());
    const [url, init] = fetchMock.mock.calls[1] as [string, RequestInit];
    expect(url).toBe(`${API}/v1/public/my-tickets/orders/o1/tickets/t1/pdf`);
    expect(init.headers).toEqual({ Authorization: 'Bearer sess' });
    expect(init.redirect).toBe('error');
  });

  it('returns to the form on 401 and forgets the session', async () => {
    saveSession();
    fetchMock.mockResolvedValue(json(401, {}));
    mount();
    await vi.waitFor(() => expect(main.querySelector('form')).not.toBeNull());
    expect(store.getItem('arena.mytickets.session:teatro')).toBeNull();
  });

  it('signs out with DELETE', async () => {
    saveSession();
    fetchMock.mockResolvedValueOnce(ordersAnswer()).mockResolvedValueOnce(new Response(null, { status: 204 }));
    mount();
    await vi.waitFor(() => expect(main.textContent).toContain('Gala'));
    buttonByText('Выйти')!.click();
    expect(main.querySelector('form')).not.toBeNull();
    expect(store.getItem('arena.mytickets.session:teatro')).toBeNull();
    expect(fetchMock.mock.calls[1][0]).toBe(`${API}/v1/public/my-tickets/session`);
    expect((fetchMock.mock.calls[1][1] as RequestInit).method).toBe('DELETE');
  });
});

describe('seatLabel', () => {
  it('uses the category of a ticket without a seat', () => {
    expect(seatLabel({ ticket_id: 't', status: 'active', sector: 'GA', row: null, number: null, tier_name: 'Floor' }, t('en'))).toBe('Floor');
  });
});

describe('footer link', () => {
  it('points at the organizer page and keeps an explicit ?lang', () => {
    renderMyTicketsFooter('teatro', 'ru', '?lang=ru&promo=X');
    renderMyTicketsFooter('teatro', 'ru', '?lang=ru&promo=X');
    const links = document.querySelectorAll<HTMLAnchorElement>('a.asa-footer__mytickets');
    expect(links).toHaveLength(1);
    expect(links[0].getAttribute('href')).toBe('/teatro/my-tickets?lang=ru');
    expect(links[0].textContent).toBe('Мои билеты');
  });

  it('never carries the checkout_token of a payment return', () => {
    renderMyTicketsFooter('teatro', 'en', '?checkout_token=secret&lang=en');
    expect(document.querySelector('a.asa-footer__mytickets')!.getAttribute('href')).toBe('/teatro/my-tickets?lang=en');
  });

  it('adds no lang when there is none', () => {
    renderMyTicketsFooter('teatro', 'en', '');
    expect(document.querySelector('a.asa-footer__mytickets')!.getAttribute('href')).toBe('/teatro/my-tickets');
  });
});

describe('main.ts on /my-tickets', () => {
  it('strips the token, sets noindex and loads no widget or tracking', async () => {
    vi.resetModules();
    document.body.innerHTML = '<main id="asa-main"></main>';
    const replaceState = vi.spyOn(window.history, 'replaceState').mockImplementation(() => {});
    vi.stubGlobal('location', {
      pathname: '/my-tickets',
      search: '',
      hash: '#t=abc',
      origin: 'https://tickets.example',
      href: 'https://tickets.example/my-tickets#t=abc',
    });
    await import('../main.ts');
    expect(replaceState).toHaveBeenCalledWith(null, '', '/my-tickets');
    expect(document.querySelector('meta[name="robots"]')!.getAttribute('content')).toBe('noindex');
    expect(document.querySelector('script')).toBeNull();
    expect(document.querySelector('.asa-mytickets button')).not.toBeNull();
    expect(fetchMock).not.toHaveBeenCalled();
  });
});

describe('goods bought with the tickets', () => {
  it('shows items without "Default Title", total, status and pickup place', async () => {
    saveSession();
    fetchMock.mockResolvedValueOnce(
      ordersAnswer(1, 1, [
        order({
          goods: [
            { status: 'paid', total: 1500, currency: 'EUR', pickup_location: 'Desk 2', items: [{ title: 'Badge', qty: 2, total: 1500 }] },
          ],
        }),
      ]),
    );
    mount();
    await vi.waitFor(() => expect(main.querySelector('.asa-mytickets__goods')).not.toBeNull());
    const text = main.querySelector('.asa-mytickets__goods')!.textContent ?? '';
    const s = t('ru');
    expect(text).toContain('Badge × 2');
    expect(text).toContain(s.myTicketsGoodsPaid);
    expect(text).toContain(s.myTicketsGoodsPickup.replace('{place}', 'Desk 2'));
    expect(text).toMatch(/15[,.]00/);
  });
});
