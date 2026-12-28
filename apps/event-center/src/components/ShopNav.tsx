/**
 * The sections of the Shop area: products, orders, settings. Every one needs
 * `shop.read`, so the nav is drawn only on screens that already know the
 * person has it. When the shop module ended and only the orders are left
 * (spec 61), the nav holds the orders alone.
 */
import { Link } from "@tanstack/react-router";
import { useI18n } from "@/lib/i18n";
import { useOrg } from "@/screens/OrgLayout";
import { useShopMode } from "@/screens/ShopGate";

export function ShopNav({ orgId }: { orgId: string }) {
  const { t } = useI18n();
  // After the module ended only the orders are left (spec 61, section 5).
  const ordersOnly = useShopMode() === "orders_only";
  const active = { "aria-current": "page" as const, className: "tab active" };
  return (
    <nav aria-label={t("shop.nav.label")} className="tabs" data-testid="shop-nav">
      {!ordersOnly && (
        <Link to="/o/$orgId/shop/products" params={{ orgId }} search={{}} className="tab" activeProps={active} data-testid="shop-nav-products">
          {t("shop.nav.products")}
        </Link>
      )}
      <Link to="/o/$orgId/shop/orders" params={{ orgId }} search={{}} className="tab" activeProps={active} data-testid="shop-nav-orders">
        {t("shop.nav.orders")}
      </Link>
      <Link to="/o/$orgId/shop/subscriptions" params={{ orgId }} className="tab" activeProps={active} data-testid="shop-nav-subscriptions">
        {t("sub.nav.tab")}
      </Link>
      {!ordersOnly && (
        <Link to="/o/$orgId/shop/sales" params={{ orgId }} className="tab" activeProps={active} data-testid="shop-nav-sales">
          {t("shop.sale.title")}
        </Link>
      )}
      {!ordersOnly && (
        <Link to="/o/$orgId/shop/promo-codes" params={{ orgId }} className="tab" activeProps={active} data-testid="shop-nav-promo">
          {t("shop.promo.title")}
        </Link>
      )}
      {!ordersOnly && (
        <Link to="/o/$orgId/shop/counter-promos" params={{ orgId }} className="tab" activeProps={active} data-testid="shop-nav-counter">
          {t("shop.counter.title")}
        </Link>
      )}
      {!ordersOnly && (
        <Link to="/o/$orgId/shop/funnel" params={{ orgId }} className="tab" activeProps={active} data-testid="shop-nav-funnel">
          {t("shop.nav.funnel")}
        </Link>
      )}
      {!ordersOnly && (
        <Link to="/o/$orgId/shop/settings" params={{ orgId }} className="tab" activeProps={active} data-testid="shop-nav-settings">
          {t("shop.nav.settings")}
        </Link>
      )}
    </nav>
  );
}

/** What a person sees when their role holds no shop access in this organization. */
export function NoShopAccess() {
  const { t } = useI18n();
  const { orgName } = useOrg();
  return (
    <section aria-labelledby="shop-title">
      <h1 id="shop-title">{t("shop.title")}</h1>
      <p className="notice" role="status" data-testid="shop-no-access">
        {t("shop.noAccess", { org: orgName })}
      </p>
    </section>
  );
}

/** A line for a person who can read the shop but not change it. */
export function ShopReadOnlyNote() {
  const { t } = useI18n();
  return (
    <p className="notice" role="status" data-testid="shop-read-only">
      {t("shop.readOnly")}
    </p>
  );
}
