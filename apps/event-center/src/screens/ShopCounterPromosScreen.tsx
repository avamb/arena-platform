import { useState } from "react";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { ConfirmPressDialog } from "@/components/ConfirmPressDialog";
import { ErrorNotice } from "@/components/ErrorNotice";
import { COUNTER_NOTES, COUNTER_STEPS, HowItWorks } from "@/components/HowItWorks";
import { NoShopAccess, ShopNav, ShopReadOnlyNote } from "@/components/ShopNav";
import { Badge, DownloadButton, Empty, ErrorBox, Loading } from "@/components/ui";
import { ApiError } from "@/lib/api/http";
import { fetchShopSettings } from "@/lib/api/shopApi";
import {
  createShopCounterPromo, downloadIssuedCounterCodes, listShopCounterPromos, previewShopCounterPromoCodes,
  saveShopCounterPromoCodes, shopCounterPromoKey, updateShopCounterPromo,
} from "@/lib/api/shopCounterPromoApi";
import { listShopPromoBatches, shopPromoKey } from "@/lib/api/shopPromoApi";
import type { ShopCounterPromo, ShopCounterPromoCodesPreview, ShopPromoBatch } from "@/lib/api/types";
import {
  bytesToBase64, codesRequest, COUNTER_TONES, counterCreateRequest, counterDraftOf, counterEditable, counterEffective,
  counterLowStock, counterMoves, counterNoCodes, counterPatchRequest, emptyCounterDraft, MAX_CONDITIONS, MAX_UPLOAD_BYTES,
  type CodesSource, type CounterPromoDraft,
} from "@/lib/counterPromo";
import { useI18n, type MessageKey } from "@/lib/i18n";
import { saleDateText, saleZone } from "@/lib/shopSales";
import { useOrg } from "@/screens/OrgLayout";

/** The longest list of rejected records drawn at once; the rest is counted. */
export const SHOWN_REJECTED = 50;

function CounterError({ error }: { error: unknown }) {
  const { t } = useI18n();
  if (error === null) return null;
  if (error instanceof ApiError && error.code === "shop.counter_promo_active_exists") {
    return <p className="notice notice-bad" role="alert" data-testid="counter-active-exists">{t("shop.counter.activeExists")}</p>;
  }
  return <ErrorNotice error={error} />;
}

export function CounterPromoForm({ zone, batches, initial, onSaved, onClose }: {
  zone: string;
  batches: readonly ShopPromoBatch[];
  /** An existing promo to change; none for a new one. */
  initial?: ShopCounterPromo;
  onSaved: (promo: ShopCounterPromo) => void;
  onClose: () => void;
}) {
  const { orgId } = useOrg();
  const { t } = useI18n();
  const [draft, setDraft] = useState<CounterPromoDraft>(() => (initial ? counterDraftOf(initial, zone) : emptyCounterDraft()));
  const [problem, setProblem] = useState<MessageKey | null>(null);
  const [error, setError] = useState<unknown>(null);
  const [busy, setBusy] = useState(false);
  const set = (change: Partial<CounterPromoDraft>) => setDraft((old) => ({ ...old, ...change }));
  const toggle = (id: string) => set({ excluded: draft.excluded.includes(id) ? draft.excluded.filter((x) => x !== id) : [...draft.excluded, id] });

  const submit = async () => {
    const send = async (): Promise<ShopCounterPromo | MessageKey> => {
      if (initial) {
        const built = counterPatchRequest(draft, zone);
        return built.problem ? `shop.counter.${built.problem}` : updateShopCounterPromo(orgId, initial.id, built.body);
      }
      const built = counterCreateRequest(draft, zone);
      return built.problem ? `shop.counter.${built.problem}` : createShopCounterPromo(orgId, built.body);
    };
    setProblem(null);
    setError(null);
    setBusy(true);
    try {
      const result = await send();
      if (typeof result === "string") setProblem(result);
      else onSaved(result);
    } catch (failure) {
      setError(failure);
    } finally {
      setBusy(false);
    }
  };

  return (
    <form noValidate onSubmit={(e) => { e.preventDefault(); void submit(); }} data-testid="counter-form">
      <h2>{t(initial ? "shop.counter.edit" : "shop.counter.new")}</h2>
      <label>{t("shop.counter.name")}
        <input value={draft.name} maxLength={200} onChange={(e) => set({ name: e.target.value })} data-testid="counter-name" />
        <small>{t("shop.counter.nameHint")}</small>
      </label>
      <label>{t("shop.counter.partner")}
        <input value={draft.partner} maxLength={200} onChange={(e) => set({ partner: e.target.value })} data-testid="counter-partner" />
        <small>{t("shop.counter.buyerSees")}</small>
      </label>
      <label>{t("shop.counter.partnerUrl")}
        <input type="url" inputMode="url" value={draft.partnerUrl} maxLength={500} placeholder="https://" onChange={(e) => set({ partnerUrl: e.target.value })} data-testid="counter-partner-url" />
        <small>{t("shop.counter.partnerUrlHint")}</small>
      </label>
      <label>{t("shop.counter.conditions")}
        <textarea rows={4} value={draft.conditions} maxLength={MAX_CONDITIONS} onChange={(e) => set({ conditions: e.target.value })} data-testid="counter-conditions" />
        <small>{t("shop.counter.conditionsHint", { max: MAX_CONDITIONS })}</small>
      </label>
      <label>{t("shop.counter.from", { zone })}
        <input type="datetime-local" value={draft.from} onChange={(e) => set({ from: e.target.value })} data-testid="counter-from" />
        <small>{t("shop.counter.fromHint")}</small>
      </label>
      <label>{t("shop.counter.until", { zone })}
        <input type="datetime-local" value={draft.until} onChange={(e) => set({ until: e.target.value })} data-testid="counter-until" />
        <small>{t("shop.counter.untilHint")}</small>
      </label>
      <fieldset data-testid="counter-excluded">
        <legend>{t("shop.counter.excluded")}</legend>
        <small>{t("shop.counter.excludedHint")}</small>
        {batches.length === 0 && <p className="muted">{t("shop.counter.noBatches")}</p>}
        {batches.map((b) => (
          <label key={b.id} className="check">
            <input type="checkbox" checked={draft.excluded.includes(b.id)} onChange={() => toggle(b.id)} data-testid={`counter-excluded-${b.id}`} />
            {b.name}
          </label>
        ))}
      </fieldset>
      {problem && <p className="notice notice-bad" role="alert">{t(problem)}</p>}
      <CounterError error={error} />
      <div className="actions">
        <button className="btn btn-primary" type="submit" disabled={busy} data-testid="counter-save">{t(initial ? "shop.counter.saveChanges" : "shop.counter.create")}</button>
        <button className="btn" type="button" disabled={busy} onClick={onClose}>{t("shop.counter.cancel")}</button>
      </div>
    </form>
  );
}

/** The partner's list: pasted or read from a file, checked by the server, then saved. */
export function CounterCodesPanel({ promo, onSaved, onClose }: { promo: ShopCounterPromo; onSaved: (promo: ShopCounterPromo, saved: number) => void; onClose: () => void }) {
  const { orgId } = useOrg();
  const { t } = useI18n();
  const [text, setText] = useState("");
  const [file, setFile] = useState<{ name: string; base64: string; bytes: number } | null>(null);
  const [preview, setPreview] = useState<ShopCounterPromoCodesPreview | null>(null);
  const [confirmed, setConfirmed] = useState(false);
  const [problem, setProblem] = useState<MessageKey | null>(null);
  const [error, setError] = useState<unknown>(null);
  const [busy, setBusy] = useState(false);

  const source = (): CodesSource | null => {
    if (file) return { kind: "file", name: file.name, base64: file.base64, bytes: file.bytes };
    return text === "" ? null : { kind: "text", text };
  };
  const reset = () => { setPreview(null); setConfirmed(false); setProblem(null); setError(null); };
  const readFile = async (picked: File | undefined) => {
    if (!picked) return;
    reset();
    if (picked.size > MAX_UPLOAD_BYTES) {
      setFile(null);
      setProblem("shop.counter.codes.tooBig");
      return;
    }
    setFile({ name: picked.name, base64: bytesToBase64(new Uint8Array(await picked.arrayBuffer())), bytes: picked.size });
  };

  const run = async (save: boolean) => {
    const built = codesRequest(source());
    if (built.problem) {
      setProblem(built.problem === "empty" ? "shop.counter.codes.empty" : "shop.counter.codes.tooBig");
      return;
    }
    setProblem(null);
    setError(null);
    setBusy(true);
    try {
      if (save) {
        const saved = await saveShopCounterPromoCodes(orgId, promo.id, built.body);
        onSaved(saved.promo, saved.saved_count);
      } else {
        setConfirmed(false);
        setPreview(await previewShopCounterPromoCodes(orgId, promo.id, built.body));
      }
    } catch (failure) {
      setError(failure);
    } finally {
      setBusy(false);
    }
  };

  const hasRejected = preview !== null && preview.rejected_count > 0;
  const canSave = preview !== null && preview.accepted_count > 0 && (!hasRejected || confirmed);
  return (
    <section data-testid="counter-codes" aria-label={t("shop.counter.codes.title", { name: promo.name })}>
      <h2>{t("shop.counter.codes.title", { name: promo.name })}</h2>
      <p>{t("shop.counter.codes.intro")}</p>
      <label>{t("shop.counter.codes.text")}
        <textarea rows={6} value={text} disabled={file !== null} onChange={(e) => { setText(e.target.value); reset(); }} data-testid="counter-codes-text" />
        <small>{t("shop.counter.codes.hint")}</small>
      </label>
      <label>{t("shop.counter.codes.file")}
        <input type="file" accept=".csv,.txt,text/csv,text/plain" onChange={(e) => { void readFile(e.target.files?.[0]); e.target.value = ""; }} data-testid="counter-codes-file" />
      </label>
      {file && (
        <p data-testid="counter-codes-file-name">
          {t("shop.counter.codes.fileChosen", { name: file.name })}{" "}
          <button className="btn" type="button" onClick={() => { setFile(null); reset(); }} data-testid="counter-codes-file-clear">{t("shop.counter.codes.fileClear")}</button>
        </p>
      )}
      <div className="actions">
        <button className="btn btn-primary" type="button" disabled={busy} onClick={() => void run(false)} data-testid="counter-codes-check">{t("shop.counter.codes.check")}</button>
        <button className="btn" type="button" disabled={busy} onClick={onClose}>{t("shop.counter.cancel")}</button>
      </div>
      {problem && <p className="notice notice-bad" role="alert">{t(problem)}</p>}
      <CounterError error={error} />
      {preview && (
        <div data-testid="counter-preview">
          <p data-testid="counter-preview-summary">{t("shop.counter.codes.summary", { accepted: preview.accepted_count, rejected: preview.rejected_count })}</p>
          {preview.rejected.length > 0 && (
            <ul data-testid="counter-rejected">
              {preview.rejected.slice(0, SHOWN_REJECTED).map((r, i) => (
                <li key={`${r.entry}-${i}`}>{t("shop.counter.codes.rejectedItem", { entry: r.entry, reason: t(`shop.counter.reject.${r.reason}` as MessageKey) })}</li>
              ))}
              {preview.rejected.length > SHOWN_REJECTED && <li>{t("shop.counter.codes.more", { n: preview.rejected.length - SHOWN_REJECTED })}</li>}
            </ul>
          )}
          {hasRejected && (
            <label className="check">
              <input type="checkbox" checked={confirmed} onChange={(e) => setConfirmed(e.target.checked)} data-testid="counter-confirm-rejected" />
              {t("shop.counter.codes.confirmRejected")}
            </label>
          )}
          <div className="actions">
            <button className="btn btn-primary" type="button" disabled={busy || !canSave} onClick={() => void run(true)} data-testid="counter-codes-save">
              {t("shop.counter.codes.save", { n: preview.accepted_count })}
            </button>
          </div>
        </div>
      )}
    </section>
  );
}

type Mode = { kind: "new" } | { kind: "edit"; promo: ShopCounterPromo } | { kind: "codes"; promo: ShopCounterPromo } | null;

export function ShopCounterPromosScreen() {
  const { orgId } = useOrg();
  return <ShopCounterPromosPage key={orgId} />;
}

function ShopCounterPromosPage() {
  const { orgId, access } = useOrg();
  const { t, locale } = useI18n();
  const client = useQueryClient();
  const canRead = access.can("shop.read");
  const canManage = access.can("shop.manage");
  const [mode, setMode] = useState<Mode>(null);
  const [notice, setNotice] = useState<string | null>(null);
  const [moveError, setMoveError] = useState<unknown>(null);
  const [ending, setEnding] = useState<ShopCounterPromo | null>(null);
  const promos = useQuery({ queryKey: shopCounterPromoKey(orgId), queryFn: () => listShopCounterPromos(orgId), enabled: canRead, refetchInterval: 30_000 });
  const settings = useQuery({ queryKey: ["shopSettings", orgId], queryFn: () => fetchShopSettings(orgId), enabled: canRead });
  const batches = useQuery({ queryKey: shopPromoKey(orgId), queryFn: () => listShopPromoBatches(orgId), enabled: canRead });
  const zone = settings.data ? saleZone(settings.data) : "UTC";
  const stored = () => void client.invalidateQueries({ queryKey: shopCounterPromoKey(orgId) });

  const move = async (promo: ShopCounterPromo, status: "active" | "paused" | "ended") => {
    setMoveError(null);
    setNotice(null);
    try {
      await updateShopCounterPromo(orgId, promo.id, { status });
      stored();
    } catch (failure) {
      setMoveError(failure);
    }
  };

  if (!canRead) return <NoShopAccess />;
  const validity = (p: ShopCounterPromo): string => {
    const from = p.valid_from ? saleDateText(p.valid_from, zone, locale) : null;
    const until = p.valid_until ? saleDateText(p.valid_until, zone, locale) : null;
    if (from && until) return t("shop.counter.validBoth", { from, until });
    if (from) return t("shop.counter.validFrom", { from });
    if (until) return t("shop.counter.validUntil", { until });
    return t("shop.counter.validAlways");
  };
  const ready = promos.data && settings.data && batches.data;

  return (
    <section className="shop-page" aria-labelledby="shop-counter-title">
      <div className="screen-head">
        <h1 id="shop-counter-title">{t("shop.counter.title")}</h1>
      </div>
      <ShopNav orgId={orgId} />
      <p>{t("shop.counter.intro")}</p>
      <HowItWorks title="shop.how.counter.title" intro="shop.how.counter.intro" steps={COUNTER_STEPS} notes={COUNTER_NOTES} testId="counter-how" />
      {!canManage && <ShopReadOnlyNote />}
      {promos.isError && <ErrorBox error={promos.error} onRetry={() => void promos.refetch()} />}
      {settings.isError && <ErrorBox error={settings.error} onRetry={() => void settings.refetch()} />}
      {batches.isError && <ErrorBox error={batches.error} onRetry={() => void batches.refetch()} />}
      {(promos.isLoading || settings.isLoading || batches.isLoading) && <Loading />}
      {notice && <p className="notice" role="status" data-testid="counter-notice">{notice}</p>}
      <CounterError error={moveError} />
      {mode && canManage && ready && mode.kind !== "codes" && (
        <CounterPromoForm zone={zone} batches={batches.data.items} initial={mode.kind === "edit" ? mode.promo : undefined}
          onClose={() => setMode(null)}
          onSaved={(promo) => {
            stored();
            setMode(mode.kind === "new" ? { kind: "codes", promo } : null);
            setNotice(t(mode.kind === "new" ? "shop.counter.createdNext" : "shop.counter.changed"));
          }} />
      )}
      {mode && canManage && mode.kind === "codes" && (
        <CounterCodesPanel promo={mode.promo} onClose={() => setMode(null)}
          onSaved={(_promo, saved) => {
            stored();
            setMode(null);
            setNotice(t("shop.counter.codes.saved", { n: saved }));
          }} />
      )}
      {!mode && promos.data && (
        <>
          {canManage && (
            <button className="btn btn-primary" type="button" onClick={() => { setNotice(null); setMode({ kind: "new" }); }} data-testid="counter-new">
              {t("shop.counter.new")}
            </button>
          )}
          {promos.data.items.length === 0 && <Empty>{t("shop.counter.empty")}</Empty>}
          <ul className="cards">
            {promos.data.items.map((p) => (
              <li key={p.id} className="card" data-testid="counter-row">
                <h2>{p.name}</h2>
                <Badge tone={COUNTER_TONES[counterEffective(p)]}>{t(`shop.counter.status.${counterEffective(p)}` as MessageKey)}</Badge>
                <p data-testid="counter-partner-shown">{t("shop.counter.partnerShown", { partner: p.partner_name })}</p>
                {p.partner_url && (
                  <p data-testid="counter-partner-link">
                    <a href={p.partner_url} target="_blank" rel="noopener noreferrer">{p.partner_url}</a>
                  </p>
                )}
                <p>{validity(p)}</p>
                <p data-testid="counter-counts">{t("shop.counter.counts", { total: p.code_count, issued: p.issued_count, free: p.free_count })}</p>
                {counterLowStock(p) && <p className="notice notice-bad" role="alert" data-testid="counter-low-stock">{t(p.free_count === 0 ? "shop.counter.outOfCodes" : "shop.counter.lowStock", { free: p.free_count })}</p>}
                {counterNoCodes(p) && <p className="notice" role="status" data-testid="counter-no-codes">{t("shop.counter.noCodes")}</p>}
                {canManage && (
                  <div className="actions">
                    {counterEditable(p) && <button className="btn" type="button" onClick={() => { setNotice(null); setMode({ kind: "codes", promo: p }); }} data-testid="counter-upload">{t("shop.counter.uploadCodes")}</button>}
                    {counterEditable(p) && <button className="btn" type="button" onClick={() => { setNotice(null); setMode({ kind: "edit", promo: p }); }} data-testid="counter-edit">{t("shop.counter.edit")}</button>}
                    {counterMoves(p).includes("active") && <button className="btn btn-primary" type="button" onClick={() => void move(p, "active")} data-testid="counter-activate">{t("shop.counter.activate")}</button>}
                    {counterMoves(p).includes("paused") && <button className="btn" type="button" onClick={() => void move(p, "paused")} data-testid="counter-pause">{t("shop.counter.pause")}</button>}
                    {counterMoves(p).includes("ended") && <button className="btn" type="button" onClick={() => setEnding(p)} data-testid="counter-end">{t("shop.counter.end")}</button>}
                    <DownloadButton label="shop.counter.issuedCsv" testId="counter-issued-csv" fetchFile={() => downloadIssuedCounterCodes(orgId, p.id, locale)} />
                  </div>
                )}
              </li>
            ))}
          </ul>
        </>
      )}
      {ending && (
        <ConfirmPressDialog title={t("shop.counter.endTitle")} subject={ending.name} explain={t("shop.counter.endExplain")}
          confirmLabel={t("shop.counter.end")} testId="counter-end-confirm" onCancel={() => setEnding(null)}
          onConfirm={async () => {
            await updateShopCounterPromo(orgId, ending.id, { status: "ended" });
            stored();
            setEnding(null);
          }} />
      )}
    </section>
  );
}
