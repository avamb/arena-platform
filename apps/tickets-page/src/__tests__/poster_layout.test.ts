import { beforeEach, describe, expect, it } from 'vitest';
import { renderEvent, renderLoading } from '../lib/render.ts';
import type { HostedPageResponse } from '../lib/api.ts';

const CLASS = 'asa-main--poster';

function page(poster: string | null): HostedPageResponse {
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
      venue_names: [],
      first_session_at: null,
      last_session_at: null,
      first_session_timezone: null,
    },
    feed_token: 'ft_abc123',
    default_locale: 'en',
  };
}

function render(container: HTMLElement, poster: string | null): void {
  renderEvent(container, page(poster), 'en', { apiBase: '', resumingCheckout: false });
}

describe('two-column poster layout modifier', () => {
  let container: HTMLElement;

  beforeEach(() => {
    document.body.innerHTML = '';
    container = document.createElement('main');
    document.body.appendChild(container);
  });

  it('is set on the container when the event has a poster', () => {
    render(container, 'https://example.com/poster.jpg');
    expect(container.classList.contains(CLASS)).toBe(true);
  });

  it('is absent without a poster', () => {
    render(container, null);
    expect(container.classList.contains(CLASS)).toBe(false);
  });

  it('asks the widget for the wide layout only with a poster', () => {
    render(container, 'https://example.com/poster.jpg');
    expect(container.querySelector('arena-tickets')!.getAttribute('layout')).toBe('wide');
    render(container, null);
    expect(container.querySelector('arena-tickets')!.hasAttribute('layout')).toBe(false);
  });

  it('is removed when the order is paid', () => {
    render(container, 'https://example.com/poster.jpg');
    container.querySelector('arena-tickets')!.dispatchEvent(new CustomEvent('arena:order_paid', { detail: {} }));
    expect(container.classList.contains(CLASS)).toBe(false);
  });

  it('is removed when the container is rendered again', () => {
    render(container, 'https://example.com/poster.jpg');
    renderLoading(container, 'en');
    expect(container.classList.contains(CLASS)).toBe(false);
  });
});

describe('poster ratio of the desktop layout', () => {
  const PROPERTY = '--asa-poster-ratio';
  let container: HTMLElement;

  beforeEach(() => {
    document.body.innerHTML = '';
    container = document.createElement('main');
    document.body.appendChild(container);
    render(container, 'https://example.com/poster.jpg');
  });

  function image(): HTMLImageElement {
    return container.querySelector<HTMLImageElement>('.asa-hero-image')!;
  }

  function load(img: HTMLImageElement, width: number, height: number): void {
    Object.defineProperty(img, 'naturalWidth', { value: width, configurable: true });
    Object.defineProperty(img, 'naturalHeight', { value: height, configurable: true });
    img.dispatchEvent(new Event('load'));
  }

  const ratio = (): string => container.style.getPropertyValue(PROPERTY);

  it('is set from the picture when it loads', () => {
    expect(ratio()).toBe('');
    load(image(), 1600, 800);
    expect(ratio()).toBe('0.5');
  });

  it('is capped at 1.5', () => {
    load(image(), 400, 1200);
    expect(ratio()).toBe('1.5');
  });

  it('ignores zero sizes', () => {
    load(image(), 0, 800);
    load(image(), 800, 0);
    expect(ratio()).toBe('');
  });

  it('is cleared on re-render and a late load of the old picture is ignored', () => {
    const old = image();
    load(old, 800, 800);
    expect(ratio()).toBe('1');
    render(container, 'https://example.com/other.jpg');
    expect(ratio()).toBe('');
    load(old, 800, 800);
    expect(ratio()).toBe('');
  });
});
