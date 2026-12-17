/**
 * Calls of the shop (spec 47, section 6). One function per route of the
 * shop; every URL comes from the route table. Reads need `shop.read`,
 * writes `shop.manage`. Cancel and refund move money, so the caller passes
 * the step-up headers (`withStepUp`).
 */
import { REFUND_CREATE_TIMEOUT_MS } from "@/lib/api/endpoints";
import { UPLOAD_TIMEOUT_MS, call, download } from "@/lib/api/http";
import { API } from "@/lib/api/routes";
import type {
  EventShopOffers,
  EventShopOffersReplaceRequest,
  MediaObject,
  SalesChannelItem,
  ShopOrder,
  ShopOrderResolveAction,
  ShopOrderCounts,
  ShopOrderList,
  ShopProduct,
  ShopProductList,
  ShopRefundResponse,
  ShopResendEmailResponse,
  ShopSettings,
  ShopSettingsUpdateRequest,
} from "@/lib/api/types";
import { SHOP_DIGITAL_OWNER, SHOP_IMAGE_OWNER, type ShopVariantSend } from "@/lib/shop";

const org = (orgId: string) => ({ org_id: orgId });
const prod = (orgId: string, productId: string) => ({ org_id: orgId, product_id: productId });
const ord = (orgId: string, orderId: string) => ({ org_id: orgId, order_id: orderId });

export function downloadShopPurchases(orgId: string, range: { from: string; to: string }, format: "csv" | "xlsx", locale: string) {
  return download({
    route: format === "csv" ? API.shopPurchasesCsv : API.shopPurchasesXlsx,
    params: org(orgId),
    query: { ...range, locale },
    accept: format === "csv" ? "text/csv" : "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
    fallbackName: `shop-purchases.${format}`,
  });
}

// ─── Settings ────────────────────────────────────────────────────────────────

export function fetchShopSettings(orgId: string): Promise<ShopSettings> {
  return call<ShopSettings>({ route: API.shopSettings, params: org(orgId) });
}

export function saveShopSettings(orgId: string, body: ShopSettingsUpdateRequest): Promise<ShopSettings> {
  return call<ShopSettings>({ route: API.shopSettingsPut, params: org(orgId), body });
}

/**
 * Opens (true) or closes (false) the storefront without touching the other settings (spec 61). Opening a shop that
 * is not ready answers 422 `shop.cannot_open` with `details.blockers`. The answer is the settings.
 */
export function setShopStorefront(orgId: string, enabled: boolean): Promise<ShopSettings> {
  return call<ShopSettings>({ route: API.shopStorefront, params: org(orgId), body: { enabled } });
}

/** The channels of the organization (`channel.read`, the owner). */
export function listSalesChannels(orgId: string): Promise<{ channels: SalesChannelItem[] }> {
  return call<{ channels: SalesChannelItem[] }>({ route: API.channels, params: org(orgId) });
}

// ─── Products ────────────────────────────────────────────────────────────────

export function listShopProducts(orgId: string, status?: string): Promise<ShopProductList> {
  return call<ShopProductList>({ route: API.shopProducts, params: org(orgId), query: { status } });
}

export function fetchShopProduct(orgId: string, productId: string): Promise<ShopProduct> {
  return call<ShopProduct>({ route: API.shopProduct, params: prod(orgId, productId) });
}

export interface ShopProductFields {
  title?: string;
  body_html?: string;
  status?: string;
  slug?: string;
  product_type?: string;
  vendor?: string;
  kind?: string;
  digital_media_id?: string | null;
  option_names?: string[];
}

export function createShopProduct(orgId: string, body: ShopProductFields & { variants?: ShopVariantSend[] }): Promise<ShopProduct> {
  return call<ShopProduct>({ route: API.shopProductCreate, params: org(orgId), body });
}

export function patchShopProduct(orgId: string, productId: string, body: ShopProductFields): Promise<ShopProduct> {
  return call<ShopProduct>({ route: API.shopProductPatch, params: prod(orgId, productId), body });
}

export function deleteShopProduct(orgId: string, productId: string): Promise<void> {
  return call<void>({ route: API.shopProductDelete, params: prod(orgId, productId) });
}

/**
 * The complete variant list. A variant left out is deleted, so `expectedVariantIds` (the ids the editor loaded)
 * lets the server refuse the save with 409 `shop.variants_changed` when a colleague added or removed one meanwhile.
 */
export function replaceShopVariants(orgId: string, productId: string, variants: ShopVariantSend[], expectedVariantIds?: readonly string[]): Promise<ShopProduct> {
  const body: { variants: ShopVariantSend[]; expected_variant_ids?: string[] } = { variants };
  if (expectedVariantIds !== undefined) body.expected_variant_ids = [...expectedVariantIds];
  return call<ShopProduct>({ route: API.shopVariantsReplace, params: prod(orgId, productId), body });
}

/**
 * Stores a file through the media API. Multipart, one `file` part. The answer is NOT flat:
 * `{ media_object }`. A picture is named `.jpg`/`.png` after the type the web proved from its
 * bytes, a digital file keeps the extension the person's file has.
 */
function uploadShopMedia(orgId: string, ownerType: string, file: Blob, contentType: string, fileName: string, signal?: AbortSignal) {
  const form = new FormData();
  form.append("owner_type", ownerType);
  form.append("org_id", orgId);
  form.append("content_type", contentType);
  form.append("file", file, fileName);
  return call<{ media_object: MediaObject }>({ route: API.mediaUpload, form, signal, timeoutMs: UPLOAD_TIMEOUT_MS });
}

export function uploadShopImage(orgId: string, file: Blob, contentType: string, signal?: AbortSignal) {
  return uploadShopMedia(orgId, SHOP_IMAGE_OWNER, file, contentType, contentType === "image/png" ? "product.png" : "product.jpg", signal);
}

export function uploadShopDigitalFile(orgId: string, file: File, signal?: AbortSignal) {
  const type = file.type !== "" ? file.type : "application/octet-stream";
  return uploadShopMedia(orgId, SHOP_DIGITAL_OWNER, file, type, safeFileName(file.name), signal);
}

/** A file name with no path and no odd characters: the server shows it, never trusts it. */
export function safeFileName(name: string): string {
  const base = name.split(/[\\/]/).pop() ?? "";
  const clean = base.replace(/[^\p{L}\p{N}._ -]/gu, "_").trim();
  return clean === "" ? "file" : clean.slice(0, 120);
}

/** Attaches an uploaded picture (or moves and relabels one that is attached). */
export function attachShopImage(orgId: string, productId: string, mediaId: string, position?: number, alt?: string): Promise<ShopProduct> {
  const body: { media_id: string; position?: number; alt?: string } = { media_id: mediaId };
  if (position !== undefined) body.position = position;
  if (alt !== undefined) body.alt = alt;
  return call<ShopProduct>({ route: API.shopImageAdd, params: prod(orgId, productId), body });
}

export function detachShopImage(orgId: string, productId: string, mediaId: string): Promise<ShopProduct> {
  return call<ShopProduct>({ route: API.shopImageRemove, params: { ...prod(orgId, productId), media_id: mediaId } });
}

// ─── Orders ──────────────────────────────────────────────────────────────────

/**
 * The orders, filtered by the JSON body (`q`, `view`, `status`, `from`, `to` as RFC 3339, `limit`, `offset`).
 * POST with a body, like the ticket orders: a buyer's e-mail or name stays out of the address.
 */
export function searchShopOrders(orgId: string, body: Record<string, string | number>): Promise<ShopOrderList> {
  return call<ShopOrderList>({ route: API.shopOrdersSearch, params: org(orgId), body });
}

/** How many orders each quick list holds (`to_ship`, `unpaid`, ...), in one request. */
export function fetchShopOrderCounts(orgId: string): Promise<ShopOrderCounts> {
  return call<ShopOrderCounts>({ route: API.shopOrderCounts, params: org(orgId) });
}

/** Writes (or, with an empty text, erases) the internal note of an order. The answer is the order. */
export function saveShopOrderNote(orgId: string, orderId: string, staffNote: string): Promise<ShopOrder> {
  return call<ShopOrder>({ route: API.shopOrderNote, params: ord(orgId, orderId), body: { staff_note: staffNote } });
}

/** Queues the buyer's letter once more. One request per order per minute: a second answers 429. */
export function resendShopOrderEmail(orgId: string, orderId: string, kind: "received" | "shipped" | "delivered" | "refunded"): Promise<ShopResendEmailResponse> {
  return call<ShopResendEmailResponse>({ route: API.shopOrderResendEmail, params: ord(orgId, orderId), body: { kind } });
}

export function fetchShopOrder(orgId: string, orderId: string): Promise<ShopOrder> {
  return call<ShopOrder>({ route: API.shopOrder, params: ord(orgId, orderId) });
}

export function shipShopOrder(orgId: string, orderId: string, trackingNote: string): Promise<ShopOrder> {
  const body: { tracking_note?: string } = trackingNote.trim() === "" ? {} : { tracking_note: trackingNote.trim() };
  return call<ShopOrder>({ route: API.shopOrderShip, params: ord(orgId, orderId), body });
}

/**
 * Moves the order to its next delivery step (spec 61 section 7b). `handed_over` is what "ship" always was (status
 * shipped, the tracking number, the buyer's letter once); `failed` needs a reason. The answer is the order with its
 * history. The server judges the move (409 `shop.fulfillment_invalid_step` names the steps that may follow).
 */
export function setShopOrderFulfillment(
  orgId: string,
  orderId: string,
  body: { step: string; tracking?: string; reason?: string; note?: string },
): Promise<ShopOrder> {
  return call<ShopOrder>({ route: API.shopOrderFulfillment, params: ord(orgId, orderId), body });
}

/** Cancels an order that waits for payment. `headers` carries the step-up token. */
export function cancelShopOrder(orgId: string, orderId: string, headers: Record<string, string>): Promise<ShopOrder> {
  return call<ShopOrder>({ route: API.shopOrderCancel, params: ord(orgId, orderId), body: {}, headers });
}

/**
 * Returns money. `headers` carries the step-up token. `key` is the Idempotency-Key of ONE refund operation: the
 * same key on a retry makes the server answer the first operation instead of returning the money twice.
 */
export function refundShopOrder(
  orgId: string,
  orderId: string,
  body: { amount_minor?: number; reason?: string },
  headers: Record<string, string>,
  key: string,
): Promise<ShopRefundResponse> {
  return call<ShopRefundResponse>({ route: API.shopOrderRefund, params: ord(orgId, orderId), body, headers: { ...headers, "Idempotency-Key": key }, timeoutMs: REFUND_CREATE_TIMEOUT_MS });
}

/**
 * The operator's decision on an order that waits for a check: `fulfil` (take it as paid) or `refund_and_cancel`.
 * Needs shop.manage and refund.create, the password again (`headers`) and an Idempotency-Key of ONE decision, like a
 * refund. The route belongs to the backend lane that is still in review: the answer is read as the order, or as
 * `{ order }` when the server wraps it.
 */
export async function resolveShopOrder(
  orgId: string,
  orderId: string,
  action: ShopOrderResolveAction,
  headers: Record<string, string>,
  key: string,
): Promise<ShopOrder> {
  const answer = await call<ShopOrder | { order: ShopOrder }>({
    route: API.shopOrderResolve,
    params: ord(orgId, orderId),
    body: { action },
    headers: { ...headers, "Idempotency-Key": key },
    timeoutMs: REFUND_CREATE_TIMEOUT_MS,
  });
  return "order" in answer && typeof answer.order === "object" && answer.order !== null ? (answer.order as ShopOrder) : (answer as ShopOrder);
}

/** The delivery details, one per line, ready to paste into a courier form. */
export async function fetchCourierText(orgId: string, orderId: string): Promise<string> {
  const file = await download({
    route: API.shopCourierText,
    params: ord(orgId, orderId),
    accept: "text/plain",
    fallbackName: "courier.txt",
  });
  return file.blob.text();
}

// ─── Products sold with the tickets of an event (spec 71) ───────────────────

/** The event's offers: needs `event.update` and `shop.read`. The `version` goes back with the save. */
export function fetchEventShopOffers(orgId: string, eventId: string): Promise<EventShopOffers> {
  return call<EventShopOffers>({ route: API.eventShopOffers, params: { org_id: orgId, event_id: eventId } });
}

/** Replaces the whole list. `If-Match` carries the version the editor loaded, in double quotes. */
export function saveEventShopOffers(orgId: string, eventId: string, body: EventShopOffersReplaceRequest, version: string): Promise<EventShopOffers> {
  return call<EventShopOffers>({
    route: API.eventShopOffersPut,
    params: { org_id: orgId, event_id: eventId },
    body,
    headers: { "If-Match": `"${version}"` },
  });
}
