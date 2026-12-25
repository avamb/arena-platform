/**
 * What the organizer has to know about the dates a save wrote, kept for the
 * page the wizard opens next (the event card or the seat map): a date that
 * stayed a draft in a published event, and a date that is on sale at once.
 *
 * The notes live in this tab until the person closes them: the seat map comes
 * before the card, and both show them.
 */
import { venueTimezone, type WizardDraft } from "@/lib/wizard/draft";
import { parseTime } from "@/lib/wizard/parse";
import { LEFT_DRAFT, type SavedDate } from "@/lib/wizard/save";
import { wallToEpoch } from "@/lib/wizard/zones";

export interface SavedNote {
  kind: "leftDraft" | "onSale";
  /** The start of the date, ISO; "" when it could not be read. */
  startAt: string;
  tz: string;
}

const key = (orgId: string, eventId: string) => `arena.ec.savedDates.${orgId}.${eventId}`;

/** The notes of a save: `dates` stands in the order of the draft's dates. */
export function savedNotes(draft: WizardDraft, dates: readonly SavedDate[]): SavedNote[] {
  const tz = venueTimezone(draft.venue);
  const out: SavedNote[] = [];
  dates.forEach((saved, i) => {
    const date = draft.dates[i];
    if (date === undefined) return;
    const left = saved.warnings.some((w) => w.code === LEFT_DRAFT);
    if (!left && !saved.onSale) return;
    const at = wallToEpoch(date.day, parseTime(date.time) ?? "", tz);
    out.push({ kind: left ? "leftDraft" : "onSale", startAt: at === null ? "" : new Date(at).toISOString(), tz });
  });
  return out;
}

export function keepSavedNotes(orgId: string, eventId: string, notes: readonly SavedNote[]): void {
  if (notes.length === 0) return;
  try {
    sessionStorage.setItem(key(orgId, eventId), JSON.stringify(notes));
  } catch {
    // A browser without storage: the event card still marks a date that is a draft.
  }
}

export function readSavedNotes(orgId: string, eventId: string): SavedNote[] {
  try {
    const raw: unknown = JSON.parse(sessionStorage.getItem(key(orgId, eventId)) ?? "[]");
    if (!Array.isArray(raw)) return [];
    return raw.filter(
      (n): n is SavedNote =>
        typeof n === "object" && n !== null && (n.kind === "leftDraft" || n.kind === "onSale") && typeof n.startAt === "string" && typeof n.tz === "string",
    );
  } catch {
    return [];
  }
}

export function clearSavedNotes(orgId: string, eventId: string): void {
  try {
    sessionStorage.removeItem(key(orgId, eventId));
  } catch {
    // Nothing was kept.
  }
}
