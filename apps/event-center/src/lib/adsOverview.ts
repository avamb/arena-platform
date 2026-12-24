/**
 * "What is running in ads": the plain-language side of the Meta ads report and the weekly summary.
 * The server sends codes and whole numbers only. Here a code becomes a sentence in the language of the screen,
 * and the same sentences feed both the page and the "Copy the summary" text.
 */
import { ApiError } from "@/lib/api/http";
import type { MetaAdsCampaign, MetaAdsFinding, MetaAdsOurs, MetaAdsSummary } from "@/lib/api/metaApi";
import type { MessageKey } from "@/lib/i18n/en";

type T = (key: MessageKey, params?: Record<string, string | number>) => string;
/** Minor units of a currency to text; the caller picks the language. */
export type MoneyFormat = (minor: number, currency: string) => string;

/** The answers that mean "nothing to show yet" and not "something broke". */
export const UNAVAILABLE_CODES = [
  "meta.not_connected",
  "meta.not_active",
  "meta.no_ad_account",
  "meta.ads_read_missing",
  "meta.disabled",
] as const;

export function isUnavailable(error: unknown): boolean {
  return error instanceof ApiError && (UNAVAILABLE_CODES as readonly string[]).includes(error.code);
}

/** What goes into the "URL parameters" field of an ad, so an order names its campaign, ad set and ad. */
export const UTM_TEMPLATE = "utm_source=facebook&utm_campaign={{campaign.id}}&utm_term={{adset.id}}&utm_content={{ad.id}}";

export const STATUS_KEYS: Record<string, MessageKey> = {
  running: "adsov.status.running",
  paused: "adsov.status.paused",
  rejected: "adsov.status.rejected",
  no_budget: "adsov.status.no_budget",
  ended: "adsov.status.ended",
  scheduled: "adsov.status.scheduled",
  other: "adsov.status.other",
};

export const OBJECTIVE_KEYS: Record<string, MessageKey> = {
  sales_site: "adsov.objective.sales_site",
  leads: "adsov.objective.leads",
  traffic: "adsov.objective.traffic",
  engagement: "adsov.objective.engagement",
  awareness: "adsov.objective.awareness",
  app: "adsov.objective.app",
  other: "adsov.objective.other",
};

export const FLAG_KEYS: Record<string, MessageKey> = {
  purchases_mismatch: "adsov.flag.purchases_mismatch",
  spend_no_sales: "adsov.flag.spend_no_sales",
  meta_no_ours: "adsov.flag.meta_no_ours",
  ours_no_meta: "adsov.flag.ours_no_meta",
  currency_differs: "adsov.flag.currency_differs",
};

export const FINDING_KEYS: Record<string, MessageKey> = {
  nothing_running: "adsov.finding.nothing_running",
  spend_no_sales: "adsov.finding.spend_no_sales",
  rejected_ad: "adsov.finding.rejected_ad",
  no_budget: "adsov.finding.no_budget",
  price_jump: "adsov.finding.price_jump",
  pixel_drop: "adsov.finding.pixel_drop",
  purchases_mismatch: "adsov.finding.purchases_mismatch",
  untagged_share: "adsov.finding.untagged_share",
  unmatched_meta: "adsov.finding.unmatched_meta",
};

export const SEVERITY_KEYS: Record<string, MessageKey> = {
  alert: "adsov.severity.alert",
  warn: "adsov.severity.warn",
  info: "adsov.severity.info",
};

export function statusKey(status: string): MessageKey {
  return STATUS_KEYS[status] ?? STATUS_KEYS.other!;
}

export function objectiveKey(objective: string): MessageKey {
  return OBJECTIVE_KEYS[objective] ?? OBJECTIVE_KEYS.other!;
}

export function severityKey(severity: string): MessageKey {
  return SEVERITY_KEYS[severity] ?? SEVERITY_KEYS.info!;
}

const num = (f: MetaAdsFinding, name: string): number => f.values?.[name] ?? 0;

/** One finding as a short sentence. A code this version does not know still gets a neutral line. */
export function findingText(f: MetaAdsFinding, t: T, money: MoneyFormat, currency: string): string {
  const key = FINDING_KEYS[f.code];
  if (key === undefined) return t("adsov.finding.unknown", { code: f.code });
  const campaign = f.campaign_name ?? "";
  switch (f.code) {
    case "spend_no_sales":
      return t(key, { campaign, amount: money(num(f, "spend_minor"), currency) });
    case "rejected_ad":
      return t(key, { ad: f.ad_name ?? "", campaign, amount: money(num(f, "spend_minor"), currency) });
    case "price_jump":
      return t(key, {
        campaign,
        pct: Math.abs(num(f, "change_pct")),
        previous: money(num(f, "previous_cpp_minor"), currency),
        current: money(num(f, "current_cpp_minor"), currency),
      });
    case "pixel_drop":
      return t(key, { campaign, previous: num(f, "previous_meta_purchases"), orders: num(f, "ours_orders") });
    case "purchases_mismatch":
      return t(key, { campaign, meta: num(f, "meta_purchases"), orders: num(f, "ours_orders") });
    case "untagged_share":
      return t(key, { pct: num(f, "share_pct"), untagged: num(f, "orders_untagged"), total: num(f, "orders_total") });
    case "unmatched_meta":
      return t(key, { orders: num(f, "orders") });
    case "nothing_running":
      return t(key, { campaigns: num(f, "campaigns") });
    default:
      return t(key, { campaign });
  }
}

/** "orders 3, revenue 45.00 EUR" for each currency, joined. Never converted. */
export function oursLine(list: readonly { currency: string; orders: number; revenue_minor: number }[], t: T, money: MoneyFormat): string {
  if (list.length === 0) return t("adsov.week.ordersNone");
  return list.map((o) => t("adsov.week.ordersItem", { count: o.orders, amount: money(o.revenue_minor, o.currency) })).join(" | ");
}

/** How much a number moved against the week before, as a share (0.5 is +50 %); null when there is nothing to compare with. */
export function changeShare(current: number, previous: number): number | null {
  return previous > 0 ? (current - previous) / previous : null;
}

/** The charts show at most this many campaigns. */
export const CHART_LIMIT = 10;

/** Campaigns worth a bar (money spent, purchases or orders), the biggest spend first. */
export function chartCampaigns(campaigns: readonly MetaAdsCampaign[]): { shown: MetaAdsCampaign[]; total: number } {
  const worth = campaigns.filter((c) => c.spend_minor > 0 || c.meta_purchases > 0 || c.ours.length > 0).sort((a, b) => b.spend_minor - a.spend_minor);
  return { shown: worth.slice(0, CHART_LIMIT), total: worth.length };
}

/** Revenue over spend, only when the revenue is in the currency of the ad account. */
export type Roas = { kind: "none" } | { kind: "differs" } | { kind: "value"; value: number };

export function roasOf(c: Pick<MetaAdsCampaign, "spend_minor" | "ours">, accountCurrency: string): Roas {
  const ours: readonly MetaAdsOurs[] = c.ours;
  if (ours.length === 0 || c.spend_minor <= 0) return { kind: "none" };
  const same = ours.find((o) => o.currency === accountCurrency);
  if (same === undefined) return { kind: "differs" };
  return { kind: "value", value: Math.round((same.revenue_minor / c.spend_minor) * 100) / 100 };
}

/** The text the owner copies: the same sentences as the page, one per line. */
export function composeSummaryText(summary: MetaAdsSummary, t: T, money: MoneyFormat): string {
  const cur = summary.ad_account.currency;
  const lines: string[] = [];
  lines.push(t("adsov.week.title"));
  lines.push(t("adsov.week.period", { since: summary.period.since, until: summary.period.until, account: summary.ad_account.name }));
  lines.push(t("adsov.week.spent", { amount: money(summary.totals.spend_minor, cur), previous: money(summary.previous_totals.spend_minor, cur) }));
  lines.push(t("adsov.week.purchases", { count: summary.totals.meta_purchases, previous: summary.previous_totals.meta_purchases }));
  lines.push(t("adsov.week.orders", { list: oursLine(summary.totals.our_orders_by_currency, t, money) }));
  lines.push(t("adsov.week.campaigns", { running: summary.totals.running_campaigns, paused: summary.totals.paused_campaigns }));
  lines.push("");
  lines.push(t("adsov.findings.title"));
  if (summary.findings.length === 0) {
    lines.push(t("adsov.findings.none"));
  } else {
    for (const f of summary.findings) {
      lines.push(`- ${t(severityKey(f.severity))}: ${findingText(f, t, money, cur)}`);
    }
  }
  return lines.join("\n");
}

/** The status filter of the campaign table: running, not running, everything. */
export type StatusFilter = "running" | "not_running" | "all";
export const STATUS_FILTERS: readonly StatusFilter[] = ["running", "not_running", "all"];
export const DEFAULT_STATUS_FILTER: StatusFilter = "running";
export const STATUS_FILTER_STORAGE_KEY = "arena.ec.adsov.statusFilter";

export function isStatusFilter(v: unknown): v is StatusFilter {
  return v === "running" || v === "not_running" || v === "all";
}

export function loadStatusFilter(): StatusFilter {
  try {
    const raw = typeof sessionStorage === "undefined" ? null : sessionStorage.getItem(STATUS_FILTER_STORAGE_KEY);
    return isStatusFilter(raw) ? raw : DEFAULT_STATUS_FILTER;
  } catch {
    return DEFAULT_STATUS_FILTER;
  }
}

export function saveStatusFilter(f: StatusFilter): void {
  try {
    if (typeof sessionStorage !== "undefined") sessionStorage.setItem(STATUS_FILTER_STORAGE_KEY, f);
  } catch {
    /* the choice just is not remembered */
  }
}

const matches = (status: string, f: StatusFilter): boolean => (f === "running" ? status === "running" : f === "not_running" ? status !== "running" : true);

/**
 * Campaigns that belong to a filter, with only the matching ad sets and ads inside.
 * A campaign belongs by ITS OWN status: a running ad inside a finished or paused campaign does not make the campaign run.
 * Inside a campaign an ad set stays when it matches or one of its ads does.
 */
export function filterCampaigns(campaigns: readonly MetaAdsCampaign[], f: StatusFilter): MetaAdsCampaign[] {
  if (f === "all") return [...campaigns];
  const out: MetaAdsCampaign[] = [];
  for (const c of campaigns) {
    if (!matches(c.status, f)) continue;
    const adsets = c.adsets
      .map((s) => ({ ...s, ads: s.ads.filter((a) => matches(a.status, f)) }))
      .filter((s) => matches(s.status, f) || s.ads.length > 0);
    out.push({ ...c, adsets });
  }
  return out;
}

export function statusFilterCounts(campaigns: readonly MetaAdsCampaign[]): Record<StatusFilter, number> {
  return {
    running: filterCampaigns(campaigns, "running").length,
    not_running: filterCampaigns(campaigns, "not_running").length,
    all: campaigns.length,
  };
}

export const STATUS_FILTER_KEYS: Record<StatusFilter, MessageKey> = {
  running: "adsov.filter.running",
  not_running: "adsov.filter.notRunning",
  all: "adsov.filter.all",
};
