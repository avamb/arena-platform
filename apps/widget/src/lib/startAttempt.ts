/**
 * startAttempt.ts — one press of "Pay" is one checkout/start attempt.
 *
 * An answer can be lost after the platform created the order. The next press
 * for the same order then resends the FROZEN body with the same
 * Idempotency-Key, and the platform replays its stored answer instead of
 * creating a second order. The body must be byte for byte the same (another
 * body under one key is 409 idempotency.body_mismatch), so what changes by
 * itself between two presses (click ids, sales link) never enters the match.
 *
 * Memory only: every tab and every widget has its own attempt, and the body
 * (it names the buyer) is never put in storage.
 */

import type { CheckoutStartPayload } from './checkout.js';
import { randomKey } from './preparedCheckout.js';

/** After this long the same cart is a new purchase. */
export const START_ATTEMPT_TTL_MS = 10 * 60 * 1000;

export interface StartAttempt {
  readonly key: string;
  /** The request body exactly as first sent. */
  readonly body: string;
  readonly startedAt: number;
  /** What the attempt is recognised by: the URL and the order part of the body. */
  readonly match: string;
  /** The `expected_total` in the body; undefined when the sheet had none to agree to. */
  readonly expected: number | undefined;
}

export interface StartAttempts {
  /** The kept attempt when it is for this very order and still fresh, else a new one. */
  take(url: string, payload: CheckoutStartPayload): StartAttempt;
  /** An answer arrived: 2xx and a definite refusal end the attempt, a 5xx keeps it. */
  answered(attempt: StartAttempt, status: number): void;
  /** The attempt's order exists but costs another total: it waits for the next press. */
  waiting(attempt: StartAttempt, token: string): void;
  /** The token of that waiting order when `payload` would not open it but start another. */
  leftOrder(payload: CheckoutStartPayload): string | null;
  /** The buyer left the order. */
  drop(): void;
}

/** The order part of the body; the order of seats and lines does not matter. */
function orderPart(payload: CheckoutStartPayload): string {
  const { attribution: _attribution, buyer_context, expected_total: _total, ...order } = payload;
  // A consent changed between two presses must reach the platform.
  return JSON.stringify({ ...order, consent_given: buyer_context?.tracking_consent }, (_k, v: unknown) =>
    Array.isArray(v) ? v.map((x) => JSON.stringify(x)).sort() : v,
  );
}

/**
 * Whether the answer settles the attempt. 408, 425 and 429 are refused before
 * the platform looks at the key, so they say nothing about an order an earlier,
 * lost answer may have created.
 */
export function settles(status: number): boolean {
  return status < 500 && status !== 408 && status !== 425 && status !== 429;
}

export function createStartAttempts(
  deps: { now?: () => number; newKey?: () => string } = {},
): StartAttempts {
  const now = deps.now ?? Date.now;
  const newKey = deps.newKey ?? randomKey;
  let current: StartAttempt | null = null;
  let order: { of: StartAttempt; token: string } | null = null;
  const fresh = (a: StartAttempt): boolean => now() - a.startedAt <= START_ATTEMPT_TTL_MS;

  return {
    waiting(attempt, token) {
      order = { of: attempt, token };
    },
    leftOrder(payload) {
      if (!current || order?.of !== current) return null;
      return fresh(current) && current.match.endsWith(`\n${orderPart(payload)}`) ? null : order.token;
    },
    take(url, payload) {
      const match = `${url}\n${orderPart(payload)}`;
      const expected = payload.expected_total;
      // Another total than the one agreed to is another attempt. A body without
      // a total goes again even when the sheet names one by now: a new key would
      // meet the order the lost answer may have created.
      const agreed = current?.expected === undefined || current.expected === expected;
      if (!current || current.match !== match || !agreed || !fresh(current)) {
        current = { key: newKey(), body: JSON.stringify(payload), startedAt: now(), match, expected };
      }
      return current;
    },
    answered(attempt, status) {
      if (current === attempt && settles(status)) current = null;
    },
    drop() {
      current = null;
    },
  };
}
