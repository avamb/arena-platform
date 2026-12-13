/**
 * Twin test "Shop at the event" (spec 71, section 5), on the three roles of one organization, against a REAL
 * arena-api. It walks the scenario of the bot's screen (eventbot/event_offers.go, `eo:`): the list is empty,
 * the person adds two products of the shop, moves one, sets the limit per order and the purchase deadline in
 * hours and in days, saves ONE list, reloads and sees it; a colleague's change in between is refused (409) and
 * the list is read again.
 *
 * What the screen shows follows what the server allows (`GET .../me`): the block needs `event.update` and
 * `shop.read` and the shop module (the fixture connects it). The truth about the stored list comes from the
 * API, never from the screen. The fixture's shop holds two active physical products and one digital one.
 */
import { expect, test, type APIRequestContext, type Page } from "@playwright/test";
import { liveEnv, noA11yViolations, person, signInAs, type Role } from "./liveEnv";

const env = liveEnv();
const orgPath = (rest: string) => `${env.api_base_url}/v1/organizations/${env.org_id}${rest}`;
const offersPath = () => orgPath(`/events/${env.event_id}/shop-offers`);
const bearer = (role: Role) => ({ Authorization: `Bearer ${person(env, role).access_token}` });

const BOTTLE = "fe0000e2-0000-7000-8000-0000000000f1";
const BAG = "fe0000e2-0000-7000-8000-0000000000f2";
const DIGITAL = "fe0000e2-0000-7000-8000-0000000000f3";

interface StoredOffer {
  product_id: string;
  position: number;
  max_per_order: number;
  cutoff_minutes: number;
}
interface StoredOffers {
  version: string;
  offers: StoredOffer[];
}

async function stored(request: APIRequestContext): Promise<StoredOffers> {
  const res = await request.get(offersPath(), { headers: bearer("org_admin") });
  expect(res.status(), "GET shop-offers").toBe(200);
  return (await res.json()) as StoredOffers;
}

async function replace(request: APIRequestContext, offers: { product_id: string; max_per_order?: number; cutoff_minutes?: number }[]) {
  const now = await stored(request);
  const res = await request.put(offersPath(), {
    headers: { ...bearer("org_admin"), "If-Match": `"${now.version}"` },
    data: { offers },
  });
  expect(res.status(), "PUT shop-offers").toBe(200);
}

async function orgMe(request: APIRequestContext, role: Role) {
  const res = await request.get(orgPath("/me"), { headers: bearer(role) });
  expect(res.status(), `GET /me as ${role}`).toBe(200);
  return (await res.json()) as { role: string; permissions: string[] };
}

async function openEvent(page: Page, role: Role) {
  await signInAs(page, person(env, role));
  await expect(page).toHaveURL(new RegExp(`/o/${env.org_id}/events`));
  await page.goto(`/o/${env.org_id}/events/${env.event_id}`);
  await expect(page.getByRole("heading", { level: 1 })).toBeVisible();
}

const row = (page: Page, index: number) => page.getByTestId("event-shop-offer").nth(index);

test.beforeEach(async ({ request }) => {
  await replace(request, []);
});
test.afterAll(async ({ request }) => {
  await replace(request, []);
});

const ROLES: { role: Role; label: string }[] = [
  { role: "org_admin", label: "owner" },
  { role: "organizer", label: "manager" },
  { role: "agent", label: "agent" },
];

test.describe("shop at the event (live)", () => {
  for (const { role, label } of ROLES) {
    test(`${label} (${role}): the block follows what the server allows`, async ({ page, request }) => {
      const me = await orgMe(request, role);
      const allowed = me.permissions.includes("event.update") && me.permissions.includes("shop.read");
      const calls: string[] = [];
      page.on("request", (req) => {
        if (req.url().startsWith(env.api_base_url)) calls.push(`${req.method()} ${new URL(req.url()).pathname}`);
      });
      await openEvent(page, role);
      const block = page.getByTestId("event-shop-offers");
      if (!allowed) {
        await expect(block).toHaveCount(0);
        expect(calls, "a person without the rights never asks for the offers").not.toContain(`GET /v1/organizations/${env.org_id}/events/${env.event_id}/shop-offers`);
        // The server refuses what the screen does not offer.
        const res = await request.get(offersPath(), { headers: bearer(role) });
        expect(res.status()).toBe(403);
        return;
      }
      await expect(block).toBeVisible();
      await expect(page.getByTestId("event-shop-none")).toBeVisible();
      await expect(page.getByTestId("event-shop-save")).toBeDisabled();
      // The picker offers the active physical products only.
      // The shop's products load after the list: wait for the picker before reading it.
      const picker = page.getByTestId("event-shop-add-select");
      await expect(picker).toBeVisible();
      await expect(picker.locator(`option[value="${BOTTLE}"]`)).toHaveCount(1);
      const options = await picker.locator("option").evaluateAll((os) => os.map((o) => (o as HTMLOptionElement).value));
      expect(options).toContain(BOTTLE);
      expect(options).toContain(BAG);
      expect(options).not.toContain(DIGITAL);
      await noA11yViolations(page);
    });
  }

  test("owner: adds, orders, sets the limit and the deadline, saves one list and sees it after a reload", async ({ page, request }) => {
    await openEvent(page, "org_admin");
    await expect(page.getByTestId("event-shop-offers")).toBeVisible();

    const writes: string[] = [];
    page.on("request", (req) => {
      if (req.url().startsWith(env.api_base_url) && req.method() === "PUT") writes.push(`${req.method()} ${new URL(req.url()).pathname}`);
    });

    // Add the bottle, then the bag. The added product leaves the picker.
    await page.getByTestId("event-shop-add-select").selectOption(BOTTLE);
    await page.getByTestId("event-shop-add").click();
    await expect(page.getByTestId("event-shop-offer")).toHaveCount(1);
    await expect(page.getByTestId("event-shop-add-select").locator(`option[value="${BOTTLE}"]`)).toHaveCount(0);
    await page.getByTestId("event-shop-add-select").selectOption(BAG);
    await page.getByTestId("event-shop-add").click();
    await expect(page.getByTestId("event-shop-offer")).toHaveCount(2);
    await expect(page.getByTestId("event-shop-unsaved")).toBeVisible();
    // Nothing is written before Save.
    expect(writes).toEqual([]);

    // The defaults: 6 in one order, 24 hours shown as 1 day.
    await expect(row(page, 0).getByTestId("event-shop-per-order")).toHaveValue("6");
    await expect(row(page, 0).getByTestId("event-shop-cutoff")).toHaveValue("1");
    await expect(row(page, 0).getByTestId("event-shop-cutoff-unit")).toHaveValue("days");

    // The bag goes first.
    await expect(row(page, 1).getByTestId("event-shop-offer-title")).toHaveText("E2E Bag");
    await row(page, 1).getByTestId("event-shop-up").click();
    await expect(row(page, 0).getByTestId("event-shop-offer-title")).toHaveText("E2E Bag");
    await expect(row(page, 1).getByTestId("event-shop-offer-title")).toHaveText("E2E Bottle");
    await expect(row(page, 0).getByTestId("event-shop-up")).toBeDisabled();
    await expect(row(page, 1).getByTestId("event-shop-down")).toBeDisabled();

    // The bag: at most 3, closes 36 hours before. The bottle: at most 2, closes 2 days before.
    await row(page, 0).getByTestId("event-shop-per-order").fill("3");
    await row(page, 0).getByTestId("event-shop-cutoff-unit").selectOption("hours");
    await row(page, 0).getByTestId("event-shop-cutoff").fill("36");
    await row(page, 1).getByTestId("event-shop-per-order").fill("2");
    await row(page, 1).getByTestId("event-shop-cutoff").fill("2");

    // A number the server would refuse is said on the spot and Save waits.
    await row(page, 1).getByTestId("event-shop-per-order").fill("100");
    await expect(row(page, 1).getByTestId("event-shop-per-order-error")).toBeVisible();
    await expect(page.getByTestId("event-shop-save")).toBeDisabled();
    await row(page, 1).getByTestId("event-shop-per-order").fill("2");
    await expect(row(page, 1).getByTestId("event-shop-per-order-error")).toHaveCount(0);

    await page.getByTestId("event-shop-save").click();
    await expect(page.getByTestId("event-shop-saved")).toBeVisible();
    await expect(page.getByTestId("event-shop-unsaved")).toHaveCount(0);
    expect(writes, "exactly one write").toEqual([`PUT /v1/organizations/${env.org_id}/events/${env.event_id}/shop-offers`]);

    // The server holds what the person saw, in the order shown.
    const now = await stored(request);
    expect(now.offers.map((o) => [o.product_id, o.position, o.max_per_order, o.cutoff_minutes])).toEqual([
      [BAG, 0, 3, 36 * 60],
      [BOTTLE, 1, 2, 2 * 1440],
    ]);

    // After a reload the list comes back in the largest whole unit.
    await page.reload();
    await expect(page.getByTestId("event-shop-offer")).toHaveCount(2);
    await expect(row(page, 0).getByTestId("event-shop-offer-title")).toHaveText("E2E Bag");
    await expect(row(page, 0).getByTestId("event-shop-per-order")).toHaveValue("3");
    await expect(row(page, 0).getByTestId("event-shop-cutoff")).toHaveValue("36");
    await expect(row(page, 0).getByTestId("event-shop-cutoff-unit")).toHaveValue("hours");
    await expect(row(page, 1).getByTestId("event-shop-cutoff")).toHaveValue("2");
    await expect(row(page, 1).getByTestId("event-shop-cutoff-unit")).toHaveValue("days");
    await expect(page.getByTestId("event-shop-save")).toBeDisabled();
    // The fixture's storefront is closed: each offer says why it does not sell now, in plain words.
    await expect(page.getByTestId("event-shop-offer-state")).toHaveCount(2);
    await expect(row(page, 0).getByTestId("event-shop-offer-state")).toContainText("The storefront is closed");
    await expect(row(page, 0).getByTestId("event-shop-offer-price")).toContainText("9.00");

    // Remove one product and save.
    await row(page, 0).getByTestId("event-shop-remove").click();
    await expect(page.getByTestId("event-shop-offer")).toHaveCount(1);
    await page.getByTestId("event-shop-save").click();
    await expect(page.getByTestId("event-shop-saved")).toBeVisible();
    expect((await stored(request)).offers.map((o) => o.product_id)).toEqual([BOTTLE]);
  });

  test("owner: a list changed elsewhere is refused and read again", async ({ page, request }) => {
    await replace(request, [{ product_id: BOTTLE }]);
    await openEvent(page, "org_admin");
    await expect(page.getByTestId("event-shop-offer")).toHaveCount(1);

    // A colleague replaces the list while the page is open.
    await replace(request, [{ product_id: BAG, max_per_order: 4 }]);

    await row(page, 0).getByTestId("event-shop-per-order").fill("5");
    await page.getByTestId("event-shop-save").click();
    await expect(page.getByTestId("event-shop-changed")).toBeVisible();
    // The screen shows the colleague's list now, and nothing of ours was written.
    await expect(page.getByTestId("event-shop-offer")).toHaveCount(1);
    await expect(row(page, 0).getByTestId("event-shop-offer-title")).toHaveText("E2E Bag");
    await expect(row(page, 0).getByTestId("event-shop-per-order")).toHaveValue("4");
    const now = await stored(request);
    expect(now.offers.map((o) => [o.product_id, o.max_per_order])).toEqual([[BAG, 4]]);
  });
});
