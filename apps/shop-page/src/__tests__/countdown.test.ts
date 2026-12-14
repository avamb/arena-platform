import { describe, expect, it } from 'vitest';
import { countdownLabel } from '../lib/countdown';

describe('sale countdown', () => {
  const end = Date.parse('2026-12-31T12:00:00Z');

  it('uses the end date when more than seven days remain', () => {
    expect(countdownLabel(end, end - 8 * 86_400_000)).toMatch(/^Акция действует до /);
  });

  it('includes whole days and keeps the final second visible', () => {
    expect(countdownLabel(end, end - 2 * 86_400_000 - 1_000)).toBe('До конца акции: 2 д 00:00:01');
    expect(countdownLabel(end, end - 1)).toBe('До конца акции: 00:00:01');
  });

  it('hides the countdown at the end of the sale', () => {
    expect(countdownLabel(end, end)).toBe('');
  });
});
