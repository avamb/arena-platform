import { useState } from "react";
import { DownloadButton } from "@/components/ui";
import { downloadShopPurchases } from "@/lib/api/shopApi";
import { addDays, isIsoDay, todayInZone } from "@/lib/dates";
import { useI18n } from "@/lib/i18n";

export function ShopPurchasesExport({ orgId, timezone, loading }: { orgId: string; timezone?: string; loading: boolean }) {
  const { t, locale } = useI18n();
  const [picked, setPicked] = useState<{ from: string; to: string } | null>(null);
  const today = todayInZone(timezone);
  const range = picked ?? { from: addDays(today, -29), to: today };
  const valid = isIsoDay(range.from) && isIsoDay(range.to) && range.to >= range.from && range.to <= addDays(range.from, 365);

  return (
    <section aria-labelledby="shop-purchases-title">
      <h2 id="shop-purchases-title">{t("shop.purchases.title")}</h2>
      <p className="muted">{t("shop.purchases.privacy")}</p>
      <div className="shop-filters">
        <div>
          <label htmlFor="shop-purchases-from">{t("shop.orders.f.from")}</label>
          <input id="shop-purchases-from" type="date" value={range.from} disabled={loading} onChange={(e) => setPicked({ ...range, from: e.target.value })} />
        </div>
        <div>
          <label htmlFor="shop-purchases-to">{t("shop.orders.f.to")}</label>
          <input id="shop-purchases-to" type="date" value={range.to} disabled={loading} onChange={(e) => setPicked({ ...range, to: e.target.value })} />
        </div>
        <div className="shop-filters-actions">
          <DownloadButton label="shop.purchases.excel" disabled={loading || !valid} fetchFile={() => downloadShopPurchases(orgId, range, "xlsx", locale)} />
          <DownloadButton label="shop.purchases.csv" disabled={loading || !valid} fetchFile={() => downloadShopPurchases(orgId, range, "csv", locale)} />
        </div>
      </div>
      {!valid && <p role="status">{t("shop.purchases.period")}</p>}
    </section>
  );
}
