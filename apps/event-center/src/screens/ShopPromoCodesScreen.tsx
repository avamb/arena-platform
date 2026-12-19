import { useState } from "react";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { ConfirmPressDialog } from "@/components/ConfirmPressDialog";
import { ErrorNotice } from "@/components/ErrorNotice";
import { HowItWorks, ISSUE_NOTES, ISSUE_STEPS } from "@/components/HowItWorks";
import { NoShopAccess, ShopNav, ShopReadOnlyNote } from "@/components/ShopNav";
import { Badge, DownloadButton, Empty, ErrorBox, Loading } from "@/components/ui";
import { ApiError } from "@/lib/api/http";
import { fetchShopSettings } from "@/lib/api/shopApi";
import { createShopPromoBatch, deactivateShopPromoBatch, downloadShopPromoCodes, listShopPromoBatches, shopPromoKey } from "@/lib/api/shopPromoApi";
import type { ShopPromoBatch, ShopPromoBatchCreated } from "@/lib/api/types";
import { formatMoney } from "@/lib/format";
import { useI18n, type MessageKey } from "@/lib/i18n";
import { emptyPromoDraft, MAX_PROMO_CODES, parsePromoCodes, promoBatchRequest, type PromoDraft, type RejectedPromoCode } from "@/lib/shopPromo";
import { saleDateText, saleZone } from "@/lib/shopSales";
import { useOrg } from "@/screens/OrgLayout";

const TONES = { active: "ok", scheduled: "wait", ended: "neutral", deactivated: "bad" } as const;
type Effective = keyof typeof TONES;
const effective = (b: ShopPromoBatch): Effective => (b.effective_status in TONES ? (b.effective_status as Effective) : "ended");

/** The longest list of codes drawn at once; the rest is counted. */
export const SHOWN_CODES = 50;

type Translate = (key: MessageKey, vars?: Record<string, string | number>) => string;

function RejectedList({ items, t }: { items: readonly RejectedPromoCode[]; t: Translate }) {
  if (items.length === 0) return null;
  return (
    <ul data-testid="shop-promo-rejected">
      {items.slice(0, SHOWN_CODES).map((r, i) => (
        <li key={`${r.code}-${i}`}>{t("shop.promo.rejectedItem", { code: r.code, reason: t(`shop.promo.reject.${r.reason}`) })}</li>
      ))}
      {items.length > SHOWN_CODES && <li>{t("shop.promo.more", { n: items.length - SHOWN_CODES })}</li>}
    </ul>
  );
}

function PromoError({ error }: { error: unknown }) {
  const { t } = useI18n();
  if (error === null) return null;
  if (error instanceof ApiError && error.code === "shop.promo_batch_invalid") {
    const fields: Record<string, MessageKey> = {
      name: "shop.promo.nameError", discount_pct: "shop.promo.percentError", count: "shop.promo.countError",
      valid_from: "shop.promo.dateError", valid_until: "shop.promo.dateError",
      codes: "shop.promo.codesInvalid", min_order_after_discount_minor: "shop.promo.minOrderError",
    };
    const field = error.details?.field;
    return <p className="notice notice-bad" role="alert">{t((typeof field === "string" && fields[field]) || "shop.promo.invalid")}</p>;
  }
  if (error instanceof ApiError && error.code === "shop.promo_codes_conflict") {
    const codes = Array.isArray(error.details?.codes) ? error.details.codes.filter((c): c is string => typeof c === "string") : [];
    return (
      <div className="notice notice-bad" role="alert" data-testid="shop-promo-conflict">
        <p>{t("shop.promo.conflict")}</p>
        <ul>
          {codes.slice(0, SHOWN_CODES).map((c) => <li key={c}>{c}</li>)}
          {codes.length > SHOWN_CODES && <li>{t("shop.promo.more", { n: codes.length - SHOWN_CODES })}</li>}
        </ul>
      </div>
    );
  }
  return <ErrorNotice error={error} />;
}

export function PromoForm({ zone, currency, onCreated, onClose }: { zone: string; currency: string; onCreated: (result: ShopPromoBatchCreated) => void; onClose: () => void }) {
  const { orgId } = useOrg();
  const { t } = useI18n();
  const [draft, setDraft] = useState<PromoDraft>(emptyPromoDraft);
  const [problem, setProblem] = useState<MessageKey | null>(null);
  const [error, setError] = useState<unknown>(null);
  const [busy, setBusy] = useState(false);
  const set = (change: Partial<PromoDraft>) => setDraft((old) => ({ ...old, ...change }));

  const submit = async () => {
    const request = promoBatchRequest(draft, zone, Date.now(), currency);
    if (request.problem) {
      setProblem(`shop.promo.${request.problem}`);
      return;
    }
    setProblem(null);
    setError(null);
    setBusy(true);
    try {
      onCreated(await createShopPromoBatch(orgId, request.body));
    } catch (failure) {
      setError(failure);
    } finally {
      setBusy(false);
    }
  };

  const upload = draft.mode === "upload";
  const preview = upload && draft.codesText.trim() !== "" ? parsePromoCodes(draft.codesText) : null;
  const readFile = async (file: File | undefined) => {
    if (!file) return;
    const text = await file.text();
    setDraft((old) => ({ ...old, codesText: old.codesText.trim() === "" ? text : `${old.codesText.replace(/\s+$/, "")}\n${text}` }));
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
      <div className="actions" role="group" aria-label={t("shop.promo.mode")}>
        <button className={draft.mode === "generate" ? "btn btn-primary" : "btn"} type="button" aria-pressed={!upload}
          onClick={() => set({ mode: "generate" })} data-testid="shop-promo-mode-generate">{t("shop.promo.modeGenerate")}</button>
        <button className={upload ? "btn btn-primary" : "btn"} type="button" aria-pressed={upload}
          onClick={() => set({ mode: "upload" })} data-testid="shop-promo-mode-upload">{t("shop.promo.modeUpload")}</button>
      </div>
      {!upload && (
        <label>{t("shop.promo.count", { max: MAX_PROMO_CODES })}
          <input inputMode="numeric" value={draft.count} onChange={(e) => set({ count: e.target.value })} data-testid="shop-promo-count" />
        </label>
      )}
      {upload && (
        <>
          <label>{t("shop.promo.codes")}
            <textarea rows={6} value={draft.codesText} onChange={(e) => set({ codesText: e.target.value })} data-testid="shop-promo-codes" />
            <small>{t("shop.promo.codesHint", { max: MAX_PROMO_CODES })}</small>
          </label>
          <label>{t("shop.promo.file")}
            <input type="file" accept=".csv,.txt,text/csv,text/plain" onChange={(e) => { void readFile(e.target.files?.[0]); e.target.value = ""; }}
              data-testid="shop-promo-file" />
          </label>
          {preview && (
            <div data-testid="shop-promo-preview">
              <p>{t("shop.promo.previewSummary", { accepted: preview.accepted.length, rejected: preview.rejected.length })}</p>
              {preview.overLimit && <p className="notice notice-bad" role="alert">{t("shop.promo.codesLimitError", { max: MAX_PROMO_CODES })}</p>}
              <RejectedList items={preview.rejected} t={t} />
            </div>
          )}
        </>
      )}
      <label>{t("shop.promo.minOrder", { currency })}
        <input inputMode="decimal" value={draft.minOrder} onChange={(e) => set({ minOrder: e.target.value })} data-testid="shop-promo-min-order" />
        <small>{t("shop.promo.minOrderHint")}</small>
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
        <button className="btn btn-primary" type="submit" disabled={busy} data-testid="shop-promo-create">{t(upload ? "shop.promo.createUpload" : "shop.promo.create")}</button>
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
  const [created, setCreated] = useState<ShopPromoBatchCreated | null>(null);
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
      <HowItWorks title="shop.how.issue.title" intro="shop.how.issue.intro" steps={ISSUE_STEPS} notes={ISSUE_NOTES} testId="promo-how" />
      {!canManage && <ShopReadOnlyNote />}
      {batches.isError && <ErrorBox error={batches.error} onRetry={() => void batches.refetch()} />}
      {settings.isError && <ErrorBox error={settings.error} onRetry={() => void settings.refetch()} />}
      {(batches.isLoading || settings.isLoading) && <Loading />}
      {created && (
        <div className="notice" role="status" data-testid="shop-promo-created">
          <p>{t("shop.promo.created")}</p>
          {(created.accepted_codes.length > 0 || created.rejected_codes.length > 0) && (
            <>
              <p data-testid="shop-promo-created-summary">{t("shop.promo.previewSummary", { accepted: created.accepted_codes.length, rejected: created.rejected_codes.length })}</p>
              <RejectedList items={created.rejected_codes.map((r) => ({ code: r.code, reason: r.reason === "duplicate" ? "duplicate" : "format" }))} t={t} />
            </>
          )}
        </div>
      )}
      {creating && canManage && settings.data && (
        <PromoForm zone={zone} currency={settings.data.currency} onClose={() => setCreating(false)} onCreated={(result) => {
          stored();
          setCreating(false);
          setCreated(result);
        }} />
      )}
      {!creating && batches.data && (
        <>
          {canManage && (
            <button className="btn btn-primary" type="button" onClick={() => { setCreated(null); setCreating(true); }} data-testid="shop-promo-new">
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
                {b.min_order_after_discount_minor != null && settings.data && (
                  <p data-testid="shop-promo-min-shown">{t("shop.promo.minOrderShown", { amount: formatMoney(b.min_order_after_discount_minor, settings.data.currency, locale) })}</p>
                )}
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
