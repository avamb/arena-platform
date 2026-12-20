/**
 * Counter promos of the shop (spec 74): the form of a promo, the status
 * moves, the low-stock warning and how a partner's file reaches the server.
 * The server normalizes the codes (source of truth); nothing here repeats it.
 */
import type { ShopCounterPromo, ShopCounterPromoCreate, ShopCounterPromoPatch } from "@/lib/api/types";
import { saleWall } from "@/lib/shopSales";
import { wallToInstant } from "@/lib/saleTimes";

export const MAX_CONDITIONS = 1000;
export const MAX_NAME = 200;
export const MAX_URL = 500;
/** The largest upload the API takes. */
export const MAX_UPLOAD_BYTES = 1024 * 1024;

export interface CounterPromoDraft {
  name: string;
  partner: string;
  /** The partner's site, "" for none. */
  partnerUrl: string;
  conditions: string;
  /** "YYYY-MM-DDTHH:MM" on the shop's wall clock, "" for none. */
  from: string;
  until: string;
  excluded: string[];
}

export const emptyCounterDraft = (): CounterPromoDraft => ({ name: "", partner: "", partnerUrl: "", conditions: "", from: "", until: "", excluded: [] });

export const counterDraftOf = (p: ShopCounterPromo, zone: string): CounterPromoDraft => ({
  name: p.name,
  partner: p.partner_name,
  partnerUrl: p.partner_url ?? "",
  conditions: p.conditions_text,
  from: saleWall(p.valid_from, zone),
  until: saleWall(p.valid_until, zone),
  excluded: [...p.excluded_batch_ids],
});

export type CounterProblem = "nameError" | "partnerError" | "partnerUrlError" | "conditionsError" | "dateError";

/** Only a first check (the server decides): empty, or an http(s):// link of at most 500 characters. */
export function validPartnerUrl(value: string): boolean {
  const url = value.trim();
  return url === "" || (/^https?:\/\/\S+$/i.test(url) && url.length <= MAX_URL);
}

function instant(value: string, zone: string): string | null | undefined {
  if (value === "") return undefined;
  const [day, time] = value.split("T");
  return day && time ? wallToInstant(day, time, zone) : null;
}

type Built<T> = { body: T; problem?: undefined } | { body?: undefined; problem: CounterProblem };

function check(draft: CounterPromoDraft, zone: string): { problem: CounterProblem } | { from?: string; until?: string } {
  const name = draft.name.trim();
  const partner = draft.partner.trim();
  if (!name || name.length > MAX_NAME) return { problem: "nameError" };
  if (!partner || partner.length > MAX_NAME) return { problem: "partnerError" };
  if (!validPartnerUrl(draft.partnerUrl)) return { problem: "partnerUrlError" };
  if (draft.conditions.length > MAX_CONDITIONS) return { problem: "conditionsError" };
  const from = instant(draft.from, zone);
  const until = instant(draft.until, zone);
  if (from === null || until === null) return { problem: "dateError" };
  if (from !== undefined && until !== undefined && Date.parse(until) <= Date.parse(from)) return { problem: "dateError" };
  return { from, until };
}

/** The request of a new promo (a draft on the server), or the first problem. */
export function counterCreateRequest(draft: CounterPromoDraft, zone: string): Built<ShopCounterPromoCreate> {
  const checked = check(draft, zone);
  if ("problem" in checked) return { problem: checked.problem };
  const body: ShopCounterPromoCreate = { name: draft.name.trim(), partner_name: draft.partner.trim(), conditions_text: draft.conditions.trim() };
  if (draft.partnerUrl.trim()) body.partner_url = draft.partnerUrl.trim();
  if (checked.from !== undefined) body.valid_from = checked.from;
  if (checked.until !== undefined) body.valid_until = checked.until;
  if (draft.excluded.length > 0) body.excluded_batch_ids = draft.excluded;
  return { body };
}

/** The change of an existing promo: an emptied date is sent as null (clears it). */
export function counterPatchRequest(draft: CounterPromoDraft, zone: string): Built<ShopCounterPromoPatch> {
  const checked = check(draft, zone);
  if ("problem" in checked) return { problem: checked.problem };
  return {
    body: {
      name: draft.name.trim(),
      partner_name: draft.partner.trim(),
      partner_url: draft.partnerUrl.trim() || null,
      conditions_text: draft.conditions.trim(),
      valid_from: checked.from ?? null,
      valid_until: checked.until ?? null,
      excluded_batch_ids: draft.excluded,
    },
  };
}

export type CounterEffective = "draft" | "active" | "scheduled" | "expired" | "paused" | "ended";
export const COUNTER_TONES = { draft: "neutral", active: "ok", scheduled: "wait", expired: "neutral", paused: "wait", ended: "neutral" } as const;

export function counterEffective(p: ShopCounterPromo): CounterEffective {
  return p.effective_status in COUNTER_TONES ? (p.effective_status as CounterEffective) : "ended";
}

/** The status moves a person may make from the stored status. */
export function counterMoves(p: ShopCounterPromo): Array<"active" | "paused" | "ended"> {
  switch (p.status) {
    case "draft": return ["active", "ended"];
    case "active": return ["paused", "ended"];
    case "paused": return ["active", "ended"];
    default: return [];
  }
}

/** A promo that is not ended can still change; an ended one is final. */
export const counterEditable = (p: ShopCounterPromo): boolean => p.status !== "ended";

/** Ten percent of the uploaded codes or fewer are free (spec 74 section 8). */
export function counterLowStock(p: ShopCounterPromo): boolean {
  return p.code_count > 0 && p.free_count * 10 <= p.code_count;
}

/** A promo that is on (or about to be) with nothing to give out. */
export const counterNoCodes = (p: ShopCounterPromo): boolean => p.code_count === 0 && (p.status === "active" || p.status === "draft");

/** The bytes of a file as base64, in pieces so a big file does not overflow the call stack. */
export function bytesToBase64(bytes: Uint8Array): string {
  let binary = "";
  const piece = 0x8000;
  for (let i = 0; i < bytes.length; i += piece) binary += String.fromCharCode(...bytes.subarray(i, i + piece));
  return btoa(binary);
}

export type CodesSource = { kind: "text"; text: string } | { kind: "file"; name: string; base64: string; bytes: number };

export type CodesProblem = "empty" | "tooBig";

/** The body of a preview or a save, or the problem to show before any call. */
export function codesRequest(source: CodesSource | null): { body: { text: string } | { file_base64: string }; problem?: undefined } | { body?: undefined; problem: CodesProblem } {
  if (source === null) return { problem: "empty" };
  if (source.kind === "file") {
    if (source.bytes === 0) return { problem: "empty" };
    if (source.bytes > MAX_UPLOAD_BYTES) return { problem: "tooBig" };
    return { body: { file_base64: source.base64 } };
  }
  if (source.text.trim() === "") return { problem: "empty" };
  if (new TextEncoder().encode(source.text).length > MAX_UPLOAD_BYTES) return { problem: "tooBig" };
  return { body: { text: source.text } };
}
