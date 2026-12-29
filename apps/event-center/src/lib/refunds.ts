/**
 * The pure rules of the web refund (task 8-1). They are the rules of the
 * Telegram bot's refund dialog (eventbot/refund_dialog.go, EC-21/22), ported
 * without its Telegram shape. The web computes nothing about money on its
 * own: what can be refunded, by whom and how is the SERVER's answer
 * (`GET .../orders/{order_id}/refund-options`); this file only turns a choice
 * on the screen into the request the server checks again.
 *
 * - Nothing is ticked at the start (owner decision 2026-10-13).
 * - The amount of EVERY selected ticket is sent explicitly, so the number on
 *   the screen is the number sent.
 * - A part of the amount is possible for ANY selected ticket, several in one
 *   action (EC-V4), and only when the provider can return a part
 *   (`partial_refund`). "Refund the whole order" ticks every refundable
 *   ticket at its full refundable amount.
 * - The tickets always stop being valid, even for a part of their price
 *   (`cancel_tickets` is left at its default, true), exactly as in the bot.
 * - One operation has one Idempotency-Key. It is minted for a plan and kept
 *   while the plan stays the same, so a repeated press or a "check again"
 *   after a lost answer replays the first operation instead of refunding twice.
 */
import { ApiError } from "@/lib/api/http";
import type {
  CreateOrderRefundsRequest,
  CreateOrderRefundsResponse,
  OrderRefundItem,
  OrderRefundOptions,
  OrderRefundTicketOption,
} from "@/lib/api/types";
import type { MessageKey } from "@/lib/i18n/en";
import { parseAmountMinor, type Parsed } from "@/lib/promo";

/** The longest reason the bot accepts; the web keeps the same limit. */
export const MAX_REFUND_REASON = 300;

/** The ready reasons, the same three as the bot's buttons (bot.ref.reason1..3). */
export const REFUND_REASONS = ["buyer", "event", "duplicate"] as const;
export type RefundReasonChoice = (typeof REFUND_REASONS)[number] | "other";

/** Order statuses whose card offers a refund (the bot's `refundOffered`). */
export function canOfferRefund(status: string, canCreate: boolean): boolean {
  return canCreate && (status === "paid" || status === "partially_refunded");
}

// ─── what the server said ────────────────────────────────────────────

/** What the refund panel shows first, decided by the server's `route`. */
export type RefundEntry =
  | "pick" // arena returns the money: the person chooses tickets
  | "nothing" // arena could, but nothing is left to return
  | "scanned_all" // every ticket with money left was scanned at the entrance
  | "disputed" // the payment has an open dispute at the buyer's bank
  | "disputed_lost" // a lost dispute already returned what was left
  | "site" // the seller's own site returns it
  | "unsupported" // arena cannot return through this provider
  | "none" // arena took no money for the order
  | "unknown_provider";

export function refundEntry(o: OrderRefundOptions): RefundEntry {
  switch (o.route) {
    case "arena_provider":
      if (refundableTickets(o).length > 0) return "pick";
      if (disputedTickets(o).length > 0) {
        // An open dispute leaves money on the payment; a lost one took what was left.
        return o.payment_left > 0 ? "disputed" : "disputed_lost";
      }
      return scannedTickets(o).length > 0 ? "scanned_all" : "nothing";
    case "seller_site":
      return "site";
    case "none":
      return "none";
    case "unsupported":
      return "unsupported";
    default:
      return "unknown_provider";
  }
}

/** Tickets that can still be refunded: money left and no refund under way. */
export function refundableTickets(o: OrderRefundOptions): OrderRefundTicketOption[] {
  return o.tickets.filter((t) => t.refundable > 0 && !t.in_progress);
}

/** Active tickets with money left that were scanned at the entrance: never refunded. */
export function scannedTickets(o: OrderRefundOptions): OrderRefundTicketOption[] {
  return o.tickets.filter((t) => t.not_refundable_reason === "ticket_scanned");
}

/** Active tickets with money left held back by a dispute at the buyer's bank. */
export function disputedTickets(o: OrderRefundOptions): OrderRefundTicketOption[] {
  return o.tickets.filter((t) => t.not_refundable_reason === "payment_disputed");
}

/** Tickets whose refund is already under way. */
export function inProgressTickets(o: OrderRefundOptions): OrderRefundTicketOption[] {
  return o.tickets.filter((t) => t.in_progress);
}

/**
 * The status of the one refundable entry of an order that was paid after its
 * date was cancelled: there are no tickets, `ticket_id` is the order's id and
 * the amount is the whole ticket money.
 */
export const NOT_ISSUED = "not_issued";

/** "№349", or the first characters of the id for a ticket without a number. */
export function ticketLabel(t: Pick<OrderRefundTicketOption, "ticket_number" | "ticket_id">): string {
  return t.ticket_number !== null && t.ticket_number !== undefined ? `№${t.ticket_number}` : t.ticket_id.slice(0, 8);
}

/** The provider's name as people read it: the registry name, capitalized (no literal). */
export function providerName(provider: string): string {
  if (provider === "") return "";
  return provider.charAt(0).toUpperCase() + provider.slice(1);
}

// ─── the person's choice ──────────────────────────────────────────────

export interface RefundDraft {
  /** Ticket ids the person ticked. */
  selected: string[];
  /**
   * The amount typed for a ticket, as typed, by ticket id. A ticket with no
   * entry (or a blank one) returns everything that is left of it.
   */
  parts: Record<string, string>;
  reason: RefundReasonChoice | null;
  /** The person's own reason when `reason` is "other". */
  reasonText: string;
  /** Send the buyer a letter about the refund. On by default, like the bot. */
  notifyBuyer: boolean;
}

export function emptyRefundDraft(): RefundDraft {
  return { selected: [], parts: {}, reason: null, reasonText: "", notifyBuyer: true };
}

/** Ticks or unticks one ticket. Unticking drops the amount typed for it. */
export function toggleTicket(d: RefundDraft, ticketId: string): RefundDraft {
  if (d.selected.includes(ticketId)) {
    const { [ticketId]: _dropped, ...parts } = d.parts;
    return { ...d, selected: d.selected.filter((x) => x !== ticketId), parts };
  }
  return { ...d, selected: [...d.selected, ticketId] };
}

/** Types the amount for one ticket ("" = everything that is left of it). */
export function setPart(d: RefundDraft, ticketId: string, text: string): RefundDraft {
  return { ...d, parts: { ...d.parts, [ticketId]: text } };
}

/** "Select all": every refundable ticket, at its full refundable amount. */
export function selectAll(d: RefundDraft, o: OrderRefundOptions): RefundDraft {
  return { ...d, selected: refundableTickets(o).map((t) => t.ticket_id), parts: {} };
}

/**
 * "Refund the whole order" (EC-V4): the same as select-all, spelled for the
 * button that returns every active ticket at its full price in one press.
 */
export function wholeOrder(d: RefundDraft, o: OrderRefundOptions): RefundDraft {
  return selectAll(d, o);
}

/** True when the screen may offer a part of the amount for a ticket. */
export function partialAllowed(d: RefundDraft, o: OrderRefundOptions): boolean {
  return o.partial_refund && d.selected.length > 0;
}

/** The reason text that goes to the server, or "" when none is chosen yet. */
export function reasonText(d: RefundDraft, t: (key: MessageKey) => string): string {
  if (d.reason === null) return "";
  if (d.reason === "other") return d.reasonText.trim();
  return t(`refund.reason.${d.reason}` as MessageKey);
}

/** One ticket of a finished plan. */
export interface PlannedTicket {
  ticket: OrderRefundTicketOption;
  amount: number;
}

/** A plan the server can be asked to carry out. */
export interface RefundPlan {
  tickets: PlannedTicket[];
  total: number;
  currency: string;
  reason: string;
  notifyBuyer: boolean;
  partial: boolean;
}

/**
 * The plan a draft stands for, or the problem that keeps it from being one.
 * Every selected ticket must still be refundable in `o` (the options the
 * screen shows), so a stale tick can never be sent.
 */
export function planRefund(
  d: RefundDraft,
  o: OrderRefundOptions,
  t: (key: MessageKey) => string,
): Parsed<RefundPlan> {
  const open = new Map(refundableTickets(o).map((x) => [x.ticket_id, x]));
  const chosen: OrderRefundTicketOption[] = [];
  for (const id of d.selected) {
    const tk = open.get(id);
    if (tk === undefined) return { ok: false, error: "refund.err.changed" };
    chosen.push(tk);
  }
  if (chosen.length === 0) return { ok: false, error: "refund.err.noneSelected" };
  // Order of the screen, not of the clicks.
  chosen.sort((a, b) => o.tickets.indexOf(a) - o.tickets.indexOf(b));

  const tickets: PlannedTicket[] = chosen.map((tk) => ({ ticket: tk, amount: tk.refundable }));
  let partial = false;
  if (o.partial_refund) {
    for (let i = 0; i < tickets.length; i++) {
      const text = (d.parts[tickets[i].ticket.ticket_id] ?? "").trim();
      if (text === "") continue;
      const part = parseAmountMinor(text, o.currency);
      if (!part.ok || part.value > tickets[i].ticket.refundable) return { ok: false, error: "refund.err.part" };
      if (part.value < tickets[i].ticket.refundable) partial = true;
      tickets[i] = { ...tickets[i], amount: part.value };
    }
  }
  const reason = reasonText(d, t);
  if (reason === "" || [...reason].length > MAX_REFUND_REASON) return { ok: false, error: "refund.err.reason" };
  const total = tickets.reduce((sum, x) => sum + x.amount, 0);
  return { ok: true, value: { tickets, total, currency: o.currency, reason, notifyBuyer: d.notifyBuyer, partial } };
}

/** The request body of a plan. `cancel_tickets` stays at its default (true). */
export function refundRequest(p: RefundPlan): CreateOrderRefundsRequest {
  return {
    items: p.tickets.map((x) => ({ ticket_id: x.ticket.ticket_id, amount: x.amount })),
    reason: p.reason,
    notify_buyer: p.notifyBuyer,
  };
}

/** A stable fingerprint of what a plan sends: the same request, the same key. */
export function planFingerprint(p: RefundPlan): string {
  return JSON.stringify(refundRequest(p));
}

/** A fresh Idempotency-Key for one refund operation from the web. */
export function newRefundKey(random: () => string = () => crypto.randomUUID()): string {
  return `web-${random()}`;
}

/**
 * The key of a plan: the one already held when the plan did not change,
 * else a new one. Changing the tickets, an amount, the reason or the letter
 * makes a new operation, exactly like the bot.
 */
export function keyFor(
  held: { key: string; fingerprint: string } | null,
  p: RefundPlan,
  mint: () => string = newRefundKey,
): { key: string; fingerprint: string } {
  const fingerprint = planFingerprint(p);
  if (held !== null && held.fingerprint === fingerprint) return held;
  return { key: mint(), fingerprint };
}

// ─── the answer ───────────────────────────────────────────────────────

export type RefundLineState = "succeeded" | "pending" | "queued" | "awaiting_approval" | "failed" | "review" | "other";

/** What one refund of the answer means for the person (the bot's refundLines). */
export function refundLineState(r: Pick<OrderRefundItem, "state" | "provider_refund_id">): RefundLineState {
  switch (r.state) {
    case "succeeded":
      return "succeeded";
    case "provider_pending":
      // Accepted by the provider only once it gave the refund an id.
      return r.provider_refund_id !== null && r.provider_refund_id !== undefined && r.provider_refund_id !== ""
        ? "pending"
        : "queued";
    case "approved":
      return "queued";
    case "requested":
      return "awaiting_approval";
    case "failed":
      return "failed";
    case "manual_review":
      return "review";
    default:
      return "other";
  }
}

/** Only follow rows from this card's own requests. An unrelated refund can
 * change the total while these rows are still waiting for the provider. */
export function pendingRefundRows(rows: Pick<OrderRefundItem, "id" | "state">[], now: number) {
  return rows
    .filter((r) => ["requested", "approved", "provider_pending", "manual_review"].includes(r.state))
    .map((r) => ({ id: r.id, until: now + 180_000 }));
}

/** Read the order AFTER the active rows, including once when the last one
 * disappears. A failed read must not be mistaken for a settled operation. */
export function watchOrderRefunds(
  pending: ReturnType<typeof pendingRefundRows>,
  readActive: () => Promise<Pick<OrderRefundItem, "id">[] | undefined>,
  refreshOrder: () => Promise<boolean>,
) {
  let stopped = false;
  let timer: ReturnType<typeof setTimeout>;
  function schedule() {
    if (!stopped && pending.some((r) => Date.now() + 5000 <= r.until)) timer = setTimeout(tick, 5000);
  }
  async function tick() {
    // A background tab can resume after the deadline.
    if (stopped || !pending.some((r) => Date.now() <= r.until)) return;
    const active = await readActive();
    if (stopped || !pending.some((r) => Date.now() <= r.until)) return;
    const updated = await refreshOrder();
    if (updated && active) pending = pending.filter((r) => active.some((a) => a.id === r.id));
    schedule();
  }
  schedule();
  return () => {
    stopped = true;
    clearTimeout(timer);
  };
}

/** True when every refund of the answer already returned its money. */
export function allSucceeded(res: CreateOrderRefundsResponse): boolean {
  return res.refunds.length > 0 && res.refunds.every((r) => r.state === "succeeded");
}

/**
 * True when a failed create may still have done its work: the answer was
 * lost on the way (network, timeout, a gateway), or the server broke after
 * it recorded the operation. The screen then offers "Check the refund", which
 * repeats the SAME request with the SAME key: the server answers the first
 * operation and never returns the money twice.
 */
export function outcomeUnknown(err: unknown): boolean {
  if (!(err instanceof ApiError)) return false;
  if (err.status === 0 || (err.status >= 200 && err.status < 300)) return true;
  if (err.code === "refund.engine_unavailable") return false; // refused before anything was written
  return err.status >= 500;
}

/** The scanned-ticket refusal: which ticket, and whether the owners were told. */
export interface ScannedRefusal {
  ticketId: string | null;
  notice: "notified" | "nobody" | "silent";
}

export function scannedRefusal(err: unknown): ScannedRefusal | null {
  if (!(err instanceof ApiError) || err.code !== "refund.ticket_scanned") return null;
  const d = err.details ?? {};
  const ticketId = typeof d.ticket_id === "string" ? d.ticket_id : null;
  const n = d.owners_notice;
  const notice = n === "queued" || n === "throttled" ? "notified" : n === "no_recipient" ? "nobody" : "silent";
  return { ticketId, notice };
}

// ─── an operation whose answer may be missing ────────────────────────

/**
 * A refund request that left the browser and has no final answer yet: its
 * plan, its Idempotency-Key and the plan's fingerprint. It is written to the
 * tab's sessionStorage (per organization and order) right before the request
 * goes out, and removed once a final answer (the result or a definite
 * refusal) arrives. After a reload the card finds it and offers "Check the
 * refund" with the SAME key, so a lost answer never turns into a second
 * refund under a new key.
 *
 * It holds no buyer data (tickets, amounts, the reason). A failing or missing
 * storage only loses this convenience: the server still refuses a ticket
 * whose refund is under way.
 */
export interface PendingRefund {
  key: string;
  fingerprint: string;
  plan: RefundPlan;
}

/** The minimal storage this needs (sessionStorage in the browser, a map in tests). */
export interface KeyValueStore {
  getItem(key: string): string | null;
  setItem(key: string, value: string): void;
  removeItem(key: string): void;
}

export function pendingRefundKey(orgId: string, orderId: string): string {
  return `arena.ec.refund.pending.${orgId}.${orderId}`;
}

function browserSessionStore(): KeyValueStore | null {
  try {
    return typeof sessionStorage === "undefined" ? null : sessionStorage;
  } catch {
    return null;
  }
}

export function savePendingRefund(
  orgId: string,
  orderId: string,
  p: PendingRefund,
  store: KeyValueStore | null = browserSessionStore(),
): void {
  try {
    store?.setItem(pendingRefundKey(orgId, orderId), JSON.stringify(p));
  } catch {
    /* storage full or blocked: the in-memory state still holds the key */
  }
}

/** The stored operation, or null. A record whose plan no longer matches its fingerprint is ignored. */
export function loadPendingRefund(
  orgId: string,
  orderId: string,
  store: KeyValueStore | null = browserSessionStore(),
): PendingRefund | null {
  try {
    const raw = store?.getItem(pendingRefundKey(orgId, orderId));
    if (raw === null || raw === undefined) return null;
    const p = JSON.parse(raw) as Partial<PendingRefund> | null;
    if (p === null || typeof p.key !== "string" || p.key === "" || typeof p.fingerprint !== "string" || p.plan === undefined) {
      return null;
    }
    if (planFingerprint(p.plan) !== p.fingerprint) return null;
    return p as PendingRefund;
  } catch {
    return null;
  }
}

export function clearPendingRefund(orgId: string, orderId: string, store: KeyValueStore | null = browserSessionStore()): void {
  try {
    store?.removeItem(pendingRefundKey(orgId, orderId));
  } catch {
    /* nothing to do */
  }
}
