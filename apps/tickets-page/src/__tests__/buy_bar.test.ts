import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { renderEvent, renderLoading, renderPromoterPage } from '../lib/render.ts';
import { removeBuyBar } from '../lib/buy-bar.ts';
import { t } from '../lib/i18n.ts';
import type { HostedPageResponse } from '../lib/api.ts';

class FakeIntersectionObserver {
  static all: FakeIntersectionObserver[] = [];
  targets: Element[] = [];
  disconnected = false;
  constructor(
    private readonly callback: IntersectionObserverCallback,
    readonly options?: IntersectionObserverInit,
  ) {
    FakeIntersectionObserver.all.push(this);
  }
  observe(el: Element): void {
    this.targets.push(el);
  }
  unobserve(): void {}
  disconnect(): void {
    this.disconnected = true;
  }
  emit(isIntersecting: boolean): void {
    this.callback([{ isIntersecting } as IntersectionObserverEntry], this as unknown as IntersectionObserver);
  }
}

function page(): HostedPageResponse {
  return {
    org: { slug: 'arenasoldout', name: 'Arena Sold Out', logo_url: null },
    event: {
      id: '01929d0e-0e47-7000-8000-000000000301',
      slug: 'summer-festival',
      title: 'Summer Festival',
      description: 'Open-air festival.',
      short_description: null,
      image_url: null,
      poster_url: 'https://example.com/poster.jpg',
      age_rating: null,
      venue_names: [],
      first_session_at: null,
      last_session_at: null,
      first_session_timezone: null,
    },
    feed_token: 'ft_abc123',
    default_locale: 'en',
  };
}

const bar = (): HTMLElement | null => document.querySelector('.asa-buybar');
const observer = (): FakeIntersectionObserver => FakeIntersectionObserver.all.at(-1)!;
const flush = (): Promise<void> => new Promise((r) => setTimeout(r, 0));

describe('buy tickets bar', () => {
  let container: HTMLElement;

  const render = (resumingCheckout = false): HTMLElement =>
    renderEvent(container, page(), 'ru', { apiBase: '', resumingCheckout });
  const widget = (): HTMLElement => container.querySelector('arena-tickets') as HTMLElement;

  beforeEach(() => {
    FakeIntersectionObserver.all = [];
    vi.stubGlobal('IntersectionObserver', FakeIntersectionObserver);
    document.body.innerHTML = '';
    container = document.createElement('main');
    document.body.appendChild(container);
  });

  afterEach(() => {
    removeBuyBar();
    vi.unstubAllGlobals();
  });

  it('is hidden until the widget position is known, then follows it', () => {
    const section = render();
    expect(bar()!.hidden).toBe(true);
    expect(observer().targets).toEqual([section]);
    observer().emit(false);
    expect(bar()!.hidden).toBe(false);
    expect(bar()!.textContent).toBe('Купить билеты');
    observer().emit(true);
    expect(bar()!.hidden).toBe(true);
    observer().emit(false);
    expect(bar()!.hidden).toBe(false);
  });

  it('has a label in every locale', () => {
    for (const locale of ['en', 'ru', 'cs', 'he', 'es'] as const) {
      expect(t(locale).buyTickets).toBeTruthy();
    }
  });

  it.each(['data-cart-open', 'data-map-expanded', 'data-sales-closed'])('is hidden while the widget has %s', async (name) => {
    render();
    observer().emit(false);
    widget().setAttribute(name, '');
    await flush();
    expect(bar()!.hidden).toBe(true);
    widget().removeAttribute(name);
    await flush();
    expect(bar()!.hidden).toBe(false);
  });

  it.each([
    [false, 'smooth'],
    [true, 'auto'],
  ])('scrolls to the widget without touching the address (reduced motion: %s)', (reduce, behavior) => {
    vi.stubGlobal('matchMedia', () => ({ matches: reduce }));
    const section = render();
    const scroll = vi.fn();
    section.scrollIntoView = scroll;
    const before = window.location.href;
    observer().emit(false);
    bar()!.querySelector('button')!.click();
    expect(scroll).toHaveBeenCalledWith({ block: 'start', behavior });
    expect(window.location.href).toBe(before);
  });

  it('is not shown while a checkout is resumed', () => {
    vi.stubGlobal('requestAnimationFrame', () => 0);
    render(true);
    expect(bar()).toBeNull();
  });

  it('is removed once the order is paid', () => {
    render();
    widget().dispatchEvent(new CustomEvent('arena:order_paid', { detail: {} }));
    expect(bar()).toBeNull();
    expect(observer().disconnected).toBe(true);
  });

  it('is not doubled by a second render and goes with the page', () => {
    render();
    render();
    expect(document.querySelectorAll('.asa-buybar')).toHaveLength(1);
    renderLoading(container, 'ru');
    expect(bar()).toBeNull();
  });

  it('is absent on the organizer list', () => {
    const data = page();
    renderPromoterPage(
      container,
      { org: data.org, events: [{ ...data.event, feed_token: data.feed_token }], default_locale: 'en' },
      'en',
      { apiBase: '' },
    );
    expect(bar()).toBeNull();
  });
});
