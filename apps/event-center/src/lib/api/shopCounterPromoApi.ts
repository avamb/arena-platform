import { call, download, type DownloadedFile } from "@/lib/api/http";
import { API } from "@/lib/api/routes";
import type {
  ShopCounterPromo,
  ShopCounterPromoCodesInput,
  ShopCounterPromoCodesPreview,
  ShopCounterPromoCodesSaved,
  ShopCounterPromoCreate,
  ShopCounterPromoList,
  ShopCounterPromoPatch,
} from "@/lib/api/types";

export const shopCounterPromoKey = (orgId: string) => ["shopCounterPromos", orgId] as const;

export function listShopCounterPromos(orgId: string): Promise<ShopCounterPromoList> {
  return call({ route: API.shopCounterPromos, params: { org_id: orgId } });
}

export function createShopCounterPromo(orgId: string, body: ShopCounterPromoCreate): Promise<ShopCounterPromo> {
  return call({ route: API.shopCounterPromoCreate, params: { org_id: orgId }, body });
}

export function updateShopCounterPromo(orgId: string, id: string, body: ShopCounterPromoPatch): Promise<ShopCounterPromo> {
  return call({ route: API.shopCounterPromoUpdate, params: { org_id: orgId, counter_promo_id: id }, body });
}

/** What a save of these codes would take: the server is the source of truth, nothing is written. */
export function previewShopCounterPromoCodes(orgId: string, id: string, body: ShopCounterPromoCodesInput): Promise<ShopCounterPromoCodesPreview> {
  return call({ route: API.shopCounterPromoPreview, params: { org_id: orgId, counter_promo_id: id }, body });
}

export function saveShopCounterPromoCodes(orgId: string, id: string, body: ShopCounterPromoCodesInput): Promise<ShopCounterPromoCodesSaved> {
  return call({ route: API.shopCounterPromoCodes, params: { org_id: orgId, counter_promo_id: id }, body });
}

/** The codes given out so far (order number, code, date) as CSV; needs shop.manage. */
export function downloadIssuedCounterCodes(orgId: string, id: string, locale: string): Promise<DownloadedFile> {
  return download({
    route: API.shopCounterPromoIssuedCsv,
    params: { org_id: orgId, counter_promo_id: id },
    query: { locale },
    accept: "text/csv",
    fallbackName: "issued-partner-codes.csv",
  });
}
