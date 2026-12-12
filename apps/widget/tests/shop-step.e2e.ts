import { expect, test, type Page } from '@playwright/test';

const feedToken = 'palac-feed-token';
const eventId = 'event-palac-akropolis';
const sessionId = 'palac-session-1';
const chosen = { session_id: sessionId, variant_id: 'variant-1', qty: 1 };

async function openPicker(page: Page, availability = 'available', locale = 'en') {
  const start = new Date(Date.now() + 86400000).toISOString();
  const summary = {
    id: eventId, org_id: 'org-1', display_number: 1, name: 'Shop event', status: 'published',
    first_session_at: start, last_session_at: start, venue_names: [], visibility: 'public',
    created_at: start, updated_at: start,
  };
  await page.route(`**/v1/public/feeds/${feedToken}/events`, (route) => route.fulfill({ json: { events: [summary] } }));
  await page.route(`**/v1/public/feeds/${feedToken}/events/${eventId}`, (route) => route.fulfill({
    json: { event: {
      ...summary,
      shop_offers: availability === 'closed' ? null : { age_gate_min_age: 18, currency: 'EUR', items: [{
        product_id: 'product-1', title: 'Souvenir', description: 'Test product', image_url: null,
        max_per_order: 2, variants: [{
          id: 'variant-1', title: 'Blue', price_minor: 1200, available: availability === 'sold out' ? 0 : 2,
        }],
        sessions: [{
          session_id: sessionId, order_until: availability === 'expired' ? '2000-01-01T00:00:00Z' : start,
        }],
      }] },
      sessions: [{ id: sessionId, start_at: start, end_at: start, capacity_total: 20, status: 'published',
        admission_mode: 'general_admission', buyer_fields: [], service_fee_percent: '0', tiers: [{
          id: 'tier-1', name: 'Ticket', pricing_mode: 'fixed', price_amount: 2000, currency: 'EUR',
          available: 20, is_open: true, sort_order: 0,
        }] }],
    } },
  }));
  await page.goto('/demo/palac-akropolis.html');
  const widget = page.locator('#widget-hybrid-en');
  if (locale !== 'en') await widget.evaluate((el, lang) => el.setAttribute('locale', lang), locale);
  return widget;
}

test('shows products before the cart and uses the quote total on the pay button', async ({ page }) => {
  const quotes: Array<Record<string, unknown>> = [];
  await page.route(`**/v1/public/feeds/${feedToken}/checkout/quote`, (route) => {
    quotes.push(route.request().postDataJSON());
    // Deliberately different from ticket price plus the catalog price.
    return route.fulfill({ json: { pricing: { subtotal: 2000, discount: 0, platform_fee: 0, total: 3456, currency: 'EUR' } } });
  });
  const widget = await openPicker(page);
  await widget.getByRole('button', { name: 'Increase quantity for Ticket' }).click();
  await widget.getByRole('button', { name: /Open cart/ }).click();
  const shop = widget.getByRole('dialog', { name: 'Add to your order' });
  await expect(shop).toBeVisible();
  await expect(widget.getByRole('dialog', { name: 'Your cart' })).toHaveCount(0);
  await expect(shop.getByRole('checkbox')).toHaveCount(0);
  await shop.getByRole('spinbutton', { name: 'Souvenir Blue' }).fill('1');
  await shop.getByRole('button', { name: /Back/ }).click();
  await widget.getByRole('button', { name: /Open cart/ }).click();
  await expect(shop.getByRole('spinbutton', { name: 'Souvenir Blue' })).toHaveValue('1');
  await expect(shop.getByRole('button', { name: 'Continue', exact: true })).toBeDisabled();
  await shop.getByRole('checkbox', { name: 'I am at least 18 years old' }).check();
  await shop.getByRole('button', { name: 'Continue', exact: true }).click();
  const cart = widget.getByRole('dialog', { name: 'Your cart' });
  await expect(cart.getByRole('listitem').filter({ hasText: 'Souvenir · Blue' })).toContainText('× 1');
  await expect(cart.getByRole('listitem').filter({ hasText: 'Souvenir · Blue' })).toContainText('€12');
  await expect(cart.getByText('€34.56')).toBeVisible();
  expect(quotes.find((quote) => quote.shop_items)).toMatchObject({ shop_items: [chosen] });
  await cart.getByRole('button', { name: 'Continue to payment', exact: true }).click();
  await expect(cart.getByRole('button', { name: 'Pay €34.56' })).toBeVisible();
});

for (const state of ['closed', 'sold out', 'expired']) {
  test(`skips the product step when ${state}`, async ({ page }) => {
    await page.route('**/checkout/quote', (route) => route.fulfill({ json: {} }));
    const widget = await openPicker(page, state);
    await widget.getByRole('button', { name: 'Increase quantity for Ticket' }).click();
    await widget.getByRole('button', { name: /Open cart/ }).click();
    await expect(widget.getByRole('heading', { name: 'Add to your order' })).toHaveCount(0);
    const cart = widget.getByRole('dialog', { name: 'Your cart' });
    await cart.getByRole('button', { name: 'Continue to payment', exact: true }).click();
    await expect(cart.getByRole('button', { name: 'Pay €20' })).toBeVisible();
  });
}

test('keeps quantities and the buyer form after a PUT shortage and retries with the current version', async ({ page }) => {
  await page.route('**/checkout/quote', (route) => route.fulfill({
    json: { pricing: { subtotal: 2000, discount: 0, platform_fee: 0, total: 3200, currency: 'EUR' } },
  }));
  await page.route(`**/v1/public/feeds/${feedToken}/checkout/start`, (route) => {
    expect(route.request().postDataJSON()).toMatchObject({ shop_items: [chosen], age_confirmed: true });
    return route.fulfill({ status: 409, json: {
      error: { code: 'shop.out_of_stock', details: { checkout_token: 'editable', lines_version: 3 } },
    } });
  });
  const replacements: Array<Record<string, unknown>> = [];
  await page.route('**/v1/public/checkout/editable/shop-items', (route) => {
    expect(route.request().method()).toBe('PUT');
    replacements.push(route.request().postDataJSON());
    if (replacements.length === 1) {
      return route.fulfill({ status: 409, json: { error: { code: 'shop.out_of_stock', details: {
        items: [{ variant_id: chosen.variant_id, requested: 1, available: 0 }],
      } } } });
    }
    return route.fulfill({ json: { lines_version: 6, pricing: { total: 2100, currency: 'EUR' } } });
  });
  await page.route('**/v1/public/checkout/editable', (route) => route.fulfill({
    json: { status: 'pending', checkout_token: 'editable', lines_version: 5 },
  }));
  const widget = await openPicker(page);
  await widget.getByRole('button', { name: 'Increase quantity for Ticket' }).click();
  await widget.getByRole('button', { name: /Open cart/ }).click();
  const shop = widget.getByRole('dialog', { name: 'Add to your order' });
  const qty = shop.getByRole('spinbutton', { name: 'Souvenir Blue' });
  await qty.fill('1');
  await shop.getByRole('checkbox').check();
  await shop.getByRole('button', { name: 'Continue', exact: true }).click();
  const cart = widget.getByRole('dialog', { name: 'Your cart' });
  await cart.getByRole('button', { name: 'Continue to payment', exact: true }).click();
  await cart.getByRole('textbox', { name: /email/i }).fill('buyer@example.test');
  await cart.getByRole('button', { name: 'Pay €32' }).click();
  await expect(qty).toHaveValue('1');
  await shop.getByRole('button', { name: 'Continue', exact: true }).click();
  await expect(qty).toHaveAttribute('max', '0');
  await expect(qty).toHaveValue('1');
  await expect(shop.getByRole('alert')).toContainText('There is insufficient stock');
  await shop.getByRole('button', { name: /Back/ }).click();
  await cart.getByRole('button', { name: 'Edit products' }).click();
  await expect(qty).toHaveValue('1');
  await expect(shop.getByRole('checkbox')).toBeChecked();
  await shop.getByRole('button', { name: 'Remove Souvenir Blue' }).click();
  await shop.getByRole('button', { name: 'Continue', exact: true }).click();
  await expect(cart.getByRole('button', { name: 'Pay €21' })).toBeVisible();
  await expect(cart.getByRole('textbox', { name: /email/i })).toHaveValue('buyer@example.test');
  expect(replacements).toMatchObject([
    { shop_items: [chosen], age_confirmed: true, lines_version: 3 },
    { shop_items: [], lines_version: 5 },
  ]);
});

test('sets Hebrew reading direction on the product step', async ({ page }, testInfo) => {
  const widget = await openPicker(page, 'available', 'he');
  await widget.getByRole('button', { name: 'Increase quantity for Ticket' }).click();
  await widget.getByRole('button', { name: /Open cart/ }).click();
  const shop = widget.getByRole('dialog', { name: 'הוספה להזמנה' });
  await expect(shop).toHaveCSS('direction', 'rtl');
  await expect(shop.getByRole('button', { name: '→ חזרה' })).toBeVisible();
  const screenshot = testInfo.outputPath('shop-rtl.png');
  await shop.screenshot({ path: screenshot });
  await testInfo.attach('Hebrew product step', { path: screenshot, contentType: 'image/png' });
});
