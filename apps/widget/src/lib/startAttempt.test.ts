/**
 * startAttempt.ts through the real postCheckoutStart: a press of "Pay" after a
 * lost answer replays the same order (same key, same bytes); anything else is
 * a new attempt. The fake platform behaves like the Idempotency-Key middleware.
 */
import { readFileSync } from 'fs';
import { join } from 'path';
import { fileURLToPath } from 'url';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { postCheckoutStart, ApiError } from '../api.js';
import type { CheckoutStartPayload } from './checkout.js';
import { createStartAttempts, START_ATTEMPT_TTL_MS } from './startAttempt.js';

type Reply = number | 'lost' | 'broken-body';

let sent: { key: string; body: string }[];
let replies: Reply[];
let clock: number;

/** Orders by key: what the platform created, whatever the widget heard of it. */
let orders: Map<string, string>;

beforeEach(() => {
  sent = [];
  replies = [];
  orders = new Map();
  clock = 1_000_000;
  vi.stubGlobal('fetch', async (_url: string, init: RequestInit) => {
    const key = (init.headers as Record<string, string>)['Idempotency-Key'] ?? `none-${sent.length}`;
    const body = init.body as string;
    sent.push({ key, body });
    const reply = replies.shift() ?? 201;
    if (typeof reply === 'number' && reply >= 400) {
      return new Response(JSON.stringify({ error: { code: `e${reply}`, message: 'no' } }), { status: reply });
    }
    if (orders.has(key) && orders.get(key) !== body) {
      return new Response(JSON.stringify({ error: { code: 'idempotency.body_mismatch' } }), { status: 409 });
    }
    orders.set(key, body);
    if (reply === 'lost') throw new TypeError('Failed to fetch');
    if (reply === 'broken-body') return new Response('{"checkout_tok', { status: 201 });
    return new Response(JSON.stringify({ checkout_token: `tok-${key}` }), { status: 201 });
  });
});

afterEach(() => {
  vi.unstubAllGlobals();
});

const cart = (extra: Partial<CheckoutStartPayload> = {}): CheckoutStartPayload => ({
  session_id: 's1',
  holder_email: 'a@b.cz',
  ga_items: [{ tier_id: 't1', quantity: 2 }],
  buyer: { email: 'a@b.cz', name: 'A' },
  locale: 'cs',
  ...extra,
});

function tab() {
  const attempts = createStartAttempts({ now: () => clock });
  return {
    attempts,
    pay: (p: CheckoutStartPayload, feed = 'ft') =>
      postCheckoutStart(feed, p, '', attempts).catch((e: unknown) => e as Error),
  };
}

describe('the same order again', () => {
  it('a lost answer: the next press sends the same key and bytes, even with a new click id', async () => {
    const t = tab();
    replies = ['lost'];
    await t.pay(cart());
    const answer = await t.pay(
      cart({
        buyer_context: { fbc: 'fb.1.2.click' } as unknown as CheckoutStartPayload['buyer_context'],
        attribution: { landed_at: '2026-12-25T10:00:00Z' } as CheckoutStartPayload['attribution'],
      }),
    );
    expect(sent).toHaveLength(2);
    expect(sent[1]).toEqual(sent[0]);
    expect(orders.size).toBe(1);
    expect(answer).toEqual({ checkout_token: `tok-${sent[0]!.key}` });
  });

  it('a lost answer, then the buyer declines tracking: the new choice is sent', async () => {
    const consent = (tracking_consent: boolean) =>
      ({ buyer_context: { tracking_consent, tracking_consent_text_version: 'v1' } }) as Partial<CheckoutStartPayload>;
    const t = tab();
    replies = ['lost'];
    await t.pay(cart(consent(true)));
    await t.pay(cart(consent(false)));
    expect(sent[1]!.key).not.toBe(sent[0]!.key);
    expect(sent[1]!.body).toContain('"tracking_consent":false');
  });

  it.each([500, 503, 429, 408, 'broken-body'] as Reply[])('%s settles nothing: the same key', async (reply) => {
    const t = tab();
    replies = [reply];
    await t.pay(cart());
    await t.pay(cart());
    expect(sent[1]).toEqual(sent[0]);
  });

  it('the seats picked in another order are the same order', async () => {
    const t = tab();
    replies = ['lost'];
    await t.pay(cart({ seats: ['A1', 'A2'] }));
    await t.pay(cart({ seats: ['A2', 'A1'] }));
    expect(sent[1]).toEqual(sent[0]);
  });

  it('two presses at once share the key', async () => {
    const t = tab();
    await Promise.all([t.pay(cart()), t.pay(cart())]);
    expect(orders.size).toBe(1);
  });
});

describe('a lost answer to a body without a total (the reward was not priced yet)', () => {
  /** The platform replays the order it created: 45.00, or 45.00 + goods. */
  const replay = (body: object) =>
    vi.stubGlobal('fetch', async (_url: string, init: RequestInit) => {
      sent.push({ key: (init.headers as Record<string, string>)['Idempotency-Key']!, body: init.body as string });
      if (sent.length === 1) throw new TypeError('Failed to fetch');
      return new Response(JSON.stringify({ checkout_token: 'tok', ...body }), { status: 201 });
    });

  it('goes again as it was, once the sheet names the total', async () => {
    replay({ pricing: { total: 4500, currency: 'EUR' } });
    const t = tab();
    await t.pay(cart());
    expect(await t.pay(cart({ expected_total: 4500 }))).toMatchObject({ checkout_token: 'tok' });
    expect(sent[1]).toEqual(sent[0]);
  });

  it.each([
    ['tickets', { pricing: { total: 4700, currency: 'EUR' } }],
    ['tickets and goods', { pricing: { total: 100, currency: 'EUR' }, shop: { total: 4700, currency: 'EUR' } }],
  ])('another total than the shown one is said first, the next press opens that order (%s)', async (_name, body) => {
    replay(body);
    const t = tab();
    await t.pay(cart());
    const refusal = (await t.pay(cart({ expected_total: 4500 }))) as unknown as ApiError;
    expect(refusal).toBeInstanceOf(ApiError);
    expect(refusal).toMatchObject({ code: 'checkout.price_changed', details: { actual_total: 4700, currency: 'EUR' } });
    expect(await t.pay(cart({ expected_total: 4700 }))).toMatchObject({ checkout_token: 'tok' });
    expect(sent[1]).toEqual(sent[0]);
    expect(sent[2]).toEqual(sent[0]);
  });

  it('that waiting order is named when the buyer goes on with another one', async () => {
    replay({ pricing: { total: 4700, currency: 'EUR' } });
    const t = tab();
    await t.pay(cart());
    expect(t.attempts.leftOrder(cart({ locale: 'en' }))).toBeNull(); // its token is not known
    const refusal = (await t.pay(cart({ expected_total: 4500 }))) as unknown as ApiError;
    expect(refusal.details.checkout_token).toBe('tok');
    expect(t.attempts.leftOrder(cart({ expected_total: 4700 }))).toBeNull();
    expect(t.attempts.leftOrder(cart({ ga_items: [{ tier_id: 't1', quantity: 3 }] }))).toBe('tok');
    expect(t.attempts.leftOrder(cart({ buyer: { email: 'c@d.cz', name: 'A' } }))).toBe('tok');
    clock += START_ATTEMPT_TTL_MS + 1;
    expect(t.attempts.leftOrder(cart({ expected_total: 4700 }))).toBe('tok');
    t.attempts.drop();
    expect(t.attempts.leftOrder(cart({ locale: 'en' }))).toBeNull();
  });

  it('a total agreed to, then another one: a new key', async () => {
    const t = tab();
    replies = ['lost', 'lost'];
    await t.pay(cart({ expected_total: 4500 }));
    await t.pay(cart({ expected_total: 4500 }));
    await t.pay(cart({ expected_total: 4700 }));
    expect(sent[1]).toEqual(sent[0]);
    expect(sent[2]!.key).not.toBe(sent[0]!.key);
  });
});

describe('a new attempt', () => {
  it.each<[string, Partial<CheckoutStartPayload>]>([
    ['quantity', { ga_items: [{ tier_id: 't1', quantity: 3 }] }],
    ['buyer', { buyer: { email: 'c@d.cz', name: 'A' } }],
    ['promo code', { promo_code: 'TEN' }],
    ['goods', { shop_items: [{ variant_id: 'v1', qty: 1 }] as CheckoutStartPayload['shop_items'] }],
    ['hold', { hold_token: 'h2' }],
    ['session', { session_id: 's2' }],
    ['locale', { locale: 'en' }],
  ])('after a lost answer, another %s', async (_name, change) => {
    const t = tab();
    replies = ['lost'];
    await t.pay(cart());
    await t.pay(cart(change));
    expect(sent[1]!.key).not.toBe(sent[0]!.key);
    expect(JSON.parse(sent[1]!.body)).toEqual(cart(change));
  });

  it('after a received answer: the same cart is a second purchase', async () => {
    const t = tab();
    await t.pay(cart());
    await t.pay(cart());
    expect(sent[0]!.key).toBeTruthy();
    expect(orders.size).toBe(2);
  });

  it.each([400, 409, 422])('after a definite %d', async (status) => {
    const t = tab();
    replies = [status];
    expect(await t.pay(cart())).toBeInstanceOf(ApiError);
    await t.pay(cart());
    expect(sent[1]!.key).not.toBe(sent[0]!.key);
  });

  it('later than 10 minutes, not at 10 minutes', async () => {
    const t = tab();
    replies = ['lost', 'lost'];
    await t.pay(cart());
    clock += START_ATTEMPT_TTL_MS;
    await t.pay(cart());
    expect(sent[1]!.key).toBe(sent[0]!.key);
    clock += 1;
    await t.pay(cart());
    expect(sent[2]!.key).not.toBe(sent[0]!.key);
  });

  it('after the buyer left the order, in another tab, and on another feed', async () => {
    const a = tab();
    const b = tab();
    replies = ['lost', 'lost', 'lost'];
    await a.pay(cart());
    await b.pay(cart());
    await a.pay(cart(), 'other-feed');
    a.attempts.drop();
    await a.pay(cart(), 'other-feed');
    expect(new Set(sent.map((s) => s.key)).size).toBe(4);
  });

  it('a late answer of an older attempt does not end the current one', () => {
    const { attempts } = tab();
    const old = attempts.take('u', cart());
    const now = attempts.take('u', cart({ locale: 'en' }));
    attempts.answered(old, 201);
    expect(attempts.take('u', cart({ locale: 'en' }))).toBe(now);
  });
});

it('works without crypto.randomUUID (an http page)', () => {
  vi.stubGlobal('crypto', {});
  const a = createStartAttempts().take('u', cart()).key;
  const b = createStartAttempts().take('u', cart()).key;
  expect(a).toMatch(/^\S{12,}$/);
  expect(a).not.toBe(b);
});

// The component cannot be mounted here (Svelte's server build): its wiring is pinned in the source.
describe('ArenaTickets.svelte', () => {
  const src = readFileSync(join(fileURLToPath(new URL('.', import.meta.url)), '../ArenaTickets.svelte'), 'utf8').replace(/\r\n/g, '\n');

  it('gives every checkout/start its attempts', () => {
    expect(src.match(/postCheckoutStart\(/g)).toHaveLength(1);
    expect(src).toContain('postCheckoutStart(normFeedToken, payload, resolvedApiBase, startAttempts)');
  });

  it('forgets the attempt when the buyer leaves the order', () => {
    expect(src).toMatch(/function forgetCheckoutToken\([^)]*\): void \{\n\s*startAttempts\.drop\(\)/);
    expect(src).toMatch(/startAttempts\.drop\(\);\n\s*clearPaymentBlock\(\);\n\s*checkoutError = null;/);
  });

  it('opens the payment of a replayed embedded answer (no secret in it) through the order status', () => {
    expect(src).toMatch(/embedded\?\.mode === 'elements' && !embedded\.client_secret\) \{[\s\S]{0,400}await loadOrderStatus\(response\.checkout_token, true\)/);
  });
});
