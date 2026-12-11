import { describe, expect, it } from "vitest";
import { ApiError } from "@/lib/api/http";
import type { EventShopOffers, ShopProduct } from "@/lib/api/types";
import { CATALOGS, LOCALES } from "@/lib/i18n";
import { API_ERROR_STEMS } from "@/lib/errors";
import {
  MAX_OFFERS,
  addOffer,
  canShowShopOffers,
  choosableProducts,
  cutoffToParts,
  draftsFromServer,
  isDirty,
  isOffersChanged,
  moveOffer,
  parsePerOrder,
  partsToCutoff,
  priceRange,
  removeOffer,
  toRequest,
  unsellableKey,
  updateOffer,
} from "@/lib/eventShop";

const A = "00000000-0000-4000-8000-00000000000a";
const B = "00000000-0000-4000-8000-00000000000b";
const C = "00000000-0000-4000-8000-00000000000c";

describe("cutoff conversion", () => {
  it("shows the stored minutes in the largest whole unit", () => {
    expect(cutoffToParts(1440)).toEqual({ value: 1, unit: "days" });
    expect(cutoffToParts(2880)).toEqual({ value: 2, unit: "days" });
    expect(cutoffToParts(1500)).toEqual({ value: 25, unit: "hours" });
    expect(cutoffToParts(60)).toEqual({ value: 1, unit: "hours" });
    expect(cutoffToParts(43200)).toEqual({ value: 30, unit: "days" });
  });
  it("zero is zero hours, a value that is not whole hours stays in minutes", () => {
    expect(cutoffToParts(0)).toEqual({ value: 0, unit: "hours" });
    expect(cutoffToParts(90)).toEqual({ value: 90, unit: "minutes" });
  });
  it("turns a number and a unit into minutes and refuses what the server refuses", () => {
    expect(partsToCutoff(24, "hours")).toBe(1440);
    expect(partsToCutoff(2, "days")).toBe(2880);
    expect(partsToCutoff(0, "days")).toBe(0);
    expect(partsToCutoff(30, "days")).toBe(43200);
    expect(partsToCutoff(31, "days")).toBeNull();
    expect(partsToCutoff(721, "hours")).toBeNull();
    expect(partsToCutoff(1.5, "hours")).toBeNull();
    expect(partsToCutoff(-1, "hours")).toBeNull();
    expect(partsToCutoff(Number.NaN, "hours")).toBeNull();
  });
  it("a stored value survives the round trip", () => {
    for (const m of [0, 60, 90, 1440, 1500, 4320, 43200]) {
      const p = cutoffToParts(m);
      expect(partsToCutoff(p.value, p.unit)).toBe(m);
    }
  });
});

describe("limit per order", () => {
  it("takes a whole number from 1 to 99", () => {
    expect(parsePerOrder("1")).toBe(1);
    expect(parsePerOrder(" 99 ")).toBe(99);
    for (const bad of ["", "0", "100", "-3", "2.5", "abc", "1e1"]) expect(parsePerOrder(bad), bad).toBeNull();
  });
});

describe("the draft list", () => {
  const server: EventShopOffers = {
    version: "3.1",
    currency: "EUR",
    offers: [
      { product_id: B, position: 1, max_per_order: 2, cutoff_minutes: 60, product: { title: "B", slug: "b", status: "active", kind: "physical", image: null }, variants: [], sellable: true, unsellable_reason: null },
      { product_id: A, position: 0, max_per_order: 6, cutoff_minutes: 1440, product: { title: "A", slug: "a", status: "active", kind: "physical", image: null }, variants: [], sellable: true, unsellable_reason: null },
    ],
  };

  it("reads the list in display order", () => {
    expect(draftsFromServer(server).map((o) => o.product_id)).toEqual([A, B]);
  });
  it("adds with the defaults, once, and not past the limit", () => {
    const list = addOffer([], A);
    expect(list).toEqual([{ product_id: A, max_per_order: 6, cutoff_minutes: 1440 }]);
    expect(addOffer(list, A)).toHaveLength(1);
    let full = list;
    for (let i = 0; i < MAX_OFFERS + 3; i++) full = addOffer(full, `id-${i}`);
    expect(full).toHaveLength(MAX_OFFERS);
  });
  it("moves a product a place and stops at the ends", () => {
    const list = draftsFromServer(server);
    expect(moveOffer(list, A, 1).map((o) => o.product_id)).toEqual([B, A]);
    expect(moveOffer(list, A, -1).map((o) => o.product_id)).toEqual([A, B]);
    expect(moveOffer(list, B, 1).map((o) => o.product_id)).toEqual([A, B]);
    expect(moveOffer(list, C, 1).map((o) => o.product_id)).toEqual([A, B]);
  });
  it("removes and updates one product, and tells a change from the stored list", () => {
    const saved = draftsFromServer(server);
    expect(isDirty(saved, saved)).toBe(false);
    expect(isDirty(removeOffer(saved, A), saved)).toBe(true);
    expect(isDirty(updateOffer(saved, B, { max_per_order: 3 }), saved)).toBe(true);
    expect(isDirty(moveOffer(saved, A, 1), saved)).toBe(true);
    expect(isDirty(updateOffer(saved, B, { max_per_order: 2 }), saved)).toBe(false);
  });
  it("sends the array order and every number", () => {
    expect(toRequest(moveOffer(draftsFromServer(server), A, 1))).toEqual({
      offers: [
        { product_id: B, max_per_order: 2, cutoff_minutes: 60 },
        { product_id: A, max_per_order: 6, cutoff_minutes: 1440 },
      ],
    });
  });
  it("shows the lowest and the highest price", () => {
    expect(priceRange({ variants: [] })).toBeNull();
    const v = (price_minor: number) => ({ id: "x", title: "t", price_minor, available: -1 });
    expect(priceRange({ variants: [v(900), v(1500)] })).toEqual({ min: 900, max: 1500 });
  });
});

describe("the products to choose from", () => {
  const p = (id: string, kind: string, status: string) => ({ id, kind, status, title: id }) as unknown as ShopProduct;
  it("keeps active physical products that are not chosen yet", () => {
    const all = [p(A, "physical", "active"), p(B, "digital", "active"), p(C, "physical", "archived"), p("d", "physical", "active"), p("e", "physical", "draft")];
    expect(choosableProducts(all, [{ product_id: A, max_per_order: 6, cutoff_minutes: 1440 }]).map((x) => x.id)).toEqual(["d"]);
    expect(choosableProducts(all, []).map((x) => x.id)).toEqual([A, "d"]);
  });
});

describe("who sees the block", () => {
  const can = (denied: string[]) => (perm: string) => !denied.includes(perm);
  it("needs event.update, shop.read and the shop module", () => {
    expect(canShowShopOffers(can([]), "full")).toBe(true);
    expect(canShowShopOffers(can(["event.update"]), "full")).toBe(false);
    expect(canShowShopOffers(can(["shop.read"]), "full")).toBe(false);
    expect(canShowShopOffers(can([]), "none")).toBe(false);
    expect(canShowShopOffers(can([]), "orders_only")).toBe(false);
  });
});

describe("texts", () => {
  it("every reason the server can give has a line in every language", () => {
    const reasons = ["module_closed", "shop_disabled", "currency_mismatch", "product_archived", "product_not_physical", "out_of_stock"] as const;
    for (const r of reasons) {
      const key = unsellableKey(r);
      expect(key, r).not.toBeNull();
      for (const l of LOCALES) expect(CATALOGS[l][key!].trim().length, `${l} ${r}`).toBeGreaterThan(0);
    }
    expect(unsellableKey(null)).toBeNull();
    expect(unsellableKey(undefined)).toBeNull();
    expect(unsellableKey("something_new" as never)).toBe("eventShop.reason.other");
  });
  it("every error code of the route has an entry", () => {
    for (const code of ["changed", "version_required", "product_not_allowed", "currency_mismatch", "too_many_offers", "duplicate_product", "invalid_offer", "invalid_max_per_order", "invalid_cutoff"]) {
      expect(API_ERROR_STEMS[`event_shop.${code}`], code).toBeDefined();
    }
  });
  it("a change made elsewhere is told apart from the other failures", () => {
    expect(isOffersChanged(new ApiError(409, "event_shop.changed", "x"))).toBe(true);
    expect(isOffersChanged(new ApiError(422, "event_shop.too_many_offers", "x"))).toBe(false);
    expect(isOffersChanged(new Error("x"))).toBe(false);
  });
});
