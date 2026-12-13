// @vitest-environment jsdom
/**
 * The message for the door controller: added, changed and removed on an order and on a ticket, an empty text is
 * sent as null, a text over 500 characters is not sent, and a ticket row asks for it only while the ticket is
 * active and the person holds ticket.update.
 */
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, type ReactNode } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

vi.mock("@/lib/api/endpoints", () => ({ fetchScannerMessage: vi.fn(), saveScannerMessage: vi.fn(), setTicketVip: vi.fn() }));

import { OrderTickets } from "@/components/OrderTickets";
import { ScannerMessage } from "@/components/ScannerMessage";
import { fetchScannerMessage, saveScannerMessage } from "@/lib/api/endpoints";
import type { OrderDetail } from "@/lib/api/types";
import { I18nProvider } from "@/lib/i18n";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const ORG = "11111111-1111-4111-8111-111111111111";
const ID = "22222222-2222-4222-8222-222222222222";
const roots: Root[] = [];
let stored: string | null = null;

beforeEach(() => {
  stored = null;
  vi.mocked(fetchScannerMessage).mockReset();
  vi.mocked(saveScannerMessage).mockReset();
  vi.mocked(fetchScannerMessage).mockImplementation(async () => ({ message: stored }));
  vi.mocked(saveScannerMessage).mockImplementation(async (_org, _target, message) => {
    stored = message;
  });
});
afterEach(() => {
  while (roots.length > 0) act(() => (roots.pop() as Root).unmount());
  document.body.innerHTML = "";
});

const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms));

async function mount(node: ReactNode): Promise<HTMLElement> {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const el = document.createElement("div");
  document.body.appendChild(el);
  const root = createRoot(el);
  roots.push(root);
  await act(async () => {
    root.render(
      <QueryClientProvider client={client}>
        <I18nProvider locale="en">{node}</I18nProvider>
      </QueryClientProvider>,
    );
  });
  // The first answer of the query reaches the page after a tick that a busy test run can stretch.
  await vi.waitFor(async () => {
    await act(() => sleep(10));
    expect(client.isFetching()).toBe(0);
    expect(el.innerHTML).not.toBe("");
  });
  return el;
}

const byId = (el: HTMLElement, id: string) => el.querySelector('[data-testid="' + id + '"]') as HTMLElement | null;

async function press(el: HTMLElement, id: string) {
  await act(async () => {
    byId(el, id)?.click();
    await sleep(20);
  });
}

async function typeText(el: HTMLElement, text: string) {
  await act(async () => {
    const field = byId(el, "scan-msg-input") as HTMLTextAreaElement;
    Object.getOwnPropertyDescriptor(HTMLTextAreaElement.prototype, "value")?.set?.call(field, text);
    field.dispatchEvent(new Event("input", { bubbles: true }));
    await sleep(0);
  });
}

describe("ScannerMessage", () => {
  for (const kind of ["order", "ticket"] as const) {
    it(`adds, changes and removes the message of the ${kind}`, async () => {
      const target = { kind, id: ID };
      const el = await mount(<ScannerMessage orgId={ORG} target={target} number={7} />);
      expect(byId(el, "scan-msg-text")).toBeNull();
      expect(byId(el, "scan-msg-remove")).toBeNull();

      await press(el, "scan-msg-edit");
      await typeText(el, "  Check the passport  ");
      await press(el, "scan-msg-save");
      expect(saveScannerMessage).toHaveBeenLastCalledWith(ORG, target, "Check the passport");
      expect(byId(el, "scan-msg-text")?.textContent).toBe("Check the passport");

      await press(el, "scan-msg-edit");
      await typeText(el, "Wheelchair");
      await press(el, "scan-msg-save");
      expect(byId(el, "scan-msg-text")?.textContent).toBe("Wheelchair");

      await press(el, "scan-msg-remove");
      expect(saveScannerMessage).toHaveBeenLastCalledWith(ORG, target, null);
      expect(byId(el, "scan-msg-text")).toBeNull();
    });
  }

  it("sends an emptied text as null, never as an empty string", async () => {
    stored = "Old";
    const el = await mount(<ScannerMessage orgId={ORG} target={{ kind: "ticket", id: ID }} number={7} />);
    await press(el, "scan-msg-edit");
    await typeText(el, "   ");
    await press(el, "scan-msg-save");
    expect(saveScannerMessage).toHaveBeenLastCalledWith(ORG, { kind: "ticket", id: ID }, null);
  });

  it("does not send a text over 500 characters, and counts an emoji as one character", async () => {
    const el = await mount(<ScannerMessage orgId={ORG} target={{ kind: "order", id: ID }} />);
    await press(el, "scan-msg-edit");
    await typeText(el, "a".repeat(501));
    expect((byId(el, "scan-msg-save") as HTMLButtonElement).disabled).toBe(true);
    expect(byId(el, "scan-msg-input-error")).not.toBeNull();
    await typeText(el, "\u{1F600}".repeat(500));
    expect((byId(el, "scan-msg-save") as HTMLButtonElement).disabled).toBe(false);
  });

  it("keeps the typed text when the save fails", async () => {
    vi.mocked(saveScannerMessage).mockRejectedValue(new Error("down"));
    const el = await mount(<ScannerMessage orgId={ORG} target={{ kind: "order", id: ID }} />);
    await press(el, "scan-msg-edit");
    await typeText(el, "Keep me");
    await press(el, "scan-msg-save");
    expect((byId(el, "scan-msg-input") as HTMLTextAreaElement).value).toBe("Keep me");
    expect(byId(el, "scan-msg-error")).not.toBeNull();
  });
});

describe("the ticket rows of the order card", () => {
  const order = {
    id: ID,
    venue_timezone: "Europe/Madrid",
    delivery: [],
    tickets: [
      { id: "t-active", system_ticket_id: 1, status: "active" },
      { id: "t-off", system_ticket_id: 2, status: "cancelled" },
    ].map((tk) => ({
      ...tk,
      vip: false,
      used_at: null,
      price: 100,
      currency: "EUR",
      tier_name: "A",
      barcode: "1",
      seat_label: null,
      seat_sector: null,
      seat_row: null,
      seat_number: null,
      scans: [],
    })),
  } as unknown as OrderDetail;

  it("offers the message only on an active ticket", async () => {
    const el = await mount(<OrderTickets orgId={ORG} order={order} canUpdate />);
    expect(el.querySelectorAll('[data-testid="scan-msg-ticket"]')).toHaveLength(1);
    expect(fetchScannerMessage).toHaveBeenCalledTimes(1);
    expect(fetchScannerMessage).toHaveBeenCalledWith(ORG, { kind: "ticket", id: "t-active" });
  });

  it("asks for nothing without ticket.update", async () => {
    const el = await mount(<OrderTickets orgId={ORG} order={order} canUpdate={false} />);
    expect(byId(el, "scan-msg-ticket")).toBeNull();
    expect(fetchScannerMessage).not.toHaveBeenCalled();
  });
});
