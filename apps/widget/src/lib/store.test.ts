/**
 * Unit tests for apps/widget/src/lib/store.ts (WID-R1)
 *
 * All tests run in Node via vitest — no DOM required.
 */

import { describe, it, expect, beforeEach } from 'vitest';
import {
  getCheckoutTokenFromSearch,
  saveCheckoutToken,
  restoreCheckoutToken,
  clearCheckoutToken,
  checkoutTokenKey,
  saveDurableCheckoutToken,
  durableCheckoutTokenKey,
  restoreDurableCheckoutToken,
  clearDurableCheckoutToken,
  DURABLE_CHECKOUT_TOKEN_MAX_AGE_MS,
  totalSelectionCount,
  buildGaItems,
  buildCartFromSelection,
  buildSeatCategoryIndex,
  buildCategoryByIndex,
  buildTierById,
  identifyGaTiers,
  isPlacelessTier,
  legendTiersOf,
  seatedTiersOf,
  tiersAreFree,
  planlessGaTiers,
  identifyGaAreas,
  pickInitialSession,
  isSessionCancelled,
  allSessionsCancelled,
} from './store.js';
import type { Geometry, CategoryPrice, Tier, FeedSession, FeedEvent } from '../types.js';

// ─── Mock Storage ─────────────────────────────────────────────────────────────

function makeMockStorage(): Storage {
  const store: Record<string, string> = {};
  return {
    getItem: (key: string) => store[key] ?? null,
    setItem: (key: string, value: string) => { store[key] = value; },
    removeItem: (key: string) => { delete store[key]; },
    clear: () => { for (const k of Object.keys(store)) delete store[k]; },
    key: (i: number) => Object.keys(store)[i] ?? null,
    get length() { return Object.keys(store).length; },
  };
}

// ─── Fixture helpers ──────────────────────────────────────────────────────────

function makeTier(id: string, name: string, priceAmount = 1000, currency = 'USD'): Tier {
  return { id, name, pricing_mode: 'fixed', price_amount: priceAmount, currency, sort_order: 0 };
}

function makeCategoryPrice(index: number, tierId?: string): CategoryPrice {
  return { index, name: `Cat ${index}`, color: '#ff0000', tier_id: tierId };
}

function makeSession(tiers: Tier[] = []): FeedSession {
  return {
    id: 'sess-1',
    start_at: '2026-01-01T10:00:00Z',
    end_at: '2026-01-01T12:00:00Z',
    capacity_total: 100,
    status: 'published',
    buyer_fields: [],
    tiers,
  };
}

function makeGeometry(seats: Array<{ key: string; catIdx: number }>): Geometry {
  return {
    schema_version: 1,
    canvas: { width: 800, height: 600 },
    categories: [],
    sections: [
      {
        key: 'sec-1',
        name: 'Section A',
        rows: [
          {
            key: 'row-1',
            name: 'Row 1',
            seats: seats.map(({ key, catIdx }) => ({
              key,
              number: key,
              x: 0,
              y: 0,
              radius: 8,
              category_index: catIdx,
            })),
          },
        ],
      },
    ],
    standing_zones: [],
    tables: [],
    decor_svg: '',
  };
}

// ─── getCheckoutTokenFromSearch ───────────────────────────────────────────────

describe('getCheckoutTokenFromSearch', () => {
  it('returns null when search is empty', () => {
    expect(getCheckoutTokenFromSearch('')).toBeNull();
  });

  it('returns null when checkout_token param is absent', () => {
    expect(getCheckoutTokenFromSearch('?foo=bar')).toBeNull();
  });

  it('returns null when checkout_token is empty string', () => {
    expect(getCheckoutTokenFromSearch('?checkout_token=')).toBeNull();
  });

  it('returns null when checkout_token is only whitespace', () => {
    expect(getCheckoutTokenFromSearch('?checkout_token=   ')).toBeNull();
  });

  it('returns the token when present', () => {
    expect(getCheckoutTokenFromSearch('?checkout_token=abc123')).toBe('abc123');
  });

  it('trims whitespace from the token value', () => {
    expect(getCheckoutTokenFromSearch('?checkout_token=  tok  ')).toBe('tok');
  });

  it('returns correct token when other params are present', () => {
    expect(getCheckoutTokenFromSearch('?foo=bar&checkout_token=xyz&baz=qux')).toBe('xyz');
  });

  it('handles token-only search string without leading ?', () => {
    expect(getCheckoutTokenFromSearch('checkout_token=mytoken')).toBe('mytoken');
  });
});

// ─── saveCheckoutToken / restoreCheckoutToken / clearCheckoutToken ────────────

describe('storage helpers', () => {
  let storage: Storage;

  beforeEach(() => {
    storage = makeMockStorage();
  });

  // A closed tab loses sessionStorage: a time-limited copy in localStorage
  // lets a new tab find the unfinished order.
  it('the durable copy is read back within the time limit, keyed by feed and scope', () => {
    saveDurableCheckoutToken('tok-d', 'feed-1', 'event-a', storage, 1_000);
    expect(storage.getItem(durableCheckoutTokenKey('feed-1', 'event-a'))).toContain('tok-d');
    expect(restoreDurableCheckoutToken('feed-1', 'event-a', storage, 1_000 + 59 * 60_000)).toBe('tok-d');
    expect(restoreDurableCheckoutToken('feed-1', 'event-b', storage, 1_000)).toBeNull();
    expect(restoreDurableCheckoutToken('feed-2', 'event-a', storage, 1_000)).toBeNull();
  });

  // An embed with no event or session id has an empty scope: two feeds on one
  // origin must still not share the copy.
  it('unscoped embeds of two feeds keep separate copies', () => {
    saveDurableCheckoutToken('tok-1', 'feed-1', '', storage, 0);
    saveDurableCheckoutToken('tok-2', 'feed-2', '', storage, 0);
    expect(restoreDurableCheckoutToken('feed-1', '', storage, 0)).toBe('tok-1');
    expect(restoreDurableCheckoutToken('feed-2', '', storage, 0)).toBe('tok-2');
  });

  it('an old durable copy is dropped, and so is a broken one', () => {
    saveDurableCheckoutToken('tok-old', 'f', 'event-a', storage, 0);
    expect(restoreDurableCheckoutToken('f', 'event-a', storage, DURABLE_CHECKOUT_TOKEN_MAX_AGE_MS + 1)).toBeNull();
    expect(storage.getItem(durableCheckoutTokenKey('f', 'event-a'))).toBeNull();
    storage.setItem(durableCheckoutTokenKey('f', 'event-a'), 'not json');
    expect(restoreDurableCheckoutToken('f', 'event-a', storage, 0)).toBeNull();
    expect(storage.getItem(durableCheckoutTokenKey('f', 'event-a'))).toBeNull();
  });

  it('clearDurableCheckoutToken removes the copy; no storage is a no-op', () => {
    saveDurableCheckoutToken('tok-c', 'f', 'event-a', storage, 0);
    clearDurableCheckoutToken('f', 'event-a', storage);
    expect(restoreDurableCheckoutToken('f', 'event-a', storage, 0)).toBeNull();
    expect(() => saveDurableCheckoutToken('x', 'f', 'e', null)).not.toThrow();
    expect(restoreDurableCheckoutToken('f', 'e', null)).toBeNull();
  });

  it('clearDurableCheckoutToken with a token removes only that order\'s copy', () => {
    saveDurableCheckoutToken('tok-other-tab', 'f', 'event-a', storage, 0);
    clearDurableCheckoutToken('f', 'event-a', storage, 'tok-mine');
    expect(restoreDurableCheckoutToken('f', 'event-a', storage, 0)).toBe('tok-other-tab');
    clearDurableCheckoutToken('f', 'event-a', storage, 'tok-other-tab');
    expect(restoreDurableCheckoutToken('f', 'event-a', storage, 0)).toBeNull();
    expect(() => clearDurableCheckoutToken('f', 'event-a', storage, 'tok-mine')).not.toThrow();
  });

  it('restoreCheckoutToken returns null when nothing is stored', () => {
    expect(restoreCheckoutToken(storage)).toBeNull();
  });

  it('saveCheckoutToken persists the token', () => {
    saveCheckoutToken('tok-1', storage);
    expect(restoreCheckoutToken(storage)).toBe('tok-1');
  });

  it('clearCheckoutToken removes the saved token', () => {
    saveCheckoutToken('tok-2', storage);
    clearCheckoutToken(storage);
    expect(restoreCheckoutToken(storage)).toBeNull();
  });

  it('saveCheckoutToken overwrites a previous token', () => {
    saveCheckoutToken('tok-old', storage);
    saveCheckoutToken('tok-new', storage);
    expect(restoreCheckoutToken(storage)).toBe('tok-new');
  });

  it('clearCheckoutToken is idempotent when nothing stored', () => {
    expect(() => clearCheckoutToken(storage)).not.toThrow();
    expect(restoreCheckoutToken(storage)).toBeNull();
  });

  // tickets.arenasoldout.com serves every promoter's every event from ONE
  // origin. Without a scope, a checkout finished on one event resumed on the
  // next event the buyer opened in the same tab, showing them the previous
  // order's status screen instead of that event's ticket picker.
  it('a token saved for one event is not visible to another event', () => {
    saveCheckoutToken('tok-event-a', storage, 'event-a');
    expect(restoreCheckoutToken(storage, 'event-b')).toBeNull();
    expect(restoreCheckoutToken(storage, 'event-a')).toBe('tok-event-a');
  });

  it('two events keep independent tokens', () => {
    saveCheckoutToken('tok-a', storage, 'event-a');
    saveCheckoutToken('tok-b', storage, 'event-b');
    expect(restoreCheckoutToken(storage, 'event-a')).toBe('tok-a');
    expect(restoreCheckoutToken(storage, 'event-b')).toBe('tok-b');
  });

  it('clearing one event does not clear another', () => {
    saveCheckoutToken('tok-a', storage, 'event-a');
    saveCheckoutToken('tok-b', storage, 'event-b');
    clearCheckoutToken(storage, 'event-a');
    expect(restoreCheckoutToken(storage, 'event-a')).toBeNull();
    expect(restoreCheckoutToken(storage, 'event-b')).toBe('tok-b');
  });

  it('an empty scope keeps the legacy unscoped key', () => {
    saveCheckoutToken('tok-legacy', storage, '');
    expect(restoreCheckoutToken(storage)).toBe('tok-legacy');
    expect(checkoutTokenKey('')).toBe(checkoutTokenKey(undefined));
  });

  it('a scoped key is distinct from the unscoped one', () => {
    expect(checkoutTokenKey('event-a')).not.toBe(checkoutTokenKey());
  });
});

// ─── totalSelectionCount ──────────────────────────────────────────────────────

describe('totalSelectionCount', () => {
  it('returns 0 when both selection and GA are empty', () => {
    expect(totalSelectionCount(new Set(), new Map())).toBe(0);
  });

  it('counts only seated keys when GA map is empty', () => {
    expect(totalSelectionCount(new Set(['a', 'b', 'c']), new Map())).toBe(3);
  });

  it('counts only GA quantities when seat set is empty', () => {
    const ga = new Map([['tier-1', 3], ['tier-2', 2]]);
    expect(totalSelectionCount(new Set(), ga)).toBe(5);
  });

  it('sums seated + GA quantities correctly', () => {
    const ga = new Map([['tier-1', 2]]);
    expect(totalSelectionCount(new Set(['x', 'y']), ga)).toBe(4);
  });

  it('zero-qty GA entries contribute 0', () => {
    const ga = new Map([['tier-1', 0], ['tier-2', 3]]);
    expect(totalSelectionCount(new Set(['a']), ga)).toBe(4);
  });
});

// ─── buildGaItems ─────────────────────────────────────────────────────────────

describe('buildGaItems', () => {
  it('returns empty array for empty map', () => {
    expect(buildGaItems(new Map())).toEqual([]);
  });

  it('returns a single item', () => {
    expect(buildGaItems(new Map([['t1', 2]]))).toEqual([{ tier_id: 't1', quantity: 2 }]);
  });

  it('returns multiple items', () => {
    const result = buildGaItems(new Map([['t1', 1], ['t2', 3]]));
    expect(result).toHaveLength(2);
    expect(result).toContainEqual({ tier_id: 't1', quantity: 1 });
    expect(result).toContainEqual({ tier_id: 't2', quantity: 3 });
  });

  it('excludes zero-quantity entries', () => {
    const result = buildGaItems(new Map([['t1', 0], ['t2', 2]]));
    expect(result).toEqual([{ tier_id: 't2', quantity: 2 }]);
  });

  it('excludes all entries when all are zero', () => {
    expect(buildGaItems(new Map([['t1', 0]]))).toEqual([]);
  });
});

// ─── buildSeatCategoryIndex ────────────────────────────────────────────────────

describe('buildSeatCategoryIndex', () => {
  it('returns empty map for geometry with no seats', () => {
    const geo = makeGeometry([]);
    const m = buildSeatCategoryIndex(geo);
    expect(m.size).toBe(0);
  });

  it('maps each seat key to its category_index', () => {
    const geo = makeGeometry([
      { key: 'A-1-1', catIdx: 0 },
      { key: 'A-1-2', catIdx: 1 },
      { key: 'A-1-3', catIdx: 0 },
    ]);
    const m = buildSeatCategoryIndex(geo);
    expect(m.get('A-1-1')).toBe(0);
    expect(m.get('A-1-2')).toBe(1);
    expect(m.get('A-1-3')).toBe(0);
  });

  it('handles multiple sections and rows', () => {
    const geo: Geometry = {
      schema_version: 1,
      canvas: { width: 800, height: 600 },
      categories: [],
      sections: [
        {
          key: 'sec-1',
          name: 'S1',
          rows: [
            { key: 'r1', name: 'R1', seats: [{ key: 'k1', number: '1', x: 0, y: 0, radius: 8, category_index: 2 }] },
          ],
        },
        {
          key: 'sec-2',
          name: 'S2',
          rows: [
            { key: 'r2', name: 'R2', seats: [{ key: 'k2', number: '2', x: 0, y: 0, radius: 8, category_index: 3 }] },
          ],
        },
      ],
      standing_zones: [],
      tables: [],
      decor_svg: '',
    };
    const m = buildSeatCategoryIndex(geo);
    expect(m.get('k1')).toBe(2);
    expect(m.get('k2')).toBe(3);
  });
});

// ─── buildCategoryByIndex ─────────────────────────────────────────────────────

describe('buildCategoryByIndex', () => {
  it('returns empty map for empty array', () => {
    expect(buildCategoryByIndex([]).size).toBe(0);
  });

  it('maps each category by its index', () => {
    const cats = [makeCategoryPrice(0, 'tier-A'), makeCategoryPrice(1, 'tier-B')];
    const m = buildCategoryByIndex(cats);
    expect(m.get(0)?.tier_id).toBe('tier-A');
    expect(m.get(1)?.tier_id).toBe('tier-B');
  });

  it('later entries overwrite earlier ones with the same index', () => {
    const cats = [makeCategoryPrice(0, 'tier-A'), makeCategoryPrice(0, 'tier-B')];
    const m = buildCategoryByIndex(cats);
    expect(m.get(0)?.tier_id).toBe('tier-B');
  });
});

// ─── buildTierById ────────────────────────────────────────────────────────────

describe('buildTierById', () => {
  it('returns empty map for empty array', () => {
    expect(buildTierById([]).size).toBe(0);
  });

  it('maps each tier by id', () => {
    const tiers = [makeTier('t1', 'GA'), makeTier('t2', 'VIP')];
    const m = buildTierById(tiers);
    expect(m.get('t1')?.name).toBe('GA');
    expect(m.get('t2')?.name).toBe('VIP');
  });
});

// ─── buildCartFromSelection ────────────────────────────────────────────────────

describe('buildCartFromSelection', () => {
  const baseTier = makeTier('tier-1', 'Standard', 500, 'USD');
  const catPrice: CategoryPrice = { index: 0, name: 'Standard', color: '#00f', tier_id: 'tier-1' };

  function makeParams(overrides: Partial<Parameters<typeof buildCartFromSelection>[0]> = {}) {
    return {
      selectedSeatKeys: new Set<string>(),
      gaQuantities: new Map<string, number>(),
      session: makeSession([baseTier]),
      seatCategoryIndex: new Map<string, number>([['s1', 0]]),
      categoryByCategoryIndex: new Map<number, CategoryPrice>([[0, catPrice]]),
      tierById: new Map<string, typeof baseTier>([['tier-1', baseTier]]),
      ...overrides,
    };
  }

  it('returns empty cart when no selection and no GA', () => {
    const cart = buildCartFromSelection(makeParams());
    expect(cart.lines).toHaveLength(0);
    expect(cart.checkoutToken).toBeNull();
    expect(cart.expiresAt).toBeNull();
  });

  it('builds seated lines from selected keys', () => {
    const cart = buildCartFromSelection(makeParams({
      selectedSeatKeys: new Set(['s1']),
    }));
    expect(cart.lines).toHaveLength(1);
    expect(cart.lines[0]!.type).toBe('seated');
    expect(cart.lines[0]!.tierId).toBe('tier-1');
    expect(cart.lines[0]!.quantity).toBe(1);
  });

  it('builds GA line from gaQuantities', () => {
    const cart = buildCartFromSelection(makeParams({
      gaQuantities: new Map([['tier-1', 3]]),
    }));
    expect(cart.lines).toHaveLength(1);
    expect(cart.lines[0]!.type).toBe('ga');
    expect(cart.lines[0]!.quantity).toBe(3);
  });

  it('prices a GA line at the scheduled price, as the card and the server do', () => {
    const gaTier = { ...makeTier('tier-ga', 'GA Tier', 3000, 'EUR'), current_price: 2600 };
    const cart = buildCartFromSelection(makeParams({
      gaQuantities: new Map([['tier-ga', 2]]),
      session: makeSession([gaTier]),
    }));
    expect(cart.lines[0]!.priceAmount).toBe(2600);
  });

  it('builds mixed cart (seated + GA)', () => {
    const gaTier = makeTier('tier-ga', 'GA Tier', 200, 'USD');
    const cart = buildCartFromSelection(makeParams({
      selectedSeatKeys: new Set(['s1']),
      gaQuantities: new Map([['tier-ga', 2]]),
      session: makeSession([baseTier, gaTier]),
    }));
    // Should have both seated and GA lines.
    expect(cart.lines.length).toBeGreaterThanOrEqual(1);
    const types = cart.lines.map((l) => l.type);
    expect(types).toContain('seated');
    expect(types).toContain('ga');
  });

  it('excludes GA tiers with zero quantity', () => {
    const gaTier = makeTier('tier-ga', 'GA Tier', 200, 'USD');
    const cart = buildCartFromSelection(makeParams({
      gaQuantities: new Map([['tier-ga', 0]]),
      session: makeSession([gaTier]),
    }));
    expect(cart.lines).toHaveLength(0);
  });
});

// ─── identifyGaTiers ─────────────────────────────────────────────────────────

describe('identifyGaTiers', () => {
  it('returns all tiers when categoryPrices is empty (pure GA event)', () => {
    const tiers = [makeTier('t1', 'GA'), makeTier('t2', 'VIP GA')];
    expect(identifyGaTiers(tiers, [])).toHaveLength(2);
  });

  it('returns no tiers when all are referenced in categoryPrices', () => {
    const tiers = [makeTier('t1', 'Standard')];
    const cats = [{ ...makeCategoryPrice(0), tier_id: 't1' }];
    expect(identifyGaTiers(tiers, cats)).toHaveLength(0);
  });

  it('returns only non-referenced tiers in hybrid event', () => {
    const seated = makeTier('seated-tier', 'Seated');
    const ga = makeTier('ga-tier', 'GA');
    const cats = [{ ...makeCategoryPrice(0), tier_id: 'seated-tier' }];
    const result = identifyGaTiers([seated, ga], cats);
    expect(result).toHaveLength(1);
    expect(result[0]!.id).toBe('ga-tier');
  });

  it('handles categoryPrices with no tier_id gracefully', () => {
    const tiers = [makeTier('t1', 'Tier 1')];
    const cats = [{ ...makeCategoryPrice(0), tier_id: undefined }];
    // t1 is not in cats (tier_id undefined), so it's GA.
    expect(identifyGaTiers(tiers, cats)).toHaveLength(1);
  });

  it('a price category with no place of its own is not a GA card', () => {
    // The server says: no quantity and nothing free (an extra price category
    // of a seated date before the organizer paints seats into it).
    const vip: Tier = { ...makeTier('vip', 'VIP', 7000, 'EUR'), capacity: null, available: null };
    const closedVip: Tier = { ...makeTier('vip2', 'VIP 2', 7000, 'EUR'), capacity: null, available: 0 };
    const standing: Tier = { ...makeTier('ga', 'Standing', 1500, 'EUR'), capacity: 50, available: 12 };
    const soldOut: Tier = { ...makeTier('ga2', 'Standing 2', 1500, 'EUR'), capacity: 50, available: 0 };
    const seated: Tier = { ...makeTier('seat', 'Parter', 4000, 'EUR'), capacity: null, available: null };
    const cats = [{ ...makeCategoryPrice(1), tier_id: 'seat' }];
    const ids = identifyGaTiers([seated, vip, closedVip, standing, soldOut], cats).map((t) => t.id);
    expect(ids).toEqual(['ga', 'ga2']);
  });
});

describe('isPlacelessTier', () => {
  it('needs the server to say so: missing fields keep a tier', () => {
    expect(isPlacelessTier(makeTier('t', 'T'))).toBe(false);
    expect(isPlacelessTier({ ...makeTier('t', 'T'), capacity: null })).toBe(false);
    expect(isPlacelessTier({ ...makeTier('t', 'T'), capacity: null, available: null })).toBe(true);
    expect(isPlacelessTier({ ...makeTier('t', 'T'), capacity: 10, available: null })).toBe(false);
  });
});

describe('legendTiersOf', () => {
  const vip: Tier = { ...makeTier('vip', 'VIP', 7000, 'EUR'), capacity: null, available: null, sort_order: 3 };
  const parter: Tier = { ...makeTier('parter', 'Parter', 4000, 'EUR'), capacity: null, available: null, sort_order: 1 };
  const standing: Tier = { ...makeTier('ga', 'Standing', 1500, 'EUR'), capacity: 50, available: 50, sort_order: 2 };

  it('lists every tier in sort order before the schema gave colours', () => {
    expect(legendTiersOf([vip, standing, parter], new Map()).map((t) => t.id)).toEqual(['parter', 'ga', 'vip']);
  });

  it('leaves out a tier with no seat colour that owns no place', () => {
    const colors = new Map([['parter', '#aa0000']]);
    expect(legendTiersOf([vip, standing, parter], colors).map((t) => t.id)).toEqual(['parter', 'ga']);
  });

  it('keeps a painted extra category, which the schema gives its own colour', () => {
    const colors = new Map([
      ['parter', '#aa0000'],
      ['vip', '#00aa00'],
    ]);
    expect(legendTiersOf([vip, standing, parter], colors).map((t) => t.id)).toEqual(['parter', 'ga', 'vip']);
  });
});

// ─── identifyGaAreas (AB-40D) ────────────────────────────────────────────────

describe('identifyGaAreas', () => {
  function makeGeom(cats: Geometry['categories']): Geometry {
    return {
      schema_version: 1,
      canvas: { width: 800, height: 600 },
      categories: cats,
      sections: [],
      tables: [],
      decor_svg: '',
    };
  }

  const polygon = [
    { x: 0, y: 0 },
    { x: 100, y: 0 },
    { x: 100, y: 100 },
    { x: 0, y: 100 },
  ];

  it('returns GA categories with a polygon and a resolved tier binding', () => {
    const geom = makeGeom([
      { index: 0, name: 'Parket', color: '#4f46e5' },
      { index: 1, name: 'Galerie', color: '#10b981', kind: 'general_admission', capacity: 100, polygon },
    ]);
    const cps: CategoryPrice[] = [
      { index: 0, name: 'Parket', color: '#4f46e5', tier_id: 'tier-parket' },
      { index: 1, name: 'Galerie', color: '#10b981', tier_id: 'tier-galerie', tier_name: 'Galerie', price_amount: 1200, currency: 'EUR' },
    ];
    const areas = identifyGaAreas(geom, cps);
    expect(areas).toHaveLength(1);
    expect(areas[0]!.categoryIndex).toBe(1);
    expect(areas[0]!.tierId).toBe('tier-galerie');
    expect(areas[0]!.capacity).toBe(100);
    expect(areas[0]!.priceAmount).toBe(1200);
    expect(areas[0]!.currency).toBe('EUR');
    expect(areas[0]!.polygon).toHaveLength(4);
  });

  it('takes priceAmount from current_price over price_amount', () => {
    const geom = makeGeom([
      { index: 1, name: 'Galerie', color: '#10b981', kind: 'general_admission', capacity: 100, polygon },
    ]);
    const cps: CategoryPrice[] = [
      { index: 1, name: 'Galerie', color: '#10b981', tier_id: 'tier-galerie', price_amount: 3000, current_price: 2600, currency: 'EUR' },
    ];
    const areas = identifyGaAreas(geom, cps);
    expect(areas[0]!.priceAmount).toBe(2600);
  });

  it('names the area after the session tier, and after the plan category without one', () => {
    const geom = makeGeom([
      { index: 1, name: 'Plan zone', color: '#10b981', kind: 'general_admission', capacity: 10, polygon },
      { index: 2, name: 'Plan balcony', color: '#10b981', kind: 'general_admission', capacity: 10, polygon },
    ]);
    const cps: CategoryPrice[] = [
      { index: 1, name: 'Plan zone', color: '#10b981', tier_id: 't1', tier_name: 'Dance floor' },
      { index: 2, name: 'Plan balcony', color: '#10b981', tier_id: 't2' },
    ];
    const areas = identifyGaAreas(geom, cps);
    expect(areas.map((a) => [a.name, a.tierName])).toEqual([
      ['Dance floor', 'Dance floor'],
      ['Plan balcony', 'Plan balcony'],
    ]);
  });

  it('skips GA categories without a polygon (hand-entered GA-only path)', () => {
    const geom = makeGeom([
      { index: 1, name: 'GA', color: '#10b981', kind: 'general_admission', capacity: 500 },
    ]);
    const cps: CategoryPrice[] = [
      { index: 1, name: 'GA', color: '#10b981', tier_id: 'tier-ga' },
    ];
    expect(identifyGaAreas(geom, cps)).toHaveLength(0);
  });

  it('skips seated categories entirely', () => {
    const geom = makeGeom([
      { index: 0, name: 'Seated', color: '#4f46e5' },
    ]);
    const cps: CategoryPrice[] = [
      { index: 0, name: 'Seated', color: '#4f46e5', tier_id: 'tier-s' },
    ];
    expect(identifyGaAreas(geom, cps)).toHaveLength(0);
  });

  it('skips GA polygons without a tier binding (no price to charge)', () => {
    const geom = makeGeom([
      { index: 1, name: 'GA', color: '#10b981', kind: 'general_admission', capacity: 100, polygon },
    ]);
    const cps: CategoryPrice[] = [
      { index: 1, name: 'GA', color: '#10b981' },
    ];
    expect(identifyGaAreas(geom, cps)).toHaveLength(0);
  });

  it('skips degenerate polygons with fewer than 3 vertices', () => {
    const geom = makeGeom([
      { index: 1, name: 'Line', color: '#10b981', kind: 'general_admission', capacity: 10, polygon: [{ x: 0, y: 0 }, { x: 10, y: 10 }] },
    ]);
    const cps: CategoryPrice[] = [
      { index: 1, name: 'Line', color: '#10b981', tier_id: 't1' },
    ];
    expect(identifyGaAreas(geom, cps)).toHaveLength(0);
  });
});

// ─── planlessGaTiers ─────────────────────────────────────────────────────────

describe('planlessGaTiers', () => {
  const tier = (id: string): Tier => ({ id, name: id, price_amount: 5000, currency: 'EUR' }) as Tier;

  it('returns every tier for a session without a schema_url', () => {
    const tiers = [tier('a'), tier('b')];
    expect(planlessGaTiers({ tiers })).toEqual(tiers);
    expect(planlessGaTiers({ schema_url: null, tiers })).toEqual(tiers);
    expect(planlessGaTiers({ schema_url: '', tiers })).toEqual(tiers);
  });

  it('returns null for a session that has a schema, so schema-driven state is kept', () => {
    expect(planlessGaTiers({ schema_url: '/v1/event-sessions/x/schema', tiers: [tier('a')] })).toBeNull();
  });

  it('returns null for no session and [] for a plan-less session without tiers', () => {
    expect(planlessGaTiers(null)).toBeNull();
    expect(planlessGaTiers(undefined)).toBeNull();
    expect(planlessGaTiers({ tiers: null })).toEqual([]);
  });
});

// ─── pickInitialSession (spec 43: a QR for one date) ─────────────────────────

describe('pickInitialSession', () => {
  function sess(id: string, startAt: string, status = 'published'): FeedSession {
    return { ...makeSession(), id, start_at: startAt, status };
  }
  function ev(sessions: FeedSession[]): FeedEvent {
    return { id: 'ev-1', sessions } as unknown as FeedEvent;
  }
  const early = sess('s-early', '2026-03-01T10:00:00Z');
  const late = sess('s-late', '2026-05-01T10:00:00Z');
  const cancelled = sess('s-cancelled', '2026-02-01T10:00:00Z', 'cancelled');

  it('opens on the deep-linked date', () => {
    expect(pickInitialSession(ev([early, late]), 's-late')?.id).toBe('s-late');
  });

  it('opens on the earliest buyable date without a deep link', () => {
    expect(pickInitialSession(ev([late, early]), '')?.id).toBe('s-early');
  });

  it('falls back to the earliest buyable date for an unknown id', () => {
    expect(pickInitialSession(ev([late, early]), 'someone-elses')?.id).toBe('s-early');
  });

  it('does not preselect a cancelled date, even when it is deep-linked', () => {
    expect(pickInitialSession(ev([cancelled, late, early]), 's-cancelled')?.id).toBe('s-early');
  });

  it('opens on nothing when every date is cancelled (UXH-23)', () => {
    const cancelledLate = sess('s-cancelled-late', '2026-06-01T10:00:00Z', 'cancelled');
    expect(pickInitialSession(ev([cancelled]), 's-cancelled')).toBeNull();
    expect(pickInitialSession(ev([cancelled, cancelledLate]), '')).toBeNull();
    expect(pickInitialSession(ev([]), '')).toBeNull();
  });
});

describe('isSessionCancelled / allSessionsCancelled', () => {
  function sess(id: string, status: string): FeedSession {
    return { ...makeSession(), id, status };
  }
  function ev(sessions: FeedSession[]): FeedEvent {
    return { id: 'ev-1', sessions } as unknown as FeedEvent;
  }

  it('only a cancelled status counts as cancelled', () => {
    expect(isSessionCancelled(sess('a', 'cancelled'))).toBe(true);
    expect(isSessionCancelled(sess('a', 'scheduled'))).toBe(false);
    expect(isSessionCancelled(sess('a', 'published'))).toBe(false);
    expect(isSessionCancelled(null)).toBe(false);
  });

  it('allSessionsCancelled needs at least one date and every one cancelled', () => {
    expect(allSessionsCancelled(ev([sess('a', 'cancelled'), sess('b', 'cancelled')]))).toBe(true);
    expect(allSessionsCancelled(ev([sess('a', 'cancelled'), sess('b', 'scheduled')]))).toBe(false);
    expect(allSessionsCancelled(ev([]))).toBe(false);
    expect(allSessionsCancelled(null)).toBe(false);
  });
});

describe('seatedTiersOf / tiersAreFree', () => {
  const tier = (id: string, price: number, current?: number): Tier =>
    ({ id, name: id, pricing_mode: price === 0 ? 'free' : 'fixed', price_amount: price, current_price: current, currency: 'EUR' }) as unknown as Tier;
  const cat = (index: number, tierId: string | null): CategoryPrice =>
    ({ index, name: `c${index}`, color: '#fff', tier_id: tierId }) as unknown as CategoryPrice;

  it('returns only the tiers the plan categories point at', () => {
    const tiers = [tier('seated', 0), tier('donation', 500)];
    expect(seatedTiersOf(tiers, [cat(1, 'seated'), cat(2, null)]).map((t) => t.id)).toEqual(['seated']);
  });

  it('returns nothing for a plan whose categories have no tier', () => {
    expect(seatedTiersOf([tier('a', 100)], [cat(1, null)])).toEqual([]);
  });

  it('a free seated category is free; a paid one is not', () => {
    expect(tiersAreFree([tier('a', 0)])).toBe(true);
    expect(tiersAreFree([tier('a', 0), tier('b', 2000)])).toBe(false);
  });

  it('uses the effective (scheduled) price, not the base one', () => {
    expect(tiersAreFree([tier('a', 1000, 0)])).toBe(true);
    expect(tiersAreFree([tier('a', 0, 500)])).toBe(false);
  });

  it('no tiers is not free (no card, no free wording)', () => {
    expect(tiersAreFree([])).toBe(false);
  });
});
