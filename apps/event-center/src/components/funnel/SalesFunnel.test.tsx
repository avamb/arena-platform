// @vitest-environment jsdom
/**
 * The sales funnel block (spec 50, A7): six steps with counts and drop-off, the
 * sources, the sites with the plugin apart (their funnel starts at the chosen
 * seats), the guide-not-proof note, and the session filter.
 */
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

vi.mock("@/lib/api/endpoints", () => ({
  fetchEventFunnel: vi.fn(),
  fetchOrgFunnel: vi.fn(),
  fetchEventOutboundClicks: vi.fn().mockResolvedValue({
    event_id: "e",
    from: "2026-10-03",
    to: "2026-11-01",
    timezone: null,
    total: 0,
    visits: 0,
    share_of_visitors: null,
    by_day: [],
    by_seller: [],
    by_source: [],
  }),
}));

import { fetchEventFunnel, fetchOrgFunnel } from "@/lib/api/endpoints";
import { formatDateTime } from "@/lib/format";
import type { SalesFunnelResponse, SalesFunnelStep } from "@/lib/api/types";
import { SalesFunnel } from "@/components/funnel/SalesFunnel";
import { I18nProvider, type Locale } from "@/lib/i18n";

(
  globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }
).IS_REACT_ACT_ENVIRONMENT = true;

const roots: Root[] = [];
const ORG = "11111111-1111-4111-8111-111111111111";
const EVENT = "22222222-2222-4222-8222-222222222222";
const SESSION = "33333333-3333-4333-8333-333333333333";

const step = (
  name: string,
  count: number | null,
  share: number | null = null,
  suspect = 0,
): SalesFunnelStep => ({
  step: name,
  count,
  suspect_count: suspect,
  share_of_previous: share,
});

function funnel(over: Partial<SalesFunnelResponse> = {}): SalesFunnelResponse {
  return {
    event_id: EVENT,
    session_id: null,
    from: "2026-10-03",
    to: "2026-11-01",
    timezone: "Europe/Madrid",
    sessions: [
      {
        id: SESSION,
        start_at: "2026-12-01T23:30:00Z",
        status: "scheduled",
        timezone: "Pacific/Auckland",
      },
    ],
    steps: [
      step("view", 200, null, 12),
      step("tickets_click", 0),
      step("session_open", 100, 0.5),
      step("seats_chosen", 40, 0.4),
      step("checkout_start", 20, 0.5),
      step("accept_terms", 0),
      step("payment_open", 15, 0.75),
      step("add_payment_info", 0),
      step("paid", 10, 0.6667),
    ],
    revenue: [{ currency: "EUR", amount_minor: 54000 }],
    sources: [
      {
        utm_source: "",
        utm_campaign: "",
        steps: [step("view", 120)],
        revenue: [],
      },
      {
        utm_source: "ig",
        utm_campaign: "120210000000001",
        utm_campaign_name: "Spring sale",
        traffic_kind: "ad",
        steps: [step("view", 80), step("paid", 6)],
        revenue: [{ currency: "EUR", amount_minor: 30000 }],
      },
    ],
    sales_links: [
      {
        sales_link_id: "44444444-4444-4444-8444-444444444444",
        code: "abc2345",
        label: "Window poster",
        checkout_start: 4,
        paid: 3,
        revenue: [{ currency: "EUR", amount_minor: 9000 }],
      },
    ],
    gateway: null,
    ...over,
  } as SalesFunnelResponse;
}

beforeEach(() => {
  vi.mocked(fetchEventFunnel).mockReset();
  vi.mocked(fetchOrgFunnel).mockReset();
});
afterEach(() => {
  while (roots.length > 0) act(() => (roots.pop() as Root).unmount());
  document.body.innerHTML = "";
});

const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms));
const byId = (el: HTMLElement, id: string) =>
  el.querySelector('[data-testid="' + id + '"]') as HTMLElement;

async function mount(
  locale: Locale = "en",
  withEvent = true,
): Promise<HTMLElement> {
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });
  const el = document.createElement("div");
  document.body.appendChild(el);
  const root = createRoot(el);
  roots.push(root);
  await act(async () => {
    root.render(
      <QueryClientProvider client={client}>
        <I18nProvider locale={locale}>
          <SalesFunnel orgId={ORG} eventId={withEvent ? EVENT : undefined} />
        </I18nProvider>
      </QueryClientProvider>,
    );
    await sleep(20);
  });
  await settle(el);
  return el;
}

/** Waits until the screen stops loading (the queries need a few turns). */
async function settle(el: HTMLElement) {
  for (let i = 0; i < 40; i++) {
    await act(async () => {
      await sleep(25);
    });
    if (
      el.querySelector('[data-testid="loading"]') === null &&
      byId(el, "funnel-window") !== null
    )
      return;
  }
}

describe("the sales funnel block", () => {
  it("shows the steps with data, the transitions between them and the revenue", async () => {
    vi.mocked(fetchEventFunnel).mockResolvedValue(funnel());
    const el = await mount();
    const steps = [
      ...el.querySelectorAll(
        '[data-testid="funnel-main"] [data-testid="funnel-step"]',
      ),
    ];
    expect(steps.map((s) => s.getAttribute("data-step"))).toEqual([
      "view",
      "session_open",
      "seats_chosen",
      "checkout_start",
      "payment_open",
      "paid",
    ]);
    expect(
      steps.map(
        (s) => s.querySelector('[data-testid="funnel-count"]')?.textContent,
      ),
    ).toEqual(["200", "100", "40", "20", "15", "10"]);
    expect(el.querySelector('[data-testid="funnel-no-browser"]')).toBeNull();
    // The second step: half of the first, half dropped.
    expect(steps[1].textContent).toContain("→ 50% continued, −50% lost");
    // The first step has no transition; the optional steps without data are not drawn.
    expect(
      steps[0].querySelector('[data-testid="funnel-transition"]'),
    ).toBeNull();
    expect(steps.map((s) => s.getAttribute("data-step"))).not.toContain(
      "tickets_click",
    );
    // Bots are named apart.
    expect(steps[0].textContent).toContain("12 more look like bots");
    expect(byId(el, "funnel-revenue").textContent).toContain("540");
  });

  it("marks ad rows, links them to the ads screen and sums the views", async () => {
    vi.mocked(fetchEventFunnel).mockResolvedValue({
      ...funnel(),
      traffic_summary: { ad_views: 80, meta_unlabeled_views: 0, other_views: 120 },
    });
    const el = await mount();
    expect(byId(el, "funnel-traffic-summary").textContent).toBe(
      "From ads: 80 · Meta unlabeled: 0 · Not from ads: 120",
    );
    const kinds = [...el.querySelectorAll('[data-testid="funnel-traffic-kind"]')].map(
      (k) => k.getAttribute("data-kind"),
    );
    expect(kinds).toEqual(["ad", "other"]);
    expect(byId(el, "funnel-ads-link").getAttribute("href")).toBe(
      `/o/${ORG}/ads/overview`,
    );
  });

  it("says the counts are a guide, not proof", async () => {
    vi.mocked(fetchEventFunnel).mockResolvedValue(funnel());
    const el = await mount();
    expect(byId(el, "sales-funnel").textContent).toContain(
      "This is a guide, not proof for an advertising account",
    );
  });

  it("lists the sources with the no-campaign visits last, and the sales links", async () => {
    vi.mocked(fetchEventFunnel).mockResolvedValue(funnel());
    const el = await mount();
    const rows = [...el.querySelectorAll('[data-testid="funnel-source"]')].map(
      (r) => r.querySelector("th")?.textContent,
    );
    expect(rows).toEqual(["Instagram Ad", "Without a campaign Not an ad"]);
    expect(byId(el, "funnel-link").textContent).toContain("Window poster");
  });

  it("shows the campaign name with the raw id as a tooltip", async () => {
    vi.mocked(fetchEventFunnel).mockResolvedValue(funnel());
    const el = await mount();
    const named = el.querySelector('[data-testid="funnel-source"] span[title]');
    expect(named?.textContent).toBe("Spring sale");
    expect(named?.getAttribute("title")).toBe("120210000000001");
  });

  it("offers to refresh names only while a numeric campaign has none, and asks again with refresh_names", async () => {
    vi.mocked(fetchEventFunnel).mockResolvedValue(funnel());
    const named = await mount();
    expect(byId(named, "funnel-refresh-names")).toBeNull();
    document.body.innerHTML = "";

    const unnamed = funnel();
    unnamed.sources[1] = { ...unnamed.sources[1], utm_campaign_name: null } as never;
    vi.mocked(fetchEventFunnel).mockResolvedValueOnce(unnamed).mockResolvedValue(funnel());
    const el = await mount();
    const btn = byId(el, "funnel-refresh-names");
    expect(btn?.textContent).toBe("Refresh names");
    await act(async () => {
      btn.click();
      await sleep(30);
    });
    const last = vi.mocked(fetchEventFunnel).mock.calls.at(-1);
    expect(last?.[2]).toMatchObject({ refreshNames: true });
    expect(byId(el, "funnel-refresh-names")).toBeNull();
  });

  it("keeps the sites with the plugin apart, starting at the chosen seats", async () => {
    vi.mocked(fetchEventFunnel).mockResolvedValue(
      funnel({
        steps: [
          "view",
          "session_open",
          "seats_chosen",
          "checkout_start",
          "payment_open",
          "paid",
        ].map((n) => step(n, 0)),
        sources: [],
        sales_links: [],
        revenue: [],
        gateway: {
          steps: [
            step("seats_chosen", 10),
            step("checkout_start", 4, 0.4),
            step("paid", 2, 0.5),
          ],
          revenue: [{ currency: "EUR", amount_minor: 1000 }],
        },
      }),
    );
    const el = await mount();
    const gw = byId(el, "funnel-gateway");
    expect(gw).not.toBeNull();
    const names = [...gw.querySelectorAll('[data-testid="funnel-step"]')].map(
      (s) => s.getAttribute("data-step"),
    );
    expect(names).toEqual(["seats_chosen", "checkout_start", "paid"]);
    expect(gw.textContent).toContain("starts at the selected seats");
    // Not "nothing happened": the event has carts from the sites.
    expect(el.textContent).not.toContain("We counted no data");
  });

  it("says so when nothing was counted", async () => {
    vi.mocked(fetchEventFunnel).mockResolvedValue(
      funnel({
        steps: [
          "view",
          "session_open",
          "seats_chosen",
          "checkout_start",
          "payment_open",
          "paid",
        ].map((s) => step(s, 0)),
        sources: [],
        sales_links: [],
        revenue: [],
      }),
    );
    const el = await mount();
    expect(el.textContent).toContain("We counted no data for this period");
    expect(byId(el, "funnel-main")).toBeNull();
  });

  it("asks for one session and shows the view as unavailable", async () => {
    vi.mocked(fetchEventFunnel).mockResolvedValue(funnel());
    const el = await mount();
    vi.mocked(fetchEventFunnel).mockResolvedValue(
      funnel({
        session_id: SESSION,
        steps: [
          step("view", null),
          step("session_open", 30),
          step("seats_chosen", 12, 0.4),
          step("checkout_start", 5, 0.4167),
          step("payment_open", 4, 0.8),
          step("paid", 3, 0.75),
        ],
      }),
    );
    const select = byId(el, "funnel-session") as HTMLSelectElement;
    await act(async () => {
      select.value = SESSION;
      select.dispatchEvent(new Event("change", { bubbles: true }));
      await sleep(20);
    });
    await settle(el);
    expect(fetchEventFunnel).toHaveBeenLastCalledWith(ORG, EVENT, {
      from: "",
      to: "",
      sessionId: SESSION,
      refreshNames: false,
    });
    const first = el.querySelector(
      '[data-testid="funnel-main"] [data-testid="funnel-count"]',
    );
    expect(first?.textContent).toBe("—");
    expect(el.textContent).toContain(
      "A page view is for the event and not for one session",
    );
  });

  it("names each date on the clock of its own venue", async () => {
    vi.mocked(fetchEventFunnel).mockResolvedValue(funnel());
    const el = await mount();
    const option = el.querySelector(
      `#funnel-session option[value="${SESSION}"]`,
    ) as HTMLOptionElement;
    expect(option.textContent).toBe(
      formatDateTime("2026-12-01T23:30:00Z", "Pacific/Auckland", "en"),
    );
    expect(option.textContent).not.toBe(
      formatDateTime("2026-12-01T23:30:00Z", "UTC", "en"),
    );
  });

  it("has a today preset: one day in the venue's zone", async () => {
    vi.mocked(fetchEventFunnel).mockResolvedValue(funnel());
    const el = await mount();
    await act(async () => {
      byId(el, "funnel-preset-1").click();
      await sleep(20);
    });
    await settle(el);
    const last = vi.mocked(fetchEventFunnel).mock.calls.at(-1)?.[2];
    expect(last?.from).toBe(last?.to);
    expect(byId(el, "funnel-preset-1").textContent).toBe("Today");
  });

  it("sets the window from a preset", async () => {
    vi.mocked(fetchEventFunnel).mockResolvedValue(funnel());
    const el = await mount();
    await act(async () => {
      byId(el, "funnel-preset-7").click();
      await sleep(20);
    });
    await settle(el);
    const last = vi.mocked(fetchEventFunnel).mock.calls.at(-1)?.[2];
    expect(last?.from).toMatch(/^\d{4}-\d{2}-\d{2}$/);
    expect(last?.to).toMatch(/^\d{4}-\d{2}-\d{2}$/);
    // The days are the venue's: the event's zone is Madrid in this answer.
    expect(last?.to).toBe(
      new Intl.DateTimeFormat("en-CA", { timeZone: "Europe/Madrid" }).format(
        new Date(),
      ),
    );
    expect((byId(el, "funnel-from") as HTMLInputElement).value).toBe(
      last?.from,
    );
  });

  it("draws the optional steps when they hold data", async () => {
    vi.mocked(fetchEventFunnel).mockResolvedValue(
      funnel({
        steps: [
          step("view", 100),
          step("tickets_click", 60, 0.6),
          step("session_open", 50, 0.8333),
          step("seats_chosen", 30, 0.6),
          step("checkout_start", 20, 0.6667),
          step("accept_terms", 15, 0.75),
          step("payment_open", 12, 0.8),
          step("add_payment_info", 8, 0.6667),
          step("paid", 5, 0.625),
        ],
      }),
    );
    const el = await mount();
    const names = [
      ...el.querySelectorAll(
        '[data-testid="funnel-main"] [data-testid="funnel-step"]',
      ),
    ].map((x) => x.getAttribute("data-step"));
    expect(names).toEqual([
      "view",
      "tickets_click",
      "session_open",
      "seats_chosen",
      "checkout_start",
      "accept_terms",
      "payment_open",
      "add_payment_info",
      "paid",
    ]);
    expect(byId(el, "funnel-main").textContent).toContain('Clicked "Tickets"');
  });

  it("says the browser steps are missing on a site that sells through the plugin", async () => {
    vi.mocked(fetchEventFunnel).mockResolvedValue(
      funnel({
        steps: [
          step("view", 0),
          step("tickets_click", 0),
          step("session_open", 0),
          step("seats_chosen", 0),
          step("checkout_start", 10),
          step("accept_terms", 0),
          step("payment_open", 6, 0.6),
          step("add_payment_info", 0),
          step("paid", 3, 0.5),
        ],
        sources: [],
      }),
    );
    const el = await mount();
    const names = [
      ...el.querySelectorAll(
        '[data-testid="funnel-main"] [data-testid="funnel-step"]',
      ),
    ].map((x) => x.getAttribute("data-step"));
    expect(names).toEqual(["checkout_start", "payment_open", "paid"]);
    expect(byId(el, "funnel-no-browser").textContent).toContain(
      "No browser steps",
    );
  });

  it("hides source columns without data", async () => {
    vi.mocked(fetchEventFunnel).mockResolvedValue(funnel());
    const el = await mount();
    const heads = [
      ...el
        .querySelectorAll('[data-testid="funnel-source"]')[0]
        .closest("table")!
        .querySelectorAll("thead th"),
    ].map((h) => h.textContent);
    expect(heads).toEqual(["Source", "Campaign", "Saw the event", "Paid"]);
  });

  it("shows what was sent to Meta and GA4, with a failure named in words", async () => {
    vi.mocked(fetchEventFunnel).mockResolvedValue(
      funnel({
        deliveries: [
          {
            kind: "purchase",
            provider: "meta",
            sent: 7,
            failed: 2,
            pending: 1,
            skipped: 0,
          },
          {
            kind: "purchase",
            provider: "ga4",
            sent: 6,
            failed: 0,
            pending: 0,
            skipped: 4,
          },
          {
            kind: "odd_kind",
            provider: "meta",
            sent: 1,
            failed: 0,
            pending: 0,
            skipped: 0,
          },
        ],
      }),
    );
    const el = await mount();
    const box = byId(el, "funnel-deliveries");
    expect(box.textContent).toContain("Sending to Meta and GA4");
    const rows = [...box.querySelectorAll('[data-testid="funnel-delivery"]')];
    expect(rows.map((r) => r.getAttribute("data-kind"))).toEqual([
      "purchase",
      "odd_kind",
    ]);
    expect(rows[0].textContent).toContain("Purchase");
    expect(rows[0].textContent).toContain("⚠ 2");
    // An unknown kind is shown as it is.
    expect(rows[1].querySelector("th")?.textContent).toBe("odd_kind");
    // The skipped column appears only because something was skipped.
    expect(box.textContent).toContain("Skipped");
    expect(rows[0].textContent).toContain("GA4 4");
  });

  it("says so when nothing was sent to Meta and GA4, and has no skipped column", async () => {
    vi.mocked(fetchEventFunnel).mockResolvedValue(funnel({ deliveries: [] }));
    const el = await mount();
    expect(byId(el, "funnel-deliveries-empty").textContent).toContain(
      "No events were sent to Meta and GA4",
    );
    vi.mocked(fetchEventFunnel).mockResolvedValue(
      funnel({
        deliveries: [
          {
            kind: "purchase",
            provider: "meta",
            sent: 1,
            failed: 0,
            pending: 0,
            skipped: 0,
          },
        ],
      }),
    );
    const el2 = await mount();
    expect(byId(el2, "funnel-deliveries").textContent).not.toContain("Skipped");
  });

  it("works for the whole organization: no session picker, no box-office clicks", async () => {
    vi.mocked(fetchOrgFunnel).mockResolvedValue(
      funnel({
        event_id: null,
        sessions: [],
        timezone: "UTC",
      } as Partial<SalesFunnelResponse>),
    );
    const el = await mount("en", false);
    expect(fetchOrgFunnel).toHaveBeenLastCalledWith(ORG, { from: "", to: "", refreshNames: false });
    expect(fetchEventFunnel).not.toHaveBeenCalled();
    expect(byId(el, "funnel-session")).toBeNull();
    expect(byId(el, "funnel-main")).not.toBeNull();
    expect(el.textContent).not.toContain("Clicks to box offices");
  });

  it("speaks Russian and Spanish", async () => {
    vi.mocked(fetchEventFunnel).mockResolvedValue(funnel());
    const ru = await mount("ru");
    expect(byId(ru, "funnel-main").textContent).toContain(
      "Выбрали места или билеты",
    );
    const es = await mount("es");
    expect(byId(es, "funnel-main").textContent).toContain(
      "Eligieron asientos o entradas",
    );
  });
});
