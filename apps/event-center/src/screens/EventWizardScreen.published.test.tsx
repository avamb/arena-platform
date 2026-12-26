// @vitest-environment jsdom
/** The form of an event that a save has already written: what the person is told before the next press. */
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { createMemoryHistory, createRootRoute, createRoute, createRouter, Outlet, RouterProvider } from "@tanstack/react-router";
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { I18nProvider } from "@/lib/i18n";
import { draftStorageKey, loadDraft, newDraft, reduceDraft, saveDraft, type DraftAction, type WizardDraft } from "@/lib/wizard/draft";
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
const NEW_EVENT = "33333333-3333-4333-8333-333333333333";
const SESSIONS = ["22222222-2222-4222-8222-222222222221", "22222222-2222-4222-8222-222222222222"];
const NOW = new Date("2026-10-16T10:00:00Z");
const WAIT = { timeout: 8000, interval: 50 };
const roots: Root[] = [];

type Bundle = { externalRef: string; publish?: boolean; actionEvent: { day: string }; action: { arenaEventId?: string } };
/** The server of a test: the status of the event, the dates written, and what fails. */
const server = {
  eventId: EVENT,
  status: "draft",
  statusFails: false,
  sessionsFail: false,
  failSecondOnce: 0,
  posts: [] as Bundle[],
  /** The sessions by the key that made them: a repeat of a key edits its session. */
  days: new Map<string, string>(),
  /** The answer to the next write is lost, after the write was made. */
  loseAnswerOnce: false,
  /** Something on the way answers the list with a page of its own. */
  proxy404: false,
  /** Every event made: a bundle of an unknown key that names no event makes one. */
  made: 0,
  /** The keys of a deleted event start with this; the server refuses them. */
  deleted: "",
};

const json = (body: unknown, status = 200) => new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } });
const down = () => json({ error: { code: "dependency.database_unavailable", message: "" } }, 503);

async function answer(url: string, init?: RequestInit): Promise<Response> {
  const at = new URL(url, "http://localhost");
  if (at.pathname.endsWith("/imports/event-bundle")) {
    const bundle = JSON.parse(String(init?.body)) as Bundle;
    const refused = server.deleted !== "" && bundle.externalRef.startsWith(server.deleted);
    const error = { code: "import.session_deleted", message: "externalRef points at a deleted session" };
    if (at.searchParams.get("dry_run") === "true") {
      return json({ valid: !refused, errors: refused ? [{ ...error, field: "/externalRef", status: 409 }] : [], warnings: [] });
    }
    server.posts.push(bundle);
    if (refused) return json({ error }, 409);
    if (server.failSecondOnce !== 0 && bundle.action.arenaEventId !== undefined && !server.days.has(bundle.externalRef)) {
      const status = server.failSecondOnce;
      server.failSecondOnce = 0;
      return json({ error: { code: "x", message: "" } }, status);
    }
    // The first date of a new key makes a new event.
    if (server.status === "deleted") Object.assign(server, { status: "draft", eventId: NEW_EVENT });
    if (!server.days.has(bundle.externalRef) && bundle.action.arenaEventId === undefined) server.made += 1;
    server.days.set(bundle.externalRef, bundle.actionEvent.day);
    if (server.loseAnswerOnce) {
      server.loseAnswerOnce = false;
      return down();
    }
    const index = [...server.days.keys()].indexOf(bundle.externalRef);
    return json({ event_id: server.eventId, session_id: SESSIONS[index], created: false, warnings: [] });
  }
  if (at.pathname.endsWith("/events")) {
    if (server.proxy404) return new Response("<html>Not found</html>", { status: 404, headers: { "Content-Type": "text/html" } });
    return server.statusFails ? down() : json({ events: server.status === "deleted" ? [] : [{ id: server.eventId, org_id: "org", name: "Concert", status: server.status }] });
  }
  if (at.pathname.endsWith("/sessions")) {
    return server.sessionsFail ? down() : json({ sessions: SESSIONS.map((id) => ({ id, event_id: server.eventId, status: "scheduled" })) });
  }
  if (at.pathname.endsWith("/venues")) {
    return json({ venues: [{ id: "v-1", org_id: "org", name: "Hall", status: "active", timezone: "Europe/Madrid", capacity_default: 200, country: "ES" }] });
  }
  return json({ error: { code: "not_found", message: "" } }, 404);
}

function twoDates(): WizardDraft {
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
  ];
  return actions.reduce((d, a) => reduceDraft(d, a, NOW), newDraft("draft-1", NOW, "Admission"));
}

/** A draft as it was stored before the dates had keys of their own: their keys are their places. */
function store(written: number) {
  saveDraft("org", twoDates());
  const raw = JSON.parse(localStorage.getItem(draftStorageKey("org")) ?? "{}") as { dates: { ref?: string }[]; written: unknown };
  for (const d of raw.dates) delete d.ref;
  raw.written = { eventId: written > 0 ? EVENT : "", dates: written };
  localStorage.setItem(draftStorageKey("org"), JSON.stringify(raw));
  for (let i = 0; i < written; i += 1) server.days.set(`web:org:draft-1:${i + 1}`, "stored");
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
  Object.assign(server, { eventId: EVENT, status: "draft", statusFails: false, sessionsFail: false, failSecondOnce: 0, posts: [], days: new Map(), deleted: "", loseAnswerOnce: false, proxy404: false, made: 0 });
});
afterEach(() => {
  closeTab();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
});

describe("the form of an event that is partly saved", { timeout: 30_000 }, () => {
  it("warns before the press when the event was published while the tab was closed", async () => {
    store(0);
    server.failSecondOnce = 503;
    const first = await open();
    expect(note(first)).toBe("draft");
    await press(first);
    await until(() => expect(at(first, "wizard-save-partial")?.textContent).toContain("1 of 2 dates are saved. Date 2"));
    expect(loadDraft("org")?.written.eventId).toBe(EVENT);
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
    store(1);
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
    store(1);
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
    store(1);
    const box = await open();
    await press(box);
    await until(() => expect(at(box, "card")).not.toBeNull());
    expect(server.posts.map((b) => b.publish)).toEqual([false, false]);
    expect(readSavedNotes("org", EVENT)).toEqual([]);
  });

  it("claims nothing when the dates cannot be read after the save", async () => {
    server.status = "published";
    server.sessionsFail = true;
    store(1);
    const box = await open();
    await press(box);
    await until(() => expect(at(box, "card")).not.toBeNull());
    expect(readSavedNotes("org", EVENT)).toEqual([]);
  });
});

describe("the keys of the dates", { timeout: 30_000 }, () => {
  it("removing a saved date asks first, and the next date does not move its session", async () => {
    store(0);
    server.failSecondOnce = 422;
    const box = await open();
    await press(box);
    await until(() => expect(at(box, "wizard-save-partial")).not.toBeNull());
    const [first] = [...server.days.entries()];

    await act(async () => at(box, "wizard-date-0-remove")?.click());
    const asked = at(box, "wizard-date-0-remove-confirm")?.textContent ?? "";
    await act(async () => at(box, "wizard-date-0-remove-yes")?.click());
    expect(at(box, "wizard-date-1")).toBeNull();
    await press(box);
    await until(() => expect(at(box, "card")).not.toBeNull());
    // The saved date is what it was, and the other one is a session of its own.
    expect([...server.days.entries()]).toEqual([first, ["web:org:draft-1:2", expect.any(String)]]);
    expect(asked).toContain("it stays in the event");
  });

  it("asks about a date whose answer was lost, and removes one that was never sent at once", async () => {
    store(0);
    server.failSecondOnce = 503;
    const box = await open();
    await press(box);
    await until(() => expect(at(box, "wizard-save-partial")).not.toBeNull());
    await act(async () => at(box, "wizard-date-1-remove")?.click());
    expect(at(box, "wizard-date-1-remove-confirm")?.textContent).toContain("do not know");
    await act(async () => at(box, "wizard-date-1-remove-no")?.click());
    expect(at(box, "wizard-date-1-remove-confirm")).toBeNull();
    await act(async () => at(box, "wizard-date-add")?.click());
    await act(async () => at(box, "wizard-date-2-remove")?.click());
    expect(at(box, "wizard-date-2")).toBeNull();
  });

  it("an event deleted before the form was opened: the check and the save use new keys", async () => {
    store(1);
    server.status = "deleted";
    server.deleted = "web:org:draft-1:";
    server.days.clear();
    const box = await open();
    await press(box);
    await until(() => expect(at(box, "card")).not.toBeNull());
    expect(server.days.size).toBe(2);
    expect(localStorage.getItem(draftStorageKey("org"))).toBeNull();
  });

  it("the first answer was lost and the event is deleted: a form opened again makes a new one", async () => {
    store(0);
    server.loseAnswerOnce = true;
    const first = await open();
    await press(first);
    await until(() => expect(at(first, "wizard-save-unknown")).not.toBeNull());
    closeTab();
    server.deleted = "web:org:draft-1:";
    server.days.clear();
    server.posts = [];
    const box = await open();
    await until(() => expect((at(box, "wizard-create") as HTMLButtonElement).disabled).toBe(false));
    await press(box);
    await until(() => expect(at(box, "card")).not.toBeNull());
    expect(server.posts.every((b) => !b.externalRef.startsWith("web:org:draft-1:"))).toBe(true);
    expect(server.days.size).toBe(2);
  });

  it("the first answer was lost and the event is deleted before the repeat: it says so, and the next press makes a new one", async () => {
    store(0);
    server.loseAnswerOnce = true;
    const box = await open();
    await press(box);
    await until(() => expect(at(box, "wizard-save-unknown")).not.toBeNull());
    server.deleted = "web:org:draft-1:";
    server.days.clear();
    await press(box);
    await until(() => expect(at(box, "wizard-save-rejected")).not.toBeNull());
    expect(at(box, "wizard-save-rejected")?.textContent).toContain("was deleted");
    expect(server.days.size).toBe(0);
    await press(box);
    await until(() => expect(at(box, "card")).not.toBeNull());
    expect(server.days.size).toBe(2);
  });

  it("an event deleted while the form was open: the press makes a new one", async () => {
    store(1);
    const box = await open();
    await until(() => expect((at(box, "wizard-create") as HTMLButtonElement).disabled).toBe(false));
    server.status = "deleted";
    server.deleted = "web:org:draft-1:";
    server.days.clear();
    await press(box);
    await until(() => expect(server.posts.length).toBeGreaterThan(0));
    await until(() => expect(at(box, "card") ?? at(box, "wizard-save-rejected")).not.toBeNull());
    expect(at(box, "wizard-save-rejected")?.textContent).toBeUndefined();
    expect(server.days.size).toBe(2);
    expect(localStorage.getItem(draftStorageKey("org"))).toBeNull();
  });

  it("a page of a proxy with 404 is not a deleted event: nothing changes until the status is read", async () => {
    store(1);
    server.proxy404 = true;
    const box = await open();
    await until(() => expect(at(box, "wizard-event-unread") ?? at(box, "wizard-create-note")).not.toBeNull());
    // The check of the form has time to end: the press must stay closed for the status alone.
    await until(() => expect(at(box, "wizard-status")?.className).toContain("notice-ok"));
    expect(loadDraft("org")).toMatchObject({ id: "draft-1", written: { eventId: EVENT } });
    expect(at(box, "wizard-event-unread")).not.toBeNull();
    expect((at(box, "wizard-create") as HTMLButtonElement).disabled).toBe(true);

    server.proxy404 = false;
    await act(async () => at(box, "wizard-event-read")?.click());
    await press(box);
    await until(() => expect(at(box, "card")).not.toBeNull());
    expect(server.made).toBe(0);
  });

  it("the same page at the press: nothing is sent, the keys stay, and the form asks to read the status", async () => {
    store(1);
    const box = await open();
    await until(() => expect((at(box, "wizard-create") as HTMLButtonElement).disabled).toBe(false));
    server.proxy404 = true;
    await press(box);
    await until(() => expect(at(box, "card") ?? at(box, "wizard-save-unknown") ?? at(box, "wizard-save-rejected")).not.toBeNull());
    expect(server.posts).toEqual([]);
    expect(at(box, "wizard-event-unread")).not.toBeNull();
    expect(loadDraft("org")).toMatchObject({ id: "draft-1", written: { eventId: EVENT } });
  });

  it("the first date with a lost answer stays until it is sent again, so there is one event", async () => {
    store(0);
    server.loseAnswerOnce = true;
    const first = await open();
    await press(first);
    await until(() => expect(at(first, "wizard-save-unknown")).not.toBeNull());
    expect(server.made).toBe(1);
    closeTab();

    const box = await open();
    await act(async () => at(box, "wizard-date-0-remove")?.click());
    await act(async () => at(box, "wizard-date-0-remove-yes")?.click());
    const asked = at(box, "wizard-date-0-remove-confirm")?.textContent;
    // The second date is refused: the person is still in the form, with the first one saved.
    server.failSecondOnce = 422;
    await press(box);
    await until(() => expect(at(box, "card") ?? at(box, "wizard-save-partial") ?? at(box, "wizard-save-rejected")).not.toBeNull());
    expect(server.made).toBe(1);
    expect(asked).toContain("you cannot remove it yet");

    // The answer came: the date can be removed now, and the other one joins the same event.
    expect(at(box, "wizard-date-0-remove-yes")).not.toBeNull();
    await act(async () => at(box, "wizard-date-0-remove-yes")?.click());
    await press(box);
    await until(() => expect(at(box, "card")).not.toBeNull());
    expect(server.made).toBe(1);
  });

  it("a first date the server refused can be removed at once, and a lost one leaves with the whole form", async () => {
    store(0);
    server.loseAnswerOnce = true;
    const box = await open();
    await press(box);
    await until(() => expect(at(box, "wizard-save-unknown")).not.toBeNull());
    await act(async () => at(box, "wizard-clear")?.click());
    expect(loadDraft("org")).toBeNull();
    closeTab();

    store(0);
    const draft = loadDraft("org")!;
    const refused = reduceDraft(reduceDraft(draft, { type: "dateSent", ref: "1" }), { type: "dateRefused", ref: "1" });
    saveDraft("org", refused);
    const again = await open();
    await act(async () => at(again, "wizard-date-0-remove")?.click());
    expect(at(again, "wizard-date-1")).toBeNull();
  });
});
