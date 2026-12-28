/**
 * The pieces both funnels draw: the period filter, the step list with bars and
 * transitions, the sources table. The ticket funnel (SalesFunnel) and the shop
 * funnel (ShopFunnel) look the same because they use these.
 */
import { useState, type ReactNode } from "react";
import { useQueryClient, type QueryKey } from "@tanstack/react-query";
import { formatMoney, formatNumber } from "@/lib/format";
import { useI18n } from "@/lib/i18n";
import {
  formatShare,
  sourceDisplayName,
  type FunnelRow,
  type SourceRow,
} from "@/lib/salesFunnel";
import "./funnel.css";

/** The sums of each currency joined, "—" when nothing was paid. */
export function moneyList(
  list: readonly { amount_minor: number; currency: string }[],
  locale: string,
): string {
  return list.length === 0
    ? "—"
    : list
        .map((m) => formatMoney(m.amount_minor, m.currency, locale))
        .join(" + ");
}

/** "Refresh campaign names": the same window read again, best effort. */
export function useRefreshNames<T>(queryKey: QueryKey, load: () => Promise<T>) {
  const queryClient = useQueryClient();
  const [refreshing, setRefreshing] = useState(false);
  const refreshNames = async () => {
    setRefreshing(true);
    try {
      queryClient.setQueryData(queryKey, await load());
    } catch {
      // Best effort: the funnel on screen stays as it was.
    } finally {
      setRefreshing(false);
    }
  };
  return { refreshing, refreshNames };
}

/** From and to, and the presets today, 7, 30 and 90 days. `children` come first in the form. */
export function PeriodFilter({
  from,
  to,
  onFrom,
  onTo,
  onPreset,
  children,
}: {
  from: string;
  to: string;
  onFrom: (v: string) => void;
  onTo: (v: string) => void;
  onPreset: (days: number) => void;
  children?: ReactNode;
}) {
  const { t } = useI18n();
  return (
    <>
      <form
        className="funnel-filters"
        onSubmit={(e) => e.preventDefault()}
        data-testid="funnel-filters"
      >
        {children}
        <div>
          <label htmlFor="funnel-from">{t("funnel.from")}</label>
          <input
            id="funnel-from"
            type="date"
            value={from}
            onChange={(e) => onFrom(e.target.value)}
            data-testid="funnel-from"
          />
        </div>
        <div>
          <label htmlFor="funnel-to">{t("funnel.to")}</label>
          <input
            id="funnel-to"
            type="date"
            value={to}
            onChange={(e) => onTo(e.target.value)}
            data-testid="funnel-to"
          />
        </div>
      </form>
      <div className="funnel-presets">
        {[1, 7, 30, 90].map((d) => (
          <button
            key={d}
            type="button"
            className="btn"
            onClick={() => onPreset(d)}
            data-testid={`funnel-preset-${d}`}
          >
            {d === 1 ? t("funnel.today") : t("funnel.lastDays", { days: d })}
          </button>
        ))}
      </div>
    </>
  );
}

/**
 * The steps with their counts, shares and bars. A count that is null shows as
 * "—", or as `noData` without a bar when the screen gives that text.
 */
export function StepList({
  rows,
  testId,
  stepLabel,
  noData,
}: {
  rows: readonly FunnelRow[];
  testId: string;
  stepLabel: (step: string) => string;
  noData?: string;
}) {
  const { t, locale } = useI18n();
  return (
    <ol className="funnel-steps" data-testid={testId}>
      {rows.map((r, i) => (
        <li
          key={r.step}
          className="funnel-step"
          data-testid="funnel-step"
          data-step={r.step}
        >
          {i > 0 && r.share !== null && (
            <p
              className="funnel-transition card-meta"
              data-testid="funnel-transition"
            >
              {r.lost === null
                ? t("funnel.transitionNoLoss", {
                    share: formatShare(r.share, locale),
                  })
                : t("funnel.transition", {
                    share: formatShare(r.share, locale),
                    lost: r.lost,
                  })}
            </p>
          )}
          <p className="funnel-step-figures">
            <span className="funnel-step-name">{stepLabel(r.step)}</span>
            <strong data-testid="funnel-count">
              {r.count === null
                ? (noData ?? "—")
                : formatNumber(r.count, locale)}
            </strong>
            {r.suspect > 0 && (
              <span className="card-meta">
                {t("funnel.suspect", { count: formatNumber(r.suspect, locale) })}
              </span>
            )}
          </p>
          {(r.count !== null || noData === undefined) && (
            <div className="funnel-bar-track" aria-hidden="true">
              <div className="funnel-bar" style={{ width: `${r.bar}%` }} />
            </div>
          )}
        </li>
      ))}
    </ol>
  );
}

export type TrafficSource = Pick<
  SourceRow,
  "key" | "source" | "campaign" | "campaignName" | "direct" | "trafficKind"
>;

export interface SourceColumn<R> {
  readonly key: string;
  readonly label: string;
  readonly cell: (row: R) => ReactNode;
}

/** The button for campaigns that are still shown as a bare Meta id. */
export function RefreshNamesButton({
  rows,
  refreshing,
  onRefresh,
}: {
  rows: readonly TrafficSource[];
  refreshing: boolean;
  onRefresh: () => void;
}) {
  const { t } = useI18n();
  if (!rows.some((r) => /^[0-9]+$/.test(r.campaign) && !r.campaignName)) {
    return null;
  }
  return (
    <p>
      <button
        type="button"
        className="btn"
        data-testid="funnel-refresh-names"
        disabled={refreshing}
        onClick={onRefresh}
      >
        {t("funnel.refreshNames")}
      </button>
    </p>
  );
}

/** Source with the traffic kind, campaign with its name (the id in the title), then the screen's own columns. */
export function SourcesTable<R extends TrafficSource>({
  orgId,
  rows,
  columns,
}: {
  orgId: string;
  rows: readonly R[];
  columns: readonly SourceColumn<R>[];
}) {
  const { t } = useI18n();
  return (
    <div className="table-wrap">
      <table className="table funnel-sources">
        <thead>
          <tr>
            <th scope="col">{t("funnel.col.source")}</th>
            <th scope="col">{t("funnel.col.campaign")}</th>
            {columns.map((c) => (
              <th key={c.key} scope="col">
                {c.label}
              </th>
            ))}
          </tr>
        </thead>
        <tbody>
          {rows.map((r) => (
            <tr key={r.key} data-testid="funnel-source">
              <th scope="row" data-label={t("funnel.col.source")}>
                {r.direct ? t("funnel.direct") : sourceDisplayName(r.source)}{" "}
                <span
                  className="badge"
                  data-testid="funnel-traffic-kind"
                  data-kind={r.trafficKind}
                  title={
                    r.trafficKind === "meta_unlabeled"
                      ? t("funnel.traffic.metaUnlabeledHint")
                      : undefined
                  }
                >
                  {t(
                    r.trafficKind === "ad"
                      ? "funnel.traffic.ad"
                      : r.trafficKind === "meta_unlabeled"
                        ? "funnel.traffic.metaUnlabeled"
                        : "funnel.traffic.other",
                  )}
                </span>
              </th>
              <td data-label={t("funnel.col.campaign")}>
                <span className="funnel-campaign">
                  {r.campaignName ? (
                    <span title={r.campaign}>{r.campaignName}</span>
                  ) : (
                    r.campaign
                  )}
                  {r.trafficKind === "ad" && (
                    <>
                      {" "}
                      <a
                        href={`/o/${orgId}/ads/overview`}
                        data-testid="funnel-ads-link"
                      >
                        {t("funnel.traffic.adsLink")}
                      </a>
                    </>
                  )}
                </span>
              </td>
              {columns.map((c) => (
                <td key={c.key} data-label={c.label}>
                  {c.cell(r)}
                </td>
              ))}
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  );
}
