import { describe, expect, it } from "vitest";
import { ApiError } from "@/lib/api/http";
import type { ShopSubscriptionCharge, ShopSubscriptionCycle, ShopSubscriptionSummary } from "@/lib/api/types";
import { shopRedirect } from "@/lib/shopModule";
import {
  boxEstimate, canCancel, canResume, chargeActions, cycleActions, latestVersion, planDraft, planRequest,
  subscriptionErrorKey, subscriptionRights, valueKey,
} from "@/lib/shopSubscriptions";

const can = (...held: string[]) => (p: string) => held.includes(p);
const sub = (over: Partial<ShopSubscriptionSummary> = {}) => ({ status: "active", payment_mode: "token", ...over }) as ShopSubscriptionSummary;
const cycle = (over: Partial<ShopSubscriptionCycle>) => ({ state: "scheduled", can_skip: false, items: [], ...over }) as ShopSubscriptionCycle;
const charge = (over: Partial<ShopSubscriptionCharge>) => ({ state: "succeeded", kind: "token", ...over }) as ShopSubscriptionCharge;

describe("the plan form", () => {
  const filled = () => ({ ...planDraft(null, "ILS", "Asia/Jerusalem"), title: "Box", slug: "box", maxCycle: "500" });

  it("sends the amounts in minor units and clears an empty age and gift", () => {
    const { body } = planRequest({ ...filled(), shippingFee: "25,50", countries: "il, us" });
    expect(body).toMatchObject({ shipping_fee_minor: 2550, max_cycle_minor: 50000, ship_countries: ["IL", "US"], box_sizes: [3, 6, 12], min_age: null, gift_variant_id: null });
  });

  it("names the field that is not valid", () => {
    expect(planRequest({ ...filled(), title: " " }).problem).toBe("title");
    expect(planRequest({ ...filled(), chargeHour: "7" }).problem).toBe("chargeHour");
    expect(planRequest({ ...filled(), maxCycle: "0" }).problem).toBe("maxCycle");
    expect(planRequest({ ...filled(), linkDays: "8" }).problem).toBe("linkDays");
    expect(planRequest({ ...filled(), countries: "Israel" }).problem).toBe("countries");
  });
});

describe("rights and actions", () => {
  it("needs a connected module to change, and both refund permissions to resolve", () => {
    expect(subscriptionRights(can("shop.manage", "refund.create", "refund.approve"), "full")).toEqual({ manage: true, resolve: true });
    expect(subscriptionRights(can("shop.manage", "refund.create"), "full")).toEqual({ manage: true, resolve: false });
    expect(subscriptionRights(can("shop.manage", "refund.create", "refund.approve"), "orders_only")).toEqual({ manage: false, resolve: false });
  });

  it("offers what fits the state", () => {
    expect(canCancel(sub({ status: "cancelled" }))).toBe(false);
    expect(canResume(sub({ status: "cancelled" }))).toBe(true);
    expect(cycleActions(cycle({ state: "dunning" }), sub())).toMatchObject({ retry: true, payLink: true, skip: false });
    expect(cycleActions(cycle({ state: "dunning" }), sub({ payment_mode: "link" })).retry).toBe(false);
    expect(cycleActions(cycle({ state: "paid" }), sub())).toEqual({ skip: false, payLink: false, retry: false, replace: false });
  });

  it("offers money decisions only for the attempts that wait for one", () => {
    expect(chargeActions(charge({ state: "late_success" }), null)).toMatchObject({ refund: true, credit: true });
    expect(chargeActions(charge({ state: "late_success" }), "refund")).toMatchObject({ refund: true, refundAgain: true, credit: false });
    expect(chargeActions(charge({ state: "late_success" }), "credit")).toMatchObject({ refund: false, credit: false });
    expect(chargeActions(charge({ state: "unknown" }), null).markNotSent).toBe(true);
    expect(chargeActions(charge({ state: "unknown", kind: "link" }), null).markNotSent).toBe(false);
    expect(chargeActions(charge({ state: "refunded_before_confirm" }), null)).toMatchObject({ acknowledge: true, credit: false });
  });
});

describe("small rules", () => {
  it("keeps the old price of a position that stays", () => {
    expect(boxEstimate({ a: 2, b: 1 }, { a: 100 }, { a: 150, b: 300 }, 50)).toBe(550);
  });
  it("takes the newest version", () => {
    expect(latestVersion([{ from_cycle_no: 3 }, { from_cycle_no: 1 }])?.from_cycle_no).toBe(3);
    expect(latestVersion([])).toBeUndefined();
  });
  it("explains the refusals and passes an unknown value through", () => {
    expect(subscriptionErrorKey(new ApiError(409, "shop_subscription.buyer_must_resume", ""))).toBe("sub.err.buyerMustResume");
    expect(subscriptionErrorKey(new ApiError(500, "shop.failed", ""))).toBeNull();
    expect(valueKey("status", "later")).toBeNull();
  });
  it("keeps the reading screens open when only the orders are left", () => {
    const base = "/o/o1/shop/subscriptions";
    for (const path of [base, `${base}/attention`, `${base}/upcoming`, `${base}/abc`]) expect(shopRedirect("orders_only", path), path).toBeNull();
    expect(shopRedirect("orders_only", `${base}/plans`)).toBe("orders");
  });
});
