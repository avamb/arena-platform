import { describe, it, expect, vi } from 'vitest';
import { ApiError } from '../api.js';
import { cancelOrderOnLeave, cancelUnpaidOrder } from './leavePayment.js';

describe('leaving a reopened payment with no hold', () => {
  it('cancels the order on the server (no keep_hold) and goes to the picker', async () => {
    const cancel = vi.fn().mockResolvedValue({ status: 'cancelled', cancelled: true });
    expect(await cancelOrderOnLeave('tok1', '/api', cancel)).toBe('picker');
    expect(cancel).toHaveBeenCalledWith('tok1', '/api', { keepalive: true });
  });
  it('a paid order is never cancelled: its status is shown', async () => {
    const cancel = vi.fn().mockResolvedValue({ status: 'paid', cancelled: false });
    expect(await cancelOrderOnLeave('tok1', '', cancel)).toBe('status');
  });
  it('payment in progress (409) shows the status', async () => {
    const cancel = vi.fn().mockRejectedValue(new ApiError('x', { status: 409, code: 'checkout.payment_in_progress' }));
    expect(await cancelOrderOnLeave('tok1', '', cancel)).toBe('status');
  });
  it('a network failure still lets the buyer out', async () => {
    const cancel = vi.fn().mockRejectedValue(new Error('offline'));
    expect(await cancelOrderOnLeave('tok1', '', cancel)).toBe('picker');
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
