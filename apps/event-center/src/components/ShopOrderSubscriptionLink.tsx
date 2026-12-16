/**
 * The way from a shop order to its subscription. The order answer does not name a subscription, so the link is
 * found the other way round: the subscriptions of the buyer's e-mail (POST search, the e-mail stays out of the
 * address), then the one whose payment attempt carries this order. An organization without plans asks nothing
 * more, and a buyer without a subscription sees nothing.
 */
import { Link } from "@tanstack/react-router";
import { useQuery } from "@tanstack/react-query";
import { fetchSubscription, listSubscriptionPlans, searchSubscriptions, subscriptionKeys } from "@/lib/api/shopSubscriptionsApi";
import type { ShopOrder } from "@/lib/api/types";
import { useI18n } from "@/lib/i18n";
import { subscriptionOwnsOrder } from "@/lib/shopSubscriptions";

/** A buyer with more subscriptions than this is found from the subscriber list. */
const LOOK_AT = 5;

export async function findSubscriptionOfOrder(orgId: string, orderId: string, email: string): Promise<{ id: string; number: number } | null> {
  const { subscriptions } = await searchSubscriptions(orgId, { q: email });
  for (const s of subscriptions.filter((x) => x.buyer_email.toLowerCase() === email.toLowerCase()).slice(0, LOOK_AT)) {
    if (subscriptionOwnsOrder(await fetchSubscription(orgId, s.id), orderId)) return { id: s.id, number: s.number };
  }
  return null;
}

export function ShopOrderSubscriptionLink({ orgId, order }: { orgId: string; order: ShopOrder }) {
  const { t } = useI18n();
  const email = order.buyer.email;
  const wanted = order.source !== "shopify" && email !== "";
  const plans = useQuery({ queryKey: subscriptionKeys.plans(orgId), queryFn: () => listSubscriptionPlans(orgId), enabled: wanted, retry: false });
  const found = useQuery({
    queryKey: ["shopSubscriptionOfOrder", orgId, order.id],
    queryFn: () => findSubscriptionOfOrder(orgId, order.id, email),
    enabled: wanted && (plans.data?.plans.length ?? 0) > 0,
    retry: false,
  });
  if (!found.data) return null;
  return (
    <p className="notice" data-testid="shop-order-subscription">
      <Link to="/o/$orgId/shop/subscriptions/$subscriptionId" params={{ orgId, subscriptionId: found.data.id }}>
        {t("sub.order.link", { number: found.data.number })}
      </Link>
    </p>
  );
}
