/**
 * The dates of an event held on several days: the heading and the cards.
 */
import { describe, expect, it } from 'vitest';

import type { HostedPageEvent, HostedPromoterPageResponse } from '../lib/api';
import type { PageLocale } from '../lib/locale';
import { formatEventWhen, renderPromoterPage } from '../lib/render';

function makeEvent(starts: string[], lastEnd: string, extra: Partial<HostedPageEvent> = {}): HostedPageEvent {
  return {
    id: '01929d0e-0e47-7000-8000-000000000501',
    slug: 'tour',
    title: 'Tour',
    description: null,
    short_description: null,
    image_url: null,
    poster_url: null,
    age_rating: null,
    venue_names: ['Hall'],
    venues: [
      { name: 'Hall', country: null, city: null, address: null, postal_code: null, timezone: 'Europe/Madrid', session_starts: starts },
    ],
    first_session_at: starts[0],
    last_session_at: lastEnd,
    first_session_timezone: 'Europe/Madrid',
    session_count: starts.length,
    feed_token: 'ft',
    ...extra,
  };
}

function render(events: HostedPageEvent[], locale: PageLocale): HTMLElement {
  const container = document.createElement('main');
  const data: HostedPromoterPageResponse = {
    org: { slug: 'org', name: 'Org', logo_url: null },
    default_locale: 'en',
    events,
  };
  renderPromoterPage(container, data, locale, { apiBase: '' });
  return container;
}

const crossMonth = makeEvent(['2099-02-27T18:00:00Z', '2099-03-04T18:00:00Z'], '2099-03-04T21:00:00Z');
const crossYear = makeEvent(['2098-12-30T18:00:00Z', '2099-01-02T18:00:00Z'], '2099-01-02T21:00:00Z');
// The last show starts on 4 March at 23:00 Madrid and ends at 07:00 the next day.
const afterMidnight = makeEvent(['2099-02-27T18:00:00Z', '2099-03-04T22:00:00Z'], '2099-03-05T06:00:00Z');

describe('the heading of an event on several days', () => {
  it('runs from the first session date to the last one', () => {
    expect(formatEventWhen(crossMonth, 'ru')).toMatch(/^27\sфевраля\s–\s4\sмарта\s2099\sг\.$/);
    expect(formatEventWhen(crossYear, 'en')).toMatch(/^30\sDecember\s2098\s–\s2\sJanuary\s2099$/);
  });

  it('takes the last START, so a show ending after midnight adds no day', () => {
    expect(formatEventWhen(afterMidnight, 'en')).toMatch(/^27\sFebruary\s–\s4\sMarch\s2099$/);
  });

  it('falls back to the end less the late-night grace without session starts', () => {
    const event = makeEvent(['2099-02-27T18:00:00Z'], '2099-03-05T00:00:00Z', { venues: undefined });
    expect(formatEventWhen(event, 'en')).toMatch(/^27\sFebruary\s–\s4\sMarch\s2099$/);
  });
});

describe('the cards of an event on several days', () => {
  const expected: Record<PageLocale, RegExp> = {
    en: /^27\sFeb\s–\s4\sMar$/,
    ru: /^27\sфевр\s–\s4\sмар$/,
    cs: /^27\.\s2\.\s–\s4\.\s3\.$/,
    he: /^27\sבפבר׳\s?–\s?4\sבמרץ$/,
    es: /^27\sfeb\s–\s4\smar$/,
  };

  for (const [locale, text] of Object.entries(expected) as [PageLocale, RegExp][]) {
    it(`names both months of a span across months (${locale})`, () => {
      // Bidi marks are invisible and differ between ICU versions.
      const container = render([crossMonth], locale);
      const day = container.querySelector('.asa-date-row__day')?.textContent?.replace(/\p{Cf}/gu, '');
      expect(day).toMatch(text);
      expect(container.querySelector('.asa-date-row__month')).toBeNull();
    });
  }

  it('names both years of a span across years', () => {
    const day = render([crossYear], 'en').querySelector('.asa-date-row__day')?.textContent;
    expect(day).toMatch(/^30\sDec\s2098\s–\s2\sJan\s2099$/);
  });

  it('keeps one month name for a span inside a month', () => {
    const event = makeEvent(['2099-02-16T18:00:00Z', '2099-02-18T22:00:00Z'], '2099-02-19T06:00:00Z');
    const container = render([event], 'ru');
    expect(container.querySelector('.asa-date-row__day')?.textContent).toBe('16–18');
    expect(container.querySelector('.asa-date-row__month')?.textContent).toBe('февр');
  });

  it('prints the same span on a poster catalog card', () => {
    const other = { ...crossYear, id: 'other', slug: 'other', poster_url: 'https://example.com/b.jpg' };
    const container = render([{ ...crossMonth, poster_url: 'https://example.com/a.jpg' }, other], 'en');
    expect(container.querySelector('.asa-card__when')?.textContent).toMatch(/^27\sFeb\s–\s4\sMar$/);
  });
});
