/**
 * store.ts — Pure wiring helpers for the WID-R1 purchase-loop integration.
 */
import type { Geometry, CategoryPrice, Tier, FeedSession, FeedEvent } from '../types.js';
import type { PublicGAItem } from './checkout.js';
import { buildSeatedLines, buildGaLine, emptyCart, type CartState } from './cart.js';

export type WidgetStage = 'selecting' | 'buyer-form' | 'redirecting' | 'paying' | 'order-status';

const CHECKOUT_TOKEN_KEY = 'arena_checkout_token';

/**
 * Storage key for one widget's checkout token.
 *
 * The key is SCOPED to the event (or, lacking an event id, the session) the
 * widget was mounted for, because `sessionStorage` is shared by the whole
 * origin: `tickets.arenasoldout.com` serves every promoter's every event from
 * one origin, so an unscoped key made a checkout started on one event page
 * resume on a different one — a buyer who finished an order and then opened
 * another event was shown their previous order's "payment succeeded" screen
 * instead of that event's ticket picker.
 *
 * An empty scope keeps the legacy unscoped key, so a single-event embed on a
 * customer's own domain behaves exactly as before.
 */
export function checkoutTokenKey(scope?: string | null): string {
  const s = (scope ?? '').trim();
  return s ? `${CHECKOUT_TOKEN_KEY}:${s}` : CHECKOUT_TOKEN_KEY;
}

export function saveCheckoutToken(
  token: string,
  storage: Storage = sessionStorage,
  scope?: string | null,
): void {
  try { storage.setItem(checkoutTokenKey(scope), token); } catch { /* unavailable */ }
}

export function restoreCheckoutToken(
  storage: Storage = sessionStorage,
  scope?: string | null,
): string | null {
  try { return storage.getItem(checkoutTokenKey(scope)); } catch { return null; }
}

export function clearCheckoutToken(
  storage: Storage = sessionStorage,
  scope?: string | null,
): void {
  try { storage.removeItem(checkoutTokenKey(scope)); } catch { /* ignore */ }
}

/** How long a checkout token is kept for another tab (a closed tab, a new window). */
export const DURABLE_CHECKOUT_TOKEN_MAX_AGE_MS = 60 * 60 * 1000;

/** `localStorage`, or null where it is missing or blocked (reading it can throw). */
function localStore(): Storage | null {
  try {
    return typeof localStorage === 'undefined' ? null : localStorage;
  } catch {
    return null;
  }
}

/**
 * localStorage key of the durable copy: the feed token AND the event (or
 * session) scope. localStorage outlives the tab and is shared by every page of
 * the origin, so an embed with no event or session id must not share one key
 * with every other feed's unscoped embed.
 */
export function durableCheckoutTokenKey(feed?: string | null, scope?: string | null): string {
  return `${CHECKOUT_TOKEN_KEY}:durable:${(feed ?? '').trim()}:${(scope ?? '').trim()}`;
}

/**
 * A copy of the checkout token in `localStorage`, with the time it was saved.
 * `sessionStorage` dies with the tab, so a buyer who closed the tab on the
 * payment page came back to a fresh picker while the order kept their places.
 * A new tab reads this copy, and only resumes an order that is still pending
 * (the caller checks that). Resuming never saves it again: the time limit
 * counts from the checkout, not from the last tab that looked at it.
 */
export function saveDurableCheckoutToken(
  token: string,
  feed: string | null | undefined,
  scope?: string | null,
  storage: Storage | null = localStore(),
  now: number = Date.now(),
): void {
  if (!storage) return;
  try { storage.setItem(durableCheckoutTokenKey(feed, scope), JSON.stringify({ token, saved_at: now })); } catch { /* unavailable */ }
}

/** The stored copy while it is younger than `maxAgeMs`; an old or broken entry is removed. */
export function restoreDurableCheckoutToken(
  feed: string | null | undefined,
  scope?: string | null,
  storage: Storage | null = localStore(),
  now: number = Date.now(),
  maxAgeMs: number = DURABLE_CHECKOUT_TOKEN_MAX_AGE_MS,
): string | null {
  if (!storage) return null;
  const key = durableCheckoutTokenKey(feed, scope);
  let raw: string | null;
  try { raw = storage.getItem(key); } catch { return null; }
  if (!raw) return null;
  try {
    const v = JSON.parse(raw) as { token?: unknown; saved_at?: unknown };
    const token = typeof v?.token === 'string' ? v.token.trim() : '';
    const savedAt = typeof v?.saved_at === 'number' ? v.saved_at : NaN;
    if (token && Number.isFinite(savedAt) && now - savedAt >= 0 && now - savedAt < maxAgeMs) return token;
  } catch { /* broken entry */ }
  clearDurableCheckoutToken(feed, scope, storage);
  return null;
}

/**
 * Removes the durable copy. With `onlyToken` the copy is removed only when it
 * holds that token: the copy is shared by every tab of the page, so another
 * tab may have stored its own order there since.
 */
export function clearDurableCheckoutToken(
  feed: string | null | undefined,
  scope?: string | null,
  storage: Storage | null = localStore(),
  onlyToken?: string,
): void {
  if (!storage) return;
  const key = durableCheckoutTokenKey(feed, scope);
  try {
    if (onlyToken !== undefined) {
      const raw = storage.getItem(key);
      if (!raw) return;
      let stored = '';
      try {
        const v = JSON.parse(raw) as { token?: unknown };
        stored = typeof v?.token === 'string' ? v.token.trim() : '';
      } catch { /* a broken entry belongs to nobody: keep it for restore to drop */ }
      if (stored !== onlyToken) return;
    }
    storage.removeItem(key);
  } catch { /* ignore */ }
}

/** How long after the payment a reload still shows the paid order. */
export const PAID_ORDER_MAX_AGE_MS = 60 * 60 * 1000;

/** The widget a paid order belongs to: one record per feed and checkout scope (event id, else session id). */
export interface PaidOrderMount {
  feed: string;
  scope: string;
  /** The mounted `session-id`, '' without one. */
  sessionId: string;
}

/** `sessionStorage`, or null where it is missing or blocked (reading it can throw). */
function tabStore(): Storage | null {
  try {
    return typeof sessionStorage === 'undefined' ? null : sessionStorage;
  } catch {
    return null;
  }
}

export function paidOrderKey(m: PaidOrderMount): string {
  return `arena_paid_order:${m.feed.trim()}:${m.scope.trim()}`;
}

function parsePaidOrder(raw: string | null): { token: string; paidAt: number; sessions: string[] } | null {
  try {
    const v = JSON.parse(raw ?? '') as { token?: unknown; paid_at?: unknown; sessions?: unknown } | null;
    const token = typeof v?.token === 'string' ? v.token.trim() : '';
    if (!token || typeof v?.paid_at !== 'number') return null;
    return { token, paidAt: v.paid_at, sessions: Array.isArray(v.sessions) ? v.sessions.map(String) : [] };
  } catch {
    return null;
  }
}

/**
 * Remembers a PAID order for this tab, so a reload shows the confirmation and
 * not an empty picker (the buyer would pay twice). Only the token, the time and
 * the dates (session ids: the mounted one and the order's own) are kept, and
 * only in `sessionStorage`: on a shared computer the next person must not find
 * the order. A record that already holds this token is left as it is, so a
 * reload never extends the hour.
 */
export function savePaidOrder(
  token: string,
  mount: PaidOrderMount,
  orderSession: string | null | undefined,
  storage: Storage | null = tabStore(),
  now: number = Date.now(),
): void {
  try {
    if (!storage || paidOrderToken(mount, storage) === token) return;
    const sessions = [mount.sessionId, orderSession].filter(Boolean);
    storage.setItem(paidOrderKey(mount), JSON.stringify({ token, paid_at: now, sessions }));
  } catch { /* unavailable */ }
}

/** The token the record holds, whatever its age and dates. */
export function paidOrderToken(mount: PaidOrderMount, storage: Storage | null = tabStore()): string | null {
  try {
    return parsePaidOrder(storage?.getItem(paidOrderKey(mount)) ?? null)?.token ?? null;
  } catch {
    return null;
  }
}

/**
 * The paid order's token within the hour. A page for one date gets it only when
 * the order was bought there or for that date; the record of other dates stays.
 * A broken, future or old record is removed.
 */
export function restorePaidOrder(
  mount: PaidOrderMount,
  storage: Storage | null = tabStore(),
  now: number = Date.now(),
): string | null {
  try {
    const raw = storage?.getItem(paidOrderKey(mount));
    if (!raw) return null;
    const v = parsePaidOrder(raw);
    if (v && now >= v.paidAt && now - v.paidAt < PAID_ORDER_MAX_AGE_MS) {
      return !mount.sessionId || v.sessions.includes(mount.sessionId) ? v.token : null;
    }
  } catch {
    return null;
  }
  clearPaidOrder(mount, storage);
  return null;
}

/** Removes the record; with `onlyToken` only while it holds that order. */
export function clearPaidOrder(
  mount: PaidOrderMount,
  storage: Storage | null = tabStore(),
  onlyToken?: string,
): void {
  try {
    if (!storage) return;
    if (onlyToken !== undefined && paidOrderToken(mount, storage) !== onlyToken) return;
    storage.removeItem(paidOrderKey(mount));
  } catch { /* ignore */ }
}

/** True for a date the organizer cancelled: it stays listed but cannot be bought. */
export function isSessionCancelled(s: FeedSession | null | undefined): boolean {
  return s?.status === 'cancelled';
}

/** True when the event has dates and every one of them was cancelled. */
export function allSessionsCancelled(ev: FeedEvent | null | undefined): boolean {
  return !!ev && ev.sessions.length > 0 && ev.sessions.every(isSessionCancelled);
}

/**
 * Pick the session the picker opens on when the event loads.
 *
 * Prefers the deep-linked session id (`session-id`, `?session=` of a QR for
 * one date), then the first non-cancelled session by start time. A deep link to
 * a cancelled date is not honoured: a buyer who scanned an old poster lands on
 * the next date that can be bought, not on a date that cannot. Unknown or
 * foreign ids fall through to the same choice. When every date was cancelled
 * there is nothing to open: the result is null and the widget shows the
 * "cancelled" notice instead of a picker (UXH-23).
 */
export function pickInitialSession(ev: FeedEvent, deepLinkId: string): FeedSession | null {
  if (deepLinkId) {
    const found = ev.sessions.find((s) => s.id === deepLinkId);
    if (found && !isSessionCancelled(found)) return found;
  }
  const upcoming = ev.sessions
    .filter((s) => !isSessionCancelled(s))
    .sort((a, b) => a.start_at.localeCompare(b.start_at));
  return upcoming[0] ?? null;
}

export function getCheckoutTokenFromSearch(search: string): string | null {
  const params = new URLSearchParams(search);
  const v = params.get('checkout_token');
  return v && v.trim() ? v.trim() : null;
}

/**
 * The query string without `checkout_token`, or null when it does not name this
 * order. The other parameters keep their exact text and order.
 */
export function searchWithoutCheckoutToken(search: string, token: string): string | null {
  if (getCheckoutTokenFromSearch(search) !== token) return null;
  const rest = search
    .replace(/^\?/, '')
    .split('&')
    .filter((p) => !new URLSearchParams(p).has('checkout_token'));
  return rest.length > 0 ? `?${rest.join('&')}` : '';
}

export function totalSelectionCount(
  selectedSeatKeys: ReadonlySet<string>,
  gaQuantities: ReadonlyMap<string, number>,
): number {
  let n = selectedSeatKeys.size;
  for (const q of gaQuantities.values()) n += q;
  return n;
}

export function buildGaItems(gaQuantities: ReadonlyMap<string, number>): PublicGAItem[] {
  const items: PublicGAItem[] = [];
  for (const [tierId, qty] of gaQuantities) {
    if (qty > 0) items.push({ tier_id: tierId, quantity: qty });
  }
  return items;
}

export interface BuildCartParams {
  selectedSeatKeys: ReadonlySet<string>;
  gaQuantities: ReadonlyMap<string, number>;
  session: FeedSession;
  seatCategoryIndex: ReadonlyMap<string, number>;
  categoryByCategoryIndex: ReadonlyMap<number, CategoryPrice>;
  tierById: ReadonlyMap<string, Tier>;
}

export function buildCartFromSelection({
  selectedSeatKeys, gaQuantities, session, seatCategoryIndex, categoryByCategoryIndex, tierById,
}: BuildCartParams): CartState {
  const lines = [];
  if (selectedSeatKeys.size > 0) {
    lines.push(...buildSeatedLines([...selectedSeatKeys], categoryByCategoryIndex, tierById, seatCategoryIndex));
  }
  for (const tier of session.tiers) {
    const qty = gaQuantities.get(tier.id) ?? 0;
    if (qty > 0) {
      lines.push(buildGaLine(tier.id, tier.id, tier.name, qty, tier.current_price ?? tier.price_amount, tier.currency));
    }
  }
  return { ...emptyCart(), lines };
}

export function buildSeatCategoryIndex(geometry: Geometry): Map<string, number> {
  const m = new Map<string, number>();
  for (const section of geometry.sections) {
    for (const row of section.rows) {
      for (const seat of row.seats) {
        m.set(seat.key, seat.category_index);
      }
    }
  }
  return m;
}

export function buildCategoryByIndex(categoryPrices: CategoryPrice[]): Map<number, CategoryPrice> {
  const m = new Map<number, CategoryPrice>();
  for (const cp of categoryPrices) m.set(cp.index, cp);
  return m;
}

export function buildTierById(tiers: Tier[]): Map<string, Tier> {
  const m = new Map<string, Tier>();
  for (const t of tiers) m.set(t.id, t);
  return m;
}

/**
 * True for a category that, by the server's own answer, owns no place: no
 * quantity (`capacity` explicitly null or 0) and nothing free (`available`
 * explicitly null or 0). On a session with a seat plan that is a price
 * category nobody painted seats into yet. It is not a General Admission
 * category: a quantity card for it would sell nothing. Fields the server did
 * not send (undefined, an older server) never make a tier placeless.
 */
export function isPlacelessTier(t: Tier): boolean {
  const noQuantity = t.capacity === null || t.capacity === 0;
  const nothingFree = t.available === null || t.available === 0;
  return noQuantity && nothingFree;
}

/**
 * Identify GA tiers: session tiers that are NOT referenced in category_prices
 * (extra_categories are folded into it) and own places of their own.
 * These should render as always-visible GA tier cards under the seat map.
 */
export function identifyGaTiers(sessionTiers: Tier[], categoryPrices: CategoryPrice[]): Tier[] {
  const seatedTierIds = new Set(categoryPrices.map((cp) => cp.tier_id).filter(Boolean));
  return sessionTiers.filter((t) => !seatedTierIds.has(t.id) && !isPlacelessTier(t));
}

/**
 * The price-category legend of the selected session, in sort order. Once the
 * schema has given the tiers their colours, a tier with no colour of its own
 * that owns no place is left out: it has no seat on the map and no quantity
 * card, so the legend would show a category nobody can buy.
 */
export function legendTiersOf(sessionTiers: readonly Tier[], tierColors: ReadonlyMap<string, string>): Tier[] {
  const sorted = [...sessionTiers].sort((a, b) => a.sort_order - b.sort_order);
  if (tierColors.size === 0) return sorted;
  return sorted.filter((t) => tierColors.has(t.id) || !isPlacelessTier(t));
}

/**
 * Seated categories of a session with a seat map: the session tiers that
 * category_prices refer to. They have no quantity card (a seat is taken by
 * choosing it on the plan), so without a card of their own a free seated
 * category is invisible next to the paid cards.
 */
export function seatedTiersOf(sessionTiers: Tier[], categoryPrices: CategoryPrice[]): Tier[] {
  const seatedIds = new Set(categoryPrices.map((cp) => cp.tier_id).filter(Boolean));
  return sessionTiers.filter((t) => seatedIds.has(t.id));
}

/** True when every one of the tiers is free at the moment (effective price 0). */
export function tiersAreFree(tiers: Tier[]): boolean {
  return tiers.length > 0 && tiers.every((t) => (t.current_price ?? t.price_amount) === 0);
}

/**
 * GA tiers of a PLAN-LESS session, or null when the session has a schema.
 *
 * A session without `schema_url` never mounts the seat map, so the
 * schema-loaded callback that normally calls identifyGaTiers never fires.
 * Without a schema there are no seated categories at all: every tier of the
 * session is a general-admission tier and must render as a quantity card.
 * Returning null (not []) for a session WITH a schema tells the caller to
 * leave the schema-driven state alone.
 */
export function planlessGaTiers(
  session: { schema_url?: string | null; tiers?: Tier[] | null } | null | undefined,
): Tier[] | null {
  if (!session || session.schema_url) return null;
  return session.tiers ?? [];
}

/**
 * First GA tier a buyer can actually take now: open, inside its sale window,
 * with at least one place left. Used to preselect quantity 1 so the sticky
 * cart bar is visible at once. `available` null/undefined means the session
 * reports no per-category places, so `capacity` (when 0) is the only bound.
 */
export function firstPurchasableGaTier(tiers: readonly Tier[], now: number = Date.now()): Tier | null {
  for (const t of tiers) {
    if (t.is_open === false) continue;
    if (typeof t.available === 'number') {
      if (t.available <= 0) continue;
    } else if (t.capacity === 0) {
      continue;
    }
    if (t.sale_window_start && Date.parse(t.sale_window_start) > now) continue;
    if (t.sale_window_end && Date.parse(t.sale_window_end) <= now) continue;
    return t;
  }
  return null;
}

/**
 * Decides the one-time GA preselection. Returns the quantities map to apply,
 * or null when nothing should change (nothing GA, a selection already exists,
 * or no tier is purchasable).
 */
export function gaPreselection(
  tiers: readonly Tier[],
  currentGa: ReadonlyMap<string, number>,
  seatCount: number,
  now: number = Date.now(),
): Map<string, number> | null {
  if (seatCount > 0) return null;
  for (const q of currentGa.values()) if (q > 0) return null;
  const tier = firstPurchasableGaTier(tiers, now);
  if (!tier) return null;
  return new Map([[tier.id, 1]]);
}

/**
 * A GA area that renders as a clickable polygon on the seat map (AB-40D).
 *
 * The widget spec (08_architecture/16_ticket_widget_ux_and_technology_ru.md
 * §11) mandates "одна поверхность, ноль переключателей" — GA areas with a
 * hit-test polygon are rendered directly on the hall map alongside the
 * seats, and clicking one opens the same inline quantity picker used by the
 * always-visible GA tier cards for GA-only plans.
 */
export interface GaArea {
  categoryIndex: number;
  name: string;
  color: string;
  /** Declared bulk capacity from geometry (upper bound of the quantity picker). */
  capacity: number;
  /** Canvas-space polygon vertices. Always non-empty for entries returned here. */
  polygon: import('../types.js').GeometryPoint[];
  /** Resolved tier — the id, name, price, currency needed to build a cart line. */
  tierId: string;
  tierName: string;
  priceAmount: number;
  currency: string;
}

/**
 * Extract GA categories that render as clickable polygons on the seat map.
 *
 * Skips GA categories without a polygon: those are the hand-entered
 * GA-only path (AB-40 C1) and render as an always-visible tier card
 * beneath the map instead. Also skips GA categories that have no resolved
 * tier binding (no price to charge for the reservation).
 */
export function identifyGaAreas(
  geometry: Geometry,
  categoryPrices: CategoryPrice[],
): GaArea[] {
  const cpByIndex = new Map<number, CategoryPrice>();
  for (const cp of categoryPrices) cpByIndex.set(cp.index, cp);
  const areas: GaArea[] = [];
  for (const cat of geometry.categories) {
    if (cat.kind !== 'general_admission') continue;
    if (!cat.polygon || cat.polygon.length < 3) continue;
    const cp = cpByIndex.get(cat.index);
    if (!cp || !cp.tier_id) continue;
    areas.push({
      categoryIndex: cat.index,
      // The session's category name (legend, cart) wins over the plan's own.
      name: cp.tier_name || cat.name,
      color: cp.color || cat.color || '#4f46e5',
      capacity: cat.capacity ?? 0,
      polygon: cat.polygon,
      tierId: cp.tier_id,
      tierName: cp.tier_name || cat.name,
      priceAmount: cp.current_price ?? cp.price_amount ?? 0,
      currency: cp.currency ?? '',
    });
  }
  return areas;
}
