import { useState } from "react";
import { Link } from "@tanstack/react-router";
import { useInfiniteQuery } from "@tanstack/react-query";
import { searchShopOrders } from "@/lib/api/shopApi";
import { formatMoney } from "@/lib/format";
import { shopOrderNumber, uniqueById } from "@/lib/shop";
import { ErrorBox } from "@/components/ui";
import type { ShopOrder } from "@/lib/api/types";
import { ShopOrderStatusBadge } from "@/components/ShopOrdersTable";
import { isPickupShortage, ShortageActions } from "./ShopOrderScreen";
import { GuestListSubscription } from "@/components/GuestListSubscription";
import { useI18n } from "@/lib/i18n";
import { ScreenHelp } from "@/components/ScreenHelp";
import { useOrg } from "@/screens/OrgLayout";

export const SALES_BOT_URL = "https://t.me/ArenaSoldOutSalesBot";

function Shortages({ orgId, canDecide }: { orgId: string; canDecide: boolean }) {
  const { t, locale } = useI18n();
  const query = useInfiniteQuery({
    queryKey: ["shopShortages", orgId],
    initialPageParam: 0,
    queryFn: ({ pageParam }) => searchShopOrders(orgId, { status: "manual_review", limit: 50, offset: pageParam }),
    getNextPageParam: (page) => page.next_offset ?? undefined,
    refetchOnWindowFocus: true,
  });
  const [last, setLast] = useState<ShopOrder | null>(null);
  const orders = uniqueById(query.data?.pages ?? []).filter(isPickupShortage);
  if (query.isError) return <ErrorBox error={query.error} onRetry={() => void query.refetch()} />;
  if (!orders.length && !query.hasNextPage && !last) return null;
  return <section>
    <h2>{locale === "ru" ? "Не хватило товара после оплаты" : t("shop.order.review.reason.late_payment_no_stock")}</h2>
    {locale === "ru" && <details><summary>Что здесь?</summary>Здесь собраны заказы, по которым нужно решить, сможете ли вы выдать товар. Откройте заказ, чтобы проверить состав.</details>}
    {last && <p role="status">{shopOrderNumber(last.number)} · <ShopOrderStatusBadge status={last.status} shippedAt={last.shipped_at} /></p>}
    {orders.map(order => <article key={order.id}>
      <Link to="/o/$orgId/shop/orders/$orderId" params={{ orgId, orderId: order.id }}>
        {t("shop.order.title", { number: shopOrderNumber(order.number) })}
      </Link>
      <p>{order.buyer.name} · {formatMoney(order.total, order.currency, locale)}</p>
      <ul>{order.items.map((item, index) => <li key={index}>
        {item.product_title}{item.variant_title && item.variant_title !== "Default Title" && ` · ${item.variant_title}`} × {item.qty}
      </li>)}</ul>
      {canDecide && <ShortageActions orgId={orgId} order={order} onResolved={setLast} />}
    </article>)}
    {query.hasNextPage && <button type="button" className="btn" disabled={query.isFetchingNextPage}
      onClick={() => void query.fetchNextPage()}>{t("shop.orders.more")}</button>}
  </section>;
}

export function NotificationsScreen() {
  const { t } = useI18n();
  const { orgId, access } = useOrg();
  return (
    <section aria-labelledby="notif-title">
      <div className="screen-head">
        <h1 id="notif-title">{t("notif.title")}</h1>
        <ScreenHelp screenId="notifications" />
      </div>
      {access.can("shop.read") && access.can("shop.manage") &&
        <Shortages key={orgId} orgId={orgId} canDecide={access.can("refund.create") && access.can("refund.approve")} />}
      <p>{t("notif.text")}</p>
      <p>
        <a className="btn btn-primary" href={SALES_BOT_URL} target="_blank" rel="noopener noreferrer">
          {t("notif.open")}
        </a>
      </p>
      {/* The guest list comes from the event center bot or by e-mail (guest_list.go). */}
      {access.can("order.read") && <GuestListSubscription orgId={orgId} />}
    </section>
  );
}
