import type { SubPlan } from '../lib/api';

/** A plan as GET /v1/public/shop/{org}/subscription-plans/{slug} answers it (PublicShopSubscriptionPlan). */
export const plan: SubPlan = {
  id: '00000000-0000-4000-8000-000000000001',
  slug: 'monthly',
  title: 'Monthly box',
  description: 'A box a month.',
  currency: 'ILS',
  timezone: 'Asia/Jerusalem',
  box_sizes: [3, 6],
  charge_hour_local: 10,
  shipping_fee_minor: 2000,
  max_cycle_minor: 500000,
  ship_countries: ['IL'],
  min_age: 18,
  max_skips_per_year: 2,
  skip_notice_days: 3,
  terms_version: 2,
  terms_text: 'Terms\nof the box.',
  variants: [
    { variant_id: 'v1', product_slug: 'a', product_title: 'Good A', variant_title: '', price_minor: 3000, image_url: '', available: true },
    { variant_id: 'v2', product_slug: 'b', product_title: 'Good B', variant_title: 'Large', price_minor: 4500, image_url: 'https://cdn.test/b.jpg', available: true },
    { variant_id: 'v3', product_slug: 'c', product_title: 'Good C', variant_title: '', price_minor: 1000, image_url: '', available: false },
  ],
  captcha_site_key: '',
};
