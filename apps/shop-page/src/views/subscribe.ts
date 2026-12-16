/**
 * subscribe.ts - the plan page /subscribe/<plan_slug> (spec 73 §8.1): box size,
 * goods, the monthly total, the buyer, the address in a country of the plan,
 * "I am N or older", and ONE consent tick with the amount and the day of the
 * month in it. "Subscribe and pay" sends the form with an Idempotency-Key made
 * once per filled form, so a repeat (a lost answer, a double click) answers the
 * same subscription and its payment page, never a second one.
 *
 * Rendering is pure (the tests drive it); mountSubscribe wires the page's own
 * events onto its container, which a redraw replaces.
 */
import { ApiError, subscribe, type SubPlan, type SubscribeRequest } from '../lib/api';
import { captchaToken, mountCaptcha } from '../lib/captcha';
import { esc } from '../lib/html';
import { SUB, subErrorText } from '../lib/i18n';
import { formatMoney } from '../lib/money';
import { href } from '../lib/route';

/** Units chosen per variant id. */
export type BoxChoice = Record<string, number>;

export function chosenCount(choice: BoxChoice): number {
  return Object.values(choice).reduce((n, q) => n + (Number.isFinite(q) && q > 0 ? Math.floor(q) : 0), 0);
}

/** The monthly total of a choice: the regular prices plus the plan's delivery fee. */
export function choiceTotal(plan: SubPlan, choice: BoxChoice): number {
  let sum = plan.shipping_fee_minor;
  for (const v of plan.variants) {
    const q = choice[v.variant_id] ?? 0;
    if (q > 0) sum += v.price_minor * Math.floor(q);
  }
  return sum;
}

/** The day of the month the charge runs on, as the server picks it: today in the plan's zone, at most 28. */
export function anchorDay(now: Date, timeZone: string): number {
  let day = now.getUTCDate();
  try {
    day = Number(new Intl.DateTimeFormat('en-GB', { timeZone, day: 'numeric' }).format(now));
  } catch {
    /* an unknown zone: UTC */
  }
  return Math.min(Number.isFinite(day) && day > 0 ? day : 1, 28);
}

/** Whether the choice fills the box exactly with goods of the plan. */
export function choiceComplete(plan: SubPlan, size: number, choice: BoxChoice): boolean {
  if (!plan.box_sizes.includes(size)) return false;
  const known = new Set(plan.variants.map((v) => v.variant_id));
  if (Object.entries(choice).some(([id, q]) => q > 0 && !known.has(id))) return false;
  return chosenCount(choice) === size;
}

export interface SubscribeViewState {
  size: number;
  choice: BoxChoice;
  error?: string;
  notice?: string;
  submitting?: boolean;
  /** The form's Idempotency-Key when sessionStorage is unavailable. */
  key?: string;
}

export function initialSubscribeState(plan: SubPlan): SubscribeViewState {
  return { size: plan.box_sizes[0] ?? 0, choice: {} };
}

function field(name: string, label: string, type = 'text', required = true, autocomplete = ''): string {
  return `<div class="field"><input class="field__input" id="sub-${name}" name="${name}" type="${type}" placeholder="${esc(label)}"${
    required ? ' required' : ''
  }${autocomplete ? ` autocomplete="${autocomplete}"` : ''}><label class="field__label" for="sub-${name}">${esc(label)}</label></div>`;
}

export function subscribeView(plan: SubPlan, st: SubscribeViewState, now = new Date()): string {
  const money = (m: number) => formatMoney(m, plan.currency);
  const total = choiceTotal(plan, st.choice);
  const day = anchorDay(now, plan.timezone);
  const sizes = plan.box_sizes
    .map(
      (n) =>
        `<label class="sub-size"><input type="radio" name="box_size" value="${n}"${n === st.size ? ' checked' : ''}> ${esc(SUB.boxSizeOption(n))}</label>`,
    )
    .join(' ');
  const goods = plan.variants
    .map((v) => {
      const name = v.variant_title ? `${v.product_title} — ${v.variant_title}` : v.product_title;
      const q = st.choice[v.variant_id] ?? 0;
      return `<li class="sub-good${v.available ? '' : ' sub-good--sold-out'}">
  ${v.image_url ? `<img src="${esc(v.image_url)}" alt="" width="64" height="64" loading="lazy">` : ''}
  <span class="sub-good__name">${esc(name)}</span>
  <span class="sub-good__price">${esc(money(v.price_minor))}</span>
  <input class="quantity__input" type="number" min="0" max="${st.size}" step="1" value="${q}" data-sub-variant="${esc(v.variant_id)}"${
    v.available ? '' : ' disabled'
  } aria-label="${esc(name)}">
</li>`;
    })
    .join('');
  const countries = plan.ship_countries
    .map((c) => `<option value="${esc(c)}">${esc(c)}</option>`)
    .join('');
  const age = plan.min_age
    ? `<label class="sub-check"><input type="checkbox" name="age" value="${plan.min_age}" required> ${esc(SUB.age(plan.min_age))}</label>`
    : '';
  const gift = plan.gift ? `<p class="sub-gift">${esc(SUB.gift)}: ${esc(plan.gift.product_title)}</p>` : '';
  return `<div class="page-width page-width--narrow sub-page" id="subscribe-app" data-plan="${esc(plan.slug)}">
  <h1 class="main-page-title page-title h0">${esc(plan.title)}</h1>
  ${plan.description ? `<div class="rte"><p>${esc(plan.description)}</p></div>` : ''}
  ${gift}
  <form id="subscribe-form" novalidate>
    <fieldset><legend>${esc(SUB.boxSize)}</legend>${sizes}</fieldset>
    <fieldset><legend>${esc(SUB.chooseGoods)}</legend>
      <p class="sub-count" data-sub-count>${esc(SUB.chosen(chosenCount(st.choice), st.size))}</p>
      <ul class="list-unstyled sub-goods">${goods}</ul>
    </fieldset>
    <p class="sub-total">${esc(SUB.shipping)}: ${esc(money(plan.shipping_fee_minor))}<br><strong>${esc(SUB.perMonth)}: <span data-sub-total>${esc(
      money(total),
    )}</span></strong></p>
    <fieldset><legend>${esc(SUB.buyer)}</legend>
      ${field('buyer_name', 'Имя', 'text', true, 'name')}
      ${field('buyer_email', 'Адрес электронной почты', 'email', true, 'email')}
      ${field('buyer_phone', 'Номер телефона', 'tel', false, 'tel')}
    </fieldset>
    <fieldset><legend>${esc(SUB.address)}</legend>
      ${field('ship_name', SUB.addressName, 'text', false)}
      ${field('line1', SUB.addressLine1, 'text', true, 'address-line1')}
      ${field('line2', SUB.addressLine2, 'text', false, 'address-line2')}
      ${field('city', SUB.addressCity, 'text', true, 'address-level2')}
      ${field('postal', SUB.addressPostal, 'text', true, 'postal-code')}
      <div class="field"><select class="field__input" id="sub-country" name="country">${countries}</select><label class="field__label" for="sub-country">${esc(
        SUB.addressCountry,
      )}</label></div>
    </fieldset>
    ${age}
    <details class="sub-terms"><summary>${esc(SUB.terms)}</summary><div class="rte">${esc(plan.terms_text).replace(/\n/g, '<br>')}</div></details>
    <label class="sub-check"><input type="checkbox" name="consent" required> <span data-sub-consent>${esc(SUB.consent(day, money(total)))}</span></label>
    ${plan.captcha_site_key ? `<div id="subscribe-captcha" data-sitekey="${esc(plan.captcha_site_key)}"></div>` : ''}
    <p class="form__message" role="alert" data-sub-error${st.error ? '' : ' hidden'}>${esc(st.error ?? '')}</p>
    <p class="form-status" role="status" data-sub-notice${st.notice ? '' : ' hidden'}>${esc(st.notice ?? '')}</p>
    <button type="submit" class="button button--primary"${st.submitting ? ' disabled' : ''}>${esc(st.submitting ? SUB.submitting : SUB.submit)}</button>
  </form>
</div>`;
}

/** The request of a filled form (pure; the caller adds the captcha). */
export function subscribeRequest(plan: SubPlan, st: SubscribeViewState, form: Record<string, string>, opts: { locale: string; returnUrl: string; now?: Date }): SubscribeRequest {
  const items = Object.entries(st.choice)
    .filter(([, q]) => q > 0)
    .map(([variant_id, qty]) => ({ variant_id, qty: Math.floor(qty) }));
  return {
    plan_slug: plan.slug,
    box_size: st.size,
    items,
    buyer_name: (form.buyer_name ?? '').trim(),
    buyer_email: (form.buyer_email ?? '').trim(),
    ...(form.buyer_phone?.trim() ? { buyer_phone: form.buyer_phone.trim() } : {}),
    address: {
      ...(form.ship_name?.trim() ? { name: form.ship_name.trim() } : {}),
      line1: (form.line1 ?? '').trim(),
      ...(form.line2?.trim() ? { line2: form.line2.trim() } : {}),
      city: (form.city ?? '').trim(),
      postal: (form.postal ?? '').trim(),
      country: (form.country ?? '').trim(),
    },
    locale: opts.locale,
    ...(plan.min_age ? { age_confirmed_min: form.age ? plan.min_age : 0 } : {}),
    consent: form.consent === 'on' || form.consent === 'true',
    terms_version: plan.terms_version,
    expected_total: choiceTotal(plan, st.choice),
    return_url: opts.returnUrl,
  };
}

/** A fresh key for one filled form. */
export function newIdempotencyKey(): string {
  const c = globalThis.crypto as Crypto | undefined;
  if (c?.randomUUID) return 'sub-' + c.randomUUID();
  return 'sub-' + Date.now().toString(36) + '-' + Math.random().toString(36).slice(2, 12);
}

export interface SubscribeDeps {
  org: string;
  base: string;
  plan: SubPlan;
  locale: string;
  state: SubscribeViewState;
  /** Opens the payment page (window.location in the app). */
  go: (url: string) => void;
}

/** Wires the plan page's own events onto its container. */
export function mountSubscribe(el: HTMLElement, d: SubscribeDeps): void {
  const st = d.state;
  // The key lives as long as the filled form: a retry after a lost answer reuses it.
  const keyName = `arena_sub_form:${d.org}:${d.plan.slug}`;
  const key = (): string => {
    try {
      const k = sessionStorage.getItem(keyName);
      if (k) return k;
      const fresh = newIdempotencyKey();
      sessionStorage.setItem(keyName, fresh);
      return fresh;
    } catch {
      return (st.key ??= newIdempotencyKey());
    }
  };
  const changed = (): void => {
    try {
      sessionStorage.removeItem(keyName);
    } catch {
      /* none */
    }
  };
  const host = el.querySelector<HTMLElement>('#subscribe-captcha');
  if (host?.dataset.sitekey) void mountCaptcha(host, host.dataset.sitekey);

  // Messages and the button change in place: a redraw would wipe what the buyer typed.
  const say = (error?: string, notice?: string): void => {
    st.error = error;
    st.notice = notice;
    const e = el.querySelector<HTMLElement>('[data-sub-error]');
    const n = el.querySelector<HTMLElement>('[data-sub-notice]');
    if (e) {
      e.textContent = error ?? '';
      e.hidden = !error;
    }
    if (n) {
      n.textContent = notice ?? '';
      n.hidden = !notice;
    }
  };
  const busy = (on: boolean): void => {
    st.submitting = on;
    const b = el.querySelector<HTMLButtonElement>('#subscribe-form button[type="submit"]');
    if (b) {
      b.disabled = on;
      b.textContent = on ? SUB.submitting : SUB.submit;
    }
  };

  const refreshTotals = (): void => {
    const money = (m: number) => formatMoney(m, d.plan.currency);
    const total = choiceTotal(d.plan, st.choice);
    const t = el.querySelector('[data-sub-total]');
    if (t) t.textContent = money(total);
    const c = el.querySelector('[data-sub-count]');
    if (c) c.textContent = SUB.chosen(chosenCount(st.choice), st.size);
    const consent = el.querySelector('[data-sub-consent]');
    if (consent) consent.textContent = SUB.consent(anchorDay(new Date(), d.plan.timezone), money(total));
  };

  el.addEventListener('input', (e) => {
    const t = e.target as HTMLInputElement;
    if (t.dataset.subVariant) {
      st.choice[t.dataset.subVariant] = Math.max(0, parseInt(t.value, 10) || 0);
      changed();
      refreshTotals();
    } else if (t.name === 'box_size') {
      st.size = parseInt(t.value, 10) || st.size;
      changed();
      refreshTotals();
    } else if (t.form?.id === 'subscribe-form') {
      changed();
    }
  });
  el.addEventListener('change', (e) => {
    const t = e.target as HTMLInputElement;
    if (t.name === 'box_size') {
      st.size = parseInt(t.value, 10) || st.size;
      changed();
      refreshTotals();
    }
  });
  el.addEventListener('submit', (e) => {
    const form = e.target as HTMLFormElement;
    if (form.id !== 'subscribe-form') return;
    e.preventDefault();
    e.stopPropagation();
    if (st.submitting) return;
    if (!choiceComplete(d.plan, st.size, st.choice)) {
      say(SUB.boxIncomplete);
      return;
    }
    const values: Record<string, string> = {};
    new FormData(form).forEach((v, k) => {
      values[k] = String(v);
    });
    const returnUrl = location.origin + href(d.base, '/subscribe/' + d.plan.slug);
    const body = subscribeRequest(d.plan, st, values, { locale: d.locale, returnUrl });
    const token = captchaToken(form);
    if (token) body.captcha_token = token;
    busy(true);
    say();
    void subscribe(d.org, key(), body)
      .then((r) => {
        if (r.payment_url) {
          changed();
          d.go(r.payment_url);
          return;
        }
        busy(false);
        say(undefined, r.status === 'pending_payment' ? SUB.pagePreparing : SUB.started);
      })
      .catch((err: unknown) => {
        const code = err instanceof ApiError ? err.code : '';
        if (code === 'shop_subscription.idempotency_key_reused') changed();
        busy(false);
        say(subErrorText(code) || SUB.failed);
      });
  });
}
