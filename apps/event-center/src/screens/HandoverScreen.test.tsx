// @vitest-environment jsdom
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { createMemoryHistory, createRootRoute, createRoute, createRouter, Outlet, RouterProvider } from "@tanstack/react-router";
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { HandoverEntry } from "@/lib/api/handoverApi";
import { I18nProvider } from "@/lib/i18n";
import { saveBlob } from "@/lib/tgDownload";
import { HandoverScreen } from "@/screens/HandoverScreen";
import { SessionScreen } from "@/screens/SessionScreen";

const { can } = vi.hoisted(() => ({ can: vi.fn() }));
vi.mock("@/screens/OrgLayout", () => ({
  useOrg: () => ({ orgId: "org", access: { can } }),
}));
vi.mock("@/lib/tgDownload", async (importOriginal) => ({
  ...await importOriginal<typeof import("@/lib/tgDownload")>(),
  saveBlob: vi.fn(),
}));

const sessionPath = "/o/org/events/event/sessions/session";
const apiPath = "/v1/organizations/org/events/event/sessions/session/handovers";
const fetched = vi.fn<(url: string, init: RequestInit) => Promise<Response>>();
const ticket: HandoverEntry = {
  source: "goods_ticket",
  target_id: "ticket",
  line_id: "ticket",
  buyer_name: "Тестовый покупатель",
  buyer_email: "buyer@example.test",
  buyer_phone: null,
  order_number: 42,
  product_name: "Набор",
  variant_name: "",
  quantity: 1,
  fulfillment_step: "",
  handed_over: false,
  handed_at: null,
  handed_by: null,
  handed_by_name: null,
};
const json = (body: unknown, status = 200) =>
  new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } });
const roots: Root[] = [];

beforeEach(() => {
  vi.spyOn(window, "scrollTo").mockImplementation(() => {});
  vi.stubGlobal("IS_REACT_ACT_ENVIRONMENT", true);
  vi.stubGlobal("fetch", fetched);
  fetched.mockReset();
  vi.mocked(saveBlob).mockReset();
  can.mockImplementation((permission: string) => permission === "shop.handover");
});

afterEach(() => {
  for (const root of roots.splice(0)) act(() => root.unmount());
  document.body.replaceChildren();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
});

async function mount(path = sessionPath + "/handovers") {
  const rootRoute = createRootRoute({ component: Outlet });
  const session = createRoute({
    getParentRoute: () => rootRoute,
    path: "/o/$orgId/events/$eventId/sessions/$sessionId",
    component: SessionScreen,
  });
  const handovers = createRoute({
    getParentRoute: () => rootRoute,
    path: "/o/$orgId/events/$eventId/sessions/$sessionId/handovers",
    component: HandoverScreen,
  });
  const router = createRouter({
    routeTree: rootRoute.addChildren([session, handovers]),
    history: createMemoryHistory({ initialEntries: [path] }),
  });
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const container = document.body.appendChild(document.createElement("div"));
  const root = createRoot(container);
  roots.push(root);
  await router.load();
  await act(async () => root.render(
    <QueryClientProvider client={client}>
      <I18nProvider locale="ru"><RouterProvider router={router} /></I18nProvider>
    </QueryClientProvider>,
  ));
  return container;
}

async function settled(assertion: () => void) {
  await vi.waitFor(async () => {
    await act(async () => {});
    assertion();
  });
}

function button(container: ParentNode, label: string) {
  const match = [...container.querySelectorAll("button")].find((item) => item.textContent === label);
  if (match === undefined) throw new Error(`Missing button: ${label}`);
  return match;
}

function enter(input: HTMLInputElement | HTMLTextAreaElement, value: string) {
  Object.getOwnPropertyDescriptor(Object.getPrototypeOf(input), "value")?.set?.call(input, value);
  input.dispatchEvent(new Event("input", { bubbles: true }));
}

describe("Handover screen", () => {
  it("opens from the session for pickup staff and explains the empty list", async () => {
    fetched.mockImplementation(async () => json({ items: [] }));
    const view = await mount(sessionPath);
    const link = view.querySelector<HTMLAnchorElement>('[data-testid="session-handovers-link"]')!;
    expect(link.getAttribute("href")).toBe(sessionPath + "/handovers");
    await act(async () => link.click());
    await settled(() => expect(view.textContent).toContain("На этом сеансе нет товаров к выдаче."));
    expect(view.querySelector("summary")?.textContent).toBe("Что здесь?");
    expect(fetched).toHaveBeenCalledTimes(1);
    expect(new URL(fetched.mock.calls[0][0]).pathname).toBe(apiPath);
  });

  it("requires pickup access on a direct link", async () => {
    can.mockReturnValue(false);
    const view = await mount();
    expect(view.querySelector('[role="alert"]')?.textContent).toContain("дать вам доступ к выдаче товаров");
    expect(fetched).not.toHaveBeenCalled();
  });

  it("marks the whole order, refreshes both lines and removes the mark only with a reason", async () => {
    let handed = false;
    let ticketHanded = false;
    const order = { ...ticket, source: "shop_order", target_id: "order", line_id: "line-1" } as const;
    const handedAt = "2026-12-14T12:00:00Z";
    fetched.mockImplementation(async (url, init) => {
      if (init.method === "PUT" || init.method === "POST") {
        if (new URL(url).pathname.endsWith("/goods_ticket/ticket")) ticketHanded = true;
        else handed = init.method === "PUT";
        return json({ changed: true });
      }
      const state = { handed_over: handed, handed_at: handed ? handedAt : null, handed_by_name: handed ? "Оператор" : null };
      return json({ items: [
        { ...order, ...state },
        { ...order, ...state, line_id: "line-2", product_name: "Пакет" },
        { ...ticket, handed_over: ticketHanded, handed_at: ticketHanded ? handedAt : null },
      ] });
    });
    const view = await mount();
    await settled(() => expect(view.querySelectorAll("tbody tr")).toHaveLength(3));
    const first = view.querySelector<HTMLTableRowElement>("tbody tr")!;
    expect([...first.cells].slice(0, 6).map((cell) => cell.textContent)).toEqual([
      "Тестовый покупатель", "buyer@example.test", "—", "42", "Набор", "1",
    ]);

    await act(async () => button(first, "Отметить выдачу").click());
    await settled(() => expect(view.querySelectorAll("time")).toHaveLength(2));
    expect(view.querySelector("time")?.dateTime).toBe(handedAt);
    expect(first.textContent).toContain("Оператор");
    const [, [markURL, mark]] = fetched.mock.calls;
    expect([new URL(markURL).pathname, mark.method, mark.body]).toEqual([apiPath + "/shop_order/order", "PUT", undefined]);

    await act(async () => button(first, "Снять отметку").click());
    const form = first.querySelector("form")!;
    await act(async () => enter(form.querySelector("textarea")!, "   "));
    expect(button(form, "Снять отметку").disabled).toBe(true);
    expect(fetched).toHaveBeenCalledTimes(3);
    await act(async () => enter(form.querySelector("textarea")!, "  Ошибочная отметка  "));
    await act(async () => button(form, "Снять отметку").click());
    await settled(() => expect(view.querySelectorAll("time")).toHaveLength(0));
    const [undoURL, undo] = fetched.mock.calls[3];
    expect([new URL(undoURL).pathname, undo.method, JSON.parse(String(undo.body))]).toEqual([
      apiPath + "/shop_order/order/unmark", "POST", { reason: "Ошибочная отметка" },
    ]);

    const ticketRow = view.querySelectorAll("tbody tr")[2];
    await act(async () => button(ticketRow, "Отметить выдачу").click());
    await settled(() => expect(ticketRow.querySelector("time")?.dateTime).toBe(handedAt));
    const [ticketURL, ticketMark] = fetched.mock.calls[5];
    expect([new URL(ticketURL).pathname, ticketMark.method]).toEqual([apiPath + "/goods_ticket/ticket", "PUT"]);
  });

  it("searches in the request body, pages results and downloads the full session workbook", async () => {
    fetched.mockImplementation(async (url, init) => {
      const path = new URL(url);
      if (path.pathname.endsWith("/export.xlsx")) {
        return new Response("mock workbook", { headers: { "Content-Disposition": 'attachment; filename="pickup.xlsx"' } });
      }
      const count = init.method === "POST" ? (path.searchParams.get("offset") === "0" ? 101 : 1) : 0;
      return json({ items: Array.from({ length: count }, (_, index) => ({ ...ticket, line_id: String(index) })) });
    });
    const view = await mount();
    await settled(() => expect(view.textContent).toContain("На этом сеансе нет товаров к выдаче."));
    await act(async () => enter(view.querySelector("input")!, " buyer@example.test "));
    await act(async () => button(view, "Найти").click());
    await settled(() => expect(view.querySelectorAll("tbody tr")).toHaveLength(100));
    await act(async () => button(view, "Следующая страница").click());
    await settled(() => expect(view.querySelectorAll("tbody tr")).toHaveLength(1));
    for (const [url, init] of fetched.mock.calls.slice(1)) {
      expect(new URL(url).pathname).toBe(apiPath + "/search");
      expect(new URL(url).searchParams.has("query")).toBe(false);
      expect(JSON.parse(String(init.body))).toEqual({ query: "buyer@example.test" });
    }
    expect(new URL(fetched.mock.calls[2][0]).searchParams.get("offset")).toBe("100");

    await act(async () => button(view, "Скачать Excel").click());
    await settled(() => expect(saveBlob).toHaveBeenCalledWith(expect.objectContaining({ filename: "pickup.xlsx" })));
    const [url, request] = fetched.mock.calls[3];
    expect(new URL(url).pathname + new URL(url).search).toBe(apiPath + "/export.xlsx");
    expect(request.method).toBe("GET");
    expect((request.headers as Record<string, string>).Accept).toBe("application/vnd.openxmlformats-officedocument.spreadsheetml.sheet");
  });
});
