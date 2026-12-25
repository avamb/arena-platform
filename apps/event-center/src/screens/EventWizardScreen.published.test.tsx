// @vitest-environment jsdom
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { I18nProvider } from "@/lib/i18n";
import { PublishedMeanwhile } from "@/screens/EventWizardScreen";

const roots: Root[] = [];

async function mount(status: string): Promise<HTMLElement> {
  const read = vi.fn(async () =>
    new Response(JSON.stringify({ events: [{ id: "event", org_id: "org", name: "Concert", status }] }), {
      status: 200,
      headers: { "Content-Type": "application/json" },
    }),
  );
  vi.stubGlobal("fetch", read);
  const box = document.body.appendChild(document.createElement("div"));
  const root = createRoot(box);
  roots.push(root);
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  await act(async () =>
    root.render(
      <QueryClientProvider client={client}>
        <I18nProvider locale="en">
          <PublishedMeanwhile orgId="org" eventId="event" />
        </I18nProvider>
      </QueryClientProvider>,
    ),
  );
  await vi.waitFor(async () => {
    await act(async () => {});
    expect(client.getQueryData(["events", "org", "status", "event"])).toBe(status);
  });
  return box;
}

beforeEach(() => vi.stubGlobal("IS_REACT_ACT_ENVIRONMENT", true));
afterEach(() => {
  for (const root of roots.splice(0)) act(() => root.unmount());
  document.body.replaceChildren();
  vi.unstubAllGlobals();
});

describe("a save that stopped half way", () => {
  it("says that the other dates go on sale at once when the event is published", async () => {
    expect((await mount("published")).querySelector('[data-testid="wizard-event-published"]')?.textContent).toContain("go on sale as soon as you save");
  });

  it("says nothing when the event is a draft", async () => {
    expect((await mount("draft")).textContent).toBe("");
  });
});
