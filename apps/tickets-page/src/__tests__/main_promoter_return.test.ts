import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

// The real wiring of main.ts for a payment return to /{org}?checkout_token=…

vi.mock('../lib/api.ts', async (importOriginal) => {
  const real = await importOriginal<typeof import('../lib/api.ts')>();
  return {
    ...real,
    fetchPromoterPage: vi.fn(async () => ({
      org: { slug: 'teatro-x', name: 'Teatro X', logo_url: null },
      default_locale: 'en',
      events: [
        {
          id: 'ev-1',
          slug: 'show',
          title: 'Show',
          description: null,
          short_description: null,
          image_url: null,
          poster_url: null,
          age_rating: null,
          venue_names: [],
          first_session_at: null,
          last_session_at: null,
          first_session_timezone: null,
          feed_token: 'ft_1',
        },
      ],
    })),
  };
});

async function startPage(search: string, hash = '') {
  const loc = {
    pathname: '/teatro-x',
    search,
    hash,
    href: `https://tickets.example/teatro-x${search}${hash}`,
    origin: 'https://tickets.example',
    replace: vi.fn(),
  };
  vi.stubGlobal('location', loc);
  await import('../main.ts');
  return loc;
}

const widgetScript = (): Element | null => document.querySelector('script[data-arena-widget]');
const card = (): Element | null => document.querySelector('a.asa-card');

describe('organizer page after a payment', () => {
  beforeEach(() => {
    vi.resetModules();
    window.sessionStorage.clear();
    document.head.innerHTML = '';
    document.body.innerHTML = '<main id="asa-main"></main>';
  });
  afterEach(() => {
    vi.unstubAllGlobals();
  });

  it('goes to the event page the token was stored for and renders nothing else', async () => {
    window.sessionStorage.setItem('arena_checkout_token:ev-1', 'ct_abc');
    const loc = await startPage('?checkout_token=ct_abc&lang=ru', '#x');
    await vi.waitFor(() =>
      expect(loc.replace).toHaveBeenCalledWith('/teatro-x/show?checkout_token=ct_abc&lang=ru#x'),
    );
    expect(card()).toBeNull();
    expect(document.querySelector('arena-tickets')).toBeNull();
    expect(widgetScript()).toBeNull();
  });

  it('shows the order status above the cards when no event matches', async () => {
    const loc = await startPage('?checkout_token=ct_abc');
    await vi.waitFor(() => expect(card()).not.toBeNull());
    expect(document.querySelector('arena-tickets')?.getAttribute('feed-token')).toBe('ft_1');
    expect(widgetScript()).not.toBeNull();
    expect(card()?.getAttribute('href')).toBe('/teatro-x/show');
    expect(loc.replace).not.toHaveBeenCalled();
  });

  it('loads no widget on an ordinary visit, only scrolls to a stored checkout', async () => {
    // jsdom has no scrollIntoView.
    const scroll = vi.fn();
    Element.prototype.scrollIntoView = scroll;
    window.sessionStorage.setItem('arena_checkout_token:ev-1', 'ct_abc');
    const loc = await startPage('');
    await vi.waitFor(() => expect(scroll).toHaveBeenCalled());
    expect(document.querySelector('arena-tickets')).toBeNull();
    expect(widgetScript()).toBeNull();
    expect(loc.replace).not.toHaveBeenCalled();
  });
});
