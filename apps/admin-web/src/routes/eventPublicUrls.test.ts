import { describe, expect, it } from "vitest";
import { channelSiteUrl, eventPublicUrls, hostedPageFailures, publicPageUrl } from "./eventPublicUrls";

const base = "https://tickets.example.com";

describe("eventPublicUrls", () => {
  it("uses the organization's slug in the event path and links both pages", () => {
    expect(eventPublicUrls(base, "published", "org", "show")).toEqual({
      unpublished: false,
      event: `${base}/org/show`,
      organization: `${base}/org`,
      promoter: null,
    });
  });

  it.each([undefined, null, "", " "])("marks a missing event slug (%s) as unpublished", (slug) => {
    expect(eventPublicUrls(base, "published", "org", slug)).toMatchObject({
      unpublished: true,
      event: null,
    });
  });

  it("marks a draft with a slug as unpublished", () => {
    expect(eventPublicUrls(base, "draft", "org", "show")).toMatchObject({
      unpublished: true,
      event: null,
    });
  });

  it("adds the promoter's top-level page", () => {
    expect(eventPublicUrls(base, "published", "org", "show", "brand")).toMatchObject({
      event: `${base}/org/show`,
      promoter: `${base}/brand`,
    });
  });

  it("requires an organization slug for the event and organization pages", () => {
    expect(eventPublicUrls(base, "published", undefined, "show")).toMatchObject({
      event: null,
      organization: null,
    });
  });

  it.each([undefined, "", "bad/url", "//example.com", "https:///example.com", "javascript:alert(1)", "https://example.com?q=1"])(
    "omits public links when the base is invalid (%s)",
    (invalid) => {
      expect(eventPublicUrls(invalid, "published", "org", "show", "brand")).toEqual({
        unpublished: false,
        event: null,
        organization: null,
        promoter: null,
      });
    },
  );
});

describe("publicPageUrl", () => {
  it("removes trailing slashes and encodes each slug as a path segment", () => {
    expect(publicPageUrl(`${base}/tickets///`, "org/name", "événement #2")).toBe(
      `${base}/tickets/org%2Fname/%C3%A9v%C3%A9nement%20%232`,
    );
    expect(publicPageUrl(base, "..")).toBeNull();
  });
});

describe("hostedPageFailures", () => {
  const publication = { feed_token_id: "feed" };
  const token = { id: "feed", is_active: true };
  const enabledChannel = {
    org_id: "org",
    settings: { hosted_page: { enabled: true } },
    feedTokens: [token],
  };
  const disabledChannel = { ...enabledChannel, settings: { hosted_page: { enabled: false } } };
  const inactiveChannel = { ...enabledChannel, feedTokens: [{ ...token, is_active: false }] };

  it("allows a published event with an active publication on an enabled channel", () => {
    expect(hostedPageFailures("published", "org", [publication], [disabledChannel, enabledChannel])).toEqual([]);
  });

  it.each(["draft", "cancelled", "archived"])("reports a non-published status (%s)", (status) => {
    expect(hostedPageFailures(status, "org", [publication], [enabledChannel])).toEqual(["notPublished"]);
  });

  it("requires a publication matching a token on a channel of the same organization", () => {
    expect(hostedPageFailures("published", "org", [], [enabledChannel])).toEqual(["noPublication"]);
    expect(hostedPageFailures("published", "org", [publication], [
      { ...enabledChannel, org_id: "another-org" },
      { ...enabledChannel, feedTokens: [{ ...token, id: "different-feed" }] },
    ])).toEqual(["noPublication"]);
  });

  it("requires the channel's hosted page to be enabled", () => {
    expect(hostedPageFailures("published", "org", [publication], [disabledChannel])).toEqual(["hostedPageDisabled"]);
  });

  it("requires the publication's token to be active", () => {
    expect(hostedPageFailures("published", "org", [publication], [inactiveChannel])).toEqual(["inactiveFeed"]);
  });

  it("requires an enabled channel and an active token on the same publication", () => {
    expect(hostedPageFailures("published", "org", [publication, { feed_token_id: "second-feed" }], [
      inactiveChannel,
      { ...disabledChannel, feedTokens: [{ ...token, id: "second-feed" }] },
    ])).toEqual(["hostedPageDisabled", "inactiveFeed"]);
  });
});

describe("channelSiteUrl", () => {
  it("links to the host and rejects values with an unexpected shape", () => {
    expect(channelSiteUrl("events.example.com")).toBe("https://events.example.com");
    expect(channelSiteUrl("example.com@another.example")).toBeNull();
    expect(channelSiteUrl("example.com/events")).toBeNull();
  });
});
