import { describe, expect, it } from "vitest";
import type { ShopProduct, ShopSale, ShopVariant } from "@/lib/api/types";
import { checkSettings, settingsDraft, settingsRequest } from "@/lib/shop";
import { saleDraft, salePageLink, saleProductCount, saleRequest, variantSale } from "@/lib/shopSales";

const ZONE = "Asia/Jerusalem";
const NOW = Date.parse("2026-12-13T16:00:00Z");
const validDraft = () => ({
  ...saleDraft(null, ZONE, "ILS", NOW),
  title: "Winter sale",
  percent: "17",
  end: "2026-12-31T23:59",
});

describe("shop sale form", () => {
  it("uses the shop's clock and sends the timer enabled by default", () => {
    expect(saleRequest(validDraft(), null, ZONE, "ILS").body).toMatchObject({
      starts_at: "2026-12-13T16:00:00.000Z", ends_at: "2026-12-31T21:59:00Z",
      discount_kind: "percent", percent: 17, scope: "all", items: [], show_countdown: true,
    });
  });

  it.each(["", "2026-12-13T17:59", "2027-04-30T12:00"])("requires an end after the start within 90 days (%s)", (end) => {
    expect(saleRequest({ ...validDraft(), end }, null, ZONE, "ILS")).toEqual({ problem: "endError" });
  });

  it("rejects a time skipped when clocks go forward", () => {
    expect(saleRequest({ ...validDraft(), start: "2027-03-28T02:30" }, null, "Europe/Madrid", "EUR")).toEqual({ problem: "startError" });
  });

  it("keeps the original instant of a saved time in a repeated hour", () => {
    const saved = { starts_at: "2026-10-25T01:30:25.123456Z", ends_at: "2026-10-25T04:30:00Z", title: "Sale", percent: 30 } as ShopSale;
    const draft = saleDraft(saved, "Europe/Madrid", "EUR", NOW);
    expect(draft.start).toBe("2026-10-25T02:30");
    expect(saleRequest(draft, saved, "Europe/Madrid", "EUR").body?.starts_at).toBe(saved.starts_at);
  });

  it("keeps distinct scopes for a percentage and prices for individual variants", () => {
    const draft = validDraft();
    expect(saleRequest({ ...draft, scope: "selected" }, null, ZONE, "ILS")).toEqual({ problem: "itemsError" });
    expect(saleRequest({ ...draft, scope: "selected", products: ["product"] }, null, ZONE, "ILS").body?.items).toEqual([{ product_id: "product" }]);
    expect(saleRequest({ ...draft, kind: "fixed_price", prices: { variant: { product: "product", value: "12,34" } } }, null, ZONE, "ILS").body).toMatchObject({
      discount_kind: "fixed_price", scope: "selected", percent: null, items: [{ product_id: "product", variant_id: "variant", price_minor: 1234 }],
    });
    expect(saleRequest({ ...draft, kind: "fixed_price", prices: { variant: { product: "product", value: "-1" } } }, null, ZONE, "ILS")).toEqual({ problem: "priceError" });
  });

  it.each(["0", "91", "1.5"])("rejects an out-of-range or fractional percentage (%s)", (percent) => {
    expect(saleRequest({ ...validDraft(), percent }, null, ZONE, "ILS")).toEqual({ problem: "percentError" });
  });

  it("carries storefront options and clears the address when its page is disabled", () => {
    const draft = { ...validDraft(), badge: "Winter", countdown: false, page: true, slug: "winter", pageBody: "<p>Winter</p>", image: "image" };
    expect(saleRequest(draft, null, ZONE, "ILS").body).toMatchObject({
      show_countdown: false, badge_text: "Winter", page_slug: "winter", page_body: "<p>Winter</p>", page_image_media_id: "image",
    });
    expect(saleRequest({ ...draft, page: false }, null, ZONE, "ILS").body?.page_slug).toBeNull();
    expect(saleRequest({ ...draft, slug: "winter/sale" }, null, ZONE, "ILS")).toEqual({ problem: "slugError" });
    expect(salePageLink("зима", "shop.example.test", "org")).toBe("https://shop.example.test/sale/%D0%B7%D0%B8%D0%BC%D0%B0");
    expect(salePageLink("winter", null, "org")).toBe("https://shop.arenasoldout.com/org/sale/winter");
  });

  it("loads, validates and serializes the time zone in settings", () => {
    const draft = settingsDraft({ timezone: ZONE, currency: "ILS", shipping_fee_minor: 0, shipping_label: "", announcement_text: "", logistics_note: "" } as never);
    expect(draft.timezone).toBe(ZONE);
    expect(checkSettings(draft)).toEqual({});
    expect(settingsRequest(draft).timezone).toBe(ZONE);
    expect(checkSettings({ ...draft, timezone: "Mars/Olympus" })).toEqual({ timezone: true });
    expect(checkSettings({ ...draft, timezone: "+02:00" })).toEqual({ timezone: true });
  });
});

describe("sale badges in the product list", () => {
  const product = { id: "product", status: "active" } as ShopProduct;
  const variant = { id: "variant", price_minor: 101 } as ShopVariant;
  const percent = { id: "percent", status: "active", discount_kind: "percent", scope: "all", percent: 15, ends_at: "2026-12-31T22:00:00Z" } as ShopSale;
  const fixed = { ...percent, id: "fixed", discount_kind: "fixed_price", scope: "selected", items: [{ product_id: "product", variant_id: "variant", price_minor: 83 }] } as ShopSale;

  it("rounds the resulting percentage price down to the minor unit", () => {
    expect(variantSale(product, variant, [percent])?.price).toBe(85);
  });

  it("chooses the lower price from two active sales and counts products once across variants", () => {
    expect(variantSale(product, variant, [percent, fixed])?.price).toBe(83);
    expect(variantSale(product, { ...variant, id: "other" }, [percent, fixed])?.price).toBe(85);
    expect(saleProductCount({ ...fixed, items: [...fixed.items!, { product_id: "product", variant_id: "other", price_minor: 99 }] })).toBe(1);
  });

  it("hides draft, scheduled, ended, stopped and non-discounted offers", () => {
    expect(variantSale(product, variant, [
      { ...percent, status: "draft" }, { ...percent, status: "upcoming" },
      { ...percent, status: "ended" }, { ...percent, status: "stopped" },
      { ...fixed, items: [{ product_id: "product", variant_id: "variant", price_minor: 101 }] },
    ])).toBeNull();
    expect(variantSale({ ...product, status: "draft" }, variant, [percent])).toBeNull();
  });
});
