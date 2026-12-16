/**
 * "Needs attention" (spec 73 section 9): overdue and paused, blocked months with the reason, an outcome unknown
 * for over 30 minutes, late payments to refund or count, refunds made before confirmation, a gift not given and an
 * age to confirm again. The list itself is the server's `attention` filter.
 */
import { Link } from "@tanstack/react-router";
import { useInfiniteQuery, useQuery, useQueryClient } from "@tanstack/react-query";
import { ScreenHelp } from "@/components/ScreenHelp";
import { NoShopAccess, ShopNav, ShopReadOnlyNote } from "@/components/ShopNav";
import { SubscriptionCharges } from "@/components/ShopSubscriptionCharges";
import { SubscriptionError, SubscriptionNav, useSubscriptionFormat, useSubscriptionRights } from "@/components/ShopSubscriptionParts";
import { Empty, Loading } from "@/components/ui";
import { fetchSubscription, searchSubscriptions, subscriptionKeys } from "@/lib/api/shopSubscriptionsApi";
import type { ShopSubscriptionSummary } from "@/lib/api/types";
import { uniqueById } from "@/lib/shop";
import { useI18n, type MessageKey } from "@/lib/i18n";
import { chargeActions, chargeDecision, hasChargeAction, valueKey, valueText } from "@/lib/shopSubscriptions";
import { useOrg } from "@/screens/OrgLayout";
import { SubscriberRow } from "@/screens/ShopSubscribersScreen";

/** The reasons that need the history of the subscription: the month or the attempt to act on. */
const WITH_DETAIL = ["blocked", "unknown", "review", "refunded_before_confirm", "age_reconfirm"];

function AttentionDetail({ orgId, sub }: { orgId: string; sub: ShopSubscriptionSummary }) {
  const { t } = useI18n();
  const cache = useQueryClient();
  const query = useQuery({ queryKey: subscriptionKeys.one(orgId, sub.id), queryFn: () => fetchSubscription(orgId, sub.id) });
  if (query.isLoading) return <Loading />;
  const detail = query.data;
  if (detail === undefined) return <SubscriptionError error={query.error} />;
  const open = detail.charges.filter((c) => {
    const decision = chargeDecision(detail, c.id);
    return decision === null && hasChargeAction(chargeActions(c, decision));
  });
  const reload = () => {
    void cache.invalidateQueries({ queryKey: subscriptionKeys.one(orgId, sub.id) });
    void cache.invalidateQueries({ queryKey: subscriptionKeys.list(orgId) });
  };
  return (
    <>
      {detail.cycles.filter((c) => c.block_reason !== null).map((c) => (
        <p key={c.id} data-testid="sub-attention-block">
          {t("sub.month", { month: c.cycle_no })} · {valueText(t, "block", c.block_reason ?? "")}
        </p>
      ))}
      {open.length > 0 && (
        <SubscriptionCharges orgId={orgId} detail={detail} charges={open}
          onChanged={(next) => {
            cache.setQueryData(subscriptionKeys.one(orgId, sub.id), next);
            void cache.invalidateQueries({ queryKey: subscriptionKeys.list(orgId) });
          }}
          onStale={reload} />
      )}
    </>
  );
}

export function ShopSubscriptionsAttentionScreen() {
  const { t } = useI18n();
  const { orgId, access } = useOrg();
  const canRead = access.can("shop.read");
  const rights = useSubscriptionRights();
  const format = useSubscriptionFormat(canRead);
  const list = useInfiniteQuery({
    queryKey: [...subscriptionKeys.list(orgId), "attention"],
    queryFn: ({ pageParam }) => searchSubscriptions(orgId, { attention: true, ...(pageParam === "" ? {} : { cursor: pageParam }) }),
    initialPageParam: "",
    getNextPageParam: (last) => (last.next_cursor === "" ? undefined : last.next_cursor),
    enabled: canRead,
  });
  if (!canRead) return <NoShopAccess />;
  const rows = uniqueById((list.data?.pages ?? []).map((p) => ({ orders: p.subscriptions })));
  return (
    <section className="shop-page" aria-labelledby="sub-attention-title">
      <div className="screen-head">
        <h1 id="sub-attention-title">{t("sub.nav.attention")}</h1>
        <ScreenHelp screenId="shopSubscriptionsAttention" />
      </div>
      <ShopNav orgId={orgId} />
      <SubscriptionNav orgId={orgId} />
      {!rights.manage && <ShopReadOnlyNote />}
      {list.isLoading && <Loading />}
      {list.isError && <SubscriptionError error={list.error} />}
      {list.data && rows.length === 0 && <Empty>{t("sub.attention.empty")}</Empty>}
      {rows.map((s) => (
        <div key={s.id} data-testid="sub-attention-item">
          <ul className="cards">
            <SubscriberRow orgId={orgId} sub={s} money={format.money} time={format.time} />
          </ul>
          <ul className="facts">
            {s.attention.map((a) => {
              const key = valueKey("attention", a);
              return key === null ? null : <li key={a}>{t(`${key}.hint` as MessageKey)}</li>;
            })}
          </ul>
          {s.attention.some((a) => WITH_DETAIL.includes(a)) && <AttentionDetail orgId={orgId} sub={s} />}
          <p>
            <Link to="/o/$orgId/shop/subscriptions/$subscriptionId" params={{ orgId, subscriptionId: s.id }}>{t("sub.open")}</Link>
          </p>
        </div>
      ))}
      {list.hasNextPage && (
        <button type="button" className="btn" disabled={list.isFetchingNextPage} onClick={() => void list.fetchNextPage()}>
          {t("sub.more")}
        </button>
      )}
    </section>
  );
}
