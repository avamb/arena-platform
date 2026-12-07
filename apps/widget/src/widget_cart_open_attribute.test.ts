/**
 * The host page hides its own "Buy tickets" buttons while the buyer is in the
 * checkout sheet (owner decision 2026-11-24, Lampyris sales page). It reads
 * the open sheet from ONE attribute on <arena-tickets>: `data-cart-open`.
 *
 * Source-level assertions (`?raw`), the idiom of widget_hosted_card.test.ts.
 */

import { describe, it, expect } from 'vitest';
import widgetSource from './ArenaTickets.svelte?raw';

describe('data-cart-open on the host element', () => {
  it('mirrors the open checkout sheet and every stage after seat selection on the host', () => {
    // An inline payment step (embedded Stripe) closes the sheet first: the stage keeps the attribute.
    expect(widgetSource).toMatch(/if \(cartSheetOpen \|\| stage !== 'selecting'\) host\.setAttribute\('data-cart-open', ''\);/);
    expect(widgetSource).toMatch(/else host\.removeAttribute\('data-cart-open'\);/);
  });

  it('is driven by the same state that renders the sheet', () => {
    expect(widgetSource).toContain('{#if cartSheetOpen && selectedSession}');
  });
});

describe('data-map-expanded on the host element', () => {
  it('mirrors the full screen seat map on the host', () => {
    expect(widgetSource).toMatch(/if \(mapExpanded\) host\.setAttribute\('data-map-expanded', ''\);/);
    expect(widgetSource).toMatch(/else host\.removeAttribute\('data-map-expanded'\);/);
    expect(widgetSource).toContain('onExpandedChange={(open) => (mapExpanded = open)}');
  });
});

describe('layout="wide": the bar under the map', () => {
  it('holds the cart bar place with the hint while no seat is chosen', () => {
    expect(widgetSource).toContain('cart.lines.length === 0}');
    expect(widgetSource).toContain('data-testid="dock-hint"');
  });

  it('shows no hint text, only holds its height', () => {
    expect(widgetSource).toContain('data-testid="dock-hint" aria-hidden="true"');
    expect(widgetSource).toMatch(/\.arena-tickets-dockhint > span \{\s*visibility: hidden;/);
  });

  it('takes the frame height from the host only on a wide screen', () => {
    const wide = widgetSource.slice(widgetSource.indexOf('@media (min-width: 1000px)'));
    expect(wide).toContain('min-height: var(--arena-frame-height,');
    expect(widgetSource).not.toContain('--arena-seatmap-max-height');
  });
});
