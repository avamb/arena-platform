import { afterEach, describe, expect, it, vi } from 'vitest';
import { ApiError } from '../lib/api';
import { parseShopPath } from '../lib/route';
import {
  addressRefusal,
  anchorDay,
  boxProblem,
  countText,
  countryName,
  nextChargeDate,
  postalProblem,
  rowMax,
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
    expect(html).toMatch(/data-sub-variant="v3"[^>]* disabled/);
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
    expect(el.querySelector('[data-sub-error]')?.textContent).toContain('Добавьте ещё 3');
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

describe('quantity choice', () => {
  afterEach(() => {
    vi.unstubAllGlobals();
    sessionStorage.clear();
    document.body.innerHTML = '';
  });
  const box2 = { ...plan, box_sizes: [2] };

  function mount2() {
    const st = initialSubscribeState(box2);
    document.body.innerHTML = subscribeView(box2, st);
    const el = document.getElementById('subscribe-app') as HTMLElement;
    mountSubscribe(el, { org: 'shop', base: '/shop', plan: box2, locale: 'ru', state: st, go: vi.fn() });
    const input = (id: string) => el.querySelector(`input[data-sub-variant="${id}"]`) as HTMLInputElement;
    const btn = (id: string, step: string) => input(id).closest('[data-sub-qty]')!.querySelector(`[data-sub-step="${step}"]`) as HTMLButtonElement;
    return { el, st, input, btn };
  }

  it('limits a good to what is left of the box', () => {
    expect(rowMax({ size: 2, choice: { v1: 1 } }, 'v1')).toBe(2);
    expect(rowMax({ size: 2, choice: { v1: 1 } }, 'v2')).toBe(1);
    expect(rowMax({ size: 2, choice: { v1: 2 } }, 'v2')).toBe(0);
  });

  it('steps with - and +, never past the box', () => {
    const { el, st, input, btn } = mount2();
    expect(btn('v1', '-1').disabled).toBe(true);
    btn('v1', '1').click();
    btn('v1', '1').click();
    expect(st.choice.v1).toBe(2);
    expect(input('v1').value).toBe('2');
    expect(btn('v1', '1').disabled).toBe(true); // full
    expect(btn('v2', '1').disabled).toBe(true); // nothing left for the other good
    btn('v1', '-1').click();
    expect(st.choice.v1).toBe(1);
    expect(btn('v2', '1').disabled).toBe(false);
    expect(el.querySelector('[data-sub-count]')?.className).toContain('sub-count--less');
  });

  it('takes a typed digit, cuts a too big one, keeps digits only', () => {
    const { el, st, input } = mount2();
    const type = (id: string, v: string) => {
      input(id).value = v;
      input(id).dispatchEvent(new Event('input', { bubbles: true }));
    };
    type('v1', '1');
    expect(st.choice.v1).toBe(1);
    type('v2', '5');
    expect(st.choice.v2).toBe(1); // one place was left
    expect(input('v2').value).toBe('1');
    type('v1', '2x');
    expect(input('v1').value).toBe('1'); // 2 would not fit next to v2
    expect(el.querySelector('[data-sub-count]')?.textContent).toBe('Выбрано 2 из 2 — коробка собрана');
    expect(el.querySelector('[data-sub-count]')?.className).toContain('sub-count--full');
  });

  it('says what is missing or too much, with a visible alert', () => {
    expect(countText(1, 2)).toBe('Выбрано 1 из 2 — добавьте ещё 1');
    expect(countText(3, 2)).toContain('уберите 1');
    expect(boxProblem(1, 2)).toContain('Добавьте ещё 1');
    expect(boxProblem(3, 2)).toContain('Уберите 1');
    expect(boxProblem(2, 2)).toBe('');
    const { el, input } = mount2();
    input('v1').value = '1';
    input('v1').dispatchEvent(new Event('input', { bubbles: true }));
    (el.querySelector('#subscribe-form') as HTMLFormElement).dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }));
    const err = el.querySelector('[data-sub-error]') as HTMLElement;
    expect(err.hidden).toBe(false);
    expect(err.getAttribute('role')).toBe('alert');
    expect(err.textContent).toContain('Добавьте ещё 1');
    // Filling the box clears that refusal.
    input('v2').value = '1';
    input('v2').dispatchEvent(new Event('input', { bubbles: true }));
    expect((el.querySelector('[data-sub-error]') as HTMLElement).hidden).toBe(true);
  });
});

describe('address and country', () => {
  it('shows the country by name in the page language', () => {
    expect(countryName('IL', 'ru')).toBe('Израиль');
    expect(countryName('IL', 'en')).toBe('Israel');
    const html = subscribeView(plan, initialSubscribeState(plan, 'ru'));
    expect(html).toContain('<option value="IL">Израиль</option>');
  });

  it('checks the postal code of Israel before the request', () => {
    expect(postalProblem('6100000', 'IL')).toBe('');
    expect(postalProblem('10117', 'IL')).toContain('7 цифр');
    expect(postalProblem('', 'IL')).toContain('Укажите индекс');
    expect(postalProblem('10117', 'EE')).toBe('');
  });

  it('puts the server refusal of the postal code at the field, with the format', async () => {
    const st = initialSubscribeState(plan);
    document.body.innerHTML = subscribeView(plan, st);
    const el = document.getElementById('subscribe-app') as HTMLElement;
    vi.stubGlobal(
      'fetch',
      vi.fn(async () => new Response(JSON.stringify({ error: { code: 'shop_subscription.invalid_address', message: 'x', details: { reason: 'shop.invalid_postal' } } }), { status: 422 })),
    );
    mountSubscribe(el, { org: 'shop', base: '/shop', plan: { ...plan, box_sizes: [3] }, locale: 'ru', state: { ...st, size: 3 }, go: vi.fn() });
    const set = (name: string, v: string) => ((el.querySelector(`[name="${name}"]`) as HTMLInputElement).value = v);
    set('buyer_name', 'Dana');
    set('buyer_email', 'dana@example.test');
    set('line1', 'Herzl 1');
    set('city', 'Haifa');
    set('postal', '6100000');
    (el.querySelector('[name="age"]') as HTMLInputElement).checked = true;
    (el.querySelector('[name="consent"]') as HTMLInputElement).checked = true;
    const q = el.querySelector('[data-sub-variant="v1"]') as HTMLInputElement;
    q.value = '3';
    q.dispatchEvent(new Event('input', { bubbles: true }));
    (el.querySelector('#subscribe-form') as HTMLFormElement).dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }));
    await vi.waitFor(() => expect((el.querySelector('[data-sub-postal-error]') as HTMLElement).hidden).toBe(false));
    expect(el.querySelector('[data-sub-postal-error]')?.textContent).toContain('6100000');
    expect(el.querySelector('#sub-postal')?.getAttribute('aria-invalid')).toBe('true');
    // Typing in the field clears it.
    el.querySelector('#sub-postal')!.dispatchEvent(new Event('input', { bubbles: true }));
    expect((el.querySelector('[data-sub-postal-error]') as HTMLElement).hidden).toBe(true);
  });

  it('reads the reason of every address refusal', () => {
    const e = (reason: string) => new ApiError(422, 'shop_subscription.invalid_address', 'x', { reason });
    expect(addressRefusal(e('shop.invalid_postal'), 'IL')).toMatchObject({ field: 'postal' });
    expect(addressRefusal(e('shop.postal_required'), 'IL')).toMatchObject({ field: 'postal' });
    expect(addressRefusal(e('shop.invalid_address'), 'IL')).toMatchObject({ field: 'form' });
    expect(addressRefusal(new ApiError(422, 'shop_subscription.country_not_allowed', 'x'), 'IL')).toBeNull();
  });
});

describe('charge day', () => {
  it('names the day and the 28th rule in the consent', () => {
    const html = subscribeView(plan, initialSubscribeState(plan), new Date('2026-03-10T09:00:00Z'));
    expect(html).toContain('29, 30 или 31 число, списывать будут 28-го');
  });

  it('puts the next charge on the same day next month', () => {
    expect(nextChargeDate(new Date('2026-12-17T10:00:00Z'), 'Asia/Jerusalem')).toBe('2027-01-17');
    expect(nextChargeDate(new Date('2026-03-31T10:00:00Z'), 'Asia/Jerusalem')).toBe('2026-04-28');
    expect(nextChargeDate(new Date('2026-11-05T10:00:00Z'), 'Not/AZone')).toBe('2026-12-05');
  });
});
