// @vitest-environment jsdom
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act } from "react";
import { createRoot } from "react-dom/client";
import { expect, it, vi } from "vitest";
import { I18nProvider } from "@/lib/i18n";
import { scannerPrivacy } from "@/lib/api/endpoints";
import { ScannerPrivacy } from "./ScannerPrivacy";
vi.mock("@/lib/api/endpoints", () => ({ scannerPrivacy: vi.fn() }));
(globalThis as {IS_REACT_ACT_ENVIRONMENT?: boolean}).IS_REACT_ACT_ENVIRONMENT = true;

it("starts from the server policy and requires confirmation only to reveal data", async () => {
  let hidden = false;
  const writes: boolean[] = [];
  vi.mocked(scannerPrivacy).mockImplementation(async (org, event, enabled) => {
    expect([org,event]).toEqual(["org","event"]);
    if (enabled !== undefined) { hidden = enabled; writes.push(enabled); }
    return hidden;
  });
  const confirm = vi.spyOn(window, "confirm").mockReturnValue(false);
  const client = new QueryClient();
  const el = document.createElement("div");
  const root = createRoot(el);
  const button = () => el.querySelector("button")!;
  const ready = async (label: string) => vi.waitFor(async () => {
    await act(async () => { await new Promise(resolve => setTimeout(resolve, 10)); });
    expect(button()?.textContent).toBe(label);
    expect(button().disabled).toBe(false);
  });
  try {
    await act(async () => { root.render(<QueryClientProvider client={client}><I18nProvider locale="en">
      <ScannerPrivacy orgId="org" eventId="event" />
    </I18nProvider></QueryClientProvider>); });
    await ready("Hide visitor data");
    expect(writes).toEqual([]);
    await act(async () => button().click());
    await ready("Use pass permissions");
    expect(confirm).not.toHaveBeenCalled();
    await act(async () => button().click());
    expect(writes).toEqual([true]);
    confirm.mockReturnValue(true);
    await act(async () => button().click());
    await ready("Hide visitor data");
    expect(writes).toEqual([true,false]);
  } finally {
    act(() => root.unmount());
    client.clear();
    confirm.mockRestore();
  }
});
