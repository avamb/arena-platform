import { expect, type Page } from "@playwright/test";

export async function publishSale(page: Page, title: string, start: string, end: string) {
  await page.getByTestId("shop-sale-new").click();
  await page.getByTestId("shop-sale-name").fill(title);
  await page.getByTestId("shop-sale-percent").fill("20");
  await page.getByTestId("shop-sale-start").fill(start);
  await page.getByTestId("shop-sale-save").click();
  await expect(page.getByRole("alert")).toContainText("Enter an end time");
  await page.getByTestId("shop-sale-end").fill(end);
  await expect(page.getByRole("checkbox", { name: "Show the countdown until the sale ends" })).toBeChecked();
  await page.getByTestId("shop-sale-save").click();
  await expect(page.getByTestId("shop-sale-preview-table")).toBeVisible();
  await page.getByTestId("shop-sale-publish").click();
  await page.getByTestId("shop-sale-confirm-submit").click();
  await expect(page.getByTestId("shop-sale-publish")).toHaveCount(0);
  await page.getByRole("button", { name: "Back to sales" }).click();
  return page.getByTestId("shop-sale-row").filter({ hasText: title });
}

export async function stopSale(page: Page, title: string) {
  const row = page.getByTestId("shop-sale-row").filter({ hasText: title });
  await row.getByRole("button", { name: "Stop sale" }).click();
  await expect(page.getByRole("alertdialog")).toContainText("Orders already placed keep their prices.");
  await page.getByTestId("shop-sale-stop-confirm-cancel").click();
  await expect(row.getByRole("button", { name: "Stop sale" })).toBeVisible();
  await row.getByRole("button", { name: "Stop sale" }).click();
  await page.getByTestId("shop-sale-stop-confirm-submit").click();
  await expect(row).toContainText("Stopped");
}
