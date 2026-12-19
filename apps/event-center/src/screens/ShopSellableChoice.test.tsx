// @vitest-environment jsdom
/** The plan editor and the sale fields offer only what can be sold (ABH-741). */
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, type ReactNode } from "react";
import { createRoot, type Root } from "react-dom/client";
import { RouterProvider, createMemoryHistory, createRootRoute, createRouter } from "@tanstack/react-router";
import { afterEach, describe, expect, it, vi } from "vitest";

vi.mock("@/lib/api/shopApi", () => ({ fetchShopSettings: vi.fn(), listShopProducts: vi.fn(), uploadShopImage: vi.fn() }));
vi.mock("@/components/ScreenHelp", () => ({ ScreenHelp: () => null }));
vi.mock("@/components/RichTextField", () => ({ RichTextField: () => null }));

import { ShopSaleFields } from "@/components/ShopSaleFields";
import type { ShopProduct } from "@/lib/api/types";
import { I18nProvider } from "@/lib/i18n";
import { saleDraft, type SaleDraft } from "@/lib/shopSales";
import { PlanEditor } from "@/screens/ShopSubscriptionPlansScreen";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
window.scrollTo = () => {};
const roots: Root[] = [];
afterEach(() => { roots.forEach((r) => act(() => r.unmount())); roots.length = 0; document.body.innerHTML = ""; });

const v = (id: string, stock: number, track = true) => ({ id, title: "Default Title", price_minor: 100, stock, track_stock: track });
const p = (id: string, status: string, variants: ReturnType<typeof v>[]) => ({ id, title: `P-${id}`, status, kind: "physical", variants }) as unknown as ShopProduct;
const products = [p("a", "active", [v("a1", 5)]), p("b", "archived", [v("b1", 5)]), p("c", "active", [v("c1", 0)])];

async function mount(node: ReactNode): Promise<HTMLElement> {
  const el = document.createElement("div");
  document.body.appendChild(el);
  const root = createRoot(el);
  roots.push(root);
  const router = createRouter({ routeTree: createRootRoute({ component: () => <>{node}</> }), history: createMemoryHistory({ initialEntries: ["/"] }) });
  await act(async () => {
    await router.load();
    root.render(<QueryClientProvider client={new QueryClient()}><I18nProvider locale="en"><RouterProvider router={router} /></I18nProvider></QueryClientProvider>);
    await new Promise((r) => setTimeout(r, 10));
  });
  return el;
}
const has = (el: HTMLElement, id: string) => el.querySelector(`[data-testid="${id}"]`) !== null;

describe("PlanEditor choice", () => {
  const editor = (items: readonly ShopProduct[], plan: never = null as never) => (
    <PlanEditor orgId="o" plan={plan} products={items} currency="ILS" timezone="Asia/Jerusalem" onSaved={() => {}} onClose={() => {}} />
  );
  it("offers only active products in stock", async () => {
    const el = await mount(editor(products));
    expect(has(el, "sub-plan-variant-a1")).toBe(true);
    expect(has(el, "sub-plan-variant-b1")).toBe(false);
    expect(has(el, "sub-plan-variant-c1")).toBe(false);
  });
  it("shows an explanation when nothing can be chosen", async () => {
    const el = await mount(editor([products[1], products[2]]));
    expect(has(el, "sub-plan-no-variants")).toBe(true);
  });
  it("keeps a chosen archived or empty variant, marked", async () => {
    const plan = { id: "p", version: 1, currency: "ILS", items: [{ variant_id: "b1" }, { variant_id: "c1" }] } as never;
    const el = await mount(editor(products, plan));
    expect(el.textContent).toContain("P-b (Archived)");
    expect(el.textContent).toContain("P-c (Not in stock)");
  });
});

describe("ShopSaleFields choice", () => {
  const fields = (items: readonly ShopProduct[], change: Partial<SaleDraft>) => (
    <ShopSaleFields orgId="o" draft={{ ...saleDraft(null, "Asia/Jerusalem", "ILS", 0), ...change }} onChange={() => {}} products={items}
      status="draft" currency="ILS" zone="Asia/Jerusalem" now={() => 0} disabled={false} uploading={false} onUploading={() => {}} canUpload={false} canViewImage={false} />
  );
  it("offers only active products in stock", async () => {
    const el = await mount(fields(products, { scope: "selected" }));
    expect(el.textContent).toContain("P-a");
    expect(el.textContent).not.toContain("P-b");
    expect(el.textContent).not.toContain("P-c");
  });
  it("explains an empty choice", async () => {
    const el = await mount(fields([products[1]], { scope: "selected" }));
    expect(has(el, "shop-sale-no-products")).toBe(true);
    expect(el.textContent).toContain("only active products that are in stock");
  });
  it("keeps a chosen archived or empty product, marked", async () => {
    const el = await mount(fields(products, { scope: "selected", products: ["b", "c"] }));
    expect(el.textContent).toContain("P-b (Archived)");
    expect(el.textContent).toContain("P-c (Not in stock)");
  });
});
