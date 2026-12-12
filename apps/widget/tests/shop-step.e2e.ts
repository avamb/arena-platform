import { expect, test } from '@playwright/test';

const feedToken = 'palac-feed-token';
const eventId = 'event-palac-akropolis';
const sessionId = 'palac-session-1';

test('mock feed opens the shop step at checkout and shows the age gate after selection', async ({ page }) => {
  const start = new Date(Date.now() + 86400000).toISOString();
  const summary = {
    id: eventId, org_id: 'org-1', display_number: 1, name: 'Shop event', status: 'published',
    first_session_at: start, last_session_at: start, venue_names: [], visibility: 'public',
    created_at: start, updated_at: start,
  };
  await page.route(`**/v1/public/feeds/${feedToken}/events`, (route) => route.fulfill({
    status: 200, contentType: 'application/json', body: JSON.stringify({ events: [summary] }),
  }));
  await page.route(`**/v1/public/feeds/${feedToken}/events/${eventId}`, (route) => route.fulfill({
    status: 200, contentType: 'application/json', body: JSON.stringify({ event: {
      ...summary,
      shop_offers: { age_gate_min_age: 18, currency: 'EUR', items: [{
        product_id: 'product-1', title: 'Bottle', description: 'Test product', image_url: null,
        max_per_order: 2, variants: [{ id: 'variant-1', title: '750 ml', price_minor: 1200, available: 2 }],
        sessions: [{ session_id: sessionId, order_until: new Date(Date.now() + 86400000).toISOString() }],
      }] },
      sessions: [{ id: sessionId, start_at: start, end_at: start, capacity_total: 20, status: 'published',
        admission_mode: 'general_admission', buyer_fields: [], service_fee_percent: '0', tiers: [{
          id: 'tier-1', name: 'Ticket', pricing_mode: 'fixed', price_amount: 2000, currency: 'EUR',
          available: 20, is_open: true, sort_order: 0,
        }] }],
    } }),
  }));
  const starts: Array<Record<string, unknown>> = [];
  await page.route(`**/v1/public/feeds/${feedToken}/checkout/start`, (route) => {
    starts.push(route.request().postDataJSON());
    return route.fulfill({
      status: 409, contentType: 'application/json',
      body: JSON.stringify({ error: { code: 'shop.out_of_stock', message: 'out of stock' } }),
    });
  });
  await page.goto('/demo/palac-akropolis.html');
  const widget = page.locator('#widget-hybrid-en');
  await expect(widget.getByRole('button', { name: 'Increase quantity for Ticket' })).toBeVisible();
  await expect(widget.locator('text=Add to your order')).toHaveCount(0);
  await widget.getByRole('button', { name: 'Increase quantity for Ticket' }).click();
  await widget.getByRole('button', { name: /Open cart/ }).click();
  await widget.getByRole('button', { name: 'Continue to payment', exact: true }).click();
  await widget.getByRole('textbox', { name: /email/i }).fill('buyer@example.test');
  await widget.getByRole('button', { name: /Pay/ }).click();
  await expect(widget.getByRole('heading', { name: 'Add to your order' })).toBeVisible();
  await expect(widget.getByRole('heading', { name: 'Bottle' })).toBeVisible();
  await expect(widget.getByText('I am at least 18 years old')).toHaveCount(0);
  await widget.getByRole('spinbutton', { name: 'Bottle 750 ml' }).fill('1');
  await expect(widget.getByText('I am at least 18 years old')).toBeVisible();
  await expect(widget.getByRole('heading', { name: 'Add to your order' })).toBeInViewport();

  // The chosen goods ride with checkout/start; a shop refusal reopens the step.
  await widget.getByRole('checkbox', { name: 'I am at least 18 years old' }).check();
  await widget.getByRole('button', { name: 'Continue', exact: true }).click();
  await expect(widget.getByRole('alert')).toContainText('A shop item is unavailable');
  expect(starts[0]).toMatchObject({
    shop_items: [{ session_id: sessionId, variant_id: 'variant-1', qty: 1 }], age_confirmed: true,
  });

  // Skip goes on to payment without goods instead of going back to the cart.
  await widget.getByRole('button', { name: 'Skip' }).click();
  await expect.poll(() => starts.length).toBe(2);
  expect(starts[1]).not.toHaveProperty('shop_items');
});
