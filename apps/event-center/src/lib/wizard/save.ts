/**
 * Saving the wizard draft (task 6-1c, finding F-004 of the acceptance run
 * 2026-11-09): the venue first, when the draft describes a new one, then the
 * dates, one `POST /v1/organizations/{org}/imports/event-bundle` (no
 * `dry_run`) per date, in order — exactly what the Telegram bot does.
 *
 * What the server guarantees, and this file relies on (himports/import_arena.go):
 *  - `publish: false` makes a DRAFT event and DRAFT sessions: nothing is on
 *    sale, nothing is published into a channel;
 *  - an event may be published between two attempts of one save. A date added to
 *    a published event WITHOUT `publish` goes on sale with it, and one added
 *    with `false` stays a draft there. So the save reads the event's status
 *    before it adds a date (`SaveDeps.eventStatus`), and when that is not what
 *    the person was shown it sends nothing (`statusChanged`);
 *  - what became of the dates is read after the save (`SaveDeps.sessionStatuses`);
 *  - `externalRef` is the idempotency key. A repeat call with the same key
 *    EDITS the session it created (200, `created: false`) and never makes a
 *    second one, so a retry after an unknown result is safe as long as it
 *    carries the draft's own keys (`web:<org>:<draft id>:<date ref>`,
 *    `buildBundle`). The key belongs to the date, not to its place in the form;
 *  - the keys of a deleted event answer with an error, so the draft gets new
 *    ones and the save makes a new event (`SaveHooks.onRekey`);
 *  - `action.arenaEventId` adds a date to the event the first date created.
 *
 * The new venue is created ONCE: the save reports it (`onVenue`) and the
 * screen stores it in the draft as the chosen venue, so a retry never makes a
 * second one. A venue of the same name already in the organization is reused
 * (the server refuses a duplicate name with 409 `venue.duplicate`).
 */
import { ApiError } from "@/lib/api/http";
import type { CreateVenueRequest, ImportBil24SessionResponse } from "@/lib/api/types";
import { buildBundle, type EventBundle } from "@/lib/wizard/bundle";
import type { CheckWarning } from "@/lib/wizard/validation";
import { parseCapacity, reduceDraft, rekeyOf, writtenState, type DraftAction, type VenueChoice, type WizardDraft } from "@/lib/wizard/draft";

/** Where a failed save stopped: the venue, or the date with this index. */
export interface SaveProgress {
  step: "venue" | "date";
  /** The date that failed (0-based); -1 when the venue failed. */
  dateIndex: number;
  /** How many dates are already on the platform (as drafts). */
  savedDates: number;
  /** The event the first date created; "" when none is created yet. */
  eventId: string;
}

/** What became of one date of a save. */
export interface SavedDate {
  sessionId: string;
  /**
   * How the date stands in a PUBLISHED event, read after the save. Null when the event is not published, or when the
   * read did not work: nothing is said then.
   */
  state: "onSale" | "leftDraft" | null;
  /** What the server said about the date it wrote. */
  warnings: CheckWarning[];
}

export type SaveOutcome =
  /** `dates` has one entry per date of the draft, in its order. */
  | { kind: "saved"; eventId: string; sessionId: string; sessionIds: string[]; created: boolean; dates: SavedDate[] }
  /** The server looked at the request and said no (400, 409, 422): fix and send again. */
  | { kind: "rejected"; status: number; code: string; message: string; requestId?: string; progress?: SaveProgress }
  /** 401/403: the person may not write here. */
  | { kind: "denied"; status: number; code: string; progress?: SaveProgress }
  /** The event's status is not the one the person was shown: the dates that are left were not sent. */
  | { kind: "statusChanged"; status: string; progress?: SaveProgress }
  /** No answer, a 5xx or an unreadable answer: the write MAY have happened. Retry with the same keys, never start a new draft. */
  | { kind: "unknown"; status: number; code: string; progress?: SaveProgress };

export type SaveFailure = Exclude<SaveOutcome, { kind: "saved" }>;

export function classifySaveError(err: unknown): SaveFailure {
  if (err instanceof ApiError) {
    const { status, code, message, requestId } = err;
    if (status === 401 || status === 403) return { kind: "denied", status, code };
    if (status >= 400 && status < 500 && status !== 408 && status !== 429) {
      return { kind: "rejected", status, code, message, requestId };
    }
    return { kind: "unknown", status, code };
  }
  return { kind: "unknown", status: 0, code: "network.failure" };
}

export type PostBundle = (bundle: EventBundle) => Promise<ImportBil24SessionResponse>;

/** The reads and writes a new venue needs (`venue.read`, `city.create`, `venue.create`). */
export interface VenueApi {
  /** The organization's active venues. */
  listVenues(orgId: string): Promise<VenueChoice[]>;
  /** The platform id of a country by its ISO code, or null when the platform does not know it. */
  countryId(iso2: string): Promise<string | null>;
  /** Finds or creates the city by name (the route is idempotent by name); answers its id. */
  createCity(orgId: string, countryId: string, name: string): Promise<string>;
  createVenue(orgId: string, body: CreateVenueRequest): Promise<VenueChoice>;
}

export interface SaveDeps {
  post: PostBundle;
  venues?: VenueApi;
  /** The status of an event of the organization, read from the server, never from a cache. */
  eventStatus?: (eventId: string) => Promise<string>;
  /** The statuses of the event's sessions by session id, read from the server. */
  sessionStatuses?: (eventId: string) => Promise<ReadonlyMap<string, string>>;
}

export interface SaveHooks {
  /** Called once the new venue exists, BEFORE the first date is sent. */
  onVenue?: (venue: VenueChoice) => void;
  /** Called at each step of a date, before the next one: it is sent, refused or written. */
  onStep?: (action: Extract<DraftAction, { type: "dateSent" | "dateRefused" | "dateWritten" }>) => void;
  /** The event of the draft is deleted: the draft goes on with these new keys. Called BEFORE anything of it is sent under them. */
  onRekey?: (action: Extract<DraftAction, { type: "rekey" }>) => void;
  /** The person was told that the event is published and the new dates go on sale at once. */
  shownPublished?: boolean;
}

export interface Saver {
  /**
   * Sends the draft. While a save is in flight every further call returns
   * THAT save's promise: a double click cannot make a second POST.
   */
  save(draft: WizardDraft, orgId: string, hooks?: SaveHooks): Promise<SaveOutcome>;
  inFlight(): boolean;
}

const sameName = (a: string, b: string) => a.trim().toLowerCase() === b.trim().toLowerCase();

function withProgress(f: SaveFailure, progress: SaveProgress): SaveFailure {
  return { ...f, progress };
}

/** The body of the new venue, as the bot sends it (`ArenaClient.CreateVenue`). */
export function newVenueBody(draft: WizardDraft, city: string | CityByName): CreateVenueRequest {
  const v = draft.venue;
  const body: CreateVenueRequest = {
    name: v.newName.trim(),
    // The city is EITHER an id (`city_id`) OR a name in a country (`country_iso2` + `city_name`), never both.
    ...(typeof city === "string" ? { city_id: city } : { country_iso2: city.countryIso2, city_name: city.cityName }),
    country: v.countryIso2.toUpperCase(),
    timezone: v.timezone.trim(),
    status: "active",
  };
  const address = v.address.trim();
  if (address !== "") body.address_line1 = address;
  const capacity = parseCapacity(v.capacity);
  if (capacity !== null && capacity > 0) body.capacity_default = capacity;
  return body;
}

/** A city named inside a country: the venue create makes (or finds) it in its own transaction. */
export interface CityByName {
  countryIso2: string;
  cityName: string;
}

/**
 * The ONE place that decides the city of a new venue. A country of the
 * reference has a platform id: the city is found or made under it (an id is
 * answered). A country outside the reference is made ONLY by the venue create
 * (`POST .../cities` answers 409 `city.country_not_in_reference` for it), so
 * the city call is skipped and the name travels with the venue.
 */
export async function ensureCity(api: VenueApi, orgId: string, iso2: string, name: string): Promise<string | CityByName> {
  const countryId = await api.countryId(iso2);
  if (countryId !== null) return api.createCity(orgId, countryId, name);
  return { countryIso2: iso2.trim().toUpperCase(), cityName: name };
}

/**
 * Makes sure the draft names an existing venue: reuses one of the same name,
 * else creates the city and the venue. Answers the draft that names it.
 */
async function ensureVenue(
  draft: WizardDraft,
  orgId: string,
  api: VenueApi,
  hooks: SaveHooks | undefined,
): Promise<{ draft: WizardDraft } | { failure: SaveFailure }> {
  const v = draft.venue;
  if (v.mode !== "new") return { draft };
  const fail = (f: SaveFailure) => ({ failure: withProgress(f, { step: "venue", dateIndex: -1, savedDates: 0, eventId: "" }) });
  const adopt = (venue: VenueChoice) => {
    hooks?.onVenue?.(venue);
    return { draft: reduceDraft(draft, { type: "venueCreated", venue }) };
  };
  try {
    const own = (await api.listVenues(orgId)).find((x) => sameName(x.name, v.newName));
    if (own !== undefined) return adopt(own);
    const city = await ensureCity(api, orgId, v.countryIso2, v.cityName.trim());
    try {
      return adopt(await api.createVenue(orgId, newVenueBody(draft, city)));
    } catch (err) {
      // Another tab (or an earlier lost answer) made it meanwhile: use that one.
      if (err instanceof ApiError && err.status === 409) {
        const again = (await api.listVenues(orgId)).find((x) => sameName(x.name, v.newName));
        if (again !== undefined) return adopt(again);
      }
      throw err;
    }
  } catch (err) {
    return fail(classifySaveError(err));
  }
}

/** The answer to a key whose session, or the event of it, is deleted. */
export const SESSION_DELETED = "import.session_deleted";

/** The status of an event that is not there any more: the save then makes a new one. */
export const EVENT_GONE = "gone";

/**
 * `read` for one event, with a deleted event as a status of its own. Only `event.not_found` says that: the list was
 * read and the event is not in it (`fetchEventStatus`). Any other 404 is an answer of something on the way.
 */
export async function statusOrGone(read: () => Promise<string>): Promise<string> {
  try {
    return await read();
  } catch (err) {
    if (err instanceof ApiError && err.status === 404 && err.code === "event.not_found") return EVENT_GONE;
    throw err;
  }
}

/** A status that could not be read refuses nothing: only a missing right is told apart. */
function unreadStatus(err: unknown): SaveFailure {
  const f = classifySaveError(err);
  return f.kind === "rejected" ? { kind: "unknown", status: f.status, code: f.code } : f;
}

/** How the written dates stand now; all null when that could not be read. */
async function statesOf(deps: SaveDeps, eventId: string, sessionIds: readonly string[]): Promise<SavedDate["state"][]> {
  const silent = sessionIds.map(() => null);
  if (deps.eventStatus === undefined || deps.sessionStatuses === undefined) return silent;
  try {
    const [event, sessions] = await Promise.all([deps.eventStatus(eventId), deps.sessionStatuses(eventId)]);
    if (event !== "published") return silent;
    return sessionIds.map((id) => {
      const status = sessions.get(id);
      return status === "scheduled" ? "onSale" : status === "draft" ? "leftDraft" : null;
    });
  } catch {
    return silent;
  }
}

export function createSaver(deps: PostBundle | SaveDeps): Saver {
  const all: SaveDeps = typeof deps === "function" ? { post: deps } : deps;
  const { post, venues, eventStatus } = all;
  let current: Promise<SaveOutcome> | null = null;
  return {
    inFlight: () => current !== null,
    save(draft, orgId, hooks) {
      if (current !== null) return current;
      const run = async (): Promise<SaveOutcome> => {
        if (draft.dates.length === 0) return { kind: "rejected", status: 0, code: "wizard.no_dates", message: "" };
        let d = draft;
        if (d.venue.mode === "new") {
          if (venues === undefined) return { kind: "rejected", status: 0, code: "wizard.not_supported", message: "" };
          const got = await ensureVenue(d, orgId, venues, hooks);
          if ("failure" in got) return got.failure;
          d = got.draft;
        }
        // An earlier press may have written the event and its first dates already.
        let eventId = d.written.eventId;
        const shownPublished = hooks?.shownPublished === true;
        const sessionIds: string[] = [];
        const warnings: CheckWarning[][] = [];
        let created = false;
        // True while nothing was sent since the status was read.
        let fresh = false;
        if (eventId !== "" && eventStatus !== undefined) {
          const known = eventId;
          const at: SaveProgress = { step: "date", dateIndex: Math.max(d.dates.findIndex((e) => writtenState(draft, e.ref) !== "yes"), 0), savedDates: d.written.refs.length, eventId };
          try {
            const status = await statusOrGone(() => eventStatus(known));
            if ((status === "published") !== shownPublished) return { kind: "statusChanged", status, progress: at };
            if (status === EVENT_GONE) {
              eventId = "";
              const keys = rekeyOf(d);
              hooks?.onRekey?.(keys);
              d = reduceDraft(d, keys);
            }
            fresh = true;
          } catch (err) {
            return withProgress(unreadStatus(err), at);
          }
        }
        for (let i = 0; i < d.dates.length; i++) {
          const ref = d.dates[i].ref;
          const known = writtenState(d, ref);
          let sent = false;
          const progress = (): SaveProgress => ({ step: "date", dateIndex: i, savedDates: sessionIds.length, eventId });
          try {
            // A date that is not written yet joins the event as it is now.
            if (eventId !== "" && known !== "yes" && !fresh && eventStatus !== undefined) {
              const status = await eventStatus(eventId);
              if ((status === "published") !== shownPublished) return { kind: "statusChanged", status, progress: progress() };
            }
            fresh = false;
            sent = true;
            hooks?.onStep?.({ type: "dateSent", ref });
            const res = await post(buildBundle(d, { orgId, eventId: eventId === "" ? undefined : eventId, eventPublished: shownPublished }, i));
            if (typeof res?.event_id !== "string" || typeof res?.session_id !== "string") {
              return { kind: "unknown", status: 200, code: "http.unreadable_answer", progress: progress() };
            }
            if (eventId !== "" && res.event_id !== eventId) {
              return { kind: "unknown", status: 200, code: "http.unexpected_event", progress: progress() };
            }
            eventId = res.event_id;
            sessionIds.push(res.session_id);
            warnings.push(Array.isArray(res.warnings) ? res.warnings.map((w) => ({ code: w.code, message: w.message })) : []);
            hooks?.onStep?.({ type: "dateWritten", eventId, ref });
            if (i === 0) created = res.created !== false;
          } catch (err) {
            const failure = sent ? classifySaveError(err) : unreadStatus(err);
            if (sent && eventId === "" && failure.kind === "rejected" && failure.code === SESSION_DELETED) {
              // The key belongs to an event that an earlier press made and somebody deleted: the draft is a new event again.
              hooks?.onRekey?.(rekeyOf(d));
              return withProgress({ ...failure, code: "wizard.event_deleted" }, progress());
            }
            // A refusal says nothing of an earlier attempt whose answer was lost.
            if (sent && known === "no" && failure.kind !== "unknown") hooks?.onStep?.({ type: "dateRefused", ref });
            return withProgress(failure, progress());
          }
        }
        const states = await statesOf(all, eventId, sessionIds);
        const dates = sessionIds.map((sessionId, i): SavedDate => ({ sessionId, state: states[i], warnings: warnings[i] }));
        return { kind: "saved", eventId, sessionId: sessionIds[0], sessionIds, created, dates };
      };
      current = run().finally(() => {
        current = null;
      });
      return current;
    },
  };
}

export type SaveBlocker = "venueCreate";

/**
 * What stops a draft that is otherwise correct: a new venue needs
 * `venue.create` (and `city.create`, granted with it). Owners and managers
 * hold both; the screen offers "A new venue" only to them, so this guards a
 * draft restored by another role.
 */
export function saveBlockers(draft: WizardDraft, canCreateVenue: boolean): SaveBlocker[] {
  return draft.venue.mode === "new" && !canCreateVenue ? ["venueCreate"] : [];
}
