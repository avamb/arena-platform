import { ShopFunnel } from "@/components/funnel/ShopFunnel";
import { ScreenHelp } from "@/components/ScreenHelp";
import { NoShopAccess, ShopNav } from "@/components/ShopNav";
import { useI18n } from "@/lib/i18n";
import { useOrg } from "@/screens/OrgLayout";

/** The sales funnel of the shop (tab "Funnel" of the shop area). Needs `shop.read`. */
export function ShopFunnelScreen() {
  const { t } = useI18n();
  const { orgId, access } = useOrg();

  if (!access.can("shop.read")) return <NoShopAccess />;
  return (
    <section className="shop-page" aria-labelledby="shop-funnel-title">
      <div className="screen-head">
        <h1 id="shop-funnel-title">{t("shop.funnel.title")}</h1>
        <ScreenHelp screenId="shopFunnel" />
      </div>
      <ShopNav orgId={orgId} />
      <ShopFunnel key={orgId} orgId={orgId} />
    </section>
  );
}
