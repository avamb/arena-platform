import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { renderEvent, renderLoading } from '../lib/render.ts';
import { t } from '../lib/i18n.ts';
import type { HostedPageResponse } from '../lib/api.ts';

const SPLIT = 'asa-main--split';
const SEATED = 'asa-main--poster';
const POSTER = 'https://example.com/poster.jpg';

function page(hasSeatMap: boolean | undefined, poster: string | null = POSTER): HostedPageResponse {
  return {
    org: { slug: 'arenasoldout', name: 'Arena Sold Out', logo_url: null },
    event: {
      id: '01929d0e-0e47-7000-8000-000000000301',
      slug: 'summer-festival',
      title: 'Summer Festival',
      description: 'Open-air festival.',
      short_description: null,
      image_url: null,
      poster_url: poster,
      age_rating: null,
      venue_names: ['Hall'],
      first_session_at: null,
      last_session_at: null,
      first_session_timezone: null,
      has_seat_map: hasSeatMap,
    },
    feed_token: 'ft_abc123',
    default_locale: 'en',
    seller: { legal_name: 'Seller Ltd' },
  };
}

describe('two even columns for an event without a seat map', () => {
  let container: HTMLElement;
  /** Callbacks of the ResizeObserver stub. */
  let resized: Array<() => void>;

  beforeEach(() => {
    document.body.innerHTML = '';
    container = document.createElement('main');
    document.body.appendChild(container);
    resized = [];
    vi.stubGlobal(
      'ResizeObserver',
      class {
        constructor(cb: () => void) {
          resized.push(cb);
        }
        observe(): void {}
        disconnect(): void {}
      },
    );
  });

  afterEach(() => {
    vi.unstubAllGlobals();
  });

  const render = (data: HostedPageResponse, locale: 'en' | 'ru' = 'en'): void => {
    renderEvent(container, data, locale, { apiBase: '', resumingCheckout: false });
  };
  const order = (): string[] => Array.from(container.children, (el) => el.classList[0] ?? '');
  const widget = (): HTMLElement => container.querySelector('arena-tickets')!;

  /** jsdom has no layout: give the description its two heights. */
  function measure(scrollHeight: number, clientHeight: number): HTMLButtonElement {
    const box = container.querySelector('.asa-hero-description')!;
    Object.defineProperty(box, 'scrollHeight', { configurable: true, value: scrollHeight });
    Object.defineProperty(box, 'clientHeight', { configurable: true, value: clientHeight });
    resized.forEach((cb) => cb());
    return container.querySelector<HTMLButtonElement>('.asa-desc-toggle')!;
  }

  it('puts heading and widget in one column, in the same reading order', () => {
    render(page(false));
    expect(container.classList.contains(SPLIT)).toBe(true);
    expect(container.classList.contains(SEATED)).toBe(false);
    expect(order()).toEqual(['asa-back-link', 'asa-hero', 'asa-column', 'asa-seller']);
    const column = Array.from(container.querySelector('.asa-column')!.children, (el) => el.classList[0]);
    expect(column.slice(0, 2)).toEqual(['asa-hero-body', 'asa-widget-wrap']);
    expect(widget().hasAttribute('layout')).toBe(false);
  });

  it.each([true, undefined])('keeps the seat map layout when has_seat_map is %s', (flag) => {
    render(page(flag));
    expect(container.classList.contains(SPLIT)).toBe(false);
    expect(container.classList.contains(SEATED)).toBe(true);
    expect(container.querySelector('.asa-column')).toBeNull();
    expect(container.querySelector('.asa-desc-toggle')).toBeNull();
    expect(widget().getAttribute('layout')).toBe('wide');
  });

  it('keeps the plain page without a poster', () => {
    render(page(false, null));
    expect(container.classList.contains(SPLIT)).toBe(false);
    expect(container.querySelector('.asa-column')).toBeNull();
  });

  it('offers the toggle only when the text overflows', () => {
    render(page(false));
    expect(measure(96, 96).hidden).toBe(true);
    expect(measure(300, 96).hidden).toBe(false);
  });

  it('opens and closes the description', () => {
    render(page(false), 'ru');
    const button = measure(300, 96);
    const box = container.querySelector('.asa-hero-description')!;
    expect(button.textContent).toBe('Читать дальше');
    button.click();
    expect(box.classList.contains('asa-hero-description--open')).toBe(true);
    expect(button.textContent).toBe('Свернуть');
    expect(button.getAttribute('aria-expanded')).toBe('true');
    // An open text no longer overflows: the button stays.
    expect(measure(300, 300).hidden).toBe(false);
    button.click();
    expect(button.textContent).toBe(t('ru').readMore);
    expect(box.classList.contains('asa-hero-description--open')).toBe(false);
  });

  it.each([
    ['the order is paid', 'arena:order_paid'],
    ['a reload brings the paid order back', 'arena:order_restored'],
  ])('drops the columns, poster and description when %s', (_when, name) => {
    render(page(false));
    widget().dispatchEvent(new CustomEvent(name, { detail: {} }));
    expect(container.classList.contains(SPLIT)).toBe(false);
    expect(container.querySelector('.asa-hero')!.classList.contains('asa-hero--paid')).toBe(true);
    expect(container.querySelector('.asa-column')!.classList.contains('asa-hero--paid')).toBe(true);
  });

  it('is removed when the container is rendered again', () => {
    render(page(false));
    renderLoading(container, 'en');
    expect(container.classList.contains(SPLIT)).toBe(false);
  });
});
