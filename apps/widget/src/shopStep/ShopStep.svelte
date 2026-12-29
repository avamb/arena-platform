<script lang="ts">
  import type { PublicShopItem } from '../lib/checkout.js';
  import { interpolate } from '../lib/checkout.js';
  import { getShopStepStrings } from '../lib/shopStepI18n.js';
  import { isRtlLocale } from '../utils.js';
  import { variantLabel } from './shopCart.js';
  import type { ShopOffers } from './types.js';

  interface Props {
    offers: ShopOffers;
    sessionId: string;
    locale?: string;
    onSubmit: (items: PublicShopItem[], ageConfirmed: boolean) => void;
    onBack: () => void;
    error?: string | null;
    quantities: Record<string, number>;
    ageConfirmed: boolean;
    ageRequired: boolean;
    minAge: number | null;
    stock: Record<string, number>;
    busy?: boolean;
    locked?: boolean;
  }
  let {
    offers, sessionId, locale = 'en', onSubmit, onBack, error = null,
    quantities = $bindable(), ageConfirmed = $bindable(), ageRequired, minAge, stock, busy = false, locked = false,
  }: Props = $props();
  const strings = $derived(getShopStepStrings(locale));
  const rtl = $derived(isRtlLocale(locale));
  const selected = $derived(Object.values(quantities).some((qty) => qty > 0));
  const showAge = $derived(selected && (ageRequired || minAge !== null));
  const exceedsStock = $derived(Object.entries(stock).some(([id, limit]) => (quantities[id] ?? 0) > limit));

  function setQty(variantId: string, value: number, max: number): void {
    quantities = { ...quantities, [variantId]: Math.max(0, Math.min(max, Math.floor(value))) };
  }
  function submit(): void {
    const picked: PublicShopItem[] = [];
    for (const offer of offers.items) {
      for (const variant of offer.variants) {
        const qty = quantities[variant.id] ?? 0;
        if (qty > 0) picked.push({ session_id: sessionId, variant_id: variant.id, qty });
      }
    }
    send(picked);
  }
  function send(items: PublicShopItem[]): void {
    onSubmit(items, ageConfirmed);
  }
</script>

<div class="shop-overlay" role="presentation" onclick={() => { if (!busy) onBack(); }}></div>
<div class="shop-step" role="dialog" dir={rtl ? 'rtl' : 'ltr'} aria-modal="true" aria-labelledby="shop-step-title">
  <button type="button" class="shop-back" disabled={busy} onclick={onBack}>{rtl ? '→' : '←'} {strings.back}</button>
  <h2 id="shop-step-title">{offers.title || strings.title}</h2>
  {#each offers.items as offer (offer.product_id)}
    <article class="shop-product">
      {#if offer.image_url}<img src={offer.image_url} alt="" loading="lazy" />{/if}
      <div>
        <h3>{offer.title}</h3>
        {#if offer.description}<p>{offer.description}</p>{/if}
        {#each offer.variants as variant (variant.id)}
          {@const max = Math.min(offer.max_per_order, stock[variant.id] ?? variant.available)}
          {@const label = variantLabel(variant.title)}
          {@const name = [offer.title, label].filter(Boolean).join(' ')}
          <label>
            <span>{label || offer.title} · {new Intl.NumberFormat(locale, { style: 'currency', currency: offers.currency, minimumFractionDigits: 2, maximumFractionDigits: 2 }).format(variant.price_minor / 100)}</span>
            <input aria-label={name} type="number" min="0" {max}
              disabled={busy || locked}
              aria-invalid={(quantities[variant.id] ?? 0) > max}
              value={quantities[variant.id] ?? 0}
              oninput={(e) => setQty(variant.id, Number(e.currentTarget.value), max)} />
          </label>
          {#if quantities[variant.id] > 0 && error && !locked}
            <button type="button" disabled={busy} onclick={() => setQty(variant.id, 0, max)}>
              {interpolate(strings.remove, { product: name })}
            </button>
          {/if}
        {/each}
      </div>
    </article>
  {/each}
  {#if error}<p role="alert">{error}</p>{/if}
  {#if showAge}
    <label class="shop-age"><input type="checkbox" disabled={busy || locked} bind:checked={ageConfirmed} />
      {minAge === null ? strings.ageWithoutLimit : interpolate(strings.age, { age: String(minAge) })}
    </label>
  {/if}
  <footer>
    <button type="button" disabled={busy || locked} onclick={() => send([])}>{strings.skip}</button>
    <button type="button" disabled={busy || locked || exceedsStock || (showAge && !ageConfirmed)} onclick={submit}>{strings.next}</button>
  </footer>
</div>

<style>
  .shop-overlay { position: fixed; inset: 0; background: rgba(0,0,0,0.45); z-index: 41; }
  .shop-step { box-sizing: border-box; position: fixed; bottom: 0; left: 0; right: 0; z-index: 42; padding: 1.25rem; max-height: 85vh; overflow: auto; background: var(--arena-bg, #fff); color: var(--arena-color-primary, #1a1a1a); border-radius: 16px 16px 0 0; box-shadow: 0 -4px 24px rgba(0,0,0,0.2); }
  @media (min-width: 720px) {
    .shop-step { left: 50%; right: auto; transform: translateX(-50%); bottom: 24px; width: min(560px, calc(100vw - 3rem)); border-radius: 16px; }
  }
  .shop-back { background: none; border: none; padding: 0; margin-bottom: .5rem; cursor: pointer; color: inherit; font: inherit; }
  .shop-product { display: grid; gap: 1rem; padding: .8rem 0; border-bottom: 1px solid #ddd; }
  .shop-product:has(img) { grid-template-columns: minmax(4rem, 7rem) 1fr; }
  .shop-product img { width: 100%; aspect-ratio: 1; object-fit: cover; }
  .shop-product h3, .shop-product p { margin: 0 0 .4rem; }
  .shop-product label { display: flex; justify-content: space-between; gap: .75rem; margin-top: .5rem; }
  .shop-product input { width: 4.5rem; }
  .shop-age { display: flex; gap: .5rem; margin: 1rem 0; }
  footer { display: flex; justify-content: space-between; gap: .75rem; margin-top: 1rem; }
</style>
