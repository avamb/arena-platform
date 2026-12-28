/**
 * main.ts - boots the storefront: finds the organization (first path segment
 * on a platform host, GET /v1/public/shop/by-host on a custom domain), loads
 * the catalog, renders the route and wires the interactions. The page is
 * re-rendered as a whole on every navigation (cheap: it is a string of
 * markup) so Dawn's own custom elements simply upgrade as they appear.
 */

import { openCounterPromo } from './lib/counter_promo';
import {
  ApiError,
  createCheckout,
  getDownloads,
  getOrderStatus,
  getReferral,
  getPage,
  getProduct,
  getSale,
  getShop,
  getSubscriptionPlan,
  isPolicySlug,
  resolveHost,
  takePrefetch,
  type OrderStatus,
  type SaleClock,
  type ShopData,
  type ShopProduct,
  type ShopVariant,
  type ShopPage,
} from './lib/api';
import {
  addItem,
  allAvailable,
  applyShortage,
  buildCheckoutRequest,
  needsShipping,
  loadCart,
  limitMessage,
  overLineLimit,
  parseShortage,
  clampField,
  reconcileCart,
  removeItem,
  resolveLines,
  saveCart,
  setQty,
  subtotalMinor,
  totalMinor,
  variantLimit,
  variantLimitById,
  visibleCount,
  wantedQty,
  withTitles,
  validateCheckoutForm,
  validatePostal,
  type CartItem,
  type CartLine,
  type CheckoutForm,
} from './lib/cart';
import { captchaToken, mountCaptcha, resetCaptcha, unmountCaptcha } from './lib/captcha';
import { countdownLabel } from './lib/countdown';
import { checkoutErrorMessage, isNotFound, isTransient } from './lib/errors';
import { reportStep } from './lib/funnel';
import { captureAttribution, funnelLabels, readAttribution, type Attribution, type FunnelLabels } from './lib/attribution';
import { capturePromo, forgetPromo, previewDiscountPct, referralDiscountMinor, storedPromo, type ReferralShare } from './lib/referral';
import { MSG, REF, SUB, T } from './lib/i18n';
import { isShopHost } from './lib/links';
import { formatMoney } from './lib/money';
import { buyerContext, initPixel, pixelParams, trackEvent, trackPageView, trackPurchaseOnce, type PixelItem } from './lib/pixel';
import { isOwnOrder, nextDelayMs, phaseFor } from './lib/poll';
import { fitLoadedImages, watchImageRatios } from './lib/ratio';
import { applyTheme } from './theme';
import { esc } from './lib/html';
import { canonicalPagePath, href as buildHref, isPlatformHost, locate, type Route } from './lib/route';
import { EINAT_THEME } from './lib/theme';
import { cartView, notificationProduct } from './views/cart';
import { collectionView, homeView } from './views/catalog';
import { checkoutView, EMPTY_FORM, hasDigitalLines, statusView, type CheckoutViewState, type DownloadsState, type ResumeOffer } from './views/checkout';
import { money, priceBlock, type Ctx } from './views/common';
import { announcementBar, cartBubble, layout } from './views/layout';
import { buyButtonHtml, productView } from './views/product';
import { saleView } from './views/sale';
import { initialSubscribeState, mountSubscribe, subscribeView } from './views/subscribe';
import { mountSubscribeResult, resultView } from './views/subscribe_result';
import { mountSubscription } from './views/subscription';
import { notFoundView, pageView, platformHomeView, policyView, searchView, unreachableView } from './views/static';

interface State {
  org: string;
  base: string;
  shop: ShopData;
  cart: CartItem[];
}

let state: State | null = null;
let pollTimer: number | undefined;
let saleTimer: number | undefined;
/** Longest delay setTimeout takes safely (its delay is a 32-bit integer; longer fires at once). */
const MAX_TIMER_DELAY_MS = 3_600_000;
let renderedSaleClock: SaleClock | undefined;
let renderVersion = 0;
let saleRefreshVersion: number | undefined;
let checkoutState: CheckoutViewState = { values: { ...EMPTY_FORM }, errors: {} };
const pageCache = new Map<string, ShopPage>();
/** The files of the order the status page shows; the signed links are kept in memory only. */
let downloads: DownloadsState | undefined;
/** The cart line whose typed quantity was just cut to the shop's limit: its note is drawn once. */
let cartLimited: string | null = null;
let lastStatus: OrderStatus | undefined;
/** The product the page being drawn shows, for the pixel's ViewContent. */
let viewedProduct: ShopProduct | undefined;
/** The buyer's own "Refer a friend" code per order token: null = asked and none, absent = not asked yet. */
const referrals = new Map<string, ReferralShare | null>();

const root = (): HTMLElement => document.getElementById('shop-root') as HTMLElement;

function ctxOf(s: State): Ctx {
  return { org: s.org, base: s.base, shop: s.shop, theme: EINAT_THEME, cart: s.cart };
}

// ---- organization ---------------------------------------------------------------

const HOST_CACHE_KEY = 'arena_shop_host:';

async function orgForHost(host: string): Promise<string> {
  try {
    const cached = localStorage.getItem(HOST_CACHE_KEY + host);
    if (cached) {
      const { slug, at } = JSON.parse(cached) as { slug: string; at: number };
      if (slug && Date.now() - at < 3600_000) return slug;
    }
  } catch {
    /* no cache */
  }
  const r = await resolveHost(host);
  rememberHost(host, r.org_slug);
  return r.org_slug;
}

/** The host's organization for an hour (public/boot.js reads the same key). */
function rememberHost(host: string, slug: string): void {
  try {
    localStorage.setItem(HOST_CACHE_KEY + host, JSON.stringify({ slug, at: Date.now() }));
  } catch {
    /* no cache */
  }
}

// ---- rendering ------------------------------------------------------------------

/** Marks pages that should stay out of search indexes. */
function setRobots(noindex: boolean): void {
  let m = document.querySelector<HTMLMetaElement>('meta[name="robots"]');
  if (!noindex) {
    m?.remove();
    return;
  }
  if (!m) {
    m = document.createElement('meta');
    m.name = 'robots';
    document.head.appendChild(m);
  }
  m.content = 'noindex';
}

/** Changes the buyer did not ask for (the shop withdrew a product, the stock fell), shown once above the page. */
let cartNotices: string[] = [];

function showCartNotices(): void {
  if (cartNotices.length === 0) return;
  const main = document.getElementById('MainContent');
  if (!main) return;
  const box = document.createElement('div');
  box.className = 'shop-notices page-width';
  box.setAttribute('role', 'status');
  const ul = document.createElement('ul');
  ul.className = 'list-unstyled';
  for (const n of cartNotices) {
    const li = document.createElement('li');
    li.textContent = n;
    ul.appendChild(li);
  }
  box.appendChild(ul);
  main.prepend(box);
  cartNotices = [];
}

function setMeta(title: string, description?: string): void {
  document.title = title;
  const m = document.querySelector('meta[name="description"]');
  if (m && description !== undefined) m.setAttribute('content', description);
}

function resetTransient(): void {
  window.clearTimeout(saleTimer);
  if (pollTimer !== undefined) {
    window.clearTimeout(pollTimer);
    pollTimer = undefined;
  }
  // <product-modal> moves itself to <body> and would outlive the page that made it.
  document.querySelectorAll('body > product-modal').forEach((n) => n.remove());
  document.body.classList.remove('overflow-hidden', 'overflow-hidden-tablet', 'overflow-hidden-desktop', 'overflow-hidden-mobile');
}

function updateSaleCountdowns(): void {
  window.clearTimeout(saleTimer);
  const clock = renderedSaleClock;
  if (!clock) return;
  const now = clock.serverMs + performance.now() - clock.receivedAt;
  let next = (clock.nextPriceChangeMs ?? Infinity) - now;
  for (const el of root().querySelectorAll<HTMLElement>('[data-sale-boundary]')) {
    const boundary = Number(el.dataset.saleBoundary);
    if (!Number.isFinite(boundary)) continue;
    if (el.dataset.countdown) {
      el.textContent = countdownLabel(boundary, now, el.dataset.countdown === 'start' ? 'start' : 'end');
      el.hidden = !el.textContent;
      next = Math.min(next, 1000);
    }
    next = Math.min(next, boundary - now);
  }
  if (next <= 0) {
    void refreshSaleDisplay();
  } else if (Number.isFinite(next)) {
    // setTimeout stores its delay in 32 bits: a longer one fires at once and loops.
    saleTimer = window.setTimeout(updateSaleCountdowns, Math.min(Math.ceil(next), MAX_TIMER_DELAY_MS));
  }
}

async function refreshSaleDisplay(): Promise<void> {
  const s = state as State;
  const url = location.href;
  const version = renderVersion;
  if (saleRefreshVersion === version) return;
  saleRefreshVersion = version;
  const sameView = () => version === renderVersion && location.href === url;
  const kind = currentRoute().kind;
  try {
    const shop = await getShop(s.org, true);
    if (!sameView()) return;
    if (kind === 'checkout' || kind === 'status') {
      // Keep the buyer's form, price confirmation and order polling intact.
      s.shop.saleAnnouncement = shop.saleAnnouncement;
      s.shop.saleClock = renderedSaleClock = shop.saleClock;
      const bar = document.getElementById('shopify-section-announcement-bar');
      if (bar) bar.outerHTML = announcementBar(ctxOf(s));
      updateSaleCountdowns();
    } else {
      s.shop = shop;
      syncCart();
      await rerender();
    }
  } catch {
    if (sameView()) saleTimer = window.setTimeout(updateSaleCountdowns, 5000);
  } finally {
    if (saleRefreshVersion === version) saleRefreshVersion = undefined;
  }
}

/** Links typed into CMS content ("/pages/contact", the old domain) must stay inside this storefront. */
function fixContentLinks(base: string): void {
  const scope = document.getElementById('MainContent');
  if (!scope) return;
  scope.querySelectorAll<HTMLAnchorElement>('a[href]').forEach((a) => {
    const raw = a.getAttribute('href') ?? '';
    let path: string | null = null;
    if (raw.startsWith('/') && !raw.startsWith('//')) {
      if (base === '' || raw === base || raw.startsWith(base + '/')) return;
      path = raw;
    } else {
      try {
        const u = new URL(raw);
        if (isShopHost(u.hostname, [...EINAT_THEME.domains, state?.shop.settings.shop_domain])) path = u.pathname + u.search + u.hash;
      } catch {
        return;
      }
    }
    if (path !== null) a.setAttribute('href', buildHref(base, path));
  });
}

async function renderRoute(route: Route, fresh = false): Promise<void> {
  const s = state as State;
  const version = ++renderVersion;
  resetTransient();
  viewedProduct = undefined;
  // Opening the basket or the checkout: prices and stock may have moved since the catalog was loaded.
  if (fresh && (route.kind === 'cart' || route.kind === 'checkout' || route.kind === 'sale')) {
    await refreshCatalog(location.href);
    if (version !== renderVersion) return;
  }
  let ctx = ctxOf(s);
  const shopName = s.shop.settings.shop_name || EINAT_THEME.shopName;
  const lines = resolveLines(s.cart, s.shop.products);
  let main = '';
  let kind: Route['kind'] = route.kind;
  let title = shopName;
  let description: string | undefined;
  // An address of a route that names nothing (no such product, page or policy): the status stays 200 because
  // nginx cannot know the catalog, so the page tells crawlers not to index it (a soft 404, F-SH-05).
  let missing = false;

  switch (route.kind) {
    case 'home':
      main = homeView(ctx);
      title = `${EINAT_THEME.homeTitle} – ${shopName}`;
      description = EINAT_THEME.homeDescription;
      break;
    case 'collection':
      main = collectionView(ctx);
      title = `${T.collectionProducts} – ${shopName}`;
      break;
    case 'sale': {
      try {
        const sale = await getSale(s.org, route.slug);
        if (version !== renderVersion) return;
        if (sale.saleClock) ctx = { ...ctx, shop: { ...ctx.shop, saleClock: sale.saleClock } };
        main = saleView(ctx, sale);
        title = `${sale.title || T.saleTitle} – ${shopName}`;
      } catch (e) {
        if (version !== renderVersion) return;
        const notFound = isNotFound(e);
        main = notFound ? notFoundView(ctx) : unreachableView();
        kind = 'not_found';
        missing = true;
        title = `${notFound ? T.notFoundTitle : MSG.unreachableTitle} – ${shopName}`;
      }
      break;
    }
    case 'product': {
      let p = s.shop.products.find((x) => x.slug === route.slug);
      let unreachable = false;
      if (!p) {
        try {
          p = await getProduct(s.org, route.slug);
        } catch (e) {
          p = undefined;
          // Only a real 404 is "not found"; the network, a 5xx and a 429 are "try again".
          unreachable = isTransient(e);
          if (!isNotFound(e)) console.error(e);
        }
      }
      if (version !== renderVersion) return;
      if (!p && unreachable) {
        main = unreachableView();
        kind = 'not_found';
        title = `${MSG.unreachableTitle} – ${shopName}`;
      } else if (!p) {
        main = notFoundView(ctx);
        kind = 'not_found';
        missing = true;
        title = `${T.notFoundTitle} – ${shopName}`;
      } else {
        main = productView(ctx, p);
        title = `${p.title} – ${shopName}`;
        viewedProduct = p;
      }
      break;
    }
    case 'cart':
      main = cartView(ctx, lines, cartLimited);
      cartLimited = null;
      title = `${T.cart} – ${shopName}`;
      break;
    case 'checkout':
      // A friend's link leaves its code in this tab: offer it in the promo field unless the buyer typed another.
      if (!checkoutState.values.promo) checkoutState.values.promo = storedPromo(s.org);
      main = checkoutView(ctx, lines, checkoutState);
      title = `Оформление заказа – ${shopName}`;
      break;
    case 'checkout_result': {
      const q = new URLSearchParams(location.search);
      let token = q.get('checkout_token') || q.get('order_token') || q.get('token') || '';
      if (!token) {
        try {
          token = storedOrderToken(s.org) ?? '';
        } catch {
          token = '';
        }
      }
      if (token) {
        history.replaceState({}, '', buildHref(s.base, '/checkout/' + token));
        await renderRoute({ kind: 'status', token });
      } else {
        history.replaceState({}, '', buildHref(s.base, '/cart'));
        await renderRoute({ kind: 'cart' });
      }
      return;
    }
    case 'status': {
      title = `Заказ – ${shopName}`;
      main = statusView(ctx, 'loading');
      draw('status', ctx, main, title, description);
      void pollStatus(route.token);
      return;
    }
    case 'page':
    case 'policy': {
      let page = pageCache.get(route.slug);
      let pageUnreachable = false;
      if (!page) {
        try {
          page = await getPage(s.org, route.slug);
          pageCache.set(route.slug, page);
        } catch (e) {
          if (!isNotFound(e)) console.error(e);
          pageUnreachable = isTransient(e);
        }
      }
      if (version !== renderVersion) return;
      if (!page && pageUnreachable) {
        main = unreachableView();
        kind = 'not_found';
        title = `${MSG.unreachableTitle} – ${shopName}`;
      } else if (!page) {
        main = notFoundView(ctx);
        kind = 'not_found';
        missing = true;
        title = `${T.notFoundTitle} – ${shopName}`;
      } else {
        const canonical = canonicalPagePath(s.base, route.slug, page.slug, isPolicySlug(page.slug ?? ''));
        if (canonical) history.replaceState({}, '', canonical + location.search + location.hash);
        main = route.kind === 'policy' ? policyView(page) : pageView(ctx, page);
        title = `${page.title} – ${shopName}`;
      }
      break;
    }
    case 'subscribe': {
      // A shop subscription plan (spec 73 §8.1). A shop without a published plan answers 404 here.
      try {
        const plan = await getSubscriptionPlan(s.org, route.slug);
        if (version !== renderVersion) return;
        const st = initialSubscribeState(plan, pageLocale());
        draw(kind, ctx, subscribeView(plan, st), `${plan.title} – ${shopName}`, plan.description || undefined);
        const el = document.getElementById('subscribe-app');
        if (el) {
          mountSubscribe(el, {
            org: s.org, base: s.base, plan, locale: pageLocale(), state: st,
            go: (u) => {
              window.location.href = u;
            },
          });
        }
        return;
      } catch (e) {
        if (version !== renderVersion) return;
        const notFound = isNotFound(e);
        main = notFound ? notFoundView(ctx) : unreachableView();
        kind = 'not_found';
        missing = true;
        title = `${notFound ? T.notFoundTitle : MSG.unreachableTitle} – ${shopName}`;
      }
      break;
    }
    case 'subscribe_result': {
      // Where a new subscription's payment page sends the buyer back (success and cancel apart).
      // The order's token rides in the address; the page asks its status until it is decided.
      const token = new URLSearchParams(location.search).get('checkout_token') ?? '';
      const slug = route.slug;
      const outcome = route.outcome;
      draw(kind, ctx, resultView({ kind: outcome === 'done' ? 'confirming' : 'cancelled' }, { base: s.base, slug, locale: pageLocale() }), `${outcome === 'done' ? SUB.doneTitle : SUB.cancelledTitle} – ${shopName}`);
      void mountSubscribeResult({
        org: s.org, base: s.base, slug, locale: pageLocale(), outcome, token,
        active: () => version === renderVersion,
        paint: (html) => {
          const el = document.getElementById('subscribe-result');
          if (el) el.outerHTML = html;
        },
      });
      return;
    }
    case 'subscription': {
      // "My subscription" (spec 73 §8.2): the page loads and acts inside its own container. The
      // letter's proof leaves the address bar BEFORE anything is drawn or counted.
      const secrets = pendingSubscriptionSecrets ?? takeSubscriptionSecrets(s.base);
      pendingSubscriptionSecrets = null;
      draw(kind, ctx, '<div id="subscription-app"></div>', `${SUB.myTitle} – ${shopName}`);
      const el = document.getElementById('subscription-app');
      if (el) {
        void mountSubscription(el, {
          org: s.org, base: s.base, locale: pageLocale(), loc: secrets,
          go: (u) => {
            window.location.href = u;
          },
          confirm: (text) => window.confirm(text),
          cleanUrl: (path) => history.replaceState({}, '', path),
        });
      }
      return;
    }
    case 'search':
      main = searchView(ctx, route.query);
      title = `${T.searchResults} – ${shopName}`;
      break;
    default:
      main = notFoundView(ctx);
      kind = 'not_found';
      missing = true;
      title = `${T.notFoundTitle} – ${shopName}`;
  }
  draw(kind, ctx, main, title, description, missing);
}

function draw(kind: Route['kind'], ctx: Ctx, main: string, title: string, description?: string, missing = false): void {
  applyTheme(kind);
  root().innerHTML = layout(ctx, main, kind === 'home');
  renderedSaleClock = ctx.shop.saleClock;
  updateSaleCountdowns();
  setMeta(title, description);
  setRobots(missing || kind === 'sale' || kind === 'cart' || kind === 'checkout' || kind === 'status' || kind === 'subscription' || kind === 'subscribe_result');
  showCartNotices();
  fixContentLinks(ctx.base);
  applyAgeGate();
  fitLoadedImages();
  mountCheckoutCaptcha();
  pixelPage(kind, ctx);
  funnelPage(kind, ctx);
}

/** The labels of this address, kept in memory for a browser whose storage is closed. */
let landing: Attribution | null = null;

function stepLabels(): FunnelLabels {
  return funnelLabels(readAttribution() ?? landing);
}

/** The funnel's view steps. Private and after-payment pages are never counted. */
function funnelPage(kind: Route['kind'], ctx: Ctx): void {
  if (kind === 'subscription' || kind === 'subscribe_result' || kind === 'status' || kind === 'checkout_result') return;
  const labels = stepLabels();
  reportStep(ctx.org, 'shop_view', labels);
  if (kind === 'product' && viewedProduct) {
    reportStep(ctx.org, 'product_view', labels, viewedProduct.slug);
  } else if (kind === 'checkout' && resolveLines(ctx.cart, ctx.shop.products).length) {
    reportStep(ctx.org, 'checkout_open', labels);
  }
}

/** The pixel's view events, once per address: a redraw of the same page sends nothing. */
function pixelPage(kind: Route['kind'], ctx: Ctx): void {
  // "My subscription" is a private page reached with a sign-in token or a signed link: it is
  // never reported, whatever its address shows.
  if (kind === 'subscription' || kind === 'subscribe_result') return;
  if (!trackPageView(location.pathname + location.search)) return;
  const currency = ctx.shop.settings.currency;
  if (kind === 'product' && viewedProduct) {
    const v = viewedProduct.variants.find((x) => x.available) ?? viewedProduct.variants[0];
    if (v) trackEvent('ViewContent', pixelParams([{ id: viewedProduct.slug, qty: 1, unitMinor: v.price_minor }], currency));
  } else if (kind === 'checkout') {
    const lines = resolveLines(ctx.cart, ctx.shop.products);
    if (lines.length) trackEvent('InitiateCheckout', pixelParams(pixelItems(lines), currency, totalMinor(ctx.shop.settings, lines)));
  }
}

function pixelItems(lines: ReturnType<typeof resolveLines>): PixelItem[] {
  return lines.map((l) => ({ id: l.product.slug, qty: l.qty, unitMinor: l.variant.price_minor }));
}

/** The checkout form carries a Turnstile widget while the shop publishes a site key. */
function mountCheckoutCaptcha(): void {
  const host = document.getElementById('checkout-captcha');
  const key = host?.dataset.sitekey;
  if (!host || !key) {
    unmountCaptcha();
    return;
  }
  void mountCaptcha(host, key).then((ok) => {
    if (!ok && host.isConnected) host.textContent = MSG.captchaLoad;
  });
}

/**
 * The proof a subscription letter carries (the signed link in the fragment, the sign-in token
 * in `?login=`), taken out of the address bar at once, so no analytics, referrer or history
 * entry ever sees it. The page receives it from here.
 */
let pendingSubscriptionSecrets: { hash: string; search: string } | null = null;

function takeSubscriptionSecrets(base: string): { hash: string; search: string } {
  const secrets = { hash: location.hash, search: location.search };
  if (secrets.hash || new URLSearchParams(secrets.search).has('login')) {
    history.replaceState(history.state, '', buildHref(base, '/subscription'));
  }
  return secrets;
}

function currentRoute(): Route {
  return locate(location.hostname, location.pathname, location.search).route;
}

async function rerender(fresh = false): Promise<void> {
  await renderRoute(currentRoute(), fresh);
}

async function navigate(to: string, replace = false): Promise<void> {
  if (replace) history.replaceState({}, '', to);
  else history.pushState({}, '', to);
  window.scrollTo(0, 0);
  await rerender(true);
}

// ---- catalog freshness ----------------------------------------------------------

/**
 * Loads the catalog again (bypassing the 30 s browser cache) and brings the basket in line with it:
 * a hidden or deleted product leaves the basket, a quantity past the stock is cut. A failed request keeps the old catalog.
 */
async function refreshCatalog(expectedUrl?: string): Promise<boolean> {
  const s = state;
  if (!s) return false;
  try {
    const shop = await getShop(s.org, true);
    if (expectedUrl !== undefined && location.href !== expectedUrl) return false;
    s.shop = shop;
  } catch {
    return false;
  }
  syncCart();
  return true;
}

function syncCart(): void {
  const s = state as State;
  const r = reconcileCart(s.cart, s.shop.products, s.shop.settings.max_line_qty);
  cartNotices.push(...r.notes);
  if (r.changed) commitCart(r.items);
}

const orderKey = (org: string): string => 'arena_shop_order:' + org;

function storedOrderToken(org: string): string | null {
  try {
    return localStorage.getItem(orderKey(org));
  } catch {
    return null;
  }
}

function forgetOrderToken(org: string): void {
  try {
    localStorage.removeItem(orderKey(org));
  } catch {
    /* ignore */
  }
}

// ---- status polling -------------------------------------------------------------

/** The files of a paid order. 404: not paid yet, keep polling. No digital line: nothing to show. */
async function loadDownloads(token: string, st: OrderStatus): Promise<DownloadsState | undefined> {
  if (!hasDigitalLines(st)) return undefined;
  try {
    const links = await getDownloads(token);
    return links.length > 0 ? { state: 'ready', links } : undefined;
  } catch (e) {
    if (e instanceof ApiError && e.status === 410) return { state: 'expired' };
    return e instanceof ApiError && e.status === 404 ? { state: 'waiting' } : { state: 'error' };
  }
}

function paintStatus(view: string): void {
  const s = state as State;
  const ctx = ctxOf(s);
  root().innerHTML = layout(ctx, view);
  updateSaleCountdowns();
  fixContentLinks(ctx.base);
  applyAgeGate();
}

/** When each order's status page first started waiting: a page redrawn mid-wait keeps its clock. */
const pollStarts = new Map<string, number>();

async function pollStatus(token: string, failures = 0): Promise<void> {
  const s = state as State;
  if (!pollStarts.has(token)) pollStarts.set(token, Date.now());
  const startedAt = pollStarts.get(token) as number;
  let st: OrderStatus | 'error';
  try {
    st = await getOrderStatus(token);
  } catch {
    st = 'error';
  }
  // The buyer may have navigated away while the request was in flight.
  const r = currentRoute();
  if (r.kind !== 'status' || r.token !== token) return;
  failures = st === 'error' ? failures + 1 : 0;
  lastStatus = st === 'error' ? undefined : st;
  downloads = undefined;
  if (st !== 'error') {
    // Only the order this browser started may empty its basket: an old link to another order must not.
    const own = isOwnOrder(token, storedOrderToken(s.org));
    if (st.status === 'paid') {
      if (own) {
        const bought = resolveLines(s.cart, s.shop.products);
        trackPurchaseOnce(token, st.number, pixelParams(pixelItems(bought), st.currency || s.shop.settings.currency, st.total_minor ?? undefined));
        commitCart([]);
        forgetOrderToken(s.org);
      }
      // A paid order a person is still checking has no files to list yet.
      downloads = st.review_reason ? undefined : await loadDownloads(token, st);
      if (currentRoute().kind !== 'status') return;
      if (!st.review_reason) await loadReferral(token);
      if (currentRoute().kind !== 'status') return;
    } else if (own && (st.status === 'expired' || st.status === 'cancelled')) {
      forgetOrderToken(s.org);
    }
  }
  const elapsed = Date.now() - startedAt;
  // A review is not final: a payment being checked may turn paid, a late one may be settled.
  const waiting = st === 'error' || st.status === 'pending' || !!st.review_reason || (st.status === 'paid' && downloads?.state === 'waiting');
  const delay = waiting ? nextDelayMs(elapsed, failures) : null;
  // Out of time with the files still not ready: stop saying "preparing" and offer the refresh button.
  if (waiting && delay === null && downloads?.state === 'waiting') downloads = { state: 'error' };
  paintStatus(statusView(ctxOf(s), st, downloads, phaseFor(elapsed), st === 'error' ? undefined : referrals.get(token)));
  if (delay !== null) pollTimer = window.setTimeout(() => void pollStatus(token, failures), delay);
}

/**
 * The buyer's own code, asked once per order and only while the shop runs a programme (one request,
 * 404 = no block). A failure leaves the block out: the order page never waits for a promotion.
 */
async function loadReferral(token: string): Promise<void> {
  const s = state as State;
  if (referrals.has(token) || !s.shop.settings.referral_active) return;
  try {
    referrals.set(token, await getReferral(token));
  } catch {
    /* asked again on the next paint of this order */
  }
}

/** "Скопировать": puts the code or the link on the clipboard and says so on the button. */
async function copyReferral(btn: HTMLElement): Promise<void> {
  const text = btn.dataset.copyReferral ?? '';
  if (!text) return;
  try {
    await navigator.clipboard.writeText(text);
  } catch {
    // No clipboard permission (an insecure origin, an embedded view): select the text so the buyer can copy it.
    const target = btn.previousElementSibling as HTMLElement | null;
    if (target && window.getSelection) {
      const range = document.createRange();
      range.selectNodeContents(target);
      const sel = window.getSelection();
      sel?.removeAllRanges();
      sel?.addRange(range);
    }
    return;
  }
  const label = btn.textContent;
  btn.textContent = REF.copied;
  window.setTimeout(() => {
    btn.textContent = label;
  }, 1500);
}

/** "Обновить ссылки": the signed URLs live 15 minutes, so ask for new ones. */
async function refreshDownloads(): Promise<void> {
  const r = currentRoute();
  if (!state || r.kind !== 'status' || !lastStatus) return;
  const st = lastStatus;
  downloads = { state: 'loading' };
  paintStatus(statusView(ctxOf(state), st, downloads));
  const fresh = await loadDownloads(r.token, st);
  if (currentRoute().kind !== 'status') return;
  // Say what happened next to the button: new links carry their expiry, a failure a short line.
  downloads = fresh?.state === 'ready' ? { ...fresh, refreshed: true } : fresh?.state === 'waiting' || fresh?.state === 'expired' ? fresh : { state: 'error', refreshed: true };
  paintStatus(statusView(ctxOf(state), st, downloads));
}

// ---- age gate -------------------------------------------------------------------

const ageKey = (): string => 'arena_shop_age_ok:' + (state?.org ?? '');

/** The answer for this page's life, for a browser whose storage is closed (private window): asked once, not on every page. */
let ageAnswered = false;

function ageAccepted(): boolean {
  if (ageAnswered) return true;
  try {
    return localStorage.getItem(ageKey()) === '1';
  } catch {
    return false;
  }
}

function applyAgeGate(): void {
  const popup = document.getElementById('popup') as HTMLDialogElement | null;
  if (!popup || ageAccepted() || popup.hasAttribute('open')) return;
  // Escape must not dismiss the gate: only "allow" does.
  popup.addEventListener('cancel', (ev) => ev.preventDefault());
  if (typeof popup.showModal === 'function') popup.showModal();
  else popup.setAttribute('open', '');
}

function closeAgeGate(): void {
  const popup = document.getElementById('popup') as HTMLDialogElement | null;
  if (!popup) return;
  if (typeof popup.close === 'function') popup.close();
  popup.removeAttribute('open');
}

// ---- cart -----------------------------------------------------------------------

function commitCart(items: CartItem[]): void {
  const s = state as State;
  // Every line is saved with its name, so a later "we removed it" note can say which product it was.
  s.cart = withTitles(items, s.shop.products);
  saveCart(s.org, s.cart);
  const bubble = document.getElementById('cart-icon-bubble');
  if (bubble) bubble.innerHTML = cartBubble(visibleCount(s.cart, s.shop.products));
}

function openNotification(variantId: string, limitNote?: string): void {
  const s = state as State;
  const line = resolveLines([{ variant_id: variantId, qty: 1 }], s.shop.products)[0];
  const host = document.getElementById('cart-notification-product');
  const box = document.getElementById('cart-notification');
  if (!line || !host || !box) return;
  host.innerHTML = notificationProduct(line, limitNote);
  const viewCart = document.getElementById('cart-notification-button');
  if (viewCart) viewCart.textContent = `${T.viewCart} (${visibleCount(s.cart, s.shop.products)})`;
  box.classList.add('animate', 'active');
  const btn = box.querySelector<HTMLElement>('.cart-notification__close');
  btn?.focus();
}

function closeNotification(): void {
  document.getElementById('cart-notification')?.classList.remove('active');
}

/** Tells the Meta pixel and the shop funnel about a product put in the cart: both "add to cart" and "buy now" do it. */
function reportCartAdd(variantId: string, qty: number): void {
  const s = state as State;
  const hit = resolveLines([{ variant_id: variantId, qty: 1 }], s.shop.products)[0];
  if (!hit) return;
  trackEvent('AddToCart', pixelParams([{ id: hit.product.slug, qty, unitMinor: hit.variant.price_minor }], s.shop.settings.currency));
  reportStep(s.org, 'add_to_cart', stepLabels(), hit.product.slug);
}

/** False when the line is gone or sold out. `limitNote` is shown in the notification when the shop's per-line limit cut the order. */
function addToCart(variantId: string, qty: number, limitNote?: string): boolean {
  const s = state as State;
  const hit = resolveLines([{ variant_id: variantId, qty: 1 }], s.shop.products)[0];
  if (!hit || !hit.variant.available) return false;
  commitCart(addItem(s.cart, variantId, qty, variantLimit(hit.variant, s.shop.settings.max_line_qty)));
  reportCartAdd(variantId, qty);
  syncInCart(variantId);
  openNotification(variantId, limitNote);
  return true;
}

/**
 * The line limit (max_line_qty) next to a product page quantity field: the note under the
 * field while the buyer's number was cut, and a hint on "+" once the field sits at the limit.
 */
function showQtyLimit(input: HTMLInputElement, limited: boolean): void {
  const lineMax = (state as State).shop.settings.max_line_qty;
  // The field's own max is the variant's limit: the shop's line limit cut to the stock.
  const max = Number(input.max) > 0 ? Number(input.max) : lineMax;
  const note = limitMessage(max, lineMax);
  input.dataset.limited = limited ? '1' : '';
  const rules = input.closest('.product-form__quantity')?.querySelector<HTMLElement>('.quantity__rules');
  if (rules) {
    rules.textContent = limited ? note : '';
    rules.setAttribute('role', 'status');
  }
  const plus = input.closest('quantity-input')?.querySelector<HTMLElement>('button[name="plus"]');
  if (plus) {
    const atMax = (parseInt(input.value, 10) || 0) >= max;
    if (atMax) {
      plus.setAttribute('title', note);
      plus.setAttribute('aria-disabled', 'true');
    } else {
      plus.removeAttribute('title');
      plus.removeAttribute('aria-disabled');
    }
  }
}

/** "(В корзине: N)" next to the quantity label of the product page. */
function syncInCart(variantId: string): void {
  const s = state as State;
  const wrap = document.querySelector<HTMLElement>('.quantity__rules-cart');
  if (!wrap) return;
  const n = s.cart.find((i) => i.variant_id === variantId)?.qty ?? 0;
  const out = wrap.querySelector('.quantity-cart');
  if (out) out.textContent = String(n);
  wrap.classList.toggle('hidden', n === 0);
  document.getElementById('Quantity-product__main')?.setAttribute('data-cart-quantity', String(n));
}

// ---- events ---------------------------------------------------------------------

function onClick(e: MouseEvent): void {
  if (!state) return;
  const target = e.target as HTMLElement;

  // Age gate
  if (target.closest('#allowButton')) {
    ageAnswered = true;
    try {
      localStorage.setItem(ageKey(), '1');
    } catch {
      /* remembered for this page only */
    }
    closeAgeGate();
    return;
  }
  if (target.closest('#denyButton')) {
    const popup = document.getElementById('popup');
    window.location.href = popup?.dataset.exitUrl || 'https://www.google.com/';
    return;
  }

  // Counter promo: the badge opens the conditions window
  const promoBtn = target.closest<HTMLElement>('[data-counter-promo]');
  if (promoBtn) {
    e.preventDefault();
    openCounterPromo(promoBtn, state.shop.settings.counter_promo);
    return;
  }

  // Cart notification
  if (target.closest('.cart-notification__close') || target.closest('.cart-notification__links .button-label')) {
    closeNotification();
    return;
  }

  // Quick add on a product with several variants: pick them on the product page
  const quick = target.closest<HTMLElement>('.quick-add__submit[data-product-url]');
  if (quick) {
    e.preventDefault();
    void navigate(quick.dataset.productUrl as string);
    return;
  }

  // "Купить": put the product in the basket and go straight to checkout
  const buy = target.closest<HTMLElement>('[data-buy-now]');
  if (buy) {
    const form = document.getElementById('product-form-product__main') as HTMLFormElement | null;
    const id = form?.dataset.variantId;
    if (form && id && state) {
      const qtyInput = form.elements.namedItem('quantity') as HTMLInputElement | null;
      const qty = Math.max(1, parseInt(qtyInput?.value ?? '1', 10) || 1);
      commitCart(addItem(state.cart, id, qty, variantLimitById(state.shop.products, id, state.shop.settings.max_line_qty)));
      reportCartAdd(id, qty);
      void navigate(buildHref(state.base, '/checkout'));
    }
    return;
  }

  // "Попробовать ещё раз" after a failed read
  if (target.closest('[data-retry]')) {
    e.preventDefault();
    void rerender(true);
    return;
  }

  // "Оформить новый заказ" next to the offer to finish the unpaid one
  if (target.closest('[data-resume-ignore]')) {
    e.preventDefault();
    const f = document.getElementById('checkout-form') as HTMLFormElement | null;
    skipResume = true;
    if (f) void submitCheckout(f);
    return;
  }

  // Copy the buyer's own "Refer a friend" code or link
  const copy = target.closest<HTMLElement>('[data-copy-referral]');
  if (copy) {
    e.preventDefault();
    void copyReferral(copy);
    return;
  }

  // Fresh download links on the paid order page
  if (target.closest('[data-refresh-downloads]')) {
    e.preventDefault();
    void refreshDownloads();
    return;
  }

  // Remove a cart line
  const remove = target.closest<HTMLElement>('[data-remove-variant]');
  if (remove) {
    e.preventDefault();
    const s = state;
    commitCart(removeItem(s.cart, remove.dataset.removeVariant as string));
    void rerender();
    return;
  }

  // Search reset
  const reset = target.closest<HTMLElement>('.reset__button');
  if (reset) {
    const input = reset.closest('form')?.querySelector<HTMLInputElement>('input[name="q"]');
    if (input) {
      input.value = '';
      input.focus();
    }
    reset.classList.add('hidden');
    return;
  }

  // Internal navigation
  const a = target.closest<HTMLAnchorElement>('a[href]');
  if (!a || e.defaultPrevented || e.button !== 0 || e.metaKey || e.ctrlKey || e.shiftKey || e.altKey) return;
  if (a.target && a.target !== '_self') return;
  if (a.hasAttribute('download')) return;
  const rawHref = a.getAttribute('href') ?? '';
  if (rawHref.startsWith('#') || rawHref === '') return;
  let u: URL;
  try {
    u = new URL(a.href, location.href);
  } catch {
    return;
  }
  if (u.origin !== location.origin) return;
  const base = state.base;
  if (base !== '' && !(u.pathname === base || u.pathname.startsWith(base + '/'))) return;
  e.preventDefault();
  closeNotification();
  void navigate(u.pathname + u.search + u.hash);
}

function onSubmit(e: Event): void {
  if (!state) return;
  const form = e.target as HTMLFormElement;
  const s = state;

  if (form.matches('form[data-type="add-to-cart-form"]')) {
    e.preventDefault();
    const qtyInput = form.elements.namedItem('quantity') as HTMLInputElement | null;
    const qty = wantedQty(qtyInput?.value);
    const variantId = form.dataset.variantId as string;
    const lineMax = s.shop.settings.max_line_qty;
    const max = variantLimitById(s.shop.products, variantId, lineMax);
    const inCart = s.cart.find((i) => i.variant_id === variantId)?.qty ?? 0;
    // The field may already have been cut to the limit on change: it remembers that.
    const limited = overLineLimit(inCart, qty, max) || qtyInput?.dataset.limited === '1';
    if (addToCart(variantId, qty, limited ? limitMessage(max, lineMax) : undefined) && qtyInput) {
      qtyInput.value = String(clampField(qty, max).value);
      showQtyLimit(qtyInput, limited);
    }
    return;
  }
  if (form.id === 'cart') {
    e.preventDefault();
    if (s.cart.length > 0) void navigate(buildHref(s.base, '/checkout'));
    return;
  }
  if (form.matches('form[data-shop-search]')) {
    e.preventDefault();
    const q = (form.elements.namedItem('q') as HTMLInputElement).value.trim();
    document.querySelector<HTMLElement & { close?: (focus: boolean) => void }>('details-modal')?.close?.(false);
    void navigate(buildHref(s.base, '/search') + (q ? '?q=' + encodeURIComponent(q) : ''));
    return;
  }
  if (form.id === 'checkout-form') {
    e.preventDefault();
    void submitCheckout(form);
    return;
  }
  if (form.id === 'ContactForm') {
    e.preventDefault();
    sendContact(form);
  }
}

/** The option values the buyer has picked, per option group, in option order. */
function pickedOptions(): (string | null)[] {
  const out: (string | null)[] = [null, null, null];
  document.querySelectorAll<HTMLInputElement>('.variant-radios input[type="radio"][data-option-index]:checked').forEach((r) => {
    out[Number(r.dataset.optionIndex)] = r.value;
  });
  return out;
}

const optionValues = (v: ShopVariant): (string | null)[] => [v.option1 ?? null, v.option2 ?? null, v.option3 ?? null];

/**
 * Several options: the variant whose values all match the picks. When that combination
 * is not sold, fall back to the first variant that has the value just picked and move
 * the other groups to it.
 */
function variantForOptionPick(product: ShopProduct, changed: HTMLInputElement): ShopVariant | undefined {
  const picked = pickedOptions();
  const exact = product.variants.find((v) => optionValues(v).every((val, i) => i >= product.option_names.length || val === picked[i]));
  if (exact) return exact;
  const idx = Number(changed.dataset.optionIndex);
  const near = product.variants.find((v) => optionValues(v)[idx] === changed.value);
  if (near) {
    optionValues(near).forEach((val, i) => {
      document
        .querySelectorAll<HTMLInputElement>(`.variant-radios input[data-option-index="${i}"]`)
        .forEach((r) => (r.checked = r.value === val));
    });
  }
  return near;
}

/** Everything on the product page that follows the chosen variant. */
function applyVariant(product: ShopProduct, variant: ShopVariant): void {
  const s = state as State;
  const priceHost = document.getElementById('price-product__main');
  if (priceHost) priceHost.innerHTML = priceBlock(ctxOf(s), product, { variant, showBadges: true, large: true });
  updateSaleCountdowns();
  const form = document.getElementById('product-form-product__main') as HTMLFormElement | null;
  if (form) {
    form.dataset.variantId = variant.id;
    const hidden = form.querySelector<HTMLInputElement>('input.product-variant-id');
    if (hidden) hidden.value = variant.id;
  }
  const btn = document.getElementById('ProductSubmitButton-product__main') as HTMLButtonElement | null;
  if (btn) {
    btn.disabled = !variant.available;
    btn.innerHTML = buyButtonHtml(variant);
  }
  // The field follows the variant: its limit is this variant's stock (cut to the shop's line limit).
  const qtyField = document.getElementById('Quantity-product__main') as HTMLInputElement | null;
  if (qtyField) {
    const limit = variantLimit(variant, s.shop.settings.max_line_qty);
    qtyField.max = String(limit);
    const cut = clampField(qtyField.value, limit);
    if (qtyField.value !== '' && cut.limited) qtyField.value = String(cut.value);
    showQtyLimit(qtyField, cut.limited);
  }
  syncInCart(variant.id);
  const buyNow = document.querySelector<HTMLElement>('.shopify-payment-button');
  if (buyNow) buyNow.hidden = !variant.available;
}

function onChange(e: Event): void {
  if (!state) return;
  const el = e.target as HTMLInputElement;
  const s = state;

  // Cart page quantity
  if (el.matches('.cart-item .quantity__input')) {
    const id = el.dataset.quantityVariantId as string;
    const qty = parseInt(el.value, 10);
    const max = variantLimitById(s.shop.products, id, s.shop.settings.max_line_qty);
    commitCart(setQty(s.cart, id, Number.isFinite(qty) ? qty : 1, max));
    cartLimited = Number.isFinite(qty) && clampField(qty, max).limited ? id : null;
    void rerender();
    return;
  }

  // Product page quantity: a number past the shop's per-line limit is cut to it, with the reason
  if (el.matches('.product-form__quantity .quantity__input')) {
    const { value, limited } = clampField(el.value, Number(el.max) > 0 ? Number(el.max) : s.shop.settings.max_line_qty);
    if (el.value !== '' && limited) el.value = String(value);
    showQtyLimit(el, limited);
    return;
  }

  // Variant pills on the product page: one group for a single option, one group per option for several
  if (el.matches('.variant-radios input[type="radio"]')) {
    const info = document.querySelector<HTMLElement>('product-info[data-product-slug]');
    const product = s.shop.products.find((p) => p.slug === info?.dataset.productSlug);
    if (!product) return;
    const variant = el.dataset.optionIndex !== undefined ? variantForOptionPick(product, el) : product.variants.find((v) => v.id === el.dataset.variantId);
    if (variant) applyVariant(product, variant);
    return;
  }

  // Keep the checkout form's values when it is re-rendered with errors
  if (el.form?.id === 'checkout-form') {
    checkoutState.values = readCheckoutForm(el.form);
  }
}

function onInput(e: Event): void {
  const el = e.target as HTMLInputElement;
  if (el.id === 'Checkout-promo') updateCodeDiscount(el.value);
  if (el.matches('.search__input')) {
    el.closest('form')?.querySelector('.reset__button')?.classList.toggle('hidden', el.value === '');
  }
}

/**
 * A friend's code typed into the checkout: show what it would take off, worked out like the server does,
 * without drawing the page again (a redraw would take the focus out of the field). A preview only.
 */
function updateCodeDiscount(code: string): void {
  const s = state as State;
  const ctx = ctxOf(s);
  const lines = resolveLines(s.cart, s.shop.products);
  const settings = s.shop.settings;
  const subtotal = subtotalMinor(lines);
  const discount = referralDiscountMinor(subtotal, previewDiscountPct(settings), code);
  document.querySelectorAll<HTMLElement>('[data-ref-discount-row], [data-ref-discount-note]').forEach((n) => {
    n.hidden = discount <= 0;
  });
  document.querySelectorAll<HTMLElement>('[data-ref-discount]').forEach((n) => {
    n.textContent = money(ctx, discount);
  });
  document.querySelectorAll<HTMLElement>('[data-ref-total]').forEach((n) => {
    n.textContent = money(ctx, totalMinor(settings, lines) - discount);
  });
}

function onFocusIn(e: FocusEvent): void {
  const el = e.target as HTMLInputElement;
  if (el.id && el.id.startsWith('ShareUrl-')) el.select();
}

function onKeyUp(e: KeyboardEvent): void {
  if (e.key === 'Escape') closeNotification();
}

// ---- checkout -------------------------------------------------------------------

function readCheckoutForm(form: HTMLFormElement): CheckoutForm {
  const v = (n: string): string => (form.elements.namedItem(n) as HTMLInputElement | null)?.value ?? '';
  return {
    name: v('name'),
    email: v('email'),
    phone: v('phone'),
    address1: v('address1'),
    address2: v('address2'),
    city: v('city'),
    postal: v('postal'),
    note: v('note'),
    consent18: (form.elements.namedItem('consent18') as HTMLInputElement | null)?.checked ?? false,
    promo: v('promo').trim(),
  };
}

/** The buyer's language for the order's e-mails and the payment page: the one the page is in. */
function pageLocale(): string {
  const lang = (document.documentElement.lang || 'ru').toLowerCase().split('-')[0];
  return lang || 'ru';
}

/** Set by "Оформить новый заказ": the next submit does not look for an unpaid order first. */
let skipResume = false;

type PriceChange = 'started' | 'ended' | 'other';

function applyCheckoutPrices(lines: CartLine[], details: unknown): PriceChange | undefined {
  const quote = details as {
    subtotal_minor?: unknown;
    items?: { variant_id?: string; price_minor?: number; regular_price_minor?: number }[];
  } | null;
  if (!Array.isArray(quote?.items)) return undefined;
  const prices = new Map(quote.items.map((item) => [item?.variant_id, item]));
  let subtotal = 0;
  for (const { variant, qty } of lines) {
    const price = prices.get(variant.id);
    const current = price?.price_minor ?? -1;
    const regular = price?.regular_price_minor ?? -1;
    if (!Number.isSafeInteger(current) || !Number.isSafeInteger(regular) || current < 0 || regular < current) return undefined;
    subtotal += current * qty;
  }
  if (!Number.isSafeInteger(subtotal) || subtotal !== quote.subtotal_minor) return undefined;

  let change: PriceChange | undefined;
  for (const { variant } of lines) {
    const price = prices.get(variant.id)!;
    if (variant.price_minor === price.price_minor) continue;
    let lineChange: PriceChange = 'other';
    const regular = price.regular_price_minor!;
    if (!variant.sale && variant.price_minor === regular && price.price_minor! < regular) lineChange = 'started';
    if (variant.sale && variant.compare_at_minor === regular && price.price_minor === regular) lineChange = 'ended';
    change = change === undefined || change === lineChange ? lineChange : 'other';
    variant.price_minor = price.price_minor!;
    variant.compare_at_minor = regular;
    variant.sale = null;
  }
  return change ?? 'other';
}

/**
 * An unpaid order this browser started and whose payment page can still be opened. The buyer who
 * came back with "Назад" is offered it instead of a second order and a second reservation.
 */
async function findResumeOffer(s: State): Promise<ResumeOffer | undefined> {
  const token = storedOrderToken(s.org);
  if (!token) return undefined;
  try {
    const st = await getOrderStatus(token);
    if (st.status === 'pending' && st.payment_url) {
      const currency = st.currency || s.shop.settings.currency;
      return {
        paymentUrl: st.payment_url,
        number: st.number,
        totalLabel: st.total_minor != null ? formatMoney(st.total_minor, currency) : undefined,
      };
    }
    // Paid, expired or cancelled: nothing to come back to. A pending order a person is checking stays ours.
    if (st.status !== 'pending' || !st.review_reason) forgetOrderToken(s.org);
  } catch (e) {
    if (isNotFound(e)) forgetOrderToken(s.org);
  }
  return undefined;
}

async function submitCheckout(form: HTMLFormElement): Promise<void> {
  if (form.querySelector<HTMLButtonElement>('#checkout-pay')?.disabled) return;
  const s = state as State;
  const values = readCheckoutForm(form);
  const lines = resolveLines(s.cart, s.shop.products);
  // A cart without a physical product takes no address and no delivery fee.
  const ships = needsShipping(lines);
  const errors = validateCheckoutForm(values, s.shop.settings.age_gate_min_age, ships, s.shop.settings.country_iso2 || 'IL');
  checkoutState = { values, errors };
  if (Object.keys(errors).length > 0) {
    await rerender();
    (document.querySelector('.field--with-error input, [aria-invalid="true"]') as HTMLElement | null)?.focus();
    return;
  }
  if (lines.length === 0) return;
  if (!allAvailable(lines)) {
    checkoutState = { values, errors: {}, message: 'Некоторых товаров из вашей корзины уже нет в наличии. Удалите их из корзины.' };
    await rerender();
    return;
  }
  const captchaKey = s.shop.settings.captcha_site_key || '';
  const captcha = captchaKey ? captchaToken(form) : '';
  if (captchaKey && !captcha) {
    checkoutState = { values, errors: {}, message: MSG.captchaWait };
    await rerender();
    return;
  }
  const btn = form.querySelector<HTMLButtonElement>('#checkout-pay');
  if (btn) btn.disabled = true;
  if (!skipResume) {
    const offer = await findResumeOffer(s);
    if (offer) {
      checkoutState = { values, errors: {}, resume: offer };
      await rerender();
      document.getElementById('checkout-resume')?.scrollIntoView?.({ block: 'center' });
      return;
    }
  }
  skipResume = false;
  checkoutState = { values, errors: {}, submitting: true };
  try {
    const req = buildCheckoutRequest(
      lines.map(({ item }) => item),
      values,
      location.origin + buildHref(s.base, '/checkout/result'),
      pageLocale(),
      s.shop.settings.country_iso2 || 'IL',
      ships,
      captcha || undefined,
    );
    req.expected_subtotal_minor = subtotalMinor(lines);
    const attribution = readAttribution() ?? landing;
    if (attribution) req.attribution = attribution;
    // The checkout page's own address, built here rather than read from the address bar.
    const context = buyerContext(location.origin + buildHref(s.base, '/checkout'));
    if (context) req.buyer_context = context;
    const created = await createCheckout(s.org, req);
    // A Turnstile token is good for one request.
    resetCaptcha();
    try {
      localStorage.setItem(orderKey(s.org), created.order_token);
    } catch {
      /* the return page then finds the token in the query */
    }
    // A personal code takes its discount off the goods on the server: the payment page shows the discounted sum.
    const expected = totalMinor(s.shop.settings, lines) - (created.discount_minor ?? 0);
    if (created.payment_url && created.total_minor !== expected) {
      // The prices moved between the catalog and the order: never send the buyer to pay a sum they were not shown.
      const currency = created.currency || s.shop.settings.currency;
      await refreshCatalog();
      checkoutState = {
        values,
        errors: {},
        message: `Сумма заказа изменилась: ${formatMoney(created.total_minor, currency)} вместо ${formatMoney(expected, currency)}. Мы обновили цены, проверьте корзину.`,
        resume: { paymentUrl: created.payment_url, number: created.number, totalLabel: formatMoney(created.total_minor, currency) },
      };
      await rerender();
      return;
    }
    checkoutState = { values, errors: {} };
    // The code is spent on this order: the next one starts without it.
    if (values.promo) forgetPromo(s.org);
    if (created.payment_url) {
      window.location.assign(created.payment_url);
    } else {
      // A free order is paid on the spot: no payment page, straight to its status.
      await navigate(buildHref(s.base, '/checkout/' + created.order_token));
    }
  } catch (e) {
    resetCaptcha();
    let message = checkoutErrorMessage(e, s.shop.settings.contact_email);
    let notes: string[] | undefined;
    let resume: ResumeOffer | undefined;
    if (e instanceof ApiError) {
      if (e.code === 'shop.price_changed') {
        const change = applyCheckoutPrices(lines, e.details);
        if (!change) await refreshCatalog();
        const reason = change === 'started' ? 'Акция началась. ' : change === 'ended' ? 'Акция закончилась. ' : '';
        checkoutState = {
          values, errors: {}, priceChanged: true,
          message: reason + 'Цены товаров изменились. Проверьте сумму заказа и подтвердите оплату.',
        };
        await rerender();
        document.getElementById('checkout-pay')?.focus();
        return;
      } else if (e.code === 'shop.out_of_stock') {
        // Cut the basket to what the server says is left, say what changed, then bring the catalog up to date.
        const cut = applyShortage(s.cart, s.shop.products, parseShortage(e.details));
        commitCart(cut.items);
        await refreshCatalog();
        notes = cut.notes;
        message = 'Часть товаров закончилась, пока вы оформляли заказ. Мы обновили корзину, проверьте её и оформите заказ ещё раз.';
      } else if (e.code === 'shop.postal_required' || e.code === 'shop.invalid_postal') {
        // The server's own verdict on the postal code: show it under the field, in Russian.
        const country = s.shop.settings.country_iso2 || 'IL';
        checkoutState = { values, errors: { postal: validatePostal(values.postal, country) ?? 'Проверьте индекс: 7 цифр' } };
        await rerender();
        (document.querySelector('#Checkout-postal') as HTMLElement | null)?.focus();
        return;
      } else if (e.code === 'shop.invalid_item' || e.code === 'shop.stock_changed') {
        const bad = (e.details as { variant_id?: unknown } | null | undefined)?.variant_id;
        if (typeof bad === 'string') commitCart(removeItem(s.cart, bad));
        await refreshCatalog();
      } else if (e.code === 'shop.too_many_pending') {
        resume = await findResumeOffer(s);
      } else if (e.code.startsWith('promo.')) {
        // The server's verdict on the friend's code: under the code field, and the rest of the form stays as typed.
        checkoutState = { values, errors: { promo: message } };
        await rerender();
        (document.querySelector('#Checkout-promo') as HTMLElement | null)?.focus();
        return;
      }
    }
    checkoutState = { values, errors: {}, message, notes, resume };
    await rerender();
  }
}

function sendContact(form: HTMLFormElement): void {
  const s = state as State;
  const to = s.shop.settings.contact_email;
  const get = (sel: string): string => (form.querySelector(sel) as HTMLInputElement | null)?.value ?? '';
  const name = get('#ContactForm-name');
  const email = get('#ContactForm-email');
  const phone = get('#ContactForm-phone');
  const body = get('#ContactForm-body');
  if (!to) return;
  const text = `${name}\n${email}\n${phone}\n\n${body}`;
  window.location.href = `mailto:${to}?subject=${encodeURIComponent(s.shop.settings.shop_name || EINAT_THEME.shopName)}&body=${encodeURIComponent(text)}`;
}

// ---- boot -----------------------------------------------------------------------

/** A page with no shop behind it (bare platform address, unknown organization): styled with the theme, no header or footer. */
function standalone(html: string, title: string): void {
  setRobots(false);
  document.documentElement.className = document.documentElement.className.replace('no-js', 'js');
  applyTheme('not_found');
  root().innerHTML = `<main id="MainContent" class="content-for-layout focus-none" role="main" tabindex="-1">${html}</main>`;
  setMeta(title);
}

/** The shop could not be shown. */
function fatal(message: string): void {
  if (message === T.notFoundTitle) {
    standalone(notFoundView(null), T.notFoundTitle);
    return;
  }
  standalone(`<div class="template-404 page-width page-margin center"><h1 class="title">${esc(message)}</h1></div>`, message);
}

/** The shop could not be reached (not a 404): say so and offer another try. */
function fatalRetry(): void {
  standalone(unreachableView(), MSG.unreachableTitle);
  document.querySelector('[data-retry]')?.addEventListener('click', () => location.reload());
}

async function boot(): Promise<void> {
  document.documentElement.className = document.documentElement.className.replace('no-js', 'js');
  if ('scrollRestoration' in history) history.scrollRestoration = 'manual';
  const loc = locate(location.hostname, location.pathname, location.search);
  // Before any request, pixel or script: the subscription page's proof leaves the address bar.
  if (loc.route.kind === 'subscription') pendingSubscriptionSecrets = takeSubscriptionSecrets(loc.base);
  let org = loc.orgSlug;
  // On a custom domain public/boot.js has usually asked for the organization and the catalog already.
  let prefetched: Promise<ShopData> | null = null;
  try {
    if (org === null) {
      const pre = await takePrefetch(location.hostname);
      if (pre) {
        org = pre.slug;
        rememberHost(location.hostname, org);
        prefetched = pre.shop;
      } else {
        org = await orgForHost(location.hostname);
      }
    }
    if (!org) {
      // The bare platform address on a platform host: nobody's shop.
      if (isPlatformHost(location.hostname) && location.pathname.replace(/\/+$/, '') === '') {
        standalone(platformHomeView(), 'Arena Sold Out');
      } else {
        fatal(T.notFoundTitle);
      }
      return;
    }
    const shop = await (prefetched ?? getShop(org, true));
    // A product that was hidden or deleted since the basket was saved must not stay in it.
    const stored = loadCart(org);
    const cart = reconcileCart(stored, shop.products, shop.settings.max_line_qty);
    state = { org, base: loc.base, shop, cart: withTitles(cart.items, shop.products) };
    // A friend's link carries `?promo=CODE`: remember it for the checkout of this tab.
    capturePromo(org, location.search);
    landing = captureAttribution(location.search);
    saveCart(org, state.cart);
    cartNotices.push(...cart.notes);
    initPixel(EINAT_THEME.metaPixelId, location.hostname, EINAT_THEME.domains);
  } catch (e) {
    console.error(e);
    if (isNotFound(e)) fatal(T.notFoundTitle);
    else fatalRetry();
    return;
  }

  watchImageRatios();
  document.addEventListener('click', onClick);
  document.addEventListener('submit', onSubmit);
  document.addEventListener('change', onChange);
  document.addEventListener('input', onInput);
  document.addEventListener('focusin', onFocusIn);
  document.addEventListener('keyup', onKeyUp);
  window.addEventListener('popstate', () => void rerender(true));
  // Back from the payment page: the browser may restore this page from its cache with the pay button still disabled.
  window.addEventListener('pageshow', (ev) => {
    if (!(ev as PageTransitionEvent).persisted) return;
    checkoutState = { ...checkoutState, submitting: false };
    skipResume = false;
    void rerender(true);
  });

  await rerender();
}

void boot();
