import { useState } from "react";
import { useQuery } from "@tanstack/react-query";
import { Empty, ErrorBox, Loading } from "@/components/ui";
import { fetchShopFunnel } from "@/lib/api/endpoints";
import { formatNumber } from "@/lib/format";
import { useI18n, type MessageKey } from "@/lib/i18n";
import { funnelRows, lastDays } from "@/lib/salesFunnel";
import {
  browserCoverage,
  isEmptyShopFunnel,
  SHOP_FUNNEL_STEPS,
  shopSourceRows,
  type ShopSourceRow,
} from "@/lib/shopFunnel";
import {
  moneyList,
  PeriodFilter,
  RefreshNamesButton,
  SourcesTable,
  StepList,
  useRefreshNames,
  type SourceColumn,
} from "./shared";

/**
 * "Shop funnel": from opening the shop to a paid order, with where buyers came
 * from and what each product got. A count the API does not know is shown as
 * "no data", never as a zero.
 */
export function ShopFunnel({ orgId }: { orgId: string }) {
  const { t, locale } = useI18n();
  const [from, setFrom] = useState("");
  const [to, setTo] = useState("");
  const queryKey = ["shopFunnel", orgId, from, to];
  const load = (refreshNames: boolean) =>
    fetchShopFunnel(orgId, { from, to, refreshNames });
  const funnel = useQuery({
    queryKey,
    queryFn: () => load(false),
    retry: false,
  });
  const { refreshing, refreshNames } = useRefreshNames(queryKey, () =>
    load(true),
  );

  const noData = t("shop.funnel.noData");
  const figure = (v: number | null) =>
    v === null ? noData : formatNumber(v, locale);
  const stepLabel = (step: string) => {
    const text = t(`shop.funnel.step.${step}` as MessageKey) as
      | string
      | undefined;
    return typeof text === "string" && text !== "" ? text : step;
  };
  const preset = (days: number) => {
    // The shop's days, not the browser's: the API reads from and to in the shop's zone.
    const w = lastDays(days, new Date(), funnel.data?.timezone);
    setFrom(w.from);
    setTo(w.to);
  };

  const data = funnel.data;
  const coverage = data === undefined ? null : browserCoverage(data);
  const rows = data === undefined ? [] : shopSourceRows(data.sources);
  const columns: SourceColumn<ShopSourceRow>[] = [
    // The paid step is the column of paid orders.
    ...SHOP_FUNNEL_STEPS.filter((s) => s !== "paid").map((s) => ({
      key: s,
      label: stepLabel(s),
      cell: (r: ShopSourceRow) => figure(r.counts[s] ?? null),
    })),
    {
      key: "paid_orders",
      label: t("shop.funnel.paidOrders"),
      cell: (r) => figure(r.paidOrders),
    },
    {
      key: "revenue",
      label: t("shop.funnel.revenue"),
      cell: (r) => moneyList(r.revenue, locale),
    },
  ];

  return (
    <div data-testid="shop-funnel">
      <p className="card-meta">{t("shop.funnel.note")}</p>
      <PeriodFilter
        from={from}
        to={to}
        onFrom={setFrom}
        onTo={setTo}
        onPreset={preset}
      />

      {funnel.isLoading && <Loading />}
      {funnel.error !== null && (
        <ErrorBox error={funnel.error} onRetry={() => void funnel.refetch()} />
      )}

      {data !== undefined && (
        <>
          <p className="card-meta" data-testid="funnel-window">
            {t("funnel.window", { from: data.from, to: data.to })}
          </p>
          {coverage !== null && (
            <p className="notice" data-testid="shop-funnel-coverage">
              {coverage === "none"
                ? t("shop.funnel.browserNone")
                : t("shop.funnel.browserPartial", {
                    date: data.browser_since ?? "",
                  })}
            </p>
          )}

          {isEmptyShopFunnel(data) ? (
            <Empty>{t("shop.funnel.empty")}</Empty>
          ) : (
            <>
              <section aria-labelledby="shop-funnel-steps-title">
                <h2 id="shop-funnel-steps-title">
                  {t("shop.funnel.stepsTitle")}
                </h2>
                <StepList
                  rows={funnelRows(data.steps)}
                  testId="funnel-main"
                  stepLabel={stepLabel}
                  noData={noData}
                />
                <p data-testid="shop-funnel-paid-orders">
                  <span>{t("shop.funnel.paidOrders")}: </span>
                  <strong>{formatNumber(data.paid_orders, locale)}</strong>
                </p>
                <p data-testid="funnel-revenue">
                  <span>{t("shop.funnel.revenue")}: </span>
                  <strong>{moneyList(data.revenue, locale)}</strong>
                </p>
              </section>

              {rows.length > 0 && (
                <section aria-labelledby="shop-funnel-sources-title">
                  <h2 id="shop-funnel-sources-title">{t("funnel.sources")}</h2>
                  <RefreshNamesButton
                    rows={rows}
                    refreshing={refreshing}
                    onRefresh={() => void refreshNames()}
                  />
                  {data.traffic_summary !== null && (
                    <p
                      className="card-meta"
                      data-testid="funnel-traffic-summary"
                    >
                      {t("funnel.traffic.summary", {
                        ad: figure(data.traffic_summary.ad_views),
                        meta: figure(data.traffic_summary.meta_unlabeled_views),
                        other: figure(data.traffic_summary.other_views),
                      })}
                    </p>
                  )}
                  <SourcesTable orgId={orgId} rows={rows} columns={columns} />
                </section>
              )}

              {data.products.length > 0 && (
                <section aria-labelledby="shop-funnel-products-title">
                  <h2 id="shop-funnel-products-title">
                    {t("shop.funnel.products")}
                  </h2>
                  <div className="table-wrap">
                    <table className="table">
                      <thead>
                        <tr>
                          <th scope="col">{t("shop.funnel.col.product")}</th>
                          <th scope="col">{stepLabel("product_view")}</th>
                          <th scope="col">{stepLabel("add_to_cart")}</th>
                          <th scope="col">{t("shop.funnel.paidOrders")}</th>
                        </tr>
                      </thead>
                      <tbody>
                        {data.products.map((p) => (
                          <tr
                            key={p.product_id}
                            data-testid="shop-funnel-product"
                          >
                            <th
                              scope="row"
                              data-label={t("shop.funnel.col.product")}
                            >
                              {p.title || p.slug}
                            </th>
                            <td data-label={stepLabel("product_view")}>
                              {figure(p.product_view)}
                            </td>
                            <td data-label={stepLabel("add_to_cart")}>
                              {figure(p.add_to_cart)}
                            </td>
                            <td data-label={t("shop.funnel.paidOrders")}>
                              {figure(p.paid)}
                            </td>
                          </tr>
                        ))}
                      </tbody>
                    </table>
                  </div>
                </section>
              )}
            </>
          )}
        </>
      )}
    </div>
  );
}
