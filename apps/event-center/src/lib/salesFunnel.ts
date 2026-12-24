/**
 * The sales funnel of an event (spec 50, stage A7): pure helpers of the screen.
 *
 * The API answers nine steps: the browser ones are anonymous counters of the
 * widget and the pages, the server ones are counted from the orders. Every step
 * has its count and its share of the previous step. This file only turns that
 * answer into rows: it never calls the API and never invents a number.
 */
import type {
  SalesFunnelDelivery,
  SalesFunnelResponse,
  SalesFunnelSource,
  SalesFunnelStep,
} from "@/lib/api/types";

/** The nine steps in funnel order, as the API names them. */
export const FUNNEL_STEPS = [
  "view",
  "tickets_click",
  "session_open",
  "seats_chosen",
  "checkout_start",
  "accept_terms",
  "payment_open",
  "add_payment_info",
  "paid",
] as const;
export type FunnelStepName = (typeof FUNNEL_STEPS)[number];

/** Steps a site may never send: hidden while they hold nothing. */
const OPTIONAL_STEPS: readonly string[] = [
  "tickets_click",
  "accept_terms",
  "add_payment_info",
];
/** The three anonymous counters of the widget and the pages: hidden together on a site that sells through the plugin. */
const BROWSER_STEPS: readonly string[] = [
  "view",
  "session_open",
  "seats_chosen",
];

function hasData(s: SalesFunnelStep): boolean {
  return (s.count ?? 0) > 0 || s.suspect_count > 0;
}

export interface VisibleFunnel {
  readonly rows: FunnelRow[];
  /** True when the three browser steps were left out because none of them has data. */
  readonly browserHidden: boolean;
}

/**
 * The steps worth showing: an optional step with nothing is dropped, the three browser
 * steps are dropped together when all of them are empty, the server steps stay. The share
 * of each row is then counted against the previous VISIBLE row, so a hidden step never
 * leaves a gap in the percentages. Without any data at all nothing is hidden.
 */
export function visibleFunnel(
  steps: readonly SalesFunnelStep[],
): VisibleFunnel {
  const anyData = steps.some(hasData);
  const browser = steps.filter((s) => BROWSER_STEPS.includes(s.step));
  const browserHidden = anyData && browser.length > 0 && !browser.some(hasData);
  const shown = steps.filter((s) => {
    if (!anyData) return true;
    if (BROWSER_STEPS.includes(s.step)) return !browserHidden;
    if (OPTIONAL_STEPS.includes(s.step)) return hasData(s);
    return true;
  });
  const rows = funnelRows(shown).map((r, i, all) => {
    if (i === 0) return { ...r, share: null, lost: null };
    const prev = all[i - 1];
    // Counts of both steps known: recount. Otherwise keep the API's share only when the previous shown step is also the previous step of the API.
    let share: number | null = null;
    if (r.count !== null && prev.count !== null && prev.count > 0) {
      share = r.count / prev.count;
    } else if (steps.indexOf(shown[i]) - 1 === steps.indexOf(shown[i - 1])) {
      share = r.share;
    }
    return { ...r, share: displayShare(share), lost: lostPercent(share) };
  });
  return { rows, browserHidden };
}

export interface DeliveryCounts {
  readonly sent: number;
  readonly failed: number;
  readonly pending: number;
  readonly skipped: number;
}
export interface DeliveryRow {
  readonly kind: string;
  readonly meta: DeliveryCounts | null;
  readonly ga4: DeliveryCounts | null;
}

const KIND_ORDER = [
  "view_content",
  "tickets_click",
  "add_to_cart",
  "initiate_checkout",
  "accept_terms",
  "add_payment_info",
  "purchase",
];

/** One row per event kind with Meta and GA4 side by side; the known kinds in funnel order, others after them as the API listed them. */
export function deliveryRows(
  list: readonly SalesFunnelDelivery[] | undefined,
): DeliveryRow[] {
  const byKind = new Map<
    string,
    { meta: DeliveryCounts | null; ga4: DeliveryCounts | null }
  >();
  for (const d of list ?? []) {
    const row = byKind.get(d.kind) ?? { meta: null, ga4: null };
    const c = {
      sent: d.sent,
      failed: d.failed,
      pending: d.pending,
      skipped: d.skipped,
    };
    if (d.provider === "meta") row.meta = c;
    else row.ga4 = c;
    byKind.set(d.kind, row);
  }
  const kinds = [...byKind.keys()];
  const known = KIND_ORDER.filter((k) => byKind.has(k));
  const rest = kinds.filter((k) => !KIND_ORDER.includes(k));
  return [...known, ...rest].map((kind) => ({
    kind,
    ...(byKind.get(kind) as {
      meta: DeliveryCounts | null;
      ga4: DeliveryCounts | null;
    }),
  }));
}

export interface FunnelRow {
  readonly step: string;
  /** People who reached the step, null where the step cannot be read (the view of one session). */
  readonly count: number | null;
  /** Probable bots counted apart; only the browser steps have any. */
  readonly suspect: number;
  /** Share of the previous step, 0 to 1, null when there is nothing to compare with. */
  readonly share: number | null;
  /** Percent lost against the previous step, 0 to 100, null when the share is unknown or above 1. */
  readonly lost: number | null;
  /** Width of the bar, 0 to 100, relative to the biggest count of the list. */
  readonly bar: number;
}

/**
 * The share shown to the person. The counters of the browser steps and the orders are different sources, so a step
 * can count more than the one before it; "250 % came" reads as an error, so a share above 1 is not shown at all.
 */
export function displayShare(share: number | null): number | null {
  return share !== null && share <= 1 ? share : null;
}

/** Percent lost against the previous step. A share above 1 (a guide, not proof) has no loss. */
export function lostPercent(share: number | null): number | null {
  if (share === null || share > 1) return null;
  return Math.round((1 - share) * 100);
}

/** Turns the steps of the API into rows with the loss and the bar width. */
export function funnelRows(steps: readonly SalesFunnelStep[]): FunnelRow[] {
  const max = steps.reduce((m, s) => Math.max(m, s.count ?? 0), 0);
  return steps.map((s) => ({
    step: s.step,
    count: s.count,
    suspect: s.suspect_count,
    share: displayShare(s.share_of_previous),
    lost: lostPercent(s.share_of_previous),
    bar: s.count === null || max === 0 ? 0 : Math.round((s.count / max) * 100),
  }));
}

/** "37%" in the locale's own digits and sign placement. */
export function formatShare(share: number, locale: string): string {
  return new Intl.NumberFormat(locale, {
    style: "percent",
    maximumFractionDigits: 0,
  }).format(share);
}

/** True when nothing was counted in any step: no view, no cart, no order. */
export function isEmptyFunnel(f: SalesFunnelResponse): boolean {
  const total = f.steps.reduce(
    (n, s) => n + (s.count ?? 0) + s.suspect_count,
    0,
  );
  return total === 0 && f.gateway === null;
}

/** The count of a named step, 0 when the step is absent or unknown. */
export function stepCount(
  steps: readonly SalesFunnelStep[],
  name: string,
): number {
  return steps.find((s) => s.step === name)?.count ?? 0;
}

export interface SourceRow {
  readonly key: string;
  /** Empty when the visit came without utm values. */
  readonly source: string;
  readonly campaign: string;
  /** The Meta campaign name when the API knows one for the id, else null. */
  readonly campaignName: string | null;
  readonly counts: Readonly<Record<string, number>>;
  readonly direct: boolean;
  /** "ad", "meta_unlabeled" or "other". */
  readonly trafficKind: "ad" | "meta_unlabeled" | "other";
}

/** The source as the screen shows it; the stored value is not changed. */
export function sourceDisplayName(source: string): string {
  switch (source.trim().toLowerCase()) {
    case "fb":
    case "facebook":
      return "Facebook";
    case "ig":
    case "instagram":
      return "Instagram";
    case "msg":
      return "Messenger";
    case "an":
      return "Audience Network";
    default:
      return source;
  }
}

/** The sources table: the API's order (biggest first), the no-utm pair last. */
export function sourceRows(sources: readonly SalesFunnelSource[]): SourceRow[] {
  const rows = sources.map((s) => ({
    key: `${s.utm_source}|${s.utm_campaign}`,
    source: s.utm_source,
    campaign: s.utm_campaign,
    campaignName: s.utm_campaign_name ? s.utm_campaign_name : null,
    counts: Object.fromEntries(
      FUNNEL_STEPS.map((n) => [n, stepCount(s.steps, n)]),
    ),
    direct: s.utm_source === "" && s.utm_campaign === "",
    trafficKind: (s.traffic_kind === "ad" || s.traffic_kind === "meta_unlabeled"
      ? s.traffic_kind
      : "other") as SourceRow["trafficKind"],
  }));
  return [...rows.filter((r) => !r.direct), ...rows.filter((r) => r.direct)];
}

export interface PaidSource {
  /** The source as the screen names it, empty for visits without utm values. */
  readonly name: string;
  readonly direct: boolean;
  readonly paid: number;
}

/** Paid orders per source: the campaigns of one source added up, biggest first, sources without an order left out. */
export function paidBySource(rows: readonly SourceRow[]): PaidSource[] {
  const by = new Map<string, PaidSource>();
  for (const r of rows) {
    const name = sourceDisplayName(r.source);
    const key = r.direct ? "" : `s:${name}`;
    by.set(key, { name, direct: r.direct, paid: (by.get(key)?.paid ?? 0) + (r.counts.paid ?? 0) });
  }
  return [...by.values()].filter((s) => s.paid > 0).sort((a, b) => b.paid - a.paid);
}

/** The step columns of the sources table: those with a number in at least one row. */
export function sourceColumns(rows: readonly SourceRow[]): FunnelStepName[] {
  return FUNNEL_STEPS.filter((n) => rows.some((r) => (r.counts[n] ?? 0) > 0));
}

function pad(n: number): string {
  return String(n).padStart(2, "0");
}

/**
 * The calendar day of an instant on the clock of the zone, "YYYY-MM-DD". The
 * API reads `from` and `to` as days in the VENUE's zone, so "today" must be the
 * venue's today: a manager in another zone would otherwise get a window that is
 * a day off around midnight. An empty or unknown zone falls back to the
 * browser's own day.
 */
export function dayInZone(now: Date, tz: string | null | undefined): string {
  if (tz !== null && tz !== undefined && tz !== "") {
    try {
      const parts = new Intl.DateTimeFormat("en-CA", {
        timeZone: tz,
        year: "numeric",
        month: "2-digit",
        day: "2-digit",
      }).formatToParts(now);
      const get = (t: string) => parts.find((p) => p.type === t)?.value ?? "";
      return `${get("year")}-${get("month")}-${get("day")}`;
    } catch {
      /* an unknown zone: the browser's day */
    }
  }
  return `${now.getFullYear()}-${pad(now.getMonth() + 1)}-${pad(now.getDate())}`;
}

/** The window "the last n days, today included" in the venue's days. */
export function lastDays(
  n: number,
  now: Date,
  tz?: string | null,
): { from: string; to: string } {
  const to = dayInZone(now, tz);
  const [y, m, d] = to.split("-").map(Number);
  const from = new Date(Date.UTC(y, m - 1, d - (n - 1)));
  return {
    from: `${from.getUTCFullYear()}-${pad(from.getUTCMonth() + 1)}-${pad(from.getUTCDate())}`,
    to,
  };
}
