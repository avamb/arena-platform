/**
 * Door controllers (spec 08_architecture/75 sections 1, 4 and 7): the names of the generated API types and the
 * pure rules of the screens.
 */
import type { components } from "@openapi/index";
import { instantToWall, wallToInstant } from "@/lib/saleTimes";

type Schemas = components["schemas"];

export type PairingLink = Schemas["ScannerPairingLink"];
export type PassSessionInput = Schemas["ScannerPassSessionInput"];
export type ScannerPass = Schemas["ScannerPass"];
export type Controller = Schemas["ScannerController"];
export type OverviewSession = Schemas["ScannerOverviewSession"];
export type ScannerOverview = Schemas["ScannerOverview"];
export type PassCreateBody = Schemas["ScannerPassCreateRequest"];
export type PassPatchBody = Schemas["ScannerPassPatchRequest"];
export type PassEmailBody = Schemas["ScannerPassEmailRequest"];

export const CONTROLLER_NAME_MAX = 80;
/** A door should have a second phone in case the first one fails. */
export const PHONES_ADVISED = 2;
/** Long lists open with the nearest dates; "Show more" adds a page. */
export const DATES_FIRST = 5;
export const DATES_MORE = 10;

// ─── The term of a permanent controller ───────────────────────────────────────

export type TermChoice = "month" | "quarter" | "year" | "date" | "none";
export const TERM_CHOICES: readonly TermChoice[] = ["month", "quarter", "year", "date", "none"];

function addMonthsClamped(from: Date, months: number): Date {
  const day = from.getDate();
  const out = new Date(from);
  out.setDate(1);
  out.setMonth(out.getMonth() + months);
  const last = new Date(out.getFullYear(), out.getMonth() + 1, 0).getDate();
  out.setDate(Math.min(day, last));
  return out;
}

/**
 * The end of a term: `null` for "no end date", `undefined` when the chosen date is missing or is not in the
 * future. An own date lasts until the end of that day on this device.
 */
export function termEnd(choice: TermChoice, ownDate: string, now: Date = new Date()): string | null | undefined {
  if (choice === "none") return null;
  if (choice === "month") return addMonthsClamped(now, 1).toISOString();
  if (choice === "quarter") return addMonthsClamped(now, 3).toISOString();
  if (choice === "year") return addMonthsClamped(now, 12).toISOString();
  if (!/^\d{4}-\d{2}-\d{2}$/.test(ownDate)) return undefined;
  const end = new Date(`${ownDate}T23:59:00`);
  if (Number.isNaN(end.getTime()) || end.getTime() <= now.getTime()) return undefined;
  return end.toISOString();
}

export function createStanding(name: string, end: string | null, now: Date = new Date()): PassCreateBody {
  const body: PassCreateBody = { kind: "standing", controller_name: name };
  // The API takes both ends of a window or neither.
  if (end !== null) return { ...body, valid_from: now.toISOString(), valid_until: end };
  return body;
}

export function createForSession(name: string, sessionId: string): PassCreateBody {
  return { kind: "standard", controller_name: name, sessions: [{ session_id: sessionId }] };
}

// ─── The expiry of a one-off controller ───────────────────────────────────────

/** The instant as the value of a datetime-local field on the wall clock of `timeZone`; "" when there is none. */
export function toWallInput(iso: string | null, timeZone: string): string {
  const wall = iso === null ? null : instantToWall(iso, timeZone);
  return wall === null ? "" : `${wall.day}T${wall.time}`;
}

export function fromWallInput(value: string, timeZone: string): string | null {
  const [day, time] = value.split("T");
  return time === undefined ? null : wallToInstant(day, time.slice(0, 5), timeZone);
}

export function plusHours(iso: string, hours: number): string {
  return new Date(Date.parse(iso) + hours * 3_600_000).toISOString();
}

// ─── Sending the link ─────────────────────────────────────────────────────────

/** Telegram appends the address itself, so the text comes without it. */
export function telegramShareUrl(link: string, text: string): string {
  return `https://t.me/share/url?url=${encodeURIComponent(link)}&text=${encodeURIComponent(text)}`;
}

export function whatsappShareUrl(link: string, text: string): string {
  return `https://wa.me/?text=${encodeURIComponent(`${text}\n${link}`)}`;
}

export const isEmail = (value: string): boolean => /^[^\s@]+@[^\s@]+\.[^\s@]+$/.test(value.trim());
