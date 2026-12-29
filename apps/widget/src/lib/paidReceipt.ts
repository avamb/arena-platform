// The tab keeps only the opaque lookup token. Never expose a receipt to
// the hosted page's search for unfinished arena_checkout_token: entries.
export function paidReceipt(feed: string, event: string, session: string) {
  const key = 'arena_paid_receipt:' + JSON.stringify([
    feed, event, session, event || session ? '' : location.pathname,
  ]);
  return {
    restore(): string | null {
      try {
        const nav = performance.getEntriesByType('navigation')[0] as PerformanceNavigationTiming | undefined;
        if (nav?.type === 'reload' || nav?.type === 'back_forward') return sessionStorage.getItem(key);
      } catch { /* no navigation timing or storage */ }
      return null;
    },
    matches(token: string): boolean {
      try { return sessionStorage.getItem(key) === token; } catch { return false; }
    },
    save(token: string): boolean {
      try {
        sessionStorage.setItem(key, token);
        return sessionStorage.getItem(key) === token;
      } catch { return false; }
    },
    clear(): void {
      try { sessionStorage.removeItem(key); } catch { /* storage blocked */ }
    },
  };
}
