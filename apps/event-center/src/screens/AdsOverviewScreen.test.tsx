// @vitest-environment jsdom
/**
 * "Advertising -> What is running in ads": the not-ready state with its link, findings, the campaign table with
 * the differences visible, the expansion, the period buttons, the copy buttons, and the owner-only gate.
 */
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

vi.mock("@/components/ScreenHelp", () => ({ ScreenHelp: () => null }));
const can = vi.fn(() => true);
vi.mock("@/screens/OrgLayout", () => ({ useOrg: () => ({ orgId: "org1", access: { can } }) }));
vi.mock("@tanstack/react-router", () => ({ Link: (p: { children: unknown; to: string; "data-testid"?: string }) => <a href={p.to} data-testid={p["data-testid"]}>{p.children as string}</a> }));
vi.mock("@/lib/api/metaApi", () => ({ fetchMetaAds: vi.fn(), fetchMetaAdsSummary: vi.fn() }));

import { fetchMetaAds, fetchMetaAdsSummary, type MetaAdsCampaign, type MetaAdsReport, type MetaAdsSummary } from "@/lib/api/metaApi";
import { ApiError } from "@/lib/api/http";
import { I18nProvider } from "@/lib/i18n";
import { UTM_TEMPLATE } from "@/lib/adsOverview";
import { AdsOverviewScreen, AdsOverviewView } from "@/screens/AdsOverviewScreen";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const roots: Root[] = [];
const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms));

function campaign(over: Partial<MetaAdsCampaign> = {}): MetaAdsCampaign {
  return {
    id: "c1",
    name: "Spring sale",
    status: "running",
    status_raw: "ACTIVE",
    objective: "sales_site",
    objective_raw: "OUTCOME_SALES",
    start_date: "2026-12-01",
    end_date: null,
    daily_budget_minor: 2000,
    lifetime_budget_minor: null,
    spend_minor: 10000,
    reach: 12345,
    impressions: 20000,
    clicks: 300,
    meta_purchases: 9,
    meta_purchase_value_minor: 30000,
    cost_per_purchase_minor: 1111,
    ours: [{ currency: "EUR", orders: 2, revenue_minor: 25000, match_by_id: 2, match_by_name: 0 }],
    flags: ["purchases_mismatch"],
    adsets: [
      {
        id: "s1",
        name: "Prague 25-45",
        status: "paused",
        status_raw: "PAUSED",
        daily_budget_minor: null,
        spend_minor: 7000,
        reach: 1,
        impressions: 1,
        clicks: 1,
        meta_purchases: 1,
        meta_purchase_value_minor: 1,
        cost_per_purchase_minor: null,
        ads: [
          { id: "a1", name: "Poster", status: "rejected", status_raw: "DISAPPROVED", spend_minor: 3000, reach: 1, impressions: 1, clicks: 1, meta_purchases: 0, meta_purchase_value_minor: 0, cost_per_purchase_minor: null },
        ],
      },
    ],
    ...over,
  };
}

function report(campaigns: MetaAdsCampaign[], over: Partial<MetaAdsReport> = {}): MetaAdsReport {
  return {
    ad_account: { meta_id: "act_1", name: "Main", currency: "EUR", timezone: "Europe/Madrid" },
    period: { since: "2026-11-08", until: "2026-12-07", days: 30 },
    totals: { spend_minor: 10000, impressions: 1, clicks: 1, meta_purchases: 9, meta_purchase_value_minor: 30000 },
    campaigns,
    reconciliation: { orders_total: 10, orders_tagged: 6, orders_untagged: 4, unmatched_meta: { orders: 3, by_currency: [] } },
    truncated: false,
    ...over,
  } as MetaAdsReport;
}

function summary(over: Partial<MetaAdsSummary> = {}): MetaAdsSummary {
  return {
    period: { since: "2026-12-01", until: "2026-12-07", days: 7 },
    previous_period: { since: "2026-11-24", until: "2026-11-30", days: 7 },
    ad_account: { meta_id: "act_1", name: "Main", currency: "EUR", timezone: "Europe/Madrid" },
    totals: { spend_minor: 20000, meta_purchases: 8, meta_purchase_value_minor: 1, our_orders_by_currency: [{ currency: "CZK", orders: 3, revenue_minor: 150000 }], running_campaigns: 2, paused_campaigns: 1 },
    previous_totals: { spend_minor: 10000, meta_purchases: 5 },
    top_campaigns: [],
    findings: [],
    ...over,
  };
}

function mount(node: React.ReactElement, locale = "en"): HTMLElement {
  localStorage.setItem("arena.events.locale", locale);
  const el = document.createElement("div");
  document.body.appendChild(el);
  const root = createRoot(el);
  roots.push(root);
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  act(() => root.render(<QueryClientProvider client={qc}><I18nProvider>{node}</I18nProvider></QueryClientProvider>));
  return el;
}

const base = { summary: undefined, summaryError: null, summaryLoading: false, report: undefined, reportError: null, reportLoading: false, days: 30 as const, onDays: () => undefined };
const q = (el: HTMLElement, id: string) => el.querySelector(`[data-testid="${id}"]`);

beforeEach(() => {
  vi.mocked(fetchMetaAds).mockReset();
  vi.mocked(fetchMetaAdsSummary).mockReset();
  can.mockReturnValue(true);
});
afterEach(() => {
  for (const r of roots.splice(0)) act(() => r.unmount());
  localStorage.clear();
  sessionStorage.clear();
  document.body.innerHTML = "";
});

describe("AdsOverviewView", () => {
  it("shows a calm state with a link for every not-ready code, never the red error", () => {
    for (const code of ["meta.not_connected", "meta.not_active", "meta.no_ad_account", "meta.ads_read_missing", "meta.disabled"]) {
      const el = mount(<AdsOverviewView {...base} summaryError={new ApiError(404, code, "x")} renderMetaLink={(l) => <a href="/ads/meta" data-testid="go">{l}</a>} />);
      expect(q(el, "ads-ov-unavailable"), code).not.toBeNull();
      expect(q(el, "go")?.textContent).toBe("Open the Meta settings");
      expect(el.querySelector('[role="alert"]')).toBeNull();
    }
  });

  it("shows any other error as an error notice", () => {
    const el = mount(<AdsOverviewView {...base} reportError={new ApiError(502, "meta.graph_error", "x")} />);
    expect(q(el, "ads-ov-report-error")).not.toBeNull();
    expect(q(el, "ads-ov-unavailable")).toBeNull();
  });

  it("says nothing strange when there are no findings", () => {
    const el = mount(<AdsOverviewView {...base} summary={summary()} />);
    expect(q(el, "ads-ov-no-findings")?.textContent).toBe("We found nothing strange.");
    expect(q(el, "ads-ov-spent")?.textContent).toContain("200.00");
    expect(q(el, "ads-ov-orders")?.textContent).toContain("CZK");
  });

  it("lists findings as sentences with the severity in words", () => {
    const el = mount(
      <AdsOverviewView
        {...base}
        summary={summary({
          findings: [
            { code: "rejected_ad", severity: "alert", campaign_name: "Spring sale", ad_name: "Poster", values: { spend_minor: 3000 } },
            { code: "unmatched_meta", severity: "warn", values: { orders: 4 } },
          ],
        })}
      />,
    );
    const a = q(el, "ads-ov-finding-rejected_ad")!;
    expect(a.getAttribute("data-severity")).toBe("alert");
    expect(a.textContent).toContain("Alert");
    expect(a.textContent).toContain("Meta rejected the ad Poster");
    expect(q(el, "ads-ov-finding-unmatched_meta")?.textContent).toContain("Check");
  });

  it("copies the summary text", async () => {
    const writeText = vi.fn().mockResolvedValue(undefined);
    Object.defineProperty(navigator, "clipboard", { value: { writeText }, configurable: true });
    const el = mount(<AdsOverviewView {...base} summary={summary()} />);
    await act(async () => (q(el, "ads-ov-copy") as HTMLButtonElement).click());
    expect(writeText).toHaveBeenCalledOnce();
    expect(writeText.mock.calls[0]![0]).toContain("Summary of the week");
    expect(q(el, "ads-ov-copy-note")?.textContent).toBe("We copied the summary.");
  });

  it("shows the table with plain words, both counts and the difference flag", () => {
    const el = mount(<AdsOverviewView {...base} report={report([campaign()])} />);
    expect(q(el, "ads-ov-status-c1")?.textContent).toBe("Running");
    expect(q(el, "ads-ov-campaign-c1")?.textContent).toContain("Sales on the site");
    expect(q(el, "ads-ov-meta-c1")?.textContent).toBe("Meta counts 9 purchases");
    expect(q(el, "ads-ov-ours-c1")?.textContent).toBe("In your orders: 2");
    expect(q(el, "ads-ov-roas-c1")?.textContent).toBe("2.5 per 1 spent");
    expect(q(el, "ads-ov-flags-c1")?.textContent).toBe("The purchases differ");
    expect(q(el, "ads-ov-rec-unmatched")?.textContent).toBe("Orders from Meta without a campaign: 3.");
    expect(q(el, "ads-ov-rec-counts")?.textContent).toContain("Without labels: 4");
  });

  it("shows week tiles with the change against the week before", () => {
    const el = mount(<AdsOverviewView {...base} summary={summary()} />);
    expect(q(el, "ads-ov-spent")?.textContent).toContain("+100%");
    expect(q(el, "ads-ov-purchases")?.textContent).toContain("+60%");
    expect(q(el, "ads-ov-orders")?.textContent).not.toContain("week before");
  });

  it("draws spend and revenue on one axis, never another currency", () => {
    const other = campaign({ id: "c2", name: "Czech", spend_minor: 5000, ours: [{ currency: "CZK", orders: 1, revenue_minor: 9990000, match_by_id: 1, match_by_name: 0 }] });
    const el = mount(<AdsOverviewView {...base} report={report([campaign(), other])} />);
    const bars = [...el.querySelectorAll<HTMLElement>('[data-testid="ads-ov-chart-money"] .bars-track > div')];
    // c1: spend 10000 and revenue 25000 (the axis); c2: spend only.
    expect(bars.map((b) => b.style.width)).toEqual(["40%", "100%", "20%"]);
    expect(q(el, "ads-ov-chart-money")?.textContent).toContain("Revenue in another currency (no bar)");
    expect(q(el, "ads-ov-chart-orders")?.textContent).toContain("Meta: 9");
  });

  it("does not compute return when the sales are in another currency", () => {
    const c = campaign({ ours: [{ currency: "CZK", orders: 2, revenue_minor: 99900, match_by_id: 2, match_by_name: 0 }], flags: ["currency_differs"] });
    const el = mount(<AdsOverviewView {...base} report={report([c])} />);
    expect(q(el, "ads-ov-roas-c1")?.textContent).toBe("The currencies differ");
    expect(q(el, "ads-ov-revenue-c1")?.textContent).toContain("CZK");
    expect(q(el, "ads-ov-flags-c1")?.textContent).toBe("Sales in another currency");
  });

  it("expands a campaign to its ad sets and ads", () => {
    sessionStorage.setItem("arena.ec.adsov.statusFilter", "all");
    const el = mount(<AdsOverviewView {...base} report={report([campaign()])} />);
    expect(q(el, "ads-ov-detail-c1")).toBeNull();
    act(() => (q(el, "ads-ov-toggle-c1") as HTMLButtonElement).click());
    expect(q(el, "ads-ov-adset-s1")?.textContent).toContain("Prague 25-45");
    expect(q(el, "ads-ov-adset-s1")?.textContent).toContain("Paused");
    expect(q(el, "ads-ov-ad-a1")?.textContent).toContain("Rejected");
    expect(q(el, "ads-ov-ad-a1")?.textContent).toContain("30.00");
    act(() => (q(el, "ads-ov-toggle-c1") as HTMLButtonElement).click());
    expect(q(el, "ads-ov-detail-c1")).toBeNull();
  });

  it("switches the period and shows the UTM template in its own block", async () => {
    const onDays = vi.fn();
    const writeText = vi.fn().mockResolvedValue(undefined);
    Object.defineProperty(navigator, "clipboard", { value: { writeText }, configurable: true });
    const el = mount(<AdsOverviewView {...base} onDays={onDays} report={report([])} />);
    act(() => (q(el, "ads-ov-days-90") as HTMLButtonElement).click());
    expect(onDays).toHaveBeenCalledWith(90);
    expect(q(el, "ads-ov-days-30")?.getAttribute("aria-pressed")).toBe("true");
    expect(q(el, "ads-ov-empty")).not.toBeNull();
    expect(q(el, "ads-ov-utm-template")?.textContent).toBe(UTM_TEMPLATE);
    expect(UTM_TEMPLATE).toBe("utm_source=facebook&utm_campaign={{campaign.id}}&utm_term={{adset.id}}&utm_content={{ad.id}}");
    await act(async () => (q(el, "ads-ov-utm-copy") as HTMLButtonElement).click());
    expect(writeText).toHaveBeenCalledWith(UTM_TEMPLATE);
  });

  it("speaks Russian", () => {
    sessionStorage.setItem("arena.ec.adsov.statusFilter", "all");
    const el = mount(<AdsOverviewView {...base} summary={summary()} report={report([campaign({ status: "no_budget" })])} />, "ru");
    expect(q(el, "ads-ov-no-findings")?.textContent).toBe("Ничего странного не нашли.");
    expect(q(el, "ads-ov-status-c1")?.textContent).toBe("Нет бюджета");
  });
});

describe("AdsOverviewScreen", () => {
  it("asks for the owner when the person lacks org.update", () => {
    can.mockReturnValue(false);
    const el = mount(<AdsOverviewScreen />);
    expect(q(el, "ads-overview-owner-only")).not.toBeNull();
    expect(fetchMetaAds).not.toHaveBeenCalled();
  });

  it("reads the summary and the 30-day report, and reloads on a new period", async () => {
    vi.mocked(fetchMetaAdsSummary).mockResolvedValue(summary());
    vi.mocked(fetchMetaAds).mockResolvedValue(report([campaign()]));
    const el = mount(<AdsOverviewScreen />);
    await act(async () => sleep(20));
    expect(fetchMetaAds).toHaveBeenCalledWith("org1", 30);
    expect(q(el, "ads-ov-table")).not.toBeNull();
    await act(async () => (q(el, "ads-ov-days-7") as HTMLButtonElement).click());
    await act(async () => sleep(20));
    expect(fetchMetaAds).toHaveBeenCalledWith("org1", 7);
  });

  it("shows the not-connected state when the API says so", async () => {
    vi.mocked(fetchMetaAdsSummary).mockRejectedValue(new ApiError(404, "meta.not_connected", "x"));
    vi.mocked(fetchMetaAds).mockRejectedValue(new ApiError(404, "meta.not_connected", "x"));
    const el = mount(<AdsOverviewScreen />);
    await act(async () => sleep(20));
    expect(q(el, "ads-ov-unavailable")).not.toBeNull();
    expect(q(el, "ads-ov-meta-link")).not.toBeNull();
  });
});

describe("AdsOverviewView status filter", () => {
  const stopped = () => campaign({ id: "c2", name: "Old", status: "paused", flags: [], adsets: [{ ...campaign().adsets[0]!, id: "s2", status: "paused", ads: [] }] });
  const mixed = (status = "paused") => campaign({ id: "c3", name: "Mixed", status: status as MetaAdsCampaign["status"], flags: [], adsets: [{ ...campaign().adsets[0]!, id: "s3", status: "running", ads: [{ ...campaign().adsets[0]!.ads[0]!, id: "a3", status: "running" }, { ...campaign().adsets[0]!.ads[0]!, id: "a4", status: "paused" }] }] });
  const click = (el: HTMLElement, id: string) => act(() => (q(el, id) as HTMLButtonElement).click());

  it("defaults to running and shows counts on campaigns", () => {
    const el = mount(<AdsOverviewView {...base} report={report([campaign(), stopped(), mixed()])} />);
    expect(q(el, "ads-ov-filter-running")?.textContent).toBe("Running · 1");
    expect(q(el, "ads-ov-filter-not_running")?.textContent).toBe("Not running · 2");
    expect(q(el, "ads-ov-filter-all")?.textContent).toBe("All · 3");
    expect(q(el, "ads-ov-campaign-c1")).not.toBeNull();
    expect(q(el, "ads-ov-campaign-c2")).toBeNull();
    expect(q(el, "ads-ov-campaign-c3")).toBeNull();
  });

  it("shows only matching ad sets and ads inside a campaign", () => {
    const el = mount(<AdsOverviewView {...base} report={report([mixed("running")])} />);
    act(() => (q(el, "ads-ov-toggle-c3") as HTMLButtonElement).click());
    expect(q(el, "ads-ov-adset-s3")).not.toBeNull();
    expect(q(el, "ads-ov-ad-a3")).not.toBeNull();
    expect(q(el, "ads-ov-ad-a4")).toBeNull();
    click(el, "ads-ov-filter-not_running");
    expect(q(el, "ads-ov-campaign-c3")).toBeNull();
    expect(sessionStorage.getItem("arena.ec.adsov.statusFilter")).toBe("not_running");
  });

  it("remembers the choice and shows an empty notice with a way back to all", () => {
    sessionStorage.setItem("arena.ec.adsov.statusFilter", "not_running");
    const el = mount(<AdsOverviewView {...base} report={report([{ ...campaign(), adsets: [] }])} />);
    expect(q(el, "ads-ov-filter-empty")?.textContent).toContain("Nothing in this group.");
    click(el, "ads-ov-filter-show-all");
    expect(q(el, "ads-ov-campaign-c1")).not.toBeNull();
    expect(q(el, "ads-ov-filter-empty")).toBeNull();
  });
});
