import { ApiError, getCheckoutStatus, putCheckoutShopItems } from '../api.js';
import type { PublicShopItem } from '../lib/checkout.js';
import type { ShopCartLine, ShopOffers } from './types.js';

export function offersForSession(offers: ShopOffers | null, sessionId: string, now = Date.now()): ShopOffers | null {
  const items = offers?.items.flatMap((offer) => {
    if (!offer.sessions.some((session) => session.session_id === sessionId && Date.parse(session.order_until) > now)) return [];
    const variants = offer.variants.filter((variant) => Math.min(offer.max_per_order, variant.available) > 0);
    return variants.length ? [{ ...offer, variants }] : [];
  });
  return offers && items?.length ? { ...offers, items } : null;
}

export function shopCartLines(offers: ShopOffers, items: PublicShopItem[]): ShopCartLine[] {
  return offers.items.flatMap((offer) => offer.variants.flatMap((variant) => {
    const item = items.find((item) => item.variant_id === variant.id);
    return item ? [{
      variantId: variant.id,
      title: [offer.title, variant.title].filter(Boolean).join(' · '),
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
  const token = current?.token ?? error.details.checkout_token;
  return typeof token === 'string' && token ? { token, version: readVersion(error.details) } : null;
}

export async function replaceShopItems(edit: ShopEdit, items: PublicShopItem[], ageConfirmed: boolean, apiBase: string) {
  let version = edit.version;
  if (version === null) {
    const status = await getCheckoutStatus(edit.token, apiBase);
    if (status.status !== 'pending') {
      throw new ApiError('Checkout is no longer editable', { status: 409, code: 'checkout.payment_in_progress' });
    }
    version = readVersion(status as typeof status & { lines_version?: number });
    if (version === null) throw new Error('Checkout status has no lines_version');
  }
  const response = await putCheckoutShopItems(
    edit.token, { shop_items: items, age_confirmed: ageConfirmed, lines_version: version }, apiBase,
  );
  if (readVersion(response) === null || !Number.isSafeInteger(response.pricing?.total) || !response.pricing.currency) {
    throw new Error('Checkout replacement has no version or total');
  }
  return response;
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
