import type { ShopProduct, ShopSale, ShopSaleCreate, ShopSettings, ShopVariant } from "@/lib/api/types";
import { instantToWall, wallToInstant } from "@/lib/saleTimes";
import { moneyInput, parseMoney, shopZoneFor } from "@/lib/shop";

export function saleZone(settings: ShopSettings): string {
  return settings.timezone ?? shopZoneFor(settings.country_iso2) ?? "UTC";
}

export function saleDateText(iso: string, zone: string, locale: string): string {
  return new Intl.DateTimeFormat(locale, {
    dateStyle: "medium", timeStyle: "short", timeZone: zone,
  }).format(new Date(iso));
}

export function saleWall(iso: string | null | undefined, zone: string): string {
  const wall = iso ? instantToWall(iso, zone) : null;
  return wall ? `${wall.day}T${wall.time}` : "";
}

function saleInstant(value: string, original: string | null | undefined, zone: string): string | null {
  // Keep the original seconds and offset choice when the time has not been edited.
  if (original && value === saleWall(original, zone)) return original;
  const [day, time] = value.split("T");
  return day && time ? wallToInstant(day, time, zone) : null;
}

export interface SaleDraft {
  title: string;
  kind: "percent" | "fixed_price";
  percent: string;
  scope: "all" | "selected";
  products: string[];
  prices: Record<string, { product: string; value: string }>;
  start: string;
  startInstant: string | null;
  end: string;
  countdown: boolean;
  badge: string;
  page: boolean;
  slug: string;
  pageTitle: string;
  pageBody: string;
  image: string | null;
}

export function saleDraft(saved: ShopSale | null, zone: string, currency: string, now: number): SaleDraft {
  const items = saved?.items ?? [];
  const start = saved ? saved.starts_at ?? null : new Date(now).toISOString();
  return {
    title: saved?.title ?? "",
    kind: saved?.discount_kind ?? "percent",
    percent: saved?.percent == null ? "" : String(saved.percent),
    scope: saved?.scope ?? "all",
    products: items.filter((item) => item.variant_id == null).map((item) => item.product_id),
    prices: Object.fromEntries(items.flatMap((item) => item.variant_id == null || item.price_minor == null
      ? [] : [[item.variant_id, { product: item.product_id, value: moneyInput(item.price_minor, currency) }]])),
    start: saleWall(start, zone),
    startInstant: start,
    end: saleWall(saved?.ends_at, zone),
    countdown: saved?.show_countdown ?? true,
    badge: saved?.badge_text ?? "",
    page: saved?.page_slug != null,
    slug: saved?.page_slug ?? "",
    pageTitle: saved?.page_title ?? "",
    pageBody: saved?.page_body ?? "",
    image: saved?.page_image_media_id ?? null,
  };
}

type SaleProblem = "nameError" | "percentError" | "itemsError" | "priceError" | "startError" | "endError" | "slugError";
type SaleRequest = { body: ShopSaleCreate; problem?: never } | { body?: never; problem: SaleProblem };

export function saleRequest(draft: SaleDraft, saved: ShopSale | null, zone: string, currency: string): SaleRequest {
  const title = draft.title.trim();
  if (!title) return { problem: "nameError" };
  const percent = draft.kind === "percent" ? Number(draft.percent) : null;
  if (percent !== null && (!/^\d+$/.test(draft.percent) || percent < 1 || percent > 90)) return { problem: "percentError" };
  const scope = draft.kind === "fixed_price" ? "selected" : draft.scope;
  const items: NonNullable<ShopSaleCreate["items"]> = [];
  if (draft.kind === "fixed_price") {
    for (const [variant_id, price] of Object.entries(draft.prices)) {
      const price_minor = parseMoney(price.value, currency);
      if (price_minor === null) return { problem: "priceError" };
      items.push({ product_id: price.product, variant_id, price_minor });
    }
  } else if (scope === "selected") {
    items.push(...draft.products.map((product_id) => ({ product_id })));
  }
  if (scope === "selected" && items.length === 0) return { problem: "itemsError" };
  const starts_at = saleInstant(draft.start, draft.startInstant, zone);
  if (starts_at === null) return { problem: "startError" };
  const ends_at = saleInstant(draft.end, saved?.ends_at, zone);
  const duration = Date.parse(ends_at ?? "") - Date.parse(starts_at);
  if (!(duration > 0 && duration <= 90 * 86_400_000) || ends_at === null) return { problem: "endError" };
  const slug = draft.slug.trim();
  if (draft.page && (!slug || /[\s/?#\\]/.test(slug) || slug === "." || slug === "..")) return { problem: "slugError" };
  return {
    body: {
      title, discount_kind: draft.kind, percent, scope, items, starts_at, ends_at,
      show_countdown: draft.countdown, badge_text: draft.badge,
      page_slug: draft.page ? slug : null, page_title: draft.pageTitle, page_body: draft.pageBody,
      page_image_media_id: draft.image,
    },
  };
}

export function saleProductCount(sale: ShopSale): number {
  return new Set(sale.items?.map((item) => item.product_id)).size;
}

export function salePageLink(slug: string, domain?: string | null, orgSlug?: string): string | null {
  if (!domain && !orgSlug) return null;
  const prefix = domain ? `https://${domain}` : `https://shop.arenasoldout.com/${encodeURIComponent(orgSlug ?? "")}`;
  return `${prefix}/sale/${encodeURIComponent(slug)}`;
}

/** Match the storefront's lowest price, using the ordinary variant price as the ceiling. */
export function variantSale(product: ShopProduct, variant: ShopVariant, sales: readonly ShopSale[]) {
  if (product.status !== "active") return null;
  let best: { price: number; end: string; sale: ShopSale } | null = null;
  for (const sale of sales) {
    if (sale.status !== "active" || !sale.ends_at) continue;
    const item = sale.items?.find((target) => target.product_id === product.id && (!target.variant_id || target.variant_id === variant.id));
    if (sale.scope !== "all" && !item) continue;
    const price = sale.discount_kind === "percent" && sale.percent != null && sale.percent >= 1 && sale.percent <= 90
      ? Math.max(1, Number(BigInt(variant.price_minor) * BigInt(100 - sale.percent) / 100n)) // the server never prices a percent sale at 0
      : item?.price_minor;
    if (price == null || price < 0 || price >= variant.price_minor) continue;
    const timeOrder = best ? Date.parse(sale.created_at) - Date.parse(best.sale.created_at) : 0;
    if (!best || price < best.price || (price === best.price && (timeOrder < 0 || (timeOrder === 0 && sale.id < best.sale.id)))) {
      best = { price, end: sale.ends_at, sale };
    }
  }
  return best;
}
