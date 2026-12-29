import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { CATALOGS, LOCALES } from "@/lib/i18n";
import { en, type MessageKey } from "@/lib/i18n/en";
import { eventCardLayout, type ItemId, type ItemRights } from "@/lib/eventActions";
import { EVENT_STATUSES, statusActions, type StatusAction } from "@/lib/eventStatus";
import { navGroups } from "@/lib/navMenu";
import { CARD_HELP, ITEM_HELP, STATUS_HELP, helpLineId, helpLineIds, screenHelp, type NavContext } from "@/lib/screenHelp";

const ACTIONS: Exclude<ItemId, "status">[] = [
  "edit", "translations", "sample", "orders", "csv", "guests", "funnel", "qr", "promo", "invitations", "links",
  "totals", "pageStats", "poster", "sessions", "salesSwitch", "controllers", "scannerPrivacy", "materials", "emailNote", "referral", "shopOffers",
];
const STATUS: StatusAction[] = ["publish", "off", "archive", "delete"];

function person(denied: string[] = []): NavContext {
  return { access: { can: (p) => !denied.includes(p) }, shopMode: "full", orgCount: 2 };
}

it.each(LOCALES)("explains archiving a draft and its finality in %s", (locale) => {
  const [visibility, sold, final] = {
    en: ["will not see", "If tickets have already been sold", "cannot restore"],
    ru: ["не увидят", "Если билеты уже проданы", "Вернуть мероприятие из архива нельзя"],
    uk: ["не побачать", "Якщо квитки вже продано", "Повернути захід з архіву не можна"],
    es: ["no verán", "Si ya se han vendido entradas", "No se puede recuperar"],
  }[locale];
  const messages = CATALOGS[locale];
  expect(messages["eventStatus.archive.explain"]).toContain(visibility);
  expect(messages["eventStatus.archive.explain"]).toContain(sold);
  expect(messages[STATUS_HELP.archive.text]).toContain(final);
});

const owner = person();
const manager = person(["org.update", "billing.read", "membership.read"]);
const noOrders = person(["order.read"]);
const nobody = person(["order.read", "refund.read"]);

/** The same flags the event screen computes from `access.can`. */
function rights(can: (p: string) => boolean, status: string): ItemRights {
  const sales = can("order.read");
  const csv = sales && can("session.read");
  const canStatus = { canPublish: can("event.publish"), canDelete: can("event.delete") };
  return {
    edit: can("event.update"),
    translations: can("event.update"),
    sample: can("session.read"),
    orders: sales,
    csv,
    guests: csv,
    funnel: can("report.read"),
    qr: can("sales_link.manage"),
    promo: can("promo.read"),
    invitations: can("complimentary.read"),
    links: can("sales_link.read"),
    totals: sales,
    pageStats: can("event.read"),
    poster: true,
    sessions: sales || can("session.read"),
    controllers: can("scanner_pass.manage"),
    scannerPrivacy: can("scanner_pass.manage"),
    salesSwitch: can("session.read"),
    materials: true,
    emailNote: can("event.update"),
    shopOffers: can("event.update") && can("shop.read"),
    referral: can("promo.read"),
    status: statusActions(status, canStatus).length > 0,
  };
}

function card(p: NavContext, status = "published") {
  return { event: { status }, rights: rights(p.access.can, status), status: { canPublish: p.access.can("event.publish"), canDelete: p.access.can("event.delete") } };
}

describe("screen help: every item has a line in every language", () => {
  beforeEach(() => vi.stubEnv("VITE_FEATURE_WIZARD", "1"));
  afterEach(() => vi.unstubAllEnvs());

  const texts = (key: MessageKey): string[] => LOCALES.map((l) => CATALOGS[l][key]);

  it("every item of navMenu.ts has a description", () => {
    const entries = navGroups(owner.access, "full", 2).flatMap((g) => g.items);
    expect(entries.length).toBeGreaterThan(15);
    for (const e of entries) {
      const key = ITEM_HELP[e.id];
      expect(key, `no help line for the menu item ${e.id}`).toBeDefined();
      for (const l of LOCALES) expect(CATALOGS[l][key as MessageKey]?.trim().length, `${l} ${key}`).toBeGreaterThan(0);
    }
    // No stale line either.
    expect(Object.keys(ITEM_HELP).sort()).toEqual(entries.map((e) => e.id).sort());
  });

  it("every item of the event card (button or block) and every status button has a description and a name", () => {
    const seen = new Set<ItemId>();
    const all = Object.fromEntries([...ACTIONS, "status"].map((a) => [a, true])) as ItemRights;
    for (const status of [...EVENT_STATUSES, "published"]) {
      for (const s of eventCardLayout({ status }, all).sections) s.items.forEach((a) => seen.add(a));
    }
    expect([...seen].sort()).toEqual([...ACTIONS, "status"].sort());
    expect(Object.keys(CARD_HELP).sort()).toEqual([...ACTIONS].sort());
    for (const a of ACTIONS) for (const k of [CARD_HELP[a].text, CARD_HELP[a].label]) expect(texts(k).every((x) => x.trim() !== ""), `${a} ${k}`).toBe(true);

    const buttons = new Set(EVENT_STATUSES.flatMap((s) => statusActions(s, { canPublish: true, canDelete: true })));
    expect([...buttons].sort()).toEqual([...STATUS].sort());
    for (const a of STATUS) for (const k of [STATUS_HELP[a].text, STATUS_HELP[a].label]) expect(texts(k).every((x) => x.trim() !== ""), `${a} ${k}`).toBe(true);
  });

  it("the texts keep the house rules: English source, no semicolon, the glossary", () => {
    const keys = (Object.keys(en) as MessageKey[]).filter((k) => k.startsWith("screenHelp."));
    expect(keys.length).toBeGreaterThan(30);
    for (const k of keys) {
      expect(en[k].includes(";"), k).toBe(false);
      expect(/\b(customer|email|letter|tier|hall|photo|promoter)s?\b/i.test(en[k]), k).toBe(false);
    }
  });
});

describe("screen help: lines follow what the person sees", () => {
  beforeEach(() => vi.stubEnv("VITE_FEATURE_WIZARD", "1"));
  afterEach(() => vi.unstubAllEnvs());

  it("events list: the owner and the manager read the same lines, in the order of the menu", () => {
    for (const p of [owner, manager]) {
      const h = screenHelp("events", p);
      expect(h && helpLineIds(h)).toEqual(["nav-new-event", "menu-events", "nav-summary", "nav-series", "nav-org-funnel"]);
      expect(h?.back).toEqual(["nav.events"]);
    }
  });

  it("a role that cannot create events does not read about the Add event button", () => {
    const h = screenHelp("events", person(["import.bil24_session"]));
    expect(h && helpLineIds(h)).toEqual(["menu-events", "nav-summary", "nav-series", "nav-org-funnel"]);
  });

  it("orders: the list is for order.read, the refunds screen reads only its own line, no rights means no help", () => {
    expect(helpLineIds(screenHelp("orders", owner)!)).toEqual(["menu-orders", "menu-refunds"]);
    expect(screenHelp("orders", noOrders)).toBeNull();
    expect(helpLineIds(screenHelp("refunds", noOrders)!)).toEqual(["menu-refunds"]);
    expect(screenHelp("orders", nobody)).toBeNull();
    expect(screenHelp("refunds", nobody)).toBeNull();
    expect(screenHelp("refunds", noOrders)?.back).toEqual(["nav.refunds"]);
    expect(screenHelp("refunds", owner)?.back).toEqual(["nav.more", "nav.section.orders", "nav.refunds"]);
  });

  it("settings screens: the way back is Menu, Settings, the item", () => {
    expect(screenHelp("team", owner)?.back).toEqual(["nav.more", "nav.section.settings", "nav.team"]);
    expect(screenHelp("team", manager)).toBeNull();
    expect(helpLineIds(screenHelp("orgData", owner)!)).toEqual(["nav-org-data", "nav-payments"]);
    expect(screenHelp("billing", manager)).toBeNull();
    expect(screenHelp("notifications", manager)?.back).toEqual(["nav.more", "nav.section.settings", "nav.notifications"]);
  });

  it("tours: a person who may read events sees the Tours item and its help, one who may not sees neither", () => {
    const h = screenHelp("series", owner);
    expect(h && helpLineIds(h)).toEqual(["nav-series"]);
    expect(h?.back).toEqual(["nav.more", "nav.section.events", "nav.series"]);
    expect(screenHelp("series", person(["event.read"]))).toBeNull();
  });

  it("promotion screens list the entry points the person sees, in the order of the sheet", () => {
    const h = screenHelp("links", owner);
    expect(h && helpLineIds(h)).toEqual(["nav-promo", "nav-invitations", "nav-links", "nav-growth"]);
    expect(h?.back).toEqual(["nav.promotion", "nav.links"]);
    const some = screenHelp("links", person(["promo.read", "complimentary.read"]));
    expect(some && helpLineIds(some)).toEqual(["nav-links", "nav-growth"]);
  });

  it("shop home needs a shop, and entrance hides the guest list from a role without order.read", () => {
    expect(screenHelp("shop", { ...owner, shopMode: "none" })).toBeNull();
    expect(helpLineIds(screenHelp("shop", owner)!)).toEqual(["nav-shop"]);
    expect(helpLineIds(screenHelp("adsOverview", owner)!)).toEqual(["nav-ads-overview"]);
    expect(screenHelp("adsOverview", manager)).toBeNull();
    expect(helpLineIds(screenHelp("adsMeta", owner)!)).toEqual(["nav-ads-meta"]);
    expect(screenHelp("adsMeta", manager)).toBeNull();
    expect(helpLineIds(screenHelp("entrance", noOrders)!)).toEqual(["nav-scanner"]);
    expect(helpLineIds(screenHelp("entrance", owner)!)).toEqual(["nav-scanner", "nav-guest-list"]);
  });

  it("event card: the five sections in the order of the card, the status block last", () => {
    const h = screenHelp("event", owner, card(owner))!;
    expect(h.sections.map((s) => s.id)).toEqual(["link", "sales", "edit", "promo", "more"]);
    expect(h.sections.map((s) => en[s.titleKey as MessageKey])).toEqual(["Link for buyers", "Sales and orders", "Edit", "Promotion", "More"]);
    expect(helpLineIds(h)).toEqual([
      "action-qr",
      "action-orders",
      "action-csv",
      "action-guests",
      "action-funnel",
      "block-totals",
      "block-pageStats",
      "block-shopOffers",
      "action-edit",
      "action-translations",
      "block-poster",
      "block-sessions",
      "block-salesSwitch",
      "block-controllers",
      "block-scannerPrivacy",
      "block-materials",
      "action-sample",
      "block-emailNote",
      "action-promo",
      "action-invitations",
      "action-links",
      "block-referral",
      "status-off",
      "status-archive",
      "status-delete",
    ]);
    expect(h.back).toEqual(["nav.events", "screenHelp.step.selectEvent"]);
  });

  it("every section title exists in every language", () => {
    const h = screenHelp("event", owner, card(owner))!;
    for (const s of h.sections) for (const l of LOCALES) expect(CATALOGS[l][s.titleKey as MessageKey]?.trim().length, `${l} ${s.id}`).toBeGreaterThan(0);
    expect(CATALOGS.ru["event.group.promo"]).toBe("Продвижение");
    expect(CATALOGS.es["event.group.promo"]).toBe("Promoción");
  });

  it("event card of a draft: the status block comes first, an event that is over shows the sales first", () => {
    const draft = screenHelp("event", owner, card(owner, "draft"))!;
    expect(draft.sections[0].id).toBe("more");
    expect(draft.sections[0].lines.map((l) => l.id)).toEqual(["status-publish", "status-archive", "status-delete"]);
    const done = screenHelp("event", owner, card(owner, "archived"))!;
    expect(done.sections.map((s) => s.id)).toEqual(["sales", "link", "edit", "promo", "more"]);
  });

  it("event card: a role without order.read has no orders, CSV and guests lines", () => {
    const h = screenHelp("event", noOrders, card(noOrders))!;
    const ids = helpLineIds(h);
    expect(ids).not.toContain("action-orders");
    expect(ids).not.toContain("action-csv");
    expect(ids).not.toContain("action-guests");
    expect(ids).toContain("action-funnel");
  });

  it("event card: lines equal the buttons of the layout and the status block, one for one", () => {
    for (const p of [owner, manager, noOrders]) {
      for (const status of EVENT_STATUSES) {
        const c = card(p, status);
        const layout = eventCardLayout(c.event, c.rights);
        const expected = layout.sections
          .flatMap((s) => s.items.flatMap((i) => (i === "status" ? statusActions(status, c.status).map((a) => `status-${a}`) : [helpLineId(i)])))
          .sort();
        const h = screenHelp("event", p, c);
        expect(h ? helpLineIds(h).sort() : []).toEqual(expected);
      }
    }
  });
});
