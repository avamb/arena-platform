import type { ShopSale } from '../lib/api';
import { T } from '../lib/i18n';
import { esc } from '../lib/html';
import { sanitizeHtml } from '../lib/sanitize';
import { catalogGrid } from './catalog';
import { url, type Ctx } from './common';

export function saleView(ctx: Ctx, sale: ShopSale): string {
  const gridCtx = { ...ctx, shop: { ...ctx.shop, settings: { ...ctx.shop.settings, currency: sale.currency } } };
  const image = sale.image_url && /^https?:\/\//i.test(sale.image_url)
    ? `<img class="shop-sale__image" src="${esc(sale.image_url)}" alt="">`
    : '';
  const upcoming = sale.status === 'upcoming';
  const ended = sale.status === 'ended';
  const boundary = Date.parse(upcoming ? sale.starts_at : sale.ends_at);
  const mode = upcoming ? 'start' : 'end';
  const countdown = !ended && Number.isFinite(boundary)
    ? `<p data-sale-boundary="${boundary}"${sale.show_countdown ? ` data-countdown="${mode}"` : ''} hidden></p>`
    : '';
  return `<section class="shop-sale page-width">
    ${image}
    <h1>${esc(sale.title || T.saleTitle)}</h1>
    <div class="rte">${sanitizeHtml(sale.body_html)}</div>
    ${upcoming && !sale.show_countdown ? '<p>Акция ещё не началась.</p>' : ''}
    ${countdown}
    ${ended ? `<p>Акция закончилась. <a href="${esc(url(ctx, '/collections/all'))}">Открыть каталог</a></p>` : ''}
  </section>
  ${catalogGrid(gridCtx, sale.products, 'sale__grid')}`;
}
