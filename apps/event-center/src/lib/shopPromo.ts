/**
 * One-time promo codes for goods (shop promo batches): the form of a new
 * batch and how a batch's validity reads. The server checks everything again.
 */
import type { ShopPromoBatchCreate } from "@/lib/api/types";
import { wallToInstant } from "@/lib/saleTimes";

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
}

export type PromoProblem = "nameError" | "percentError" | "countError" | "dateError";

export const emptyPromoDraft = (): PromoDraft => ({ name: "", percent: "10", count: "100", from: "", until: "" });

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
): { body: ShopPromoBatchCreate; problem?: undefined } | { body?: undefined; problem: PromoProblem } {
  const name = draft.name.trim();
  if (!name || name.length > 200) return { problem: "nameError" };
  const percent = Number(draft.percent);
  if (!/^\d+$/.test(draft.percent.trim()) || percent < 1 || percent > 100) return { problem: "percentError" };
  const count = Number(draft.count);
  if (!/^\d+$/.test(draft.count.trim()) || count < 1 || count > MAX_PROMO_CODES) return { problem: "countError" };
  const from = instant(draft.from, zone);
  const until = instant(draft.until, zone);
  if (from === null || until === null) return { problem: "dateError" };
  if (until !== undefined && (Date.parse(until) <= now || (from !== undefined && Date.parse(until) <= Date.parse(from)))) {
    return { problem: "dateError" };
  }
  const body: ShopPromoBatchCreate = { name, discount_pct: percent, count };
  if (from !== undefined) body.valid_from = from;
  if (until !== undefined) body.valid_until = until;
  return { body };
}
