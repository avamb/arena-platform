import { expect, test } from "@playwright/test";
import { ORG_A, mockApi } from "./mockApi";
import { mockShop } from "./shopMock";
import { publishSale, stopSale } from "./shopSalesFlow";

test("shop sales mock twin: save, preview, publish, show product prices and stop", async ({ page }) => {
  await mockApi(page);
  const shop = await mockShop(page);
  const title = "Winter products";
  const path = `/o/${ORG_A}/shop`;
  const clock = "2026-12-13T16:00:00Z";
  let copies = 0;
  let sale: Record<string, unknown> | null = null;
  const writes: unknown[] = [];
  await page.route(`**/v1/organizations/${ORG_A}/shop/sales**`, async (route) => {
    const req = route.request();
    const url = new URL(req.url());
    const method = req.method();
    if (method === "OPTIONS") return route.fallback();
    if (method === "GET" && url.pathname.endsWith("/sales")) {
      return route.fulfill({ json: { items: sale ? [sale] : [], server_now: clock } });
    }
    if (method === "GET" && url.pathname.endsWith("/preview")) {
      return route.fulfill({ json: { items: [{ product_id: shop.products[0].id, variant_id: shop.products[0].variants[0].id, regular_price_minor: 2000, price_minor: 1600, warnings: [] }] } });
    }
    if (method === "POST" && url.pathname.endsWith("/sales")) {
      sale = { ...req.postDataJSON(), id: "sale-1", version: 1, state: "draft", status: "draft", created_at: clock };
      return route.fulfill({ status: 201, json: sale });
    }
    if (method === "PATCH" && url.pathname.endsWith("/sale-2")) {
      sale = { ...sale, ...req.postDataJSON(), version: 2 };
      return route.fulfill({ json: sale });
    }
    if (method === "POST" && url.pathname.endsWith("/publish")) {
      writes.push(req.postDataJSON());
      const upcoming = Date.parse(String(sale?.starts_at)) > Date.parse(clock);
      sale = { ...sale, version: Number(sale?.version) + 1, state: "published", status: upcoming ? "upcoming" : "active" };
      return route.fulfill({ json: sale });
    }
    if (method === "POST" && url.pathname.endsWith("/stop")) {
      sale = { ...sale, version: 3, state: "stopped", status: "stopped" };
      return route.fulfill({ json: sale });
    }
    if (method === "POST" && url.pathname.endsWith("/duplicate")) {
      copies++;
      sale = { ...sale, id: "sale-2", version: 1, state: "draft", status: "draft", starts_at: null, ends_at: null, page_slug: null };
      return route.fulfill({ status: 201, json: sale });
    }
    return route.fallback();
  });
  await page.goto("/login");
  await page.getByLabel("E-mail").fill("manager@example.test");
  await page.getByLabel("Password").fill("right-password");
  await page.getByTestId("login-submit").click();
  await expect(page.getByRole("heading", { name: "Select an organization" })).toBeVisible();
  await page.goto(`${path}/products`);
  await page.getByTestId("shop-nav-sales").click();
  const row = await publishSale(page, title, "2026-12-13T16:00", "2026-12-13T21:00");
  await expect(row).toContainText("Active");
  expect(sale).toMatchObject({ starts_at: "2026-12-13T15:00:00Z", ends_at: "2026-12-13T20:00:00Z", percent: 20, show_countdown: true });
  expect(writes).toEqual([{ version: 1, confirm: true }]);
  await page.getByTestId("shop-nav-products").click();
  await expect(page.getByTestId("shop-product-sale").first()).toContainText("Sale until");
  await page.getByTestId("shop-nav-sales").click();
  await stopSale(page, title);
  await page.getByTestId("shop-nav-products").click();
  await expect(page.getByTestId("shop-product-sale")).toHaveCount(0);

  await page.getByTestId("shop-nav-sales").click();
  await page.getByRole("button", { name: "Duplicate sale" }).click();
  await expect(page.getByTestId("shop-sale-start")).toHaveValue("");
  await expect(page.getByTestId("shop-sale-end")).toHaveValue("");
  expect(copies).toBe(1);
  await page.getByTestId("shop-sale-name").fill("Special prices for winter");
  await page.getByTestId("shop-sale-kind").selectOption("fixed_price");
  await page.getByRole("checkbox", { name: /2021 \/ 0.75 l/ }).check();
  await page.getByRole("textbox", { name: "Special price for 2021 / 0.75 l" }).fill("8.50");
  await page.getByTestId("shop-sale-start").fill("2026-12-15T16:00");
  await page.getByTestId("shop-sale-end").fill("2026-12-15T21:00");
  await expect(page.getByTestId("shop-sale-publish")).toHaveText("Schedule sale");
  await page.getByTestId("shop-sale-publish").click();
  await expect(page.getByRole("alertdialog")).toContainText("more than 50%");
  await page.getByTestId("shop-sale-confirm-submit").click();
  await expect(page.getByTestId("shop-sale-publish")).toHaveCount(0);
  await page.getByRole("button", { name: "Back to sales" }).click();
  await expect(page.getByTestId("shop-sale-row").filter({ hasText: "Special prices for winter" })).toContainText("Scheduled");
  expect(sale).toMatchObject({
    discount_kind: "fixed_price", percent: null, scope: "selected",
    items: [{ product_id: shop.products[0].id, variant_id: shop.products[0].variants[0].id, price_minor: 850 }],
  });
  expect(writes.at(-1)).toEqual({ version: 2, confirm: true });
});
