/**
 * statusRetry.ts — reading the order status again after a failed read.
 *
 * A read that got no definite answer (network, timeout, 5xx, 429) says nothing
 * about the order, which may well be paid. The widget keeps the token, says it
 * is checking and asks again by itself with growing pauses.
 */

import { ApiError } from '../api.js';
import { settles } from './startAttempt.js';

/** One status read may take this long before it counts as failed. */
export const STATUS_READ_TIMEOUT_MS = 20_000;
/** From this many failed reads on the buyer gets a "Check again" button. */
export const CHECK_AGAIN_AFTER = 3;
/** Unread this long, an order nobody returned from the bank with may be left for a new one. */
export const LEAVE_UNREAD_AFTER_MS = 2 * 60_000;

const PAUSES_S = [1, 2, 4, 8, 15];

/** The pause after the `failures`-th failed read in a row (1-based). */
export function retryPauseMs(failures: number): number {
  return PAUSES_S[Math.min(failures, PAUSES_S.length) - 1]! * 1000;
}

/** True when the failed read says nothing about the order. */
export function isLostAnswer(err: unknown): boolean {
  return !(err instanceof ApiError && settles(err.status));
}

/**
 * Calls `run` once after `ms`. While the page is hidden nothing runs; when it
 * is visible again `run` goes at once. Returns the cancel function.
 */
export function retryWhenVisible(run: () => void, ms: number): () => void {
  let timer: ReturnType<typeof setTimeout> | undefined;
  const arm = (wait: number): void => {
    clearTimeout(timer);
    if (document.visibilityState !== 'hidden') timer = setTimeout(fire, wait);
  };
  const onChange = (): void => arm(0);
  const stop = (): void => {
    clearTimeout(timer);
    document.removeEventListener('visibilitychange', onChange);
  };
  const fire = (): void => {
    stop();
    run();
  };
  document.addEventListener('visibilitychange', onChange);
  arm(ms);
  return stop;
}
