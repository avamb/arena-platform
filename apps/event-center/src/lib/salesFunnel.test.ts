import { describe, expect, it } from "vitest";
import type {
  SalesFunnelResponse,
  SalesFunnelSource,
  SalesFunnelStep,
} from "@/lib/api/types";
import {
  FUNNEL_STEPS,
  dayInZone,
  deliveryRows,
  formatShare,
  funnelRows,
  isEmptyFunnel,
  lastDays,
  lostPercent,
  sourceColumns,
  sourceRows,
  paidBySource,
  stepCount,
  visibleFunnel,
} from "@/lib/salesFunnel";

const step = (
  name: string,
  count: number | null,
  share: number | null = null,
  suspect = 0,
): SalesFunnelStep => ({
  step: name,
  count,
  suspect_count: suspect,
  share_of_previous: share,
});

const SIX: SalesFunnelStep[] = [
  step("view", 200, null, 12),
  step("session_open", 100, 0.5),
  step("seats_chosen", 40, 0.4),
  step("checkout_start", 20, 0.5),
  step("payment_open", 15, 0.75),
  step("paid", 10, 0.6667),
];

describe("lostPercent", () => {
  it("is the rounded complement of the share", () => {
    expect(lostPercent(0.5)).toBe(50);
    expect(lostPercent(0.6667)).toBe(33);
    expect(lostPercent(1)).toBe(0);
    expect(lostPercent(0)).toBe(100);
  });
  it("has no loss for an unknown share or one above 1 (the counters are a guide)", () => {
    expect(lostPercent(null)).toBeNull();
    expect(lostPercent(1.2)).toBeNull();
  });
});

describe("funnelRows", () => {
  it("keeps the steps in order with losses and bars relative to the biggest", () => {
    const rows = funnelRows(SIX);
    expect(rows.map((r) => r.step)).toEqual(SIX.map((x) => x.step));
    expect(rows.map((r) => r.bar)).toEqual([100, 50, 20, 10, 8, 5]);
    expect(rows.map((r) => r.lost)).toEqual([null, 50, 60, 50, 25, 33]);
    expect(rows[0].suspect).toBe(12);
  });
  it("gives a step without a count no bar and does not crash on an all-zero list", () => {
    const rows = funnelRows([
      step("view", null),
      step("session_open", 0, null),
    ]);
    expect(rows[0]).toMatchObject({ count: null, bar: 0 });
    expect(rows[1]).toMatchObject({ count: 0, bar: 0 });
  });
});

describe("isEmptyFunnel", () => {
  const base = {
    event_id: "e",
    session_id: null,
    from: "2026-10-01",
    to: "2026-10-30",
    timezone: null,
    revenue: [],
    sources: [],
    sales_links: [],
  };
  it("is empty only when nothing was counted anywhere", () => {
    const zeros = FUNNEL_STEPS.map((n) => step(n, 0));
    expect(
      isEmptyFunnel({
        ...base,
        steps: zeros,
        gateway: null,
      } as SalesFunnelResponse),
    ).toBe(true);
    expect(
      isEmptyFunnel({
        ...base,
        steps: SIX,
        gateway: null,
      } as SalesFunnelResponse),
    ).toBe(false);
    // Only bots counted: still something happened.
    expect(
      isEmptyFunnel({
        ...base,
        steps: [step("view", 0, null, 3)],
        gateway: null,
      } as SalesFunnelResponse),
    ).toBe(false);
    // A site on the plugin with carts but no browser steps is not an empty event.
    expect(
      isEmptyFunnel({
        ...base,
        steps: zeros,
        gateway: { steps: [step("seats_chosen", 2)], revenue: [] },
      } as SalesFunnelResponse),
    ).toBe(false);
  });
});

describe("sourceRows", () => {
  const src = (
    utm_source: string,
    utm_campaign: string,
    view: number,
  ): SalesFunnelSource => ({
    utm_source,
    utm_campaign,
    steps: [step("view", view), step("paid", Math.floor(view / 10))],
    revenue: [],
  });
  it("puts the visits without a campaign last and reads the counts by step", () => {
    const rows = sourceRows([
      src("", "", 90),
      src("ig", "spring", 50),
      src("mail", "", 20),
    ]);
    expect(rows.map((r) => r.key)).toEqual(["ig|spring", "mail|", "|"]);
    expect(rows[0].counts.view).toBe(50);
    expect(rows[0].counts.paid).toBe(5);
    expect(rows[0].counts.checkout_start).toBe(0);
    expect(rows[2].direct).toBe(true);
  });
});

describe("stepCount", () => {
  it("is 0 for a step the list does not hold or cannot read", () => {
    expect(stepCount(SIX, "paid")).toBe(10);
    expect(stepCount([step("view", null)], "view")).toBe(0);
    expect(stepCount(SIX, "nope")).toBe(0);
  });
});

describe("formatShare", () => {
  it("formats a share as a percent", () => {
    expect(formatShare(0.5, "en")).toBe("50%");
    expect(formatShare(0.375, "en")).toBe("38%");
  });
});

describe("lastDays", () => {
  it("counts today as the last day of the window", () => {
    expect(lastDays(7, new Date(2026, 10, 2, 12))).toEqual({
      from: "2026-10-27",
      to: "2026-11-02",
    });
    expect(lastDays(1, new Date(2026, 0, 1, 12))).toEqual({
      from: "2026-01-01",
      to: "2026-01-01",
    });
  });
  it("reads today on the venue's clock, not the browser's", () => {
    // 23:30 UTC on 1 Nov is already 2 Nov in Auckland and still 1 Nov in Madrid.
    const instant = new Date("2026-11-01T23:30:00Z");
    expect(dayInZone(instant, "Pacific/Auckland")).toBe("2026-11-02");
    expect(dayInZone(instant, "Europe/Madrid")).toBe("2026-11-02");
    expect(dayInZone(new Date("2026-11-01T22:30:00Z"), "Europe/Madrid")).toBe(
      "2026-11-01",
    );
    expect(lastDays(7, instant, "Pacific/Auckland")).toEqual({
      from: "2026-10-27",
      to: "2026-11-02",
    });
    expect(lastDays(30, new Date("2026-03-02T12:00:00Z"), "UTC").from).toBe(
      "2026-02-01",
    );
  });
  it("falls back to the browser's day for an empty or unknown zone", () => {
    const now = new Date(2026, 5, 15, 12);
    expect(dayInZone(now, null)).toBe("2026-06-15");
    expect(dayInZone(now, "")).toBe("2026-06-15");
    expect(dayInZone(now, "Not/AZone")).toBe("2026-06-15");
  });
});

describe("FUNNEL_STEPS", () => {
  it("are the nine steps of the API in order", () => {
    expect([...FUNNEL_STEPS]).toEqual([
      "view",
      "tickets_click",
      "session_open",
      "seats_chosen",
      "checkout_start",
      "accept_terms",
      "payment_open",
      "add_payment_info",
      "paid",
    ]);
  });
});

describe("visibleFunnel", () => {
  const NINE: SalesFunnelStep[] = [
    step("view", 200, null, 5),
    step("tickets_click", 100, 0.5),
    step("session_open", 80, 0.8),
    step("seats_chosen", 40, 0.5),
    step("checkout_start", 20, 0.5),
    step("accept_terms", 10, 0.5),
    step("payment_open", 8, 0.8),
    step("add_payment_info", 4, 0.5),
    step("paid", 2, 0.5),
  ];

  it("shows all nine steps when each has data", () => {
    const v = visibleFunnel(NINE);
    expect(v.rows.map((r) => r.step)).toEqual(NINE.map((x) => x.step));
    expect(v.browserHidden).toBe(false);
  });

  it("drops an optional step with nothing and counts the share against the previous shown step", () => {
    const v = visibleFunnel(
      NINE.map((x) =>
        x.step === "accept_terms" ? step("accept_terms", 0, 0) : x,
      ),
    );
    expect(v.rows.map((r) => r.step)).not.toContain("accept_terms");
    const payment = v.rows.find((r) => r.step === "payment_open");
    // 8 of the 20 who started checkout, not 8 of the hidden step.
    expect(payment?.share).toBeCloseTo(0.4);
    expect(payment?.lost).toBe(60);
  });

  it("hides the three browser steps together when none has data, and keeps the server steps", () => {
    const v = visibleFunnel([
      step("view", 0),
      step("tickets_click", 0),
      step("session_open", 0),
      step("seats_chosen", 0),
      step("checkout_start", 10),
      step("accept_terms", 0),
      step("payment_open", 6, 0.6),
      step("add_payment_info", 0),
      step("paid", 3, 0.5),
    ]);
    expect(v.browserHidden).toBe(true);
    expect(v.rows.map((r) => r.step)).toEqual([
      "checkout_start",
      "payment_open",
      "paid",
    ]);
    expect(v.rows[0].share).toBeNull();
  });

  it("keeps all browser steps when only one of them has data", () => {
    const v = visibleFunnel([
      step("view", 5),
      step("session_open", 0),
      step("seats_chosen", 0),
      step("checkout_start", 0),
      step("payment_open", 0),
      step("paid", 0),
    ]);
    expect(v.browserHidden).toBe(false);
    expect(v.rows.map((r) => r.step)).toEqual([
      "view",
      "session_open",
      "seats_chosen",
      "checkout_start",
      "payment_open",
      "paid",
    ]);
  });

  it("shows every step when nothing was counted at all", () => {
    expect(
      visibleFunnel(FUNNEL_STEPS.map((n) => step(n, 0))).rows,
    ).toHaveLength(9);
  });

  it("shows no share above 100 percent and no loss for it", () => {
    const v = visibleFunnel([
      step("view", 10),
      step("session_open", 15),
      step("seats_chosen", 1),
      step("checkout_start", 1),
      step("payment_open", 1),
      step("paid", 1),
    ]);
    expect(v.rows[1].share).toBeNull();
    expect(v.rows[1].lost).toBeNull();
  });
});

describe("sourceColumns", () => {
  it("keeps only the steps with a number in some row", () => {
    const rows = sourceRows([
      {
        utm_source: "ig",
        utm_campaign: "",
        steps: [step("view", 3), step("paid", 1)],
        revenue: [],
      },
      {
        utm_source: "",
        utm_campaign: "",
        steps: [step("view", 2)],
        revenue: [],
      },
    ] as SalesFunnelSource[]);
    expect(sourceColumns(rows)).toEqual(["view", "paid"]);
  });
});

describe("deliveryRows", () => {
  it("puts Meta and GA4 of one kind in one row, known kinds first, unknown kinds as they are", () => {
    const rows = deliveryRows([
      {
        kind: "custom_thing",
        provider: "ga4",
        sent: 1,
        failed: 0,
        pending: 0,
        skipped: 0,
      },
      {
        kind: "purchase",
        provider: "meta",
        sent: 5,
        failed: 1,
        pending: 2,
        skipped: 0,
      },
      {
        kind: "purchase",
        provider: "ga4",
        sent: 4,
        failed: 0,
        pending: 0,
        skipped: 3,
      },
      {
        kind: "view_content",
        provider: "meta",
        sent: 9,
        failed: 0,
        pending: 0,
        skipped: 0,
      },
    ]);
    expect(rows.map((r) => r.kind)).toEqual([
      "view_content",
      "purchase",
      "custom_thing",
    ]);
    expect(rows[1].meta).toEqual({
      sent: 5,
      failed: 1,
      pending: 2,
      skipped: 0,
    });
    expect(rows[1].ga4?.skipped).toBe(3);
    expect(rows[0].ga4).toBeNull();
  });
  it("is empty for no deliveries", () => {
    expect(deliveryRows(undefined)).toEqual([]);
    expect(deliveryRows([])).toEqual([]);
  });
});

describe("paidBySource", () => {
  it("adds up the campaigns of a source, keeps direct visits apart and drops sources without an order", () => {
    const row = (source: string, campaign: string, paid: number) => ({ utm_source: source, utm_campaign: campaign, steps: [{ step: "paid", count: paid, suspect_count: 0, share_of_previous: null }] });
    const rows = sourceRows([row("fb", "a", 2), row("facebook", "b", 3), row("google", "c", 0), row("", "", 1)] as never);
    expect(paidBySource(rows)).toEqual([
      { name: "Facebook", direct: false, paid: 5 },
      { name: "", direct: true, paid: 1 },
    ]);
  });
});
