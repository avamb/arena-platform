/**
 * Calls of the sales page materials of an event: gallery, videos, other
 * sellers, the map point and the photo report. One source of truth: the same
 * API the Telegram bot and the public page read. Nothing is kept in the
 * browser (no localStorage, no demo data).
 */
import { UPLOAD_TIMEOUT_MS, call } from "@/lib/api/http";
import { API } from "@/lib/api/routes";
import type { MediaObject } from "@/lib/api/types";

export interface PhotoItem {
  id: string;
  media_id: string;
  position: number;
  caption: string | null;
  /** The tour's photos also carry the address of the picture. */
  url?: string;
}
export interface VideoItem {
  id: string;
  provider: string;
  video_id: string | null;
  url: string;
  position: number;
}
export interface PartnerItem {
  id: string;
  url: string;
  seller_name: string;
  position: number;
}
export interface MapPoint {
  latitude: number;
  longitude: number;
  label: string | null;
}
/** Advisory remark that a point looks wrong for the event's city (never blocks a save). */
export interface MapPointWarning {
  code: string;
  message: string;
  city: string;
  distance_km: number;
  threshold_km: number;
  nearer_city: string | null;
  nearer_distance_km: number | null;
}
export interface MapPointCheck {
  checked: boolean;
  warnings: MapPointWarning[];
}
export interface MapPointSaved extends MapPoint {
  warnings: MapPointWarning[];
}
export interface ItemsResponse<T> {
  items: T[];
  max_items: number;
}

/** "series" is the photo list of a TOUR; the id passed as `eventId` below is then the tour's id. */
export type PhotoKind = "gallery" | "report" | "series";
/** Whose videos: an event's or a tour's. */
export type MaterialsOwner = "event" | "series";

const scope = (orgId: string, eventId: string) => ({ org_id: orgId, event_id: eventId });
const seriesScope = (orgId: string, seriesId: string) => ({ org_id: orgId, series_id: seriesId });
const scopeOf = (kind: PhotoKind, orgId: string, id: string) => (kind === "series" ? seriesScope(orgId, id) : scope(orgId, id));

const PHOTO_ROUTES = {
  gallery: {
    list: API.galleryList,
    add: API.galleryAdd,
    order: API.galleryOrder,
    patch: API.galleryPatch,
    del: API.galleryDelete,
    idParam: "item_id",
    orderKey: "item_ids",
    owner: "event_gallery",
  },
  report: {
    list: API.reportList,
    add: API.reportAdd,
    order: API.reportOrder,
    patch: API.reportPatch,
    del: API.reportDelete,
    idParam: "photo_id",
    orderKey: "photo_ids",
    owner: "event_report",
  },
  series: {
    list: API.seriesPhotoList,
    add: API.seriesPhotoAdd,
    order: API.seriesPhotoOrder,
    patch: API.seriesPhotoPatch,
    del: API.seriesPhotoDelete,
    idParam: "item_id",
    orderKey: "item_ids",
    owner: "event_series",
  },
} as const;

const VIDEO_ROUTES = {
  event: { list: API.videoList, add: API.videoAdd, order: API.videoOrder, del: API.videoDelete },
  series: { list: API.seriesVideoList, add: API.seriesVideoAdd, order: API.seriesVideoOrder, del: API.seriesVideoDelete },
} as const;
const videoScope = (owner: MaterialsOwner, orgId: string, id: string) => (owner === "series" ? seriesScope(orgId, id) : scope(orgId, id));

export function listPhotos(kind: PhotoKind, orgId: string, eventId: string, signal?: AbortSignal): Promise<ItemsResponse<PhotoItem>> {
  return call({ route: PHOTO_ROUTES[kind].list, params: scopeOf(kind, orgId, eventId), signal });
}

/** Stores a picture through the media API for the gallery or the photo report (`media.write`). */
export function uploadEventPhoto(
  kind: PhotoKind,
  orgId: string,
  file: Blob,
  contentType: string,
  signal?: AbortSignal,
): Promise<{ media_object: MediaObject }> {
  const form = new FormData();
  form.append("owner_type", PHOTO_ROUTES[kind].owner);
  form.append("org_id", orgId);
  form.append("content_type", contentType);
  form.append("file", file, contentType === "image/png" ? "photo.png" : "photo.jpg");
  return call({ route: API.mediaUpload, form, signal, timeoutMs: UPLOAD_TIMEOUT_MS });
}

export function addPhoto(kind: PhotoKind, orgId: string, eventId: string, mediaId: string, caption: string | null): Promise<PhotoItem> {
  return call({ route: PHOTO_ROUTES[kind].add, params: scopeOf(kind, orgId, eventId), body: { media_id: mediaId, caption } });
}

/** The caption is always sent: a blank one clears it. */
export function patchPhotoCaption(kind: PhotoKind, orgId: string, eventId: string, id: string, caption: string | null): Promise<PhotoItem> {
  const r = PHOTO_ROUTES[kind];
  return call({ route: r.patch, params: { ...scopeOf(kind, orgId, eventId), [r.idParam]: id }, body: { caption } });
}

export function deletePhoto(kind: PhotoKind, orgId: string, eventId: string, id: string): Promise<unknown> {
  const r = PHOTO_ROUTES[kind];
  return call({ route: r.del, params: { ...scopeOf(kind, orgId, eventId), [r.idParam]: id } });
}

/** Sends the WHOLE order; the server refuses a list that is not the exact set. */
export function orderPhotos(kind: PhotoKind, orgId: string, eventId: string, ids: string[]): Promise<ItemsResponse<PhotoItem>> {
  const r = PHOTO_ROUTES[kind];
  return call({ route: r.order, params: scopeOf(kind, orgId, eventId), body: { [r.orderKey]: ids } });
}

export function listVideos(orgId: string, eventId: string, signal?: AbortSignal, owner: MaterialsOwner = "event"): Promise<ItemsResponse<VideoItem>> {
  return call({ route: VIDEO_ROUTES[owner].list, params: videoScope(owner, orgId, eventId), signal });
}
export function addVideo(orgId: string, eventId: string, url: string, owner: MaterialsOwner = "event"): Promise<VideoItem> {
  return call({ route: VIDEO_ROUTES[owner].add, params: videoScope(owner, orgId, eventId), body: { url } });
}
export function deleteVideo(orgId: string, eventId: string, id: string, owner: MaterialsOwner = "event"): Promise<unknown> {
  return call({ route: VIDEO_ROUTES[owner].del, params: { ...videoScope(owner, orgId, eventId), video_id: id } });
}
export function orderVideos(orgId: string, eventId: string, ids: string[], owner: MaterialsOwner = "event"): Promise<ItemsResponse<VideoItem>> {
  return call({ route: VIDEO_ROUTES[owner].order, params: videoScope(owner, orgId, eventId), body: { video_ids: ids } });
}

export function listPartners(orgId: string, eventId: string, signal?: AbortSignal): Promise<ItemsResponse<PartnerItem>> {
  return call({ route: API.partnerList, params: scope(orgId, eventId), signal });
}
export function addPartner(orgId: string, eventId: string, url: string, sellerName: string): Promise<PartnerItem> {
  return call({ route: API.partnerAdd, params: scope(orgId, eventId), body: { url, seller_name: sellerName } });
}
export function patchPartner(orgId: string, eventId: string, id: string, url: string, sellerName: string): Promise<PartnerItem> {
  return call({ route: API.partnerPatch, params: { ...scope(orgId, eventId), link_id: id }, body: { url, seller_name: sellerName } });
}
export function deletePartner(orgId: string, eventId: string, id: string): Promise<unknown> {
  return call({ route: API.partnerDelete, params: { ...scope(orgId, eventId), link_id: id } });
}
export function orderPartners(orgId: string, eventId: string, ids: string[]): Promise<ItemsResponse<PartnerItem>> {
  return call({ route: API.partnerOrder, params: scope(orgId, eventId), body: { link_ids: ids } });
}

/** The point, or `null` when the event has none (the API answers 404 `event.map_point_not_found`). */
export async function getMapPoint(orgId: string, eventId: string, signal?: AbortSignal): Promise<MapPoint | null> {
  try {
    return await call<MapPoint>({ route: API.mapPointGet, params: scope(orgId, eventId), signal });
  } catch (err) {
    if (typeof err === "object" && err !== null && (err as { code?: string }).code === "event.map_point_not_found") return null;
    throw err;
  }
}
export function putMapPoint(orgId: string, eventId: string, p: { latitude: number; longitude: number; label: string | null }): Promise<MapPointSaved> {
  return call({ route: API.mapPointPut, params: scope(orgId, eventId), body: p });
}
/** The advisory verdict on a point still being typed (`event.read`); stores nothing. */
export function checkMapPointCity(orgId: string, eventId: string, latitude: number, longitude: number, signal?: AbortSignal): Promise<MapPointCheck> {
  return call({ route: API.mapPointCheck, params: scope(orgId, eventId), query: { latitude, longitude }, signal });
}
export function deleteMapPoint(orgId: string, eventId: string): Promise<unknown> {
  return call({ route: API.mapPointDelete, params: scope(orgId, eventId) });
}

export interface VenueAddressPatch {
  /** Keep the legacy address in sync so clearing structured lines cannot revive it. */
  address: string;
  address_line1: string | null;
  address_line2: string | null;
  postal_code: string | null;
  country: string | null;
}
/** Saves the venue's own postal address (`venue.update`, the owning organization only). */
export function patchVenueAddress(orgId: string, venueId: string, body: VenueAddressPatch): Promise<unknown> {
  return call({ route: API.venueUpdate, params: { org_id: orgId, id: venueId }, body });
}
