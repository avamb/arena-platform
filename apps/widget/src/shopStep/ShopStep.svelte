<script lang="ts">
  import type { PublicShopItem } from '../lib/checkout.js';
  import type { ShopOffers } from './types.js';

  interface Props {
    offers: ShopOffers;
    sessionId: string;
    locale?: string;
    onSubmit: (items: PublicShopItem[], ageConfirmed: boolean) => void;
    onBack: () => void;
    error?: string | null;
  }
  let { offers, sessionId, locale = 'en', onSubmit, onBack, error = null }: Props = $props();
  let quantities = $state<Record<string, number>>({});
  let ageConfirmed = $state(false);
  // Only what can be ordered for this session: the server refuses the others.
  const items = $derived(offers.items.filter((o) => o.sessions.some((s) => s.session_id === sessionId)));
  const back = $derived(locale === 'ru' ? 'Назад' : 'Back');
  const selected = $derived(Object.values(quantities).some((qty) => qty > 0));
  const title = $derived(locale === 'ru' ? 'Добавить к заказу' : 'Add to your order');
  const skip = $derived(locale === 'ru' ? 'Пропустить' : 'Skip');
  const next = $derived(locale === 'ru' ? 'Продолжить' : 'Continue');

  function setQty(variantId: string, value: number, max: number): void {
    quantities[variantId] = Math.max(0, Math.min(max, Math.floor(value)));
  }
  function submit(): void {
    const picked: PublicShopItem[] = [];
    for (const offer of items) {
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

<div class="shop-overlay" role="presentation" onclick={onBack}></div>
<div class="shop-step" role="dialog" aria-modal="true" aria-labelledby="shop-step-title">
  <button type="button" class="shop-back" onclick={onBack}>← {back}</button>
  <h2 id="shop-step-title">{title}</h2>
  {#each items as offer (offer.product_id)}
    <article class="shop-product">
      {#if offer.image_url}<img src={offer.image_url} alt="" loading="lazy" />{/if}
      <div>
        <h3>{offer.title}</h3>
        {#if offer.description}<p>{offer.description}</p>{/if}
        {#each offer.variants as variant (variant.id)}
          <label>
            <span>{variant.title} · {new Intl.NumberFormat(locale, { style: 'currency', currency: offers.currency }).format(variant.price_minor / 100)}</span>
            <input aria-label={`${offer.title} ${variant.title}`} type="number" min="0" max={Math.min(offer.max_per_order, variant.available)} value={quantities[variant.id] ?? 0} oninput={(e) => setQty(variant.id, Number(e.currentTarget.value), Math.min(offer.max_per_order, variant.available))} />
          </label>
        {/each}
      </div>
    </article>
  {/each}
  {#if error}<p role="alert">{error}</p>{/if}
  {#if offers.age_gate_min_age !== null && selected}
    <label class="shop-age"><input type="checkbox" bind:checked={ageConfirmed} />
      {locale === 'ru' ? `Мне есть ${offers.age_gate_min_age} лет` : `I am at least ${offers.age_gate_min_age} years old`}
    </label>
  {/if}
  <footer>
    <button type="button" onclick={() => send([])}>{skip}</button>
    <button type="button" disabled={selected && offers.age_gate_min_age !== null && !ageConfirmed} onclick={submit}>{next}</button>
  </footer>
</div>

<style>
  /* A bottom sheet over the cart sheet (z-index 30/40 there). */
  .shop-overlay { position: fixed; inset: 0; background: rgba(0,0,0,0.45); z-index: 41; }
  .shop-step { box-sizing: border-box; position: fixed; bottom: 0; left: 0; right: 0; z-index: 42; padding: 1.25rem; max-height: 85vh; overflow: auto; background: var(--arena-bg, #fff); color: var(--arena-color-primary, #1a1a1a); border-radius: 16px 16px 0 0; box-shadow: 0 -4px 24px rgba(0,0,0,0.2); }
  @media (min-width: 720px) {
    .shop-step { left: 50%; right: auto; transform: translateX(-50%); bottom: 24px; width: min(560px, calc(100vw - 3rem)); border-radius: 16px; }
  }
  .shop-back { background: none; border: none; padding: 0; margin-bottom: .5rem; cursor: pointer; color: inherit; font: inherit; }
  .shop-product { display: grid; grid-template-columns: minmax(4rem, 7rem) 1fr; gap: 1rem; padding: .8rem 0; border-bottom: 1px solid #ddd; }
  .shop-product img { width: 100%; aspect-ratio: 1; object-fit: cover; }
  .shop-product h3, .shop-product p { margin: 0 0 .4rem; }
  .shop-product label { display: flex; justify-content: space-between; gap: .75rem; margin-top: .5rem; }
  .shop-product input { width: 4.5rem; }
  .shop-age { display: flex; gap: .5rem; margin: 1rem 0; }
  footer { display: flex; justify-content: space-between; gap: .75rem; margin-top: 1rem; }
</style>
