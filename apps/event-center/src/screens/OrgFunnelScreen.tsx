import { SalesFunnel } from "@/components/funnel/SalesFunnel";
import { useI18n } from "@/lib/i18n";
import { useOrg } from "@/screens/OrgLayout";

/**
 * The sales funnel of the whole organization (all events together). Reached from
 * the Menu. It needs `report.read`, the same gate as the funnel of one event.
 */
export function OrgFunnelScreen() {
  const { t } = useI18n();
  const { orgId, orgName, access } = useOrg();

  return (
    <article aria-labelledby="org-funnel-title">
      <h1 id="org-funnel-title">{t("funnel.org.title")}</h1>
      {access.can("report.read") ? (
        <SalesFunnel orgId={orgId} />
      ) : (
        <p className="notice" data-testid="funnel-no-access">
          {t("funnel.noAccess", { org: orgName })}
        </p>
      )}
    </article>
  );
}
