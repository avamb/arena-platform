import type { PageLocale } from './locale.ts';
import { t, type PageStrings } from './i18n.ts';
import { loadTurnstile } from './contact.ts';
import { intlLocale } from './render.ts';
import type { HostedPageMyTickets } from './api.ts';

/**
 * my-tickets.ts — "My tickets by link" (spec 62 §7).
 *
 * Three screens: the e-mail form (the API answers 202 whatever the address),
 * the landing from the e-mailed link (only a button press spends the one-time
 * token, never the page itself: mail scanners open links) and the orders of
 * the session. Personal page: no tracking, no widget.
 *
 * The link token and the session live in the tab's sessionStorage, per
 * organization. Both go only to `apiBase`: the PDF address is built here and
 * the `pdf_url` of the answer is never followed.
 */

export interface MyTicketsSession {
  session_token: string;
  expires_at: string;
}

export interface MyTicketsTicket {
  ticket_id: string;
  status: string;
  sector: string | null;
  row: string | null;
  number: string | null;
  tier_name: string | null;
}

/** A paid product order bought for the tickets. */
export interface MyTicketsGoods {
  status: string;
  total: number;
  currency: string;
  pickup_location?: string;
  items: { title: string; qty: number; total: number }[];
}

export interface MyTicketsOrder {
  order_id: string;
  order_number: number;
  status: string;
  session_cancelled: boolean;
  shop_topup_available?: boolean;
  event: { name: string; start_at: string; timezone?: string | null; venue_name?: string | null };
  tickets: MyTicketsTicket[];
  goods?: MyTicketsGoods[];
}

interface OrdersAnswer {
  orders: MyTicketsOrder[];
  pagination: { page: number; total_pages: number };
}

interface TopUpOffer {
  product_id: string;
  variant_id: string;
  product_title: string;
  variant_title: string;
  price_minor: number;
  max_qty: number;
  max_per_product: number;
}

interface TopUpCatalog {
  currency: string;
  age_gate_min_age?: number;
  offers: TopUpOffer[];
}

interface TopUpPayment {
  status: string;
  payment_url?: string;
}

export function takeTopUpReturnToken(href: string, history: Pick<History, 'replaceState'>): string | null {
  const url = new URL(href);
  const token = url.searchParams.get('checkout_token');
  if (!token) return null;
  url.searchParams.delete('checkout_token');
  safe(() => history.replaceState(null, '', url.pathname + url.search + url.hash), undefined);
  return /^[a-f0-9]{64}$/.test(token) ? token : null;
}

const linkKey = (orgSlug: string | null) => `arena.mytickets.link:${(orgSlug ?? '').toLowerCase()}`;
const sessionKey = (orgSlug: string | null) => `arena.mytickets.session:${(orgSlug ?? '').toLowerCase()}`;

function safe<T>(fn: () => T, fallback: T): T {
  try {
    return fn();
  } catch {
    return fallback;
  }
}

/**
 * Takes the one-time token out of the address (`#t=`, `?t=` of older e-mails)
 * at once and keeps it for the button. Without one in the address, returns the
 * token kept earlier in this tab.
 */
export function takeLinkToken(
  orgSlug: string | null,
  href: string,
  store: Storage | null,
  history: Pick<History, 'replaceState'> | null,
): string | null {
  const url = new URL(href);
  const frag = new URLSearchParams(url.hash.replace(/^#/, ''));
  const fromHash = frag.get('t');
  const token = fromHash || url.searchParams.get('t');
  if (!token) return safe(() => store?.getItem(linkKey(orgSlug)) ?? null, null);
  safe(() => store?.setItem(linkKey(orgSlug), token), undefined);
  url.searchParams.delete('t');
  frag.delete('t');
  const hash = fromHash ? (frag.toString() ? '#' + frag.toString() : '') : url.hash;
  safe(() => history?.replaceState(null, '', url.pathname + url.search + hash), undefined);
  return token;
}

function readSession(orgSlug: string | null, store: Storage | null): MyTicketsSession | null {
  const s = safe(() => JSON.parse(store?.getItem(sessionKey(orgSlug)) ?? 'null') as MyTicketsSession | null, null);
  if (!s?.session_token) return null;
  if (Date.parse(s.expires_at) <= Date.now()) {
    safe(() => store?.removeItem(sessionKey(orgSlug)), undefined);
    return null;
  }
  return s;
}

/** "Мои билеты" in the footer of the organizer, event and series pages. An
 * explicit `?lang=` of the current address travels with the link. */
export function renderMyTicketsFooter(orgSlug: string, locale: PageLocale, search: string): void {
  document.querySelector('.asa-footer__mytickets')?.remove();
  const nav = document.getElementById('asa-footer-links');
  if (!nav || !orgSlug) return;
  const lang = new URLSearchParams(search).get('lang');
  const a = document.createElement('a');
  a.className = 'asa-footer__mytickets';
  a.href = `/${encodeURIComponent(orgSlug)}/my-tickets${lang ? `?lang=${encodeURIComponent(lang)}` : ''}`;
  a.textContent = t(locale).myTicketsTitle;
  nav.prepend(a);
}

export function setNoIndex(): void {
  let meta = document.querySelector('meta[name="robots"]');
  if (!meta) {
    meta = document.createElement('meta');
    meta.setAttribute('name', 'robots');
    document.head.appendChild(meta);
  }
  meta.setAttribute('content', 'noindex');
}

export function formatWhen(iso: string, timezone: string | null | undefined, locale: PageLocale): string {
  const options: Intl.DateTimeFormatOptions = {
    weekday: 'long',
    day: 'numeric',
    month: 'long',
    year: 'numeric',
    hour: '2-digit',
    minute: '2-digit',
    hourCycle: 'h23',
  };
  try {
    return new Intl.DateTimeFormat(intlLocale(locale), { ...options, timeZone: timezone ?? undefined }).format(new Date(iso));
  } catch {
    return iso;
  }
}

/** Sector, row and seat of a seated ticket, else its category. */
export function seatLabel(ticket: MyTicketsTicket, s: PageStrings): string {
  const parts: string[] = [];
  const add = (template: string, value: string | null) => {
    if (value) parts.push(template.replace('{v}', () => value));
  };
  add(s.myTicketsSector, ticket.sector);
  add(s.myTicketsRow, ticket.row);
  add(s.myTicketsSeat, ticket.number);
  // A general-admission ticket may carry a sector alone: the category says more.
  if (!ticket.row && !ticket.number && ticket.tier_name) return ticket.tier_name;
  const text = parts.join(', ');
  return text ? text.charAt(0).toUpperCase() + text.slice(1) : s.myTicketsTicket;
}

export interface MyTicketsOptions {
  apiBase: string;
  /** Null on the bare /my-tickets page. */
  orgSlug: string | null;
  orgName?: string;
  /** From the organization's page answer; absent = no link can be requested. */
  config?: HostedPageMyTickets | null;
  locale: PageLocale;
  /** The token takeLinkToken returned. */
  linkToken: string | null;
  topUpReturnToken?: string | null;
  store: Storage | null;
  /** The page's origin, for page_url. */
  origin: string;
}

function el<K extends keyof HTMLElementTagNameMap>(tag: K, className = '', text = ''): HTMLElementTagNameMap[K] {
  const node = document.createElement(tag);
  if (className) node.className = className;
  if (text) node.textContent = text;
  return node;
}

function button(label: string, onClick?: () => void, className = 'asa-button'): HTMLButtonElement {
  const b = el('button', className, label);
  b.type = onClick ? 'button' : 'submit';
  if (onClick) b.addEventListener('click', onClick);
  return b;
}

export function mountMyTickets(container: HTMLElement, opts: MyTicketsOptions): void {
  const s = t(opts.locale);
  const base = opts.apiBase.replace(/\/$/, '');
  let linkToken = opts.linkToken;
  let session = readSession(opts.orgSlug, opts.store);
  let topUpReturnToken = opts.topUpReturnToken;
  /** Bumped on every screen change, so a late answer is dropped. */
  let generation = 0;

  const root = el('section', 'asa-mytickets');
  root.appendChild(el('h1', '', s.myTicketsTitle));
  const body = el('div');
  body.setAttribute('aria-live', 'polite');
  root.appendChild(body);
  container.replaceChildren(root);

  const api = (path: string, init: RequestInit = {}, token?: string): Promise<Response> =>
    fetch(`${base}${path}`, {
      ...init,
      // The credential never follows a redirect to another host.
      redirect: 'error',
      cache: 'no-store',
      headers: {
        ...(init.body ? { 'Content-Type': 'application/json' } : {}),
        ...(token ? { Authorization: `Bearer ${token}` } : {}),
      },
    });

  const errorCode = async (res: Response): Promise<string> => {
    try {
      return ((await res.json()) as { error?: { code?: string } }).error?.code ?? '';
    } catch {
      return '';
    }
  };

  const failureText = (status: number) => (status === 429 ? s.myTicketsRate : s.myTicketsError);

  function dropSession(): void {
    session = null;
    safe(() => opts.store?.removeItem(sessionKey(opts.orgSlug)), undefined);
  }

  function statusLine(message: string): HTMLParagraphElement {
    const status = el('p', 'asa-mytickets__status', message);
    status.setAttribute('role', 'status');
    return status;
  }

  function showForm(message = ''): void {
    const mine = ++generation;
    const status = statusLine(message);
    const orgSlug = opts.orgSlug;
    if (orgSlug === null) {
      void showBareForm(status, mine);
      return;
    }
    const config = opts.config;
    if (!config?.feed_token) {
      body.replaceChildren(status, el('p', '', s.myTicketsUnavailable));
      return;
    }
    renderForm(status, {
      intro: s.myTicketsIntro.replace('{name}', () => opts.orgName ?? orgSlug),
      path: `/v1/public/feeds/${encodeURIComponent(config.feed_token)}/my-tickets/link`,
      siteKey: config.turnstile_site_key,
      pageUrl: `${opts.origin}/${encodeURIComponent(orgSlug)}/my-tickets`,
    });
  }

  /** Without an organizer the API says itself whether a captcha is needed. */
  async function showBareForm(status: HTMLParagraphElement, mine: number): Promise<void> {
    body.replaceChildren(status, el('p', '', s.myTicketsLoading));
    let config: { turnstile_site_key?: string };
    try {
      const res = await api('/v1/public/my-tickets/config');
      if (!res.ok) throw new Error(`status ${res.status}`);
      config = (await res.json()) as { turnstile_site_key?: string };
    } catch {
      if (mine !== generation) return;
      const retry = button(s.errorRetry, () => {
        void showBareForm(status, mine);
      });
      body.replaceChildren(status, el('p', '', s.myTicketsError), retry);
      return;
    }
    if (mine !== generation) return;
    renderForm(status, {
      intro: s.myTicketsBareIntro,
      path: '/v1/public/my-tickets/link',
      siteKey: config.turnstile_site_key,
    });
  }

  function renderForm(
    status: HTMLParagraphElement,
    target: { intro: string; path: string; siteKey?: string; pageUrl?: string },
  ): void {
    const intro = el('p', '', target.intro);
    const form = el('form', 'asa-mytickets__form');
    form.noValidate = true;
    const field = el('div', 'asa-contact__field');
    const label = el('label', '', s.contactEmail);
    label.htmlFor = 'asa-mytickets-email';
    const email = el('input');
    email.type = 'email';
    email.id = 'asa-mytickets-email';
    email.name = 'email';
    email.autocomplete = 'email';
    email.maxLength = 254;
    email.setAttribute('dir', 'ltr');
    field.append(label, email);
    const captcha = el('div', 'asa-mytickets__captcha');
    const send = button(s.myTicketsSubmit);
    form.append(field, captcha, send);
    body.replaceChildren(status, intro, form);

    const siteKey = (target.siteKey ?? '').trim();
    let captchaToken = '';
    let widgetId: string | undefined;
    if (siteKey) {
      void loadTurnstile().then((ts) => {
        if (!ts || !form.isConnected) return;
        widgetId = ts.render(captcha, {
          sitekey: siteKey,
          action: 'my_tickets',
          language: opts.locale,
          callback: (v: string) => {
            captchaToken = v;
          },
          'expired-callback': () => {
            captchaToken = '';
          },
          'error-callback': () => {
            captchaToken = '';
          },
        });
      });
    }

    form.addEventListener('submit', (e) => {
      e.preventDefault();
      const address = email.value.trim();
      if (!/^[^\s@<>"]+@[^\s@<>"]+\.[^\s@<>"]+$/.test(address)) {
        status.textContent = s.myTicketsInvalidEmail;
        email.focus();
        return;
      }
      if (siteKey && !captchaToken) {
        status.textContent = s.myTicketsCaptchaWait;
        return;
      }
      send.disabled = true;
      status.textContent = s.contactSending;
      void (async () => {
        let message: string;
        try {
          const res = await api(target.path, {
            method: 'POST',
            body: JSON.stringify({
              email: address,
              locale: opts.locale,
              ...(target.pageUrl ? { page_url: target.pageUrl } : {}),
              ...(siteKey ? { turnstile_token: captchaToken } : {}),
            }),
          });
          if (res.status === 202) {
            intro.remove();
            form.remove();
            status.textContent = s.myTicketsSent;
            return;
          }
          const code = await errorCode(res);
          if (code === 'my_tickets.invalid_email') message = s.myTicketsInvalidEmail;
          else if (code === 'my_tickets.captcha_failed') message = s.myTicketsCaptchaWait;
          else message = failureText(res.status);
        } catch {
          message = s.myTicketsError;
        }
        status.textContent = message;
        send.disabled = false;
        // A Turnstile token is good for one request.
        captchaToken = '';
        if (widgetId && window.turnstile) window.turnstile.reset(widgetId);
      })();
    });
  }

  function showLanding(): void {
    generation++;
    const status = el('p', 'asa-mytickets__status');
    status.setAttribute('role', 'status');
    const open = button(s.myTicketsShow, () => {
      open.disabled = true;
      status.textContent = '';
      void (async () => {
        try {
          const res = await api('/v1/public/my-tickets/session', {
            method: 'POST',
            body: JSON.stringify({ token: linkToken }),
          });
          if (res.ok) {
            session = (await res.json()) as MyTicketsSession;
            forgetLink();
            safe(() => opts.store?.setItem(sessionKey(opts.orgSlug), JSON.stringify(session)), undefined);
            showOrders();
            return;
          }
          if (res.status === 410) {
            forgetLink();
            showForm(s.myTicketsLinkDead);
            return;
          }
          status.textContent = failureText(res.status);
        } catch {
          // The call may not have reached the API: the token is kept.
          status.textContent = s.myTicketsError;
        }
        open.disabled = false;
      })();
    });
    body.replaceChildren(el('p', '', s.myTicketsLandingIntro), open, status);
  }

  function forgetLink(): void {
    linkToken = null;
    safe(() => opts.store?.removeItem(linkKey(opts.orgSlug)), undefined);
  }

  function sessionEnded(): void {
    dropSession();
    showForm(s.myTicketsSessionEnded);
  }

  function showOrders(): void {
    const mine = ++generation;
    const list = el('div', 'asa-mytickets__orders');
    const status = el('p', 'asa-mytickets__status', s.myTicketsLoading);
    status.setAttribute('role', 'status');
    let next = 1;
    const more = button(s.myTicketsMore, () => void load(), 'asa-button asa-mytickets__more');
    more.hidden = true;
    const logout = button(
      s.myTicketsLogout,
      () => {
        const token = session?.session_token;
        dropSession();
        showForm();
        // A failure is harmless: the session ends by itself.
        if (token) void api('/v1/public/my-tickets/session', { method: 'DELETE' }, token).catch(() => {});
      },
      'asa-contact-btn asa-mytickets__logout',
    );
    body.replaceChildren(list, status, more, logout);
    if (topUpReturnToken) {
      const payment = statusLine(s.myTicketsLoading);
      body.prepend(payment);
      void showTopUpPayment(payment, topUpReturnToken, mine);
      topUpReturnToken = null;
    }

    async function load(): Promise<void> {
      if (!session) return;
      more.disabled = true;
      status.textContent = s.myTicketsLoading;
      try {
        const res = await api(`/v1/public/my-tickets/orders?page=${next}`, {}, session.session_token);
        if (mine !== generation) return;
        if (res.status === 401) {
          sessionEnded();
          return;
        }
        if (!res.ok) {
          status.textContent = failureText(res.status);
        } else {
          const data = (await res.json()) as OrdersAnswer;
          if (mine !== generation) return;
          for (const order of data.orders) list.appendChild(orderBlock(order, status));
          status.textContent = list.childElementCount === 0 ? s.myTicketsEmpty : '';
          next = data.pagination.page + 1;
          more.hidden = data.pagination.page >= data.pagination.total_pages;
        }
      } catch {
        status.textContent = s.myTicketsError;
      }
      more.disabled = false;
      // A failed first page leaves the same button to try again.
      if (next === 1) more.hidden = false;
    }
    void load();
  }

  function orderBlock(order: MyTicketsOrder, status: HTMLElement): HTMLElement {
    const block = el('article', 'asa-mytickets__order');
    const name = el('h2', '', order.event.name);
    name.setAttribute('dir', 'auto');
    const when = formatWhen(order.event.start_at, order.event.timezone, opts.locale);
    block.append(name, el('p', '', when));
    if (order.event.venue_name) {
      const venue = el('p', '', order.event.venue_name);
      venue.setAttribute('dir', 'auto');
      block.appendChild(venue);
    }
    block.appendChild(el('p', 'asa-mytickets__number', s.myTicketsOrder.replace('{n}', String(order.order_number))));

    const orderState = order.session_cancelled
      ? s.myTicketsEventCancelled
      : order.status === 'refunded'
        ? s.myTicketsRefunded
        : order.status === 'cancelled'
          ? s.myTicketsCancelled
          : '';
    if (orderState) block.appendChild(el('p', 'asa-mytickets__state', orderState));

    const tickets = el('ul', 'asa-mytickets__tickets');
    order.tickets.forEach((ticket, i) => {
      const item = el('li');
      const seat = el('span', '', seatLabel(ticket, s));
      seat.setAttribute('dir', 'auto');
      item.appendChild(seat);
      if (ticket.status === 'active' && order.status === 'paid' && !order.session_cancelled) {
        const download = button(s.myTicketsDownload, () => {
          void downloadPDF(order, ticket.ticket_id, `ticket-${order.order_number}-${i + 1}.pdf`, download, status);
        });
        item.appendChild(download);
      } else {
        const text =
          ticket.status === 'refunded' || order.status === 'refunded'
            ? s.myTicketsRefunded
            : ticket.status === 'cancelled' || order.status === 'cancelled' || order.session_cancelled
              ? s.myTicketsCancelled
              : s.myTicketsNotValid;
        item.appendChild(el('span', 'asa-mytickets__state', text));
      }
      tickets.appendChild(item);
    });
    block.appendChild(tickets);
    for (const goods of order.goods ?? []) block.appendChild(goodsBlock(goods));
    if (order.shop_topup_available) {
      const products = el('div', 'asa-mytickets__topup');
      const add = button(s.myTicketsTopUp, () => {
        add.disabled = true;
        void openTopUp(order, products, add);
      });
      block.append(add, products);
    }
    return block;
  }

  function goodsBlock(goods: MyTicketsGoods): HTMLElement {
    const money = new Intl.NumberFormat(intlLocale(opts.locale), { style: 'currency', currency: goods.currency });
    const format = (minor: number) => money.format(minor / 100);
    const block = el('div', 'asa-mytickets__goods');
    block.appendChild(el('h3', '', s.myTicketsGoods));
    const list = el('ul');
    for (const item of goods.items) {
      const name = el('li', '', `${item.title} × ${item.qty} · ${format(item.total)}`);
      name.setAttribute('dir', 'auto');
      list.appendChild(name);
    }
    const states: Record<string, string> = {
      paid: s.myTicketsGoodsPaid,
      ready: s.myTicketsGoodsReady,
      collected: s.myTicketsGoodsCollected,
      partially_refunded: s.myTicketsGoodsPartRefunded,
      refunded: s.myTicketsRefunded,
      cancelled: s.myTicketsCancelled,
      review: s.myTicketsGoodsReview,
    };
    block.append(list, el('p', '', s.myTicketsTopUpTotal.replace('{amount}', format(goods.total))));
    const state = states[goods.status];
    if (state) block.appendChild(el('p', 'asa-mytickets__state', state));
    // Nothing to collect once the goods are collected or the money is back.
    if (goods.status === 'paid' || goods.status === 'ready' || goods.status === 'partially_refunded') {
      const pickup = el('p', '', goods.pickup_location
        ? s.myTicketsGoodsPickup.replace('{place}', () => goods.pickup_location ?? '')
        : s.myTicketsGoodsAtSession);
      pickup.setAttribute('dir', 'auto');
      block.appendChild(pickup);
    }
    return block;
  }

  async function showTopUpPayment(status: HTMLElement, token: string, mine: number): Promise<void> {
    try {
      const res = await api(`/v1/public/shop/checkout/${encodeURIComponent(token)}`);
      if (!res.ok) throw new Error('Order status unavailable');
      const payment = (await res.json()) as TopUpPayment;
      if (mine !== generation) return;
      status.textContent = topUpPaymentText(payment);
      if (payment.status === 'pending') {
        if (payment.payment_url) {
          const resume = el('a', 'asa-button', s.myTicketsTopUpPay);
          resume.href = payment.payment_url;
          resume.rel = 'noreferrer';
          status.append(' ', resume);
        }
        status.append(' ', button(s.myTicketsTopUpCheck, () => void showTopUpPayment(status, token, mine)));
      }
    } catch {
      if (mine === generation) {
        status.replaceChildren(s.myTicketsError, ' ', button(s.myTicketsTopUpCheck, () => void showTopUpPayment(status, token, mine)));
      }
    }
  }

  function topUpPaymentText(payment: TopUpPayment): string {
    switch (payment.status) {
      case 'paid':
        return s.myTicketsTopUpPaid;
      case 'pending':
        return s.myTicketsTopUpPending;
      default:
        return s.myTicketsTopUpUnpaid;
    }
  }

  async function openTopUp(order: MyTicketsOrder, panel: HTMLElement, opener: HTMLButtonElement): Promise<void> {
    if (!session) return;
    const mine = generation;
    const token = session.session_token;
    const path = `/v1/public/my-tickets/orders/${encodeURIComponent(order.order_id)}/shop-topup`;
    const status = statusLine(s.myTicketsLoading);
    panel.replaceChildren(status);
    try {
      const res = await api(path, {}, token);
      if (mine !== generation) return;
      if (res.status === 401) return sessionEnded();
      if (!res.ok) {
        status.textContent = res.status === 422 ? s.myTicketsTopUpUnavailable : failureText(res.status);
        return;
      }
      const catalog = (await res.json()) as TopUpCatalog;
      if (mine !== generation) return;
      const money = new Intl.NumberFormat(intlLocale(opts.locale), { style: 'currency', currency: catalog.currency });
      const format = (minor: number) => money.format(minor / 100);
      const form = el('form');
      const total = el('p');
      const fields = catalog.offers.map((offer) => {
        const label = el('label', 'asa-mytickets__topup-line');
        const name = el('span', '', [offer.product_title, offer.variant_title === 'Default Title' ? '' : offer.variant_title].filter(Boolean).join(' · '));
        name.dir = 'auto';
        const qty = el('input');
        qty.type = 'number';
        qty.min = '0';
        qty.max = String(offer.max_qty);
        qty.value = '0';
        label.append(name, el('span', '', format(offer.price_minor)), qty);
        form.append(label);
        return { offer, qty };
      });
      const age = el('input');
      age.type = 'checkbox';
      if (catalog.age_gate_min_age) {
        age.required = true;
        const label = el('label', 'asa-mytickets__topup-age');
        label.append(age, s.myTicketsTopUpAge.replace('{n}', String(catalog.age_gate_min_age)));
        form.append(label);
      }
      const submit = button(s.myTicketsTopUpPay);
      const close = button(s.myTicketsTopUpClose, () => {
        panel.replaceChildren();
        opener.disabled = false;
        opener.focus();
      }, 'asa-contact-btn');
      form.append(total, submit, close);
      panel.replaceChildren(form, status);
      status.textContent = '';
      let paying = false;

      function selection() {
        return fields.map(({ offer, qty }) => ({ offer, qty: Number(qty.value) })).filter(({ qty }) => qty > 0);
      }

      function updateTotal(): void {
        const selected = selection();
        const subtotal = selected.reduce((sum, { offer, qty }) => sum + offer.price_minor * qty, 0);
        total.textContent = s.myTicketsTopUpTotal.replace('{amount}', format(subtotal));
        submit.disabled = paying || selected.length === 0;
      }

      form.addEventListener('input', updateTotal);
      updateTotal();
      form.addEventListener('submit', (event) => {
        event.preventDefault();
        if (paying) return;
        const selected = selection();
        const byProduct = new Map<string, number>();
        let subtotal = 0;
        for (const { offer, qty } of selected) {
          const quantity = (byProduct.get(offer.product_id) ?? 0) + qty;
          if (quantity > offer.max_per_product) {
            status.textContent = s.myTicketsTopUpLimit.replace('{n}', String(offer.max_per_product));
            return;
          }
          byProduct.set(offer.product_id, quantity);
          subtotal += offer.price_minor * qty;
        }
        if (!selected.length || !Number.isSafeInteger(subtotal)) return;
        paying = true;
        close.disabled = true;
        status.textContent = s.myTicketsLoading;
        updateTotal();
        void (async () => {
          try {
            const response = await api(path, {
              method: 'POST',
              body: JSON.stringify({
                items: selected.map(({ offer, qty }) => ({ variant_id: offer.variant_id, qty })),
                age_confirmed: age.checked,
                expected_subtotal_minor: subtotal,
                return_url: opts.origin + window.location.pathname,
              }),
            }, token);
            if (mine !== generation) return;
            if (response.status === 401) return sessionEnded();
            if (response.ok) {
              const payment = (await response.json()) as TopUpPayment;
              if (mine !== generation) return;
              if (payment.payment_url) {
                window.location.assign(payment.payment_url);
                return;
              }
              panel.replaceChildren(status);
              status.textContent = topUpPaymentText(payment);
              opener.disabled = false;
              return;
            }
            const code = await errorCode(response);
            if (code === 'shop.price_changed' || code === 'shop.out_of_stock') {
              panel.replaceChildren(status);
              status.textContent = s.myTicketsTopUpChanged;
              opener.disabled = false;
              return;
            }
            status.textContent = code === 'shop.topup_pending' || code === 'shop.too_many_pending'
              ? s.myTicketsTopUpPending
              : code === 'shop.topup_unavailable' ? s.myTicketsTopUpUnavailable : failureText(response.status);
          } catch {
            status.textContent = s.myTicketsError;
          }
          paying = false;
          close.disabled = false;
          updateTotal();
        })();
      });
    } catch {
      status.textContent = s.myTicketsError;
    } finally {
      if (panel.childElementCount === 1) opener.disabled = false;
    }
  }

  async function downloadPDF(
    order: MyTicketsOrder,
    ticketId: string,
    fileName: string,
    control: HTMLButtonElement,
    status: HTMLElement,
  ): Promise<void> {
    if (!session) return;
    const mine = generation;
    control.disabled = true;
    control.textContent = s.myTicketsDownloading;
    status.textContent = '';
    try {
      const res = await api(
        `/v1/public/my-tickets/orders/${encodeURIComponent(order.order_id)}/tickets/${encodeURIComponent(ticketId)}/pdf`,
        {},
        session.session_token,
      );
      if (mine !== generation) return;
      if (res.status === 401) {
        sessionEnded();
        return;
      }
      if (!res.ok) {
        const code = await errorCode(res);
        status.textContent = code === 'checkout.pdf_not_found' ? s.myTicketsPdfNotReady : s.myTicketsPdfError;
      } else {
        const url = URL.createObjectURL(await res.blob());
        const a = el('a');
        a.href = url;
        a.download = fileName;
        document.body.appendChild(a);
        a.click();
        a.remove();
        setTimeout(() => URL.revokeObjectURL(url), 10_000);
      }
    } catch {
      status.textContent = s.myTicketsPdfError;
    }
    control.disabled = false;
    control.textContent = s.myTicketsDownload;
  }

  // A fresh link wins over the session kept in the tab.
  if (linkToken) showLanding();
  else if (session) showOrders();
  else showForm();
}
