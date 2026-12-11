// @vitest-environment jsdom
/**
 * Goods sold as a category (migration 0238, spec 71 §4.3, §12): only an add-on
 * offers the "goods, does not admit" mark; on a category with sold tickets
 * the card first says how many tickets stop admitting and that the ones
 * already in MACS must be struck by the MACS operator, then sends
 * admits=false. Turning it off sends admits=true at once, and goods cannot be
 * made a main category without turning the mark off first.
 */
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

vi.mock("@/lib/api/endpoints", () => ({
  updateTier: vi.fn(),
  fetchTierSchedule: vi.fn(),
  putTierSchedule: vi.fn(),
  listSmartPrice: vi.fn(async () => ({ rules: [] })),
}));
vi.mock("@/components/SmartPriceSection", () => ({
  SmartPriceSection: () => null,
  smartPriceQueryKey: (org: string, session: string) => ["smartPrice", org, session],
}));

import { CategoryCard } from "@/components/CategoryCard";
import { updateTier } from "@/lib/api/endpoints";
import type { TicketTierItem } from "@/lib/api/types";
import { I18nProvider } from "@/lib/i18n";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const roots: Root[] = [];

function tier(over: Record<string, unknown>): TicketTierItem {
  return {
    id: "t-wine",
    session_id: "s1",
    name: "Wine",
    pricing_mode: "fixed",
    price_amount: 1000,
    currency: "EUR",
    capacity: 20,
    quantity: 20,
    sold: 0,
    held: 0,
    available: 20,
    sort_order: 1,
    is_open: true,
    is_addon: true,
    admits: true,
    kind: "ga",
    created_at: "2026-12-01T00:00:00Z",
    updated_at: "2026-12-01T00:00:00Z",
    ...over,
  } as unknown as TicketTierItem;
}
const main = tier({ id: "t-main", name: "Entry", is_addon: false });

beforeEach(() => vi.mocked(updateTier).mockReset().mockResolvedValue({} as never));
afterEach(() => {
  while (roots.length > 0) act(() => (roots.pop() as Root).unmount());
  document.body.innerHTML = "";
});

const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms));
const byId = (id: string) => document.querySelector('[data-testid="' + id + '"]') as HTMLElement | null;

async function mount(t: TicketTierItem) {
  const el = document.createElement("div");
  document.body.appendChild(el);
  const root = createRoot(el);
  roots.push(root);
  await act(async () => {
    root.render(
      <QueryClientProvider client={new QueryClient()}>
        <I18nProvider locale="en">
          <CategoryCard
            orgId="o1"
            eventId="e1"
            sessionId="s1"
            tierId={t.id}
            tiers={[main, t]}
            timezone="Europe/Madrid"
            salesEndAt={null}
            onClose={() => undefined}
          />
        </I18nProvider>
      </QueryClientProvider>,
    );
    await sleep(0);
  });
}

async function press(testId: string) {
  const b = byId(testId);
  expect(b, testId).not.toBeNull();
  await act(async () => {
    (b as HTMLElement).click();
    await sleep(30);
  });
}

describe("goods sold as a category", () => {
  it("is offered on an add-on only", async () => {
    await mount(tier({ is_addon: false }));
    expect(byId("goods-btn")).toBeNull();
  });

  it("warns about sold tickets and MACS before it marks the goods", async () => {
    await mount(tier({ sold: 12 }));
    await press("goods-btn");
    expect(updateTier).not.toHaveBeenCalled();
    const confirm = byId("goods-confirm");
    expect(confirm?.textContent).toContain("12");
    expect(confirm?.textContent).toContain("MACS");
    await press("goods-save");
    expect(updateTier).toHaveBeenCalledWith(expect.objectContaining({ tierId: "t-wine" }), { admits: false });
  });

  it("marks goods with no sold ticket at once", async () => {
    await mount(tier({ sold: 0 }));
    await press("goods-btn");
    expect(updateTier).toHaveBeenCalledWith(expect.objectContaining({ tierId: "t-wine" }), { admits: false });
  });

  it("turns the mark off at once and hides the main-category switch while it is on", async () => {
    await mount(tier({ admits: false, sold: 5 }));
    expect(byId("addon-btn")).toBeNull();
    await press("goods-btn");
    expect(updateTier).toHaveBeenCalledWith(expect.objectContaining({ tierId: "t-wine" }), { admits: true });
  });
});
