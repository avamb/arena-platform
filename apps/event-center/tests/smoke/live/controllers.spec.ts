/**
 * Door controllers (spec 75) against a REAL arena-api: the owner adds a permanent controller, gets the link,
 * sends it, renames it, changes the guest names, and turns the controller off. The agent sees no controllers block on the page.
 */
import { expect, test, type Page } from "@playwright/test";
import { liveEnv, noA11yViolations, person, signInAs } from "./liveEnv";

const env = liveEnv();

async function openEntrance(page: Page) {
  await signInAs(page, person(env, "org_admin"));
  await expect(page).toHaveURL(new RegExp(`/o/${env.org_id}/events`));
  await page.goto(`/o/${env.org_id}/entrance`);
}

test.describe("door controllers (live)", () => {
  test("the owner adds, sends, renames and turns off a permanent controller", async ({ page, request }) => {
    const name = `Door ${Date.now()}`;
    await openEntrance(page);
    await page.getByTestId("controller-add-standing").click();
    await page.getByTestId("controller-name").fill(name);
    await page.getByTestId("controller-term").selectOption("none");
    await page.getByTestId("controller-create").click();
    const url = page.getByTestId("controller-link-url");
    await expect(url).toContainText("/scan/pair#");
    await expect(page.getByTestId("controller-link-telegram")).toHaveAttribute("rel", "noopener noreferrer");
    await noA11yViolations(page);
    expect(await page.evaluate(() => document.documentElement.scrollWidth - window.innerWidth)).toBeLessThanOrEqual(0);

    await page.getByTestId("controller-email").fill("door@test.arena.local");
    const sent = page.waitForResponse((r) => r.url().endsWith("/send-email"));
    await page.getByTestId("controller-email-send").click();
    expect((await sent).status()).toBe(202);
    await expect(page.getByTestId("controller-email-sent")).toBeVisible();

    // A phone connects with the link, so that "New link" has a phone to replace.
    const code = (await url.innerText()).split("#")[1].trim();
    const paired = await request.post(`${env.api_base_url}/v1/scanner-app/pair`, { data: { code, platform: "android" } });
    expect(paired.status(), await paired.text()).toBeLessThan(300);
    await page.getByTestId("controller-link-done").click();
    await page.reload();

    const card = page.getByTestId("controller").filter({ hasText: name });
    await expect(card).toContainText("Phone connected");
    await card.getByTestId("controller-new-link").click();
    await expect(page.getByTestId("controller-replace")).toBeChecked();
    const relinked = page.waitForResponse((r) => r.url().endsWith("/link"));
    await page.getByTestId("controller-link-dialog-submit").click();
    const answer = await relinked;
    expect(answer.request().postDataJSON()).toEqual({ replace_device: true });
    expect(answer.status()).toBeLessThan(300);
    await expect(url).not.toContainText(code);
    await page.getByTestId("controller-link-done").click();

    const renamed = `${name} B`;
    await card.getByTestId("controller-settings-open").click();
    await card.getByTestId("controller-rename").fill(renamed);
    await card.getByTestId("controller-guests").check();
    await card.getByTestId("controller-save").click();
    await expect(card.getByTestId("controller-settings")).toHaveCount(0);
    await expect(card.locator(".card-title")).toHaveText(renamed);

    await card.getByTestId("controller-off").click();
    await page.getByTestId("controller-off-dialog-submit").click();
    await expect(card).toHaveCount(0);
  });

  test("the owner adds a controller of one date and extends it", async ({ page }) => {
    const name = `Date ${Date.now()}`;
    await openEntrance(page);
    const date = page.getByTestId("controller-session").first();
    await date.getByTestId("controller-add").click();
    await date.getByTestId("controller-name").fill(name);
    await date.getByTestId("controller-create").click();
    await expect(page.getByTestId("controller-link-url")).toContainText("/scan/pair#");
    await page.getByTestId("controller-link-done").click();

    const card = date.getByTestId("controller").filter({ hasText: name });
    await card.getByTestId("controller-settings-open").click();
    const until = card.getByTestId("controller-until");
    const before = await until.inputValue();
    await card.getByTestId("controller-extend").click();
    expect(await until.inputValue()).not.toBe(before);
    await card.getByTestId("controller-categories").locator("summary").first().click();
    await expect(card.getByTestId("controller-categories").locator('input[type="checkbox"]').first()).toBeChecked();
    await noA11yViolations(page);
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
