// @vitest-environment jsdom
/** The form of an event that a save has already written: what the person is told before the next press. */
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { createMemoryHistory, createRootRoute, createRoute, createRouter, Outlet, RouterProvider } from "@tanstack/react-router";
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { I18nProvider } from "@/lib/i18n";
import { loadDraft, newDraft, reduceDraft, saveDraft, type DraftAction, type WizardDraft } from "@/lib/wizard/draft";
import { readSavedNotes } from "@/lib/wizard/savedNotes";
import { EventWizardScreen } from "@/screens/EventWizardScreen";

vi.mock("@/screens/OrgLayout", () => ({
  useOrg: () => ({ orgId: "org", orgName: "Org", access: { can: (p: string) => p === "import.bil24_session" || p === "venue.read" } }),
}));
vi.mock("@/lib/features", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/lib/features")>()),
  wizardGate: () => "ok",
}));

const EVENT = "11111111-1111-4111-8111-111111111111";
const SESSIONS = ["22222222-2222-4222-8222-222222222221", "22222222-2222-4222-8222-222222222222"];
const NOW = new Date("2026-10-16T10:00:00Z");
const WAIT = { timeout: 8000, interval: 50 };
const roots: Root[] = [];

type Bundle = { externalRef: string; publish?: boolean };
/** The server of a test: the status of the event, the dates written, and what fails. */
const server = {
  status: "draft",
  statusFails: false,
  sessionsFail: false,
  failSecondOnce: false,
  posts: [] as Bundle[],
};

const json = (body: unknown, status = 200) => new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } });
const down = () => json({ error: { code: "dependency.database_unavailable", message: "" } }, 503);

async function answer(url: string, init?: RequestInit): Promise<Response> {
  const at = new URL(url, "http://localhost");
  if (at.pathname.endsWith("/imports/event-bundle")) {
    if (at.searchParams.get("dry_run") === "true") return json({ valid: true, errors: [], warnings: [] });
    const bundle = JSON.parse(String(init?.body)) as Bundle;
    server.posts.push(bundle);
    const index = Number(bundle.externalRef.slice(-1)) - 1;
    if (index === 1 && server.failSecondOnce) {
      server.failSecondOnce = false;
      return down();
    }
    return json({ event_id: EVENT, session_id: SESSIONS[index], created: false, warnings: [] });
  }
  if (at.pathname.endsWith("/events")) {
    return server.statusFails ? down() : json({ events: [{ id: EVENT, org_id: "org", name: "Concert", status: server.status }] });
  }
  if (at.pathname.endsWith("/sessions")) {
    return server.sessionsFail ? down() : json({ sessions: SESSIONS.map((id) => ({ id, event_id: EVENT, status: "scheduled" })) });
  }
  if (at.pathname.endsWith("/venues")) {
    return json({ venues: [{ id: "v-1", org_id: "org", name: "Hall", status: "active", timezone: "Europe/Madrid", capacity_default: 200, country: "ES" }] });
  }
  return json({ error: { code: "not_found", message: "" } }, 404);
}

function twoDates(...extra: DraftAction[]): WizardDraft {
  const actions: DraftAction[] = [
    { type: "event", field: "name", value: "Concert" },
    { type: "venueMode", mode: "existing" },
    { type: "venueExisting", venue: { id: "v-1", name: "Hall", timezone: "Europe/Madrid", capacity: 200, country: "ES" } },
    { type: "currency", value: "eur", source: "typed" },
    { type: "dateDay", key: "d1", value: "2036-12-05" },
    { type: "dateField", key: "d1", field: "time", value: "19:00" },
    { type: "catField", key: "d1", catKey: "d1-c1", field: "price", value: "18" },
    { type: "dateAdd", key: "d2", defaultName: "Admission" },
    { type: "dateDay", key: "d2", value: "2036-12-06" },
    { type: "dateField", key: "d2", field: "time", value: "18:00" },
    ...extra,
  ];
  return actions.reduce((d, a) => reduceDraft(d, a, NOW), newDraft("draft-1", NOW, "Admission"));
}

async function open(): Promise<HTMLElement> {
  const rootRoute = createRootRoute({ component: Outlet });
  const wizard = createRoute({ getParentRoute: () => rootRoute, path: "/o/$orgId/events/new", component: EventWizardScreen });
  const card = createRoute({ getParentRoute: () => rootRoute, path: "/o/$orgId/events/$eventId", component: () => <p data-testid="card" /> });
  const list = createRoute({ getParentRoute: () => rootRoute, path: "/o/$orgId/events", component: () => null });
  const router = createRouter({
    routeTree: rootRoute.addChildren([wizard, card, list]),
    history: createMemoryHistory({ initialEntries: ["/o/org/events/new"] }),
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
  return box;
}

/** The tab is closed: only what is stored in the browser is left. */
function closeTab() {
  for (const root of roots.splice(0)) act(() => root.unmount());
  document.body.replaceChildren();
}

const at = (box: HTMLElement, id: string) => box.querySelector<HTMLElement>(`[data-testid="${id}"]`);
const until = (assertion: () => void) =>
  vi.waitFor(async () => {
    await act(async () => {});
    assertion();
  }, WAIT);

/** The two notes never stand together; answers which one is there. */
function note(box: HTMLElement): "draft" | "published" | null {
  const draft = at(box, "wizard-create-note") !== null;
  const published = at(box, "wizard-event-published") !== null;
  expect(draft && published).toBe(false);
  return draft ? "draft" : published ? "published" : null;
}

async function press(box: HTMLElement) {
  await until(() => expect((at(box, "wizard-create") as HTMLButtonElement).disabled).toBe(false));
  await act(async () => at(box, "wizard-create")?.click());
}

beforeEach(() => {
  vi.stubGlobal("IS_REACT_ACT_ENVIRONMENT", true);
  vi.stubGlobal("fetch", answer);
  vi.spyOn(window, "scrollTo").mockImplementation(() => {});
  localStorage.clear();
  sessionStorage.clear();
  Object.assign(server, { status: "draft", statusFails: false, sessionsFail: false, failSecondOnce: false, posts: [] });
});
afterEach(() => {
  closeTab();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
});

describe("the form of an event that is partly saved", { timeout: 30_000 }, () => {
  it("warns before the press when the event was published while the tab was closed", async () => {
    saveDraft("org", twoDates());
    server.failSecondOnce = true;
    const first = await open();
    expect(note(first)).toBe("draft");
    await press(first);
    await until(() => expect(at(first, "wizard-save-partial")?.textContent).toContain("1 of 2 dates are saved. Date 2"));
    expect(loadDraft("org")?.written).toEqual({ eventId: EVENT, dates: 1 });
    closeTab();

    server.status = "published";
    server.posts = [];
    const again = await open();
    await until(() => expect(note(again)).toBe("published"));
    expect(at(again, "wizard-event-published")?.textContent).toContain("go on sale as soon as you save");
    expect(server.posts).toEqual([]);

    await press(again);
    await until(() => expect(at(again, "card")).not.toBeNull());
    expect(server.posts.map((b) => "publish" in b)).toEqual([false, false]);
    // Both answers said created: false. The sessions say that the dates are on sale.
    expect(readSavedNotes("org", EVENT).map((n) => n.kind)).toEqual(["onSale", "onSale"]);
  });

  it("sends nothing when the event is published after the note was shown, and sends on the second press", async () => {
    saveDraft("org", twoDates({ type: "dateWritten", eventId: EVENT, index: 0 }));
    const box = await open();
    await until(() => expect(note(box)).toBe("draft"));
    await until(() => expect((at(box, "wizard-create") as HTMLButtonElement).disabled).toBe(false));
    server.status = "published";
    await press(box);
    await until(() => expect(at(box, "wizard-save-status-changed")).not.toBeNull());
    expect(note(box)).toBe("published");
    expect(server.posts).toEqual([]);

    await press(box);
    await until(() => expect(at(box, "card")).not.toBeNull());
    expect(server.posts.map((b) => "publish" in b)).toEqual([false, false]);
  });

  it("says neither and blocks the press until the status can be read", async () => {
    server.statusFails = true;
    saveDraft("org", twoDates({ type: "dateWritten", eventId: EVENT, index: 0 }));
    const box = await open();
    await until(() => expect(at(box, "wizard-event-unread")).not.toBeNull());
    expect(note(box)).toBeNull();
    expect((at(box, "wizard-create") as HTMLButtonElement).disabled).toBe(true);

    server.statusFails = false;
    server.status = "published";
    await act(async () => at(box, "wizard-event-read")?.click());
    await until(() => expect(note(box)).toBe("published"));
  });

  it("keeps the dates of a draft event drafts, and claims no sale", async () => {
    saveDraft("org", twoDates({ type: "dateWritten", eventId: EVENT, index: 0 }));
    const box = await open();
    await press(box);
    await until(() => expect(at(box, "card")).not.toBeNull());
    expect(server.posts.map((b) => b.publish)).toEqual([false, false]);
    expect(readSavedNotes("org", EVENT)).toEqual([]);
  });

  it("claims nothing when the dates cannot be read after the save", async () => {
    server.status = "published";
    server.sessionsFail = true;
    saveDraft("org", twoDates({ type: "dateWritten", eventId: EVENT, index: 0 }));
    const box = await open();
    await press(box);
    await until(() => expect(at(box, "card")).not.toBeNull());
    expect(readSavedNotes("org", EVENT)).toEqual([]);
  });
});
