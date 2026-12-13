import { expect, test } from "@playwright/test";
import { publishSale, stopSale } from "../shopSalesFlow";
import { liveEnv, person, signInAs } from "./liveEnv";

const env = liveEnv();
const owner = person(env, "org_admin");
const headers = { Authorization: `Bearer ${owner.access_token}` };
const api = `${env.api_base_url}/v1/organizations/${env.org_id}/shop`;

test("shop sales live twin: save, preview, publish, show product prices and stop", async ({ page, request }) => {
  const settings = await request.get(`${api}/settings`, { headers });
  expect(settings.ok()).toBe(true);
  const { timezone } = await settings.json();
  const list = await request.get(`${api}/sales`, { headers });
  expect(list.ok()).toBe(true);
  const now = Date.parse((await list.json()).server_now);
  const title = `E2E sale ${now}`;
  const clock = new Intl.DateTimeFormat("sv-SE", {
    timeZone: timezone, year: "numeric", month: "2-digit", day: "2-digit",
    hour: "2-digit", minute: "2-digit", hourCycle: "h23",
  });
  const wall = (offset: number) => {
    const parts = Object.fromEntries(clock.formatToParts(now + offset).map(({ type, value }) => [type, value]));
    return `${parts.year}-${parts.month}-${parts.day}T${parts.hour}:${parts.minute}`;
  };
  await signInAs(page, owner);
  // Wait for the sign-in to finish: going to another page at once cancels it.
  await expect(page).toHaveURL(new RegExp(`/o/${env.org_id}/events`));
  await page.goto(`/o/${env.org_id}/shop/products`);
  await page.getByTestId("shop-nav-sales").click();
  try {
    const row = await publishSale(page, title, wall(-3_600_000), wall(3_600_000));
    await expect(row).toContainText("Active");
    await page.getByTestId("shop-nav-products").click();
    await expect(page.getByTestId("shop-product-sale").first()).toContainText("Sale until");
    await page.getByTestId("shop-nav-sales").click();
    await stopSale(page, title);
  } finally {
    const response = await request.get(`${api}/sales`, { headers });
    const { items } = await response.json();
    const sale = items.find((item: { title: string }) => item.title === title);
    if (sale?.status === "active" || sale?.status === "upcoming") {
      await request.post(`${api}/sales/${sale.id}/stop`, { headers });
    } else if (sale?.status === "draft") {
      await request.delete(`${api}/sales/${sale.id}`, { headers });
    }
  }
});
