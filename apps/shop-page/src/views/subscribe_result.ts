/**
 * subscribe_result.ts - the pages a NEW subscription's payment page sends the buyer back to:
 * /subscribe/<plan>/done and /subscribe/<plan>/cancelled (the server adds the order's token as
 * ?checkout_token=). The buyer is often back before the provider's webhook reaches us, so "not
 * paid yet" is shown as "Подтверждаем оплату…" and polled, never as an error. Only a final
 * refusal (expired or cancelled order) or the buyer's own way back says the payment failed.
 *
 * Rendering is pure (the tests drive it); mountSubscribeResult polls the order's status and
 * repaints its container.
 */
import { getOrderStatus, type OrderStatus } from '../lib/api';
import { esc } from '../lib/html';
import { SUB } from '../lib/i18n';
import { formatMoney } from '../lib/money';
import { nextDelayMs, phaseFor } from '../lib/poll';
import { href } from '../lib/route';
import { stashKey, type SubscribeStash } from './subscribe';

export type ResultKind = 'confirming' | 'late' | 'paid' | 'failed' | 'cancelled';

export interface ResultData {
  kind: ResultKind;
  /** Where "Попробовать снова" goes: the order's own payment page when it is still open. */
  retryUrl?: string;
  /** What the order says (when the tab has no stash). */
  status?: OrderStatus;
  stash?: SubscribeStash | null;
}

export function readStash(org: string, slug: string): SubscribeStash | null {
  try {
    const raw = sessionStorage.getItem(stashKey(org, slug));
    if (!raw) return null;
    const v = JSON.parse(raw) as SubscribeStash;
    return typeof v?.total_minor === 'number' && Array.isArray(v.items) ? v : null;
  } catch {
    return null;
  }
}

/** "17 января 2027 г." from a calendar date; the raw date when the browser cannot format it. */
export function dateLabel(ymd: string, locale: string): string {
  const [y, m, d] = ymd.split('-').map(Number);
  if (!y || !m || !d) return ymd;
  try {
    return new Intl.DateTimeFormat(locale || 'ru', { day: 'numeric', month: 'long', year: 'numeric', timeZone: 'UTC' }).format(
      new Date(Date.UTC(y, m - 1, d)),
    );
  } catch {
    return ymd;
  }
}

function lines(d: ResultData): { title: string; qty: number }[] {
  if (d.stash?.items.length) return d.stash.items;
  return (d.status?.items ?? []).map((l) => ({ title: l.variant_title ? `${l.product_title} — ${l.variant_title}` : l.product_title, qty: l.qty }));
}

export function resultView(d: ResultData, ctx: { base: string; slug: string; locale: string }): string {
  const plan = href(ctx.base, '/subscribe/' + ctx.slug);
  const manage = href(ctx.base, '/subscription');
  const wrap = (cls: string, title: string, body: string): string =>
    `<div class="page-width page-width--narrow sub-page sub-result sub-result--${cls}" id="subscribe-result" data-sub-result="${d.kind}">
  <h1 class="main-page-title page-title h0" ${cls === 'ok' || cls === 'wait' ? 'role="status"' : 'role="alert"'}>${esc(title)}</h1>
  ${body}
</div>`;
  if (d.kind === 'confirming' || d.kind === 'late') {
    return wrap(
      'wait',
      SUB.confirmingTitle,
      `<p>${esc(d.kind === 'late' ? SUB.confirmingLate : SUB.confirmingText)}</p>${
        d.kind === 'late' ? `<p><a class="button button--secondary" href="${esc(manage)}">${esc(SUB.doneManage)}</a></p>` : ''
      }`,
    );
  }
  if (d.kind === 'paid') {
    const total = d.stash?.total_minor ?? d.status?.total_minor ?? null;
    const currency = d.stash?.currency ?? d.status?.currency ?? 'ILS';
    const money = (m: number) => formatMoney(m, currency);
    const items = lines(d);
    const list = items.length
      ? `<h2 class="h4">${esc(SUB.doneBox)}</h2><ul class="sub-result__items">${items.map((i) => `<li>${esc(i.title)} × ${i.qty}</li>`).join('')}</ul>`
      : '';
    const next =
      d.stash && total != null
        ? `<p class="sub-result__next">${esc(SUB.doneNext(dateLabel(d.stash.next_charge, ctx.locale), money(d.stash.total_minor)))} ${esc(SUB.doneEvery(d.stash.day, money(d.stash.total_minor)))}</p>`
        : '';
    return wrap(
      'ok',
      SUB.doneTitle,
      `<p>${esc(SUB.doneText)}</p>${list}${next}
  <p><a class="button button--primary" href="${esc(manage)}">${esc(SUB.doneManage)}</a></p>
  <p class="sub-hint">${esc(SUB.doneManageHint)}</p>`,
    );
  }
  const cancelled = d.kind === 'cancelled';
  const retry = d.retryUrl
    ? `<a class="button button--primary" href="${esc(d.retryUrl)}" data-sub-retry>${esc(SUB.tryAgain)}</a> <a class="button button--secondary" href="${esc(plan)}">${esc(SUB.backToPlan)}</a>`
    : `<a class="button button--primary" href="${esc(plan)}" data-sub-retry>${esc(SUB.tryAgain)}</a>`;
  return wrap('fail', cancelled ? SUB.cancelledTitle : SUB.failedTitle, `<p>${esc(cancelled ? SUB.cancelledText : SUB.failedText)}</p><p>${retry}</p>`);
}

export interface ResultDeps {
  org: string;
  base: string;
  slug: string;
  locale: string;
  outcome: 'done' | 'cancelled';
  /** The order's token from the address ("" when the address had none). */
  token: string;
  /** False once the buyer left the page: the polling then stops. */
  active: () => boolean;
  /** Replaces the page's content. */
  paint: (html: string) => void;
}

/** What the page shows for an order's status; null while it is not decided. */
export function kindFor(outcome: 'done' | 'cancelled', st: OrderStatus | 'error' | null, elapsedMs: number): ResultKind {
  if (st && st !== 'error') {
    if (st.status === 'paid') return 'paid';
    if (st.status === 'expired' || st.status === 'cancelled') return 'failed';
    // pending: the buyer left the payment page, or the webhook is on its way
    if (outcome === 'cancelled') return 'cancelled';
  }
  return phaseFor(elapsedMs) === 'checking' ? 'confirming' : 'late';
}

/** Polls the order and repaints; the returned promise ends when the answer is final or the time is out. */
export async function mountSubscribeResult(d: ResultDeps): Promise<void> {
  const stash = readStash(d.org, d.slug);
  const ctx = { base: d.base, slug: d.slug, locale: d.locale };
  if (!d.token) {
    // No order to ask about: say what the address says, never an error out of nothing.
    d.paint(resultView({ kind: d.outcome === 'done' ? 'late' : 'cancelled', stash }, ctx));
    return;
  }
  const startedAt = Date.now();
  let failures = 0;
  for (;;) {
    let st: OrderStatus | 'error';
    try {
      st = await getOrderStatus(d.token);
      failures = 0;
    } catch {
      st = 'error';
      failures += 1;
    }
    if (!d.active()) return;
    const elapsed = Date.now() - startedAt;
    const kind = kindFor(d.outcome, st, elapsed);
    const status = st === 'error' ? undefined : st;
    const retryUrl = status?.status === 'pending' && status.payment_url ? status.payment_url : undefined;
    d.paint(resultView({ kind, status, stash, retryUrl }, ctx));
    if (kind === 'paid' || kind === 'failed' || kind === 'cancelled') {
      return;
    }
    const delay = nextDelayMs(elapsed, failures);
    if (delay === null) return;
    await new Promise((r) => setTimeout(r, delay));
    if (!d.active()) return;
  }
}
