import { afterEach, describe, expect, it, vi } from 'vitest';
import { getMySubscription, subHeaders, type MySubscription } from '../lib/api';
import { fmtDate, linkFromHash, mountSubscription, readBoxForm, safeReceiptUrl, subscriptionView, takeAccess } from '../views/subscription';
import { plan } from './subscription_fixture';

const LINK = 's=00000000-0000-4000-8000-0000000000aa&e=1&m=abcdef';

function sub(over: Partial<MySubscription> = {}): MySubscription {
  return {
    id: '00000000-0000-4000-8000-0000000000aa',
    number: 7,
    status: 'active',
    pause_reason: null,
    payment_mode: 'token',
    currency: 'ILS',
    locale: 'ru',
    buyer_name: 'Dana',
    buyer_email: 'dana@example.test',
    version: 3,
    next_charge_at: '2026-04-10T07:00:00Z',
    cancel_notice_at: null,
    full_access: false,
    plan,
    organizer_name: 'Shop',
    organizer_email: 'shop@example.test',
    organizer_phone: '',
    current_box: { from_cycle_no: 1, box_size: 3, shipping_fee_minor: 2000, total_minor: 11000, items: [{ variant_id: 'v1', title: 'Good A', variant_title: '', qty: 3, unit_price_minor: 3000 }] },
    address: { from_cycle_no: 1, line1: 'Herzl 1', city: 'Haifa', postal: '3100000', country: 'IL' },
    next_cycle: {
      id: 'c2', cycle_no: 2, period_month: '2026-04-01', charge_at: '2026-04-10T07:00:00Z', state: 'scheduled', block_reason: null, amount_minor: null,
      receipt_status: '', receipt_url: '', fulfillment_step: '', can_skip: true, can_unskip: false,
    },
    card: { brand: 'Visa', mask: '4557****3431', exp: '1228', state: 'active', foreign_card: false },
    skips_left: 2,
    history: [],
    other_subscriptions: [],
    ...over,
  };
}

describe('access', () => {
  afterEach(() => sessionStorage.clear());

  it('reads the letter link from the fragment only when it is whole', () => {
    expect(linkFromHash('#' + LINK)).toBe(LINK);
    expect(linkFromHash('#s=1&e=1')).toBeNull();
    expect(linkFromHash('')).toBeNull();
  });

  it('remembers the link while the page lives and prefers a fresh link to a stored session', () => {
    const first = takeAccess('shop', { hash: '#' + LINK, search: '' });
    expect(first).toEqual({ access: { link: LINK }, login: null, fromLink: true });
    expect(takeAccess('shop', { hash: '', search: '' }).access).toEqual({ link: LINK });
    sessionStorage.setItem('arena_sub_session:shop', 'tok');
    expect(takeAccess('shop', { hash: '', search: '?login=abc' })).toEqual({ access: { session: 'tok' }, login: 'abc', fromLink: false });
    expect(takeAccess('other', { hash: '', search: '' }).access).toEqual({});
  });

  it('sends a session as a bearer and a link with its code', () => {
    expect(subHeaders({ session: 't', link: LINK })).toEqual({ Authorization: 'Bearer t' });
    expect(subHeaders({ link: LINK, code: '123456' })).toEqual({ 'X-Subscription-Link': LINK, 'X-Subscription-Code': '123456' });
  });

  it('names the subscription of a session in the query, never with a link', async () => {
    const f = vi.fn(async () => new Response(JSON.stringify(sub()), { status: 200 }));
    vi.stubGlobal('fetch', f);
    await getMySubscription({ session: 't', subscriptionId: 'abc' });
    await getMySubscription({ link: LINK, subscriptionId: 'abc' });
    expect(String((f.mock.calls[0] as unknown[])[0])).toMatch(/\/v1\/public\/shop\/subscription\?subscription_id=abc$/);
    expect(String((f.mock.calls[1] as unknown[])[0])).toMatch(/\/v1\/public\/shop\/subscription$/);
    vi.unstubAllGlobals();
  });
});

describe('subscriptionView', () => {
  it('with the link only: look, skip, cancel and the code form; no money or address buttons', () => {
    const html = subscriptionView({ phase: 'page', sub: sub() });
    expect(html).toContain('data-sub-action="skip"');
    expect(html).toContain('data-sub-action="cancel"');
    expect(html).toContain('id="sub-code-form"');
    for (const a of ['edit-box', 'edit-address', 'new-card', 'pay-now', 'revoke-links', 'edit-resume']) {
      expect(html).not.toContain(`data-sub-action="${a}"`);
    }
  });

  it('with full access: the changes, and resume for a paused subscription', () => {
    const active = subscriptionView({ phase: 'page', sub: sub({ full_access: true }) });
    expect(active).toContain('data-sub-action="edit-box"');
    expect(active).toContain('data-sub-action="new-card"');
    expect(active).toContain('data-sub-action="revoke-links"');
    expect(active).not.toContain('id="sub-code-form"');
    const paused = subscriptionView({ phase: 'page', sub: sub({ full_access: true, status: 'paused', pause_reason: 'unpaid' }), editing: 'resume' });
    expect(paused).toContain('data-sub-action="edit-resume"');
    expect(paused).toContain('id="sub-resume-form"');
    expect(paused).toContain('value="saved_card"');
  });

  it('asks to sign in without a proof', () => {
    expect(subscriptionView({ phase: 'login' })).toContain('id="sub-login-form"');
  });

  it('reads the box form', () => {
    const fd = new FormData();
    fd.set('box_size', '3');
    fd.set('qty:v1', '2');
    fd.set('qty:v2', '1');
    fd.set('qty:v3', '0');
    expect(readBoxForm(fd)).toEqual({ size: 3, choice: { v1: 2, v2: 1 }, consent: false });
  });
});

describe('mountSubscription', () => {
  afterEach(() => {
    vi.unstubAllGlobals();
    sessionStorage.clear();
    document.body.innerHTML = '';
  });

  function deps(over: Record<string, unknown> = {}) {
    return { org: 'shop', base: '/shop', locale: 'ru', go: vi.fn(), confirm: vi.fn(() => true), cleanUrl: vi.fn(), loc: { hash: '#' + LINK, search: '' }, ...over };
  }

  it('loads with the letter link, takes it out of the address bar and skips a month', async () => {
    const calls: { url: string; init: RequestInit }[] = [];
    vi.stubGlobal('fetch', vi.fn(async (url: string, init: RequestInit) => {
      calls.push({ url, init });
      const skipped = url.endsWith('/skip');
      return new Response(JSON.stringify(sub(skipped ? { skips_left: 1 } : {})), { status: 200 });
    }));
    document.body.innerHTML = '<div id="app"></div>';
    const el = document.getElementById('app') as HTMLElement;
    const d = deps();
    await mountSubscription(el, d);
    expect(d.cleanUrl).toHaveBeenCalledWith('/shop/subscription');
    expect((calls[0].init.headers as Record<string, string>)['X-Subscription-Link']).toBe(LINK);
    (el.querySelector('[data-sub-action="skip"]') as HTMLElement).click();
    await vi.waitFor(() => expect(el.textContent).toContain('осталось: 1'));
    expect(calls[1].url).toMatch(/\/subscription\/cycles\/c2\/skip$/);
    expect(calls[1].init.method).toBe('POST');
  });

  it('a revoked link sends the buyer to the sign-in form', async () => {
    vi.stubGlobal('fetch', vi.fn(async () => new Response(JSON.stringify({ error: { code: 'shop_subscription.link_revoked', message: 'x' } }), { status: 410 })));
    document.body.innerHTML = '<div id="app"></div>';
    const el = document.getElementById('app') as HTMLElement;
    await mountSubscription(el, deps());
    expect(el.querySelector('#sub-login-form')).not.toBeNull();
    expect(el.textContent).toContain('заменена новой');
    expect(takeAccess('shop', { hash: '', search: '' }).access).toEqual({});
  });

  it('never writes the letter link to browser storage, yet keeps it across a re-mount', async () => {
    const calls: RequestInit[] = [];
    vi.stubGlobal('fetch', vi.fn(async (_url: string, init: RequestInit) => {
      calls.push(init);
      return new Response(JSON.stringify(sub()), { status: 200 });
    }));
    document.body.innerHTML = '<div id="app"></div>';
    const el = document.getElementById('app') as HTMLElement;
    await mountSubscription(el, deps());
    await mountSubscription(el, deps({ loc: { hash: '', search: '' } }));
    expect((calls[1].headers as Record<string, string>)['X-Subscription-Link']).toBe(LINK);
    for (const s of [sessionStorage, localStorage]) {
      for (let i = 0; i < s.length; i++) {
        const key = s.key(i) as string;
        expect(`${key}=${s.getItem(key)}`).not.toContain('abcdef');
      }
    }
  });

  it('exchanges the sign-in token once and keeps the session for the tab', async () => {
    const calls: string[] = [];
    vi.stubGlobal('fetch', vi.fn(async (url: string) => {
      calls.push(url);
      if (url.endsWith('/subscriptions/session')) return new Response(JSON.stringify({ session_token: 'sess', expires_at: '2026-01-01T00:00:00Z' }), { status: 200 });
      return new Response(JSON.stringify(sub({ full_access: true })), { status: 200 });
    }));
    document.body.innerHTML = '<div id="app"></div>';
    const el = document.getElementById('app') as HTMLElement;
    await mountSubscription(el, deps({ loc: { hash: '', search: '?login=tok' } }));
    expect(sessionStorage.getItem('arena_sub_session:shop')).toBe('sess');
    expect(el.querySelector('[data-sub-action="edit-box"]')).not.toBeNull();
    expect(calls.filter((u) => u.endsWith('/subscriptions/session'))).toHaveLength(1);
  });

  it('cancels only after the buyer confirms', async () => {
    const methods: string[] = [];
    vi.stubGlobal('fetch', vi.fn(async (url: string, init: RequestInit) => {
      methods.push(`${init.method ?? 'GET'} ${url.replace(/^.*\/subscription/, '')}`);
      return new Response(JSON.stringify(sub(url.endsWith('/cancel') ? { status: 'cancelled' } : {})), { status: 200 });
    }));
    document.body.innerHTML = '<div id="app"></div>';
    const el = document.getElementById('app') as HTMLElement;
    const d = deps({ confirm: vi.fn(() => false) });
    await mountSubscription(el, d);
    (el.querySelector('[data-sub-action="cancel"]') as HTMLElement).click();
    expect(methods).toEqual(['GET ']);
    d.confirm.mockReturnValue(true);
    (el.querySelector('[data-sub-action="cancel"]') as HTMLElement).click();
    await vi.waitFor(() => expect(methods).toContain('POST /cancel'));
  });
});

describe('safety of what the page prints', () => {
  it('links a receipt only over https', () => {
    expect(safeReceiptUrl('https://receipts.example.test/r/1')).toBe('https://receipts.example.test/r/1');
    expect(safeReceiptUrl('http://receipts.example.test/r/1')).toBe('');
    expect(safeReceiptUrl('javascript:alert(1)')).toBe('');
    expect(safeReceiptUrl('')).toBe('');
    const c = { ...sub().next_cycle!, id: 'c1', state: 'paid', receipt_status: 'available', receipt_url: 'javascript:alert(1)' };
    expect(subscriptionView({ phase: 'page', sub: sub({ history: [c] }) })).not.toContain('javascript:');
  });

  it('writes dates in the page language', () => {
    expect(fmtDate('2026-04-10T07:00:00Z', 'Asia/Jerusalem', 'ru')).toContain('апреля');
    expect(fmtDate('2026-04-10T07:00:00Z', 'Asia/Jerusalem', 'en')).toContain('April');
  });
});

describe('revoking the links', () => {
  afterEach(() => {
    vi.unstubAllGlobals();
    sessionStorage.clear();
    document.body.innerHTML = '';
  });

  it('forgets the session and the link of the tab and asks to sign in again', async () => {
    sessionStorage.setItem('arena_sub_session:shop', 'sess');
    vi.stubGlobal('fetch', vi.fn(async (url: string) =>
      url.endsWith('/revoke-links')
        ? new Response(JSON.stringify({ revoked: true }), { status: 200 })
        : new Response(JSON.stringify(sub({ full_access: true })), { status: 200 })));
    document.body.innerHTML = '<div id="app"></div>';
    const el = document.getElementById('app') as HTMLElement;
    await mountSubscription(el, { org: 'shop', base: '/shop', locale: 'ru', go: vi.fn(), confirm: vi.fn(() => true), cleanUrl: vi.fn(), loc: { hash: '', search: '' } });
    (el.querySelector('[data-sub-action="revoke-links"]') as HTMLElement).click();
    await vi.waitFor(() => expect(el.querySelector('#sub-login-form')).not.toBeNull());
    expect(sessionStorage.getItem('arena_sub_session:shop')).toBeNull();
  });
});
