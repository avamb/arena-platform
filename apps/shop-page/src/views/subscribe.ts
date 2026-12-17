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
  /** The page language: the country names are shown in it. */
  locale?: string;
  /** The postal code's own error, shown at the field. */
  postalError?: string;
}

export function initialSubscribeState(plan: SubPlan, locale = 'ru'): SubscribeViewState {
  return { size: plan.box_sizes[0] ?? 0, choice: {}, locale };
}

/** How many more units of ONE good fit in the box: the box size less what the other goods take. */
export function rowMax(st: SubscribeViewState, id: string): number {
  const own = st.choice[id] ?? 0;
  const mine = Number.isFinite(own) && own > 0 ? Math.floor(own) : 0;
  return Math.max(0, st.size - (chosenCount(st.choice) - mine));
}

export type CountState = 'less' | 'full' | 'over';

export function countState(got: number, size: number): CountState {
  return got < size ? 'less' : got === size ? 'full' : 'over';
}

/** "Выбрано 1 из 2 — добавьте ещё 1". */
export function countText(got: number, size: number): string {
  const base = SUB.chosen(got, size);
  const s = countState(got, size);
  if (s === 'less') return `${base} — ${SUB.countNeedMore(size - got)}`;
  if (s === 'over') return `${base} — ${SUB.countTooMany(got - size)}`;
  return `${base} — ${SUB.countFull}`;
}

/** The sentence for a box that is not full ("" when it is). */
export function boxProblem(got: number, size: number): string {
  if (got < size) return SUB.boxNeedMore(size - got, size);
  if (got > size) return SUB.boxTooMany(got - size, size);
  return '';
}

/** A country's name in the page's language ("IL" → "Израиль"); the code itself when the browser has no name. */
export function countryName(code: string, locale: string): string {
  try {
    const n = new Intl.DisplayNames([locale || 'ru'], { type: 'region' }).of(code.toUpperCase());
    if (n && n !== code.toUpperCase()) return n;
  } catch {
    /* an unknown language or code */
  }
  return code;
}

/** The postal code's refusal for the country, before the request ("" when it passes). */
export function postalProblem(postal: string, country: string): string {
  const p = postal.trim();
  if (!p) return SUB.postalRequired;
  if (country === 'IL') return /^\d{7}$/.test(p) ? '' : SUB.postalInvalid(country);
  return p.length >= 3 && p.length <= 12 ? '' : SUB.postalInvalid(country);
}

/** The server's refusal of an address, as a sentence and the field it belongs to. */
export function addressRefusal(err: ApiError, country: string): { field: 'postal' | 'form'; text: string } | null {
  const reason = (err.details as { reason?: string } | null | undefined)?.reason ?? '';
  const code = reason || err.code;
  if (code === 'shop.invalid_postal') return { field: 'postal', text: SUB.postalInvalid(country) };
  if (code === 'shop.postal_required') return { field: 'postal', text: SUB.postalRequired };
  if (code === 'shop.invalid_address' || err.code === 'shop_subscription.invalid_address') return { field: 'form', text: SUB.addressInvalid };
  return null;
}

/** What the plan page keeps for the page the buyer lands on after paying. */
export interface SubscribeStash {
  total_minor: number;
  currency: string;
  day: number;
  /** The next charge, a calendar date (YYYY-MM-DD) in the plan's zone. */
  next_charge: string;
  items: { title: string; qty: number }[];
}

export const stashKey = (org: string, slug: string): string => `arena_sub_last:${org}:${slug}`;

/** The same day of the next month (the anchor day is at most 28, so it exists). */
export function nextChargeDate(now: Date, timeZone: string): string {
  let ymd: string[] = [String(now.getUTCFullYear()), String(now.getUTCMonth() + 1), String(now.getUTCDate())];
  try {
    ymd = new Intl.DateTimeFormat('en-CA', { timeZone, year: 'numeric', month: '2-digit', day: '2-digit' }).format(now).split('-');
  } catch {
    /* an unknown zone: UTC */
  }
  let y = Number(ymd[0]);
  let m = Number(ymd[1]) + 1;
  if (m > 12) {
    m = 1;
    y += 1;
  }
  const d = Math.min(Number(ymd[2]), 28);
  return `${y}-${String(m).padStart(2, '0')}-${String(d).padStart(2, '0')}`;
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
  <span class="sub-qty" data-sub-qty>
    <button type="button" class="sub-qty__btn" data-sub-step="-1" aria-label="${esc(SUB.qtyLess(name))}"${
      v.available && q > 0 ? '' : ' disabled'
    }>−</button>
    <input class="sub-qty__input" type="text" inputmode="numeric" pattern="[0-9]*" autocomplete="off" maxlength="3" value="${q}" data-sub-variant="${esc(v.variant_id)}" data-max="${rowMax(st, v.variant_id)}"${
      v.available ? '' : ' disabled'
    } aria-label="${esc(name)}">
    <button type="button" class="sub-qty__btn" data-sub-step="1" aria-label="${esc(SUB.qtyMore(name))}"${
      v.available && q < rowMax(st, v.variant_id) ? '' : ' disabled'
    }>+</button>
  </span>
</li>`;
    })
    .join('');
  const countries = plan.ship_countries
    .map((c) => `<option value="${esc(c)}">${esc(countryName(c, st.locale ?? 'ru'))}</option>`)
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
      <p class="sub-count sub-count--${countState(chosenCount(st.choice), st.size)}" data-sub-count aria-live="polite">${esc(
        countText(chosenCount(st.choice), st.size),
      )}</p>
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
      <p class="sub-hint" id="sub-postal-hint" data-sub-postal-hint>${esc(SUB.postalHint(plan.ship_countries[0] ?? ''))}</p>
      <p class="sub-field-error" role="alert" data-sub-postal-error${st.postalError ? '' : ' hidden'}>${esc(st.postalError ?? '')}</p>
      <div class="field"><select class="field__input" id="sub-country" name="country">${countries}</select><label class="field__label" for="sub-country">${esc(
        SUB.addressCountry,
      )}</label></div>
    </fieldset>
    ${age}
    <details class="sub-terms"><summary>${esc(SUB.terms)}</summary><div class="rte">${esc(plan.terms_text).replace(/\n/g, '<br>')}</div></details>
    <label class="sub-check"><input type="checkbox" name="consent" required> <span data-sub-consent>${esc(SUB.consent(day, money(total)))}</span></label>
    ${plan.captcha_site_key ? `<div id="subscribe-captcha" data-sitekey="${esc(plan.captcha_site_key)}"></div>` : ''}
    <p class="form__message" role="alert" tabindex="-1" data-sub-error${st.error ? '' : ' hidden'}>${esc(st.error ?? '')}</p>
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
    const got = chosenCount(st.choice);
    const t = el.querySelector('[data-sub-total]');
    if (t) t.textContent = money(total);
    const c = el.querySelector('[data-sub-count]');
    if (c) {
      c.textContent = countText(got, st.size);
      c.className = `sub-count sub-count--${countState(got, st.size)}`;
    }
    // Each row may take only what is left of the box.
    el.querySelectorAll<HTMLInputElement>('input[data-sub-variant]').forEach((input) => {
      const id = input.dataset.subVariant as string;
      const max = rowMax(st, id);
      const q = st.choice[id] ?? 0;
      input.dataset.max = String(max);
      const row = input.closest('[data-sub-qty]');
      const minus = row?.querySelector<HTMLButtonElement>('[data-sub-step="-1"]');
      const plus = row?.querySelector<HTMLButtonElement>('[data-sub-step="1"]');
      if (minus) minus.disabled = input.disabled || q <= 0;
      if (plus) plus.disabled = input.disabled || q >= max;
    });
    const consent = el.querySelector('[data-sub-consent]');
    if (consent) consent.textContent = SUB.consent(anchorDay(new Date(), d.plan.timezone), money(total));
    // A box that became full clears the "not full" refusal.
    if (st.error && boxProblem(got, st.size) === '' && st.error === lastBoxError) say();
  };
  let lastBoxError = '';

  /** Sets a good's units, clamped to what the box has room for. */
  const setQty = (id: string, want: number): void => {
    st.choice[id] = 0;
    const n = Math.max(0, Math.min(Math.floor(want) || 0, rowMax(st, id)));
    st.choice[id] = n;
    const input = Array.from(el.querySelectorAll<HTMLInputElement>('input[data-sub-variant]')).find((i) => i.dataset.subVariant === id);
    if (input && document.activeElement !== input) input.value = String(n);
    changed();
    refreshTotals();
  };

  const showPostalError = (text?: string): void => {
    st.postalError = text;
    const e = el.querySelector<HTMLElement>('[data-sub-postal-error]');
    if (e) {
      e.textContent = text ?? '';
      e.hidden = !text;
    }
    const input = el.querySelector<HTMLInputElement>('#sub-postal');
    if (input) {
      if (text) input.setAttribute('aria-invalid', 'true');
      else input.removeAttribute('aria-invalid');
    }
  };
  const country = (): string => (el.querySelector<HTMLSelectElement>('#sub-country')?.value ?? d.plan.ship_countries[0] ?? '');
  const refreshPostalHint = (): void => {
    const h = el.querySelector('[data-sub-postal-hint]');
    if (h) h.textContent = SUB.postalHint(country());
  };
  const reveal = (node: HTMLElement | null): void => {
    if (!node) return;
    node.scrollIntoView?.({ block: 'center', behavior: 'smooth' });
    node.focus?.({ preventScroll: true });
  };

  el.addEventListener('input', (e) => {
    const t = e.target as HTMLInputElement;
    if (t.dataset.subVariant) {
      const digits = t.value.replace(/\D/g, '');
      if (digits !== t.value) t.value = digits;
      const id = t.dataset.subVariant;
      setQty(id, digits === '' ? 0 : parseInt(digits, 10));
      // A number over the room left is cut at once; an empty field stays empty while the buyer types.
      if (digits !== '' && String(st.choice[id]) !== digits) t.value = String(st.choice[id]);
    } else if (t.name === 'box_size') {
      st.size = parseInt(t.value, 10) || st.size;
      changed();
      refreshTotals();
    } else if (t.form?.id === 'subscribe-form') {
      if (t.name === 'postal' && st.postalError) showPostalError();
      changed();
    }
  });
  el.addEventListener('change', (e) => {
    const t = e.target as HTMLInputElement;
    if (t.name === 'box_size') {
      st.size = parseInt(t.value, 10) || st.size;
      changed();
      refreshTotals();
    } else if (t.name === 'country') {
      refreshPostalHint();
      showPostalError();
      changed();
    } else if (t.dataset?.subVariant) {
      t.value = String(st.choice[t.dataset.subVariant] ?? 0);
    }
  });
  el.addEventListener('click', (e) => {
    const b = (e.target as HTMLElement).closest<HTMLButtonElement>('[data-sub-step]');
    if (!b || b.disabled) return;
    const input = b.closest('[data-sub-qty]')?.querySelector<HTMLInputElement>('input[data-sub-variant]');
    if (!input?.dataset.subVariant) return;
    const id = input.dataset.subVariant;
    setQty(id, (st.choice[id] ?? 0) + Number(b.dataset.subStep));
    input.value = String(st.choice[id]);
  });
  el.addEventListener('submit', (e) => {
    const form = e.target as HTMLFormElement;
    if (form.id !== 'subscribe-form') return;
    e.preventDefault();
    e.stopPropagation();
    if (st.submitting) return;
    const problem = boxProblem(chosenCount(st.choice), st.size);
    if (problem || !choiceComplete(d.plan, st.size, st.choice)) {
      lastBoxError = problem || SUB.boxIncomplete;
      say(lastBoxError);
      reveal(el.querySelector<HTMLElement>('[data-sub-error]'));
      return;
    }
    lastBoxError = '';
    if (!form.checkValidity()) {
      say(SUB.fixForm);
      form.reportValidity();
      return;
    }
    const values: Record<string, string> = {};
    new FormData(form).forEach((v, k) => {
      values[k] = String(v);
    });
    const pp = postalProblem(values.postal ?? '', values.country ?? '');
    if (pp) {
      showPostalError(pp);
      say();
      reveal(el.querySelector<HTMLElement>('#sub-postal'));
      return;
    }
    const returnUrl = location.origin + href(d.base, '/subscribe/' + d.plan.slug);
    const body = subscribeRequest(d.plan, st, values, { locale: d.locale, returnUrl });
    const token = captchaToken(form);
    if (token) body.captcha_token = token;
    busy(true);
    say();
    showPostalError();
    void subscribe(d.org, key(), body)
      .then((r) => {
        if (r.payment_url) {
          changed();
          stash();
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
        const refusal = err instanceof ApiError ? addressRefusal(err, values.country ?? '') : null;
        if (refusal?.field === 'postal') {
          say();
          showPostalError(refusal.text);
          reveal(el.querySelector<HTMLElement>('#sub-postal'));
          return;
        }
        say(refusal?.text || subErrorText(code) || SUB.failed);
        reveal(el.querySelector<HTMLElement>('[data-sub-error]'));
      });
  });

  /** What the page after the payment shows about the box (kept in this tab only). */
  function stash(): void {
    const now = new Date();
    const data: SubscribeStash = {
      total_minor: choiceTotal(d.plan, st.choice),
      currency: d.plan.currency,
      day: anchorDay(now, d.plan.timezone),
      next_charge: nextChargeDate(now, d.plan.timezone),
      items: d.plan.variants
        .filter((v) => (st.choice[v.variant_id] ?? 0) > 0)
        .map((v) => ({ title: v.variant_title ? `${v.product_title} — ${v.variant_title}` : v.product_title, qty: Math.floor(st.choice[v.variant_id]) })),
    };
    try {
      sessionStorage.setItem(stashKey(d.org, d.plan.slug), JSON.stringify(data));
    } catch {
      /* no storage: the page falls back to what the order says */
    }
  }
}
