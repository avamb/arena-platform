/**
 * "Subscribers" (spec 73 section 9): filters, the marks "older price" and "foreign card", the share of declined
 * foreign cards and the list as a file. The search text goes in a POST body only, never into an address.
 */
import { useState, type FormEvent } from "react";
import { Link } from "@tanstack/react-router";
import { useInfiniteQuery, useQuery } from "@tanstack/react-query";
import { SelectField, TextField } from "@/components/FormField";
import { ScreenHelp } from "@/components/ScreenHelp";
import { NoShopAccess, ShopNav } from "@/components/ShopNav";
import { SubscriptionError, SubscriptionNav, SubscriptionStatus, useSubscriptionFormat } from "@/components/ShopSubscriptionParts";
import { Badge, DownloadButton, Empty, Loading } from "@/components/ui";
import { downloadSubscriptions, listSubscriptionPlans, searchSubscriptions, subscriptionKeys } from "@/lib/api/shopSubscriptionsApi";
import type { ShopSubscriptionSummary } from "@/lib/api/types";
import { uniqueById } from "@/lib/shop";
import { useI18n } from "@/lib/i18n";
import { SUBSCRIPTION_STATUSES, valueText } from "@/lib/shopSubscriptions";
import { useOrg } from "@/screens/OrgLayout";

export function SubscriberRow({ orgId, sub, money, time }: {
  orgId: string;
  sub: ShopSubscriptionSummary;
  money: (minor: number, currency: string) => string;
  time: (iso: string | null | undefined) => string;
}) {
  const { t } = useI18n();
  return (
    <li className="card" data-testid="sub-row">
      <h2>
        <Link to="/o/$orgId/shop/subscriptions/$subscriptionId" params={{ orgId, subscriptionId: sub.id }}>
          {t("sub.number", { number: sub.number })} · {sub.buyer_name}
        </Link>
      </h2>
      <p className="card-meta">
        <SubscriptionStatus status={sub.status} />
        <strong>{money(sub.total_minor, sub.currency)}</strong>
        <span>{sub.plan_title}</span>
      </p>
      <p className="muted">
        {sub.buyer_email}
        {sub.next_charge_at !== null && <> · {t("sub.nextCharge", { date: time(sub.next_charge_at) })}</>}
      </p>
      {(sub.price_outdated || sub.foreign_card || sub.attention.length > 0) && (
        <p className="card-meta">
          {sub.price_outdated && <Badge tone="wait">{t("sub.mark.oldPrice")}</Badge>}
          {sub.foreign_card && <Badge tone="neutral">{t("sub.mark.foreignCard")}</Badge>}
          {sub.attention.map((a) => (
            <Badge key={a} tone="bad">{valueText(t, "attention", a)}</Badge>
          ))}
        </p>
      )}
    </li>
  );
}

export function ShopSubscribersScreen() {
  const { t, locale } = useI18n();
  const { orgId, access } = useOrg();
  const canRead = access.can("shop.read");
  const format = useSubscriptionFormat(canRead);
  const [text, setText] = useState("");
  const [q, setQ] = useState("");
  const [status, setStatus] = useState("");
  const [planId, setPlanId] = useState("");
  const plans = useQuery({ queryKey: subscriptionKeys.plans(orgId), queryFn: () => listSubscriptionPlans(orgId), enabled: canRead });
  const list = useInfiniteQuery({
    queryKey: [...subscriptionKeys.list(orgId), q, status, planId],
    queryFn: ({ pageParam }) =>
      searchSubscriptions(orgId, {
        ...(q === "" ? {} : { q }),
        ...(status === "" ? {} : { status }),
        ...(planId === "" ? {} : { plan_id: planId }),
        ...(pageParam === "" ? {} : { cursor: pageParam }),
      }),
    initialPageParam: "",
    getNextPageParam: (last) => (last.next_cursor === "" ? undefined : last.next_cursor),
    enabled: canRead,
  });
  if (!canRead) return <NoShopAccess />;
  const rows = uniqueById((list.data?.pages ?? []).map((p) => ({ orders: p.subscriptions })));
  const share = list.data?.pages[0]?.foreign_decline_share;
  const fileQuery = { status: status || undefined, plan_id: planId || undefined, locale };
  const submit = (e: FormEvent) => {
    e.preventDefault();
    setQ(text.trim());
  };
  return (
    <section className="shop-page" aria-labelledby="sub-list-title">
      <div className="screen-head">
        <h1 id="sub-list-title">{t("sub.nav.subscribers")}</h1>
        <ScreenHelp screenId="shopSubscribers" />
      </div>
      <ShopNav orgId={orgId} />
      <SubscriptionNav orgId={orgId} />
      <form className="shop-filters" onSubmit={submit} role="search">
        <TextField label={t("sub.search")} value={text} maxLength={200} onChange={setText} testId="sub-search" />
        <SelectField label={t("sub.filter.status")} value={status} onChange={setStatus} testId="sub-filter-status">
          <option value="">{t("sub.filter.all")}</option>
          {SUBSCRIPTION_STATUSES.map((s) => (
            <option key={s} value={s}>{valueText(t, "status", s)}</option>
          ))}
        </SelectField>
        <SelectField label={t("sub.filter.plan")} value={planId} onChange={setPlanId} testId="sub-filter-plan">
          <option value="">{t("sub.filter.all")}</option>
          {plans.data?.plans.map((p) => (
            <option key={p.id} value={p.id}>{p.title}</option>
          ))}
        </SelectField>
        <div className="shop-filters-actions">
          <button type="submit" className="btn" data-testid="sub-search-submit">{t("sub.find")}</button>
        </div>
      </form>
      {share !== null && share !== undefined && (
        <p className="muted" data-testid="sub-foreign-share">{t("sub.foreignDeclines", { percent: Math.round(share * 100) })}</p>
      )}
      <div className="actions">
        <DownloadButton label="common.download.csv" testId="sub-csv" fetchFile={() => downloadSubscriptions(orgId, "csv", fileQuery)} />
        <DownloadButton label="sub.xlsx" testId="sub-xlsx" fetchFile={() => downloadSubscriptions(orgId, "xlsx", fileQuery)} />
      </div>
      {list.isLoading && <Loading />}
      {list.isError && <SubscriptionError error={list.error} />}
      {list.data && rows.length === 0 && <Empty>{t("sub.empty")}</Empty>}
      <ul className="cards">
        {rows.map((s) => (
          <SubscriberRow key={s.id} orgId={orgId} sub={s} money={format.money} time={format.time} />
        ))}
      </ul>
      {list.hasNextPage && (
        <button type="button" className="btn" disabled={list.isFetchingNextPage} onClick={() => void list.fetchNextPage()} data-testid="sub-more">
          {t("sub.more")}
        </button>
      )}
    </section>
  );
}
