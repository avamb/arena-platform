// @vitest-environment jsdom
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { WizardSavedNotes } from "@/components/WizardSavedNotes";
import { I18nProvider, type Locale } from "@/lib/i18n";
import { newDraft, reduceDraft, type DraftAction, type WizardDraft } from "@/lib/wizard/draft";
import { LEFT_DRAFT, type SavedDate } from "@/lib/wizard/save";
import { keepSavedNotes, readSavedNotes, savedNotes } from "@/lib/wizard/savedNotes";

const NOW = new Date("2026-10-16T10:00:00Z");
const roots: Root[] = [];

function draft(): WizardDraft {
  const actions: DraftAction[] = [
    { type: "venueMode", mode: "existing" },
    { type: "venueExisting", venue: { id: "v-1", name: "Hall", timezone: "Europe/Madrid", capacity: 200, country: "ES" } },
    { type: "dateDay", key: "d1", value: "2026-12-05" },
    { type: "dateField", key: "d1", field: "time", value: "19:00" },
    { type: "dateAdd", key: "d2", defaultName: "Admission" },
    { type: "dateDay", key: "d2", value: "2026-12-06" },
    { type: "dateField", key: "d2", field: "time", value: "18:00" },
  ];
  return actions.reduce((d, a) => reduceDraft(d, a, NOW), newDraft("draft-1", NOW, "Admission"));
}

const plain: SavedDate = { sessionId: "s1", onSale: false, warnings: [] };
const onSale: SavedDate = { sessionId: "s2", onSale: true, warnings: [] };
const left: SavedDate = { sessionId: "s2", onSale: false, warnings: [{ code: LEFT_DRAFT, message: "x" }] };

function mount(orgId: string, eventId: string, locale: Locale = "en"): HTMLElement {
  const box = document.body.appendChild(document.createElement("div"));
  const root = createRoot(box);
  roots.push(root);
  act(() =>
    root.render(
      <I18nProvider locale={locale}>
        <WizardSavedNotes orgId={orgId} eventId={eventId} />
      </I18nProvider>,
    ),
  );
  return box;
}

beforeEach(() => {
  vi.stubGlobal("IS_REACT_ACT_ENVIRONMENT", true);
  sessionStorage.clear();
});
afterEach(() => {
  for (const root of roots.splice(0)) act(() => root.unmount());
  document.body.replaceChildren();
  vi.unstubAllGlobals();
});

describe("savedNotes", () => {
  it("names only the dates there is something to say about", () => {
    expect(savedNotes(draft(), [plain, plain])).toEqual([]);
    expect(savedNotes(draft(), [plain, left])).toEqual([{ kind: "leftDraft", startAt: "2026-12-06T17:00:00.000Z", tz: "Europe/Madrid" }]);
    expect(savedNotes(draft(), [plain, onSale])).toEqual([{ kind: "onSale", startAt: "2026-12-06T17:00:00.000Z", tz: "Europe/Madrid" }]);
  });
});

describe("WizardSavedNotes", () => {
  it("shows the date that stayed a draft on every page of the event until it is closed", () => {
    keepSavedNotes("org", "event", savedNotes(draft(), [plain, left]));
    const seats = mount("org", "event");
    const text = seats.querySelector('[data-testid="wizard-saved-left-draft"]')?.textContent ?? "";
    expect(text).toContain("drafts");
    expect(text).toContain("6");
    expect(text).toContain("18:00");
    expect(seats.querySelector('[data-testid="wizard-saved-on-sale"]')).toBeNull();

    const card = mount("org", "event", "ru");
    expect(card.textContent).toContain("остались черновиками");
    act(() => card.querySelector<HTMLButtonElement>('[data-testid="wizard-saved-close"]')?.click());
    expect(card.textContent).toBe("");
    expect(readSavedNotes("org", "event")).toEqual([]);
  });

  it("says that a date is on sale, and nothing on the page of another event", () => {
    keepSavedNotes("org", "event", savedNotes(draft(), [plain, onSale]));
    expect(mount("org", "event").querySelector('[data-testid="wizard-saved-on-sale"]')?.textContent).toContain("18:00");
    expect(mount("org", "other").textContent).toBe("");
    expect(mount("org-2", "event").textContent).toBe("");
  });

  it("ignores a stored value it cannot read", () => {
    sessionStorage.setItem("arena.ec.savedDates.org.event", '[{"kind":"other"}]');
    expect(mount("org", "event").textContent).toBe("");
    sessionStorage.setItem("arena.ec.savedDates.org.event", "{");
    expect(mount("org", "event").textContent).toBe("");
  });
});
