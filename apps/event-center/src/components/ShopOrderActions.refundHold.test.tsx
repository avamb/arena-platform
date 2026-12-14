// @vitest-environment jsdom
/**
 * While a refund holds the goods (`refund_hold`: a refund in progress, or part of the money of a parked order already
 * went back), the card says which and "Complete the order" and "Handed to courier" stay off: the server refuses both
 * (409 shop.refund_in_progress or shop.partial_refund_review). A shipped order's tracking
 * number can still change.
 */
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, describe, expect, it, vi } from "vitest";

vi.mock("@/lib/api/shopApi", () => ({
  resendShopOrderEmail: vi.fn(),
  cancelShopOrder: vi.fn(),
  fetchShopOrder: vi.fn(),
  refundShopOrder: vi.fn(),
  resolveShopOrder: vi.fn(),
  setShopOrderFulfillment: vi.fn(),
  fetchCourierText: vi.fn(),
}));

import { ShopOrderActions } from "@/components/ShopOrderActions";
import { StepUpProvider } from "@/components/StepUpDialog";
import type { ShopOrder } from "@/lib/api/types";
import { I18nProvider } from "@/lib/i18n";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const ORG = "11111111-1111-4111-8111-111111111111";
const ID = "22222222-2222-4222-8222-222222222222";
const roots: Root[] = [];

function order(over: Record<string, unknown> = {}): ShopOrder {
  return {
    id: ID,
    org_id: ORG,
    number: 1042,
    status: "manual_review",
    review_reason: "late_payment_no_stock",
    buyer: { name: "Anna", email: "anna@example.test", phone: "+34 600" },
    ship: { address1: "Calle Mayor 1", city: "Madrid", country: "ES" },
    delivery_kind: "shipping",
    delivery_note: "",
    currency: "EUR",
    subtotal: 4000,
    discount: 0,
    shipping_fee: 490,
    total: 5000,
    refunded_minor: 0,
    tracking_note: "",
    staff_note: { text: "", by: "", at: null },
    items: [{ variant_id: "v1", product_title: "Riesling", variant_title: "Default Title", qty: 2, unit_price_minor: 2000, total_minor: 4000 }],
    payment: { id: "p1", provider: "allpay", state: "succeeded", amount: 5000, currency: "EUR" },
    shipped_at: null,
    ...over,
  } as unknown as ShopOrder;
}

afterEach(() => {
  while (roots.length > 0) act(() => (roots.pop() as Root).unmount());
  document.body.innerHTML = "";
});

const byId = (el: HTMLElement, id: string) => el.querySelector('[data-testid="' + id + '"]') as HTMLButtonElement | null;

async function mount(o: ShopOrder): Promise<HTMLElement> {
  const el = document.createElement("div");
  document.body.appendChild(el);
  const root = createRoot(el);
  roots.push(root);
  await act(async () => {
    root.render(
      <QueryClientProvider client={new QueryClient()}>
        <I18nProvider locale="en">
          <StepUpProvider>
            <ShopOrderActions orgId={ORG} order={o} canManage canRefund country="ES" />
          </StepUpProvider>
        </I18nProvider>
      </QueryClientProvider>,
    );
    await new Promise((r) => setTimeout(r, 0));
  });
  return el;
}

describe("a refund that holds the goods on the order card", () => {
  it("says a refund is in progress and keeps fulfil and ship off on a parked order", async () => {
    const el = await mount(order({ refund_hold: "in_progress" }));
    expect(byId(el, "shop-order-refund-hold")?.textContent).toContain("A refund of this order is in progress.");
    expect(byId(el, "shop-order-resolve-fulfil")?.disabled).toBe(true);
    expect(byId(el, "shop-order-ship")?.disabled).toBe(true);
    // Refund and cancel stays: it is the refund itself.
    expect(byId(el, "shop-order-resolve-refund")?.disabled).toBe(false);
  });

  it("says part of the money went back on a parked order with a settled partial refund", async () => {
    const el = await mount(order({ refund_hold: "partial_refund", refunded_minor: 1000 }));
    const notice = byId(el, "shop-order-refund-hold")?.textContent ?? "";
    expect(notice).toContain("Part of the money already went back to the buyer.");
    expect(notice).not.toContain("in progress");
    expect(byId(el, "shop-order-resolve-fulfil")?.disabled).toBe(true);
    expect(byId(el, "shop-order-ship")?.disabled).toBe(true);
    expect(byId(el, "shop-order-resolve-refund")?.disabled).toBe(false);
  });

  it("explains the shipping refund and keeps the remaining refund available", async () => {
    const el = await mount(order({ status: "partially_refunded", review_reason: null, fulfillment_step: "waiting",
      total: 9500, shipping_fee: 5000, refunded_minor: 4501, refund_hold: "shipping_refunded" }));
    expect(byId(el, "shop-order-refund-hold")?.textContent).toContain("Refund the remaining balance.");
    expect(byId(el, "shop-order-ship")?.disabled).toBe(true);
    expect(byId(el, "shop-order-refund")?.disabled).toBe(false);
  });

  it("keeps ship off on a paid order with a pending refund", async () => {
    const el = await mount(order({ status: "paid", review_reason: null, fulfillment_step: "waiting", refund_hold: "in_progress" }));
    expect(byId(el, "shop-order-refund-hold")).not.toBeNull();
    expect(byId(el, "shop-order-ship")?.disabled).toBe(true);
  });

  it("lets a shipped order change its tracking number", async () => {
    const el = await mount(order({ status: "shipped", review_reason: null, fulfillment_step: "handed_over", shipped_at: "2026-12-01T10:00:00Z", refund_hold: "in_progress" }));
    expect(byId(el, "shop-order-ship")?.disabled).toBe(false);
  });

  it("shows nothing and keeps the buttons on when no refund holds the goods", async () => {
    for (const flag of [null, undefined]) {
      const el = await mount(order({ refund_hold: flag }));
      expect(byId(el, "shop-order-refund-hold")).toBeNull();
      expect(byId(el, "shop-order-resolve-fulfil")?.disabled).toBe(false);
      expect(byId(el, "shop-order-ship")?.disabled).toBe(false);
    }
  });
});
