import { afterEach, describe, expect, it, vi } from 'vitest';
import { parseShopPath } from '../lib/route';
import {
  anchorDay,
  choiceComplete,
  choiceTotal,
  chosenCount,
  initialSubscribeState,
  mountSubscribe,
  subscribeRequest,
  subscribeView,
} from '../views/subscribe';
import { plan } from './subscription_fixture';

describe('subscribe routes', () => {
  it('parses /subscribe/<plan> and /subscription', () => {
    expect(parseShopPath('/subscribe/monthly')).toEqual({ kind: 'subscribe', slug: 'monthly' });
    expect(parseShopPath('/subscription')).toEqual({ kind: 'subscription' });
    expect(parseShopPath('/subscribe')).toEqual({ kind: 'not_found' });
    expect(parseShopPath('/subscribe/..')).toEqual({ kind: 'not_found' });
  });
});

describe('box arithmetic', () => {
  it('counts, prices and checks a choice', () => {
    const choice = { v1: 2, v2: 1 };
    expect(chosenCount(choice)).toBe(3);
    expect(choiceTotal(plan, choice)).toBe(2 * 3000 + 4500 + 2000);
    expect(choiceComplete(plan, 3, choice)).toBe(true);
    expect(choiceComplete(plan, 6, choice)).toBe(false);
    expect(choiceComplete(plan, 4, { v1: 4 })).toBe(false); // not a box size of the plan
    expect(choiceComplete(plan, 3, { v1: 2, other: 1 })).toBe(false); // not a good of the plan
  });

  it('charges on today in the plan zone, at most the 28th', () => {
    expect(anchorDay(new Date('2026-03-31T12:00:00Z'), 'Asia/Jerusalem')).toBe(28);
    expect(anchorDay(new Date('2026-03-14T23:30:00Z'), 'Asia/Jerusalem')).toBe(15);
    expect(anchorDay(new Date('2026-03-14T12:00:00Z'), 'Not/AZone')).toBe(14);
  });
});

describe('subscribeView', () => {
  it('shows the sizes, the goods, the age tick and one consent with the amount and the day', () => {
    const st = { ...initialSubscribeState(plan), choice: { v1: 3 } };
    const html = subscribeView(plan, st, new Date('2026-03-10T09:00:00Z'));
    expect(html).toContain('Monthly box');
    expect(html).toContain('data-sub-variant="v1"');
    expect(html).toContain('Мне есть 18 лет');
    expect(html).toContain('10-го числа');
    expect(html).toMatch(/110[.,]00|110/); // 3 x 30 + 20
    expect(html.match(/name="consent"/g)).toHaveLength(1);
    // A sold-out good cannot be chosen.
    expect(html).toMatch(/data-sub-variant="v3" disabled/);
    expect(html).toContain('Terms<br>of the box.');
  });

  it('escapes what the shop typed', () => {
    const html = subscribeView({ ...plan, title: '<script>x</script>' }, initialSubscribeState(plan));
    expect(html).not.toContain('<script>x');
  });
});

describe('subscribeRequest', () => {
  it('builds the contract body from the form', () => {
    const st = { size: 3, choice: { v1: 2, v2: 1, v3: 0 } };
    const body = subscribeRequest(plan, st, {
      buyer_name: ' Dana ', buyer_email: 'dana@example.test', buyer_phone: '', line1: 'Herzl 1', city: 'Haifa', postal: '3100000',
      country: 'IL', age: '18', consent: 'on',
    }, { locale: 'he', returnUrl: 'https://shop.example.test/subscribe/monthly' });
    expect(body).toEqual({
      plan_slug: 'monthly',
      box_size: 3,
      items: [{ variant_id: 'v1', qty: 2 }, { variant_id: 'v2', qty: 1 }],
      buyer_name: 'Dana',
      buyer_email: 'dana@example.test',
      address: { line1: 'Herzl 1', city: 'Haifa', postal: '3100000', country: 'IL' },
      locale: 'he',
      age_confirmed_min: 18,
      consent: true,
      terms_version: 2,
      expected_total: 12500,
      return_url: 'https://shop.example.test/subscribe/monthly',
    });
  });
});

describe('mountSubscribe', () => {
  afterEach(() => {
    vi.unstubAllGlobals();
    sessionStorage.clear();
    document.body.innerHTML = '';
  });

  function mount(go = vi.fn()) {
    const st = initialSubscribeState(plan);
    document.body.innerHTML = subscribeView(plan, st);
    const el = document.getElementById('subscribe-app') as HTMLElement;
    mountSubscribe(el, { org: 'shop', base: '/shop', plan, locale: 'ru', state: st, go });
    return { el, st, go };
  }

  function fill(el: HTMLElement): void {
    const set = (name: string, v: string) => ((el.querySelector(`[name="${name}"]`) as HTMLInputElement).value = v);
    set('buyer_name', 'Dana');
    set('buyer_email', 'dana@example.test');
    set('line1', 'Herzl 1');
    set('city', 'Haifa');
    set('postal', '3100000');
    (el.querySelector('[name="age"]') as HTMLInputElement).checked = true;
    (el.querySelector('[name="consent"]') as HTMLInputElement).checked = true;
    const q = el.querySelector('[data-sub-variant="v1"]') as HTMLInputElement;
    q.value = '3';
    q.dispatchEvent(new Event('input', { bubbles: true }));
  }

  it('refuses a box that is not full without calling the API', () => {
    const f = vi.fn();
    vi.stubGlobal('fetch', f);
    const { el } = mount();
    (el.querySelector('#subscribe-form') as HTMLFormElement).dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }));
    expect(f).not.toHaveBeenCalled();
    expect(el.querySelector('[data-sub-error]')?.textContent).toContain('ровно столько');
  });

  it('sends one Idempotency-Key per filled form and opens the payment page', async () => {
    const f = vi.fn(async () => new Response(JSON.stringify({ subscription_id: 's', number: 1, status: 'pending_payment', total_minor: 11000, currency: 'ILS', payment_url: '' }), { status: 201 }));
    vi.stubGlobal('fetch', f);
    const { el } = mount();
    fill(el);
    const form = el.querySelector('#subscribe-form') as HTMLFormElement;
    form.dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }));
    await vi.waitFor(() => expect(el.querySelector('[data-sub-notice]')?.textContent).toContain('ещё раз'));
    form.dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }));
    await vi.waitFor(() => expect(f).toHaveBeenCalledTimes(2));
    const keys = f.mock.calls.map((c) => ((c as unknown[])[1] as RequestInit).headers as Record<string, string>).map((h) => h['Idempotency-Key']);
    expect(keys[0]).toBeTruthy();
    expect(keys[1]).toBe(keys[0]); // the page was not ready: the retry reuses the key
    const body = JSON.parse(((f.mock.calls[0] as unknown[])[1] as RequestInit).body as string);
    expect(body.expected_total).toBe(11000);
    expect(body.return_url).toMatch(/\/shop\/subscribe\/monthly$/);
  });

  it('goes to the payment page when the answer has one', async () => {
    vi.stubGlobal('fetch', vi.fn(async () => new Response(JSON.stringify({ subscription_id: 's', number: 1, status: 'pending_payment', total_minor: 11000, currency: 'ILS', payment_url: 'https://pay.test/p' }), { status: 201 })));
    const { el, go } = mount();
    fill(el);
    (el.querySelector('#subscribe-form') as HTMLFormElement).dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }));
    await vi.waitFor(() => expect(go).toHaveBeenCalledWith('https://pay.test/p'));
  });

  it('shows the buyer the sentence of a refusal', async () => {
    vi.stubGlobal('fetch', vi.fn(async () => new Response(JSON.stringify({ error: { code: 'shop_subscription.country_not_allowed', message: 'x' } }), { status: 422 })));
    const { el } = mount();
    fill(el);
    (el.querySelector('#subscribe-form') as HTMLFormElement).dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }));
    await vi.waitFor(() => expect(el.querySelector('[data-sub-error]')?.textContent).toContain('не доставляет'));
  });
});
