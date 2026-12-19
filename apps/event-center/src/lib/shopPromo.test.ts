import { describe, expect, it } from "vitest";
import { emptyPromoDraft, parsePromoCodes, promoBatchRequest } from "@/lib/shopPromo";

const NOW = Date.parse("2026-12-16T12:00:00Z");

describe("promoBatchRequest", () => {
  it("builds the body of a batch without dates", () => {
    const r = promoBatchRequest({ ...emptyPromoDraft(), name: " Spring ", percent: "15", count: "2000" }, "UTC", NOW, "EUR");
    expect(r.body).toEqual({ name: "Spring", discount_pct: 15, count: 2000 });
  });

  it("reads the dates on the shop's wall clock", () => {
    const r = promoBatchRequest(
      { ...emptyPromoDraft(), name: "Winter", percent: "20", count: "10", from: "2026-12-20T10:00", until: "2027-01-10T00:00" },
      "Asia/Jerusalem",
      NOW,
    );
    expect(r.body?.valid_from).toBe("2026-12-20T08:00:00Z");
    expect(r.body?.valid_until).toBe("2027-01-09T22:00:00Z");
  });

  it("names the first problem", () => {
    expect(promoBatchRequest({ ...emptyPromoDraft(), name: "  " }, "UTC", NOW, "EUR").problem).toBe("nameError");
    expect(promoBatchRequest({ ...emptyPromoDraft(), name: "x", percent: "0" }, "UTC", NOW, "EUR").problem).toBe("percentError");
    expect(promoBatchRequest({ ...emptyPromoDraft(), name: "x", percent: "101" }, "UTC", NOW, "EUR").problem).toBe("percentError");
    expect(promoBatchRequest({ ...emptyPromoDraft(), name: "x", count: "5001" }, "UTC", NOW, "EUR").problem).toBe("countError");
    expect(promoBatchRequest({ ...emptyPromoDraft(), name: "x", count: "1.5" }, "UTC", NOW, "EUR").problem).toBe("countError");
    expect(promoBatchRequest({ ...emptyPromoDraft(), name: "x", until: "2026-12-01T00:00" }, "UTC", NOW, "EUR").problem).toBe("dateError");
    expect(
      promoBatchRequest({ ...emptyPromoDraft(), name: "x", from: "2027-02-01T00:00", until: "2027-01-01T00:00" }, "UTC", NOW, "EUR").problem,
    ).toBe("dateError");
  });
});

describe("parsePromoCodes", () => {
  it("splits on line breaks, semicolons and commas, skipping blanks and a BOM", () => {
    const r = parsePromoCodes("\uFEFFabcd1234\r\n\r\nEFGH5678;ijkl9012, mnop3456\n");
    expect(r.accepted).toEqual(["ABCD1234", "EFGH5678", "IJKL9012", "MNOP3456"]);
    expect(r.rejected).toEqual([]);
  });

  it("removes spaces and dashes and raises letters", () => {
    expect(parsePromoCodes("ab-cd 12-34 xy").accepted).toEqual(["ABCD1234XY"]);
  });

  it("rejects a bad format and a repeat with the reason", () => {
    const r = parsePromoCodes("short\nABCD1234\nabcd-1234\nBAD!CODE12\n" + "A".repeat(33));
    expect(r.accepted).toEqual(["ABCD1234"]);
    expect(r.rejected).toEqual([
      { code: "short", reason: "format" },
      { code: "ABCD1234", reason: "duplicate" },
      { code: "BAD!CODE12", reason: "format" },
      { code: "A".repeat(33), reason: "format" },
    ]);
  });

  it("flags a list over the limit", () => {
    const many = Array.from({ length: 5001 }, (_, i) => `CODE${String(i).padStart(6, "0")}`).join("\n");
    expect(parsePromoCodes(many).overLimit).toBe(true);
    expect(parsePromoCodes(many.split("\n").slice(0, 5000).join("\n")).overLimit).toBe(false);
  });
});

describe("promoBatchRequest of an own list and a threshold", () => {
  const base = { ...emptyPromoDraft(), name: "Partner", mode: "upload" as const };
  it("sends the accepted codes with their count and the threshold in minor units", () => {
    const r = promoBatchRequest({ ...base, codesText: "abcd1234\nABCD1234\nefgh5678", minOrder: "12,5" }, "UTC", NOW, "EUR");
    expect(r.body).toEqual({
      name: "Partner", discount_pct: 10, count: 2, codes: ["ABCD1234", "EFGH5678"], min_order_after_discount_minor: 1250,
    });
  });
  it("names the problems", () => {
    expect(promoBatchRequest({ ...base, codesText: "bad" }, "UTC", NOW, "EUR").problem).toBe("codesEmptyError");
    expect(promoBatchRequest({ ...base, codesText: "ABCD1234", minOrder: "x" }, "UTC", NOW, "EUR").problem).toBe("minOrderError");
    const many = Array.from({ length: 5001 }, (_, i) => `CODE${String(i).padStart(6, "0")}`).join("\n");
    expect(promoBatchRequest({ ...base, codesText: many }, "UTC", NOW, "EUR").problem).toBe("codesLimitError");
  });
  it("omits the threshold when empty", () => {
    const r = promoBatchRequest({ ...emptyPromoDraft(), name: "x" }, "UTC", NOW, "EUR");
    expect(r.body?.min_order_after_discount_minor).toBeUndefined();
    expect(r.body?.codes).toBeUndefined();
  });
});
