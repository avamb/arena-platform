/**
 * Leaving an unpaid order (the payment screen's "Back", the not-paid-yet
 * view's "Cancel and choose seats"). The cancel route is safe for an order
 * that was paid after all (it answers "paid" and cancels nothing) and refuses
 * with 409 while a payment is in progress or while the payment provider cannot
 * say whether the order was paid.
 */
import { ApiError, postCheckoutCancel, type CheckoutCancelResponse } from '../api.js';

type CancelFn = (
  token: string,
  base: string,
  opts: { keepalive?: boolean; keepHold?: boolean },
) => Promise<CheckoutCancelResponse | null>;

/**
 * What a cancel of an unpaid order answered, read strictly:
 *  - `cancelled`: the order is closed, the buyer may choose again;
 *  - `status`: the order is in another state (paid above all): show its status,
 *    never the picker;
 *  - `in_progress`: 409, the payment page is still open (a Stripe hosted page
 *    always answers so until it expires): keep the token and stay;
 *  - `checking`: 409 with the reason `provider_unreachable`, the order may be
 *    paid and nobody could say so: keep the token, stay, start no new order;
 *  - `error`: nothing is known: keep the token and stay.
 */
export type CancelAnswer = 'cancelled' | 'status' | 'in_progress' | 'checking' | 'error';

export async function cancelUnpaidOrder(
  checkoutToken: string,
  apiBase: string,
  keepHold: boolean,
  cancel: CancelFn = postCheckoutCancel,
): Promise<CancelAnswer> {
  try {
    const res = await cancel(checkoutToken, apiBase, keepHold ? { keepalive: true, keepHold: true } : { keepalive: true });
    if (res?.status === 'cancelled') return 'cancelled';
    return 'status';
  } catch (err) {
    if (err instanceof ApiError && err.status === 409) {
      return err.details['reason'] === 'provider_unreachable' ? 'checking' : 'in_progress';
    }
    return 'error';
  }
}

/** What the widget does on each answer of the payment screen's "Back". */
export interface LeavePaymentHandlers {
  /** The order is closed: choose again (the picker, or the contacts with a cart). */
  cancelled(): void;
  /** Paid or otherwise settled: show its status. */
  status(): void;
  /** 409 or a failure: the order and its token stay, the screen says why. */
  stay(answer: 'in_progress' | 'checking' | 'error'): void;
}

/**
 * "Back" from the payment screen, with or without a hold: the order is
 * cancelled on the server and only its answer decides where the buyer goes.
 * Nothing happens when `isCurrent()` says another order took this one's place
 * while the cancel was on its way.
 */
export async function leavePaymentScreen(
  checkoutToken: string,
  apiBase: string,
  keepHold: boolean,
  isCurrent: () => boolean,
  on: LeavePaymentHandlers,
  cancel: CancelFn = postCheckoutCancel,
): Promise<CancelAnswer> {
  const answer = await cancelUnpaidOrder(checkoutToken, apiBase, keepHold, cancel);
  if (!isCurrent()) return answer;
  if (answer === 'cancelled') on.cancelled();
  else if (answer === 'status') on.status();
  else on.stay(answer);
  return answer;
}
