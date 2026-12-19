/**
 * One-time promo codes for goods (shop promo batches): the form of a new
 * batch and how a batch's validity reads. The server checks everything again.
 */
import type { ShopPromoBatchCreate } from "@/lib/api/types";
import { wallToInstant } from "@/lib/saleTimes";
import { parseMoney } from "@/lib/shop";

/** The largest batch the API accepts. */
export const MAX_PROMO_CODES = 5000;

export interface PromoDraft {
  name: string;
  percent: string;
  count: string;
  /** "YYYY-MM-DDTHH:MM" on the shop's wall clock, "" for at once. */
  from: string;
  /** "YYYY-MM-DDTHH:MM" on the shop's wall clock, "" for no end. */
  until: string;
  /** Generate the codes here or take the partner's own list. */
  mode: PromoMode;
  /** The partner's codes as typed or read from a file, one per line. */
  codesText: string;
  /** Loss guard in the shop currency's major units, "" for none. */
  minOrder: string;
}

export type PromoMode = "generate" | "upload";

export type PromoProblem =
  | "nameError" | "percentError" | "countError" | "dateError" | "codesEmptyError" | "codesLimitError" | "minOrderError";

export const emptyPromoDraft = (): PromoDraft => ({
  name: "", percent: "10", count: "100", from: "", until: "", mode: "generate", codesText: "", minOrder: "",
});

export interface RejectedPromoCode {
  code: string;
  reason: "format" | "duplicate";
}

export interface ParsedPromoCodes {
  accepted: string[];
  rejected: RejectedPromoCode[];
  /** More accepted codes than a batch may hold. */
  overLimit: boolean;
}

const CODE_FORMAT = /^[A-Z0-9]{8,32}$/;

/**
 * The partner's list, one code per line (a CSV or text file, or a pasted
 * list). Entries are split by a line break, ";" or ","; spaces and dashes are
 * removed and letters raised, as the server stores them. The server checks
 * everything again.
 */
export function parsePromoCodes(text: string): ParsedPromoCodes {
  const accepted: string[] = [];
  const rejected: RejectedPromoCode[] = [];
  const seen = new Set<string>();
  for (const raw of text.replace(/^\uFEFF/, "").split(/[\r\n;,]+/)) {
    const entry = raw.replace(/\uFEFF/g, "").trim();
    if (entry === "") continue;
    const code = entry.replace(/[\s-]+/g, "").toUpperCase();
    if (!CODE_FORMAT.test(code)) rejected.push({ code: entry.slice(0, 64), reason: "format" });
    else if (seen.has(code)) rejected.push({ code, reason: "duplicate" });
    else {
      seen.add(code);
      accepted.push(code);
    }
  }
  return { accepted, rejected, overLimit: accepted.length > MAX_PROMO_CODES };
}

function instant(value: string, zone: string): string | null | undefined {
  if (value === "") return undefined;
  const [day, time] = value.split("T");
  return day && time ? wallToInstant(day, time, zone) : null;
}

/** The request of a draft, or the first problem to show. */
export function promoBatchRequest(
  draft: PromoDraft,
  zone: string,
  now: number,
  currency: string,
): { body: ShopPromoBatchCreate; problem?: undefined } | { body?: undefined; problem: PromoProblem } {
  const name = draft.name.trim();
  if (!name || name.length > 200) return { problem: "nameError" };
  const percent = Number(draft.percent);
  if (!/^\d+$/.test(draft.percent.trim()) || percent < 1 || percent > 100) return { problem: "percentError" };
  const upload = draft.mode === "upload";
  const parsed = upload ? parsePromoCodes(draft.codesText) : null;
  const count = parsed ? parsed.accepted.length : Number(draft.count);
  if (parsed) {
    if (parsed.overLimit) return { problem: "codesLimitError" };
    if (count === 0) return { problem: "codesEmptyError" };
  } else if (!/^\d+$/.test(draft.count.trim()) || count < 1 || count > MAX_PROMO_CODES) return { problem: "countError" };
  const minText = draft.minOrder.trim();
  const minOrder = minText === "" ? null : parseMoney(minText, currency);
  if (minText !== "" && minOrder === null) return { problem: "minOrderError" };
  const from = instant(draft.from, zone);
  const until = instant(draft.until, zone);
  if (from === null || until === null) return { problem: "dateError" };
  if (until !== undefined && (Date.parse(until) <= now || (from !== undefined && Date.parse(until) <= Date.parse(from)))) {
    return { problem: "dateError" };
  }
  const body: ShopPromoBatchCreate = { name, discount_pct: percent, count };
  if (parsed) body.codes = parsed.accepted;
  if (minOrder !== null && minOrder > 0) body.min_order_after_discount_minor = minOrder;
  if (from !== undefined) body.valid_from = from;
  if (until !== undefined) body.valid_until = until;
  return { body };
}
