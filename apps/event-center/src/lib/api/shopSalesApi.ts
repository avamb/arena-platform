import { call } from "@/lib/api/http";
import { API } from "@/lib/api/routes";
import type { ShopSale, ShopSaleCreate, ShopSalePatch, ShopSalePreview, ShopSalesList } from "@/lib/api/types";

export const shopSalesKey = (orgId: string) => ["shopSales", orgId] as const;
const saleParams = (orgId: string, saleId: string) => ({ org_id: orgId, sale_id: saleId });

export function listShopSales(orgId: string): Promise<ShopSalesList> {
  return call({ route: API.shopSales, params: { org_id: orgId } });
}

export function createShopSale(orgId: string, body: ShopSaleCreate): Promise<ShopSale> {
  return call({ route: API.shopSaleCreate, params: { org_id: orgId }, body });
}

export function updateShopSale(orgId: string, saleId: string, body: ShopSalePatch): Promise<ShopSale> {
  return call({ route: API.shopSaleUpdate, params: saleParams(orgId, saleId), body });
}

export function publishShopSale(orgId: string, saleId: string, version: number, confirm: boolean): Promise<ShopSale> {
  return call({ route: API.shopSalePublish, params: saleParams(orgId, saleId), body: { version, confirm } });
}

export function stopShopSale(orgId: string, saleId: string): Promise<ShopSale> {
  return call({ route: API.shopSaleStop, params: saleParams(orgId, saleId) });
}

export function duplicateShopSale(orgId: string, saleId: string): Promise<ShopSale> {
  return call({ route: API.shopSaleDuplicate, params: saleParams(orgId, saleId) });
}

export function previewShopSale(orgId: string, saleId: string): Promise<ShopSalePreview> {
  return call({ route: API.shopSalePreview, params: saleParams(orgId, saleId) });
}
