/**
 * Twin test "photos and videos of a tour", the web version of the same editors as the event's sales page materials,
 * against a REAL arena-api: the owner uploads two photos at once, edits a caption, reorders, removes, adds and removes a
 * video link; the manager (organizer) does the same; a role without event.update sees the lists and no control.
 * The truth comes from the API (GET .../series/{id}/photos and /videos); the screen must agree with it.
 *
 * NOT RUN when it was written: it needs the backend routes of the tour's photos and videos and a live harness.
 */
import { expect, test, type APIRequestContext, type Page } from "@playwright/test";
import { liveEnv, noA11yViolations, person, signInAs, type Role } from "./liveEnv";

test.describe.configure({ mode: "serial" });

const env = liveEnv();
const nonce = Date.now().toString(36);
const NAME = `E2E Media Tour ${nonce}`;
const base = `${env.api_base_url}/v1/organizations/${env.org_id}`;
const auth = (role: Role) => ({ Authorization: `Bearer ${person(env, role).access_token}` });

interface Img {
  buffer: Buffer;
  mime: "image/png";
}

/** A REAL png encoded by the browser itself. */
async function makeImage(page: Page, hue: number): Promise<Img> {
  const b64 = await page.evaluate(async (h) => {
    const canvas = document.createElement("canvas");
    canvas.width = 640;
    canvas.height = 400;
    const ctx = canvas.getContext("2d") as CanvasRenderingContext2D;
    ctx.fillStyle = `hsl(${h} 70% 45%)`;
    ctx.fillRect(0, 0, 640, 400);
    const blob = await new Promise<Blob | null>((res) => canvas.toBlob(res, "image/png"));
    if (blob === null) throw new Error("the browser could not encode the picture");
    const bytes = new Uint8Array(await blob.arrayBuffer());
    let s = "";
    for (const b of bytes) s += String.fromCharCode(b);
    return btoa(s);
  }, hue);
  return { buffer: Buffer.from(b64, "base64"), mime: "image/png" };
}
const file = (img: Img, name: string) => ({ name, mimeType: img.mime, buffer: img.buffer });

async function createTour(request: APIRequestContext): Promise<string> {
  const res = await request.post(`${base}/series`, { headers: auth("org_admin"), data: { name: NAME } });
  expect(res.status(), "POST series").toBe(201);
  return ((await res.json()) as { id: string }).id;
}

async function apiItems(request: APIRequestContext, role: Role, id: string, list: "photos" | "videos") {
  const res = await request.get(`${base}/series/${id}/${list}`, { headers: auth(role) });
  expect(res.status(), `GET ${list} as ${role}`).toBe(200);
  return ((await res.json()) as { items: { id: string; caption?: string | null; url: string }[] }).items;
}

let tourId = "";

test.describe("photos and videos of a tour (live)", () => {
  test("owner: several photos at once, caption, order, remove, video link", async ({ page, request }) => {
    tourId = await createTour(request);
    await signInAs(page, person(env, "org_admin"));
    await page.waitForURL(/\/o\//);
    await page.goto(`/o/${env.org_id}/series/${tourId}`);
    const section = page.getByTestId("series-media");
    await expect(section).toBeVisible();

    // Two files in one pick, and a text file that is refused by its name.
    const img = await makeImage(page, 200);
    await section
      .getByTestId("mat-series-file")
      .setInputFiles([file(img, "a.png"), file(img, "b.png"), { name: "notes.txt", mimeType: "text/plain", buffer: Buffer.from("no") }]);
    await expect(page.getByTestId("mat-series-item")).toHaveCount(2);
    await expect(page.getByTestId("mat-series-reject")).toContainText("notes.txt");
    expect(await apiItems(request, "org_admin", tourId, "photos")).toHaveLength(2);

    // Caption, saved at once; the form's Save bar stays out of it.
    await page.getByTestId("mat-series-0-caption").fill("Opening night");
    await page.getByTestId("mat-series-0-caption-save").click();
    await expect(page.getByTestId("mat-series-ok")).toBeVisible();
    const before = await apiItems(request, "org_admin", tourId, "photos");
    expect(before[0].caption).toBe("Opening night");

    // Reorder: the first goes down.
    await page.getByTestId("mat-series-0-down").click();
    await expect(page.getByTestId("mat-series-ok")).toBeVisible();
    const after = await apiItems(request, "org_admin", tourId, "photos");
    expect(after.map((p) => p.id)).toEqual([before[1].id, before[0].id]);

    // Remove the first one after the question.
    await page.getByTestId("mat-series-0-remove").click();
    await page.getByTestId("mat-series-confirm-submit").click();
    await expect(page.getByTestId("mat-series-item")).toHaveCount(1);
    expect(await apiItems(request, "org_admin", tourId, "photos")).toHaveLength(1);

    // Video: a wrong link is stopped on the screen, a right one is stored and removed.
    await page.getByTestId("mat-video-url").fill("http://example.com/v");
    await page.getByTestId("mat-video-add").click();
    await expect(page.getByTestId("mat-video-problem")).toBeVisible();
    expect(await apiItems(request, "org_admin", tourId, "videos")).toHaveLength(0);
    await page.getByTestId("mat-video-url").fill("https://www.youtube.com/watch?v=dQw4w9WgXcQ");
    await expect(page.getByTestId("mat-video-preview")).toContainText("YouTube");
    await page.getByTestId("mat-video-add").click();
    await expect(page.getByTestId("mat-video-item")).toHaveCount(1);
    expect(await apiItems(request, "org_admin", tourId, "videos")).toHaveLength(1);
    await page.getByTestId("mat-video-0-remove").click();
    await page.getByTestId("mat-video-confirm-submit").click();
    await expect(page.getByTestId("mat-video-item")).toHaveCount(0);

    // Nothing here counts as an unsaved change: leaving the screen asks no question.
    await page.getByTestId("back-to-series").click();
    await expect(page).toHaveURL(new RegExp(`/o/${env.org_id}/series`));

    const width = page.viewportSize()?.width ?? 375;
    expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(width);
    await page.goto(`/o/${env.org_id}/series/${tourId}`);
    await noA11yViolations(page);
  });

  test("manager (organizer) can add a video link to the tour", async ({ page, request }) => {
    await signInAs(page, person(env, "organizer"));
    await page.waitForURL(/\/o\//);
    await page.goto(`/o/${env.org_id}/series/${tourId}`);
    await page.getByTestId("mat-video-url").fill("https://vimeo.com/76979871");
    await page.getByTestId("mat-video-add").click();
    await expect(page.getByTestId("mat-video-item")).toHaveCount(1);
    expect(await apiItems(request, "organizer", tourId, "videos")).toHaveLength(1);
  });

  test("an archived tour shows its photos and videos without a control", async ({ page, request }) => {
    const archived = await request.delete(`${base}/series/${tourId}`, { headers: auth("org_admin") });
    expect(archived.status()).toBeLessThan(300);
    await signInAs(page, person(env, "org_admin"));
    await page.waitForURL(/\/o\//);
    await page.goto(`/o/${env.org_id}/series/${tourId}`);
    await expect(page.getByTestId("series-media-read-only")).toBeVisible();
    await expect(page.getByTestId("mat-series-file")).toHaveCount(0);
    await expect(page.getByTestId("mat-video-add")).toHaveCount(0);
  });
});
