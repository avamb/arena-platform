/** The rules of the subscription screens (spec 73 sections 3 and 9). No React here. */
import { ApiError } from "@/lib/api/http";
import type {
  ShopSubscriptionCharge,
  ShopSubscriptionCycle,
  ShopSubscriptionDetail,
  ShopSubscriptionPlan,
  ShopSubscriptionPlanFields,
  ShopSubscriptionSummary,
} from "@/lib/api/types";
import type { MessageKey } from "@/lib/i18n/en";
import { moneyInput, parseMoney } from "@/lib/shop";
import type { ShopMode } from "@/lib/shopModule";

export const SUBSCRIPTION_STATUSES = ["pending_payment", "active", "past_due", "paused", "cancelled", "ended"] as const;
export const PLAN_CURRENCIES = ["ILS", "USD", "EUR"] as const;

/** A known value becomes its catalog key; an unknown one (a newer server) is shown as it is. */
const KNOWN: Record<string, readonly string[]> = {
  status: SUBSCRIPTION_STATUSES,
  plan: ["draft", "active", "archived"],
  cycle: ["scheduled", "skipped", "charging", "paid", "dunning", "link_open", "unpaid", "blocked", "review", "cancelled"],
  charge: ["prepared", "dispatched", "unknown", "succeeded", "declined", "not_sent", "cancelled_unsent", "late_success", "refunded_before_confirm", "link_creating", "link_open", "link_revoking", "link_closed"],
  block: ["out_of_stock", "module_closed", "shop_disabled", "currency_changed", "over_limit", "no_card", "merchant_config", "country_not_allowed", "age_reconfirm", "invalid_address"],
  attention: ["past_due", "paused", "blocked", "unknown", "review", "refunded_before_confirm", "gift_missing", "age_reconfirm"],
  event: [
    "created", "status_changed", "cycle_created", "cycle_state", "cycle_item_replaced", "skipped", "unskipped", "items_changed", "address_changed",
    "charge_created", "charge_dispatched", "charge_unknown", "charge_failed", "charge_succeeded", "charge_review", "charge_resolved",
    "card_saved", "card_not_saved", "card_invalid", "card_deleted", "old_card_removed", "dunning", "operator_retry", "resumed", "payments_stopped",
    "link_opened", "link_closed", "link_revoke_requested", "links_revoked", "letter_queued", "letter_sent", "code_requested", "ops_alerted",
  ],
  channel: ["buyer_page", "operator_phone", "operator_email", "operator_other", "operator", "system"],
  actor: ["buyer", "operator", "system"],
};

export function valueKey(group: keyof typeof KNOWN, value: string): MessageKey | null {
  return KNOWN[group]!.includes(value) ? (`sub.${group}.${value}` as MessageKey) : null;
}

export function valueText(t: (key: MessageKey) => string, group: keyof typeof KNOWN, value: string): string {
  const key = valueKey(group, value);
  return key === null ? value : t(key);
}

// ─── Errors ──────────────────────────────────────────────────────────────────

const ERROR_KEYS: Record<string, MessageKey> = {
  "shop_subscription.version_conflict": "sub.err.version",
  "shop_subscription.transition_refused": "sub.err.transition",
  "shop_subscription.buyer_must_resume": "sub.err.buyerMustResume",
  "shop_subscription.resubscribe_required": "sub.err.resubscribe",
  "shop_subscription.currency_changed": "sub.err.resubscribe",
  "shop_subscription.reason_required": "sub.err.reason",
  "shop_subscription.cancel_note_required": "sub.err.reason",
  "shop_subscription.invalid_cancel_notice": "sub.err.notice",
  "shop_subscription.slug_taken": "sub.err.slug",
  "shop_subscription.invalid_plan": "sub.err.plan",
  "shop_subscription.plan_not_publishable": "sub.err.publish",
  "shop_subscription.invalid_items": "sub.err.items",
  "shop_subscription.invalid_box_size": "sub.err.items",
  "shop_subscription.price_changed": "sub.err.version",
  "shop_subscription.over_limit": "sub.err.overLimit",
  "shop_subscription.invalid_address": "sub.err.address",
  "shop_subscription.country_not_allowed": "sub.err.country",
  "shop_subscription.skip_not_allowed": "sub.err.skip",
  "shop_subscription.skip_limit": "sub.err.skipLimit",
  "shop_subscription.skip_too_late": "sub.err.skip",
  "shop_subscription.cycle_busy": "sub.err.busy",
  "shop_subscription.cycle_blocked": "sub.err.blocked",
  "shop_subscription.cycle_not_payable": "sub.err.notPayable",
  "shop_subscription.month_not_payable": "sub.err.notPayable",
  "shop_subscription.payment_page_unavailable": "sub.err.payPage",
  "shop_subscription.payment_not_supported": "sub.err.payPage",
  "shop_subscription.retry_not_allowed": "sub.err.retry",
  "shop_subscription.charge_not_in_review": "sub.err.chargeState",
  "shop_subscription.charge_not_markable": "sub.err.notMarkable",
  "shop_subscription.charge_not_refunded_before_confirm": "sub.err.chargeState",
  "shop_subscription.credit_out_of_stock": "sub.err.creditStock",
  "shop_subscription.credit_refused": "sub.err.credit",
  "shop_subscription.credit_not_paid_at_provider": "sub.err.credit",
  "shop_subscription.credit_refunded_at_provider": "sub.err.credit",
  "shop_subscription.credit_read_back_failed": "sub.err.creditLater",
  "shop_subscription.refund_unavailable": "sub.err.refundLater",
  "shop_subscription.not_found": "common.error.notFound",
};

/** The text for a refusal of a subscription route, or null for the general notice. */
export function subscriptionErrorKey(error: unknown): MessageKey | null {
  return error instanceof ApiError ? (ERROR_KEYS[error.code] ?? null) : null;
}

export function isStale(error: unknown): boolean {
  return error instanceof ApiError && (error.code === "shop_subscription.version_conflict" || error.code === "shop_subscription.transition_refused");
}

// ─── Rights ──────────────────────────────────────────────────────────────────

export interface SubscriptionRights {
  /** Changes need shop.manage and a connected module. */
  manage: boolean;
  /** "Refund" and "Count" also need both refund permissions. */
  resolve: boolean;
}

export function subscriptionRights(can: (permission: string) => boolean, mode: ShopMode): SubscriptionRights {
  const manage = mode === "full" && can("shop.manage");
  return { manage, resolve: manage && can("refund.create") && can("refund.approve") };
}

// ─── Actions of a subscription, a month and an attempt ───────────────────────

export function canCancel(s: ShopSubscriptionSummary): boolean {
  return s.status !== "cancelled" && s.status !== "ended";
}
export function canPause(s: ShopSubscriptionSummary): boolean {
  return s.status === "active" || s.status === "past_due";
}
export function canResume(s: ShopSubscriptionSummary): boolean {
  return s.status === "paused" || s.status === "cancelled";
}

export interface CycleActions {
  skip: boolean;
  payLink: boolean;
  retry: boolean;
  replace: boolean;
}

/** What to offer for a month. The server has the last word on each. */
export function cycleActions(cycle: ShopSubscriptionCycle, subscription: ShopSubscriptionSummary): CycleActions {
  const running = subscription.status === "active" || subscription.status === "past_due";
  return {
    skip: cycle.state === "scheduled" || cycle.can_skip,
    payLink: cycle.state === "dunning" || cycle.state === "unpaid" || cycle.state === "link_open",
    retry: running && subscription.payment_mode === "token" && cycle.state === "dunning",
    replace: (cycle.state === "scheduled" || cycle.state === "blocked") && (cycle.items?.length ?? 0) > 0,
  };
}

export interface ChargeActions {
  refund: boolean;
  /** The refund was already asked for: the press repeats it (a refused refund has no other way out). */
  refundAgain: boolean;
  credit: boolean;
  markNotSent: boolean;
  acknowledge: boolean;
}

/** The decision the journal holds for an attempt: "refund", "credit", "refund_acknowledged" or null. */
export function chargeDecision(detail: ShopSubscriptionDetail, chargeId: string): string | null {
  let out: string | null = null;
  for (const e of detail.events) {
    if (e.kind === "charge_resolved" && e.data["charge_id"] === chargeId && typeof e.data["decision"] === "string") out = e.data["decision"] as string;
  }
  return out;
}

export function chargeActions(charge: ShopSubscriptionCharge, decision: string | null): ChargeActions {
  const late = charge.state === "late_success" && decision !== "credit";
  return {
    refund: late,
    refundAgain: late && decision === "refund",
    credit: late && decision !== "refund",
    markNotSent: charge.kind === "token" && (charge.state === "unknown" || charge.state === "dispatched"),
    acknowledge: charge.state === "refunded_before_confirm",
  };
}

export function hasChargeAction(a: ChargeActions): boolean {
  return a.refund || a.credit || a.markNotSent || a.acknowledge;
}

/** The newest version of the box or of the address (the highest first month). */
export function latestVersion<T extends { from_cycle_no: number }>(list: readonly T[]): T | undefined {
  return list.reduce<T | undefined>((best, x) => (best === undefined || x.from_cycle_no > best.from_cycle_no ? x : best), undefined);
}

/** The attempt that paid or took this order, if it is one of this subscription. */
export function subscriptionOwnsOrder(detail: ShopSubscriptionDetail, orderId: string): boolean {
  return detail.charges.some((c) => c.shop_order_id === orderId);
}

// ─── The plan form ───────────────────────────────────────────────────────────

export interface PlanDraft {
  title: string;
  slug: string;
  description: string;
  state: string;
  currency: string;
  timezone: string;
  boxSizes: string;
  chargeHour: string;
  shippingFee: string;
  maxCycle: string;
  countries: string;
  minAge: string;
  gift: string;
  maxSkips: string;
  skipNotice: string;
  retryDays: string;
  linkDays: string;
  tokenKeepDays: string;
  receiptMode: string;
  terms: string;
  variants: string[];
}

export function planDraft(plan: ShopSubscriptionPlan | null, currency: string, timezone: string): PlanDraft {
  const cur = plan?.currency ?? ((PLAN_CURRENCIES as readonly string[]).includes(currency) ? currency : "ILS");
  const num = (v: number | null | undefined, fallback: number) => String(v ?? fallback);
  return {
    title: plan?.title ?? "",
    slug: plan?.slug ?? "",
    description: plan?.description ?? "",
    state: plan?.state ?? "draft",
    currency: cur,
    timezone: plan?.timezone ?? timezone,
    boxSizes: (plan?.box_sizes ?? [3, 6, 12]).join(", "),
    chargeHour: num(plan?.charge_hour_local, 10),
    shippingFee: moneyInput(plan?.shipping_fee_minor ?? 0, cur),
    maxCycle: plan?.max_cycle_minor === undefined ? "" : moneyInput(plan.max_cycle_minor, cur),
    countries: (plan?.ship_countries ?? ["IL"]).join(", "),
    minAge: plan?.min_age === null || plan?.min_age === undefined ? "" : String(plan.min_age),
    gift: plan?.gift_variant_id ?? "",
    maxSkips: num(plan?.max_skips_per_year, 2),
    skipNotice: num(plan?.skip_notice_days, 3),
    retryDays: (plan?.retry_days ?? [2, 4]).join(", "),
    linkDays: num(plan?.link_days, 5),
    tokenKeepDays: num(plan?.token_keep_days, 30),
    receiptMode: plan?.receipt_mode ?? "allpay",
    terms: plan?.terms_text ?? "",
    variants: plan?.items.map((i) => i.variant_id) ?? [],
  };
}

const whole = (text: string, min: number, max: number): number | null => {
  const s = text.trim();
  if (!/^\d{1,6}$/.test(s)) return null;
  const n = Number(s);
  return n >= min && n <= max ? n : null;
};

const numbers = (text: string, min: number, max: number): number[] | null => {
  const parts = text.split(/[\s,;]+/).filter((p) => p !== "");
  const out = parts.map((p) => whole(p, min, max));
  return out.some((n) => n === null) ? null : (out as number[]);
};

export type PlanField = keyof PlanDraft;

/** The body to send, or the first field that is not valid. */
export function planRequest(d: PlanDraft): { body: ShopSubscriptionPlanFields; problem?: undefined } | { body?: undefined; problem: PlanField } {
  const bad = (problem: PlanField) => ({ problem });
  if (d.title.trim() === "") return bad("title");
  if (d.slug.trim() === "" || /[\s/?#]/.test(d.slug.trim())) return bad("slug");
  if (d.timezone.trim() === "") return bad("timezone");
  const boxSizes = numbers(d.boxSizes, 1, 48);
  if (boxSizes === null || boxSizes.length === 0) return bad("boxSizes");
  const chargeHour = whole(d.chargeHour, 8, 19);
  if (chargeHour === null) return bad("chargeHour");
  const shipping = parseMoney(d.shippingFee, d.currency);
  if (shipping === null) return bad("shippingFee");
  const maxCycle = parseMoney(d.maxCycle, d.currency);
  if (maxCycle === null || maxCycle <= 0) return bad("maxCycle");
  const countries = d.countries.split(/[\s,;]+/).filter((c) => c !== "").map((c) => c.toUpperCase());
  if (countries.length === 0 || countries.some((c) => !/^[A-Z]{2}$/.test(c))) return bad("countries");
  const minAge = d.minAge.trim() === "" ? null : whole(d.minAge, 1, 99);
  if (d.minAge.trim() !== "" && minAge === null) return bad("minAge");
  const maxSkips = whole(d.maxSkips, 0, 12);
  if (maxSkips === null) return bad("maxSkips");
  const skipNotice = whole(d.skipNotice, 0, 14);
  if (skipNotice === null) return bad("skipNotice");
  const retryDays = numbers(d.retryDays, 1, 30);
  if (retryDays === null) return bad("retryDays");
  const linkDays = whole(d.linkDays, 1, 7);
  if (linkDays === null) return bad("linkDays");
  const keep = whole(d.tokenKeepDays, 0, 180);
  if (keep === null) return bad("tokenKeepDays");
  return {
    body: {
      title: d.title.trim(),
      slug: d.slug.trim(),
      description: d.description,
      state: d.state,
      currency: d.currency,
      timezone: d.timezone.trim(),
      box_sizes: boxSizes,
      charge_hour_local: chargeHour,
      shipping_fee_minor: shipping,
      max_cycle_minor: maxCycle,
      ship_countries: countries,
      min_age: minAge,
      gift_variant_id: d.gift === "" ? null : d.gift,
      max_skips_per_year: maxSkips,
      skip_notice_days: skipNotice,
      retry_days: retryDays,
      link_days: linkDays,
      token_keep_days: keep,
      receipt_mode: d.receiptMode,
      terms_text: d.terms,
      variant_ids: d.variants,
    },
  };
}

// ─── The box on the subscriber's behalf ──────────────────────────────────────

export function boxCount(qty: Record<string, number>): number {
  return Object.values(qty).reduce((a, b) => a + b, 0);
}

/**
 * The expected monthly amount: a position that stays keeps its price, an added one takes today's price
 * (spec 73 section 3.2). Only a preview: the server computes the real amount.
 */
export function boxEstimate(qty: Record<string, number>, kept: Record<string, number>, current: Record<string, number>, shipping: number): number {
  return Object.entries(qty).reduce((sum, [id, n]) => sum + n * (kept[id] ?? current[id] ?? 0), shipping);
}
