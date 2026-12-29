import { afterEach, describe, expect, it, beforeEach, vi } from 'vitest';
import { eventForCheckoutToken, eventIDWithOpenCheckout, renderError,renderEvent, renderLoading, renderNotFound, renderPromoterPage } from '../lib/render.ts';
import type { PromoterPageOptions } from '../lib/render.ts';
import type { HostedPageEvent, HostedPageResponse, HostedPromoterPageResponse } from '../lib/api.ts';

function freshContainer(): HTMLElement {
  const el = document.createElement('main');
  document.body.appendChild(el);
  return el;
}

beforeEach(() => {
  document.body.innerHTML = '';
  // The fixtures carry fixed dates and the page labels a past date "Took
  // place": freeze the clock so the suite does not rot as the calendar moves.
  vi.useFakeTimers({ toFake: ['Date'] });
  vi.setSystemTime(new Date('2026-09-01T12:00:00Z'));
});

afterEach(() => {
  vi.useRealTimers();
});

describe('renderNotFound', () => {
  it('renders the branded not-found state with a link home', () => {
    const container = freshContainer();
    renderNotFound(container, 'en');
    expect(container.querySelector('h1')?.textContent).toBe('Event not found');
    const link = container.querySelector('a.asa-button');
    expect(link).not.toBeNull();
    expect(link?.getAttribute('href')).toBe('/');
  });

  it('localizes the not-found copy for ru', () => {
    const container = freshContainer();
    renderNotFound(container, 'ru');
    expect(container.querySelector('h1')?.textContent).toBe('Событие не найдено');
  });

  it('localizes the not-found copy for es', () => {
    const container = freshContainer();
    renderNotFound(container, 'es');
    expect(container.querySelector('h1')?.textContent).toBe('Evento no encontrado');
  });
});

describe('renderLoading', () => {
  it('renders a status role element', () => {
    const container = freshContainer();
    renderLoading(container, 'en');
    const status = container.querySelector('[role="status"]');
    expect(status?.textContent).toBe('Loading event…');
  });
});

describe('renderError', () => {
  it('renders a retry button that invokes the callback', () => {
    const container = freshContainer();
    let retried = false;
    renderError(container, 'en', () => {
      retried = true;
    });
    const button = container.querySelector('button.asa-button');
    expect(button).not.toBeNull();
    (button as HTMLButtonElement).click();
    expect(retried).toBe(true);
  });
});

describe('renderEvent', () => {
  const sampleData: HostedPageResponse = {
    org: { slug: 'arenasoldout', name: 'Arena Sold Out', logo_url: null },
    event: {
      id: '01929d0e-0e47-7000-8000-000000000301',
      slug: 'summer-festival',
      title: 'Summer Festival 2026',
      description: 'Open-air festival.',
      short_description: 'One night, three stages.',
      image_url: null,
      poster_url: 'https://example.com/poster.jpg',
      age_rating: '16+',
      venue_names: ['Forum Karlin'],
      first_session_at: '2026-08-15T18:00:00Z',
      last_session_at: '2026-08-15T22:00:00Z',
      first_session_timezone: 'Europe/Prague',
    },
    feed_token: 'ft_abc123',
    default_locale: 'en',
  };

  it('mounts the arena-tickets widget with the right attributes', () => {
    const container = freshContainer();
    renderEvent(container, sampleData, 'en', { apiBase: 'https://api.example.com', resumingCheckout: false });

    const widget = container.querySelector('arena-tickets');
    expect(widget).not.toBeNull();
    expect(widget?.getAttribute('feed-token')).toBe('ft_abc123');
    expect(widget?.getAttribute('event-id')).toBe(sampleData.event.id);
    expect(widget?.getAttribute('locale')).toBe('en');
    expect(widget?.getAttribute('api-base')).toBe('https://api.example.com');
  });

  // The hero already shows the poster; a second, cropped copy inside the
  // widget is what buyers saw as a stray duplicate.
  it('hides the widget cover when the hero shows the poster, and keeps it otherwise', () => {
    const withPoster = freshContainer();
    renderEvent(withPoster, sampleData, 'en', { apiBase: '', resumingCheckout: false });
    expect(withPoster.querySelector('arena-tickets')?.getAttribute('cover')).toBe('hidden');

    const noPoster = freshContainer();
    renderEvent(
      noPoster,
      { ...sampleData, event: { ...sampleData.event, poster_url: null, image_url: null } },
      'en',
      { apiBase: '', resumingCheckout: false },
    );
    expect(noPoster.querySelector('arena-tickets')?.hasAttribute('cover')).toBe(false);
  });

  it('passes the es locale through to the widget locale attribute', () => {
    const container = freshContainer();
    renderEvent(container, sampleData, 'es', { apiBase: '', resumingCheckout: false });
    const widget = container.querySelector('arena-tickets');
    expect(widget?.getAttribute('locale')).toBe('es');
  });

  it('renders the hero title, description and poster image', () => {
    const container = freshContainer();
    renderEvent(container, sampleData, 'en', { apiBase: '', resumingCheckout: false });

    expect(container.querySelector('.asa-hero-title')?.textContent).toBe('Summer Festival 2026');
    expect(container.querySelector('.asa-hero-description')?.textContent).toBe('Open-air festival.');
    // The short blurb only stands in when there is no full description.
    const short = freshContainer();
    renderEvent(short, { ...sampleData, event: { ...sampleData.event, description: null } }, 'en', { apiBase: '', resumingCheckout: false });
    expect(short.querySelector('.asa-hero-description')?.textContent).toBe('One night, three stages.');
    const img = container.querySelector('.asa-hero-image') as HTMLImageElement | null;
    expect(img?.src).toBe('https://example.com/poster.jpg');
  });

  it('reveals the receipt on a multi-date event without a sale event', () => {
    const container = freshContainer();
    renderEvent(container, { ...sampleData, event: { ...sampleData.event, session_count: 3 } }, 'en',
      { apiBase: '', resumingCheckout: false });
    const widget = container.querySelector('arena-tickets')!;
    widget.dispatchEvent(new CustomEvent('arena:receipt_restored'));
    expect(container.querySelector('.asa-hero--paid')).not.toBeNull();
    expect(widget.closest('[hidden]')).toBeNull();
    expect(widget.closest('#asa-widget')).not.toBeNull();
  });

  it('marks the hero paid on arena:order_paid: image and description are hidden by class, title and meta stay, widget scrolls into view', () => {
    const container = freshContainer();
    renderEvent(container, sampleData, 'en', { apiBase: '', resumingCheckout: false });
    const hero = container.querySelector('.asa-hero') as HTMLElement;
    const wrap = container.querySelector('.asa-widget-wrap') as HTMLElement;
    const scroll = vi.fn();
    wrap.scrollIntoView = scroll;
    expect(hero.classList.contains('asa-hero--paid')).toBe(false);

    container.querySelector('arena-tickets')!.dispatchEvent(new CustomEvent('arena:order_paid', { detail: {} }));

    expect(hero.classList.contains('asa-hero--paid')).toBe(true);
    // The elements the CSS hides under .asa-hero--paid are still the hero's children; title and meta are not among them.
    expect(hero.querySelector('.asa-hero-image')).not.toBeNull();
    expect(hero.querySelector('.asa-hero-description')).not.toBeNull();
    expect(hero.querySelector('.asa-hero-title')?.textContent).toBe('Summer Festival 2026');
    expect(hero.querySelector('.asa-hero-meta')).not.toBeNull();
    expect(scroll).toHaveBeenCalledWith(expect.objectContaining({ block: 'start' }));
  });

  it('prints the date with a 24-hour time in the venue zone for a one-session event', () => {
    const container = freshContainer();
    renderEvent(container, sampleData, 'en', { apiBase: '', resumingCheckout: false });
    // 18:00Z on 15 August is 20:00 in Prague; English reads day-first, 24h.
    expect(container.querySelector('.asa-hero-meta')?.textContent).toBe('Saturday, 15 August 2026 at 20:00 · Forum Karlin · 16+');
  });

  it('marks only the date and time of the heading line as strong', () => {
    const container = freshContainer();
    renderEvent(container, sampleData, 'en', { apiBase: '', resumingCheckout: false });
    const when = container.querySelector('.asa-hero-meta > strong.asa-hero-when');
    expect(when?.textContent).toBe('Saturday, 15 August 2026 at 20:00');
  });

  it('prints the doors-open time after the start for a one-session event', () => {
    const container = freshContainer();
    renderEvent(
      container,
      { ...sampleData, event: { ...sampleData.event, first_session_doors_at: '2026-08-15T17:30:00Z' } },
      'ru',
      { apiBase: '', resumingCheckout: false },
    );
    // 17:30Z is 19:30 in Prague.
    expect(container.querySelector('.asa-hero-meta')?.textContent).toContain('20:00 · Вход с 19:30 · Forum Karlin');
  });

  it('leaves the doors time out when the event has several sessions', () => {
    const container = freshContainer();
    renderEvent(
      container,
      { ...sampleData, event: { ...sampleData.event, session_count: 2, first_session_doors_at: '2026-08-15T17:30:00Z' } },
      'en',
      { apiBase: '', resumingCheckout: false },
    );
    expect(container.querySelector('.asa-hero-meta')?.textContent).not.toContain('Doors open');
  });

  it('prints the date without a time when the event has several sessions', () => {
    const container = freshContainer();
    renderEvent(
      container,
      {
        ...sampleData,
        event: {
          ...sampleData.event,
          first_session_at: '2026-12-19T10:00:00Z',
          last_session_at: '2026-12-19T12:30:00Z',
          first_session_timezone: 'Europe/Madrid',
          session_count: 2,
        },
      },
      'ru',
      { apiBase: '', resumingCheckout: false },
    );
    const meta = container.querySelector('.asa-hero-meta')?.textContent ?? '';
    expect(meta).toContain('19 декабря 2026');
    expect(meta).not.toMatch(/\d{1,2}:\d{2}/);
  });

  it('prints a multi-day event as a span of dates', () => {
    const container = freshContainer();
    renderEvent(
      container,
      {
        ...sampleData,
        event: { ...sampleData.event, first_session_at: '2026-10-16T10:00:00Z', last_session_at: '2026-10-18T20:00:00Z', first_session_timezone: 'Europe/Madrid' },
      },
      'en',
      { apiBase: '', resumingCheckout: false },
    );
    const meta = container.querySelector('.asa-hero-meta')?.textContent ?? '';
    expect(meta.startsWith('16')).toBe(true);
    expect(meta).toContain('18 October 2026');
    expect(meta).not.toMatch(/\d{1,2}:\d{2}/);
  });

  it('renders a back link to the org promoter page', () => {
    const container = freshContainer();
    renderEvent(container, sampleData, 'en', { apiBase: '', resumingCheckout: false });

    const back = container.querySelector('a.asa-back-link') as HTMLAnchorElement | null;
    expect(back).not.toBeNull();
    expect(back?.getAttribute('href')).toBe('/arenasoldout');
    expect(back?.textContent).toContain('All dates');
  });

  it('preserves the query string except the checkout token on the back link', () => {
    const originalSearch = window.location.search;
    window.history.replaceState(null, '', '/arenasoldout/summer-festival?lang=ru&checkout_token=order');
    const container = freshContainer();
    renderEvent(container, sampleData, 'ru', { apiBase: '', resumingCheckout: false });
    const back = container.querySelector('a.asa-back-link') as HTMLAnchorElement | null;
    expect(back?.getAttribute('href')).toBe('/arenasoldout?lang=ru');
    window.history.replaceState(null, '', '/' + originalSearch);
  });
});

describe('renderPromoterPage', () => {
  function pageOptions(): PromoterPageOptions {
    return { apiBase: 'https://api.example.com' };
  }

  const eventWithPoster: HostedPageEvent = {
    id: '01929d0e-0e47-7000-8000-000000000401',
    slug: 'masterclass-day-1',
    title: 'Master Class — Day 1',
    description: null,
    short_description: 'An intensive one-day acting workshop.',
    image_url: null,
    poster_url: 'https://example.com/day1.jpg',
    age_rating: null,
    venue_names: ['Studio A'],
    // Far in the future: the page marks a past event, and a real 2026 date
    // rotted this suite the day after it (2026-10-02).
    first_session_at: '2099-10-01T17:00:00Z',
    last_session_at: '2099-10-01T20:00:00Z',
    first_session_timezone: 'Europe/Prague',
    feed_token: 'ft_abc123',
  };

  const eventWithoutPoster: HostedPageEvent = {
    id: '01929d0e-0e47-7000-8000-000000000402',
    slug: 'masterclass-day-2',
    title: 'Master Class — Day 2',
    description: null,
    short_description: null,
    image_url: null,
    poster_url: null,
    age_rating: null,
    venue_names: [],
    first_session_at: null,
    last_session_at: null,
    first_session_timezone: null,
    feed_token: 'ft_abc123',
  };

  const sampleData: HostedPromoterPageResponse = {
    org: { slug: 'masterclassteatro', name: 'Master Class Teatro', logo_url: 'https://example.com/logo.png' },
    default_locale: 'en',
    events: [eventWithPoster, eventWithoutPoster],
  };

  it('renders the org name and logo', () => {
    const container = freshContainer();
    renderPromoterPage(container, sampleData, 'en', pageOptions());
    expect(container.querySelector('.asa-promoter-title')?.textContent).toBe('Master Class Teatro');
    const logo = container.querySelector('.asa-promoter-logo') as HTMLImageElement | null;
    expect(logo?.src).toBe('https://example.com/logo.png');
  });

  // One event, one shared poster or none: always cards, nothing to buy here.
  it.each([
    ['one event', [eventWithPoster]],
    ['a tour with one poster', [eventWithPoster, { ...eventWithoutPoster, poster_url: eventWithPoster.poster_url }]],
    ['no poster at all', [eventWithoutPoster]],
  ])('renders cards and no widget for %s', (_name, events) => {
    const container = freshContainer();
    renderPromoterPage(container, { ...sampleData, events }, 'en', pageOptions());
    expect(container.querySelectorAll('a.asa-card').length).toBe(events.length);
    expect(container.querySelector('arena-tickets')).toBeNull();
    // The only pictures are the logo and the cards' own posters.
    expect(container.querySelector('.asa-promoter-header img:not(.asa-promoter-logo)')).toBeNull();
    expect(container.textContent).not.toContain('An intensive one-day acting workshop.');
  });

  it('tells the cards of a tour apart by date and city', () => {
    const venue = { name: 'Studio A', country: null, city: 'Prague', address: null, postal_code: null, timezone: null, session_starts: [] };
    const container = freshContainer();
    renderPromoterPage(
      container,
      {
        ...sampleData,
        events: [
          { ...eventWithPoster, venues: [venue, { ...venue }] },
          { ...eventWithPoster, id: 'b', slug: 'b', venue_names: ['Brno Hall'], venues: [{ ...venue, name: 'Brno Hall', city: 'Brno' }] },
          { ...eventWithPoster, id: 'c', slug: 'c', venue_names: [], venues: [{ ...venue, city: 'Ostrava' }] },
        ],
      },
      'en',
      pageOptions(),
    );
    const lines = Array.from(container.querySelectorAll('.asa-card__venue'), (el) => el.textContent);
    expect(lines).toEqual(['Studio A · Prague', 'Brno Hall', 'Ostrava']);
  });

  describe('cards', () => {
    const otherShow: HostedPageEvent = {
      ...eventWithPoster,
      id: '01929d0e-0e47-7000-8000-000000000403',
      slug: 'one-night-reading',
      title: 'One-night reading',
      poster_url: 'https://example.com/reading.jpg',
      first_session_at: '2026-11-17T18:30:00Z',
      last_session_at: '2026-11-17T20:30:00Z',
      first_session_timezone: 'Europe/Madrid',
    };
    const catalog: HostedPromoterPageResponse = {
      ...sampleData,
      org: { slug: 'actorre', name: 'Actorre', logo_url: null },
      events: [eventWithPoster, otherShow],
    };

    it('renders one poster card per event, each linking to its own page', () => {
      const container = freshContainer();
      renderPromoterPage(container, catalog, 'en', pageOptions());
      const cards = container.querySelectorAll('a.asa-card');
      expect(cards.length).toBe(2);
      expect(cards[0].getAttribute('href')).toBe('/actorre/masterclass-day-1');
      expect(cards[1].getAttribute('href')).toBe('/actorre/one-night-reading');
      expect((cards[1].querySelector('img') as HTMLImageElement).src).toBe('https://example.com/reading.jpg');
      expect(cards[1].querySelector('.asa-card__title')?.textContent).toBe('One-night reading');
      expect(cards[1].querySelector('.asa-card__venue')?.textContent).toBe('Studio A');
      expect(cards[1].querySelector('.asa-card__cta')?.textContent).toBe('Tickets');
    });

    it('drops checkout_token from card links and keeps every other parameter', () => {
      window.history.replaceState(null, '', '/actorre?utm_source=ig&checkout_token=ct_x&fbclid=F1&lang=ru&promo=CAT&session=s1');
      const container = freshContainer();
      renderPromoterPage(container, catalog, 'en', pageOptions());
      expect(container.querySelector('a.asa-card')?.getAttribute('href')).toBe(
        '/actorre/masterclass-day-1?utm_source=ig&fbclid=F1&lang=ru&promo=CAT&session=s1',
      );
      window.history.replaceState(null, '', '/');
    });

    it('shows the date and time in the venue time zone, and keeps the language query', () => {
      const container = freshContainer();
      window.history.replaceState(null, '', '/actorre?lang=ru');
      renderPromoterPage(container, catalog, 'en', pageOptions());
      const card = container.querySelectorAll('a.asa-card')[1];
      expect(card.querySelector('.asa-card__when')?.textContent).toBe('17 Nov · Tue 19:30');
      expect(card.getAttribute('href')).toBe('/actorre/one-night-reading?lang=ru');
      window.history.replaceState(null, '', '/');
    });

    it('offers no tickets on a show that has already happened', () => {
      const container = freshContainer();
      renderPromoterPage(
        container,
        { ...catalog, events: [{ ...otherShow, first_session_at: '2020-01-01T10:00:00Z', last_session_at: '2020-01-01T12:00:00Z' }, eventWithPoster] },
        'en',
        pageOptions(),
      );
      const past = container.querySelector('.asa-card-item--past');
      expect(past?.querySelector('.asa-card__cta')?.textContent).toBe('Took place');
    });

    it('headings the list with the localized choose-an-event prompt', () => {
      const container = freshContainer();
      renderPromoterPage(container, catalog, 'ru', pageOptions());
      expect(container.querySelector('.asa-dates__head')?.textContent).toBe('Выберите событие');
    });
  });

  it('shows the weekday but no clock time on a date with several sessions', () => {
    const container = freshContainer();
    renderPromoterPage(
      container,
      {
        ...sampleData,
        events: [
          {
            ...eventWithPoster,
            // 11:00 and 12:30 the same day: the event page names the times.
            first_session_at: '2026-12-19T10:00:00Z',
            last_session_at: '2026-12-19T12:30:00Z',
            first_session_timezone: 'Europe/Madrid',
            session_count: 2,
          },
        ],
      },
      'en',
      pageOptions(),
    );
    expect(container.querySelector('.asa-card__when')?.textContent).toBe('19 Dec · Sat');
  });

  it('keeps a show that runs past midnight on the evening it starts', () => {
    const container = freshContainer();
    renderPromoterPage(
      container,
      {
        ...sampleData,
        events: [
          {
            ...eventWithPoster,
            // 21:00–01:00 Madrid: one evening, not "19–20".
            first_session_at: '2026-12-19T20:00:00Z',
            last_session_at: '2026-12-20T00:00:00Z',
            first_session_timezone: 'Europe/Madrid',
          },
        ],
      },
      'en',
      pageOptions(),
    );
    expect(container.querySelector('.asa-card__when')?.textContent).toBe('19 Dec · Sat 21:00');
  });

  it('shows a multi-day event as a span of days with no single start time', () => {
    const container = freshContainer();
    renderPromoterPage(
      container,
      {
        ...sampleData,
        events: [
          {
            ...eventWithPoster,
            first_session_at: '2026-10-16T10:00:00Z',
            last_session_at: '2026-10-18T20:00:00Z',
          },
        ],
      },
      'en',
      pageOptions(),
    );
    expect(container.querySelector('.asa-card__when')?.textContent).toBe('16–18 Oct');
  });

  it('offers no tickets on a date that has already happened', () => {
    const container = freshContainer();
    renderPromoterPage(
      container,
      {
        ...sampleData,
        events: [
          {
            ...eventWithPoster,
            first_session_at: '2020-03-01T17:00:00Z',
            last_session_at: '2020-03-01T20:00:00Z',
          },
        ],
      },
      'en',
      pageOptions(),
    );
    const card = container.querySelector('.asa-card-item--past');
    expect(card?.querySelector('.asa-card__cta')?.textContent).toBe('Took place');
    expect(container.querySelector('arena-tickets')).toBeNull();
  });

  it('heads the cards only when there is a choice of events to make', () => {
    const many = freshContainer();
    renderPromoterPage(many, sampleData, 'en', pageOptions());
    expect(many.querySelector('.asa-dates__head')?.textContent).toBe('Choose an event');

    const one = freshContainer();
    renderPromoterPage(one, { ...sampleData, events: [eventWithPoster] }, 'en', pageOptions());
    expect(one.querySelector('.asa-dates__head')).toBeNull();
    expect(one.querySelectorAll('a.asa-card').length).toBe(1);
  });

  // The return URL of a payment carries no event id.
  describe('returning from the payment page', () => {
    function storageWith(entries: Record<string, string>): Storage {
      return {
        getItem: (k: string) => entries[k] ?? null,
      } as unknown as Storage;
    }

    it('finds the event whose checkout the widget left open', () => {
      const storage = storageWith({
        [`arena_checkout_token:${eventWithoutPoster.id}`]: 'ct_abc',
      });
      expect(eventIDWithOpenCheckout(sampleData.events, storage)).toBe(eventWithoutPoster.id);
    });

    it('finds nothing when no checkout is open, and survives unusable storage', () => {
      expect(eventIDWithOpenCheckout(sampleData.events, storageWith({}))).toBeNull();
      expect(eventIDWithOpenCheckout(sampleData.events, null)).toBeNull();
      const throwing = {
        getItem: () => {
          throw new Error('blocked');
        },
      } as unknown as Storage;
      expect(eventIDWithOpenCheckout(sampleData.events, throwing)).toBeNull();
    });

    it('matches a returned token only to the event it was stored under', () => {
      const storage = storageWith({ [`arena_checkout_token:${eventWithoutPoster.id}`]: 'ct_abc' });
      expect(eventForCheckoutToken(sampleData.events, 'ct_abc', storage)?.slug).toBe('masterclass-day-2');
      expect(eventForCheckoutToken(sampleData.events, 'ct_other', storage)).toBeNull();
      expect(eventForCheckoutToken(sampleData.events, 'ct_abc', null)).toBeNull();
    });

    it('shows one widget above the cards for a return token, without an event id', () => {
      const container = freshContainer();
      renderPromoterPage(container, sampleData, 'ru', { ...pageOptions(), returnToken: 'ct_abc' });
      const widgets = container.querySelectorAll('arena-tickets');
      expect(widgets.length).toBe(1);
      const widget = widgets[0];
      expect(widget.getAttribute('feed-token')).toBe('ft_abc123');
      expect(widget.getAttribute('locale')).toBe('ru');
      expect(widget.getAttribute('api-base')).toBe('https://api.example.com');
      expect(widget.getAttribute('materials')).toBe('hidden');
      expect(widget.hasAttribute('status-only')).toBe(true);
      expect(widget.hasAttribute('event-id')).toBe(false);
      const cards = container.querySelector('.asa-dates')!;
      expect(widget.compareDocumentPosition(cards) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    });

    it('takes the "My tickets" feed token when there is no event', () => {
      const container = freshContainer();
      renderPromoterPage(
        container,
        { ...sampleData, events: [], my_tickets: { feed_token: 'ft_mine' } },
        'en',
        { ...pageOptions(), returnToken: 'ct_abc' },
      );
      expect(container.querySelector('arena-tickets')?.getAttribute('feed-token')).toBe('ft_mine');
    });

    it('scrolls their card into view', () => {
      const container = freshContainer();
      const scrolled: Element[] = [];
      const original = Element.prototype.scrollIntoView;
      Element.prototype.scrollIntoView = function scrollIntoViewStub(this: Element) {
        scrolled.push(this);
      };
      const frames: FrameRequestCallback[] = [];
      const originalRaf = window.requestAnimationFrame;
      window.requestAnimationFrame = ((cb: FrameRequestCallback) => {
        frames.push(cb);
        return 0;
      }) as typeof window.requestAnimationFrame;

      try {
        const options = pageOptions();
        options.openEventID = eventWithoutPoster.id;
        renderPromoterPage(container, sampleData, 'en', options);
        for (const cb of frames) cb(0);
      } finally {
        Element.prototype.scrollIntoView = original;
        window.requestAnimationFrame = originalRaf;
      }

      expect(scrolled.length).toBe(1);
      expect(scrolled[0].querySelector('.asa-card__title')?.textContent).toBe(eventWithoutPoster.title);
    });

    it('scrolls nothing when the id names no date on the page', () => {
      const container = freshContainer();
      const scrolled: Element[] = [];
      const original = Element.prototype.scrollIntoView;
      Element.prototype.scrollIntoView = function scrollIntoViewStub(this: Element) {
        scrolled.push(this);
      };
      try {
        const options = pageOptions();
        options.openEventID = 'not-on-this-page';
        renderPromoterPage(container, sampleData, 'en', options);
      } finally {
        Element.prototype.scrollIntoView = original;
      }
      expect(scrolled).toEqual([]);
    });
  });

  it('renders the localized empty state when there are no events', () => {
    const container = freshContainer();
    renderPromoterPage(container, { ...sampleData, events: [] }, 'en', pageOptions());
    expect(container.querySelector('.asa-state--empty h2')?.textContent).toBe('No upcoming dates yet');
    expect(container.querySelectorAll('a.asa-card').length).toBe(0);
  });

  it('localizes the empty state for es', () => {
    const container = freshContainer();
    renderPromoterPage(container, { ...sampleData, events: [] }, 'es', pageOptions());
    expect(container.querySelector('.asa-state--empty h2')?.textContent).toBe('Aún no hay fechas próximas');
  });
});
