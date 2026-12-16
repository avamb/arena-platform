import { ApiError, putCheckoutShopItems } from '../api.js';
import type { CheckoutQuoteResponse, PublicShopItem } from '../lib/checkout.js';
import type { ShopCartLine, ShopOffers } from './types.js';

export function offersForSession(offers: ShopOffers | null, sessionId: string, now = Date.now()): ShopOffers | null {
  const items = offers?.items.flatMap((offer) => {
    if (!offer.sessions.some((session) => session.session_id === sessionId && Date.parse(session.order_until) > now)) return [];
    const variants = offer.variants.filter((variant) => Math.min(offer.max_per_order, variant.available) > 0);
    return variants.length ? [{ ...offer, variants }] : [];
  });
  return offers && items?.length ? { ...offers, items } : null;
}

/** The variant's name; empty for the single default variant, which the buyer never sees. */
export const variantLabel = (title: string): string => (title.trim() === 'Default Title' ? '' : title.trim());

export function shopCartLines(offers: ShopOffers, items: PublicShopItem[]): ShopCartLine[] {
  return offers.items.flatMap((offer) => offer.variants.flatMap((variant) => {
    const item = items.find((item) => item.variant_id === variant.id);
    return item ? [{
      variantId: variant.id,
      title: [offer.title, variantLabel(variant.title)].filter(Boolean).join(' · '),
      qty: item.qty,
      unitPrice: variant.price_minor,
    }] : [];
  }));
}

export interface ShopEdit {
  token: string;
  version: number | null;
}

function readVersion(data: { lines_version?: unknown }): number | null {
  const version = data.lines_version;
  return typeof version === 'number' && Number.isSafeInteger(version) && version >= 0 ? version : null;
}

export function shopEditAfterRefusal(error: ApiError, current: ShopEdit | null): ShopEdit | null {
  // A refusal can occur before any checkout was created. Only an existing
  // editable checkout can accept a replacement.
  const token = error.details.checkout_token ?? current?.token;
  return typeof token === 'string' && token ? { token, version: readVersion(error.details) } : null;
}

export async function replaceShopItems(
  edit: ShopEdit,
  items: PublicShopItem[],
  ageConfirmed: boolean,
  apiBase: string,
  readCheckout: (token: string) => Promise<CheckoutQuoteResponse>,
) {
  let version = edit.version;
  if (version === null) {
    const snapshot = await readCheckout(edit.token);
    version = readVersion(snapshot);
    if (snapshot.checkout_token !== edit.token || version === null) {
      throw new Error('Checkout quote has no matching token or version');
    }
  }
  const response = await putCheckoutShopItems(
    edit.token, { shop_items: items, age_confirmed: ageConfirmed, lines_version: version }, apiBase,
  );
  if (readVersion(response) === null) throw new Error('Checkout replacement has no version');
  return response;
}

export function shopCartPricing({ pricing, shop }: CheckoutQuoteResponse): CheckoutQuoteResponse['pricing'] {
  if (!pricing || !shop || !Number.isSafeInteger(shop.total) || !shop.currency) {
    throw new Error('Shop quote has no combined total');
  }
  return { ...pricing, total: shop.total, currency: shop.currency };
}

export function stockLimits(details: Record<string, unknown>): Record<string, number> {
  const limits: Array<[string, number]> = [];
  if (!Array.isArray(details.items)) return {};
  for (const item of details.items as unknown[]) {
    if (!item || typeof item !== 'object') continue;
    const { variant_id, available } = item as Record<string, unknown>;
    if (typeof variant_id === 'string' && typeof available === 'number' && Number.isSafeInteger(available) && available >= 0) {
      limits.push([variant_id, available]);
    }
  }
  return Object.fromEntries(limits);
}
