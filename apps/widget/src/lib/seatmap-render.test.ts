// @vitest-environment jsdom
/**
 * seatmap-render.test.ts — unit tests for the pure SVG seat-map builder.
 *
 * Runs under jsdom because `buildSeatMapSVG` sanitizes the untrusted decor
 * fragment with `DOMParser`.  `applySeatStatusUpdate` is still tested via a
 * lightweight mock container.
 */

import { describe, it, expect, vi } from 'vitest';
import {
  buildSeatMapSVG,
  applySeatStatusUpdate,
  applyConflictHighlight,
  applySelectionHighlights,
  clearConflictHighlight,
  buildCategoryColorMap,
  buildTierColorMap,
  seatFillColor,
  buildPriceLabel,
  xmlAttr,
  cssAttrEscape,
  normalizeColor,
  STATUS_COLORS,
  FALLBACK_COLOR,
  CONFLICT_COLOR,
} from './seatmap-render.js';
import type { Geometry, CategoryPrice, SeatStatusValue } from '../types.js';

// ─── Fixtures ─────────────────────────────────────────────────────────────────

function makeGeometry(overrides: Partial<Geometry> = {}): Geometry {
  return {
    schema_version: 1,
    canvas: { width: 800, height: 600 },
    categories: [
      { index: 1, name: 'Parter', color: '#ff0000' },
      { index: 2, name: 'Balkon', color: '#0000ff' },
    ],
    sections: [
      {
        key: 'P',
        name: 'Parter',
        rows: [
          {
            key: 'P|1',
            name: '1',
            seats: [
              { key: 'P|1|1', number: '1', x: 10, y: 10, radius: 8, category_index: 1 },
              { key: 'P|1|2', number: '2', x: 30, y: 10, radius: 8, category_index: 1 },
            ],
          },
        ],
      },
      {
        key: 'B',
        name: 'Balkon',
        rows: [
          {
            key: 'B|A',
            name: 'A',
            seats: [
              { key: 'B|A|1', number: '1', x: 100, y: 200, radius: 7, category_index: 2 },
            ],
          },
        ],
      },
    ],
    standing_zones: [],
    tables: [],
    decor_svg: '',
    ...overrides,
  };
}

const categoryPrices: CategoryPrice[] = [
  { index: 1, name: 'Parter', color: '#ff0000', price_amount: 5000, currency: 'CZK' },
  { index: 2, name: 'Balkon', color: '#0000ff', price_amount: 3000, currency: 'CZK' },
];

// ─── xmlAttr ─────────────────────────────────────────────────────────────────

describe('xmlAttr', () => {
  it('escapes ampersand', () => {
    expect(xmlAttr('A & B')).toBe('A &amp; B');
  });

  it('escapes less-than', () => {
    expect(xmlAttr('<tag>')).toBe('&lt;tag&gt;');
  });

  it('escapes double-quote', () => {
    expect(xmlAttr('"value"')).toBe('&quot;value&quot;');
  });

  it('escapes single-quote', () => {
    expect(xmlAttr("it's")).toBe("it&#39;s");
  });

  it('passes plain text unchanged', () => {
    expect(xmlAttr('Parter row 1 seat 2')).toBe('Parter row 1 seat 2');
  });
});

// ─── cssAttrEscape ────────────────────────────────────────────────────────────

describe('cssAttrEscape', () => {
  it('escapes backslash', () => {
    expect(cssAttrEscape('a\\b')).toBe('a\\\\b');
  });

  it('escapes double-quote', () => {
    expect(cssAttrEscape('say "hi"')).toBe('say \\"hi\\"');
  });

  it('does not escape pipe (used in seat keys)', () => {
    expect(cssAttrEscape('P|1|2')).toBe('P|1|2');
  });

  it('does not escape spaces', () => {
    expect(cssAttrEscape('Sector A|Row 1|3')).toBe('Sector A|Row 1|3');
  });
});

// ─── buildTierColorMap ────────────────────────────────────────────────────────

describe('buildTierColorMap', () => {
  it('maps each tier to the colour of its category', () => {
    const cp: CategoryPrice[] = [
      { index: 1, name: 'Nave', color: '#3949AB', tier_id: 't-nave' },
      { index: 2, name: 'VIP', color: '#DC2626', tier_id: 't-vip' },
    ];
    const map = buildTierColorMap(cp);
    expect(map.get('t-nave')).toBe('#3949ab');
    expect(map.get('t-vip')).toBe('#dc2626');
  });

  it('a tier on several categories takes the lowest index colour', () => {
    const cp: CategoryPrice[] = [
      { index: 3, name: 'Side', color: '#00ff00', tier_id: 't1' },
      { index: 1, name: 'Main', color: '#ff0000', tier_id: 't1' },
    ];
    expect(buildTierColorMap(cp).get('t1')).toBe('#ff0000');
  });

  it('skips categories without a tier', () => {
    const cp: CategoryPrice[] = [{ index: 1, name: 'Parter', color: '#ff0000' }];
    expect(buildTierColorMap(cp).size).toBe(0);
  });
});

// ─── buildCategoryColorMap ────────────────────────────────────────────────────

describe('buildCategoryColorMap', () => {
  it('builds a map from category_prices', () => {
    const map = buildCategoryColorMap(categoryPrices, []);
    expect(map.get(1)).toBe('#ff0000');
    expect(map.get(2)).toBe('#0000ff');
  });

  it('falls back to geometry categories', () => {
    const geo = makeGeometry();
    const map = buildCategoryColorMap([], geo.categories);
    expect(map.get(1)).toBe('#ff0000');
    expect(map.get(2)).toBe('#0000ff');
  });

  it('category_prices override geometry categories', () => {
    const geo = makeGeometry();
    const overrideCat: CategoryPrice[] = [{ index: 1, name: 'Parter', color: '#abcdef' }];
    const map = buildCategoryColorMap(overrideCat, geo.categories);
    expect(map.get(1)).toBe('#abcdef');
    expect(map.get(2)).toBe('#0000ff'); // from geometry
  });

  it('a colour without # prefix is refused (fallback), as on the backend', () => {
    const cp: CategoryPrice[] = [{ index: 1, name: 'Parter', color: 'ff0000' }];
    const map = buildCategoryColorMap(cp, []);
    expect(map.get(1)).toBe(FALLBACK_COLOR);
  });

  it('returns empty map for empty inputs', () => {
    const map = buildCategoryColorMap([], []);
    expect(map.size).toBe(0);
  });
});

// ─── seatFillColor ────────────────────────────────────────────────────────────

describe('seatFillColor', () => {
  const catMap = new Map([[1, '#ff0000'], [2, '#0000ff']]);

  it('returns category color for available status', () => {
    expect(seatFillColor(1, 'available', catMap)).toBe('#ff0000');
  });

  it('returns held color for held status', () => {
    expect(seatFillColor(1, 'held', catMap)).toBe(STATUS_COLORS['held']);
  });

  it('returns sold color for sold status', () => {
    expect(seatFillColor(1, 'sold', catMap)).toBe(STATUS_COLORS['sold']);
  });

  it('returns unavailable color for unavailable status', () => {
    expect(seatFillColor(1, 'unavailable', catMap)).toBe(STATUS_COLORS['unavailable']);
  });

  it('returns FALLBACK_COLOR when category index is unknown', () => {
    expect(seatFillColor(99, 'available', catMap)).toBe(FALLBACK_COLOR);
  });

  it('defaults to available when status is undefined', () => {
    expect(seatFillColor(1, undefined, catMap)).toBe('#ff0000');
  });
});

// ─── buildPriceLabel ─────────────────────────────────────────────────────────

describe('buildPriceLabel', () => {
  it('returns empty string when category not found', () => {
    expect(buildPriceLabel(99, [])).toBe('');
  });

  it('returns empty string when category has no price fields', () => {
    const cp: CategoryPrice[] = [{ index: 1, name: 'Cat', color: '#fff' }];
    expect(buildPriceLabel(1, cp)).toBe('');
  });

  it('uses price_hint and currency_hint when both present', () => {
    const cp: CategoryPrice[] = [
      { index: 1, name: 'Parter', color: '#f00', price_hint: '22.00', currency_hint: 'EUR' },
    ];
    expect(buildPriceLabel(1, cp)).toBe('22.00 EUR');
  });

  it('uses price_amount/100 and currency when price_hint absent', () => {
    const cp: CategoryPrice[] = [
      { index: 1, name: 'Parter', color: '#f00', price_amount: 5000, currency: 'CZK' },
    ];
    expect(buildPriceLabel(1, cp)).toBe('50 CZK');
  });

  it('gives a price_amount with a fraction two decimal places', () => {
    const cp: CategoryPrice[] = [
      { index: 2, name: 'Balkon', color: '#00f', price_amount: 1250, currency: 'CZK' },
    ];
    expect(buildPriceLabel(2, cp)).toBe('12.50 CZK');
  });

  it('prefers price_amount over price_hint when both present', () => {
    const cp: CategoryPrice[] = [
      {
        index: 1,
        name: 'Parter',
        color: '#f00',
        price_hint: '22.00',
        currency_hint: 'EUR',
        price_amount: 3000,
        currency: 'EUR',
      },
    ];
    expect(buildPriceLabel(1, cp)).toBe('30 EUR');
  });

  it('uses current_price over price_amount when both present', () => {
    const cp: CategoryPrice[] = [
      { index: 1, name: 'Parter', color: '#f00', price_amount: 3000, current_price: 2600, currency: 'EUR' },
    ];
    expect(buildPriceLabel(1, cp)).toBe('26 EUR');
  });

  it('shows a current_price above the base price as the higher price', () => {
    const cp: CategoryPrice[] = [
      { index: 1, name: 'Parter', color: '#f00', price_amount: 3000, current_price: 3500, currency: 'EUR' },
    ];
    expect(buildPriceLabel(1, cp)).toBe('35 EUR');
  });

  it('shows a current_price of 0 as 0 EUR', () => {
    const cp: CategoryPrice[] = [
      { index: 1, name: 'Parter', color: '#f00', price_amount: 3000, current_price: 0, currency: 'EUR' },
    ];
    expect(buildPriceLabel(1, cp)).toBe('0 EUR');
  });

  it('returns empty string when price_amount present but currency absent', () => {
    const cp: CategoryPrice[] = [
      { index: 1, name: 'Cat', color: '#fff', price_amount: 1000 },
    ];
    expect(buildPriceLabel(1, cp)).toBe('');
  });

  it('returns empty string when currency present but price_amount absent', () => {
    const cp: CategoryPrice[] = [
      { index: 1, name: 'Cat', color: '#fff', currency: 'EUR' },
    ];
    expect(buildPriceLabel(1, cp)).toBe('');
  });
});

// ─── buildSeatMapSVG ─────────────────────────────────────────────────────────

describe('buildSeatMapSVG', () => {
  it('returns a string containing svg element', () => {
    const svg = buildSeatMapSVG(makeGeometry(), categoryPrices, {});
    expect(svg).toContain('<svg');
    expect(svg).toContain('</svg>');
  });

  it('uses canvas width/height from geometry', () => {
    const svg = buildSeatMapSVG(makeGeometry(), categoryPrices, {});
    expect(svg).toContain('viewBox="0 0 800 600"');
    expect(svg).toContain('width="800"');
    expect(svg).toContain('height="600"');
  });

  it('defaults canvas to 800×600 when zero', () => {
    const geo = makeGeometry({ canvas: { width: 0, height: 0 } });
    const svg = buildSeatMapSVG(geo, categoryPrices, {});
    expect(svg).toContain('viewBox="0 0 800 600"');
  });

  it('includes seat circles with data-seat-key', () => {
    const svg = buildSeatMapSVG(makeGeometry(), categoryPrices, {});
    expect(svg).toContain('data-seat-key="P|1|1"');
    expect(svg).toContain('data-seat-key="P|1|2"');
    expect(svg).toContain('data-seat-key="B|A|1"');
  });

  it('uses category color for available seats', () => {
    const svg = buildSeatMapSVG(makeGeometry(), categoryPrices, {});
    expect(svg).toContain('fill="#ff0000"'); // Parter cat index 1
    expect(svg).toContain('fill="#0000ff"'); // Balkon cat index 2
  });

  it('uses status color for held seats', () => {
    const svg = buildSeatMapSVG(makeGeometry(), categoryPrices, { 'P|1|1': 'held' });
    expect(svg).toContain(`fill="${STATUS_COLORS['held']}"`);
  });

  it('uses status color for sold seats', () => {
    const svg = buildSeatMapSVG(makeGeometry(), categoryPrices, { 'P|1|2': 'sold' });
    expect(svg).toContain(`fill="${STATUS_COLORS['sold']}"`);
  });

  it('uses status color for unavailable seats', () => {
    const svg = buildSeatMapSVG(makeGeometry(), categoryPrices, { 'B|A|1': 'unavailable' });
    expect(svg).toContain(`fill="${STATUS_COLORS['unavailable']}"`);
  });

  it('includes sanitized decor_svg inside an aria-hidden decor group', () => {
    const geo = makeGeometry({ decor_svg: '<rect x="0" y="0" width="100" height="50"/>' });
    const svg = buildSeatMapSVG(geo, categoryPrices, {});
    expect(svg).toContain('<g id="decor" aria-hidden="true">');
    expect(svg).toContain('<rect x="0"');
  });

  it('omits decor group when decor_svg is empty', () => {
    const svg = buildSeatMapSVG(makeGeometry(), categoryPrices, {});
    expect(svg).not.toContain('id="decor"');
  });

  it('strips XSS payloads from decor_svg (script, onload, href)', () => {
    const geo = makeGeometry({
      decor_svg:
        '<rect x="0" y="0" width="10" height="10" onload="alert(1)"/>' +
        '<script>alert(2)</script>' +
        '<a href="javascript:alert(3)"><circle cx="1" cy="1" r="1"/></a>',
    });
    const svg = buildSeatMapSVG(geo, categoryPrices, {});
    expect(svg).toContain('<g id="decor"');
    expect(svg).toContain('<rect');
    expect(svg).not.toContain('onload');
    expect(svg).not.toContain('<script');
    expect(svg).not.toContain('alert(');
    expect(svg).not.toContain('javascript:');
  });

  it('omits decor group entirely when decor_svg is malformed', () => {
    const geo = makeGeometry({ decor_svg: '<rect x="0"' });
    const svg = buildSeatMapSVG(geo, categoryPrices, {});
    expect(svg).not.toContain('id="decor"');
  });

  it('exposes the map root to AT with role=group and a section-context label', () => {
    const svg = buildSeatMapSVG(makeGeometry(), categoryPrices, {});
    expect(svg).toContain('role="group"');
    expect(svg).toContain('aria-label="Seat map — sections: Parter, Balkon"');
    expect(svg).not.toContain('role="img"');
  });

  it('includes standing-zones group when zones present', () => {
    const geo = makeGeometry({
      standing_zones: [{ key: 'Z1', name: 'Floor', capacity: 200 }],
    });
    const svg = buildSeatMapSVG(geo, categoryPrices, {});
    expect(svg).toContain('<g id="standing-zones">');
    expect(svg).toContain('data-zone-key="Z1"');
  });

  it('omits standing-zones group when no zones', () => {
    const svg = buildSeatMapSVG(makeGeometry(), categoryPrices, {});
    expect(svg).not.toContain('<g id="standing-zones">');
  });

  it('XML-escapes section names in aria-label', () => {
    const geo = makeGeometry({
      sections: [
        {
          key: 'S',
          name: 'Balkon <left>',
          rows: [
            {
              key: 'S|A',
              name: 'A',
              seats: [
                { key: 'S|A|1', number: '1', x: 10, y: 10, radius: 8, category_index: 1 },
              ],
            },
          ],
        },
      ],
    });
    const svg = buildSeatMapSVG(geo, categoryPrices, {});
    expect(svg).toContain('Balkon &lt;left&gt;');
    expect(svg).not.toContain('Balkon <left>');
  });

  it('uses radius from seat (not a hardcoded value)', () => {
    const svg = buildSeatMapSVG(makeGeometry(), categoryPrices, {});
    expect(svg).toContain('r="8"');
    expect(svg).toContain('r="7"'); // Balkon seat has radius 7
  });

  it('uses fallback radius 8 when seat.radius is 0', () => {
    const geo = makeGeometry({
      sections: [
        {
          key: 'X',
          name: 'X',
          rows: [
            {
              key: 'X|1',
              name: '1',
              seats: [
                { key: 'X|1|1', number: '1', x: 5, y: 5, radius: 0, category_index: 1 },
              ],
            },
          ],
        },
      ],
    });
    const svg = buildSeatMapSVG(geo, categoryPrices, {});
    expect(svg).toContain('r="8"');
  });

  it('all seats have tabindex="-1" (canonical single-stop model, WID-T5)', () => {
    const svg = buildSeatMapSVG(makeGeometry(), categoryPrices, {});
    // role=button on all seats.
    expect(svg).toContain('role="button"');
    // WID-T5 canonical single-stop: ALL seat circles start at tabindex="-1".
    // The .seat-map-container (tabindex="0") is the sole Tab stop; its onfocus
    // handler promotes one seat to "0" when the user enters the composite widget.
    expect(svg).not.toContain('tabindex="0"');
    expect(svg).toContain('tabindex="-1"');
  });

  it('all seats in all rows have tabindex="-1" (no per-row Tab stops)', () => {
    // makeGeometry() has 2 rows: Parter/Row1 (2 seats) + Balkon/RowA (1 seat).
    const svg = buildSeatMapSVG(makeGeometry(), categoryPrices, {});
    // Count occurrences.
    const zeros = (svg.match(/tabindex="0"/g) ?? []).length;
    const minusOnes = (svg.match(/tabindex="-1"/g) ?? []).length;
    // WID-T5: no seat has tabindex="0" — all 3 seats start at "-1".
    expect(zeros).toBe(0);
    expect(minusOnes).toBe(3);
  });

  it('seat aria-label includes price when categoryPrices has price_amount', () => {
    const svg = buildSeatMapSVG(makeGeometry(), categoryPrices, {});
    // categoryPrices fixture: index 1 → price_amount 5000 CZK → "50 CZK"
    expect(svg).toContain('50 CZK');
    // index 2 → 3000 CZK → "30 CZK"
    expect(svg).toContain('30 CZK');
  });

  it('seat aria-label format is: section, row, seat, price, status', () => {
    const svg = buildSeatMapSVG(makeGeometry(), categoryPrices, {});
    // Parter / Row 1 / seat 1 / 50 CZK / available
    expect(svg).toContain('Parter, row 1, seat 1, 50 CZK, available');
  });

  it('seat aria-label carries the current_price, not the base price', () => {
    const geo = makeGeometry();
    const cpCurrent: CategoryPrice[] = [
      { index: 1, name: 'Parter', color: '#ff0000', price_amount: 5000, current_price: 4200, currency: 'CZK' },
    ];
    const svg = buildSeatMapSVG(geo, cpCurrent, {});
    expect(svg).toContain('Parter, row 1, seat 1, 42 CZK, available');
    expect(svg).not.toContain('50 CZK');
  });

  it('seat aria-label uses price_hint when available', () => {
    const geo = makeGeometry();
    const cpWithHint: CategoryPrice[] = [
      { index: 1, name: 'Parter', color: '#ff0000', price_hint: '22.00', currency_hint: 'EUR' },
    ];
    const svg = buildSeatMapSVG(geo, cpWithHint, {});
    expect(svg).toContain('22.00 EUR');
  });

  it('seat aria-label omits price when categoryPrices has no price data', () => {
    const geo = makeGeometry();
    const cpNoPrice: CategoryPrice[] = [
      { index: 1, name: 'Parter', color: '#ff0000' },
      { index: 2, name: 'Balkon', color: '#0000ff' },
    ];
    const svg = buildSeatMapSVG(geo, cpNoPrice, {});
    // Should fall back to format without price.
    expect(svg).toContain('Parter, row 1, seat 1, available');
    expect(svg).not.toContain('undefined');
    expect(svg).not.toContain('NaN');
  });

  it('is deterministic across multiple calls', () => {
    const geo = makeGeometry();
    const s1 = buildSeatMapSVG(geo, categoryPrices, { 'P|1|1': 'held' });
    const s2 = buildSeatMapSVG(geo, categoryPrices, { 'P|1|1': 'held' });
    expect(s1).toBe(s2);
  });

  it('emits data-base-label attribute (without status suffix) on seat circles (WID-S2)', () => {
    const svg = buildSeatMapSVG(makeGeometry(), categoryPrices, {});
    // Base label for Parter row 1 seat 1 with price 50 CZK — no status suffix.
    expect(svg).toContain('data-base-label="Parter, row 1, seat 1, 50 CZK"');
  });

  it('data-base-label and aria-label are consistent (base + status = full label)', () => {
    const svg = buildSeatMapSVG(makeGeometry(), categoryPrices, {});
    // aria-label should be base-label + ", " + status.
    expect(svg).toContain('data-base-label="Parter, row 1, seat 1, 50 CZK"');
    expect(svg).toContain('aria-label="Parter, row 1, seat 1, 50 CZK, available"');
  });
});

// ─── applySeatStatusUpdate ────────────────────────────────────────────────────

describe('applySeatStatusUpdate', () => {
  function makeEl(seatKey: string, catIdx: number): { setAttribute: ReturnType<typeof vi.fn>; getAttribute: ReturnType<typeof vi.fn> } {
    const attrs: Record<string, string> = {
      'data-cat': String(catIdx),
      'aria-label': `Parter, row 1, seat 1, available`,
    };
    return {
      setAttribute: vi.fn((k: string, v: string) => { attrs[k] = v; }),
      getAttribute: vi.fn((k: string) => attrs[k] ?? null),
    };
  }

  it('updates fill and data-status for changed seat', () => {
    const el = makeEl('P|1|1', 1);
    const container = {
      querySelector: vi.fn().mockReturnValue(el),
    };
    const catMap = new Map([[1, '#ff0000']]);
    applySeatStatusUpdate(
      container as unknown as Element,
      { 'P|1|1': 'sold' as SeatStatusValue },
      catMap,
    );
    expect(el.setAttribute).toHaveBeenCalledWith('fill', STATUS_COLORS['sold']);
    expect(el.setAttribute).toHaveBeenCalledWith('data-status', 'sold');
  });

  it('resolves available fill from catMap', () => {
    const el = makeEl('P|1|2', 1);
    const container = { querySelector: vi.fn().mockReturnValue(el) };
    const catMap = new Map([[1, '#ff0000']]);
    applySeatStatusUpdate(
      container as unknown as Element,
      { 'P|1|2': 'available' as SeatStatusValue },
      catMap,
    );
    expect(el.setAttribute).toHaveBeenCalledWith('fill', '#ff0000');
  });

  it('skips missing seat elements gracefully', () => {
    const container = { querySelector: vi.fn().mockReturnValue(null) };
    // Should not throw.
    expect(() =>
      applySeatStatusUpdate(
        container as unknown as Element,
        { 'X|1|1': 'held' as SeatStatusValue },
        new Map(),
      ),
    ).not.toThrow();
  });

  it('uses cssAttrEscape for the selector', () => {
    const container = { querySelector: vi.fn().mockReturnValue(null) };
    applySeatStatusUpdate(
      container as unknown as Element,
      { 'P|1|1': 'sold' as SeatStatusValue },
      new Map(),
    );
    const selector = (container.querySelector as ReturnType<typeof vi.fn>).mock.calls[0]?.[0] as string;
    expect(selector).toContain('P|1|1');
  });

  it('restores aria-label from data-base-label when present (WID-S2)', () => {
    // Simulate a seat circle produced by buildSeatMapSVG (has data-base-label).
    const div = document.createElement('div');
    div.innerHTML = `<svg><circle data-seat-key="P|1|1" data-cat="1" data-status="conflict"
      data-base-label="Parter, row 1, seat 1, 50 CZK"
      aria-label="Parter, row 1, seat 1, 50 CZK, conflict — not available" fill="#b91c1c" /></svg>`;
    const catMap = new Map([[1, '#ff0000']]);
    applySeatStatusUpdate(div, { 'P|1|1': 'available' as SeatStatusValue }, catMap);
    const el = div.querySelector('[data-seat-key="P|1|1"]') as SVGCircleElement;
    // aria-label should now be base-label + ", available" (no regex, no leftover suffix).
    expect(el.getAttribute('aria-label')).toBe('Parter, row 1, seat 1, 50 CZK, available');
  });
});

// ─── CONFLICT_COLOR export ────────────────────────────────────────────────────

describe('CONFLICT_COLOR', () => {
  it('is a WCAG-AA compliant hex string (error red)', () => {
    expect(CONFLICT_COLOR).toBe('#b91c1c');
  });

  it('is not in STATUS_COLORS (widget-only overlay, not a backend status)', () => {
    // STATUS_COLORS keys are backend SeatStatusValue values.
    expect(Object.values(STATUS_COLORS)).not.toContain(CONFLICT_COLOR);
  });
});

// ─── applyConflictHighlight ───────────────────────────────────────────────────

describe('applyConflictHighlight', () => {
  /**
   * Create a minimal DOM container with one SVG seat circle, rendered via
   * buildSeatMapSVG so the test uses the real SVG structure.
   */
  function makeContainer(seatKey: string, ariaLabel: string): HTMLDivElement {
    const div = document.createElement('div');
    div.innerHTML = `<svg><circle data-seat-key="${seatKey}" data-status="available" data-cat="1" fill="#ff0000" aria-label="${ariaLabel}" /></svg>`;
    return div;
  }

  it('sets fill to CONFLICT_COLOR on the conflicting seat', () => {
    const container = makeContainer('P|1|1', 'Parter, row 1, seat 1, available');
    applyConflictHighlight(container, new Set(['P|1|1']));
    const circle = container.querySelector('circle[data-seat-key="P|1|1"]') as SVGCircleElement;
    expect(circle.getAttribute('fill')).toBe(CONFLICT_COLOR);
  });

  it('sets data-status to "conflict"', () => {
    const container = makeContainer('P|1|2', 'Parter, row 1, seat 2, available');
    applyConflictHighlight(container, new Set(['P|1|2']));
    const circle = container.querySelector('circle[data-seat-key="P|1|2"]') as SVGCircleElement;
    expect(circle.getAttribute('data-status')).toBe('conflict');
  });

  it('updates aria-label to end with "conflict — not available"', () => {
    const container = makeContainer('P|1|3', 'Parter, row 1, seat 3, available');
    applyConflictHighlight(container, new Set(['P|1|3']));
    const circle = container.querySelector('circle[data-seat-key="P|1|3"]') as SVGCircleElement;
    expect(circle.getAttribute('aria-label')).toContain('conflict — not available');
  });

  it('preserves the selected suffix when conflict is applied to a selected seat', () => {
    const div = document.createElement('div');
    div.innerHTML = `<svg><circle
      data-seat-key="P|1|4" data-status="available" data-cat="1"
      data-base-label="Parter, row 1, seat 4, 50 CZK"
      fill="#ff0000"
      aria-label="Parter, row 1, seat 4, 50 CZK, available"
    /></svg>`;
    applySelectionHighlights(div, new Set(['P|1|4']), new Set());

    applyConflictHighlight(div, new Set(['P|1|4']));

    const circle = div.querySelector('[data-seat-key="P|1|4"]') as SVGCircleElement;
    expect(circle.getAttribute('aria-label')).toBe(
      'Parter, row 1, seat 4, 50 CZK, conflict — not available, selected',
    );
  });

  it('highlights multiple seats', () => {
    const div = document.createElement('div');
    div.innerHTML = `<svg>
      <circle data-seat-key="A|1" data-status="available" data-cat="1" fill="#f00" aria-label="A, row 1, seat 1, available"/>
      <circle data-seat-key="A|2" data-status="available" data-cat="1" fill="#f00" aria-label="A, row 1, seat 2, available"/>
      <circle data-seat-key="A|3" data-status="available" data-cat="1" fill="#f00" aria-label="A, row 1, seat 3, available"/>
    </svg>`;
    applyConflictHighlight(div, new Set(['A|1', 'A|3']));
    expect(div.querySelector('[data-seat-key="A|1"]')!.getAttribute('data-status')).toBe('conflict');
    expect(div.querySelector('[data-seat-key="A|2"]')!.getAttribute('data-status')).toBe('available');
    expect(div.querySelector('[data-seat-key="A|3"]')!.getAttribute('data-status')).toBe('conflict');
  });

  it('skips seat keys not found in the DOM (no throw)', () => {
    const container = makeContainer('P|1|1', 'Parter, row 1, seat 1, available');
    expect(() =>
      applyConflictHighlight(container, new Set(['GHOST|0|0'])),
    ).not.toThrow();
    // The real seat should be untouched.
    expect(
      container.querySelector('[data-seat-key="P|1|1"]')!.getAttribute('data-status'),
    ).toBe('available');
  });

  it('does nothing for empty conflictKeys', () => {
    const container = makeContainer('P|1|1', 'Parter, row 1, seat 1, available');
    applyConflictHighlight(container, new Set());
    expect(
      container.querySelector('[data-seat-key="P|1|1"]')!.getAttribute('fill'),
    ).toBe('#ff0000'); // unchanged
  });

  it('works on a seat with multi-word status in aria-label (e.g. "held")', () => {
    const div = document.createElement('div');
    div.innerHTML = `<svg><circle data-seat-key="P|1|5" data-status="held" data-cat="1" fill="${STATUS_COLORS['held']}" aria-label="Parter, row 1, seat 5, held"/></svg>`;
    applyConflictHighlight(div, new Set(['P|1|5']));
    const el = div.querySelector('[data-seat-key="P|1|5"]') as SVGCircleElement;
    expect(el.getAttribute('fill')).toBe(CONFLICT_COLOR);
    expect(el.getAttribute('aria-label')).toContain('conflict — not available');
  });
});

// ─── applySeatStatusUpdate — WID-T4 new behaviour ────────────────────────────

describe('applySeatStatusUpdate — WID-T4', () => {
  it('skips seats that are in the skipKeys set (conflict priority over poller)', () => {
    const div = document.createElement('div');
    div.innerHTML = `<svg>
      <circle data-seat-key="A1" data-cat="1" data-status="conflict"
        data-base-label="Parter, row 1, seat 1"
        fill="#b91c1c" aria-label="Parter, row 1, seat 1, conflict — not available"/>
    </svg>`;
    const catMap = new Map([[1, '#ff0000']]);
    const skipKeys = new Set(['A1']);

    applySeatStatusUpdate(div, { A1: 'held' as SeatStatusValue }, catMap, skipKeys);

    const el = div.querySelector('[data-seat-key="A1"]') as SVGCircleElement;
    // fill and data-status must NOT be overwritten by the poller update
    expect(el.getAttribute('fill')).toBe('#b91c1c');
    expect(el.getAttribute('data-status')).toBe('conflict');
  });

  it('updates seats NOT in skipKeys while skipping conflict seats', () => {
    const div = document.createElement('div');
    div.innerHTML = `<svg>
      <circle data-seat-key="A1" data-cat="1" data-status="conflict"
        data-base-label="Parter, row 1, seat 1"
        fill="#b91c1c" aria-label="Parter, row 1, seat 1, conflict — not available"/>
      <circle data-seat-key="A2" data-cat="1" data-status="available"
        data-base-label="Parter, row 1, seat 2"
        fill="#ff0000" aria-label="Parter, row 1, seat 2, available"/>
    </svg>`;
    const catMap = new Map([[1, '#ff0000']]);
    const skipKeys = new Set(['A1']);

    applySeatStatusUpdate(
      div,
      { A1: 'held' as SeatStatusValue, A2: 'held' as SeatStatusValue },
      catMap,
      skipKeys,
    );

    const el1 = div.querySelector('[data-seat-key="A1"]') as SVGCircleElement;
    const el2 = div.querySelector('[data-seat-key="A2"]') as SVGCircleElement;
    // A1 is skipped — stays in conflict state
    expect(el1.getAttribute('data-status')).toBe('conflict');
    expect(el1.getAttribute('fill')).toBe('#b91c1c');
    // A2 is not in skipKeys — should be updated to held
    expect(el2.getAttribute('data-status')).toBe('held');
    expect(el2.getAttribute('fill')).toBe(STATUS_COLORS['held']);
  });

  it('works with an empty skipKeys set (no seats skipped)', () => {
    const div = document.createElement('div');
    div.innerHTML = `<svg>
      <circle data-seat-key="B1" data-cat="1" data-status="available"
        data-base-label="Balkon, row 1, seat 1"
        fill="#ff0000" aria-label="Balkon, row 1, seat 1, available"/>
    </svg>`;
    const catMap = new Map([[1, '#ff0000']]);

    applySeatStatusUpdate(div, { B1: 'held' as SeatStatusValue }, catMap, new Set());

    const el = div.querySelector('[data-seat-key="B1"]') as SVGCircleElement;
    expect(el.getAttribute('data-status')).toBe('held');
  });

  it('preserves "selected" aria-label suffix when seat has data-selected=true (WID-T4)', () => {
    const div = document.createElement('div');
    div.innerHTML = `<svg>
      <circle data-seat-key="S1" data-cat="1" data-status="available"
        data-selected="true"
        data-base-label="Parter, row 1, seat 1, 22.00 EUR"
        fill="#4f46e5"
        aria-label="Parter, row 1, seat 1, 22.00 EUR, available, selected"
        stroke="#4f46e5" stroke-width="2.5"/>
    </svg>`;
    const catMap = new Map([[1, '#ff0000']]);

    // Poller delivers a "held" update for this seat while the user has it selected
    applySeatStatusUpdate(div, { S1: 'held' as SeatStatusValue }, catMap);

    const el = div.querySelector('[data-seat-key="S1"]') as SVGCircleElement;
    // data-status should be updated
    expect(el.getAttribute('data-status')).toBe('held');
    // aria-label must still include "selected" suffix because data-selected=true
    expect(el.getAttribute('aria-label')).toContain('selected');
    expect(el.getAttribute('aria-label')).toBe('Parter, row 1, seat 1, 22.00 EUR, held, selected');
  });

  it('does NOT append "selected" suffix when data-selected is absent or false', () => {
    const div = document.createElement('div');
    div.innerHTML = `<svg>
      <circle data-seat-key="U1" data-cat="1" data-status="available"
        data-base-label="Parter, row 1, seat 1"
        fill="#ff0000" aria-label="Parter, row 1, seat 1, available"/>
    </svg>`;
    const catMap = new Map([[1, '#ff0000']]);

    applySeatStatusUpdate(div, { U1: 'sold' as SeatStatusValue }, catMap);

    const el = div.querySelector('[data-seat-key="U1"]') as SVGCircleElement;
    // aria-label must NOT include "selected"
    expect(el.getAttribute('aria-label')).toBe('Parter, row 1, seat 1, sold');
    expect(el.getAttribute('aria-label')).not.toContain('selected');
  });
});

// ─── clearConflictHighlight ───────────────────────────────────────────────────

describe('clearConflictHighlight', () => {
  it('restores the previous status fill and data-status', () => {
    const div = document.createElement('div');
    // Simulate a seat already highlighted as conflict.
    div.innerHTML = `<svg><circle data-seat-key="P|1|1" data-status="conflict" data-cat="1" fill="${CONFLICT_COLOR}" aria-label="Parter, row 1, seat 1, conflict — not available"/></svg>`;

    const catColorMap = new Map([[1, '#ff0000']]);
    clearConflictHighlight(div, new Set(['P|1|1']), catColorMap, {});

    const el = div.querySelector('[data-seat-key="P|1|1"]') as SVGCircleElement;
    // Status falls back to 'available' (not in seatStatuses) → category color.
    expect(el.getAttribute('data-status')).toBe('available');
    expect(el.getAttribute('fill')).toBe('#ff0000');
  });

  it('restores "held" status when seat is now held in seatStatuses', () => {
    const div = document.createElement('div');
    div.innerHTML = `<svg><circle data-seat-key="B|2|1" data-status="conflict" data-cat="2" fill="${CONFLICT_COLOR}" aria-label="Balkon, row 2, seat 1, conflict — not available"/></svg>`;

    const catColorMap = new Map([[2, '#0000ff']]);
    clearConflictHighlight(div, new Set(['B|2|1']), catColorMap, { 'B|2|1': 'held' });

    const el = div.querySelector('[data-seat-key="B|2|1"]') as SVGCircleElement;
    expect(el.getAttribute('data-status')).toBe('held');
    expect(el.getAttribute('fill')).toBe(STATUS_COLORS['held']);
  });

  it('does nothing for empty conflictKeys', () => {
    const div = document.createElement('div');
    div.innerHTML = `<svg><circle data-seat-key="P|1|1" data-status="available" data-cat="1" fill="#f00" aria-label="Parter, row 1, seat 1, available"/></svg>`;
    expect(() =>
      clearConflictHighlight(div, new Set(), new Map(), {}),
    ).not.toThrow();
  });

  it('skips keys not in the DOM', () => {
    const div = document.createElement('div');
    div.innerHTML = '<svg></svg>';
    expect(() =>
      clearConflictHighlight(div, new Set(['GHOST|0|0']), new Map(), {}),
    ).not.toThrow();
  });

  it('restores full aria-label from data-base-label when clearing conflict (WID-S2)', () => {
    const div = document.createElement('div');
    // Seat produced by buildSeatMapSVG has data-base-label.
    div.innerHTML = `<svg><circle
      data-seat-key="P|1|1" data-cat="1" data-status="conflict"
      data-base-label="Parter, row 1, seat 1, 50 CZK"
      fill="${CONFLICT_COLOR}"
      aria-label="Parter, row 1, seat 1, 50 CZK, conflict — not available"
    /></svg>`;
    const catColorMap = new Map([[1, '#ff0000']]);
    clearConflictHighlight(div, new Set(['P|1|1']), catColorMap, {});
    const el = div.querySelector('[data-seat-key="P|1|1"]') as SVGCircleElement;
    // Full label must be restored from base-label + status, not regex over live label.
    expect(el.getAttribute('aria-label')).toBe('Parter, row 1, seat 1, 50 CZK, available');
  });

  it('restores base, status, and selected after clearing a selected-seat conflict', () => {
    const div = document.createElement('div');
    div.innerHTML = `<svg><circle
      data-seat-key="P|1|2" data-cat="1" data-status="available"
      data-base-label="Parter, row 1, seat 2, 50 CZK"
      fill="#ff0000"
      aria-label="Parter, row 1, seat 2, 50 CZK, available"
    /></svg>`;
    const conflictKeys = new Set(['P|1|2']);
    const catColorMap = new Map([[1, '#ff0000']]);
    applySelectionHighlights(div, conflictKeys, new Set());
    applyConflictHighlight(div, conflictKeys);

    clearConflictHighlight(div, conflictKeys, catColorMap, {});

    const el = div.querySelector('[data-seat-key="P|1|2"]') as SVGCircleElement;
    expect(el.getAttribute('aria-label')).toBe(
      'Parter, row 1, seat 2, 50 CZK, available, selected',
    );
  });

  it('applyConflictHighlight uses data-base-label to build conflict aria-label (WID-S2)', () => {
    const div = document.createElement('div');
    div.innerHTML = `<svg><circle
      data-seat-key="P|1|1" data-cat="1" data-status="available"
      data-base-label="Parter, row 1, seat 1, 50 CZK"
      fill="#ff0000"
      aria-label="Parter, row 1, seat 1, 50 CZK, available"
    /></svg>`;
    applyConflictHighlight(div, new Set(['P|1|1']));
    const el = div.querySelector('[data-seat-key="P|1|1"]') as SVGCircleElement;
    // Should be built from data-base-label, not regex over the live aria-label.
    expect(el.getAttribute('aria-label')).toBe('Parter, row 1, seat 1, 50 CZK, conflict — not available');
  });
});

// ─── GA polygon rendering (AB-40D) ────────────────────────────────────────────

describe('buildSeatMapSVG — GA polygons on the same hall map (AB-40D)', () => {
  const gaPolygon = [
    { x: 0, y: 0 },
    { x: 200, y: 0 },
    { x: 200, y: 80 },
    { x: 0, y: 80 },
  ];

  function makeHybridGeometry(): Geometry {
    return {
      ...makeGeometry(),
      categories: [
        { index: 1, name: 'Parter', color: '#ff0000' },
        { index: 2, name: 'Balkon', color: '#0000ff' },
        {
          index: 3,
          name: 'Fan Zone',
          color: '#10b981',
          kind: 'general_admission',
          capacity: 120,
          polygon: gaPolygon,
        },
      ],
    };
  }

  const hybridPrices: CategoryPrice[] = [
    ...categoryPrices,
    {
      index: 3,
      name: 'Fan Zone',
      color: '#10b981',
      tier_id: 'tier-ga',
      tier_name: 'Fan Zone',
      price_amount: 4500,
      currency: 'EUR',
    },
  ];

  it('emits a ga-areas group with a polygon carrying data-ga-category-index and data-tier-id', () => {
    const svg = buildSeatMapSVG(makeHybridGeometry(), hybridPrices, {});
    expect(svg).toContain('id="ga-areas"');
    expect(svg).toContain('data-ga-category-index="3"');
    expect(svg).toContain('data-tier-id="tier-ga"');
    expect(svg).toContain('data-capacity="120"');
    expect(svg).toContain('<polygon points="0,0 200,0 200,80 0,80"');
  });

  it('label carries category name, capacity hint, and price', () => {
    const svg = buildSeatMapSVG(makeHybridGeometry(), hybridPrices, {});
    expect(svg).toContain('Fan Zone');
    expect(svg).toContain('120 places');
    // Price is derived from price_amount / 100 by buildPriceLabel when
    // price_hint is not set on the CategoryPrice.
    expect(svg).toContain('45 EUR');
  });

  it('labels the GA area with the session tier name, not the plan category name', () => {
    const prices: CategoryPrice[] = hybridPrices.map((p) => (p.index === 3 ? { ...p, tier_name: 'Dance floor' } : p));
    const svg = buildSeatMapSVG(makeHybridGeometry(), prices, {});
    expect(svg).toContain('<title>Dance floor · 120 places');
    expect(svg).toContain('aria-label="Dance floor · 120 places');
    expect(svg).not.toContain('Fan Zone ·');
  });

  it('makes the GA area keyboard-focusable via role and tabindex', () => {
    const svg = buildSeatMapSVG(makeHybridGeometry(), hybridPrices, {});
    // Both role="button" and tabindex are needed for keyboard AT to reach
    // the area; the composite widget focus model promotes it exactly like
    // the seat circles.
    expect(svg).toMatch(/data-ga-category-index="3"[^>]*role="button"/);
    expect(svg).toMatch(/data-ga-category-index="3"[^>]*tabindex="-1"/);
  });

  it('omits ga-areas group when the geometry carries no GA polygons', () => {
    // Baseline seated-only fixture — must not produce a stray group.
    const svg = buildSeatMapSVG(makeGeometry(), categoryPrices, {});
    expect(svg).not.toContain('id="ga-areas"');
  });

  it('does not render GA categories that lack a polygon (hand-entered GA-only)', () => {
    const geom: Geometry = {
      ...makeGeometry(),
      categories: [
        { index: 1, name: 'Parter', color: '#ff0000' },
        // GA category WITHOUT polygon — the always-visible tier card path.
        { index: 5, name: 'Standing Only', color: '#f59e0b', kind: 'general_admission', capacity: 800 },
      ],
    };
    const prices: CategoryPrice[] = [
      ...categoryPrices,
      { index: 5, name: 'Standing Only', color: '#f59e0b', tier_id: 'tier-so' },
    ];
    const svg = buildSeatMapSVG(geom, prices, {});
    expect(svg).not.toContain('id="ga-areas"');
    expect(svg).not.toContain('data-ga-category-index');
  });
});

describe('category colour never changes the markup', () => {
  const evil = '#f00" onmouseover="alert(1)" x="';
  const gaPoly = [
    { x: 0, y: 0 },
    { x: 50, y: 0 },
    { x: 50, y: 50 },
  ];

  it('a quote in a geometry or tier colour does not open an attribute', () => {
    const geom = makeGeometry({
      categories: [
        { index: 1, name: 'Parter', color: evil },
        { index: 2, name: 'Balkon', color: '#0000ff' },
        { index: 3, name: 'GA', color: evil, kind: 'general_admission', capacity: 10, polygon: gaPoly },
      ],
    });
    const prices: CategoryPrice[] = [
      { index: 2, name: 'Balkon', color: evil, tier_id: 't2' },
      { index: 3, name: 'GA', color: evil, tier_id: 't3' },
    ];
    const svg = buildSeatMapSVG(geom, prices, {});
    expect(svg).not.toContain('onmouseover');
    expect(svg).not.toContain('alert(1)');
    expect(buildCategoryColorMap(prices, geom.categories).get(1)).toBe(FALLBACK_COLOR);
    expect(buildTierColorMap(prices).get('t2')).toBe(FALLBACK_COLOR);
  });

  it('normalizeColor needs a leading # and never passes a keyword or a quote', () => {
    expect(normalizeColor('abc')).toBe(FALLBACK_COLOR);
    expect(normalizeColor('red')).toBe(FALLBACK_COLOR);
    expect(normalizeColor(evil)).toBe(FALLBACK_COLOR);
    expect(normalizeColor('#ABC')).toBe('#aabbcc');
  });

  it('keeps a valid hex colour, normalised', () => {
    const map = buildCategoryColorMap([{ index: 1, name: 'A', color: '#ABC' }], []);
    expect(map.get(1)).toBe('#aabbcc');
  });
});
