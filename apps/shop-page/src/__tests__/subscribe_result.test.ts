import { afterEach, describe, expect, it, vi } from 'vitest';
import { parseShopPath } from '../lib/route';
import { dateLabel, kindFor, mountSubscribeResult, resultView } from '../views/subscribe_result';
import { stashKey } from '../views/subscribe';

const ctx = { base: '/shop', slug: 'monthly', locale: 'ru' };
const stash = { total_minor: 11000, currency: 'ILS', day: 17, next_charge: '2027-01-17', items: [{ title: 'Good A', qty: 3 }] };

describe('subscribe result routes', () => {
  it('parses /subscribe/<plan>/done and /cancelled only', () => {
    expect(parseShopPath('/subscribe/monthly/done')).toEqual({ kind: 'subscribe_result', slug: 'monthly', outcome: 'done' });
    expect(parseShopPath('/subscribe/monthly/cancelled')).toEqual({ kind: 'subscribe_result', slug: 'monthly', outcome: 'cancelled' });
    expect(parseShopPath('/subscribe/monthly/other')).toEqual({ kind: 'not_found' });
    expect(parseShopPath('/subscribe/monthly')).toEqual({ kind: 'subscribe', slug: 'monthly' });
  });
});

describe('resultView', () => {
  it('shows what was bought, the next charge and the way to the subscription page', () => {
    const html = resultView({ kind: 'paid', stash }, ctx);
    expect(html).toContain('Подписка оформлена');
    expect(html).toContain('Good A × 3');
    expect(html).toContain('17 января 2027');
    expect(html).toContain('110.00');
    expect(html).toContain('href="/shop/subscription"');
  });

  it('falls back to the order when the tab has no stash', () => {
    const html = resultView({ kind: 'paid', status: { status: 'paid', total_minor: 5000, currency: 'ILS', items: [{ product_title: 'Wine', variant_title: 'Red', qty: 2, unit_price_minor: 2500, total_minor: 5000 }] } }, ctx);
    expect(html).toContain('Wine — Red × 2');
    expect(html).not.toContain('Следующее списание');
  });

  it('says "confirming" without an error while the payment is on its way', () => {
    const html = resultView({ kind: 'confirming' }, ctx);
    expect(html).toContain('Подтверждаем оплату');
    expect(html).not.toContain('role="alert"');
  });

  it('offers to try again after a cancel or a failure', () => {
    const cancelled = resultView({ kind: 'cancelled', retryUrl: 'https://pay.test/p' }, ctx);
    expect(cancelled).toContain('Оплата не завершена');
    expect(cancelled).toContain('href="https://pay.test/p"');
    expect(cancelled).toContain('href="/shop/subscribe/monthly"');
    const failed = resultView({ kind: 'failed' }, ctx);
    expect(failed).toContain('Оплата не прошла');
    expect(failed).toContain('Попробовать снова');
  });

  it('formats a date', () => {
    expect(dateLabel('2027-01-17', 'en')).toBe('January 17, 2027');
  });
});

describe('kindFor', () => {
  const pending = { status: 'pending' as const };
  it('never calls a payment on its way a failure', () => {
    expect(kindFor('done', pending, 1000)).toBe('confirming');
    expect(kindFor('done', 'error', 1000)).toBe('confirming');
    expect(kindFor('done', pending, 5 * 60_000)).toBe('late');
  });
  it('reads the final answers', () => {
    expect(kindFor('done', { status: 'paid' }, 0)).toBe('paid');
    expect(kindFor('cancelled', { status: 'paid' }, 0)).toBe('paid');
    expect(kindFor('cancelled', pending, 0)).toBe('cancelled');
    expect(kindFor('done', { status: 'expired' }, 0)).toBe('failed');
  });
});

describe('mountSubscribeResult', () => {
  afterEach(() => {
    vi.unstubAllGlobals();
    vi.useRealTimers();
    sessionStorage.clear();
  });

  it('polls until the order is paid, with no error on the way', async () => {
    vi.useFakeTimers();
    sessionStorage.setItem(stashKey('shop', 'monthly'), JSON.stringify(stash));
    const answers = [{ status: 'pending' }, { status: 'pending' }, { status: 'paid', total_minor: 11000, currency: 'ILS' }];
    const fetchMock = vi.fn(async () => new Response(JSON.stringify(answers.shift()), { status: 200 }));
    vi.stubGlobal('fetch', fetchMock);
    const painted: string[] = [];
    const done = mountSubscribeResult({
      org: 'shop', base: '/shop', slug: 'monthly', locale: 'ru', outcome: 'done', token: 'tok',
      active: () => true, paint: (h) => painted.push(h),
    });
    await vi.advanceTimersByTimeAsync(20_000);
    await done;
    expect(fetchMock).toHaveBeenCalledTimes(3);
    expect(painted[0]).toContain('Подтверждаем оплату');
    expect(painted.some((h) => h.includes('role="alert"'))).toBe(false);
    expect(painted[painted.length - 1]).toContain('Подписка оформлена');
  });

  it('shows the way back when the buyer returned from the cancel button', async () => {
    vi.stubGlobal('fetch', vi.fn(async () => new Response(JSON.stringify({ status: 'pending', payment_url: 'https://pay.test/p' }), { status: 200 })));
    const painted: string[] = [];
    await mountSubscribeResult({
      org: 'shop', base: '/shop', slug: 'monthly', locale: 'ru', outcome: 'cancelled', token: 'tok',
      active: () => true, paint: (h) => painted.push(h),
    });
    expect(painted[painted.length - 1]).toContain('Попробовать снова');
    expect(painted[painted.length - 1]).toContain('https://pay.test/p');
  });

  it('stops when the buyer leaves the page', async () => {
    const f = vi.fn(async () => new Response(JSON.stringify({ status: 'pending' }), { status: 200 }));
    vi.stubGlobal('fetch', f);
    await mountSubscribeResult({
      org: 'shop', base: '/shop', slug: 'monthly', locale: 'ru', outcome: 'done', token: 'tok',
      active: () => false, paint: () => {},
    });
    expect(f).toHaveBeenCalledTimes(1);
  });

  it('without a token it paints a plain page and asks nothing', async () => {
    const f = vi.fn();
    vi.stubGlobal('fetch', f);
    const painted: string[] = [];
    await mountSubscribeResult({
      org: 'shop', base: '/shop', slug: 'monthly', locale: 'ru', outcome: 'cancelled', token: '',
      active: () => true, paint: (h) => painted.push(h),
    });
    expect(f).not.toHaveBeenCalled();
    expect(painted[0]).toContain('Попробовать снова');
  });
});
