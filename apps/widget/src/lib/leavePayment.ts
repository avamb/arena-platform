/**
 * Leaving a reopened payment screen that has no cart in this tab and no seat
 * hold: the open order must go on the server too, or it stays pending and
 * keeps the places until its window ends. The cancel route is safe for an
 * order that was paid after all (it answers "paid" and cancels nothing) and
 * refuses with 409 while a payment is in progress.
 */
import { ApiError, postCheckoutCancel, type CheckoutCancelResponse } from '../api.js';

/** `picker`: the order is closed, go back to choosing. `status`: it is paid or being paid, show its status. */
export type LeavePaymentOutcome = 'picker' | 'status';

export async function cancelOrderOnLeave(
  checkoutToken: string,
  apiBase: string,
  cancel: (
    token: string,
    base: string,
    opts: { keepalive?: boolean; keepHold?: boolean },
  ) => Promise<CheckoutCancelResponse | null> = postCheckoutCancel,
): Promise<LeavePaymentOutcome> {
  try {
    const res = await cancel(checkoutToken, apiBase, { keepalive: true });
    return res?.status === 'paid' ? 'status' : 'picker';
  } catch (err) {
    if (err instanceof ApiError && err.status === 409) return 'status';
    return 'picker';
  }
}

/**
 * What a cancel of an unpaid order answered, read strictly:
 *  - `cancelled`: the order is closed, the buyer may choose again;
 *  - `status`: the order is in another state (paid above all): show its status,
 *    never the picker;
 *  - `in_progress`: 409, the payment page is still open (a Stripe hosted page
 *    always answers so until it expires): keep the token and stay;
 *  - `error`: nothing is known: keep the token and stay.
 */
export type CancelAnswer = 'cancelled' | 'status' | 'in_progress' | 'error';

export async function cancelUnpaidOrder(
  checkoutToken: string,
  apiBase: string,
  keepHold: boolean,
  cancel: (
    token: string,
    base: string,
    opts: { keepalive?: boolean; keepHold?: boolean },
  ) => Promise<CheckoutCancelResponse | null> = postCheckoutCancel,
): Promise<CancelAnswer> {
  try {
    const res = await cancel(checkoutToken, apiBase, keepHold ? { keepalive: true, keepHold: true } : { keepalive: true });
    if (res?.status === 'cancelled') return 'cancelled';
    return 'status';
  } catch (err) {
    if (err instanceof ApiError && err.status === 409) return 'in_progress';
    return 'error';
  }
}
