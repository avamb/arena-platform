// @vitest-environment jsdom
/**
 * The seat tooltip names the SESSION category (tier_name), the same word the
 * legend and the cart use, not the category of the hall plan.
 */

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

// The suite resolves svelte to its server build; this file needs the client one.
vi.mock('svelte', async () => await import('../../node_modules/svelte/src/index-client.js'));

const state: { tierName?: string } = {};

vi.mock('../api.js', () => ({
  fetchSessionSchema: vi.fn(async () => ({
    geometry: {
      schema_version: 1,
      canvas: { width: 800, height: 600 },
      categories: [{ index: 1, name: 'Plan orange', color: '#f59e0b' }],
      sections: [
        {
          key: 's',
          name: 'S',
          rows: [{ key: '1', name: '1', seats: [{ key: 's|1|1', number: '1', x: 10, y: 10, r: 5, category_index: 1 }] }],
        },
      ],
      tables: [],
      decor_svg: '',
    },
    category_prices: [{ index: 1, name: 'Plan orange', color: '#f59e0b', tier_id: 't1', tier_name: state.tierName }],
  })),
}));

vi.mock('../lib/poller.js', () => ({
  SeatStatusPoller: class {
    start(): void {}
    stop(): void {}
    async refresh(): Promise<void> {}
  },
}));

import { flushSync, mount, unmount } from 'svelte';
import SeatMapView from './SeatMapView.svelte';

let current: ReturnType<typeof mount> | null = null;

async function cardText(): Promise<string> {
  const target = document.createElement('div');
  document.body.appendChild(target);
  current = mount(SeatMapView, {
    target,
    props: { session: { id: 's1', schema_url: '/x' } as never, locale: 'en' },
  });
  flushSync();
  const seat = await vi.waitFor(() => {
    const el = target.querySelector('[data-seat-key]');
    if (!el) throw new Error('schema not drawn yet');
    return el;
  });
  seat.dispatchEvent(new FocusEvent('focusin', { bubbles: true }));
  return target.querySelector('.arena-seat-card')?.textContent ?? '';
}

beforeEach(() => {
  vi.stubGlobal(
    'ResizeObserver',
    class {
      observe(): void {}
      unobserve(): void {}
      disconnect(): void {}
    },
  );
});

afterEach(() => {
  if (current) unmount(current);
  current = null;
  document.body.innerHTML = '';
});

describe('SeatMapView seat card category', () => {
  it('names the session tier', async () => {
    state.tierName = 'Parterre';
    const text = await cardText();
    expect(text).toContain('Parterre');
    expect(text).not.toContain('Plan orange');
  });

  it('falls back to the plan category name without a tier name', async () => {
    state.tierName = undefined;
    expect(await cardText()).toContain('Plan orange');
  });
});
