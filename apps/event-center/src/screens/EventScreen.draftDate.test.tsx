// @vitest-environment jsdom
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { createMemoryHistory, createRootRoute, createRoute, createRouter, Outlet, RouterProvider } from "@tanstack/react-router";
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { I18nProvider } from "@/lib/i18n";
import { keepSavedNotes } from "@/lib/wizard/savedNotes";
import { EventScreen } from "@/screens/EventScreen";

vi.mock("@/screens/OrgLayout", () => ({
  useOrg: () => ({ orgId: "org", orgName: "Org", access: { can: (p: string) => p === "session.read" || p === "event.read" } }),
}));
vi.mock("@/lib/auth", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/lib/auth")>()),
  useMe: () => ({ data: { organization_memberships: [] } }),
}));

const roots: Root[] = [];
const json = (body: unknown, status = 200) =>
  new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } });

function serve(eventStatus: string) {
  const session = (id: string, status: string, day: string) => ({ id, event_id: "event", status, start_at: `${day}T18:00:00Z`, end_at: `${day}T20:00:00Z` });
  vi.stubGlobal("fetch", async (url: string) => {
    const path = new URL(url, "http://localhost").pathname;
    if (path.endsWith("/events")) return json({ events: [{ id: "event", org_id: "org", name: "Concert", status: eventStatus, session_count: 2 }] });
    if (path.endsWith("/sessions")) {
      return json({ sessions: [session("s1", eventStatus === "draft" ? "draft" : "scheduled", "2027-01-10"), session("s2", "draft", "2027-01-11")] });
    }
    return json({ error: { code: "not_found", message: "" } }, 404);
  });
}

async function mount() {
  const rootRoute = createRootRoute({ component: Outlet });
  const event = createRoute({ getParentRoute: () => rootRoute, path: "/o/$orgId/events/$eventId", component: EventScreen });
  const router = createRouter({
    routeTree: rootRoute.addChildren([event]),
    history: createMemoryHistory({ initialEntries: ["/o/org/events/event#event-sessions"] }),
  });
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const box = document.body.appendChild(document.createElement("div"));
  const root = createRoot(box);
  roots.push(root);
  await router.load();
  await act(async () =>
    root.render(
      <QueryClientProvider client={client}>
        <I18nProvider locale="en">
          <RouterProvider router={router} />
        </I18nProvider>
      </QueryClientProvider>,
    ),
  );
  await vi.waitFor(async () => {
    await act(async () => {});
    expect(box.querySelectorAll('[data-testid="session-row"]')).toHaveLength(2);
  });
  return box;
}

beforeEach(() => {
  vi.stubGlobal("IS_REACT_ACT_ENVIRONMENT", true);
  Element.prototype.scrollIntoView = () => {};
  vi.spyOn(window, "scrollTo").mockImplementation(() => {});
  sessionStorage.clear();
});
afterEach(() => {
  for (const root of roots.splice(0)) act(() => root.unmount());
  document.body.replaceChildren();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
});

describe("a draft date on the event card", () => {
  it("is marked when the event is published, and only that date", async () => {
    serve("published");
    const rows = (await mount()).querySelectorAll('[data-testid="session-row"]');
    expect(rows[0].querySelector('[data-testid="session-draft"]')).toBeNull();
    expect(rows[1].querySelector('[data-testid="session-draft"]')?.textContent).toBe("Draft, not on sale");
  });

  it("has no mark of its own in a draft event", async () => {
    serve("draft");
    expect((await mount()).querySelector('[data-testid="session-draft"]')).toBeNull();
  });

  it("the card shows what the wizard said about the date it saved", async () => {
    serve("published");
    keepSavedNotes("org", "event", [{ kind: "leftDraft", startAt: "2027-01-11T18:00:00Z", tz: "UTC" }]);
    expect((await mount()).querySelector('[data-testid="wizard-saved-left-draft"]')).not.toBeNull();
  });
});
