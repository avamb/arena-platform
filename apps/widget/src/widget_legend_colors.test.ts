/**
 * The price legend above the seat map shows each tier in the colour its seats
 * carry on the plan (category_prices[].color by tier_id), not one fixed
 * indigo for every tier. A session without a plan has no legend at all.
 *
 * SessionList is server-rendered (svelte/server) so the assertions are on the
 * markup a buyer gets.
 */

import { describe, it, expect } from 'vitest';
import { render } from 'svelte/server';
import SessionList from './components/SessionList.svelte';
import type { FeedSession, Tier } from './types.js';

function tier(id: string, name: string, sort: number): Tier {
  return {
    id,
    name,
    pricing_mode: 'fixed',
    price_amount: 30000,
    currency: 'czk',
    sort_order: sort,
  };
}

const session = {
  id: 's1',
  start_at: '2026-12-01T18:00:00Z',
  end_at: '2026-12-01T20:00:00Z',
  capacity_total: 96,
  status: 'scheduled',
  admission_mode: 'assigned_seats',
  buyer_fields: [],
  tiers: [tier('t-nave', 'Nave', 1), tier('t-vip', 'VIP', 2)],
  media_gallery: [],
  timezone: 'Europe/Prague',
  schema_url: '/v1/event-sessions/s1/schema',
} as unknown as FeedSession;

function legendHtml(tierColors?: ReadonlyMap<string, string>, selected: FeedSession = session): string {
  return render(SessionList, {
    props: { sessions: [selected], selectedSession: selected, onSelectSession: () => {}, tierColors },
  }).body;
}

describe('SessionList: legend colours', () => {
  it('paints each tier in its plan colour', () => {
    const html = legendHtml(new Map([['t-nave', '#3949ab'], ['t-vip', '#dc2626']]));
    expect(html).toContain('background:#3949ab');
    expect(html).toContain('background:#dc2626');
    expect(html).not.toContain('#4f46e5');
  });

  it('keeps the neutral dot for a tier the plan does not colour', () => {
    const html = legendHtml(new Map([['t-vip', '#dc2626']]));
    expect(html).toContain('background:#dc2626');
    expect(html).toContain('background:#4f46e5');
  });

  it('before the plan colours load every dot is neutral', () => {
    expect(legendHtml().match(/background:#4f46e5/g)).toHaveLength(2);
  });

  it('a session without a plan has no legend, the date chips and doors time stay', () => {
    const planless = {
      ...session,
      admission_mode: 'general_admission',
      schema_url: undefined,
      doors_open_at: '2026-12-01T17:30:00Z',
    } as FeedSession;
    const html = render(SessionList, {
      props: { sessions: [planless, { ...planless, id: 's2' }], selectedSession: planless, onSelectSession: () => {} },
    }).body;
    expect(html).not.toContain('Price categories');
    expect(html).not.toContain('legend-item');
    expect(html).toContain('role="tab"');
    expect(html).toContain('data-testid="doors-open"');
  });
});

describe('SessionList: a single date', () => {
  const planless = { ...session, schema_url: undefined } as FeedSession;

  it('has no picker; the doors time stays', () => {
    const html = legendHtml(undefined, { ...planless, doors_open_at: '2026-12-01T17:30:00Z' });
    expect(html).not.toContain('role="tab"');
    expect(html).toContain('data-testid="doors-open"');
  });

  it('renders no header block without doors time and plan', () => {
    expect(legendHtml(undefined, planless)).not.toContain('<div');
  });

  it('keeps the legend of a plan', () => {
    const html = legendHtml();
    expect(html).not.toContain('role="tab"');
    expect(html).toContain('Price categories');
  });
});
