// @vitest-environment jsdom
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { I18nProvider } from "@/lib/i18n";
import { PromoForm } from "@/screens/ShopPromoCodesScreen";

vi.mock("@/screens/OrgLayout", () => ({ useOrg: () => ({ orgId: "org", access: { can: () => true } }) }));

const fetched = vi.fn<(url: string, init: RequestInit) => Promise<Response>>();
const json = (body: unknown, status = 200) =>
  new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } });
const roots: Root[] = [];
const onCreated = vi.fn();

beforeEach(() => {
  vi.stubGlobal("IS_REACT_ACT_ENVIRONMENT", true);
  vi.stubGlobal("fetch", fetched);
  fetched.mockReset();
  onCreated.mockReset();
});

afterEach(() => {
  for (const root of roots.splice(0)) act(() => root.unmount());
  document.body.replaceChildren();
  vi.unstubAllGlobals();
});

async function mount() {
  const container = document.body.appendChild(document.createElement("div"));
  const root = createRoot(container);
  roots.push(root);
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  await act(async () => root.render(
    <QueryClientProvider client={client}>
      <I18nProvider locale="en"><PromoForm zone="UTC" currency="EUR" onCreated={onCreated} onClose={() => {}} /></I18nProvider>
    </QueryClientProvider>,
  ));
  return container;
}

const pick = (c: ParentNode, id: string) => c.querySelector<HTMLElement>(`[data-testid="${id}"]`);
const click = (el: HTMLElement | null) => act(async () => { el?.dispatchEvent(new MouseEvent("click", { bubbles: true })); });

function enter(input: HTMLInputElement | HTMLTextAreaElement | null, value: string) {
  if (input === null) throw new Error("no input");
  Object.getOwnPropertyDescriptor(Object.getPrototypeOf(input), "value")?.set?.call(input, value);
  act(() => { input.dispatchEvent(new Event("input", { bubbles: true })); });
}

const submit = (c: ParentNode) => act(async () => {
  c.querySelector("form")?.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true }));
});

describe("Promo batch form", () => {
  it("shows the count in generate mode and the codes box in upload mode", async () => {
    const c = await mount();
    expect(pick(c, "shop-promo-count")).not.toBeNull();
    expect(pick(c, "shop-promo-codes")).toBeNull();
    await click(pick(c, "shop-promo-mode-upload"));
    expect(pick(c, "shop-promo-count")).toBeNull();
    expect(pick(c, "shop-promo-codes")).not.toBeNull();
  });

  it("previews accepted and rejected codes with the reason", async () => {
    const c = await mount();
    await click(pick(c, "shop-promo-mode-upload"));
    enter(pick(c, "shop-promo-codes") as HTMLTextAreaElement, "abcd1234\nABCD1234\nbad\nEFGH5678");
    const preview = pick(c, "shop-promo-preview")?.textContent ?? "";
    expect(preview).toContain("Accepted: 2. Rejected: 2.");
    expect(preview).toContain("ABCD1234: repeated");
    expect(preview).toContain("bad: wrong format");
  });

  it("refuses an empty list without calling the API", async () => {
    const c = await mount();
    await click(pick(c, "shop-promo-mode-upload"));
    enter(pick(c, "shop-promo-name") as HTMLInputElement, "Partner");
    await submit(c);
    expect(c.querySelector('[role="alert"]')?.textContent).toContain("at least one valid code");
    expect(fetched).not.toHaveBeenCalled();
  });

  it("sends the codes and the threshold and reports the server's answer", async () => {
    const created = { id: "b", accepted_codes: ["ABCD1234"], rejected_codes: [] };
    fetched.mockResolvedValue(json(created, 201));
    const c = await mount();
    await click(pick(c, "shop-promo-mode-upload"));
    enter(pick(c, "shop-promo-name") as HTMLInputElement, "Partner");
    enter(pick(c, "shop-promo-codes") as HTMLTextAreaElement, "abcd1234");
    enter(pick(c, "shop-promo-min-order") as HTMLInputElement, "20");
    await submit(c);
    expect(fetched).toHaveBeenCalledTimes(1);
    const body = JSON.parse(String(fetched.mock.calls[0][1].body));
    expect(body).toMatchObject({ name: "Partner", count: 1, codes: ["ABCD1234"], min_order_after_discount_minor: 2000 });
    expect(onCreated).toHaveBeenCalledWith(created);
  });

  it("lists the conflicting codes of a 409, at most 50", async () => {
    const codes = Array.from({ length: 53 }, (_, i) => `CODE${String(i).padStart(6, "0")}`);
    fetched.mockResolvedValue(json({ error: { code: "shop.promo_codes_conflict", message: "x", details: { codes } } }, 409));
    const c = await mount();
    await click(pick(c, "shop-promo-mode-upload"));
    enter(pick(c, "shop-promo-name") as HTMLInputElement, "Partner");
    enter(pick(c, "shop-promo-codes") as HTMLTextAreaElement, codes.join("\n"));
    await submit(c);
    const box = pick(c, "shop-promo-conflict");
    expect(box?.querySelectorAll("li")).toHaveLength(51);
    expect(box?.textContent).toContain("and 3 more");
    expect(onCreated).not.toHaveBeenCalled();
  });
});
