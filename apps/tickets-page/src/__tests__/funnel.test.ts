import { describe, expect, it, vi } from 'vitest';
import { funnelBody, funnelURL, funnelViewBody, isTicketsClickTarget, trackFunnelTicketsClick, trackFunnelView } from '../lib/track.ts';

// The hosted page's share of the buyer funnel (spec 50, stage A7): one anonymous
// `view` beacon naming the event by its address. The widget inside the page
// sends session_open and seats_chosen itself (funnel="hosted_page").

const ctx = { apiBase: 'https://api.example/', slug: 'acme', eventSlug: 'spring-gala', search: '?utm_source=ig&utm_campaign=spring&x=1' };

describe('funnel view beacon', () => {
  it('names the page by its address and carries only the two utm values', () => {
    expect(JSON.parse(funnelViewBody(ctx))).toEqual({
      page: { slug: 'acme', event_slug: 'spring-gala' },
      step: 'view',
      surface: 'hosted_page',
      utm_source: 'ig',
      utm_campaign: 'spring',
    });
  });

  it('files the view under the surface it is given', () => {
    expect(JSON.parse(funnelViewBody(ctx, 'tickets_page')).surface).toBe('tickets_page');
    expect(JSON.parse(funnelViewBody(ctx)).surface).toBe('hosted_page');
  });

  it('leaves the utm out when the address has none', () => {
    const body = JSON.parse(funnelViewBody({ ...ctx, search: '' }));
    expect(Object.keys(body).sort()).toEqual(['page', 'step', 'surface']);
  });

  it('builds the URL without a double slash', () => {
    expect(funnelURL(ctx)).toBe('https://api.example/v1/public/funnel');
    expect(funnelURL({ apiBase: '' })).toBe('/v1/public/funnel');
  });

  it('posts once, without credentials, and survives a failing request', async () => {
    const fetchMock = vi.fn(() => Promise.reject(new Error('offline')));
    expect(() => trackFunnelView(ctx, 'hosted_page', fetchMock as unknown as typeof fetch)).not.toThrow();
    expect(fetchMock).toHaveBeenCalledTimes(1);
    const [url, init] = fetchMock.mock.calls[0] as unknown as [string, RequestInit];
    expect(url).toBe('https://api.example/v1/public/funnel');
    expect(init.method).toBe('POST');
    expect(init.credentials).toBe('omit');
    expect(init.keepalive).toBe(true);
    await Promise.resolve();
  });

  it('survives a fetch that throws', () => {
    const throwing = vi.fn(() => {
      throw new Error('blocked');
    });
    expect(() => trackFunnelView(ctx, 'hosted_page', throwing as unknown as typeof fetch)).not.toThrow();
  });
});

describe('funnel tickets_click step', () => {
  it('has the same body as the view step, only the step name differs', () => {
    expect(JSON.parse(funnelBody('tickets_click', ctx))).toEqual({
      page: { slug: 'acme', event_slug: 'spring-gala' },
      step: 'tickets_click',
      surface: 'hosted_page',
      utm_source: 'ig',
      utm_campaign: 'spring',
    });
    expect(JSON.parse(funnelBody('view', ctx))).toEqual({ ...JSON.parse(funnelBody('tickets_click', ctx)), step: 'view' });
  });

  it('posts once to the funnel endpoint, anonymously, with the utm pair and no cookie', () => {
    const fetchMock = vi.fn(() => Promise.resolve(new Response(null, { status: 204 })));
    trackFunnelTicketsClick(ctx, 'hosted_page', fetchMock as unknown as typeof fetch);
    expect(fetchMock).toHaveBeenCalledTimes(1);
    const [url, init] = fetchMock.mock.calls[0] as unknown as [string, RequestInit];
    expect(url).toBe('https://api.example/v1/public/funnel');
    expect(init.method).toBe('POST');
    expect(init.credentials).toBe('omit');
    expect(init.keepalive).toBe(true);
    expect(JSON.parse(String(init.body)).step).toBe('tickets_click');
  });

  it('survives a failing request', () => {
    const throwing = vi.fn(() => {
      throw new Error('blocked');
    });
    expect(() => trackFunnelTicketsClick(ctx, 'hosted_page', throwing as unknown as typeof fetch)).not.toThrow();
  });

  it('recognises the ticket-selection elements and nothing else', () => {
    document.body.innerHTML =
      '<a id="c" data-asa-tickets-click="1" href="/x"><span id="in">Buy</span></a>' +
      '<a id="w" href="#asa-widget">Tickets</a>' +
      '<a id="p" href="https://tickets.other.example/e/1">Other</a>' +
      '<button id="b">Other</button>';
    const at = (id: string) => document.getElementById(id);
    expect(isTicketsClickTarget(at('c'))).toBe(true);
    expect(isTicketsClickTarget(document.getElementById('in'))).toBe(true);
    expect(isTicketsClickTarget(at('w'))).toBe(true);
    expect(isTicketsClickTarget(at('p'))).toBe(false);
    expect(isTicketsClickTarget(at('b'))).toBe(false);
    expect(isTicketsClickTarget(null)).toBe(false);
    document.body.innerHTML = '';
  });
});
