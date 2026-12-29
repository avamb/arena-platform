<script lang="ts">
  /**
   * SessionList — date chips for session selection + price-category legend.
   *
   * Renders a horizontal scrollable row of date chips (one per session) when
   * there are two or more dates to choose from.
   * When the selected session has a plan (schema_url: seats or zones), its price
   * categories are shown as colored swatches below the chips.
   */
  import type { FeedSession, Tier } from '../types.js';
  import { doorsOpenLabel, sessionChipLabel } from '../lib/session-label.js';
  import { priceLabelBesideName } from '../lib/priceLabel.js';
  import { isSessionCancelled, legendTiersOf } from '../lib/store.js';
  import { getCheckoutI18n, interpolate } from '../lib/checkout.js';
  import { getSaleStateStrings, pausedSalesState } from '../lib/saleSubscribe.js';

  interface Props {
    sessions: FeedSession[];
    selectedSession: FeedSession | null;
    onSelectSession: (session: FeedSession) => void;
    locale?: string;
    /** tier id → colour of its seats on the plan (empty without a plan). */
    tierColors?: ReadonlyMap<string, string>;
  }

  const { sessions, selectedSession, onSelectSession, locale = 'en', tierColors = new Map() }: Props = $props();

  // The legend and the seat tooltip show list prices. A channel's service
  // charge comes on top at payment, so the legend says so in one short line.
  const feeNote = $derived.by(() => {
    const pct = Number.parseFloat((selectedSession?.service_fee_percent ?? '').trim());
    if (!Number.isFinite(pct) || pct <= 0) return null;
    if (!legendTiers.some((tier) => tier.pricing_mode !== 'free' && (tier.current_price ?? tier.price_amount) > 0)) return null;
    return interpolate(getCheckoutI18n(locale).legend_fee_note, { pct: String(Number(pct.toFixed(2))) });
  });

  const saleWords = $derived(getSaleStateStrings(locale));

  /** Format a price for the legend chip. */
  function formatPrice(tier: Tier): string {
    if (tier.pricing_mode === 'free') return 'Free';
    const minor = tier.current_price ?? tier.price_amount;
    const amount = (minor / 100).toFixed(minor % 100 === 0 ? 0 : 2);
    return `${amount} ${tier.currency.toUpperCase()}`;
  }

  /** A cancelled session is hidden entirely: the buyer never sees its chip. */
  const visibleSessions = $derived(sessions.filter((s) => !isSessionCancelled(s)));

  /**
   * One date is no choice, so it gets no chip. Its sales state is not lost: the
   * widget body prints the sold out / coming soon notice for the selection.
   */
  const showChips = $derived(visibleSessions.length > 1);

  /** "Doors open 19:30" of the selected session; empty when none was given. */
  const doorsLine = $derived(
    selectedSession ? doorsOpenLabel(selectedSession.doors_open_at, locale, selectedSession.timezone) : '',
  );

  // The legend explains the colours of a plan. A session without schema_url draws
  // none and its ticket cards already give name and price. schema_url comes with
  // the feed, so the legend never appears and then disappears while loading.
  const legendTiers = $derived(
    selectedSession?.schema_url ? legendTiersOf(selectedSession.tiers, tierColors) : [],
  );

</script>

{#if showChips || doorsLine || legendTiers.length > 0}
  <div class="session-list">
    <!-- ── Date chips ── -->
    {#if showChips}
      <div class="chips-row" role="tablist" aria-label="Event sessions">
        {#each visibleSessions as session (session.id)}
          {@const isSelected = selectedSession?.id === session.id}
          {@const label = sessionChipLabel(session.start_at, session.end_at, locale, session.timezone)}
          <button
            role="tab"
            aria-selected={isSelected}
            class="chip"
            class:chip--selected={isSelected}
            onclick={() => onSelectSession(session)}
          >
            <span class="chip-date">{label.date}</span>
            {#if label.time}
              <span class="chip-time">{label.time}</span>
            {/if}
            {#if pausedSalesState(session)}
              <!-- "soon" / "sold_out": the date stays selectable (its notice and the notify form are under the chips). -->
              <span class="chip-cancelled-label" data-testid="session-state-label">
                {pausedSalesState(session) === 'soon' ? saleWords.soon_label : saleWords.sold_out_label}
              </span>
            {/if}
          </button>
        {/each}
      </div>
    {/if}

    {#if doorsLine}
      <p class="doors" data-testid="doors-open">{doorsLine}</p>
    {/if}

    <!-- ── Price-category legend ── -->
    {#if legendTiers.length > 0}
      <div class="legend" aria-label="Price categories">
        {#each legendTiers as tier (tier.id)}
          <div class="legend-item">
            <span class="legend-dot" style="background:{tierColors.get(tier.id) ?? (tier.currency ? '#4f46e5' : '#d1d5db')}"></span>
            <span class="legend-name">{tier.name}</span>
            {#if priceLabelBesideName(tier.name, formatPrice(tier))}
              <span class="legend-price">{formatPrice(tier)}</span>
            {/if}
          </div>
        {/each}
        {#if feeNote}
          <span class="legend-fee" data-testid="legend-fee-note">{feeNote}</span>
        {/if}
      </div>
    {/if}
  </div>
{/if}

<style>
  .doors {
    margin: 0;
    font-size: 0.85rem;
    color: var(--_text-muted, #6b7280);
  }

  .session-list {
    display: flex;
    flex-direction: column;
    gap: 0.5rem;
    padding: 0.75rem;
    border-bottom: 1px solid var(--_border, #e5e7eb);
  }

  .chips-row {
    display: flex;
    flex-wrap: nowrap;
    overflow-x: auto;
    gap: 0.5rem;
    padding-bottom: 0.25rem;
    scrollbar-width: thin;
  }

  .chip {
    display: flex;
    flex-direction: column;
    align-items: center;
    gap: 0.125rem;
    padding: 0.375rem 0.75rem;
    border: 1px solid var(--_border, #e5e7eb);
    border-radius: var(--_radius, 6px);
    background: transparent;
    cursor: pointer;
    font-size: 0.8rem;
    white-space: nowrap;
    transition: background 0.1s, border-color 0.1s;
    color: inherit;
    font-family: inherit;
  }

  .chip:hover:not(:disabled) {
    background: color-mix(in srgb, var(--_accent, #4f46e5) 10%, transparent);
    border-color: var(--_accent, #4f46e5);
  }

  .chip:focus-visible {
    outline: 3px solid var(--arena-focus-ring, var(--_accent, #4f46e5));
    outline-offset: 2px;
  }

  .chip--selected {
    background: var(--_accent, #4f46e5);
    border-color: var(--_accent, #4f46e5);
    color: #fff;
  }

  .chip-cancelled-label {
    font-size: 0.7rem;
    font-weight: 600;
    text-transform: uppercase;
    letter-spacing: 0.02em;
  }

  .chip-date {
    font-weight: 600;
  }

  .chip-time {
    font-size: 0.7rem;
    opacity: 0.8;
  }

  .legend {
    display: flex;
    flex-wrap: wrap;
    gap: 0.5rem;
  }

  .legend-item {
    display: flex;
    align-items: center;
    gap: 0.25rem;
    font-size: 0.78rem;
    color: inherit;
  }

  .legend-dot {
    display: inline-block;
    width: 10px;
    height: 10px;
    border-radius: 50%;
    flex-shrink: 0;
    border: 1px solid rgba(0, 0, 0, 0.1);
  }

  .legend-name {
    font-weight: 500;
  }

  .legend-price {
    opacity: 0.7;
  }

  .legend-fee {
    font-size: 0.78rem;
    opacity: 0.7;
  }
</style>
