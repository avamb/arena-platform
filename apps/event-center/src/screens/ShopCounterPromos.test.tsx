// @vitest-environment jsdom
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { HowItWorks, ISSUE_NOTES, ISSUE_STEPS } from "@/components/HowItWorks";
import { I18nProvider } from "@/lib/i18n";
import { CounterCodesPanel, CounterPromoForm } from "@/screens/ShopCounterPromosScreen";
import type { ShopCounterPromo } from "@/lib/api/types";

vi.mock("@/screens/OrgLayout", () => ({ useOrg: () => ({ orgId: "org", access: { can: () => true } }) }));

const fetched = vi.fn<(url: string, init: RequestInit) => Promise<Response>>();
const json = (body: unknown, status = 200) =>
  new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } });
const roots: Root[] = [];

const promo: ShopCounterPromo = {
  id: "cp1", name: "Spring", partner_name: "Partner", partner_url: null, conditions_text: "", valid_from: null, valid_until: null, status: "draft",
  effective_status: "draft", excluded_batch_ids: [], code_count: 0, issued_count: 0, free_count: 0,
  created_at: "2026-12-01T00:00:00Z", updated_at: "2026-12-01T00:00:00Z",
};

beforeEach(() => {
  vi.stubGlobal("IS_REACT_ACT_ENVIRONMENT", true);
  vi.stubGlobal("fetch", fetched);
  fetched.mockReset();
});

afterEach(() => {
  for (const root of roots.splice(0)) act(() => root.unmount());
  document.body.replaceChildren();
  vi.unstubAllGlobals();
});

async function mount(node: React.ReactNode, locale: "en" | "ru" = "en") {
  const container = document.body.appendChild(document.createElement("div"));
  const root = createRoot(container);
  roots.push(root);
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  await act(async () => root.render(<QueryClientProvider client={client}><I18nProvider locale={locale}>{node}</I18nProvider></QueryClientProvider>));
  return container;
}

const pick = (c: ParentNode, id: string) => c.querySelector<HTMLElement>(`[data-testid="${id}"]`);
const click = (el: HTMLElement | null) => act(async () => { el?.dispatchEvent(new MouseEvent("click", { bubbles: true })); });
const submit = (c: ParentNode) => act(async () => { c.querySelector("form")?.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true })); });

function enter(input: HTMLInputElement | HTMLTextAreaElement | null, value: string) {
  if (input === null) throw new Error("no input");
  Object.getOwnPropertyDescriptor(Object.getPrototypeOf(input), "value")?.set?.call(input, value);
  act(() => { input.dispatchEvent(new Event("input", { bubbles: true })); });
}

describe("counter promo form", () => {
  const batches = [{ id: "b1", name: "Partner batch" }] as never;

  it("shows what the buyer sees and refuses an empty name without a call", async () => {
    const c = await mount(<CounterPromoForm zone="UTC" batches={batches} onSaved={() => {}} onClose={() => {}} />);
    expect(c.textContent).toContain("This is what the buyer will see.");
    expect(c.textContent).toContain("Partner batch");
    await submit(c);
    expect(c.querySelector('[role="alert"]')?.textContent).toContain("Enter a name");
    expect(fetched).not.toHaveBeenCalled();
  });

  it("creates the promo with the partner, conditions, dates and excluded batches", async () => {
    const onSaved = vi.fn();
    fetched.mockResolvedValue(json(promo, 201));
    const c = await mount(<CounterPromoForm zone="Europe/Madrid" batches={batches} onSaved={onSaved} onClose={() => {}} />);
    enter(pick(c, "counter-name") as HTMLInputElement, "Spring");
    enter(pick(c, "counter-partner") as HTMLInputElement, "Partner");
    enter(pick(c, "counter-conditions") as HTMLTextAreaElement, "Show the code at the box office");
    enter(pick(c, "counter-until") as HTMLInputElement, "2027-01-10T20:00");
    await click(pick(c, "counter-excluded-b1"));
    await submit(c);
    expect(fetched).toHaveBeenCalledTimes(1);
    expect(fetched.mock.calls[0][0]).toContain("/shop/counter-promos");
    expect(fetched.mock.calls[0][1].method).toBe("POST");
    expect(JSON.parse(String(fetched.mock.calls[0][1].body))).toMatchObject({
      name: "Spring", partner_name: "Partner", conditions_text: "Show the code at the box office",
      valid_until: "2027-01-10T19:00:00Z", excluded_batch_ids: ["b1"],
    });
    expect(onSaved).toHaveBeenCalledWith(promo);
  });

  it("sends the partner's site, refuses a link that is not http(s) and clears it on a change", async () => {
    fetched.mockResolvedValue(json(promo, 201));
    const c = await mount(<CounterPromoForm zone="UTC" batches={batches} onSaved={() => {}} onClose={() => {}} />);
    expect(c.textContent).toContain("Partner's site (link)");
    enter(pick(c, "counter-name") as HTMLInputElement, "Spring");
    enter(pick(c, "counter-partner") as HTMLInputElement, "Partner");
    enter(pick(c, "counter-partner-url") as HTMLInputElement, "partner.example");
    await submit(c);
    expect(c.querySelector('[role="alert"]')?.textContent).toContain("starts with http://");
    expect(fetched).not.toHaveBeenCalled();
    enter(pick(c, "counter-partner-url") as HTMLInputElement, " https://partner.example/shop ");
    await submit(c);
    expect(JSON.parse(String(fetched.mock.calls[0][1].body))).toMatchObject({ partner_url: "https://partner.example/shop" });

    fetched.mockReset();
    fetched.mockResolvedValue(json(promo));
    const e = await mount(<CounterPromoForm zone="UTC" batches={batches} initial={{ ...promo, partner_url: "https://partner.example" }} onSaved={() => {}} onClose={() => {}} />);
    expect((pick(e, "counter-partner-url") as HTMLInputElement).value).toBe("https://partner.example");
    enter(pick(e, "counter-partner-url") as HTMLInputElement, "");
    await submit(e);
    expect(JSON.parse(String(fetched.mock.calls[0][1].body))).toMatchObject({ partner_url: null });
  });

  it("explains a second active promo in plain words", async () => {
    fetched.mockResolvedValue(json({ error: { code: "shop.counter_promo_active_exists", message: "x" } }, 409));
    const c = await mount(<CounterPromoForm zone="UTC" batches={batches} initial={promo} onSaved={() => {}} onClose={() => {}} />);
    await submit(c);
    expect(fetched.mock.calls[0][1].method).toBe("PATCH");
    expect(pick(c, "counter-active-exists")?.textContent).toContain("already on");
  });
});

describe("counter promo codes", () => {
  const preview = { accepted: ["AB-1", "cd-2"], rejected: [{ entry: "1.23E+15", reason: "scientific" }], accepted_count: 2, rejected_count: 1 };

  it("checks on the server first, shows the reason, and saves only after the confirmation", async () => {
    const onSaved = vi.fn();
    fetched.mockResolvedValueOnce(json(preview)).mockResolvedValueOnce(json({ saved: preview.accepted, saved_count: 2, rejected: preview.rejected, promo }));
    const c = await mount(<CounterCodesPanel promo={promo} onSaved={onSaved} onClose={() => {}} />);
    await click(pick(c, "counter-codes-check"));
    expect(c.querySelector('[role="alert"]')?.textContent).toContain("Paste the codes or choose a file first");
    expect(fetched).not.toHaveBeenCalled();

    enter(pick(c, "counter-codes-text") as HTMLTextAreaElement, "AB-1\ncd-2\n1.23E+15");
    await click(pick(c, "counter-codes-check"));
    expect(fetched.mock.calls[0][0]).toContain("/codes/preview");
    expect(JSON.parse(String(fetched.mock.calls[0][1].body))).toEqual({ text: "AB-1\ncd-2\n1.23E+15" });
    expect(pick(c, "counter-preview-summary")?.textContent).toBe("Accepted: 2. Rejected: 1.");
    expect(pick(c, "counter-rejected")?.textContent).toContain("1.23E+15: a number spoiled by a spreadsheet");

    const save = pick(c, "counter-codes-save") as HTMLButtonElement;
    expect(save.disabled).toBe(true);
    await click(pick(c, "counter-confirm-rejected"));
    expect(save.disabled).toBe(false);
    await click(save);
    expect(fetched.mock.calls[1][0]).toMatch(/\/codes$/);
    expect(onSaved).toHaveBeenCalledWith(promo, 2);
  });

  it("sends a chosen file to the server as base64", async () => {
    fetched.mockResolvedValue(json({ accepted: ["X"], rejected: [], accepted_count: 1, rejected_count: 0 }));
    const c = await mount(<CounterCodesPanel promo={promo} onSaved={() => {}} onClose={() => {}} />);
    const input = pick(c, "counter-codes-file") as HTMLInputElement;
    const file = new File([new Uint8Array([0x41, 0x42])], "codes.csv", { type: "text/csv" });
    Object.defineProperty(file, "arrayBuffer", { value: () => Promise.resolve(new Uint8Array([0x41, 0x42]).buffer) });
    Object.defineProperty(input, "files", { value: [file], configurable: true });
    await act(async () => { input.dispatchEvent(new Event("change", { bubbles: true })); });
    expect(pick(c, "counter-codes-file-name")?.textContent).toContain("codes.csv");
    await click(pick(c, "counter-codes-check"));
    expect(JSON.parse(String(fetched.mock.calls[0][1].body))).toEqual({ file_base64: "QUI=" });
    expect((pick(c, "counter-codes-save") as HTMLButtonElement).disabled).toBe(false);
  });
});

describe("how it works panels", () => {
  it("fold the steps and notes, in the person's language", async () => {
    const c = await mount(<HowItWorks title="shop.how.issue.title" steps={ISSUE_STEPS} notes={ISSUE_NOTES} testId="how" />, "ru");
    const panel = pick(c, "how") as HTMLDetailsElement;
    expect(panel.tagName).toBe("DETAILS");
    expect(panel.open).toBe(false);
    expect(panel.querySelector("summary")?.textContent).toBe("Как выпустить свои коды и передать партнёру");
    expect(panel.querySelectorAll("ol > li")).toHaveLength(5);
    expect(panel.textContent).toContain("более выгодная для покупателя");
  });
});
