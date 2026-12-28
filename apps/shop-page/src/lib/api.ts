/**
 * api.ts - client of the public shop API (backend lane feat/shop-core,
 * apps/backend/internal/platform/httpserver/hshop/public.go):
 *
 *   GET  /v1/public/shop/by-host?host=                  custom domain -> {org_slug}
 *   GET  /v1/public/shop/{org_slug}                     {org, settings, products, pages}
 *   GET  /v1/public/shop/{org_slug}/products/{slug}     {currency, product}
 *   GET  /v1/public/shop/{org_slug}/sales/{slug}        sale page and selected products
 *   GET  /v1/public/shop/pages/{org_slug}               {pages: [{slug, title, body_html, ...}]}
 *   POST /v1/public/shop/{org_slug}/checkout            201 {order_token, number, status, payment_url, ...}
 *                                                        409 shop.out_of_stock
 *   GET  /v1/public/shop/checkout/{order_token}         order status
 *   GET  /v1/public/shop/checkout/{order_token}/referral  the buyer's personal "Refer a friend" code (404: none)
 *
 * The wire shapes are private to this file. The views work on the NORMALISED
 * model below (ShopData, ShopProduct, ...), so a change of the contract stays
 * here. Money is in MINOR units everywhere.
 *
 * Picture URLs in the answers are signed and short-lived while the answer may
 * be cached for 30 seconds: they are used for the current render only and are
 * never written to localStorage or any other store (the basket keeps only
 * variant ids and quantities).
 */

import { cleanPct, type ReferralShare } from './referral';
import type { Attribution } from './attribution';
import type { BuyerContext } from './pixel';

export const API_BASE: string = (import.meta.env.VITE_API_BASE_URL ?? '').replace(/\/+$/, '');

// ---- normalised model (what the views use) -------------------------------------

export interface ShopSettings {
  currency: string;
  shipping_fee_minor: number;
  shipping_label?: string;
  /** null or absent: no age gate and no 18+ consent. */
  age_gate_min_age?: number | null;
  announcement_text?: string;
  contact_email?: string | null;
  /** Two-letter country of the shop, the delivery country of every order. */
  country_iso2?: string | null;
  /** The organization's display name (header logo alt, footer copyright). */
  shop_name?: string;
  /** How many units of one variant an order may hold (the API refuses more). */
  max_line_qty: number;
  /** Cloudflare Turnstile site key: present when the checkout must carry a captcha token. */
  captcha_site_key?: string | null;
  /** The shop's own domain (custom domain), when it has one. */
  shop_domain?: string | null;
  /** True while the shop runs a "Refer a friend" programme: the checkout offers a promo-code field. */
  referral_active?: boolean;
  /** The programme's discount for a friend, in percent (0 or absent without a programme). A preview only: the server prices the order. */
  referral_friend_discount_pct?: number;
  /** True while the shop has one-time promo codes for goods that apply now: the checkout offers a promo-code field. */
  promo_codes_active?: boolean;
  /** True when the organization has white label today: the footer leaves out the platform line. */
  white_label?: boolean;
  /** The running counter promo (spec 74): the partner's ticket code comes in the order letter. null/absent: none. */
  counter_promo?: CounterPromo | null;
}

/** A counter promo as the storefront shows it. */
export interface CounterPromo {
  partner_name: string;
  /** The partner's site (absolute http or https link), or null. */
  partner_url?: string | null;
  /** The organizer's words, plain text. */
  conditions: string;
  /** End of the partner's codes (ISO date-time), or null. */
  valid_until: string | null;
}

export interface ShopImage {
  url: string;
  alt?: string;
  /** Optional extension: natural pixel size, used for the card's aspect ratio before the image loads. */
  width?: number;
  height?: number;
}

interface VariantSale {
  ends_at: string;
  show_countdown: boolean;
  badge?: string;
}

interface SaleAnnouncement {
  title: string;
  ends_at: string;
}

export interface SaleClock {
  serverMs: number;
  receivedAt: number;
  nextPriceChangeMs?: number;
}

export interface ShopVariant {
  id: string;
  title: string;
  price_minor: number;
  compare_at_minor?: number | null;
  sale?: VariantSale | null;
  /** True while the variant can be sold (wire: in_stock). */
  available: boolean;
  /** Units still for sale, null = unlimited (wire: available). */
  max?: number | null;
  /** Option values, in the order of the product's option_names. */
  option1?: string | null;
  option2?: string | null;
  option3?: string | null;
}

/** physical ships (the checkout asks for an address), digital is a file after payment, service is neither. */
export type ProductKind = 'physical' | 'digital' | 'service';

export interface ShopProduct {
  /** The API has no product id: the slug stands in. */
  id: string;
  slug: string;
  title: string;
  body_html: string;
  images: ShopImage[];
  variants: ShopVariant[];
  /** Printed above the title ("Einat Winery"). */
  vendor?: string;
  kind: ProductKind;
  /** Names of the options (up to 3), in the order of the variants' option1..option3. */
  option_names: string[];
  /** The first option's name (the single picker's legend). */
  option_name?: string | null;
  /** Optional extension: slugs shown under "You may also like". Absent = the next products of the catalog. */
  related_slugs?: string[];
}

export interface MenuItem {
  title: string;
  url: string;
}

export interface ShopData {
  saleClock?: SaleClock;
  saleAnnouncement?: SaleAnnouncement | null;
  settings: ShopSettings;
  products: ShopProduct[];
  /** Static pages WITHOUT the policies. */
  pages: { slug: string; title: string }[];
  /** Derived here: the API has no menus (see buildMenus). */
  menus: { main: MenuItem[]; footer_rules: MenuItem[]; footer_info: MenuItem[] };
}

export interface ShopPage {
  title: string;
  body_html: string;
  /** 'policy' bodies are wrapped in the policy layout, 'pages' in the page layout. */
  kind?: string;
  slug?: string;
}

export interface ShopSale {
  title: string;
  body_html: string;
  image_url: string | null;
  status: 'upcoming' | 'active' | 'ended';
  currency: string;
  starts_at: string;
  ends_at: string;
  show_countdown: boolean;
  saleClock?: SaleClock;
  products: ShopProduct[];
}

export interface CheckoutRequest {
  items: { variant_id: string; qty: number }[];
  expected_subtotal_minor?: number;
  buyer: { name: string; email: string; phone: string };
  /** Omitted when the cart holds no physical product. */
  ship?: { address1: string; address2?: string; city: string; postal?: string; country: string };
  delivery_note?: string;
  locale: string;
  return_url: string;
  /** Required by the API whenever the shop has an age gate. */
  age_confirmed: boolean;
  /** Turnstile token, sent whenever the shop publishes a captcha site key. */
  captcha_token?: string;
  /** A friend's personal code; the server refuses one that does not apply (422 promo.*). */
  promo_code?: string;
  /** Ad labels of the landing address; omitted when there are none. */
  attribution?: Attribution;
  /** Meta's browser cookies and the page, for the server's copy of Purchase; only while the pixel runs. */
  buyer_context?: BuyerContext;
}

export interface CheckoutCreated {
  order_token: string;
  /** Empty for a free order (already paid). */
  payment_url: string;
  total_minor: number;
  currency: string;
  number?: number;
  status?: OrderStatusName;
  /** What a personal code took off the goods; 0 or absent without one. */
  discount_minor?: number;
}

export type OrderStatusName = 'pending' | 'paid' | 'expired' | 'cancelled';

export interface OrderLine {
  /** The product's kind when it was bought; absent on an older API. */
  product_kind?: ProductKind;
  product_title: string;
  variant_title: string;
  qty: number;
  unit_price_minor: number;
  total_minor: number;
}

export interface OrderStatus {
  status: OrderStatusName;
  /** Only while the order is pending; empty or absent otherwise. */
  payment_url?: string | null;
  number?: string | number | null;
  total_minor?: number | null;
  subtotal_minor?: number | null;
  shipping_fee_minor?: number | null;
  currency?: string | null;
  items?: OrderLine[];
  /** `payment_unconfirmed` (pending, the payment is being checked) or `late_payment_no_stock` (paid, availability is being checked) while a person looks at the order. */
  review_reason?: string | null;
  /** A ready sentence for the buyer that goes with `review_reason`, in the language the order was placed in. */
  review_message?: string | null;
}

export interface DownloadLink {
  product_title: string;
  variant_title: string;
  /** Absolute address of the file route (answers 302 to the file). It does not expire by itself; opening it counts as a download. */
  url: string;
  expires_at: string;
}

export class ApiError extends Error {
  readonly status: number;
  readonly code: string;
  readonly details: unknown;
  constructor(status: number, code: string, message: string, details?: unknown) {
    super(message);
    this.name = 'ApiError';
    this.status = status;
    this.code = code;
    this.details = details;
  }
}

// ---- wire shapes ---------------------------------------------------------------

interface WireImage {
  media_id?: string;
  url: string;
  position?: number;
  alt?: string;
  width?: number;
  height?: number;
}
interface WireVariant {
  id: string;
  title: string;
  price_minor: number;
  compare_at_minor?: number | null;
  sale?: VariantSale | null;
  available: number | null;
  in_stock: boolean;
  option1?: string | null;
  option2?: string | null;
  option3?: string | null;
}
interface WireProduct {
  kind?: string;
  option_names?: string[];
  slug: string;
  title: string;
  body_html: string;
  product_type?: string;
  vendor?: string;
  price_min_minor?: number;
  images: WireImage[];
  variants: WireVariant[];
  option_name?: string | null;
  related_slugs?: string[];
}
interface WireSettings {
  currency: string;
  shipping_fee_minor: number;
  shipping_label?: string;
  country_iso2?: string | null;
  age_gate_min_age?: number | null;
  announcement_text?: string;
  contact_email?: string | null;
  shop_name?: string;
  max_line_qty?: number;
  captcha_site_key?: string | null;
  referral_active?: boolean;
  referral_friend_discount_pct?: number;
  promo_codes_active?: boolean;
  white_label?: boolean;
  counter_promo?: { partner_name?: string; partner_url?: string | null; conditions?: string; valid_until?: string | null } | null;
}
interface WireCatalog {
  server_now?: string;
  next_price_change_at?: string | null;
  sale_announcement?: SaleAnnouncement | null;
  org?: { slug: string; name: string; shop_domain?: string | null; captcha_site_key?: string | null };
  captcha_site_key?: string | null;
  settings: WireSettings;
  products: WireProduct[];
  pages: { slug: string; title: string }[];
}
interface WirePage {
  slug: string;
  /** The handle the page had on the shop it was imported from (a Cyrillic /pages/ address). */
  legacy_slug?: string | null;
  title: string;
  body_html: string;
  position?: number;
  updated_at?: string;
}
interface WireOrderLine {
  product_kind?: string;
  product_title: string;
  variant_title: string;
  qty: number;
  unit_price_minor: number;
  total_minor: number;
}
interface WireCheckoutCreated {
  order_token: string;
  number?: number;
  status?: OrderStatusName;
  payment_url?: string | null;
  currency: string;
  subtotal?: number;
  discount?: number;
  shipping_fee?: number;
  total: number;
}
interface WireStatus {
  status: OrderStatusName;
  number?: number;
  currency?: string;
  subtotal?: number;
  shipping_fee?: number;
  total?: number;
  items?: WireOrderLine[];
  payment_url?: string | null;
  review_reason?: string | null;
  review_message?: string | null;
}

// ---- transport -----------------------------------------------------------------

async function request<T>(path: string, init?: RequestInit): Promise<T> {
  let res: Response;
  try {
    res = await fetch(API_BASE + path, {
      ...init,
      headers: { Accept: 'application/json', ...(init?.headers ?? {}) },
    });
  } catch (e) {
    throw new ApiError(0, 'network', e instanceof Error ? e.message : 'network error');
  }
  return readAnswer<T>(res);
}

/** The JSON body of an answer, or the ApiError its error envelope describes. */
async function readAnswer<T>(res: Response): Promise<T> {
  let body: unknown = null;
  const text = await res.text();
  if (text) {
    try {
      body = JSON.parse(text);
    } catch {
      body = null;
    }
  }
  if (!res.ok) {
    const env = (body as { error?: { code?: string; message?: string; details?: unknown } } | null)?.error;
    throw new ApiError(res.status, env?.code ?? 'http_' + res.status, env?.message ?? res.statusText, env?.details);
  }
  return body as T;
}

const seg = encodeURIComponent;

// ---- normalisation -------------------------------------------------------------

/**
 * The API serves policies as ordinary pages. These four slugs are the policies
 * (the footer's "Наши правила" menu and the /policies/{slug} routes); every
 * other page is a static page.
 */
export const POLICY_SLUGS = ['privacy-policy', 'refund-policy', 'terms-of-service', 'contact-information'] as const;

export const isPolicySlug = (slug: string): boolean => (POLICY_SLUGS as readonly string[]).includes(slug);

const encPath = (path: string): string =>
  path
    .split('/')
    .map((x) => (x === '' ? x : encodeURIComponent(x)))
    .join('/');

const SHOP_MENU_TITLE = 'Магазин';

/** The API has no menus: the header lists the shop plus every static page, the footer lists the policies. */
export function buildMenus(pages: { slug: string; title: string }[]): ShopData['menus'] {
  const statics = pages.filter((p) => !isPolicySlug(p.slug));
  const rules = POLICY_SLUGS.map((slug) => pages.find((p) => p.slug === slug)).filter(
    (p): p is { slug: string; title: string } => !!p,
  );
  return {
    main: [
      { title: SHOP_MENU_TITLE, url: '/collections/all' },
      ...statics.map((p) => ({ title: p.title, url: encPath('/pages/' + p.slug) })),
    ],
    footer_rules: rules.map((p) => ({ title: p.title, url: encPath('/policies/' + p.slug) })),
    footer_info: [],
  };
}

export function productKind(k: string | undefined): ProductKind {
  return k === 'digital' || k === 'service' ? k : 'physical';
}

/** The API's own default for a quantity cap, used when an older answer has none. */
export const DEFAULT_MAX_LINE_QTY = 99;

export function normalizeProduct(p: WireProduct): ShopProduct {
  const option_names = (p.option_names ?? (p.option_name ? [p.option_name] : [])).slice(0, 3);
  return {
    id: p.slug,
    slug: p.slug,
    title: p.title,
    body_html: p.body_html ?? '',
    vendor: p.vendor || undefined,
    kind: productKind(p.kind),
    option_names,
    option_name: option_names[0] ?? p.option_name ?? null,
    related_slugs: p.related_slugs,
    images: (p.images ?? [])
      .slice()
      .sort((a, b) => (a.position ?? 0) - (b.position ?? 0))
      .map((i) => ({ url: i.url, alt: i.alt ?? '', width: i.width, height: i.height })),
    variants: (p.variants ?? []).map((v) => ({
      id: v.id,
      title: v.title,
      price_minor: v.price_minor,
      compare_at_minor: v.compare_at_minor ?? null,
      ...(v.sale ? { sale: v.sale } : {}),
      available: v.in_stock,
      max: v.available ?? null,
      option1: v.option1 ?? null,
      option2: v.option2 ?? null,
      option3: v.option3 ?? null,
    })),
  };
}

function saleClock(serverNow: string | undefined, nextPriceChangeAt?: string | null, receivedAt = performance.now()): SaleClock | undefined {
  const serverMs = Date.parse(serverNow ?? '');
  if (!Number.isFinite(serverMs)) return undefined;
  const boundary = Date.parse(nextPriceChangeAt ?? '');
  return { serverMs, receivedAt, nextPriceChangeMs: Number.isFinite(boundary) ? boundary : undefined };
}

export function normalizeCatalog(c: WireCatalog, receivedAt?: number): ShopData {
  const s = c.settings;
  const links = c.pages ?? [];
  return {
    saleClock: saleClock(c.server_now, c.next_price_change_at, receivedAt),
    saleAnnouncement: c.sale_announcement,
    settings: {
      currency: s.currency,
      shipping_fee_minor: s.shipping_fee_minor,
      shipping_label: s.shipping_label,
      age_gate_min_age: s.age_gate_min_age ?? null,
      announcement_text: s.announcement_text,
      contact_email: s.contact_email ?? null,
      country_iso2: s.country_iso2 ?? null,
      shop_name: s.shop_name || c.org?.name || undefined,
      max_line_qty: s.max_line_qty && s.max_line_qty > 0 ? s.max_line_qty : DEFAULT_MAX_LINE_QTY,
      captcha_site_key: s.captcha_site_key || c.captcha_site_key || c.org?.captcha_site_key || null,
      shop_domain: c.org?.shop_domain || null,
      referral_active: s.referral_active === true,
      referral_friend_discount_pct: s.referral_active === true ? cleanPct(s.referral_friend_discount_pct) : 0,
      promo_codes_active: s.promo_codes_active === true,
      white_label: s.white_label === true,
      counter_promo: s.counter_promo && typeof s.counter_promo === 'object'
        ? {
            partner_name: String(s.counter_promo.partner_name ?? ''),
            partner_url: typeof s.counter_promo.partner_url === 'string' && s.counter_promo.partner_url ? s.counter_promo.partner_url : null,
            conditions: String(s.counter_promo.conditions ?? ''),
            valid_until: s.counter_promo.valid_until || null,
          }
        : null,
    },
    products: (c.products ?? []).map(normalizeProduct),
    pages: links.filter((p) => !isPolicySlug(p.slug)),
    menus: buildMenus(links),
  };
}

export function normalizeStatus(s: WireStatus): OrderStatus {
  return {
    status: s.status,
    payment_url: s.status === 'pending' && s.payment_url ? s.payment_url : null,
    number: s.number ?? null,
    total_minor: s.total ?? null,
    subtotal_minor: s.subtotal ?? null,
    shipping_fee_minor: s.shipping_fee ?? null,
    currency: s.currency ?? null,
    items: s.items?.map((i) => ({ ...i, product_kind: i.product_kind ? productKind(i.product_kind) : undefined })),
    review_reason: s.review_reason || null,
    review_message: s.review_message || null,
  };
}

// ---- calls ---------------------------------------------------------------------

/** `fresh` skips the browser's 30 s cache: used when the basket or the checkout opens and prices must be current. */
export async function getShop(orgSlug: string, fresh = false): Promise<ShopData> {
  return normalizeCatalog(await request<WireCatalog>(`/v1/public/shop/${seg(orgSlug)}`, fresh ? { cache: 'no-store' } : undefined));
}

export async function getProduct(orgSlug: string, slug: string): Promise<ShopProduct> {
  const r = await request<{ currency?: string; product: WireProduct }>(
    `/v1/public/shop/${seg(orgSlug)}/products/${seg(slug)}`,
  );
  return normalizeProduct(r.product);
}

export async function getSale(orgSlug: string, slug: string): Promise<ShopSale> {
  const { products, server_now, next_price_change_at, ...sale } = await request<
    Omit<ShopSale, 'products' | 'saleClock'> & { products: WireProduct[]; server_now: string; next_price_change_at?: string | null }
  >(`/v1/public/shop/${seg(orgSlug)}/sales/${seg(slug)}`, { cache: 'no-store' });
  return { ...sale, products: products.map(normalizeProduct), saleClock: saleClock(server_now, next_price_change_at) };
}

// One request carries every page of the shop, so keep the answer for the life
// of the tab (page texts, no signed URLs) and pick a page out of it.
const pagesMemo = new Map<string, Promise<WirePage[]>>();

export function getPage(orgSlug: string, slug: string): Promise<ShopPage> {
  let all = pagesMemo.get(orgSlug);
  if (!all) {
    all = request<{ pages: WirePage[] }>(`/v1/public/shop/pages/${seg(orgSlug)}`).then((r) => r.pages ?? []);
    pagesMemo.set(orgSlug, all);
    all.catch(() => pagesMemo.delete(orgSlug));
  }
  return all.then((pages) => {
    // An old address (legacy_slug) opens the same page; the answer carries the canonical slug.
    const key = slug.normalize('NFC').toLowerCase();
    const p = pages.find((x) => x.slug === slug) ?? pages.find((x) => x.legacy_slug != null && x.legacy_slug === key);
    if (!p) throw new ApiError(404, 'shop.page_not_found', 'page not found');
    return { slug: p.slug, title: p.title, body_html: p.body_html, kind: isPolicySlug(p.slug) ? 'policy' : 'pages' };
  });
}

export function resolveHost(host: string): Promise<{ org_slug: string }> {
  return request<{ org_slug: string }>(`/v1/public/shop/by-host?host=${encodeURIComponent(host)}`);
}

/**
 * What public/boot.js already asked for on a custom domain, before this bundle arrived: the
 * organization of the host and the catalog answer. Read once; null when there is nothing usable
 * (another host, a failed request), and the caller then asks the API itself.
 */
interface BootPrefetch {
  host: string;
  slug: Promise<string | null>;
  catalog: Promise<{ response: Response; receivedAt: number } | null>;
}

export async function takePrefetch(host: string): Promise<{ slug: string; shop: Promise<ShopData> } | null> {
  const w = window as unknown as { __arenaShopPrefetch?: BootPrefetch };
  const p = w.__arenaShopPrefetch;
  delete w.__arenaShopPrefetch;
  if (!p || p.host !== host.toLowerCase()) return null;
  const slug = await p.slug.catch(() => null);
  if (!slug) return null;
  const shop = p.catalog
    .catch(() => null)
    .then((result) => (result
      ? readAnswer<WireCatalog>(result.response).then((catalog) => normalizeCatalog(catalog, result.receivedAt))
      : getShop(slug, true)));
  return { slug, shop };
}

export async function createCheckout(orgSlug: string, body: CheckoutRequest): Promise<CheckoutCreated> {
  const r = await request<WireCheckoutCreated>(`/v1/public/shop/${seg(orgSlug)}/checkout`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(body),
  });
  return {
    order_token: r.order_token,
    payment_url: r.payment_url ?? '',
    total_minor: r.total,
    currency: r.currency,
    number: r.number,
    status: r.status,
    discount_minor: r.discount ?? 0,
  };
}

export async function getOrderStatus(orderToken: string): Promise<OrderStatus> {
  return normalizeStatus(await request<WireStatus>(`/v1/public/shop/checkout/${seg(orderToken)}`));
}

/**
 * The personal "Refer a friend" code of a paid order. 404 (no programme, not paid, unknown order)
 * is an answer, not a failure: null. The first call makes the code, a repeat returns the same one.
 */
export async function getReferral(orderToken: string): Promise<ReferralShare | null> {
  try {
    return await request<ReferralShare>(`/v1/public/shop/checkout/${seg(orderToken)}/referral`, { cache: 'no-store' });
  } catch (e) {
    if (e instanceof ApiError && e.status === 404) return null;
    throw e;
  }
}

/**
 * The files of a paid order's digital lines. 404 means the order is not paid (yet):
 * the caller keeps polling the status. Each entry is the address of the file route and
 * `expires_at` is the end of the order's 30-day download window; 410 `shop.download_expired`
 * once it (or the 20 downloads per file) is used up. Listing counts nothing.
 */
export async function getDownloads(orderToken: string): Promise<DownloadLink[]> {
  const r = await request<{ downloads?: DownloadLink[] }>(`/v1/public/shop/checkout/${seg(orderToken)}/downloads`, {
    cache: 'no-store',
  });
  return r.downloads ?? [];
}

// ---- shop subscription (spec 73 §8) ----------------------------------------------
//
//   GET  /v1/public/shop/{org_slug}/subscription-plans/{plan_slug}   the published plan
//   POST /v1/public/shop/{org_slug}/subscriptions                    subscribe (Idempotency-Key)
//   POST /v1/public/shop/{org_slug}/subscriptions/link               e-mail a sign-in letter (always 202)
//   POST /v1/public/shop/subscriptions/session                       letter token -> session
//   GET  /v1/public/shop/subscription                                the subscriber's page
//   POST .../subscription/cycles/{id}/skip|unskip, cancel, code, card, resume, pay-now, revoke-links
//   PUT  .../subscription/items|address; DELETE .../subscription/card/old
//
// Access travels in headers: the letter link (X-Subscription-Link), the e-mailed code
// (X-Subscription-Code) or a session (Authorization: Bearer). These shapes follow the
// OpenAPI contract one to one, so they are not normalised.

export interface SubPlanVariant {
  variant_id: string;
  product_slug: string;
  product_title: string;
  variant_title: string;
  price_minor: number;
  image_url: string;
  available: boolean;
}

export interface SubPlan {
  id: string;
  slug: string;
  title: string;
  description: string;
  currency: string;
  timezone: string;
  box_sizes: number[];
  charge_hour_local: number;
  shipping_fee_minor: number;
  max_cycle_minor: number;
  ship_countries: string[];
  min_age: number | null;
  gift?: SubPlanVariant;
  max_skips_per_year: number;
  skip_notice_days: number;
  terms_version: number;
  terms_text: string;
  variants: SubPlanVariant[];
  captcha_site_key: string;
}

export interface SubItemInput {
  variant_id: string;
  qty: number;
}

export interface SubAddressInput {
  name?: string;
  line1: string;
  line2?: string;
  city: string;
  postal: string;
  country: string;
}

export interface SubscribeRequest {
  plan_slug: string;
  box_size: number;
  items: SubItemInput[];
  buyer_name: string;
  buyer_email: string;
  buyer_phone?: string;
  address: SubAddressInput;
  locale?: string;
  age_confirmed_min?: number;
  consent: boolean;
  terms_version: number;
  expected_total: number;
  payment_mode?: 'token' | 'link';
  return_url?: string;
  captcha_token?: string;
}

export interface SubscribeResponse {
  subscription_id: string;
  number: number;
  status: string;
  total_minor: number;
  currency: string;
  payment_url: string;
}

export interface SubBoxItem {
  variant_id: string;
  title: string;
  variant_title: string;
  qty: number;
  unit_price_minor: number;
}

export interface SubBox {
  from_cycle_no: number;
  box_size: number;
  shipping_fee_minor: number;
  total_minor: number;
  items: SubBoxItem[];
}

export interface SubAddress extends SubAddressInput {
  from_cycle_no: number;
}

export interface SubCard {
  brand: string;
  mask: string;
  exp: string;
  state: string;
  foreign_card: boolean;
}

export interface SubCycle {
  id: string;
  cycle_no: number;
  period_month: string;
  charge_at: string;
  state: string;
  block_reason: string | null;
  amount_minor: number | null;
  items?: SubBoxItem[];
  address?: SubAddress;
  receipt_status: string;
  receipt_url: string;
  fulfillment_step: string;
  can_skip: boolean;
  can_unskip: boolean;
}

export interface MySubscription {
  id: string;
  number: number;
  status: string;
  pause_reason: string | null;
  payment_mode: string;
  currency: string;
  locale: string;
  buyer_name: string;
  buyer_email: string;
  version: number;
  next_charge_at: string | null;
  cancel_notice_at: string | null;
  full_access: boolean;
  plan: SubPlan;
  organizer_name: string;
  organizer_email: string;
  organizer_phone: string;
  current_box?: SubBox;
  next_box?: SubBox;
  address?: SubAddress;
  next_address?: SubAddress;
  next_cycle?: SubCycle;
  card?: SubCard;
  pending_card?: SubCard;
  skips_left: number;
  history: SubCycle[];
  other_subscriptions: { id: string; number: number; status: string; plan_title: string }[];
}

export interface SubPayment {
  subscription: MySubscription;
  payment_url: string;
}

/** What the page proves: the letter link (and its code) or a signed-in session. */
export interface SubAccess {
  link?: string;
  code?: string;
  session?: string;
  /** Which subscription, when a session covers several. */
  subscriptionId?: string;
}

/** The headers of an access; a session wins over a link. */
export function subHeaders(a: SubAccess): Record<string, string> {
  if (a.session) return { Authorization: 'Bearer ' + a.session };
  const h: Record<string, string> = {};
  if (a.link) h['X-Subscription-Link'] = a.link;
  if (a.code) h['X-Subscription-Code'] = a.code;
  return h;
}

const SUB = '/v1/public/shop/subscription';

function subPath(a: SubAccess, rest = ''): string {
  const q = a.session && a.subscriptionId ? '?subscription_id=' + encodeURIComponent(a.subscriptionId) : '';
  return SUB + rest + q;
}

function subSend<T>(a: SubAccess, method: string, rest: string, body?: unknown): Promise<T> {
  const headers: Record<string, string> = { ...subHeaders(a) };
  if (body !== undefined) headers['Content-Type'] = 'application/json';
  return request<T>(subPath(a, rest), {
    method,
    headers,
    cache: 'no-store',
    body: body === undefined ? undefined : JSON.stringify(body),
  });
}

export function getSubscriptionPlan(orgSlug: string, planSlug: string): Promise<SubPlan> {
  return request<SubPlan>(`/v1/public/shop/${seg(orgSlug)}/subscription-plans/${seg(planSlug)}`, { cache: 'no-store' });
}

/** One Idempotency-Key per filled form: a repeat of the same form answers the same subscription. */
export function subscribe(orgSlug: string, idempotencyKey: string, body: SubscribeRequest): Promise<SubscribeResponse> {
  return request<SubscribeResponse>(`/v1/public/shop/${seg(orgSlug)}/subscriptions`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json', 'Idempotency-Key': idempotencyKey },
    body: JSON.stringify(body),
  });
}

export async function requestSubscriptionLogin(orgSlug: string, email: string, locale: string, captchaToken?: string): Promise<void> {
  await request<unknown>(`/v1/public/shop/${seg(orgSlug)}/subscriptions/link`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ email, locale, ...(captchaToken ? { captcha_token: captchaToken } : {}) }),
  });
}

export function openSubscriptionSession(token: string): Promise<{ session_token: string; expires_at: string }> {
  return request(`/v1/public/shop/subscriptions/session`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ token }),
  });
}

export const getMySubscription = (a: SubAccess): Promise<MySubscription> => subSend(a, 'GET', '');
export const skipCycle = (a: SubAccess, cycleId: string, skip: boolean): Promise<MySubscription> =>
  subSend(a, 'POST', `/cycles/${seg(cycleId)}/${skip ? 'skip' : 'unskip'}`);
export const cancelSubscription = (a: SubAccess): Promise<MySubscription> => subSend(a, 'POST', '/cancel', {});
export const requestSubscriptionCode = (a: SubAccess): Promise<{ expires_at: string }> =>
  subSend(a, 'POST', '/code');
export const putSubscriptionItems = (
  a: SubAccess,
  body: { box_size: number; items: SubItemInput[]; expected_total: number; version: number; consent?: boolean; terms_version?: number },
): Promise<MySubscription> => subSend(a, 'PUT', '/items', body);
export const putSubscriptionAddress = (a: SubAccess, address: SubAddressInput, version: number): Promise<MySubscription> =>
  subSend(a, 'PUT', '/address', { address, version });
export const addSubscriptionCard = (a: SubAccess, returnUrl: string): Promise<SubPayment> =>
  subSend(a, 'POST', '/card', { return_url: returnUrl });
export const deleteOldSubscriptionCard = (a: SubAccess): Promise<MySubscription> => subSend(a, 'DELETE', '/card/old');
export const resumeSubscription = (
  a: SubAccess,
  body: { consent: boolean; terms_version: number; expected_total: number; age_confirmed_min?: number; payment: string; version: number; return_url?: string },
): Promise<SubPayment> => subSend(a, 'POST', '/resume', body);
export const paySubscriptionNow = (a: SubAccess, returnUrl: string): Promise<SubPayment> =>
  subSend(a, 'POST', '/pay-now', { return_url: returnUrl });
export const revokeSubscriptionLinks = (a: SubAccess): Promise<{ revoked: boolean }> => subSend(a, 'POST', '/revoke-links');
