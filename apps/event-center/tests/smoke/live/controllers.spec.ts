/**
 * Door controllers (spec 75) against a REAL arena-api: the owner adds a permanent controller, gets the link,
 * changes the guest names, and turns the controller off. The agent sees no controllers block on the page.
 */
import { expect, test } from "@playwright/test";
import { liveEnv, noA11yViolations, person, signInAs } from "./liveEnv";

const env = liveEnv();

test.describe("door controllers (live)", () => {
  test("the owner adds, sends and turns off a permanent controller", async ({ page }) => {
    const name = `Door ${Date.now()}`;
    await signInAs(page, person(env, "org_admin"));
    await expect(page).toHaveURL(new RegExp(`/o/${env.org_id}/events`));
    await page.goto(`/o/${env.org_id}/entrance`);
    await page.getByTestId("controller-add-standing").click();
    await page.getByTestId("controller-name").fill(name);
    await page.getByTestId("controller-create").click();
    await expect(page.getByTestId("controller-link-url")).toContainText("/scan/pair#");
    await expect(page.getByTestId("controller-link-telegram")).toHaveAttribute("rel", "noopener noreferrer");
    await noA11yViolations(page);
    expect(await page.evaluate(() => document.documentElement.scrollWidth - window.innerWidth)).toBeLessThanOrEqual(0);
    await page.getByTestId("controller-link-done").click();

    const card = page.getByTestId("controller").filter({ hasText: name });
    await card.getByTestId("controller-settings-open").click();
    await card.getByTestId("controller-guests").check();
    await card.getByTestId("controller-save").click();
    await expect(card.getByTestId("controller-settings")).toHaveCount(0);

    await card.getByTestId("controller-off").click();
    await page.getByTestId("controller-off-dialog-submit").click();
    await expect(card).toHaveCount(0);
  });

  test("an agent sees no controllers", async ({ page }) => {
    await signInAs(page, person(env, "agent"));
    await expect(page).toHaveURL(new RegExp(`/o/${env.org_id}/events`));
    await page.goto(`/o/${env.org_id}/entrance`);
    await expect(page.getByTestId("controllers-no-access")).toBeVisible();
    await expect(page.getByTestId("controller-add-standing")).toHaveCount(0);
  });
});
