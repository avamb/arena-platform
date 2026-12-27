// @vitest-environment jsdom
/**
 * Door controllers: the list with its advice, adding a one-off and a permanent controller with one request,
 * the link and the ways to send it, a new link that replaces the phone, the settings and turning off.
 */
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

vi.mock("@/lib/api/endpoints", () => ({
  fetchScannerOverview: vi.fn(),
  createScannerPass: vi.fn(),
  fetchScannerPass: vi.fn(),
  updateScannerPass: vi.fn(),
  turnOffScannerPass: vi.fn(),
  newScannerPassLink: vi.fn(),
  emailScannerPassLink: vi.fn(),
  listTiers: vi.fn(),
}));

import { ControllersSection } from "@/components/controllers/ControllersSection";
import * as api from "@/lib/api/endpoints";
import { ApiError } from "@/lib/api/http";
import type { Controller, ScannerOverview } from "@/lib/controllers";
import { I18nProvider } from "@/lib/i18n";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const ORG = "o1";
const roots: Root[] = [];
const pairing = { code: "ABCD2345", link: "https://api.test/scan/pair#ABCD2345", qr_png: "aGk=" };

const person = (over: Partial<Controller> = {}): Controller => ({
  pass_id: "p1",
  name: "Marta",
  kind: "standard",
  state: "active",
  valid_until: "2027-01-02T00:00:00Z",
  all_tiers: true,
  phones_connected: 1,
  max_devices: 1,
  last_seen_at: null,
  created_at: "2026-12-01T00:00:00Z",
  ...over,
});

const overview = (): ScannerOverview => ({
  sessions: [
    {
      session_id: "s1",
      event_id: "e1",
      event_name: "Jazz night",
      start_at: "2027-01-01T19:00:00Z",
      timezone: "Europe/Madrid",
      venue_name: "Club",
      doors_open_at: null,
      tickets_total: 10,
      phones_connected: 1,
      controllers: [person()],
    },
  ],
  standing: [],
});

beforeEach(() => {
  vi.resetAllMocks();
  vi.mocked(api.fetchScannerOverview).mockImplementation(async () => overview());
  vi.mocked(api.createScannerPass).mockResolvedValue({ pass: { id: "p9" } as never, pairing });
  vi.mocked(api.newScannerPassLink).mockResolvedValue(pairing);
  vi.mocked(api.emailScannerPassLink).mockResolvedValue(undefined);
  vi.mocked(api.turnOffScannerPass).mockResolvedValue(undefined);
  vi.mocked(api.updateScannerPass).mockResolvedValue({} as never);
  vi.mocked(api.fetchScannerPass).mockResolvedValue({ id: "p1", accepted: 1, revoked_at: null } as never);
});
afterEach(() => {
  while (roots.length > 0) act(() => (roots.pop() as Root).unmount());
  document.body.innerHTML = "";
});

const tick = () => act(() => new Promise<void>((r) => setTimeout(r, 15)));

async function mount(eventId?: string): Promise<HTMLElement> {
  const el = document.createElement("div");
  document.body.appendChild(el);
  const root = createRoot(el);
  roots.push(root);
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  await act(async () => {
    root.render(
      <QueryClientProvider client={client}>
        <I18nProvider locale="en">
          <ControllersSection orgId={ORG} orgName="Org" eventId={eventId} />
        </I18nProvider>
      </QueryClientProvider>,
    );
  });
  await tick();
  return el;
}

const byId = (id: string) => document.body.querySelector('[data-testid="' + id + '"]') as HTMLElement | null;

async function press(id: string) {
  await act(async () => byId(id)?.click());
  await tick();
}

async function type(id: string, value: string) {
  await act(async () => {
    const field = byId(id) as HTMLInputElement;
    const proto = field instanceof HTMLSelectElement ? HTMLSelectElement.prototype : HTMLInputElement.prototype;
    Object.getOwnPropertyDescriptor(proto, "value")?.set?.call(field, value);
    field.dispatchEvent(new Event(field instanceof HTMLSelectElement ? "change" : "input", { bubbles: true }));
  });
}

describe("ControllersSection", () => {
  it("lists dates and permanent controllers, and advises a second phone", async () => {
    await mount("e1");
    expect(api.fetchScannerOverview).toHaveBeenCalledWith(ORG, "e1");
    expect(byId("controller")?.textContent).toContain("Marta");
    expect(byId("controller-advice")).not.toBeNull();
    expect(byId("controllers")?.textContent).toContain("No permanent controllers yet.");
  });

  it("shows the error with a retry", async () => {
    vi.mocked(api.fetchScannerOverview).mockRejectedValue(new ApiError(500, "x", "x"));
    await mount();
    expect(byId("error")).not.toBeNull();
    expect(byId("controller-add-standing")).toBeNull();
  });

  it("adds a controller of a date by name only and offers the ways to send the link", async () => {
    await mount();
    await press("controller-add");
    await press("controller-create");
    expect(api.createScannerPass).not.toHaveBeenCalled();
    await type("controller-name", "  Ivan  ");
    await press("controller-create");
    expect(api.createScannerPass).toHaveBeenCalledWith(ORG, {
      kind: "standard",
      controller_name: "Ivan",
      sessions: [{ session_id: "s1" }],
    });
    expect(byId("controller-link-url")?.textContent).toBe(pairing.link);
    expect(byId("controller-link")?.querySelector("img")?.getAttribute("src")).toBe("data:image/png;base64,aGk=");
    for (const id of ["controller-link-telegram", "controller-link-whatsapp"]) {
      expect(byId(id)?.getAttribute("rel")).toBe("noopener noreferrer");
    }
    expect(byId("controller-link-telegram")?.getAttribute("href")).toContain("https://t.me/share/url?url=" + encodeURIComponent(pairing.link));
    expect(byId("controller-link-whatsapp")?.getAttribute("href")).toContain("https://wa.me/?text=");

    await type("controller-email", "a@b.co");
    await press("controller-email-send");
    expect(api.emailScannerPassLink).toHaveBeenCalledWith(ORG, "p9", { email: "a@b.co", code: "ABCD2345", locale: "en" });
    expect(byId("controller-email-sent")).not.toBeNull();
    await press("controller-link-done");
    expect(byId("controller-link")).toBeNull();
  });

  it("adds a permanent controller with no end date, and with a term", async () => {
    await mount();
    await press("controller-add-standing");
    await type("controller-name", "Ana");
    await type("controller-term", "none");
    await press("controller-create");
    expect(api.createScannerPass).toHaveBeenLastCalledWith(ORG, { kind: "standing", controller_name: "Ana" });
    await press("controller-add-standing");
    await type("controller-name", "Ana");
    await press("controller-create");
    const body = vi.mocked(api.createScannerPass).mock.lastCall?.[1];
    expect(body?.valid_from).toBeDefined();
    expect(Date.parse(body?.valid_until ?? "")).toBeGreaterThan(Date.parse(body?.valid_from ?? ""));
  });

  it("makes a new link that replaces the connected phone, unless the person keeps it", async () => {
    await mount();
    await press("controller-new-link");
    await press("controller-link-dialog-submit");
    expect(api.newScannerPassLink).toHaveBeenLastCalledWith(ORG, "p1", true);
    await press("controller-new-link");
    await press("controller-keep");
    await press("controller-link-dialog-submit");
    expect(api.newScannerPassLink).toHaveBeenLastCalledWith(ORG, "p1", false);
  });

  it("says that a new link turns a controller on, and does not offer to keep the phone", async () => {
    await mount();
    await press("controller-new-link");
    expect(byId("controller-link-dialog")?.textContent).not.toContain("turns the controller on again");
    await press("controller-link-dialog-cancel");
    vi.mocked(api.fetchScannerPass).mockResolvedValue({ id: "p1", accepted: 1, revoked_at: "2026-12-20T00:00:00Z", state: "closed" } as never);
    await press("controller-new-link");
    expect(byId("controller-link-dialog")?.textContent).toContain("turns the controller on again");
    expect(byId("controller-keep")).toBeNull();
    await press("controller-link-dialog-submit");
    expect(api.newScannerPassLink).toHaveBeenLastCalledWith(ORG, "p1", true);
  });

  it("offers the replacement by the places of the pass, not by the phones seen lately", async () => {
    vi.mocked(api.fetchScannerOverview).mockResolvedValue({ sessions: [], standing: [person({ kind: "standing", phones_connected: 0 })] });
    await mount();
    await press("controller-new-link");
    expect(byId("controller-replace")).not.toBeNull();
    await press("controller-link-dialog-submit");
    expect(api.newScannerPassLink).toHaveBeenLastCalledWith(ORG, "p1", true);
    expect(byId("controller-link-limit")?.textContent).toContain("7 days");

    vi.mocked(api.fetchScannerPass).mockResolvedValue({ id: "p1", accepted: 0, revoked_at: null } as never);
    await press("controller-new-link");
    expect(byId("controller-replace")).toBeNull();
  });

  it("shows five dates, then more, permanent controllers first and the advice once", async () => {
    const base = overview().sessions[0];
    vi.mocked(api.fetchScannerOverview).mockResolvedValue({
      sessions: Array.from({ length: 17 }, (_, i) => ({ ...base, session_id: "s" + i, controllers: [] })),
      standing: [],
    });
    await mount();
    const rows = () => document.body.querySelectorAll('[data-testid="controller-session"]').length;
    expect(rows()).toBe(5);
    expect(document.body.querySelectorAll('[data-testid="controller-advice"]').length).toBe(1);
    const standingAdd = byId("controller-add-standing") as HTMLElement;
    const first = byId("controller-session") as HTMLElement;
    expect(standingAdd.compareDocumentPosition(first) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    await press("controller-more");
    expect(rows()).toBe(15);
    await press("controller-more");
    expect(rows()).toBe(17);
    expect(byId("controller-more")).toBeNull();
  });

  it("lists the dates of the pass and the nearest five in the settings", async () => {
    const base = overview().sessions[0];
    vi.mocked(api.fetchScannerOverview).mockResolvedValue({
      sessions: Array.from({ length: 12 }, (_, i) => ({ ...base, session_id: "s" + i, controllers: i === 0 ? [person()] : [] })),
      standing: [],
    });
    vi.mocked(api.fetchScannerPass).mockResolvedValue({
      id: "p1",
      kind: "standard",
      label: "Marta",
      controller_name: "Marta",
      valid_until: "2027-01-02T00:00:00.000Z",
      show_guest_names: false,
      sessions: [{ session_id: "s9", event_id: "e1", all_tiers: true, tier_ids: [] }],
    } as never);
    await mount();
    await press("controller-settings-open");
    const boxes = () => document.body.querySelectorAll('[data-testid="controller-date-check"]').length;
    expect(boxes()).toBe(6);
    await press("controller-dates-more");
    expect(boxes()).toBe(12);
  });

  it("turns a controller off only after the confirmation", async () => {
    await mount();
    await press("controller-off");
    expect(api.turnOffScannerPass).not.toHaveBeenCalled();
    await press("controller-off-dialog-submit");
    expect(api.turnOffScannerPass).toHaveBeenCalledWith(ORG, "p1");
  });

  it("saves only what changed in the settings and keeps a date the list does not show", async () => {
    vi.mocked(api.fetchScannerPass).mockResolvedValue({
      id: "p1",
      kind: "standard",
      label: "Marta",
      controller_name: "Marta",
      valid_until: "2027-01-02T00:00:00.000Z",
      show_guest_names: false,
      sessions: [
        { session_id: "s1", event_id: "e1", all_tiers: true, tier_ids: [] },
        { session_id: "old", event_id: "e0", all_tiers: false, tier_ids: ["t1"] },
      ],
    } as never);
    await mount();
    await press("controller-settings-open");
    await press("controller-guests");
    await press("controller-save");
    expect(api.updateScannerPass).toHaveBeenLastCalledWith(ORG, "p1", { show_guest_names: true });

    await press("controller-settings-open");
    await press("controller-date-check");
    await press("controller-save");
    expect(api.updateScannerPass).toHaveBeenLastCalledWith(ORG, "p1", { sessions: [{ session_id: "old", tier_ids: ["t1"] }] });

    await press("controller-settings-open");
    await press("controller-extend");
    await press("controller-save");
    expect(api.updateScannerPass).toHaveBeenLastCalledWith(ORG, "p1", { valid_until: "2027-01-02T02:00:00.000Z" });
  });

  it("renames a controller and types the end on the venue's clock", async () => {
    vi.mocked(api.fetchScannerPass).mockResolvedValue({
      id: "p1",
      kind: "standard",
      label: "Marta",
      controller_name: "Marta",
      valid_until: "2027-01-02T00:00:00.000Z",
      show_guest_names: false,
      sessions: [{ session_id: "s1", event_id: "e1", all_tiers: true, tier_ids: [] }],
    } as never);
    await mount();
    await press("controller-settings-open");
    // Europe/Madrid in winter is one hour ahead of UTC.
    expect((byId("controller-until") as HTMLInputElement).value).toBe("2027-01-02T01:00");
    await type("controller-rename", " ");
    await press("controller-save");
    expect(api.updateScannerPass).not.toHaveBeenCalled();
    await type("controller-rename", " Ivan ");
    await type("controller-until", "2027-01-02T03:30");
    await press("controller-save");
    expect(api.updateScannerPass).toHaveBeenCalledWith(ORG, "p1", { controller_name: "Ivan", valid_until: "2027-01-02T02:30:00Z" });
  });

  it("takes the end date of a permanent controller away", async () => {
    vi.mocked(api.fetchScannerOverview).mockResolvedValue({ sessions: [], standing: [person({ kind: "standing" })] });
    vi.mocked(api.fetchScannerPass).mockResolvedValue({
      id: "p1",
      kind: "standing",
      label: "Marta",
      controller_name: null,
      valid_until: "2027-01-02T00:00:00.000Z",
      show_guest_names: false,
      sessions: [],
    } as never);
    await mount();
    await press("controller-settings-open");
    await type("controller-term", "none");
    await press("controller-save");
    expect(api.updateScannerPass).toHaveBeenCalledWith(ORG, "p1", { valid_until: null });
  });
});
