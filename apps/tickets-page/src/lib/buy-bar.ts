import type { PageLocale } from './locale.ts';
import { isRtlLocale } from './locale.ts';
import { t } from './i18n.ts';

/**
 * buy-bar.ts — the "Buy tickets" button fixed at the bottom of a single event
 * page on a narrow screen (style.css shows it below 1000px only). It scrolls to
 * the purchase widget and gets out of the way whenever the widget itself is on
 * screen, so it never covers the widget's own sticky cart bar.
 */

/** A widget that only peeks into the lower 30% of the screen shows nothing to
 * choose yet, so the button stays. Its cart bar sits further down than that. */
const ROOT_MARGIN = '0px 0px -30% 0px';

/** Attributes the widget sets on its host while the checkout or the full screen
 * seat map is open, or when the date is cancelled and there is nothing to buy. */
const BUSY_ATTRIBUTES = ['data-cart-open', 'data-map-expanded', 'data-sales-closed'];

let teardown: (() => void) | null = null;

/** Removes the bar and its observers; safe when there is none. */
export function removeBuyBar(): void {
  teardown?.();
  teardown = null;
}

export function mountBuyBar(section: HTMLElement, widget: HTMLElement, locale: PageLocale): void {
  removeBuyBar();
  // Without the observer the bar could not tell when to hide: better none.
  if (typeof IntersectionObserver !== 'function') return;

  const bar = document.createElement('div');
  bar.className = 'asa-buybar';
  bar.dir = isRtlLocale(locale) ? 'rtl' : 'ltr';
  // Hidden until the observer says where the widget is.
  bar.hidden = true;

  const button = document.createElement('button');
  button.type = 'button';
  button.className = 'asa-button asa-buybar__btn';
  button.textContent = t(locale).buyTickets;
  button.addEventListener('click', () => {
    const reduce =
      typeof window.matchMedia === 'function' &&
      window.matchMedia('(prefers-reduced-motion: reduce)').matches;
    section.scrollIntoView({ block: 'start', behavior: reduce ? 'auto' : 'smooth' });
  });
  bar.appendChild(button);

  let onScreen: boolean | null = null;
  const update = (): void => {
    bar.hidden = onScreen !== false || BUSY_ATTRIBUTES.some((name) => widget.hasAttribute(name));
  };

  // The section, not the custom element: it has a box before the widget bundle
  // loads, and it grows with the widget, which the observer notices.
  const intersection = new IntersectionObserver(
    (entries) => {
      const last = entries[entries.length - 1];
      if (!last) return;
      onScreen = last.isIntersecting;
      update();
    },
    { rootMargin: ROOT_MARGIN },
  );
  intersection.observe(section);

  const attributes = new MutationObserver(update);
  attributes.observe(widget, { attributes: true, attributeFilter: BUSY_ATTRIBUTES });

  document.body.appendChild(bar);
  teardown = () => {
    intersection.disconnect();
    attributes.disconnect();
    bar.remove();
  };
}
