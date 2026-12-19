/**
 * Which shop variants a person may CHOOSE for a subscription plan or a sale (ABH-741; ready for the promo codes, ABH-732).
 * No React here. One rule for every screen: only an active product and a variant that is in stock (or sells without a
 * stock limit) is offered; whatever is already chosen stays visible with the reason it can no longer be sold.
 */
import type { ShopProduct } from "@/lib/api/types";

export type SellableReason = "out_of_stock" | "archived";

export interface SellableVariant {
  id: string;
  productId: string;
  productTitle: string;
  variantTitle: string;
  /** "Product" or "Product (Variant)". */
  label: string;
  selected: boolean;
  /** Set only for a variant that is chosen already but can not be sold now. */
  reason: SellableReason | null;
}

/** Kinds that are not shop goods (an event never belongs to the shop list, this only guards a mixed source). */
const NOT_GOODS = new Set(["event", "ticket", "session"]);

const plain = (title: string) => title === "" || title === "Default Title";

/**
 * `selectedIds` may hold variant ids (plan, fixed-price sale) or product ids (percent sale on chosen products): a
 * variant counts as chosen when either matches.
 */
export function sellableVariants(products: readonly ShopProduct[], selectedIds: readonly string[] = []): SellableVariant[] {
  const chosen = new Set(selectedIds);
  const out: SellableVariant[] = [];
  for (const p of products) {
    if (NOT_GOODS.has(p.kind)) continue;
    for (const v of p.variants) {
      const selected = chosen.has(v.id) || chosen.has(p.id);
      const archived = p.status !== "active";
      const outOfStock = v.track_stock && v.stock <= 0;
      if (!archived && !outOfStock) {
        out.push(entry(p, v, selected, null));
      } else if (selected) {
        out.push(entry(p, v, true, archived ? "archived" : "out_of_stock"));
      }
    }
  }
  return out;
}

/** Products for a percent sale: a product is offered when any of its variants is, or when it is chosen already. */
export function sellableProducts(products: readonly ShopProduct[], selectedIds: readonly string[] = []): { product: ShopProduct; reason: SellableReason | null }[] {
  const chosen = new Set(selectedIds);
  const out: { product: ShopProduct; reason: SellableReason | null }[] = [];
  for (const p of products) {
    if (NOT_GOODS.has(p.kind)) continue;
    const archived = p.status !== "active";
    const sellable = !archived && p.variants.some((v) => !v.track_stock || v.stock > 0);
    if (sellable) out.push({ product: p, reason: null });
    else if (chosen.has(p.id)) out.push({ product: p, reason: archived ? "archived" : "out_of_stock" });
  }
  return out;
}

function entry(p: ShopProduct, v: ShopProduct["variants"][number], selected: boolean, reason: SellableReason | null): SellableVariant {
  return {
    id: v.id,
    productId: p.id,
    productTitle: p.title,
    variantTitle: plain(v.title) ? "" : v.title,
    label: plain(v.title) ? p.title : `${p.title} (${v.title})`,
    selected,
    reason,
  };
}
