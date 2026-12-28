/**
 * The sales funnel of the shop: pure helpers of the screen. No React, no API.
 *
 * Four browser steps are anonymous counters, three server steps are counted
 * from the shop orders. A count that is null means "no data" and stays null
 * all the way to the screen: it is never turned into a zero.
 */
import type { ShopFunnelResponse, ShopFunnelSource } from "@/lib/api/types";

/** The seven steps in funnel order, as the API names them. */
export const SHOP_FUNNEL_STEPS = [
  "shop_view",
  "product_view",
  "add_to_cart",
  "checkout_open",
  "order_created",
  "payment_open",
  "paid",
] as const;
export type ShopFunnelStepName = (typeof SHOP_FUNNEL_STEPS)[number];

/**
 * How the browser counters cover the window: "none" when they were not counted
 * in it at all, "partial" when they start inside it (its first day included: they started during that day), null when they cover it.
 */
export function browserCoverage(
  f: Pick<ShopFunnelResponse, "browser_since" | "from" | "to">,
): "none" | "partial" | null {
  if (f.browser_since === null || f.browser_since > f.to) return "none";
  return f.browser_since >= f.from ? "partial" : null;
}

/** True when the window has neither a count nor an order. */
export function isEmptyShopFunnel(f: ShopFunnelResponse): boolean {
  return (
    f.paid_orders === 0 &&
    f.steps.every((s) => (s.count ?? 0) === 0 && s.suspect_count === 0)
  );
}

export interface ShopSourceRow {
  readonly key: string;
  readonly source: string;
  readonly campaign: string;
  readonly campaignName: string | null;
  readonly direct: boolean;
  readonly trafficKind: "ad" | "meta_unlabeled" | "other";
  readonly counts: Readonly<Record<string, number | null>>;
  readonly paidOrders: number;
  readonly revenue: ShopFunnelSource["revenue"];
}

/** The sources table: the API's order (biggest first), the no-utm pair last. */
export function shopSourceRows(
  sources: readonly ShopFunnelSource[],
): ShopSourceRow[] {
  const rows: ShopSourceRow[] = sources.map((s) => ({
    key: `${s.utm_source}|${s.utm_campaign}`,
    source: s.utm_source,
    campaign: s.utm_campaign,
    campaignName: s.utm_campaign_name || null,
    direct: s.utm_source === "" && s.utm_campaign === "",
    trafficKind:
      s.traffic_kind === "ad" || s.traffic_kind === "meta_unlabeled"
        ? s.traffic_kind
        : "other",
    counts: Object.fromEntries(
      SHOP_FUNNEL_STEPS.map((name) => {
        const step = s.steps.find((x) => x.step === name);
        return [name, step === undefined ? null : step.count];
      }),
    ),
    paidOrders: s.paid_orders,
    revenue: s.revenue,
  }));
  return [...rows.filter((r) => !r.direct), ...rows.filter((r) => r.direct)];
}
