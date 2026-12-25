/**
 * priceChange.ts — the total the buyer saw and the total the platform asks for.
 *
 * checkout/start carries `expected_total`: the total on the sheet, in minor
 * units. When the platform prices the cart otherwise it answers 409
 * `checkout.price_changed`, holds nothing and names its total; the sheet then
 * shows that one, and only the buyer's next "Pay" sends it.
 */

import { ApiError } from '../api.js';
import { cartServiceFee, cartTotal, type CartLineItem } from './cart.js';
import { sheetAmounts, type PromoQuote, type SheetAmounts } from './promo.js';

export interface Total {
  total: number;
  currency: string;
}

/** The platform's total, for the exact sheet (`key`) it was refused on. */
export interface PriceFix extends Total {
  key: string;
}

/** The new total from a 409 `checkout.price_changed`, or null for any other error. */
export function priceFixFrom(err: unknown, key: string): PriceFix | null {
  if (!(err instanceof ApiError) || err.code !== 'checkout.price_changed') return null;
  const { actual_total: total, currency } = err.details;
  return Number.isSafeInteger(total) && (total as number) >= 0 && typeof currency === 'string' && currency
    ? { key, total: total as number, currency }
    : null;
}

/**
 * What to keep when `next` arrives while the sheet is at `key`: the answer for
 * a cart the buyer has left never takes the place of the current cart's total.
 */
export function keepPriceFix(current: PriceFix | null, next: PriceFix | null, key: string): PriceFix | null {
  return next && (next.key === key || current?.key !== key) ? next : current;
}

/**
 * The money rows of the order sheet. A quote of this very cart (promo code,
 * mailing tick) is printed as it came; `shop` is the platform's price of a cart
 * with goods, its total holds both. `fix` leaves the total alone: the platform
 * named no parts of it.
 */
export function shownAmounts(
  lines: CartLineItem[],
  feePercent: string | null | undefined,
  quote: PromoQuote | null,
  cartKey: string,
  shop: (Total & { subtotal?: number; discount?: number; platform_fee?: number }) | null,
  fix: Total | null = null,
): SheetAmounts {
  if (fix) {
    const { total, currency } = fix;
    return { subtotal: total, discount: 0, fee: 0, total, currency, discounted: false };
  }
  const list = cartTotal(lines);
  const tickets = sheetAmounts(
    { subtotal: list.amount, fee: cartServiceFee(list.amount, feePercent), currency: list.currency },
    quote,
    cartKey,
  );
  return shop
    ? {
        subtotal: shop.subtotal ?? tickets.subtotal,
        discount: shop.discount ?? tickets.discount,
        fee: shop.platform_fee ?? tickets.fee,
        total: shop.total,
        currency: shop.currency,
        discounted: shop.discount !== undefined || tickets.discounted,
      }
    : tickets;
}
