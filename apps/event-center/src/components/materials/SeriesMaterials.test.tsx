// @vitest-environment jsdom
/**
 * The photos and videos of a tour: the generalized materials editors pointed at the tour's routes, with the API
 * replaced by an in-memory list. Add (several files), the limit, reorder, caption, delete, an invalid link and the
 * read-only view.
 */
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

vi.mock("@/lib/api/materialsApi", () => ({
  listPhotos: vi.fn(),
  uploadEventPhoto: vi.fn(),
  addPhoto: vi.fn(),
  patchPhotoCaption: vi.fn(),
  deletePhoto: vi.fn(),
  orderPhotos: vi.fn(),
  listVideos: vi.fn(),
  addVideo: vi.fn(),
  deleteVideo: vi.fn(),
  orderVideos: vi.fn(),
}));
vi.mock("@/lib/posters", async (orig) => ({
  ...(await orig<typeof import("@/lib/posters")>()),
  checkPosterFile: vi.fn(async (f: File) => (f.name.endsWith(".txt") ? { ok: false, reason: "notImage" } : { ok: true, info: { type: "image/png" } })),
}));

import { SeriesMaterials } from "@/components/materials/SeriesMaterials";
import * as api from "@/lib/api/materialsApi";
import { ApiError } from "@/lib/api/http";
import { I18nProvider, type Locale } from "@/lib/i18n";
import { seriesErrorKey } from "@/lib/series";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const ORG = "11111111-1111-4111-8111-111111111111";
const SERIES = "22222222-2222-4222-8222-222222222222";
const roots: Root[] = [];
const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms));
const byId = (el: HTMLElement, id: string) => el.querySelector('[data-testid="' + id + '"]') as HTMLElement;

let photos: api.PhotoItem[] = [];
let videos: api.VideoItem[] = [];
let nextId = 1;

const photo = (n: number): api.PhotoItem => ({ id: `p${n}`, media_id: `m${n}`, position: n, caption: null });
const video = (n: number, url = `https://youtu.be/v${n}`): api.VideoItem => ({ id: `v${n}`, provider: "youtube", video_id: `v${n}`, url, position: n });

beforeEach(() => {
  photos = [photo(1), photo(2)];
  videos = [video(1), video(2)];
  nextId = 10;
  vi.mocked(api.listPhotos).mockImplementation(async () => ({ items: [...photos], max_items: 30 }));
  vi.mocked(api.uploadEventPhoto).mockImplementation(async () => ({ media_object: { id: `m${nextId++}` } }) as never);
  vi.mocked(api.addPhoto).mockImplementation(async (_k, _o, _s, mediaId) => {
    const item = { id: `p${nextId++}`, media_id: mediaId, position: photos.length, caption: null };
    photos.push(item);
    return item;
  });
  vi.mocked(api.patchPhotoCaption).mockImplementation(async (_k, _o, _s, id, caption) => {
    photos = photos.map((p) => (p.id === id ? { ...p, caption } : p));
    return photos.find((p) => p.id === id) as api.PhotoItem;
  });
  vi.mocked(api.deletePhoto).mockImplementation(async (_k, _o, _s, id) => {
    photos = photos.filter((p) => p.id !== id);
  });
  vi.mocked(api.orderPhotos).mockImplementation(async (_k, _o, _s, ids) => {
    photos = ids.map((id) => photos.find((p) => p.id === id) as api.PhotoItem);
    return { items: [...photos], max_items: 30 };
  });
  vi.mocked(api.listVideos).mockImplementation(async () => ({ items: [...videos], max_items: 10 }));
  vi.mocked(api.addVideo).mockImplementation(async (_o, _s, url) => {
    const item = video(nextId++, url);
    videos.push(item);
    return item;
  });
  vi.mocked(api.deleteVideo).mockImplementation(async (_o, _s, id) => {
    videos = videos.filter((v) => v.id !== id);
  });
  vi.mocked(api.orderVideos).mockImplementation(async (_o, _s, ids) => {
    videos = ids.map((id) => videos.find((v) => v.id === id) as api.VideoItem);
    return { items: [...videos], max_items: 10 };
  });
});
afterEach(() => {
  while (roots.length > 0) act(() => (roots.pop() as Root).unmount());
  document.body.innerHTML = "";
  vi.clearAllMocks();
});

async function mount(over: { canEdit?: boolean; canUpload?: boolean; locale?: Locale } = {}): Promise<HTMLElement> {
  const el = document.createElement("div");
  document.body.appendChild(el);
  const root = createRoot(el);
  roots.push(root);
  await act(async () => {
    root.render(
      <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
        <I18nProvider locale={over.locale ?? "en"}>
          <SeriesMaterials orgId={ORG} seriesId={SERIES} canEdit={over.canEdit ?? true} canView={false} canUpload={over.canUpload ?? true} />
        </I18nProvider>
      </QueryClientProvider>,
    );
    await sleep(15);
  });
  await settle();
  return el;
}

async function click(el: HTMLElement) {
  await act(async () => {
    el.click();
    await sleep(15);
  });
  await settle();
}
async function type(input: HTMLInputElement, value: string) {
  await act(async () => {
    Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value")?.set?.call(input, value);
    input.dispatchEvent(new Event("input", { bubbles: true }));
    await sleep(0);
  });
  await settle();
}
async function pick(input: HTMLInputElement, files: File[]) {
  Object.defineProperty(input, "files", { value: files, configurable: true });
  await act(async () => {
    input.dispatchEvent(new Event("change", { bubbles: true }));
    await sleep(15);
  });
  await settle();
}
/** Lets the queries answer and React paint what they changed. */
async function settle() {
  for (let i = 0; i < 3; i++) {
    await act(async () => {
      await sleep(15);
    });
  }
}
const png = (name: string) => new File([new Uint8Array([1, 2, 3])], name, { type: "image/png" });

describe("photos of a tour", () => {
  it("shows the list and the counter of the tour's limit (30)", async () => {
    const el = await mount();
    expect(byId(el, "series-media").textContent).toContain("Photos and videos");
    expect(el.querySelectorAll('[data-testid="mat-series-item"]')).toHaveLength(2);
    expect(byId(el, "mat-series").textContent).toContain("(2 of 30)");
    expect(vi.mocked(api.listPhotos).mock.calls[0].slice(0, 3)).toEqual(["series", ORG, SERIES]);
  });

  it("uploads several files one by one and names the file that was refused", async () => {
    const el = await mount();
    const input = byId(el, "mat-series-file") as HTMLInputElement;
    expect(input.multiple).toBe(true);
    await pick(input, [png("a.png"), png("notes.txt"), png("b.png")]);
    expect(api.uploadEventPhoto).toHaveBeenCalledTimes(2);
    expect(vi.mocked(api.addPhoto).mock.calls.map((c) => c[0])).toEqual(["series", "series"]);
    expect(el.querySelectorAll('[data-testid="mat-series-item"]')).toHaveLength(4);
    expect(byId(el, "mat-series-reject").textContent).toContain("notes.txt");
    expect(el.querySelector('[data-testid="mat-series-ok"]')).toBeNull();
  });

  it("offers no upload at the limit and skips the files that do not fit", async () => {
    photos = Array.from({ length: 29 }, (_, i) => photo(i + 1));
    const el = await mount();
    await pick(byId(el, "mat-series-file") as HTMLInputElement, [png("a.png"), png("b.png")]);
    expect(api.uploadEventPhoto).toHaveBeenCalledTimes(1);
    expect(byId(el, "mat-series-failure").textContent).toContain("b.png");
    expect(byId(el, "mat-series-failure").textContent).toContain("The list is full (the limit is 30)");
    expect(byId(el, "mat-series").textContent).toContain("(30 of 30)");
    expect(el.querySelector('[data-testid="mat-series-file"]')).toBeNull();
    expect(byId(el, "mat-series").textContent).toContain("The limit is 30");
  });

  it("says the list is full when the server refuses with series.gallery_full", async () => {
    vi.mocked(api.addPhoto).mockRejectedValueOnce(new ApiError(409, "series.gallery_full", "full"));
    const el = await mount();
    await pick(byId(el, "mat-series-file") as HTMLInputElement, [png("a.png")]);
    expect(byId(el, "mat-series-failure").textContent).toContain("The list is full (the limit is 30)");
  });

  it("says in words that a picture is not usable (series.invalid_media)", async () => {
    vi.mocked(api.addPhoto).mockRejectedValueOnce(new ApiError(422, "series.invalid_media", "bad"));
    const el = await mount();
    await pick(byId(el, "mat-series-file") as HTMLInputElement, [png("a.png")]);
    expect(byId(el, "mat-series-failure-text").textContent).toContain("We cannot use this picture. Upload it again.");
  });

  it("moves a photo down and sends the whole new order", async () => {
    const el = await mount();
    await click(byId(el, "mat-series-0-down"));
    expect(api.orderPhotos).toHaveBeenCalledWith("series", ORG, SERIES, ["p2", "p1"]);
    expect((byId(el, "mat-series-0-up") as HTMLButtonElement).disabled).toBe(true);
  });

  it("saves a caption at once", async () => {
    const el = await mount();
    await type(byId(el, "mat-series-0-caption") as HTMLInputElement, "  Prague  ");
    await click(byId(el, "mat-series-0-caption-save"));
    expect(api.patchPhotoCaption).toHaveBeenCalledWith("series", ORG, SERIES, "p1", "Prague");
  });

  it("removes a photo only after the question", async () => {
    const el = await mount();
    await click(byId(el, "mat-series-0-remove"));
    expect(api.deletePhoto).not.toHaveBeenCalled();
    await click(byId(document.body, "mat-series-confirm-submit"));
    expect(api.deletePhoto).toHaveBeenCalledWith("series", ORG, SERIES, "p1");
    expect(el.querySelectorAll('[data-testid="mat-series-item"]')).toHaveLength(1);
  });
});

describe("videos of a tour", () => {
  it("shows the counter of the tour's limit (10) and the player of each link", async () => {
    const el = await mount();
    expect(byId(el, "mat-videos").textContent).toContain("(2 of 10)");
    expect(byId(el, "mat-videos").textContent).toContain("Player: YouTube");
    expect(vi.mocked(api.listVideos).mock.calls[0].slice(0, 2)).toEqual([ORG, SERIES]);
    expect(vi.mocked(api.listVideos).mock.calls[0][3]).toBe("series");
  });

  it("refuses an invalid link before any request, in words", async () => {
    const el = await mount();
    await type(byId(el, "mat-video-url") as HTMLInputElement, "http://youtu.be/x");
    await click(byId(el, "mat-video-add"));
    expect(api.addVideo).not.toHaveBeenCalled();
    expect(byId(el, "mat-video-problem").textContent).toContain("Only links that start with https:// work.");
    await type(byId(el, "mat-video-url") as HTMLInputElement, "not a link");
    await click(byId(el, "mat-video-add"));
    expect(byId(el, "mat-video-problem").textContent).toContain("This is not a correct address.");
    expect(api.addVideo).not.toHaveBeenCalled();
  });

  it("previews the player and adds a valid link to the tour", async () => {
    const el = await mount();
    await type(byId(el, "mat-video-url") as HTMLInputElement, "https://vimeo.com/123");
    expect(byId(el, "mat-video-preview").textContent).toContain("Player: Vimeo");
    await click(byId(el, "mat-video-add"));
    expect(api.addVideo).toHaveBeenCalledWith(ORG, SERIES, "https://vimeo.com/123", "series");
    expect(el.querySelectorAll('[data-testid="mat-video-item"]')).toHaveLength(3);
  });

  it("words a link the server refuses (series.invalid_video_url)", async () => {
    vi.mocked(api.addVideo).mockRejectedValueOnce(new ApiError(422, "series.invalid_video_url", "bad"));
    const el = await mount();
    await type(byId(el, "mat-video-url") as HTMLInputElement, "https://example.com/v");
    await click(byId(el, "mat-video-add"));
    expect(byId(el, "mat-videos-error").textContent).toContain("We cannot use this video link.");
  });

  it("moves and removes a video", async () => {
    const el = await mount();
    await click(byId(el, "mat-video-0-down"));
    expect(api.orderVideos).toHaveBeenCalledWith(ORG, SERIES, ["v2", "v1"], "series");
    await click(byId(el, "mat-video-0-remove"));
    await click(byId(document.body, "mat-video-confirm-submit"));
    expect(api.deleteVideo).toHaveBeenCalledWith(ORG, SERIES, "v2", "series");
  });

  it("hides the link form at the limit of 10", async () => {
    videos = Array.from({ length: 10 }, (_, i) => video(i + 1));
    const el = await mount();
    expect(byId(el, "mat-videos").textContent).toContain("(10 of 10)");
    expect(el.querySelector('[data-testid="mat-video-url"]')).toBeNull();
  });
});

describe("a person who cannot change the tour", () => {
  it("sees the lists but no control that changes them", async () => {
    const el = await mount({ canEdit: false });
    expect(byId(el, "series-media-read-only")).not.toBeNull();
    expect(el.querySelectorAll('[data-testid="mat-series-item"]')).toHaveLength(2);
    expect(el.querySelectorAll('[data-testid="mat-video-item"]')).toHaveLength(2);
    for (const id of ["mat-series-file", "mat-series-0-down", "mat-series-0-remove", "mat-series-0-caption-save", "mat-video-url", "mat-video-add", "mat-video-0-remove"]) {
      expect(el.querySelector('[data-testid="' + id + '"]'), id).toBeNull();
    }
    expect((byId(el, "mat-series-0-caption") as HTMLInputElement).disabled).toBe(true);
  });

  it("without the right to upload sees no file field", async () => {
    const el = await mount({ canUpload: false });
    expect(el.querySelector('[data-testid="mat-series-file"]')).toBeNull();
    expect(el.querySelector('[data-testid="mat-series-0-remove"]')).not.toBeNull();
  });

  it("is in Russian too", async () => {
    const el = await mount({ locale: "ru" });
    expect(byId(el, "series-media").textContent).toContain("Фото и видео");
  });
});

describe("the tour's refusals in words", () => {
  it("maps every code of the photos and videos", () => {
    const key = (code: string) => seriesErrorKey(new ApiError(422, code, "x"));
    expect(key("series.invalid_media")).toBe("series.err.photoMedia");
    expect(key("series.invalid_video_url")).toBe("series.err.videoUrl");
    expect(key("series.photos_order_mismatch")).toBe("series.err.orderMismatch");
    expect(key("series.videos_order_mismatch")).toBe("series.err.orderMismatch");
    expect(key("series.not_found")).toBe("series.err.gone");
  });
});
