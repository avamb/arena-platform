/**
 * counter_promo.ts - the counter promo mark on the goods and the window with its conditions (spec 74).
 * The conditions are the organizer's plain text: always escaped, never HTML.
 */
import type { CounterPromo } from './api';
import { esc } from './html';
import { T } from './i18n';

const fill = (tpl: string, vars: Record<string, string>): string => tpl.replace(/\{(\w+)\}/g, (_, k: string) => vars[k] ?? '');

/** The small mark under a product's price; '' when there is no running promo. */
export function counterPromoBadge(promo: CounterPromo | null | undefined): string {
  if (!promo) return '';
  const label = promo.partner_name ? fill(T.counterPromoBadgeFrom, { partner: promo.partner_name }) : T.counterPromoBadge;
  return `<div class="counter-promo"><button type="button" class="counter-promo-badge" data-counter-promo aria-haspopup="dialog">${esc(label)}</button></div>`;
}

function untilText(iso: string | null): string {
  if (!iso) return '';
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return '';
  return fill(T.counterPromoUntil, {
    date: d.toLocaleDateString('ru-RU', { day: 'numeric', month: 'long', year: 'numeric', timeZone: 'UTC' }),
  });
}

/** Opens the conditions window; Esc, the close button and a click outside close it and the focus goes back to `opener`. */
export function openCounterPromo(opener: HTMLElement, promo: CounterPromo | null | undefined): void {
  if (!promo) return;
  closeCounterPromo();
  const until = untilText(promo.valid_until);
  const overlay = document.createElement('div');
  overlay.className = 'counter-promo-overlay';
  overlay.setAttribute('data-counter-promo-overlay', '');
  overlay.innerHTML = `<div class="counter-promo-dialog" role="dialog" aria-modal="true" aria-labelledby="counter-promo-title" tabindex="-1">
    <button type="button" class="counter-promo-dialog__close" data-counter-promo-close aria-label="${esc(T.close)}">&times;</button>
    <h2 id="counter-promo-title" class="h3">${esc(T.counterPromoTitle)}</h2>
    ${promo.partner_name ? `<p>${esc(fill(T.counterPromoIntro, { partner: promo.partner_name }))}</p>` : ''}
    ${promo.conditions ? `<p><strong>${esc(T.counterPromoConditionsTitle)}</strong></p><p class="counter-promo-dialog__conditions">${esc(promo.conditions)}</p>` : ''}
    ${until ? `<p>${esc(until)}</p>` : ''}
    <p>${esc(T.counterPromoLetter)}</p>
  </div>`;
  const dialog = overlay.firstElementChild as HTMLElement;
  const close = (): void => {
    overlay.remove();
    document.removeEventListener('keydown', onKey, true);
    if (opener.isConnected) opener.focus();
    openState = null;
  };
  const onKey = (e: KeyboardEvent): void => {
    if (e.key === 'Escape') {
      e.preventDefault();
      close();
    } else if (e.key === 'Tab') {
      // The only focusable control is the close button: keep the focus inside the window.
      e.preventDefault();
      (dialog.querySelector('[data-counter-promo-close]') as HTMLElement).focus();
    }
  };
  overlay.addEventListener('click', (e) => {
    const t = e.target as HTMLElement;
    if (t === overlay || t.closest('[data-counter-promo-close]')) {
      e.stopPropagation();
      close();
    }
  });
  document.addEventListener('keydown', onKey, true);
  document.body.appendChild(overlay);
  openState = close;
  (dialog.querySelector('[data-counter-promo-close]') as HTMLElement).focus();
}

let openState: (() => void) | null = null;

/** Closes the window if it is open. */
export function closeCounterPromo(): void {
  if (openState) openState();
}
