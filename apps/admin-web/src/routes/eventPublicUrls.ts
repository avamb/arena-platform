export function publicPageUrl(
  base: string | undefined,
  ...slugs: (string | null | undefined)[]
): string | null {
  const rawBase = base?.trim();
  if (!rawBase || !/^https?:\/\/[^/\\]/i.test(rawBase)) return null;

  try {
    const url = new URL(rawBase);
    if (url.username || url.password || url.search || url.hash) return null;

    const segments = [];
    for (const slug of slugs) {
      if (!slug?.trim() || slug === "." || slug === "..") return null;
      segments.push(encodeURIComponent(slug));
    }

    const path = url.pathname.replace(/\/+$/, "");
    return [url.origin + path, ...segments].join("/");
  } catch {
    return null;
  }
}

export function eventPublicUrls(
  base: string | undefined,
  status: string,
  orgSlug: string | undefined,
  eventSlug: string | null | undefined,
  promoterSlug?: string | null,
) {
  const unpublished = status === "draft" || !eventSlug?.trim();
  return {
    unpublished,
    event: unpublished ? null : publicPageUrl(base, orgSlug, eventSlug),
    organization: publicPageUrl(base, orgSlug),
    promoter: publicPageUrl(base, promoterSlug),
  };
}

interface HostedPageChannel {
  readonly org_id: string;
  readonly settings?: {
    readonly hosted_page?: { readonly enabled?: boolean | string };
  };
  readonly feedTokens: readonly { readonly id: string; readonly is_active: boolean }[];
}

type HostedPageFailure = "notPublished" | "noPublication" | "hostedPageDisabled" | "inactiveFeed";

export function hostedPageFailures(
  status: string,
  orgId: string,
  publications: readonly { readonly feed_token_id: string }[],
  channels: readonly HostedPageChannel[],
): HostedPageFailure[] {
  const failures: HostedPageFailure[] = [];
  if (status !== "published") failures.push("notPublished");
  const publishedIds = new Set(publications.map(({ feed_token_id }) => feed_token_id));
  const matches = channels
    .filter((channel) => channel.org_id === orgId)
    .flatMap(({ settings, feedTokens }) => {
      // GetHostedPageResolution compares the JSON value as text.
      const enabled = settings?.hosted_page?.enabled;
      return feedTokens.filter(({ id }) => publishedIds.has(id)).map(({ is_active }) => ({
        enabled: enabled === true || enabled === "true",
        active: is_active,
      }));
    });

  if (matches.length === 0) {
    failures.push("noPublication");
  } else if (!matches.some(({ enabled, active }) => enabled && active)) {
    if (matches.some(({ enabled }) => !enabled)) failures.push("hostedPageDisabled");
    if (matches.some(({ active }) => !active)) failures.push("inactiveFeed");
  }
  return failures;
}

export function channelSiteUrl(domain: string): string | null {
  // The API returns normalized hostnames with no scheme, port or path.
  return /^[a-z0-9-]+(?:\.[a-z0-9-]+)+$/i.test(domain)
    ? publicPageUrl(`https://${domain}`)
    : null;
}
