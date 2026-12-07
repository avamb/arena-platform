import type { PageLocale } from './locale.ts';
import { isRtlLocale, toWidgetLocale } from './locale.ts';
import { t } from './i18n.ts';
import { renderLanguageSwitcher } from './lang-switcher.ts';
import { hasDescription, plainText, renderDescription, renderRichText } from './richtext.ts';
import { renderSellerBlock } from './seller.ts';
import { renderContactButton } from './contact.ts';
import { renderMaterials } from './materials.ts';
import { observeOnce, trackFunnelView } from './track.ts';
import { mountBuyBar, removeBuyBar } from './buy-bar.ts';
import type { HostedPageEvent, HostedPageResponse, HostedPromoterPageResponse } from './api.ts';

/** Clears a container's children (avoids innerHTML = '' churn semantics
 * differences and keeps this file free of innerHTML entirely). */
function clear(el: HTMLElement): void {
  while (el.firstChild) el.removeChild(el.firstChild);
  el.classList.remove(POSTER_LAYOUT_CLASS);
  // The bar lives on <body> and belongs to the widget being thrown away.
  removeBuyBar();
}

/** On <main> of an event page with a poster: the two-column desktop layout
 * (style.css, min-width 1000px only). */
const POSTER_LAYOUT_CLASS = 'asa-main--poster';

/** Preserves every query parameter except none are stripped — used when
 * linking between the promoter page and its event pages so `?lang=` (and
 * any future param, e.g. a resumed checkout_token) survives the hop. */
function currentSearch(): string {
  return window.location.search;
}

const SESSION_UUID_RE = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;

/** The session a link such as `/{org}/{event}?session=<uuid>` preselects
 * (spec 43 section 5.1), or null. Only a well-formed uuid counts; whether the
 * session exists is the widget's business (it ignores an unknown or foreign
 * id and shows the first date). The address is only read, never changed. */
export function preselectedSession(search: string): string | null {
  try {
    const v = new URLSearchParams(search).get('session')?.trim() ?? '';
    return SESSION_UUID_RE.test(v) ? v.toLowerCase() : null;
  } catch {
    return null;
  }
}

const PROMO_CODE_RE = /^[A-Z0-9-]{3,64}$/;

/** The promo code a "Refer a friend" link carries (`?promo=<code>`): trimmed,
 * upper-cased, letters, digits and dashes only (3-64), else null. The widget
 * applies it to the first cart; the platform decides whether it fits. The
 * address is only read, never changed. */
export function promoFromSearch(search: string): string | null {
  try {
    const v = (new URLSearchParams(search).get('promo') ?? '').trim().toUpperCase();
    return PROMO_CODE_RE.test(v) ? v : null;
  } catch {
    return null;
  }
}

export function renderLoading(container: HTMLElement, locale: PageLocale): void {
  clear(container);
  const p = document.createElement('p');
  p.className = 'asa-loading';
  p.setAttribute('role', 'status');
  p.textContent = t(locale).loading;
  container.appendChild(p);
}

export function renderNotFound(container: HTMLElement, locale: PageLocale): void {
  clear(container);
  const strings = t(locale);

  const section = document.createElement('section');
  section.className = 'asa-state asa-state--not-found';

  const h1 = document.createElement('h1');
  h1.textContent = strings.notFoundTitle;
  section.appendChild(h1);

  const p = document.createElement('p');
  p.textContent = strings.notFoundBody;
  section.appendChild(p);

  const a = document.createElement('a');
  a.className = 'asa-button';
  a.href = '/';
  a.textContent = strings.notFoundHome;
  section.appendChild(a);

  container.appendChild(section);
}

export function renderError(container: HTMLElement, locale: PageLocale, onRetry: () => void): void {
  clear(container);
  const strings = t(locale);

  const section = document.createElement('section');
  section.className = 'asa-state asa-state--error';

  const h1 = document.createElement('h1');
  h1.textContent = strings.errorTitle;
  section.appendChild(h1);

  const p = document.createElement('p');
  p.textContent = strings.errorBody;
  section.appendChild(p);

  const button = document.createElement('button');
  button.type = 'button';
  button.className = 'asa-button';
  button.textContent = strings.errorRetry;
  button.addEventListener('click', onRetry);
  section.appendChild(button);

  container.appendChild(section);
}

/** The BCP 47 tag handed to Intl for a page locale. Plain `en` means
 * en-US to Intl — "December 19" and "11:00 AM" — but the events on this
 * page are in Europe and their English-speaking buyers are too, so English
 * follows the en-GB conventions: day before month, 24-hour clock. The
 * other locales are 24-hour and day-first already. */
export function intlLocale(locale: PageLocale): string {
  return locale === 'en' ? 'en-GB' : locale;
}

/** True when the event has more than one session: a clock time then
 * belongs to the session chips, not to the event's heading. An older
 * backend sends no count, which is read as one. */
function hasSeveralSessions(event: HostedPageEvent): boolean {
  return typeof event.session_count === 'number' && event.session_count > 1;
}

/** A show that runs past midnight is still that evening's show: an end
 * this soon after midnight is counted on the day before it. */
const LATE_NIGHT_GRACE_MS = 6 * 60 * 60 * 1000;

/** The moment that names the event's LAST day: the latest session start
 * when the venues list several. Otherwise `last_session_at`, which is the
 * END of the last session, less the late-night grace — so a 20:00–00:00
 * concert does not read as two days, while a festival pass (one session)
 * ending at 21:00 two days later stays multi-day. Never before the first
 * start. */
function lastDayOf(event: HostedPageEvent): Date {
  const first = Date.parse(event.first_session_at ?? '');
  const starts = (event.venues ?? [])
    .flatMap((venue) => venue.session_starts ?? [])
    .map((iso) => Date.parse(iso))
    .filter((ms) => !Number.isNaN(ms));
  if (starts.length > 1) return new Date(Math.max(first, ...starts));
  const end = Date.parse(event.last_session_at ?? event.first_session_at ?? '');
  return new Date(Math.max(first, end - LATE_NIGHT_GRACE_MS));
}

/** True when the event's first and last day differ on the calendar of the
 * venue's zone. */
function spansSeveralDays(event: HostedPageEvent, tz: string | undefined): boolean {
  if (!event.first_session_at) return false;
  const dayKeyFmt = new Intl.DateTimeFormat('en-CA', { dateStyle: 'short', timeZone: tz });
  return dayKeyFmt.format(new Date(event.first_session_at)) !== dayKeyFmt.format(lastDayOf(event));
}

/** The "when" line of the event heading: "Saturday 19 December 2026 at
 * 11:00" for an event with ONE session, the date alone when it has
 * several (the session chips below carry the times — printing the first
 * session's time here made an organizer with 11:00 and 12:30 shows report
 * "the time is wrong" without scrolling), and a span of dates for a
 * multi-day event. Times are shown in the event's own venue zone
 * (`first_session_timezone`) rather than the viewer's — a buyer in Madrid
 * checking a Prague master class should see Prague local time; the
 * viewer's zone is the fallback when it is unknown. Empty when the event
 * has no date yet. */
export function formatEventWhen(event: HostedPageEvent, locale: PageLocale): string {
  if (!event.first_session_at) return '';
  const tz = event.first_session_timezone ?? undefined;
  const tag = intlLocale(locale);
  try {
    const start = new Date(event.first_session_at);
    if (spansSeveralDays(event, tz)) {
      return new Intl.DateTimeFormat(tag, { day: 'numeric', month: 'long', year: 'numeric', timeZone: tz }).formatRange(start, lastDayOf(event));
    }
    if (hasSeveralSessions(event)) {
      return new Intl.DateTimeFormat(tag, { weekday: 'long', day: 'numeric', month: 'long', year: 'numeric', timeZone: tz }).format(start);
    }
    return new Intl.DateTimeFormat(tag, {
      weekday: 'long',
      day: 'numeric',
      month: 'long',
      year: 'numeric',
      hour: '2-digit',
      minute: '2-digit',
      hourCycle: 'h23',
      timeZone: tz,
    }).format(start);
  } catch {
    return event.first_session_at;
  }
}

/** "Doors open 19:30" for an event with ONE session whose organizer gave
 * a doors time, on the venue's clock like the start; empty otherwise (with
 * several sessions the doors time would belong to one of them only). */
export function formatEventDoors(event: HostedPageEvent, locale: PageLocale): string {
  if (!event.first_session_doors_at || hasSeveralSessions(event)) return '';
  const tz = event.first_session_timezone ?? undefined;
  try {
    const clock = new Intl.DateTimeFormat(intlLocale(locale), {
      hour: '2-digit',
      minute: '2-digit',
      hourCycle: 'h23',
      timeZone: tz,
    }).format(new Date(event.first_session_doors_at));
    return `${t(locale).doorsOpen} ${clock}`;
  } catch {
    return '';
  }
}

export interface RenderEventOptions {
  apiBase: string;
  resumingCheckout: boolean;
  /** Called when a buyer presses play on an embedded video (the provider
   * name: youtube, vimeo, rutube). Analytics hook, task 2-3. */
  onVideoPlay?: (provider: string) => void;
  /** Called when a buyer follows a "where else to buy" link (its host). */
  onPartnerClick?: (host: string) => void;
}

/**
 * renderEvent mounts the hero (image/title/date/venue/description), a back
 * link to the org's promoter page, and the <arena-tickets> widget for a
 * resolved hosted page. Returns the widget host element so the caller can
 * scroll it into view when resuming a checkout.
 */
export function renderEvent(
  container: HTMLElement,
  data: HostedPageResponse,
  locale: PageLocale,
  options: RenderEventOptions,
): HTMLElement {
  clear(container);

  const back = document.createElement('a');
  back.className = 'asa-back-link';
  back.href = `/${encodeURIComponent(data.org.slug)}${currentSearch()}`;
  back.textContent = `← ${t(locale).backToPromoter}`;
  container.appendChild(back);

  const hero = document.createElement('section');
  hero.className = 'asa-hero';
  hero.setAttribute('aria-label', data.event.title);

  const imageURL = data.event.poster_url ?? data.event.image_url;
  if (imageURL) {
    const img = document.createElement('img');
    img.className = 'asa-hero-image';
    img.src = imageURL;
    img.alt = data.event.title;
    hero.appendChild(img);
    container.classList.add(POSTER_LAYOUT_CLASS);
  }

  const heroBody = document.createElement('div');
  heroBody.className = 'asa-hero-body';

  const h1 = document.createElement('h1');
  h1.className = 'asa-hero-title';
  h1.textContent = data.event.title;
  heroBody.appendChild(h1);

  const meta = document.createElement('p');
  meta.className = 'asa-hero-meta';
  const metaParts: string[] = [];
  const when = formatEventWhen(data.event, locale);
  const doors = formatEventDoors(data.event, locale);
  if (doors) {
    metaParts.push(doors);
  }
  if (data.event.venue_names.length > 0) {
    metaParts.push(data.event.venue_names.join(', '));
  }
  if (data.event.age_rating) {
    metaParts.push(data.event.age_rating);
  }
  if (when) {
    const strong = document.createElement('strong');
    strong.className = 'asa-hero-when';
    strong.textContent = when;
    meta.appendChild(strong);
  }
  if (metaParts.length > 0) {
    meta.append(`${when ? ' · ' : ''}${metaParts.join(' · ')}`);
  }
  if (meta.hasChildNodes()) {
    heroBody.appendChild(meta);
  }

  // The event's own full description leads; the short one is the card blurb
  // and only stands in when nothing longer was written.
  // description_html (the server's safe HTML) leads; an older backend sends
  // only the raw description, which the legacy renderer reads.
  if (hasDescription(data.event) || data.event.short_description) {
    const box = document.createElement('div');
    box.className = 'asa-hero-description';
    box.appendChild(
      hasDescription(data.event)
        ? renderDescription(document, data.event)
        : renderRichText(document, data.event.short_description ?? ''),
    );
    heroBody.appendChild(box);
  }

  hero.appendChild(heroBody);
  container.appendChild(hero);

  const widgetSection = document.createElement('section');
  widgetSection.className = 'asa-widget-wrap';
  widgetSection.setAttribute('aria-label', 'Ticket purchase');
  widgetSection.id = 'asa-widget';

  const widget = document.createElement('arena-tickets');
  widget.setAttribute('feed-token', data.feed_token);
  widget.setAttribute('event-id', data.event.id);
  // `?session=<uuid>` (a QR for one date) selects that date; the date chips stay.
  const wantedSession = preselectedSession(currentSearch());
  if (wantedSession) {
    widget.setAttribute('session-id', wantedSession);
  }
  // `?promo=<code>` (a friend's link) is handed to the widget, which applies it
  // to the first cart and keeps it for the tab.
  const wantedPromo = promoFromSearch(currentSearch());
  if (wantedPromo) {
    widget.setAttribute('promo', wantedPromo);
  }
  // The hero above already shows the poster whole; the widget's own cover
  // would print the same picture a second time, cropped.
  if (imageURL) {
    widget.setAttribute('cover', 'hidden');
    // Beside the poster the seat map must fit the screen: a compact top.
    widget.setAttribute('layout', 'wide');
  }
  // The page itself draws the gallery, videos, map, other sellers and the
  // photo report below (renderMaterials); the widget must not repeat them.
  widget.setAttribute('materials', 'hidden');
  // Buyer funnel (spec 50 A7): the page counts the view itself (main.ts), the
  // widget sends session_open and seats_chosen on a buyer action.
  widget.setAttribute('funnel', 'hosted_page');
  // No separate cart screen: the cart lines and the buyer form share one
  // screen, as on the Lampyris site (owner decision 26.11).
  widget.setAttribute('checkout', 'one-step');
  widget.setAttribute('locale', toWidgetLocale(locale));
  if (options.apiBase) {
    widget.setAttribute('api-base', options.apiBase);
  }
  widgetSection.appendChild(widget);
  container.appendChild(widgetSection);

  // A paid order (fresh, or a return from the hosted payment page with an
  // already-paid checkout_token: the widget fires the event on both paths)
  // drops the poster and description so "Payment successful" is what the
  // buyer sees; the title and the date/venue line stay.
  widget.addEventListener('arena:order_paid', () => {
    hero.classList.add('asa-hero--paid');
    container.classList.remove(POSTER_LAYOUT_CLASS);
    removeBuyBar();
    widget.removeAttribute('layout');
    const reduce =
      typeof window.matchMedia === 'function' &&
      window.matchMedia('(prefers-reduced-motion: reduce)').matches;
    if (typeof widgetSection.scrollIntoView === 'function') {
      widgetSection.scrollIntoView({ block: 'start', behavior: reduce ? 'auto' : 'smooth' });
    }
  });

  // Gallery, videos, map, other sellers and the photo report — under the
  // purchase card so the buying flow keeps the top of the page, and only the
  // sections the event has data for (an older backend sends none).
  const materials = renderMaterials(data.materials, locale, data.event.venue_names, {
    onVideoPlay: options.onVideoPlay,
    onPartnerClick: options.onPartnerClick,
  }, data.event.venues ?? []);
  if (materials) {
    container.appendChild(materials);
  }

  // Who the buyer's contract is with — under the purchase card, only when
  // the backend sends it (the channel's legal-details switch is on).
  const sellerBlock = renderSellerBlock(data.seller, data.promoter, locale);
  if (sellerBlock) {
    // The page never shows the organizer's e-mail: a buyer writes through
    // the contact form, offered right under the seller's details.
    const contact = renderContactButton({
      apiBase: options.apiBase,
      slug: data.org.slug,
      feedToken: data.feed_token,
      locale,
      form: data.contact_form,
    });
    if (contact) {
      const p = document.createElement('p');
      p.className = 'asa-seller__write';
      p.appendChild(contact);
      sellerBlock.appendChild(p);
    }
    container.appendChild(sellerBlock);
  }

  if (options.resumingCheckout) {
    // Deferred to a microtask/frame so the element has been laid out.
    requestAnimationFrame(() => {
      widgetSection.scrollIntoView({ behavior: 'smooth', block: 'start' });
    });
  } else {
    mountBuyBar(widgetSection, widget, locale);
  }

  return widgetSection;
}

/** The artwork that stands for the WHOLE promoter page, or null when the
 * events do not agree on one.
 *
 * This is what turns a flat list of events into the owner's "tour" shape:
 * a promoter runs a season off one announcement image (the first live
 * client's six master classes all carry the same one), so that image
 * belongs at the top of the page, once, at full size — not repeated as a
 * thumbnail on every row, which made six different classes look like the
 * same thing six times. The moment two events carry DIFFERENT artwork the
 * page is not a tour any more and no poster is promoted: showing one
 * event's poster over another event's row would be a lie. Events with no
 * image of their own do not veto the shared one — a season where only the
 * first date was given the artwork is still one season. */
function sharedPosterURL(events: HostedPageEvent[]): string | null {
  let shared: string | null = null;
  for (const event of events) {
    const url = event.poster_url ?? event.image_url;
    if (!url) continue;
    if (shared === null) shared = url;
    else if (shared !== url) return null;
  }
  return shared;
}

/** True when the page should be a poster catalog rather than a tour.
 *
 * A tour is one season off one artwork (the master classes): the dates ARE
 * the shop, so every picker is open on the page. A catalog is several
 * separate shows, each with its own artwork (a festival next to a one-night
 * reading): a buyer there first picks WHICH show, and every show has its
 * own page with its own sessions. The two are told apart by the artwork
 * itself — two or more different pictures mean separate shows — so an
 * organizer needs no setting and a tour keeps its shape untouched. */
export function isPosterCatalog(events: HostedPageEvent[]): boolean {
  const posters = new Set<string>();
  for (const event of events) {
    const url = event.poster_url ?? event.image_url;
    if (url) posters.add(url);
  }
  return events.length >= 2 && posters.size >= 2;
}

/** Earliest start and latest end across the page's events, as a localized
 * range ("16–18 October 2026"), or "" when no event carries a date.
 * `formatRange` collapses the shared parts itself; the catch covers both
 * an unparseable date and an engine without `formatRange`. */
function formatSpanOfDates(events: HostedPageEvent[], locale: PageLocale): string {
  const starts: number[] = [];
  const ends: number[] = [];
  let timeZone: string | undefined;
  for (const event of events) {
    const start = event.first_session_at ? Date.parse(event.first_session_at) : NaN;
    if (Number.isNaN(start)) continue;
    // The zone of the earliest date names the days of the whole span.
    if (starts.every((other) => start < other)) timeZone = event.first_session_timezone ?? undefined;
    starts.push(start);
    const end = lastDayOf(event).getTime();
    if (!Number.isNaN(end)) ends.push(end);
  }
  if (starts.length === 0) return '';
  const from = new Date(Math.min(...starts));
  const to = new Date(Math.max(...ends, ...starts));
  try {
    const fmt = new Intl.DateTimeFormat(intlLocale(locale), { day: 'numeric', month: 'long', year: 'numeric', timeZone });
    return fmt.formatRange(from, to);
  } catch {
    return '';
  }
}

/** True once the event's last session is over. Such a date stays on the
 * page (the public feed has no cutoff) but must not offer tickets. */
function isPast(event: HostedPageEvent, now: number): boolean {
  const endISO = event.last_session_at ?? event.first_session_at;
  if (!endISO) return false;
  const end = Date.parse(endISO);
  return !Number.isNaN(end) && end < now;
}

interface DateParts {
  /** Day number, or "16–18" when the event spans several days. */
  day: string;
  month: string;
  /** "27 февр – 4 мар" when the days fall in different months or years: it
   * replaces both `day` and `month`. */
  range?: string;
  /** Weekday and clock time; the weekday alone for an event with several
   * sessions on that day (each chip below names its own time); empty for
   * a multi-day event, which has no single start a buyer could rely on. */
  time: string;
}

function dateParts(event: HostedPageEvent, locale: PageLocale): DateParts | null {
  if (!event.first_session_at) return null;
  const tz = event.first_session_timezone ?? undefined;
  const start = new Date(event.first_session_at);
  const tag = intlLocale(locale);
  try {
    const dayFmt = new Intl.DateTimeFormat(tag, { day: 'numeric', timeZone: tz });
    const monthFmt = new Intl.DateTimeFormat(tag, { month: 'short', timeZone: tz });
    const multiDay = spansSeveralDays(event, tz);

    const end = lastDayOf(event);
    const day = multiDay ? `${dayFmt.format(start)}–${dayFmt.format(end)}` : dayFmt.format(start);
    const month = monthFmt.format(start).replace(/\.$/, '');
    let range: string | undefined;
    const monthKeyFmt = new Intl.DateTimeFormat('en-CA', { year: 'numeric', month: '2-digit', timeZone: tz });
    if (multiDay && monthKeyFmt.format(start) !== monthKeyFmt.format(end)) {
      range = new Intl.DateTimeFormat(tag, { day: 'numeric', month: 'short', timeZone: tz })
        .formatRange(start, end)
        // Abbreviated months lose their dot, as `month` does above.
        .replace(/(\p{L}{2,})\./gu, '$1');
    }
    let time = '';
    if (!multiDay) {
      time = hasSeveralSessions(event)
        ? new Intl.DateTimeFormat(tag, { weekday: 'short', timeZone: tz }).format(start)
        : new Intl.DateTimeFormat(tag, {
            weekday: 'short',
            hour: '2-digit',
            minute: '2-digit',
            hourCycle: 'h23',
            timeZone: tz,
          }).format(start);
    }
    return { day, month, range, time };
  } catch {
    return null;
  }
}

/** sessionStorage key under which the widget keeps the checkout it is in
 * the middle of, scoped to the event it was mounted for.
 *
 * Duplicated from `apps/widget/src/lib/store.ts` (`CHECKOUT_TOKEN_KEY` +
 * `checkoutTokenKey`) on purpose: the widget ships as its own bundle and
 * this page cannot import from it. Keep the two in step — the coupling is
 * what lets the page find which row a buyer was paying for when Stripe
 * sends them back here, since the return URL carries no event id. */
const WIDGET_CHECKOUT_TOKEN_PREFIX = 'arena_checkout_token:';

/** The event on this page the buyer has a checkout open for, or null.
 *
 * Stripe returns a buyer to the page they left, which is the whole date
 * list — not the row they were buying from. Without this the buyer lands
 * on a list of closed rows and nothing tells them the payment went
 * through, which is exactly what happened to the first real purchase. */
export function eventIDWithOpenCheckout(
  events: HostedPageEvent[],
  storage: Storage | null,
): string | null {
  if (!storage) return null;
  for (const event of events) {
    try {
      if (storage.getItem(WIDGET_CHECKOUT_TOKEN_PREFIX + event.id)) return event.id;
    } catch {
      // Private mode, blocked site data: no resume, just the plain list.
      return null;
    }
  }
  return null;
}

/** Takes `checkout_token` out of the page URL, returning what it held.
 *
 * Stripe returns a buyer to `…/{org}?checkout_token=…`, and the widget
 * reads that parameter itself. On a single-event page that is right. On
 * the date list it is not: the token names a checkout, not an event, so
 * EVERY row that opened afterwards mounted a widget that found it and
 * showed that order — a buyer who had just paid saw "payment successful"
 * on every other master class and could not buy a second one. Reloading
 * did not help, because the token was still in the address.
 *
 * So the list consumes it once, before any widget mounts, and the widget
 * resumes from the copy it stored under the event it belongs to. History
 * is replaced rather than pushed: the buyer must not be able to go "back"
 * into the stale URL. */
export function consumeCheckoutTokenFromURL(loc: Location, history: History): string | null {
  try {
    const url = new URL(loc.href);
    const token = url.searchParams.get('checkout_token');
    if (!token) return null;
    url.searchParams.delete('checkout_token');
    history.replaceState(null, '', `${url.pathname}${url.search}${url.hash}`);
    return token;
  } catch {
    return null;
  }
}

/** Everything a date card needs to render its own ticket picker. */
export interface PromoterPageOptions {
  apiBase: string;
  /** Id of the event whose card should scroll into view — a buyer coming
   * back from the payment page. */
  openEventID?: string | null;
}

/** One card of the date list: when and what at the top, the event's own
 * words under it, and its ticket picker already open at the bottom — one
 * block per date, nothing to press before a quantity can be chosen.
 *
 * The card used to be a link to a per-event page, then a row that unfolded
 * a picker when pressed. Both are gone: a promoter's date list IS the
 * shop, so every step between arriving and saying "two, please" is a step
 * that loses buyers. Direct links to /{org}/{event} still work and still
 * render the full page — the list simply no longer routes through it.
 *
 * Unlike the tour page this is modelled on, the card leads with the DATE
 * and then names the event: on that site every date of a tour is the same
 * show in a different city, so the city distinguished them; here the six
 * master classes have different titles and different teachers, so the
 * title has to be first-class. */
function renderDateRow(
  event: HostedPageEvent,
  orgSlug: string,
  locale: PageLocale,
  now: number,
  options: PromoterPageOptions,
): HTMLLIElement {
  const li = document.createElement('li');
  li.className = 'asa-date-item';

  const past = isPast(event, now);
  // A past date keeps its link to the event page — there is nothing to
  // pick, and the page is where a buyer checks what they attended. A live
  // one is not a control at all any more: the picker below it is.
  const a = document.createElement(past ? 'a' : 'div') as HTMLElement;
  a.className = past ? 'asa-date-row asa-date-row--past' : 'asa-date-row';
  if (past) {
    (a as HTMLAnchorElement).href = `/${encodeURIComponent(orgSlug)}/${encodeURIComponent(event.slug)}${currentSearch()}`;
  }

  const parts = dateParts(event, locale);
  if (parts) {
    const when = document.createElement('span');
    when.className = 'asa-date-row__when';

    const day = document.createElement('span');
    day.className = 'asa-date-row__day';
    day.textContent = parts.range ?? parts.day;
    when.appendChild(day);

    if (parts.range) {
      day.classList.add('asa-date-row__day--range');
    } else {
      const month = document.createElement('span');
      month.className = 'asa-date-row__month';
      month.textContent = parts.month;
      when.appendChild(month);
    }

    if (parts.time) {
      const time = document.createElement('span');
      time.className = 'asa-date-row__time';
      time.textContent = parts.time;
      when.appendChild(time);
    }
    const doors = formatEventDoors(event, locale);
    if (doors) {
      const d = document.createElement('span');
      d.className = 'asa-date-row__time asa-date-row__doors';
      d.textContent = doors;
      when.appendChild(d);
    }

    a.appendChild(when);
  }

  const what = document.createElement('span');
  what.className = 'asa-date-row__what';

  const title = document.createElement('span');
  title.className = 'asa-date-row__title';
  title.textContent = event.title;
  what.appendChild(title);

  if (event.venue_names.length > 0) {
    const venue = document.createElement('span');
    venue.className = 'asa-date-row__venue';
    venue.textContent = event.venue_names.join(', ');
    what.appendChild(venue);
  }

  a.appendChild(what);

  if (past) {
    const cta = document.createElement('span');
    cta.className = 'asa-button asa-date-row__cta asa-button--ghost';
    cta.setAttribute('aria-hidden', 'true');
    cta.textContent = t(locale).eventPast;
    a.appendChild(cta);
    li.className = 'asa-date-item asa-date-item--past';
    li.appendChild(a);
    return li;
  }

  li.appendChild(a);

  const panel = document.createElement('div');
  panel.className = 'asa-date-panel';
  panel.id = `asa-panel-${event.id}`;
  li.appendChild(panel);
  mountTicketPicker(panel, event, orgSlug, locale, options);

  return li;
}

/** Fills a card's lower half: the event's own words, then its picker.
 *
 * No fetch of its own — `feed_token` arrives with the promoter list, so a
 * six-date season renders from ONE request. It used to be resolved per
 * event, which is why the picker was behind a button: six dates meant six
 * requests to open six pickers. With the token in hand there is nothing
 * left to defer, and nothing left to press. */
function mountTicketPicker(
  panel: HTMLElement,
  event: HostedPageEvent,
  orgSlug: string,
  locale: PageLocale,
  options: PromoterPageOptions,
): void {
  clear(panel);

  // What the event is about is the one thing the card header does NOT say,
  // so it stays. The artwork and the date do not: the season's poster is
  // at the top of the page and the date is in the header a line above, and
  // showing either again here is what made the old event page feel like a
  // pointless extra step.
  if (event.short_description || hasDescription(event)) {
    const box = document.createElement('div');
    box.className = 'asa-date-panel__description';
    box.appendChild(
      event.short_description
        ? renderRichText(document, event.short_description)
        : renderDescription(document, event),
    );
    panel.appendChild(box);
  }

  // An event published through no token we can see cannot be sold from
  // here. That should not happen — the list only returns events resolved
  // THROUGH a token — but the field is optional in the schema, and a card
  // that silently offers nothing is worse than one that sends the buyer
  // to the page that does work.
  if (!event.feed_token) {
    const fallback = document.createElement('a');
    fallback.className = 'asa-button';
    fallback.href = `/${encodeURIComponent(orgSlug)}/${encodeURIComponent(event.slug)}${currentSearch()}`;
    fallback.textContent = t(locale).ticketsCta;
    panel.appendChild(fallback);
    return;
  }

  const widget = document.createElement('arena-tickets');
  widget.setAttribute('feed-token', event.feed_token);
  widget.setAttribute('event-id', event.id);
  widget.setAttribute('cover', 'hidden');
  widget.setAttribute('sessions', 'hidden');
  // The card is already a box. Without this the picker draws a second one
  // inside it, and one date reads as two separate things.
  widget.setAttribute('frame', 'hidden');
  // A catalog/promoter card is only a picker; its event page shows the materials.
  widget.setAttribute('materials', 'hidden');
  // Buyer funnel (spec 50 A7): every card of the page mounts a widget on load,
  // so a widget that merely loaded proves nothing about the buyer. The widget
  // leaves the `view` to this page, which sends it once, when the card first
  // scrolls into view (below). Its session_open and seats_chosen need a buyer
  // action, so the widget still sends those itself.
  widget.setAttribute('funnel', 'tickets_page');
  // No separate cart screen: the cart lines and the buyer form share one
  // screen, as on the Lampyris site (owner decision 26.11).
  widget.setAttribute('checkout', 'one-step');
  widget.setAttribute('locale', toWidgetLocale(locale));
  if (options.apiBase) {
    widget.setAttribute('api-base', options.apiBase);
  }
  panel.appendChild(widget);
  observeOnce(panel, () =>
    trackFunnelView(
      { apiBase: options.apiBase, slug: orgSlug, eventSlug: event.slug, search: currentSearch() },
      'tickets_page',
    ),
  );
}

/** One poster card of the catalog: the artwork, the title, when and where,
 * and nothing to buy — the whole card is a link to the event's own page,
 * where its sessions and ticket picker live. */
export function renderCatalogCard(
  event: HostedPageEvent,
  orgSlug: string,
  locale: PageLocale,
  now: number,
): HTMLLIElement {
  const past = isPast(event, now);
  const li = document.createElement('li');
  li.className = past ? 'asa-card-item asa-card-item--past' : 'asa-card-item';

  const a = document.createElement('a');
  a.className = 'asa-card';
  // Leads to ticket selection of that event: a TicketsClick for the conversion events.
  if (!past) a.setAttribute('data-asa-tickets-click', '1');
  a.href = `/${encodeURIComponent(orgSlug)}/${encodeURIComponent(event.slug)}${currentSearch()}`;

  const imageURL = event.poster_url ?? event.image_url;
  if (imageURL) {
    const img = document.createElement('img');
    img.className = 'asa-card__poster';
    img.src = imageURL;
    img.alt = event.title;
    img.loading = 'lazy';
    a.appendChild(img);
  }

  const body = document.createElement('div');
  body.className = 'asa-card__body';

  const title = document.createElement('h3');
  title.className = 'asa-card__title';
  title.textContent = event.title;
  body.appendChild(title);

  const parts = dateParts(event, locale);
  if (parts) {
    const when = document.createElement('p');
    when.className = 'asa-card__when';
    when.textContent = [parts.range ?? `${parts.day} ${parts.month}`, parts.time, formatEventDoors(event, locale)].filter(Boolean).join(' · ');
    body.appendChild(when);
  }

  if (event.venue_names.length > 0) {
    const venue = document.createElement('p');
    venue.className = 'asa-card__venue';
    venue.textContent = event.venue_names.join(', ');
    body.appendChild(venue);
  }

  const cta = document.createElement('span');
  cta.className = past ? 'asa-button asa-button--ghost asa-card__cta' : 'asa-button asa-card__cta';
  cta.setAttribute('aria-hidden', 'true');
  cta.textContent = past ? t(locale).eventPast : t(locale).ticketsCta;
  body.appendChild(cta);

  a.appendChild(body);
  li.appendChild(a);
  return li;
}

/**
 * renderPromoterPage mounts the page in the shape of a tour: the season's
 * one poster at the top, whole and uncropped, and beneath it the list of
 * dates a buyer picks from — or the localized empty state when the org has
 * none. Backs `/{org_slug}`.
 */
export function renderPromoterPage(
  container: HTMLElement,
  data: HostedPromoterPageResponse,
  locale: PageLocale,
  options: PromoterPageOptions,
): void {
  clear(container);
  const strings = t(locale);
  const poster = sharedPosterURL(data.events);

  const header = document.createElement('section');
  header.className = poster ? 'asa-promoter-header asa-promoter-header--poster' : 'asa-promoter-header';

  if (poster) {
    const img = document.createElement('img');
    img.className = 'asa-promoter-poster';
    img.src = poster;
    img.alt = data.org.name;
    header.appendChild(img);
  }

  const headerText = document.createElement('div');
  headerText.className = 'asa-promoter-header__text';

  if (data.org.logo_url) {
    const logo = document.createElement('img');
    logo.className = 'asa-promoter-logo';
    logo.src = data.org.logo_url;
    logo.alt = data.org.name;
    headerText.appendChild(logo);
  }

  const h1 = document.createElement('h1');
  h1.className = 'asa-promoter-title';
  h1.textContent = data.org.name;
  headerText.appendChild(h1);

  const span = formatSpanOfDates(data.events, locale);
  if (span) {
    const range = document.createElement('p');
    range.className = 'asa-promoter-range';
    range.textContent = span;
    headerText.appendChild(range);
  }

  // The tour page this is modelled on also carries a "choose a date ↓"
  // button here, because its hero is a full-bleed 88vh image and the list
  // is genuinely far below. Ours is a bounded poster with the labelled
  // list immediately under it, so the button would only repeat the
  // heading a finger-width away. Left out on purpose.
  header.appendChild(headerText);
  container.appendChild(header);

  if (data.events.length === 0) {
    const empty = document.createElement('section');
    empty.className = 'asa-state asa-state--empty';

    const h2 = document.createElement('h2');
    h2.textContent = strings.promoterEmptyTitle;
    empty.appendChild(h2);

    const p = document.createElement('p');
    p.textContent = strings.promoterEmptyBody;
    empty.appendChild(p);

    container.appendChild(empty);
    return;
  }

  const section = document.createElement('section');
  section.className = 'asa-dates';
  section.id = 'asa-dates';

  if (data.events.length > 1) {
    const h2 = document.createElement('h2');
    h2.className = 'asa-dates__head';
    h2.textContent = isPosterCatalog(data.events) ? strings.promoterPickEvent : strings.promoterPickDate;
    section.appendChild(h2);
  }

  const now = Date.now();

  if (isPosterCatalog(data.events)) {
    const grid = document.createElement('ul');
    grid.className = 'asa-card-grid';
    grid.setAttribute('aria-label', `${data.org.name} — ${strings.promoterPickEvent}`);
    for (const event of data.events) {
      grid.appendChild(renderCatalogCard(event, data.org.slug, locale, now));
    }
    section.appendChild(grid);
    container.appendChild(section);
    return;
  }

  const list = document.createElement('ul');
  list.className = 'asa-date-list';
  list.setAttribute('aria-label', `${data.org.name} — ${strings.promoterPickDate}`);
  for (const event of data.events) {
    list.appendChild(renderDateRow(event, data.org.slug, locale, now, options));
  }
  section.appendChild(list);
  container.appendChild(section);

  // A buyer returning from the payment page: put their card on screen, so
  // the order's outcome is the first thing they see rather than a list
  // that behaves as if nothing happened. Every card is open already —
  // only the scroll is left to do.
  if (options.openEventID) {
    const panel = list.querySelector(`#asa-panel-${cssEscape(options.openEventID)}`);
    const card = panel?.closest('.asa-date-item');
    if (card instanceof HTMLElement) {
      requestAnimationFrame(() => {
        card.scrollIntoView({ behavior: 'smooth', block: 'center' });
      });
    }
  }
}

/** Escapes a value for use inside an attribute selector. Event ids are
 * UUIDs today, but a selector built from data must never be able to break
 * out of it. */
function cssEscape(value: string): string {
  const api = (window as unknown as { CSS?: { escape?: (s: string) => string } }).CSS;
  return api?.escape ? api.escape(value) : value.replace(/["\\]/g, '\\$&');
}

/** Sets document-level chrome: <html lang/dir>, <title>, meta description,
 * and the footer copyright line. Called once locale is known (even before
 * the event resolves) and again once event or org data is available. */
export function applyDocumentChrome(
  locale: PageLocale,
  content?: { title: string; description?: string | null; descriptionPlain?: string | null } | null,
): void {
  document.documentElement.lang = locale;
  document.documentElement.dir = isRtlLocale(locale) ? 'rtl' : 'ltr';

  if (content) {
    document.title = `${content.title} — Arena Sold Out`;
    // descriptionPlain is already plain text (the server's description_text);
    // description is the old marked-up text and goes through plainText.
    const metaText = content.descriptionPlain ? content.descriptionPlain : content.description ? plainText(content.description) : '';
    if (metaText) {
      let metaEl = document.querySelector('meta[name="description"]');
      if (!metaEl) {
        metaEl = document.createElement('meta');
        metaEl.setAttribute('name', 'description');
        document.head.appendChild(metaEl);
      }
      metaEl.setAttribute('content', metaText);
    }
  }

  renderFooterLinks(locale);
  renderLanguageSwitcher(locale);

  const cookieNote = document.getElementById('asa-footer-cookie-note');
  if (cookieNote) cookieNote.textContent = t(locale).footerCookieNote;

  // English in every language.
  const footerText = document.getElementById('asa-footer-text');
  if (footerText) {
    const home = document.createElement('a');
    home.href = siteHome(locale);
    home.target = '_blank';
    home.rel = 'noopener';
    home.textContent = 'ArenaSoldOut.com';
    footerText.replaceChildren(`© 2019–${new Date().getFullYear()} · Ticket processing: `, home, ' · ABH TEAM OÜ · EU');
  }
}

/** arenasoldout.com has its own ru and es versions; every other page
 * language gets the unprefixed one. */
function siteHome(locale: PageLocale): string {
  return `https://arenasoldout.com${locale === 'ru' || locale === 'es' ? `/${locale}` : ''}`;
}

/** The legal and help pages live on arenasoldout.com. */
function renderFooterLinks(locale: PageLocale): void {
  const nav = document.getElementById('asa-footer-links');
  if (!nav) return;
  const s = t(locale);
  const base = siteHome(locale);
  const links: Array<[string, string]> = [
    [s.footerTerms, '/legal/terms'],
    [s.footerPrivacy, '/legal/privacy'],
    [s.footerDataDeletion, '/legal/data-deletion'],
    [s.footerSecurity, '/security'],
    [s.footerHelp, '/help/tickets'],
  ];
  // Only these five are replaced: "My tickets" stays before them, the contact
  // and cookie buttons after them.
  nav.querySelectorAll('.asa-footer__legal').forEach((el) => el.remove());
  const after = nav.querySelector('#asa-footer-contact, #asa-footer-cookies');
  for (const [label, path] of links) {
    const a = document.createElement('a');
    a.className = 'asa-footer__legal';
    a.href = base + path;
    a.target = '_blank';
    a.rel = 'noopener';
    a.textContent = label;
    nav.insertBefore(a, after);
  }
}
