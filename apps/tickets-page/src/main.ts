import { parsePath } from './lib/route.ts';
import { preselectedSession } from './lib/render.ts';
import { hasExplicitLocale, resolveLocale, withOrgDefault } from './lib/locale.ts';
import { descriptionPlain } from './lib/richtext.ts';
import { applyDocumentChrome, eventForCheckoutToken, eventIDWithOpenCheckout, eventPageHref, renderError, renderEvent, renderLoading, renderNotFound, renderPromoterPage } from './lib/render.ts';
import { ApiError, fetchPromoterPage } from './lib/api.ts';
import { renderSeriesPage, resolveEventOrSeries, seriesDescriptionPlain } from './lib/series.ts';
import { renderSellerFooter } from './lib/seller.ts';
import { contactFallbackURL, openContactFromHash, renderContactFooter } from './lib/contact.ts';
import { initTracking } from './lib/tracking.ts';
import { initConversion, trackTicketsClick } from './lib/conversion.ts';
import { isTicketsClickTarget, trackFunnelTicketsClick, trackFunnelView, trackPageView, trackPartnerClick, trackVideoPlay, type TrackContext } from './lib/track.ts';
import { mountMyTickets, renderMyTicketsFooter, setNoIndex, takeLinkToken, takeTopUpReturnToken } from './lib/my-tickets.ts';
import { t } from './lib/i18n.ts';
import { LANG_STORAGE_KEY } from './lib/lang-switcher.ts';

/** Resolved at build time by Vite from the VITE_API_BASE_URL build arg
 * (see Dockerfile / .env). Empty string falls back to same-origin relative
 * requests, matching the widget's own apiBase convention. */
const API_BASE: string = (import.meta.env.VITE_API_BASE_URL as string | undefined)?.trim() ?? '';

/**
 * loadWidgetScript injects the <arena-tickets> custom-element bundle as a
 * plain runtime <script> tag rather than a static index.html reference:
 * the file is served from THIS SAME nginx container at
 * /widget/v1/arena-tickets.js (copied in from the widget build stage — see
 * Dockerfile), which is not part of this app's own Vite module graph and
 * does not exist on disk at build time. Idempotent — safe to call once.
 */
function loadWidgetScript(): void {
  if (document.querySelector('script[data-arena-widget]')) return;
  const script = document.createElement('script');
  script.type = 'module';
  script.src = '/widget/v1/arena-tickets.js';
  script.dataset.arenaWidget = 'true';
  document.head.appendChild(script);
}

/** The event page being shown, for the funnel's tickets_click step; null on every other page. */
let funnelPageCtx: TrackContext | null = null;

/** One listener for the whole load: a click on a ticket-selection element of the event page is one tickets_click step. */
function onFunnelTicketsClick(e: Event): void {
  if (funnelPageCtx && isTicketsClickTarget(e.target)) trackFunnelTicketsClick(funnelPageCtx);
}

// The page builds separately from the widget. Match widget/src/lib/paidReceipt.ts
// without consuming the receipt or ever sending its token to analytics.
function returningToReceipt(feed: string, event: string): boolean {
  try {
    const nav = performance.getEntriesByType('navigation')[0] as PerformanceNavigationTiming | undefined;
    if (nav?.type !== 'reload' && nav?.type !== 'back_forward') return false;
    const session = preselectedSession(window.location.search) ?? '';
    return !!sessionStorage.getItem('arena_paid_receipt:' + JSON.stringify([feed, event, session, '']));
  } catch { return false; }
}

async function main(): Promise<void> {
  const mainEl = document.getElementById('asa-main');
  if (!mainEl) return;
  document.addEventListener('click', onFunnelTicketsClick);

  const locale = resolveLocale(
    window.location.search,
    navigator.languages ?? [navigator.language],
    readRememberedLang(),
  );
  const explicitLocale = hasExplicitLocale(window.location.search, readRememberedLang());
  rememberExplicitLang(window.location.search);
  applyDocumentChrome(locale, null);

  const route = parsePath(window.location.pathname);
  if (!route) {
    renderNotFound(mainEl, locale);
    return;
  }

  // A personal page: no widget, no tracking, no pixels.
  if (route.kind === 'my-tickets') {
    const { orgSlug } = route;
    // Before any request: the one-time token leaves the address bar at once.
    const store = safeSessionStorage();
    const linkToken = takeLinkToken(orgSlug, window.location.href, store, window.history);
    const topUpReturnToken = takeTopUpReturnToken(window.location.href, window.history);
    setNoIndex();
    const base = { apiBase: API_BASE, orgSlug, linkToken, topUpReturnToken, store, origin: window.location.origin };
    if (orgSlug === null) {
      applyDocumentChrome(locale, { title: t(locale).myTicketsTitle });
      mountMyTickets(mainEl, { ...base, locale });
      return;
    }
    const loadMyTickets = async (): Promise<void> => {
      mainEl.textContent = t(locale).myTicketsLoading;
      try {
        const data = await fetchPromoterPage(API_BASE, orgSlug);
        const pageLocale = withOrgDefault(locale, explicitLocale, data.default_locale);
        applyDocumentChrome(pageLocale, { title: t(pageLocale).myTicketsTitle });
        renderSellerFooter(data.seller, pageLocale);
        renderContactFooter({
          apiBase: API_BASE,
          slug: orgSlug,
          locale: pageLocale,
          form: data.contact_form,
          phone: data.seller?.public_contact?.phone ?? undefined,
        });
        mountMyTickets(mainEl, { ...base, locale: pageLocale, orgName: data.org.name, config: data.my_tickets });
      } catch (err) {
        if (err instanceof ApiError && err.status === 404) {
          renderNotFound(mainEl, locale);
          return;
        }
        renderError(mainEl, locale, () => {
          void loadMyTickets();
        });
      }
    };
    await loadMyTickets();
    return;
  }

  if (route.kind === 'promoter') {
    // A payment return: the address names a checkout, not an event.
    const returnToken = new URLSearchParams(window.location.search).get('checkout_token');
    const loadPromoter = async (): Promise<void> => {
      renderLoading(mainEl, locale);
      try {
        const data = await fetchPromoterPage(API_BASE, route.orgSlug);
        // The widget left the token under the event it was bought on: that
        // event's page shows the outcome.
        const bought = returnToken ? eventForCheckoutToken(data.events, returnToken, safeSessionStorage()) : null;
        if (bought) {
          window.location.replace(eventPageHref(data.org.slug, bought.slug, window.location.search + window.location.hash));
          return;
        }
        const pageLocale = withOrgDefault(locale, explicitLocale, data.default_locale);
        applyDocumentChrome(pageLocale, { title: data.org.name });
        renderSellerFooter(data.seller, pageLocale);
        const contactCtx = {
          apiBase: API_BASE,
          slug: route.orgSlug,
          locale: pageLocale,
          form: data.contact_form,
          phone: data.seller?.public_contact?.phone ?? undefined,
        };
        renderContactFooter(contactCtx);
        renderMyTicketsFooter(route.orgSlug, pageLocale, window.location.search);
        renderPromoterPage(mainEl, data, pageLocale, {
          apiBase: API_BASE,
          returnToken,
          // No token in the address: only scroll to the event with a checkout
          // the widget left behind.
          openEventID: returnToken ? null : eventIDWithOpenCheckout(data.events, safeSessionStorage()),
        });
        // The only case in which this page mounts a widget.
        if (returnToken) loadWidgetScript();
        openContactFromHash(contactCtx);
        initTracking({ enabled: data.org.tracking_enabled, locale: pageLocale, privacyUrl: data.contact_form?.privacy_url });
      } catch (err) {
        if (err instanceof ApiError && err.status === 404) {
          renderNotFound(mainEl, locale);
          return;
        }
        renderError(mainEl, locale, () => {
          void loadPromoter();
        });
      }
    };
    await loadPromoter();
    return;
  }

  // route.kind === 'event' from here on.
  loadWidgetScript();
  const bankReturn = new URLSearchParams(window.location.search).has('checkout_token');

  const loadEvent = async (): Promise<void> => {
    renderLoading(mainEl, locale);
    try {
      const resolved = await resolveEventOrSeries(API_BASE, route.orgSlug, route.eventSlug);
      if (resolved.kind === 'series') {
        // A tour lives at the same address shape as an event: /{org}/{slug}.
        const sdata = resolved.data;
        const seriesLocale = withOrgDefault(locale, explicitLocale, sdata.default_locale);
        applyDocumentChrome(seriesLocale, {
          title: sdata.series.name,
          descriptionPlain: seriesDescriptionPlain(sdata.series.description_html),
        });
        // An outside box office link of the tour page is a TicketsClick too.
        renderSeriesPage(mainEl, sdata, seriesLocale, { orgSlug: route.orgSlug, onPartnerClick: () => trackTicketsClick() });
        renderSellerFooter(sdata.seller, seriesLocale);
        const seriesContact = {
          apiBase: API_BASE,
          slug: route.orgSlug,
          locale: seriesLocale,
          form: sdata.contact_form,
          phone: sdata.seller?.public_contact?.phone ?? undefined,
        };
        renderContactFooter(seriesContact);
        renderMyTicketsFooter(route.orgSlug, seriesLocale, window.location.search);
        openContactFromHash(seriesContact);
        initConversion({ apiBase: API_BASE, slug: route.orgSlug, seriesSlug: route.eventSlug, enabled: sdata.org.tracking_enabled });
        initTracking({ enabled: sdata.org.tracking_enabled, locale: seriesLocale, privacyUrl: sdata.contact_form?.privacy_url });
        return;
      }
      const data = resolved.data;
      const resumingCheckout = bankReturn || returningToReceipt(data.feed_token, data.event.id);
      const pageLocale = withOrgDefault(locale, explicitLocale, data.default_locale);
      // The teaser leads; else the plain text of the description (the server's
      // description_text, or the old plainText of the raw one on an older backend).
      applyDocumentChrome(
        pageLocale,
        data.event.short_description
          ? { title: data.event.title, description: data.event.short_description }
          : { title: data.event.title, descriptionPlain: descriptionPlain(data.event) },
      );
      // Page statistics (HP-2a): the video and partner-link hooks of the
      // materials block count anonymous hits for this event.
      const trackCtx = { apiBase: API_BASE, slug: route.orgSlug, eventSlug: route.eventSlug, search: window.location.search };
      funnelPageCtx = trackCtx;
      renderEvent(mainEl, data, pageLocale, {
        apiBase: API_BASE,
        resumingCheckout,
        onVideoPlay: () => trackVideoPlay(trackCtx),
        onPartnerClick: () => {
          trackPartnerClick(trackCtx);
          trackTicketsClick();
          trackFunnelTicketsClick(trackCtx);
        },
      });
      // No footer seller line here: the event page has the full seller block.
      const contactCtx = {
        apiBase: API_BASE,
        slug: route.orgSlug,
        feedToken: data.feed_token,
        eventSlug: route.eventSlug,
        locale: pageLocale,
        form: data.contact_form,
        phone: data.seller?.public_contact?.phone ?? undefined,
      };
      renderContactFooter(contactCtx);
      renderMyTicketsFooter(route.orgSlug, pageLocale, window.location.search);
      openContactFromHash(contactCtx);
      // Meta/GA4 funnel through the server: only with tracking on and consent granted.
      // Before initTracking, which announces a stored choice. Coming back from
      // the payment page is not a new view.
      if (!resumingCheckout) initConversion({
        apiBase: API_BASE,
        slug: route.orgSlug,
        eventSlug: route.eventSlug,
        enabled: data.org.tracking_enabled,
      });
      initTracking({ enabled: data.org.tracking_enabled, locale: pageLocale, privacyUrl: data.contact_form?.privacy_url });
      // Page statistics (HP-2a): one anonymous page view per shown event page.
      // Coming back from the payment page is not a new view.
      if (!resumingCheckout) {
        trackPageView(trackCtx);
        // Buyer funnel (spec 50 A7): the first step; the widget below sends the rest.
        trackFunnelView(trackCtx);
      }
    } catch (err) {
      if (err instanceof ApiError && err.status === 404) {
        // A letter's "Write to the organizer" link of an event that is gone:
        // the organization's own page has the same form.
        const fallback = contactFallbackURL(route.orgSlug, window.location);
        if (fallback) {
          window.location.replace(fallback);
          return;
        }
        renderNotFound(mainEl, locale);
        return;
      }
      renderError(mainEl, locale, () => {
        void loadEvent();
      });
    }
  };

  await loadEvent();
}

void main();

/** sessionStorage, or null where it throws (private mode, blocked site
 * data). Reading it must never be able to break the page. */
function safeSessionStorage(): Storage | null {
  try {
    return window.sessionStorage;
  } catch {
    return null;
  }
}

/** Storage can throw (private mode, blocked site data) — never let that break the page. */
function readRememberedLang(): string | null {
  try {
    return window.localStorage.getItem(LANG_STORAGE_KEY);
  } catch {
    return null;
  }
}

/** Remembers only an EXPLICIT `?lang=` choice, never the browser default. */
function rememberExplicitLang(search: string): void {
  const lang = new URLSearchParams(search).get('lang');
  if (!lang) return;
  try {
    window.localStorage.setItem(LANG_STORAGE_KEY, lang);
  } catch {
    /* ignore */
  }
}
