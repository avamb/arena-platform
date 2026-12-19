import { describe, expect, it } from "vitest";
import type { ShopProduct } from "@/lib/api/types";
import { sellableProducts, sellableVariants } from "@/lib/shopSellable";

const v = (id: string, stock: number, track = true, title = "Default Title") => ({ id, title, price_minor: 100, stock, track_stock: track });
const p = (id: string, status: string, variants: ReturnType<typeof v>[], kind = "physical") =>
  ({ id, title: `P-${id}`, status, kind, variants }) as unknown as ShopProduct;

const list = [
  p("a", "active", [v("a1", 5)]),
  p("b", "archived", [v("b1", 5)]),
  p("c", "active", [v("c1", 0), v("c2", 3, true, "Big")]),
  p("d", "active", [v("d1", 0, false)]),
  p("e", "active", [v("e1", 9)], "event"),
];

describe("sellableVariants", () => {
  it("offers only active products with stock or no stock tracking", () => {
    expect(sellableVariants(list).map((x) => x.id)).toEqual(["a1", "c2", "d1"]);
  });
  it("names a variant by product and variant title", () => {
    expect(sellableVariants(list).find((x) => x.id === "c2")?.label).toBe("P-c (Big)");
  });
  it("keeps a chosen archived or empty variant with its reason", () => {
    const r = sellableVariants(list, ["b1", "c1"]);
    expect(r.find((x) => x.id === "b1")).toMatchObject({ selected: true, reason: "archived" });
    expect(r.find((x) => x.id === "c1")).toMatchObject({ selected: true, reason: "out_of_stock" });
  });
  it("never offers a non-goods kind, even if chosen by product id", () => {
    expect(sellableVariants(list, ["e"]).some((x) => x.id === "e1")).toBe(false);
  });
});

describe("sellableProducts", () => {
  it("offers sellable products and the chosen unsellable ones", () => {
    expect(sellableProducts(list, ["b"]).map((x) => [x.product.id, x.reason])).toEqual([["a", null], ["b", "archived"], ["c", null], ["d", null]]);
  });
});
