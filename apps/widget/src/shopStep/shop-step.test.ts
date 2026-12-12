import { afterEach, describe, expect, it, vi } from 'vitest';
import { ApiError, putCheckoutShopItems } from '../api.js';
import { SUPPORTED_LOCALES } from '../lib/checkout.js';
import { getShopStepStrings, SHOP_STEP_STRINGS } from '../lib/shopStepI18n.js';
import { THANK_YOU_LANGS } from '../lib/thankYouI18n.js';
import { offersForSession, replaceShopItems, shopCartLines, shopEditAfterRefusal, stockLimits } from './shopCart.js';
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
});

describe('shop items API', () => {
  it('sends the entire replacement with age confirmation and the viewed version', async () => {
    const fetchMock = vi.fn(async () => new Response(JSON.stringify({ lines_version: 4, pricing: { total: 3900, currency: 'EUR' } }), { status: 200 }));
    vi.stubGlobal('fetch', fetchMock);
    const body = { shop_items: [{ session_id: 's1', variant_id: 'v1', qty: 2 }], age_confirmed: true, lines_version: 3 };
    const response = await putCheckoutShopItems('tok/1', body, 'https://api.test');
    expect(fetchMock).toHaveBeenCalledWith('https://api.test/v1/public/checkout/tok%2F1/shop-items', {
      method: 'PUT', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body),
    });
    expect(response.pricing.total).toBe(3900);
  });

  it('keeps the failed lines for the caller and reloads the version before replacing them', async () => {
    const error = new ApiError('out of stock', {
      status: 409, code: 'shop.out_of_stock', details: { items: [{ variant_id: 'v1', requested: 2, available: 0 }] },
    });
    const edit = shopEditAfterRefusal(error, { token: 'tok', version: 3 });
    expect(edit).toEqual({ token: 'tok', version: null });
    expect(stockLimits(error.details)).toEqual({ v1: 0 });
    const fetchMock = vi.fn()
      .mockResolvedValueOnce(Response.json({ status: 'pending', lines_version: 7 }))
      .mockResolvedValueOnce(Response.json({ lines_version: 8, pricing: { total: 2500, currency: 'EUR' } }));
    vi.stubGlobal('fetch', fetchMock);
    expect(await replaceShopItems(edit!, [], false, 'https://api.test')).toMatchObject({ lines_version: 8 });
    expect(fetchMock).toHaveBeenNthCalledWith(1, 'https://api.test/v1/public/checkout/tok');
    expect(fetchMock).toHaveBeenNthCalledWith(2, 'https://api.test/v1/public/checkout/tok/shop-items', expect.objectContaining({
      body: JSON.stringify({ shop_items: [], age_confirmed: false, lines_version: 7 }),
    }));
  });
});
