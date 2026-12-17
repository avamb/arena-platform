/**
 * The orders of the shop (spec 47, section 6): filter by status, search by
 * number, e-mail or name, and by period. Newest first, 50 at a time.
 *
 * Only the status goes into the address. The text a person searches for (a
 * buyer's e-mail or name) never does: the address is written by every proxy
 * log (review finding L5 of the ticket orders). The list itself is read with
 * POST .../shop/orders/search, the filters in the JSON body (SA-17), and the
 * days of the period are the days of the SHOP's time zone, sent as RFC 3339
 * instants (SA-25).
 */
import { useState, type FormEvent } from "react";
import { useNavigate, useSearch } from "@tanstack/react-router";
import { useInfiniteQuery, useQuery } from "@tanstack/react-query";
import { NoShopAccess, ShopNav } from "@/components/ShopNav";
import { ShopOrderTabs } from "@/components/ShopOrderTabs";
import { ShopOrdersTable } from "@/components/ShopOrdersTable";
import { ShopPurchasesExport } from "@/components/ShopPurchasesExport";
import { Empty, ErrorBox, Loading } from "@/components/ui";
import { fetchShopOrderCounts, fetchShopSettings, searchShopOrders } from "@/lib/api/shopApi";
import { formatNumber } from "@/lib/format";
import { useI18n, type MessageKey } from "@/lib/i18n";
import { EMPTY_FILTERS, SHOP_ORDER_STATUSES, activeOrderTab, isShopOrderStatus, ordersSearchBody, shopTimeZone, uniqueById, type OrderTab, type ShopOrdersFilters } from "@/lib/shop";
import { FULFILLMENT_STEPS, isFulfillmentStep, stepCount, stepLabelKey } from "@/lib/shopFulfillment";
import { useOrg } from "@/screens/OrgLayout";

export const SHOP_ORDERS_PAGE_SIZE = 50;

export function ShopOrdersScreen() {
  const { t, locale } = useI18n();
  const { orgId, access } = useOrg();
  const search = useSearch({ from: "/o/$orgId/shop/orders" });
  const navigate = useNavigate({ from: "/o/$orgId/shop/orders" });
  const canRead = access.can("shop.read");
  const [applied, setApplied] = useState<Omit<ShopOrdersFilters, "status" | "view" | "step">>({ q: "", from: "", to: "" });
  const [draft, setDraft] = useState(applied);
  const filters: ShopOrdersFilters = { ...EMPTY_FILTERS, ...applied, status: search.status ?? "", view: search.view ?? "", step: search.step ?? "" };
  const tab = activeOrderTab(filters.view);

  // The shop's country sets the zone of every time on the screen, and the days of the period.
  const settings = useQuery({ queryKey: ["shopSettings", orgId], queryFn: () => fetchShopSettings(orgId), enabled: canRead });
  const zone = shopTimeZone(settings.data?.country_iso2);
  const orders = useInfiniteQuery({
    queryKey: ["shopOrders", orgId, filters, zone],
    initialPageParam: 0,
    queryFn: ({ pageParam }) => searchShopOrders(orgId, ordersSearchBody(filters, SHOP_ORDERS_PAGE_SIZE, pageParam, zone)),
    getNextPageParam: (last) => last.next_offset ?? undefined,
    // A period is read in the shop's zone: wait for the settings (or their failure) before asking for one.
    enabled: canRead && (!settings.isLoading || (filters.from === "" && filters.to === "")),
  });
  // The numbers on the tabs. The card's actions refresh them (a shipped order leaves "To ship").
  const counts = useQuery({ queryKey: ["shopOrderCounts", orgId], queryFn: () => fetchShopOrderCounts(orgId), enabled: canRead, refetchOnWindowFocus: true });

  if (!canRead) return <NoShopAccess />;
  const rows = uniqueById(orders.data?.pages ?? []);
  const filtered = filters.status !== "" || filters.view !== "" || filters.step !== "" || filters.q.trim() !== "" || filters.from !== "" || filters.to !== "";
  const pickTab = (next: OrderTab) => void navigate({ search: next === "all" ? {} : { view: next } });
  const stepNumber = (s: (typeof FULFILLMENT_STEPS)[number]) => stepCount(s, counts.data);
  const emptyText = filters.view === "to_ship" && !filters.q.trim() && filters.status === "" ? t("shop.orders.emptyToShip") : filtered ? t("shop.orders.emptySearch") : t("shop.orders.empty");

  const onSearch = (e: FormEvent) => {
    e.preventDefault();
    setApplied({ q: draft.q.trim(), from: draft.from, to: draft.to });
  };
  const reset = () => {
    const empty = { q: "", from: "", to: "" };
    setDraft(empty);
    setApplied(empty);
    void navigate({ search: {} });
  };

  return (
    <section className="shop-page" aria-labelledby="shop-orders-title">
      <h1 id="shop-orders-title">{t("shop.orders.title")}</h1>
      <ShopNav orgId={orgId} />
      <ShopPurchasesExport key={orgId} orgId={orgId} timezone={counts.data?.timezone ?? settings.data?.timezone ?? undefined} loading={counts.isPending} />
      <ShopOrderTabs active={tab} counts={counts.data} onPick={pickTab} />
      <form className="shop-filters" role="search" onSubmit={onSearch} data-testid="shop-orders-filters">
        <div>
          <label htmlFor="shop-orders-status">{t("shop.orders.f.status")}</label>
          <select
            id="shop-orders-status"
            value={filters.status}
            onChange={(e) => void navigate({ search: { status: isShopOrderStatus(e.target.value) ? e.target.value : undefined, step: search.step } })}
            data-testid="shop-orders-status"
          >
            <option value="">{t("shop.orders.f.all")}</option>
            {SHOP_ORDER_STATUSES.map((s) => (
              <option key={s} value={s}>
                {t(`shop.order.status.${s}` as MessageKey)}
              </option>
            ))}
          </select>
        </div>
        <div>
          <label htmlFor="shop-orders-step">{t("shop.orders.f.step")}</label>
          <select
            id="shop-orders-step"
            value={filters.step}
            onChange={(e) => void navigate({ search: { ...search, step: isFulfillmentStep(e.target.value) ? e.target.value : undefined } })}
            data-testid="shop-orders-step"
          >
            <option value="">{t("shop.orders.f.allSteps")}</option>
            {FULFILLMENT_STEPS.map((s) => {
              const n = stepNumber(s);
              const label = t(stepLabelKey(s));
              return (
                <option key={s} value={s}>
                  {n === null ? label : t("shop.orders.tabCount", { label, count: formatNumber(n, locale) })}
                </option>
              );
            })}
          </select>
        </div>
        <div>
          <label htmlFor="shop-orders-q">{t("shop.orders.f.search")}</label>
          <input
            id="shop-orders-q"
            type="search"
            value={draft.q}
            maxLength={200}
            autoComplete="off"
            onChange={(e) => setDraft({ ...draft, q: e.target.value })}
            data-testid="shop-orders-q"
          />
        </div>
        <div>
          <label htmlFor="shop-orders-from">{t("shop.orders.f.from")}</label>
          <input id="shop-orders-from" type="date" value={draft.from} onChange={(e) => setDraft({ ...draft, from: e.target.value })} data-testid="shop-orders-from" />
        </div>
        <div>
          <label htmlFor="shop-orders-to">{t("shop.orders.f.to")}</label>
          <input id="shop-orders-to" type="date" value={draft.to} onChange={(e) => setDraft({ ...draft, to: e.target.value })} data-testid="shop-orders-to" />
        </div>
        <div className="shop-filters-actions">
          <button type="submit" className="btn btn-primary" data-testid="shop-orders-apply">
            {t("shop.orders.f.apply")}
          </button>
          {filtered && (
            <button type="button" className="btn" onClick={reset} data-testid="shop-orders-reset">
              {t("shop.orders.f.reset")}
            </button>
          )}
        </div>
      </form>
      {/* Pending also covers the moment the list waits for the shop's settings (a period is read in the shop's zone). */}
      {orders.isPending && !orders.isError && <Loading />}
      {orders.error !== null && (
        <ErrorBox error={orders.error} onRetry={() => void (orders.isFetchNextPageError ? orders.fetchNextPage() : orders.refetch())} />
      )}
      {orders.data !== undefined && rows.length === 0 && <Empty>{emptyText}</Empty>}
      {rows.length > 0 && (
        <>
          <ShopOrdersTable orgId={orgId} orders={rows} country={settings.data?.country_iso2} />
          <p className="muted" role="status" aria-live="polite" data-testid="shop-orders-count">
            {t("shop.orders.count", { shown: formatNumber(rows.length, locale) })}
          </p>
        </>
      )}
      {orders.hasNextPage && (
        <button type="button" className="btn" disabled={orders.isFetchingNextPage} onClick={() => void orders.fetchNextPage()} data-testid="shop-orders-more">
          {orders.isFetchingNextPage ? t("shop.orders.loadingMore") : t("shop.orders.more")}
        </button>
      )}
    </section>
  );
}
