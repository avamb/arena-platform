import { call, download, type DownloadedFile } from "@/lib/api/http";
import { API } from "@/lib/api/routes";
import type { ShopPromoBatch, ShopPromoBatchCreate, ShopPromoBatchCreated, ShopPromoBatchList } from "@/lib/api/types";

export const shopPromoKey = (orgId: string) => ["shopPromoBatches", orgId] as const;

export function listShopPromoBatches(orgId: string): Promise<ShopPromoBatchList> {
  return call({ route: API.shopPromoBatches, params: { org_id: orgId } });
}

export function createShopPromoBatch(orgId: string, body: ShopPromoBatchCreate): Promise<ShopPromoBatchCreated> {
  return call({ route: API.shopPromoBatchCreate, params: { org_id: orgId }, body });
}

export function deactivateShopPromoBatch(orgId: string, batchId: string): Promise<ShopPromoBatch> {
  return call({ route: API.shopPromoBatchDeactivate, params: { org_id: orgId, batch_id: batchId } });
}

/** The codes of a batch as CSV: needs shop.manage, the codes are money. */
export function downloadShopPromoCodes(orgId: string, batchId: string, locale: string): Promise<DownloadedFile> {
  return download({
    route: API.shopPromoBatchCsv,
    params: { org_id: orgId, batch_id: batchId },
    query: { locale },
    accept: "text/csv",
    fallbackName: "promo-codes.csv",
  });
}
