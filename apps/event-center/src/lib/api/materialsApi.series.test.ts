/** The tour's photos and videos go to the tour's routes with series_id and the owner type of a tour's picture. */
import { beforeEach, describe, expect, it, vi } from "vitest";

vi.mock("@/lib/api/http", async (orig) => ({ ...(await orig<typeof import("@/lib/api/http")>()), call: vi.fn(async () => ({})) }));

import { call } from "@/lib/api/http";
import { addPhoto, addVideo, deletePhoto, deleteVideo, listPhotos, listVideos, orderPhotos, orderVideos, patchPhotoCaption, uploadEventPhoto } from "@/lib/api/materialsApi";
import { API } from "@/lib/api/routes";

const last = () => vi.mocked(call).mock.calls.at(-1)?.[0] as { route: unknown; params?: Record<string, string>; body?: unknown; form?: FormData };
const scope = { org_id: "o1", series_id: "s1" };

beforeEach(() => vi.mocked(call).mockClear());

describe("tour photos", () => {
  it("use the tour's routes with series_id", async () => {
    await listPhotos("series", "o1", "s1");
    expect(last()).toMatchObject({ route: API.seriesPhotoList, params: scope });
    await addPhoto("series", "o1", "s1", "m1", null);
    expect(last()).toMatchObject({ route: API.seriesPhotoAdd, params: scope, body: { media_id: "m1", caption: null } });
    await patchPhotoCaption("series", "o1", "s1", "i1", "x");
    expect(last()).toMatchObject({ route: API.seriesPhotoPatch, params: { ...scope, item_id: "i1" }, body: { caption: "x" } });
    await deletePhoto("series", "o1", "s1", "i1");
    expect(last()).toMatchObject({ route: API.seriesPhotoDelete, params: { ...scope, item_id: "i1" } });
    await orderPhotos("series", "o1", "s1", ["a", "b"]);
    expect(last()).toMatchObject({ route: API.seriesPhotoOrder, params: scope, body: { item_ids: ["a", "b"] } });
  });

  it("upload with the owner type of a tour", async () => {
    await uploadEventPhoto("series", "o1", new Blob(["x"]), "image/png");
    expect(last().form?.get("owner_type")).toBe("event_series");
  });

  it("keep the event's routes for an event", async () => {
    await listPhotos("gallery", "o1", "e1");
    expect(last()).toMatchObject({ route: API.galleryList, params: { org_id: "o1", event_id: "e1" } });
  });
});

describe("tour videos", () => {
  it("use the tour's routes, and the event's by default", async () => {
    await listVideos("o1", "s1", undefined, "series");
    expect(last()).toMatchObject({ route: API.seriesVideoList, params: scope });
    await addVideo("o1", "s1", "https://youtu.be/x", "series");
    expect(last()).toMatchObject({ route: API.seriesVideoAdd, params: scope, body: { url: "https://youtu.be/x" } });
    await deleteVideo("o1", "s1", "v1", "series");
    expect(last()).toMatchObject({ route: API.seriesVideoDelete, params: { ...scope, video_id: "v1" } });
    await orderVideos("o1", "s1", ["a"], "series");
    expect(last()).toMatchObject({ route: API.seriesVideoOrder, params: scope, body: { video_ids: ["a"] } });
    await listVideos("o1", "e1");
    expect(last()).toMatchObject({ route: API.videoList, params: { org_id: "o1", event_id: "e1" } });
  });
});
