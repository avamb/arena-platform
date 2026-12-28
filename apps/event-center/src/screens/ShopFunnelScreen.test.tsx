// @vitest-environment jsdom
/**
 * The sales funnel of the shop: "no data" instead of a zero, the line about a window the browser steps do not
 * cover, campaign names, products, the refusal without shop.read and the gate of the shop module.
 */
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { RouterProvider, createMemoryHistory, createRootRoute, createRoute, createRouter } from "@tanstack/react-router";
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

const ORG = "11111111-1111-4111-8111-111111111111";
const state = vi.hoisted(() => ({ canRead: true, modules: ["shop"] as string[], shopMode: null as string | null }));

vi.mock("@/screens/OrgLayout", () => ({
  useOrg: () => ({
    orgId: "11111111-1111-4111-8111-111111111111",
    orgName: "Teatr",
    access: { can: (p: string) => p !== "shop.read" || state.canRead, data: { platform_superadmin: false } },
  }),
}));
vi.mock("@/lib/auth", () => ({
  useMe: () => ({
    data: { organization_memberships: [{ org_id: "11111111-1111-4111-8111-111111111111", modules: state.modules, shop_mode: state.shopMode }] },
    error: null,
  }),
}));
vi.mock("@/components/ScreenHelp", () => ({ ScreenHelp: () => null }));
vi.mock("@/lib/api/endpoints", () => ({ fetchShopFunnel: vi.fn() }));

import { fetchShopFunnel } from "@/lib/api/endpoints";
import type { ShopFunnelResponse, ShopFunnelStep } from "@/lib/api/types";
import { I18nProvider, type Locale } from "@/lib/i18n";
import { SHOP_FUNNEL_STEPS } from "@/lib/shopFunnel";
import { ShopFunnelScreen } from "@/screens/ShopFunnelScreen";
import { shopGated } from "@/screens/ShopGate";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
window.scrollTo = () => undefined;

const roots: Root[] = [];

const steps = (counts: (number | null)[]): ShopFunnelStep[] =>
  SHOP_FUNNEL_STEPS.map((step, i) => ({ step, count: counts[i], suspect_count: 0, share_of_previous: null }));

function funnel(over: Partial<ShopFunnelResponse> = {}): ShopFunnelResponse {
  return {
    from: "2026-12-01",
    to: "2026-12-28",
    timezone: "Asia/Jerusalem",
    browser_since: "2026-11-01",
    steps: steps([100, 60, 20, 10, 8, 6, 5]),
    paid_orders: 5,
    revenue: [{ currency: "EUR", amount_minor: 12300 }],
    sources: [
      {
        utm_source: "fb",
        utm_campaign: "120210000000001",
        utm_campaign_name: "Winter sale",
        traffic_kind: "ad",
        steps: steps([50, 30, 10, 5, 4, 3, 2]),
        paid_orders: 2,
        revenue: [{ currency: "EUR", amount_minor: 4000 }],
      },
    ],
    traffic_summary: { ad_views: 50, other_views: 40, meta_unlabeled_views: 10 },
    products: [{ product_id: "p1", slug: "honey", title: "Honey", product_view: 40, add_to_cart: 12, paid: 3 }],
    ...over,
  };
}

const noBrowser = (): ShopFunnelResponse =>
  funnel({
    browser_since: null,
    steps: steps([null, null, null, null, 8, 6, 5]),
    sources: [{ ...funnel().sources[0], steps: steps([null, null, null, null, 4, 3, 2]) }],
    traffic_summary: null,
    products: [{ product_id: "p1", slug: "honey", title: "Honey", product_view: null, add_to_cart: null, paid: 3 }],
  });

beforeEach(() => {
  state.canRead = true;
  state.modules = ["shop"];
  state.shopMode = "full";
  vi.mocked(fetchShopFunnel).mockReset();
  vi.mocked(fetchShopFunnel).mockResolvedValue(funnel());
});
afterEach(() => {
  while (roots.length > 0) act(() => (roots.pop() as Root).unmount());
  document.body.innerHTML = "";
});

const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms));
const byId = (el: HTMLElement, id: string) => el.querySelector('[data-testid="' + id + '"]') as HTMLElement;
const counts = (el: HTMLElement) => [...el.querySelectorAll('[data-testid="funnel-count"]')].map((x) => x.textContent);
const cells = (row: HTMLElement) => [...row.querySelectorAll("td")].map((x) => x.textContent);

async function mount(locale: Locale = "en"): Promise<HTMLElement> {
  const rootRoute = createRootRoute();
  const page = createRoute({ getParentRoute: () => rootRoute, path: "/o/$orgId/shop/funnel", component: shopGated(ShopFunnelScreen) });
  const orders = createRoute({ getParentRoute: () => rootRoute, path: "/o/$orgId/shop/orders", component: () => <p data-testid="orders-page">orders</p> });
  const router = createRouter({ routeTree: rootRoute.addChildren([page, orders]), history: createMemoryHistory({ initialEntries: [`/o/${ORG}/shop/funnel`] }) });
  const el = document.createElement("div");
  document.body.appendChild(el);
  const root = createRoot(el);
  roots.push(root);
  await act(async () => {
    root.render(
      <QueryClientProvider client={new QueryClient()}>
        <I18nProvider locale={locale}>
          <RouterProvider router={router} />
        </I18nProvider>
      </QueryClientProvider>,
    );
    await sleep(50);
  });
  // The router and the query need a few turns.
  for (let i = 0; i < 40; i++) {
    await act(async () => {
      await sleep(25);
    });
    if ((el.textContent ?? "") !== "" && byId(el, "loading") === null) break;
  }
  return el;
}

describe("the shop funnel screen", () => {
  it("draws the seven steps, the paid orders, the revenue and the tab", async () => {
    const el = await mount();
    expect(counts(el)).toEqual(["100", "60", "20", "10", "8", "6", "5"]);
    expect(byId(el, "shop-funnel-paid-orders").textContent).toContain("5");
    expect(byId(el, "funnel-revenue").textContent).toContain("123");
    expect(byId(el, "shop-funnel-coverage")).toBeNull();
    expect(byId(el, "shop-nav-funnel")).not.toBeNull();
  });

  it("names the campaign, keeps the id in the title and marks the kind", async () => {
    const el = await mount();
    const row = byId(el, "funnel-source");
    expect(row.textContent).toContain("Facebook");
    expect(row.querySelector('[title="120210000000001"]')?.textContent).toBe("Winter sale");
    expect(byId(row, "funnel-traffic-kind").dataset.kind).toBe("ad");
    expect(byId(el, "funnel-refresh-names")).toBeNull();
    expect(byId(el, "funnel-traffic-summary").textContent).toContain("From ads: 50");
  });

  it("offers to refresh the names while a campaign is a bare id", async () => {
    vi.mocked(fetchShopFunnel).mockResolvedValue(funnel({ sources: [{ ...funnel().sources[0], utm_campaign_name: null }] }));
    const el = await mount();
    await act(async () => {
      byId(el, "funnel-refresh-names").click();
      await sleep(20);
    });
    expect(fetchShopFunnel).toHaveBeenLastCalledWith(ORG, { from: "", to: "", refreshNames: true });
  });

  it("lists the products", async () => {
    const el = await mount();
    const row = byId(el, "shop-funnel-product");
    expect(row.querySelector("th")?.textContent).toBe("Honey");
    expect(cells(row)).toEqual(["40", "12", "3"]);
  });

  it("says 'no data' for unknown counts in steps, sources and products, never a zero", async () => {
    vi.mocked(fetchShopFunnel).mockResolvedValue(noBrowser());
    const el = await mount();
    expect(counts(el)).toEqual(["no data", "no data", "no data", "no data", "8", "6", "5"]);
    expect(el.querySelectorAll(".funnel-bar")).toHaveLength(3);
    expect(cells(byId(el, "funnel-source")).slice(1, 7)).toEqual(["no data", "no data", "no data", "no data", "4", "3"]);
    expect(cells(byId(el, "shop-funnel-product"))).toEqual(["no data", "no data", "3"]);
    expect(byId(el, "shop-funnel-coverage").textContent).toBe("Browser steps were not counted in this period.");
    expect(byId(el, "funnel-traffic-summary")).toBeNull();
  });

  it("says the same when the counters start after the window", async () => {
    vi.mocked(fetchShopFunnel).mockResolvedValue({ ...noBrowser(), browser_since: "2027-01-05" });
    const el = await mount();
    expect(byId(el, "shop-funnel-coverage").textContent).toBe("Browser steps were not counted in this period.");
  });

  it("says from which day the browser steps are counted when they cover a part of the window", async () => {
    vi.mocked(fetchShopFunnel).mockResolvedValue(funnel({ browser_since: "2026-12-20" }));
    const el = await mount("ru");
    expect(byId(el, "shop-funnel-coverage").textContent).toBe("Шаги в браузере считаются с 2026-12-20, заказы — за весь период.");
  });

  it("says there is no data only without a count and an order", async () => {
    vi.mocked(fetchShopFunnel).mockResolvedValue({ ...noBrowser(), steps: steps([null, null, null, null, 0, 0, 0]), paid_orders: 0, sources: [], products: [] });
    const el = await mount();
    expect(el.textContent).toContain("There is no data for this period.");
    expect(byId(el, "funnel-main")).toBeNull();
    expect(byId(el, "shop-funnel-coverage")).not.toBeNull();
  });

  it("asks for the preset window", async () => {
    const el = await mount();
    await act(async () => {
      byId(el, "funnel-preset-7").click();
      await sleep(20);
    });
    const window = vi.mocked(fetchShopFunnel).mock.lastCall?.[1];
    expect(window?.from).toMatch(/^\d{4}-\d{2}-\d{2}$/);
    expect(window?.to).toMatch(/^\d{4}-\d{2}-\d{2}$/);
  });

  it("explains itself without shop.read and asks nothing", async () => {
    state.canRead = false;
    const el = await mount();
    expect(byId(el, "shop-no-access")).not.toBeNull();
    expect(byId(el, "shop-funnel")).toBeNull();
    expect(fetchShopFunnel).not.toHaveBeenCalled();
  });

  it("is closed without the shop module", async () => {
    state.modules = [];
    state.shopMode = null;
    const el = await mount();
    expect(byId(el, "shop-not-connected")).not.toBeNull();
    expect(fetchShopFunnel).not.toHaveBeenCalled();
  });

  it("goes to the orders when only the orders are left", async () => {
    state.modules = [];
    state.shopMode = "orders_only";
    const el = await mount();
    expect(byId(el, "orders-page")).not.toBeNull();
    expect(byId(el, "shop-funnel")).toBeNull();
  });
});
