/**
 * The block "Shop at the event" of the event card (spec 71, section 5). No React here.
 *
 * The list of products an event sells with its tickets is one list: the editor keeps a draft of it, the order of
 * the array is the display order, and one Save replaces the whole list under the version the editor loaded.
 */
import { ApiError } from "@/lib/api/http";
import type { EventShopOffer, EventShopOffers, EventShopOffersReplaceRequest, ShopProduct } from "@/lib/api/types";
import type { MessageKey } from "@/lib/i18n/en";
import type { ShopMode } from "@/lib/shopModule";

/** At most this many products per event (the server refuses more with `event_shop.too_many_offers`). */
export const MAX_OFFERS = 20;
export const DEFAULT_MAX_PER_ORDER = 6;
export const MIN_PER_ORDER = 1;
export const MAX_PER_ORDER = 99;
/** 24 hours. */
export const DEFAULT_CUTOFF_MINUTES = 1440;
/** 30 days. */
export const MAX_CUTOFF_MINUTES = 43200;

/**
 * The block is for a person who may edit the event and read the shop, in an organization that has the shop
 * module today. A closed module (only the orders are left) offers nothing to choose from.
 */
export function canShowShopOffers(can: (permission: string) => boolean, shopMode: ShopMode): boolean {
  return shopMode === "full" && can("event.update") && can("shop.read");
}

// ─── The purchase deadline: a number and a unit ──────────────────────────────

export type CutoffUnit = "minutes" | "hours" | "days";

export interface CutoffParts {
  value: number;
  unit: CutoffUnit;
}

const UNIT_MINUTES: Record<CutoffUnit, number> = { minutes: 1, hours: 60, days: 1440 };

/**
 * The stored minutes as the largest whole unit: 2880 is 2 days, 1500 is 25 hours, 0 is 0 hours. A value that is
 * not a whole number of hours (another client may store one) is shown in minutes, so nothing is rounded away.
 */
export function cutoffToParts(minutes: number): CutoffParts {
  if (!Number.isFinite(minutes) || minutes <= 0) return { value: 0, unit: "hours" };
  if (minutes % 1440 === 0) return { value: minutes / 1440, unit: "days" };
  if (minutes % 60 === 0) return { value: minutes / 60, unit: "hours" };
  return { value: minutes, unit: "minutes" };
}

/** The minutes of a typed number and unit, or null when the number is not a whole number inside the allowed range. */
export function partsToCutoff(value: number, unit: CutoffUnit): number | null {
  if (!Number.isInteger(value) || value < 0) return null;
  const minutes = value * UNIT_MINUTES[unit];
  return minutes > MAX_CUTOFF_MINUTES ? null : minutes;
}

/** A typed limit per order: a whole number from 1 to 99, else null. */
export function parsePerOrder(text: string): number | null {
  if (!/^\d{1,3}$/.test(text.trim())) return null;
  const n = Number(text);
  return n >= MIN_PER_ORDER && n <= MAX_PER_ORDER ? n : null;
}

// ─── The draft ───────────────────────────────────────────────────────────────

export interface OfferDraft {
  product_id: string;
  max_per_order: number;
  cutoff_minutes: number;
}

export function draftsFromServer(data: EventShopOffers): OfferDraft[] {
  return [...data.offers]
    .sort((a, b) => a.position - b.position)
    .map((o) => ({ product_id: o.product_id, max_per_order: o.max_per_order, cutoff_minutes: o.cutoff_minutes }));
}

export function addOffer(list: readonly OfferDraft[], productId: string): OfferDraft[] {
  if (list.length >= MAX_OFFERS || list.some((o) => o.product_id === productId)) return [...list];
  return [...list, { product_id: productId, max_per_order: DEFAULT_MAX_PER_ORDER, cutoff_minutes: DEFAULT_CUTOFF_MINUTES }];
}

export function removeOffer(list: readonly OfferDraft[], productId: string): OfferDraft[] {
  return list.filter((o) => o.product_id !== productId);
}

/** Moves one product a place up (-1) or down (1). Out of range, nothing moves. */
export function moveOffer(list: readonly OfferDraft[], productId: string, step: -1 | 1): OfferDraft[] {
  const from = list.findIndex((o) => o.product_id === productId);
  const to = from + step;
  if (from < 0 || to < 0 || to >= list.length) return [...list];
  const next = [...list];
  [next[from], next[to]] = [next[to], next[from]];
  return next;
}

export function updateOffer(list: readonly OfferDraft[], productId: string, patch: Partial<Omit<OfferDraft, "product_id">>): OfferDraft[] {
  return list.map((o) => (o.product_id === productId ? { ...o, ...patch } : o));
}

/** Whether the draft differs from the list the server holds (order counts). */
export function isDirty(draft: readonly OfferDraft[], saved: readonly OfferDraft[]): boolean {
  if (draft.length !== saved.length) return true;
  return draft.some((o, i) => o.product_id !== saved[i].product_id || o.max_per_order !== saved[i].max_per_order || o.cutoff_minutes !== saved[i].cutoff_minutes);
}

export function toRequest(draft: readonly OfferDraft[]): EventShopOffersReplaceRequest {
  return {
    offers: draft.map((o) => ({ product_id: o.product_id, max_per_order: o.max_per_order, cutoff_minutes: o.cutoff_minutes })),
  };
}

/** The shop's active physical products the person has not chosen yet (the shop's own order). */
export function choosableProducts(products: readonly ShopProduct[], chosen: readonly OfferDraft[]): ShopProduct[] {
  const taken = new Set(chosen.map((o) => o.product_id));
  return products.filter((p) => p.kind === "physical" && p.status === "active" && !taken.has(p.id));
}

// ─── What the server says about an offer ─────────────────────────────────────

export type UnsellableReason = NonNullable<EventShopOffer["unsellable_reason"]>;

const REASON_KEYS: Record<UnsellableReason, MessageKey> = {
  module_closed: "eventShop.reason.moduleClosed",
  shop_disabled: "eventShop.reason.shopDisabled",
  currency_mismatch: "eventShop.reason.currencyMismatch",
  product_archived: "eventShop.reason.productArchived",
  product_not_physical: "eventShop.reason.productNotPhysical",
  out_of_stock: "eventShop.reason.outOfStock",
};

/** The plain-language line of a reason, or null when the offer sells (or the reason is one this web does not know). */
export function unsellableKey(reason: EventShopOffer["unsellable_reason"] | undefined): MessageKey | null {
  if (reason === null || reason === undefined) return null;
  return Object.prototype.hasOwnProperty.call(REASON_KEYS, reason) ? REASON_KEYS[reason] : "eventShop.reason.other";
}

/** The lowest and the highest price of the offer's variants, in minor units; null when it has no variant. */
export function priceRange(offer: Pick<EventShopOffer, "variants">): { min: number; max: number } | null {
  if (offer.variants.length === 0) return null;
  const prices = offer.variants.map((v) => v.price_minor);
  return { min: Math.min(...prices), max: Math.max(...prices) };
}

/** The list changed elsewhere (409 `event_shop.changed`, or a save sent without the version): reload, do not retry. */
export function isOffersChanged(err: unknown): boolean {
  return err instanceof ApiError && (err.code === "event_shop.changed" || err.code === "event_shop.version_required");
}
