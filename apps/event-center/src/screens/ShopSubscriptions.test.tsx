// @vitest-environment jsdom
/**
 * The subscription screens against mocked calls of the S6a contract: what a role sees, the reason and the
 * version of a change, the password before a money decision, and the way from an order to its subscription.
 */
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, type ReactNode } from "react";
import { createRoot, type Root } from "react-dom/client";
import { RouterProvider, createMemoryHistory, createRootRoute, createRouter } from "@tanstack/react-router";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

vi.mock("@/lib/api/shopApi", () => ({ fetchShopSettings: vi.fn(async () => ({ country_iso2: "IL", currency: "ILS" })) }));
vi.mock("@/components/ScreenHelp", () => ({ ScreenHelp: () => null }));
vi.mock("@/lib/api/shopSubscriptionsApi", async (original) => {
  const real = await original<typeof import("@/lib/api/shopSubscriptionsApi")>();
  return {
    subscriptionKeys: real.subscriptionKeys,
    listSubscriptionPlans: vi.fn(),
    searchSubscriptions: vi.fn(),
    fetchSubscription: vi.fn(),
    cancelSubscription: vi.fn(),
    resumeSubscription: vi.fn(),
    resolveCharge: vi.fn(),
  };
});

import { ShopOrderSubscriptionLink } from "@/components/ShopOrderSubscriptionLink";
import { StepUpProvider } from "@/components/StepUpDialog";
import { ApiError } from "@/lib/api/http";
import { cancelSubscription, fetchSubscription, listSubscriptionPlans, resolveCharge, resumeSubscription, searchSubscriptions } from "@/lib/api/shopSubscriptionsApi";
import type { ShopOrder, ShopSubscriptionDetail } from "@/lib/api/types";
import { I18nProvider } from "@/lib/i18n";
import { stepUp } from "@/lib/stepUp";
import { OrgCtx } from "@/screens/OrgLayout";
import { SubscriptionCard } from "@/screens/ShopSubscriptionScreen";
import { ShopSubscriptionsAttentionScreen } from "@/screens/ShopSubscriptionsAttentionScreen";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
// The router restores the scroll position; jsdom has no layout to scroll.
window.scrollTo = () => {};

const ORG = "11111111-1111-4111-8111-111111111111";
const roots: Root[] = [];
const ALL = ["shop.read", "shop.manage", "refund.create", "refund.approve"];

const summary = {
  id: "s1", number: 7, plan_id: "p1", plan_title: "Monthly box", status: "active", pause_reason: null, payment_mode: "token",
  currency: "ILS", buyer_name: "Dana", buyer_email: "dana@example.test", buyer_phone: "", locale: "he", next_charge_at: null,
  box_size: 3, total_minor: 25000, price_outdated: true, foreign_card: false, attention: ["review"], version: 4, created_at: "2026-11-01T00:00:00Z",
};
const detail = {
  subscription: summary, consent_at: "2026-11-01T00:00:00Z", consent_terms_version: 1, age_confirmed_min: 18, cancel_notice_at: null,
  cancel_recorded_at: null, cancel_channel: null, cancel_note: null, item_sets: [], addresses: [],
  cycles: [{ id: "c1", cycle_no: 2, period_month: "2026-12", charge_at: "2026-12-01T08:00:00Z", state: "review", block_reason: null, amount_minor: 25000, can_skip: false, can_unskip: false, receipt_status: "", receipt_url: "", fulfillment_step: "" }],
  charges: [{ id: "ch1", cycle_id: "c1", attempt_no: 1, kind: "token", state: "late_success", amount_minor: 25000, shop_order_id: "o1", error_code: null, decline_code: null, decline_reason: null, created_at: "2026-12-01T08:00:00Z", finished_at: null }],
  events: [],
} as unknown as ShopSubscriptionDetail;

const sleep = (ms = 0) => new Promise((r) => setTimeout(r, ms));

async function mount(node: ReactNode, permissions: string[] = ALL): Promise<HTMLElement> {
  const el = document.createElement("div");
  document.body.appendChild(el);
  const root = createRoot(el);
  roots.push(root);
  const access = { can: (p: string) => permissions.includes(p) } as never;
  const top = createRootRoute({
    component: () => (
      <OrgCtx.Provider value={{ orgId: ORG, orgName: "Shop", access }}>
        <StepUpProvider>{node}</StepUpProvider>
      </OrgCtx.Provider>
    ),
  });
  const router = createRouter({ routeTree: top, history: createMemoryHistory({ initialEntries: ["/"] }) });
  await act(async () => {
    await router.load();
    root.render(
      <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
        <I18nProvider locale="en">
          <RouterProvider router={router} />
        </I18nProvider>
      </QueryClientProvider>,
    );
    await sleep(10);
  });
  return el;
}

const byId = (el: ParentNode, id: string) => el.querySelector<HTMLElement>(`[data-testid="${id}"]`);
/** A chained query starts only after a render, and a render waits for act to end: several short rounds. */
async function settle() {
  for (let i = 0; i < 6; i++) await act(async () => sleep(10));
}
async function click(el: HTMLElement | null) {
  await act(async () => {
    el!.click();
    await sleep(10);
  });
}
async function type(el: HTMLElement | null, value: string) {
  const proto = el instanceof HTMLTextAreaElement ? HTMLTextAreaElement.prototype : HTMLInputElement.prototype;
  await act(async () => {
    Object.getOwnPropertyDescriptor(proto, "value")!.set!.call(el, value);
    el!.dispatchEvent(new Event("input", { bubbles: true }));
  });
}

beforeEach(() => vi.clearAllMocks());
afterEach(() => {
  while (roots.length > 0) act(() => (roots.pop() as Root).unmount());
  document.body.innerHTML = "";
  stepUp.clear();
});

describe("the card of a subscription", () => {
  it("shows no action to a person who may only read", async () => {
    const el = await mount(<SubscriptionCard orgId={ORG} detail={detail} />, ["shop.read"]);
    expect(el.textContent).toContain("Subscription №7");
    expect(el.textContent).toContain("Price older than current");
    for (const id of ["sub-cancel", "sub-pause", "sub-edit-box", "sub-charge-refund", "sub-charge-credit"]) expect(byId(el, id), id).toBeNull();
  });

  it("hides the money decisions without the refund permissions", async () => {
    const el = await mount(<SubscriptionCard orgId={ORG} detail={detail} />, ["shop.read", "shop.manage"]);
    expect(byId(el, "sub-cancel")).not.toBeNull();
    expect(byId(el, "sub-charge-refund")).toBeNull();
  });

  it("asks for the note and sends the cancellation with the channel and the loaded version", async () => {
    vi.mocked(cancelSubscription).mockResolvedValue(detail);
    const el = await mount(<SubscriptionCard orgId={ORG} detail={detail} />);
    await click(byId(el, "sub-cancel"));
    await click(byId(el, "sub-cancel-dialog-submit"));
    expect(cancelSubscription).not.toHaveBeenCalled();
    expect(el.textContent).toContain("Write the reason.");
    await type(byId(el, "sub-cancel-dialog-reason"), "Called us");
    await click(byId(el, "sub-cancel-dialog-submit"));
    expect(cancelSubscription).toHaveBeenCalledWith(ORG, "s1", 4, { channel: "operator_phone", note: "Called us" });
    expect(byId(el, "sub-cancel-dialog")).toBeNull();
  });

  it("says what to do when only the subscriber can resume", async () => {
    vi.mocked(resumeSubscription).mockRejectedValue(new ApiError(409, "shop_subscription.buyer_must_resume", ""));
    vi.mocked(fetchSubscription).mockResolvedValue(detail);
    const paused = { ...detail, subscription: { ...summary, status: "paused", pause_reason: "operator" } } as ShopSubscriptionDetail;
    const el = await mount(<SubscriptionCard orgId={ORG} detail={paused} />);
    await click(byId(el, "sub-resume"));
    await type(byId(el, "sub-resume-dialog-reason"), "Asked by phone");
    await click(byId(el, "sub-resume-dialog-submit"));
    expect(byId(el, "sub-error")?.textContent).toContain("Ask them to resume on their own page");
  });

  it("sends a refund with the step-up token", async () => {
    stepUp.set("token-1", ORG, Date.now() + 300_000);
    vi.mocked(resolveCharge).mockResolvedValue(detail);
    const el = await mount(<SubscriptionCard orgId={ORG} detail={detail} />);
    await click(byId(el, "sub-charge-refund"));
    await type(byId(el, "sub-charge-dialog-reason"), "Paid twice");
    await click(byId(el, "sub-charge-dialog-submit"));
    expect(resolveCharge).toHaveBeenCalledWith(ORG, "ch1", { decision: "refund", reason: "Paid twice" }, { "X-Step-Up-Token": "token-1" });
  });
});

describe("needs attention", () => {
  it("lists the reason with what to do and the decision buttons", async () => {
    vi.mocked(searchSubscriptions).mockResolvedValue({ subscriptions: [summary], next_cursor: "", foreign_decline_share: null });
    vi.mocked(fetchSubscription).mockResolvedValue(detail);
    const el = await mount(<ShopSubscriptionsAttentionScreen />);
    expect(searchSubscriptions).toHaveBeenCalledWith(ORG, { attention: true });
    await settle();
    expect(el.textContent).toContain("Money arrived late");
    expect(byId(el, "sub-charge-refund")).not.toBeNull();
    expect(byId(el, "sub-charge-credit")).not.toBeNull();
  });
});

describe("the link on a shop order", () => {
  const order = { id: "o1", source: "web", buyer: { name: "Dana", email: "Dana@example.test" } } as unknown as ShopOrder;

  it("leads to the subscription that owns the order", async () => {
    vi.mocked(listSubscriptionPlans).mockResolvedValue({ plans: [{}] } as never);
    vi.mocked(searchSubscriptions).mockResolvedValue({ subscriptions: [summary], next_cursor: "", foreign_decline_share: null });
    vi.mocked(fetchSubscription).mockResolvedValue(detail);
    const el = await mount(<ShopOrderSubscriptionLink orgId={ORG} order={order} />);
    await settle();
    expect(byId(el, "shop-order-subscription")?.textContent).toContain("subscription №7");
  });

  it("asks nothing about subscribers when the organization has no plans", async () => {
    vi.mocked(listSubscriptionPlans).mockResolvedValue({ plans: [] });
    const el = await mount(<ShopOrderSubscriptionLink orgId={ORG} order={order} />);
    expect(searchSubscriptions).not.toHaveBeenCalled();
    expect(byId(el, "shop-order-subscription")).toBeNull();
  });
});
