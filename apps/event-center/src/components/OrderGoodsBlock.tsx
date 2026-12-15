/**
 * The goods bought with the tickets of an order (spec 71): the lines, the
 * collection note, the money of the goods returned, the goods total and the
 * total payment. Ticket amounts stay on the order; goods refunds show here.
 */
import type { OrderGoods } from "@/lib/api/types";
import { formatMoney } from "@/lib/format";
import { useI18n, type MessageKey } from "@/lib/i18n";

export function OrderGoodsBlock({ goods, ticketTotal, currency }: { goods: OrderGoods[]; ticketTotal: number; currency: string }) {
  const { t, locale } = useI18n();
  if (goods.length === 0) return null;
  const money = (v: number) => formatMoney(v, currency, locale);
  const goodsTotal = goods.reduce((sum, g) => sum + g.total, 0);
  return (
    <div className="ord-goods" data-testid="order-goods">
      <h3>{t("order.goods.title")}</h3>
      {goods.map((g) => (
        <div key={g.id} data-testid="order-goods-order">
          <p className="muted small">
            {t("order.goods.number", { number: g.number })}
            {/* "paid" and "shipped" (handed over) need no word here. */}
            {g.status !== "paid" && g.status !== "shipped" && <> · {t(`shop.order.status.${g.status}` as MessageKey)}</>}
          </p>
          <ul className="ord-goods-lines">
            {g.items.map((item, i) => (
              <li key={i}>
                <span>
                  {[item.product_title, item.variant_title].filter((x) => x !== "").join(" · ")} × {item.qty}
                </span>{" "}
                <span className="num">{money(item.total)}</span>
              </li>
            ))}
          </ul>
          {g.pickup_text !== "" && <p className="small">{t("order.goods.pickup", { text: g.pickup_text })}</p>}
          {g.refunded_minor > 0 && <p className="small">{t("order.goods.refunded", { amount: money(g.refunded_minor) })}</p>}
        </div>
      ))}
      <dl className="facts-grid compact">
        <dt>{t("order.goods.total")}</dt>
        <dd className="num">{money(goodsTotal)}</dd>
        <dt className="strong">{t("order.goods.payment")}</dt>
        <dd className="num strong">{money(ticketTotal + goodsTotal)}</dd>
      </dl>
    </div>
  );
}
