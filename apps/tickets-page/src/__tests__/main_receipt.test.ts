import { afterEach, expect, it, vi } from 'vitest';

const calls = vi.hoisted(() => ({
  trackPageView: vi.fn(), trackFunnelView: vi.fn(), initConversion: vi.fn(), initTracking: vi.fn(),
}));
vi.mock('../lib/track.ts', () => calls);
vi.mock('../lib/conversion.ts', () => calls);
vi.mock('../lib/tracking.ts', () => calls);
vi.mock('../lib/series.ts', () => ({
  resolveEventOrSeries: async () => ({ kind: 'event', data: {
    feed_token: 'feed', org: { slug: 'org', tracking_enabled: true },
    event: { id: 'show', title: 'Show' },
  } }),
}));
vi.mock('../lib/render.ts', async importOriginal => ({
  ...await importOriginal<typeof import('../lib/render.ts')>(), renderEvent: vi.fn(),
}));

afterEach(() => {
  vi.unstubAllGlobals();
  vi.clearAllMocks();
  sessionStorage.clear();
  history.replaceState(null, '', '/');
});

it.each([
  ['reload', 'show', 0], ['back_forward', 'show', 0], ['navigate', 'show', 1],
  ['reload', 'other', 1], ['reload', '', 1],
] as const)('counts views on %s with receipt for "%s"', async (type, event, count) => {
  vi.resetModules();
  const session = 'abcd1234-1234-4321-8123-123456789abc';
  history.replaceState(null, '', '/org/show?session=' + session);
  if (event) sessionStorage.setItem('arena_paid_receipt:' + JSON.stringify(['feed', event, session, '']), 'order');
  vi.stubGlobal('performance', { getEntriesByType: () => [{ type }] });
  document.body.innerHTML = '<main id="asa-main"></main>';
  await import('../main.ts');
  await vi.waitFor(() => expect(calls.initTracking).toHaveBeenCalledOnce());
  expect(calls.trackPageView).toHaveBeenCalledTimes(count);
  expect(calls.trackFunnelView).toHaveBeenCalledTimes(count);
  expect(calls.initConversion).toHaveBeenCalledTimes(count);
});
