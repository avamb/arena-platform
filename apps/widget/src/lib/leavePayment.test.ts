import { describe, it, expect, vi } from 'vitest';
import { ApiError } from '../api.js';
import { cancelUnpaidOrder, leavePaymentScreen } from './leavePayment.js';

function handlers() {
  return { cancelled: vi.fn(), status: vi.fn(), stay: vi.fn() };
}

describe('"Back" from the payment screen, with and without a hold', () => {
  for (const keepHold of [true, false]) {
    const label = keepHold ? 'with a hold' : 'without a hold';
    it(`${label}: the picker only after the answer "cancelled"`, async () => {
      const on = handlers();
      const cancel = vi.fn().mockResolvedValue({ status: 'cancelled', cancelled: true });
      expect(await leavePaymentScreen('tok1', '/api', keepHold, () => true, on, cancel)).toBe('cancelled');
      expect(cancel).toHaveBeenCalledWith('tok1', '/api', keepHold ? { keepalive: true, keepHold: true } : { keepalive: true });
      expect(on.cancelled).toHaveBeenCalledTimes(1);
      expect(on.status).not.toHaveBeenCalled();
      expect(on.stay).not.toHaveBeenCalled();
    });
    it(`${label}: "paid" shows the status, never the picker`, async () => {
      const on = handlers();
      await leavePaymentScreen('tok1', '', keepHold, () => true, on, vi.fn().mockResolvedValue({ status: 'paid', cancelled: false }));
      expect(on.status).toHaveBeenCalledTimes(1);
      expect(on.cancelled).not.toHaveBeenCalled();
    });
    it(`${label}: 409 keeps the order and says the payment page is open`, async () => {
      const on = handlers();
      const busy = vi.fn().mockRejectedValue(new ApiError('x', { status: 409, code: 'checkout.payment_in_progress' }));
      await leavePaymentScreen('tok1', '', keepHold, () => true, on, busy);
      expect(on.stay).toHaveBeenCalledWith('in_progress');
      expect(on.cancelled).not.toHaveBeenCalled();
      expect(on.status).not.toHaveBeenCalled();
    });
    it(`${label}: 409 "nobody could say whether it is paid" keeps the order and says it is being checked`, async () => {
      const on = handlers();
      const silent = vi.fn().mockRejectedValue(
        new ApiError('x', { status: 409, code: 'checkout.payment_in_progress', details: { reason: 'provider_unreachable' } }),
      );
      expect(await leavePaymentScreen('tok1', '', keepHold, () => true, on, silent)).toBe('checking');
      expect(on.stay).toHaveBeenCalledWith('checking');
      expect(on.cancelled).not.toHaveBeenCalled();
      expect(on.status).not.toHaveBeenCalled();
    });
    it(`${label}: a network error keeps the order and says so`, async () => {
      const on = handlers();
      await leavePaymentScreen('tok1', '', keepHold, () => true, on, vi.fn().mockRejectedValue(new TypeError('Failed to fetch')));
      expect(on.stay).toHaveBeenCalledWith('error');
      expect(on.cancelled).not.toHaveBeenCalled();
    });
  }
  it('an answer for an order that is no longer this screen\'s does nothing', async () => {
    const on = handlers();
    await leavePaymentScreen('tok1', '', false, () => false, on, vi.fn().mockResolvedValue({ status: 'cancelled' }));
    expect(on.cancelled).not.toHaveBeenCalled();
    expect(on.status).not.toHaveBeenCalled();
    expect(on.stay).not.toHaveBeenCalled();
  });
});

describe('cancelling an unpaid order, answer read strictly', () => {
  it('only a cancelled order lets the buyer choose again; keep_hold is passed on', async () => {
    const cancel = vi.fn().mockResolvedValue({ status: 'cancelled', cancelled: true });
    expect(await cancelUnpaidOrder('tok1', '/api', true, cancel)).toBe('cancelled');
    expect(cancel).toHaveBeenCalledWith('tok1', '/api', { keepalive: true, keepHold: true });
    expect(await cancelUnpaidOrder('tok1', '/api', false, cancel)).toBe('cancelled');
    expect(cancel).toHaveBeenLastCalledWith('tok1', '/api', { keepalive: true });
  });
  it('a paid order (or any other state, or no body) shows its status', async () => {
    expect(await cancelUnpaidOrder('t', '', true, vi.fn().mockResolvedValue({ status: 'paid' }))).toBe('status');
    expect(await cancelUnpaidOrder('t', '', false, vi.fn().mockResolvedValue(null))).toBe('status');
  });
  it('409 is a payment page still open; any other failure is unknown', async () => {
    const busy = vi.fn().mockRejectedValue(new ApiError('x', { status: 409, code: 'checkout.payment_in_progress' }));
    expect(await cancelUnpaidOrder('t', '', true, busy)).toBe('in_progress');
    expect(await cancelUnpaidOrder('t', '', false, vi.fn().mockRejectedValue(new Error('offline')))).toBe('error');
  });
});
