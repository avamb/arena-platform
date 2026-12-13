/**
 * Twin test "message for the door controller" on the three roles of one
 * organization, against a REAL arena-api: the order card sets, changes and
 * removes the message of the order and of one ticket, the other ticket is
 * untouched, and the agent has no block and is refused by the API.
 *
 * The truth about each role comes from GET /v1/organizations/{org_id}/me (A1).
 * Data: the paid two-ticket order of apps/backend/cmd/arena-e2e-seed/vip_fixture.go
 * (fixed ids, repeated below). Every test removes the messages first and last.
 * NOT covered here: what the controller's phone shows (the ticket's message
 * replaces the order's one), which the Go tests of the scanner app prove.
 */
import { expect, test, type APIRequestContext } from "@playwright/test";
import { liveEnv, noA11yViolations, person, signInAs, type Role } from "./liveEnv";

const env = liveEnv();
const ORDER = "fe0000e2-0000-7000-8000-0000000001a1";
const TICKETS = ["fe0000e2-0000-7000-8000-0000000001b1", "fe0000e2-0000-7000-8000-0000000001b2"];
const PATHS = [`/orders/${ORDER}`, ...TICKETS.map((id) => `/tickets/${id}`)];

const ROLES: { role: Role; label: string; may: boolean }[] = [
  { role: "org_admin", label: "owner", may: true },
  { role: "organizer", label: "manager", may: true },
  { role: "agent", label: "agent", may: false },
];

const orgUrl = (path: string) => `${env.api_base_url}/v1/organizations/${env.org_id}${path}`;
const auth = (role: Role) => ({ Authorization: `Bearer ${person(env, role).access_token}` });
const put = (request: APIRequestContext, role: Role, path: string, message: string | null) =>
  request.put(orgUrl(`${path}/scanner-message`), { headers: auth(role), data: { message } });

async function messageOf(request: APIRequestContext, path: string): Promise<string | null> {
  const res = await request.get(orgUrl(`${path}/scanner-message`), { headers: auth("org_admin") });
  expect(res.status(), `GET ${path}/scanner-message`).toBe(200);
  return ((await res.json()) as { message: string | null }).message;
}

async function clearAll(request: APIRequestContext) {
  for (const path of PATHS) expect((await put(request, "org_admin", path, null)).status()).toBe(204);
}

test.describe("message for the door controller on the three roles (live)", () => {
  test.afterEach(async ({ request }) => clearAll(request));

  for (const { role, label, may } of ROLES) {
    test(`${label} (${role}) ${may ? "sets, changes and removes the messages" : "has no block and is refused"}`, async ({ page, request }) => {
      await clearAll(request);
      const me = await request.get(orgUrl("/me"), { headers: auth(role) });
      expect(me.status()).toBe(200);
      expect(((await me.json()) as { permissions: string[] }).permissions.includes("ticket.update"), "ticket.update per the server").toBe(may);

      const apiCalls: string[] = [];
      page.on("request", (r) => {
        if (r.url().includes("/scanner-message")) apiCalls.push(r.url());
      });

      if (!may) {
        for (const path of PATHS) {
          expect((await put(request, role, path, "no")).status(), `agent PUT ${path}`).toBe(403);
          expect(await messageOf(request, path)).toBeNull();
        }
        await signInAs(page, person(env, role));
        await expect(page).toHaveURL(new RegExp(`/o/${env.org_id}/events`));
        await page.goto(`/o/${env.org_id}/orders/${ORDER}`);
        await page.waitForLoadState("networkidle");
        await expect(page.getByTestId("scan-msg-order")).toHaveCount(0);
        await expect(page.getByTestId("scan-msg-ticket")).toHaveCount(0);
        expect(apiCalls).toEqual([]);
        return;
      }

      await signInAs(page, person(env, role));
      await expect(page).toHaveURL(new RegExp(`/o/${env.org_id}/events`));
      await page.goto(`/o/${env.org_id}/orders/${ORDER}`);
      await expect(page.getByTestId("ticket-row")).toHaveCount(2);

      const order = page.getByTestId("scan-msg-order");
      const first = page.getByTestId("ticket-row").nth(0).getByTestId("scan-msg-ticket");
      for (const [block, path] of [
        [order, `/orders/${ORDER}`],
        [first, `/tickets/${TICKETS[0]}`],
      ] as const) {
        await block.getByTestId("scan-msg-edit").click();
        await block.getByTestId("scan-msg-input").fill(`Set on ${path}`);
        await noA11yViolations(page);
        await block.getByTestId("scan-msg-save").click();
        await expect(block.getByTestId("scan-msg-text")).toHaveText(`Set on ${path}`);
        expect(await messageOf(request, path)).toBe(`Set on ${path}`);
      }
      expect(await messageOf(request, `/tickets/${TICKETS[1]}`)).toBeNull();

      // What was saved survives a reload.
      await page.reload();
      await expect(order.getByTestId("scan-msg-text")).toHaveText(`Set on /orders/${ORDER}`);
      await expect(first.getByTestId("scan-msg-text")).toHaveText(`Set on /tickets/${TICKETS[0]}`);

      // Change the ticket's message, then remove both: the order's one stays until it is removed itself.
      await first.getByTestId("scan-msg-edit").click();
      await first.getByTestId("scan-msg-input").fill("Changed");
      await first.getByTestId("scan-msg-save").click();
      await expect(first.getByTestId("scan-msg-text")).toHaveText("Changed");
      expect(await messageOf(request, `/tickets/${TICKETS[0]}`)).toBe("Changed");

      await first.getByTestId("scan-msg-remove").click();
      await expect(first.getByTestId("scan-msg-text")).toHaveCount(0);
      expect(await messageOf(request, `/tickets/${TICKETS[0]}`)).toBeNull();
      expect(await messageOf(request, `/orders/${ORDER}`)).toBe(`Set on /orders/${ORDER}`);

      await order.getByTestId("scan-msg-remove").click();
      await expect(order.getByTestId("scan-msg-text")).toHaveCount(0);
      expect(await messageOf(request, `/orders/${ORDER}`)).toBeNull();
    });
  }
});
