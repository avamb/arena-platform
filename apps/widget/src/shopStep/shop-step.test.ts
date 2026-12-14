import { afterEach, describe, expect, it, vi } from 'vitest';
import { render } from 'svelte/server';
import { shopError, shopPricing, ticketPricing } from '../../tests/fixtures/shop-checkout.js';
import { postCheckoutQuote, postCheckoutStart, putCheckoutShopItems } from '../api.js';
import { SUPPORTED_LOCALES, type CheckoutQuoteResponse, type CheckoutShopItemsResponse } from '../lib/checkout.js';
import { getShopStepStrings, SHOP_STEP_STRINGS } from '../lib/shopStepI18n.js';
import { THANK_YOU_LANGS } from '../lib/thankYouI18n.js';
import ShopStep from './ShopStep.svelte';
import { offersForSession, replaceShopItems, shopCartLines, shopCartPricing, shopEditAfterRefusal, stockLimits } from './shopCart.js';
import type { ShopOffers } from './types.js';

afterEach(() => vi.unstubAllGlobals());

describe('shop step', () => {
  const offers: ShopOffers = { age_gate_min_age: null, currency: 'EUR', items: [{
    product_id: 'p1', title: 'Souvenir', description: 'Test product', image_url: null, max_per_order: 2,
    variants: [
      { id: 'v1', title: 'Blue', available: 2, price_minor: 1200 },
      { id: 'v2', title: 'Red', available: 0, price_minor: 1500 },
    ],
    sessions: [{ session_id: 's1', order_until: new Date(5000).toISOString() }],
  }] };

  it('only opens for a session with a live offer in stock', () => {
    expect(offersForSession(null, 's1', 4000)).toBeNull();
    expect(offersForSession(offers, 's2', 4000)).toBeNull();
    expect(offersForSession(offers, 's1', 5000)).toBeNull();
    expect(offersForSession(offers, 's1', 4000)?.items[0].variants.map((variant) => variant.id)).toEqual(['v1']);
  });

  it('labels the selected cart line with its quantity and catalog unit price', () => {
    expect(shopCartLines(offers, [{ session_id: 's1', variant_id: 'v1', qty: 2 }])).toEqual([
      { variantId: 'v1', title: 'Souvenir · Blue', qty: 2, unitPrice: 1200 },
    ]);
  });

  it('provides every step key in every widget and thank-you language', () => {
    const table = new Map(Object.entries(SHOP_STEP_STRINGS));
    for (const locale of new Set([...SUPPORTED_LOCALES, ...THANK_YOU_LANGS])) {
      const row = table.get(locale);
      expect(Object.keys(row ?? {}).sort(), locale).toEqual(Object.keys(SHOP_STEP_STRINGS.en).sort());
      expect(Object.values(row ?? {}).every((value) => value.trim().length > 0), locale).toBe(true);
      expect(getShopStepStrings(locale + '-XX')).toBe(row);
    }
  });

  it('lets the buyer remove a refused product or confirm age when the response has no age limit', () => {
    const strings = getShopStepStrings('en');
    const props = {
      offers, sessionId: 's1', onSubmit: vi.fn(), onBack: vi.fn(),
      quantities: { v1: 1 }, stock: {}, ageConfirmed: false, minAge: null,
    };
    const unavailable = render(ShopStep, { props: {
      ...props, ageRequired: false, error: strings.invalidItem,
    } }).body;
    expect(unavailable).toContain(strings.invalidItem);
    expect(unavailable).toContain('Remove Souvenir Blue');
    expect(unavailable).not.toContain('type="checkbox"');
    const ageRefused = render(ShopStep, { props: {
      ...props, ageRequired: true, error: strings.ageRequired,
    } }).body;
    expect(ageRefused).toContain(strings.ageRequired);
    expect(ageRefused).toContain(strings.ageWithoutLimit);
    expect(ageRefused).toContain('type="checkbox"');
  });
});

describe('shop items API', () => {
  const apiBase = 'https://api.test';
  const picked = [{ session_id: 's1', variant_id: 'v1', qty: 2 }];

  it('uses the mixed quote total and keeps the ticket breakdown', () => {
    const pricing = { ...ticketPricing(2500, 100), discount: 200, total: 2400 };
    const quote = { pricing, shop: shopPricing(2400, 1200), promo_applied: true };
    expect(shopCartPricing(quote)).toMatchObject({
      subtotal: 2500, discount: 200, platform_fee: 100, total: 3600, currency: 'EUR',
    });
    expect(() => shopCartPricing({ pricing, promo_applied: true })).toThrow('combined total');
  });

  it('sends the entire replacement with age confirmation and the viewed version', async () => {
    const answer = {
      lines_version: 4, pricing: ticketPricing(1500), shop: shopPricing(1500, 2400),
    } satisfies CheckoutShopItemsResponse;
    const fetchMock = vi.fn(async () => Response.json(answer));
    vi.stubGlobal('fetch', fetchMock);
    const body = { shop_items: picked, age_confirmed: true, lines_version: 3 };
    const response = await putCheckoutShopItems('tok/1', body, apiBase);
    expect(fetchMock).toHaveBeenCalledWith('https://api.test/v1/public/checkout/tok%2F1/shop-items', {
      method: 'PUT', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body),
    });
    expect(response.pricing.total).toBe(1500);
    expect(shopCartPricing(response).total).toBe(3900);
  });

  it('reads the token and version from a start conflict or a stale PUT', async () => {
    const changed = 'checkout.shop_items_changed';
    const fetchMock = vi.fn()
      .mockResolvedValueOnce(Response.json(shopError(changed, 'Review the products.', {
        checkout_token: 'tok', lines_version: 0,
      }), { status: 409 }))
      .mockResolvedValueOnce(Response.json(shopError(changed, 'Reload the cart.', {
        checkout_token: 'tok', lines_version: 3,
      }), { status: 409 }));
    vi.stubGlobal('fetch', fetchMock);
    const start = postCheckoutStart('feed', {
      session_id: 's1', holder_email: 'buyer@example.test', shop_items: picked,
    }, apiBase);
    const startEdit = await start.catch((error) => shopEditAfterRefusal(error, null));
    expect(startEdit).toEqual({ token: 'tok', version: 0 });
    const put = putCheckoutShopItems('tok', { shop_items: picked, age_confirmed: true, lines_version: 0 }, apiBase);
    await expect(put.catch((error) => shopEditAfterRefusal(error, { token: 'tok', version: 0 })))
      .resolves.toEqual({ token: 'tok', version: 3 });
  });

  it('reads the saved quote for the version after a refusal without a version', async () => {
    const shortage = shopError('shop.out_of_stock', 'Not enough stock.', {
      items: [{ variant_id: 'v1', requested: 2, available: 0 }],
    });
    const pricing = ticketPricing(2500);
    const snapshot = {
      checkout_token: 'tok', lines_version: 7, pricing, shop: shopPricing(2500, 1200), promo_applied: false,
    } satisfies CheckoutQuoteResponse;
    const answer = {
      lines_version: 8, pricing, shop: shopPricing(2500, 0, false),
    } satisfies CheckoutShopItemsResponse;
    const fetchMock = vi.fn()
      .mockResolvedValueOnce(Response.json(shortage, { status: 409 }))
      .mockResolvedValueOnce(Response.json(snapshot))
      .mockResolvedValueOnce(Response.json(answer));
    vi.stubGlobal('fetch', fetchMock);
    const error = await putCheckoutShopItems('tok', {
      shop_items: picked, age_confirmed: true, lines_version: 3,
    }, apiBase).catch((err) => err);
    const edit = shopEditAfterRefusal(error, { token: 'tok', version: 3 });
    expect(edit).toEqual({ token: 'tok', version: null });
    expect(stockLimits(error.details)).toEqual({ v1: 0 });
    const readCheckout = (token: string) => postCheckoutQuote('feed', { session_id: 's1', checkout_token: token }, apiBase);
    expect(await replaceShopItems(edit!, [], false, apiBase, readCheckout)).toEqual(answer);
    expect(fetchMock).toHaveBeenNthCalledWith(2, 'https://api.test/v1/public/feeds/feed/checkout/quote', expect.objectContaining({
      body: JSON.stringify({ session_id: 's1', checkout_token: 'tok' }),
    }));
    expect(fetchMock).toHaveBeenNthCalledWith(3, 'https://api.test/v1/public/checkout/tok/shop-items', expect.objectContaining({
      body: JSON.stringify({ shop_items: [], age_confirmed: false, lines_version: 7 }),
    }));
  });
});
