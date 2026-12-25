/**
 * The draft of the event wizard (task 6-1a, spec 40 section 5.6, plan stage 6).
 *
 * Pure types and a reducer, free of React, so every rule is tested without a
 * DOM. The draft holds what the person typed in the sections "Event",
 * "Venue", "Dates" and "Tickets" (the last two are datesDraft.ts, 6-1b).
 * Saving joins in 6-1c. A new section bumps DRAFT_VERSION, and an older
 * stored draft is then dropped, never half read, EXCEPT a version-2 draft
 * (no poster yet), which is read whole and gets an empty poster (7-1), and a
 * version-3 draft (poster ids, no poster decision), which is read whole and gets
 * the decision its ids imply: neither adds anything a person typed, so no work
 * is thrown away and no uploaded picture has to be uploaded again.
 *
 * The draft lives in this browser only (localStorage, one per organization).
 * It holds an event name, a description and a venue: no personal data. The
 * poster part holds two stable ids at most (the uploaded media object and the
 * created event) and the person's decision (poster or "continue without"):
 * never the file, a blob address, a signed link, a token or anything a model read.
 */
import { artOfLegacy } from "@/lib/richText";
import { makeId } from "@/lib/wizard/ids";
import { applyDateAction, emptyDate, isBlankDate, isDateAction, parseDates, type DateAction, type DateEntry } from "@/lib/wizard/datesDraft";
import { applySeatingAction, emptySeating, isSeatingAction, parseSeating, type SeatingAction, type SeatingSection } from "@/lib/wizard/seating";

/** The age ratings the database accepts (`events_age_rating_check`, migration 0051). */
export const AGE_OPTIONS = ["0+", "6+", "12+", "16+", "18+", "NR"] as const;
export type AgeRating = (typeof AGE_OPTIONS)[number];

export function isAgeRating(value: string): value is AgeRating {
  return (AGE_OPTIONS as readonly string[]).includes(value);
}

/**
 * Longest event name and description, as the bot's wizard keeps them. The description is counted in VISIBLE
 * characters (the text a reader sees), never in the length of its HTML (spec 44, RT-11).
 */
export const MAX_NAME_RUNES = 200;
export const MAX_DESCRIPTION_RUNES = 4000;
/** The largest hall the wizard accepts, as the bot's `maxCount`. */
export const MAX_CAPACITY = 1_000_000;

/**
 * Version 5 (spec 44, RT-11): the description is kept as ART, the editor's HTML subset. A draft of version 2 to 4
 * holds the old plain text the textarea gave; it is converted once, when read (parseDraft).
 */
export const DRAFT_VERSION = 5;
/** The oldest stored version that is still read (and upgraded) instead of dropped. */
export const OLDEST_READABLE_DRAFT_VERSION = 2;

export type VenueMode = "" | "existing" | "new";

export interface EventSection {
  name: string;
  /** ART (the editor's HTML subset), "" when empty. */
  description: string;
  /** "" = not chosen. */
  age: AgeRating | "";
  /** "" = the organization itself promotes the event. */
  promoterId: string;
  /** The name shown for the chosen promoter, kept so a reload shows it at once. */
  promoterName: string;
}

export interface VenueSection {
  mode: VenueMode;
  /** The chosen venue of the organization (mode "existing"). */
  existingId: string;
  existingName: string;
  /** The time zone of the chosen venue, read from the list. */
  existingTimezone: string;
  existingCapacity: number | null;
  /**
   * The country of the chosen venue (ISO 3166-1 alpha-2), "" when unknown. It decides the currency, and
   * a shared verified venue is not in the organization's list, so it is kept here. A stored draft without
   * it reads as "", so no version bump.
   */
  existingCountry: string;
  /** A new venue (mode "new"). Kept when the person switches mode and back. */
  newName: string;
  /** ISO 3166-1 alpha-2, upper case; "" = not chosen. */
  countryIso2: string;
  cityName: string;
  /** IANA zone. */
  timezone: string;
  /** Typed as is; parsed by `parseCapacity`. */
  capacity: string;
  /** The street address of the new venue; optional (F-004). Read leniently: an older draft has none. */
  address: string;
}

/**
 * What the poster of this draft has reached. The chosen FILE lives in memory
 * only; these ids are what survives a reload.
 *  - `mediaId`: the picture is uploaded (not yet the poster of anything);
 *  - `eventId`: the event exists (the draft's own key made it); the poster may
 *    still be waiting to be attached.
 */
export interface PosterRef {
  mediaId: string;
  eventId: string;
}

/**
 * What a save has already written, kept from the first date on: the event exists while the form is still open.
 * (`poster.eventId` is another fact: every date is saved and only the poster waits, so it closes the form.)
 * A stored draft without it reads as nothing written, so no version bump.
 */
export interface WrittenRef {
  eventId: string;
  /** `DateEntry.ref` of every written date, a date removed from the form later included. */
  refs: string[];
  /** Dates that were sent and whose answer never came: they may be written. */
  unsure: string[];
}

export function nothingWritten(): WrittenRef {
  return { eventId: "", refs: [], unsure: [] };
}

/** What the event has of a date: nothing, the date itself, or nobody knows (the answer was lost). */
export function writtenState(d: WizardDraft, ref: string): "no" | "yes" | "unsure" {
  return d.written.refs.includes(ref) ? "yes" : d.written.unsure.includes(ref) ? "unsure" : "no";
}

/**
 * True while the date may not be removed: its answer was lost before the event had a known id. That date is the only
 * way back to the event it may have made, so without it the next date would make a second event.
 */
export function mustResend(d: WizardDraft, ref: string): boolean {
  return d.written.eventId === "" && writtenState(d, ref) === "unsure";
}

const strings = (v: unknown): string[] => (Array.isArray(v) ? v.filter((x): x is string => typeof x === "string" && x !== "") : []);

function parseWritten(raw: unknown, dates: readonly DateEntry[]): WrittenRef {
  const w = (raw ?? {}) as Partial<Record<keyof WrittenRef | "dates", unknown>>;
  const eventId = typeof w.eventId === "string" ? w.eventId : "";
  // An older draft counted the written dates; their keys were their places.
  const refs = Number.isInteger(w.dates) ? dates.slice(0, Math.max(w.dates as number, 0)).map((e) => e.ref) : strings(w.refs);
  return { eventId: refs.length === 0 ? "" : eventId, refs: eventId === "" ? [] : refs, unsure: strings(w.unsure) };
}

export function emptyPoster(): PosterRef {
  return { mediaId: "", eventId: "" };
}

/**
 * The first step of the wizard is the poster. "" = the person has not decided
 * yet; "poster" = a picture is uploaded (its id is `poster.mediaId`);
 * "skipped" = the person chose "Continue without a poster" on purpose.
 */
export type PosterDecision = "" | "poster" | "skipped";

export function isPosterDecision(v: unknown): v is PosterDecision {
  return v === "" || v === "poster" || v === "skipped";
}

/** True when the poster part holds something worth keeping: an id or a decision. */
export function hasPosterRefs(d: WizardDraft): boolean {
  return d.poster.mediaId !== "" || d.poster.eventId !== "" || d.posterDecision !== "";
}

export interface WizardDraft {
  version: typeof DRAFT_VERSION;
  /** Names the draft in the idempotency key of the later save (6-1c). */
  id: string;
  event: EventSection;
  venue: VenueSection;
  /** The dates, in the order the person added them; always at least one. */
  dates: DateEntry[];
  /**
   * The hall plan the dates are sold by (seating.ts); free seating without
   * one. Belongs to the chosen existing venue: another venue clears it. A
   * stored draft without it reads as free seating, so no version bump.
   */
  seating: SeatingSection;
  /** ISO 4217, upper case; "" = not known yet. */
  currency: string;
  /** Where the currency came from: the country (auto), or typed by the person. */
  currencySource: "auto" | "typed";
  poster: PosterRef;
  posterDecision: PosterDecision;
  written: WrittenRef;
  updatedAt: string;
}

export function emptyEvent(): EventSection {
  return { name: "", description: "", age: "", promoterId: "", promoterName: "" };
}

export function emptyVenue(): VenueSection {
  return {
    mode: "",
    existingId: "",
    existingName: "",
    existingTimezone: "",
    existingCapacity: null,
    existingCountry: "",
    newName: "",
    countryIso2: "",
    cityName: "",
    timezone: "",
    capacity: "",
    address: "",
  };
}

/**
 * A new draft with one empty date. `defaultName` is the name of its first
 * category ("Admission" in the person's language), like the bot's default
 * button.
 */
export function newDraft(id: string, now: Date = new Date(), defaultName = ""): WizardDraft {
  return {
    version: DRAFT_VERSION,
    id,
    event: emptyEvent(),
    venue: emptyVenue(),
    dates: [emptyDate("d1", defaultName, makeId())],
    seating: emptySeating(),
    currency: "",
    currencySource: "auto",
    poster: emptyPoster(),
    posterDecision: "",
    written: nothingWritten(),
    updatedAt: now.toISOString(),
  };
}

/** A venue of the organization, as the wizard needs it (a slice of `VenueItem`). */
export interface VenueChoice {
  id: string;
  name: string;
  timezone: string | null;
  capacity: number | null;
  country: string | null;
}

export type DraftAction =
  | { type: "event"; field: "name" | "description"; value: string }
  | { type: "age"; value: AgeRating | "" }
  | { type: "promoter"; id: string; name: string }
  | { type: "venueMode"; mode: VenueMode }
  | { type: "venueExisting"; venue: VenueChoice | null }
  | { type: "venueNew"; field: "newName" | "cityName" | "capacity" | "address"; value: string }
  /** F-004: the save created the new venue; from now on the draft names it (a retry never makes a second one). */
  | { type: "venueCreated"; venue: VenueChoice }
  /** The save sends the date; a refusal takes that back, because nothing was written. */
  | { type: "dateSent"; ref: string }
  | { type: "dateRefused"; ref: string }
  /** The save wrote the date into the event. */
  | { type: "dateWritten"; eventId: string; ref: string }
  /** The event is deleted: the old keys belong to its deleted dates, so the draft and its dates get new ones. */
  | { type: "rekey"; id: string; refs: readonly string[] }
  | { type: "country"; iso2: string }
  | { type: "timezone"; value: string }
  | { type: "currency"; value: string; source: "auto" | "typed" }
  | { type: "posterUploaded"; mediaId: string }
  | { type: "posterCreated"; eventId: string }
  | { type: "posterCleared" }
  | { type: "posterSkipped" }
  | DateAction
  | SeatingAction
  | { type: "reset"; id: string; defaultName: string };

/** Folds an answer into the draft. The clock is passed in, so the reducer stays pure. */
export function reduceDraft(draft: WizardDraft, action: DraftAction, now: Date = new Date()): WizardDraft {
  const next = apply(draft, action);
  return next === draft ? draft : { ...next, updatedAt: now.toISOString() };
}

function apply(d: WizardDraft, a: DraftAction): WizardDraft {
  switch (a.type) {
    case "event":
      return { ...d, event: { ...d.event, [a.field]: a.value } };
    case "age":
      return { ...d, event: { ...d.event, age: a.value } };
    case "promoter":
      return { ...d, event: { ...d.event, promoterId: a.id, promoterName: a.name } };
    case "venueMode":
      // A plan belongs to an existing venue: a new venue is sold without one.
      return d.venue.mode === a.mode ? d : { ...d, venue: { ...d.venue, mode: a.mode }, seating: emptySeating() };
    case "venueExisting": {
      if (a.venue === null) {
        return {
          ...d,
          venue: { ...d.venue, existingId: "", existingName: "", existingTimezone: "", existingCapacity: null, existingCountry: "" },
          seating: emptySeating(),
        };
      }
      return {
        ...d,
        // The plan of the venue chosen before does not belong to this one.
        seating: a.venue.id === d.venue.existingId ? d.seating : emptySeating(),
        venue: {
          ...d.venue,
          mode: "existing",
          existingId: a.venue.id,
          existingName: a.venue.name,
          existingTimezone: a.venue.timezone ?? "",
          existingCapacity: a.venue.capacity,
          existingCountry: a.venue.country ?? "",
        },
      };
    }
    case "venueNew":
      return { ...d, venue: { ...d.venue, [a.field]: a.value } };
    case "venueCreated":
      return {
        ...d,
        venue: {
          ...d.venue,
          mode: "existing",
          existingId: a.venue.id,
          existingName: a.venue.name,
          existingTimezone: a.venue.timezone ?? "",
          existingCapacity: a.venue.capacity,
          existingCountry: a.venue.country ?? "",
        },
      };
    case "dateWritten": {
      const refs = d.written.refs.includes(a.ref) ? d.written.refs : [...d.written.refs, a.ref];
      return { ...d, written: { eventId: a.eventId, refs, unsure: d.written.unsure.filter((r) => r !== a.ref) } };
    }
    case "dateSent":
      if (writtenState(d, a.ref) !== "no") return d;
      return { ...d, written: { ...d.written, unsure: [...d.written.unsure, a.ref] } };
    case "dateRefused":
      return { ...d, written: { ...d.written, unsure: d.written.unsure.filter((r) => r !== a.ref) } };
    case "rekey":
      return {
        ...d,
        id: a.id,
        dates: d.dates.map((e, i) => ({ ...e, ref: a.refs[i] ?? e.ref })),
        written: nothingWritten(),
        poster: { ...d.poster, eventId: "" },
      };
    case "country": {
      const iso2 = a.iso2.trim().toUpperCase();
      if (iso2 === d.venue.countryIso2) return d;
      // A zone and a city belong to one country: a new country clears both.
      return { ...d, venue: { ...d.venue, countryIso2: iso2, cityName: "", timezone: "" } };
    }
    case "timezone":
      return { ...d, venue: { ...d.venue, timezone: a.value } };
    case "currency": {
      const value = a.value.trim().toUpperCase();
      // A value read from the country never overwrites what the person typed.
      if (a.source === "auto" && d.currencySource === "typed" && d.currency !== "") return d;
      if (value === d.currency && a.source === d.currencySource) return d;
      return { ...d, currency: value, currencySource: a.source };
    }
    case "posterUploaded":
      // An uploaded picture IS the decision: the person chose to give a poster.
      return d.poster.mediaId === a.mediaId && d.posterDecision === "poster"
        ? d
        : { ...d, poster: { ...d.poster, mediaId: a.mediaId }, posterDecision: "poster" };
    case "posterCreated":
      return d.poster.eventId === a.eventId ? d : { ...d, poster: { ...d.poster, eventId: a.eventId } };
    case "posterCleared":
      // Another picture (or none) replaces the uploaded one; an existing event stays what it is.
      // The decision goes back to "not decided": removing the poster is not choosing to go without.
      return d.poster.mediaId === "" && d.posterDecision === "" ? d : { ...d, poster: { ...d.poster, mediaId: "" }, posterDecision: "" };
    case "posterSkipped":
      // A conscious "Continue without a poster". An uploaded picture is dropped from the draft (it stays unattached in storage).
      return d.posterDecision === "skipped" && d.poster.mediaId === "" ? d : { ...d, poster: { ...d.poster, mediaId: "" }, posterDecision: "skipped" };
    case "reset":
      return newDraft(a.id, new Date(), a.defaultName);
    default:
      if (isSeatingAction(a)) {
        const seating = applySeatingAction(d.seating, a);
        return seating === d.seating ? d : { ...d, seating };
      }
      return isDateAction(a) ? applyDateAction(d, a) : d;
  }
}

/** True when the person has typed or chosen anything (an untouched draft is not worth keeping). */
export function isBlank(d: WizardDraft): boolean {
  const e = d.event;
  const v = d.venue;
  return (
    e.name === "" &&
    e.description === "" &&
    e.age === "" &&
    e.promoterId === "" &&
    v.mode === "" &&
    v.newName === "" &&
    v.countryIso2 === "" &&
    v.cityName === "" &&
    v.capacity === "" &&
    v.address === "" &&
    d.dates.length === 1 &&
    isBlankDate(d.dates[0])
  );
}

/** Whole places, 1 to MAX_CAPACITY; "1 200" is read as 1200. Null when it is not a count. */
export function parseCapacity(raw: string): number | null {
  const s = raw.replace(/[\s  ]/g, "");
  if (!/^\d{1,7}$/.test(s)) return null;
  const n = Number(s);
  return n >= 1 && n <= MAX_CAPACITY ? n : null;
}

/** The currency of the draft when it looks like an ISO 4217 code, else "". */
export function validCurrency(raw: string): string {
  const s = raw.trim().toUpperCase();
  return /^[A-Z]{3}$/.test(s) ? s : "";
}

export function runeLength(s: string): number {
  return [...s].length;
}

/** The time zone the draft's venue will have, whichever mode it is in. */
export function venueTimezone(v: VenueSection): string {
  return v.mode === "existing" ? v.existingTimezone : v.timezone;
}

/** The place count of the venue the person named, null when unknown. */
export function venueCapacity(v: VenueSection): number | null {
  return v.mode === "existing" ? v.existingCapacity : parseCapacity(v.capacity);
}

// ─── storage ─────────────────────────────────────────────────────────────────

/** One draft per organization, in this browser only. */
export function draftStorageKey(orgId: string): string {
  return `arena.events.wizard.${orgId}`;
}

/**
 * Reads a stored draft. Anything unreadable, from another version or of the
 * wrong shape is dropped (null): a half-read draft would put wrong values into
 * a bundle. Storage can throw (blocked, private window), so it is wrapped.
 */
export function loadDraft(orgId: string, storage: Pick<Storage, "getItem"> | null = safeStorage()): WizardDraft | null {
  if (storage === null) return null;
  try {
    const raw = storage.getItem(draftStorageKey(orgId));
    if (raw === null) return null;
    return parseDraft(JSON.parse(raw));
  } catch {
    return null;
  }
}

export function saveDraft(
  orgId: string,
  draft: WizardDraft,
  storage: Pick<Storage, "setItem" | "removeItem"> | null = safeStorage(),
): void {
  if (storage === null) return;
  try {
    if (isBlank(draft) && !hasPosterRefs(draft)) storage.removeItem(draftStorageKey(orgId));
    else storage.setItem(draftStorageKey(orgId), JSON.stringify(draft));
  } catch {
    // The draft then lives for this visit only.
  }
}

/**
 * Records poster progress in the STORED draft `draftId` (an upload or a save
 * that finishes after the screen is gone must still not be lost). Another
 * draft of the same organization (another id) is never touched.
 */
export function recordPosterProgress(
  orgId: string,
  draftId: string,
  patch: Partial<PosterRef>,
  storage: Pick<Storage, "getItem" | "setItem" | "removeItem"> | null = safeStorage(),
): void {
  if (storage === null) return;
  const stored = loadDraft(orgId, storage);
  if (stored === null || stored.id !== draftId) return;
  saveDraft(orgId, { ...stored, poster: { ...stored.poster, ...patch } }, storage);
}

/**
 * F-004: records the venue the save created in the STORED draft `draftId`,
 * like the poster progress: a save that finishes after the screen is gone
 * must not create the venue a second time.
 */
export function recordVenueCreated(
  orgId: string,
  draftId: string,
  venue: VenueChoice,
  storage: Pick<Storage, "getItem" | "setItem" | "removeItem"> | null = safeStorage(),
): void {
  if (storage === null) return;
  const stored = loadDraft(orgId, storage);
  if (stored === null || stored.id !== draftId) return;
  saveDraft(orgId, reduceDraft(stored, { type: "venueCreated", venue }), storage);
}

/** The action that gives the draft and its dates new keys. */
export function rekeyOf(d: WizardDraft): Extract<DraftAction, { type: "rekey" }> {
  return { type: "rekey", id: makeId(), refs: d.dates.map(() => makeId()) };
}

/** Folds a step of the save into the STORED draft `draftId`, so that a closed tab does not lose it. */
export function recordSaveStep(
  orgId: string,
  draftId: string,
  action: DraftAction,
  storage: Pick<Storage, "getItem" | "setItem" | "removeItem"> | null = safeStorage(),
): void {
  if (storage === null) return;
  const stored = loadDraft(orgId, storage);
  if (stored === null || stored.id !== draftId) return;
  saveDraft(orgId, reduceDraft(stored, action), storage);
}

export function clearDraft(orgId: string, storage: Pick<Storage, "removeItem"> | null = safeStorage()): void {
  if (storage === null) return;
  try {
    storage.removeItem(draftStorageKey(orgId));
  } catch {
    // Nothing to do.
  }
}

/**
 * Removes the stored draft only when it is the draft that was saved. A newer
 * draft of another tab (another id) is somebody else's work and stays.
 */
export function clearDraftIfSaved(
  orgId: string,
  savedId: string,
  storage: Pick<Storage, "getItem" | "removeItem"> | null = safeStorage(),
): boolean {
  if (storage === null) return false;
  const stored = loadDraft(orgId, storage);
  if (stored === null || stored.id !== savedId) return false;
  clearDraft(orgId, storage);
  return true;
}

function safeStorage(): Storage | null {
  try {
    return typeof localStorage === "undefined" ? null : localStorage;
  } catch {
    return null;
  }
}

function str(v: unknown): string | null {
  return typeof v === "string" ? v : null;
}

/** Checks the shape of a stored value field by field; null when anything is off. */
export function parseDraft(raw: unknown): WizardDraft | null {
  if (raw === null || typeof raw !== "object") return null;
  const o = raw as Record<string, unknown>;
  if (typeof o.version !== "number" || o.version < OLDEST_READABLE_DRAFT_VERSION || o.version > DRAFT_VERSION) return null;
  const id = str(o.id);
  const updatedAt = str(o.updatedAt);
  const currency = str(o.currency);
  const source = o.currencySource;
  if (id === null || id === "" || updatedAt === null || currency === null) return null;
  if (source !== "auto" && source !== "typed") return null;
  const e = o.event as Record<string, unknown> | null;
  const v = o.venue as Record<string, unknown> | null;
  if (e === null || typeof e !== "object" || v === null || typeof v !== "object") return null;
  const age = str(e.age);
  if (age === null || (age !== "" && !isAgeRating(age))) return null;
  const name = str(e.name);
  const storedDescription = str(e.description);
  // Before version 5 the description was plain text from a textarea: convert it once (a blank text stays "").
  const description =
    storedDescription !== null && o.version < 5 ? artOfLegacy(storedDescription, "description") : storedDescription;
  const promoterId = str(e.promoterId);
  const promoterName = str(e.promoterName);
  if (name === null || description === null || promoterId === null || promoterName === null) return null;
  const mode = str(v.mode);
  if (mode !== "" && mode !== "existing" && mode !== "new") return null;
  const existingId = str(v.existingId);
  const existingName = str(v.existingName);
  const existingTimezone = str(v.existingTimezone);
  const newName = str(v.newName);
  const countryIso2 = str(v.countryIso2);
  const cityName = str(v.cityName);
  const timezone = str(v.timezone);
  const capacity = str(v.capacity);
  const existingCapacity = v.existingCapacity;
  // Read leniently: a draft stored before this field has none.
  const existingCountry = typeof v.existingCountry === "string" ? v.existingCountry : "";
  if (
    existingId === null ||
    existingName === null ||
    existingTimezone === null ||
    newName === null ||
    countryIso2 === null ||
    cityName === null ||
    timezone === null ||
    capacity === null
  ) {
    return null;
  }
  if (existingCapacity !== null && typeof existingCapacity !== "number") return null;
  const dates = parseDates(o.dates);
  if (dates === null) return null;
  // A version-2 draft has no poster; a newer one must carry two strings.
  let poster = emptyPoster();
  if (o.version >= 3) {
    const p = o.poster as Record<string, unknown> | null | undefined;
    if (p === null || p === undefined || typeof p !== "object") return null;
    const mediaId = str(p.mediaId);
    const eventId = str(p.eventId);
    if (mediaId === null || eventId === null) return null;
    poster = { mediaId, eventId };
  }
  // Version 4 stores the decision. Older drafts get what their ids imply: a draft that already
  // holds a picture (or an event made with one) has chosen a poster; one without is asked once.
  const hasRefs = poster.mediaId !== "" || poster.eventId !== "";
  let posterDecision: PosterDecision = hasRefs ? "poster" : "";
  if (o.version >= 4) {
    if (!isPosterDecision(o.posterDecision)) return null;
    // A stored picture beats a stale "skipped" or "" (the newer fact); "poster" with no picture left
    // (a reload cannot restore the file) asks again instead of claiming one.
    posterDecision = hasRefs ? "poster" : o.posterDecision === "skipped" ? "skipped" : "";
  }
  return {
    version: DRAFT_VERSION,
    id,
    event: { name, description, age, promoterId, promoterName },
    venue: {
      mode,
      existingId,
      existingName,
      existingTimezone,
      existingCapacity,
      existingCountry,
      newName,
      countryIso2,
      cityName,
      timezone,
      capacity,
      address: typeof v.address === "string" ? v.address : "",
    },
    dates,
    seating: parseSeating(o.seating),
    currency,
    currencySource: source,
    poster,
    posterDecision,
    written: parseWritten(o.written, dates),
    updatedAt,
  };
}
