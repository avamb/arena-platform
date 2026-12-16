import { useState } from "react";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { ConfirmPressDialog } from "@/components/ConfirmPressDialog";
import { ErrorNotice } from "@/components/ErrorNotice";
import { NoShopAccess, ShopNav, ShopReadOnlyNote } from "@/components/ShopNav";
import { Badge, DownloadButton, Empty, ErrorBox, Loading } from "@/components/ui";
import { ApiError } from "@/lib/api/http";
import { fetchShopSettings } from "@/lib/api/shopApi";
import { createShopPromoBatch, deactivateShopPromoBatch, downloadShopPromoCodes, listShopPromoBatches, shopPromoKey } from "@/lib/api/shopPromoApi";
import type { ShopPromoBatch } from "@/lib/api/types";
import { useI18n, type MessageKey } from "@/lib/i18n";
import { emptyPromoDraft, MAX_PROMO_CODES, promoBatchRequest, type PromoDraft } from "@/lib/shopPromo";
import { saleDateText, saleZone } from "@/lib/shopSales";
import { useOrg } from "@/screens/OrgLayout";

const TONES = { active: "ok", scheduled: "wait", ended: "neutral", deactivated: "bad" } as const;
type Effective = keyof typeof TONES;
const effective = (b: ShopPromoBatch): Effective => (b.effective_status in TONES ? (b.effective_status as Effective) : "ended");

function PromoError({ error }: { error: unknown }) {
  const { t } = useI18n();
  if (error === null) return null;
  if (error instanceof ApiError && error.code === "shop.promo_batch_invalid") {
    const fields: Record<string, MessageKey> = {
      name: "shop.promo.nameError", discount_pct: "shop.promo.percentError", count: "shop.promo.countError",
      valid_from: "shop.promo.dateError", valid_until: "shop.promo.dateError",
    };
    const field = error.details?.field;
    return <p className="notice notice-bad" role="alert">{t((typeof field === "string" && fields[field]) || "shop.promo.invalid")}</p>;
  }
  return <ErrorNotice error={error} />;
}

function PromoForm({ zone, onCreated, onClose }: { zone: string; onCreated: () => void; onClose: () => void }) {
  const { orgId } = useOrg();
  const { t } = useI18n();
  const [draft, setDraft] = useState<PromoDraft>(emptyPromoDraft);
  const [problem, setProblem] = useState<MessageKey | null>(null);
  const [error, setError] = useState<unknown>(null);
  const [busy, setBusy] = useState(false);
  const set = (change: Partial<PromoDraft>) => setDraft((old) => ({ ...old, ...change }));

  const submit = async () => {
    const request = promoBatchRequest(draft, zone, Date.now());
    if (request.problem) {
      setProblem(`shop.promo.${request.problem}`);
      return;
    }
    setProblem(null);
    setError(null);
    setBusy(true);
    try {
      await createShopPromoBatch(orgId, request.body);
      onCreated();
    } catch (failure) {
      setError(failure);
    } finally {
      setBusy(false);
    }
  };

  return (
    <form noValidate onSubmit={(e) => { e.preventDefault(); void submit(); }} data-testid="shop-promo-form">
      <h2>{t("shop.promo.new")}</h2>
      <label>{t("shop.promo.name")}
        <input value={draft.name} maxLength={200} onChange={(e) => set({ name: e.target.value })} data-testid="shop-promo-name" />
      </label>
      <label>{t("shop.promo.percent")}
        <input inputMode="numeric" value={draft.percent} onChange={(e) => set({ percent: e.target.value })} data-testid="shop-promo-percent" />
      </label>
      <label>{t("shop.promo.count", { max: MAX_PROMO_CODES })}
        <input inputMode="numeric" value={draft.count} onChange={(e) => set({ count: e.target.value })} data-testid="shop-promo-count" />
      </label>
      <label>{t("shop.promo.from", { zone })}
        <input type="datetime-local" value={draft.from} onChange={(e) => set({ from: e.target.value })} />
        <small>{t("shop.promo.fromHint")}</small>
      </label>
      <label>{t("shop.promo.until", { zone })}
        <input type="datetime-local" value={draft.until} onChange={(e) => set({ until: e.target.value })} />
        <small>{t("shop.promo.untilHint")}</small>
      </label>
      {problem && <p className="notice notice-bad" role="alert">{t(problem)}</p>}
      <PromoError error={error} />
      <div className="actions">
        <button className="btn btn-primary" type="submit" disabled={busy} data-testid="shop-promo-create">{t("shop.promo.create")}</button>
        <button className="btn" type="button" disabled={busy} onClick={onClose}>{t("shop.promo.cancel")}</button>
      </div>
    </form>
  );
}

function validity(b: ShopPromoBatch, zone: string, locale: string, t: (key: MessageKey, vars?: Record<string, string | number>) => string): string {
  const from = b.valid_from ? saleDateText(b.valid_from, zone, locale) : null;
  const until = b.valid_until ? saleDateText(b.valid_until, zone, locale) : null;
  if (from && until) return t("shop.promo.validBoth", { from, until });
  if (from) return t("shop.promo.validFrom", { from });
  if (until) return t("shop.promo.validUntil", { until });
  return t("shop.promo.validAlways");
}

export function ShopPromoCodesScreen() {
  const { orgId } = useOrg();
  return <ShopPromoCodesPage key={orgId} />;
}

function ShopPromoCodesPage() {
  const { orgId, access } = useOrg();
  const { t, locale } = useI18n();
  const client = useQueryClient();
  const canRead = access.can("shop.read");
  const canManage = access.can("shop.manage");
  const [creating, setCreating] = useState(false);
  const [created, setCreated] = useState(false);
  const [stopping, setStopping] = useState<ShopPromoBatch | null>(null);
  const batches = useQuery({ queryKey: shopPromoKey(orgId), queryFn: () => listShopPromoBatches(orgId), enabled: canRead, refetchInterval: 30_000 });
  const settings = useQuery({ queryKey: ["shopSettings", orgId], queryFn: () => fetchShopSettings(orgId), enabled: canRead });
  const zone = settings.data ? saleZone(settings.data) : "UTC";
  const stored = () => void client.invalidateQueries({ queryKey: shopPromoKey(orgId) });

  if (!canRead) return <NoShopAccess />;
  return (
    <section className="shop-page" aria-labelledby="shop-promo-title">
      <div className="screen-head">
        <h1 id="shop-promo-title">{t("shop.promo.title")}</h1>
      </div>
      <ShopNav orgId={orgId} />
      <p>{t("shop.promo.intro")}</p>
      {!canManage && <ShopReadOnlyNote />}
      {batches.isError && <ErrorBox error={batches.error} onRetry={() => void batches.refetch()} />}
      {settings.isError && <ErrorBox error={settings.error} onRetry={() => void settings.refetch()} />}
      {(batches.isLoading || settings.isLoading) && <Loading />}
      {created && <p className="notice" role="status" data-testid="shop-promo-created">{t("shop.promo.created")}</p>}
      {creating && canManage && settings.data && (
        <PromoForm zone={zone} onClose={() => setCreating(false)} onCreated={() => {
          stored();
          setCreating(false);
          setCreated(true);
        }} />
      )}
      {!creating && batches.data && (
        <>
          {canManage && (
            <button className="btn btn-primary" type="button" onClick={() => { setCreated(false); setCreating(true); }} data-testid="shop-promo-new">
              {t("shop.promo.new")}
            </button>
          )}
          {batches.data.items.length === 0 && <Empty>{t("shop.promo.empty")}</Empty>}
          <ul className="cards">
            {batches.data.items.map((b) => (
              <li key={b.id} className="card" data-testid="shop-promo-row">
                <h2>{b.name}</h2>
                <Badge tone={TONES[effective(b)]}>{t(`shop.promo.status.${effective(b)}`)}</Badge>
                <p>{t("shop.promo.discount", { percent: b.discount_pct })} · {validity(b, zone, locale, t)}</p>
                <p data-testid="shop-promo-counts">{t("shop.promo.counts", { used: b.used_count, reserved: b.reserved_count, unused: b.unused_count, total: b.code_count })}</p>
                {canManage && (
                  <div className="actions">
                    <DownloadButton label="shop.promo.csv" testId="shop-promo-csv" fetchFile={() => downloadShopPromoCodes(orgId, b.id, locale)} />
                    {b.status === "active" && (
                      <button className="btn" type="button" onClick={() => setStopping(b)} data-testid="shop-promo-deactivate">{t("shop.promo.deactivate")}</button>
                    )}
                  </div>
                )}
              </li>
            ))}
          </ul>
        </>
      )}
      {stopping && (
        <ConfirmPressDialog title={t("shop.promo.deactivateTitle")} subject={stopping.name} explain={t("shop.promo.deactivateExplain")}
          confirmLabel={t("shop.promo.deactivate")} testId="shop-promo-deactivate-confirm" onCancel={() => setStopping(null)}
          onConfirm={async () => {
            await deactivateShopPromoBatch(orgId, stopping.id);
            stored();
            setStopping(null);
          }} />
      )}
    </section>
  );
}
