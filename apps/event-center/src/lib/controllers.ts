/**
 * Door controllers (spec 08_architecture/75 sections 1, 4 and 7): the types of the API the generated client does
 * not have yet (exact field names of the spec) and the pure rules of the screens.
 */
import type { components } from "@openapi/index";

export type PairingLink = components["schemas"]["ScannerPairingLink"];
export type PassSessionInput = components["schemas"]["ScannerPassSessionInput"];

export type ControllerKind = "standard" | "standing" | "demo";

/** A pass as GET/PATCH .../scanner/passes/{pass_id} answers it, with the spec 75 field. */
export type ScannerPass = Omit<components["schemas"]["ScannerPass"], "kind"> & {
  kind: string;
  controller_name?: string | null;
};

export interface Controller {
  pass_id: string;
  name: string;
  kind: ControllerKind | string;
  state: string;
  valid_until: string | null;
  all_tiers: boolean;
  phones_connected: number;
  max_devices: number;
  last_seen_at: string | null;
  created_at: string;
}

export interface OverviewSession {
  session_id: string;
  event_id: string;
  event_name: string;
  start_at: string;
  timezone: string | null;
  venue_name: string | null;
  doors_open_at: string | null;
  tickets_total: number;
  phones_connected: number;
  controllers: Controller[];
}

export interface ScannerOverview {
  sessions: OverviewSession[];
  standing: Controller[];
}

export interface PassCreateBody {
  kind: "standard" | "standing";
  controller_name: string;
  sessions?: PassSessionInput[];
  valid_from?: string;
  valid_until?: string;
}

export interface PassPatchBody {
  valid_until?: string | null;
  sessions?: PassSessionInput[];
  show_guest_names?: boolean;
}

export const CONTROLLER_NAME_MAX = 80;
/** A door should have a second phone in case the first one fails. */
export const PHONES_ADVISED = 2;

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

// ─── datetime-local of the device ─────────────────────────────────────────────

export function toLocalInput(iso: string | null): string {
  if (iso === null) return "";
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return "";
  const p = (n: number) => String(n).padStart(2, "0");
  return `${d.getFullYear()}-${p(d.getMonth() + 1)}-${p(d.getDate())}T${p(d.getHours())}:${p(d.getMinutes())}`;
}

export function fromLocalInput(value: string): string | null {
  if (value === "") return null;
  const d = new Date(value);
  return Number.isNaN(d.getTime()) ? null : d.toISOString();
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
