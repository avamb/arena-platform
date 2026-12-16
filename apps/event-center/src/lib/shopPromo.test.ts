import { describe, expect, it } from "vitest";
import { emptyPromoDraft, promoBatchRequest } from "@/lib/shopPromo";

const NOW = Date.parse("2026-12-16T12:00:00Z");

describe("promoBatchRequest", () => {
  it("builds the body of a batch without dates", () => {
    const r = promoBatchRequest({ ...emptyPromoDraft(), name: " Spring ", percent: "15", count: "2000" }, "UTC", NOW);
    expect(r.body).toEqual({ name: "Spring", discount_pct: 15, count: 2000 });
  });

  it("reads the dates on the shop's wall clock", () => {
    const r = promoBatchRequest(
      { name: "Winter", percent: "20", count: "10", from: "2026-12-20T10:00", until: "2027-01-10T00:00" },
      "Asia/Jerusalem",
      NOW,
    );
    expect(r.body?.valid_from).toBe("2026-12-20T08:00:00Z");
    expect(r.body?.valid_until).toBe("2027-01-09T22:00:00Z");
  });

  it("names the first problem", () => {
    expect(promoBatchRequest({ ...emptyPromoDraft(), name: "  " }, "UTC", NOW).problem).toBe("nameError");
    expect(promoBatchRequest({ ...emptyPromoDraft(), name: "x", percent: "0" }, "UTC", NOW).problem).toBe("percentError");
    expect(promoBatchRequest({ ...emptyPromoDraft(), name: "x", percent: "101" }, "UTC", NOW).problem).toBe("percentError");
    expect(promoBatchRequest({ ...emptyPromoDraft(), name: "x", count: "5001" }, "UTC", NOW).problem).toBe("countError");
    expect(promoBatchRequest({ ...emptyPromoDraft(), name: "x", count: "1.5" }, "UTC", NOW).problem).toBe("countError");
    expect(promoBatchRequest({ ...emptyPromoDraft(), name: "x", until: "2026-12-01T00:00" }, "UTC", NOW).problem).toBe("dateError");
    expect(
      promoBatchRequest({ ...emptyPromoDraft(), name: "x", from: "2027-02-01T00:00", until: "2027-01-01T00:00" }, "UTC", NOW).problem,
    ).toBe("dateError");
  });
});
