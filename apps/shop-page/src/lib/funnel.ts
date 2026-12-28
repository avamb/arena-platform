/**
 * funnel.ts - the anonymous step counters of the shop's sales funnel:
 * POST /v1/public/shop/{org_slug}/funnel. The body carries the step, the product's slug and two
 * ad labels, nothing about the buyer. A counter is never waited for and a failure of it is
 * swallowed: it must not touch the buyer's way to the payment.
 */

import { API_BASE } from './api';
import type { FunnelLabels } from './attribution';

export type FunnelStep = 'shop_view' | 'product_view' | 'add_to_cart' | 'checkout_open';

/** What this page load has already sent (the server dedupes the rest). */
const sent = new Set<string>();

export function reportStep(org: string, step: FunnelStep, labels: FunnelLabels, productSlug?: string): void {
  try {
    const body = JSON.stringify({
      step,
      product_slug: productSlug || undefined,
      utm_source: labels.utm_source || undefined,
      utm_campaign: labels.utm_campaign || undefined,
    });
    const key = org + '\n' + body;
    if (sent.has(key)) return;
    sent.add(key);
    fetch(`${API_BASE}/v1/public/shop/${encodeURIComponent(org)}/funnel`, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body,
      keepalive: true,
      credentials: 'omit',
    }).catch(() => {});
  } catch {
    /* a counter only */
  }
}
