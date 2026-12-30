import { describe, expect, it, vi } from "vitest";
import { OrderScreen } from "@/screens/OrderScreen";
import { renderInRouter } from "@/test-utils/renderInRouter";
import { formatMoney } from "@/lib/format";
import { LOCALES, type Locale } from "@/lib/i18n";

vi.mock("@/screens/OrgLayout", () => ({ useOrg: () => ({ orgId: "org", access: { can: () => false } }) }));
vi.mock("@tanstack/react-router", async (original) => ({
  ...(await original<typeof import("@tanstack/react-router")>()),
  useParams: () => ({ orderId: "order" }),
}));
const query = vi.hoisted(() => vi.fn());
vi.mock("@tanstack/react-query", async (original) => ({
  ...(await original<typeof import("@tanstack/react-query")>()),
  useQuery: query,
}));
vi.mock("@/components/OrderReissues", () => ({ OrderReissues: () => null }));
vi.mock("@/components/OrderLetters", () => ({ OrderLetters: () => null }));
vi.mock("@/components/RefundOrder", () => ({ RefundOrder: () => null }));
vi.mock("@/components/ExternalRefund", () => ({ ExternalRefund: () => null }));
vi.mock("@/components/CancelOrder", () => ({ CancelOrder: () => null }));

function card(refunded: number | null, {
  locale = "en", withGoods = false, isRefetchError = false, status = "paid", cashback = 0,
}: { locale?: Locale; withGoods?: boolean; isRefetchError?: boolean; status?: string; cashback?: number | null } = {}) {
  query.mockReturnValue({
    isRefetchError,
    data: {
      id: "order", system_id: 123, event_name: "", status, unpaid_reason: "",
      tickets: [], buyer_name: null, buyer_phone: null, buyer_email: null, referral: null,
      channel: { kind: "widget", name: "Widget" }, payment: null, paid_at: null,
      currency: "EUR", subtotal: 1010, total: 1010, refunded_minor: refunded,
      referral_cashback_minor: cashback,
      goods: withGoods ? [{ id: "g", number: 2, items: [], status: "paid", pickup_text: "", total: 700, refunded_minor: 300 }] : [],
    },
  });
  return renderInRouter(<OrderScreen />, locale);
}

describe("order payment", () => {
  it("keeps the original totals and shows a partial refund below Total", async () => {
    const html = await card(505);
    expect(html).toContain('class="ord-total">€10.10');
    expect(html).toMatch(/Total<\/dt><dd[^>]*>€10\.10<\/dd><dt>Refunded<\/dt><dd[^>]*>€5\.05 · remaining €5\.05/);
  });
  it.each([1010, 1110])("never shows a negative remainder for %i refunded", async (amount) => {
    expect(await card(amount, { status: "refunded" })).toContain(formatMoney(amount, "EUR", "en") + " · remaining €0.00");
  });
  it("keeps goods and ticket money separate", async () => {
    const html = await card(505, { withGoods: true });
    expect(html).toContain("€5.05 · remaining €5.05");
    expect(html).toContain("Goods refunded: €3.00");
    expect(html).toContain("€17.10");
  });
  it("shows cashback separately and deducts it once", async () => {
    const html = await card(505, { status: "partially_refunded", cashback: 100 });
    expect(html).toMatch(/<dt>Refunded<\/dt><dd[^>]*>€5\.05 · remaining €4\.05<\/dd><dt>Cashback<\/dt><dd[^>]*>€1\.00<\/dd>/);
  });
  it("shows only cashback with the balance when no ticket was refunded", async () => {
    const html = await card(0, { cashback: 100 });
    expect(html).not.toContain("order-refunded");
    expect(html).toMatch(/<dt>Cashback<\/dt><dd[^>]*>€1\.00 · remaining €9\.10/);
  });
  it.each(["expired", "cancelled", "pending_payment", "manual_review", "abandoned"])("omits a balance for %s", async (status) => {
    const html = await card(505, { status });
    expect(html).toMatch(/<dt>Refunded<\/dt><dd[^>]*>€5\.05<\/dd>/);
    expect(html).not.toContain("remaining");
  });
  it("distinguishes no refunds from a failed lookup", async () => {
    expect(await card(0)).not.toMatch(/order-refund|order-cashback|Could not/);
    expect(await card(null, { cashback: null })).toContain('<dt>Refunds</dt><dd class="small" role="status">Could not load the refunded amount.');
  });
  it("keeps the previous amounts when refreshing fails", async () => {
    const html = await card(505, { cashback: 100, isRefetchError: true });
    expect(html).toContain("€5.05 · remaining €4.05");
    expect(html).toContain("€1.00");
    expect(html).toContain('<dt>Refunds</dt><dd class="small" role="status">Could not refresh');
    expect(html).not.toContain("Could not load");
  });
  it.each(LOCALES)("formats both amounts in %s", async (locale) => {
    const html = await card(400, { locale, cashback: 10 });
    const line = html.match(/data-testid="order-refunded">([^<]+)/)?.[1];
    expect(line).toContain(formatMoney(400, "EUR", locale));
    expect(line).toContain(formatMoney(600, "EUR", locale));
    expect(html).toContain(formatMoney(10, "EUR", locale));
  });
});
