// @vitest-environment jsdom
/**
 * The pictures of "Shop at the event": the production CSP allows `img-src 'self' data: blob:` only, so the address
 * the API gives in `offer.product.image` must never reach an <img>; the picture is read by media id as a blob.
 */
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

vi.mock("@/lib/api/shopApi", () => ({ fetchEventShopOffers: vi.fn(), listShopProducts: vi.fn(), saveEventShopOffers: vi.fn() }));
vi.mock("@/lib/api/endpoints", () => ({ fetchMediaObject: vi.fn() }));
vi.mock("@/lib/posterImage", () => ({ browserLoadDeps: vi.fn(), loadPosterBlob: vi.fn() }));

import { EventShopOffersSection } from "@/components/EventShopOffersSection";
import { listShopProducts, fetchEventShopOffers } from "@/lib/api/shopApi";
import type { EventShopOffers, ShopProductList } from "@/lib/api/types";
import { I18nProvider } from "@/lib/i18n";
import { loadPosterBlob } from "@/lib/posterImage";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const RAW = "https://api.example.test/v1/media-files/m1?sig=x";
const roots: Root[] = [];

function product(id: string, mediaId: string, status = "active") {
  return { id, title: id, kind: "physical", status, images: [{ media_id: mediaId, alt: "" }], variants: [] };
}

beforeEach(() => {
  vi.mocked(fetchEventShopOffers).mockResolvedValue({
    version: "1",
    currency: "EUR",
    offers: [{ product_id: "p1", max_per_order: 1, cutoff_minutes: 60, unsellable_reason: null, variants: [], product: { id: "p1", title: "Riesling", slug: "r", status: "draft", kind: "physical", image: RAW } }],
  } as unknown as EventShopOffers);
  vi.mocked(listShopProducts).mockImplementation((_org, status) => {
    const all = [product("p1", "m1", "draft"), product("p2", "m2")];
    return Promise.resolve({ products: all.filter((p) => status === undefined || p.status === status) } as unknown as ShopProductList);
  });
  vi.mocked(loadPosterBlob).mockReset();
  vi.mocked(loadPosterBlob).mockImplementation((_deps, id) => Promise.resolve({ kind: "ok", blob: new Blob([id]), width: 1, height: 1 }));
  let n = 0;
  URL.createObjectURL = vi.fn(() => `blob:picture-${++n}`);
  URL.revokeObjectURL = vi.fn();
});

afterEach(() => {
  while (roots.length > 0) act(() => (roots.pop() as Root).unmount());
  document.body.innerHTML = "";
});

const settle = () => act(async () => void (await new Promise((r) => setTimeout(r, 10))));

async function mount(canViewMedia: boolean): Promise<HTMLElement> {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const el = document.createElement("div");
  document.body.appendChild(el);
  const root = createRoot(el);
  roots.push(root);
  await act(async () => {
    root.render(
      <QueryClientProvider client={client}>
        <I18nProvider locale="en">
          <EventShopOffersSection orgId="o1" eventId="e1" canViewMedia={canViewMedia} />
        </I18nProvider>
      </QueryClientProvider>,
    );
  });
  await settle();
  return el;
}

async function add(el: HTMLElement, id: string) {
  const select = el.querySelector('[data-testid="event-shop-add-select"]') as HTMLSelectElement;
  await act(async () => {
    Object.getOwnPropertyDescriptor(HTMLSelectElement.prototype, "value")?.set?.call(select, id);
    select.dispatchEvent(new Event("change", { bubbles: true }));
  });
  await act(async () => (el.querySelector('[data-testid="event-shop-add"]') as HTMLButtonElement).click());
  await settle();
}

const sources = (el: HTMLElement) => [...el.querySelectorAll("img")].map((i) => i.getAttribute("src"));

describe("EventShopOffersSection pictures", () => {
  it("draws saved and just added rows from blobs, never from the API address", async () => {
    const el = await mount(true);
    expect(sources(el)).toEqual(["blob:picture-1"]);
    await add(el, "p2");
    expect(sources(el)).toEqual(["blob:picture-1", "blob:picture-2"]);
    expect(vi.mocked(loadPosterBlob).mock.calls.map((c) => c[1])).toEqual(["m1", "m2"]);
  });

  it("asks for no picture without media.read", async () => {
    const el = await mount(false);
    expect(sources(el)).toEqual([]);
    expect(loadPosterBlob).not.toHaveBeenCalled();
  });
});
