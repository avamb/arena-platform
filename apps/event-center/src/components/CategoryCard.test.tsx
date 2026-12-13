/**
 * "Remove category" on the card of one category: offered only for an empty
 * category outside a chain, to a person with tier.delete. The card is rendered
 * on the server, so presses are not driven here; the rule and the request are.
 */
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it } from "vitest";
import { CategoryCard } from "@/components/CategoryCard";
import { API } from "@/lib/api/routes";
import type { TicketTierItem } from "@/lib/api/types";
import { canRemoveCategory } from "@/lib/categories";
import { apiErrorStem } from "@/lib/errors";
import { ApiError } from "@/lib/api/http";
import { I18nProvider } from "@/lib/i18n";

const empty = {
  id: "t1",
  name: "Parterre",
  pricing_mode: "fixed",
  price_amount: 1000,
  currency: "EUR",
  seat_count: 0,
  ga_unit_count: 0,
} as unknown as TicketTierItem;

const tier = (over: Partial<TicketTierItem>): TicketTierItem => ({ ...empty, ...over });

function render(item: TicketTierItem, canDelete: boolean, others: TicketTierItem[] = [], chainReadOk = true): string {
  return renderToStaticMarkup(
    <QueryClientProvider client={new QueryClient()}>
      <I18nProvider locale="en">
        <CategoryCard
          orgId="o"
          eventId="e"
          sessionId="s"
          tierId={item.id}
          tiers={[item, ...others]}
          timezone="Europe/Madrid"
          salesEndAt={null}
          canDelete={canDelete}
          chainReadOk={chainReadOk}
          onClose={() => {}}
        />
      </I18nProvider>
    </QueryClientProvider>,
  );
}

describe("canRemoveCategory", () => {
  it("allows an empty category, with the counters of places absent or zero", () => {
    expect(canRemoveCategory(empty, [empty])).toBe(true);
    const zeroes = tier({ quantity: 0, sold: 0, held: 0 });
    expect(canRemoveCategory(zeroes, [zeroes])).toBe(true);
  });

  it.each<[string, Partial<TicketTierItem>]>([
    ["has seats", { seat_count: 1 }],
    ["has general admission places", { ga_unit_count: 1 }],
    ["did not send seat_count", { seat_count: undefined }],
    ["did not send ga_unit_count", { ga_unit_count: undefined }],
    ["has a quantity", { quantity: 5 }],
    ["has a sale", { sold: 1 }],
    ["has a hold", { held: 1 }],
    ["hands its places on", { next_tier_id: "t2" }],
    ["has a step limit", { sell_limit: 3 }],
  ])("refuses a category that %s", (_, over) => {
    const t = tier(over);
    expect(canRemoveCategory(t, [t])).toBe(false);
  });

  it("refuses a category another one hands its places to", () => {
    expect(canRemoveCategory(empty, [empty, tier({ id: "t0", next_tier_id: "t1" })])).toBe(false);
  });
});

describe("CategoryCard: remove", () => {
  it("offers it for an empty category to a person with tier.delete, behind a question", () => {
    const html = render(empty, true);
    expect(html).toContain('data-testid="category-remove"');
    expect(html).toContain("Remove category");
    expect(html).not.toContain('data-testid="remove-confirm"');
  });

  it("hides it without the right or with places", () => {
    expect(render(empty, false)).not.toContain("category-remove");
    expect(render(tier({ seat_count: 4 }), true)).not.toContain("category-remove");
  });

  it("hides it when the session's category chains could not be read", () => {
    expect(render(empty, true, [], false)).not.toContain("category-remove");
  });

  it("calls DELETE on the category and knows the refusal", () => {
    expect(API.tierDelete).toEqual({
      method: "DELETE",
      path: "/v1/organizations/{org_id}/events/{event_id}/sessions/{session_id}/tiers/{id}",
    });
    expect(apiErrorStem(new ApiError(409, "tier.in_use", "in use"))).toBe("tierInUse");
  });
});
