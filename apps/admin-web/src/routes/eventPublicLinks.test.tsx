import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { renderToStaticMarkup } from "react-dom/server";
import { afterAll, describe, expect, it, vi } from "vitest";
import { I18nProvider } from "@/lib/i18n/I18nContext";
import { EventPageLink } from "./events";

vi.hoisted(() => {
  vi.stubEnv("VITE_PUBLIC_TICKETS_URL", "https://tickets.example.test");
});

vi.mock("@/lib/auth/useAuth", () => ({
  useAuth: () => ({
    permissions: new Set(["publication.read", "channel.read", "feed_token.read"]),
  }),
}));

afterAll(() => vi.unstubAllEnvs());

const event = { id: "event", org_id: "org", slug: "show", status: "published" } as const;
const channelListKey = ["organizations", event.org_id, "channels"];

async function renderLink(confirmedChannel: boolean) {
  const client = new QueryClient({ defaultOptions: { queries: { retryOnMount: false } } });
  const channels = ["primary", "neighbor"].map((id) => ({
    id,
    org_id: event.org_id,
    settings: { hosted_page: { enabled: true } },
  }));
  client.setQueryData(["events", "detail", event.id, "publications"], {
    publications: [{ feed_token_id: "published-feed" }],
  });
  client.setQueryData(channelListKey, { channels });

  await Promise.allSettled(channels.map(({ id }) => client.fetchQuery({
    queryKey: [...channelListKey, id, "feed-tokens"],
    retry: false,
    queryFn: async () => {
      if (confirmedChannel && id === "primary") {
        return { feed_tokens: [{ id: "published-feed", is_active: true }] };
      }
      throw new Error("Could not load channel feed tokens");
    },
  })));

  return renderToStaticMarkup(
    <QueryClientProvider client={client}>
      <I18nProvider initialLocale="ru">
        <EventPageLink event={event} orgSlug="organizer" />
      </I18nProvider>
    </QueryClientProvider>,
  );
}

describe("EventPageLink", () => {
  it("opens a confirmed publication when another channel's feed query failed", async () => {
    const html = await renderLink(true);

    expect(html).toContain('<a href="https://tickets.example.test/organizer/show"');
    expect(html).not.toContain("Не удалось проверить публикацию");
  });

  it("disables the link when feed query errors prevent confirming a publication", async () => {
    const html = await renderLink(false);

    expect(html).toContain('<button type="button" disabled="" aria-label="Открыть страницу мероприятия"');
    expect(html).toContain("Не удалось проверить публикацию");
    expect(html).not.toContain("<a ");
  });
});
