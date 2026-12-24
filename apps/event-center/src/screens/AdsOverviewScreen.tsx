/**
 * "Advertising -> What is running in ads": the owner sees in one minute what happens in the Meta ad account.
 * Top: the summary of the last week and what looks strange. Below: the campaigns of a chosen period, set beside the
 * orders the platform really has. Money is never converted: sales in another currency stay in their own currency.
 * Read only: nothing on this page changes the ad account. The view is a pure component (`AdsOverviewView`);
 * the screen owns the queries.
 */
import { useState, type ReactNode } from "react";
import { useQuery } from "@tanstack/react-query";
import { Link } from "@tanstack/react-router";
import { ErrorNotice } from "@/components/ErrorNotice";
import { Bars, type BarGroup } from "@/components/funnel/Bars";
import { ScreenHelp } from "@/components/ScreenHelp";
import { Loading } from "@/components/ui";
import {
  fetchMetaAds,
  fetchMetaAdsSummary,
  type MetaAdsCampaign,
  type MetaAdsDays,
  type MetaAdsReport,
  type MetaAdsSummary,
} from "@/lib/api/metaApi";
import {
  FLAG_KEYS,
  STATUS_FILTERS,
  STATUS_FILTER_KEYS,
  UTM_TEMPLATE,
  changeShare,
  chartCampaigns,
  CHART_LIMIT,
  composeSummaryText,
  filterCampaigns,
  loadStatusFilter,
  saveStatusFilter,
  statusFilterCounts,
  type StatusFilter,
  findingText,
  isUnavailable,
  objectiveKey,
  roasOf,
  severityKey,
  statusKey,
} from "@/lib/adsOverview";
import { formatMoney, formatNumber } from "@/lib/format";
import { useI18n } from "@/lib/i18n";
import { useOrg } from "@/screens/OrgLayout";

export const AD_DAYS: readonly MetaAdsDays[] = [7, 14, 30, 90];

export interface AdsOverviewViewProps {
  summary: MetaAdsSummary | undefined;
  summaryError: unknown;
  summaryLoading: boolean;
  report: MetaAdsReport | undefined;
  reportError: unknown;
  reportLoading: boolean;
  days: MetaAdsDays;
  onDays: (days: MetaAdsDays) => void;
  /** The button-link to the Meta settings, built by the screen (it needs the router). */
  renderMetaLink?: (label: string) => ReactNode;
}

type CopyNote = { text: string; bad: boolean } | null;

async function copyText(text: string, ok: string, fail: string, set: (n: CopyNote) => void) {
  try {
    await navigator.clipboard.writeText(text);
    set({ text: ok, bad: false });
  } catch {
    set({ text: fail, bad: true });
  }
}

const severityBadge = (s: string) => (s === "alert" ? "badge-bad" : s === "warn" ? "badge-wait" : "badge-neutral");

function Tile({ testId, label, value, notes }: { testId: string; label: string; value: string; notes: readonly string[] }) {
  return (
    <li className="stat-tile" data-testid={testId}>
      <p className="stat-label">{label}</p>
      <p className="stat-value">{value}</p>
      {notes.map((n, i) => (
        <p key={i} className="stat-note">
          {n}
        </p>
      ))}
    </li>
  );
}

function SummaryBlock({ summary }: { summary: MetaAdsSummary }) {
  const { t, locale } = useI18n();
  const [note, setNote] = useState<CopyNote>(null);
  const money = (minor: number, currency: string) => formatMoney(minor, currency, locale);
  const cur = summary.ad_account.currency;
  const text = composeSummaryText(summary, t, money);
  const { totals, previous_totals: previous } = summary;
  const versus = (current: number, before: number, beforeText: string) => {
    const change = changeShare(current, before);
    const line = t("adsov.tile.previous", { value: beforeText });
    return change === null ? [line] : [new Intl.NumberFormat(locale, { style: "percent", maximumFractionDigits: 0, signDisplay: "exceptZero" }).format(change), line];
  };
  return (
    <section aria-labelledby="adsov-week" data-testid="ads-ov-summary">
      <h2 id="adsov-week">{t("adsov.week.title")}</h2>
      <p className="muted">{t("adsov.week.period", { since: summary.period.since, until: summary.period.until, account: summary.ad_account.name })}</p>
      <ul className="stat-tiles">
        <Tile testId="ads-ov-spent" label={t("adsov.tile.spent")} value={money(totals.spend_minor, cur)} notes={versus(totals.spend_minor, previous.spend_minor, money(previous.spend_minor, cur))} />
        <Tile
          testId="ads-ov-purchases"
          label={t("adsov.tile.purchases")}
          value={formatNumber(totals.meta_purchases, locale)}
          notes={versus(totals.meta_purchases, previous.meta_purchases, formatNumber(previous.meta_purchases, locale))}
        />
        <Tile
          testId="ads-ov-orders"
          label={t("adsov.tile.orders")}
          value={formatNumber(totals.our_orders_by_currency.reduce((n, o) => n + o.orders, 0), locale)}
          notes={totals.our_orders_by_currency.map((o) => money(o.revenue_minor, o.currency))}
        />
      </ul>
      <p data-testid="ads-ov-running">{t("adsov.week.campaigns", { running: totals.running_campaigns, paused: totals.paused_campaigns })}</p>
      <h3>{t("adsov.findings.title")}</h3>
      {summary.findings.length === 0 ? (
        <p data-testid="ads-ov-no-findings">{t("adsov.findings.none")}</p>
      ) : (
        <ul data-testid="ads-ov-findings">
          {summary.findings.map((f, i) => (
            <li key={`${f.code}:${f.campaign_id ?? ""}:${f.ad_id ?? ""}:${i}`} data-testid={`ads-ov-finding-${f.code}`} data-severity={f.severity}>
              <span className={`badge ${severityBadge(f.severity)}`}>{t(severityKey(f.severity))}</span> {findingText(f, t, money, cur)}
            </li>
          ))}
        </ul>
      )}
      <p className="actions">
        <button
          type="button"
          className="btn"
          onClick={() => void copyText(text, t("adsov.copied"), t("adsov.copyFailed"), setNote)}
          data-testid="ads-ov-copy"
        >
          {t("adsov.copy")}
        </button>
      </p>
      {note !== null && (
        <p className={note.bad ? "notice notice-bad" : "notice notice-ok"} role={note.bad ? "alert" : "status"} data-testid="ads-ov-copy-note">
          {note.text}
        </p>
      )}
    </section>
  );
}

function dateText(c: MetaAdsCampaign, t: ReturnType<typeof useI18n>["t"]): string {
  if (c.start_date !== null && c.end_date !== null) return t("adsov.dates.range", { from: c.start_date, to: c.end_date });
  if (c.start_date !== null) return t("adsov.dates.from", { from: c.start_date });
  if (c.end_date !== null) return t("adsov.dates.to", { to: c.end_date });
  return "—";
}

function CampaignRows({ c, currency, open, onToggle }: { c: MetaAdsCampaign; currency: string; open: boolean; onToggle: () => void }) {
  const { t, locale } = useI18n();
  const money = (minor: number, cur: string) => formatMoney(minor, cur, locale);
  const roas = roasOf(c, currency);
  const ourOrders = c.ours.reduce((n, o) => n + o.orders, 0);
  const budget =
    c.daily_budget_minor !== null
      ? t("adsov.budget.daily", { amount: money(c.daily_budget_minor, currency) })
      : c.lifetime_budget_minor !== null
        ? t("adsov.budget.lifetime", { amount: money(c.lifetime_budget_minor, currency) })
        : "—";
  return (
    <>
      <tr data-testid={`ads-ov-campaign-${c.id}`} data-status={c.status}>
        <th scope="row">
          {c.name}{" "}
          <button
            type="button"
            className="btn btn-small"
            aria-expanded={open}
            onClick={onToggle}
            data-testid={`ads-ov-toggle-${c.id}`}
          >
            {open ? t("adsov.collapse") : t("adsov.expand")}
          </button>
        </th>
        <td data-label={t("adsov.col.status")} data-testid={`ads-ov-status-${c.id}`}>{t(statusKey(c.status))}</td>
        <td data-label={t("adsov.col.objective")}>{t(objectiveKey(c.objective))}</td>
        <td data-label={t("adsov.col.dates")}>{dateText(c, t)}</td>
        <td data-label={t("adsov.col.budget")}>{budget}</td>
        <td data-label={t("adsov.col.spend")}>{money(c.spend_minor, currency)}</td>
        <td data-label={t("adsov.col.reach")}>{formatNumber(c.reach, locale)}</td>
        <td data-label={t("adsov.col.meta")} data-testid={`ads-ov-meta-${c.id}`}>{t("adsov.cell.meta", { count: c.meta_purchases })}</td>
        <td data-label={t("adsov.col.ours")} data-testid={`ads-ov-ours-${c.id}`}>{t("adsov.cell.ours", { count: ourOrders })}</td>
        <td data-label={t("adsov.col.revenue")} data-testid={`ads-ov-revenue-${c.id}`}>
          {c.ours.length === 0 ? "—" : <div>{c.ours.map((o) => <div key={o.currency}>{money(o.revenue_minor, o.currency)}</div>)}</div>}
        </td>
        <td data-label={t("adsov.col.roas")} data-testid={`ads-ov-roas-${c.id}`}>
          {roas.kind === "value" ? t("adsov.roas.value", { value: formatNumber(roas.value, locale) }) : roas.kind === "differs" ? t("adsov.roas.differs") : t("adsov.roas.none")}
        </td>
        <td data-label={t("adsov.col.flags")} data-testid={`ads-ov-flags-${c.id}`}>
          {c.flags.length === 0 ? (
            "—"
          ) : (
            <ul className="adsov-flags">
              {c.flags.map((f) => (
                <li key={f} data-flag={f}>
                  <span className="badge badge-wait">{t(FLAG_KEYS[f] ?? "adsov.flag.unknown")}</span>
                </li>
              ))}
            </ul>
          )}
        </td>
      </tr>
      {open && (
        <tr data-testid={`ads-ov-detail-${c.id}`}>
          <td colSpan={12}>
            {c.adsets.length === 0 ? (
              <p>{t("adsov.noAdsets")}</p>
            ) : (
              <ul>
                {c.adsets.map((s) => (
                  <li key={s.id} data-testid={`ads-ov-adset-${s.id}`}>
                    {t("adsov.adset")}: {s.name} · {t(statusKey(s.status))} · {money(s.spend_minor, currency)}
                    {s.ads.length > 0 && (
                      <ul>
                        {s.ads.map((a) => (
                          <li key={a.id} data-testid={`ads-ov-ad-${a.id}`} data-status={a.status}>
                            {t("adsov.ad")}: {a.name} · {t(statusKey(a.status))} · {money(a.spend_minor, currency)}
                          </li>
                        ))}
                      </ul>
                    )}
                  </li>
                ))}
              </ul>
            )}
          </td>
        </tr>
      )}
    </>
  );
}

/** Two charts of the same campaigns: money (one currency, the account's) and purchases against orders. */
function CampaignCharts({ campaigns, currency }: { campaigns: readonly MetaAdsCampaign[]; currency: string }) {
  const { t, locale } = useI18n();
  const money = (minor: number, cur: string) => formatMoney(minor, cur, locale);
  const { shown, total } = chartCampaigns(campaigns);
  if (total === 0) return null;
  const moneyGroups: BarGroup[] = shown.map((c) => {
    const same = c.ours.find((o) => o.currency === currency);
    const other = c.ours.filter((o) => o.currency !== currency);
    const revenue = [
      // Without an order in the account currency and with sales in another one, a zero would read as "nothing sold".
      ...(same !== undefined || other.length === 0 ? [t("adsov.chart.revenueValue", { amount: money(same?.revenue_minor ?? 0, currency) })] : []),
      ...(other.length > 0 ? [t("adsov.chart.otherCurrency", { amount: other.map((o) => money(o.revenue_minor, o.currency)).join(" | ") })] : []),
    ];
    return {
      id: c.id,
      name: c.name,
      bars: [
        { series: 0, value: c.spend_minor, text: t("adsov.chart.spentValue", { amount: money(c.spend_minor, currency) }) },
        { series: 1, value: same?.revenue_minor ?? (other.length > 0 ? null : 0), text: revenue.join(". ") },
      ],
    };
  });
  const countGroups: BarGroup[] = shown.map((c) => {
    const orders = c.ours.reduce((n, o) => n + o.orders, 0);
    return {
      id: c.id,
      name: c.name,
      bars: [
        { series: 0, value: c.meta_purchases, text: t("adsov.chart.metaValue", { count: formatNumber(c.meta_purchases, locale) }) },
        { series: 1, value: orders, text: t("adsov.chart.oursValue", { count: formatNumber(orders, locale) }) },
      ],
    };
  });
  return (
    <>
      {total > shown.length && (
        <p className="muted" data-testid="ads-ov-chart-capped">
          {t("adsov.chart.capped", { shown: CHART_LIMIT, total })}
        </p>
      )}
      <h3>{t("adsov.chart.moneyTitle", { currency })}</h3>
      <Bars testId="ads-ov-chart-money" groups={moneyGroups} legend={[t("adsov.chart.spent"), t("adsov.chart.revenue")]} />
      <h3>{t("adsov.chart.countTitle")}</h3>
      <Bars testId="ads-ov-chart-orders" groups={countGroups} legend={[t("adsov.chart.meta"), t("adsov.chart.ours")]} />
    </>
  );
}

function ReportBlock({ report, days, onDays }: { report: MetaAdsReport; days: MetaAdsDays; onDays: (d: MetaAdsDays) => void }) {
  const { t, locale } = useI18n();
  const [openIds, setOpenIds] = useState<ReadonlySet<string>>(new Set());
  const toggle = (id: string) =>
    setOpenIds((prev) => {
      const next = new Set(prev);
      if (next.has(id)) next.delete(id);
      else next.add(id);
      return next;
    });
  const [filter, setFilterState] = useState<StatusFilter>(loadStatusFilter);
  const setFilter = (f: StatusFilter) => {
    setFilterState(f);
    saveStatusFilter(f);
  };
  const counts = statusFilterCounts(report.campaigns);
  const shown = filterCampaigns(report.campaigns, filter);
  const currency = report.ad_account.currency;
  const rec = report.reconciliation;
  return (
    <section aria-labelledby="adsov-campaigns" data-testid="ads-ov-report">
      <h2 id="adsov-campaigns">{t("adsov.campaigns.title")}</h2>
      <p className="muted">{t("adsov.account", { name: report.ad_account.name, currency })}</p>
      <div role="group" aria-label={t("adsov.period.label")} className="actions">
        {AD_DAYS.map((d) => (
          <button
            key={d}
            type="button"
            className={d === days ? "btn btn-primary" : "btn"}
            aria-pressed={d === days}
            onClick={() => onDays(d)}
            data-testid={`ads-ov-days-${d}`}
          >
            {t("adsov.period.option", { days: d })}
          </button>
        ))}
      </div>
      {report.campaigns.length > 0 && (
        <div role="group" aria-label={t("adsov.filter.label")} className="actions" data-testid="ads-ov-filter">
          {STATUS_FILTERS.map((f) => (
            <button
              key={f}
              type="button"
              className={f === filter ? "btn btn-primary" : "btn"}
              aria-pressed={f === filter}
              onClick={() => setFilter(f)}
              data-testid={`ads-ov-filter-${f}`}
            >
              {t(STATUS_FILTER_KEYS[f])} · {counts[f]}
            </button>
          ))}
        </div>
      )}
      {report.campaigns.length === 0 ? (
        <p data-testid="ads-ov-empty">{t("adsov.empty")}</p>
      ) : shown.length === 0 ? (
        <p className="notice" role="status" data-testid="ads-ov-filter-empty">
          {t("adsov.filter.empty")}{" "}
          <button type="button" className="btn btn-small" onClick={() => setFilter("all")} data-testid="ads-ov-filter-show-all">
            {t("adsov.filter.showAll")}
          </button>
        </p>
      ) : (
        <>
        <CampaignCharts campaigns={shown} currency={currency} />
        <div className="table-wrap">
          <table className="table adsov-table" data-testid="ads-ov-table">
            <thead>
              <tr>
                <th scope="col">{t("adsov.col.name")}</th>
                <th scope="col">{t("adsov.col.status")}</th>
                <th scope="col">{t("adsov.col.objective")}</th>
                <th scope="col">{t("adsov.col.dates")}</th>
                <th scope="col">{t("adsov.col.budget")}</th>
                <th scope="col">{t("adsov.col.spend")}</th>
                <th scope="col">{t("adsov.col.reach")}</th>
                <th scope="col">{t("adsov.col.meta")}</th>
                <th scope="col">{t("adsov.col.ours")}</th>
                <th scope="col">{t("adsov.col.revenue")}</th>
                <th scope="col">{t("adsov.col.roas")}</th>
                <th scope="col">{t("adsov.col.flags")}</th>
              </tr>
            </thead>
            <tbody>
              {shown.map((c) => (
                <CampaignRows key={c.id} c={c} currency={currency} open={openIds.has(c.id)} onToggle={() => toggle(c.id)} />
              ))}
            </tbody>
          </table>
        </div>
        </>
      )}
      {report.truncated && (
        <p className="notice" role="status" data-testid="ads-ov-truncated">
          {t("adsov.truncated")}
        </p>
      )}
      <h3>{t("adsov.rec.title")}</h3>
      <p data-testid="ads-ov-rec-counts">
        {t("adsov.rec.counts", { total: formatNumber(rec.orders_total, locale), tagged: formatNumber(rec.orders_tagged, locale), untagged: formatNumber(rec.orders_untagged, locale) })}
      </p>
      <p data-testid="ads-ov-rec-unmatched">{t("adsov.rec.unmatched", { orders: formatNumber(rec.unmatched_meta.orders, locale) })}</p>
    </section>
  );
}

function UtmBlock() {
  const { t } = useI18n();
  const [note, setNote] = useState<CopyNote>(null);
  return (
    <section aria-labelledby="adsov-utm" data-testid="ads-ov-utm">
      <h2 id="adsov-utm">{t("adsov.utm.title")}</h2>
      <p>{t("adsov.utm.text")}</p>
      <pre className="mono adsov-utm-template" tabIndex={0} data-testid="ads-ov-utm-template">
        {UTM_TEMPLATE}
      </pre>
      <p className="actions">
        <button
          type="button"
          className="btn"
          onClick={() => void copyText(UTM_TEMPLATE, t("adsov.utm.copied"), t("adsov.utm.copyFailed"), setNote)}
          data-testid="ads-ov-utm-copy"
        >
          {t("adsov.utm.copy")}
        </button>
      </p>
      {note !== null && (
        <p className={note.bad ? "notice notice-bad" : "notice notice-ok"} role={note.bad ? "alert" : "status"} data-testid="ads-ov-utm-note">
          {note.text}
        </p>
      )}
    </section>
  );
}

/** The page without queries: it shows exactly what it is given. */
export function AdsOverviewView(p: AdsOverviewViewProps) {
  const { t } = useI18n();
  const unavailable = isUnavailable(p.summaryError) || isUnavailable(p.reportError);
  if (unavailable) {
    return (
      <div className="notice" role="status" data-testid="ads-ov-unavailable">
        <p>
          <strong>{t("adsov.unavailable.title")}</strong>
        </p>
        <p>{t("adsov.unavailable.text")}</p>
        {p.renderMetaLink?.(t("adsov.unavailable.cta"))}
      </div>
    );
  }
  const loading = p.summaryLoading || p.reportLoading;
  return (
    <>
      {loading && <Loading label={t("adsov.loading")} />}
      {p.summaryError !== null && p.summaryError !== undefined && <ErrorNotice error={p.summaryError} testId="ads-ov-summary-error" />}
      {p.summary !== undefined && <SummaryBlock summary={p.summary} />}
      {p.reportError !== null && p.reportError !== undefined && <ErrorNotice error={p.reportError} testId="ads-ov-report-error" />}
      {p.report !== undefined && <ReportBlock report={p.report} days={p.days} onDays={p.onDays} />}
      {p.report !== undefined && <UtmBlock />}
    </>
  );
}

export function AdsOverviewBody({ orgId }: { orgId: string }) {
  const { t } = useI18n();
  const [days, setDays] = useState<MetaAdsDays>(30);
  const summary = useQuery({ queryKey: ["metaAdsSummary", orgId], queryFn: () => fetchMetaAdsSummary(orgId), retry: false, staleTime: 60_000 });
  const report = useQuery({ queryKey: ["metaAds", orgId, days], queryFn: () => fetchMetaAds(orgId, days), retry: false, staleTime: 60_000, placeholderData: (prev) => prev });
  return (
    <section aria-labelledby="adsov-title" data-testid="ads-overview">
      <div className="screen-head">
        <h1 id="adsov-title">{t("adsov.title")}</h1>
        <ScreenHelp screenId="adsOverview" />
      </div>
      <p>{t("adsov.intro")}</p>
      <AdsOverviewView
        summary={summary.data}
        summaryError={summary.error}
        summaryLoading={summary.isLoading}
        report={report.data}
        reportError={report.error}
        reportLoading={report.isLoading}
        days={days}
        onDays={setDays}
        renderMetaLink={(label) => (
          <p>
            <Link to="/o/$orgId/ads/meta" params={{ orgId }} search={{}} className="btn btn-primary" data-testid="ads-ov-meta-link">
              {label}
            </Link>
          </p>
        )}
      />
    </section>
  );
}

export function AdsOverviewScreen() {
  const { t } = useI18n();
  const { orgId, access } = useOrg();
  if (!access.can("org.update")) {
    return (
      <section aria-labelledby="adsov-title" data-testid="ads-overview-owner-only">
        <h1 id="adsov-title">{t("adsov.title")}</h1>
        <p className="notice" role="status">
          <strong>{t("meta.ownerOnly.title")}</strong> {t("meta.ownerOnly.text")}
        </p>
      </section>
    );
  }
  return <AdsOverviewBody orgId={orgId} />;
}
