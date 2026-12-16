/**
 * subscription.ts - "my subscription" at /subscription (spec 73 §8.2).
 *
 * The page proves who it is for in one of three ways (lib/api.ts SubAccess):
 *   - the letter link: the letter points at /subscription#s=..&e=..&m=..; the
 *     fragment is kept in memory only, never in browser storage (the link does not
 *     expire), and taken out of the address bar. A reload forgets it. It may look,
 *     skip a month and cancel;
 *   - the same link with the 6-digit code the page asks to be e-mailed: also the
 *     box, the address, a new card, resume, pay now and revoking the links;
 *   - a session from the e-mail sign-in: the sign-in letter points at
 *     /subscription?login=<token>; the token is exchanged once for a 4-hour
 *     session kept for the tab.
 *
 * Rendering is pure (subscriptionView); mountSubscription loads the data and
 * wires the page's own events onto its container.
 */
import {
  ApiError,
  addSubscriptionCard,
  cancelSubscription,
  deleteOldSubscriptionCard,
  getMySubscription,
  openSubscriptionSession,
  paySubscriptionNow,
  putSubscriptionAddress,
  putSubscriptionItems,
  requestSubscriptionCode,
  requestSubscriptionLogin,
  resumeSubscription,
  revokeSubscriptionLinks,
  skipCycle,
  type MySubscription,
  type SubAccess,
  type SubBox,
  type SubCycle,
} from '../lib/api';
import { esc } from '../lib/html';
import { SUB, subErrorText } from '../lib/i18n';
import { formatMoney } from '../lib/money';
import { href } from '../lib/route';
import { anchorDay, choiceTotal, chosenCount, type BoxChoice } from './subscribe';

// ---- access ----------------------------------------------------------------------

const SESSION_KEY = 'arena_sub_session:';
/** The letter link of each shop, for as long as the page lives. */
const links = new Map<string, string>();

/** The letter link of a fragment ("#s=..&e=..&m=.."), or null. */
export function linkFromHash(hash: string): string | null {
  const raw = hash.replace(/^#/, '');
  if (!raw) return null;
  const q = new URLSearchParams(raw);
  return q.get('s') && q.get('e') && q.get('m') ? raw : null;
}

function store(key: string, value: string | null): void {
  try {
    if (value === null) sessionStorage.removeItem(key);
    else sessionStorage.setItem(key, value);
  } catch {
    /* this page only */
  }
}

function stored(key: string): string | null {
  try {
    return sessionStorage.getItem(key);
  } catch {
    return null;
  }
}

/**
 * What the address proves: a fragment link replaces the remembered one (and is removed
 * from the address bar), `?login=` is returned for the exchange.
 */
export function takeAccess(org: string, loc: { hash: string; search: string }): { access: SubAccess; login: string | null; fromLink: boolean } {
  const link = linkFromHash(loc.hash);
  if (link) links.set(org, link);
  const login = new URLSearchParams(loc.search).get('login');
  const access: SubAccess = {};
  const session = stored(SESSION_KEY + org);
  const keptLink = links.get(org);
  if (link) access.link = link;
  else if (session) access.session = session;
  else if (keptLink) access.link = keptLink;
  return { access, login, fromLink: !!link };
}

// ---- view ------------------------------------------------------------------------

export type Editing = 'box' | 'address' | 'resume' | null;

export interface SubscriptionViewState {
  phase: 'loading' | 'login' | 'page';
  sub?: MySubscription;
  error?: string;
  notice?: string;
  editing?: Editing;
  codeSent?: boolean;
  busy?: boolean;
  /** The page's language for dates ('ru' when the page names none). */
  locale?: string;
}

/** A date in the page's language and the plan's zone. */
export const fmtDate = (iso: string | null | undefined, tz?: string, locale = 'ru'): string => {
  if (!iso) return '';
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return '';
  try {
    return new Intl.DateTimeFormat(locale || 'ru', { day: 'numeric', month: 'long', year: 'numeric', ...(tz ? { timeZone: tz } : {}) }).format(d);
  } catch {
    return d.toISOString().slice(0, 10);
  }
};

function boxLines(items: SubBox['items'], currency: string): string {
  return `<ul class="list-unstyled sub-box">${items
    .map(
      (i) =>
        `<li>${esc(i.title)}${i.variant_title ? ` — ${esc(i.variant_title)}` : ''} × ${i.qty} <span class="sub-box__price">${esc(
          formatMoney(i.unit_price_minor * i.qty, currency),
        )}</span></li>`,
    )
    .join('')}</ul>`;
}

/** A receipt link is shown only for an https address. */
export function safeReceiptUrl(raw: string | null | undefined): string {
  try {
    const u = new URL(raw ?? '');
    return u.protocol === 'https:' && u.hostname ? u.href : '';
  } catch {
    return '';
  }
}

function cycleLine(c: SubCycle, sub: MySubscription, locale?: string): string {
  const amount = c.amount_minor != null ? formatMoney(c.amount_minor, sub.currency) : '';
  const receiptUrl = safeReceiptUrl(c.receipt_url);
  const receipt =
    c.receipt_status === 'available' && receiptUrl
      ? ` · <a href="${esc(receiptUrl)}" target="_blank" rel="noopener noreferrer">${esc(SUB.receipt)}</a>`
      : c.receipt_status === 'pending'
        ? ` · ${esc(SUB.receiptPending)}`
        : '';
  return `<li class="sub-history__item" data-cycle="${esc(c.id)}">${esc(fmtDate(c.charge_at, sub.plan.timezone, locale))} · ${esc(c.state)}${
    amount ? ` · ${esc(amount)}` : ''
  }${c.fulfillment_step ? ` · ${esc(c.fulfillment_step)}` : ''}${receipt}</li>`;
}

function codeBlock(st: SubscriptionViewState): string {
  return `<div class="sub-code">
  <h2 class="h4">${esc(SUB.codeTitle)}</h2>
  <p>${esc(SUB.codeText)}</p>
  <button type="button" class="button button--secondary" data-sub-action="code-send">${esc(SUB.codeSend)}</button>
  ${st.codeSent ? `<p role="status">${esc(SUB.codeSent)}</p>` : ''}
  <form id="sub-code-form" class="sub-inline-form">
    <div class="field"><input class="field__input" id="sub-code" name="code" inputmode="numeric" autocomplete="one-time-code" maxlength="6" pattern="[0-9]{6}" placeholder="${esc(
      SUB.codeLabel,
    )}" required><label class="field__label" for="sub-code">${esc(SUB.codeLabel)}</label></div>
    <button type="submit" class="button">${esc(SUB.codeUse)}</button>
  </form>
</div>`;
}

function boxForm(sub: MySubscription): string {
  const box = sub.next_box ?? sub.current_box;
  const qty = new Map((box?.items ?? []).map((i) => [i.variant_id, i.qty]));
  const size = box?.box_size ?? sub.plan.box_sizes[0] ?? 0;
  return `<form id="sub-box-form" class="sub-edit">
  <fieldset><legend>${esc(SUB.boxSize)}</legend>${sub.plan.box_sizes
    .map((n) => `<label><input type="radio" name="box_size" value="${n}"${n === size ? ' checked' : ''}> ${esc(SUB.boxSizeOption(n))}</label>`)
    .join(' ')}</fieldset>
  <ul class="list-unstyled sub-goods">${sub.plan.variants
    .map(
      (v) =>
        `<li><span>${esc(v.variant_title ? `${v.product_title} — ${v.variant_title}` : v.product_title)}</span> <span>${esc(
          formatMoney(v.price_minor, sub.currency),
        )}</span> <input class="quantity__input" type="number" min="0" step="1" name="qty:${esc(v.variant_id)}" value="${qty.get(v.variant_id) ?? 0}"></li>`,
    )
    .join('')}</ul>
  <label class="sub-check"><input type="checkbox" name="consent"> ${esc(SUB.consentNewTotal)}</label>
  <button type="submit" class="button">${esc(SUB.save)}</button>
</form>`;
}

function addressForm(sub: MySubscription): string {
  const a = sub.next_address ?? sub.address;
  const f = (name: string, label: string, value = '', required = true) =>
    `<div class="field"><input class="field__input" id="sub-a-${name}" name="${name}" value="${esc(value)}" placeholder="${esc(label)}"${
      required ? ' required' : ''
    }><label class="field__label" for="sub-a-${name}">${esc(label)}</label></div>`;
  return `<form id="sub-address-form" class="sub-edit">
  ${f('name', SUB.addressName, a?.name ?? '', false)}
  ${f('line1', SUB.addressLine1, a?.line1 ?? '')}
  ${f('line2', SUB.addressLine2, a?.line2 ?? '', false)}
  ${f('city', SUB.addressCity, a?.city ?? '')}
  ${f('postal', SUB.addressPostal, a?.postal ?? '')}
  <div class="field"><select class="field__input" id="sub-a-country" name="country">${sub.plan.ship_countries
    .map((c) => `<option value="${esc(c)}"${c === a?.country ? ' selected' : ''}>${esc(c)}</option>`)
    .join('')}</select><label class="field__label" for="sub-a-country">${esc(SUB.addressCountry)}</label></div>
  <button type="submit" class="button">${esc(SUB.save)}</button>
</form>`;
}

function resumeForm(sub: MySubscription): string {
  const box = sub.next_box ?? sub.current_box;
  const total = box ? formatMoney(box.total_minor, sub.currency) : '';
  const day = anchorDay(new Date(), sub.plan.timezone);
  const choices: [string, string][] = [
    ...(sub.card ? ([['saved_card', SUB.paySavedCard]] as [string, string][]) : []),
    ['new_card', SUB.payNewCard],
    ['link', SUB.payLink],
  ];
  return `<form id="sub-resume-form" class="sub-edit">
  <fieldset><legend>${esc(SUB.payment)}</legend>${choices
    .map(([v, l], i) => `<label><input type="radio" name="payment" value="${v}"${i === 0 ? ' checked' : ''}> ${esc(l)}</label>`)
    .join(' ')}</fieldset>
  ${sub.plan.min_age ? `<label class="sub-check"><input type="checkbox" name="age" required> ${esc(SUB.age(sub.plan.min_age))}</label>` : ''}
  <details class="sub-terms"><summary>${esc(SUB.terms)}</summary><div class="rte">${esc(sub.plan.terms_text).replace(/\n/g, '<br>')}</div></details>
  <label class="sub-check"><input type="checkbox" name="consent" required> ${esc(SUB.consent(day, total))}</label>
  <button type="submit" class="button button--primary">${esc(SUB.resume)}</button>
</form>`;
}

export function loginView(st: SubscriptionViewState): string {
  return `<div class="page-width page-width--narrow sub-page">
  <h1 class="main-page-title page-title h0">${esc(SUB.loginTitle)}</h1>
  <p>${esc(SUB.loginText)}</p>
  <form id="sub-login-form" class="sub-inline-form">
    <div class="field"><input class="field__input" id="sub-login-email" name="email" type="email" autocomplete="email" required placeholder="email"><label class="field__label" for="sub-login-email">${esc(
      'Адрес электронной почты',
    )}</label></div>
    <button type="submit" class="button button--primary"${st.busy ? ' disabled' : ''}>${esc(SUB.loginSend)}</button>
  </form>
  ${st.error ? `<p class="form__message" role="alert">${esc(st.error)}</p>` : ''}
  ${st.notice ? `<p class="form-status" role="status">${esc(st.notice)}</p>` : ''}
</div>`;
}

export function subscriptionView(st: SubscriptionViewState): string {
  if (st.phase === 'loading') return `<div class="page-width sub-page"><p>${esc(SUB.myTitle)}…</p></div>`;
  if (st.phase === 'login' || !st.sub) return loginView(st);
  const sub = st.sub;
  const tz = sub.plan.timezone;
  const running = sub.status === 'active' || sub.status === 'past_due';
  const stopped = sub.status === 'paused' || sub.status === 'cancelled';
  const full = sub.full_access;
  const btn = (action: string, label: string, extra = '', cls = 'button button--secondary') =>
    `<button type="button" class="${cls}" data-sub-action="${action}"${extra}${st.busy ? ' disabled' : ''}>${esc(label)}</button>`;
  const next = sub.next_cycle;
  const box = sub.current_box;
  const parts: string[] = [];
  parts.push(`<h1 class="main-page-title page-title h0">${esc(SUB.myTitle)}</h1>
  <p class="sub-head">${esc(SUB.number(sub.number))} · ${esc(sub.plan.title)} · <strong>${esc(SUB.status[sub.status] ?? sub.status)}</strong></p>`);
  if (st.error) parts.push(`<p class="form__message" role="alert">${esc(st.error)}</p>`);
  if (st.notice) parts.push(`<p class="form-status" role="status">${esc(st.notice)}</p>`);
  if (next) {
    parts.push(`<section class="sub-next"><h2 class="h4">${esc(SUB.nextCycle)}</h2>
  <p>${esc(SUB.chargeOn(fmtDate(next.charge_at, tz, st.locale)))}${next.amount_minor != null ? ` · ${esc(formatMoney(next.amount_minor, sub.currency))}` : ''} · ${esc(next.state)}</p>
  ${next.items ? boxLines(next.items, sub.currency) : ''}
  ${next.can_skip ? btn('skip', SUB.skip, ` data-cycle="${esc(next.id)}"`) : ''}
  ${next.can_unskip ? btn('unskip', SUB.unskip, ` data-cycle="${esc(next.id)}"`) : ''}
  <p class="sub-note">${esc(SUB.skipsLeft(sub.skips_left))}</p></section>`);
  }
  if (box) {
    parts.push(`<section><h2 class="h4">${esc(SUB.box)}</h2>${boxLines(box.items, sub.currency)}<p>${esc(SUB.perMonth)}: ${esc(
      formatMoney(box.total_minor, sub.currency),
    )}</p>${sub.next_box ? `<p class="sub-note">${esc(SUB.nextBox(sub.next_box.from_cycle_no))}: ${esc(formatMoney(sub.next_box.total_minor, sub.currency))}</p>` : ''}</section>`);
  }
  if (sub.address) {
    const a = sub.address;
    parts.push(`<section><h2 class="h4">${esc(SUB.address)}</h2><p>${esc([a.name, a.line1, a.line2, a.city, a.postal, a.country].filter(Boolean).join(', '))}</p>${
      sub.next_address ? `<p class="sub-note">${esc(SUB.nextAddress(sub.next_address.from_cycle_no))}</p>` : ''
    }</section>`);
  }
  parts.push(`<section><h2 class="h4">${esc(SUB.card)}</h2><p>${
    sub.payment_mode === 'link' || !sub.card ? esc(SUB.byLink) : esc(`${sub.card.brand} ${sub.card.mask}`)
  }</p>${sub.pending_card ? `<p class="sub-note">${esc(SUB.pendingCard)}: ${esc(`${sub.pending_card.brand} ${sub.pending_card.mask}`)}</p>` : ''}</section>`);

  const actions: string[] = [];
  if (full) {
    if (running || sub.status === 'pending_payment') actions.push(btn('edit-box', SUB.changeBox), btn('edit-address', SUB.changeAddress));
    if (running || sub.status === 'paused') actions.push(btn('new-card', SUB.newCard));
    if (sub.pending_card && sub.card) actions.push(btn('remove-old-card', SUB.removeOldCard));
    if (stopped) actions.push(btn('edit-resume', SUB.resume, '', 'button button--primary'));
    if (sub.status === 'past_due' || (next && (next.state === 'dunning' || next.state === 'link_open'))) actions.push(btn('pay-now', SUB.payNow));
    actions.push(btn('revoke-links', SUB.revokeLinks));
  }
  if (running) actions.push(btn('cancel', SUB.cancel));
  parts.push(`<div class="sub-actions">${actions.join(' ')}</div>`);
  if (!full && (running || stopped || sub.status === 'pending_payment')) parts.push(codeBlock(st));
  if (full && st.editing === 'box') parts.push(boxForm(sub));
  if (full && st.editing === 'address') parts.push(addressForm(sub));
  if (full && st.editing === 'resume') parts.push(resumeForm(sub));
  if (sub.history.length) {
    parts.push(`<section><h2 class="h4">${esc(SUB.history)}</h2><ul class="list-unstyled sub-history">${sub.history.map((c) => cycleLine(c, sub, st.locale)).join('')}</ul></section>`);
  }
  if (sub.other_subscriptions.length) {
    parts.push(`<section><h2 class="h4">${esc(SUB.other)}</h2><ul class="list-unstyled">${sub.other_subscriptions
      .map((o) => `<li><button type="button" class="link" data-sub-action="open" data-id="${esc(o.id)}">${esc(SUB.number(o.number))} · ${esc(o.plan_title)}</button></li>`)
      .join('')}</ul></section>`);
  }
  parts.push(`<p class="sub-organizer">${esc(SUB.organizer)}: ${esc(sub.organizer_name)}${
    sub.organizer_email ? ` · <a href="mailto:${esc(sub.organizer_email)}">${esc(sub.organizer_email)}</a>` : ''
  }${sub.organizer_phone ? ` · ${esc(sub.organizer_phone)}` : ''}</p>`);
  return `<div class="page-width page-width--narrow sub-page">${parts.join('\n')}</div>`;
}

/** The box form's choice (qty:<variant_id> fields). */
export function readBoxForm(form: FormData): { size: number; choice: BoxChoice; consent: boolean } {
  const choice: BoxChoice = {};
  let size = 0;
  let consent = false;
  form.forEach((v, k) => {
    if (k === 'box_size') size = parseInt(String(v), 10) || 0;
    else if (k === 'consent') consent = true;
    else if (k.startsWith('qty:')) {
      const q = parseInt(String(v), 10) || 0;
      if (q > 0) choice[k.slice(4)] = q;
    }
  });
  return { size, choice, consent };
}

/** The message for a failed action ("" leaves the generic one to the caller). */
export function errorMessage(e: unknown): string {
  const code = e instanceof ApiError ? e.code : '';
  return subErrorText(code) || SUB.failed;
}

// ---- controller ------------------------------------------------------------------

export interface SubscriptionDeps {
  org: string;
  base: string;
  locale: string;
  /** Opens a provider page (window.location in the app). */
  go: (url: string) => void;
  /** Asks the buyer to confirm (window.confirm in the app). */
  confirm: (text: string) => boolean;
  loc: { hash: string; search: string };
  /** Replaces the address without the fragment or the login token. */
  cleanUrl: (path: string) => void;
}

/** Loads "my subscription" into el and wires its events. */
export function mountSubscription(el: HTMLElement, d: SubscriptionDeps): Promise<void> {
  const taken = takeAccess(d.org, d.loc);
  const access: SubAccess = taken.access;
  const st: SubscriptionViewState = { phase: 'loading', locale: d.locale };
  const paint = (): void => {
    el.innerHTML = subscriptionView(st);
  };
  const back = (): string => location.origin + href(d.base, '/subscription');
  if (taken.fromLink || taken.login) d.cleanUrl(href(d.base, '/subscription'));

  const load = async (): Promise<void> => {
    if (!access.link && !access.session) {
      st.phase = 'login';
      paint();
      return;
    }
    try {
      st.sub = await getMySubscription(access);
      st.phase = 'page';
    } catch (e) {
      const code = e instanceof ApiError ? e.code : '';
      if (code === 'shop_subscription.unauthorized' || code === 'shop_subscription.link_revoked') {
        // A dead proof is forgotten; the buyer signs in again.
        if (access.session) store(SESSION_KEY + d.org, null);
        else links.delete(d.org);
        delete access.session;
        delete access.link;
        st.phase = 'login';
        st.error = code === 'shop_subscription.link_revoked' ? SUB.linkRevoked : SUB.noAccess;
      } else {
        st.phase = st.sub ? 'page' : 'login';
        st.error = errorMessage(e);
      }
    }
    paint();
  };

  const run = async (fn: () => Promise<MySubscription | void>, notice?: string): Promise<void> => {
    st.busy = true;
    st.error = undefined;
    st.notice = undefined;
    paint();
    try {
      const sub = await fn();
      if (sub) st.sub = sub;
      st.editing = null;
      st.notice = notice;
    } catch (e) {
      st.error = errorMessage(e);
    }
    st.busy = false;
    paint();
  };

  const pay = async (fn: () => Promise<{ subscription: MySubscription; payment_url: string }>): Promise<void> => {
    await run(async () => {
      const r = await fn();
      if (r.payment_url) d.go(r.payment_url);
      return r.subscription;
    });
  };

  el.addEventListener('click', (e) => {
    const b = (e.target as HTMLElement).closest<HTMLElement>('[data-sub-action]');
    if (!b || !st.sub) return;
    e.preventDefault();
    switch (b.dataset.subAction) {
      case 'skip':
      case 'unskip':
        void run(() => skipCycle(access, b.dataset.cycle as string, b.dataset.subAction === 'skip'));
        return;
      case 'cancel':
        if (d.confirm(SUB.cancelConfirm)) void run(() => cancelSubscription(access));
        return;
      case 'code-send':
        void run(async () => {
          await requestSubscriptionCode(access);
          st.codeSent = true;
        });
        return;
      case 'edit-box':
      case 'edit-address':
      case 'edit-resume':
        st.editing = (b.dataset.subAction ?? '').slice(5) as Editing;
        paint();
        return;
      case 'new-card':
        void pay(() => addSubscriptionCard(access, back()));
        return;
      case 'remove-old-card':
        void run(() => deleteOldSubscriptionCard(access));
        return;
      case 'pay-now':
        void pay(() => paySubscriptionNow(access, back()));
        return;
      case 'revoke-links':
        void run(async () => {
          await revokeSubscriptionLinks(access);
          // Every letter link and every session of the address died, this tab's own included.
          links.delete(d.org);
          store(SESSION_KEY + d.org, null);
          delete access.link;
          delete access.code;
          delete access.session;
          st.phase = 'login';
        }, SUB.linksRevoked);
        return;
      case 'open':
        access.subscriptionId = b.dataset.id;
        st.sub = undefined;
        st.phase = 'loading';
        paint();
        void load();
        return;
    }
  });

  el.addEventListener('submit', (e) => {
    const form = e.target as HTMLFormElement;
    e.preventDefault();
    e.stopPropagation();
    const fd = new FormData(form);
    const sub = st.sub;
    switch (form.id) {
      case 'sub-login-form': {
        const email = String(fd.get('email') ?? '').trim();
        void run(async () => {
          await requestSubscriptionLogin(d.org, email, d.locale);
        }, SUB.loginSent);
        return;
      }
      case 'sub-code-form': {
        access.code = String(fd.get('code') ?? '').trim();
        void run(() => getMySubscription(access)).then(() => {
          if (st.error) delete access.code;
        });
        return;
      }
      case 'sub-box-form': {
        if (!sub) return;
        const { size, choice, consent } = readBoxForm(fd);
        if (chosenCount(choice) !== size) {
          st.error = SUB.boxIncomplete;
          paint();
          return;
        }
        const total = choiceTotal(sub.plan, choice);
        void run(() =>
          putSubscriptionItems(access, {
            box_size: size,
            items: Object.entries(choice).map(([variant_id, qty]) => ({ variant_id, qty })),
            expected_total: total,
            version: sub.version,
            ...(consent ? { consent: true, terms_version: sub.plan.terms_version } : {}),
          }),
        );
        return;
      }
      case 'sub-address-form': {
        if (!sub) return;
        const v = (k: string) => String(fd.get(k) ?? '').trim();
        void run(() =>
          putSubscriptionAddress(
            access,
            { ...(v('name') ? { name: v('name') } : {}), line1: v('line1'), ...(v('line2') ? { line2: v('line2') } : {}), city: v('city'), postal: v('postal'), country: v('country') },
            sub.version,
          ),
        );
        return;
      }
      case 'sub-resume-form': {
        if (!sub) return;
        const box = sub.next_box ?? sub.current_box;
        void pay(() =>
          resumeSubscription(access, {
            consent: fd.get('consent') !== null,
            terms_version: sub.plan.terms_version,
            expected_total: box?.total_minor ?? 0,
            ...(sub.plan.min_age ? { age_confirmed_min: fd.get('age') !== null ? sub.plan.min_age : 0 } : {}),
            payment: String(fd.get('payment') ?? 'link'),
            version: sub.version,
            return_url: back(),
          }),
        );
        return;
      }
    }
  });

  const start = async (): Promise<void> => {
    if (taken.login) {
      try {
        const s = await openSubscriptionSession(taken.login);
        store(SESSION_KEY + d.org, s.session_token);
        access.session = s.session_token;
        delete access.link;
      } catch {
        st.error = SUB.loginFailed;
      }
    }
    paint();
    await load();
  };
  return start();
}
