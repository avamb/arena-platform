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
