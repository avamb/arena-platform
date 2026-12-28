import { describe, expect, it } from "vitest";
import type { ShopFunnelResponse } from "@/lib/api/types";
import {
  browserCoverage,
  isEmptyShopFunnel,
  shopSourceRows,
} from "@/lib/shopFunnel";

const window = { from: "2026-12-01", to: "2026-12-28" };

describe("browserCoverage", () => {
  it("is none when the browser steps were never counted or start after the window", () => {
    expect(browserCoverage({ ...window, browser_since: null })).toBe("none");
    expect(browserCoverage({ ...window, browser_since: "2026-12-29" })).toBe("none");
  });
  it("is partial when they start inside the window, null when they cover it", () => {
    expect(browserCoverage({ ...window, browser_since: "2026-12-02" })).toBe("partial");
    expect(browserCoverage({ ...window, browser_since: "2026-12-28" })).toBe("partial");
    expect(browserCoverage({ ...window, browser_since: "2026-12-01" })).toBe("partial");
    expect(browserCoverage({ ...window, browser_since: "2026-11-01" })).toBeNull();
  });
});

describe("isEmptyShopFunnel", () => {
  const base = {
    paid_orders: 0,
    steps: [{ step: "shop_view", count: null, suspect_count: 0, share_of_previous: null }],
  } as unknown as ShopFunnelResponse;
  it("is empty without a count and an order", () => {
    expect(isEmptyShopFunnel(base)).toBe(true);
  });
  it("is not empty with an order or a count", () => {
    expect(isEmptyShopFunnel({ ...base, paid_orders: 1 })).toBe(false);
    expect(
      isEmptyShopFunnel({
        ...base,
        steps: [{ step: "order_created", count: 2, suspect_count: 0, share_of_previous: null }],
      }),
    ).toBe(false);
  });
});

describe("shopSourceRows", () => {
  const source = (utm_source: string, count: number | null) => ({
    utm_source,
    utm_campaign: "",
    utm_campaign_name: null,
    traffic_kind: "other" as const,
    steps: [{ step: "shop_view", count, suspect_count: 0, share_of_previous: null }],
    paid_orders: 1,
    revenue: [],
  });
  it("keeps null counts and puts the visits without utm last", () => {
    const rows = shopSourceRows([source("", 3), source("fb", null)]);
    expect(rows.map((r) => r.source)).toEqual(["fb", ""]);
    expect(rows[0].counts.shop_view).toBeNull();
    expect(rows[0].counts.paid).toBeNull();
    expect(rows[1].counts.shop_view).toBe(3);
  });
});
