/**
 * api.ts — clients for the two hosted-page resolve endpoints:
 *
 *   GET /v1/public/pages/{org_slug}/{event_slug} — one event
 *   GET /v1/public/pages/{org_slug}               — promoter landing page
 *
 * Mirrors the response shapes documented in
 * apps/backend/openapi/openapi.yaml (HostedPageResponse /
 * HostedPromoterPageResponse).
 */

export interface HostedPageOrg {
  slug: string;
  name: string;
  logo_url: string | null;
  /** True when the organizer measures ads (Meta, Google): the page then shows
   * the cookie banner. Absent on an older backend, which means false. */
  tracking_enabled?: boolean;
}

export interface HostedPageEvent {
  id: string;
  slug: string;
  title: string;
  /** The raw stored description (ART or the old marked-up text). */
  description: string | null;
  /** description as safe HTML (RT-03a); absent on an older backend. */
  description_html?: string | null;
  /** The visible text of description_html, for <title> and <meta>. */
  description_text?: string | null;
  short_description: string | null;
  image_url: string | null;
  poster_url: string | null;
  age_rating: string | null;
  venue_names: string[];
  /** Venues with their postal address and session starts. Absent on an older backend. */
  venues?: HostedPageVenue[];
  first_session_at: string | null;
  last_session_at: string | null;
  /** IANA time zone name of the venue of the event's earliest session, or
   * null when unavailable — lets the page show the event's own local time
   * instead of the viewer's. */
  first_session_timezone: string | null;
  /** Number of active, non-cancelled sessions. A clock time is printed
   * next to the date only when this is exactly 1 — with several sessions
   * the buyer picks one (and its time) in the selector below, and the
   * first session's time in a heading misled buyers into thinking the
   * event had one start. Absent on an older backend, which means "one". */
  session_count?: number;
  /** True when a date of the event is sold on a hall plan. Single-event page
   * only; absent (an older backend) keeps the seat map layout. */
  has_seat_map?: boolean;
  /** When the venue opens its doors for the first session (RFC 3339,
   * migration 0128), null when the organizer gave none. Printed only for an
   * event with one session, like its clock time. Absent on an older backend. */
  first_session_doors_at?: string | null;
  /** Feed token the event is published through. Present on the items of a
   * list page; the single-event response keeps its token on the envelope
   * instead. The promoter page sells nothing and uses it only to show the
   * order status after a payment return that matched no event. */
  feed_token?: string;
}

/** Postal address of the seller. Every part is optional. */
export interface HostedPageSellerAddress {
  line1?: string | null;
  line2?: string | null;
  city?: string | null;
  postal_code?: string | null;
  country?: string | null;
}

/** Public contact details of the seller. Both parts are optional. Since the
 * contact form (2026-10-13) the API never answers `email`: buyers write
 * through the form instead. */
export interface HostedPageSellerContact {
  email?: string | null;
  phone?: string | null;
}

/** Who the buyer's contract is with. Present on a hosted-page response only
 * when the sales channel has the legal-details switch on; an older backend
 * (or a channel without the switch) simply omits it and the page renders
 * exactly as before. */
export interface HostedPageSeller {
  legal_name: string;
  tax_id?: string | null;
  /** Kind of tax number (`eu_vat`, `gb_vat`, `il_vat`, `us_ein`, `other`,
   * ...) — picks the label printed next to `tax_id`; unknown means "Tax ID". */
  tax_scheme?: string | null;
  registration_number?: string | null;
  address?: HostedPageSellerAddress | null;
  country?: string | null;
  public_contact?: HostedPageSellerContact | null;
}

/** The "Write to the organizer" form. Present only when the page offers it;
 * the organizer's address itself is never sent to the page. */
export interface HostedPageContactForm {
  available: boolean;
  /** Cloudflare Turnstile site key; absent when the deployment runs without
   * a captcha (never in production). */
  turnstile_site_key?: string;
  /** The privacy policy the consent links to; absent when none is configured. */
  privacy_url?: string;
}

/** The event's promoter, shown next to the seller (event page only). */
export interface HostedPagePromoter {
  name: string;
}

/** One picture of the gallery or the photo report. `url` is an absolute
 * signed address (host-relative only on a deployment without media storage). */
export interface HostedPagePhoto {
  media_id: string;
  url: string;
  caption: string | null;
  width: number | null;
  height: number | null;
}

/** One video link. `provider` is youtube, vimeo, rutube or https; `embed_url`
 * is set only for the first three and is the ONLY address the page puts in an
 * iframe, and only after the buyer presses play. */
export interface HostedPageVideo {
  provider: string;
  video_id: string | null;
  embed_url: string | null;
  url: string;
}

/** A "where else to buy" link with the other seller's name. */
export interface HostedPagePartnerLink {
  url: string;
  seller_name: string;
}

export interface HostedPageMapPoint {
  latitude: number;
  longitude: number;
  label: string | null;
}

/** The event's page materials (task 1-2c). Every list may be empty; an older
 * backend sends no block at all, which renders nothing. */
export interface HostedPageMaterials {
  gallery: HostedPagePhoto[];
  videos: HostedPageVideo[];
  partner_links: HostedPagePartnerLink[];
  map_point: HostedPageMapPoint | null;
  report_photos: HostedPagePhoto[];
}

/** A place the event is held at: the venue's own postal address (never the
 * seller's), and the starts of the sessions held there. Empty fields are null. */
export interface HostedPageVenue {
  name: string;
  country: string | null;
  city: string | null;
  address: string | null;
  postal_code: string | null;
  timezone: string | null;
  session_starts: string[];
}

export interface HostedPageResponse {
  org: HostedPageOrg;
  event: HostedPageEvent;
  feed_token: string;
  default_locale: string;
  seller?: HostedPageSeller | null;
  promoter?: HostedPagePromoter | null;
  contact_form?: HostedPageContactForm | null;
  materials?: HostedPageMaterials | null;
}

/** What the "My tickets" page needs to request a link (my-tickets.ts). */
export interface HostedPageMyTickets {
  feed_token: string;
  /** Cloudflare Turnstile site key; absent when the request is not gated. */
  turnstile_site_key?: string;
}

export interface HostedPromoterPageResponse {
  org: HostedPageOrg;
  default_locale: string;
  my_tickets?: HostedPageMyTickets | null;
  events: HostedPageEvent[];
  seller?: HostedPageSeller | null;
  contact_form?: HostedPageContactForm | null;
}

/** Summary of a tour (event series), GET /v1/public/pages/{org}/series/{slug}. */
export interface HostedSeriesSummary {
  date_from: string | null;
  date_to: string | null;
  cities_count: number;
  cities_on_sale_count: number;
  next_session?: { event_id: string; session_id: string; starts_at: string; city: string | null } | null;
  /** The lowest open price per currency, in MAJOR units, sorted by currency. */
  price_from: { currency: string; amount: number }[];
}

export interface HostedSeries {
  id?: string;
  slug: string;
  name: string;
  description_html: string | null;
  partners_text_html: string | null;
  poster_url: string | null;
  hero_url: string | null;
  hero_video_url: string | null;
  summary: HostedSeriesSummary;
}

export interface HostedSeriesPageResponse {
  org: HostedPageOrg;
  default_locale: string;
  series: HostedSeries;
  events: HostedPageEvent[];
  seller?: HostedPageSeller | null;
  contact_form?: HostedPageContactForm | null;
}

/** ApiError carries the HTTP status so callers can distinguish "not found"
 * (render the branded not-found page) from any other failure (render a
 * retryable error state). */
export class ApiError extends Error {
  readonly status: number;
  constructor(status: number, message: string) {
    super(message);
    this.name = 'ApiError';
    this.status = status;
  }
}

export async function fetchHostedPage(
  apiBase: string,
  orgSlug: string,
  eventSlug: string,
  signal?: AbortSignal,
): Promise<HostedPageResponse> {
  const base = apiBase.replace(/\/$/, '');
  const url = `${base}/v1/public/pages/${encodeURIComponent(orgSlug)}/${encodeURIComponent(eventSlug)}`;
  let res: Response;
  try {
    res = await fetch(url, { signal, headers: { Accept: 'application/json' } });
  } catch (err) {
    throw new ApiError(0, err instanceof Error ? err.message : 'network error');
  }
  if (!res.ok) {
    throw new ApiError(res.status, `request failed with status ${res.status}`);
  }
  return (await res.json()) as HostedPageResponse;
}

/** GET /v1/public/pages/{org_slug}/series/{series_slug}: the tour page. */
export async function fetchSeriesPage(
  apiBase: string,
  orgSlug: string,
  seriesSlug: string,
  signal?: AbortSignal,
): Promise<HostedSeriesPageResponse> {
  const base = apiBase.replace(/\/$/, '');
  const url = `${base}/v1/public/pages/${encodeURIComponent(orgSlug)}/series/${encodeURIComponent(seriesSlug)}`;
  let res: Response;
  try {
    res = await fetch(url, { signal, headers: { Accept: 'application/json' } });
  } catch (err) {
    throw new ApiError(0, err instanceof Error ? err.message : 'network error');
  }
  if (!res.ok) {
    throw new ApiError(res.status, `request failed with status ${res.status}`);
  }
  return (await res.json()) as HostedSeriesPageResponse;
}

export async function fetchPromoterPage(
  apiBase: string,
  orgSlug: string,
  signal?: AbortSignal,
): Promise<HostedPromoterPageResponse> {
  const base = apiBase.replace(/\/$/, '');
  const url = `${base}/v1/public/pages/${encodeURIComponent(orgSlug)}`;
  let res: Response;
  try {
    res = await fetch(url, { signal, headers: { Accept: 'application/json' } });
  } catch (err) {
    throw new ApiError(0, err instanceof Error ? err.message : 'network error');
  }
  if (!res.ok) {
    throw new ApiError(res.status, `request failed with status ${res.status}`);
  }
  return (await res.json()) as HostedPromoterPageResponse;
}
