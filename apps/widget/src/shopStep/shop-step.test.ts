import { describe, expect, it } from 'vitest';
import source from './ShopStep.svelte?raw';
import { afterEach, vi } from 'vitest';
import { putCheckoutShopItems } from '../api.js';

afterEach(() => vi.unstubAllGlobals());

describe('shop step', () => {
  it('renders catalog fields, a bounded quantity and skips without requiring age confirmation', () => {
    expect(source).toContain('offer.image_url');
    expect(source).toContain('offer.title');
    expect(source).toContain('offer.description');
    expect(source).toContain('Math.min(offer.max_per_order, variant.available)');
    expect(source).toContain('onSubmit(items, ageConfirmed)');
    expect(source).toContain('onclick={onBack}');
  });

  it('shows the age gate only when at least one product is selected', () => {
    expect(source).toContain('offers.age_gate_min_age !== null && selected');
    expect(source).toContain('disabled={selected && offers.age_gate_min_age !== null && !ageConfirmed}');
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
});
