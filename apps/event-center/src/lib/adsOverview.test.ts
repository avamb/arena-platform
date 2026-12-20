import { describe, expect, it } from "vitest";
import { ApiError } from "@/lib/api/http";
import type { MetaAdsFinding, MetaAdsSummary } from "@/lib/api/metaApi";
import { LOCALES, translate, type Locale } from "@/lib/i18n";
import {
  FINDING_KEYS,
  composeSummaryText,
  findingText,
  isUnavailable,
  objectiveKey,
  roasOf,
  severityKey,
  statusKey,
} from "@/lib/adsOverview";

const money = (minor: number, cur: string) => `${(minor / 100).toFixed(2)} ${cur}`;
const tFor = (l: Locale) => (key: Parameters<typeof translate>[1], p?: Record<string, string | number>) => translate(l, key, p);

function finding(code: string, extra: Partial<MetaAdsFinding> = {}): MetaAdsFinding {
  return { code, severity: "warn", campaign_id: "c1", campaign_name: "Spring", values: {}, ...extra };
}

const VALUES: Record<string, Partial<MetaAdsFinding>> = {
  nothing_running: { campaign_id: undefined, campaign_name: undefined, values: { campaigns: 4 } },
  spend_no_sales: { values: { spend_minor: 12345 } },
  rejected_ad: { severity: "alert", ad_id: "a1", ad_name: "Poster ad", values: { spend_minor: 500 } },
  no_budget: { values: {} },
  price_jump: { values: { current_cpp_minor: 1500, previous_cpp_minor: 1000, change_pct: 50 } },
  pixel_drop: { severity: "alert", values: { previous_meta_purchases: 7, ours_orders: 3 } },
  purchases_mismatch: { values: { meta_purchases: 9, ours_orders: 2 } },
  untagged_share: { severity: "info", campaign_id: undefined, campaign_name: undefined, values: { share_pct: 60, orders_untagged: 6, orders_total: 10 } },
  unmatched_meta: { campaign_id: undefined, campaign_name: undefined, values: { orders: 5 } },
};

function summary(over: Partial<MetaAdsSummary> = {}): MetaAdsSummary {
  return {
    period: { since: "2026-12-01", until: "2026-12-07", days: 7 },
    previous_period: { since: "2026-11-24", until: "2026-11-30", days: 7 },
    ad_account: { meta_id: "act_1", name: "Main", currency: "EUR", timezone: "Europe/Madrid" },
    totals: {
      spend_minor: 20000,
      meta_purchases: 8,
      meta_purchase_value_minor: 40000,
      our_orders_by_currency: [{ currency: "CZK", orders: 3, revenue_minor: 150000 }],
      running_campaigns: 2,
      paused_campaigns: 1,
    },
    previous_totals: { spend_minor: 10000, meta_purchases: 5 },
    top_campaigns: [],
    findings: [],
    ...over,
  };
}

describe("findingText", () => {
  for (const locale of LOCALES) {
    for (const code of Object.keys(FINDING_KEYS)) {
      it(`${locale}: ${code} becomes a sentence with its numbers`, () => {
        const f = finding(code, VALUES[code]);
        const text = findingText(f, tFor(locale), money, "EUR");
        expect(text.length).toBeGreaterThan(5);
        expect(text, "no placeholder is left").not.toMatch(/\{[a-zA-Z_]+\}/);
        if (code === "spend_no_sales") expect(text).toContain("123.45 EUR");
        if (code === "price_jump") {
          expect(text).toContain("50");
          expect(text).toContain("10.00 EUR");
          expect(text).toContain("15.00 EUR");
        }
        if (code === "rejected_ad") expect(text).toContain("Poster ad");
        if (code === "unmatched_meta") expect(text).toContain("5");
        if (code === "untagged_share") expect(text).toContain("60");
      });
    }
  }
  it("gives an unknown code a neutral line", () => {
    expect(findingText(finding("brand_new"), tFor("en"), money, "EUR")).toBe("Something to check: brand_new.");
  });
});

describe("plain words", () => {
  it("maps status and goal codes, unknown ones to the neutral word", () => {
    expect(statusKey("running")).toBe("adsov.status.running");
    expect(statusKey("weird")).toBe("adsov.status.other");
    expect(objectiveKey("sales_site")).toBe("adsov.objective.sales_site");
    expect(objectiveKey("x")).toBe("adsov.objective.other");
    expect(severityKey("alert")).toBe("adsov.severity.alert");
    expect(severityKey("x")).toBe("adsov.severity.info");
  });
  it("says them in the four languages", () => {
    expect(translate("ru", statusKey("running"))).toBe("Идёт");
    expect(translate("ru", statusKey("other"))).toBe("Требует внимания");
    expect(translate("ru", objectiveKey("sales_site"))).toBe("Продажи на сайте");
  });
});

describe("roasOf", () => {
  const ours = (currency: string, revenue_minor: number) => ({ currency, orders: 1, revenue_minor, match_by_id: 1, match_by_name: 0 });
  it("divides revenue by spend only in the account currency", () => {
    expect(roasOf({ spend_minor: 1000, ours: [ours("EUR", 3000)] }, "EUR")).toEqual({ kind: "value", value: 3 });
    expect(roasOf({ spend_minor: 1000, ours: [ours("CZK", 3000)] }, "EUR")).toEqual({ kind: "differs" });
    expect(roasOf({ spend_minor: 1000, ours: [] }, "EUR")).toEqual({ kind: "none" });
    expect(roasOf({ spend_minor: 0, ours: [ours("EUR", 3000)] }, "EUR")).toEqual({ kind: "none" });
  });
});

describe("isUnavailable", () => {
  it("is true for the five not-ready codes and false for others", () => {
    for (const code of ["meta.not_connected", "meta.not_active", "meta.no_ad_account", "meta.ads_read_missing", "meta.disabled"]) {
      expect(isUnavailable(new ApiError(404, code, "x"))).toBe(true);
    }
    expect(isUnavailable(new ApiError(502, "meta.graph_error", "x"))).toBe(false);
    expect(isUnavailable(new Error("x"))).toBe(false);
  });
});

describe("composeSummaryText", () => {
  for (const locale of LOCALES) {
    it(`${locale}: with findings, one line each, no placeholder left`, () => {
      const findings = Object.keys(FINDING_KEYS).map((c) => finding(c, VALUES[c]));
      const text = composeSummaryText(summary({ findings }), tFor(locale), money);
      expect(text).toContain("200.00 EUR");
      expect(text).toContain("100.00 EUR");
      expect(text).toContain("1500.00 CZK");
      expect(text).not.toMatch(/\{[a-zA-Z_]+\}/);
      expect(text.split("\n").filter((l) => l.startsWith("- "))).toHaveLength(findings.length);
    });
    it(`${locale}: with no findings says nothing is strange`, () => {
      const text = composeSummaryText(summary(), tFor(locale), money);
      expect(text).toContain(translate(locale, "adsov.findings.none"));
    });
  }
  it("never converts: no paid orders and several currencies stay as they are", () => {
    const en = tFor("en");
    expect(composeSummaryText(summary({ totals: { ...summary().totals, our_orders_by_currency: [] } }), en, money)).toContain("no paid orders");
    const two = composeSummaryText(
      summary({ totals: { ...summary().totals, our_orders_by_currency: [{ currency: "EUR", orders: 1, revenue_minor: 100 }, { currency: "CZK", orders: 2, revenue_minor: 2000 }] } }),
      en,
      money,
    );
    expect(two).toContain("1.00 EUR");
    expect(two).toContain("20.00 CZK");
  });
  it("English reads as plain sentences", () => {
    const text = composeSummaryText(summary(), tFor("en"), money);
    expect(text).toContain("Spent: 200.00 EUR. The week before: 100.00 EUR.");
    expect(text).toContain("Meta counts 8 purchases. The week before: 5.");
    expect(text).toContain("Campaigns running: 2. Paused: 1.");
  });
});
