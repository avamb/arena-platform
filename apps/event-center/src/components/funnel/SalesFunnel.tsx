import { useRef, useState } from "react";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { fetchEventFunnel, fetchOrgFunnel } from "@/lib/api/endpoints";
import type { SalesFunnelMoney, SalesFunnelResponse } from "@/lib/api/types";
import { formatDateTime, formatMoney, formatNumber } from "@/lib/format";
import { useI18n, type MessageKey } from "@/lib/i18n";
import {
  deliveryRows,
  formatShare,
  funnelRows,
  isEmptyFunnel,
  lastDays,
  paidBySource,
  sourceColumns,
  sourceDisplayName,
  sourceRows,
  visibleFunnel,
  type DeliveryCounts,
  type FunnelRow,
} from "@/lib/salesFunnel";
import { Empty, ErrorBox, Loading } from "@/components/ui";
import { Bars } from "./Bars";
import { OutboundClicks } from "./OutboundClicks";
import "./funnel.css";

/**
 * "Sales funnel" of an event, or of the whole organization when no event is given
 * (spec 50, A7): how far buyers got, from seeing the event to paying, with where
 * they came from. The browser steps are anonymous counters of the widget and the
 * pages, the server steps are counted from the orders. The view counters are a
 * guide, not proof for an advertising account, and the screen says so. A step a
 * site never sends is left out instead of showing a zero.
 *
 * Sites that sell through the plugin have no browser steps: they are listed
 * apart and start at the chosen seats, instead of showing zeros that look like
 * a failure.
 */
export function SalesFunnel({
  orgId,
  eventId,
}: {
  orgId: string;
  eventId?: string;
}) {
  const { t, locale } = useI18n();
  const [from, setFrom] = useState("");
  const [to, setTo] = useState("");
  const [sessionId, setSessionId] = useState("");

  // The picker must not empty while the next window loads.
  const lastSessions = useRef<SalesFunnelResponse["sessions"]>([]);
  const queryClient = useQueryClient();
  const queryKey =
    eventId === undefined
      ? ["orgFunnel", orgId, from, to]
      : ["eventFunnel", orgId, eventId, from, to, sessionId];
  const load = (refreshNames: boolean) =>
    eventId === undefined
      ? fetchOrgFunnel(orgId, { from, to, refreshNames })
      : fetchEventFunnel(orgId, eventId, { from, to, sessionId, refreshNames });
  const funnel = useQuery({
    queryKey,
    queryFn: () => load(false),
    retry: false,
  });
  const [refreshing, setRefreshing] = useState(false);
  const refreshNames = async () => {
    setRefreshing(true);
    try {
      queryClient.setQueryData(queryKey, await load(true));
    } catch {
      // Best effort: the funnel on screen stays as it was.
    } finally {
      setRefreshing(false);
    }
  };

  const n = (v: number) => formatNumber(v, locale);
  const stepLabel = (step: string) => {
    const text = t(`funnel.step.${step}` as MessageKey) as string | undefined;
    return typeof text === "string" && text !== "" ? text : step;
  };
  const money = (list: readonly SalesFunnelMoney[]) =>
    list.length === 0
      ? "—"
      : list
          .map((m) => formatMoney(m.amount_minor, m.currency, locale))
          .join(" + ");

  const preset = (days: number) => {
    // The venue's days, not the browser's: the API reads from and to in the venue's zone.
    const w = lastDays(days, new Date(), funnel.data?.timezone);
    setFrom(w.from);
    setTo(w.to);
  };

  const stepList = (rows: readonly FunnelRow[], testId: string) => (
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
              {r.count === null ? "—" : n(r.count)}
            </strong>
            {r.suspect > 0 && (
              <span className="card-meta">
                {t("funnel.suspect", { count: n(r.suspect) })}
              </span>
            )}
          </p>
          <div className="funnel-bar-track" aria-hidden="true">
            <div className="funnel-bar" style={{ width: `${r.bar}%` }} />
          </div>
        </li>
      ))}
    </ol>
  );

  const counts = (
    c: DeliveryCounts | null,
    label: string,
    field: "sent" | "failed" | "pending",
    provider: string,
  ) => (
    <td
      data-label={`${provider} · ${label}`}
      className={
        field === "failed" && c !== null && c.failed > 0
          ? "funnel-failed"
          : undefined
      }
    >
      {c === null
        ? "—"
        : field === "failed" && c.failed > 0
          ? `⚠ ${n(c.failed)}`
          : n(c[field])}
    </td>
  );

  const data = funnel.data;
  if (data !== undefined) lastSessions.current = data.sessions;
  const rows = data === undefined ? [] : sourceRows(data.sources);
  const columns = sourceColumns(rows);
  const paid = paidBySource(rows);
  const visible = data === undefined ? null : visibleFunnel(data.steps);
  const deliveries = deliveryRows(data?.deliveries);
  const anySkipped = deliveries.some(
    (d) => (d.meta?.skipped ?? 0) > 0 || (d.ga4?.skipped ?? 0) > 0,
  );
  const kindLabel = (kind: string) => {
    const key = `funnel.kind.${kind}` as MessageKey;
    // An unknown kind has no text: the catalog answers nothing, and the name is shown as it came.
    const text = t(key) as string | undefined;
    return typeof text === "string" && text !== "" ? text : kind;
  };

  return (
    <div data-testid="sales-funnel">
      <p className="card-meta">{t("funnel.note")}</p>

      <form
        className="funnel-filters"
        onSubmit={(e) => e.preventDefault()}
        data-testid="funnel-filters"
      >
        {eventId !== undefined && (
          <div>
            <label htmlFor="funnel-session">{t("funnel.session")}</label>
            <select
              id="funnel-session"
              value={sessionId}
              onChange={(e) => setSessionId(e.target.value)}
              data-testid="funnel-session"
            >
              <option value="">{t("funnel.allSessions")}</option>
              {/* Each date on the clock of its own venue. The list comes with the answer, so a screen that
                changes the session keeps showing the list it had. */}
              {(funnel.data?.sessions ?? lastSessions.current).map((s) => (
                <option key={s.id} value={s.id}>
                  {formatDateTime(s.start_at, s.timezone, locale)}
                </option>
              ))}
            </select>
          </div>
        )}
        <div>
          <label htmlFor="funnel-from">{t("funnel.from")}</label>
          <input
            id="funnel-from"
            type="date"
            value={from}
            onChange={(e) => setFrom(e.target.value)}
            data-testid="funnel-from"
          />
        </div>
        <div>
          <label htmlFor="funnel-to">{t("funnel.to")}</label>
          <input
            id="funnel-to"
            type="date"
            value={to}
            onChange={(e) => setTo(e.target.value)}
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
            onClick={() => preset(d)}
            data-testid={`funnel-preset-${d}`}
          >
            {d === 1 ? t("funnel.today") : t("funnel.lastDays", { days: d })}
          </button>
        ))}
      </div>

      {funnel.isLoading && <Loading />}
      {funnel.error !== null && (
        <ErrorBox error={funnel.error} onRetry={() => void funnel.refetch()} />
      )}

      {data !== undefined && (
        <>
          <p className="card-meta" data-testid="funnel-window">
            {t("funnel.window", { from: data.from, to: data.to })}
          </p>

          {isEmptyFunnel(data) ? (
            <Empty>{t("funnel.empty")}</Empty>
          ) : (
            <>
              <section aria-labelledby="funnel-steps-title">
                <h2 id="funnel-steps-title">{t("funnel.stepsTitle")}</h2>
                {data.session_id !== null && (
                  <p className="card-meta">{t("funnel.viewOneSession")}</p>
                )}
                {visible?.browserHidden === true && (
                  <p className="card-meta" data-testid="funnel-no-browser">
                    {t("funnel.noBrowser")}
                  </p>
                )}
                {stepList(visible?.rows ?? [], "funnel-main")}
                <p data-testid="funnel-revenue">
                  <span>{t("funnel.revenue")}: </span>
                  <strong>{money(data.revenue)}</strong>
                </p>
              </section>

              {rows.length > 0 && (
                <section aria-labelledby="funnel-sources-title">
                  <h2 id="funnel-sources-title">{t("funnel.sources")}</h2>
                  {rows.some((r) => /^[0-9]+$/.test(r.campaign) && !r.campaignName) && (
                    <p>
                      <button
                        type="button"
                        className="btn"
                        data-testid="funnel-refresh-names"
                        disabled={refreshing}
                        onClick={() => void refreshNames()}
                      >
                        {t("funnel.refreshNames")}
                      </button>
                    </p>
                  )}
                  <p className="card-meta" data-testid="funnel-traffic-summary">
                    {t("funnel.traffic.summary", {
                      ad: n(data.traffic_summary?.ad_views ?? 0),
                      meta: n(data.traffic_summary?.meta_unlabeled_views ?? 0),
                      other: n(data.traffic_summary?.other_views ?? 0),
                    })}
                  </p>
                  {paid.length > 0 && (
                    <>
                      <h3>{t("funnel.paidBySource")}</h3>
                      <Bars
                        testId="funnel-paid-by-source"
                        groups={paid.map((p) => ({
                          id: p.direct ? "direct" : `s:${p.name}`,
                          name: p.direct ? t("funnel.direct") : p.name || "—",
                          bars: [{ series: 0, value: p.paid, text: n(p.paid) }],
                        }))}
                      />
                    </>
                  )}
                  <div className="table-wrap">
                    <table className="table funnel-sources">
                      <thead>
                        <tr>
                          <th scope="col">{t("funnel.col.source")}</th>
                          <th scope="col">{t("funnel.col.campaign")}</th>
                          {columns.map((s) => (
                            <th key={s} scope="col">
                              {stepLabel(s)}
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
                            {columns.map((s) => (
                              <td key={s} data-label={stepLabel(s)}>
                                {n(r.counts[s] ?? 0)}
                              </td>
                            ))}
                          </tr>
                        ))}
                      </tbody>
                    </table>
                  </div>
                </section>
              )}

              {data.sales_links.length > 0 && (
                <section aria-labelledby="funnel-links-title">
                  <h2 id="funnel-links-title">{t("funnel.links")}</h2>
                  <div className="table-wrap">
                    <table className="table">
                      <thead>
                        <tr>
                          <th scope="col">{t("funnel.col.link")}</th>
                          <th scope="col">{stepLabel("checkout_start")}</th>
                          <th scope="col">{stepLabel("paid")}</th>
                          <th scope="col">{t("funnel.revenue")}</th>
                        </tr>
                      </thead>
                      <tbody>
                        {data.sales_links.map((l) => (
                          <tr key={l.sales_link_id} data-testid="funnel-link">
                            <th scope="row" data-label={t("funnel.col.link")}>
                              {l.label ?? l.code ?? l.sales_link_id}
                            </th>
                            <td data-label={stepLabel("checkout_start")}>
                              {n(l.checkout_start)}
                            </td>
                            <td data-label={stepLabel("paid")}>{n(l.paid)}</td>
                            <td data-label={t("funnel.revenue")}>
                              {money(l.revenue)}
                            </td>
                          </tr>
                        ))}
                      </tbody>
                    </table>
                  </div>
                </section>
              )}

              {data.gateway !== null && (
                <section
                  aria-labelledby="funnel-gateway-title"
                  data-testid="funnel-gateway"
                >
                  <h2 id="funnel-gateway-title">{t("funnel.gateway.title")}</h2>
                  <p className="card-meta">{t("funnel.gateway.note")}</p>
                  {stepList(
                    funnelRows(data.gateway.steps),
                    "funnel-gateway-steps",
                  )}
                  <p>
                    <span>{t("funnel.revenue")}: </span>
                    <strong>{money(data.gateway.revenue)}</strong>
                  </p>
                </section>
              )}

              <section
                aria-labelledby="funnel-delivery-title"
                data-testid="funnel-deliveries"
              >
                <h2 id="funnel-delivery-title">{t("funnel.delivery.title")}</h2>
                <p className="card-meta">{t("funnel.delivery.note")}</p>
                {deliveries.length === 0 ? (
                  <p data-testid="funnel-deliveries-empty">
                    {t("funnel.delivery.empty")}
                  </p>
                ) : (
                  <div className="table-wrap">
                    <table className="table funnel-deliveries">
                      <thead>
                        <tr>
                          <th scope="col" rowSpan={2}>
                            {t("funnel.delivery.col.event")}
                          </th>
                          <th scope="colgroup" colSpan={3}>
                            Meta
                          </th>
                          <th scope="colgroup" colSpan={3}>
                            GA4
                          </th>
                          {anySkipped && (
                            <th scope="col" rowSpan={2}>
                              {t("funnel.delivery.col.skipped")}
                            </th>
                          )}
                        </tr>
                        <tr>
                          {["Meta", "GA4"].flatMap((p) => [
                            <th key={`${p}s`} scope="col">
                              {t("funnel.delivery.col.sent")}
                            </th>,
                            <th key={`${p}f`} scope="col">
                              {t("funnel.delivery.col.failed")}
                            </th>,
                            <th key={`${p}p`} scope="col">
                              {t("funnel.delivery.col.pending")}
                            </th>,
                          ])}
                        </tr>
                      </thead>
                      <tbody>
                        {deliveries.map((d) => (
                          <tr
                            key={d.kind}
                            data-testid="funnel-delivery"
                            data-kind={d.kind}
                          >
                            <th
                              scope="row"
                              data-label={t("funnel.delivery.col.event")}
                            >
                              {kindLabel(d.kind)}
                            </th>
                            {counts(
                              d.meta,
                              t("funnel.delivery.col.sent"),
                              "sent",
                              "Meta",
                            )}
                            {counts(
                              d.meta,
                              t("funnel.delivery.col.failed"),
                              "failed",
                              "Meta",
                            )}
                            {counts(
                              d.meta,
                              t("funnel.delivery.col.pending"),
                              "pending",
                              "Meta",
                            )}
                            {counts(
                              d.ga4,
                              t("funnel.delivery.col.sent"),
                              "sent",
                              "GA4",
                            )}
                            {counts(
                              d.ga4,
                              t("funnel.delivery.col.failed"),
                              "failed",
                              "GA4",
                            )}
                            {counts(
                              d.ga4,
                              t("funnel.delivery.col.pending"),
                              "pending",
                              "GA4",
                            )}
                            {anySkipped && (
                              <td data-label={t("funnel.delivery.col.skipped")}>
                                {[
                                  (d.meta?.skipped ?? 0) > 0
                                    ? `Meta ${n(d.meta?.skipped ?? 0)}`
                                    : "",
                                  (d.ga4?.skipped ?? 0) > 0
                                    ? `GA4 ${n(d.ga4?.skipped ?? 0)}`
                                    : "",
                                ]
                                  .filter((x) => x !== "")
                                  .join(", ") || "—"}
                              </td>
                            )}
                          </tr>
                        ))}
                      </tbody>
                    </table>
                  </div>
                )}
              </section>
            </>
          )}
          {eventId !== undefined && (
            <OutboundClicks
              orgId={orgId}
              eventId={eventId}
              from={from}
              to={to}
            />
          )}
        </>
      )}
    </div>
  );
}
