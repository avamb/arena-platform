import { expect, test, type Page } from '@playwright/test';
import type { components } from '../../backend/openapi/clients/ts/index.js';
import { shopError, shopPricing, shopVariantId, ticketPricing } from './fixtures/shop-checkout.js';

type Quote = components['schemas']['PublicFeedCheckoutQuoteResponse'];
type Replacement = components['schemas']['PublicCheckoutShopItemsResponse'];
const feedToken = 'palac-feed-token';
const eventId = 'event-palac-akropolis';
const sessionId = 'palac-session-1';
const chosen = { session_id: sessionId, variant_id: shopVariantId, qty: 1 };

async function openPicker(page: Page, availability = 'available', locale = 'en', {
  minAge = 18 as number | null, ticketPrice = 2000, productPrice = 1200,
} = {}) {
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
      shop_offers: availability === 'closed' ? null : { age_gate_min_age: minAge, currency: 'EUR', items: [{
        product_id: 'product-1', title: 'Souvenir', description: 'Test product', image_url: null,
        max_per_order: 2, variants: [{
          id: shopVariantId, title: 'Blue', price_minor: productPrice, available: availability === 'sold out' ? 0 : 2,
        }],
        sessions: [{
          session_id: sessionId, order_until: availability === 'expired' ? '2000-01-01T00:00:00Z' : start,
        }],
      }] },
      sessions: [{ id: sessionId, start_at: start, end_at: start, capacity_total: 20, status: 'published',
        admission_mode: 'general_admission', buyer_fields: [], service_fee_percent: '0', tiers: [{
          id: 'tier-1', name: 'Ticket', pricing_mode: ticketPrice === 0 ? 'free' : 'fixed', price_amount: ticketPrice, currency: 'EUR',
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
    const json = { pricing: ticketPricing(), shop: shopPricing(2000, 1456), promo_applied: false } satisfies Quote;
    return route.fulfill({ json });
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
  await expect(cart.getByRole('listitem').filter({ hasText: 'Souvenir · Blue' })).toContainText('€12.00');
  await expect(cart.getByText('€34.56')).toBeVisible();
  expect(quotes.find((quote) => quote.shop_items)).toMatchObject({ shop_items: [chosen], age_confirmed: true });
  await cart.getByRole('button', { name: 'Continue to payment', exact: true }).click();
  await expect(cart.getByRole('button', { name: 'Pay €34.56' })).toBeVisible();
});

for (const state of ['closed', 'sold out', 'expired']) {
  test(`skips the product step when ${state}`, async ({ page }) => {
    await page.route('**/checkout/quote', (route) => route.fulfill({
      json: { pricing: ticketPricing(), promo_applied: false } satisfies Quote,
    }));
    const widget = await openPicker(page, state);
    await widget.getByRole('button', { name: 'Increase quantity for Ticket' }).click();
    await widget.getByRole('button', { name: /Open cart/ }).click();
    await expect(widget.getByRole('heading', { name: 'Add to your order' })).toHaveCount(0);
    const cart = widget.getByRole('dialog', { name: 'Your cart' });
    await cart.getByRole('button', { name: 'Continue to payment', exact: true }).click();
    await expect(cart.getByRole('button', { name: 'Pay €20.00' })).toBeVisible();
  });
}

test('keeps quantities and the buyer form after a PUT shortage and retries with the current version', async ({ page }) => {
  await page.route('**/checkout/quote', (route) => {
    const request = route.request().postDataJSON();
    if (request.checkout_token) {
      expect(request).toEqual({ session_id: sessionId, checkout_token: 'editable' });
      return route.fulfill({ json: {
        checkout_token: 'editable', lines_version: 5, pricing: ticketPricing(2000, 100),
        shop: shopPricing(2100, 1200), promo_applied: false,
      } satisfies Quote });
    }
    return route.fulfill({ json: {
      pricing: ticketPricing(), shop: shopPricing(2000, 1200), promo_applied: false,
    } satisfies Quote });
  });
  await page.route(`**/v1/public/feeds/${feedToken}/checkout/start`, (route) => {
    expect(route.request().postDataJSON()).toMatchObject({ shop_items: [chosen], age_confirmed: true });
    return route.fulfill({ status: 409, json: shopError(
      'checkout.shop_items_changed', 'This checkout is already open. Review its products before continuing.',
      { checkout_token: 'editable', lines_version: 3 },
    ) });
  });
  const replacements: Array<Record<string, unknown>> = [];
  await page.route('**/v1/public/checkout/editable/shop-items', (route) => {
    expect(route.request().method()).toBe('PUT');
    replacements.push(route.request().postDataJSON());
    if (replacements.length === 1) {
      return route.fulfill({ status: 409, json: shopError('shop.out_of_stock', 'Not enough products in stock.', {
        items: [{ variant_id: chosen.variant_id, requested: 1, available: 0 }],
      }) });
    }
    return route.fulfill({ json: {
      lines_version: 6, pricing: ticketPricing(2000, 100), shop: shopPricing(2100, 0, false),
    } satisfies Replacement });
  });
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
  await cart.getByRole('button', { name: 'Pay €32.00' }).click();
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
  await expect(cart.getByRole('button', { name: 'Pay €21.00' })).toBeVisible();
  await expect(cart.getByRole('textbox', { name: /email/i })).toHaveValue('buyer@example.test');
  expect(replacements).toMatchObject([
    { shop_items: [chosen], age_confirmed: true, lines_version: 3 },
    { shop_items: [], age_confirmed: true, lines_version: 5 },
  ]);
});

for (const [code, message] of [
  ['shop.invalid_item', 'A product is no longer available. Remove it to continue.'],
  ['shop.invalid_items', 'Reduce the quantities or remove a product to continue.'],
]) {
  test(`explains ${code} and lets the buyer remove the product`, async ({ page }) => {
    await page.route('**/checkout/quote', (route) => route.request().postDataJSON().shop_items?.length
      ? route.fulfill({ status: 422, json: shopError(code, 'The product selection was refused.') })
      : route.fulfill({ json: { pricing: ticketPricing(), promo_applied: false } satisfies Quote }));
    const widget = await openPicker(page, 'available', 'en', { minAge: null });
    await widget.getByRole('button', { name: 'Increase quantity for Ticket' }).click();
    await widget.getByRole('button', { name: /Open cart/ }).click();
    const shop = widget.getByRole('dialog', { name: 'Add to your order' });
    await shop.getByRole('spinbutton', { name: 'Souvenir Blue' }).fill('1');
    await shop.getByRole('button', { name: 'Continue', exact: true }).click();
    await expect(shop.getByRole('alert')).toContainText(message);
    await shop.getByRole('button', { name: 'Remove Souvenir Blue' }).click();
    await shop.getByRole('button', { name: 'Continue', exact: true }).click();
    const cart = widget.getByRole('dialog', { name: 'Your cart' });
    await expect(cart).toBeVisible();
    await expect(cart.getByText('Souvenir · Blue')).toHaveCount(0);
  });
}

test('shows a zero-price product and explains the free mixed cart refusal at start', async ({ page }) => {
  await page.route('**/checkout/quote', (route) => route.fulfill({
    json: {
      pricing: ticketPricing(0), promo_applied: false,
      shop: route.request().postDataJSON().shop_items?.length ? shopPricing(0, 0) : undefined,
    } satisfies Quote,
  }));
  await page.route('**/checkout/start', (route) => {
    expect(route.request().postDataJSON()).toMatchObject({ shop_items: [chosen] });
    return route.fulfill({ status: 422, json: shopError(
      'checkout.free_shop_cart_unavailable', 'To complete a free order, remove the products and continue with your tickets.',
    ) });
  });
  const widget = await openPicker(page, 'available', 'en', { minAge: null, ticketPrice: 0, productPrice: 0 });
  await widget.getByRole('button', { name: 'Increase quantity for Ticket' }).click();
  await widget.getByRole('button', { name: /Open cart/ }).click();
  const shop = widget.getByRole('dialog', { name: 'Add to your order' });
  await shop.getByRole('spinbutton', { name: 'Souvenir Blue' }).fill('1');
  await shop.getByRole('button', { name: 'Continue', exact: true }).click();
  const cart = widget.getByRole('dialog', { name: 'Your cart' });
  await expect(cart.getByRole('listitem').filter({ hasText: 'Souvenir · Blue' })).toContainText('€0.00');
  await cart.getByRole('button', { name: 'Continue to payment', exact: true }).click();
  await cart.getByRole('textbox', { name: /email/i }).fill('buyer@example.test');
  await cart.getByRole('button', { name: 'Continue to payment', exact: true }).click();
  await expect(shop.getByRole('alert')).toContainText('Remove the products to get your free tickets.');
  await shop.getByRole('button', { name: 'Skip', exact: true }).click();
  await expect(cart.getByText('Souvenir · Blue')).toHaveCount(0);
  await expect(cart.getByRole('textbox', { name: /email/i })).toHaveValue('buyer@example.test');
});

test('asks for the minimum age from the quote refusal and sends the confirmation', async ({ page }) => {
  await page.route('**/checkout/quote', (route) => {
    const body = route.request().postDataJSON();
    if (!body.shop_items?.length) {
      return route.fulfill({ json: { pricing: ticketPricing(), promo_applied: false } satisfies Quote });
    }
    if (body.age_confirmed !== true) {
      return route.fulfill({ status: 422, json: shopError(
        'shop.age_confirmation_required', 'Confirm that you meet the minimum age.', { age_gate_min_age: 21 },
      ) });
    }
    return route.fulfill({ json: {
      pricing: ticketPricing(), shop: { ...shopPricing(2000, 1200), age_gate_min_age: 21 }, promo_applied: false,
    } satisfies Quote });
  });
  const widget = await openPicker(page, 'available', 'en', { minAge: null });
  await widget.getByRole('button', { name: 'Increase quantity for Ticket' }).click();
  await widget.getByRole('button', { name: /Open cart/ }).click();
  const shop = widget.getByRole('dialog', { name: 'Add to your order' });
  const next = shop.getByRole('button', { name: 'Continue', exact: true });
  await shop.getByRole('spinbutton', { name: 'Souvenir Blue' }).fill('1');
  await next.click();
  await expect(shop.getByRole('alert')).toContainText('Confirm that you meet the minimum age');
  await expect(next).toBeDisabled();
  await shop.getByRole('checkbox', { name: 'I am at least 21 years old' }).check();
  await next.click();
  await expect(widget.getByRole('dialog', { name: 'Your cart' }).getByText('€32.00')).toBeVisible();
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
