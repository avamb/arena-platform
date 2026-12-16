/** "Upcoming deliveries" (spec 73 section 9): the months due soon, the units to pack and what will not go. */
import { useState } from "react";
import { Link } from "@tanstack/react-router";
import { useQuery } from "@tanstack/react-query";
import { SelectField } from "@/components/FormField";
import { ScreenHelp } from "@/components/ScreenHelp";
import { NoShopAccess, ShopNav } from "@/components/ShopNav";
import { SubscriptionError, SubscriptionNav, useSubscriptionFormat } from "@/components/ShopSubscriptionParts";
import { Empty, Loading } from "@/components/ui";
import { fetchUpcomingDeliveries, subscriptionKeys } from "@/lib/api/shopSubscriptionsApi";
import type { ShopSubscriptionUpcomingCycle } from "@/lib/api/types";
import { useI18n } from "@/lib/i18n";
import { valueText } from "@/lib/shopSubscriptions";
import { useOrg } from "@/screens/OrgLayout";

const WINDOWS = [7, 14, 31];

export function ShopSubscriptionsUpcomingScreen() {
  const { t } = useI18n();
  const { orgId, access } = useOrg();
  const canRead = access.can("shop.read");
  const format = useSubscriptionFormat(canRead);
  const [days, setDays] = useState(7);
  const query = useQuery({ queryKey: [...subscriptionKeys.upcoming(orgId), days], queryFn: () => fetchUpcomingDeliveries(orgId, days), enabled: canRead });
  if (!canRead) return <NoShopAccess />;
  const data = query.data;
  const cycles = (list: readonly ShopSubscriptionUpcomingCycle[], testId: string) => (
    <ul className="cards">
      {list.map((c) => (
        <li key={c.cycle_id} className="card" data-testid={testId}>
          <p>
            <Link to="/o/$orgId/shop/subscriptions/$subscriptionId" params={{ orgId, subscriptionId: c.subscription_id }}>
              {t("sub.number", { number: c.number })} · {c.buyer_name}
            </Link>
          </p>
          <p className="muted">
            {t("sub.chargeAt", { date: format.time(c.charge_at) })} · {valueText(t, "cycle", c.state)}
            {c.block_reason !== null && <> · {valueText(t, "block", c.block_reason)}</>} · {format.money(c.total_minor, c.currency)}
          </p>
          <p>{c.items.map((i) => `${i.qty} × ${i.title}`).join(", ")}</p>
        </li>
      ))}
    </ul>
  );
  return (
    <section className="shop-page" aria-labelledby="sub-upcoming-title">
      <div className="screen-head">
        <h1 id="sub-upcoming-title">{t("sub.nav.upcoming")}</h1>
        <ScreenHelp screenId="shopSubscriptionsUpcoming" />
      </div>
      <ShopNav orgId={orgId} />
      <SubscriptionNav orgId={orgId} />
      <SelectField label={t("sub.upcoming.window")} value={String(days)} onChange={(v) => setDays(Number(v))} testId="sub-upcoming-days">
        {WINDOWS.map((n) => (
          <option key={n} value={n}>{t("sub.upcoming.days", { count: n })}</option>
        ))}
      </SelectField>
      {query.isLoading && <Loading />}
      {query.isError && <SubscriptionError error={query.error} />}
      {data && data.cycles.length === 0 && data.excluded.length === 0 && <Empty>{t("sub.upcoming.empty")}</Empty>}
      {data && data.units.length > 0 && (
        <>
          <h2>{t("sub.upcoming.units")}</h2>
          <ul className="facts" data-testid="sub-upcoming-units">
            {data.units.map((u) => (
              <li key={u.variant_id}>{u.qty} × {u.title}{u.variant_title !== "" && u.variant_title !== "Default Title" && <span className="muted"> · {u.variant_title}</span>}</li>
            ))}
          </ul>
        </>
      )}
      {data && data.cycles.length > 0 && cycles(data.cycles, "sub-upcoming-cycle")}
      {data && data.excluded.length > 0 && (
        <>
          <h2>{t("sub.upcoming.excluded")}</h2>
          {cycles(data.excluded, "sub-upcoming-excluded")}
        </>
      )}
    </section>
  );
}
